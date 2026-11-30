// Tests for the learning/calibration outcome written at the extension terminal
// funnel (#304).
//
// Before this, the outcome corpus (.nightgauge/pipeline/history/outcomes.jsonl)
// had exactly ONE writer: scheduler.recordOutcome, reachable only from
// Scheduler.runPipeline. Extension runs go ConcurrentPipelineManager →
// HeadlessOrchestrator → pipeline.notifyComplete and never enter that loop, so
// in the mode the product is actually operated in nothing recorded an outcome —
// while HeadlessOrchestrator's own comment asserted the Go side "records
// outcomes ... on every pipeline completion".
//
// These tests pin the corpus write at the IPC seam, pin BOTH deliberate
// non-recording states separately, and — because "a file exists" was never the
// bar — pin every field where a degenerate value is indistinguishable from a
// real one: the corpus this fix replaces was 8/8 model-less, 8/8
// complexityScore 0, 8/8 predictedSize "small" and 8/8 actualSize absent.
package ipc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/diagnostics"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/intelligence/learning"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/platform"
	"github.com/nightgauge/nightgauge/internal/state"
)

// outcomesPath is the corpus for one repo root. Per-repo, NOT workspace-scoped:
// the outcome is derived from the run record, and a run's persisted state lands
// in its target repo (#215/#232). loop-verdicts and `learn tune` read one
// --workdir and read that root's run history beside it.
func outcomesPath(t *testing.T, root string) string {
	t.Helper()
	return filepath.Join(layouttest.PipelineDir(t, root), "history", "outcomes.jsonl")
}

// readOutcomes returns the corpus entries under root. A missing file returns
// (nil, false) — distinct from an existing-but-empty file, which returns
// (nil, true). "Never written" and "written empty" are different failures and
// must not share a return shape (#166).
func readOutcomes(t *testing.T, root string) ([]learning.Outcome, bool) {
	t.Helper()
	data, err := os.ReadFile(outcomesPath(t, root))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false
		}
		t.Fatalf("read outcomes.jsonl: %v", err)
	}
	var out []learning.Outcome
	for _, line := range splitLinesTest(data) {
		if len(line) == 0 {
			continue
		}
		var o learning.Outcome
		if err := json.Unmarshal(line, &o); err != nil {
			t.Fatalf("decode outcome line: %v\nline=%q", err, string(line))
		}
		out = append(out, o)
	}
	return out, true
}

// loadCapturedFixture reads one redacted, REAL artifact from
// internal/ipc/testdata/outcome-gap (see that directory's README.md for
// provenance and scripts/capture-outcome-gap-fixture.sh for capture).
func loadCapturedFixture(t *testing.T, name string, into any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "outcome-gap", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	if err := json.Unmarshal(data, into); err != nil {
		t.Fatalf("decode fixture %s: %v", name, err)
	}
}

func loadCapturedRunRecord(t *testing.T, name string) state.V2RunRecord {
	t.Helper()
	var rec state.V2RunRecord
	loadCapturedFixture(t, name, &rec)
	return rec
}

// capturedClassification returns the classification the captured
// issue-context.json fixture produces through the production loader — i.e. the
// real routing prediction (complexity score, predicted dev model, size label)
// a real run was picked up under.
func capturedClassification(t *testing.T, issueNumber int) issueClassification {
	t.Helper()
	root := layouttest.Repo(t)
	writeCapturedIssueContext(t, root, issueNumber)
	cls := loadIssueClassification(root, "", issueNumber)
	if cls.ComplexityScore <= 0 || cls.PredictedModel == "" || cls.Size == "" {
		t.Fatalf("captured issue-context fixture is degenerate: %+v", cls)
	}
	return cls
}

// writeCapturedIssueContext plants the captured issue-{N}.json under root,
// renumbered for the run under test. This is the file the notifyComplete
// handler reads for labels, size, complexity score and predicted model — the
// fixture is real captured routing data, not an invented shape (#166).
func writeCapturedIssueContext(t *testing.T, root string, issueNumber int) {
	t.Helper()
	var ctx map[string]any
	loadCapturedFixture(t, "issue-context.json", &ctx)
	ctx["issue_number"] = issueNumber

	dir := layouttest.PipelineDir(t, root)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir pipeline dir: %v", err)
	}
	data, err := json.Marshal(ctx)
	if err != nil {
		t.Fatalf("encode issue context: %v", err)
	}
	path := filepath.Join(dir, fmt.Sprintf("issue-%d.json", issueNumber))
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write issue context: %v", err)
	}
}

// THE KEY REGRESSION TEST (#304). An extension-path run that reaches
// pipeline.notifyComplete must append exactly one learning outcome — and that
// outcome must carry real signal, not an all-zero husk.
//
// Against unfixed code this fails at the existence assertion: internal/ipc did
// not import the learning package at all. Against the FIRST fix attempt it
// still fails, on complexityScore/predictedSize/actualSize — the fields that
// stayed degenerate.
func TestNotifyComplete_WritesLearningOutcome(t *testing.T) {
	dir := layouttest.Repo(t)
	writeCapturedIssueContext(t, dir, 304)
	s := NewServer(nil, WithWorkspaceRoot(dir))

	transition := s.methods["pipeline.notifyStageTransition"]
	complete := s.methods["pipeline.notifyComplete"]

	if _, err := transition(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":304,"stage":"feature-dev","status":"running","model":"claude-sonnet-5","adapter":"claude","runId":"01900130-0000-7000-8000-000000000304"}`)); err != nil {
		t.Fatalf("notifyStageTransition(running): %v", err)
	}
	if _, err := transition(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":304,"stage":"feature-dev","status":"complete","model":"claude-sonnet-5","adapter":"claude","inputTokens":1200,"outputTokens":340,"costUsd":0.42,"runId":"01900130-0000-7000-8000-000000000304"}`)); err != nil {
		t.Fatalf("notifyStageTransition(complete): %v", err)
	}
	// The record's duration is wall-clock now-StartedAt truncated to whole
	// milliseconds; a fast runner finishes this sequence inside 1ms and the
	// DurationMs > 0 assertion below then reads 0. Guarantee a measurable run.
	time.Sleep(2 * time.Millisecond)
	if _, err := complete(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":304,"success":true,"totalDurationMs":1000,"runId":"01900130-0000-7000-8000-000000000304"}`)); err != nil {
		t.Fatalf("notifyComplete: %v", err)
	}

	outcomes, exists := readOutcomes(t, dir)
	if !exists {
		t.Fatalf("no learning outcome corpus at %s — the extension terminal funnel recorded nothing (#304)", outcomesPath(t, dir))
	}
	if len(outcomes) != 1 {
		t.Fatalf("expected exactly one learning outcome, got %d", len(outcomes))
	}
	o := outcomes[0]

	// Non-empty assertions, one per field where a degenerate value is the
	// pre-fix failure mode. A record that exists but reads all-zero is the same
	// blindness with a file on disk.
	if o.Repo == "" {
		t.Error("Repo is empty — the outcome cannot be attributed to a repository")
	}
	if o.IssueNumber != 304 {
		t.Errorf("IssueNumber = %d, want 304", o.IssueNumber)
	}
	if !o.Success {
		t.Error("Success = false for a run that completed")
	}
	if o.PredictedModel == "" {
		t.Error("PredictedModel is empty — issue-304.json carries routing.pickup_recommendation.dev_model, so the router's prediction must reach the corpus (every pre-#304 record was model-less)")
	}
	if o.ActualModel == "" {
		t.Error("ActualModel is empty — the run reported a served model")
	}
	// complexityScore 0 is IN RANGE (SizeBucketForScore(0)=="small"), so an
	// unrecorded score is indistinguishable from a genuinely trivial issue. The
	// score is in the same issue-{N}.json the handler already opens for labels.
	if o.ComplexityScore <= 0 {
		t.Errorf("ComplexityScore = %d, want > 0 — the run's issue-304.json carries routing.complexity_score, and 0 is indistinguishable from a trivial issue (#304)", o.ComplexityScore)
	}
	// PredictedSize: the captured context carries size:M AND a real complexity
	// score, so the router made a size prediction and it must be recorded in the
	// small|medium|large vocabulary both writers share.
	if o.PredictedSize == "" {
		t.Error("PredictedSize is empty despite a size:* label and a known complexity score")
	}
	if !isSizeBucket(o.PredictedSize) {
		t.Errorf("PredictedSize = %q — not a small|medium|large bucket; the size:* vocabulary (XS|S|M|L|XL) can never equal the bucket vocabulary the other writer uses, so calibration would report a measured 0%% forever", o.PredictedSize)
	}
	// This fixture never emits a pr-create stage exit, so ActualSize must stay
	// ABSENT. It must never be re-derived from the issue's size:* label — that is
	// one of the same pre-run inputs PredictedSize comes from, so the "accuracy"
	// would measure the scoring arithmetic. This run is exactly the case that
	// exposed it: size:M + priority:critical scores 5, so the label-derived
	// version books a MISS ("medium" vs "small") for a run the router sized
	// correctly.
	if o.ActualSize != "" {
		t.Errorf("ActualSize = %q, want empty — this run never reached the pr-create measurement seam, and rebucketing the size:* label makes the pair circular (#304)", o.ActualSize)
	}
	if o.DurationMs <= 0 {
		t.Errorf("DurationMs = %d, want > 0", o.DurationMs)
	}
	if o.InputTokens <= 0 {
		t.Errorf("InputTokens = %d, want > 0 (the run reported 1200)", o.InputTokens)
	}
	if o.OutputTokens <= 0 {
		t.Errorf("OutputTokens = %d, want > 0 (the run reported 340)", o.OutputTokens)
	}
	if o.CostUSD <= 0 {
		t.Errorf("CostUSD = %f, want > 0 (the run reported 0.42)", o.CostUSD)
	}
	if o.CompletedAt.IsZero() {
		t.Error("CompletedAt is the zero time — every such outcome sorts to the front of the corpus")
	}
	if o.FailedStage != "" {
		t.Errorf("FailedStage = %q on a successful run, want empty", o.FailedStage)
	}

	// The same derivation must land on the run record, exactly as
	// scheduler.recordOutcome's return value is threaded into recordV2History.
	records := readHistoryRecords(t, dir)
	if len(records) != 1 {
		t.Fatalf("expected exactly one RunRecord, got %d", len(records))
	}
	if records[0].Routing.ComplexityScore != o.ComplexityScore {
		t.Errorf("RunRecord.Routing.ComplexityScore = %d, outcome says %d — the two sinks disagree",
			records[0].Routing.ComplexityScore, o.ComplexityScore)
	}
	if records[0].OutcomePrediction == nil {
		t.Fatal("RunRecord.OutcomePrediction is nil — the predicted-vs-actual routing fields never reached the record")
	}
	if got := records[0].OutcomePrediction.PredictedModel; got != o.PredictedModel {
		t.Errorf("RunRecord.OutcomePrediction.PredictedModel = %q, outcome says %q — the two sinks disagree", got, o.PredictedModel)
	}
	if got := records[0].OutcomePrediction.ActualModel; got != o.ActualModel {
		t.Errorf("RunRecord.OutcomePrediction.ActualModel = %q, outcome says %q — the two sinks disagree", got, o.ActualModel)
	}
}

