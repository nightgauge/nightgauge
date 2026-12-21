package recovery

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/orchestrator/gates"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
	"github.com/nightgauge/nightgauge/internal/state"
)

const codeFailureIssue = 3193

func writeQueueFailure(t *testing.T, ws, check, step, excerpt string) {
	t.Helper()
	dir := layouttest.MkPipelineDir(t, ws)
	data, _ := json.Marshal(pmstages.MergeQueueFailureRecord{
		IssueNumber: codeFailureIssue, PRNumber: 3194, Class: string(pmstages.MergeGroupCode),
		Check: check, JobID: 12, RunID: 1, Step: step, LogExcerpt: excerpt,
	})
	if err := os.WriteFile(filepath.Join(dir, pmstages.MergeQueueFailureFile(codeFailureIssue)), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func codeFailure(ws, check, step string) StageFailure {
	return StageFailure{
		Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: ws,
		IssueNumber: codeFailureIssue, PRNumber: 3194, RunID: "run-1",
		StageError: "pr-merge refused: " + pmstages.MergeQueueCodeFailureReason(pmstages.MergeGroupVerdict{
			Class: pmstages.MergeGroupCode, Job: check, Step: step}),
	}
}

func TestMergeQueueCodeFailure_Matches(t *testing.T) {
	a := NewMergeQueueCodeFailure()
	if !a.Matches(codeFailure("/ws", "Go", "Test")) {
		t.Fatal("a marked merge-group code failure did not match")
	}
	conflict := StageFailure{Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: "/ws", IssueNumber: 1,
		StageError: "pr-merge refused: " + pmstages.ReasonMergeQueueFailed + ": " + pmstages.MergeQueueConflictReason("main", 2, "DIRTY")}
	plain := StageFailure{Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: "/ws", IssueNumber: 1,
		StageError: "pr-merge refused: merge-queue-failed: merge queue: PR #2 was removed from the queue; failed merge-group checks: \"Go\""}
	infra := StageFailure{Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: "/ws", IssueNumber: 1,
		StageError: "pr-merge refused: " + pmstages.MergeQueueInfraExhaustedReason(pmstages.MergeGroupVerdict{Job: "E2E", Step: "Install"}, 2)}
	wrongStage := codeFailure("/ws", "Go", "Test")
	wrongStage.Stage = state.StagePRCreate
	for name, f := range map[string]StageFailure{"conflict": conflict, "plain removal": plain, "infra": infra, "wrong stage": wrongStage} {
		if a.Matches(f) {
			t.Errorf("%s matched the code-failure recovery", name)
		}
	}
	if NewConflictRecoveryLoop(2).Matches(codeFailure("/ws", "Go", "Test")) {
		t.Error("conflict recovery matched a code failure")
	}
}

func TestMergeQueueCodeFailure_RewindsOncePerCheck(t *testing.T) {
	ws := layouttest.Repo(t)
	a := NewMergeQueueCodeFailure()

	writeQueueFailure(t, ws, "Go", "Test", "--- FAIL: TestSkipAccounting")
	res := a.Execute(context.Background(), codeFailure(ws, "Go", "Test"))
	if res.Recovered || res.FollowUp != FollowUpStageCanResume || res.BacktrackTargetStage != string(state.StageFeatureDev) {
		t.Fatalf("first removal: got %+v, want a rewind to feature-dev", res)
	}
	fb := readFeedbackSignals(t, ws, codeFailureIssue)
	if len(fb.Signals) != 1 {
		t.Fatalf("signals = %+v", fb.Signals)
	}
	sig := fb.Signals[0]
	if sig.BacktrackTargetStage != "feature-dev" || sig.Severity != "warning" ||
		!strings.Contains(strings.Join(sig.Evidence, "\n"), "--- FAIL: TestSkipAccounting") {
		t.Errorf("signal = %+v, want a feature-dev warning carrying the log excerpt", sig)
	}

	// A different check still gets its one rewind.
	writeQueueFailure(t, ws, "Playwright E2E", "Test (Playwright)", "1 failed")
	if res := a.Execute(context.Background(), codeFailure(ws, "Playwright E2E", "Test (Playwright)")); res.FollowUp != FollowUpStageCanResume {
		t.Fatalf("a different check did not rewind: %+v", res)
	}

	// The same check again fails the run.
	writeQueueFailure(t, ws, "Go", "Test", "--- FAIL: TestSkipAccounting")
	res = a.Execute(context.Background(), codeFailure(ws, "Go", "Test"))
	if res.Recovered || res.FollowUp != FollowUpHumanTriageRequired || res.BacktrackTargetStage != "" ||
		!strings.Contains(res.Reason, "already sent back to feature-dev once") {
		t.Fatalf("second removal for the same check: got %+v, want a failure", res)
	}
	if n := len(readFeedbackSignals(t, ws, codeFailureIssue).Signals); n != 2 {
		t.Errorf("the refused rewind still wrote a signal (%d signals)", n)
	}
}

// The ledger is keyed by run and by job plus failed step (#3198 operator
// steer): a different failing step of the same job, or a later run of the
// same issue, is not refused.
func TestMergeQueueCodeFailure_LedgerKeyedByRunAndStep(t *testing.T) {
	ws := layouttest.Repo(t)
	a := NewMergeQueueCodeFailure()
	rewinds := func(run, check, step string) bool {
		t.Helper()
		writeQueueFailure(t, ws, check, step, "")
		f := codeFailure(ws, check, step)
		f.RunID = run
		return a.Execute(context.Background(), f).FollowUp == FollowUpStageCanResume
	}
	if !rewinds("run-1", "Go build & test", "Test") {
		t.Fatal("first removal did not rewind")
	}
	if !rewinds("run-1", "Go build & test", "Vet") {
		t.Error("a different failed step of the same job was refused")
	}
	if rewinds("run-1", "Go build & test", "Test") {
		t.Error("the same job and step in the same run rewound twice")
	}
	if !rewinds("run-2", "Go build & test", "Test") {
		t.Error("a later run of the issue was refused by the previous run's ledger")
	}
	if rewinds("run-2", "Go build & test", "Test") {
		t.Error("the same job and step rewound twice in the later run")
	}
	if !rewinds("", "Go build & test", "Test") || !rewinds("", "Go build & test", "Test") {
		// A failure with no run cannot be bounded per run; its ledger never
		// matches, so it is never refused by a stale one.
		t.Error("a failure with no run id was refused by a ledger")
	}
}

func TestClearMergeQueueFailureState(t *testing.T) {
	ws := layouttest.Repo(t)
	writeQueueFailure(t, ws, "Go", "Test", "x")
	if res := NewMergeQueueCodeFailure().Execute(context.Background(), codeFailure(ws, "Go", "Test")); res.FollowUp != FollowUpStageCanResume {
		t.Fatalf("got %+v", res)
	}
	dir := layouttest.PipelineDir(t, ws)
	for _, name := range []string{mergeQueueCodeRewindsFile(codeFailureIssue), pmstages.MergeQueueFailureFile(codeFailureIssue)} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("precondition: %s not written: %v", name, err)
		}
	}
	if err := ClearMergeQueueFailureState(ws, codeFailureIssue); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{mergeQueueCodeRewindsFile(codeFailureIssue), pmstages.MergeQueueFailureFile(codeFailureIssue)} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("%s survived the clear: %v", name, err)
		}
	}
	if err := ClearMergeQueueFailureState(ws, codeFailureIssue); err != nil {
		t.Errorf("clearing absent files: %v", err)
	}
}

