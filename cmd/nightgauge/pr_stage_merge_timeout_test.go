package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/github"
)

// TestPrMergeDefaultTimeoutCoversTheWorstCaseRun is #2214, #2835, #3198, #3063
// and #4362: the pr-merge verb's default --timeout must outlast one Run that
// spends github.MergeSettlePasses CI waits, MergeSettlePasses+1 mergeability
// waits, one CI wait and three mergeability-sized waits per branch update, and
// the full merge-queue wait, then every infrastructure re-enqueue: its delay and
// another full queue wait.
func TestPrMergeDefaultTimeoutCoversTheWorstCaseRun(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	retries := func(q time.Duration) time.Duration {
		return config.MergeQueueInfraRetries * (config.MergeQueueInfraRetryDelay + q)
	}
	passes := time.Duration(github.MergeSettlePasses)
	updates := time.Duration(github.MaxBranchUpdates)
	worst := (passes+updates)*github.DefaultCIPollInterval*github.DefaultCIPollMax + (passes+3*updates+1)*github.MergeabilityWaitBudget() +
		config.DefaultMergeQueueWaitTimeout + retries(config.DefaultMergeQueueWaitTimeout)
	got := time.Duration(prMergeDefaultTimeoutSec(t.TempDir())) * time.Second
	if got <= worst {
		t.Errorf("default = %v, does not cover the worst-case run %v", got, worst)
	}
	if want := 407*time.Minute + 18*time.Second; got != want {
		t.Errorf("default = %v, want %v", got, want)
	}

	short := t.TempDir()
	if err := os.MkdirAll(filepath.Join(short, ".nightgauge"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "owner: acme\nrepo: tiny\npipeline:\n  merge_queue:\n    wait_timeout: 5m\n"
	if err := os.WriteFile(filepath.Join(short, ".nightgauge", "config.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	want := 6*15*time.Minute + 13*github.MergeabilityWaitBudget() + 5*time.Minute + retries(5*time.Minute) + config.PRMergeTimeoutMargin
	if got := time.Duration(prMergeDefaultTimeoutSec(short)) * time.Second; got != want {
		t.Errorf("short queue wait = %v, want %v", got, want)
	}
}
