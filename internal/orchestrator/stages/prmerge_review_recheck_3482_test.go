package stages

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/github"
)

// stubReviewReader serves one review comment, or an error (#3482).
type stubReviewReader struct {
	comment ReviewComment
	found   bool
	err     error
}

func (s *stubReviewReader) ReviewComment(context.Context, int) (ReviewComment, bool, error) {
	return s.comment, s.found, s.err
}

func TestQueueReviewRecheck_NilReaderInstallsNoHook(t *testing.T) {
	r, root := newReviewRunner(t, &reviewGh{}, &fakeFiling{})
	if hook := r.QueueReviewRecheck(nil, root, 100, 7, time.Time{}); hook != nil {
		t.Fatal("a nil reader must install no hook")
	}
	if rc := reviewReaderOf(&reviewGh{}); rc == nil {
		t.Fatal("a ghClient that reads reviews must be its own reader")
	}
}

// TestQueueReviewRecheck_HoldsAndReportsTheOutcome is the shared hook the CLI
// installs: a blocking review holds, and QueueReviewHoldOutcome recovers the
// outcome from the MergeQueueHeld error the queue wait returns.
func TestQueueReviewRecheck_HoldsAndReportsTheOutcome(t *testing.T) {
	r, root := newReviewRunner(t, &reviewGh{}, &fakeFiling{})
	rc := &stubReviewReader{comment: ReviewComment{Body: review2757, UpdatedAt: time.Now()}, found: true}
	holdErr := r.QueueReviewRecheck(rc, root, 100, 7, time.Time{})(context.Background(), github.MergeQueueStatus{})
	if holdErr == nil {
		t.Fatal("a blocking review must hold the merge")
	}
	wrapped := fmt.Errorf("merge: %w", &github.MergeQueueError{PRNumber: 7, Kind: github.MergeQueueHeld, Cause: holdErr})
	out, held := QueueReviewHoldOutcome(wrapped)
	if !held || out.Proceed || !strings.HasPrefix(out.Reason, ReasonReviewFixNeeded) {
		t.Fatalf("held=%v out=%+v, want a %s hold", held, out, ReasonReviewFixNeeded)
	}
}

func TestQueueReviewRecheck_NeverHoldsOnReadErrorOrOlderComment(t *testing.T) {
	r, root := newReviewRunner(t, &reviewGh{}, &fakeFiling{})
	seen := time.Now()
	for name, rc := range map[string]*stubReviewReader{
		"read error": {err: errors.New("gh: not found")},
		"not newer":  {comment: ReviewComment{Body: review2757, UpdatedAt: seen.Add(-time.Minute)}, found: true},
		"no review":  {},
	} {
		if err := r.QueueReviewRecheck(rc, root, 100, 7, seen)(context.Background(), github.MergeQueueStatus{}); err != nil {
			t.Errorf("%s: held with %v, want no hold", name, err)
		}
	}
}

func TestQueueReviewHoldOutcome_OtherErrorsAreNotReviewHolds(t *testing.T) {
	for name, err := range map[string]error{
		"nil":        nil,
		"plain":      errors.New("boom"),
		"other hold": &github.MergeQueueError{Kind: github.MergeQueueHeld, Cause: errors.New("issue closed")},
		"not held":   &github.MergeQueueError{Kind: github.MergeQueueTimeout, Cause: &queueReviewHold{}},
	} {
		if _, held := QueueReviewHoldOutcome(err); held {
			t.Errorf("%s: reported a review hold", name)
		}
	}
}

func TestNewRepoReviewReader_BindsTheRepository(t *testing.T) {
	if got := NewRepoReviewReader("", "acme/widget").(*execGhClient).repoPath(); got != "acme/widget" {
		t.Errorf("repo-bound path = %q", got)
	}
	if got := NewRepoReviewReader("", "").(*execGhClient).repoPath(); got != "{owner}/{repo}" {
		t.Errorf("unbound path = %q, want gh's cwd placeholder", got)
	}
	c := &execGhClient{repo: "acme/widget"}
	if got := c.withWorkdir("/x").(*execGhClient).repo; got != "acme/widget" {
		t.Errorf("withWorkdir dropped the repo binding: %q", got)
	}
}
