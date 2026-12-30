package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/execution"
	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/execution/opencodeplugin"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/qualityreview"
	"github.com/nightgauge/nightgauge/internal/review"
	"github.com/nightgauge/nightgauge/internal/shippedfiles"
)

const (
	reviewOuterRunID = "01890a5d-ac96-774b-bcce-b30209a84537"
	reviewOuterModel = "omlx/org/coder"
	reviewKeyEnv     = "OMLX_TEST_API_KEY"
	reviewKeyValue   = "key-from-the-operator"

	reviewEndpointConfig = `opencode:
  endpoints:
    - id: omlx
      provider: openai-compatible
      base_url: http://127.0.0.1:8000/v1
      api_key_env: ` + reviewKeyEnv + `
      max_concurrency: 2
      limit:
        context: 131072
        output: 8192
`
)

// openCodeStage is a running OpenCode stage: this process's environment is what
// the stage's tools get, and opencode on PATH is a stub that records each spawn.
type openCodeStage struct {
	repo   string // the worktree under review
	runs   string // every per-run root
	root   string // the stage's own root
	events string // the stage's output directory
	rec    string // one directory per reviewer the stub received
	active string // one file per reviewer now running
	peak   string // how many ran when each started, one line each
	skill  string // a trusted SKILL.md outside the worktree
}

// startOpenCodeStage prepares a real stage root with the adapter and puts its
// environment on this process, withheld variables removed. mode is what a
// reviewer does: ok, fail, hang, or orphan, which leaves a process behind.
func startOpenCodeStage(t *testing.T, stage, mode string) openCodeStage {
	t.Helper()
	isolateOpenCodeVerb(t, reviewEndpointConfig)
	state := t.TempDir()
	t.Setenv(layout.EnvStateHome, state)
	t.Setenv(reviewKeyEnv, reviewKeyValue)
	for _, k := range []string{"NIGHTGAUGE_UI_CORE_DEFAULT_MODEL", "NIGHTGAUGE_ADAPTER"} {
		t.Setenv(k, "")
	}
	s := openCodeStage{
		repo: reviewRepo(t).Root, runs: adapters.OpenCodeRunsDir(state),
		events: t.TempDir(), rec: t.TempDir(), active: t.TempDir(), peak: filepath.Join(t.TempDir(), "peak"), skill: filepath.Join(t.TempDir(), "SKILL.md"),
	}
	data, err := os.ReadFile("../../skills/nightgauge-feature-dev/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	writeStageFile(t, s.skill, string(data), 0o600)
	writeStageFile(t, filepath.Join(s.repo, "view.tsx"), "x\n", 0o600)

	stub := t.TempDir()
	writeStageFile(t, filepath.Join(stub, "opencode"), `#!/bin/sh
d='`+s.rec+`'/$$
mkdir "$d"
printf '%s\n' "$@" > "$d/argv"
printf '%s' "$OPENCODE_CONFIG_CONTENT" > "$d/config"
env > "$d/env"
pwd > "$d/cwd"
cat > "$d/stdin"
case '`+mode+`' in
fail) exit 1 ;;
hang) sleep 60 ;;
orphan) sleep 60 >/dev/null 2>&1 & echo $! > "$d/child"
  echo 'cannot reach http://127.0.0.1:8000/v1/chat' ;;
esac
: > '`+s.active+`'/$$
ls '`+s.active+`' | wc -l >> '`+s.peak+`'
sleep 0.2
rm '`+s.active+`'/$$
out=$(sed -n 's/^Write ONLY \([^ ,]*\),.*/\1/p' "$d/stdin")
id='"schema":1'
grep -q '^{"unit"' "$d/stdin" && id='"unit":"'$(basename "$(dirname "$out")")'"'
printf '{%s,"findings":[]}' "$id" > "$out"
`, 0o755)
	t.Setenv("PATH", stub+string(os.PathListSeparator)+os.Getenv("PATH"))

	runner := adapters.NewOpenCodeAdapter()
	opts := adapters.RunOptions{
		WorktreeDir: s.repo, IssueNumber: 7, Stage: stage, Model: reviewOuterModel, RunID: reviewOuterRunID,
		OutputFile:   filepath.Join(s.events, "dev-7.json"),
		AllowedTools: []string{"Bash", "Read", "Write", "Edit", "WebFetch"},
	}
	prepared, err := execution.PrepareRunRoot(context.Background(), runner, opts, "")
	if err != nil {
		t.Fatal(err)
	}
	s.root = prepared.Root.Dir
	opts.RunRoot = prepared.Root
	_, _, env := runner.BuildCommand(opts)
	// A stage's binary copy has the plugin linked beside it
	// (TestRunStageLinksTheShippedPluginBesideTheCopy). This test binary has not.
	env[shippedfiles.EnvDir] = os.Getenv(shippedfiles.EnvDir)
	withhold := adapters.StageEnvWithhold(runner, opts)
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); withhold(k) {
			t.Setenv(k, "") // restores it after the test
			_ = os.Unsetenv(k)
		}
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	if os.Getenv("HOME") != filepath.Join(s.root, "home") || os.Getenv(adapters.ExperimentalOpenCodeEnvVar) != "" {
		t.Fatal("the environment is not shaped like an OpenCode stage's")
	}

	// What the running stage keeps in its root: its binary copy, its session
	// database, its handshake and its events file.
	writeStageFile(t, filepath.Join(s.root, "bin", "nightgauge"), "the stage's copy", 0o500)
	writeStageFile(t, filepath.Join(s.root, "data", "opencode", "opencode.db"), "sessions", 0o600)
	writeStageFile(t, env[opencodeplugin.EnvSentinel], "handshake", 0o600)
	writeStageFile(t, filepath.Join(s.events, "events.jsonl"), "{}\n", 0o600)
	return s
}

