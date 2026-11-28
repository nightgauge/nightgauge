package orchestrator

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
	"github.com/nightgauge/nightgauge/internal/intelligence/learning"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"
)

func TestOutcomeTerminalKind(t *testing.T) {
	t.Parallel()
	cases := []struct {
		success bool
		kind    string
		want    string
	}{
		{true, "", TerminalKindSuccess},
		{true, TerminalKindReviewCapReached, TerminalKindSuccess},
		{false, TerminalKindReviewCapReached, TerminalKindReviewCapReached},
		{false, "  ", TerminalKindSubagentCrash},
		{false, "", TerminalKindSubagentCrash},
	}
	for _, c := range cases {
		if got := OutcomeTerminalKind(c.success, c.kind); got != c.want {
			t.Errorf("OutcomeTerminalKind(%v, %q) = %q, want %q", c.success, c.kind, got, c.want)
		}
	}
}

func TestOutcomeFailedStage(t *testing.T) {
	t.Parallel()
	if got := OutcomeFailedStage(true, "feature-dev"); got != "" {
		t.Errorf("success: got %q, want empty", got)
	}
	if got := OutcomeFailedStage(false, "feature-dev"); got != "feature-dev" {
		t.Errorf("running stage: got %q", got)
	}
	if got := OutcomeFailedStage(false, ""); got != FailedStagePreDispatch {
		t.Errorf("no stage: got %q, want %q", got, FailedStagePreDispatch)
	}
}

func TestOutcomePredictedSize5FollowsPredictedSize(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		res   SizeResolution
		score int
		want3 string
		want5 string
	}{
		{"label XS keeps its bucket", SizeResolution{Size: "XS", Source: SizeSourceLabel}, 1, "small", "XS"},
		{"label unscored", SizeResolution{Size: "M", Source: SizeSourceLabel}, 0, "", ""},
		{"planner", SizeResolution{Size: "S", Source: SizeSourcePlanner}, 0, "small", "S"},
		{"estimator never predicts", SizeResolution{Size: "L", Source: SizeSourceEstimator}, 5, "", ""},
		{"absent", SizeResolution{}, 5, "", ""},
		{"label priority-adjusted score", SizeResolution{Size: "M", Source: SizeSourceLabel}, 5, "medium", "L"},
		{"label XL", SizeResolution{Size: "XL", Source: SizeSourceLabel}, 8, "large", "XL"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := OutcomePredictedSize(c.res, c.score); got != c.want3 {
				t.Errorf("predictedSize = %q, want %q", got, c.want3)
			}
			if got := OutcomePredictedSize5(c.res, c.score); got != c.want5 {
				t.Errorf("predictedSize5 = %q, want %q", got, c.want5)
			}
		})
	}
}

func branchRepo(t *testing.T, withDiff bool) string {
	t.Helper()
	dir := t.TempDir()
	gittest.Run(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "add", ".")
	gittest.Run(t, dir, "commit", "-m", "base")
	gittest.Run(t, dir, "checkout", "-b", "feat/1-x")
	if withDiff {
		if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte(strings.Repeat("x\n", 7)), 0o644); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, dir, "add", ".")
		gittest.Run(t, dir, "commit", "-m", "work")
	}
	return dir
}

