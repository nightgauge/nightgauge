package orchestrator

import (
	"context"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

func newGatedFixture(t *testing.T) (*Scheduler, *AutonomousScheduler) {
	t.Helper()
	s := newDequeueExcludeFixture(t, nil)
	as := NewAutonomousScheduler(s, nil, nil, nil, DefaultAutonomousConfig(), layouttest.Repo(t))
	as.trustGateOverride = allWritersGate()
	t.Cleanup(as.drainBackground)
	return s, as
}

// BEHAVIOURAL RED-PROOF: refuse every dequeue under a hold and the drain
// waits for a dispatch that can never start.
func TestAnAdmittedAutonomousItemStillDequeuesDuringADrain(t *testing.T) {
	t.Parallel()
	s, as := newGatedFixture(t)
	as.mu.Lock()
	as.state.Running = []RunningItem{{Repo: "Org/repo", Number: 601}}
	as.mu.Unlock()
	s.QueueAddItem(
		QueueItem{Repo: "Org/repo", IssueNumber: 601, Title: "dispatched before the drain"},
		QueueItem{Repo: "Org/repo", IssueNumber: 602, Title: "new"},
	)
	as.DrainAdmission("draining")
	got := s.DequeueIndependent(t.Context(), 5, nil)
	if len(got) != 1 || got[0].IssueNumber != 601 {
		t.Fatalf("dequeued %+v, want exactly the admitted #601", got)
	}
}

func TestRunQueueLeavesARefusedItemWaiting(t *testing.T) {
	t.Parallel()
	s, as := newGatedFixture(t)
	s.QueueAddItem(QueueItem{Repo: "Org/repo", IssueNumber: 603, Title: "waits"})
	as.HoldAdmission("did not verify")
	summary, err := s.RunQueue(t.Context())
	if err != nil || len(summary.Outcomes) != 0 {
		t.Fatalf("RunQueue = %+v, %v, want nothing consumed", summary, err)
	}
	if item := s.queueItemUnlocked("Org/repo", 603); item == nil || item.Status == QueueStatusDropped || item.Status == "processing" {
		t.Fatalf("item = %+v, want it waiting", item)
	}
}

func TestReleasingTheLastHoldAnnouncesTheQueue(t *testing.T) {
	t.Parallel()
	s, as := newGatedFixture(t)
	var announced atomic.Int32
	got := make(chan struct{}, 4)
	s.OnQueueChanged(func(QueueState) { announced.Add(1); got <- struct{}{} })
	as.HoldAdmission("did not verify")
	as.DrainAdmission("draining")
	as.ReleaseDrain()
	if announced.Load() != 0 {
		t.Fatal("announced while a hold stands")
	}
	as.ReleaseHold()
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("releasing the last hold emitted no queue.changed")
	}
}

func TestSealRefusesEvenAnAdmittedRun(t *testing.T) {
	t.Parallel()
	_, as := newGatedFixture(t)
	as.DrainAdmission("draining")
	restore, err := as.Quiesce(t.Context())
	if err != nil || restore == nil {
		t.Fatalf("Quiesce = %v", err)
	}
	as.mu.Lock()
	as.state.Running = []RunningItem{{Repo: "Org/repo", Number: 604}}
	as.mu.Unlock()
	if release, err := as.AdmitRun("Org/repo", 604); err == nil {
		release()
		t.Fatal("a start slipped between the last count and the restart")
	}
	restore()
}

type recordingUpdater struct{ revoked atomic.Int32 }

func (r *recordingUpdater) VerifyInstalled(context.Context) (bool, error) { return false, nil }
func (r *recordingUpdater) RevokeResume()                                 { r.revoked.Add(1) }

func TestPauseAndStopRevokeTheResumeIntent(t *testing.T) {
	t.Parallel()
	_, as := newGatedFixture(t)
	u := &recordingUpdater{}
	as.SetSelfUpdate(u)
	as.Stop() // no loop is up
	if u.revoked.Load() != 1 {
		t.Fatal("a Stop with no loop up did not revoke the resume intent")
	}
	as.Pause("operator", "user")
	if u.revoked.Load() != 2 {
		t.Fatal("a Pause did not revoke the resume intent")
	}
}

