/**
 * Dashboard analytics and widget memoization (#4001).
 *
 * Every token-usage and tool-call event posts an incremental update. Before
 * #4001 each one recomputed the per-mode rollup, the budget-vs-actual stats
 * and the cost-cap rows (which re-read the config file once per stage), and
 * rebuilt every change-tracked widget's markup. These tests pin that unchanged
 * inputs reuse the last result, that a history or config change recomputes,
 * and that both render paths draw the same analytics.
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { createMockMemento } from "../../mocks/memento";
import type * as vscode from "vscode";

// Track events fired by mock PipelineStateService
interface MockEventHandler {
  stateChanged: ((state: any) => void)[];
  stageStart: ((data: any) => void)[];
  stageComplete: ((data: any) => void)[];
  stageError: ((data: any) => void)[];
  tokenUsageUpdated: ((data: any) => void)[];
  toolCallRecorded: ((data: any) => void)[];
  backtrackTriggered: ((data: any) => void)[];
  backtrackBlocked: ((data: any) => void)[];
  modelEscalated: ((data: any) => void)[];
  historyRecorded: ((data: any) => void)[];
}

let mockEventHandlers: MockEventHandler;
let mockDisposables: { dispose: () => void }[];

// Mock PipelineStateService
const mockPipelineStateService = {
  onStateChanged: vi.fn((handler: (state: any) => void) => {
    mockEventHandlers.stateChanged.push(handler);
    const disposable = { dispose: vi.fn() };
    mockDisposables.push(disposable);
    return disposable;
  }),
  onStageStart: vi.fn((handler: (data: any) => void) => {
    mockEventHandlers.stageStart.push(handler);
    const disposable = { dispose: vi.fn() };
    mockDisposables.push(disposable);
    return disposable;
  }),
  onStageComplete: vi.fn((handler: (data: any) => void) => {
    mockEventHandlers.stageComplete.push(handler);
    const disposable = { dispose: vi.fn() };
    mockDisposables.push(disposable);
    return disposable;
  }),
  onStageError: vi.fn((handler: (data: any) => void) => {
    mockEventHandlers.stageError.push(handler);
    const disposable = { dispose: vi.fn() };
    mockDisposables.push(disposable);
    return disposable;
  }),
  onPhaseStart: vi.fn(() => ({ dispose: vi.fn() })),
  onPhaseComplete: vi.fn(() => ({ dispose: vi.fn() })),
  onTokenUsageUpdated: vi.fn((handler: (data: any) => void) => {
    mockEventHandlers.tokenUsageUpdated.push(handler);
    const disposable = { dispose: vi.fn() };
    mockDisposables.push(disposable);
    return disposable;
  }),
  onToolCallRecorded: vi.fn((handler: (data: any) => void) => {
    mockEventHandlers.toolCallRecorded.push(handler);
    const disposable = { dispose: vi.fn() };
    mockDisposables.push(disposable);
    return disposable;
  }),
  onBacktrackTriggered: vi.fn((handler: (data: any) => void) => {
    mockEventHandlers.backtrackTriggered.push(handler);
    const disposable = { dispose: vi.fn() };
    mockDisposables.push(disposable);
    return disposable;
  }),
  onBacktrackBlocked: vi.fn((handler: (data: any) => void) => {
    mockEventHandlers.backtrackBlocked.push(handler);
    const disposable = { dispose: vi.fn() };
    mockDisposables.push(disposable);
    return disposable;
  }),
  onModelEscalated: vi.fn((handler: (data: any) => void) => {
    mockEventHandlers.modelEscalated.push(handler);
    const disposable = { dispose: vi.fn() };
    mockDisposables.push(disposable);
    return disposable;
  }),
  onHistoryRecorded: vi.fn((handler: (data: any) => void) => {
    mockEventHandlers.historyRecorded.push(handler);
    const disposable = { dispose: vi.fn() };
    mockDisposables.push(disposable);
    return disposable;
  }),
  getState: vi.fn().mockResolvedValue(null),
  getInstance: vi.fn(),
  resetInstance: vi.fn(),
};

const { createSelfLoadingWebview } = await vi.hoisted(
  () => import("../../mocks/self-loading-webview")
);

// Mock PipelineStateService module
vi.mock("../../../src/services/PipelineStateService", () => ({
  PipelineStateService: {
    getInstance: vi.fn(() => mockPipelineStateService),
    resetInstance: vi.fn(),
  },
}));

// Mock WorkspaceManager
const mockWorkspaceManager = {
  onRepositoryChanged: vi.fn(() => ({ dispose: vi.fn() })),
  onWorkspaceChanged: vi.fn(() => ({ dispose: vi.fn() })),
  getInstance: vi.fn(),
  isMultiWorkspace: vi.fn().mockReturnValue(false),
};

vi.mock("../../../src/services/WorkspaceManager", () => ({
  WorkspaceManager: {
    getInstance: vi.fn(() => mockWorkspaceManager),
  },
}));

// Mock SanitizationLogService
vi.mock("../../../src/services/SanitizationLogService", () => ({
  SanitizationLogService: vi.fn(function () {
    return {
      onEventsChanged: vi.fn(() => ({ dispose: vi.fn() })),
      initialize: vi.fn().mockResolvedValue(undefined),
      getEvents: vi.fn().mockReturnValue([]),
      getFilteredEvents: vi.fn().mockReturnValue([]),
      getAggregates: vi.fn().mockReturnValue({
        totalEvents: 0,
        blockedCount: 0,
        warnedCount: 0,
        bypassedCount: 0,
        categoryBreakdown: {},
        uniqueToolsAffected: 0,
      }),
      getTimeSeriesData: vi.fn().mockReturnValue([]),
      dispose: vi.fn(),
    };
  }),
}));

// Mock NightgaugeYamlService
vi.mock("../../../src/views/settings/NightgaugeYamlService", () => ({
  NightgaugeYamlService: vi.fn(function () {
    return {
      read: vi.fn().mockResolvedValue({
        success: true,
        config: {},
      }),
      dispose: vi.fn(),
    };
  }),
}));

// Mock ProjectBoardService
vi.mock("../../../src/services/ProjectBoardService", () => ({
  ProjectBoardService: vi.fn(function () {
    return {
      getIssuesByStatus: vi.fn().mockResolvedValue([]),
      getProjects: vi.fn().mockResolvedValue([]),
      getSelectedProject: vi.fn().mockReturnValue(null),
      setSelectedProject: vi.fn(),
    };
  }),
}));

// Mock ProjectIterationService
vi.mock("../../../src/services/ProjectIterationService", () => ({
  ProjectIterationService: {
    getInstance: vi.fn(() => ({
      getIterations: vi.fn().mockResolvedValue([]),
    })),
  },
}));

// Track postMessage calls and panel mock
const mockPostMessage = vi.fn();
let lastCreatedPanel: any;

// Mock vscode module
vi.mock("vscode", () => ({
  EventEmitter: class EventEmitter {
    private listeners: ((data: any) => void)[] = [];

    get event() {
      return (listener: (data: any) => void) => {
        this.listeners.push(listener);
        return { dispose: () => {} };
      };
    }

    fire(data: any) {
      this.listeners.forEach((l) => l(data));
    }

    dispose = vi.fn();
  },
  Uri: {
    joinPath: vi.fn((uri: any, ...pathSegments: string[]) => ({
      fsPath: `/mock/path/${pathSegments.join("/")}`,
    })),
    file: vi.fn((path: string) => ({ fsPath: path })),
  },
  ViewColumn: {
    One: 1,
  },
  window: {
    createWebviewPanel: vi.fn(() => {
      lastCreatedPanel = {
        webview: createSelfLoadingWebview({
          postMessage: mockPostMessage,
        }),
        reveal: vi.fn(),
        onDidDispose: vi.fn(() => ({ dispose: vi.fn() })),
        onDidChangeViewState: vi.fn(() => ({ dispose: vi.fn() })),
        dispose: vi.fn(),
        visible: true,
      };
      return lastCreatedPanel;
    }),
    showWarningMessage: vi.fn(),
    showInformationMessage: vi.fn(),
    showSaveDialog: vi.fn(),
    createOutputChannel: vi.fn(() => ({
      appendLine: vi.fn(),
      show: vi.fn(),
      clear: vi.fn(),
      dispose: vi.fn(),
    })),
  },
  workspace: {
    getConfiguration: vi.fn(() => ({
      get: vi.fn().mockReturnValue(undefined),
    })),
    fs: {
      writeFile: vi.fn().mockResolvedValue(undefined),
    },
    createFileSystemWatcher: vi.fn(() => ({
      onDidChange: vi.fn(() => ({ dispose: vi.fn() })),
      onDidCreate: vi.fn(() => ({ dispose: vi.fn() })),
      onDidDelete: vi.fn(() => ({ dispose: vi.fn() })),
      dispose: vi.fn(),
    })),
  },
  RelativePattern: vi.fn(),
}));

// Import Dashboard after mocks are set up

const resolverCalls = vi.hoisted(() => ({ multiplier: 0 }));
vi.mock("../../../src/utils/resolvers/monitoringResolver", async (importOriginal) => {
  const actual =
    await importOriginal<typeof import("../../../src/utils/resolvers/monitoringResolver")>();
  return {
    ...actual,
    getCostCapWarningMultiplier: (
      ...args: Parameters<typeof actual.getCostCapWarningMultiplier>
    ) => {
      resolverCalls.multiplier++;
      return actual.getCostCapWarningMultiplier(...args);
    },
  };
});

const widgetCalls = vi.hoisted(() => ({ projectBoard: 0 }));
vi.mock("../../../src/views/dashboard/tabs/EpicsTabHtml", async (importOriginal) => {
  const actual =
    await importOriginal<typeof import("../../../src/views/dashboard/tabs/EpicsTabHtml")>();
  return {
    ...actual,
    getProjectBoardWidgetHtml: (...args: Parameters<typeof actual.getProjectBoardWidgetHtml>) => {
      widgetCalls.projectBoard++;
      return actual.getProjectBoardWidgetHtml(...args);
    },
  };
});

import { Dashboard } from "../../../src/views/dashboard/Dashboard";

import { ConfigBridge } from "../../../src/services/ConfigBridge";
import { DEFAULT_SIZE_AWARE_BUDGETS } from "../../../src/utils/budgetEnforcer";

function makeRun(issue: number, cost: number) {
  const startedAt = new Date(Date.UTC(2026, 0, issue));
  return {
    issueNumber: issue,
    title: `Issue ${issue}`,
    branch: `feat/${issue}`,
    status: "complete",
    startedAt,
    completedAt: new Date(startedAt.getTime() + 60_000),
    currentStage: null,
    stages: [
      {
        stage: "feature-dev",
        status: "complete",
        durationMs: 60_000,
        execution_path: "llm",
        performance_mode: "efficiency",
        tokenUsage: {
          stage: "feature-dev",
          inputTokens: 1000,
          outputTokens: 500,
          cacheReadTokens: 0,
          cacheCreationTokens: 0,
          costUsd: cost,
          timestamp: startedAt,
        },
      },
    ],
    usage: {
      inputTokens: 1000,
      outputTokens: 500,
      cacheReadTokens: 0,
      cacheCreationTokens: 0,
      costUsd: cost,
      durationMs: 60_000,
    },
    toolCalls: [],
    performance_mode: "efficiency",
  };
}

describe("Dashboard analytics memoization (#4001)", () => {
  let dashboard: Dashboard;
  let d: any;

  function fireTokenUsage(): void {
    mockEventHandlers.tokenUsageUpdated.forEach((h) => h({ stage: "feature-dev" }));
    vi.advanceTimersByTime(200);
  }

  function lastSection(section: string): string | undefined {
    const calls = mockPostMessage.mock.calls.filter(
      (c) => c[0]?.type === "incrementalUpdate" && c[0].section === section
    );
    return calls.at(-1)?.[0].html;
  }

  beforeEach(async () => {
    vi.clearAllMocks();
    vi.useFakeTimers();
    mockEventHandlers = {
      stateChanged: [],
      stageStart: [],
      stageComplete: [],
      stageError: [],
      tokenUsageUpdated: [],
      toolCallRecorded: [],
      backtrackTriggered: [],
      backtrackBlocked: [],
      modelEscalated: [],
      historyRecorded: [],
    };
    mockDisposables = [];
    dashboard = new Dashboard(
      { fsPath: "/mock/extension" } as vscode.Uri,
      createMockMemento(),
      "/test/workspace"
    );
    d = dashboard as any;
    // The mocked workspace config has no page size; the default is 20.
    d.historyDisplayCount = 20;
    d.state.history = [makeRun(2, 2.5), makeRun(1, 1.5)];
    d.state.startRun(42, "Test Issue", "feat/42");
    // The refreshes await real imports and file reads, which fake timers do not
    // drive, so wait for the refreshes themselves: on a loaded machine they
    // outlast any number of advanced timers.
    const refreshes = [
      "refreshProjectBoardData",
      "refreshHealthWidgetData",
      "refreshModelRoutingMetrics",
      "refreshCostSummary",
      "refreshCostEstimate",
      "refreshDiscoveryActivityData",
    ].map((method) => vi.spyOn(d, method));
    dashboard.show();
    vi.advanceTimersByTime(200);
    await Promise.all(refreshes.map((refresh) => refresh.mock.results[0].value));
    // Settle the renders they trigger: they legitimately replace widget data.
    await vi.advanceTimersByTimeAsync(2000);
    fireTokenUsage();
    resolverCalls.multiplier = 0;
    widgetCalls.projectBoard = 0;
  });

  afterEach(() => {
    dashboard.dispose();
    vi.useRealTimers();
  });

  it("reuses the analytics inputs across updates with unchanged state", () => {
    const rollup = vi.spyOn(d, "computePerModeRollup");
    const budget = vi.spyOn(d, "computeBudgetVsActualStats");
    const capRows = vi.spyOn(d, "buildCostCapWarningRows");

    fireTokenUsage();
    fireTokenUsage();

    expect(lastSection("analytics")).toBeTruthy();
    expect(rollup).not.toHaveBeenCalled();
    expect(budget).not.toHaveBeenCalled();
    expect(capRows).not.toHaveBeenCalled();
    // No config read per update (AC2).
    expect(resolverCalls.multiplier).toBe(0);
  });

  it("recomputes after a history change and posts the new values", () => {
    const rollup = vi.spyOn(d, "computePerModeRollup");
    const budget = vi.spyOn(d, "computeBudgetVsActualStats");
    const capRows = vi.spyOn(d, "buildCostCapWarningRows");
    fireTokenUsage();
    const analyticsBefore = lastSection("analytics");

    d.state.history = [makeRun(3, 9.75), ...d.state.getHistory()];
    fireTokenUsage();

    expect(rollup).toHaveBeenCalledTimes(1);
    expect(budget).toHaveBeenCalledTimes(1);
    expect(capRows).toHaveBeenCalledTimes(1);
    expect(lastSection("analytics")).not.toBe(analyticsBefore);

    fireTokenUsage();
    expect(rollup).toHaveBeenCalledTimes(1);
  });

  it("rebuilds the cost-cap rows after a config change, and only then", () => {
    fireTokenUsage();
    expect(resolverCalls.multiplier).toBe(0);

    // tests/setup.ts mocks ConfigBridge: call the listeners Dashboard registered.
    const listeners = vi.mocked(ConfigBridge.getInstance().onConfigChanged).mock.calls;
    expect(listeners.length).toBeGreaterThan(0);
    for (const [listener] of listeners) (listener as (e: unknown) => void)({});
    fireTokenUsage();
    expect(resolverCalls.multiplier).toBe(1);

    fireTokenUsage();
    expect(resolverCalls.multiplier).toBe(1);
  });

  it("rebuilds the cost-cap rows when the workspace changes", () => {
    fireTokenUsage();
    d.workspaceRoot = "/other/workspace";
    fireTokenUsage();
    expect(resolverCalls.multiplier).toBe(1);
  });

  it("re-renders the cost estimate when the current run ends", () => {
    fireTokenUsage();
    const withRun = d.buildChangeTrackedSections(d.state.getCurrentRun(), []).get("cost-estimate");
    expect(withRun).not.toBe("");
    // Same estimate, no run: the memo must not serve the with-run markup.
    expect(d.buildChangeTrackedSections(null, []).get("cost-estimate")).toBe("");
  });

  it("keys the health widget on the applied categories, not their array", () => {
    const memo = vi.spyOn(d, "memoSection");
    d.buildChangeTrackedSections(null, ["testing"]);
    d.buildChangeTrackedSections(null, ["testing", "security"]);
    const keys = memo.mock.calls.filter((c) => c[0] === "health-widget").map((c) => c[1]);
    expect(keys[0]).toEqual([d.healthWidgetData, "testing"]);
    expect(keys[1]).toEqual([d.healthWidgetData, "testing\u0000security"]);
  });

  it("posts incremental analytics equal to the full render's analytics content", () => {
    fireTokenUsage();
    const incremental = lastSection("analytics");
    expect(incremental).toBeTruthy();
    // A full render of the same state draws the same analytics content.
    d.renderPanel(true);
    expect(lastCreatedPanel.webview.html).toContain(incremental);
  });

  it("does not rebuild unchanged widgets on token-usage updates", () => {
    fireTokenUsage();
    fireTokenUsage();
    expect(widgetCalls.projectBoard).toBe(0);
  });

  it("re-renders and posts only the widget whose data was replaced", () => {
    fireTokenUsage();
    mockPostMessage.mockClear();

    d.modelRoutingMetrics = {
      totalAutoSelectedRuns: 3,
      overallSuccessRate: 1,
      totalCostUsd: 4.5,
      perStage: [],
      confidenceDistribution: { low: 0, medium: 1, high: 2 },
      modelUsage: { sonnet: 3 },
    };
    fireTokenUsage();

    const posted = mockPostMessage.mock.calls
      .filter((c) => c[0]?.type === "incrementalUpdate")
      .map((c) => c[0].section);
    expect(posted).toContain("model-routing");
    for (const unchanged of [
      "project-board",
      "health-widget",
      "platform-quota",
      "discovery",
      "cost-estimate",
    ]) {
      expect(posted).not.toContain(unchanged);
    }
    expect(widgetCalls.projectBoard).toBe(0);
  });
  describe("analytics compute methods (#4087)", () => {
    it("computes a populated per-mode rollup from history", () => {
      const rollup = d.computePerModeRollup();
      expect(rollup).not.toBeNull();
      expect(rollup.efficiency.runCount).toBeGreaterThan(0);
    });

    it("computes budget-vs-actual rows keyed by known budget stages", () => {
      // computeBudgetVsActual drops stages with fewer than 3 samples.
      d.state.history = [makeRun(3, 3.5), makeRun(2, 2.5), makeRun(1, 1.5)];
      const rows = d.computeBudgetVsActualStats();
      expect(rows.length).toBeGreaterThan(0);
      for (const row of rows) {
        expect(Object.keys(DEFAULT_SIZE_AWARE_BUDGETS)).toContain(row.stage);
      }
    });

    it("returns null and [] when history is empty", () => {
      d.state.history = [];
      expect(d.computePerModeRollup()).toBeNull();
      expect(d.computeBudgetVsActualStats()).toEqual([]);
    });
  });
});
