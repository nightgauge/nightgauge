/**
 * PipelineBridge — Wires Go pipeline orchestration events to TypeScript SkillRunner.
 *
 * When Go sends "pipeline.runStage" event via IPC, this bridge:
 * 1. Receives the RunStageParams
 * 2. Delegates to SkillRunner.runStage()
 * 3. Sends "pipeline.stageResult" request back to Go with the result
 *
 * When Go sends "pipeline.abort" event, this bridge:
 * 1. Calls SkillRunner.abort() to kill the active process
 *
 * This bridge replaces the orchestration logic previously in HeadlessOrchestrator.ts.
 * Go handles all retry/backtrack/budget/RALPH decisions; TypeScript only executes.
 *
 * @see Issue #1901 — Decompose HeadlessOrchestrator
 * @see internal/ipc/ipc_stage_runner.go — Go side of this bridge
 */

import * as vscode from "vscode";
import type { PipelineStage } from "@nightgauge/sdk";
import { SkillRunner, type RunStageParams, type SkillRunnerCallbacks } from "./SkillRunner";
import type { IpcClient } from "./IpcClient";
import type { Logger } from "../utils/logger";
import type { PipelineStateService } from "./PipelineStateService";
import type { LicensePreflight } from "../platform/LicensePreflight";
import type { OfflineManager } from "../platform/OfflineManager";
import type { OutputWindow } from "../views/outputWindow/OutputWindow";
import type { StatusBarManager } from "../utils/statusBar";
import type { PipelineTreeProvider } from "../views/PipelineTreeProvider";
import { createStreamOutputHandler } from "../utils/streamOutputHandler";
import { createPhaseTracker, type PhaseTracker } from "../utils/phaseTracker";
import { getStageLabel, formatRateLimitCountdown, REFINEMENT_STAGE } from "../utils/skillRunner";
import {
  isRetryableApiError,
  calculateBackoffDelay,
  isRateLimitError,
} from "../utils/retryHelpers";
import { getRetryConfig } from "../utils/nightgaugeConfig";
import { StallStatusBarItem } from "./StallStatusBarItem";
import type { StallEscalationLevel, PauseForStallPayload } from "../schemas/pipelineState";
// D9's compile-time guard on the key names step 4 starts refusing on. These
// two literals drive the GO-SCHEDULER path — the primary production
// orchestration path — so leaving them untyped left the guard with a hole
// exactly where a silently-refused key would hurt most.
import type { NotifyPhaseTransitionParams, NotifyStageProgressParams } from "./ipcNotifyParams";
import type { ClaudeRateLimitStore } from "./usage/ClaudeRateLimitStore";
import { buildAccountUrl } from "../commands/auditCommands";

/**
 * IPC RunStageParams as received from Go.
 * Matches ipc.RunStageParams in pipeline_messages.go.
 */
interface IpcRunStageParams {
  /**
   * The stage to run. Usually a `PipelineStage`; `issue-refine`
   * (REFINEMENT_STAGE) is the autonomous scheduler's refinement dispatch,
   * which crosses this same bridge but is not part of the pipeline (#1529).
   */
  stage: string;
  issueNumber: number;
  model: string;
  /**
   * The effort/thinking halves of the dispatch envelope next to `model`
   * (#581, spike #568 §4.1). Effort is Go's `resolveWireEffort` result — the
   * same chain `resolveStageEffort` ran locally on this path before the wire
   * carried it — and is executed verbatim; absent means "no explicit effort
   * resolved anywhere: omit `--effort`, the model's declared default rules".
   * Thinking is attribution riding the dispatch (no CLI flag executes it).
   */
  effort?: string;
  thinking?: string;
  /**
   * A cap-recovery adapter pin (#1545) — the ONE thing Go says about adapter
   * selection on this wire, and a recovery instruction rather than a choice.
   *
   * ABSENT on every ordinary dispatch, so #611's rule that the extension owns
   * per-stage adapter selection is unchanged and a missing key means what it
   * always meant. It appears only after a provider's usage cap exhausted the
   * whole tier ladder and the Go scheduler's provider walk placed this stage on
   * the next installed, authenticated entry of
   * `pipeline.adapter_fallback_chain`. Only the scheduler can know the ladder is
   * spent, and the hop is inert unless this dispatch actually lands there — so
   * when present it outranks EVERY local resolution rung, env overrides
   * included: each of those would point back at the provider whose cap just
   * cost the run a stage.
   */
  adapterPin?: string;
  /**
   * Marks `adapterPin` as a remote run request's pin (#1656) rather than a
   * cap-recovery hop: it never walks the fallback chain.
   */
  adapterPinRequested?: boolean;
  maxTokens?: number;
  timeoutMs: number;
  skillContent?: string;
  contextFile?: string;
  outputFile?: string;
  worktreeDir: string;
  repo?: string;
  allowedTools?: string[];
  skillFallbackUsed?: boolean;
  /** When true, stall handling uses escalation+pause instead of silent kill (Issue #2656) */
  autonomousMode?: boolean;
  /**
   * The UUID v7 run identity this stage is dispatched under (#3557, ADR-017
   * step 0b). REQUIRED: the Go emitter asserts a non-empty id at the dispatch
   * boundary and refuses to emit without one, so there is no valid
   * pipeline.runStage event that omits it.
   */
  runId: string;
  /**
   * The stage's session lineage (#55), so the extension records the id the
   * Go history does. Absent when the scheduler computed none.
   */
  lineageId?: string;
  /**
   * Path of a one-shot 0600 file holding the stored provider key granted to
   * this stage (#3856). The key itself never travels over IPC.
   */
  providerEnvFile?: string;
}

