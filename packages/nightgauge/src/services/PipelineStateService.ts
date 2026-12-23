/**
 * PipelineStateService — Go-backed state relay.
 *
 * Pipeline state is owned by the Go binary. This module provides:
 * 1. Type exports consumed by UI components and commands
 * 2. A thin relay class that routes lifecycle calls to Go IPC
 *    and fires VS Code events from Go IPC notifications
 *
 * State is updated ONLY from Go IPC events (pipeline.stateChanged).
 * Lifecycle methods (startStage, failStage, etc.) notify Go via IPC;
 * Go emits pipeline.stateChanged, which updates _lastState here.
 *
 * @see Issue #1899 — Consolidate pipeline state into Go
 */

import * as vscode from "vscode";
import { isRunIdentity } from "@nightgauge/sdk";
import { IpcClient } from "./IpcClient";
import {
  type NotifyCompleteParams,
  type NotifyPhaseTransitionParams,
  type NotifyStageProgressParams,
  type NotifyStageTransitionParams,
  type SetPausedParams,
} from "./ipcNotifyParams";
import { handleIpcRejection, type RejectionLogger } from "./ipcRejection";
import type { PrivateConfirmation } from "./RunVisibility";
import { currentAttemptWasRewound } from "../utils/rewoundAttempt";

// ---------------------------------------------------------------------------
// Stage label mapping for display
// ---------------------------------------------------------------------------

const STAGE_LABELS: Record<string, string> = {
  "pipeline-start": "Pipeline Start",
  "issue-pickup": "Issue Pickup",
  "feature-planning": "Feature Planning",
  "feature-dev": "Feature Development",
  "feature-validate": "Feature Validation",
  "pr-create": "PR Creation",
  "pr-merge": "PR Merge",
  "pipeline-finish": "Pipeline Finish",
};

/**
 * Canonical pipeline stage order. Used both for `current_stage_position`
 * tracking and the `stage.start` reconciliation safeguard (#3244) that marks
 * any prior stage stuck at "running" as "complete". Mirrors
 * `PIPELINE_STAGE_ORDER` from the SDK; kept local here to avoid a runtime
 * import dependency from the IPC relay.
 */
const PIPELINE_STAGE_ORDER: readonly string[] = [
  "pipeline-start",
  "issue-pickup",
  "feature-planning",
  "feature-dev",
  "feature-validate",
  "pr-create",
  "pr-merge",
  "pipeline-finish",
] as const;

// ---------------------------------------------------------------------------
// Types — preserved for backward compatibility
// ---------------------------------------------------------------------------

export type PipelineStageStatus =
  "pending" | "running" | "complete" | "failed" | "skipped" | "deferred";

export type PipelineOutcomeType =
  | "success"
  | "failure"
  | "partial"
  | "cancelled"
  | "productive"
  | "verify-and-close"
  | "already-resolved"
  | "budget-ceiling"
  // Stage was budget-killed (typically pr-merge) but the PR actually merged
  // out-of-band, so the work shipped. The pipeline reports success and the
  // queue is NOT cleared. See #3108.
  | "shipped-but-overbudget"
  // The pipeline skill(s) exited 0 but the post-condition gate detected
  // nothing actually happened (missing context file, branch not created,
  // PR still OPEN, etc.). Distinct from `failure` because the skill
  // didn't error — it just didn't do the work. The outcome classifier
  // emits this when ANY stage's gate failed with kind=no_op. See #3267.
  | "skill-no-op"
  // The run ended with the PR unmerged because of a repo-config blocker
  // (branch protection / required-check config mismatch) that no retry can
  // clear — a human must change repo config. Distinct from `failure` so
  // outcome telemetry and the learning loop see the recurrence, and so the
  // run can never present as complete (#190).
  | "blocked"
  // The issue was dispatched but its native `blockedBy` dependencies are
  // still open, so pickup DEFERRED before spending any tokens (#189/#305).
  // This is NOT a failure — nothing crashed, no work was attempted — so it
  // must never be booked as `failure`/subagent_crash. The issue stays
  // eligible; the Go blocker-close requeue re-dispatches it once the blocker
  // closes.
  | "deferred"
  // A partial-delivery re-run booked a no-op (#3487): nothing was left to
  // build and the issue waits for a human. NOT a failure, and not
  // `skill-no-op`, where a skill claimed work it did not do.
  | "no-op";

export type StageExecutionMode = "headless" | "interactive" | "automatic" | "manual";

export interface StagePhase {
  name: string;
  index: number;
  total: number;
  /**
   * `skipped` means the stage DECIDED not to run this phase. `unreported`
   * (#1246) means the stage ended having never said anything about it — the
   * end-of-stage back-fill. They were one value until a feature-dev that
   * demonstrably ran Testing and Write Dev Context reported both as skipped.
   */
  status?:
    | "pending"
    | "running"
    | "complete"
    // #1924. The run was observed at a LATER phase, so ordering proves it moved
    // beyond this one, but it was never seen to run. Between `complete`
    // (observed) and `unreported` (no ordering claim at all).
    | "passed"
    | "failed"
    | "skipped"
    | "unreported"
    // Go's sixth (#1009): started, and the stage finished without it settling.
    | "abandoned"
    // #1850. `superseded`: this ATTEMPT was displaced, not judged — the
    // deterministic runner punted and the LLM path is about to run the phase.
    // `degraded`: it did not succeed, on a stage that exited 0 on purpose.
    // Both split out of `failed`, which was painting a red ✗ on green runs.
    | "superseded"
    | "degraded";
  started_at?: string;
  completed_at?: string;
  /**
   * Why the phase failed. `status: "failed"` was declarable before #1026 and
   * unreachable — failPhase had an empty body — so nothing ever carried a
   * reason either.
   */
  error?: string;
  /**
   * Why the phase was skipped. Only ever set for `status: "skipped"` — a
   * deterministic path records WHY it did not perform a registry phase
   * (#1534), which is the difference between "the pickup path has no LLM and
   * therefore no self-assessment" and an unexplained gap.
   */
  reason?: string;
}

export interface PTCMetrics {
  toolCallCount: number;
  successCount: number;
  failureCount: number;
}

export interface BacktrackRecord {
  stage: string;
  reason: string;
  timestamp: string;
  from_stage: string;
  to_stage: string;
  signal_type: string;
  rationale: string;
  attempt_number: number;
}

/** Signal Go records on a pr-merge conflict rewind (#2841). */
export const CONFLICT_RESOLUTION_SIGNAL = "CONFLICT_RESOLUTION_NEEDED";
/** Signal Go records on a merge-group code-failure rewind (#3339). */
export const MERGE_QUEUE_CODE_FAILURE_SIGNAL = "MERGE_QUEUE_CODE_FAILURE";

/**
 * True for a rewind that the ordinary backtrack bound and oscillation guard
 * count. Conflict and queue-code rewinds carry their own bounds (#2841,
 * #3339) and are left out, as they are in an uninterrupted run (#2845).
 */
export function isOrdinaryBacktrack(bt: { signal_type?: string }): boolean {
  return (
    bt.signal_type !== CONFLICT_RESOLUTION_SIGNAL &&
    bt.signal_type !== MERGE_QUEUE_CODE_FAILURE_SIGNAL
  );
}

/** Derive the resumable rewind counters from a backtrack history (#2845). */
export function countBacktracks(backtracks: ReadonlyArray<{ signal_type?: string }>): {
  backtrackCount: number;
  conflictRedispatchCount: number;
} {
  let backtrackCount = 0;
  let conflictRedispatchCount = 0;
  for (const bt of backtracks) {
    if (bt.signal_type === CONFLICT_RESOLUTION_SIGNAL) conflictRedispatchCount++;
    else if (isOrdinaryBacktrack(bt)) backtrackCount++;
  }
  return { backtrackCount, conflictRedispatchCount };
}

export interface ModelEscalationRecord {
  stage: string;
  fromModel: string;
  toModel: string;
  reason: string;
}

/** Event payload emitted when a tool call is recorded during pipeline execution. */
export interface ToolCallRecordedEvent {
  tool: string;
  /** Stage the call ran in, when known (#1897). */
  stage?: string;
  target: string;
  timestamp: Date;
  durationMs?: number;
  args?: Record<string, unknown>;
  result?: string;
  error?: string;
}

// `ModelStageSelection` and `ExtendedStageState.model_selection` used to sit
// here, the in-memory fourth copy of the selection vocabulary. Their only
// writer, `setStageModelSelection`, was an empty stub, so every reader took its
// undefined branch on every run; deleted with #465. Per-stage model attribution
// travels to the Go recorder as `StageAttribution` on `completeStage` (#268)
// and is read back from the history record's
// `HistoryStageDetailSchema.model_selection`. The live IN-MEMORY source is
// `PipelineState.tokens.per_stage[stage].model`, stamped from the runtime
// snapshot. Do not add a TS-side stage-state model writer back here.

/**
 * Per-stage served-model + adapter attribution threaded into completeStage
 * (#268). Both optional: `model` is the model that actually served the stage
 * (skillRunner servedModel, falling back to the requested modelDecision.model);
 * `adapter` is the executing adapter (claude | codex | gemini | …). Forwarded to
 * the Go notify handler, which records them so BuildV2Record attributes the
 * V2 record's per-stage ModelSelection and token Adapter — the source data for
 * the dashboard's by-model cost breakdown and Adapter Mix donut.
 */
export interface StageAttribution {
  model?: string;
  adapter?: string;
  /**
   * The executor's raw served envelope (#888), passed through WITHOUT the
   * `?? modelDecision.model` fallback that `model` above applies. Undefined
   * means the executor reported nothing, and that must survive to Go: the
   * whole value of the served_* fields is telling "unreported" apart from
   * "reported X".
   */
  servedModel?: string;
  servedEffort?: string;
  servedThinking?: string;
  /** The Nightgauge plugin version the stage's system/init reported (#2723). */
  pluginVersion?: string;
}

export type ExtendedStageState = {
  status: PipelineStageStatus;
  startTime?: number;
  endTime?: number;
  error?: string;
  executionMode?: StageExecutionMode;
  phase?: StagePhase;
  ptcMetrics?: PTCMetrics;
  started_at?: string;
  duration_ms?: number;
  phases?: StagePhase[];
  current_phase?: string;
  total_phases?: number;
  /** Performance mode active at this stage's start (Issue #3215). */
  performance_mode?: "efficiency" | "elevated" | "maximum" | "frontier";
  auto_retry_count?: number;
  auto_retry_reasons?: string[];
  is_retrying?: boolean;
  next_retry_at?: string;
  completed_at?: string;
};

export interface TokenUsageUpdate {
  inputTokens: number;
  outputTokens: number;
  stage?: string;
  cacheReadTokens?: number;
  cacheCreationTokens?: number;
  cacheCreation5mTokens?: number;
  cacheCreation1hTokens?: number;
  costUsd?: number;
  /** Issue number for per-slot token routing (Issue #2815) */
  issueNumber?: number;
  /**
   * How `costUsd` was resolved (Issue #3228). Forwarded from
   * `TokenAccumulator.getTotal()` when the accumulator knows the active
   * adapter+model. Carried through `updateTokens` so per-stage records
   * can attribute billed cost vs. rate-card-computed cost.
   */
  costSource?: "native" | "computed" | "unknown";
  /**
   * Context-window telemetry (#1668). Not deltas: `peakStepInputTokens` is
   * the largest prompt one model step sent, kept as a max per stage, never
   * summed; the window and compaction count are latest-wins.
   */
  peakStepInputTokens?: number;
  contextWindowTokens?: number;
  compactionCount?: number;
}

export interface PipelineStageTokens {
  input: number;
  output: number;
  cost_usd?: number;
  cache_read?: number;
  cache_creation?: number;
  cache_creation_5m?: number;
  cache_creation_1h?: number;
  model?: string;
  /**
   * Resolution step that produced `cost_usd` (Issue #3228).
   *
   * `'native'`   — vendor-emitted cost (Claude `total_cost_usd`).
   * `'computed'` — derived from the rate-card pricing table.
   * `'unknown'`  — adapter+model has no pricing entry.
   *
   * Absent on records emitted before #3228; pre-#3228 readers normalize
   * undefined to `'native'` only when `cost_usd > 0`.
   */
  cost_source?: "native" | "computed" | "unknown";
  /** Largest single-step prompt (#1668): a max over steps, never a sum. */
  peak_step_input_tokens?: number;
  /** The context window the stage ran with (#1668). */
  context_window_tokens?: number;
  /** Compaction events the stage's run dir recorded (#1668). */
  compaction_count?: number;
}

export interface PipelineIssueTokens {
  input: number;
  output: number;
  cache_read: number;
  cache_creation: number;
  cost_usd: number;
}

export interface PipelineStateTokens {
  input: number;
  output: number;
  cacheRead?: number;
  cacheCreation?: number;
  cost_usd?: number;
  /**
   * INVARIANT: `total_input` is the COMBINED input denominator — raw
   * (non-cached) input tokens PLUS `total_cache_read` — matching the Go
   * scheduler convention (CompleteStageWithCost). It is never an alias of
   * `input` alone. Consumers (e.g. DiscordService's cache-hit-rate display)
   * divide `total_cache_read / total_input` and rely on this being the
   * "billed-as-input without caching" total, not just the live input
   * accumulator. Violating this invariant renders hit rates >100%. See #193.
   */
  total_input?: number;
  total_output?: number;
  total_cache_read?: number;
  total_cache_creation?: number;
  estimated_cost_usd?: number;
  per_stage?: Record<string, PipelineStageTokens>;
  /** Cumulative issue-level totals across all completed stages. Never reset mid-stage. */
  per_issue?: PipelineIssueTokens;
}

interface BookedStageUsage {
  input: number;
  output: number;
  cacheRead: number;
  cacheCreation: number;
  cacheCreation5m: number;
  cacheCreation1h: number;
  costUsd: number;
}

/** Go `StageGateResult` (internal/state/history.go). */
export interface StageGateResultRecord {
  gate_name: string;
  passed: boolean;
  reason: string;
  timestamp: string;
}

/** Go `RecoveryAttempt` (internal/state/history.go). */
export interface StageRecoveryAttemptRecord {
  action: string;
  recovered: boolean;
  reason?: string;
  at: string;
}

export interface PipelineState {
  issue_number: number;
  title: string;
  branch: string;
  base_branch?: string;
  stages: Record<string, ExtendedStageState>;
  started_at: string;
  updated_at?: string;
  paused?: boolean;
  target_branch?: string;
  adapter?: string;
  model?: string;
  labels?: string[];
  backtracks?: BacktrackRecord[];
  backtrack_count?: number;
  /**
   * Conflict rewinds (pr-merge → feature-dev, `CONFLICT_RESOLUTION_NEEDED`)
   * this run has made, derived from Go's backtrack history so a resumed run
   * keeps its `max_dev_redispatch` budget (#2845).
   */
  conflict_redispatch_count?: number;
  modelEscalations?: ModelEscalationRecord[];
  model_escalations?: ModelEscalationRecord[];
  tokens?: PipelineStateTokens;
  execution_mode?: StageExecutionMode;
  outcome_type?: PipelineOutcomeType;
  retry_count?: number;
  /** Currently active pipeline stage name */
  current_stage?: string;
  /** 0-based position of the current stage in STAGE_ORDER */
  current_stage_position?: number;
  /** Human-readable label for the current stage (e.g., "Feature Development") */
  current_stage_label?: string;
  escalation_history?: Array<{
    stage: string;
    fromModel: string;
    toModel: string;
    reason: string;
    at?: string;
  }>;
  ralph_iterations?: Record<string, number>;
  /** Post-condition gate outcomes per stage, from Go `stageGateResults` (#1897). */
  stage_gate_results?: Record<string, StageGateResultRecord[]>;
  /** Structured host-sleep verdict per stage, from Go `stageHostSlept` (#3273). */
  stage_host_slept?: Record<string, boolean>;
  /** FailureRecovery outcomes per stage, from Go `stageRecoveryAttempts` (#1897). */
  stage_recovery_attempts?: Record<string, StageRecoveryAttemptRecord[]>;
  gate_results?: Array<{
    gate_name: string;
    result: string;
    duration_ms?: number;
    error_summary?: string;
  }>;
  pr_url?: string;
  /** Enrichment metadata for Discord/UI — set by HeadlessOrchestrator */
  pipeline_meta?: PipelineMeta;
  /** Proactive model escalations applied before stages run (Issue #1394) */
  proactive_escalations?: import("../schemas/pipelineState").ProactiveEscalationRecord[];
}

