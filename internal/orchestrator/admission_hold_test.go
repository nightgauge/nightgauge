package orchestrator

import (
	"context"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/judgment"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/review"
)

func TestAdmissionHoldCountsInFlightAndIsLiftedByResume(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	as.mu.Lock()
	as.state.Status = "running"
	as.state.Running = []RunningItem{{Repo: "octocat/acme", Number: 1}}
	as.state.RefinementRunning = []RefinementItem{{Repo: "octocat/acme", Number: 2}}
	as.mu.Unlock()

	if got := as.InFlight(); got != 2 {
		t.Errorf("InFlight = %d, want 2 (a pipeline run and a refinement run)", got)
	}
	as.HoldAdmission("self-update: draining for v1.2.3")
	as.mu.Lock()
	held := as.admissionHoldReasonLocked()
	status := as.state.Status
	as.mu.Unlock()
	if held == "" || status != "running" {
		t.Fatalf("hold = %q status = %q: a hold must not touch the fleet status", held, status)
	}

	as.Resume()
	as.mu.Lock()
	held = as.admissionHoldReasonLocked()
	as.mu.Unlock()
	if held != "" {
		t.Error("Resume must lift a self-update hold")
	}
}

func TestSelfUpdateMismatchCardRaisesAndRetracts(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	as.RaiseSelfUpdateMismatch("v1.2.3", "the running binary is 1.2.2, want 1.2.3")
	var card *attention.DecisionRequest
	for _, r := range openRequests(t, as) {
		if r.Producer == producerSelfUpdateMismatch {
			r := r
			card = &r
		}
	}
	if card == nil || card.Severity != attention.SeverityBlockingFleet || card.FindOption("resume") == nil {
		t.Fatalf("card = %+v, want a blocking_fleet card with a resume option", card)
	}
	as.ResolveSelfUpdateMismatch("the daemon restarted into v1.2.3 and it verified")
	got, _, err := as.Attention().Get(card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Lifecycle.State != attention.StateAutoResolved {
		t.Errorf("state = %q, want auto_resolved", got.Lifecycle.State)
	}
}

// TestAdmissionHoldStopsDispatchUntilReleased drives the real runCycle: a held
// scheduler with Ready work dispatches nothing, and dispatches once released.
//
// BEHAVIOURAL RED-PROOF: delete the admissionHoldReasonLocked guard in
// runCycle and the first assertion fails.
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGhUnreachable).
func TestAdmissionHoldStopsDispatchUntilReleased(t *testing.T) {
	stubReconcileGhUnreachable(t)
	as, dispatched := newRepoHaltScheduler(t)

	as.HoldAdmission("self-update: draining for v1.2.3")
	as.runCycle(context.Background())
	as.drainBackground()
	if len(*dispatched) != 0 {
		t.Fatalf("dispatched %v while admission was held", *dispatched)
	}

	as.ReleaseAdmission()
	as.runCycle(context.Background())
	as.drainBackground()
	if len(*dispatched) == 0 {
		t.Fatal("nothing dispatched after the hold was released")
	}
	// Releasing twice is a no-op.
	as.ReleaseAdmission()
}

// TestAdmissionHoldStopsRefinementAdmission pins the refinement gate: a held
// cycle returns before it scans.
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGhUnreachable).
func TestAdmissionHoldStopsRefinementAdmission(t *testing.T) {
	stubReconcileGhUnreachable(t)
	as, _ := newRepoHaltScheduler(t)
	as.HoldAdmission("self-update: draining")
	as.runRefinementCycle(context.Background())
	as.mu.Lock()
	scanned := as.state.LastRefinementScanAt
	as.mu.Unlock()
	if scanned != "" {
		t.Errorf("refinement scanned at %s while admission was held", scanned)
	}
}

// TestDrainHoldSurvivesResumeAndBlocksTheDispatchSite pins the drain's hold
// (#3477): Resume (the IPC autonomous.start path) does not lift it, and a
// dispatch that got past runCycle's top-of-cycle gate still admits nothing.
//
// BEHAVIOURAL RED-PROOF: delete the hold check in enqueueItem and the
// dispatch assertion fails; drop the pinned branch in Resume and the hold
// assertion fails.
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGhUnreachable).
func TestDrainHoldSurvivesResumeAndBlocksTheDispatchSite(t *testing.T) {
	stubReconcileGhUnreachable(t)
	as, dispatched := newRepoHaltScheduler(t)
	as.DrainAdmission("self-update: draining for v1.2.3")
	as.Resume()
	as.mu.Lock()
	held := as.admissionHoldReasonLocked()
	as.mu.Unlock()
	if held == "" {
		t.Fatal("Resume lifted a drain's hold: a run admitted now is cut off by the restart")
	}
	as.enqueueItem(context.Background(), CandidateItem{Repo: "acme/web", Number: 10, Title: "web work"})
	as.drainBackground()
	as.mu.Lock()
	running := len(as.state.Running)
	as.mu.Unlock()
	if len(*dispatched) != 0 || running != 0 {
		t.Fatalf("dispatched %v (running %d) under a drain hold", *dispatched, running)
	}
	// A restart failure turns it into an ordinary hold, which Resume lifts.
	as.HoldAdmission("self-update: restart failed")
	as.Resume()
	as.mu.Lock()
	held = as.admissionHoldReasonLocked()
	as.mu.Unlock()
	if held != "" {
		t.Error("Resume must lift an ordinary hold")
	}
}

func TestInFlightCountsBackgroundWorkButNotTheRefinementLoop(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	release := make(chan struct{})
	as.bgResident.Add(1)
	as.goTracked(func(context.Context) { defer as.bgResident.Add(-1); <-release })
	if got := as.InFlight(); got != 0 {
		t.Errorf("InFlight = %d with only a resident loop, want 0", got)
	}
	as.goTracked(func(context.Context) { <-release })
	if got := as.InFlight(); got != 1 {
		t.Errorf("InFlight = %d with one board write in flight, want 1", got)
	}
	close(release)
	as.waitBackground()
}

func TestResumeAfterRestartOnlyForADispatchingFleet(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	if as.ResumeAfterRestart() {
		t.Error("a scheduler whose loop is not up must not be resumed after a restart")
	}
}

// TestReviewCapStartsAJudgment pins the third judgment trigger (#3477).
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGhUnreachable).
func TestReviewCapStartsAJudgment(t *testing.T) {
	stubReconcileGhUnreachable(t)
	as, _ := twoIssueRepoScheduler(t)
	as.workspaceRoot = layouttest.Repo(t) // a checkout that can hold the record
	p := &stubJudgment{}
	as.SetJudgment(p)
	addRunning(as, "acme/web", 10, "first")
	as.NotifyComplete("acme/web", 10, false, false, "", review.CapMarker+" stopped at the round cap")
	as.drainBackground()
	// A second cap on the same issue is left for the owner: judgment is
	// once per issue, so a release cannot buy another review loop.
	addRunning(as, "acme/web", 10, "first")
	as.NotifyComplete("acme/web", 10, false, false, "", review.CapMarker+" stopped at the round cap again")
	as.drainBackground()
	calls := p.calls()
	if len(calls) != 1 || !strings.Contains(calls[0], string(judgment.EventReviewCap)) {
		t.Fatalf("judgment calls = %d, want exactly one review_cap event across two caps", len(calls))
	}
}