// Quiesce ends the loop, deferred calls included, and a failed exec brings it
// back as it was.
//
// BEHAVIOURAL RED-PROOF: exec without a Quiesce and the sleep assertion is
// still held at the restart.
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGhUnreachable)
// and sets the environment (via stubCaffeinate).
func TestQuiesceJoinsTheLoopAndRestoresIt(t *testing.T) {
	stubReconcileGhUnreachable(t)
	as, _ := newRepoHaltScheduler(t)
	as.scheduler = &Scheduler{}
	as.config.RefinementEnabled = false
	as.HoldAdmission("nothing dispatches in this test")
	stubCaffeinate(t)
	assertion := &SleepAssertion{goos: "darwin", absPath: filepath.Join(t.TempDir(), "missing"), lookPath: exec.LookPath}
	as.sleepAssertion = assertion
	t.Cleanup(assertion.Stop)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := as.Start(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !assertion.Status().Held && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !assertion.Status().Held {
		t.Fatal("setup: the loop holds no sleep assertion")
	}
	var restore func()
	for restore == nil && time.Now().Before(deadline) {
		var err error
		if restore, err = as.Quiesce(ctx); err != nil {
			t.Fatal(err)
		}
		if restore == nil {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if restore == nil {
		t.Fatalf("never quiesced: %v", as.InFlight())
	}
	if as.IsRunning() || assertion.Status().Held {
		t.Fatalf("running=%v held=%v: the assertion must be released before exec", as.IsRunning(), assertion.Status().Held)
	}
	if !as.ResumeAfterRestart() {
		t.Error("a quiesce revoked the resume intent")
	}
	if err := as.Start(ctx); err == nil {
		t.Error("Start brought the loop up over a quiesce")
	}

	restore()
	if !as.IsRunning() {
		t.Fatal("a failed exec left the loop down")
	}
	as.Stop()
	if !as.WaitStopped(10 * time.Second) {
		t.Fatal("the restored loop does not stop")
	}
}

func TestRunRefSame(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		a, b RunRef
		want bool
	}{
		{RunRef{"acme/web", 1}, RunRef{"acme/web", 1}, true},
		{RunRef{"Acme/Web", 1}, RunRef{"acme/web", 1}, true},
		{RunRef{"web", 1}, RunRef{"acme/web", 1}, true},
		{RunRef{"", 1}, RunRef{"acme/web", 1}, true},
		{RunRef{"other/web", 1}, RunRef{"acme/web", 1}, false},
		{RunRef{"api", 1}, RunRef{"acme/web", 1}, false},
		{RunRef{"acme/web", 2}, RunRef{"acme/web", 1}, false},
	} {
		if c.a.same(c.b) != c.want || c.b.same(c.a) != c.want {
			t.Errorf("%v same %v: want %v", c.a, c.b, c.want)
		}
	}
}

func TestAReservationThatNeverRegistersLapses(t *testing.T) {
	t.Parallel()
	_, as := newGatedFixture(t)
	if err := as.ReserveRun("Org/repo", 605); err != nil {
		t.Fatal(err)
	}
	as.admission.mu.Lock()
	for id, r := range as.admission.reserved {
		r.until = time.Now().Add(-time.Second)
		as.admission.reserved[id] = r
	}
	as.admission.mu.Unlock()
	if busy := as.InFlight(); len(busy) != 0 {
		t.Fatalf("InFlight = %v: a start that never happened wedges the drain", busy)
	}
}

func TestQuiesceChangesNothingWhileWorkIsInFlight(t *testing.T) {
	t.Parallel()
	_, as := newGatedFixture(t)
	release, err := as.AdmitRun("Org/repo", 606)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if restore, err := as.Quiesce(t.Context()); restore != nil || err != nil {
		t.Fatalf("Quiesce = %v over work in flight", err)
	}
	if as.admissionHoldReason() != "" {
		t.Fatal("left the gate sealed")
	}
}
