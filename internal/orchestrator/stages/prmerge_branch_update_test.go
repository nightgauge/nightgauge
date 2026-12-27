package stages

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/nightgauge/nightgauge/internal/forge"
	"github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/gittest"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/terminalkind"
)

// updateForge is a fake forge whose PR moves to the next head on each branch
// update. heads[i] is the sequence of snapshots read on head i; the last one
// repeats. writes records every mutating call in order.
type updateForge struct {
	mu        sync.Mutex
	heads     [][]PRViewSnapshot
	head      int
	read      int
	lag       int // views the old head survives after an accepted update
	lagLeft   int
	pending   bool
	stuck     bool // accept updates but never move the head
	updateErr error
	viewErrs  []error // returned by the first reads after an accepted update
	writes    []string
	expected  []string // the head each update expected
	repo      *string  // the PR's repository; nil means acme/web
	noHead    bool     // reads carry no head commit
}

func (f *updateForge) View(_ context.Context, _ int) (PRViewSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.writes) > 0 && len(f.viewErrs) > 0 {
		err := f.viewErrs[0]
		f.viewErrs = f.viewErrs[1:]
		return PRViewSnapshot{}, err
	}
	if f.pending {
		if f.lagLeft == 0 {
			f.pending = false
			f.head++
			f.read = 0
		} else {
			f.lagLeft--
		}
	}
	seq := f.heads[f.head]
	snap := seq[min(f.read, len(seq)-1)]
	f.read++
	snap.HeadOID = fmt.Sprintf("head-%d", f.head)
	if f.noHead {
		snap.HeadOID = ""
	}
	snap.Repo = "acme/web"
	if f.repo != nil {
		snap.Repo = *f.repo
	}
	return snap, nil
}

func (f *updateForge) Merge(_ context.Context, _ int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, "merge")
	f.heads[f.head] = []PRViewSnapshot{{State: "MERGED"}}
	return nil
}

func (f *updateForge) UpdatePRBranch(_ context.Context, owner, repo string, number int, expectedHeadSHA string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expected = append(f.expected, expectedHeadSHA)
	f.writes = append(f.writes, fmt.Sprintf("update %s/%s#%d", owner, repo, number))
	if f.updateErr != nil {
		return f.updateErr
	}
	if !f.stuck {
		f.pending, f.lagLeft = true, f.lag
	}
	return nil
}

func openPR(mergeState, conclusion string) PRViewSnapshot {
	return PRViewSnapshot{State: "OPEN", Mergeable: "MERGEABLE", MergeStateStatus: mergeState,
		ReviewDecision: "APPROVED", StatusCheckRollup: []PRStatusCheckRow{{Name: "ci", Conclusion: conclusion}}}
}

var (
	behindGreen = openPR("BEHIND", "SUCCESS")
	pendingCI   = openPR("BLOCKED", "")
	cleanGreen  = openPR("CLEAN", "SUCCESS")
)

func newUpdateRunner(f *updateForge) *DeterministicRunner {
	r := NewDeterministicRunnerWithClient(f)
	r.pollInterval, r.pollMax = 0, 1
	r.ciPollInterval, r.ciPollMax = 0, 5
	r.mergeabilityPollInterval, r.mergeabilityPollMax = 0, 5
	r.prContextRead = func(string, int) (int, error) { return 7, nil }
	r.syncWorktree = nil
	r.SetBranchUpdater(f)
	return r
}

const updateCall = "update acme/web#7"

func TestRun_BehindIsUpdatedThenMerged(t *testing.T) {
	cases := []struct {
		name        string
		forge       *updateForge
		wantUpdates int
	}{
		{"one base move, CI re-runs", &updateForge{heads: [][]PRViewSnapshot{{behindGreen}, {pendingCI, pendingCI, cleanGreen}}}, 1},
		{"behind twice then clean", &updateForge{heads: [][]PRViewSnapshot{{behindGreen}, {pendingCI, behindGreen}, {cleanGreen}}}, 2},
		{"behind with CI still running", &updateForge{heads: [][]PRViewSnapshot{{openPR("BEHIND", "")}, {cleanGreen}}}, 1},
		{"a read fails while the head moves", &updateForge{viewErrs: []error{errors.New("EOF")}, heads: [][]PRViewSnapshot{{behindGreen}, {cleanGreen}}}, 1},
		{"it was up to date after all", &updateForge{stuck: true, heads: [][]PRViewSnapshot{{behindGreen, cleanGreen}}}, 1},
		{"head lags the accepted update", &updateForge{lag: 3, heads: [][]PRViewSnapshot{{behindGreen}, {cleanGreen}}}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := newUpdateRunner(tc.forge).Run(context.Background(), 1, "acme/web", t.TempDir())
			if err != nil || res.Path != PathMerged {
				t.Fatalf("got %q %q err=%v, want merged", res.Path, res.Reason, err)
			}
			want := strings.Repeat(updateCall+",", tc.wantUpdates) + "merge"
			if got := strings.Join(tc.forge.writes, ","); got != want {
				t.Errorf("writes = %q, want %q", got, want)
			}
			if res.BranchUpdates != tc.wantUpdates {
				t.Errorf("BranchUpdates = %d, want %d", res.BranchUpdates, tc.wantUpdates)
			}
		})
	}
}

