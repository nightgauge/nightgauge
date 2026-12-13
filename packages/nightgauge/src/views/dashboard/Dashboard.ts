/**
 * Dashboard - WebView panel manager for the pipeline dashboard
 *
 * Displays pipeline metrics, token usage charts, tool call logs, and history.
 * Subscribes to PipelineStateService events for real-time updates during pipeline execution.
 *
 * @see docs/ARCHITECTURE.md for WebView patterns
 */

import * as vscode from "vscode";
import * as path from "node:path";
import { DashboardState, type ToolCallEntry, type HistoricalRunIdentity } from "./DashboardState";
import {
  getDashboardHtml,
  getPipelineProgressSectionHtml,
  getSummaryCardsSectionHtml,
  getPipelineSlotsSectionHtml,
  getAnalyticsSectionContentHtml,
  getToolCallsHtml,
  VALID_TABS,
  type FirewallDashboardData,
  type AdapterStatusData,
  type UsageLimitsData,
  type PlatformQuotaData,
  type PTCMetricsDisplayData,
} from "./DashboardHtml";
import { getProjectBoardWidgetHtml } from "./tabs/EpicsTabHtml";
import { getHealthWidgetHtml } from "./HealthWidgetHtml";
import {
  getCostEstimateWidgetHtml,
  getModelRoutingWidgetHtml,
  getPlatformQuotaSectionHtml,
} from "./tabs/CostTabHtml";
import { getDiscoveryTabHtml } from "./tabs/DiscoveryTabHtml";
import { PipelineSlotsTracker } from "./PipelineSlotsTracker";
import { hasGeminiApiKey } from "../../services/geminiApiKey";
import type {
  PipelineSlotsViewData,
  SlotCardData,
  SlotStageStatus,
  QueuedCardData,
} from "./SlotCardTypes";
import { slotCardStatus } from "./SlotCardTypes";
import { toQueuedCardData } from "./queuedCardData";
import type { QueueState, ActiveSlot } from "../../types/queue";
import type { UsageLimitsService } from "../../services/UsageLimitsService";
import type { AdapterUsageService } from "../../services/usage/AdapterUsageService";
import type { UsageSnapshot } from "../../services/usage/types";
import { buildUsagePanelState, type UsagePanelState } from "./usagePanel";
import type { PlatformQuotaService } from "../../services/PlatformQuotaService";
import { getLimitsSettings } from "../../config/limitsSettings";
import type { HealthWidgetData } from "./HealthWidgetTypes";
import type { HealthCheckReport } from "../../types/pipelineHealth";
import { HealthWidgetService } from "./HealthWidget";
import { PipelineStateService, type PipelineState } from "../../services/PipelineStateService";
import type { BacktrackRecord, ModelEscalationRecord } from "../../schemas/pipelineState";
import { WorkspaceManager } from "../../services/WorkspaceManager";
import { SanitizationLogService } from "../../services/SanitizationLogService";
import type { FirewallMode } from "./tabs/FirewallTabHtml";
import type {
  SanitizationEventType,
  SanitizationCategory,
  TimeRangeFilter,
  TimeSeriesGranularity,
} from "./FirewallTypes";
import { ProjectBoardService } from "../../services/ProjectBoardService";
import type { IWorkItemProvider } from "../../services/types/WorkItemProvider";
import { PIPELINE_STAGE_ORDER, type PipelineStage } from "@nightgauge/sdk";
import { ProjectIterationService } from "../../services/ProjectIterationService";
import { IssueQueueService } from "../../services/IssueQueueService";
import { CompletedIssuesService } from "../../services/CompletedIssuesService";
import { RecommendationApplier } from "../../services/RecommendationApplier";
import type { ProjectBoardData, StatusCounts } from "./ProjectBoardTypes";
import { Logger } from "../../utils/logger";
import { getCoreSettings } from "../../config/coreSettings";
import type { Container } from "../../bootstrap/Container";
import type { TelemetryStore } from "../../services/TelemetryStore";
import { ExecutionHistoryReader } from "../../utils/executionHistoryReader";
import { getPerformanceMode } from "../../utils/nightgaugeConfig";
import { slotKey } from "../../utils/epicRef";
import { PERFORMANCE_MODES, type PerformanceMode as ModeProfile } from "../../utils/modeProfiles";
import {
  getCalibratedStallData,
  checkCostCapTightness,
  getCostCapWarningMultiplier,
  DEFAULT_STAGE_COST_CAPS,
  getStageCostCapUsd,
  getStageCostWarnMultiplier,
  getRunwayCeilingUsd,
} from "../../utils/resolvers/monitoringResolver";
import type { CostCapWarningRow } from "./tabs/CostTabHtml";
import {
  exportAsJson,
  exportAsCsvRuns,
  exportAsCsvStages,
  escapeCsvField,
  type ExportFormat,
} from "../../utils/telemetryExporter";
import { getBranchDisplayText } from "./DashboardComponents";
import { AuditLogService, getDefaultAuditFilters } from "../../services/AuditLogService";
import { resolvePlatformBaseUrl } from "../../config/schema";
import { ConfigBridge } from "../../services/ConfigBridge";
import { LocalAuditFallbackService } from "../../services/LocalAuditFallbackService";
import type { AuditLogData, AuditFilterState } from "./DashboardState";
import { EventStreamService } from "../../services/EventStreamService";
import { TokenStorage } from "../../platform/TokenStorage";
import {
  DiscoveryActivityService,
  type DiscoveryActivityData,
} from "../../services/DiscoveryActivityService";
import { PlatformCostService, type CostDateRange } from "../../services/PlatformCostService";
import { PlatformAnalyticsHealthService } from "../../services/PlatformAnalyticsHealthService";
import { PlatformRunsService } from "../../services/PlatformRunsService";
import { PlatformTrendsService } from "../../services/PlatformTrendsService";
import { PlatformComplianceService } from "../../services/PlatformComplianceService";
import type {
  RunsListData,
  RunsPaginationInfo,
  TrendsData,
  TrendsDateRange,
  ComplianceData,
  RetentionIntegrityData,
  AnalyticsHealthData,
  PlatformCostTabData,
  DependabotTabState,
} from "./DashboardState";
import { getDefaultRunsPagination } from "./DashboardState";
import { classifyPlatformError, type PlatformFailure } from "../../services/platformResult";
import { isDemoMode } from "../../services/DemoModeController";
import { DASHBOARD_EXECUTABLE_COMMANDS, checkDashboardMessage } from "./dashboardMessageGuard";

/**
 * Message from WebView to extension. Every message is validated by
 * `checkDashboardMessage` (dashboardMessageGuard.ts) before it is handled.
 */
export type WebViewMessage =
  | { type: "refresh" }
  | { type: "export"; format: "json" | "csv"; target: "current" | HistoricalRunTarget }
  | ({ type: "selectRun"; issueNumber: number } & HistoricalRunIdentity)
  | { type: "setScope"; scope: "session" | "all" }
  | {
      type: "firewallFilter";
      filter: "eventType" | "category" | "timeRange" | "search";
      value: SanitizationEventType[] | SanitizationCategory[] | TimeRangeFilter | string;
    }
  | { type: "firewallResetFilters" }
  | { type: "refreshProjectBoard" }
  | { type: "healthToggle"; collapsed: boolean }
  | { type: "healthTrendRange"; range: string }
  | {
      type: "applyRecommendation";
      category: string;
      configPath: string;
      value: unknown;
    }
  | { type: "revertRecommendation"; category: string }
  | { type: "scrollPosition"; scrollY: number }
  | { type: "loadMoreHistory" }
  | {
      type: "exportAnalytics";
      format: ExportFormat;
      dateRange: "last7" | "last30" | "all";
    }
  | { type: "executeCommand"; command: string }
  | ({ type: "loadRunDetails"; issueNumber: number } & HistoricalRunIdentity)
  | { type: "resetUsageCounter" }
  | { type: "selectTab"; tab: string }
  | { type: "auditFilter"; filters: AuditFilterState }
  | { type: "auditPageChange"; page: number }
  | { type: "auditExportCsv"; filters: AuditFilterState }
  | { type: "openSlotOutput"; slotIndex: number }
  | { type: "auditRefresh" }
  | { type: "auditRetry" }
  | { type: "auditResetFilters" }
  | { type: "discoveryRefresh" }
  | { type: "costDateRangeChange"; range: CostDateRange }
  | { type: "healthRefresh" }
  | {
      type: "setModeFilter";
      mode: "efficiency" | "elevated" | "maximum" | "frontier" | "all";
    }
  | { type: "runsPageChange"; page: number }
  | { type: "runsExportCsv" }
  | { type: "runsRefresh" }
  | { type: "trendsDateRangeChange"; range: TrendsDateRange }
  | { type: "trendsRefresh" }
  | {
      type: "complianceGenerateReport";
      reportType: string;
      startDate: string;
      endDate: string;
      format: string;
    }
  | { type: "complianceDownloadReport"; reportId: string }
  | { type: "complianceRefresh" }
  | { type: "retentionRefresh" }
  | { type: "retentionUpdate"; retentionDays: number }
  | { type: "retentionVerifyIntegrity"; windowDays: number }
  | { type: "mergeDependabotPR"; prNodeId: string; owner: string; repo: string }
  | { type: "dependabotRefresh" }
  | { type: "openInBrowser"; tab?: string }
  | { type: "signInWithPlatform" };

type HistoricalRunTarget = HistoricalRunIdentity & { issueNumber: number };

type PlatformTabKey = "cost" | "health" | "runs" | "trends" | "compliance";

/**
 * How long a render deferred by the load gate waits for the document of the
 * last html assignment to report in before it is performed anyway (#3984).
 *
 * The gate defers every render while a document is loading, so without a
 * bound a document that never posts would hold the dashboard's data back
 * forever. The bound forces at most one render per panel until a document
 * loads; it never reintroduces a reassignment loop.
 */
export const WEBVIEW_LOAD_GATE_TIMEOUT_MS = 5_000;

/** Trigger that replays a full render the load gate held back (#3984). */
const LOAD_REPLAY_FULL_TRIGGER = "load:deferredRender";
/** Trigger that replays an incremental update the load gate held back (#3984). */
const LOAD_REPLAY_INCREMENTAL_TRIGGER = "load:deferredIncremental";

/**
 * Dashboard class manages the WebView panel for pipeline metrics
 *
 * @example
 * ```typescript
 * const dashboard = new Dashboard(context.extensionUri, context.workspaceState);
 *
 * // Show the dashboard
 * dashboard.show();
 *
 * // Dashboard automatically subscribes to PipelineStateService events
 * // and updates in real-time during pipeline execution
 * ```
 */
/** History-derived analytics inputs memoized by Dashboard (#4001). */
interface AnalyticsInputs {
  perModeRollup: import("./CostSummaryCalculator").PerModeCostRollup | null;
  budgetVsActual: import("./CostSummaryCalculator").BudgetVsActualStageStat[];
}

export class Dashboard implements vscode.Disposable {
  /** Delay after run completion before loading tool calls from JSONL (Issue #2578).
   *  Gives the Go scheduler's authoritative history write time to flush before
   *  the JSONL read fires (#141 — the dashboard no longer writes its own copy). */
  private static readonly TOOL_CALL_PRELOAD_DELAY_MS = 500;

  private panel: vscode.WebviewPanel | undefined;
  /**
   * Service-lifetime subscriptions. Released only when the extension itself
   * shuts down — the next `show()` depends on every one of them.
   */
  private disposables: vscode.Disposable[] = [];
  /**
   * Panel-lifetime subscriptions: everything bound to the webview that is
   * created fresh by each `show()` and is dead the moment the tab closes.
   *
   * Two collections rather than one ordered collection (#809). These used to
   * share `disposables`, so closing the tab ran the SERVICE teardown --
   * disposing the diagnostic logger's OutputChannel, the recommendation
   * applier and the NightgaugeYaml service. Dashboard is a singleton captured by
   * the `nightgauge.showDashboard` closure, so the next invocation called
   * `show()` on a gutted object and VS Code reported
   * "Channel has been closed"; only an extension host restart recovered.
   */
  private panelDisposables: vscode.Disposable[] = [];
  private state: DashboardState;
  private currentScope: "session" | "all" = "all";
  /** Active mode filter for cost / stall / mismatch views (Issue #3218). */
  private currentModeFilter: ModeProfile | "all" = "all";
  private pipelineStateService: PipelineStateService | null = null;
  private workspaceManager: WorkspaceManager | null = null;
  private sanitizationLogService: SanitizationLogService | null = null;
  /**
   * Resolved `sanitization.mode` as reported by the Go config authority via
   * `config.getProjectConfig`. `null` until the first read completes or when
   * the read fails; the badge renders that as "Unknown", never as "warn" (#986).
   */
  private firewallMode: FirewallMode = null;
  private workspaceRoot: string | undefined;
  /** Bumped on every config change; keys the memoized cost-cap rows (#4001). */
  private configGeneration = 0;
  /**
   * Memoized analytics inputs (#4001). Every token-usage and tool-call event
   * posts an incremental update; these derive only from history, so they are
   * keyed on the history version.
   */
  private analyticsMemo: (AnalyticsInputs & { historyVersion: number }) | null = null;
  /** Cost-cap rows read the config once per stage to build: cached separately (#4001). */
  private costCapMemo: {
    historyVersion: number;
    configGeneration: number;
    workspaceRoot: string | undefined;
    rows: CostCapWarningRow[];
  } | null = null;
  /** Per-section memo for the change-tracked widgets: rebuilt only when an input changes (#4001). */
  private readonly sectionMemo = new Map<string, { inputs: readonly unknown[]; html: string }>();
  /** Project board service for fetching status counts (Issue #134) */
  private projectBoardService: IWorkItemProvider | null = null;
  /** Project iteration service for sprint info (Issue #134) */
  private projectIterationService: ProjectIterationService | null = null;
  /** Cached health widget data (Issue #655) */
  private healthWidgetData: HealthWidgetData | null = null;
  /** User-selected health trend range */
  private healthTrendRange: import("./HealthWidgetTypes").TrendRange | undefined;
  /** Cached model routing metrics (Issue #734) */
  private modelRoutingMetrics: import("./DashboardState").ModelRoutingMetrics | null = null;
  /** Cached cost summary (Issue #945) */
  private costSummary: import("./CostSummaryCalculator").CostSummary | null = null;
  /** Cached cost history (Issue #945) */
  private costHistory: import("./CostSummaryCalculator").CostHistoryEntry[] = [];
  /** Cached pre-run cost estimate (Issue #948) */
  private costEstimate: import("@nightgauge/sdk").PipelineCostEstimate | null = null;
  /** Recommendation applier for config patches (Issue #787) */
  private recommendationApplier: RecommendationApplier | null = null;
  /** Cached health check report from Run Pipeline Health command (Issue #1104) */
  private healthCheckReport: HealthCheckReport | null = null;
  /** Optional usage limits service for budget tracking section (Issue #1333) */
  private usageLimitsService: UsageLimitsService | null = null;
  /**
   * The adapter usage service backing the usage & quota panel (Issue #661),
   * and the last snapshot it produced. The snapshot is cached rather than
   * re-read at render time so the panel renders exactly the object the change
   * event delivered — the same one the status-bar meter drew.
   */
  private adapterUsageService: AdapterUsageService | null = null;
  private adapterUsageSnapshot: UsageSnapshot | null = null;
  /** Optional platform quota service for tier quota display (Issue #1479) */
  private platformQuotaService: PlatformQuotaService | null = null;
  private auditLogService: AuditLogService | null = null;
  private auditLogData: AuditLogData | null = null;
  private auditFilters: AuditFilterState = getDefaultAuditFilters();
  /** SSE consumer for real-time audit events (Issue #3321) */
  private eventStreamService: EventStreamService | null = null;
  /** Discovery activity service for autonomous self-improvement dashboard (Issue #2434) */
  private discoveryActivityService: DiscoveryActivityService | null = null;
  private discoveryActivityData: DiscoveryActivityData | null = null;
  /** Platform cost analytics service and cached data (Issue #3317) */
  private platformCostService: PlatformCostService | null = null;
  private platformCostData: PlatformCostTabData | null = null;
  private costDateRange: CostDateRange = "7d";
  /** Platform analytics health service and cached data (Issue #3318) */
  private platformAnalyticsHealthService: PlatformAnalyticsHealthService | null = null;
  private healthAnalyticsData: AnalyticsHealthData | null = null;
  private healthAnalyticsFetchedAt: Date | null = null;
  /** Platform runs service and cached data (Issue #3319) */
  private platformRunsService: PlatformRunsService | null = null;
  private runsData: RunsListData | null = null;
  private runsPagination: RunsPaginationInfo = getDefaultRunsPagination();
  /** Platform trends service and cached data (Issue #3320) */
  private platformTrendsService: PlatformTrendsService | null = null;
  private trendsData: TrendsData | null = null;
  private trendsDateRange: TrendsDateRange = "30d";
  /** Platform compliance service and cached data (Issue #3322) */
  private platformComplianceService: PlatformComplianceService | null = null;
  private complianceData: ComplianceData | null = null;
  private compliancePollingTimer: ReturnType<typeof setTimeout> | undefined;
  private _epicRefreshTimer: ReturnType<typeof setTimeout> | null = null;
  /** Audit Retention & Integrity panel data (Issue #3323) */
  private retentionIntegrityData: RetentionIntegrityData | null = null;
  /** Dependabot PR service and cached data (Issue #3116) */
  private dependabotService:
    import("../../services/DependabotPRService").DependabotPRService | null = null;
  // `undefined` is the loading sentinel getDependabotTabHtml already honours;
  // `null` means fetched-and-empty. The field was typed `| null` only, so the
  // state could not express the loading render the tab already supported (#775).
  private dependabotData: DependabotTabState | null | undefined = null;
  /** User-selected historical run issue number for Analytics tab (Issue #2580) */
  private selectedRunIssueNumber: number | null = null;
  /** Platform runId (UUID) for the selected run — used to filter SSE pipeline events (#3714) */
  private selectedRunId: string | null = null;
  /** Persisted start time fallback for history records without a runId. */
  private selectedRunStartedAt: string | null = null;

  /** Identity for the selected history run; undefined when neither discriminator is known. */
  private selectedRunIdentity(): HistoricalRunIdentity | undefined {
    if (this.selectedRunId) {
      return { runId: this.selectedRunId, startedAt: this.selectedRunStartedAt ?? undefined };
    }
    if (this.selectedRunStartedAt) {
      return { startedAt: this.selectedRunStartedAt };
    }
    return undefined;
  }
  /** Debounce timer for updatePanel to coalesce rapid-fire calls */
  private updatePanelTimer: ReturnType<typeof setTimeout> | undefined;
  /** Periodic tick that refreshes the Overview Pipeline Slots cards (elapsed time) */
  private slotsTicker: ReturnType<typeof setInterval> | undefined;
  /** Per-issue runtime tracker driving the Pipeline Slots cards */
  private slotsTracker: PipelineSlotsTracker | null = null;
  /** Latest queue snapshot (queued items + status) */
  private latestQueueState: QueueState | null = null;
  /** Live active pipeline slots from ConcurrentPipelineManager.onSlotsChanged */
  private latestActiveSlots: ActiveSlot[] = [];
  /** Cached max-concurrent value from Go (refreshed on queue/state events) */
  private maxConcurrent: number = 1;
  /** Reference to the IssueQueueService set via setQueueService */
  private queueServiceRef: IssueQueueService | null = null;
  /** Guard to prevent overlapping project board refreshes (Issue #1233) */
  private boardRefreshInProgress = false;
  /**
   * The last board refresh found the project config unresolved, so the board
   * is unknown rather than empty; read it again once the config resolves
   * (#2287).
   */
  private boardAwaitingConfig = false;
  /** The current board service's config-resolved listener. */
  private boardConfigSubscription: vscode.Disposable | null = null;
  /** Guard to prevent overlapping metrics refreshes from concurrent event sources */
  private metricsRefreshInProgress = false;
  /** Guard to prevent duplicate health snapshots for the same pipeline run */
  /**
   * Runs already snapshotted, as `repoRoot|issue|runId` (#1231). Replaces a
   * `lastSnapshotIssueNumber` scalar that only caught an immediate repeat on
   * one of the two entry points.
   */
  private readonly recordedSnapshotKeys = new Set<string>();

  /** Bound on {@link recordedSnapshotKeys} so a long session cannot grow it without limit. */
  private static readonly MAX_SNAPSHOT_KEYS = 500;
  /** Guard: prevent duplicate execution history writes for the same issue */

  /** DI container — used to resolve ProjectBoardService instead of creating a new instance (Issue #2771) */
  private readonly container: Container | undefined;

  /**
   * Set once by the extension-lifetime {@link dispose}. Distinct from
   * `!this.panel`, which is also true whenever the user just closed the tab
   * and the dashboard is still perfectly alive — this flag means the logger's
   * OutputChannel (and everything else `dispose()` tears down) is gone, so
   * async work still in flight from before disposal must stop touching state
   * and must not log through the dead channel (#986).
   */
  private disposed = false;

  // --- Diagnostic logging and render guard (Issue #780) ---
  /** Diagnostic logger for render cycle and event tracing */
  private logger = new Logger("Nightgauge Dashboard");
  /** Monotonic render counter for correlating log entries */
  private renderCounter = 0;
  /** Render-in-progress flag to prevent overlapping renders */
  private renderInProgress = false;
  /** Tracks the trigger source for the current debounced updatePanel call */
  private lastUpdateTrigger = "init";
  /** Debounce interval in ms — increased from 50ms to 150ms to absorb event bursts (Issue #780) */
  private static readonly DEBOUNCE_MS = 150;

