package orchestrator

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/diagnostics"
	"github.com/nightgauge/nightgauge/internal/reclaim"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"

	"github.com/nightgauge/nightgauge/internal/gittest"

	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

// readExitRecords loads every JSONL line from the previous and the current
// UTC day's exit-records files, oldest first. The daily file is named by UTC
// day, so a record written just before UTC midnight lands in the previous
// day's file when the read happens just after it (#3888). Missing files are
// skipped (the writer creates them lazily and skips on empty rootDir).
func readExitRecords(t *testing.T, rootDir string) []diagnostics.StageExitRecord {
	t.Helper()
	now := time.Now().UTC()
	var out []diagnostics.StageExitRecord
	for _, day := range []time.Time{now.AddDate(0, 0, -1), now} {
		out = append(out, readExitRecordFile(t, diagnostics.DailyFilePath(rootDir, day))...)
	}
	return out
}

// readExitRecordFile decodes one daily JSONL file; a missing file yields nil.
func readExitRecordFile(t *testing.T, path string) []diagnostics.StageExitRecord {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("open daily file: %v", err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var out []diagnostics.StageExitRecord
	for scanner.Scan() {
		var rec diagnostics.StageExitRecord
		if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
			t.Fatalf("unmarshal: %v (line %q)", err, scanner.Text())
		}
		out = append(out, rec)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	return out
}

// TestReadExitRecords_IncludesPreviousUTCDay pins the midnight-rollover fix:
// a record in yesterday's UTC daily file must still be read (#3888).
func TestReadExitRecords_IncludesPreviousUTCDay(t *testing.T) {
	t.Parallel()
	root := layouttest.Repo(t)
	dir, err := diagnostics.ExitRecordsDir(root)
	if err != nil {
		t.Fatalf("exit-records dir: %v", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	line, err := json.Marshal(diagnostics.StageExitRecord{Stage: "yesterday-stage", Issue: 3888})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	path := diagnostics.DailyFilePath(root, time.Now().UTC().AddDate(0, 0, -1))
	if err := os.WriteFile(path, append(line, '\n'), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	recs := readExitRecords(t, root)
	if len(recs) != 1 || recs[0].Stage != "yesterday-stage" || recs[0].Issue != 3888 {
		t.Fatalf("readExitRecords = %+v, want the previous-day record", recs)
	}
}

// TestWriteStageExitRecord_Success pins the schema for a healthy stage exit.
// The record carries success=true, the actual cost, and an elapsed_ms ≥ 0.
func TestWriteStageExitRecord_Success(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	root := layouttest.Repo(t)
	runID := testRunID()
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 3605, "item-id", runID)
	item := types.BoardItem{Number: 3605, Repo: "nightgauge/nightgauge"}
	result := &StageRunResult{
		ExitCode:        0,
		InputTokens:     1000,
		OutputTokens:    200,
		CacheReadTokens: 5000,
		CostUsd:         0.0421,
	}

	stageStart := time.Now().Add(-2 * time.Second)
	s.writeStageExitRecord(item, state.StageFeatureDev, runtime, result,
		0, nil, 0.0421, "sonnet-4-5", 1000, 200, 5000, stageStart, root, "", "")

	recs := readExitRecords(t, root)
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	got := recs[0]
	if !got.Success {
		t.Errorf("Success = false, want true")
	}
	if got.ExitCode == nil || *got.ExitCode != 0 {
		t.Errorf("ExitCode = %v, want pointer to 0", got.ExitCode)
	}
	if got.Stage != string(state.StageFeatureDev) {
		t.Errorf("Stage = %q, want %q", got.Stage, state.StageFeatureDev)
	}
	if got.Issue != 3605 {
		t.Errorf("Issue = %d, want 3605", got.Issue)
	}
	if got.Repo != "nightgauge/nightgauge" {
		t.Errorf("Repo = %q", got.Repo)
	}
	if got.RunID != runID {
		t.Errorf("RunID = %q, want the constructor's identity %q", got.RunID, runID)
	}
	if got.Tokens.Input != 1000 || got.Tokens.Output != 200 || got.Tokens.CacheRead != 5000 {
		t.Errorf("Tokens = %+v", got.Tokens)
	}
	if got.Tokens.CostUsd != 0.0421 {
		t.Errorf("Tokens.CostUsd = %v, want 0.0421", got.Tokens.CostUsd)
	}
	if got.ElapsedMs < 1000 {
		// stageStart was 2s ago — at least 1s should have accrued.
		t.Errorf("ElapsedMs = %d, want >= 1000", got.ElapsedMs)
	}
	if got.TerminalKind != "" {
		t.Errorf("TerminalKind = %q, want empty (success)", got.TerminalKind)
	}
}

// TestWriteStageExitRecord_FailureClassifiesTerminalKind ensures the daily
// JSONL carries a terminal_kind on failure so retros can `jq` straight on the
// file without joining the V3 record. Stall-kill exit text gets mapped to
// the canonical TerminalKindStallKill.
func TestWriteStageExitRecord_FailureClassifiesTerminalKind(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	root := layouttest.Repo(t)
	runID := testRunID()
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 3605, "item-id", runID)
	item := types.BoardItem{Number: 3605, Repo: "nightgauge/nightgauge"}
	result := &StageRunResult{ExitCode: 137}

	stallErr := errors.New("[stall-killed] subprocess idle for 20m, exceeded idle threshold")
	s.writeStageExitRecord(item, state.StageFeatureDev, runtime, result,
		137, stallErr, 0, "sonnet-4-5", 0, 0, 0, time.Now().Add(-5*time.Minute), root, "", "")

	recs := readExitRecords(t, root)
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	got := recs[0]
	if got.Success {
		t.Errorf("Success = true, want false")
	}
	if got.ExitCode == nil || *got.ExitCode != 137 {
		t.Errorf("ExitCode = %v, want pointer to 137", got.ExitCode)
	}
	if got.TerminalKind != TerminalKindStallKill {
		t.Errorf("TerminalKind = %q, want %q", got.TerminalKind, TerminalKindStallKill)
	}
	if got.ElapsedMs < 1000 {
		t.Errorf("ElapsedMs = %d, want >= 1000 (5min stage)", got.ElapsedMs)
	}
}

// TestWriteStageExitRecord_OperatorStopDistinctFromHang pins #1848 AC2/AC3:
// an operator-stopped stage and a zero-output hang produce identical timing and
// token shapes, and only the structural Cancelled flag tells them apart. The
// stopped record must name operator_stop (and the operator as signal source);
// the hang record must not.
func TestWriteStageExitRecord_OperatorStopDistinctFromHang(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	stageStart := time.Now().Add(-3 * time.Minute)
	write := func(cancelled bool) diagnostics.StageExitRecord {
		root := layouttest.Repo(t)
		runtime := state.NewRuntimeState("nightgauge/nightgauge", 1848, "item-id", testRunID())
		item := types.BoardItem{Number: 1848, Repo: "nightgauge/nightgauge"}
		result := &StageRunResult{
			ExitCode:     143,
			ElapsedMs:    180000,
			IdleMsAtExit: 170000,
			Cancelled:    cancelled,
		}
		s.writeStageExitRecord(item, state.StagePRMerge, runtime, result,
			143, errors.New("exit status 143"), 0, "sonnet-4-5", 0, 0, 0, stageStart, root, "", "")
		recs := readExitRecords(t, root)
		if len(recs) != 1 {
			t.Fatalf("expected 1 record, got %d", len(recs))
		}
		return recs[0]
	}

	stopped := write(true)
	hang := write(false)

	if stopped.TerminalKind != TerminalKindOperatorStop {
		t.Errorf("stopped TerminalKind = %q, want %q", stopped.TerminalKind, TerminalKindOperatorStop)
	}
	if stopped.SignalSource != SignalSourceOperator {
		t.Errorf("stopped SignalSource = %q, want %q", stopped.SignalSource, SignalSourceOperator)
	}
	if hang.TerminalKind == TerminalKindOperatorStop {
		t.Errorf("hang TerminalKind = %q, must not be operator_stop", hang.TerminalKind)
	}
	if hang.SignalSource == SignalSourceOperator {
		t.Errorf("hang SignalSource = operator, want empty")
	}
	if stopped.ElapsedMs != hang.ElapsedMs || stopped.IdleMsAtExit != hang.IdleMsAtExit {
		t.Fatalf("fixture drift: timing differs (%d/%d vs %d/%d)",
			stopped.ElapsedMs, stopped.IdleMsAtExit, hang.ElapsedMs, hang.IdleMsAtExit)
	}
}

// TestWriteStageExitRecord_ForwardsTSDiagnosticFields verifies that diagnostic
// fields populated by the TS SkillRunner (signal, signal_source, stderr_tail,
// last_bash_command, stop_hook_errored, session_id, idle_ms_at_exit) round-trip
// from StageRunResult into the persisted record.
func TestWriteStageExitRecord_ForwardsTSDiagnosticFields(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	root := layouttest.Repo(t)
	runID := testRunID()
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 3591, "item-id", runID)
	item := types.BoardItem{Number: 3591, Repo: "nightgauge/nightgauge"}

	lastBashExit := 1
	result := &StageRunResult{
		ExitCode:            137,
		SessionID:           "abc-123-def-456",
		Signal:              "SIGKILL",
		SignalSource:        "stall-kill",
		ElapsedMs:           397_123,
		IdleMsAtExit:        4521,
		CacheCreationTokens: 80,
		LastBashCommand:     "nightgauge project move-status 3591 in-progress",
		LastBashExit:        &lastBashExit,
		StopHookErrored:     true,
		StderrTail:          "[skillRunner] Stage exceeded stall idle threshold (20m without output)",
	}

	s.writeStageExitRecord(item, state.StageFeaturePlanning, runtime, result,
		137, errors.New("[stall-killed] mystery exit"), 0, "sonnet-4-5",
		0, 0, 0, time.Now().Add(-time.Second), root, "", "")

	recs := readExitRecords(t, root)
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	got := recs[0]
	if got.SessionID != "abc-123-def-456" {
		t.Errorf("SessionID = %q", got.SessionID)
	}
	if got.Signal != "SIGKILL" {
		t.Errorf("Signal = %q", got.Signal)
	}
	if got.SignalSource != "stall-kill" {
		t.Errorf("SignalSource = %q", got.SignalSource)
	}
	if got.IdleMsAtExit != 4521 {
		t.Errorf("IdleMsAtExit = %d", got.IdleMsAtExit)
	}
	if got.LastBashCommand != "nightgauge project move-status 3591 in-progress" {
		t.Errorf("LastBashCommand = %q", got.LastBashCommand)
	}
	if got.LastBashExit == nil || *got.LastBashExit != 1 {
		t.Errorf("LastBashExit = %v", got.LastBashExit)
	}
	if !got.StopHookErrored {
		t.Errorf("StopHookErrored = false, want true")
	}
	if !strings.Contains(got.StderrTail, "skillRunner") {
		t.Errorf("StderrTail did not round-trip: %q", got.StderrTail)
	}
	if got.Tokens.CacheCreation != 80 {
		t.Errorf("Tokens.CacheCreation = %d, want 80 (from TS forward)", got.Tokens.CacheCreation)
	}
	// TS-provided ElapsedMs wins when present.
	if got.ElapsedMs != 397_123 {
		t.Errorf("ElapsedMs = %d, want 397123 (TS-provided)", got.ElapsedMs)
	}
}

// TestWriteStageExitRecord_CLIFailureCarriesTerminalKindAndStderrTail pins
// #563: a CLI-mode failure passes stageErr == nil (the executor never
// returned a Go error — execution.Manager reported the reason on the
// result's ErrorText instead), so the old classification here — stageErr,
// then the runtime StageErrors map — saw nothing and wrote terminal_kind=""
// and stderr_tail="". The history record (scheduler.go:6199) already
// classifies from stageFailureText(err, result), so the two forensic
// surfaces disagreed about the identical failure. This pins that they no
// longer can.
func TestWriteStageExitRecord_CLIFailureCarriesTerminalKindAndStderrTail(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	root := layouttest.Repo(t)
	runID := testRunID()
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 563, "item-id", runID)
	item := types.BoardItem{Number: 563, Repo: "nightgauge/nightgauge"}

	// Corpus row grok-not-signed-in (internal/terminalkind/testdata/corpus.json):
	// the grok CLI's own stderr when no credentials are present, reaching the
	// classifier verbatim via the CLI carry with no [adapter-auth-failed]
	// marker.
	const authFailureText = "Error: Not signed in. To authenticate without a browser, run: grok login --device-code"
	result := &StageRunResult{ExitCode: 1, ErrorText: authFailureText}

	s.writeStageExitRecord(item, state.StageFeatureDev, runtime, result,
		1, nil, 0, "grok-4", 0, 0, 0, time.Now().Add(-time.Second), root, "", "")

	recs := readExitRecords(t, root)
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	got := recs[0]
	if got.Success {
		t.Errorf("Success = true, want false")
	}
	if got.TerminalKind != TerminalKindAdapterAuthFailed {
		t.Errorf("TerminalKind = %q, want %q", got.TerminalKind, TerminalKindAdapterAuthFailed)
	}
	if got.StderrTail == "" || !strings.Contains(got.StderrTail, authFailureText) {
		t.Errorf("StderrTail = %q, want it to contain %q", got.StderrTail, authFailureText)
	}

	// Parity: the exact classification the history record makes at
	// scheduler.go:6199-6200 for this same input must agree with what this
	// record wrote. No gate ran on this fixture, so gateRan=false and
	// gateTerminalKind="" match what writeStageExitRecord read off the empty
	// runtime snapshot.
	want := ResolveTerminalKind(false, "", false, stageFailureText(nil, result))
	if got.TerminalKind != want {
		t.Errorf("TerminalKind = %q, disagrees with history-record classification %q", got.TerminalKind, want)
	}
}