/** Enrichment metadata that flows to Discord embeds and UI consumers */
export interface PipelineMeta {
  /** Issue complexity label (XS/S/M/L/XL) */
  complexity?: string;
  /** Total planned file count from planning stage */
  file_count?: number;
  /** Parent epic number (if sub-issue) */
  epic_number?: number;
  /** Total sub-issues in the parent epic */
  epic_total?: number;
  /** Position of this sub-issue within the epic (1-indexed) */
  epic_position?: number;
  /** Pre-flight budget estimate in USD */
  budget_estimate_usd?: number;
  /** Budget ceiling in USD */
  budget_ceiling_usd?: number;
  /** When the estimator's inputs were pinned (#198 — auditability) */
  budget_estimate_captured_at?: string;
  /**
   * Which source produced `budget_estimate_usd`: `static` | `historical-p75` |
   * `stage-model` | `unpriced`. Without it a reader cannot tell a calibrated
   * estimate from an uncalibrated one, which is how a median 3.9x
   * under-estimate survived unnoticed (#1213).
   *
   * Replaces `budget_estimate_mode`, which held the PERFORMANCE mode —
   * duplicating the adjacent `performance_mode`, with no reader anywhere.
   * Renamed rather than reused: a field that silently changes meaning across
   * records is worse than a new one.
   */
  budget_estimate_source?: string;
  /** The registry provider the estimate was priced against (#1213). */
  budget_estimate_provider?: string;
  /** Routing decision (standard/trivial/fast-track) */
  route?: string;
  /** Stages skipped by routing */
  skip_stages?: string[];
  /** Primary model used */
  model?: string;
  /** PR number once created */
  pr_number?: number;
  /** Pipeline health score (0-100) on completion */
  health_score?: number;
  /** True when supercharge mode (Opus + max effort) was active for this run.
   * @deprecated Issue #3009 — prefer `performance_mode`. Retained additively
   * for one release so dashboards and external consumers keep working. */
  is_supercharge?: boolean;
  /** Model name when supercharge is active (e.g. "opus")
   * @deprecated Issue #3009 — prefer `performance_mode`. */
  supercharge_model?: string;
  /** Active performance mode (`efficiency` / `elevated` / `maximum`) — Issue #3009. */
  performance_mode?: "efficiency" | "elevated" | "maximum" | "frontier";
  /** Effective mode — `"custom"` when per-stage pins are honored, otherwise the
   * preset. Matches the status-bar badge (#2527). */
  effective_mode?: "custom" | "efficiency" | "elevated" | "maximum" | "frontier";
  /** Honored per-stage model pins, present only when `effective_mode` is custom (#2527). */
  stage_model_pins?: Record<string, string>;
  /** Fable → Opus graceful downgrades applied this run after a usage/quota limit
   * (Issue #26). Set via setMeta() from the orchestrator; preserved across Go
   * state syncs (TS-only enrichment overlay) and surfaced by the notifiers. */
  quota_fallbacks?: Array<{ stage: string; from: string; to: string }>;
}

export type PipelineStateInput = PipelineState;

export interface StageTransitionResult {
  valid: boolean;
  reason?: string;
  allowed?: boolean;
  requiresConfirmation?: boolean;
  confirmationMessage?: string;
  error?: string;
}

/**
 * Shape of the RuntimeState object sent by the Go binary via pipeline.stateChanged IPC events.
 * This is NOT the same as PipelineState — it uses Go naming conventions and is converted on receipt.
 */
export interface GoRuntimeState {
  /** Go's persisted rewind history (`RuntimeState.Backtracks`, #3081). */
  backtracks?: Array<{
    from_stage: string;
    to_stage: string;
    signal_type?: string;
    reason?: string;
    at?: string;
  }>;
  completedStages?: Array<{ stage: string; startedAt?: string; duration?: number }>;
  /** Completed attempts Go un-booked: a rewind repeats them, or did (#2844). */
  supersededStages?: Array<{ stage: string; startedAt?: string }>;
  skippedStages?: string[];
  stageErrors?: Record<string, string>;
  stage?: string;
  stageStart?: string;
  issueNumber?: number;
  title?: string;
  // Flat phase log keyed by stage. Go's authoritative phase history (Issue
  // #3415) — used to rehydrate per-stage phase counts on snapshots that arrive
  // after _lastState was wiped (extension reload, late subscription, etc.).
  phaseHistory?: Array<{
    stage: string;
    name: string;
    index: number;
    total: number;
    status: string;
    startedAt?: string;
    completedAt?: string;
  }>;
  branch?: string;
  startedAt?: string;
  inputTokens?: number;
  outputTokens?: number;
  cacheReadTokens?: number;
  cacheCreationTokens?: number;
  totalCostUsd?: number;
  paused?: boolean;
  retryCount?: number;
  escalationHistory?: Array<{
    stage: string;
    fromModel: string;
    toModel: string;
    reason: string;
    at?: string;
  }>;
  ralphIterations?: Record<string, number>;
  stageGateResults?: Record<string, StageGateResultRecord[]>;
  stageHostSlept?: Record<string, boolean>;
  stageRecoveryAttempts?: Record<string, StageRecoveryAttemptRecord[]>;
  gateResults?: Array<{
    gate_name: string;
    result: string;
    duration_ms?: number;
    error_summary?: string;
  }>;
  prUrl?: string;
  /**
   * THE SERVER'S RUNTIME ID — STILL NOT THE ROUTING CONTRACT (ADR-017, #370).
   *
   * Post-re-key (step 4) the server no longer mints its own: `resolveRun`
   * keys `activeRuntimes` on the identity the caller sent, so for an
   * extension-path run this IS the id `beginRun` installed, and for a
   * scheduler-path run it is the scheduler's. Its meaning changed; its
   * standing did not.
   *
   * THE ENVELOPE REMAINS THE ROUTING CONTRACT. Route on the event's top-level
   * `runId` — see {@link acceptsEvent}, whose empty-id fallback stays exactly
   * as it is (Decision 6). This nested field is the payload describing a
   * runtime, not a statement about which run the message is FOR: a snapshot
   * can legitimately describe a run other than the one being addressed, and a
   * strict-equality filter on it is how "a filter made a UX surface go dark"
   * happens. Display and diagnostics only — plus, now, a second opinion worth
   * logging when it disagrees with the envelope.
   */
  runId?: string;
}

// ---------------------------------------------------------------------------
// PipelineStateService — Go-backed state relay
// ---------------------------------------------------------------------------

export class PipelineStateService implements vscode.Disposable {
  private static instance: PipelineStateService | null = null;
  private ipc: IpcClient;
  private workspaceRoot: string;
  private issueNumber: number | null;
  private _lastState: PipelineState | null = null;
  // Cumulative per-stage usage already accepted by Go. Headless retries keep
  // accumulating in tokens.per_stage, so terminal transitions send only the
  // unbooked delta; otherwise a failed attempt plus its successful retry would
  // book the first attempt twice in RuntimeState history.
  private readonly bookedStageUsage = new Map<string, BookedStageUsage>();
  private disposables: vscode.Disposable[] = [];
  /**
   * Target repo ("owner/name") for the active run, installed by
   * {@link beginRun}. Included in every stage transition so the Go IPC layer
   * can emit the platform's run-creation context (which materialises the live
   * `pipeline_runs` row). Empty until a run begins.
   */
  private runRepo = "";
  /**
   * The platform run id of the trigger the active run serves, if any (#1656),
   * installed by {@link beginRun}. Sent on the `initialized` and `running`
   * transitions so Go records that trigger's remote run request pin on this
   * run and on no other run of the same issue.
   */
  private remoteRunId: string | undefined;
  /**
   * Whether this run's pre-flight estimate already rode a `running`
   * transition (#3455). Reset by {@link beginRun} so each run sends it once.
   */
  private preFlightEstimateSent = false;
  /**
   * "private" when the active run was started private (#2400), installed by
   * {@link beginRun}. Sent on every transition and on the completion notice,
   * so Go marks the run private before its first platform event and keeps
   * it private on every later upload.
   */
  private visibility: "private" | undefined;
  /**
   * The hosted service's answer about a private run (#2400), keyed by the
   * run id it was asked for. It counts only while that run is the one
   * installed here: a late answer for an earlier run of this service never
   * applies to the run that followed it. Undefined until an answer arrives;
   * only "confirmed" shows the private badge.
   */
  private privateConfirmation: { runId: string; outcome: PrivateConfirmation } | undefined;
  private readonly _onPrivateConfirmation = new vscode.EventEmitter<{
    runId: string;
    outcome: PrivateConfirmation;
  }>();
  /** Fires when the hosted service's answer about a private run arrives. */
  readonly onPrivateConfirmation = this._onPrivateConfirmation.event;
  /**
   * THE ONE identity this service speaks for — ADR-017 Decision 10, #370.
   *
   * Installed by {@link beginRun}, released by {@link endRun}, and read by
   * every run-bearing call this class makes. `null` means "no run is
   * installed here", which is a refusal state for anything run-bearing, NOT a
   * cue to mint one: **identity is not ambient**. A producer that stamps an
   * identity onto a holder that already has a live one is F23 — the last
   * minter wins, the first run's remaining transitions are booked under the
   * second run's identity, and the first goes silent forever.
   */
  private runId: string | null = null;
  /**
   * Inbound events applied through the issue-number pre-filter because
   * neither side could offer an id to compare (Decision 6's empty-id
   * fallback). After the re-key the run-bearing envelopes all carry an id, so
   * this arm is expected to see only the scheduler's `stage.start` /
   * `stage.complete` pair; a counter climbing on the run-bearing events is the
   * signal that some emitter never got one.
   */
  private emptyIdFallbackCount = 0;
  /** Injectable log sink for rejection classification. Defaults to console. */
  private rejectionLogger: RejectionLogger | undefined;

  // Event emitters for UI subscribers
  private readonly _onStateChanged = new vscode.EventEmitter<PipelineState | null>();
  readonly onStateChanged = this._onStateChanged.event;

  /**
   * Fires once per run, after the run is terminal AND every piece of its final
   * metadata has been written (#1127).
   *
   * `onStateChanged` cannot serve this purpose: it fires on each individual
   * write, so a subscriber that renders on it is sampling an arbitrary instant.
   * `health_score` is written by the orchestrator's post-run health evaluation
   * *after* `outcome_type` is already on the state, so every notifier that
   * rendered its terminal card on the outcome write kept a card without it —
   * permanently, because nothing edits the card again. This event is the
   * "nothing more is coming" signal those subscribers were missing.
   */
  private readonly _onRunFinalized = new vscode.EventEmitter<PipelineState | null>();
  readonly onRunFinalized = this._onRunFinalized.event;

  private readonly _onStageStart = new vscode.EventEmitter<{
    stage: string;
    issueNumber: number;
  }>();
  readonly onStageStart = this._onStageStart.event;

  private readonly _onStageComplete = new vscode.EventEmitter<{
    stage: string;
  }>();
  readonly onStageComplete = this._onStageComplete.event;

  private readonly _onStageError = new vscode.EventEmitter<{
    stage: string;
    issueNumber: number;
    error: string;
  }>();
  readonly onStageError = this._onStageError.event;

  private readonly _onPhaseStart = new vscode.EventEmitter<{
    stage: string;
    phase: string;
    index: number;
    total: number;
    totalPhases?: number;
    issueNumber?: number;
  }>();
  readonly onPhaseStart = this._onPhaseStart.event;

  private readonly _onPhaseComplete = new vscode.EventEmitter<{
    stage: string;
    phase: string;
    index: number;
    total: number;
    totalPhases?: number;
    issueNumber?: number;
  }>();
  readonly onPhaseComplete = this._onPhaseComplete.event;

  private readonly _onTokenUsageUpdated = new vscode.EventEmitter<TokenUsageUpdate>();
  readonly onTokenUsageUpdated = this._onTokenUsageUpdated.event;

  private readonly _onBacktrackTriggered = new vscode.EventEmitter<{
    fromStage: string;
    toStage: string;
    reason: string;
  }>();
  readonly onBacktrackTriggered = this._onBacktrackTriggered.event;

  private readonly _onToolCallRecorded = new vscode.EventEmitter<ToolCallRecordedEvent>();
  readonly onToolCallRecorded = this._onToolCallRecorded.event;

  private readonly _onBacktrackBlocked = new vscode.EventEmitter<BacktrackRecord>();
  readonly onBacktrackBlocked = this._onBacktrackBlocked.event;

  private readonly _onModelEscalated = new vscode.EventEmitter<
    import("../schemas/pipelineState").ModelEscalationRecord
  >();
  readonly onModelEscalated = this._onModelEscalated.event;

  private readonly _onHistoryRecorded = new vscode.EventEmitter<{
    issueNumber: number;
    success: boolean;
  }>();
  readonly onHistoryRecorded = this._onHistoryRecorded.event;

  private constructor(workspaceRoot: string, issueNumber: number | null = null) {
    this.workspaceRoot = workspaceRoot;
    this.issueNumber = issueNumber;
    this.ipc = IpcClient.getInstance();
    this.subscribeToEvents();
  }

  static getInstance(workspaceRoot?: string): PipelineStateService {
    if (!PipelineStateService.instance) {
      PipelineStateService.instance = new PipelineStateService(workspaceRoot ?? "");
    }
    return PipelineStateService.instance;
  }

  static createForWorktree(worktreePath: string, issueNumber?: number): PipelineStateService {
    return new PipelineStateService(worktreePath, issueNumber ?? null);
  }

  /**
   * Seed _lastState with a zero-valued object so updateTokens() does not
   * no-op for concurrent worktree slots that never receive an IPC
   * pipeline.notifyStageTransition call before the first token delta arrives.
   * Issue #3704.
   */
  initEmpty(): void {
    if (this._lastState) return;
    this._lastState = {
      issue_number: this.issueNumber ?? 0,
      stages: {},
      tokens: { input: 0, output: 0 },
    } as PipelineState;
  }

  static resetInstance(): void {
    PipelineStateService.instance = null;
  }

  dispose(): void {
    // DELIBERATELY DOES NOT RELEASE THE IDENTITY (ADR-017 Decision 10).
    //
    // The release points are `notifyPipelineComplete`, `clearPipeline` and the
    // keyed `finally`s at the dispatch sites that minted — nothing else. An
    // earlier cut released here to stop a "recycled" service from refusing the
    // next `beginRun`, but no such recycling exists: `createForWorktree`
    // returns a NEW instance per dispatch and the singleton's teardown pairs
    // with `resetInstance()`. The only case the release actually changed was
    // the force-clear-then-late-settle one, where it did harm: `cleanupSlot`
    // disposes a slot service while its run may still be in flight, and that
    // run's own late `notifyPipelineComplete` is the sole writer of its
    // history record and learning outcome. Released underneath it, the call
    // would go out unattributed and step 4 would refuse it `run_id_required` —
    // two records that silently stop being written. A disposed service keeps
    // its id so its own terminal claim is still attributable; step 6's
    // `pipeline.abandonRun` is what books the force-clear itself.
    for (const d of this.disposables) {
      d.dispose();
    }
    this._onStateChanged.dispose();
    this._onPrivateConfirmation.dispose();
    this._onRunFinalized.dispose();
    this._onStageStart.dispose();
    this._onStageComplete.dispose();
    this._onStageError.dispose();
    this._onPhaseStart.dispose();
    this._onPhaseComplete.dispose();
    this._onTokenUsageUpdated.dispose();
    this._onBacktrackTriggered.dispose();
    this._onToolCallRecorded.dispose();
    this._onBacktrackBlocked.dispose();
    this._onModelEscalated.dispose();
    this._onHistoryRecorded.dispose();
  }

  // -------------------------------------------------------------------------
  // State access
  // -------------------------------------------------------------------------

  async getState(): Promise<PipelineState | null> {
    return this._lastState;
  }

