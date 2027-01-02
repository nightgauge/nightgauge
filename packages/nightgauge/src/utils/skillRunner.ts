/**
 * Skill Runner utility
 *
 * Runs Nightgauge pipeline skills via Claude Code CLI in headless or interactive mode.
 *
 * ## Execution Modes
 *
 * **Headless Mode** (`runStageSkillHeadless`):
 * - Uses `-p --output-format stream-json` flags
 * - stdin closed immediately after prompt (`stdin.end()`)
 * - Token tracking via stream-json parsing
 * - For automated pipelines and batch processing
 *
 * **Interactive Mode** (`runStageSkillInteractive`):
 * - No `-p` flag, stdin stays open for user messages
 * - Raw text output (no token tracking)
 * - For conversational single-stage execution
 * - Supports mid-execution user input via `writeToInteractiveProcess()`
 *
 * Each skill invocation starts a fresh Claude session (context isolation)
 * to prevent token accumulation across pipeline stages.
 *
 * Status updates come via ContextWatcherService which detects:
 * - running-*.json files → Stage started
 * - issue-*.json, planning-*.json, etc. → Stage completed
 *
 * Token usage is extracted from stream-json output and emitted via callbacks
 * (headless mode only).
 *
 * @see docs/ARCHITECTURE_DIAGRAMS.md - Token Counting Data Flow
 * @see docs/INTERACTIVE_MODE.md - Interactive vs Headless architecture
 * @see Issue #433 - config.yaml (formerly nightgauge.yaml)
 * @see Issue #495 - Interactive process spawning
 */

import * as vscode from "vscode";
import { spawn, execFileSync, type ChildProcess } from "child_process";
import { EventEmitter } from "events";
import { countOpenCodeCompactions } from "./openCodeEvents";
import * as fs from "fs";
import * as path from "path";
import { checkoutDir, pipelineStateDir, isUsableWorkspaceRoot } from "./cloneLayout";
import * as os from "os";
import { randomUUID } from "crypto";
import type { PipelineStage } from "@nightgauge/sdk";
import type { StallEvent } from "../schemas/stallEvents";
import type { StallEscalationLevel, PauseForStallPayload } from "../schemas/pipelineState";
import {
  classifyTerminalKind,
  AutoModelSelector,
  ExperimentManager,
  GeminiContextGenerator,
  CodexContextGenerator,
  CodexMcpProvisioner,
  repairCommittedSteeringSync,
  parsePhaseMarker,
  parsePhaseMarkers,
  createPhaseInference,
  TraceRecorder,
  validateModelForAdapter,
  isAgenticAdapter,
  AdapterError,
  clampTier,
  getModelDescriptor,
  EFFORT_LEVELS,
  TIER_BANDS_STRONGEST_FIRST as SDK_TIER_BANDS_STRONGEST_FIRST,
  readRoutingAdvice,
  pickAdvice,
  eligibleBand,
  isTierBand,
  resolveBandEnvelope,
  type Exclusions,
  CLAUDE_OWN_TOOLS_ENV,
  readPipelineMcpServers,
  withClaudeOwnTools,
  writeClaudeMcpConfig,
  skillAllowedTools,
  skillFrontmatterTools,
  filterHeadlessTools,
  STAGE_SKILL_RENDER_ENV,
  type StageSkillRender,
  type JobClass,
  type ModelSelectionResult,
  type IssueMetadata,
  type ExperimentAssignment,
  type ModelEnvelope,
  type ModelTier,
  type RoutingMode,
} from "@nightgauge/sdk";
import {
  parseStreamJsonLine,
  collectToolCalls,
  extractTokenUsage,
  TokenAccumulator,
  LiveStageEstimator,
  resolveStageBookedUsage,
  calculateRateLimitWait,
  isHardRateLimit,
  isQuotaPressureSignal,
  isAnthropicSessionLimit,
  parseSessionLimitResetsAt,
  detectStreamQuotaRejection,
  formatQuotaRejectionMarker,
  type ParsedTokenUsage,
  type RateLimitEventData,
  type ToolCall,
} from "./tokenParser";
import { resolveConfigPathSync, logDeprecationWarning } from "./configPathResolver";
import { readEffectiveConfigTextSync } from "./mergedConfigReader";
import { shouldEmitSnapshot } from "./budgetStreamEnforcement";
import { resolveExtensionBundleRoot } from "./extensionBundle";
import { BinaryResolver } from "../services/BinaryResolver";
import { resolveBinaryDiscoveryEnv } from "./binaryDiscoveryEnv";
import { killProcessTree, DescendantTracker } from "./processTree";
import { ClaudePluginGate } from "./claudePluginGate";
import {
  StageBudgetEnforcer,
  getStageBudgetResolver,
  resolveStageBudgets,
  stageBudgetErrorMessage,
  queueWaitExcludedMs,
  stageBudgetUnresolvedMessage,
  terminateStageProcessTree,
  type StageBudgetBreach,
  type StageBudgetRequest,
  type StageBudgets,
  type StageTreeTermination,
} from "./stageBudget";
import { RepositoryContextLoader } from "../services/RepositoryContextLoader";
import { ConnectivityStateBus } from "../platform/ConnectivityStateBus";
import type { ConnectionState } from "../platform/types";
import {
  getAuthProvider,
  getExecutionAdapter,
  getDefaultModel,
  getFallbackModel,
  getMaxTurns,
  getCostBudget,
  getStageModel,
  DEFAULT_STAGE_MODELS,
  getStageEnvModel,
  getStallThresholds,
  getStallKillMultiplier,
  getStallIdleMs,
  getQuotaSignalIdleMs,
  shouldQuotaFastFail,
  shouldNxRunawayKill,
  getStageHardCapMs,
  getStageCostCapUsd,
  getEffectiveStageCostCap,
  getStageCostWarnMultiplier,
  getRunwayCeilingUsd,
  getBudgetEvalCadenceMs,
  getStageTimeCapMs,
  getCalibratedStallData,
  getAutonomousStallConfig,
  getLargeDiffThreshold,
  getConfidenceThreshold,
  getMinimumModel,
  getMaxModel,
  getModelRoutingExclusions,
  getModelRoutingMode,
  isEvalRecommendationsEnabled,
  getStageEffort,
  getExplicitStageEffort,
  conformEffortForFable,
  getExperimentConfig,
  getGeminiModel,
  getGeminiAuthMethod,
  resolveCodexPipelineModel,
  getCodexModel,
  getCodexReasoningEffort,
  getCodexCliCommand,
  getCodexCliArgs,
  getCodexResumeEnabled,
  getCopilotModel,
  getStageModelsMatrix,
  getTypeOverrides,
  supportedEffortsFor,
  assertEffortSupported,
  getStageMcpTools,
  getMcpToolsConfig,
  getSuperchargeCodexModel,
  getPerformanceMode,
  getModeEnvelope,
  getRoutedTierEnvelope,
  type ModeEnvelope,
  type PerformanceMode,
  getModeStageProfile,
  getAdapterModelForBand,
  getGitHubUser,
  getGitHubAuthToken,
  getGitHubAuthTokens,
  getProgressRunawayConfig,
  type AuthProvider,
  type ClaudeEffort,
  type ExecutionAdapter,
  type DefaultModel,
  type PipelineModelOverride,
} from "./nightgaugeConfig";
import { costCapModeForStage } from "./customStageModels";
// #1545: the adapter-name enum, used to validate a cap-recovery adapter pin
// arriving over the IPC wire. A pin the schema does not recognise falls back to
// local resolution rather than failing the stage on a typo.
import { ExecutionAdapterSchema } from "../config/schema";
import { isOpenCodeSwitchOn, openCodeGateMessage } from "./openCodeExperimentalGate";
import { getOpenCodeModel } from "./resolvers/modelResolver";
import { applyLocalStallFloorMs, getTimeCapModeStageCapMs } from "./resolvers/monitoringResolver";
import { isLocalExecution } from "./computeStageCost";
// The dispatch's withheld-variable set (#1657), the TS twin of the Go verb's
// env_withhold. Not on the SDK's package entry point, so imported from its build.
import { openCodeEnvWithholdFor } from "@nightgauge/sdk/dist/cli/adapters/opencodeCatalog";
// Direct resolver import (#569): the registry effort gate for non-Claude
// adapter dispatches. Deliberately not routed through the nightgaugeConfig
// barrel — this is dispatch preflight, not configuration reading.
import {
  checkAdapterEffortSupported,
  type AdapterEffortPreflight,
} from "./resolvers/stageResolver";
import { isCostAwareRoutingEnabled, getCostPerSuccessContext } from "./costAwareRouting";
import { withBehavioralPreamble } from "./behavioralPreamble";
import type { KillCeiling } from "./killCeiling";
import { formatKillCeilingValue, killReportIdleMs, msLimit } from "./killCeiling";
import {
  ProgressMonitor,
  applyBackgroundTaskEvent,
  applyConnectivityResume,
  syncBackgroundTasks,
  recordToolCallProgress,
  isBlindMonitorKill,
} from "./progressMonitor";
import {
  declaredTimeoutMs,
  longToolCallReportBucket,
  formatLongSilentTask,
  formatLongToolCall,
  formatTimeoutOverrun,
  formatWorktreeSummary,
  summarizeWorktreeChanges,
  PolledTaskSilenceTracker,
} from "./toolCallDiagnostics";
import { preserveWorkInProgress, shouldPreserveWorkOnExit } from "./preserveWorkInProgress";
import {
  captureContainmentBaseline,
  detectContainmentBreach,
  formatContainmentRefMoveWarning,
  formatContainmentFailure,
  formatContainmentWarning,
  StageWriteRecord,
  type ContainmentBaseline,
} from "./worktreeContainment";
import {
  resolveStageAdapter,
  walkAdapterFallback,
  enumerateAvailableAdapters,
  type AdapterDecision,
  type AdapterSource,
  type AutoRouterOptions,
} from "./resolvers/adapterResolver";
import { resolveMainRepoRoot } from "./adaptiveBudgetLoader";
import { withoutLaunchingSessionEnv } from "./launchingSessionEnv";
import {
  stageWithheldCredentialNames,
  withoutWithheldStageCredentials,
} from "./stageCredentialEnv";
import { consumeProviderEnvFile, type ProviderEnvDelivery } from "./providerEnvFile";
import { geminiApiKeyEnv } from "../services/geminiApiKey";

// Re-export for consumers
export type { ParsedTokenUsage, RateLimitEventData } from "./tokenParser";
export { formatRateLimitCountdown } from "./tokenParser";
export type { AdapterDecision, AdapterSource } from "./resolvers/adapterResolver";

/**
 * Default timeout for interactive processes (30 minutes).
 * After this period of inactivity, the process will be terminated.
 *
 * Can be overridden via .nightgauge/config.yaml:
 * ```yaml
 * execution:
 *   interactive:
 *     timeout_minutes: 60
 * ```
 *
 * @see docs/INTERACTIVE_MODE.md
 * @see Issue #495
 */
export const INTERACTIVE_TIMEOUT_MS = 30 * 60 * 1000;

/**
 * The autonomous scheduler's refinement dispatch (#1529).
 *
 * It is NOT a pipeline stage — it never appears in `STAGE_ORDER`, has no board
 * column and no place in the tree view's stage list — but it is executed by
 * exactly the same machinery: the Go scheduler resolves the whole dispatch
 * envelope and sends it over `pipeline.runStage`, and the result comes back as
 * `pipeline.stageResult` like any stage. Before this existed, refinement had no
 * execution path in extension mode at all and was silently off for every
 * extension user while the product default said it was on.
 */
export const REFINEMENT_STAGE = "issue-refine" as const;

/**
 * Anything this executor can be asked to run: the pipeline stages, plus the
 * refinement dispatch. Deliberately a separate type from `PipelineStage` —
 * widening that union would put refinement into every stage ORDERING,
 * progression and board-status table in the codebase, which is precisely what
 * it must never join.
 */
export type RunnableStage = PipelineStage | typeof REFINEMENT_STAGE;

/**
 * Maps runnable stages to their skill directory names
 * Bookend stages (pipeline-start, pipeline-finish) have no skill files
 */
const STAGE_TO_SKILL_DIR: Record<RunnableStage, string> = {
  "pipeline-start": "", // Bookend stage - executed synchronously
  "issue-pickup": "nightgauge-issue-pickup",
  "feature-planning": "nightgauge-feature-planning",
  "feature-dev": "nightgauge-feature-dev",
  "feature-validate": "nightgauge-feature-validate",
  "pr-create": "nightgauge-pr-create",
  "pr-merge": "nightgauge-pr-merge",
  "pipeline-finish": "", // Bookend stage - executed synchronously
  [REFINEMENT_STAGE]: "nightgauge-issue-refine",
};

/**
 * Stage order for pipeline progression
 * Includes bookend stages at start and end
 */
const STAGE_ORDER: PipelineStage[] = [
  "pipeline-start",
  "issue-pickup",
  "feature-planning",
  "feature-dev",
  "feature-validate",
  "pr-create",
  "pr-merge",
  "pipeline-finish",
];

/**
 * Result from running a skill
 */
export interface SkillRunResult {
  /**
   * The largest prompt one model step sent (input + cache read + cache
   * write), the max over steps (#1668). Absent when the stream reported no
   * per-step usage.
   */
  peakStepInputTokens?: number;
  /** The context window the stage ran with (#1668); absent when unknown. */
  contextWindowTokens?: number;
  /**
   * Compaction events the OpenCode plugin recorded for the stage (#1668);
   * absent when the stage had no events file to count.
   */
  compactionCount?: number;
  success: boolean;
  exitCode: number | null;
  error?: Error;
  /** Total token usage for this skill run */
  tokenUsage?: ParsedTokenUsage;
  /**
   * True when {@link tokenUsage} is the live in-stage estimate booked as a
   * kill-path fallback (#296) rather than the authoritative terminal-`result`
   * total. Set only when a stage was killed mid-flight before the CLI emitted
   * its terminal envelope, so the accumulator was empty and the
   * `LiveStageEstimator` snapshot was booked instead. Undefined on the normal
   * (reconciled) path. Lets downstream consumers weight an estimated datapoint
   * differently from an authoritative one.
   */
  costEstimated?: boolean;
  /** Session ID for conversation resumption (Issue #118) */
  sessionId?: string;
  /**
   * Whether the subagent attempted an interactive prompt (e.g., AskUserQuestion)
   * during headless execution. When true, the exit was likely premature — the
   * agent asked a question no one could answer. @see Issue #697
   */
  promptDetected?: boolean;
  /** Model decision for this stage (Issue #732) */
  modelDecision?: ModelDecision;
  /**
   * Adapter decision for this stage (Issue #3223).
   *
   * Records the resolved adapter and the precedence step that produced it
   * (env / stage-config / global-config / fallback / default). The
   * orchestrator passes the executing adapter to Go at stage completion;
   * the full decision remains available to completion callbacks. Populated by
   * `runStageSkillHeadless` from `resolveStageAdapter` and any fallback hop.
   */
  adapterDecision?: AdapterDecision;
  /**
   * Whether the stage was terminated due to budget exceeded (Issue #835).
   * When true, the process was killed because cost exceeded the hard budget limit.
   */
  budgetExceeded?: boolean;
  /**
   * Whether the process was killed due to stall detection (Issue #1620).
   * When true, the process exceeded stall_kill_multiplier × stall_threshold
   * and was forcibly terminated.
   */
  stallKilled?: boolean;
  /**
   * Whether the process was aborted via autonomous stall pause dialog (Issue #2656).
   * When true, the user (or auto-abort timer) chose to abort during an
   * autonomous mode stall pause. Distinct from stallKilled (which is the
   * silent kill path used in interactive mode).
   */
  stallAborted?: boolean;
  /**
   * Whether the process was killed because the stage's accumulated cost
   * exceeded the runaway ceiling (max($75, effectiveCap × runaway_ceiling_multiplier)).
   * Treated as a transient stall-kill — no queue halt, no autonomous pause.
   * Backward-compatible: also true on old [cost-cap-exceeded] paths for consumers
   * that only check this flag. (Issue #3002, revised #3508)
   */
  costCapExceeded?: boolean;
  /**
   * Whether the cost warn threshold was crossed during this stage execution.
   * When true, a non-blocking toast was emitted but the stage was not killed.
   * (Issue #3508)
   */
  costWarnFired?: boolean;
  /**
   * SHA of the work-in-progress commit written when a guard kill (runaway /
   * stall / hard-cap / quota / abort) terminated the stage with a dirty
   * worktree (Issue #128).
   *
   * A killed stage's deliverable exists only in the worktree — feature-dev
   * never commits (#1608) — so the kill path commits it to the stage branch
   * rather than leaving it to be pruned. Undefined when the tree was clean,
   * when the stage exited normally, or when the commit was refused (protected
   * branch / detached HEAD / git error), each of which is logged.
   */
  wipCommitSha?: string;
  /**
   * The dollar ceiling that was actually crossed to trigger the kill (USD).
   * Only populated when a real dollar ceiling fired. It is `undefined` for the
   * progress-based runaway kill (the sole current setter of `costCapExceeded`)
   * because that path fires on stalled *productive progress*, not on crossing a
   * dollar amount — reporting the $75 runaway-ceiling floor here previously
   * produced the nonsensical "Cost $4.51 exceeded ceiling ($75.00)" telemetry
   * for a run that never approached the ceiling. (Issue #3002, corrected #266)
   */
  costCapUsd?: number;
  /**
   * Cost observed at the polling tick that triggered the kill (USD). Only
   * populated when `costCapExceeded` is true. (Issue #3002)
   */
  costAtTerminationUsd?: number;
  /**
   * Error classification from local stderr detection or Go taxonomy (Issue #2573).
   * Set when the process exits with a non-zero code.
   */
  errorCategory?: ErrorCategory;
  /**
   * For rate limit errors, the exact wait duration in milliseconds until the
   * limit resets. Derived from the last rate_limit_event's resetsAt field.
   */
  retryAfterMs?: number;
  /**
   * Stall detection events accumulated during this skill execution (Issue #2652).
   * Contains one entry per state change: warn threshold reached, user response,
   * or forcible kill. Empty array means the stage ran without stalls.
   * Absent when no stall events were recorded.
   */
  stallEvents?: StallEvent[];
  /**
   * Last lines of stdout/stderr captured at terminal failure (≤200KB).
   * Forwarded to the Go scheduler via pipeline.stageResult so the V3 RunRecord
   * in the daily JSONL carries the trailing output snippet. Only populated on
   * non-zero exit. (Issue #3207)
   */
  lastOutputLines?: string;

  // ─── Issue #3605 stage-exit diagnostic fields ───────────────────────────
  // Forwarded verbatim to Go via pipeline.stageResult so the daily exit-record
  // (pipelineStateDir(root)/exit-records/<UTC-day>.jsonl) carries enough
  // forensic detail to debug failures without re-running. All optional —
  // empty fields are dropped at the IPC boundary so healthy runs stay terse.

  /**
   * POSIX signal name delivered to the subprocess at kill time (SIGTERM /
   * SIGKILL). Empty when the process exited naturally. (#3605)
   */
  signal?: string;
  /**
   * Source code path that delivered `signal`: "stall-kill" | "hard-cap" |
   * "quota-fast-fail" | "processTree-reaper" | "external" | "". (#3605)
   */
  signalSource?: string;
  /**
   * Stable name of the ceiling that terminated the stage — e.g.
   * `nx-stall-multiple`, `stage-hard-cap`, `progress-no-progress-window`.
   * (#161)
   *
   * `signalSource` names the closure that delivered the signal; multiple
   * distinct limits share each of those labels, so it cannot identify which
   * limit fired. Absent when the exit was not a limit enforcement.
   */
  killCeiling?: string;
  /**
   * The ceiling's resolved limit plus how it was derived — e.g.
   * `"2400000ms (stall warn threshold 300s (source: static) ×
   * NX_RUNAWAY_KILL_MULTIPLE=8)"`. The derivation is load-bearing for a
   * ceiling that is computed rather than configured: without it the reader is
   * sent back into the resolver chain, which is exactly the dead end #161
   * documented. (#161)
   */
  killCeilingValue?: string;
  /**
   * Total wall time from spawn to exit in milliseconds. Captured by the
   * SkillRunner because Go's stageStartedAt brackets the deterministic-merge
   * fast path and over-reports for that fast path. (#3605)
   */
  elapsedMs?: number;
  /**
   * Milliseconds since the last subprocess output chunk at the moment of
   * exit. Distinguishes wedged-then-killed (large) from killed-mid-activity
   * (small). (#3605)
   */
  idleMsAtExit?: number;
  /**
   * Cache-creation tokens for the stage. The CLI emits this as a distinct
   * usage field from cache-read tokens; the exit-record stores both so
   * cost analysis can attribute the cache-priming cost separately. (#3605)
   */
  cacheCreationTokens?: number;
  /**
   * The most recent Bash tool_use command observed in the stream, truncated
   * to 500 chars. Common forensic anchor — many silent kills happen mid-Bash.
   * (#3605)
   */
  lastBashCommand?: string;
  /**
   * Exit code of the Bash tool_result matching `lastBashCommand`, when it
   * landed before the stage exited. Number-or-undefined so Go can preserve
   * the "never observed" distinction via pointer nullability. (#3605)
   */
  lastBashExit?: number;
  /**
   * The last {@link RECENT_BASH_MAX_ENTRIES} Bash commands observed in the
   * stream, oldest first, each with its own exit code. Superset of
   * `lastBashCommand`/`lastBashExit`, which stay as-is for existing readers:
   * the final entry is the same command. Undefined when the stage ran no
   * Bash at all. (#156)
   */
  recentBash?: RecentBashEntry[];
  /**
   * True when the stream included a stop-hook error notification before
   * the stage exited. (#3605)
   */
  stopHookErrored?: boolean;
  /**
   * The last 4 KB of stderr from a ring buffer that survives line splits
   * (subprocess stderr lands as raw bytes; the ring keeps only the trailing
   * 4 KB so the on-disk record stays compact). (#3605)
   */
  stderrTail?: string;
  /**
   * The stage's bounded all-tools call log (Issue #144) — every tool_use/
   * tool_result pair observed in the stream, not just Bash. Superset of
   * `recentBash`. Forwarded to Go via pipeline.stageResult so the
   * Go-authoritative history record carries per-run tool-call visibility
   * (restores what the deleted second TS history writer used to provide,
   * #143, without reintroducing a second writer). Wire shape matches
   * ToolCallRecordSchema exactly (snake_case `duration_ms`, ISO string
   * timestamp) since this crosses the IPC boundary as JSON.
   */
  toolCalls?: ToolCallLogEntry[];
  /**
   * The model that actually served the stage per the CLI stream — the LAST
   * model observed on system/init, assistant `message.model`, or a refusal
   * fallback event. Undefined when the stream carried no model info. The
   * claude CLI silently retries safety-refused turns on a fallback model
   * (`model_refusal_fallback`) and still exits 0, so the requested model is
   * not guaranteed to be the serving one. Forwarded to Go via
   * pipeline.stageResult for cost/telemetry/history attribution. (#91)
   * See docs/FAILURE_TAXONOMY.md § Model Refusal Fallback.
   */
  servedModel?: string;
  /**
   * The served-envelope analogues of `servedModel` (#606): the effort the
   * adapter branch ACTUALLY dispatched (claude `--effort`, codex reasoning
   * effort, grok effort — normalized one-way into EFFORT_LEVELS, #523), and
   * the thinking state the extension has first-hand evidence of (only the
   * CLAUDE_CODE_DISABLE_THINKING interlock's "off", #76). Undefined means
   * honestly-unreported — never a copy of the requested wire envelope.
   * Forwarded to Go via pipeline.stageResult, recorded next to served_model
   * in the V2 history record.
   */
  servedEffort?: string;
  servedThinking?: string;
  /**
   * The Nightgauge plugin version the stage's `system/init` reported (#2723).
   * Undefined when the adapter is not Claude or the plugin did not load.
   */
  pluginVersion?: string;
  /**
   * The CLI's silent model swap after a safety refusal, when one was
   * observed (#91). Attribution + notification only — never used to retry.
   */
  modelRefusalFallback?: {
    originalModel: string;
    fallbackModel: string;
    category?: string;
  };
}

/**
 * Execution mode for skill execution (Issue #496)
 * - 'headless': Automated execution with stream-json and token tracking
 * - 'interactive': Conversational execution with raw text output
 */
export type SkillExecutionMode = "headless" | "interactive";

/**
 * Error category from local stderr detection or Go taxonomy classifier.
 * @see Issue #2573 — CLI error classification
 */
export type ErrorCategory =
  "billing" | "rate_limit" | "auth" | "network" | "token_limit" | "unknown";

/**
 * Callbacks for streaming skill output
 */
export interface SkillRunCallbacks {
  onStdout?: (data: string) => void;
  onStderr?: (data: string) => void;
  onComplete?: (result: SkillRunResult) => void;
  onError?: (error: Error) => void;
  /**
   * Fired once the stage's model is resolved, BEFORE the CLI is spawned, so
   * the resolved model is recorded up-front and ANY termination path — a
   * budget/stall/cost-cap/retry-exhaustion kill, or any other early exit that
   * never reaches completeStage — still attributes the correct model instead
   * of the platform bucketing the stage's cost as `unknown` (#367). This
   * generalizes the four kill-callsite fixes from #365: attribution no longer
   * depends on which termination path runs. The Go notify handler records the
   * model on every transition (latest-wins, empties ignored), so a concrete
   * `servedModel` at completion still overrides this up-front value.
   */
  /**
   * The dispatch's model decision, fired once, synchronously before spawn.
   *
   * Carries `source` since #1016. It used to carry only model+adapter, so the
   * orchestrator's "Starting stage" line ran its OWN second copy of the
   * resolver to obtain a source — one without the issue metadata the `auto`
   * branch needs, so it could never agree with the real decision on any run the
   * AutoModelSelector made. One decision, described twice, by a writer that
   * lacked the inputs to describe it.
   */
  onModelResolved?: (stage: PipelineStage, model: string, adapter: string, source: string) => void;
  /**
   * Fired SYNCHRONOUSLY, immediately after the stage's child process is
   * spawned, with its OS pid (ADR-017 §7.2, #370).
   *
   * The reconciler's liveness ladder needs a process it can check for a run
   * that emits no tokens for a whole grace window — a `pr-merge` stage polling
   * CI is the ordinary case, not an exotic one — otherwise the backend
   * auto-restarts and a LIVE run is reconciled to
   * `pipeline_done(success=false)` with a signal-free learning row (F26).
   * `PID` is already a persisted RuntimeState field, so the value reaches a
   * fresh process through the snapshot with no registry.
   *
   * Synchronous, and consumed synchronously, because the consumer's contract
   * is that exactly ONE `running` transition per stage attempt carries the
   * pid: the caller reads the captured value the instant this function
   * returns the handle.
   */
  onStageChildSpawned?: (pid: number) => void;
  /** Called when token usage is detected from stream-json output */
  onTokenUsage?: (usage: ParsedTokenUsage) => void;
  /**
   * Called with a LIVE in-stage token/cost estimate while a stage is still
   * running (#233), throttled to at most once per 5s. The estimate is derived
   * from per-turn `assistant` message usage via a SEPARATE `LiveStageEstimator`
   * (latest-wins input/cache_read, summed output, pricing-table cost) — NOT the
   * authoritative `TokenAccumulator`, which is reconciled from the terminal
   * `result` envelope and continues to drive `onTokenUsage`/`onComplete`.
   * Consumers forward this to the platform via `pipeline.notifyStageProgress`.
   * `activity` is the stage's latest tool step from {@link toolStepActivity}
   * (#3455), absent until the stage has made a tool call.
   */
  onStageProgress?: (usage: ParsedTokenUsage, activity?: string) => void;
  /**
   * Called when a stage that has no child process in this host shows REAL
   * activity (#431, ADR-017 C18) — today only the Codex interactive TUI, which
   * runs in a VSCode terminal: a shell-execution-end event for the stage's
   * terminal (where the VS Code build exposes one), the TUI launch, and each
   * OutputWindow relay. Never fired on a timer. Consumers forward it, throttled,
   * to `pipeline.notifyStageAlive` so the run keeps its lease and snapshot.
   */
  onStageAlive?: () => void;
  /**
   * Called with a LIVE in-stage cost snapshot for BUDGET ENFORCEMENT while a
   * stage is still running (Issue #254), throttled on a configurable cadence
   * (`pipeline.budget_eval_cadence_ms`, default 5s). Carries the same
   * `LiveStageEstimator` estimate as {@link onStageProgress} but is a SEPARATE
   * hook so enforcement cadence is decoupled from platform-telemetry cadence.
   *
   * The consumer (HeadlessOrchestrator) feeds `usage.costUsd` into the same
   * `BudgetEnforcer`/`PipelineBudgetCeiling` decision logic used at stage end,
   * so wind-down → warn → terminate fire MID-stage. This is an estimate and
   * must NOT be booked: the authoritative terminal `result` envelope (via
   * `onTokenUsage`) remains the single source of recorded cost.
   */
  onCostSnapshot?: (usage: ParsedTokenUsage) => void;
  /**
   * Called when a tool_use block is detected in stream-json output
   * Used for handling interactive tools like AskUserQuestion
   * @param toolName - The name of the tool being invoked
   * @param toolInput - The parsed input/arguments for the tool
   * @param toolUseId - The unique ID for this tool use (for matching tool_result)
   */
  onToolUse?: (toolName: string, toolInput: unknown, toolUseId?: string) => void;
  /**
   * Called when session ID is detected in result message (Issue #118)
   * Used for resuming conversation with AskUserQuestion responses
   */
  onSessionId?: (sessionId: string) => void;
  /**
   * Called when execution mode is determined (Issue #496)
   * Used by OutputWindow to update its rendering mode
   * @param mode - The execution mode ('headless' or 'interactive')
   */
  onMode?: (mode: SkillExecutionMode) => void;
  /**
   * Called when a phase marker is detected in streaming text output.
   * Phase markers are HTML comments emitted by skills:
   * `<!-- phase:start name="..." index=N total=N stage="..." -->`
   * Used by PipelineBridge to notify Go via pipeline.notifyPhaseTransition IPC.
   */
  onPhaseStart?: (stage: PipelineStage, name: string, index: number, total: number) => void;
  /**
   * Called for a phase the run advanced BEYOND without ever reporting it
   * (#1924). Derived from ordering — observing phase N is evidence about every
   * phase below it — so these arrive live, at the moment the later phase is
   * seen, rather than waiting for the end-of-stage back-fill.
   *
   * Deliberately not folded into onPhaseStart: a passed phase is terminal on
   * arrival and was never observed running, so recording it as a start (which
   * closes the previous phase as `complete`) would manufacture completions the
   * run cannot defend.
   */
  onPhasePassed?: (stage: PipelineStage, name: string, index: number, total: number) => void;
  /**
   * Called when a tool_use block is detected in stream-json output (Issue #639)
   * Used for recording tool calls to PipelineStateService → Dashboard
   * @param toolName - The name of the tool being invoked
   * @param toolInput - The parsed input/arguments for the tool
   */
  onToolCall?: (toolName: string, toolInput: unknown) => void;
  /**
   * Called when a stage completes after a stall warning was shown (Issue #797)
   * Used to auto-remove stall warning entries from the output window
   */
  onStallWarningClear?: () => void;
  /**
   * Called when a stall warning is shown at 1×, 2×, or 3× threshold (Issue #2655).
   * Used to update persistent UI indicators (status bar + output panel entries).
   * Distinct from onStallEvent which fires for all stall actions (kill, stop, etc.).
   * @param event - The stall event with elapsed_ms and threshold_ms
   * @param multiplier - Escalation level: 1 = first warning, 2 = 2× threshold, etc.
   */
  onStallWarning?: (event: StallEvent, multiplier: number) => void;
  /**
   * Called when a rate_limit_event is detected in stream-json output (Issue #2573).
   * The SkillRunner does NOT pause — it notifies via callback and the CLI manages
   * its own retry/wait behavior. This callback is for UI messaging only.
   * @param event - Rate limit event data with computed waitMs
   */
  onRateLimitEvent?: (event: RateLimitEventData & { waitMs: number }) => void;
  /**
   * Called when a stall event occurs during skill execution (Issue #2652).
   * Emitted at warn threshold, user prompt response, and stall auto-kill.
   * @param event - The stall event with timestamp, elapsed_ms, threshold_ms, action
   */
  onStallEvent?: (event: StallEvent) => void;

  /**
   * Called at each escalation level in autonomous mode (Issue #2656).
   * Fires for status_bar, output_panel, notification, discord, pause.
   * @param level - The escalation level reached
   * @param event - The stall event with elapsed/threshold
   */
  onStallEscalation?: (level: StallEscalationLevel, event: StallEvent) => void;

  /**
   * Called when autonomous stall pause is triggered (Issue #2656).
   * Returns the user's decision: "resume" continues execution, "abort" kills the process.
   * If this callback is not set, autonomous escalation falls back to normal stall kill.
   * @param payload - Pause context including issue number, stage, elapsed time, timeout
   * @returns Promise resolving to "resume" or "abort"
   */
  onStallPause?: (payload: PauseForStallPayload) => Promise<"resume" | "abort">;
}

/**
 * Active skill process handle
 */
export interface SkillProcessHandle {
  process: ChildProcess;
  stage: PipelineStage;
  issueNumber?: number;
  kill: () => void;
  /**
   * Resolves once the worktree-containment baseline has been taken (Issue
   * #129) — i.e. once every out-of-bounds workspace repo's pre-stage dirty
   * state has been recorded and any write observed afterwards is attributable.
   *
   * `runStageSkillHeadless` is synchronous by contract, so the baseline is
   * started before `spawn` and deliberately not awaited: the snapshot overlaps
   * only the CLI's own start-up, which writes nothing. Exposed so a caller that
   * needs the boundary to be established before it does anything observable —
   * in practice the containment tests — can wait for it rather than race it.
   */
  containmentBaselineReady?: Promise<unknown>;
  /**
   * Whether the process is currently waiting for user input
   * (e.g., AskUserQuestion tool)
   */
  waitingForInput?: boolean;
  /**
   * Session ID for resuming conversation (Issue #118)
   * Set when result message is received, used with --resume flag
   */
  sessionId?: string;
  /**
   * Whether this is an interactive process (Issue #495)
   * Interactive processes have open stdin and support mid-execution input.
   */
  isInteractive?: boolean;
  /**
   * Write a message to the process stdin (Issue #495)
   * Only available for interactive processes. Returns false if stdin unavailable.
   */
  writeToStdin?: (message: string) => boolean;
  /**
   * Productive-progress accessor for the orchestrator's escalation gates
   * (Issue #3851). Returns the cumulative count of PRODUCTIVE progress signals
   * (commits / new-file writes / phase markers / CI progress) observed by the
   * stage's ProgressMonitor. The HeadlessOrchestrator snapshots this before a
   * budget/ceiling escalation and compares against a later snapshot: if the
   * delta is flat the stage is churning (do NOT escalate — auto-commit + stop);
   * if the delta is positive the stage is making real progress (escalate).
   * Undefined for execution paths without a ProgressMonitor (e.g. interactive).
   */
  getProductiveProgressDelta?: () => number;
}

// Track active processes for cleanup
const activeProcesses: Map<string, SkillProcessHandle> = new Map();
const OUTPUT_ERROR_TAIL_MAX_CHARS = 8192;
/** Check interval for stall detection (decoupled from warning threshold) */
const HEADLESS_STALL_CHECK_INTERVAL_MS = 30_000;
/** How long a stage stopped at a stage budget has to exit on SIGTERM (#1668). */
const STAGE_BUDGET_KILL_GRACE_MS = 10_000;

/**
 * Stall-threshold multiple at which the previously no-op Nx escalation warning
 * (Issue #3851) escalates to a runaway kill — but ONLY when there has been no
 * productive progress over the no-progress window. 8× is far above any healthy
 * long-but-progressing run (which keeps resetting the productive window) yet
 * bounds a churning stage that warns forever without stopping.
 */
const NX_RUNAWAY_KILL_MULTIPLE = 8;

/**
 * Seconds a SINGLE tool call may run before its heartbeats stop counting as
 * activity (#1083).
 *
 * Not a kill timer: past it, the stage simply becomes killable again by the
 * machinery that already exists. See the heartbeat block in the stream handler
 * for why both arms are required.
 */
const WEDGED_TOOL_CALL_CEILING_S = 20 * 60;

/**
 * Fast-fail idle threshold once a quota-exhausted `rate_limit_event` has
 * been observed (Issue #3425, follow-up to #3386).
 *
 * When the agent's 5-hour Anthropic bucket is depleted with overage rejected
 * for `out_of_credits`, every subsequent API turn silently waits for the
 * bucket to reset. The agent emits zero stdout for the duration. To the
 * idle watchdog this is indistinguishable from a true wedge — until the
 * `rate_limit_event` arrives. After that, treating idle silence as anything
 * other than quota-bounded waste is wrong: the default `stallKillMs` for
 * feature-dev is 80 minutes, so the runner sits burning $13–$23 per attempt
 * waiting for an upstream wall to fall.
 *
 * Once a quota-exhausted signal is in hand, fast-fail at this short idle
 * threshold (default 120s = 2 minutes) instead. The 120s number matches the
 * acceptance criteria in #3386 and gives the CLI enough wall-clock to ship
 * any in-flight chunks (assistant message close, tool_result echo) before
 * the watchdog declares quota exhaustion.
 */
const QUOTA_EXHAUSTED_FAST_FAIL_IDLE_MS = 120_000;

/**
 * Idle-kill floor applied when stall calibration is cold (killSec 0), #252.
 * Cold start used to disable the idle-kill outright, which made a wedged or
 * silent session unkillable: cost-gated detectors never activate at $0, and
 * the elapsed hard-cap is progress-gated. 30 minutes of total output silence
 * is far beyond any healthy session's quietest span (calibrated repos run
 * with ~20 min idle kills on the slowest stages) while still bounding the
 * 9-hour zombie class observed 2026-07-18.
 */
const COLD_START_IDLE_KILL_FLOOR_MS = 30 * 60 * 1000;

/**
 * Model decision source annotation for observability.
 *
 * Indicates where the model selection came from in the resolution chain:
 * - `env`: Environment variable override
 * - `config`: Explicit per-stage config in `.nightgauge/config.yaml`
 * - `stage-default`: Built-in default for lightweight stages (haiku)
 * - `auto`: AutoModelSelector chose based on issue complexity
 * - `default`: Global default or hardcoded fallback
 *
 * BOUNDARY (#446): this is the DISPATCH-side axis — how the extension resolved
 * a model to spawn with, before the stage runs. It is NOT
 * `ModelSelectionSource` / `MODEL_SELECTION_SOURCES` in
 * packages/nightgauge-sdk/src/analysis/types.ts, which answers a different
 * question after the fact: how the stage ended up on the model it actually ran
 * (scheduler / cli-refusal-fallback / model-unavailable-downgrade /
 * escalation). Only the latter is persisted — Go writes it and no value from
 * this type ever reaches a history record. Keep the two apart: merging them
 * would smuggle `go-scheduler` into a vocabulary no writer emits, which is the
 * failure #446 closed.
 *
 * @since Issue #732
 */
export type ModelSource =
  | "env"
  | "config"
  | "stage-default"
  | "auto"
  /** AutoProviderRouter chose the (adapter, model) pair (Issue #3230) */
  | "auto-router"
  | "experiment"
  | "default"
  | "feedback-escalation"
  | "user-override"
  /**
   * The Go scheduler resolved the model and sent it over IPC (#340). On that
   * path Go owns the decision end-to-end — the per-stage base routing
   * (performance-mode pin, `pipeline.stage_models`, `model_routing.mode`,
   * lightweight stage defaults), escalation after a failed stage, sticky
   * model-unavailable downgrades (#42), the `model_routing.minimum_model` floor
   * (#366), the pr-merge haiku floor (#197) and the feature-validate haiku gate
   * all run in `resolveDispatchModel` — so the extension executes the value
   * instead of computing a second one. The value is a registry tier band.
   */
  | "go-scheduler"
  /** Performance mode override (efficiency / maximum) supplied a stage profile (Issue #3009) */
  | "performance-mode"
  /** Legacy supercharge override — retained for back-compat with telemetry/history (Issue #2433) */
  | "supercharge";

/**
 * Model decision result with source annotation.
 *
 * Attached to `SkillRunResult.modelDecision` after each stage execution,
 * enabling downstream consumers (Dashboard, execution history) to observe
 * which model was selected and why.
 *
 * @since Issue #732
 */
export interface ModelDecision {
  model: string;
  source: ModelSource;
  /** AutoModelSelector result when source is 'auto' */
  selectionResult?: ModelSelectionResult;
  /** Model routing mode from config (Issue #734) */
  mode?: "manual" | "automatic" | "hybrid";
  /** Claude effort level passed via --effort when resolved (Issue #934) */
  effort?: ClaudeEffort;
  /** Experiment assignment when source is 'experiment' (Issue #949) */
  experimentAssignment?: ExperimentAssignment;
  /**
   * Set when an eval-advice entry re-picked the selector's model (#581; on
   * unless `model_routing.use_eval_recommendations` is false). The decision's
   * `source` stays "auto" — the selector chain still decided, with advice as
   * one clamp-bounded input — and this field carries the attribution.
   */
  evalAdvisory?: {
    modelId: string;
    band: DefaultModel;
    jobClass: JobClass;
    effort?: ClaudeEffort;
    backoff: "exact" | "model";
  };
}

/**
 * Capability order of the four registry bands, weakest first. Derived from
 * the SDK band authority (#581): `enforceMinimumModel` and
 * `clampModelToCeiling` both compare against it, and two declarations of one
 * ladder is how a band ends up strong in one function and weak in another.
 * Go pair: `routing.TierRank`.
 */
const TIER_ORDER: Record<DefaultModel, number> = Object.fromEntries(
  [...SDK_TIER_BANDS_STRONGEST_FIRST].reverse().map((band, rank) => [band, rank])
) as Record<DefaultModel, number>;

/**
 * Enforce a minimum model floor.
 *
 * If the selected model is lighter than the minimum, returns the minimum.
 * Model tier ordering: haiku (0) < sonnet (1) < opus (2) < fable (3).
 *
 * Also serves as "the stronger of two bands" — which is how the Step 1 floor
 * keeps a clamped raise from landing below the operator's own per-stage model.
 *
 * @param selected - The model selected by AutoModelSelector
 * @param minimum - The minimum model floor (from config)
 * @returns The selected model or the minimum, whichever is more capable
 *
 * @see Issue #732 - AutoModelSelector integration
 */
function enforceMinimumModel(
  selected: DefaultModel,
  minimum: DefaultModel | undefined
): DefaultModel {
  if (!minimum) return selected;
  return TIER_ORDER[selected] >= TIER_ORDER[minimum] ? selected : minimum;
}

/**
 * Lower a model to the envelope's ceiling; never raise it. The TS pair of
 * `routing.ClampToCeiling` (#340).
 *
 * The floor half is deliberately absent, because this is what bounds a RAISE
 * (the `model_routing.minimum_model` floor over an explicit per-stage model).
 * Re-applying the envelope floor there would let a mode turn a floor into an
 * upgrade — under `maximum`, whose envelope is `[opus, opus]`, an env override
 * of `haiku` floored to `sonnet` would come back as `opus`, which neither
 * resolver's ordering intends. Go leaves the floor off for a second reason that
 * matters more on its path: it would force a run back onto a tier the API just
 * rejected (the sticky #42 downgrade).
 */
function clampModelToCeiling(model: DefaultModel, envelope: ModeEnvelope): DefaultModel {
  return TIER_ORDER[model] > TIER_ORDER[envelope.ceiling] ? envelope.ceiling : model;
}

/**
 * Count total lines changed (insertions + deletions) in the current branch vs main.
 * Returns 0 on any error so callers fall through to the default model.
 */
/**
 * `git status --porcelain` for the wedge diagnostic (#1118).
 *
 * Read-only and short-bounded. Throws are the caller's to swallow —
 * `summarizeWorktreeChanges` degrades to no summary rather than letting a
 * diagnostic take down the stage it is describing. It lives here rather than
 * in toolCallDiagnostics.ts because this file already owns the exemption for a
 * short-timeout synchronous git read, and that module stays free of spawning.
 */
function readPorcelainStatus(worktreePath: string): string {
  return execFileSync("git", ["status", "--porcelain"], {
    cwd: worktreePath,
    encoding: "utf-8",
    timeout: 5000,
  });
}

function getDiffLineCount(workspaceRoot: string): number {
  try {
    const result = execFileSync("git", ["diff", "main", "--shortstat"], {
      cwd: workspaceRoot,
      encoding: "utf-8",
      timeout: 5000,
    });
    const insMatch = result.match(/(\d+) insertion/);
    const delMatch = result.match(/(\d+) deletion/);
    return (insMatch ? parseInt(insMatch[1], 10) : 0) + (delMatch ? parseInt(delMatch[1], 10) : 0);
  } catch {
    return 0;
  }
}

/**
 * Resolve the effective model for a pipeline stage using the full resolution chain.
 *
 * Resolution order:
 * 0. Performance mode PIN (Issue #3009 → Issue #19). Only `maximum` still pins
 *    a stage: it looks up MODE_PROFILES and returns a ModelDecision with
 *    `source: "performance-mode"`. `efficiency` and `frontier` are `[floor,
 *    ceiling]` ENVELOPES with empty `stages` maps — they clamp the steps below
 *    instead of preempting them — and `elevated` is the open band. A per-stage
 *    env override suppresses the pin (#340), so it wins in every mode.
 * 1. getStageModel() — env var > config override (mode-aware)
 * 1.5. DEFAULT_STAGE_MODELS — built-in per-stage defaults, every mode (#2512):
 *      haiku stages return here; opus stages are a floor under Step 2
 *      (the selector may raise them, never lower them)
 * 2. AutoModelSelector — when getStageModel returns undefined (automatic/hybrid)
 * 3. getDefaultModel() — global default
 * 4. 'sonnet' — hardcoded final fallback
 *
 * @param stage - The pipeline stage
 * @param workspaceRoot - Workspace root path
 * @param issueMetadata - Optional issue metadata for AutoModelSelector
 * @returns ModelDecision with the resolved model and its source
 *
 * @see Issue #732 - AutoModelSelector integration
 * @internal Exported for testing only
 */
/**
 * Build the AutoRouterOptions bag for `resolveStageAdapter`. Returns
 * `undefined` when essentials (workspaceRoot, issueMetadata) are missing so
 * the resolver bypasses Step 2.5 cleanly.
 *
 * The router runs only when:
 * - The workspace root is known (auth probes need a config root).
 * - Issue metadata is present (router needs complexity to pick a model tier).
 *
 * Auth-validated adapters are enumerated lazily via `validateAdapterPrerequisites`.
 *
 * @see Issue #3230 — AutoProviderRouter wiring
 * @internal
 */
function buildAutoRouterOptions(
  _stage: PipelineStage,
  workspaceRoot: string | undefined,
  issueMetadata: IssueMetadata | undefined
): AutoRouterOptions | undefined {
  if (!workspaceRoot || !issueMetadata) {
    return undefined;
  }
  const selector = new AutoModelSelector();
  // Use a probe stage to pull complexity through the same path as the router
  // model pick. Stage value doesn't matter for extractComplexity-equivalent
  // behavior — the result's `complexity` field is stage-agnostic.
  const probeResult = selector.selectModel(_stage, issueMetadata);
  const issueType = selector.extractIssueType(issueMetadata);
  const routingMode = getModelRoutingMode(workspaceRoot);
  return {
    enumerateAvailableAdapters: () =>
      enumerateAvailableAdapters((candidate) =>
        validateAdapterPrerequisites(candidate, workspaceRoot, "headless")
      ),
    complexity: probeResult.complexity,
    mode: routingMode,
    issueType,
    recentHistory: [],
  };
}

/**
 * Effort levels in ascending reasoning depth, for envelope clamping (Issue #19).
 *
 * Derived from `EFFORT_LEVELS` — the one effort vocabulary (#394) — rather than
 * re-listed, because the ladder must cover EVERY `ClaudeEffort` member:
 * `clampEffortToEnvelope` returns an unlisted value untouched, so a level
 * missing here would be silently exempt from the mode envelope's ceiling (#75).
 * `EFFORT_LEVELS` is already declared low → max in ascending depth, which is the
 * order the clamp indexes against. The `i < 0` branch below therefore no longer
 * covers a drifted copy; it only covers input that is not an effort level at
 * all (an unchecked cast, a value off the wire), which stays unclamped.
 */
const EFFORT_ORDER: readonly ClaudeEffort[] = EFFORT_LEVELS;

/**
 * Clamp a complexity-derived effort into the mode envelope's `[effortFloor,
 * effortCeiling]` (Issue #19). Efficiency caps at medium; Maximum raises to high.
 * When no effort is set, only a floor can introduce one.
 */
function clampEffortToEnvelope(
  effort: ClaudeEffort | undefined,
  envelope: ModeEnvelope
): ClaudeEffort | undefined {
  if (effort === undefined) return envelope.effortFloor;
  let i = EFFORT_ORDER.indexOf(effort);
  if (i < 0) return effort;
  if (envelope.effortFloor) i = Math.max(i, EFFORT_ORDER.indexOf(envelope.effortFloor));
  if (envelope.effortCeiling) i = Math.min(i, EFFORT_ORDER.indexOf(envelope.effortCeiling));
  return EFFORT_ORDER[i];
}

/**
 * Clamp a model tier into the mode envelope's `[floor, ceiling]` (Issue #19).
 * `DefaultModel` and the SDK `ModelTier` are the same union, so the cast is safe.
 */
function clampModelToEnvelope(model: DefaultModel, envelope: ModeEnvelope): DefaultModel {
  return clampTier(model as ModelTier, envelope as ModelEnvelope) as DefaultModel;
}

/**
 * Registry tier bands, strongest first — derived from the SDK's one band
 * declaration (#581), the exact counterpart of Go's `downgradeLadder`
 * (internal/orchestrator/retry_engine.go). A multi-band model resolves to its
 * STRONGEST band, matching `NormalizeModelTier`.
 */
const TIER_BANDS_STRONGEST_FIRST: readonly ModelTier[] = SDK_TIER_BANDS_STRONGEST_FIRST;

/**
 * Collapse a model reference onto its registry tier band (#340).
 *
 * Two lookups in this file are keyed on the band vocabulary and fail SILENTLY
 * against a concrete id: the effort gate (`--effort` is simply never appended,
 * because per-stage effort config is band-keyed) and the performance-mode pin
 * comparison (whose MODE_PROFILES pin is the string `"opus"`, so a
 * Maximum-mode run falls back to the adapter's default model).
 * Both used to be safe by accident: every caller reached them through
 * `resolveModel`, which only ever returns a band. Once a caller can hand in a
 * pre-decided model — the Go scheduler's wire value, an operator's run override
 * — that accident ends, and neither failure is visible in a log line.
 *
 * Go normalizes its side of the wire too. This is not redundancy: the wire
 * carries a `string`, the HeadlessOrchestrator path passes concrete ids
 * (`RunStageParams.model` in tests/services/SkillRunner.test.ts is
 * `"claude-sonnet-4-20250514"`), and an operator override is whatever they
 * typed. One boundary cannot police the other's callers.
 *
 * Returns `undefined` for models the registry does not know — user-configured
 * local models (#56) have no band, and inventing one would be a lie.
 */
function modelTierBand(model: string | undefined): ModelTier | undefined {
  if (!model) return undefined;
  if ((TIER_BANDS_STRONGEST_FIRST as readonly string[]).includes(model)) {
    return model as ModelTier;
  }
  const descriptor = getModelDescriptor(model);
  if (!descriptor) return undefined;
  return TIER_BANDS_STRONGEST_FIRST.find((tier) => (descriptor.tiers ?? []).includes(tier));
}

/**
 * Resolve a stage's Claude effort WITHOUT resolving its model (#340).
 *
 * Effort is not part of the model decision an orchestrator can own: neither
 * the Go scheduler nor the extension's escalation engine resolves one (Go
 * passes no `--effort` on either dispatch path), yet `model_routing.stage_efforts`
 * and `model_routing.default_effort` are operator config that has to keep
 * working when the model arrives pre-decided. `resolveModel` returns effort as
 * a by-product of resolving the model, so the path that skips it needs this.
 *
 * Mirrors `resolveModel`'s Step 0 + envelope clamp for EFFORT, including the
 * SUPPRESSION (#340): a per-stage `NIGHTGAUGE_PIPELINE_STAGE_MODEL_*` override
 * short-circuits Step 0 there, so the mode's stage profile supplies neither the
 * model nor the effort and the configured effort is merely clamped into the
 * mode's `[effortFloor, effortCeiling]` band (Issue #19). This has to read the
 * same override for the same reason, or one config yields two thinking budgets:
 * the clamp only RAISES to the floor, so any effort stronger than the pin —
 * `ClaudeEffort` includes `xhigh` and `max` — survives on the `resolveModel`
 * path and was overwritten here. Concretely: Maximum + `stage_efforts: xhigh` +
 * that env override spawned `--effort xhigh` from the HeadlessOrchestrator and
 * `--effort high` from the IPC path, which is the one path this function
 * exists to serve.
 *
 * With no such override the mode's pin still wins on both paths — the mode
 * governs how hard a stage thinks whenever the operator has not overridden that
 * stage.
 */
export function resolveStageEffort(
  stage: PipelineStage,
  workspaceRoot: string,
  issueMetadata?: IssueMetadata
): ClaudeEffort | undefined {
  const mode = getPerformanceMode(workspaceRoot);
  const envelope = getModeEnvelope(mode);
  if (mode !== "elevated" && !getStageEnvModel(stage)) {
    const profile = getModeStageProfile(mode, stage);
    if (profile?.model && profile.effort) return profile.effort;
  }
  return clampEffortToEnvelope(getStageEffort(stage, workspaceRoot, issueMetadata), envelope);
}

/**
 * Resolve the `--fallback-model` for a run, accounting for Fable's separate
 * Max-plan usage bucket. When a stage runs on **Fable**, default the CLI
 * fallback to **Opus** so a Fable-only usage limit or capacity overload degrades
 * gracefully mid-session (Claude Code retries the turn on the fallback model)
 * instead of hard-failing — Opus/Sonnet draw from a different quota bucket. A
 * user-configured non-Fable fallback still wins; a non-Fable run keeps whatever
 * was configured (possibly none).
 */
export function resolveFallbackModel(
  runModel: string | undefined,
  configuredFallback: DefaultModel | undefined
): DefaultModel | undefined {
  if (runModel === "fable") {
    return configuredFallback && configuredFallback !== "fable" ? configuredFallback : "opus";
  }
  return configuredFallback;
}

/**
 * Registry effort gate for a non-Claude adapter dispatch (#569).
 *
 * Wraps {@link checkAdapterEffortSupported} into the same failure shape the
 * Claude branch's effort preflight produces: when the requested effort is not
 * on the RESOLVED model's `supported_efforts` ladder, `error` carries an
 * `[stage:effort-unsupported]`-classified Error the caller reports through the
 * failure envelope BEFORE spawn — the stage FAILS, never downgrades (#75).
 * `warning` is set when the request is unverifiable (no registry descriptor)
 * or outside the adapter's CLI vocabulary; callers log it so the pass-through
 * is never silent.
 */
export function preflightAdapterEffort(
  adapter: string,
  effort: string | undefined,
  modelId: string | undefined,
  stage: string
): { error?: Error; warning?: string } {
  const check: AdapterEffortPreflight = checkAdapterEffortSupported(
    adapter,
    effort,
    modelId,
    stage
  );
  if (check.ok) {
    return { warning: check.warning };
  }
  return {
    error: new Error(
      `[stage:effort-unsupported] adapter=${adapter} model=${modelId ?? "(default)"} ` +
        `effort=${effort} supported=${check.supported?.join(",") || "none"} ` +
        `reason=${check.reason}`
    ),
  };
}

/**
 * Normalize an adapter-native effort value into the EFFORT_LEVELS vocabulary
 * for served-effort attribution (#606). The adapter-boundary translation is a
 * ONE-WAY filter into EFFORT_LEVELS (spike #568 vocabulary unification):
 * vendor-native sub-`low` rungs (codex `none`, grok `none`/`minimal`) report
 * as `low` (#523), on-ladder values pass through, and anything else returns
 * undefined — never re-widened on the way back into the run record.
 */
function servedEffortLevel(effort: string | undefined): string | undefined {
  const e = effort?.trim().toLowerCase();
  if (!e) return undefined;
  if (e === "none" || e === "minimal") return "low";
  return (EFFORT_ORDER as readonly string[]).includes(e) ? e : undefined;
}

/**
 * Mirror of the Go interlock truthiness (preflight.isTruthy) for the
 * CLAUDE_CODE_DISABLE_THINKING escape hatch (#76) — the one thinking signal
 * the extension has first-hand evidence of (#606 served-thinking).
 */
function thinkingDisabledInEnv(value: string | undefined): boolean {
  switch ((value ?? "").trim().toLowerCase()) {
    case "1":
    case "true":
    case "yes":
    case "on":
      return true;
    default:
      return false;
  }
}

/**
 * Performance mode → advisor routing mode. Elevated maps onto the advisor's
 * `balanced` posture (best quality-per-dollar); the other three share names.
 */
const ROUTING_MODE_FOR_PERFORMANCE: Record<PerformanceMode, RoutingMode> = {
  efficiency: "efficiency",
  elevated: "balanced",
  maximum: "maximum",
  frontier: "frontier",
};

/**
 * The eval job class an issue's labels directly name, or undefined.
 *
 * Deliberately CONSERVATIVE (#581): only type labels whose vocabulary
 * coincides with the eval lane's `JOB_CLASSES` map (`docs`, `bug`/`bugfix`,
 * `refactor`); everything else returns undefined and the axis query alone
 * decides. Inventing an equivalence (e.g. feature → backend-logic) would
 * apply measurements to work they never measured.
 *
 * Surrounding whitespace is trimmed BEFORE the prefix match, mirroring the Go
 * twin `JobClassForLabels` (internal/intelligence/routing/advice.go), which
 * matches on `strings.ToLower(strings.TrimSpace(label))`. Without the trim a
 * label of " type:bug" attributes as bugfix on the Go path and as nothing
 * here, so the two routing paths disagree about the same issue (#637).
 */
function jobClassForIssue(metadata: IssueMetadata | undefined): JobClass | undefined {
  const typeLabel = metadata?.labels
    .map((l) => l.trim().toLowerCase())
    .find((l) => l.startsWith("type:"))
    ?.slice("type:".length);
  switch (typeLabel) {
    case "docs":
      return "docs";
    case "bug":
    case "bugfix":
      return "bugfix";
    case "refactor":
      return "refactor";
    default:
      return undefined;
  }
}

/**
 * An issue's parsed `model:pin-<band>` / `model:max-<band>` labels (#8). Go
 * pair: `routing.ModelLabelOverride` (internal/intelligence/routing/
 * label_override.go); both suites drive
 * `internal/intelligence/routing/testdata/model-label-overrides-crosslang.json`.
 */
export interface ModelLabelOverride {
  pin?: DefaultModel;
  max?: DefaultModel;
  /** Comma-joined, sorted labels that took effect; "" when none did. */
  label: string;
  /** "label" when the override changes anything, "" otherwise. */
  source: "" | "label";
}

const MODEL_LABEL_PREFIX = "model:";
const MODEL_LABEL_PIN_PREFIX = "model:pin-";
const MODEL_LABEL_MAX_PREFIX = "model:max-";

/**
 * Parse an issue's `model:*` labels. Go pair: `routing.ParseModelLabels`, same
 * rules in the same order: case-insensitive after trimming; any other `model:*`
 * label warns and is ignored; two or more distinct pins are all ignored with a
 * warning; distinct caps resolve to the lowest; a pin above the cap is lowered
 * to the cap with a warning.
 */
export function parseModelLabels(labels: readonly string[]): {
  override: ModelLabelOverride;
  warnings: string[];
} {
  const warnings: string[] = [];
  const pins = new Map<DefaultModel, string>();
  const caps = new Map<DefaultModel, string>();
  for (const raw of labels) {
    const label = raw.trim().toLowerCase();
    if (!label.startsWith(MODEL_LABEL_PREFIX)) continue;
    const pin = label.slice(MODEL_LABEL_PIN_PREFIX.length);
    const max = label.slice(MODEL_LABEL_MAX_PREFIX.length);
    if (label.startsWith(MODEL_LABEL_PIN_PREFIX) && isTierBand(pin)) {
      pins.set(pin as DefaultModel, label);
    } else if (label.startsWith(MODEL_LABEL_MAX_PREFIX) && isTierBand(max)) {
      caps.set(max as DefaultModel, label);
    } else {
      warnings.push(
        `ignoring label "${label}": model labels are model:pin-<band> or model:max-<band> with band one of ${[...SDK_TIER_BANDS_STRONGEST_FIRST].reverse().join(", ")}`
      );
    }
  }

  const override: ModelLabelOverride = { label: "", source: "" };
  const applied: string[] = [];
  for (const band of caps.keys()) {
    if (override.max === undefined || TIER_ORDER[band] < TIER_ORDER[override.max]) {
      override.max = band;
    }
  }
  if (override.max !== undefined) applied.push(caps.get(override.max)!);
  if (pins.size > 1) {
    warnings.push(
      `ignoring conflicting model pins ${[...pins.values()].sort().join(", ")}: an issue carries at most one model:pin-<band>`
    );
  } else if (pins.size === 1) {
    const [[band, label]] = [...pins];
    override.pin = band;
    applied.push(label);
    if (override.max !== undefined && TIER_ORDER[band] > TIER_ORDER[override.max]) {
      warnings.push(
        `label ${label} exceeds ${caps.get(override.max)}: the cap wins, pinning ${override.max}`
      );
      override.pin = override.max;
    }
  }
  override.label = applied.sort().join(",");
  override.source = override.pin || override.max ? "label" : "";
  return { override, warnings };
}

/** Go pair: `ModelLabelOverride.ApplyModelLabelPin`. */
export function applyModelLabelPin(o: ModelLabelOverride, base: DefaultModel): DefaultModel {
  return o.pin ?? base;
}

/**
 * Go pair: `ModelLabelOverride.ApplyModelLabelCap` — lowers, never raises; a
 * model with no band passes through.
 */
export function applyModelLabelCap(o: ModelLabelOverride, model: DefaultModel): DefaultModel {
  if (!o.max || !isTierBand(model)) return model;
  return TIER_ORDER[model] > TIER_ORDER[o.max] ? o.max : model;
}

/** (issue, label set) pairs whose label warnings were already logged. */
const warnedModelLabels = new Set<string>();

function modelLabelsForIssue(
  metadata: IssueMetadata | undefined,
  issueNumber: number | undefined
): ModelLabelOverride {
  const { override, warnings } = parseModelLabels(metadata?.labels ?? []);
  const key = `${issueNumber ?? ""}:${(metadata?.labels ?? []).join(",")}`;
  if (warnings.length > 0 && !warnedModelLabels.has(key)) {
    warnedModelLabels.add(key);
    for (const w of warnings) warnStageDiagnostic(`#${issueNumber ?? "?"}: model label: ${w}`);
  }
  return override;
}

/**
 * Consult the materialized routing-advice file (#581, spike §4.2) for the
 * selector branch. Returns an advisory only when EVERY gate passes: a job
 * class the issue directly names, an advisable (sample-floor-passing) entry
 * for it, a model that maps onto the band vocabulary, and a band that
 * already sits INSIDE the caller's clamps (`withinClamps` returns the band
 * unchanged) — advice re-picks within the candidate set and envelope
 * clamps, never outside them. Anything short of that returns undefined and
 * the axis query alone decides.
 */
function consultEvalAdvice(
  workspaceRoot: string,
  performanceMode: PerformanceMode,
  issueMetadata: IssueMetadata | undefined,
  withinClamps: (band: DefaultModel) => DefaultModel
): NonNullable<ModelDecision["evalAdvisory"]> | undefined {
  const jobClass = jobClassForIssue(issueMetadata);
  if (!jobClass) return undefined;
  const advice = readRoutingAdvice(workspaceRoot);
  if (!advice) return undefined;
  const entry = pickAdvice(
    advice,
    jobClass,
    ROUTING_MODE_FOR_PERFORMANCE[performanceMode],
    undefined,
    getModelRoutingExclusions(workspaceRoot).models
  );
  if (!entry) return undefined;
  const band = modelTierBand(entry.model_id);
  if (!band) return undefined;
  if (withinClamps(band as DefaultModel) !== band) return undefined;
  return {
    modelId: entry.model_id,
    band: band as DefaultModel,
    jobClass,
    effort: entry.effort as ClaudeEffort | undefined,
    backoff: entry.backoff,
  };
}

export function resolveModel(
  stage: PipelineStage,
  workspaceRoot: string,
  issueMetadata?: IssueMetadata,
  issueNumber?: number
): ModelDecision {
  return applyRoutingExclusions(
    resolveModelUnexcluded(stage, workspaceRoot, issueMetadata, issueNumber),
    getModelRoutingExclusions(workspaceRoot)
  );
}

/** A model's USD per 1M token rates, as cache affinity reads them (#55). */
export interface AffinityRates {
  input: number;
  cache_read: number;
  cache_creation_5m: number;
}

/** Input to {@link applyCacheAffinity}; Go pair: `AffinityInput`. */
export interface AffinityInput {
  stage: string;
  candidate: string;
  previous: string;
  same_provider: boolean;
  prev_within_expiry: boolean;
  implicit_cache: boolean;
  warm_prefix_tokens: number;
  rates: (model: string) => AffinityRates | undefined;
}

/** Output of {@link applyCacheAffinity}; Go pair: `AffinityDecision`. */
export interface AffinityDecision {
  model: string;
  kept: boolean;
  penalty_usd: number;
  saving_usd: number;
  reason: string;
}

const AFFINITY_EXEMPT_STAGES = new Set(["issue-pickup", "pr-create", "pr-merge"]);

/**
 * Cache-affinity decision (#55), the mirror of Go's `ApplyCacheAffinity`
 * (internal/orchestrator/cache_affinity.go). Both are driven by
 * internal/orchestrator/testdata/cache_affinity_cases.json. The previous model
 * is kept only when starting the candidate's cache cold costs more than the
 * cheaper candidate saves on the warm prefix, on the same provider.
 *
 * The scheduler is the only router on both dispatch paths (#340) and the one
 * that holds the previous stage's tokens, so it applies the decision; this
 * mirror keeps the extension's reading of the rule identical to Go's.
 */
export function applyCacheAffinity(input: AffinityInput): AffinityDecision {
  const d: AffinityDecision = {
    model: input.candidate,
    kept: false,
    penalty_usd: 0,
    saving_usd: 0,
    reason: "",
  };
  if (input.previous === "" || input.warm_prefix_tokens <= 0) {
    return { ...d, reason: "no_previous" };
  }
  if (input.previous === input.candidate && input.same_provider) {
    return { ...d, reason: "same_model" };
  }
  if (!input.implicit_cache) return { ...d, reason: "no_implicit_cache" };
  if (!input.prev_within_expiry) return { ...d, reason: "expired" };
  const cand = input.rates(input.candidate);
  if (!cand) return { ...d, reason: "unknown_rates" };
  const warm = input.warm_prefix_tokens / 1e6;
  d.penalty_usd = warm * (cand.cache_creation_5m - cand.cache_read);
  if (!input.same_provider) return { ...d, reason: "provider_change" };
  if (AFFINITY_EXEMPT_STAGES.has(input.stage)) return { ...d, reason: "mechanical_stage" };
  const prev = input.rates(input.previous);
  if (!prev) return { ...d, reason: "unknown_rates" };
  d.saving_usd = warm * (prev.input - cand.input);
  if (d.saving_usd <= 0) return { ...d, reason: "candidate_not_cheaper" };
  if (d.penalty_usd > d.saving_usd) {
    return { ...d, model: input.previous, kept: true, reason: "kept_warm" };
  }
  return { ...d, reason: "switch_saves" };
}

/**
 * The `model_routing.excluded_models` / `excluded_efforts` gate (#2063) over a
 * resolved decision — Go's `eligibleDispatchModel` plus the wire-effort
 * descent. Every automatic branch (stage default, selector, advice, floor,
 * escalation) has chosen a band by now, so this ONE check lowers it to the
 * strongest eligible band at or below it, and an excluded effort to the next
 * lower allowed rung. An explicit pin (`env`/`config`) passes: config
 * validation already rejects a pin that names an excluded value. A band with
 * nothing eligible below it is left for dispatch to refuse, as Go does.
 */
export function applyRoutingExclusions(
  decision: ModelDecision,
  exclusions: Exclusions
): ModelDecision {
  if (exclusions.models.length === 0 && exclusions.efforts.length === 0) return decision;
  if (decision.source === "env" || decision.source === "config") return decision;
  if (!isTierBand(decision.model)) return decision;
  const band = eligibleBand("anthropic", decision.model, exclusions) ?? decision.model;
  let effort = decision.effort;
  if (effort !== undefined && exclusions.efforts.includes(effort)) {
    const rung = resolveBandEnvelope("anthropic", band, undefined, exclusions);
    const supported = getModelDescriptor(band, "anthropic")?.supported_efforts ?? [];
    const lower = EFFORT_LEVELS.slice(0, EFFORT_LEVELS.indexOf(effort))
      .reverse()
      .find((e) => supported.includes(e) && !exclusions.efforts.includes(e));
    effort = (lower ?? rung?.effort) as ClaudeEffort | undefined;
  }
  return { ...decision, model: band, effort };
}

function resolveModelUnexcluded(
  stage: PipelineStage,
  workspaceRoot: string,
  issueMetadata?: IssueMetadata,
  issueNumber?: number
): ModelDecision {
  const stageEffort = getStageEffort(stage, workspaceRoot, issueMetadata);

  // Step 0: Performance mode (Issue #3009, Issue #19)
  // Reads `NIGHTGAUGE_PERFORMANCE_MODE` env var or the checkout's
  // `performance-mode.yaml` (`.git/nightgauge-worktree/`, ADR-024 § 7).
  //
  // Modes are policy ENVELOPES (Issue #19): a `[floor, ceiling]` band the
  // adaptive router selects within. A mode that still pins a stage explicitly
  // (Maximum) short-circuits here and returns the pin; every other mode
  // (efficiency/elevated/frontier) has no pins and flows through the routing
  // chain, where its envelope clamps the auto/lightweight/default result.
  // The canonical alias (haiku|sonnet|opus|fable) is consumed by Claude verbatim;
  // non-Claude adapters translate it downstream.
  // See docs/PERFORMANCE_MODES.md — Cross-adapter behavior.
  //
  // The per-stage env override is read FIRST and suppresses the pin (#340).
  // Two docs have promised for a long time that it "wins in every mode", and it
  // did not: a Maximum-mode operator exporting
  // NIGHTGAUGE_PIPELINE_STAGE_MODEL_FEATURE_DEV=haiku got Opus, with no log
  // line. The most specific, most explicit, most ephemeral signal wins; the
  // mode still supplies the effort below.
  const performanceMode = getPerformanceMode(workspaceRoot);
  const envelope = getModeEnvelope(performanceMode);
  const stageEnvModel = getStageEnvModel(stage);
  // The issue's model:* labels (#8). A pin replaces every base the PIPELINE
  // chose — the Maximum pin here and every `withFloor` branch below — and a cap
  // lowers it, both before the minimum_model floor and the routed-tier ceiling.
  // Step 1 (explicit per-stage config) ignores them. Go pair: plannedStageBase
  // and resolveDispatchModel.
  const modelLabels = modelLabelsForIssue(issueMetadata, issueNumber);
  const labelled = (chosen: DefaultModel): DefaultModel =>
    applyModelLabelCap(modelLabels, applyModelLabelPin(modelLabels, chosen));
  if (performanceMode !== "elevated" && !stageEnvModel) {
    const profile = getModeStageProfile(performanceMode, stage);
    if (profile?.model) {
      const routingModeForPerformance = getModelRoutingMode(workspaceRoot);
      return {
        model: modelLabels.source
          ? clampModelToCeiling(
              enforceMinimumModel(labelled(profile.model), getMinimumModel(stage, workspaceRoot)),
              getRoutedTierEnvelope(
                performanceMode,
                stage,
                getMaxModel(workspaceRoot),
                getModelRoutingExclusions(workspaceRoot)
              )
            )
          : profile.model,
        source: "performance-mode",
        mode: routingModeForPerformance,
        effort: profile.effort ?? clampEffortToEnvelope(stageEffort, envelope),
      };
    }
  }
  // Effort is clamped to the mode envelope (Efficiency caps at medium; Maximum
  // raises to high). Explicit config/env/experiment paths below keep their own
  // effort — only the automatic/lightweight/default paths use this value.
  const effort = clampEffortToEnvelope(stageEffort, envelope);

  // Every MODEL the pipeline chooses below is clamped into the stage's
  // routed-tier envelope rather than the raw mode band (#340): a `fable`
  // ceiling belongs to the heavy reasoning stages only, so `feature-validate`
  // and the plumbing stages top out at Opus even under `frontier`. Go clamps
  // against the same narrowed band (routing.RoutedTierEnvelope). Effort keeps
  // the raw envelope — the narrowing is about tiers, not thinking budget.
  //
  // "Every" means every branch below EXCEPT Step 1: the lightweight defaults,
  // the adaptive-policy override (1.6), the A/B assignment (1.7), the
  // selector's pick (2), `ui.core.default_model` (3) and the hardcoded
  // fallback (4). Step 1 — the env override, `pipeline.stage_models`, the
  // manual-mode table — is the operator overriding the mode for one stage, and
  // is returned unclamped on both resolvers.
  const modelEnvelope = getRoutedTierEnvelope(
    performanceMode,
    stage,
    getMaxModel(workspaceRoot),
    getModelRoutingExclusions(workspaceRoot)
  );

  // The `model_routing.minimum_model` floor applies to EVERY tier the pipeline
  // chose, not just the selector's pick (#340). Before this it was reachable
  // only from Step 2, so a run that never reached the selector — no issue
  // metadata (the pre-#340 IPC path passed none), a lightweight stage, an
  // explicit `stage_models` entry, an adaptive-policy override (Step 1.6) or
  // an A/B experiment assignment (Step 1.7) — silently ignored a configured
  // floor that Go's `resolveDispatchModel` was applying to the same config.
  // `withFloor` is that one rule: raise to the floor, then land inside the
  // stage's routed-tier CEILING. The floor half of the envelope is
  // deliberately not re-applied (see `clampModelToCeiling`).
  const minModel = getMinimumModel(stage, workspaceRoot);
  const withFloor = (chosen: DefaultModel): DefaultModel =>
    clampModelToCeiling(enforceMinimumModel(labelled(chosen), minModel), modelEnvelope);

  // Step 1: Check stage-level config (env var > config > defaults based on mode)
  const routingMode = getModelRoutingMode(workspaceRoot);
  const stageModel = getStageModel(stage, workspaceRoot);
  if (stageModel !== undefined) {
    // getStageModel already handles env var priority internally; `stageEnvModel`
    // is the same read Step 0 used, so the source label and the precedence
    // decision cannot disagree about whether an env override exists.
    const source: ModelSource = stageEnvModel ? "env" : "config";
    // The `model_routing.minimum_model` floor binds an explicit per-stage model
    // too (#340). It used to be reachable only from Step 2, so in
    // `model_routing.mode: manual` — where `getStageModel` answers for EVERY
    // stage out of DEFAULT_STAGE_MODELS — the floor was silently inert, while
    // Go's `resolveDispatchModel` applied it. One config, two dispatch paths,
    // a 4×-cost disagreement: `minimum_model.feature-dev: fable` ran Fable on
    // an autonomous run and Sonnet on an extension-driven one.
    //
    // A floor only RAISES, and a raise lands inside the mode's ceiling — the
    // same rule Step 2 applies to its own `enforceMinimumModel` result. The
    // operator's OWN model is exempt from the ceiling (it overrides the mode
    // for that stage), so the clamp may discard the raise but never drop the
    // stage below `stageModel`: forcing a tier must not downgrade.
    const floored = enforceMinimumModel(stageModel, minModel);
    const model =
      floored === stageModel
        ? stageModel
        : enforceMinimumModel(clampModelToCeiling(floored, modelEnvelope), stageModel);
    return { model, source, mode: routingMode, effort };
  }

  // Step 1.5: Built-in per-stage defaults (every mode, #2512). Mirrors
  // stageDefaultModels in internal/orchestrator/dispatch_routing.go.
  // Haiku stages return here and ignore the selector. Exception: pr-create
  // escalates to sonnet when the diff is large, to avoid stalls where haiku
  // cannot produce a complete PR for big changesets.
  // Opus stages fall through: the selector (Step 2) may raise them, never
  // lower them, and with no selector pick they resolve to the default before
  // Step 3.
  const stageDefault = DEFAULT_STAGE_MODELS[stage];
  if (stageDefault === "haiku") {
    if (stage === "pr-create") {
      const threshold = getLargeDiffThreshold(workspaceRoot);
      if (threshold > 0) {
        const diffLines = getDiffLineCount(workspaceRoot);
        if (diffLines > threshold) {
          // Clamp to the mode envelope (e.g. Efficiency caps at sonnet anyway;
          // Maximum's floor would raise it — though Maximum returns pins earlier).
          return {
            model: withFloor(clampModelToEnvelope("sonnet", modelEnvelope)),
            source: "stage-default",
            mode: routingMode,
            effort,
          };
        }
      }
    }
    return {
      model: withFloor(clampModelToEnvelope(stageDefault, modelEnvelope)),
      source: "stage-default",
      mode: routingMode,
      effort,
    };
  }
  // The stage default is a floor under the router's pick, clamped into the
  // envelope like every pipeline-chosen tier.
  const withStageDefault = (chosen: DefaultModel): DefaultModel =>
    withFloor(clampModelToEnvelope(enforceMinimumModel(chosen, stageDefault), modelEnvelope));

  // Step 1.6: Adaptive policy routing override (Issue #1571)
  // Long-horizon override from health-gated policies — applied after env var
  // (env always wins) and lightweight defaults, but before experiment and
  // AutoModelSelector. Only active in automatic or hybrid modes (manual mode
  // uses explicit stage_models which are handled in Step 1).
  //
  // `withFloor`, like every other pipeline-chosen branch (#340). A policy
  // override is the pipeline routing itself from its own health signals, not
  // the operator naming a tier for this stage, so it gets no exemption from
  // the `minimum_model` floor or the routed-tier ceiling — Go's
  // `resolveDispatchModel` applies both to every base it produces, and an
  // unclamped branch here means one config file dispatches two tiers.
  // Step 1.7: Active A/B experiment override (Issue #949)
  // Experiments override auto-selection but not explicit env/config overrides.
  //
  // The assignment is honored; its TIER is bounded (#340). An experiment is a
  // pipeline choice too, and an unclamped one was the last door out of the
  // envelope: an efficiency-mode treatment of `opus` escaped the [haiku,
  // sonnet] band the operator selected, and a `frontier` treatment escaped the
  // `feature-validate` Opus cap MODE_PROFILES.frontier documents as deliberate
  // ("empirically failed validation in dogfooding"). Clamping the tier does not
  // change which arm the issue landed in, so the experiment stays measurable.
  if (issueNumber !== undefined && issueNumber > 0) {
    const experimentConfig = getExperimentConfig(workspaceRoot);
    if (experimentConfig) {
      const assignment = ExperimentManager.assign(issueNumber, stage, {
        name: experimentConfig.name,
        active: experimentConfig.active,
        control: experimentConfig.control,
        treatment: experimentConfig.treatment,
        split_percent: experimentConfig.split_percent,
        target_stages: experimentConfig.target_stages,
        min_runs: experimentConfig.min_runs,
        observation_window: experimentConfig.observation_window,
        min_effect_size: experimentConfig.min_effect_size,
      });
      if (assignment) {
        return {
          model: withFloor(assignment.model as DefaultModel),
          source: "experiment",
          mode: routingMode,
          effort: assignment.effort as ClaudeEffort | undefined,
          experimentAssignment: assignment,
        };
      }
    }
  }

  // Step 2: getStageModel returned undefined → automatic or hybrid mode
  // Try AutoModelSelector if issue metadata is available
  if (issueMetadata) {
    try {
      const stageMatrix = getStageModelsMatrix(workspaceRoot);
      const typeOverrides = getTypeOverrides(workspaceRoot);
      const selectorConfig: Record<string, unknown> = {};
      if (stageMatrix) selectorConfig.stageMatrix = stageMatrix;
      if (typeOverrides) selectorConfig.typeOverrides = typeOverrides;
      const selector = new AutoModelSelector(
        Object.keys(selectorConfig).length > 0
          ? (selectorConfig as Record<string, unknown>)
          : undefined
      );
      // Cost-aware auto-tune (Issue #21): feed historical cost-per-success so
      // the selector can prefer a cheaper model at comparable success. The pick
      // is still clamped to the envelope below, so this operates strictly within
      // the mode band. Warm cache only — never blocks; fail-open to undefined.
      const costPerSuccess = isCostAwareRoutingEnabled(workspaceRoot)
        ? getCostPerSuccessContext(workspaceRoot)
        : undefined;

      // Pass the mode envelope (Issue #19): the selector clamps to [floor,
      // ceiling], caps upgrades at the ceiling, and — only under a fable
      // ceiling — may escalate L/XL planning/dev to Fable.
      const result = selector.selectModel(
        stage,
        issueMetadata,
        undefined,
        costPerSuccess,
        envelope
      );
      const threshold = getConfidenceThreshold(workspaceRoot);

      if (result.confidence >= threshold) {
        // `withFloor` is the same floor + ceiling rule every other branch uses:
        // enforceMinimumModel may raise above the selector's pick, and the raise
        // lands inside the stage's routed-tier ceiling — so a `fable` floor
        // cannot put feature-validate or the plumbing on Fable under `frontier`
        // (#340).
        const model = withStageDefault(result.model as DefaultModel);

        // Eval-advice re-pick (#581, on by default since ADR-021): the advisor
        // slots between the selector's pick and the return, inside the same
        // clamps (`withFloor` gates the advised band). With the key off, no
        // advice file, no matching job class, or sparse evidence, this is inert
        // and the compatibility table's pre-cutover behavior holds exactly.
        if (isEvalRecommendationsEnabled(workspaceRoot)) {
          const advisory = consultEvalAdvice(
            workspaceRoot,
            performanceMode,
            issueMetadata,
            withStageDefault
          );
          if (advisory) {
            return {
              model: advisory.band,
              source: "auto",
              selectionResult: result,
              mode: routingMode,
              effort: advisory.effort ? clampEffortToEnvelope(advisory.effort, envelope) : effort,
              evalAdvisory: advisory,
            };
          }
        }

        return {
          model,
          source: "auto",
          selectionResult: result,
          mode: routingMode,
          effort,
        };
      }
      // Low confidence → fall through to default
    } catch (error) {
      // AutoModelSelector failure → fall through to default (graceful degradation)
      errorStageDiagnostic(`[skillRunner] AutoModelSelector failed for stage ${stage}:`, error);
    }
  }

  // Step 1.5 (continued): an opus stage the selector did not answer for.
  if (stageDefault !== undefined) {
    return {
      model: withStageDefault(stageDefault),
      source: "stage-default",
      mode: routingMode,
      effort,
    };
  }

  // Step 3: Global default (clamped to the mode envelope)
  const defaultModel = getDefaultModel(workspaceRoot);
  if (defaultModel) {
    return {
      model: withFloor(clampModelToEnvelope(defaultModel, modelEnvelope)),
      source: "default",
      mode: routingMode,
      effort,
    };
  }

  // Step 4: Hardcoded fallback (clamped to the mode envelope)
  return {
    model: withFloor(clampModelToEnvelope("sonnet", modelEnvelope)),
    source: "default",
    mode: routingMode,
    effort,
  };
}

/**
 * Size of the purpose-built stderr ring that backs the exit record's
 * `stderr_tail` field (Issue #3605). Narrower than
 * `OUTPUT_ERROR_TAIL_MAX_CHARS` on purpose so the on-disk exit record stays
 * compact. Module-scope + exported since #456 so the cap the stage-exit
 * self-checks have to survive can be exercised directly.
 */
export const STAGE_EXIT_STDERR_TAIL_MAX = 4 * 1024;

/**
 * Keep the LAST `maxChars` characters of `buffer + chunk`.
 *
 * Truncation is from the FRONT: the newest bytes always survive, which is why
 * a self-check appended at stage exit still reaches the exit record even when
 * the ring has been full of subprocess stderr for the whole stage. Exported so
 * that property is testable (#456) — it was previously unreferenced by any
 * test, so nothing noticed which end got cut.
 */
export function appendTail(buffer: string, chunk: string, maxChars: number): string {
  const combined = buffer + chunk;
  if (combined.length <= maxChars) {
    return combined;
  }
  return combined.slice(-maxChars);
}

function formatElapsed(ms: number): string {
  const totalSeconds = Math.max(1, Math.floor(ms / 1000));
  const minutes = Math.floor(totalSeconds / 60);
  const seconds = totalSeconds % 60;
  if (minutes > 0) {
    return `${minutes}m ${seconds}s`;
  }
  return `${seconds}s`;
}

/**
 * If `workspaceRoot` is a per-issue worktree — one WorktreeManager placed
 * outside the tree (#2038), or an in-tree `<canonical>/[.]worktrees/issue-<N>`
 * — return the canonical repo root.
 * Otherwise return null.
 *
 * Used by the stall and cost-cap diagnostic writers (#3204) to mirror their
 * output to the canonical workspace, where AutoRetroService looks. Without
 * the mirror, concurrent-mode runs write the diagnostic into the worktree
 * which is cleaned up after the failure — leaving the retro with no
 * actionable evidence and forcing it to the unknown / pattern-fallback path.
 */
function deriveCanonicalFromWorktree(workspaceRoot: string): string | null {
  const norm = path.resolve(workspaceRoot);
  // A worktree outside the working tree (`<base>/<repo>-issue-<N>`, #2038) has
  // no in-path marker; WorktreeManager records its repo when it creates it.
  const recorded = resolveMainRepoRoot(norm);
  if (recorded !== norm) return recorded;
  const segments = norm.split(path.sep);
  for (let i = segments.length - 1; i > 0; i--) {
    if (/^issue-\d+$/.test(segments[i])) {
      const parent = segments[i - 1];
      if (parent === "worktrees" || parent === ".worktrees") {
        // Slice off both the `issue-N` segment AND the worktree base.
        const canonical = segments.slice(0, i - 1).join(path.sep);
        if (canonical && canonical !== norm) return canonical;
        return null;
      }
    }
  }
  return null;
}

/**
 * On-disk paths of every repository configured in the workspace, for the
 * worktree-containment check (Issue #129).
 *
 * Reads the `RepositoryContextLoader` singleton — the only workspace-aware
 * object reachable from this module. Returns `[]` when the loader is not
 * initialized (unit tests, manual single-stage invocation) or in single-repo
 * mode, both of which mean "no sibling repos to contain".
 */
function resolveContainmentRepoPaths(): string[] {
  try {
    return RepositoryContextLoader.getInstance().getAllRepositoryPaths();
  } catch {
    return [];
  }
}

/**
 * Working directories of every pipeline slot currently running, this one
 * included (#1499).
 *
 * A registered function rather than a singleton read, because
 * `ConcurrentPipelineManager` is constructed in `bootstrap/services.ts` and has
 * no `getInstance()` — and because it is the only object that knows the running
 * set, while this module is the only place that needs it. Unregistered (unit
 * tests, single-stage invocation) reads as "nothing else is running", which is
 * the pre-#1499 behaviour exactly.
 */
let runningWorktreePathsProvider: (() => readonly string[]) | null = null;

/** Register the running-slot source. Pass null to clear (test teardown). */
export function setRunningWorktreePathsProvider(provider: (() => readonly string[]) | null): void {
  runningWorktreePathsProvider = provider;
}

/**
 * Whether this is a packaged extension, rather than an Extension Development or
 * Test host. Only `activate` holds `ExtensionMode`, so it reports it here.
 * Unset reads as packaged: a missed call fails toward the bundle (#2718).
 */
let packagedExtensionHost = true;

/** Record the host's mode. Called first in `activate`. */
export function setExtensionIsPackaged(packaged: boolean): void {
  packagedExtensionHost = packaged;
}

function resolveRunningWorktreePaths(): string[] {
  try {
    return [...(runningWorktreePathsProvider?.() ?? [])];
  } catch {
    return [];
  }
}

/**
 * Write a diagnostic file to the issue's history directory under
 * `workspaceRoot`, and ALSO mirror it under the canonical workspace when
 * `workspaceRoot` is a worktree. Logs the path(s) via the provided onStderr
 * callback for observability. Best-effort: failures are surfaced as warnings
 * and never thrown.
 */
function writeDiagnosticWithMirror(
  workspaceRoot: string,
  issueNumber: number,
  filename: string,
  content: string,
  onStderr?: (s: string) => void
): void {
  const targets = [workspaceRoot];
  const canonical = deriveCanonicalFromWorktree(workspaceRoot);
  if (canonical) targets.push(canonical);

  for (const target of targets) {
    try {
      const histDir = path.join(pipelineStateDir(target), "history", String(issueNumber));
      fs.mkdirSync(histDir, { recursive: true });
      const diagFile = path.join(histDir, filename);
      fs.writeFileSync(diagFile, content, "utf-8");
      onStderr?.(`[skillRunner] Diagnostic written to: ${diagFile}\n`);
    } catch (err) {
      onStderr?.(`[skillRunner] WARNING: Failed to write diagnostic to ${target}: ${err}\n`);
    }
  }
}

// @internal Exported for testing only
export function inferProcessError(
  success: boolean,
  stderrText: string,
  stdoutText: string,
  exitCode: number | null
): Error | undefined {
  if (success) {
    return undefined;
  }
  const base = inferBaseProcessError(stderrText, stdoutText, exitCode);
  if (!base) {
    return undefined;
  }
  const message = withApiErrorEvidence(base.message, stderrText, stdoutText);
  return message === base.message ? base : new Error(message);
}

const API_ERROR_LINE_PREFIX = "API Error:";

/**
 * Add the transport evidence the bounded reason can miss (#3238), mirroring
 * Go's `withAPIErrorEvidence` in internal/orchestrator/scheduler.go:
 *
 *  1. The CLI's last `API Error:` line (stderr first, then non-JSON stdout
 *     lines) is appended when the reason lacks it. Later stderr noise used to
 *     push it out of the 3-line tail, booking a network outage unclassified.
 *  2. When the reason still classifies to nothing and the transcript ends on
 *     `api_retry` events with a null `error_status`, an
 *     `[api_connection_lost]` marker is appended. Any kind the text already
 *     carries wins.
 *
 * @internal Exported for testing only
 */
export function withApiErrorEvidence(
  reason: string,
  stderrText: string,
  stdoutText: string
): string {
  const line = lastApiErrorLine(stderrText, stdoutText);
  let out = reason;
  if (line && !out.includes(line)) {
    out = out ? `${out}\n${line}` : line;
  }
  if (classifyTerminalKind(out) !== undefined) {
    return out;
  }
  const marker = apiRetryExhaustionMarker(stdoutText);
  return marker ? (out ? `${out}\n${marker}` : marker) : out;
}

/** @internal Exported for testing only */
export function lastApiErrorLine(stderrText: string, stdoutText: string): string {
  return lastPrefixedLine(stderrText, false) || lastPrefixedLine(stdoutText, true);
}

function lastPrefixedLine(text: string, skipJson: boolean): string {
  const lines = text.split("\n");
  for (let i = lines.length - 1; i >= 0; i--) {
    const t = lines[i].trim();
    if (!t || (skipJson && (t[0] === "{" || t[0] === "["))) continue;
    if (t.startsWith(API_ERROR_LINE_PREFIX)) return t;
  }
  return "";
}

/**
 * `[api_connection_lost]` marker when the stream-json transcript ends on
 * `api_retry` system events with a null `error_status` (no HTTP answer at
 * all), with no assistant/result event after them. "" otherwise.
 *
 * @internal Exported for testing only
 */
export function apiRetryExhaustionMarker(stdoutText: string): string {
  const lines = stdoutText.split("\n");
  let retries = 0;
  for (let i = lines.length - 1; i >= 0; i--) {
    const t = lines[i].trim();
    if (!t || t[0] !== "{") continue;
    let ev: { type?: unknown; subtype?: unknown; is_error?: unknown; error_status?: unknown };
    try {
      ev = JSON.parse(t);
    } catch {
      continue;
    }
    if (ev.type !== "system") {
      if (ev.type === "result" && ev.is_error === true) return "";
      break;
    }
    if (ev.subtype !== "api_retry") continue;
    if (ev.error_status !== null && ev.error_status !== undefined) return "";
    retries++;
  }
  return retries > 0
    ? `[api_connection_lost] API retries exhausted: ${retries} api_retry event(s), error_status null`
    : "";
}

const UNTRUSTED_PERMISSIONS_ALLOW_WARNING = /^\s*Ignoring \d+ permissions\.allow entries\b/i;

/**
 * Drop CLI stderr lines that never explain a failure — the "Ignoring N
 * permissions.allow entries … not been trusted" warning (#3465) — so they are
 * never reported as the stage's error.
 *
 * @internal Exported for testing only
 */
export function stripBenignStderr(stderrText: string): string {
  return stderrText
    .split("\n")
    .filter((l) => !UNTRUSTED_PERMISSIONS_ALLOW_WARNING.test(l))
    .join("\n")
    .trim();
}

function inferBaseProcessError(
  stderrText: string,
  stdoutText: string,
  exitCode: number | null
): Error | undefined {
  const stderrSignal = stripBenignStderr(stderrText);
  if (stderrSignal.length > 0) {
    return new Error(stderrSignal.split("\n").slice(-3).join("\n"));
  }

  if (stdoutText.length > 0) {
    const streamJsonOutcome = extractStreamJsonError(stdoutText);
    if (streamJsonOutcome.kind === "error") {
      return streamJsonOutcome.error;
    }
    if (streamJsonOutcome.kind === "success") {
      // Protocol-level success — do not invent an error message. The non-zero
      // exit code is still surfaced by the exit-code fallback below.
      return undefined;
    }

    const tailError = extractTailError(stdoutText);
    if (tailError) {
      return tailError;
    }
  }

  return new Error(`Process exited with code ${exitCode ?? "unknown"}`);
}

type StreamJsonOutcome = { kind: "error"; error: Error } | { kind: "success" } | { kind: "absent" };

/** Max length of a `last_bash_command` before it is elided. */
export const LAST_BASH_COMMAND_MAX_CHARS = 500;

/**
 * Extract the `last_bash_command` forensic anchor from one parsed tool call.
 *
 * Returns `undefined` for any non-Bash tool and for a Bash call whose input
 * carries no string `command`, so callers can leave the previous value intact
 * rather than clobbering it with a blank.
 *
 * Exists as a named helper because the CLI delivers tool calls in two shapes —
 * singular `content_block_start` (`parsed.toolName`) and plural assistant-message
 * (`parsed.toolUses[]`) — and the capture must behave identically for both.
 * Reading only the singular shape is why `last_bash_command` was empty in 100%
 * of stage-exit records: the progress monitor read both and counted hundreds of
 * tool events per stage, while the forensic capture read one and saw none. (#147)
 */
export function extractBashCommand(toolName: string, toolInput: unknown): string | undefined {
  if (toolName !== "Bash") return undefined;
  const cmd = (toolInput as { command?: unknown } | undefined)?.command;
  if (typeof cmd !== "string") return undefined;
  return cmd.length > LAST_BASH_COMMAND_MAX_CHARS
    ? cmd.slice(0, LAST_BASH_COMMAND_MAX_CHARS) + "…"
    : cmd;
}

/** How many Bash commands the stage-exit record retains. */
export const RECENT_BASH_MAX_ENTRIES = 10;

/**
 * K for the Bash ring's third self-check arm (#457): deliberately Infinity, so
 * the arm never fires. The tool-call log's arm 3 is sound only because K
 * exceeds how many calls can be in flight at once. That does not hold here: one
 * parallel-tool turn can issue {@link RECENT_BASH_MAX_ENTRIES} or more Bash
 * calls, so "full indexed window, zero exits joined" is also exactly what a
 * healthy stage killed mid-batch looks like. Raise this only alongside a ring
 * larger than any plausible batch; the tool-call log's arm 3 already watches
 * the same tool_result join path for every tool, Bash included.
 */
export const BASH_INDEXED_NEVER_JOINED_MIN_COMMANDS = Infinity;

/** One retained Bash command and the exit code of its tool_result. */
export interface RecentBashEntry {
  /** The command, truncated per {@link LAST_BASH_COMMAND_MAX_CHARS}. */
  cmd: string;
  /**
   * 0 / 1 once the matching tool_result landed; absent when the stage ended
   * before it did. Absent-vs-0 is load-bearing — Go stores it as `*int` so a
   * command that succeeded is distinguishable from one still in flight.
   */
  exit?: number;
}

/**
 * A {@link RecentBashEntry} plus the bookkeeping the ring keeps about it.
 *
 * Deliberately NOT part of {@link RecentBashEntry}: `indexed` is diagnostic
 * state about the stream, not part of the exit record's wire shape, and
 * `snapshot()` rebuilds each entry field-by-field so it can never leak into
 * the persisted `recent_bash` array.
 */
interface RingEntry extends RecentBashEntry {
  /**
   * True when this tool_use arrived with a string id and was written to
   * `byId` — i.e. a later tool_result *could* find it. False means the entry
   * is unreachable by construction: no result will ever bind to it, whatever
   * the CLI sends. (#302)
   */
  indexed: boolean;
}

/**
 * Bounded ring of the most recent Bash commands observed in a stage's stream.
 *
 * Stage subprocesses run with `--no-session-persistence`, so no transcript
 * survives the stage and the exit record is the only durable evidence of what
 * the stage did. A single `last_bash_command` slot made that evidence one
 * command deep: a validate stage that exited with `last_bash_command` = `true`
 * is equally consistent with a benign trailing `|| true` and with a stage that
 * ran no verification at all, and after the fact the two are indistinguishable.
 * Ten commands of context answer that question without a re-run. (#156)
 *
 * Lives outside `runStageSkillHeadless` because that function spawns a
 * subprocess and cannot be exercised cheaply — the same reason
 * {@link extractBashCommand} was extracted in #147.
 */
export class RecentBashRing {
  private readonly entries: RingEntry[] = [];
  /**
   * tool_use id → its entry, for correlating the tool_result that arrives in a
   * later *user* message. Holds only ids still present in the ring; evicted
   * entries are deleted so the map stays bounded alongside it.
   */
  private readonly byId = new Map<string, RingEntry>();

  /**
   * How many tool_results actually JOINED a retained entry over the life of
   * the stage. A lifetime tally, not a property of the current window — an
   * eviction never decrements it, because the question it answers is "did
   * correlation ever work here?", not "how many of the ten retained commands
   * have exits right now".
   *
   * Supporting data for the #302 report, NOT its predicate: correlation is a
   * race (a stage killed mid-command leaves a perfectly well-formed entry
   * unbound) and a lifetime tally cannot describe the ten entries the record
   * actually carries. {@link retainedIndexedCount} decides; this explains.
   */
  private correlated = 0;

  /**
   * Every Bash command observed over the life of the stage, including the ones
   * since evicted. `size` reports the window; this reports the workload, and
   * the two are different numbers the moment a stage runs more than ten
   * commands — so the warning must not conflate them.
   */
  private captured = 0;

  /**
   * Record a Bash tool_use. No-op for every other tool and for a Bash call
   * carrying no string command.
   *
   * The CLI can deliver the *same* tool_use through both the singular
   * `content_block_start` and plural assistant-message shapes. With a single
   * slot that double-report was harmless (the second write stored the same
   * value); a ring would keep five commands twice and silently halve its own
   * depth, so repeat ids are ignored.
   */
  observeToolUse(toolName: string, toolInput: unknown, toolUseId?: string): void {
    const cmd = extractBashCommand(toolName, toolInput);
    if (cmd === undefined) return;
    if (toolUseId !== undefined && this.byId.has(toolUseId)) return;

    // `indexed` is decided here and never revised: it records whether this
    // entry was ever *reachable* by a tool_result, which is a property of the
    // stream shape, not of whether the result happened to arrive before the
    // stage died. (#302)
    const entry: RingEntry = { cmd, indexed: toolUseId !== undefined };
    this.entries.push(entry);
    this.captured++;
    if (toolUseId !== undefined) this.byId.set(toolUseId, entry);

    while (this.entries.length > RECENT_BASH_MAX_ENTRIES) {
      const evicted = this.entries.shift();
      if (!evicted) break;
      for (const [id, candidate] of this.byId) {
        if (candidate === evicted) {
          this.byId.delete(id);
          break;
        }
      }
    }
  }

  /**
   * Bind a tool_result's outcome to the Bash command that produced it.
   *
   * The CLI's tool_result envelope carries no literal exit code, so `is_error`
   * is mapped to 1/0 — enough resolution to answer "did the last thing it ran
   * fail?". Keyed by id rather than by recency, so a result that lands after a
   * newer command started still binds to its own command instead of being
   * dropped (single-slot correlation lost those) or, worse, misattributed.
   */
  observeToolResult(toolUseId: string, isError: boolean): void {
    const entry = this.byId.get(toolUseId);
    if (!entry) return;
    // Count the JOIN, not the report. The CLI can deliver the same result
    // through more than one envelope shape, and a repeat delivery is not a
    // second correlated exit — counting it would let one chatty result mask
    // a stage where nothing else correlated at all.
    if (entry.exit === undefined) this.correlated++;
    entry.exit = isError ? 1 : 0;
  }

  /** Oldest-first copy for serialisation. Entries are cloned, not aliased. */
  snapshot(): RecentBashEntry[] {
    return this.entries.map((e) =>
      e.exit === undefined ? { cmd: e.cmd } : { cmd: e.cmd, exit: e.exit }
    );
  }

  /** The entry backing `last_bash_command` / `last_bash_exit`. */
  last(): RecentBashEntry | undefined {
    return this.entries[this.entries.length - 1];
  }

  /** Number of retained commands; 0 drives the #147 forensic-gap warning. */
  get size(): number {
    return this.entries.length;
  }

  /** See {@link captured} — the lifetime workload, not the retained window. */
  get capturedTotal(): number {
    return this.captured;
  }

  /** See {@link correlated}; reported as supporting data by the #302 arm. */
  get correlatedExits(): number {
    return this.correlated;
  }

  /**
   * How many of the CURRENTLY RETAINED entries were indexed — i.e. how many of
   * the commands the exit record will actually carry could ever have had an
   * exit code bound to them.
   *
   * Zero here, with a non-empty ring, is the #302 shape: every command in the
   * record is unreachable by construction, so `exit` is absent from all of
   * them and `omitempty` makes the record read as healthy and terse. It is a
   * property of the window on purpose — a stage that correlated once early and
   * then drifted for fifty id-less commands evicts its one good entry, and
   * that is precisely the record nothing else notices.
   */
  get retainedIndexedCount(): number {
    let n = 0;
    for (const e of this.entries) if (e.indexed) n++;
    return n;
  }
}

/**
 * The stage's forensic-capture self-check, as a string or nothing (#147/#302).
 *
 * Lives out here for the same reason {@link extractBashCommand} and
 * {@link RecentBashRing} do: the check itself runs inside
 * `runStageSkillHeadless`, which spawns a subprocess and cannot be exercised
 * cheaply, so the condition would otherwise be untestable — and an untestable
 * detector is how #147 stayed silent through 2,533 records.
 *
 * Three arms, one class of defect. In each, the stream parser and the CLI's
 * event shape have diverged and the exit record under-reports while looking
 * healthy and terse, because both `last_bash_command` and `last_bash_exit` are
 * `omitempty`:
 *
 * 1. Tool events parsed, no Bash command captured. The original #147 gap.
 * 2. Bash commands retained, and NONE of them indexed — every `tool_use` still
 *    in the record arrived without a string id, so no `tool_result` could ever
 *    have found them. `size > 0` suppressed arm 1, `recent_bash` is populated,
 *    and every entry's exit code is missing by construction: the stage reads
 *    as "ran ten commands, none of which are known to have failed" (#302).
 * 3. Retained commands indexed, at least
 *    {@link BASH_INDEXED_NEVER_JOINED_MIN_COMMANDS} of them, and zero exits
 *    joined over the stage. Structural mirror of the tool-call log's arm 3,
 *    disabled by K = Infinity because the ring is too small to tell a diverged
 *    join path from a kill mid-batch (#457).
 *
 * Arm 2 asks about *indexed-ness of the retained window*, not about lifetime
 * correlation, because those two answer different questions and only the first
 * one describes the record being written:
 *
 * - a stage killed while its first-and-only command — well-formed id and all —
 *   was still running has zero correlated exits and is perfectly healthy;
 *   blaming the parser there is a confident wrong diagnosis;
 * - a stage that correlated once early and then drifted for fifty id-less
 *   commands has a non-zero lifetime tally, evicts its one good entry, and
 *   ships exactly the "healthy and terse" record this check exists to catch.
 */
export function describeForensicCaptureGap(args: {
  stage: string;
  parsedToolEventCount: number;
  /** Commands still in the ring — the ones the exit record will carry. */
  retainedCommands: number;
  /** How many of those were indexed and could have bound an exit code. */
  retainedIndexedCommands: number;
  /** Lifetime commands observed, including evicted ones. Reported only. */
  capturedTotal: number;
  /** Lifetime tool_results that joined an entry. Reported only. */
  correlatedExits: number;
}): string | undefined {
  const {
    stage,
    parsedToolEventCount,
    retainedCommands,
    retainedIndexedCommands,
    capturedTotal,
    correlatedExits,
  } = args;
  // No tool events parsed at all is a different (and already-reported)
  // condition — a stage that genuinely did nothing, not a capture gap.
  if (parsedToolEventCount <= 0) return undefined;

  if (retainedCommands === 0) {
    return (
      `[forensic-capture-gap] Stage ${stage} parsed ${parsedToolEventCount} tool ` +
      `event(s) but captured no Bash command, so last_bash_command will be absent ` +
      `from the exit record and a retro cannot answer "what was it doing when it ` +
      `died?". The stream parser and the CLI's event shape have likely diverged. ` +
      `(Issue #147)\n`
    );
  }
  // One indexed entry is enough to say the shapes still agree: whether its
  // result arrived is a race with the kill, not a capture defect.
  if (retainedIndexedCommands === 0) {
    return (
      `[forensic-capture-gap] Stage ${stage} parsed ${parsedToolEventCount} tool ` +
      `event(s) and captured ${capturedTotal} Bash command(s) ` +
      `(${correlatedExits} exit(s) correlated over the stage), but NONE of the ` +
      `${retainedCommands} command(s) retained in the exit record carried a usable ` +
      `tool_use id — no tool_result could bind to any of them, so every retained ` +
      `exit code is absent and a retro cannot answer "did the last thing it ran ` +
      `fail?". The stage's tool_use ids and the parser have likely diverged. ` +
      `(Issue #302)\n`
    );
  }
  if (retainedIndexedCommands >= BASH_INDEXED_NEVER_JOINED_MIN_COMMANDS && correlatedExits === 0) {
    return (
      `[forensic-capture-gap] Stage ${stage} retained ${retainedIndexedCommands} ` +
      `indexed Bash command(s) and joined 0 exit code(s) over the stage. The ` +
      `tool_result join path has likely diverged, so every retained command reads ` +
      `as one that quietly succeeded. (Issue #457)\n`
    );
  }
  return undefined;
}

/** How many tool calls the per-stage all-tools log retains (Issue #144). */
export const TOOL_CALL_LOG_MAX_ENTRIES = 200;

/**
 * K for the tool-call log's third self-check arm (#457). K must exceed how many
 * calls a stage can have in flight at once, or a stage killed mid-turn would
 * trip the arm. A turn has at most a handful of calls in flight, never
 * {@link TOOL_CALL_LOG_MAX_ENTRIES}, so a full window of indexed calls with zero
 * results joined cannot be a race with the kill.
 */
export const INDEXED_NEVER_JOINED_MIN_CALLS = TOOL_CALL_LOG_MAX_ENTRIES;

/**
 * One observed tool_use/tool_result pair, in the wire shape the
 * ToolCallRecordSchema expects on `pipeline.stageResult` and, ultimately, the
 * persisted V2RunRecord.tool_calls array — snake_case `duration_ms`, ISO
 * string timestamp — NOT the Dashboard's in-memory `Date`-typed
 * `ToolCallEntry`. This crosses the IPC boundary as JSON, so it must match
 * the schema exactly rather than the UI-local shape. (#144)
 */
export interface ToolCallLogEntry {
  tool: string;
  target?: string;
  timestamp?: string;
  duration_ms?: number;
  result?: string;
  error?: string;
}

/**
 * A {@link ToolCallLogEntry} plus the bookkeeping the log keeps about it.
 *
 * Deliberately NOT part of {@link ToolCallLogEntry}: that interface is the
 * wire shape crossing IPC into `V2RunRecord.tool_calls` and must keep matching
 * Go's `ToolCallRecord` exactly, so `snapshot()` rebuilds each entry
 * field-by-field and these two can never leak into the persisted array. (#402)
 */
interface ToolCallLogRecord extends ToolCallLogEntry {
  /**
   * True when this tool_use arrived with a string id and was written to
   * `byId` — i.e. a later tool_result *could* find it. False means the entry
   * is unreachable by construction: no result will ever bind to it, whatever
   * the CLI sends. Decided at observe time and never revised. (#402)
   */
  indexed: boolean;
  /**
   * True once a tool_result actually joined this entry. The join, not the
   * payload, is what "correlated" means: `result` and `error` are BOTH
   * legitimately absent for a successful call whose tool_result carried no
   * text, so a payload-shaped predicate would recount every redelivery of it.
   */
  joined: boolean;
}

/**
 * Bounded, all-tools call log for a single stage (Issue #144).
 *
 * Same observe/correlate/bound shape as {@link RecentBashRing} but without
 * the Bash-only filter — every tool_use/tool_result pair is captured, not
 * just Bash. Restores the tool-call visibility that the deleted
 * `Dashboard.writeBackupHistoryRecord` used to provide (#143), threaded
 * instead through the existing Go-authoritative `pipeline.stageResult`
 * channel rather than a second history writer.
 *
 * It inherited the ring's correlation hole along with its shape (#402): the
 * join is keyed by `toolUseId`, `tokenParser` drops non-string ids by design
 * (#155/#169), and a stage whose events arrive id-less pushes entries that are
 * never indexed while `observeToolResult` returns silently. Nothing counted
 * that, so the Dashboard rendered rows with no result and no error —
 * indistinguishable from calls that all quietly succeeded. The counters and
 * {@link describeToolCallCorrelationGap} mirror the #302 treatment.
 */
export class ToolCallLog {
  private readonly entries: ToolCallLogRecord[] = [];
  private readonly byId = new Map<string, ToolCallLogRecord>();

  /**
   * Every tool call observed over the life of the stage, including the ones
   * since evicted. `size` reports the window; this reports the workload, and
   * the two differ the moment a stage makes more than
   * {@link TOOL_CALL_LOG_MAX_ENTRIES} calls — so the warning must not conflate
   * them.
   */
  private captured = 0;

  /**
   * How many tool_results actually JOINED a retained entry over the life of
   * the stage. A lifetime tally: eviction never decrements it, because the
   * question it answers is "did correlation ever work here?".
   *
   * Supporting data for the #402 report, NOT its predicate — correlation races
   * the kill, and a lifetime tally cannot describe the entries the record
   * carries. {@link retainedIndexedCount} decides; this explains.
   */
  private correlated = 0;

  /** Record a tool_use for any tool. No-op for calls with no toolName. */
  observeToolUse(toolName: string, toolInput: unknown, toolUseId?: string): void {
    if (!toolName) return;
    if (toolUseId !== undefined && this.byId.has(toolUseId)) return;

    const entry: ToolCallLogRecord = {
      tool: toolName,
      target: extractToolTarget(toolInput),
      timestamp: new Date().toISOString(),
      indexed: toolUseId !== undefined,
      joined: false,
    };
    this.entries.push(entry);
    this.captured++;
    if (toolUseId !== undefined) this.byId.set(toolUseId, entry);

    while (this.entries.length > TOOL_CALL_LOG_MAX_ENTRIES) {
      const evicted = this.entries.shift();
      if (!evicted) break;
      for (const [id, candidate] of this.byId) {
        if (candidate === evicted) {
          this.byId.delete(id);
          break;
        }
      }
    }
  }

  /**
   * Bind a tool_result's outcome to the tool call that produced it.
   *
   * This is also the only moment both ends of the call's interval are known,
   * so it is where `duration_ms` — the wire field the Dashboard already reads
   * and nothing ever wrote — gets populated. Only joined entries get one; an
   * id-less entry stays without, which is exactly the absence
   * {@link describeToolCallCorrelationGap} reports on.
   */
  observeToolResult(toolUseId: string, isError: boolean, resultText?: string): void {
    const entry = this.byId.get(toolUseId);
    if (!entry) return;
    // Count the JOIN, not the payload. The CLI can deliver the same result
    // through more than one envelope shape, and a repeat delivery is not a
    // second correlated result — counting it would let one chatty result mask
    // a stage where nothing else correlated at all.
    if (!entry.joined) {
      this.correlated++;
      entry.joined = true;
      const startedAtMs = entry.timestamp ? Date.parse(entry.timestamp) : Number.NaN;
      if (!Number.isNaN(startedAtMs)) {
        entry.duration_ms = Math.max(0, Math.round(Date.now() - startedAtMs));
      }
    }
    entry.error = isError ? resultText || "error" : undefined;
    entry.result = !isError ? resultText : undefined;
  }

  /**
   * Oldest-first copy for serialisation, in the wire shape only. Rebuilt
   * field-by-field so {@link ToolCallLogRecord}'s diagnostic state cannot reach
   * the persisted `tool_calls` array as schema drift.
   */
  snapshot(): ToolCallLogEntry[] {
    return this.entries.map((e) => {
      const wire: ToolCallLogEntry = { tool: e.tool };
      if (e.target !== undefined) wire.target = e.target;
      if (e.timestamp !== undefined) wire.timestamp = e.timestamp;
      if (e.duration_ms !== undefined) wire.duration_ms = e.duration_ms;
      if (e.result !== undefined) wire.result = e.result;
      if (e.error !== undefined) wire.error = e.error;
      return wire;
    });
  }

  get size(): number {
    return this.entries.length;
  }

  /** See {@link captured} — the lifetime workload, not the retained window. */
  get capturedTotal(): number {
    return this.captured;
  }

  /** See {@link correlated}; reported as supporting data by the #402 arm. */
  get correlatedResults(): number {
    return this.correlated;
  }

  /**
   * How many of the CURRENTLY RETAINED entries were indexed — i.e. how many of
   * the calls the exit record will actually carry could ever have had a result
   * bound to them.
   *
   * Zero here, with a non-empty log, is the #402 shape. It is a property of
   * the window on purpose: a stage that correlated once early and then drifted
   * evicts its one good entry, and that is precisely the record nothing else
   * notices.
   */
  get retainedIndexedCount(): number {
    let n = 0;
    for (const e of this.entries) if (e.indexed) n++;
    return n;
  }
}

/**
 * The tool-call log's correlation self-check, as a string or nothing (#402).
 *
 * Sibling to {@link describeForensicCaptureGap} — same `[forensic-capture-gap]`
 * prefix so existing log greps and #147/#302 triage keep working, same guard,
 * same three-arm structure, same retained-window predicate. Separate function
 * rather than a shared body because the two report different records, count
 * different things, and name different issues; only the shape is common.
 *
 * Lives outside `runStageSkillHeadless` for the reason #147 established: that
 * function spawns a subprocess and cannot be exercised cheaply, and an
 * untestable detector is how the original gap survived 2,533 records.
 *
 * 1. Tool events parsed, no tool call recorded at all — `tool_calls` will be
 *    empty and the Dashboard's feed has nothing to show.
 * 2. Tool calls retained, and NONE of them indexed — every `tool_use` still in
 *    the record arrived without a string id, so no `tool_result` could ever
 *    have found them. Every retained row is missing its result, its error and
 *    its `duration_ms` by construction, and the Dashboard renders that exactly
 *    like a stage where every call succeeded quietly.
 * 3. At least {@link INDEXED_NEVER_JOINED_MIN_CALLS} retained calls indexed,
 *    and zero results joined over the stage. Ids are present, so arm 2 is
 *    silent, yet nothing ever joined: the tool_result join path has diverged
 *    and the record reads as "quietly succeeded" (#457).
 *
 * Read the diagnosis, not the magnitudes: id-less calls cannot be deduped
 * across delivery shapes (#156 keeps both), so in exactly the id-less scenario
 * arm 2 reports, `capturedTotal` and the retained count can reach twice the
 * real workload.
 */
export function describeToolCallCorrelationGap(args: {
  stage: string;
  parsedToolEventCount: number;
  /** Calls still in the log — the ones the exit record will carry. */
  retainedCalls: number;
  /** How many of those were indexed and could have bound a result. */
  retainedIndexedCalls: number;
  /** Lifetime calls observed, including evicted ones. Reported only. */
  capturedTotal: number;
  /** Lifetime tool_results that joined an entry. Reported only. */
  correlatedResults: number;
}): string | undefined {
  const {
    stage,
    parsedToolEventCount,
    retainedCalls,
    retainedIndexedCalls,
    capturedTotal,
    correlatedResults,
  } = args;
  // No tool events parsed at all is a different (and already-reported)
  // condition — a stage that genuinely did nothing, not a capture gap.
  if (parsedToolEventCount <= 0) return undefined;

  if (retainedCalls === 0) {
    return (
      `[forensic-capture-gap] Stage ${stage} parsed ${parsedToolEventCount} tool ` +
      `event(s) but recorded no tool call, so the exit record's tool_calls array ` +
      `will be absent and neither the Dashboard nor a retro can say what the stage ` +
      `actually did. The stream parser and the CLI's event shape have likely ` +
      `diverged. (Issue #402)\n`
    );
  }
  // One indexed entry is enough to say the shapes still agree: whether its
  // result arrived is a race with the kill, not a capture defect.
  if (retainedIndexedCalls === 0) {
    return (
      `[forensic-capture-gap] Stage ${stage} parsed ${parsedToolEventCount} tool ` +
      `event(s) and captured ${capturedTotal} tool call(s) ` +
      `(${correlatedResults} result(s) correlated over the stage), but NONE of the ` +
      `${retainedCalls} tool call(s) retained in the exit record carried a usable ` +
      `tool_use id — no tool_result could bind to any of them, so every retained ` +
      `call carries neither result nor failure detail nor duration_ms, and renders as a ` +
      `call that quietly succeeded. The stage's tool_use ids and the parser have ` +
      `likely diverged. (Issue #402)\n`
    );
  }
  if (retainedIndexedCalls >= INDEXED_NEVER_JOINED_MIN_CALLS && correlatedResults === 0) {
    return (
      `[forensic-capture-gap] Stage ${stage} retained ${retainedIndexedCalls} ` +
      `indexed tool call(s) and joined 0 result(s) over the stage. More calls carry ` +
      `ids than could ever be in flight at once, so this is not a race with the ` +
      `kill: the tool_result join path has likely diverged, and every retained ` +
      `call renders as one that quietly succeeded. (Issue #457)\n`
    );
  }
  return undefined;
}

// ─────────────────────────────────────────────────────────────────────────────
// Stall-ticker decision core (extracted for #498).
//
// These two functions ARE the stall ticker's decision logic. They were inline
// in `runStageSkillHeadless`'s `setInterval` callback, which is only reachable
// by spawning a subprocess and waiting minutes of wall-clock — so the two
// contract tests that guarded them (skillRunner.idleStallKill.test.ts,
// skillRunner.connectivityPause.test.ts) each carried their own copy of the
// logic and asserted against the copy. That is the mirror anti-pattern
// (docs/TESTING.md § Testing Anti-Patterns ### 7): gutting the shipped ticker
// left both files green. Lifting the decision out as named exports is the
// first sanctioned fix — the same call #404 made for `resolveAgentRunnerRoot`.
//
// Both are pure: they take the ticker's mutable state as input and return the
// next state plus what the caller must emit. The caller still owns the I/O
// (stall events, stderr lines, SIGTERM) and the clock.
// ─────────────────────────────────────────────────────────────────────────────

/** Nudge grace period (#3484): deferred kill gives the agent one last chance. */
export const STALL_NUDGE_GRACE_MS = 60_000;

/** Which ceiling fired, when one did. */
export type StallKillPath = "idle" | "hard_cap" | "quota" | "none";

export interface StallKillTickInputs {
  /** ms since the last output or live work (background task, tool call, declared process). */
  idleMs: number;
  /** Idle threshold; 0 disables the idle gate entirely (cold start). */
  stallKillMs: number;
  /** Offline-adjusted elapsed runtime (see `evaluateConnectivityGate`). */
  elapsedMs: number;
  /** Absolute ceiling; 0 disables the hard cap. */
  hardCapMs: number;
  /** Time-cap mode (no meaningful cost signal): the cap is unconditional. */
  timeCapActive: boolean;
  /** #3851: outside time-cap mode the cap only fires with no productive progress. */
  noProductiveProgress: boolean;
  /** #3386/#3448: the API quota bucket is exhausted; fast-fail without grace. */
  quotaFastFailReached: boolean;
  stallKilled: boolean;
  stallKillDisabled: boolean;
  nudgeAttempted: boolean;
  nudgeAtMs: number | undefined;
  nowMs: number;
  nudgeGraceMs: number;
}

export interface StallKillDecision {
  kill: boolean;
  path: StallKillPath;
  /** The caller must emit the `[stall-nudge]` line on this tick. */
  emitNudge: boolean;
  /** Next value of the ticker's `nudgeAttempted`. */
  nudgeAttempted: boolean;
  /** Next value of the ticker's `nudgeAtMs`. */
  nudgeAtMs: number | undefined;
  idleKillThresholdReached: boolean;
  /** The wall-clock cap was crossed (before the #3851 progress gate). */
  hardCapElapsedReached: boolean;
  /** The cap actually fires (after the #3851 progress gate). */
  hardCapReached: boolean;
}

/**
 * The idle-vs-elapsed stall-kill split (#338 / #3155) plus the nudge grace
 * period (#3484) and the progress-gated hard cap (#3851).
 *
 * Idle time — not total elapsed — drives the stall gate, so a productive long
 * stage that is still emitting chunks is never killed for merely running long.
 * The absolute ceiling is enforced separately and, outside time-cap mode, only
 * when the stage is also making no productive progress.
 */
export function evaluateStallKill(args: StallKillTickInputs): StallKillDecision {
  const idleKillThresholdReached = args.stallKillMs > 0 && args.idleMs >= args.stallKillMs;
  const hardCapElapsedReached = args.hardCapMs > 0 && args.elapsedMs >= args.hardCapMs;
  const hardCapReached = args.timeCapActive
    ? hardCapElapsedReached
    : hardCapElapsedReached && args.noProductiveProgress;

  let nudgeAttempted = args.nudgeAttempted;
  let nudgeAtMs = args.nudgeAtMs;
  let emitNudge = false;

  // Reset nudge state when new output arrives (idle threshold no longer met).
  if (!idleKillThresholdReached && nudgeAttempted) {
    nudgeAttempted = false;
    nudgeAtMs = undefined;
  }
  // Hard-cap and quota-fast-fail skip the grace period to avoid cost overruns.
  if (
    idleKillThresholdReached &&
    !hardCapReached &&
    !args.quotaFastFailReached &&
    !nudgeAttempted &&
    !args.stallKilled &&
    !args.stallKillDisabled
  ) {
    nudgeAttempted = true;
    nudgeAtMs = args.nowMs;
    emitNudge = true;
  }

  const pastNudgeGrace =
    nudgeAttempted && nudgeAtMs !== undefined && args.nowMs - nudgeAtMs >= args.nudgeGraceMs;
  const kill =
    ((idleKillThresholdReached && (!nudgeAttempted || pastNudgeGrace)) ||
      hardCapReached ||
      args.quotaFastFailReached) &&
    !args.stallKilled &&
    !args.stallKillDisabled;

  const path: StallKillPath = !kill
    ? "none"
    : hardCapReached
      ? "hard_cap"
      : args.quotaFastFailReached
        ? "quota"
        : "idle";

  return {
    kill,
    path,
    emitNudge,
    nudgeAttempted,
    nudgeAtMs,
    idleKillThresholdReached,
    hardCapElapsedReached,
    hardCapReached,
  };
}

/** What the ticker must do about connectivity on this tick. */
export type ConnectivityGateAction = "pause" | "offline" | "resume" | "proceed";

export interface ConnectivityGateState {
  /** When the current outage started, or null when online/degraded. */
  connectivityOfflineSinceMs: number | null;
  /** Offline time accumulated across outages within this stage. */
  connectivityAccumulatedOfflineMs: number;
}

export interface ConnectivityGateDecision {
  action: ConnectivityGateAction;
  /** The ticker must return early — no kill, escalation, warn or cost checks. */
  suspendChecks: boolean;
  /** The caller must reset `lastChunkAtMs` to `nowMs` (fresh idle budget). */
  resetIdleWindow: boolean;
  /** Length of the outage that just ended; only set on `resume`. */
  offlineDurationMs?: number;
  next: ConnectivityGateState;
}

/**
 * Connectivity-aware stall gating (#3203) and the resume-tick early return
 * (#3247).
 *
 * While the network is offline the subagent is blocked on HTTP and emits no
 * chunks, so every kill/warn check is suspended. On reconnect the outage is
 * accumulated (so it does not count toward the hard cap), the idle window is
 * reset, and the ticker still returns early: `idleMs` was computed before the
 * reset, so running the kill check on the resume tick would fire on the stale
 * offline-window value — the legacy issue 3220 sighting.
 */
export function evaluateConnectivityGate(
  state: ConnectivityGateState,
  args: { connState: ConnectionState; nowMs: number }
): ConnectivityGateDecision {
  if (args.connState === "offline") {
    if (state.connectivityOfflineSinceMs === null) {
      return {
        action: "pause",
        suspendChecks: true,
        resetIdleWindow: false,
        next: { ...state, connectivityOfflineSinceMs: args.nowMs },
      };
    }
    return { action: "offline", suspendChecks: true, resetIdleWindow: false, next: { ...state } };
  }
  if (state.connectivityOfflineSinceMs !== null) {
    const offlineDurationMs = args.nowMs - state.connectivityOfflineSinceMs;
    return {
      action: "resume",
      suspendChecks: true,
      resetIdleWindow: true,
      offlineDurationMs,
      next: {
        connectivityOfflineSinceMs: null,
        connectivityAccumulatedOfflineMs:
          state.connectivityAccumulatedOfflineMs + offlineDurationMs,
      },
    };
  }
  return { action: "proceed", suspendChecks: false, resetIdleWindow: false, next: { ...state } };
}

/**
 * Every stage-exit forensic self-check, composed in one place (#456).
 *
 * The two detectors above are pure and unit-tested; the code that CALLED them
 * was not. It lived inline in `runStageSkillHeadless`'s close handler — a
 * function that spawns a subprocess — so the argument mapping, the two-arm
 * ordering and the append to the exit-record tail were unreachable from any
 * test. Mutation proved it: deleting either emission block wholesale, or
 * swapping `retainedIndexedCalls` for the log's `size`, passed the full
 * package suite. A detector nothing calls is exactly as silent as a detector
 * that does not exist, which is the failure #147 and #402 were about.
 *
 * This is the ONLY producer of the `[forensic-capture-gap]` lines the runner
 * appends; the close handler is one call plus one {@link appendTail} loop.
 *
 * @returns the warnings to emit, in emission order, each already newline
 * terminated. Empty on a healthy stage — the common case.
 */
export function composeStageExitSelfChecks(args: {
  stage: string;
  parsedToolEventCount: number;
  ring: RecentBashRing;
  log: ToolCallLog;
}): string[] {
  const { stage, parsedToolEventCount, ring, log } = args;
  const warnings: string[] = [];

  // #147/#302 — the Bash ring behind `last_bash_command` / `recent_bash`.
  const bashGap = describeForensicCaptureGap({
    stage,
    parsedToolEventCount,
    retainedCommands: ring.size,
    retainedIndexedCommands: ring.retainedIndexedCount,
    capturedTotal: ring.capturedTotal,
    correlatedExits: ring.correlatedExits,
  });
  if (bashGap) warnings.push(bashGap);

  // #402 — the same divergence one level up, in the all-tools log (#144).
  // `retainedIndexedCalls` is the log's INDEXED count, never its `size`: the
  // arm asks "could any retained row ever have bound a result?", and `size`
  // answers a different question that is non-zero in exactly the shape being
  // reported, silently suppressing the warning.
  const toolCallGap = describeToolCallCorrelationGap({
    stage,
    parsedToolEventCount,
    retainedCalls: log.size,
    retainedIndexedCalls: log.retainedIndexedCount,
    capturedTotal: log.capturedTotal,
    correlatedResults: log.correlatedResults,
  });
  if (toolCallGap) warnings.push(toolCallGap);

  return warnings;
}

/**
 * Best-effort target extraction shared with the Dashboard's live tool-call
 * feed (see `SkillRunner.ts`'s `onToolCall` target derivation) — file_path,
 * then command (truncated), then pattern, else undefined.
 */
function extractToolTarget(toolInput: unknown): string | undefined {
  const input = toolInput as Record<string, unknown> | undefined;
  if (typeof input?.file_path === "string") return input.file_path;
  if (typeof input?.command === "string") return (input.command as string).substring(0, 100);
  if (typeof input?.pattern === "string") return input.pattern;
  return undefined;
}

/**
 * Reports whether the CLI's result envelope blames the API layer rather than
 * the agent's work.
 *
 * Reads the structured `terminal_reason` field instead of pattern-matching the
 * human-readable `result` string. #227: `ClassifyTerminalKind`'s allowlist
 * covered `socket connection was closed`, `connection reset`, and `connection
 * refused`; the live failure said **`Connection closed mid-response`**. Missing
 * by one word cost $21.54, halted the fleet, and charged a lifetime failure to
 * two unrelated issues in two repos that were merely the runs in flight when
 * the socket dropped.
 *
 * Enumerating phrasings cannot be made complete — the next wording change
 * reopens the same hole at the same price. The envelope already states the
 * category, so read that.
 *
 * Deliberately broad: every `api_error` is environmental by construction (the
 * request reached the API layer and the API layer is what failed), so the right
 * default is the transient path — short backoff, no queue pause, no lifetime
 * increment. A genuinely permanent API error costs one retry before surfacing,
 * which is strictly cheaper than halting the fleet on a blip. More specific
 * transient kinds still win: `api_overloaded` is matched before
 * `api_connection_lost` in both classifiers.
 */
function isApiTransportFailure(envelope: Record<string, unknown>): boolean {
  return envelope["terminal_reason"] === "api_error";
}

/**
 * True when an is_error result envelope is a provider billing rejection
 * (#3761): Anthropic's `billing_error` / `Credit balance is too low`, observed
 * with `api_error_status: 400`. Read only from the terminal envelope, never
 * from transcript prose, so a model writing about credit balances is not one.
 */
export function isProviderBillingRejection(
  envelope: Record<string, unknown>,
  message: string
): boolean {
  const lower = message.toLowerCase();
  if (lower.includes("billing_error") || lower.includes("credit balance")) return true;
  // Structured fields only: other envelope fields (permission_denials'
  // tool_input) can quote repository text that names billing_error.
  const error = envelope["error"];
  if (error !== null && typeof error === "object") {
    const type = (error as Record<string, unknown>)["type"];
    if (typeof type === "string" && type.toLowerCase() === "billing_error") return true;
  } else if (typeof error === "string" && error.toLowerCase().includes("billing_error")) {
    return true;
  }
  return false;
}

/**
 * Returns the first entry of an is_error envelope's top-level `errors` array
 * that names Claude Code's `auto_mode_unchecked` permission-check outage
 * (#3941), or undefined. Entries are strings or objects whose `type` /
 * `message` are rendered. Only `errors` is read, never `result`: the agent can
 * write the token in its own prose.
 */
export function findAutoModeUncheckedEntry(envelope: Record<string, unknown>): string | undefined {
  const errors = envelope["errors"];
  if (!Array.isArray(errors)) return undefined;
  for (const entry of errors) {
    let text = "";
    if (typeof entry === "string") {
      text = entry;
    } else if (entry !== null && typeof entry === "object") {
      const rec = entry as Record<string, unknown>;
      text = [rec["type"], rec["message"]]
        .filter((v): v is string => typeof v === "string")
        .map((v) => v.trim())
        .join(" ");
    }
    text = text.trim();
    if (text.toLowerCase().includes("auto_mode_unchecked")) return text;
  }
  return undefined;
}

// Claude Code stream-json emits a terminal envelope `{type:"result", is_error, result, subtype}`
// when the CLI exits. When is_error is true, `result` carries the real cause. When it is false
// the CLI succeeded at the protocol level even if the process returned non-zero (e.g. wrapper
// script issues), so we do not invent an error message from stream bodies.
export function extractStreamJsonError(stdoutText: string): StreamJsonOutcome {
  const lines = stdoutText.split("\n");
  for (let i = lines.length - 1; i >= 0; i--) {
    const line = lines[i]?.trim();
    if (!line || line[0] !== "{") continue;
    let parsed: Record<string, unknown>;
    try {
      parsed = JSON.parse(line) as Record<string, unknown>;
    } catch {
      continue;
    }
    if (parsed["type"] !== "result") continue;
    if (parsed["is_error"] === true) {
      const result = parsed["result"];
      const subtype = parsed["subtype"];
      const base =
        typeof result === "string" && result.trim().length > 0
          ? result.trim()
          : typeof subtype === "string" && subtype.trim().length > 0
            ? subtype.trim()
            : "Stream-json result envelope reported is_error without a message";
      // The Claude CLI can emit subtype:"success" on an is_error:true envelope
      // (a CLI quirk, not a real success signal) — never let it prefix the
      // message as if it were an informative subtype. #194.
      const message =
        typeof subtype === "string" && subtype !== base && subtype !== "success"
          ? `${subtype}: ${base}`
          : base;
      // A billing rejection parks the issue for an operator (#3761): every
      // retry meets the same account until credit is added or auth switched.
      // Checked first so a transport `terminal_reason` cannot route it to a
      // retrying kind. The provider's text is kept verbatim after the marker.
      if (isProviderBillingRejection(parsed, message)) {
        return { kind: "error", error: new Error(`[provider-billing] ${message}`) };
      }
      // Anthropic session/usage limits arrive here as a normal is_error result
      // (e.g. "success: You've hit your session limit · resets 10:30am
      // (America/Denver)"), NOT as a structured rate_limit_event. Normalize
      // them to the canonical environmental-quota marker so the existing
      // recovery path engages — global quota cooldown until resetsAt, no
      // terminal halt, no lifetime-failure-cap increment, auto-resume on reset
      // — instead of failing the run and pausing for manual triage. #3792.
      if (isAnthropicSessionLimit(message)) {
        const resetsAt = parseSessionLimitResetsAt(message);
        const resetSuffix = resetsAt !== undefined ? ` resetsAt=${resetsAt}` : "";
        return {
          kind: "error",
          error: new Error(`[rate-limit-quota-exhausted] ${message};${resetSuffix}`),
        };
      }
      // Claude Code's auto-mode permission check was unavailable, so the
      // harness refused tool calls (#3941). The cause is in `errors`, not in
      // the agent's closing `result`, which would otherwise be booked as
      // subagent_crash and halt the repository. Transient: retried with a
      // short backoff. Checked after billing and the session limit, and skipped when the
      // message names a model cap or quota (the permission check is itself a
      // model call and fails with them), so their recovery paths still engage.
      const autoModeEntry = findAutoModeUncheckedEntry(parsed);
      const claimedKind = classifyTerminalKind(message);
      if (
        autoModeEntry !== undefined &&
        claimedKind !== "model_unavailable" &&
        claimedKind !== "rate_limit_quota_exhausted"
      ) {
        return {
          kind: "error",
          error: new Error(
            `[harness-permission-check-unavailable] Claude Code auto-mode permission check unavailable; harness refused tool calls: ${autoModeEntry}`
          ),
        };
      }
      // Same normalization for an API-layer failure (#227). The envelope states
      // the category in `terminal_reason`; stamping the canonical kind token
      // here means both downstream classifiers recognise it without either one
      // having to guess from the prose.
      if (isApiTransportFailure(parsed)) {
        return {
          kind: "error",
          error: new Error(`[api_connection_lost] ${message}`),
        };
      }
      return { kind: "error", error: new Error(message) };
    }
    return { kind: "success" };
  }
  return { kind: "absent" };
}

// Fallback for non-stream-json output (Codex structured JSON lines, plain text).
// Walks backward through non-empty lines, skipping SDK tool_result / tool_use / assistant /
// user wrappers so we do not present file contents as an error message.
function extractTailError(stdoutText: string): Error | undefined {
  const candidates: string[] = [];
  const lines = stdoutText.split("\n");
  for (let i = lines.length - 1; i >= 0 && candidates.length < 3; i--) {
    const line = lines[i]?.trim();
    if (!line) continue;
    if (line[0] === "{") {
      let parsed: Record<string, unknown> | null;
      try {
        parsed = JSON.parse(line) as Record<string, unknown>;
      } catch {
        parsed = null;
      }
      if (parsed) {
        // Codex adapter: { level, message } or { error }
        if (typeof parsed["message"] === "string" && (parsed["message"] as string).trim()) {
          return new Error((parsed["message"] as string).trim());
        }
        if (typeof parsed["error"] === "string" && (parsed["error"] as string).trim()) {
          return new Error((parsed["error"] as string).trim());
        }
        // Stream-json wrapper we do not want to echo back as an "error"
        const type = parsed["type"];
        if (
          type === "user" ||
          type === "assistant" ||
          type === "system" ||
          type === "tool_result" ||
          type === "tool_use" ||
          "tool_use_result" in parsed
        ) {
          continue;
        }
      }
    }
    candidates.unshift(line);
  }
  if (candidates.length === 0) return undefined;
  return new Error(candidates.join("\n"));
}

/**
 * Classify an error from stderr content using local keyword detection.
 *
 * Matches billing, rate limit, auth, network, and token limit indicators.
 * Billing is checked first (#3761): its 400 rejection is not a wait or a retry.
 * Returns "unknown" if no pattern matches.
 *
 * @see Issue #2573 — CLI error classification
 * @internal Exported for testing only
 */
export function classifyError(stderrText: string): ErrorCategory {
  const lower = stderrText.toLowerCase();
  // Billing first (#3761): Anthropic's rejection carries `400`, and its fix is
  // credit or authentication, not a wait or a retry.
  if (
    lower.includes("billing_error") ||
    lower.includes("credit balance") ||
    lower.includes("[provider-billing]")
  ) {
    return "billing";
  }
  if (
    lower.includes("rate limit") ||
    lower.includes("429") ||
    lower.includes("too many requests") ||
    lower.includes("quota exceeded") ||
    // Anthropic session/usage limit — transient, same recovery class. #3792
    lower.includes("session limit") ||
    lower.includes("usage limit")
  ) {
    return "rate_limit";
  }
  if (
    lower.includes("401") ||
    lower.includes("403") ||
    lower.includes("unauthorized") ||
    lower.includes("forbidden") ||
    lower.includes("permission denied")
  ) {
    return "auth";
  }
  if (
    lower.includes("connection") ||
    lower.includes("timeout") ||
    lower.includes("econnreset") ||
    lower.includes("network") ||
    lower.includes("dns")
  ) {
    return "network";
  }
  if (
    lower.includes("token limit") ||
    lower.includes("context length") ||
    lower.includes("max_tokens")
  ) {
    return "token_limit";
  }
  return "unknown";
}

/**
 * Get the next stage after the given stage
 */
export function getNextStage(currentStage: PipelineStage): PipelineStage | null {
  const currentIndex = STAGE_ORDER.indexOf(currentStage);
  if (currentIndex === -1 || currentIndex === STAGE_ORDER.length - 1) {
    return null;
  }
  return STAGE_ORDER[currentIndex + 1];
}

/**
 * Get human-readable stage label
 */
export function getStageLabel(stage: RunnableStage): string {
  const labels: Record<RunnableStage, string> = {
    "pipeline-start": "Initialize",
    "issue-pickup": "Issue Pickup",
    "feature-planning": "Feature Planning",
    "feature-dev": "Feature Development",
    "feature-validate": "Feature Validation",
    "pr-create": "PR Creation",
    "pr-merge": "PR Merge",
    "pipeline-finish": "Completion",
    [REFINEMENT_STAGE]: "Issue Refinement",
  };
  return labels[stage];
}

/**
 * The binary to spawn for a `nightgauge` verb from this host.
 *
 * Tiers 1-3 read a VSCode setting and the extension bundle. Either can be
 * unavailable — during activation, or in a host that is not the extension
 * host at all — and that is precisely what BinaryResolver's PATH tier is
 * for. Fall back to the bare name rather than failing the stage on a
 * resolver that could not answer.
 */
function skillBinary(): string {
  try {
    return BinaryResolver.fromVSCode().resolveSync() ?? "nightgauge";
  } catch {
    return "nightgauge";
  }
}

/**
 * Skill roots for this host, in search order (first match wins).
 *
 * A root is a directory CONTAINING skill directories, not a SKILL.md path.
 *
 * This gathers what only the extension host knows and takes the answer from
 * `nightgauge skill roots`, the one implementation of the order (#2718, ADR 016
 * amendment): the bundle path, with the #3883 self-heal, and whether this is a
 * Development or Test host. The operator's override reaches the binary through
 * the inherited environment. Keep ordering out of this function.
 *
 * `workspaceRoot` is the root the run is pinned to, which on a pipeline run is
 * the per-issue worktree; without one, the first workspace folder.
 *
 * Throws on failure rather than ordering locally. A second implementation is
 * the drift this replaced, and a stage cannot render without the binary anyway.
 */
export function resolveSkillRoots(
  workspaceRoot: string | undefined = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath
): string[] {
  const args = ["skill", "roots", "--json"];
  if (workspaceRoot) args.push("--workspace", workspaceRoot);

  // Skills bundled inside the extension's dist/. This is how standalone repos
  // (customers) find pipeline skills without the nightgauge source repo as a
  // workspace sibling. Self-heal past a garbage-collected extension dir
  // (auto-update GC): resolve to VS Code's recorded sibling bundle (#3883, #360).
  const ext = vscode.extensions.getExtension("nightgauge.nightgauge");
  const bundleRoot = resolveExtensionBundleRoot(ext?.extensionPath);
  if (bundleRoot) args.push("--bundle", path.join(bundleRoot, "dist", "skills"));

  if (!packagedExtensionHost) args.push("--workspace-first");

  let stdout: string;
  try {
    stdout = execFileSync(skillBinary(), args, { encoding: "utf-8" });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    throw new Error(`skill roots failed: ${detail}`, { cause: err });
  }

  let roots: unknown;
  try {
    const envelope = JSON.parse(stdout) as { roots?: unknown; include_cache_dir?: unknown };
    roots = envelope.roots;
    includeCacheDir =
      typeof envelope.include_cache_dir === "string" && path.isAbsolute(envelope.include_cache_dir)
        ? envelope.include_cache_dir
        : undefined;
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    throw new Error(`skill roots returned unparseable output: ${detail}`, { cause: err });
  }
  if (!Array.isArray(roots) || !roots.every((root) => typeof root === "string")) {
    throw new Error("skill roots returned no roots list");
  }
  return roots as string[];
}

/**
 * Where `skill render` writes rewritten include copies (#2789), as the binary
 * last reported it from `skill roots --json`. Undefined until then.
 */
let includeCacheDir: string | undefined;

/** Test seam: set the include cache directory claudeSkillsDirArgs grants. */
export function setIncludeCacheDirForTest(dir: string | undefined): void {
  includeCacheDir = dir;
}

/**
 * Claude flags that make the resolved skills tree readable under a default
 * user's permissions, with file-tool writes to it denied (#2718). The same
 * contract as claudeSkillsDirArgs in internal/execution/adapters/claude.go,
 * including one Edit rule per path form, why Edit alone stops file writes, and
 * its reason for skipping a tree inside the stage's working directory.
 */
export function claudeSkillsDirArgs(skillPath: string, cwd: string | undefined): string[] {
  // The binary locates <root>/<dir>/SKILL.md or <root>/<dir>.md.
  const skillDir = path.dirname(skillPath);
  const root = path.basename(skillPath) === "SKILL.md" ? path.dirname(skillDir) : skillDir;
  const dirs: string[] = [];
  if (path.isAbsolute(root) && !isPathWithin(root, cwd)) dirs.push(root);
  // The render's rewritten include copies are read at run time too (#2789);
  // granted once a render has created the directory, as the Go adapter does.
  if (includeCacheDir && isRealDirectory(includeCacheDir) && !isPathWithin(includeCacheDir, cwd)) {
    dirs.push(includeCacheDir);
  }
  if (dirs.length === 0) return [];
  const args: string[] = [];
  const deny: string[] = [];
  for (const dir of dirs) {
    args.push("--add-dir", dir);
    for (const form of skillsTreeForms(dir)) {
      deny.push(`Edit(//${form.split(path.sep).join("/").replace(/^\/+/, "")}/**)`);
    }
  }
  return [...args, "--disallowedTools", deny.join(",")];
}

function isRealDirectory(dir: string): boolean {
  try {
    return fs.lstatSync(dir).isDirectory();
  } catch {
    return false;
  }
}

/** Variable a stage is handed the run's knowledge base in, as KnowledgeDirEnvVar in Go. */
export const KNOWLEDGE_DIR_ENV_VAR = "NIGHTGAUGE_KNOWLEDGE_DIR";

/**
 * Whether the checkout at `dir` commits its knowledge base. `nightgauge
 * knowledge tracked` answers, so the ignore rules are judged in one place
 * (config.KnowledgeTracked). Any failure or other output reads as "no", the
 * default; a failure is logged, because pickup may have answered "yes".
 */
function knowledgeTracked(dir: string): boolean {
  try {
    const out = execFileSync(skillBinary(), ["knowledge", "tracked", "--workdir", dir], {
      encoding: "utf-8",
      timeout: 5_000,
      stdio: ["ignore", "pipe", "ignore"],
    });
    return (JSON.parse(String(out)) as { tracked?: unknown } | null)?.tracked === true;
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    console.warn(`[skillRunner] knowledge tracked failed; using the main checkout: ${detail}`);
    return false;
  }
}

/**
 * The run's knowledge base, absolute — the twin of config.RunKnowledgeDir in Go
 * (#2798). A worktree that commits its knowledge base keeps its own (#4276);
 * otherwise it is the MAIN checkout's `.nightgauge/knowledge`. A worktree
 * resolves to its main checkout through the in-tree marker or the recorded
 * worktree, else through git's common dir; a main checkout or a non-git dir
 * resolves to itself. `""` when there is no workspace root.
 */
export function stageKnowledgeDir(workspaceRoot: string | undefined): string {
  if (!workspaceRoot) return "";
  const norm = path.resolve(workspaceRoot);
  let root = resolveMainRepoRoot(norm);
  if (root === norm) {
    try {
      const out = execFileSync(
        "git",
        ["rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir"],
        { cwd: norm, encoding: "utf-8", timeout: 5_000, stdio: ["ignore", "pipe", "ignore"] }
      );
      const [gitDir, commonDir] = String(out ?? "")
        .trim()
        .split("\n");
      if (gitDir && commonDir && path.resolve(gitDir) !== path.resolve(commonDir)) {
        root = path.dirname(path.resolve(commonDir));
      }
    } catch {
      // Not a checkout, or git unavailable: the dir itself, as RunKnowledgeDir.
    }
  }
  if (root !== norm && knowledgeTracked(norm)) root = norm;
  return path.join(root, ".nightgauge", "knowledge");
}

/**
 * Claude flags that make the knowledge base a working directory, so a stage in
 * a worktree can also write PRD/decisions/lessons into the main checkout (#2798).
 * The twin of claudeKnowledgeDirArgs in internal/execution/adapters/claude.go.
 */
export function claudeKnowledgeDirArgs(knowledgeDir: string): string[] {
  return knowledgeDir ? ["--add-dir", knowledgeDir] : [];
}

/**
 * Start claude with only the run's own tools: the repository's MCP servers and
 * none of the operator's (the SDK's claudeOwnTools.ts). Every claude launch here
 * goes through it. Servers that cannot be written throw, as a failed spawn does.
 */
function spawnClaude(
  args: string[],
  cwd: string,
  env: NodeJS.ProcessEnv,
  onStderr?: (text: string) => void
): ChildProcess {
  const { path: mcpConfig, warnings } = writeClaudeMcpConfig(cwd, env);
  for (const warning of warnings) onStderr?.(`[skillRunner] ${warning}\n`);
  const cleanUp = (): void => {
    if (mcpConfig) removeHandoffFile(mcpConfig);
  };
  try {
    const proc = spawn("claude", withClaudeOwnTools(args, mcpConfig), {
      cwd,
      shell: false,
      stdio: ["pipe", "pipe", "pipe"],
      env: { ...env, ...CLAUDE_OWN_TOOLS_ENV },
    });
    proc.on("close", cleanUp);
    proc.on("error", cleanUp);
    return proc;
  } catch (err) {
    cleanUp();
    throw err;
  }
}

/** `env` with the knowledge-dir variable set to `dir`, or removed when `dir` is empty. */
function interactiveKnowledgeEnv(env: NodeJS.ProcessEnv, dir: string): NodeJS.ProcessEnv {
  const out = { ...env };
  if (dir) out[KNOWLEDGE_DIR_ENV_VAR] = dir;
  else delete out[KNOWLEDGE_DIR_ENV_VAR];
  return out;
}

/** Top-level system symlinks a path is reached through, as openCodeSystemAliases. */
const SYSTEM_PATH_ALIASES = ["/tmp"];

/**
 * Every form in which a tool call can name `root`: as given, resolved through
 * symlinks, and the resolved form re-rooted on a system alias. /private/tmp/x is
 * also /tmp/x on macOS. Realpath cannot find an alias form, which points AT the
 * path rather than out of it. Matches openCodePathForms in opencode_guard.go.
 */
function skillsTreeForms(root: string): string[] {
  const resolved = resolvedPath(root);
  const forms = [path.normalize(root), resolved];
  for (const alias of SYSTEM_PATH_ALIASES) {
    const target = resolvedPath(alias);
    if (target === alias) continue;
    if (resolved === target || resolved.startsWith(`${target}${path.sep}`)) {
      forms.push(path.join(alias, path.relative(target, resolved)));
    }
  }
  return [...new Set(forms)];
}

function isPathWithin(candidate: string, dir: string | undefined): boolean {
  if (!dir) return false;
  const rel = path.relative(resolvedPath(dir), resolvedPath(candidate));
  return rel === "" || (rel !== ".." && !rel.startsWith(`..${path.sep}`) && !path.isAbsolute(rel));
}

function resolvedPath(target: string): string {
  try {
    return fs.realpathSync(target);
  } catch {
    return target;
  }
}

/**
 * Find the SKILL.md file for a stage.
 *
 * Exported for use by context schema repair (Issue #2552) and SkillLoader,
 * which need the PATH rather than the composed text. The stage-execution paths
 * do NOT use this — they pass `resolveSkillRoots()` to the binary and take the
 * resolved path back from the render envelope, so location is answered once.
 *
 * @param workspaceRoot - The run's pinned root (its worktree). Omitted, the
 *   roots fall back to the first workspace folder, which is only right for a
 *   caller with no pinned run (#2799).
 */
export function findSkillFile(stage: PipelineStage, workspaceRoot?: string): string | null {
  const skillDir = STAGE_TO_SKILL_DIR[stage];

  let roots: string[];
  try {
    roots = resolveSkillRoots(workspaceRoot);
  } catch (err) {
    // Keep the null contract for schema repair and SkillLoader, but name the
    // cause: a broken binary is not a missing skill.
    console.warn(`findSkillFile(${stage}): ${err instanceof Error ? err.message : String(err)}`);
    return null;
  }
  for (const root of roots) {
    const skillPath = path.join(root, skillDir, "SKILL.md");
    if (fs.existsSync(skillPath)) {
      return skillPath;
    }
  }

  return null;
}

/**
 * A composed skill: the executable body plus the frontmatter declarations the
 * dispatcher needs to build a tool allowlist.
 */
export interface RenderedSkill {
  /** Composed body: frontmatter stripped, includes expanded, overlays
   *  injected, skill-relative paths rewritten to absolute. Ready to prompt. */
  content: string;
  allowedTools: string[];
  /**
   * The allowed-tools the skill declares, as the render reports them: empty
   * when it declares none, where `allowedTools` holds the default set. A
   * headless render's list is the one a non-interactive run is granted.
   */
  declaredAllowedTools: string[];
  mcpTools: string[];
  programmaticTools?: string[];
  /** Absolute path of the SKILL.md the binary resolved. */
  skillPath: string;
  /** Absolute directory of that SKILL.md (exported as NIGHTGAUGE_SKILL_DIR). */
  skillDir: string;
  /** Overlay cascade keys the model resolved to; empty means base-only. */
  resolvedKeys: string[];
}

/** Frontmatter that declares no allowed-tools gets the historical default. */
const DEFAULT_ALLOWED_TOOLS = ["Read", "Write", "Edit", "Glob", "Grep", "Bash", "Task"];

/** Shape of `nightgauge skill render --json --include-content`. */
interface SkillRenderEnvelope {
  content?: string;
  skill_path?: string;
  allowed_tools?: string[];
  mcp_tools?: string[];
  programmatic_tools?: string[];
  resolved_keys?: string[];
}

/**
 * Compose a stage's executable skill text through `nightgauge skill render` —
 * the ONE composer (#78, ADR 016 §4).
 *
 * `model` selects the overlay cascade, so it must be the model that will
 * ACTUALLY be spawned: the value out of the stage resolver / AutoModelSelector
 * after escalation, floors and downgrades, not a configured tier alias. Pass
 * undefined when the model is genuinely unknown (the interactive path, where
 * the user's own session model runs) — an empty model resolves no keys and
 * renders base-only, which is the documented fail-open answer.
 *
 * Throws on failure rather than falling back to a local composer. A second
 * implementation is precisely the drift #78 removed, and the binary is already
 * a hard dependency of every stage run (the Go scheduler drives them over IPC),
 * so a missing binary is an install defect that should say so out loud.
 */
export function renderSkill(
  stage: PipelineStage,
  model?: string,
  adapter?: string,
  headless = false,
  workspaceRoot?: string
): RenderedSkill {
  const roots = resolveSkillRoots(workspaceRoot);
  if (roots.length === 0) {
    throw new Error(`No skills root available for stage ${stage} (no workspace folder, no bundle)`);
  }

  const binary = skillBinary();
  const args = ["skill", "render", "--stage", stage, "--json", "--include-content"];
  if (model) args.push("--model", model);
  if (adapter) args.push("--adapter", adapter);
  // A headless dispatch gets the tools a non-interactive run is granted, and
  // the binary refuses a skill left with none (#2390).
  if (headless) args.push("--headless");
  for (const root of roots) {
    args.push("--skills-root", root);
  }

  let stdout: string;
  try {
    stdout = execFileSync(binary, args, {
      encoding: "utf-8",
      maxBuffer: 32 * 1024 * 1024,
    });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    throw new Error(`skill render failed for stage ${stage}: ${detail}`, { cause: err });
  }

  let envelope: SkillRenderEnvelope;
  try {
    envelope = JSON.parse(stdout) as SkillRenderEnvelope;
  } catch {
    throw new Error(`skill render returned unparseable JSON for stage ${stage}`);
  }

  const skillPath = envelope.skill_path ?? "";
  if (!skillPath || typeof envelope.content !== "string") {
    throw new Error(`skill render returned no skill for stage ${stage}`);
  }

  return {
    content: envelope.content,
    // The binary omits an empty list and refuses a field that lists no tool,
    // so absence means "frontmatter declared none" — which is the case the
    // historical default exists for.
    allowedTools: envelope.allowed_tools?.length ? envelope.allowed_tools : DEFAULT_ALLOWED_TOOLS,
    declaredAllowedTools: envelope.allowed_tools ?? [],
    mcpTools: envelope.mcp_tools ?? [],
    programmaticTools: envelope.programmatic_tools,
    skillPath,
    skillDir: path.dirname(skillPath),
    resolvedKeys: envelope.resolved_keys ?? [],
  };
}

/**
 * A wildcard tool pattern for each MCP server the repository declares, in
 * `.mcp.json` or `.claude/settings.json`: what `mcp-tools: all` means (#1725).
 */
function readAllMcpToolPatterns(workspaceRoot: string): string[] {
  return Object.keys(readPipelineMcpServers(workspaceRoot)).map((name) => `mcp__${name}__*`);
}

/**
 * Resolve mcp-tools patterns to concrete tool names.
 *
 * - Empty array → returns [] (no-op, preserves current behavior)
 * - ['all'] → a ['mcp__{server}__*', ...] pattern for each server the
 *   repository declares
 * - Any other patterns → passed through as-is (specific names or patterns
 *   the caller passes directly to --allowedTools)
 *
 * @see Issue #1725
 */
function resolveMcpTools(mcpTools: string[], workspaceRoot: string): string[] {
  if (mcpTools.length === 0) return [];

  if (mcpTools[0] === "all") {
    return readAllMcpToolPatterns(workspaceRoot);
  }

  // Pass through specific names / patterns as-is
  return mcpTools;
}

/**
 * Parse skill content from an injected string (platform-resolved).
 *
 * This is NOT a second composer. The platform sends a fully rendered body —
 * no file to locate, no includes to expand — so there is nothing for
 * `skill render` to do with it; the binary composes from a SKILL.md on disk,
 * and no flag feeds it a string. What remains here is frontmatter extraction
 * so the dispatcher can build a tool allowlist from the injected document.
 *
 * @see Issue #1473 - Platform skill resolution
 */
function parseSkillContent(raw: string): {
  content: string;
  allowedTools: string[];
  declaredAllowedTools: string[];
  mcpTools: string[];
  programmaticTools?: string[];
} | null {
  // Each tool list is read as the binary reads a SKILL.md on disk (#2358):
  // entries separated by spaces or commas, a `Tool(pattern)` entry whole,
  // inline or as a YAML list. An absent list reads as the render envelope's
  // omitted one: the historical default for allowed-tools, none for the
  // others. An allowed-tools field that lists no tool throws, as the binary
  // refuses it, and is read outside the try below so the stage fails rather
  // than running the disk render in the injected skill's place.
  const declaredTools = skillAllowedTools(raw);
  try {
    const frontmatterMatch = raw.match(/^---\n([\s\S]*?)\n---/);
    const allowedTools = declaredTools.length > 0 ? declaredTools : [...DEFAULT_ALLOWED_TOOLS];
    const mcpTools = skillFrontmatterTools(raw, "mcp-tools");
    const declaredProgrammatic = skillFrontmatterTools(raw, "programmatic-tools");
    const programmaticTools = declaredProgrammatic.length > 0 ? declaredProgrammatic : undefined;

    // Strip frontmatter from the content passed to the executing agent.
    // Frontmatter keys like `agent:` and `context: fork` are metadata for the
    // skill-invocation layer — they have already been extracted above. Leaving
    // them in the prompt causes Claude to interpret them as subagent-routing
    // directives and wrap the entire stage in a Task subagent whose synthesized
    // prompt omits the phase markers, breaking phase tracking in the sidebar.
    const contentBody = frontmatterMatch ? raw.slice(frontmatterMatch[0].length).trimStart() : raw;

    return {
      content: contentBody,
      allowedTools,
      declaredAllowedTools: declaredTools,
      mcpTools,
      programmaticTools,
    };
  } catch {
    return null;
  }
}

/**
 * Write the render a non-Claude stage is handed (#2381) to a new file only
 * this user can read, and return its path. `wx` refuses an existing file, so
 * a planted name is never followed.
 */
export function writeStageSkillRender(render: StageSkillRender): string {
  const file = path.join(os.tmpdir(), `nightgauge-stage-skill-${randomUUID()}.json`);
  fs.writeFileSync(file, JSON.stringify(render), { encoding: "utf-8", mode: 0o600, flag: "wx" });
  return file;
}

/** Delete a file written for one launch once its process has ended. */
function removeHandoffFile(file: string): void {
  try {
    fs.rmSync(file, { force: true });
  } catch {
    // Best effort: a leftover file in the temp directory holds no secret.
  }
}

function commandExists(command: string): boolean {
  if (process.env.VITEST === "true") {
    return true;
  }

  const pathEnv = process.env.PATH ?? "";
  const paths = pathEnv.split(path.delimiter).filter(Boolean);
  for (const dir of paths) {
    const fullPath = path.join(dir, command);
    if (fs.existsSync(fullPath)) {
      return true;
    }
  }
  return false;
}

/**
 * Resolve the SDK stage CLI independently of the target repository.
 *
 * Marketplace installs use the CLI bundled in the VSIX. Source-repository
 * development keeps a fallback to the built SDK dist so extension debugging
 * does not require packaging first.
 */
export function resolveSdkCliPath(workspaceRoot?: string): string | null {
  const ext = vscode.extensions.getExtension("nightgauge.nightgauge");
  const bundleRoot = resolveExtensionBundleRoot(ext?.extensionPath);
  const candidates = [
    bundleRoot ? path.join(bundleRoot, "dist", "sdk-cli.cjs") : undefined,
    workspaceRoot
      ? path.join(workspaceRoot, "packages", "nightgauge-sdk", "dist", "cli", "index.js")
      : undefined,
  ];
  return (
    candidates.find((candidate): candidate is string => !!candidate && fs.existsSync(candidate)) ??
    null
  );
}

/**
 * The adapters a pipeline stage may be dispatched to: every execution adapter
 * the SDK registry reports as driving an agentic tool loop, in enum order.
 * Derived, never hand-typed, so a new agentic adapter appears in the
 * remediation the moment it is registered.
 */
export function agenticPipelineAdapters(): ExecutionAdapter[] {
  return ExecutionAdapterSchema.options.filter((a) => isAgenticAdapter(a));
}

/**
 * The `opencode` prerequisites (#1657). Each failure names its remedy:
 *   - interactive mode: ADR-022 records no interactive decision, so OpenCode
 *     runs headless only (the Grok message shape);
 *   - the experimental switch (ADR-022 § The enable gate) is off;
 *   - `opencode` is not on PATH;
 *   - the Nightgauge Go binary is not resolvable: the SDK adapter builds every
 *     stage's per-run config by running `nightgauge opencode config` (#1648),
 *     from NIGHTGAUGE_BIN or `nightgauge` on PATH, and fails the stage
 *     without it;
 *   - no model to dispatch: `opencode.model` is unset and the stage's own
 *     model (`stageModel`: the model input dispatch resolves from, the
 *     caller's model else `resolveModel`'s) names no provider, so a band has
 *     nothing to resolve against and OpenCode would fall back to whatever
 *     model its own config names. `pipeline.stage_models` and the per-stage
 *     env override take only bands, so neither can name one;
 *   - the SDK stage CLI, `node`, `git` or `gh` is missing, as for the other
 *     SDK-path adapters.
 */
function validateOpenCodePrerequisites(
  workspaceRoot: string,
  mode: SkillExecutionMode,
  stageModel: string | undefined
): string | null {
  if (mode === "interactive") {
    return (
      "OpenCode adapter supports headless execution only. " +
      'Use "Nightgauge: Run Stage" (headless) or switch adapter back to Claude for interactive mode.'
    );
  }
  if (!isOpenCodeSwitchOn()) {
    return openCodeGateMessage();
  }
  if (!getOpenCodeModel(workspaceRoot) && !stageModel?.includes("/")) {
    return (
      "OpenCode adapter needs a model, and none is configured: set `opencode.model` to a " +
      "<provider>/<model> (such as lmstudio/<model-id> or anthropic/<model-id>) in " +
      "~/.nightgauge/config.yaml, or name the stage model as <provider>/<model>. " +
      "Without one, OpenCode would run whatever model its own config names."
    );
  }
  if (!commandExists("opencode")) {
    return (
      "OpenCode adapter selected, but the `opencode` CLI is not available in PATH. " +
      "Install OpenCode (https://opencode.ai), then reopen VS Code, or switch adapter."
    );
  }
  if (!resolveBinaryDiscoveryEnv().NIGHTGAUGE_BIN && !commandExists("nightgauge")) {
    return (
      "OpenCode adapter needs the Nightgauge binary to build each stage's OpenCode config " +
      "(`nightgauge opencode config`), but it was not found: set nightgauge.backend.binaryPath, " +
      "set NIGHTGAUGE_GO_BINARY_PATH, or put `nightgauge` on PATH."
    );
  }
  if (!resolveSdkCliPath(workspaceRoot)) {
    return "Packaged Nightgauge SDK CLI not found. Reinstall the Nightgauge extension.";
  }
  for (const requiredTool of ["node", "git", "gh"]) {
    if (!commandExists(requiredTool)) {
      return (
        `OpenCode adapter requires \`${requiredTool}\` in PATH. ` +
        `Install it or switch adapter to Claude.`
      );
    }
  }
  return null;
}

export function validateAdapterPrerequisites(
  adapter: ExecutionAdapter,
  workspaceRoot: string,
  mode: SkillExecutionMode,
  /** The stage's dispatch model when the caller has one; only `opencode` reads it. */
  stageModel?: string
): string | null {
  // Agentic truth-gate (#57): chat-completion-only adapters (gemini-sdk,
  // openai-compatible) have no tool loop — a pipeline stage dispatched to
  // them emits prose instead of commits. This gate covers primary dispatch,
  // the fallback walker, and auto-router enumeration (all funnel through
  // here). Eval/judge surfaces don't run this check and keep chat-only
  // adapters.
  if (!isAgenticAdapter(adapter)) {
    return (
      `The ${adapter} adapter is chat-completion-only (no agentic tool loop): ` +
      `pipeline stages cannot edit files, run shell commands, or call gh through it. ` +
      `Switch to an agentic adapter (${agenticPipelineAdapters().join(", ")}) via ` +
      '"Nightgauge: Switch Execution Adapter".'
    );
  }

  if (adapter === "opencode") {
    return validateOpenCodePrerequisites(workspaceRoot, mode, stageModel);
  }

  if (adapter === "claude") {
    if (!commandExists("claude")) {
      return (
        "Claude adapter selected, but `claude` CLI is not available in PATH. " +
        'Install Claude Code CLI or switch to Codex adapter via "Nightgauge: Switch Execution Adapter".'
      );
    }
    return null;
  }

  if (adapter === "gemini") {
    if (mode === "interactive") {
      return (
        "Gemini adapter supports headless execution only. " +
        'Use "Nightgauge: Run Stage" (headless) or switch adapter back to Claude for interactive mode.'
      );
    }
    if (!commandExists("gemini")) {
      return (
        "Gemini adapter selected, but `gemini` CLI is not available in PATH. " +
        "Install Gemini CLI or switch to gemini-sdk adapter."
      );
    }
    return null;
  }

  if (adapter === "grok") {
    if (mode === "interactive") {
      return (
        "Grok adapter supports headless execution only. " +
        'Use "Nightgauge: Run Stage" (headless) or switch adapter back to Claude for interactive mode.'
      );
    }
    if (!commandExists("grok")) {
      return (
        "Grok adapter selected, but `grok` CLI is not available in PATH. " +
        // Deliberately NOT a `curl … | bash` one-liner. A pipe-to-shell command
        // shipped inside a published extension is a signature that static
        // malware scanners match on, and the Marketplace trust review is the
        // wrong place to explain that it was only ever a help string. Name the
        // install page and let the operator read it.
        "Install Grok Build from https://x.ai/cli, then reopen VS Code, or switch adapter."
      );
    }
    return null;
  }

  if (adapter === "gemini-sdk") {
    if (mode === "interactive") {
      return (
        "Gemini SDK adapter supports headless execution only. " +
        'Use "Nightgauge: Run Stage" (headless) or switch adapter back to Claude for interactive mode.'
      );
    }
    // gemini-sdk doesn't need CLI — it uses @google/genai directly.
    // API key validation happens at runtime in GeminiSdkAdapter.validateAuth().
    return null;
  }

  if (adapter === "copilot") {
    if (mode === "interactive") {
      return (
        "Copilot adapter supports headless execution only. " +
        'Use "Nightgauge: Run Stage" (headless) or switch adapter back to Claude for interactive mode.'
      );
    }

    if (!resolveSdkCliPath(workspaceRoot)) {
      return "Packaged Nightgauge SDK CLI not found. Reinstall the Nightgauge extension.";
    }

    for (const requiredTool of ["node", "git", "gh"]) {
      if (!commandExists(requiredTool)) {
        return (
          `Copilot adapter requires \`${requiredTool}\` in PATH. ` +
          `Install it or switch adapter to Claude.`
        );
      }
    }

    if (!commandExists("copilot")) {
      return (
        "Copilot adapter selected, but `copilot` CLI is not available in PATH. " +
        "Install the GitHub Copilot Coding Agent CLI or switch to a different adapter."
      );
    }

    return null;
  }

  // Remaining: codex adapter.
  // Interactive Codex launches the Codex TUI directly in a terminal, so
  // it only needs the `codex` CLI — not the headless run-stage.sh / SDK-CLI /
  // node/git/gh chain that the JSON pipeline path requires.
  if (mode === "interactive") {
    const codexCmd = getCodexCliCommand(workspaceRoot);
    if (!commandExists(codexCmd)) {
      return (
        `Codex adapter selected, but the \`${codexCmd}\` CLI is not available in PATH. ` +
        "Install the Codex CLI or switch to a different adapter."
      );
    }
    return null;
  }

  if (!resolveSdkCliPath(workspaceRoot)) {
    return "Packaged Nightgauge SDK CLI not found. Reinstall the Nightgauge extension.";
  }

  for (const requiredTool of ["node", "git", "gh"]) {
    if (!commandExists(requiredTool)) {
      return (
        `Codex adapter requires \`${requiredTool}\` in PATH. ` +
        `Install it or switch adapter to Claude.`
      );
    }
  }

  return null;
}

/**
 * Resolve a GitHub token for injection into skill subprocess environments.
 *
 * Uses the same priority chain as IpcClientBase.resolveGitHubToken():
 *   1. github_auth.token in config.yaml (supports env:VAR_NAME)
 *   2. github_auth.tokens[owner] in config.yaml (supports env:VAR_NAME)
 *   3. GITHUB_TOKEN environment variable
 *   4. Per-repo github_user → gh auth token --user X (synchronous)
 *   5. gh auth token (default user, synchronous)
 *
 * Returns { token, source } where source describes the resolution method
 * for logging and debugging. Returns null if no token could be resolved.
 *
 * @param workspaceRoot - Workspace root path for config reading
 * @returns Resolved token and source, or null if no token available
 *
 * @see Issue #2670 - Config-based token resolution
 */
export function resolveTokenForSubprocess(
  workspaceRoot?: string
): { token: string; source: string } | null {
  // 1. Project-level token from config.yaml github_auth.token
  const directToken = getGitHubAuthToken(workspaceRoot);
  if (directToken) {
    return { token: directToken, source: "config (github_auth.token)" };
  }

  // 2. Per-org token from config.yaml github_auth.tokens[owner]
  // Prefer the token matching the configured owner; fall back to first available entry.
  const tokensMap = getGitHubAuthTokens(workspaceRoot);
  if (Object.keys(tokensMap).length > 0) {
    const configuredUser = getGitHubUser(workspaceRoot);
    if (configuredUser && tokensMap[configuredUser]) {
      return {
        token: tokensMap[configuredUser],
        source: `config (github_auth.tokens.${configuredUser})`,
      };
    }
    const [firstOwner, firstToken] = Object.entries(tokensMap)[0];
    return { token: firstToken, source: `config (github_auth.tokens.${firstOwner})` };
  }

  // 3. GITHUB_TOKEN environment variable
  if (process.env.GITHUB_TOKEN) {
    return { token: process.env.GITHUB_TOKEN, source: "env (GITHUB_TOKEN)" };
  }

  // 4. Per-repo github_user → gh auth token --user X (synchronous)
  const githubUser = getGitHubUser(workspaceRoot);
  if (githubUser) {
    try {
      const { execFileSync } = require("child_process") as typeof import("child_process");
      const token = execFileSync("gh", ["auth", "token", "--user", githubUser], {
        timeout: 5000,
        encoding: "utf-8",
      }).trim();
      if (token) {
        return { token, source: `gh (--user ${githubUser})` };
      }
    } catch {
      // gh auth failed for this user — continue to fallback
    }
  }

  // 5. Default gh auth token
  try {
    const { execFileSync } = require("child_process") as typeof import("child_process");
    const token = execFileSync("gh", ["auth", "token"], {
      timeout: 5000,
      encoding: "utf-8",
    }).trim();
    if (token) {
      return { token, source: "gh (default user)" };
    }
  } catch {
    // gh not installed or not authenticated
  }

  return null;
}

/*
 * Thinking is deliberately NOT disabled on Claude spawns.
 *
 * The forced CLAUDE_CODE_DISABLE_THINKING=1 workaround for #3801 (thinking-
 * block replay 400 on claude CLI 2.1.154) was removed after the bug stopped
 * reproducing on CLI 2.1.186 — three multi-turn replay runs with thinking
 * enabled (up to 26 turns / 9 replayed blocks) completed without a 400; see
 * docs/PIPELINE_EXECUTION.md § Spawn Environment Inheritance. Every Claude
 * spawn starts from the host env less the launching session's residue
 * (withoutLaunchingSessionEnv, #2848), which keeps this name as an explicit
 * exception, so an operator on an older CLI can restore the workaround without
 * a rebuild: export CLAUDE_CODE_DISABLE_THINKING=1.
 * Mirrors the Go adapters (claude.go / claude_sdk.go).
 */

/**
 * Load auto-accept configuration from nightgauge config file
 * Returns environment variables to pass to Claude CLI
 */
/**
 * The environment an agent stage inherits from this extension (#3406): the
 * editor's environment without the launching session's residue (#2848) and
 * without any credential `adapter`'s harness does not declare (ADR-023
 * Decision 7). Every stage, resume and interactive spawn starts from it. An
 * `opencode` stage keeps its credentials here: `nightgauge opencode config`'s
 * env_withhold decides them for the `opencode` child once the run config
 * exists (#3416).
 */
export function stageInheritedEnv(
  adapter: string,
  hostEnv: NodeJS.ProcessEnv = process.env
): NodeJS.ProcessEnv {
  const base = withoutLaunchingSessionEnv(hostEnv);
  // An opencode stage's harness is the SDK's `opencode` child, not the stage
  // CLI spawned here. Its credentials are decided where its run config exists:
  // `nightgauge opencode config` lists in env_withhold every credential the
  // shared rule withholds, keeping the ones the operator's part of the config
  // references as {env:NAME}, and the SDK removes them from the child (#3416). Stripping here
  // would drop a referenced credential before the config is built.
  if (adapter === "opencode") return base;
  return withoutWithheldStageCredentials(adapter, base, hostEnv);
}

/**
 * The credentials an `adapter` stage launched in a VS Code terminal must not
 * inherit, each mapped to null: a terminal's `env` is merged over the editor's
 * own environment, and a null value removes the variable.
 */
export function stageWithheldCredentialEnvNulls(
  adapter: string,
  hostEnv: NodeJS.ProcessEnv = process.env
): Record<string, null> {
  const out: Record<string, null> = {};
  for (const name of stageWithheldCredentialNames(adapter, hostEnv, hostEnv)) out[name] = null;
  return out;
}

/**
 * The CI variables every stage spawn gets. `CI=true` keeps tools
 * non-interactive; `NIGHTGAUGE_HOST_CI` carries the operator's own value so
 * `config.CIHost` does not mistake an operator machine for a shared CI runner
 * (#2514). A nested spawn keeps the outermost host value.
 */
export function stageCIEnv(hostEnv: NodeJS.ProcessEnv = process.env): {
  CI: string;
  NIGHTGAUGE_HOST_CI: string;
} {
  const host = (hostEnv.NIGHTGAUGE_HOST_CI ?? hostEnv.CI ?? "").trim();
  return {
    CI: "true",
    NIGHTGAUGE_HOST_CI: host.toLowerCase() === "true" || host === "1" ? "true" : "false",
  };
}

function loadAutoAcceptConfigSync(
  workspaceRoot: string,
  stage: PipelineStage
): Record<string, string> {
  const env: Record<string, string> = stageCIEnv();

  try {
    // Resolve config path with fallback to legacy
    const pathResult = resolveConfigPathSync(workspaceRoot);
    if (!pathResult.exists) {
      return env; // No config file, use defaults
    }

    // Log deprecation warning if using legacy path
    if (pathResult.isLegacy) {
      logDeprecationWarning(pathResult.path);
    }

    // Read config file synchronously
    const configContent = readEffectiveConfigTextSync(pathResult);
    // Parse YAML - using simple approach for now
    const lines = configContent.split("\n");
    let inHumanInTheLoop = false;
    let autoAcceptStages = false;
    let autoAcceptPermissions = false;
    const trustedStages: string[] = [];

    for (const line of lines) {
      const trimmed = line.trim();

      if (trimmed.startsWith("human_in_the_loop:")) {
        inHumanInTheLoop = true;
        continue;
      }

      if (inHumanInTheLoop) {
        // Check for next top-level key
        if (
          trimmed &&
          !trimmed.startsWith("#") &&
          /^[a-z_]+:/.test(trimmed) &&
          !trimmed.startsWith("  ")
        ) {
          inHumanInTheLoop = false;
          continue;
        }

        if (trimmed.includes("auto_accept_stages:")) {
          autoAcceptStages = trimmed.includes("true");
        } else if (trimmed.includes("auto_accept_permissions:")) {
          autoAcceptPermissions = trimmed.includes("true");
        } else if (trimmed.startsWith("- ") && trustedStages.length > 0) {
          // Part of trusted_stages array
          const stageName = trimmed.substring(2).trim();
          trustedStages.push(stageName);
        } else if (trimmed.includes("trusted_stages:")) {
          // Start of array - check if inline or multiline
          const afterColon = trimmed.split("trusted_stages:")[1];
          if (afterColon && afterColon.trim().startsWith("[")) {
            // Inline array: [stage1, stage2]
            const match = afterColon.match(/\[(.*)\]/);
            if (match) {
              const items = match[1].split(",").map((s) => s.trim().replace(/['"]/g, ""));
              trustedStages.push(...items);
            }
          } else {
            // Multiline array - items on next lines
            trustedStages.push("__marker__"); // Marker to continue parsing
          }
        }
      }
    }

    // Remove marker if present
    const markerIndex = trustedStages.indexOf("__marker__");
    if (markerIndex >= 0) {
      trustedStages.splice(markerIndex, 1);
    }

    // Check if permissions should be auto-accepted
    // Respect environment variable overrides first
    if (process.env.NIGHTGAUGE_AUTO_ACCEPT_PERMISSIONS === "true") {
      env.NIGHTGAUGE_AUTO_ACCEPT_PERMISSIONS = "true";
    } else if (autoAcceptPermissions) {
      env.NIGHTGAUGE_AUTO_ACCEPT_PERMISSIONS = "true";
    }

    // Check if this specific stage should be auto-accepted
    // Respect environment variable overrides first
    if (process.env.NIGHTGAUGE_AUTO_ACCEPT_STAGES === "true") {
      env.NIGHTGAUGE_AUTO_ACCEPT_STAGES = "true";
    } else if (autoAcceptStages) {
      env.NIGHTGAUGE_AUTO_ACCEPT_STAGES = "true";
    } else if (trustedStages.includes(stage)) {
      // Stage is in trusted list
      env.NIGHTGAUGE_AUTO_ACCEPT_STAGES = "true";
    }
  } catch (error) {
    // Fail-safe: if config loading fails, don't enable auto-accept
    errorStageDiagnostic("Failed to load auto-accept config:", error);
  }

  return env;
}

/**
 * Rewrite skill-relative read-directive paths to absolute host paths (#196).
 *
 * ADR-010's progressive-disclosure directives ("Read
 * `_includes/foo.md` (same directory as this SKILL.md) now…", historically
 * `skills/<name>/_includes/foo.md`) assumed CWD is the nightgauge repo
 * root — only true when dogfooding nightgauge itself. Cross-repo pipeline
 * runs spawn with cwd = the TARGET repo's worktree, which has no skills/
 * directory, so agents ran `find / -maxdepth 6` (~40s whole-fs scans) and
 * converged on ~/.codex/skills — a stale-version / cross-adapter
 * contamination hazard. The runner knows the absolute skill directory at
 * prompt-build time; rewrite the skill's OWN references (its resolved dir
 * basename, the canonical `nightgauge-<stage>` name, the prefix-stripped
 * `<stage>` variant used by the plugin cache, and backtick-wrapped
 * `_includes/`) plus the sibling `skills/_shared/` — never cross-skill
 * references, which must keep naming the other skill.
 */
export function rewriteSkillRelativePaths(
  content: string,
  stage: PipelineStage,
  skillDir: string
): string {
  const dir = skillDir.replace(/[/\\]+$/, "");
  const sharedDir = path.join(path.dirname(dir), "_shared");
  let out = content.split("skills/_shared/").join(sharedDir + path.sep);
  const ownNames = new Set([path.basename(dir), `nightgauge-${stage}`, stage]);
  for (const name of ownNames) {
    out = out.split(`skills/${name}/`).join(dir + path.sep);
  }
  // Skill-relative form used by Grok/Codex/plugin copies that are not a
  // nightgauge checkout. Require the leading backtick so an already-absolute
  // `/abs/_includes/` path is not rewritten again.
  out = out.split("`_includes/").join("`" + dir + path.sep + "_includes/");
  return out;
}

/**
 * Build the prompt for headless execution.
 *
 * `skillContent` MUST already be composed and path-rewritten — from
 * `renderSkill()` on the disk path, or from `rewriteSkillRelativePaths()` at
 * the injection site on the platform path. This function does not rewrite, and
 * making it do so "just in case" would corrupt every prompt on the disk path:
 * the rewrite is deliberately NOT idempotent, because an already-absolute
 * `/abs/skills/_shared/` still contains the `skills/_shared/` needle and a
 * second pass yields `/abs//abs/skills/_shared/` — every read directive then
 * points at nothing, which is the #196 failure the rewrite exists to fix.
 * `TestRewriteIsNotIdempotent` in internal/skillrender pins the same property
 * on the Go side. Mirrors execution.BuildPrompt's contract exactly.
 */
function buildSkillPrompt(
  stage: PipelineStage,
  skillContent: string,
  issueNumber?: number,
  skillDir?: string
): string {
  // Build context-specific intro
  let intro = `Execute the following pipeline skill instructions for the Nightgauge pipeline.
Stage: ${getStageLabel(stage)}\n\n`;

  if (issueNumber) {
    intro += `**Issue Number**: #${issueNumber}\n\n`;
  }

  if (skillDir) {
    intro += `**Skill directory**: \`${skillDir}\` — supporting files (\`_includes/\`, \`_shared/\`) live here, NOT under the current working directory. Never scan the filesystem for them (#196).\n\n`;
  }

  // Phase tracking override removed (#3466): skills now natively emit markers via
  // `printf '<!-- phase:start ... -->\n'` Bash commands. The runtime detects these
  // from Bash tool_use inputs in tokenParser.ts (lines 285-298), making phase tracking
  // model-agnostic without a runtime shim.
  intro += `---\n\n`;
  intro += skillContent;

  return intro;
}

/**
 * Resolve the directory the pipeline's plugin hooks live in, to be exported as
 * CLAUDE_PLUGIN_ROOT for the spawned Claude subprocess. The plugin's hooks.json
 * references its scripts as `$CLAUDE_PLUGIN_ROOT/hooks/<name>.sh`, so this value
 * MUST point at a directory that actually contains `hooks/` — otherwise every
 * PreToolUse/PostToolUse hook (including the deterministic "block push to main"
 * guard in gate.go) silently fails to resolve and never runs.
 *
 * Historically this was hardcoded to `workspaceFolders[0]/claude-plugins/
 * nightgauge`, which only exists when the primary workspace folder IS the
 * nightgauge source repo. For any other primary repo (platform, dashboard,
 * a standalone customer repo, or — as in the acmeapp incident — a separate
 * product workspace) that path does not exist, so the safety hooks were silently
 * absent and a pr-merge agent was able to push straight to main unguarded.
 *
 * Resolution order (#2723, the #2718 rule for hooks: a build runs what it shipped):
 *   - A packaged extension: its bundled `dist/claude-plugins/nightgauge`, then
 *     a workspace copy.
 *   - An Extension Development or Test host: a workspace copy, so hook edits
 *     apply without a republish, then the bundle.
 *   - undefined when neither is found.
 */
export function resolvePluginRoot(): string | undefined {
  const bundled = bundledPluginRoot();
  if (packagedExtensionHost && bundled) {
    return bundled;
  }
  return workspacePluginRoot() ?? bundled;
}

/** The plugin hooks a directory must hold to count as the plugin. */
function hasPluginHooks(root: string): boolean {
  return fs.existsSync(path.join(root, "hooks", "hooks.json"));
}

/** The first workspace folder's live `claude-plugins/nightgauge`, any folder. */
function workspacePluginRoot(): string | undefined {
  for (const folder of vscode.workspace.workspaceFolders ?? []) {
    const candidate = path.join(folder.uri.fsPath, "claude-plugins", "nightgauge");
    if (hasPluginHooks(candidate)) {
      return candidate;
    }
  }
  return undefined;
}

/** The plugin the extension's dist/ ships. */
function bundledPluginRoot(): string | undefined {
  const ext = vscode.extensions.getExtension("nightgauge.nightgauge");
  const bundleRoot = resolveExtensionBundleRoot(ext?.extensionPath);
  if (!bundleRoot) return undefined;
  const bundled = path.join(bundleRoot, "dist", "claude-plugins", "nightgauge");
  return hasPluginHooks(bundled) ? bundled : undefined;
}

/**
 * What a Claude spawn loads and how strictly it is held to it (#2723). `bundled`
 * makes the stage's plugin gate stop instead of warn. It is the packaged host,
 * not the bundle's health, so a VSIX whose plugin lost hooks/hooks.json still
 * stops (#2883). A host with no installed nightgauge extension has no bundle
 * to hold to, so it only warns. `expectedDir` is the bundled plugin the init
 * must report, unset when the bundle has none.
 */
export function resolveClaudePlugin(): {
  dir: string | undefined;
  bundled: boolean;
  expectedDir: string | undefined;
} {
  return {
    dir: resolvePluginRoot(),
    bundled:
      packagedExtensionHost &&
      Boolean(vscode.extensions.getExtension("nightgauge.nightgauge")?.extensionPath),
    expectedDir: bundledPluginRoot(),
  };
}

/** Claude flags that load the plugin, the twin of claudePluginDirArgs in claude.go. */
export function claudePluginDirArgs(dir: string | undefined): string[] {
  return dir ? ["--plugin-dir", dir] : [];
}

/**
 * Stop a Claude process its plugin gate refused (#2723): SIGTERM now, then
 * SIGKILL to the whole tree, as the stall kill does, so a child cannot outlive it.
 */
function stopClaudeForPluginGate(proc: ChildProcess, onStderr?: (data: string) => void): void {
  proc.kill("SIGTERM");
  const killTimer = setTimeout(() => {
    try {
      proc.kill("SIGKILL");
    } catch {
      /* already dead */
    }
    if (proc.pid) {
      void killProcessTree(proc.pid, "SIGKILL", onStderr);
    }
  }, 5000);
  proc.on("exit", () => clearTimeout(killTimer));
}

/**
 * Remove from an `opencode` stage's spawn env what the dispatch withholds
 * (Issue #1657). A spread can override a name but never remove one, so this
 * runs after composition, like the run-identity reconcile. Mutates `env`.
 *
 * The withheld set is the dispatch's `env_withhold`: the SDK's
 * `openCodeEnvWithholdFor`, the TS twin of the Go `OpenCodeEnvWithholdFor`
 * that `nightgauge opencode config` prints (a parity test holds it to the
 * verb's golden output). That is every `OPENCODE_*` variable, the provider
 * base URLs, and every catalog variable of a model service other than the
 * dispatched one; a platform provider's variables, the forge token among
 * them, stay. Its NIGHTGAUGE_ prefix is the one part not applied here (see
 * NIGHTGAUGE_NAMESPACE). `NIGHTGAUGE_MODEL` also goes when there is no dispatch model,
 * so an inherited value never becomes one.
 *
 * `XDG_*` is not withheld, here or by the Go verb: this env is the SDK stage
 * CLI's, not OpenCode's. The `nightgauge opencode config` run it starts reads
 * the operator's XDG_CONFIG_HOME / XDG_CACHE_HOME to find the machine-tier
 * config and to pin gh's config directory, the Go build cache and (with
 * `opencode.inherit_user_config`) the operator's OpenCode config back to where
 * they resolve outside the run. The SDK then replaces all four XDG
 * directories when it builds the `opencode` process's env
 * (`curateOpenCodeChildEnv`).
 */
export function reconcileOpenCodeSpawnEnv(env: NodeJS.ProcessEnv, model: string | undefined): void {
  const withhold = openCodeEnvWithholdFor(model ?? "");
  const names = new Set(withhold.names);
  const prefixes = withhold.prefixes.filter((p) => p !== NIGHTGAUGE_NAMESPACE);
  for (const name of Object.keys(env)) {
    if (names.has(name) || prefixes.some((p) => name.startsWith(p))) delete env[name];
  }
  if (!model) delete env.NIGHTGAUGE_MODEL;
}

/**
 * The env_withhold prefix this layer leaves to the SDK (#1657): the SDK stage
 * CLI reads its own NIGHTGAUGE_* configuration (the OpenCode enable switch,
 * the output format, the log level), so the namespace is narrowed where the
 * SDK builds the `opencode` process's env, not here.
 */
const NIGHTGAUGE_NAMESPACE = "NIGHTGAUGE_";

const loadedUnderVitest = process.env.VITEST === "true";

// Mirrors DEFAULT_STALL_PAUSE_TIMEOUT_MS in monitoringResolver.ts — the safe
// fallback when getAutonomousStallConfig() returns a non-finite/non-positive
// pauseTimeoutMs (Issue #173).
const DEFAULT_STALL_PAUSE_TIMEOUT_FALLBACK_MS = 30 * 60 * 1000; // 30 minutes

/**
 * Emit a per-stage-run observability line to the extension-host console.
 *
 * Stage-start diagnostics (stall thresholds, cost caps, runaway ceilings,
 * time caps, autonomous escalation, phase markers) are operator-facing logs
 * printed straight to `console.log` — distinct from the pipeline output
 * channel wired through `callbacks.onStderr`. They carry no assertion value in
 * unit tests, yet `runStageSkillHeadless` is driven ~400 times across the
 * ~20 vitest suites that exercise it, producing hundreds of `console.log`
 * calls per file. Under vitest's default console interception every call
 * forwards an `onUserConsoleLog` RPC from the worker to the main process; that
 * volume races the worker's environment teardown, surfacing intermittently as
 * `EnvironmentTeardownError: Closing rpc while "onUserConsoleLog" was pending`
 * (Issue #173). Suppressing these lines under the vitest worker removes the
 * RPC pressure at its source for every current and future caller. Production
 * (extension host, where `VITEST` is unset) logs exactly as before.
 */
function logStageDiagnostic(message: string): void {
  if (loadedUnderVitest || process.env.VITEST === "true") {
    return;
  }
  console.log(message);
}

/**
 * Vitest-guarded counterpart of {@link logStageDiagnostic} for `console.warn`/
 * `console.error` call sites reachable from `runStageSkillHeadless`/
 * `runStageSkillInteractive`. Fire-and-forget async continuations (spawn
 * `exit`/timer callbacks not awaited by tests) can still be in flight after a
 * test file's vitest worker environment starts tearing down; any unsuppressed
 * `console.*` call from that continuation races the teardown and surfaces as
 * `EnvironmentTeardownError: Closing rpc while "onUserConsoleLog" was
 * pending` (Issue #173, generalizing the #263 fix). Production (extension
 * host, where `VITEST` is unset) logs exactly as before.
 */
function warnStageDiagnostic(message: string, ...args: unknown[]): void {
  if (loadedUnderVitest || process.env.VITEST === "true") {
    return;
  }
  console.warn(message, ...args);
}

function errorStageDiagnostic(message: string, ...args: unknown[]): void {
  if (loadedUnderVitest || process.env.VITEST === "true") {
    return;
  }
  console.error(message, ...args);
}

/**
 * Run a pipeline stage skill via Claude Code CLI in headless mode
 *
 * Reads the SKILL.md instructions and passes them as a prompt to `claude -p`.
 * Uses `--output-format stream-json` for real-time streaming output.
 *
 * Loads auto-accept configuration from .nightgauge/config.yaml and passes environment
 * variables to Claude CLI to control permission prompts and stage gates.
 *
 * @param stage - The pipeline stage to run
 * @param issueNumber - The issue number (required for most stages)
 * @param callbacks - Callbacks for streaming output
 * @param issueMetadata - Optional issue metadata for AutoModelSelector (Issue #732)
 * @param skipToPhase - Optional phase name to skip to via SKIP_TO_PHASE env var (Issue #1187)
 * @param injectedSkillContent - Optional platform-resolved SKILL.md body (Issue #1473)
 * @returns Handle to control the process
 */
function runStageSkillHeadlessImpl(
  stage: PipelineStage,
  issueNumber?: number,
  callbacks?: SkillRunCallbacks,
  issueMetadata?: IssueMetadata,
  _batchContext?: unknown,
  skipToPhase?: string,
  modelOverride?: PipelineModelOverride,
  pauseAutoRouting?: boolean,
  pinnedWorkspaceRoot?: string,
  modelOverrideSource?: ModelSource,
  injectedSkillContent?: string,
  /** When true, stall handling uses escalation+pause instead of silent kill (Issue #2656) */
  autonomousMode?: boolean,
  /**
   * Cost warn threshold in USD (Issue #3508).
   * When stage cost exceeds this value, a non-blocking toast fires but the stage
   * continues. Computed by HeadlessOrchestrator as historicalMedian × warnMultiplier.
   * 0 or undefined = disabled (no history yet, or warn disabled by config).
   */
  warnThresholdUsd?: number,
  /**
   * The issue's intended owning repo as `owner/repo` (Issue #3867).
   *
   * In multi-repo (N:1) workspaces the worktree CWD belongs to the issue's
   * repo, but `getCurrentRepository()` returns the workspace PRIMARY repo —
   * so deriving the repo-identity assertion from it leaks the wrong repo into
   * `NIGHTGAUGE_TARGET_REPO` and every stage's repo-mismatch gate fails
   * (AcmeApp #42: worktree=acmeapp-platform, env=acmeapp-infra).
   *
   * Callers that know the per-issue repo (HeadlessOrchestrator via
   * `repoOverride`, SkillRunner via `params.repo` from the Go scheduler) MUST
   * pass it here. When unset (single-repo / manual single-stage invocation),
   * we fall back to `getCurrentRepository()`.
   */
  targetRepoOverride?: string,
  /**
   * The run's UUID, threaded from the Go scheduler (SkillRunner) or the
   * interactive orchestrator (#228). When present it is handed to the SDK
   * TraceRecorder so phase-transition events land in the run's
   * `<run_id>.jsonl`; when absent the recorder falls back to reading `run_id`
   * from `run-state.json`, and only disables itself (silent no-op) when
   * neither resolves — a per-stage manual invocation must never invent one.
   */
  runId?: string,
  /**
   * The effort half of the wire dispatch envelope (#581, spike #568 §4.1).
   *
   * On the IPC path the Go scheduler is the ONLY resolver (#340): its
   * `resolveWireEffort` runs the same chain `resolveStageEffort` runs here —
   * the mode's effort pin and [effortFloor, effortCeiling] envelope,
   * `model_routing.stage_efforts` + env overrides, `default_effort`, the
   * manual-mode table — and this parameter is that result, executed verbatim
   * in the slot the local chain used to fill. Absent (or off the
   * EFFORT_LEVELS ladder) falls back to the local chain, which resolves the
   * identical answer — so a pre-#581 Go binary driving a newer extension
   * changes nothing. Only meaningful together with `modelOverride`; the
   * local-resolution path (`resolveModel`) still owns effort where it owns
   * the model.
   */
  effortOverride?: string,
  /**
   * A cap-recovery adapter pin (#1545): the adapter this dispatch MUST run on,
   * decided by the Go scheduler after a provider's usage cap exhausted the whole
   * tier ladder and its provider walk placed the stage on the next installed,
   * authenticated entry of `pipeline.adapter_fallback_chain`.
   *
   * Absent on every ordinary dispatch, so the resolution below is unchanged for
   * every caller that does not pass one — #611's rule that this layer owns
   * per-stage adapter selection still holds wherever Go says nothing.
   *
   * When present it wins over EVERY rung of `resolveStageAdapter`, env overrides
   * included, because each of those rungs resolves back to the provider whose cap
   * just cost this run a stage. It also bypasses the stage-start prereq walk's
   * *primary* pick while leaving that walk fully intact as a safety net: a pinned
   * adapter that fails its own prereq check still falls through the chain rather
   * than failing the stage outright.
   */
  adapterPin?: string,
  /**
   * Marks `adapterPin` as a remote run request's pin (#1656, ADR-022 § 2)
   * rather than a cap-recovery hop. The requester chose the adapter, so it
   * wins over every local rung like a cap pin, but it NEVER walks the
   * fallback chain and never falls back on an unknown value: an adapter that
   * cannot serve the request fails the stage, naming the pin, because the
   * requester must not be served by another adapter without being told.
   */
  adapterPinRequested?: boolean,
  /**
   * Text appended to the stage prompt (#3095): the partial-delivery re-run
   * scope block the Go binary renders, so a run this path starts on an issue
   * with a pending remainder is scoped like the Go scheduler's.
   */
  promptTrailer?: string,
  /**
   * The stored provider key the Go scheduler granted this stage, as a one-shot
   * file (#3856). Consumed (read and deleted) when the spawn env is composed;
   * `applied` is set when its variables reached the env.
   */
  providerEnv?: ProviderEnvDelivery
): SkillProcessHandle {
  // The stage budget gate this call runs under (#1668); see runStageSkillHeadless.
  const dispatchGate = takeDispatchGate();
  // When a pinned workspace root is provided (from HeadlessOrchestrator),
  // use it directly to prevent repo-switch mid-pipeline from changing CWD.
  // @see Issue #1592 - Pin workspace root for duration of pipeline run
  let workspaceRoot: string | undefined = pinnedWorkspaceRoot;

  // Fall back to dynamic resolution only when no pinned root is provided
  // (e.g., manual single-stage invocations outside the pipeline).
  if (!workspaceRoot) {
    try {
      const contextLoader = RepositoryContextLoader.getInstance();
      if (contextLoader.getCurrentRepository()) {
        workspaceRoot = contextLoader.getWorkingDirectory();
      }
    } catch {
      // Context loader unavailable (e.g., test environment without full VSCode API)
    }
    workspaceRoot ??= vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;
  }

  // Resolve target repo identity for skill-side verification (Issue #1306).
  //
  // The orchestrator's per-issue repo (targetRepoOverride) is the authoritative
  // INDEPENDENT source of truth — it must NOT be derived from the worktree CWD,
  // or the repo-mismatch assertion (CWD git remote vs expected) becomes
  // tautological. In multi-repo (N:1) workspaces `getCurrentRepository()`
  // returns the workspace PRIMARY repo, not the issue's repo, so it leaks the
  // wrong identity (Issue #3867). Prefer the override; fall back to the current
  // repo only for single-repo / manual single-stage invocations.
  let targetRepo: string | undefined = targetRepoOverride?.trim() || undefined;
  if (!targetRepo) {
    try {
      const repoContextLoader = RepositoryContextLoader.getInstance();
      const currentRepo = repoContextLoader.getCurrentRepository();
      if (currentRepo?.github) {
        targetRepo = `${currentRepo.github.owner}/${currentRepo.github.repo}`;
      }
    } catch {
      // Context loader unavailable — targetRepo stays undefined
    }
  }

  if (!workspaceRoot) {
    const error = new Error("No workspace folder open");
    callbacks?.onError?.(error);
    callbacks?.onComplete?.({ success: false, exitCode: null, error });

    return {
      process: null as unknown as ChildProcess,
      stage,
      issueNumber,
      kill: () => {},
    };
  }

  // Skill composition is deferred until the adapter AND the model are final
  // (#79). Overlay keys are derived from the model that actually executes
  // (ADR 016 §2), so composing here — before the escalation, floor and
  // fallback logic below has run — would key the cascade off a tier the stage
  // is not going to use. See the render block after the model decision.

  // Per-stage adapter resolution (Issue #3223 — Wave 2 of Epic #3212; Issue
  // #3230 added Step 2.5 — AutoProviderRouter).
  //
  // Replaces the previous `getExecutionAdapter(workspaceRoot)` global lookup
  // with `resolveStageAdapter(stage, workspaceRoot, env, autoRouterOptions)`,
  // which honors the precedence chain
  //   env → pipeline.stage_adapters.<stage> → auto-router → ui.core.adapter
  //   → "claude"
  // and returns an `{adapter, source, rationale?, routerModel?}` decision.
  // This makes mixed-adapter pipelines (e.g. Claude planning → Gemini dev)
  // work and lets the SDK router pick adapters when no explicit override is
  // configured. The interactive dispatcher (`runStageSkillInteractive`,
  // ~line 3609) still uses the global lookup intentionally — see comment.
  const autoRouterOptions = buildAutoRouterOptions(stage, workspaceRoot, issueMetadata);
  const initialDecision = resolveStageAdapter(stage, workspaceRoot, process.env, autoRouterOptions);
  // A cap-recovery pin from the Go scheduler replaces the whole local decision
  // (#1545). Not a preference among rungs — every rung resolves back to the
  // provider whose usage cap just exhausted its tier ladder, so consulting them
  // is how the run walks straight back into the wall it is recovering from. The
  // pin is validated as a known adapter first: an unrecognised value falls back
  // to the local decision rather than failing the stage on a typo.
  const pinnedAdapter =
    adapterPin && ExecutionAdapterSchema.safeParse(adapterPin).success
      ? (adapterPin as ExecutionAdapter)
      : undefined;
  // A remote run request's pin (#1656) is strict: see `adapterPinRequested`.
  const requestedPin = adapterPinRequested === true && !!adapterPin;
  let adapter: ExecutionAdapter = pinnedAdapter ?? initialDecision.adapter;
  let adapterSource: AdapterSource = pinnedAdapter
    ? requestedPin
      ? "remote-request"
      : "cap-fallback"
    : initialDecision.source;
  let routerRationale: string | undefined = pinnedAdapter ? undefined : initialDecision.rationale;
  // The model input dispatch resolves an opencode stage's model from
  // (`requestedModel` below): the caller's model, else resolveModel's. Only
  // an opencode candidate needs it, so it is resolved at most once, on demand.
  let openCodeModelInput: { model: string | undefined } | undefined;
  const openCodeDispatchModelInput = (): string | undefined =>
    (openCodeModelInput ??= {
      model:
        modelOverride ??
        resolveModel(
          stage,
          workspaceRoot,
          pauseAutoRouting ? undefined : issueMetadata,
          issueNumber
        ).model,
    }).model;
  let prereqError =
    requestedPin && !pinnedAdapter
      ? `the requested adapter "${adapterPin}" is not one this extension runs`
      : validateAdapterPrerequisites(
          adapter,
          workspaceRoot,
          "headless",
          adapter === "opencode" ? openCodeDispatchModelInput() : undefined
        );

  // Issue #3231 — track every adapter the dispatcher considers at stage start,
  // in order. Element 0 is always the primary; subsequent elements are
  // fallback candidates from `walkAdapterFallback`. Persisted on
  // `AdapterDecision.adapterFallbackChainUsed` so per-stage execution-history
  // records can attribute the routing audit trail (AC #5). The walker is
  // strictly stage-start — no mid-stream fallback after token spend.
  const chainUsed: ExecutionAdapter[] = [adapter];
  // Snapshot the primary's prereq error so the [stage:adapter-unavailable]
  // envelope (when emitted with no fallback walked) carries the original
  // reason, not a stale value from the walker's last hop.
  const primaryPrereqError = prereqError;
  let chainExhausted = false;

  // A remote run request's pin never walks the chain (#1656): the stage fails
  // below with [stage:adapter-unavailable] source=remote-request instead.
  if (prereqError && !requestedPin) {
    // AC #3 — when the resolved adapter's prereq validation fails, walk the
    // effective fallback chain (per-stage override → global chain → built-in
    // default — AC #1, #2). Strict mode (`pipeline.disable_fallback: true` —
    // AC #7) returns an empty effective chain so `walkAdapterFallback` is
    // a no-op and the dispatcher falls through to the
    // [stage:adapter-unavailable] envelope below.
    const walk = walkAdapterFallback(
      adapter,
      prereqError,
      (candidate) =>
        validateAdapterPrerequisites(
          candidate,
          workspaceRoot,
          "headless",
          candidate === "opencode" ? openCodeDispatchModelInput() : undefined
        ),
      workspaceRoot,
      stage,
      initialDecision.source === "auto-router" || initialDecision.source === "default"
    );
    // Append every fallback candidate the walker tried (skip element 0 — it
    // is the failed primary, already in chainUsed).
    for (let i = 1; i < walk.hopsAttempted.length; i++) {
      chainUsed.push(walk.hopsAttempted[i]);
      // AC #4 — info-level log per hop using the AC-specified format.
      const hop = walk.hopsAttempted[i];
      callbacks?.onStderr?.(
        `[skillRunner] primary=${adapter} unavailable: ${prereqError}; ` +
          `falling back to ${hop} per pipeline.adapter_fallback_chain\n`
      );
    }
    if (walk.winner) {
      adapter = walk.winner.adapter;
      adapterSource = walk.winner.source;
      routerRationale = undefined;
      prereqError = null;
    } else if (walk.hopsAttempted.length > 1) {
      // The walker tried at least one fallback candidate but every one
      // failed. Distinguish this from "primary-only failed" by marking the
      // chain as exhausted — the dispatcher emits [stage:no-adapter-available].
      chainExhausted = true;
      prereqError = walk.lastError || prereqError;
    }
  }

  if (prereqError) {
    // AC #3 / AC #6 — emit a structured envelope that AutoRetroService
    // recognizes via its `[stage:` prefix routing. Two distinct shapes:
    //
    // - `[stage:no-adapter-available]` — the walker tried the full effective
    //   chain and every candidate failed. `adapters_tried` lists every hop.
    // - `[stage:adapter-unavailable]`   — primary failed and no fallback was
    //   walked (chain disabled by `disable_fallback`, empty effective chain,
    //   or the primary's failure already exhausted the only candidate).
    const error = chainExhausted
      ? new Error(
          `[stage:no-adapter-available] adapters_tried=[${chainUsed.join(",")}] ` +
            `reason=${prereqError}`
        )
      : new Error(
          `[stage:adapter-unavailable] adapter=${adapter} source=${adapterSource} ` +
            `reason=${primaryPrereqError ?? prereqError}`
        );
    callbacks?.onError?.(error);
    callbacks?.onComplete?.({
      success: false,
      exitCode: null,
      error,
      adapterDecision: {
        adapter,
        source: adapterSource,
        // Only emit the audit trail when fallback was actually walked
        // (length ≥ 2). Length-1 keeps records terse for the common
        // primary-only-failed-with-disable_fallback path.
        ...(chainUsed.length >= 2 ? { adapterFallbackChainUsed: chainUsed } : {}),
      },
    });
    return {
      process: null as unknown as ChildProcess,
      stage,
      issueNumber,
      kill: () => {},
    };
  }

  // Surface the resolved adapter when it differs from the hardcoded default
  // OR was selected via a non-default precedence step (env / stage-config /
  // auto-router / fallback). Keeps log noise minimal for default-config users
  // (AC #6). Issue #3230 — when the auto-router picked, include the rationale
  // string so operators can audit cost/capability/context trade-offs.
  if (adapterSource !== "default") {
    if (adapterSource === "auto-router" && routerRationale) {
      callbacks?.onStderr?.(
        `[skillRunner] Auto-router: adapter=${adapter} rationale="${routerRationale}"\n`
      );
    } else {
      callbacks?.onStderr?.(`[skillRunner] Stage adapter: ${adapter} (source=${adapterSource})\n`);
    }
  }

  // Resolve the model. EXACTLY ONE resolver runs per dispatch (#340).
  //
  // When `modelOverride` is set it IS the decision, and the local chain does
  // not run at all: on the IPC path that value is the Go scheduler's
  // `resolveDispatchModel` result — escalation after a failed stage, sticky
  // model-unavailable downgrades (#42), the `model_routing.minimum_model`
  // floor (#366), the pr-merge haiku floor (#197) and the feature-validate
  // haiku gate — and on the extension-orchestrated path it is that
  // orchestrator's escalation engine (#1343) or an operator's run override.
  // Before #340 this branch still ran `resolveModel` for a display-only
  // `escalatedFrom`, and `services/SkillRunner` passed `undefined` here, so
  // the local chain's answer reached the CLI and every Go-side escalation was
  // computed, logged, recorded in run history — and thrown away.
  //
  // Consequence, stated rather than left implicit: everything inside
  // `resolveModel` applies ONLY where `resolveModel` runs. What the Go
  // scheduler reimplemented so the IPC path keeps it — performance-mode pins,
  // `pipeline.stage_models` and its env overrides, `model_routing.mode`, the
  // lightweight stage defaults, the `minimum_model` floor — lives in
  // `stageBaseModel`/`resolveDispatchModel`
  // (internal/orchestrator/dispatch_routing.go). What has no Go counterpart and
  // is therefore NOT consulted on the IPC path: the adaptive policy override,
  // the A/B experiment assignment, and `AutoModelSelector` (Go routes from the
  // issue's complexity score at pickup instead). See docs/PIPELINE_EXECUTION.md.
  //
  // When pauseAutoRouting is true (Issue #1395 - health emergency policy), skip
  // issueMetadata so AutoModelSelector is not consulted — resolution falls through
  // to config/default model while still respecting env var and stage-default overrides.
  //
  // Moved above skill composition (#79): the render keys its overlay cascade
  // off this value, so it has to be final first.
  const effectiveMetadata = pauseAutoRouting ? undefined : issueMetadata;
  let baseDecision: ModelDecision;
  // The tier the orchestrator decided, BEFORE any adapter-specific translation
  // (codex "sonnet" → "gpt-5.4"). Kept separately because two questions below
  // are about the decision, not about what the adapter launches: whether the
  // active performance mode pinned this tier, and what the served-model report
  // must be measured against.
  // A remote run request's model (#1656) is dispatched exactly as requested
  // on its pinned adapter: no band normalization, no configured-model
  // fallback. A band name (`sonnet`) is still translated, because a band is
  // not a model id any CLI launches.
  const pinnedVerbatimModel =
    requestedPin && modelOverride && modelTierBand(modelOverride) !== modelOverride
      ? modelOverride
      : undefined;
  let requestedModel: string;
  if (modelOverride) {
    requestedModel = modelOverride;
    baseDecision = {
      model:
        adapter === "codex" && !pinnedVerbatimModel
          ? resolveCodexPipelineModel(modelOverride, workspaceRoot)
          : modelOverride,
      source: modelOverrideSource ?? "user-override",
      // Effort: the wire envelope's value when the caller supplied one
      // (#581 — the Go scheduler resolved it with the same chain and the
      // extension executes it verbatim), else resolved locally — it is not
      // part of the model decision the caller owns, and dropping it here
      // silently discarded `model_routing.stage_efforts` on every overridden
      // dispatch. The wire value is gated on the EFFORT_LEVELS ladder so an
      // off-vocabulary value falls back instead of reaching `--effort`.
      effort:
        effortOverride && (EFFORT_ORDER as readonly string[]).includes(effortOverride)
          ? (effortOverride as ClaudeEffort)
          : resolveStageEffort(stage, workspaceRoot, effectiveMetadata),
    };
  } else {
    const resolved = resolveModel(stage, workspaceRoot, effectiveMetadata, issueNumber);
    requestedModel = resolved.model;
    baseDecision =
      adapter === "codex"
        ? { ...resolved, model: resolveCodexPipelineModel(resolved.model, workspaceRoot) }
        : resolved;
  }
  // Issue #3230: when the AutoProviderRouter picked the adapter, attribute the
  // model selection to "auto-router" so per-stage history records the routing
  // step accurately. Skip when the user explicitly overrode the model
  // (override beats router for source attribution).
  const modelDecision: ModelDecision =
    adapterSource === "auto-router" && !modelOverride
      ? { ...baseDecision, source: "auto-router" }
      : baseDecision;

  // Did the active performance mode pin this tier? (#340)
  //
  // The Maximum-mode Codex override used to test only
  // `modelDecision.source === "performance-mode"` — a proxy that held while
  // `resolveModel` was the sole resolver. On the IPC path Go applies the same
  // pin but labels the source `go-scheduler`, so the override also needs to ask
  // whether the active mode pinned the requested tier.
  //
  // It reads MODE_PROFILES rather than the mode NAME, so it answers for the one
  // mode that pins (`maximum`) and stays false for the envelope modes, whose
  // `stages` maps are empty — an efficiency/frontier run has no pinned tier to
  // hand an adapter.
  //
  // The comparison runs on BANDS. The wire value is a `string`, and the pin in
  // MODE_PROFILES is the band `"opus"`; comparing it against a concrete id
  // ("claude-opus-5", which is what `reRouteContext` writes into
  // `pickup_recommendation.dev_model` the moment an operator switches to
  // Maximum) is false for the exact input this predicate exists to catch.
  const modePinnedTier = ((): boolean => {
    const mode = getPerformanceMode(workspaceRoot);
    if (mode === "elevated") return false;
    const pinned = getModeStageProfile(mode, stage)?.model;
    if (!pinned) return false;
    return pinned === (modelTierBand(requestedModel) ?? requestedModel);
  })();

  // Adapter CLIs launch concrete provider ids, while both orchestrators make
  // routing decisions in registry bands. Normalize concrete-but-known inputs
  // too because the HeadlessOrchestrator and operator overrides can supply
  // either spelling. Unknown/local ids have no band and therefore fall back to
  // the adapter's configured model below.
  const requestedBand = modelTierBand(requestedModel);

  // Record the resolved model up-front, before the CLI spawns (#367), so a
  // stage killed before completion still attributes its true model rather than
  // 'unknown'. Fires once here for every adapter; non-Claude adapters may be
  // translated just before spawn, but that later value is reconciled by the Go
  // handler's latest-wins recording at completion.
  //
  // Only the HeadlessOrchestrator supplies this callback, and that is
  // deliberate (#340). Its implementation calls
  // `pipeline.notifyStageTransition`, whose Go handler keys `activeRuntimes` by
  // issue number for extension-initiated runs and MINTS a runtime when none
  // exists — wiring it on the IPC path would create a second, competing
  // RuntimeState alongside the scheduler's own. The IPC path needs no
  // equivalent: the Go scheduler already records the dispatch model up-front,
  // at stage start, from the same value it sent over the wire.

  // Compose the skill through `nightgauge skill render` — the ONE composer
  // (#78, ADR 016 §4). Platform-resolved content (#1473) arrives already
  // rendered, so it only needs frontmatter extraction and the one path
  // rewrite; the disk path gets both from the binary.
  let skillDir: string;
  let renderedSkillPath: string;
  let skillData: {
    content: string;
    allowedTools: string[];
    declaredAllowedTools: string[];
    mcpTools: string[];
    programmaticTools?: string[];
  };
  // The file the stage's tools come from, named by a refusal and handed to
  // `nightgauge-sdk stage` with the render (#2381).
  let skillSource: string;
  // The tools a non-interactive run is granted out of the skill's own
  // allowed-tools: empty when it declares none.
  let headlessDeclaredTools: string[];
  try {
    const rendered = renderSkill(stage, modelDecision.model, adapter, true, workspaceRoot);
    skillDir = rendered.skillDir;
    renderedSkillPath = rendered.skillPath;
    skillSource = rendered.skillPath;
    if (injectedSkillContent) {
      const parsed = parseSkillContent(injectedSkillContent);
      if (parsed) skillSource = `platform-injected SKILL.md for ${stage}`;
      skillData = parsed
        ? {
            ...parsed,
            // The ONLY rewrite on this path. The binary already rewrote its
            // own render; applying it to that body too would double-expand
            // (see buildSkillPrompt) — which is why the injected body is
            // rewritten HERE and the rendered body is not rewritten at all.
            content: rewriteSkillRelativePaths(parsed.content, stage, rendered.skillDir),
          }
        : rendered;
    } else {
      skillData = rendered;
    }
    // The render above is headless, so the binary already refused a disk
    // skill left with no tool; an injected skill is refused here (#2390).
    headlessDeclaredTools = filterHeadlessTools(skillData.declaredAllowedTools, skillSource);
    callbacks?.onStderr?.(`[skillRunner] skill_path=${skillSource}\n`);
  } catch (err) {
    const error = err instanceof Error ? err : new Error(String(err));
    callbacks?.onError?.(error);
    callbacks?.onComplete?.({ success: false, exitCode: null, error });

    return {
      process: null as unknown as ChildProcess,
      stage,
      issueNumber,
      kill: () => {},
    };
  }

  // Build the prompt. Mutable: the Haiku behavioral preamble (#77 → #106)
  // is prepended below now that the model decision is final.
  let prompt = buildSkillPrompt(stage, skillData.content, issueNumber, skillDir);
  if (promptTrailer) prompt += promptTrailer;

  // Behavioral preamble for the Haiku tier (#77 → #106): prepended
  // prompt-proximally now that the model decision is final; measured skip
  // on Sonnet/Opus. Mirrors the Go scheduler and SDK StageExecutor
  // injections.
  prompt = withBehavioralPreamble(prompt, modelDecision.model);

  // Estimate token count (~4 chars per token for English text)
  const estimatedTokens = Math.ceil(prompt.length / 4);
  const tokenLabel =
    estimatedTokens > 1000 ? `${(estimatedTokens / 1000).toFixed(1)}K` : String(estimatedTokens);

  // Emit headless mode (Issue #496)
  callbacks?.onMode?.("headless");

  // Merge MCP tools: config.yaml stage overrides frontmatter when present.
  // Global config tools are always merged in. (Issue #1725, #1726)
  const mcpToolsFromFrontmatter = skillData.mcpTools;
  const mcpToolsFromConfig = getMcpToolsConfig(workspaceRoot, stage);
  const configStageMcpTools = getStageMcpTools(workspaceRoot, stage);
  // Stage-level config overrides frontmatter; global config always merges in
  const baseMcpTools =
    configStageMcpTools.length > 0 ? configStageMcpTools : mcpToolsFromFrontmatter;
  const mergedMcpTools = Array.from(new Set([...baseMcpTools, ...mcpToolsFromConfig]));
  const resolvedMcpTools = resolveMcpTools(mergedMcpTools, workspaceRoot);

  if (resolvedMcpTools.length > 0) {
    callbacks?.onStderr?.(`[skillRunner] MCP tools: ${resolvedMcpTools.join(", ")}\n`);
  }

  // Filter out AskUserQuestion - it doesn't work in headless mode (-p)
  // Claude CLI treats it as a permission denial, causing the agent to retry
  // repeatedly and flood the output. See Issue #118, #171, #205. A skill left
  // with no tool was refused above (#2390), so this list is never emptied.
  const filteredTools = filterHeadlessTools(skillData.allowedTools, skillSource);

  const allAllowedTools = [...filteredTools, ...resolvedMcpTools];

  let cmd = "claude";
  let args: string[];

  // Served-effort attribution (#606): the effort this dispatch ACTUALLY
  // forwards, set by whichever adapter branch below emits one — the claude
  // `--effort` flag, the codex reasoning effort, the grok effort — each
  // normalized INTO the EFFORT_LEVELS vocabulary (the one-way adapter-boundary
  // filter: vendor-native sub-`low` rungs report as "low"). Stays undefined
  // when the dispatch carries no effort axis: the provider default served and
  // the extension cannot observe which rung — honestly unreported, never a
  // guess. The ServedModel analogue, reported through pipeline.stageResult.
  let dispatchedEffort: string | undefined;

  // The plugin a Claude stage loads and proves it loaded (#2723). Null for every
  // other adapter.
  let pluginGate: ClaudePluginGate | null = null;

  // Resolved once per dispatch: in a worktree it costs subprocesses, and the
  // Claude flags and the exported variable must agree.
  const knowledgeDir = stageKnowledgeDir(workspaceRoot);

  if (adapter === "claude") {
    const authProvider = getAuthProvider(workspaceRoot);
    const claudePlugin = resolveClaudePlugin();
    pluginGate = new ClaudePluginGate(claudePlugin.bundled, claudePlugin.expectedDir);
    args = [
      "-p",
      "--no-session-persistence",
      "--output-format",
      "stream-json",
      "--verbose",
      "--allowedTools",
      allAllowedTools.join(","),
      ...claudeSkillsDirArgs(renderedSkillPath, workspaceRoot),
      ...claudeKnowledgeDirArgs(knowledgeDir),
      ...claudePluginDirArgs(claudePlugin.dir),
    ];

    if (authProvider === "bedrock") {
      args.push("--bedrock");
      callbacks?.onStderr?.("[skillRunner] Using AWS Bedrock backend\n");
    } else if (authProvider === "vertex") {
      args.push("--vertex");
      callbacks?.onStderr?.("[skillRunner] Using Google Vertex AI backend\n");
    }

    // Pass --model from resolution chain (Issue #732)
    // Priority: env var > config > AutoModelSelector > default > 'sonnet'
    // Always pass --model explicitly — CLI default may differ from expected 'sonnet'
    args.push("--model", modelDecision.model);
    // Silently skip --effort for a model with no effort axis (e.g. Haiku 4.5).
    // Issue #1235 - Per-model effort level configuration
    // Fable (#73): the resolved effort is conformed to Fable's published
    // guidance before it reaches the CLI — explicit config floors at `high`
    // (Fable's own default), router-selected fable (L/XL only) gets `xhigh`,
    // and a deliberate pin with no explicit effort omits the flag so the
    // server default applies. Sonnet/Opus values pass through untouched.
    //
    // The EMISSION question — does this model have an effort axis at all — is
    // asked of the dispatched model, or of its registry BAND when the registry
    // does not know the raw string (#340). The
    // band is what `model_routing.stage_efforts` and Maximum mode's
    // `effort: high` are keyed on, so a concrete id — the Go scheduler's wire
    // value before it normalized, an operator's `--model claude-sonnet-4-6`, a
    // dated pin — used to drop `--effort` altogether, silently. A band the
    // registry does not recognize (a local model) falls back to the raw
    // string, which the registry also does not know: local models take no
    // `--effort`, correctly, because the gate fails closed on an unknown model
    // (#336).
    //
    // The LEVEL question is asked of the DISPATCHED model instead — see the
    // assert below. Band and model answer differently exactly when a
    // deprecated sibling of the band leader is pinned, which is the case worth
    // catching.
    const modelBand = modelTierBand(modelDecision.model) ?? modelDecision.model;
    let effort = modelDecision.effort;
    if (modelBand === "fable") {
      const conformed = conformEffortForFable(
        effort,
        getExplicitStageEffort(stage, workspaceRoot),
        modelDecision.source
      );
      if (conformed.coerced) {
        callbacks?.onStderr?.(
          `[skillRunner] Effort ${effort} conformed to ${conformed.effort} for Fable (high is Fable's documented default, and the router-selected level since #1274; xhigh/max only by explicit pin)\n`
        );
      }
      effort = conformed.effort;
    }
    const finalEffort = effort;
    // `supportedEffortsFor` takes a bare `string`. The `adapter === "claude"`
    // conjunct that used to sit here restated the enclosing branch condition
    // (this whole block is Claude-only); it is gone because the effort gate is
    // no longer Claude-only — every adapter's dispatch site now consults the
    // registry (#569; see the codex/grok preflights below). The concern the
    // conjunct guarded remains real and remains covered: nine registry entries
    // carry no `tiers` at all (the OpenAI/Google/other-provider ids), so
    // `modelTierBand` returns undefined for them and their raw id would reach
    // this gate unnormalized, where the registry answers with a real non-empty
    // ladder. What stops that ladder from becoming a `--effort` on a CLI that
    // never asked for one is the EMISSION site itself: the
    // `args.push("--effort", …)` below lives inside this Claude-only branch,
    // so no other adapter's argv can grow the flag from here.
    // Asked of the DISPATCHED model, falling back to its band: the band's leader
    // can have an axis its deprecated sibling lacks (Haiku 5.5 takes an effort,
    // Haiku 4.5 rejects one).
    const dispatchedEfforts =
      supportedEffortsFor(modelDecision.model) ?? supportedEffortsFor(modelBand);
    const supportsEffort = !!finalEffort && !!dispatchedEfforts && dispatchedEfforts.length > 0;
    if (supportsEffort && finalEffort) {
      // The gate above only says the model HAS an effort axis; this says the
      // requested level is on it (#75) — and it asks the ladder of the model
      // that is actually LAUNCHED. `--model` above carries the concrete id,
      // and a deprecated sibling of the band leader declares a shorter ladder:
      // `claude-opus-4-8` sits in band `opus`, but `max` arrived with
      // `claude-opus-5`. Validating the band's ladder read the wrong registry
      // row and let `--effort max` ship next to `--model claude-opus-4-8`.
      // Reported through the failure envelope, not thrown. #75's semantics are
      // unchanged — the stage FAILS, never downgrades, so an operator who
      // configured `max` never silently receives `xhigh` — but this function
      // returns a handle and reports failure via callbacks, and
      // `bootstrap/services.ts` calls it unguarded, so a synchronous throw
      // would escape the caller's handle-based error handling entirely. Same
      // shape as the #4021 model preflight further down.
      try {
        assertEffortSupported(finalEffort, modelDecision.model, dispatchedEfforts, stage);
      } catch (effortError) {
        const detail = effortError instanceof Error ? effortError.message : String(effortError);
        const error = new Error(
          `[stage:effort-unsupported] model=${modelDecision.model} effort=${finalEffort} ` +
            `supported=${dispatchedEfforts?.join(",") || "none"} reason=${detail}`
        );
        callbacks?.onStderr?.(`[skillRunner] Effort preflight failed: ${detail}\n`);
        callbacks?.onError?.(error);
        callbacks?.onComplete?.({ success: false, exitCode: null, error });
        return {
          process: null as unknown as ChildProcess,
          stage,
          issueNumber,
          kill: () => {},
        };
      }
      args.push("--effort", finalEffort);
      dispatchedEffort = finalEffort; // #606 served-effort attribution
    }

    const effortLabel = supportsEffort ? finalEffort : "default";
    // Consolidated metadata line (Issue #795): single compact INFO line per stage
    callbacks?.onStderr?.(
      `[skillRunner] Stage: ${stage} | Model: ${modelDecision.model} (${modelDecision.source}) | Effort: ${effortLabel} | Prompt: ~${tokenLabel} tokens\n`
    );
    // Repo identity observability (Issue #1306): log CWD and target repo for debugging
    callbacks?.onStderr?.(
      `[skillRunner] CWD: ${workspaceRoot}${targetRepo ? ` | Repo: ${targetRepo}` : ""}\n`
    );

    // AutoModelSelector reasoning (Issue #946): surface selection logic for observability
    if (modelDecision.source === "auto" && modelDecision.selectionResult?.reasoning) {
      callbacks?.onStderr?.(
        `[skillRunner]   → Reasoning: ${modelDecision.selectionResult.reasoning}\n`
      );
    }

    // Pass --fallback-model from config (Issue #626). A Fable run defaults its
    // fallback to Opus (separate Max-plan bucket) so a Fable usage-limit/overload
    // degrades gracefully mid-session instead of hard-failing.
    const fallbackModel = resolveFallbackModel(
      modelDecision.model,
      getFallbackModel(workspaceRoot)
    );
    if (fallbackModel) {
      args.push("--fallback-model", fallbackModel);
      const fableNote = modelDecision.model === "fable" ? " (Fable → Opus)" : "";
      callbacks?.onStderr?.(`[skillRunner] Fallback model: ${fallbackModel}${fableNote}\n`);
    }

    // Pass --max-turns from config (Issue #626)
    const maxTurns = getMaxTurns(workspaceRoot);
    if (maxTurns) {
      args.push("--max-turns", String(maxTurns));
      callbacks?.onStderr?.(`[skillRunner] Max turns: ${maxTurns}\n`);
    }

    // Pass --max-budget-usd from batch resource limits (Issue #626)
    const costBudget = getCostBudget(workspaceRoot);
    if (costBudget && costBudget > 0) {
      args.push("--max-budget-usd", String(costBudget));
      callbacks?.onStderr?.(`[skillRunner] Budget cap: $${costBudget}\n`);
    }
  } else {
    if (!issueNumber) {
      const error = new Error(`${adapter} adapter requires an issue number to execute a stage.`);
      callbacks?.onError?.(error);
      callbacks?.onComplete?.({ success: false, exitCode: null, error });
      return {
        process: null as unknown as ChildProcess,
        stage,
        issueNumber,
        kill: () => {},
      };
    }
    const sdkCliPath = resolveSdkCliPath(workspaceRoot);
    if (!sdkCliPath) {
      const error = new Error(
        `[stage:adapter-unavailable] adapter=${adapter} reason=Packaged Nightgauge SDK CLI not found`
      );
      callbacks?.onError?.(error);
      callbacks?.onComplete?.({ success: false, exitCode: null, error });
      return {
        process: null as unknown as ChildProcess,
        stage,
        issueNumber,
        kill: () => {},
      };
    }
    cmd = "node";
    args = [sdkCliPath, "stage", stage, String(issueNumber)];
  }
  if (adapter === "codex" && modelOverride) {
    // Both halves of the translation, because the tier band and the concrete
    // Codex id are what diverge (#340): the orchestrator decided the band, the
    // adapter runs the id, and only this line ties them together in the log.
    callbacks?.onStderr?.(
      `[skillRunner] Codex model from ${modelOverrideSource ?? "user-override"}: ` +
        `${modelOverride} → ${modelDecision.model}\n`
    );
  }

  // Load auto-accept configuration from .nightgauge/config.yaml
  const autoAcceptEnv = loadAutoAcceptConfigSync(workspaceRoot, stage);

  // Log auto-accept mode if enabled
  if (autoAcceptEnv.NIGHTGAUGE_AUTO_ACCEPT_PERMISSIONS === "true") {
    callbacks?.onStderr?.("[skillRunner] Auto-accept permissions: ENABLED\n");
    // Pass --permission-mode for explicit CLI-level permission bypass (Issue #626)
    if (adapter === "claude") {
      args.push("--permission-mode", "bypassPermissions");
      callbacks?.onStderr?.("[skillRunner] Permission mode: bypassPermissions\n");
    }
  }
  if (autoAcceptEnv.NIGHTGAUGE_AUTO_ACCEPT_STAGES === "true") {
    callbacks?.onStderr?.("[skillRunner] Auto-accept stages: ENABLED\n");
  }

  // Pass programmatic tool definitions via env var for PTC executor (Issue #1066, #1069)
  const ptcEnv: Record<string, string> = {};
  if (skillData.programmaticTools && skillData.programmaticTools.length > 0) {
    ptcEnv.NIGHTGAUGE_TOOL_DEFINITIONS = JSON.stringify(skillData.programmaticTools);
    callbacks?.onStderr?.(
      `[skillRunner] Programmatic tools: ${skillData.programmaticTools.join(", ")}\n`
    );

    // Pass ANTHROPIC_API_KEY to skill environment for PTC execution (Issue #1069)
    const apiKey = process.env.ANTHROPIC_API_KEY;
    if (apiKey) {
      ptcEnv.ANTHROPIC_API_KEY = apiKey;
      callbacks?.onStderr?.("[skillRunner] PTC API key: available\n");
    }
  }

  // Gemini configuration env vars (Issue #1056)
  // The SecretStorage API key is added for a Gemini stage only; it is never
  // in process.env, which every other stage inherits.
  // Model is resolved from config and passed explicitly.
  // Every dispatched registry band is translated to the provider id before
  // spawn (#387). The same registry mapping backs the Maximum-mode path
  // (#3214); a future band without a provider mapping falls back to the
  // configured model instead of leaking the alias to the CLI.
  const geminiEnv: Record<string, string> = {};
  if (adapter === "gemini" || adapter === "gemini-sdk") {
    Object.assign(geminiEnv, geminiApiKeyEnv());
    const bandMapping = requestedBand ? getAdapterModelForBand(requestedBand, adapter) : undefined;
    let geminiModel: string;
    let modelSourceLabel = "";
    if (pinnedVerbatimModel) {
      geminiModel = pinnedVerbatimModel;
      modelDecision.model = pinnedVerbatimModel;
      modelSourceLabel = " (remote run request)";
    } else if (bandMapping && !bandMapping.mismatch) {
      geminiModel = bandMapping.model;
      modelDecision.model = bandMapping.model;
      modelSourceLabel = " (dispatched band)";
    } else {
      geminiModel = getGeminiModel(workspaceRoot);
      modelDecision.model = geminiModel;
      modelDecision.source = "config";
    }
    geminiEnv.NIGHTGAUGE_GEMINI_MODEL = geminiModel;
    callbacks?.onStderr?.(`[skillRunner] Gemini model: ${geminiModel}${modelSourceLabel}\n`);

    const geminiAuthMethod = getGeminiAuthMethod(workspaceRoot);
    geminiEnv.NIGHTGAUGE_GEMINI_AUTH_METHOD = geminiAuthMethod;
    callbacks?.onStderr?.(`[skillRunner] Gemini auth method: ${geminiAuthMethod}\n`);
  }

  const grokEnv: Record<string, string> = {};
  if (adapter === "grok") {
    const bandMapping = requestedBand ? getAdapterModelForBand(requestedBand, adapter) : undefined;
    let grokModel: string | undefined;
    let modelSourceLabel = "";
    if (pinnedVerbatimModel) {
      grokModel = pinnedVerbatimModel;
      modelDecision.model = pinnedVerbatimModel;
      modelSourceLabel = " (remote run request)";
    } else if (bandMapping && !bandMapping.mismatch) {
      grokModel = bandMapping.model;
      modelDecision.model = bandMapping.model;
      modelSourceLabel = " (dispatched band)";
    }
    if (grokModel) {
      grokEnv.NIGHTGAUGE_GROK_MODEL = grokModel;
      callbacks?.onStderr?.(`[skillRunner] Grok model: ${grokModel}${modelSourceLabel}\n`);
    } else {
      callbacks?.onStderr?.("[skillRunner] Grok model: (CLI default / registry)\n");
    }

    // The grok dispatch effort (#606): the dispatch envelope is the primary
    // source — the Go scheduler's wire effort on the IPC path (executed
    // verbatim, #340/#581), the local resolveStageEffort chain otherwise —
    // with the provider-global NIGHTGAUGE_GROK_EFFORT env var DEMOTED from
    // sole authority (#569) to operator override: the most explicit, most
    // ephemeral signal wins when set, exactly like the
    // NIGHTGAUGE_PIPELINE_STAGE_MODEL_* overrides. This is what lets an
    // EvaluateDowngrade same-model effort descent (the #532 ladder) actually
    // reach the spawned CLI: the descended rung rides the wire effort. The
    // envelope value is delivered through the SAME env contract the SDK
    // GrokAdapter already reads, so the adapter needs no second channel.
    const grokOperatorEffort = process.env.NIGHTGAUGE_GROK_EFFORT?.trim() || undefined;
    const grokEffort = grokOperatorEffort ?? modelDecision.effort;
    if (grokEffort) {
      if (!grokOperatorEffort) {
        grokEnv.NIGHTGAUGE_GROK_EFFORT = grokEffort;
      }
      callbacks?.onStderr?.(
        `[skillRunner] Grok effort: ${grokEffort}${grokOperatorEffort ? " (operator override)" : " (dispatch envelope)"}\n`
      );
    }

    // Registry effort gate (#569 → #606): the effort that will ACTUALLY
    // dispatch — operator override else envelope — must sit on the
    // supported_efforts ladder of the model this dispatch will actually
    // serve, checked against the band-mapped model when one was resolved
    // above, else the same env cascade the SDK GrokAdapter reads. A rung the
    // model does not declare fails the stage closed here, BEFORE spawn,
    // instead of reaching `grok --effort` and dying as #532's signature
    // (exit 1 in seconds, no work, nothing classified).
    const grokEffortPreflight = preflightAdapterEffort(
      "grok",
      grokEffort,
      grokModel ?? process.env.NIGHTGAUGE_GROK_MODEL ?? process.env.NIGHTGAUGE_MODEL,
      stage
    );
    if (grokEffortPreflight.warning) {
      callbacks?.onStderr?.(
        `[skillRunner] Grok effort preflight: ${grokEffortPreflight.warning}\n`
      );
    }
    if (grokEffortPreflight.error) {
      const error = grokEffortPreflight.error;
      callbacks?.onStderr?.(`[skillRunner] Effort preflight failed: ${error.message}\n`);
      callbacks?.onError?.(error);
      callbacks?.onComplete?.({ success: false, exitCode: null, error });
      return {
        process: null as unknown as ChildProcess,
        stage,
        issueNumber,
        kill: () => {},
      };
    }
    dispatchedEffort = servedEffortLevel(grokEffort); // #606 served-effort attribution
  }

  // Codex model configuration (Issue #1656)
  const codexEnv: Record<string, string> = {};
  if (adapter === "codex") {
    // When the active performance mode is `maximum` (or legacy supercharge),
    // prefer the user-configurable Codex override (the
    // `NIGHTGAUGE_SUPERCHARGE_CODEX_MODEL` env var or the legacy
    // `pipeline.supercharge.codex_model`) so users
    // can point the heavy tier at a new model without a code change. Falls
    // through to modelDecision.model, which for `maximum` already resolves
    // to the registry's opus tier (CODEX_TIER_MODEL_MAP.opus) via
    // resolveCodexPipelineModel("opus").
    const heavyCodexOverride =
      modelDecision.source === "performance-mode" ||
      modelDecision.source === "supercharge" ||
      modePinnedTier
        ? getSuperchargeCodexModel(workspaceRoot)
        : undefined;
    const codexModel = heavyCodexOverride ?? modelDecision.model;
    codexEnv.NIGHTGAUGE_CODEX_MODEL = codexModel;
    const codexEffort = modelDecision.effort ?? getCodexReasoningEffort(workspaceRoot);

    // Registry effort gate (#569): same rule as the Claude and Grok paths —
    // the reasoning effort this dispatch forwards must sit on the resolved
    // model's supported_efforts ladder. Fails the stage closed BEFORE spawn;
    // an unknown model passes with a logged warning (#336). Codex-native
    // sub-`low` rungs (`none`) normalize to `low` for the membership check,
    // matching the grok-vocabulary rule (#523); the dispatched env value is
    // untouched. (Deriving a codex-specific ladder is #435, out of scope.)
    const codexEffortPreflight = preflightAdapterEffort("codex", codexEffort, codexModel, stage);
    if (codexEffortPreflight.warning) {
      callbacks?.onStderr?.(
        `[skillRunner] Codex effort preflight: ${codexEffortPreflight.warning}\n`
      );
    }
    if (codexEffortPreflight.error) {
      const error = codexEffortPreflight.error;
      callbacks?.onStderr?.(`[skillRunner] Effort preflight failed: ${error.message}\n`);
      callbacks?.onError?.(error);
      callbacks?.onComplete?.({ success: false, exitCode: null, error });
      return {
        process: null as unknown as ChildProcess,
        stage,
        issueNumber,
        kill: () => {},
      };
    }

    if (codexEffort) {
      codexEnv.NIGHTGAUGE_CODEX_REASONING_EFFORT = codexEffort;
      // #606 served-effort attribution: the codex reasoning vocabulary is a
      // last-mile translation, so report what actually dispatched, normalized
      // one-way into EFFORT_LEVELS (`none` → "low", #523).
      dispatchedEffort = servedEffortLevel(codexEffort);
    }
    const sourceSuffix = modelOverride
      ? " (run override)"
      : heavyCodexOverride
        ? " (performance-mode override)"
        : "";
    callbacks?.onStderr?.(`[skillRunner] Codex model: ${codexModel}${sourceSuffix}\n`);
    callbacks?.onStderr?.(
      `[skillRunner] Codex reasoning effort: ${codexEffort ?? "(provider default)"}\n`
    );

    const codexCliCommand = getCodexCliCommand(workspaceRoot);
    codexEnv.NIGHTGAUGE_CODEX_CLI_COMMAND = codexCliCommand;
    callbacks?.onStderr?.(`[skillRunner] Codex CLI command: ${codexCliCommand}\n`);

    const codexCliArgs = getCodexCliArgs(workspaceRoot);
    if (codexCliArgs) {
      codexEnv.NIGHTGAUGE_CODEX_CLI_ARGS = codexCliArgs;
      callbacks?.onStderr?.(`[skillRunner] Codex CLI args: ${codexCliArgs}\n`);
    } else {
      codexEnv.NIGHTGAUGE_CODEX_CLI_ARGS = "";
      callbacks?.onStderr?.("[skillRunner] Codex CLI args: (adapter defaults)\n");
    }

    const codexResumeEnabled = getCodexResumeEnabled(workspaceRoot);
    codexEnv.NIGHTGAUGE_CODEX_RESUME_ENABLED = codexResumeEnabled ? "true" : "";
    callbacks?.onStderr?.(
      `[skillRunner] Codex session resume: ${codexResumeEnabled ? "enabled" : "disabled"}\n`
    );
  }

  // Copilot model and GitHub auth configuration (Issue #1946)
  // The dispatched registry band takes precedence over the configured model
  // (#387). A missing provider mapping falls back to configuration; every
  // current Copilot band maps through the shared registry.
  const copilotEnv: Record<string, string> = {};
  if (adapter === "copilot") {
    const bandMapping = requestedBand ? getAdapterModelForBand(requestedBand, adapter) : undefined;
    let copilotModel: string | undefined;
    let modelSourceLabel = "";
    if (pinnedVerbatimModel) {
      copilotModel = pinnedVerbatimModel;
      modelDecision.model = pinnedVerbatimModel;
      modelSourceLabel = " (remote run request)";
    } else if (bandMapping && !bandMapping.mismatch) {
      copilotModel = bandMapping.model;
      modelDecision.model = bandMapping.model;
      modelSourceLabel = " (dispatched band)";
    } else {
      copilotModel = getCopilotModel(workspaceRoot);
      if (copilotModel) modelDecision.model = copilotModel;
      modelDecision.source = "config";
    }
    if (copilotModel) {
      copilotEnv.NIGHTGAUGE_COPILOT_MODEL = copilotModel;
      callbacks?.onStderr?.(`[skillRunner] Copilot model: ${copilotModel}${modelSourceLabel}\n`);
    } else {
      callbacks?.onStderr?.("[skillRunner] Copilot model: (CLI default)\n");
    }

    // Pass GitHub auth tokens for copilot binary authentication
    // Cascade: GH_TOKEN → GITHUB_TOKEN → COPILOT_GITHUB_TOKEN
    // CopilotCliAdapter.validateAuth() will fall back to `copilot auth status`
    // if none are present.
    if (process.env.GH_TOKEN) copilotEnv.GH_TOKEN = process.env.GH_TOKEN;
    if (process.env.GITHUB_TOKEN) copilotEnv.GITHUB_TOKEN = process.env.GITHUB_TOKEN;
    if (process.env.COPILOT_GITHUB_TOKEN)
      copilotEnv.COPILOT_GITHUB_TOKEN = process.env.COPILOT_GITHUB_TOKEN;

    const hasToken =
      process.env.GH_TOKEN || process.env.GITHUB_TOKEN || process.env.COPILOT_GITHUB_TOKEN;
    callbacks?.onStderr?.(
      hasToken
        ? "[skillRunner] Copilot auth: token available\n"
        : "[skillRunner] Copilot auth: no token in env — will attempt `copilot auth status`\n"
    );
  }

  // OpenCode model (Issue #1657). The SDK OpenCodeAdapter the stage CLI runs
  // reads its `<provider>/<model>` from NIGHTGAUGE_MODEL and passes the same
  // value to `nightgauge opencode config --model` (#1648), so this is the one
  // value the per-run config and `-m` are both built from. A stage model that
  // already names a provider is dispatched as is; a band is translated through
  // the SDK resolver against `opencode.model`, and a band a local provider
  // cannot honour keeps the configured local model, recorded as `config`.
  const opencodeEnv: Record<string, string> = {};
  if (adapter === "opencode") {
    const configuredOpenCodeModel = getOpenCodeModel(workspaceRoot) ?? "";
    let openCodeModel: string;
    let modelSourceLabel = "";
    const bandMapping = requestedBand
      ? getAdapterModelForBand(requestedBand, adapter, configuredOpenCodeModel)
      : undefined;
    if (requestedModel.includes("/")) {
      openCodeModel = requestedModel;
    } else if (bandMapping && !bandMapping.mismatch) {
      openCodeModel = bandMapping.model;
      modelSourceLabel = " (dispatched band)";
    } else {
      if (bandMapping?.mismatch) {
        callbacks?.onStderr?.(
          `[skillRunner] OpenCode cannot honor dispatched tier "${bandMapping.model}" on ` +
            `"${configuredOpenCodeModel || "(no opencode.model)"}" — using the configured model.\n`
        );
      }
      openCodeModel = configuredOpenCodeModel;
      modelDecision.source = "config";
    }
    modelDecision.model = openCodeModel;
    if (openCodeModel) opencodeEnv.NIGHTGAUGE_MODEL = openCodeModel;
    callbacks?.onStderr?.(
      `[skillRunner] OpenCode model: ${openCodeModel || "(unconfigured)"}${modelSourceLabel}\n`
    );
  }

  // Generate GEMINI.md for Gemini-based adapters before spawn (Issue #1055)
  if (adapter === "gemini" || adapter === "gemini-sdk") {
    try {
      const generator = new GeminiContextGenerator();
      const geminiPath = generator.generateSync({
        projectRoot: workspaceRoot,
        stage,
        issueNumber: issueNumber ?? 0,
        adapter,
      });
      if (geminiPath) {
        callbacks?.onStderr?.(`[skillRunner] Generated GEMINI.md for ${adapter} adapter\n`);
      }
    } catch (error) {
      callbacks?.onStderr?.(
        `[skillRunner] Warning: Failed to generate GEMINI.md: ${error instanceof Error ? error.message : String(error)}\n`
      );
    }
  }

  // Provision AGENTS.md steering for the Codex adapter before spawn (Issue #4028).
  // Non-destructive: writes a managed block, preserving any user-authored AGENTS.md.
  if (adapter === "codex") {
    try {
      const codexPath = new CodexContextGenerator().generateSync({
        projectRoot: workspaceRoot,
        stage,
        issueNumber: issueNumber ?? 0,
        adapter,
      });
      if (codexPath) {
        callbacks?.onStderr?.(`[skillRunner] Provisioned AGENTS.md steering for ${adapter}\n`);
      }
    } catch (error) {
      callbacks?.onStderr?.(
        `[skillRunner] Warning: Failed to provision AGENTS.md: ${error instanceof Error ? error.message : String(error)}\n`
      );
    }

    // Make the pipeline's MCP servers reachable from Codex stages by translating
    // .mcp.json → ~/.codex/config.toml [mcp_servers.*] (Issue #4025). Idempotent
    // and intentionally PERSISTED (no cleanup), preserving any user-defined
    // [mcp_servers.*] tables outside the managed block.
    try {
      const mcpResult = new CodexMcpProvisioner().provisionSync({
        workspaceRoot,
        adapter,
      });
      if (mcpResult && mcpResult.provisioned.length > 0) {
        callbacks?.onStderr?.(
          `[skillRunner] Provisioned Codex MCP servers [${mcpResult.provisioned.join(", ")}] → ${mcpResult.configPath}\n`
        );
      }
      if (mcpResult && mcpResult.skippedCollisions.length > 0) {
        callbacks?.onStderr?.(
          `[skillRunner] Skipped Codex MCP servers (user-defined) [${mcpResult.skippedCollisions.join(", ")}]\n`
        );
      }
    } catch (error) {
      callbacks?.onStderr?.(
        `[skillRunner] Warning: Failed to provision Codex MCP config: ${error instanceof Error ? error.message : String(error)}\n`
      );
    }
  }

  // Compute absolute CLAUDE_PLUGIN_ROOT so hook scripts (wait-for-ci-checks.sh,
  // fetch-ci-failure-logs.sh, the push-to-main guard, etc.) are always found
  // regardless of which repo is the active working directory. Resolves to the
  // extension's bundled hooks on a packaged host, so
  // non-nightgauge workspaces (platform, dashboard, customer repos, the
  // acmeapp incident) still load the deterministic safety guards instead of
  // pointing CLAUDE_PLUGIN_ROOT at a non-existent path. @see resolvePluginRoot
  const computedPluginRoot = resolvePluginRoot();
  if (!computedPluginRoot) {
    callbacks?.onStderr?.(
      `[skillRunner] WARNING: no claude-plugins/nightgauge hooks found (live or bundled) — ` +
        `pipeline safety guards (push-to-main block, workflow gate) will NOT run for this stage\n`
    );
  }

  // GitHub token injection (Issues #2487, #2670)
  // Resolve the best available GitHub token using priority chain:
  // config.yaml (github_auth.token/tokens) → GITHUB_TOKEN env → github_user → gh auth token
  // Both GH_TOKEN and GITHUB_TOKEN are set so `gh` CLI and direct API consumers work.
  const perRepoTokenEnv: Record<string, string> = {};
  const tokenResult = resolveTokenForSubprocess(workspaceRoot);
  if (tokenResult) {
    perRepoTokenEnv.GH_TOKEN = tokenResult.token;
    perRepoTokenEnv.GITHUB_TOKEN = tokenResult.token;
    callbacks?.onStderr?.(`[skillRunner] GitHub token source: ${tokenResult.source}\n`);
  } else {
    callbacks?.onStderr?.(
      `[skillRunner] WARNING: No GitHub token resolved — subprocess may fail API calls\n`
    );
  }

  // Provider-aware model preflight (#4021): the LAST gate before spawn. All
  // adapter-specific model env vars are populated above (including performance-
  // mode / supercharge overrides), so this is the single choke point. For a
  // CLOSED adapter (codex/gemini/gemini-sdk) an invalid model is rejected here
  // with an actionable message — never at CLI spawn time. The resolved concrete
  // model is written back into the env so a routing tier (haiku|sonnet|opus|
  // fable) can never leak to the CLI as --model.
  //
  // NOT validated here: `claude` (passes --model as a tier arg natively, sets no
  // model env).
  //
  // On failure we DO NOT throw: runStageSkillHeadless returns a handle and
  // reports failures via callbacks (mirroring the prereq / skill-not-found paths
  // above). A synchronous throw here would escape past the caller's handle-based
  // error handling. Emit a `[stage:model-invalid]` envelope and return.
  try {
    if (adapter === "codex" && codexEnv.NIGHTGAUGE_CODEX_MODEL) {
      codexEnv.NIGHTGAUGE_CODEX_MODEL = validateModelForAdapter(
        "codex",
        codexEnv.NIGHTGAUGE_CODEX_MODEL
      ).model;
    } else if (
      (adapter === "gemini" || adapter === "gemini-sdk") &&
      geminiEnv.NIGHTGAUGE_GEMINI_MODEL
    ) {
      geminiEnv.NIGHTGAUGE_GEMINI_MODEL = validateModelForAdapter(
        adapter,
        geminiEnv.NIGHTGAUGE_GEMINI_MODEL
      ).model;
    } else if (adapter === "copilot" && copilotEnv.NIGHTGAUGE_COPILOT_MODEL) {
      copilotEnv.NIGHTGAUGE_COPILOT_MODEL = validateModelForAdapter(
        "copilot",
        copilotEnv.NIGHTGAUGE_COPILOT_MODEL
      ).model;
    }
  } catch (validationError) {
    const detail =
      validationError instanceof AdapterError
        ? validationError.format()
        : validationError instanceof Error
          ? validationError.message
          : String(validationError);
    const error = new Error(`[stage:model-invalid] adapter=${adapter} reason=${detail}`);
    callbacks?.onStderr?.(`[skillRunner] Model preflight failed: ${detail}\n`);
    callbacks?.onError?.(error);
    callbacks?.onComplete?.({ success: false, exitCode: null, error });
    return {
      process: null as unknown as ChildProcess,
      stage,
      issueNumber,
      kill: () => {},
    };
  }

  // The model the adapter is ACTUALLY launched with (#340) — read from the env
  // vars after the preflight above rewrote them, which is the only point where
  // every adapter's final concrete id exists.
  //
  // It is not `modelDecision.model`. The codex branch computes
  // `heavyCodexOverride ?? modelDecision.model` and — unlike gemini and copilot
  // — never stamps the result back, so a Maximum-mode / supercharge run spawns
  // `NIGHTGAUGE_CODEX_MODEL=<override>` while `modelDecision.model` still holds
  // the tier translation. Provider preflight may also canonicalize an adapter
  // env after the decision is recorded. Reporting the final env value keeps
  // run history, cost and telemetry tied to the process that actually ran;
  // `scheduler.go` re-records the stage on this value.
  //
  // Claude takes `--model` directly and sets no adapter model env, so it is
  // the decision itself. Every adapter's value is exported to the child as
  // NIGHTGAUGE_DISPATCH_MODEL below (#2576).
  const launchedModel =
    (adapter === "codex"
      ? codexEnv.NIGHTGAUGE_CODEX_MODEL
      : adapter === "gemini" || adapter === "gemini-sdk"
        ? geminiEnv.NIGHTGAUGE_GEMINI_MODEL
        : adapter === "copilot"
          ? copilotEnv.NIGHTGAUGE_COPILOT_MODEL
          : adapter === "opencode"
            ? opencodeEnv.NIGHTGAUGE_MODEL
            : undefined) || modelDecision.model;

  // A budget probe (#1668) stops here, before anything this dispatch does
  // outside itself: the dispatch shape is all it wanted.
  if (dispatchGate?.mode === "probe") {
    return probeResult({
      request: { repo: targetRepo ?? "", stage, adapter, model: launchedModel ?? "" },
      zeroCostHint: !!launchedModel && isLocalExecution(adapter, launchedModel),
    });
  }

  // ── Worktree write containment: baseline (Issue #129) ─────────────────
  // Snapshot the dirty state of every configured workspace repo the stage does
  // NOT own, so the close handler can tell what the stage wrote from what the
  // operator already had. Started here rather than awaited (this function is
  // synchronous by contract — it returns a handle): the snapshot overlaps only
  // the CLI's own start-up, which does no file writing.
  //
  // This lives in `runStageSkillHeadless` and not in an orchestrator because
  // this is the single dispatch chokepoint — the Go scheduler reaches it via
  // `services/SkillRunner.ts` and the legacy `HeadlessOrchestrator` via
  // `_runSkillStageCore`. Enforcing in either orchestrator would leave the
  // other path uncontained.
  //
  // The `hasOutOfBoundsRepo` pre-filter is pure path math on purpose: when
  // there is demonstrably nowhere to escape TO — an uninitialized workspace, or
  // a single-repo one where the stage runs in the repo itself — no promise is
  // created, no git runs, and `onComplete` stays synchronous on the close tick
  // exactly as before. Only workspaces that actually have a boundary pay for
  // one. (A single-repo workspace still qualifies when the stage runs in a
  // worktree: the repo's main checkout is a distinct tree.)
  const containmentRepoPaths = workspaceRoot ? resolveContainmentRepoPaths() : [];
  const stageCwdResolved = workspaceRoot ? path.resolve(workspaceRoot) : "";
  const hasOutOfBoundsRepo = containmentRepoPaths.some(
    (repoPath) => path.resolve(repoPath) !== stageCwdResolved
  );
  const containmentBaseline: Promise<ContainmentBaseline> | null =
    workspaceRoot && hasOutOfBoundsRepo
      ? captureContainmentBaseline({
          stageCwd: workspaceRoot,
          repoPaths: containmentRepoPaths,
          runningWorktreePaths: resolveRunningWorktreePaths(),
          ...(issueNumber != null ? { issueNumber } : {}),
        })
      : null;
  // What the stage's own tool calls wrote or ran (#2656). Only a clean → dirty
  // sibling path this names is the stage's; the rest is a concurrent edit.
  const stageWriteRecord =
    containmentBaseline && workspaceRoot ? new StageWriteRecord(workspaceRoot) : undefined;

  // Composed as a named object rather than inline in the spawn call because the
  // run-identity reconcile below is a DELETION, and a spread cannot express one
  // (see #370 / ADR-017).
  const spawnEnv: NodeJS.ProcessEnv = {
    // The inherited base, without the credentials this adapter's harness does
    // not declare (#3406, ADR-023 Decision 7; Go: StageEnvWithhold). The maps
    // spread after it are Nightgauge's own choices and arrive whatever their name.
    ...stageInheritedEnv(adapter),
    // Export the resolved Go binary (NIGHTGAUGE_BIN + PATH prepend) so
    // skill subprocesses discover it under any adapter without a
    // VSCode-extension-specific glob (Issue #4029). Spread before the other
    // env maps; none of them set PATH/NIGHTGAUGE_BIN, so this wins over
    // the inherited process.env PATH.
    ...resolveBinaryDiscoveryEnv(),
    ...autoAcceptEnv, // Merge auto-accept config
    ...ptcEnv, // Merge PTC tool definitions (Issue #1066)
    ...geminiEnv, // Merge Gemini config env vars (Issue #1056)
    ...grokEnv,
    ...codexEnv, // Merge Codex model config env vars (Issue #1656)
    ...copilotEnv, // Merge Copilot model + auth env vars (Issue #1946)
    ...opencodeEnv, // OpenCode dispatch model (Issue #1657)
    ...perRepoTokenEnv, // Merge per-repo GitHub token (Issue #2487)
    // Always inject absolute CLAUDE_PLUGIN_ROOT so hook scripts resolve correctly
    // when the active repo (e.g. acme-platform) has no claude-plugins/.
    ...(computedPluginRoot ? { CLAUDE_PLUGIN_ROOT: computedPluginRoot } : {}),
    // Non-Claude adapters: run-stage.sh sets NIGHTGAUGE_ADAPTER and
    // NIGHTGAUGE_OUTPUT_FORMAT internally. Pass them here too so the
    // spawn env is consistent before exec replaces the process.
    ...(adapter !== "claude"
      ? {
          NIGHTGAUGE_ADAPTER: adapter,
          NIGHTGAUGE_OUTPUT_FORMAT: "json",
        }
      : {}),
    // Phase-level retry: pass SKIP_TO_PHASE so the skill can skip
    // completed phases and resume from the failed one (Issue #1187)
    ...(skipToPhase ? { SKIP_TO_PHASE: skipToPhase } : {}),
    // Repo identity assertion: pass expected repo so skills can verify CWD (Issue #1306)
    ...(targetRepo ? { NIGHTGAUGE_TARGET_REPO: targetRepo } : {}),
    // Absolute skill directory so agents resolve _includes/_shared without
    // CWD assumptions or filesystem scans in cross-repo worktrees (#196)
    ...(skillDir ? { NIGHTGAUGE_SKILL_DIR: skillDir } : {}),
    // The run identity this stage belongs to (#370 / ADR-017 step 0), at
    // parity with the Go adapters' NIGHTGAUGE_RUN_ID export. This spread sits
    // after `...process.env`, so when a runId is present it overrides any
    // inherited value rather than losing to it. Absent — not empty — for a
    // per-stage manual invocation, which has no run identity to name and must
    // not invent one; the delete below makes that absence real.
    ...(runId ? { NIGHTGAUGE_RUN_ID: runId } : {}),
    // The launched model and stage, at parity with the Go adapters' exports.
    // `nightgauge knowledge stamp --stage` builds its provenance actor from
    // NIGHTGAUGE_DISPATCH_MODEL and fails without it (#2576).
    ...(launchedModel ? { NIGHTGAUGE_DISPATCH_MODEL: launchedModel } : {}),
    // The run's knowledge base, at parity with the Go adapters (#2798).
    ...(knowledgeDir ? { [KNOWLEDGE_DIR_ENV_VAR]: knowledgeDir } : {}),
    NIGHTGAUGE_STAGE: stage,
  };

  // A dispatch with no run identity must leave the child with NONE, which takes
  // a deletion, not an omission (ADR-017). The extension spawns stages from a
  // process that may itself be running inside a nightgauge run — the recursive
  // dogfood case — so `...process.env` can carry the OUTER run's
  // NIGHTGAUGE_RUN_ID. Inheriting it books this dispatch's records under a run
  // it has nothing to do with: identity laundering, the class this ADR closes.
  // Mirrors composeStageEnv's reconcile on the Go side.
  if (!runId) {
    delete spawnEnv.NIGHTGAUGE_RUN_ID;
  }
  // A granted stored provider key (#3856), applied after the credential
  // withhold above and only for an adapter that authenticates with it. The
  // file is deleted whatever the outcome; the value is never logged.
  if (providerEnv?.file) {
    const keyEnv = consumeProviderEnvFile(providerEnv.file, adapter);
    Object.assign(spawnEnv, keyEnv);
    providerEnv.applied = Object.keys(keyEnv).length > 0;
  }
  // Same reconcile for the dispatch model: an outer run's model must not become
  // this child's provenance actor when no model was launched here (#2576).
  if (!launchedModel) {
    delete spawnEnv.NIGHTGAUGE_DISPATCH_MODEL;
  }
  // And for the knowledge base: never an outer run's (#2798).
  if (!knowledgeDir) {
    delete spawnEnv[KNOWLEDGE_DIR_ENV_VAR];
  }

  // The OpenCode stage's inherited overrides and foreign credentials go, and a
  // spread cannot remove them (Issue #1657).
  if (adapter === "opencode") {
    reconcileOpenCodeSpawnEnv(spawnEnv, opencodeEnv.NIGHTGAUGE_MODEL);
  }

  // The Nightgauge OpenCode plugin writes its events file (#1641), and with
  // it the compaction count (#1653), beside NIGHTGAUGE_OUTPUT_FILE and named
  // for NIGHTGAUGE_RUN_ID. An OpenCode dispatch with a run identity gets a
  // fresh directory of its own for it (#1668); any other dispatch passes no
  // output file, so no value inherited from an outer run can point it
  // elsewhere.
  delete spawnEnv.NIGHTGAUGE_OUTPUT_FILE;
  let openCodeEventsDir: string | undefined;
  if (adapter === "opencode" && runId) {
    try {
      const dir = path.join(
        pipelineStateDir(workspaceRoot),
        "opencode-events",
        `${stage}-${issueNumber ?? "no-issue"}-${Date.now()}-${process.pid}`
      );
      fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
      openCodeEventsDir = dir;
      spawnEnv.NIGHTGAUGE_OUTPUT_FILE = path.join(dir, "stage-output.log");
    } catch {
      // Telemetry: without the directory the stage runs uncounted.
    }
  }

  // The dispatch's model decision, reported ONCE and synchronously before the
  // spawn — so a stage killed early still has its model on record (#367).
  //
  // It fires HERE, not at resolution time, because the adapter branches above
  // mutate modelDecision after the fact: gemini, gemini-sdk and copilot
  // all overwrite `.model`, and some of them overwrite `.source` to
  // "config". Firing before those ran reported a decision the run did not make,
  // which is the same two-writer disagreement #1016 is about, merely narrowed
  // to four adapters. This is the first point where the values are final.
  callbacks?.onModelResolved?.(stage, modelDecision.model, adapter, modelDecision.source);

  // ── Non-USD stage budgets (#1668) ──────────────────────────────────────
  // The Go binary resolved the stage's turn, wall-clock and token ceilings
  // (#1652) over pipeline.resolveStageBudgets before this call
  // (runStageSkillHeadless); nothing here re-implements the defaults or the
  // zero-cost floor. A stage on a local model whose budgets did not resolve
  // has no binding bound, since no USD cap can stop a $0 model, so it is
  // refused before spawn.
  const stageBudgetOutcome = dispatchGate?.mode === "run" ? dispatchGate.outcome : undefined;
  const stageBudgetZeroCostHint = !!launchedModel && isLocalExecution(adapter, launchedModel);
  const resolvedStageBudget = stageBudgetOutcome?.ok ? stageBudgetOutcome.budgets : undefined;
  if (stageBudgetOutcome && !stageBudgetOutcome.ok) {
    if (stageBudgetZeroCostHint) {
      const error = new Error(
        stageBudgetUnresolvedMessage(stage, launchedModel ?? "", stageBudgetOutcome.error)
      );
      callbacks?.onStderr?.(`${error.message}\n`);
      callbacks?.onError?.(error);
      callbacks?.onComplete?.({ success: false, exitCode: null, error });
      return {
        process: null as unknown as ChildProcess,
        stage,
        issueNumber,
        kill: () => {},
      };
    }
    callbacks?.onStderr?.(
      `[stage-budget] warning: ${stage}'s stage budgets did not resolve ` +
        `(${stageBudgetOutcome.error}); it runs under its USD caps only (#1668)\n`
    );
  }
  // Only this dispatch's own budget may set the SDK's turn cap, never a value
  // inherited from an outer run's environment.
  delete spawnEnv.NIGHTGAUGE_STAGE_MAX_TURNS;
  if (resolvedStageBudget && resolvedStageBudget.maxTurns > 0) {
    // The adapter's native turn cap, where it has one.
    const budgetTurns = resolvedStageBudget.maxTurns;
    if (adapter === "claude") {
      const at = args.indexOf("--max-turns");
      if (at >= 0 && at + 1 < args.length) {
        const configured = Number(args[at + 1]);
        if (!(configured > 0) || budgetTurns < configured) args[at + 1] = String(budgetTurns);
      } else {
        args.push("--max-turns", String(budgetTurns));
      }
    } else {
      // Through the SDK stage CLI: OpenCode's `steps` cap and grok's
      // --max-turns; codex and gemini have no native cap, so the stream
      // count is their bound.
      spawnEnv.NIGHTGAUGE_STAGE_MAX_TURNS = String(budgetTurns);
    }
  }

  // Every adapter but Claude runs as `nightgauge-sdk stage`, which builds the
  // stage's prompt itself. Hand it the skill composed above, so the overlays,
  // a whole-file override and a platform-injected skill reach the stage, and
  // their tools are the ones granted (#2381). Only this dispatch's own render
  // may reach the child, never one inherited from an outer run.
  delete spawnEnv[STAGE_SKILL_RENDER_ENV];
  let stageSkillRenderFile: string | undefined;
  if (adapter !== "claude") {
    try {
      stageSkillRenderFile = writeStageSkillRender({
        stage,
        skill_path: skillSource,
        content: skillData.content,
        allowed_tools: headlessDeclaredTools,
      });
      spawnEnv[STAGE_SKILL_RENDER_ENV] = stageSkillRenderFile;
    } catch (err) {
      // Without the handoff the stage would prompt from the base SKILL.md and
      // be granted its tools: refuse rather than run another skill.
      const error = new Error(
        `could not hand ${stage}'s rendered skill to the SDK stage: ${
          err instanceof Error ? err.message : String(err)
        }`
      );
      callbacks?.onError?.(error);
      callbacks?.onComplete?.({ success: false, exitCode: null, error });
      return {
        process: null as unknown as ChildProcess,
        stage,
        issueNumber,
        kill: () => {},
      };
    }
  }

  const proc =
    adapter === "claude"
      ? spawnClaude(args, workspaceRoot, spawnEnv, callbacks?.onStderr)
      : spawn(cmd, args, {
          cwd: workspaceRoot,
          shell: false,
          stdio: ["pipe", "pipe", "pipe"], // Enable stdin pipe
          env: spawnEnv,
        });
  if (stageSkillRenderFile) {
    const renderFile = stageSkillRenderFile;
    proc.on("close", () => removeHandoffFile(renderFile));
    proc.on("error", () => removeHandoffFile(renderFile));
  }

  // Served-thinking attribution (#606): the ONE thinking signal the extension
  // has first-hand evidence of is the CLAUDE_CODE_DISABLE_THINKING interlock
  // (#76) present in the env the claude-family child was actually spawned
  // with. "off" then; undefined otherwise — no CLI flag turns thinking on and
  // no stream event reports it, so "on" is never fabricated.
  const dispatchedThinking: "off" | undefined =
    adapter === "claude" &&
    thinkingDisabledInEnv(
      typeof spawnEnv.CLAUDE_CODE_DISABLE_THINKING === "string"
        ? spawnEnv.CLAUDE_CODE_DISABLE_THINKING
        : undefined
    )
      ? "off"
      : undefined;

  // ADR-017 §7.2: surface the stage child's pid to whoever owns this stage's
  // `running` transition, synchronously and exactly once.
  if (proc.pid) {
    callbacks?.onStageChildSpawned?.(proc.pid);
  }

  if (adapter === "claude") {
    if (proc.stdin) {
      proc.stdin.write(prompt);
      proc.stdin.end(); // Signal EOF to start processing
    } else {
      const error = new Error("Failed to get stdin pipe for Claude CLI");
      callbacks?.onError?.(error);
    }
  }

  // Track descendant pids while the CLI is alive so that on exit (clean or
  // killed) we can reap orphaned test runners reparented to init. See #781:
  // a hung vitest survived its dead Claude parent for 53 minutes.
  const descendantTracker = new DescendantTracker();
  if (proc.pid) {
    descendantTracker.start(proc.pid);
  }

  const processKey = `${stage}-${issueNumber ?? "no-issue"}`;

  // Token accumulator for this skill run.
  // Issue #3228: pass (adapter, model) so getTotal() resolves cost via the
  // unified resolver chain (native -> table-computed -> unknown). Non-Claude
  // adapters never emit a native total_cost_usd, so without this they would
  // continue reporting $0 per stage.
  const tokenAccumulator = new TokenAccumulator(adapter, modelDecision.model);

  // Live in-stage token/cost estimator (#233), SEPARATE from tokenAccumulator.
  // Fed only by per-turn `assistant` message usage (incrementalUsage), which is
  // a growing-context snapshot — latest-wins for input/cache_read, summed for
  // output. NEVER fed into tokenAccumulator (that would over-count); the
  // terminal `result` envelope stays authoritative and reconciles at stage end.
  // See LiveStageEstimator's class doc for the full accumulation-semantics
  // rationale. onStageProgress is throttled to >=5s to bound IPC/platform load
  // (a single dogfood stage produced ~1,571 usage payloads).
  const liveEstimator = new LiveStageEstimator(adapter, modelDecision.model);
  const PROGRESS_EMIT_CADENCE_MS = 5000;
  // Seed one cadence in the past so the FIRST snapshot emits promptly rather
  // than waiting a full window (also makes fake-timer tests deterministic at t=0).
  let lastProgressEmitMs = -PROGRESS_EMIT_CADENCE_MS;
  // Live budget-enforcement cadence (#254), separate from the platform-telemetry
  // cadence above so enforcement responsiveness is tunable on its own. Feeds the
  // same live estimate into onCostSnapshot → BudgetEnforcer so wind-down → warn →
  // terminate fire mid-stage instead of all at once at stage end.
  const budgetEvalCadenceMs = getBudgetEvalCadenceMs(workspaceRoot);
  let lastBudgetEvalMs = -Math.max(budgetEvalCadenceMs, 1);

  // Served-model attribution (#91): the claude CLI can silently swap to a
  // fallback model on a safety refusal (model_refusal_fallback) and still
  // exit 0. Track the last model the stream reports so the result attributes
  // what actually served — never used to retry or re-route.
  // See docs/FAILURE_TAXONOMY.md § Model Refusal Fallback.
  let servedModel: string | undefined;
  let modelRefusalFallback: SkillRunResult["modelRefusalFallback"];
  const observeServedModel = (parsed: ReturnType<typeof parseStreamJsonLine>): void => {
    if (!parsed) return;
    if (parsed.modelRefusalFallback && !modelRefusalFallback) {
      modelRefusalFallback = parsed.modelRefusalFallback;
      callbacks?.onStderr?.(
        `[skillRunner] claude CLI model_refusal_fallback: ${parsed.modelRefusalFallback.originalModel} → ` +
          `${parsed.modelRefusalFallback.fallbackModel} (category ${parsed.modelRefusalFallback.category ?? "unknown"}); ` +
          `attributing the served model (#91)\n`
      );
    }
    if (parsed.model && parsed.model !== servedModel) {
      servedModel = parsed.model;
      // Point the computed-cost fallback at the serving model's pricing;
      // the native total_cost_usd path stays authoritative when present.
      tokenAccumulator.setModel(parsed.model);
      // Keep the live estimator's computed cost aligned to the served model too.
      liveEstimator.setModel(parsed.model);
    }
  };

  // Buffer for incomplete JSON lines
  let stdoutBuffer = "";
  let stderrBuffer = "";
  let stdoutRawTail = "";

  // Reads each message into the plugin gate (#2723). Its notice goes into
  // stderrBuffer because that is what classifies the failure.
  const observePluginGate = (parsed: ReturnType<typeof parseStreamJsonLine>): boolean => {
    const stop = pluginGate?.observe(parsed) ?? false;
    const notice = pluginGate?.takeNotice();
    if (notice) {
      stderrBuffer = appendTail(stderrBuffer, `${notice}\n`, OUTPUT_ERROR_TAIL_MAX_CHARS);
      callbacks?.onStderr?.(`${notice}\n`);
    }
    if (stop) {
      exitSignal = "SIGTERM";
      exitSignalSource = "gate-plugin-missing";
      stopClaudeForPluginGate(proc, callbacks?.onStderr);
    }
    return stop;
  };

  // Buffer for phase marker detection in streaming text content.
  // Phase markers are HTML comments emitted by skills in content_block_delta
  // text. They may span multiple deltas, so we buffer text and check on newlines.
  let phaseContentBuffer = "";

  // Deterministic phase inference (Issue #3760). Some stages — notably the
  // edit-heavy feature-dev — do not reliably emit `printf` phase markers, so the
  // tree shows no phase progress for them. This infers phases from the tool
  // calls the agent actually makes and feeds them through the SAME onPhaseStart
  // channel as real markers. It is a no-op for stages that self-report reliably.
  // Real markers always win via observeRealMarker(); inference only advances.
  const phaseInference = createPhaseInference(stage);
  let phaseStartEmitted = false;

  // Lifecycle trace (#180 / ADR 013): persist phase-marker transitions to the
  // per-run decision trace as the "sdk" producer. An explicit run_id threaded
  // from the orchestrator (#228) is authoritative; otherwise it resolves from
  // run-state.json. A manual single-stage invocation with neither gets a
  // silent (but now debug-logged) no-op recorder — a per-stage caller must
  // never invent a run id or one run's trace would split across files.
  // Fail-open by contract.
  // Fail-open: with an unusable root the trace is skipped rather than written
  // relative to the host's cwd or thrown from the layout helper (#2036).
  const traceRecorder = isUsableWorkspaceRoot(workspaceRoot)
    ? TraceRecorder.open({
        pipelineDir: pipelineStateDir(workspaceRoot),
        checkoutDir: checkoutDir(workspaceRoot),
        ...(targetRepo ? { repo: targetRepo } : {}),
        ...(issueNumber && issueNumber > 0 ? { issue: issueNumber } : {}),
        ...(runId ? { runId } : {}),
      })
    : undefined;

  // Session ID for conversation resumption (Issue #118)
  let capturedSessionId: string | undefined;
  // Track last rate limit event for error classification (Issue #2573)
  let lastRateLimitEvent: RateLimitEventData | undefined;
  // Wall-clock time the most recent rate_limit_event was observed (Issue #3425).
  // Used by the quota-exhausted fast-fail watchdog to bound idle-after-quota
  // independently of the full `stallKillMs` budget.
  let lastRateLimitEventAtMs: number | undefined;
  const startedAtMs = Date.now();
  let stallWarningShown = false;
  let stallPromptShown = false;
  let stallTicker: NodeJS.Timeout | null = null;
  let stageCompleted = false;
  // Stall event accumulator — flushed into SkillRunResult at stage completion (Issue #2652)
  const stallEvents: StallEvent[] = [];

  // Subprocess I/O capture for stall diagnostics (Issue #2871).
  // Accumulates stdout/stderr output capped at 50KB each to prevent memory bloat.
  // Written to the history directory when the process is killed for stall.
  const STALL_DIAG_BUFFER_MAX = 50 * 1024; // 50KB
  let diagStdoutBuffer = "";
  let diagStderrBuffer = "";

  // CI progress tracking for CI-aware stall detection (Issue #902)
  let lastCIProgressMs = 0;
  let ciProgressDetected = false;
  let lastCIStatus = "";

  const clearStallTicker = () => {
    if (stallTicker) {
      clearInterval(stallTicker);
      stallTicker = null;
    }
  };

  // Per-stage stall thresholds with escalating follow-up intervals (Issue #769)
  // Uses history-calibrated values when available (Issue #2654), falls back to
  // env/config/static otherwise.
  const stallThresholds = getStallThresholds(workspaceRoot);
  const staticStallThresholdSec = stallThresholds[stage] ?? 120; // fallback 2 min
  const stallKillMultiplier = getStallKillMultiplier(workspaceRoot, stage);

  // Check for pre-computed calibrated stall data (Issue #2654; Issue #3216
  // mode-aware bucketing). Thread the active performance mode so the
  // (stage, mode) bucket is consulted; size is reserved for future per-size
  // keying and is currently passed through but unused by the lookup.
  //
  // Issue #1657: the execution (adapter + launched model) is passed too, so a
  // stage on a local model server reads its own bucket and never the
  // flagship one, and gets LOCAL_PROVIDER_STALL_FLOOR.
  const localStallExecution = isLocalExecution(adapter, launchedModel);
  const calibratedData = workspaceRoot
    ? getCalibratedStallData(workspaceRoot, stage, getPerformanceMode(workspaceRoot), undefined, {
        adapter,
        model: launchedModel,
      })
    : undefined;

  let stallThresholdSec: number;
  let stallThresholdMs: number;
  let stallKillMs: number;
  let thresholdSource: string;

  if (calibratedData) {
    stallThresholdSec = calibratedData.warnSec;
    stallThresholdMs = stallThresholdSec * 1000;
    // #252: cold start (killSec 0) used to DISABLE the idle-kill entirely,
    // which left a wedged/silent session unkillable by any gate (every other
    // detector is cost/event-driven and never activates at $0). Floor it at a
    // conservative 30 minutes of TOTAL SILENCE instead — no healthy adapter
    // session goes 30 minutes without a single stdout/stderr byte (legitimate
    // quiet Bash spans are minutes, and calibrated thresholds replace the
    // floor as soon as history exists). An explicit stall_kill_multiplier=0 /
    // stall_idle_ms config remains a real operator opt-out below.
    stallKillMs =
      calibratedData.killSec > 0 ? calibratedData.killSec * 1000 : COLD_START_IDLE_KILL_FLOOR_MS;
    thresholdSource = calibratedData.source;
  } else {
    stallThresholdSec = staticStallThresholdSec;
    stallThresholdMs = stallThresholdSec * 1000;
    stallKillMs = stallKillMultiplier > 0 ? stallThresholdMs * stallKillMultiplier : 0;
    thresholdSource = "static";
  }

  // stall_idle_ms config override (Issue #3484): when set, replaces the
  // multiplier-derived stallKillMs with an absolute idle budget. Preserves
  // existing multiplier logic as-is when unset (returns undefined).
  const configuredStallIdleMs = getStallIdleMs(workspaceRoot);
  if (configuredStallIdleMs !== undefined) {
    stallKillMs = configuredStallIdleMs;
    logStageDiagnostic(
      `[skillRunner] stall_idle_ms override for ${stage}: ${stallKillMs / 1000}s (was ${
        calibratedData ? calibratedData.killSec : (stallThresholdMs * stallKillMultiplier) / 1000
      }s) (Issue #3484)`
    );
  }

  // A stage on a local model server: no threshold resolved above — static,
  // calibrated, config, env or stall_idle_ms — may undercut the local floor
  // (Issue #1657). A 27B model that takes 76 s to prefill and decodes at
  // ~8 tok/s is slow, not stalled. A disabled kill stays disabled; the Nx
  // runaway kill below still bounds a runaway local stage.
  if (localStallExecution) {
    const floored = applyLocalStallFloorMs({ warnMs: stallThresholdMs, killMs: stallKillMs });
    if (floored.warnMs !== stallThresholdMs || floored.killMs !== stallKillMs) {
      logStageDiagnostic(
        `[skillRunner] Local-model stall floor for ${stage} (${launchedModel}): warn ` +
          `${stallThresholdMs / 1000}s → ${floored.warnMs / 1000}s, kill ` +
          `${stallKillMs / 1000}s → ${floored.killMs / 1000}s (Issue #1657)`
      );
    }
    stallThresholdMs = floored.warnMs;
    stallThresholdSec = stallThresholdMs / 1000;
    stallKillMs = floored.killMs;
  }

  // Idle budget after ANY rate-limit signal before the quota fast-fail fires
  // (Issue #3702). Distinct from the aggressive 120s `status: "limited"` gate:
  // a soft `allowed_warning` (e.g. seven_day bucket) can precede the CLI hanging
  // on a later hard-limited request that never streams. The ticker caps this
  // below `stallKillMs` so a quota signal only makes a stage fail faster.
  const quotaSignalIdleMs = getQuotaSignalIdleMs(workspaceRoot);

  // Per-stage hard cap (Issue #2871, behaviour split in #3155): an absolute
  // ceiling on TOTAL elapsed time, fired independently of the idle-stall kill.
  // Before #3155 this value was folded into `stallKillMs`, which meant the
  // "stall kill" path could fire on a productive stage that simply ran long —
  // see issue #338 incident, where feature-validate was killed at 1201s while
  // still emitting tool_use chunks every few seconds. The two checks now live
  // in the ticker as separate gates: idle-stall via `stallKillMs`, absolute
  // ceiling via `hardCapMs`.
  const hardCapMs = getStageHardCapMs(stage, workspaceRoot);

  // Per-stage cost cap (Issue #3002, model-scaled in #3180, mode-scaled in
  // #3217): hard USD ceiling enforced both inside the stall ticker AND on
  // every streaming token-usage update. 0 = uncapped. Distinct from
  // BudgetEnforcer (which uses estimate-vs-actual with grace) — this cap is
  // a deterministic hard ceiling that fires the moment accumulated cost
  // crosses the threshold.
  //
  // Mode-aware multipliers compose multiplicatively:
  //   effectiveCap = baseCap × modelScale × modeMultiplier
  // - modelScale (#3180) widens the cap for heavier model/effort
  //   (e.g. opus:high = 5.0×). See `COST_CAP_MODEL_SCALE`.
  // - modeMultiplier (#3217) widens or narrows the cap based on the active
  //   performance mode (efficiency=0.5×, elevated=1.0×, maximum=2.0×).
  //   See `DEFAULT_COST_CAP_MODE_MULTIPLIER`.
  // At elevated mode (default), the multiplier is 1.0× — math is identical
  // to pre-#3217.
  // A pinned stage drops the preset multiplier: its model is already priced in
  // by the model scale, and the preset may be stale under Custom (#2527).
  const performanceModeForCostCap = costCapModeForStage(
    workspaceRoot,
    stage,
    getPerformanceMode(workspaceRoot)
  );
  const {
    baseCap: costCapBaseUsd,
    scale: costCapScale,
    modeMultiplier: costCapModeMultiplier,
    providerScale: costCapProviderScale,
    effectiveCap: costCapUsd,
  } = getEffectiveStageCostCap(
    stage,
    adapter === "claude" ? { model: modelDecision.model, effort: modelDecision.effort } : undefined,
    workspaceRoot,
    performanceModeForCostCap,
    adapter,
    // opencode's provider scale follows the model it launches (#1657).
    adapter === "opencode" ? launchedModel : undefined
  );
  let costCapExceeded = false;
  let costAtTerminationUsd = 0;
  if (costCapUsd > 0) {
    if (costCapScale !== 1.0 || costCapModeMultiplier !== 1.0 || costCapProviderScale !== 1.0) {
      logStageDiagnostic(
        `[skillRunner] Stage cost cap for ${stage}: $${costCapUsd.toFixed(2)} ` +
          `(base $${costCapBaseUsd.toFixed(2)} × ${costCapScale.toFixed(2)} for ` +
          `${modelDecision.model}/${modelDecision.effort ?? "default"} × ` +
          `${costCapModeMultiplier.toFixed(2)} for mode=${performanceModeForCostCap ?? "pinned"} × ` +
          `${costCapProviderScale.toFixed(2)} for provider=${adapter}) ` +
          `(Issue #3002, scaled #3180/#3217/#3229)`
      );
    } else {
      logStageDiagnostic(
        `[skillRunner] Stage cost cap for ${stage}: $${costCapUsd.toFixed(2)} ` +
          `(mode=${performanceModeForCostCap ?? "pinned"}, provider=${adapter}) (Issue #3002)`
      );
    }
  }

  // Runaway ceiling (Issue #3508): max($75, effectiveCap × runaway_ceiling_multiplier).
  // Demoted from kill to warn-only by Issue #3783 — progress-based detection takes over.
  // 0 when effectiveCap is 0 (uncapped stage).
  const runwayCeilingUsd = getRunwayCeilingUsd(costCapUsd, workspaceRoot);

  // Progress-based runaway detection (Issue #3783): replaces the dollar-ceiling kill.
  // Only activates after minCostToActivateUsd so short cheap stages are never false-killed.
  const progressRunawayConfig = getProgressRunawayConfig(
    workspaceRoot,
    stage,
    performanceModeForCostCap,
    autonomousMode
  );
  const progressMonitor = new ProgressMonitor(progressRunawayConfig);
  // No-progress window the elapsed hard-cap gate consults (Issue #3851).
  const progressRunawayWindowMs = progressRunawayConfig.noProgressWindowMs;
  // One-shot log when the elapsed hard-cap was reached but the progress gate
  // spared the stage (healthy long run).
  let hardCapProgressGateLogged = false;

  // Fail-open instrumentation for the runaway monitor (Issue #295). Every
  // tool_use event surfaced by the stream parser increments this counter,
  // regardless of whether its signature was novel. If a runaway kill is ever
  // about to fire while the ProgressMonitor recorded ZERO signals yet this
  // counter is > 0, the parser→monitor feed is disconnected (not the agent
  // stalled) and the kill is suppressed — a blind monitor must never shoot.
  let parsedToolEventCount = 0;
  let runawayFeedDisconnectWarned = false;
  // One-shot marker for the #128 activity gate log (see checkRunaway).
  let runawayActivityGateLogged = false;
  // One-shot marker for the #161 activity gate on the Nx escalation path.
  let nxActivityGateLogged = false;
  // One-shot marker for the #4332 background-work gate on the Nx escalation path.
  let nxBackgroundGateLogged = false;

  // Warn threshold (Issue #3508): historicalMedian × cost_warn_multiplier.
  // Populated by the caller (HeadlessOrchestrator) and passed in as a parameter.
  // Defaults to 0 (disabled) when no history exists.
  const resolvedWarnThresholdUsd = warnThresholdUsd ?? 0;
  let costWarnFired = false;

  if (runwayCeilingUsd > 0) {
    logStageDiagnostic(
      `[skillRunner] Runaway ceiling for ${stage}: $${runwayCeilingUsd.toFixed(2)} ` +
        `(effectiveCap $${costCapUsd.toFixed(2)} × multiplier, $75 floor) (Issue #3508)`
    );
  }
  if (resolvedWarnThresholdUsd > 0) {
    logStageDiagnostic(
      `[skillRunner] Cost warn threshold for ${stage}: $${resolvedWarnThresholdUsd.toFixed(2)} (Issue #3508)`
    );
  }

  // Per-stage time cap (Issue #3229): the time-based fallback for
  // adapters where token cost is structurally meaningless
  // (`provider_scale=0`, e.g. a local opencode endpoint). When the provider
  // scale fires the "switch to time-cap" sentinel we OR this value with
  // the existing `hardCapMs` ticker — whichever is smaller and `> 0`
  // wins, leaving the absolute hard-cap escape hatch intact.
  // In time-cap mode a configured cap applies, else a default one (#1657):
  // with the cost cap off, an unconfigured stage would otherwise have no
  // wall-clock bound.
  const stageTimeCapMs =
    costCapProviderScale === 0
      ? getTimeCapModeStageCapMs(stage, workspaceRoot)
      : getStageTimeCapMs(stage, workspaceRoot);
  const timeCapActive = costCapUsd === 0 && costCapProviderScale === 0 && stageTimeCapMs > 0;
  const effectiveHardCapMs = timeCapActive
    ? hardCapMs > 0
      ? Math.min(hardCapMs, stageTimeCapMs)
      : stageTimeCapMs
    : hardCapMs;
  if (timeCapActive) {
    logStageDiagnostic(
      `[skillRunner] Stage time cap for ${stage}: ${stageTimeCapMs / 1000}s ` +
        `(provider=${adapter}, provider_scale=0 → time-cap mode; ` +
        `effective hard-cap=${effectiveHardCapMs / 1000}s) (Issue #3229)`
    );
  }

  // Log threshold source at stage start for observability (Issue #2654)
  const killInfo =
    stallKillMs > 0
      ? calibratedData?.isColdStart
        ? `idle_kill=${stallKillMs / 1000}s(cold-start floor, #252)`
        : `idle_kill=${stallKillMs / 1000}s`
      : "idle_kill=disabled";
  const hardCapInfo = effectiveHardCapMs > 0 ? `, hard_cap=${effectiveHardCapMs / 1000}s` : "";
  logStageDiagnostic(
    `[skillRunner] Stall thresholds for ${stage}: warn=${stallThresholdSec}s (source: ${thresholdSource}), ${killInfo}${hardCapInfo}`
  );

  // Autonomous mode escalation config (Issue #2656)
  const autonomousStallCfg = autonomousMode ? getAutonomousStallConfig(workspaceRoot) : undefined;
  const escalationEnabled = autonomousMode && autonomousStallCfg?.escalationEnabled !== false;
  // Validated pause-timeout duration for the auto-abort timer below. A raw
  // `pauseTimeoutMs` read that is missing, zero, negative,
  // or NaN (e.g. from a misconfigured/mocked config) schedules a setTimeout
  // that fires immediately, compounding the teardown race (Issue #173). Fall
  // back to the documented default and surface the misconfiguration loudly
  // rather than silently producing a same-tick timer fire.
  const rawPauseTimeoutMs = autonomousStallCfg?.pauseTimeoutMs;
  const pauseTimeoutMs =
    typeof rawPauseTimeoutMs === "number" &&
    Number.isFinite(rawPauseTimeoutMs) &&
    rawPauseTimeoutMs > 0
      ? rawPauseTimeoutMs
      : DEFAULT_STALL_PAUSE_TIMEOUT_FALLBACK_MS;
  if (escalationEnabled && pauseTimeoutMs !== rawPauseTimeoutMs) {
    warnStageDiagnostic(
      `[skillRunner] Invalid autonomous stall pause_timeout (${String(rawPauseTimeoutMs)}) for ${stage}; ` +
        `falling back to ${DEFAULT_STALL_PAUSE_TIMEOUT_FALLBACK_MS / 1000}s.`
    );
  }
  // Extreme stall threshold: max_observed × 3 or stall_threshold × 10 (whichever is available)
  const extremeThresholdMs = escalationEnabled
    ? calibratedData && calibratedData.warnSec > 0 && !calibratedData.isColdStart
      ? calibratedData.warnSec * 3 * 1000 // max_observed-based: calibrated warn × 3
      : stallThresholdMs * 10 // fallback: static threshold × 10
    : 0;
  // Escalation levels mapped to multipliers of the stall threshold
  const ESCALATION_LEVELS: StallEscalationLevel[] = [
    "status_bar",
    "output_panel",
    "notification",
    "discord",
    "pause",
  ];
  // Track which escalation levels have been triggered
  let escalationIndex = 0; // 0 = status_bar already fires via normal stall warning
  let stallPauseActive = false;
  let stallPauseResolved = false;

  if (escalationEnabled) {
    logStageDiagnostic(
      `[skillRunner] Autonomous escalation enabled for ${stage}: ` +
        `extreme=${extremeThresholdMs / 1000}s, pause_timeout=${pauseTimeoutMs / 1000}s`
    );
  }

  let stallMultiplier = 1;
  let stallKilled = false;
  let stallKillDisabled = false; // Set true when user clicks "Keep Waiting" (Issue #2653)

  // Stage-exit diagnostic state (Issue #3605). Captured at signal-delivery
  // time so the post-exit completion handler can forward authoritative values
  // to the Go scheduler via pipeline.stageResult. Empty values flow through
  // omitempty at the IPC boundary so healthy runs stay terse.
  let exitSignal: string = "";
  let exitSignalSource: string = "";
  // Which ceiling terminated the stage, and what it was configured to (#161).
  // `exitSignalSource` names the closure that delivered the signal; several
  // distinct limits share each of those labels, so on its own it cannot answer
  // "which limit fired?" — the question #161's triage ran aground on. Captured
  // at signal-delivery time alongside exitSignal/exitSignalSource.
  let exitKillCeiling: KillCeiling | undefined;

  // The stage budget enforcer (#1668). See the resolution block before spawn.
  let stageBudgetStopReason: string | undefined;
  let stageBudgetTermination: Promise<StageTreeTermination> | undefined;
  const stopStageForBudget = (reason: string): void => {
    if (stageBudgetTermination || stageCompleted) return;
    stageBudgetStopReason = reason;
    exitSignal = "SIGTERM";
    exitSignalSource = "stage-budget";
    callbacks?.onStderr?.(`[stage-budget] ${reason}\n`);
    if (!proc.pid) return;
    stageBudgetTermination = terminateStageProcessTree(proc.pid, {
      graceMs: STAGE_BUDGET_KILL_GRACE_MS,
      isRootGone: () => proc.exitCode !== null || proc.signalCode !== null,
      signalRoot: (sig) => proc.kill(sig),
      log: (line) => callbacks?.onStderr?.(line),
    });
  };
  const stageBudgetEnforcer = new StageBudgetEnforcer({
    format: adapter === "claude" ? "claude" : "sdk",
    onBreach: (breach: StageBudgetBreach) => stopStageForBudget(stageBudgetErrorMessage(breach)),
    // pr-merge's wait after its PR reached the merge queue is the queue's CI
    // run, not the stage's work (#2770): the wall clock leaves out what the
    // stage's own `nightgauge pr merge --issue` recorded.
    ...(stage === "pr-merge" &&
    issueNumber &&
    issueNumber > 0 &&
    isUsableWorkspaceRoot(workspaceRoot)
      ? {
          excludedMs: (sinceMs: number) =>
            queueWaitExcludedMs(skillBinary(), workspaceRoot, issueNumber, sinceMs),
        }
      : {}),
  });
  stageBudgetEnforcer.start();
  const armStageBudget = (budgets: StageBudgets, logWarnings: boolean): void => {
    if (logWarnings) {
      for (const warning of budgets.warnings ?? []) {
        callbacks?.onStderr?.(`[stage-budget] ${stage}: ${warning}\n`);
      }
    }
    callbacks?.onStderr?.(
      `[skillRunner] Stage budget for ${stage}: turns=${budgets.maxTurns}, ` +
        `wall_clock=${budgets.maxWallClockMs}ms, tokens=${budgets.maxTokens}` +
        `${budgets.zeroCost ? " (zero-cost)" : ""} (#1668)\n`
    );
    stageBudgetEnforcer.arm(budgets);
  };
  if (resolvedStageBudget) {
    armStageBudget(resolvedStageBudget, true);
  }
  // Bash forensics are a bounded ring rather than a single slot (#156): the
  // record is the only evidence that outlives the stage, and one command deep
  // cannot distinguish "ran the suite, then a no-op tail" from "ran nothing".
  // `lastBashCommand` / `lastBashExit` are derived from its final entry at
  // build time, so those two fields keep their exact pre-#156 meaning.
  const recentBashRing = new RecentBashRing();
  // All-tools call log (Issue #144) — same bounded/correlated pattern as
  // recentBashRing but without the Bash-only filter, forwarded through
  // pipeline.stageResult so the Go-authoritative history record regains the
  // per-run tool-call visibility lost when the second TS writer was removed
  // (#143).
  const toolCallLog = new ToolCallLog();
  let stopHookErrored = false;
  // 4 KB stderr ring buffer (Issue #3605). Existing OUTPUT_ERROR_TAIL_MAX_CHARS
  // is 50 KB and serves the V3 record. The narrower 4 KB ring is purpose-built
  // for the daily exit-record stderr_tail field — kept in lock-step with the
  // Go-side stageExitRecordMaxStderrTailBytes constant.
  let exitStderrTail: string = "";

  // Nudge grace period (Issue #3484): deferred kill gives Claude one last chance
  // to resume output before SIGTERM fires. Hard-cap and quota-fast-fail paths
  // skip this grace period to avoid prolonging already-overbudget runs.
  const NUDGE_GRACE_MS = STALL_NUDGE_GRACE_MS;
  let nudgeAttempted = false;
  let nudgeAtMs: number | undefined;

  // Stall diagnostic enrichment (Issue #3484): track last tool result ID and
  // last phase name seen in the output stream for post-hoc diagnosis.
  let lastToolResultId: string | undefined;
  let lastPhaseName: string | undefined;

  // Activity heartbeat (Issue #338 → #3155): tracks the most recent stdout or
  // stderr chunk from the subprocess. The idle-stall kill compares this to
  // `stallKillMs` so a stage that's actively producing output (tool_use blocks,
  // assistant chunks, build progress) is not killed for simply running long.
  // Initialised to startedAtMs so the first idle window is measured from
  // process start, matching pre-split behaviour for genuinely silent stages.
  let lastChunkAtMs = startedAtMs;
  // Last stall tick that saw live work: a task, tool call or declared process (#2711).
  let lastLiveWorkAtMs = startedAtMs;

  // Connectivity-aware stall gating (Issue #3203). When ConnectivityStateBus
  // reports the network is offline, the subagent is almost certainly blocked
  // on Anthropic API or tool-call HTTP and emits no chunks. The idle-kill and
  // hard-cap gates would terminate it incorrectly. We suspend both gates while
  // offline; on reconnect we reset `lastChunkAtMs` (fresh idle budget) and
  // accumulate the offline duration so it does not count toward the hard-cap.
  let connectivityOfflineSinceMs: number | null = null;
  let connectivityAccumulatedOfflineMs = 0;

  // Cost warn closure (Issue #3508). Non-blocking — fires a single toast when
  // cost crosses warnThresholdUsd, then sets costWarnFired to prevent re-trigger.
  // Never kills the process. Safe to call from both the 30s stall ticker and
  // from streaming token-usage updates.
  const checkCostWarn = (): void => {
    if (resolvedWarnThresholdUsd <= 0 || costWarnFired || costCapExceeded || stallKilled) return;
    const costNow = tokenAccumulator.getTotal().costUsd;
    if (costNow <= 0 || costNow <= resolvedWarnThresholdUsd) return;
    costWarnFired = true;
    const msg =
      `[cost-warn] Issue #${issueNumber ?? "?"}: ${stage} is tracking above warn threshold ` +
      `($${costNow.toFixed(2)} > $${resolvedWarnThresholdUsd.toFixed(2)} warn threshold). Pipeline continues.\n`;
    callbacks?.onStderr?.(msg);
  };

  // Runaway-ceiling warn closure (Issue #3783 demotes from kill to warn-only).
  // Fires a single warning toast when cost crosses runwayCeilingUsd; never kills.
  // The progress-based kill path (checkRunaway below) is the primary enforcement.
  let runwayCeilingWarnFired = false;
  const checkRunawayCeilingWarn = (): void => {
    if (runwayCeilingUsd <= 0 || runwayCeilingWarnFired || costCapExceeded || stallKilled) return;
    const costNow = tokenAccumulator.getTotal().costUsd;
    if (costNow <= 0 || costNow <= runwayCeilingUsd) return;
    runwayCeilingWarnFired = true;
    callbacks?.onStderr?.(
      `[runaway-ceiling-warn] Stage ${stage}: cost $${costNow.toFixed(4)} crossed ` +
        `runaway ceiling $${runwayCeilingUsd.toFixed(2)} (warn-only — progress monitor ` +
        `is active). Pipeline continues. (Issue #3783)\n`
    );
  };

  // Progress-based kill closure (Issue #3783). Returns true when the stage
  // should be killed. Emits [runaway-progress-exceeded] — classified as
  // TerminalKindRunawayProgress by Go (stall-kill recovery path, 30m backoff).
  // costCapExceeded is set true for backward compat with the Go scheduler's
  // result evaluation (it checks costCapExceeded to classify terminal outcomes).
  // `forced` (Issue #3851): bypass the progress-window/churn gate inside
  // ProgressMonitor.check because the caller (the Nx-threshold escalation) has
  // ALREADY confirmed no productive progress over the window AND a high stall
  // multiple. Reuses the same kill machinery + [runaway-progress-exceeded]
  // marker so the Go scheduler classifies it identically (transient stall-kill
  // path, 30m backoff).
  //
  // A forced caller MUST supply its own ceiling and reason (#161). Previously
  // the forced path reported `result.reason` — which, precisely because the
  // monitor declined to kill, is a NON-kill sentence. Real records read
  // "Stage feature-validate terminated: cost $0.0000 below activation
  // threshold $0.5 ... ms since last progress: 0", naming a threshold that had
  // nothing to do with the kill and a progress clock the monitor never
  // computed. The caller knows what actually fired; make it say so.
  const checkRunaway = (forced?: { ceiling: KillCeiling; reason: string }): boolean => {
    if (costCapExceeded || stallKilled || stallKillDisabled) return false;
    const costNow = tokenAccumulator.getTotal().costUsd;
    const result = progressMonitor.check(costNow);

    if (result.shouldWarn && !costWarnFired) {
      callbacks?.onStderr?.(
        `[runaway-progress-warn] Stage ${stage}: ${result.reason} (Issue #3783)\n`
      );
    }

    // One-shot observability for the activity gate (Issue #128): the
    // productive window elapsed but the stage is still making novel tool
    // calls, so the kill was deferred. Logged once — this is the state a
    // healthy stage sits in for its whole terminal verification phase, and
    // the #128 incident is unreadable in retrospect without it.
    if (
      !forced &&
      !result.shouldKill &&
      !runawayActivityGateLogged &&
      result.msSinceLastProgress > progressRunawayWindowMs
    ) {
      runawayActivityGateLogged = true;
      callbacks?.onStderr?.(
        `[runaway-progress-activity-gate] Stage ${stage}: no productive progress for ` +
          `${Math.round(result.msSinceLastProgress / 1000)}s but tool activity ` +
          `${Math.round(result.msSinceLastActivity / 1000)}s ago — not killing a working ` +
          `stage. (Issue #128)\n`
      );
    }

    if (!forced && !result.shouldKill) return false;

    // Fail-open guard (Issue #295): a blind monitor must never shoot. The stage
    // parsed real tool events (`parsedToolEventCount > 0`) but the monitor
    // recorded ZERO signals — the parser→monitor feed is disconnected, the
    // agent is NOT stalled. Killing here would be a false kill (the same
    // class as the dogfood mid-stage SIGTERM run). Log the discrepancy
    // prominently and refuse to kill. Applies
    // to the forced (Nx-escalation) path too — the blindness is what matters,
    // not which path proposed the kill.
    if (isBlindMonitorKill(result.signalsSeen, parsedToolEventCount)) {
      if (!runawayFeedDisconnectWarned) {
        runawayFeedDisconnectWarned = true;
        callbacks?.onStderr?.(
          `[runaway-progress-feed-disconnect] Stage ${stage}: runaway kill SUPPRESSED (fail-open). ` +
            `Progress monitor recorded 0 signals but ${parsedToolEventCount} tool events were parsed ` +
            `from the stream — the parser→monitor feed is disconnected, the agent is NOT stalled. ` +
            `Refusing to kill a stage the monitor cannot see. (Issue #295)\n`
        );
      }
      return false;
    }

    costCapExceeded = true; // backward compat — scheduler checks this flag
    exitSignalSource = "runaway-progress";
    // The kill names the ceiling it tripped (#161). The forced caller's
    // ceiling wins because the monitor declined to kill on its own terms.
    const killCeiling = forced?.ceiling ?? result.ceiling;
    const killReasonText = forced?.reason ?? result.reason;
    exitKillCeiling = killCeiling;
    // Report the REAL burn (#296). `costNow` is the authoritative accumulator,
    // which mid-stage is usually empty (no terminal `result` envelope has
    // arrived), so on its own it under-reports the kill cost — the live
    // estimator holds the true in-stage spend from per-turn `assistant`
    // messages. Take whichever is higher so the kill log, `costAtTerminationUsd`,
    // and the cost booked at close (also the live estimate — see the close
    // handler) all report the same number. The progress DECISION above stays on
    // `costNow` so runaway detection semantics are unchanged.
    const reportedCostUsd = Math.max(costNow, liveEstimator.estimate().costUsd);
    costAtTerminationUsd = reportedCostUsd;
    const elapsed = Date.now() - startedAtMs;

    const killEvent: StallEvent = {
      timestamp: new Date().toISOString(),
      elapsed_ms: elapsed,
      threshold_ms: stallKillMs,
      action: "kill",
    };
    stallEvents.push(killEvent);
    callbacks?.onStallEvent?.(killEvent);
    callbacks?.onStderr?.(
      `[runaway-progress-exceeded] Stage ${stage} terminated: ${killReasonText}. ` +
        `Ceiling: ${killCeiling ? `${killCeiling.name}=${formatKillCeilingValue(killCeiling)}` : "(unattributed)"}. ` +
        `Cost $${reportedCostUsd.toFixed(4)}, signals seen: ${result.signalsSeen}, ` +
        `ms since last productive progress: ${progressMonitor.msSinceLastProductiveProgress}, ` +
        `ms since last tool activity: ${progressMonitor.msSinceLastActivity}. ` +
        `Treated as transient (stall-kill path). (Issue #3783, #161)\n`
    );

    clearStallTicker();
    proc.kill("SIGTERM");
    const killTimer = setTimeout(() => {
      try {
        proc.kill("SIGKILL");
      } catch {
        /* already dead */
      }
      if (proc.pid) {
        void killProcessTree(proc.pid, "SIGKILL", callbacks?.onStderr);
      }
    }, 5000);
    proc.on("exit", () => clearTimeout(killTimer));
    return true;
  };

  stallTicker = setInterval(() => {
    const elapsed = Date.now() - startedAtMs;
    const idleMs = Date.now() - lastChunkAtMs;
    // A stage waiting on a live gate is silent, not idle (#2711). The soft
    // kills measure from the last tick with live work, so the budget resumes
    // when the task ends, and the ceiling on that task bounds the exemption.
    // Evaluated once per tick so log-growth state (`liveCheckLogSizes`) is
    // shared consistently with the Nx escalation gate below (#4332).
    const backgroundWorkLive = progressMonitor.isBackgroundWorkLive();
    if (backgroundWorkLive) {
      lastLiveWorkAtMs = Date.now();
    }
    const softIdleMs = Math.min(idleMs, Date.now() - lastLiveWorkAtMs);

    // Connectivity-aware stall gating (Issue #3203). Suspend kill checks when
    // the network is offline; reset the idle window when connectivity returns.
    const connState = ConnectivityStateBus.state;
    const connectivityGate = evaluateConnectivityGate(
      { connectivityOfflineSinceMs, connectivityAccumulatedOfflineMs },
      { connState, nowMs: Date.now() }
    );
    connectivityOfflineSinceMs = connectivityGate.next.connectivityOfflineSinceMs;
    connectivityAccumulatedOfflineMs = connectivityGate.next.connectivityAccumulatedOfflineMs;
    if (connectivityGate.action === "pause") {
      const pauseEvent: StallEvent = {
        timestamp: new Date().toISOString(),
        elapsed_ms: elapsed,
        threshold_ms: effectiveHardCapMs > 0 ? effectiveHardCapMs : stallKillMs,
        action: "connectivity_paused",
      };
      stallEvents.push(pauseEvent);
      callbacks?.onStallEvent?.(pauseEvent);
      callbacks?.onStderr?.(
        `[skillRunner] Connectivity offline — stall-kill suspended for ${stage}.\n`
      );
    }
    if (connectivityGate.action === "resume") {
      if (connectivityGate.resetIdleWindow) {
        lastChunkAtMs = Date.now();
      }
      applyConnectivityResume(
        progressMonitor,
        backgroundTaskIds,
        connectivityGate.offlineDurationMs ?? 0
      );
      const resumeEvent: StallEvent = {
        timestamp: new Date().toISOString(),
        elapsed_ms: Date.now() - startedAtMs,
        threshold_ms: effectiveHardCapMs > 0 ? effectiveHardCapMs : stallKillMs,
        action: "connectivity_resumed",
      };
      stallEvents.push(resumeEvent);
      callbacks?.onStallEvent?.(resumeEvent);
      callbacks?.onStderr?.(
        `[skillRunner] Connectivity restored — resuming stall checks ` +
          `(was offline for ${formatElapsed(connectivityGate.offlineDurationMs ?? 0)}).\n`
      );
    }
    // Suspend every kill / warn / cost-cap check while offline, and on the
    // resume tick itself: `idleMs` above predates the idle-window reset and
    // would still carry the stale offline value (#3203 / #3247).
    if (connectivityGate.suspendChecks) {
      return;
    }

    // Effective elapsed time excludes offline outages so the hard-cap and
    // escalation thresholds reflect productive runtime, not wall-clock that
    // included a network outage. Raw `elapsed` is still used in event
    // payloads and log strings so observability matches wall-clock.
    const effectiveElapsed = elapsed - connectivityAccumulatedOfflineMs;

    // Cost polling fallback. Push-based check fires on every token-usage
    // update (see `tokenAccumulator.add` sites below); this ticker call
    // catches the rare path where a process burns cost without emitting
    // parseable stream-json usage chunks.
    // Issue #3783: checkCostWarn (historical median warn), then
    // checkRunawayCeilingWarn (ceiling warn-only), then checkRunaway (progress kill).
    checkCostWarn();
    checkRunawayCeilingWarn();
    if (checkRunaway()) {
      return;
    }

    // ── Quota-exhausted fast-fail (Issue #3425, follow-up to #3386) ──────
    // PR #3405 closed #3386 by relabeling the kill marker when the LAST
    // observed `rate_limit_event` indicated quota exhaustion. It did NOT
    // shorten the time-to-kill: the stall ticker still waited for the full
    // `stallKillMs` (80 minutes for feature-dev), burning $13–$23 per
    // attempt. The acceptance criteria explicitly required "escalate idle
    // thresholds when a hard-quota signal is present" / "fast-fail" — that
    // half was missed.
    //
    // This gate restores the missing behaviour: when a recent
    // `rate_limit_event` carries a quota-exhausted indicator AND the
    // subprocess has been idle for ≥ QUOTA_EXHAUSTED_FAST_FAIL_IDLE_MS
    // (default 120s), kill immediately. Idle is measured from the latest
    // of `lastChunkAtMs` and `lastRateLimitEventAtMs` — the latter handles
    // the case where the rate_limit_event itself was the last emitted
    // chunk (so `lastChunkAtMs` would otherwise reset the budget).
    //
    // Issue #3448: the trigger previously also OR'd in
    // `overageStatus === "rejected" && overageDisabledReason ===
    // "out_of_credits"` even when `status === "allowed"`. That branch was
    // a false-positive: Anthropic emits exactly that payload as the
    // steady-state on plans without overage enabled — `status: "allowed"`
    // means the current request IS served, and `overageStatus: "rejected"`
    // only means "we would not bill overage if you exceeded base." Killing
    // on that signal terminated dozens of healthy pipelines (#371, #381,
    // #889, #893, #894, #3375, ...). Only `status === "limited"` reliably
    // indicates the base bucket is actually exhausted.
    const quotaExhaustedSignalActive =
      !!lastRateLimitEvent && lastRateLimitEvent.status === "limited";
    const idleSinceQuotaSignalMs =
      lastRateLimitEventAtMs !== undefined
        ? Math.min(idleMs, Date.now() - lastRateLimitEventAtMs)
        : Number.POSITIVE_INFINITY;
    const softIdleSinceQuotaSignalMs = Math.min(softIdleMs, idleSinceQuotaSignalMs);

    // Soft-quota-signal idle fast-fail (Issue #3702). The aggressive gate above
    // only fires on `status: "limited"` — but a soft `allowed_warning` (e.g. the
    // seven_day bucket) can precede the CLI hanging on a LATER hard-limited
    // request that never streams. #977 idled 81 minutes after exactly this and
    // burned the full 80-min idle budget (~$18) because no `limited` event ever
    // arrived. We don't kill on the warning itself — a healthy stage keeps
    // streaming and resets the idle clock — but prolonged silence after a
    // quota-PRESSURE signal is a reliable quota-block tell. The budget is capped
    // below `stallKillMs` so a quota signal can only make a stage fail faster,
    // never slower. The kill is booked as a stall (below): silence after a
    // warning is a guess, and only a hard signal may stop the fleet (#2711).
    //
    // Issue #3825: only a DEGRADED status (`allowed_warning` or `limited`) arms
    // this gate — NOT a plain `status: "allowed"`. The CLI emits `allowed`
    // events as steady-state telemetry on nearly every run, so keying on "any
    // event seen" mis-routed ordinary idle stalls into the quota-exhausted path
    // and set a GLOBAL cooldown derived from the bucket's NORMAL reset (#3804's
    // feature-validate idled 15m during self-assessment after a healthy
    // `allowed` five_hour event and halted ALL autonomous dispatch for ~1h38m).
    // A stall after a healthy `allowed` now falls through to the normal
    // stall-kill path: transient backoff, no lifetime-cap penalty, no cooldown.
    const degradedQuotaSignalSeen =
      !!lastRateLimitEvent && isQuotaPressureSignal(lastRateLimitEvent.status);
    const quotaSignalIdleBudgetMs =
      stallKillMs > 0 ? Math.min(stallKillMs, quotaSignalIdleMs) : quotaSignalIdleMs;
    const quotaFastFailThresholdMs = quotaExhaustedSignalActive
      ? QUOTA_EXHAUSTED_FAST_FAIL_IDLE_MS
      : quotaSignalIdleBudgetMs;
    const quotaFastFailReached =
      !stallKilled &&
      !stallKillDisabled &&
      shouldQuotaFastFail({
        quotaExhaustedSignalActive,
        anyQuotaSignalSeen: degradedQuotaSignalSeen,
        idleSinceQuotaSignalMs,
        softIdleSinceQuotaSignalMs,
        exhaustedFastFailIdleMs: QUOTA_EXHAUSTED_FAST_FAIL_IDLE_MS,
        quotaSignalIdleBudgetMs,
      });

    // ── Autonomous escalation path (Issue #2656) ────────────────────────
    // In autonomous mode with escalation enabled, replace the silent kill
    // with a 5-level escalation sequence that ends with a pause dialog.
    //
    // EXEMPTION (Issue #3425): when the quota-exhausted fast-fail gate has
    // fired, skip the multi-level escalation entirely and fall through to
    // the kill path. Walking the operator through 4 stall warnings + a
    // pause dialog is exactly the friction we're trying to eliminate when
    // the upstream API quota is the diagnosed cause — there is nothing for
    // the operator to do besides wait for the bucket to reset.
    if (
      escalationEnabled &&
      !stallPauseActive &&
      !stallPauseResolved &&
      !stallKilled &&
      !stallKillDisabled &&
      !quotaFastFailReached
    ) {
      // Determine which escalation level we should be at based on elapsed time.
      // Levels are spaced at multipliers of stall threshold:
      //   1× = status_bar, 2× = output_panel, 3× = notification, 4× = discord
      //   extreme threshold = pause
      if (effectiveElapsed >= extremeThresholdMs && escalationIndex < ESCALATION_LEVELS.length) {
        // Jump to pause level (last level)
        escalationIndex = ESCALATION_LEVELS.length - 1;
        const pauseLevel = ESCALATION_LEVELS[escalationIndex];
        const pauseEvent: StallEvent = {
          timestamp: new Date().toISOString(),
          elapsed_ms: elapsed,
          threshold_ms: extremeThresholdMs,
          action: "escalation_pause",
        };
        stallEvents.push(pauseEvent);
        callbacks?.onStallEvent?.(pauseEvent);
        callbacks?.onStallEscalation?.(pauseLevel, pauseEvent);
        callbacks?.onStderr?.(
          `[skillRunner] Autonomous stall escalation: PAUSE triggered for ${stage} ` +
            `after ${formatElapsed(elapsed)} (extreme threshold: ${formatElapsed(extremeThresholdMs)}).\n`
        );

        // If pause callback is available, enter pause state
        if (callbacks?.onStallPause) {
          stallPauseActive = true;
          clearStallTicker(); // Stop checking while paused

          const pausePayload: PauseForStallPayload = {
            reason: "stall_extreme",
            issue_number: issueNumber ?? 0,
            stage,
            elapsed_ms: elapsed,
            threshold_ms: extremeThresholdMs,
            timeout_ms: pauseTimeoutMs,
          };

          // Auto-abort timer
          const autoAbortTimer = setTimeout(() => {
            if (stallPauseActive && !stallPauseResolved) {
              stallPauseResolved = true;
              stallPauseActive = false;
              stallKilled = true;
              const autoAbortEvent: StallEvent = {
                timestamp: new Date().toISOString(),
                elapsed_ms: Date.now() - startedAtMs,
                threshold_ms: extremeThresholdMs,
                action: "auto_abort",
              };
              stallEvents.push(autoAbortEvent);
              callbacks?.onStallEvent?.(autoAbortEvent);
              callbacks?.onStderr?.(
                `[skillRunner] Auto-abort: no user response within ${formatElapsed(pauseTimeoutMs)}. Killing process.\n`
              );
              proc.kill("SIGTERM");
              setTimeout(() => {
                try {
                  proc.kill("SIGKILL");
                } catch {
                  /* already dead */
                }
                if (proc.pid) {
                  void killProcessTree(proc.pid, "SIGKILL", callbacks?.onStderr);
                }
              }, 5000);
            }
          }, pauseTimeoutMs);

          // Ask user for resolution (non-blocking — the interval is already cleared)
          void callbacks
            .onStallPause(pausePayload)
            .then((resolution) => {
              clearTimeout(autoAbortTimer);
              if (stallPauseResolved) return; // auto-abort already fired
              stallPauseResolved = true;
              stallPauseActive = false;

              if (resolution === "resume") {
                const resumeEvent: StallEvent = {
                  timestamp: new Date().toISOString(),
                  elapsed_ms: Date.now() - startedAtMs,
                  threshold_ms: extremeThresholdMs,
                  action: "resume",
                };
                stallEvents.push(resumeEvent);
                callbacks?.onStallEvent?.(resumeEvent);
                callbacks?.onStderr?.(
                  `[skillRunner] User chose Resume — continuing stage execution.\n`
                );
                stallKillDisabled = true; // Don't kill after resume
              } else {
                stallKilled = true;
                const abortEvent: StallEvent = {
                  timestamp: new Date().toISOString(),
                  elapsed_ms: Date.now() - startedAtMs,
                  threshold_ms: extremeThresholdMs,
                  action: "abort",
                };
                stallEvents.push(abortEvent);
                callbacks?.onStallEvent?.(abortEvent);
                callbacks?.onStderr?.(`[skillRunner] User chose Abort — killing process.\n`);
                proc.kill("SIGTERM");
                setTimeout(() => {
                  try {
                    proc.kill("SIGKILL");
                  } catch {
                    /* already dead */
                  }
                  if (proc.pid) {
                    void killProcessTree(proc.pid, "SIGKILL", callbacks?.onStderr);
                  }
                }, 5000);
              }
            })
            .catch(() => {
              // Pause callback failed — fall back to kill
              clearTimeout(autoAbortTimer);
              if (!stallPauseResolved) {
                stallPauseResolved = true;
                stallPauseActive = false;
                stallKilled = true;
                proc.kill("SIGTERM");
              }
            });

          return;
        }
        // No pause callback — fall through to normal kill below
      } else {
        // Check intermediate escalation levels (spaced at threshold multipliers)
        const levelMultipliers = [1, 2, 3, 4]; // status_bar=1×, output_panel=2×, notification=3×, discord=4×
        for (let i = escalationIndex; i < levelMultipliers.length; i++) {
          const levelThresholdMs = stallThresholdMs * levelMultipliers[i];
          if (effectiveElapsed >= levelThresholdMs && escalationIndex <= i) {
            escalationIndex = i + 1;
            const level = ESCALATION_LEVELS[i];
            const escalationEvent: StallEvent = {
              timestamp: new Date().toISOString(),
              elapsed_ms: elapsed,
              threshold_ms: levelThresholdMs,
              action: "warn",
            };
            // Don't push duplicate stall events for status_bar (already handled below)
            if (i > 0) {
              stallEvents.push(escalationEvent);
              callbacks?.onStallEvent?.(escalationEvent);
            }
            callbacks?.onStallEscalation?.(level, escalationEvent);
            callbacks?.onStderr?.(
              `[skillRunner] Autonomous escalation: ${level} (${i + 1}× threshold) for ${stage} ` +
                `after ${formatElapsed(elapsed)}.\n`
            );
          }
        }
        return; // Don't execute normal kill logic while escalation is active
      }
    }

    // ── Normal stall kill path (interactive mode or escalation disabled) ─
    // True stall auto-kill: forcibly terminate after `stallKillMs` of IDLE
    // time — i.e. no stdout/stderr from the subprocess for that duration.
    // Issue #338 incident (#3155): the previous check used `elapsed` (total
    // runtime since start), which killed productive long stages that were
    // still emitting tool_use blocks every few seconds. Idle-time semantics
    // match what "stall" actually means and stop punishing slow but
    // progressing work. The absolute ceiling is enforced separately below
    // via `stage_hard_caps`.
    //
    // The pr-create-specific early "heartbeat" kill (Issue #2871) was
    // removed in #2973 because tool_use silences during `gh pr create`
    // could legitimately reach 60–120s. Idle thresholds are still tuned
    // higher than that (default feature-validate is 1200s = 20 min idle),
    // so those legitimate Bash silences continue to be tolerated.
    const noProductiveProgress =
      progressMonitor.msSinceLastProductiveProgress > progressRunawayWindowMs;
    const stallDecision = evaluateStallKill({
      idleMs: softIdleMs,
      stallKillMs,
      elapsedMs: effectiveElapsed,
      hardCapMs: effectiveHardCapMs,
      timeCapActive,
      noProductiveProgress,
      quotaFastFailReached,
      stallKilled,
      stallKillDisabled,
      nudgeAttempted,
      nudgeAtMs,
      nowMs: Date.now(),
      nudgeGraceMs: NUDGE_GRACE_MS,
    });
    const { hardCapElapsedReached, hardCapReached } = stallDecision;
    nudgeAttempted = stallDecision.nudgeAttempted;
    nudgeAtMs = stallDecision.nudgeAtMs;

    if (hardCapElapsedReached && !hardCapReached && !hardCapProgressGateLogged) {
      hardCapProgressGateLogged = true;
      callbacks?.onStderr?.(
        `[hard-cap-progress-gate] Stage ${stage} reached the ${formatElapsed(effectiveHardCapMs)} ` +
          `elapsed hard-cap but is still making productive progress ` +
          `(${progressMonitor.getProductiveProgressDelta()} productive signals; ` +
          `${Math.round(progressMonitor.msSinceLastProductiveProgress / 1000)}s since last). ` +
          `Not killing — healthy long run. (Issue #3851)\n`
      );
    }

    if (stallDecision.emitNudge) {
      const nudgeMsg = `[stall-nudge] Stage ${stage} idle for ${formatElapsed(softIdleMs)}. Waiting ${NUDGE_GRACE_MS / 1000}s before kill.\n`;
      stderrBuffer = appendTail(stderrBuffer, nudgeMsg, OUTPUT_ERROR_TAIL_MAX_CHARS);
      callbacks?.onStderr?.(nudgeMsg);
    }

    const shouldKill = stallDecision.kill;

    if (shouldKill) {
      stallKilled = true;
      // Issue #3386: distinguish a true stall (the agent is genuinely
      // wedged) from a quota-exhausted silence (the agent's next API turn
      // is silently waiting for the Anthropic 5-hour bucket to reset
      // because overage is rejected with `out_of_credits`). The two look
      // identical to the idle watchdog — zero stdout chunks for N minutes —
      // but they need very different retry policies. Penalizing an issue's
      // lifetime failure cap for an upstream API quota wall is wrong (every
      // issue eventually trips it the same way) and the default exponential
      // backoff re-fires under the same conditions and burns more tokens.
      //
      // Detection: only `status === "limited"` reliably indicates the
      // base bucket is exhausted — see the matching commentary on the
      // fast-fail gate above. Issue #3448 removed the overage-only branch
      // that previously fired on every healthy `status: "allowed"`
      // payload, mis-routing dozens of healthy idle-stalls as quota
      // failures. The Go classifier sees `[rate-limit-quota-exhausted]`
      // only when the bucket truly IS limited.
      // Issue #2711: the soft gate fired on a warning, and no request was
      // rejected, so it is booked as a stall: backoff, no lifetime-cap charge,
      // no global cooldown. Only the marker below reaches that cooldown.
      const quotaExhausted = !hardCapReached && quotaFastFailReached && quotaExhaustedSignalActive;
      // Issue #3425/#3702: when a fast-fail gate fires, the marker's reported
      // idle window is the gate's threshold (120s for `limited`, the capped
      // quota-signal budget otherwise), not the full `stallKillMs` (which would
      // say 80m even when we killed far sooner). Use whichever idle measurement
      // actually triggered the kill.
      const reportedIdleMs = quotaFastFailReached
        ? Math.max(
            quotaFastFailThresholdMs,
            quotaExhaustedSignalActive ? idleSinceQuotaSignalMs : softIdleSinceQuotaSignalMs
          )
        : stallKillMs;
      const killReason = hardCapReached
        ? timeCapActive
          ? `exceeded stage_time_cap (${formatElapsed(effectiveHardCapMs)} total runtime)`
          : `exceeded stage_hard_cap (${formatElapsed(effectiveHardCapMs)} total runtime)`
        : quotaExhausted
          ? `[rate-limit-quota-exhausted] idle ${formatElapsed(reportedIdleMs)} after rate_limit_event (status=${lastRateLimitEvent?.status ?? "unknown"}; ${lastRateLimitEvent?.rateLimitType ?? "unknown"} bucket; resetsAt=${lastRateLimitEvent?.resetsAt ?? "unknown"})`
          : quotaFastFailReached
            ? `[stall-killed] idle ${formatElapsed(reportedIdleMs)} after rate_limit_event (status=${lastRateLimitEvent?.status ?? "unknown"}; ${lastRateLimitEvent?.rateLimitType ?? "unknown"} bucket; resetsAt=${lastRateLimitEvent?.resetsAt ?? "unknown"})`
            : `exceeded stall idle threshold (${formatElapsed(stallKillMs)} without output)`;
      // Name the ceiling and its resolved value (#161). `signalSource` alone
      // is ambiguous — `hard-cap` covers both `stage_hard_caps` and the
      // zero-cost-adapter `stage_time_caps` fallback, which resolve from
      // different config keys. Computed here so the on-disk diagnostic below
      // and the exit record forwarded to Go carry the same attribution.
      const killCeiling: KillCeiling = hardCapReached
        ? timeCapActive
          ? {
              name: "stage-time-cap",
              limit: msLimit(effectiveHardCapMs),
              derivation:
                `min(pipeline.stage_hard_caps.${stage}=${msLimit(hardCapMs)}, ` +
                `pipeline.stage_time_caps.${stage}=${msLimit(stageTimeCapMs)}) — ` +
                `adapter=${adapter} has provider_scale=0`,
            }
          : {
              name: "stage-hard-cap",
              limit: msLimit(effectiveHardCapMs),
              derivation: `pipeline.stage_hard_caps.${stage} (total runtime, progress-gated)`,
            }
        : quotaFastFailReached
          ? {
              name: "quota-fast-fail-idle",
              limit: msLimit(quotaFastFailThresholdMs),
              derivation: quotaExhaustedSignalActive
                ? `QUOTA_EXHAUSTED_FAST_FAIL_IDLE_MS after a rate_limit_event with status=limited`
                : `min(stallKillMs, quota_signal_idle_ms) after a degraded rate_limit_event`,
            }
          : {
              name: "stall-idle",
              limit: msLimit(stallKillMs),
              derivation: `idle-kill threshold (source: ${thresholdSource}) — no output or live work within its ceiling`,
            };
      const killEvent: StallEvent = {
        timestamp: new Date().toISOString(),
        elapsed_ms: elapsed,
        threshold_ms: hardCapReached
          ? effectiveHardCapMs
          : quotaFastFailReached
            ? quotaFastFailThresholdMs
            : stallKillMs,
        action: "kill",
      };
      stallEvents.push(killEvent);
      callbacks?.onStallEvent?.(killEvent);
      // The kill marker MUST reach `stderrBuffer` so it ends up in
      // `result.error.message` via `inferProcessError`. Pre-fix, the
      // synthetic onStderr call below only flowed to the UI logger and
      // diagnostic log file; `stderrBuffer` is fed exclusively by
      // `proc.stderr.on('data')` (line 3272). Subprocess stderr is empty
      // for an idle stall (the agent never wrote anything), so
      // `inferProcessError` returned undefined and CPM fell back to the
      // generic `Pipeline failed at <stage>` Error. The result: the
      // `[rate-limit-quota-exhausted]` marker (#3386), `[stall-killed]`
      // marker, and any other diagnostic context the autonomous Go
      // scheduler classifies on were all lost between TS and Go (#3406).
      // A cap kill is not an idle kill: report raw output silence, not the
      // live-work clock that would show ~0 during background work (#2737).
      const reportedOutputIdleMs = killReportIdleMs(killCeiling.name, idleMs, softIdleMs);
      const killMarker =
        `[skillRunner] Stage ${killReason} — ` +
        `forcibly terminating process after ${formatElapsed(elapsed)} ` +
        `(idle for ${formatElapsed(reportedOutputIdleMs)}).\n`;
      stderrBuffer = appendTail(stderrBuffer, killMarker, OUTPUT_ERROR_TAIL_MAX_CHARS);
      callbacks?.onStderr?.(killMarker);

      // Write diagnostic log (Issue #2871). #3204 added the canonical-workspace
      // mirror so concurrent-mode worktrees don't bury the diagnostic in a
      // directory that gets cleaned up before AutoRetroService runs.
      if (workspaceRoot && issueNumber != null) {
        const diagContent = [
          `=== Stall Kill Diagnostic Log ===`,
          `timestamp: ${new Date().toISOString()}`,
          `stage: ${stage}`,
          `issue: ${issueNumber}`,
          `elapsed: ${formatElapsed(elapsed)}`,
          `idle: ${formatElapsed(reportedOutputIdleMs)}`,
          `kill_reason: ${killReason}`,
          `kill_path: ${
            hardCapReached
              ? timeCapActive
                ? "time_cap"
                : "hard_cap"
              : quotaFastFailReached
                ? "quota_fast_fail"
                : "idle"
          }`,
          `stall_kill_ms: ${stallKillMs}`,
          `last_tool_result_id: ${lastToolResultId ?? "(none)"}`,
          `last_phase: ${lastPhaseName ?? "(unknown)"}`,
          `quota_fast_fail_idle_ms: ${quotaFastFailReached ? quotaFastFailThresholdMs : 0}`,
          `idle_since_quota_signal_ms: ${
            lastRateLimitEventAtMs !== undefined ? Date.now() - lastRateLimitEventAtMs : 0
          }`,
          `hard_cap_ms: ${hardCapMs}`,
          `stage_time_cap_ms: ${stageTimeCapMs}`,
          `effective_hard_cap_ms: ${effectiveHardCapMs}`,
          // #161: the diagnostic must name the ceiling, not leave it to be
          // re-derived from the resolver chain.
          `kill_ceiling: ${killCeiling.name}`,
          `kill_ceiling_value: ${formatKillCeilingValue(killCeiling)}`,
          ``,
          `=== STDOUT ===`,
          diagStdoutBuffer || "(empty)",
          ``,
          `=== STDERR ===`,
          diagStderrBuffer || "(empty)",
        ].join("\n");
        writeDiagnosticWithMirror(
          workspaceRoot,
          issueNumber,
          `${stage}-stalled.log`,
          diagContent,
          callbacks?.onStderr
        );
      }

      clearStallTicker();
      proc.kill("SIGTERM");
      // Stage-exit diagnostic capture (Issue #3605): record which kill path
      // delivered the signal so retros can answer "who killed it?" without
      // grepping logs. Idempotent — only the first delivery wins.
      if (exitSignal === "") {
        exitSignal = "SIGTERM";
        exitSignalSource = hardCapReached
          ? "hard-cap"
          : quotaFastFailReached
            ? "quota-fast-fail"
            : "stall-kill";
        exitKillCeiling = killCeiling;
      }
      // SIGKILL fallback after 5 seconds — also reap orphaned children
      // (vitest, jest, build commands) so a hung subprocess can't survive
      // the parent and re-trigger the same hang on retry.
      const killTimer = setTimeout(() => {
        try {
          proc.kill("SIGKILL");
        } catch {
          /* already dead */
        }
        // Promote signal record to SIGKILL once the harder signal is delivered;
        // SignalSource stays the same (the originating kill path).
        exitSignal = "SIGKILL";
        if (proc.pid) {
          void killProcessTree(proc.pid, "SIGKILL", callbacks?.onStderr);
        }
      }, 5000);
      proc.on("exit", () => clearTimeout(killTimer));
      return;
    }

    // CI-aware stall detection (Issue #902): if we received CI progress
    // recently during pr-merge, suppress generic stall warnings and show
    // CI-specific status instead.
    if (ciProgressDetected && stage === "pr-merge") {
      const sinceLastProgress = Date.now() - lastCIProgressMs;
      // Only warn if no CI progress for 60s (indicates script stall, not CI wait)
      if (sinceLastProgress < 60_000) {
        // CI is actively reporting — no stall warning needed
        return;
      }
      // CI progress stale — use CI-specific messaging for stall warning
      if (!stallWarningShown && effectiveElapsed >= stallThresholdMs) {
        stallWarningShown = true;
        stallMultiplier = 2;
        callbacks?.onStderr?.(
          `[skillRunner] CI checks still in progress after ${formatElapsed(elapsed)}. ` +
            `Last status: ${lastCIStatus || "unknown"}. This is normal for long CI runs.\n`
        );
        return;
      }
    }

    if (!stallWarningShown && effectiveElapsed >= stallThresholdMs) {
      stallWarningShown = true;
      stallMultiplier = 2; // Next warning at 2x threshold
      const warnEvent: StallEvent = {
        timestamp: new Date().toISOString(),
        elapsed_ms: elapsed,
        threshold_ms: stallThresholdMs,
        action: "warn",
      };
      stallEvents.push(warnEvent);
      callbacks?.onStallEvent?.(warnEvent);
      callbacks?.onStallWarning?.(warnEvent, 1);
      callbacks?.onStderr?.(
        `[skillRunner] Stage still running after ${formatElapsed(elapsed)}. ` +
          "This may be normal for network/GitHub operations, but if no progress appears, stop and retry.\n"
      );

      // One-time actionable prompt for the most common confusing case.
      if (stage === "issue-pickup" && !stallPromptShown) {
        stallPromptShown = true;
        void vscode.window
          .showWarningMessage(
            `Nightgauge: Issue Pickup is still running after ${formatElapsed(elapsed)}.`,
            "Stop Stage",
            "Keep Waiting"
          )
          .then((choice) => {
            if (choice === "Stop Stage" && !stageCompleted) {
              const stopEvent: StallEvent = {
                timestamp: new Date().toISOString(),
                elapsed_ms: Date.now() - startedAtMs,
                threshold_ms: stallThresholdMs,
                action: "stop_stage",
              };
              stallEvents.push(stopEvent);
              callbacks?.onStallEvent?.(stopEvent);
              callbacks?.onStderr?.("[skillRunner] Stop requested from stalled-stage prompt\n");
              proc.kill("SIGTERM");
            } else if (choice === "Keep Waiting") {
              stallKillDisabled = true;
              const keepWaitingEvent: StallEvent = {
                timestamp: new Date().toISOString(),
                elapsed_ms: Date.now() - startedAtMs,
                threshold_ms: stallThresholdMs,
                action: "keep_waiting",
              };
              stallEvents.push(keepWaitingEvent);
              callbacks?.onStallEvent?.(keepWaitingEvent);
              callbacks?.onStderr?.(
                "[skillRunner] User chose Keep Waiting — stall kill timer disabled for this execution\n"
              );
            }
          });
      }
      return;
    }

    // Escalating follow-up warnings at 2x, 3x, 4x... of original threshold
    if (stallWarningShown) {
      const nextWarningMs = stallThresholdMs * stallMultiplier;
      if (effectiveElapsed >= nextWarningMs) {
        const currentMultiplier = stallMultiplier;
        stallMultiplier++;
        const escalationEvent: StallEvent = {
          timestamp: new Date().toISOString(),
          elapsed_ms: elapsed,
          threshold_ms: stallThresholdMs,
          action: "warn",
        };
        stallEvents.push(escalationEvent);
        callbacks?.onStallEvent?.(escalationEvent);
        callbacks?.onStallWarning?.(escalationEvent, currentMultiplier);
        callbacks?.onStderr?.(
          `[skillRunner] Stage still running after ${formatElapsed(elapsed)} (${currentMultiplier}x threshold). ` +
            "Consider stopping if no progress.\n"
        );

        // Issue #3851: the Nx warning used to be a pure no-op — it incremented
        // the multiplier forever and only printed "consider stopping," so a
        // churning stage warned every threshold-interval but was never stopped.
        // At a high multiple AND no productive progress, escalate to the
        // existing runaway kill machinery. Progress-gated: a stage steadily
        // committing / writing new files keeps resetting the productive window,
        // so a healthy long run is never killed here (#2982/#3840 guard).
        //
        // Issue #161: this is a DERIVED, deterministic wall-clock ceiling —
        // `stallThresholdMs × NX_RUNAWAY_KILL_MULTIPLE`, e.g. 300s × 8 = 40m
        // for feature-validate — that appears in no config file. Two
        // feature-validate stages were killed by it at exactly 2400s while
        // mid-tool-call (`idle_ms_at_exit` 376ms / 621ms), one of them having
        // already committed and pushed. It bypassed ProgressMonitor.check
        // wholesale, so the #128 activity gate never saw the kill.
        //
        // It is now gated on the same clock: a stage still issuing NOVEL tool
        // calls is demonstrably working, not looping. That gate is the entire
        // difference between the stages #128 saved and the ones #161 lost. It
        // defers, it cannot disable — churn (novel tools, no product) is still
        // caught by the churn detector, which counts distinct signatures
        // instead of clocks, and a genuinely wedged stage lets both clocks go
        // cold and is killed here on the next Nx tick.
        const msSinceActivity = progressMonitor.msSinceLastActivity;
        const msSinceProductive = progressMonitor.msSinceLastProductiveProgress;
        const nxDecision = shouldNxRunawayKill({
          currentMultiplier,
          killMultiple: NX_RUNAWAY_KILL_MULTIPLE,
          observeOnly: progressRunawayConfig.observeOnly,
          stallKilled,
          stallKillDisabled,
          costCapExceeded,
          msSinceLastProductiveProgress: msSinceProductive,
          msSinceLastActivity: msSinceActivity,
          windowMs: progressRunawayWindowMs,
          backgroundWorkLive,
        });

        if (nxDecision === "activity-gated") {
          if (!nxActivityGateLogged) {
            nxActivityGateLogged = true;
            callbacks?.onStderr?.(
              `[runaway-nx-activity-gate] Stage ${stage} reached ${currentMultiplier}× stall ` +
                `threshold with no productive progress for ` +
                `${Math.round(msSinceProductive / 1000)}s, but issued a novel tool call ` +
                `${Math.round(msSinceActivity / 1000)}s ago (activity window: ` +
                `${progressRunawayWindowMs / 1000}s) — working, not looping. Kill deferred. ` +
                `(Issue #161)\n`
            );
          }
        } else if (nxDecision === "background-gated") {
          if (!nxBackgroundGateLogged) {
            nxBackgroundGateLogged = true;
            callbacks?.onStderr?.(
              `[runaway-nx-background-gate] Stage ${stage} reached ${currentMultiplier}× stall ` +
                `threshold with no productive progress for ` +
                `${Math.round(msSinceProductive / 1000)}s, but background or external work ` +
                `is still live inside its ceiling — working, not looping. Kill deferred. ` +
                `(Issue #4332)\n`
            );
          }
        } else if (nxDecision === "kill") {
          const nxCeiling: KillCeiling = {
            name: "nx-stall-multiple",
            limit: msLimit(stallThresholdMs * NX_RUNAWAY_KILL_MULTIPLE),
            derivation:
              `stall warn threshold ${stallThresholdSec}s (source: ${thresholdSource}) ` +
              `× NX_RUNAWAY_KILL_MULTIPLE=${NX_RUNAWAY_KILL_MULTIPLE}`,
          };
          const nxReason =
            `elapsed ${Math.round(effectiveElapsed / 1000)}s reached ${currentMultiplier}× the ` +
            `stall warn threshold with no productive progress for ` +
            `${Math.round(msSinceProductive / 1000)}s and no tool activity for ` +
            `${Math.round(msSinceActivity / 1000)}s ` +
            `(productive signals: ${progressMonitor.getProductiveProgressDelta()})`;
          callbacks?.onStderr?.(
            `[runaway-nx-threshold] Stage ${stage}: ${nxReason}. Ceiling ` +
              `${nxCeiling.name}=${formatKillCeilingValue(nxCeiling)}. ` +
              `Escalating to runaway kill. (Issue #3851, #161)\n`
          );
          checkRunaway({ ceiling: nxCeiling, reason: nxReason });
          return;
        }
      }
    }
  }, HEADLESS_STALL_CHECK_INTERVAL_MS);

  // Track consecutive identical tool calls for loop detection (Issue #218)
  // This detects when Claude repeatedly tries AskUserQuestion despite it being
  // filtered from allowed tools. The CLI treats it as permission denial, causing
  // Claude to retry indefinitely.
  // Tool calls already reported as wedged (#1083) — one line per call, not per
  // heartbeat, or a wedged call would log every 30 seconds until the kill.
  const wedgedToolCallsReported = new Set<string>();

  // What each in-flight tool call declared about itself (#1118). A heartbeat
  // carries only an id, an optional name and an elapsed time — the timeout the
  // call asked for lives in the ORIGINAL tool_use input, which is why an
  // overrun was previously unreportable. Bounded: a stage can make thousands
  // of calls and this must not grow with them.
  const TOOL_CALL_DECLARATIONS_MAX = 256;
  const toolCallDeclarations = new Map<string, { name: string; timeoutMs?: number }>();
  // Highest reporting window already logged per call, so the periodic line
  // fires once per window rather than once per heartbeat.
  const longToolCallReportedBucket = new Map<string, number>();
  const timeoutOverrunReported = new Set<string>();

  // Tool calls issued with no matching tool_result yet (#1488).
  //
  // This is the liveness signal `tool_progress` heartbeats (#1083) were meant
  // to be, without their dependency: `tool_progress` is an optional stream
  // event and NEITHER of the runs that motivated #1488 produced one, so a
  // stage waiting inside a single long call — one run died with its own
  // `git commit` still running — had every clock go cold while behaving
  // perfectly. tool_use / tool_result ids are emitted by every adapter, so
  // this cannot go silent the same way.
  //
  // Bounded like `toolCallDeclarations`: a lost tool_result must not pin an id
  // forever, so the set is trimmed oldest-first at the same cap.
  const inFlightToolCallIds = new Set<string>();
  const syncInFlightToolCalls = (): void => {
    while (inFlightToolCallIds.size > TOOL_CALL_DECLARATIONS_MAX) {
      const oldest = inFlightToolCallIds.values().next();
      if (oldest.done) break;
      inFlightToolCallIds.delete(oldest.value);
    }
    progressMonitor.setInFlightToolCalls(inFlightToolCallIds.size);
  };

  // Claude Code background tasks still running (#2517). A Bash call moved to
  // the background returns its tool_result at once, which drops it from
  // `inFlightToolCallIds` while the command keeps running; a stage waiting on
  // it went cold on every clock and was killed mid-`ci-local.sh`.
  const backgroundTaskIds = new Map<string, number>();

  // A stage declaring a long external process it is waiting on (#1488).
  //
  // Deliberately NOT a productive signal: it says "something real is running",
  // not "the deliverable moved", so it can only defer a kill.
  //
  // Read from BOTH surfaces on purpose. The raw-stdout arm matches how
  // `CI_PROGRESS:` is consumed, but stdout here is stream-json, so a line a
  // skill echoes from a Bash command actually arrives inside a tool_result —
  // the same place phase markers come from. Handling only one of the two is
  // how a declaration silently never reaches the monitor.
  const observeExternalProgressDeclarations = (text: string): boolean => {
    if (!text.includes("NIGHTGAUGE_PROGRESS:")) return false;
    let sawDeclaration = false;
    for (const rawLine of text.split("\n")) {
      const marker = rawLine.indexOf("NIGHTGAUGE_PROGRESS:");
      if (marker === -1) continue;
      try {
        const declared = JSON.parse(rawLine.slice(marker + "NIGHTGAUGE_PROGRESS:".length)) as {
          pid?: unknown;
          log?: unknown;
          label?: unknown;
        };
        const pid = typeof declared.pid === "number" ? declared.pid : undefined;
        const log = typeof declared.log === "string" ? declared.log : undefined;
        const label = typeof declared.label === "string" ? declared.label : undefined;
        if (pid === undefined && log === undefined) continue;
        progressMonitor.declareExternalProgress({
          ...(pid !== undefined ? { pid } : {}),
          ...(log !== undefined ? { log } : {}),
          ...(label !== undefined ? { label } : {}),
        });
        sawDeclaration = true;
        callbacks?.onStderr?.(
          `[skillRunner] external progress declared: ${label ?? "external"}` +
            `${pid !== undefined ? ` pid=${pid}` : ""}` +
            `${log !== undefined ? ` log=${log}` : ""} (Issue #1488)\n`
        );
      } catch {
        /* ignore malformed progress declaration */
      }
    }
    return sawDeclaration;
  };

  const rememberToolCallDeclaration = (name: string, input: unknown, id?: string): void => {
    if (id === undefined) return;
    if (toolCallDeclarations.size >= TOOL_CALL_DECLARATIONS_MAX) {
      const oldest = toolCallDeclarations.keys().next();
      if (!oldest.done) toolCallDeclarations.delete(oldest.value);
    }
    toolCallDeclarations.set(id, { name, timeoutMs: declaredTimeoutMs(input) });
  };

  // How long each polled task has gone without producing new output (#1118).
  //
  // WEDGED_TOOL_CALL_CEILING_S is compared against ONE call's elapsed time,
  // and a task polled by a series of short bounded calls never reaches it —
  // 15 calls, none above ~4.5 minutes, against a 20-minute ceiling. That gap
  // is real, but it must NOT be closed by keying a kill to the task instead:
  // the run that motivated this issue looked exactly like a wedge (15 polls,
  // no incremental output, zero CPU) and COMPLETED SUCCESSFULLY at ~24
  // minutes, because its output was piped through `tail` and buffered. A
  // task-keyed kill predicate would have reclaimed it at minute 20 and taken
  // the worktree with it, four minutes before it succeeded.
  //
  // "Produced no new output" cannot distinguish a wedged task from a quiet
  // one, so this tracker only REPORTS. It never withholds activity and never
  // makes a stage killable that was not killable before.
  const polledTasks = new PolledTaskSilenceTracker(WEDGED_TOOL_CALL_CEILING_S * 1000);

  let lastToolCall: { name: string; inputHash: string } | null = null;
  let consecutiveAttempts = 0;

  // Track whether the subagent attempted an interactive prompt (Issue #697)
  // Any AskUserQuestion attempt in headless mode indicates the agent wanted
  // user input that can never be answered — the exit is likely premature.
  let promptDetected = false;
  const MAX_CONSECUTIVE_ATTEMPTS = 3;

  // ── One observation point for every tool call, whatever shape delivered it ──
  //
  // Tool calls arrive in two shapes: inside complete `assistant` messages (the
  // plural `toolUses[]`, which is what the Claude CLI actually emits) and as
  // streaming `content_block_start` events (the singular `toolName`/
  // `toolInput`, which other adapters may emit). A consumer wired to only one
  // shape is not a bug that throws — it is a feature that silently never runs.
  //
  // That is how #169 happened: `promptDetected`, the AskUserQuestion loop
  // abort, `onToolUse` and the dashboard's `onToolCall` feed were all wired to
  // the singular shape alone, so against the Claude CLI they never fired once.
  // `promptDetected` is a correctness gate on stage success — stuck at `false`,
  // it reports a stage that begged for input as a clean pass.
  //
  // The same dead branch was patched three times (#151, #154/#155, #161/#295),
  // each time by giving one consumer a plural-shape equivalent and leaving the
  // others behind. The divergence is the defect, not the branch — so there is
  // now exactly one body, and both shapes call it.
  //
  // Returns true when the caller must abort the stage.
  const seenToolUseIds = new Set<string>();
  // The stage's latest tool step, sent on the next live progress tick so the
  // run's activity line says what the agent is doing (#3455).
  let latestToolStep: string | undefined;
  const observeToolCall = ({ name, input, id, parentToolUseId }: ToolCall): boolean => {
    latestToolStep = toolStepActivity(name, input) || latestToolStep;
    // A call delivered in BOTH shapes must be counted once. Without this the
    // AskUserQuestion counter would advance twice per attempt and trip its
    // abort at HALF the intended threshold — a stage killed for a loop it
    // never entered. Calls carrying no id cannot be deduped, so they are
    // processed as they arrive: double-counting an id-less call is a lesser
    // harm than dropping it. Same rule the bash ring already uses (#156).
    if (id !== undefined) {
      if (seenToolUseIds.has(id)) {
        // The first delivery may have lacked the parent id this one carries;
        // dropping it would count the parent delegation silent (#2660).
        if (parentToolUseId) stageWriteRecord?.observeNestedCall(parentToolUseId);
        return false;
      }
      seenToolUseIds.add(id);
    }

    // Loop bookkeeping runs BEFORE the observation callbacks so an aborting
    // attempt is not also broadcast as ordinary tool activity — the ordering
    // the singular path established and its tests pin.
    if (name === "AskUserQuestion") {
      // Any AskUserQuestion attempt in headless mode means the agent wanted
      // input that can never be answered, so a clean exit is premature
      // (#218, #697). This flag gates stage success; it must be set on the
      // FIRST attempt, not only on the aborting one.
      promptDetected = true;

      const inputHash = JSON.stringify(input ?? {}).slice(0, 100);
      if (lastToolCall?.name === "AskUserQuestion" && lastToolCall.inputHash === inputHash) {
        consecutiveAttempts++;
      } else {
        consecutiveAttempts = 1;
      }
      lastToolCall = { name: "AskUserQuestion", inputHash };

      if (consecutiveAttempts >= MAX_CONSECUTIVE_ATTEMPTS) return true;
    } else {
      lastToolCall = null;
      consecutiveAttempts = 0;
    }

    // Deterministic phase inference (#3760): stages that don't self-report
    // phase markers (feature-dev) advance from the tool calls they actually
    // make. No-op for self-reporting stages; monotonic; real markers win.
    const advance = phaseInference.observeToolUse(name, input);
    if (advance) {
      // Phases jumped over are reported first, so the durable history stays in
      // phase order rather than discovery order (#1924).
      for (const p of advance.passed) {
        callbacks?.onPhasePassed?.(stage, p.name, p.index, p.total);
      }
      const inferred = advance.marker;
      lastPhaseName = inferred.name;
      traceRecorder?.phaseTransition(stage, inferred);
      callbacks?.onPhaseStart?.(stage, inferred.name, inferred.index, inferred.total);
    }

    // Stage-exit forensics (#3605/#147): the matching tool_result's is_error
    // flag later sets this entry's exit code, so a retro can answer "what was
    // it doing when it died?" without grepping the full session log.
    recentBashRing.observeToolUse(name, input, id);
    // All-tools call log (Issue #144) — every tool, not just Bash.
    toolCallLog.observeToolUse(name, input, id);
    // Containment attribution (#2656): the stage's write record.
    stageWriteRecord?.observeToolUse(name, input, { id, parentToolUseId });
    // Wedge diagnostics (#1118): the only point at which a call's declared
    // timeout, and the task it is polling, are visible. Heartbeats arrive
    // later carrying nothing but a tool_use id.
    rememberToolCallDeclaration(name, input, id);
    if (id !== undefined) {
      inFlightToolCallIds.add(id);
      syncInFlightToolCalls();
    }
    polledTasks.observePoll(name, input, id, Date.now());

    callbacks?.onToolUse?.(name, input, id);
    // Dashboard tool-call recording (#639).
    callbacks?.onToolCall?.(name, input);

    return false;
  };

  const abortForPromptLoop = (): void => {
    const error = new Error(
      `Stage aborted: Claude attempted AskUserQuestion ${consecutiveAttempts} times. ` +
        `AskUserQuestion is not supported in headless pipeline mode.`
    );

    callbacks?.onStderr?.(`[skillRunner] Loop detected: ${error.message}\n`);
    callbacks?.onError?.(error);
    proc.kill("SIGTERM");
    activeProcesses.delete(processKey);
  };

  // Handle stdout - parse stream-json for token usage and tool_use blocks
  proc.stdout?.on("data", (data: Buffer) => {
    const text = data.toString();
    callbacks?.onStdout?.(text);
    stdoutRawTail = appendTail(stdoutRawTail, text, OUTPUT_ERROR_TAIL_MAX_CHARS);
    lastChunkAtMs = Date.now();

    // Deterministic phase inference (Issue #3760): emit the stage's first phase
    // as soon as output starts, so stages that don't self-report (feature-dev)
    // still show a live phase immediately. No-op when inference is disabled.
    if (!phaseStartEmitted) {
      phaseStartEmitted = true;
      const startMarker = phaseInference.start();
      if (startMarker) {
        lastPhaseName = startMarker.name;
        traceRecorder?.phaseTransition(stage, startMarker);
        callbacks?.onPhaseStart?.(stage, startMarker.name, startMarker.index, startMarker.total);
      }
    }

    // Accumulate for stall diagnostic (Issue #2871), capped at 50KB
    if (diagStdoutBuffer.length < STALL_DIAG_BUFFER_MAX) {
      diagStdoutBuffer += text.slice(0, STALL_DIAG_BUFFER_MAX - diagStdoutBuffer.length);
    }

    // Accumulate output and process complete lines
    stdoutBuffer += text;
    const lines = stdoutBuffer.split("\n");

    // Keep the last incomplete line in the buffer
    stdoutBuffer = lines.pop() ?? "";

    // Process complete lines
    for (const line of lines) {
      // Turns, tokens and the per-step peak, checked as the stream runs (#1668).
      stageBudgetEnforcer.observeLine(line);

      // A stage declaring a long external process it is waiting on (#1488).
      if (observeExternalProgressDeclarations(line)) {
        continue;
      }

      if (applyBackgroundTaskEvent(line, backgroundTaskIds)) {
        syncBackgroundTasks(progressMonitor, backgroundTaskIds);
      }

      // Detect CI progress from wait-for-ci-checks.sh (Issue #902)
      if (line.startsWith("CI_PROGRESS:")) {
        try {
          const ciStatus = JSON.parse(line.substring("CI_PROGRESS:".length));
          ciProgressDetected = true;
          lastCIProgressMs = Date.now();
          progressMonitor.recordSignal("ci_progress");
          if (ciStatus.passed !== undefined && ciStatus.total !== undefined) {
            lastCIStatus = `${ciStatus.passed}/${ciStatus.total} passed, ${ciStatus.pending ?? 0} pending`;
            callbacks?.onStderr?.(
              `[skillRunner] CI: ${lastCIStatus} (${ciStatus.elapsed ?? "?"}s elapsed)\n`
            );
          } else if (ciStatus.method === "gh_run_watch") {
            lastCIStatus = `watching run #${ciStatus.run_id}`;
            callbacks?.onStderr?.(
              `[skillRunner] CI: using gh run watch for run #${ciStatus.run_id}\n`
            );
          }
        } catch {
          /* ignore malformed CI progress */
        }
        continue;
      }

      const parsed = parseStreamJsonLine(line);

      // Nothing after the stop is processed: the stage is being killed (#2723).
      if (pluginGate?.stopped) {
        continue;
      }
      if (observePluginGate(parsed)) {
        continue;
      }

      // Served-model attribution (#91): last observed model wins; a refusal
      // fallback event gets one observable log line the moment it fires.
      observeServedModel(parsed);

      // ── Heartbeats from an in-flight tool call (#1083) ──────────────────
      //
      // BOTH ARMS ARE LOAD-BEARING and must ship together.
      //
      // Under the ceiling, a heartbeat is ACTIVITY: it proves the stage is
      // alive and waiting on real work, which stops the runaway guard killing
      // a stage for waiting. A watched run was killed 171s after its suite
      // reported 1436 tests passing, with `idle_ms_at_exit: 355`, because the
      // activity clock only advances on NOVEL tool signatures and waiting
      // produces none.
      //
      // Past the ceiling the heartbeat stops counting, which lets the EXISTING
      // kill machinery reclaim the stage with no new kill path. Without this
      // arm the fix would be strictly worse than the bug: a wedged child that
      // heartbeats forever would become immortal. In the same run,
      // `build_runner` deadlocked after an analyzer exception and heartbeated
      // for 25 minutes at zero CPU with no open files.
      //
      // The ceiling sits between the two: the longest legitimate single call
      // observed was ~17 minutes (a cold codegen build), the wedge was 25.
      // An observed-range choice, not a derived one — widen it if a real
      // command is found above it.
      //
      // Everything #1118 adds below is REPORTING. Which heartbeats count as
      // activity is decided by the ceiling above and by nothing else — a
      // deliberate correction. It is very natural to notice that a task
      // polled by a series of short calls never reaches the per-call ceiling
      // (15 calls, none above ~4.5 minutes) and to key the clock to the task
      // instead. That is wrong, and the motivating run is the counter-example:
      // the codegen step that looked wedged — 15 polls, no incremental
      // output, zero CPU — COMPLETED SUCCESSFULLY at ~24 minutes, because its
      // output was piped through `tail` and buffered. A task-keyed kill would
      // have reclaimed the stage at minute 20 and destroyed the worktree four
      // minutes before it succeeded. "Produced no new output" cannot tell a
      // wedged task from a quiet one, and the false positive is strictly
      // worse than the bug.
      if (parsed?.type === "tool_progress" && parsed.toolProgress) {
        const { toolUseId, toolName, elapsedSeconds } = parsed.toolProgress;
        const declaration = toolCallDeclarations.get(toolUseId);
        const resolvedName = toolName ?? declaration?.name;
        const nowMs = Date.now();

        if (elapsedSeconds <= WEDGED_TOOL_CALL_CEILING_S) {
          progressMonitor.recordSignal("tool_heartbeat");

          // #1118: under the ceiling, a wedge and a healthy long call were
          // byte-identical in the log — heartbeats were consumed in silence,
          // so "is this hung?" needed `ps` and `lsof` by hand. Report on a
          // fixed cadence (see LONG_TOOL_CALL_REPORT_INTERVAL_S) rather than
          // per heartbeat, so the operator can watch a call approach the
          // ceiling without the line becoming noise.
          const bucket = longToolCallReportBucket(elapsedSeconds);
          if (bucket > 0 && (longToolCallReportedBucket.get(toolUseId) ?? 0) < bucket) {
            longToolCallReportedBucket.set(toolUseId, bucket);
            callbacks?.onStderr?.(
              formatLongToolCall({
                stage,
                toolName: resolvedName,
                elapsedSeconds,
                ceilingSeconds: WEDGED_TOOL_CALL_CEILING_S,
                declaredTimeoutMs: declaration?.timeoutMs,
              })
            );
          }
        } else if (!wedgedToolCallsReported.has(toolUseId)) {
          wedgedToolCallsReported.add(toolUseId);
          // #1118: the wedge's real cost is the tree it strands. Reporting
          // only "a tool call was wedged" made the operator run git by hand
          // to find out what was at stake — a deletes-then-regenerates
          // codegen step interrupted mid-flight leaves a tree dominated by
          // deletions with hand-edited files mixed in. Read-only, and silent
          // when git cannot be read.
          const worktree = formatWorktreeSummary(
            workspaceRoot,
            summarizeWorktreeChanges(workspaceRoot, readPorcelainStatus)
          );
          callbacks?.onStderr?.(
            `[wedged-tool-call] Stage ${stage}: ${resolvedName ?? "a tool call"} has been ` +
              `running for ${Math.round(elapsedSeconds)}s, past the ` +
              `${WEDGED_TOOL_CALL_CEILING_S}s ceiling. Its heartbeats no longer defer the ` +
              `runaway guard — the stage is now killable as it was before. (#1083)` +
              `${worktree} (#1118)\n`
          );
        }

        // #1118: a task that has been polled repeatedly and has said nothing
        // for a long time. The per-call ceiling cannot see this — every poll
        // is short — so without this line the operator has no signal at all
        // until the whole stage dies. It is an OBSERVATION, not a verdict:
        // the run this came from finished successfully at ~24 minutes looking
        // exactly like this. Emitted after the branch above precisely so it
        // cannot be mistaken for a gate on activity; nothing above consulted
        // it. One line per silence, cleared when the task speaks again.
        const polledTaskId = polledTasks.taskForToolUse(toolUseId);
        if (polledTaskId !== undefined) {
          const silence = polledTasks.silenceToReport(polledTaskId, nowMs);
          if (silence) {
            callbacks?.onStderr?.(
              formatLongSilentTask({
                stage,
                toolName: resolvedName,
                silence,
                worktreeSummary: formatWorktreeSummary(
                  workspaceRoot,
                  summarizeWorktreeChanges(workspaceRoot, readPorcelainStatus)
                ),
              })
            );
          }
        }

        // #1118: independent of the ceiling. A call that declared a 300000ms
        // timeout and is still running at 900s is already wrong, and the
        // declared limit going unmentioned is its own silent failure. One
        // line per call, whichever side of the ceiling it happens on.
        const timeoutMs = declaration?.timeoutMs;
        if (
          timeoutMs !== undefined &&
          elapsedSeconds * 1000 > timeoutMs &&
          !timeoutOverrunReported.has(toolUseId)
        ) {
          timeoutOverrunReported.add(toolUseId);
          callbacks?.onStderr?.(
            formatTimeoutOverrun({
              stage,
              toolName: resolvedName,
              elapsedSeconds,
              declaredTimeoutMs: timeoutMs,
            })
          );
        }
      }

      // Detect phase markers in streaming text content.
      // Skills emit HTML comments like: <!-- phase:start name="..." index=N total=N stage="..." -->
      //
      // Claude CLI stream-json emits complete `assistant` messages (with text in
      // message.content[].text blocks), NOT incremental `content_block_delta` events.
      // We check both message types for backward compatibility and future-proofing.
      const phaseText =
        parsed?.type === "assistant" && parsed.content
          ? parsed.content
          : parsed?.type === "content_block_delta" && parsed.content
            ? parsed.content
            : null;

      if (phaseText) {
        phaseContentBuffer += phaseText;
        // Check each complete line in the buffer for phase markers
        const phaseLines = phaseContentBuffer.split("\n");
        phaseContentBuffer = phaseLines.pop() ?? "";
        for (const phaseLine of phaseLines) {
          const marker = parsePhaseMarker(phaseLine);
          if (marker) {
            logStageDiagnostic(
              `[skillRunner] PHASE MARKER DETECTED: stage=${stage} name=${marker.name} index=${marker.index} total=${marker.total} hasCallback=${!!callbacks?.onPhaseStart}`
            );
            lastPhaseName = marker.name; // track for stall diagnostic (#3484)
            for (const p of phaseInference.observeRealMarker(marker.index)) {
              callbacks?.onPhasePassed?.(stage, p.name, p.index, p.total); // gap the marker revealed (#1924)
            }
            progressMonitor.recordSignal("phase_marker");
            traceRecorder?.phaseTransition(stage, marker);
            callbacks?.onPhaseStart?.(stage, marker.name, marker.index, marker.total);
          }
        }
      }
      // Flush remaining phase buffer on content_block_stop
      if (parsed?.type === "content_block_stop" && phaseContentBuffer) {
        for (const marker of parsePhaseMarkers(phaseContentBuffer)) {
          lastPhaseName = marker.name; // track for stall diagnostic (#3484)
          for (const p of phaseInference.observeRealMarker(marker.index)) {
            callbacks?.onPhasePassed?.(stage, p.name, p.index, p.total); // gap the marker revealed (#1924)
          }
          traceRecorder?.phaseTransition(stage, marker);
          callbacks?.onPhaseStart?.(stage, marker.name, marker.index, marker.total);
        }
        phaseContentBuffer = "";
      }

      // Detect phase markers from printf tool output (tool_result path).
      // This is the SOLE detection channel for printf-emitted markers: the
      // tool_result in the subsequent user message carries the actual printf
      // stdout — always complete with a real newline — and is the reliable
      // signal for all stages, especially those where extended thinking
      // suppresses assistant text blocks (#3465 follow-up). The command echo
      // in the assistant's tool_use input is deliberately not scanned
      // (tokenParser no longer surfaces it) — counting both sightings of the
      // same marker double-recorded every phase in phaseHistory (#217).
      //
      // #161: this channel also feeds the runaway monitor. Phase markers are a
      // PRODUCTIVE signal, but only the assistant-text branch above recorded
      // one — and every skill emits its markers by `printf`, whose output
      // reaches us solely through this tool_result channel. The window
      // therefore never advanced on the marker stream that actually exists: a
      // feature-validate stage that walked 18 of its 23 phases was recorded
      // with 4 productive signals and killed for "no productive progress"
      // while running its commit-and-push phase. The same marker cannot arrive
      // on both channels (tokenParser does not surface the tool_use command
      // echo — #217), so this cannot double-count.
      //
      // Before #455 the guard here read, verbatim:
      //   parsed?.type === "user" && parsed.toolResult?.content
      // — a single-result read, because the parser returned on the FIRST
      // tool_result block. That was not losing markers in practice: the Claude
      // CLI emits one content block per stdout event, so a parallel-tool turn
      // arrives as N separate `user` envelopes and each marker got its own
      // pass. It was lossy only against an envelope carrying several blocks,
      // which the Messages API permits and the CLI does not currently produce.
      // The parser now surfaces every block; walk all of them, so a change in
      // the CLI's framing cannot silently starve the runaway monitor.
      for (const toolResult of parsed?.toolResults ?? []) {
        // The call is done — it stops proving liveness the moment it returns,
        // so a stage that finished waiting is killable again (#1488).
        if (inFlightToolCallIds.delete(toolResult.toolUseId)) {
          syncInFlightToolCalls();
        }
        observeExternalProgressDeclarations(toolResult.content);
        for (const marker of parsePhaseMarkers(toolResult.content)) {
          lastPhaseName = marker.name;
          for (const p of phaseInference.observeRealMarker(marker.index)) {
            callbacks?.onPhasePassed?.(stage, p.name, p.index, p.total); // gap the marker revealed (#1924)
          }
          progressMonitor.recordSignal("phase_marker");
          traceRecorder?.phaseTransition(stage, marker);
          callbacks?.onPhaseStart?.(stage, marker.name, marker.index, marker.total);
        }
      }

      // Feed the runaway progress monitor from EVERY parsed tool call (Issue
      // #295). This runs off both the plural `toolUses[]` shape (the runtime
      // shape — complete `assistant` messages) and the singular
      // `content_block_start` shape, so the productive/activity signal feed can
      // never again go silent for the whole stage. The returned count powers
      // the fail-open guard in checkRunaway. Kept separate from the phase
      // inference above (different concern: window progress vs phase tracking).
      //
      // #1118 deliberately does NOT filter repeat polls out of this feed. A
      // poll of a task that has said nothing looks like a wedge and looks
      // exactly the same as a poll of a task that is quietly compiling; the
      // motivating run was the latter and finished successfully. Withholding
      // the signal would make such a stage killable, so the tracker only
      // reports and this call site is untouched.
      parsedToolEventCount += recordToolCallProgress(progressMonitor, parsed);

      if (parsed?.usage) {
        // Accumulate token usage
        tokenAccumulator.add(parsed.usage);

        // Notify callback with updated usage
        const runningUsage = tokenAccumulator.getTotal();
        callbacks?.onTokenUsage?.(runningUsage);

        // The token budget (#1668): input, output and cache writes so far.
        stageBudgetEnforcer.observeTokenTotal(
          runningUsage.inputTokens +
            runningUsage.outputTokens +
            (runningUsage.cacheCreationTokens ?? 0)
        );

        // Push-based cost enforcement (Issue #3180, #3783): bound overshoot to a
        // single tool-use's incremental cost rather than the 30s ticker poll.
        // checkCostWarn (median warn), checkRunawayCeilingWarn (ceiling warn-only).
        // checkRunaway (progress kill) intentionally not called here — the 30s
        // ticker is the right cadence for the progress-window evaluation.
        checkCostWarn();
        checkRunawayCeilingWarn();
      }

      // Live in-stage token/cost estimate (#233). `assistant` messages carry a
      // growing-context usage snapshot exposed as `incrementalUsage` (NOT
      // `usage`), so it feeds the SEPARATE liveEstimator and never
      // tokenAccumulator — the authoritative terminal `result` total above is
      // untouched. Throttled to >=5s so a chatty stage can't spam the platform
      // ingest with progress events.
      if (parsed?.incrementalUsage) {
        liveEstimator.observe(parsed.incrementalUsage);
        const nowMs = Date.now();
        if (nowMs - lastProgressEmitMs >= PROGRESS_EMIT_CADENCE_MS) {
          lastProgressEmitMs = nowMs;
          callbacks?.onStageProgress?.(liveEstimator.estimate(), latestToolStep);
        }
        // Live budget/ceiling enforcement (#254): feed the same estimate into
        // the enforcement path on its own throttled cadence. The terminal
        // `result` envelope (onTokenUsage above) stays authoritative for booked
        // cost — this snapshot only drives mid-stage threshold evaluation.
        if (shouldEmitSnapshot(nowMs, lastBudgetEvalMs, budgetEvalCadenceMs)) {
          lastBudgetEvalMs = nowMs;
          callbacks?.onCostSnapshot?.(liveEstimator.estimate());
        }
      }

      // Capture session_id from result messages for resumption (Issue #118)
      if (parsed?.sessionId) {
        capturedSessionId = parsed.sessionId;
        // Update the handle with session_id for external access
        handle.sessionId = capturedSessionId;
        callbacks?.onSessionId?.(capturedSessionId);
      }

      // Every tool call in this message, both delivery shapes flattened into
      // one list and each observed exactly once (#169). Consumers live inside
      // observeToolCall — do NOT add a shape-specific branch here.
      //
      // Placed after the usage/session handling above so the line that trips
      // the abort is still fully accounted for before the process is killed:
      // an aborting stage must not also lose that line's booked tokens.
      // A sub-agent message links its delegation even when it calls no tool:
      // only a delegation with no observed activity at all is silent (#2660).
      if (parsed?.type === "assistant" && parsed.parentToolUseId) {
        stageWriteRecord?.observeNestedCall(parsed.parentToolUseId);
      }
      let aborted = false;
      for (const call of collectToolCalls(parsed)) {
        if (observeToolCall(call)) {
          abortForPromptLoop();
          aborted = true;
          break;
        }
      }
      if (aborted) return;

      // Detect tool_result in user messages for stage-exit diagnostics and the
      // Go-authoritative tool-call log.
      //
      // EVERY result in the envelope, not just the first (#455). A `user`
      // message's content is a list; binding only block 0 would leave any
      // other entry indexed but never joined — no result, no error, no
      // duration_ms — which the Dashboard renders identically to a call that
      // quietly succeeded, and which `describeToolCallCorrelationGap` cannot
      // report because both its arms need the ids to be BAD and these are
      // fine. Today the CLI sends one block per event so there is no second
      // block to lose; the loop is what keeps that true if it stops.
      for (const toolResult of parsed?.toolResults ?? []) {
        lastToolResultId = toolResult.toolUseId; // track for stall diagnostic (#3484)

        // Stage-exit diagnostic capture (Issue #3605): bind this result to the
        // Bash tool_use that produced it. We don't have the literal exit code
        // from the CLI's tool_result envelope, but we can distinguish success
        // (0) from failure (1) via the isError flag — sufficient resolution to
        // diagnose "stage exited mid-Bash, last bash command failed." Matching
        // by id rather than by recency means a result that arrives after a
        // newer command started still lands on its own entry (#156) — and is
        // what makes a batched envelope safe to iterate: each block finds its
        // own call.
        recentBashRing.observeToolResult(toolResult.toolUseId, toolResult.isError);
        // Containment attribution (#2660): a rejected delegation wrote nothing.
        stageWriteRecord?.observeToolResult(toolResult.toolUseId, toolResult.isError);
        // All-tools call log (Issue #144).
        toolCallLog.observeToolResult(
          toolResult.toolUseId,
          toolResult.isError,
          typeof toolResult.content === "string" ? toolResult.content.substring(0, 200) : undefined
        );
        // #1118: the poll's answer, against the FULL body rather than the
        // 200-char prefix above — a poll that re-echoes a long unchanged
        // buffer is identical in its first 200 characters whether or not the
        // task moved. Output that differs from the previous look is the only
        // thing that restarts the polled-task wedge clock.
        polledTasks.observeResult(
          toolResult.toolUseId,
          typeof toolResult.content === "string" ? toolResult.content : undefined,
          Date.now()
        );
      }

      // Stage-exit diagnostic capture (Issue #3605): detect stop-hook errors
      // in the stream so the daily exit-record carries the boolean. The
      // notification format ({"type":"notification","notification":{"key":
      // "stop-hook-error"}}) is not part of StreamJsonMessageType — we parse
      // the raw line directly because that union is a hot-path constraint
      // that shouldn't grow for every diagnostic add.
      if (!stopHookErrored && line.includes("stop-hook-error")) {
        try {
          const raw = JSON.parse(line.trim()) as {
            type?: string;
            notification?: { key?: string };
          };
          if (raw.type === "notification" && raw.notification?.key === "stop-hook-error") {
            stopHookErrored = true;
          }
        } catch {
          // best-effort — malformed lines never block the record
        }
      }

      // Detect rate_limit_event and notify callback (Issue #2573)
      if (parsed?.type === "rate_limit_event" && parsed.rateLimitEvent) {
        lastRateLimitEvent = parsed.rateLimitEvent;
        // Record arrival timestamp so the stall ticker (Issue #3425) can
        // measure idle time accumulated AFTER the quota-exhausted signal,
        // independently of `lastChunkAtMs` (which we just refreshed by
        // virtue of receiving this stdout chunk a few lines up at 3104).
        lastRateLimitEventAtMs = Date.now();
        const waitMs = calculateRateLimitWait(parsed.rateLimitEvent.resetsAt);
        callbacks?.onRateLimitEvent?.({
          ...parsed.rateLimitEvent,
          waitMs,
        });
      }
    }
  });

  // Handle stderr — tail-cap to prevent unbounded growth when Claude CLI
  // runs with --debug/--debug-to-stderr. stderrBuffer is only consumed post-close
  // for error display and keyword classification, both of which only need the tail.
  proc.stderr?.on("data", (data: Buffer) => {
    const text = data.toString();
    stderrBuffer = appendTail(stderrBuffer, text, OUTPUT_ERROR_TAIL_MAX_CHARS);
    // Issue #3605 — separate 4 KB ring purpose-built for the daily exit-record
    // stderr_tail field. The wider OUTPUT_ERROR_TAIL_MAX_CHARS (50 KB) ring
    // already serves the V3 record's last_output_lines; using the narrower
    // ring here keeps the on-disk exit-record compact.
    exitStderrTail = appendTail(exitStderrTail, text, STAGE_EXIT_STDERR_TAIL_MAX);
    callbacks?.onStderr?.(text);
    lastChunkAtMs = Date.now();

    // Accumulate for stall diagnostic (Issue #2871), capped at 50KB
    if (diagStderrBuffer.length < STALL_DIAG_BUFFER_MAX) {
      diagStderrBuffer += text.slice(0, STALL_DIAG_BUFFER_MAX - diagStderrBuffer.length);
    }
  });

  // Handle process completion
  // `async` so the #128 work-in-progress preservation below can await git
  // without a sync subprocess (#2884 forbids execFileSync on the extension
  // host). Every statement before that await still runs synchronously on the
  // close tick; only the terminal onComplete is deferred by one microtask.
  proc.on("close", async (exitCode) => {
    stageCompleted = true;
    clearStallTicker();
    stageBudgetEnforcer.disarm();
    // Drain the lifecycle trace recorder's append chain (fail-open, #180).
    void traceRecorder?.flush();
    if (stallWarningShown) {
      callbacks?.onStallWarningClear?.();
    }
    // Strip the Codex AGENTS.md managed block now the stage is done (user
    // content outside the markers is preserved; Issue #4028), and repair a block
    // the stage's agent committed while it was present — the strip alone only
    // fixes the working tree (issue 1675). Every adapter gets the HEAD check: any
    // stage can commit a block an interrupted Codex stage left behind. Sync and
    // local, so the close tick is not delayed; the deterministic pr-create push
    // publishes the repair.
    try {
      const repair =
        adapter === "codex"
          ? new CodexContextGenerator().cleanupSync(workspaceRoot)
          : repairCommittedSteeringSync(workspaceRoot);
      if (repair?.repaired) {
        callbacks?.onStderr?.(
          `[skillRunner] Removed generated AGENTS.md steering the stage committed (${(repair.newHead ?? "").slice(0, 12)})\n`
        );
      }
    } catch {
      /* best-effort */
    }
    // Orphan reaper: kill any descendants that outlived the parent. Tracked
    // pids were captured periodically while the parent was alive, so we can
    // still reach them after they've been reparented to init (#781 retro).
    // Not awaited: it reads each survivor's identity from `ps`, and completion
    // must not wait on that.
    void descendantTracker.killSurvivors(callbacks?.onStderr).catch(() => {
      /* best-effort */
    });
    // Process any remaining buffered output
    if (stdoutBuffer && !pluginGate?.stopped) {
      const parsed = parseStreamJsonLine(stdoutBuffer);
      observePluginGate(parsed);
      observeServedModel(parsed);
      if (parsed?.usage) {
        tokenAccumulator.add(parsed.usage);
        callbacks?.onTokenUsage?.(tokenAccumulator.getTotal());
      }
      // Capture session_id from final buffered output
      if (parsed?.sessionId && !capturedSessionId) {
        capturedSessionId = parsed.sessionId;
        handle.sessionId = capturedSessionId;
        callbacks?.onSessionId?.(capturedSessionId);
      }
    }

    // A CLI that traps the kill and exits 0 is still a stopped stage (#2723).
    const stderrText = stderrBuffer.trim();
    const stdoutText = appendTail(stdoutRawTail, stdoutBuffer, OUTPUT_ERROR_TAIL_MAX_CHARS).trim();
    // An API quota rejection exits 0 with a synthetic reply; it is a failed
    // stage carrying the quota marker, never a success (#3465).
    // Claude-only: other adapters may print agent text as raw lines.
    const quotaRejection =
      adapter === "claude" ? detectStreamQuotaRejection(stdoutText) : undefined;
    const success = exitCode === 0 && !pluginGate?.stopped && !quotaRejection;

    // Safety-net fallback (Issue #2919): if the streaming line parser missed the
    // stage's terminal usage envelope (`type:"result"` from the Claude CLI, or
    // the SDK CLI's terminal workflow-agent node for every SDK-routed adapter —
    // #111) but it did make it into the raw stdout tail, rescue the usage block
    // here. Prevents slot badges from showing $0.00 / 0 tokens on successful
    // runs where stream-json framing raced the close event or the envelope was
    // wrapped in unexpected output.
    if (success && !tokenAccumulator.hasTokens() && stdoutText.length > 0) {
      const rescued = extractTokenUsage(stdoutText);
      if (rescued) {
        tokenAccumulator.add(rescued);
        callbacks?.onTokenUsage?.(tokenAccumulator.getTotal());
        callbacks?.onStderr?.(
          `[skillRunner] Recovered token usage from stdout tail (fallback path). ` +
            `Stage ${stage} would have reported zero tokens otherwise.\n`
        );
      } else {
        // Exit was clean but no usage found anywhere — surface diagnostic for
        // future debugging rather than silently reporting zeros.
        const tailSnippet = stdoutText.slice(-500).replace(/\s+/g, " ");
        callbacks?.onStderr?.(
          `[skillRunner] WARNING: stage ${stage} exited 0 but no token usage captured. ` +
            `Last 500 chars of stdout: ${tailSnippet}\n`
        );
      }
    }

    const inferredError = quotaRejection
      ? new Error(formatQuotaRejectionMarker(quotaRejection))
      : inferProcessError(success, stderrText, stdoutText, exitCode);

    // Cleanup GEMINI.md after stage completion (Issue #1055)
    if (adapter === "gemini" || adapter === "gemini-sdk") {
      try {
        fs.unlinkSync(path.join(workspaceRoot, "GEMINI.md"));
      } catch {
        // File may already be gone — ignore
      }
    }

    // Classify error from stderr when process failed (Issue #2573)
    let errorCategory: ErrorCategory | undefined;
    let retryAfterMs: number | undefined;
    if (!success) {
      // If a rate_limit_event was detected during execution, use that directly
      if (quotaRejection) {
        errorCategory = "rate_limit";
        retryAfterMs =
          quotaRejection.resetsAt !== undefined
            ? calculateRateLimitWait(quotaRejection.resetsAt)
            : undefined;
      } else if (lastRateLimitEvent && isHardRateLimit(lastRateLimitEvent.status)) {
        errorCategory = "rate_limit";
        retryAfterMs = calculateRateLimitWait(lastRateLimitEvent.resetsAt);
      } else {
        // Fall back to stderr keyword detection
        errorCategory = classifyError(stderrBuffer);
      }
    }

    // Snapshot trailing output for the Go scheduler's V3 RunRecord on
    // terminal failure (Issue #3207). Prefers stderr (where the stall-kill
    // marker was just appended); falls back to stdout when stderr is empty.
    let lastOutputLines: string | undefined;
    if (!success) {
      const tail = stderrText.length > 0 ? stderrText : stdoutText;
      if (tail.length > 0) {
        // Cap at ≤200 lines (matches the Go runtime ring buffer convention).
        const lines = tail.split("\n");
        lastOutputLines = lines.slice(-200).join("\n");
      }
    }

    // Book the stage's cost/tokens (#296). Normal path: the authoritative
    // TokenAccumulator, reconciled from the terminal `result` envelope. Kill
    // path: a SIGTERM'd CLI (runaway / stall / budget / user cancel) never
    // emits that envelope, so fall back to the LiveStageEstimator's last
    // in-stage snapshot — otherwise the killed stage books $0 while the kill
    // log reported the real burn (the dogfood mid-stage SIGTERM run). One
    // shared decision (`resolveStageBookedUsage`) serves every kill site because they all
    // funnel the subprocess to this single close handler; `estimated`
    // distinguishes the fallback so downstream can weight it accordingly.
    const bookedUsage = resolveStageBookedUsage(tokenAccumulator, liveEstimator);
    if (bookedUsage?.estimated) {
      // A billing rejection's result envelope carries no usage; say so rather
      // than claim the envelope never arrived (#3761).
      const envelopeSeen = extractStreamJsonError(stdoutText).kind !== "absent";
      const envelopeNote = envelopeSeen
        ? "terminal result envelope carried no usage"
        : "no terminal result envelope (process ended mid-stage)";
      callbacks?.onStderr?.(
        `[skillRunner] Stage ${stage}: ${envelopeNote}; ` +
          `booking the live cost estimate $${bookedUsage.usage.costUsd.toFixed(4)} ` +
          `as the stage cost so the killed stage's real burn is recorded (#296).\n`
      );
    }
    // ── Work-in-progress preservation (Issue #128) ──────────────────────
    // Every guard kill (progress-runaway, idle-stall, hard-cap, quota
    // fast-fail, autonomous abort) funnels through this single close handler,
    // so one call here covers them all. A killed stage's deliverable lives
    // ONLY in the worktree — feature-dev never commits (#1608) — so a kill
    // with a dirty tree destroys completed work that nothing downstream can
    // see. Commit it to the stage branch instead, anchored by a durable ref
    // that survives the worktree/branch teardown a re-dispatch performs.
    // Runs before
    // onComplete so the commit is durable before the Go scheduler acts on the
    // result (it may rebuild or prune the worktree). Fail-open by contract —
    // preserveWorkInProgress never throws.
    let wipCommitSha: string | undefined;
    if (shouldPreserveWorkOnExit({ success, stallKilled, costCapExceeded })) {
      const wip = await preserveWorkInProgress({
        cwd: workspaceRoot,
        stage,
        ...(issueNumber != null ? { issueNumber } : {}),
        killReason: exitSignalSource || "stage-kill",
      });
      if (wip.outcome === "committed") {
        wipCommitSha = wip.commitSha;
        callbacks?.onStderr?.(
          `[wip-preserved] Stage ${stage} was terminated with uncommitted work — ${wip.detail}. ` +
            `The work is committed, not discarded. (Issue #128)\n`
        );
      } else if (wip.outcome !== "clean" || wip.filesChanged) {
        // "clean" with changed files means only left-out files changed (#4423).
        callbacks?.onStderr?.(
          `[wip-preserve-skipped] Stage ${stage}: ${wip.detail}. (Issue #128)\n`
        );
      }
    }

    // ── Forensic-capture self-check (Issue #147) ────────────────────────
    // `last_bash_command` is documented as the strongest single forensic
    // anchor, on the reasoning that most silent kills happen mid-Bash. It was
    // nonetheless absent from every exit record ever written, and because the
    // field is `omitempty` its absence looked like a healthy terse record
    // rather than a defect — so the gap survived unnoticed until a failure
    // needed it and it was not there.
    //
    // A stage that parsed tool events but captured no Bash command — or whose
    // retained commands all arrived without a usable tool_use id, so no exit
    // code could ever bind to the record it is about to write (#302) — means
    // the stream shape and the parser have diverged. Say so on stderr, which
    // is itself captured into `stderr_tail`, so the record carries evidence of
    // its own incompleteness instead of quietly under-reporting.
    // Both self-checks come from one place (#456) — `composeStageExitSelfChecks`
    // owns the argument mapping and the two-arm ordering, and it is unit-tested.
    // Everything left here is delivery, and it happens for every warning
    // identically: notify the caller, THEN append to `exitStderrTail`.
    //
    // The append is not redundant with the callback. `exitStderrTail` is fed
    // ONLY by the subprocess's own stderr stream, so an onStderr callback does
    // not reach it — the callback notifies the caller, it does not write the
    // ring. Without the append the warning lands in the session log and the
    // exit record still looks healthy and terse, which is the exact failure
    // being reported on.
    for (const selfCheck of composeStageExitSelfChecks({
      stage,
      parsedToolEventCount,
      ring: recentBashRing,
      log: toolCallLog,
    })) {
      callbacks?.onStderr?.(selfCheck);
      exitStderrTail = appendTail(exitStderrTail, selfCheck, STAGE_EXIT_STDERR_TAIL_MAX);
    }

    // ── Worktree write containment: verdict (Issue #129) ────────────────
    // Compare each out-of-bounds repo against its pre-stage baseline. A stage
    // that wrote into a repo it does not own FAILS here, naming the repo and
    // the paths — otherwise the run dies two stages later as "no
    // implementation work detected", which is true of the branch and sends
    // triage in entirely the wrong direction. The escaped changes are captured
    // as a patch first; nothing in the other repo is modified. Runs before
    // onComplete so the artifact is durable before the scheduler acts.
    let containmentError: Error | undefined;
    if (containmentBaseline) {
      try {
        const report = await detectContainmentBreach({
          baseline: await containmentBaseline,
          stage,
          ...(issueNumber != null ? { issueNumber } : {}),
          ...(stageWriteRecord ? { writeRecord: stageWriteRecord } : {}),
        });
        if (report.refMoves.length > 0) {
          // Before the breach line: when both fire, the ref move is the
          // explanation and reading it second inverts the triage order.
          callbacks?.onStderr?.(`${formatContainmentRefMoveWarning(stage, report)}\n`);
        }
        if (report.warnings.length > 0) {
          callbacks?.onStderr?.(`${formatContainmentWarning(stage, report)}\n`);
        }
        if (report.breaches.length > 0) {
          const reason = formatContainmentFailure(stage, report);
          callbacks?.onStderr?.(`${reason}\n`);
          containmentError = new Error(reason);
        }
      } catch (err) {
        // Fail OPEN: containment is a safety net, never a new failure mode.
        callbacks?.onStderr?.(
          `[containment-check-failed] Stage ${stage}: ${err instanceof Error ? err.message : String(err)}. ` +
            `Out-of-worktree writes were NOT checked for this stage. (Issue #129)\n`
        );
      }
    }

    // The stage's compaction count (#1668), then its events directory goes.
    let compactionCount: number | undefined;
    if (openCodeEventsDir && runId) {
      compactionCount = countOpenCodeCompactions(openCodeEventsDir, runId);
      try {
        fs.rmSync(openCodeEventsDir, { recursive: true, force: true });
      } catch {
        /* best-effort */
      }
    }

    // A stage stopped at a stage budget (#1668) fails with the reason #1652
    // stamps, once its whole process tree is verified gone.
    let stageBudgetError: Error | undefined;
    if (stageBudgetStopReason !== undefined) {
      stageBudgetError = new Error(stageBudgetStopReason);
      if (stageBudgetTermination) {
        const termination = await stageBudgetTermination;
        if (termination.survivors.length > 0) {
          stageBudgetError = new Error(
            `${stageBudgetStopReason}; ${termination.survivors.length} member(s) of its process tree survived SIGKILL`
          );
        }
      }
    }

    activeProcesses.delete(processKey);
    callbacks?.onComplete?.({
      success: containmentError || stageBudgetError ? false : success,
      exitCode,
      error: containmentError ?? stageBudgetError ?? inferredError,
      // Context-window telemetry (#1668): omitted when not observed.
      ...(stageBudgetEnforcer.peakStepInputTokens > 0
        ? { peakStepInputTokens: stageBudgetEnforcer.peakStepInputTokens }
        : {}),
      ...(stageBudgetEnforcer.contextWindowTokens > 0
        ? { contextWindowTokens: stageBudgetEnforcer.contextWindowTokens }
        : {}),
      ...(compactionCount !== undefined ? { compactionCount } : {}),
      wipCommitSha,
      tokenUsage: bookedUsage?.usage,
      costEstimated: bookedUsage?.estimated || undefined,
      sessionId: capturedSessionId,
      promptDetected,
      modelDecision,
      adapterDecision: {
        adapter,
        source: adapterSource,
        // Issue #3231 — propagate the fallback audit trail when the walker
        // ran (length ≥ 2). Omitted on the common path where the primary
        // succeeded so per-stage history records stay terse.
        ...(chainUsed.length >= 2 ? { adapterFallbackChainUsed: chainUsed } : {}),
      },
      stallKilled: stallKilled || undefined,
      stallAborted: (stallPauseResolved && stallKilled) || undefined,
      costCapExceeded: costCapExceeded || undefined,
      // #266: `costCapExceeded` is now set ONLY by the progress-based runaway
      // kill (`checkRunaway`) — the $75 dollar runaway ceiling was demoted to
      // warn-only in #3783 and never sets this flag. A progress kill crosses
      // no dollar ceiling, so `costCapUsd` MUST stay undefined here; forwarding
      // `runwayCeilingUsd` misattributed the kill as "cost exceeded ceiling
      // ($75)" even when the cost was a fraction of it. The authoritative
      // figure is the cost captured at termination.
      costCapUsd: undefined,
      costAtTerminationUsd: costCapExceeded ? costAtTerminationUsd : undefined,
      costWarnFired: costWarnFired || undefined,
      errorCategory,
      retryAfterMs,
      stallEvents: stallEvents.length > 0 ? stallEvents : undefined,
      lastOutputLines,
      // ── Issue #3605 stage-exit diagnostic fields ───────────────────────
      // Always-populated where we know the value; otherwise undefined so
      // the JSON-RPC layer drops it. The TS layer captures signal/source
      // at kill delivery time, idle/elapsed at the close handler from the
      // shared activity heartbeat, and last-Bash + stop-hook flag from
      // the stream parser above. The Go scheduler treats every field as
      // optional — empty values yield a (still valid) terser daily record.
      signal: exitSignal || undefined,
      signalSource: exitSignalSource || undefined,
      // #161: which ceiling fired, and what it was set to. Absent on healthy
      // exits and on kills that enforce no configured limit (operator abort,
      // external signal), so the record stays terse.
      killCeiling: exitKillCeiling?.name,
      killCeilingValue: exitKillCeiling ? formatKillCeilingValue(exitKillCeiling) : undefined,
      elapsedMs: Date.now() - startedAtMs,
      idleMsAtExit: Date.now() - lastChunkAtMs,
      cacheCreationTokens: bookedUsage?.usage.cacheCreationTokens,
      // `lastBash*` are the ring's final entry, not a separately tracked slot,
      // so the two views can never disagree. Both stay exactly as they were
      // pre-#156 for existing readers and retro tooling; `recentBash` is added
      // alongside, never in place of them.
      lastBashCommand: recentBashRing.last()?.cmd || undefined,
      lastBashExit: recentBashRing.last()?.exit,
      recentBash: recentBashRing.size > 0 ? recentBashRing.snapshot() : undefined,
      stopHookErrored: stopHookErrored || undefined,
      stderrTail: exitStderrTail || undefined,
      // All-tools call log (Issue #144). Superset of recentBash — covers
      // every tool, forwarded verbatim through pipeline.stageResult to the
      // Go-authoritative history record.
      toolCalls: toolCallLog.size > 0 ? toolCallLog.snapshot() : undefined,
      // ── #91 / #340 served-model attribution ────────────────────────────
      // This field means ONE thing: the concrete model that RAN. The CLI
      // stream's model when it reported one, otherwise `launchedModel` — the id
      // the adapter process was actually spawned with, read from its env after
      // preflight, not the extension's pre-spawn decision. That is what
      // `scheduler.go` re-records, prices and attributes the stage on, so alias
      // canonicalization ("opus" → "claude-opus-5"), adapter tier translation
      // (codex "opus" → "gpt-5.6-sol") and a perf-mode/supercharge override all
      // have to reach it.
      //
      // The `!== requestedModel` test is NOT a divergence check, and reading it
      // as one is how the round-1 fixup broke the learning corpus. For every
      // non-Claude adapter the launched id and the orchestrator's band are
      // different strings BY CONSTRUCTION, so a comparison across those two
      // spaces reports "diverged" on every run; here it only suppresses a
      // redundant echo, when the process ran the exact string it was asked for.
      // Whether the run served the band the router predicted is a question
      // answered in ONE place, on the Go side, where the requested band is
      // known: `OutcomeActualBand` (internal/orchestrator/outcome_semantics.go)
      // inverts the adapter mapping instead of collapsing a multi-band id onto
      // its strongest band.
      //
      // #340: the comparison used to be against `modelDecision.model` — a
      // resolution private to the extension, already adapter-translated. On the
      // IPC path that made the correction structurally blind: Go resolves Y, TS
      // resolved X, the CLI served X, TS reported `undefined` because X === X,
      // and Go went on attributing the stage to Y.
      servedModel:
        (servedModel ?? launchedModel) !== requestedModel
          ? (servedModel ?? launchedModel)
          : undefined,
      // ── #606 served-envelope attribution, the ServedModel analogues ────
      // What the adapter branch actually dispatched (normalized one-way into
      // EFFORT_LEVELS). Same omit-when-equal rule as servedModel: suppressed
      // only when byte-identical to the requested wire effort — there is
      // nothing to add then; undefined also when no effort axis dispatched
      // (honestly unreported, the provider default served).
      servedEffort: dispatchedEffort !== effortOverride ? dispatchedEffort : undefined,
      servedThinking: dispatchedThinking,
      pluginVersion: pluginGate?.version,
      modelRefusalFallback,
    });
  });

  // Handle process error
  proc.on("error", (error) => {
    stageCompleted = true;
    clearStallTicker();
    activeProcesses.delete(processKey);
    callbacks?.onError?.(error);
    callbacks?.onComplete?.({
      success: false,
      exitCode: null,
      error,
    });
  });

  const handle: SkillProcessHandle = {
    process: proc,
    stage,
    issueNumber,
    kill: () => {
      clearStallTicker();
      proc.kill("SIGTERM");
      // SIGKILL fallback after 5 seconds (Issue #835) — also tree-kill so
      // a hung child (e.g. vitest with a leaked Redis subscriber) can't
      // outlive the parent and re-trigger the same hang on retry (#781 retro).
      const killTimer = setTimeout(() => {
        try {
          proc.kill("SIGKILL");
        } catch {
          /* already dead */
        }
        if (proc.pid) {
          void killProcessTree(proc.pid, "SIGKILL", callbacks?.onStderr);
        }
      }, 5000);
      proc.on("exit", () => clearTimeout(killTimer));
      activeProcesses.delete(processKey);
    },
    // Issue #3851: expose the productive-progress signal so the orchestrator's
    // unattended budget/ceiling escalation can gate on real progress.
    getProductiveProgressDelta: () => progressMonitor.getProductiveProgressDelta(),
    // Issue #129: lets a caller wait for the containment boundary to be
    // established instead of racing it.
    ...(containmentBaseline ? { containmentBaselineReady: containmentBaseline } : {}),
  };

  activeProcesses.set(processKey, handle);
  return handle;
}

/**
 * Fallback: Run a pipeline stage skill via terminal
 *
 * Uses interactive terminal mode as a fallback when headless doesn't work.
 *
 * @param stage - The pipeline stage to run
 * @param issueNumber - The issue number
 * @param _callbacks - Not used in terminal mode
 * @returns The terminal instance
 */
/** How long a dispatch waits for its stage budgets before spawn (#1668). */
export const STAGE_BUDGET_RESOLVE_TIMEOUT_MS = 5_000;

type StageBudgetOutcome = { ok: true; budgets: StageBudgets } | { ok: false; error: string };

type DispatchGate = { mode: "probe" } | { mode: "run"; outcome: StageBudgetOutcome | undefined };

interface DispatchProbe {
  readonly __stageBudgetProbe: true;
  request: StageBudgetRequest;
  zeroCostHint: boolean;
}

let pendingDispatchGate: DispatchGate | undefined;

/** The gate the next impl call runs under; consumed on read. */
function takeDispatchGate(): DispatchGate | undefined {
  const gate = pendingDispatchGate;
  pendingDispatchGate = undefined;
  return gate;
}

function probeResult(probe: Omit<DispatchProbe, "__stageBudgetProbe">): SkillProcessHandle {
  return { __stageBudgetProbe: true, ...probe } as unknown as SkillProcessHandle;
}

function isProbe(value: unknown): value is DispatchProbe {
  return (value as Partial<DispatchProbe> | null)?.__stageBudgetProbe === true;
}

function runGated(
  gate: DispatchGate,
  args: Parameters<typeof runStageSkillHeadlessImpl>
): SkillProcessHandle {
  pendingDispatchGate = gate;
  try {
    return runStageSkillHeadlessImpl(...args);
  } finally {
    pendingDispatchGate = undefined;
  }
}

async function resolveBudgetOutcome(request: StageBudgetRequest): Promise<StageBudgetOutcome> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  try {
    const budgets = await Promise.race([
      resolveStageBudgets(request),
      new Promise<never>((_, reject) => {
        timer = setTimeout(
          () => reject(new Error(`no answer within ${STAGE_BUDGET_RESOLVE_TIMEOUT_MS}ms`)),
          STAGE_BUDGET_RESOLVE_TIMEOUT_MS
        );
      }),
    ]);
    return { ok: true, budgets };
  } catch (err) {
    return { ok: false, error: err instanceof Error ? err.message : String(err) };
  } finally {
    if (timer !== undefined) clearTimeout(timer);
  }
}

/** Longest tool step {@link toolStepActivity} returns. */
export const TOOL_STEP_ACTIVITY_MAX = 120;

/**
 * The only tool inputs whose value may leave the machine, and only as a
 * basename (#3455). Every other input stays local.
 */
export const TOOL_STEP_FILE_INPUT_KEYS = ["file_path", "notebook_path", "path"] as const;

/** A basename that looks like a URL, a query or a key=value is not sent. */
const UNSAFE_TOOL_STEP_BASENAME = /[?=&:#@%\s]/;

/**
 * The run activity line's tool step (#3455): `"<Tool> <basename>"` when the
 * call names a file or directory, otherwise just `"<Tool>"`, capped at
 * {@link TOOL_STEP_ACTIVITY_MAX} characters. It leaves the machine on the
 * platform's run view, so it never carries a Bash command, a search pattern,
 * a URL or any other free-form input, which can hold a secret
 * (standards/security.md). Returns "" for a call with no tool name.
 */
export function toolStepActivity(name: string, input: unknown): string {
  const tool = name.trim();
  if (tool === "") return "";
  let file = "";
  if (input !== null && typeof input === "object") {
    const record = input as Record<string, unknown>;
    for (const key of TOOL_STEP_FILE_INPUT_KEYS) {
      const value = record[key];
      if (typeof value === "string" && value.trim() !== "") {
        // Split on both separators: a Windows path must not reach the
        // platform whole on a POSIX host.
        const base =
          value
            .trim()
            .replace(/[\\/]+$/, "")
            .split(/[\\/]/)
            .pop() ?? "";
        const isUrl = value.includes("://");
        file = isUrl || UNSAFE_TOOL_STEP_BASENAME.test(base) ? "" : base;
        break;
      }
    }
  }
  const step = file === "" ? tool : `${tool} ${file}`;
  return step.length > TOOL_STEP_ACTIVITY_MAX ? step.slice(0, TOOL_STEP_ACTIVITY_MAX) : step;
}

/**
 * Run a pipeline stage headlessly: see runStageSkillHeadlessImpl for the
 * parameters. When a stage budget resolver is registered (#1668), the
 * dispatch's budget is fetched from the Go binary BEFORE its process is
 * spawned: a silent probe pass resolves the dispatch's adapter and model,
 * the budget is fetched with a short timeout, and only then is the stage
 * dispatched with it. The handle is returned at once; its process is bound
 * when the stage spawns, and killing it before then cancels the dispatch.
 */
export function runStageSkillHeadless(
  ...args: Parameters<typeof runStageSkillHeadlessImpl>
): SkillProcessHandle {
  if (getStageBudgetResolver() === null) {
    return runGated({ mode: "run", outcome: undefined }, args);
  }
  const [stage, issueNumber, callbacks] = args;
  const probeArgs = [...args] as Parameters<typeof runStageSkillHeadlessImpl>;
  probeArgs[2] = {};
  const probe = runGated({ mode: "probe" }, probeArgs);
  if (!isProbe(probe)) {
    // The dispatch ends before spawn whatever its budget (no workspace, an
    // unavailable adapter, ...): run it for real so it reports that itself.
    return runGated({ mode: "run", outcome: undefined }, args);
  }

  let cancelled = false;
  const placeholder = new EventEmitter() as ChildProcess;
  const processKey = `${stage}-${issueNumber ?? "no-issue"}`;
  const handle: SkillProcessHandle = {
    process: placeholder,
    stage,
    issueNumber,
    kill: () => {
      placeholder.kill("SIGKILL");
    },
  };
  placeholder.kill = ((sig?: NodeJS.Signals | number) => {
    if (cancelled) return false;
    cancelled = true;
    if (activeProcesses.get(processKey) === handle) activeProcesses.delete(processKey);
    const error = new Error(`stage ${stage} was cancelled before it started`);
    callbacks?.onComplete?.({ success: false, exitCode: null, error });
    setImmediate(() => placeholder.emit("exit", null, sig ?? "SIGTERM"));
    return true;
  }) as ChildProcess["kill"];
  activeProcesses.set(processKey, handle);

  void resolveBudgetOutcome(probe.request).then((outcome) => {
    if (cancelled) return;
    if (activeProcesses.get(processKey) === handle) activeProcesses.delete(processKey);
    let real: SkillProcessHandle;
    try {
      real = runGated({ mode: "run", outcome }, args);
    } catch (err) {
      // The launch threw. The caller has its handle already, so only its
      // callbacks can tell it. A later kill finds nothing to end.
      cancelled = true;
      const error = err instanceof Error ? err : new Error(String(err));
      callbacks?.onError?.(error);
      callbacks?.onComplete?.({ success: false, exitCode: null, error });
      return;
    }
    const pendingListeners = placeholder;
    Object.assign(handle, real);
    if (real.process) {
      real.process.once("exit", (code, sig) => pendingListeners.emit("exit", code, sig));
    }
  });
  return handle;
}

/**
 * Kill all active skill processes
 */
export function killAllActiveProcesses(): void {
  for (const handle of activeProcesses.values()) {
    handle.kill();
  }
  activeProcesses.clear();
}

/**
 * Check if a stage is currently running
 */
export function isStageRunning(stage: PipelineStage, issueNumber?: number): boolean {
  const processKey = `${stage}-${issueNumber ?? "no-issue"}`;
  return activeProcesses.has(processKey);
}

/**
 * Get the active process for a stage
 */
export function getActiveProcess(
  stage: PipelineStage,
  issueNumber?: number
): SkillProcessHandle | undefined {
  const processKey = `${stage}-${issueNumber ?? "no-issue"}`;
  return activeProcesses.get(processKey);
}

/**
 * Resume a conversation to send AskUserQuestion response (Issue #118)
 *
 * Uses `claude -p --resume <session_id>` to continue the conversation
 * after AskUserQuestion tool was invoked. This spawns a NEW process
 * rather than trying to write to the original process's stdin.
 *
 * @param sessionId - Session ID from the original process
 * @param response - User's response to send
 * @param callbacks - Callbacks for streaming output
 * @returns Handle to control the resume process
 */
export function resumeSessionWithResponse(
  sessionId: string,
  response: string,
  callbacks?: SkillRunCallbacks
): SkillProcessHandle {
  const workspaceRoot = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;

  if (!workspaceRoot) {
    const error = new Error("No workspace folder open");
    callbacks?.onError?.(error);
    callbacks?.onComplete?.({ success: false, exitCode: null, error });

    return {
      process: null as unknown as ChildProcess,
      stage: "issue-pickup", // Placeholder - will be updated by caller
      kill: () => {},
    };
  }

  callbacks?.onStderr?.(`[skillRunner] Resuming session: ${sessionId}\n`);
  callbacks?.onStderr?.(`[skillRunner] Response: ${response}\n`);

  // A resumed session reads system/init afresh, so it proves its plugin too (#2723).
  const claudePlugin = resolveClaudePlugin();
  const pluginGate = new ClaudePluginGate(claudePlugin.bundled, claudePlugin.expectedDir);

  // Build CLI arguments for resuming
  const args = [
    "-p",
    "--no-session-persistence",
    "--output-format",
    "stream-json",
    "--verbose",
    "--resume",
    sessionId,
    ...claudePluginDirArgs(claudePlugin.dir),
  ];

  // Add backend-specific flag based on auth_provider config
  const authProvider = getAuthProvider(workspaceRoot);
  if (authProvider === "bedrock") {
    args.push("--bedrock");
    callbacks?.onStderr?.("[skillRunner] Using AWS Bedrock backend\n");
  } else if (authProvider === "vertex") {
    args.push("--vertex");
    callbacks?.onStderr?.("[skillRunner] Using Google Vertex AI backend\n");
  }

  // Pass --model from config for resume sessions (Issue #626)
  // Always pass --model explicitly — CLI default may differ from expected 'sonnet'
  const defaultModel = getDefaultModel(workspaceRoot);
  if (defaultModel) {
    args.push("--model", defaultModel);
  }

  // Pass --fallback-model from config for resume sessions (Issue #626). When the
  // resumed run is on Fable, default the fallback to Opus (separate Max-plan
  // bucket) so a Fable usage-limit degrades gracefully.
  const fallbackModel = resolveFallbackModel(defaultModel, getFallbackModel(workspaceRoot));
  if (fallbackModel) {
    args.push("--fallback-model", fallbackModel);
  }

  // Spawn Claude CLI with stdin pipe
  const proc = spawnClaude(
    args,
    workspaceRoot,
    { ...stageInheritedEnv("claude"), ...stageCIEnv() },
    callbacks?.onStderr
  );

  // Send the response and close stdin
  if (proc.stdin) {
    proc.stdin.write(response);
    proc.stdin.end();
  }

  const processKey = `resume-${sessionId}`;

  // Token accumulator for this resume.
  // Issue #3228: resume sessions are Claude-only; pass adapter='claude' and
  // the resolved default model so getTotal() emits a costSource label even
  // though the native path is the only branch that fires here.
  const tokenAccumulator = new TokenAccumulator("claude", defaultModel ?? "sonnet");
  // Live in-stage estimator for the resume path (#233), mirroring the main
  // stage path — fed only by `assistant` incrementalUsage, reconciled by the
  // terminal `result` total. See LiveStageEstimator's class doc.
  const liveEstimator = new LiveStageEstimator("claude", defaultModel ?? "sonnet");
  const PROGRESS_EMIT_CADENCE_MS = 5000;
  let lastProgressEmitMs = -PROGRESS_EMIT_CADENCE_MS;
  // Latest tool step for the progress tick's activity line (#3455).
  let latestToolStep: string | undefined;
  let stdoutBuffer = "";
  let capturedSessionId: string | undefined;

  // Served-model attribution (#91) — a resumed session can hit the CLI's
  // refusal fallback too; track it the same way as the main stage path.
  let servedModel: string | undefined;
  let modelRefusalFallback: SkillRunResult["modelRefusalFallback"];
  const observeServedModel = (parsed: ReturnType<typeof parseStreamJsonLine>): void => {
    if (!parsed) return;
    if (parsed.modelRefusalFallback && !modelRefusalFallback) {
      modelRefusalFallback = parsed.modelRefusalFallback;
      callbacks?.onStderr?.(
        `[skillRunner] claude CLI model_refusal_fallback (resume): ${parsed.modelRefusalFallback.originalModel} → ` +
          `${parsed.modelRefusalFallback.fallbackModel} (category ${parsed.modelRefusalFallback.category ?? "unknown"}) (#91)\n`
      );
    }
    if (parsed.model && parsed.model !== servedModel) {
      servedModel = parsed.model;
      tokenAccumulator.setModel(parsed.model);
      liveEstimator.setModel(parsed.model);
    }
  };

  const observePluginGate = (parsed: ReturnType<typeof parseStreamJsonLine>): boolean => {
    const stop = pluginGate.observe(parsed);
    const notice = pluginGate.takeNotice();
    if (notice) {
      callbacks?.onStderr?.(`${notice}\n`);
    }
    if (stop) {
      stopClaudeForPluginGate(proc, callbacks?.onStderr);
    }
    return stop;
  };

  // Handle stdout
  proc.stdout?.on("data", (data: Buffer) => {
    const text = data.toString();
    callbacks?.onStdout?.(text);

    stdoutBuffer += text;
    const lines = stdoutBuffer.split("\n");
    stdoutBuffer = lines.pop() ?? "";

    for (const line of lines) {
      const parsed = parseStreamJsonLine(line);
      if (pluginGate.stopped || observePluginGate(parsed)) {
        continue;
      }
      observeServedModel(parsed);
      if (parsed?.usage) {
        tokenAccumulator.add(parsed.usage);
        callbacks?.onTokenUsage?.(tokenAccumulator.getTotal());
      }
      // Live in-stage estimate (#233) — same separation as the main path:
      // assistant incrementalUsage feeds the estimator only, throttled >=5s.
      if (parsed?.incrementalUsage) {
        liveEstimator.observe(parsed.incrementalUsage);
        const nowMs = Date.now();
        if (nowMs - lastProgressEmitMs >= PROGRESS_EMIT_CADENCE_MS) {
          lastProgressEmitMs = nowMs;
          callbacks?.onStageProgress?.(liveEstimator.estimate(), latestToolStep);
        }
      }
      if (parsed?.sessionId) {
        capturedSessionId = parsed.sessionId;
        handle.sessionId = capturedSessionId;
        callbacks?.onSessionId?.(capturedSessionId);
      }
      // The resume path is the FIFTH consumer of the singular shape and was not
      // named on #169 — it turned up by sweeping for remaining readers, the
      // question none of the three prior fixes asked. Same normaliser, so it
      // cannot drift from the others again.
      for (const { name, input, id } of collectToolCalls(parsed)) {
        latestToolStep = toolStepActivity(name, input) || latestToolStep;
        callbacks?.onToolUse?.(name, input, id);
      }
    }
  });

  // Handle stderr
  proc.stderr?.on("data", (data: Buffer) => {
    callbacks?.onStderr?.(data.toString());
  });

  // Handle completion
  proc.on("close", (exitCode) => {
    if (stdoutBuffer && !pluginGate.stopped) {
      const parsed = parseStreamJsonLine(stdoutBuffer);
      observePluginGate(parsed);
      observeServedModel(parsed);
      if (parsed?.usage) {
        tokenAccumulator.add(parsed.usage);
        callbacks?.onTokenUsage?.(tokenAccumulator.getTotal());
      }
      if (parsed?.sessionId && !capturedSessionId) {
        capturedSessionId = parsed.sessionId;
        handle.sessionId = capturedSessionId;
        callbacks?.onSessionId?.(capturedSessionId);
      }
    }

    // Same booking decision as the main stage path (#296): fall back to the
    // live estimate when a mid-flight kill left the accumulator empty, so a
    // resumed session that is cancelled still books its real burn.
    const bookedUsage = resolveStageBookedUsage(tokenAccumulator, liveEstimator);
    activeProcesses.delete(processKey);
    callbacks?.onComplete?.({
      success: exitCode === 0 && !pluginGate.stopped,
      exitCode,
      ...(pluginGate.stopped ? { error: new Error(pluginGate.notice) } : {}),
      tokenUsage: bookedUsage?.usage,
      costEstimated: bookedUsage?.estimated || undefined,
      sessionId: capturedSessionId,
      // #91 served-model attribution (diverged-only, like the stage path).
      servedModel: servedModel && servedModel !== defaultModel ? servedModel : undefined,
      pluginVersion: pluginGate.version,
      modelRefusalFallback,
    });
  });

  // Handle error
  proc.on("error", (error) => {
    activeProcesses.delete(processKey);
    callbacks?.onError?.(error);
    callbacks?.onComplete?.({
      success: false,
      exitCode: null,
      error,
    });
  });

  const handle: SkillProcessHandle = {
    process: proc,
    stage: "issue-pickup", // Placeholder - caller should update
    kill: () => {
      proc.kill("SIGTERM");
      activeProcesses.delete(processKey);
    },
  };

  activeProcesses.set(processKey, handle);
  return handle;
}

/**
 * Get session ID from the most recently completed or active process
 * Used to find the session to resume for AskUserQuestion
 */
export function getLastSessionId(): string | undefined {
  // Check active processes first
  for (const handle of activeProcesses.values()) {
    if (handle.sessionId) {
      return handle.sessionId;
    }
  }
  return undefined;
}

/**
 * Check if any process is currently running
 */
export function hasActiveProcess(): boolean {
  return activeProcesses.size > 0;
}

/**
 * Get the active interactive process handle (Issue #497)
 *
 * Returns the currently active interactive process handle if one exists.
 * Interactive processes have open stdin and support mid-execution user input.
 *
 * @returns The active interactive process handle, or null if no interactive process is running
 *
 * @example
 * ```typescript
 * const handle = getActiveInteractiveProcess();
 * if (handle) {
 *   handle.writeToStdin?.("Hello from user");
 * }
 * ```
 *
 * @see runStageSkillInteractive
 */
export function getActiveInteractiveProcess(): SkillProcessHandle | null {
  for (const handle of activeProcesses.values()) {
    if (handle.isInteractive) {
      return handle;
    }
  }
  return null;
}

/**
 * Send input to active process (DEPRECATED - use resumeSessionWithResponse)
 *
 * NOTE: With Claude CLI `-p` mode, stdin must be closed (stdin.end()) for
 * the process to start. This means mid-execution messaging is not supported
 * via stdin. Use `resumeSessionWithResponse()` for AskUserQuestion flows
 * which spawns a new process with `--resume`.
 *
 * This function exists for backward compatibility and will always return
 * false since stdin is closed immediately after the initial prompt.
 *
 * @deprecated Use resumeSessionWithResponse() for AskUserQuestion responses
 */
export function sendInputToActiveProcess(input: string): boolean {
  warnStageDiagnostic(
    "[skillRunner] sendInputToActiveProcess is deprecated. " +
      "Use resumeSessionWithResponse() with session_id for follow-up messages. " +
      `Attempted input: "${input.substring(0, 50)}..."`
  );

  // Attempt to write anyway - this will fail if stdin is closed
  for (const handle of activeProcesses.values()) {
    if (handle.process && handle.process.stdin && !handle.process.stdin.destroyed) {
      try {
        handle.process.stdin.write(input + "\n");
        return true;
      } catch {
        return false;
      }
    }
  }
  return false;
}

/**
 * Run a pipeline stage skill via Claude Code CLI in interactive mode.
 *
 * Unlike headless mode, interactive mode:
 * - Does NOT use the -p flag
 * - Does NOT close stdin after writing the prompt
 * - Does NOT produce stream-json output (no token tracking)
 * - Supports mid-execution user input via writeToInteractiveProcess()
 *
 * Interactive mode is intended for single-stage exploratory execution where
 * the user may want to ask questions or provide clarifications mid-execution.
 *
 * **IMPORTANT**: Interactive mode is NOT supported for:
 * - Multi-stage pipelines (use headless mode)
 * - Batch processing (use headless mode)
 *
 * @param stage - The pipeline stage to run
 * @param issueNumber - The issue number (required for most stages)
 * @param callbacks - Callbacks for streaming output (note: onTokenUsage will not fire)
 * @returns Handle to control the process, with writeToStdin for follow-up messages
 *
 * @see runStageSkillHeadless for headless mode (automated pipelines)
 * @see docs/INTERACTIVE_MODE.md for architecture
 * @see Issue #495
 */
/**
 * A single safe token: command names, absolute paths, and model ids only.
 * Anything with whitespace or shell metacharacters (`;`, `|`, `$`, backtick,
 * `&`, quotes, …) is rejected. The launch no longer goes through a shell
 * (#2321), but `.nightgauge/config.yaml` is untrusted on a cloned repo, so the
 * configured command and model are still held to one plain token.
 */
const CODEX_SAFE_TOKEN = /^[A-Za-z0-9._/-]+$/;

/** Linux caps one argv string at 32 pages (MAX_ARG_STRLEN), NUL included. */
export const LINUX_MAX_ARG_STRLEN = 131072;
/** macOS caps argv plus the environment together (ARG_MAX), with no per-string cap. */
export const DARWIN_ARG_MAX = 1048576;
/** Room left for the executable path, the other arguments and pointer overhead. */
const ARG_HEADROOM_BYTES = 16384;

/** Bytes the environment takes from ARG_MAX: each `KEY=value` plus its NUL. */
export function environmentArgBytes(env: NodeJS.ProcessEnv = process.env): number {
  let total = 0;
  for (const [key, value] of Object.entries(env)) {
    if (value !== undefined) total += Buffer.byteLength(`${key}=${value}`) + 1;
  }
  return total;
}

/**
 * The largest prompt, in UTF-8 bytes, that can be passed to Codex as one argv
 * string on `platform` (#2321). Linux's limit is per string; macOS's is the
 * whole argv and environment together, so it shrinks as the environment grows.
 */
export function codexPromptArgLimit(platform: NodeJS.Platform, envBytes: number): number {
  if (platform === "linux") return LINUX_MAX_ARG_STRLEN - 1;
  // darwin, and the conservative default for anything else.
  return Math.max(0, DARWIN_ARG_MAX - envBytes - ARG_HEADROOM_BYTES);
}

export interface CodexInteractiveLaunch {
  /** The Codex executable; VS Code starts it directly, with no shell. */
  shellPath: string;
  /** argv after the executable: the model flag, then the prompt or its seed. */
  shellArgs: string[];
  /**
   * Set only when the prompt was over the platform's argument limit: the
   * prompt goes in this file, and the argument tells Codex to read it.
   */
  promptFile?: { path: string; content: string };
}

/**
 * Build the argv that launches the Codex TUI seeded with a stage prompt
 * (#2321). There is no shell string: VS Code starts `codexCmd`
 * directly with these arguments, so a markdown prompt full of backticks, `$`
 * and quotes is one argument, byte for byte, and needs no encoding.
 *
 * A prompt over the platform's argument limit (Linux allows 128 KiB per
 * argument, and the pr-merge prompt is larger) cannot go in argv. Codex then
 * gets a short instruction to read the prompt from `oversizePromptPath`, a
 * plain markdown file the caller writes and removes; Codex reads it with its
 * own file tool. Nothing is decoded and nothing is executed from it.
 *
 * Exported for unit testing.
 */
export function buildCodexInteractiveLaunch(
  codexCmd: string,
  model: string | undefined,
  prompt: string,
  options: {
    platform?: NodeJS.Platform;
    envBytes?: number;
    oversizePromptPath?: string;
  } = {}
): CodexInteractiveLaunch {
  if (!CODEX_SAFE_TOKEN.test(codexCmd)) {
    throw new Error(
      `Unsafe Codex CLI command "${codexCmd}" — only a single command name or ` +
        "absolute path (no spaces or shell metacharacters) is allowed."
    );
  }
  // model is already validated against the closed Codex model set upstream; this
  // is defense-in-depth — drop a malformed value rather than pass it.
  const modelArgs = model && CODEX_SAFE_TOKEN.test(model) ? ["--model", model] : [];

  const limit = codexPromptArgLimit(
    options.platform ?? process.platform,
    options.envBytes ?? environmentArgBytes()
  );
  if (Buffer.byteLength(prompt, "utf-8") <= limit) {
    return { shellPath: codexCmd, shellArgs: [...modelArgs, prompt] };
  }

  const promptPath = options.oversizePromptPath;
  if (!promptPath) {
    throw new Error(
      `Codex prompt is ${Buffer.byteLength(prompt, "utf-8")} bytes, over the ${limit}-byte ` +
        "argument limit, and no prompt file path was given."
    );
  }
  const seed =
    `Your instructions for this pipeline stage are in the file ${promptPath}. ` +
    "They are too long to pass on the command line. Read that whole file before doing " +
    "anything else, then carry out the instructions in it as your task.";
  return {
    shellPath: codexCmd,
    shellArgs: [...modelArgs, seed],
    promptFile: { path: promptPath, content: prompt },
  };
}

/**
 * The slice of `vscode.window` shell integration adds after the pinned
 * `@types/vscode` floor (#431). Optional: the producer feature-checks it.
 */
interface ShellIntegrationWindow {
  onDidEndTerminalShellExecution?: (
    listener: (e: { terminal: vscode.Terminal }) => void
  ) => vscode.Disposable;
}

/**
 * Launch the Codex interactive TUI for a stage in a VSCode terminal.
 *
 * Codex's interactive mode is a full-screen terminal UI, so — unlike Claude's
 * piped-stdio interactive path — it must run in a real terminal where the user
 * drives the conversation directly. The assembled stage prompt seeds the first
 * turn. AGENTS.md steering (#4028) and MCP servers (#4025) are provisioned first
 * so the interactive session has the same context a headless Codex stage gets.
 *
 * The prompt is one argv string to the Codex executable, which VS Code starts
 * directly (`shellPath`/`shellArgs`), so no shell parses it (#2321). A prompt
 * over the platform's argument limit is written to a plain file Codex is told
 * to read; see buildCodexInteractiveLaunch.
 */
function launchCodexInteractiveTerminal(
  stage: PipelineStage,
  issueNumber: number | undefined,
  prompt: string,
  workspaceRoot: string,
  callbacks?: SkillRunCallbacks
): SkillProcessHandle {
  // Namespace the key like the Claude interactive path so an interactive Codex
  // run and a headless run of the same stage+issue can't clobber each other's
  // activeProcesses registration.
  const processKey = `interactive-${stage}-${issueNumber ?? "no-issue"}`;
  const errText = (e: unknown): string => (e instanceof Error ? e.message : String(e));

  // Validate the configured Codex CLI command BEFORE any side effects: it
  // becomes the terminal's executable, and `.nightgauge/config.yaml` is
  // untrusted on a cloned repo, so an unsafe value must abort the launch.
  const codexCmd = getCodexCliCommand(workspaceRoot);
  if (!CODEX_SAFE_TOKEN.test(codexCmd)) {
    const error = new Error(
      `Refusing to launch Codex: configured codex CLI command "${codexCmd}" is not a ` +
        "single safe token (command name or absolute path). Fix codex.cli_command in config."
    );
    callbacks?.onError?.(error);
    callbacks?.onComplete?.({ success: false, exitCode: null, error });
    return {
      process: null as unknown as ChildProcess,
      stage,
      issueNumber,
      kill: () => {},
      isInteractive: true,
    };
  }

  // Resolve + validate the Codex model (#4021 parity). A bad configured model
  // throws (closed policy) — fall back to Codex's own default rather than
  // blocking the interactive launch.
  let model: string | undefined;
  try {
    const validated = validateModelForAdapter("codex", getCodexModel(workspaceRoot)).model;
    if (validated) {
      model = validated;
      callbacks?.onStderr?.(`[skillRunner] Codex model: ${validated}\n`);
    }
  } catch (e) {
    callbacks?.onStderr?.(
      `[skillRunner] Codex model validation failed (${errText(e)}); using Codex default\n`
    );
  }

  // Provision provider-aware steering + MCP so the interactive session matches a
  // headless Codex stage. Both self-guard by adapter and are best-effort.
  try {
    new CodexContextGenerator().generateSync({
      projectRoot: workspaceRoot,
      stage,
      issueNumber: issueNumber ?? 0,
      adapter: "codex",
    });
  } catch (e) {
    callbacks?.onStderr?.(`[skillRunner] Warning: AGENTS.md provisioning failed: ${errText(e)}\n`);
  }
  try {
    new CodexMcpProvisioner().provisionSync({ workspaceRoot, adapter: "codex" });
  } catch (e) {
    callbacks?.onStderr?.(`[skillRunner] Warning: Codex MCP provisioning failed: ${errText(e)}\n`);
  }

  // Build the argv (codexCmd was resolved + validated above, before any side
  // effects). Only a prompt over the argument limit is written to a file.
  const launch = buildCodexInteractiveLaunch(codexCmd, model, prompt, {
    oversizePromptPath: path.join(os.tmpdir(), `codex-interactive-${randomUUID()}.md`),
  });
  const promptFile = launch.promptFile?.path;
  if (launch.promptFile) {
    try {
      fs.writeFileSync(launch.promptFile.path, launch.promptFile.content, {
        encoding: "utf-8",
        mode: 0o600,
      });
    } catch (e) {
      const error = new Error(`Failed to write Codex interactive prompt file: ${errText(e)}`);
      callbacks?.onError?.(error);
      callbacks?.onComplete?.({ success: false, exitCode: null, error });
      return {
        process: null as unknown as ChildProcess,
        stage,
        issueNumber,
        kill: () => {},
        isInteractive: true,
      };
    }
  }

  const terminalName = issueNumber ? `Codex: Issue #${issueNumber} (${stage})` : `Codex: ${stage}`;
  // shellPath/shellArgs: VS Code starts Codex itself, so the terminal closes
  // when Codex exits and onDidCloseTerminal carries its exit code.
  const terminal = vscode.window.createTerminal({
    name: terminalName,
    cwd: workspaceRoot,
    // A terminal merges `env` over the editor's environment, so a withheld
    // credential is removed by naming it with a null value (#3406).
    env: { ...stageWithheldCredentialEnvNulls("codex"), ...resolveBinaryDiscoveryEnv() },
    shellPath: launch.shellPath,
    shellArgs: launch.shellArgs,
  });

  callbacks?.onStderr?.(
    `[skillRunner] Stage: ${stage} (interactive) | Adapter: codex | Launching TUI in "${terminalName}"\n`
  );
  if (promptFile) {
    callbacks?.onStderr?.(
      `[skillRunner] Prompt over the argument limit; Codex reads it from ${promptFile}\n`
    );
  }
  callbacks?.onMode?.("interactive");

  terminal.show(true);
  // Liveness producer (#431). The TUI is now visible: the first floor
  // checkpoint. The terminal holds no pid this host can report, so arms 1 and 4
  // are re-asserted only on real activity — this launch, each OutputWindow
  // relay below, and shell-execution-end events where the API exists.
  callbacks?.onStageAlive?.();

  let completed = false;
  let closeListener: vscode.Disposable | undefined;
  // Shell-integration events postdate the pinned `@types/vscode` floor, so the
  // API is feature-checked at runtime through a local structural type. Absent,
  // the floor checkpoints carry the stage alone — there is no third path.
  const shellWindow = vscode.window as unknown as ShellIntegrationWindow;
  const shellExecListener: vscode.Disposable | undefined =
    typeof shellWindow.onDidEndTerminalShellExecution === "function"
      ? shellWindow.onDidEndTerminalShellExecution((e) => {
          if (e.terminal === terminal) callbacks?.onStageAlive?.();
        })
      : undefined;
  // `aborted` distinguishes an explicit kill()/abort from a natural terminal
  // close: an aborted stage must report success:false, never completeStage.
  const finish = (exitCode: number | null, aborted = false): void => {
    if (completed) return;
    completed = true;
    closeListener?.dispose();
    shellExecListener?.dispose();
    activeProcesses.delete(processKey);
    // Strip the AGENTS.md managed block now that the interactive session ended.
    try {
      new CodexContextGenerator().cleanupSync(workspaceRoot);
    } catch {
      /* best-effort */
    }
    // Remove the oversize prompt file, if one was written. Codex has exited,
    // so nothing still needs to read it.
    if (promptFile) {
      try {
        fs.unlinkSync(promptFile);
      } catch {
        /* already gone */
      }
    }
    // Interactive mode is user-driven: a clean (0 / unknown) exit is success; a
    // non-zero exit, or an explicit abort, is a failure.
    callbacks?.onComplete?.({
      success: !aborted && (exitCode === 0 || exitCode === null),
      exitCode,
      error: aborted ? new Error("Codex interactive session aborted") : undefined,
    });
  };

  // Codex is the terminal's own process, so the terminal closes when Codex
  // exits and this fires with Codex's exit code.
  closeListener = vscode.window.onDidCloseTerminal((closed) => {
    if (closed === terminal) {
      finish(closed.exitStatus?.code ?? null);
    }
  });

  const handle: SkillProcessHandle = {
    process: null as unknown as ChildProcess,
    stage,
    issueNumber,
    isInteractive: true,
    kill: () => {
      closeListener?.dispose();
      try {
        terminal.dispose();
      } catch {
        /* already disposed */
      }
      finish(null, true);
    },
    // The user types directly in the TUI; expose sendText so the OutputWindow
    // relay can still forward a line into the terminal when invoked.
    writeToStdin: (message: string): boolean => {
      try {
        terminal.sendText(message);
        callbacks?.onStageAlive?.();
        return true;
      } catch {
        return false;
      }
    },
  };

  activeProcesses.set(processKey, handle);
  return handle;
}

export function runStageSkillInteractive(
  stage: PipelineStage,
  issueNumber?: number,
  callbacks?: SkillRunCallbacks
): SkillProcessHandle {
  let workspaceRoot: string | undefined;
  try {
    const contextLoader = RepositoryContextLoader.getInstance();
    if (contextLoader.getCurrentRepository()) {
      workspaceRoot = contextLoader.getWorkingDirectory();
    }
  } catch {
    // Context loader unavailable (e.g., test environment without full VSCode API)
  }
  workspaceRoot ??= vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;

  if (!workspaceRoot) {
    const error = new Error("No workspace folder open");
    callbacks?.onError?.(error);
    callbacks?.onComplete?.({ success: false, exitCode: null, error });

    return {
      process: null as unknown as ChildProcess,
      stage,
      issueNumber,
      kill: () => {},
      isInteractive: true,
    };
  }

  // Compose the skill through the one composer (#78/#79), same as headless.
  //
  // No `--model` here, and that is the honest answer rather than a gap: this
  // path spawns `claude` WITHOUT a `--model` flag, so the model that runs is
  // whatever the user's own session resolves to — a value this process does
  // not know and must not invent. An empty model matches no overlay key and
  // renders base-only, which ADR 016 §2 defines as the fail-open result.
  let skillData: RenderedSkill;
  try {
    skillData = renderSkill(stage, undefined, undefined, false, workspaceRoot);
    callbacks?.onStderr?.(`[skillRunner] skill_path=${skillData.skillPath}\n`);
  } catch (err) {
    const error = err instanceof Error ? err : new Error(String(err));
    callbacks?.onError?.(error);
    callbacks?.onComplete?.({ success: false, exitCode: null, error });

    return {
      process: null as unknown as ChildProcess,
      stage,
      issueNumber,
      kill: () => {},
      isInteractive: true,
    };
  }
  // Build the prompt (reuse existing infrastructure)
  const prompt = buildSkillPrompt(stage, skillData.content, issueNumber, skillData.skillDir);

  // Interactive mode intentionally uses the global adapter lookup, not
  // `resolveStageAdapter`. Per-stage adapter routing (Issue #3223) is
  // headless-only because the user steers a single stage at a time
  // interactively and picks the adapter implicitly via "Switch Execution
  // Adapter". Lifting per-stage routing into interactive mode is a separate
  // issue if ever wanted; this asymmetry is by design.
  const adapter = getExecutionAdapter(workspaceRoot);
  const prereqError = validateAdapterPrerequisites(adapter, workspaceRoot, "interactive");
  if (prereqError) {
    const error = new Error(prereqError);
    callbacks?.onError?.(error);
    callbacks?.onComplete?.({ success: false, exitCode: null, error });
    return {
      process: null as unknown as ChildProcess,
      stage,
      issueNumber,
      kill: () => {},
      isInteractive: true,
    };
  }

  // Codex interactive mode launches the Codex TUI in a VSCode terminal seeded
  // with the stage prompt. Codex's interactive mode is a full-screen TUI
  // — unlike Claude's piped-stdio interactive — so it needs a real terminal and
  // the user drives the conversation directly there. Returns early on this path.
  if (adapter === "codex") {
    return launchCodexInteractiveTerminal(stage, issueNumber, prompt, workspaceRoot, callbacks);
  }

  // Estimate token count (~4 chars per token for English text)
  const interactiveTokens = Math.ceil(prompt.length / 4);
  const interactiveTokenLabel =
    interactiveTokens > 1000
      ? `${(interactiveTokens / 1000).toFixed(1)}K`
      : String(interactiveTokens);

  // Consolidated metadata line (Issue #795)
  callbacks?.onStderr?.(
    `[skillRunner] Stage: ${stage} (interactive) | Adapter: ${adapter} | Prompt: ~${interactiveTokenLabel} tokens\n`
  );

  // Emit interactive mode (Issue #496)
  callbacks?.onMode?.("interactive");

  // In interactive mode, AskUserQuestion IS allowed since stdin stays open
  // and the user can respond via writeToStdin()
  // Merge MCP tools: stage config overrides frontmatter; global merges in (Issue #1725, #1726)
  const interactiveConfigMcpTools = getMcpToolsConfig(workspaceRoot, stage);
  const interactiveStageMcpTools = getStageMcpTools(workspaceRoot, stage);
  const interactiveBaseMcpTools =
    interactiveStageMcpTools.length > 0 ? interactiveStageMcpTools : skillData.mcpTools;
  const interactiveMergedMcpTools = Array.from(
    new Set([...interactiveBaseMcpTools, ...interactiveConfigMcpTools])
  );
  const interactiveResolvedMcpTools = resolveMcpTools(interactiveMergedMcpTools, workspaceRoot);

  if (interactiveResolvedMcpTools.length > 0) {
    callbacks?.onStderr?.(`[skillRunner] MCP tools: ${interactiveResolvedMcpTools.join(", ")}\n`);
  }

  const allInteractiveAllowedTools = [...skillData.allowedTools, ...interactiveResolvedMcpTools];

  // Get auth provider from config (Issue #511)
  const authProvider = getAuthProvider(workspaceRoot);

  const interactiveKnowledgeDir = stageKnowledgeDir(workspaceRoot);

  // Build CLI arguments for interactive mode
  // NO -p flag (keeps stdin open for conversation)
  // NO --output-format stream-json (raw text output)
  // NO --no-session-persistence (session can persist for multi-turn)
  const args = [
    "--verbose",
    "--allowedTools",
    allInteractiveAllowedTools.join(","),
    ...claudeSkillsDirArgs(skillData.skillPath, workspaceRoot),
    ...claudeKnowledgeDirArgs(interactiveKnowledgeDir),
    // No stream here, so this path passes the flag with no init check (#2723).
    ...claudePluginDirArgs(resolveClaudePlugin().dir),
  ];

  // Add backend-specific flag based on auth_provider config (Issue #511)
  // Default behavior ('max') requires no additional flag
  if (authProvider === "bedrock") {
    args.push("--bedrock");
  } else if (authProvider === "vertex") {
    args.push("--vertex");
  }

  // Load auto-accept configuration (same as headless)
  const autoAcceptEnv = loadAutoAcceptConfigSync(workspaceRoot, stage);

  // Log optional config details
  if (authProvider !== "max") {
    callbacks?.onStderr?.(
      `[skillRunner] Using ${authProvider === "bedrock" ? "AWS Bedrock" : "Google Vertex AI"} backend\n`
    );
  }
  if (autoAcceptEnv.NIGHTGAUGE_AUTO_ACCEPT_PERMISSIONS === "true") {
    callbacks?.onStderr?.("[skillRunner] Auto-accept permissions: ENABLED\n");
  }

  // Spawn Claude CLI WITHOUT -p flag for interactive mode
  const proc = spawnClaude(
    args,
    workspaceRoot,
    {
      ...interactiveKnowledgeEnv(stageInheritedEnv("claude"), interactiveKnowledgeDir),
      ...autoAcceptEnv,
    },
    callbacks?.onStderr
  );

  // ADR-017 §7.2, the same contract the headless spawn honours: surface the
  // stage child's pid synchronously and exactly once, so this attempt's single
  // `running` transition can carry it.
  //
  // An interactive stage NEEDS this arm more than a headless one, not less.
  // Its traffic profile is one `running` transition and then nothing until the
  // stage ends — a conversation emits no token stream — so after 30 minutes the
  // lease (arm 1) is stale, nothing has persisted since that transition (arm 4
  // is stale), it is not a scheduler run (arm 2) and the startup grace is long
  // gone (arm 5). Without a pid the reconciler sees a live session as an orphan
  // and closes it: terminal pipeline_done(success=false), snapshot removed,
  // the run's stages and cost lost (C18).
  if (proc.pid) {
    callbacks?.onStageChildSpawned?.(proc.pid);
  }

  // Write the initial prompt to stdin
  // IMPORTANT: Do NOT call stdin.end() - keep it open for user input
  if (proc.stdin) {
    proc.stdin.write(prompt);
    // Note: NO stdin.end() - this is the key difference from headless mode
  } else {
    const error = new Error("Failed to get stdin pipe for Claude CLI");
    callbacks?.onError?.(error);
  }

  const processKey = `interactive-${stage}-${issueNumber ?? "no-issue"}`;

  // Set up inactivity timeout
  let inactivityTimeout: NodeJS.Timeout | null = null;

  const resetInactivityTimeout = () => {
    if (inactivityTimeout) {
      clearTimeout(inactivityTimeout);
    }
    inactivityTimeout = setTimeout(() => {
      callbacks?.onStderr?.(
        `[skillRunner] Interactive process timed out after ${INTERACTIVE_TIMEOUT_MS / 60000} minutes of inactivity\n`
      );
      handle.kill();
    }, INTERACTIVE_TIMEOUT_MS);
  };

  // Start the inactivity timer
  resetInactivityTimeout();

  // Handle stdout - raw text output (no stream-json parsing)
  proc.stdout?.on("data", (data: Buffer) => {
    const text = data.toString();
    callbacks?.onStdout?.(text);
    // Reset inactivity timeout on output
    resetInactivityTimeout();
  });

  // Handle stderr
  proc.stderr?.on("data", (data: Buffer) => {
    const text = data.toString();
    callbacks?.onStderr?.(text);
    // Reset inactivity timeout on output
    resetInactivityTimeout();
  });

  // Handle process completion
  proc.on("close", (exitCode) => {
    if (inactivityTimeout) {
      clearTimeout(inactivityTimeout);
    }
    activeProcesses.delete(processKey);
    callbacks?.onComplete?.({
      success: exitCode === 0,
      exitCode,
      // No token usage in interactive mode
      tokenUsage: undefined,
    });
  });

  // Handle process error
  proc.on("error", (error) => {
    if (inactivityTimeout) {
      clearTimeout(inactivityTimeout);
    }
    activeProcesses.delete(processKey);
    callbacks?.onError?.(error);
    callbacks?.onComplete?.({
      success: false,
      exitCode: null,
      error,
    });
  });

  // Create the handle with interactive-specific methods
  const handle: SkillProcessHandle = {
    process: proc,
    stage,
    issueNumber,
    isInteractive: true,
    kill: () => {
      if (inactivityTimeout) {
        clearTimeout(inactivityTimeout);
      }
      proc.kill("SIGTERM");
      activeProcesses.delete(processKey);
    },
    writeToStdin: (message: string): boolean => {
      if (!proc.stdin || proc.stdin.destroyed) {
        return false;
      }
      try {
        proc.stdin.write(message + "\n");
        // Reset inactivity timeout on user input
        resetInactivityTimeout();
        return true;
      } catch {
        return false;
      }
    },
  };

  activeProcesses.set(processKey, handle);
  return handle;
}

/**
 * Write a follow-up message to an interactive process's stdin.
 *
 * Only works for interactive processes (created via runStageSkillInteractive).
 * Headless processes have closed stdin and will reject writes.
 *
 * @param handle - The process handle from runStageSkillInteractive
 * @param message - The message to send
 * @returns true if write succeeded, false if stdin unavailable
 *
 * @see runStageSkillInteractive
 * @see Issue #495
 */
export function writeToInteractiveProcess(handle: SkillProcessHandle, message: string): boolean {
  // Validate this is an interactive process
  if (!handle.isInteractive) {
    warnStageDiagnostic(
      "[skillRunner] writeToInteractiveProcess called on non-interactive process. " +
        "Use runStageSkillInteractive() to create an interactive process."
    );
    return false;
  }

  // Use the handle's writeToStdin method
  if (handle.writeToStdin) {
    return handle.writeToStdin(message);
  }

  // Fallback: try direct write
  if (handle.process && handle.process.stdin && !handle.process.stdin.destroyed) {
    try {
      handle.process.stdin.write(message + "\n");
      return true;
    } catch {
      return false;
    }
  }

  return false;
}

/**
 * Check if a process is interactive
 *
 * @param handle - The process handle to check
 * @returns true if the process is interactive
 */
export function isInteractiveProcess(handle: SkillProcessHandle): boolean {
  return handle.isInteractive === true;
}