// TestWriteStageExitRecord_SuccessCarriesNoTerminalKindOrStderrTail guards
// against a healthy stage's stderr (or a CLI carry left over from a prior
// retry attempt) being misread as a failure signal. Success must classify
// nothing.
func TestWriteStageExitRecord_SuccessCarriesNoTerminalKindOrStderrTail(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	root := layouttest.Repo(t)
	runID := testRunID()
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 564, "item-id", runID)
	item := types.BoardItem{Number: 564, Repo: "nightgauge/nightgauge"}
	result := &StageRunResult{ExitCode: 0, ErrorText: ""}

	s.writeStageExitRecord(item, state.StageFeatureDev, runtime, result,
		0, nil, 0, "sonnet-4-5", 0, 0, 0, time.Now().Add(-time.Second), root, "", "")

	recs := readExitRecords(t, root)
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	got := recs[0]
	if !got.Success {
		t.Errorf("Success = false, want true")
	}
	if got.TerminalKind != "" {
		t.Errorf("TerminalKind = %q, want empty on success", got.TerminalKind)
	}
	if got.StderrTail != "" {
		t.Errorf("StderrTail = %q, want empty on success", got.StderrTail)
	}
}

// TestWriteStageExitRecord_IPCStderrTailWinsOverCLICarry pins that when both
// the IPC ring buffer (result.StderrTail) and the CLI carry
// (result.ErrorText) are populated, the richer IPC tail is what's persisted
// — the CLI carry exists only to fill the gap when IPC mode's StderrTail is
// unset, never to overwrite it.
func TestWriteStageExitRecord_IPCStderrTailWinsOverCLICarry(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	root := layouttest.Repo(t)
	runID := testRunID()
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 565, "item-id", runID)
	item := types.BoardItem{Number: 565, Repo: "nightgauge/nightgauge"}
	result := &StageRunResult{
		ExitCode:   1,
		StderrTail: "[skillRunner] richer IPC ring-buffer tail",
		ErrorText:  "terser CLI-carried reason",
	}

	s.writeStageExitRecord(item, state.StageFeatureDev, runtime, result,
		1, errors.New("subagent crashed"), 0, "sonnet-4-5", 0, 0, 0,
		time.Now().Add(-time.Second), root, "", "")

	recs := readExitRecords(t, root)
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	got := recs[0]
	if got.StderrTail != result.StderrTail {
		t.Errorf("StderrTail = %q, want IPC tail %q (CLI carry must not win)", got.StderrTail, result.StderrTail)
	}
}

