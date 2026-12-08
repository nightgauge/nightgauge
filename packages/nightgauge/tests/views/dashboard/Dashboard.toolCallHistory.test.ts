/**
 * Dashboard.toolCallHistory.test.ts
 *
 * Tests the post-completion load path for historical run records that already
 * contain tool_calls (Issue #2578).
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

vi.mock("../../../src/views/dashboard/DashboardHtml", () => ({
  getDashboardHtml: vi.fn().mockReturnValue("<html></html>"),
  getPipelineProgressSectionHtml: vi.fn().mockReturnValue(""),
  getSummaryCardsSectionHtml: vi.fn().mockReturnValue(""),
  getAnalyticsSectionHtml: vi.fn().mockReturnValue(""),
}));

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

vi.mock("../../../src/services/PipelineStateService", () => ({
  PipelineStateService: {
    getInstance: vi.fn(() => mockPipelineStateService),
    resetInstance: vi.fn(),
  },
}));

vi.mock("../../../src/services/WorkspaceManager", () => ({
  WorkspaceManager: {
    getInstance: vi.fn(() => ({
      onRepositoryChanged: vi.fn(() => ({ dispose: vi.fn() })),
      onWorkspaceChanged: vi.fn(() => ({ dispose: vi.fn() })),
      isMultiWorkspace: vi.fn().mockReturnValue(false),
    })),
  },
}));

vi.mock("../../../src/services/SanitizationLogService", () => ({
  SanitizationLogService: vi.fn(function () {
    return {
      onEventsChanged: vi.fn(() => ({ dispose: vi.fn() })),
      initialize: vi.fn().mockResolvedValue(undefined),
      getFilteredEvents: vi.fn().mockReturnValue([]),
      getAggregates: vi.fn().mockReturnValue({}),
      getTimeSeriesData: vi.fn().mockReturnValue([]),
      getEvents: vi.fn().mockReturnValue([]),
      dispose: vi.fn(),
    };
  }),
}));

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

vi.mock("../../../src/services/ProjectIterationService", () => ({
  ProjectIterationService: {
    getInstance: vi.fn(() => ({
      getIterations: vi.fn().mockResolvedValue([]),
    })),
  },
}));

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
  ViewColumn: { One: 1 },
  window: {
    createWebviewPanel: vi.fn(() => ({
      webview: {
        html: "",
        onDidReceiveMessage: vi.fn(() => ({ dispose: vi.fn() })),
        postMessage: vi.fn(),
      },
      reveal: vi.fn(),
      onDidDispose: vi.fn(() => ({ dispose: vi.fn() })),
      onDidChangeViewState: vi.fn(() => ({ dispose: vi.fn() })),
      dispose: vi.fn(),
      visible: true,
    })),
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

import { Dashboard } from "../../../src/views/dashboard/Dashboard";

function allCompleteState(issueNumber: number) {
  return {
    schema_version: "1.0",
    issue_number: issueNumber,
    title: `Test issue #${issueNumber}`,
    branch: `feat/${issueNumber}`,
    base_branch: "main",
    started_at: new Date(Date.now() - 10000).toISOString(),
    stages: {
      "pipeline-start": { status: "complete" },
      "issue-pickup": { status: "complete" },
      "feature-planning": { status: "complete" },
      "feature-dev": { status: "complete" },
      "feature-validate": { status: "complete" },
      "pr-create": { status: "complete" },
      "pr-merge": { status: "complete" },
      "pipeline-finish": { status: "complete" },
    },
    tokens: {
      total_input: 1000,
      total_output: 500,
      total_cache_read: 0,
      total_cache_creation: 0,
      estimated_cost_usd: 0.01,
    },
  };
}

/**
 * The block that used to sit here — "tool_calls written to JSONL on pipeline
 * completion (#2578)" — exercised `Dashboard.writeBackupHistoryRecord`, which
 * #141 deleted.
 *
 * That method was a second run-record writer. It could not name the run's repo
 * or run_id (`PipelineState` carries neither), so its records were filed under
 * whichever repo happened to be workspaceFolders[0] and could not be
 * de-duplicated against the authoritative record. Its write guard was a single
 * issue-number slot on the Dashboard singleton, which thrashes whenever two
 * runs are in flight — the mechanism behind runs accumulating hundreds of
 * duplicate records.
 *
 * Tool calls now flow through the bounded SkillRunner `ToolCallLog`,
 * `pipeline.stageResult`, and Go's authoritative `BuildV2Record`. The read path
 * below hydrates that single record after completion.
 */
