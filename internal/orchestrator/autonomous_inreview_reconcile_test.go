package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/depgraph"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/pkg/types"
)

func prListJSON(t *testing.T) func(ctx context.Context, args ...string) ([]byte, error) {
	t.Helper()
	return func(_ context.Context, args ...string) ([]byte, error) {
		if !ghArgsContain(args, "list") {
			return []byte("[]"), nil
		}
		// Two open PRs; only feat/43-… belongs to issue 43 and is DIRTY.
		return []byte(`[
			{"number":64,"headRefName":"feat/43-baker-role-stats","mergeStateStatus":"DIRTY"},
			{"number":70,"headRefName":"feat/99-unrelated","mergeStateStatus":"CLEAN"}
		]`), nil
	}
}

// Serial: swaps package var reconcileExecGh (via stubReconcileGh).
func TestOpenPRMergeStateForIssue_MatchesBranch(t *testing.T) {
	stubReconcileGh(t, prListJSON(t))
	as := &AutonomousScheduler{}
	state, ok := as.openPRMergeStateForIssue(context.Background(), "nightgauge/acmeapp-platform", 43)
	if !ok || state != "DIRTY" {
		t.Fatalf("got (%q,%v), want (DIRTY,true)", state, ok)
	}
}

// Serial: swaps package var reconcileExecGh (via stubReconcileGh).
func TestOpenPRMergeStateForIssue_NoMatch(t *testing.T) {
	stubReconcileGh(t, prListJSON(t))
	as := &AutonomousScheduler{}
	if _, ok := as.openPRMergeStateForIssue(context.Background(), "nightgauge/acmeapp-platform", 12345); ok {
		t.Fatal("expected no match for an issue with no open PR")
	}
}

// Serial: swaps package var reconcileExecGh (via stubReconcileGh).
func TestOpenPRMergeStateForIssue_GhError(t *testing.T) {
	stubReconcileGh(t, func(_ context.Context, _ ...string) ([]byte, error) {
		return nil, context.DeadlineExceeded
	})
	as := &AutonomousScheduler{}
	if _, ok := as.openPRMergeStateForIssue(context.Background(), "nightgauge/acmeapp-platform", 43); ok {
		t.Fatal("expected (_,false) on gh error (fail-closed)")
	}
}

func TestNodeHasEpicLabel(t *testing.T) {
	t.Parallel()

	if !nodeHasEpicLabel(&depgraph.Node{Labels: []string{"component:platform", "type:epic"}}) {
		t.Error("expected true for type:epic")
	}
	if nodeHasEpicLabel(&depgraph.Node{Labels: []string{"type:feature"}}) {
		t.Error("expected false for non-epic")
	}
}

// TestReconcileStuckInReview_SkipsCleanPR: an In-review issue whose PR is CLEAN
// (legitimately awaiting the merge stage) must NOT be moved/retried.
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGh).
func TestReconcileStuckInReview_SkipsCleanPR(t *testing.T) {
	stubReconcileGh(t, func(_ context.Context, _ ...string) ([]byte, error) {
		return []byte(`[{"number":64,"headRefName":"feat/43-x","mergeStateStatus":"CLEAN"}]`), nil
	})
	as := &AutonomousScheduler{}
	g := &depgraph.Graph{Nodes: map[string]*depgraph.Node{
		"nightgauge/acmeapp-platform#43": {Repo: "nightgauge/acmeapp-platform", Number: 43, State: "OPEN", BoardStatus: "In review"},
	}}
	as.reconcileStuckInReviewPRs(context.Background(), g)
	if len(as.inReviewRecoveryAttempts) != 0 {
		t.Fatalf("CLEAN PR must not be recovered; attempts=%v", as.inReviewRecoveryAttempts)
	}
	if g.Nodes["nightgauge/acmeapp-platform#43"].BoardStatus != "In review" {
		t.Fatal("CLEAN PR node status should be unchanged")
	}
}

