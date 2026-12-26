package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/orchestrator/gates"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"
)

// fakeDecompositionOps records labels and comments per issue.
type fakeDecompositionOps struct {
	labels   []string
	comments []string
	readErr  error
	labelErr error
}

func (f *fakeDecompositionOps) HasMarkerComment(_ context.Context, _, _ string, _ int, marker string) (bool, error) {
	if f.readErr != nil {
		return false, f.readErr
	}
	for _, c := range f.comments {
		if strings.Contains(c, marker) {
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeDecompositionOps) AddComment(_ context.Context, _, _ string, _ int, body string) error {
	f.comments = append(f.comments, body)
	return nil
}

func (f *fakeDecompositionOps) AddLabel(_ context.Context, _, _ string, _ int, label string) error {
	if f.labelErr != nil {
		return f.labelErr
	}
	f.labels = append(f.labels, label)
	return nil
}

// gateDetail is the failure text an oversized plan's planning gate produces.
func gateDetail(t *testing.T) string {
	t.Helper()
	return gateFailureError(gates.GateResult{
		Reason: gates.NeedsDecompositionMarker + " plan lists 31 files, over max_planned_files=25; " +
			"plan is size XL but the issue is labelled size:S",
		Evidence:     []string{"planned_files=31", "max_planned_files=25", "plan_size=XL", "issue_size=S"},
		Kind:         gates.KindFail,
		TerminalKind: gates.TerminalKindNeedsDecomposition,
	}).Error()
}

func TestGateFailureError_NeedsDecompositionCarriesEvidence(t *testing.T) {
	t.Parallel()
	msg := gateDetail(t)
	if got := ClassifyTerminalKind(msg); got != TerminalKindNeedsDecomposition {
		t.Errorf("ClassifyTerminalKind(%q) = %q, want %q", msg, got, TerminalKindNeedsDecomposition)
	}
	want := needsDecompositionDetail{PlannedFiles: 31, MaxPlannedFiles: 25, PlanSize: "XL", IssueSize: "S"}
	if got := parseNeedsDecompositionDetail(msg); got != want {
		t.Errorf("parsed %+v, want %+v", got, want)
	}
	if !TerminalKindParks(TerminalKindNeedsDecomposition) || TerminalKindRemediation(TerminalKindNeedsDecomposition) == "" {
		t.Error("needs_decomposition must park with a remediation")
	}
}

func TestApplyNeedsDecomposition_LabelsAndCommentsOnce(t *testing.T) {
	t.Parallel()
	ops := &fakeDecompositionOps{}
	detail := gateDetail(t)
	for i := 0; i < 2; i++ {
		if err := applyNeedsDecomposition(context.Background(), ops, "acme/web", 42, detail); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	if len(ops.comments) != 1 {
		t.Fatalf("posted %d comments over two runs, want 1", len(ops.comments))
	}
	c := ops.comments[0]
	for _, want := range []string{needsDecompositionCommentMarker, "#42", "Planned files: 31", "`pipeline.size_gate.thresholds.max_planned_files`: 25",
		"Plan size: XL", "Issue size label: S"} {
		if !strings.Contains(c, want) {
			t.Errorf("comment lacks %q:\n%s", want, c)
		}
	}
	if len(ops.labels) == 0 || ops.labels[0] != needsDecompositionLabel {
		t.Errorf("labels = %v, want %q applied", ops.labels, needsDecompositionLabel)
	}
}

func TestApplyNeedsDecomposition_Failures(t *testing.T) {
	t.Parallel()
	// An unreadable comment list posts nothing: the dedupe cannot hold.
	ops := &fakeDecompositionOps{readErr: errors.New("boom")}
	boom := errors.New("boom")
	ops.readErr = boom
	if err := applyNeedsDecomposition(context.Background(), ops, "acme/web", 42, gateDetail(t)); !errors.Is(err, boom) {
		t.Errorf("err = %v, want it to wrap the read error", err)
	}
	if len(ops.comments) != 0 || len(ops.labels) != 1 {
		t.Errorf("comments=%d labels=%v, want no comment and the label", len(ops.comments), ops.labels)
	}
	// A label failure still posts the comment.
	ops = &fakeDecompositionOps{labelErr: errors.New("no perms")}
	if err := applyNeedsDecomposition(context.Background(), ops, "acme/web", 42, gateDetail(t)); err == nil {
		t.Error("want the label error returned")
	}
	if len(ops.comments) != 1 {
		t.Errorf("comments=%d, want the comment despite the label failure", len(ops.comments))
	}
}

func TestNeedsDecompositionComment_UnknownSizesAndDisabledCount(t *testing.T) {
	t.Parallel()
	c := needsDecompositionComment(7, needsDecompositionDetail{PlannedFiles: 3})
	for _, want := range []string{"Plan size: unknown", "Issue size label: unknown", "0 (file-count check disabled)"} {
		if !strings.Contains(c, want) {
			t.Errorf("comment lacks %q:\n%s", want, c)
		}
	}
}

// The Scheduler funnel labels and comments a stage failure that resolves to
// needs_decomposition, with the gate's evidence in the detail, and leaves every
// other kind alone — another parked kind included (#3684).
func TestSchedulerLabelIfNeedsDecomposition(t *testing.T) {
	t.Parallel()
	type call struct {
		repo   string
		issue  int
		detail string
	}
	var calls []call
	s := &Scheduler{applyNeedsDecompositionFn: func(_ context.Context, repo string, issue int, detail string) error {
		calls = append(calls, call{repo, issue, detail})
		return errors.New("forge down")
	}}
	failText := gateDetail(t)
	kind := ResolveTerminalKind(true, gates.TerminalKindNeedsDecomposition, false, failText)
	if kind != TerminalKindNeedsDecomposition {
		t.Fatalf("resolved kind = %q, want %q", kind, TerminalKindNeedsDecomposition)
	}

	s.labelIfNeedsDecomposition(context.Background(), "acme/repo", 3684, kind, failText)
	s.labelIfNeedsDecomposition(context.Background(), "acme/repo", 3685, TerminalKindReviewCapReached, "review cap")
	s.labelIfNeedsDecomposition(context.Background(), "acme/repo", 3686, TerminalKindSubagentCrash, "crash")

	if len(calls) != 1 {
		t.Fatalf("forge action called %d times, want 1: %+v", len(calls), calls)
	}
	if calls[0].repo != "acme/repo" || calls[0].issue != 3684 {
		t.Errorf("called for %s#%d, want acme/repo#3684", calls[0].repo, calls[0].issue)
	}
	for _, want := range []string{"planned_files=31", "max_planned_files=25", "plan_size=XL", "issue_size=S"} {
		if !strings.Contains(calls[0].detail, want) {
			t.Errorf("detail %q lacks %q", calls[0].detail, want)
		}
	}
}

// ApplyNeedsDecompositionForge with no resolvable client reports the failure
// instead of panicking.
func TestApplyNeedsDecompositionForge_NoClient(t *testing.T) {
	t.Parallel()
	if err := ApplyNeedsDecompositionForge(context.Background(), nil, "acme/repo", 1, gateDetail(t)); err == nil {
		t.Error("want an error with no client resolver")
	}
}

// A size token that is not a known size never reaches the public comment.
func TestParseNeedsDecompositionDetail_RejectsUnknownSizes(t *testing.T) {
	t.Parallel()
	d := parseNeedsDecompositionDetail("planned_files=4 plan_size=@someone issue_size=size:s")
	if d.PlanSize != "" || d.IssueSize != "S" {
		t.Errorf("parsed %+v, want PlanSize empty and IssueSize S", d)
	}
}

// The action is bounded by its own deadline under the run's context.
func TestSchedulerLabelIfNeedsDecomposition_BoundedDeadline(t *testing.T) {
	t.Parallel()
	var hasDeadline bool
	s := &Scheduler{applyNeedsDecompositionFn: func(ctx context.Context, _ string, _ int, _ string) error {
		_, hasDeadline = ctx.Deadline()
		return nil
	}}
	s.labelIfNeedsDecomposition(context.Background(), "acme/repo", 1, TerminalKindNeedsDecomposition, "x")
	if !hasDeadline {
		t.Error("the forge action must run under a deadline")
	}
}

// terminalKindGate is a post-condition gate that always fails with a fixed
// terminal kind, reason and evidence.
type terminalKindGate struct {
	res gates.GateResult
}

func (g terminalKindGate) Name() string { return g.res.GateName }

func (g terminalKindGate) Verify(_ context.Context, _ int, _ string) gates.GateResult {
	return g.res
}

// TestRunPipeline_NeedsDecompositionLabelsIssue drives runPipeline through a
// gate failure and pins the stage-failure call to labelIfNeedsDecomposition
// (#3698): needs_decomposition labels once with the gate's evidence, and
// another parked kind does not label.
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGhUnreachable).
func TestRunPipeline_NeedsDecompositionLabelsIssue(t *testing.T) {
	cases := []struct {
		name      string
		stage     state.PipelineStage
		res       gates.GateResult
		wantKind  string
		wantCalls int
	}{
		{
			name:  "needs_decomposition",
			stage: state.StageFeaturePlanning,
			res: gates.GateResult{
				GateName: "planning-size",
				Reason: gates.NeedsDecompositionMarker + " plan lists 31 files, over max_planned_files=25; " +
					"plan is size XL but the issue is labelled size:S",
				Evidence:     []string{"planned_files=31", "max_planned_files=25", "plan_size=XL", "issue_size=S"},
				Kind:         gates.KindFail,
				TerminalKind: gates.TerminalKindNeedsDecomposition,
			},
			wantKind:  TerminalKindNeedsDecomposition,
			wantCalls: 1,
		},
		{
			name:  "review_cap_reached",
			stage: state.StageFeatureValidate,
			res: gates.GateResult{
				GateName:     "feature-validate",
				Reason:       gates.ReviewCapMarker + " review round cap of 3 reached",
				Kind:         gates.KindFail,
				TerminalKind: gates.TerminalKindReviewCapReached,
			},
			wantKind:  TerminalKindReviewCapReached,
			wantCalls: 0,
		},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stubReconcileGhUnreachable(t)
			root := gitWorkspace(t)
			// pr-merge is never reached: the gate stops the run earlier.
			runner := &cliFailureStageRunner{failStage: state.StagePRMerge, errText: "unreachable"}
			s := buildStallTestScheduler(t, root, runner)
			s.WithStageGates(map[state.PipelineStage]gates.StageGate{c.stage: terminalKindGate{res: c.res}})

			type call struct {
				repo   string
				issue  int
				detail string
			}
			var mu sync.Mutex
			var calls []call
			s.applyNeedsDecompositionFn = func(_ context.Context, repo string, issue int, detail string) error {
				mu.Lock()
				defer mu.Unlock()
				calls = append(calls, call{repo, issue, detail})
				return nil
			}
			item := types.BoardItem{
				Number: 36980 + i,
				Repo:   "nightgauge/nightgauge",
				ID:     "item-3698",
				Title:  "an oversized plan",
				Labels: []string{"type:feature"},
			}
			s.runPipeline(context.Background(), item)

			var kind string
			for _, r := range readDailyJSONLRecords(t, root) {
				if r.IssueNumber == item.Number {
					kind = r.TerminalFailureKind
				}
			}
			if kind != c.wantKind {
				t.Fatalf("terminal_failure_kind = %q, want %q", kind, c.wantKind)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(calls) != c.wantCalls {
				t.Fatalf("applyNeedsDecomposition calls = %d, want %d: %+v", len(calls), c.wantCalls, calls)
			}
			for _, got := range calls {
				if got.repo != item.Repo || got.issue != item.Number {
					t.Errorf("labelled %s#%d, want %s#%d", got.repo, got.issue, item.Repo, item.Number)
				}
				for _, ev := range c.res.Evidence {
					if !strings.Contains(got.detail, ev) {
						t.Errorf("detail %q lacks evidence %q", got.detail, ev)
					}
				}
			}
		})
	}
}

// A plan of many long paths still leaves the marker, the verdict and the
// evidence in the run record, which keeps only the end of the error (#4348).
func TestNeedsDecomposition_LongPlanFitsRunRecord(t *testing.T) {
	t.Parallel()
	ws := layouttest.Repo(t)
	planFile := filepath.Join(layouttest.MkPlansDir(t, ws), "42-thing.md")
	if err := os.WriteFile(planFile, []byte("# plan\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 200)
	for i := range paths {
		paths[i] = fmt.Sprintf("internal/orchestrator/some_package/a_long_file_name_%d.go", i)
	}
	planning, err := json.Marshal(map[string]any{
		"plan_file": planFile, "approach": "x", "files_to_create": []string{}, "files_to_modify": paths,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(layouttest.MkPipelineDir(t, ws), "planning-42.json"), planning, 0o600); err != nil {
		t.Fatal(err)
	}
	res := gates.FeaturePlanningGate{}.Verify(context.Background(), 42, ws)
	if res.TerminalKind != gates.TerminalKindNeedsDecomposition {
		t.Fatalf("kind = %q, reason = %q", res.TerminalKind, res.Reason)
	}
	msg := gateFailureError(res).Error()
	if n := len([]rune(msg)); n > state.TerminalFailureDetailMax {
		t.Errorf("error is %d runes, over the run record's %d", n, state.TerminalFailureDetailMax)
	}
	for _, want := range []string{gates.NeedsDecompositionMarker, "200 files", paths[0], " more", "planned_files=200"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error lacks %q: %s", want, msg)
		}
	}
}
