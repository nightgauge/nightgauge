package orchestrator

import (
	"testing"

	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
)

// #3979: pr-merge's base-failure refusal takes the non-fault
// merge_queue_base_failed kind, never a code, network or crash kind.
func TestClassifyTerminalKind_MergeQueueBaseFailure(t *testing.T) {
	t.Parallel()
	v := pmstages.MergeGroupVerdict{Class: pmstages.MergeGroupCode, Job: "Go build & test", Step: "Install dependencies (network)"}
	reason := "pr-merge refused: " + pmstages.MergeQueueBaseFailureReason(v,
		pmstages.OtherRunFailure{RunID: 5, URL: "https://github.com/o/r/actions/runs/5", Event: "push"})
	if got := ClassifyTerminalKind(reason); got != TerminalKindMergeQueueBaseFailed {
		t.Fatalf("ClassifyTerminalKind(%q) = %q, want %q", reason, got, TerminalKindMergeQueueBaseFailed)
	}
}

// #3979: the parked card's retry-merge (ClearIssueFailures) marks a base
// failure for one re-admission; the in-review reconcile then re-admits its
// CLEAN, green PR, and a new attempt clears the mark.
func TestBaseFailureRetryMerge(t *testing.T) {
	t.Parallel()
	const repo = "nightgauge/acmeapp-platform"
	key := repo + "#43"
	clean := openPR{Number: 64, MergeState: "CLEAN"}
	as := &AutonomousScheduler{state: &AutonomousState{
		LifetimeIssueFailures: map[string]int{},
		Failed: []FailedItem{
			{Repo: repo, Number: 43, Kind: TerminalKindMergeQueueBaseFailed},
			{Repo: repo, Number: 44, Kind: TerminalKindMergeQueueBaseFailed},
			{Repo: repo, Number: 45, Kind: TerminalKindMergeQueueInfraFailed},
		},
	}}

	if as.isBaseFailureRetryCleanPR(repo, 43, "CLEAN", clean) {
		t.Fatal("a base failure was re-admitted before the operator retried it")
	}
	as.ClearIssueFailures(key)
	if !as.isBaseFailureRetryCleanPR(repo, 43, "CLEAN", clean) {
		t.Fatal("retry-merge did not mark the base failure for re-admission")
	}
	if as.isBaseFailureRetryCleanPR(repo, 44, "CLEAN", openPR{Number: 65, MergeState: "CLEAN"}) {
		t.Error("retrying one issue marked another")
	}
	if as.isBaseFailureRetryCleanPR(repo, 43, "BLOCKED", clean) ||
		as.isBaseFailureRetryCleanPR(repo, 43, "CLEAN", openPR{Number: 64, MergeState: "CLEAN", FailedChecks: []string{"ci"}}) {
		t.Error("a retried base failure was re-admitted with a PR that is not CLEAN and green")
	}
	if as.state.RetryInReview[key] {
		t.Error("a base-failure retry was also recorded as an in-review retry (#4289)")
	}
	as.ClearIssueFailures(repo + "#45")
	if as.isBaseFailureRetryCleanPR(repo, 45, "CLEAN", clean) {
		t.Error("an infra failure was marked as a base-failure retry")
	}
	if !as.state.RetryInReview[repo+"#45"] {
		t.Error("retry after fix on an infra failure was not recorded (#4289)")
	}
	as.mu.Lock()
	as.recordFailureLocked(repo, 45, "", "2026-12-20T00:00:00Z", "again", TerminalKindMergeQueueInfraFailed)
	as.mu.Unlock()
	if as.state.RetryInReview[repo+"#45"] {
		t.Error("a new failure kept the previous in-review retry (#4289)")
	}
	as.ClearIssueFailures("")
	if len(as.state.RetryInReview) != 0 {
		t.Errorf("a bulk clear recorded in-review retries: %v", as.state.RetryInReview)
	}

	as.mu.Lock()
	as.consumeRetryMergeLocked(repo, 43)
	as.mu.Unlock()
	if as.isBaseFailureRetryCleanPR(repo, 43, "CLEAN", clean) {
		t.Error("one retry re-admitted the PR more than once")
	}

	as.ClearIssueFailures(key)
	as.mu.Lock()
	as.recordFailureLocked(repo, 43, "", "2026-12-20T00:00:00Z", "again", TerminalKindMergeQueueBaseFailed)
	as.mu.Unlock()
	if as.isBaseFailureRetryCleanPR(repo, 43, "CLEAN", clean) {
		t.Error("a new base failure kept the previous attempt's retry mark")
	}
}