  /**
   * Apply an authoritative runtime snapshot discovered on disk.
   *
   * Used by the direct-CLI reconciliation fallback and by
   * {@link adoptRunningRun}. Normal extension runs continue to use IPC events. The per-worktree service is issue-filtered, so
   * a snapshot can never overwrite a sibling slot.
   */
  applyRuntimeSnapshot(goState: GoRuntimeState): void {
    const issueNumber = goState.issueNumber ?? this.issueNumber;
    if (!issueNumber || (this.issueNumber !== null && issueNumber !== this.issueNumber)) return;

    const stages: PipelineState["stages"] = {};
    for (const completed of goState.completedStages ?? []) {
      stages[completed.stage] = {
        status: "complete",
        started_at: completed.startedAt,
        startTime: completed.startedAt ? new Date(completed.startedAt).getTime() : undefined,
      };
    }
    for (const skipped of goState.skippedStages ?? []) {
      stages[skipped] = { status: "skipped" };
    }
    for (const [stage, error] of Object.entries(goState.stageErrors ?? {})) {
      stages[stage] = { status: "failed", error };
    }
    if (goState.stage && !stages[goState.stage] && !currentAttemptWasRewound(goState)) {
      stages[goState.stage] = {
        status: "running",
        started_at: goState.stageStart,
        startTime: goState.stageStart ? new Date(goState.stageStart).getTime() : Date.now(),
      };
    }
    const superseded = new Set((goState.supersededStages ?? []).map((s) => s.stage));
    for (const phase of goState.phaseHistory ?? []) {
      // A rewound stage keeps its old phases until it starts again. They must
      // not make it look running (#2844).
      if (!stages[phase.stage] && superseded.has(phase.stage)) continue;
      const stage = stages[phase.stage] ?? { status: "running" as const };
      stage.phases = stage.phases ?? [];
      stage.phases.push({
        name: phase.name,
        index: phase.index,
        total: phase.total,
        status: phase.status as StagePhase["status"],
        started_at: phase.startedAt,
        completed_at: phase.completedAt,
      });
      stage.total_phases = phase.total;
      if (phase.status === "running") stage.current_phase = phase.name;
      stages[phase.stage] = stage;
    }

    // Go sends from/to/signal/reason/at only. `stage`, `rationale` and
    // `attempt_number` are placeholders; the counters and oscillation edges
    // read only from_stage, to_stage and signal_type (#2845).
    const backtracks: BacktrackRecord[] = (goState.backtracks ?? []).map((bt) => ({
      stage: bt.from_stage,
      reason: bt.reason ?? "",
      timestamp: bt.at ?? "",
      from_stage: bt.from_stage,
      to_stage: bt.to_stage,
      signal_type: bt.signal_type ?? "",
      rationale: bt.reason ?? "",
      attempt_number: 1,
    }));
    const counts = countBacktracks(backtracks);

    this._lastState = {
      issue_number: issueNumber,
      title: goState.title || this._lastState?.title || `Issue #${issueNumber}`,
      branch: goState.branch || this._lastState?.branch || "",
      stages,
      started_at: goState.startedAt || this._lastState?.started_at || new Date().toISOString(),
      tokens: {
        // `goState.inputTokens` is COMBINED (raw + cache read) — see
        // runtime_state.go: `InputTokens int // combined: actual input + cache
        // read`. `input` is the NON-CACHED accumulator, so subtract the cache
        // reads back out here.
        //
        // #193 fixed `total_input` to be `input + total_cache_read`, which is
        // right — but left this writer seeding `input` with the COMBINED value.
        // Interleaved (snapshot rebuild, then a token delta) that formula then
        // added the cache reads a second time: hit rates stopped exceeding
        // 100% and started silently UNDER-reporting instead. One field, one
        // unit, in both writers, or the arithmetic downstream cannot be right.
        input: Math.max(0, (goState.inputTokens ?? 0) - (goState.cacheReadTokens ?? 0)),
        output: goState.outputTokens ?? 0,
        total_input: goState.inputTokens ?? 0,
        total_output: goState.outputTokens ?? 0,
        total_cache_read: goState.cacheReadTokens ?? 0,
        total_cache_creation: goState.cacheCreationTokens ?? 0,
        estimated_cost_usd: goState.totalCostUsd ?? 0,
      },
      execution_mode: "headless",
      backtracks,
      backtrack_count: counts.backtrackCount,
      conflict_redispatch_count: counts.conflictRedispatchCount,
      paused: goState.paused,
      retry_count: goState.retryCount,
      escalation_history: goState.escalationHistory,
      ralph_iterations: goState.ralphIterations,
      stage_gate_results: goState.stageGateResults,
      stage_host_slept: goState.stageHostSlept,
      stage_recovery_attempts: goState.stageRecoveryAttempts,
      gate_results: goState.gateResults,
      pr_url: goState.prUrl,
      current_stage: goState.stage,
      current_stage_position: goState.stage
        ? PIPELINE_STAGE_ORDER.indexOf(goState.stage)
        : undefined,
      current_stage_label: goState.stage
        ? (STAGE_LABELS[goState.stage] ?? goState.stage)
        : undefined,
    };
    this._onStateChanged.fire(this._lastState);
  }

  /**
   * Adopt the run the daemon already has in flight when this relay connects
   * (#2105).
   *
   * Run state otherwise arrives only as `pipeline.stateChanged`, which the
   * daemon emits when a run changes. The first IPC call of an activation
   * (`getNightgaugeRoot` asking for the git root) starts the daemon before
   * this relay exists, so neither a snapshot sent at connect nor a run that
   * has not changed since can reach it: the Pipeline tree showed "No issue
   * active" over a running pipeline until its next transition.
   * `pipeline.runningSummary` is the daemon's own run registry, the answer the
   * reload-safety check already reads.
   *
   * Adopts only into an empty relay, and only an unambiguous run: the single
   * one matching this relay's issue filter. Several runs in flight are
   * concurrent slots, rendered from their own relays. The summary names the
   * running stage but not the stages before it, which stay pending until the
   * run's next snapshot. Returns whether a run was adopted.
   */
  async adoptRunningRun(): Promise<boolean> {
    if (this._lastState) return false;
    const summary = await this.ipc.pipelineRunningSummary();
    const runs = (summary?.runs ?? []).filter(
      (run) => this.issueNumber === null || run.issueNumber === this.issueNumber
    );
    // A snapshot that arrived while the summary was in flight is newer.
    if (runs.length !== 1 || this._lastState) return false;
    const [run] = runs;
    this.applyRuntimeSnapshot({
      issueNumber: run.issueNumber,
      title: run.title,
      stage: run.stage,
      startedAt: run.startedAt,
      runId: run.runId,
    });
    return true;
  }

  /**
   * The repo root this service is bound to.
   *
   * This replaced a path getter in #471 that returned the writer-less
   * pipeline state file's location — a path to a file nothing has ever
   * written. BOTH of its callers immediately split the phantom filename back
   * off to recover this directory, so returning the root directly is exactly
   * equivalent, and it stops the notifiers from advertising a state file that
   * does not exist.
   *
   * Still context-aware, which is why the callers want it: it is the ACTIVE
   * repo's root during a batch run, not the static initial workspace.
   */
  getRepoRoot(): string {
    return this.workspaceRoot;
  }

  // -------------------------------------------------------------------------
  // Stage lifecycle — routed to Go IPC
  // -------------------------------------------------------------------------

  /**
   * Install THE identity this service speaks for (ADR-017 Decision 10, #370).
   *
   * Explicit, never a side effect of `initializePipeline`, because "every
   * producer mints at its own dispatch point" is not structural on its own:
   * `retryFailedIssue`, `bootstrap/services.ts` and the `HeadlessOrchestrator`
   * direct entry points all drive the SAME singleton, so the identity would
   * live in one mutable slot that the last minter wins. `retryFailedIssue`
   * already falls straight through to `initializePipeline` when the operator
   * retries the issue that is still executing (#870 guards only ACROSS
   * issues) — that is F23, and the refusal below is the fix.
   *
   * @throws when `runId` is not a canonical UUIDv7 identity.
   * @throws when a live identity is already installed. Mutates NOTHING in
   *   that case: the running run keeps its identity, its repo and its issue,
   *   and the operator gets a message naming what is already running.
   */
  beginRun(
    runId: string,
    repo: string,
    issueNumber: number,
    remoteRunId?: string,
    visibility?: "private"
  ): void {
    if (!isRunIdentity(runId)) {
      throw new Error(
        `Refusing to begin a run with a malformed identity: ${JSON.stringify(runId)}. ` +
          `Expected a lowercase UUIDv7 (see internal/runstate/identity.go).`
      );
    }
    if (this.runId !== null) {
      // The SAME guard #870 already applies across issues, now applied within
      // one — the case it always should have covered.
      throw new Error(
        `Issue #${this.issueNumber ?? issueNumber} is already running ` +
          `(run ${this.runId.slice(0, 8)}…). Stop or clear it before retrying.`
      );
    }
    this.runId = runId;
    this.runRepo = repo ?? "";
    this.issueNumber = issueNumber;
    this.remoteRunId = remoteRunId || undefined;
    this.visibility = visibility === "private" ? "private" : undefined;
    this.privateConfirmation = undefined;
    this.bookedStageUsage.clear();
    this.preFlightEstimateSent = false;
  }

  /**
   * Release the identity `runId` names — COMPARE-AND-CLEAR (ADR-017
   * Decision 10).
   *
   * Keyed on purpose, with no un-keyed overload. Every release is a claim
   * that a SPECIFIC run is over, and the releaser almost always crosses an
   * await before it fires: `notifyPipelineComplete` awaits its terminal IPC
   * round trip, a command awaits the stage it dispatched. In that window the
   * singleton can already be speaking for a SUCCESSOR — `startNextQueuedIssue`
   * clears and re-begins in one tick — and an un-keyed release would null the
   * successor's identity, after which it emits `runId: ""` for the rest of its
   * life. Comparing first makes a stale release a no-op, the same discipline
   * `stillOwnsIssue` and the force-clear tombstone already keep (#307/C10).
   *
   * Releasing an id that is not installed is a logged no-op, never a throw:
   * the release sites overlap by design (a completed run is also cleared).
   */
  endRun(runId: string): void {
    if (this.runId !== runId) {
      (this.rejectionLogger ?? console).debug(
        `[PipelineStateService] endRun ignored — a different run holds the identity`,
        { released: runId, installed: this.runId }
      );
      return;
    }
    this.runId = null;
    this.runRepo = "";
    this.remoteRunId = undefined;
    this.visibility = undefined;
    this.privateConfirmation = undefined;
  }

  /** "private" when the active run was started private (#2400). */
  getVisibility(): "private" | undefined {
    return this.visibility;
  }

  /**
   * Record the hosted service's answer about run `runId` (#2400). Applied
   * only when `runId` is the run installed here and that run was started
   * private; an answer for any other run (an earlier run of this service
   * whose read finished late, or a run that has ended) is dropped, so it can
   * never mark another run private. Returns whether it applied.
   */
  setPrivateConfirmation(runId: string, outcome: PrivateConfirmation): boolean {
    if (runId === "" || runId !== this.runId || this.visibility !== "private") return false;
    this.privateConfirmation = { runId, outcome };
    this._onPrivateConfirmation.fire({ runId, outcome });
    return true;
  }

  /**
   * True only when the hosted service confirmed THE INSTALLED run private
   * (#2400). Fails closed: no run, a team run, no answer yet, an answer that
   * was not "confirmed", or an answer for another run is false.
   */
  isPrivateConfirmed(): boolean {
    const c = this.privateConfirmation;
    return (
      c !== undefined &&
      this.runId !== null &&
      c.runId === this.runId &&
      this.visibility === "private" &&
      c.outcome === "confirmed"
    );
  }

  /** The `visibility` every run-bearing notice carries: only private names one. */
  private visibilityParam(): { visibility?: "private" } {
    return this.visibility === "private" ? { visibility: "private" } : {};
  }

  /** The identity this service speaks for, or `null` when no run is installed. */
  getRunId(): string | null {
    return this.runId;
  }

  /** The installed run's target repo ("owner/name"), or "" when none. */
  getRunRepo(): string {
    return this.runRepo;
  }

  /**
   * The issue number `beginRun` installed alongside {@link runId}, or `null`
   * when no run is installed here. Set atomically with `runId` (both cleared
   * together on `endRun`), so this is the identity source of truth for a
   * run selector — unlike `getState()?.issue_number`, which reflects the
   * last IPC snapshot and can lag or be absent right after `beginRun`.
   */
  getIssueNumber(): number | null {
    return this.runId === null ? null : this.issueNumber;
  }

  /**
   * How many inbound events took Decision 6's empty-id fallback. Read by
   * tests. Non-zero is expected — the scheduler's stage.* pair carries no id —
   * so assertions target the run-bearing envelopes rather than the total.
   */
  getEmptyIdFallbackCount(): number {
    return this.emptyIdFallbackCount;
  }

  /** Inject a log sink for IPC-rejection classification (tests). */
  setRejectionLogger(logger: RejectionLogger | undefined): void {
    this.rejectionLogger = logger;
  }

  /**
   * AN IDENTITY-LESS SERVICE DOES NOT TOUCH THE WIRE (ADR-017 step 4).
   *
   * Every notify verb is run-progress or terminal class server-side, so a call
   * carrying `runId: ""` is now refused `run_id_required` — once per stage
   * transition, per phase, per 5-second progress tick — from emitters that
   * were never speaking for a run at all (the stale-slot repair emitter, since
   * DELETED with #427 for being inert end to end; the dead contextWatcher
   * population, still wired). Skipping the send is the honest answer
   * and it is what keeps the server from needing an empty-id hole: the local
   * state and events a method owns still happen, only the wire call is
   * dropped, and the drop is logged once instead of swallowed. `sendPaused`
   * has behaved this way since step 1; this is the same guard applied to the
   * rest of the notify surface.
   *
   * `initializePipeline` deliberately THROWS instead (Decision 10) — it opens
   * the run, so a missing identity there is a caller bug, not a relay with
   * nothing to say.
   *
   * @returns the installed identity, or `null` after logging the skip.
   */
  private wireIdentityOrSkip(method: string, stage?: string): string | null {
    const runId = this.runId;
    if (runId === null) {
      (this.rejectionLogger ?? console).warn(
        `${method} — local-only state service — no run identity installed; ` +
          `IPC notify skipped (ADR-017 step 4)`,
        { method, stage, issueNumber: this.issueNumber }
      );
      return null;
    }
    return runId;
  }

  /**
   * @throws when no identity is installed — `initializePipeline` is
   *   run-bearing (it emits the run's `initialized` transition), and a
   *   run-bearing call on a holder with no identity is not a valid target.
   *   It deliberately stopped being the implicit mint (Decision 10).
   * @throws when the installed identity is for a different issue.
   */
  async initializePipeline(
    issueNumber: number,
    title: string,
    branch: string,
    baseBranch?: string
  ): Promise<void> {
    const runId = this.runId;
    if (runId === null) {
      throw new Error(
        `initializePipeline(#${issueNumber}) called with no run identity installed. ` +
          `Call beginRun(runId, repo, issueNumber) at the dispatch point first (ADR-017).`
      );
    }
    if (this.issueNumber !== null && this.issueNumber !== issueNumber) {
      throw new Error(
        `Run ${runId.slice(0, 8)}… is installed for issue #${this.issueNumber}, ` +
          `refusing to initialize it as #${issueNumber}.`
      );
    }
    this.issueNumber = issueNumber;
    try {
      await this.ipc.call("pipeline.notifyStageTransition", {
        repo: this.runRepo,
        issueNumber,
        stage: "init",
        status: "initialized",
        title,
        branch,
        baseBranch: baseBranch ?? "",
        runId,
        ...(this.remoteRunId ? { remoteRunId: this.remoteRunId } : {}),
        ...this.visibilityParam(),
      } satisfies NotifyStageTransitionParams);
    } catch (err) {
      handleIpcRejection({
        method: "pipeline.notifyStageTransition",
        stage: "init",
        runId,
        err,
        logger: this.rejectionLogger,
      });
      // IPC not connected — create local state as fallback
      this._lastState = {
        issue_number: issueNumber,
        title,
        branch,
        base_branch: baseBranch,
        stages: {},
        started_at: new Date().toISOString(),
        tokens: { input: 0, output: 0 },
        execution_mode: "headless",
      };
      this._onStateChanged.fire(this._lastState);
    }
  }

