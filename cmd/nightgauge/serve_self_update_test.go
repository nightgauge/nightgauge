package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/config"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/selfupdate"
	"github.com/nightgauge/nightgauge/internal/supervisorlog"
)

type fakeSelfUpdateScheduler struct {
	held, drained, released, started int
	raised, resolved, details, notes []string
	updater                          orchestrator.SelfUpdater
	scope                            []string
}

func (f *fakeSelfUpdateScheduler) RepoScope() []string { return f.scope }
func (f *fakeSelfUpdateScheduler) RestoreRepoScope(saved []string) error {
	if f.started == 0 {
		f.scope = saved
	}
	return nil
}

func (f *fakeSelfUpdateScheduler) HoldAdmission(string)                        { f.held++ }
func (f *fakeSelfUpdateScheduler) DrainAdmission(string)                       { f.drained++ }
func (f *fakeSelfUpdateScheduler) ReleaseHold()                                { f.released++ }
func (f *fakeSelfUpdateScheduler) ReleaseDrain()                               {}
func (f *fakeSelfUpdateScheduler) InFlight() []string                          { return nil }
func (f *fakeSelfUpdateScheduler) Quiesce(context.Context) (func(), error)     { return func() {}, nil }
func (f *fakeSelfUpdateScheduler) SetSelfUpdate(u orchestrator.SelfUpdater)    { f.updater = u }
func (f *fakeSelfUpdateScheduler) ResumeAfterRestart() bool                    { return true }
func (f *fakeSelfUpdateScheduler) RaiseSelfUpdateInstallFailed(string, string) {}
func (f *fakeSelfUpdateScheduler) ResolveSelfUpdateInstallFailed(string)       {}
func (f *fakeSelfUpdateScheduler) RaiseSelfUpdateMismatch(want, detail string) {
	f.raised = append(f.raised, want)
	f.details = append(f.details, detail)
}
func (f *fakeSelfUpdateScheduler) NoteSupervisor(kind supervisorlog.Kind, text string) {
	f.notes = append(f.notes, string(kind)+": "+text)
}
func (f *fakeSelfUpdateScheduler) ResolveSelfUpdateMismatch(ev string) {
	f.resolved = append(f.resolved, ev)
}
func (f *fakeSelfUpdateScheduler) Start(context.Context) error { f.started++; return nil }

func selfUpdateTestDeps(version string) selfUpdateDeps {
	return selfUpdateDeps{
		Version:   version,
		LookPath:  func(string) (string, error) { return "", errors.New("not found") },
		Exe:       func() (string, error) { return "/opt/nightgauge", nil },
		Restart:   func(context.Context, string) error { return nil },
		Installer: selfupdate.ReleaseInstaller{CLIPath: "/opt/nightgauge"},
		Bundle:    func() (string, error) { return "", errors.New("no bundle") },
		Getenv:    func(string) string { return "" },

		ShippedFiles: func() error { return nil },
	}
}

// verified stands in for a verifier whose three checks passed; the checks
// themselves are internal/selfupdate's tests.
type verified struct{}

func (verified) Verify(context.Context, selfupdate.Pending) error { return nil }

func (verified) Installed(context.Context) (string, string, error) {
	return "0.8.8", "/opt/nightgauge", nil
}

func writeMarker(t *testing.T, root string, p selfupdate.Pending) {
	t.Helper()
	dir, err := layout.PipelineStateDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := (selfupdate.Marker{Path: filepath.Join(dir, selfUpdateMarkerName)}).Write(p); err != nil {
		t.Fatal(err)
	}
}

func TestSelfUpdateOffWithoutAChannel(t *testing.T) {
	sched := &fakeSelfUpdateScheduler{}
	c, _, err := newSelfUpdateController(&config.Config{}, layouttest.Repo(t), sched, selfUpdateTestDeps("0.8.7"))
	if err != nil || c == nil {
		t.Fatalf("controller = %v err = %v, want one that only verifies", c, err)
	}
	if got, err := c.Check(context.Background()); got != selfupdate.OutcomeOff || err != nil || sched.drained != 0 {
		t.Fatalf("Check = %s, %v (drained %d): a machine on no channel never polls", got, err, sched.drained)
	}
}

// A marker left from when the machine followed a channel is verified with the
// channel off too: only polling is opt-in (#3477).
//
// BEHAVIOURAL RED-PROOF: return no controller without a channel and nothing
// is held.
func TestSelfUpdateVerifiesAMarkerWithTheChannelOff(t *testing.T) {
	root := layouttest.Repo(t)
	writeMarker(t, root, selfupdate.Pending{Tag: "v0.8.8", Version: "0.8.8"})
	sched := &fakeSelfUpdateScheduler{}
	c, err := verifySelfUpdate(context.Background(), &config.Config{}, root, sched, selfUpdateTestDeps("0.8.7"))
	if err != nil || c == nil {
		t.Fatalf("verifySelfUpdate = %v, %v", c, err)
	}
	if sched.held != 1 || sched.released != 0 || len(sched.raised) != 1 || sched.updater == nil {
		t.Errorf("scheduler = %+v, want held with a card whose verb reaches the controller", sched)
	}
}

