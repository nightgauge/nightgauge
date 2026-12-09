package github

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// landedFake scripts the merge-queue wait for #3253 over a fake clock: status
// reads in order (the last repeats), a scripted base-branch compare and the
// merge-group checks.
type landedFake struct {
	statuses      []map[string]any
	reads         int
	compareStatus string // IDENTICAL, BEHIND, AHEAD, DIVERGED
	compareErr    error
	compares      int
	// compareOID is the merge-group commit the compare expects (default
	// testMergeGroupOID); comparedOIDs records every commit compared (#3840).
	compareOID   string
	comparedOIDs []string
	failedChecks []string
	// emptyCheckReads is how many merge-group check reads come back empty
	// before failedChecks are reported (checks that register late).
	emptyCheckReads int
	checkReads      int
	clock           time.Time
}

func (f *landedFake) queue() *MergeQueue {
	q := NewMergeQueue(func(_ context.Context, query string, vars map[string]any) ([]byte, error) {
		var data any
		switch {
		case strings.Contains(query, "compare(headRef"):
			f.compares++
			want := f.compareOID
			if want == "" {
				want = testMergeGroupOID
			}
			oid, _ := vars["oid"].(string)
			f.comparedOIDs = append(f.comparedOIDs, oid)
			if oid != want {
				return nil, errors.New("compare asked for the wrong commit")
			}
			if f.compareErr != nil {
				return nil, f.compareErr
			}
			data = map[string]any{"node": map[string]any{"baseRef": map[string]any{"compare": map[string]any{"status": f.compareStatus}}}}
		case strings.Contains(query, "contexts("):
			nodes := []any{}
			f.checkReads++
			for _, c := range f.failedChecks {
				if f.checkReads <= f.emptyCheckReads {
					break
				}
				nodes = append(nodes, map[string]any{"__typename": "CheckRun", "name": c, "conclusion": "FAILURE"})
			}
			data = map[string]any{"node": map[string]any{"baseRepository": map[string]any{"object": map[string]any{
				"statusCheckRollup": map[string]any{"contexts": map[string]any{"nodes": nodes}}}}}}
		case strings.Contains(query, "dequeuePullRequest"):
			data = map[string]any{"dequeuePullRequest": map[string]any{}}
		default:
			i := f.reads
			if i >= len(f.statuses) {
				i = len(f.statuses) - 1
			}
			f.reads++
			data = map[string]any{"node": f.statuses[i]}
		}
		return json.Marshal(map[string]any{"data": data})
	})
	f.clock = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	q.now = func() time.Time { return f.clock }
	q.sleep = func(_ context.Context, d time.Duration) error { f.clock = f.clock.Add(d); return nil }
	return q
}

const testMergeGroupOID = "8d39899d0000"

func queuedNode() map[string]any {
	return prNode("OPEN", true, true, entry("AWAITING_CHECKS", testMergeGroupOID), "")
}
func goneNode() map[string]any { return prNode("OPEN", true, false, nil, "") }

func landedOpts() MergeQueueWaitOptions {
	return MergeQueueWaitOptions{Timeout: 90 * time.Minute, PollInterval: 30 * time.Second}
}

// B3: the #3526 replay. The entry is gone, the PR reads OPEN for well over the
// two-read confirmation, and the merge-group commit is main's head. The wait
// must not book a dequeue; the later MERGED read is the outcome.
func TestWait_LandedOnBase_WaitsOutStaleOpenUntilMerged(t *testing.T) {
	f := &landedFake{compareStatus: "IDENTICAL", statuses: []map[string]any{
		queuedNode(),
		goneNode(), goneNode(), goneNode(), goneNode(), goneNode(),
		prNode("MERGED", true, false, nil, "squash1"),
	}}
	q := f.queue()
	start := f.clock
	st, err := q.Wait(context.Background(), "PR_1", MergeQueueStatus{}, landedOpts())
	if err != nil {
		t.Fatalf("Wait: %v, want the merge (the commit is on main)", err)
	}
	if st.State != "MERGED" || st.MergeCommitOID != "squash1" || st.LandedOnBase {
		t.Errorf("status = %+v, want MERGED squash1 without LandedOnBase", st)
	}
	if elapsed := f.clock.Sub(start); elapsed < 2*time.Minute {
		t.Errorf("elapsed %s, want the stale OPEN reads (>= 2m) waited out", elapsed)
	}
	if f.compares != 1 {
		t.Errorf("compares = %d, want 1 (a landed commit is not re-compared)", f.compares)
	}
}

