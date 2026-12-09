package stages

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/github"
)

// closedQueueGh is a merge-queue client that also reads the issue state and
// the PR body (#3253). EnqueueAndWait fires opts.OnPoll on `polls` queued
// polls, as github.MergeQueue.Wait does; a hold dequeues the PR and ends the
// wait with MergeQueueHeld, otherwise the group merges.
type closedQueueGh struct {
	queueGh
	prBody     string
	states     []string
	stateCalls int
	stateErr   error
	polls      int
	pollCalls  int
	dequeued   int
}

func (g *closedQueueGh) PRBody(context.Context, int) (string, error)    { return g.prBody, nil }
func (g *closedQueueGh) IssueBody(context.Context, int) (string, error) { return "", nil }
func (g *closedQueueGh) EditPRBody(context.Context, int, string) error  { return nil }
func (g *closedQueueGh) IssueState(context.Context, int) (string, error) {
	g.stateCalls++
	if g.stateErr != nil {
		return "", g.stateErr
	}
	i := g.stateCalls - 1
	if i >= len(g.states) {
		i = len(g.states) - 1
	}
	return g.states[i], nil
}

func (g *closedQueueGh) EnqueueAndWait(ctx context.Context, st github.MergeQueueStatus, opts github.MergeQueueWaitOptions) (github.MergeQueueStatus, error) {
	g.queueCalls++
	queued := st
	queued.InQueue = true
	for i := 0; i < g.polls && opts.OnPoll != nil; i++ {
		g.pollCalls++
		if hold := opts.OnPoll(ctx, queued); hold != nil {
			g.dequeued++
			return queued, &github.MergeQueueError{PRNumber: 42, Kind: github.MergeQueueHeld, Cause: hold}
		}
	}
	return github.MergeQueueStatus{State: "MERGED", MergeCommitOID: "squash1"}, nil
}

func newClosedQueueGh(body string, inQueue bool, polls int, states ...string) *closedQueueGh {
	return &closedQueueGh{
		queueGh: queueGh{
			fakeGh: fakeGh{preMerge: cleanOpen},
			status: github.MergeQueueStatus{PRID: "PR_1", State: "OPEN", QueueRequired: true, BaseRef: "main", InQueue: inQueue},
		},
		prBody: body, states: states, polls: polls,
	}
}

func runClosedQueue(t *testing.T, g *closedQueueGh) PRMergeResult {
	t.Helper()
	r := newQueueRunner(&g.queueGh)
	r.gh = g
	res, err := r.Run(context.Background(), 100, "owner/repo", t.TempDir())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return res
}

// A1: a PR resumed already in the queue, whose issue is closed and whose body
// closes it, is dequeued and refused as the direct path refuses it.
func TestQueueWait_ResumedClosedIssue_DequeuesAndRefuses(t *testing.T) {
	g := newClosedQueueGh("Closes #100", true, 3, "CLOSED")
	res := runClosedQueue(t, g)
	if res.Path != PathRefused || res.Reason != ReasonIssueClosed {
		t.Fatalf("result = %+v, want PathRefused/%s", res, ReasonIssueClosed)
	}
	if g.dequeued != 1 || g.pollCalls != 1 {
		t.Errorf("dequeued=%d polls=%d, want the first poll to dequeue", g.dequeued, g.pollCalls)
	}
}

// A1: a body that only refers to the issue keeps waiting and merges.
func TestQueueWait_ResumedClosedIssue_RefsBodyMerges(t *testing.T) {
	g := newClosedQueueGh("Refs #100", true, 3, "CLOSED")
	res := runClosedQueue(t, g)
	if res.Path != PathMerged || g.dequeued != 0 {
		t.Fatalf("result = %+v dequeued=%d, want the merge", res, g.dequeued)
	}
}

// A1b: the issue closes on the second poll of a fresh-enqueue wait.
func TestQueueWait_IssueClosedMidWait_DequeuesAndRefuses(t *testing.T) {
	g := newClosedQueueGh("Closes #100", false, 3, "OPEN", "OPEN", "CLOSED")
	res := runClosedQueue(t, g)
	if res.Path != PathRefused || res.Reason != ReasonIssueClosed {
		t.Fatalf("result = %+v, want PathRefused/%s", res, ReasonIssueClosed)
	}
	// One read before the enqueue, then the first poll reads OPEN and the
	// second reads CLOSED.
	if g.dequeued != 1 || g.pollCalls != 2 {
		t.Errorf("dequeued=%d polls=%d, want a dequeue on the second poll", g.dequeued, g.pollCalls)
	}
}

