/**
 * The dashboard loads a document while a run is active (#3984).
 *
 * Root cause: every trigger missing from `INCREMENTAL_TRIGGERS` re-rendered
 * the whole panel, and a full render reassigns `webview.html`. A run's phase
 * and slot events were all full renders and fired faster than a busy host
 * loads a document, so each assignment replaced a document still loading. In
 * #3975 a panel took 53 assignments and never reported in. The second source
 * was show()'s background-data refreshes: each one that resolved after the
 * first render was a full render too.
 *
 * These tests count `webview.html` assignments on a fake panel and model the
 * document's load report as its first inbound message, as the real webview
 * posts `selectTab` while loading. Every background source show() starts is
 * an explicit deferred promise the test resolves, so no result depends on
 * when a mocked refresh happens to settle.
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { createMockMemento } from "../../mocks/memento";
import type * as vscode from "vscode";

const html = vi.hoisted(() => ({ throwNext: false }));

vi.mock("../../../src/views/dashboard/DashboardHtml", async (importOriginal) => {
  const actual =
    await importOriginal<typeof import("../../../src/views/dashboard/DashboardHtml")>();
  return {
    ...actual,
    getDashboardHtml: vi.fn((...args: Parameters<typeof actual.getDashboardHtml>) => {
      if (html.throwNext) {
        html.throwNext = false;
        throw new Error("render failed");
      }
      return actual.getDashboardHtml(...args);
    }),
  };
});

interface FakePanel {
  assignments: string[];
  posts: { type: string; section?: string; html?: string }[];
  message: (m: unknown) => void;
  viewState: (e: unknown) => void;
  dispose: () => void;
  api: { visible: boolean; webview: { html: string } };
}
const panels: FakePanel[] = [];

function register(store: unknown, disposable: { dispose: () => void }) {
  if (Array.isArray(store)) store.push(disposable);
  return disposable;
}

vi.mock("vscode", () => ({
  EventEmitter: class EventEmitter {
    private listeners: ((data: unknown) => void)[] = [];
    get event() {
      return (listener: (data: unknown) => void) => {
        this.listeners.push(listener);
        return { dispose: () => {} };
      };
    }
    fire(data: unknown) {
      this.listeners.forEach((l) => l(data));
    }
    dispose = vi.fn();
  },
  Uri: {
    joinPath: vi.fn((_uri: unknown, ...segments: string[]) => ({
      fsPath: `/mock/path/${segments.join("/")}`,
    })),
    file: vi.fn((p: string) => ({ fsPath: p })),
  },
  ViewColumn: { One: 1 },
  Disposable: class Disposable {
    constructor(private readonly release: () => void) {}
    dispose() {
      this.release();
    }
  },
  window: {
    createWebviewPanel: vi.fn(() => {
      const fake = {
        assignments: [] as string[],
        posts: [] as FakePanel["posts"],
      } as FakePanel;
      let onDispose: (() => void) | undefined;
      let current = "";
      const webview = {
        get html() {
          return current;
        },
        set html(value: string) {
          current = value;
          fake.assignments.push(value);
        },
        onDidReceiveMessage: vi.fn((l: (m: unknown) => void, _t: unknown, store: unknown) => {
          fake.message = l;
          return register(store, { dispose: () => {} });
        }),
        postMessage: vi.fn((m: FakePanel["posts"][number]) => {
          fake.posts.push(m);
          return Promise.resolve(true);
        }),
        asWebviewUri: vi.fn((u: unknown) => u),
        cspSource: "vscode-webview:",
      };
      const api = {
        webview,
        visible: true,
        reveal: vi.fn(),
        onDidDispose: vi.fn((l: () => void, _t: unknown, store: unknown) => {
          onDispose = l;
          return register(store, { dispose: () => {} });
        }),
        onDidChangeViewState: vi.fn((l: (e: unknown) => void, _t: unknown, store: unknown) => {
          fake.viewState = l;
          return register(store, { dispose: () => {} });
        }),
        dispose: vi.fn(() => onDispose?.()),
      };
      fake.api = api;
      fake.dispose = () => api.dispose();
      panels.push(fake);
      return api;
    }),
    showWarningMessage: vi.fn(),
    showInformationMessage: vi.fn(),
    showSaveDialog: vi.fn(),
    createOutputChannel: vi.fn(() => ({
      appendLine: vi.fn(),
      append: vi.fn(),
      show: vi.fn(),
      clear: vi.fn(),
      dispose: vi.fn(),
    })),
  },
  workspace: {
    getConfiguration: vi.fn(() => ({ get: vi.fn().mockReturnValue(undefined) })),
    fs: { writeFile: vi.fn().mockResolvedValue(undefined) },
    createFileSystemWatcher: vi.fn(() => ({
      onDidChange: vi.fn(() => ({ dispose: vi.fn() })),
      onDidCreate: vi.fn(() => ({ dispose: vi.fn() })),
      onDidDelete: vi.fn(() => ({ dispose: vi.fn() })),
      dispose: vi.fn(),
    })),
  },
  RelativePattern: vi.fn(),
}));

import { Dashboard, WEBVIEW_LOAD_GATE_TIMEOUT_MS } from "../../../src/views/dashboard/Dashboard";
import type { PipelineStateService } from "../../../src/services/PipelineStateService";
import type { PlatformQuotaService } from "../../../src/services/PlatformQuotaService";
import { getProjectBoardWidgetHtml } from "../../../src/views/dashboard/tabs/EpicsTabHtml";
import { getHealthWidgetHtml } from "../../../src/views/dashboard/HealthWidgetHtml";
import {
  getCostEstimateWidgetHtml,
  getModelRoutingWidgetHtml,
  getPlatformQuotaSectionHtml,
} from "../../../src/views/dashboard/tabs/CostTabHtml";
import { getDiscoveryTabHtml } from "../../../src/views/dashboard/tabs/DiscoveryTabHtml";

const DEBOUNCE_MS = Dashboard.getDebounceMs();

/** A per-slot state service whose events the test fires by hand. */
function fakeSlotService() {
  const handlers: Record<string, ((payload: unknown) => void)[]> = {};
  const on = (name: string) =>
    vi.fn((handler: (payload: unknown) => void) => {
      (handlers[name] ??= []).push(handler);
      return { dispose: () => {} };
    });
  const service = {
    onStateChanged: on("stateChanged"),
    onStageStart: on("stageStart"),
    onStageComplete: on("stageComplete"),
    onStageError: on("stageError"),
    onPhaseStart: on("phaseStart"),
    onPhaseComplete: on("phaseComplete"),
    onTokenUsageUpdated: on("tokenUsageUpdated"),
    getRunRepo: () => "",
    getState: () => Promise.resolve(null),
  };
  const fire = (name: string, payload: unknown) =>
    (handlers[name] ?? []).forEach((handler) => handler(payload));
  return { service: service as unknown as PipelineStateService, fire };
}

