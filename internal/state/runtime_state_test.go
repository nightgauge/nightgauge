package state

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/intelligence/tokens"
	"github.com/nightgauge/nightgauge/internal/runstate"

	"github.com/nightgauge/nightgauge/internal/pidtest"
)

func TestNewRuntimeState(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 1311, "item-123", testRunID())
	if rs.Repo != "nightgauge/nightgauge" {
		t.Errorf("Repo = %q", rs.Repo)
	}
	if rs.IssueNumber != 1311 {
		t.Errorf("IssueNumber = %d", rs.IssueNumber)
	}
	if rs.StartedAt.IsZero() {
		t.Error("StartedAt should be set")
	}
}

func TestStageLifecycle(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 1311, "item-123", testRunID())

	rs.BeginStage(StageIssuePickup)
	if rs.Stage != StageIssuePickup {
		t.Errorf("Stage = %q, want %q", rs.Stage, StageIssuePickup)
	}

	rs.CompleteStage(0, tokens.TokenCounts{Input: 1000, Output: 500}, "", "")
	if len(rs.CompletedStages) != 1 {
		t.Fatalf("CompletedStages = %d, want 1", len(rs.CompletedStages))
	}
	if rs.CompletedStages[0].ExitCode != 0 {
		t.Errorf("ExitCode = %d", rs.CompletedStages[0].ExitCode)
	}
	if rs.InputTokens != 1000 {
		t.Errorf("InputTokens = %d, want 1000", rs.InputTokens)
	}
	if rs.OutputTokens != 500 {
		t.Errorf("OutputTokens = %d, want 500", rs.OutputTokens)
	}
}

func TestSkipStage(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 1311, "item-123", testRunID())
	rs.SkipStage(StageFeatureValidate)

	if len(rs.SkippedStages) != 1 {
		t.Fatalf("SkippedStages = %d, want 1", len(rs.SkippedStages))
	}
	if rs.SkippedStages[0] != string(StageFeatureValidate) {
		t.Errorf("SkippedStages[0] = %q", rs.SkippedStages[0])
	}
}

func TestIsComplete(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 1311, "item-123", testRunID())

	if rs.IsComplete() {
		t.Error("should not be complete initially")
	}

	// Complete 4 stages, skip 2
	for _, stage := range []PipelineStage{StageIssuePickup, StageFeaturePlanning, StageFeatureDev, StagePRCreate} {
		rs.BeginStage(stage)
		rs.CompleteStage(0, tokens.TokenCounts{Input: 100, Output: 50}, "", "")
	}
	rs.SkipStage(StageFeatureValidate)
	rs.SkipStage(StagePRMerge)

	if !rs.IsComplete() {
		t.Error("should be complete with 4 completed + 2 skipped")
	}
}

func TestSnapshot(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 1311, "item-123", testRunID())
	rs.BeginStage(StageFeatureDev)
	rs.CompleteStage(0, tokens.TokenCounts{Input: 500, Output: 200}, "", "")

	snap := rs.Snapshot()
	if snap.Repo != rs.Repo {
		t.Error("snapshot Repo mismatch")
	}
	if len(snap.CompletedStages) != 1 {
		t.Error("snapshot should have 1 completed stage")
	}

	// Modifying snapshot should not affect original
	snap.CompletedStages = nil
	if len(rs.CompletedStages) != 1 {
		t.Error("original should still have 1 completed stage")
	}
}

func TestCompleteStageAccumulatesCost(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 1845, "item-1", testRunID())

	rs.BeginStage(StageIssuePickup)
	rs.CompleteStage(0, tokens.TokenCounts{Input: 1000, Output: 500}, "claude-haiku-4-5-20251001", "")

	if rs.TotalCostUSD == 0 {
		t.Error("TotalCostUSD should be non-zero after CompleteStage")
	}
	if rs.CompletedStages[0].CostUSD == 0 {
		t.Error("StageResult.CostUSD should be non-zero")
	}
	if rs.CompletedStages[0].CostUSD != rs.TotalCostUSD {
		t.Errorf("single stage cost should equal total: stage=%v total=%v",
			rs.CompletedStages[0].CostUSD, rs.TotalCostUSD)
	}

	// Add a second stage — verify accumulation
	rs.BeginStage(StageFeaturePlanning)
	rs.CompleteStage(0, tokens.TokenCounts{Input: 2000, Output: 1000}, "claude-sonnet-4-6", "")
	if len(rs.CompletedStages) != 2 {
		t.Fatal("should have 2 completed stages")
	}
	expected := rs.CompletedStages[0].CostUSD + rs.CompletedStages[1].CostUSD
	if rs.TotalCostUSD != expected {
		t.Errorf("TotalCostUSD=%v, want %v", rs.TotalCostUSD, expected)
	}
}

// #585: CompleteStage must price a stage through the SERVING ADAPTER's
// provider, not an anthropic default. Pins the run 01a007d5 regression
// (issue #583): feature-planning tokens on adapter grok, band "sonnet", must
// stamp at grok-4.6's rate — not claude-sonnet's $3/$15, which is exactly
// what production stamped before this fix.
func TestCompleteStage_AdapterAwarePricing_GrokVsClaude(t *testing.T) {
	counts := tokens.TokenCounts{Input: 484709, Output: 96317}

	grokRun := NewRuntimeState("nightgauge/nightgauge", 583, "item-1", testRunID())
	grokRun.BeginStage(StageFeaturePlanning)
	grokRun.CompleteStage(0, counts, "sonnet", "grok")
	grokStage := grokRun.CompletedStages[0]
	if grokStage.CostUnstamped {
		t.Fatal("grok/sonnet should resolve to a stamped cost")
	}
	const wantGrok = 0.263044
	if diff := grokStage.CostUSD - wantGrok; diff > 5e-5 || diff < -5e-5 {
		t.Errorf("grok stage CostUSD = %.6f, want ~%.6f (grok-4.6 rates)", grokStage.CostUSD, wantGrok)
	}

	claudeRun := NewRuntimeState("nightgauge/nightgauge", 583, "item-2", testRunID())
	claudeRun.BeginStage(StageFeaturePlanning)
	claudeRun.CompleteStage(0, counts, "sonnet", "claude")
	claudeStage := claudeRun.CompletedStages[0]
	if claudeStage.CostUnstamped {
		t.Fatal("claude/sonnet should resolve to a stamped cost")
	}
	const wantClaude = 1.932588 // 484709*2/1e6 + 96317*10/1e6 (sonnet band $2/$10)
	if diff := claudeStage.CostUSD - wantClaude; diff > 1e-3 || diff < -1e-3 {
		t.Errorf("claude stage CostUSD = %.6f, want ~%.6f (anthropic sonnet rates)", claudeStage.CostUSD, wantClaude)
	}
}

