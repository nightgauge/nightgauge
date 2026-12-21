package recovery

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/orchestrator/gates"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
	"github.com/nightgauge/nightgauge/internal/state"

	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

// writeConflictContext drops a well-formed conflict-context-{issue}.json into
// the workspace's pipeline dir and returns the workspace root.
func writeConflictContext(t *testing.T, issue, pr int, branch string, files []string) string {
	t.Helper()
	ws := layouttest.Repo(t)
	dir := layouttest.PipelineDir(t, ws)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	cf := make([]map[string]string, 0, len(files))
	for _, f := range files {
		cf = append(cf, map[string]string{"path": f, "ours": "ours-" + f, "theirs": "theirs-" + f})
	}
	doc := map[string]interface{}{
		"schema_version":    "1.0",
		"issue_number":      issue,
		"pr_number":         pr,
		"branch":            branch,
		"base_ref":          "main",
		"conflicting_files": cf,
	}
	data, _ := json.MarshalIndent(doc, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "conflict-context-"+strconv.Itoa(issue)+".json"), data, 0o644); err != nil {
		t.Fatalf("write context: %v", err)
	}
	return ws
}

func readFeedbackSignals(t *testing.T, ws string, issue int) feedbackOnDisk {
	t.Helper()
	p := filepath.Join(layouttest.PipelineDir(t, ws), "feedback-"+strconv.Itoa(issue)+".json")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read feedback: %v", err)
	}
	var fb feedbackOnDisk
	if err := json.Unmarshal(data, &fb); err != nil {
		t.Fatalf("parse feedback: %v", err)
	}
	return fb
}

// TestAction_ConflictRecoveryLoop_Matches_AndEmitsFeedback is the happy path:
// a pr-merge conflict no-op with a conflict-context file present → the action
// writes a CONFLICT_RESOLUTION_NEEDED signal into feedback-{N}.json targeting
// feature-dev, declines in-place recovery (Recovered=false), and returns
// FollowUpStageCanResume so the scheduler rewinds.
func TestAction_ConflictRecoveryLoop_Matches_AndEmitsFeedback(t *testing.T) {
	ws := writeConflictContext(t, 143, 200, "feat/143-thing", []string{"internal/foo.go", "internal/bar.go"})

	a := NewConflictRecoveryLoop(2)
	failure := StageFailure{
		Stage:       state.StagePRMerge,
		GateKind:    gates.KindNoOp,
		Workspace:   ws,
		IssueNumber: 143,
		PRNumber:    200,
		Reason:      "PR still not mergeable after conflict resolution (status: CONFLICTING)",
		Evidence:    []string{"mergeStateStatus=DIRTY", "conflict in internal/foo.go"},
	}

	if !a.Matches(failure) {
		t.Fatalf("expected match")
	}
	res := a.Execute(context.Background(), failure)
	if res.Recovered {
		t.Errorf("conflict recovery is deterministic — it must NOT claim Recovered=true (LLM dev stage resolves)")
	}
	if res.FollowUp != FollowUpStageCanResume {
		t.Errorf("FollowUp = %q, want %q so the scheduler rewinds", res.FollowUp, FollowUpStageCanResume)
	}

	fb := readFeedbackSignals(t, ws, 143)
	found := false
	for _, s := range fb.Signals {
		if s.SignalType == "CONFLICT_RESOLUTION_NEEDED" {
			found = true
			if s.BacktrackTargetStage != "feature-dev" {
				t.Errorf("signal target = %q, want feature-dev", s.BacktrackTargetStage)
			}
			if s.Severity != "blocking" {
				t.Errorf("severity = %q, want blocking", s.Severity)
			}
		}
	}
	if !found {
		t.Errorf("expected a CONFLICT_RESOLUTION_NEEDED signal in feedback-143.json, got %+v", fb.Signals)
	}
}