  /**
   * @param options.stagePid Advisory pid of the child executing this stage
   *   (ADR-017 §7.2). Supplied by the caller that owns the spawn, so exactly
   *   ONE `running` transition per stage attempt carries it. Omitted from the
   *   wire when absent — a `0` would claim "no child" about a stage that has
   *   one, which is the reconciler's arm-3 answer inverted.
   */
  async startStage(
    stage: string,
    _options?: { forceBackward?: boolean; stagePid?: number }
  ): Promise<void> {
    const stagePid = _options?.stagePid;
    const runId = this.wireIdentityOrSkip("pipeline.notifyStageTransition", stage);
    if (runId !== null) {
      try {
        await this.ipc.call("pipeline.notifyStageTransition", {
          repo: this.runRepo,
          issueNumber: this.issueNumber ?? 0,
          stage,
          status: "running",
          ...(stagePid ? { stagePid } : {}),
          ...this.preFlightEstimateOnce(),
          runId,
          ...(this.remoteRunId ? { remoteRunId: this.remoteRunId } : {}),
          ...this.visibilityParam(),
        } satisfies NotifyStageTransitionParams);
        return;
      } catch (err) {
        handleIpcRejection({
          method: "pipeline.notifyStageTransition",
          stage,
          runId,
          err,
          logger: this.rejectionLogger,
        });
      }
    }
    // Nothing reached Go — because the send was refused, or because there was
    // no identity to send under (ADR-017 step 4). Either way the local state
    // is the only state, so fabricate it here and tell the UI.
    if (this._lastState) {
      this._lastState.stages[stage] = {
        status: "running",
        startTime: Date.now(),
      };
      // Fire onStageStart so DiscordService creates embeds even when
      // the Go IPC call fails (fallback path).
      this._onStageStart.fire({
        stage,
        issueNumber: this._lastState.issue_number,
      });
      this._onStateChanged.fire(this._lastState);
    }
  }

  /**
   * Re-assert that a stage with no child process in this host is still alive
   * (#431, ADR-017 C18). Go touches the run's lease (arm 1) and re-persists its
   * snapshot (arm 4); stage state is untouched. Called only on real terminal
   * activity — never on a timer — and best-effort: a refusal is logged and
   * swallowed, because a missed liveness hint must never fail the stage.
   */
  async notifyStageAlive(stage: string): Promise<void> {
    const runId = this.wireIdentityOrSkip("pipeline.notifyStageAlive", stage);
    if (runId === null) return;
    try {
      await this.ipc.call("pipeline.notifyStageAlive", {
        repo: this.runRepo,
        issueNumber: this.issueNumber ?? 0,
        stage,
        runId,
      });
    } catch (err) {
      handleIpcRejection({
        method: "pipeline.notifyStageAlive",
        stage,
        runId,
        err,
        logger: this.rejectionLogger,
      });
    }
  }

  private currentStageUsage(stage: string): BookedStageUsage {
    const usage = this._lastState?.tokens?.per_stage?.[stage];
    return {
      input: usage?.input ?? 0,
      output: usage?.output ?? 0,
      cacheRead: usage?.cache_read ?? 0,
      cacheCreation: usage?.cache_creation ?? 0,
      cacheCreation5m: usage?.cache_creation_5m ?? 0,
      cacheCreation1h: usage?.cache_creation_1h ?? 0,
      costUsd: usage?.cost_usd ?? 0,
    };
  }

  private unbookedStageUsage(stage: string): BookedStageUsage {
    const current = this.currentStageUsage(stage);
    const booked = this.bookedStageUsage.get(stage);
    if (!booked) return current;
    return {
      input: Math.max(0, current.input - booked.input),
      output: Math.max(0, current.output - booked.output),
      cacheRead: Math.max(0, current.cacheRead - booked.cacheRead),
      cacheCreation: Math.max(0, current.cacheCreation - booked.cacheCreation),
      cacheCreation5m: Math.max(0, current.cacheCreation5m - booked.cacheCreation5m),
      cacheCreation1h: Math.max(0, current.cacheCreation1h - booked.cacheCreation1h),
      costUsd: Math.max(0, current.costUsd - booked.costUsd),
    };
  }

  /**
   * The stage's context-window telemetry for its "complete" notify (#1668),
   * each field omitted when not observed.
   */
  private stageContextParams(
    stage: string
  ): Pick<
    NotifyStageTransitionParams,
    "peakStepInputTokens" | "contextWindowTokens" | "compactionCount"
  > {
    const usage = this._lastState?.tokens?.per_stage?.[stage];
    return {
      ...((usage?.peak_step_input_tokens ?? 0) > 0
        ? { peakStepInputTokens: usage?.peak_step_input_tokens }
        : {}),
      ...((usage?.context_window_tokens ?? 0) > 0
        ? { contextWindowTokens: usage?.context_window_tokens }
        : {}),
      ...(usage?.compaction_count !== undefined ? { compactionCount: usage.compaction_count } : {}),
    };
  }

  private markStageUsageBooked(stage: string): void {
    this.bookedStageUsage.set(stage, this.currentStageUsage(stage));
  }

  async completeStage(stage: string, attribution?: StageAttribution): Promise<void> {
    // Thread the per-stage usage accumulated during streaming (#227) so the Go
    // notify handler stops recording hardcoded zeros. `per_stage` is populated
    // by updateTokens() as the CLI streams, so by completion it holds the
    // stage total. input excludes cache reads (cacheReadTokens is separate);
    // the Go side (CompleteStageWithCost) combines them, matching the scheduler.
    const usage = this.unbookedStageUsage(stage);
    // Thread the served model + executing adapter (#268) so the Go notify
    // handler records them as the runtime's per-stage StageModel/StageAdapter.
    // BuildV2Record then attributes the V2 record's per-stage ModelSelection
    // (→ StageMetric.model → cost_events.model_id, the by-model breakdown) and
    // token Adapter (→ StageMetric.provider → pipeline_events.adapter, the
    // Adapter Mix donut). Empty/undefined values are omitted from the wire and
    // ignored by the Go recorders. See the caller in HeadlessOrchestrator /
    // stage onComplete callbacks, where result.servedModel ?? modelDecision.model
    // and adapterDecision.adapter are in scope.
    const runId = this.wireIdentityOrSkip("pipeline.notifyStageTransition", stage);
    if (runId !== null) {
      try {
        await this.ipc.call("pipeline.notifyStageTransition", {
          repo: this.runRepo,
          issueNumber: this.issueNumber ?? 0,
          stage,
          status: "complete",
          inputTokens: usage.input,
          outputTokens: usage.output,
          cacheReadTokens: usage.cacheRead,
          cacheCreationTokens: usage.cacheCreation,
          cacheCreation5mTokens: usage.cacheCreation5m,
          cacheCreation1hTokens: usage.cacheCreation1h,
          costUsd: usage.costUsd,
          ...(attribution?.model ? { model: attribution.model } : {}),
          ...(attribution?.adapter ? { adapter: attribution.adapter } : {}),
          // The served envelope (#888) — the rest of the #580 fields, which
          // this path recorded as null on every successful run until now.
          ...(attribution?.servedModel ? { servedModel: attribution.servedModel } : {}),
          ...(attribution?.servedEffort ? { servedEffort: attribution.servedEffort } : {}),
          ...(attribution?.servedThinking ? { servedThinking: attribution.servedThinking } : {}),
          ...(attribution?.pluginVersion ? { pluginVersion: attribution.pluginVersion } : {}),
          // A finished child must not vouch for the run (ADR-017 §7.2): the
          // terminal transition zeroes the pid so the PID-reuse window is
          // bounded by one stage rather than by the whole run.
          stagePid: 0,
          ...this.stageContextParams(stage),
          runId,
          ...this.visibilityParam(),
        } satisfies NotifyStageTransitionParams);
        this.markStageUsageBooked(stage);
        return;
      } catch (err) {
        handleIpcRejection({
          method: "pipeline.notifyStageTransition",
          stage,
          runId,
          err,
          logger: this.rejectionLogger,
        });
      }
    }
    // Refused, failed, or never sent (no identity — ADR-017 step 4): local
    // state is the only record, so keep the UI truthful.
    if (this._lastState) {
      this._lastState.stages[stage] = {
        ...this._lastState.stages[stage],
        status: "complete",
        endTime: Date.now(),
      };
      this._onStateChanged.fire(this._lastState);
    }
  }

  async failStage(stage: string, error: string, attribution?: StageAttribution): Promise<void> {
    // Thread the resolved model/adapter (#268-style attribution) on the
    // "failed" transition too, not just "complete". The Go notify handler
    // records p.Model on EVERY transition (server.go, before the status
    // switch), ignoring empties and taking latest-wins. Fable is the most
    // expensive tier and keeps its budget ceiling enabled, so Fable stages are
    // disproportionately killed (cost-cap / stall / budget / retry-exhaustion)
    // via failStage BEFORE a clean completeStage — the only path that used to
    // carry a model. With no model on either the "running" or "failed"
    // transition, those stages recorded no StageModel and the platform bucketed
    // them as cost_events.model_id = 'unknown'. Callers pass
    // result.servedModel ?? result.modelDecision?.model (the exact value handed
    // to `--model`), so an early kill still attributes to 'fable'.
    const runId = this.wireIdentityOrSkip("pipeline.notifyStageTransition", stage);
    const usage = this.unbookedStageUsage(stage);
    if (runId !== null) {
      try {
        await this.ipc.call("pipeline.notifyStageTransition", {
          repo: this.runRepo,
          issueNumber: this.issueNumber ?? 0,
          stage,
          status: "failed",
          error,
          inputTokens: usage.input,
          outputTokens: usage.output,
          cacheReadTokens: usage.cacheRead,
          cacheCreationTokens: usage.cacheCreation,
          cacheCreation5mTokens: usage.cacheCreation5m,
          cacheCreation1hTokens: usage.cacheCreation1h,
          costUsd: usage.costUsd,
          ...(attribution?.model ? { model: attribution.model } : {}),
          ...(attribution?.adapter ? { adapter: attribution.adapter } : {}),
          // The served envelope on the "failed" transition too (#888), for
          // the same reason the model above is threaded here: an expensive
          // tier is disproportionately KILLED before it ever reaches
          // completeStage, so attributing only on success measures the cheap
          // stages and nothing else.
          ...(attribution?.servedModel ? { servedModel: attribution.servedModel } : {}),
          ...(attribution?.servedEffort ? { servedEffort: attribution.servedEffort } : {}),
          ...(attribution?.servedThinking ? { servedThinking: attribution.servedThinking } : {}),
          ...(attribution?.pluginVersion ? { pluginVersion: attribution.pluginVersion } : {}),
          // Terminal transition — see completeStage (ADR-017 §7.2).
          stagePid: 0,
          runId,
          ...this.visibilityParam(),
        } satisfies NotifyStageTransitionParams);
        this.markStageUsageBooked(stage);
        return;
      } catch (err) {
        handleIpcRejection({
          method: "pipeline.notifyStageTransition",
          stage,
          runId,
          err,
          logger: this.rejectionLogger,
        });
      }
    }
    // Refused, failed, or never sent (no identity — ADR-017 step 4).
    if (this._lastState) {
      this._lastState.stages[stage] = {
        ...this._lastState.stages[stage],
        status: "failed",
        error,
        endTime: Date.now(),
      };
      this._onStateChanged.fire(this._lastState);
      this._onStageError.fire({
        stage,
        issueNumber: this._lastState.issue_number,
        error,
      });
    }
  }

  /**
   * Record the resolved stage model up-front, before the stage executes (#367),
   * so ANY termination path attributes the correct model. #365 threaded
   * attribution onto completeStage/failStage, but that only covers the four
   * kill callsites that pass it; a stage that exits some other way still lost
   * its model and the platform bucketed its cost as
   * `cost_events.model_id = 'unknown'`. Recording once here — as soon as the
   * model is resolved — makes attribution independent of the exit path.
   *
   * Uses a dedicated, non-terminal `"model-resolved"` status: the Go notify
   * handler runs RecordStageModel/RecordStageAdapter on EVERY transition
   * BEFORE the status switch (server.go), so the model is captured, while the
   * novel status falls through the switch as a no-op — crucially NOT hitting
   * `"running"`, which would call BeginStage and reset the stage clock. It also
   * emits no platform telemetry event (buildStageTelemetryEvent's default).
   * Latest-wins: a concrete `servedModel` on completeStage still overrides it.
   * Fire-and-forget — telemetry must never block or fail the run.
   */
  async recordStageModel(stage: string, attribution: StageAttribution): Promise<void> {
    // Pure telemetry: with no identity there is nothing local to fall back to
    // and nothing the server could attribute, so the send is simply skipped
    // (ADR-017 step 4).
    const runId = this.wireIdentityOrSkip("pipeline.notifyStageTransition", stage);
    if (runId === null) return;
    try {
      await this.ipc.call("pipeline.notifyStageTransition", {
        repo: this.runRepo,
        issueNumber: this.issueNumber ?? 0,
        stage,
        status: "model-resolved",
        ...(attribution.model ? { model: attribution.model } : {}),
        ...(attribution.adapter ? { adapter: attribution.adapter } : {}),
        // No stagePid: the model is resolved BEFORE the child is spawned, so
        // there is no pid to name and `0` would be a lie about a stage that
        // is about to have one (ADR-017 §7.2 — omitted, not zeroed).
        runId,
        ...this.visibilityParam(),
      } satisfies NotifyStageTransitionParams);
    } catch (err) {
      // Telemetry only — no local-state fallback. The model is re-asserted on
      // the stage's terminal transition (complete/failed) regardless.
      handleIpcRejection({
        method: "pipeline.notifyStageTransition",
        stage,
        runId,
        err,
        logger: this.rejectionLogger,
      });
    }
  }

  async skipStage(stage: string, _reason?: string): Promise<void> {
    const runId = this.wireIdentityOrSkip("pipeline.notifyStageTransition", stage);
    if (runId !== null) {
      try {
        await this.ipc.call("pipeline.notifyStageTransition", {
          repo: this.runRepo,
          issueNumber: this.issueNumber ?? 0,
          stage,
          status: "skipped",
          // No stagePid — a skipped stage spawns no child (ADR-017 §7.2).
          runId,
          ...this.visibilityParam(),
        } satisfies NotifyStageTransitionParams);
        return;
      } catch (err) {
        handleIpcRejection({
          method: "pipeline.notifyStageTransition",
          stage,
          runId,
          err,
          logger: this.rejectionLogger,
        });
      }
    }
    // Refused, failed, or never sent (no identity — ADR-017 step 4).
    if (this._lastState) {
      this._lastState.stages[stage] = {
        ...this._lastState.stages[stage],
        status: "skipped",
      };
      this._onStateChanged.fire(this._lastState);
    }
  }

  async deferStage(stage: string): Promise<void> {
    const runId = this.wireIdentityOrSkip("pipeline.notifyStageTransition", stage);
    if (runId !== null) {
      try {
        await this.ipc.call("pipeline.notifyStageTransition", {
          repo: this.runRepo,
          issueNumber: this.issueNumber ?? 0,
          stage,
          status: "deferred",
          // No stagePid — a deferred stage spawns no child (ADR-017 §7.2).
          runId,
          ...this.visibilityParam(),
        } satisfies NotifyStageTransitionParams);
        return;
      } catch (err) {
        handleIpcRejection({
          method: "pipeline.notifyStageTransition",
          stage,
          runId,
          err,
          logger: this.rejectionLogger,
        });
      }
    }
    // Refused, failed, or never sent (no identity — ADR-017 step 4).
    if (this._lastState) {
      this._lastState.stages[stage] = {
        ...this._lastState.stages[stage],
        status: "deferred",
      };
      this._onStateChanged.fire(this._lastState);
    }
  }