describe("Dashboard - post-completion tool call auto-load (Issue #2578)", () => {
  let dashboard: Dashboard;
  let workspaceState: vscode.Memento;
  const workspaceRoot = "/test/workspace";
  const mockExtensionUri = { fsPath: "/mock/extension" } as vscode.Uri;

  beforeEach(() => {
    vi.useFakeTimers();
    vi.clearAllMocks();
    // Silence DashboardState background async logs to prevent
    // "Closing rpc while onUserConsoleLog was pending" teardown races.
    vi.spyOn(console, "log").mockImplementation(() => {});
    vi.spyOn(console, "warn").mockImplementation(() => {});
    vi.spyOn(console, "error").mockImplementation(() => {});
    vi.spyOn(console, "debug").mockImplementation(() => {});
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
    workspaceState = createMockMemento();
    dashboard = new Dashboard(mockExtensionUri, workspaceState, workspaceRoot);
  });

  afterEach(async () => {
    // Dispose first so async work triggered by the test cannot emit logs
    // after the test's rpc connection has been closed by vitest.
    dashboard.dispose();
    // Flush any pending fake timers before switching back to real timers —
    // otherwise a timer callback can fire on a disposed Dashboard.
    await vi.runAllTimersAsync();
    vi.useRealTimers();
    // Drain multiple microtask + macrotask cycles so promise chains scheduled
    // by dispose resolve while console spies are still in place. Otherwise
    // console.log from late callbacks lands on the real console and races
    // vitest's onUserConsoleLog RPC during worker teardown (#3239).
    for (let i = 0; i < 5; i++) {
      await new Promise((resolve) => setImmediate(resolve));
    }
    vi.restoreAllMocks();
  });

  it("triggers handleLoadRunDetails 500ms after pipeline completes without failure", async () => {
    const dashboardState = dashboard.getState();

    // Provide a mock TelemetryStore so handleLoadRunDetails can call getRunRecord
    const mockGetRunRecord = vi.fn().mockResolvedValue({
      tool_calls: [
        { tool: "Read", target: "src/app.ts", timestamp: "2026-04-10T10:00:00Z", duration_ms: 50 },
      ],
    });
    vi.spyOn(dashboardState, "getTelemetryStore").mockReturnValue({
      getRunRecord: mockGetRunRecord,
    } as any);

    // Start a run so syncFromPipelineState has a currentRun to complete
    dashboardState.startRun(2578, "Fix tool call history", "feat/2578");

    // Fire stateChanged with all stages complete
    const completedState = allCompleteState(2578);
    mockEventHandlers.stateChanged.forEach((handler) => handler(completedState));

    // Before 500ms: getRunRecord should not have been called yet
    expect(mockGetRunRecord).not.toHaveBeenCalled();

    // Advance past the 500ms delay
    await vi.runAllTimersAsync();

    // The persisted start time disambiguates retries even before a run_id is available.
    expect(mockGetRunRecord).toHaveBeenCalledWith(2578, {
      runId: undefined,
      startedAt: completedState.started_at,
    });
  });

  it("does not trigger handleLoadRunDetails when pipeline completes with failure", async () => {
    const dashboardState = dashboard.getState();

    const mockGetRunRecord = vi.fn().mockResolvedValue({ tool_calls: [] });
    vi.spyOn(dashboardState, "getTelemetryStore").mockReturnValue({
      getRunRecord: mockGetRunRecord,
    } as any);

    dashboardState.startRun(2578, "Failing run", "feat/2578");

    // Fire stateChanged with a failed stage
    const failedState = {
      ...allCompleteState(2578),
      stages: {
        ...allCompleteState(2578).stages,
        "feature-dev": { status: "failed" },
      },
    };
    mockEventHandlers.stateChanged.forEach((handler) => handler(failedState));

    await vi.runAllTimersAsync();

    // failRun() path should NOT trigger the setTimeout tool call load
    expect(mockGetRunRecord).not.toHaveBeenCalled();
  });

  it("populates history entry toolCalls after post-completion load", async () => {
    const dashboardState = dashboard.getState();

    vi.spyOn(dashboardState, "getTelemetryStore").mockReturnValue({
      getRunRecord: vi.fn().mockResolvedValue({
        tool_calls: [
          {
            tool: "Bash",
            target: "go test ./...",
            timestamp: "2026-04-10T10:00:00Z",
            duration_ms: 300,
          },
          { tool: "Edit", target: "main.go", timestamp: "2026-04-10T10:01:00Z", duration_ms: 120 },
        ],
      }),
    } as any);

    dashboardState.startRun(2578, "Fix tool call history", "feat/2578");
    mockEventHandlers.stateChanged.forEach((handler) => handler(allCompleteState(2578)));

    await vi.runAllTimersAsync();

    // After the async load completes, the history entry should have tool calls
    const history = dashboardState.getHistory();
    const run = history.find((r) => r.issueNumber === 2578);
    expect(run).toBeDefined();
    expect(run!.toolCalls).toHaveLength(2);
    expect(run!.toolCalls[0].tool).toBe("Bash");
    expect(run!.toolCalls[1].tool).toBe("Edit");
  });

  it("loads tool calls into the exact retry selected for a shared issue", async () => {
    const dashboardState = dashboard.getState();
    dashboardState.startRun(447, "Crashed attempt", "fix/447");
    dashboardState.completeRun();
    dashboardState.startRun(447, "Successful retry", "fix/447");
    dashboardState.completeRun();

    const [retry, crash] = dashboardState.getHistory();
    retry.runId = "retry-447";
    crash.runId = "crash-447";
    const getRunRecord = vi.fn().mockResolvedValue({
      tool_calls: [
        {
          tool: "Read",
          target: "crash.log",
          timestamp: "2026-08-11T00:39:37Z",
        },
      ],
    });
    vi.spyOn(dashboardState, "getTelemetryStore").mockReturnValue({ getRunRecord } as any);
    const identity = { runId: crash.runId, startedAt: crash.startedAt.toISOString() };

    await (dashboard as any).handleLoadRunDetails(447, identity);

    expect(getRunRecord).toHaveBeenCalledWith(447, identity);
    expect(crash.toolCalls).toHaveLength(1);
    expect(retry.toolCalls).toEqual([]);
  });
});