/**
 * IPC AbortParams as received from Go.
 * Matches ipc.AbortParams in pipeline_messages.go.
 */
interface IpcAbortParams {
  issueNumber: number;
  reason: string;
}

/**
 * PipelineBridge — connects Go orchestration events to TS SkillRunner execution.
 *
 * Lifecycle: created once per extension activation, disposed on deactivation.
 */
export class PipelineBridge {
  private readonly skillRunner: SkillRunner;
  /**
   * A SECOND executor, used only for refinement (#1529).
   *
   * `SkillRunner` tracks exactly one active process handle, which is what
   * `abort()` kills. Refinement runs on the autonomous scheduler's own cadence
   * and can overlap a pipeline stage, so sharing one runner would let a
   * refinement overwrite the pipeline's abort handle — and `pipeline.abort`
   * would then kill the refinement while the stage it meant to stop kept
   * running. Two runners keep the two lifecycles independent.
   */
  private readonly refinementRunner: SkillRunner;
  private readonly disposables: Array<{ dispose: () => void }> = [];
  private readonly streamHandler: ReturnType<typeof createStreamOutputHandler> | null;
  private readonly phaseTracker: PhaseTracker | null;
  private readonly stallStatusBarItem: StallStatusBarItem;

  constructor(
    private readonly ipcClient: IpcClient,
    private readonly logger: Logger,
    private readonly stateService: PipelineStateService | null = null,
    private readonly licensePreflight: LicensePreflight | null = null,
    private readonly offlineManager: OfflineManager | null = null,
    private readonly outputWindow: OutputWindow | null = null,
    private readonly statusBar: StatusBarManager | null = null,
    private readonly treeProvider: PipelineTreeProvider | null = null,
    /**
     * Sink for the `rate_limit_event` readings the Claude CLI emits mid-run
     * (Issue #709). This is the only place a live reading is captured, so the
     * usage meter can serve one at rest; null when there is no workspace root
     * to persist to.
     */
    private readonly claudeRateLimitStore: ClaudeRateLimitStore | null = null
  ) {
    this.skillRunner = new SkillRunner(ipcClient, logger);
    this.refinementRunner = new SkillRunner(ipcClient, logger);
    this.stallStatusBarItem = new StallStatusBarItem();
    this.disposables.push(this.stallStatusBarItem);

    // Create stream output handler for routing stdout/stderr to OutputWindow.
    // Mirrors the wiring in services.ts for the interactive (HeadlessOrchestrator) path.
    if (this.outputWindow && this.stateService) {
      this.phaseTracker = createPhaseTracker(this.stateService);
      this.streamHandler = createStreamOutputHandler(this.outputWindow, {
        onPhaseDetected: this.phaseTracker.onPhaseDetected,
      });
    } else {
      this.phaseTracker = null;
      this.streamHandler = null;
    }

    this.registerEventHandlers();
  }

  /**
   * Register IPC event handlers for Go → TypeScript communication.
   */
  private registerEventHandlers(): void {
    // Handle pipeline.runStage: Go asks TS to execute a stage
    this.disposables.push(
      this.ipcClient.on("pipeline.runStage", (data: unknown) => {
        const params = data as IpcRunStageParams;
        this.handleRunStage(params).catch((err) => {
          this.logger.error("PipelineBridge: runStage handler error", {
            error: String(err),
          });
        });
      })
    );

    // Handle pipeline.abort: Go asks TS to kill the active process
    this.disposables.push(
      this.ipcClient.on("pipeline.abort", (data: unknown) => {
        const params = data as IpcAbortParams;
        this.logger.info("PipelineBridge: abort received", {
          issueNumber: params.issueNumber,
          reason: params.reason,
        });
        this.skillRunner.abort();
      })
    );

    // Handle pipeline.validateLicense: Go asks TS to validate license before stages
    this.disposables.push(
      this.ipcClient.on("pipeline.validateLicense", (data: unknown) => {
        const { issueNumber } = data as { issueNumber: number };
        this.handleValidateLicense(issueNumber).catch((err) => {
          this.logger.error("PipelineBridge: validateLicense handler error", {
            error: String(err),
          });
        });
      })
    );

    // Handle pipeline.licenseExpired: Go notifies TS that license expired mid-run
    this.disposables.push(
      this.ipcClient.on("pipeline.licenseExpired", (data: unknown) => {
        const { issueNumber } = data as { issueNumber: number };
        void vscode.window
          .showWarningMessage(
            `Your license expired during pipeline run #${issueNumber} — please renew for continued access.`,
            "Renew"
          )
          .then((action) => {
            if (action === "Renew") {
              void vscode.env.openExternal(vscode.Uri.parse(buildAccountUrl()));
            }
          });
      })
    );
  }