  /**
   * Signal that a full pipeline run has terminated (success, failure, or
   * cancellation). Routes to the Go IPC layer, which emits the platform's
   * terminal `pipeline_done` event so the live Pipelines view transitions the
   * run from 'running' to 'complete'/'failed'. Fire-and-forget — telemetry must
   * never block or fail the run. The Go side resolves the run's stable UUID and
   * filters `stagesRun` to the platform's canonical stage set.
   */
  async notifyPipelineComplete(result: {
    success: boolean;
    totalDurationMs: number;
    stagesRun: string[];
    /**
     * #266: true when the run's PR was forge-confirmed MERGED. The Go
     * notifyComplete handler uses this to record a merged run as complete even
     * if a late per-stage kill reported failure at pr-merge.
     */
    prMerged?: boolean;
    /**
     * #305: true when pickup DEFERRED because the issue's native blockedBy
     * dependencies are still open. Tells the Go notifyComplete handler to book
     * the run as a non-failure deferral — outcome="cancelled",
     * outcome_type="deferred", NO terminal_failure_kind — rather than
     * failed/subagent_crash.
     */
    deferred?: boolean;
    /**
     * #297/#309: per-stage execution-path decisions
     * ("deterministic" | "llm") the orchestrator's stageExecutionPaths map
     * captured for the run. The Go notifyComplete handler replays these onto
     * the run's RuntimeState so `execution_path` lands on the authoritative
     * history stage record — the Go runtime never observed these dogfood-path
     * decisions otherwise.
     */
    stageExecutionPaths?: Record<string, string>;
    /**
     * #297/#309: per-stage punt reasons, keyed by stage, for stages whose
     * deterministic-first hook declined and fell through to the LLM path. Only
     * present alongside stageExecutionPaths[stage]==="llm". Replayed onto the
     * RuntimeState so `punt_reason` lands on the history stage record.
     */
    stagePuntReasons?: Record<string, string>;
    /**
     * #1329: the raw failure text when `success` is false. The Go
     * notifyComplete handler persists it as the run record's
     * terminal_failure_detail and — when no stage ever exited — writes the
     * `pre-dispatch` exit record from it. Without it a failure before the
     * first stage records only the generic `subagent_crash` kind.
     */
    failureDetail?: string;
    /**
     * #3269: the typed pipeline-start refusal (`PipelineRunResult.startRefusal`).
     * Go books "issue-closed" as issue_closed, not a crash.
     */
    startRefusal?: string;
    /**
     * #3487: the run was booked a partial-delivery no-op
     * (`PipelineRunResult.partialNoOp`). Go books it cancelled / no_op.
     */
    partialNoOp?: boolean;
  }): Promise<void> {
    // A terminal claim needs a run to close (Decision 3's terminal class), so
    // an identity-less service has nothing to claim and sends nothing — the
    // release below is a no-op for the same reason (ADR-017 step 4).
    const runId = this.wireIdentityOrSkip("pipeline.notifyComplete");
    if (runId === null) return;
    try {
      // The pre-flight estimate, forwarded so it lands on the DURABLE run
      // record (#1213). It has only ever lived in pipeline_meta, which is
      // per-run ephemeral state discarded when the run ends — so "is the
      // estimate getting better?" was a question nothing on disk could answer,
      // and a 4.4x miss was noticed by reading Slack rather than telemetry.
      //
      // Sent only when the gate actually estimated. Absent means NOT
      // ESTIMATED; a zero here would become a division by zero in the
      // accuracy report, or worse, a 0-cost "perfect" prediction.
      const meta = this._lastState?.pipeline_meta;
      await this.ipc.call("pipeline.notifyComplete", {
        repo: this.runRepo,
        issueNumber: this.issueNumber ?? 0,
        success: result.success,
        totalDurationMs: Math.max(0, Math.round(result.totalDurationMs)),
        stagesRun: result.stagesRun,
        prMerged: result.prMerged ?? false,
        deferred: result.deferred ?? false,
        stageExecutionPaths: result.stageExecutionPaths ?? {},
        stagePuntReasons: result.stagePuntReasons ?? {},
        ...(result.failureDetail ? { failureDetail: result.failureDetail } : {}),
        ...(result.startRefusal ? { startRefusal: result.startRefusal } : {}),
        ...(result.partialNoOp ? { partialNoOp: true } : {}),
        ...(meta?.budget_estimate_source
          ? {
              budgetEstimateUsd: meta.budget_estimate_usd ?? 0,
              budgetEstimateSource: meta.budget_estimate_source,
              budgetEstimateProvider: meta.budget_estimate_provider ?? "",
              budgetCeilingUsd: meta.budget_ceiling_usd ?? 0,
            }
          : {}),
        runId,
        ...this.visibilityParam(),
      } satisfies NotifyCompleteParams);
    } catch (err) {
      // IPC not connected — telemetry is best-effort; the run's outcome is
      // still recorded locally in history JSONL and uploaded separately.
      handleIpcRejection({
        method: "pipeline.notifyComplete",
        runId,
        err,
        logger: this.rejectionLogger,
      });
    } finally {
      // The terminal claim has been made (or refused). Either way this run is
      // over on this side, so the identity is released — a service still
      // holding a completed run's id would refuse the next `beginRun` for the
      // same issue (ADR-017 Decision 10). Released AFTER the send, never
      // before: the send is the only place the identity is still needed.
      //
      // KEYED on the id captured BEFORE the await. `firePipelineComplete`
      // calls this fire-and-forget, so the IPC round trip above can outlive
      // the successor's `clearPipeline()` + `beginRun()`; an un-keyed release
      // here would null the SUCCESSOR's identity.
      this.endRun(runId);
    }
  }

  /**
   * Merge enrichment metadata into the pipeline state.
   * Called by HeadlessOrchestrator at key lifecycle points (pre-flight,
   * post-routing, post-planning, epic context) so downstream consumers
   * like DiscordService can surface richer information.
   */
  /**
   * Tell Go the run's PR merged (#2730), so `autonomous status` reads a run in
   * post-merge follow-up as that. Best-effort: this is a display fact, and the
   * ground truth reaches Go through notifyComplete either way.
   */
  async notifyPrMerged(prNumber: number): Promise<void> {
    const runId = this.wireIdentityOrSkip("pipeline.notifyStageProgress", "pr-merge");
    if (runId === null) return;
    try {
      await this.ipc.call("pipeline.notifyStageProgress", {
        repo: this.runRepo,
        issueNumber: this.issueNumber ?? 0,
        stage: "pr-merge",
        mergedPr: prNumber,
        runId,
      } satisfies NotifyStageProgressParams);
    } catch (err) {
      console.debug("[PipelineStateService] notifyPrMerged failed (best-effort)", err);
    }
  }

  /**
   * The run's pre-flight estimate (#3455), returned for the FIRST `running`
   * transition only so Go copies it onto the run's first `stage_started`
   * platform event exactly once. Empty when no estimate was computed or the
   * run is unpriced: an absent estimate is omitted, never sent as 0.
   */
  private preFlightEstimateOnce(): Pick<
    NotifyStageTransitionParams,
    "estimatedCostUsd" | "estimateBasis"
  > {
    if (this.preFlightEstimateSent) return {};
    const meta = this._lastState?.pipeline_meta;
    const cost = meta?.budget_estimate_usd;
    const basis = meta?.budget_estimate_source;
    if (cost === undefined || !Number.isFinite(cost) || !basis || basis === "unpriced") {
      return {};
    }
    this.preFlightEstimateSent = true;
    return { estimatedCostUsd: cost, estimateBasis: basis.slice(0, 40) };
  }

  setMeta(meta: Partial<PipelineMeta>): void {
    if (!this._lastState) return;
    this._lastState.pipeline_meta = {
      ...this._lastState.pipeline_meta,
      ...meta,
    };
    this._onStateChanged.fire(this._lastState);
  }

  /**
   * Announce that the run is terminal and its final metadata is complete
   * (#1127). Called from the orchestrator's single pipeline-completion funnel,
   * after the post-run enrichment writes (`setMeta`) have all landed.
   *
   * This is a signal, not a mutation: it carries the state as it finally
   * stands so subscribers can render it without racing another write.
   */
  finalizeRun(): void {
    this._onRunFinalized.fire(this._lastState);
  }

  async clearPipeline(): Promise<void> {
    this._lastState = null;
    this.bookedStageUsage.clear();
    // Clearing the pipeline ends the run this service was speaking for
    // (ADR-017 Decision 10) — otherwise the next dispatch of the same issue
    // hits the not-ambient refusal against a run nobody is executing. Reads
    // the installed id and releases THAT one: the keyed release has no
    // un-keyed overload, and there is no await between the read and the
    // release, so it cannot target a successor.
    const installed = this.runId;
    if (installed !== null) this.endRun(installed);
    this._onStateChanged.fire(null);
  }

  /**
   * Persist the pause to Go.
   *
   * REFUSES WITH NO IDENTITY INSTALLED. `setPaused` is three defects in one
   * call today (ADR-017 Decision 10 / F9): it mints a runtime with no repo and
   * no RunID, so the next real dispatch adopts an identity-less stub; it can
   * write a snapshot read at T over a LIVE SUCCESSOR's runtime, rolling back
   * every stage booked in between; and the unattributed entry pins the issue
   * against #44 forever. Requiring `runId` + `repo` + `issueNumber` kills all
   * three, and an emitter that cannot name the run it is pausing has nothing
   * safe to send — so it sends nothing and says so.
   */
  /**
   * @returns `true` when the pause reached Go and will survive a reload;
   *   `false` when it is in-memory only. Callers MUST NOT report an
   *   unqualified success on `false` — see {@link sendPaused}.
   */
  async pausePipeline(): Promise<boolean> {
    if (this._lastState) {
      this._lastState.paused = true;
      this._onStateChanged.fire(this._lastState);
    }
    return this.sendPaused(true);
  }

  /** @returns `true` when the resume was persisted to Go. @see pausePipeline */
  async resumePipeline(): Promise<boolean> {
    if (this._lastState) {
      this._lastState.paused = false;
      this._onStateChanged.fire(this._lastState);
    }
    return this.sendPaused(false);
  }

  /**
   * @returns whether the pause state was PERSISTED to Go. `false` means the
   *   in-memory flag moved and nothing else did — the run is paused for this
   *   session and the pause is lost on reload. The command layer says so out
   *   loud rather than claiming an unqualified success, because #239's whole
   *   point is cross-session recovery.
   */
  private async sendPaused(paused: boolean): Promise<boolean> {
    const runId = this.runId;
    if (runId === null || this.issueNumber === null) {
      (this.rejectionLogger ?? console).warn(
        `pipeline.setPaused skipped — no run identity installed (ADR-017 Decision 10). ` +
          `The in-memory pause flag is set; nothing was written to Go.`,
        { issueNumber: this.issueNumber, paused }
      );
      return false;
    }
    try {
      await this.ipc.call("pipeline.setPaused", {
        issueNumber: this.issueNumber,
        paused,
        repo: this.runRepo,
        runId,
      } satisfies SetPausedParams);
      return true;
    } catch (err) {
      // Non-critical: in-memory flag still set; UI still updates
      handleIpcRejection({
        method: "pipeline.setPaused",
        runId,
        err,
        logger: this.rejectionLogger,
      });
      return false;
    }
  }

  // -------------------------------------------------------------------------
  // Phase tracking — routed to Go IPC
  // -------------------------------------------------------------------------

  async startPhase(
    stage: string,
    phaseName: string,
    total: number,
    registryIndex?: number
  ): Promise<void> {
    // Always update local state and fire events immediately so the tree
    // view shows phase progress without depending on the IPC round-trip
    // (TS → Go → phase.start event → TS). The IPC notification to Go is
    // best-effort — it keeps Go's RuntimeState in sync but the UI must
    // not depend on the event coming back.
    if (this._lastState) {
      const stageState = this._lastState.stages[stage];
      if (stageState) {
        const phases = stageState.phases ?? [];
        if (!phases.some((p) => p.name === phaseName)) {
          phases.push({
            name: phaseName,
            // #1008: the phase's position in its stage, from the registry —
            // NOT `phases.length`, which counted how many phases happened to
            // have been recorded so far. The tree view renders a phase by
            // looking its name up in the registry, so a positional counter
            // guaranteed the record and the display disagreed whenever any
            // phase went unrecorded.
            index: registryIndex ?? phases.length,
            total,
            status: "running",
            started_at: new Date().toISOString(),
          });
        }
        stageState.phases = phases;
        stageState.current_phase = phaseName;
        stageState.total_phases = total;
      }
    }

    // The same registry index goes on the wire, so the durable record and the
    // local state cannot carry different numbers for one phase (#1008).
    const index =
      registryIndex ??
      this._lastState?.stages[stage]?.phases?.findIndex((p) => p.name === phaseName) ??
      0;

    this._onPhaseStart.fire({
      stage,
      phase: phaseName,
      index,
      total,
      totalPhases: total,
      issueNumber: this.issueNumber ?? undefined,
    });
    if (this._lastState) {
      this._onStateChanged.fire(this._lastState);
    }

    // Best-effort IPC notification to keep Go's RuntimeState in sync. Local
    // state and events are already done above, so an identity-less service
    // simply stops here (ADR-017 step 4).
    const runId = this.wireIdentityOrSkip("pipeline.notifyPhaseTransition", stage);
    if (runId === null) return;
    this.ipc
      .call("pipeline.notifyPhaseTransition", {
        repo: this.runRepo,
        issueNumber: this.issueNumber ?? 0,
        stage,
        name: phaseName,
        index,
        total,
        eventType: "start",
        runId,
      } satisfies NotifyPhaseTransitionParams)
      .catch((err: unknown) => {
        // IPC failure is non-fatal — local state is already updated
        handleIpcRejection({
          method: "pipeline.notifyPhaseTransition",
          stage,
          runId,
          err,
          logger: this.rejectionLogger,
        });
      });
  }

  async completePhase(stage: string, phaseName: string, total: number): Promise<void> {
    // Always update local state and fire events immediately (same rationale
    // as startPhase — UI must not depend on IPC round-trip).
    let phaseIndex = 0;
    if (this._lastState) {
      const stageState = this._lastState.stages[stage];
      if (stageState?.phases) {
        const phase = stageState.phases.find((p) => p.name === phaseName && p.status === "running");
        if (phase) {
          phase.status = "complete";
          phase.completed_at = new Date().toISOString();
          phaseIndex = phase.index ?? 0;
        }
      }
    }

    this._onPhaseComplete.fire({
      stage,
      phase: phaseName,
      index: phaseIndex,
      total,
      totalPhases: total,
      issueNumber: this.issueNumber ?? undefined,
    });
    if (this._lastState) {
      this._onStateChanged.fire(this._lastState);
    }

    // Best-effort IPC notification to keep Go's RuntimeState in sync. Local
    // state and events are already done above, so an identity-less service
    // simply stops here (ADR-017 step 4).
    const runId = this.wireIdentityOrSkip("pipeline.notifyPhaseTransition", stage);
    if (runId === null) return;
    this.ipc
      .call("pipeline.notifyPhaseTransition", {
        repo: this.runRepo,
        issueNumber: this.issueNumber ?? 0,
        stage,
        name: phaseName,
        index: phaseIndex,
        total,
        eventType: "complete",
        runId,
      } satisfies NotifyPhaseTransitionParams)
      .catch((err: unknown) => {
        // IPC failure is non-fatal — local state is already updated
        handleIpcRejection({
          method: "pipeline.notifyPhaseTransition",
          stage,
          runId,
          err,
          logger: this.rejectionLogger,
        });
      });
  }

  async skipPhase(
    stage: string,
    phaseName: string,
    total: number,
    registryIndex?: number,
    reason?: string
  ): Promise<void> {
    return this.recordTerminalPhase(stage, phaseName, total, "skipped", registryIndex, reason);
  }

  /**
   * Record a phase the stage never reported (#1246).
   *
   * This is the end-of-stage back-fill, and it is deliberately NOT
   * `skipPhase`. A skip asserts the stage decided not to run the phase; this
   * asserts only that nothing was ever said about it. feature-dev's markers
   * are unconditional in the skill and the model emits them in ~11% of runs,
   * so the back-fill's silence is about telemetry, never about intent —
   * writing "skipped" for it told operators fourteen phases were deliberately
   * skipped on a run whose gate record and session log prove two of them ran.
   */
  /**
   * Record a phase the run advanced BEYOND without ever reporting it (#1924).
   *
   * Not `markPhaseUnreported`: that is the end-of-stage back-fill and asserts
   * only that nothing was ever said. This asserts more — the run was observed
   * at a LATER phase, and phases are ordered, so it demonstrably moved past
   * this one, and it can be said live rather than at stage end.
   *
   * Not `completePhase` either: the phase was never seen to run, so claiming a
   * completion would manufacture evidence. Between the two by design.
   */
  async markPhasePassed(
    stage: string,
    phaseName: string,
    total: number,
    registryIndex?: number
  ): Promise<void> {
    return this.recordTerminalPhase(stage, phaseName, total, "passed", registryIndex);
  }

