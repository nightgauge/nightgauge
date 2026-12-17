package orchestrator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/nightgauge/nightgauge/internal/execution"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/intelligence/tokens"
	"github.com/nightgauge/nightgauge/internal/orchestrator/gates"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"

	"github.com/nightgauge/nightgauge/internal/gittest"

	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

// passingGate is a StageGate that always passes (KindOK). Used to neutralize
// the pr-merge post-condition gate so a phantom-success end-to-end test
// isolates the verifyPRMerged checkpoint, which runs AFTER the gate.
type passingGate struct{ name string }

func (g passingGate) Name() string { return g.name }
func (g passingGate) Verify(_ context.Context, _ int, _ string) gates.GateResult {
	return gates.GateResult{GateName: g.name, Passed: true, Reason: "ok", Kind: gates.KindOK}
}

// TestScheduler_PRMerge_PhantomSuccess_FailsPipeline is the #4070 end-to-end
// guard: the deterministic runner self-reports PathMerged, but the canonical
// post-stage verifyPRMerged checkpoint observes a non-MERGED PR on GitHub. The
// pipeline must fail closed — the pr-merge stage records a named-blocker error
// and the linked issue is NOT closed — rather than write outcome=complete on an
// unmerged PR.
func TestScheduler_PRMerge_PhantomSuccess_FailsPipeline(t *testing.T) {
	t.Parallel()

	root := layouttest.Repo(t)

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

	// Pre-write the pr-create context so LoadPRURL populates runtime.PullRequestURL —
	// the post-stage verifyPRMerged checkpoint only runs when a PR URL is known.
	pcDir := filepath.Join(layouttest.PipelineDir(t, root), "issue-9100")
	if err := os.MkdirAll(pcDir, 0755); err != nil {
		t.Fatalf("mkdir pr-create context: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pcDir, "pr-create-context.json"),
		[]byte(`{"pr_url":"https://github.com/nightgauge/test/pull/1234"}`), 0644); err != nil {
		t.Fatalf("write pr-create context: %v", err)
	}

	// GitHub returns the PR as still OPEN + CONFLICTING — the merge never landed.
	srv := prBlockerServer(t, "OPEN", "CONFLICTING", "DIRTY", "")
	defer srv.Close()

	runner := newSuccessStageRunner()
	det := &fakePRMergeRunner{result: pmstages.PRMergeResult{
		Path: pmstages.PathMerged, PRNumber: 1234, PRState: "MERGED", Reason: pmstages.ReasonCleanMerged,
	}}

	issueSvc := newMockIssueSvc()
	// Linked issue is still OPEN (sub-issue never closed because PR didn't merge).
	issueSvc.addIssue("nightgauge", "test", 9100, &types.Issue{Number: 9100, State: "OPEN"})

	s := &Scheduler{
		trustGate:      allWritersGate(),
		repoRunning:    make(map[string]int),
		mergeLocks:     make(map[string]*sync.Mutex),
		retryEngine:    NewRetryEngine(RetryConfig{MaxBacktracks: 1, MaxEscalationsPerStage: 0}),
		budgetEngine:   NewBudgetEnforcer(DefaultBudgetConfig()),
		ralphEngine:    NewRalphLoopController(DefaultRalphConfig()),
		issueSvc:       issueSvc,
		client:         gh.NewClientWithURL("test-token", srv.URL),
		execMgr:        execution.NewManager(root, nil),
		stageRunner:    runner,
		budgetRetries:  make(map[string]int),
		workspaceRoot:  root,
		prMergeRunner:  det,
		prCreateRunner: alwaysPuntPRCreateRunner{},
	}
	// Neutralize the gate so verifyPRMerged (which runs after it) is the sole
	// failing checkpoint under test.
	s.WithStageGates(map[state.PipelineStage]gates.StageGate{
		state.StagePRMerge: passingGate{name: "pr-merge"},
	})

	item := types.BoardItem{Number: 9100, Repo: "nightgauge/test", ID: "item-9100"}
	s.runPipeline(context.Background(), item)

	// The run must be recorded as FAILED (not success) — the deterministic
	// runner's PathMerged was overruled by verifyPRMerged observing CONFLICTING.
	records := readDailyJSONLRecords(t, root)
	var rec *state.V2RunRecord
	for i := range records {
		if records[i].IssueNumber == item.Number {
			rec = &records[i]
			break
		}
	}
	if rec == nil {
		t.Fatalf("no run record for issue #%d in daily JSONL (got %d records)", item.Number, len(records))
	}
	if rec.Outcome != "failed" {
		t.Errorf("rec.Outcome = %q, want failed (PR was CONFLICTING, not MERGED) — fail-closed gate did not engage", rec.Outcome)
	}
	// The pr-merge stage detail must carry the named blocker so #4073's
	// stuck-epic detector can read the precise reason.
	if stage, ok := rec.Stages[string(state.StagePRMerge)]; ok {
		if stage.Error != "" &&
			!strings.Contains(stage.Error, pmstages.ReasonNotMergeable) {
			t.Errorf("pr-merge stage error = %q, want it to name %q", stage.Error, pmstages.ReasonNotMergeable)
		}
	}
}

// fakePRMergeRunner is a controllable PRMergeRunner for scheduler tests.
type fakePRMergeRunner struct {
	result      pmstages.PRMergeResult
	err         error
	callCount   int
	lastWorkdir string // workdir passed to the most recent Run — asserts #275
}

func (f *fakePRMergeRunner) Run(_ context.Context, _ int, _, workdir string) (pmstages.PRMergeResult, error) {
	f.callCount++
	f.lastWorkdir = workdir
	return f.result, f.err
}

// fakeStageRunnerCounter is a minimal StageRunner that records calls per
// stage. It always returns a successful zero-token result.
type fakeStageRunnerCounter struct {
	callsByStage map[state.PipelineStage]int
}

func newFakeStageRunner() *fakeStageRunnerCounter {
	return &fakeStageRunnerCounter{callsByStage: make(map[state.PipelineStage]int)}
}

func (f *fakeStageRunnerCounter) RunStage(_ context.Context, params StageRunParams) (*StageRunResult, error) {
	f.callsByStage[params.Stage]++
	return &StageRunResult{ExitCode: 0}, nil
}

// newSchedulerForDeterministicTest builds a minimal Scheduler suitable for
// exercising tryDeterministicPRMerge without a GitHub client or filesystem
// dependencies.
func newSchedulerForDeterministicTest() *Scheduler {
	return &Scheduler{
		trustGate:    allWritersGate(),
		retryEngine:  NewRetryEngine(DefaultRetryConfig()),
		budgetEngine: NewBudgetEnforcer(DefaultBudgetConfig()),
	}
}

// TestScheduler_PRMerge_DeterministicSkipsLLM asserts the LLM stage runner is
// NOT invoked for pr-merge when the deterministic runner reports `merged`.
func TestScheduler_PRMerge_DeterministicSkipsLLM(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	det := &fakePRMergeRunner{result: pmstages.PRMergeResult{
		Path:     pmstages.PathMerged,
		PRNumber: 99,
		PRState:  "MERGED",
		Reason:   pmstages.ReasonAlreadyMerged,
	}}
	s.WithPRMergeRunner(det)

	llm := newFakeStageRunner()
	s.WithStageRunner(llm)

	rs := state.NewRuntimeState("owner/repo", 42, "item-id", testRunID())
	rs.BeginStage(state.StagePRMerge)
	item := types.BoardItem{Number: 42, Repo: "owner/repo"}

	merged, _, _, _ := s.tryDeterministicPRMerge(context.Background(), state.StagePRMerge, rs, item, "/tmp")
	if !merged {
		t.Fatalf("tryDeterministicPRMerge returned false, want true")
	}

	// The fake LLM stage runner must not have been called for pr-merge.
	if llm.callsByStage[state.StagePRMerge] != 0 {
		t.Errorf("LLM stage runner called %d times for pr-merge, want 0",
			llm.callsByStage[state.StagePRMerge])
	}

	// Runtime must record execution_path = "deterministic" for pr-merge.
	if got := rs.StageExecutionPath(state.StagePRMerge); got != "deterministic" {
		t.Errorf("StageExecutionPath(pr-merge) = %q, want %q", got, "deterministic")
	}

	// Deterministic runner must have been called exactly once.
	if det.callCount != 1 {
		t.Errorf("PRMergeRunner.Run call count = %d, want 1", det.callCount)
	}
}

// TestScheduler_PRMerge_PuntInvokesLLM asserts that on punt, the deterministic
// path returns false (so the caller invokes the LLM stage runner) and records
// execution_path = "llm".
func TestScheduler_PRMerge_PuntInvokesLLM(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	det := &fakePRMergeRunner{result: pmstages.PRMergeResult{
		Path:     pmstages.PathPunt,
		PRNumber: 99,
		PRState:  "OPEN",
		Reason:   "not-mergeable: CONFLICTING",
	}}
	s.WithPRMergeRunner(det)

	rs := state.NewRuntimeState("owner/repo", 42, "item-id", testRunID())
	rs.BeginStage(state.StagePRMerge)
	item := types.BoardItem{Number: 42, Repo: "owner/repo"}

	merged, _, _, _ := s.tryDeterministicPRMerge(context.Background(), state.StagePRMerge, rs, item, "/tmp")
	if merged {
		t.Fatalf("tryDeterministicPRMerge returned true on punt, want false (so LLM runs)")
	}

	// Runtime must record execution_path = "llm" so telemetry attributes the
	// stage to the LLM path that's about to run.
	if got := rs.StageExecutionPath(state.StagePRMerge); got != "llm" {
		t.Errorf("StageExecutionPath(pr-merge) = %q, want %q", got, "llm")
	}
	// And it must record WHY the deterministic path punted (Issue #297) — the
	// machine-readable reason threads into the V3 history record's punt_reason so
	// the decision is observable without session-log archaeology.
	if got := rs.StagePuntReason(state.StagePRMerge); got != "not-mergeable: CONFLICTING" {
		t.Errorf("StagePuntReason(pr-merge) = %q, want %q", got, "not-mergeable: CONFLICTING")
	}
}

// TestScheduler_PRMerge_RateLimitedDefersNoLLM asserts that a rate-limited punt
// from the deterministic runner does NOT fall through to the LLM path — it
// signals a deferral (third return value true) and records NO execution_path
// (neither path produced a result). Issue #3976: re-shelling `gh pr merge` via
// the LLM skill into the same exhausted bucket would burn tokens and risk
// leaving the issue stuck "In review".
func TestScheduler_PRMerge_RateLimitedDefersNoLLM(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	det := &fakePRMergeRunner{result: pmstages.PRMergeResult{
		Path:     pmstages.PathPunt,
		PRNumber: 99,
		PRState:  "OPEN",
		Reason:   pmstages.ReasonRateLimited,
	}}
	s.WithPRMergeRunner(det)

	llm := newFakeStageRunner()
	s.WithStageRunner(llm)

	rs := state.NewRuntimeState("owner/repo", 42, "item-id", testRunID())
	rs.BeginStage(state.StagePRMerge)
	item := types.BoardItem{Number: 42, Repo: "owner/repo"}

	merged, _, rateLimited, _ := s.tryDeterministicPRMerge(context.Background(), state.StagePRMerge, rs, item, "/tmp")
	if merged {
		t.Fatalf("tryDeterministicPRMerge returned merged=true on rate-limit, want false")
	}
	if !rateLimited {
		t.Fatalf("tryDeterministicPRMerge returned rateLimited=false on a rate-limit punt, want true")
	}

	// The LLM path must NOT have been recorded — the caller defers instead.
	if got := rs.StageExecutionPath(state.StagePRMerge); got != "" {
		t.Errorf("StageExecutionPath(pr-merge) = %q on rate-limit defer, want \"\" (no path ran)", got)
	}
	// The deterministic runner ran exactly once (no LLM, no retry here).
	if det.callCount != 1 {
		t.Errorf("PRMergeRunner.Run call count = %d, want 1", det.callCount)
	}
}

// TestScheduler_PRMerge_DeterministicErrorFallsThroughToLLM asserts that an
// unexpected error from the deterministic runner is treated as a punt — the
// LLM path runs.
func TestScheduler_PRMerge_DeterministicErrorFallsThroughToLLM(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	det := &fakePRMergeRunner{err: errors.New("unexpected gh failure")}
	s.WithPRMergeRunner(det)

	rs := state.NewRuntimeState("owner/repo", 42, "item-id", testRunID())
	rs.BeginStage(state.StagePRMerge)
	item := types.BoardItem{Number: 42, Repo: "owner/repo"}

	merged, _, _, _ := s.tryDeterministicPRMerge(context.Background(), state.StagePRMerge, rs, item, "/tmp")
	if merged {
		t.Fatalf("tryDeterministicPRMerge returned true on error, want false")
	}
	if got := rs.StageExecutionPath(state.StagePRMerge); got != "llm" {
		t.Errorf("StageExecutionPath(pr-merge) = %q, want %q", got, "llm")
	}
}

// TestScheduler_PRMerge_DeterministicPath_CostZero asserts that the
// deterministic path adds zero tokens and zero cost to the runtime — the
// caller-side downstream logic uses CompleteStage with exitCode=0 and the
// scheduler's StageRunResult{ExitCode: 0} replacement carries no token data.
//
// We verify that runtime.TotalCostUSD remains zero when only the deterministic
// path was exercised (no CompleteStage call yet, but the deterministic hook
// itself touches no token state).
func TestScheduler_PRMerge_DeterministicPath_CostZero(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	det := &fakePRMergeRunner{result: pmstages.PRMergeResult{
		Path:     pmstages.PathMerged,
		PRNumber: 99,
		PRState:  "MERGED",
		Reason:   pmstages.ReasonAlreadyMerged,
	}}
	s.WithPRMergeRunner(det)
	llm := newFakeStageRunner()
	s.WithStageRunner(llm)

	rs := state.NewRuntimeState("owner/repo", 42, "item-id", testRunID())
	rs.BeginStage(state.StagePRMerge)
	item := types.BoardItem{Number: 42, Repo: "owner/repo"}

	beforeCost := rs.TotalCostUSD
	beforeIn := rs.InputTokens
	beforeOut := rs.OutputTokens

	merged, _, _, _ := s.tryDeterministicPRMerge(context.Background(), state.StagePRMerge, rs, item, "/tmp")
	if !merged {
		t.Fatalf("expected deterministic merged=true")
	}

	// Simulate the scheduler's downstream CompleteStage call for the
	// deterministic happy path: zero tokens, zero cost.
	rs.CompleteStage(0, tokens.TokenCounts{Input: 0, Output: 0}, "", "")

	if rs.TotalCostUSD != beforeCost {
		t.Errorf("TotalCostUSD changed: before=%v after=%v", beforeCost, rs.TotalCostUSD)
	}
	if rs.InputTokens != beforeIn || rs.OutputTokens != beforeOut {
		t.Errorf("token counts changed: in %d→%d out %d→%d",
			beforeIn, rs.InputTokens, beforeOut, rs.OutputTokens)
	}
}

// TestScheduler_PRMerge_NonPRMergeStage_NoOp asserts that calling the
// deterministic hook for any other stage is a no-op — even when a runner is
// registered.
func TestScheduler_PRMerge_NonPRMergeStage_NoOp(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	det := &fakePRMergeRunner{result: pmstages.PRMergeResult{Path: pmstages.PathMerged}}
	s.WithPRMergeRunner(det)

	rs := state.NewRuntimeState("owner/repo", 42, "item-id", testRunID())
	rs.BeginStage(state.StageFeatureDev)
	item := types.BoardItem{Number: 42, Repo: "owner/repo"}

	if merged, _, _, _ := s.tryDeterministicPRMerge(context.Background(), state.StageFeatureDev, rs, item, "/tmp"); merged {
		t.Errorf("tryDeterministicPRMerge returned true for non-pr-merge stage")
	}
	if det.callCount != 0 {
		t.Errorf("PRMergeRunner.Run was called for non-pr-merge stage (count=%d)", det.callCount)
	}
	if got := rs.StageExecutionPath(state.StageFeatureDev); got != "" {
		t.Errorf("execution_path leaked onto unrelated stage: %q", got)
	}
}

// gitRunForCleanupTest runs a git subcommand for the linked-worktree cleanup
// fixture below, failing the test on error.
func gitRunForCleanupTest(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := gittest.Command(dir, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s (dir=%s): %v\n%s", strings.Join(args, " "), dir, err, out)
	}
}

// currentBranchForCleanupTest reads the short branch name checked out in dir.
func currentBranchForCleanupTest(t *testing.T, dir string) string {
	t.Helper()
	cmd := gittest.Command(dir, "symbolic-ref", "--short", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("read current branch in %s: %v", dir, err)
	}
	return strings.TrimSpace(string(out))
}

// remoteBranchExistsForCleanupTest reports whether originDir (a bare repo)
// still carries refs/heads/<branch>.
func remoteBranchExistsForCleanupTest(originDir, branch string) bool {
	cmd := gittest.Command(originDir, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return cmd.Run() == nil
}

// TestScheduler_PRMerge_Deterministic_CleansUpRemoteBranch is the Issue #589
// companion to the stages-level regression test: it exercises the
// scheduler-orchestrated remote branch cleanup that replaces `gh pr merge
// --delete-branch` now that the merge call itself no longer carries it. The
// fixture is the full linked-worktree topology (primary checkout holding
// `main`, run worktree on the PR's own head branch, both pointed at a real
// bare "origin"), so this proves BranchDeleteRemote's push-based deletion
// works — and needs no checkout — from exactly the topology that broke the
// old flag-based cleanup.
// prMergeCleanupFixture is the full linked-worktree topology: a primary
// checkout holding main, a run worktree on the PR's head branch, and a real
// bare "origin" that carries that branch.
type prMergeCleanupFixture struct {
	mainDir, originDir, worktreeDir string
}

const prMergeCleanupHeadBranch = "fix/42-cleanup-target"

func setupPRMergeCleanupFixture(t *testing.T) prMergeCleanupFixture {
	t.Helper()
	root := layouttest.Repo(t)
	mainDir := filepath.Join(root, "main")
	originDir := filepath.Join(root, "origin.git")
	worktreeDir := filepath.Join(root, "issue-42")
	headBranch := prMergeCleanupHeadBranch

	if err := os.MkdirAll(mainDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	gitRunForCleanupTest(t, mainDir, "init")
	gitRunForCleanupTest(t, mainDir, "symbolic-ref", "HEAD", "refs/heads/main")
	gitRunForCleanupTest(t, mainDir, "config", "user.email", "test@nightgauge.dev")
	gitRunForCleanupTest(t, mainDir, "config", "user.name", "Nightgauge Test")
	if err := os.WriteFile(filepath.Join(mainDir, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	gitRunForCleanupTest(t, mainDir, "add", "README.md")
	gitRunForCleanupTest(t, mainDir, "commit", "-m", "chore: seed")

	gitRunForCleanupTest(t, root, "clone", "--bare", mainDir, originDir)
	gittest.DisarmReceiveMaintenance(t, originDir)
	gitRunForCleanupTest(t, mainDir, "remote", "add", "origin", originDir)
	gitRunForCleanupTest(t, mainDir, "fetch", "origin")

	// Linked worktree on the PR's own head branch — the primary checkout
	// stays on main throughout.
	gitRunForCleanupTest(t, mainDir, "worktree", "add", "-b", headBranch, worktreeDir, "HEAD")
	gitRunForCleanupTest(t, worktreeDir, "push", "origin", headBranch)

	if !remoteBranchExistsForCleanupTest(originDir, headBranch) {
		t.Fatalf("fixture setup failed: origin does not carry refs/heads/%s", headBranch)
	}

	return prMergeCleanupFixture{mainDir: mainDir, originDir: originDir, worktreeDir: worktreeDir}
}

// runDeterministicMergeForCleanupTest drives the deterministic pr-merge path
// to a merged result for headBranch and returns the run's state.
func runDeterministicMergeForCleanupTest(t *testing.T, worktreeDir string) *state.RuntimeState {
	t.Helper()
	s := newSchedulerForDeterministicTest()
	s.WithPRMergeRunner(&fakePRMergeRunner{result: pmstages.PRMergeResult{
		Path: pmstages.PathMerged, PRNumber: 42, PRState: "MERGED",
		Reason: pmstages.ReasonCleanMerged, HeadRefName: prMergeCleanupHeadBranch,
	}})
	rs := state.NewRuntimeState("nightgauge/nightgauge", 42, "item-id", testRunID())
	rs.BeginStage(state.StagePRMerge)
	item := types.BoardItem{Number: 42, Repo: "nightgauge/nightgauge"}
	merged, _, _, _ := s.tryDeterministicPRMerge(context.Background(), state.StagePRMerge, rs, item, worktreeDir)
	if !merged {
		t.Fatalf("tryDeterministicPRMerge returned false, want true")
	}
	return rs
}

func TestScheduler_PRMerge_Deterministic_CleansUpRemoteBranch(t *testing.T) {
	t.Parallel()

	f := setupPRMergeCleanupFixture(t)
	mainDir, originDir, worktreeDir := f.mainDir, f.originDir, f.worktreeDir
	const headBranch = prMergeCleanupHeadBranch

	s := newSchedulerForDeterministicTest()
	det := &fakePRMergeRunner{result: pmstages.PRMergeResult{
		Path: pmstages.PathMerged, PRNumber: 42, PRState: "MERGED",
		Reason: pmstages.ReasonCleanMerged, HeadRefName: headBranch,
	}}
	s.WithPRMergeRunner(det)

	rs := state.NewRuntimeState("nightgauge/nightgauge", 42, "item-id", testRunID())
	rs.BeginStage(state.StagePRMerge)
	item := types.BoardItem{Number: 42, Repo: "nightgauge/nightgauge"}

	merged, _, _, _ := s.tryDeterministicPRMerge(context.Background(), state.StagePRMerge, rs, item, worktreeDir)
	if !merged {
		t.Fatalf("tryDeterministicPRMerge returned false, want true")
	}

	if remoteBranchExistsForCleanupTest(originDir, headBranch) {
		t.Errorf("origin still carries refs/heads/%s after the deterministic merge — remote branch cleanup did not run",
			headBranch)
	}

	// Cleanup must be push-based, never a checkout: both checkouts are
	// exactly where they started.
	if got := currentBranchForCleanupTest(t, mainDir); got != "main" {
		t.Errorf("primary checkout moved off main during cleanup: now on %q", got)
	}
	if got := currentBranchForCleanupTest(t, worktreeDir); got != headBranch {
		t.Errorf("run worktree moved off %q during cleanup: now on %q", headBranch, got)
	}
}

// TestScheduler_PRMerge_Deterministic_NoHeadRefSkipsCleanup asserts that
// cleanupMergedRemoteBranch is a no-op (no git service touched) when the
// deterministic result carries no HeadRefName — the shape every pre-#589 fake
// PRMergeRunner in this file already returns, so existing callers must not
// regress by suddenly requiring a real git repo at workdir.
func TestScheduler_PRMerge_Deterministic_NoHeadRefSkipsCleanup(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	det := &fakePRMergeRunner{result: pmstages.PRMergeResult{
		Path: pmstages.PathMerged, PRNumber: 99, PRState: "MERGED", Reason: pmstages.ReasonAlreadyMerged,
	}}
	s.WithPRMergeRunner(det)

	rs := state.NewRuntimeState("owner/repo", 42, "item-id", testRunID())
	rs.BeginStage(state.StagePRMerge)
	item := types.BoardItem{Number: 42, Repo: "owner/repo"}

	// workspaceRoot "/tmp" is not a git repo — if cleanup ran unconditionally
	// this would either panic or, worse, silently walk up to an unrelated
	// repository (git.NewService with an empty HeadRefName must never be
	// called at all).
	merged, _, _, _ := s.tryDeterministicPRMerge(context.Background(), state.StagePRMerge, rs, item, "/tmp")
	if !merged {
		t.Fatalf("tryDeterministicPRMerge returned false, want true")
	}
}

// TestScheduler_PRMerge_NilRunner_NoOp asserts that with no runner registered,
// the hook is a no-op (returns false, no panic).
func TestScheduler_PRMerge_NilRunner_NoOp(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	// no WithPRMergeRunner — prMergeRunner is nil

	rs := state.NewRuntimeState("owner/repo", 42, "item-id", testRunID())
	rs.BeginStage(state.StagePRMerge)
	item := types.BoardItem{Number: 42, Repo: "owner/repo"}

	merged, _, _, _ := s.tryDeterministicPRMerge(context.Background(), state.StagePRMerge, rs, item, "/tmp")
	if merged {
		t.Errorf("nil runner should produce merged=false")
	}
	if got := rs.StageExecutionPath(state.StagePRMerge); got != "" {
		t.Errorf("execution_path should not be set when runner is nil, got %q", got)
	}
}

// TestScheduler_PRMerge_Deterministic_CleansUpRemoteBranchOverSSH is #1921's
// acceptance case. A local bare origin has no delete_branch_on_merge, so the
// branch survives unless the pipeline deletes it. Before the fix, an SSH
// origin with GITHUB_TOKEN set failed that delete with "invalid auth method"
// and logged it as "likely already deleted".
//
// Serial: sets the environment.
func TestScheduler_PRMerge_Deterministic_CleansUpRemoteBranchOverSSH(t *testing.T) {
	f := setupPRMergeCleanupFixture(t)

	// A fake ssh that runs git's remote command locally, so origin is a real
	// ssh:// URL to go-git and still reachable to the git CLI.
	fakeSSH := filepath.Join(t.TempDir(), "fake-ssh")
	if err := os.WriteFile(fakeSSH, []byte("#!/bin/sh\nexec sh -c \"$2\"\n"), 0o755); err != nil {
		t.Fatalf("write fake ssh: %v", err)
	}
	t.Setenv("GIT_SSH_COMMAND", fakeSSH)
	t.Setenv("GIT_SSH_VARIANT", "simple")
	t.Setenv("GITHUB_TOKEN", "ghp_fixture_token_not_real")
	gitRunForCleanupTest(t, f.mainDir, "remote", "set-url", "origin", "ssh://fixture.invalid"+f.originDir)

	rs := runDeterministicMergeForCleanupTest(t, f.worktreeDir)

	if remoteBranchExistsForCleanupTest(f.originDir, prMergeCleanupHeadBranch) {
		t.Errorf("origin still carries refs/heads/%s after the merge; stage output: %q",
			prMergeCleanupHeadBranch, rs.StageOutputTail(state.StagePRMerge))
	}
	if tail := rs.StageOutputTail(state.StagePRMerge); tail != "" {
		t.Errorf("a successful cleanup put text in the stage output: %q", tail)
	}
}

// TestScheduler_PRMerge_Deterministic_RemoteCleanupFailureIsSurfaced: a delete
// the remote refuses is reported as itself, in the stage's captured output,
// without failing a stage whose merge already landed.
//
// Serial: sets the environment.
func TestScheduler_PRMerge_Deterministic_RemoteCleanupFailureIsSurfaced(t *testing.T) {
	f := setupPRMergeCleanupFixture(t)
	t.Setenv("GITHUB_TOKEN", "")
	hook := filepath.Join(f.originDir, "hooks", "pre-receive")
	script := "#!/bin/sh\necho 'protected branch: deletion refused' >&2\nexit 1\n"
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatalf("write pre-receive hook: %v", err)
	}

	rs := runDeterministicMergeForCleanupTest(t, f.worktreeDir)

	if !remoteBranchExistsForCleanupTest(f.originDir, prMergeCleanupHeadBranch) {
		t.Fatal("fixture is not discriminating: origin lost the branch despite the refusing hook")
	}
	tail := rs.StageOutputTail(state.StagePRMerge)
	if !strings.Contains(tail, "still on origin") || !strings.Contains(tail, "deletion refused") {
		t.Errorf("stage output does not report the refused delete as itself: %q", tail)
	}
	if strings.Contains(tail, "already") {
		t.Errorf("a refused delete was reported as already deleted: %q", tail)
	}
}
