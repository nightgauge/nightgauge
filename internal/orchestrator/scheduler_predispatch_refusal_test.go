package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/execution"
	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/platform"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

// refusalCapturingStageRunner succeeds every stage it is asked to run, writes
// the minimal output context the #2870 post-stage check requires, and captures
// both the *state.RuntimeState and each stage's OutputFile path.
//
// Capturing the runtime pointer is the only way a test can inspect the run
// after runPipeline returns — the scheduler unregisters the run from
// activeRuntimes via a defer right after registration (#370 / ADR-017), so a
// post-return lookup by issue number finds nothing. This mirrors
// budgetCapturingStageRunner (the #444 test double); it is kept separate
// because these tests also need the recorded OutputFile path.
type refusalCapturingStageRunner struct {
	mu          sync.Mutex
	runtime     *state.RuntimeState
	calls       map[state.PipelineStage]int
	outputFiles map[state.PipelineStage]string
	models      map[state.PipelineStage]string
}

func newRefusalCapturingStageRunner() *refusalCapturingStageRunner {
	return &refusalCapturingStageRunner{
		calls:       make(map[state.PipelineStage]int),
		outputFiles: make(map[state.PipelineStage]string),
		models:      make(map[state.PipelineStage]string),
	}
}

func (r *refusalCapturingStageRunner) count(stage state.PipelineStage) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[stage]
}

func (r *refusalCapturingStageRunner) outputFile(stage state.PipelineStage) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.outputFiles[stage]
}

func (r *refusalCapturingStageRunner) RunStage(_ context.Context, params StageRunParams) (*StageRunResult, error) {
	r.mu.Lock()
	r.calls[params.Stage]++
	r.outputFiles[params.Stage] = params.OutputFile
	r.models[params.Stage] = params.Model
	if r.runtime == nil {
		r.runtime = params.Runtime
	}
	r.mu.Unlock()

	if params.OutputFile != "" {
		if err := os.MkdirAll(filepath.Dir(params.OutputFile), 0o755); err == nil {
			payload := map[string]any{
				"schema_version":   "1.0",
				"issue_number":     params.IssueNumber,
				"plan_file":        "plan.md",
				"approach":         "test",
				"files_to_create":  []string{},
				"files_to_modify":  []string{},
				"files_to_read":    []string{},
				"validation_steps": []string{},
				"ok":               true,
			}
			data, _ := json.Marshal(payload)
			_ = os.WriteFile(params.OutputFile, data, 0o644)
		}
	}
	return &StageRunResult{ExitCode: 0, InputTokens: 100, OutputTokens: 50}, nil
}

// hookTelemetry is a telemetryService double whose only job is to run onEvent
// for each emitted pipeline event.
//
// It is used purely as a deterministic "between stages" seam: `stage_completed`
// is the one callback the scheduler fires AFTER #2870's post-stage output
// validation and BEFORE the next iteration's prerequisite gate, which is
// exactly the window the scenario needs. The scenario it stands in for is real
// — an upstream stage's context file that is gone by the time the next stage
// asks for it (worktree swept, cross-root state split, external cleanup).
type hookTelemetry struct {
	onEvent func(platform.PipelineEvent)
}

func (h *hookTelemetry) EmitPipelineEvent(_ context.Context, event platform.PipelineEvent) {
	if h.onEvent != nil {
		h.onEvent(event)
	}
}

func (h *hookTelemetry) PushPipelineRun(_ context.Context, _ state.V2RunRecord) {}

func (h *hookTelemetry) SyncQueue(_ context.Context, _ []platform.QueueSyncItem) {}

// newRefusalScheduler builds the minimal scheduler these two tests need.
func newRefusalScheduler(root string, runner StageRunner) *Scheduler {
	return &Scheduler{
		trustGate:     allWritersGate(),
		repoRunning:   make(map[string]int),
		mergeLocks:    make(map[string]*sync.Mutex),
		retryEngine:   NewRetryEngine(RetryConfig{MaxBacktracks: 0, MaxEscalationsPerStage: 0}),
		budgetEngine:  NewBudgetEnforcer(DefaultBudgetConfig()),
		ralphEngine:   NewRalphLoopController(DefaultRalphConfig()),
		issueSvc:      newMockIssueSvc(),
		execMgr:       execution.NewManager(root, nil),
		stageRunner:   runner,
		budgetRetries: make(map[string]int),
		workspaceRoot: root,
	}
}

// recordForIssue returns the daily-JSONL run record for the issue.
func recordForIssue(t *testing.T, root string, issueNumber int) *state.V2RunRecord {
	t.Helper()
	records := readDailyJSONLRecords(t, root)
	for i := range records {
		if records[i].IssueNumber == issueNumber {
			return &records[i]
		}
	}
	t.Fatalf("no run record for #%d (got %d records)", issueNumber, len(records))
	return nil
}

