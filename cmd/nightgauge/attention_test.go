package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/ipc"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/providerkey"
)

// startTestDaemon starts a Server's socket listener rooted at dir, wired to
// the same attention store dir (so requests raised via attention.New(dir)
// are visible to the daemon-side resolve path). Returns once the socket is
// dialable.
func startTestDaemon(t *testing.T, dir string) {
	t.Helper()
	as := orchestrator.NewAutonomousScheduler(nil, nil, nil, nil, orchestrator.DefaultAutonomousConfig(), dir)
	srv := ipc.NewServer(nil, ipc.WithAutonomousScheduler(as))

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	sockPath, err := ipc.DaemonSocketPath(dir)
	if err != nil {
		t.Fatalf("socket path: %v", err)
	}
	// BindSocket is the readiness signal (#1158): it returns only once the
	// kernel is accepting on sockPath, so callers may dial immediately.
	ln, err := srv.BindSocket(sockPath)
	if err != nil {
		t.Fatalf("bind test daemon socket: %v", err)
	}
	go func() { _ = srv.ServeSocket(ctx, ln, sockPath) }()
}

// chdirTemp creates a temp workdir, chdirs into it, and restores the original
// cwd on cleanup. Needed because config.Load reads os.Getwd(), not --workdir.
func chdirTemp(t *testing.T) string {
	t.Helper()
	dir := layouttest.Repo(t)
	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(orig); err != nil {
			t.Fatalf("restore chdir: %v", err)
		}
	})
	return dir
}

// writeBareRepoConfig writes a .nightgauge/config.yaml with a bare (no-slash)
// repo name, mirroring the shape #222's PersistentPreRunE back-fill used to
// silently inject into owner/name-typed --repo flags.
func writeBareRepoConfig(t *testing.T, dir string) {
	t.Helper()
	nightgaugeDir := filepath.Join(dir, ".nightgauge")
	if err := os.MkdirAll(nightgaugeDir, 0o755); err != nil {
		t.Fatalf("mkdir .nightgauge: %v", err)
	}
	body := "owner: nightgauge\ndefaultRepo: nightgauge\n"
	if err := os.WriteFile(filepath.Join(nightgaugeDir, "config.yaml"), []byte(body), 0o644); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}
}

func seedRequest(t *testing.T, dir, key, title string, sev attention.Severity) string {
	t.Helper()
	store := attention.New(dir)
	id, err := attention.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}
	if _, _, err := store.Raise(attention.DecisionRequest{
		ID:             id,
		IdempotencyKey: key,
		Kind:           attention.KindChoose,
		Severity:       sev,
		Title:          title,
		Producer:       "test",
		Context:        attention.Context{Repo: "octocat/acme", Issue: 3},
		Options: []attention.Option{
			{ID: "go", Label: "Go", Verb: attention.VerbNoop},
			{ID: "leave", Label: "Leave", Verb: attention.VerbNoop},
		},
		DefaultAction: "leave",
	}); err != nil {
		t.Fatalf("Raise: %v", err)
	}
	return id
}

func TestAttentionListTable(t *testing.T) {
	dir := layouttest.Repo(t)
	seedRequest(t, dir, "k1", "Fleet stopped", attention.SeverityBlockingFleet)
	seedRequest(t, dir, "k2", "Budget ceiling hit", attention.SeverityBlockingRun)

	cmd := attentionListCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"--workdir", dir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "Fleet stopped") || !strings.Contains(out, "Budget ceiling hit") {
		t.Errorf("table missing rows:\n%s", out)
	}
	// Most-severe-first ordering: blocking_fleet row precedes blocking_run row.
	if strings.Index(out, "Fleet stopped") > strings.Index(out, "Budget ceiling hit") {
		t.Errorf("rows not ordered by severity:\n%s", out)
	}
}

// TestAttentionListIsTheSameFromEveryCheckout is #3453 AC 3: a card raised in
// one checkout of a workspace is listed by `nightgauge attention list` run from
// any checkout of it, because every checkout opens the workspace's one
// STATE/attention/<workspace-key> store.
func TestAttentionListIsTheSameFromEveryCheckout(t *testing.T) {
	layouttest.StateHome(t)
	repos := layouttest.WorkspaceRepos(t, 2)
	repoA, repoB := repos[0], repos[1]
	seedRequest(t, repoB, "k:from-b", "Raised in repo B", attention.SeverityBlockingRun)

	for name, dir := range map[string]string{"repo A": repoA, "repo B": repoB} {
		cmd := attentionListCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetArgs([]string{"--workdir", dir})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%s: execute: %v", name, err)
		}
		if !strings.Contains(buf.String(), "Raised in repo B") {
			t.Errorf("attention list from %s does not show the card raised in repo B:\n%s", name, buf.String())
		}
	}
}