  /**
   * Triggers that use incremental DOM updates via postMessage instead of full HTML re-render.
   * These are pipeline execution events where preserving scroll position is critical (Issue #923).
   * All other triggers use full re-render (safe default for unknown triggers).
   *
   * Every run event is here (#3984). A run fires phase and slot events faster
   * than a busy host loads a document, and each full render reassigns
   * `webview.html`, replacing the document still loading: in #3975 a panel
   * took 53 assignments and never loaded one. The data these events change is
   * drawn by the incremental sections, including the project board.
   *
   * So is every background-data refresh `createPanel()` starts (#3984). Each
   * one that resolved after the first render was a full render too, and so a
   * second assignment for one panel open. Their widgets are incremental
   * sections; one that resolves inside the `show:initial` debounce is drawn
   * by that full render, which `pendingFullRender` keeps.
   */
  private static readonly INCREMENTAL_TRIGGERS = new Set([
    "onStateChanged",
    "onStageStart",
    "onStageComplete",
    "onStageComplete+projectBoard",
    "onStageError",
    "onPhaseStart",
    "onPhaseComplete",
    "slot:onStateChanged",
    "slot:onStageStart",
    "slot:onStageComplete",
    "slot:onStageComplete+projectBoard",
    "slot:onStageError",
    "slot:onPhaseStart",
    "slot:onPhaseComplete",
    LOAD_REPLAY_INCREMENTAL_TRIGGER,
    "onTokenUsageUpdated",
    "slot:onTokenUsageUpdated",
    "recordToolCall",
    "startRun",
    "failRun",
    "cancelRun",
    "onCompletedIssuesChanged",
    "onQueueChanged",
    "onBacktrackTriggered",
    "onBacktrackBlocked",
    "onModelEscalated",
    "show:projectBoard",
    "show:healthWidget",
    "show:modelRouting",
    "show:costSummary",
    "show:costEstimate",
    "show:discoveryActivity",
    "show:platformQuota",
  ]);

  /** Saved scroll Y for full re-render scroll restoration (Issue #923) */
  private savedScrollY: number | undefined;
  /** Active tab for tabbed navigation (Issue #1539) */
  private activeTab: string = "overview";
  /**
   * Whether the current webview document has posted anything since the last
   * `webview.html` assignment (#3025). A full re-render replaces the document,
   * and a message VS Code accepted for the old one (`postMessage` resolves
   * true) is gone with it. Every document posts `selectTab` as it loads, so
   * the first inbound message proves a live document.
   */
  private webviewLoaded = false;
  /**
   * `activateTab` posts held back while no document was loaded (#3025). Each
   * distinct tab is posted once on load, in the order it was last selected,
   * so each step that chose a different tab gets its own post→`selectTab`
   * reply and the last one leaves the tab the host chose. A tab selected again
   * moves to the end, which bounds the queue by the number of tabs.
   */
  private pendingActivateTabs: string[] = [];
  /** html assignments made to the current panel; the load gate reads it (#3984). */
  private htmlAssignmentsThisPanel = 0;
  /**
   * A full render is owed by the pending debounce timer (#3984). An
   * incremental trigger inside the debounce window must not downgrade it.
   */
  private pendingFullRender = false;
  /**
   * Whether the last assigned document was built with a current run. The full
   * render draws the run-only containers (progress, cost estimate) only when a
   * run exists, and the webview drops posts to a missing element, so a run that
   * appears or disappears after the render needs a full render (#3984).
   */
  private renderedWithRun: boolean | undefined;
  /** A full render was held back while a document loaded; replayed on load (#3984). */
  private renderDeferredUntilLoad = false;
  /** An incremental update was held back while a document loaded (#3984). */
  private incrementalDeferredUntilLoad = false;
  /**
   * Bounds the load gate: fires {@link WEBVIEW_LOAD_GATE_TIMEOUT_MS} after an
   * unanswered html assignment while the panel is visible (#3984).
   */
  private loadGateTimer: ReturnType<typeof setTimeout> | undefined;
  /** The gate timeout already forced a render since this panel last loaded (#3984). */
  private loadGateForcedRender = false;
  /**
   * Markup the current document shows for each change-tracked section, so an
   * incremental update posts a section only when it changed (#3984). Most
   * incremental triggers (token usage, tool calls) leave these widgets as they
   * were. Seeded by each full render with what its document draws.
   */
  private sectionHtmlShown = new Map<string, string>();
  /** Number of history items currently displayed — incremented by "Load More" (Issue #983) */
  private historyDisplayCount: number = 20;
  /**
   * One platform read per tab at a time. Besides preventing stale responses
   * from racing, this bounds refresh messages from the webview: a duplicate
   * cannot force another full loading render or another IPC call while the
   * owning request is unsettled.
   */
  private readonly platformRefreshesInFlight = new Set<PlatformTabKey>();
  /** Latest user action received while a tab refresh is active, bounded to one per tab. */
  private readonly pendingPlatformRefreshMessages = new Map<PlatformTabKey, WebViewMessage>();

  constructor(
    private readonly extensionUri: vscode.Uri,
    workspaceState: vscode.Memento,
    workspaceRoot?: string,
    telemetryStore?: TelemetryStore,
    container?: Container
  ) {
    this.container = container;
    this.state = new DashboardState(workspaceState, workspaceRoot, telemetryStore);
    this.workspaceRoot = workspaceRoot;
    this.historyDisplayCount = this.state.getHistoryPageSize();

    // Cost-cap rows read the config tiers: recompute them after any change (#4001).
    this.disposables.push(
      ConfigBridge.getInstance().onConfigChanged(() => {
        this.configGeneration++;
      })
    );

    // The slots tracker listens directly to IPC; it's safe to start it
    // even before workspaceRoot is wired so that incoming pipeline events
    // are captured for whichever workspace the dashboard is later shown for.
    this.slotsTracker = new PipelineSlotsTracker();
    this.disposables.push(
      this.slotsTracker.onChanged(() => {
        this.updatePanel("onSlotsTrackerChanged");
      })
    );

    // Subscribe to PipelineStateService if workspace root is provided
    if (workspaceRoot) {
      this.subscribeToPipelineStateService(workspaceRoot);
      this.subscribeToWorkspaceManager(workspaceRoot, workspaceState);
      // Fire-and-forget from the constructor: no caller here to await it.
      // Catch defensively so a rejection can never become unhandled even if
      // a future edit reintroduces one on this path (#986).
      this.initializeSanitizationLogService(workspaceRoot).catch((err) => {
        if (this.disposed) return;
        this.logger.warn("initializeSanitizationLogService:failed", { error: String(err) });
      });
      this.initializeProjectBoardService(workspaceRoot);
      this.watchBoardConfig();
      if (this.projectBoardService instanceof ProjectBoardService) {
        this.disposables.push(
          this.projectBoardService.onStatusChanged(() => {
            if (this._epicRefreshTimer !== null) clearTimeout(this._epicRefreshTimer);
            this._epicRefreshTimer = setTimeout(() => {
              this._epicRefreshTimer = null;
              void this.state.refreshEpicEstimates().catch(() => {
                /* non-fatal */
              });
            }, 1_000);
          })
        );
      }
      this.recommendationApplier = new RecommendationApplier(workspaceRoot);
      this.discoveryActivityService = new DiscoveryActivityService(workspaceRoot);

      // Load history from TelemetryStore index (Issue #1007)
      // Runs async in background — dashboard renders immediately with Memento cache,
      // then updates when TelemetryStore index loads with complete JSONL-sourced history.
      if (telemetryStore) {
        this.loadHistoryFromTelemetryStore();
      } else {
        // Fallback: backfill from pipeline artifacts (Issue #614)
        this.backfillHistoryFromArtifacts();
      }
    }
  }

  /**
   * Reload dashboard history from TelemetryStore after a new run is recorded.
   *
   * Called externally (e.g., from the pipeline.complete IPC handler in services.ts)
   * after a run has been written to TelemetryStore. No-op if panel is not open.
   */
  async reloadHistory(): Promise<void> {
    return this.loadHistoryFromTelemetryStore();
  }

  /**
   * Load dashboard history from TelemetryStore index (Issue #1007).
   *
   * Runs async in background. Dashboard renders immediately with Memento cache,
   * then updates when TelemetryStore index loads.
   */
  private async loadHistoryFromTelemetryStore(): Promise<void> {
    const result = await this.state.loadFromTelemetryStore();
    if (!this.panel) return;
    // The widgets computed from history were computed against whatever
    // history the panel had before this load landed; recompute them so the
    // render does not pair a populated history with an empty health widget.
    if (result.ok && result.count > 0) {
      await this.refreshHistoryDerivedWidgets();
    }
    // Re-render on failure too. The old `loaded > 0` gate skipped the render
    // for both "nothing to show" and "the read threw", so a raced index write
    // left the panel sitting on the untouched "No pipeline runs recorded"
    // empty state — the failure had nowhere to appear. (#777)
    if (!result.ok || result.count > 0) {
      this.updatePanel("telemetryStoreLoad");
    }
  }

  /**
   * Backfill dashboard history from pipeline run artifacts on disk
   *
   * Ensures the dashboard shows historical data even when the VSCode
   * workspace state (Memento) is empty or was cleared.
   *
   * @see Issue #614 - Backfill dashboard from existing pipeline history
   * @deprecated When TelemetryStore is available (Issue #1007), backfill
   *   delegates to loadFromTelemetryStore() automatically.
   */
  private async backfillHistoryFromArtifacts(): Promise<void> {
    const imported = await this.state.backfillFromPipelineArtifacts();
    if (imported > 0 && this.panel) {
      await this.refreshHistoryDerivedWidgets();
      this.updatePanel("backfill");
    }
  }

  /**
   * Recompute the widgets that read the in-memory history (the health widget
   * and the cost summary). A background history load calls this before it
   * renders; the refresh paths instead load history first and then compute
   * every widget, so they never pair new history with stale widgets (#2274).
   */
  private async refreshHistoryDerivedWidgets(): Promise<void> {
    await Promise.all([this.refreshHealthWidgetData(), this.refreshCostSummary()]);
  }

  /**
   * Rescrub dashboard history — clears existing history and rebuilds from
   * all pipeline artifacts on disk (state files + JSONL history records).
   *
   * Useful for priming the dashboard with accurate historical token/cost data
   * after the history JSONL files have accumulated pipeline run records.
   *
   * @returns Number of runs imported
   */
  async rescrubHistory(): Promise<number> {
    const imported = await this.state.backfillFromPipelineArtifacts({
      rescrub: true,
    });
    if (this.panel) {
      await this.refreshHealthWidgetData();
      this.updatePanel("rescrub");
    }
    return imported;
  }

  /**
   * Initialize the ProjectBoardService for project board widget.
   *
   * Resolves from the DI container when available (Issue #2771), falling back to
   * direct instantiation for backward compatibility (e.g. tests, standalone use).
   *
   * @see Issue #134 - Project Board Dashboard Widget
   */
  private initializeProjectBoardService(workspaceRoot: string): void {
    if (this.container?.has("projectBoardService")) {
      this.projectBoardService = this.container.get("projectBoardService");
      this.projectIterationService = ProjectIterationService.getInstance(workspaceRoot);
      return;
    }

    const config = this.state.getProjectBoardConfig();
    const cacheTtlMs = config.cacheTtlMinutes * 60 * 1000;

    this.projectBoardService = new ProjectBoardService(workspaceRoot, cacheTtlMs);
    this.projectIterationService = ProjectIterationService.getInstance(workspaceRoot);
  }

  /**
   * Inject an IWorkItemProvider from bootstrap.
   *
   * Called by bootstrap when the provider needs to be supplied externally
   * (e.g. when the workspace root changes and a new provider is created).
   * Replaces the internally-created instance from initializeProjectBoardService.
   */
  setProjectBoardService(provider: IWorkItemProvider): void {
    this.projectBoardService = provider;
    this.watchBoardConfig();
  }

  /**
   * Listen for the board service's config to resolve. A board refresh that
   * ran before it (the dashboard opened during activation, or a
   * workspace-root change superseded the config request) recorded nothing;
   * this is what reads the board once it can (#2287).
   */
  private watchBoardConfig(): void {
    this.boardConfigSubscription?.dispose();
    this.boardConfigSubscription = null;
    if (this.projectBoardService instanceof ProjectBoardService) {
      this.boardConfigSubscription = this.projectBoardService.onDidResolveConfig(() =>
        this.refreshBoardAwaitingConfig()
      );
    }
  }

  /** Re-read the board when the last refresh was waiting for its config. */
  private refreshBoardAwaitingConfig(): void {
    if (!this.boardAwaitingConfig || this.disposed || this.boardRefreshInProgress) return;
    void this.refreshProjectBoardData().then(() => this.updatePanel("boardConfigResolved"));
  }

  /**
   * Initialize the SanitizationLogService for firewall dashboard
   * @see Issue #387 - Prompt Injection Firewall Dashboard
   */
  private async initializeSanitizationLogService(workspaceRoot: string): Promise<void> {
    this.sanitizationLogService = new SanitizationLogService(workspaceRoot);

    // Subscribe to log changes
    const eventsChangedDisposable = this.sanitizationLogService.onEventsChanged(() => {
      // Update firewall aggregates when events change
      const filters = this.state.getFirewallFilters();
      const events = this.sanitizationLogService!.getFilteredEvents(filters);
      const aggregates = this.sanitizationLogService!.getAggregates(filters);
      this.state.setFirewallAggregates(aggregates);
      this.updatePanel("onEventsChanged");
    });

    this.disposables.push(eventsChangedDisposable);
    this.disposables.push(this.sanitizationLogService);

    // The badge follows the config file, not the event log: re-read the
    // resolved mode whenever any config tier changes (#986).
    this.disposables.push(
      ConfigBridge.getInstance().onConfigChanged(() => {
        void this.refreshFirewallMode();
      })
    );

    // Initialize the service and read the enforcement mode together
    await Promise.all([this.sanitizationLogService.initialize(), this.refreshFirewallMode()]);
  }

  /**
   * Read the resolved `sanitization.mode` from the Go binary — the same
   * `config.Load` the sanitize hook enforces with — so the dashboard badge and
   * the gate share one authority. A failed read leaves the mode `null`
   * ("Unknown"); it never falls back to "warn" (#986).
   *
   * Runs asynchronously and is fired-and-forgotten from several call sites
   * (constructor, config-change subscription), so it must be a no-op once the
   * dashboard is disposed — by the time the IPC round trip resolves, `dispose()`
   * may already have torn down the logger's OutputChannel, and logging through
   * a dead channel is itself a throw. Never lets a rejection escape: every
   * branch after the checked `await` is guarded, and disposal is a routine
   * "panel went away" outcome, not a warning (#986).
   */
  private async refreshFirewallMode(): Promise<void> {
    if (this.disposed) return;
    let next: FirewallMode = null;
    let unexpectedMode: unknown;
    let readError: unknown;
    try {
      const ipc = (await import("../../services/IpcClient")).IpcClient.getInstance();
      if (this.disposed) return;
      const result = await ipc.configGetProjectConfig(this.workspaceRoot);
      if (this.disposed) return;
      const mode = result.sanitizationMode;
      if (mode === "warn" || mode === "block" || mode === "disabled") {
        next = mode;
      } else {
        unexpectedMode = mode;
      }
    } catch (err) {
      readError = err;
    }
    if (this.disposed) return;
    if (unexpectedMode !== undefined) {
      this.logger.warn("firewallMode:unexpected", { mode: unexpectedMode });
    }
    if (readError !== undefined) {
      this.logger.warn("firewallMode:readFailed", { error: String(readError) });
    }
    if (next !== this.firewallMode) {
      this.firewallMode = next;
      this.updatePanel("firewallMode");
    }
  }

  /**
   * Subscribe to WorkspaceManager for multi-repo workspace events
   *
   * Refreshes cross-repo epic estimates when the active repository changes.
   * @see Issue #330 - Epic Dashboard with Cross-Repo Progress
   */
  private subscribeToWorkspaceManager(workspaceRoot: string, workspaceState: vscode.Memento): void {
    this.workspaceManager = WorkspaceManager.getInstance(workspaceRoot, workspaceState);
  }

  /**
   * Subscribe to PipelineStateService for unified state management
   *
   * This ensures the dashboard reflects the authoritative pipeline state
   * from pipeline-state.json, providing consistency across UI components.
   */
  private subscribeToPipelineStateService(workspaceRoot: string): void {
    if (this.container?.has("pipelineStateService")) {
      this.pipelineStateService = this.container.get("pipelineStateService");
    } else {
      this.pipelineStateService = PipelineStateService.getInstance(workspaceRoot);
    }

    // Subscribe to state changes
    const stateChangedDisposable = this.pipelineStateService.onStateChanged((state) => {
      this.logger.debug("event:onStateChanged", {
        issueNumber: state?.issue_number,
        hasStages: !!state?.stages,
      });
      if (state) {
        this.syncFromPipelineState(state);
      }
      this.updatePanel("onStateChanged");
    });

    // Subscribe to stage events for granular updates
    const stageStartDisposable = this.pipelineStateService.onStageStart(
      ({ stage, issueNumber }) => {
        this.logger.debug("event:onStageStart", { stage, issueNumber });
        // Start a run if not already started
        if (!this.state.getCurrentRun()) {
          const pipelineState = this.getPipelineStateSync();
          if (pipelineState) {
            this.state.startRun(
              pipelineState.issue_number,
              pipelineState.title,
              pipelineState.branch
            );
          } else {
            // No pipeline state to read a branch from, so this run has no
            // branch to report: `""` is the undetermined sentinel (#397/#448),
            // rendered by `getBranchDisplayText`. The `feat/{issueNumber}` that
            // stood here was a fabrication the UI could not tell apart from a
            // branch that really resolved.
            this.state.startRun(issueNumber, `Issue #${issueNumber}`, "");
          }
        }
        this.state.setStageRunning(stage as PipelineStage);
        this.ensureSlotsTicker();
        this.updatePanel("onStageStart");
      }
    );

    const stageCompleteDisposable = this.pipelineStateService.onStageComplete(({ stage }) => {
      this.logger.debug("event:onStageComplete", { stage });
      this.state.setStageComplete(stage as PipelineStage);
      this.state.clearCurrentPhase();
      // Refresh project board when stages complete (Issue #134)
      // Issue status may have changed (e.g., pr-create moves to In Review)
      if (stage === "issue-pickup" || stage === "pr-create" || stage === "pr-merge") {
        this.refreshProjectBoardData().then(() => this.updatePanel("onStageComplete+projectBoard"));
      } else {
        this.updatePanel("onStageComplete");
      }
    });

    // Subscribe to phase events so the Overview "Running Now" widget shows
    // the active phase within a stage (e.g. feature-dev → "implementing 2/4").
    const phaseStartDisposable = this.pipelineStateService.onPhaseStart(
      ({ stage, phase, index, total }) => {
        this.logger.debug("event:onPhaseStart", { stage, phase, index, total });
        this.state.setCurrentPhase({
          stage: stage as PipelineStage,
          phase,
          index,
          total,
          startedAt: new Date(),
        });
        this.ensureSlotsTicker();
        this.updatePanel("onPhaseStart");
      }
    );

    const phaseCompleteDisposable = this.pipelineStateService.onPhaseComplete(
      ({ stage, phase }) => {
        this.logger.debug("event:onPhaseComplete", { stage, phase });
        const current = this.state.getCurrentPhase();
        if (current && current.stage === stage && current.phase === phase) {
          this.state.clearCurrentPhase();
        }
        this.updatePanel("onPhaseComplete");
      }
    );

    const stageErrorDisposable = this.pipelineStateService.onStageError(({ stage }) => {
      this.logger.debug("event:onStageError", { stage });
      this.state.setStageFailed(stage as PipelineStage);
      this.updatePanel("onStageError");
    });

    // Subscribe to unified token events (Issue #404)
    const tokenUsageDisposable = this.pipelineStateService.onTokenUsageUpdated((tokenUpdate) => {
      this.logger.debug("event:onTokenUsageUpdated", {
        stage: tokenUpdate?.stage,
      });
      // Accumulate token usage into the live dashboard run so that
      // currentRun.usage.costUsd reflects real costs at completion time.
      // Without this, the run's costUsd stays 0 and health snapshots
      // record zero cost.
      if (tokenUpdate?.stage) {
        this.state.recordTokenUsage({
          stage: tokenUpdate.stage as PipelineStage,
          inputTokens: tokenUpdate.inputTokens,
          outputTokens: tokenUpdate.outputTokens,
          cacheReadTokens: tokenUpdate.cacheReadTokens ?? 0,
          cacheCreationTokens: tokenUpdate.cacheCreationTokens ?? 0,
          costUsd: tokenUpdate.costUsd ?? 0,
          timestamp: new Date(),
        });
      }
      this.updatePanel("onTokenUsageUpdated");
    });

    // Subscribe to tool call events (Issue #639)
    // This bridges tool calls from HeadlessOrchestrator → PipelineStateService → Dashboard
    const toolCallDisposable = this.pipelineStateService.onToolCallRecorded((record) => {
      this.logger.debug("event:onToolCallRecorded", { tool: record.tool });
      this.recordToolCall({
        tool: record.tool,
        target: record.target,
        timestamp: record.timestamp,
        durationMs: record.durationMs,
        args: record.args,
        result: record.result,
        error: record.error,
      });
    });

    // Subscribe to feedback events (Issue #1349)
    const backtrackTriggeredDisposable = this.pipelineStateService.onBacktrackTriggered(
      (record) => {
        this.logger.debug("event:onBacktrackTriggered", { record });
        this.updatePanel("onBacktrackTriggered");
      }
    );

    const backtrackBlockedDisposable = this.pipelineStateService.onBacktrackBlocked((record) => {
      this.logger.debug("event:onBacktrackBlocked", { record });
      vscode.window.showWarningMessage(
        `⛔ Backtrack Limit Reached: ${record.signal_type} at ${record.from_stage} — ${record.rationale}. Manual review required.`
      );
      this.updatePanel("onBacktrackBlocked");
    });

    const modelEscalatedDisposable = this.pipelineStateService.onModelEscalated((record) => {
      this.logger.debug("event:onModelEscalated", { record });
      this.updatePanel("onModelEscalated");
    });

    const historyRecordedDisposable = this.pipelineStateService.onHistoryRecorded(
      ({ issueNumber }) => {
        this.logger.debug("event:onHistoryRecorded", { issueNumber });
        this.refreshAllMetrics().then(() => this.updatePanel("onHistoryRecorded"));
      }
    );

    this.disposables.push(
      stateChangedDisposable,
      stageStartDisposable,
      stageCompleteDisposable,
      stageErrorDisposable,
      phaseStartDisposable,
      phaseCompleteDisposable,
      tokenUsageDisposable,
      toolCallDisposable,
      backtrackTriggeredDisposable,
      backtrackBlockedDisposable,
      modelEscalatedDisposable,
      historyRecordedDisposable
    );
  }