// B1: landed, but the PR never reads MERGED within mergeQueueLandedWait: the
// wait books the merge with the merge-group commit, never a failure.
func TestWait_LandedOnBase_NeverMerged_BooksLandedAfterBound(t *testing.T) {
	f := &landedFake{compareStatus: "BEHIND", statuses: []map[string]any{queuedNode(), goneNode()}}
	q := f.queue()
	start := f.clock
	st, err := q.Wait(context.Background(), "PR_1", MergeQueueStatus{}, landedOpts())
	if err != nil {
		t.Fatalf("Wait: %v, want a nil error for a landed merge group", err)
	}
	if !st.LandedOnBase || st.MergeCommitOID != testMergeGroupOID {
		t.Errorf("status = %+v, want LandedOnBase with MergeCommitOID %s", st, testMergeGroupOID)
	}
	if elapsed := f.clock.Sub(start); elapsed < mergeQueueLandedWait {
		t.Errorf("elapsed %s, want at least %s of polling for MERGED", elapsed, mergeQueueLandedWait)
	}
}

// A landed wait that meets the overall deadline still books the merge.
func TestWait_LandedOnBase_DeadlineBooksLanded(t *testing.T) {
	f := &landedFake{compareStatus: "IDENTICAL", statuses: []map[string]any{queuedNode(), goneNode()}}
	opts := landedOpts()
	opts.Timeout = 2 * time.Minute
	st, err := f.queue().Wait(context.Background(), "PR_1", MergeQueueStatus{}, opts)
	if err != nil || !st.LandedOnBase {
		t.Fatalf("st=%+v err=%v, want LandedOnBase with a nil error at the deadline", st, err)
	}
}

// B4: a genuine check-less dequeue (commit not on the base) still fails after
// exactly mergeQueueDequeueConfirmPolls absent reads.
func TestWait_NotOnBase_GenuineDequeue(t *testing.T) {
	for _, status := range []string{"DIVERGED", "AHEAD"} {
		t.Run(status, func(t *testing.T) {
			f := &landedFake{compareStatus: status, statuses: []map[string]any{queuedNode(), goneNode(), goneNode(), goneNode()}}
			_, err := f.queue().Wait(context.Background(), "PR_1", MergeQueueStatus{}, landedOpts())
			var qe *MergeQueueError
			if !errors.As(err, &qe) || qe.Kind != MergeQueueDequeued {
				t.Fatalf("err = %v, want MergeQueueDequeued", err)
			}
			if f.reads != 1+mergeQueueDequeueConfirmPolls {
				t.Errorf("reads = %d, want %d", f.reads, 1+mergeQueueDequeueConfirmPolls)
			}
			if len(qe.FailedChecks) != 0 {
				t.Errorf("FailedChecks = %v, want none for a check-less dequeue", qe.FailedChecks)
			}
		})
	}
}

// B4: a genuine dequeue — the merge-group commit is not on the base and the
// PR never reads MERGED — fails as MergeQueueDequeued only after exactly
// mergeQueueDequeueConfirmPolls absent reads, naming the failed checks that
// registered by then, and is never booked as landed.
func TestWait_GenuineDequeue_ConfirmPollsAndFailedChecksNamed(t *testing.T) {
	f := &landedFake{compareStatus: "DIVERGED", failedChecks: []string{"go-test"}, emptyCheckReads: 1,
		statuses: []map[string]any{queuedNode(), goneNode(), goneNode(), goneNode(), goneNode()}}
	st, err := f.queue().Wait(context.Background(), "PR_1", MergeQueueStatus{}, landedOpts())
	var qe *MergeQueueError
	if !errors.As(err, &qe) || qe.Kind != MergeQueueDequeued {
		t.Fatalf("err = %v, want MergeQueueDequeued", err)
	}
	if f.reads != 1+mergeQueueDequeueConfirmPolls {
		t.Errorf("reads = %d, want %d: one queued read then exactly %d absent reads",
			f.reads, 1+mergeQueueDequeueConfirmPolls, mergeQueueDequeueConfirmPolls)
	}
	if len(qe.FailedChecks) != 1 || qe.FailedChecks[0] != "go-test" {
		t.Errorf("FailedChecks = %v, want [go-test] named", qe.FailedChecks)
	}
	if qe.EntryHeadOID != testMergeGroupOID {
		t.Errorf("EntryHeadOID = %q, want %s", qe.EntryHeadOID, testMergeGroupOID)
	}
	if st.LandedOnBase || st.State == "MERGED" {
		t.Errorf("status = %+v, want an OPEN PR that is not landed", st)
	}
	if f.compares < 1 {
		t.Errorf("compares = %d, want the base consulted before booking the dequeue", f.compares)
	}
}