// TestWriteStageExitRecord_ForwardsKillCeiling pins the #161 pair on the
// Go-scheduler write path, so both dispatch paths produce the same forensic
// shape and `jq 'select(.kill_ceiling=="nx-stall-multiple")'` finds the kill
// regardless of which one ran it.
//
// #161: three stages were killed with signal_source=runaway-progress while
// mid-tool-call, and a complete exit record could not say which ceiling fired.
// Four unrelated limits share that one label, and the one that did fire is
// derived at runtime (`stall warn threshold × 8`) and configured nowhere.
func TestWriteStageExitRecord_ForwardsKillCeiling(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	root := layouttest.Repo(t)
	runID := testRunID()
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 161, "item-id", runID)
	item := types.BoardItem{Number: 161, Repo: "nightgauge/nightgauge"}

	const wantValue = "2400000ms (stall warn threshold 300s (source: static) × NX_RUNAWAY_KILL_MULTIPLE=8)"
	result := &StageRunResult{
		ExitCode:         143,
		Signal:           "SIGTERM",
		SignalSource:     "runaway-progress",
		ElapsedMs:        2_400_654,
		IdleMsAtExit:     376,
		KillCeiling:      "nx-stall-multiple",
		KillCeilingValue: wantValue,
	}

	s.writeStageExitRecord(item, state.StageFeatureValidate, runtime, result,
		143, errors.New("[runaway-progress-exceeded] terminated"), 0, "sonnet-4-5",
		0, 0, 0, time.Now().Add(-time.Second), root, "", "")

	recs := readExitRecords(t, root)
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	got := recs[0]
	if got.KillCeiling != "nx-stall-multiple" {
		t.Errorf("KillCeiling = %q, want %q", got.KillCeiling, "nx-stall-multiple")
	}
	if got.KillCeilingValue != wantValue {
		t.Errorf("KillCeilingValue = %q, want %q", got.KillCeilingValue, wantValue)
	}
	// The record must be self-sufficient: idle at exit shows the stage was
	// mid-tool-call AND the ceiling names what stopped it, so neither has to
	// be inferred from the other.
	if got.IdleMsAtExit != 376 {
		t.Errorf("IdleMsAtExit = %d, want 376", got.IdleMsAtExit)
	}
}