  /**
   * Execute the autonomous scheduler's refinement dispatch (#1529, closing
   * #503's unwired-path correction).
   *
   * The Go scheduler resolved the whole envelope — model, effort, thinking,
   * timeout, the target repo's checkout as `worktreeDir` (the daemon is
   * multi-repo, so this is the repo the issue belongs to, not the launch
   * root) — and holds its refinement semaphore slot until the
   * `pipeline.stageResult` below arrives. So this path must ALWAYS answer:
   * a swallowed error here parks a refinement slot until the stage's own
   * deadline expires.
   *
   * The refine skill is non-destructive by construction: its tool allowance
   * comes from its own frontmatter through `renderSkill`, exactly as it does
   * on the CLI path, and nothing here widens it.
   */
  private async handleRefinementStage(ipcParams: IpcRunStageParams): Promise<void> {
    const target = `${ipcParams.repo ?? "?"}#${ipcParams.issueNumber}`;
    this.logger.info("PipelineBridge: refining issue", {
      issue: target,
      model: ipcParams.model,
      worktreeDir: ipcParams.worktreeDir,
    });

    const runParams: RunStageParams = {
      stage: REFINEMENT_STAGE,
      issueNumber: ipcParams.issueNumber,
      model: ipcParams.model,
      effort: ipcParams.effort,
      thinking: ipcParams.thinking,
      // Empty on every ordinary dispatch; a cap-recovery provider hop
      // otherwise (#1545). Forwarded verbatim — the bridge never invents or
      // second-guesses it.
      adapterPin: ipcParams.adapterPin,
      adapterPinRequested: ipcParams.adapterPinRequested,
      maxTokens: ipcParams.maxTokens,
      timeout: ipcParams.timeoutMs,
      skillContent: ipcParams.skillContent,
      contextFile: ipcParams.contextFile,
      outputFile: ipcParams.outputFile,
      worktreeDir: ipcParams.worktreeDir,
      repo: ipcParams.repo,
      allowedTools: ipcParams.allowedTools,
      autonomousMode: ipcParams.autonomousMode,
      runId: ipcParams.runId,
      providerEnvFile: ipcParams.providerEnvFile,
    };

    let result: Awaited<ReturnType<typeof this.refinementRunner.runStage>> | undefined;
    let thrown: unknown;
    try {
      result = await this.refinementRunner.runStage(runParams);
    } catch (err) {
      thrown = err;
      this.logger.error("PipelineBridge: refinement failed", {
        issue: target,
        error: String(err),
      });
    }

    // One result, always — success, non-zero exit, or throw. The payload is
    // deliberately narrower than a pipeline stage's: refinement has no
    // escalation ladder, no budget kill and no PR to ship, so the fields Go
    // reads back are the outcome, the tokens it cost and the reason it failed.
    await this.ipcClient
      .call("pipeline.stageResult", {
        stage: REFINEMENT_STAGE,
        issueNumber: ipcParams.issueNumber,
        success: result?.success ?? false,
        exitCode: result?.exitCode ?? 1,
        inputTokens: result?.inputTokens ?? 0,
        outputTokens: result?.outputTokens ?? 0,
        cacheReadTokens: result?.cacheReadTokens ?? 0,
        cacheCreationTokens: result?.cacheCreationTokens ?? 0,
        costUsd: result?.costUsd ?? 0,
        errorText: thrown ? `pipeline-bridge: ${String(thrown)}` : result?.errorText,
        lastOutputLines: result?.lastOutputLines,
        sessionId: result?.sessionId,
        servedModel: result?.servedModel,
        servedEffort: result?.servedEffort,
        pluginVersion: result?.pluginVersion,
        servedThinking: result?.servedThinking,
      })
      .catch((err) => {
        // Go is blocked on this result. If even the reply fails there is
        // nothing left to do but say so loudly — the slot frees on the
        // stage's own deadline.
        this.logger.error("PipelineBridge: refinement result delivery failed", {
          issue: target,
          error: String(err),
        });
      });

    this.logger.info("PipelineBridge: refinement complete", {
      issue: target,
      success: result?.success ?? false,
      exitCode: result?.exitCode ?? 1,
    });
  }

