package ipc

import (
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/intelligence/learning"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/state"
)

// #3687: every recorded row says why the run ended and where it stopped.
func TestLearningOutcomeFor_TerminalKindAndFailedStage(t *testing.T) {
	t.Run("review capped", func(t *testing.T) {
		rec := state.V2RunRecord{IssueNumber: 7, Outcome: "failed",
			TerminalFailureKind: orchestrator.TerminalKindReviewCapReached,
			Stages:              map[string]state.V2StageDetail{"feature-validate": {Status: "failed"}}}
		o, d := learningOutcomeFor(rec, issueClassification{}, orchestrator.SizeResolution{}, nil, "acme/widget", time.Now())
		if d != outcomeRecord {
			t.Fatalf("decision = %s", d)
		}
		if o.TerminalKind != orchestrator.TerminalKindReviewCapReached || o.FailedStage != "feature-validate" {
			t.Errorf("terminalKind=%q failedStage=%q", o.TerminalKind, o.FailedStage)
		}
	})
	t.Run("pre-dispatch", func(t *testing.T) {
		rec := state.V2RunRecord{IssueNumber: 7, Outcome: "failed"}
		o, _ := learningOutcomeFor(rec, issueClassification{}, orchestrator.SizeResolution{}, nil, "acme/widget", time.Now())
		if o.FailedStage != orchestrator.FailedStagePreDispatch || o.TerminalKind != orchestrator.TerminalKindSubagentCrash {
			t.Errorf("failedStage=%q terminalKind=%q", o.FailedStage, o.TerminalKind)
		}
	})
	t.Run("success", func(t *testing.T) {
		rec := state.V2RunRecord{IssueNumber: 7, Outcome: "complete"}
		res := orchestrator.SizeResolution{Size: "XS", Source: orchestrator.SizeSourceLabel}
		o, _ := learningOutcomeFor(rec, issueClassification{ComplexityScore: 1}, res, nil, "acme/widget", time.Now())
		if o.TerminalKind != orchestrator.TerminalKindSuccess || o.FailedStage != "" {
			t.Errorf("terminalKind=%q failedStage=%q", o.TerminalKind, o.FailedStage)
		}
		// Same resolution, same helper as the scheduler writer.
		if o.PredictedSize != "small" || o.PredictedSize5 != orchestrator.OutcomePredictedSize5(res, 1) || o.PredictedSize5 != "XS" {
			t.Errorf("predicted %q / %q", o.PredictedSize, o.PredictedSize5)
		}
	})
}

func TestOutcomeApplyMeasuredSize(t *testing.T) {
	lines := 10
	var o learning.Outcome
	orchestrator.OutcomeApplyMeasuredSize(&o, "", &lines)
	if o.ActualSize != "small" || o.ActualSize5 != "XS" {
		t.Errorf("sizes = %q / %q, want small / XS", o.ActualSize, o.ActualSize5)
	}
	kept := learning.Outcome{ActualSize: "medium"}
	orchestrator.OutcomeApplyMeasuredSize(&kept, "", &lines)
	if kept.ActualSize != "medium" || kept.ActualSize5 != "XS" {
		t.Errorf("record-supplied ActualSize not kept: %q / %q", kept.ActualSize, kept.ActualSize5)
	}
	var none learning.Outcome
	orchestrator.OutcomeApplyMeasuredSize(&none, "", nil)
	if none.ActualSize != "" || none.ActualSize5 != "" {
		t.Errorf("unmeasured row sized: %q / %q", none.ActualSize, none.ActualSize5)
	}
}