  async markPhaseUnreported(
    stage: string,
    phaseName: string,
    total: number,
    registryIndex?: number
  ): Promise<void> {
    return this.recordTerminalPhase(stage, phaseName, total, "unreported", registryIndex);
  }

  /**
   * Record an outcome the runner PROVED from the stage's artifacts after it
   * exited (#1887) — the `nightgauge phase reconcile` verdicts. Returns
   * whether it wrote anything.
   *
   * Mirrors Go's `RuntimeState.ObservePhase`. Every record that carries
   * evidence keeps its outcome: a marker, an inference result, a skip, a pass,
   * a fail. The one record it replaces is `unreported`, because the
   * end-of-stage back-fill writes that before the stage gate has ruled, and so
   * before any proof exists. Leaving it would discard the proof.
   */
  async observePhase(
    stage: string,
    phaseName: string,
    total: number,
    registryIndex: number,
    status: "complete" | "skipped"
  ): Promise<boolean> {
    if (!this._lastState) return false;
    const stageState = this._lastState.stages[stage];
    if (!stageState) return false;
    const phases = stageState.phases ?? [];
    const existing = phases.find((p) => p.name === phaseName);
    if (existing && existing.status !== "unreported") return false;
    const now = new Date().toISOString();
    if (existing) {
      existing.status = status;
      existing.completed_at = now;
    } else {
      phases.push({ name: phaseName, index: registryIndex, total, status, completed_at: now });
    }
    stageState.phases = phases;
    stageState.total_phases = total;
    this._onStateChanged.fire(this._lastState);
    this.notifyPhaseTransition(stage, phaseName, registryIndex, total, "observed", status);
    return true;
  }

  /**
   * Shared body for the terminal, append-only phase outcomes (skip /
   * unreported / passed). Idempotent on name: a phase that already carries ANY status
   * wins, because it carries evidence this back-fill does not.
   */
  private async recordTerminalPhase(
    stage: string,
    phaseName: string,
    total: number,
    status: "skipped" | "unreported" | "passed",
    registryIndex?: number,
    reason?: string
  ): Promise<void> {
    if (!this._lastState) return;
    const stageState = this._lastState.stages[stage];
    if (!stageState) return;
    const phases = stageState.phases ?? [];
    if (phases.some((p) => p.name === phaseName)) return;
    phases.push({
      name: phaseName,
      index: registryIndex ?? phases.length,
      total,
      status,
      ...(reason !== undefined ? { reason } : {}),
    });
    stageState.phases = phases;
    stageState.total_phases = total;
    this._onStateChanged.fire(this._lastState);

    // #1026: this used to stop here. Local state and the view knew about the
    // skip; the durable record never did, so the GUI and the run record could
    // not agree — which is the disagreement the epic set out to end.
    this.notifyPhaseTransition(
      stage,
      phaseName,
      registryIndex ?? phases.length - 1,
      total,
      status === "skipped" ? "skip" : status === "passed" ? "passed" : "unreported"
    );
  }

  async failPhase(stage: string, phaseName: string, error: string, total: number): Promise<void> {
    // #1026: this was an empty body with a live caller, so a phase that FAILED
    // was indistinguishable from one still running — feature-dev left
    // sync-project-status in "running" for twenty-four minutes.
    if (this._lastState) {
      const stageState = this._lastState.stages[stage];
      if (stageState) {
        const phases = stageState.phases ?? [];
        const running = [...phases].reverse().find((p) => p.name === phaseName);
        if (running) {
          running.status = "failed";
          running.error = error;
        } else {
          phases.push({ name: phaseName, index: phases.length, total, status: "failed", error });
        }
        stageState.phases = phases;
        stageState.total_phases = total;
        this._onStateChanged.fire(this._lastState);
      }
    }
    this.notifyPhaseTransition(stage, phaseName, -1, total, "fail");
  }

  /**
   * The one place a phase transition goes on the wire.
   *
   * startPhase and completePhase each carried their own copy of this call;
   * skipPhase carried none and failPhase had no body at all (#1026). Extracting
   * it means a new transition type cannot be added to the local state and
   * forgotten on the wire, which is precisely how "skipped" came to be a status
   * the record advertised and no writer ever produced.
   */
  private notifyPhaseTransition(
    stage: string,
    phaseName: string,
    index: number,
    total: number,
    eventType: "skip" | "unreported" | "fail" | "passed" | "observed",
    status?: "complete" | "skipped"
  ): void {
    const runId = this.wireIdentityOrSkip("pipeline.notifyPhaseTransition", stage);
    if (runId === null) return;
    this.ipc
      .call("pipeline.notifyPhaseTransition", {
        repo: this.runRepo,
        issueNumber: this.issueNumber ?? 0,
        stage,
        name: phaseName,
        index,
        total,
        eventType,
        ...(status !== undefined ? { status } : {}),
        runId,
      } satisfies NotifyPhaseTransitionParams)
      .catch((err: unknown) => {
        handleIpcRejection({
          method: "pipeline.notifyPhaseTransition",
          stage,
          runId,
          err,
          logger: this.rejectionLogger,
        });
      });
  }

  // -------------------------------------------------------------------------
  // Compatibility accessors
  // -------------------------------------------------------------------------

  isPaused(): boolean {
    return this._lastState?.paused ?? false;
  }

  /**
   * Whether the run has loaded state, which is where pausePipeline() sets
   * the paused flag: without it a pause has nothing to hold the run with.
   */
  hasRunState(): boolean {
    return this._lastState !== null;
  }

  getExecutionMode(): StageExecutionMode {
    return "headless";
  }

  setExecutionMode(_mode: StageExecutionMode): void {}

  setStageExecutionMode(
    _stageOrMode: string | StageExecutionMode,
    _mode?: StageExecutionMode
  ): void {}

  getBaseBranch(): string | null {
    return this._lastState?.base_branch ?? null;
  }

  setBaseBranch(branch: string): void {
    if (this._lastState) {
      this._lastState.base_branch = branch;
      this._onStateChanged.fire(this._lastState);
    }
  }

  getActiveIssueBlockingPickup(): number | null {
    return this._lastState?.issue_number ?? null;
  }

  async validateStageTransition(
    _stage: string | number,
    _fromStage?: string | number
  ): Promise<StageTransitionResult> {
    return { valid: true, allowed: true };
  }

  async updateTokens(update: TokenUsageUpdate): Promise<void> {
    if (!this._lastState) return;
    if (
      (update.inputTokens ?? 0) === 0 &&
      (update.outputTokens ?? 0) === 0 &&
      (update.cacheReadTokens ?? 0) === 0 &&
      (update.cacheCreationTokens ?? 0) === 0 &&
      (update.costUsd ?? 0) === 0 &&
      !((update.peakStepInputTokens ?? 0) > 0) &&
      !((update.contextWindowTokens ?? 0) > 0) &&
      update.compactionCount === undefined
    ) {
      return;
    }
    if (!this._lastState.tokens) {
      this._lastState.tokens = { input: 0, output: 0 };
    }
    // Update per-stage token data so tree view displays costs
    if (update.stage) {
      if (!this._lastState.tokens.per_stage) {
        this._lastState.tokens.per_stage = {};
      }
      const existing = this._lastState.tokens.per_stage[update.stage];
      this._lastState.tokens.per_stage[update.stage] = {
        input: (existing?.input ?? 0) + (update.inputTokens ?? 0),
        output: (existing?.output ?? 0) + (update.outputTokens ?? 0),
        cost_usd: (existing?.cost_usd ?? 0) + (update.costUsd ?? 0),
        cache_read: (existing?.cache_read ?? 0) + (update.cacheReadTokens ?? 0),
        cache_creation: (existing?.cache_creation ?? 0) + (update.cacheCreationTokens ?? 0),
        ...(update.cacheCreation5mTokens !== undefined || existing?.cache_creation_5m !== undefined
          ? {
              cache_creation_5m:
                (existing?.cache_creation_5m ?? 0) + (update.cacheCreation5mTokens ?? 0),
            }
          : {}),
        ...(update.cacheCreation1hTokens !== undefined || existing?.cache_creation_1h !== undefined
          ? {
              cache_creation_1h:
                (existing?.cache_creation_1h ?? 0) + (update.cacheCreation1hTokens ?? 0),
            }
          : {}),
        // Issue #3228: stamp the cost_source label. Last write wins per stage —
        // within a single stage all chunks resolve via the same accumulator,
        // so they all carry the same source value.
        cost_source: update.costSource ?? existing?.cost_source,
        // Context-window telemetry (#1668): the peak is a max, never a sum.
        ...((update.peakStepInputTokens ?? 0) > 0 || existing?.peak_step_input_tokens !== undefined
          ? {
              peak_step_input_tokens: Math.max(
                existing?.peak_step_input_tokens ?? 0,
                update.peakStepInputTokens ?? 0
              ),
            }
          : {}),
        ...((update.contextWindowTokens ?? 0) > 0
          ? { context_window_tokens: update.contextWindowTokens }
          : existing?.context_window_tokens !== undefined
            ? { context_window_tokens: existing.context_window_tokens }
            : {}),
        ...(update.compactionCount !== undefined && update.compactionCount >= 0
          ? { compaction_count: update.compactionCount }
          : existing?.compaction_count !== undefined
            ? { compaction_count: existing.compaction_count }
            : {}),
      };
    }
    // Update totals (HeadlessOrchestrator sends deltas, so accumulate)
    this._lastState.tokens.input = (this._lastState.tokens.input ?? 0) + (update.inputTokens ?? 0);
    this._lastState.tokens.output =
      (this._lastState.tokens.output ?? 0) + (update.outputTokens ?? 0);
    this._lastState.tokens.total_output = this._lastState.tokens.output;
    this._lastState.tokens.total_cache_read =
      (this._lastState.tokens.total_cache_read ?? 0) + (update.cacheReadTokens ?? 0);
    // total_input follows the Go scheduler convention: COMBINED (raw input +
    // cache reads), not an alias of the non-cached input accumulator. See
    // DiscordService's cache-hit-rate denominator comment and #193.
    this._lastState.tokens.total_input =
      this._lastState.tokens.input + this._lastState.tokens.total_cache_read;
    this._lastState.tokens.total_cache_creation =
      (this._lastState.tokens.total_cache_creation ?? 0) + (update.cacheCreationTokens ?? 0);
    this._lastState.tokens.estimated_cost_usd =
      (this._lastState.tokens.estimated_cost_usd ?? 0) + (update.costUsd ?? 0);

    // Accumulate into per_issue (never resets mid-stage)
    const prevIssue = this._lastState.tokens.per_issue ?? {
      input: 0,
      output: 0,
      cache_read: 0,
      cache_creation: 0,
      cost_usd: 0,
    };
    this._lastState.tokens.per_issue = {
      input: prevIssue.input + (update.inputTokens ?? 0),
      output: prevIssue.output + (update.outputTokens ?? 0),
      cache_read: prevIssue.cache_read + (update.cacheReadTokens ?? 0),
      cache_creation: prevIssue.cache_creation + (update.cacheCreationTokens ?? 0),
      cost_usd: prevIssue.cost_usd + (update.costUsd ?? 0),
    };

    this._onTokenUsageUpdated.fire({
      stage: update.stage,
      inputTokens: update.inputTokens ?? 0,
      outputTokens: update.outputTokens ?? 0,
      cacheReadTokens: update.cacheReadTokens ?? 0,
      cacheCreationTokens: update.cacheCreationTokens ?? 0,
      costUsd: update.costUsd ?? 0,
      issueNumber: this._lastState?.issue_number,
    });
    this._onStateChanged.fire(this._lastState);
  }

  isPipelineComplete(_state?: PipelineState): boolean {
    const s = _state ?? this._lastState;
    if (!s) return false;
    const stages = Object.values(s.stages);
    return (
      stages.length > 0 && stages.every((st) => st.status === "complete" || st.status === "skipped")
    );
  }

  getCurrentIssueNumber(): Promise<number | null> {
    return Promise.resolve(this._lastState?.issue_number ?? null);
  }

  // -------------------------------------------------------------------------
  // State mutation no-ops — Go binary handles via IPC
  // -------------------------------------------------------------------------

  async recoverFromCrash(): Promise<void> {}
  async reconcileWithGitHub(): Promise<void> {}
  async cleanOrphanedFiles(_maxAgeHours: number): Promise<{ cleaned: string[]; errors: string[] }> {
    return { cleaned: [], errors: [] };
  }
  setContextLoader(_loader: unknown): void {}
  setOutcomeType(outcome: PipelineOutcomeType): void {
    // HeadlessOrchestrator calls this when the pipeline finishes.
    // Must update _lastState and fire onStateChanged so DiscordService
    // can send the final completion PATCH with the outcome status.
    if (this._lastState) {
      this._lastState.outcome_type = outcome;
      this._onStateChanged.fire(this._lastState);
    }
  }
  async setStageContextFileSize(_stage: string, _sizeBytes: number): Promise<void> {}
  async recordModelEscalation(
    _record: import("../schemas/pipelineState").ModelEscalationRecord
  ): Promise<void> {}
  async recordProactiveEscalation(
    _record: import("../schemas/pipelineState").ProactiveEscalationRecord
  ): Promise<void> {}
  /**
   * Persist one backtrack in Go's run record through `pipeline.recordBacktrack`
   * (#3081). The TS PipelineState is rebuilt from Go snapshots, so a backtrack
   * held only here was lost; Go appends it to the run and the history record
   * carries it as `backtracks`. Go also un-books the stages the rewind repeats
   * (#2844). Best-effort: a refusal is logged and swallowed.
   */
  async recordBacktrack(
    record: import("../schemas/pipelineState").BacktrackRecord,
    _intermediateStages?: string[]
  ): Promise<void> {
    const runId = this.wireIdentityOrSkip("pipeline.recordBacktrack", record.from_stage);
    if (runId === null) return;
    try {
      await this.ipc.call("pipeline.recordBacktrack", {
        repo: this.runRepo,
        issueNumber: this.issueNumber ?? 0,
        fromStage: record.from_stage,
        toStage: record.to_stage,
        signalType: record.signal_type,
        reason: record.rationale,
        runId,
      });
    } catch (err) {
      handleIpcRejection({
        method: "pipeline.recordBacktrack",
        stage: record.from_stage,
        runId,
        err,
        logger: this.rejectionLogger,
      });
    }
  }
  async batchUpdate(_updater: (state: PipelineState) => PipelineState): Promise<void> {}
  // recordExecutionOutcome was removed in #304. It returned {success:true}
  // unconditionally — the same value a real recording would return — so its two
  // callers in HeadlessOrchestrator logged success and wrote nothing, for years.
  // The learning/calibration corpus for this path is written by the Go side of
  // pipeline.notifyComplete (internal/ipc/server.go); complexity-model
  // calibration is written by PostPipelineAnalyzer. Do not add a TS-side
  // outcome writer back here.
  async setLabels(_labels: string[]): Promise<void> {}
  /**
   * Publish a tool call (with its result, when known) to `onToolCallRecorded`.
   * The pipeline tree reads fix commits and failing checks from these results
   * (#1897). This was a no-op stub, so the event never fired.
   */
  recordToolCall(event: ToolCallRecordedEvent): void {
    this._onToolCallRecorded.fire(event);
  }

  async clearRetrying(stage: string): Promise<void> {
    if (this._lastState?.stages[stage]) {
      this._lastState.stages[stage].is_retrying = false;
      this._lastState.stages[stage].next_retry_at = undefined;
      this._onStateChanged.fire(this._lastState);
    }
  }

  // -------------------------------------------------------------------------
  // Resume / interrupted pipeline support
  // -------------------------------------------------------------------------

  getInterruptedPipelineInfo(): {
    issueNumber: number;
    title: string;
    branch: string;
    lastCompletedStage: string;
    interruptedStage?: string;
    nextResumeStage?: string;
    stagesCompleted?: string[];
    stagesRemaining?: string[];
  } | null {
    return null;
  }