func alwaysBehind() *updateForge {
	f := &updateForge{}
	for i := 0; i < 10; i++ {
		f.heads = append(f.heads, []PRViewSnapshot{behindGreen})
	}
	return f
}

func TestRun_BaseKeepsMoving_PuntsAtTheLimit(t *testing.T) {
	f := alwaysBehind()
	res, _ := newUpdateRunner(f).Run(context.Background(), 1, "acme/web", t.TempDir())
	if res.Path != PathPunt || !strings.HasPrefix(res.Reason, ReasonBaseKeptMoving) || !strings.Contains(res.Reason, "3") {
		t.Fatalf("got %q %q, want a base-kept-moving punt naming 3 updates", res.Path, res.Reason)
	}
	assertClassifiesAsUnmerged(t, res.Reason)
	if len(f.writes) != github.MaxBranchUpdates || res.BranchUpdates != 3 {
		t.Errorf("writes = %v, BranchUpdates = %d, want exactly 3 updates", f.writes, res.BranchUpdates)
	}
}

// Two Runs on one context are two passes of one stage run and share the limit;
// two contexts are two runs on the scheduler's one runner and do not.
func TestRun_LimitIsPerStageRun(t *testing.T) {
	ctx := WithBranchUpdateBudget(context.Background(), 2)
	if WithBranchUpdateBudget(ctx, 0) != ctx {
		t.Fatal("an attached budget was replaced")
	}
	f := alwaysBehind()
	r := newUpdateRunner(f)
	first, _ := r.Run(ctx, 1, "acme/web", t.TempDir())
	second, _ := r.Run(ctx, 1, "acme/web", t.TempDir())
	if len(f.writes) != 1 || first.BranchUpdates != 3 || second.BranchUpdates != 3 {
		t.Fatalf("writes = %v, totals = %d/%d; want one update, both totals 3", f.writes, first.BranchUpdates, second.BranchUpdates)
	}
	if other, _ := r.Run(context.Background(), 1, "acme/web", t.TempDir()); other.BranchUpdates != 3 || len(f.writes) != 4 {
		t.Errorf("an independent run made %d updates (writes %v), want its own 3", other.BranchUpdates, f.writes)
	}
}

func TestRun_UpdateRefused(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantReason string
	}{
		{"conflict", fmt.Errorf("update: %w", github.ErrUpdateBranchConflict), "not-mergeable: CONFLICTING"},
		{"rate limit", fmt.Errorf("update branch for acme/web#7: %w: status 429", forge.ErrRateLimited), ReasonRateLimited},
		{"gated", fmt.Errorf("x: %w", github.ErrRateLimitGated), ReasonRateLimited},
		{"forbidden", errors.New("update branch for acme/web#4291: status 403: no access"),
			"branch-update-failed: update branch for acme/web#4291: status 403: no access"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &updateForge{updateErr: tc.err, heads: [][]PRViewSnapshot{{behindGreen}}}
			res, _ := newUpdateRunner(f).Run(context.Background(), 1, "acme/web", t.TempDir())
			if res.Path != PathPunt || res.Reason != tc.wantReason {
				t.Fatalf("got %q %q, want punt %q", res.Path, res.Reason, tc.wantReason)
			}
			if len(f.writes) != 1 || res.BranchUpdates != 0 {
				t.Errorf("writes = %v, BranchUpdates = %d; want one refused update and no merge", f.writes, res.BranchUpdates)
			}
		})
	}
}