// TestAction_ConflictRecoveryLoop_MergesIntoExistingFeedback verifies the new
// signal is appended without clobbering a sibling feature-validate signal.
func TestAction_ConflictRecoveryLoop_MergesIntoExistingFeedback(t *testing.T) {
	ws := writeConflictContext(t, 50, 60, "feat/50", []string{"a.go"})
	// Pre-seed feedback-50.json with a feature-validate signal.
	existing := feedbackOnDisk{
		SchemaVersion: "1.0",
		IssueNumber:   50,
		Signals: []feedbackSignalOnDisk{{
			SignalType:           "PLAN_REVISION_NEEDED",
			EmittedByStage:       "feature-validate",
			BacktrackTargetStage: "feature-dev",
			Rationale:            "tests failed",
			Evidence:             []string{"TestFoo"},
			Severity:             "blocking",
		}},
	}
	data, _ := json.MarshalIndent(existing, "", "  ")
	_ = os.WriteFile(filepath.Join(layouttest.PipelineDir(t, ws), "feedback-50.json"), data, 0o644)

	a := NewConflictRecoveryLoop(2)
	res := a.Execute(context.Background(), StageFailure{
		Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: ws,
		IssueNumber: 50, PRNumber: 60, Reason: "conflict", Evidence: []string{"conflict in a.go"},
	})
	if res.FollowUp != FollowUpStageCanResume {
		t.Fatalf("FollowUp = %q, want resume", res.FollowUp)
	}

	fb := readFeedbackSignals(t, ws, 50)
	if len(fb.Signals) != 2 {
		t.Fatalf("expected 2 signals (validate + conflict), got %d: %+v", len(fb.Signals), fb.Signals)
	}
	var hasValidate, hasConflict bool
	for _, s := range fb.Signals {
		if s.SignalType == "PLAN_REVISION_NEEDED" {
			hasValidate = true
		}
		if s.SignalType == "CONFLICT_RESOLUTION_NEEDED" {
			hasConflict = true
		}
	}
	if !hasValidate || !hasConflict {
		t.Errorf("expected both signals preserved; validate=%v conflict=%v", hasValidate, hasConflict)
	}
}

// TestAction_ConflictRecoveryLoop_NoMatch_FallsThrough covers the false-positive
// guards: wrong stage, gate OK, no conflict token, no workspace.
func TestAction_ConflictRecoveryLoop_NoMatch_FallsThrough(t *testing.T) {
	a := NewConflictRecoveryLoop(2)
	cases := []struct {
		name string
		f    StageFailure
	}{
		{"wrong stage", StageFailure{Stage: state.StagePRCreate, GateKind: gates.KindNoOp, Workspace: "/x", IssueNumber: 1, Reason: "conflict"}},
		{"gate ok", StageFailure{Stage: state.StagePRMerge, GateKind: gates.KindOK, Workspace: "/x", IssueNumber: 1, Reason: "conflict"}},
		{"no conflict token", StageFailure{Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: "/x", IssueNumber: 1, Reason: "BEHIND", Evidence: []string{"mergeStateStatus=BEHIND"}}},
		{"no workspace", StageFailure{Stage: state.StagePRMerge, GateKind: gates.KindNoOp, IssueNumber: 1, Reason: "conflict"}},
		{"no issue number", StageFailure{Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: "/x", Reason: "conflict"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if a.Matches(c.f) {
				t.Errorf("expected no match for %s", c.name)
			}
		})
	}
}

// TestAction_ConflictRecoveryLoop_NoContext_Escalates: the signal matched but
// conflict-context-{N}.json is missing → escalate to human triage rather than
// spin a context-less dev re-dispatch.
func TestAction_ConflictRecoveryLoop_NoContext_Escalates(t *testing.T) {
	ws := layouttest.Repo(t) // empty workspace — no conflict-context file
	a := NewConflictRecoveryLoop(2)
	failure := StageFailure{
		Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: ws,
		IssueNumber: 99, PRNumber: 7, Reason: "rebase conflict with no markers",
		Evidence: []string{"conflict"},
	}
	if !a.Matches(failure) {
		t.Fatalf("expected match (reason mentions conflict)")
	}
	res := a.Execute(context.Background(), failure)
	if res.Recovered {
		t.Error("missing context cannot recover")
	}
	if res.FollowUp != FollowUpHumanTriageRequired {
		t.Errorf("FollowUp = %q, want human triage", res.FollowUp)
	}
}