// TestOpenPRMergeStatesForRepo_BatchesOneCall: the batched lookup returns a
// number→state map from a SINGLE gh pr list, and openPRMergeStateForIssue
// delegates to it. This is the quota-saving contract (#3896).
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGh).
func TestOpenPRMergeStatesForRepo_BatchesOneCall(t *testing.T) {
	calls := 0
	stubReconcileGh(t, func(_ context.Context, _ ...string) ([]byte, error) {
		calls++
		return []byte(`[
			{"number":64,"headRefName":"feat/43-x","mergeStateStatus":"DIRTY"},
			{"number":65,"headRefName":"feat/44-y","mergeStateStatus":"BEHIND"},
			{"number":66,"headRefName":"feat/45-z","mergeStateStatus":"CLEAN"}
		]`), nil
	})
	as := &AutonomousScheduler{}
	states, ok := as.openPRMergeStatesForRepo(context.Background(), "nightgauge/acmeapp-platform")
	if !ok || calls != 1 {
		t.Fatalf("got ok=%v calls=%d, want ok=true calls=1", ok, calls)
	}
	if states[43].MergeState != "DIRTY" || states[44].MergeState != "BEHIND" || states[45].MergeState != "CLEAN" {
		t.Fatalf("unexpected states map: %v", states)
	}
}

// TestReconcileStuckInReview_OneCallPerRepo: with multiple in-review nodes in
// the same repo, the sweep must issue exactly ONE gh pr list for that repo
// (was one-per-node before #3896).
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGh).
func TestReconcileStuckInReview_OneCallPerRepo(t *testing.T) {
	calls := 0
	stubReconcileGh(t, func(_ context.Context, _ ...string) ([]byte, error) {
		calls++
		// Two stuck PRs in the same repo; none mergeable (so no MoveStatus,
		// which would need a real project service) — we only assert call count.
		return []byte(`[
			{"number":64,"headRefName":"feat/43-x","mergeStateStatus":"CLEAN"},
			{"number":65,"headRefName":"feat/44-y","mergeStateStatus":"CLEAN"}
		]`), nil
	})
	as := &AutonomousScheduler{}
	g := &depgraph.Graph{Nodes: map[string]*depgraph.Node{
		"nightgauge/acmeapp-platform#43": {Repo: "nightgauge/acmeapp-platform", Number: 43, State: "OPEN", BoardStatus: "In review"},
		"nightgauge/acmeapp-platform#44": {Repo: "nightgauge/acmeapp-platform", Number: 44, State: "OPEN", BoardStatus: "In review"},
	}}
	as.reconcileStuckInReviewPRs(context.Background(), g)
	if calls != 1 {
		t.Fatalf("expected exactly 1 gh pr list for the repo, got %d", calls)
	}
}

// TestReconcileStuckInReview_SkipsNonInReviewAndEpics: only In-review,
// non-epic nodes are considered.
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGh).
func TestReconcileStuckInReview_SkipsNonInReviewAndEpics(t *testing.T) {
	called := false
	stubReconcileGh(t, func(_ context.Context, _ ...string) ([]byte, error) {
		called = true
		return []byte(`[{"number":1,"headRefName":"feat/1-x","mergeStateStatus":"DIRTY"}]`), nil
	})
	as := &AutonomousScheduler{}
	g := &depgraph.Graph{Nodes: map[string]*depgraph.Node{
		"r#1": {Repo: "nightgauge/r", Number: 1, State: "OPEN", BoardStatus: "Ready"},                                    // not in review
		"r#2": {Repo: "nightgauge/r", Number: 2, State: "OPEN", BoardStatus: "In review", Labels: []string{"type:epic"}}, // epic
		"r#3": {Repo: "nightgauge/r", Number: 3, State: "CLOSED", BoardStatus: "In review"},                              // closed
	}}
	as.reconcileStuckInReviewPRs(context.Background(), g)
	if called {
		t.Fatal("no gh PR lookup should run for Ready/epic/closed nodes")
	}
}

// TestRefreshBlockedReadyPRs_PopulatesInReviewPRBacked (#281): the sweep
// records "In review" nodes with a confirmed OPEN PR into inReviewPRBacked,
// and leaves out "In review" nodes with no confirmed PR — sharing one
// gh-pr-list call per repo with the existing blockedReadyPRIssues sweep.
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGh).
func TestRefreshBlockedReadyPRs_PopulatesInReviewPRBacked(t *testing.T) {
	calls := 0
	stubReconcileGh(t, func(_ context.Context, args ...string) ([]byte, error) {
		if !ghArgsContain(args, "list") {
			return []byte("[]"), nil
		}
		calls++
		return []byte(`[{"number":10,"headRefName":"feat/1-backed","mergeStateStatus":"CLEAN"}]`), nil
	})

	as := &AutonomousScheduler{config: AutonomousConfig{}, state: &AutonomousState{}}
	g := &depgraph.Graph{Nodes: map[string]*depgraph.Node{
		"O/app#1": {Repo: "O/app", Number: 1, State: "OPEN", BoardStatus: "In review"}, // confirmed PR → backed
		"O/app#2": {Repo: "O/app", Number: 2, State: "OPEN", BoardStatus: "In review"}, // no PR → not backed
	}}

	as.refreshBlockedReadyPRs(context.Background(), g)

	if calls != 1 {
		t.Fatalf("expected exactly 1 gh pr list for the repo, got %d", calls)
	}
	if !as.inReviewPRBacked["O/app#1"] {
		t.Error("expected O/app#1 (In review, confirmed PR) to be marked backed")
	}
	if as.inReviewPRBacked["O/app#2"] {
		t.Error("expected O/app#2 (In review, no PR) NOT marked backed")
	}
}