func TestRun_BehindWithAnotherBlocker_IsNotUpdated(t *testing.T) {
	review := behindGreen
	review.ReviewDecision = "CHANGES_REQUESTED"
	for name, tc := range map[string]struct {
		snap   PRViewSnapshot
		reason string
	}{
		"failed check":    {openPR("BEHIND", "FAILURE"), ReasonFailedChecks},
		"blocking review": {review, ReasonReviewMissing},
	} {
		f := &updateForge{heads: [][]PRViewSnapshot{{tc.snap}}}
		res, _ := newUpdateRunner(f).Run(context.Background(), 1, "acme/web", t.TempDir())
		if res.Path != PathPunt || !strings.HasPrefix(res.Reason, tc.reason) || len(f.writes) != 0 {
			t.Errorf("%s: got %q %q writes=%v, want punt %q and no writes", name, res.Path, res.Reason, f.writes, tc.reason)
		}
	}
}

func TestRun_BehindThatCannotBeUpdated(t *testing.T) {
	stuck := &updateForge{stuck: true, heads: [][]PRViewSnapshot{{behindGreen}}}
	res, _ := newUpdateRunner(stuck).Run(context.Background(), 1, "acme/web", t.TempDir())
	if !strings.HasPrefix(res.Reason, ReasonBranchUpdateFailed) || len(stuck.writes) != 1 {
		t.Errorf("stuck head: %q writes=%v, want one update then branch-update-failed", res.Reason, stuck.writes)
	}
	assertClassifiesAsUnmerged(t, res.Reason)

	noUpdater := newUpdateRunner(&updateForge{heads: [][]PRViewSnapshot{{behindGreen}}})
	noUpdater.SetBranchUpdater(nil)
	res, _ = noUpdater.Run(context.Background(), 1, "acme/web", t.TempDir())
	if res.Reason != ReasonDirtyState+": BEHIND" {
		t.Errorf("no updater: %q, want the plain dirty-merge-state punt", res.Reason)
	}
}

// An update grants one CI wait beyond github.MergeSettlePasses. Each UNKNOWN
// ends a CI wait, so the new head here needs P+1 of them.
func TestRun_UpdateGrantsOneMoreCIWait(t *testing.T) {
	unknown := PRViewSnapshot{State: "OPEN", Mergeable: github.MergeableUnknown}
	head := []PRViewSnapshot{pendingCI}
	for i := 0; i < github.MergeSettlePasses; i++ {
		head = append(head, unknown, pendingCI)
	}
	merges := &updateForge{heads: [][]PRViewSnapshot{{behindGreen}, append(append([]PRViewSnapshot{}, head...), cleanGreen)}}
	if res, _ := newUpdateRunner(merges).Run(context.Background(), 1, "acme/web", t.TempDir()); res.Path != PathMerged {
		t.Errorf("P+1 CI waits after an update: %q %q, want merged", res.Path, res.Reason)
	}
	over := append(append([]PRViewSnapshot{}, head...), unknown, pendingCI, cleanGreen)
	times := &updateForge{heads: [][]PRViewSnapshot{{behindGreen}, over}}
	if res, _ := newUpdateRunner(times).Run(context.Background(), 1, "acme/web", t.TempDir()); !strings.HasPrefix(res.Reason, ReasonCIWaitTimeout) {
		t.Errorf("P+2 CI waits: %q %q, want ci-wait-timeout", res.Path, res.Reason)
	}
}

// A punt after an update hands the PR to the skill, which pushes from this
// worktree, so the local branch must first reach the forge's new head.
func TestRun_PuntAfterUpdateSyncsTheWorktree(t *testing.T) {
	red := openPR("BLOCKED", "FAILURE")
	first := behindGreen
	first.HeadRefName = "feat/x"
	var synced []string
	run := func(heads ...[]PRViewSnapshot) PRMergeResult {
		synced = nil
		r := newUpdateRunner(&updateForge{heads: heads})
		r.syncWorktree = func(_ context.Context, _, ref string) error { synced = append(synced, ref); return nil }
		res, _ := r.Run(context.Background(), 1, "acme/web", t.TempDir())
		return res
	}
	if res := run([]PRViewSnapshot{first}, []PRViewSnapshot{red}); !strings.HasPrefix(res.Reason, ReasonFailedChecks) || len(synced) != 1 || synced[0] != "feat/x" {
		t.Errorf("reason %q, synced %v; want failed checks and one sync of feat/x", res.Reason, synced)
	}
	if run([]PRViewSnapshot{red}); len(synced) != 0 {
		t.Errorf("synced %v without an update", synced)
	}
}