// TestPrerequisiteMissingRefusal_RecordsTheReasonUnderTheCurrentStage pins the
// first of the two #620 sites: the pre-dispatch prerequisite gate.
//
// Pre-fix the gate was `log.Printf(...); return` — no BeginStage, no
// SetStageError, no terminal kind. The run was booked terminal with an empty
// cause: snap.Stage still named the previously COMPLETED stage (BeginStage is
// what advances it), that stage had no StageErrors entry, so the terminal
// defer's `snap.StageErrors[string(snap.Stage)]` lookup missed and
// ClassifyTerminalKind("") returned "". The log line was the only surviving
// evidence.
//
// Strictly worse than #444, which recorded the reason under a key no
// snap.Stage reader looked at; this one recorded no reason at all.
//
// The assertion below is the reader-shaped access every affected consumer
// performs — internal/ipc/server.go's terminal-notify errMsg derivation,
// scheduler_exit_record.go's fallback, the outcome-recording site in
// scheduler.go, and autonomous.go's onPipelineComplete wrapper all index
// StageErrors by the CURRENT stage.
func TestPrerequisiteMissingRefusal_RecordsTheReasonUnderTheCurrentStage(t *testing.T) {
	t.Parallel()

	root := gitWorkspace(t)
	for _, dir := range []string{
		"nightgauge-issue-pickup",
		"nightgauge-feature-planning",
		"nightgauge-feature-dev",
		"nightgauge-feature-validate",
		"nightgauge-pr-create",
		"nightgauge-pr-merge",
	} {
		writeSkillFile(t, root, dir)
	}

	runner := newRefusalCapturingStageRunner()
	s := newRefusalScheduler(root, runner)

	// Remove issue-pickup's handoff after it has been written and validated,
	// before feature-planning's prerequisite gate reads it. See hookTelemetry
	// for why this callback is the seam.
	s.telemetrySvc = &hookTelemetry{onEvent: func(e platform.PipelineEvent) {
		if e.EventType != "stage_completed" || e.Stage != string(state.StageIssuePickup) {
			return
		}
		if path := runner.outputFile(state.StageIssuePickup); path != "" {
			_ = os.Remove(path)
		}
	}}
	s.telemetryEnabled = true

	item := types.BoardItem{Number: 620, Repo: "nightgauge/nightgauge", ID: "item-620"}
	s.runPipeline(context.Background(), item)

	if got := runner.count(state.StageIssuePickup); got != 1 {
		t.Fatalf("issue-pickup ran %d times, want 1", got)
	}
	if got := runner.count(state.StageFeaturePlanning); got != 0 {
		t.Fatalf("feature-planning was dispatched %d time(s) — the prerequisite gate refuses BEFORE dispatch", got)
	}
	if runner.runtime == nil {
		t.Fatal("stage runner never captured a *state.RuntimeState — issue-pickup did not dispatch")
	}

	snap := runner.runtime.Snapshot()

	// BeginStage must have advanced the runtime onto the REFUSED stage, or the
	// StageErrors key and snap.Stage name different stages and every
	// snap.Stage-keyed reader resolves nothing (the #444 invariant).
	if snap.Stage != state.StageFeaturePlanning {
		t.Fatalf("snap.Stage = %q, want %q (the refused stage)", snap.Stage, state.StageFeaturePlanning)
	}

	gotReason, ok := snap.StageErrors[string(snap.Stage)]
	if !ok || gotReason == "" {
		t.Fatalf("snap.StageErrors[string(snap.Stage)] = (%q, ok=%v), want the prerequisite refusal reason — "+
			"pre-fix this site recorded nothing at all, so every reader that performs exactly this "+
			"lookup saw a run that simply stopped", gotReason, ok)
	}
	// The reason must name the real cause, not a generic string. "missing
	// prerequisite" is also the literal internal/terminalkind/table.json routes
	// to validation_error, so the text and the explicit kind agree wherever the
	// kind is re-derived from the text (autonomous.go's wrapper).
	for _, want := range []string{
		"missing prerequisite",
		string(state.StageFeaturePlanning),
		"issue",
	} {
		if !strings.Contains(gotReason, want) {
			t.Errorf("stage error = %q, want it to contain %q", gotReason, want)
		}
	}
	if ClassifyTerminalKind(gotReason) != TerminalKindValidationError {
		t.Errorf("ClassifyTerminalKind(%q) = %q, want %q — the recorded text and the recorded kind "+
			"must not disagree, because autonomous.go's onPipelineComplete wrapper re-derives the "+
			"kind from this exact string", gotReason, ClassifyTerminalKind(gotReason), TerminalKindValidationError)
	}

	rec := recordForIssue(t, root, item.Number)
	if rec.Outcome != "failed" {
		t.Errorf("rec.Outcome = %q, want failed", rec.Outcome)
	}
	if rec.TerminalFailureKind == "" {
		t.Fatalf("rec.TerminalFailureKind = %q — a run refused at the prerequisite gate must not be "+
			"booked terminal with an empty cause", rec.TerminalFailureKind)
	}
	if rec.TerminalFailureKind != TerminalKindValidationError {
		t.Errorf("rec.TerminalFailureKind = %q, want %q", rec.TerminalFailureKind, TerminalKindValidationError)
	}
	stageDetail, ok := rec.Stages[string(state.StageFeaturePlanning)]
	if !ok {
		t.Fatalf("no feature-planning stage detail on the run record — the refused stage left no trace")
	}
	if !strings.Contains(stageDetail.Error, "missing prerequisite") {
		t.Errorf("record stage error = %q, want it to name the missing prerequisite", stageDetail.Error)
	}
}