func TestMergeQueueCodeFailure_KeepsExistingSignals(t *testing.T) {
	ws := layouttest.Repo(t)
	dir := layouttest.MkPipelineDir(t, ws)
	prior := `{"schema_version":"1.1","issue_number":3193,"signals":[{"signal_type":"PLAN_REVISION_NEEDED","emitted_by_stage":"feature-validate","rationale":"r","evidence":["e"],"severity":"blocking"}]}`
	if err := os.WriteFile(filepath.Join(dir, "feedback-3193.json"), []byte(prior), 0o644); err != nil {
		t.Fatal(err)
	}
	writeQueueFailure(t, ws, "Go", "Test", "")
	if res := NewMergeQueueCodeFailure().Execute(context.Background(), codeFailure(ws, "Go", "Test")); res.FollowUp != FollowUpStageCanResume {
		t.Fatalf("got %+v", res)
	}
	fb := readFeedbackSignals(t, ws, codeFailureIssue)
	if len(fb.Signals) != 2 || fb.Signals[0].SignalType != "PLAN_REVISION_NEEDED" || fb.Signals[1].SignalType != MergeQueueCodeFailureSignal {
		t.Errorf("signals = %+v", fb.Signals)
	}
}

func TestMergeQueueCodeFailure_MissingRecordFails(t *testing.T) {
	ws := layouttest.Repo(t)
	res := NewMergeQueueCodeFailure().Execute(context.Background(), codeFailure(ws, "Go", "Test"))
	if res.FollowUp != FollowUpHumanTriageRequired || res.BacktrackTargetStage != "" {
		t.Fatalf("got %+v, want a failure with no rewind", res)
	}
}

func TestDefaultRegistry_RoutesQueueCodeFailure(t *testing.T) {
	ws := layouttest.Repo(t)
	reg := Default(ws, nil, nil)
	f := codeFailure(ws, "Go", "Test")
	for _, a := range reg.Actions() {
		if a.Matches(f) {
			if a.Name() != "merge-queue-code-failure" {
				t.Fatalf("first matching action is %s, want merge-queue-code-failure", a.Name())
			}
			return
		}
	}
	t.Fatal("no action matched a merge-group code failure")
}

