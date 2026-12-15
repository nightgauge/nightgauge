package orchestrator

import (
	"testing"

	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"
)

// TestRecordV2History_CarriesPreflightBudgetEstimate drives the scheduler's
// run-record writer (#4144): a run dispatched with a pre-flight estimate
// records it as budget_estimate, and a run without one records no block.
func TestRecordV2History_CarriesPreflightBudgetEstimate(t *testing.T) {
	t.Parallel()

	const repo = "nightgauge/nightgauge"
	root := gitWorkspace(t)
	s := &Scheduler{}

	estimated := state.NewRuntimeState(repo, 4144, "item-4144", testRunID())
	estimated.BeginStage(state.StagePRMerge)
	estimated.SetBudgetEstimate(&state.V2BudgetEstimate{
		USD: 4.5, Source: "historical-p75", Provider: "anthropic", CeilingUSD: 20,
	})
	s.recordV2History(types.BoardItem{Number: 4144, Repo: repo, Title: "t"}, estimated.Snapshot(),
		true, root, 3, "standard", "", nil, nil)
	got := findHistoryRecord(t, root, 4144).BudgetEstimate
	if got == nil || got.USD != 4.5 || got.Source != "historical-p75" ||
		got.Provider != "anthropic" || got.CeilingUSD != 20 {
		t.Errorf("budget_estimate = %+v, want 4.5/historical-p75/anthropic/20", got)
	}

	bare := state.NewRuntimeState(repo, 4145, "item-4145", testRunID())
	bare.BeginStage(state.StagePRMerge)
	s.recordV2History(types.BoardItem{Number: 4145, Repo: repo, Title: "t"}, bare.Snapshot(),
		true, root, 3, "standard", "", nil, nil)
	if got := findHistoryRecord(t, root, 4145).BudgetEstimate; got != nil {
		t.Errorf("unestimated run recorded budget_estimate %+v, want none", got)
	}
}

// TestPreflightProvider_PrefersRequestedPin: a run pinned by a remote request
// to another adapter is estimated, and recorded, under that adapter's provider,
// not the run default's (#4144).
func TestPreflightProvider_PrefersRequestedPin(t *testing.T) {
	t.Parallel()
	s := &Scheduler{}
	rt := state.NewRuntimeState("o/r", 1, "", "")
	if got := s.preflightProvider(rt); got != "" {
		t.Fatalf("no adapter: provider = %q, want empty", got)
	}
	rt.SetRequestedPin("codex", "")
	if got := s.preflightProvider(rt); got != "openai" {
		t.Fatalf("codex pin: provider = %q, want openai", got)
	}
}