// TestSkillRenderFailureRefusal_RecordsTheReasonUnderTheCurrentStage pins the
// second #620 site: the skill-render failure.
//
// Pre-fix this was `log.Printf("#%d: %v", item.Number, err); return` — the
// error text existed for exactly one log line and was then discarded. Same
// mechanism and same consequence as the prerequisite site above.
//
// The scenario is the ordinary one: the stage's SKILL.md cannot be located in
// any skills root, so skillrender.Render returns an error and there is no
// prompt to dispatch.
func TestSkillRenderFailureRefusal_RecordsTheReasonUnderTheCurrentStage(t *testing.T) {
	t.Parallel()

	root := gitWorkspace(t)
	// Deliberately NOT writing nightgauge-feature-planning: the run reaches
	// feature-planning with its prerequisite satisfied and fails to compose the
	// skill.
	writeSkillFile(t, root, "nightgauge-issue-pickup")

	runner := newRefusalCapturingStageRunner()
	s := newRefusalScheduler(root, runner)

	item := types.BoardItem{Number: 620, Repo: "nightgauge/nightgauge", ID: "item-620"}
	s.runPipeline(context.Background(), item)

	if got := runner.count(state.StageIssuePickup); got != 1 {
		t.Fatalf("issue-pickup ran %d times, want 1", got)
	}
	if got := runner.count(state.StageFeaturePlanning); got != 0 {
		t.Fatalf("feature-planning was dispatched %d time(s) — a stage with no composable SKILL.md "+
			"has no prompt to dispatch", got)
	}
	if runner.runtime == nil {
		t.Fatal("stage runner never captured a *state.RuntimeState — issue-pickup did not dispatch")
	}

	snap := runner.runtime.Snapshot()
	if snap.Stage != state.StageFeaturePlanning {
		t.Fatalf("snap.Stage = %q, want %q (the refused stage)", snap.Stage, state.StageFeaturePlanning)
	}

	gotReason, ok := snap.StageErrors[string(snap.Stage)]
	if !ok || gotReason == "" {
		t.Fatalf("snap.StageErrors[string(snap.Stage)] = (%q, ok=%v), want the skill-render refusal reason — "+
			"pre-fix the render error survived only as a log line", gotReason, ok)
	}
	for _, want := range []string{
		"skill render failed",
		string(state.StageFeaturePlanning),
		"SKILL.md",
	} {
		if !strings.Contains(gotReason, want) {
			t.Errorf("stage error = %q, want it to contain %q", gotReason, want)
		}
	}
	// Distinguishability (the #620 requirement): the two refusals are different
	// operator actions — "look upstream, the handoff is missing" versus "look at
	// the skills tree, this stage's skill did not compose" — and must never
	// share a message.
	if strings.Contains(gotReason, "missing prerequisite") {
		t.Errorf("stage error = %q must not reuse the prerequisite refusal's wording — one message for "+
			"two causes is the defect this fix removes", gotReason)
	}

	rec := recordForIssue(t, root, item.Number)
	if rec.Outcome != "failed" {
		t.Errorf("rec.Outcome = %q, want failed", rec.Outcome)
	}
	if rec.TerminalFailureKind == "" {
		t.Fatalf("rec.TerminalFailureKind = %q — a run refused at the skill render must not be booked "+
			"terminal with an empty cause", rec.TerminalFailureKind)
	}
	if rec.TerminalFailureKind != TerminalKindValidationError {
		t.Errorf("rec.TerminalFailureKind = %q, want %q", rec.TerminalFailureKind, TerminalKindValidationError)
	}
	stageDetail, ok := rec.Stages[string(state.StageFeaturePlanning)]
	if !ok {
		t.Fatalf("no feature-planning stage detail on the run record — the refused stage left no trace")
	}
	if !strings.Contains(stageDetail.Error, "skill render failed") {
		t.Errorf("record stage error = %q, want it to name the render failure", stageDetail.Error)
	}
}

// allRefusalStageSkills is the full set of stage skill directories a run needs
// to reach pr-merge without a render refusal. Tests that want a render refusal
// omit exactly one entry.
var allRefusalStageSkills = []string{
	"nightgauge-issue-pickup",
	"nightgauge-feature-planning",
	"nightgauge-feature-dev",
	"nightgauge-feature-validate",
	"nightgauge-pr-create",
	"nightgauge-pr-merge",
}

// refusalGit runs a git command in dir and fails the test on error.
func refusalGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gittest.Command(dir, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// refusalTrackedAtHEAD reports whether path (repo-relative, slash-separated) is
// in the HEAD tree — i.e. whether the recovery commit actually captured it.
func refusalTrackedAtHEAD(t *testing.T, dir, path string) bool {
	t.Helper()
	for _, line := range strings.Split(refusalGit(t, dir, "ls-tree", "-r", "--name-only", "HEAD"), "\n") {
		if strings.TrimSpace(line) == path {
			return true
		}
	}
	return false
}

// seedRefusalRepo builds a git-backed workspace whose only uncommitted content
// is what the caller asks for: every named stage skill is written AND
// committed, so `git status` is clean at the moment the run starts.
//
// Committing the skills matters. An untracked SKILL.md is "blocking" work by
// reclaim.ClassifyStatus's reckoning (it is not the pipeline's own bookkeeping
// exhaust), so a test that left them untracked would see the rescue fire on
// scaffolding it created itself and would pass for the wrong reason.
func seedRefusalRepo(t *testing.T, root string, stageSkills []string) {
	t.Helper()
	gitInitRepo(t, root)
	for _, dir := range stageSkills {
		writeSkillFile(t, root, dir)
	}
	refusalGit(t, root, "add", "-A")
	refusalGit(t, root, "commit", "-m", "chore: seed stage skills")
}

// seedUncommittedDevWork writes the deliverable shape feature-dev hands off:
// implementation on disk, deliberately NOT committed. feature-dev does not
// commit (AGENTS.md #1608) — it verifies what it changed and hands off to
// feature-validate, which is the stage that commits and pushes.
func seedUncommittedDevWork(t *testing.T, root string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	rel := "src/feature.go"
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)),
		[]byte("package src\n\n// The whole feature-dev implementation, uncommitted.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return rel
}

// dropStageContextAfter returns a telemetry double that deletes a stage's
// output context the moment that stage completes — after #2870's post-stage
// output validation and before the NEXT stage's prerequisite gate reads it,
// which is the only window the prerequisite refusal is reachable from.
func dropStageContextAfter(runner *refusalCapturingStageRunner, stage state.PipelineStage) *hookTelemetry {
	return &hookTelemetry{onEvent: func(e platform.PipelineEvent) {
		if e.EventType != "stage_completed" || e.Stage != string(stage) {
			return
		}
		if path := runner.outputFile(stage); path != "" {
			_ = os.Remove(path)
		}
	}}
}