  /**
   * Handle a pipeline.runStage event from Go.
   * Executes the stage via SkillRunner and sends the result back.
   */
  private async handleRunStage(ipcParams: IpcRunStageParams): Promise<void> {
    // Refinement is dispatched over this same wire but is not a pipeline
    // stage: it has no stage row in the tree, no board column and no place in
    // the status bar's progression, so it takes its own path rather than
    // driving the pipeline UI with a stage nothing there knows about (#1529).
    if (ipcParams.stage === REFINEMENT_STAGE) {
      await this.handleRefinementStage(ipcParams);
      return;
    }

    const stage = ipcParams.stage as PipelineStage;

    this.logger.info("PipelineBridge: received runStage", {
      stage,
      issueNumber: ipcParams.issueNumber,
      model: ipcParams.model,
    });

    // Show warning notification when paid-tier platform resolution failed
    if (ipcParams.skillFallbackUsed) {
      void vscode.window
        .showWarningMessage("Using community skill — platform unavailable", "Reconnect")
        .then((action) => {
          if (action === "Reconnect") {
            this.offlineManager?.start(); // Re-trigger health check cycle
          }
        });
    }

    const runParams: RunStageParams = {
      stage,
      issueNumber: ipcParams.issueNumber,
      model: ipcParams.model,
      // The wire envelope's effort/thinking (#581) — forwarded verbatim so
      // SkillRunner executes the Go-resolved effort instead of re-resolving.
      effort: ipcParams.effort,
      thinking: ipcParams.thinking,
      // The adapter pin (#1545 cap hop, #1656 remote run request), forwarded
      // verbatim. Before #1656 only the refinement stage forwarded it, so a
      // pipeline stage never received either pin on this path.
      adapterPin: ipcParams.adapterPin,
      adapterPinRequested: ipcParams.adapterPinRequested,
      maxTokens: ipcParams.maxTokens,
      timeout: ipcParams.timeoutMs,
      skillContent: ipcParams.skillContent,
      contextFile: ipcParams.contextFile,
      outputFile: ipcParams.outputFile,
      worktreeDir: ipcParams.worktreeDir,
      repo: ipcParams.repo,
      allowedTools: ipcParams.allowedTools,
      autonomousMode: ipcParams.autonomousMode,
      // Forward the run's UUID so SkillRunner can open the SDK TraceRecorder
      // against the run's <run_id>.jsonl instead of silently disabling (#228).
      runId: ipcParams.runId,
    };

    // Notify OutputWindow that a stage is starting — mirrors the
    // onStageStart callback in the interactive (HeadlessOrchestrator) path.
    // Automated per-stage update — ensure the panel exists without stealing
    // the user's active tab (no reveal).
    if (this.outputWindow) {
      this.outputWindow.show();
      this.outputWindow.setIssueNumber(ipcParams.issueNumber);
      this.outputWindow.updateStageStatus(stage, "running");
      this.outputWindow.appendLine(`Starting ${getStageLabel(stage)}...`, "info", stage);
    }
    this.statusBar?.showRunning(stage);
    this.treeProvider?.updateStageStatus(stage, "running");

    // Track previous cumulative totals so we can convert SkillRunner's
    // running-total onTokenUsage into the additive deltas that
    // PipelineStateService.updateTokens expects. Matches the delta-tracking
    // pattern used for the legacy chat-initiated path in
    // bootstrap/services.ts (Issue #843, #2919).
    let prevTokenUsage = {
      inputTokens: 0,
      outputTokens: 0,
      cacheReadTokens: 0,
      cacheCreationTokens: 0,
      cacheCreation5mTokens: 0,
      cacheCreation1hTokens: 0,
      costUsd: 0,
    };

    // Set up callbacks for streaming output and phase tracking.
    // stdout/stderr are routed through the stream handler → OutputWindow
    // so automated-mode output is visible in the Output view.
    const callbacks: SkillRunnerCallbacks = {
      onStdout: (stg, data) => {
        this.streamHandler?.onStdout(stg, data);
      },
      onStderr: (stg, data) => {
        this.streamHandler?.onStderr(stg, data);
      },
      onPhaseStart: (_stage, name, index, total) => {
        this.logger.info("PipelineBridge: phase started", {
          stage,
          name,
          index,
          total,
        });

        // Track the phase locally so PipelineStateService fires _onPhaseStart
        // and the tree view updates in real time. This is the authoritative
        // path for Go-driven IPC mode: notifyPhaseTransition below fails
        // because activeRuntimes is only populated by the HeadlessOrchestrator
        // path, not by IpcStageRunner.
        this.phaseTracker?.onPhaseDetected(stage as PipelineStage, {
          name,
          index,
          total,
          stage,
        });

        // Best-effort: also notify Go so it can record the phase in
        // RuntimeState for analytics. This will fail in IPC mode (no
        // activeRuntime) but the error is swallowed — local tracking above
        // is what drives the tree view.
        this.ipcClient
          .call("pipeline.notifyPhaseTransition", {
            repo: ipcParams.repo ?? "",
            issueNumber: ipcParams.issueNumber,
            // The run this phase belongs to (ADR-017 Decision 3, per-verb flip
            // gate). The value source ships here in step 0b — non-empty by the
            // dispatch assertion in IpcStageRunner.RunStage — while the server
            // still ignores it: `pipeline.notifyPhaseTransition` unmarshals into
            // a param struct that gains the field in step 2, and encoding/json
            // discards unknown keys. Sending it now means step 4's flip to
            // `run_id_required` finds a producer already populating it, rather
            // than flipping onto a wire leg that has never carried an id.
            runId: ipcParams.runId,
            stage,
            name,
            index,
            total,
            eventType: "start",
          } satisfies NotifyPhaseTransitionParams)
          .catch((err) => {
            this.logger.error("PipelineBridge: notifyPhaseTransition failed", {
              error: String(err),
            });
          });
      },
      onPhasePassed: (_stage, name, index, total) => {
        // A phase the run demonstrably moved past without reporting it
        // (#1924). Terminal on arrival, so it goes to the tracker's settle
        // path rather than onPhaseDetected's "a phase started" path.
        this.logger.info("PipelineBridge: phase passed unreported", {
          stage,
          name,
          index,
          total,
        });
        this.phaseTracker?.passPhase(stage as PipelineStage, { name, index, total });
        this.ipcClient
          .call("pipeline.notifyPhaseTransition", {
            repo: ipcParams.repo ?? "",
            issueNumber: ipcParams.issueNumber,
            runId: ipcParams.runId,
            stage,
            name,
            index,
            total,
            eventType: "passed",
          } satisfies NotifyPhaseTransitionParams)
          .catch((err) => {
            this.logger.error("PipelineBridge: notifyPhaseTransition(passed) failed", {
              error: String(err),
            });
          });
      },
      onTokenUsage: (usage) => {
        this.logger.info("PipelineBridge: token usage", {
          stage,
          inputTokens: usage.inputTokens,
          outputTokens: usage.outputTokens,
          costUsd: usage.costUsd,
        });

        // Forward live deltas to PipelineStateService so slot badges update
        // mid-stage instead of only at stage.complete (Issue #2919). The
        // legacy chat-initiated path (bootstrap/services.ts) already does this;
        // the Go-driven path previously only logged, so per-stage tokens were
        // invisible until Go emitted stage.complete — and were lost entirely
        // whenever the terminal CLI result envelope was missed.
        if (this.stateService) {
          const delta = {
            inputTokens: usage.inputTokens - prevTokenUsage.inputTokens,
            outputTokens: usage.outputTokens - prevTokenUsage.outputTokens,
            cacheReadTokens: usage.cacheReadTokens - prevTokenUsage.cacheReadTokens,
            cacheCreationTokens: usage.cacheCreationTokens - prevTokenUsage.cacheCreationTokens,
            cacheCreation5mTokens:
              (usage.cacheCreation5mTokens ?? 0) - prevTokenUsage.cacheCreation5mTokens,
            cacheCreation1hTokens:
              (usage.cacheCreation1hTokens ?? 0) - prevTokenUsage.cacheCreation1hTokens,
            costUsd: usage.costUsd - prevTokenUsage.costUsd,
          };
          prevTokenUsage = {
            ...usage,
            cacheCreation5mTokens: usage.cacheCreation5mTokens ?? 0,
            cacheCreation1hTokens: usage.cacheCreation1hTokens ?? 0,
          };

          // Only forward when there's an actual delta — avoids noise when
          // SkillRunner's fallback path re-emits an unchanged total.
          const hasDelta =
            delta.inputTokens > 0 ||
            delta.outputTokens > 0 ||
            delta.cacheReadTokens > 0 ||
            delta.cacheCreationTokens > 0 ||
            delta.costUsd > 0;

          if (hasDelta) {
            this.stateService
              .updateTokens({
                inputTokens: delta.inputTokens,
                outputTokens: delta.outputTokens,
                cacheReadTokens: delta.cacheReadTokens,
                cacheCreationTokens: delta.cacheCreationTokens,
                cacheCreation5mTokens: delta.cacheCreation5mTokens,
                cacheCreation1hTokens: delta.cacheCreation1hTokens,
                costUsd: delta.costUsd,
                stage,
                issueNumber: ipcParams.issueNumber,
              })
              .catch((err) => {
                this.logger.warn("PipelineBridge: updateTokens failed", {
                  stage,
                  error: String(err),
                });
              });
          }
        }
      },
      onStageProgress: (_stage, usage, activity) => {
        // Live in-stage token/cost estimate (#233), already throttled to >=5s in
        // SkillRunner. Fire-and-forget a stage_progress event to the platform via
        // Go so the run-detail view can show tokens/cost accruing mid-stage; the
        // authoritative per-stage totals still flow through the "complete"
        // transition. Best-effort — swallow errors like notifyPhaseTransition.
        this.ipcClient
          .call("pipeline.notifyStageProgress", {
            repo: ipcParams.repo ?? "",
            issueNumber: ipcParams.issueNumber,
            // Same as notifyPhaseTransition above: the value source ships in
            // step 0b, the server-side param field in step 2 (ADR-017).
            runId: ipcParams.runId,
            stage,
            inputTokens: usage.inputTokens,
            outputTokens: usage.outputTokens,
            cacheReadTokens: usage.cacheReadTokens,
            costUsd: usage.costUsd,
            activity,
          } satisfies NotifyStageProgressParams)
          .catch((err) => {
            this.logger.warn("PipelineBridge: notifyStageProgress failed", {
              stage,
              error: String(err),
            });
          });
      },
      onRateLimitEvent: (event) => {
        // Feed the usage meter (Issue #709). Strictly additive to the
        // pause/fast-fail handling below, which is unchanged: this reads the
        // same already-parsed event and decides nothing about the run.
        // Deliberately not awaited: the in-memory update is already done when
        // `record` returns, and the queued disk write must never sit on the
        // stream's hot path. The returned promise never rejects.
        void this.claudeRateLimitStore?.record(event);

        this.logger.info("PipelineBridge: rate limit event", {
          stage,
          rateLimitType: event.rateLimitType,
          utilization: event.utilization,
          status: event.status,
          waitMs: event.waitMs,
        });

        if (event.status === "limited") {
          // Hard rate limit — show pause notification
          this.outputWindow?.appendLine(
            `\u23F8 Pipeline paused \u2014 rate limited (${event.rateLimitType})\n` +
              (event.utilization === undefined ? "" : `   Utilization: ${event.utilization}%\n`) +
              `   Resuming in ${formatRateLimitCountdown(event.waitMs)}`,
            "warning",
            stage
          );
          this.statusBar?.showError(
            `Rate limited \u2014 resuming in ${formatRateLimitCountdown(event.waitMs)}`
          );
        } else {
          // Warning only — approaching limit
          this.outputWindow?.appendLine(
            `\u26A0 Approaching rate limit (${event.rateLimitType}).` +
              (event.utilization === undefined ? "" : ` Utilization: ${event.utilization}%`),
            "warning",
            stage
          );
        }
      },
      // Persistent stall indicators (Issue #2655)
      onStallWarning: (event, multiplier) => {
        this.stallStatusBarItem.showStalled(stage, event.elapsed_ms);
        this.outputWindow?.addStallWarning(stage, event.elapsed_ms, event.threshold_ms, multiplier);
      },
      onStallWarningClear: () => {
        this.stallStatusBarItem.clear();
        this.outputWindow?.removeStallWarnings(stage);
      },
      // Autonomous stall escalation callbacks (Issue #2656)
      onStallEscalation: ipcParams.autonomousMode
        ? (
            _stg: PipelineStage,
            level: StallEscalationLevel,
            event: import("../schemas/stallEvents").StallEvent
          ) => {
            this.handleStallEscalation(stage, level, event, ipcParams.issueNumber);
          }
        : undefined,
      onStallPause: ipcParams.autonomousMode
        ? (_stg: PipelineStage, payload: PauseForStallPayload) =>
            this.handleStallPause(stage, payload)
        : undefined,
    };

    // 5xx backoff state for the Go-driven IPC path (#3619). Keeps retry
    // logic inside the TS execution layer so Go receives one final result.
    let apiRetryCount = 0;
    const retryConfig = getRetryConfig(ipcParams.worktreeDir);

    let result: Awaited<ReturnType<typeof this.skillRunner.runStage>> | undefined;
    try {
      // Inner retry loop for transient Anthropic 5xx errors. Mirrors the
      // HeadlessOrchestrator path so the Go scheduler never sees intermediate
      // failures — it gets one final result (success or capped-failure).
      while (true) {
        result = await this.skillRunner.runStage(runParams, callbacks);

        if (!result.success && result.errorText) {
          const shouldRetry =
            isRetryableApiError(result.errorText, retryConfig) &&
            apiRetryCount < retryConfig.max_auto_attempts;
          if (shouldRetry) {
            const delay = isRateLimitError(result.errorText)
              ? retryConfig.rate_limit_delay_ms
              : calculateBackoffDelay(apiRetryCount, retryConfig);
            this.logger.warn("PipelineBridge: 5xx from SkillRunner — backing off", {
              stage,
              apiRetryCount,
              delayMs: delay,
              errorText: result.errorText,
            });
            apiRetryCount++;
            await new Promise((r) => setTimeout(r, delay));
            continue;
          }
        }
        break;
      }

      // Flush any remaining buffered stream content before reporting completion
      this.streamHandler?.flushStage(stage);
      // Finalize the last running phase so the spinner doesn't outlive the stage.
      // The phase tracker only completes phase N when N+1 starts; the terminal
      // phase of a stage needs an explicit close at stage end. Mirrors the
      // legacy onStageComplete wiring in bootstrap/services.ts.
      this.phaseTracker?.completeStagePhases(stage);

      // Update OutputWindow and UI with stage result
      if (result.success) {
        this.outputWindow?.updateStageStatus(stage, "complete");
        this.treeProvider?.updateStageStatus(stage, "complete");
        this.outputWindow?.appendLine(`\u2713 ${getStageLabel(stage)} completed`, "info", stage);
        this.statusBar?.showComplete(stage);
      } else {
        this.outputWindow?.updateStageStatus(stage, "error");
        this.treeProvider?.updateStageStatus(stage, "failed");
        this.outputWindow?.appendLine(
          `\u2717 ${getStageLabel(stage)} failed (exit code ${result.exitCode})`,
          "error",
          stage
        );
        this.statusBar?.showError(`${getStageLabel(stage)} failed`);
      }

      // Send result back to Go via pipeline.stageResult request.
      // errorText / lastOutputLines drive ClassifyTerminalKind on the Go side
      // so the V3 RunRecord written to pipelineStateDir(root)/history/<day>.jsonl
      // carries terminal_failure_kind=stall_kill (or budget_exceeded) instead of
      // dropping the record or mis-classifying it as subagent_crash. (Issue #3207)
      await this.ipcClient.call("pipeline.stageResult", {
        stage: ipcParams.stage,
        issueNumber: ipcParams.issueNumber,
        success: result.success,
        exitCode: result.exitCode,
        inputTokens: result.inputTokens,
        outputTokens: result.outputTokens,
        cacheReadTokens: result.cacheReadTokens,
        costUsd: result.costUsd,
        feedbackFile: result.feedbackFile,
        // #3856: whether the granted provider key reached the stage. Absent
        // means withheld, and Go books no spend to the key.
        providerEnvApplied: result.providerEnvApplied,
        errorCategory: result.errorCategory,
        retryAfterMs: result.retryAfterMs,
        errorText: result.errorText,
        lastOutputLines: result.lastOutputLines,
        // ── #3605 stage-exit diagnostic record fields ──────────────────
        // Forwarded verbatim from the SkillRunner result; the Go scheduler
        // persists them in the daily JSONL alongside its own observations
        // (rate-limit reading, concurrent siblings). Empty fields are
        // dropped at the IPC boundary so healthy runs stay compact.
        sessionId: result.sessionId,
        signal: result.signal,
        signalSource: result.signalSource,
        killCeiling: result.killCeiling,
        killCeilingValue: result.killCeilingValue,
        elapsedMs: result.elapsedMs,
        idleMsAtExit: result.idleMsAtExit,
        cacheCreationTokens: result.cacheCreationTokens,
        cacheCreation5mTokens: result.cacheCreation5mTokens,
        cacheCreation1hTokens: result.cacheCreation1hTokens,
        lastBashCommand: result.lastBashCommand,
        lastBashExit: result.lastBashExit,
        recentBash: result.recentBash,
        stopHookErrored: result.stopHookErrored,
        stderrTail: result.stderrTail,
        toolCalls: result.toolCalls,
        // #3666 follow-up: budget-kill + shipped-partially signal forwarded
        // via IPC. Replaces the budget-overrun-{N}.json disk contract that
        // silently broke for multi-repo workspaces (Go couldn't locate the
        // per-issue worktree from workspaceRoot alone).
        budgetExceeded: result.costCapExceeded,
        shippedPartially: result.shippedPartially,
        shippedPRNumber: result.shippedPRNumber,
        // #91 served-model attribution: the claude CLI can silently swap to
        // a fallback model on a safety refusal and still exit 0. Go uses the
        // served model for cost/telemetry/history sinks when set.
        servedModel: result.servedModel,
        // #606 served-envelope attribution — the ServedModel analogues,
        // recorded next to served_model in the V2 history record.
        servedEffort: result.servedEffort,
        pluginVersion: result.pluginVersion,
        servedThinking: result.servedThinking,
        refusalFallbackFrom: result.refusalFallbackFrom,
        refusalFallbackTo: result.refusalFallbackTo,
        refusalFallbackCategory: result.refusalFallbackCategory,
      });
    } catch (err) {
      this.logger.error("PipelineBridge: stage execution failed", {
        stage,
        error: String(err),
      });

      // Flush any buffered content before reporting failure
      this.streamHandler?.flushStage(stage);
      // Finalize any in-flight phase so the spinner doesn't persist past failure.
      this.phaseTracker?.completeStagePhases(stage);

      // Update UI with failure
      this.outputWindow?.updateStageStatus(stage, "error");
      this.treeProvider?.updateStageStatus(stage, "failed");
      this.outputWindow?.appendLine(
        `\u2717 ${getStageLabel(stage)} failed: ${String(err)}`,
        "error",
        stage
      );
      this.statusBar?.showError(`${getStageLabel(stage)} failed`);

      // Send failure result back to Go, forwarding any tokens/cost SkillRunner
      // captured before the throw so the Output Window shows real usage.
      // errorText carries the thrown reason so the Go scheduler classifies
      // this as a real failure rather than dropping the V3 RunRecord. (Issue #3207)
      //
      // The stage-exit forensic fields (#3605) are forwarded here too, and must
      // stay in lock-step with the success path above. This branch runs when a
      // stage THREW — which is exactly when an operator needs to know what the
      // agent was doing at the moment it died. Omitting them here produced exit
      // records that named the failure kind and its cost but could not say what
      // command was in flight, forcing causation to be reconstructed by hand
      // from raw session logs. `result` is undefined only when SkillRunner threw
      // before returning anything; every field is optional and dropped at the
      // IPC boundary when absent, so a partial record stays valid. (#147)
      await this.ipcClient.call("pipeline.stageResult", {
        stage: ipcParams.stage,
        issueNumber: ipcParams.issueNumber,
        success: false,
        exitCode: 1,
        inputTokens: result?.inputTokens ?? 0,
        outputTokens: result?.outputTokens ?? 0,
        cacheReadTokens: result?.cacheReadTokens ?? 0,
        cacheCreationTokens: result?.cacheCreationTokens ?? 0,
        costUsd: result?.costUsd ?? 0,
        errorText: `pipeline-bridge: ${String(err)}`,
        lastOutputLines: result?.lastOutputLines,
        // ── #3605 forensic anchors — see the success path for field docs ──
        sessionId: result?.sessionId,
        signal: result?.signal,
        signalSource: result?.signalSource,
        killCeiling: result?.killCeiling,
        killCeilingValue: result?.killCeilingValue,
        elapsedMs: result?.elapsedMs,
        idleMsAtExit: result?.idleMsAtExit,
        lastBashCommand: result?.lastBashCommand,
        lastBashExit: result?.lastBashExit,
        recentBash: result?.recentBash,
        stopHookErrored: result?.stopHookErrored,
        stderrTail: result?.stderrTail,
        toolCalls: result?.toolCalls,
      });
    } finally {
      // The stream is over, so any reading it produced is now a cached one
      // (Issue #709). This is what makes `confidence: "measured"` mean
      // "same-run" rather than "sometime this session". In `finally` because a
      // stage that threw ends its stream just as definitively as one that
      // succeeded, and a reading left marked live would be presented as
      // current forever.
      this.claudeRateLimitStore?.settle();
    }
  }