// landedRemovalGh adds the base-branch compare to removalQueueGh (#3253).
type landedRemovalGh struct {
	removalQueueGh
	onBase    bool
	baseErr   error
	baseCalls int
	gotOID    string
}

func (g *landedRemovalGh) MergeGroupOnBase(_ context.Context, _ string, oid string) (bool, error) {
	g.baseCalls++
	g.gotOID = oid
	return g.onBase, g.baseErr
}

func newLandedRemoval(t *testing.T, outcome error, onBase bool) (*DeterministicRunner, *landedRemovalGh) {
	t.Helper()
	g := &landedRemovalGh{removalQueueGh: removalQueueGh{outcomes: []error{outcome, outcome}}, onBase: onBase}
	r, _ := newRemovalRunner(t, &g.removalQueueGh)
	r.gh = g
	return r, g
}

// B2: a check-less removal re-read OPEN, with the merge-group commit on the
// base, is the merge: never re-enqueued, never classified as a removal.
func TestRun_MergeQueueDequeuedLandedOnBase_IsMerged(t *testing.T) {
	r, g := newLandedRemoval(t, removal(), true)
	res, err := r.Run(context.Background(), 7, "", "")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Path != PathMerged || res.Reason != ReasonMergeQueueMerged || res.PRState != "MERGED" {
		t.Fatalf("got %+v, want the merge booked", res)
	}
	if g.queueCalls != 1 || g.baseCalls != 1 || g.gotOID != "abc" {
		t.Errorf("queueCalls=%d baseCalls=%d oid=%q, want one wait and one compare of abc", g.queueCalls, g.baseCalls, g.gotOID)
	}
	if !res.LandedOnBase || res.MergeCommitOID != "abc" {
		t.Errorf("LandedOnBase=%v MergeCommitOID=%q, want the landed commit abc handed to the scheduler", res.LandedOnBase, res.MergeCommitOID)
	}
}

// B4: a check-less removal whose commit is not on the base stays
// merge-queue-failed after one compare and is never re-enqueued.
func TestRun_MergeQueueDequeuedNotOnBase_IsRefused(t *testing.T) {
	r, g := newLandedRemoval(t, removal(), false)
	res, err := r.Run(context.Background(), 7, "", "")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Path != PathRefused || !strings.HasPrefix(res.Reason, ReasonMergeQueueFailed) {
		t.Fatalf("got %+v, want merge-queue-failed", res)
	}
	if g.baseCalls != 1 || g.gotOID != "abc" {
		t.Errorf("baseCalls=%d oid=%q, want one compare of the removal's merge-group commit", g.baseCalls, g.gotOID)
	}
	if g.queueCalls != 1 {
		t.Errorf("queueCalls=%d, want 1: a genuine dequeue is never re-enqueued", g.queueCalls)
	}
}

// A compare error keeps the dequeue verdict.
func TestRun_MergeQueueDequeuedCompareError_IsRefused(t *testing.T) {
	r, g := newLandedRemoval(t, removal(), true)
	g.baseErr = errors.New("HTTP 502")
	res, _ := r.Run(context.Background(), 7, "", "")
	if res.Path != PathRefused || !strings.HasPrefix(res.Reason, ReasonMergeQueueFailed) {
		t.Fatalf("got %+v, want merge-queue-failed", res)
	}
}

// B4: a removal with failed merge-group checks never consults the base (here
// the base would say landed), is refused naming the check and is never
// re-enqueued.
func TestRun_MergeQueueFailedChecksRemoval_BaseNotConsulted(t *testing.T) {
	job := goTestJob(t)
	r, g := newLandedRemoval(t, removal(job), true)
	res, err := r.Run(context.Background(), 7, "", "")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Path != PathRefused || !strings.HasPrefix(res.Reason, ReasonMergeQueueFailed) {
		t.Fatalf("got %+v, a red merge group is refused as merge-queue-failed", res)
	}
	if !strings.Contains(res.Reason, job.Check) {
		t.Errorf("reason %q does not name the failed check %q", res.Reason, job.Check)
	}
	if g.baseCalls != 0 {
		t.Errorf("baseCalls=%d, want 0", g.baseCalls)
	}
	if g.queueCalls != 1 {
		t.Errorf("queueCalls=%d, want 1: a code failure is never re-enqueued", g.queueCalls)
	}
}