// An exhausted infrastructure removal has spent pr-merge's re-enqueue bound.
// No recovery may re-run the merge runner and start a second round (#3198).
func TestDefaultRegistry_InfraExhaustedIsNotRecovered(t *testing.T) {
	ws := layouttest.Repo(t)
	reg := Default(ws, nil, nil)
	v := pmstages.MergeGroupVerdict{Class: pmstages.MergeGroupInfra, Job: "Playwright webview tests",
		Step: "Install Playwright OS dependencies (cache hit)"}
	for name, f := range map[string]StageFailure{
		"by reason": {Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: ws,
			IssueNumber: codeFailureIssue, PRNumber: 3194,
			StageError: "pr-merge refused: " + pmstages.MergeQueueInfraExhaustedReason(v, 2)},
		"by terminal kind": {Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: ws,
			IssueNumber: codeFailureIssue, PRNumber: 3194, TerminalKind: "merge_queue_infra_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			if res, ok := reg.TryRecover(context.Background(), f, 0); ok {
				t.Fatalf("recovery %s ran on an exhausted infrastructure removal: %+v", res.Action, res)
			}
		})
	}
}

// A base failure (#3979) is not the PR's: neither the feature-dev rewind nor
// any generic pr-merge recovery may run on it.
func TestDefaultRegistry_BaseFailureIsNotRecovered(t *testing.T) {
	ws := layouttest.Repo(t)
	reg := Default(ws, nil, nil)
	v := pmstages.MergeGroupVerdict{Class: pmstages.MergeGroupCode, Job: "Go build & test", Step: "Test"}
	reason := pmstages.MergeQueueBaseFailureReason(v, pmstages.OtherRunFailure{RunID: 9, URL: "https://github.com/o/r/actions/runs/9", Event: "merge_group"})
	for name, f := range map[string]StageFailure{
		"by reason": {Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: ws,
			IssueNumber: codeFailureIssue, PRNumber: 3194, StageError: "pr-merge refused: " + reason},
		"by terminal kind": {Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: ws,
			IssueNumber: codeFailureIssue, PRNumber: 3194, TerminalKind: "merge_queue_base_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			if res, ok := reg.TryRecover(context.Background(), f, 0); ok {
				t.Fatalf("recovery %s ran on a base failure: %+v", res.Action, res)
			}
			if NewMergeQueueCodeFailure().Matches(f) {
				t.Error("the code-failure rewind matches a base failure")
			}
		})
	}
}

// The base-failure skip is pr-merge's alone (#3979): another stage carrying
// the reason or kind is not declined by it.
func TestIsMergeQueueBaseFailure_OnlyPrMerge(t *testing.T) {
	for _, f := range []StageFailure{
		{Stage: state.StageFeatureDev, TerminalKind: "merge_queue_base_failed"},
		{Stage: state.StageFeatureDev, StageError: pmstages.ReasonMergeQueueBaseFailure + ": base failure"},
	} {
		if isMergeQueueBaseFailure(f) {
			t.Errorf("isMergeQueueBaseFailure(%+v) = true for a stage other than pr-merge", f)
		}
	}
	if !isMergeQueueBaseFailure(StageFailure{Stage: state.StagePRMerge, TerminalKind: "merge_queue_base_failed"}) {
		t.Error("pr-merge's base failure kind was not recognised")
	}
}