// B4: the confirm count restarts when the PR goes back into the queue. One
// absent read, a re-queue, then the absent reads that follow: only the
// mergeQueueDequeueConfirmPolls consecutive absent reads after the last
// queued read book the dequeue, naming the checks registered by then.
func TestWait_GenuineDequeue_RequeueRestartsConfirmPolls(t *testing.T) {
	prefix := []map[string]any{queuedNode(), goneNode(), queuedNode()}
	statuses := append([]map[string]any{}, prefix...)
	for i := 0; i < mergeQueueDequeueConfirmPolls; i++ {
		statuses = append(statuses, goneNode())
	}
	// The first absent read after each queued read reads the checks; both
	// come back empty, so only the confirm read at the dequeue names go-test.
	const queuedToAbsent = 2
	f := &landedFake{compareStatus: "DIVERGED", failedChecks: []string{"go-test"}, emptyCheckReads: queuedToAbsent, statuses: statuses}
	_, err := f.queue().Wait(context.Background(), "PR_1", MergeQueueStatus{}, landedOpts())
	var qe *MergeQueueError
	if !errors.As(err, &qe) || qe.Kind != MergeQueueDequeued {
		t.Fatalf("err = %v, want MergeQueueDequeued", err)
	}
	if want := len(prefix) + mergeQueueDequeueConfirmPolls; f.reads != want {
		t.Errorf("reads = %d, want %d: the absent read before the re-queue must not count toward the %d confirm polls",
			f.reads, want, mergeQueueDequeueConfirmPolls)
	}
	if len(qe.FailedChecks) != 1 || qe.FailedChecks[0] != "go-test" {
		t.Errorf("FailedChecks = %v, want [go-test] named", qe.FailedChecks)
	}
	if qe.EntryHeadOID != testMergeGroupOID {
		t.Errorf("EntryHeadOID = %q, want %s", qe.EntryHeadOID, testMergeGroupOID)
	}
}

// B4: failed merge-group checks short-circuit on the first absent read and the
// base is never compared, so a red group is never booked as landed.
func TestWait_FailedChecks_NeverCompared(t *testing.T) {
	f := &landedFake{compareStatus: "IDENTICAL", failedChecks: []string{"test"},
		statuses: []map[string]any{queuedNode(), goneNode()}}
	_, err := f.queue().Wait(context.Background(), "PR_1", MergeQueueStatus{}, landedOpts())
	var qe *MergeQueueError
	if !errors.As(err, &qe) || qe.Kind != MergeQueueDequeued || len(qe.FailedChecks) != 1 {
		t.Fatalf("err = %v, want MergeQueueDequeued naming the failed check", err)
	}
	if f.compares != 0 {
		t.Errorf("compares = %d, want 0", f.compares)
	}
}

// A compare that cannot be read keeps the dequeue verdict (fail closed).
func TestWait_CompareError_KeepsDequeue(t *testing.T) {
	f := &landedFake{compareErr: errors.New("HTTP 502"), statuses: []map[string]any{queuedNode(), goneNode(), goneNode()}}
	_, err := f.queue().Wait(context.Background(), "PR_1", MergeQueueStatus{}, landedOpts())
	var qe *MergeQueueError
	if !errors.As(err, &qe) || qe.Kind != MergeQueueDequeued {
		t.Fatalf("err = %v, want MergeQueueDequeued", err)
	}
	if f.compares < 1 {
		t.Errorf("compares = %d, want the compare tried before keeping the dequeue", f.compares)
	}
}

