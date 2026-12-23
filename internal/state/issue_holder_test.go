package state

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/hometest"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/runstate"
)

// otherSelf stands in for "this process" so the test's own live PID reads as
// another process's (#3937).
const otherSelf = -1

func TestLiveIssueHolder_LiveSidecarForIssueIsHeld(t *testing.T) {
	root := layouttest.Repo(t)
	writeSidecar(t, root, 3937, os.Getpid(), mustRunID(t))
	h, held, err := liveIssueHolder(root, 3937, otherSelf)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if !held || h.PID != os.Getpid() || h.Source != "current-run" {
		t.Fatalf("live sidecar for #3937 not reported: held=%v holder=%+v", held, h)
	}
}

func TestLiveIssueHolder_DeadSidecarIsNotHeld(t *testing.T) {
	root := layouttest.Repo(t)
	writeSidecar(t, root, 3937, 0, mustRunID(t))
	if _, held, err := liveIssueHolder(root, 3937, otherSelf); err != nil || held {
		t.Fatalf("dead sidecar reported as holder: held=%v err=%v", held, err)
	}
}

func TestLiveIssueHolder_OtherIssueIsNotHeld(t *testing.T) {
	root := layouttest.Repo(t)
	writeSidecar(t, root, 42, os.Getpid(), mustRunID(t))
	if _, held, err := liveIssueHolder(root, 3937, otherSelf); err != nil || held {
		t.Fatalf("sidecar for #42 reported as holding #3937: held=%v err=%v", held, err)
	}
}

func TestLiveIssueHolder_OwnPIDIsNotHeld(t *testing.T) {
	root := layouttest.Repo(t)
	writeSidecar(t, root, 3937, os.Getpid(), mustRunID(t))
	if _, held, err := LiveIssueHolder(root, 3937); err != nil || held {
		t.Fatalf("own sidecar reported as another holder: held=%v err=%v", held, err)
	}
}

func TestIssueHolder_Describe(t *testing.T) {
	if got := (IssueHolder{PID: 7, Daemon: true}).Describe(); got != "the nightgauge daemon (pid 7)" {
		t.Errorf("daemon describe = %q", got)
	}
	if got := (IssueHolder{PID: 7}).Describe(); got != "another process (pid 7)" {
		t.Errorf("process describe = %q", got)
	}
}

func TestLiveIssueHolder_RunStateRunningIsHeldPausedIsNot(t *testing.T) {
	root := layouttest.Repo(t)
	dir, err := layout.CheckoutDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runstate.MarkRunning(dir, runstate.MarkRunningOptions{IssueNumber: 3937, Branch: "feat/3937-x"}); err != nil {
		t.Fatalf("mark running: %v", err)
	}
	h, held, err := liveIssueHolder(root, 3937, otherSelf)
	if err != nil || !held || h.Source != "run-state" || h.PID != os.Getpid() {
		t.Fatalf("running run-state not held: held=%v holder=%+v err=%v", held, h, err)
	}
	if _, held, _ := liveIssueHolder(root, 42, otherSelf); held {
		t.Error("running run-state for #3937 reported as holding #42")
	}
	if _, err := runstate.MarkPaused(dir, "test", nil); err != nil {
		t.Fatalf("mark paused: %v", err)
	}
	if _, held, err := liveIssueHolder(root, 3937, otherSelf); err != nil || held {
		t.Fatalf("paused run must stay resumable: held=%v err=%v", held, err)
	}
}

func TestLiveIssueHolder_UnparseableSidecarIsAnError(t *testing.T) {
	root := layouttest.Repo(t)
	if err := os.WriteFile(layouttest.CheckoutPath(t, root, "current-run.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, held, err := liveIssueHolder(root, 3937, otherSelf); err == nil || held {
		t.Fatalf("corrupt sidecar must be inconclusive: held=%v err=%v", held, err)
	}
}

func TestLiveIssueHolder_RelativeRootIsAnError(t *testing.T) {
	if _, held, err := LiveIssueHolder("relative", 3937); err == nil || held {
		t.Fatalf("relative root: held=%v err=%v", held, err)
	}
}

// A corrupt sidecar must not hide a live holder found by the rest of the scan.
func TestLiveIssueHolder_UnparseableSidecarDoesNotHideLiveRunState(t *testing.T) {
	root := layouttest.Repo(t)
	if err := os.WriteFile(layouttest.CheckoutPath(t, root, "current-run.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir, err := layout.CheckoutDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runstate.MarkRunning(dir, runstate.MarkRunningOptions{IssueNumber: 3937, Branch: "feat/3937-x"}); err != nil {
		t.Fatalf("mark running: %v", err)
	}
	h, held, err := liveIssueHolder(root, 3937, otherSelf)
	if err != nil || !held || h.Source != "run-state" {
		t.Fatalf("live run-state hidden by corrupt sidecar: held=%v holder=%+v err=%v", held, h, err)
	}
}

// The serve lease probe must lock under the test's state root, never the
// operator's real <STATE>/serve (#4302). This test pins its own root, so it
// does not cover the package TestMain; TestStatePackageIsolatesHome does.
func TestLiveIssueHolder_ServeLockStaysInTestState(t *testing.T) {
	stateDir := layouttest.StateHome(t)
	root := layouttest.Repo(t)
	writeSidecar(t, root, 3937, os.Getpid(), mustRunID(t))
	if _, _, err := liveIssueHolder(root, 3937, otherSelf); err != nil {
		t.Fatalf("scan: %v", err)
	}
	serveDir, err := runstate.ServeSidecarDir()
	if err != nil || filepath.Dir(serveDir) != stateDir {
		t.Fatalf("ServeSidecarDir = %q, %v; want a child of %q", serveDir, err, stateDir)
	}
	base := strings.TrimSuffix(runstate.ServeSidecarName(root), ".json")
	if _, err := os.Stat(filepath.Join(serveDir, base+".lock")); err != nil {
		t.Fatalf("serve lease lock not under test state: %v", err)
	}
}

// Every test in this package resolves <STATE> inside the isolated HOME, so
// none can reach the operator's machine state (#4302).
func TestStatePackageIsolatesHome(t *testing.T) {
	if hometest.Home == "" {
		t.Fatal("hometest.Isolate did not run: internal/state needs its TestMain")
	}
	st, err := layout.StateHome()
	if err != nil {
		t.Fatalf("StateHome: %v", err)
	}
	rel, err := filepath.Rel(hometest.Home, st)
	if err != nil || !filepath.IsLocal(rel) {
		t.Fatalf("StateHome %q is outside isolated HOME %q", st, hometest.Home)
	}
}
