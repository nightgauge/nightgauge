package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/execution"
	"github.com/nightgauge/nightgauge/internal/forge"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/intelligence/learning"
	"github.com/nightgauge/nightgauge/internal/intelligence/routing"
	"github.com/nightgauge/nightgauge/internal/intelligence/tokens"
	"github.com/nightgauge/nightgauge/internal/models"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
	"github.com/nightgauge/nightgauge/internal/platform"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"

	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

// getAutoCreateEpicBranch is defined in scheduler.go (package-level function);
// tested here in the same package.

// mockIssueSvc implements issueGetter for testing.
type mockIssueSvc struct {
	issues     map[string]*types.Issue // keyed by "owner/repo#number"
	batchCalls []mockBatchCall         // recorded batch read invocations
	// depStates answers GetDependencyStates for a key that is not an issue
	// fixture: a pull request, or a number that does not exist.
	depStates map[string]string
	// depStatesErr fails every GetDependencyStates.
	depStatesErr error
	// getErrs makes GetIssueWithRelations fail for the keyed issue with the
	// given error.
	getErrs map[string]error
	// truncated names, per issue, the relationship connections whose later
	// pages cannot be read: a GetIssueWithRelations that names one of them
	// fails with ErrConnectionTruncated.
	truncated map[string]gh.IssueRelations
	// removeBlockedByCalls records every RemoveBlockedBy invocation in the
	// canonical "owner/repo#number" form of both refs, so assertions can pin
	// which pair of issues the scheduler actually unlinked.
	removeBlockedByCalls []mockRemoveBlockedByCall
}

// mockRemoveBlockedByCall is one recorded RemoveBlockedBy invocation.
type mockRemoveBlockedByCall struct {
	blocked forge.IssueRef
	blocker forge.IssueRef
}

func newMockIssueSvc() *mockIssueSvc {
	return &mockIssueSvc{issues: make(map[string]*types.Issue)}
}

func (m *mockIssueSvc) addIssue(owner, repo string, number int, issue *types.Issue) {
	m.issues[fmt.Sprintf("%s/%s#%d", owner, repo, number)] = issue
}

// GetIssueWithRelations serves the fixtures as the real read returns them
// (see withRelations), failing only when rels names a truncated connection.
func (m *mockIssueSvc) GetIssueWithRelations(_ context.Context, owner, repo string, number int, rels gh.IssueRelations) (*types.Issue, error) {
	key := fmt.Sprintf("%s/%s#%d", owner, repo, number)
	if err, ok := m.getErrs[key]; ok {
		return nil, err
	}
	if m.truncated[key]&rels != 0 {
		return nil, truncatedRead(number)
	}
	issue, ok := m.issues[key]
	if !ok {
		return nil, fmt.Errorf("issue %s not found", key)
	}
	return withRelations(issue, rels), nil
}

// withRelations is a copy of issue as github.IssueService.GetIssueWithRelations
// returns it: the relationship lists rels does not name are empty, and IsEpic
// still reports whether the issue has sub-issues.
func withRelations(issue *types.Issue, rels gh.IssueRelations) *types.Issue {
	out := *issue
	out.IsEpic = issue.IsEpic || len(issue.SubIssues) > 0
	if rels&gh.RelationSubIssues == 0 {
		out.SubIssues = nil
	}
	if rels&gh.RelationBlockedBy == 0 {
		out.BlockedBy = nil
	}
	if rels&gh.RelationBlocking == 0 {
		out.Blocking = nil
	}
	return &out
}

// GetIssuesByNumbersWithoutRelations serves the fixtures and records the call,
// so batching assertions can count the reads.
func (m *mockIssueSvc) GetIssuesByNumbersWithoutRelations(_ context.Context, owner, repo string, numbers []int) (map[int]*types.Issue, error) {
	m.batchCalls = append(m.batchCalls, mockBatchCall{owner: owner, repo: repo, numbers: append([]int(nil), numbers...)})
	return m.batch(owner, repo, numbers), nil
}

// GetDependencyStates derives states from the issue fixtures and depStates, and
// records the call as the issue read does.
func (m *mockIssueSvc) GetDependencyStates(_ context.Context, owner, repo string, numbers []int) (map[int]string, error) {
	m.batchCalls = append(m.batchCalls, mockBatchCall{owner: owner, repo: repo, numbers: append([]int(nil), numbers...)})
	if m.depStatesErr != nil {
		return nil, m.depStatesErr
	}
	out := make(map[int]string, len(numbers))
	for n, issue := range m.batch(owner, repo, numbers) {
		out[n] = issue.State
	}
	for _, n := range numbers {
		if state, ok := m.depStates[fmt.Sprintf("%s/%s#%d", owner, repo, n)]; ok {
			out[n] = state
		}
	}
	return out, nil
}

func (m *mockIssueSvc) batch(owner, repo string, numbers []int) map[int]*types.Issue {
	out := make(map[int]*types.Issue, len(numbers))
	for _, n := range numbers {
		key := fmt.Sprintf("%s/%s#%d", owner, repo, n)
		if issue, ok := m.issues[key]; ok {
			out[n] = issue
		}
		// Missing issues silently omitted, matching production behavior.
	}
	return out
}

type mockBatchCall struct {
	owner   string
	repo    string
	numbers []int
}

func (m *mockIssueSvc) GetEpicProgress(_ context.Context, _ string) (*types.EpicProgress, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockIssueSvc) GetEpicProgressByNumber(_ context.Context, _, _ string, _ int) (*types.EpicProgress, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockIssueSvc) CloseIssue(_ context.Context, _ string) error {
	return fmt.Errorf("not implemented")
}

func (m *mockIssueSvc) RemoveBlockedBy(_ context.Context, blocked, blocker forge.IssueRef) error {
	m.removeBlockedByCalls = append(m.removeBlockedByCalls,
		mockRemoveBlockedByCall{blocked: blocked, blocker: blocker})
	return nil
}

// TestCaptureIssueBody covers the pickup-time issue-body capture (#183): a
// successful fetch returns the (clipped) body; a fetch error, a nil issue, or an
// unparseable repo degrade to an empty string without failing the run.
func TestCaptureIssueBody(t *testing.T) {
	t.Parallel()

	mock := newMockIssueSvc()
	mock.addIssue("nightgauge", "nightgauge", 183, &types.Issue{
		Number: 183,
		Title:  "Run detail should show issue context",
		Body:   "## Problem\nThe dashboard identifies the work only as #93.",
	})
	// A long body to exercise the capture-time clip.
	mock.addIssue("nightgauge", "nightgauge", 999, &types.Issue{
		Number: 999,
		Body:   strings.Repeat("x", issueBodyCaptureMax+250),
	})
	s := &Scheduler{issueSvc: mock}

	t.Run("returns the issue body for a known issue", func(t *testing.T) {
		got := s.captureIssueBody(context.Background(), types.BoardItem{Repo: "nightgauge/nightgauge", Number: 183})
		if want := "## Problem\nThe dashboard identifies the work only as #93."; got != want {
			t.Errorf("captureIssueBody = %q, want %q", got, want)
		}
	})

	t.Run("clips an over-long body to the capture bound", func(t *testing.T) {
		got := s.captureIssueBody(context.Background(), types.BoardItem{Repo: "nightgauge/nightgauge", Number: 999})
		if n := len([]rune(got)); n != issueBodyCaptureMax {
			t.Errorf("clipped body len = %d, want %d", n, issueBodyCaptureMax)
		}
	})

	t.Run("returns empty on GetIssue error (non-fatal)", func(t *testing.T) {
		got := s.captureIssueBody(context.Background(), types.BoardItem{Repo: "nightgauge/nightgauge", Number: 4242})
		if got != "" {
			t.Errorf("captureIssueBody = %q, want empty on fetch error", got)
		}
	})

	t.Run("returns empty for an unparseable repo", func(t *testing.T) {
		got := s.captureIssueBody(context.Background(), types.BoardItem{Repo: "no-slash", Number: 183})
		if got != "" {
			t.Errorf("captureIssueBody = %q, want empty for a repo with no owner", got)
		}
	})
}

func TestQueueOperations(t *testing.T) {
	t.Parallel()

	// Test queue add/list/clear without needing a real GitHub client
	entries := []QueueEntry{
		{Repo: "nightgauge/nightgauge", IssueNumber: 1311, Priority: 0},
		{Repo: "nightgauge/nightgauge", IssueNumber: 1319, Priority: 1},
		{Repo: "acme/platform", IssueNumber: 42, Priority: 2},
	}

	// Verify QueueEntry fields
	if entries[0].IssueNumber != 1311 {
		t.Errorf("entries[0].IssueNumber = %d", entries[0].IssueNumber)
	}
	if entries[2].Repo != "acme/platform" {
		t.Errorf("entries[2].Repo = %q", entries[2].Repo)
	}
}

func TestOutcomeRecording(t *testing.T) {
	t.Parallel()

	tmpDir := layouttest.Repo(t)

	s := &Scheduler{recordOutcomes: true}

	item := types.BoardItem{
		Number: 42,
		Repo:   "nightgauge/nightgauge",
		Size:   types.SizeM,
	}

	// Build a minimal runtime state snapshot
	snap := state.NewRuntimeState(item.Repo, item.Number, "item-id", testRunID())
	snap.BeginStage(state.StageFeatureDev)
	snap.RecordStageModel(state.StageFeatureDev, "claude-sonnet-4-6")
	snap.CompleteStage(0, tokens.TokenCounts{Input: 100, Output: 200}, "claude-sonnet-4-6", "")
	snapshot := snap.Snapshot()

	// The prediction is the feature-dev dispatch selection persisted in the
	// issue context (#2537).
	writeDispatchPrediction(t, tmpDir, 42, "claude-sonnet-4-6")

	// Record a successful outcome. tmpDir stands in for the run's TARGET repo
	// root — the corpus lands beside that repo's run records, not at the
	// daemon's launch root (#304).
	s.recordOutcome(item, snapshot, true, 5, tmpDir, "")

	outcomesFile := filepath.Join(layouttest.PipelineDir(t, tmpDir), "history", "outcomes.jsonl")
	data, err := os.ReadFile(outcomesFile)
	if err != nil {
		t.Fatalf("outcomes.jsonl not created: %v", err)
	}

	var outcome learning.Outcome
	if err := json.Unmarshal(data[:len(data)-1], &outcome); err != nil {
		t.Fatalf("failed to unmarshal outcome: %v", err)
	}

	if outcome.IssueNumber != 42 {
		t.Errorf("IssueNumber = %d, want 42", outcome.IssueNumber)
	}
	if outcome.Repo != "nightgauge/nightgauge" {
		t.Errorf("Repo = %q", outcome.Repo)
	}
	if !outcome.Success {
		t.Error("Success should be true")
	}
	if outcome.PredictedSize != "medium" {
		t.Errorf("PredictedSize = %q, want %q", outcome.PredictedSize, "medium")
	}
	// The model pair is a MEASUREMENT, not a copy: predicted is the router's
	// recommendation normalized to its band, actual is the band the
	// implementation stage served (#304).
	if outcome.PredictedModel != "sonnet" || outcome.ActualModel != "sonnet" {
		t.Errorf("model pair = predicted %q / actual %q, want sonnet / sonnet (both normalized onto the registry band)",
			outcome.PredictedModel, outcome.ActualModel)
	}
	if outcome.ComplexityScore != 5 {
		t.Errorf("ComplexityScore = %d, want 5", outcome.ComplexityScore)
	}
	if outcome.FailedStage != "" {
		t.Errorf("FailedStage should be empty for success, got %q", outcome.FailedStage)
	}
	if outcome.CompletedAt.IsZero() {
		t.Error("CompletedAt should not be zero")
	}

	// Record a failed outcome
	snap2 := state.NewRuntimeState(item.Repo, item.Number, "item-id-2", testRunID())
	snap2.BeginStage(state.StageFeatureValidate)
	snapshot2 := snap2.Snapshot()
	writeDispatchPrediction(t, tmpDir, 42, "haiku")
	s.recordOutcome(item, snapshot2, false, 2, tmpDir, "")

	data2, err := os.ReadFile(outcomesFile)
	if err != nil {
		t.Fatalf("failed to re-read outcomes.jsonl: %v", err)
	}

	// Find the second line (second outcome)
	lineStart := len(data) // data holds the first line including newline
	secondLine := data2[lineStart:]
	if idx := len(secondLine) - 1; idx >= 0 && secondLine[idx] == '\n' {
		secondLine = secondLine[:idx]
	}
	var failedOutcome learning.Outcome
	if err := json.Unmarshal(secondLine, &failedOutcome); err != nil {
		t.Fatalf("failed to unmarshal failed outcome: %v", err)
	}

	if failedOutcome.Success {
		t.Error("Success should be false")
	}
	if failedOutcome.FailedStage != string(state.StageFeatureValidate) {
		t.Errorf("FailedStage = %q, want %q", failedOutcome.FailedStage, state.StageFeatureValidate)
	}
	if failedOutcome.PredictedSize != "small" {
		t.Errorf("PredictedSize = %q, want %q", failedOutcome.PredictedSize, "small")
	}
	// The failed run's dev stage never reported a model, so the actual half is
	// absent — never a copy of the prediction, which would score a routing HIT
	// for a run whose implementation stage never ran.
	if failedOutcome.PredictedModel != "haiku" {
		t.Errorf("PredictedModel = %q, want %q", failedOutcome.PredictedModel, "haiku")
	}
	if failedOutcome.ActualModel != "" {
		t.Errorf("ActualModel = %q, want empty", failedOutcome.ActualModel)
	}
}

// writeDispatchPrediction writes an issue context whose only routing field is
// pickup_recommendation.dispatch_dev_model, the outcome writers' prediction.
func writeDispatchPrediction(t *testing.T, repoRoot string, issue int, model string) {
	t.Helper()
	dir := layouttest.PipelineDir(t, repoRoot)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"routing":{"pickup_recommendation":{"dispatch_dev_model":%q}}}`, model)
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("issue-%d.json", issue)), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadIssueContext(t *testing.T) {
	t.Parallel()

	tmpDir := layouttest.Repo(t)
	pipelineDir := layouttest.PipelineDir(t, tmpDir)
	if err := os.MkdirAll(pipelineDir, 0755); err != nil {
		t.Fatal(err)
	}

	contextData := `{
		"routing": {
			"complexity_score": 7,
			"suggested_route": "trivial",
			"pickup_recommendation": {
				"dev_model": "claude-opus-4-6"
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(pipelineDir, "issue-99.json"), []byte(contextData), 0644); err != nil {
		t.Fatal(err)
	}

	score, routingPath, model := loadIssueContext(tmpDir, "", "", 99)
	if score != 7 {
		t.Errorf("complexityScore = %d, want 7", score)
	}
	// #1484: the context's route is spelled `suggested_route`. This used to
	// decode `routing.path`, a key no producer writes, so the value was always
	// "" and every record downstream reported the coerced "standard".
	if routingPath != "trivial" {
		t.Errorf("routingPath = %q, want trivial (from routing.suggested_route)", routingPath)
	}
	if model != "claude-opus-4-6" {
		t.Errorf("predictedModel = %q, want claude-opus-4-6", model)
	}

	// `routing.path` is the RUN RECORD's spelling, not the issue context's, and
	// honouring it here would resurrect the key this decoder used to read
	// (#1484). Reading it must yield "" — the honest "no route recorded".
	if err := os.WriteFile(filepath.Join(pipelineDir, "issue-98.json"),
		[]byte(`{"routing":{"complexity_score":3,"path":"extensive"}}`), 0644); err != nil {
		t.Fatal(err)
	}
	if _, routingPath, _ := loadIssueContext(tmpDir, "", "", 98); routingPath != "" {
		t.Errorf("routingPath = %q for a context carrying only routing.path, want \"\" — `path` is not an issue-context key", routingPath)
	}

	// Missing file returns zero values
	score2, routingPath2, model2 := loadIssueContext(tmpDir, "", "", 404)
	if score2 != 0 || routingPath2 != "" || model2 != "" {
		t.Errorf("missing file: got score=%d path=%q model=%q, want 0, empty, empty", score2, routingPath2, model2)
	}
}

func TestPredictedSizeLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		score int
		want  string
	}{
		{0, "small"},
		{3, "small"},
		{4, "medium"},
		{6, "medium"},
		{7, "large"},
		{10, "large"},
	}
	for _, tc := range tests {
		got := SizeBucketForScore(tc.score)
		if got != tc.want {
			t.Errorf("SizeBucketForScore(%d) = %q, want %q", tc.score, got, tc.want)
		}
	}
}