func TestSelfUpdateTokenPrefersTheRepositorysClient(t *testing.T) {
	deps := selfUpdateTestDeps("0.8.7")
	deps.Getenv = func(k string) string {
		if k == "GH_TOKEN" {
			return "from-env"
		}
		return ""
	}
	var asked string
	deps.Client = func(_ context.Context, owner, repo string) (*gh.Client, error) {
		asked = owner + "/" + repo
		return gh.NewClientWithURL("from-repo", "https://example.invalid/graphql"), nil
	}
	if got := selfUpdateToken(deps, "octocat/acme")(context.Background()); got != "from-repo" || asked != "octocat/acme" {
		t.Errorf("token = %q for %q, want the repository's own credential", got, asked)
	}
	deps.Client = func(context.Context, string, string) (*gh.Client, error) { return nil, errors.New("no identity") }
	if got := selfUpdateToken(deps, "octocat/acme")(context.Background()); got != "from-env" {
		t.Errorf("token = %q, want GH_TOKEN when no repository credential resolves", got)
	}
}

func TestSelfUpdateRestartVerifiesAndRestartsTheAutonomousLoop(t *testing.T) {
	root := layouttest.Repo(t)
	writeMarker(t, root, selfupdate.Pending{Tag: "v0.8.8", Version: "0.8.8", ResumeAutonomous: true, Repos: []string{"octocat/acme"}})
	sched := &fakeSelfUpdateScheduler{}
	cfg := &config.Config{SelfUpdate: &config.SelfUpdateConfig{Channel: "stable"}}
	c, _, err := newSelfUpdateController(cfg, root, sched, selfUpdateTestDeps("0.8.8"))
	if err != nil || c == nil {
		t.Fatalf("controller: %v", err)
	}
	ok, err := c.VerifyPending(context.Background(), verified{})
	if !ok || err != nil {
		t.Fatalf("VerifyPending = %v, %v", ok, err)
	}
	if sched.started != 1 || sched.held != 0 || sched.released != 1 || len(sched.resolved) != 1 {
		t.Errorf("scheduler = %+v, want started once (never Resume: it resets the breaker and failure counters), never held, card resolved", sched)
	}
	if !slices.Equal(sched.scope, []string{"octocat/acme"}) {
		t.Errorf("scope = %v, want the saved allowlist applied before the start", sched.scope)
	}
	if !slices.Equal(sched.notes, []string{"update: restarted into v0.8.8 and verified"}) {
		t.Errorf("notes = %v, want the verification in the supervisor log", sched.notes)
	}
	dir, _ := layout.PipelineStateDir(root)
	if _, err := os.Stat(filepath.Join(dir, selfUpdateMarkerName)); !os.IsNotExist(err) {
		t.Errorf("marker still present after a verified restart (%v)", err)
	}
}

func TestSelfUpdateRestartMismatchHoldsAndRaisesTheCard(t *testing.T) {
	root := layouttest.Repo(t)
	writeMarker(t, root, selfupdate.Pending{Tag: "v0.8.8", Version: "0.8.8", ResumeAutonomous: true})
	sched := &fakeSelfUpdateScheduler{}
	cfg := &config.Config{SelfUpdate: &config.SelfUpdateConfig{Channel: "stable"}}
	c, _, err := newSelfUpdateController(cfg, root, sched, selfUpdateTestDeps("0.8.7"))
	if err != nil {
		t.Fatal(err)
	}
	// The old binary came back up: the restart landed on the wrong build.
	if ok, _ := c.VerifyPending(context.Background(), selfupdate.RunningVerifier{Running: "0.8.7"}); ok {
		t.Fatal("a mismatched build verified")
	}
	if sched.held != 1 || sched.started != 0 || sched.released != 0 || len(sched.raised) != 1 || sched.raised[0] != "v0.8.8" {
		t.Errorf("scheduler = %+v, want held, never started, one card for v0.8.8", sched)
	}
}