// TestWriteStageExitRecord_ForwardsRecentBash pins the #156 field on the
// Go-scheduler write path.
//
// The scenario is the one from the issue: a validate stage whose last command
// is `true`. With only last_bash_command that is indistinguishable from a
// stage that ran no verification at all — and since stage subprocesses run
// with `--no-session-persistence`, no transcript exists to settle it. The ring
// shows the suite ran first, and shows it failed.
func TestWriteStageExitRecord_ForwardsRecentBash(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	root := layouttest.Repo(t)
	runID := testRunID()
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 156, "item-id", runID)
	item := types.BoardItem{Number: 156, Repo: "nightgauge/nightgauge"}

	failed, ok := 1, 0
	result := &StageRunResult{
		ExitCode:        0,
		LastBashCommand: "true",
		LastBashExit:    &ok,
		RecentBash: []diagnostics.RecentBashEntry{
			{Cmd: "npm run -w packages/nightgauge vitest run", Exit: &failed},
			{Cmd: "true", Exit: &ok},
		},
	}

	s.writeStageExitRecord(item, state.StageFeatureValidate, runtime, result,
		0, nil, 0, "sonnet-4-5", 0, 0, 0, time.Now().Add(-time.Second), root, "", "")

	recs := readExitRecords(t, root)
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	got := recs[0]

	// Additive: the pre-#156 fields are untouched, so existing readers and
	// retro tooling keep working.
	if got.LastBashCommand != "true" {
		t.Errorf("LastBashCommand = %q, want %q", got.LastBashCommand, "true")
	}
	if got.LastBashExit == nil || *got.LastBashExit != 0 {
		t.Errorf("LastBashExit = %v, want 0", got.LastBashExit)
	}
	if len(got.RecentBash) != 2 {
		t.Fatalf("len(RecentBash) = %d, want 2", len(got.RecentBash))
	}
	// The evidence the single slot could not carry.
	if got.RecentBash[0].Cmd != "npm run -w packages/nightgauge vitest run" {
		t.Errorf("RecentBash[0].Cmd = %q", got.RecentBash[0].Cmd)
	}
	if got.RecentBash[0].Exit == nil || *got.RecentBash[0].Exit != 1 {
		t.Errorf("RecentBash[0].Exit = %v, want 1 — per-entry exits are the point",
			got.RecentBash[0].Exit)
	}
	if got.RecentBash[1].Exit == nil || *got.RecentBash[1].Exit != 0 {
		t.Errorf("RecentBash[1].Exit = %v, want 0 (a real zero, not 'unobserved')",
			got.RecentBash[1].Exit)
	}
	if got.RecentBash[len(got.RecentBash)-1].Cmd != got.LastBashCommand {
		t.Errorf("ring tail %q disagrees with LastBashCommand %q",
			got.RecentBash[len(got.RecentBash)-1].Cmd, got.LastBashCommand)
	}
}

