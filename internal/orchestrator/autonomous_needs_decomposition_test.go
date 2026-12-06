package orchestrator

import (
	"context"
	"sync"
	"testing"

	"github.com/nightgauge/nightgauge/internal/depgraph"
	gh "github.com/nightgauge/nightgauge/internal/github"
)

// Regression suite for #3698: completeRun moves a needs_decomposition run to
// Backlog, and only that parked kind.

type parkedMove struct {
	project int
	issue   int
	status  string
}

type parkedMoveRecorder struct {
	mu    sync.Mutex
	moves []parkedMove
}

func (r *parkedMoveRecorder) snapshot() []parkedMove {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]parkedMove(nil), r.moves...)
}

func parkedRun(t *testing.T, kind, detail string) *parkedMoveRecorder {
	t.Helper()
	as := heldTestScheduler(t)
	as.repos = []depgraph.RepoConfig{{Owner: "acme", Name: "app", Project: 7}}
	rec := &parkedMoveRecorder{}
	as.parkedMoveStatus = func(_ context.Context, _, _ string, project int, _ gh.OwnerType, issue int, status string) error {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		rec.moves = append(rec.moves, parkedMove{project, issue, status})
		return nil
	}
	addRunning(as, "acme/app", 3698, "Oversized plan")
	as.completeRun("acme/app", 3698, runCompletion{TerminalKind: kind, FailureDetail: detail})
	as.drainBackground()
	if len(as.state.Failed) != 1 || as.state.Failed[0].Kind != kind {
		t.Fatalf("failed=%+v, want one %s entry", as.state.Failed, kind)
	}
	return rec
}

// Serial: swaps package var reconcileExecGh (via heldTestScheduler).
func TestCompleteRun_NeedsDecompositionMovesToBacklog(t *testing.T) {
	rec := parkedRun(t, TerminalKindNeedsDecomposition, gateDetail(t))
	got := rec.snapshot()
	want := parkedMove{project: 7, issue: 3698, status: "Backlog"}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("moves = %+v, want exactly [%+v]", got, want)
	}
}

// Serial: swaps package var reconcileExecGh (via heldTestScheduler).
func TestCompleteRun_OtherParkedKindNotMovedToBacklog(t *testing.T) {
	rec := parkedRun(t, TerminalKindContextWindowExceeded, "context window exceeded")
	if got := rec.snapshot(); len(got) != 0 {
		t.Fatalf("moves = %+v, want none for %s", got, TerminalKindContextWindowExceeded)
	}
}