// TestAction_ConflictRecoveryLoop_DegenerateContext_Escalates locks the reader
// half of the #301 invariant. A missing context file already escalated; a
// context file that is PRESENT but degenerate — naming zero conflicting files,
// or naming no resolvable branch — slipped straight through and produced another
// feature-dev re-dispatch. Both are equally un-actionable: there is nothing to
// resolve, and feature-dev's intake skips the branch checkout entirely on
// "unknown". Enforcing it here as well as at the writer means a degenerate
// context from ANY writer (including the pr-merge skill, whose shell capture has
// the same empty-default shape) costs one honest escalation instead of the whole
// max_dev_redispatch budget.
func TestAction_ConflictRecoveryLoop_DegenerateContext_Escalates(t *testing.T) {
	cases := []struct {
		name   string
		branch string
		files  []string
	}{
		{"zero conflicting files", "feat/12-thing", nil},
		{"unknown branch", unknownBranch, []string{"internal/foo.go"}},
		{"empty branch", "", []string{"internal/foo.go"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ws := writeConflictContext(t, 12, 34, c.branch, c.files)
			a := NewConflictRecoveryLoop(2)
			failure := StageFailure{
				Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: ws,
				IssueNumber: 12, PRNumber: 34, Reason: "conflict",
				Evidence: []string{"conflict"},
			}
			res := a.Execute(context.Background(), failure)
			if res.Recovered {
				t.Error("a degenerate conflict context cannot recover")
			}
			if res.FollowUp != FollowUpHumanTriageRequired {
				t.Errorf("FollowUp = %q, want %q", res.FollowUp, FollowUpHumanTriageRequired)
			}
			// No rewind signal may be written for a context nobody can act on.
			if _, err := os.Stat(filepath.Join(layouttest.PipelineDir(t, ws), "feedback-12.json")); err == nil {
				t.Error("must not emit CONFLICT_RESOLUTION_NEEDED for a degenerate context")
			}
		})
	}
}

// writeRawConflictContext drops a conflict-context-{issue}.json whose
// conflicting_files[] entries are given VERBATIM, so a test can pin the exact
// document a particular writer emits — including shapes the Go writer cannot
// produce (the shell writer's).
func writeRawConflictContext(t *testing.T, issue, pr int, branch string, extra map[string]interface{}, entries []map[string]interface{}) string {
	t.Helper()
	ws := layouttest.Repo(t)
	dir := layouttest.PipelineDir(t, ws)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	doc := map[string]interface{}{
		"schema_version":    "1.1",
		"issue_number":      issue,
		"pr_number":         pr,
		"branch":            branch,
		"base_ref":          "main",
		"conflicting_files": entries,
	}
	for k, v := range extra {
		doc[k] = v
	}
	data, _ := json.MarshalIndent(doc, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "conflict-context-"+strconv.Itoa(issue)+".json"), data, 0o644); err != nil {
		t.Fatalf("write context: %v", err)
	}
	return ws
}

func conflictFailureFor(ws string, issue, pr int) StageFailure {
	return StageFailure{
		Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: ws,
		IssueNumber: issue, PRNumber: pr, Reason: "conflict",
		Evidence: []string{"conflict"},
	}
}