// A nil-error wait that reports LandedOnBase is the merge.
func TestRun_MergeQueueWaitLandedOnBase_IsMerged(t *testing.T) {
	q := &queueGh{
		fakeGh: fakeGh{preMerge: cleanOpen},
		status: github.MergeQueueStatus{PRID: "PR_1", State: "OPEN", QueueRequired: true, BaseRef: "main"},
		final:  github.MergeQueueStatus{State: "OPEN", LandedOnBase: true, MergeCommitOID: "abc"},
	}
	res, err := newQueueRunner(q).Run(context.Background(), 7, "", "")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Path != PathMerged || res.PRState != "MERGED" || res.Reason != ReasonMergeQueueMerged {
		t.Fatalf("got %+v, want the merge booked", res)
	}
	if !res.LandedOnBase || res.MergeCommitOID != "abc" {
		t.Errorf("LandedOnBase=%v MergeCommitOID=%q, want the landed commit abc handed to the scheduler", res.LandedOnBase, res.MergeCommitOID)
	}
}

// A queue merge the PR reads as MERGED carries no landed commit: the
// scheduler's own MERGED read decides it (#3253).
func TestRun_MergeQueueMerged_NotLanded(t *testing.T) {
	q := &queueGh{
		fakeGh: fakeGh{preMerge: cleanOpen},
		status: github.MergeQueueStatus{PRID: "PR_1", State: "OPEN", QueueRequired: true, BaseRef: "main"},
		final:  github.MergeQueueStatus{State: "MERGED", MergeCommitOID: "squash1"},
	}
	res, err := newQueueRunner(q).Run(context.Background(), 7, "", "")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Path != PathMerged || res.LandedOnBase || res.MergeCommitOID != "" {
		t.Fatalf("got %+v, want a MERGED queue merge without a landed commit", res)
	}
}

// A failed issue-state read during the wait never holds: the PR merges.
func TestQueueWait_ClosedIssueCheckReadError_FailsOpen(t *testing.T) {
	g := newClosedQueueGh("Closes #100", true, 3, "CLOSED")
	g.stateErr = errors.New("HTTP 502")
	res := runClosedQueue(t, g)
	if res.Path != PathMerged || g.dequeued != 0 || g.pollCalls != 3 {
		t.Fatalf("result = %+v dequeued=%d polls=%d, want the merge after every poll", res, g.dequeued, g.pollCalls)
	}
}

// The backstop consults the base only for a check-less dequeue of an OPEN PR
// with a known merge-group commit.
func TestRun_MergeQueueBackstop_BaseGuards(t *testing.T) {
	noHead := &github.MergeQueueError{PRNumber: 42, Kind: github.MergeQueueDequeued}
	timeout := &github.MergeQueueError{PRNumber: 42, Kind: github.MergeQueueTimeout, EntryHeadOID: "abc"}
	for name, tc := range map[string]struct {
		outcome error
		reread  string
	}{
		"empty merge-group oid": {noHead, "OPEN"},
		"timeout kind":          {timeout, "OPEN"},
		"closed PR":             {removal(), "CLOSED"},
	} {
		t.Run(name, func(t *testing.T) {
			r, g := newLandedRemoval(t, tc.outcome, true)
			g.rereads = []github.MergeQueueStatus{{PRID: "PR_1", State: tc.reread, BaseRef: "main"}}
			res, _ := r.Run(context.Background(), 7, "", "")
			if res.Path == PathMerged || g.baseCalls != 0 {
				t.Fatalf("got %+v baseCalls=%d, want a refusal without a compare", res, g.baseCalls)
			}
		})
	}
}

// The closed-issue hold runs first; a later hook still holds on its own.
func TestComposeQueuePollHooks_FirstHoldWins(t *testing.T) {
	first, second := errors.New("closed"), errors.New("review")
	var calls []string
	hook := func(name string, hold error) queuePollHook {
		return func(context.Context, github.MergeQueueStatus) error { calls = append(calls, name); return hold }
	}
	if ComposeQueuePollHooks(nil, nil) != nil {
		t.Fatal("no hooks: want nil")
	}
	if err := ComposeQueuePollHooks(hook("a", first), hook("b", second))(context.Background(), github.MergeQueueStatus{}); err != first || len(calls) != 1 {
		t.Fatalf("err=%v calls=%v, want the first hold and no second call", err, calls)
	}
	calls = nil
	if err := ComposeQueuePollHooks(hook("a", nil), nil, hook("b", second))(context.Background(), github.MergeQueueStatus{}); err != second || len(calls) != 2 {
		t.Fatalf("err=%v calls=%v, want the second hold after the first passed", err, calls)
	}
}

// fakeClosedIssueReader is a ClosedIssueReader with canned answers (#3840).
type fakeClosedIssueReader struct {
	state    string
	stateErr error
	body     string
	bodyErr  error
}

func (f fakeClosedIssueReader) IssueState(context.Context, int) (string, error) {
	return f.state, f.stateErr
}
func (f fakeClosedIssueReader) PRBody(context.Context, int) (string, error) { return f.body, f.bodyErr }

