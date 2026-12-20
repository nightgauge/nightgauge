package orchestrator

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/supervisorlog"
)

// cascadeCard returns the cascade card's current record, or nil.
func cascadeCard(t *testing.T, as *AutonomousScheduler, id string) *attention.DecisionRequest {
	t.Helper()
	req, _, err := as.Attention().Get(id)
	if err != nil {
		t.Fatalf("Get %s: %v", id, err)
	}
	return req
}

// raiseTrippedCascade trips the breaker the way NotifyComplete does and raises
// its card, returning the card id.
func raiseTrippedCascade(t *testing.T, as *AutonomousScheduler, trippedAt string) string {
	t.Helper()
	now := time.Now()
	for i := 0; i < as.cascadeTracker.Threshold(); i++ {
		as.cascadeTracker.RecordFailure("octocat/acme", 10+i, "unclassified", now)
	}
	if !as.cascadeTracker.IsTripped() {
		t.Fatal("setup: the breaker did not trip")
	}
	as.mu.Lock()
	as.state.Status = "safety_tripped"
	as.latchMachineHaltLocked("safety_tripped", CascadePauseReason)
	as.mu.Unlock()
	as.raiseCascadePause("octocat/acme", 12, "safety:cascading-failures — 3 failures", trippedAt)
	for _, r := range openRequests(t, as) {
		if r.IdempotencyKey == keyCascadePause {
			if !r.Standing {
				t.Fatal("the cascade card must be standing so a cleared condition can retract it")
			}
			return r.ID
		}
	}
	t.Fatal("no cascade card raised")
	return ""
}

func TestCascadeCardNeverResolvedWhileTheBreakerHolds(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	id := raiseTrippedCascade(t, as, "2026-01-01T00:00:00Z")

	// Status forced back to running while the breaker is still tripped and the
	// halt still latched: the condition the card reports still holds.
	as.mu.Lock()
	as.state.Status = "running"
	as.mu.Unlock()
	as.autoResolveFleetCards()

	if got := cascadeCard(t, as, id); got.Lifecycle.State.IsTerminal() {
		t.Fatalf("card state = %q, want open while the breaker is tripped", got.Lifecycle.State)
	}
}

func TestCascadeCardNotResolvedWhileTheFleetIsPaused(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	id := raiseTrippedCascade(t, as, "2026-01-01T00:00:00Z")

	// The breaker is clear, but the operator has not resumed the fleet.
	as.cascadeTracker.Reset()
	as.mu.Lock()
	as.state.Status = "paused"
	as.mu.Unlock()
	as.autoResolveFleetCards()

	if got := cascadeCard(t, as, id); got.Lifecycle.State.IsTerminal() {
		t.Fatalf("card state = %q, want open while the fleet is paused", got.Lifecycle.State)
	}
}

func TestCascadeCardResolvedOnceWithEvidenceAfterResume(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	id := raiseTrippedCascade(t, as, "2026-01-01T00:00:00Z")

	// The operator's Resume: clears the latch, the breaker and the status.
	as.Resume()
	as.drainBackground()
	as.autoResolveFleetCards()

	got := cascadeCard(t, as, id)
	if got.Lifecycle.State != attention.StateAutoResolved {
		t.Fatalf("card state = %q, want auto_resolved once the fleet runs with the breaker clear", got.Lifecycle.State)
	}
	ev := got.Lifecycle.AutoResolved.Evidence
	for _, want := range []string{"status=running", "breaker not tripped", "0/3"} {
		if !strings.Contains(ev, want) {
			t.Errorf("evidence %q does not name %q", ev, want)
		}
	}

	// Once: a second cycle neither re-resolves nor writes a second journal entry.
	as.autoResolveFleetCards()
	entries, err := as.Attention().ReadJournal()
	if err != nil {
		t.Fatalf("ReadJournal: %v", err)
	}
	n := 0
	for _, e := range entries {
		if e.ID == id && e.Action == attention.ActionAutoResolved {
			n++
			if e.Evidence != ev {
				t.Errorf("journal evidence = %q, want %q", e.Evidence, ev)
			}
		}
	}
	if n != 1 {
		t.Errorf("auto_resolved journal entries = %d, want exactly 1", n)
	}
}