  async prepareForResume(): Promise<void> {}

  // -------------------------------------------------------------------------
  // Event subscription from Go binary
  // -------------------------------------------------------------------------

  /**
   * Decide whether an inbound event belongs to THIS service (ADR-017
   * Decision 6, F19).
   *
   * When both sides have an id, strict equality decides — that is what stops a
   * dead run's late event from repainting its live successor's state, which
   * the issue-number pre-filter cannot tell apart. The strict arm is
   * CONJUNCTIVE: the issue number must still agree, because the local IPC
   * socket is unauthenticated (ADR-015) and the id is written in cleartext to
   * `runtime-{issue}-{runId}.json` — two independent facts agreeing costs
   * nothing on the happy path and never loses the pre-filter the old code
   * applied unconditionally.
   *
   * When either side has none, fall back to today's issue-number pre-filter
   * and COUNT it: an event with no id must never be dropped, because a
   * strict-equality filter can never be the reason a dashboard slot goes dark
   * (C9, fail-open on a UX surface).
   *
   * `eventRunId` MUST come from the ENVELOPE. Post-re-key the nested
   * `state.runId` is the same value, but reading it here would re-establish
   * the habit that dropped every real event while the server minted its own
   * id (see {@link GoRuntimeState.runId}).
   *
   * The run-bearing envelopes are stamped now (ADR-017 step 4), so the strict
   * arm is the ordinary path and `emptyIdFallbackCount` measures what is
   * LEFT: the scheduler's `stage.start` / `stage.complete` pair, which carries
   * no id, and any service constructed before its run installed one.
   */
  private acceptsEvent(eventRunId: string, eventIssueNumber: number): boolean {
    if (this.runId && eventRunId) {
      return (
        eventRunId === this.runId &&
        (this.issueNumber === null || eventIssueNumber === this.issueNumber)
      );
    }
    if (this.issueNumber !== null && eventIssueNumber !== this.issueNumber) {
      return false;
    }
    this.emptyIdFallbackCount += 1;
    console.debug(
      `[PipelineStateService] event applied via issue-number fallback (no run id on one side)`,
      {
        issueNumber: eventIssueNumber,
        myRunId: this.runId,
        eventRunId: eventRunId || null,
        fallbackCount: this.emptyIdFallbackCount,
      }
    );
    return true;
  }

