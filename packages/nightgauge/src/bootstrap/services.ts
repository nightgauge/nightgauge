/**
 * Service initialization for the Nightgauge VS Code Extension.
 *
 * Extracted from extension.ts activate() to reduce that file to command
 * registration and auto-resume logic only.
 *
 * @see docs/ARCHITECTURE.md for architectural overview
 */

import { getIdleIndicatorSeconds } from "../utils/resolvers/monitoringResolver";
import {
  isUsableWorkspaceRoot,
  listCloneFiles,
  pipelineStateDir,
  plansDir as clonePlansDir,
  primeCloneLayouts,
} from "../utils/cloneLayout";
import * as vscode from "vscode";
import * as fs from "node:fs/promises";
import { readFileSync } from "node:fs";
import * as path from "node:path";
import { type PipelineStage, parsePhaseMarker, uuidV7 } from "@nightgauge/sdk";
import type { NotifyStageProgressParams } from "../services/ipcNotifyParams";
import { handleIpcRejection } from "../services/ipcRejection";
import { handleGoPipelineComplete, type GoPipelineCompleteDeps } from "./pipelineComplete";
import { handleInteractivePipelineComplete } from "./pipelineFinish";
import { createSequentialFailedList, failedSlotSurfaces } from "./slotEnding";
import { Logger, createMainLogger, installLogDiskSink } from "../utils/logger";
import { setRunningWorktreePathsProvider } from "../utils/skillRunner";
import { StatusBarManager } from "../utils/statusBar";
import { slotKey } from "../utils/epicRef";
import { ActiveRunSet } from "../utils/slotIdentity";
import { resolveActiveRepository } from "../utils/resolveActiveRepository";
import {
  getNextStage,
  runStageSkillHeadless,
  getStageLabel,
  type SkillRunCallbacks,
} from "../utils/skillRunner";
import { getWorkspaceRoot, getNightgaugeRoot, getWorkItemSourceConfig } from "../config/settings";
import type { IWorkItemProvider } from "../services/types/WorkItemProvider";

import { getOutputWindowSettings } from "../config/outputWindowSettings";
import { getPipelineUISettings } from "../config/pipelineUISettings";
import type { ProjectBoardProviders } from "../commands";
import {
  PipelineTreeProvider,
  ContextFileViewer,
  CONTEXT_URI_SCHEME,
  Dashboard,
  ProjectBoardTreeProvider,
  ReadyIssueTreeProvider,
  OutputWindow,
  PipelineSummary,
  SettingsPanel,
  NightgaugeYamlService,
  RepositoriesTreeProvider,
  QueryResultsTreeProvider,
  BaseTreeItem,
  AttentionTreeProvider,
  type AttentionTreeItem,
} from "../views";
import { AttentionSweepService, resolveSweepRepos } from "../services/AttentionSweepService";
import { IssueDragAndDropController } from "../views/IssueDragAndDropController";
import { RepositoriesDragAndDropController } from "../views/RepositoriesDragAndDropController";
import { type TabId } from "../types/TabConfig";
import { Container } from "./Container";
import { GitHubService } from "../services/GitHubService";
import { ProjectBoardService } from "../services/ProjectBoardService";
import { createWorkItemProvider } from "./workItemProviderFactory";
import { ContextWatcherService } from "../services/ContextWatcherService";
import { RefreshTriggerService } from "../services/RefreshTriggerService";
import { PluginSetupService } from "../services/PluginSetupService";
import { CodexSetupService } from "../services/CodexSetupService";
import { GrokSetupService } from "../services/GrokSetupService";
import { OpenCodeSetupService } from "../services/OpenCodeSetupService";
import { NotificationService } from "../services/NotificationService";
import { PipelineStateService, type PipelineState } from "../services/PipelineStateService";
import { HeadlessOrchestrator } from "../services/HeadlessOrchestrator";
import { IssueQueueService } from "../services/IssueQueueService";
import { CompletedIssuesService } from "../services/CompletedIssuesService";
import { WorkspaceManager } from "../services/WorkspaceManager";
import { RepositoryContextLoader } from "../services/RepositoryContextLoader";
import { ConfigBridge } from "../services/ConfigBridge";
import { RuntimeStateStore } from "../config/RuntimeStateStore";
import {
  createSequentialRepoConfigService,
  type SequentialRepoConfigService,
} from "../utils/sequentialRepoConfig";
import {
  createEnabledReposConfigService,
  type EnabledReposConfigService,
} from "../utils/enabledReposConfig";
import { QueryService } from "../services/QueryService";
import { SavedQueriesService } from "../services/SavedQueriesService";
import { getInitialExecutionMode } from "../utils/nightgaugeConfig";
import { createStreamOutputHandler } from "../utils/streamOutputHandler";
import { classifyTerminalKindForSignal } from "../services/terminalKindSignal";
import { createPhaseTracker } from "../utils/phaseTracker";
import {
  isStreamJsonEnvelope,
  isEnvelopeFragment,
  stripAdapterActivityLines,
} from "../utils/streamJsonFilter";
import { ensureGitignore, ensureWorkspaceGitignores } from "../utils/ensureGitignore";
import {
  isRepoInitialized,
  refreshRepoInitializedContext,
  registerQuickstartCommands,
  maybeShowGettingStartedOnActivate,
} from "../commands/quickstart";
import { ExecutionHistoryWriter } from "../utils/executionHistoryWriter";
import { TelemetryStore } from "../services/TelemetryStore";
import { TelemetryService } from "../services/TelemetryService";
import { TelemetryConsentService } from "../services/TelemetryConsentService";
import { TelemetryUploaderService } from "../services/TelemetryUploaderService";
import { AgentHeartbeatService } from "../services/AgentHeartbeatService";
import { buildUsageReport, getUsageReportingLevel } from "../services/usage/usageReporting";
import { resolveExecutionProfile } from "../services/executionProfile";
import { AgentCommandStreamService } from "../services/AgentCommandStreamService";
import { TriggerCommandHandler } from "../services/TriggerCommandHandler";
import { RunVerbCommandHandler } from "../services/RunVerbCommandHandler";
import { REMOTE_RUN_LEDGER_DIR, RemoteRunLedger } from "../services/RemoteRunLedger";
import {
  RefusedWorkspaceWritesNotice,
  followRefusedWorkspaceWrites,
} from "../platform/refusedWorkspaceWrites";
import { resolveStateHome } from "../utils/machineStateDir";
import { ReloadInterruptedRunHolds } from "../utils/reloadInterruptedRun";
import {
  type PausedScanTarget,
  type PausedSnapshot,
  restorePausedRuns,
  scanPausedSnapshots,
} from "./pausedRunRestore";
import { ThrottleCommandHandler } from "../services/ThrottleCommandHandler";
import { WorkspaceThrottleState } from "../services/WorkspaceThrottle";
import {
  PlatformWorkspaceThrottleReader,
  WorkspaceThrottleSync,
} from "../services/WorkspaceThrottleSync";
import { WorkspaceRegistrationPayloadBuilder } from "../services/WorkspaceRegistrationPayloadBuilder";
import {
  AgentCommandDispatcher,
  attachAsDaemonExecutor,
  subscribeToDaemonRelay,
} from "../services/AgentCommandDispatcher";
import { createRemotePauseUi } from "../utils/pauseUi";
import { AgentRegistrationService } from "../services/AgentRegistrationService";
import { IpcClient } from "../services/IpcClient";
import { IpcClientBase } from "../services/IpcClientBase";
import { setStageBudgetResolver } from "../utils/stageBudget";
import { SecretStorageService, SECRET_KEYS } from "../services/SecretStorageService";
import {
  auditMissingCredentials,
  type CredentialAuditConfig,
} from "../utils/missingCredentialsAudit";
import { getGlobalConfigPath } from "../utils/globalConfigResolver";
import {
  extractLicenseKeyLine,
  migrateLicenseKeyAtStartup,
  setLicenseReconciliation,
  vscodeLicenseKeychainBridge,
} from "../services/licenseKeychainBridge";
import { DeviceKeyService } from "../platform/DeviceKeyService";
import { isSignInRefusal } from "../platform/signInRefusal";
import type { ConnectionState as OfflineConnectionState } from "../platform/types";
import type { PlatformClientConnectionState } from "../platform/PlatformStatusBarItem";
import { registerLinkMachineCommand } from "../commands/linkMachine";
import { buildAccountUrl } from "../commands/auditCommands";
import * as nodeOs from "node:os";
import { migrateLegacyGeminiApiKey } from "../commands/migrateConfig";
import { loadGeminiApiKey } from "../services/geminiApiKey";
import { NotifierStatusTracker } from "../services/notifications/NotifierStatusTracker";
import { OAuthDeviceFlowService } from "../services/OAuthDeviceFlowService";
import { GitHubAuthService } from "../services/GitHubAuthService";
import { AutomationService } from "../services/AutomationService";
import { UsageLimitsService } from "../services/UsageLimitsService";
import { AdapterUsageService } from "../services/usage/AdapterUsageService";
import { ClaudeRateLimitStore } from "../services/usage/ClaudeRateLimitStore";
import { repairStaleClaudeStatusLine } from "../services/usage/claudeStatusLineRepair";
import { USAGE_WINDOW_STATE_KEY } from "../commands/cycleUsageMetric";
import { PlatformQuotaService } from "../services/PlatformQuotaService";
import { BrownfieldDataService } from "../services/BrownfieldDataService";
import { BrownfieldDashboard } from "../views/brownfield/BrownfieldDashboard";
import { KnowledgeValueDashboard } from "../views/dashboard/KnowledgeValueDashboard";
import { DiscordService } from "../services/DiscordService";
import { MattermostService } from "../services/notifications/MattermostService";
import { SlackService } from "../services/notifications/SlackService";
import { MattermostCommandDispatcher } from "../services/notifications/MattermostCommandDispatcher";
import { NotificationDispatcher } from "../services/notifications/NotificationDispatcher";
import { NotificationRouter } from "../services/notifications/NotificationRouter";
import type { NotifierRoutingRule } from "../config/schema";
import { resolvePlatformBaseUrl, resolvePlatformHostKey } from "../config/schema";
import { registerShowPlatformStatusCommand } from "../commands/showPlatformStatus";
import { registerShowMachineBindingCommand } from "../commands/showMachineBinding";
import { registerShowDiagnosticsCommand } from "../commands/showDiagnostics";
import { ConcurrentPipelineManager } from "../services/ConcurrentPipelineManager";
import {
  CliPipelineReconciliationService,
  type RegisteredPipelineRoot,
} from "../services/CliPipelineReconciliationService";
import { createCliPipelineSlotCallbacks } from "./cliPipelineSlots";
import { LogFileWriter } from "../utils/log-file-writer";
import { SlotOutputManager } from "../views/SlotOutputManager";
import { getConcurrentPipelineConfig, getPerformanceMode } from "../utils/nightgaugeConfig";
import { hasCustomStageOverrides } from "../utils/customStageModels";
import { migrateSuperchargeToPerformanceMode } from "../utils/migratePerformanceMode";
import { KnowledgeDocumentLinkProvider } from "../views/KnowledgeDocumentLinkProvider";
import { PipelineConnectivityStatusItem } from "../views/PipelineConnectivityStatusItem";
import { DoctorService } from "../views/doctor/DoctorService";
import { DoctorStatusBarItem } from "../views/doctor/DoctorStatusBarItem";
import { registerRunDoctorCommand, resolveDoctorAdapters } from "../commands/doctor";
import { registerOpenConversationCommand } from "../commands/openConversation";
import { getRepoIdentity } from "../utils/configPathResolver";

import {
  ConnectivityStateBus,
  MachineFingerprint,
  OfflineManager,
  PlatformStatusBarItem,
  TrialStateStore,
  TokenStorage,
  TokenRefreshManager,
  type IOnDemandTokenRefresher,
  SessionManager,
  LicensePreflight,
  TierGate,
} from "../platform";
import { PipelineBridge } from "../services/PipelineBridge";
import { PromptTemplateService } from "../services/PromptTemplateService";
import { RepositorySettingsService } from "../services/RepositorySettingsService";
import { BinaryResolver } from "../services/BinaryResolver";
import { API_BUDGET_REFRESH_MS, readApiBudget } from "../services/apiBudget/ApiBudgetService";

// createWorkItemProvider lives in its own focused module (#3754) so it can be
// imported without the whole service graph. Re-exported here (imported above)
// to preserve the existing import surface for callers of bootstrap/services.
export { createWorkItemProvider };

/**
 * All services and UI components initialized by `initializeServices()`.
 */
export interface ExtensionServices {
  /** DI container — typed registry for GitHub services (Part 1 of series). @see Issue #2771 */
  container: Container;
  logger: Logger;
  statusBar: StatusBarManager;
  headlessOrchestrator: HeadlessOrchestrator | null;
  treeProvider: PipelineTreeProvider;
  projectBoardProviders: Map<TabId, ProjectBoardTreeProvider>;
  projectBoardService: ProjectBoardService;
  contextViewer: ContextFileViewer;
  dashboard: Dashboard;
  outputWindow: OutputWindow;
  pluginSetupService: PluginSetupService;
  codexSetupService: CodexSetupService;
  grokSetupService: GrokSetupService;
  openCodeSetupService: OpenCodeSetupService;
  notificationService: NotificationService;
  pipelineStateService: PipelineStateService | null;
  issueQueueService: IssueQueueService | null;
  completedIssuesService: CompletedIssuesService;
  workspaceManager: WorkspaceManager | null;
  repositoriesTreeProvider: RepositoriesTreeProvider | null;
  /**
   * Phase 3 of #3313 — runtime-tier writer for per-repo concurrency / sequential.
   * Wired to all consumers in bootstrap; legacy direct imports of the YAML
   * helpers were removed in #3336.
   */
  sequentialRepoConfigService: SequentialRepoConfigService | null;
  /**
   * Phase 3 of #3313 — runtime-tier writer for `autonomous.enabled_repos`.
   */
  enabledReposConfigService: EnabledReposConfigService | null;
  /**
   * Phase 2 of #3313 — runtime-tier memento store. Returned so command
   * registrations (e.g. SettingsPanel tier-3 routing) can subscribe to
   * `onDidChange` and write tier-3 keys.
   */
  runtimeStateStore: RuntimeStateStore | null;
  concurrentPipelineManager: ConcurrentPipelineManager | null;
  queryService: QueryService | null;
  savedQueriesService: SavedQueriesService | null;
  queryResultsProvider: QueryResultsTreeProvider | null;
  slotOutputManager: SlotOutputManager | null;
  brownfieldDashboard: BrownfieldDashboard | null;
  knowledgeValueDashboard: KnowledgeValueDashboard | null;
  usageLimitsService: UsageLimitsService | null;
  platformQuotaService: PlatformQuotaService | null;
  discordService: DiscordService | null;
  notifier: NotificationDispatcher | null;
  telemetryStore: TelemetryStore | null;
  offlineManager: OfflineManager | null;
  tokenStorage: TokenStorage | null;
  oauthDeviceFlowService: OAuthDeviceFlowService;
  gitHubAuthService: GitHubAuthService;
  tokenRefreshManager: TokenRefreshManager | null;
  sessionManager: SessionManager | null;
  machineFingerprint: MachineFingerprint | null;
  telemetryService: TelemetryService | null;
  telemetryConsentService: TelemetryConsentService | null;
  telemetryUploaderService: TelemetryUploaderService | null;
  agentHeartbeatService: AgentHeartbeatService | null;
  agentCommandStreamService: AgentCommandStreamService | null;
  agentRegistrationService: AgentRegistrationService | null;
  /** Keeps this window's dispatch on its workspace's platform throttle (#2337). */
  workspaceThrottleSync: WorkspaceThrottleSync | null;
  tierGate: TierGate | null;
  licensePreflight: LicensePreflight | null;
  nightgaugeRoot: string | null;
  projectBoardViews: vscode.TreeView<BaseTreeItem>[];
  treeView: vscode.TreeView<BaseTreeItem>;
  platformStatusBarItem: PlatformStatusBarItem;
  promptTemplateService: PromptTemplateService;
  automationService: AutomationService | null;
  repositorySettingsService: RepositorySettingsService | null;
  /**
   * Live workflow sidebar tree (run → phase → agent → judge) driven off the SDK
   * EventBus node stream. Wired to the EventStreamService in extension.ts once
   * the user authenticates and the SSE stream opens (#3919).
   */
  /**
   * Action Center sidebar tree (ADR 015 / #325) — severity-ordered
   * DecisionRequest cards, live-updated off the local `attention.event` IPC
   * push (no polling, no hosted platform required).
   */
  attentionTreeProvider: AttentionTreeProvider;
  attentionTreeView: vscode.TreeView<AttentionTreeItem>;
  /**
   * Repo-scoped attention sweep (#93) — evaluates each workspace repo for
   * standing blockers with no run in flight. Not a daemon: it fires on
   * activation, on an Action Center refresh, on a conservative timer, and after
   * a run terminates.
   */
  attentionSweepService: AttentionSweepService;
}

/**
 * Module-level tracking for extension-initiated stage runs.
 * Used to distinguish between extension-initiated and chat-initiated runs.
 * @see Issue #81 - Pipeline auto-continues even for chat commands
 */
let activeExtensionExecutions: Set<PipelineStage> = new Set();

/**
 * Track which issues have fired the pipeline.complete IPC event from the Go scheduler.
 * Used to skip the duplicate pipeline-finish history write for Go-driven runs.
 * Go scheduler writes the authoritative record (with real token/cost data) via
 * pipeline.complete — the pipeline-finish bookend write must be skipped to avoid
 * zero-cost ghost records in execution history.
 * @see Issue #2545 - Pipeline-finish bookend writes duplicate zero-cost ghost records
 */
const pipelineCompleteIssues = new Set<number>();

/** Debounce timer for concurrent fillSlots — coalesces rapid enqueues */
let debouncedFillSlotsTimer: ReturnType<typeof setTimeout> | null = null;

/**
 * Resolved git root for .nightgauge directory placement.
 * Ensures pipeline files are always at repository root, not subdirectories.
 */
let nightgaugeRoot: string | null = null;

/**
 * Lazy-initialized PipelineSummary panel, created on first pipeline completion.
 */
let pipelineSummary: PipelineSummary;

/**
 * Lazy-initialized SettingsPanel (reserved for future use).
 */
let settingsPanel: SettingsPanel;

/**
 * Resolve the root path used to construct the agent runner (IssueQueueService /
 * ConcurrentPipelineManager / transitively AgentCommandStreamService).
 *
 * Previously these were gated strictly on `nightgaugeRoot` — the git root of
 * `workspaceFolders[0]` — which meant a multi-root `.code-workspace` where the
 * first folder isn't the intended target repo (or isn't resolvable at all)
 * could leave the runner unconstructed even though `WorkspaceManager` already
 * discovered every repo in the workspace. Prefer `nightgaugeRoot` when it
 * resolved (no behavior change for the common single-root case); otherwise
 * fall back to the first repository `WorkspaceManager` discovered, so the
 * runner still constructs whenever there is at least one known repo.
 *
 * This value only backs the manager's single-root DEFAULT WorktreeManager
 * (used for same-repo / non-cross-repo items). Per-command dispatch does not
 * depend on it — it resolves the correct target repo independently via
 * `ConcurrentPipelineManager.resolveWorktreeManager` /
 * `WorkspaceManager.findRepositoryByGitHub`.
 *
 * Returns null when there is truly nothing to run against (no git root and
 * no discovered repositories) — callers should skip runner construction
 * entirely in that case, matching prior behavior for the no-workspace case.
 *
 * @see Issue #4117 — agent runner gated on a single nightgaugeRoot
 */
export function resolveAgentRunnerRoot(
  nightgaugeRootValue: string | null,
  workspaceManagerValue: WorkspaceManager | null
): string | null {
  return nightgaugeRootValue ?? workspaceManagerValue?.getAllRepositories()[0]?.path ?? null;
}

/** The subset of {@link Logger} {@link resolveTerminalFunnelTarget} needs. */
export interface TerminalFunnelLogger {
  warn(message: string, data?: object): void;
}

/**
 * Split a terminating slot's `repoSlug` into the owner/repo the autonomous
 * terminal funnel is keyed on, or report that the funnel cannot run.
 *
 * Everything downstream of this split is fleet-level machinery, and which part
 * is lost depends on which terminal callback is asking — so the caller passes
 * the `consequence` and the warn names it. All three terminal callbacks
 * (completed, failed, deferred) funnel through here:
 *
 * - **completed** — `autonomousComplete(true, …)` is what tells the Go
 *   scheduler the run is over. Skip it and `NotifyComplete` →
 *   `onPipelineComplete` never runs, the run is never removed from
 *   `state.Running`, and its concurrency slot is held forever: the fleet stops
 *   dispatching, silently.
 * - **failed** — `autonomousComplete(false, …)` feeds the cascade circuit
 *   breaker, increments the lifetime failure cap, and reverts the board. A run
 *   that cannot name its repo is exactly the run the breaker should hear
 *   about; pre-#302 the skip was silent, so a fleet could fail indefinitely
 *   without ever tripping.
 * - **deferred** — the `blocked_dependency` signal is what returns the board
 *   to Ready and arms the blocker-close requeue.
 *
 * Total by construction: `repoSlug` crosses a JSON/IPC boundary, so a
 * non-string can arrive despite the declared type. Throwing inside a slot
 * handler would be strictly worse than the silent skip this function exists to
 * replace, so a non-string is reported the same way an unsplittable slug is.
 *
 * Visibility only: there is deliberately no fallback to a default repo here.
 * Guessing which repo a run belongs to would mis-attribute the breaker's
 * window, the failure cap, and the board write — worse than a loud skip.
 */
export function resolveTerminalFunnelTarget(
  repoSlug: string | undefined,
  issueNumber: number,
  consequence: string,
  log: TerminalFunnelLogger
): { owner: string; repo: string } | undefined {
  const refuse = (rendered: string): undefined => {
    log.warn(
      "Slot reached a terminal state with an unusable repoSlug — skipping the autonomous " +
        `terminal funnel: ${consequence}. This run is invisible to fleet safety.`,
      { issueNumber, repoSlug: rendered }
    );
    return undefined;
  };

  if (typeof repoSlug !== "string") {
    return refuse(repoSlug === undefined ? "<undefined>" : String(repoSlug));
  }
  const [owner, repo] = repoSlug.split("/");
  if (owner && repo) {
    return { owner, repo };
  }
  return refuse(repoSlug);
}

/**
 * What is lost when {@link resolveTerminalFunnelTarget} cannot name the repo,
 * per terminal callback. Kept beside the function so the three strings are
 * readable together and no call site invents its own wording.
 */
export const TERMINAL_FUNNEL_CONSEQUENCE = {
  completed:
    "the Go scheduler is never told this run completed, so its concurrency slot is " +
    "never freed and the fleet stops dispatching",
  failed:
    "the cascade breaker, the lifetime failure cap, and the board revert never hear " +
    "about this failure",
  deferred:
    "the deferral is never signalled — the board is not returned to Ready and the " +
    "blocker-close requeue will not fire",
} as const;

/**
 * Read GitHub labels for an issue from its issue context JSON file.
 * Returns undefined (graceful fallback) when the file is absent or malformed.
 */
export function readIssueLabels(issueNumber: number): string[] | undefined {
  if (!nightgaugeRoot) {
    return undefined;
  }
  try {
    const filePath = path.join(pipelineStateDir(nightgaugeRoot), `issue-${issueNumber}.json`);
    const raw = readFileSync(filePath, "utf8");
    const parsed = JSON.parse(raw) as { labels?: unknown };
    if (Array.isArray(parsed.labels)) {
      return parsed.labels.filter((l): l is string => typeof l === "string");
    }
  } catch {
    // File absent or unreadable — not an error condition
  }
  return undefined;
}

/**
 * Initialize ALL extension services, tree views, event wiring, and subscriptions.
 *
 * This is a pure extraction from extension.ts activate() — no logic changes.
 */
