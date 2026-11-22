package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/selfupdate"
)

type fakeSelfUpdateScheduler struct {
	held, released, resumed, started int
	raised, resolved                 []string
}

func (f *fakeSelfUpdateScheduler) HoldAdmission(string)                        { f.held++ }
func (f *fakeSelfUpdateScheduler) DrainAdmission(string)                       { f.held++ }
func (f *fakeSelfUpdateScheduler) ReleaseAdmission()                           { f.released++ }
func (f *fakeSelfUpdateScheduler) InFlight() int                               { return 0 }
func (f *fakeSelfUpdateScheduler) ResumeAfterRestart() bool                    { return true }
func (f *fakeSelfUpdateScheduler) RaiseSelfUpdateInstallFailed(string, string) {}
func (f *fakeSelfUpdateScheduler) ResolveSelfUpdateInstallFailed(string)       {}
func (f *fakeSelfUpdateScheduler) RaiseSelfUpdateMismatch(want, detail string) {
	f.raised = append(f.raised, want)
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
	}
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
	c, _, err := newSelfUpdateController(&config.Config{}, layouttest.Repo(t), &fakeSelfUpdateScheduler{}, selfUpdateTestDeps("0.8.7"))
	if err != nil || c != nil {
		t.Fatalf("controller = %v err = %v, want none without a channel", c, err)
	}
}

func TestSelfUpdateRestartVerifiesAndRestartsTheAutonomousLoop(t *testing.T) {
	root := layouttest.Repo(t)
	writeMarker(t, root, selfupdate.Pending{Tag: "v0.8.8", Version: "0.8.8", ResumeAutonomous: true})
	sched := &fakeSelfUpdateScheduler{}
	cfg := &config.Config{SelfUpdate: &config.SelfUpdateConfig{Channel: "stable"}}
	c, _, err := newSelfUpdateController(cfg, root, sched, selfUpdateTestDeps("0.8.8"))
	if err != nil || c == nil {
		t.Fatalf("controller: %v", err)
	}
	ok, err := c.VerifyPending(context.Background(), selfupdate.RunningVerifier{Running: "0.8.8"})
	if !ok || err != nil {
		t.Fatalf("VerifyPending = %v, %v", ok, err)
	}
	if sched.resumed != 0 || sched.started != 1 || sched.held != 0 || len(sched.resolved) != 1 {
		t.Errorf("scheduler = %+v, want started once (never Resume: it resets the breaker and failure counters), never held, card resolved", sched)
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