func TestMeasureUnsuccessfulActualSize(t *testing.T) {
	t.Parallel()
	t.Run("diff is measured", func(t *testing.T) {
		wt := branchRepo(t, true)
		rs := state.NewRuntimeState("acme/widget", 1, "item", testRunID())
		rs.SetWorktree(wt)
		lines, ok := MeasureUnsuccessfulActualSize(wt, 1, rs, false, false)
		if !ok || lines != 7 {
			t.Fatalf("got (%d, %v), want (7, true)", lines, ok)
		}
		if rs.Snapshot().ActualLinesChanged == nil {
			t.Fatal("measurement not stored on runtime")
		}
	})
	t.Run("no diff stays absent", func(t *testing.T) {
		wt := branchRepo(t, false)
		rs := state.NewRuntimeState("acme/widget", 1, "item", testRunID())
		rs.SetWorktree(wt)
		if _, ok := MeasureUnsuccessfulActualSize(wt, 1, rs, false, false); ok {
			t.Fatal("zero-line diff must not record a size")
		}
		if rs.Snapshot().ActualLinesChanged != nil {
			t.Fatal("zero-line diff stored a measurement")
		}
	})
	t.Run("existing measurement untouched", func(t *testing.T) {
		wt := branchRepo(t, true)
		rs := state.NewRuntimeState("acme/widget", 1, "item", testRunID())
		rs.SetWorktree(wt)
		rs.SetActualLinesChanged(250)
		lines, ok := MeasureUnsuccessfulActualSize(wt, 1, rs, false, false)
		if !ok || lines != 250 || *rs.Snapshot().ActualLinesChanged != 250 {
			t.Fatalf("got (%d, %v), want the pr-create measurement 250", lines, ok)
		}
	})
	t.Run("persist reaches the runtime snapshot", func(t *testing.T) {
		root := layouttest.Repo(t)
		wt := branchRepo(t, true)
		rs := state.NewRuntimeState("acme/widget", 3687, "item", testRunID())
		rs.SetWorktree(wt)
		if _, ok := MeasureUnsuccessfulActualSize(root, 3687, rs, true, false); !ok {
			t.Fatal("not measured")
		}
		found, err := state.FindPersistedStatesForIssue(layouttest.PipelineDir(t, root), 3687)
		if err != nil || len(found) != 1 || found[0].ActualLinesChanged == nil || *found[0].ActualLinesChanged != 7 {
			t.Fatalf("persisted = %v, %v; want one snapshot carrying 7 lines", found, err)
		}
	})
	t.Run("worktree missing on disk is a no-op", func(t *testing.T) {
		rs := state.NewRuntimeState("acme/widget", 1, "item", testRunID())
		rs.SetWorktree(filepath.Join(t.TempDir(), "gone"))
		if _, ok := MeasureUnsuccessfulActualSize("", 1, rs, false, false); ok {
			t.Fatal("measured a missing worktree")
		}
	})
	t.Run("pre-dispatch failure never sizes the workspace root", func(t *testing.T) {
		root := branchRepo(t, true)
		if err := os.WriteFile(filepath.Join(root, "dirty.txt"), []byte("x\ny\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		rs := state.NewRuntimeState("acme/widget", 1, "item", testRunID())
		if _, ok := MeasureUnsuccessfulActualSize(root, 1, rs, false, false); ok {
			t.Fatal("sized the operator's checkout for a run that never ran a stage")
		}
	})
	t.Run("scheduler preflight refusal never sizes the workspace root", func(t *testing.T) {
		root := branchRepo(t, true)
		rs := state.NewRuntimeState("acme/widget", 1, "item", testRunID())
		rs.BeginStage(state.StageFeatureDev)
		if _, ok := MeasureUnsuccessfulActualSize(root, 1, rs, false, false); ok {
			t.Fatal("sized the primary checkout for a run refused before its worktree existed")
		}
	})
	t.Run("in-place run that began a stage is sized from the root", func(t *testing.T) {
		root := branchRepo(t, true)
		rs := state.NewRuntimeState("acme/widget", 1, "item", testRunID())
		rs.BeginStage(state.StageFeatureDev)
		if lines, ok := MeasureUnsuccessfulActualSize(root, 1, rs, false, true); !ok || lines != 7 {
			t.Fatalf("got (%d, %v), want (7, true)", lines, ok)
		}
	})
	t.Run("no worktree is a no-op", func(t *testing.T) {
		rs := state.NewRuntimeState("acme/widget", 1, "item", testRunID())
		if _, ok := MeasureUnsuccessfulActualSize("", 1, rs, false, false); ok {
			t.Fatal("measured without a worktree")
		}
	})
}

func readLastOutcome(t *testing.T, root string) learning.Outcome {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(layouttest.PipelineDir(t, root), "history", "outcomes.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	var o learning.Outcome
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &o); err != nil {
		t.Fatal(err)
	}
	return o
}

func TestRecordOutcomeTerminalKindAndSizes(t *testing.T) {
	t.Parallel()
	root := layouttest.Repo(t)
	s := &Scheduler{recordOutcomes: true}
	item := types.BoardItem{Number: 42, Repo: "acme/widget", Size: types.SizeXS}

	t.Run("review capped", func(t *testing.T) {
		rs := state.NewRuntimeState(item.Repo, item.Number, "i1", testRunID())
		rs.BeginStage(state.StageFeatureValidate)
		rs.SetActualLinesChanged(10)
		s.recordOutcome(item, rs.Snapshot(), false, 1, root, TerminalKindReviewCapReached)
		o := readLastOutcome(t, root)
		if o.TerminalKind != TerminalKindReviewCapReached || o.FailedStage != string(state.StageFeatureValidate) {
			t.Errorf("terminalKind=%q failedStage=%q", o.TerminalKind, o.FailedStage)
		}
		if o.ActualSize != "small" || o.ActualSize5 != "XS" {
			t.Errorf("sizes = %q / %q, want small / XS", o.ActualSize, o.ActualSize5)
		}
	})
	t.Run("pre-dispatch", func(t *testing.T) {
		rs := state.NewRuntimeState(item.Repo, item.Number, "i2", testRunID())
		s.recordOutcome(item, rs.Snapshot(), false, 1, root, "")
		o := readLastOutcome(t, root)
		if o.FailedStage != FailedStagePreDispatch || o.TerminalKind != TerminalKindSubagentCrash {
			t.Errorf("failedStage=%q terminalKind=%q", o.FailedStage, o.TerminalKind)
		}
	})
	t.Run("success", func(t *testing.T) {
		rs := state.NewRuntimeState(item.Repo, item.Number, "i3", testRunID())
		rs.SetActualLinesChanged(10)
		s.recordOutcome(item, rs.Snapshot(), true, 1, root, "")
		o := readLastOutcome(t, root)
		if o.TerminalKind != TerminalKindSuccess || o.FailedStage != "" {
			t.Errorf("terminalKind=%q failedStage=%q", o.TerminalKind, o.FailedStage)
		}
		if o.PredictedSize != "small" || o.PredictedSize5 != "XS" || o.ActualSize5 != "XS" {
			t.Errorf("predicted %q/%q actual5 %q", o.PredictedSize, o.PredictedSize5, o.ActualSize5)
		}
	})
}
