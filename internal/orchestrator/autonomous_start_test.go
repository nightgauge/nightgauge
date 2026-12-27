package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

// stopJoinTimeout detects a hung loop; it is not a latency budget. Under -race
// shard load the loop's exit can take seconds, so the bound is generous (#3864).
const stopJoinTimeout = 30 * time.Second

// joinLoop waits for the loop in short slices that add up to stopJoinTimeout.
// A machine short of memory can suspend the whole test process for longer than
// one timer, which then expires before the loop has had a chance to run; in
// slices, a suspension of any length uses up only one of them.
func joinLoop(as *AutonomousScheduler) bool {
	const slices = 60
	for range slices {
		if as.WaitStopped(stopJoinTimeout / slices) {
			return true
		}
	}
	return false
}

func newStartTestScheduler(t *testing.T) (*AutonomousScheduler, string) {
	t.Helper()
	root := layouttest.Repo(t)
	cfg := DefaultAutonomousConfig()
	cfg.MaxConcurrent = 1
	cfg.RefinementEnabled = false
	sched := NewScheduler(nil, SchedulerConfig{WorkspaceRoot: root})
	as := NewAutonomousScheduler(sched, nil, nil, nil, cfg, root)
	t.Cleanup(func() {
		as.Stop()
		if !joinLoop(as) {
			t.Errorf("loop still running at cleanup")
		}
		deadline := time.Now().Add(stopJoinTimeout)
		for as.BackgroundInFlight() > 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
	})
	return as, root
}

// Start claims the loop before it returns (#2891): a `go Run` left a window in
// which Stop() was a no-op and the loop came up afterwards.
func TestStartClaimsSynchronously(t *testing.T) {
	t.Parallel()

	as, _ := newStartTestScheduler(t)
	if err := as.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !as.IsRunning() {
		t.Fatal("IsRunning() must be true the moment Start returns")
	}
}

func TestStartThenStopIsJoinedByWaitStopped(t *testing.T) {
	t.Parallel()

	as, root := newStartTestScheduler(t)
	if err := as.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	as.Stop()
	if !joinLoop(as) {
		t.Fatal("the loop did not stop after Stop")
	}
	if as.IsRunning() {
		t.Fatal("IsRunning() true after WaitStopped")
	}
	dir, err := layout.CheckoutDir(root)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, layout.CheckoutAutonomous, "state.json"))
	if err != nil {
		t.Fatalf("read persisted state: %v", err)
	}
	var st AutonomousState
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	if st.Status != "stopped" {
		t.Fatalf("persisted status = %q, want stopped", st.Status)
	}
}

func TestStartWhileRunningReturnsErrAlreadyRunning(t *testing.T) {
	t.Parallel()

	as, _ := newStartTestScheduler(t)
	if err := as.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	first := as.loopDone
	if err := as.Start(context.Background()); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second Start = %v, want ErrAlreadyRunning", err)
	}
	if as.loopDone != first {
		t.Fatal("a rejected Start must not replace the running loop's join channel")
	}
}

func TestWaitStoppedZeroValue(t *testing.T) {
	t.Parallel()

	if !(&AutonomousScheduler{}).WaitStopped(time.Millisecond) {
		t.Fatal("WaitStopped on a never-started scheduler must return true")
	}
}

// stopRequestedDuringStartup reports a requested Stop and drains the stop
// token from stopCh (#3864).
func TestStopRequestedDuringStartupDrainsStopCh(t *testing.T) {
	t.Parallel()

	as, _ := newStartTestScheduler(t)
	as.mu.Lock()
	if err := as.claimRunLocked(); err != nil {
		as.mu.Unlock()
		t.Fatalf("claimRunLocked: %v", err)
	}
	as.mu.Unlock()
	defer func() {
		as.mu.Lock()
		as.setRunningLocked(false)
		as.mu.Unlock()
	}()

	if reason, stop := as.stopRequestedDuringStartup(false); stop {
		t.Fatalf("no stop requested: got (%q, true)", reason)
	}

	as.Stop()
	if reason, stop := as.stopRequestedDuringStartup(false); !stop || reason != "stopped" {
		t.Fatalf("after Stop: got (%q, %v), want (stopped, true)", reason, stop)
	}
	select {
	case <-as.stopCh:
		t.Fatal("stopCh still holds the stop token after the startup check")
	default:
	}
	select {
	case <-as.stopRefinementCh:
		t.Fatal("stopRefinementCh still holds the stop token with no refinement loop to read it")
	default:
	}
}

// A Stop sent before runLoop reaches its main select exits at the first
// startup checkpoint: no initial scan runs, the persisted status is stopped,
// and no stop token is left behind (#3864).
func TestRunLoopExitsAtStartupCheckpointOnStop(t *testing.T) {
	t.Parallel()

	as, root := newStartTestScheduler(t)
	as.mu.Lock()
	if err := as.claimRunLocked(); err != nil {
		as.mu.Unlock()
		t.Fatalf("claimRunLocked: %v", err)
	}
	as.mu.Unlock()
	as.Stop()

	if err := as.runLoop(context.Background()); err != nil {
		t.Fatalf("runLoop: %v", err)
	}
	as.mu.Lock()
	cycles, running := as.state.CyclesRun, as.running
	as.mu.Unlock()
	if cycles != 0 {
		t.Fatalf("CyclesRun = %d, want 0: the initial scan ran despite the stop", cycles)
	}
	if running {
		t.Fatal("still running after runLoop returned")
	}
	select {
	case <-as.stopCh:
		t.Fatal("stopCh still holds the stop token")
	default:
	}
	select {
	case <-as.stopRefinementCh:
		t.Fatal("stopRefinementCh still holds the stop token: the next Run's refinement loop would exit at once")
	default:
	}
	dir, err := layout.CheckoutDir(root)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, layout.CheckoutAutonomous, "state.json"))
	if err != nil {
		t.Fatalf("read persisted state: %v", err)
	}
	var st AutonomousState
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	if st.Status != "stopped" {
		t.Fatalf("persisted status = %q, want stopped", st.Status)
	}
}

// Once the refinement goroutine is running, the startup check must leave
// Stop's stopRefinementCh token for that goroutine to consume, or the
// refinement loop never exits (#3864).
func TestStopRequestedDuringStartupLeavesRefinementTokenWhenStarted(t *testing.T) {
	t.Parallel()

	as, _ := newStartTestScheduler(t)
	as.mu.Lock()
	if err := as.claimRunLocked(); err != nil {
		as.mu.Unlock()
		t.Fatalf("claimRunLocked: %v", err)
	}
	as.mu.Unlock()
	defer func() {
		as.mu.Lock()
		as.setRunningLocked(false)
		as.mu.Unlock()
	}()

	as.Stop()
	if _, stop := as.stopRequestedDuringStartup(true); !stop {
		t.Fatal("stop not reported")
	}
	select {
	case <-as.stopRefinementCh:
	default:
		t.Fatal("stopRefinementCh token was drained although the refinement loop is running to read it")
	}
}
