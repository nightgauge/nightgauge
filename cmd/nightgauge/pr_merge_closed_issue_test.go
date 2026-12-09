package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	gh "github.com/nightgauge/nightgauge/internal/github"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
)

// fakeClosedReader is a pmstages.ClosedIssueReader with canned answers (#3840).
type fakeClosedReader struct {
	state    string
	stateErr error
	body     string
}

func (f fakeClosedReader) IssueState(context.Context, int) (string, error) {
	return f.state, f.stateErr
}
func (f fakeClosedReader) PRBody(context.Context, int) (string, error) { return f.body, nil }

// stubClosedIssueRecheck swaps the closed-issue seam for the shared hook over
// reader, counting calls.
func stubClosedIssueRecheck(t *testing.T, reader pmstages.ClosedIssueReader, calls *int) {
	t.Helper()
	prev := prMergeClosedIssueRecheck
	prMergeClosedIssueRecheck = func(workdir, ownerRepo string, issue, pr int) func(context.Context, gh.MergeQueueStatus) error {
		if ownerRepo != "acme/widget" || pr != 24 || issue != 3840 {
			t.Errorf("seam got repo=%q issue=%d pr=%d", ownerRepo, issue, pr)
		}
		hook := pmstages.NewDeterministicRunner().QueueClosedIssueRecheck(reader, workdir, issue, pr)
		return func(ctx context.Context, st gh.MergeQueueStatus) error {
			*calls++
			return hook(ctx, st)
		}
	}
	t.Cleanup(func() { prMergeClosedIssueRecheck = prev })
}

// TestPRMerge_IssueClosedWhileQueuedHoldsTheMerge is #3840 AC1/AC2: an issue
// closed while its PR is queued, with a closing body, holds the merge.
func TestPRMerge_IssueClosedWhileQueuedHoldsTheMerge(t *testing.T) {
	var closedCalls, reviewCalls, issue int
	stubReviewRecheck(t, fixedReviewReader{body: cleanReview}, &reviewCalls, &issue)
	stubClosedIssueRecheck(t, fakeClosedReader{state: "CLOSED", body: "Closes #3840"}, &closedCalls)
	f := &heldQueueForge{}
	out, err := runPRMergeCapture(t, f.serve, "--issue", "3840", "--force")
	if err == nil {
		t.Fatalf("held merge exited zero; stdout=%s", out)
	}
	var res prMergeResult
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(out)), &res); jerr != nil {
		t.Fatalf("stdout %q: %v", out, jerr)
	}
	if res.Merged || !res.Held || res.HoldReason != pmstages.ReasonIssueClosed || res.BranchDeleted {
		t.Fatalf("result = %+v, want held issue-closed, not merged, branch kept", res)
	}
	if !f.dequeued || closedCalls == 0 || f.refDeleted {
		t.Fatalf("dequeued=%v closedCalls=%d refDeleted=%v", f.dequeued, closedCalls, f.refDeleted)
	}
	if reviewCalls != 0 {
		t.Fatalf("review re-check ran %d times after the closed-issue hold", reviewCalls)
	}
}

// TestPRMerge_ClosedIssueCheckComposedAndFailsOpen is #3840 AC3/AC4: when
// neither hook holds both run on each queued poll, and a closed-issue read
// error lets the wait continue to a merge.
func TestPRMerge_ClosedIssueCheckComposedAndFailsOpen(t *testing.T) {
	for name, reader := range map[string]fakeClosedReader{
		"open":       {state: "OPEN", body: "Closes #3840"},
		"read error": {stateErr: errors.New("boom")},
	} {
		t.Run(name, func(t *testing.T) {
			var closedCalls, reviewCalls, issue int
			stubReviewRecheck(t, fixedReviewReader{body: cleanReview}, &reviewCalls, &issue)
			stubClosedIssueRecheck(t, reader, &closedCalls)
			f := &heldQueueForge{maxQueued: 1}
			out, err := runPRMergeCapture(t, f.serve, "--issue", "3840", "--force", "--delete-branch=false")
			if err != nil {
				t.Fatalf("pr merge: %v; stdout=%s", err, out)
			}
			if closedCalls == 0 || closedCalls != reviewCalls {
				t.Fatalf("closedCalls=%d reviewCalls=%d, want equal and > 0", closedCalls, reviewCalls)
			}
			if f.dequeued {
				t.Fatal("a non-holding poll dequeued the PR")
			}
		})
	}
}
