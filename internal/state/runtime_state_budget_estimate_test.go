package state

import "testing"

// TestRuntimeState_BudgetEstimateIsCopied pins #4144: a snapshot or accessor
// copy of the pre-flight estimate never aliases the live runtime's.
func TestRuntimeState_BudgetEstimateIsCopied(t *testing.T) {
	t.Parallel()

	rs := NewRuntimeState("o/r", 1, "item-1", "run-1")
	if rs.Snapshot().BudgetEstimate != nil || rs.BudgetEstimateCopy() != nil {
		t.Fatal("fresh runtime carries an estimate, want nil")
	}
	rs.SetBudgetEstimate(&V2BudgetEstimate{USD: 2, Source: "historical-p75", Provider: "anthropic", CeilingUSD: 9})
	snap := rs.Snapshot()
	snap.BudgetEstimate.USD = 99
	cp := rs.BudgetEstimateCopy()
	cp.USD = 98
	if got := rs.BudgetEstimateCopy(); got == nil || got.USD != 2 || got.CeilingUSD != 9 {
		t.Errorf("live estimate = %+v, want USD 2 untouched by copies", got)
	}
}