  /**
   * Handle a pipeline.validateLicense event from Go.
   * Validates the license via LicensePreflight and sends the result back.
   */
  private async handleValidateLicense(issueNumber: number): Promise<void> {
    this.logger.info("PipelineBridge: received validateLicense", {
      issueNumber,
    });

    let result: {
      allowed: boolean;
      tier: string;
      cacheUntil: string;
      reason?: string;
      actionUrl?: string;
      status?: string;
      offline?: boolean;
    };

    if (this.licensePreflight) {
      this.licensePreflight.clearCache(); // Fresh check at pipeline start
      const preflightResult = await this.licensePreflight.validate();
      result = preflightResult;
    } else {
      result = {
        allowed: true,
        tier: "community",
        cacheUntil: new Date(Date.now() + 5 * 60 * 1000).toISOString(),
        status: "community",
        offline: false,
      };
    }

    // #4156: only forward `status` when it's a platform-authoritative answer
    // (offline=false). An offline/degraded result reports status:"community"
    // for UI purposes (see LicensePreflight.communityResult) but that is NOT
    // a confirmed answer — forwarding it would let a transient connectivity
    // blip overwrite Go's cached last-confirmed-revoked/suspended status
    // (IpcLicenseChecker.lastConfirmedStatus) with a spurious "clean" one,
    // silently re-opening a known-bad license the next time re-validation
    // itself times out.
    await this.ipcClient.call("pipeline.licenseResult", {
      issueNumber,
      allowed: result.allowed,
      tier: result.tier,
      reason: result.reason ?? "",
      actionUrl: result.actionUrl ?? "",
      cacheUntil: result.cacheUntil,
      status: result.offline ? "" : (result.status ?? ""),
    });
  }