func TestFastForwardWorktree(t *testing.T) {
	clone, origin := gittest.ClonedRepo(t)
	branch := gittest.Run(t, clone, "rev-parse", "--abbrev-ref", "HEAD")
	gittest.Run(t, clone, "commit", "-q", "--allow-empty", "-m", "forge update")
	gittest.Run(t, clone, "push", "-q", "origin", "HEAD:"+strings.TrimSpace(branch))
	gittest.Run(t, clone, "reset", "-q", "--hard", "HEAD~1")

	head := func() string { return gittest.Run(t, clone, "rev-parse", "HEAD") }
	before := head()
	gittest.Run(t, clone, "push", "-q", "origin", "origin/main:refs/heads/another-branch")
	if err := fastForwardWorktree(context.Background(), clone, "another-branch"); err == nil || head() != before {
		t.Errorf("err = %v; a branch that is not checked out must not be synced", err)
	}
	if err := fastForwardWorktree(context.Background(), clone, strings.TrimSpace(branch)); err != nil {
		t.Fatal(err)
	}
	if got, want := gittest.Run(t, clone, "rev-parse", "HEAD"), gittest.Run(t, origin, "rev-parse", strings.TrimSpace(branch)); got != want {
		t.Errorf("worktree at %s, want origin's %s", got, want)
	}

	// A local commit origin lacks: refuse, and leave it alone.
	gittest.Run(t, clone, "reset", "-q", "--hard", "HEAD~1")
	gittest.Run(t, clone, "commit", "-q", "--allow-empty", "-m", "local work")
	local := head()
	if err := fastForwardWorktree(context.Background(), clone, strings.TrimSpace(branch)); err == nil || head() != local {
		t.Errorf("err = %v, head moved = %v; a diverged branch must be refused untouched", err, head() != local)
	}
}

func TestRun_ReadsAfterAnUpdate(t *testing.T) {
	down := errors.New("connection refused")
	for name, tc := range map[string]struct {
		forge *updateForge
		path  PRMergePath
		want  string
	}{
		"rate limited": {&updateForge{viewErrs: []error{errors.New("API rate limit exceeded")}, heads: [][]PRViewSnapshot{{behindGreen}, {cleanGreen}}},
			PathPunt, ReasonRateLimited},
		"never readable": {&updateForge{viewErrs: []error{down, down, down, down, down}, heads: [][]PRViewSnapshot{{behindGreen}, {cleanGreen}}},
			PathPunt, ReasonUnexpected + ": connection refused"},
		"merged by someone else": {&updateForge{stuck: true, heads: [][]PRViewSnapshot{{behindGreen, {State: "MERGED"}}}},
			PathMerged, ReasonAlreadyMerged},
	} {
		res, _ := newUpdateRunner(tc.forge).Run(context.Background(), 1, "acme/web", t.TempDir())
		if res.Path != tc.path || res.Reason != tc.want || len(tc.forge.writes) != 1 {
			t.Errorf("%s: got %q %q writes=%v, want %q %q after one update", name, res.Path, res.Reason, tc.forge.writes, tc.path, tc.want)
		}
	}
}