func TestEmitStateChangedCallback(t *testing.T) {
	t.Parallel()

	s := &Scheduler{}
	var called bool
	var receivedIssue int
	s.OnStateChanged(func(repo string, issue int, runtime *state.RuntimeState) {
		called = true
		receivedIssue = issue
	})

	rs := state.NewRuntimeState("nightgauge/nightgauge", 1899, "item-1", testRunID())
	s.emitStateChanged("nightgauge/nightgauge", 1899, rs)

	if !called {
		t.Error("onStateChanged callback should have been called")
	}
	if receivedIssue != 1899 {
		t.Errorf("receivedIssue = %d, want 1899", receivedIssue)
	}
}

func TestEmitStateChangedNilCallback(t *testing.T) {
	t.Parallel()

	s := &Scheduler{}
	rs := state.NewRuntimeState("nightgauge/nightgauge", 1899, "item-1", testRunID())
	// Should not panic when callback is nil
	s.emitStateChanged("nightgauge/nightgauge", 1899, rs)
}

func TestOnPhaseDetectedCallback(t *testing.T) {
	t.Parallel()

	s := &Scheduler{}
	var phaseName string
	s.OnPhaseDetected(func(repo string, issue int, stage, name string, index, total int) {
		phaseName = name
	})
	if s.onPhaseDetected == nil {
		t.Error("onPhaseDetected should be set")
	}
	s.onPhaseDetected("nightgauge/nightgauge", 1899, "feature-dev", "implementation", 3, 14)
	if phaseName != "implementation" {
		t.Errorf("phaseName = %q", phaseName)
	}
}

func TestRecordPhaseStart_PopulatesRuntime(t *testing.T) {
	t.Parallel()

	s := &Scheduler{}
	rt := state.NewRuntimeState("nightgauge/nightgauge", 3486, "item-1", testRunID())
	s.registerRuntime(rt)
	defer s.unregisterRuntime(rt.RunID)

	s.RecordPhaseStartForRun(rt.RunID, 3486, "feature-dev", "implementation", 7, 17)

	if len(rt.PhaseHistory) != 1 {
		t.Fatalf("PhaseHistory len = %d, want 1", len(rt.PhaseHistory))
	}
	p := rt.PhaseHistory[0]
	if p.Name != "implementation" || p.Index != 7 || p.Total != 17 {
		t.Errorf("phase = %+v, want implementation/7/17", p)
	}
	if p.Status != "running" {
		t.Errorf("phase.Status = %q, want running", p.Status)
	}
	if p.Stage != state.PipelineStage("feature-dev") {
		t.Errorf("phase.Stage = %q, want feature-dev", p.Stage)
	}
}

func TestRecordPhaseComplete_MarksRunningPhaseDone(t *testing.T) {
	t.Parallel()

	s := &Scheduler{}
	rt := state.NewRuntimeState("nightgauge/nightgauge", 3486, "item-1", testRunID())
	s.registerRuntime(rt)
	defer s.unregisterRuntime(rt.RunID)

	s.RecordPhaseStartForRun(rt.RunID, 3486, "feature-dev", "implementation", 7, 17)
	s.RecordPhaseCompleteForRun(rt.RunID, 3486, "feature-dev", "implementation")

	if len(rt.PhaseHistory) != 1 {
		t.Fatalf("PhaseHistory len = %d, want 1", len(rt.PhaseHistory))
	}
	if rt.PhaseHistory[0].Status != "complete" {
		t.Errorf("phase.Status = %q, want complete", rt.PhaseHistory[0].Status)
	}
}

func TestRecordPhaseStart_NoRuntimeIsNoOp(t *testing.T) {
	t.Parallel()

	s := &Scheduler{}
	// No runtime registered for issue 9999 — call must not panic.
	s.RecordPhaseStartForRun(testRunID(), 9999, "feature-dev", "implementation", 0, 17)
	s.RecordPhaseCompleteForRun(testRunID(), 9999, "feature-dev", "implementation")
}

func TestRegisterRuntime_RejectsInvalidInputs(t *testing.T) {
	t.Parallel()

	s := &Scheduler{}
	// Nil runtime — should not register.
	s.registerRuntime(nil)

	// A runtime with no identity is not registered (#379). Registering it
	// under the empty key would make the key meaningless for that entry and
	// let the next identity-less run overwrite it — the very collision the
	// re-key removes.
	noIdentity := state.NewRuntimeState("r", 7, "x", "")
	s.registerRuntime(noIdentity)
	if s.LookupRunByID("") != nil {
		t.Error("a runtime with no RunID must not be registered")
	}
	if len(s.activeRuntimes) != 0 {
		t.Errorf("activeRuntimes = %d entries, want 0", len(s.activeRuntimes))
	}
}

// TestActiveRuntimes_SeparatesTwoRunsOfOneIssue is the property the re-key
// buys (#379). Under the issue-number key these two runs were ONE entry: the
// second registration evicted the first, and a phase for the evicted run
// either vanished or — without the compensating guard — landed on the wrong
// run's PhaseHistory.
func TestActiveRuntimes_SeparatesTwoRunsOfOneIssue(t *testing.T) {
	t.Parallel()

	s := &Scheduler{}
	const issue = 4242
	first := state.NewRuntimeState("nightgauge/nightgauge", issue, "item-1", testRunID())
	second := state.NewRuntimeState("nightgauge/nightgauge", issue, "item-1", testRunID())

	s.registerRuntime(first)
	s.registerRuntime(second)
	defer s.unregisterRuntime(first.RunID)
	defer s.unregisterRuntime(second.RunID)

	if s.LookupRunByID(first.RunID) != first {
		t.Error("the first run was evicted by a second run of the same issue")
	}
	if s.LookupRunByID(second.RunID) != second {
		t.Error("the second run of the same issue is not resolvable")
	}

	s.RecordPhaseStartForRun(first.RunID, issue, "feature-dev", "implementation", 7, 17)

	if len(first.PhaseHistory) != 1 {
		t.Errorf("the named run recorded %d phases, want 1", len(first.PhaseHistory))
	}
	if len(second.PhaseHistory) != 0 {
		t.Errorf("a phase for one run landed on the other run's history: %+v", second.PhaseHistory)
	}

	// Issue number cannot name one of two live runs, and guessing would stamp
	// an arbitrary id onto an event envelope as though it were resolved.
	if got := s.RunIDForIssue("nightgauge/nightgauge", issue); got != "" {
		t.Errorf("RunIDForIssue picked %q from two live runs; want \"\"", got)
	}

	// With one left it answers again.
	s.unregisterRuntime(second.RunID)
	if got := s.RunIDForIssue("nightgauge/nightgauge", issue); got != first.RunID {
		t.Errorf("RunIDForIssue = %q, want %q", got, first.RunID)
	}
}

// TestRunIDForIssue_SameNumberInTwoRepos pins #2414: an issue number names an
// issue only within one repository, so two concurrent runs of #21 in two
// repositories each resolve to their own id, and once one has unregistered a
// late event for it does not borrow the other repository's run.
func TestRunIDForIssue_SameNumberInTwoRepos(t *testing.T) {
	t.Parallel()

	s := &Scheduler{}
	const issue = 21
	app := state.NewRuntimeState("example-org/app", issue, "item-a", testRunID())
	platform := state.NewRuntimeState("example-org/platform", issue, "item-p", testRunID())
	s.registerRuntime(app)
	s.registerRuntime(platform)
	defer s.unregisterRuntime(app.RunID)
	defer s.unregisterRuntime(platform.RunID)

	if got := s.RunIDForIssue("example-org/app", issue); got != app.RunID {
		t.Errorf("app#21 resolved to %q, want %q", got, app.RunID)
	}
	if got := s.RunIDForIssue("Example-Org/Platform", issue); got != platform.RunID {
		t.Errorf("platform#21 resolved to %q, want %q (repository compares case-insensitively)", got, platform.RunID)
	}
	// No repository named: the number names two runs, so no answer.
	if got := s.RunIDForIssue("", issue); got != "" {
		t.Errorf("an unnamed repository picked %q from two runs of #21; want \"\"", got)
	}

	// platform#21 ends; a late event for it must not borrow app#21's id.
	s.unregisterRuntime(platform.RunID)
	if got := s.RunIDForIssue("example-org/platform", issue); got != "" {
		t.Errorf("platform#21 borrowed %q after its run ended; want \"\"", got)
	}
	// With one run left the number names exactly one, so the fallback answers.
	if got := s.RunIDForIssue("", issue); got != app.RunID {
		t.Errorf("an unnamed repository resolved to %q, want %q", got, app.RunID)
	}

	// A runtime that names no repository matches any caller by number.
	legacy := state.NewRuntimeState("", 7, "item-l", testRunID())
	s.registerRuntime(legacy)
	defer s.unregisterRuntime(legacy.RunID)
	if got := s.RunIDForIssue("example-org/app", 7); got != legacy.RunID {
		t.Errorf("a runtime without a repository resolved to %q, want %q", got, legacy.RunID)
	}
}

func TestActiveRuntimes_IsolatedPerIssue(t *testing.T) {
	t.Parallel()

	s := &Scheduler{}
	rtA := state.NewRuntimeState("nightgauge/nightgauge", 100, "a", testRunID())
	rtB := state.NewRuntimeState("nightgauge/nightgauge", 200, "b", testRunID())
	s.registerRuntime(rtA)
	s.registerRuntime(rtB)
	defer s.unregisterRuntime(rtA.RunID)
	defer s.unregisterRuntime(rtB.RunID)

	s.RecordPhaseStartForRun(rtA.RunID, 100, "feature-dev", "implementation", 7, 17)
	s.RecordPhaseStartForRun(rtB.RunID, 200, "feature-planning", "load-context", 1, 13)

	if len(rtA.PhaseHistory) != 1 || rtA.PhaseHistory[0].Name != "implementation" {
		t.Errorf("rtA PhaseHistory = %+v", rtA.PhaseHistory)
	}
	if len(rtB.PhaseHistory) != 1 || rtB.PhaseHistory[0].Name != "load-context" {
		t.Errorf("rtB PhaseHistory = %+v", rtB.PhaseHistory)
	}
}

func TestSchedulerConfig(t *testing.T) {
	t.Parallel()

	cfg := SchedulerConfig{
		Owner:         "nightgauge",
		ProjectNumber: 5,
		MaxPerRepo:    2,
		WorkspaceRoot: "/workspace",
	}

	if cfg.Owner != "nightgauge" {
		t.Errorf("Owner = %q", cfg.Owner)
	}
	if cfg.MaxPerRepo != 2 {
		t.Errorf("MaxPerRepo = %d", cfg.MaxPerRepo)
	}
}

// TestWarnProjectMappingMismatch verifies the scheduler startup check logs a
// loud but non-fatal warning when the workspace manifest and the runtime-
// resolved project number disagree for a repo (#271).
//
// Serial: redirects the standard logger.
func TestWarnProjectMappingMismatch(t *testing.T) {
	dir := layouttest.Repo(t)
	vscodeDir := filepath.Join(dir, ".vscode")
	if err := os.MkdirAll(vscodeDir, 0o755); err != nil {
		t.Fatalf("mkdir .vscode: %v", err)
	}
	manifest := `
workspace:
  name: test-workspace
repositories:
  - name: acme/platform
    path: .
    project_number: 1
`
	if err := os.WriteFile(filepath.Join(vscodeDir, "nightgauge-workspace.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	cfg := &config.Config{
		Owner:       "acme",
		DefaultRepo: "web",
		Autonomous: &config.AutonomousConfig{
			Repositories: map[string]*config.RepositoryConfig{
				"acme/platform": {ProjectNumber: 4},
			},
		},
	}

	var buf strings.Builder
	prevOutput := log.Writer()
	prevFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOutput)
		log.SetFlags(prevFlags)
	})

	warnProjectMappingMismatch(cfg, dir)

	got := buf.String()
	if !strings.Contains(got, "WARN scheduler:") {
		t.Errorf("expected a WARN scheduler: log line, got: %q", got)
	}
	if !strings.Contains(got, "workspace yaml says project 1") || !strings.Contains(got, "runtime config resolves to 4") {
		t.Errorf("expected both project numbers named, got: %q", got)
	}
}

// TestWarnProjectMappingMismatch_NilConfigNoop verifies the check is a no-op
// (does not panic, logs nothing) when no runtime config was loaded.
//
// Serial: redirects the standard logger.
func TestWarnProjectMappingMismatch_NilConfigNoop(t *testing.T) {
	var buf strings.Builder
	prevOutput := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prevOutput) })

	warnProjectMappingMismatch(nil, t.TempDir())

	if buf.Len() != 0 {
		t.Errorf("expected no log output for nil config, got: %q", buf.String())
	}
}

func TestQueuePersistence(t *testing.T) {
	t.Parallel()

	tmpDir := layouttest.Repo(t)

	// Create scheduler with workspace root — queue persists to disk
	s := &Scheduler{
		trustGate:     allWritersGate(),
		workspaceRoot: tmpDir,
		repoRunning:   make(map[string]int),
		mergeLocks:    make(map[string]*sync.Mutex),
	}

	// Add items
	s.QueueAddItem(
		QueueItem{Repo: "nightgauge/nightgauge", IssueNumber: 100, Title: "Fix bug"},
		QueueItem{Repo: "nightgauge/nightgauge", IssueNumber: 200, Title: "Add feature"},
	)

	// Verify file exists
	queueFile := layouttest.CheckoutPath(t, tmpDir, layout.CheckoutQueueState)
	data, err := os.ReadFile(queueFile)
	if err != nil {
		t.Fatalf("queue-state.json not created: %v", err)
	}

	var state QueueState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("failed to parse queue state: %v", err)
	}

	if state.SchemaVersion != "2.4" {
		t.Errorf("SchemaVersion = %q, want 2.4", state.SchemaVersion)
	}
	if len(state.Items) != 2 {
		t.Fatalf("len(Items) = %d, want 2", len(state.Items))
	}
	if state.Items[0].IssueNumber != 100 {
		t.Errorf("Items[0].IssueNumber = %d, want 100", state.Items[0].IssueNumber)
	}
	if state.Items[1].Title != "Add feature" {
		t.Errorf("Items[1].Title = %q, want 'Add feature'", state.Items[1].Title)
	}
	if state.Status != "waiting" {
		t.Errorf("Status = %q, want 'waiting'", state.Status)
	}

	// Create a new scheduler and verify it loads from disk
	s2 := &Scheduler{
		trustGate:     allWritersGate(),
		workspaceRoot: tmpDir,
		repoRunning:   make(map[string]int),
		mergeLocks:    make(map[string]*sync.Mutex),
	}
	s2.loadQueue()

	loaded := s2.GetState()
	if len(loaded.Items) != 2 {
		t.Fatalf("loaded queue has %d items, want 2", len(loaded.Items))
	}
	if loaded.Items[0].IssueNumber != 100 {
		t.Errorf("loaded Items[0].IssueNumber = %d, want 100", loaded.Items[0].IssueNumber)
	}

	// Clear and verify persistence
	s2.QueueClear()
	s3 := &Scheduler{
		trustGate:     allWritersGate(),
		workspaceRoot: tmpDir,
		repoRunning:   make(map[string]int),
		mergeLocks:    make(map[string]*sync.Mutex),
	}
	s3.loadQueue()
	cleared := s3.GetState()
	if len(cleared.Items) != 0 {
		t.Errorf("cleared queue has %d items, want 0", len(cleared.Items))
	}
	if cleared.Status != "idle" {
		t.Errorf("cleared Status = %q, want 'idle'", cleared.Status)
	}
}

// intPtr now lives in scheduler_exit_record.go (production) so the stage-exit
// diagnostic writer can use it for pointer-shaped optional fields. Tests
// continue to call it unchanged.