// TestRefreshBlockedReadyPRs_QueryFailure_LeavesInReviewPRBackedEmpty: a
// failed gh query must fail closed — the repo's "In review" nodes contribute
// nothing to inReviewPRBacked, never a silent "satisfied".
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGh).
func TestRefreshBlockedReadyPRs_QueryFailure_LeavesInReviewPRBackedEmpty(t *testing.T) {
	stubReconcileGh(t, func(_ context.Context, _ ...string) ([]byte, error) {
		return nil, context.DeadlineExceeded
	})

	as := &AutonomousScheduler{config: AutonomousConfig{}, state: &AutonomousState{}}
	g := &depgraph.Graph{Nodes: map[string]*depgraph.Node{
		"O/app#1": {Repo: "O/app", Number: 1, State: "OPEN", BoardStatus: "In review"},
	}}

	as.refreshBlockedReadyPRs(context.Background(), g)

	if len(as.inReviewPRBacked) != 0 {
		t.Fatalf("gh error must leave inReviewPRBacked empty (fail-closed); got %v", as.inReviewPRBacked)
	}
}

// TestEvaluateDeps_InReviewWithoutPRBacking_Blocks (#281): a dep whose board
// status is "In review" but has no confirmed OPEN PR must NOT satisfy the
// blockedBy edge — the status string alone is not evidence.
func TestEvaluateDeps_InReviewWithoutPRBacking_Blocks(t *testing.T) {
	t.Parallel()

	g := &depgraph.Graph{Nodes: map[string]*depgraph.Node{
		"O/app#1": {Repo: "O/app", Number: 1, State: "OPEN", BoardStatus: "In review"},
	}}
	res := evaluateDeps([]string{"O/app#1"}, g, nil, nil)
	if !res.blocked {
		t.Fatal("expected blocked=true for In-review dep with no PR-backing evidence")
	}
}

// TestEvaluateDeps_OpenBlockerBlocksWhateverItsStatus (#2706): an OPEN blocker
// holds its dependents in every column. A `Refs` merge can leave one Done, and
// an open PR does not prove the dependents' contract exists.
func TestEvaluateDeps_OpenBlockerBlocksWhateverItsStatus(t *testing.T) {
	t.Parallel()

	for _, status := range []string{"Done", "In review", "Ready"} {
		g := &depgraph.Graph{Nodes: map[string]*depgraph.Node{
			"O/app#1": {Repo: "O/app", Number: 1, State: "OPEN", BoardStatus: status},
		}}
		if res := evaluateDeps([]string{"O/app#1"}, g, nil, nil); !res.blocked {
			t.Errorf("status %q: an OPEN blocker released its dependent: %+v", status, res)
		}
	}
}

// TestIsBlocked_OpenBlockerKeysOnState (#2706): the Go scheduler's gate reads
// the blocker's issue state; a board status is not part of its input.
func TestIsBlocked_OpenBlockerKeysOnState(t *testing.T) {
	t.Parallel()

	item := types.BoardItem{Number: 2, BlockedBy: []types.BlockingRef{{Number: 1, State: "OPEN"}}}
	blocked, err := (&Scheduler{}).isBlocked(context.Background(), item)
	if err != nil || !blocked {
		t.Fatalf("isBlocked = %v, %v; want true for an OPEN blocker", blocked, err)
	}
}

