package stages

import (
	"fmt"
	"testing"

	"github.com/nightgauge/nightgauge/internal/github"
)

func TestReasonHeadHas(t *testing.T) {
	for _, c := range []struct {
		text   string
		tokens []string
		want   bool
	}{
		{"merge-queue-base-failure: x", []string{ReasonMergeQueueBaseFailure}, true},
		{"MERGE-QUEUE-FAILED: Merge-Group Code Failure: x", []string{ReasonMergeQueueFailed, "MERGE-GROUP code failure"}, true},
		{`"merge-queue-base-failure"`, []string{ReasonMergeQueueBaseFailure}, false},
		{`job "merge-queue-base-failure"`, []string{ReasonMergeQueueBaseFailure}, false},
		{"merge-queue-failed: x", []string{ReasonMergeQueueFailed, MergeQueueCodeFailureMarker}, false},
		{"merge-queue-failed", nil, false},
	} {
		if got := ReasonHeadHas(c.text, c.tokens...); got != c.want {
			t.Errorf("ReasonHeadHas(%q, %q) = %v, want %v", c.text, c.tokens, got, c.want)
		}
	}
	if got := ReasonHead(`A: B "c" d`); got != "a: b " {
		t.Errorf("ReasonHead = %q", got)
	}
}

// A dequeue refusal built from MergeQueueError.Error() carries PR-authored
// check names; they must stay out of the head (#4288).
func TestReasonHeadExcludesFailedCheckNames(t *testing.T) {
	qe := &github.MergeQueueError{PRNumber: 2, FailedChecks: []string{
		MergeQueueCodeFailureMarker, ReasonMergeQueueBaseFailure, ReasonMergeQueueInfraExhausted}}
	reason := fmt.Sprintf("%s: %s", ReasonMergeQueueFailed, qe.Error())
	for _, tok := range qe.FailedChecks {
		if ReasonHeadHas(reason, tok) {
			t.Errorf("check name %q reached the head of %q", tok, reason)
		}
	}
	if !ReasonHeadHas(reason, ReasonMergeQueueFailed) {
		t.Errorf("structured prefix lost from %q", reason)
	}
}