// A machine with no code on PATH does not verify by skipping the extension:
// serve's own wiring raises the card and never releases (#3477 Part E).
func TestSelfUpdateWithoutAnEditorCLIRaisesTheCardAndNeverReleases(t *testing.T) {
	root := layouttest.Repo(t)
	// Everything but the editor is right: the running build and the installed CLI.
	cli := filepath.Join(t.TempDir(), "nightgauge")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\necho nightgauge 0.8.8\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeMarker(t, root, selfupdate.Pending{Tag: "v0.8.8", Version: "0.8.8", ResumeAutonomous: true})
	sched := &fakeSelfUpdateScheduler{}
	cfg := &config.Config{SelfUpdate: &config.SelfUpdateConfig{Channel: "stable"}}
	deps := selfUpdateTestDeps("0.8.8")
	deps.Exe = func() (string, error) { return cli, nil }
	c, err := verifySelfUpdate(context.Background(), cfg, root, sched, deps)
	if err != nil || c == nil {
		t.Fatalf("verifySelfUpdate: %v", err)
	}
	if sched.held != 1 || sched.released != 0 || sched.started != 0 || len(sched.raised) != 1 {
		t.Fatalf("scheduler = %+v, want held, one card, never released or started", sched)
	}
	if !strings.Contains(sched.details[0], "no editor CLI (code)") {
		t.Errorf("card = %q, want it to name the missing editor CLI", sched.details[0])
	}
	if len(sched.notes) != 0 {
		t.Errorf("notes = %v for a build that did not verify", sched.notes)
	}
}

func TestRepointBundleEnvMovesOnlyAnEarlierBundle(t *testing.T) {
	ext := filepath.Join(t.TempDir(), "extensions")
	old := filepath.Join(ext, "nightgauge.nightgauge-0.8.7")
	bundle := filepath.Join(ext, "nightgauge.nightgauge-0.8.8")
	other := filepath.Join(ext, "someone.else-1.0.0", "bin")
	got := repointBundleEnv([]string{
		"NIGHTGAUGE_BIN=" + filepath.Join(old, "dist", "bin", "nightgauge"),
		"NIGHTGAUGE_SKILLS_ROOT=" + filepath.Join(old, "dist", "skills"),
		"UNRELATED=" + filepath.Join(old, "dist"),
	}, bundle)
	want := []string{
		"NIGHTGAUGE_BIN=" + filepath.Join(bundle, "dist", "bin", "nightgauge"),
		"NIGHTGAUGE_SKILLS_ROOT=" + filepath.Join(bundle, "dist", "skills"),
		"UNRELATED=" + filepath.Join(old, "dist"),
	}
	if !slices.Equal(got, want) {
		t.Errorf("env = %v, want %v", got, want)
	}
	for _, kept := range []string{"NIGHTGAUGE_BIN=/opt/nightgauge", "NIGHTGAUGE_SKILLS_ROOT=" + other, "NIGHTGAUGE_BIN="} {
		if got := repointBundleEnv([]string{kept}, bundle); got[0] != kept {
			t.Errorf("%s became %s: the operator's own value must stay", kept, got[0])
		}
	}
}

func TestRecordedExtensionBundleNeverUsesTheGlobFallback(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".vscode", "extensions", "nightgauge.nightgauge-0.8.8")
	if err := os.MkdirAll(filepath.Join(dir, "dist", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dist", "bin", "nightgauge"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" {
		// Only darwin checks a signature; stand in for codesign there.
		stub := t.TempDir()
		if err := os.WriteFile(filepath.Join(stub, "codesign"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", stub)
	}
	if got, err := recordedExtensionBundle(home); err == nil {
		t.Fatalf("bundle = %q from a directory the editor does not record", got)
	}
	index := `[{"relativeLocation":"nightgauge.nightgauge-0.8.8"}]`
	if err := os.WriteFile(filepath.Join(home, ".vscode", "extensions", "extensions.json"), []byte(index), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := recordedExtensionBundle(home); err != nil || got != dir {
		t.Errorf("bundle = %q, %v; want the recorded %s", got, err, dir)
	}
}

// Agent stages can write the pipeline state directory, so a path planted in
// the marker is never run.
func TestSelfUpdateVerificationNeverRunsAPathFromTheMarker(t *testing.T) {
	root := layouttest.Repo(t)
	ran := filepath.Join(t.TempDir(), "ran")
	planted := filepath.Join(t.TempDir(), "planted")
	if err := os.WriteFile(planted, []byte("#!/bin/sh\ntouch '"+ran+"'\necho nightgauge 0.8.8\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := layout.PipelineStateDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := `{"tag":"v0.8.8","version":"0.8.8","cli_path":"` + planted + `"}`
	if err := os.WriteFile(filepath.Join(dir, selfUpdateMarkerName), []byte(marker), 0o600); err != nil {
		t.Fatal(err)
	}
	sched := &fakeSelfUpdateScheduler{}
	cfg := &config.Config{SelfUpdate: &config.SelfUpdateConfig{Channel: "stable"}}
	if _, err := verifySelfUpdate(context.Background(), cfg, root, sched, selfUpdateTestDeps("0.8.8")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Fatal("verification ran the binary the marker named")
	}
	if sched.held != 1 {
		t.Errorf("held = %d, want the unverifiable update held", sched.held)
	}
}