// assertRefusalRescuedTheWork is the shared post-condition for both #620
// refusal sites when the worktree held uncommitted work.
//
// It pins the composite the #3365 incident and the #3542 recovery exist to
// prevent, and which setting a terminal kind at these sites had silently
// switched back on: the defer's rescue is gated on `terminalFailureKind == ""`,
// so a site that books a kind and returns disables it — so the work was
// stranded in the worktree AND the board went back to Ready for a re-dispatch
// that would redo it from scratch in a fresh worktree.
//
// #875 SPLIT THE TWO FACTS THIS USED TO CONFLATE. Before it, the only way to
// keep the board-revert protection was to RENAME the run's failure
// worktree_uncommitted, because skipBoardRevert was keyed on the terminal kind
// — which is how a run that could not compose its SKILL.md came to file its
// post-mortem under a hygiene condition that had nothing to do with why it
// stopped. skipBoardRevert now reads the run's `workRecovered` flag, so:
//
//   - the terminal KIND is the first cause (assertion 4) — what the record,
//     docs/OUTCOME_RECORDING.md and the retro path consume;
//   - the recovery MARKER stays in the stage error prose (assertions 2 and 3)
//     — what the autonomous path re-derives "did the work survive" from, and
//     what suppresses the LifetimeIssueFailures increment;
//   - the board-revert skip reads neither, and is unconditional on a rescue.
//
// The revert itself is still not directly observable here (skipBoardRevert
// lives inside the #257 content-pinned fence, and this fixture leaves
// s.stateSvc nil), which is exactly why it must no longer be inferred from the
// kind.
func assertRefusalRescuedTheWork(t *testing.T, root string, runner *refusalCapturingStageRunner,
	refusedStage state.PipelineStage, commitsBefore int, workFile string, wantReasonFragments []string) {
	t.Helper()

	if runner.runtime == nil {
		t.Fatal("stage runner never captured a *state.RuntimeState")
	}
	snap := runner.runtime.Snapshot()
	if snap.Stage != refusedStage {
		t.Fatalf("snap.Stage = %q, want %q (the refused stage)", snap.Stage, refusedStage)
	}

	// 1. The work is in a commit, not stranded on disk.
	subjects := gitLog(t, root)
	if len(subjects) != commitsBefore+1 {
		t.Fatalf("commit count %d -> %d, want exactly one recovery commit — the uncommitted "+
			"implementation was left in the worktree and the re-dispatch would redo it. Log: %v",
			commitsBefore, len(subjects), subjects)
	}
	if !strings.Contains(subjects[0], "[auto-recovery]") {
		t.Errorf("newest commit subject = %q, want the [auto-recovery] marker", subjects[0])
	}
	if !refusalTrackedAtHEAD(t, root, workFile) {
		t.Errorf("%s is not in the HEAD tree — the rescue committed something, but not the work", workFile)
	}

	// 2. The refusal reason survived the rescue. The defer's own copy REPLACES
	//    the stage error with a bare recovery marker; prefixing keeps both.
	gotReason, ok := snap.StageErrors[string(snap.Stage)]
	if !ok || gotReason == "" {
		t.Fatalf("snap.StageErrors[%q] = (%q, ok=%v), want the refusal reason", snap.Stage, gotReason, ok)
	}
	for _, want := range append([]string{TerminalKindWorktreeUncommitted}, wantReasonFragments...) {
		if !strings.Contains(gotReason, want) {
			t.Errorf("stage error = %q, want it to contain %q", gotReason, want)
		}
	}

	// 3. The RECOVERABILITY marker still survives prose re-derivation.
	//    internal/terminalkind/table.json orders the worktree-uncommitted rule
	//    ahead of validation-error, so autonomous.go's onPipelineComplete
	//    wrapper and NotifyComplete's defense-in-depth re-classify still see
	//    "the work survived" and still skip the LifetimeIssueFailures
	//    increment. #875 changed which fact the KIND carries, not this one.
	if got := ClassifyTerminalKind(gotReason); got != TerminalKindWorktreeUncommitted {
		t.Errorf("ClassifyTerminalKind(%q) = %q, want %q — the recovered run must not read as a "+
			"plain validation_error to the readers that re-derive recoverability from text",
			gotReason, got, TerminalKindWorktreeUncommitted)
	}

	// 4. The recorded kind is the FIRST CAUSE — the refusal that stopped the
	//    run — not the condition the rescue happened to find on its way out
	//    (#875). This is the record docs/OUTCOME_RECORDING.md and the retro
	//    path read; a downstream symptom booked here is corpus poisoning.
	rec := recordForIssue(t, root, 620)
	if rec.TerminalFailureKind == TerminalKindWorktreeUncommitted {
		t.Errorf("rec.TerminalFailureKind = %q — the rescue overwrote the cause again. The "+
			"uncommitted work is not why this run could not proceed; the refusal above is",
			rec.TerminalFailureKind)
	}
	if rec.TerminalFailureKind != TerminalKindValidationError {
		t.Errorf("rec.TerminalFailureKind = %q, want %q (the refusal's own kind)",
			rec.TerminalFailureKind, TerminalKindValidationError)
	}
}

// TestPrerequisiteMissingRefusal_RescuesUncommittedWork pins the #3542 rescue
// at the prerequisite gate.
//
// The refusal lands on feature-validate — the stage immediately after
// feature-dev, which hands off without committing — so the run reaches the gate
// with a complete implementation uncommitted in the worktree. Before this fix
// the site set terminalFailureKind and returned, which is exactly the condition
// that switches the terminal defer's rescue off.
func TestPrerequisiteMissingRefusal_RescuesUncommittedWork(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	seedRefusalRepo(t, root, allRefusalStageSkills)
	workFile := seedUncommittedDevWork(t, root)
	commitsBefore := len(gitLog(t, root))

	runner := newRefusalCapturingStageRunner()
	s := newRefusalScheduler(root, runner)
	s.telemetrySvc = dropStageContextAfter(runner, state.StageFeatureDev)
	s.telemetryEnabled = true

	item := types.BoardItem{Number: 620, Repo: "nightgauge/nightgauge", ID: "item-620"}
	s.runPipeline(context.Background(), item)

	if got := runner.count(state.StageFeatureValidate); got != 0 {
		t.Fatalf("feature-validate was dispatched %d time(s) — the prerequisite gate refuses BEFORE dispatch", got)
	}
	assertRefusalRescuedTheWork(t, root, runner, state.StageFeatureValidate, commitsBefore, workFile,
		[]string{"missing prerequisite", string(state.StageFeatureValidate)})
}