// TestWriteStageExitRecord_BoundsRecentBash keeps the daily JSONL bounded even
// if a caller bypasses the TS-side ring. Both write paths call the same helper,
// so a record cannot grow without limit from either direction. (#156)
func TestWriteStageExitRecord_BoundsRecentBash(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	root := layouttest.Repo(t)
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 156, "item-id", testRunID())
	item := types.BoardItem{Number: 156, Repo: "nightgauge/nightgauge"}

	var oversized []diagnostics.RecentBashEntry
	for i := 0; i < diagnostics.RecentBashMaxEntries*5; i++ {
		oversized = append(oversized, diagnostics.RecentBashEntry{Cmd: fmt.Sprintf("cmd-%d", i)})
	}
	newest := oversized[len(oversized)-1].Cmd

	s.writeStageExitRecord(item, state.StageFeatureDev, runtime,
		&StageRunResult{RecentBash: oversized},
		0, nil, 0, "sonnet-4-5", 0, 0, 0, time.Now().Add(-time.Second), root, "", "")

	recs := readExitRecords(t, root)
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	if n := len(recs[0].RecentBash); n != diagnostics.RecentBashMaxEntries {
		t.Errorf("len(RecentBash) = %d, want %d", n, diagnostics.RecentBashMaxEntries)
	}
	// Truncating from the wrong end would keep the stage's startup noise and
	// discard the commands nearest the failure.
	if tail := recs[0].RecentBash[len(recs[0].RecentBash)-1].Cmd; tail != newest {
		t.Errorf("tail = %q, want the newest command %q", tail, newest)
	}
}

// TestWriteStageExitRecord_PreUpdateTSStillWrites verifies that when the TS
// SkillRunner has not yet been updated to populate diagnostic fields (all
// fields zero), Go still writes a valid record carrying just the Go-side
// truth (timestamp, repo, issue, stage, success, exit_code, tokens, elapsed).
func TestWriteStageExitRecord_PreUpdateTSStillWrites(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	root := layouttest.Repo(t)
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 3605, "item-id", testRunID())
	item := types.BoardItem{Number: 3605, Repo: "nightgauge/nightgauge"}

	// result with no TS-side diagnostics populated (mirrors pre-#3605 TS).
	result := &StageRunResult{ExitCode: 0, InputTokens: 500, OutputTokens: 100}
	s.writeStageExitRecord(item, state.StageIssuePickup, runtime, result,
		0, nil, 0, "sonnet-4-5", 500, 100, 0,
		time.Now().Add(-100*time.Millisecond), root, "", "")

	recs := readExitRecords(t, root)
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	got := recs[0]
	if got.Signal != "" || got.SignalSource != "" || got.StderrTail != "" {
		t.Errorf("expected empty TS-forwarded fields, got Signal=%q SignalSource=%q StderrTail=%q",
			got.Signal, got.SignalSource, got.StderrTail)
	}
	if !got.Success {
		t.Errorf("Success = false, want true")
	}
	if got.Tokens.Input != 500 || got.Tokens.Output != 100 {
		t.Errorf("Tokens = %+v", got.Tokens)
	}
}

// TestWriteStageExitRecord_GateNoOpSnapshot verifies the forensic gate snapshot
// (Issue #3863): when a terminal stage's post-condition gate recorded KindNoOp
// (skill exited cleanly but produced no state change — e.g. pr-merge that never
// merged), the daily exit record carries gate_kind="no_op" + the gate reason so
// retros can `jq` cancelled-at-gate exits straight from the file. The latest
// gate result for the stage is the one recorded.
func TestWriteStageExitRecord_GateNoOpSnapshot(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	root := layouttest.Repo(t)
	runID := testRunID()
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 3863, "item-id", runID)
	item := types.BoardItem{Number: 3863, Repo: "nightgauge/nightgauge"}

	// Mirror the scheduler: the gate result is appended to the runtime before
	// the exit record is written. KindNoOp == pr-merge said success but the PR
	// never merged / pr_number is null.
	runtime.AppendStageGateResult(state.StagePRMerge, state.StageGateResult{
		GateName: "pr-merge",
		Passed:   false,
		Reason:   "pr context missing pr_number",
		Kind:     "no_op",
	})

	// The gate failing flips the stage to a failure exit (exitCode=2, err set) —
	// this is the post-#3835 reality: a no-op gate is NOT recorded as success.
	s.writeStageExitRecord(item, state.StagePRMerge, runtime,
		&StageRunResult{ExitCode: 2}, 2, fmt.Errorf("stage gate failed: pr context missing pr_number"),
		0, "sonnet-4-5", 0, 0, 0, time.Now().Add(-time.Second), root, "", "")

	recs := readExitRecords(t, root)
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	got := recs[0]
	if got.Success {
		t.Errorf("Success = true, want false (no-op gate is not success)")
	}
	if got.GateKind != "no_op" {
		t.Errorf("GateKind = %q, want %q", got.GateKind, "no_op")
	}
	if got.GateReason != "pr context missing pr_number" {
		t.Errorf("GateReason = %q", got.GateReason)
	}
}