  /**
   * Subscribe Dashboard to a per-slot PipelineStateService instance.
   *
   * Concurrent slots run on per-worktree PipelineStateService instances created
   * by `ConcurrentPipelineManager`'s orchestrator factory. Their stage/phase/
   * token events fire on those instances, NOT the global singleton this
   * Dashboard subscribes to in `subscribeToPipelineStateService()`. Without
   * this, the Pipeline tab's progress bar sat at 0% for the whole concurrent
   * run because `currentRun` was never started or advanced.
   *
   * Mirrors `OutputWindow.subscribeSlotToStateService()` (Issue #2979). Caller
   * disposes the returned disposable when the slot completes / fails / is
   * cleaned, alongside the OutputWindow subscription disposal.
   */
  subscribeSlotToStateService(stateService: PipelineStateService): vscode.Disposable {
    const subs: vscode.Disposable[] = [];

    subs.push(
      stateService.onStateChanged((state) => {
        this.logger.debug("slot:event:onStateChanged", {
          issueNumber: state?.issue_number,
          hasStages: !!state?.stages,
        });
        if (state) this.syncFromPipelineState(state);
        this.updatePanel("slot:onStateChanged");
      })
    );

    subs.push(
      stateService.onStageStart(({ stage, issueNumber }) => {
        this.logger.debug("slot:event:onStageStart", { stage, issueNumber });
        if (!this.state.getCurrentRun()) {
          // Pull title/branch from the per-slot state if available, otherwise
          // fall back to the issue number for the title and the undetermined
          // sentinel `""` for the branch (#397/#448) — a run whose slot state
          // is unreadable knows no branch, and fabricating `feat/{issueNumber}`
          // made "we could not read it" look identical to "it resolved".
          stateService
            .getState()
            .then((s) => {
              if (s) {
                this.state.startRun(s.issue_number, s.title, s.branch);
              } else {
                this.state.startRun(issueNumber, `Issue #${issueNumber}`, "");
              }
            })
            .catch(() => {
              this.state.startRun(issueNumber, `Issue #${issueNumber}`, "");
            });
        }
        this.state.setStageRunning(stage as PipelineStage);
        this.ensureSlotsTicker();
        this.updatePanel("slot:onStageStart");
      })
    );

    subs.push(
      stateService.onStageComplete(({ stage }) => {
        this.logger.debug("slot:event:onStageComplete", { stage });
        this.state.setStageComplete(stage as PipelineStage);
        this.state.clearCurrentPhase();
        if (stage === "issue-pickup" || stage === "pr-create" || stage === "pr-merge") {
          this.refreshProjectBoardData().then(() =>
            this.updatePanel("slot:onStageComplete+projectBoard")
          );
        } else {
          this.updatePanel("slot:onStageComplete");
        }
      })
    );

    subs.push(
      stateService.onStageError(({ stage }) => {
        this.logger.debug("slot:event:onStageError", { stage });
        this.state.setStageFailed(stage as PipelineStage);
        this.updatePanel("slot:onStageError");
      })
    );

    subs.push(
      stateService.onPhaseStart(({ stage, phase, index, total }) => {
        this.logger.debug("slot:event:onPhaseStart", { stage, phase, index, total });
        this.state.setCurrentPhase({
          stage: stage as PipelineStage,
          phase,
          index,
          total,
          startedAt: new Date(),
        });
        this.ensureSlotsTicker();
        this.updatePanel("slot:onPhaseStart");
      })
    );

    subs.push(
      stateService.onPhaseComplete(({ stage, phase }) => {
        this.logger.debug("slot:event:onPhaseComplete", { stage, phase });
        const current = this.state.getCurrentPhase();
        if (current && current.stage === stage && current.phase === phase) {
          this.state.clearCurrentPhase();
        }
        this.updatePanel("slot:onPhaseComplete");
      })
    );

    subs.push(
      stateService.onTokenUsageUpdated((tokenUpdate) => {
        this.logger.debug("slot:event:onTokenUsageUpdated", { stage: tokenUpdate?.stage });
        if (tokenUpdate?.stage) {
          this.state.recordTokenUsage({
            stage: tokenUpdate.stage as PipelineStage,
            inputTokens: tokenUpdate.inputTokens,
            outputTokens: tokenUpdate.outputTokens,
            cacheReadTokens: tokenUpdate.cacheReadTokens ?? 0,
            cacheCreationTokens: tokenUpdate.cacheCreationTokens ?? 0,
            costUsd: tokenUpdate.costUsd ?? 0,
            timestamp: new Date(),
          });
        }
        // Wire mid-stage token deltas into the slot card tracker so the
        // Overview slot cards show live cost/token data. pipeline.stateChanged
        // (cumulative) corrects any drift at each stage boundary.
        if (tokenUpdate?.issueNumber && this.slotsTracker) {
          this.slotsTracker.applyTokenDelta(
            tokenUpdate.issueNumber,
            {
              inputTokens: tokenUpdate.inputTokens,
              outputTokens: tokenUpdate.outputTokens,
              cacheReadTokens: tokenUpdate.cacheReadTokens,
              costUsd: tokenUpdate.costUsd,
            },
            // The slot's run names its repository (#2412).
            stateService.getRunRepo() || undefined
          );
        }
        this.updatePanel("slot:onTokenUsageUpdated");
      })
    );

    return new vscode.Disposable(() => {
      for (const s of subs) s.dispose();
    });
  }

  /**
   * Start a 1 Hz ticker while at least one pipeline slot is active so the
   * Overview "Pipeline Slots" cards' elapsed-time counters stay live. The
   * tick posts only the pipeline-slots section — cheap and incremental.
   * Stops itself when no slot is active.
   */
  private ensureSlotsTicker(): void {
    if (this.slotsTicker) return;
    this.slotsTicker = setInterval(() => {
      const view = this.buildPipelineSlotsView();
      if (!view || view.slots.length === 0) {
        this.stopSlotsTicker();
        return;
      }
      if (!this.panel) return;
      this.panel.webview.postMessage({
        type: "incrementalUpdate",
        section: "pipeline-slots",
        html: getPipelineSlotsSectionHtml(view),
      });
    }, 1000);
  }

  private stopSlotsTicker(): void {
    if (this.slotsTicker) {
      clearInterval(this.slotsTicker);
      this.slotsTicker = undefined;
    }
  }

  /**
   * Build the data shape that backs the Overview tab's Pipeline Slots section.
   * Joins the per-issue runtime tracker with Go's authoritative queue state.
   */
  private buildPipelineSlotsView(): PipelineSlotsViewData {
    const queueState = this.latestQueueState;
    const tracker = this.slotsTracker;

    const activeSlots = this.latestActiveSlots;
    const slots: SlotCardData[] = activeSlots.map((active) => {
      const snapshot = tracker?.getSnapshot(active.issueNumber, active.repo);
      const stages = (
        [
          "pipeline-start",
          "issue-pickup",
          "feature-planning",
          "feature-dev",
          "feature-validate",
          "pr-create",
          "pr-merge",
          "pipeline-finish",
        ] as PipelineStage[]
      ).map((stage) => {
        const entry = snapshot?.stages[stage];
        const status: SlotStageStatus = entry?.status ?? "pending";
        return {
          stage,
          status,
          durationMs: entry?.durationMs,
          inputTokens: entry?.inputTokens,
          outputTokens: entry?.outputTokens,
          costUsd: entry?.costUsd,
        };
      });
      const completedStageCount = stages.filter(
        (s) => s.status === "complete" || s.status === "skipped" || s.status === "deferred"
      ).length;

      const status = slotCardStatus({
        paused: snapshot?.paused,
        noOp: snapshot?.noOp,
        stages,
      });

      return {
        slotIndex: active.slotIndex,
        issueNumber: active.issueNumber,
        title: snapshot?.title ?? `Issue #${active.issueNumber}`,
        branch: active.branch ?? snapshot?.branch,
        worktreePath: active.worktreePath,
        repoName: snapshot?.repo,
        epicNumber: (active.epicNumber ?? snapshot?.currentPhase) ? undefined : active.epicNumber,
        status,
        startedAt: active.startedAt ?? snapshot?.startedAt,
        currentStage: (snapshot?.currentStage ?? (active.currentStage as PipelineStage)) as
          PipelineStage | undefined,
        currentPhase: snapshot?.currentPhase
          ? {
              name: snapshot.currentPhase.name,
              index: snapshot.currentPhase.index,
              total: snapshot.currentPhase.total,
            }
          : undefined,
        stages,
        completedStageCount,
        totalStageCount: stages.length,
        hasIssues: snapshot?.hasIssues,
        inputTokens: snapshot?.inputTokens ?? 0,
        outputTokens: snapshot?.outputTokens ?? 0,
        cacheReadTokens: snapshot?.cacheReadTokens ?? 0,
        costUsd: snapshot?.costUsd ?? 0,
      };
    });

    const activeIssueNumbers = new Set(activeSlots.map((s) => s.issueNumber));
    const queued: QueuedCardData[] = (queueState?.items ?? [])
      .filter((item) => !activeIssueNumbers.has(item.issueNumber))
      .map(toQueuedCardData);

    return {
      maxConcurrent: this.maxConcurrent,
      queueStatus:
        activeSlots.length > 0
          ? "processing"
          : ((queueState?.status as PipelineSlotsViewData["queueStatus"]) ?? "idle"),
      slots,
      queued,
    };
  }

  /**
   * Get pipeline state synchronously (for initialization)
   */
  private getPipelineStateSync(): PipelineState | null {
    // Note: This is a workaround - in production, we'd use async/await
    // but for event handlers, we need synchronous access
    return null; // Will be populated by next state change
  }

  /**
   * Sync dashboard state from authoritative PipelineStateService
   *
   * This ensures per-stage token data is preserved even if VSCode restarts.
   * If the pipeline completed while the dashboard was closed, triggers
   * a backfill to import the completed run from disk artifacts (Issue #639).
   */
  private syncFromPipelineState(pipelineState: PipelineState): void {
    let currentRun = this.state.getCurrentRun();

    // Check if pipeline is finished: every canonical stage must be accounted
    // for — present in state.stages with a terminal status, or listed in
    // routing.skip_stages. Sparse state.stages was the trigger for issue
    // #2994: when only pipeline-start, issue-pickup, and feature-planning had
    // run, the prior `length >= 3 && every-terminal` check would fire and the
    // backup write produced an outcome="complete" record with stage_count=3
    // mid-pipeline. Compare against PIPELINE_STAGE_ORDER instead.
    const isTerminal = (s: string | undefined) =>
      s === "complete" || s === "skipped" || s === "deferred" || s === "failed";
    const skipStages = new Set(pipelineState.pipeline_meta?.skip_stages ?? []);
    const stagesMap = pipelineState.stages ?? {};
    const allStagesTerminal = PIPELINE_STAGE_ORDER.every(
      (stage) => skipStages.has(stage) || isTerminal(stagesMap[stage]?.status)
    );

    if (!currentRun && pipelineState.issue_number) {
      if (allStagesTerminal) {
        // Pipeline already completed while the panel was closed — backfill from
        // disk artifacts so health/cost/sparklines reflect the completion. The
        // run's history record is written by the Go authoritative writer; the
        // dashboard only reads it (#141).
        // refreshAllMetrics() loads history before it computes the widgets.
        this.refreshAllMetrics().then(() => this.updatePanel("autoRefreshMetrics"));
        return;
      }
      // Pipeline still running - start tracking and reconcile completed stages (Issue #639)
      // No guard to reset: the snapshot key includes the run identity, so a new
      // run of the same issue is a new key and records on its own (#1231).
      this.state.startRun(
        pipelineState.issue_number,
        pipelineState.title ?? `Issue #${pipelineState.issue_number}`,
        // A state file with no branch key is a run whose branch is not yet
        // determined — `""`, never an invented `feat/{issue_number}` (#448).
        pipelineState.branch ?? ""
      );

      // Reconcile stages that already completed while panel was closed
      if (pipelineState.stages) {
        for (const [stageName, stageData] of Object.entries(pipelineState.stages)) {
          const stage = stageName as import("@nightgauge/sdk").PipelineStage;
          if (stageData.status === "complete" || stageData.status === "deferred") {
            // Deferred stages (pr-merge awaiting human review) are terminal
            // for dashboard purposes — treat them as complete.
            this.state.setStageComplete(stage);
          } else if (stageData.status === "running") {
            this.state.setStageRunning(stage);
          } else if (stageData.status === "failed") {
            this.state.setStageFailed(stage as PipelineStage);
          } else if (stageData.status === "skipped") {
            this.state.setStageSkipped(stage);
          }
        }
      }

      currentRun = this.state.getCurrentRun();
    }

    // Dashboard startRun() is sometimes called before the authoritative state
    // arrives and uses the local clock. Bind the summary to the persisted start
    // instant before any exact history lookup so retries of one issue remain
    // distinguishable even when no run_id is available in PipelineState.
    if (currentRun) {
      const authoritativeStartedAt = new Date(pipelineState.started_at);
      if (!Number.isNaN(authoritativeStartedAt.getTime())) {
        currentRun.startedAt = authoritativeStartedAt;
      }
    }

    // Sync feedback events from authoritative pipeline state (Issue #1349)
    this.state.setBacktracks((pipelineState.backtracks ?? []) as BacktrackRecord[]);
    this.state.setModelEscalations(
      (pipelineState.model_escalations ??
        pipelineState.modelEscalations ??
        []) as unknown as ModelEscalationRecord[]
    );

    // Auto-complete the current run when all stages reach terminal state.
    // This handles the deferred-stages case where pipeline-finish is never
    // marked 'complete' but pr-merge/pipeline-finish are 'deferred'.
    if (currentRun && allStagesTerminal) {
      const hasFailure = Object.values(pipelineState.stages).some(
        (stage) => stage.status === "failed"
      );
      if (hasFailure) {
        this.state.failRun();
      } else {
        this.state.completeRun();

        // After run completes, trigger tool call load so they display in the
        // Pipeline tab without a manual "Load" click (Issue #2578).
        // Delay gives the JSONL backup write time to flush to disk.
        if (currentRun?.issueNumber) {
          setTimeout(() => {
            this.handleLoadRunDetails(currentRun.issueNumber, {
              runId: currentRun.runId,
              startedAt: currentRun.startedAt.toISOString(),
            });
          }, Dashboard.TOOL_CALL_PRELOAD_DELAY_MS);
        }
      }

      // Append this run's health-series entry (#1898). Non-critical: a
      // failure never breaks the pipeline. Dedupe lives in
      // writeHealthSnapshot(), keyed by (repo, issue, run), so it covers this
      // path AND the IPC path (#1231).
      this.recordHealthSnapshot(currentRun).catch(() => {});

      // Auto-refresh all metrics after pipeline completion (Issue #998)
      // refreshAllMetrics() is async and non-blocking; the subsequent
      // updatePanel('autoRefreshMetrics') triggers a full re-render so all
      // widget data (health, cost, sparklines, recommendations, etc.) is shown.
      this.refreshAllMetrics().then(() => this.updatePanel("autoRefreshMetrics"));
    }
  }

  /**
   * Refresh all dashboard metrics after pipeline run completion (Issue #998)
   *
   * Called automatically when a pipeline run reaches terminal state.
   * Non-blocking: errors in individual refreshes don't prevent others.
   */
  private async refreshAllMetrics(): Promise<void> {
    // Prevent overlapping refreshes from concurrent event sources
    // (e.g., syncFromPipelineState + CompletedIssuesService firing together)
    if (this.metricsRefreshInProgress) {
      this.logger.debug("refreshAllMetrics:skipped (already in progress)");
      return;
    }
    this.metricsRefreshInProgress = true;

    this.logger.debug("refreshAllMetrics:start");

    // Signal webview that metrics are refreshing (visual feedback)
    if (this.panel) {
      this.panel.webview.postMessage({
        type: "metricsRefreshing",
        active: true,
      });
    }

    try {
      // History must load first — health/cost computations read from it, so
      // running them in parallel with the load computes them from stale data.
      await this.state.backfillFromPipelineArtifacts();
      await Promise.all([
        this.refreshHealthWidgetData(),
        this.refreshCostSummary(),
        this.refreshModelRoutingMetrics(),
        this.refreshProjectBoardData(),
      ]);
    } catch (err) {
      this.logger.debug("refreshAllMetrics:error", { error: String(err) });
    } finally {
      this.metricsRefreshInProgress = false;
      if (this.panel) {
        this.panel.webview.postMessage({
          type: "metricsRefreshing",
          active: false,
        });
      }
      this.logger.debug("refreshAllMetrics:complete");
    }
  }

  /**
   * Record this run's entry in the health series after pipeline completion.
   * Non-critical: errors are caught silently.
   */
  private async recordHealthSnapshot(
    run: import("./DashboardState").PipelineRunSummary
  ): Promise<void> {
    // No repo attribution available on this path: `PipelineRunSummary` carries
    // no repo, and this fires from `syncFromPipelineState` reading the
    // singleton state service — which is the runner's. So it can only speak for
    // the dashboard's own repo, and it says so rather than guessing (#1231).
    await this.writeHealthSnapshot({
      repoRoot: this.workspaceRoot,
      issueNumber: run.issueNumber,
      // `runId` is optional on a PipelineRunSummary. Falling back to the start
      // time keeps two runs of one issue distinguishable — without it both
      // collapse to the same dedupe key and the second never records.
      runId: run.runId ?? run.startedAt?.toISOString(),
    });
  }

  /**
   * Append one entry to the health series, attributed to the repo whose run
   * produced it.
   *
   * THE ENTRY IS DERIVED FROM, AND WRITTEN UNDER, ONE REPO (#1231): the SDK
   * engine runs over that repo's own run records (`recordHealthForRun` →
   * `DataAggregator.aggregate(repoRoot)`) and appends to that repo's
   * `health/trends.jsonl`. The series is the only health store (#1898), and
   * the dashboard headline is its latest entry, so the number displayed is the
   * number persisted.
   *
   * Non-critical throughout: a health entry must never break pipeline completion.
   */
  private async writeHealthSnapshot(args: {
    repoRoot: string | undefined;
    issueNumber: number;
    runId?: string;
  }): Promise<void> {
    const { repoRoot, issueNumber, runId } = args;
    if (!repoRoot) return;

    // One completed run appends exactly one entry (#1231). Both entry points
    // funnel here, so the guard covers the IPC path AND the polling path.
    // Keyed by run, not by issue, so a legitimate re-run of the same issue
    // still records.
    const key = `${repoRoot}|${issueNumber}|${runId ?? ""}`;
    if (this.recordedSnapshotKeys.has(key)) return;
    this.recordedSnapshotKeys.add(key);
    if (this.recordedSnapshotKeys.size > Dashboard.MAX_SNAPSHOT_KEYS) {
      // Bounded: drop the oldest insertion. A Set preserves insertion order, so
      // the first key is the oldest.
      const oldest = this.recordedSnapshotKeys.values().next().value;
      if (oldest !== undefined) this.recordedSnapshotKeys.delete(oldest);
    }

    try {
      const { recordHealthForRun } = await import("../../utils/healthSeries");
      await recordHealthForRun(repoRoot, {
        issueNumber,
        runId: runId ?? `issue-${issueNumber}@${new Date().toISOString()}`,
      });
    } catch {
      // Non-critical — a health entry failure must not break pipeline
    }
  }

  /**
   * Absolute root of the repo a `pipeline.complete` payload names, or the
   * dashboard's own root when the payload carries no repo or names one this
   * workspace does not know.
   */
  private resolveRepoRoot(repo?: string): string | undefined {
    if (!repo || !this.workspaceRoot) return this.workspaceRoot;
    try {
      const found = WorkspaceManager.getInstance(this.workspaceRoot).findRepositoryByGitHub(repo);
      return found?.path ?? this.workspaceRoot;
    } catch {
      return this.workspaceRoot;
    }
  }