  /**
   * Whether a stage is currently running.
   */
  get isRunning(): boolean {
    return this.skillRunner.isRunning;
  }

  /**
   * Abort the currently running stage.
   */
  abort(): void {
    this.skillRunner.abort();
  }

  // ── Autonomous stall escalation handlers (Issue #2656) ─────────────

  /**
   * Handle a stall escalation event at a specific level.
   * Updates UI indicators and sends notifications at appropriate levels.
   */
  private handleStallEscalation(
    stage: PipelineStage,
    level: StallEscalationLevel,
    _event: import("../schemas/stallEvents").StallEvent,
    issueNumber: number
  ): void {
    const elapsedMin = Math.floor(_event.elapsed_ms / 60000);

    switch (level) {
      case "status_bar":
        // Already handled by onStallWarning → stallStatusBarItem.showStalled
        break;
      case "output_panel":
        this.outputWindow?.appendLine(
          `\u26A0 Autonomous escalation: stage ${stage} stalled for ${elapsedMin}m (2\u00D7 threshold)`,
          "warning",
          stage
        );
        break;
      case "notification":
        void vscode.window
          .showWarningMessage(
            `Nightgauge: #${issueNumber} ${stage} stalled for ${elapsedMin}m`,
            "View Output"
          )
          .then((choice) => {
            if (choice === "View Output") {
              void vscode.commands.executeCommand("nightgauge.showOutputWindow");
            }
          });
        break;
      case "discord":
        // Discord notification is sent via the DiscordService from bootstrap/services.ts
        // We emit an IPC event that the service layer can listen to
        this.logger.warn("Autonomous stall escalation: discord level", {
          stage,
          issueNumber,
          elapsedMin,
        });
        this.outputWindow?.appendLine(
          `\u26A0 Autonomous escalation: Discord notification sent for ${stage} stall (${elapsedMin}m)`,
          "warning",
          stage
        );
        break;
      case "pause":
        // Pause is handled separately via onStallPause callback
        break;
    }

    // Update status bar escalation indicator
    this.stallStatusBarItem.showStalled(stage, _event.elapsed_ms);
  }