// #585: a stage served by an adapter whose concrete model cannot be resolved
// against its provider must record CostUnstamped, not a fabricated $0 or
// another provider's price.
func TestCompleteStage_UnresolvableAdapterModelIsUnstamped(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 585, "item-1", testRunID())
	rs.BeginStage(StageFeaturePlanning)
	rs.CompleteStage(0, tokens.TokenCounts{Input: 1000, Output: 500}, "nonexistent-band-xyz", "grok")

	sr := rs.CompletedStages[0]
	if !sr.CostUnstamped {
		t.Error("unresolvable (grok/nonexistent-band-xyz) should be recorded CostUnstamped=true")
	}
	if sr.CostUSD != 0 {
		t.Errorf("unstamped CostUSD placeholder = %v, want 0", sr.CostUSD)
	}
}

// #358: CompleteStage must price every pool it receives with the same
// formula the scheduler's fallback estimate uses, and must record the
// combined-input/cache-subset shape history.go readers depend on
// (`InputTokens - CacheRead` and the cache-hit-rate divide). If either side
// drifts, one stage reports two different costs again. Counts mirror the
// committed real capture (internal/execution/testdata).
func TestCompleteStagePricesAllPoolsConsistently(t *testing.T) {
	counts := tokens.TokenCounts{
		Input:           18,
		Output:          236,
		CacheRead:       29622,
		CacheCreation5m: 3308,
	}
	const model = "claude-haiku-4-5-20251001"

	rs := NewRuntimeState("nightgauge/nightgauge", 358, "item-1", testRunID())
	rs.BeginStage(StageIssuePickup)
	rs.CompleteStage(0, counts, model, "")

	sr := rs.CompletedStages[0]
	if want := tokens.CalculateCost(model, counts); sr.CostUSD != want {
		t.Errorf("CostUSD=%v, want CalculateCost's %v — CompleteStage and the fallback estimate diverged",
			sr.CostUSD, want)
	}
	ioOnly := tokens.CalculateCost(model, tokens.TokenCounts{Input: counts.Input, Output: counts.Output})
	if sr.CostUSD <= ioOnly {
		t.Errorf("CostUSD=%v prices no cache pool (input+output alone = %v)", sr.CostUSD, ioOnly)
	}
	if sr.InputTokens != counts.Input+counts.CacheRead {
		t.Errorf("InputTokens=%d, want combined %d (CacheRead is a subset of InputTokens)",
			sr.InputTokens, counts.Input+counts.CacheRead)
	}
	if sr.CacheRead != counts.CacheRead {
		t.Errorf("CacheRead=%d, want %d", sr.CacheRead, counts.CacheRead)
	}
	if sr.CacheCreation != counts.CacheCreation5m+counts.CacheCreation1h {
		t.Errorf("CacheCreation=%d, want %d", sr.CacheCreation, counts.CacheCreation5m+counts.CacheCreation1h)
	}
}

// #390: executor-side token observations must survive the legacy scheduler
// completion signature exactly once. The scheduler can keep calling
// CompleteStageWithCost without cache creation arguments; the stage-keyed
// handoff supplies the omitted pools and is consumed on first completion.
func TestStageTokenCountHandoffIsConsumedOnce(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 390, "item-1", testRunID())
	rs.BeginStage(StageFeatureDev)
	rs.RecordStageTokenCounts(StageFeatureDev, tokens.TokenCounts{
		CacheRead:       29622,
		CacheCreation1h: 3308,
	})
	rs.CompleteStageWithCost(0, 18, 236, 29622, 0.01)

	if got := rs.CompletedStages[0].CacheCreation; got != 3308 {
		t.Fatalf("CacheCreation=%d, want 3308 from executor handoff", got)
	}

	// A new occurrence for the same stage must not inherit the old handoff.
	//
	// Addressed by SEARCH, not by index: since #556 a second occurrence
	// SUPERSEDES the first rather than sitting after it, so CompletedStages[1]
	// is no longer the second feature-dev attempt — it is whatever stage ran
	// next. Positional addressing here would pin the old shape, not the
	// one-shot-consume behaviour this test is about.
	rs.BeginStage(StageFeatureDev)
	rs.CompleteStageWithCost(0, 1, 2, 0, 0.001)
	second := standingAttempt(t, rs, StageFeatureDev)
	if second.CacheCreation != 0 {
		t.Errorf("second occurrence CacheCreation=%d, want 0 after one-shot consume", second.CacheCreation)
	}

	// Callers that already have only a combined total can pass it directly;
	// the variadic tail keeps legacy scheduler call sites source-compatible.
	rs.BeginStage(StageFeaturePlanning)
	rs.CompleteStageWithCost(0, 3, 4, 0, 0.002, 500)
	planning := standingAttempt(t, rs, StageFeaturePlanning)
	if got := planning.CacheCreation; got != 500 {
		t.Errorf("direct CompleteStageWithCost CacheCreation=%d, want 500", got)
	}
}

// #230: a stage completing twice for the same occurrence (same Stage + the
// same BeginStage-stamped StageStart) must yield exactly one completedStages
// entry and must not double-count tokens/cost. Guards against the duplicate
// pipeline-start entry observed in a dogfood run.
func TestCompleteStageIdempotentPerOccurrence(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 244, "item-1", testRunID())

	rs.BeginStage(StageIssuePickup)
	rs.CompleteStage(0, tokens.TokenCounts{Input: 1000, Output: 500}, "", "")
	// Second complete for the SAME occurrence (no BeginStage between).
	rs.CompleteStage(0, tokens.TokenCounts{Input: 1000, Output: 500}, "", "")

	if len(rs.CompletedStages) != 1 {
		t.Fatalf("CompletedStages = %d, want 1 (duplicate complete must not append)", len(rs.CompletedStages))
	}
	if rs.InputTokens != 1000 || rs.OutputTokens != 500 {
		t.Errorf("totals double-counted: input=%d output=%d, want 1000/500", rs.InputTokens, rs.OutputTokens)
	}
}

// standingAttempt returns the single CompletedStages entry for a stage — the
// attempt that currently stands, under the #556 contract. Fails the test if
// there is not exactly one, since "exactly one" IS the contract.
func standingAttempt(t *testing.T, rs *RuntimeState, stage PipelineStage) StageResult {
	t.Helper()
	var found []StageResult
	for _, sr := range rs.CompletedStages {
		if sr.Stage == stage {
			found = append(found, sr)
		}
	}
	if len(found) != 1 {
		t.Fatalf("CompletedStages holds %d entries for %s, want exactly 1: %+v",
			len(found), stage, rs.CompletedStages)
	}
	return found[0]
}