// `nightgauge attention path` prints the one store every checkout of the
// workspace opens (#3453), so scripts need not derive the workspace key.
func TestAttentionPathIsTheWorkspaceStore(t *testing.T) {
	layouttest.StateHome(t)
	repos := layouttest.WorkspaceRepos(t, 2)
	for _, dir := range repos {
		cmd := attentionPathCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetArgs([]string{"--workdir", dir})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%s: execute: %v", dir, err)
		}
		if got, want := strings.TrimSpace(buf.String()), attention.New(repos[0]).Dir(); got != want {
			t.Errorf("attention path from %s = %q, want the workspace store %q", dir, got, want)
		}
	}
	cmd := attentionPathCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"--workdir", t.TempDir()})
	if err := cmd.Execute(); err == nil {
		t.Error("attention path outside a git checkout: want an error")
	}
}

func TestAttentionListEmpty(t *testing.T) {
	layouttest.StateHome(t)
	cmd := attentionListCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"--workdir", layouttest.Repo(t)})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(buf.String(), "All clear") {
		t.Errorf("empty state missing: %q", buf.String())
	}
}

func TestAttentionResolveCLI(t *testing.T) {
	layouttest.StateHome(t)
	dir := layouttest.Repo(t)
	id := seedRequest(t, dir, "k1", "Choose", attention.SeverityFYI)

	cmd := attentionResolveCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{id, "--option", "leave", "--actor", "octocat", "--workdir", dir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(buf.String(), "Resolved") {
		t.Errorf("resolve output missing confirmation: %q", buf.String())
	}
	// Persisted state is terminal.
	got, found, err := attention.New(dir).Get(id)
	if err != nil || !found {
		t.Fatalf("Get: found=%v err=%v", found, err)
	}
	if got.Lifecycle.State != attention.StateResolved {
		t.Errorf("state = %q, want resolved", got.Lifecycle.State)
	}
	if got.Lifecycle.Resolved == nil || got.Lifecycle.Resolved.Actor != "octocat" {
		t.Error("resolve audit missing actor")
	}
}

// TestAttentionResolveCLI_NoDaemonLeavesCardOpen is the AC's named test: with
// no daemon reachable, resolving an option bound to a daemon-only verb must
// exit non-zero, name the verb and its retryability, and leave the request
// open on disk (#235).
func TestAttentionResolveCLI_NoDaemonLeavesCardOpen(t *testing.T) {
	layouttest.StateHome(t)
	dir := layouttest.Repo(t)
	store := attention.New(dir)
	id, err := attention.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}
	if _, _, err := store.Raise(attention.DecisionRequest{
		ID:             id,
		IdempotencyKey: "k1",
		Kind:           attention.KindChoose,
		Severity:       attention.SeverityFYI,
		Title:          "Choose",
		Producer:       "test",
		Context:        attention.Context{Repo: "octocat/acme", Issue: 3},
		Options: []attention.Option{
			{ID: "clear", Label: "Clear failures", Verb: attention.VerbAutonomousClearIssueFailures},
		},
		DefaultAction: "clear",
	}); err != nil {
		t.Fatalf("Raise: %v", err)
	}

	cmd := attentionResolveCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{id, "--option", "clear", "--actor", "octocat", "--workdir", dir})
	err = cmd.Execute()
	if err == nil {
		t.Fatal("expected non-zero exit when the verb requires the daemon")
	}
	if !strings.Contains(err.Error(), "autonomous.clearIssueFailures") {
		t.Errorf("error does not name the failed verb: %v", err)
	}
	if !strings.Contains(err.Error(), "retryable") {
		t.Errorf("error does not state retryability: %v", err)
	}

	got, found, gerr := attention.New(dir).Get(id)
	if gerr != nil || !found {
		t.Fatalf("Get: found=%v err=%v", found, gerr)
	}
	if got.Lifecycle.State != attention.StateOpen {
		t.Errorf("state = %q, want open (card must stay pending)", got.Lifecycle.State)
	}
	if got.Lifecycle.Resolved != nil {
		t.Error("resolved record set despite verb failure")
	}
}