// TestAction_ConflictRecoveryLoop_PerFileGuard is the #301 round-2 finding-2/4
// regression. The reader was hardened only against WHOLE-DOCUMENT degeneracy
// (zero files, unnamed branch), and the code comment plus docs/FEEDBACK_LOOPS.md
// both claimed that covered "a degenerate context from ANY writer (including the
// pr-merge skill)". It did not: the skill's shell capture read blobs with
// `git show ":2:$_f" || echo ""`, so a C-quoted or otherwise unreadable path
// landed as {path, ours:"", theirs:""} NEXT TO a healthy sibling — a two-file
// context that passed every check and cost the full max_dev_redispatch budget.
//
// The entries here are exactly what each writer emits, so the table doubles as a
// statement of which shapes are legitimate.
func TestAction_ConflictRecoveryLoop_PerFileGuard(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name         string
		extra        map[string]interface{}
		entries      []map[string]interface{}
		wantResume   bool
		wantInReason string
	}{
		{
			name: "silent empty pair next to a healthy sibling",
			entries: []map[string]interface{}{
				{"path": "f.txt", "ours": "feature", "theirs": "base"},
				{"path": `"caf\303\251.txt"`, "ours": "", "theirs": ""},
			},
			wantInReason: "both sides empty",
		},
		{
			name:  "writer admitted the capture failed",
			extra: map[string]interface{}{"capture_failed": true},
			entries: []map[string]interface{}{
				{"path": "f.txt", "ours": "feature", "theirs": "base"},
			},
			wantInReason: "capture_failed",
		},
		{
			// A submodule pointer has no bytes on either side: its content IS the
			// commit id. Rejecting this would re-break the gitlink case.
			name: "gitlink is metadata-only, not degenerate",
			entries: []map[string]interface{}{
				{"path": "sub", "ours": "", "theirs": "",
					"ours_present": &yes, "theirs_present": &yes,
					"ours_mode": "160000", "theirs_mode": "160000",
					"ours_commit":   "1111111111111111111111111111111111111111",
					"theirs_commit": "2222222222222222222222222222222222222222"},
			},
			wantResume: true,
		},
		{
			// Delete/delete: the index carries stage 1 only, so both sides are
			// legitimately absent and the writer says so.
			name: "both-deleted is explained by the presence flags",
			entries: []map[string]interface{}{
				{"path": "gone.txt", "ours": "", "theirs": "",
					"ours_present": &no, "theirs_present": &no,
					"ours_mode": "", "theirs_mode": ""},
			},
			wantResume: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ws := writeRawConflictContext(t, 12, 34, "feat/12-thing", c.extra, c.entries)
			a := NewConflictRecoveryLoop(2)
			res := a.Execute(context.Background(), conflictFailureFor(ws, 12, 34))
			if c.wantResume {
				if res.FollowUp != FollowUpStageCanResume {
					t.Fatalf("FollowUp = %q, want %q — this shape is a legitimate capture: %s", res.FollowUp, FollowUpStageCanResume, res.Reason)
				}
				return
			}
			if res.FollowUp != FollowUpHumanTriageRequired {
				t.Fatalf("FollowUp = %q, want %q — this context did not record the conflict: %s", res.FollowUp, FollowUpHumanTriageRequired, res.Reason)
			}
			if res.Recovered {
				t.Error("an unrecorded conflict cannot recover")
			}
			if !strings.Contains(res.Reason, c.wantInReason) {
				t.Errorf("reason %q must say why (%q)", res.Reason, c.wantInReason)
			}
			if _, err := os.Stat(filepath.Join(layouttest.PipelineDir(t, ws), "feedback-12.json")); err == nil {
				t.Error("must not emit CONFLICT_RESOLUTION_NEEDED for a context nobody can act on")
			}
		})
	}
}