func TestQueueClosedIssueRecheck_Exported(t *testing.T) {
	r := NewDeterministicRunner()
	dir := t.TempDir()
	if r.QueueClosedIssueRecheck(fakeClosedIssueReader{}, dir, 0, 42) != nil {
		t.Fatal("issue 0 must install no hook")
	}
	if r.QueueClosedIssueRecheck(nil, dir, 7, 42) != nil {
		t.Fatal("nil reader must install no hook")
	}
	cases := map[string]struct {
		rc   fakeClosedIssueReader
		hold bool
	}{
		"closed+closes": {fakeClosedIssueReader{state: "CLOSED", body: "Closes #7"}, true},
		"open":          {fakeClosedIssueReader{state: "OPEN", body: "Closes #7"}, false},
		"refs body":     {fakeClosedIssueReader{state: "CLOSED", body: "Refs #7"}, false},
		"state error":   {fakeClosedIssueReader{stateErr: errors.New("boom"), body: "Closes #7"}, false},
		"body error":    {fakeClosedIssueReader{state: "CLOSED", bodyErr: errors.New("boom")}, false},
	}
	for name, tc := range cases {
		err := r.QueueClosedIssueRecheck(tc.rc, dir, 7, 42)(context.Background(), github.MergeQueueStatus{})
		var hold *queueClosedIssueHold
		if tc.hold && !errors.As(err, &hold) {
			t.Errorf("%s: err = %v, want a *queueClosedIssueHold", name, err)
		}
		if !tc.hold && err != nil {
			t.Errorf("%s: err = %v, want nil (pass or fail open)", name, err)
		}
	}
}

func TestQueueClosedIssueHoldOutcome(t *testing.T) {
	closed := &github.MergeQueueError{Kind: github.MergeQueueHeld, Cause: &queueClosedIssueHold{issueNumber: 7}}
	if reason, ok := QueueClosedIssueHoldOutcome(closed); !ok || reason != ReasonIssueClosed {
		t.Fatalf("closed-issue hold: got %q,%v", reason, ok)
	}
	for name, err := range map[string]error{
		"nil":         nil,
		"review hold": &github.MergeQueueError{Kind: github.MergeQueueHeld, Cause: &queueReviewHold{}},
		"not held":    &github.MergeQueueError{Kind: github.MergeQueueTimeout, Cause: &queueClosedIssueHold{}},
	} {
		if _, ok := QueueClosedIssueHoldOutcome(err); ok {
			t.Errorf("%s: reported as a closed-issue hold", name)
		}
	}
}

func TestNewRepoClosedIssueReader_BindsTheRepository(t *testing.T) {
	if got := NewRepoClosedIssueReader("", "acme/widget").(*execGhClient).repoPath(); got != "acme/widget" {
		t.Errorf("repo-bound path = %q", got)
	}
	if got := NewRepoClosedIssueReader("", "").(*execGhClient).repoPath(); got != "{owner}/{repo}" {
		t.Errorf("unbound path = %q, want gh's cwd placeholder", got)
	}
}

// TestExecGhClient_ClosedIssueReadsHonourRepo is #3840: IssueState and the
// body reads go to the pinned repository, and to gh's cwd repository unpinned.
func TestExecGhClient_ClosedIssueReadsHonourRepo(t *testing.T) {
	bin := t.TempDir()
	argv := filepath.Join(t.TempDir(), "argv")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"" + argv + "\"\n" +
		"if [ \"$1\" = api ]; then echo closed; else echo '{\"body\":\"Closes #7\"}'; fi\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx := context.Background()
	for _, tc := range []struct{ repo, wantAPI, wantView string }{
		{"acme/widget", "api repos/acme/widget/issues/7 --jq .state", "pr view 42 --json body --repo acme/widget"},
		{"", "api repos/{owner}/{repo}/issues/7 --jq .state", "pr view 42 --json body"},
	} {
		_ = os.Remove(argv)
		c := &execGhClient{workdir: t.TempDir(), repo: tc.repo}
		if st, err := c.IssueState(ctx, 7); err != nil || st != "CLOSED" {
			t.Fatalf("repo=%q IssueState = %q, %v", tc.repo, st, err)
		}
		if body, err := c.PRBody(ctx, 42); err != nil || body != "Closes #7" {
			t.Fatalf("repo=%q PRBody = %q, %v", tc.repo, body, err)
		}
		raw, err := os.ReadFile(argv)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != 2 || lines[0] != tc.wantAPI || lines[1] != tc.wantView {
			t.Errorf("repo=%q argv = %q, want [%q %q]", tc.repo, lines, tc.wantAPI, tc.wantView)
		}
	}
}