/** One run event of each kind a slot fires while a stage runs. */
function runEvent(fire: (name: string, payload: unknown) => void, i: number): void {
  const stage = "feature-dev";
  switch (i % 5) {
    case 0:
      fire("phaseStart", { stage, phase: `phase-${i}`, index: i, total: 50 });
      break;
    case 1:
      fire("phaseComplete", { stage, phase: `phase-${i - 1}` });
      break;
    case 2:
      fire("stageStart", { stage, issueNumber: 3984 });
      break;
    case 3:
      fire("stageComplete", { stage });
      break;
    default:
      fire("stateChanged", null);
  }
}

const incrementalSections = (panel: FakePanel) =>
  panel.posts.filter((m) => m.type === "incrementalUpdate").map((m) => m.section);

/** Sections drawn in place from show()'s background data (#3984). */
const BACKGROUND_SECTIONS = [
  "project-board",
  "health-widget",
  "model-routing",
  "platform-quota",
  "cost-estimate",
  "discovery",
];

const projectBoard = {
  statusCounts: { ready: 3, inProgress: 5, inReview: 42, done: 7, backlog: 1 },
  topReadyIssues: [],
  currentSprint: null,
  lastRefreshed: new Date("2026-12-08T00:00:00Z"),
  projectUrl: "https://github.com/orgs/nightgauge/projects/1",
  isConfigured: true,
  loadingState: "loaded",
};
const healthWidget = { isEmpty: true };
const modelRouting = {
  totalAutoSelectedRuns: 12,
  overallSuccessRate: 0.75,
  totalCostUsd: 3.5,
  perStage: [],
  confidenceDistribution: { low: 1, medium: 2, high: 9 },
  modelUsage: { sonnet: 12 },
};
const costSummary = {
  totalCostUsd: 1.2345,
  stages: [],
  hypotheticalDefaultCostUsd: 2,
  defaultModel: "sonnet",
  savingsUsd: 0.7655,
  savingsPercent: 38,
  routingMode: "auto",
};
const costEstimate = {
  stages: [],
  totalEstimatedCost: 0.4321,
  comparisonAllSonnet: 1,
  complexity: "M",
  estimatedAt: "2026-12-08T00:00:00Z",
  provider: "anthropic",
};
const discovery = {
  releaseWatch: null,
  continuousImprovement: null,
  backlog: [],
  summary: {
    issuesCreatedThisWeek: 4,
    proposalsCreatedThisWeek: 2,
    pendingBacklogCount: 0,
    lastReleaseWatchAt: null,
    lastContinuousImprovementAt: null,
  },
};
const platformQuota = {
  pipelineRuns: { used: 3, limit: 10, pct: 30 },
  tokens: { used: 1000, limit: null, pct: null },
  period: null,
  isCommunity: false,
  lastFetchedAt: "2026-12-08T00:00:00Z",
  isStale: false,
};