  /**
   * Record a health snapshot for a completed pipeline run.
   *
   * Public entry point for the pipeline.complete IPC handler and
   * concurrent slot completion callback. The private recordHealthSnapshot()
   * requires a PipelineRunSummary, but callers outside Dashboard only have
   * issueNumber + costUsd. `costUsd` is not an input to health: the engine
   * reads the run records themselves (#1898).
   *
   * Must be called AFTER reloadHistory() so DashboardState has the latest
   * run data for health score computation.
   *
   * @see Issue #2245 — health snapshots missing for concurrent pipeline runs
   */
  async recordHealthSnapshotForRun(
    issueNumber: number,
    _costUsd: number,
    repo?: string,
    runId?: string
  ): Promise<void> {
    try {
      // `repo` is what makes this attributable (#1231). The Go scheduler has
      // always sent it on `pipeline.complete`; the handler logged it and threw
      // it away, so a cross-repo run was scored against the dashboard's history
      // and filed under the dashboard's path.
      await this.writeHealthSnapshot({
        repoRoot: this.resolveRepoRoot(repo),
        issueNumber,
        runId,
      });

      // Refresh health widget data and trigger a panel update so the
      // dashboard shows the new data point without manual refresh.
      // updatePanel is debounced and preserves scroll position (Issue #923).
      await this.refreshHealthWidgetData();
      this.updatePanel("healthSnapshotRecorded");
    } catch {
      // Non-critical — snapshot failure must not break pipeline
    }
  }

  /**
   * Show the dashboard WebView panel
   *
   * If a panel already exists, it will be revealed.
   * Otherwise, a new panel is created.
   */
  /** The tab the extension host believes is active. */
  getActiveTab(): string {
    return this.activeTab;
  }

  /**
   * Select a dashboard tab from the extension (demo UI steps, #2108). The
   * webview activates it the way a click does and reports back `selectTab`,
   * which lazy-loads the tab's data. Returns false for an unknown tab.
   */
  selectTab(tab: string): boolean {
    if (!(VALID_TABS as readonly string[]).includes(tab)) return false;
    this.activeTab = tab;
    if (!this.panel) return true;
    if (!this.webviewLoaded) {
      // A post now would reach a document being replaced, or none. Hold it
      // until the next document reports in (#3025).
      this.pendingActivateTabs = this.pendingActivateTabs.filter((t) => t !== tab);
      this.pendingActivateTabs.push(tab);
      return true;
    }
    void this.panel.webview.postMessage({ type: "activateTab", tab });
    return true;
  }

  /**
   * An inbound webview message proves a document is loaded and listening.
   * Post the `activateTab`s held back while none was, once each, in order
   * (#3025). Called after the message is handled: the load-time `selectTab`
   * reports the tab the document rendered, and the pending tabs must win.
   *
   * A message the replaced document sent before the html assignment but that
   * arrives after it also counts, and then the flushed post can still be lost.
   * That case heals itself: the new document renders the host's tab and its
   * load-time `selectTab` reports that tab back.
   *
   * It also opens the load gate (#3984): the gate's timer is cleared, and a
   * render the gate held back is replayed once. A held full render wins over
   * a held incremental update, which it covers.
   */
  private markWebviewLoaded(): void {
    this.webviewLoaded = true;
    this.loadGateForcedRender = false;
    this.clearLoadGateTimer();
    if (!this.panel) return;
    if (this.pendingActivateTabs.length > 0) {
      const tabs = this.pendingActivateTabs;
      this.pendingActivateTabs = [];
      this.activeTab = tabs[tabs.length - 1];
      for (const tab of tabs) void this.panel.webview.postMessage({ type: "activateTab", tab });
    }
    // Replay what the load gate held back, once (#3984). A full render covers
    // any incremental update deferred with it.
    const full = this.renderDeferredUntilLoad;
    const incremental = this.incrementalDeferredUntilLoad;
    this.renderDeferredUntilLoad = false;
    this.incrementalDeferredUntilLoad = false;
    if (full) this.updatePanel(LOAD_REPLAY_FULL_TRIGGER);
    else if (incremental) this.updatePanel(LOAD_REPLAY_INCREMENTAL_TRIGGER);
  }

  show(): void {
    // If we already have a panel, reveal it
    if (this.panel) {
      this.panel.reveal(vscode.ViewColumn.One);
      this.updatePanel("show:reveal");
      // Refresh platform quota on re-open (Issue #1479)
      this.platformQuotaService
        ?.fetchAndCache()
        .then(() => this.updatePanel("show:platformQuota"))
        .catch(() => {});
      return;
    }

    this.createPanel();
  }

  /** The last html assignment has not been answered by its document (#3984). */
  private awaitingDocumentLoad(): boolean {
    return this.htmlAssignmentsThisPanel > 0 && !this.webviewLoaded;
  }

  /**
   * Hold a render back until the loading document reports in (#3984).
   * Reassigning html now would replace that document before it loads, and a
   * post to it now would be lost, so either kind waits and is replayed once by
   * {@link markWebviewLoaded}.
   */
  private deferUntilLoad(kind: "full" | "incremental"): void {
    if (kind === "full") this.renderDeferredUntilLoad = true;
    else this.incrementalDeferredUntilLoad = true;
    this.logger.debug(
      kind === "full" ? "renderPanel:deferredUntilLoad" : "postIncrementalUpdate:deferredUntilLoad",
      { trigger: this.lastUpdateTrigger, htmlAssignments: this.htmlAssignmentsThisPanel }
    );
  }

  /**
   * Start the gate's bound after an unanswered html assignment (#3984).
   * VS Code builds a webview's document only while its panel is visible, so
   * a hidden panel is not timed; it is armed again when the panel is shown.
   */
  private armLoadGateTimer(): void {
    this.clearLoadGateTimer();
    if (!this.panel || !this.panel.visible || !this.awaitingDocumentLoad()) return;
    this.loadGateTimer = setTimeout(() => {
      this.loadGateTimer = undefined;
      this.handleLoadGateTimeout();
    }, WEBVIEW_LOAD_GATE_TIMEOUT_MS);
  }

  private clearLoadGateTimer(): void {
    if (this.loadGateTimer) {
      clearTimeout(this.loadGateTimer);
      this.loadGateTimer = undefined;
    }
  }

  /**
   * No document reported in within {@link WEBVIEW_LOAD_GATE_TIMEOUT_MS} of the
   * last assignment while a render waited (#3984). Perform the deferred render
   * once. A full render is forced through the gate at most once per panel
   * until a document loads, so a webview that never loads gets two
   * assignments, not a loop. An incremental update is only posted: it
   * replaces no document.
   */
  private handleLoadGateTimeout(): void {
    if (!this.panel || this.disposed || !this.awaitingDocumentLoad()) return;
    const full = this.renderDeferredUntilLoad;
    const incremental = this.incrementalDeferredUntilLoad;
    if (!full && !incremental) return;
    const forced = full && !this.loadGateForcedRender;
    this.logger.warn("webview:loadGate:timeout", {
      htmlAssignments: this.htmlAssignmentsThisPanel,
      deferred: full ? "full" : "incremental",
      forcedRender: forced,
    });
    if (full && !forced) return;
    this.renderDeferredUntilLoad = false;
    this.incrementalDeferredUntilLoad = false;
    try {
      if (forced) {
        this.loadGateForcedRender = true;
        this.renderPanel(true);
      } else {
        this.postIncrementalUpdate(true);
      }
    } catch (err) {
      // A timer callback has no caller to see a throw.
      this.logger.warn("webview:loadGate:renderFailed", { error: String(err) });
    }
  }

  private createPanel(): void {
    // Create the WebView panel
    this.panel = vscode.window.createWebviewPanel(
      "nightgaugeDashboard",
      "Nightgauge Dashboard",
      vscode.ViewColumn.One,
      {
        enableScripts: true,
        retainContextWhenHidden: true,
        localResourceRoots: [vscode.Uri.joinPath(this.extensionUri, "src", "views", "dashboard")],
      }
    );

    // Set initial content
    this.updatePanel("show:initial");

    // Fetch project board data in background (Issue #134)
    this.refreshProjectBoardData().then(() => this.updatePanel("show:projectBoard"));

    // Fetch health widget data in background (Issue #655)
    this.refreshHealthWidgetData().then(() => this.updatePanel("show:healthWidget"));

    // Fetch model routing metrics in background (Issue #734)
    this.refreshModelRoutingMetrics().then(() => this.updatePanel("show:modelRouting"));

    // Fetch cost summary in background (Issue #945)
    this.refreshCostSummary().then(() => this.updatePanel("show:costSummary"));

    // Compute pre-run cost estimate in background (Issue #948)
    this.refreshCostEstimate().then(() => this.updatePanel("show:costEstimate"));

    // Pre-fetch discovery activity data on open (Issue #2579)
    this.refreshDiscoveryActivityData()
      .then(() => this.updatePanel("show:discoveryActivity"))
      .catch(() => {});

    // Fetch platform quota on dashboard open (Issue #1479)
    this.platformQuotaService
      ?.fetchAndCache()
      .then(() => this.updatePanel("show:platformQuota"))
      .catch(() => {
        // fetchAndCache handles errors internally and returns stale data
      });

    // Handle messages from the WebView
    this.panel.webview.onDidReceiveMessage(
      (message: unknown) => {
        const handled = this.handleMessage(message);
        this.markWebviewLoaded();
        return handled;
      },
      undefined,
      this.panelDisposables
    );

    // Handle panel disposal. Panel-scoped, like the subscription above: both
    // belong to THIS panel and are re-registered by the next show() (#809).
    this.panel.onDidDispose(() => this.handlePanelClosed(), undefined, this.panelDisposables);

    // The load gate is timed only while the panel is visible (#3984): a
    // hidden webview has no document to load, so silence there is not a fault.
    this.panel.onDidChangeViewState(
      (e) => {
        if (e.webviewPanel.visible) this.armLoadGateTimer();
        else this.clearLoadGateTimer();
      },
      undefined,
      this.panelDisposables
    );
  }

  /**
   * Update the panel content (debounced to coalesce rapid-fire calls)
   *
   * Routes to incremental DOM update for pipeline events (preserves scroll)
   * or full HTML re-render for everything else (Issue #923).
   *
   * @param trigger - Diagnostic label identifying what caused this update (Issue #780)
   */
  private updatePanel(trigger = "unknown"): void {
    if (!this.panel) return;

    this.lastUpdateTrigger = trigger;

    const useIncremental = Dashboard.INCREMENTAL_TRIGGERS.has(trigger);
    // A full render owed by an earlier trigger in this window is never
    // downgraded by a later incremental one (#3984).
    if (!useIncremental) this.pendingFullRender = true;

    // Debounce: coalesce multiple rapid calls into one render
    if (this.updatePanelTimer) {
      clearTimeout(this.updatePanelTimer);
      this.logger.debug("updatePanel:coalesced", { trigger, useIncremental });
    } else {
      this.logger.debug("updatePanel:scheduled", { trigger, useIncremental });
    }
    this.updatePanelTimer = setTimeout(() => {
      this.updatePanelTimer = undefined;
      const full = this.pendingFullRender || this.runPresenceChanged();
      this.pendingFullRender = false;
      if (full) this.renderPanel();
      else this.postIncrementalUpdate();
    }, Dashboard.DEBOUNCE_MS);
  }

  /** True when a run has started or ended since the last assigned document. */
  private runPresenceChanged(): boolean {
    return (
      this.renderedWithRun !== undefined && this.renderedWithRun !== !!this.state.getCurrentRun()
    );
  }

  /**
   * Render a user-initiated loading state before an async refresh can suspend.
   * A normal debounced update can be canceled by a fast failure or cached
   * success, leaving the previous panel visible for the entire request (#785).
   */
  private renderPanelImmediately(trigger: string): void {
    if (!this.panel) return;

    if (this.updatePanelTimer) {
      clearTimeout(this.updatePanelTimer);
      this.updatePanelTimer = undefined;
    }
    // This full render covers whatever the canceled timer owed.
    this.pendingFullRender = false;
    this.lastUpdateTrigger = trigger;
    this.logger.debug("updatePanel:immediate", { trigger });
    try {
      this.renderPanel();
    } catch (err) {
      // Loading feedback is best-effort. A renderer failure must not prevent
      // the refresh itself from reaching token validation and IPC: each
      // platform refresh deliberately keeps a never-throws contract.
      this.logger.debug("updatePanel:immediate-error", { trigger, error: String(err) });
    }
  }

  /**
   * Render the panel content (called by debounced updates and immediate loading feedback)
   *
   * Includes a render-in-progress guard to prevent overlapping renders
   * and structured diagnostic logging for every render cycle (Issue #780).
   *
   * While the document of the last assignment has not reported in, the render
   * is deferred instead (#3984). Only the gate's own timeout passes
   * `bypassLoadGate`.
   */
  private renderPanel(bypassLoadGate = false): void {
    if (!this.panel) return;

    if (!bypassLoadGate && this.awaitingDocumentLoad()) {
      this.deferUntilLoad("full");
      return;
    }

    // Render guard: skip if a render is already in progress (Issue #780)
    if (this.renderInProgress) {
      this.logger.debug("renderPanel:skipped (render in progress)", {
        trigger: this.lastUpdateTrigger,
      });
      // Re-schedule so the latest data is eventually rendered
      this.updatePanelTimer = setTimeout(() => this.renderPanel(), Dashboard.DEBOUNCE_MS);
      return;
    }

    this.renderInProgress = true;
    const renderId = ++this.renderCounter;
    const renderStart = performance.now();

    this.logger.debug("renderPanel:start", {
      renderId,
      trigger: this.lastUpdateTrigger,
    });

    try {
      // Mark refresh timestamp for "Last updated" display (Issue #614)
      this.state.markRefreshed();

      const currentRun = this.state.getCurrentRun();
      const fullHistory = this.state.getHistory();
      const aggregates = this.state.getAggregates(this.currentScope);
      const timeSavingsConfig = this.state.getTimeSavingsConfig();

      // Paginate history for display (Issue #983)
      const historyPage = this.state.getHistoryPage(0, this.historyDisplayCount);
      const history = historyPage.items;

      const dataGatherMs = performance.now() - renderStart;

      // Get firewall data if service is available
      let firewallData: FirewallDashboardData | undefined;
      if (this.sanitizationLogService) {
        const filters = this.state.getFirewallFilters();
        const events = this.sanitizationLogService.getFilteredEvents(filters);
        const firewallAggregates = this.sanitizationLogService.getAggregates(filters);
        const granularity: TimeSeriesGranularity =
          filters.timeRange === "hour" || filters.timeRange === "24h" ? "hour" : "day";
        const timeSeriesData = this.sanitizationLogService.getTimeSeriesData(filters, granularity);

        firewallData = {
          mode: this.firewallMode,
          events,
          filters,
          aggregates: firewallAggregates,
          timeSeriesData,
          granularity,
        };
      }

      // Get project board data
      const projectBoardData = this.state.getProjectBoardData();

      const htmlGenStart = performance.now();

      const appliedCategories = this.getAppliedCategories();

      // Capture scroll position to restore after full re-render (Issue #923)
      const scrollYToRestore = this.savedScrollY;
      this.savedScrollY = undefined;

      const ptcMetricsData = this.getPtcMetricsData(fullHistory);

      // Compute adapter status data (Issue #1056)
      const adapterStatusData = this.getAdapterStatusData();

      // Issue #3218 — mode-aware data for header chip, cost rollup, stall table.
      const { perModeRollup, budgetVsActual: budgetVsActualStats } = this.getAnalyticsInputs();
      const stallThresholdRows = this.buildStallThresholdRows();
      const modeMismatchAdvisory = this.computeModeMismatchAdvisory();
      // Issue #3276 — cost cap tightness warning rows
      const costCapWarningRows = this.getCostCapWarningRows();

      const html = getDashboardHtml(
        this.panel.webview,
        currentRun,
        history,
        aggregates,
        timeSavingsConfig,
        this.currentScope,
        firewallData,
        projectBoardData,
        this.healthWidgetData,
        this.modelRoutingMetrics,
        appliedCategories,
        this.costSummary,
        this.costHistory,
        this.costEstimate,
        { totalCount: historyPage.total, hasMore: historyPage.hasMore },
        ptcMetricsData,
        adapterStatusData,
        this.healthCheckReport,
        this.state.getCurrentRunBacktracks(),
        this.state.getCurrentRunModelEscalations(),
        this.getUsageLimitsData(),
        this.activeTab,
        this.getPlatformQuotaData(),
        this.auditLogData,
        this.discoveryActivityData,
        this.buildPipelineSlotsView(),
        this.currentModeFilter,
        perModeRollup,
        stallThresholdRows,
        modeMismatchAdvisory,
        costCapWarningRows,
        budgetVsActualStats,
        this.platformCostData,
        this.costDateRange,
        this.healthAnalyticsData,
        this.healthAnalyticsFetchedAt,
        this.runsData,
        this.trendsData,
        this.complianceData,
        this.retentionIntegrityData,
        this.dependabotData,
        this.getUsagePanelState(),
        this.state.getHistoryLoadFailure()
      );

      // What the new document draws for each change-tracked section (#3984).
      const shownSections = this.buildChangeTrackedSections(currentRun, appliedCategories);

      // The new document has not loaded yet: hold activateTab posts (#3025)
      // and later renders (#3984) until it reports in. Set only once the html
      // and its sections are built, so a throwing build leaves the gate as it was.
      this.webviewLoaded = false;
      this.htmlAssignmentsThisPanel++;
      this.panel.webview.html = html;
      this.renderedWithRun = !!currentRun;
      this.sectionHtmlShown = shownSections;
      this.armLoadGateTimer();

      // Restore scroll position if we had one saved (Issue #923)
      if (scrollYToRestore !== undefined && scrollYToRestore > 0) {
        this.panel.webview.postMessage({
          type: "restoreScrollPosition",
          scrollY: scrollYToRestore,
        });
      }

      const htmlGenMs = performance.now() - htmlGenStart;
      const totalMs = performance.now() - renderStart;

      this.logger.debug("renderPanel:complete (no Chart.js)", {
        renderId,
        dataGatherMs: Math.round(dataGatherMs * 100) / 100,
        htmlGenMs: Math.round(htmlGenMs * 100) / 100,
        totalMs: Math.round(totalMs * 100) / 100,
        historyLength: history.length,
        hasCurrentRun: !!currentRun,
        hasFirewall: !!firewallData,
        stageCount: currentRun?.stages.length ?? 0,
        hasHealth: !!this.healthWidgetData,
        scrollRestored: scrollYToRestore !== undefined && scrollYToRestore > 0,
      });
    } finally {
      this.renderInProgress = false;
    }
  }

  /**
   * Post incremental DOM updates via postMessage (Issue #923).
   *
   * Instead of replacing the entire HTML document (which destroys scroll position),
   * this method sends section-level HTML updates to the webview. The webview's
   * message handler patches only the targeted DOM sections via innerHTML.
   *
   * Uses the same renderInProgress guard and debounce as renderPanel(), and
   * the same load gate (#3984): a post to a loading document is lost.
   */
  private postIncrementalUpdate(bypassLoadGate = false): void {
    if (!this.panel) return;

    if (!bypassLoadGate && this.awaitingDocumentLoad()) {
      this.deferUntilLoad("incremental");
      return;
    }

    if (this.renderInProgress) {
      this.logger.debug("postIncrementalUpdate:skipped (render in progress)", {
        trigger: this.lastUpdateTrigger,
      });
      this.updatePanelTimer = setTimeout(() => this.postIncrementalUpdate(), Dashboard.DEBOUNCE_MS);
      return;
    }

    this.renderInProgress = true;
    const renderId = ++this.renderCounter;
    const renderStart = performance.now();

    this.logger.debug("postIncrementalUpdate:start", {
      renderId,
      trigger: this.lastUpdateTrigger,
    });

    try {
      this.state.markRefreshed();

      const currentRun = this.state.getCurrentRun();
      const history = this.state.getHistory();
      const aggregates = this.state.getAggregates(this.currentScope);
      const timeSavingsConfig = this.state.getTimeSavingsConfig();
      const displayRun = currentRun || (history.length > 0 ? history[0] : null);
      const { perModeRollup, budgetVsActual } = this.getAnalyticsInputs();

      // Send incremental updates for each section
      if (currentRun) {
        this.panel.webview.postMessage({
          type: "incrementalUpdate",
          section: "pipeline-progress",
          html: getPipelineProgressSectionHtml(
            currentRun,
            this.state.getCurrentRunBacktracks(),
            this.state.getCurrentRunModelEscalations()
          ),
        });
      }

      this.panel.webview.postMessage({
        type: "incrementalUpdate",
        section: "pipeline-slots",
        html: getPipelineSlotsSectionHtml(this.buildPipelineSlotsView()),
      });

      // The project board and the background-data widgets are redrawn here
      // too: stage completions and the refreshes show() starts change their
      // data, and none of them causes a full render (#3984). Each is posted
      // only when it changed, so its controls are not recreated on every event.
      for (const [section, html] of this.buildChangeTrackedSections(
        currentRun,
        this.getAppliedCategories()
      )) {
        this.postSectionIfChanged(section, html);
      }

      this.panel.webview.postMessage({
        type: "incrementalUpdate",
        section: "summary-cards",
        html: getSummaryCardsSectionHtml(aggregates, this.currentScope),
      });

      this.panel.webview.postMessage({
        type: "incrementalUpdate",
        section: "analytics",
        // The section's content, with what the full render passes (#3984).
        html: getAnalyticsSectionContentHtml(
          this.costSummary,
          this.costHistory ?? [],
          displayRun,
          timeSavingsConfig,
          aggregates.stageAverages,
          history,
          aggregates.costPerIssue ?? [],
          this.getPtcMetricsData(history),
          perModeRollup,
          this.currentModeFilter,
          this.buildStallThresholdRows(),
          this.getCostCapWarningRows(),
          budgetVsActual
        ),
      });

      // Request scroll position so it's available if a full re-render follows (Issue #923)
      this.panel.webview.postMessage({ type: "requestScrollPosition" });

      const totalMs = performance.now() - renderStart;
      this.logger.debug("postIncrementalUpdate:complete", {
        renderId,
        totalMs: Math.round(totalMs * 100) / 100,
        hasCurrentRun: !!currentRun,
      });
    } finally {
      this.renderInProgress = false;
    }
  }