// A legitimate retry re-runs BeginStage (advancing StageStart), so its
// completion is a distinct occurrence and is recorded as one — but since #556
// it SUPERSEDES the earlier attempt rather than appending beside it.
// CompletedStages means "stages whose most recent attempt completed", so it
// holds one entry for the stage; the displaced attempt moves to
// SupersededStages, where the spend readers still find it. Both halves are
// asserted, because dropping the displaced attempt would satisfy the first.
func TestCompleteStageRetrySupersedesRatherThanAppends(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 244, "item-1", testRunID())

	rs.BeginStage(StageIssuePickup)
	rs.CompleteStage(0, tokens.TokenCounts{Input: 100, Output: 50}, "", "")
	first := rs.StageStart
	// A real retry: BeginStage stamps a new StageStart. Sleep guarantees the
	// timestamp advances so the occurrence is distinguishable.
	time.Sleep(time.Millisecond)
	rs.BeginStage(StageIssuePickup)
	rs.CompleteStage(0, tokens.TokenCounts{Input: 100, Output: 50}, "", "")
	second := rs.StageStart

	standing := standingAttempt(t, rs, StageIssuePickup)
	if !standing.StartedAt.Equal(second) {
		t.Errorf("standing entry started at %v, want the retry's %v", standing.StartedAt, second)
	}
	if len(rs.SupersededStages) != 1 || !rs.SupersededStages[0].StartedAt.Equal(first) {
		t.Fatalf("the first attempt was not moved to SupersededStages (%+v) — its spend is "+
			"gone from the per-attempt ledger the history record sums", rs.SupersededStages)
	}
	if got := len(rs.AllStageAttempts()); got != 2 {
		t.Errorf("AllStageAttempts() = %d, want 2 (a genuine retry is still two attempts)", got)
	}
	if rs.InputTokens != 200 || rs.OutputTokens != 100 {
		t.Errorf("run totals = %d in / %d out, want 200/100", rs.InputTokens, rs.OutputTokens)
	}
}

func TestConcurrentAccess(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 1311, "item-123", testRunID())

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rs.BeginStage(StageFeatureDev)
			rs.CompleteStage(0, tokens.TokenCounts{Input: 10, Output: 5}, "", "")
			_ = rs.Snapshot()
			_ = rs.IsComplete()
			_ = rs.TotalDuration()
		}()
	}
	wg.Wait()
}

func TestBeginPhase(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 1899, "item-1", testRunID())
	rs.BeginPhase(StageFeatureDev, "validate-environment", 0, 14)

	if len(rs.PhaseHistory) != 1 {
		t.Fatalf("PhaseHistory len = %d, want 1", len(rs.PhaseHistory))
	}
	p := rs.PhaseHistory[0]
	if p.Stage != StageFeatureDev {
		t.Errorf("Stage = %q, want %q", p.Stage, StageFeatureDev)
	}
	if p.Name != "validate-environment" {
		t.Errorf("Name = %q", p.Name)
	}
	if p.Index != 0 || p.Total != 14 {
		t.Errorf("Index=%d Total=%d, want 0/14", p.Index, p.Total)
	}
	if p.Status != "running" {
		t.Errorf("Status = %q, want running", p.Status)
	}
	if p.StartedAt.IsZero() {
		t.Error("StartedAt should be set")
	}
	if p.CompletedAt != nil {
		t.Error("CompletedAt should be nil")
	}
}

// #217: the same phase:start marker can be sighted more than once for a
// single emission (tool_use command echo, tool_result stdout, text
// narration). Consecutive identical sightings must collapse to one record.
func TestBeginPhase_DedupesRepeatedMarkerSighting(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 244, "item-1", testRunID())
	rs.BeginPhase(StageFeatureDev, "implementation", 3, 14)
	rs.BeginPhase(StageFeatureDev, "implementation", 3, 14)
	rs.BeginPhase(StageFeatureDev, "implementation", 3, 14)

	if len(rs.PhaseHistory) != 1 {
		t.Fatalf("PhaseHistory len = %d, want 1 (duplicate sightings must not append)", len(rs.PhaseHistory))
	}
}

// A clean single pass through a stage — every marker sighted twice (echo +
// tool_result) — must yield exactly one record per phase.
func TestBeginPhase_SinglePassYieldsOneRecordPerPhase(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 244, "item-1", testRunID())
	phases := []string{"validate-environment", "feedback-context-check", "ac-reconcile", "complete-stage"}
	for i, name := range phases {
		rs.BeginPhase(StageFeatureValidate, name, i, len(phases))
		rs.BeginPhase(StageFeatureValidate, name, i, len(phases)) // duplicate sighting
	}

	if len(rs.PhaseHistory) != len(phases) {
		t.Fatalf("PhaseHistory len = %d, want %d (one record per phase)", len(rs.PhaseHistory), len(phases))
	}
	for i, name := range phases {
		if rs.PhaseHistory[i].Name != name {
			t.Errorf("PhaseHistory[%d].Name = %q, want %q", i, rs.PhaseHistory[i].Name, name)
		}
	}
}

// A legitimate re-run of a phase after an intermediate phase must append —
// only CONSECUTIVE duplicates are collapsed.
func TestBeginPhase_AllowsReRunAfterIntermediatePhase(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 244, "item-1", testRunID())
	rs.BeginPhase(StageFeatureDev, "implementation", 3, 14)
	rs.BeginPhase(StageFeatureDev, "testing", 4, 14)
	rs.BeginPhase(StageFeatureDev, "implementation", 3, 14)

	if len(rs.PhaseHistory) != 3 {
		t.Fatalf("PhaseHistory len = %d, want 3 (re-run after another phase is legitimate)", len(rs.PhaseHistory))
	}
}

// A re-emission after the previous record completed is a real re-run, not an
// echo — it must append.
func TestBeginPhase_AllowsReRunAfterComplete(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 244, "item-1", testRunID())
	rs.BeginPhase(StageFeatureDev, "implementation", 3, 14)
	rs.CompletePhase(StageFeatureDev, "implementation")
	rs.BeginPhase(StageFeatureDev, "implementation", 3, 14)

	if len(rs.PhaseHistory) != 2 {
		t.Fatalf("PhaseHistory len = %d, want 2 (re-run after completion is legitimate)", len(rs.PhaseHistory))
	}
}

// A re-emission outside the dedupe window is a real re-run even if the prior
// record never completed (e.g. a stalled phase retried much later).
func TestBeginPhase_AllowsReRunOutsideDedupeWindow(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 244, "item-1", testRunID())
	rs.BeginPhase(StageFeatureDev, "implementation", 3, 14)
	rs.PhaseHistory[0].StartedAt = time.Now().Add(-phaseStartDedupeWindow - time.Second)
	rs.BeginPhase(StageFeatureDev, "implementation", 3, 14)

	if len(rs.PhaseHistory) != 2 {
		t.Fatalf("PhaseHistory len = %d, want 2 (stale running record must not suppress a real re-run)", len(rs.PhaseHistory))
	}
}

func TestCompletePhase(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 1899, "item-1", testRunID())
	rs.BeginPhase(StageFeatureDev, "implementation", 3, 14)
	rs.CompletePhase(StageFeatureDev, "implementation")

	if len(rs.PhaseHistory) != 1 {
		t.Fatalf("PhaseHistory len = %d, want 1", len(rs.PhaseHistory))
	}
	p := rs.PhaseHistory[0]
	if p.Status != "complete" {
		t.Errorf("Status = %q, want complete", p.Status)
	}
	if p.CompletedAt == nil {
		t.Error("CompletedAt should be set")
	}
}