/** One background source show() starts, held until the test resolves it. */
interface Source {
  trigger: string;
  /** The section it draws, and the markup that section shows once it lands. */
  section: string;
  expected: () => string;
  resolve: () => Promise<void>;
}

/**
 * Replace every background source show() starts with a deferred promise
 * (#3984). Nothing settles on its own or touches real I/O: a source lands
 * only when the test resolves it, so ordering is the test's, not scheduling's.
 */
function stubBackgroundSources(dashboard: Dashboard): Record<string, Source> {
  const d = dashboard as any;
  const sources: Record<string, Source> = {};
  const add = (
    name: string,
    trigger: string,
    section: string,
    apply: () => void,
    expected: () => string,
    install: (promise: Promise<void>) => void
  ) => {
    let release!: () => void;
    const promise = new Promise<void>((r) => (release = r));
    install(promise);
    sources[name] = {
      trigger,
      section,
      expected,
      resolve: async () => {
        apply();
        release();
        // Let the refresh's `.then(() => updatePanel(...))` run.
        await vi.advanceTimersByTimeAsync(0);
      },
    };
  };
  const method = (name: string) => (promise: Promise<void>) =>
    vi.spyOn(dashboard as any, name).mockImplementation(() => promise);

  add(
    "projectBoard",
    "show:projectBoard",
    "project-board",
    () => d.state.setProjectBoardData(projectBoard),
    () => getProjectBoardWidgetHtml(projectBoard as any),
    method("refreshProjectBoardData")
  );
  add(
    "healthWidget",
    "show:healthWidget",
    "health-widget",
    () => (d.healthWidgetData = healthWidget),
    () => getHealthWidgetHtml(healthWidget as any, false, []),
    method("refreshHealthWidgetData")
  );
  add(
    "modelRouting",
    "show:modelRouting",
    "model-routing",
    () => (d.modelRoutingMetrics = modelRouting),
    () => getModelRoutingWidgetHtml(modelRouting as any),
    method("refreshModelRoutingMetrics")
  );
  add(
    "costSummary",
    "show:costSummary",
    "analytics",
    () => (d.costSummary = costSummary),
    () => "$1.2345",
    method("refreshCostSummary")
  );
  add(
    "costEstimate",
    "show:costEstimate",
    "cost-estimate",
    () => (d.costEstimate = costEstimate),
    () => getCostEstimateWidgetHtml(costEstimate as any),
    method("refreshCostEstimate")
  );
  add(
    "discovery",
    "show:discoveryActivity",
    "discovery",
    () => (d.discoveryActivityData = discovery),
    () => getDiscoveryTabHtml(discovery as any),
    method("refreshDiscoveryActivityData")
  );
  let cached: unknown = null;
  add(
    "platformQuota",
    "show:platformQuota",
    "platform-quota",
    () => (cached = platformQuota),
    () => getPlatformQuotaSectionHtml(platformQuota as any),
    (promise) =>
      dashboard.registerPlatformQuotaService({
        fetchAndCache: () => promise,
        getCached: () => cached,
      } as unknown as PlatformQuotaService)
  );
  return sources;
}