  /**
   * The change-tracked incremental sections and the markup each would draw now
   * (#3984), built with the arguments {@link renderPanel} passes. The cost
   * estimate is drawn only with a current run; without one the document shows
   * nothing for it, so an absent run is recorded as empty markup.
   */
  private buildChangeTrackedSections(
    currentRun: ReturnType<DashboardState["getCurrentRun"]>,
    appliedCategories: string[]
  ): Map<string, string> {
    // Each source is replaced, never edited in place, when it changes, so a
    // reference comparison detects every change (#4001).
    const projectBoard = this.state.getProjectBoardData();
    const health = this.healthWidgetData;
    // NUL cannot occur in a category name, so the joined key is unambiguous.
    const categories = appliedCategories.join("\u0000");
    const routing = this.modelRoutingMetrics ?? null;
    const quota = this.getPlatformQuotaData() ?? null;
    const discovery = this.discoveryActivityData ?? null;
    const hasRun = !!currentRun;
    const estimate = this.costEstimate ?? null;
    return new Map<string, string>([
      [
        "project-board",
        this.memoSection("project-board", [projectBoard], () =>
          getProjectBoardWidgetHtml(projectBoard)
        ),
      ],
      [
        "health-widget",
        this.memoSection("health-widget", [health, categories], () =>
          health ? getHealthWidgetHtml(health, false, appliedCategories) : ""
        ),
      ],
      [
        "model-routing",
        this.memoSection("model-routing", [routing], () => getModelRoutingWidgetHtml(routing)),
      ],
      [
        "platform-quota",
        this.memoSection("platform-quota", [quota], () => getPlatformQuotaSectionHtml(quota)),
      ],
      [
        "discovery",
        this.memoSection("discovery", [discovery], () => getDiscoveryTabHtml(discovery)),
      ],
      [
        "cost-estimate",
        this.memoSection("cost-estimate", [hasRun, estimate], () =>
          hasRun ? getCostEstimateWidgetHtml(estimate) : ""
        ),
      ],
    ]);
  }

  /** The section's last markup when its inputs are unchanged, else a fresh build (#4001). */
  private memoSection(section: string, inputs: readonly unknown[], build: () => string): string {
    const hit = this.sectionMemo.get(section);
    if (
      hit &&
      hit.inputs.length === inputs.length &&
      hit.inputs.every((value, i) => Object.is(value, inputs[i]))
    ) {
      return hit.html;
    }
    const html = build();
    this.sectionMemo.set(section, { inputs, html });
    return html;
  }

  /**
   * The per-mode rollup and budget-vs-actual stats, recomputed only when the
   * history changed (#4001). Budgets are the constant size-aware defaults, so
   * history is their only input.
   */
  private getAnalyticsInputs(): AnalyticsInputs {
    const historyVersion = this.state.getHistoryVersion();
    if (this.analyticsMemo?.historyVersion !== historyVersion) {
      this.analyticsMemo = {
        historyVersion,
        perModeRollup: this.computePerModeRollup(),
        budgetVsActual: this.computeBudgetVsActualStats(),
      };
    }
    return this.analyticsMemo;
  }

  /**
   * Cost-cap rows, rebuilt only when the history (stage medians), the config
   * or the workspace changed (#4001): building them reads the config per stage.
   */
  private getCostCapWarningRows(): CostCapWarningRow[] {
    const historyVersion = this.state.getHistoryVersion();
    const memo = this.costCapMemo;
    if (
      memo &&
      memo.historyVersion === historyVersion &&
      memo.configGeneration === this.configGeneration &&
      memo.workspaceRoot === this.workspaceRoot
    ) {
      return memo.rows;
    }
    const rows = this.buildCostCapWarningRows();
    this.costCapMemo = {
      historyVersion,
      configGeneration: this.configGeneration,
      workspaceRoot: this.workspaceRoot,
      rows,
    };
    return rows;
  }

  /** Post a section only when its markup differs from what the document shows (#3984). */
  private postSectionIfChanged(section: string, html: string): void {
    if (!this.panel || this.sectionHtmlShown.get(section) === html) return;
    this.sectionHtmlShown.set(section, html);
    this.panel.webview.postMessage({ type: "incrementalUpdate", section, html });
  }

  /** In-memory and persisted applied recommendation categories, merged (Issue #787). */
  private getAppliedCategories(): string[] {
    return [
      ...new Set([
        ...(this.recommendationApplier?.getAppliedCategories() ?? []),
        ...this.state.getAppliedRecommendations(),
      ]),
    ];
  }

  /** PTC metrics from the most recent history record, if it has any (Issue #1071). */
  private getPtcMetricsData(
    fullHistory: ReturnType<DashboardState["getHistory"]>
  ): PTCMetricsDisplayData | null {
    if (fullHistory.length === 0) return null;
    const pm = (fullHistory[0] as { tokens?: { ptc_metrics?: Record<string, number> } }).tokens
      ?.ptc_metrics;
    if (!pm) return null;
    return {
      totalToolCalls: pm.total_tool_calls ?? 0,
      programmaticCalls: pm.programmatic_calls ?? 0,
      directCalls: pm.direct_calls ?? 0,
      programmaticRatio: pm.programmatic_ratio ?? 0,
      estimatedTokensSaved: pm.estimated_tokens_saved ?? 0,
      codeExecutionCount: pm.code_execution_count ?? 0,
      containerReuseCount: pm.container_reuse_count ?? 0,
    };
  }

  /**
   * Handle messages from the WebView
   */
  private async handleMessage(raw: unknown): Promise<void> {
    // The webview is an untrusted boundary: validate the fields of each
    // message type before acting, and drop anything that fails.
    const check = checkDashboardMessage(raw);
    if (!check.ok) {
      this.logger.warn("dashboard:message-dropped", { reason: check.reason, type: check.type });
      return;
    }
    const message = check.message;
    switch (message.type) {
      case "refresh":
        // Reset pagination on refresh (Issue #983)
        this.historyDisplayCount = this.state.getHistoryPageSize();
        // Refresh ALL widget data (Issue #639). The health widget and the cost
        // summary read the in-memory history, so they wait for the history
        // load; computing them alongside it read the history as it was before
        // the load and showed the empty-health placeholder beside populated
        // history until a second refresh (#2274). The board and the routing
        // metrics read their own sources and run alongside.
        await Promise.all([
          this.refreshProjectBoardData(),
          this.refreshModelRoutingMetrics(),
          this.state
            .backfillFromPipelineArtifacts()
            .then(() => this.refreshHistoryDerivedWidgets()),
        ]);
        // Re-initialize firewall data if service is available
        if (this.sanitizationLogService) {
          await Promise.all([this.sanitizationLogService.initialize(), this.refreshFirewallMode()]);
        }
        this.updatePanel("msg:refresh");
        break;

      case "resetUsageCounter":
        // Issue #1333 — triggered by the Reset Counter button in the Usage & Limits section
        vscode.commands.executeCommand("nightgauge.resetUsageCounter");
        this.updatePanel("msg:resetUsageCounter");
        break;

      case "openSlotOutput":
        // Pipeline Slots card click — reveal the per-slot output channel
        vscode.commands.executeCommand("nightgauge-pipeline.showSlotOutput", {
          slotIndex: message.slotIndex,
        });
        break;

      case "export":
        this.handleExport(message.format, message.target);
        break;

      case "selectRun":
        this.handleSelectRun(message.issueNumber, message);
        break;

      case "loadRunDetails":
        await this.handleLoadRunDetails(message.issueNumber, message);
        break;

      case "setScope":
        this.currentScope = message.scope;
        this.historyDisplayCount = this.state.getHistoryPageSize();
        this.updatePanel("msg:setScope");
        break;

      case "setModeFilter":
        // Issue #3218 — mode-filter chip in dashboard header. Default `"all"`
        // preserves existing behavior; concrete modes scope cost rollup,
        // per-mode card, and the active-mode badge in the stall threshold table.
        this.currentModeFilter = message.mode;
        this.updatePanel("msg:setModeFilter");
        break;

      case "loadMoreHistory":
        this.historyDisplayCount += this.state.getHistoryPageSize();
        this.updatePanel("msg:loadMoreHistory");
        break;

      case "firewallFilter":
        this.handleFirewallFilter(message.filter, message.value);
        break;

      case "firewallResetFilters":
        this.state.resetFirewallFilters();
        this.updatePanel("msg:firewallResetFilters");
        break;

      case "refreshProjectBoard":
        await this.refreshProjectBoardData();
        this.updatePanel("msg:refreshProjectBoard");
        break;

      case "healthToggle":
        // Health widget collapse/expand toggle (Issue #655)
        // Persist state so widget remembers collapse across refreshes
        break;

      case "healthTrendRange": {
        // User changed the health trend range selector
        const validRanges = ["24h", "7d", "30d", "90d"];
        if (validRanges.includes(message.range)) {
          this.healthTrendRange = message.range as import("./HealthWidgetTypes").TrendRange;
          // Capture scroll position before the full re-render so the user
          // doesn't lose their place when the page rebuilds (Issue #923).
          if (this.panel) {
            this.panel.webview.postMessage({ type: "requestScrollPosition" });
            // Brief delay to let the webview respond with scroll position
            await new Promise((resolve) => setTimeout(resolve, 50));
          }
          await this.refreshHealthWidgetData();
          this.updatePanel("msg:healthTrendRange");
        }
        break;
      }

      case "applyRecommendation":
        // Apply a recommendation config patch (Issue #787)
        if (this.recommendationApplier) {
          // Apply only a config patch the host is currently showing, with the
          // host's own suggested value; the webview names which one.
          const recommendation = this.healthWidgetData?.recommendations.find(
            (r) =>
              r.category === message.category &&
              r.action?.type === "config-patch" &&
              r.action.configPath === message.configPath
          );
          if (!recommendation?.action) {
            this.logger.warn("dashboard:recommendation-refused", { category: message.category });
            break;
          }
          const applyResult = await this.recommendationApplier.apply(
            recommendation.category,
            recommendation.action.configPath,
            recommendation.action.suggestedValue
          );
          if (applyResult.success) {
            await this.state.addAppliedRecommendation(message.category);
            vscode.window.showInformationMessage(
              `Applied recommendation: ${message.category}. You can revert within 30 seconds.`
            );
          } else {
            vscode.window.showErrorMessage(`Failed to apply recommendation: ${applyResult.error}`);
          }
          this.updatePanel("msg:applyRecommendation");
        }
        break;

      case "revertRecommendation":
        // Revert a previously applied recommendation (Issue #787)
        if (this.recommendationApplier) {
          const revertResult = await this.recommendationApplier.revert(message.category);
          if (revertResult.success) {
            await this.state.removeAppliedRecommendation(message.category);
            vscode.window.showInformationMessage(`Reverted recommendation: ${message.category}`);
          } else {
            vscode.window.showErrorMessage(`Failed to revert: ${revertResult.error}`);
          }
          this.updatePanel("msg:revertRecommendation");
        }
        break;

      case "exportAnalytics":
        this.handleExportAnalytics(message.format, message.dateRange);
        break;

      case "executeCommand":
        // Only the exact commands the Dashboard renders a button for.
        if (DASHBOARD_EXECUTABLE_COMMANDS.includes(message.command)) {
          vscode.commands.executeCommand(message.command);
        }
        break;

      case "selectTab": {
        // The webview reports its active tab so the next server-side render
        // pre-renders the right one.
        // The allowlist is DashboardHtml.ts's VALID_TABS — the same list the tab
        // bar renders from. A local copy lived here until #776 and had drifted a
        // tab short of the bar ("epics"), so the tab the user clicked was
        // silently dropped and the next re-render pre-rendered the stale one.
        if ((VALID_TABS as readonly string[]).includes(message.tab)) {
          this.activeTab = message.tab;
          // Lazy-load audit data on first tab activation (ADR-001)
          if (message.tab === "audit" && this.auditLogData === null) {
            this.refreshAuditLogData().catch(() => {});
          }
          // Lazy-load discovery data on first tab activation (Issue #2434)
          // Only load when null — prevents duplicate fetches on re-click (Issue #2582)
          if (message.tab === "discovery" && this.discoveryActivityData === null) {
            this.refreshDiscoveryActivityData().catch(() => {});
          }
          // Lazy-load cost analytics on first activation (Issue #3317)
          if (message.tab === "cost" && this.platformCostData === null) {
            this.refreshCostData().catch(() => {});
          }
          // Lazy-load health analytics on first activation (Issue #3318)
          if (message.tab === "health" && this.healthAnalyticsData === null) {
            this.refreshHealthAnalyticsData().catch(() => {});
          }
          // Lazy-load runs data on first activation (Issue #3319)
          if (message.tab === "runs" && this.runsData === null) {
            this.refreshRunsData().catch(() => {});
          }
          // Lazy-load trends data on first activation (Issue #3320)
          if (message.tab === "trends" && this.trendsData === null) {
            this.fetchTrendsData().catch(() => {});
          }
          // Lazy-load compliance data on first activation (Issue #3322)
          if (message.tab === "compliance" && this.complianceData === null) {
            this.refreshComplianceData().catch(() => {});
          }
          // Lazy-load retention & integrity data on first audit tab activation (Issue #3323)
          if (message.tab === "audit" && this.retentionIntegrityData === null) {
            this.refreshRetentionData().catch(() => {});
          }
          // Lazy-load dependabot PRs on first activation (Issue #3116)
          if (message.tab === "dependencies" && this.dependabotData === null) {
            this.refreshDependabotData().catch(() => {});
          }
        }
        break;
      }

      case "auditFilter":
        this.refreshAuditLogData(message.filters, 0).catch(() => {});
        break;

      case "auditPageChange":
        this.refreshAuditLogData(this.auditFilters, message.page).catch(() => {});
        break;

      case "auditExportCsv":
        this.exportAuditCsv(message.filters).catch(() => {});
        break;

      case "auditRefresh":
        this.refreshAuditLogData().catch(() => {});
        break;

      case "auditRetry":
        // Re-attempt platform fetch; LocalAuditFallbackService activates automatically on failure
        this.auditLogData = this.auditLogData ? { ...this.auditLogData, isLoading: true } : null;
        this.updatePanel("auditRetry");
        this.refreshAuditLogData(this.auditFilters, this.auditLogData?.pagination.page ?? 0).catch(
          () => {}
        );
        break;

      case "auditResetFilters":
        this.auditFilters = getDefaultAuditFilters();
        this.refreshAuditLogData(this.auditFilters, 0).catch(() => {});
        break;

      case "discoveryRefresh":
        this.refreshDiscoveryActivityData().catch(() => {});
        break;

      case "costDateRangeChange":
        if (this.platformRefreshesInFlight.has("cost")) {
          if (message.range !== this.costDateRange) {
            this.pendingPlatformRefreshMessages.set("cost", message);
          } else {
            this.pendingPlatformRefreshMessages.delete("cost");
          }
          break;
        }
        this.costDateRange = message.range;
        this.refreshCostData().catch(() => {});
        break;

      case "healthRefresh":
        if (this.platformRefreshesInFlight.has("health")) break;
        this.refreshHealthAnalyticsData().catch(() => {});
        break;

      case "runsPageChange": {
        if (this.deferPlatformRefreshMessage("runs", message)) break;
        const targetPage = message.page;
        const cursor = targetPage > 0 ? this.runsPagination.cursorStack[targetPage] : undefined;
        this.runsPagination = { ...this.runsPagination, page: targetPage };
        this.refreshRunsData(cursor).catch(() => {});
        break;
      }

      case "runsExportCsv":
        this.exportRunsCsv().catch(() => {});
        break;

      case "runsRefresh":
        if (this.platformRefreshesInFlight.has("runs")) break;
        this.runsData = null;
        this.runsPagination = getDefaultRunsPagination();
        this.refreshRunsData().catch(() => {});
        break;

      case "trendsDateRangeChange":
        if (this.platformRefreshesInFlight.has("trends")) {
          if (message.range !== this.trendsDateRange) {
            this.pendingPlatformRefreshMessages.set("trends", message);
          } else {
            this.pendingPlatformRefreshMessages.delete("trends");
          }
          break;
        }
        if (message.range === "30d" || message.range === "90d" || message.range === "180d") {
          this.trendsDateRange = message.range;
          this.trendsData = null;
          this.fetchTrendsData().catch(() => {});
        }
        break;

      case "trendsRefresh":
        if (this.platformRefreshesInFlight.has("trends")) break;
        this.trendsData = null;
        this.fetchTrendsData().catch(() => {});
        break;

      case "complianceRefresh":
        if (this.platformRefreshesInFlight.has("compliance")) break;
        this.complianceData = null;
        this.refreshComplianceData().catch(() => {});
        break;

      case "complianceGenerateReport":
        this.generateComplianceReport(
          message.reportType,
          message.startDate,
          message.endDate,
          message.format
        ).catch(() => {});
        break;

      case "complianceDownloadReport":
        this.downloadComplianceReport(message.reportId).catch(() => {});
        break;

      case "retentionRefresh":
        this.refreshRetentionData().catch(() => {});
        break;

      case "retentionUpdate":
        this.updateRetention(message.retentionDays).catch(() => {});
        break;

      case "retentionVerifyIntegrity":
        this.verifyIntegrity(message.windowDays).catch(() => {});
        break;

      case "dependabotRefresh":
        this.dependabotData = null;
        this.dependabotService?.invalidate();
        this.refreshDependabotData().catch(() => {});
        break;

      case "mergeDependabotPR":
        this.mergeDependabotPR(message.prNodeId).catch(() => {});
        break;

      case "signInWithPlatform":
        await vscode.commands.executeCommand("nightgauge.signIn");
        break;

      case "openInBrowser": {
        const tab = typeof message.tab === "string" ? message.tab : undefined;
        await vscode.commands.executeCommand("nightgauge.openCurrentTabInBrowser", tab);
        break;
      }

      case "scrollPosition":
        // Webview reports its scroll position before a full re-render (Issue #923)
        if (Number.isFinite(message.scrollY) && message.scrollY >= 0) {
          this.savedScrollY = message.scrollY;
        }
        break;

      default:
        // checkDashboardMessage only passes known types; a type that reaches
        // here has a validator but no handler, so it is logged and dropped.
        this.logger.warn("dashboard:message-unhandled", {
          type: (message as { type: string }).type,
        });
        break;
    }
  }

  /**
   * Handle firewall filter changes
   * @see Issue #387 - Prompt Injection Firewall Dashboard
   */
  private handleFirewallFilter(
    filter: "eventType" | "category" | "timeRange" | "search",
    value: SanitizationEventType[] | SanitizationCategory[] | TimeRangeFilter | string
  ): void {
    const currentFilters = this.state.getFirewallFilters();

    switch (filter) {
      case "eventType":
        this.state.setFirewallFilters({
          ...currentFilters,
          eventTypes: value as SanitizationEventType[],
        });
        break;
      case "category":
        this.state.setFirewallFilters({
          ...currentFilters,
          categories: value as SanitizationCategory[],
        });
        break;
      case "timeRange":
        this.state.setFirewallFilters({
          ...currentFilters,
          timeRange: value as TimeRangeFilter,
        });
        break;
      case "search":
        this.state.setFirewallFilters({
          ...currentFilters,
          searchText: value as string,
        });
        break;
    }

    this.updatePanel("msg:firewallFilter");
  }

  /**
   * Handle export request
   */
  private async handleExport(
    format: "json" | "csv",
    target: "current" | HistoricalRunTarget
  ): Promise<void> {
    // Get the run to export
    let run = this.state.getCurrentRun();
    if (target !== "current") {
      run = this.state.getHistoryRun(target.issueNumber, target) || null;
    }

    if (!run) {
      vscode.window.showWarningMessage("No pipeline data to export.");
      return;
    }

    // For history runs, enrich stage token data from the full JSONL record (#2794).
    // History runs loaded from the TelemetryStore index lack per-stage tokenUsage,
    // causing zero values in exported CSV stage rows. The full JSONL record has the
    // per_stage breakdown needed to populate each stage's token/cost columns.
    if (target !== "current" && this.workspaceRoot) {
      const store = this.state.getTelemetryStore();
      if (store) {
        const fullRecord = await store.getRunRecord(run.issueNumber, target);
        if (fullRecord?.tokens?.per_stage) {
          const perStage = fullRecord.tokens.per_stage;
          const startedAt = run.startedAt;
          run = {
            ...run,
            stages: run.stages.map((stage) => {
              if (stage.tokenUsage) return stage;
              const st = perStage[stage.stage as keyof typeof perStage];
              if (!st) return stage;
              return {
                ...stage,
                tokenUsage: {
                  stage: stage.stage,
                  inputTokens: st.input,
                  outputTokens: st.output,
                  cacheReadTokens: st.cache_read,
                  cacheCreationTokens: st.cache_creation,
                  costUsd: st.cost_usd,
                  timestamp: startedAt,
                  model: st.model,
                  cacheHitRate: st.cache_hit_rate,
                },
              };
            }),
          };
        }
      }
    }

    // Generate export content
    const content = format === "json" ? this.state.exportAsJson(run) : this.state.exportAsCsv(run);

    const extension = format === "json" ? "json" : "csv";
    const filename = `pipeline-${run.issueNumber}.${extension}`;

    // Create a data URI and download
    const uri = await vscode.window.showSaveDialog({
      defaultUri: vscode.Uri.file(filename),
      filters: {
        [format.toUpperCase()]: [extension],
      },
    });

    if (uri) {
      await vscode.workspace.fs.writeFile(uri, Buffer.from(content, "utf-8"));
      vscode.window.showInformationMessage(`Exported to ${uri.fsPath}`);
    }
  }