func TestCompletePhaseNoMatch(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 1899, "item-1", testRunID())
	rs.BeginPhase(StageFeatureDev, "implementation", 3, 14)
	// Complete a different name — should not change the existing phase.
	rs.CompletePhase(StageFeatureDev, "quality-review")

	if rs.PhaseHistory[0].Status != "running" {
		t.Errorf("Status = %q, want running (no match)", rs.PhaseHistory[0].Status)
	}
}

func TestSetStageError(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 1899, "item-1", testRunID())
	rs.SetStageError(StageFeatureDev, "exit code 1")

	msg, ok := rs.StageErrors[string(StageFeatureDev)]
	if !ok {
		t.Fatal("StageErrors should contain feature-dev")
	}
	if msg != "exit code 1" {
		t.Errorf("error message = %q", msg)
	}
}

func TestPersistAndLoad(t *testing.T) {
	dir := t.TempDir()
	rs := NewRuntimeState("nightgauge/nightgauge", 1899, "item-1", testRunID())
	// StagePRCreate has no PhaseRegistry entry (#1885): a deterministic stage
	// so this round-trip test's phase count is not perturbed by the
	// registry back-fill exercised elsewhere (phase_settle_parity_test.go).
	rs.BeginStage(StagePRCreate)
	rs.CompleteStage(0, tokens.TokenCounts{Input: 500, Output: 200}, "", "")
	rs.BeginPhase(StagePRCreate, "implementation", 3, 14)
	rs.SetStageError(StageFeaturePlanning, "timeout")

	if err := rs.Persist(dir); err != nil {
		t.Fatalf("Persist: %v", err)
	}

	// Verify file exists — under the run-identity-keyed name (ADR-017 D8),
	// composed by the same helper Persist used.
	path := filepath.Join(dir, SnapshotFilename(1899, rs.RunID))
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("state file missing: %v", err)
	}

	// Load and verify — addressed by run identity, not by issue.
	loaded, err := LoadPersistedState(dir, rs.RunID)
	if err != nil {
		t.Fatalf("LoadPersistedState: %v", err)
	}
	if loaded.Repo != "nightgauge/nightgauge" {
		t.Errorf("Repo = %q", loaded.Repo)
	}
	if loaded.IssueNumber != 1899 {
		t.Errorf("IssueNumber = %d", loaded.IssueNumber)
	}
	if len(loaded.CompletedStages) != 1 {
		t.Errorf("CompletedStages = %d, want 1", len(loaded.CompletedStages))
	}
	if len(loaded.PhaseHistory) != 1 {
		t.Errorf("PhaseHistory = %d, want 1", len(loaded.PhaseHistory))
	}
	if loaded.PhaseHistory[0].Name != "implementation" {
		t.Errorf("PhaseHistory[0].Name = %q", loaded.PhaseHistory[0].Name)
	}
	if loaded.StageErrors[string(StageFeaturePlanning)] != "timeout" {
		t.Errorf("StageErrors missing feature-planning timeout")
	}
}

func TestRuntimeState_SetPaused_PersistsAndLoads(t *testing.T) {
	dir := t.TempDir()
	rs := NewRuntimeState("nightgauge/nightgauge", 2008, "item-1", testRunID())
	rs.SetPaused(true)

	if err := rs.Persist(dir); err != nil {
		t.Fatalf("Persist: %v", err)
	}

	loaded, err := LoadPersistedState(dir, rs.RunID)
	if err != nil {
		t.Fatalf("LoadPersistedState: %v", err)
	}
	if !loaded.Paused {
		t.Error("loaded Paused should be true")
	}
}

func TestRuntimeState_SetPaused_Snapshot(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 2008, "item-1", testRunID())
	rs.SetPaused(true)

	snap := rs.Snapshot()
	if !snap.Paused {
		t.Error("snapshot Paused should be true")
	}
}

func TestRuntimeState_ResumeClears(t *testing.T) {
	dir := t.TempDir()
	rs := NewRuntimeState("nightgauge/nightgauge", 2008, "item-1", testRunID())
	rs.SetPaused(true)
	rs.SetPaused(false)

	if err := rs.Persist(dir); err != nil {
		t.Fatalf("Persist: %v", err)
	}

	loaded, err := LoadPersistedState(dir, rs.RunID)
	if err != nil {
		t.Fatalf("LoadPersistedState: %v", err)
	}
	if loaded.Paused {
		t.Error("loaded Paused should be false after resume")
	}
}

func TestLoadPersistedStateMissing(t *testing.T) {
	dir := t.TempDir()
	_, err := LoadPersistedState(dir, testRunID())
	if err == nil {
		t.Error("expected error for missing file")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing snapshot must report fs.ErrNotExist so callers can tell it from a parse error; got %v", err)
	}
}

func TestPersistAtomicity(t *testing.T) {
	dir := t.TempDir()
	rs := NewRuntimeState("nightgauge/nightgauge", 42, "item-42", testRunID())
	if err := rs.Persist(dir); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	// No .tmp file should remain
	tmpPath := filepath.Join(dir, SnapshotFilename(42, rs.RunID)+".tmp")
	if _, err := os.Stat(tmpPath); err == nil {
		t.Error(".tmp file should not exist after successful persist")
	}
}

func TestPersistJSON(t *testing.T) {
	dir := t.TempDir()
	rs := NewRuntimeState("nightgauge/nightgauge", 100, "item-100", testRunID())
	rs.BeginPhase(StageIssuePickup, "read-issue", 0, 5)
	if err := rs.Persist(dir); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, SnapshotFilename(100, rs.RunID)))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if _, ok := raw["phaseHistory"]; !ok {
		t.Error("JSON should contain phaseHistory key")
	}
	if _, ok := raw["stageErrors"]; !ok {
		t.Error("JSON should contain stageErrors key")
	}
}

func TestSnapshotIncludesPhaseAndErrors(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 1899, "item-1", testRunID())
	rs.BeginPhase(StageFeatureDev, "implementation", 3, 14)
	rs.SetStageError(StageFeaturePlanning, "timeout")

	snap := rs.Snapshot()

	// Verify snapshot has phase and error data
	if len(snap.PhaseHistory) != 1 {
		t.Fatalf("snap PhaseHistory = %d, want 1", len(snap.PhaseHistory))
	}
	if snap.StageErrors[string(StageFeaturePlanning)] != "timeout" {
		t.Error("snap should have StageErrors")
	}

	// Modifying snapshot should not affect original
	snap.PhaseHistory = nil
	delete(snap.StageErrors, string(StageFeaturePlanning))
	if len(rs.PhaseHistory) != 1 {
		t.Error("original PhaseHistory should be unaffected")
	}
	if rs.StageErrors[string(StageFeaturePlanning)] != "timeout" {
		t.Error("original StageErrors should be unaffected")
	}
}

