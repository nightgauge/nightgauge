package state

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

// The run record keeps the planned file list, so plan fidelity survives the
// planning context being pruned (#3081).
func TestBuildV2Record_CarriesPlannedFiles(t *testing.T) {
	root := layouttest.Repo(t)
	dir := layouttest.PipelineDir(t, root)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	planning := `{"files_to_create":["a/new.go"],"files_to_modify":["b/old.go","c/old.ts"]}`
	if err := os.WriteFile(filepath.Join(dir, "planning-77.json"), []byte(planning), 0o644); err != nil {
		t.Fatal(err)
	}
	snap := NewRuntimeState("o/r", 77, "", "")
	rec := NewHistoryWriter(root).BuildV2Record(snap, true, "", V2RunInput{}, time.Now())
	want := []string{"a/new.go", "b/old.go", "c/old.ts"}
	if !reflect.DeepEqual(rec.PlannedFiles, want) {
		t.Fatalf("planned_files = %v, want %v", rec.PlannedFiles, want)
	}

	// No planning context: the field is omitted, not invented.
	other := NewHistoryWriter(root).BuildV2Record(NewRuntimeState("o/r", 78, "", ""), true, "", V2RunInput{}, time.Now())
	if other.PlannedFiles != nil {
		t.Fatalf("planned_files without a planning context = %v", other.PlannedFiles)
	}
}

func TestRuntimeState_RecordBacktrackIsSnapshotted(t *testing.T) {
	rs := NewRuntimeState("o/r", 5, "", "")
	rs.RecordBacktrack("feature-validate", "feature-dev", "TEST_FAILURE", "red", time.Unix(0, 0))
	rs.RecordBacktrack("", "feature-dev", "x", "", time.Now()) // no from stage: ignored
	snap := rs.Snapshot()
	if len(snap.Backtracks) != 1 || snap.Backtracks[0].At != "1970-01-01T00:00:00Z" {
		t.Fatalf("snapshot backtracks = %+v", snap.Backtracks)
	}
	rs.RecordBacktrack("pr-create", "feature-dev", "", "", time.Now())
	if len(snap.Backtracks) != 1 {
		t.Fatal("snapshot shares its backtrack slice with the live state")
	}
}

// runStages books one completed attempt of each stage, one dollar each.
func runStages(rs *RuntimeState, stages ...PipelineStage) {
	for _, st := range stages {
		rs.BeginStage(st)
		rs.CompleteStageWithCost(0, 100, 10, 0, 1.0)
	}
}

func stageNames(results []StageResult) []PipelineStage {
	names := make([]PipelineStage, 0, len(results))
	for _, r := range results {
		names = append(names, r.Stage)
	}
	return names
}

func wantStages(t *testing.T, what string, got []StageResult, want ...PipelineStage) {
	t.Helper()
	if names := stageNames(got); !slices.Equal(names, want) {
		t.Errorf("%s = %v, want %v", what, names, want)
	}
}

// A backtrack un-books every stage it will repeat, in the saved snapshot and
// before any of them starts again (#2844).
func TestRecordBacktrack_ResetsReplayedStagesInTheSavedSnapshot(t *testing.T) {
	throughMerge := []PipelineStage{
		StageIssuePickup, StageFeaturePlanning, StageFeatureDev,
		StageFeatureValidate, StagePRCreate, StagePRMerge,
	}
	for _, tc := range []struct {
		from, to         PipelineStage
		ran, kept, moved []PipelineStage
	}{
		{
			from: StagePRMerge, to: StageFeaturePlanning,
			ran:   throughMerge,
			kept:  []PipelineStage{StageIssuePickup},
			moved: throughMerge[1:],
		},
		{
			from: StageFeatureValidate, to: StageFeatureDev,
			ran:   AllPipelineStages[:4],
			kept:  []PipelineStage{StageIssuePickup, StageFeaturePlanning},
			moved: []PipelineStage{StageFeatureDev, StageFeatureValidate},
		},
		{
			from: StageFeatureDev, to: StageFeatureDev,
			ran:   AllPipelineStages[:3],
			kept:  []PipelineStage{StageIssuePickup, StageFeaturePlanning},
			moved: []PipelineStage{StageFeatureDev},
		},
	} {
		t.Run(string(tc.from)+" to "+string(tc.to), func(t *testing.T) {
			dir := t.TempDir()
			rs := NewRuntimeState("o/r", 2844, "", "01a2a0ad-5894-7f23-a3c9-c205e3330798")
			runStages(rs, tc.ran...)
			rs.RecordBacktrack(string(tc.from), string(tc.to), "X", "", time.Now())
			if err := rs.Persist(dir); err != nil {
				t.Fatal(err)
			}
			snap, err := LoadSnapshotByIdentity(dir, 2844, rs.RunID)
			if err != nil {
				t.Fatal(err)
			}
			wantStages(t, "completedStages", snap.CompletedStages, tc.kept...)
			wantStages(t, "supersededStages", snap.SupersededStages, tc.moved...)

			// The attempts moved; what the run spent did not change.
			if got := len(snap.AllStageAttempts()); got != len(tc.ran) {
				t.Errorf("attempts = %d, want %d", got, len(tc.ran))
			}
			if want := float64(len(tc.ran)); snap.TotalCostUSD != want {
				t.Errorf("total cost = %v, want %v", snap.TotalCostUSD, want)
			}
			if last, ok := rs.LastCompletedStage(); !ok || last.Stage != tc.from {
				t.Errorf("LastCompletedStage = %q, %v, want %q", last.Stage, ok, tc.from)
			}
		})
	}
}