// The update must hit the repository whose PR was judged; pr_url and the run's
// repository can only refuse it (#4367).
func TestRun_UpdateTargetsTheJudgedRepository(t *testing.T) {
	const matching = "https://github.com/acme/web/pull/7"
	const elsewhere = "https://github.com/acme/other/pull/7"
	const updated = updateCall + ",merge"
	for _, tc := range []struct {
		name, judged, prURL, runRepo string
		wantWrites                   string
		wantReason                   string // of the refusal
	}{
		{"matching pr_url, full run repo", "acme/web", matching, "Acme/Web", updated, ""},
		{"matching pr_url, bare run repo", "acme/web", matching, "Web", updated, ""},
		{"matching pr_url, no run repo", "acme/web", matching, "", updated, ""},
		{"no pr_url, no run repo", "acme/web", "", "", updated, ""},
		{"no pr_url, bare run repo", "acme/web", "", "web", updated, ""},
		{"mismatched pr_url, full run repo", "acme/web", elsewhere, "acme/web", "", "pr_url names acme/other"},
		{"mismatched pr_url, bare run repo", "acme/web", elsewhere, "web", "", "pr_url names acme/other"},
		{"mismatched pr_url, no run repo", "acme/web", elsewhere, "", "", "pr_url names acme/other"},
		{"pr_url and run agree on another repo", "acme/web", elsewhere, "acme/other", "", "pr_url names acme/other"},
		{"mismatched full run repo", "acme/web", matching, "acme/other", "", "the run is for acme/other"},
		{"same name, other owner", "acme/web", "", "fork/web", "", "the run is for fork/web"},
		{"mismatched bare run repo", "acme/web", matching, "other", "", "the run is for other"},
		{"unknown judged repo", "", matching, "acme/web", "", "repository is unknown"},
		{"malformed judged repo", "web", matching, "acme/web", "", "repository is unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := layouttest.Repo(t)
			if tc.prURL != "" {
				dir := layouttest.MkPipelineDir(t, root)
				if err := os.WriteFile(filepath.Join(dir, "pr-1.json"),
					[]byte(fmt.Sprintf(`{"pr_number":7,"pr_url":%q}`, tc.prURL)), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			f := &updateForge{repo: &tc.judged, heads: [][]PRViewSnapshot{{behindGreen}, {cleanGreen}}}
			res, _ := newUpdateRunner(f).Run(context.Background(), 1, tc.runRepo, root)
			if got := strings.Join(f.writes, ","); got != tc.wantWrites {
				t.Fatalf("writes %q (%s), want %q", got, res.Reason, tc.wantWrites)
			}
			if tc.wantReason == "" {
				return
			}
			if res.Path != PathPunt || !strings.HasPrefix(res.Reason, ReasonBranchUpdateFailed+": ") || !strings.Contains(res.Reason, tc.wantReason) {
				t.Errorf("got %q %q, want a branch-update-failed punt with %q", res.Path, res.Reason, tc.wantReason)
			}
			assertClassifiesAsUnmerged(t, res.Reason)
		})
	}
}

// Each update names the head it judged, so a push in between is refused (#4367).
func TestRun_UpdateExpectsTheJudgedHead(t *testing.T) {
	f := &updateForge{heads: [][]PRViewSnapshot{{behindGreen}, {behindGreen}, {cleanGreen}}}
	res, _ := newUpdateRunner(f).Run(context.Background(), 1, "acme/web", t.TempDir())
	if got := strings.Join(f.expected, ","); res.Path != PathMerged || got != "head-0,head-1" {
		t.Errorf("got %q %q, expected heads %q, want merged after head-0,head-1", res.Path, res.Reason, got)
	}

	unknown := &updateForge{noHead: true, stuck: true, heads: [][]PRViewSnapshot{{behindGreen}}}
	res, _ = newUpdateRunner(unknown).Run(context.Background(), 1, "acme/web", t.TempDir())
	if res.Path != PathPunt || res.Reason != "branch-update-failed: the judged head commit is unknown" || len(unknown.writes) != 0 {
		t.Errorf("unknown head: %q %q writes=%v, want a punt without a call", res.Path, res.Reason, unknown.writes)
	}
	assertClassifiesAsUnmerged(t, res.Reason)
}

func TestIsBehindPunt(t *testing.T) {
	for reason, want := range map[string]bool{
		"base-kept-moving: still BEHIND after 3 branch updates": true,
		"branch-update-failed: status 403":                      true,
		"dirty-merge-state: BEHIND":                             true,
		"dirty-merge-state: BLOCKED":                            false,
		"not-mergeable: CONFLICTING":                            false,
		"failed-ci-checks: lint":                                false,
	} {
		if got := IsBehindPunt(reason); got != want {
			t.Errorf("IsBehindPunt(%q) = %v, want %v", reason, got, want)
		}
	}
}

// Every reason IsBehindPunt accepts stops the run with that text, so each one
// needs a terminal-kind rule. Without one the run is a subagent crash (#4473).
func TestBehindPuntReasonsClassifyAsUnmerged(t *testing.T) {
	if len(behindPuntReasons) == 0 {
		t.Fatal("behindPuntReasons is empty")
	}
	for _, head := range behindPuntReasons {
		reason := head + ": detail"
		if !IsBehindPunt(reason) {
			t.Errorf("IsBehindPunt(%q) = false, want true", reason)
		}
		assertClassifiesAsUnmerged(t, reason)
	}
}

// The stop texts of #4473 as an operator sees them.
func TestBehindStopTextsClassifyAsUnmerged(t *testing.T) {
	for _, reason := range []string{
		"dirty-merge-state: BEHIND",
		"base-kept-moving: still BEHIND after 3 branch updates",
		"branch-update-failed: status 500",
	} {
		assertClassifiesAsUnmerged(t, reason)
	}
}

// The forge's own error text follows branch-update-failed, and other rules
// match parts of it. The head of the reason decides the kind (#4473).
func TestRun_ForgeErrorTextDoesNotChangeTheKind(t *testing.T) {
	const forgeError = "network timeout, status 403 from cloudflare: exit 1"
	if got := terminalkind.Classify(forgeError); got == "" || got == "pr_merge_unmerged" {
		t.Fatalf("Classify(%q) = %q, want another rule's kind", forgeError, got)
	}
	f := &updateForge{updateErr: errors.New(forgeError), heads: [][]PRViewSnapshot{{behindGreen}}}
	res, err := newUpdateRunner(f).Run(context.Background(), 1, "acme/web", t.TempDir())
	if err != nil || res.Path != PathPunt {
		t.Fatalf("got %q %q err=%v, want a punt", res.Path, res.Reason, err)
	}
	if want := "branch-update-failed: " + forgeError; res.Reason != want {
		t.Fatalf("reason = %q, want %q", res.Reason, want)
	}
	assertClassifiesAsUnmerged(t, res.Reason)
}

// A BLOCKED merge state is not a behind-base stop. It has a kind only after an
// exhausted auto-fix (#4471).
func TestRun_BlockedWithoutAutoFixHeadHasNoKind(t *testing.T) {
	f := &updateForge{heads: [][]PRViewSnapshot{{openPR("BLOCKED", "SUCCESS")}}}
	res, err := newUpdateRunner(f).Run(context.Background(), 1, "acme/web", t.TempDir())
	if err != nil || res.Path != PathPunt || res.Reason != "dirty-merge-state: BLOCKED" {
		t.Fatalf("got %q %q err=%v, want a dirty-merge-state: BLOCKED punt", res.Path, res.Reason, err)
	}
	for _, text := range []string{res.Reason, "pr-merge failed: " + res.Reason} {
		if got := terminalkind.Classify(text); got != "" {
			t.Errorf("Classify(%q) = %q, want no kind", text, got)
		}
	}
	assertClassifiesAsUnmerged(t, "auto-fix-exhausted: dirty-merge-state: BLOCKED")
}

// assertClassifiesAsUnmerged checks reason as the scheduler writes it and with
// the extension's prefix.
func assertClassifiesAsUnmerged(t *testing.T, reason string) {
	t.Helper()
	for _, text := range []string{reason, "pr-merge failed: " + reason} {
		if got := terminalkind.Classify(text); got != "pr_merge_unmerged" {
			t.Errorf("Classify(%q) = %q, want pr_merge_unmerged", text, got)
		}
	}
}

// queueUpdateForge is updateForge on a base that requires a merge queue.
type queueUpdateForge struct {
	*updateForge
	failReread bool
	ejected    bool // the queue drops the PR without merging it
	enqueued   github.MergeQueueStatus
	enqueues   int
	// statuses are served in order, the last one repeating. A zero HeadOID
	// reads as the PR's current head. Empty: a status that is never ready.
	statuses []github.MergeQueueStatus
	reads    int
	failRead int // the 1-based status read that fails
	noQueue  bool
}

func (q *queueUpdateForge) MergeQueueStatus(context.Context, int) (github.MergeQueueStatus, error) {
	if q.failReread && len(q.writes) > 0 {
		return github.MergeQueueStatus{}, errors.New("EOF")
	}
	q.reads++
	if q.reads == q.failRead {
		return github.MergeQueueStatus{}, errors.New("EOF")
	}
	var st github.MergeQueueStatus
	if len(q.statuses) > 0 {
		st = q.statuses[min(q.reads, len(q.statuses))-1]
	}
	st.QueueRequired, st.State, st.BaseRef = !q.noQueue, "OPEN", "main"
	if st.HeadOID == "" {
		st.HeadOID = fmt.Sprintf("head-%d", q.head)
	}
	return st, nil
}

func (q *queueUpdateForge) EnqueueAndWait(_ context.Context, st github.MergeQueueStatus, _ github.MergeQueueWaitOptions) (github.MergeQueueStatus, error) {
	q.enqueued = st
	q.enqueues++
	if q.ejected {
		return github.MergeQueueStatus{State: "OPEN"}, nil
	}
	return github.MergeQueueStatus{State: "MERGED"}, nil
}

func TestRun_QueueStatusIsReReadAfterAnUpdate(t *testing.T) {
	for _, tc := range []struct {
		failReread bool
		wantHead   string
	}{{false, "head-1"}, {true, "head-0"}} {
		q := &queueUpdateForge{failReread: tc.failReread, updateForge: &updateForge{heads: [][]PRViewSnapshot{{behindGreen}, {cleanGreen}}}}
		r := newUpdateRunner(q.updateForge)
		r.gh = q
		res, _ := r.Run(context.Background(), 1, "acme/web", t.TempDir())
		if res.Path != PathMerged || q.enqueued.HeadOID != tc.wantHead {
			t.Errorf("re-read fails=%v: %q %q, enqueued at %q, want merged at %q", tc.failReread, res.Path, res.Reason, q.enqueued.HeadOID, tc.wantHead)
		}
	}
}

func queueStatusOf(mergeable, checks string) github.MergeQueueStatus {
	return github.MergeQueueStatus{Mergeable: mergeable, MergeStateStatus: "BEHIND", ChecksState: checks}
}

// The queue tests a PR on top of its base, so a BEHIND PR it accepts is
// enqueued as it is; every other BEHIND PR is updated first (#4366).
func TestRun_BehindOnAMergeQueueBase(t *testing.T) {
	ready := queueStatusOf("MERGEABLE", "SUCCESS")
	pending := queueStatusOf("MERGEABLE", "PENDING")
	unknown := queueStatusOf(github.MergeableUnknown, "SUCCESS")
	otherHead := ready
	otherHead.HeadOID = "someone-elses-push"
	queued := queueStatusOf(github.MergeableUnknown, "PENDING")
	queued.InQueue = true
	type statuses = []github.MergeQueueStatus
	thenClean := [][]PRViewSnapshot{{behindGreen}, {cleanGreen}}
	stayBehind := [][]PRViewSnapshot{{behindGreen}, {behindGreen}}

	for _, tc := range []struct {
		name        string
		heads       [][]PRViewSnapshot
		statuses    statuses
		failRead    int
		noUpdater   bool
		used        int
		wantUpdates int
		wantHead    string
		wantChecks  string
		wantInQueue bool
	}{
		{name: "ready", heads: thenClean, statuses: statuses{ready}, wantHead: "head-0", wantChecks: "SUCCESS"},
		{name: "checks finished since the first read", heads: thenClean, statuses: statuses{pending, ready}, wantHead: "head-0", wantChecks: "SUCCESS"},
		{name: "no updater wired", heads: thenClean, statuses: statuses{ready}, noUpdater: true, wantHead: "head-0", wantChecks: "SUCCESS"},
		{name: "update budget spent", heads: thenClean, statuses: statuses{ready}, used: github.MaxBranchUpdates, wantHead: "head-0", wantChecks: "SUCCESS"},
		{name: "queued since the first read", heads: thenClean, statuses: statuses{pending, queued}, wantHead: "head-0", wantChecks: "PENDING", wantInQueue: true},
		{name: "checks pending", heads: thenClean, statuses: statuses{pending, pending, ready}, wantUpdates: 1, wantHead: "head-1", wantChecks: "SUCCESS"},
		{name: "mergeability unknown", heads: thenClean, statuses: statuses{unknown, unknown, ready}, wantUpdates: 1, wantHead: "head-1", wantChecks: "SUCCESS"},
		{name: "status of another head", heads: thenClean, statuses: statuses{ready, otherHead, ready}, wantUpdates: 1, wantHead: "head-1", wantChecks: "SUCCESS"},
		{name: "re-read fails", heads: thenClean, statuses: statuses{ready}, failRead: 2, wantUpdates: 1, wantHead: "head-1", wantChecks: "SUCCESS"},
		{name: "behind again and green after an update", heads: stayBehind, statuses: statuses{pending, pending, ready, pending}, wantUpdates: 1, wantHead: "head-1", wantChecks: "SUCCESS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &queueUpdateForge{statuses: tc.statuses, failRead: tc.failRead, updateForge: &updateForge{heads: tc.heads}}
			r := newUpdateRunner(q.updateForge)
			r.gh = q
			if tc.noUpdater {
				r.SetBranchUpdater(nil)
			}
			ctx := WithBranchUpdateBudget(context.Background(), tc.used)
			res, err := r.Run(ctx, 1, "acme/web", t.TempDir())
			if err != nil || res.Path != PathMerged || res.Reason != ReasonMergeQueueMerged {
				t.Fatalf("got %q %q err=%v, want a merge through the queue", res.Path, res.Reason, err)
			}
			if len(q.writes) != tc.wantUpdates || res.BranchUpdates != tc.used+tc.wantUpdates {
				t.Errorf("writes = %v, BranchUpdates = %d, want %d update(s)", q.writes, res.BranchUpdates, tc.wantUpdates)
			}
			if q.enqueues != 1 || q.enqueued.HeadOID != tc.wantHead || q.enqueued.ChecksState != tc.wantChecks || q.enqueued.InQueue != tc.wantInQueue {
				t.Errorf("%d enqueue(s) with %+v, want one at %s with checks %s, in queue %v",
					q.enqueues, q.enqueued, tc.wantHead, tc.wantChecks, tc.wantInQueue)
			}
		})
	}
}