func TestAttentionResolveRejectsUndeclaredOption(t *testing.T) {
	dir := layouttest.Repo(t)
	id := seedRequest(t, dir, "k1", "Choose", attention.SeverityFYI)
	cmd := attentionResolveCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{id, "--option", "smuggled", "--workdir", dir})
	if err := cmd.Execute(); err == nil {
		t.Fatal("expected error for an undeclared option id")
	}
}

// TestAttentionListRootCommand_IgnoresBareConfigRepo is a regression test for
// #222: a bare (no-slash) config.yaml defaultRepo used to be silently
// back-filled into attention list's owner/name-typed --repo flag by
// PersistentPreRunE, filtering every card out and rendering "All clear". It
// must go through the assembled root command — building attentionListCmd()
// in isolation never exercises PersistentPreRunE and would miss this bug.
func TestAttentionListRootCommand_IgnoresBareConfigRepo(t *testing.T) {
	dir := chdirTemp(t)
	writeBareRepoConfig(t, dir)
	seedRequest(t, dir, "k1", "Fleet stopped", attention.SeverityBlockingFleet)

	cmd := rootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"attention", "list", "--workdir", dir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()
	if strings.Contains(out, "All clear") {
		t.Errorf("bare config repo silently filtered out the card:\n%s", out)
	}
	if !strings.Contains(out, "Fleet stopped") {
		t.Errorf("expected card title in output:\n%s", out)
	}
}

// TestAttentionListRootCommand_ExplicitRepoStillFilters confirms AC 2: an
// explicit --repo flag continues to filter, even through the root command's
// PersistentPreRunE (Changed("repo") short-circuits the back-fill either way).
func TestAttentionListRootCommand_ExplicitRepoStillFilters(t *testing.T) {
	dir := chdirTemp(t)
	writeBareRepoConfig(t, dir)
	seedRequest(t, dir, "k1", "Fleet stopped", attention.SeverityBlockingFleet)

	cmd := rootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"attention", "list", "--repo", "octocat/acme", "--workdir", dir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(buf.String(), "Fleet stopped") {
		t.Errorf("explicit --repo filter should still match the seeded card:\n%s", buf.String())
	}
}

// shortTempDir returns a short-path temp dir. Unix domain sockets have a
// ~104-byte sun_path limit (macOS) — t.TempDir() embeds the full test name,
// which was too long for a socket path under the workspace; kept short
// for the workspace files these tests write. Used only by tests that dial a daemon socket.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ngsock")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return layouttest.Init(t, dir)
}

// TestAttentionResolveCLI_RoutesThroughDaemon proves Step 3's routing (#263):
// against a live daemon socket, a verb outside the CLI's local 3-verb subset
// (VerbAutonomousClearIssueFailures) succeeds via the daemon path, where
// TestAttentionResolveCLI_NoDaemonLeavesCardOpen shows the identical verb
// fails without a daemon.
func TestAttentionResolveCLI_RoutesThroughDaemon(t *testing.T) {
	dir := shortTempDir(t)
	startTestDaemon(t, dir)

	store := attention.New(dir)
	id, err := attention.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}
	if _, _, err := store.Raise(attention.DecisionRequest{
		ID:             id,
		IdempotencyKey: "daemon-route:1",
		Kind:           attention.KindChoose,
		Severity:       attention.SeverityFYI,
		Title:          "Choose",
		Producer:       "test",
		Context:        attention.Context{Repo: "octocat/acme", Issue: 3},
		Options: []attention.Option{
			{ID: "clear", Label: "Clear failures", Verb: attention.VerbAutonomousClearIssueFailures},
		},
		DefaultAction: "clear",
	}); err != nil {
		t.Fatalf("Raise: %v", err)
	}

	cmd := attentionResolveCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{id, "--option", "clear", "--actor", "octocat", "--workdir", dir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(buf.String(), "Resolved") {
		t.Errorf("resolve output missing confirmation: %q", buf.String())
	}

	got, found, gerr := attention.New(dir).Get(id)
	if gerr != nil || !found {
		t.Fatalf("Get: found=%v err=%v", found, gerr)
	}
	if got.Lifecycle.State != attention.StateResolved {
		t.Errorf("state = %q, want resolved (daemon path should have executed the verb)", got.Lifecycle.State)
	}
}