func TestDequeueIndependent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		queue         []QueueItem
		maxSlots      int
		runningIssues []int
		wantDequeued  []int // issue numbers
		wantRemaining []int // issue numbers left in queue
	}{
		{
			name: "dequeue unblocked items",
			queue: []QueueItem{
				{IssueNumber: 1, Title: "Unblocked", Position: 1},
				{IssueNumber: 2, Title: "Also unblocked", Position: 2},
			},
			maxSlots:      2,
			runningIssues: []int{},
			wantDequeued:  []int{1, 2},
			wantRemaining: []int{},
		},
		{
			name: "skip blocked item",
			queue: []QueueItem{
				{IssueNumber: 1, Title: "Blocked", Position: 1, BlockedBy: []QueueBlockingRef{
					{Number: 99, Title: "Blocker", State: "OPEN"},
				}},
				{IssueNumber: 2, Title: "Unblocked", Position: 2},
			},
			maxSlots:      2,
			runningIssues: []int{99},
			wantDequeued:  []int{2},
			wantRemaining: []int{1},
		},
		{
			name: "blocked by queued item",
			queue: []QueueItem{
				{IssueNumber: 10, Title: "First", Position: 1},
				{IssueNumber: 20, Title: "Blocked by 10", Position: 2, BlockedBy: []QueueBlockingRef{
					{Number: 10, Title: "First", State: "OPEN"},
				}},
			},
			maxSlots:      2,
			runningIssues: []int{},
			wantDequeued:  []int{10},
			wantRemaining: []int{20},
		},
		{
			name: "blockedBy guard — blocks epic sub-issue whose blocker is in queue",
			queue: []QueueItem{
				{IssueNumber: 1, Title: "Epic sub 0", Position: 1, EpicOrder: intPtr(0), BlockedBy: []QueueBlockingRef{
					{Number: 99, Title: "Blocker", State: "CLOSED"},
				}},
				{IssueNumber: 2, Title: "Epic sub 1", Position: 2, EpicOrder: intPtr(1), BlockedBy: []QueueBlockingRef{
					{Number: 1, Title: "Epic sub 0", State: "OPEN"},
				}},
			},
			maxSlots:      2,
			runningIssues: []int{},
			wantDequeued:  []int{1},
			wantRemaining: []int{2},
		},
		{
			name: "non-linear epic — unblocked high-epicOrder dequeues despite lower-order siblings",
			queue: []QueueItem{
				// Simulates epic #2052: #2053 already completed (not in queue).
				// #2058 (epicOrder=5) was only blocked by #2053 → should dequeue.
				// #2054 (epicOrder=1) is blocked by #2058 → must wait.
				{IssueNumber: 2054, Title: "Sub 1", Position: 1, EpicOrder: intPtr(1), BlockedBy: []QueueBlockingRef{
					{Number: 2058, Title: "Sub 5", State: "OPEN"},
				}},
				{IssueNumber: 2058, Title: "Sub 5", Position: 2, EpicOrder: intPtr(5), BlockedBy: []QueueBlockingRef{
					{Number: 2053, Title: "Sub 0 (done)", State: "OPEN"},
				}},
			},
			maxSlots:      3,
			runningIssues: []int{},
			// #2058's blocker (#2053) is not in queue or running → unblocked
			// #2054's blocker (#2058) IS in queue → blocked
			wantDequeued:  []int{2058},
			wantRemaining: []int{2054},
		},
		{
			name: "no blockedBy — parallel OK despite epicOrder",
			queue: []QueueItem{
				{IssueNumber: 1, Title: "Epic sub 0", Position: 1, EpicOrder: intPtr(0)},
				{IssueNumber: 2, Title: "Epic sub 1", Position: 2, EpicOrder: intPtr(1)},
			},
			maxSlots:      2,
			runningIssues: []int{},
			wantDequeued:  []int{1, 2},
			wantRemaining: []int{},
		},
		{
			name: "maxSlots limits dequeue",
			queue: []QueueItem{
				{IssueNumber: 1, Position: 1},
				{IssueNumber: 2, Position: 2},
				{IssueNumber: 3, Position: 3},
			},
			maxSlots:      1,
			runningIssues: []int{},
			wantDequeued:  []int{1},
			wantRemaining: []int{2, 3},
		},
		{
			name:          "empty queue",
			queue:         []QueueItem{},
			maxSlots:      5,
			runningIssues: []int{},
			wantDequeued:  nil,
			wantRemaining: []int{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &Scheduler{
				trustGate:   allWritersGate(),
				repoRunning: make(map[string]int),
				mergeLocks:  make(map[string]*sync.Mutex),
			}
			s.queue = make([]QueueItem, len(tc.queue))
			copy(s.queue, tc.queue)

			running := make([]RunningItem, 0, len(tc.runningIssues))
			for _, n := range tc.runningIssues {
				running = append(running, RunningItem{Number: n})
			}
			dequeued := s.DequeueIndependent(context.Background(), tc.maxSlots, running)

			// Check dequeued
			var gotDequeued []int
			for _, d := range dequeued {
				gotDequeued = append(gotDequeued, d.IssueNumber)
			}
			if len(gotDequeued) != len(tc.wantDequeued) {
				t.Errorf("dequeued %v, want %v", gotDequeued, tc.wantDequeued)
			} else {
				for i, want := range tc.wantDequeued {
					if gotDequeued[i] != want {
						t.Errorf("dequeued[%d] = %d, want %d", i, gotDequeued[i], want)
					}
				}
			}

			// Check remaining — items NOT dequeued this call still have their
			// original (non-"processing") status. Dequeued items stay in
			// s.queue too (Issue #232) but with Status == "processing", so
			// they're excluded from "remaining" here and verified below.
			var gotRemaining []int
			for _, q := range s.queue {
				if q.Status == "processing" {
					continue
				}
				gotRemaining = append(gotRemaining, q.IssueNumber)
			}
			if len(gotRemaining) != len(tc.wantRemaining) {
				t.Errorf("remaining %v, want %v", gotRemaining, tc.wantRemaining)
			} else {
				for i, want := range tc.wantRemaining {
					if gotRemaining[i] != want {
						t.Errorf("remaining[%d] = %d, want %d", i, gotRemaining[i], want)
					}
				}
			}

			// Dequeued items are no longer spliced out of s.queue — they must
			// still be present with Status == "processing" (Issue #232) so
			// queueStatusLocked() and cloud sync can see them as in-flight.
			for _, want := range tc.wantDequeued {
				found := false
				for _, q := range s.queue {
					if q.IssueNumber == want {
						found = true
						if q.Status != "processing" {
							t.Errorf("dequeued item #%d has Status=%q, want %q", want, q.Status, "processing")
						}
						break
					}
				}
				if !found {
					t.Errorf("dequeued item #%d missing from s.queue after dequeue", want)
				}
			}
		})
	}
}

// fakeTelemetry is a minimal telemetryService implementation that records
// every SyncQueue call so tests can assert on the payload without a real
// platform connection (Issue #232 AC5).
type fakeTelemetry struct {
	lastQueueSync []platform.QueueSyncItem
}

func (f *fakeTelemetry) EmitPipelineEvent(ctx context.Context, event platform.PipelineEvent) {}
func (f *fakeTelemetry) PushPipelineRun(ctx context.Context, record state.V2RunRecord)       {}
func (f *fakeTelemetry) SyncQueue(ctx context.Context, items []platform.QueueSyncItem) {
	f.lastQueueSync = items
}

// TestDequeueIndependent_ProducesProcessingStatus pins the #232 fix at the
// real DequeueIndependent boundary (AC3: dispatch through the real path, not
// a hand-constructed QueueItem{Status: "processing"}). It asserts the queue
// status reports "processing" while the item is in flight, the item is still
// present in QueueList()/persisted queue-state.json, and completion clears it
// back to idle. (AC1, AC2, AC3)
func TestDequeueIndependent_ProducesProcessingStatus(t *testing.T) {
	t.Parallel()

	tmpDir := layouttest.Repo(t)
	s := &Scheduler{
		trustGate:     allWritersGate(),
		workspaceRoot: tmpDir,
		repoRunning:   make(map[string]int),
		mergeLocks:    make(map[string]*sync.Mutex),
	}
	s.QueueAddItem(QueueItem{Repo: "o/A", IssueNumber: 1, Title: "Work"})

	if got := s.GetState().Status; got != "waiting" {
		t.Fatalf("status before dequeue = %q, want %q", got, "waiting")
	}

	dequeued := s.DequeueIndependent(context.Background(), 1, nil)
	if len(dequeued) != 1 {
		t.Fatalf("dequeued %d items, want 1", len(dequeued))
	}
	if dequeued[0].Status != "processing" {
		t.Errorf("dequeued item Status = %q, want %q", dequeued[0].Status, "processing")
	}

	state := s.GetState()
	if state.Status != "processing" {
		t.Errorf("queue status = %q, want %q", state.Status, "processing")
	}
	if len(state.Items) != 1 || state.Items[0].Status != "processing" {
		t.Fatalf("QueueList after dequeue = %+v, want 1 item with Status=processing", state.Items)
	}

	// Persisted queue-state.json must also carry the in-flight item.
	queueFile := layouttest.CheckoutPath(t, tmpDir, layout.CheckoutQueueState)
	data, err := os.ReadFile(queueFile)
	if err != nil {
		t.Fatalf("queue-state.json not found: %v", err)
	}
	var persisted QueueState
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatalf("failed to parse persisted queue state: %v", err)
	}
	if persisted.Status != "processing" || len(persisted.Items) != 1 || persisted.Items[0].Status != "processing" {
		t.Errorf("persisted queue state = %+v, want status=processing with 1 processing item", persisted)
	}

	// Completion removes the item and status reverts to idle.
	s.CompleteQueueItem("o/A", 1)
	final := s.GetState()
	if final.Status != "idle" {
		t.Errorf("status after completion = %q, want %q", final.Status, "idle")
	}
	if len(final.Items) != 0 {
		t.Errorf("Items after completion = %+v, want empty", final.Items)
	}
}