// The first status read decides the path of the whole Run. Without a queue
// there, a later status that would be ready changes nothing (#4366).
func TestRun_BehindWithoutAMergeQueue_IsUpdatedThenMergedDirectly(t *testing.T) {
	for name, q := range map[string]*queueUpdateForge{
		"no queue required": {noQueue: true},
		"detection failed":  {failRead: 1},
	} {
		q.statuses = []github.MergeQueueStatus{queueStatusOf("MERGEABLE", "SUCCESS")}
		q.updateForge = &updateForge{heads: [][]PRViewSnapshot{{behindGreen}, {cleanGreen}}}
		r := newUpdateRunner(q.updateForge)
		r.gh = q
		res, _ := r.Run(context.Background(), 1, "acme/web", t.TempDir())
		if got := strings.Join(q.writes, ","); res.Path != PathMerged || got != updateCall+",merge" || q.enqueues != 0 {
			t.Errorf("%s: got %q %q writes=%q enqueues=%d, want one update, a direct merge and no enqueue", name, res.Path, res.Reason, got, q.enqueues)
		}
	}
}

// Queue readiness knows nothing about reviews, so it must not carry a PR past
// a blocker other than BEHIND.
func TestRun_QueueReadyBehindWithAnotherBlocker_IsNotEnqueued(t *testing.T) {
	review := behindGreen
	review.ReviewDecision = "REVIEW_REQUIRED"
	for name, tc := range map[string]struct {
		snap   PRViewSnapshot
		reason string
	}{
		"failed check":    {openPR("BEHIND", "FAILURE"), ReasonFailedChecks},
		"review required": {review, ReasonReviewMissing},
	} {
		q := &queueUpdateForge{statuses: []github.MergeQueueStatus{queueStatusOf("MERGEABLE", "SUCCESS")},
			updateForge: &updateForge{heads: [][]PRViewSnapshot{{tc.snap}}}}
		r := newUpdateRunner(q.updateForge)
		r.gh = q
		res, _ := r.Run(context.Background(), 1, "acme/web", t.TempDir())
		if res.Path != PathPunt || !strings.HasPrefix(res.Reason, tc.reason) || len(q.writes) != 0 || q.enqueues != 0 {
			t.Errorf("%s: got %q %q writes=%v enqueues=%d, want punt %q and neither", name, res.Path, res.Reason, q.writes, q.enqueues, tc.reason)
		}
	}
}