// TestSkillRenderFailureRefusal_RescuesUncommittedWork pins the #3542 rescue at
// the skill-render site — the failure scenario in full.
//
// feature-dev finishes and hands off without committing (AGENTS.md #1608).
// feature-validate's SKILL.md will not compose (here: absent; in production a
// broken overlay, a missing skills root, or an adapter mismatch does the same),
// so the stage is refused before dispatch with the entire implementation
// uncommitted on disk.
func TestSkillRenderFailureRefusal_RescuesUncommittedWork(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	// Every stage skill EXCEPT feature-validate's.
	var withoutValidate []string
	for _, dir := range allRefusalStageSkills {
		if dir == "nightgauge-feature-validate" {
			continue
		}
		withoutValidate = append(withoutValidate, dir)
	}
	seedRefusalRepo(t, root, withoutValidate)
	workFile := seedUncommittedDevWork(t, root)
	commitsBefore := len(gitLog(t, root))

	runner := newRefusalCapturingStageRunner()
	s := newRefusalScheduler(root, runner)

	item := types.BoardItem{Number: 620, Repo: "nightgauge/nightgauge", ID: "item-620"}
	s.runPipeline(context.Background(), item)

	if got := runner.count(state.StageFeatureValidate); got != 0 {
		t.Fatalf("feature-validate was dispatched %d time(s) — a stage with no composable SKILL.md "+
			"has no prompt to dispatch", got)
	}
	assertRefusalRescuedTheWork(t, root, runner, state.StageFeatureValidate, commitsBefore, workFile,
		[]string{"skill render failed", string(state.StageFeatureValidate)})
}

// TestPreDispatchRefusal_CleanWorktreeStaysValidationError is the other half of
// the A/B: identical setup, minus the uncommitted work.
//
// With nothing to rescue there is nothing to reclassify, so the refusal keeps
// validation_error — the kind whose corpus row names this exact producer — and
// the board revert that sends a genuinely empty worktree back for re-dispatch
// is correct. This is what stops the rescue from being wired in as an
// unconditional reclassification that would launder every pre-dispatch refusal
// into a recoverable non-event.
func TestPreDispatchRefusal_CleanWorktreeStaysValidationError(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	seedRefusalRepo(t, root, allRefusalStageSkills)
	commitsBefore := len(gitLog(t, root))

	runner := newRefusalCapturingStageRunner()
	s := newRefusalScheduler(root, runner)
	s.telemetrySvc = dropStageContextAfter(runner, state.StageFeatureDev)
	s.telemetryEnabled = true

	item := types.BoardItem{Number: 620, Repo: "nightgauge/nightgauge", ID: "item-620"}
	s.runPipeline(context.Background(), item)

	if got := len(gitLog(t, root)); got != commitsBefore {
		t.Errorf("commit count %d -> %d — the rescue must not manufacture a commit on a clean worktree",
			commitsBefore, got)
	}
	rec := recordForIssue(t, root, item.Number)
	if rec.TerminalFailureKind != TerminalKindValidationError {
		t.Errorf("rec.TerminalFailureKind = %q, want %q", rec.TerminalFailureKind, TerminalKindValidationError)
	}
	if runner.runtime == nil {
		t.Fatal("stage runner never captured a *state.RuntimeState")
	}
	gotReason := runner.runtime.Snapshot().StageErrors[string(state.StageFeatureValidate)]
	if strings.Contains(gotReason, TerminalKindWorktreeUncommitted) {
		t.Errorf("stage error = %q carries the recovery marker with nothing recovered", gotReason)
	}
	if !strings.Contains(gotReason, "missing prerequisite") {
		t.Errorf("stage error = %q, want it to name the missing prerequisite", gotReason)
	}
}

// ─── Context-budget fit check refusal (#1645, ADR 023) ──────────────────────

// writeBigSkillFile writes a minimal SKILL.md at the expected location for a
// stage, with a body padded to approximately bodyBytes — big enough to drive
// skillrender.Fit's estimate (bytes/4) past a chosen budget without needing a
// stub model in the registry: the padding is the control knob instead.
func writeBigSkillFile(t *testing.T, workspaceRoot string, stageDir string, bodyBytes int) {
	t.Helper()
	dir := filepath.Join(workspaceRoot, "skills", stageDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create skill dir: %v", err)
	}
	var body strings.Builder
	body.WriteString("---\nname: test-stage\nallowed-tools: Read Write\n---\n# Test Stage\n\n")
	for body.Len() < bodyBytes {
		body.WriteString("This line pads the rendered content out to a measurable token count.\n")
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body.String()), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
}

// newRefusalSchedulerWithAdapter is newRefusalScheduler with a real
// execution.Manager adapter wired in, so AdapterName()/HasAdapter() report a
// specific adapter without ever spawning it — RunStage is still served by the
// refusalCapturingStageRunner double.
func newRefusalSchedulerWithAdapter(root string, runner StageRunner, adapter adapters.SkillRunner) *Scheduler {
	s := newRefusalScheduler(root, runner)
	s.execMgr = execution.NewManager(root, adapter)
	return s
}

// contextBudgetBigBytes exceeds even the largest non-deprecated anthropic
// window (claude-opus-5 / claude-sonnet-5, 1,000,000 tokens) once the fit
// check's 1.15x safety margin is applied: budget(1_000_000) is 837678 tokens
// (usableWindow's reserves, ADR 023 §1), so estimate must exceed 837678/1.15
// ≈ 728,415 tokens, i.e. content past 2,913,660 bytes.
const contextBudgetBigBytes = 3_200_000

// contextBudgetMediumBytes exceeds a 200,000-token window's budget (157678
// x1.15 ⇒ over past 548,445 bytes) but stays under the 1,000,000-window budget
// above.
const contextBudgetMediumBytes = 600_000

// contextBudgetCopilotBytes exceeds the issue-pickup budget of the copilot
// haiku band's 128,000-token window (73358 tokens x1.15 ⇒ past 255,158 bytes)
// but fits its opus band's 200,000 — the content a successful one-hop re-route
// needs. Copilot, because every live anthropic
// band has the same 1,000,000 window, so a Claude stage has no larger model to
// hop to.
const contextBudgetCopilotBytes = 300_000