// TestPromotion_OpenDoneBlockerHoldsItsDependent reproduces the #2684 incident's
// board: a `Refs` merge left the blocker OPEN and Done, with a dependent in
// Backlog. Neither Backlog promotion path may move the dependent. The independent
// node is promoted, which is what really happened to #2702: it had no edge to
// #2684, and promoteUnblockedToReady sweeps every Backlog node (#288).
//
// Serial: sets the environment (via newAutonomousForCascadeTest).
func TestPromotion_OpenDoneBlockerHoldsItsDependent(t *testing.T) {
	const repo = "nightgauge/nightgauge"
	paths := map[string]func(as *AutonomousScheduler){
		"cascade": func(as *AutonomousScheduler) { as.promoteUnblockedToReady(as.backgroundContext(), repo, 2684) },
		"startup": func(as *AutonomousScheduler) { as.promoteUnblockedOnStartup(context.Background()) },
	}
	for name, promote := range paths {
		t.Run(name, func(t *testing.T) {
			as := newAutonomousForCascadeTest(t, 3, 30*time.Minute)
			blocker := &depgraph.Node{Repo: repo, Number: 2684, State: "OPEN", BoardStatus: "Done"}
			dependent := &depgraph.Node{
				Repo: repo, Number: 2703, State: "OPEN", BoardStatus: "Backlog",
				Priority: "P1", Labels: []string{"type:bug"}, AuthorLogin: "maintainer",
			}
			independent := &depgraph.Node{
				Repo: repo, Number: 2702, State: "OPEN", BoardStatus: "Backlog",
				Priority: "P1", Labels: []string{"type:bug"}, AuthorLogin: "maintainer",
			}
			edges := []depgraph.Edge{{From: dependent.ID(), To: blocker.ID()}}
			as.buildGraphFn = func(_ context.Context) (*depgraph.Graph, error) {
				return buildTestGraph([]*depgraph.Node{blocker, dependent, independent}, edges), nil
			}

			promote(as)
			as.drainBackground()

			if as.state.LastPromotionEligible != 1 {
				t.Errorf("LastPromotionEligible = %d, want 1: only the independent node may promote", as.state.LastPromotionEligible)
			}
			if got := as.state.LastPromotionRejectionReasons["open-blocker"]; got != 1 {
				t.Errorf("open-blocker rejections = %d, want 1: %v", got, as.state.LastPromotionRejectionReasons)
			}
		})
	}
}

// TestPromotion_BlockerMissingFromGraphHoldsItsDependent (#2744): both promotion
// paths hold a dependent whose blocker the graph does not hold, even when an
// in-graph blocker listed first is closed. The off-board blocker is CLOSED in
// reality, but promotion cannot know that, so it fails closed. The test fails
// if either caller goes back to Graph.Adjacency, which drops the dangling edge.
//
// Serial: newAutonomousForCascadeTest calls t.Setenv.
func TestPromotion_BlockerMissingFromGraphHoldsItsDependent(t *testing.T) {
	const repo = "nightgauge/nightgauge"
	paths := map[string]func(as *AutonomousScheduler){
		"cascade": func(as *AutonomousScheduler) { as.promoteUnblockedToReady(as.backgroundContext(), repo, 2684) },
		"startup": func(as *AutonomousScheduler) { as.promoteUnblockedOnStartup(context.Background()) },
	}
	for name, promote := range paths {
		t.Run(name, func(t *testing.T) {
			as := newAutonomousForCascadeTest(t, 3, 30*time.Minute)
			closedBlocker := &depgraph.Node{Repo: repo, Number: 2684, State: "CLOSED", BoardStatus: "Done"}
			// Deliberately left out of the graph: only its ID is used.
			offBoard := depgraph.NodeID{Repo: repo, Number: 2690}
			dependent := &depgraph.Node{
				Repo: repo, Number: 2703, State: "OPEN", BoardStatus: "Backlog",
				Priority: "P1", Labels: []string{"type:bug"}, AuthorLogin: "maintainer",
			}
			independent := &depgraph.Node{
				Repo: repo, Number: 2702, State: "OPEN", BoardStatus: "Backlog",
				Priority: "P1", Labels: []string{"type:bug"}, AuthorLogin: "maintainer",
			}
			edges := []depgraph.Edge{
				{From: dependent.ID(), To: closedBlocker.ID()},
				{From: dependent.ID(), To: offBoard},
			}
			as.buildGraphFn = func(_ context.Context) (*depgraph.Graph, error) {
				return buildTestGraph([]*depgraph.Node{closedBlocker, dependent, independent}, edges), nil
			}

			promote(as)
			as.drainBackground()

			if as.state.LastPromotionEligible != 1 {
				t.Errorf("LastPromotionEligible = %d, want 1: only the independent node may promote", as.state.LastPromotionEligible)
			}
			if got := as.state.LastPromotionRejectionReasons["unresolved-blocker"]; got != 1 {
				t.Errorf("unresolved-blocker rejections = %d, want 1: %v", got, as.state.LastPromotionRejectionReasons)
			}
		})
	}
}