// TestNotifyComplete_UsesPreMergeLinesCapturedAtPRCreate pins the extension
// writer's half of #369. diagnostics.recordStageExit is the last shared Go
// seam before pr-merge, so it captures the still-live branch diff onto the run
// snapshot; notifyComplete must carry that independent measurement into both
// the learning corpus and the V2 run record.
func TestNotifyComplete_UsesPreMergeLinesCapturedAtPRCreate(t *testing.T) {
	dir := initTempGitRepo(t)
	for _, args := range [][]string{
		{"git", "-C", dir, "branch", "-M", "main"},
		{"git", "-C", dir, "checkout", "-b", "fix/369-measure"},
	} {
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# test\none\ntwo\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeCapturedIssueContext(t, dir, 369)

	const runID = "01900130-0000-7000-8000-000000000369"
	s := NewServer(nil, WithWorkspaceRoot(dir))
	transition := s.methods["pipeline.notifyStageTransition"]
	stageExit := s.methods["diagnostics.recordStageExit"]
	complete := s.methods["pipeline.notifyComplete"]

	if _, err := transition(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":369,"stage":"feature-dev","status":"running","model":"claude-sonnet-5","adapter":"claude","runId":"`+runID+`"}`)); err != nil {
		t.Fatalf("notifyStageTransition(running): %v", err)
	}
	if _, err := transition(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":369,"stage":"feature-dev","status":"complete","model":"claude-sonnet-5","adapter":"claude","runId":"`+runID+`"}`)); err != nil {
		t.Fatalf("notifyStageTransition(complete): %v", err)
	}
	exitRaw, err := json.Marshal(RecordStageExitParams{
		Repo: "nightgauge/acmeapp", IssueNumber: 369, Stage: "pr-create",
		Success: true, RunID: runID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stageExit(t.Context(), exitRaw); err != nil {
		t.Fatalf("diagnostics.recordStageExit(pr-create): %v", err)
	}
	if _, err := complete(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":369,"success":true,"totalDurationMs":1000,"runId":"`+runID+`"}`)); err != nil {
		t.Fatalf("notifyComplete: %v", err)
	}

	outcomes, exists := readOutcomes(t, dir)
	if !exists || len(outcomes) != 1 {
		t.Fatalf("outcomes = %v, exists=%v; want exactly one", outcomes, exists)
	}
	if outcomes[0].ActualSize != "small" {
		t.Errorf("ActualSize = %q, want small from the measured 3-line pre-merge diff", outcomes[0].ActualSize)
	}
	records := readHistoryRecords(t, dir)
	if len(records) != 1 || records[0].OutcomePrediction == nil {
		t.Fatalf("run records = %+v, want one record with outcome_prediction", records)
	}
	if got := records[0].OutcomePrediction.ActualSize; got != outcomes[0].ActualSize {
		t.Errorf("RunRecord actual_size = %q, outcome actualSize = %q", got, outcomes[0].ActualSize)
	}
}

// TestNotifyComplete_MeasuresAFailedRunsDiff pins the extension writer's half
// of #3687: a run that failed before pr-create is sized from its branch diff,
// on both the outcome row and the run record; a zero-line diff stays absent.
func TestNotifyComplete_MeasuresAFailedRunsDiff(t *testing.T) {
	for _, withDiff := range []bool{true, false} {
		dir := initTempGitRepo(t)
		args := [][]string{
			{"git", "-C", dir, "branch", "-M", "main"},
			{"git", "-C", dir, "checkout", "-b", "feat/3687-measure"},
		}
		for _, a := range args {
			if out, err := exec.Command(a[0], a[1:]...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %v\n%s", a, err, out)
			}
		}
		if withDiff {
			if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# test\none\ntwo\nthree\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		writeCapturedIssueContext(t, dir, 369)

		const runID = "01900130-0000-7000-8000-000000003687"
		s := NewServer(nil, WithWorkspaceRoot(dir))
		transition := s.methods["pipeline.notifyStageTransition"]
		complete := s.methods["pipeline.notifyComplete"]
		if _, err := transition(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":369,"stage":"feature-dev","status":"running","model":"claude-sonnet-5","adapter":"claude","runId":"`+runID+`"}`)); err != nil {
			t.Fatalf("notifyStageTransition(running): %v", err)
		}
		if _, err := complete(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":369,"success":false,"error":"boom","totalDurationMs":1000,"runId":"`+runID+`"}`)); err != nil {
			t.Fatalf("notifyComplete: %v", err)
		}

		outcomes, exists := readOutcomes(t, dir)
		if !exists || len(outcomes) != 1 {
			t.Fatalf("withDiff=%v: outcomes = %v, exists=%v; want exactly one", withDiff, outcomes, exists)
		}
		o := outcomes[0]
		if o.TerminalKind == "" || o.FailedStage == "" {
			t.Errorf("withDiff=%v: terminalKind=%q failedStage=%q, want both set", withDiff, o.TerminalKind, o.FailedStage)
		}
		records := readHistoryRecords(t, dir)
		if len(records) != 1 {
			t.Fatalf("withDiff=%v: want one run record, got %d", withDiff, len(records))
		}
		if withDiff {
			if o.ActualSize != "small" || o.ActualSize5 != "XS" {
				t.Errorf("sizes = %q / %q, want small / XS from the 3-line failed-run diff", o.ActualSize, o.ActualSize5)
			}
			if records[0].ActualLinesChanged == nil || records[0].OutcomePrediction == nil ||
				records[0].OutcomePrediction.ActualSize != o.ActualSize {
				t.Errorf("run record does not carry the failed-run measurement: %+v", records[0].OutcomePrediction)
			}
		} else if o.ActualSize != "" || o.ActualSize5 != "" || records[0].ActualLinesChanged != nil {
			t.Errorf("zero-line diff sized the run: %q / %q", o.ActualSize, o.ActualSize5)
		}
	}
}

// THE FLAGSHIP MATCH/MISS PAIR (#304). The corpus's only measurable pair is
// predicted-vs-actual MODEL, and the captured fixtures make both verdicts
// reachable: a run routed to sonnet that ran feature-dev on sonnet is a HIT, and
// the same run with a different model served is a MISS.
//
// This is the test that fails if either round-2 defect comes back. Reintroduce
// the tautology (actual := predicted) and the mis-routed case reports a match.
// Reintroduce dominant-cost attribution and the mis-routed case reports a match
// too, because the run's most expensive stage is not the one the prediction is
// about.
func TestLearningOutcomeFor_ModelPairMatchesWhenRoutedRight_MissesWhenNot(t *testing.T) {
	base := loadCapturedRunRecord(t, "run-record.json")
	cls := capturedClassification(t, base.IssueNumber)
	if cls.PredictedModel != "sonnet" {
		t.Fatalf("precondition: captured context predicts %q, expected sonnet", cls.PredictedModel)
	}

	// The run as captured: the router said sonnet, feature-dev served
	// claude-sonnet-5. Correctly routed → the pair must AGREE.
	hit, decision := learningOutcomeFor(base, cls, sizeResFor(cls), nil, "acme/widget", time.Now())
	if decision != outcomeRecord {
		t.Fatalf("decision = %s, want %s", decision, outcomeRecord)
	}
	if hit.PredictedModel == "" || hit.ActualModel == "" {
		t.Fatalf("unmeasurable pair: predicted=%q actual=%q", hit.PredictedModel, hit.ActualModel)
	}
	if hit.PredictedModel != hit.ActualModel {
		t.Errorf("correctly-routed run records a MISS: predicted %q, actual %q — the calibration loop can never report a hit and no routing improvement could move it",
			hit.PredictedModel, hit.ActualModel)
	}

	// Now mis-route it: the router still said sonnet, but the implementation
	// stage ran on opus. The pair must DISAGREE.
	misrouted := loadCapturedRunRecord(t, "run-record.json")
	dev := misrouted.Stages[string(orchestrator.OutcomeModelStage)]
	if dev.ModelSelection == nil {
		t.Fatalf("precondition: captured record has no %s model_selection", orchestrator.OutcomeModelStage)
	}
	dev.ModelSelection = &state.V2ModelSelect{Model: "claude-opus-5", Source: dev.ModelSelection.Source}
	misrouted.Stages[string(orchestrator.OutcomeModelStage)] = dev

	miss, _ := learningOutcomeFor(misrouted, cls, sizeResFor(cls), nil, "acme/widget", time.Now())
	if miss.ActualModel != "opus" {
		t.Errorf("ActualModel = %q, want %q — actual must be the model the implementation stage served", miss.ActualModel, "opus")
	}
	if miss.PredictedModel == miss.ActualModel {
		t.Errorf("mis-routed run records a MATCH: predicted %q, actual %q — a routing miss the corpus cannot see is the tautology this field had before (#304)",
			miss.PredictedModel, miss.ActualModel)
	}
}

func isSizeBucket(v string) bool {
	return v == "small" || v == "medium" || v == "large"
}

// The corpus must land in the run's TARGET repo — the same root as the run
// record it is derived from (#215/#232) — NOT in s.workspaceRoot.
//
// s.workspaceRoot is not a workspace root at all: it is a mutable pointer to
// the workspace's ACTIVE repo, reassigned by workspace.setRoot whenever the
// extension's resolveActiveRepository picks a different repo (in a multi-repo
// workspace, whichever repo owns the focused editor). Rooting the corpus there
// files repo B's outcome under repo A the moment the operator clicks into a
// different file, and repo B's corpus stays empty forever.
//
// Against the pre-fix code this fails on the FIRST assertion: the outcome
// lands under the active repo, and the target repo has no corpus at all.
func TestNotifyComplete_RecordsOutcomeInTargetRepoNotActiveRepo(t *testing.T) {
	activeRepoRoot := layouttest.Repo(t) // what workspace.setRoot last pointed at
	targetRepoRoot := layouttest.Repo(t) // the repo this run actually belongs to
	writeCapturedIssueContext(t, targetRepoRoot, 3044)

	s := NewServer(nil, WithWorkspaceRoot(activeRepoRoot))
	s.RegisterRepo("acme", "widget", targetRepoRoot)

	transition := s.methods["pipeline.notifyStageTransition"]
	complete := s.methods["pipeline.notifyComplete"]

	if _, err := transition(t.Context(), []byte(`{"repo":"acme/widget","issueNumber":3044,"stage":"feature-dev","status":"running","model":"claude-sonnet-5","runId":"01900be4-0000-7000-8000-000000003044"}`)); err != nil {
		t.Fatalf("notifyStageTransition(running): %v", err)
	}
	if _, err := transition(t.Context(), []byte(`{"repo":"acme/widget","issueNumber":3044,"stage":"feature-dev","status":"complete","model":"claude-sonnet-5","inputTokens":10,"outputTokens":20,"costUsd":0.5,"runId":"01900be4-0000-7000-8000-000000003044"}`)); err != nil {
		t.Fatalf("notifyStageTransition(complete): %v", err)
	}
	if _, err := complete(t.Context(), []byte(`{"repo":"acme/widget","issueNumber":3044,"success":true,"totalDurationMs":900,"runId":"01900be4-0000-7000-8000-000000003044"}`)); err != nil {
		t.Fatalf("notifyComplete: %v", err)
	}

	outcomes, exists := readOutcomes(t, targetRepoRoot)
	if !exists {
		t.Fatalf("no corpus in the run's TARGET repo (%s) — the outcome was filed under a different repo than the run record it came from (#215/#304)", targetRepoRoot)
	}
	if len(outcomes) != 1 {
		t.Fatalf("expected exactly one outcome in the target repo, got %d", len(outcomes))
	}
	if outcomes[0].Repo != "acme/widget" {
		t.Errorf("Repo = %q, want %q", outcomes[0].Repo, "acme/widget")
	}

	if _, exists := readOutcomes(t, activeRepoRoot); exists {
		t.Errorf("the ACTIVE repo (%s) must have no corpus — repo A would accumulate repo B's runs and both corpora would describe runs their own history files never saw", activeRepoRoot)
	}

	// Both sinks in one place: the run record went to the target repo too.
	if got := len(readHistoryRecords(t, targetRepoRoot)); got != 1 {
		t.Errorf("expected 1 RunRecord in the target repo, got %d", got)
	}
	if got := len(readHistoryRecords(t, activeRepoRoot)); got != 0 {
		t.Errorf("expected 0 RunRecords in the active repo, got %d", got)
	}
}

// Predicted and actual must be about the SAME STAGE.
//
// predictedModel is routing.pickup_recommendation.dev_model — the router's
// choice for the implementation stage. So actualModel must be what THAT stage
// served. Attributing the run to whichever stage dominated its COST compares two
// different quantities: this run spends $6.00 on an opus feature-validate while
// feature-dev, the stage the prediction is about, never reported a model at all.
// Cost attribution books the run as an opus routing MISS against a sonnet
// prediction — a plausible-looking value that measures a stage the prediction
// never referred to, and unlike an empty one it is never logged.
//
// Against the round-2 code this fails with ActualModel = "opus".
func TestNotifyComplete_AttributesModelToTheStageThePredictionIsAbout(t *testing.T) {
	dir := layouttest.Repo(t)
	writeCapturedIssueContext(t, dir, 3045)
	s := NewServer(nil, WithWorkspaceRoot(dir))

	transition := s.methods["pipeline.notifyStageTransition"]
	complete := s.methods["pipeline.notifyComplete"]

	// feature-dev runs but never reports a served model (a non-Claude adapter,
	// or resolved-then-killed) — so the run measures NOTHING about the model the
	// prediction was for.
	for _, msg := range []string{
		`{"repo":"nightgauge/acmeapp","issueNumber":3045,"stage":"feature-dev","status":"running","runId":"01900be5-0000-7000-8000-000000003045"}`,
		`{"repo":"nightgauge/acmeapp","issueNumber":3045,"stage":"feature-dev","status":"complete","inputTokens":10,"outputTokens":10,"costUsd":0.001,"runId":"01900be5-0000-7000-8000-000000003045"}`,
		`{"repo":"nightgauge/acmeapp","issueNumber":3045,"stage":"feature-validate","status":"running","model":"claude-opus-5","runId":"01900be5-0000-7000-8000-000000003045"}`,
		`{"repo":"nightgauge/acmeapp","issueNumber":3045,"stage":"feature-validate","status":"complete","model":"claude-opus-5","inputTokens":5000,"outputTokens":9000,"costUsd":6.00,"runId":"01900be5-0000-7000-8000-000000003045"}`,
		`{"repo":"nightgauge/acmeapp","issueNumber":3045,"stage":"pr-merge","status":"running","model":"claude-haiku-4-5-20251001","runId":"01900be5-0000-7000-8000-000000003045"}`,
		`{"repo":"nightgauge/acmeapp","issueNumber":3045,"stage":"pr-merge","status":"complete","model":"claude-haiku-4-5-20251001","inputTokens":20,"outputTokens":30,"costUsd":0.01,"runId":"01900be5-0000-7000-8000-000000003045"}`,
	} {
		if _, err := transition(t.Context(), []byte(msg)); err != nil {
			t.Fatalf("notifyStageTransition: %v\nmsg=%s", err, msg)
		}
	}
	if _, err := complete(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":3045,"success":true,"totalDurationMs":5000,"runId":"01900be5-0000-7000-8000-000000003045"}`)); err != nil {
		t.Fatalf("notifyComplete: %v", err)
	}

	outcomes, exists := readOutcomes(t, dir)
	if !exists || len(outcomes) != 1 {
		t.Fatalf("expected exactly one learning outcome (exists=%v, n=%d)", exists, len(outcomes))
	}
	o := outcomes[0]
	if o.ActualModel != "" {
		t.Errorf("ActualModel = %q, want empty — %s served no model, and naming the run's most expensive stage instead records a routing miss for a stage the prediction was never about",
			o.ActualModel, orchestrator.OutcomeModelStage)
	}
	if o.PredictedModel != "sonnet" {
		t.Errorf("PredictedModel = %q, want sonnet — the prediction is still known and worth recording", o.PredictedModel)
	}
	if o.CostUSD < 6 {
		t.Errorf("CostUSD = %f, want ≈6.011 — the run's spend is still recorded in full for the cost loop", o.CostUSD)
	}
}

// The refusal fallback is a real measurement and must survive, scoped to the
// implementation stage: when the CLI silently retried a safety-refused
// feature-dev turn on another model, the fallback is what produced the code
// (#91). A swap in some OTHER stage is not evidence about the dev prediction.
func TestServedDevModel_RefusalFallbackIsScopedToTheDevStage(t *testing.T) {
	rec := loadCapturedRunRecord(t, "run-record.json")
	rec.Stages = map[string]state.V2StageDetail{} // force the runtime fallback path

	snap := state.NewRuntimeState("acme/widget", 1, "item", newTestRunID())
	snap.RecordStageModel(state.StagePRMerge, "claude-haiku-4-5-20251001")
	snap.RecordModelRefusalFallback(state.StagePRMerge, "claude-sonnet-5", "claude-haiku-4-5-20251001", "safety")
	if got := servedDevModel(rec, snap.Snapshot(), "sonnet"); got != "" {
		t.Errorf("servedDevModel = %q, want empty — a pr-merge refusal swap says nothing about the model feature-dev served", got)
	}

	snap.RecordStageModel(state.StageFeatureDev, "claude-sonnet-5")
	snap.RecordModelRefusalFallback(state.StageFeatureDev, "claude-sonnet-5", "claude-opus-5", "safety")
	if got := servedDevModel(rec, snap.Snapshot(), "sonnet"); got != "opus" {
		t.Errorf("servedDevModel = %q, want %q — the model that actually served the refused dev turn is the one that produced the output (#91)", got, "opus")
	}
}

// A FAILED extension-path run must also produce an outcome — naming the stage
// it died in. Pre-#304 the corpus saw neither successes nor failures from this
// path, so the reliability loop's success rate was computed entirely from
// autonomous runs.
func TestNotifyComplete_WritesLearningOutcomeForFailure(t *testing.T) {
	dir := layouttest.Repo(t)
	s := NewServer(nil, WithWorkspaceRoot(dir))

	transition := s.methods["pipeline.notifyStageTransition"]
	complete := s.methods["pipeline.notifyComplete"]

	if _, err := transition(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":3041,"stage":"feature-dev","status":"running","model":"claude-sonnet-5","adapter":"claude","runId":"01900be1-0000-7000-8000-000000003041"}`)); err != nil {
		t.Fatalf("notifyStageTransition(running): %v", err)
	}
	if _, err := transition(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":3041,"stage":"feature-dev","status":"failed","model":"claude-sonnet-5","adapter":"claude","inputTokens":900,"outputTokens":100,"costUsd":0.31,"error":"tests failed: 3 assertions","runId":"01900be1-0000-7000-8000-000000003041"}`)); err != nil {
		t.Fatalf("notifyStageTransition(failed): %v", err)
	}
	if _, err := complete(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":3041,"success":false,"totalDurationMs":2000,"runId":"01900be1-0000-7000-8000-000000003041"}`)); err != nil {
		t.Fatalf("notifyComplete: %v", err)
	}

	outcomes, exists := readOutcomes(t, dir)
	if !exists {
		t.Fatalf("no learning outcome corpus at %s — a failed extension-path run recorded nothing (#304)", outcomesPath(t, dir))
	}
	if len(outcomes) != 1 {
		t.Fatalf("expected exactly one learning outcome, got %d", len(outcomes))
	}
	o := outcomes[0]
	if o.Success {
		t.Error("Success = true for a failed run")
	}
	if o.FailedStage != "feature-dev" {
		t.Errorf("FailedStage = %q, want %q — a failure with no stage cannot feed stage-reliability analysis", o.FailedStage, "feature-dev")
	}
	if o.CostUSD <= 0 {
		t.Errorf("CostUSD = %f, want > 0 — a failed run still spent money and the cost loop must see it", o.CostUSD)
	}
	// No issue-{N}.json exists for this run: the prediction fields must be
	// EMPTY, not defaulted. An absent value is excluded from the accuracy
	// denominators; a fabricated one is counted as a measurement.
	if o.PredictedModel != "" {
		t.Errorf("PredictedModel = %q, want empty — no issue context exists, and inventing a default (the scheduler's loadIssueContext returns \"sonnet\") is a fabricated prediction", o.PredictedModel)
	}
	if o.PredictedSize != "" {
		t.Errorf("PredictedSize = %q, want empty — an unscored run must not be spelled like a real bucket", o.PredictedSize)
	}
	if o.ComplexityScore != 0 {
		t.Errorf("ComplexityScore = %d, want 0 for an unscored run", o.ComplexityScore)
	}
}

// #305 parity: a blocked-dependency deferral is a NON-FAILURE that did no work.
// It must not enter the corpus at all — booking it as Success:false would tell
// the reliability loop the pipeline failed when it deliberately declined to run.
// Pinned separately from the network-unavailable skip so a regression cannot
// merge the two into one "didn't record" branch.
func TestNotifyComplete_SkipsOutcomeForDeferral(t *testing.T) {
	dir := layouttest.Repo(t)
	s := NewServer(nil, WithWorkspaceRoot(dir))

	transition := s.methods["pipeline.notifyStageTransition"]
	complete := s.methods["pipeline.notifyComplete"]

	if _, err := transition(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":3042,"stage":"issue-pickup","status":"running","runId":"01900be2-0000-7000-8000-000000003042"}`)); err != nil {
		t.Fatalf("notifyStageTransition(running): %v", err)
	}
	if _, err := complete(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":3042,"success":false,"deferred":true,"totalDurationMs":50,"runId":"01900be2-0000-7000-8000-000000003042"}`)); err != nil {
		t.Fatalf("notifyComplete: %v", err)
	}

	// The run record must still exist (the deferral is booked as a non-failure
	// run) — proving the absent outcome is a decision, not a dead handler.
	if records := readHistoryRecords(t, dir); len(records) != 1 {
		t.Fatalf("expected the deferral's RunRecord to be written, got %d records", len(records))
	}
	if outcomes, exists := readOutcomes(t, dir); exists {
		t.Fatalf("a deferral must not enter the learning corpus; got %d outcome(s): %+v", len(outcomes), outcomes)
	}
}

// #3296 parity: a run killed by extended GitHub connectivity loss is
// environmental noise, not signal about model or stage performance. The Go
// scheduler skips it; the extension seam must skip it identically, or the two
// paths disagree about what the corpus means.
func TestNotifyComplete_SkipsOutcomeForNetworkUnavailable(t *testing.T) {
	dir := layouttest.Repo(t)
	s := NewServer(nil, WithWorkspaceRoot(dir))

	transition := s.methods["pipeline.notifyStageTransition"]
	complete := s.methods["pipeline.notifyComplete"]

	if _, err := transition(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":3043,"stage":"feature-dev","status":"running","model":"claude-sonnet-5","runId":"01900be3-0000-7000-8000-000000003043"}`)); err != nil {
		t.Fatalf("notifyStageTransition(running): %v", err)
	}
	if _, err := transition(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":3043,"stage":"feature-dev","status":"failed","error":"network unavailable: extended GitHub connectivity loss","runId":"01900be3-0000-7000-8000-000000003043"}`)); err != nil {
		t.Fatalf("notifyStageTransition(failed): %v", err)
	}
	if _, err := complete(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":3043,"success":false,"totalDurationMs":2000,"runId":"01900be3-0000-7000-8000-000000003043"}`)); err != nil {
		t.Fatalf("notifyComplete: %v", err)
	}

	records := readHistoryRecords(t, dir)
	if len(records) != 1 {
		t.Fatalf("expected exactly one RunRecord, got %d", len(records))
	}
	if records[0].TerminalFailureKind != orchestrator.TerminalKindNetworkUnavailable {
		t.Fatalf("precondition failed: TerminalFailureKind = %q, want %q",
			records[0].TerminalFailureKind, orchestrator.TerminalKindNetworkUnavailable)
	}
	if outcomes, exists := readOutcomes(t, dir); exists {
		t.Fatalf("a network-unavailable failure must not enter the learning corpus; got %d outcome(s): %+v", len(outcomes), outcomes)
	}
}

// Fixture-driven (#166): the mapper is exercised against a REAL captured
// extension-path run record plus a REAL captured routing classification. It
// must produce a NON-DEGENERATE outcome — the existing corpus is 8/8
// predictedModel:"", complexityScore:0, predictedSize:"small", actualSize
// absent, and shipping a fix that reproduces that shape would look done and
// change nothing measurable.
func TestLearningOutcomeFor_FromCapturedRunRecord(t *testing.T) {
	rec := loadCapturedRunRecord(t, "run-record.json")
	cls := capturedClassification(t, rec.IssueNumber)
	// The captured record predates this fix, so its own routing/size fields are
	// the degenerate values #304 is about. Project the classification onto it
	// exactly as the notifyComplete handler now does before deriving.
	rec.Routing.ComplexityScore = cls.ComplexityScore
	rec.Size = &cls.Size

	o, decision := learningOutcomeFor(rec, cls, sizeResFor(cls), nil, "acme/widget", time.Now())
	if decision != outcomeRecord {
		t.Fatalf("decision = %s, want %s for a completed real run", decision, outcomeRecord)
	}

	if !o.Success {
		t.Errorf("Success = false, but the captured record's outcome is %q", rec.Outcome)
	}
	if o.PredictedModel == "" {
		t.Error("PredictedModel is empty — the captured issue context carries routing.pickup_recommendation.dev_model")
	}
	if o.ActualModel == "" {
		t.Error("ActualModel is empty — the captured record carries stages[*].model_selection.model, so the mapper reproduced the degenerate pre-#304 corpus shape")
	}
	if o.ComplexityScore <= 0 {
		t.Errorf("ComplexityScore = %d, want > 0", o.ComplexityScore)
	}
	if !isSizeBucket(o.PredictedSize) {
		t.Errorf("PredictedSize=%q — must use the small|medium|large bucket vocabulary", o.PredictedSize)
	}
	if o.CostUSD <= 0 {
		t.Errorf("CostUSD = %f, want > 0 — the captured record reports %f", o.CostUSD, rec.Tokens.EstimatedCostUSD)
	}
	if o.InputTokens <= 0 {
		t.Errorf("InputTokens = %d, want > 0 — the captured record reports %d", o.InputTokens, rec.Tokens.TotalInput)
	}
	if o.OutputTokens <= 0 {
		t.Errorf("OutputTokens = %d, want > 0 — the captured record reports %d", o.OutputTokens, rec.Tokens.TotalOutput)
	}
	if o.DurationMs <= 0 {
		t.Errorf("DurationMs = %d, want > 0", o.DurationMs)
	}
	if o.Repo == "" || o.IssueNumber == 0 {
		t.Errorf("Repo/IssueNumber unattributed: repo=%q issue=%d", o.Repo, o.IssueNumber)
	}
	if o.CompletedAt.IsZero() {
		t.Error("CompletedAt is the zero time")
	}

	// Attribution follows the PREDICTION's stage. The captured record's
	// implementation stage is the one the run must be booked against.
	want := orchestrator.OutcomeModelBand(stageModel(rec, string(orchestrator.OutcomeModelStage)))
	if o.ActualModel != want {
		t.Errorf("ActualModel = %q, want %q (the band the captured record's %s stage served)",
			o.ActualModel, want, orchestrator.OutcomeModelStage)
	}
}

// The captured record's OWN degenerate fields must map to EMPTY, never to a
// plausible-looking default. This is the fixture as captured — size null,
// complexity_score 0 — i.e. exactly what the pre-fix handler wrote.
func TestLearningOutcomeFor_UnknownSizeAndScoreStayEmpty(t *testing.T) {
	rec := loadCapturedRunRecord(t, "run-record.json")
	if rec.Size != nil || rec.Routing.ComplexityScore != 0 {
		t.Fatalf("precondition: captured record should carry size=null / complexity_score=0, got size=%v score=%d",
			rec.Size, rec.Routing.ComplexityScore)
	}

	o, decision := learningOutcomeFor(rec, issueClassification{}, orchestrator.SizeResolution{}, nil, "acme/widget", time.Now())
	if decision != outcomeRecord {
		t.Fatalf("decision = %s, want %s", decision, outcomeRecord)
	}
	if o.PredictedSize != "" {
		t.Errorf("PredictedSize = %q, want \"\" — SizeBucketForScore(0)==\"small\" is why every pre-#304 record is indistinguishable from a genuinely small issue", o.PredictedSize)
	}
	if o.ActualSize != "" {
		t.Errorf("ActualSize = %q, want \"\" — the record carries no size:* label", o.ActualSize)
	}
	if o.PredictedModel != "" {
		t.Errorf("PredictedModel = %q, want \"\" — no issue context, so there is no router prediction to record", o.PredictedModel)
	}
	// ...but the ACTUAL model is knowable from the record and must be recorded.
	if o.ActualModel == "" {
		t.Error("ActualModel is empty — the served model is on the record regardless of whether an issue context exists")
	}
}

// CROSS-WRITER SIZE PARITY, actually driving both writers' resolution.
//
// The orchestrator-side test cannot do this: internal/ipc imports orchestrator,
// so the assertion has to sit on this side of the edge. Round 3's guard test
// was named "…MatchesTheIPCPath" and never invoked this writer at all, which is
// exactly how the two writers kept two presence rules — the scheduler keyed on
// the board Size field, this writer on the size:* label — under a file whose
// header says "the two writers must agree on WHAT each field means".
//
// Both writers now call ONE function with the RAW inputs, so presence follows
// the router's own order (board field → size:* label → absent) on both. The
// remaining asymmetry is an input this path never receives, not a second rule:
// issue-{N}.json carries `labels` and `routing`, never the board Size field, so
// the board term is always "" here. That is asserted below so it cannot become
// a silent second definition.
func TestLearningOutcomeFor_SizePresenceMatchesTheSchedulerWriter(t *testing.T) {
	rec := loadCapturedRunRecord(t, "run-record.json")

	cases := []struct {
		name   string
		labels []string
		score  int
		want   string
	}{
		{"size:* label is a size input on this writer too", []string{"type:bug", "size:M"}, 5, "medium"},
		{"lowercase label", []string{"size:xl"}, 8, "large"},
		{"no size input", []string{"type:bug"}, 3, ""},
		{"unrecognized label", []string{"size:HUGE"}, 5, ""},
		{"unscored", []string{"size:M"}, 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cls := issueClassification{Labels: tc.labels, ComplexityScore: tc.score}
			o, decision := learningOutcomeFor(rec, cls, sizeResFor(cls), nil, "acme/widget", time.Now())
			if decision != outcomeRecord {
				t.Fatalf("decision = %s, want %s", decision, outcomeRecord)
			}
			if o.PredictedSize != tc.want {
				t.Errorf("PredictedSize = %q, want %q", o.PredictedSize, tc.want)
			}
			// The scheduler writer, given the SAME raw inputs, must land on the
			// same value — one rule, expressed once.
			if peer := orchestrator.OutcomePredictedSize(orchestrator.ResolveRunSize("", tc.labels, "", ""), tc.score); peer != o.PredictedSize {
				t.Errorf("this writer recorded %q where the shared resolver yields %q — the argument diverged again",
					o.PredictedSize, peer)
			}
		})
	}

	// The board field is genuinely unavailable on this path; if that ever
	// changes, this assertion fails and the doc claim gets updated with it.
	if rec.Size != nil && *rec.Size != "" {
		t.Errorf("captured run record carries a size %q — the wire contract now supplies a board term this writer ignores", *rec.Size)
	}
}

// The size prediction is recorded only when the router had a size to predict
// from, and the actual half is never re-derived from that same input.
//
// The absence rule keys on the INPUT, not on a score sentinel: complexity scores
// are clamped to [1,8] and default to the M base score (3) for a sizeless
// issue, so a `score <= 0` guard is dead code and ~95% of real runs record a
// fabricated "small" through it.
func TestOutcomePredictedSize_AbsenceComesFromMissingInputs(t *testing.T) {
	if got := orchestrator.OutcomePredictedSize(orchestrator.ResolveRunSize("", nil, "", ""), 3); got != "" {
		t.Errorf("no size input with the DEFAULT score 3 = %q, want \"\" — that score's size term is the router's default, not a prediction; a guard on score<=0 never fires because nothing writes 0", got)
	}
	if got := orchestrator.OutcomePredictedSize(orchestrator.ResolveRunSize("M", nil, "", ""), 0); got != "" {
		t.Errorf("unscored run = %q, want \"\"", got)
	}
	if got := orchestrator.OutcomePredictedSize(orchestrator.ResolveRunSize("HUGE", nil, "", ""), 5); got != "" {
		t.Errorf("unrecognized board size = %q, want \"\"", got)
	}
	if got := orchestrator.OutcomePredictedSize(orchestrator.ResolveRunSize("", []string{"type:bug", "size:HUGE"}, "", ""), 5); got != "" {
		t.Errorf("unrecognized size:* label = %q, want \"\"", got)
	}
	for label, want := range map[string]string{"XS": "small", "M": "medium", "XL": "large"} {
		score := map[string]int{"XS": 1, "M": 5, "XL": 8}[label]
		// Board field and size:* label are two spellings of ONE input, resolved
		// in the router's own order — so both writers agree on presence.
		if got := orchestrator.OutcomePredictedSize(orchestrator.ResolveRunSize(label, nil, "", ""), score); got != want {
			t.Errorf("board size %q = %q, want %q", label, got, want)
		}
		if got := orchestrator.OutcomePredictedSize(orchestrator.ResolveRunSize("", []string{"size:" + label}, "", ""), score); got != want {
			t.Errorf("size:%s label = %q, want %q", label, got, want)
		}
	}
	// Board field wins over a disagreeing label, exactly as routing.resolveSize
	// does — otherwise the corpus's presence rule and the router's scoring
	// would key on different terms.
	if got := orchestrator.OutcomeSizeInput("XL", []string{"size:XS"}); got != "XL" {
		t.Errorf("OutcomeSizeInput(board XL, label XS) = %q, want XL — board field first", got)
	}
	if got := orchestrator.OutcomeSizeInput("", []string{"Size:L"}); got != "l" {
		t.Errorf("OutcomeSizeInput(no board, label Size:L) = %q, want a case-insensitive match", got)
	}
}

// OutcomeModelBand speaks the corpus's ONE model vocabulary — registry bands —
// and nothing else: a registry-known reference collapses to its band (so
// predicted "sonnet" and actual "claude-sonnet-5" are comparable), and anything
// with no band records "" so every consumer excludes the pair.
//
// The unregistered case reverses a pre-#340 rule that passed the id through
// VERBATIM to "keep the attribution". The pair is compared for EQUALITY against
// a band, so a verbatim id can only ever be a MISS — a measurement of nothing,
// booked against the router. Attribution of what actually ran is kept where it
// belongs: the run record's per-stage model_selection.
func TestOutcomeModelBand_SpeaksBandsOrNothing(t *testing.T) {
	if got := orchestrator.OutcomeModelBand("claude-sonnet-5"); got != "sonnet" {
		t.Errorf("OutcomeModelBand(%q) = %q, want %q — a concrete id must normalize onto its band", "claude-sonnet-5", got, "sonnet")
	}
	if got := orchestrator.OutcomeModelBand("sonnet"); got != "sonnet" {
		t.Errorf("OutcomeModelBand(%q) = %q, want %q — the router's alias is already a band", "sonnet", got, "sonnet")
	}
	const local = "my-local-llm-7b"
	if got := orchestrator.OutcomeModelBand(local); got != "" {
		t.Errorf("OutcomeModelBand(%q) = %q, want \"\" — an id with no registry band is not expressible in this pair's vocabulary, and recording it verbatim books a guaranteed routing MISS", local, got)
	}
	if got := orchestrator.OutcomeModelBand(""); got != "" {
		t.Errorf("OutcomeModelBand(\"\") = %q, want \"\"", got)
	}
}

// The extension writer must book a HIT for a run whose non-Claude adapter
// served exactly the band the router predicted, and a MISS only for a real
// divergence. The record carries the adapter's CONCRETE id (the extension
// reports what it launched, and the scheduler re-records the stage on it), so
// this is the boundary where the many-to-one adapter mapping is inverted.
func TestServedDevModel_AdapterTranslationIsNotADivergence(t *testing.T) {
	rec := loadCapturedRunRecord(t, "run-record.json")
	rec.Stages = map[string]state.V2StageDetail{
		string(orchestrator.OutcomeModelStage): {
			ModelSelection: &state.V2ModelSelect{Model: "gpt-5.6-sol", Source: "go-scheduler"},
		},
	}

	// codex: resolveCodexPipelineModel("opus") launches gpt-5.6-sol, which the
	// registry lists as [opus, fable]. Collapsing to the strongest band books a
	// MISS on every codex run the router got right.
	if got := servedDevModel(rec, nil, "opus"); got != "opus" {
		t.Errorf("servedDevModel(gpt-5.6-sol, predicted opus) = %q, want opus — the adapter launched the model the opus band maps to", got)
	}
	// The same id under a fable prediction is a fable serve: one model, two
	// bands, and the request says which one was asked for.
	if got := servedDevModel(rec, nil, "fable"); got != "fable" {
		t.Errorf("servedDevModel(gpt-5.6-sol, predicted fable) = %q, want fable", got)
	}
	// A genuine divergence still books a MISS: gpt-5.6-terra serves sonnet only.
	rec.Stages[string(orchestrator.OutcomeModelStage)].ModelSelection.Model = "gpt-5.6-terra"
	if got := servedDevModel(rec, nil, "opus"); got != "sonnet" {
		t.Errorf("servedDevModel(gpt-5.6-terra, predicted opus) = %q, want sonnet — the run really did serve a weaker band", got)
	}
	// A model with no registry band records nothing rather than guaranteeing a
	// miss: gemini's configured default has no band mapping at all.
	rec.Stages[string(orchestrator.OutcomeModelStage)].ModelSelection.Model = "gemini-2.0-flash"
	if got := servedDevModel(rec, nil, "opus"); got != "" {
		t.Errorf("servedDevModel(gemini-2.0-flash, predicted opus) = %q, want \"\" — an unbanded id is excluded, not scored", got)
	}
}

// The captured FAILED extension-path record must map to a failure outcome that
// names its dying stage, derived from the record alone (no live runtime).
func TestLearningOutcomeFor_FromCapturedFailedRunRecord(t *testing.T) {
	rec := loadCapturedRunRecord(t, "run-record-failed.json")

	o, decision := learningOutcomeFor(rec, issueClassification{}, orchestrator.SizeResolution{}, nil, "acme/widget", time.Now())
	if decision != outcomeRecord {
		t.Fatalf("decision = %s, want %s", decision, outcomeRecord)
	}
	if o.Success {
		t.Errorf("Success = true, but the captured record's outcome is %q", rec.Outcome)
	}
	if o.FailedStage == "" {
		t.Error("FailedStage is empty — a failure outcome with no stage cannot feed stage-reliability analysis")
	}
	if detail, ok := rec.Stages[o.FailedStage]; !ok || detail.Status != "failed" {
		t.Errorf("FailedStage = %q, which is not a failed stage in the captured record", o.FailedStage)
	}
	if o.CostUSD <= 0 {
		t.Errorf("CostUSD = %f, want > 0 — a failed run still spent money", o.CostUSD)
	}
	if o.ActualModel == "" {
		t.Error("ActualModel is empty — the captured record's stages carry served models")
	}
}

// The three decision states must be three distinct values with three distinct
// names. A bool here would make "we chose not to record a deferral" and "we
// chose not to record environmental noise" indistinguishable in logs and in
// every future caller.
func TestOutcomeDecision_ThreeDistinctStates(t *testing.T) {
	seen := map[string]outcomeDecision{}
	for _, d := range []outcomeDecision{outcomeRecord, outcomeSkipDeferred, outcomeSkipNetworkUnavailable, outcomeSkipEnvironmentHalt, outcomeSkipGatePluginMissing, outcomeSkipProviderBilling, outcomeSkipAwaitingApproval, outcomeSkipNoOp} {
		name := d.String()
		if name == "" || name == "unset" {
			t.Errorf("decision %d has no distinct name (%q)", int(d), name)
		}
		if prev, dup := seen[name]; dup {
			t.Errorf("decisions %d and %d share the name %q", int(prev), int(d), name)
		}
		seen[name] = d
	}
	if outcomeUnset == outcomeRecord {
		t.Error("the zero value must not mean \"record it\" — a forgotten assignment would silently write")
	}
}

// The mapper's skip verdicts must be readable off a captured record with its
// classification fields flipped, proving the skips key on the record's own
// outcome_type / terminal_failure_kind rather than re-deriving the
// classification (#305 owns the deferral rule; this follows it).
func TestLearningOutcomeFor_SkipVerdictsFromRecordFields(t *testing.T) {
	base := loadCapturedRunRecord(t, "run-record-failed.json")

	deferred := base
	deferred.Outcome = "cancelled"
	deferred.TerminalFailureKind = ""
	deferred.OutcomeType = orchestrator.OutcomeTypeDeferred
	if _, d := learningOutcomeFor(deferred, issueClassification{}, orchestrator.SizeResolution{}, nil, "acme/widget", time.Now()); d != outcomeSkipDeferred {
		t.Errorf("deferred record: decision = %s, want %s", d, outcomeSkipDeferred)
	}

	netdown := base
	netdown.TerminalFailureKind = orchestrator.TerminalKindNetworkUnavailable
	if _, d := learningOutcomeFor(netdown, issueClassification{}, orchestrator.SizeResolution{}, nil, "acme/widget", time.Now()); d != outcomeSkipNetworkUnavailable {
		t.Errorf("network-unavailable record: decision = %s, want %s", d, outcomeSkipNetworkUnavailable)
	}

	envhalt := base
	envhalt.TerminalFailureKind = orchestrator.TerminalKindEnvironmentHalt
	if _, d := learningOutcomeFor(envhalt, issueClassification{}, orchestrator.SizeResolution{}, nil, "acme/widget", time.Now()); d != outcomeSkipEnvironmentHalt {
		t.Errorf("environment-halt record: decision = %s, want %s", d, outcomeSkipEnvironmentHalt)
	}

	gateStop := base
	gateStop.TerminalFailureKind = orchestrator.TerminalKindGatePluginMissing
	if _, d := learningOutcomeFor(gateStop, issueClassification{}, orchestrator.SizeResolution{}, nil, "acme/widget", time.Now()); d != outcomeSkipGatePluginMissing {
		t.Errorf("gate-plugin-missing record: decision = %s, want %s", d, outcomeSkipGatePluginMissing)
	}

	billing := base
	billing.TerminalFailureKind = orchestrator.TerminalKindProviderBilling
	if _, d := learningOutcomeFor(billing, issueClassification{}, orchestrator.SizeResolution{}, nil, "acme/widget", time.Now()); d != outcomeSkipProviderBilling {
		t.Errorf("provider-billing record: decision = %s, want %s", d, outcomeSkipProviderBilling)
	}
}

// captureLog redirects the standard logger for the duration of fn.
func captureLog(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
	fn()
	return buf.String()
}

// The extension writer's diagnostics have the SAME three causes as the
// scheduler's, and must name the same one (#340). This is the surface an
// operator debugging an empty ModelAccuracy actually reads: on a gemini,
// lm-studio or ollama workspace the implementation stage DOES report a served
// model — it just has no registry band — and "the feature-dev stage reported no
// served model" tells them the stage never ran.
func TestNotifyComplete_DiagnosesAnUnregisteredServedModel(t *testing.T) {
	dir := layouttest.Repo(t)
	writeCapturedIssueContext(t, dir, 3401)
	s := NewServer(nil, WithWorkspaceRoot(dir))

	transition := s.methods["pipeline.notifyStageTransition"]
	complete := s.methods["pipeline.notifyComplete"]

	out := captureLog(t, func() {
		for _, msg := range []string{
			`{"repo":"nightgauge/acmeapp","issueNumber":3401,"stage":"feature-dev","status":"running","model":"gemini-2.0-flash","adapter":"gemini","runId":"01900d49-0000-7000-8000-000000003401"}`,
			`{"repo":"nightgauge/acmeapp","issueNumber":3401,"stage":"feature-dev","status":"complete","model":"gemini-2.0-flash","adapter":"gemini","inputTokens":10,"outputTokens":10,"costUsd":0.001,"runId":"01900d49-0000-7000-8000-000000003401"}`,
		} {
			if _, err := transition(t.Context(), []byte(msg)); err != nil {
				t.Fatalf("notifyStageTransition: %v\nmsg=%s", err, msg)
			}
		}
		if _, err := complete(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":3401,"success":true,"totalDurationMs":1000,"runId":"01900d49-0000-7000-8000-000000003401"}`)); err != nil {
			t.Fatalf("notifyComplete: %v", err)
		}
	})

	outcomes, exists := readOutcomes(t, dir)
	if !exists || len(outcomes) != 1 {
		t.Fatalf("expected exactly one learning outcome (exists=%v, n=%d)", exists, len(outcomes))
	}
	if outcomes[0].ActualModel != "" {
		t.Fatalf("ActualModel = %q, want \"\" — gemini-2.0-flash has no registry band, so this test is not exercising the empty-band diagnostic", outcomes[0].ActualModel)
	}

	if strings.Contains(out, "reported no served model") {
		t.Errorf("log says the stage reported no served model, but it reported gemini-2.0-flash:\n%s", out)
	}
	if !strings.Contains(out, "gemini-2.0-flash") {
		t.Errorf("log does not name the served id, so the operator cannot tell which of the three causes fired:\n%s", out)
	}
}

// Both writers emit the SAME sentence for the same cause. The corpus has two
// writers and one reader; a diagnostic that differs between them is a second,
// quieter drift of exactly the kind #340 removed.
func TestOutcomeDiagnosticsAreSharedWithTheSchedulerWriter(t *testing.T) {
	dir := layouttest.Repo(t)
	writeCapturedIssueContext(t, dir, 3402)
	s := NewServer(nil, WithWorkspaceRoot(dir))
	transition := s.methods["pipeline.notifyStageTransition"]
	complete := s.methods["pipeline.notifyComplete"]

	out := captureLog(t, func() {
		for _, msg := range []string{
			`{"repo":"nightgauge/acmeapp","issueNumber":3402,"stage":"feature-dev","status":"running","model":"gemini-2.0-flash","adapter":"gemini","runId":"01900d4a-0000-7000-8000-000000003402"}`,
			`{"repo":"nightgauge/acmeapp","issueNumber":3402,"stage":"feature-dev","status":"complete","model":"gemini-2.0-flash","adapter":"gemini","inputTokens":10,"outputTokens":10,"costUsd":0.001,"runId":"01900d4a-0000-7000-8000-000000003402"}`,
		} {
			if _, err := transition(t.Context(), []byte(msg)); err != nil {
				t.Fatalf("notifyStageTransition: %v", err)
			}
		}
		if _, err := complete(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":3402,"success":true,"totalDurationMs":1000,"runId":"01900d4a-0000-7000-8000-000000003402"}`)); err != nil {
			t.Fatalf("notifyComplete: %v", err)
		}
	})

	want := orchestrator.OutcomeActualModelDiagnostic("gemini-2.0-flash")
	if !strings.Contains(out, want) {
		t.Errorf("extension writer did not emit the shared diagnostic.\nwant substring: %s\ngot:\n%s", want, out)
	}
}

// sizeResFor is the LABEL-ONLY size resolution — what every caller in this file
// used to get implicitly, before #1515 gave the resolution three sources and
// made it an argument. Kept as a helper so these tests keep asserting the
// label path exactly; the planner and estimator sources have their own tests in
// server_size_precedence_test.go.
func sizeResFor(cls issueClassification) orchestrator.SizeResolution {
	return orchestrator.ResolveRunSize("", cls.Labels, "", "")
}

// The extension writer attributes a label-forced run like the scheduler (#8).
func TestLearningOutcomeFor_RecordsModelLabelOverride(t *testing.T) {
	base := loadCapturedRunRecord(t, "run-record.json")
	cls := capturedClassification(t, base.IssueNumber)
	plain, _ := learningOutcomeFor(base, cls, sizeResFor(cls), nil, "acme/widget", time.Now())
	if plain.ModelOverrideSource != "" || plain.ModelOverrideLabel != "" {
		t.Errorf("unlabelled run recorded override %q/%q", plain.ModelOverrideSource, plain.ModelOverrideLabel)
	}
	cls.Labels = append(append([]string{}, cls.Labels...), "model:pin-sonnet")
	forced, _ := learningOutcomeFor(base, cls, sizeResFor(cls), nil, "acme/widget", time.Now())
	if forced.ModelOverrideSource != "label" || forced.ModelOverrideLabel != "model:pin-sonnet" {
		t.Errorf("override = %q/%q, want label/model:pin-sonnet", forced.ModelOverrideSource, forced.ModelOverrideLabel)
	}
	if p := outcomePredictionFrom(forced); p.ModelOverrideSource != "label" || p.ModelOverrideLabel != "model:pin-sonnet" {
		t.Errorf("run-record projection dropped the override: %+v", p)
	}
}

// #2756: the record an architecture-approval hold sends to telemetry is
// "cancelled" with outcome_type "awaiting_approval", it is kept out of the
// learning corpus, and a real failure is still a recorded "failed".
func TestArchitectureApprovalHold_NonFailureRecord(t *testing.T) {
	base := loadCapturedRunRecord(t, "run-record-failed.json")

	held := base
	held.Outcome = "failed"
	held.OutcomeType = ""
	held.TerminalFailureKind = orchestrator.TerminalKindArchitectureApprovalRequired
	orchestrator.ApplyNonFailureOutcome(&held)

	wire, err := platform.V2RunRecordToExecutionHistoryRunRecord(held, platform.ExecutionHistoryMapperInput{Repo: "acme/widget"})
	if err != nil {
		t.Fatalf("map held record: %v", err)
	}
	if wire.Outcome != "cancelled" {
		t.Errorf("telemetry outcome = %q, want cancelled", wire.Outcome)
	}
	if wire.OutcomeType == nil || *wire.OutcomeType != orchestrator.OutcomeTypeAwaitingApproval {
		t.Errorf("telemetry outcomeType = %v, want %q", wire.OutcomeType, orchestrator.OutcomeTypeAwaitingApproval)
	}
	if held.TerminalFailureKind != orchestrator.TerminalKindArchitectureApprovalRequired {
		t.Errorf("terminal kind dropped: %q", held.TerminalFailureKind)
	}
	if _, d := learningOutcomeFor(held, issueClassification{}, orchestrator.SizeResolution{}, nil, "acme/widget", time.Now()); d != outcomeSkipAwaitingApproval {
		t.Errorf("held record: decision = %s, want %s", d, outcomeSkipAwaitingApproval)
	}

	failed := base
	failed.Outcome = "failed"
	failed.OutcomeType = ""
	failed.TerminalFailureKind = orchestrator.TerminalKindSubagentCrash
	orchestrator.ApplyNonFailureOutcome(&failed)
	if failed.Outcome != "failed" || failed.OutcomeType != "" {
		t.Errorf("real failure rewritten: outcome=%q type=%q", failed.Outcome, failed.OutcomeType)
	}
	if _, d := learningOutcomeFor(failed, issueClassification{}, orchestrator.SizeResolution{}, nil, "acme/widget", time.Now()); d != outcomeRecord {
		t.Errorf("real failure: decision = %s, want %s", d, outcomeRecord)
	}
}

// #3487: the extension funnel books a partial-delivery no-op on its structured
// flag, over the feature-dev gate's empty-diff kind and over text. Without the
// flag the same runs stay failed and counted.
func TestNotifyComplete_NoOpIsNotAFailure(t *testing.T) {
	const booked = "[not-pipeline-actionable] feature-dev: re-run wrote no changes; unmet: handles merge_conflict"
	for i, tc := range []struct {
		name, errText, detail, gateKind string
		flag                            bool
	}{
		{"no-op", booked, "", "", true},
		{"no-op over an empty-diff gate", booked, "", orchestrator.TerminalKindDevProducedNoChanges, true},
		{"no-op quoting another kind", "unmet: prints [merge-conflict], backs off when overloaded", "", "", true},
		{"no-diff stop with no stage error", "", booked, "", true},
		{"booking text without the flag", booked, "", "", false},
		{"publication verdict", "publication boundary", "", orchestrator.TerminalKindNotPipelineActionable, false},
		{"first-run gate no-op", "premature turn end: stage exited 0 with no state change", "", "", false},
		{"empty diff on a first run", "stage gate failed: no changes", "", orchestrator.TerminalKindDevProducedNoChanges, false},
		{"crash", "stage exited 1", "", "", false},
		{"crash quoting the marker", "exit 1: agent said " + booked, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, fake, dir := phaseTelemetryServer(t)
			runID := fmt.Sprintf("01900be4-0000-7000-8000-%012d", 3487+i)
			call := func(method string, params map[string]any) {
				t.Helper()
				params["repo"], params["issueNumber"], params["runId"] = "nightgauge/acmeapp", 3487, runID
				raw, err := json.Marshal(params)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := s.methods[method](t.Context(), raw); err != nil {
					t.Fatalf("%s: %v", method, err)
				}
			}
			call("pipeline.notifyStageTransition", map[string]any{"stage": "feature-dev", "status": "running"})
			if tc.gateKind != "" {
				call("pipeline.recordStageGateResult", map[string]any{"stage": "feature-dev",
					"result": state.StageGateResult{TerminalKind: tc.gateKind}})
			}
			if tc.errText != "" {
				call("pipeline.notifyStageTransition", map[string]any{"stage": "feature-dev", "status": "failed", "error": tc.errText})
			}

			complete := map[string]any{"success": false, "totalDurationMs": 1000}
			if tc.flag {
				complete["partialNoOp"] = true
			}
			if tc.detail != "" {
				complete["failureDetail"] = tc.detail
			}
			call("pipeline.notifyComplete", complete)

			done := eventsOfType(fake.snapshot(), "pipeline_done")
			if len(done) != 1 || done[0].Success == nil || *done[0].Success != tc.flag {
				t.Errorf("the handler's pipeline_done = %+v, want one with success %v", done, tc.flag)
			}
			records := readHistoryRecords(t, dir)
			if len(records) != 1 {
				t.Fatalf("records = %d, want 1", len(records))
			}
			rec := records[0]
			_, recorded := readOutcomes(t, dir)
			if !tc.flag {
				if rec.Outcome != "failed" || rec.OutcomeType == orchestrator.OutcomeTypeNoOp || !recorded {
					t.Errorf("a failure: record = %s/%s recorded=%v", rec.Outcome, rec.OutcomeType, recorded)
				}
				return
			}
			if rec.Outcome != "cancelled" || rec.OutcomeType != orchestrator.OutcomeTypeNoOp || recorded ||
				rec.TerminalFailureKind != orchestrator.TerminalKindNotPipelineActionable {
				t.Errorf("record = %s/%s/%s recorded=%v", rec.Outcome, rec.OutcomeType, rec.TerminalFailureKind, recorded)
			}
			exits, err := os.ReadFile(diagnostics.DailyFilePath(dir, time.Now().UTC()))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if strings.Contains(string(exits), diagnostics.StagePreDispatch) {
				t.Errorf("a no-op wrote a pre-dispatch failure: %s", exits)
			}
			wire, err := platform.V2RunRecordToExecutionHistoryRunRecord(rec, platform.ExecutionHistoryMapperInput{Repo: rec.Repo})
			if err != nil || wire.Outcome != "cancelled" || wire.OutcomeType == nil || *wire.OutcomeType != orchestrator.OutcomeTypeNoOp {
				t.Errorf("platform record = %+v (%v)", wire, err)
			}
		})
	}
}

// #3487: a merge that flips the run to success outranks the no-op flag.
func TestNotifyComplete_MergeOutranksPartialNoOp(t *testing.T) {
	dir := layouttest.Repo(t)
	s := NewServer(nil, WithWorkspaceRoot(dir))
	for _, step := range []struct {
		method string
		params map[string]any
	}{
		{"pipeline.notifyStageTransition", map[string]any{"stage": "pr-merge", "status": "running"}},
		{"pipeline.notifyComplete", map[string]any{"success": false, "prMerged": true, "partialNoOp": true}},
	} {
		step.params["repo"], step.params["issueNumber"] = "nightgauge/acmeapp", 3487
		step.params["runId"] = "01900be4-0000-7000-8000-000000003599"
		raw, err := json.Marshal(step.params)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.methods[step.method](t.Context(), raw); err != nil {
			t.Fatalf("%s: %v", step.method, err)
		}
	}
	records := readHistoryRecords(t, dir)
	if len(records) != 1 || records[0].Outcome != "complete" || records[0].OutcomeType == orchestrator.OutcomeTypeNoOp {
		t.Fatalf("records = %+v, want one complete run", records)
	}
}

// #3487: a deferral outranks the no-op flag.
func TestNotifyComplete_DeferralOutranksPartialNoOp(t *testing.T) {
	dir := layouttest.Repo(t)
	s := NewServer(nil, WithWorkspaceRoot(dir))
	for _, step := range []struct {
		method string
		params map[string]any
	}{
		{"pipeline.notifyStageTransition", map[string]any{"stage": "issue-pickup", "status": "running"}},
		{"pipeline.notifyComplete", map[string]any{"success": false, "deferred": true, "partialNoOp": true}},
	} {
		step.params["repo"], step.params["issueNumber"] = "nightgauge/acmeapp", 3487
		step.params["runId"] = "01900be4-0000-7000-8000-000000003600"
		raw, err := json.Marshal(step.params)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.methods[step.method](t.Context(), raw); err != nil {
			t.Fatalf("%s: %v", step.method, err)
		}
	}
	records := readHistoryRecords(t, dir)
	if len(records) != 1 || records[0].OutcomeType == orchestrator.OutcomeTypeNoOp || records[0].TerminalFailureKind != "" {
		t.Fatalf("records = %+v, want one deferral", records)
	}
}

// #3487: a no-op keeps the issues it blocks queued. Driven through the real
// dequeue rule, after the extension has completed the no-op's own queue item.
func TestNotifyComplete_NoOpHoldsItsQueuedSuccessors(t *testing.T) {
	const repo = "nightgauge/acmeapp"
	for i, flag := range []bool{true, false} {
		t.Run(fmt.Sprintf("flag=%v", flag), func(t *testing.T) {
			dir := layouttest.Repo(t)
			// The blocker refresh reads nothing here, so each item keeps its state.
			offline := gh.NewClientWithHTTPClient(&http.Client{Transport: roundTripFunc3487(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"errors":[{"message":"offline"}]}`)), Request: r}, nil
			})})
			sched := orchestrator.NewScheduler(offline, orchestrator.SchedulerConfig{})
			sched.SetTrustGate(permissiveGate())
			s := NewServer(nil, WithWorkspaceRoot(dir), WithScheduler(sched))
			s.writer = &bytes.Buffer{}
			runID := fmt.Sprintf("01900be4-0000-7000-8000-%012d", 34870+i)
			for _, step := range []struct {
				method string
				params map[string]any
			}{
				{"pipeline.notifyStageTransition", map[string]any{"stage": "feature-dev", "status": "running"}},
				{"pipeline.notifyComplete", map[string]any{"success": false, "partialNoOp": flag}},
			} {
				step.params["repo"], step.params["issueNumber"], step.params["runId"] = repo, 3487, runID
				raw, err := json.Marshal(step.params)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := s.methods[step.method](t.Context(), raw); err != nil {
					t.Fatalf("%s: %v", step.method, err)
				}
			}

			blockedBy := func(state string) []orchestrator.QueueBlockingRef {
				return []orchestrator.QueueBlockingRef{{Number: 3487, State: state}}
			}
			sched.QueueAddItem(
				orchestrator.QueueItem{Repo: repo, IssueNumber: 3488, BlockedBy: blockedBy("OPEN")},
				orchestrator.QueueItem{Repo: repo, IssueNumber: 3489},
			)
			want := 3488
			if flag {
				want = 3489 // the unrelated item fills the freed slot
			}
			if got := sched.DequeueIndependent(t.Context(), 1, nil); len(got) != 1 || got[0].IssueNumber != want {
				t.Fatalf("dequeued %+v, want #%d", got, want)
			}
			if !flag {
				return
			}
			// Closing the no-op's issue, which is what the card does, releases it.
			sched.CompleteQueueItem(repo, 3489)
			sched.QueueRemove(repo, 3488)
			sched.QueueAddItem(orchestrator.QueueItem{Repo: repo, IssueNumber: 3488, BlockedBy: blockedBy("CLOSED")})
			if got := sched.DequeueIndependent(t.Context(), 1, nil); len(got) != 1 || got[0].IssueNumber != 3488 {
				t.Fatalf("dequeued %+v after the close, want #3488", got)
			}
		})
	}
}