func TestSnapshotIncludesTitleBranchPRURL(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 42, "item-42", testRunID())
	rs.Title = "Add Discord notifications"
	rs.SetBranch("feat/42-discord-notifications")
	rs.SetPRURL("https://github.com/nightgauge/nightgauge/pull/42")

	snap := rs.Snapshot()
	if snap.Title != "Add Discord notifications" {
		t.Errorf("Title = %q", snap.Title)
	}
	if snap.Branch != "feat/42-discord-notifications" {
		t.Errorf("Branch = %q", snap.Branch)
	}
	if snap.PullRequestURL != "https://github.com/nightgauge/nightgauge/pull/42" {
		t.Errorf("PullRequestURL = %q", snap.PullRequestURL)
	}
}

// TestRuntimeStatePRURLWireKey pins the persisted key of the run's PR URL: the
// Go field was renamed PrUrl -> PullRequestURL (#3496), and the extension
// still reads "prUrl" from the runtime snapshot.
func TestRuntimeStatePRURLWireKey(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 42, "item-42", testRunID())
	rs.SetPRURL("https://github.com/nightgauge/nightgauge/pull/42")
	data, err := json.Marshal(rs.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	if m["prUrl"] != "https://github.com/nightgauge/nightgauge/pull/42" {
		t.Errorf("persisted prUrl = %v; keys must not follow the Go rename", m["prUrl"])
	}
}

func TestSnapshotIncludesGateResults(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 42, "item-42", testRunID())
	rs.SetGateResults([]GateResult{
		{GateName: "build", Result: "pass", Timestamp: "2026-03-20T10:00:00Z"},
		{GateName: "tests", Result: "catch", ErrorSummary: "2 tests failed", Timestamp: "2026-03-20T10:01:00Z"},
	})

	snap := rs.Snapshot()
	if len(snap.GateResults) != 2 {
		t.Fatalf("GateResults = %d, want 2", len(snap.GateResults))
	}
	if snap.GateResults[0].GateName != "build" || snap.GateResults[0].Result != "pass" {
		t.Errorf("GateResults[0] = %+v", snap.GateResults[0])
	}
	if snap.GateResults[1].ErrorSummary != "2 tests failed" {
		t.Errorf("GateResults[1].ErrorSummary = %q", snap.GateResults[1].ErrorSummary)
	}

	// Modifying snapshot should not affect original
	snap.GateResults = nil
	if len(rs.GateResults) != 2 {
		t.Error("original GateResults should be unaffected")
	}
}

func TestTitleBranchInJSON(t *testing.T) {
	dir := t.TempDir()
	rs := NewRuntimeState("nightgauge/nightgauge", 100, "item-100", testRunID())
	rs.Title = "Fix login bug"
	rs.SetBranch("fix/100-login-bug")
	if err := rs.Persist(dir); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, SnapshotFilename(100, rs.RunID)))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if _, ok := raw["title"]; !ok {
		t.Error("JSON should contain title key")
	}
	if _, ok := raw["branch"]; !ok {
		t.Error("JSON should contain branch key")
	}
}

func TestRuntimeState_RunID_SetAndSnapshot(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 3557, "item-abc", "01966b4c-0000-7000-a000-000000000042")

	snap := rs.Snapshot()
	if snap.RunID != rs.RunID {
		t.Errorf("Snapshot RunID = %q, want %q", snap.RunID, rs.RunID)
	}
}

func TestRuntimeState_RunID_Persisted(t *testing.T) {
	dir := t.TempDir()
	rs := NewRuntimeState("nightgauge/nightgauge", 3557, "item-abc", "01966b4c-0000-7000-a000-000000000042")

	if err := rs.Persist(dir); err != nil {
		t.Fatalf("Persist: %v", err)
	}

	loaded, err := LoadPersistedState(dir, rs.RunID)
	if err != nil {
		t.Fatalf("LoadPersistedState: %v", err)
	}
	if loaded.RunID != rs.RunID {
		t.Errorf("loaded RunID = %q, want %q", loaded.RunID, rs.RunID)
	}
}

// TestSetWorktree_WritesOnlyTheWorktree pins the one-field contract behind
// SetWorktree (#399): it is called before a child process exists, so it must
// never write PID. Re-implementing it as SetProcess(0, dir) would satisfy the
// worktree assertion and quietly clear a PID a later stage had recorded — and a
// non-zero PID it invented would let a run that never spawned answer the
// liveness ladder's "is your stage child alive?" arm.
func TestSetWorktree_WritesOnlyTheWorktree(t *testing.T) {
	const worktree = "/tmp/ws/.nightgauge/worktrees/nightgauge-issue-399"

	rs := NewRuntimeState("nightgauge/nightgauge", 399, "item-399", testRunID())

	// Populate the neighbourhood the setter must not touch. Enumerated
	// assertions only catch the fields someone thought to enumerate — a
	// re-implementation that wiped Branch or AuthoritativeChangeClass on its way
	// to WorktreeDir would satisfy a "PID is still 0" list and stay green. The
	// comparison below is structural for that reason: every field of the
	// snapshot is in scope without being named here.
	rs.SetBranch("fix/399-worktree-stamp")
	rs.BeginStage(StageFeatureDev)
	rs.SetAuthoritativeChangeClass("code")
	rs.SetStageError(StageFeatureDev, "stage died before spawn")
	rs.RecordStageModel(StageFeatureDev, "opus")
	rs.RecordStageAdapter(StageFeatureDev, "codex")
	rs.SetPRURL("https://example.invalid/pull/399")

	before := rs.Snapshot()
	rs.SetWorktree(worktree)
	after := rs.Snapshot()

	if after.WorktreeDir != worktree {
		t.Fatalf("WorktreeDir = %q, want %q", after.WorktreeDir, worktree)
	}
	// Neutralise the one field the setter is allowed to write; everything else
	// must be identical. Snapshot reads no clocks and copies only recorded
	// values, so deep equality here is exact, not approximate.
	before.WorktreeDir = after.WorktreeDir
	if !reflect.DeepEqual(before, after) {
		t.Errorf("SetWorktree wrote more than WorktreeDir — it is called before a child exists and must be a "+
			"one-field write (#399).\nbefore: %+v\nafter:  %+v", before, after)
	}
	if pid := rs.StageChildPID(); pid != 0 {
		t.Errorf("PID = %d, want 0 — SetWorktree must not invent a process identity", pid)
	}

	// A stamp arriving after a real spawn (the idempotent re-stamp RunStage
	// performs) must leave that process identity intact.
	rs.SetProcess(4242, worktree)
	rs.SetWorktree(worktree)
	if pid := rs.StageChildPID(); pid != 4242 {
		t.Errorf("PID = %d after a re-stamp, want 4242 — SetWorktree must not clear a recorded child", pid)
	}
}