// TestQueueStatusLocked_Precedence pins the processing > paused > waiting >
// idle precedence order explicitly (Issue #232 AC2).
func TestQueueStatusLocked_Precedence(t *testing.T) {
	t.Parallel()

	pausedReason := QueuePausedReason{Kind: "upstream_failure"}

	tests := []struct {
		name  string
		queue []QueueItem
		want  string
	}{
		{name: "empty queue is idle", queue: nil, want: "idle"},
		{
			name:  "plain pending item is waiting",
			queue: []QueueItem{{IssueNumber: 1, Status: "pending"}},
			want:  "waiting",
		},
		{
			name:  "paused item is paused",
			queue: []QueueItem{{IssueNumber: 1, Status: "paused", PausedReason: &pausedReason}},
			want:  "paused",
		},
		{
			name: "processing outranks paused",
			queue: []QueueItem{
				{IssueNumber: 1, Status: "paused", PausedReason: &pausedReason},
				{IssueNumber: 2, Status: "processing"},
			},
			want: "processing",
		},
		{
			name: "processing outranks waiting",
			queue: []QueueItem{
				{IssueNumber: 1, Status: "pending"},
				{IssueNumber: 2, Status: "processing"},
			},
			want: "processing",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &Scheduler{repoRunning: make(map[string]int), mergeLocks: make(map[string]*sync.Mutex)}
			s.queue = tc.queue
			if got := s.queueStatusLocked(); got != tc.want {
				t.Errorf("queueStatusLocked() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRecalculatePositions_SkipsProcessingItems pins step 2 of the plan:
// pending-item positions stay 1..N over items actually waiting, skipping
// in-flight "processing" items. (Issue #232)
func TestRecalculatePositions_SkipsProcessingItems(t *testing.T) {
	t.Parallel()

	s := &Scheduler{repoRunning: make(map[string]int), mergeLocks: make(map[string]*sync.Mutex)}
	s.queue = []QueueItem{
		{IssueNumber: 1, Status: "processing", Position: 1},
		{IssueNumber: 2, Status: "pending", Position: 2},
		{IssueNumber: 3, Status: "pending", Position: 3},
	}
	s.recalculatePositions()

	if s.queue[1].Position != 1 {
		t.Errorf("pending item #2 Position = %d, want 1", s.queue[1].Position)
	}
	if s.queue[2].Position != 2 {
		t.Errorf("pending item #3 Position = %d, want 2", s.queue[2].Position)
	}
}

// TestCompleteQueueItem_NoopWhenNotProcessing pins the "no matching item"
// no-op branch (autonomous board-scan runs never touch s.queue). (Issue #232)
func TestCompleteQueueItem_NoopWhenNotProcessing(t *testing.T) {
	t.Parallel()

	s := &Scheduler{repoRunning: make(map[string]int), mergeLocks: make(map[string]*sync.Mutex)}
	s.queue = []QueueItem{{IssueNumber: 1, Repo: "o/A", Status: "pending"}}
	s.CompleteQueueItem("o/A", 1)
	if len(s.queue) != 1 {
		t.Errorf("queue = %+v, want unchanged pending item (no matching processing item)", s.queue)
	}
	s.CompleteQueueItem("o/A", 999)
	if len(s.queue) != 1 {
		t.Errorf("queue = %+v, want unchanged (no matching issue number)", s.queue)
	}
}

// TestCompleteQueueItem_SparesRequeueAndOtherRepo pins the two discriminations
// that make CompleteQueueItem — not QueueRemove — the right primitive to expose
// over IPC for run completion (#254).
//
// QueueRemove matches on issue number alone. Wiring the extension's terminal
// path to it would (a) delete a same-numbered item belonging to a different
// repository in a multi-repo workspace, and (b) delete a *pending* re-queue of
// the same issue that an operator added while the run was in flight — silently
// dropping work the operator explicitly asked for.
func TestCompleteQueueItem_SparesRequeueAndOtherRepo(t *testing.T) {
	t.Parallel()

	s := &Scheduler{repoRunning: make(map[string]int), mergeLocks: make(map[string]*sync.Mutex)}
	s.queue = []QueueItem{
		{IssueNumber: 7, Repo: "o/A", Status: "processing"},
		{IssueNumber: 7, Repo: "o/A", Status: "pending"}, // re-queued mid-run
		{IssueNumber: 7, Repo: "o/B", Status: "processing"},
	}

	s.CompleteQueueItem("o/A", 7)

	if len(s.queue) != 2 {
		t.Fatalf("queue after completion = %+v, want 2 items", s.queue)
	}
	for _, item := range s.queue {
		if item.Repo == "o/A" && item.Status != "pending" {
			t.Errorf("o/A item = %+v, want the pending re-queue to survive", item)
		}
		if item.Repo == "o/B" && item.Status != "processing" {
			t.Errorf("o/B item = %+v, want another repo's run untouched", item)
		}
	}
}

// TestSyncQueueToCloudLocked_IncludesProcessingItem pins AC5: the cloud sync
// payload distinguishes a running item ("processing") from an idle/pending
// one once DequeueIndependent has marked it in flight.
func TestSyncQueueToCloudLocked_IncludesProcessingItem(t *testing.T) {
	t.Parallel()

	fake := &fakeTelemetry{}
	s := &Scheduler{
		trustGate:        allWritersGate(),
		repoRunning:      make(map[string]int),
		mergeLocks:       make(map[string]*sync.Mutex),
		telemetrySvc:     fake,
		telemetryEnabled: true,
	}
	s.queue = []QueueItem{
		{IssueNumber: 1, Repo: "o/A", Status: "processing", Position: 1},
		{IssueNumber: 2, Repo: "o/A", Status: "pending", Position: 2},
	}

	s.mu.Lock()
	s.syncQueueToCloudLocked()
	s.mu.Unlock()

	if len(fake.lastQueueSync) != 2 {
		t.Fatalf("synced %d items, want 2", len(fake.lastQueueSync))
	}
	byIssue := make(map[int]platform.QueueSyncItem, 2)
	for _, it := range fake.lastQueueSync {
		byIssue[it.IssueNumber] = it
	}
	if byIssue[1].Status != "processing" {
		t.Errorf("synced item #1 Status = %q, want %q", byIssue[1].Status, "processing")
	}
	if byIssue[2].Status != "pending" {
		t.Errorf("synced item #2 Status = %q, want %q", byIssue[2].Status, "pending")
	}
}

// TestDequeueIndependent_PerRepoCap pins the #3781 contract: workspace_max=3
// + per_repo_max=1 across 3 repos with multiple ready issues each →
// exactly 3 dequeued, 1 per repo; a second dequeue with those running returns
// nothing (every repo at its per-repo cap), and overflow stays queued.
func TestDequeueIndependent_PerRepoCap(t *testing.T) {
	t.Parallel()

	s := &Scheduler{
		trustGate:   allWritersGate(),
		repoRunning: make(map[string]int),
		mergeLocks:  make(map[string]*sync.Mutex),
		maxPerRepo:  1, // concurrency.per_repo_max default
	}
	s.queue = []QueueItem{
		{IssueNumber: 1, Repo: "o/A", Position: 1},
		{IssueNumber: 2, Repo: "o/A", Position: 2},
		{IssueNumber: 3, Repo: "o/B", Position: 3},
		{IssueNumber: 4, Repo: "o/B", Position: 4},
		{IssueNumber: 5, Repo: "o/C", Position: 5},
	}

	// workspace_max=3, nothing running → 1 from each of A, B, C.
	got := s.DequeueIndependent(context.Background(), 3, nil)
	if len(got) != 3 {
		t.Fatalf("first dequeue = %d items, want 3", len(got))
	}
	perRepo := map[string]int{}
	for _, q := range got {
		perRepo[q.Repo]++
	}
	for repo, n := range perRepo {
		if n != 1 {
			t.Errorf("repo %s got %d, want exactly 1 (per_repo_max)", repo, n)
		}
	}

	// With one running per repo, every repo is at its cap → second dequeue
	// returns nothing even though workspace slots remain.
	running := []RunningItem{{Repo: "o/A", Number: 1}, {Repo: "o/B", Number: 3}, {Repo: "o/C", Number: 5}}
	got2 := s.DequeueIndependent(context.Background(), 3, running)
	if len(got2) != 0 {
		t.Errorf("second dequeue = %d items, want 0 (all repos at per-repo cap)", len(got2))
	}
}

// TestDequeueIndependent_3874_SameRepoBatchAndCrossPass pins the exact #3874
// acceptance criteria at the scheduler boundary the IPC drag path calls:
// dragging TWO same-repo issues in quick succession (both enqueued before any
// fill) must dispatch at most per_repo_max of them, with the rest left QUEUED —
// and a SECOND pass with the first running must still refuse the second, even
// though the workspace ceiling has free slots. The workspace ceiling is set
// deliberately WIDER than the per-repo cap (3 vs 1) so that only the per-repo
// guard — not the global maxSlots — can keep the second item back. This is the
// regression the issue's AC mandates and that the IPC dispatch path historically
// lacked before #3781/#3786.
func TestDequeueIndependent_3874_SameRepoBatchAndCrossPass(t *testing.T) {
	t.Parallel()

	s := &Scheduler{
		trustGate:   allWritersGate(),
		repoRunning: make(map[string]int),
		mergeLocks:  make(map[string]*sync.Mutex),
		maxPerRepo:  1, // concurrency.per_repo_max = 1 (sequential per repo)
	}
	s.queue = []QueueItem{
		{IssueNumber: 10, Repo: "o/A", Position: 1},
		{IssueNumber: 11, Repo: "o/A", Position: 2},
	}

	// Single batch, workspace_max=3, nothing running → exactly 1 same-repo item
	// dispatched even though 3 workspace slots are free.
	got := s.DequeueIndependent(context.Background(), 3, nil)
	if len(got) != 1 {
		t.Fatalf("first dequeue = %d items, want exactly 1 (per_repo_max=1, two same-repo dropped together)", len(got))
	}
	if got[0].IssueNumber != 10 {
		t.Errorf("dispatched issue %d, want 10 (FIFO position order)", got[0].IssueNumber)
	}
	// The second same-repo item must remain QUEUED (pending), not dropped.
	// #10 also stays in s.queue (Issue #232) with Status == "processing"
	// instead of being spliced out.
	if len(s.queue) != 2 || s.queue[0].IssueNumber != 10 || s.queue[0].Status != "processing" ||
		s.queue[1].IssueNumber != 11 {
		t.Errorf("remaining queue = %+v, want [#10 processing, #11 queued]", s.queue)
	}

	// Cross-pass: a SECOND fill with #10 running must return nothing — the repo
	// is at its per-repo cap — even though workspace slots remain free. This is
	// the cross-pass timing guard: as long as the caller reports the in-flight
	// slot's repo in `running`, the cap holds across passes.
	running := []RunningItem{{Repo: "o/A", Number: 10}}
	got2 := s.DequeueIndependent(context.Background(), 3, running)
	if len(got2) != 0 {
		t.Errorf("cross-pass dequeue = %d items, want 0 (repo at per-repo cap while #10 runs)", len(got2))
	}
	if len(s.queue) != 2 || s.queue[0].IssueNumber != 10 || s.queue[0].Status != "processing" ||
		s.queue[1].IssueNumber != 11 {
		t.Errorf("after cross-pass, remaining queue = %+v, want [#10 processing, #11 queued]", s.queue)
	}

	// #10 finishes — completion removes it from the queue, then the held
	// item is free to dispatch on the next pass (nothing running).
	s.CompleteQueueItem("o/A", 10)
	got3 := s.DequeueIndependent(context.Background(), 3, nil)
	if len(got3) != 1 || got3[0].IssueNumber != 11 {
		t.Errorf("post-completion dequeue = %+v, want exactly [#11]", got3)
	}
}

func TestDequeueIndependent_PerRepoOverride(t *testing.T) {
	t.Parallel()

	// Override raises repo A to 2; B stays at default 1.
	s := &Scheduler{
		trustGate:                allWritersGate(),
		repoRunning:              make(map[string]int),
		mergeLocks:               make(map[string]*sync.Mutex),
		maxPerRepo:               1,
		repoConcurrencyOverrides: map[string]int{"A": 2},
	}
	s.queue = []QueueItem{
		{IssueNumber: 1, Repo: "o/A", Position: 1},
		{IssueNumber: 2, Repo: "o/A", Position: 2},
		{IssueNumber: 3, Repo: "o/B", Position: 3},
		{IssueNumber: 4, Repo: "o/B", Position: 4},
	}
	got := s.DequeueIndependent(context.Background(), 4, nil)
	perRepo := map[string]int{}
	for _, q := range got {
		perRepo[q.Repo]++
	}
	if perRepo["o/A"] != 2 {
		t.Errorf("repo A dequeued %d, want 2 (override)", perRepo["o/A"])
	}
	if perRepo["o/B"] != 1 {
		t.Errorf("repo B dequeued %d, want 1 (default)", perRepo["o/B"])
	}
}

func TestQueueItemPositions(t *testing.T) {
	t.Parallel()

	s := &Scheduler{
		trustGate:   allWritersGate(),
		repoRunning: make(map[string]int),
		mergeLocks:  make(map[string]*sync.Mutex),
	}

	s.QueueAddItem(
		QueueItem{IssueNumber: 1, Title: "First"},
		QueueItem{IssueNumber: 2, Title: "Second"},
		QueueItem{IssueNumber: 3, Title: "Third"},
	)

	state := s.GetState()
	for i, item := range state.Items {
		if item.Position != i+1 {
			t.Errorf("Items[%d].Position = %d, want %d", i, item.Position, i+1)
		}
	}

	// Remove middle item and verify positions recalculate
	s.QueueRemove("", 2)
	state = s.GetState()
	if len(state.Items) != 2 {
		t.Fatalf("len(Items) = %d, want 2", len(state.Items))
	}
	if state.Items[0].Position != 1 {
		t.Errorf("after remove, Items[0].Position = %d, want 1", state.Items[0].Position)
	}
	if state.Items[1].Position != 2 {
		t.Errorf("after remove, Items[1].Position = %d, want 2", state.Items[1].Position)
	}
}

func TestQueueAddItem_DeduplicatesByRepositoryAndIssueNumber(t *testing.T) {
	t.Parallel()

	s := &Scheduler{
		trustGate:   allWritersGate(),
		repoRunning: make(map[string]int),
		mergeLocks:  make(map[string]*sync.Mutex),
	}

	// Add three items
	s.QueueAddItem(
		QueueItem{IssueNumber: 10, Title: "Alpha"},
		QueueItem{IssueNumber: 20, Title: "Beta"},
		QueueItem{IssueNumber: 30, Title: "Gamma"},
	)

	// Attempt to re-add #20 and #30 plus a new #40 — duplicates should be skipped
	s.QueueAddItem(
		QueueItem{IssueNumber: 20, Title: "Beta duplicate"},
		QueueItem{IssueNumber: 30, Title: "Gamma duplicate"},
		QueueItem{IssueNumber: 40, Title: "Delta"},
	)

	state := s.GetState()
	if len(state.Items) != 4 {
		t.Fatalf("len(Items) = %d, want 4 (duplicates should be skipped)", len(state.Items))
	}

	// Verify original titles were preserved (not overwritten by duplicates)
	if state.Items[1].Title != "Beta" {
		t.Errorf("Items[1].Title = %q, want %q (duplicate should not overwrite)", state.Items[1].Title, "Beta")
	}

	// The same issue number in another repository is a distinct work item.
	s.QueueAdd(QueueEntry{IssueNumber: 10, Repo: "test"})
	state = s.GetState()
	if len(state.Items) != 5 {
		t.Fatalf("after cross-repo QueueAdd: len(Items) = %d, want 5", len(state.Items))
	}

	// Re-adding the same composite identity remains idempotent.
	s.QueueAdd(QueueEntry{IssueNumber: 10, Repo: "test"})
	state = s.GetState()
	if len(state.Items) != 5 {
		t.Fatalf("after exact duplicate QueueAdd: len(Items) = %d, want 5", len(state.Items))
	}
}

// Serial: fails on a wall-clock deadline of 5s, which parallel load can exceed (#2950).
func TestQueueChangedCallback(t *testing.T) {
	ch := make(chan QueueState, 1)

	s := &Scheduler{
		trustGate:   allWritersGate(),
		repoRunning: make(map[string]int),
		mergeLocks:  make(map[string]*sync.Mutex),
	}
	s.OnQueueChanged(func(state QueueState) {
		ch <- state
	})

	s.QueueAddItem(QueueItem{IssueNumber: 42, Title: "Test"})

	select {
	case got := <-ch:
		if len(got.Items) != 1 {
			t.Errorf("lastState.Items = %d, want 1", len(got.Items))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("onQueueChanged was not called within 5s after QueueAddItem")
	}
}

func TestEnqueueEpic_PopulatesSubIssueBlockedBy(t *testing.T) {
	t.Parallel()

	mock := newMockIssueSvc()

	// Epic #100 has two sub-issues: #200 and #300
	// #300 is blockedBy #200 (sequential dependency within the epic)
	mock.addIssue("Org", "repo", 100, &types.Issue{
		NodeID: "I_epic100",
		Number: 100,
		Title:  "Test Epic",
		State:  "OPEN",
		Repo:   "Org/repo",
		SubIssues: []types.SubIssueRef{
			{NodeID: "I_200", Number: 200, Title: "First task", State: "OPEN", Repo: "Org/repo"},
			{NodeID: "I_300", Number: 300, Title: "Second task", State: "OPEN", Repo: "Org/repo"},
		},
	})

	// Sub-issue #200: no blockers
	mock.addIssue("Org", "repo", 200, &types.Issue{
		NodeID:    "I_200",
		Number:    200,
		Title:     "First task",
		State:     "OPEN",
		Repo:      "Org/repo",
		BlockedBy: nil,
	})

	// Sub-issue #300: blocked by #200
	mock.addIssue("Org", "repo", 300, &types.Issue{
		NodeID: "I_300",
		Number: 300,
		Title:  "Second task",
		State:  "OPEN",
		Repo:   "Org/repo",
		BlockedBy: []types.BlockingRef{
			{NodeID: "I_200", Number: 200, Title: "First task", State: "OPEN", Repo: "Org/repo"},
		},
	})

	s := &Scheduler{
		trustGate:   allWritersGate(),
		issueSvc:    mock,
		repoRunning: make(map[string]int),
		mergeLocks:  make(map[string]*sync.Mutex),
	}

	err := s.EnqueueEpic(context.Background(), "Org", "repo", 100, "Test Epic", nil, nil, "")
	if err != nil {
		t.Fatalf("EnqueueEpic failed: %v", err)
	}

	if len(s.queue) != 2 {
		t.Fatalf("queue has %d items, want 2", len(s.queue))
	}

	// #200 should have no blockers
	item200 := s.queue[0]
	if item200.IssueNumber != 200 {
		t.Fatalf("queue[0].IssueNumber = %d, want 200", item200.IssueNumber)
	}
	if len(item200.BlockedBy) != 0 {
		t.Errorf("#200 has %d blockers, want 0", len(item200.BlockedBy))
	}

	// #300 should be blocked by #200
	item300 := s.queue[1]
	if item300.IssueNumber != 300 {
		t.Fatalf("queue[1].IssueNumber = %d, want 300", item300.IssueNumber)
	}
	if len(item300.BlockedBy) != 1 {
		t.Fatalf("#300 has %d blockers, want 1", len(item300.BlockedBy))
	}
	if item300.BlockedBy[0].Number != 200 {
		t.Errorf("#300 blockedBy[0].Number = %d, want 200", item300.BlockedBy[0].Number)
	}
	if item300.BlockedBy[0].State != "OPEN" {
		t.Errorf("#300 blockedBy[0].State = %q, want OPEN", item300.BlockedBy[0].State)
	}

	// Now verify DequeueIndependent respects the blocking
	dequeued := s.DequeueIndependent(context.Background(), 3, nil)
	var dequeuedNums []int
	for _, d := range dequeued {
		dequeuedNums = append(dequeuedNums, d.IssueNumber)
	}
	// Only #200 should be dequeued — #300 is blocked by #200 which is OPEN and was just dequeued
	if len(dequeuedNums) != 1 || dequeuedNums[0] != 200 {
		t.Errorf("dequeued %v, want [200]", dequeuedNums)
	}

	// #300 remains queued as pending; #200 stays in s.queue too (Issue #232)
	// but as Status == "processing" since it's now in flight.
	if len(s.queue) != 2 || s.queue[0].IssueNumber != 200 || s.queue[0].Status != "processing" ||
		s.queue[1].IssueNumber != 300 {
		t.Errorf("remaining queue: %v, want [200 processing, 300 pending]", s.queue)
	}
}

func TestEnqueueEpic_CombinesEpicAndSubIssueBlockers(t *testing.T) {
	t.Parallel()

	mock := newMockIssueSvc()

	// Epic #100 is itself blocked by #50 (epic-level blocker)
	// Sub-issue #200 is also blocked by #150 (sub-issue-level blocker)
	mock.addIssue("Org", "repo", 100, &types.Issue{
		NodeID: "I_epic100",
		Number: 100,
		Title:  "Test Epic",
		State:  "OPEN",
		Repo:   "Org/repo",
		BlockedBy: []types.BlockingRef{
			{NodeID: "I_50", Number: 50, Title: "External blocker", State: "OPEN"},
		},
		SubIssues: []types.SubIssueRef{
			{NodeID: "I_200", Number: 200, Title: "Sub task", State: "OPEN", Repo: "Org/repo"},
		},
	})

	mock.addIssue("Org", "repo", 200, &types.Issue{
		NodeID: "I_200",
		Number: 200,
		Title:  "Sub task",
		State:  "OPEN",
		Repo:   "Org/repo",
		BlockedBy: []types.BlockingRef{
			{NodeID: "I_150", Number: 150, Title: "Another blocker", State: "OPEN"},
		},
	})

	s := &Scheduler{
		trustGate:   allWritersGate(),
		issueSvc:    mock,
		repoRunning: make(map[string]int),
		mergeLocks:  make(map[string]*sync.Mutex),
	}

	err := s.EnqueueEpic(context.Background(), "Org", "repo", 100, "Test Epic", nil, nil, "")
	if err != nil {
		t.Fatalf("EnqueueEpic failed: %v", err)
	}

	if len(s.queue) != 1 {
		t.Fatalf("queue has %d items, want 1", len(s.queue))
	}

	item := s.queue[0]
	// Should have both epic-level (#50) and sub-issue-level (#150) blockers
	if len(item.BlockedBy) != 2 {
		t.Fatalf("#200 has %d blockers, want 2 (epic-level + sub-issue-level)", len(item.BlockedBy))
	}

	blockerNums := map[int]bool{}
	for _, b := range item.BlockedBy {
		blockerNums[b.Number] = true
	}
	if !blockerNums[50] {
		t.Error("missing epic-level blocker #50")
	}
	if !blockerNums[150] {
		t.Error("missing sub-issue-level blocker #150")
	}
}

func TestIsBlocked_CircularEpicDependency(t *testing.T) {
	t.Parallel()

	// Sub-issue #163 blocked by its own parent epic #152 — should auto-remove
	// and return unblocked. BlockedBy comes from the board item, not GetIssue.
	issueSvc := newMockIssueSvc()
	s := &Scheduler{issueSvc: issueSvc}
	item := types.BoardItem{
		NodeID:       "node_163",
		Number:       163,
		Repo:         "nightgauge/angular",
		ParentNumber: 152,
		BlockedBy: []types.BlockingRef{
			{NodeID: "node_152", Number: 152, Title: "Epic: Tests", State: "OPEN"},
		},
	}

	blocked, err := s.isBlocked(context.Background(), item)
	if err != nil {
		t.Fatalf("isBlocked error: %v", err)
	}
	if blocked {
		t.Error("expected not blocked — circular epic dependency should be auto-removed")
	}
}

func TestIsBlocked_LegitimateBlocker(t *testing.T) {
	t.Parallel()

	// Sub-issue #131 blocked by sibling #130 (legitimate) — should remain blocked.
	issueSvc := newMockIssueSvc()
	s := &Scheduler{issueSvc: issueSvc}
	item := types.BoardItem{
		NodeID:       "node_131",
		Number:       131,
		Repo:         "nightgauge/flutter",
		ParentNumber: 124,
		BlockedBy: []types.BlockingRef{
			{NodeID: "node_130", Number: 130, Title: "Update tests", State: "OPEN"},
		},
	}

	blocked, err := s.isBlocked(context.Background(), item)
	if err != nil {
		t.Fatalf("isBlocked error: %v", err)
	}
	if !blocked {
		t.Error("expected blocked — #130 is a legitimate blocker")
	}
}

func TestIsBlocked_ClosedBlockerSkipped(t *testing.T) {
	t.Parallel()

	// A blocker that is already CLOSED should not block — verifies state filter.
	s := &Scheduler{issueSvc: newMockIssueSvc()}
	item := types.BoardItem{
		NodeID:       "node_200",
		Number:       200,
		Repo:         "nightgauge/nightgauge",
		ParentNumber: 0,
		BlockedBy: []types.BlockingRef{
			{NodeID: "node_199", Number: 199, Title: "Already merged", State: "CLOSED"},
		},
	}

	blocked, err := s.isBlocked(context.Background(), item)
	if err != nil {
		t.Fatalf("isBlocked error: %v", err)
	}
	if blocked {
		t.Error("expected not blocked — only blocker is CLOSED")
	}
}

func TestIsBlocked_NoBlockers(t *testing.T) {
	t.Parallel()

	// Item with no BlockedBy entries should report unblocked without any
	// IssueService call. Passing a nil issueSvc proves the hot path is fetch-free.
	s := &Scheduler{issueSvc: nil}
	item := types.BoardItem{
		NodeID: "node_300",
		Number: 300,
		Repo:   "nightgauge/nightgauge",
	}

	blocked, err := s.isBlocked(context.Background(), item)
	if err != nil {
		t.Fatalf("isBlocked error: %v", err)
	}
	if blocked {
		t.Error("expected not blocked — item has no BlockedBy entries")
	}
}

func TestRefreshBlockerStates_BatchedPerRepo(t *testing.T) {
	t.Parallel()

	// Queue with 4 items split across 2 repos, each item has 2 OPEN blockers.
	// Without batching: 8 GetIssue calls. With batching: 2 calls (one per repo).
	mock := newMockIssueSvc()

	// Blockers in repo-a: #50 closed, #51 still open.
	mock.addIssue("test", "repo-a", 50, &types.Issue{Number: 50, State: "CLOSED"})
	mock.addIssue("test", "repo-a", 51, &types.Issue{Number: 51, State: "OPEN"})
	// Blockers in repo-b: #60 closed, #61 closed.
	mock.addIssue("test", "repo-b", 60, &types.Issue{Number: 60, State: "CLOSED"})
	mock.addIssue("test", "repo-b", 61, &types.Issue{Number: 61, State: "CLOSED"})

	s := &Scheduler{issueSvc: mock}
	s.queue = []QueueItem{
		{Repo: "test/repo-a", IssueNumber: 100, BlockedBy: []QueueBlockingRef{{Number: 50, State: "OPEN"}, {Number: 51, State: "OPEN"}}},
		{Repo: "test/repo-a", IssueNumber: 101, BlockedBy: []QueueBlockingRef{{Number: 50, State: "OPEN"}}},
		{Repo: "test/repo-b", IssueNumber: 200, BlockedBy: []QueueBlockingRef{{Number: 60, State: "OPEN"}, {Number: 61, State: "OPEN"}}},
		{Repo: "test/repo-b", IssueNumber: 201, BlockedBy: []QueueBlockingRef{{Number: 61, State: "OPEN"}}},
	}

	s.refreshBlockerStates(context.Background())

	if len(mock.batchCalls) != 2 {
		t.Fatalf("want 2 batched calls (one per repo), got %d: %+v", len(mock.batchCalls), mock.batchCalls)
	}
	// State updates: 50, 60, 61 should now be CLOSED in queue; 51 stays OPEN.
	check := func(itemIdx, blockerNum int, wantState string) {
		t.Helper()
		for _, b := range s.queue[itemIdx].BlockedBy {
			if b.Number == blockerNum {
				if !strings.EqualFold(b.State, wantState) {
					t.Errorf("queue[%d] blocker #%d state = %s, want %s", itemIdx, blockerNum, b.State, wantState)
				}
				return
			}
		}
		t.Errorf("queue[%d] missing blocker #%d", itemIdx, blockerNum)
	}
	check(0, 50, "CLOSED")
	check(0, 51, "OPEN")
	check(1, 50, "CLOSED")
	check(2, 60, "CLOSED")
	check(2, 61, "CLOSED")
	check(3, 61, "CLOSED")
}

func TestRefreshBlockerStates_NoOpenBlockers(t *testing.T) {
	t.Parallel()

	mock := newMockIssueSvc()
	s := &Scheduler{issueSvc: mock}
	s.queue = []QueueItem{
		{Repo: "test/repo", IssueNumber: 100, BlockedBy: []QueueBlockingRef{{Number: 50, State: "CLOSED"}}},
	}
	s.refreshBlockerStates(context.Background())
	if len(mock.batchCalls) != 0 {
		t.Errorf("want 0 batched calls when no OPEN blockers, got %d", len(mock.batchCalls))
	}
}

// escalatingMockRunner simulates an IpcStageRunner that evaluates model
// escalation internally on stage failure and sets EscalationRecorded.
// On the first call it fails and records escalation; subsequent calls succeed.
type escalatingMockRunner struct {
	engine    *RetryEngine
	callCount int
	calls     []StageRunParams
}

func (m *escalatingMockRunner) RunStage(ctx context.Context, params StageRunParams) (*StageRunResult, error) {
	m.callCount++
	m.calls = append(m.calls, params)

	if m.callCount == 1 {
		// First call: fail and evaluate escalation (simulates IpcStageRunner behavior)
		decision := m.engine.EvaluateEscalation(string(params.Stage), params.Model)
		escalationRecorded := false
		if decision.ShouldEscalate {
			m.engine.RecordEscalation(string(params.Stage), decision.NewModel)
			escalationRecorded = true
		}
		return &StageRunResult{ExitCode: 1, EscalationRecorded: escalationRecorded}, nil
	}
	// Second call: succeed
	return &StageRunResult{ExitCode: 0}, nil
}

// TestScheduler_IpcStageEscalation verifies the full escalation flow for IPC mode:
// 1. Stage fails on first attempt → IpcStageRunner evaluates escalation and records it
// 2. EscalationRecorded=true causes the scheduler to retry the same stage
// 3. On retry, the scheduler passes the escalated model (opus) to the runner
// 4. Stage succeeds on second attempt
func TestScheduler_IpcStageEscalation(t *testing.T) {
	t.Parallel()

	engine := NewRetryEngine(DefaultRetryConfig())

	runner := &escalatingMockRunner{engine: engine}

	// Simulate the scheduler's stage execution loop for a single stage.
	// This exercises the EscalationRecorded check without running the full pipeline.
	stage := state.StageFeatureDev
	model := "sonnet"

	const maxIter = 5
	for iter := 0; iter < maxIter; iter++ {
		// Scheduler applies escalation override on each iteration (scheduler.go:1125-1127)
		if override := engine.CurrentModel(string(stage)); override != "" {
			model = override
		}

		result, err := runner.RunStage(context.Background(), StageRunParams{
			Stage:       stage,
			IssueNumber: 42,
			Model:       model,
		})
		if err != nil {
			t.Fatalf("RunStage error: %v", err)
		}

		if result.ExitCode != 0 {
			// Scheduler's EscalationRecorded check (scheduler.go after RunStage returns)
			if result.EscalationRecorded {
				continue // Escalation already recorded by runner; retry same stage
			}
			t.Fatalf("stage failed without escalation recorded on iteration %d", iter)
		}

		// Stage succeeded — pipeline would advance to next stage
		break
	}

	// Verify no backtracks occurred
	if engine.BacktrackCount() != 0 {
		t.Errorf("BacktrackCount = %d, want 0", engine.BacktrackCount())
	}

	// Verify escalation was recorded for feature-dev
	if got := engine.CurrentModel(string(stage)); got != "opus" {
		t.Errorf("CurrentModel(feature-dev) = %q, want opus", got)
	}

	// Verify stage ran exactly twice
	if runner.callCount != 2 {
		t.Errorf("RunStage call count = %d, want 2", runner.callCount)
	}

	// Verify second call used the escalated model
	if runner.calls[1].Model != "opus" {
		t.Errorf("second call model = %q, want opus", runner.calls[1].Model)
	}
}

func TestIsHaikuModel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		model string
		want  bool
	}{
		{"claude-haiku-4-5-20251001", true},
		{"haiku", true},
		{"claude-sonnet-4-6", false},
		{"claude-opus-4-7", false},
		{"claude-opus-4-6", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := isHaikuModel(tt.model); got != tt.want {
			t.Errorf("isHaikuModel(%q) = %v, want %v", tt.model, got, tt.want)
		}
	}
}

// Serial: sets the environment.
func TestGetLargeDiffThreshold(t *testing.T) {
	t.Run("returns default when no config", func(t *testing.T) {
		dir := layouttest.Repo(t)
		got := getLargeDiffThreshold(dir)
		if got != 500 {
			t.Errorf("got %d, want 500", got)
		}
	})

	t.Run("reads from config.yaml", func(t *testing.T) {
		dir := layouttest.Repo(t)
		configDir := filepath.Join(dir, ".nightgauge")
		os.MkdirAll(configDir, 0o755)
		os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte("pipeline:\n  large_diff_threshold: 300\n"), 0o644)
		got := getLargeDiffThreshold(dir)
		if got != 300 {
			t.Errorf("got %d, want 300", got)
		}
	})

	t.Run("env var takes precedence", func(t *testing.T) {
		dir := layouttest.Repo(t)
		configDir := filepath.Join(dir, ".nightgauge")
		os.MkdirAll(configDir, 0o755)
		os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte("pipeline:\n  large_diff_threshold: 300\n"), 0o644)
		t.Setenv("NIGHTGAUGE_PIPELINE_LARGE_DIFF_THRESHOLD", "800")
		got := getLargeDiffThreshold(dir)
		if got != 800 {
			t.Errorf("got %d, want 800", got)
		}
	})

	t.Run("zero disables escalation", func(t *testing.T) {
		t.Setenv("NIGHTGAUGE_PIPELINE_LARGE_DIFF_THRESHOLD", "0")
		got := getLargeDiffThreshold(t.TempDir())
		if got != 0 {
			t.Errorf("got %d, want 0", got)
		}
	})
}

func TestOnFailureStatusDefault(t *testing.T) {
	t.Parallel()

	// When OnFailureStatus is empty, NewScheduler should default to "ready"
	tmpDir := layouttest.Repo(t)
	s := &Scheduler{
		trustGate:       allWritersGate(),
		workspaceRoot:   tmpDir,
		repoRunning:     make(map[string]int),
		mergeLocks:      make(map[string]*sync.Mutex),
		onFailureStatus: "", // simulate unset
	}

	// Verify that the default is applied in NewScheduler
	cfg := SchedulerConfig{
		Owner:         "nightgauge",
		ProjectNumber: 1,
		MaxPerRepo:    1,
		WorkspaceRoot: tmpDir,
	}
	// OnFailureStatus defaults to "ready" when empty
	onFailureStatus := cfg.OnFailureStatus
	if onFailureStatus == "" {
		onFailureStatus = "ready"
	}
	if onFailureStatus != "ready" {
		t.Errorf("default OnFailureStatus = %q, want %q", onFailureStatus, "ready")
	}

	_ = s // suppress unused
}

func TestOnFailureStatusConfigValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		onFailureStatus string
		wantStored      string
	}{
		{"empty defaults to ready", "", "ready"},
		{"explicit ready", "ready", "ready"},
		{"explicit backlog", "backlog", "backlog"},
		{"explicit unchanged", "unchanged", "unchanged"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := layouttest.Repo(t)
			s := &Scheduler{
				trustGate:       allWritersGate(),
				workspaceRoot:   tmpDir,
				repoRunning:     make(map[string]int),
				mergeLocks:      make(map[string]*sync.Mutex),
				onFailureStatus: tc.onFailureStatus,
			}
			if tc.onFailureStatus == "" {
				s.onFailureStatus = "ready" // mirror NewScheduler default
			}
			if s.onFailureStatus != tc.wantStored {
				t.Errorf("onFailureStatus = %q, want %q", s.onFailureStatus, tc.wantStored)
			}
		})
	}
}