func TestCascadeCardForANewTripIsRaisedAfterTheLastOneCleared(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	first := raiseTrippedCascade(t, as, "2026-01-01T00:00:00Z")
	as.Resume()
	as.drainBackground()
	as.autoResolveFleetCards()
	if cascadeCard(t, as, first).Lifecycle.State != attention.StateAutoResolved {
		t.Fatal("setup: the first trip's card did not clear")
	}

	// A second trip must surface again rather than be absorbed by the first.
	second := raiseTrippedCascade(t, as, "2026-01-02T00:00:00Z")
	if got := cascadeCard(t, as, second); got.Lifecycle.State.IsTerminal() {
		t.Fatalf("second trip card state = %q, want open", got.Lifecycle.State)
	}
}

func TestCascadeHaltClearedNeedsEveryCondition(t *testing.T) {
	t.Parallel()
	clear := cascadeHaltObservation{Status: "running", Threshold: 3, Window: 30 * time.Minute}
	if ok, ev := cascadeHaltCleared(clear); !ok || ev == "" {
		t.Fatalf("running, unlatched, untripped: got (%v, %q), want cleared with evidence", ok, ev)
	}
	for name, obs := range map[string]cascadeHaltObservation{
		"paused":  {Status: "paused"},
		"tripped": {Status: "running", Tripped: true},
		"latched": {Status: "running", MachineHalted: true},
		"unknown": {},
	} {
		if ok, _ := cascadeHaltCleared(obs); ok {
			t.Errorf("%s: reported cleared", name)
		}
	}
}

// A trip between the observation and the resolve keeps its card, unsettled
// (criterion 8).
//
// BEHAVIOURAL RED-PROOF: retract without the generation check and the new
// trip's card is resolved on the stale evidence.
func TestCascadeTripBetweenObserveAndResolveKeepsItsCard(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	as.mu.Lock()
	as.state.Status = "running"
	as.mu.Unlock()
	generation, settled := as.cascadeTrips.Load(), as.cascadeSettled.Load()
	cleared, evidence := cascadeHaltCleared(as.observeCascadeHalt(time.Now()))
	if !cleared {
		t.Fatal("setup: not cleared")
	}

	id := raiseTrippedCascade(t, as, "2026-01-02T00:00:00Z") // the trip lands here
	as.retractCascadeCard(generation, settled, evidence)

	if got := cascadeCard(t, as, id); got.Lifecycle.State.IsTerminal() {
		t.Fatalf("card state = %q: retracted on evidence older than its trip", got.Lifecycle.State)
	}
	if as.cascadeSettled.Load() == as.cascadeTrips.Load()+1 {
		t.Fatal("stale evidence settled the new trip")
	}
}

func TestClearedCascadeCardWritesOneSupervisorLine(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	home := t.TempDir()
	as.SetSupervisorLog(supervisorlog.New(home))
	id := raiseTrippedCascade(t, as, "2026-01-03T00:00:00Z")
	as.Resume()
	as.waitBackground()
	as.autoResolveFleetCards()
	as.autoResolveFleetCards()

	got := cascadeCard(t, as, id)
	if got.Lifecycle.State != attention.StateAutoResolved || got.Lifecycle.AutoResolved.Evidence == "" {
		t.Fatalf("card = %q, want auto-resolved with its evidence", got.Lifecycle.State)
	}
	var lines int
	err := filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		lines += strings.Count(string(data), producerCascadeBreaker+" auto-resolved")
		return nil
	})
	if err != nil || lines != 1 {
		t.Fatalf("supervisor lines = %d (%v), want one", lines, err)
	}
}