func TestActualLinesChanged_PreservesMeasuredZeroAcrossSnapshotAndDisk(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 369, "item-369", testRunID())
	if rs.Snapshot().ActualLinesChanged != nil {
		t.Fatal("new runtime has an actual-lines measurement before pr-create")
	}
	rs.SetActualLinesChanged(0)
	snap := rs.Snapshot()
	if snap.ActualLinesChanged == nil || *snap.ActualLinesChanged != 0 {
		t.Fatalf("snapshot ActualLinesChanged = %v, want pointer to measured zero", snap.ActualLinesChanged)
	}

	dir := t.TempDir()
	if err := rs.Persist(dir); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	loaded, err := LoadPersistedState(dir, rs.RunID)
	if err != nil {
		t.Fatalf("LoadPersistedState: %v", err)
	}
	if loaded.ActualLinesChanged == nil || *loaded.ActualLinesChanged != 0 {
		t.Fatalf("loaded ActualLinesChanged = %v, want pointer to measured zero", loaded.ActualLinesChanged)
	}
}

// --- Cross-process run ownership (#557) ------------------------------------
//
// The terminal latch is per-RUNTIME-OBJECT: `sealed` lives in memory, so it can
// only stop the process that set it from re-creating the snapshot it removed. A
// second process that rehydrated the same run identity holds no such latch over
// the owner, and its SealAndRemove deletes a file the owner re-creates at its
// next stage-boundary persist. OwnerPID makes ownership an identity-scoped fact
// the snapshot itself carries, and SealAndRemove — the ONE destructive,
// file-owning operation — is where the refusal lands.

// liveForeignPID returns a pid that is alive and is NOT this process — the test
// binary's parent, which outlives every test in the binary. It stands in for
// the `nightgauge run` scheduler process that owns the run while a separate
// `serve` daemon observes it.
func liveForeignPID(t *testing.T) int {
	t.Helper()
	pid := os.Getppid()
	if pid <= 1 || pid == os.Getpid() || !runstate.ProcessAlive(pid) {
		t.Skipf("no live foreign pid available for this test (ppid %d)", pid)
	}
	return pid
}

// TestRuntimeSnapshotNamesItsOwnerOnDisk pins the fact the whole refusal rests
// on: the owner reaches disk, so it is discoverable by a process that did not
// mint the runtime. Without this, ownership would be a per-process belief and
// the cross-process case could not be decided at all.
func TestRuntimeSnapshotNamesItsOwnerOnDisk(t *testing.T) {
	dir := t.TempDir()
	rs := NewRuntimeState("acme/platform", 557, "", testRunID())
	if rs.OwnerPID != os.Getpid() {
		t.Fatalf("NewRuntimeState OwnerPID = %d, want this process (%d)", rs.OwnerPID, os.Getpid())
	}
	if err := rs.Persist(dir); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	loaded, err := LoadSnapshotByIdentity(dir, rs.IssueNumber, rs.RunID)
	if err != nil {
		t.Fatalf("LoadSnapshotByIdentity: %v", err)
	}
	if loaded.OwnerPID != os.Getpid() {
		t.Errorf("snapshot on disk names owner pid %d, want %d — ownership must survive the disk or no other process can read it",
			loaded.OwnerPID, os.Getpid())
	}
}

// TestSealAndRemove_RefusesWhileTheOwningProcessIsStillAlive is the state-layer
// half of #557: the observing process may not seal what a live owner is still
// writing, and a refusal leaves BOTH the file and the run untouched.
func TestSealAndRemove_RefusesWhileTheOwningProcessIsStillAlive(t *testing.T) {
	dir := t.TempDir()
	rs := NewRuntimeState("acme/platform", 557, "", testRunID())
	rs.OwnerPID = liveForeignPID(t)
	rs.BeginStage(StageFeatureDev)
	if err := rs.Persist(dir); err != nil {
		t.Fatalf("Persist: %v", err)
	}

	if err := rs.SealAndRemove(dir); !errors.Is(err, ErrNotRunOwner) {
		t.Fatalf("SealAndRemove = %v, want ErrNotRunOwner", err)
	}

	loaded, err := LoadSnapshotByIdentity(dir, rs.IssueNumber, rs.RunID)
	if err != nil {
		t.Fatalf("the live owner's snapshot was REMOVED by a process that does not own it: %v", err)
	}
	if loaded.Terminal {
		t.Error("a refused seal still stamped the durable terminal marker onto a live owner's snapshot")
	}
	if rs.IsSealed() {
		t.Error("a refused seal latched the in-memory seal — a refusal must change nothing")
	}
	// The refusal must not close the run: it is a statement about WHO may seal,
	// never about whether the run is over.
	if err := rs.Persist(dir); err != nil {
		t.Errorf("a refused seal closed the run to further writes: %v", err)
	}
}

// TestSealAndRemove_ProceedsWhenTheOwningProcessIsGone is the other half, and
// it is what keeps the refusal from becoming a leak: a liveness-scoped refusal
// must never strand a run whose owner has died.
func TestSealAndRemove_ProceedsWhenTheOwningProcessIsGone(t *testing.T) {
	dir := t.TempDir()
	rs := NewRuntimeState("acme/platform", 557, "", testRunID())
	rs.OwnerPID = pidtest.Reaped(t, runstate.ProcessAlive)
	rs.BeginStage(StageFeatureDev)
	if err := rs.Persist(dir); err != nil {
		t.Fatalf("Persist: %v", err)
	}

	if err := rs.SealAndRemove(dir); err != nil {
		t.Fatalf("a GONE owner's run was not sealed (%v) — the ownership refusal is scoped to liveness and must never strand a run whose owner is dead", err)
	}
	if _, err := LoadSnapshotByIdentity(dir, rs.IssueNumber, rs.RunID); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("snapshot lookup after the seal = %v, want fs.ErrNotExist", err)
	}
	if !rs.IsSealed() {
		t.Error("the seal did not latch")
	}
	if err := rs.Persist(dir); !errors.Is(err, ErrRunSealed) {
		t.Errorf("post-seal Persist = %v, want ErrRunSealed", err)
	}
}

// TestAdoptOwnership_TakesAGoneOwnersRunAndLeavesALiveOnesAlone pins the
// transfer rule. It is what keeps "at most one live owner per run identity"
// true when the adopter is not the minter: two processes must not each adopt
// one dead owner's snapshot and each be allowed to seal.
func TestAdoptOwnership_TakesAGoneOwnersRunAndLeavesALiveOnesAlone(t *testing.T) {
	gone := NewRuntimeState("acme/platform", 557, "", testRunID())
	dead := pidtest.Reaped(t, runstate.ProcessAlive)
	gone.OwnerPID = dead
	previous, moved := gone.AdoptOwnership()
	if !moved {
		t.Fatal("adoption did NOT take a gone owner's run — the next adopter would be allowed to seal it too")
	}
	if previous != dead {
		t.Errorf("AdoptOwnership reported previous owner %d, want %d", previous, dead)
	}
	if gone.OwnerPID != os.Getpid() {
		t.Errorf("after adoption OwnerPID = %d, want this process (%d)", gone.OwnerPID, os.Getpid())
	}
	if !gone.OwnedByThisProcess() {
		t.Error("OwnedByThisProcess is false after this process adopted the run")
	}

	live := NewRuntimeState("acme/platform", 557, "", testRunID())
	owner := liveForeignPID(t)
	live.OwnerPID = owner
	if _, moved := live.AdoptOwnership(); moved {
		t.Error("adoption TOOK a LIVE owner's run — the adopter must keep naming the owner it found, or its own seal stops being refused")
	}
	if live.OwnerPID != owner {
		t.Errorf("after adopting a live owner's run OwnerPID = %d, want the owner %d", live.OwnerPID, owner)
	}
	if live.OwnedByThisProcess() {
		t.Error("OwnedByThisProcess is true for a run a different live process owns")
	}
}