  /**
   * Handle export analytics request from dashboard UI (Issue #1010)
   */
  private async handleExportAnalytics(
    format: ExportFormat,
    dateRange: "last7" | "last30" | "all"
  ): Promise<void> {
    if (!this.workspaceRoot) {
      vscode.window.showWarningMessage("No workspace root available.");
      return;
    }

    try {
      // Resolve date range
      let records;
      if (dateRange === "all") {
        records = await ExecutionHistoryReader.readAll(this.workspaceRoot);
      } else {
        const end = new Date();
        const start = new Date();
        start.setDate(start.getDate() - (dateRange === "last7" ? 7 : 30));
        records = await ExecutionHistoryReader.readDateRange(this.workspaceRoot, start, end);
      }

      if (records.length === 0) {
        vscode.window.showWarningMessage("No telemetry records found for the selected date range.");
        return;
      }

      // Convert to export format
      let content: string;
      switch (format) {
        case "json":
          content = exportAsJson(records);
          break;
        case "csv-runs":
          content = exportAsCsvRuns(records);
          break;
        case "csv-stages":
          content = exportAsCsvStages(records);
          break;
      }

      const ext = format === "json" ? "json" : "csv";
      const defaultName = `telemetry-export.${ext}`;

      const uri = await vscode.window.showSaveDialog({
        defaultUri: vscode.Uri.file(defaultName),
        filters: { [ext.toUpperCase()]: [ext] },
      });

      if (uri) {
        await vscode.workspace.fs.writeFile(uri, Buffer.from(content, "utf-8"));
        vscode.window.showInformationMessage(`Exported ${records.length} records to ${uri.fsPath}`);
      }
    } catch (error) {
      const msg = error instanceof Error ? error.message : "Unknown error";
      vscode.window.showErrorMessage(`Failed to export analytics: ${msg}`);
    }
  }

  /**
   * Handle history run selection — updates Analytics tab to show selected run's data.
   * @see Issue #2580 - Fix Analytics tab always showing most recent run
   */
  private handleSelectRun(issueNumber: number, identity?: HistoricalRunIdentity): void {
    const run = this.state.getHistoryRun(issueNumber, identity);
    if (run) {
      this.selectedRunIssueNumber = issueNumber;
      this.selectedRunId = run.runId ?? null;
      this.selectedRunStartedAt = run.startedAt.toISOString();
      this.refreshCostSummary().then(() => {
        this.updatePanel("msg:selectRun");
      });
    }
  }

  /**
   * Load full run details (tool calls) on-demand from JSONL (Issue #1032).
   */
  private async handleLoadRunDetails(
    issueNumber: number,
    identity?: HistoricalRunIdentity
  ): Promise<void> {
    const store = this.state.getTelemetryStore();
    if (!store) {
      this.logger.warn("handleLoadRunDetails: TelemetryStore not available");
      return;
    }

    try {
      const record = await store.getRunRecord(issueNumber, identity);
      const toolCalls: ToolCallEntry[] = (record?.tool_calls ?? []).map((tc) => ({
        tool: tc.tool,
        target: tc.target ?? "",
        timestamp: tc.timestamp ? new Date(tc.timestamp) : new Date(),
        durationMs: tc.duration_ms,
        args: tc.args,
        result: tc.result,
        error: tc.error,
      }));

      this.state.updateRunToolCalls(issueNumber, toolCalls, identity);

      // Send incremental update to replace the tool calls section
      if (this.panel) {
        this.panel.webview.postMessage({
          type: "incrementalUpdate",
          section: "tool-calls",
          html: getToolCallsHtml(toolCalls),
        });
      }
    } catch (error) {
      this.logger.warn("handleLoadRunDetails: failed to load", {
        issueNumber,
        identity,
        error,
      });
    }
  }

  /**
   * Re-fetch run details after pipeline completes to refresh final token counts (#3714).
   */
  private async refreshRunDetailSnapshot(): Promise<void> {
    if (this.selectedRunIssueNumber === null) return;
    await this.handleLoadRunDetails(this.selectedRunIssueNumber, this.selectedRunIdentity());
  }

  /**
   * Handle panel closed by user.
   *
   * Panel teardown only. This used to call the service-lifetime `dispose()`,
   * which took the diagnostic logger, the recommendation applier and the
   * NightgaugeYaml service down with the tab — and since Dashboard is a singleton
   * captured by the `nightgauge.showDashboard` closure, the next invocation ran
   * `show()` against a gutted object (#809).
   */
  private handlePanelClosed(): void {
    this.panel = undefined;
    this.disposePanelScoped();
  }

  /**
   * Release everything that belongs to the panel that just went away.
   *
   * Safe to call with no panel, and safe to call twice: every timer handle is
   * cleared to undefined and the disposable array is drained, so `dispose()`
   * calling this after a close is a no-op rather than a double-dispose.
   *
   * `slotsTracker` is deliberately NOT here. It is constructed once in the
   * constructor and accumulates per-issue runtime state the next panel needs;
   * only the TICKER that pushes its state into a webview is panel-scoped.
   */
  private disposePanelScoped(): void {
    this.webviewLoaded = false;
    this.pendingActivateTabs = [];
    this.htmlAssignmentsThisPanel = 0;
    this.renderedWithRun = undefined;
    this.pendingFullRender = false;
    this.renderDeferredUntilLoad = false;
    this.incrementalDeferredUntilLoad = false;
    this.loadGateForcedRender = false;
    this.sectionHtmlShown.clear();
    this.clearLoadGateTimer();
    if (this.updatePanelTimer) {
      clearTimeout(this.updatePanelTimer);
      this.updatePanelTimer = undefined;
    }
    if (this._epicRefreshTimer !== null) {
      clearTimeout(this._epicRefreshTimer);
      this._epicRefreshTimer = null;
    }
    this.stopCompliancePolling();
    this.stopSlotsTicker();

    while (this.panelDisposables.length) {
      this.panelDisposables.pop()?.dispose();
    }
  }

  /**
   * Start a new pipeline run (call this from runPipeline command)
   */
  startRun(issueNumber: number, title: string, branch: string): void {
    this.state.startRun(issueNumber, title, branch);
    if (this.panel) {
      this.updatePanel("startRun");
    }
  }

  /**
   * Record a tool call (can be called from orchestrator hooks)
   */
  recordToolCall(entry: ToolCallEntry): void {
    this.state.addToolCall(entry);
    if (this.panel) {
      this.updatePanel("recordToolCall");
    }
  }

  /**
   * Mark current run as failed
   */
  async failRun(): Promise<void> {
    await this.state.failRun();
    if (this.panel) {
      this.updatePanel("failRun");
    }
  }

  /**
   * Mark current run as cancelled
   */
  async cancelRun(): Promise<void> {
    await this.state.cancelRun();
    if (this.panel) {
      this.updatePanel("cancelRun");
    }
  }

  /**
   * Reset session metrics to midnight of current day
   */
  async resetSession(): Promise<void> {
    await this.state.resetSession();
    if (this.panel) {
      this.updatePanel("resetSession");
    }
  }

  /**
   * Refresh project board data from GitHub
   * @see Issue #134 - Project Board Dashboard Widget
   */
  async refreshProjectBoardData(): Promise<void> {
    if (!this.projectBoardService || !this.workspaceRoot) {
      this.state.setProjectBoardData({
        statusCounts: {
          ready: 0,
          inProgress: 0,
          inReview: 0,
          done: 0,
          backlog: 0,
        },
        topReadyIssues: [],
        currentSprint: null,
        lastRefreshed: new Date(),
        projectUrl: null,
        isConfigured: false,
        loadingState: "loaded",
      });
      return;
    }

    // Prevent overlapping refreshes: if one is already running, skip (Issue #1233)
    if (this.boardRefreshInProgress) {
      return;
    }
    this.boardRefreshInProgress = true;

    // Publish a `loading` state immediately so the widget can show "Loading…"
    // on first dashboard open instead of a frozen 0/0/0/0. We preserve any
    // previously-fetched counts to avoid the widget visually "resetting" on
    // every manual refresh.
    const prior = this.state.getProjectBoardData();
    this.state.setProjectBoardData({
      statusCounts: prior?.statusCounts ?? {
        ready: 0,
        inProgress: 0,
        inReview: 0,
        done: 0,
        backlog: 0,
      },
      topReadyIssues: prior?.topReadyIssues ?? [],
      currentSprint: prior?.currentSprint ?? null,
      lastRefreshed: prior?.lastRefreshed ?? new Date(),
      projectUrl: prior?.projectUrl ?? null,
      isConfigured: true,
      loadingState: "loading",
      diagnostics: prior?.diagnostics,
      projects: prior?.projects,
      selectedProject: prior?.selectedProject,
      multiProjectMode: prior?.multiProjectMode,
    });

    try {
      const config = this.state.getProjectBoardConfig();

      // Single prefetch populates allItemsCache (force=true bypasses TTL without
      // destroying cache). Dashboard then derives all 5 status columns from the
      // warm cache — eliminating 4 redundant API round-trips (Issue #1233).
      await this.projectBoardService.prefetchAllItems({ force: true });

      // prefetchAllItems() swallows IPC errors (existing contract for tree
      // providers). Read them through the diagnostic getter so the dashboard
      // widget can surface them instead of silently rendering 0/0/0/0.
      const prefetchError =
        this.projectBoardService instanceof ProjectBoardService
          ? this.projectBoardService.getLastPrefetchError()
          : null;
      if (prefetchError) {
        throw new Error(prefetchError);
      }

      // A skipped prefetch read no board at all. Recording its empty cache as
      // a loaded board is what left the Overview at 0/0/0/0 for good (#2287).
      const skip =
        this.projectBoardService instanceof ProjectBoardService
          ? this.projectBoardService.getLastPrefetchSkip()
          : null;
      if (skip === "config-unresolved") {
        // Unknown, not empty: stay loading, and read again once it resolves.
        this.boardAwaitingConfig = true;
        return;
      }
      this.boardAwaitingConfig = false;
      if (skip === "not-configured") {
        this.state.setProjectBoardData({
          statusCounts: { ready: 0, inProgress: 0, inReview: 0, done: 0, backlog: 0 },
          topReadyIssues: [],
          currentSprint: null,
          lastRefreshed: new Date(),
          projectUrl: null,
          isConfigured: false,
          loadingState: "loaded",
        });
        return;
      }

      const [readyIssues, inProgressIssues, inReviewIssues, doneIssues, backlogIssues] =
        await Promise.all([
          this.projectBoardService.getItemsByStatusFromCache("Ready", "board", "asc"),
          this.projectBoardService.getItemsByStatusFromCache("In progress"),
          this.projectBoardService.getItemsByStatusFromCache("In review"),
          this.projectBoardService.getItemsByStatusFromCache("Done"),
          this.projectBoardService.getItemsByStatusFromCache("Backlog"),
        ]);

      const statusCounts: StatusCounts = {
        ready: readyIssues.length,
        inProgress: inProgressIssues.length,
        inReview: inReviewIssues.length,
        done: doneIssues.length,
        backlog: backlogIssues.length,
      };

      // Get top N ready issues
      const topReadyIssues = readyIssues.slice(0, config.maxReadyIssues).map((issue) => ({
        number: issue.number,
        title: issue.title,
        priority: issue.priority,
        url: issue.url,
      }));

      // Get current sprint
      let currentSprint = null;
      if (this.projectIterationService) {
        try {
          const iterations = await this.projectIterationService.getIterations();
          // Current iteration is the one containing today's date
          const today = new Date();
          currentSprint =
            iterations.find((iter) => {
              const startDate = new Date(iter.startDate);
              const endDate = new Date(startDate);
              endDate.setDate(endDate.getDate() + iter.duration);
              return today >= startDate && today < endDate;
            }) ?? null;
        } catch {
          // Sprint not configured - that's OK
        }
      }

      // Build project URL from workspace config
      let projectUrl: string | null = null;
      try {
        const fs = await import("fs");
        const path = await import("path");
        const { promisify } = await import("util");
        const { exec } = await import("child_process");
        const execAsync = promisify(exec);

        // Read project number from config.yaml
        const configPath = path.join(this.workspaceRoot, ".nightgauge", "nightgauge.yaml");
        const content = await fs.promises.readFile(configPath, "utf-8");
        const numberMatch = content.match(/^\s*number:\s*(\d+)/m);
        const projectNumber = numberMatch ? parseInt(numberMatch[1], 10) : null;

        // Get owner from gh CLI
        const result = await execAsync("gh repo view --json owner -q .owner.login", {
          cwd: this.workspaceRoot,
        });
        const owner = result.stdout.trim();

        if (projectNumber && owner) {
          projectUrl = `https://github.com/orgs/${owner}/projects/${projectNumber}`;
        }
      } catch {
        // Config not available - that's OK
      }

      // Get multi-project info
      // getProjects/getSelectedProject are ProjectBoardService-specific (not on IWorkItemProvider)
      const projects =
        this.projectBoardService instanceof ProjectBoardService
          ? await this.projectBoardService.getProjects()
          : [];
      const multiProjectMode = projects.length > 1;
      const selectedProject =
        this.projectBoardService instanceof ProjectBoardService
          ? this.projectBoardService.getSelectedProject()
          : undefined;

      const diagnostics =
        this.projectBoardService instanceof ProjectBoardService
          ? (this.projectBoardService.getLastPrefetchDiagnostics() ?? undefined)
          : undefined;

      const projectBoardData: ProjectBoardData = {
        statusCounts,
        topReadyIssues,
        currentSprint,
        lastRefreshed: new Date(),
        projectUrl,
        isConfigured: true,
        projects: multiProjectMode ? projects : undefined,
        selectedProject: multiProjectMode ? selectedProject : undefined,
        multiProjectMode,
        loadingState: "loaded",
        diagnostics,
      };

      this.state.setProjectBoardData(projectBoardData);
    } catch (error) {
      const errorMessage = error instanceof Error ? error.message : "Unknown error";

      this.state.setProjectBoardData({
        statusCounts: {
          ready: 0,
          inProgress: 0,
          inReview: 0,
          done: 0,
          backlog: 0,
        },
        topReadyIssues: [],
        currentSprint: null,
        lastRefreshed: new Date(),
        projectUrl: null,
        isConfigured: true,
        error: errorMessage,
        loadingState: "error",
      });
    } finally {
      this.boardRefreshInProgress = false;
      // The config may have resolved while this refresh was in flight, when
      // its event found the refresh busy and did nothing.
      if (
        this.boardAwaitingConfig &&
        this.projectBoardService instanceof ProjectBoardService &&
        this.projectBoardService.getOwner() &&
        this.projectBoardService.getProjectNumber()
      ) {
        this.refreshBoardAwaitingConfig();
      }
    }
  }

  /**
   * Refresh health widget data from DashboardState
   * @see Issue #655 - Pipeline Health Dashboard Widget
   */
  async refreshHealthWidgetData(): Promise<void> {
    try {
      this.healthWidgetData = await this.state.getHealthData(
        this.healthTrendRange,
        this.dependabotData?.data ?? null
      );
    } catch {
      this.healthWidgetData = null;
    }
  }

  /**
   * Refresh model routing metrics from execution history
   * @see Issue #734 - Learning Feedback Loop & Model Routing Report
   */
  async refreshModelRoutingMetrics(): Promise<void> {
    try {
      this.modelRoutingMetrics = await this.state.getModelRoutingMetrics();
    } catch {
      this.modelRoutingMetrics = null;
    }
  }

  /**
   * Refresh cost summary and history for the dashboard widget.
   * When a historical run is selected (Issue #2580), uses that run's data.
   * Cost history (sparkline) always spans all runs regardless of selection.
   * @see Issue #945 - Per-Pipeline Cost Summary
   * @see Issue #2580 - Fix Analytics tab always showing most recent run
   */
  async refreshCostSummary(): Promise<void> {
    try {
      const selectedRun =
        this.selectedRunIssueNumber !== null
          ? this.state.getHistoryRun(this.selectedRunIssueNumber, this.selectedRunIdentity())
          : undefined;
      this.costSummary = await this.state.getPipelineCostSummary(
        selectedRun,
        this.currentModeFilter
      );
      this.costHistory = this.state.getCostHistory(10);
    } catch {
      this.costSummary = null;
      this.costHistory = [];
    }
  }

  /**
   * Refresh pre-run cost estimate from current run's issue metadata.
   *
   * Reads the current pipeline state to extract issue metadata, then
   * computes the cost estimate via DashboardState.computeCostEstimate().
   *
   * @see Issue #948 - Effort-Aware Cost Estimation
   */
  async refreshCostEstimate(): Promise<void> {
    try {
      const currentRun = this.state.getCurrentRun();
      if (currentRun) {
        // If a run is active, compute estimate from its metadata
        const metadata: import("@nightgauge/sdk").IssueMetadata = {
          labels: [],
          title: currentRun.title,
        };

        // `metadata.labels` stays empty. Until #471 it was populated from the
        // writer-less pipeline state file, so the read always threw and the
        // catch always left labels `[]`. This is the same behaviour with the
        // dead read removed, not a regression.

        const routing = this.state.getRouting();
        const skipStages = routing?.skippedStages ?? [];
        this.costEstimate = await this.state.computeCostEstimate(metadata, skipStages);
      } else {
        this.costEstimate = this.state.getCostEstimate();
      }
    } catch {
      this.costEstimate = null;
    }
  }

  /**
   * Set a health check report for display in the dashboard.
   * Called by the runPipelineHealth command after analysis completes.
   * @see Issue #1104 - Pipeline Health VSCode Command & Dashboard Integration
   */
  setHealthCheckReport(report: HealthCheckReport): void {
    this.healthCheckReport = report;
    if (this.panel) {
      this.updatePanel("setHealthCheckReport");
    }
  }

  /**
   * Wire in the UsageLimitsService so the dashboard can render the usage section (Issue #1333)
   */
  setUsageLimitsService(service: UsageLimitsService): void {
    this.usageLimitsService = service;
  }

  /**
   * Wire in the AdapterUsageService so the dashboard can render the adapter
   * usage & quota panel (Issue #661).
   *
   * Subscribes to `onDidChangeUsage` and re-renders on it, which is the AC
   * "the panel updates when the service's change event fires — no manual
   * refresh". The event only fires when the derived usage actually changed
   * (`usageSnapshotsEquivalent` ignores `capturedAt`), so this does not wake
   * the dashboard on the refresh timer alone.
   *
   * Also seeds from the cached snapshot, because the service is initialized
   * during activation and its first snapshot can land before the dashboard is
   * ever opened — without the seed the panel would stay empty until the next
   * *change*, which on a quiet workspace is never.
   *
   * Idempotent: re-wiring the same instance is a no-op rather than a second
   * subscription.
   */
  setAdapterUsageService(service: AdapterUsageService): void {
    if (this.adapterUsageService === service) return;
    this.adapterUsageService = service;
    this.adapterUsageSnapshot = service.getCachedSnapshot();
    this.disposables.push(
      service.onDidChangeUsage((snapshot) => {
        this.adapterUsageSnapshot = snapshot;
        this.updatePanel("onDidChangeUsage");
      })
    );
  }

  /**
   * Build the usage panel's render state (Issue #661).
   *
   * Quota figures come from the snapshot and nowhere else; the burn rate and
   * recent-runs strip come from `DashboardState`'s history, per #661's own
   * instruction. See `usagePanel.ts` for why those two sources cannot be
   * collapsed into one.
   */
  private getUsagePanelState(): UsagePanelState | null {
    return buildUsagePanelState(this.adapterUsageSnapshot, this.state.getHistory());
  }

  /**
   * Wire in the PlatformQuotaService so the dashboard can render the quota section (Issue #1479)
   */
  registerPlatformQuotaService(service: PlatformQuotaService): void {
    this.platformQuotaService = service;
  }

  /**
   * Get cached platform quota data for the render (Issue #1479)
   */
  private getPlatformQuotaData(): PlatformQuotaData | null {
    return this.platformQuotaService?.getCached() ?? null;
  }

  /**
   * Wire the EventStreamService into the Dashboard (Issue #3321).
   *
   * Subscribes to audit live events and stream status changes, forwarding both
   * to the webview via postMessage. Call once after EventStreamService is initialized
   * in extension.ts. Idempotent — subsequent calls with the same instance are no-ops.
   */
  setEventStreamService(service: EventStreamService): void {
    if (this.eventStreamService === service) return;
    this.eventStreamService = service;

    this.disposables.push(
      service.onAuditLiveEvent((entry) => {
        this.panel?.webview.postMessage({ type: "auditLiveEvent", entry });
      })
    );

    this.disposables.push(
      service.onStreamStatusChanged((statusEvent) => {
        this.panel?.webview.postMessage({
          type: "streamStatusChanged",
          status: statusEvent.status,
          label: statusEvent.label,
        });
      })
    );
  }