// TestWriteStageExitRecord_PrematureTurnEndClassified verifies the #74 chain
// at the exit-record layer: the scheduler's `premature turn end:` stamp (set
// when a stage exits 0 but its gate reports KindNoOp) classifies into
// terminal_kind="premature_turn_end", with the no-op gate snapshot alongside
// so retros can jq the ended-on-a-promise exits straight from the file.
func TestWriteStageExitRecord_PrematureTurnEndClassified(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	root := layouttest.Repo(t)
	runID := testRunID()
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 74, "item-id", runID)
	item := types.BoardItem{Number: 74, Repo: "nightgauge/nightgauge"}

	runtime.AppendStageGateResult(state.StageFeaturePlanning, state.StageGateResult{
		GateName: "feature-planning",
		Passed:   false,
		Reason:   "planning context file missing",
		Kind:     "no_op",
	})

	s.writeStageExitRecord(item, state.StageFeaturePlanning, runtime,
		&StageRunResult{ExitCode: 2}, 2,
		fmt.Errorf("premature turn end: stage exited 0 with no state change (gate no-op): planning context file missing"),
		0, "sonnet-4-5", 0, 0, 0, time.Now().Add(-time.Second), root, "", "")

	recs := readExitRecords(t, root)
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	got := recs[0]
	if got.Success {
		t.Errorf("Success = true, want false")
	}
	if got.TerminalKind != TerminalKindPrematureTurnEnd {
		t.Errorf("TerminalKind = %q, want %q", got.TerminalKind, TerminalKindPrematureTurnEnd)
	}
	if got.GateKind != "no_op" {
		t.Errorf("GateKind = %q, want %q", got.GateKind, "no_op")
	}
}

// TestWriteStageExitRecord_GatePassedSnapshot verifies a passing gate records
// gate_kind="ok", and that when multiple gate results exist for a stage the
// latest one wins (the reconcile path can append a second result).
func TestWriteStageExitRecord_GatePassedSnapshot(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	root := layouttest.Repo(t)
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 3863, "item-id", testRunID())
	item := types.BoardItem{Number: 3863, Repo: "nightgauge/nightgauge"}

	// First a no_op, then a reconcile that passed — latest must win.
	runtime.AppendStageGateResult(state.StagePRMerge, state.StageGateResult{
		GateName: "pr-merge", Passed: false, Reason: "pr still OPEN", Kind: "no_op",
	})
	runtime.AppendStageGateResult(state.StagePRMerge, state.StageGateResult{
		GateName: "pr-merge", Passed: true, Reason: "PR #876 merged", Kind: "ok",
	})

	s.writeStageExitRecord(item, state.StagePRMerge, runtime,
		&StageRunResult{ExitCode: 0}, 0, nil, 0, "sonnet-4-5",
		0, 0, 0, time.Now().Add(-time.Second), root, "MERGED", "")

	recs := readExitRecords(t, root)
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	got := recs[0]
	if got.GateKind != "ok" {
		t.Errorf("GateKind = %q, want %q (latest gate result wins)", got.GateKind, "ok")
	}
	if got.GateReason != "PR #876 merged" {
		t.Errorf("GateReason = %q", got.GateReason)
	}
}

// TestWriteStageExitRecord_NoGateNamesWhyAndLeavesKindEmpty confirms that a
// stage with no recorded gate result keeps gate_kind empty (no verdict was
// given) but still says why in gate_reason (#1919).
func TestWriteStageExitRecord_NoGateNamesWhyAndLeavesKindEmpty(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	root := layouttest.Repo(t)
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 3863, "item-id", testRunID())
	item := types.BoardItem{Number: 3863, Repo: "nightgauge/nightgauge"}

	s.writeStageExitRecord(item, state.StageFeatureDev, runtime,
		&StageRunResult{ExitCode: 0}, 0, nil, 0, "sonnet-4-5",
		0, 0, 0, time.Now().Add(-time.Second), root, "", "")

	recs := readExitRecords(t, root)
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	if recs[0].GateKind != "" {
		t.Errorf("GateKind = %q, want empty: no gate ran", recs[0].GateKind)
	}
	if want := "gate not run: no post-condition gate result was recorded for this stage"; recs[0].GateReason != want {
		t.Errorf("GateReason = %q, want %q", recs[0].GateReason, want)
	}
}

// TestWriteStageExitRecord_EmptyWorkspaceRootIsNoop confirms that the writer
// silently skips when the scheduler has no workspace root configured (test
// harness convention). This prevents tests that don't care about diagnostics
// from accidentally scribbling into CWD.
func TestWriteStageExitRecord_EmptyWorkspaceRootIsNoop(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	runtime := state.NewRuntimeState("repo", 1, "id", testRunID())
	item := types.BoardItem{Number: 1, Repo: "repo"}
	// Should not panic, should not error, should not write.
	s.writeStageExitRecord(item, state.StageFeatureDev, runtime,
		&StageRunResult{ExitCode: 0}, 0, nil, 0, "sonnet-4-5",
		0, 0, 0, time.Now(), "", "", "")
}

// TestSnapshotConcurrentPipelines_ExcludesSelf asserts that a stage exit
// record's concurrent_pipelines_at_exit lists every other active stage in
// the scheduler (the cross-pipeline forensic signal) and never the caller
// itself.
func TestSnapshotConcurrentPipelines_ExcludesSelf(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	// Seed two siblings + self.
	_, c1 := context.WithCancel(context.Background())
	_, c2 := context.WithCancel(context.Background())
	_, c3 := context.WithCancel(context.Background())
	s.registerActiveStage(testStageRunID(3591), "nightgauge/nightgauge", 3591,
		func(error) { c1() })
	s.registerActiveStage(testStageRunID(3604), "nightgauge/nightgauge", 3604,
		func(error) { c2() })
	s.registerActiveStage(testStageRunID(3605), "nightgauge/nightgauge", 3605,
		func(error) { c3() })

	got := s.snapshotConcurrentPipelines("nightgauge/nightgauge", 3605)
	if len(got) != 2 {
		t.Fatalf("expected 2 siblings, got %d (%v)", len(got), got)
	}
	for _, key := range got {
		if !strings.HasPrefix(key, "nightgauge/nightgauge#") {
			t.Errorf("sibling key %q does not name its repository", key)
		}
		if key == fmt.Sprintf("nightgauge/nightgauge#%d", 3605) {
			t.Errorf("self leaked into sibling list: %q", key)
		}
	}
}