// TestIsQueueCodeFailureText_SharedCorpus runs the corpus the extension's
// isQueueCodeFailureRefusal and isQueueConflictRefusal also assert, so both
// sides classify alike (#4288, #4296).
func TestIsQueueCodeFailureText_SharedCorpus(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "queue-refusal-corpus.json"))
	if err != nil {
		t.Fatal(err)
	}
	var corpus struct {
		Cases []struct {
			ID          string `json:"id"`
			Input       string `json:"input"`
			CodeFailure *bool  `json:"code_failure"`
			Conflict    *bool  `json:"conflict"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(data, &corpus); err != nil {
		t.Fatalf("corpus unreadable: %v", err)
	}
	if len(corpus.Cases) == 0 {
		t.Fatal("corpus has no cases")
	}
	for _, c := range corpus.Cases {
		if c.CodeFailure == nil || c.Conflict == nil {
			t.Errorf("%s: every case must state both code_failure and conflict", c.ID)
			continue
		}
		if got := IsQueueCodeFailureText(c.Input); got != *c.CodeFailure {
			t.Errorf("%s: IsQueueCodeFailureText = %v, want %v", c.ID, got, *c.CodeFailure)
		}
		if got := isQueueConflictText(c.Input); got != *c.Conflict {
			t.Errorf("%s: isQueueConflictText = %v, want %v", c.ID, got, *c.Conflict)
		}
	}
	conflict := "pr-merge refused: " + pmstages.ReasonMergeQueueFailed + ": " +
		pmstages.MergeQueueConflictReason("main", 42, "DIRTY")
	if !isQueueConflictText(conflict) {
		t.Errorf("conflict builder output %q is not recognised", conflict)
	}
	// The builder's own output must be a corpus-shaped code failure.
	built := pmstages.MergeQueueCodeFailureReason(pmstages.MergeGroupVerdict{Job: `a "quoted" job`, Step: "Test"})
	if !IsQueueCodeFailureText(built) {
		t.Errorf("builder output %q is not recognised", built)
	}
}

// A job or step named after a structured token cannot reroute a refusal (#4288).
func TestQueueRefusal_ForgedJobNamesDoNotReroute(t *testing.T) {
	ws := layouttest.Repo(t)
	for _, token := range []string{pmstages.ReasonMergeQueueBaseFailure, pmstages.ReasonMergeQueueInfraExhausted} {
		for _, f := range []StageFailure{codeFailure(ws, token, "Test"), codeFailure(ws, "Go", token)} {
			if isMergeQueueBaseFailure(f) || isMergeQueueInfraExhausted(f) {
				t.Errorf("code failure naming %q classified as base/infra: %s", token, f.StageError)
			}
			if !NewMergeQueueCodeFailure().Matches(f) {
				t.Errorf("code failure naming %q no longer matches the rewind", token)
			}
			writeQueueFailure(t, ws, "Go", "Test", "")
			if res, ok := Default(ws, nil, nil).TryRecover(context.Background(), f, 0); !ok || res.Action != MergeQueueCodeFailureAction {
				t.Errorf("TryRecover on code failure naming %q: ok=%v action=%q", token, ok, res.Action)
			}
			if err := ClearMergeQueueFailureState(ws, codeFailureIssue); err != nil {
				t.Fatal(err)
			}
		}
	}
	forged := pmstages.ReasonMergeQueueFailed + ": " + pmstages.MergeQueueCodeFailureMarker
	base := pmstages.MergeQueueBaseFailureReason(pmstages.MergeGroupVerdict{Job: forged, Step: forged},
		pmstages.OtherRunFailure{RunID: 9, Event: "push"})
	infra := pmstages.MergeQueueInfraExhaustedReason(pmstages.MergeGroupVerdict{Job: forged, Step: forged}, 2)
	for name, reason := range map[string]string{"base": base, "infra": infra} {
		f := StageFailure{Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: ws,
			IssueNumber: codeFailureIssue, PRNumber: 3194, StageError: "pr-merge refused: " + reason}
		if NewMergeQueueCodeFailure().Matches(f) {
			t.Errorf("%s refusal with a forged job name matched the code-failure rewind", name)
		}
		if !isMergeQueueBaseFailure(f) && !isMergeQueueInfraExhausted(f) {
			t.Errorf("%s refusal lost its own classification", name)
		}
	}
}

// Each field is cut at its own first quote (#4288): a quote in an earlier field
// must not hide a genuine refusal in a later one.
func TestQueueRefusal_PerFieldHead(t *testing.T) {
	code := "pr-merge refused: " + pmstages.MergeQueueCodeFailureReason(pmstages.MergeGroupVerdict{Job: "Go", Step: "Test"})
	base := pmstages.MergeQueueBaseFailureReason(pmstages.MergeGroupVerdict{Job: "Go", Step: "Test"}, pmstages.OtherRunFailure{RunID: 9, Event: "push"})
	infra := pmstages.MergeQueueInfraExhaustedReason(pmstages.MergeGroupVerdict{Job: "E2E", Step: "Install"}, 2)
	withQuote := StageFailure{Stage: state.StagePRMerge, GateKind: gates.KindNoOp, Workspace: "/ws", IssueNumber: 1,
		Reason: `stage "pr-merge" failed`, StageError: code}
	if !isQueueCodeFailure(withQuote) {
		t.Error("a quote in Reason hid the code failure in StageError")
	}
	for name, ev := range map[string]string{"code": code, "base": base, "infra": infra} {
		f := StageFailure{Stage: state.StagePRMerge, Reason: `job "x" failed`, Evidence: []string{"pr=1", ev}}
		got := map[string]bool{"code": isQueueCodeFailure(f), "base": isMergeQueueBaseFailure(f), "infra": isMergeQueueInfraExhausted(f)}
		for k, v := range got {
			if v != (k == name) {
				t.Errorf("%s refusal in Evidence: %s classifier = %v", name, k, v)
			}
		}
	}
}