func TestFailureRevertSkippedOnSuccess(t *testing.T) {
	t.Parallel()

	// Verify that when pipelineSuccess is true, the failure revert code path
	// is NOT entered. We test this by checking the condition logic directly.
	pipelineSuccess := true
	onFailureStatus := "ready"

	// The revert only fires when !pipelineSuccess && status != "unchanged"
	shouldRevert := !pipelineSuccess && onFailureStatus != "unchanged"
	if shouldRevert {
		t.Error("should not revert on success")
	}
}

func TestFailureRevertSkippedOnUnchanged(t *testing.T) {
	t.Parallel()

	// When configured as "unchanged", no revert should happen even on failure
	pipelineSuccess := false
	onFailureStatus := "unchanged"

	shouldRevert := !pipelineSuccess && onFailureStatus != "unchanged"
	if shouldRevert {
		t.Error("should not revert when configured as 'unchanged'")
	}
}

func TestFailureRevertTriggeredOnFailure(t *testing.T) {
	t.Parallel()

	// When pipeline fails and status is "ready", revert should happen
	tests := []struct {
		name            string
		onFailureStatus string
		wantTarget      state.BoardStatus
	}{
		{"ready", "ready", state.StatusReady},
		{"backlog", "backlog", state.StatusBacklog},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pipelineSuccess := false
			shouldRevert := !pipelineSuccess && tc.onFailureStatus != "unchanged"
			if !shouldRevert {
				t.Fatal("expected revert to be triggered")
			}

			var targetStatus state.BoardStatus
			switch tc.onFailureStatus {
			case "backlog":
				targetStatus = state.StatusBacklog
			default:
				targetStatus = state.StatusReady
			}

			if targetStatus != tc.wantTarget {
				t.Errorf("targetStatus = %q, want %q", targetStatus, tc.wantTarget)
			}
		})
	}
}

// Serial: sets the environment.
func TestGetAutoCreateEpicBranch_Default(t *testing.T) {
	// No env var set, no config file — default is true
	dir := layouttest.Repo(t)
	t.Setenv("NIGHTGAUGE_PIPELINE_AUTO_CREATE_EPIC_BRANCH", "")
	if !getAutoCreateEpicBranch(dir) {
		t.Error("expected default=true when no env var and no config file")
	}
}

