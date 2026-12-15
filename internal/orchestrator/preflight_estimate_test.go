package orchestrator

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/platform"
	"github.com/nightgauge/nightgauge/internal/state"
)

type wholeRunFixture struct {
	Cases []struct {
		Name     string              `json:"name"`
		Size     string              `json:"size"`
		Planned  map[string]string   `json:"planned"`
		Runs     []completedRunCost  `json:"runs"`
		Expected wholeRunCalibration `json:"expected"`
	} `json:"cases"`
}

func loadWholeRunFixture(t *testing.T) wholeRunFixture {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "whole_run_calibration.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f wholeRunFixture
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Cases) == 0 {
		t.Fatal("fixture has no cases")
	}
	return f
}

// TestComputeWholeRunCalibration_SharedFixture is the Go half of the parity
// test (#3496): packages/nightgauge/tests/utils/wholeRunCalibration.test.ts
// asserts the same fixture against the TS implementation.
func TestComputeWholeRunCalibration_SharedFixture(t *testing.T) {
	t.Parallel()

	for _, tc := range loadWholeRunFixture(t).Cases {
		t.Run(tc.Name, func(t *testing.T) {
			got := computeWholeRunCalibration(tc.Runs, tc.Size, tc.Planned)
			want := tc.Expected
			if got.Source != want.Source || got.SampleCount != want.SampleCount {
				t.Fatalf("got %s/%d, want %s/%d", got.Source, got.SampleCount, want.Source, want.SampleCount)
			}
			if (got.CostUSD == nil) != (want.CostUSD == nil) ||
				(got.CostUSD != nil && math.Abs(*got.CostUSD-*want.CostUSD) > 1e-9) {
				t.Fatalf("costUsd = %v, want %v", ptrStr(got.CostUSD), ptrStr(want.CostUSD))
			}
		})
	}
}

func ptrStr(f *float64) string {
	if f == nil {
		return "null"
	}
	b, _ := json.Marshal(*f)
	return string(b)
}

func sizeP(s string) *string { return &s }

func costRun(cost float64, size string, models map[string]string, day int) completedRunCost {
	return completedRunCost{TotalCostUSD: cost, SizeLabel: sizeP(size), StageModels: models,
		RecordedAt: time.Date(2026, 11, day, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)}
}