// TestSnapshotConcurrentPipelines_SameNumberInAnotherRepo pins #2415: a run of
// the caller's number in another repository is a sibling, not the caller, and
// the fallback snapshot names it by repository.
func TestSnapshotConcurrentPipelines_SameNumberInAnotherRepo(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	_, c1 := context.WithCancel(context.Background())
	_, c2 := context.WithCancel(context.Background())
	s.registerActiveStage("run-app", "example-org/app", 21, func(error) { c1() })
	s.registerActiveStage("run-platform", "example-org/platform", 21, func(error) { c2() })

	got := s.snapshotConcurrentPipelines("example-org/app", 21)
	if len(got) != 1 || got[0] != "example-org/platform#21" {
		t.Fatalf("siblings = %v, want [example-org/platform#21]", got)
	}
}

// TestSnapshotConcurrentPipelines_EmptyWhenAlone returns nil (not []string{})
// when the caller is the only active pipeline. nil flows through `omitempty`
// on the JSON tag so healthy single-pipeline runs don't carry a useless
// empty array.
func TestSnapshotConcurrentPipelines_EmptyWhenAlone(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	_, c1 := context.WithCancel(context.Background())
	s.registerActiveStage(testStageRunID(3605), "repo", 3605, func(error) { c1() })

	got := s.snapshotConcurrentPipelines("repo", 3605)
	if got != nil {
		t.Fatalf("expected nil, got %v", got)
	}
}

// TestRateLimitRemainingAtExit_NoClientReturnsSentinel verifies the
// -1 sentinel for "tracker unavailable" when the scheduler runs without a
// configured github client. Production code distinguishes -1 from 0
// (genuinely empty bucket) via this sentinel — see #3368 retro.
func TestRateLimitRemainingAtExit_NoClientReturnsSentinel(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	if got := s.rateLimitRemainingAtExit(); got != -1 {
		t.Errorf("rateLimitRemainingAtExit = %d, want -1 (no tracker)", got)
	}
}

// TestWriteStageExitRecord_DailyPathHasOwnerSlashName confirms the on-disk
// path stays `<pipeline state dir>/exit-records/YYYY-MM-DD.jsonl` —
// any rename of this path would break the `exit-records tail` CLI reader.
func TestWriteStageExitRecord_DailyPathHasOwnerSlashName(t *testing.T) {
	t.Parallel()

	root := layouttest.Repo(t)
	s := newSchedulerForDeterministicTest()
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 1, "id", testRunID())
	item := types.BoardItem{Number: 1, Repo: "nightgauge/nightgauge"}

	s.writeStageExitRecord(item, state.StageIssuePickup, runtime,
		&StageRunResult{ExitCode: 0}, 0, nil, 0, "sonnet-4-5",
		0, 0, 0, time.Now(), root, "", "")

	expected := filepath.Join(layouttest.PipelineDir(t, root), "exit-records")
	entries, err := os.ReadDir(expected)
	if err != nil {
		t.Fatalf("read dir %s: %v", expected, err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 file in %s, got %d", expected, len(entries))
	}
	name := entries[0].Name()
	if !strings.HasSuffix(name, ".jsonl") {
		t.Errorf("daily filename %q missing .jsonl suffix", name)
	}
	if len(name) != len("YYYY-MM-DD.jsonl") {
		t.Errorf("daily filename %q does not match YYYY-MM-DD.jsonl shape", name)
	}
}

