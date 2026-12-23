package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/orchestrator/recovery"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"
)

func savedCompletedStages(t *testing.T, stateDir string, issue int) []state.PipelineStage {
	t.Helper()
	found, err := state.FindPersistedStatesForIssue(stateDir, issue)
	if err != nil || len(found) != 1 {
		t.Errorf("FindPersistedStatesForIssue: %d snapshots, err=%v", len(found), err)
		return nil
	}
	var names []state.PipelineStage
	for _, sr := range found[0].CompletedStages {
		names = append(names, sr.Stage)
	}
	return names
}

// The scheduler's rewind un-books the origin stage too, not only the stage it
// re-dispatches (#2844): while feature-dev runs again, the saved snapshot must
// not claim feature-validate is complete.
func TestRunPipeline_BacktrackResetsEveryReplayedStage(t *testing.T) {
	t.Parallel()

	root := gitWorkspace(t)
	runner := &runIDCapturingRunner{}
	s := newRunIdentityTestScheduler(t, root, runner)
	s.retryEngine = NewRetryEngine(RetryConfig{MaxBacktracks: 1, MaxEscalationsPerStage: 0})

	const issue = 2844
	stateDir := layouttest.PipelineDir(t, root)
	var atDev [][]state.PipelineStage

	runner.onStage = func() {
		calls := runner.captured()
		switch calls[len(calls)-1].Stage {
		case state.StageFeatureDev:
			atDev = append(atDev, savedCompletedStages(t, stateDir, issue))
		case state.StageFeatureValidate:
			data, err := json.Marshal(FeedbackContext{
				SchemaVersion: "1.0",
				IssueNumber:   issue,
				Signals: []FeedbackSignal{{
					SignalType:           "IMPLEMENTATION_REVISION_NEEDED",
					EmittedByStage:       string(state.StageFeatureValidate),
					BacktrackTargetStage: string(state.StageFeatureDev),
					Rationale:            "validation found a defect",
					Severity:             "blocking",
				}},
			})
			if err != nil {
				t.Errorf("marshal feedback: %v", err)
				return
			}
			path := filepath.Join(stateDir, fmt.Sprintf("feedback-%d.json", issue))
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Errorf("write feedback: %v", err)
			}
		}
	}

	s.runPipeline(context.Background(), types.BoardItem{
		Number: issue, Repo: "nightgauge/nightgauge", ID: "item-2844",
	})

	if len(atDev) < 2 {
		t.Fatalf("feature-dev was dispatched %d time(s), want a re-dispatch", len(atDev))
	}
	for _, stage := range []state.PipelineStage{state.StageFeatureDev, state.StageFeatureValidate} {
		if slices.Contains(atDev[1], stage) {
			t.Errorf("at the re-dispatch the saved snapshot lists %s as complete: %v", stage, atDev[1])
		}
	}
	if !slices.Contains(atDev[1], state.StageFeaturePlanning) {
		t.Errorf("feature-planning, before the target, lost its completion: %v", atDev[1])
	}
}

// The file on disk is reset by the rewind itself, before any stage begins.
func TestRecordRunBacktrack_SavesTheResetAtOnce(t *testing.T) {
	t.Parallel()

	root := gitWorkspace(t)
	stateDir := layouttest.PipelineDir(t, root)
	rs := state.NewRuntimeState("nightgauge/nightgauge", 2844, "", "01a2a0ad-5894-7f23-a3c9-c205e3330798")
	for _, stage := range []state.PipelineStage{
		state.StageIssuePickup, state.StageFeaturePlanning, state.StageFeatureDev,
		state.StageFeatureValidate, state.StagePRCreate, state.StagePRMerge,
	} {
		rs.BeginStage(stage)
		rs.CompleteStageWithCost(0, 1, 1, 0, 0)
	}
	if err := persistPipelineState(rs, root); err != nil {
		t.Fatal(err)
	}
	recordRunBacktrack(rs, root, 2844, state.StagePRMerge, state.StageFeaturePlanning, "X", "")
	want := []state.PipelineStage{state.StageIssuePickup}
	if got := savedCompletedStages(t, stateDir, 2844); !slices.Equal(got, want) {
		t.Errorf("saved completedStages = %v, want %v", got, want)
	}
}

// resumeAtPlanning is a recovery action that sends a failed feature-dev
// straight back to feature-planning, as abandoned-commit-recoverable does for
// its own target.
type resumeAtPlanning struct{}

func (resumeAtPlanning) Name() string        { return "resume-at-planning" }
func (resumeAtPlanning) Description() string { return "test action" }
func (resumeAtPlanning) Matches(f recovery.StageFailure) bool {
	return f.Stage == state.StageFeatureDev
}
func (resumeAtPlanning) Execute(context.Context, recovery.StageFailure) recovery.RecoveryResult {
	return recovery.RecoveryResult{
		Action:               "resume-at-planning",
		FollowUp:             recovery.FollowUpStageCanResume,
		BacktrackTargetStage: string(state.StageFeaturePlanning),
	}
}

// The recovery-resume rewind is recorded on the run like the others.
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGhUnreachable).
func TestRunPipeline_RecoveryResumeRecordsTheBacktrack(t *testing.T) {
	stubReconcileGhUnreachable(t)
	root := gitWorkspace(t)
	runner := newStallStageRunner(map[state.PipelineStage]int{state.StageFeatureDev: 1}, "boom")
	s := buildStallTestScheduler(t, root, runner)
	s.WithRecoveryRegistry(recovery.New(1, resumeAtPlanning{}))
	var recorded []state.BacktrackEvent
	s.OnPipelineComplete(func(_ string, _ int, rt *state.RuntimeState, _ bool) {
		recorded = rt.Snapshot().Backtracks
	})
	s.runPipeline(context.Background(), types.BoardItem{
		Number: 2845, Repo: "nightgauge/test", ID: "item-2845",
	})
	if len(recorded) != 1 || recorded[0].SignalType != "resume-at-planning" ||
		recorded[0].FromStage != "feature-dev" || recorded[0].ToStage != "feature-planning" {
		t.Errorf("recorded backtracks = %+v, want one feature-dev to feature-planning", recorded)
	}
}