func writeStageFile(t *testing.T, path, body string, mode fs.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// snapshot is every path in the stage's root and output directory with its
// mode, modification time, and content hash or link target.
func (s openCodeStage) snapshot(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, dir := range []string{s.root, s.events} {
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			v := fi.Mode().String() + " " + fi.ModTime().String()
			switch {
			case fi.Mode()&fs.ModeSymlink != 0:
				target, err := os.Readlink(p)
				if err != nil {
					return err
				}
				v += " -> " + target
			case fi.Mode().IsRegular():
				data, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				v += fmt.Sprintf(" %x", sha256.Sum256(data))
			}
			out[p] = v
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// wantUntouched fails when the stage's files changed, or when any root other
// than the stage's is left.
func (s openCodeStage) wantUntouched(t *testing.T, before map[string]string) {
	t.Helper()
	after := s.snapshot(t)
	for p, v := range before {
		if after[p] != v {
			t.Errorf("the running stage's %s changed:\n  %s\n  %s", p, v, after[p])
		}
	}
	for p := range after {
		if _, ok := before[p]; !ok {
			t.Errorf("a reviewer created %s in the running stage's files", p)
		}
	}
	entries, err := os.ReadDir(s.runs)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != reviewOuterRunID {
		t.Errorf("per-run roots left = %v, want only the stage's", entries)
	}
}

// spawnedReviewer is what the stub received.
type spawnedReviewer struct {
	args   []string
	env    map[string]string
	config string
	cwd    string
	stdin  string
}

func (s openCodeStage) spawned(t *testing.T) []spawnedReviewer {
	t.Helper()
	dirs, err := os.ReadDir(s.rec)
	if err != nil {
		t.Fatal(err)
	}
	var out []spawnedReviewer
	for _, d := range dirs {
		read := func(name string) string {
			data, err := os.ReadFile(filepath.Join(s.rec, d.Name(), name))
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
		r := spawnedReviewer{args: strings.Split(strings.TrimSpace(read("argv")), "\n"), config: read("config"),
			cwd: strings.TrimSpace(read("cwd")), stdin: read("stdin"), env: map[string]string{}}
		for _, line := range strings.Split(read("env"), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				r.env[k] = v
			}
		}
		out = append(out, r)
	}
	return out
}

// checkReviewer asserts that one spawn got the explicit model, a root of its own,
// the declared endpoint and a policy for it alone, and no shell.
func (s openCodeStage) checkReviewer(t *testing.T, r spawnedReviewer, model string) {
	t.Helper()
	if i := slices.Index(r.args, "-m"); i < 0 || i+1 >= len(r.args) || r.args[i+1] != model {
		t.Errorf("argv %q does not pass -m %s", r.args, model)
	}
	root := filepath.Dir(r.env["XDG_DATA_HOME"])
	if filepath.Dir(root) != s.runs || root == s.root {
		t.Errorf("the reviewer's root is %q; the stage's is %q", root, s.root)
	}
	for k, v := range r.env {
		if k != "PATH" && k != "NIGHTGAUGE_BIN" && strings.HasPrefix(v, s.root) {
			t.Errorf("the reviewer's %s names the stage's root: %s", k, v)
		}
	}
	if v, ok := r.env["NIGHTGAUGE_OUTPUT_FILE"]; ok {
		t.Errorf("the reviewer inherited the stage's output file %s", v)
	}
	if r.env[reviewKeyEnv] != reviewKeyValue {
		t.Errorf("the endpoint's api_key_env did not reach the reviewer: %q", r.env[reviewKeyEnv])
	}
	if resolved, _ := filepath.EvalSymlinks(s.repo); r.cwd != resolved && r.cwd != s.repo {
		t.Errorf("cwd = %s", r.cwd)
	}
	type rule struct{ Action, Resource, Effect string }
	var cfg struct {
		Policies    []rule
		Permissions []rule
		Providers   map[string]json.RawMessage
		Plugins     []string
	}
	if err := json.Unmarshal([]byte(r.config), &cfg); err != nil {
		t.Fatalf("OPENCODE_CONFIG_CONTENT: %v\n%s", err, r.config)
	}
	if _, ok := cfg.Providers["omlx"]; !ok || len(cfg.Providers) != 1 {
		t.Errorf("providers = %v, want the declared endpoint", slices.Collect(maps.Keys(cfg.Providers)))
	}
	if want := []rule{{"provider.use", "*", "deny"}, {"provider.use", "omlx", "allow"}}; !slices.Equal(cfg.Policies, want) {
		t.Errorf("policies = %v, want %v", cfg.Policies, want)
	}
	if len(cfg.Plugins) != 1 || !strings.HasPrefix(cfg.Plugins[0], root) {
		t.Errorf("plugins = %v, want the one in the reviewer's own root", cfg.Plugins)
	}
	first, allowed := map[string]string{}, map[string]bool{}
	rules := map[string][]string{}
	for _, p := range cfg.Permissions {
		rules[p.Action] = append(rules[p.Action], p.Resource+" "+p.Effect)
		if _, seen := first[p.Action]; !seen {
			first[p.Action] = p.Resource + " " + p.Effect
		}
		// external_directory is where a granted tool may reach, not a tool.
		if p.Effect == "allow" && p.Action != "external_directory" {
			allowed[p.Action] = true
		}
	}
	if got := slices.Sorted(maps.Keys(allowed)); !slices.Equal(got, []string{"edit", "glob", "grep", "read", "write"}) {
		t.Errorf("allowed tools = %v", got)
	}
	// OpenCode 2.7.0 offers its write tool only when edit is allowed (#4552), so
	// a reviewer holds edit too, on exactly the terms it holds write.
	if !slices.Equal(rules["edit"], rules["write"]) {
		t.Errorf("edit rules = %v, want write's %v", rules["edit"], rules["write"])
	}
	for _, action := range []string{"*", "shell", "webfetch", "subagent"} {
		if first[action] != "* deny" {
			t.Errorf("permission %s starts with %q, want a deny of everything", action, first[action])
		}
	}
}

func (s openCodeStage) review(t *testing.T, args ...string) string {
	t.Helper()
	cmd := reviewCmd()
	cmd.SetArgs(append(args, "--issue", "7", "--workdir", s.repo))
	return captureStdout(t, func() {
		if err := cmd.Execute(); err != nil {
			t.Errorf("review %v: %v", args, err)
		}
	})
}

func (s openCodeStage) quality(t *testing.T) qualityreview.Report {
	t.Helper()
	var r qualityreview.Report
	if out := s.review(t, "quality", "--skill", s.skill); json.Unmarshal([]byte(out), &r) != nil {
		t.Fatalf("report: %s", out)
	}
	return r
}

func (s openCodeStage) run(t *testing.T) review.Outcome {
	t.Helper()
	var o review.Outcome
	if out := s.review(t, "run"); json.Unmarshal([]byte(out), &o) != nil {
		t.Fatalf("outcome: %s", out)
	}
	return o
}

func (s openCodeStage) setConfig(t *testing.T, extra string) {
	t.Helper()
	writeStageFile(t, filepath.Join(s.repo, ".nightgauge", "config.yaml"), "owner: o\nproject:\n  number: 1\n"+extra, 0o600)
}

// TestOpenCodeReviewersGetTheirOwnRunRoot runs both review commands from inside
// an OpenCode stage and checks what each reviewer received (#4537).
func TestOpenCodeReviewersGetTheirOwnRunRoot(t *testing.T) {
	const pinned = "omlx/org/reviewer"
	for _, tc := range []struct{ name, config, model string }{
		{"dispatched model", "", reviewOuterModel},
		{"review.model", "review:\n  model: " + pinned + "\n", pinned},
	} {
		t.Run("quality with "+tc.name, func(t *testing.T) {
			s := startOpenCodeStage(t, "feature-dev", "ok")
			s.setConfig(t, tc.config)
			before := s.snapshot(t)
			if r := s.quality(t); r.Result != qualityreview.ResultPassed {
				t.Errorf("report = %+v", r)
			}
			got := s.spawned(t)
			if len(got) != 6 {
				t.Fatalf("%d reviewers, want 6", len(got))
			}
			roots := map[string]bool{}
			for _, r := range got {
				s.checkReviewer(t, r, tc.model)
				roots[r.env["XDG_DATA_HOME"]] = true
			}
			if len(roots) != 6 {
				t.Errorf("6 reviewers shared %d roots", len(roots))
			}
			peaks, err := os.ReadFile(s.peak)
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range strings.Fields(string(peaks)) {
				if n != "1" && n != "2" {
					t.Errorf("%s reviewers ran together on an endpoint with max_concurrency 2", n)
				}
			}
			s.wantUntouched(t, before)
		})
		t.Run("run with "+tc.name, func(t *testing.T) {
			s := startOpenCodeStage(t, "feature-validate", "ok")
			s.setConfig(t, tc.config)
			before := s.snapshot(t)
			if o := s.run(t); o.Verdict != "pass" {
				t.Errorf("outcome = %+v", o)
			}
			got := s.spawned(t)
			if len(got) != 1 {
				t.Fatalf("%d reviewers, want 1", len(got))
			}
			s.checkReviewer(t, got[0], tc.model)
			s.wantUntouched(t, before)
		})
	}
}

// TestOpenCodeReviewerRootIsDeletedOnEveryEnd: a reviewer that fails or runs
// out of time leaves no root either.
func TestOpenCodeReviewerRootIsDeletedOnEveryEnd(t *testing.T) {
	t.Run("failure", func(t *testing.T) {
		s := startOpenCodeStage(t, "feature-dev", "fail")
		before := s.snapshot(t)
		if r := s.quality(t); r.Result != qualityreview.ResultSkipped || !strings.Contains(r.Units[0].Reason, "spawn failed") {
			t.Errorf("report = %+v", r)
		}
		if n := len(s.spawned(t)); n != 6 {
			t.Errorf("%d reviewers, want 6", n)
		}
		s.wantUntouched(t, before)
	})
	t.Run("a process left behind", func(t *testing.T) {
		s := startOpenCodeStage(t, "feature-validate", "orphan")
		before := s.snapshot(t)
		logPath := filepath.Join(t.TempDir(), "log")
		out := filepath.Join(t.TempDir(), "unit", "findings.json")
		writeStageFile(t, out, "", 0o600)
		if err := spawnReview(context.Background(), adapters.NewOpenCodeAdapter(), adapters.RunOptions{
			WorktreeDir: s.repo, Stage: review.Stage, Model: reviewOuterModel, AllowedTools: reviewTools,
			Prompt: "Write ONLY " + out + ", once\n",
		}, logPath); err != nil {
			t.Fatal(err)
		}
		m, _ := filepath.Glob(filepath.Join(s.rec, "*", "child"))
		if len(m) != 1 {
			t.Fatalf("the stub recorded %d children", len(m))
		}
		data, _ := os.ReadFile(m[0])
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(10 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				t.Fatal("a process the reviewer left behind outlived it")
			}
		}
		if data, err := os.ReadFile(logPath); err != nil || !strings.Contains(string(data), "cannot reach [REDACTED:") {
			t.Errorf("the log does not redact the endpoint's address: %q, %v", data, err)
		}
		s.wantUntouched(t, before)
	})
	t.Run("cut off", func(t *testing.T) {
		s := startOpenCodeStage(t, "feature-dev", "hang")
		before := s.snapshot(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- spawnReview(ctx, adapters.NewOpenCodeAdapter(), adapters.RunOptions{
				WorktreeDir: s.repo, Stage: review.Stage, Model: reviewOuterModel, AllowedTools: reviewTools, Prompt: "p",
			}, filepath.Join(t.TempDir(), "log"))
		}()
		// End it only once the reviewer is running, so its root exists.
		deadline := time.Now().Add(20 * time.Second)
		for {
			if m, _ := filepath.Glob(filepath.Join(s.rec, "*", "stdin")); len(m) == 1 {
				break
			}
			select {
			case err := <-done:
				t.Fatalf("the reviewer ended before it was cut off: %v", err)
			case <-time.After(10 * time.Millisecond):
			}
			if time.Now().After(deadline) {
				t.Fatal("the reviewer never started")
			}
		}
		cancel()
		if err := <-done; err == nil {
			t.Error("a reviewer that was cut off succeeded")
		}
		s.wantUntouched(t, before)
	})
}

// TestOpenCodeReviewerIsRefusedWithAReason: with no model OpenCode can take, or
// no root, no process starts and the result says why.
func TestOpenCodeReviewerIsRefusedWithAReason(t *testing.T) {
	for _, tc := range []struct{ name, model, reason string }{
		{"no model", "", "needs a model"},
		{"no credential", "anthropic/claude-sonnet-4-5", "ANTHROPIC_API_KEY"},
		{"bare model", "sonnet", "sonnet"},
		{"undeclared endpoint", "lmstudio/m", "lmstudio"},
	} {
		check := func(t *testing.T, s openCodeStage, before map[string]string, reason string) {
			t.Helper()
			if !strings.Contains(reason, "the reviewer was not started: ") || !strings.Contains(reason, tc.reason) {
				t.Errorf("reason = %q, want it to name %q", reason, tc.reason)
			}
			if got := s.spawned(t); len(got) != 0 {
				t.Errorf("%d reviewers started", len(got))
			}
			s.wantUntouched(t, before)
		}
		t.Run("quality with "+tc.name, func(t *testing.T) {
			s := startOpenCodeStage(t, "feature-dev", "ok")
			t.Setenv("NIGHTGAUGE_DISPATCH_MODEL", tc.model)
			before := s.snapshot(t)
			r := s.quality(t)
			if r.Result != qualityreview.ResultSkipped {
				t.Errorf("result = %s", r.Result)
			}
			for _, u := range r.Units {
				if u.Status != qualityreview.StatusUnfinished || !strings.Contains(u.Reason, "not started") {
					t.Errorf("unit = %+v", u)
				}
			}
			check(t, s, before, r.Reason)
		})
		t.Run("run with "+tc.name, func(t *testing.T) {
			s := startOpenCodeStage(t, "feature-validate", "ok")
			t.Setenv("NIGHTGAUGE_DISPATCH_MODEL", tc.model)
			before := s.snapshot(t)
			o := s.run(t)
			if o.Verdict != "catch" {
				t.Errorf("verdict = %s", o.Verdict)
			}
			check(t, s, before, o.Summary)
		})
	}
}

// TestOpenCodeReviewModelOnAnotherProviderIsRefused: a stage on a local endpoint
// holds no hosted provider's key, so a hosted review.model starts nothing, and
// the reason names the withholding, not a key the operator forgot.
func TestOpenCodeReviewModelOnAnotherProviderIsRefused(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "set-by-the-operator")
	for _, stage := range []string{"feature-dev", "feature-validate"} {
		s := startOpenCodeStage(t, stage, "ok")
		s.setConfig(t, "review:\n  model: anthropic/claude-sonnet-4-5\n")
		before := s.snapshot(t)
		var reason string
		if stage == "feature-dev" {
			reason = s.quality(t).Reason
		} else {
			reason = s.run(t).Summary
		}
		for _, want := range []string{"the reviewer was not started: ", `dispatched to provider "omlx"`, "ANTHROPIC_API_KEY"} {
			if !strings.Contains(reason, want) {
				t.Errorf("%s: reason = %q, want it to name %q", stage, reason, want)
			}
		}
		if n := len(s.spawned(t)); n != 0 {
			t.Errorf("%s: %d reviewers started", stage, n)
		}
		s.wantUntouched(t, before)
	}
}

// TestReviewerRootRequest: the root is asked for with no run identity, no output
// file, and no workspace root, so the reviewed worktree cannot choose the forge
// identity.
func TestReviewerRootRequest(t *testing.T) {
	t.Setenv("NIGHTGAUGE_RUN_ID", reviewOuterRunID)
	dir := t.TempDir()
	var got adapters.RunRootRequest
	err := spawnReview(context.Background(), rootedReviewer{got: &got}, adapters.RunOptions{
		WorktreeDir: dir, RunID: reviewOuterRunID, OutputFile: filepath.Join(dir, "dev.json"),
	}, filepath.Join(dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	if got.WorkspaceRoot != "" || got.Run.RunID != "" || got.Run.OutputFile != "" || got.ID == reviewOuterRunID || got.ID == "" {
		t.Errorf("request = %+v", got)
	}
}

// TestReviewContextEndsOnSignalAndDeadline: each ends the context, so the
// deferred deletion of a reviewer's root runs.
func TestReviewContextEndsOnSignalAndDeadline(t *testing.T) {
	// Holds the signals, so a context that ignores them fails the test instead
	// of ending the test binary.
	guard := make(chan os.Signal, 2)
	signal.Notify(guard, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(guard)
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		ctx, cancel := reviewContext(context.Background(), time.Minute)
		if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
			t.Errorf("%v did not end the review", sig)
		}
		cancel()
	}
	ctx, cancel := reviewContext(context.Background(), time.Millisecond)
	defer cancel()
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Error("the deadline did not end the review")
	}
}

// recordingReviewer has no PrepareRunRoot hook and runs a script.
type recordingReviewer struct{ script string }

func (recordingReviewer) Name() string    { return "claude" }
func (recordingReviewer) UsesStdin() bool { return true }
func (recordingReviewer) Agentic() bool   { return true }
func (r recordingReviewer) BuildCommand(o adapters.RunOptions) (string, []string, map[string]string) {
	return "/bin/sh", []string{r.script, "--model=" + o.Model, "--stage=" + o.Stage, fmt.Sprintf("--only-allowed-tools=%t", o.OnlyAllowedTools)}, map[string]string{"NIGHTGAUGE_STAGE": o.Stage}
}

// TestReviewerWithoutTheHookIsSpawnedAsBefore: the arguments are BuildCommand's,
// whose reviewer is limited to its allowed tools though the caller did not say so,
// and the environment is this process's less what StageEnvWithhold names, with
// the adapter's exports over it. The stage's output file and run id, which a
// rooted reviewer handles differently, pass through.
func TestReviewerWithoutTheHookIsSpawnedAsBefore(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "cli")
	writeStageFile(t, script, "printf '%s\\n' \"$0\" \"$@\" > '"+dir+"/argv'\nenv > '"+dir+"/env'\ncat > '"+dir+"/stdin'\n", 0o700)
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	for k, v := range map[string]string{
		"PATH": "/usr/bin:/bin", "HOME": dir, "NIGHTGAUGE_OUTPUT_FILE": "/out/dev.json", "NIGHTGAUGE_RUN_ID": reviewOuterRunID,
		"NIGHTGAUGE_STAGE": "feature-dev", "ANTHROPIC_API_KEY": "kept", "DEEPSEEK_API_KEY": "withheld", "PLAIN": "kept",
	} {
		t.Setenv(k, v)
	}
	r := recordingReviewer{script: script}
	opts := adapters.RunOptions{WorktreeDir: dir, Stage: "s", Prompt: "the prompt", OutputFile: "/o", RunID: "r"}
	if err := spawnReview(context.Background(), r, opts, filepath.Join(dir, "log")); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if got, want := read("argv"), script+"\n--model=\n--stage=s\n--only-allowed-tools=true\n"; got != want {
		t.Errorf("argv = %q, want %q", got, want)
	}
	if got := read("stdin"); got != "the prompt" {
		t.Errorf("stdin = %q", got)
	}
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(read("env")), "\n") {
		k, v, _ := strings.Cut(line, "=")
		got[k] = v
	}
	for _, shell := range []string{"PWD", "OLDPWD", "SHLVL", "_"} {
		delete(got, shell)
	}
	want := map[string]string{
		"PATH": "/usr/bin:/bin", "HOME": dir, "NIGHTGAUGE_OUTPUT_FILE": "/out/dev.json", "NIGHTGAUGE_RUN_ID": reviewOuterRunID,
		"NIGHTGAUGE_STAGE": "s", "ANTHROPIC_API_KEY": "kept", "PLAIN": "kept",
	}
	if !maps.Equal(got, want) {
		t.Errorf("env =\n  %v\nwant\n  %v", got, want)
	}
}