func TestModelBand_MirrorsTierBands(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		"claude-opus-5-5": "opus", "Sonnet": "sonnet", "claude-haiku-5-5": "haiku",
		"claude-fable-5-2": "fable", "gpt-5.6-sol": "gpt-5.6-sol",
	} {
		if got := modelBand(in); got != want {
			t.Errorf("modelBand(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestWholeRunEstimate_OnlyWhenRoutingCannotNarrow: the scheduler has no
// planned routing before a run, so it sends the size cohort's p75 only when
// no routing the extension could plan would narrow that cohort.
func TestWholeRunEstimate_OnlyWhenRoutingCannotNarrow(t *testing.T) {
	t.Parallel()

	opus := map[string]string{"feature-dev": "claude-opus-5-5"}
	sonnet := map[string]string{"feature-dev": "claude-sonnet-5-5"}
	haiku := map[string]string{"feature-dev": "claude-haiku-5-5"}

	t.Run("small cohort qualifies", func(t *testing.T) {
		runs := []completedRunCost{costRun(1, "M", opus, 1), costRun(2, "M", opus, 2), costRun(3, "M", opus, 3), costRun(4, "M", opus, 4)}
		usd, ok := wholeRunEstimate(runs, "M")
		if !ok || usd != 3 {
			t.Fatalf("got %v,%v want 3,true", usd, ok)
		}
	})
	t.Run("five runs sharing a routing could narrow", func(t *testing.T) {
		var runs []completedRunCost
		for d := 1; d <= 5; d++ {
			runs = append(runs, costRun(float64(d), "M", opus, d))
		}
		runs = append(runs, costRun(50, "M", haiku, 6))
		if usd, ok := wholeRunEstimate(runs, "M"); ok {
			t.Fatalf("sent %v; the extension would narrow to the opus runs", usd)
		}
	})
	t.Run("no routing shared by five runs", func(t *testing.T) {
		runs := []completedRunCost{
			costRun(1, "M", opus, 1), costRun(2, "M", opus, 2), costRun(3, "M", sonnet, 3),
			costRun(4, "M", sonnet, 4), costRun(5, "M", haiku, 5), costRun(6, "M", haiku, 6),
		}
		usd, ok := wholeRunEstimate(runs, "M")
		if !ok || usd != 5 {
			t.Fatalf("got %v,%v want 5,true", usd, ok)
		}
	})
	t.Run("runs over different stage sets can share one routing", func(t *testing.T) {
		both := map[string]string{"feature-dev": "claude-opus-5-5", "feature-planning": "claude-sonnet-5-5"}
		runs := []completedRunCost{
			costRun(1, "M", opus, 1), costRun(2, "M", opus, 2), costRun(3, "M", opus, 3),
			costRun(4, "M", both, 4), costRun(5, "M", both, 5),
		}
		if usd, ok := wholeRunEstimate(runs, "M"); ok {
			t.Fatalf("sent %v; planning {opus, sonnet} matches all five runs", usd)
		}
	})
	t.Run("runs over different stage sets that conflict", func(t *testing.T) {
		planSonnet := map[string]string{"feature-dev": "claude-opus-5-5", "feature-planning": "claude-sonnet-5-5"}
		planHaiku := map[string]string{"feature-dev": "claude-opus-5-5", "feature-planning": "claude-haiku-5-5"}
		runs := []completedRunCost{
			costRun(1, "M", opus, 1), costRun(2, "M", opus, 2), costRun(3, "M", planSonnet, 3),
			costRun(4, "M", planHaiku, 4), costRun(5, "M", sonnet, 5),
		}
		// Any assignment matches at most the two opus-only runs plus one of
		// the two planning variants: three, below the routing minimum.
		usd, ok := wholeRunEstimate(runs, "M")
		if !ok || usd != 4 {
			t.Fatalf("got %v,%v want 4,true", usd, ok)
		}
	})
	t.Run("too many routing assignments omits the estimate", func(t *testing.T) {
		var runs []completedRunCost
		bands := []string{"opus", "sonnet", "haiku", "fable"}
		// Seven stages with four bands each: 4^7 assignments, over the cap,
		// though no two runs share a routing.
		for i := 0; i < 7; i++ {
			m := map[string]string{}
			for st := 0; st < 7; st++ {
				m[fmt.Sprintf("stage-%d", st)] = bands[(i+st)%4]
			}
			runs = append(runs, costRun(float64(i+1), "M", m, i+1))
		}
		if usd, ok := wholeRunEstimate(runs, "M"); ok {
			t.Fatalf("sent %v past the enumeration cap; want it omitted", usd)
		}
	})
	t.Run("no size or too few runs", func(t *testing.T) {
		runs := []completedRunCost{costRun(1, "M", opus, 1), costRun(2, "M", opus, 2)}
		if _, ok := wholeRunEstimate(runs, "M"); ok {
			t.Error("two runs qualified")
		}
		if _, ok := wholeRunEstimate(runs, ""); ok {
			t.Error("an unsized run got an estimate")
		}
	})
}

// TestCompletedRunCosts_ReadsCompletedPricedRuns mirrors getCompletedRunCosts'
// filter over real history records: completed, priced run records only, most
// recent first, an unlabelled run's size nil.
func TestCompletedRunCosts_ReadsCompletedPricedRuns(t *testing.T) {
	t.Parallel()

	root := layouttest.Repo(t)
	hw := state.NewHistoryWriter(root)
	base := time.Now().UTC().Add(-time.Hour)
	write := func(id, recordType, outcome string, cost float64, size string, minute int) {
		rec := state.V2RunRecord{RecordType: recordType, RunID: id, IssueNumber: 1, Outcome: outcome,
			RecordedAt: base.Add(time.Duration(minute) * time.Minute).Format(time.RFC3339Nano),
			Tokens: state.V2Tokens{EstimatedCostUSD: cost, PerStage: map[string]state.V2StageTokens{
				"feature-dev": {Model: "opus"}, "pr-create": {}}}}
		if size != "" {
			rec.Size = sizeP(size)
		}
		if err := hw.WriteRecord(rec); err != nil {
			t.Fatal(err)
		}
	}
	write("r1", "run", "complete", 2, "M", 1)
	write("r2", "run", "failed", 3, "M", 2)
	write("r3", "run", "complete", 0, "M", 3)
	write("r4", "run", "complete", 4, "", 4)
	write("r5", "outcome", "complete", 5, "M", 5)

	rows := completedRunCosts(root)
	if len(rows) != 2 {
		t.Fatalf("rows = %+v, want the two completed priced runs", rows)
	}
	if rows[0].TotalCostUSD != 4 || rows[0].SizeLabel != nil {
		t.Errorf("first row = %+v, want r4 (most recent), unlabelled", rows[0])
	}
	if rows[1].TotalCostUSD != 2 || rows[1].SizeLabel == nil || *rows[1].SizeLabel != "M" {
		t.Errorf("second row = %+v, want r1 of size M", rows[1])
	}
	for _, r := range rows {
		if len(r.StageModels) != 1 || r.StageModels["feature-dev"] != "opus" {
			t.Errorf("stage models = %v, want only the dispatched stage", r.StageModels)
		}
	}
}

func TestStampPreflightEstimate(t *testing.T) {
	t.Parallel()

	opus := map[string]string{"feature-dev": "opus"}
	runs := []completedRunCost{costRun(1, "S", opus, 1), costRun(2, "S", opus, 2), costRun(3, "S", opus, 3)}
	var ev platform.PipelineEvent
	stampPreflightEstimate(&ev, preflightBudgetEstimate(runs, "S", "anthropic", 10))
	if ev.EstimatedCostUsd == nil || *ev.EstimatedCostUsd != 3 || ev.EstimateBasis != "historical-p75" {
		t.Fatalf("event = %v/%q, want 3/historical-p75", ptrStr(ev.EstimatedCostUsd), ev.EstimateBasis)
	}
	var none platform.PipelineEvent
	stampPreflightEstimate(&none, preflightBudgetEstimate(runs, "M", "anthropic", 10))
	if none.EstimatedCostUsd != nil || none.EstimateBasis != "" {
		t.Fatalf("no cohort still stamped %v/%q", ptrStr(none.EstimatedCostUsd), none.EstimateBasis)
	}
}

func TestPreflightBudgetEstimate(t *testing.T) {
	t.Parallel()

	opus := map[string]string{"feature-dev": "opus"}
	runs := []completedRunCost{costRun(1, "S", opus, 1), costRun(2, "S", opus, 2), costRun(3, "S", opus, 3)}
	est := preflightBudgetEstimate(runs, "S", "anthropic", 25)
	if est == nil || est.USD != 3 || est.Source != "historical-p75" || est.Provider != "anthropic" || est.CeilingUSD != 25 {
		t.Fatalf("estimate = %+v, want 3/historical-p75/anthropic/25", est)
	}
	if got := preflightBudgetEstimate(runs, "M", "anthropic", 25); got != nil {
		t.Errorf("non-qualifying cohort = %+v, want nil", got)
	}
	if got := preflightBudgetEstimate(runs, "", "anthropic", 25); got != nil {
		t.Errorf("unsized run = %+v, want nil", got)
	}
}