// TestAction_ConflictRecoveryLoop_ExhaustsAndEscalates: once the feedback file
// carries more than max_dev_redispatch CONFLICT_RESOLUTION_NEEDED signals (each
// distinct pr-merge conflict failure appends one), the action escalates with the
// specific files instead of looping forever. With bound=2, the 3rd conflict
// (3 signals) is beyond the bound.
func TestAction_ConflictRecoveryLoop_ExhaustsAndEscalates(t *testing.T) {
	ws := writeConflictContext(t, 12, 34, "feat/12", []string{"x.go", "y.go"})
	// Pre-seed 3 prior conflict signals — the skill already wrote the signal for
	// this (3rd) failure, so the count is beyond the bound of 2.
	sig := feedbackSignalOnDisk{SignalType: "CONFLICT_RESOLUTION_NEEDED", EmittedByStage: "pr-merge", BacktrackTargetStage: "feature-dev", Severity: "blocking"}
	fb := feedbackOnDisk{
		SchemaVersion: "1.1",
		IssueNumber:   12,
		Signals:       []feedbackSignalOnDisk{sig, sig, sig},
	}
	data, _ := json.MarshalIndent(fb, "", "  ")
	_ = os.WriteFile(filepath.Join(layouttest.PipelineDir(t, ws), "feedback-12.json"), data, 0o644)

	a := NewConflictRecoveryLoop(2)
	res := a.Execute(context.Background(), StageFailure{
		Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: ws,
		IssueNumber: 12, PRNumber: 34, Reason: "conflict", Evidence: []string{"conflict in x.go"},
	})
	if res.FollowUp != FollowUpHumanTriageRequired {
		t.Errorf("FollowUp = %q, want human triage once exhausted", res.FollowUp)
	}
	// Evidence must name the specific conflicting files.
	joined := strings.Join(res.Evidence, " ")
	if !strings.Contains(joined, "x.go") || !strings.Contains(joined, "y.go") {
		t.Errorf("exhaustion evidence must name the conflicting files; got %v", res.Evidence)
	}
}

// TestAction_ConflictRecoveryLoop_RefusesUFFFDPath is the reader's independent
// half of the path-name invariant (#301 round-5).
//
// A path name is bytes, and every JSON encoder — encoding/json, jq — replaces
// an invalid byte with U+FFFD at no error. A document naming `caf�.txt` is
// therefore naming a file nothing can open, whatever produced it: both writers
// now refuse such a path at the source, but a reader that trusts the name would
// still send feature-dev after it, burn the whole max_dev_redispatch budget,
// and do it after `git rebase --abort` has already destroyed the only copy of
// the conflict. The control case is the point of the check: `café.txt` is
// perfectly valid UTF-8 and must keep flowing through.
func TestAction_ConflictRecoveryLoop_RefusesUFFFDPath(t *testing.T) {
	t.Run("a path carrying U+FFFD is not actionable", func(t *testing.T) {
		ws := writeConflictContext(t, 301, 7, "feat/301", []string{"caf�.txt", "f.txt"})
		res := NewConflictRecoveryLoop(3).Execute(context.Background(), StageFailure{
			Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: ws,
			IssueNumber: 301, PRNumber: 7, Reason: "conflict",
		})
		if res.FollowUp != FollowUpHumanTriageRequired {
			t.Fatalf("FollowUp = %q, want %q — the name in the document is not the name in the index: %s",
				res.FollowUp, FollowUpHumanTriageRequired, res.Reason)
		}
		if !strings.Contains(strings.Join(res.Evidence, " "), "U+FFFD") {
			t.Errorf("the escalation must name why the path is unusable, got %v", res.Evidence)
		}
	})

	t.Run("a valid non-ASCII path is still actionable", func(t *testing.T) {
		ws := writeConflictContext(t, 301, 7, "feat/301", []string{"café.txt", "f.txt"})
		res := NewConflictRecoveryLoop(3).Execute(context.Background(), StageFailure{
			Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: ws,
			IssueNumber: 301, PRNumber: 7, Reason: "conflict",
		})
		if res.FollowUp != FollowUpStageCanResume {
			t.Fatalf("FollowUp = %q, want %q — café.txt is valid UTF-8 and opens fine: %s",
				res.FollowUp, FollowUpStageCanResume, res.Reason)
		}
	})
}

// TestDefaultRegistry_ConflictRoutesToConflictRecovery locks the ordering: a
// pr-merge no-op whose evidence names a CONFLICT must route to
// conflict-recovery-loop, ahead of branch-out-of-date.
func TestDefaultRegistry_ConflictRoutesToConflictRecovery(t *testing.T) {
	reg := Default("", nil, nil)
	conflict := StageFailure{
		Stage:       state.StagePRMerge,
		GateKind:    gates.KindNoOp,
		Workspace:   "/ws",
		IssueNumber: 100,
		Reason:      "PR #100 still not mergeable after conflict resolution (status: CONFLICTING)",
		Evidence:    []string{"pr=100", "mergeStateStatus=DIRTY", "conflict in foo.go"},
	}
	var first string
	for _, act := range reg.Actions() {
		if act.Matches(conflict) {
			first = act.Name()
			break
		}
	}
	if first != "conflict-recovery-loop" {
		t.Errorf("a conflict pr-merge no-op must route to conflict-recovery-loop first, got %q", first)
	}
}