  /**
   * Fetch audit events (lazy — only when audit tab is active or refresh is called).
   * Never throws — AuditLogService handles all error paths.
   * @see Issue #1583
   */
  async refreshAuditLogData(filters?: AuditFilterState, page = 0): Promise<void> {
    const tokenStorage = TokenStorage.getInstance();
    if (!tokenStorage) {
      return;
    }
    this.auditLogService ??= this.createAuditLogService(tokenStorage);
    const activeFilters = filters ?? this.auditFilters;
    this.auditFilters = activeFilters;
    this.auditLogData = await this.auditLogService.fetch(activeFilters, page);
    this.updatePanel("auditRefresh");
  }

  private createAuditLogService(tokenStorage: TokenStorage): AuditLogService {
    const useLegacy = vscode.workspace
      .getConfiguration("nightgauge.audit")
      .get<boolean>("legacyEndpoint", false);
    const localFallback = this.workspaceRoot
      ? new LocalAuditFallbackService(this.workspaceRoot)
      : null;
    return new AuditLogService(
      tokenStorage,
      () => resolvePlatformBaseUrl(ConfigBridge.getInstance().getPlatform()),
      useLegacy,
      localFallback,
      () => ConfigBridge.getInstance().getPlatform()?.enabled ?? false
    );
  }

  /**
   * Coalesce refresh actions received while a tab request is unsettled. The
   * newest action replaces the previous pending one, so message floods stay
   * bounded while a genuine range/filter change is not lost.
   */
  private deferPlatformRefreshMessage(tab: PlatformTabKey, message: WebViewMessage): boolean {
    if (!this.platformRefreshesInFlight.has(tab)) return false;
    this.pendingPlatformRefreshMessages.set(tab, message);
    return true;
  }

  /** Release a tab lock and immediately start its newest queued user action. */
  private finishPlatformRefresh(tab: PlatformTabKey): void {
    this.platformRefreshesInFlight.delete(tab);
    const pending = this.pendingPlatformRefreshMessages.get(tab);
    if (!pending) return;
    this.pendingPlatformRefreshMessages.delete(tab);
    void this.handleMessage(pending).catch((err) => {
      this.logger.debug("platform:queued-refresh-error", { tab, error: String(err) });
    });
  }

  /**
   * Refresh discovery activity data from local state files (Issue #2434).
   * Reads creation-log.json and improvement-runs/latest.json written by GitHub Actions.
   * Never throws — all errors are handled internally by DiscoveryActivityService.
   */
  async refreshDiscoveryActivityData(): Promise<void> {
    if (!this.discoveryActivityService) {
      return;
    }
    this.discoveryActivityData = await this.discoveryActivityService.getActivityData();
    this.updatePanel("discoveryRefresh");
  }

  /**
   * Refresh platform cost analytics data via IPC.
   * Lazy-loaded on first cost tab activation. Re-fetches on date range change.
   * Never throws — PlatformCostService returns a typed PlatformResult (#748).
   */
  async refreshCostData(): Promise<void> {
    if (this.platformRefreshesInFlight.has("cost")) return;
    this.platformRefreshesInFlight.add("cost");
    const endpoint = "platform.getCostAnalytics";
    this.platformCostData = { result: null, isLoading: true };
    this.renderPanelImmediately("costRefresh");
    try {
      if (!(await this.platformTokenGate(endpoint, (f) => this.applyCostFailure(f)))) return;
      const ipc = (await import("../../services/IpcClient")).IpcClient.getInstance();
      this.platformCostService ??= new PlatformCostService(ipc);
      const costResult = await this.platformCostService.fetchAndCache(this.costDateRange);
      if (!costResult.ok) {
        this.applyCostFailure(costResult);
        return;
      }
      this.platformCostData = { result: costResult.value, isLoading: false };
      this.updatePanel("costRefresh");
    } catch (err) {
      this.applyCostFailure(classifyPlatformError(err, endpoint));
    } finally {
      this.finishPlatformRefresh("cost");
    }
  }

  /**
   * Check token state before making a platform call, so a missing/expired
   * credential short-circuits without a round trip. Synthesizes a real
   * `PlatformFailure` from a locally-verified fact (no throw, no guess) —
   * distinct from the `unauthorized` kind the platform itself reports, but
   * rendered identically since both mean "sign in" (#748).
   *
   * Passes while a demo daemon is connected (ADR-026 section 6): the demo
   * answers these methods from scenario state and holds no session token by
   * design (section 1), so the tabs render its stub data instead of "sign in".
   * Real users are unaffected; `isDemoMode()` is true only after the connected
   * daemon's `ipc.ready` said `demo: true` (#2105).
   */
  private async checkPlatformTokenState(endpoint: string): Promise<PlatformFailure | null> {
    if (isDemoMode()) return null;
    const tokenStorage = TokenStorage.getInstance();
    if (!tokenStorage) {
      return {
        ok: false,
        kind: "unauthorized",
        endpoint,
        message: "No platform session is signed in",
      };
    }
    const accessToken = await tokenStorage.retrieve("accessToken");
    if (!accessToken) {
      return { ok: false, kind: "unauthorized", endpoint, message: "No stored session token" };
    }
    const expiresAt = await tokenStorage.retrieve("expiresAt");
    if (expiresAt && new Date(expiresAt) < new Date()) {
      return {
        ok: false,
        kind: "unauthorized",
        endpoint,
        message: "Stored session token has expired",
      };
    }
    return null;
  }

  /**
   * The single entry point every platform-backed tab uses to decide whether a
   * fetch is worth attempting. Returns false when the caller must stop.
   *
   * Only Health and Runs used to precheck the token; Cost, Trends and
   * Compliance went straight to IPC, spent a doomed round trip while signed
   * out, and rendered whatever the daemon's refusal classified as — telling
   * the user the platform had errored when the real remedy was "sign in".
   * That is the same shape as the bug this epic started from: accurate copy
   * naming the wrong cause.
   *
   * The precheck lives here rather than being copied into each refresh method
   * because the copies are what drifted in the first place; a sixth tab is one
   * call, not another three lines to keep in sync. The per-tab difference —
   * the shape of that tab's own failure state — is all the caller supplies.
   * (#777)
   */
  private async platformTokenGate(
    endpoint: string,
    applyFailure: (failure: PlatformFailure) => void
  ): Promise<boolean> {
    const tokenFailure = await this.checkPlatformTokenState(endpoint);
    if (!tokenFailure) return true;
    applyFailure(tokenFailure);
    return false;
  }

  // Per-tab failure appliers. Each renders one tab's failure state and is the
  // only place that shape is built, so the token precheck, the typed
  // PlatformResult failure and the catch-all all land identically (#777).

  private applyHealthFailure(failure: PlatformFailure): void {
    this.healthAnalyticsData = { result: null, hasAccess: false, isLoading: false, failure };
    this.logger.info("platform:health-tab-error", { kind: failure.kind, status: failure.status });
    this.updatePanel("healthRefresh");
  }

  private applyRunsFailure(failure: PlatformFailure): void {
    this.runsData = {
      entries: [],
      pagination: this.runsPagination,
      isLoading: false,
      hasAccess: false,
      failure,
    };
    this.logger.info("platform:runs-tab-error", { kind: failure.kind, status: failure.status });
    this.updatePanel("runsRefresh");
  }

  private applyTrendsFailure(failure: PlatformFailure): void {
    this.trendsData = {
      result: null,
      isLoading: false,
      hasAccess: false,
      dateRange: this.trendsDateRange,
      failure,
    };
    this.logger.info("platform:trends-tab-error", { kind: failure.kind, status: failure.status });
    this.updatePanel("trendsRefresh");
  }

  private applyCostFailure(failure: PlatformFailure): void {
    this.platformCostData = { result: null, isLoading: false, failure };
    this.logger.info("platform:cost-tab-error", { kind: failure.kind, status: failure.status });
    this.updatePanel("costRefresh");
  }

  private applyComplianceFailure(failure: PlatformFailure): void {
    this.complianceData = {
      reports: [],
      filters: {},
      isLoading: false,
      hasAccess: false,
      isGenerating: false,
      failure,
    };
    this.logger.info("platform:compliance-tab-error", {
      kind: failure.kind,
      status: failure.status,
    });
    this.updatePanel("complianceRefresh");
  }

  /**
   * Refresh platform analytics health data via IPC.
   * Lazy-loaded on first health tab activation. Re-fetches on healthRefresh message.
   * Never throws — PlatformAnalyticsHealthService returns a typed PlatformResult (#748).
   *
   * Sets an explicit `isLoading` state and renders it before the first await
   * (#752, #775, #785), matching the other platform-backed tabs. Without it,
   * pressing Retry on an identical failure re-rendered byte-identical HTML:
   * nothing on screen moved, so the button read as broken even though the
   * request did fire.
   */
  async refreshHealthAnalyticsData(): Promise<void> {
    if (this.platformRefreshesInFlight.has("health")) return;
    this.platformRefreshesInFlight.add("health");
    const endpoint = "platform.getAnalyticsHealth";
    // Render loading BEFORE the first await, not after (#775). #752 set this
    // state further down, past `checkPlatformTokenState` and a dynamic import
    // — so the one path that matters most, a rejected credential, returned at
    // the token check having rendered nothing at all. The user pressed Retry,
    // the panel stayed byte-identical, and the button read as dead: the exact
    // symptom #752 was filed to remove.
    this.healthAnalyticsData = { result: null, hasAccess: true, isLoading: true };
    this.renderPanelImmediately("healthRefresh");
    try {
      if (!(await this.platformTokenGate(endpoint, (f) => this.applyHealthFailure(f)))) return;
      const ipc = (await import("../../services/IpcClient")).IpcClient.getInstance();
      this.platformAnalyticsHealthService ??= new PlatformAnalyticsHealthService(ipc);

      const result = await this.platformAnalyticsHealthService.fetchAndCache();
      if (!result.ok) {
        this.applyHealthFailure(result);
        return;
      }
      this.healthAnalyticsData = { result: result.value, hasAccess: true, isLoading: false };
      this.healthAnalyticsFetchedAt = new Date();
      this.updatePanel("healthRefresh");
    } catch (err) {
      this.applyHealthFailure(classifyPlatformError(err, endpoint));
    } finally {
      this.finishPlatformRefresh("health");
    }
  }

  /**
   * Refresh pipeline runs data via IPC.
   * Lazy-loaded on first runs tab activation. Re-fetches on filter/page change.
   * Never throws — PlatformRunsService returns a typed PlatformResult (#748).
   */
  async refreshRunsData(cursor?: string): Promise<void> {
    if (this.platformRefreshesInFlight.has("runs")) return;
    this.platformRefreshesInFlight.add("runs");
    const endpoint = "platform.getAnalyticsRuns";
    this.runsData = {
      entries: [],
      pagination: this.runsPagination,
      isLoading: true,
      hasAccess: true,
    };
    this.renderPanelImmediately("runsRefresh");
    try {
      if (!(await this.platformTokenGate(endpoint, (f) => this.applyRunsFailure(f)))) return;
      const ipc = (await import("../../services/IpcClient")).IpcClient.getInstance();
      this.platformRunsService ??= new PlatformRunsService(ipc);

      const result = await this.platformRunsService.fetchAndCache(cursor, 20);

      if (!result.ok) {
        this.applyRunsFailure(result);
        return;
      }

      const data = result.value;
      // Store next cursor in the stack for the next page
      const updatedStack = [...this.runsPagination.cursorStack];
      const nextPage = this.runsPagination.page + 1;
      if (data.has_more && data.next_cursor) {
        updatedStack[nextPage] = data.next_cursor;
      }
      this.runsPagination = {
        ...this.runsPagination,
        hasMore: data.has_more,
        cursorStack: updatedStack,
      };
      this.runsData = {
        entries: data.entries,
        pagination: this.runsPagination,
        isLoading: false,
        hasAccess: true,
      };
      this.updatePanel("runsRefresh");
    } catch (err) {
      this.applyRunsFailure(classifyPlatformError(err, endpoint));
    } finally {
      this.finishPlatformRefresh("runs");
    }
  }

  /**
   * Fetch platform trends data for the Trends tab.
   * Mirrors refreshRunsData() — lazy-loaded on first tab activation.
   * Never throws — PlatformTrendsService returns a typed PlatformResult (#748).
   */
  private async fetchTrendsData(): Promise<void> {
    if (this.platformRefreshesInFlight.has("trends")) return;
    this.platformRefreshesInFlight.add("trends");
    const endpoint = "platform.getAnalyticsTrends";
    this.trendsData = {
      result: null,
      isLoading: true,
      hasAccess: true,
      dateRange: this.trendsDateRange,
    };
    this.renderPanelImmediately("trendsRefresh");
    try {
      if (!(await this.platformTokenGate(endpoint, (f) => this.applyTrendsFailure(f)))) return;
      const ipc = (await import("../../services/IpcClient")).IpcClient.getInstance();
      this.platformTrendsService ??= new PlatformTrendsService(ipc);

      const result = await this.platformTrendsService.fetchAndCache(this.trendsDateRange);

      if (!result.ok) {
        this.applyTrendsFailure(result);
        return;
      }
      this.trendsData = {
        result: result.value,
        isLoading: false,
        hasAccess: true,
        dateRange: this.trendsDateRange,
      };
      this.updatePanel("trendsRefresh");
    } catch (err) {
      this.applyTrendsFailure(classifyPlatformError(err, endpoint));
    } finally {
      this.finishPlatformRefresh("trends");
    }
  }

  /**
   * Refresh compliance reports list via IPC.
   * Lazy-loaded on first compliance tab activation. Re-fetches on refresh.
   * Never throws — PlatformComplianceService returns a typed PlatformResult (#748).
   */
  private async refreshComplianceData(): Promise<void> {
    if (this.platformRefreshesInFlight.has("compliance")) return;
    this.platformRefreshesInFlight.add("compliance");
    const endpoint = "platform.auditListReports";
    this.complianceData = {
      reports: [],
      filters: {},
      isLoading: true,
      hasAccess: true,
      isGenerating: this.complianceData?.isGenerating ?? false,
    };
    this.renderPanelImmediately("complianceRefresh");
    try {
      if (!(await this.platformTokenGate(endpoint, (f) => this.applyComplianceFailure(f)))) return;
      const ipc = (await import("../../services/IpcClient")).IpcClient.getInstance();
      this.platformComplianceService ??= new PlatformComplianceService(ipc);

      const result = await this.platformComplianceService.fetchAndCache();

      if (!result.ok) {
        this.applyComplianceFailure(result);
        return;
      }
      this.complianceData = {
        reports: result.value.reports,
        filters: {},
        isLoading: false,
        hasAccess: true,
        isGenerating: this.complianceData?.isGenerating ?? false,
      };
      this.updatePanel("complianceRefresh");
    } catch (err) {
      this.applyComplianceFailure(classifyPlatformError(err, endpoint));
    } finally {
      this.finishPlatformRefresh("compliance");
    }
  }

  /**
   * Trigger compliance report generation, then poll until complete (Issue #3322).
   * Polling: every 2s for first 30s, then every 5s until ready/failed.
   */
  private async generateComplianceReport(
    reportType: string,
    startDate: string,
    endDate: string,
    format: string
  ): Promise<void> {
    if (!this.platformComplianceService) {
      const ipc = (await import("../../services/IpcClient")).IpcClient.getInstance();
      this.platformComplianceService = new PlatformComplianceService(ipc);
    }

    // Mark generating in progress
    if (this.complianceData) {
      this.complianceData = { ...this.complianceData, isGenerating: true };
      this.updatePanel("complianceGenerate");
    }

    let reportId: string;
    try {
      const result = await this.platformComplianceService.generateReport(
        reportType,
        startDate,
        endDate,
        format
      );
      reportId = result.id;
    } catch (err) {
      if (this.complianceData) {
        this.complianceData = {
          ...this.complianceData,
          isGenerating: false,
          failure: classifyPlatformError(err, "platform.auditGenerateReport"),
        };
        this.updatePanel("complianceGenerate");
      }
      return;
    }

    // Polling: 2s for first 30s, then 5s — recursive setTimeout to avoid nested setInterval leaks
    const FAST_INTERVAL_MS = 2000;
    const SLOW_INTERVAL_MS = 5000;
    const FAST_DURATION_MS = 30000;
    let elapsedMs = 0;

    this.stopCompliancePolling();

    const scheduleNext = () => {
      const interval = elapsedMs < FAST_DURATION_MS ? FAST_INTERVAL_MS : SLOW_INTERVAL_MS;
      this.compliancePollingTimer = setTimeout(async () => {
        try {
          const detail = await this.platformComplianceService!.getReport(reportId);
          if (detail.status === "complete" || detail.status === "failed") {
            this.stopCompliancePolling();
            if (this.complianceData) {
              this.complianceData = { ...this.complianceData, isGenerating: false };
            }
            await this.refreshComplianceData();
            return;
          }
        } catch {
          // Polling failure is non-fatal — reschedule
        }
        elapsedMs += interval;
        scheduleNext();
      }, interval);
    };
    scheduleNext();
  }

  /** Stop any active compliance polling timer. */
  private stopCompliancePolling(): void {
    if (this.compliancePollingTimer) {
      clearTimeout(this.compliancePollingTimer);
      this.compliancePollingTimer = undefined;
    }
  }

  /**
   * Resolve and open a compliance report artifact (Issue 3322, fixed in #803).
   *
   * The report detail carries no download URL and never has — this used to ask
   * for one and tell the operator to "try again shortly" forever. The artifact
   * lives behind GET /v1/audit/reports/{id}/download, which answers with a
   * signed object-storage URL, the rendered JSON payload inline (the fallback
   * for the default `json` format, which stores no file), or 202 while the
   * report is still being generated. All three are surfaced distinctly: a
   * shared "not available" message for two of them would hide which happened.
   */
  private async downloadComplianceReport(reportId: string): Promise<void> {
    if (!this.platformComplianceService) {
      return;
    }
    try {
      const artifact = await this.platformComplianceService.downloadReport(reportId);
      if (artifact.url) {
        // A report download is a signed https URL; refuse any other scheme.
        if (!isHttpsUrl(artifact.url)) {
          vscode.window.showErrorMessage("The compliance report link is not an https URL.");
          return;
        }
        await vscode.env.openExternal(vscode.Uri.parse(artifact.url));
        return;
      }
      if (artifact.data !== undefined) {
        const document = await vscode.workspace.openTextDocument({
          content: JSON.stringify(artifact.data, null, 2),
          language: "json",
        });
        await vscode.window.showTextDocument(document, { preview: false });
        return;
      }
      if (artifact.pending) {
        vscode.window.showInformationMessage(
          "Report generation is still in progress. Try again shortly."
        );
        return;
      }
      vscode.window.showInformationMessage("This report has no downloadable artifact.");
    } catch (err) {
      vscode.window.showErrorMessage(
        `Failed to download compliance report: ${err instanceof Error ? err.message : String(err)}`
      );
    }
  }

  /**
   * Classify a retention/integrity endpoint error into a PlatformFailure.
   * `internal/platform/audit_retention.go` returns two phrasings the shared
   * `classifyPlatformError` corpus does not recognize (no HTTP-status digits
   * to pattern-match): "enterprise only: ..." on a real 403, and "... platform
   * client offline" when the Go layer never reached the network. Both are
   * evidenced Go-reported text, not a guess — everything else falls through
   * to the shared classifier (#748, was the `isEnterpriseOnly`/`includes("403")`
   * heuristic from the prior retention panel, which silently mis-classified
   * any other 403 text).
   */
  private classifyRetentionError(err: unknown, endpoint: string): PlatformFailure {
    const message = err instanceof Error ? err.message : String(err);
    if (/enterprise only/i.test(message)) {
      return { ok: false, kind: "forbidden", status: 403, endpoint, message };
    }
    if (/platform client offline/i.test(message)) {
      return { ok: false, kind: "offline", endpoint, message };
    }
    return classifyPlatformError(err, endpoint);
  }

  /**
   * Fetch current retention config and populate retentionIntegrityData (Issue #3323).
   * Never throws — the fetch failure is surfaced in retentionIntegrityData.failure (#748).
   */
  private async refreshRetentionData(): Promise<void> {
    const endpoint = "platform.auditGetRetentionConfig";
    const ipc = (await import("../../services/IpcClient")).IpcClient.getInstance();
    const loading: RetentionIntegrityData = {
      retentionConfig: this.retentionIntegrityData?.retentionConfig ?? null,
      integrityResult: this.retentionIntegrityData?.integrityResult ?? null,
      verifiedWindowDays: this.retentionIntegrityData?.verifiedWindowDays ?? null,
      isLoading: true,
      isVerifying: this.retentionIntegrityData?.isVerifying ?? false,
      hasAccess: this.retentionIntegrityData?.hasAccess ?? true,
    };
    this.retentionIntegrityData = loading;
    this.updatePanel("retentionRefresh-loading");
    try {
      const config = await ipc.auditGetRetentionConfig();
      this.retentionIntegrityData = {
        retentionConfig: config,
        integrityResult: this.retentionIntegrityData?.integrityResult ?? null,
        verifiedWindowDays: this.retentionIntegrityData?.verifiedWindowDays ?? null,
        isLoading: false,
        isVerifying: false,
        hasAccess: true,
      };
    } catch (err: unknown) {
      const failure = this.classifyRetentionError(err, endpoint);
      this.retentionIntegrityData = {
        retentionConfig: null,
        integrityResult: null,
        verifiedWindowDays: null,
        isLoading: false,
        isVerifying: false,
        // Only a genuine plan gate hides the panel entirely; every other
        // cause still shows the panel shell with an honest error banner.
        hasAccess: failure.kind !== "forbidden",
        failure,
      };
    }
    this.updatePanel("retentionRefresh");
  }