  private subscribeToEvents(): void {
    this.disposables.push(
      this.ipc.on("pipeline.stateChanged", (data: unknown) => {
        const d = data as {
          issueNumber: number;
          repo: string;
          /**
           * Run identity of the EMITTING RUN (ADR-017 Decision 6). STAMPED:
           * every `pipeline.stateChanged` emitter in `internal/ipc/server.go`
           * — the scheduler's `OnStateChanged`, the transition handler and
           * `setPaused` — carries the RESOLVED identity, so this event takes
           * the strict arm of {@link acceptsEvent} whenever this service holds
           * one too. Still optional on the type because the empty-id fallback
           * must stay reachable: a filter may never be the reason a dashboard
           * slot goes dark (C9).
           *
           * Deliberately NOT defaulted to `state.runId`: post-re-key the two
           * agree, but defaulting would re-introduce the "compare against the
           * nested snapshot" habit that dropped every real event while the
           * server minted its own id.
           */
          runId?: string;
          // Go RuntimeState has a different shape than PipelineState — see GoRuntimeState above.
          state: GoRuntimeState;
        };
        if (!this.acceptsEvent(d.runId ?? "", d.issueNumber)) {
          return;
        }

        // Convert Go RuntimeState to TypeScript PipelineState format.
        // Go sends: { issueNumber, stage, completedStages, skippedStages, stageErrors, ... }
        // TS expects: { issue_number, stages: { "stage-name": { status, ... } }, ... }
        const goState = d.state;
        const stages: PipelineState["stages"] = {};

        // Group Go's authoritative phase history per stage (Issue #3415).
        // _lastState may be empty (extension reload, first subscription after a
        // stage finished) — Go ships PhaseHistory in every snapshot, so use it
        // as the source of truth and fall back to in-memory accumulation when
        // Go didn't include it (older binaries, partial snapshots).
        const phasesByStage = new Map<
          string,
          { phases: StagePhase[]; current_phase?: string; total_phases?: number }
        >();
        if (Array.isArray(goState.phaseHistory)) {
          for (const p of goState.phaseHistory) {
            let entry = phasesByStage.get(p.stage);
            if (!entry) {
              entry = { phases: [], total_phases: p.total };
              phasesByStage.set(p.stage, entry);
            }
            entry.phases.push({
              name: p.name,
              index: p.index,
              total: p.total,
              status: p.status as StagePhase["status"],
              started_at: p.startedAt,
              completed_at: p.completedAt,
            });
            entry.total_phases = p.total || entry.total_phases;
            if (p.status === "running") {
              entry.current_phase = p.name;
            }
          }
        }
        const phaseCarryForward = (stage: string): Partial<ExtendedStageState> => {
          const fromGo = phasesByStage.get(stage);
          if (fromGo && fromGo.phases.length > 0) {
            return {
              phases: fromGo.phases,
              current_phase: fromGo.current_phase,
              total_phases: fromGo.total_phases,
            };
          }
          const prev = this._lastState?.stages[stage];
          if (prev?.phases) {
            return {
              phases: prev.phases,
              current_phase: prev.current_phase,
              total_phases: prev.total_phases,
            };
          }
          return {};
        };
        // Issue #3419: when a stage transitions to a terminal status, any
        // phase still in `status: "running"` is logically wrong — a phase
        // can't outlive its stage. The phase tracker's normal completion
        // path (next phase starts → previous closes) doesn't fire for the
        // terminal phase of the terminal stage (e.g. self-assessment on
        // pr-merge), and Go never emits a phase:complete marker for the
        // last phase. Without this sweep, the stage list shows an orphan
        // spinner indefinitely. Mirrors the per-phase reconciliation done
        // by priorStageReconcile when the next stage starts.
        const sealPhases = (
          stage: string,
          terminalStatus: "complete" | "failed" | "skipped"
        ): Partial<ExtendedStageState> => {
          const carried = phaseCarryForward(stage);
          if (!carried.phases || carried.phases.length === 0) {
            return carried;
          }
          const completedAt = new Date().toISOString();
          let mutated = false;
          const sealed = carried.phases.map((p) => {
            if (p.status === "running") {
              mutated = true;
              return {
                ...p,
                status: terminalStatus as StagePhase["status"],
                completed_at: p.completed_at ?? completedAt,
              };
            }
            return p;
          });
          if (!mutated) return carried;
          return {
            ...carried,
            phases: sealed,
            // No phase is current once the stage has ended.
            current_phase: undefined,
          };
        };

        // Completed stages
        if (Array.isArray(goState.completedStages)) {
          for (const sr of goState.completedStages) {
            stages[sr.stage] = {
              status: "complete",
              startTime: sr.startedAt ? new Date(sr.startedAt).getTime() : undefined,
              endTime:
                sr.startedAt && sr.duration
                  ? new Date(sr.startedAt).getTime() + sr.duration / 1_000_000 // Go duration is in nanoseconds
                  : undefined,
              started_at: sr.startedAt,
              completed_at:
                sr.startedAt && sr.duration
                  ? new Date(
                      new Date(sr.startedAt).getTime() + sr.duration / 1_000_000
                    ).toISOString()
                  : undefined,
              // Carry forward phase data accumulated during execution.
              // Go's stateChanged snapshot lists timing in completedStages but
              // keeps phases in the flat phaseHistory array. Without this, the
              // phase count display ("16/16 phases") is wiped as soon as a
              // stage finishes — and on extension reload, lost permanently.
              // sealPhases also closes any trailing `running` phase so the
              // self-assessment spinner doesn't outlive the stage (#3419).
              ...sealPhases(sr.stage, "complete"),
            };
          }
        }

        // Skipped stages
        if (Array.isArray(goState.skippedStages)) {
          for (const name of goState.skippedStages) {
            stages[name] = {
              status: "skipped",
              ...sealPhases(name, "skipped"),
            };
          }
        }

        // Failed stages
        if (goState.stageErrors) {
          for (const [name, errMsg] of Object.entries(goState.stageErrors)) {
            stages[name] = {
              status: "failed",
              error: errMsg as string,
              ...sealPhases(name, "failed"),
            };
          }
        }

        // Currently running stage
        if (goState.stage && !stages[goState.stage] && !currentAttemptWasRewound(goState)) {
          stages[goState.stage] = {
            status: "running",
            startTime: goState.stageStart ? new Date(goState.stageStart).getTime() : Date.now(),
            started_at: goState.stageStart || new Date().toISOString(),
            // Preserve accumulated phase progress so stateChanged events don't
            // wipe phase counts mid-stage (Issue #3415: prefer Go's authoritative
            // phaseHistory; fall back to our in-memory accumulation for
            // older binaries or partial snapshots).
            ...phaseCarryForward(goState.stage),
          };
        }

        // Defense-in-depth: preserve terminal stages from the previous state
        // that the Go snapshot doesn't include. This handles the case where
        // Go's runtime was deleted and recreated (IsComplete threshold hit
        // before all HeadlessOrchestrator bookend stages finished), causing
        // the new runtime to lose history of earlier completed stages.
        // A `complete` stage Go lists as superseded was not lost: a rewind
        // un-booked it, so restoring it would undo that (#2844).
        if (
          this._lastState &&
          this._lastState.issue_number === (goState.issueNumber ?? d.issueNumber)
        ) {
          const superseded = new Set((goState.supersededStages ?? []).map((s) => s.stage));
          for (const [name, prev] of Object.entries(this._lastState.stages)) {
            if (prev.status === "complete" && superseded.has(name)) continue;
            if (
              !stages[name] &&
              (prev.status === "complete" || prev.status === "skipped" || prev.status === "failed")
            ) {
              stages[name] = prev;
            }
          }
        }

        const converted: PipelineState = {
          issue_number: goState.issueNumber ?? d.issueNumber,
          title: goState.title || this._lastState?.title || `Issue #${d.issueNumber}`,
          branch: goState.branch || this._lastState?.branch || "",
          stages,
          started_at: goState.startedAt || this._lastState?.started_at || new Date().toISOString(),
          tokens: {
            // Prefer Go's values when non-zero (Go-driven pipeline path).
            // When zero/undefined (TS HeadlessOrchestrator concurrent path),
            // preserve TS-accumulated values from updateTokens().
            // Issue #2249: Go stateChanged overwrote all token fields to 0.
            input:
              goState.inputTokens && goState.inputTokens > 0
                ? goState.inputTokens
                : (this._lastState?.tokens?.input ?? 0),
            output:
              goState.outputTokens && goState.outputTokens > 0
                ? goState.outputTokens
                : (this._lastState?.tokens?.output ?? 0),
            total_input:
              goState.inputTokens && goState.inputTokens > 0
                ? goState.inputTokens
                : (this._lastState?.tokens?.total_input ?? 0),
            total_output:
              goState.outputTokens && goState.outputTokens > 0
                ? goState.outputTokens
                : (this._lastState?.tokens?.total_output ?? 0),
            total_cache_read:
              goState.cacheReadTokens && goState.cacheReadTokens > 0
                ? goState.cacheReadTokens
                : (this._lastState?.tokens?.total_cache_read ?? 0),
            total_cache_creation:
              goState.cacheCreationTokens && goState.cacheCreationTokens > 0
                ? goState.cacheCreationTokens
                : (this._lastState?.tokens?.total_cache_creation ?? 0),
            estimated_cost_usd:
              goState.totalCostUsd && goState.totalCostUsd > 0
                ? goState.totalCostUsd
                : (this._lastState?.tokens?.estimated_cost_usd ?? 0),
            // Preserve per_stage data accumulated by updateTokens() / stage.complete
            per_stage: this._lastState?.tokens?.per_stage,
            // Preserve per_issue accumulator — never overwritten by Go snapshots
            per_issue: this._lastState?.tokens?.per_issue,
          },
          execution_mode: this._lastState?.execution_mode ?? "headless",
          // Preserve fields that only exist in _lastState (set by other methods)
          base_branch: this._lastState?.base_branch,
          outcome_type: this._lastState?.outcome_type,
          paused: (goState.paused as boolean | undefined) ?? this._lastState?.paused,
          // Orchestration metadata from Go RuntimeState
          retry_count: goState.retryCount ?? this._lastState?.retry_count,
          escalation_history:
            Array.isArray(goState.escalationHistory) && goState.escalationHistory.length > 0
              ? goState.escalationHistory
              : this._lastState?.escalation_history,
          ralph_iterations: goState.ralphIterations ?? this._lastState?.ralph_iterations,
          stage_gate_results: goState.stageGateResults ?? this._lastState?.stage_gate_results,
          // Authoritative: Go omits the field once a later error withdraws the verdict.
          stage_host_slept: goState.stageHostSlept,
          stage_recovery_attempts:
            goState.stageRecoveryAttempts ?? this._lastState?.stage_recovery_attempts,
          gate_results:
            Array.isArray(goState.gateResults) && goState.gateResults.length > 0
              ? goState.gateResults.map(
                  (g: {
                    gate_name: string;
                    result: string;
                    duration_ms?: number;
                    error_summary?: string;
                  }) => ({
                    gate_name: g.gate_name,
                    result: g.result,
                    duration_ms: g.duration_ms,
                    error_summary: g.error_summary,
                  })
                )
              : this._lastState?.gate_results,
          pr_url: goState.prUrl || this._lastState?.pr_url,
          // Preserve enrichment metadata set by HeadlessOrchestrator.setMeta()
          pipeline_meta: this._lastState?.pipeline_meta,
          // Track currently running stage for display (derived from Go state)
          current_stage: goState.stage || this._lastState?.current_stage,
          current_stage_position: this._lastState?.current_stage_position,
          current_stage_label: this._lastState?.current_stage_label,
        };

        // Detect newly-running stages by comparing previous and incoming state.
        // Fire _onStageStart so DiscordService creates/updates embeds.
        const prevStages = this._lastState?.stages ?? {};
        for (const [stage, info] of Object.entries(converted.stages)) {
          if (info?.status === "running" && prevStages[stage]?.status !== "running") {
            this._onStageStart.fire({
              stage,
              issueNumber: d.issueNumber,
            });
          }
        }

        this._lastState = converted;
        this._onStateChanged.fire(this._lastState);
      })
    );

    this.disposables.push(
      this.ipc.on("stage.start", (data: unknown) => {
        const d = data as {
          issueNumber: number;
          stage: string;
          repo: string;
          /**
           * Emitting run's identity (ADR-017 Decision 6). NOT stamped: like
           * `stage.complete`, the only producer is the Go scheduler's
           * `OnStageStart` callback and that envelope carries no id, so this
           * handler takes the empty-id fallback arm.
           */
          runId?: string;
          title: string;
        };
        if (!this.acceptsEvent(d.runId ?? "", d.issueNumber)) {
          return;
        }
        if (!this._lastState || this._lastState.issue_number !== d.issueNumber) {
          this._lastState = {
            issue_number: d.issueNumber,
            title: d.title || `Issue #${d.issueNumber}`,
            branch: "",
            stages: {},
            started_at: new Date().toISOString(),
            tokens: { input: 0, output: 0 },
            execution_mode: "headless",
          };
        }
        const stagePos = PIPELINE_STAGE_ORDER.indexOf(d.stage);

        // Reconcile prior stages stuck at "running" before recording the
        // new stage. In a sequential pipeline only one stage can be
        // running at a time; a prior stage at "running" means its
        // stage.complete IPC event was lost. Without this safeguard the
        // sidebar tree shows the prior stage's last phase spinning
        // forever (Issue #3244 — follow-up to #3240).
        const reconciledPriors: string[] = [];
        if (stagePos > 0) {
          const completedAt = new Date().toISOString();
          for (let i = 0; i < stagePos; i++) {
            const priorStage = PIPELINE_STAGE_ORDER[i];
            const prior = this._lastState.stages[priorStage];
            if (prior?.status === "running") {
              const reconciledPhases = prior.phases?.map((p) =>
                p.status === "running"
                  ? { ...p, status: "complete" as const, completed_at: completedAt }
                  : p
              );
              this._lastState.stages[priorStage] = {
                ...prior,
                status: "complete",
                endTime: Date.now(),
                completed_at: completedAt,
                ...(reconciledPhases ? { phases: reconciledPhases } : {}),
                current_phase: undefined,
              };
              reconciledPriors.push(priorStage);
            }
          }
        }

        this._lastState.stages[d.stage] = {
          status: "running",
          startTime: Date.now(),
          started_at: new Date().toISOString(),
        };
        // Track current stage context for display
        this._lastState.current_stage = d.stage;
        this._lastState.current_stage_position = stagePos >= 0 ? stagePos : undefined;
        this._lastState.current_stage_label = STAGE_LABELS[d.stage] ?? d.stage;

        // Emit synthetic stage.complete events for reconciled priors so
        // downstream listeners (Dashboard, OutputWindow) finalize their
        // per-stage UI just as if the orchestrator had delivered them.
        for (const priorStage of reconciledPriors) {
          this._onStageComplete.fire({ stage: priorStage });
        }

        this._onStageStart.fire({
          stage: d.stage,
          issueNumber: d.issueNumber,
        });
        this._onStateChanged.fire(this._lastState);
      })
    );

    this.disposables.push(
      this.ipc.on("stage.complete", (data: unknown) => {
        const d = data as {
          issueNumber: number;
          stage: string;
          repo: string;
          /**
           * Emitting run's identity (ADR-017 Decision 6). NOT stamped: the Go
           * scheduler's `OnStageComplete` emit carries no id. See the note
           * below the type.
           */
          runId?: string;
          error: string;
          inputTokens: number;
          outputTokens: number;
          cacheReadTokens: number;
          cacheCreationTokens?: number;
          costUsd: number;
          model: string;
        };
        // The stage.* twin of the stateChanged filter. `stage.complete` has a
        // single producer — the Go scheduler's `OnStageComplete` callback —
        // and that envelope still carries no identity, so this is the empty-id
        // fallback arm by construction. Stamping the scheduler's stage.* pair
        // is not part of step 4's re-key; the filter is written to accept an
        // id the day one appears.
        if (!this.acceptsEvent(d.runId ?? "", d.issueNumber)) {
          return;
        }
        if (this._lastState && this._lastState.issue_number === d.issueNumber) {
          if (d.error) {
            this._lastState.stages[d.stage] = {
              ...this._lastState.stages[d.stage],
              status: "failed",
              error: d.error,
              endTime: Date.now(),
              completed_at: new Date().toISOString(),
            };
            this._onStageError.fire({
              stage: d.stage,
              issueNumber: d.issueNumber,
              error: d.error,
            });
          } else {
            this._lastState.stages[d.stage] = {
              ...this._lastState.stages[d.stage],
              status: "complete",
              endTime: Date.now(),
              completed_at: new Date().toISOString(),
            };
            this._onStageComplete.fire({ stage: d.stage });
          }
          // Update per-stage token data so tree view displays costs immediately.
          // Include cache-only stages (inputTokens=0 but cacheReadTokens>0).
          if (
            d.inputTokens > 0 ||
            d.outputTokens > 0 ||
            d.cacheReadTokens > 0 ||
            (d.cacheCreationTokens ?? 0) > 0
          ) {
            if (!this._lastState.tokens) {
              this._lastState.tokens = { input: 0, output: 0 };
            }
            if (!this._lastState.tokens.per_stage) {
              this._lastState.tokens.per_stage = {};
            }
            const existingStageTokens = this._lastState.tokens.per_stage[d.stage];
            this._lastState.tokens.per_stage[d.stage] = {
              input: d.inputTokens ?? 0,
              output: d.outputTokens ?? 0,
              cost_usd: d.costUsd ?? 0,
              cache_read: d.cacheReadTokens ?? 0,
              cache_creation: d.cacheCreationTokens ?? 0,
              ...(existingStageTokens?.cache_creation_5m !== undefined
                ? { cache_creation_5m: existingStageTokens.cache_creation_5m }
                : {}),
              ...(existingStageTokens?.cache_creation_1h !== undefined
                ? { cache_creation_1h: existingStageTokens.cache_creation_1h }
                : {}),
              ...(d.model ? { model: d.model } : {}),
            };
            // Update totals
            this._lastState.tokens.input =
              (this._lastState.tokens.input ?? 0) + (d.inputTokens ?? 0);
            this._lastState.tokens.output =
              (this._lastState.tokens.output ?? 0) + (d.outputTokens ?? 0);
            this._lastState.tokens.total_output = this._lastState.tokens.output;
            this._lastState.tokens.total_cache_read =
              (this._lastState.tokens.total_cache_read ?? 0) + (d.cacheReadTokens ?? 0);
            // total_input follows the Go scheduler convention: COMBINED (raw
            // input + cache reads), not an alias of the non-cached input
            // accumulator. See DiscordService's cache-hit-rate comment and #193.
            this._lastState.tokens.total_input =
              this._lastState.tokens.input + this._lastState.tokens.total_cache_read;
            this._lastState.tokens.total_cache_creation =
              (this._lastState.tokens.total_cache_creation ?? 0) + (d.cacheCreationTokens ?? 0);
            this._lastState.tokens.estimated_cost_usd =
              (this._lastState.tokens.estimated_cost_usd ?? 0) + (d.costUsd ?? 0);
            // Accumulate per_issue totals (never resets across stage transitions)
            const prevIssueTokens = this._lastState.tokens.per_issue ?? {
              input: 0,
              output: 0,
              cache_read: 0,
              cache_creation: 0,
              cost_usd: 0,
            };
            this._lastState.tokens.per_issue = {
              input: prevIssueTokens.input + (d.inputTokens ?? 0),
              output: prevIssueTokens.output + (d.outputTokens ?? 0),
              cache_read: prevIssueTokens.cache_read + (d.cacheReadTokens ?? 0),
              cache_creation: prevIssueTokens.cache_creation + (d.cacheCreationTokens ?? 0),
              cost_usd: prevIssueTokens.cost_usd + (d.costUsd ?? 0),
            };
            if ((d.inputTokens > 0 || d.outputTokens > 0) && (d.costUsd ?? 0) === 0) {
              console.warn(
                `[PipelineStateService] WARNING: stage.complete with tokens but costUsd=0. ` +
                  `Stage: ${d.stage}, input: ${d.inputTokens}, output: ${d.outputTokens}`
              );
            }

            this._onTokenUsageUpdated.fire({
              stage: d.stage,
              inputTokens: d.inputTokens ?? 0,
              outputTokens: d.outputTokens ?? 0,
              cacheReadTokens: d.cacheReadTokens ?? 0,
              cacheCreationTokens: d.cacheCreationTokens ?? 0,
              costUsd: d.costUsd ?? 0,
              issueNumber: d.issueNumber,
            });
          }
          this._onStateChanged.fire(this._lastState);
        }
      })
    );

    this.disposables.push(
      this.ipc.on("stage.failed", (data: unknown) => {
        const d = data as {
          issueNumber: number;
          stage: string;
          /**
           * Emitting run's identity (ADR-017 Decision 6). NO Go producer emits
           * `stage.failed` — the name exists only as an audit-trail action —
           * so this handler is unreachable today and would take the empty-id
           * fallback if it ever fired. Typed and filtered anyway so a future
           * producer inherits the routing instead of inventing one.
           */
          runId?: string;
          error: string;
        };
        if (!this.acceptsEvent(d.runId ?? "", d.issueNumber)) {
          return;
        }
        this._onStageError.fire(d);
      })
    );

    this.disposables.push(
      this.ipc.on("phase.start", (data: unknown) => {
        const d = data as {
          issueNumber: number;
          stage: string;
          /**
           * Emitting run's identity (ADR-017 Decision 6). STAMPED by both
           * producers: the scheduler callback resolves it from the scheduler's
           * own registry, and `notifyPhaseTransition` echoes the identity the
           * server RESOLVED. Strict match when this service holds one too;
           * empty-id fallback otherwise.
           */
          runId?: string;
          name: string;
          index: number;
          total: number;
        };
        console.log(
          `[PipelineStateService] phase.start EVENT: stage=${d.stage} phase=${d.name} issueNumber=${d.issueNumber} myIssue=${this.issueNumber} hasState=${!!this._lastState} hasStage=${!!this._lastState?.stages[d.stage]}`
        );
        if (!this.acceptsEvent(d.runId ?? "", d.issueNumber)) {
          console.log(
            `[PipelineStateService] phase.start FILTERED OUT: myIssue=${this.issueNumber} eventIssue=${d.issueNumber} myRunId=${this.runId} eventRunId=${d.runId ?? ""}`
          );
          return;
        }
        if (this._lastState) {
          const stageState = this._lastState.stages[d.stage];
          if (stageState) {
            const phases = stageState.phases ?? [];
            if (!phases.some((p) => p.name === d.name)) {
              phases.push({
                name: d.name,
                index: d.index,
                total: d.total,
                status: "running",
                started_at: new Date().toISOString(),
              });
            }
            stageState.phases = phases;
            stageState.current_phase = d.name;
            stageState.total_phases = d.total;
            console.log(
              `[PipelineStateService] phase.start RECORDED: stage=${d.stage} phase=${d.name} totalRecorded=${phases.length}`
            );
          } else {
            console.log(
              `[PipelineStateService] phase.start DROPPED: no stageState for ${d.stage} (available stages: ${Object.keys(this._lastState.stages).join(",")})`
            );
          }
        } else {
          console.log(`[PipelineStateService] phase.start DROPPED: _lastState is null`);
        }
        this._onPhaseStart.fire({
          stage: d.stage,
          phase: d.name,
          index: d.index,
          total: d.total,
          totalPhases: d.total,
        });
        if (this._lastState) {
          this._onStateChanged.fire(this._lastState);
        }
      })
    );

    this.disposables.push(
      this.ipc.on("phase.complete", (data: unknown) => {
        const d = data as {
          issueNumber: number;
          stage: string;
          /**
           * Emitting run's identity (ADR-017 Decision 6). STAMPED — the
           * `phase.start` twin; see the note there.
           */
          runId?: string;
          name: string;
          index: number;
          total: number;
        };
        if (!this.acceptsEvent(d.runId ?? "", d.issueNumber)) {
          return;
        }
        if (this._lastState) {
          const stageState = this._lastState.stages[d.stage];
          if (stageState?.phases) {
            const phase = stageState.phases.find(
              (p) => p.name === d.name && p.status === "running"
            );
            if (phase) {
              phase.status = "complete";
              phase.completed_at = new Date().toISOString();
            }
          }
        }
        this._onPhaseComplete.fire({
          stage: d.stage,
          phase: d.name,
          index: d.index,
          total: d.total,
          totalPhases: d.total,
        });
        if (this._lastState) {
          this._onStateChanged.fire(this._lastState);
        }
      })
    );

    this.disposables.push(
      this.ipc.on("pipeline.complete", (data: unknown) => {
        const d = data as {
          issueNumber: number;
          /**
           * Emitting run's identity (ADR-017 Decision 6). STAMPED from the
           * completing run's own snapshot. Scheduler-path only — the
           * extension path terminates through `notifyComplete`, which emits no
           * `pipeline.complete` of its own.
           */
          runId?: string;
          success: boolean;
          totalInputTokens: number;
          totalOutputTokens: number;
          totalCostUSD: number;
          perStage: Array<{
            stage: string;
            inputTokens: number;
            outputTokens: number;
            costUsd: number;
          }>;
        };
        if (!this.acceptsEvent(d.runId ?? "", d.issueNumber)) {
          return;
        }
        if (!this._lastState || this._lastState.issue_number !== d.issueNumber) {
          return;
        }
        // Merge Go's per-stage data with existing per_stage (which has cache
        // fields from stage.complete). Go's pipeline.complete only sends
        // inputTokens/outputTokens/costUsd — not cache fields.
        const existingPerStage = this._lastState.tokens?.per_stage ?? {};
        const perStageRecord: Record<string, PipelineStageTokens> = {
          ...existingPerStage,
        };
        for (const s of d.perStage) {
          const existing = existingPerStage[s.stage];
          perStageRecord[s.stage] = {
            input: s.inputTokens,
            output: s.outputTokens,
            cost_usd: s.costUsd ?? 0,
            cache_read: existing?.cache_read ?? 0,
            cache_creation: existing?.cache_creation ?? 0,
            ...(existing?.cache_creation_5m !== undefined
              ? { cache_creation_5m: existing.cache_creation_5m }
              : {}),
            ...(existing?.cache_creation_1h !== undefined
              ? { cache_creation_1h: existing.cache_creation_1h }
              : {}),
          };
        }

        // Go's RuntimeState only accumulates non-cached input tokens, which
        // are ~0 when Claude uses heavy prompt caching. Prefer the values
        // accumulated by stage.complete if Go sends 0.
        const prevTokens = this._lastState.tokens;
        const totalInput =
          d.totalInputTokens > 0
            ? d.totalInputTokens
            : (prevTokens?.total_input ?? prevTokens?.input ?? 0);
        const totalOutput =
          d.totalOutputTokens > 0
            ? d.totalOutputTokens
            : (prevTokens?.total_output ?? prevTokens?.output ?? 0);
        // Prefer Go's total cost when available; fall back to TS-accumulated value.
        // Go may send 0 when a pipeline is budget-terminated before stage cost is
        // calculated, which would otherwise overwrite the cost accumulated from
        // stage.complete IPC events. @see Issue #2777
        const estimatedCostUsd =
          d.totalCostUSD > 0 ? d.totalCostUSD : (prevTokens?.estimated_cost_usd ?? 0);

        this._lastState.tokens = {
          input: totalInput,
          output: totalOutput,
          total_input: totalInput,
          total_output: totalOutput,
          total_cache_read: prevTokens?.total_cache_read ?? 0,
          total_cache_creation: prevTokens?.total_cache_creation ?? 0,
          estimated_cost_usd: estimatedCostUsd,
          per_stage: perStageRecord,
          // Preserve issue-level accumulator through pipeline completion
          per_issue: prevTokens?.per_issue,
        };
        this._onStateChanged.fire(this._lastState);
      })
    );

    this.disposables.push(
      this.ipc.on("pipeline.historyRecorded", (data: unknown) => {
        const d = data as {
          issueNumber: number;
          /**
           * Emitting run's identity (ADR-017 Decision 6). STAMPED — carried to
           * CORRELATE, never to route; see the DO-NOT-FILTER rule below.
           */
          runId?: string;
          success: boolean;
        };
        // DELIBERATELY UNFILTERED — the one inbound envelope with NO identity
        // routing and NO issue pre-filter, before or after ADR-017. Its only
        // consumer is a GLOBAL dashboard refresh trigger (`Dashboard.ts`
        // re-reads ALL metrics on it, not this issue's), so ANY filter here —
        // issue-keyed via `acceptsEvent` or run-keyed via the strict arm —
        // stales the dashboard for every concurrent run that is not this
        // service's own: the "a filter made a UX surface go dark" defect
        // Decision 6 forbids. The envelope now CARRIES `runId` (step 4) and
        // that changes nothing here — do NOT add identity routing; a global
        // consumer wants every event.
        this._onHistoryRecorded.fire(d);
      })
    );
  }
}

/** Minimum spacing between two liveness re-assertions for one stage attempt. */
export const STAGE_ALIVE_THROTTLE_MS = 60_000;

/**
 * Build the `onStageAlive` consumer for one stage attempt (#431). Forwards real
 * terminal activity to {@link PipelineStateService.notifyStageAlive}, at most
 * once per {@link STAGE_ALIVE_THROTTLE_MS} — far inside the 30-minute liveness
 * window, and a bound on snapshot writes. Activity before `isStarted()` is
 * dropped: the stage's `running` transition persists the snapshot itself, and
 * an alive call ahead of it would describe a stage Go has not begun.
 */
export function createStageAliveNotifier(
  service: Pick<PipelineStateService, "notifyStageAlive"> | null | undefined,
  stage: string,
  isStarted: () => boolean,
  now: () => number = Date.now
): () => void {
  let last: number | undefined;
  return () => {
    if (!service || !isStarted()) return;
    const t = now();
    if (last !== undefined && t - last < STAGE_ALIVE_THROTTLE_MS) return;
    last = t;
    void service.notifyStageAlive(stage);
  };
}