// TestContextBudgetRefusal_NoLargerModelRefusesImmediately starts the dispatch
// on the anthropic provider's biggest non-deprecated window (claude-sonnet-5,
// tier "sonnet", 1,000,000 tokens — tied by claude-opus-5 and
// claude-fable-5-1, none strictly bigger). No re-route candidate exists, so
// the stage is refused on the FIRST Fit failure with no re-render attempted.
//
// Serial: sets the environment.
func TestContextBudgetRefusal_NoLargerModelRefusesImmediately(t *testing.T) {
	t.Setenv("NIGHTGAUGE_PIPELINE_STAGE_MODEL_PR_MERGE", "sonnet")

	root := gitWorkspace(t)
	for _, dir := range []string{
		"nightgauge-issue-pickup", "nightgauge-feature-planning", "nightgauge-feature-dev",
		"nightgauge-feature-validate", "nightgauge-pr-create",
	} {
		writeSkillFile(t, root, dir)
	}
	writeBigSkillFile(t, root, "nightgauge-pr-merge", contextBudgetBigBytes)

	runner := newRefusalCapturingStageRunner()
	s := newRefusalScheduler(root, runner)

	item := types.BoardItem{Number: 1645, Repo: "nightgauge/nightgauge", ID: "item-1645"}
	s.runPipeline(context.Background(), item)

	if got := runner.count(state.StagePRMerge); got != 0 {
		t.Fatalf("pr-merge was dispatched %d time(s) — the context-budget gate refuses BEFORE dispatch", got)
	}
	if runner.runtime == nil {
		t.Fatal("stage runner never captured a *state.RuntimeState")
	}
	snap := runner.runtime.Snapshot()
	if snap.Stage != state.StagePRMerge {
		t.Fatalf("snap.Stage = %q, want %q", snap.Stage, state.StagePRMerge)
	}
	gotReason := snap.StageErrors[string(state.StagePRMerge)]
	for _, want := range []string{"context_window_exceeded", "pr-merge", "1000000"} {
		if !strings.Contains(gotReason, want) {
			t.Errorf("stage error = %q, want it to contain %q", gotReason, want)
		}
	}

	rec := recordForIssue(t, root, item.Number)
	if rec.TerminalFailureKind != TerminalKindContextWindowExceeded {
		t.Errorf("rec.TerminalFailureKind = %q, want %q — the first production caller of this kind",
			rec.TerminalFailureKind, TerminalKindContextWindowExceeded)
	}
}

// TestContextBudgetRefusal_ReRouteStillFailsRefusesAfterOneHop targets
// issue-pickup, which routes to haiku (128,000 tokens on copilot, its smallest
// window) with NO override needed — unlike pr-merge, whose "LLM path runs only on
// deterministic punts" flooring raises haiku to sonnet before this fit check
// ever runs. Content is sized to fail even after
// the one re-route hop lands on the provider's biggest window (200,000):
// exactly two Fit evaluations happen — the original and the re-routed
// candidate's — and the stage is refused after exactly one hop, never a
// second.
//
// Serial: redirects the standard logger (via captureLog).
func TestContextBudgetRefusal_ReRouteStillFailsRefusesAfterOneHop(t *testing.T) {
	root := gitWorkspace(t)
	writeBigSkillFile(t, root, "nightgauge-issue-pickup", contextBudgetBigBytes)

	runner := newRefusalCapturingStageRunner()
	s := newRefusalSchedulerWithAdapter(root, runner, adapters.NewCopilotAdapter())

	item := types.BoardItem{Number: 1646, Repo: "nightgauge/nightgauge", ID: "item-1646"}
	logs := captureLog(t, func() { s.runPipeline(context.Background(), item) })

	if got := runner.count(state.StageIssuePickup); got != 0 {
		t.Fatalf("issue-pickup was dispatched %d time(s) — a re-route that still fails must still refuse before dispatch", got)
	}
	// Exactly one re-route attempt: one "context-budget re-route" log line,
	// naming the failed hop, never a second.
	if got := strings.Count(logs, "context-budget re-route:"); got != 1 {
		t.Errorf("re-route log lines = %d, want exactly 1 (bounded to one hop, AC5)\n%s", got, logs)
	}
	rec := recordForIssue(t, root, item.Number)
	if rec.TerminalFailureKind != TerminalKindContextWindowExceeded {
		t.Errorf("rec.TerminalFailureKind = %q, want %q", rec.TerminalFailureKind, TerminalKindContextWindowExceeded)
	}
}

// TestContextBudgetRefusal_SuccessfulReRouteDispatches targets issue-pickup
// (haiku, 128,000 tokens on copilot) with content that fails haiku's
// budget but fits after the one re-route hop to the provider's biggest
// window — the stage dispatches on the re-routed model, never refused.
//
// Serial: redirects the standard logger (via captureLog).
func TestContextBudgetRefusal_SuccessfulReRouteDispatches(t *testing.T) {
	root := t.TempDir()
	writeBigSkillFile(t, root, "nightgauge-issue-pickup", contextBudgetCopilotBytes)

	runner := newRefusalCapturingStageRunner()
	s := newRefusalSchedulerWithAdapter(root, runner, adapters.NewCopilotAdapter())

	item := types.BoardItem{Number: 1647, Repo: "nightgauge/nightgauge", ID: "item-1647"}
	logs := captureLog(t, func() { s.runPipeline(context.Background(), item) })

	if got := runner.count(state.StageIssuePickup); got != 1 {
		t.Fatalf("issue-pickup was dispatched %d time(s), want 1 — a re-route that fits must still dispatch", got)
	}
	if !strings.Contains(logs, "context-budget re-route:") {
		t.Errorf("expected a re-route log line:\n%s", logs)
	}
	if !strings.Contains(logs, "fits=true") {
		t.Errorf("expected the re-routed candidate's fit to be logged as fits=true:\n%s", logs)
	}
}