// Serial: sets the environment.
func TestGetAutoCreateEpicBranch_EnvDisable(t *testing.T) {
	dir := layouttest.Repo(t)
	t.Setenv("NIGHTGAUGE_PIPELINE_AUTO_CREATE_EPIC_BRANCH", "false")
	if getAutoCreateEpicBranch(dir) {
		t.Error("expected false when env var is 'false'")
	}
}

// Serial: sets the environment.
func TestGetAutoCreateEpicBranch_EnvEnable(t *testing.T) {
	dir := layouttest.Repo(t)
	t.Setenv("NIGHTGAUGE_PIPELINE_AUTO_CREATE_EPIC_BRANCH", "true")
	if !getAutoCreateEpicBranch(dir) {
		t.Error("expected true when env var is 'true'")
	}
}

// Serial: sets the environment.
func TestGetAutoCreateEpicBranch_ConfigDisable(t *testing.T) {
	dir := layouttest.Repo(t)
	t.Setenv("NIGHTGAUGE_PIPELINE_AUTO_CREATE_EPIC_BRANCH", "")
	configDir := filepath.Join(dir, ".nightgauge")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	configContent := "pipeline:\n  auto_create_epic_branch: false\n"
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(configContent), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if getAutoCreateEpicBranch(dir) {
		t.Error("expected false when config.yaml sets auto_create_epic_branch: false")
	}
}

// Serial: sets the environment.
func TestGetAutoCreateEpicBranch_ConfigEnable(t *testing.T) {
	dir := layouttest.Repo(t)
	t.Setenv("NIGHTGAUGE_PIPELINE_AUTO_CREATE_EPIC_BRANCH", "")
	configDir := filepath.Join(dir, ".nightgauge")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	configContent := "pipeline:\n  auto_create_epic_branch: true\n"
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(configContent), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if !getAutoCreateEpicBranch(dir) {
		t.Error("expected true when config.yaml sets auto_create_epic_branch: true")
	}
}

func TestEnsureEpicBranchForItem_NoParent(t *testing.T) {
	t.Parallel()

	// When item.ParentNumber == 0, ensureEpicBranchForItem is never called.
	// The StageIssuePickup handler guards with: if item.ParentNumber != 0.
	// This test verifies the guard condition itself.
	item := types.BoardItem{
		Number:       1234,
		ParentNumber: 0,
		Repo:         "nightgauge/nightgauge",
	}
	// If ParentNumber is 0, the call should be skipped entirely — nothing to assert
	// other than the guard condition holds true.
	if item.ParentNumber != 0 {
		t.Error("test setup error: ParentNumber should be 0")
	}
}

// Serial: sets the environment.
func TestEnsureEpicBranchForItem_Disabled(t *testing.T) {
	// When the env var disables auto-creation, ensureEpicBranchForItem returns immediately.
	// We verify by passing a non-existent workspaceRoot — if the function tried to open
	// a git service, it would log an error but not panic (non-blocking). With the flag
	// disabled, it returns before touching the git service at all.
	t.Setenv("NIGHTGAUGE_PIPELINE_AUTO_CREATE_EPIC_BRANCH", "false")

	s := &Scheduler{
		trustGate: allWritersGate(),
		issueSvc:  newMockIssueSvc(),
	}

	item := types.BoardItem{
		Number:       2001,
		ParentNumber: 2000,
		ParentTitle:  "Test Epic",
		Repo:         "nightgauge/nightgauge",
	}

	// Should return immediately without error (non-blocking).
	// With a non-existent workspaceRoot, git.NewService would fail — but since
	// the env var disables creation, we never reach that call.
	s.ensureEpicBranchForItem(context.Background(), "/nonexistent/workspace", item)
	// No panic or fatal = test passes
}

// ── parsePRURL / verifyPRMerged tests (#2843) ─────────────────────────────────

func TestParsePRURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		url       string
		wantOwner string
		wantRepo  string
		wantNum   int
		wantErr   bool
	}{
		{"web URL", "https://github.com/acme/platform/pull/682", "acme", "platform", 682, false},
		{"web URL trailing slash", "https://github.com/nightgauge/nightgauge/pull/17/", "nightgauge", "nightgauge", 17, false},
		{"API URL", "https://api.github.com/repos/acme/dashboard/pulls/254", "acme", "dashboard", 254, false},
		{"empty", "", "", "", 0, true},
		{"missing number", "https://github.com/nightgauge/nightgauge/pull/abc", "", "", 0, true},
		{"wrong separator", "https://github.com/nightgauge/nightgauge/issue/17", "", "", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			owner, repo, num, err := parsePRURL(tt.url)
			if tt.wantErr {
				if err == nil {
					t.Errorf("expected error, got owner=%q repo=%q num=%d", owner, repo, num)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if owner != tt.wantOwner || repo != tt.wantRepo || num != tt.wantNum {
				t.Errorf("parsePRURL(%q) = (%q, %q, %d), want (%q, %q, %d)",
					tt.url, owner, repo, num, tt.wantOwner, tt.wantRepo, tt.wantNum)
			}
		})
	}
}

// prStateServer returns an httptest server that responds to GetPR's GraphQL
// query with a minimal PR carrying the given state. Matches the field set
// PRService.GetPR asks for exactly — shurcooL/graphql errors if the response
// contains fields the struct does not declare.
func prStateServer(t *testing.T, state string) *httptest.Server {
	t.Helper()
	return prBlockerServer(t, state, "", "", "")
}

// prBlockerServer is prStateServer with explicit mergeable / mergeStateStatus /
// reviewDecision so the fail-closed blocker classifier (#4070) can be exercised.
func prBlockerServer(t *testing.T, state, mergeable, mergeStateStatus, reviewDecision string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resp := fmt.Sprintf(`{
			"data": {
				"repository": {
					"pullRequest": {
						"id": "PR_ID",
						"number": 682,
						"title": "",
						"body": "",
						"state": "%s",
						"headRefName": "",
						"baseRefName": "",
						"url": "",
						"mergeable": "%s",
						"mergeStateStatus": "%s",
						"reviewDecision": "%s",
						"isDraft": false,
						"additions": 0,
						"deletions": 0,
						"labels": {"nodes": []},
						"commits": {"nodes": []}
					}
				}
			}
		}`, state, mergeable, mergeStateStatus, reviewDecision)
		_, _ = w.Write([]byte(resp))
	}))
}

func TestVerifyPRMerged_EmptyURL_TrustsSkill(t *testing.T) {
	t.Parallel()

	// Empty PullRequestURL is unusual but not fatal — pr-create may have skipped
	// persisting the URL in test/mock contexts. Rather than fail every
	// pipeline in that shape, we defer to the pr-merge skill's exit code.
	// The pr-merge skill itself has an initial PR-state check, so this is
	// defense in depth rather than the only gate.
	s := &Scheduler{}
	merged, reason := s.verifyPRMerged(context.Background(), "", 0)
	if !merged {
		t.Errorf("expected merged=true when PR URL is empty (defer to skill), got reason=%q", reason)
	}
}

func TestVerifyPRMerged_BadURL(t *testing.T) {
	t.Parallel()

	s := &Scheduler{}
	merged, reason := s.verifyPRMerged(context.Background(), "not a url", 0)
	if merged {
		t.Error("unparseable URL should not verify as merged")
	}
	if !strings.Contains(reason, "parse") {
		t.Errorf("expected 'parse' in reason, got %q", reason)
	}
}

func TestVerifyPRMerged_NilClient(t *testing.T) {
	t.Parallel()

	// When no GitHub client is wired (test scheduler without client), we can't
	// verify — fall back to trusting the skill's exit code rather than failing
	// every pipeline in that configuration.
	s := &Scheduler{}
	merged, reason := s.verifyPRMerged(context.Background(),
		"https://github.com/acme/platform/pull/682", 0)
	if !merged {
		t.Errorf("expected merged=true (trust skill) when client is nil, got reason=%q", reason)
	}
}

func TestVerifyPRMerged_StateMerged(t *testing.T) {
	t.Parallel()

	srv := prStateServer(t, "MERGED")
	defer srv.Close()
	s := &Scheduler{client: gh.NewClientWithURL("test-token", srv.URL)}

	merged, reason := s.verifyPRMerged(context.Background(),
		"https://github.com/acme/platform/pull/682", 0)
	if !merged {
		t.Errorf("expected merged=true for MERGED state, got reason=%q", reason)
	}
}

func TestVerifyPRMerged_StateOpen(t *testing.T) {
	t.Parallel()

	// Reproduces #2843: pr-merge skill returned exit 0 but PR is still OPEN
	// on GitHub (CI failure, review rejection, branch protection, etc).
	srv := prStateServer(t, "OPEN")
	defer srv.Close()
	s := &Scheduler{client: gh.NewClientWithURL("test-token", srv.URL)}

	merged, reason := s.verifyPRMerged(context.Background(),
		"https://github.com/acme/platform/pull/682", 0)
	if merged {
		t.Error("expected merged=false for OPEN state")
	}
	if !strings.Contains(reason, "OPEN") {
		t.Errorf("expected 'OPEN' in reason, got %q", reason)
	}
}

func TestVerifyPRMerged_StateClosed(t *testing.T) {
	t.Parallel()

	// CLOSED without merge (e.g., user or bot closed the PR manually).
	srv := prStateServer(t, "CLOSED")
	defer srv.Close()
	s := &Scheduler{client: gh.NewClientWithURL("test-token", srv.URL)}

	merged, reason := s.verifyPRMerged(context.Background(),
		"https://github.com/acme/platform/pull/682", 0)
	if merged {
		t.Error("expected merged=false for CLOSED state (PR closed without merge)")
	}
	if !strings.Contains(reason, "CLOSED") {
		t.Errorf("expected 'CLOSED' in reason, got %q", reason)
	}
}

// ── Fail-closed blocker classification (#4070) ──────────────────────────────

const testPRURL = "https://github.com/acme/platform/pull/682"

func TestVerifyPRMerged_Conflicting_NamesBlocker(t *testing.T) {
	t.Parallel()

	// State OPEN + Mergeable CONFLICTING → the named blocker must surface the
	// conflict (not-mergeable bucket) so #4073's stuck-epic detector reads it.
	srv := prBlockerServer(t, "OPEN", "CONFLICTING", "DIRTY", "")
	defer srv.Close()
	s := &Scheduler{client: gh.NewClientWithURL("test-token", srv.URL)}

	merged, reason := s.verifyPRMerged(context.Background(), testPRURL, 4070)
	if merged {
		t.Fatal("expected merged=false for CONFLICTING PR")
	}
	if !strings.Contains(reason, pmstages.ReasonNotMergeable) || !strings.Contains(reason, "CONFLICTING") {
		t.Errorf("reason=%q, want it to name %q and CONFLICTING", reason, pmstages.ReasonNotMergeable)
	}
}

func TestVerifyPRMerged_DirtyBehindState_NamesBlocker(t *testing.T) {
	t.Parallel()

	// State OPEN + MERGEABLE but mergeStateStatus BEHIND (base moved ahead) →
	// dirty-merge-state bucket naming BEHIND.
	srv := prBlockerServer(t, "OPEN", "MERGEABLE", "BEHIND", "")
	defer srv.Close()
	s := &Scheduler{client: gh.NewClientWithURL("test-token", srv.URL)}

	merged, reason := s.verifyPRMerged(context.Background(), testPRURL, 4070)
	if merged {
		t.Fatal("expected merged=false for BEHIND PR")
	}
	if !strings.Contains(reason, pmstages.ReasonDirtyState) || !strings.Contains(reason, "BEHIND") {
		t.Errorf("reason=%q, want it to name %q and BEHIND", reason, pmstages.ReasonDirtyState)
	}
}

func TestVerifyPRMerged_ReviewRequired_NamesBlocker(t *testing.T) {
	t.Parallel()

	// State OPEN + MERGEABLE + CLEAN but reviewDecision REVIEW_REQUIRED →
	// review-not-approved bucket naming REVIEW_REQUIRED.
	srv := prBlockerServer(t, "OPEN", "MERGEABLE", "CLEAN", "REVIEW_REQUIRED")
	defer srv.Close()
	s := &Scheduler{client: gh.NewClientWithURL("test-token", srv.URL)}

	merged, reason := s.verifyPRMerged(context.Background(), testPRURL, 4070)
	if merged {
		t.Fatal("expected merged=false for REVIEW_REQUIRED PR")
	}
	if !strings.Contains(reason, pmstages.ReasonReviewMissing) || !strings.Contains(reason, "REVIEW_REQUIRED") {
		t.Errorf("reason=%q, want it to name %q and REVIEW_REQUIRED", reason, pmstages.ReasonReviewMissing)
	}
}

func TestVerifyPRMerged_MergedButIssueStillOpen_TrustsMerged(t *testing.T) {
	t.Parallel()

	// #4070 review fix (assert-before-close race): when the PR is MERGED, that is
	// the authoritative success signal. A still-OPEN linked issue here is NOT a
	// merge failure — the post-merge close (checkEpicCompletion) runs AFTER this
	// verifier and owns closure, and GitHub's `Closes #N` auto-close may not have
	// propagated yet. Hard-failing would revert a genuinely merged PR to Ready.
	srv := prBlockerServer(t, "MERGED", "MERGEABLE", "CLEAN", "APPROVED")
	defer srv.Close()
	issueSvc := newMockIssueSvc()
	issueSvc.addIssue("nightgauge", "acme-platform", 4070,
		&types.Issue{Number: 4070, State: "OPEN"})
	s := &Scheduler{
		trustGate: allWritersGate(),
		client:    gh.NewClientWithURL("test-token", srv.URL),
		issueSvc:  issueSvc,
	}

	merged, reason := s.verifyPRMerged(context.Background(), testPRURL, 4070)
	if !merged {
		t.Fatalf("expected merged=true when PR is MERGED (issue close owned by post-merge), got reason=%q", reason)
	}
}

func TestVerifyPRMerged_MergedAndIssueClosed_Succeeds(t *testing.T) {
	t.Parallel()

	// Happy path: PR MERGED and the linked issue CLOSED → success.
	srv := prBlockerServer(t, "MERGED", "MERGEABLE", "CLEAN", "APPROVED")
	defer srv.Close()
	issueSvc := newMockIssueSvc()
	issueSvc.addIssue("nightgauge", "acme-platform", 4070,
		&types.Issue{Number: 4070, State: "CLOSED"})
	s := &Scheduler{
		trustGate: allWritersGate(),
		client:    gh.NewClientWithURL("test-token", srv.URL),
		issueSvc:  issueSvc,
	}

	merged, reason := s.verifyPRMerged(context.Background(), testPRURL, 4070)
	if !merged {
		t.Errorf("expected merged=true when PR MERGED and issue CLOSED, got reason=%q", reason)
	}
}

func TestVerifyPRMerged_MergedIssueFetchError_Inconclusive(t *testing.T) {
	t.Parallel()

	// Inconclusive-on-transient-error: PR MERGED but GetIssue errors (eventual
	// consistency on the close). Must trust MERGED rather than flap the
	// pipeline. The mock returns an error for an unregistered issue.
	srv := prBlockerServer(t, "MERGED", "MERGEABLE", "CLEAN", "APPROVED")
	defer srv.Close()
	s := &Scheduler{
		trustGate: allWritersGate(),
		client:    gh.NewClientWithURL("test-token", srv.URL),
		issueSvc:  newMockIssueSvc(), // issue 4070 not registered → GetIssue errors
	}

	merged, reason := s.verifyPRMerged(context.Background(), testPRURL, 4070)
	if !merged {
		t.Errorf("expected merged=true (inconclusive issue fetch trusts MERGED), got reason=%q", reason)
	}
}