export async function initializeServices(
  context: vscode.ExtensionContext
): Promise<ExtensionServices> {
  // ── 1. SecretStorage & Logger ─────────────────────────────────────────

  // Initialize SecretStorageService for secure API key management (Issue #1056)
  SecretStorageService.initialize(context.secrets);

  // #2030: the IPC transport log (`ipc-client.log`) is extension-only — no Go
  // reader consumes it — so it is written under `context.logUri`, never the
  // workspace, per ADR-024 § 2. Set before any IpcClient instance can log.
  IpcClientBase.setExtensionLogDir(context.logUri.fsPath);

  // Initialize NotifierStatusTracker for live notifier send-outcome tracking (#3379)
  NotifierStatusTracker.initialize();

  // Initialize TokenStorage for typed platform token persistence (Issue #1465)
  // getHostKey resolves at call time so config is always current (#3722)
  const secretServiceForTokenStorage = SecretStorageService.getInstance()!;
  TokenStorage.initialize(secretServiceForTokenStorage, () =>
    resolvePlatformHostKey(ConfigBridge.getInstance().getPlatform())
  );

  // One-time migration: move legacy unscoped tokens to production-scoped keys (#3722)
  TokenStorage.getInstance()
    ?.migrateFromLegacy()
    .catch((err) => logger.warn("Legacy token migration failed", { error: err }));

  // Load the Gemini API key from SecretStorage for the processes that run
  // Gemini. It is never copied into process.env, which every child inherits.
  const secretService = SecretStorageService.getInstance();
  if (secretService) {
    // The historical contribution was an ordinary plaintext settings.json
    // value despite claiming SecretStorage. Migrate it once, then erase every
    // configuration scope before loading the key for child processes.
    await migrateLegacyGeminiApiKey(secretService);
    void loadGeminiApiKey(secretService).catch((err) =>
      logger.warn("Gemini API key load failed", { error: err })
    );
  }

  // ── License key — startup resolution (#3519, #3997) ────────────────────
  // The license key lives in SecretStorage for the extension's runtime
  // readers (LicensePreflight, TelemetryUploader) and in the Go binary's
  // OS-keychain entry for the CLI and every daemon, the one the extension
  // starts included, written through `nightgauge auth license set`
  // (licenseKeychainBridge). The daemon uses that stored key only when
  // platform.enabled is true (#2398). On startup:
  //   1. Warn about a license key embedded in the PROJECT config.yaml, and
  //      never import it (#2023): a repository file must not choose the key.
  //   2. migrateLicenseKeyAtStartup moves a MACHINE-config key into both
  //      stores (deleting the YAML line only once the keychain holds it) and
  //      reconciles SecretStorage with the keychain entry (#2027).
  // Cache the resolved key for sync consumers (LicensePreflight, TelemetryUploader).
  let cachedLicenseKey: string | undefined;
  // Declared before the SecretStorage listener below reads it (#4114).
  let offlineManager: OfflineManager | null = null;
  // Settles once the startup license reconciliation has set cachedLicenseKey.
  let licenseKeyReady: Promise<unknown> = Promise.resolve();

  const primaryWorkspaceForMigration = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;
  if (secretService) {
    const reconciliation = (async () => {
      const fsLib = await import("fs");
      const pathLib = await import("path");

      // 1. A key in the project config is never imported (#2023): the file
      //    comes from the repository, so importing it would let any clone
      //    replace the operator's key. Tell the user to remove it instead; the
      //    binary refuses the config until they do.
      if (primaryWorkspaceForMigration) {
        const cfgPath = pathLib.join(primaryWorkspaceForMigration, ".nightgauge", "config.yaml");
        if (fsLib.existsSync(cfgPath)) {
          const { key: foundKey } = extractLicenseKeyLine(fsLib.readFileSync(cfgPath, "utf-8"));
          if (foundKey) {
            void vscode.window.showWarningMessage(
              "Nightgauge: .nightgauge/config.yaml sets platform.license_key. It was not imported: " +
                "a repository file must not supply your license key. Remove the line, rotate the " +
                "key if it was ever committed, and set your own key in Nightgauge settings."
            );
          }
        }
      }

      // 2. Seed SecretStorage from the machine config when it has no value
      //    yet, store it in the keychain, and reconcile the two stores.
      cachedLicenseKey = await migrateLicenseKeyAtStartup({
        fs: fsLib,
        secrets: secretService,
        bridge: vscodeLicenseKeychainBridge(),
        secretKey: SECRET_KEYS.platformLicenseKey,
        machineConfigPath: getGlobalConfigPath(),
      });
    })();
    // The daemon spawn waits (bounded) for this, so it is never handed a
    // SecretStorage key that reconciliation drops (IpcClientBase).
    setLicenseReconciliation(reconciliation);
    licenseKeyReady = reconciliation.catch(() => undefined);
    reconciliation.catch((err) =>
      console.warn(
        "[services] license key migration failed:",
        err instanceof Error ? err.message : err
      )
    );
  }

  // Keep cache in sync when user updates the license key through the Settings panel.
  context.subscriptions.push(
    context.secrets.onDidChange((e) => {
      if (e.key === SECRET_KEYS.platformLicenseKey) {
        void secretService?.getSecret(SECRET_KEYS.platformLicenseKey).then((k) => {
          cachedLicenseKey = k;
          // The key is a credential for the online check (#4114).
          void offlineManager?.checkNow();
        });
      }
    })
  );

  // Initialize logger — bound to the shared main channel every retired
  // channel now folds into behind a subsystem prefix (#749).
  const logger = createMainLogger();
  logger.info("Activating Nightgauge extension");

  // Initialize status bar
  const statusBar = new StatusBarManager();

  // Migrate the legacy `.nightgauge/supercharge.yaml` to the checkout's
  // `performance-mode.yaml` (in `.git/nightgauge-worktree/`, ADR-024 § 7) on
  // first activation (Issue #3009).
  // Idempotent: short-circuits when the new file already exists. Surfaces a
  // one-time toast when migration actually runs so users see the mapping
  // (active=true → Maximum, active=false → Elevated).
  try {
    const primaryWorkspace = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;
    if (primaryWorkspace) {
      const migration = migrateSuperchargeToPerformanceMode(primaryWorkspace);
      if (migration.migrated && migration.mode) {
        const modeLabel = migration.mode.charAt(0).toUpperCase() + migration.mode.slice(1);
        vscode.window.showInformationMessage(
          `Supercharge replaced by performance modes — your previous setting was migrated to ${modeLabel}.`
        );
        logger.info("Migrated legacy supercharge.yaml to performance-mode.yaml", {
          mode: migration.mode,
          legacyBackupPath: migration.legacyBackupPath,
        });
      } else if (migration.error) {
        logger.warn("Performance-mode migration encountered a non-fatal error", {
          error: migration.error,
        });
      }
    }
  } catch {
    // Non-critical — read path falls back to DEFAULT_PERFORMANCE_MODE.
  }

  // Hydrate the performance-mode selector from persisted state so the status
  // bar reflects the active mode on activation.
  try {
    statusBar.setPerformanceMode(getPerformanceMode());
  } catch {
    // Non-critical — defaults to Elevated render if state cannot be read.
  }

  // Hydrate the custom per-stage-model badge from config (Issue #20) so the
  // status bar shows "Custom" on activation when pins are active.
  try {
    const nightgaugeRootForCustom = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;
    if (nightgaugeRootForCustom) {
      statusBar.setCustomOverridesActive(hasCustomStageOverrides(nightgaugeRootForCustom));
    }
  } catch {
    // Non-critical — badge stays off if config cannot be read.
  }

  // Warm the Codex model catalog once at activation so the first Maximum-mode
  // pipeline run doesn't have to parse the cache synchronously. The service
  // itself is file-backed — no network — so this is cheap. We log the top
  // tier so users can verify dynamic discovery picked the right model.
  try {
    const { CodexModelCatalogService } = await import("../services/CodexModelCatalogService");
    const catalog = new CodexModelCatalogService().listModels();
    if (catalog.length > 0) {
      logger.info("Codex model catalog warmed", {
        top: catalog[0],
        count: catalog.length,
      });
    }
  } catch {
    // Non-critical — Maximum mode falls back to the static default model.
  }

  // ── 2. Pipeline context ───────────────────────────────────────────────

  // Set initial pipeline running state for button visibility
  vscode.commands.executeCommand("setContext", "nightgauge.pipelineRunning", false);

  // Resolve nightgauge root (git root) for consistent .nightgauge directory placement
  // This ensures pipeline files are always at repository root, even when
  // VSCode workspace is opened in a subdirectory.
  const workspaceRootForNightgauge = getWorkspaceRoot();
  if (workspaceRootForNightgauge) {
    nightgaugeRoot = await getNightgaugeRoot(workspaceRootForNightgauge);
    // Fill the clone-layout cache for the git root before any service reads
    // per-clone data, so the synchronous helpers never spawn git (#2037).
    await primeCloneLayouts([nightgaugeRoot]);
    logger.info("Resolved nightgauge root", {
      workspaceRoot: workspaceRootForNightgauge,
      nightgaugeRoot,
    });

    // Only scaffold .nightgauge/.gitignore and its subdirectories after
    // the repo has been initialized (i.e. .nightgauge/config.yaml exists).
    // Previously this ran on every activation and caused an .nightgauge/
    // folder to appear in every workspace the extension touched — even ones
    // the user never intended to onboard. Now the user opts in by running
    // /nightgauge:repo-init from the welcome view.
    const alreadyInitialized = await isRepoInitialized(nightgaugeRoot);
    await vscode.commands.executeCommand(
      "setContext",
      "nightgauge.repoInitialized",
      alreadyInitialized
    );
    if (alreadyInitialized) {
      ensureGitignore(nightgaugeRoot)
        .then((result) => {
          if (result.created) {
            logger.info("Created .nightgauge/.gitignore");
          } else if (result.updated) {
            if (result.carried) {
              logger.warn(
                "Updated .nightgauge/.gitignore; rules found outside its Local additions " +
                  "section were moved into it",
                { carried: result.carried }
              );
            } else {
              logger.info("Updated .nightgauge/.gitignore to latest version");
            }
          } else if (result.deferred) {
            logger.warn(
              "The committed .nightgauge/.gitignore is older than the current template. " +
                "Its current rules apply on this machine via .git/info/exclude; upgrade " +
                "the committed file through a pull request (#1875)."
            );
          }
        })
        .catch((error) => {
          logger.warn("Failed to ensure .nightgauge/.gitignore", { error });
        });

      // …and every OTHER repo in the workspace manifest (#332). Only the
      // primary root was ever reached, so sibling repos kept a hand-written
      // .gitignore predating the #326 generator — with no `/knowledge/` rule,
      // which is what turned the pipeline's own scaffold into a permanent
      // "uncommitted changes" verdict and deadlocked nine worktrees.
      ensureWorkspaceGitignores(nightgaugeRoot)
        .then((results) => {
          for (const r of results) {
            if (r.error) {
              logger.warn("Failed to ensure .nightgauge/.gitignore for workspace repo", {
                repo: r.name,
                root: r.root,
                error: r.error,
              });
            } else if (r.deferred) {
              logger.warn(
                "Committed .nightgauge/.gitignore is older than the current template; " +
                  "applied its rules via .git/info/exclude. Upgrade it through a pull request.",
                { repo: r.name, root: r.root }
              );
            } else if (r.created || r.updated) {
              logger.info("Refreshed .nightgauge/.gitignore for workspace repo", {
                repo: r.name,
                created: r.created,
                updated: r.updated,
              });
            }
          }
        })
        .catch((error) => {
          logger.warn("Workspace .nightgauge/.gitignore propagation failed", { error });
        });
    } else {
      logger.info(
        "Skipping .nightgauge scaffold — repo not initialized (run /nightgauge:repo-init)"
      );
    }

    // First-run onboarding (Issue #4155): auto-open the Getting Started panel
    // exactly once per install, the first time this workspace hasn't been
    // initialized yet. Reuses the `alreadyInitialized` signal computed above
    // instead of re-deriving it — see maybeShowGettingStartedOnActivate and
    // onboardingGate.ts for the activation-condition logic.
    void maybeShowGettingStartedOnActivate(context, alreadyInitialized, logger);

    // Watch for config.yaml appearing/disappearing so the welcome view flips
    // automatically when the user runs repo-init in a terminal.
    try {
      const configGlob = new vscode.RelativePattern(
        workspaceRootForNightgauge,
        ".nightgauge/config.yaml"
      );
      const watcher = vscode.workspace.createFileSystemWatcher(configGlob);
      const onChange = () => refreshRepoInitializedContext(nightgaugeRoot, logger);
      watcher.onDidCreate(onChange);
      watcher.onDidDelete(onChange);
      context.subscriptions.push(watcher);
    } catch (error) {
      logger.warn("Failed to create config.yaml watcher", { error });
    }
  }

  // Register quickstart onboarding commands (usable even before init).
  registerQuickstartCommands(context, nightgaugeRoot, logger);

  // ── 3. Setup services ────────────────────────────────────────────────

  // Initialize plugin setup service and check for Claude Code plugins
  const pluginSetupService = new PluginSetupService(context);
  pluginSetupService.checkAndPromptSetup().catch((error) => {
    logger.warn("Plugin setup check failed", { error });
  });
  context.subscriptions.push(pluginSetupService);

  // Initialize Codex setup service and check for Codex command installation
  const codexSetupService = new CodexSetupService(context);
  codexSetupService.checkAndPromptSetup().catch((error) => {
    logger.warn("Codex setup check failed", { error });
  });
  context.subscriptions.push(codexSetupService);

  // Initialize Grok setup service and check for Grok skill installation
  const grokSetupService = new GrokSetupService(context);
  grokSetupService.checkAndPromptSetup().catch((error) => {
    logger.warn("Grok setup check failed", { error });
  });
  context.subscriptions.push(grokSetupService);

  // OpenCode: prompt only when the `opencode` CLI is on PATH (#1671)
  const openCodeSetupService = new OpenCodeSetupService(context);
  openCodeSetupService.checkAndPromptSetup().catch((error) => {
    logger.warn("OpenCode setup check failed", { error });
  });
  context.subscriptions.push(openCodeSetupService);

  // ── 4. Notification service ───────────────────────────────────────────

  // Initialize notification service for sounds and alerts
  const notificationService = new NotificationService();

  // ── 5. Core services ─────────────────────────────────────────────────

  let pipelineStateService: PipelineStateService | null = null;
  let workspaceManager: WorkspaceManager | null = null;
  let workspaceInitPromise: Promise<void> | undefined;
  let repositoryContextLoader: RepositoryContextLoader | null = null;
  let configBridge: ConfigBridge = ConfigBridge.getInstance();
  let discordService: DiscordService | null = null;
  let notifier: NotificationDispatcher | null = null;
  // RepositorySwitcher removed — multi-repo is now native to the pipeline
  let repositoriesTreeProvider: RepositoriesTreeProvider | null = null;
  let repositoriesDnDController: RepositoriesDragAndDropController | null = null;
  let runtimeStateStoreInstance: RuntimeStateStore | null = null;
  let sequentialRepoConfigService: SequentialRepoConfigService | null = null;
  let enabledReposConfigService: EnabledReposConfigService | null = null;
  let automationService: AutomationService | null = null;

  // Shared getter — resolves the current platform base URL on every call so
  // all services pick up config changes without an extension restart (#3719).
  const getPlatformUrl = () => resolvePlatformBaseUrl(ConfigBridge.getInstance().getPlatform());

  // Initialize PipelineStateService for unified state management (Issue #154)
  // Use nightgaugeRoot (git root) instead of workspace root for correct file placement
  if (nightgaugeRoot) {
    pipelineStateService = PipelineStateService.getInstance(nightgaugeRoot);

    // Check for crash recovery on startup
    pipelineStateService.recoverFromCrash().catch((error) => {
      logger.warn("Pipeline crash recovery failed", { error });
    });

    // Reconcile local state with GitHub (clears stale state for closed issues)
    pipelineStateService.reconcileWithGitHub().catch((error) => {
      logger.warn("Pipeline GitHub reconciliation failed", { error });
    });

    // Restore paused context on extension activation (Issue #535)
    // This ensures the UI shows the correct play/pause button after
    // VS Code restart or extension reload.
    pipelineStateService
      .getState()
      .then((state) => {
        if (state) {
          // Restore paused context flag
          vscode.commands.executeCommand("setContext", "nightgauge.pipelinePaused", state.paused);
          // If pipeline exists but is paused, set running to false
          // so the play button appears instead of pause
          if (state.paused) {
            vscode.commands.executeCommand("setContext", "nightgauge.pipelineRunning", false);
            logger.info("Pipeline paused state restored from disk", {
              issueNumber: state.issue_number,
              paused: state.paused,
            });
          }
        }
      })
      .catch((error) => {
        logger.warn("Failed to restore paused context", { error });
      });

    // Clean up orphaned context files from previous pipeline runs
    // Only cleans files older than 24 hours to avoid disrupting active work
    pipelineStateService.cleanOrphanedFiles(24).then((result) => {
      if (result.cleaned.length > 0) {
        logger.info("Cleaned orphaned pipeline files", {
          cleaned: result.cleaned,
        });
      }
      if (result.errors.length > 0) {
        logger.warn("Errors during orphan cleanup", { errors: result.errors });
      }
    });

    // Clean up old execution history JSONL files (Issue #649)
    // Retention is read from pipeline.logs.history_retention_days (config.yaml),
    // defaulting to 90 days when unset (Issue #674)
    ExecutionHistoryWriter.cleanupOldFiles(nightgaugeRoot)
      .then((result) => {
        if (result.deleted.length > 0) {
          logger.info("Cleaned old execution history files", {
            deleted: result.deleted,
          });
        }
      })
      .catch((err) => {
        logger.warn("Execution history cleanup failed", { err });
      });

    context.subscriptions.push(pipelineStateService);

    // Initialize AutomationService for workflow automation triggers (Issue #137).
    // Skip on uninitialized repos — initialize() calls fs.mkdir on
    // cloneLogsDir(root) which would resurrect the folder we just
    // intentionally skipped in ensureGitignore.
    if (await isRepoInitialized(nightgaugeRoot)) {
      automationService = new AutomationService(pipelineStateService, nightgaugeRoot);
      automationService.initialize().catch((error) => {
        logger.warn("AutomationService initialization failed", { error });
      });
      context.subscriptions.push(automationService);
    }

    // Initialize WorkspaceManager for multi-repository support (Issue #324)
    // Uses nightgaugeRoot as workspace root and workspaceState for session persistence
    workspaceManager = WorkspaceManager.getInstance(nightgaugeRoot, context.workspaceState);
    // initialize() is intentionally NOT awaited here so the rest of the
    // synchronous service setup can proceed immediately. The onWorkspaceChanged
    // handler (registered in section 10) will fire once initialize() completes.
    // However, because there are `await` statements between here and section 10,
    // initialize() may resolve and fire its event *before* the handler is
    // registered. To guard against this race, section 10 also performs a manual
    // startup sync after handler registration. See "Startup sync" comment below.
    workspaceInitPromise = workspaceManager.initialize().catch((error) => {
      logger.warn("WorkspaceManager initialization failed", { error });
    });
    context.subscriptions.push(workspaceManager);
    logger.info("WorkspaceManager initialized", {
      mode: workspaceManager.detectWorkspaceMode(),
    });

    // Initialize RepositoryContextLoader for repository-scoped paths (Issue #327)
    // Must be initialized after WorkspaceManager
    repositoryContextLoader = RepositoryContextLoader.getInstance();
    repositoryContextLoader.initialize(workspaceManager).catch((error) => {
      logger.warn("RepositoryContextLoader initialization failed", { error });
    });
    context.subscriptions.push(repositoryContextLoader);
    logger.info("RepositoryContextLoader initialized");

    // Connect PipelineStateService to RepositoryContextLoader for repository-scoped paths
    pipelineStateService.setContextLoader(repositoryContextLoader);

    // Initialize RuntimeStateStore — memento-backed runtime config tier (Issue #3335)
    // Phase 2 of epic #3313. The store is wired through ConfigBridge so the
    // 7-tier merge engine sees runtime values. Phase 3 (#3336) migrated the
    // four UI writers (sequential / max_concurrent / enabled_repos /
    // pipeline.max_concurrent) to write through this store.
    runtimeStateStoreInstance = new RuntimeStateStore(context.globalState, context.workspaceState);
    context.subscriptions.push(runtimeStateStoreInstance);
    logger.info("RuntimeStateStore initialized");

    // Initialize ConfigBridge for unified 7-tier config access (Issue #473, #3335)
    // Must be initialized after WorkspaceManager - provides typed config getters
    // and fires onConfigChanged events when config files change
    configBridge = ConfigBridge.getInstance();
    try {
      await configBridge.initialize(workspaceManager, nightgaugeRoot, runtimeStateStoreInstance);
    } catch (error) {
      logger.warn("ConfigBridge initialization failed", { error });
    }
    context.subscriptions.push(configBridge);
    logger.info("ConfigBridge initialized");

    // Platform credentials are stored per host, and the host key is
    // derived from config — which is only readable from here on, since
    // TokenStorage was constructed before the first reload() above. Tell
    // storage whenever the effective host moves, so everything holding a value
    // read from it re-reads against the new bucket. Without this the Go daemon
    // keeps whatever credential it was handed during the unloaded-config
    // window, and the user-scoped analytics routes fail until a manual
    // sign-out/sign-in (#797).
    const tokenStorageForHostChanges = TokenStorage.getInstance();
    if (tokenStorageForHostChanges) {
      context.subscriptions.push(
        configBridge.onPlatformHostChanged((evt) => {
          logger.info("Platform host changed — re-keying platform credentials", {
            previousHost: evt.previousHost,
            newHost: evt.newHost,
          });
          tokenStorageForHostChanges.notifyHostChanged();
        })
      );
    }

    // #3641 — autonomous policy services. After Phase 3 (#3336) routed
    // writes through RuntimeStateStore (workspaceState memento), #3641
    // reclassified these keys to Machine tier because workspaceState is
    // per-workspace-folder-URI and therefore breaks under git worktrees.
    // Writes now target ~/.nightgauge/config.yaml via
    // NightgaugeYamlService.writeGlobal(); reads still come through the
    // 7-tier merge engine via ConfigBridge. The RuntimeStateStore is
    // retained for best-effort cleanup of legacy memento entries.
    const machineYamlWriter = new NightgaugeYamlService(nightgaugeRoot ?? "");
    context.subscriptions.push(machineYamlWriter);
    sequentialRepoConfigService = createSequentialRepoConfigService(
      runtimeStateStoreInstance,
      configBridge,
      machineYamlWriter
    );
    enabledReposConfigService = createEnabledReposConfigService(
      runtimeStateStoreInstance,
      configBridge,
      machineYamlWriter
    );

    // Issue #3650 (Part C) — defensive cleanup of stale `autonomous.enabled_repos`
    // runtime mementos in THIS workspace, run on every activation.
    //
    // Why this is needed: `runLegacyKeysMigration` (Issue #3338) is gated by a
    // *globalState* STATE_KEY, so it runs at most once per VSCode install —
    // not once per workspace. In a multi-worktree setup (e.g. the user has
    // `nightgauge`, `acme-platform`, `acme-mobile`,
    // `acme-dashboard` all open across separate windows), the
    // migration's `promoteV1MementoToMachine` step clears the v1 memento ONLY
    // for the workspace it ran in. Every other workspace keeps its stale
    // workspaceState memento at `nightgauge.runtime.autonomous.enabled_repos`,
    // which the merge engine's runtime tier (priority above the machine YAML
    // we now write) overlays back on top of the machine value every reload.
    //
    // Symptom: clicking a single repo's checkbox in the autonomous tree view
    // appears to succeed (machine YAML is rewritten correctly), but the
    // immediate post-write reload re-reads the stale workspaceState overlay
    // and the row visually flips back to its pre-click state. This was the
    // user-reported "Flutter checkbox un-checks itself" bug — Flutter is
    // omitted from the stale runtime list in workspaces that never ran the
    // migration, so the bounce only affects the repo(s) missing from that
    // legacy list.
    //
    // We deliberately clear BOTH scopes (workspace + global) every activation
    // rather than gating on another STATE_KEY: the operation is idempotent
    // (memento.update(key, undefined) is a no-op when absent), and the
    // additional safety against future legacy-key regressions outweighs the
    // tiny startup cost (two memento writes). The machine YAML is the
    // authoritative source post-#3641 — there is no legitimate reason for a
    // runtime overlay to exist at this path anymore.
    void (async () => {
      try {
        await runtimeStateStoreInstance.delete("autonomous.enabled_repos", {
          scope: "workspace",
        });
        await runtimeStateStoreInstance.delete("autonomous.enabled_repos", {
          scope: "global",
        });
        // Refresh ConfigBridge so the cleared snapshot is reflected in the
        // first effective read after activation — without this, the initial
        // tree render could still see the stale overlay until the next file
        // event triggers a reload.
        await configBridge.reload();
      } catch (err) {
        // Best-effort — defensive cleanup that fails should not block
        // activation. The bounce will recur for this user on the next click
        // but the rest of the extension remains functional.
        logger.warn("autonomous.enabled_repos runtime cleanup failed (non-fatal)", {
          error: err instanceof Error ? err.message : String(err),
        });
      }
    })();

    // Initialize OfflineManager for platform health monitoring (Issue #1459)
    const platformConfig = configBridge.getEffectiveConfig()?.config?.platform;
    const healthCheckConfig = platformConfig?.health_check;
    // IPC-backed health checker adapter (#2090) — delegates to Go binary
    const ipcHealthChecker = {
      async checkHealth(): Promise<{
        reachable: boolean;
        degraded?: boolean;
        signInRefused?: boolean;
      }> {
        try {
          const resp = await IpcClient.getInstance().platformHealthCheck();
          const degraded = resp.status !== "ok";
          return { reachable: true, degraded };
        } catch (err) {
          // A 401/403 is a refused credential, not an unreachable host (#4114).
          return isSignInRefusal(err)
            ? { reachable: false, signInRefused: true }
            : { reachable: false };
        }
      },
    };

    offlineManager = new OfflineManager(
      {
        getBaseUrl: getPlatformUrl,
        intervalMs: healthCheckConfig?.interval_ms,
        timeoutMs: healthCheckConfig?.timeout_ms,
        failureThreshold: healthCheckConfig?.failure_threshold,
        // The credential Go bears on the check: the platform access token, else
        // the license key. None stored → `signed_out`, no request (#4114).
        // Go also bears NIGHTGAUGE_API_KEY / NIGHTGAUGE_LICENSE_KEY from the
        // environment, so those count as a stored credential too.
        getCredential: async () => {
          await licenseKeyReady;
          return (
            (await TokenStorage.getInstance()?.retrieve("accessToken")) ||
            cachedLicenseKey ||
            process.env.NIGHTGAUGE_API_KEY?.trim() ||
            process.env.NIGHTGAUGE_LICENSE_KEY?.trim() ||
            null
          );
        },
      },
      ipcHealthChecker,
      logger
    );
    offlineManager.start();
    offlineManager.register("skillResolve", () => "community");
    context.subscriptions.push(offlineManager);

    // Forward OfflineManager state to the process-wide ConnectivityStateBus so
    // skillRunner.ts can gate stall-kill on offline state without taking a
    // direct OfflineManager reference (Issue #3203).
    ConnectivityStateBus.set(offlineManager.state);
    context.subscriptions.push(
      offlineManager.onStateChanged((evt) => {
        ConnectivityStateBus.set(evt.current);
      })
    );

    logger.info("OfflineManager initialized", { baseUrl: getPlatformUrl() });

    // Initialize the chat notifiers and wrap them in a NotificationDispatcher
    // so a further provider can be added without re-wiring bootstrap. The
    // dispatcher owns lifecycle disposal — adding it to context.subscriptions
    // is enough to dispose every wrapped notifier. Issue #3372 introduced the
    // dispatcher; #3373 added Mattermost; #3374 adds per-channel routing
    // rules; #1071 adds Slack.
    discordService = new DiscordService(pipelineStateService, configBridge, logger);
    const mattermostService = new MattermostService(pipelineStateService, configBridge, logger);
    const slackService = new SlackService(pipelineStateService, configBridge, logger);

    // Issue #3605 bullet C: wire the autonomous safety-pause notifier to
    // DiscordService.notifySafetyPause so cascading-failure / rate-limit
    // pauses surface to Discord in addition to the VSCode toast.
    // setAutonomousSafetyNotifier is module-scoped in autonomousCommands so
    // the wiring lives wherever the lifecycle of the DiscordService lives.
    // The dynamic import keeps bootstrap free of a top-level dependency on
    // the commands module (cycle avoidance).
    void import("../commands/autonomousCommands").then((mod) => {
      mod.setAutonomousSafetyNotifier((triggeredBy, reason) =>
        discordService!.notifySafetyPause(triggeredBy, reason)
      );
    });

    // Build routing rules from config and construct a NotificationRouter.
    // Pair-registry: ids must match notifiers[] entries in config (ADR-001).
    const rawNotifiers = configBridge.getEffectiveConfig()?.config?.notifiers ?? [];
    let validatedRules: NotifierRoutingRule[] = [];

    // Surface schema validation errors for the notifiers block as a VSCode warning.
    // Only use validated rules — invalid configs fall back to no-routing (all events delivered).
    if (rawNotifiers.length > 0) {
      const { NotifiersConfigSchema } = await import("../config/schema");
      const parseResult = NotifiersConfigSchema.safeParse(rawNotifiers);
      if (parseResult.success) {
        validatedRules = parseResult.data;
      } else {
        const firstError = parseResult.error.issues[0];
        const message = firstError ? firstError.message : "Invalid notifiers config";
        const choice = await vscode.window.showWarningMessage(
          `Nightgauge: Invalid notifiers config — ${message}`,
          "Open Config"
        );
        if (choice === "Open Config") {
          const workspaceRoot = getWorkspaceRoot() ?? "";
          const configUri = vscode.Uri.file(path.join(workspaceRoot, ".nightgauge", "config.yaml"));
          await vscode.window.showTextDocument(configUri);
        }
      }
    }

    const router = new NotificationRouter(validatedRules);
    notifier = new NotificationDispatcher(
      [
        { id: "discord", notifier: discordService },
        { id: "mattermost", notifier: mattermostService },
        { id: "slack", notifier: slackService },
      ],
      logger,
      router
    );
    notifier.initialize().catch((error) => {
      logger.warn("Notifier initialization failed", { error });
    });
    context.subscriptions.push(notifier);

    // Wire the Mattermost slash-command dispatcher (#3376 + #3377).
    // The authorize closure calls notifications.checkAuthorization on the Go binary,
    // which performs user-mapping lookup, permission cache check, and audit logging.
    const ipcInstance = IpcClient.getInstance();
    const mattermostCommandDispatcher = new MattermostCommandDispatcher(
      ipcInstance,
      logger,
      async (event) => {
        const cmd = event.parsed_command;
        // Resolve repo slug: use explicit --repo flag from command, then fall
        // back to project.default_repo from config (for pause/resume/stop).
        let repoSlug = cmd.repo ?? "";
        if (!repoSlug) {
          try {
            const projCfg = await ipcInstance.configGetProjectConfig();
            if (projCfg.defaultRepo && projCfg.owner) {
              repoSlug = `${projCfg.owner}/${projCfg.defaultRepo}`;
            }
          } catch {
            // Config unavailable — let Go side handle empty repo slug (deny).
          }
        }
        const result = await ipcInstance.notificationsCheckAuthorization(
          event.user_id ?? "",
          cmd.type,
          repoSlug,
          event.channel_id ?? ""
        );
        return {
          allowed: result.allowed,
          reason: result.reason,
          mappedIdentity: result.mappedIdentity,
        };
      }
    );
    context.subscriptions.push(mattermostCommandDispatcher);

    // Initialize RepositoriesTreeProvider for repositories view (Issue #329)
    // Must be initialized after WorkspaceManager. Pass factory so the view
    // never calls new ProjectBoardService() directly (IWorkItemProvider boundary).
    // Pass the runtime-tier services (Phase 3 of #3313 / #3336) so the view
    // reads/writes per-repo concurrency and enabled_repos through the runtime
    // tier rather than touching .nightgauge/config.yaml.
    repositoriesTreeProvider = new RepositoriesTreeProvider(
      workspaceManager,
      (path) => new ProjectBoardService(path),
      {
        sequentialRepoConfigService,
        enabledReposConfigService,
      }
    );
    context.subscriptions.push(repositoriesTreeProvider);

    // Create drag-and-drop controller for the Repositories tree view (Issue #2189)
    repositoriesDnDController = new RepositoriesDragAndDropController(repositoriesTreeProvider);
    repositoriesDnDController.setLogger(logger);
    // Wire provider refresh after a cross-status drop
    repositoriesDnDController.setRepoRefreshCallback((repoName) => {
      repositoriesTreeProvider!.refreshRepository(repoName);
    });
    context.subscriptions.push(repositoriesDnDController);

    // Create tree view for repositories (with DnD support).
    // `manageCheckboxStateManually: true` lets the provider compute checkbox
    // state from config.yaml (autonomous.enabled_repos) rather than having
    // VS Code persist independent checkbox state.
    const repositoriesTreeView = vscode.window.createTreeView("nightgauge.repositoriesView", {
      treeDataProvider: repositoriesTreeProvider,
      showCollapseAll: true,
      dragAndDropController: repositoriesDnDController,
      manageCheckboxStateManually: true,
    });
    context.subscriptions.push(repositoriesTreeView);

    // Forward checkbox toggles to the provider so the autonomous enabled_repos
    // allowlist stays in sync with what the user checks/unchecks inline.
    context.subscriptions.push(
      repositoriesTreeView.onDidChangeCheckboxState((event) => {
        void repositoriesTreeProvider!.handleCheckboxChange(event);
      })
    );

    // Connect TreeView to provider for title updates
    repositoriesTreeProvider.setTreeView(repositoriesTreeView);

    // Set multi-repo mode context for view visibility
    vscode.commands.executeCommand(
      "setContext",
      "nightgauge.multiRepoMode",
      workspaceManager.isMultiWorkspace()
    );

    // Prime the view-title auto-refresh toggle context so the correct icon
    // shows on initial render (pause vs resume).
    vscode.commands.executeCommand(
      "setContext",
      "nightgauge.repositoriesAutoRefresh",
      repositoriesTreeProvider.isAutoRefreshEnabled()
    );

    logger.info("RepositoriesTreeProvider initialized", {
      repoCount: workspaceManager.getRepositoryCount(),
    });
  }

  // ── 6. HeadlessOrchestrator ───────────────────────────────────────────

  // Create HeadlessOrchestrator for CLI-based pipeline execution and batch operations
  const headlessOrchestrator = new HeadlessOrchestrator(pipelineStateService ?? null, logger);
  context.subscriptions.push(headlessOrchestrator);

  // Startup reconcile sweep (#106, Requirement 5): reclaim worktrees left
  // behind by a prior crash (window reload, kill) that never reached the
  // completion-funnel cleanup. Fire-and-forget — must never block activation.
  void headlessOrchestrator.runStartupWorktreeSweep();

  // Connect HeadlessOrchestrator to RepositoryContextLoader if available
  if (repositoryContextLoader) {
    headlessOrchestrator.setContextLoader(repositoryContextLoader);
  }

  // The machine's windows share one platform agent, so they agree through
  // the remote-run ledger on who answers a run verb (#2357) and on which
  // window holds a paused run a reload ended (#2339). Without a
  // machine-state directory there is none: a verb no window holds is left to
  // expire, and every window that finds such a run holds it.
  const stateHome = resolveStateHome();
  const remoteRunLedger = stateHome
    ? new RemoteRunLedger(path.join(stateHome, REMOTE_RUN_LEDGER_DIR))
    : undefined;
  if (remoteRunLedger) context.subscriptions.push(remoteRunLedger);

  // Paused runs a window reload ended, by the platform run id their snapshot
  // names (#2339). The scan below can find them before the pipeline manager
  // exists; the holds wait until it does. The manager holds each one for the
  // platform's verbs and refuses a resume with the reason, a platform cancel
  // consumes the snapshot, and the Resume prompt gives the hold up.
  const reloadInterruptedHolds = new ReloadInterruptedRunHolds(remoteRunLedger);

  // Restore paused pipeline state from runtime-*.json files (Issue #2008)
  // The existing getState() call above returns null on startup since Go hasn't
  // emitted pipeline.stateChanged yet. Scanning runtime files directly gives us
  // the persisted pause flag without requiring the Go binary to be running.
  //
  // #307 stale-stub sweep: BEFORE trusting a runtime file, classify it. A stub
  // with empty repo/stage (the never-cleaned "initialized" snapshot the Go IPC
  // server used to strand in the launch repo), or one whose `repo` field does
  // not match the repo that contains it, is cross-contamination from a
  // concurrent multi-repo run — ignore it AND delete it so it can never be
  // resurrected as a zombie run in a repo that never ran the issue.
  // Every repository of the window, primary first, one scan per clone (two
  // worktrees of one clone share its pipeline directory). A platform run of a
  // linked repository pauses in that repository's clone, so scanning only the
  // primary one left such a run unheld after a reload (#2339).
  const pausedScanTargets: PausedScanTarget[] = [];
  {
    const seenDirs = new Set<string>();
    const repositories = workspaceManager?.getAllRepositories() ?? [];
    const addTarget = (root: string, primary: boolean): void => {
      if (!isUsableWorkspaceRoot(root)) return;
      let pipelineDir: string;
      try {
        pipelineDir = pipelineStateDir(root);
      } catch {
        return;
      }
      if (seenDirs.has(pipelineDir)) return;
      seenDirs.add(pipelineDir);
      // Best-effort: the "owner/repo" (or short name) of the repo that owns
      // this pipeline dir, for the stub sweep's repo-mismatch check.
      // Undefined → mismatch check is skipped (empty-identity check still
      // applies).
      const containing = repositories.find((r) => r.path === root);
      const gh = containing?.github;
      pausedScanTargets.push({
        pipelineDir,
        containingRepoSlug: gh ? `${gh.owner}/${gh.repo}` : containing?.name,
        ...(primary ? {} : { repo: gh ? { owner: gh.owner, repo: gh.repo } : null }),
      });
    };
    if (nightgaugeRoot) addTarget(nightgaugeRoot, true);
    for (const repository of repositories) addTarget(repository.path, false);
  }

  // Restore paused pipeline state from runtime-*.json files (Issue #2008)
  // The existing getState() call above returns null on startup since Go hasn't
  // emitted pipeline.stateChanged yet. Scanning runtime files directly gives us
  // the persisted pause flag without requiring the Go binary to be running.
  //
  // #307 stale-stub sweep: BEFORE trusting a runtime file, classify it. A stub
  // with empty repo/stage (the never-cleaned "initialized" snapshot the Go IPC
  // server used to strand in the launch repo), or one whose `repo` field does
  // not match the repo that contains it, is cross-contamination from a
  // concurrent multi-repo run — ignore it AND delete it so it can never be
  // resurrected as a zombie run in a repo that never ran the issue
  // (scanPausedSnapshots).
  if (pausedScanTargets.length > 0) {
    (async () => {
      try {
        const paused: PausedSnapshot[] = [];
        for (const target of pausedScanTargets) {
          paused.push(...(await scanPausedSnapshots(target, logger)));
        }
        if (paused.length === 0) return;
        vscode.commands.executeCommand("setContext", "nightgauge.pipelinePaused", true);
        vscode.commands.executeCommand("setContext", "nightgauge.pipelineRunning", false);
        // Every run a reload ended is held before the first prompt waits for
        // the operator, and a Resume consumes its snapshot before it starts
        // the new run, so it starts none for a run the platform cancelled
        // meanwhile (pausedRunRestore).
        await restorePausedRuns(paused, {
          holds: reloadInterruptedHolds,
          ask: (issueNumber) =>
            vscode.window.showInformationMessage(
              `Pipeline for #${issueNumber} is paused. Resume from where you left off?`,
              "Resume",
              "Cancel"
            ),
          resume: async (issueNumber, repo, visibility) => {
            if (repo) {
              // A run of another repository of the window: the single-run
              // path below only runs the primary repository, so the issue is
              // queued, routed to its own repository (as a platform trigger
              // is). The queue resolves its title and labels as it runs.
              const queued = issueQueueService
                ? await issueQueueService.enqueue(issueNumber, `#${issueNumber}`, [], undefined, {
                    repoOverride: repo,
                    ...(visibility === "private" ? { visibility } : {}),
                  })
                : null;
              if (!queued) {
                logger.error("Failed to resume paused pipeline — the queue did not take it", {
                  issueNumber,
                  repo: `${repo.owner}/${repo.repo}`,
                });
              }
              return;
            }
            if (pipelineStateService) {
              // Say it out loud when nothing was cleared on the Go side.
              // The resume runs BEFORE `runPipeline` installs an identity,
              // so `setPaused` refuses and only the in-memory flag moves.
              // ADR-017 step 8 fixes this by construction (pause-restore
              // parses the id from the claimed filename and installs it
              // via `beginRun` after winning the rename); until then the
              // log is the record, not a claim of success.
              const clearedOnGo = await pipelineStateService.resumePipeline();
              if (!clearedOnGo) {
                logger.warn(
                  "Resume was not persisted — no run identity installed yet (ADR-017 step 8). " +
                    "The in-memory pause flag is cleared; Go still holds the paused state.",
                  { issueNumber }
                );
              }
            }
            headlessOrchestrator
              .runPipeline(issueNumber, undefined, undefined, undefined, visibility)
              .catch((err) => {
                logger.error("Failed to resume paused pipeline", { err });
              });
          },
          gone: (issueNumber) => {
            void vscode.window.showInformationMessage(
              `Nightgauge: the paused pipeline for #${issueNumber} was cancelled from the platform ` +
                "or resumed in another window, so it was not resumed here."
            );
          },
          logger,
        });
      } catch {
        // Non-critical — skip if pipeline dir doesn't exist
      }
    })();
  }

  // ── 7. IssueQueueService ──────────────────────────────────────────────

  let issueQueueService: IssueQueueService | null = null;
  let concurrentPipelineManager: ConcurrentPipelineManager | null = null;
  let slotOutputManager: SlotOutputManager | null = null;

  // Forward-declare treeProvider so concurrent pipeline callbacks can reference it.
  // Actual creation happens in step 8, but the callbacks only fire after
  // pipelines start (well after this function returns).
  let treeProvider: PipelineTreeProvider;
  let projectBoardService: ProjectBoardService;

  // Initialize IssueQueueService for queue management (Issue #236, #305)
  // Use nightgaugeRoot (git root) for correct .nightgauge directory location,
  // falling back to the first repo WorkspaceManager discovered when no single
  // nightgaugeRoot resolved (multi-root .code-workspace) — see #4117. Gating on
  // `runnerRoot` instead of `nightgaugeRoot` alone means the agent runner still
  // constructs whenever WorkspaceManager knows about at least one repository.
  // Pass workspaceState for cross-session persistence (Issue #305)
  const runnerRoot = resolveAgentRunnerRoot(nightgaugeRoot, workspaceManager);
  if (runnerRoot) {
    issueQueueService = IssueQueueService.getInstance(
      runnerRoot,
      undefined,
      context.workspaceState
    );
    context.subscriptions.push(issueQueueService);

    // Initialize ConcurrentPipelineManager BEFORE queue callbacks so onItemAdded
    // can route through it (Issue #1621)
    const concurrentConfig = getConcurrentPipelineConfig(runnerRoot);
    const orchestratorFactory = (worktreePath: string, issueNumber: number) => {
      // Each worktree slot needs its own PipelineStateService so it reads/writes
      // state.json from the worktree's .nightgauge/ directory, not the
      // shared singleton's path. Without this, pipeline-start writes state.json
      // in the worktree but validateStageTransition reads the main repo's
      // (empty) state.json and blocks issue-pickup.
      // issueNumber is pre-set so startStage() never passes issueNumber:0 to Go.
      // Without it, pipeline.stateChanged events get issueNumber:0 which fails
      // z.number().positive() in ExecutionHistoryRunRecordV2Schema → no history.
      const slotStateService = PipelineStateService.createForWorktree(worktreePath, issueNumber);
      const slotOrchestrator = new HeadlessOrchestrator(slotStateService, logger);
      slotOrchestrator.setWorktreeOverride(worktreePath);
      slotOrchestrator.setMainRepoRoot(runnerRoot);
      return { orchestrator: slotOrchestrator, stateService: slotStateService };
    };

    // ConcurrentPipelineManager's `runnerRoot` argument only backs the DEFAULT
    // (single-root) WorktreeManager, used for same-repo items. Cross-repo /
    // multi-root dispatch resolves the correct target repo PER COMMAND via
    // resolveWorktreeManager() → workspaceManager.findRepositoryByGitHub(),
    // independent of this fixed root — see ConcurrentPipelineManager.ts (#2245,
    // #4117). Passing `workspaceManager` here is what enables that per-command
    // path; without it every item silently falls back to the single default root.
    concurrentPipelineManager = new ConcurrentPipelineManager(
      runnerRoot,
      issueQueueService,
      orchestratorFactory,
      logger,
      {
        maxConcurrent: concurrentConfig.maxConcurrent,
      },
      workspaceManager ?? undefined
    );
    context.subscriptions.push(concurrentPipelineManager);

    // Hand over the paused runs a reload ended that the scan found first (#2339).
    reloadInterruptedHolds.attach(concurrentPipelineManager);

    // Wire the stop-control guard: reject enqueue attempts while a Stop /
    // Abort is in progress. Blocks delayed autonomous.dispatch events from
    // re-populating the queue after the user has cleared it.
    const cpmRef = concurrentPipelineManager;
    issueQueueService.setShutdownGuard(() => cpmRef.isShutdownInProgress);

    // #1499: tell worktree containment which repos other slots are working in.
    // With max_concurrent > 1 each slot's own legitimate activity in its own
    // repo (its worktree belongs to that repo's clone, its pr stages
    // fetch and push in the root) is, from every OTHER slot's point of view,
    // an out-of-bounds repo going dirty. Those repos stay observed but become
    // warning-only, so one slot can no longer fail another for doing its job.
    setRunningWorktreePathsProvider(() => cpmRef.getActiveSlots().map((s) => s.worktreePath));
    context.subscriptions.push({ dispose: () => setRunningWorktreePathsProvider(null) });

    // #1668: editor-launched stages take their non-USD stage budgets (#1652)
    // from the Go binary, so the defaults and the zero-cost floor live in one
    // place.
    setStageBudgetResolver((request) =>
      IpcClient.getInstance().pipelineResolveStageBudgets(
        request.repo,
        request.stage,
        request.adapter,
        request.model
      )
    );
    context.subscriptions.push({ dispose: () => setStageBudgetResolver(null) });

    // Set up per-slot output channels
    slotOutputManager = new SlotOutputManager();
    context.subscriptions.push(slotOutputManager);

    // Per-slot state below is keyed by slotKey(repo, issueNumber): two
    // repositories' issues with one number run in two slots (#2403).
    // Per-slot phase trackers for concurrent pipeline progress
    const slotPhaseTrackers = new Map<string, ReturnType<typeof createPhaseTracker>>();

    // Per-slot OutputWindow state subscriptions.
    // Each concurrent slot runs on its own PipelineStateService; without these
    // subscriptions the Overview cards never see stage transitions or token
    // updates after the slot starts. Disposed when the slot completes, fails,
    // or is cleaned. Issue #2979.
    const slotStateSubscriptions = new Map<string, vscode.Disposable>();
    const disposeSlotStateSubscription = (key: string) => {
      const sub = slotStateSubscriptions.get(key);
      if (sub) {
        sub.dispose();
        slotStateSubscriptions.delete(key);
      }
    };
    // Per-slot Dashboard state subscriptions. Mirrors
    // the OutputWindow wiring above — the Dashboard's Pipeline tab also reads
    // off PipelineStateService events, but its singleton subscription never
    // fires for concurrent slots, leaving the progress bar pinned at 0%.
    const dashboardSlotStateSubscriptions = new Map<string, vscode.Disposable>();
    const disposeDashboardSlotStateSubscription = (key: string) => {
      const sub = dashboardSlotStateSubscriptions.get(key);
      if (sub) {
        sub.dispose();
        dashboardSlotStateSubscriptions.delete(key);
      }
    };

    /** Helper: update status bar with current concurrent slot state */
    const updateConcurrentStatusBar = () => {
      const activeSlots = concurrentPipelineManager!.getActiveSlots();
      statusBar.showConcurrentRunning(
        concurrentPipelineManager!.activeSlotCount,
        concurrentConfig.maxConcurrent,
        activeSlots.map((s) => s.issueNumber)
      );
      // Set context key for per-epic controls (Issue #2261)
      const hasEpics = activeSlots.some((s) => s.epicNumber != null);
      vscode.commands.executeCommand("setContext", "nightgauge.hasRunningEpics", hasEpics);
    };

    concurrentPipelineManager.setCallbacks({
      // The queue section says when the workspace throttle holds dispatch (#2337).
      onWorkspaceThrottleChanged: (throttle) => treeProvider?.setWorkspaceThrottle(throttle),
      onSlotPreparing: (issueNumber, title, epicNumber, repo) => {
        // Show immediate feedback in the tree view while worktree is created
        treeProvider.addPreparingSlot(issueNumber, title, epicNumber, repo);
        updateConcurrentStatusBar();
        logger.info("Concurrent slot preparing (creating worktree)", {
          issueNumber,
        });
      },
      onSlotStarted: (
        slotIndex,
        issueNumber,
        title,
        slotStateService,
        epicNumber,
        repoSlug,
        epicRepo,
        runId
      ) => {
        const key = slotKey(repoSlug, issueNumber);
        // #191: scope this slot's disk session log to the run's TARGET repo.
        // The bootstrap log root is workspaceFolders[0]'s git root — for a
        // cross-repo run that is a different repository, and forensics
        // landed where nobody looks (the dogfood pr-merge deadlock's log
        // lived in the sibling infra repo).
        //
        // #216 / #307 follow-up: BOTH the disk-log root (setSlotLogRoot) and
        // the slot's identity record (registerSlotInfo) MUST be seeded before
        // any output for the slot is emitted. updateStage() below fires the
        // dispatch banner ("Starting issue-pickup for issue #N...") through
        // onStageChanged, which resolves the slot's issue number from
        // OutputWindowState's `slotInfos` (via getSlotIssueNumber / addEntry's
        // owning-slot lookup) — NOT from the closure's `issueNumber` param.
        // registerSlotInfo is what populates that record, so it must run
        // BEFORE updateStage, not after: #216 only moved setSlotLogRoot ahead
        // and left registerSlotInfo trailing, so the preamble's very first
        // line at spawn still resolved via slotInfos.get(slotIndex) being
        // undefined (fresh slot) or a stale prior occupant's entry (slot
        // index reuse) — falling through to the shared `this.issueNumber`
        // scalar, which is whatever a sibling slot (or a restored prior
        // session) last set it to. Registering first closes that gap: the
        // owning slot's record exists before the first byte can be written.
        const slotRepoPath = repoSlug
          ? (workspaceManager?.findRepositoryByGitHub(repoSlug)?.path ?? null)
          : null;
        outputWindow.setSlotLogRoot(slotIndex, slotRepoPath);
        outputWindow.registerSlotInfo(slotIndex, issueNumber, title, repoSlug, { runId });
        slotOutputManager!.createSlotChannel(slotIndex, issueNumber, title, repoSlug);
        slotOutputManager!.updateStage(issueNumber, "issue-pickup", repoSlug);

        // Wire this slot's PipelineStateService to the OutputWindow so the
        // Overview card reflects live stage transitions, token totals, and
        // derived status. The global singleton OutputWindow subscribes to
        // (via setStateService) never sees per-slot state emissions, so
        // without this the card froze at its initial state. Issue #2979.
        disposeSlotStateSubscription(key);
        disposeDashboardSlotStateSubscription(key);
        slotStateSubscriptions.set(
          key,
          outputWindow.subscribeSlotToStateService(slotIndex, slotStateService)
        );

        // Same problem the OutputWindow had — the Dashboard subscribes to the
        // workspace-singleton PipelineStateService, so per-slot worktree state
        // never reaches its Pipeline tab. Wire it here so the progress bar /
        // current run / phase indicator advance live during concurrent runs.
        dashboardSlotStateSubscriptions.set(
          key,
          dashboard.subscribeSlotToStateService(slotStateService)
        );

        // Create per-slot phase tracker for progress display (2/16 - [phase])
        slotPhaseTrackers.set(key, createPhaseTracker(slotStateService));
        // Single-slot: show stage name; multi-slot: show aggregated count
        if (concurrentPipelineManager!.maxConcurrentSlots === 1) {
          statusBar.showRunning("issue-pickup" as PipelineStage);
        } else {
          updateConcurrentStatusBar();
        }

        // Subscribe Discord to this slot's state events (Issue #1750)
        notifier!.subscribeToSlot(issueNumber, slotStateService, repoSlug);

        // Replace preparing placeholder with full concurrent slot
        treeProvider.addConcurrentSlot(
          slotIndex,
          issueNumber,
          title,
          slotStateService,
          epicNumber,
          epicRepo,
          repoSlug
        );

        // Invalidate ready + in-progress so the Repositories view doesn't keep
        // showing the dispatched issue under Ready for the full duration of
        // the run. Without this, the Ready count stays stale (the user sees N
        // until they manually refresh) even though Go has already moved the
        // issue to In progress on the board.
        if (repoSlug) {
          projectBoardService.invalidateStatusCache(repoSlug, ["ready", "in-progress"]);
        }

        logger.info("Concurrent slot added to pipeline view", {
          slotIndex,
          issueNumber,
        });
      },
      // #1055: phases are closed by onSlotStageCompleted below, not here. The
      // call that used to live here passed the stage that was STARTING to
      // completeStagePhases, which looks up activePhase by that stage name — a
      // stage that has no active phase yet — so it was a total no-op. Intra-
      // stage completes still landed (marker N+1 closes N), which is why every
      // phase but the last of each stage reached "complete", while the stale
      // activePhase entries accumulated and were only drained at teardown,
      // after the run was terminal-latched — producing a burst of refused
      // notifyPhaseTransition calls, one per stage.
      onSlotStageChanged: (_slotIndex, issueNumber, stage, repo) => {
        slotOutputManager!.updateStage(issueNumber, stage, repo);
        // In single-slot mode, show per-stage status bar (mirrors pre-#1831 UX).
        // In multi-slot mode, show aggregated "Pipelines: N/M" display.
        if (concurrentPipelineManager!.maxConcurrentSlots === 1) {
          statusBar.showRunning(stage);
        } else {
          updateConcurrentStatusBar();
        }
      },
      // #1055: close the stage's phases when the stage COMPLETES, mirroring the
      // sequential path's onStageComplete wiring. Without this the last phase
      // of every stage (e.g. self-assessment, index 13 of 14) never received a
      // complete transition and sat "running" long after its stage had ended.
      onSlotStageCompleted: (_slotIndex, issueNumber, stage, repo) => {
        slotPhaseTrackers.get(slotKey(repo, issueNumber))?.completeStagePhases(stage);
      },
      onSlotOutput: (_slotIndex, issueNumber, rawData, stage, repo) => {
        // The SDK CLI's liveness lines (#1657) move the idle clock and are
        // never shown.
        const data = stripAdapterActivityLines(rawData);
        if (!data.trim()) return;
        // Detect phase markers in stdout for progress display (2/16 - [phase])
        if (stage) {
          const marker = parsePhaseMarker(data);
          if (marker) {
            slotPhaseTrackers.get(slotKey(repo, issueNumber))?.onPhaseDetected(stage, marker);
            return; // Phase markers are metadata, not user-visible output
          }
        }
        slotOutputManager!.appendOutput(issueNumber, data, stage, repo);
      },
      onSlotError: (_slotIndex, issueNumber, data, stage, repo) => {
        slotOutputManager!.appendError(issueNumber, data, stage, repo);
      },
      onSlotPhaseStart: (_slotIndex, issueNumber, stage, name, index, total, repo) => {
        slotPhaseTrackers.get(slotKey(repo, issueNumber))?.onPhaseDetected(stage, {
          name,
          index,
          total,
          stage,
        });
      },
      onSlotCompleted: (slotIndex, issueNumber, result, tokens, repoSlug) => {
        const costUsd = tokens.estimated_cost_usd;
        const key = slotKey(repoSlug, issueNumber);
        slotPhaseTrackers.get(key)?.completeAllStages();
        slotPhaseTrackers.delete(key);
        disposeSlotStateSubscription(key);
        disposeDashboardSlotStateSubscription(key);
        slotOutputManager!.markCompleted(issueNumber, true, repoSlug);
        // Flip the Output Window tab badge from the running spinner to the
        // terminal "complete" state with the final cost. Without this, the
        // badge stays stuck on the mid-run spinner because neither the
        // token-delta path nor the state-sync path fires again post-completion.
        outputWindow.notifySlotCompleted(slotIndex, "complete", costUsd);
        treeProvider.updateConcurrentSlotStatus(issueNumber, "completed", repoSlug);
        notifier!.unsubscribeFromSlot(issueNumber, repoSlug); // Issue #1750, #2408
        logger.info("Concurrent slot completed", {
          slotIndex,
          issueNumber,
          durationMs: result.totalDurationMs,
          costUsd,
        });
        updateConcurrentStatusBar();
        // Invalidate only the affected statuses for this repo so the Repositories
        // view fires targeted per-status refreshes instead of a global refresh
        // across all repos. A completed slot moves an issue through ready →
        // in-progress → done, so we invalidate all three. Issue #2912.
        if (repoSlug) {
          // Include in-review: a successful run typically opens a PR that
          // moves the issue to In review before pr-merge transitions it to
          // Done. Without in-review here, that tab stays stale.
          projectBoardService.invalidateStatusCache(repoSlug, [
            "ready",
            "in-progress",
            "in-review",
            "done",
          ]);
          // Mirror the sequential onPipelineComplete path: clear the
          // RepositoriesTreeProvider's own issueSummaryCache and re-render
          // that repo. Without this, completed issues linger in the
          // Repositories list view because the tree-item cache still holds
          // stale references even though ProjectBoardService is fresh.
          repositoriesTreeProvider?.invalidateAndRefreshRepo(repoSlug);
        } else {
          // Without a repoSlug we can't scope the refresh; skip rather than
          // invalidating every repo's cache and lighting up all fresh
          // indicators. The user can refresh manually if needed.
          logger.warn("Slot completed without repoSlug — skipping refresh", {
            issueNumber,
          });
        }

        // Record health snapshot — concurrent slots bypass Go scheduler so
        // pipeline.complete IPC never fires. Record directly here.
        // Issue #2245: health snapshots missing for concurrent pipeline runs.
        dashboard
          .reloadHistory()
          // `repoSlug` is the slot's own repo — the whole point of a concurrent
          // slot is that it may not be the dashboard's (#1231, #2245).
          .then(() => dashboard.recordHealthSnapshotForRun(issueNumber, costUsd, repoSlug))
          .then(() => logger.info("Health snapshot recorded", { issueNumber, costUsd, repoSlug }))
          .catch(() => {
            // Non-critical
          });

        // The run-record history JSONL is NOT written here. The Go binary's
        // pipeline.notifyComplete handler is the sole authoritative writer for
        // every extension/HeadlessOrchestrator run — concurrent slots included,
        // since each slot's runPipeline() fires firePipelineComplete →
        // notifyComplete. The TS write that used to live here (#3704) built a
        // record with EMPTY `stages: {}` and NO run_id and raced the Go writer,
        // producing the degraded skeleton duplicate reported in #313. Removed:
        // health snapshot above + autonomous-complete notify below are the only
        // run-end side effects this hook still owns.

        // Notify Go autonomous scheduler that this run completed, so it
        // frees the slot and can dispatch the next candidate. Safe to call
        // even for non-autonomous runs — the Go side ignores unknown issues.
        //
        // #302: the skip here is the worst of the three. On the SUCCESS path a
        // missing autonomousComplete means NotifyComplete → onPipelineComplete
        // never runs, the run is never removed from state.Running, and the
        // concurrency slot is held forever — the fleet stops dispatching with
        // nothing anywhere saying why.
        const completedTarget = resolveTerminalFunnelTarget(
          repoSlug,
          issueNumber,
          TERMINAL_FUNNEL_CONSEQUENCE.completed,
          logger
        );
        if (completedTarget) {
          IpcClient.getInstance()
            .autonomousComplete(
              completedTarget.owner,
              completedTarget.repo,
              issueNumber,
              true,
              false,
              result.mergeNoOp ? "resume_no_op" : undefined
            )
            .catch(() => {
              // Non-critical — autonomous scheduler may not be running
            });
        }
      },
      onSlotFailed: (slotIndex, issueNumber, error, costUsd, repoSlug, terminalKind) => {
        const key = slotKey(repoSlug, issueNumber);
        slotPhaseTrackers.get(key)?.completeAllStages();
        slotPhaseTrackers.delete(key);
        disposeSlotStateSubscription(key);
        disposeDashboardSlotStateSubscription(key);
        // Remove preparing placeholder if worktree creation failed
        treeProvider.removePreparingSlot(issueNumber, repoSlug);
        // #3487 step 4: a booked partial-delivery no-op is not a failure, so
        // no surface presents it as one: the tree and the dashboard card say
        // no-op, the Output Window tab settles complete rather than error (it
        // has no no-op state, and the run ended as booked), and no failure
        // notification is raised (the notifiers label the run from its
        // outcome, which the booking set to no-op).
        const surfaces = failedSlotSurfaces(terminalKind);
        slotOutputManager!.markCompleted(issueNumber, surfaces.outputSuccess, repoSlug);
        // Flip the Output Window tab badge to its terminal state with the
        // final cost. Mirror of the onSlotCompleted wiring above.
        outputWindow.notifySlotCompleted(slotIndex, surfaces.badge, costUsd);
        treeProvider.updateConcurrentSlotStatus(issueNumber, surfaces.treeStatus, repoSlug);
        if (surfaces.noOp) dashboard.markSlotNoOp(issueNumber, repoSlug);
        notifier!.unsubscribeFromSlot(issueNumber, repoSlug); // Issue #1750, #2408
        if (surfaces.noOp) {
          logger.info("Concurrent slot ended a partial-delivery no-op", {
            slotIndex,
            issueNumber,
            costUsd,
          });
        } else {
          logger.warn("Concurrent slot failed", {
            slotIndex,
            issueNumber,
            error: error.message,
            costUsd,
          });
        }
        updateConcurrentStatusBar();
        // Invalidate only the affected statuses for this repo. A failed slot
        // may have moved the issue into in-progress before failing, so invalidate
        // ready + in-progress. Issue #2912.
        if (repoSlug) {
          projectBoardService.invalidateStatusCache(repoSlug, ["ready", "in-progress"]);
          // Mirror onSlotCompleted: clear the RepositoriesTreeProvider's own
          // issueSummaryCache and re-render. PR #3189's auto-revert moves a
          // failed issue back to Ready, so the tree-item cache for both
          // ready and in-progress goes stale.
          repositoriesTreeProvider?.invalidateAndRefreshRepo(repoSlug);
        } else {
          // Without a repoSlug we can't scope the refresh; skip rather than
          // invalidating every repo's cache.
          logger.warn("Slot failed without repoSlug — skipping refresh", {
            issueNumber,
          });
        }

        // Record health snapshot even for failures — tracks reliability trends.
        if (costUsd > 0) {
          dashboard
            .reloadHistory()
            .then(() => dashboard.recordHealthSnapshotForRun(issueNumber, costUsd, repoSlug))
            .then(() =>
              logger.info("Health snapshot recorded (failed run)", {
                issueNumber,
                costUsd,
                repoSlug,
              })
            )
            .catch(() => {
              // Non-critical
            });
        }

        // Notify Go autonomous scheduler of failure (frees the slot).
        // Check for a conflict-restart signal so Go can skip the circuit
        // breaker — concurrent-branch collisions are infrastructure failures,
        // not code failures, and self-heal once we create a fresh branch.
        const funnelTarget = resolveTerminalFunnelTarget(
          repoSlug,
          issueNumber,
          TERMINAL_FUNNEL_CONSEQUENCE.failed,
          logger
        );
        if (funnelTarget) {
          const { owner: failOwner, repo: failRepo } = funnelTarget;
          const signalPath = isUsableWorkspaceRoot(nightgaugeRoot)
            ? path.join(pipelineStateDir(nightgaugeRoot), `conflict-restart-${issueNumber}.json`)
            : null;
          const conflictRestartCheck = signalPath
            ? fs
                .access(signalPath)
                .then(() => true)
                .catch(() => false)
            : Promise.resolve(false);
          // Detect environmental Anthropic-API failures from the error
          // text so the Go scheduler can apply the long environmental-
          // failure backoff and skip the lifetime-failure-cap increment.
          // - stream-idle-timeout (#3398): mid-stream cut while producing
          // - rate-limit-quota-exhausted (#3386): silent stall while
          //   waiting for the 5-hour bucket to reset
          // The Go OnPipelineComplete wiring will also classify independently
          // from runtime stage errors — sending the explicit kind here is a
          // defense-in-depth signal for IPC-mode runs where the TS layer
          // observed the result envelope first.
          const errMsg = error?.message ?? "";
          // #306: this was an inline ladder — the one classifier whose answer
          // Go uses VERBATIM was the only one no test could drive, and it
          // disagreed with the authoritative one on real inputs. It now
          // projects the canonical rule table (internal/terminalkind/table.json)
          // through services/terminalKindSignal.ts: the answer is either
          // nothing, or exactly the kind Go will write into the run record.
          // #3269: a kind the run result names structurally (a closed-issue
          // start refusal → issue_closed) outranks the text classification.
          // #3487: a partial-delivery no-op arrives with the structured kind
          // not_pipeline_actionable (slotTerminalKind), which Go books as the
          // no-op: no failure charged, no retry, and its close card kept.
          const terminalFailureKind = terminalKind ?? classifyTerminalKindForSignal(errMsg);
          // #3431: forward the raw failure text so the autonomous
          // scheduler can extract `resetsAt=<unix>` from the
          // `[rate-limit-quota-exhausted]` kill marker and run the
          // global quota cooldown until the actual bucket reset rather
          // than a fixed 1-hour floor.
          //
          // #3442: previously this was gated on terminalFailureKind being
          // set, which meant a TS-side regex miss starved the Go-side
          // fallback (#3440) of any input. Forward errMsg whenever it's
          // non-empty so ClassifyTerminalKind can re-match on the Go side
          // as defense-in-depth, even if the TS regex above missed.
          const failureDetail = errMsg ? errMsg : undefined;
          void conflictRestartCheck.then((isConflictRestart) => {
            IpcClient.getInstance()
              .autonomousComplete(
                failOwner,
                failRepo,
                issueNumber,
                false,
                isConflictRestart,
                terminalFailureKind,
                failureDetail
              )
              .catch(() => {
                // Non-critical
              });
          });
        }
      },
      onSlotDeferred: (slotIndex, issueNumber, result, costUsd, repoSlug) => {
        // #305: pickup DEFERRED because the issue's native blockedBy edges are
        // still open. This is NOT a failure — no failure notification, no
        // autonomous pause, no failure telemetry. Free the slot, keep the issue
        // Ready/eligible, and signal the Go scheduler that this was a
        // non-failure deferral so it neither pauses nor bumps the
        // lifetime-failure cap.
        const key = slotKey(repoSlug, issueNumber);
        slotPhaseTrackers.get(key)?.completeAllStages();
        slotPhaseTrackers.delete(key);
        disposeSlotStateSubscription(key);
        disposeDashboardSlotStateSubscription(key);
        treeProvider.removePreparingSlot(issueNumber, repoSlug);
        slotOutputManager!.markCompleted(issueNumber, true, repoSlug);
        // Neutral terminal badge — a deferral is neither an error nor a
        // success. Use the non-error "complete" badge so the tab settles; the
        // issue itself stays Ready on the board.
        outputWindow.notifySlotCompleted(slotIndex, "complete", costUsd);
        treeProvider.removeConcurrentSlot(issueNumber, repoSlug);
        notifier!.unsubscribeFromSlot(issueNumber, repoSlug); // Issue #1750, #2408
        logger.info("Concurrent slot deferred — issue blocked by open dependencies", {
          slotIndex,
          issueNumber,
          costUsd,
        });
        updateConcurrentStatusBar();
        // The issue stays Ready — refresh that status so the tree reflects it.
        if (repoSlug) {
          projectBoardService.invalidateStatusCache(repoSlug, ["ready", "in-progress"]);
          repositoriesTreeProvider?.invalidateAndRefreshRepo(repoSlug);
        }

        // Tell the Go autonomous scheduler this run DEFERRED (non-failure).
        // terminalFailureKind="blocked_dependency" routes it to the scheduler's
        // non-failure branch: no lifetime-failure-cap increment, no
        // cascade-breaker feed, no pause; board status returns to Ready and the
        // blocker-close requeue re-dispatches once the blocker closes. The
        // `[blocked-dependency]` marker in the detail is defense-in-depth for
        // the Go ClassifyTerminalKind fallback.
        const deferredTarget = resolveTerminalFunnelTarget(
          repoSlug,
          issueNumber,
          TERMINAL_FUNNEL_CONSEQUENCE.deferred,
          logger
        );
        if (deferredTarget) {
          IpcClient.getInstance()
            .autonomousComplete(
              deferredTarget.owner,
              deferredTarget.repo,
              issueNumber,
              false,
              false,
              "blocked_dependency",
              result.error?.message ??
                `[blocked-dependency] issue #${issueNumber} deferred — blocked by open dependencies`
            )
            .catch(() => {
              // Non-critical — autonomous scheduler may not be running
            });
        }
      },
      onSlotCleaned: (_slotIndex, issueNumber, repo) => {
        // Defensive: in case the slot was cleaned without a prior
        // completion/failure callback, ensure the state subscription is
        // released so listeners don't leak across re-enqueued runs.
        disposeSlotStateSubscription(slotKey(repo, issueNumber));
        disposeDashboardSlotStateSubscription(slotKey(repo, issueNumber));
        treeProvider.removeConcurrentSlot(issueNumber, repo);
      },
      onReEnqueueFailed: (issueNumber, error) => {
        // A re-enqueue failure after a slot-start failure means we almost
        // lost the item silently (the old bare catch {} swallowed it). Show
        // a user-visible toast so they know the item is gone and can manually
        // re-queue with full context. See Issue #2992.
        logger.error("Re-enqueue after slot failure failed", {
          issueNumber,
          error: error.message,
          stack: error.stack,
        });
        void vscode.window.showErrorMessage(
          `Failed to re-enqueue #${issueNumber}: ${error.message}`
        );
      },
      onAllComplete: () => {
        treeProvider.clearConcurrentSlots();
        statusBar.showIdle();
        logger.info("All concurrent pipeline slots completed");

        // Safety net: run epic completion sweep after all slots finish.
        // This catches epics whose last sub-issue just completed but the
        // per-issue completion check in reconcileCompletionSideEffects()
        // may have missed it due to timing or partial failures.
        const workspaceRoot = getWorkspaceRoot();
        if (workspaceRoot) {
          import("../commands/checkEpicCompletion")
            .then(({ runEpicCompletionSweep }) => runEpicCompletionSweep(workspaceRoot, logger))
            .then((sweepResult) => {
              if (sweepResult.epics_closed > 0) {
                const epicNumbers = sweepResult.closed_epics
                  .map((e: { number: number }) => `#${e.number}`)
                  .join(", ");
                logger.info("Epic sweep after all slots: closed epics", {
                  epicNumbers,
                  count: sweepResult.epics_closed,
                });
              }
            })
            .catch((err: unknown) => {
              logger.warn("Epic completion sweep after all slots failed", {
                err: err instanceof Error ? err.message : String(err),
              });
            });
        }
      },
    });

    // All pipelines now use worktrees (unified path, #1831) — always run
    // stale recovery and orphan cleanup regardless of maxConcurrent.
    logger.info("Worktree pipeline mode enabled", {
      maxConcurrent: concurrentConfig.maxConcurrent,
    });

    // Direct `nightgauge run` processes do not pass through this extension's
    // IPC server. Reconcile their atomic runtime snapshots from registered
    // roots so terminal/agent/automation launches remain visible (#27).
    let cliRoots: RegisteredPipelineRoot[] = [];
    let nextCliSlotIndex = concurrentConfig.maxConcurrent;
    const refreshCliRoots = async (): Promise<void> => {
      if (!workspaceManager) return;
      const roots: RegisteredPipelineRoot[] = [];
      for (const repo of workspaceManager.getAllRepositories()) {
        await repo.loadConfig();
        const github = repo.github;
        if (github?.owner && github.repo) {
          roots.push({ path: repo.path, repo: `${github.owner}/${github.repo}` });
        }
      }
      cliRoots = roots;
    };
    // The discovered/updated/settled callbacks live in `cliPipelineSlots.ts`
    // so they can be executed by a test (#586). They used to be an inline
    // closure here that registered the TREE slot and nothing else, which left
    // the Output window showing the last extension-launched run's bytes with
    // no indication whose they were.
    const cliSlots = createCliPipelineSlotCallbacks({
      tree: () => treeProvider,
      output: () => outputWindow,
      createStateService: (root, issueNumber) =>
        PipelineStateService.createForWorktree(root, issueNumber),
      findRunLog: (root, issueNumber) => LogFileWriter.findLatestLogForIssue(root, issueNumber),
      nextSlotIndex: () => nextCliSlotIndex++,
      logger,
    });
    const cliReconciler = new CliPipelineReconciliationService(() => cliRoots, cliSlots.callbacks, {
      onLegacySnapshotName: (info) => {
        logger.warn(
          "CLI run is invisible: its snapshot is still on the pre-ADR-017 name. Restart `nightgauge serve` (or the CLI) on the current binary.",
          info
        );
      },
    });
    const disposeCliWorkspaceListener = workspaceManager?.onWorkspaceChanged(() => {
      void refreshCliRoots().then(() => cliReconciler.scan());
    });
    void workspaceInitPromise?.then(async () => {
      await refreshCliRoots();
      cliReconciler.start();
    });
    context.subscriptions.push(cliReconciler, {
      dispose: () => {
        disposeCliWorkspaceListener?.dispose();
        cliSlots.disposeAll();
      },
    });

    // A second, TypeScript-side stale-slot scanner used to run here (#1643).
    // It was deleted with #427: it scanned `pipelineStateDir(<worktree>)/
    // state.json`, a file nothing in this tree has ever written, so it returned
    // [] on every activation, and its repair path built an identity-less
    // PipelineStateService whose failStage could reach neither the wire nor the
    // disk. Extension-host death mid-run is reconciled by the Go orphan ladder
    // (internal/ipc/pipeline_orphan_reconcile.go, ADR-017 §7.2-7.4), which is
    // also the single-scanner contract #323 established.

    // Set callbacks for queue events (Issue #299 - failure handling, Issue #820 - blocked warning, Issue #1402 - auto-start)
    issueQueueService.setCallbacks({
      onPipelineFailure: async (
        failedIssueNumber: number,
        queueLength: number
      ): Promise<boolean> => {
        // Show dialog: [Stop Queue] [Continue to Next]
        const action = await vscode.window.showErrorMessage(
          `Pipeline failed for issue #${failedIssueNumber}. ` +
            `${queueLength} issue${queueLength > 1 ? "s" : ""} remaining in queue.`,
          { modal: true },
          "Continue to Next",
          "Stop Queue"
        );

        // Return true to continue, false to stop
        return action === "Continue to Next";
      },
      onBlockedWarning: async (
        issueNumber: number,
        issueTitle: string,
        blockerTitles: string[]
      ): Promise<boolean> => {
        const blockerList = blockerTitles.join(", ");
        const message =
          `Issue #${issueNumber} is blocked by ${blockerList}. ` + `Add to queue anyway?`;

        const choice = await vscode.window.showWarningMessage(
          message,
          { modal: true },
          "Add Anyway",
          "Cancel"
        );

        return choice === "Add Anyway";
      },
      onItemAdded: async (item) => {
        // Unified worktree path: always route through ConcurrentPipelineManager (#1831)
        const availSlots = concurrentPipelineManager?.availableSlotCount ?? 0;
        const autoStart = issueQueueService!.getConfig().autoStart;
        logger.info("onItemAdded callback fired", {
          issueNumber: item.issueNumber,
          availableSlots: availSlots,
          autoStart,
          hasCPM: !!concurrentPipelineManager,
        });
        if (concurrentPipelineManager && availSlots > 0 && autoStart) {
          // Debounce fillSlots so rapid-fire enqueues (e.g. epic sub-issues)
          // coalesce into a single fill after all items are in the queue.
          // Without this, the first onItemAdded awaits worktree creation
          // (which blocks subsequent enqueues from firing onItemAdded),
          // causing only 1 slot to fill instead of N.
          if (debouncedFillSlotsTimer) {
            clearTimeout(debouncedFillSlotsTimer);
          }
          debouncedFillSlotsTimer = setTimeout(async () => {
            debouncedFillSlotsTimer = null;
            if ((concurrentPipelineManager?.availableSlotCount ?? 0) > 0) {
              await concurrentPipelineManager?.fillSlots();
            }
          }, 100);
        }
      },
    });

    // Connect HeadlessOrchestrator to queue service for batch auto-start.
    // ConcurrentPipelineManager handles slot-based queue processing (#1831),
    // but the main orchestrator still needs the queue service for batch
    // pipeline completion → handleQueueAutoStart → startNextQueuedIssue.
    headlessOrchestrator.setQueueService(issueQueueService);

    // Track queue state for "Stop After Current" button visibility.
    //
    // Two distinct signals:
    // - queueHasWaitingItems: there are pending/ready items behind the current run
    //   (i.e. more work would auto-start after the current pipeline completes).
    // - queueHasActiveItems: there are ANY items the queue is responsible for —
    //   pending, ready, or the currently-processing one. This is the correct
    //   gate for "Stop queue after current issue": the user wants to signal the
    //   queue to idle as soon as the running pipeline finishes, even when the
    //   running item is the only one left in the queue. Without this, the
    //   button vanishes the moment the last pending item transitions to
    //   processing, and the user cannot reach it from the view-title menu.
    context.subscriptions.push(
      issueQueueService.onQueueChanged((state) => {
        const items = state?.items ?? [];
        const hasWaiting = items.some((i) => i.status === "pending" || i.status === "ready");
        const hasActive = hasWaiting || items.some((i) => i.status === "processing");
        vscode.commands.executeCommand("setContext", "nightgauge.queueHasWaitingItems", hasWaiting);
        vscode.commands.executeCommand("setContext", "nightgauge.queueHasActiveItems", hasActive);
      })
    );

    // Load persisted queue state on activation (Issue #305)
    issueQueueService.loadState().catch((error) => {
      logger.error("Failed to load queue state:", error);
    });

    // Listen for workspace folder changes to clear queue state (Issue #305)
    context.subscriptions.push(
      vscode.workspace.onDidChangeWorkspaceFolders(async () => {
        logger.info("Workspace folders changed, clearing queue state");
        await issueQueueService?.clearAllState();
      })
    );

    logger.info("IssueQueueService initialized");
  }

  // ── 8. Tree views ─────────────────────────────────────────────────────

  // Initialize drag and drop controller for issue tree items (Issue #296)
  // This controller is shared between ProjectBoardTreeProvider and PipelineTreeProvider
  const dragController = new IssueDragAndDropController();
  dragController.setLogger(logger);
  context.subscriptions.push(dragController);

  // Initialize pipeline tree view
  treeProvider = new PipelineTreeProvider();
  treeProvider.setIdleIndicatorSeconds(getIdleIndicatorSeconds(nightgaugeRoot ?? undefined));
  treeProvider.dragAndDropController = dragController;

  // Connect TreeProvider to PipelineStateService for unified state management
  // This enables automatic UI sync from the authoritative state file
  if (pipelineStateService) {
    treeProvider.setStateService(pipelineStateService);
    dragController.setStateService(pipelineStateService);
    // A run already in flight at connect sends no event this relay could have
    // heard, so ask the daemon's run registry once the tree listens (#2105).
    pipelineStateService.adoptRunningRun().catch((error: unknown) => {
      logger.debug("No in-flight run adopted at connect", { error: String(error) });
    });
  }

  // Connect TreeProvider to IssueQueueService for queue section
  if (issueQueueService) {
    treeProvider.setQueueService(issueQueueService);
    dragController.setQueueService(issueQueueService);
  }

  // Connect ConcurrentPipelineManager for active slot validation (#2436)
  if (concurrentPipelineManager) {
    dragController.setConcurrentPipelineManager(concurrentPipelineManager);
  }

  // Connect context for warning dialog persistence (Issue #307)
  dragController.setContext(context);

  // Initialize CompletedIssuesService for completed/failed issue tracking (Issue #301)
  const completedIssuesService = CompletedIssuesService.getInstance(context.workspaceState);
  context.subscriptions.push(completedIssuesService);
  // The sequential run's Failed-list bookkeeping: stage errors record the issue,
  // the run's completion settles it (#3487, #3518).
  const sequentialFailedList = createSequentialFailedList(completedIssuesService);

  // Connect TreeProvider to CompletedIssuesService for completed/failed sections
  treeProvider.setCompletedIssuesService(completedIssuesService);

  // Subscribe to pipeline state events to track completions/failures
  if (pipelineStateService) {
    // Track pipeline completion (when state is cleared)
    let lastPipelineState: PipelineState | null = null;
    // Guards against a failed run being moved to Completed when state.json is
    // cleared after a failure. Set true by onStageError; reset after each run.
    // Fix for Issue #1502.
    let currentRunHadFailure = false;

    context.subscriptions.push(
      pipelineStateService.onStateChanged((state) => {
        // If state transitions from non-null to null, pipeline run ended
        if (lastPipelineState && !state) {
          if (!currentRunHadFailure) {
            // Only mark as completed if no stage failed during this run.
            // When a stage fails, addFailed() was already called via onStageError
            // and the issue must remain in the Failed section.
            completedIssuesService.removeFromFailed(lastPipelineState.issue_number);
            completedIssuesService.addCompleted(
              lastPipelineState.issue_number,
              lastPipelineState.title,
              // Forwarded verbatim, `""` included: an empty branch is honest
              // persisted state meaning "undetermined" (#397/#448), and
              // CompletedIssueTreeItem renders it as UNDETERMINED_BRANCH_LABEL.
              // Never substitute a `feat/{N}` stand-in to make it look filled.
              lastPipelineState.branch,
              readIssueLabels(lastPipelineState.issue_number),
              headlessOrchestrator.getLastCostAnomalyExceeded()
            );
          }
          // Reset for the next pipeline run
          currentRunHadFailure = false;
        } else if (!lastPipelineState && state) {
          // New pipeline run starting — reset flag so a prior failure from a
          // different run cannot suppress completion of this run.
          currentRunHadFailure = false;
        }
        lastPipelineState = state;
      })
    );

    // Track pipeline failures (when a stage fails)
    // Use lastPipelineState (captured synchronously via onStateChanged) instead
    // of async getState() to avoid race condition in batch mode where state may
    // be overwritten by the next issue before the async read completes.
    context.subscriptions.push(
      pipelineStateService.onStageError(({ stage, issueNumber, error }) => {
        // Mark the current run as failed so the onStateChanged null-transition
        // handler skips addCompleted() when state.json is later cleared.
        currentRunHadFailure = true;
        const state = lastPipelineState;
        if (state && state.issue_number === issueNumber) {
          sequentialFailedList.stageFailed(
            issueNumber,
            state.title,
            // Same contract as the completion path: `""` means undetermined and
            // is forwarded as-is for FailedIssueTreeItem to label (#397/#448).
            state.branch,
            stage,
            error,
            readIssueLabels(issueNumber)
          );
        } else {
          // Fallback: record with minimal info if state doesn't match. The `""`
          // branch is deliberate — this path genuinely does not know one, and
          // saying so is the contract (#397/#448); the tree item labels it.
          sequentialFailedList.stageFailed(issueNumber, `Issue #${issueNumber}`, "", stage, error);
        }
      })
    );
  }

  const treeView = vscode.window.createTreeView("nightgauge.pipelineView", {
    treeDataProvider: treeProvider,
    dragAndDropController: dragController,
    showCollapseAll: true,
  });

  // Connect TreeView to provider for title updates (Issue #306)
  treeProvider.setTreeView(treeView);

  // Action Center — severity-ordered DecisionRequest cards (ADR 015 / #325).
  // Local-first (ADR 015 §C): attaches directly to the local Go daemon's IPC
  // connection, not the hosted-platform SSE stream, so it is a complete
  // surface with zero account/session dependency.
  const attentionTreeProvider = new AttentionTreeProvider();
  context.subscriptions.push(attentionTreeProvider);
  const attentionTreeView = vscode.window.createTreeView("nightgauge.attentionView", {
    treeDataProvider: attentionTreeProvider,
  });
  context.subscriptions.push(attentionTreeView);
  attentionTreeProvider.attach(IpcClient.getInstance());

  // Repo-scoped sweep (#93). The Action Center could only ever show what a RUN
  // had noticed; this is what asks "is this repo blocked?" when nothing is
  // running — the case the operator is least likely to catch on their own.
  // Started in extension.ts once activation settles, not here, so a slow forge
  // call can never sit in front of the sidebar rendering.
  const attentionSweepService = new AttentionSweepService({
    ipc: IpcClient.getInstance(),
    logger,
    resolveRepos: () =>
      resolveSweepRepos(workspaceManager, async () => {
        const specs: string[] = [];
        for (const folder of vscode.workspace.workspaceFolders ?? []) {
          try {
            const identity = await getRepoIdentity(folder.uri.fsPath);
            if (identity) specs.push(`${identity.owner}/${identity.repo}`);
          } catch {
            // A folder with no resolvable repo identity is simply not swept.
          }
        }
        return specs;
      }),
    // The `attention.event` push already re-renders the tree for every
    // transition the sweep writes; this covers the window where the push is not
    // yet wired (no autonomous scheduler attached).
    onChanged: () => void attentionTreeProvider.refresh(),
    // An event-driven trigger the board probe answered with "nothing moved"
    // still re-renders what the store holds — the operator asked to look.
    onRerender: () => void attentionTreeProvider.refresh(),
    // The last sweep's start survives a reload, so activation asks the board
    // probe instead of re-sweeping a workspace nothing has changed in.
    lastSweepStore: {
      get: () => context.workspaceState.get<number>("nightgauge.attention.lastSweepAt"),
      set: (ms) => void context.workspaceState.update("nightgauge.attention.lastSweepAt", ms),
    },
  });
  context.subscriptions.push(attentionSweepService);

  // Initialize project board tree views (one per status tab)
  const workspaceRoot = getWorkspaceRoot();

  const workItemSourceConfig = getWorkItemSourceConfig();
  if (workspaceRoot) {
    projectBoardService = createWorkItemProvider(
      workItemSourceConfig,
      workspaceRoot
    ) as ProjectBoardService;
  } else {
    // Create with empty workspace - will show error state
    projectBoardService = createWorkItemProvider(workItemSourceConfig, "") as ProjectBoardService;
  }
  context.subscriptions.push(projectBoardService);

  // Wire the project board service into the Repositories view drag-and-drop
  // controller now that it exists (the controller is constructed earlier, in
  // the workspaceManager block). Without this, cross-status drops onto a
  // section header silently fall through (the cross-column guard requires a
  // resolvable workspace root + board) and epic drops can't cascade sub-issues.
  repositoriesDnDController?.setBoardService(projectBoardService);

  // Wire GitHub GraphQL rate-limit state → status bar counter (real-time quota visibility).
  // ProjectBoardService fires onRateLimitState on every checkRateLimit() call (each board fetch).
  context.subscriptions.push(
    projectBoardService.onRateLimitState((state) => statusBar.updateRateLimit(state))
  );

  // Wire the measured API spend meter (#1347) → the same status bar item.
  //
  // The remaining count above is a level; this is the RATE, and the level
  // alone has never been actionable: an operator watching it fall has no way
  // to tell a busy pipeline from a runaway sweep, so every exhaustion in this
  // workspace's history was diagnosed only after the fact. The reading comes
  // from the Go binary's aggregation of the request ledger, not from a second
  // TypeScript aggregator, so the status bar and `nightgauge doctor` cannot
  // disagree about what was spent.
  //
  // Costs no GitHub quota — it reads a local file — which is the point: a
  // meter that spent quota to report on quota would appear in its own report.
  if (workspaceRoot) {
    const apiBudgetTimer = setInterval(() => {
      void (async () => {
        const binaryPath = await BinaryResolver.fromVSCode().resolve();
        if (!binaryPath) {
          statusBar.updateApiSpend(null);
          return;
        }
        statusBar.updateApiSpend(await readApiBudget({ binaryPath, cwd: workspaceRoot }));
      })();
    }, API_BUDGET_REFRESH_MS);
    // Unref so a pending refresh cannot hold the extension host alive at
    // shutdown; the dispose below is what actually stops it.
    apiBudgetTimer.unref?.();
    context.subscriptions.push({ dispose: () => clearInterval(apiBudgetTimer) });
  }

  // ── DI Container (Issue #2771 — Part 1: GitHub services; Issue #2772 — Part 2: Pipeline services) ──
  // Simple typed registry. Services are registered here and resolved by callers
  // (e.g. Dashboard) instead of creating new instances directly.
  const container = new Container();

  // Register the primary project board service.
  container.register("projectBoardService", projectBoardService);

  // Register GitHubService for sub-issue operations via IPC.
  // owner/repo are derived from project config and workspace name.
  // GitHubService is registered for future call sites; no current callers in Part 1.
  const gitHubOwner = configBridge.getProject()?.owner ?? "";
  const gitHubRepo = workspaceRoot ? path.basename(workspaceRoot) : "";
  const githubService = new GitHubService(gitHubOwner, gitHubRepo);
  container.register("githubService", githubService);

  // Register pipeline services in container (Issue #2772)
  // pipelineStateService was created above (line ~417); register it now that the container exists.
  if (pipelineStateService) {
    container.register("pipelineStateService", pipelineStateService);
  }

  // Register Part 3 services in container (Issue #2773)
  // These services are initialized before the container is created (earlier in activation),
  // so they are batch-registered here after the container is available.
  container.register("configBridge", configBridge);
  if (offlineManager) {
    container.register("offlineManager", offlineManager);
  }
  if (discordService) {
    container.register("discordService", discordService);
  }
  if (notifier) {
    container.register("notifier", notifier);
  }
  if (repositoriesTreeProvider) {
    container.register("repositoriesTreeProvider", repositoriesTreeProvider);
  }
  if (slotOutputManager) {
    container.register("slotOutputManager", slotOutputManager);
  }

  // Initialize QueryService and SavedQueriesService for GQL queries (Issue #138)
  // Must be initialized after projectBoardService
  let queryService: QueryService | null = null;
  let savedQueriesService: SavedQueriesService | null = null;
  let queryResultsProvider: QueryResultsTreeProvider | null = null;

  if (nightgaugeRoot) {
    queryService = new QueryService(projectBoardService, context.workspaceState);
    savedQueriesService = new SavedQueriesService(nightgaugeRoot);
    context.subscriptions.push(queryService);
    context.subscriptions.push(savedQueriesService);

    // Initialize QueryResultsTreeProvider for query results display
    queryResultsProvider = new QueryResultsTreeProvider(queryService);
    context.subscriptions.push(queryResultsProvider);
    container.register("queryResultsTreeProvider", queryResultsProvider);

    // Create tree view for query results
    const queryResultsTreeView = vscode.window.createTreeView("nightgauge.queryResults", {
      treeDataProvider: queryResultsProvider,
      showCollapseAll: true,
    });
    context.subscriptions.push(queryResultsTreeView);

    // Set context variable for query results visibility
    vscode.commands.executeCommand("setContext", "nightgauge.hasQueryResults", false);

    // Update context when query completes
    queryService.onQueryComplete(() => {
      vscode.commands.executeCommand("setContext", "nightgauge.hasQueryResults", true);
    });

    logger.info("QueryService and SavedQueriesService initialized");
  }

  // Initialize KnowledgeTreeProvider for knowledge base view (Issue #1686,
  // rewired to three-section model in #2964 — requires PipelineStateService
  // and IpcClient)
  if (workspaceRoot && pipelineStateService) {
    const { KnowledgeTreeProvider } = await import("../views/KnowledgeTreeProvider");
    const knowledgeTreeProvider = new KnowledgeTreeProvider(
      workspaceRoot,
      pipelineStateService,
      IpcClient.getInstance(),
      configBridge
    );
    context.subscriptions.push(knowledgeTreeProvider);

    const knowledgeTreeView = vscode.window.createTreeView("nightgauge.knowledgeView", {
      treeDataProvider: knowledgeTreeProvider,
      showCollapseAll: true,
    });
    context.subscriptions.push(knowledgeTreeView);

    workspaceManager?.onWorkspaceChanged(() => {
      const newRoot = getWorkspaceRoot();
      if (newRoot) knowledgeTreeProvider.updateWorkspaceRoot(newRoot);
    });

    // Expose refresh command
    context.subscriptions.push(
      vscode.commands.registerCommand("nightgauge.refreshKnowledgeView", () =>
        knowledgeTreeProvider.refresh()
      )
    );

    // Search Knowledge command (#2964) — prompts for a query and routes the
    // results into the Search section of the rewired tree.
    const { searchKnowledge } = await import("../commands/searchKnowledge");
    context.subscriptions.push(
      vscode.commands.registerCommand("nightgauge.searchKnowledge", () =>
        searchKnowledge(IpcClient.getInstance(), knowledgeTreeProvider)
      )
    );

    // "Unverified only" filter (#1369) — an entry is unverified when nothing
    // has confirmed it, so this is the maintainer's review queue.
    context.subscriptions.push(
      vscode.commands.registerCommand("nightgauge.knowledge.toggleUnverifiedOnly", () => {
        const next = !knowledgeTreeProvider.isUnverifiedOnly();
        knowledgeTreeProvider.setUnverifiedOnly(next);
        vscode.window.showInformationMessage(
          next
            ? "Knowledge view: showing unverified entries only."
            : "Knowledge view: showing all entries."
        );
      })
    );

    // Copy wiki-link context menu — emits [[#NNNN]] for issue dirs or
    // [[relative-path]] for other markdown files.
    context.subscriptions.push(
      vscode.commands.registerCommand(
        "nightgauge.copyWikiLink",
        async (item: { filePath?: string } | undefined) => {
          if (!item?.filePath) {
            vscode.window.showWarningMessage("No knowledge file selected");
            return;
          }
          const rel = item.filePath.startsWith(workspaceRoot)
            ? item.filePath.slice(workspaceRoot.length).replace(/^[/\\]/, "")
            : item.filePath;
          // Best-effort: detect an issue directory ".../features/NNNN-slug/..."
          const issueMatch = rel.match(/(?:features|epics)\/(\d+)-/);
          const wikiLink = issueMatch ? `[[#${issueMatch[1]}]]` : `[[${rel}]]`;
          await vscode.env.clipboard.writeText(wikiLink);
          vscode.window.showInformationMessage(`Copied wiki-link: ${wikiLink}`);
        }
      )
    );

    container.register("knowledgeTreeProvider", knowledgeTreeProvider);
    logger.info("KnowledgeTreeProvider initialized (three-section model #2964)");

    // The second "Active Issue Knowledge" view is gone (#1206). #2964 folded
    // its function into KnowledgeTreeProvider above — same PRD/decisions rows,
    // same knowledge.relatedToIssue feed — but left it registered, so the
    // sidebar carried two views saying the same nothing.
  }

  // Register KnowledgeDocumentLinkProvider for [[wiki-link]] support (Issue #1687)
  // Scoped to nightgaugeRoot so we pass the correct workspace root for knowledge resolution
  if (nightgaugeRoot) {
    const knowledgeDocumentLinkProvider = new KnowledgeDocumentLinkProvider(
      nightgaugeRoot,
      logger,
      workspaceManager?.getWorkspaceConfig() ?? undefined
    );
    context.subscriptions.push(
      vscode.languages.registerDocumentLinkProvider(
        { language: "markdown" },
        knowledgeDocumentLinkProvider
      )
    );
    context.subscriptions.push(knowledgeDocumentLinkProvider);
    container.register("knowledgeDocumentLinkProvider", knowledgeDocumentLinkProvider);
    logger.info("KnowledgeDocumentLinkProvider registered for markdown");
  }

  // Top-level project board tab views removed (Issue #2184).
  // Status groups now live under each repository in the Repositories view (#2183).
  const projectBoardViews: vscode.TreeView<BaseTreeItem>[] = [];
  const projectBoardProviders: Map<TabId, ProjectBoardTreeProvider> = new Map();

  // ── 9. Workspace startup sync ────────────────────────────────────────
  //
  // Previously this section subscribed to an explicit `onRepositoryChanged`
  // event fired by the (now removed) "Switch to Repository" flow. With the
  // current-repo pointer gone, we only need a one-time sync on init:
  // point the project board singleton + queue service + pipeline manager at
  // the resolved active repo, and wire per-repo services for the
  // Repositories tree. Cross-repo routing now happens via explicit
  // repo arguments at each call site (or via the autonomous allowlist).

  if (workspaceManager) {
    context.subscriptions.push(
      workspaceManager.onWorkspaceChanged(async () => {
        const active = resolveActiveRepository(workspaceManager);
        if (active) {
          logger.info("onWorkspaceChanged: syncing to active repo", {
            repo: active.name,
            path: active.path,
          });
          // Tell the Go binary about the workspace root. MUST await so the
          // binary's workspaceRoot is updated before any subsequent
          // config.getProjectConfig call (dispatched in a goroutine) reads it.
          try {
            await IpcClient.getInstance().workspaceSetRoot(active.path);
          } catch (err) {
            logger.warn("Failed to update Go workspace root on startup", {
              error: err,
            });
          }

          // updateWorkspaceRoot() already clears all caches. Use refreshView()
          // instead of refresh() so providers don't each call clearCache() again,
          // which would null fetchAllItemsInFlight and defeat deduplication.
          projectBoardService.updateWorkspaceRoot(active.path);
          for (const provider of projectBoardProviders.values()) {
            provider.refreshView();
          }

          issueQueueService?.updateWorkspaceRoot(active.path);
          concurrentPipelineManager?.updateRepoRoot(active.path);
        }

        if (!workspaceManager!.isMultiWorkspace() || !repositoriesTreeProvider) {
          return;
        }

        // Wire one IWorkItemProvider per repo for live count display.
        // Use createWorkItemProvider so the per-repo provider respects the
        // configured work_item_source.mode (e.g., "composite" enables repo-only
        // issue discovery via CompositeAdapter + ReadyIssueTreeProvider).
        const wic = getWorkItemSourceConfig();
        const perRepoServices = new Map<string, IWorkItemProvider>();
        for (const repo of workspaceManager!.getAllRepositories()) {
          perRepoServices.set(
            repo.name,
            new ReadyIssueTreeProvider(createWorkItemProvider(wic, repo.path))
          );
        }
        repositoriesTreeProvider.setProjectBoardServices(perRepoServices);
        logger.info("Per-repo project board services wired", {
          repos: Array.from(perRepoServices.keys()),
        });
      })
    );
  }

  // ── Startup sync ──────────────────────────────────────────────────────
  // WorkspaceManager.initialize() fires onWorkspaceChanged once, but because
  // it was NOT awaited (section 2), intervening `await`s may let it resolve
  // and fire the event before the handler above is registered. Handle that
  // race by running the same sync directly after initialize() resolves.
  if (workspaceManager) {
    workspaceInitPromise?.then(() => {
      const active = resolveActiveRepository(workspaceManager);
      if (!active) return;

      // If the active repo is the same as the startup root, no sync needed.
      if (active.path === nightgaugeRoot) return;

      logger.info("Startup sync: event handler missed, syncing manually", {
        repo: active.name,
        path: active.path,
      });

      IpcClient.getInstance()
        .workspaceSetRoot(active.path)
        .then(() => {
          projectBoardService.updateWorkspaceRoot(active.path);
          for (const provider of projectBoardProviders.values()) {
            provider.refreshView();
          }
          issueQueueService?.updateWorkspaceRoot(active.path);
          concurrentPipelineManager?.updateRepoRoot(active.path);

          if (workspaceManager!.isMultiWorkspace() && repositoriesTreeProvider) {
            const wic = getWorkItemSourceConfig();
            const perRepoServices = new Map<string, IWorkItemProvider>();
            for (const repo of workspaceManager!.getAllRepositories()) {
              perRepoServices.set(
                repo.name,
                new ReadyIssueTreeProvider(createWorkItemProvider(wic, repo.path))
              );
            }
            repositoriesTreeProvider.setProjectBoardServices(perRepoServices);
          }
        })
        .catch((err) => logger.warn("Startup sync failed", { error: err }));
    });
  }

  // ── 11. Context viewer ────────────────────────────────────────────────

  // Initialize context file viewer over the clone's pipeline directory
  // (ADR-024 § 7). Without a repository there are no context files to show.
  const contextViewer = new ContextFileViewer(
    isUsableWorkspaceRoot(nightgaugeRoot) ? pipelineStateDir(nightgaugeRoot) : ""
  );

  // ── 12. Dashboard & output ────────────────────────────────────────────

  // Initialize TelemetryStore for JSONL-based history (Issue #1007)
  // Must be initialized before Dashboard so it can be passed as dependency.
  let telemetryStore: TelemetryStore | null = null;
  if (nightgaugeRoot) {
    telemetryStore = new TelemetryStore(nightgaugeRoot);
    container.register("telemetryStore", telemetryStore);
  }

  // Forward reference set after Dashboard is created (line ~1569).
  // Used by the pipeline.complete handler to trigger a history reload after write.
  let dashboardHistoryReloader: (() => Promise<void>) | null = null;

  // Subscribe to Go pipeline.complete for post-run UI work (Issue #1984, #141).
  // The Go scheduler emits this event on every pipeline completion (success or
  // failure) and is also the authoritative writer of the run's history record —
  // the extension reads that record, it does not produce one.
  {
    const ipc = IpcClient.getInstance();
    const goDeps: GoPipelineCompleteDeps = {
      pipelineCompleteIssues,
      get dashboardHistoryReloader() {
        return dashboardHistoryReloader;
      },
      recordHealthSnapshotForRun: (issueNumber, costUsd, repo, runId) =>
        dashboard.recordHealthSnapshotForRun(issueNumber, costUsd, repo, runId),
      get telemetryUploaderService() {
        return telemetryUploaderService;
      },
      logger,
    };
    const goCompleteSub = ipc.on("pipeline.complete", (d) => handleGoPipelineComplete(goDeps, d));
    context.subscriptions.push({
      dispose: () => goCompleteSub.dispose(),
    });

    // Model-unavailable fallback notifications (#42). The Go scheduler emits
    // pipeline.modelFallback when the API rejects a stage's model (not on
    // plan / unknown ID / model usage cap) and the run substitutes the
    // next-best tier. Surface it on both user-facing channels: a VSCode
    // warning toast and a Discord embed.
    const firstLine = (text: string): string => {
      const line = text.split("\n", 1)[0] ?? "";
      return line.length > 160 ? `${line.slice(0, 157)}...` : line;
    };
    const disposeModelFallback = ipc.on("pipeline.modelFallback", (data: unknown) => {
      const d = data as {
        repo?: string;
        issueNumber?: number;
        stage?: string;
        fromModel?: string;
        toModel?: string;
        reason?: string;
      };
      if (!d?.fromModel || !d?.toModel) return;
      const summary =
        `${d.fromModel} was rejected by the API` +
        (d.reason ? ` (${firstLine(d.reason)})` : "") +
        ` — ${d.stage ?? "stage"} fell back to ${d.toModel} for the rest of this run.`;
      logger.warn("Model fallback", {
        repo: d.repo,
        issueNumber: d.issueNumber,
        stage: d.stage,
        fromModel: d.fromModel,
        toModel: d.toModel,
      });
      void vscode.window.showWarningMessage(`Nightgauge: ${summary}`);
      void discordService?.notifyModelFallback(d.issueNumber ?? 0, summary);
    });
    context.subscriptions.push({
      dispose: () => disposeModelFallback.dispose(),
    });
  }

  // Initialize dashboard
  // Pass nightgaugeRoot so Dashboard can subscribe to PipelineStateService
  // and receive real-time pipeline updates.
  // Pass TelemetryStore for JSONL-sourced history (Issue #1007).
  const dashboard = new Dashboard(
    context.extensionUri,
    context.workspaceState,
    nightgaugeRoot ?? undefined,
    telemetryStore ?? undefined,
    container
  );

  // Wire up the history reloader so the pipeline.complete handler above can
  // trigger a dashboard refresh after writing a new run record to TelemetryStore.
  dashboardHistoryReloader = () => dashboard.reloadHistory();

  // Adapter usage meter (Issue #659) — the first production consumer of
  // AdapterUsageService (#658 shipped it with none; see ADR 018's
  // Consequences). Requires nightgaugeRoot: with no workspace/git root there is
  // no `pipelineStateDir(root)/history/` to read, so the meter stays hidden
  // rather than wired against a path that cannot exist.
  //
  // The Claude subscription-window provider (Issue #709) needs a place to
  // persist the rate-limit readings it cannot observe at rest, so the store is
  // created here and handed to two collaborators: this service reads it, and
  // PipelineBridge writes to it from the CLI stream. One store instance,
  // exactly like the one AdapterUsageService instance below — two would let
  // the meter read readings the pipeline never wrote.
  //
  // Account-scoped, not workspace-scoped (Issue #730): the utilization is one
  // allowance shared by every Claude Code session the operator runs, and the
  // `nightgauge hook claude-statusline` writer that keeps it current at rest
  // runs outside any particular workspace. Constructed before the nightgaugeRoot
  // gate for the same reason — it needs no workspace to exist.
  const claudeRateLimitStore = ClaudeRateLimitStore.forAccount();

  // (#807) Re-point a status line whose binary an extension update deleted.
  // Fire-and-forget: this reads and possibly rewrites a file outside the
  // workspace, and neither a slow disk nor an unreadable settings.json is a
  // reason to hold up activation. Placed next to the store because the store is
  // the thing that goes stale when the wiring dies — since 2026-08-20 on the
  // machine this was found on, with nothing reporting it.
  void repairStaleClaudeStatusLine({
    logger: {
      info: (message) => logger.info(message),
      warn: (message) => logger.warn(message),
    },
  });
  let adapterUsageService: AdapterUsageService | null = null;
  if (nightgaugeRoot) {
    adapterUsageService = AdapterUsageService.forWorkspace(
      nightgaugeRoot,
      dashboard.getState(),
      claudeRateLimitStore
    );
    // Restore the persisted window selection before the first snapshot
    // renders, so a reload resumes on the window the user had cycled to
    // (Issue #659 AC — selection "survives a window reload").
    const restoredWindowId = context.workspaceState.get<string | null>(
      USAGE_WINDOW_STATE_KEY,
      null
    );
    statusBar.setSelectedUsageWindowId(restoredWindowId);
    context.subscriptions.push(
      adapterUsageService.onDidChangeUsage((snapshot) => statusBar.showUsageSnapshot(snapshot))
    );
    // Dashboard usage & quota panel (Issue #661) — the second consumer of the
    // same service instance. Deliberately the same instance, not a second
    // AdapterUsageService: the panel and the status-bar meter must answer the
    // same question with the same number (epic #657 / ADR 018).
    dashboard.setAdapterUsageService(adapterUsageService);
    adapterUsageService.initialize();
    context.subscriptions.push(adapterUsageService);
  }

  // Usage-limits budget alerts (Issue #1333), sourced from
  // AdapterUsageService's calendar-bounded `monthly` window rather than
  // DashboardState.getAggregates("all") — the latter is unbounded in time
  // and reads as permanently over-budget past the first month (Issue #683).
  // Only meaningful when a workspace is open (see adapterUsageService above).
  const usageLimitsService: UsageLimitsService | null = adapterUsageService
    ? new UsageLimitsService(adapterUsageService, notificationService)
    : null;
  if (usageLimitsService) {
    usageLimitsService.initialize();
    context.subscriptions.push(usageLimitsService);
    dashboard.setUsageLimitsService(usageLimitsService);
  }

  // Connect Dashboard to CompletedIssuesService for live updates (Issue #1164)
  dashboard.setCompletedIssuesService(completedIssuesService);

  // Connect Dashboard to IssueQueueService for live queue updates (Issue #1164)
  if (issueQueueService) {
    dashboard.setQueueService(issueQueueService);
  }

  // Connect Dashboard to ConcurrentPipelineManager for live active-slot data.
  // Go's queue.changed omits active slots (items are dequeued before running),
  // so the TS-side manager is the authoritative source for what's executing.
  if (concurrentPipelineManager) {
    dashboard.setConcurrentPipelineManager(concurrentPipelineManager);
  }

  // Initialize Brownfield Modernization Dashboard (Issue #1163)
  let brownfieldDashboard: BrownfieldDashboard | null = null;
  if (nightgaugeRoot) {
    const brownfieldDataService = new BrownfieldDataService(nightgaugeRoot);
    brownfieldDashboard = new BrownfieldDashboard(context.extensionUri, brownfieldDataService);
    context.subscriptions.push(brownfieldDataService, brownfieldDashboard);
  }

  // Initialize Knowledge Value Dashboard (Issue #3600)
  const knowledgeValueDashboard = new KnowledgeValueDashboard(context.extensionUri);
  context.subscriptions.push(knowledgeValueDashboard);

  // Initialize output window using ConfigBridge (Issue #476)
  const outputWindowSettings = getOutputWindowSettings();
  const outputWindowConfig = {
    autoOpen: outputWindowSettings.autoOpen,
    autoScroll: outputWindowSettings.autoScroll,
    wordWrap: outputWindowSettings.wordWrap,
    verboseLevel: outputWindowSettings.verboseLevel as "minimal" | "normal" | "verbose" | "debug",
    showTokenUsage: outputWindowSettings.showTokenUsage,
    rehydrateFromLogs: outputWindowSettings.rehydrateFromLogs,
  };
  const outputWindow = new OutputWindow(
    context.extensionUri,
    context.workspaceState,
    outputWindowConfig
  );

  // Connect OutputWindow to HeadlessOrchestrator for interrupt control
  if (headlessOrchestrator) {
    outputWindow.setOrchestrator(headlessOrchestrator);
  }

  // Connect OutputWindow to PipelineStateService for unified state management
  // This enables automatic token usage and stage status sync
  if (pipelineStateService) {
    outputWindow.setStateService(pipelineStateService);
  }

  // Wire concurrent slot output to OutputWindow so automated-mode output
  // is visible in the Output view (not just per-slot OutputChannel tabs).
  if (slotOutputManager) {
    // Track current stage per slot run, keyed by slotKey(repo, issueNumber),
    // so onOutput can tag lines correctly: two repositories' issues with one
    // number run in two slots (#2412).
    const slotCurrentStage = new Map<string, PipelineStage>();

    slotOutputManager.setCallbacks({
      onOutput: (slotIndex, issueNumber, text, level, emittingStage, repo) => {
        // #283 defect 2: prefer the EMITTING stage carried by the event over
        // the slot's current-stage pointer — the early spinner (#981)
        // advances the pointer before the previous stage's gate runs, so
        // re-deriving here filed end-of-stage diagnostics (e.g. a
        // gate-not-invoked audit about issue-pickup) under the NEXT stage,
        // manufacturing the false "[feature-validate] detected it" story in
        // #127's forensics. Fall back only when the producer had no stage.
        const stage = emittingStage ?? slotCurrentStage.get(slotKey(repo, issueNumber));
        // Route output to per-slot buffer in the OutputWindow (Issue #2705)
        outputWindow.appendLine(text, level === "error" ? "error" : "info", stage, { slotIndex });
      },
      onStageChanged: (slotIndex, issueNumber, stage, repo) => {
        // #307 follow-up: the dispatch-seed call (onSlotStarted's direct
        // updateStage("issue-pickup")) and the real stage-start event
        // (relayed from the per-slot orchestrator's onStageStart, once the
        // stage actually begins) both target "issue-pickup" for a fresh slot
        // (#230). SlotOutputManager already gates repeats of the same stage
        // via its own per-channel `lastStage` field, but that gate lives on
        // the SlotChannel object's lifecycle, not on this callback — so a
        // channel-vs-event ordering gap (e.g. the seed racing ahead of
        // createSlotChannel) can let both calls through here. Guard
        // independently so the dispatch banner — and the disk-log line and
        // webview entry it produces — can never be written twice for a
        // stage this slot already reported.
        const runKey = slotKey(repo, issueNumber);
        const isRepeatStage = slotCurrentStage.get(runKey) === stage;
        slotCurrentStage.set(runKey, stage);
        // Automated per-stage update — ensure the panel exists without
        // stealing the user's active tab (no reveal).
        outputWindow.show();
        outputWindow.setIssueNumber(issueNumber);
        outputWindow.updateStageStatus(stage, "running");
        // Update slot stage label for tab header (Issue #2705)
        outputWindow.updateSlotStage(slotIndex, stage);
        if (!isRepeatStage) {
          outputWindow.appendLine(`Starting ${stage} for issue #${issueNumber}...`, "info", stage, {
            slotIndex,
          });
        }
      },
    });
  }

  // Wire default pipeline callbacks for queue-initiated runs (Issue #447)
  // These provide OutputWindow integration when the orchestrator starts
  // pipelines from queue auto-start or manual resume.
  // Phase tracking wired here so phases appear for ALL execution paths
  // (queue auto-start, resume, etc.), not just pickupIssue. @see Issue #1115
  if (headlessOrchestrator) {
    const defaultPhaseTracker = createPhaseTracker(pipelineStateService!);
    const defaultStreamHandler = createStreamOutputHandler(outputWindow, {
      onPhaseDetected: defaultPhaseTracker.onPhaseDetected,
    });

    // Sequential slot registration state (Issue #2812)
    // Tracks one slot per pipeline run so the output window tab bar renders
    // for single-issue (non-concurrent) runs.
    let nextSequentialSlotIndex = 0;
    let sequentialSlotIndex: number | null = null;

    headlessOrchestrator.setDefaultPipelineCallbacks({
      onStageStart: (stage) => {
        // Automated per-stage update — ensure the panel exists without
        // stealing the user's active tab (no reveal).
        outputWindow.show();
        // #191: scope the sequential run's disk session log to its target
        // repo (cross-repo runs previously logged into workspaceFolders[0]'s
        // repo). Idempotent per stage; cleared on pipeline completion.
        const runOverrideSlug = headlessOrchestrator!.getRepoOverride();
        outputWindow.setRunLogRoot(
          runOverrideSlug
            ? (workspaceManager?.findRepositoryByGitHub(runOverrideSlug)?.path ?? null)
            : null
        );
        // Set issue number from pipeline state (async, fire-and-forget).
        // On the first stage of each pipeline run, also register a sequential
        // slot so the output window tab bar renders for single-slot runs (#2812).
        pipelineStateService
          ?.getCurrentIssueNumber()
          .then((num) => {
            if (num) {
              outputWindow.setIssueNumber(num);
              if (sequentialSlotIndex === null) {
                sequentialSlotIndex = nextSequentialSlotIndex++;
                // Carry the run's identity so a reused index held by a settled run
                // of the same issue starts a new record (#2808).
                outputWindow.registerSlotInfo(
                  sequentialSlotIndex,
                  num,
                  `Issue #${num}`,
                  headlessOrchestrator!.getRepoOverride() ?? undefined,
                  { runId: pipelineStateService?.getRunId() ?? undefined }
                );
              }
            }
          })
          .catch(() => {});
        outputWindow.updateStageStatus(stage, "running");
        outputWindow.appendLine(`Starting ${getStageLabel(stage)}...`, "info", stage);
        statusBar.showRunning(stage);
        treeProvider.updateStageStatus(stage, "running");
      },
      onStageComplete: (stage, result) => {
        // Flush the stream buffer for this stage so any remaining
        // phase markers are detected before we complete the last phase.
        defaultStreamHandler.flushStage(stage);
        defaultPhaseTracker.completeStagePhases(stage);

        if (result.success) {
          outputWindow.updateStageStatus(stage, "complete");
          treeProvider.updateStageStatus(stage, "complete");
          outputWindow.appendLine(`\u2713 ${getStageLabel(stage)} completed`, "info", stage);
          statusBar.showComplete(stage);
        } else {
          outputWindow.updateStageStatus(stage, "error");
          treeProvider.updateStageStatus(stage, "failed");
          outputWindow.appendLine(
            `\u2717 ${getStageLabel(stage)} failed: ${result.error?.message || "Unknown error"}`,
            "error",
            stage
          );
          statusBar.showError(result.error?.message || "Stage failed");
        }
      },
      onStageError: (_stage, _error) => {
        // Platform telemetry for stage errors is emitted by the Go IPC layer
        // when PipelineStateService reports the failed transition. No-op here.
      },
      onStdout: (stage, data) => defaultStreamHandler.onStdout(stage, data),
      onStderr: (stage, data) => defaultStreamHandler.onStderr(stage, data),
      onStallWarningClear: (stage) => {
        outputWindow.removeStallWarnings(stage);
      },
      onPipelineComplete: (result) => {
        // #3487: a partial-delivery no-op is not a failure. Its gate's stage
        // error put the issue on the Failed list; take it off, on the
        // booking's structured field only.
        sequentialFailedList.completed(result);
        // Terminal platform telemetry (pipeline_done) is emitted inside
        // HeadlessOrchestrator.firePipelineComplete via the run's state service,
        // so it covers every completion path uniformly. This callback only
        // handles in-process UI refresh below.
        // Refresh tree views after ANY pipeline completion path (success,
        // failure, budget kill, stall kill, user abort, early exit).
        // Scope to the pipeline's actual target repo so only that repo's
        // fresh indicator lights up — not every repository in the workspace.
        // Issue #2340: tree views didn't refresh after pipeline completion.
        // Follow-up: constrain to the pipeline's repo (matches concurrent-slot
        // behavior — see onSlotCompleted above).
        const scopedRefresh = (repoSlug: string | undefined) => {
          if (repoSlug) {
            projectBoardService.invalidateStatusCache(repoSlug, [
              "ready",
              "in-progress",
              "in-review",
              "done",
            ]);
            repositoriesTreeProvider?.invalidateAndRefreshRepo(repoSlug);
          } else {
            logger.warn("Pipeline completed without resolvable repoSlug — skipping refresh");
          }
        };

        // Prefer the orchestrator's repoOverride — that's the authoritative
        // target repo for this run. Fall back to active workspace detection
        // only when no override is set (single-repo workspaces).
        const overrideSlug = headlessOrchestrator!.getRepoOverride();
        if (overrideSlug) {
          scopedRefresh(overrideSlug);
        } else {
          const workspaceRoot = getWorkspaceRoot();
          if (workspaceRoot) {
            void getRepoIdentity(workspaceRoot)
              .then((identity) => {
                scopedRefresh(identity ? `${identity.owner}/${identity.repo}` : undefined);
              })
              .catch(() => scopedRefresh(undefined));
          } else {
            scopedRefresh(undefined);
          }
        }
        // Settle the run's slot: this is the only completion signal a
        // sequential run has (#2785). A deferral is not a failure, and no cost
        // arrives here, so the slot keeps its running total.
        if (sequentialSlotIndex !== null) {
          const settled = result.success || result.deferred === true;
          outputWindow.notifySlotCompleted(
            sequentialSlotIndex,
            settled ? "complete" : "error",
            undefined
          );
        }
        // Reset per-run slot state so the next pipeline run registers a new slot (#2812)
        sequentialSlotIndex = null;
        // Clear the per-run log root so non-run output falls back to the
        // bootstrap default (#191).
        outputWindow.setRunLogRoot(null);
      },
    });
  }

  // Configure disk logging and pipeline settings from config.yaml
  // Reads pipeline.logs config and pr.auto_merge for pipeline execution behavior
  if (nightgaugeRoot) {
    const workspaceRootForLogs = nightgaugeRoot; // Capture for closure
    const yamlService = new NightgaugeYamlService(workspaceRootForLogs);
    yamlService
      .read()
      .then((result) => {
        if (result.success && result.config) {
          const logsConfig = result.config.pipeline?.logs;
          outputWindow.setLogConfig(workspaceRootForLogs, logsConfig);
          // #1051: give the Nightgauge output channel a durable sink too.
          // Without this the channel's stream — extension lifecycle, config
          // resolution, board sync, gate results, auto-cleanup — exists only in
          // the panel and is lost when the window closes. #2030: this stream
          // is extension-only (no Go reader), so it lands under
          // `context.logUri`, never under the workspace's `cloneLogsDir(root)`.
          installLogDiskSink(context.logUri.fsPath);
          logger.debug("Disk logging configured", { logsConfig });

          // Wire pr.auto_merge to orchestrator deferMerge setting
          // auto_merge=true means DON'T defer (run full pipeline)
          // auto_merge=false means DO defer (require manual PR merge)
          const prConfig = result.config.pull_request ?? result.config.pr;
          if (headlessOrchestrator && prConfig) {
            const autoMerge = prConfig.auto_merge ?? true;
            headlessOrchestrator.setConfig({ deferMerge: !autoMerge });
            logger.debug("Pipeline deferMerge configured", {
              autoMerge,
              deferMerge: !autoMerge,
            });
          }
        } else {
          // Use defaults if no config
          outputWindow.setLogConfig(workspaceRootForLogs);
          installLogDiskSink(context.logUri.fsPath);
          logger.debug("Disk logging configured with defaults");
        }
        yamlService.dispose();
      })
      .catch((error) => {
        // Log but don't fail - disk logging is non-critical
        logger.warn("Failed to read config.yaml for disk logging config", {
          error,
        });
        outputWindow.setLogConfig(workspaceRootForLogs);
      });
  }

  // ── 13. Context watcher ───────────────────────────────────────────────

  // Initialize context watcher for Ready Issues → Pipeline integration
  // This watches pipelineStateDir(root)/ for context files created by Claude Code terminal
  // Use nightgaugeRoot (git root) so we watch the correct directory
  if (nightgaugeRoot) {
    const contextWatcher = new ContextWatcherService(nightgaugeRoot, logger);

    /**
     * The "owner/repo" the singleton state service's runs belong to.
     *
     * Read from the workspace manifest entry for the root this extension host
     * is driving — the same source `ConcurrentPipelineManager` uses for a
     * slot with no cross-repo override. Not invented and not a guess: a repo
     * with no resolvable GitHub identity returns "" and the run is reported
     * unattributed, exactly as it was before ADR-017 (#370).
     */
    const resolveWorkspaceRepoSlug = (): string => {
      for (const repository of workspaceManager?.getAllRepositories() ?? []) {
        if (nightgaugeRoot && repository.path !== nightgaugeRoot) continue;
        const gh = repository.github;
        if (gh?.owner && gh.repo) return `${gh.owner}/${gh.repo}`;
      }
      return "";
    };

    // Helper to run a stage with OutputWindow status updates via headless CLI
    // Uses PipelineStateService as single source of truth (Issue #154)
    const runStageWithOutput = async (
      stage: import("@nightgauge/sdk").PipelineStage,
      issueNumber: number
    ) => {
      // Guard: bookend stages must not run through skill runner (no SKILL.md)
      // They are handled synchronously in autoContinueToNextStage and onIssuePickedUp
      if (stage === "pipeline-start" || stage === "pipeline-finish") {
        logger.warn("runStageWithOutput called with bookend stage - skipping skill runner", {
          stage,
        });
        return;
      }

      // Track that extension is executing this stage
      // This distinguishes extension-initiated from chat-initiated runs (Issue #81)
      activeExtensionExecutions.add(stage);

      /**
       * Send this stage attempt's ONE `running` transition (ADR-017 §7.2).
       *
       * Deferred out of this position and fired from the spawn below so the
       * transition can carry the child's pid — the reconciler's liveness
       * arm 3 has nothing else to check for a stage that goes quiet (F26).
       * `runStageSkillHeadless` is synchronous and fires
       * `onStageChildSpawned` before it returns, so the pid is known by then
       * or the spawn failed. Latched: a second `running` would re-enter Go's
       * BeginStage and reset the stage clock.
       */
      let runningTransitionSent = false;
      const markStageRunning = async (stagePid?: number): Promise<void> => {
        if (runningTransitionSent) return;
        runningTransitionSent = true;
        if (!pipelineStateService) return;
        try {
          await pipelineStateService.startStage(stage, {
            ...(stagePid ? { stagePid } : {}),
          });
        } catch (error) {
          logger.warn("Failed to update pipeline state on stage start", {
            stage,
            error,
          });
        }
      };

      // Show and configure output window — runStageWithOutput is driven
      // by the ContextWatcher (chat-initiated flow), not a direct user
      // action on this window, so ensure-created (no reveal) to avoid
      // yanking the active tab away from the user.
      outputWindow.show();
      outputWindow.setIssueNumber(issueNumber);
      outputWindow.updateStageStatus(stage, "running");
      outputWindow.appendLine(
        `Starting ${getStageLabel(stage)} for issue #${issueNumber}...`,
        "info",
        stage
      );

      statusBar.showRunning(stage);

      // CRITICAL: Update TreeProvider to show running state (syncs sidebar with output)
      treeProvider.updateStageStatus(stage, "running");

      // Track previous cumulative totals to compute deltas for updateTokens().
      // onTokenUsage receives cumulative running totals from TokenAccumulator,
      // but updateTokens() is additive. @see Issue #843
      let prevUsage = {
        inputTokens: 0,
        outputTokens: 0,
        cacheReadTokens: 0,
        cacheCreationTokens: 0,
        cacheCreation5mTokens: 0,
        cacheCreation1hTokens: 0,
        costUsd: 0,
      };

      /**
       * The stage child's pid, captured synchronously by the spawn callback
       * so this attempt's single `running` transition carries it (ADR-017
       * §7.2). Zero when the spawn produced none.
       */
      let stageChildPid = 0;

      // Set up callbacks for streaming output to OutputWindow
      const callbacks: SkillRunCallbacks = {
        onStageChildSpawned: (pid) => {
          stageChildPid = pid;
        },
        onStdout: (data) => {
          // Parse stream-json output for display
          for (const line of data.split("\n")) {
            if (!line.trim()) continue;
            if (isStreamJsonEnvelope(line)) continue;
            try {
              const parsed = JSON.parse(line);
              if (parsed.type === "assistant" && parsed.message?.content) {
                for (const block of parsed.message.content) {
                  if (block.type === "text" && block.text) {
                    outputWindow.appendLine(block.text, "info", stage);
                  } else if (block.type === "tool_use") {
                    outputWindow.appendLine(`[Tool: ${block.name}]`, "tool", stage);
                  }
                }
              } else if (parsed.type === "content_block_delta" && parsed.delta?.text) {
                outputWindow.appendLine(parsed.delta.text, "info", stage);
              } else if (parsed.type === "user" && Array.isArray(parsed.message?.content)) {
                // Tool results feed the pipeline tree's activity model: fix
                // commits and failing checks are parsed from them (#1897).
                for (const block of parsed.message.content) {
                  if (block?.type !== "tool_result") continue;
                  const result = Array.isArray(block.content)
                    ? block.content
                        .map((c: { text?: unknown }) => (typeof c?.text === "string" ? c.text : ""))
                        .join("\n")
                    : typeof block.content === "string"
                      ? block.content
                      : "";
                  pipelineStateService?.recordToolCall({
                    tool: "tool_result",
                    stage,
                    target: stage,
                    timestamp: new Date(),
                    result,
                  });
                }
              }
              // Note: Token usage is now handled by onTokenUsage callback
            } catch {
              // Not JSON, use as plain text — filter envelope fragments
              if (line.trim() && !isEnvelopeFragment(line)) {
                outputWindow.appendLine(line, "info", stage);
              }
            }
          }
        },
        // Token usage callback - updates PipelineStateService (single source of truth)
        // Token updates flow through: PipelineStateService → onStateChanged → OutputWindow.syncFromState()
        // Do NOT call outputWindow.updateTokenUsage() directly - it causes duplicate updates (Issue #162)
        // Convert cumulative totals to deltas before passing to updateTokens(). @see Issue #843
        onTokenUsage: (usage) => {
          const delta = {
            inputTokens: usage.inputTokens - prevUsage.inputTokens,
            outputTokens: usage.outputTokens - prevUsage.outputTokens,
            cacheReadTokens: usage.cacheReadTokens - prevUsage.cacheReadTokens,
            cacheCreationTokens: usage.cacheCreationTokens - prevUsage.cacheCreationTokens,
            cacheCreation5mTokens:
              (usage.cacheCreation5mTokens ?? 0) - prevUsage.cacheCreation5mTokens,
            cacheCreation1hTokens:
              (usage.cacheCreation1hTokens ?? 0) - prevUsage.cacheCreation1hTokens,
            costUsd: usage.costUsd - prevUsage.costUsd,
          };
          prevUsage = {
            ...usage,
            cacheCreation5mTokens: usage.cacheCreation5mTokens ?? 0,
            cacheCreation1hTokens: usage.cacheCreation1hTokens ?? 0,
          };

          if (pipelineStateService) {
            pipelineStateService
              .updateTokens({
                inputTokens: delta.inputTokens,
                outputTokens: delta.outputTokens,
                cacheReadTokens: delta.cacheReadTokens,
                cacheCreationTokens: delta.cacheCreationTokens,
                cacheCreation5mTokens: delta.cacheCreation5mTokens,
                cacheCreation1hTokens: delta.cacheCreation1hTokens,
                costUsd: delta.costUsd,
                stage,
              })
              .catch((err) => {
                logger.warn("Failed to update pipeline state tokens", {
                  err,
                });
              });
          }

          logger.debug("Token usage from skillRunner", {
            stage,
            inputTokens: usage.inputTokens,
            outputTokens: usage.outputTokens,
          });
        },
        // Live in-stage token/cost estimate (#233), already throttled to >=5s in
        // skillRunner. Mirror the Go-driven path (PipelineBridge): fire-and-forget
        // a stage_progress event to the platform via Go. The local UI is already
        // driven by onTokenUsage above, so this does NOT touch pipelineStateService
        // (avoids double-counting) — it only streams the estimate to the platform.
        onStageProgress: (usage, activity) => {
          // No identity installed → no send (ADR-017 step 4, D2).
          // `notifyStageProgress` is run-progress class, so `runId: ""` is
          // refused `run_id_required` — once per 5-second tick — by a
          // callback that was never speaking for a run. Skip and say so.
          const progressRunId = pipelineStateService?.getRunId() ?? null;
          if (progressRunId === null) {
            logger.warn(
              "pipeline.notifyStageProgress — local-only state service — no run identity " +
                "installed; IPC notify skipped (ADR-017 step 4)",
              { stage, issueNumber }
            );
            return;
          }
          IpcClient.getInstance()
            .call("pipeline.notifyStageProgress", {
              // The singleton's installed run pins its own repo (beginRun),
              // which is the dispatch's real "owner/name". The hardcoded ""
              // this replaces is why these estimates reached the platform
              // unattributed (ADR-017 Decision 10).
              repo: pipelineStateService?.getRunRepo() ?? "",
              issueNumber,
              stage,
              inputTokens: usage.inputTokens,
              outputTokens: usage.outputTokens,
              cacheReadTokens: usage.cacheReadTokens,
              costUsd: usage.costUsd,
              activity,
              runId: progressRunId,
            } satisfies NotifyStageProgressParams)
            .catch((err: unknown) => {
              handleIpcRejection({
                method: "pipeline.notifyStageProgress",
                stage,
                runId: progressRunId,
                err,
              });
              logger.warn("Failed to notify stage progress", { stage, err });
            });
        },
        onStderr: (data) => {
          for (const line of data.split("\n")) {
            if (!line.trim()) continue;
            if (isStreamJsonEnvelope(line)) continue;
            if (isEnvelopeFragment(line)) continue;
            const isError =
              line.toLowerCase().includes("error") || line.toLowerCase().includes("failed");
            outputWindow.appendLine(line, isError ? "error" : "warning", stage);
          }
        },
        onComplete: async (result) => {
          // Remove from active executions first (Issue #81)
          activeExtensionExecutions.delete(stage);

          // Context-window telemetry (#1668) rides the "complete" notify.
          if (
            pipelineStateService &&
            (result.peakStepInputTokens !== undefined ||
              result.contextWindowTokens !== undefined ||
              result.compactionCount !== undefined)
          ) {
            await pipelineStateService
              .updateTokens({
                inputTokens: 0,
                outputTokens: 0,
                stage,
                peakStepInputTokens: result.peakStepInputTokens,
                contextWindowTokens: result.contextWindowTokens,
                compactionCount: result.compactionCount,
              })
              .catch((err) => logger.warn("Failed to record stage context telemetry", { err }));
          }

          if (result.success) {
            logger.info("Stage completed successfully", { stage, issueNumber });

            // Update PipelineStateService (single source of truth)
            if (pipelineStateService) {
              try {
                // Attribute the stage to the served model (#91) + executing
                // adapter so the Go notify handler records them for BuildV2Record
                // (#268: by-model cost breakdown + Adapter Mix donut).
                await pipelineStateService.completeStage(stage, {
                  model: result.servedModel ?? result.modelDecision?.model,
                  adapter: result.adapterDecision?.adapter,
                  // The raw served envelope (#888) — NOT fallen back to the requested
                  // values the way `model` above is. Undefined means the executor
                  // reported nothing, and Go records that as absent rather than
                  // inventing an observation.
                  servedModel: result.servedModel,
                  servedEffort: result.servedEffort,
                  pluginVersion: result.pluginVersion,
                  servedThinking: result.servedThinking,
                });
              } catch (error) {
                logger.warn("Failed to update pipeline state on stage complete", {
                  stage,
                  error,
                });
              }
            }

            // CRITICAL: Update BOTH OutputWindow AND TreeProvider for state alignment
            outputWindow.updateStageStatus(stage, "complete");
            treeProvider.updateStageStatus(stage, "complete");

            outputWindow.appendLine(`\u2713 ${getStageLabel(stage)} completed`, "info", stage);
            statusBar.showComplete(stage);

            // Trigger auto-continue if enabled (for stages not handled by ContextWatcher)
            // This ensures feature-validate and pr-merge can auto-continue
            autoContinueToNextStage(stage, issueNumber);
          } else {
            logger.error("Stage failed", {
              stage,
              issueNumber,
              error: result.error?.message ?? "Unknown error",
            });

            // Update PipelineStateService with failure
            if (pipelineStateService) {
              try {
                await pipelineStateService.failStage(
                  stage,
                  result.error?.message || "Unknown error"
                );
              } catch (error) {
                logger.warn("Failed to update pipeline state on stage failure", {
                  stage,
                  error,
                });
              }
            }

            // Update BOTH OutputWindow AND TreeProvider for error state
            outputWindow.updateStageStatus(stage, "error");
            treeProvider.updateStageStatus(stage, "failed");

            outputWindow.appendLine(
              `\u2717 ${getStageLabel(stage)} failed: ${result.error?.message || "Unknown error"}`,
              "error",
              stage
            );
            statusBar.showError(result.error?.message || "Stage failed");
          }
        },
        onError: (error) => {
          // Clean up active execution tracking on error (Issue #81)
          activeExtensionExecutions.delete(stage);

          logger.error("Stage execution error", { stage, issueNumber, error });
          outputWindow.appendLine(`Error: ${error.message}`, "error", stage);
        },
      };

      // Run stage via headless Claude Code CLI
      // SKILL.md instructions are passed as prompt
      // Each command starts a NEW conversation (context isolation)
      const handle = runStageSkillHeadless(
        stage,
        issueNumber,
        callbacks,
        undefined, // issueMetadata
        undefined, // batchContext
        undefined, // skipToPhase
        undefined, // modelOverride
        undefined, // pauseAutoRouting
        undefined, // pinnedWorkspaceRoot
        undefined, // modelOverrideSource
        undefined, // injectedSkillContent
        undefined, // autonomousMode
        undefined, // warnThresholdUsd
        undefined, // targetRepoOverride
        // ADR-017 step 3: export the singleton's installed identity to the
        // stage child as NIGHTGAUGE_RUN_ID. Undefined when no run is
        // installed — the child must inherit nothing in that case.
        pipelineStateService?.getRunId() ?? undefined
      );

      // ADR-017 §7.2: the ONE `running` transition for this attempt, now that
      // the synchronous spawn callback has captured the pid.
      void markStageRunning(stageChildPid || undefined);

      if (!handle.process) {
        // Error already reported via callbacks
        return;
      }

      outputWindow.appendLine(`Running ${getStageLabel(stage)} in headless mode...`, "info", stage);
    };

    // Helper to auto-continue to next stage if enabled
    // Helper to auto-continue to next stage if enabled (Issue #476 - Uses ConfigBridge)
    const autoContinueToNextStage = async (completedStage: string, issueNumber: number) => {
      const pipelineUISettings = getPipelineUISettings();

      if (!pipelineUISettings.autoContinue) {
        return;
      }

      const nextStage = getNextStage(completedStage as import("@nightgauge/sdk").PipelineStage);
      if (!nextStage) {
        // Pipeline complete - handle completion flow
        logger.debug("No next stage - pipeline complete");
        handlePipelineComplete(issueNumber);
        return;
      }

      // Handle pipeline-finish bookend stage synchronously (zero AI tokens)
      // This stage runs deterministically — no SKILL.md, no Claude CLI
      if (nextStage === "pipeline-finish") {
        logger.info("Running pipeline-finish bookend stage", { issueNumber });
        if (pipelineStateService) {
          try {
            await pipelineStateService.startStage("pipeline-finish", {
              forceBackward: true,
            });
            treeProvider.updateStageStatus("pipeline-finish", "running");
            // Update OutputWindow status chip for bookend stage (Issue #284)
            outputWindow.updateStageStatus("pipeline-finish", "running");
            // Brief pause so the tree renders "running" before completing
            await new Promise((r) => setTimeout(r, 500));

            // History RunRecord write (#232): the Go pipeline.notifyComplete
            // handler is now the SOLE authoritative writer of the interactive
            // RunRecord — it writes to the run's TARGET repo for both success
            // and failure. This TS bookend no longer writes one. The two former
            // TS writers (the pipeline.complete subscriber for Go-scheduler runs,
            // and this pipeline-finish write for interactive runs) both wrote to
            // the launch root and the interactive one didn't fire on failure/kill.
            // Disabling this write avoids a duplicate zero-cost ghost record
            // (Issue #2545); the dashboard TelemetryStore index self-heals by
            // rebuilding from the Go-written JSONL when stale, so nothing breaks.
            const state = await pipelineStateService.getState();
            const isGoDriven = state != null && pipelineCompleteIssues.has(state.issue_number);
            if (isGoDriven) {
              logger.info(
                "Skipping pipeline-finish history write - Go-driven execution already wrote record",
                { issueNumber: state.issue_number }
              );
            } else {
              logger.info(
                "Skipping pipeline-finish history write — the Go notifyComplete handler now writes the authoritative RunRecord to the target repo (#232)",
                { issueNumber }
              );
            }

            await pipelineStateService.completeStage("pipeline-finish");
            treeProvider.updateStageStatus("pipeline-finish", "complete");
            // Update OutputWindow status chip for bookend stage (Issue #284)
            outputWindow.updateStageStatus("pipeline-finish", "complete");
            logger.info("Pipeline-finish bookend stage completed");
          } catch (error) {
            logger.warn("Failed to complete pipeline-finish stage", { error });
            try {
              await pipelineStateService.failStage(
                "pipeline-finish",
                error instanceof Error ? error.message : "Unknown error"
              );
              treeProvider.updateStageStatus("pipeline-finish", "failed");
              // Update OutputWindow status chip for error state (Issue #284)
              outputWindow.updateStageStatus("pipeline-finish", "error");
            } catch (stateErr) {
              logger.warn("Failed to mark pipeline-finish as failed", {
                stateErr,
              });
            }
          }
        }
        handlePipelineComplete(issueNumber);
        return;
      }

      // Check if pipeline is paused
      const isPaused = await pipelineStateService?.isPaused();
      if (isPaused) {
        logger.info("Pipeline is paused, not auto-continuing", {
          completedStage,
          nextStage,
        });
        return;
      }

      // Check execution mode from PipelineStateService
      const executionMode = await pipelineStateService?.getExecutionMode();

      // Get delay from ConfigBridge (Issue #476)
      const delay = pipelineUISettings.autoContinueDelay;

      if (executionMode === "automatic") {
        // AUTOMATIC MODE: No notification, just run
        logger.info("Auto-continuing to next stage (automatic mode)", {
          completedStage,
          nextStage,
          issueNumber,
          delay,
        });

        // IMMEDIATE: Show spinner before delay for instant visual feedback (#634)
        // setStatus() is idempotent — runStageWithOutput will call these again harmlessly
        treeProvider.updateStageStatus(nextStage, "running");
        outputWindow.updateStageStatus(nextStage, "running");
        statusBar.showRunning(nextStage);

        setTimeout(() => {
          runStageWithOutput(nextStage, issueNumber);
        }, delay);
      } else {
        // MANUAL MODE: Show notification with proper dismiss handling
        logger.info("Auto-continuing to next stage (manual mode)", {
          completedStage,
          nextStage,
          issueNumber,
          delay,
        });

        // Delay before continuing (allows UI to update)
        setTimeout(() => {
          vscode.window
            .showInformationMessage(
              `${getStageLabel(completedStage as import("@nightgauge/sdk").PipelineStage)} complete. Continue to ${getStageLabel(nextStage)}?`,
              "Run Now",
              "Yes to All",
              "Pause"
            )
            .then(async (selection) => {
              if (selection === "Run Now") {
                // User explicitly chose to continue
                await pipelineStateService?.resumePipeline();
                runStageWithOutput(nextStage, issueNumber);
              } else if (selection === "Yes to All") {
                // User chose to run all remaining stages automatically
                logger.info("User selected Yes to All - switching to automatic mode", {
                  completedStage,
                  nextStage,
                  issueNumber,
                });
                await pipelineStateService?.setExecutionMode("automatic");
                await pipelineStateService?.resumePipeline();
                runStageWithOutput(nextStage, issueNumber);
              } else {
                // User clicked "Pause" OR dismissed (selection === undefined)
                // Treat both as "pause" - this fixes the dismiss = continue bug
                logger.info("Pipeline paused by user", {
                  nextStage,
                  dismissed: selection === undefined,
                });
                await pipelineStateService?.pausePipeline();
                vscode.window.showInformationMessage(
                  `Pipeline paused. Run "${getStageLabel(nextStage)}" to continue.`
                );
              }
            });
        }, delay);
      }
    };

    // Handle pipeline completion after pr-merge
    /**
     * Release the singleton's run identity at a terminal point of the
     * context-file route (ADR-017 Decision 10).
     *
     * Keyed `endRun`, NOT `clearPipeline`: #113 requires `_lastState` to
     * survive until the operator resets (the summary panel reads it), and the
     * identity is a separate fact from the state. Without this the route's
     * `beginRun` is a corpse that refuses the NEXT pickup forever.
     */
    const releaseRunIdentity = (reason: string, issueNumber: number): void => {
      const held = pipelineStateService?.getRunId();
      if (!held) return;
      pipelineStateService?.endRun(held);
      logger.debug("Released the run identity", { reason, issueNumber, runId: held });
    };

    // The interactive pipeline's completion terminal (Issue #1188). Extracted
    // to src/bootstrap/pipelineFinish.ts so its behaviour is executed by a
    // test rather than merely spelled in the handler's source text — see that
    // file for why this is NOT consolidated with handleGoPipelineComplete
    // (#500), the Go IPC pipeline.complete handler above.
    const handlePipelineComplete = (issueNumber: number) =>
      handleInteractivePipelineComplete(
        {
          releaseRunIdentity,
          notifyPipelineComplete: notificationService
            ? (n: number) => notificationService.notifyPipelineComplete(n)
            : null,
          getState: pipelineStateService ? () => pipelineStateService.getState() : null,
          showSummary: async (state) => {
            if (!pipelineSummary) {
              pipelineSummary = new PipelineSummary(context.extensionUri);
            }
            await pipelineSummary.show(state);
          },
          showCompletionPrompt: (n: number) =>
            Promise.resolve(
              vscode.window.showInformationMessage(
                `Pipeline complete for issue #${n}!`,
                "Complete & Reset",
                "Keep Open"
              )
            ),
          resetPipeline: (n?: number) => resetPipeline(n),
          logger,
        },
        issueNumber
      );

    // Reset pipeline state and context files
    // Uses nightgaugeRoot (git root) for correct .nightgauge directory location
    const resetPipeline = async (issueNumber?: number) => {
      if (!nightgaugeRoot) {
        return;
      }

      try {
        // Clear PipelineStateService
        await pipelineStateService?.clearPipeline();

        // Delete context files
        const contextDir = pipelineStateDir(nightgaugeRoot);
        const plansDir = clonePlansDir(nightgaugeRoot);

        if (issueNumber) {
          // Clean up specific issue files
          const filesToDelete = [
            `issue-${issueNumber}.json`,
            `planning-${issueNumber}.json`,
            `dev-${issueNumber}.json`,
            `validate-${issueNumber}.json`,
            `pr-${issueNumber}.json`,
          ];

          // Listed from disk: the class dirs live under the git directory,
          // which `findFiles` never searches (#2037).
          const files = [
            ...(await listCloneFiles(contextDir, (n) => filesToDelete.includes(n))),
            ...(await listCloneFiles(
              contextDir,
              (n) => n.startsWith("running-") && n.endsWith(".json")
            )),
            ...(await listCloneFiles(
              plansDir,
              (n) => n.startsWith(`${issueNumber}-`) && n.endsWith(".md")
            )),
          ];
          for (const file of files) {
            try {
              await vscode.workspace.fs.delete(vscode.Uri.file(file));
            } catch {
              // Ignore if file doesn't exist
            }
          }
        }

        // Reset TreeView
        treeProvider.clearIssue();
        treeProvider.resetAllStages();

        // Update status bar
        statusBar.showIdle();

        logger.info("Pipeline reset complete", { issueNumber });
        vscode.window.showInformationMessage("Pipeline reset. Ready for next issue.");
      } catch (error) {
        logger.error("Failed to reset pipeline", { error });
        vscode.window.showErrorMessage("Failed to reset pipeline");
      }
    };

    // Connect context watcher events to pipeline tree provider and PipelineStateService
    contextWatcher.onIssuePickedUp(async (issueInfo) => {
      logger.info("Issue picked up via context file", {
        issueNumber: issueInfo.number,
        title: issueInfo.title,
        baseBranch: issueInfo.baseBranch,
      });

      // Initialize PipelineStateService for this issue.
      //
      // ROUTE STATUS: UNREACHABLE TODAY. `contextWatcher.suspend()` runs
      // unconditionally at the end of this block (#1831 — all pipelines run in
      // worktrees), every producer of `_onIssuePickedUp` returns early on
      // `_suspended`, and nothing in `src/` calls `resume()` or
      // `scanExistingContext()`. It is wired correctly below anyway: a dead
      // route that is wrong is a trap for whoever revives it.
      if (pipelineStateService) {
        // A context-file pickup IS a dispatch, so it mints its own identity
        // (ADR-017 Decision 10). #870's auto-clear rule first: an identity
        // left behind by a DIFFERENT, already-complete issue is cleared to
        // make room, exactly as retryFailedIssue does. A LIVE run is never
        // cleared — `beginRun` refuses, and the refusal is SURFACED and the
        // route STOPS, because advancing the tree while the state service
        // speaks for another run is how the two sides silently diverge.
        try {
          const existingState = await pipelineStateService.getState();
          if (
            existingState &&
            existingState.issue_number !== issueInfo.number &&
            pipelineStateService.isPipelineComplete(existingState)
          ) {
            await pipelineStateService.clearPipeline();
            logger.info("Auto-cleared completed pipeline before context-file pickup", {
              cleared: existingState.issue_number,
              issueNumber: issueInfo.number,
            });
          }
          pipelineStateService.beginRun(uuidV7(), resolveWorkspaceRepoSlug(), issueInfo.number);
        } catch (error) {
          const message = error instanceof Error ? error.message : String(error);
          logger.error("Refusing context-file pickup — the pipeline holds another run", {
            issueNumber: issueInfo.number,
            error,
          });
          vscode.window.showErrorMessage(`Cannot pick up issue #${issueInfo.number}: ${message}`);
          return;
        }

        try {
          await pipelineStateService.initializePipeline(
            issueInfo.number,
            issueInfo.title,
            issueInfo.branch,
            issueInfo.baseBranch ?? "main"
          );
          // pipeline-start bookend is completed in pickupIssue.ts before
          // issue-pickup starts. No need to repeat it here.

          // Mark issue-pickup as complete since context file exists
          await pipelineStateService.completeStage("issue-pickup");

          // Set execution mode based on config.yaml auto_accept_stages config
          // If true, pipeline will auto-progress without showing notifications
          const configuredMode = getInitialExecutionMode(nightgaugeRoot ?? undefined);
          await pipelineStateService.setExecutionMode(configuredMode);
          logger.debug("Pipeline execution mode set from config", {
            executionMode: configuredMode,
          });
        } catch (error) {
          logger.warn("Failed to initialize pipeline state", { error });
        }
      }

      // Update status bar with target branch
      const baseBranch = issueInfo.baseBranch ?? "main";
      statusBar.setTargetBranch(baseBranch);

      treeProvider.setIssue(issueInfo);
      treeProvider.updateStageStatus("issue-pickup", "complete");

      // ONLY auto-continue if extension initiated this run
      // Chat-initiated runs should stop here (Issue #81)
      if (activeExtensionExecutions.has("issue-pickup")) {
        autoContinueToNextStage("issue-pickup", issueInfo.number);
      } else {
        logger.info("Chat-initiated issue pickup - not auto-continuing", {
          issueNumber: issueInfo.number,
        });
      }
    });

    contextWatcher.onIssueCleared(async (issueNumber) => {
      logger.info("Issue context cleared - pipeline complete", { issueNumber });

      // Clean up pipeline-complete tracking set (Issue #2545)
      pipelineCompleteIssues.delete(issueNumber);

      // The other terminal of this route: the context file is gone, so the run
      // is over even if `handlePipelineComplete` never fired. Releases the
      // IDENTITY only — the state below is deliberately preserved (#113).
      releaseRunIdentity("issue-cleared", issueNumber);

      // DO NOT clear pipeline state here - let summary panel handle cleanup
      // The state must be preserved until user clicks "Reset & Start New"
      // See Issue #113 for details on this race condition fix

      // Mark pr-merge as complete when context files are cleaned up
      // This is the signal that pr-merge has finished successfully
      treeProvider.updateStageStatus("pr-merge", "complete");
      // Update OutputWindow status chip for pr-merge completion (Issue #284)
      outputWindow.updateStageStatus("pr-merge", "complete");

      // Issue #649's outcome-record writer used to append a second, separate
      // "outcome" record here on pr-merge cleanup, keyed off bootstrap-level
      // shared state (`nightgaugeRoot`/`telemetryStore`) rather than the
      // completing run's own identity. In a multi-repo/multi-run workspace
      // that shared state can point at a DIFFERENT repo's active slot than
      // the run that just finished, so the record landed in the wrong
      // repo's history with no `repo`/`run_id` to identify it — invisible to
      // every identity/idempotency guard (#307, #313, #316) because those
      // guards key off fields this writer never populated. Deleted outright
      // (Issue #319): the Go authoritative writer (internal/state/history.go)
      // already records the merged outcome on its own "run" record for this
      // pipeline, keyed by the completing run's real identity, so this
      // second writer added no information — only a well-documented way to
      // corrupt a sibling repo's history file.

      // Note: Status bar, tree clearing, and state cleanup are now handled by
      // resetPipeline command when user clicks "Reset & Start New" in summary panel
    });

    contextWatcher.onStageComplete(async ({ issueNumber, stage }) => {
      logger.debug("Stage complete detected from context file", {
        issueNumber,
        stage,
      });

      // Update PipelineStateService
      if (pipelineStateService && stage !== "issue-pickup") {
        try {
          await pipelineStateService.completeStage(stage);
        } catch (error) {
          logger.warn("Failed to update pipeline state on stage complete", {
            stage,
            error,
          });
        }
      }

      treeProvider.updateStageStatus(stage, "complete");

      // ONLY auto-continue if extension initiated this run
      // Chat-initiated runs should NOT auto-continue (Issue #81)
      // Also skip issue-pickup as it's handled in onIssuePickedUp
      if (stage !== "issue-pickup") {
        if (activeExtensionExecutions.has(stage)) {
          // Extension-initiated: auto-continue is handled by runStageWithOutput.onComplete
          // Do NOT call autoContinueToNextStage here to avoid double-trigger
          logger.debug("Extension-initiated stage complete - skipping duplicate auto-continue", {
            stage,
            issueNumber,
          });
        } else {
          // Stage not in activeExtensionExecutions — either chat-initiated,
          // or extension-initiated but onComplete already cleared the tracking.
          // Either way, do NOT auto-continue here (onComplete handles it for extension runs).
          logger.debug("Context watcher stage complete - auto-continue handled elsewhere", {
            stage,
            issueNumber,
          });
        }
      }
    });

    // All pipelines now run in worktrees with isolated context files (#1831).
    // Suspend the main-repo context watcher to prevent stale context files
    // from corrupting the singleton state service and showing ghost entries
    // in the pipeline tree view (Issue #1540).
    contextWatcher.suspend();
    contextWatcher.cleanStaleContextFiles().catch((error) => {
      logger.warn("Failed to clean stale context files", { error });
    });

    context.subscriptions.push(contextWatcher);
  }

  // ── 14. RefreshTriggerService ─────────────────────────────────────────

  // Initialize RefreshTriggerService for CLI-triggered refresh (Issue #308)
  // Watches the checkout's .refresh-trigger (in .git/nightgauge-worktree/) to
  // auto-refresh tree views when CLI tools create/update issues
  if (nightgaugeRoot) {
    const refreshTriggerService = new RefreshTriggerService(nightgaugeRoot, logger);

    // Register all tree providers to refresh on trigger
    refreshTriggerService.registerTreeProvider(treeProvider);
    for (const [tabId, provider] of projectBoardProviders) {
      refreshTriggerService.registerTreeProvider(provider);
    }

    context.subscriptions.push(refreshTriggerService);
    logger.info("RefreshTriggerService initialized");
  }

  // ── Platform connection status bar item (Issue #1461) ────────────────

  const platformConfig = ConfigBridge.getInstance().getPlatform();
  const platformEnabled = platformConfig?.enabled ?? false;

  // IPC client for platform services — replaces direct HTTP calls (#2090)
  const ipcClient = IpcClient.getInstance();

  // #2513 — enabled features whose credential is missing (the extension ID
  // change orphaned every secret the old build stored) get ONE Action Center
  // card per activation. Not awaited: fail-open, off the activation path.
  void (async () => {
    let repo: string | undefined;
    try {
      const projCfg = await ipcClient.configGetProjectConfig();
      if (projCfg.owner && projCfg.defaultRepo) repo = `${projCfg.owner}/${projCfg.defaultRepo}`;
    } catch {
      // No project config — the audit logs and skips.
    }
    const secrets = SecretStorageService.getInstance();
    await auditMissingCredentials({
      config: ConfigBridge.getInstance().getEffectiveConfig()?.config as
        CredentialAuditConfig | undefined,
      probe: {
        getSecret: (key) => secrets?.getSecret(key) ?? Promise.resolve(undefined),
        getAccessToken: () =>
          TokenStorage.getInstance()?.retrieve("accessToken") ?? Promise.resolve(null),
        env: process.env,
      },
      repo,
      globalStoragePath: context.globalStorageUri?.fsPath,
      raise: (r, creds, legacy) =>
        ipcClient.attentionRaise(
          "missing-credentials",
          r,
          0,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          creds,
          legacy
        ),
      logger,
    });
  })();

  // Account commands are contributed in every window, including empty windows.
  // Their backing services must therefore exist independently of the
  // platform.enabled background-communication switch. Explicitly invoking
  // sign-in is a user-authorized platform action; platform.enabled continues
  // to gate telemetry, session restoration, heartbeats, and other automatic
  // communication below.
  const oauthDeviceFlowService = new OAuthDeviceFlowService(ipcClient, logger);
  const gitHubAuthService = new GitHubAuthService(ipcClient, logger);
  context.subscriptions.push(oauthDeviceFlowService, gitHubAuthService);
  container.register("gitHubAuthService", gitHubAuthService);
  // Re-check the platform as soon as the stored credential changes, so the
  // status leaves `signed_out` / `sign_in_refused` without waiting a full
  // interval (#4114). A license-key change re-checks from its own listener.
  // Subscribe to the credential itself, not one sign-in service: the device
  // flow, the GitHub exchange, sign-out and token refresh all write here.
  const credentialStore = TokenStorage.getInstance();
  if (offlineManager && credentialStore) {
    const recheck = offlineManager;
    context.subscriptions.push(
      credentialStore.onTokenChanged((e) => {
        if (e.key !== "accessToken" && e.key !== "all") return;
        // Wait for the daemon to hold the new token: Go bears it on the check.
        void ipcClient
          .platformCredentialSynced()
          .catch(() => undefined)
          .then(() => recheck.checkNow());
      })
    );
  }

  // Register pipeline services in container (Issue #2772)
  container.register("ipcClient", ipcClient);

  // Telemetry consent service is constructed early so the submission singleton
  // can read the consent gate from its first event (#3327).
  const telemetryConsentService = new TelemetryConsentService(context, logger);
  container.register("telemetryConsentService", telemetryConsentService);
  // Show the first-run modal on activation (per-workspace bookkeeping). No
  // session/tier dependency — the prompt is shown to every user regardless
  // of subscription state.
  void telemetryConsentService.maybeShowFirstRunPrompt();

  // Initialize TelemetryUploaderService — ships local JSONL history to the
  // platform's POST /v1/telemetry/pipeline-run endpoint (#3315). Only with the
  // cloud enabled: a signed-in session alone is no consent to upload, and
  // platform.enabled is the switch that says the product may talk to the
  // hosted service on its own (docs/TELEMETRY_PRIVACY.md).
  let telemetryUploaderService: TelemetryUploaderService | null = null;
  if (nightgaugeRoot && platformEnabled) {
    telemetryUploaderService = new TelemetryUploaderService(
      () => cachedLicenseKey ?? null,
      telemetryConsentService,
      getPlatformUrl,
      nightgaugeRoot,
      logger,
      // JWT fallback so device-flow / community accounts (no license key) can
      // still upload telemetry — platform ingest accepts either credential.
      () => TokenStorage.getInstance()?.retrieve("accessToken") ?? Promise.resolve(null),
      // All workspace repo roots (primary + target repos), so the
      // pipeline-run/trace stream scans cover interactive runs executed
      // against a non-primary target repo in a multi-repo workspace (#247).
      // Reuses the existing WorkspaceManager resolution mechanism rather than
      // inventing a new one — evaluated lazily so it reflects repos added
      // after this service is constructed (e.g. workspace config reload).
      () => workspaceManager?.getAllRepositories().map((repo) => repo.path) ?? []
    );
    telemetryUploaderService.initialize();
    container.register("telemetryUploaderService", telemetryUploaderService);

    // Continuous trace upload during active runs (#234 / ADR 014). Drive the
    // uploader's active-run cadence from the Go pipeline lifecycle IPC events —
    // the single source of truth. A per-issue active set pairs the FIRST
    // stage.start of a run with its terminal pipeline.complete/error, so
    // activeRunCount is exact (and correct under concurrent slots) and can
    // never be double-counted. NOTE: the Go history-writer's own
    // pipeline.complete handler (above) still nudges onPipelineCompleted() as a
    // redundant, idempotent flush — that path deliberately does NOT touch
    // activeRunCount, so there is no double-decrement.
    const uploader = telemetryUploaderService;
    // The set is keyed by slotKey(repo, issueNumber): two repositories'
    // issues with one number are two runs (#2412).
    const activeRuns = new ActiveRunSet();
    const uploaderLifecycleDisposers = [
      ipcClient.on("stage.start", (data: unknown) => {
        const { issueNumber, repo } = data as { issueNumber?: number; repo?: string };
        if (typeof issueNumber === "number" && activeRuns.start(issueNumber, repo)) {
          uploader.onRunStarted();
        } else {
          uploader.onRunProgress();
        }
      }),
      ipcClient.on("stage.complete", () => {
        uploader.onRunProgress();
      }),
      ipcClient.on("pipeline.complete", (data: unknown) => {
        const { issueNumber, repo } = data as { issueNumber?: number; repo?: string };
        if (typeof issueNumber === "number" && activeRuns.end(issueNumber, repo)) {
          uploader.onRunCompleted();
        }
      }),
      ipcClient.on("pipeline.error", (data: unknown) => {
        const { issueNumber, repo } = data as { issueNumber?: number; repo?: string };
        if (typeof issueNumber === "number" && activeRuns.end(issueNumber, repo)) {
          uploader.onRunCompleted();
        }
      }),
    ];
    for (const disposer of uploaderLifecycleDisposers) {
      context.subscriptions.push({ dispose: () => disposer.dispose() });
    }
  }

  // Real-time pipeline telemetry (stage_started/completed/error → live
  // Pipelines view) is emitted by the Go IPC layer when PipelineStateService
  // reports stage transitions, and the terminal pipeline_done is emitted by
  // HeadlessOrchestrator.firePipelineComplete. This reuses the Go binary's
  // proven AnalyticsService emitter + license, so the extension no longer
  // re-implements the platform event contract in TypeScript. (#3556)

  // Initialize AgentHeartbeatService — sends PUT /v1/agents/{id}/heartbeat every 30s (#3545).
  // start(agentId) is called by the registration service once agentId is available (#3544).
  const agentHeartbeatTokenStorage = TokenStorage.getInstance();
  // Forward-declared so heartbeat/registration (built here) can route their 401
  // recovery through the single TokenRefreshManager (assigned below). A lazy
  // delegator avoids reordering this large bootstrap while still funneling every
  // refresh through one single-use-token dedup guard (#3751).
  let tokenRefreshManager: TokenRefreshManager | null = null;
  const onDemandTokenRefresher: IOnDemandTokenRefresher = {
    forceRefresh: () => tokenRefreshManager?.forceRefresh() ?? Promise.resolve(null),
  };
  let agentHeartbeatService: AgentHeartbeatService | null = null;
  if (agentHeartbeatTokenStorage) {
    agentHeartbeatService = new AgentHeartbeatService(
      getPlatformUrl,
      agentHeartbeatTokenStorage,
      logger,
      onDemandTokenRefresher,
      // Adapter usage reporting (Issues #736, #738). The level is re-read on
      // every beat rather than captured here, so turning reporting off takes
      // effect on the next 30s tick instead of at the next window reload —
      // a privacy switch the operator has to restart to honour is not one
      // they can trust.
      //
      // The same AdapterUsageService instance the footer and the dashboard
      // panel read: what gets reported is exactly what the operator can
      // already see locally, never a separate derivation.
      async () => {
        // Consent is resolved by the service that owns it, not re-derived
        // here: TelemetryConsentService.isEnabled() folds in VSCode's own
        // telemetry kill switch and the nightgauge.telemetry.enabled setting.
        const level = getUsageReportingLevel(telemetryConsentService.isEnabled());
        if (level === "off" || adapterUsageService === null) {
          return null;
        }
        return buildUsageReport(await adapterUsageService.getSnapshot(), level);
      },
      // Execution profile (#1567): resolved by Go on every beat, so editing
      // ui.core.adapter, performance-mode.yaml or model_routing.default_effort
      // reaches the platform within one heartbeat, with no watcher or restart.
      async () => (await resolveExecutionProfile(ipcClient))?.profile ?? null
    );
    context.subscriptions.push(agentHeartbeatService);
  }

  // The workspace writes the platform refused an agent registration (#2372),
  // the window's own or the daemon's: the declared repositories stay
  // unlinked from the workspace, and every remote trigger for them is
  // refused, so the operator is told, once per distinct set.
  const refusedWorkspaceWritesNotice = new RefusedWorkspaceWritesNotice((message) => {
    logger.warn(message);
    void vscode.window.showWarningMessage(message);
  });

  let agentRegistrationService: AgentRegistrationService | null = null;
  if (agentHeartbeatTokenStorage) {
    agentRegistrationService = new AgentRegistrationService(
      getPlatformUrl,
      agentHeartbeatTokenStorage,
      logger,
      onDemandTokenRefresher,
      (refusals) => refusedWorkspaceWritesNotice.report(refusals)
    );
    context.subscriptions.push(agentRegistrationService);
  }

  // Initialize AgentCommandStreamService — SSE subscription to GET /v1/agents/{id}/commands (#3550).
  // start(agentId) is called by the registration service once agentId is available (#3544).
  const agentCommandStreamTokenStorage = TokenStorage.getInstance();
  let agentCommandStreamService: AgentCommandStreamService | null = null;
  // The platform's workspace throttle caps this window's dispatch (#2337). The
  // window reads its own workspace's throttle, by the manifest's slug, while
  // the platform session is authenticated (followSession, below): a `throttle`
  // command, a (re)connected stream and every session event read it again.
  // The applied throttle is kept per workspace and restored only once the
  // session is authenticated; signing out lifts it.
  // The chat panel (#1571): the team's hosted conversations, as the
  // signed-in account. Its team is the one that owns this window's workspace.
  context.subscriptions.push(
    registerOpenConversationCommand({
      getPlatformUrl,
      tokenRefresher: onDemandTokenRefresher,
      getWorkspaceSlug: () =>
        WorkspaceRegistrationPayloadBuilder.build(workspaceManager?.getWorkspaceConfig() ?? null)
          ?.slug ?? null,
      logger,
    })
  );
  let workspaceThrottleSync: WorkspaceThrottleSync | null = null;
  if (concurrentPipelineManager && agentCommandStreamTokenStorage) {
    workspaceThrottleSync = new WorkspaceThrottleSync(
      new PlatformWorkspaceThrottleReader(
        getPlatformUrl,
        agentCommandStreamTokenStorage,
        onDemandTokenRefresher
      ),
      new WorkspaceThrottleState(concurrentPipelineManager, context.workspaceState, logger),
      () =>
        WorkspaceRegistrationPayloadBuilder.build(workspaceManager?.getWorkspaceConfig() ?? null)
          ?.slug ?? null,
      logger,
      // The manifest names the workspace; read nothing before it is loaded.
      workspaceInitPromise ?? Promise.resolve()
    );
  }
  if (
    agentCommandStreamTokenStorage &&
    concurrentPipelineManager &&
    issueQueueService &&
    workspaceThrottleSync
  ) {
    const throttleSync = workspaceThrottleSync;
    const triggerCommandHandler = new TriggerCommandHandler(
      ipcClient,
      concurrentPipelineManager,
      issueQueueService,
      logger,
      workspaceManager ?? undefined
    );
    // One dispatcher consumes every command the platform delivers, and every
    // handler acknowledges what it consumes exactly once (#2334): the trigger
    // handler, the run-verb handler (cancel, approve, reject, pause, resume)
    // and the workspace throttle handler (#2337). AgentCommandStreamService
    // .start() passes it the agentId before the first command arrives.
    // A pause or resume from the platform shows in this window as the local
    // Pause/Resume Pipeline commands show it (#2334).
    const pipelineManager = concurrentPipelineManager;
    // The window lists the runs it holds in the remote-run ledger, so the
    // machine's other windows answer a verb only when no window holds the
    // run, with one refusal (#2357). The listing starts with what the window
    // holds now, the paused runs a reload ended included, and the queue is
    // read once: after a reload it can carry runs no queue change announces.
    if (remoteRunLedger) {
      context.subscriptions.push(
        pipelineManager.onHeldRemoteRunsChanged((runIds) => void remoteRunLedger.publish(runIds))
      );
      void remoteRunLedger.publish(pipelineManager.heldRemoteRunIds());
      void pipelineManager.syncQueuedRemoteRuns();
      context.subscriptions.push(
        ipcClient.onDidChangeStatus((connected) => {
          if (connected) void pipelineManager.syncQueuedRemoteRuns();
        })
      );
    }
    const runVerbCommandHandler = new RunVerbCommandHandler(
      concurrentPipelineManager,
      ipcClient,
      logger,
      workspaceManager ?? undefined,
      createRemotePauseUi(statusBar, (runId) => pipelineManager.remoteRunState(runId)),
      remoteRunLedger ? { ledger: remoteRunLedger } : undefined
    );
    const agentCommandDispatcher = new AgentCommandDispatcher(
      triggerCommandHandler,
      runVerbCommandHandler,
      new ThrottleCommandHandler(throttleSync, ipcClient, logger),
      ipcClient,
      logger
    );
    // The daemon declares this workspace's repos for its own agent too, so the
    // platform may place a trigger or verb on the daemon's agent; the daemon
    // relays it here, where pipelines run (#2335).
    context.subscriptions.push(subscribeToDaemonRelay(ipcClient, agentCommandDispatcher));
    // This window runs what the daemon relays, so the daemon may dispatch a
    // run a conversation turn starts (#1894).
    context.subscriptions.push(attachAsDaemonExecutor(ipcClient, logger));
    // A (re)connected stream reads the workspace throttle again: a change
    // another window acknowledged while this one was disconnected is not
    // replayed to it (#2337).
    agentCommandStreamService = new AgentCommandStreamService(
      getPlatformUrl,
      agentCommandStreamTokenStorage,
      context,
      logger,
      agentCommandDispatcher,
      () => void throttleSync.refresh()
    );
    context.subscriptions.push(agentCommandStreamService);
    // start(agentId) is invoked from extension.ts alongside the heartbeat once
    // registration yields an agentId; start() also calls
    // agentCommandDispatcher.setAgentId(agentId) so every ack names it (#3544).
  }

  if (platformEnabled) {
    // Initialize TelemetryService submission singleton (#1480, #3327).
    TelemetryService.initialize(ipcClient, configBridge, telemetryConsentService, logger);
  }

  // Initialize Token Refresh Manager (Issue #1466). Declared earlier so agent
  // heartbeat/registration can delegate their refresh to it (#3751).
  const tokenStorage = TokenStorage.getInstance();
  if (platformEnabled && tokenStorage && offlineManager) {
    tokenRefreshManager = new TokenRefreshManager(
      tokenStorage,
      ipcClient,
      offlineManager,
      () => oauthDeviceFlowService?.signOut() ?? Promise.resolve(),
      logger,
      () => resolvePlatformHostKey(ConfigBridge.getInstance().getPlatform()),
      configBridge
    );
    void tokenRefreshManager.start();
    context.subscriptions.push(tokenRefreshManager);
  }

  // Initialize Session Manager (Issue #1468)
  let sessionManager: SessionManager | null = null;
  if (
    platformEnabled &&
    tokenStorage &&
    tokenRefreshManager &&
    oauthDeviceFlowService &&
    gitHubAuthService
  ) {
    sessionManager = new SessionManager(
      tokenStorage,
      tokenRefreshManager,
      oauthDeviceFlowService,
      gitHubAuthService,
      logger,
      configBridge
    );
    // The workspace throttle is followed only while the session is
    // authenticated (#2337). Subscribed before restore() so the restored
    // session's event reaches it.
    if (workspaceThrottleSync) {
      context.subscriptions.push(workspaceThrottleSync.followSession(sessionManager));
    }
    void sessionManager.restore(); // fire-and-forget session restoration
    context.subscriptions.push(sessionManager);
  }

  // Initialize MachineFingerprint (Issue #1471)
  const machineFingerprint = platformEnabled ? MachineFingerprint.initialize() : null;

  // Initialize LicensePreflight (Issue #1470 — via IPC, #2090)
  let licensePreflight: LicensePreflight | null = null;
  if (platformEnabled && machineFingerprint) {
    licensePreflight = new LicensePreflight(
      ipcClient,
      machineFingerprint,
      () => cachedLicenseKey,
      () => ConfigBridge.getInstance().getPlatform()?.tier_override
    );
  }

  // Device-key resolution (#1883), constructed once the sidebar is wired.
  let deviceKeyService: DeviceKeyService | null = null;

  // Initialize TierGate (Issue #1472)
  // TierGate is stateless — no dependencies needed beyond instantiation.
  const tierGate = new TierGate();

  // Initialize PipelineBridge (Issue #1470)
  // Wires Go pipeline orchestration events (pipeline.runStage, pipeline.abort,
  // pipeline.validateLicense) to TypeScript services.
  // OutputWindow, statusBar, and treeProvider are passed so automated-mode
  // stage output is visible in the Output view (same as interactive mode).
  const pipelineBridge = new PipelineBridge(
    ipcClient,
    logger,
    pipelineStateService ?? null,
    licensePreflight,
    offlineManager,
    outputWindow,
    statusBar,
    treeProvider,
    // The only writer of live `rate_limit_event` readings (Issue #709) — the
    // same instance AdapterUsageService reads from above.
    claudeRateLimitStore
  );
  context.subscriptions.push(pipelineBridge);
  // Register pipeline services in container (Issue #2772)
  container.register("pipelineBridge", pipelineBridge);

  // Adapt OfflineManager → ConnectionStateEmitter for PlatformStatusBarItem
  const connectionStateEmitter = offlineManager
    ? (() => {
        const _onConnectionStateChanged = new vscode.EventEmitter<PlatformClientConnectionState>();
        const _onRateLimitRetry = new vscode.EventEmitter<{
          retryInSeconds: number;
          attempt: number;
        }>();
        const mapState = (s: OfflineConnectionState): PlatformClientConnectionState => {
          switch (s) {
            case "online":
              return "connected";
            case "offline":
              return "disconnected";
            case "degraded":
              return "degraded";
            case "signed_out":
            case "sign_in_refused":
              return s;
          }
        };
        offlineManager.onStateChanged((evt) => {
          _onConnectionStateChanged.fire(mapState(evt.current));
        });
        context.subscriptions.push(_onConnectionStateChanged, _onRateLimitRetry);
        return {
          getConnectionState: () => mapState(offlineManager.state),
          onConnectionStateChanged: _onConnectionStateChanged.event,
          onRateLimitRetry: _onRateLimitRetry.event,
        };
      })()
    : null;

  const platformStatusBarItem = new PlatformStatusBarItem(
    connectionStateEmitter,
    platformConfig,
    sessionManager,
    new TrialStateStore(context.globalState)
  );
  context.subscriptions.push(platformStatusBarItem);
  context.subscriptions.push(
    registerShowPlatformStatusCommand(platformStatusBarItem, licensePreflight)
  );
  // Machine-binding detail command (#4156) — surfaces machineBound/machineCount
  // from the same LicensePreflight result. Entry points: sidebar Subscription
  // section row and the command palette.
  context.subscriptions.push(registerShowMachineBindingCommand(licensePreflight));
  // Link This Machine (#1883): contributed in every window, so always
  // registered; it explains itself when cloud features or a session are off.
  context.subscriptions.push(registerLinkMachineCommand(() => deviceKeyService));
  // One-shot diagnostics snapshot into the main channel (#749): platform
  // connectivity, which credential kind is in use, Go binary path/version,
  // and the last transport error per platform surface.
  context.subscriptions.push(registerShowDiagnosticsCommand({ logger, platformStatusBarItem }));
  // The workspace writes the platform refused the daemon's agent registration
  // (#2372), shown through the same notice as the window's own.
  context.subscriptions.push(followRefusedWorkspaceWrites(ipcClient, refusedWorkspaceWritesNotice));

  // Pipeline-aware connectivity badge (Issue #3203). Shown only when a
  // pipeline stage is running and ConnectivityStateBus reports degraded or
  // offline. Click → quick pick for cancel-vs-wait.
  const pipelineConnectivityStatusItem = new PipelineConnectivityStatusItem();
  context.subscriptions.push(pipelineConnectivityStatusItem);

  // Doctor (ADR-025): `Nightgauge: Run Doctor` opens the Doctor panel, and
  // the status bar health item shows the verdict of the latest scan. Both read
  // one DoctorService, which speaks only the doctor.* IPC methods.
  const doctorService = new DoctorService(ipcClient, () =>
    resolveDoctorAdapters(getWorkspaceRoot() ?? undefined)
  );
  context.subscriptions.push(
    doctorService,
    registerRunDoctorCommand(doctorService, logger),
    new DoctorStatusBarItem(doctorService, { enabled: () => !!getWorkspaceRoot() })
  );

  // Initialize platform quota service for tier quota display (Issue #1479, #2091 IPC migration)
  let platformQuotaService: PlatformQuotaService | null = null;
  if (platformEnabled && ipcClient) {
    platformQuotaService = new PlatformQuotaService(ipcClient, notificationService);
    dashboard.registerPlatformQuotaService(platformQuotaService);
    context.subscriptions.push(platformQuotaService);
  }

  // Connect SessionManager to PipelineTreeProvider for tier tracking (Issue #1469)
  if (sessionManager) {
    treeProvider.setSessionManager(sessionManager);

    // Connect team member list for Team+ tier users (Issue #1482, #2091 IPC migration)
    if (ipcClient) {
      treeProvider.setTeamMembers(sessionManager, ipcClient);
    }

    // Connect subscription status display (#4156 — re-wires
    // SubscriptionSectionTreeItem into the actual sidebar tree provider).
    if (licensePreflight) {
      treeProvider.setLicensePreflight(sessionManager, licensePreflight);
    }

    // Resolve a license key after every sign-in and on restore (#1883): when
    // no explicit key resolves, request a device key, store it where the CLI
    // and daemon read it, and have the running daemon pick it up.
    if (secretService && machineFingerprint) {
      const fingerprint = machineFingerprint;
      const secrets = secretService;
      deviceKeyService = new DeviceKeyService({
        getIpc: () => IpcClient.getInstance(),
        session: sessionManager,
        secrets,
        secretKey: SECRET_KEYS.platformLicenseKey,
        bridge: vscodeLicenseKeychainBridge(),
        machine: () => ({
          machineId: fingerprint.getMachineId(),
          hostname: nodeOs.hostname(),
          platform: process.platform,
        }),
        globalState: context.globalState,
        logger,
        tokenRefresher: onDemandTokenRefresher,
        machinesUrl: buildAccountUrl,
        onKeyIssued: async (issued) => {
          cachedLicenseKey = issued.licenseKey;
          await treeProvider.refreshSubscription();
        },
      });
      context.subscriptions.push(deviceKeyService);
      const service = deviceKeyService;
      licensePreflight?.setRejectionListener((status, key) => {
        void service.onLicenseRejected(status, key);
      });
      // restore() ran above; its transition may already have fired. A pass
      // started here and the transition's pass share one in-flight request.
      void sessionManager.isAuthenticated().then((authed) => {
        if (authed) void service.ensure("session-restore");
      });
    }

    // Set VSCode context key for when-clause filtering (Issue #1472)
    sessionManager.onSessionChanged((event) => {
      const tier = event.data.userTier ?? "community";
      void vscode.commands.executeCommand("setContext", "nightgauge.userTier", tier);
    });

    // Set role context key for when-clause driven command visibility (#1483)
    sessionManager.onSessionChanged((event) => {
      const role = event.data.userRole ?? "owner"; // default to owner for non-team
      void vscode.commands.executeCommand("setContext", "nightgauge.userRole", role);
    });
  }

  // Set initial tier context key (Issue #1472)
  void vscode.commands.executeCommand("setContext", "nightgauge.userTier", "community");

  // Set initial role context key (#1483) — defaults to owner so non-team users have full access
  void vscode.commands.executeCommand("setContext", "nightgauge.userRole", "owner");

  // ── Cloud master switch (free-local product; cloud off by default) ────
  // `nightgauge.cloud.enabled` (default false) is the single reversible
  // switch that reveals the cloud/account command surface and the
  // subscription/team sidebar sections. Mirror it into the
  // `nightgauge.cloudEnabled` context key for when-clause driven
  // command-palette visibility, and refresh both the key and the tree
  // provider whenever the setting changes so flipping it takes effect live.
  const applyCloudEnabled = (): void => {
    // VSCode-only extension setting (not a 6-tier config.yaml value), so read
    // the `nightgauge.cloud` section directly — see the config regression
    // guard's ALLOWED_CONFIG_SECTIONS.
    const cloudEnabled = vscode.workspace
      .getConfiguration("nightgauge.cloud")
      .get<boolean>("enabled", false);
    void vscode.commands.executeCommand("setContext", "nightgauge.cloudEnabled", cloudEnabled);
    treeProvider.setCloudEnabled(cloudEnabled);
  };
  applyCloudEnabled();
  context.subscriptions.push(
    vscode.workspace.onDidChangeConfiguration((e) => {
      if (e.affectsConfiguration("nightgauge.cloud.enabled")) {
        applyCloudEnabled();
      }
    })
  );

  // Connect TierGate to PipelineTreeProvider for lock icon rendering (Issue #1472)
  treeProvider.setTierGate(tierGate);

  // TelemetryService submission instance — consent UX moved to
  // TelemetryConsentService (#3327). The submission singleton is initialized
  // earlier in this function (when platformEnabled). The consent service is
  // also exposed via the DI container for command registration.
  const telemetryService = TelemetryService.getInstance();
  if (telemetryService) {
    container.register("telemetryService", telemetryService);
  }

  logger.info("Platform status bar item initialized", {
    enabled: platformEnabled,
    apiUrl: platformConfig?.api_url,
  });

  // ── Repository Settings Service (Issue #2720) ─────────────────────────
  // Detects and warns when allow_auto_merge is enabled on the active repo.
  // Runs async on startup — never blocks extension activation.

  let repositorySettingsService: RepositorySettingsService | null = null;
  if (workspaceRootForNightgauge) {
    repositorySettingsService = new RepositorySettingsService(logger, workspaceRootForNightgauge);
    container.register("repositorySettingsService", repositorySettingsService);

    // Subscribe to auto-merge detection events and show a warning notification
    repositorySettingsService.onAutoMergeDetected(({ owner, repo }) => {
      void vscode.window
        .showWarningMessage(
          `Auto-merge is enabled on ${owner}/${repo}. ` +
            "This bypasses the pipeline's pr-merge stage and recovery mechanisms.",
          "Disable Auto-Merge",
          "Learn More"
        )
        .then((choice) => {
          if (choice === "Disable Auto-Merge") {
            void vscode.commands.executeCommand("nightgauge.fixAutoMergeSetting");
          } else if (choice === "Learn More") {
            void vscode.env.openExternal(
              vscode.Uri.parse(
                "https://github.com/nightgauge/nightgauge/blob/main/docs/GIT_WORKFLOW.md#auto-merge-and-pipeline-control"
              )
            );
          }
        });
    });

    // Run detection in background — fail-safe, never blocks activation
    const detectOwnerRepo = (): { owner: string; repo: string } | null => {
      try {
        const { execSync: exec } = require("child_process") as typeof import("child_process");
        const remoteUrl = exec("git remote get-url origin", {
          cwd: workspaceRootForNightgauge,
          encoding: "utf8",
          stdio: ["pipe", "pipe", "pipe"],
        }).trim();
        const match =
          remoteUrl.match(/github\.com[:/]([^/]+)\/([^/.]+)/) ??
          remoteUrl.match(/github\.com\/([^/]+)\/([^/.]+)/);
        return match ? { owner: match[1], repo: match[2] } : null;
      } catch {
        return null;
      }
    };

    void (async () => {
      const repoInfo = detectOwnerRepo();
      if (repoInfo) {
        await repositorySettingsService!.detectAutoMerge(repoInfo.owner, repoInfo.repo);
      }
    })();
  }

  // ── Prompt Template Service (Issue #9) ────────────────────────────────

  const promptTemplateService = new PromptTemplateService(context.extensionPath);
  // Initialize in background — templates are optional; no await to avoid blocking activation
  promptTemplateService.initialize().catch((err: unknown) => {
    logger.warn("PromptTemplateService: failed to load templates", {
      error: err instanceof Error ? err.message : String(err),
    });
  });

  // ── Return all services ───────────────────────────────────────────────

  return {
    container,
    logger,
    statusBar,
    headlessOrchestrator,
    treeProvider,
    projectBoardProviders,
    projectBoardService,
    contextViewer,
    dashboard,
    outputWindow,
    pluginSetupService,
    codexSetupService,
    grokSetupService,
    openCodeSetupService,
    notificationService,
    pipelineStateService,
    issueQueueService,
    completedIssuesService,
    workspaceManager,
    repositoriesTreeProvider,
    sequentialRepoConfigService,
    enabledReposConfigService,
    runtimeStateStore: runtimeStateStoreInstance,
    concurrentPipelineManager,
    queryService,
    savedQueriesService,
    queryResultsProvider,
    slotOutputManager,
    brownfieldDashboard,
    knowledgeValueDashboard,
    usageLimitsService,
    platformQuotaService,
    discordService,
    notifier,
    telemetryStore,
    telemetryService,
    telemetryConsentService,
    telemetryUploaderService,
    agentHeartbeatService,
    agentCommandStreamService,
    agentRegistrationService,
    workspaceThrottleSync,
    offlineManager,
    tokenStorage: TokenStorage.getInstance(),
    oauthDeviceFlowService,
    gitHubAuthService,
    tokenRefreshManager,
    sessionManager,
    machineFingerprint,
    tierGate,
    licensePreflight,
    nightgaugeRoot,
    projectBoardViews,
    treeView,
    platformStatusBarItem,
    promptTemplateService,
    automationService,
    repositorySettingsService,
    attentionTreeProvider,
    attentionTreeView,
    attentionSweepService,
  };
}