// TestContextBudgetRefusal_UnknownWindowFailsOpenAndLogsTheBranch dispatches
// pr-merge on an adapter whose provider OverlayKeys never resolves a registry
// descriptor for (ADR 016 §2) — so
// skillData.ContextWindow is 0 and the fit check takes ADR 023 §4's
// unknown-window branch: dispatch proceeds unchecked, and the branch taken is
// logged so a trace can tell "checked and passed" from "not checked".
//
// Serial: redirects the standard logger (via captureLog).
func TestContextBudgetRefusal_UnknownWindowFailsOpenAndLogsTheBranch(t *testing.T) {
	root := gitWorkspace(t)
	for _, dir := range []string{
		"nightgauge-issue-pickup", "nightgauge-feature-planning", "nightgauge-feature-dev",
		"nightgauge-feature-validate", "nightgauge-pr-create",
	} {
		writeSkillFile(t, root, dir)
	}
	// Any body works — the unknown-window branch never reaches Fit at all.
	writeBigSkillFile(t, root, "nightgauge-pr-merge", contextBudgetBigBytes)

	runner := newRefusalCapturingStageRunner()
	s := newRefusalSchedulerWithAdapter(root, runner, unknownProviderAdapter{adapters.NewClaudeAdapter()})

	item := types.BoardItem{Number: 1648, Repo: "nightgauge/nightgauge", ID: "item-1648"}
	logs := captureLog(t, func() { s.runPipeline(context.Background(), item) })

	if got := runner.count(state.StagePRMerge); got != 1 {
		t.Fatalf("pr-merge was dispatched %d time(s), want 1 — an unresolved local descriptor must fail open", got)
	}
	if !strings.Contains(logs, "unknown-window") {
		t.Errorf("expected the unknown-window branch to be logged by name:\n%s", logs)
	}
}

// ─── Capacity-aware sizing refusal (#1655, ADR 023 Q9) ──────────────────────

// capacityTestEndpoints serves two local OpenCode endpoints from one
// OpenAI-compatible stub: local32 declares a 32,768-token context and
// local131 a 131,072-token one.
func capacityTestEndpoints(t *testing.T) {
	t.Helper()
	server := newOpenAICompatibleStub(t, "qwen-32k", "qwen-32k-b", "qwen-131k")
	t.Cleanup(server.Close)
	withOpenCodeReadinessConfig(t, config.OpenCodeConfig{
		Endpoints: []config.OpenCodeEndpointConfig{
			{ID: "local32", Provider: "openai-compatible", BaseURL: server.URL, Limit: config.OpenCodeLimit{Context: 32768, Output: 4096}},
			{ID: "local131", Provider: "openai-compatible", BaseURL: server.URL, Limit: config.OpenCodeLimit{Context: 131072, Output: 4096}},
		},
	})
}