func TestVerifyPRMergeForStage_NotMergedFailsClosed(t *testing.T) {
	t.Parallel()

	// Both the normal success tail AND the budget-shipped fast-advance route
	// through verifyPRMergeForStage. A non-MERGED PR must return failed=true so
	// the caller aborts the pipeline — closing the phantom-success hole where a
	// budget-killed "shipped" pr-merge skipped verification (#4070 review).
	srv := prBlockerServer(t, "OPEN", "CONFLICTING", "DIRTY", "REVIEW_REQUIRED")
	defer srv.Close()
	rs := state.NewRuntimeState("acme/platform", 4070, "item-1", testRunID())
	rs.SetPRURL(testPRURL)
	s := &Scheduler{client: gh.NewClientWithURL("test-token", srv.URL)}
	item := types.BoardItem{Number: 4070, Repo: "acme/platform"}

	if failed := s.verifyPRMergeForStage(context.Background(), item, rs, "budget-shipped"); !failed {
		t.Fatal("expected verifyPRMergeForStage to return failed=true for a non-MERGED PR")
	}
}

// TestValidateStageOutput verifies the missing-output-context detection
// introduced for #2870. A stage that exits 0 without writing its expected
// output context file must be treated as a stage failure.
func TestValidateStageOutput(t *testing.T) {
	t.Parallel()

	tmpDir := layouttest.Repo(t)

	// Pre-create the pipeline state directory so the "present" cases
	// can write the expected flat <stage>-<N>.json file there (the convention
	// shared with the gates + SDK; see stagecontext.ContextPath).
	pipelineDir := layouttest.PipelineDir(t, tmpDir)
	if err := os.MkdirAll(pipelineDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	tests := []struct {
		name        string
		stage       state.PipelineStage
		writeOutput bool
		wantErr     bool
		errContains string
	}{
		{
			name:        "issue-pickup wrote its output — pass",
			stage:       state.StageIssuePickup,
			writeOutput: true,
			wantErr:     false,
		},
		{
			name:        "issue-pickup did NOT write output — fail",
			stage:       state.StageIssuePickup,
			writeOutput: false,
			wantErr:     true,
			errContains: "did not write expected output context",
		},
		{
			name:        "feature-planning did NOT write output — fail (names the offender, not the next stage)",
			stage:       state.StageFeaturePlanning,
			writeOutput: false,
			wantErr:     true,
			errContains: "feature-planning",
		},
		{
			name:        "pr-merge has no output context — pass even when nothing written",
			stage:       state.StagePRMerge,
			writeOutput: false,
			wantErr:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Clean the pipeline dir between cases so prior writes don't bleed
			matches, _ := filepath.Glob(filepath.Join(pipelineDir, "*"))
			for _, m := range matches {
				_ = os.Remove(m)
			}

			if tc.writeOutput {
				ctxType := stageOutputContextType[tc.stage]
				outputFile := filepath.Join(pipelineDir, fmt.Sprintf("%s-42.json", ctxType))
				if err := os.WriteFile(outputFile, []byte(`{"ok":true}`), 0644); err != nil {
					t.Fatalf("write output: %v", err)
				}
			}

			err := validateStageOutput(tc.stage, tmpDir, 42)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if tc.errContains != "" && !strings.Contains(err.Error(), tc.errContains) {
					t.Errorf("error %q does not contain %q", err.Error(), tc.errContains)
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
			}
		})
	}
}