func TestRecordBacktrack_KeepsAFailedStageFailed(t *testing.T) {
	rs := NewRuntimeState("o/r", 2844, "", "")
	runStages(rs, StageIssuePickup, StageFeaturePlanning, StageFeatureDev)
	rs.BeginStage(StageFeatureValidate)
	rs.CompleteStageWithCost(1, 0, 0, 0, 0)
	rs.SetStageError(StageFeatureValidate, "tests red")
	rs.RecordBacktrack("feature-validate", "feature-dev", "X", "", time.Now())
	wantStages(t, "completedStages", rs.CompletedStages, StageIssuePickup, StageFeaturePlanning)
	if got := rs.StageErrors["feature-validate"]; got != "tests red" {
		t.Errorf("stage error = %q, want it kept", got)
	}
}

func TestRecordBacktrack_ForwardOrUnknownTargetResetsNothing(t *testing.T) {
	for _, ends := range [][2]string{
		{"feature-dev", "pr-create"}, {"feature-dev", "nope"}, {"nope", "issue-pickup"},
	} {
		rs := NewRuntimeState("o/r", 2844, "", "")
		runStages(rs, AllPipelineStages[:3]...)
		rs.RecordBacktrack(ends[0], ends[1], "X", "", time.Now())
		wantStages(t, ends[0]+" to "+ends[1], rs.CompletedStages, AllPipelineStages[:3]...)
	}
}

func TestRecordBacktrack_ResetsPastTheEventCap(t *testing.T) {
	rs := NewRuntimeState("o/r", 2844, "", "")
	for range MaxBacktracks {
		rs.RecordBacktrack("feature-validate", "feature-dev", "X", "", time.Now())
	}
	runStages(rs, StageFeatureDev, StageFeatureValidate)
	rs.RecordBacktrack("feature-validate", "feature-dev", "X", "", time.Now())
	if len(rs.Backtracks) != MaxBacktracks {
		t.Errorf("backtracks = %d, want the cap %d", len(rs.Backtracks), MaxBacktracks)
	}
	wantStages(t, "completedStages", rs.CompletedStages)
}

// A second completion of the attempt a backtrack just moved is the #230
// double-complete, and must not book the stage or its cost again.
func TestRecordBacktrack_LateDuplicateCompletionBooksNothing(t *testing.T) {
	rs := NewRuntimeState("o/r", 2844, "", "")
	runStages(rs, StageFeatureDev, StageFeatureValidate)
	rs.RecordBacktrack("feature-validate", "feature-dev", "X", "", time.Now())
	rs.CompleteStageWithCost(0, 100, 10, 0, 1.0)
	wantStages(t, "completedStages", rs.CompletedStages)
	if rs.TotalCostUSD != 2.0 {
		t.Errorf("total cost = %v, want 2", rs.TotalCostUSD)
	}

	// The real second attempt still books.
	runStages(rs, StageFeatureDev)
	wantStages(t, "completedStages", rs.CompletedStages, StageFeatureDev)
	if last, _ := rs.LastCompletedStage(); last.Stage != StageFeatureDev {
		t.Errorf("LastCompletedStage = %q, want the new feature-dev attempt", last.Stage)
	}
}