  /**
   * Update the audit retention period (Issue #3323).
   * Never throws — errors are surfaced in retentionIntegrityData.errorMessage.
   */
  private async updateRetention(retentionDays: number): Promise<void> {
    const ipc = (await import("../../services/IpcClient")).IpcClient.getInstance();
    try {
      const config = await ipc.auditUpdateRetentionConfig(retentionDays);
      if (this.retentionIntegrityData) {
        this.retentionIntegrityData = {
          ...this.retentionIntegrityData,
          retentionConfig: config,
          errorMessage: undefined,
        };
        this.updatePanel("retentionUpdate");
      }
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : String(err);
      if (this.retentionIntegrityData) {
        this.retentionIntegrityData = { ...this.retentionIntegrityData, errorMessage: msg };
        this.updatePanel("retentionUpdate-error");
      }
    }
  }

  /**
   * Refresh Dependabot PR data for the Dependencies tab.
   * Never throws — a failed fetch is surfaced via `fetchError` rather than
   * silently rendering as "zero open PRs" (#748). DependabotPRService wraps
   * the GitHub PR list (not a platform.* IPC call), so there is no typed
   * PlatformFailureKind here — the raw message is the most honest thing
   * available.
   */
  private async refreshDependabotData(): Promise<void> {
    // Loading first, before any await (#775) — this method had no loading
    // render at all, so a Dependencies-tab refresh was completely silent until
    // it resolved. `undefined` is already the tab's loading sentinel
    // (getDependabotTabHtml renders getDependabotLoadingHtml for it, with
    // `null` meaning "fetched, empty"); the refresh path simply never used it.
    this.dependabotData = undefined;
    this.updatePanel("dependabotRefresh");
    const ipc = (await import("../../services/IpcClient")).IpcClient.getInstance();
    if (!this.workspaceRoot) return;
    const { getRepoIdentity } = await import("../../utils/configPathResolver");
    const identity = await getRepoIdentity(this.workspaceRoot).catch(() => null);
    const owner = identity?.owner ?? "";
    const repo = identity?.repo ?? "";
    if (!owner || !repo) return;
    if (!this.dependabotService) {
      const { DependabotPRService } = await import("../../services/DependabotPRService");
      this.dependabotService = new DependabotPRService(ipc, owner, repo, this.logger);
    }
    try {
      const data = await this.dependabotService.getData(true);
      this.dependabotData = { data };
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      this.dependabotData = {
        data: this.dependabotData?.data ?? {
          prs: [],
          staleCount: 0,
          securityCount: 0,
          fetchedAt: "",
        },
        fetchError: message,
      };
    }
    this.updatePanel("dependabotRefresh");
  }

  /**
   * Merge one Dependabot PR. Only a PR in the list the host fetched can be
   * merged, its owner and repository come from that list rather than from the
   * webview, and the operator confirms in a modal dialog first.
   */
  private async mergeDependabotPR(prNodeId: string): Promise<void> {
    const pr = this.dependabotData?.data.prs.find((p) => p.nodeId === prNodeId);
    const [owner, repo] = pr?.repo.split("/") ?? [];
    if (!pr || !owner || !repo) {
      this.logger.warn("dashboard:dependabot-merge-refused", { reason: "not-in-fetched-list" });
      this.updatePanel("dependabotMerge-refused");
      return;
    }
    const confirm = "Merge";
    const choice = await vscode.window.showWarningMessage(
      `Merge Dependabot PR #${pr.number} in ${pr.repo}?`,
      { modal: true, detail: pr.title },
      confirm
    );
    if (choice !== confirm) {
      // Re-render so the webview's disabled "Merging…" button is restored.
      this.updatePanel("dependabotMerge-cancelled");
      return;
    }
    const ipc = (await import("../../services/IpcClient")).IpcClient.getInstance();
    try {
      await ipc.prMerge(owner, repo, prNodeId);
      vscode.window.showInformationMessage("Dependabot PR merged successfully.");
      this.dependabotData = null;
      this.dependabotService?.invalidate();
      this.refreshDependabotData().catch(() => {});
    } catch (err) {
      const msg = err instanceof Error ? err.message : String(err);
      vscode.window.showErrorMessage(`Failed to merge PR: ${msg}`);
    }
  }

  private async verifyIntegrity(windowDays: number): Promise<void> {
    const ipc = (await import("../../services/IpcClient")).IpcClient.getInstance();
    if (this.retentionIntegrityData) {
      this.retentionIntegrityData = { ...this.retentionIntegrityData, isVerifying: true };
      this.updatePanel("verifyIntegrity-start");
    }
    try {
      const result = await ipc.auditVerifyIntegrity(windowDays);
      if (this.retentionIntegrityData) {
        this.retentionIntegrityData = {
          ...this.retentionIntegrityData,
          integrityResult: result,
          verifiedWindowDays: windowDays,
          isVerifying: false,
          errorMessage: undefined,
        };
        this.updatePanel("verifyIntegrity-done");
      }
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : String(err);
      if (this.retentionIntegrityData) {
        this.retentionIntegrityData = {
          ...this.retentionIntegrityData,
          isVerifying: false,
          errorMessage: msg,
        };
        this.updatePanel("verifyIntegrity-error");
      }
    }
  }

  /**
   * Export runs as CSV and open in VS Code (Issue #3319).
   */
  private async exportRunsCsv(): Promise<void> {
    if (!this.runsData || this.runsData.entries.length === 0) {
      vscode.window.showInformationMessage("No runs to export.");
      return;
    }

    const header = "StartedAt,IssueNumber,Title,Branch,Outcome,DurationMs,TotalCostUsd";
    const rows = this.runsData.entries.map((e) =>
      [
        e.started_at,
        e.issue_number,
        e.title,
        getBranchDisplayText(e.branch),
        e.outcome,
        e.duration_ms,
        e.total_cost_usd,
      ]
        .map((value) => escapeCsvField(String(value)))
        .join(",")
    );
    const csv = [header, ...rows].join("\n");

    const doc = await vscode.workspace.openTextDocument({
      content: csv,
      language: "plaintext",
    });
    await vscode.window.showTextDocument(doc);
  }

  /**
   * Export audit events as CSV and open in VS Code (Issue #1583).
   */
  private async exportAuditCsv(filters: AuditFilterState): Promise<void> {
    const tokenStorage = TokenStorage.getInstance();
    if (!tokenStorage) {
      return;
    }
    this.auditLogService ??= this.createAuditLogService(tokenStorage);

    // Fetch all results (page 0 with large pageSize handled server-side)
    const data = await this.auditLogService.fetch(filters, 0);
    if (!data.hasAccess || data.entries.length === 0) {
      vscode.window.showInformationMessage("No audit events to export.");
      return;
    }

    const header = "Timestamp,User,Action,ResourceType,ResourceId,Status,CostUsd";
    const rows = data.entries.map((e) =>
      [
        e.timestamp,
        e.userEmail ?? e.userId,
        e.action,
        e.resourceType ?? "",
        e.resourceId ?? "",
        e.status,
        e.costUsd !== undefined ? e.costUsd.toFixed(4) : "",
      ]
        .map((v) => `"${String(v).replace(/"/g, '""')}"`)
        .join(",")
    );
    const csv = [header, ...rows].join("\n");

    const uri = vscode.Uri.joinPath(this.extensionUri, `audit-export-${Date.now()}.csv`);
    await vscode.workspace.fs.writeFile(uri, Buffer.from(csv, "utf-8"));
    await vscode.env.openExternal(uri);
  }

  /**
   * Build UsageLimitsData for the dashboard render (Issue #1333)
   */
  private getUsageLimitsData(): UsageLimitsData | null {
    const settings = getLimitsSettings();
    if (settings.monthlyBudgetUsd <= 0 || !this.usageLimitsService) {
      return null;
    }
    const costUsd = this.usageLimitsService.getEffectiveCostUsd();
    const budgetUsd = settings.monthlyBudgetUsd;
    const usagePct = (costUsd / budgetUsd) * 100;
    return { costUsd, budgetUsd, usagePct };
  }

  /**
   * Get the cached health check report (for rendering).
   * @see Issue #1104
   */
  getHealthCheckReport(): HealthCheckReport | null {
    return this.healthCheckReport;
  }

  /**
   * Get the dashboard state (for testing or external access)
   */
  getState(): DashboardState {
    return this.state;
  }

  /**
   * Check if the panel is currently visible
   */
  isVisible(): boolean {
    return this.panel?.visible ?? false;
  }

  /**
   * Get adapter status data for the dashboard widget (Issue #1056)
   */
  private getAdapterStatusData(): AdapterStatusData {
    const ADAPTER_DISPLAY_NAMES: Record<string, string> = {
      claude: "Claude Code",
      codex: "OpenAI Codex",
      gemini: "Gemini CLI",
      "gemini-sdk": "Gemini SDK",
    };

    const settings = getCoreSettings();
    const adapter = settings.executionAdapter;
    const isGemini = adapter === "gemini" || adapter === "gemini-sdk";

    return {
      adapter,
      displayName: ADAPTER_DISPLAY_NAMES[adapter] ?? adapter,
      authMethod: isGemini ? settings.geminiAuthMethod : undefined,
      // The SecretStorage key never enters process.env (ADR-023 Decision 7),
      // so the environment alone would report a configured key as missing.
      authConfigured: isGemini ? hasGeminiApiKey() : undefined,
      model: isGemini ? settings.geminiModel : undefined,
    };
  }

  /**
   * Compute the per-mode cost rollup from current history (Issue #3218).
   *
   * Wraps `calculatePerModeCostRollup()` with the runs DashboardState already
   * holds. Returns `null` when no runs are loaded so callers can skip the card.
   */
  private computePerModeRollup(): import("./CostSummaryCalculator").PerModeCostRollup | null {
    const history = this.state.getHistory();
    if (history.length === 0) return null;
    try {
      const { calculatePerModeCostRollup } =
        require("./CostSummaryCalculator") as typeof import("./CostSummaryCalculator");
      return calculatePerModeCostRollup(history);
    } catch {
      return null;
    }
  }

  /**
   * Compute per-stage, per-execution-path budget vs actual stats (Issue #3269).
   */
  private computeBudgetVsActualStats(): import("./CostSummaryCalculator").BudgetVsActualStageStat[] {
    const history = this.state.getHistory();
    if (history.length === 0) return [];
    try {
      const { computeBudgetVsActual } =
        require("./CostSummaryCalculator") as typeof import("./CostSummaryCalculator");
      const { DEFAULT_SIZE_AWARE_BUDGETS } =
        require("../../utils/budgetEnforcer") as typeof import("../../utils/budgetEnforcer");
      return computeBudgetVsActual(history, DEFAULT_SIZE_AWARE_BUDGETS);
    } catch {
      return [];
    }
  }

  /**
   * Build the stall-threshold table data for the Performance tab (Issue #3218).
   *
   * Iterates `PIPELINE_STAGE_ORDER × PERFORMANCE_MODES` and resolves each
   * `(stage, mode)` cell from `getCalibratedStallData()`. Cells with no
   * calibrated data fall back to a `static` row with `warnSec`/`killSec` set
   * to `null` so the renderer can show "—" — the static defaults live in
   * Go-side calibration code and are not duplicated here.
   *
   * Size keying is reserved (ADR-002) — the `size` column is hard-coded to
   * `"all"` until `getCalibratedStallData()` exposes the size dimension.
   *
   * @returns one row per `(stage, mode)` pair in stage-then-mode order.
   */
  private buildStallThresholdRows(): import("./tabs/PerformanceTabHtml").StallThresholdRow[] {
    const rows: import("./tabs/PerformanceTabHtml").StallThresholdRow[] = [];
    if (!this.workspaceRoot) return rows;

    for (const stage of PIPELINE_STAGE_ORDER) {
      for (const mode of PERFORMANCE_MODES) {
        const data = getCalibratedStallData(this.workspaceRoot, stage, mode);
        if (data) {
          rows.push({
            stage,
            mode,
            size: "all",
            warnSec: data.warnSec,
            killSec: data.killSec,
            source: data.source,
            isColdStart: data.isColdStart,
          });
        } else {
          rows.push({
            stage,
            mode,
            size: "all",
            warnSec: null,
            killSec: null,
            source: "static",
            isColdStart: false,
          });
        }
      }
    }
    return rows;
  }

  /**
   * Compute the mode-mismatch advisory for the dashboard header (Issue #3218).
   *
   * Counts run-level `performance_mode` over the most-recent 10 completed runs
   * and returns advisory data when the active mode is present in fewer than
   * 70% of those runs (ADR-003). Returns `null` when there are too few runs to
   * judge or when no mismatch exists.
   *
   * Pre-#3215 records lacking `performance_mode` are included in the
   * denominator but never count toward any specific mode — they pull the
   * active-mode ratio down honestly rather than silently being attributed.
   */
  private computeModeMismatchAdvisory(): import("./DashboardHtml").ModeMismatchAdvisoryData | null {
    if (!this.workspaceRoot) return null;
    const activeMode = getPerformanceMode(this.workspaceRoot);
    // Use all recent runs regardless of status — filtering to "complete" only
    // skips cancelled runs that have real performance_mode data and causes the
    // advisory to read from much older history, producing stale mode counts.
    const recent = this.state.getHistory().slice(0, 10);
    if (recent.length < 3) return null;

    const counts: Record<ModeProfile, number> = {
      efficiency: 0,
      elevated: 0,
      maximum: 0,
      frontier: 0,
    };
    for (const run of recent) {
      const mode = run.performance_mode;
      if (mode) counts[mode] += 1;
    }
    const activeCount = counts[activeMode];
    const threshold = Math.ceil(recent.length * 0.7);
    if (activeCount >= threshold) return null;

    // Identify the dominant non-active mode for the advisory copy.
    let dominantMode: ModeProfile = activeMode;
    let dominantCount = activeCount;
    for (const mode of PERFORMANCE_MODES) {
      if (mode === activeMode) continue;
      if (counts[mode] > dominantCount) {
        dominantMode = mode;
        dominantCount = counts[mode];
      }
    }
    if (dominantCount === 0 || dominantMode === activeMode) return null;

    return {
      activeMode,
      dominantMode,
      dominantCount,
      windowSize: recent.length,
    };
  }

  /**
   * Builds per-stage cost cap tightness rows for the Cost tab dashboard panel.
   *
   * @see Issue #3276
   */
  private buildCostCapWarningRows(): CostCapWarningRow[] {
    const medianCosts = this.state.getPerStageMedianCosts();
    const multiplier = getCostCapWarningMultiplier(this.workspaceRoot ?? undefined);
    return Object.keys(DEFAULT_STAGE_COST_CAPS).map((stage) => {
      const effectiveCap = getStageCostCapUsd(stage, this.workspaceRoot ?? undefined);
      const entry = medianCosts[stage] ?? { median: 0, sampleCount: 0 };
      const decision = checkCostCapTightness(
        stage,
        effectiveCap,
        entry.median,
        multiplier,
        entry.sampleCount
      );
      // Issue #3508: compute warn threshold and runaway ceiling for dashboard display.
      const warnMultiplier = getStageCostWarnMultiplier(stage, this.workspaceRoot ?? undefined);
      const warnThresholdUsd =
        entry.median > 0 && warnMultiplier > 0 ? entry.median * warnMultiplier : 0;
      const ceilingUsd = getRunwayCeilingUsd(effectiveCap, this.workspaceRoot ?? undefined);
      return {
        stage,
        effectiveCap,
        historicalMedian: entry.median,
        threshold: decision.threshold,
        multiplier,
        capEnvKey: decision.capEnvKey,
        capConfigPath: decision.capConfigPath,
        isTight: decision.shouldWarn,
        warnThresholdUsd,
        ceilingUsd,
      };
    });
  }

  /**
   * Connect to CompletedIssuesService for live dashboard updates (Issue #1164)
   *
   * When issues complete or fail during batch/queued processing,
   * the dashboard auto-updates without requiring manual refresh.
   */
  setCompletedIssuesService(service: CompletedIssuesService): void {
    const disposable = service.onStateChanged(() => {
      this.updatePanel("onCompletedIssuesChanged");
      // Refresh all metrics so health/cost/sparklines reflect the new completion
      this.refreshAllMetrics().then(() => this.updatePanel("autoRefreshMetrics"));
    });
    this.disposables.push(disposable);
  }

  /**
   * Connect to IssueQueueService for live queue updates (Issue #1164)
   *
   * When queue state changes during pipeline execution,
   * the dashboard auto-updates without requiring manual refresh.
   */
  setQueueService(queueService: IssueQueueService): void {
    this.queueServiceRef = queueService;
    const disposable = queueService.onQueueChanged((state) => {
      this.latestQueueState = state ?? null;
      this.updatePanel("onQueueChanged");
    });
    this.disposables.push(disposable);
    // Prime the cache so the first render has data even before the first event.
    void this.refreshQueueState();
    void this.refreshMaxConcurrent();
  }

  /**
   * Show a slot's run as a partial-delivery no-op (#3487) rather than a failure.
   */
  markSlotNoOp(issueNumber: number, repo?: string): void {
    this.slotsTracker?.markNoOp(issueNumber, repo);
  }

  /**
   * Connect Dashboard to ConcurrentPipelineManager so active slot data
   * reaches buildPipelineSlotsView(). Go's queue.changed events omit active
   * slots (items are dequeued before execution begins), so the authoritative
   * source is the TypeScript-side manager.
   */
  setConcurrentPipelineManager(manager: {
    onSlotsChanged: vscode.Event<ActiveSlot[]>;
    getActiveSlots(): ActiveSlot[];
  }): void {
    // Prime immediately so the first render has data.
    this.latestActiveSlots = manager.getActiveSlots();
    const disposable = manager.onSlotsChanged((slots) => {
      this.latestActiveSlots = slots;
      // Forget stale per-issue runtime for slots that finished. A snapshot
      // is live while a slot holds its repository and number; one recorded
      // without a repository, while a slot holds its number (#2412).
      if (this.slotsTracker) {
        const activeRuns = new Set(slots.map((s) => slotKey(s.repo, s.issueNumber)));
        const activeIssues = new Set(slots.map((s) => s.issueNumber));
        for (const snap of this.slotsTracker.getSnapshots().values()) {
          const live = snap.repo
            ? activeRuns.has(slotKey(snap.repo, snap.issueNumber)) ||
              slots.some((s) => s.issueNumber === snap.issueNumber && !s.repo)
            : activeIssues.has(snap.issueNumber);
          if (!live) {
            this.slotsTracker.forget(snap.issueNumber, snap.repo);
          }
        }
      }
      if (slots.length > 0) {
        this.ensureSlotsTicker();
      }
      this.updatePanel("onSlotsChanged");
    });
    this.disposables.push(disposable);
  }

  /** Pull the latest queue state from Go via IPC and trigger a re-render. */
  private async refreshQueueState(): Promise<void> {
    if (!this.queueServiceRef) return;
    try {
      this.latestQueueState = await this.queueServiceRef.getQueue();
      this.updatePanel("queueStatePrimed");
    } catch (err) {
      this.logger.debug("refreshQueueState:failed", { err: String(err) });
    }
  }

  /** Pull max-concurrent from Go and update the cached value. */
  private async refreshMaxConcurrent(): Promise<void> {
    try {
      const ipc = (await import("../../services/IpcClient")).IpcClient.getInstance();
      const result = await ipc.pipelineGetMaxConcurrent();
      if (result && typeof result.maxConcurrent === "number") {
        this.maxConcurrent = result.maxConcurrent;
      }
    } catch (err) {
      this.logger.debug("refreshMaxConcurrent:failed", { err: String(err) });
    }
  }

  /**
   * Dispose of the dashboard and clean up resources
   */
  /**
   * Extension-lifetime teardown: the panel half, then everything the next
   * `show()` would have needed.
   *
   * Only the extension's own deactivation calls this. Closing the tab calls
   * `disposePanelScoped()` instead (#809).
   */
  dispose(): void {
    // Set first: any async work in flight (e.g. refreshFirewallMode's IPC
    // read) that resumes after this point must see it and stop touching
    // state or logging through the channel this method is about to dispose.
    this.disposed = true;

    // The panel half first: its timers post into a webview that is about to go.
    this.disposePanelScoped();

    this.slotsTracker?.dispose();
    this.slotsTracker = null;

    // Dispose of the panel
    if (this.panel) {
      // Fires onDidDispose -> handlePanelClosed -> disposePanelScoped, which is
      // idempotent by construction.
      this.panel.dispose();
      this.panel = undefined;
    }

    this.boardConfigSubscription?.dispose();
    this.boardConfigSubscription = null;

    // Dispose of all disposables
    while (this.disposables.length) {
      const disposable = this.disposables.pop();
      if (disposable) {
        disposable.dispose();
      }
    }

    // Dispose recommendation applier (Issue #787)
    this.recommendationApplier?.dispose();

    // Dispose diagnostic logger (Issue #780)
    this.logger.dispose();
  }

  // --- Diagnostic accessors for testing (Issue #780) ---

  /** Get the render counter (for testing) */
  getRenderCounter(): number {
    return this.renderCounter;
  }

  /** Get the render-in-progress flag (for testing) */
  getRenderInProgress(): boolean {
    return this.renderInProgress;
  }

  /** Get the debounce interval in ms */
  static getDebounceMs(): number {
    return Dashboard.DEBOUNCE_MS;
  }

  /** Get the set of triggers that use incremental updates (for testing) */
  static getIncrementalTriggers(): ReadonlySet<string> {
    return Dashboard.INCREMENTAL_TRIGGERS;
  }
}

/** True when `value` parses as an absolute `https:` URL. */
function isHttpsUrl(value: string): boolean {
  try {
    return new URL(value).protocol === "https:";
  } catch {
    return false;
  }
}