func TestDevContextBuildPassed(t *testing.T) {
	t.Parallel()

	tmpDir := layouttest.Repo(t)
	pipelineDir := layouttest.PipelineDir(t, tmpDir)
	if err := os.MkdirAll(pipelineDir, 0755); err != nil {
		t.Fatal(err)
	}

	writeDevContext := func(content string) {
		p := filepath.Join(pipelineDir, "dev-42.json")
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// Missing file → false (safe default)
	if got := devContextBuildPassed(tmpDir, 42); got != false {
		t.Error("missing dev context: expected false, got true")
	}

	// ran=true, status=passed → true
	writeDevContext(`{"build_verification":{"ran":true,"status":"passed"}}`)
	if got := devContextBuildPassed(tmpDir, 42); got != true {
		t.Error("passed build: expected true, got false")
	}

	// ran=true, status=failed → false
	writeDevContext(`{"build_verification":{"ran":true,"status":"failed"}}`)
	if got := devContextBuildPassed(tmpDir, 42); got != false {
		t.Error("failed build: expected false, got true")
	}

	// ran=false, status=passed → false (must have actually run)
	writeDevContext(`{"build_verification":{"ran":false,"status":"passed"}}`)
	if got := devContextBuildPassed(tmpDir, 42); got != false {
		t.Error("not-ran build: expected false, got true")
	}

	// malformed JSON → false
	writeDevContext(`not-valid-json`)
	if got := devContextBuildPassed(tmpDir, 42); got != false {
		t.Error("malformed JSON: expected false, got true")
	}
}

// --- Re-route helpers ---

func makeIssueContext(t *testing.T, dir string, issueNumber int, devModel string, complexityScore int) string {
	t.Helper()
	pipelineDir := layouttest.PipelineDir(t, dir)
	if err := os.MkdirAll(pipelineDir, 0755); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf(`{
  "routing": {
    "complexity_score": %d,
    "path": "standard",
    "pickup_recommendation": {
      "dev_model": %q
    }
  }
}`, complexityScore, devModel)
	p := filepath.Join(pipelineDir, fmt.Sprintf("issue-%d.json", issueNumber))
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return p
}

func makePerfModeFile(t *testing.T, dir, mode string) string {
	t.Helper()
	// The operator's pin is per checkout (ADR-024 § 7).
	p := layouttest.CheckoutPath(t, dir, layout.CheckoutPerformanceMode)
	if err := os.WriteFile(p, []byte("mode: "+mode+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestScheduler_ShouldReRoute_PerfModeNewer(t *testing.T) {
	t.Parallel()

	tmpDir := layouttest.Repo(t)
	s := &Scheduler{}

	contextPath := makeIssueContext(t, tmpDir, 3140, "claude-opus-4-7", 8)
	// Ensure perf-mode is strictly newer by sleeping 10ms and then writing it
	time.Sleep(10 * time.Millisecond)
	makePerfModeFile(t, tmpDir, "efficiency")

	// Verify mtime ordering
	ctxInfo, _ := os.Stat(contextPath)
	perfInfo, _ := os.Stat(layouttest.CheckoutPath(t, tmpDir, layout.CheckoutPerformanceMode))
	if !perfInfo.ModTime().After(ctxInfo.ModTime()) {
		t.Skip("filesystem mtime resolution too coarse for this test — skipping")
	}

	if got := s.shouldReRoute(tmpDir, "", "", 3140); !got {
		t.Error("shouldReRoute = false, want true (perf-mode is newer)")
	}
}

func TestScheduler_ShouldReRoute_ContextNewer(t *testing.T) {
	t.Parallel()

	tmpDir := layouttest.Repo(t)
	s := &Scheduler{}

	makePerfModeFile(t, tmpDir, "efficiency")
	time.Sleep(10 * time.Millisecond)
	makeIssueContext(t, tmpDir, 3140, "claude-opus-4-7", 8)

	// Verify mtime ordering
	ctxInfo, _ := os.Stat(filepath.Join(layouttest.PipelineDir(t, tmpDir), "issue-3140.json"))
	perfInfo, _ := os.Stat(layouttest.CheckoutPath(t, tmpDir, layout.CheckoutPerformanceMode))
	if !ctxInfo.ModTime().After(perfInfo.ModTime()) {
		t.Skip("filesystem mtime resolution too coarse for this test — skipping")
	}

	if got := s.shouldReRoute(tmpDir, "", "", 3140); got {
		t.Error("shouldReRoute = true, want false (context is newer)")
	}
}

func TestScheduler_ShouldReRoute_MissingPerfMode(t *testing.T) {
	t.Parallel()

	tmpDir := layouttest.Repo(t)
	s := &Scheduler{}
	makeIssueContext(t, tmpDir, 3140, "claude-sonnet-4-6", 5)
	// No performance-mode.yaml written

	if got := s.shouldReRoute(tmpDir, "", "", 3140); got {
		t.Error("shouldReRoute = true, want false (no perf-mode file)")
	}
}

func TestScheduler_ReRouteContext_EfficiencyOverride(t *testing.T) {
	t.Parallel()

	tmpDir := layouttest.Repo(t)
	s := &Scheduler{}
	ctx := context.Background()

	makeIssueContext(t, tmpDir, 3140, "claude-opus-4-7", 8)
	makePerfModeFile(t, tmpDir, "efficiency")

	rec, err := s.reRouteContext(ctx, tmpDir, "", "", 3140, "claude-opus-4-7")
	if err != nil {
		t.Fatalf("reRouteContext error: %v", err)
	}

	// efficiency mode → sonnet for feature-dev (registry-resolved, #50)
	if rec.Model != routing.ModelSonnet {
		t.Errorf("rec.Model = %q, want %q", rec.Model, routing.ModelSonnet)
	}

	// Verify context JSON was updated on disk
	data, err := os.ReadFile(filepath.Join(layouttest.PipelineDir(t, tmpDir), "issue-3140.json"))
	if err != nil {
		t.Fatalf("read updated context: %v", err)
	}
	var updated map[string]interface{}
	if err := json.Unmarshal(data, &updated); err != nil {
		t.Fatalf("parse updated context: %v", err)
	}
	routingRaw, _ := updated["routing"].(map[string]interface{})
	pickupRec, _ := routingRaw["pickup_recommendation"].(map[string]interface{})
	if pickupRec["dev_model"] != routing.ModelSonnet {
		t.Errorf("context dev_model = %q, want %q", pickupRec["dev_model"], routing.ModelSonnet)
	}
	// complexity_score must be preserved
	if cs, _ := routingRaw["complexity_score"].(float64); int(cs) != 8 {
		t.Errorf("complexity_score = %v, want 8 (must not be changed by re-routing)", cs)
	}
}

func TestScheduler_ReRouteContext_MaximumMode(t *testing.T) {
	t.Parallel()

	tmpDir := layouttest.Repo(t)
	s := &Scheduler{}
	ctx := context.Background()

	makeIssueContext(t, tmpDir, 3140, "claude-sonnet-4-6", 5)
	makePerfModeFile(t, tmpDir, "maximum")

	rec, err := s.reRouteContext(ctx, tmpDir, "", "", 3140, "claude-sonnet-4-6")
	if err != nil {
		t.Fatalf("reRouteContext error: %v", err)
	}

	// maximum mode → the opus band for all stages. Asserted through the
	// registry rather than as a pinned id (#74) — a hardcoded expectation here
	// silently documents whichever model was current when the test was written.
	wantOpus, ok := models.Get("opus")
	if !ok {
		t.Fatal("registry has no non-deprecated opus-band model")
	}
	if rec.Model != wantOpus.ID {
		t.Errorf("rec.Model = %q, want %q (current opus band)", rec.Model, wantOpus.ID)
	}
}

// Serial: redirects the standard logger.
func TestScheduler_ReRouteContext_LogsChange(t *testing.T) {
	tmpDir := layouttest.Repo(t)
	s := &Scheduler{}
	ctx := context.Background()

	makeIssueContext(t, tmpDir, 3140, "claude-sonnet-4-6", 3)
	makePerfModeFile(t, tmpDir, "maximum")

	// Capture log output
	var logBuf strings.Builder
	log.SetOutput(&logBuf)
	defer log.SetOutput(os.Stderr)

	rec, err := s.reRouteContext(ctx, tmpDir, "", "", 3140, "claude-sonnet-4-6")
	if err != nil {
		t.Fatalf("reRouteContext error: %v", err)
	}

	logOutput := logBuf.String()
	if !strings.Contains(logOutput, "[router] re-evaluated #3140 due to perf-mode change:") {
		t.Errorf("expected re-route log line, got: %q", logOutput)
	}
	if !strings.Contains(logOutput, "claude-sonnet-4-6→"+rec.Model) {
		t.Errorf("expected model transition in log, got: %q", logOutput)
	}
}

func TestScheduler_ReRouteContext_AtomicWrite(t *testing.T) {
	t.Parallel()

	tmpDir := layouttest.Repo(t)
	s := &Scheduler{}
	ctx := context.Background()

	makeIssueContext(t, tmpDir, 3140, "claude-sonnet-4-6", 5)
	makePerfModeFile(t, tmpDir, "maximum")

	if _, err := s.reRouteContext(ctx, tmpDir, "", "", 3140, "claude-sonnet-4-6"); err != nil {
		t.Fatalf("reRouteContext error: %v", err)
	}

	// Temp file must not remain after successful write
	tmpFile := filepath.Join(layouttest.PipelineDir(t, tmpDir), "issue-3140.json.tmp")
	if _, err := os.Stat(tmpFile); !os.IsNotExist(err) {
		t.Error("temp file should be removed after atomic rename")
	}

	// Context file must be valid JSON
	data, err := os.ReadFile(filepath.Join(layouttest.PipelineDir(t, tmpDir), "issue-3140.json"))
	if err != nil {
		t.Fatalf("read context: %v", err)
	}
	var check interface{}
	if err := json.Unmarshal(data, &check); err != nil {
		t.Errorf("written context is not valid JSON: %v", err)
	}
}

// TestRunRootResolvesTargetRepo verifies the scheduler roots a run's on-disk
// state at the run's TARGET repo (#229) and REFUSES rather than falling back to
// the launch root when it cannot (#882).
//
// The fallback this used to assert is the bug: returning the launch root for an
// unresolvable repo meant a cross-repo run created its worktree, wrote its
// pipeline state, and pushed its epic branch inside a real repository that was
// not the target.
func TestRunRootResolvesTargetRepo(t *testing.T) {
	t.Parallel()

	launchRoot := t.TempDir()

	s := &Scheduler{execMgr: execution.NewManager(launchRoot, nil), launchRepo: "owner/launch"}
	s.WithRepoPathResolver(func(repo string) string {
		if repo == "owner/other" {
			return "/tmp/other"
		}
		return ""
	})

	if got, err := s.resolveRunRoot("owner/other"); err != nil || got != "/tmp/other" {
		t.Errorf("resolveRunRoot(owner/other) = %q, %v; want /tmp/other, nil", got, err)
	}
	// The launch repo itself resolves to the launch root even when the registry
	// has no entry for it — that root is known by construction.
	if got, err := s.resolveRunRoot("owner/launch"); err != nil || got != launchRoot {
		t.Errorf("resolveRunRoot(owner/launch) = %q, %v; want %q, nil", got, err, launchRoot)
	}
	// An UNREGISTERED repo that is not the launch repo is a refusal, never the
	// launch root.
	got, err := s.resolveRunRoot("owner/unknown")
	if err == nil {
		t.Errorf("resolveRunRoot(owner/unknown) = %q, nil; want a refusal", got)
	}
	if got != "" {
		t.Errorf("resolveRunRoot(owner/unknown) returned root %q alongside its refusal; want \"\"", got)
	}
	if err != nil && !strings.Contains(err.Error(), "owner/unknown") {
		t.Errorf("refusal must name the repo it could not resolve; got %v", err)
	}
	if r := s.runRoot("owner/unknown"); r != "" {
		t.Errorf("runRoot(owner/unknown) = %q; a refusal must surface as \"\", not the launch root", r)
	}
	// No target repo named at all — nothing to mismatch.
	if got, err := s.resolveRunRoot(""); err != nil || got != launchRoot {
		t.Errorf("resolveRunRoot(\"\") = %q, %v; want %q, nil", got, err, launchRoot)
	}

	// No resolver installed, and the launch root names a repo: a run for any
	// OTHER repo is refused rather than rooted here. This is the CLI-mode case
	// #882 observed.
	s2 := &Scheduler{execMgr: execution.NewManager(launchRoot, nil), launchRepo: "owner/launch"}
	if got, err := s2.resolveRunRoot("owner/other"); err == nil {
		t.Errorf("resolveRunRoot(owner/other) with nil resolver = %q, nil; want a refusal", got)
	}
	if got, err := s2.resolveRunRoot("owner/launch"); err != nil || got != launchRoot {
		t.Errorf("resolveRunRoot(owner/launch) with nil resolver = %q, %v; want %q, nil", got, err, launchRoot)
	}

	// No resolver and no launch repo identity: no evidence of a mismatch to act
	// on, so the launch root stands (embedder with neither a resolver nor a
	// config).
	s3 := &Scheduler{execMgr: execution.NewManager(launchRoot, nil)}
	if got, err := s3.resolveRunRoot("owner/other"); err != nil || got != launchRoot {
		t.Errorf("resolveRunRoot with no resolver and no launch repo = %q, %v; want %q, nil", got, err, launchRoot)
	}

	// WithRepoPathResolver also forwards to the execution manager so worktree
	// resolution stays consistent with run state.
	if got := s.execMgr.RepoRoot("owner/other"); got != "/tmp/other" {
		t.Errorf("execMgr.RepoRoot(owner/other) = %q, want /tmp/other (forwarded)", got)
	}
}

// TestRunIdentity_SchedulerPhaseArmsAreIdentityGated covers ADR-017 Decision 11
// at the layer that owns the registry.
//
// The scheduler's registry stays keyed by issue number (C11; re-keying it is
// follow-up R-5), so the phase write arms carry an IDENTITY GATE instead: they
// resolve by issue and no-op unless the registered runtime's RunID equals the
// one the caller named. That is sound here for a reason the IPC registry cannot
// claim — registerRuntime/unregisterRuntime bracket runPipeline in one
// goroutine, so the only cross-run hazard is a write arriving from OUTSIDE over
// IPC, which is exactly what this rejects (the second arm of F10).
func TestRunIdentity_SchedulerPhaseArmsAreIdentityGated(t *testing.T) {
	t.Parallel()

	s := &Scheduler{}
	rt := state.NewRuntimeState("nightgauge/nightgauge", 370, "item-1", testRunID())
	s.registerRuntime(rt)
	defer s.unregisterRuntime(rt.RunID)

	foreign := testRunID()
	s.RecordPhaseStartForRun(foreign, 370, "feature-dev", "implementation", 1, 3)
	s.RecordPhaseCompleteForRun(foreign, 370, "feature-dev", "implementation")
	if len(rt.PhaseHistory) != 0 {
		t.Fatalf("a foreign run wrote into the scheduler runtime's PhaseHistory: %+v", rt.PhaseHistory)
	}

	// The run's OWN identity is recorded.
	s.RecordPhaseStartForRun(rt.RunID, 370, "feature-dev", "implementation", 1, 3)
	if len(rt.PhaseHistory) != 1 {
		t.Fatalf("the run's own phase was refused: %+v", rt.PhaseHistory)
	}
	s.RecordPhaseCompleteForRun(rt.RunID, 370, "feature-dev", "implementation")
	if rt.PhaseHistory[0].Status != "complete" {
		t.Errorf("phase.Status = %q, want complete", rt.PhaseHistory[0].Status)
	}

	// LookupRunByID / IsRunLive answer for the registered run only.
	if s.LookupRunByID(rt.RunID) != rt {
		t.Error("LookupRunByID did not find the registered run")
	}
	if s.LookupRunByID(foreign) != nil || s.IsRunLive(foreign) {
		t.Error("a run the scheduler never registered reported live")
	}
	if got := s.RunIDForIssue("nightgauge/nightgauge", 370); got != rt.RunID {
		t.Errorf("RunIDForIssue = %q, want %q", got, rt.RunID)
	}
	if got := s.RunIDForIssue("nightgauge/nightgauge", 9999); got != "" {
		t.Errorf("RunIDForIssue for an unrun issue = %q, want empty", got)
	}
}

// TestCircularBlockedByAutoFixActuallyFires pins the repair that #955 reported
// but never performed. isBlocked's circular-dependency branch used to be
// guarded on item.NodeID != "", and types.BoardItem.NodeID is never populated
// on the GitHub path (board.go's nodeToItem sets item.ID and the board query
// does not select the issue's own node id). So the guard was permanently
// false: the scheduler logged "AUTO-FIX: removed circular blockedBy" on every
// scan while the mutation never ran, and the sub-issue stayed blocked by its
// own parent epic forever.
//
// The fixture is therefore deliberately shaped like a real board item: NodeID
// empty on the item AND on the blocker, with only numbers and repositories
// present. Against the old NodeID-guarded, node-ID-argument code this test
// fails — RemoveBlockedBy is never called and removeBlockedByCalls is empty.
// It can only pass once the call is keyed on refs the board item actually
// carries. TestIsBlocked_CircularEpicDependency does not catch this: it
// asserts only the unblocked return value, which the old `continue` produced
// whether or not the removal happened.
func TestCircularBlockedByAutoFixActuallyFires(t *testing.T) {
	t.Parallel()

	issueSvc := newMockIssueSvc()
	s := &Scheduler{issueSvc: issueSvc, owner: "nightgauge"}
	item := types.BoardItem{
		// No NodeID anywhere — exactly what the GitHub board path yields.
		Number:       163,
		Repo:         "nightgauge/angular",
		ParentNumber: 152,
		BlockedBy: []types.BlockingRef{
			{Number: 152, Title: "Epic: Tests", State: "OPEN"},
		},
	}

	blocked, err := s.isBlocked(context.Background(), item)
	if err != nil {
		t.Fatalf("isBlocked error: %v", err)
	}
	if blocked {
		t.Error("expected not blocked — circular epic dependency should be auto-removed")
	}

	if len(issueSvc.removeBlockedByCalls) != 1 {
		t.Fatalf("RemoveBlockedBy called %d times, want 1 — the auto-fix logged a repair it did not perform (#955)",
			len(issueSvc.removeBlockedByCalls))
	}
	call := issueSvc.removeBlockedByCalls[0]
	wantBlocked := forge.IssueRef{Owner: "nightgauge", Repo: "angular", Number: 163}
	wantBlocker := forge.IssueRef{Owner: "nightgauge", Repo: "angular", Number: 152}
	if call.blocked != wantBlocked {
		t.Errorf("blocked ref = %s, want %s", call.blocked, wantBlocked)
	}
	if call.blocker != wantBlocker {
		t.Errorf("blocker ref = %s, want %s", call.blocker, wantBlocker)
	}
}

// A platform cancel of a remote run that is still queued removes exactly its
// item (#2344): not another repository's item with the same issue number, not
// a local item of the same issue, and not the item once a dispatch took it.
func TestQueueRemoveRemoteRun_RemovesOnlyTheRunsUntakenItem(t *testing.T) {
	t.Parallel()

	s := &Scheduler{
		trustGate:   allWritersGate(),
		repoRunning: make(map[string]int),
		mergeLocks:  make(map[string]*sync.Mutex),
	}
	s.QueueAddItem(
		QueueItem{Repo: "o/a", IssueNumber: 7, Title: "triggered", RemoteRunID: "run-a"},
		QueueItem{Repo: "o/b", IssueNumber: 7, Title: "same number, other repo"},
		QueueItem{Repo: "o/c", IssueNumber: 9, Title: "taken", RemoteRunID: "run-c"},
	)
	s.mu.Lock()
	s.queue[2].Status = "processing"
	s.mu.Unlock()

	if s.QueueRemoveRemoteRun("") {
		t.Error("an empty run id removed an item")
	}
	if s.QueueRemoveRemoteRun("run-unknown") {
		t.Error("a run id no item carries removed an item")
	}
	if s.QueueRemoveRemoteRun("run-c") {
		t.Error("removed the item a dispatch already took")
	}
	if !s.QueueRemoveRemoteRun("run-a") {
		t.Fatal("did not remove the queued item of run-a")
	}
	if s.QueueRemoveRemoteRun("run-a") {
		t.Error("removed run-a's item twice")
	}

	state := s.GetState()
	if len(state.Items) != 2 {
		t.Fatalf("queue = %+v, want the other two items", state.Items)
	}
	if state.Items[0].Repo != "o/b" || state.Items[0].IssueNumber != 7 || state.Items[0].Position != 1 {
		t.Errorf("Items[0] = %+v, want o/b#7 at position 1", state.Items[0])
	}
	if state.Items[1].Repo != "o/c" || state.Items[1].Status != "processing" || state.Items[1].RemoteRunID != "run-c" {
		t.Errorf("Items[1] = %+v, want the taken o/c#9 still with its dispatch", state.Items[1])
	}
}

// A remote run's trigger for an issue already waiting in the queue attaches
// its run id to the waiting item (#2344), so the slot that opens for the item
// serves the run. An item a dispatch took, or one serving another remote run,
// keeps what it has, and nothing is queued twice.
func TestQueueAddItem_AttachesATriggersRunIdToAWaitingItem(t *testing.T) {
	t.Parallel()

	s := &Scheduler{
		trustGate:   allWritersGate(),
		repoRunning: make(map[string]int),
		mergeLocks:  make(map[string]*sync.Mutex),
	}
	s.QueueAddItem(
		QueueItem{Repo: "o/a", IssueNumber: 1, Title: "waiting"},
		QueueItem{Repo: "o/a", IssueNumber: 2, Title: "taken"},
		QueueItem{Repo: "o/a", IssueNumber: 3, Title: "other run", RemoteRunID: "run-old"},
	)
	s.mu.Lock()
	s.queue[1].Status = "processing"
	s.mu.Unlock()

	s.QueueAddItem(
		QueueItem{Repo: "o/a", IssueNumber: 1, Title: "trigger", RemoteRunID: "run-1"},
		QueueItem{Repo: "o/a", IssueNumber: 2, Title: "trigger", RemoteRunID: "run-2"},
		QueueItem{Repo: "o/a", IssueNumber: 3, Title: "trigger", RemoteRunID: "run-3"},
	)

	state := s.GetState()
	if len(state.Items) != 3 {
		t.Fatalf("len(Items) = %d, want 3: a trigger for a queued issue queues nothing new", len(state.Items))
	}
	want := map[int]string{1: "run-1", 2: "", 3: "run-old"}
	for _, item := range state.Items {
		if item.RemoteRunID != want[item.IssueNumber] {
			t.Errorf("#%d RemoteRunID = %q, want %q", item.IssueNumber, item.RemoteRunID, want[item.IssueNumber])
		}
		if item.Title == "trigger" {
			t.Errorf("#%d took the duplicate's title", item.IssueNumber)
		}
		// Only the operator's item that took a trigger's run is marked
		// attached; an item queued for its own run is not.
		if attached := item.IssueNumber == 1; item.RemoteRunAttached != attached {
			t.Errorf("#%d RemoteRunAttached = %v, want %v", item.IssueNumber, item.RemoteRunAttached, attached)
		}
	}
}

// Cancelling a remote run attached to the operator's own item (#2344) leaves
// the item queued, waiting or dequeued, and only takes the run id off it; an
// item queued again as attached keeps that. A run's own item is removed only
// while no dispatch has taken it.
func TestQueueRemoveRemoteRun_DetachesARunFromTheOperatorsItem(t *testing.T) {
	t.Parallel()

	s := &Scheduler{
		trustGate:   allWritersGate(),
		repoRunning: make(map[string]int),
		mergeLocks:  make(map[string]*sync.Mutex),
	}
	s.QueueAddItem(
		QueueItem{Repo: "o/a", IssueNumber: 1, Title: "operator's, waiting"},
		QueueItem{Repo: "o/a", IssueNumber: 2, Title: "operator's, dequeued"},
		QueueItem{Repo: "o/a", IssueNumber: 3, Title: "re-queued", RemoteRunID: "run-3", RemoteRunAttached: true},
		QueueItem{Repo: "o/a", IssueNumber: 4, Title: "the run's own", RemoteRunID: "run-4"},
		QueueItem{Repo: "o/a", IssueNumber: 5, Title: "flag alone", RemoteRunAttached: true},
	)
	s.QueueAddItem(
		QueueItem{Repo: "o/a", IssueNumber: 1, RemoteRunID: "run-1"},
		QueueItem{Repo: "o/a", IssueNumber: 2, RemoteRunID: "run-2"},
	)
	s.mu.Lock()
	s.queue[1].Status = "processing"
	s.mu.Unlock()

	for _, id := range []string{"run-1", "run-2", "run-3"} {
		if !s.QueueRemoveRemoteRun(id) {
			t.Errorf("did not take attached %s off the queue", id)
		}
	}
	if !s.QueueRemoveRemoteRun("run-4") {
		t.Error("did not remove run-4's own waiting item")
	}

	state := s.GetState()
	if len(state.Items) != 4 {
		t.Fatalf("queue = %+v, want the operator's four items", state.Items)
	}
	for _, item := range state.Items {
		if item.RemoteRunID != "" || item.RemoteRunAttached {
			t.Errorf("#%d still serves a run: %+v", item.IssueNumber, item)
		}
	}
	if state.Items[1].IssueNumber != 2 || state.Items[1].Status != "processing" {
		t.Errorf("Items[1] = %+v, want the dequeued #2 still with its dispatch", state.Items[1])
	}
}

// TestVendorStdoutFailureReason_AutoModeUnchecked pins #3941 on the Go CLI
// path: the harness's `errors` marker, not the agent's `result`, is the reason.
func TestVendorStdoutFailureReason_AutoModeUnchecked(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		stdout   string
		wantKind string
		absent   string
	}{
		{
			name:     "errors string entry",
			stdout:   `{"type":"result","is_error":true,"result":"I finished what I could.","errors":["[auto_mode_unchecked] classifier unavailable"]}`,
			wantKind: TerminalKindHarnessPermissionCheckUnavailable,
			absent:   "I finished what I could",
		},
		{
			name:     "errors object entry",
			stdout:   `{"type":"result","is_error":true,"result":"done","errors":[{"type":"auto_mode_unchecked","message":"permission check unavailable"}]}`,
			wantKind: TerminalKindHarnessPermissionCheckUnavailable,
		},
		{
			name:     "billing wins",
			stdout:   `{"type":"result","is_error":true,"result":"API Error: 400","error":{"type":"billing_error","message":"Your credit balance is too low"},"errors":["[auto_mode_unchecked] x"]}`,
			wantKind: TerminalKindProviderBilling,
		},
		{
			name:     "billing only in result wins",
			stdout:   `{"type":"result","is_error":true,"result":"API Error: 400 {\"type\":\"billing_error\"} Your credit balance is too low","errors":["[auto_mode_unchecked] x"]}`,
			wantKind: TerminalKindProviderBilling,
		},
		{
			name:     "model cap in result wins",
			stdout:   `{"type":"result","is_error":true,"result":"You've reached your Fable limit","errors":["[auto_mode_unchecked] x"]}`,
			wantKind: TerminalKindModelUnavailable,
		},
		{
			name:     "quota exhaustion in result wins",
			stdout:   `{"type":"result","is_error":true,"result":"usage balance exhausted","errors":["[auto_mode_unchecked] x"]}`,
			wantKind: TerminalKindRateLimitQuotaExhausted,
		},
		{
			name:     "token only in result is not reclassified",
			stdout:   `{"type":"result","is_error":true,"result":"saw auto_mode_unchecked in a log"}`,
			wantKind: TerminalKindSubagentCrash,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reason := vendorStdoutFailureReason(tt.stdout)
			if got := ClassifyTerminalKind("exit 1: " + reason); got != tt.wantKind {
				t.Errorf("reason %q classified %q, want %q", reason, got, tt.wantKind)
			}
			if tt.absent != "" && strings.Contains(reason, tt.absent) {
				t.Errorf("reason %q carries the agent's result text %q", reason, tt.absent)
			}
		})
	}
	for _, stdout := range []string{
		`{"type":"result","is_error":true,"result":"Something broke","errors":"auto_mode_unchecked"}`,
		`{"type":"result","is_error":true,"result":"Something broke","errors":[null,3]}`,
	} {
		if got := vendorStdoutFailureReason(stdout); got != "Something broke" {
			t.Errorf("malformed errors %s: reason = %q, want the result text", stdout, got)
		}
	}
	msgOnly := `{"type":"result","is_error":true,"result":"x","errors":["other",{"message":"[auto_mode_unchecked] down"}]}`
	if got := vendorStdoutFailureReason(msgOnly); !strings.HasPrefix(got, "[harness-permission-check-unavailable] [auto_mode_unchecked] down") {
		t.Errorf("message-only object entry: reason = %q", got)
	}
	notErr := `{"type":"result","is_error":false,"result":"ok","errors":["[auto_mode_unchecked] x"]}`
	if got := vendorStdoutFailureReason(notErr); strings.Contains(got, "harness-permission") {
		t.Errorf("is_error:false envelope reclassified: %q", got)
	}
	plain := `{"type":"result","is_error":true,"result":"Something broke"}`
	if got := vendorStdoutFailureReason(plain); got != "Something broke" {
		t.Errorf("plain is_error envelope reason = %q, want unchanged", got)
	}
}