// A failed merge group is refused, not punted, and can rewind the run to
// feature-dev, whose fork check needs the forge's new head locally.
func TestRun_RefusalAfterUpdateSyncsTheWorktree(t *testing.T) {
	first := behindGreen
	first.HeadRefName = "feat/x"
	q := &queueUpdateForge{ejected: true, updateForge: &updateForge{heads: [][]PRViewSnapshot{{first}, {cleanGreen}}}}
	r := newUpdateRunner(q.updateForge)
	r.gh = q
	var synced []string
	r.syncWorktree = func(_ context.Context, _, ref string) error { synced = append(synced, ref); return nil }
	res, _ := r.Run(context.Background(), 1, "acme/web", t.TempDir())
	if res.Path != PathRefused || len(synced) != 1 || synced[0] != "feat/x" {
		t.Errorf("%q %q, synced %v; want refused and one sync of feat/x", res.Path, res.Reason, synced)
	}
}

// Serial: replaces PATH.
func TestExecGhView_ReadsTheHeadCommitAndRepository(t *testing.T) {
	shim := t.TempDir()
	script := `#!/bin/sh
case "$*" in
*headRefOid*,url*) echo '{"state":"OPEN","mergeStateStatus":"BEHIND","headRefOid":"abc123","url":"https://github.com/acme/web/pull/7"}' ;;
*) echo '{}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(shim, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	snap, err := (&execGhClient{workdir: t.TempDir()}).View(context.Background(), 7)
	if err != nil || snap.HeadOID != "abc123" || snap.Repo != "acme/web" {
		t.Errorf("HeadOID = %q, Repo = %q, err = %v, want abc123 and acme/web", snap.HeadOID, snap.Repo, err)
	}
}