// ── CompletedStages means "most recent attempt" (#556) ────────────────────

// The contract in one arm: beginning a stage that is already booked complete
// un-books it, and does not disturb any other stage.
//
// This is the state-layer half of the extension symptom. On a backtrack the
// scheduler rewinds stageIdx and re-dispatches an earlier stage; the persisted
// snapshot then named that stage in BOTH `stage` and `completedStages`, and
// applyRuntimeSnapshot's `!stages[goState.stage]` guard — which is correct and
// stays — therefore skipped it. The operator watched a stage run while the tree
// showed it complete, for the whole of its second attempt.
func TestBeginStage_RemovesStageFromCompletedStages(t *testing.T) {
	dir := t.TempDir()
	runID := testRunID()
	rs := NewRuntimeState("nightgauge/nightgauge", 556, "item-556", runID)

	rs.BeginStage(StageIssuePickup)
	rs.CompleteStage(0, tokens.TokenCounts{Input: 100, Output: 50}, "", "")
	rs.BeginStage(StageFeatureDev)
	rs.CompleteStage(0, tokens.TokenCounts{Input: 200, Output: 80}, "", "")

	// The backtrack: feature-dev is re-dispatched.
	time.Sleep(time.Millisecond)
	rs.BeginStage(StageFeatureDev)

	if err := rs.Persist(dir); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	loaded, err := LoadPersistedState(dir, runID)
	if err != nil {
		t.Fatalf("LoadPersistedState: %v", err)
	}

	if loaded.Stage != StageFeatureDev {
		t.Errorf("snapshot stage = %q, want %q", loaded.Stage, StageFeatureDev)
	}
	for _, sr := range loaded.CompletedStages {
		if sr.Stage == StageFeatureDev {
			t.Errorf("feature-dev is still in completedStages while it is being re-dispatched; "+
				"the extension's `!stages[goState.stage]` guard will render it complete, "+
				"never running (completedStages = %+v)", loaded.CompletedStages)
		}
	}

	// The stage that was NOT re-dispatched must survive: a prune that cleared
	// the slice would satisfy the arm above and lose the run's history.
	foundPickup := false
	for _, sr := range loaded.CompletedStages {
		if sr.Stage == StageIssuePickup {
			foundPickup = true
		}
	}
	if !foundPickup {
		t.Errorf("issue-pickup vanished from completedStages = %+v; BeginStage must un-book "+
			"only the stage it is beginning", loaded.CompletedStages)
	}
}

// The cost-accounting guard the issue body warns about: pruning the stage from
// CompletedStages must not lose the first attempt's spend. It is a MOVE, and
// the run's own totals are unchanged by it.
func TestCompletedStages_MeansMostRecentAttempt(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 556, "item-556", testRunID())

	rs.BeginStage(StageFeatureDev)
	firstStart := rs.StageStart
	rs.CompleteStageWithCost(0, 1000, 400, 0, 1.25)

	time.Sleep(2 * time.Millisecond)
	rs.BeginStage(StageFeatureDev)
	secondStart := rs.StageStart
	rs.CompleteStageWithCost(0, 300, 100, 0, 0.75)

	if firstStart.Equal(secondStart) {
		t.Fatal("the two attempts share a StageStart — the fixture cannot tell them apart")
	}

	var standing []StageResult
	for _, sr := range rs.CompletedStages {
		if sr.Stage == StageFeatureDev {
			standing = append(standing, sr)
		}
	}
	if len(standing) != 1 {
		t.Fatalf("feature-dev appears %d times in CompletedStages, want exactly 1 "+
			"(the most recent attempt): %+v", len(standing), rs.CompletedStages)
	}
	if !standing[0].StartedAt.Equal(secondStart) {
		t.Errorf("the standing feature-dev entry started at %v, want the SECOND attempt's %v",
			standing[0].StartedAt, secondStart)
	}

	// SPEND SURVIVES. The run totals count both attempts…
	if rs.InputTokens != 1300 || rs.OutputTokens != 500 {
		t.Errorf("run totals = %d in / %d out, want 1300/500 — both attempts",
			rs.InputTokens, rs.OutputTokens)
	}
	if rs.TotalCostUSD != 2.0 {
		t.Errorf("TotalCostUSD = %v, want 2.0 — both attempts", rs.TotalCostUSD)
	}

	// …and so does the PER-ENTRY ledger, which is what the durable history
	// record actually sums. A prune that dropped the displaced attempt would
	// leave the two in silent disagreement: TotalCostUSD says $2.00 and
	// estimated_cost_usd says $0.75.
	attemptCost := 0.0
	attemptIn, attemptOut := 0, 0
	for _, sr := range rs.AllStageAttempts() {
		attemptCost += sr.CostUSD
		attemptIn += sr.InputTokens
		attemptOut += sr.OutputTokens
	}
	if attemptCost != rs.TotalCostUSD || attemptIn != rs.InputTokens || attemptOut != rs.OutputTokens {
		t.Errorf("per-attempt ledger (%d in / %d out / $%.2f) disagrees with the run totals "+
			"(%d in / %d out / $%.2f) — a displaced attempt's spend was dropped rather than moved",
			attemptIn, attemptOut, attemptCost,
			rs.InputTokens, rs.OutputTokens, rs.TotalCostUSD)
	}
}

// "Has this run ever been to pr-create" is a question about history, and it
// gates an irreversible side effect: claiming the branch's open PR. It must
// keep answering yes while pr-create is being re-dispatched.
func TestHasCompletedStage_SurvivesARedispatch(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 556, "item-556", testRunID())

	rs.BeginStage(StagePRCreate)
	rs.CompleteStage(0, tokens.TokenCounts{Input: 10, Output: 5}, "", "")
	if !rs.HasCompletedStage(StagePRCreate) {
		t.Fatal("HasCompletedStage(pr-create) is false right after completing it")
	}

	time.Sleep(time.Millisecond)
	rs.BeginStage(StagePRCreate)
	if !rs.HasCompletedStage(StagePRCreate) {
		t.Error("HasCompletedStage(pr-create) went false while pr-create was re-dispatched; " +
			"the run would disown a PR it really opened")
	}
	if rs.HasCompletedStage(StageFeatureValidate) {
		t.Error("HasCompletedStage answers yes for a stage the run never ran")
	}
}