// TestAttentionShowCLI_AnnotatesUnavailableOptions covers Step 5 (#263):
// without a daemon, a daemon-only-verb option is annotated as unavailable;
// with a daemon reachable, no option is annotated.
func TestAttentionShowCLI_AnnotatesUnavailableOptions(t *testing.T) {
	dir := shortTempDir(t)
	store := attention.New(dir)
	id, err := attention.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}
	if _, _, err := store.Raise(attention.DecisionRequest{
		ID:             id,
		IdempotencyKey: "show-annotate:1",
		Kind:           attention.KindChoose,
		Severity:       attention.SeverityFYI,
		Title:          "Choose",
		Producer:       "test",
		Options: []attention.Option{
			{ID: "clear", Label: "Clear failures", Verb: attention.VerbAutonomousClearIssueFailures},
			{ID: "noop", Label: "Do nothing", Verb: attention.VerbNoop},
		},
		DefaultAction: "clear",
	}); err != nil {
		t.Fatalf("Raise: %v", err)
	}

	// No daemon: the daemon-only verb is annotated unavailable.
	cmd := attentionShowCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{id, "--workdir", dir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "unavailable from this CLI") {
		t.Errorf("expected unavailable annotation with no daemon:\n%s", out)
	}
	if !strings.Contains(out, "nightgauge serve") {
		t.Errorf("expected the fix command named in the annotation:\n%s", out)
	}

	// With a daemon reachable, no option is annotated.
	startTestDaemon(t, dir)
	cmd2 := attentionShowCmd()
	var buf2 bytes.Buffer
	cmd2.SetOut(&buf2)
	cmd2.SetArgs([]string{id, "--workdir", dir})
	if err := cmd2.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if strings.Contains(buf2.String(), "unavailable from this CLI") {
		t.Errorf("no option should be annotated unavailable when a daemon is reachable:\n%s", buf2.String())
	}
}

