package state

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

const reviewRunID = "01890a5d-ac96-774b-bcce-b302099a8059"

func reviewUsageRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q")
	return root
}

// A run's record lists its own reviewers beside its stages' cost, never in it.
func TestRunRecordListsItsReviewersApartFromItsTokens(t *testing.T) {
	root := reviewUsageRepo(t)
	rows := []ReviewUsage{
		{RunID: reviewRunID, Issue: 7, Stage: "feature-dev", Reviewer: "security", Adapter: "claude",
			Model: "claude-opus-5-6", Input: 10, Output: 20, CacheRead: 30, CacheCreation: 40,
			CostUSD: 0.75, CostSource: CostSourceNative, DurationMs: 1200},
		{RunID: "another-run", Issue: 7, Stage: "feature-dev", Reviewer: "security", CostUSD: 9, CostSource: CostSourceNative},
		{RunID: reviewRunID, Issue: 7, Stage: "feature-validate", Reviewer: "independent", Adapter: "codex",
			CostSource: CostSourceUnknown, Failed: true},
	}
	for _, r := range rows {
		if err := AppendReviewUsage(root, r); err != nil {
			t.Fatal(err)
		}
	}
	// A torn line loses itself, not the rows around it.
	dir, err := PipelineStateDir(root)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, reviewUsageName), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("{\"run_id\":\"" + reviewRunID + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	last := ReviewUsage{RunID: reviewRunID, Issue: 7, Stage: "feature-validate", Reviewer: "independent",
		CostUSD: 1.25, CostSource: CostSourceComputed}
	if err := AppendReviewUsage(root, last); err != nil {
		t.Fatal(err)
	}

	rs := NewRuntimeState("acme/repo", 7, "", reviewRunID)
	rec := NewHistoryWriter(root).BuildV2Record(rs, true, "", V2RunInput{Title: "T"}, time.Now())

	if len(rec.Reviews) != 3 {
		t.Fatalf("reviews = %+v, want this run's three", rec.Reviews)
	}
	got := rec.Reviews[0]
	if _, err := time.Parse(time.RFC3339Nano, got.TS); err != nil {
		t.Errorf("ts = %q: %v", got.TS, err)
	}
	got.TS = ""
	if got != rows[0] {
		t.Errorf("first row = %+v, want %+v", got, rows[0])
	}
	if usd, unknown := ReviewCost(rec.Reviews); usd != 2 || unknown != 1 {
		t.Errorf("ReviewCost = %v with %d unknown, want 2 with 1", usd, unknown)
	}
	if rec.Tokens.EstimatedCostUSD != 0 || rec.Tokens.CostUnstamped {
		t.Errorf("the reviewers changed the stages' cost: %+v", rec.Tokens)
	}
}

func TestReviewUsageForRunWithNothingToRead(t *testing.T) {
	root := reviewUsageRepo(t)
	if rows, err := ReviewUsageForRun(root, reviewRunID); rows != nil || err != nil {
		t.Errorf("no ledger: %v, %v", rows, err)
	}
	if err := AppendReviewUsage(root, ReviewUsage{Reviewer: "independent"}); err != nil {
		t.Fatal(err)
	}
	if rows, err := ReviewUsageForRun(root, ""); rows != nil || err != nil {
		t.Errorf("a review outside a run belongs to no run: %v, %v", rows, err)
	}
	if _, err := ReviewUsageForRun(t.TempDir(), reviewRunID); err == nil {
		t.Error("a directory that is no repository has no ledger to read")
	}
}