// #2536: a completion with no stage begun must book nothing. Before the guard
// it booked Stage "" with Duration time.Since(time.Time{}) — MaxInt64.
func TestCompleteStageWithNoStageBegunBooksNothing(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 2536, "item-1", testRunID())

	rs.CompleteStage(0, tokens.TokenCounts{Input: 1000, Output: 500}, "claude-haiku-4-5-20251001", "")
	rs.CompleteStageWithCost(0, 1000, 500, 0, 2.5)

	if n := len(rs.CompletedStages); n != 0 {
		t.Fatalf("CompletedStages = %d entries (%+v), want 0", n, rs.CompletedStages)
	}
	if rs.TotalCostUSD != 0 {
		t.Errorf("TotalCostUSD = %v, want 0", rs.TotalCostUSD)
	}
}

func TestCompleteStageWithZeroStageStartBooksNothing(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 2536, "item-1", testRunID())
	rs.Stage = StageFeatureDev // named, but never stamped by BeginStage
	rs.StageStart = time.Time{}

	rs.CompleteStageWithCost(0, 1000, 500, 0, 2.5)

	if n := len(rs.CompletedStages); n != 0 {
		t.Fatalf("CompletedStages = %d entries (%+v), want 0", n, rs.CompletedStages)
	}
	if rs.TotalCostUSD != 0 {
		t.Errorf("TotalCostUSD = %v, want 0", rs.TotalCostUSD)
	}
}

func TestCurrentStageReportsBegunStage(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 2536, "item-1", testRunID())
	if got := rs.CurrentStage(); got != "" {
		t.Errorf("CurrentStage() before BeginStage = %q, want empty", got)
	}
	rs.BeginStage(StageFeatureDev)
	if got := rs.CurrentStage(); got != StageFeatureDev {
		t.Errorf("CurrentStage() = %q, want %q", got, StageFeatureDev)
	}
}

// The host-slept verdict is current-attempt state paired with StageErrors
// (#3158): a later plain SetStageError clears it, and the snapshot copies it.
func TestStageHostSleptVerdictContract(t *testing.T) {
	rs := NewRuntimeState("o/r", 1, "", "run")
	rs.SetStageHostSleptError(StageFeatureDev, "[host-slept] slept")
	snap := rs.Snapshot()
	if !snap.StageHostSlept[string(StageFeatureDev)] {
		t.Fatal("snapshot lacks the host-slept verdict")
	}
	snap.StageHostSlept[string(StageFeatureDev)] = false
	if !rs.Snapshot().StageHostSlept[string(StageFeatureDev)] {
		t.Fatal("snapshot map aliases the live map")
	}
	rs.SetStageError(StageFeatureDev, "[host-slept] echoed by an agent")
	if rs.Snapshot().StageHostSlept[string(StageFeatureDev)] {
		t.Error("SetStageError did not clear the host-slept verdict")
	}
}

func TestPRURL(t *testing.T) {
	var nilRS *RuntimeState
	if got := nilRS.PRURL(); got != "" {
		t.Fatalf("nil runtime PRURL = %q", got)
	}
	rs := NewRuntimeState("o/r", 1, "item", "run")
	if got := rs.PRURL(); got != "" {
		t.Fatalf("fresh runtime PRURL = %q", got)
	}
	rs.SetPRURL("https://github.com/o/r/pull/9")
	if got := rs.PRURL(); got != "https://github.com/o/r/pull/9" {
		t.Fatalf("PRURL = %q", got)
	}
}

func TestLatestPhaseLabel(t *testing.T) {
	var nilRS *RuntimeState
	if got := nilRS.LatestPhaseLabel(StageFeatureDev); got != "" {
		t.Fatalf("nil runtime label = %q", got)
	}
	rs := NewRuntimeState("o/r", 1, "item", "run")
	if got := rs.LatestPhaseLabel(StageFeatureDev); got != "" {
		t.Fatalf("no phases: label = %q", got)
	}
	rs.BeginPhase(StageFeatureDev, "plan-verification", 3, 17)
	rs.BeginPhase(StageFeaturePlanning, "other-stage", 1, 5)
	if got, want := rs.LatestPhaseLabel(StageFeatureDev), "plan-verification (4/17) running"; got != want {
		t.Fatalf("label = %q, want %q (other stage ignored, 1-based)", got, want)
	}
	rs.BeginPhase(StageFeatureDev, "implementation", 7, 17)
	rs.CompletePhase(StageFeatureDev, "implementation")
	if got, want := rs.LatestPhaseLabel(StageFeatureDev), "implementation (8/17) complete"; got != want {
		t.Fatalf("latest wins: label = %q, want %q", got, want)
	}
	rs.BeginPhase(StageFeatureDev, "untotalled", 0, 0)
	if got, want := rs.LatestPhaseLabel(StageFeatureDev), "untotalled running"; got != want {
		t.Fatalf("total 0: label = %q, want %q", got, want)
	}
}

func TestPhasePosition(t *testing.T) {
	var nilRS *RuntimeState
	if _, _, ok := nilRS.PhasePosition(StageFeatureDev, "x"); ok {
		t.Fatal("nil runtime must report no position")
	}
	rs := NewRuntimeState("o/r", 1, "item", "run")
	if _, _, ok := rs.PhasePosition(StageFeatureDev, "implementation"); ok {
		t.Fatal("unknown phase must report no position")
	}
	rs.BeginPhase(StageFeatureDev, "implementation", 7, 17)
	rs.BeginPhase(StageFeaturePlanning, "implementation", 2, 9)
	if i, n, ok := rs.PhasePosition(StageFeatureDev, "implementation"); !ok || i != 7 || n != 17 {
		t.Fatalf("position = (%d,%d,%v), want (7,17,true)", i, n, ok)
	}
}

// #3487: the booking's flag is the only signal its consumers read, and they
// read it off a snapshot.
func TestSnapshotCarriesPartialNoOp(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 3487, "item-123", testRunID())
	if rs.Snapshot().PartialNoOp {
		t.Fatal("a new run is not a partial no-op")
	}
	rs.MarkPartialNoOp()
	snap := rs.Snapshot()
	if !snap.PartialNoOp || !snap.Snapshot().PartialNoOp {
		t.Fatal("the snapshot dropped PartialNoOp")
	}
}

// #3487: every retry, escalation, relap and resume begins a stage, so the flag
// cannot outlive the attempt that set it.
func TestBeginStageClearsPartialNoOp(t *testing.T) {
	rs := NewRuntimeState("nightgauge/nightgauge", 3487, "item-123", testRunID())
	rs.MarkPartialNoOp()
	rs.BeginStage(StagePRCreate)
	if rs.Snapshot().PartialNoOp {
		t.Fatal("a stage began and the no-op flag survived it")
	}
}