// runCapacityScenario runs a pipeline on the opencode adapter where
// feature-planning assesses the issue as size M (planning-{N}.json
// complexity_assessment.size_label) and feature-dev is routed to the 32k
// local model. configYAML, when set, is the workspace's .nightgauge/config.yaml.
func runCapacityScenario(t *testing.T, number int, configYAML string) (*refusalCapturingStageRunner, string, string) {
	t.Helper()
	capacityTestEndpoints(t)
	root := t.TempDir()
	seedRefusalRepo(t, root, allRefusalStageSkills)
	if configYAML != "" {
		if err := os.MkdirAll(filepath.Join(root, ".nightgauge"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".nightgauge", "config.yaml"), []byte(configYAML), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	runner := newRefusalCapturingStageRunner()
	s := newRefusalSchedulerWithAdapter(root, runner, adapters.NewOpenCodeAdapter())
	s.telemetrySvc = &hookTelemetry{onEvent: func(e platform.PipelineEvent) {
		if e.EventType != "stage_completed" || e.Stage != string(state.StageFeaturePlanning) {
			return
		}
		plan := `{"schema_version":"1.0","issue_number":` + strconv.Itoa(number) +
			`,"complexity_assessment":{"size_label":"M"}}`
		if err := os.WriteFile(runner.outputFile(state.StageFeaturePlanning), []byte(plan), 0o644); err != nil {
			t.Errorf("write planning context: %v", err)
		}
		s.retryEngine.RecordEscalation(string(state.StageFeatureDev), "local32/qwen-32k")
	}}
	s.telemetryEnabled = true

	item := types.BoardItem{Number: number, Repo: "nightgauge/nightgauge", ID: fmt.Sprintf("item-%d", number)}
	logs := captureLog(t, func() { s.runPipeline(context.Background(), item) })
	return runner, root, logs
}

// TestCapacityRefusal_PlannerOnlySizeRefusedAtTheSizeSensitiveStage: the
// issue carries no size until feature-planning assesses it M, so the stages
// before are not capped; feature-dev, resolving to a 32k model, is refused
// before spawn — the ADR 023 capacity table caps a 32k window at S — and
// classified context_window_exceeded with a recovery of decompose.
//
// Serial: swaps package var openCodeReadinessLoadSettings (via runCapacityScenario).
func TestCapacityRefusal_PlannerOnlySizeRefusedAtTheSizeSensitiveStage(t *testing.T) {
	runner, root, logs := runCapacityScenario(t, 1655, "")

	if got := runner.count(state.StageFeaturePlanning); got != 1 {
		t.Fatalf("feature-planning ran %d time(s), want 1\n%s", got, logs)
	}
	if got := runner.count(state.StageFeatureDev); got != 0 {
		t.Fatalf("feature-dev was dispatched %d time(s) — the capacity gate refuses BEFORE spawn\n%s", got, logs)
	}
	snap := runner.runtime.Snapshot()
	if snap.Stage != state.StageFeatureDev {
		t.Fatalf("snap.Stage = %q, want %q", snap.Stage, state.StageFeatureDev)
	}
	reason := snap.StageErrors[string(state.StageFeatureDev)]
	for _, want := range []string{"context_window_exceeded", "size M", "32768", "cap S", "recovery: decompose"} {
		if !strings.Contains(reason, want) {
			t.Errorf("stage error = %q, want it to contain %q", reason, want)
		}
	}
	rec := recordForIssue(t, root, 1655)
	if rec.TerminalFailureKind != TerminalKindContextWindowExceeded {
		t.Errorf("rec.TerminalFailureKind = %q, want %q", rec.TerminalFailureKind, TerminalKindContextWindowExceeded)
	}
	// The CLI autonomous wrapper re-derives the kind from the failed stage:
	// the structured gate result must carry it, since prose never does.
	gates := snap.StageGateResults[string(state.StageFeatureDev)]
	if len(gates) == 0 || ResolveTerminalKind(true, gates[len(gates)-1].TerminalKind, false, reason) != TerminalKindContextWindowExceeded {
		t.Errorf("gate results %+v do not resolve to %q", gates, TerminalKindContextWindowExceeded)
	}
	if got := ParkedRemediation(TerminalKindContextWindowExceeded, reason); !strings.Contains(got, "decompose the issue") {
		t.Errorf("remediation %q is not the capacity remediation", got)
	}
}

// TestCapacityRefusal_SoftRouteDispatchesToTheFallback: under
// reject_action: soft-route the same issue moves to the first
// capacity_fallback_models entry whose window admits M — the 131k model,
// not the distinct 32k model listed ahead of it — and dispatches there.
//
// Serial: swaps package var openCodeReadinessLoadSettings (via runCapacityScenario).
func TestCapacityRefusal_SoftRouteDispatchesToTheFallback(t *testing.T) {
	cfg := "pipeline:\n  size_gate:\n    routes:\n      reject_action: soft-route\n" +
		"      capacity_fallback_models:\n        - local32/qwen-32k-b\n        - local131/qwen-131k\n"
	runner, _, logs := runCapacityScenario(t, 1656, cfg)

	if got := runner.count(state.StageFeatureDev); got == 0 {
		t.Fatalf("feature-dev was never dispatched — soft-route must move it to the 131k fallback\n%s", logs)
	}
	runner.mu.Lock()
	model := runner.models[state.StageFeatureDev]
	runner.mu.Unlock()
	if model != "local131/qwen-131k" {
		t.Errorf("feature-dev dispatched on %q, want the 131k fallback", model)
	}
	if !strings.Contains(logs, "soft-routed to local131/qwen-131k (window 131072)") {
		t.Errorf("expected the soft-route to be logged:\n%s", logs)
	}
}

// TestCapacityGate_OnlySizeSensitiveStagesAreCapped: an L issue on the
// copilot adapter's default routing is not refused. issue-pickup and pr-create
// run on haiku (128k, whose cap is M), but they are not size-sensitive; the
// size-sensitive stages resolve to a 200k-window model.
//
// Serial: redirects the standard logger (via captureLog).
func TestCapacityGate_OnlySizeSensitiveStagesAreCapped(t *testing.T) {
	root := t.TempDir()
	seedRefusalRepo(t, root, allRefusalStageSkills)
	runner := newRefusalCapturingStageRunner()
	s := newRefusalSchedulerWithAdapter(root, runner, adapters.NewCopilotAdapter())

	item := types.BoardItem{Number: 1700, Repo: "nightgauge/nightgauge", ID: "item-1700", Labels: []string{"size:L"}}
	logs := captureLog(t, func() { s.runPipeline(context.Background(), item) })

	for _, st := range []state.PipelineStage{state.StageIssuePickup, state.StageFeatureDev, state.StagePRCreate} {
		if runner.count(st) == 0 {
			t.Errorf("%s was never dispatched\n%s", st, logs)
		}
	}
	runner.mu.Lock()
	pickupModel := runner.models[state.StageIssuePickup]
	runner.mu.Unlock()
	if pickupModel != "haiku" {
		t.Errorf("issue-pickup ran on %q; this test needs the default haiku routing to mean anything", pickupModel)
	}
	if strings.Contains(logs, "exceeds the capacity cap") {
		t.Errorf("an L issue was capped although every size-sensitive stage has a 200k window:\n%s", logs)
	}
}

// TestCapacityRefusal_KnownSizeRefusedAtTheFirstStage: a size known before
// planning (a size:XL label) against a feature-dev model whose window caps
// it (haiku on copilot, 128k → M) is refused at issue-pickup, before any stage spawns.
//
// Serial: sets the environment.
func TestCapacityRefusal_KnownSizeRefusedAtTheFirstStage(t *testing.T) {
	t.Setenv("NIGHTGAUGE_PIPELINE_STAGE_MODEL_FEATURE_DEV", "haiku")
	root := t.TempDir()
	seedRefusalRepo(t, root, allRefusalStageSkills)
	runner := newRefusalCapturingStageRunner()
	s := newRefusalSchedulerWithAdapter(root, runner, adapters.NewCopilotAdapter())

	item := types.BoardItem{Number: 1701, Repo: "nightgauge/nightgauge", ID: "item-1701", Labels: []string{"size:XL"}}
	logs := captureLog(t, func() { s.runPipeline(context.Background(), item) })

	runner.mu.Lock()
	spawned := len(runner.calls)
	runner.mu.Unlock()
	if spawned != 0 {
		t.Fatalf("%d stage(s) spawned — a known over-capacity size must be refused before anything runs\n%s", spawned, logs)
	}
	rec := recordForIssue(t, root, 1701)
	if rec.TerminalFailureKind != TerminalKindContextWindowExceeded {
		t.Errorf("rec.TerminalFailureKind = %q, want %q", rec.TerminalFailureKind, TerminalKindContextWindowExceeded)
	}
	for _, want := range []string{"refused at stage issue-pickup", "stage feature-dev on haiku", "size XL", "cap M", "128000"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs missing %q\n%s", want, logs)
		}
	}
}

// unknownProviderAdapter runs as an adapter name no provider maps to, so
// OverlayKeys resolves no registry descriptor for it.
type unknownProviderAdapter struct{ adapters.SkillRunner }

func (unknownProviderAdapter) Name() string { return "unmapped-adapter" }