// fakeFallback records whether ConflictRecoveryLoop delegated to it (#2611).
type fakeFallback struct{ calls int }

func (f *fakeFallback) Name() string              { return "branch-out-of-date" }
func (f *fakeFallback) Description() string       { return "fake" }
func (f *fakeFallback) Matches(StageFailure) bool { return true }
func (f *fakeFallback) Execute(context.Context, StageFailure) RecoveryResult {
	f.calls++
	return RecoveryResult{Action: f.Name(), FollowUp: FollowUpStageCanResume, Evidence: []string{"rebased"}}
}

// queueConflictFailure is the failure the scheduler builds when deterministic
// pr-merge refuses a queue conflict: the refusal is the stage error, the
// post-condition gate supplies Reason/Evidence (#2611).
func queueConflictFailure(ws string) StageFailure {
	return StageFailure{
		Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: ws, IssueNumber: 99, PRNumber: 42,
		Reason:     "PR #42 is not MERGED (state=OPEN, mergeStateStatus=UNKNOWN)",
		Evidence:   []string{"pr=42", "state=OPEN", "mergeable=UNKNOWN"},
		StageError: "pr-merge refused: " + pmstages.ReasonMergeQueueFailed + ": " + pmstages.MergeQueueConflictReason("main", 42, "DIRTY"),
	}
}

func TestAction_ConflictRecoveryLoop_MatchesQueueConflict(t *testing.T) {
	a := NewConflictRecoveryLoop(2)
	if !a.Matches(queueConflictFailure("/x")) {
		t.Error("queue conflict refusal must route to conflict recovery")
	}
	asReason := queueConflictFailure("/x")
	asReason.Reason, asReason.StageError, asReason.Evidence = asReason.StageError, "", nil
	if !a.Matches(asReason) {
		t.Error("queue conflict reason must match when carried in Reason")
	}
	b := NewBranchOutOfDate(nil)
	for name, reason := range map[string]string{
		"checks failed": "pr-merge refused: merge-queue-failed: merge queue: PR #42 checks failed; not enqueued; failed checks: ci",
		"group checks":  "pr-merge refused: merge-queue-failed: merge queue: PR #42 was removed from the queue (merge-group commit abc); failed merge-group checks: test",
	} {
		f := StageFailure{Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: "/x", IssueNumber: 99, Reason: reason}
		if a.Matches(f) {
			t.Errorf("%s: conflict recovery must not match %q", name, reason)
		}
		if b.Matches(f) {
			t.Errorf("%s: branch-out-of-date must not match %q", name, reason)
		}
	}
}

func TestAction_ConflictRecoveryLoop_QueueConflictNoContext_Rebases(t *testing.T) {
	fb := &fakeFallback{}
	a := NewConflictRecoveryLoop(2).WithBaseMergeFallback(fb)
	res := a.Execute(context.Background(), queueConflictFailure(layouttest.Repo(t)))
	if fb.calls != 1 {
		t.Fatalf("fallback calls = %d, want 1", fb.calls)
	}
	if res.Action != "branch-out-of-date" || res.FollowUp != FollowUpStageCanResume {
		t.Errorf("res = %+v, want the fallback's result", res)
	}
	if len(res.Evidence) == 0 || res.Evidence[0] != "queue_conflict=true" {
		t.Errorf("Evidence = %v, want queue_conflict=true first", res.Evidence)
	}
}

func TestAction_ConflictRecoveryLoop_NonQueueNoContext_StillEscalates(t *testing.T) {
	fb := &fakeFallback{}
	a := NewConflictRecoveryLoop(2).WithBaseMergeFallback(fb)
	res := a.Execute(context.Background(), StageFailure{
		Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: layouttest.Repo(t),
		IssueNumber: 99, PRNumber: 7, Reason: "rebase conflict with no markers",
	})
	if fb.calls != 0 {
		t.Errorf("fallback called %d times for a non-queue conflict", fb.calls)
	}
	if res.FollowUp != FollowUpHumanTriageRequired || !strings.Contains(res.Reason, "conflict-context-99.json not found") {
		t.Errorf("res = %+v, want the missing-context escalation", res)
	}
}

