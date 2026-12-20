package orchestrator

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/judgment"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/review"
	"github.com/nightgauge/nightgauge/internal/selfupdate"
)

// BEHAVIOURAL RED-PROOF: clear the standing hold in Resume, as it used to,
// and the last assertion fails.
func TestAdmissionHoldCountsInFlightAndOutlivesResume(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	as.mu.Lock()
	as.state.Status = "running"
	as.state.Running = []RunningItem{{Repo: "octocat/acme", Number: 1}}
	as.state.RefinementRunning = []RefinementItem{{Repo: "octocat/acme", Number: 2}}
	as.mu.Unlock()

	if got := as.InFlight(); len(got) != 2 {
		t.Errorf("InFlight = %v, want 2 (a pipeline run and a refinement run)", got)
	}
	as.HoldAdmission("self-update: draining for v1.2.3")
	as.mu.Lock()
	held := as.admissionHoldReason()
	status := as.state.Status
	as.mu.Unlock()
	if held == "" || status != "running" {
		t.Fatalf("hold = %q status = %q: a hold must not touch the fleet status", held, status)
	}

	as.Resume()
	as.mu.Lock()
	held = as.admissionHoldReason()
	as.mu.Unlock()
	if held == "" {
		t.Error("Resume lifted the standing hold: autonomous.start calls it, and that verifies nothing")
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
	if card == nil || card.Severity != attention.SeverityBlockingFleet || len(card.Options) != 1 ||
		card.Options[0].Verb != attention.VerbSelfUpdateVerifyInstalled {
		t.Fatalf("card = %+v, want a blocking_fleet card whose only option verifies the installed build", card)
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
// BEHAVIOURAL RED-PROOF: delete the admissionHoldReason guard in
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

	as.ReleaseHold()
	as.runCycle(context.Background())
	as.drainBackground()
	if len(*dispatched) == 0 {
		t.Fatal("nothing dispatched after the hold was released")
	}
	// Releasing twice is a no-op.
	as.ReleaseHold()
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
// dispatch assertion fails; clear admissionDrain in Resume and the hold
// assertion fails.
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGhUnreachable).
func TestDrainHoldSurvivesResumeAndBlocksTheDispatchSite(t *testing.T) {
	stubReconcileGhUnreachable(t)
	as, dispatched := newRepoHaltScheduler(t)
	as.DrainAdmission("self-update: draining for v1.2.3")
	as.Resume()
	as.mu.Lock()
	held := as.admissionHoldReason()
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
	// A restart failure replaces it with the standing hold, which only
	// verification lifts.
	as.HoldAdmission("self-update: restart failed")
	as.ReleaseDrain()
	as.Resume()
	as.mu.Lock()
	held = as.admissionHoldReason()
	as.mu.Unlock()
	if held == "" {
		t.Error("Resume lifted the standing hold")
	}
}

func TestInFlightCountsBackgroundWorkButNotTheRefinementLoop(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	release := make(chan struct{})
	as.bgResident.Add(1)
	as.goTracked(func(context.Context) { defer as.bgResident.Add(-1); <-release })
	if got := as.InFlight(); len(got) != 0 {
		t.Errorf("InFlight = %v with only a resident loop, want 0", got)
	}
	as.goTracked(func(context.Context) { <-release })
	if got := as.InFlight(); len(got) != 1 {
		t.Errorf("InFlight = %v with one board write in flight, want 1", got)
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

// updateMachine is the self-update's outside world: one published build, an
// installer and a verifier that fail as told.
type updateMachine struct {
	version    string
	installErr error
	verifyErr  error
}

func (m *updateMachine) Newest(context.Context, string) (selfupdate.Build, bool, error) {
	v, err := selfupdate.ParseVersion(m.version)
	return selfupdate.Build{Tag: "v" + m.version, Version: v}, err == nil, err
}

func (m *updateMachine) Install(context.Context, selfupdate.Build) (string, error) {
	if m.installErr != nil {
		return "", m.installErr
	}
	return "/opt/nightgauge", nil
}

func (m *updateMachine) Verify(context.Context, selfupdate.Pending) error { return m.verifyErr }

func (m *updateMachine) Installed(context.Context) (string, string, error) {
	return m.version, "/opt/nightgauge", m.verifyErr
}

// TestFailedInstallOnTheSchedulerKeepsAnEarlierHold is the review's standing
// finding on the real scheduler (#3477): with a mismatch or failed-restart
// hold and its card open, a failed install of a later build dispatches
// nothing and leaves the card; with no prior hold it resumes.
//
// BEHAVIOURAL RED-PROOF: make ReleaseDrain clear the standing hold too (the one
// release it replaced) and both held cases fail.
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGhUnreachable).
func TestFailedInstallOnTheSchedulerKeepsAnEarlierHold(t *testing.T) {
	stubReconcileGhUnreachable(t)
	ctx := context.Background()
	for _, c := range []struct {
		name    string
		arrange func(t *testing.T, c *selfupdate.Controller, m *updateMachine)
		held    bool
	}{
		{"mismatch", func(t *testing.T, c *selfupdate.Controller, m *updateMachine) {
			if err := c.Marker.Write(selfupdate.Pending{Tag: "v0.8.7-rc.21", Version: "0.8.7-rc.21"}); err != nil {
				t.Fatal(err)
			}
			m.verifyErr = errors.New("the bundled binary is stale")
			if ok, _ := c.VerifyPending(ctx, m); ok {
				t.Fatal("setup: verified")
			}
		}, true},
		{"failed restart", func(t *testing.T, c *selfupdate.Controller, _ *updateMachine) {
			if got, _ := c.Check(ctx); got != selfupdate.OutcomeRestartFailed {
				t.Fatalf("setup: outcome = %s", got)
			}
		}, true},
		{"no prior hold", func(*testing.T, *selfupdate.Controller, *updateMachine) {}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			as, dispatched := newRepoHaltScheduler(t)
			root := layouttest.Repo(t)
			as.attention = newAttentionStore(root)
			m := &updateMachine{version: "0.8.7-rc.21"}
			ctrl := &selfupdate.Controller{
				Channel: selfupdate.ChannelRC, Current: "0.8.7-rc.20",
				Resolver: m, Admission: as, Installer: m,
				Marker:          selfupdate.Marker{Path: filepath.Join(root, "pending.json")},
				Restart:         func(context.Context, string) error { return errors.New("exec failed") },
				RaiseMismatch:   as.RaiseSelfUpdateMismatch,
				ResolveMismatch: as.ResolveSelfUpdateMismatch,
			}
			c.arrange(t, ctrl, m)

			m.version, m.installErr = "0.8.7-rc.22", errors.New("checksum mismatch")
			if got, _ := ctrl.Check(ctx); got != selfupdate.OutcomeInstallFailed {
				t.Fatalf("outcome = %s, want install_failed", got)
			}
			cardOpen := false
			for _, r := range openRequests(t, as) {
				cardOpen = cardOpen || (r.Producer == producerSelfUpdateMismatch && !r.Lifecycle.State.IsTerminal())
			}
			as.runCycle(ctx)
			as.drainBackground()
			if c.held {
				if !cardOpen || len(*dispatched) != 0 {
					t.Fatalf("card open = %v, dispatched %v: the hold and its card must both stand", cardOpen, *dispatched)
				}
				return
			}
			if cardOpen || len(*dispatched) == 0 {
				t.Fatalf("card open = %v, dispatched %v: a failed install with no prior hold resumes", cardOpen, *dispatched)
			}
		})
	}
}

func TestResumeTouchesNeitherHold(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	as.HoldAdmission("self-update: v1.2.3 did not verify")
	as.DrainAdmission("self-update: draining for v1.2.4")
	as.Resume()
	if as.admission.standing == "" || as.admission.drain == "" {
		t.Errorf("standing = %q drain = %q: Resume touches neither", as.admission.standing, as.admission.drain)
	}

	as.ReleaseHold()
	if as.admissionHoldReason() == "" {
		t.Error("ReleaseHold lifted the drain")
	}
}