// A re-queue after the landed sighting resets the landed clock: the bound runs
// from the second removal, not the first.
func TestWait_Requeue_ClearsLanded(t *testing.T) {
	// Reads every 30 s: landed from the third read (60 s), still OPEN through
	// 300 s, re-queued at 330 s, landed again from 390 s.
	statuses := []map[string]any{queuedNode()}
	for i := 0; i < 10; i++ {
		statuses = append(statuses, goneNode())
	}
	statuses = append(statuses, queuedNode(), goneNode())
	f := &landedFake{compareStatus: "IDENTICAL", statuses: statuses}
	q := f.queue()
	start := f.clock
	st, err := q.Wait(context.Background(), "PR_1", MergeQueueStatus{}, landedOpts())
	if err != nil || !st.LandedOnBase {
		t.Fatalf("st=%+v err=%v, want LandedOnBase", st, err)
	}
	if want := 390*time.Second + mergeQueueLandedWait; f.clock.Sub(start) < want {
		t.Errorf("elapsed %s, want >= %s: the re-queue must restart the landed bound", f.clock.Sub(start), want)
	}
}

func TestMergeGroupOnBase_Statuses(t *testing.T) {
	for status, want := range map[string]bool{"IDENTICAL": true, "BEHIND": true, "AHEAD": false, "DIVERGED": false} {
		f := &landedFake{compareStatus: status}
		got, err := f.queue().MergeGroupOnBase(context.Background(), "PR_1", testMergeGroupOID)
		if err != nil || got != want {
			t.Errorf("%s: got %v err %v, want %v", status, got, err, want)
		}
	}
	q := NewMergeQueue(func(context.Context, string, map[string]any) ([]byte, error) {
		return []byte(`{"data":{"node":{"baseRef":null}}}`), nil
	})
	if on, err := q.MergeGroupOnBase(context.Background(), "PR_1", testMergeGroupOID); on || err == nil {
		t.Errorf("null baseRef: on=%v err=%v, want false with an error", on, err)
	}
}

// requeueStatuses is a PR queued with merge-group commit A, removed, then
// re-queued with a new merge-group commit B and removed again (#3840).
func requeueStatuses(a, b string) []map[string]any {
	return []map[string]any{
		prNode("OPEN", true, true, entry("AWAITING_CHECKS", a), ""),
		goneNode(),
		prNode("OPEN", true, true, entry("AWAITING_CHECKS", b), ""),
		goneNode(), goneNode(), goneNode(),
	}
}

// TestWait_Requeue_NewMergeGroupOID_ComparesNewHead is #3840 Part B: after a
// re-queue the landed check compares the new merge-group commit, never the
// stale one.
func TestWait_Requeue_NewMergeGroupOID_ComparesNewHead(t *testing.T) {
	const a, b = "aaaa00000001", "bbbb00000002"
	f := &landedFake{compareStatus: "IDENTICAL", compareOID: b, statuses: requeueStatuses(a, b)}
	st, err := f.queue().Wait(context.Background(), "PR_1", MergeQueueStatus{}, landedOpts())
	if err != nil {
		t.Fatalf("Wait: %v (compared %v), want the landed merge of %s", err, f.comparedOIDs, b)
	}
	if !st.LandedOnBase || st.MergeCommitOID != b {
		t.Errorf("status = %+v, want LandedOnBase with MergeCommitOID %s", st, b)
	}
	assertNoStaleCompare(t, f.comparedOIDs, a)
}

// TestWait_Requeue_NewMergeGroupOID_DequeueNamesNewHead: a re-queued PR whose
// new commit is not on the base is dequeued naming the new commit.
func TestWait_Requeue_NewMergeGroupOID_DequeueNamesNewHead(t *testing.T) {
	const a, b = "aaaa00000001", "bbbb00000002"
	f := &landedFake{compareStatus: "DIVERGED", compareOID: b, statuses: requeueStatuses(a, b)}
	_, err := f.queue().Wait(context.Background(), "PR_1", MergeQueueStatus{}, landedOpts())
	var qe *MergeQueueError
	if !errors.As(err, &qe) || qe.Kind != MergeQueueDequeued || qe.EntryHeadOID != b {
		t.Fatalf("err = %#v, want MergeQueueDequeued with EntryHeadOID %s", err, b)
	}
	assertNoStaleCompare(t, f.comparedOIDs, a)
}

// assertNoStaleCompare fails when the stale commit was compared after the
// re-queue: only compares before the first compare of a newer commit may name it.
func assertNoStaleCompare(t *testing.T, compared []string, stale string) {
	t.Helper()
	seenNew := false
	for _, oid := range compared {
		if oid != stale {
			seenNew = true
		} else if seenNew {
			t.Fatalf("compared %v: stale commit %s compared after the re-queue", compared, stale)
		}
	}
	if !seenNew {
		t.Fatalf("compared %v: the new merge-group commit was never compared", compared)
	}
}