// TestAction_ConflictRecoveryLoop_PRAuthoredNamesCannotForgeConflict (#4297):
// a merge-group code failure whose PR-authored job or step names a conflict is
// a code failure, not a conflict, and routes to merge-queue-code-failure.
func TestAction_ConflictRecoveryLoop_PRAuthoredNamesCannotForgeConflict(t *testing.T) {
	a := NewConflictRecoveryLoop(2)
	refusal := "pr-merge refused: " + pmstages.MergeQueueCodeFailureReason(pmstages.MergeGroupVerdict{
		Job: "resolve conflict", Step: "merge conflict with main",
	})
	quoted := StageFailure{
		Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: "/ws", IssueNumber: 99, PRNumber: 42,
		Reason:     "PR #42 is not MERGED (state=OPEN, mergeStateStatus=UNKNOWN)",
		Evidence:   []string{"pr=42", `job "resolve conflict"`},
		StageError: refusal,
	}
	if a.Matches(quoted) {
		t.Error("a quoted job/step name must not make a code failure a conflict")
	}
	var first string
	for _, act := range Default("", nil, nil).Actions() {
		if act.Matches(quoted) {
			first = act.Name()
			break
		}
	}
	if first != "merge-queue-code-failure" {
		t.Errorf("merge-group code failure must route to merge-queue-code-failure, got %q", first)
	}

	unquoted := quoted
	unquoted.Evidence = []string{"pr=42", "failed job: resolve conflict"}
	if a.Matches(unquoted) {
		t.Error("a non-conflict merge-queue refusal is authoritative over unquoted conflict text")
	}
	for _, act := range Default("", nil, nil).Actions() {
		if act.Matches(unquoted) {
			if act.Name() != "merge-queue-code-failure" {
				t.Errorf("unquoted case must route to merge-queue-code-failure, got %q", act.Name())
			}
			break
		}
	}
	asEvidence := queueConflictFailure("/x")
	asEvidence.Evidence, asEvidence.StageError = []string{asEvidence.StageError}, ""
	if !a.Matches(asEvidence) {
		t.Error("queue conflict refusal must match when carried in Evidence")
	}

	nonQueue := StageFailure{
		Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: "/ws", IssueNumber: 99,
		Reason:   `check "resolve conflict" failed`,
		Evidence: []string{`step "conflict scan" failed`},
	}
	if a.Matches(nonQueue) {
		t.Error("a conflict token only inside a quoted name must not match")
	}

	failedCheck := StageFailure{
		Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: "/ws", IssueNumber: 99,
		Reason: pmstages.ReasonFailedChecks + ": resolve conflict",
	}
	if a.Matches(failedCheck) {
		t.Error("a failed-ci-checks punt whose check name says conflict must not match")
	}
	failedCheck.Reason, failedCheck.StageError = "PR #42 is not MERGED", "pr-merge refused: "+pmstages.ReasonFailedChecks+": merge conflict check"
	if a.Matches(failedCheck) {
		t.Error("a failed-ci-checks punt in StageError must not match")
	}

	for _, reason := range []string{
		"PR #100 still not mergeable after conflict resolution (status: CONFLICTING)",
		"conflict in a.go",
	} {
		f := StageFailure{Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: "/ws", IssueNumber: 99, Reason: reason}
		if !a.Matches(f) {
			t.Errorf("rebase conflict reason %q must still match", reason)
		}
	}
	if !isQueueConflictText(queueConflictFailure("/x").StageError) {
		t.Error("isQueueConflictText must accept the genuine queue conflict refusal")
	}
	if isQueueConflictText(refusal) {
		t.Error("isQueueConflictText must reject a code failure naming a conflict in quotes")
	}
}