func TestIsTriagedAndUnblocked_OpenBlockerBlocksWhateverItsStatus(t *testing.T) {
	t.Parallel()

	dependent := &depgraph.Node{
		Repo: "O/app", Number: 2, State: "OPEN", BoardStatus: "Backlog",
		Priority: "P1", Labels: []string{"type:bug"},
	}
	eligible := func(*depgraph.Node) bool { return true }
	for _, status := range []string{"Done", "In review", "Ready", ""} {
		blocker := &depgraph.Node{Repo: "O/app", Number: 1, State: "OPEN", BoardStatus: status}
		g := buildTestGraph([]*depgraph.Node{blocker, dependent}, []depgraph.Edge{{From: dependent.ID(), To: blocker.ID()}})
		if isTriagedAndUnblocked(dependent, g, g.Adjacency(), eligible) {
			t.Errorf("status %q: an OPEN blocker released its dependent", status)
		}
	}
}

// TestPromotionCause: the promotion log names a cause only for a real dependent
// of the completed issue.
func TestPromotionCause(t *testing.T) {
	t.Parallel()

	dependents := []string{"O/app#2"}
	if got, want := promotionCause(dependents, "O/app#2", "O/app#1"), "unblocked by O/app#1"; got != want {
		t.Errorf("dependent: got %q, want %q", got, want)
	}
	if got := promotionCause(dependents, "O/app#3", "O/app#1"); strings.Contains(got, "unblocked by") {
		t.Errorf("independent node reported as unblocked: %q", got)
	}
}

// TestReconcileThenRefresh_BehindPRIsDispatchedNextFreshCycle (#2544): the
// in-review sweep hands a BEHIND PR back to Ready so pr-merge can rebase it; the
// next fresh scan's dispatch guard must not then hold that issue for a human.
// The two sweeps used to contradict each other and strand the issue in Ready. A
// BEHIND PR that also fails a required check stays blocked (#159).
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGh).
func TestReconcileThenRefresh_BehindPRIsDispatchedNextFreshCycle(t *testing.T) {
	tests := []struct {
		name        string
		conclusion  string
		wantBlocked bool
	}{
		{name: "green and only behind is dispatched", conclusion: "SUCCESS", wantBlocked: false},
		{name: "behind with a failing required check stays blocked", conclusion: "FAILURE", wantBlocked: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stub := &blockedPRGhStub{
				prListJSON: `[{"number":77,"headRefName":"feat/1-x","baseRefName":"main","mergeStateStatus":"BEHIND",
					"statusCheckRollup":[{"__typename":"CheckRun","name":"ci","status":"COMPLETED","conclusion":"` + tc.conclusion + `"}]}]`,
				rulesJSON: strictRulesJSON(true),
			}
			stubReconcileGh(t, stub.exec)

			as := &AutonomousScheduler{config: AutonomousConfig{}, state: &AutonomousState{}}
			g := &depgraph.Graph{Nodes: map[string]*depgraph.Node{
				"O/app#1": {Repo: "O/app", Number: 1, State: "OPEN", BoardStatus: "In review"},
			}}

			// Cycle 1, in autonomous.go's order: refresh first (In review is not
			// a dispatch candidate), then the in-review handoff.
			as.refreshBlockedReadyPRs(context.Background(), g)
			if as.blockedReadyPRIssues["O/app#1"] {
				t.Fatal("an In-review issue must not be in the dispatch-blocked set")
			}
			// reconcileStuckInReviewPRs needs a live project service for
			// MoveStatus; apply its documented in-graph effect directly.
			g.Nodes["O/app#1"].BoardStatus = "Ready"

			// Cycle 2: the next fresh scan.
			as.refreshBlockedReadyPRs(context.Background(), g)
			if got := as.blockedReadyPRIssues["O/app#1"]; got != tc.wantBlocked {
				t.Fatalf("blocked=%v, want %v (set=%v)", got, tc.wantBlocked, as.blockedReadyPRIssues)
			}
			if !tc.wantBlocked && as.readyOpenPRs["O/app#1"] != 77 {
				t.Fatalf("expected resume at pr-merge with PR 77; readyOpenPRs=%v", as.readyOpenPRs)
			}
		})
	}
}