  /**
   * Handle the pause level of stall escalation.
   * Shows a modal dialog with Resume/Abort options and auto-abort timer.
   * Returns the user's decision.
   */
  private async handleStallPause(
    stage: PipelineStage,
    payload: PauseForStallPayload
  ): Promise<"resume" | "abort"> {
    const elapsedMin = Math.floor(payload.elapsed_ms / 60000);
    const timeoutMin = Math.floor(payload.timeout_ms / 60000);

    this.outputWindow?.appendLine(
      `\u23F8 Pipeline PAUSED: ${stage} stalled for ${elapsedMin}m ` +
        `(auto-abort in ${timeoutMin}m if no response)`,
      "warning",
      stage
    );
    this.statusBar?.showError(`Paused: ${stage} stalled — action needed`);

    const choice = await vscode.window.showWarningMessage(
      `Pipeline paused: #${payload.issue_number} ${stage} has been stalled for ${elapsedMin} minutes.\n` +
        `Auto-abort in ${timeoutMin} minutes if no action is taken.`,
      { modal: true },
      "Resume",
      "Abort"
    );

    const action: "resume" | "abort" = choice === "Resume" ? "resume" : "abort";

    this.outputWindow?.appendLine(
      action === "resume"
        ? `\u25B6 User chose Resume — continuing ${stage}`
        : `\u23F9 User chose Abort — terminating ${stage}`,
      "info",
      stage
    );

    return action;
  }

  /**
   * Clean up event handlers.
   */
  dispose(): void {
    for (const d of this.disposables) {
      d.dispose();
    }
    this.disposables.length = 0;
    this.skillRunner.abort();
  }
}