/** The markup posted for a section since post index `from`, last one wins. */
function postedSection(panel: FakePanel, section: string, from = 0): string | undefined {
  return panel.posts
    .slice(from)
    .filter((m) => m.type === "incrementalUpdate" && m.section === section)
    .at(-1)?.html;
}

/** The post landed with the source's data. */
function expectSourceDrawn(panel: FakePanel, source: Source, from = 0): void {
  const posted = postedSection(panel, source.section, from);
  if (source.section === "analytics") expect(posted, source.trigger).toContain(source.expected());
  else expect(posted, source.trigger).toBe(source.expected());
}

describe("Dashboard load gate (#3984)", () => {
  let dashboard: Dashboard;
  let sources: Record<string, Source>;

  beforeEach(() => {
    vi.useFakeTimers();
    panels.length = 0;
    html.throwNext = false;
    dashboard = new Dashboard(
      { fsPath: "/mock/extension" } as vscode.Uri,
      createMockMemento(),
      "/test/workspace"
    );
    sources = stubBackgroundSources(dashboard);
  });

  afterEach(() => {
    dashboard.dispose();
    vi.useRealTimers();
  });

  /** Open the panel and let show()'s first render land. */
  async function open(): Promise<FakePanel> {
    dashboard.show();
    (dashboard as any).sanitizationLogService = undefined;
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
    const panel = panels.at(-1)!;
    expect(panel.assignments).toHaveLength(1);
    return panel;
  }

  /** The document reports in, and whatever the gate replays lands. */
  async function load(panel: FakePanel): Promise<void> {
    panel.message({ type: "selectTab", tab: "overview" });
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
  }

  it("(AC 1) a run's events before the document loads cause no further html assignment", async () => {
    const { service, fire } = fakeSlotService();
    dashboard.subscribeSlotToStateService(service);
    const panel = await open();

    // 50 run events across many debounce windows, none answered by a load.
    for (let i = 0; i < 50; i += 1) {
      runEvent(fire, i);
      await vi.advanceTimersByTimeAsync(DEBOUNCE_MS / 2);
    }
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);

    expect(panel.assignments).toHaveLength(1);
    // Nothing was posted to the loading document either: it would be lost.
    expect(incrementalSections(panel)).toEqual([]);
  });

  it("(AC 2, AC 8) with a run active, one panel open makes exactly one html assignment", async () => {
    const { service, fire } = fakeSlotService();
    dashboard.subscribeSlotToStateService(service);
    fire("stageStart", { stage: "feature-dev", issueNumber: 3984 });

    // Phase 1: a refresh that lands inside show()'s debounce is drawn by the
    // first render itself.
    dashboard.show();
    (dashboard as any).sanitizationLogService = undefined;
    await sources.projectBoard.resolve();
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
    const panel = panels.at(-1)!;
    expect(panel.assignments).toHaveLength(1);
    expect(panel.assignments[0]).toContain('<div class="status-count-value">42</div>');

    // Phase 2: refreshes and run events after the first assignment, before
    // the document loads, are held: no assignment, nothing posted.
    await sources.healthWidget.resolve();
    await sources.modelRouting.resolve();
    for (let i = 0; i < 10; i += 1) runEvent(fire, i);
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
    expect(panel.assignments).toHaveLength(1);
    expect(incrementalSections(panel)).toEqual([]);

    // The load replays them as one incremental update. The board the first
    // render drew is unchanged, so it is not posted again.
    await load(panel);
    expect(incrementalSections(panel)).toContain("pipeline-progress");
    expectSourceDrawn(panel, sources.healthWidget);
    expectSourceDrawn(panel, sources.modelRouting);
    expect(postedSection(panel, "project-board")).toBeUndefined();

    // Phase 3: the remaining refreshes and more run events after load.
    for (const name of ["costSummary", "costEstimate", "discovery", "platformQuota"]) {
      const from = panel.posts.length;
      await sources[name].resolve();
      runEvent(fire, 0);
      await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
      expectSourceDrawn(panel, sources[name], from);
    }
    for (let i = 0; i < 20; i += 1) {
      runEvent(fire, i);
      await vi.advanceTimersByTimeAsync(DEBOUNCE_MS);
    }
    expect(panel.assignments).toHaveLength(1);
  });

  it("after load, each background refresh posts its section and assigns no html", async () => {
    const { service, fire } = fakeSlotService();
    dashboard.subscribeSlotToStateService(service);
    fire("stageStart", { stage: "feature-dev", issueNumber: 3984 });
    const panel = await open();
    await load(panel);

    for (const source of Object.values(sources)) {
      const from = panel.posts.length;
      await source.resolve();
      await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
      expectSourceDrawn(panel, source, from);
    }
    expect(panel.assignments).toHaveLength(1);
  });

  it("does not post a background section whose markup is unchanged", async () => {
    const { service, fire } = fakeSlotService();
    dashboard.subscribeSlotToStateService(service);
    fire("stageStart", { stage: "feature-dev", issueNumber: 3984 });
    const panel = await open();
    await load(panel);
    for (const source of Object.values(sources)) await source.resolve();
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);

    const from = panel.posts.length;
    for (let i = 0; i < 3; i += 1) {
      (dashboard as any).updatePanel("slot:onTokenUsageUpdated");
      await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
    }
    const reposted = incrementalSections({ ...panel, posts: panel.posts.slice(from) });
    for (const section of BACKGROUND_SECTIONS) expect(reposted, section).not.toContain(section);
    expect(reposted).toContain("pipeline-slots");
  });

  it("posts the analytics content without a second Analytics header", async () => {
    const panel = await open();
    await load(panel);
    await sources.costSummary.resolve();
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
    const analytics = postedSection(panel, "analytics");
    expect(analytics).toContain("$1.2345");
    expect(analytics).not.toContain('id="section-analytics"');
    expect(analytics).not.toContain("<h3>Analytics</h3>");
  });

  it("the document accepts and binds every background section", async () => {
    const { service, fire } = fakeSlotService();
    dashboard.subscribeSlotToStateService(service);
    fire("stageStart", { stage: "feature-dev", issueNumber: 3984 });
    const panel = await open();
    const doc = panel.api.webview.html;
    const valid = doc.match(/VALID_SECTIONS = new Set\(\[([^\]]*)\]\)/)?.[1] ?? "";
    for (const section of BACKGROUND_SECTIONS) {
      expect(valid, section).toContain(`'${section}'`);
      expect(doc, section).toContain(`id="section-${section}"`);
    }
    // A redrawn health widget is bound again; discovery's refresh is delegated.
    expect(doc).toContain("function bindHealthWidget()");
    expect(doc).toContain("section === 'health-widget'");
    expect(doc).toContain("closest('#discoveryRefreshBtn')");
    expect(getDiscoveryTabHtml(null)).not.toContain("<script");
  });

  it("posts the project board only when its markup changed", async () => {
    const panel = await open();
    await load(panel);
    const boardPosts = () =>
      panel.posts.filter((m) => m.type === "incrementalUpdate" && m.section === "project-board");
    const before = boardPosts().length;
    for (let i = 0; i < 3; i += 1) {
      (dashboard as any).updatePanel("slot:onTokenUsageUpdated");
      await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
    }
    expect(boardPosts()).toHaveLength(before);
  });

  it("(AC 6) every run-event trigger updates incrementally after load", async () => {
    const panel = await open();
    await load(panel);
    const assigned = panel.assignments.length;
    const triggers = [
      "onPhaseStart",
      "onPhaseComplete",
      "slot:onStateChanged",
      "slot:onStageStart",
      "slot:onStageComplete",
      "slot:onStageComplete+projectBoard",
      "slot:onStageError",
      "slot:onPhaseStart",
      "slot:onPhaseComplete",
    ];
    for (const trigger of triggers) {
      const before = panel.posts.length;
      (dashboard as any).updatePanel(trigger);
      await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
      expect(
        panel.posts.slice(before).some((m) => m.type === "incrementalUpdate"),
        trigger
      ).toBe(true);
    }
    expect(panel.assignments).toHaveLength(assigned);
  });

  it("(AC 5) a stage completion redraws the project board incrementally with the refreshed counts", async () => {
    const { service, fire } = fakeSlotService();
    dashboard.subscribeSlotToStateService(service);
    const panel = await open();
    await load(panel);

    // The document accepts the section the host posts.
    const doc = panel.api.webview.html;
    expect(doc).toContain('id="section-project-board"');
    expect(doc).toMatch(/VALID_SECTIONS = new Set\(\[[^\]]*'project-board'/);

    vi.spyOn(dashboard, "refreshProjectBoardData").mockImplementation(async () => {
      (dashboard as any).state.setProjectBoardData(projectBoard);
    });
    const before = panel.posts.length;
    fire("stageComplete", { stage: "pr-create" });
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);

    const board = panel.posts
      .slice(before)
      .find((m) => m.type === "incrementalUpdate" && m.section === "project-board");
    expect(board?.html).toContain('<div class="status-count-value">42</div>');
    expect(panel.assignments).toHaveLength(1);
  });

  it("a slot run that starts after the panel opened gets a full render with its progress section", async () => {
    const panel = await open();
    await load(panel);
    expect((dashboard as any).state.getCurrentRun()).toBeFalsy();
    expect(panel.api.webview.html).not.toContain('id="section-cost-estimate"');

    (dashboard as any).state.startRun(3984, "Issue #3984", "");
    (dashboard as any).updatePanel("slot:onStateChanged");
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);

    expect(panel.assignments).toHaveLength(2);
    expect(panel.api.webview.html).toContain('id="section-cost-estimate"');

    // Later run events in the same run stay incremental.
    await load(panel);
    (dashboard as any).updatePanel("slot:onPhaseStart");
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
    expect(panel.assignments).toHaveLength(2);
  });

  it("(AC 7) an incremental trigger inside the debounce window does not cancel show()'s full render", async () => {
    dashboard.show();
    (dashboard as any).sanitizationLogService = undefined;
    (dashboard as any).updatePanel("slot:onTokenUsageUpdated");
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
    expect(panels[0].assignments).toHaveLength(1);
  });

  it("(AC 7) an incremental trigger inside the debounce window does not cancel the load replay", async () => {
    const panel = await open();
    (dashboard as any).updatePanel("msg:refresh"); // deferred: the document is loading
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
    panel.message({ type: "selectTab", tab: "overview" });
    (dashboard as any).updatePanel("slot:onTokenUsageUpdated");
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
    expect(panel.assignments).toHaveLength(2);
  });

  it("defers a full render requested while loading and replays it exactly once", async () => {
    const panel = await open();
    for (let i = 0; i < 3; i += 1) {
      (dashboard as any).updatePanel("msg:refresh");
      await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
    }
    expect(panel.assignments).toHaveLength(1);

    await load(panel);
    expect(panel.assignments).toHaveLength(2);
    // The replayed document reports in; nothing more is owed.
    await load(panel);
    panel.message({ type: "scrollPosition", scrollY: 0 });
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
    expect(panel.assignments).toHaveLength(2);
  });

  it("a throwing html build leaves the gate open", async () => {
    const panel = await open();
    await load(panel);
    html.throwNext = true;
    expect(() => (dashboard as any).renderPanel()).toThrow("render failed");
    expect(panel.assignments).toHaveLength(1);

    // The loaded document still receives updates at once.
    const before = panel.posts.length;
    (dashboard as any).postIncrementalUpdate();
    expect(panel.posts.length).toBeGreaterThan(before);
    (dashboard as any).renderPanel();
    expect(panel.assignments).toHaveLength(2);
  });

  it("a document that never reports in gets one forced render after the timeout, then no more", async () => {
    const warn = vi.spyOn((dashboard as any).logger, "warn");
    const panel = await open();
    (dashboard as any).updatePanel("msg:refresh");
    await vi.advanceTimersByTimeAsync(WEBVIEW_LOAD_GATE_TIMEOUT_MS);
    expect(panel.assignments).toHaveLength(2);
    expect(warn).toHaveBeenCalledWith(
      "webview:loadGate:timeout",
      expect.objectContaining({ htmlAssignments: 1, deferred: "full", forcedRender: true })
    );

    for (let i = 0; i < 5; i += 1) {
      (dashboard as any).updatePanel("msg:refresh");
      await vi.advanceTimersByTimeAsync(WEBVIEW_LOAD_GATE_TIMEOUT_MS);
    }
    expect(panel.assignments).toHaveLength(2);

    // A late load still gets the held render, once.
    await load(panel);
    expect(panel.assignments).toHaveLength(3);

    // That load re-arms the forced render for the next silent document.
    (dashboard as any).updatePanel("msg:refresh");
    await vi.advanceTimersByTimeAsync(WEBVIEW_LOAD_GATE_TIMEOUT_MS);
    expect(panel.assignments).toHaveLength(4);
  });

  it("a held incremental update is posted, not rendered, when the timeout passes", async () => {
    const { service, fire } = fakeSlotService();
    dashboard.subscribeSlotToStateService(service);
    const panel = await open();
    runEvent(fire, 0);
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
    expect(incrementalSections(panel)).toEqual([]);

    await vi.advanceTimersByTimeAsync(WEBVIEW_LOAD_GATE_TIMEOUT_MS);
    expect(incrementalSections(panel)).toContain("pipeline-slots");
    expect(panel.assignments).toHaveLength(1);
  });

  it("a held full render covers a held incremental update: one render on load, no posts", async () => {
    const panel = await open();
    (dashboard as any).updatePanel("msg:refresh");
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
    (dashboard as any).updatePanel("slot:onPhaseStart");
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
    expect((dashboard as any).renderDeferredUntilLoad).toBe(true);
    expect((dashboard as any).incrementalDeferredUntilLoad).toBe(true);

    await load(panel);
    expect(panel.assignments).toHaveLength(2);
    expect(incrementalSections(panel)).toEqual([]);
  });

  it("a hidden panel is not timed until it is shown again", async () => {
    const panel = await open();
    panel.api.visible = false;
    panel.viewState({ webviewPanel: panel.api });
    (dashboard as any).updatePanel("msg:refresh");
    await vi.advanceTimersByTimeAsync(WEBVIEW_LOAD_GATE_TIMEOUT_MS * 3);
    expect(panel.assignments).toHaveLength(1);

    panel.api.visible = true;
    panel.viewState({ webviewPanel: panel.api });
    await vi.advanceTimersByTimeAsync(WEBVIEW_LOAD_GATE_TIMEOUT_MS);
    expect(panel.assignments).toHaveLength(2);
  });

  it("a reopened panel renders at once after a close following load", async () => {
    const first = await open();
    await load(first);
    first.dispose();

    const reopened = await open();
    expect(reopened.api.webview.html.length).toBeGreaterThan(0);
    expect((dashboard as any).renderDeferredUntilLoad).toBe(false);
    expect((dashboard as any).incrementalDeferredUntilLoad).toBe(false);
  });

  it("a reopened panel renders at once after a close mid-load with a render deferred", async () => {
    const first = await open();
    (dashboard as any).updatePanel("msg:refresh");
    (dashboard as any).updatePanel("slot:onPhaseStart");
    await vi.advanceTimersByTimeAsync(DEBOUNCE_MS * 2);
    expect((dashboard as any).renderDeferredUntilLoad).toBe(true);
    first.dispose();
    // Nothing owed to the closed panel survives it.
    expect((dashboard as any).renderDeferredUntilLoad).toBe(false);
    expect((dashboard as any).incrementalDeferredUntilLoad).toBe(false);
    expect((dashboard as any).pendingFullRender).toBe(false);
    expect((dashboard as any).loadGateTimer).toBeUndefined();

    // The new panel is not gated by the old one's unanswered assignment.
    const reopened = await open();
    expect(reopened.api.webview.html.length).toBeGreaterThan(0);
  });
});