// TestIsEnqueueFailedCleanPR: the reconcile recovers a CLEAN, green PR only
// when its last run ended with an exhausted enqueue (#2729).
func TestIsEnqueueFailedCleanPR(t *testing.T) {
	t.Parallel()

	const repo = "nightgauge/acmeapp-platform"
	cases := []struct {
		name       string
		kind       string
		mergeState string
		failed     []string
		want       bool
	}{
		{"clean green enqueue-failed", TerminalKindMergeQueueEnqueueFailed, "CLEAN", nil, true},
		{"clean green other kind", TerminalKindPrMergeUnmerged, "CLEAN", nil, false},
		{"clean with failed check", TerminalKindMergeQueueEnqueueFailed, "CLEAN", []string{"ci"}, false},
		{"blocked enqueue-failed", TerminalKindMergeQueueEnqueueFailed, "BLOCKED", nil, false},
		{"clean green infra-failed stays for a human", TerminalKindMergeQueueInfraFailed, "CLEAN", nil, false},
		{"blocked infra-failed", TerminalKindMergeQueueInfraFailed, "BLOCKED", nil, false},
		{"clean green base-failed is never re-admitted on its own", TerminalKindMergeQueueBaseFailed, "CLEAN", nil, false},
		{"no failure record", "", "CLEAN", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			as := &AutonomousScheduler{state: &AutonomousState{}}
			if tc.kind != "" {
				as.state.Failed = []FailedItem{{Repo: repo, Number: 43, Kind: tc.kind}}
			}
			got := as.isEnqueueFailedCleanPR(repo, 43, tc.mergeState, openPR{Number: 64, MergeState: tc.mergeState, FailedChecks: tc.failed})
			if got != tc.want {
				t.Fatalf("isEnqueueFailedCleanPR = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestReconcileStuckInReview_EnqueueFailedCleanPR_RespectsCap: a recovered
// enqueue-failed PR is still bounded by maxInReviewRecoveryAttempts.
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGh).
func TestReconcileStuckInReview_EnqueueFailedCleanPR_RespectsCap(t *testing.T) {
	stubReconcileGh(t, func(_ context.Context, _ ...string) ([]byte, error) {
		return []byte(`[{"number":64,"headRefName":"feat/43-x","mergeStateStatus":"CLEAN"}]`), nil
	})
	key := "nightgauge/acmeapp-platform#43"
	as := &AutonomousScheduler{
		state:                    &AutonomousState{Failed: []FailedItem{{Repo: "nightgauge/acmeapp-platform", Number: 43, Kind: TerminalKindMergeQueueEnqueueFailed}}},
		inReviewRecoveryAttempts: map[string]int{key: maxInReviewRecoveryAttempts},
	}
	g := &depgraph.Graph{Nodes: map[string]*depgraph.Node{
		key: {Repo: "nightgauge/acmeapp-platform", Number: 43, State: "OPEN", BoardStatus: "In review"},
	}}
	as.reconcileStuckInReviewPRs(context.Background(), g)
	if as.inReviewRecoveryAttempts[key] != maxInReviewRecoveryAttempts || g.Nodes[key].BoardStatus != "In review" {
		t.Fatalf("capped PR must be left alone: attempts=%d status=%s", as.inReviewRecoveryAttempts[key], g.Nodes[key].BoardStatus)
	}
}

// TestRefreshBlockedReadyPRs_InheritedFailureResumesOnMovedBase pins #3179:
// a PR parked by an inherited CI failure is dispatched once the base branch
// has moved past the base_sha pr-merge recorded, and stays parked otherwise.
//
// Serial: swaps package var reconcileReadPrBlocker.
func TestRefreshBlockedReadyPRs_InheritedFailureResumesOnMovedBase(t *testing.T) {
	cases := []struct {
		name       string
		record     prBlockerRecord
		hasRecord  bool
		baseHead   string
		dispatched bool
		lookups    int
	}{
		{"base moved: dispatched", prBlockerRecord{Classification: "inherited-ci-failure: gates", BaseSHA: "aaa"}, true, "bbb", true, 1},
		{"base unchanged: parked", prBlockerRecord{Classification: "inherited-ci-failure: gates", BaseSHA: "aaa"}, true, "aaa", false, 1},
		{"no base_sha: parked", prBlockerRecord{Classification: "inherited-ci-failure: gates"}, true, "bbb", false, 0},
		{"not inherited: parked", prBlockerRecord{Classification: "required-check-config-mismatch:x", BaseSHA: "aaa"}, true, "bbb", false, 0},
		{"no record: parked", prBlockerRecord{}, false, "bbb", false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubReconcileGh(t, func(_ context.Context, args ...string) ([]byte, error) {
				if !ghArgsContain(args, "list") {
					return []byte("[]"), nil
				}
				return []byte(`[{"number":10,"headRefName":"feat/1-x","baseRefName":"main","mergeStateStatus":"BLOCKED"}]`), nil
			})
			origRead, origHead := reconcileReadPrBlocker, reconcileBaseHead
			t.Cleanup(func() { reconcileReadPrBlocker, reconcileBaseHead = origRead, origHead })
			reconcileReadPrBlocker = func(_ *AutonomousScheduler, issue, prNumber int) (prBlockerRecord, bool) {
				if issue != 1 || prNumber != 10 {
					t.Errorf("record read for issue %d PR %d, want 1/10", issue, prNumber)
				}
				return tc.record, tc.hasRecord
			}
			lookups := 0
			reconcileBaseHead = func(_ context.Context, repo, base string) (string, error) {
				lookups++
				if repo != "O/app" || base != "main" {
					t.Errorf("base lookup %s@%s, want O/app@main", repo, base)
				}
				return tc.baseHead, nil
			}

			as := &AutonomousScheduler{config: AutonomousConfig{}, state: &AutonomousState{}}
			g := &depgraph.Graph{Nodes: map[string]*depgraph.Node{
				"O/app#1": {Repo: "O/app", Number: 1, State: "OPEN", BoardStatus: "Ready"},
			}}
			as.refreshBlockedReadyPRs(context.Background(), g)

			_, dispatched := as.readyOpenPRs["O/app#1"]
			if dispatched != tc.dispatched || as.blockedReadyPRIssues["O/app#1"] == tc.dispatched {
				t.Errorf("dispatched=%v blocked=%v, want dispatched=%v", dispatched, as.blockedReadyPRIssues["O/app#1"], tc.dispatched)
			}
			if lookups != tc.lookups {
				t.Errorf("base lookups = %d, want %d", lookups, tc.lookups)
			}
		})
	}
}

// TestReconcileStuckInReview_BaseFailureRetryMerge is #3979: an operator's
// Retry merge on a base failure moves its CLEAN, green PR back to Ready once,
// even past the automatic-recovery cap, without spending an attempt; without
// the retry, or on the next pass, the PR stays In review.
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGh).
func TestReconcileStuckInReview_BaseFailureRetryMerge(t *testing.T) {
	stubReconcileGh(t, func(_ context.Context, _ ...string) ([]byte, error) {
		return []byte(`[{"number":64,"headRefName":"feat/43-x","mergeStateStatus":"CLEAN"}]`), nil
	})
	const repo = "nightgauge/acmeapp-platform"
	key := repo + "#43"
	var moves []string
	as := &AutonomousScheduler{
		state:                    &AutonomousState{Failed: []FailedItem{{Repo: repo, Number: 43, Kind: TerminalKindMergeQueueBaseFailed}}},
		repos:                    []depgraph.RepoConfig{{Owner: "nightgauge", Name: "acmeapp-platform", Project: 7}},
		inReviewRecoveryAttempts: map[string]int{key: maxInReviewRecoveryAttempts},
		stuckInReviewMoveStatus: func(_ context.Context, _, _ string, _ int, _ gh.OwnerType, issue int, status string) error {
			moves = append(moves, fmt.Sprintf("#%d→%s", issue, status))
			return nil
		},
	}
	graph := func() *depgraph.Graph {
		return &depgraph.Graph{Nodes: map[string]*depgraph.Node{
			key: {Repo: repo, Number: 43, State: "OPEN", BoardStatus: "In review"},
		}}
	}

	g := graph()
	as.reconcileStuckInReviewPRs(context.Background(), g)
	if len(moves) != 0 || g.Nodes[key].BoardStatus != "In review" {
		t.Fatalf("a base failure was re-admitted without an operator retry: moves=%v", moves)
	}

	as.ClearIssueFailures(key)
	g = graph()
	as.reconcileStuckInReviewPRs(context.Background(), g)
	if len(moves) != 1 || moves[0] != "#43→Ready" || g.Nodes[key].BoardStatus != "Ready" {
		t.Fatalf("the retried base failure was not moved to Ready: moves=%v status=%s", moves, g.Nodes[key].BoardStatus)
	}
	if as.inReviewRecoveryAttempts[key] != maxInReviewRecoveryAttempts {
		t.Errorf("the operator retry spent an automatic attempt: %d", as.inReviewRecoveryAttempts[key])
	}
	if as.state.Failed[0].RetryMerge {
		t.Error("the retry mark was not consumed")
	}

	g = graph()
	as.reconcileStuckInReviewPRs(context.Background(), g)
	if len(moves) != 1 {
		t.Errorf("one retry re-admitted the PR twice: moves=%v", moves)
	}
}

// #4289: "Retry after fix" on a parked card re-admits an In-review issue whose
// PR is CLEAN once, outside the automatic bound; the dispatch then resumes at
// pr-merge. Without the retry a CLEAN PR stays In review.
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGh).
func TestReconcileStuckInReview_OperatorRetryAfterFix(t *testing.T) {
	stubReconcileGh(t, func(_ context.Context, _ ...string) ([]byte, error) {
		return []byte(`[{"number":70,"headRefName":"feat/50-x","mergeStateStatus":"CLEAN"}]`), nil
	})
	const repo = "nightgauge/acmeapp-platform"
	key := repo + "#50"
	var moves []string
	as := &AutonomousScheduler{
		state:                    &AutonomousState{Failed: []FailedItem{{Repo: repo, Number: 50, Kind: TerminalKindMergeQueueInfraFailed}}},
		repos:                    []depgraph.RepoConfig{{Owner: "nightgauge", Name: "acmeapp-platform", Project: 7}},
		inReviewRecoveryAttempts: map[string]int{key: maxInReviewRecoveryAttempts},
		stuckInReviewMoveStatus: func(_ context.Context, _, _ string, _ int, _ gh.OwnerType, issue int, status string) error {
			moves = append(moves, fmt.Sprintf("#%d→%s", issue, status))
			return nil
		},
	}
	graph := func() *depgraph.Graph {
		return &depgraph.Graph{Nodes: map[string]*depgraph.Node{
			key: {Repo: repo, Number: 50, State: "OPEN", BoardStatus: "In review"},
		}}
	}

	g := graph()
	as.reconcileStuckInReviewPRs(context.Background(), g)
	if len(moves) != 0 {
		t.Fatalf("a CLEAN PR was re-admitted without an operator retry: %v", moves)
	}

	as.ClearIssueFailures(key)
	if !as.state.RetryInReview[key] {
		t.Fatal("retry after fix did not record the retry")
	}
	g = graph()
	as.reconcileStuckInReviewPRs(context.Background(), g)
	if len(moves) != 1 || moves[0] != "#50→Ready" || g.Nodes[key].BoardStatus != "Ready" {
		t.Fatalf("the retried issue was not moved to Ready: moves=%v", moves)
	}
	if as.state.RetryInReview[key] {
		t.Error("the retry was not consumed")
	}
	if as.inReviewRecoveryAttempts[key] != maxInReviewRecoveryAttempts {
		t.Errorf("the operator retry spent an automatic attempt: %d", as.inReviewRecoveryAttempts[key])
	}

	as.refreshBlockedReadyPRs(context.Background(), g)
	if as.readyOpenPRs[key] != 70 {
		t.Errorf("dispatch does not resume at pr-merge: readyOpenPRs=%v", as.readyOpenPRs)
	}

	g = graph()
	as.reconcileStuckInReviewPRs(context.Background(), g)
	if len(moves) != 1 {
		t.Errorf("one retry re-admitted the issue twice: %v", moves)
	}
}

// #4289: a move error keeps the retry; a retry whose issue left In review is
// dropped so it cannot re-admit a later park.
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGh).
func TestReconcileStuckInReview_OperatorRetryKeptOnErrorPrunedWhenStale(t *testing.T) {
	stubReconcileGh(t, func(_ context.Context, _ ...string) ([]byte, error) {
		return []byte(`[{"number":70,"headRefName":"feat/50-x","mergeStateStatus":"BLOCKED"}]`), nil
	})
	const repo = "nightgauge/acmeapp-platform"
	key := repo + "#50"
	as := &AutonomousScheduler{
		state: &AutonomousState{RetryInReview: map[string]bool{key: true}},
		repos: []depgraph.RepoConfig{{Owner: "nightgauge", Name: "acmeapp-platform", Project: 7}},
		stuckInReviewMoveStatus: func(context.Context, string, string, int, gh.OwnerType, int, string) error {
			return fmt.Errorf("board down")
		},
	}
	node := &depgraph.Node{Repo: repo, Number: 50, State: "OPEN", BoardStatus: "In review"}
	g := &depgraph.Graph{Nodes: map[string]*depgraph.Node{key: node}}
	as.reconcileStuckInReviewPRs(context.Background(), g)
	if !as.state.RetryInReview[key] {
		t.Fatal("a failed move consumed the retry")
	}
	node.BoardStatus = "Ready"
	as.reconcileStuckInReviewPRs(context.Background(), g)
	if as.state.RetryInReview[key] {
		t.Error("a retry for an issue no longer In review was kept")
	}
}