// TestCliVerbExecutor_ExpiredContextRejectsWrite covers #1449: the store
// wraps every ExecuteVerb call in context.WithTimeout(ctx, verbTimeout)
// specifically to bound how long a verb resolution may run, but
// cliVerbExecutor.ExecuteVerb used to discard its ctx parameter entirely
// (named `_`) and perform the file write unconditionally. Passing an
// already-cancelled context must produce a *attention.VerbExecutionError and
// must NOT write the budget-ceiling override file.
func TestCliVerbExecutor_ExpiredContextRejectsWrite(t *testing.T) {
	dir := layouttest.Repo(t)
	exec := cliVerbExecutor{workspaceRoot: dir}

	req := &attention.DecisionRequest{
		Context: attention.Context{Repo: "octocat/acme", Issue: 3},
	}
	opt := attention.Option{
		ID:    "raise",
		Label: "Raise ceiling",
		Verb:  attention.VerbBudgetRaiseCeiling,
		Args:  map[string]any{"ceilingUsd": 50.0},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled before the call

	err := exec.ExecuteVerb(ctx, req, opt)
	if err == nil {
		t.Fatal("expected an error when ctx is already cancelled, got nil")
	}
	var verr *attention.VerbExecutionError
	if !errors.As(err, &verr) {
		t.Fatalf("expected a *attention.VerbExecutionError, got %T: %v", err, err)
	}

	overridePath := filepath.Join(layouttest.PipelineDir(t, dir), "budget-override.json")
	if _, statErr := os.Stat(overridePath); !os.IsNotExist(statErr) {
		t.Errorf("override file must not be written for a cancelled context; stat err = %v", statErr)
	}
}

// The doctor card verbs run in a plain CLI process (ADR-025 § 7): they reach
// their own executor, which refuses a card the doctor producer did not raise,
// rather than the "requires the daemon" fallback.
func TestCliVerbExecutor_DoctorVerbsRunWithoutADaemon(t *testing.T) {
	exec := cliVerbExecutor{workspaceRoot: layouttest.Repo(t)}
	req := &attention.DecisionRequest{
		ID:             "dr_doc",
		Producer:       "human-gate",
		IdempotencyKey: attention.DoctorCardKey("serve_lease", "0123456789abcdef"),
	}
	for _, opt := range []attention.Option{
		{ID: "apply-release", Verb: attention.VerbDoctorApplyRemedy,
			Args: map[string]any{"fingerprint": "0123456789abcdef", "remedyId": "release"}},
		{ID: "recheck", Verb: attention.VerbDoctorRecheck, Args: map[string]any{"fingerprint": "0123456789abcdef"}},
	} {
		err := exec.ExecuteVerb(context.Background(), req, opt)
		var verr *attention.VerbExecutionError
		if !errors.As(err, &verr) {
			t.Fatalf("%s: err = %T %v, want a VerbExecutionError", opt.Verb, err, err)
		}
		if strings.Contains(err.Error(), "requires the Nightgauge daemon") || !strings.Contains(err.Error(), "refuses a card raised by producer") {
			t.Errorf("%s did not reach its own executor: %v", opt.Verb, err)
		}
	}
}

// A funding choice (#4245) is stored by a plain CLI process, with no daemon.
func TestCliVerbExecutor_ProviderKeyChooseRunsWithoutADaemon(t *testing.T) {
	layouttest.StateHome(t)
	dir, err := providerkey.DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := providerkey.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := ledger.Choices().Open(providerkey.Episode{Kind: providerkey.EpisodeKey, Provider: "anthropic", Fingerprint: "fp1"}, "acme/app", 1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	req := &attention.DecisionRequest{ID: "dr_key", Producer: "provider-key-choice", Fingerprint: rec.Key()}
	var refused *attention.VerbExecutionError
	bad := attention.Option{ID: providerkey.ChoiceUseKey, Verb: attention.VerbProviderKeyChoose}
	if err := (cliVerbExecutor{}).ExecuteVerb(context.Background(), req, bad); !errors.As(err, &refused) || refused.Retryable {
		t.Fatalf("a choice that does not fit the episode: %v", err)
	}
	opt := attention.Option{ID: providerkey.ChoiceHalt, Verb: attention.VerbProviderKeyChoose}
	if err := (cliVerbExecutor{}).ExecuteVerb(context.Background(), req, opt); err != nil {
		t.Fatal(err)
	}
	if recs, err := ledger.Choices().Records(); err != nil || len(recs) != 1 || recs[0].Choice != providerkey.ChoiceHalt {
		t.Fatalf("stored choices = %+v, %v", recs, err)
	}
}

// Only a relayed answer is refused the stored key (#4388): the operator's own
// command still chooses it.
func TestCliVerbExecutor_ChoosesTheStoredKey(t *testing.T) {
	layouttest.StateHome(t)
	dir, err := providerkey.DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := providerkey.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	rec, err := ledger.Choices().Open(providerkey.Episode{Kind: providerkey.EpisodePlan, Provider: "anthropic",
		Bucket: "five_hour", ResetsAt: now.Add(3 * time.Hour)}, "acme/app", 1, now)
	if err != nil {
		t.Fatal(err)
	}
	req := &attention.DecisionRequest{ID: "dr_plan", Producer: "provider-key-choice", Fingerprint: rec.Key()}
	opt := attention.Option{ID: providerkey.ChoiceUseKey, Verb: attention.VerbProviderKeyChoose}
	if err := (cliVerbExecutor{}).ExecuteVerb(context.Background(), req, opt); err != nil {
		t.Fatal(err)
	}
	if recs, err := ledger.Choices().Records(); err != nil || len(recs) != 1 || recs[0].Choice != providerkey.ChoiceUseKey {
		t.Fatalf("stored choices = %+v, %v", recs, err)
	}
}

// TestAttentionListRootCommand_FilteredToZero covers AC 4: a --repo filter
// that matches nothing must name the filter and the fleet-wide total, not
// print the bare "All clear" message used for a genuinely empty store.
func TestAttentionListRootCommand_FilteredToZero(t *testing.T) {
	layouttest.StateHome(t)
	dir := chdirTemp(t)
	writeBareRepoConfig(t, dir)
	seedRequest(t, dir, "k1", "Fleet stopped", attention.SeverityBlockingFleet)

	cmd := rootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"attention", "list", "--repo", "octocat/unrelated", "--workdir", dir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()
	if strings.Contains(out, "All clear") {
		t.Errorf("filtered-to-zero must not print the bare all-clear message:\n%s", out)
	}
	if !strings.Contains(out, "octocat/unrelated") {
		t.Errorf("expected the filter to be named in the output:\n%s", out)
	}
	if !strings.Contains(out, "1 total") {
		t.Errorf("expected fleet-wide total in output:\n%s", out)
	}
}
