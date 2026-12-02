package stages

import (
	"context"
	"errors"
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
func TestComposeOnPoll_FirstHoldWins(t *testing.T) {
	first, second := errors.New("closed"), errors.New("review")
	var calls []string
	hook := func(name string, hold error) queuePollHook {
		return func(context.Context, github.MergeQueueStatus) error { calls = append(calls, name); return hold }
	}
	if composeOnPoll(nil, nil) != nil {
		t.Fatal("no hooks: want nil")
	}
	if err := composeOnPoll(hook("a", first), hook("b", second))(context.Background(), github.MergeQueueStatus{}); err != first || len(calls) != 1 {
		t.Fatalf("err=%v calls=%v, want the first hold and no second call", err, calls)
	}
	calls = nil
	if err := composeOnPoll(hook("a", nil), nil, hook("b", second))(context.Background(), github.MergeQueueStatus{}); err != second || len(calls) != 2 {
		t.Fatalf("err=%v calls=%v, want the second hold after the first passed", err, calls)
	}
}