// #330 AC2. A stage that stashes and is then killed never runs its `git stash
// pop` — no trap or defer survives a SIGKILL — so the reclaim itself cannot be
// made reliable. What CAN be guaranteed is that the leak is not silent: the
// exit record is written on every terminal path, including the ones with no
// code of their own left to run, so it is where a stranded stash has to appear.
func TestWriteStageExitRecord_NamesUnreclaimedPipelineStashes(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	root := t.TempDir()
	gittest.Run(t, root, "init", "-b", "main")
	gittest.Run(t, root, "config", "user.email", "test@test")
	gittest.Run(t, root, "config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", ".")
	gittest.Run(t, root, "commit", "-m", "initial")

	// The stage stashes to measure against a clean tree…
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("stage work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "stash", "push", "-m", reclaim.StashName(reclaim.StashBaseline, 692, "feature-validate"))
	// …an unrelated stash of the operator's…
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("my own wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "stash", "push", "-m", "wip before the refactor")
	// …and a CONCURRENT run's pipeline stash. This one is the discriminating
	// case: it carries the marker, so any filter weaker than "this issue"
	// attributes another run's leak to this stage's exit record.
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("another run\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "stash", "push", "-m", reclaim.StashName(reclaim.StashBaseline, 701, "feature-dev"))

	runtime := state.NewRuntimeState("nightgauge/nightgauge", 692, "item-id", testRunID())
	item := types.BoardItem{Number: 692, Repo: "nightgauge/nightgauge"}
	s.writeStageExitRecord(item, state.StageFeatureValidate, runtime,
		&StageRunResult{ExitCode: 137, Signal: "SIGKILL"},
		137, errors.New("stage killed"), 0, "sonnet-4-5", 0, 0, 0,
		time.Now().Add(-time.Second), root, "", "")

	recs := readExitRecords(t, root)
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	got := recs[0].UnreclaimedStashes
	if len(got) != 1 {
		t.Fatalf("UnreclaimedStashes = %v, want exactly this issue's stash", got)
	}
	if !strings.Contains(got[0], "#692") || !strings.Contains(got[0], "feature-validate") {
		t.Errorf("the record does not identify the leaked stash: %q", got[0])
	}
	for _, s := range got {
		if strings.Contains(s, "refactor") {
			t.Errorf("an operator's stash was attributed to the stage: %q", s)
		}
		if strings.Contains(s, "#701") {
			t.Errorf("a concurrent run's stash was attributed to this stage: %q", s)
		}
	}
}

// A stage that leaked nothing must produce no field at all — a record that
// always carries the key trains readers to ignore it.
func TestWriteStageExitRecord_OmitsStashFieldWhenNothingLeaked(t *testing.T) {
	t.Parallel()

	s := newSchedulerForDeterministicTest()
	root := layouttest.Repo(t)
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 693, "item-id", testRunID())
	item := types.BoardItem{Number: 693, Repo: "nightgauge/nightgauge"}

	s.writeStageExitRecord(item, state.StageFeatureDev, runtime, &StageRunResult{},
		0, nil, 0, "sonnet-4-5", 0, 0, 0, time.Now(), root, "", "")

	recs := readExitRecords(t, root)
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	if len(recs[0].UnreclaimedStashes) != 0 {
		t.Errorf("UnreclaimedStashes = %v, want empty", recs[0].UnreclaimedStashes)
	}
	raw, err := os.ReadFile(diagnostics.DailyFilePath(root, time.Now()))
	if err != nil {
		t.Fatalf("read daily file: %v", err)
	}
	if strings.Contains(string(raw), "unreclaimed_stashes") {
		t.Errorf("the key is present on a clean exit: %s", raw)
	}
}

// A genuine host-sleep booking (#3158) carries the structured verdict through
// to the exit record as host_slept, while a stage error that merely echoes
// the "[host-slept]" marker keeps the kind of the rest of its text.
//
// Serial: swaps package var measureHostSleep.
func TestWriteStageExitRecord_HostSleptFromStructuredVerdict(t *testing.T) {
	prev := measureHostSleep
	t.Cleanup(func() { measureHostSleep = prev })
	measureHostSleep = func(time.Time, time.Time) time.Duration { return 900 * time.Second }

	for _, tc := range []struct {
		name    string
		genuine bool
		want    string
	}{
		{"genuine", true, TerminalKindHostSlept},
		{"spoofed", false, ClassifyTerminalKind(modelUnavailableSpoofText)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSchedulerForDeterministicTest()
			root := layouttest.Repo(t)
			runtime := state.NewRuntimeState("nightgauge/nightgauge", 3158, "item-id", testRunID())
			item := types.BoardItem{Number: 3158, Repo: "nightgauge/nightgauge"}
			if tc.genuine {
				if !s.bookHostSleptStage(3158, state.StageFeatureDev, runtime, time.Now(),
					TerminalKindValidationError, "stage gate failed") {
					t.Fatal("did not book host_slept")
				}
			} else {
				runtime.SetStageError(state.StageFeatureDev, HostSleptMarker+" "+modelUnavailableSpoofText)
			}
			s.writeStageExitRecord(item, state.StageFeatureDev, runtime, &StageRunResult{ExitCode: 1},
				1, nil, 0, "m", 0, 0, 0, time.Now().Add(-time.Second), root, "", "")
			recs := readExitRecords(t, root)
			if len(recs) != 1 {
				t.Fatalf("expected 1 record, got %d", len(recs))
			}
			if recs[0].TerminalKind != tc.want {
				t.Errorf("TerminalKind = %q, want %q", recs[0].TerminalKind, tc.want)
			}
		})
	}
}

// #3487: the settlement's typed error classifies the exit over the gate and
// the text; the same text as a plain error does not.
func TestWriteStageExitRecord_PartialNoOpSettlement(t *testing.T) {
	t.Parallel()

	const detail = "[not-pipeline-actionable] pr-create: branch level with main; unmet: handles [merge-conflict]"
	for name, tc := range map[string]struct {
		err  error
		skip bool
	}{
		"settlement": {partialNoOpSettlementError{detail: detail}, true},
		"same text":  {errors.New(detail), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSchedulerForDeterministicTest()
			root := layouttest.Repo(t)
			rt := state.NewRuntimeState("nightgauge/nightgauge", 3487, "item-id", testRunID())
			rt.BeginStage(state.StagePRCreate)
			rt.AppendStageGateResult(state.StagePRCreate, state.StageGateResult{Kind: "fail", Reason: "no PR", TerminalKind: TerminalKindPrematureTurnEnd})
			s.writeStageExitRecord(types.BoardItem{Number: 3487, Repo: "nightgauge/nightgauge"}, state.StagePRCreate, rt,
				&StageRunResult{ExitCode: 1}, 1, tc.err, 0, "", 0, 0, 0, time.Now(), root, "", "")
			recs := readExitRecords(t, root)
			if len(recs) != 1 || recs[0].Success || recs[0].IsSkip() != tc.skip {
				t.Fatalf("records = %+v, want skip=%v", recs, tc.skip)
			}
			if tc.skip && (recs[0].GateKind != diagnostics.GateKindPartialNoOp ||
				recs[0].TerminalKind != TerminalKindNotPipelineActionable || recs[0].GateReason != detail) {
				t.Errorf("record = %+v", recs[0])
			}
		})
	}
}
