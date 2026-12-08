/**
 * Demo mode against the real extension (#2105, #2106, #2108, ADR-026).
 *
 * Runs in the launcher's demo window (launch.ts), after the demo-workspace
 * suite, which reads the same seed before playback: a fresh VSCode whose
 * first activation is on the demo workspace, as in a demo session (#2110).
 * The demo daemon arrives through `nightgauge.backend.binaryPath`, and the
 * reference scenario through the environment (`NIGHTGAUGE_DEMO_SCENARIO`),
 * since a setting cannot carry arguments. The scenario's initial state is
 * served from the first request; its steps wait for
 * `NIGHTGAUGE_DEMO_START_FILE`, which only this suite creates. So the first
 * cases see the static seed and the playback cases see the scenario run.
 *
 * Playback is observed by recording, not by sampling: every Pipeline tree
 * change is read as it fires and every dashboard message is recorded by the
 * observer, so a busy machine can slow the run down without making a
 * checkpoint unobservable.
 */

import * as assert from "node:assert/strict";
import * as fs from "node:fs";
import http from "node:http";
import https from "node:https";
import { isDeepStrictEqual } from "node:util";
import * as vscode from "vscode";
import { PHASE_REGISTRY, type ExecutionStage } from "@nightgauge/sdk";
import { suite, test } from "../harness.js";
import { capturedPanels, capturedStatusBarItems, capturedTreeProviders } from "../observe.js";
import { delay, materializeDemoWorkspace, waitFor, workspaceRoot } from "../fixture.js";
import { viewStateLine } from "../../launcher/panelViewState.js";
import { documentLoadedAfterLastHtml, missingLoadReport } from "../../launcher/documentLoad.js";
import { stripScriptBlocks, stripStyleBlocks } from "../html.js";
import { extension } from "./activation.suite.js";

type Provider = vscode.TreeDataProvider<unknown>;

/** The issue the reference scenario runs, and the stages it runs through, in order. */
const RUN_ISSUE = 133;
const STAGES = [
  "pipeline-start",
  "issue-pickup",
  "feature-planning",
  "feature-dev",
  "feature-validate",
  "pr-create",
  "pr-merge",
  "pipeline-finish",
];
/** Dashboard tabs the reference scenario's `ui` steps select, in order. */
const UI_TABS = ["pipeline", "analytics", "history", "overview"];

function provider(viewId: string): Provider {
  const captured = capturedTreeProviders().find((entry) => entry.viewId === viewId);
  assert.ok(captured, `No provider captured for ${viewId}`);
  return captured.provider;
}

async function treeItem(p: Provider, element: unknown): Promise<vscode.TreeItem> {
  return await p.getTreeItem(element);
}

function labelOf(item: vscode.TreeItem): string {
  const label = item.label;
  return typeof label === "string" ? label : (label?.label ?? "");
}

async function children(p: Provider, element?: unknown): Promise<unknown[]> {
  return ((await p.getChildren(element)) ?? []) as unknown[];
}

/** Labels of a tree to `depth` levels, indented, for assertion messages. */
async function dumpTree(p: Provider, depth = 2): Promise<string> {
  const lines: string[] = [];
  const walk = async (element: unknown, level: number): Promise<void> => {
    for (const child of await children(p, element)) {
      const item = await treeItem(p, child);
      lines.push(`${"  ".repeat(level)}${labelOf(item)} | ${String(item.description ?? "")}`);
      if (level + 1 < depth) await walk(child, level + 1);
    }
  };
  await walk(undefined, 0);
  return lines.join("\n");
}

function dashboard() {
  return capturedPanels().find((p) => p.viewType === "nightgaugeDashboard" && !p.disposed);
}

function tabPanel(html: string, tab: string): string {
  const start = html.indexOf(`id="tab-panel-${tab}"`);
  if (start < 0) return "";
  const next = html.indexOf('class="tab-panel', start + 1);
  return html.slice(start, next < 0 ? undefined : next);
}

function text(html: string): string {
  return stripStyleBlocks(stripScriptBlocks(html))
    .replace(/<[^>]+>/g, " ")
    .replace(/&#8635;/g, "↻")
    .replace(/\s+/g, " ");
}

/** The Pipeline tree's active issue (its label) and running stage, or null. */
async function activeRun(p: Provider): Promise<{ issue: string; stage: string | null } | null> {
  for (const root of await children(p)) {
    const item = await treeItem(p, root);
    if (item.contextValue !== "issue") continue;
    for (const child of await children(p, root)) {
      const stageItem = await treeItem(p, child);
      if (/^stage-(bookend-)?running$/.test(stageItem.contextValue ?? "")) {
        const stage = String((child as { stage?: unknown }).stage ?? labelOf(stageItem));
        return { issue: labelOf(item), stage };
      }
    }
    return { issue: labelOf(item), stage: null };
  }
  return null;
}

/** The running stage of the Pipeline tree's active issue when it is `issue`, or null. */
async function runningStage(p: Provider, issue: number): Promise<string | null> {
  const run = await activeRun(p);
  return run && run.issue.startsWith(`#${issue} - `) ? run.stage : null;
}

/** Outbound HTTP attempts recorded while the scenario plays (ADR-026 § 6). */
const outbound: string[] = [];
const restoreHttp: Array<() => void> = [];

function describeTarget(target: unknown): string {
  if (typeof target === "string" || target instanceof URL) return String(target);
  return JSON.stringify((target as { host?: unknown } | null)?.host ?? target);
}

/**
 * Hosts VS Code core itself calls from the extension host. default.exp-tas.com is
 * the experiment (TAS) assignment service: it runs on the same global fetch the
 * recorder patches, and `workbench.enableExperiments: false` in launch.ts does not
 * reliably stop its `/vscode/ab` request, so it landed inside the scenario window
 * intermittently (#2983). Matched on the exact hostname. An extension call to this
 * host would be hidden too; attributing calls by caller costs more than this suite
 * needs, and the extension has no reason to reach it.
 */
const VSCODE_CORE_HOSTS = new Set(["default.exp-tas.com"]);

/** The hostname a fetch or http(s) target names, or undefined when it names none. */
function targetHostname(target: unknown): string | undefined {
  try {
    if (typeof target === "string") return new URL(target).hostname;
    if (target instanceof URL) return target.hostname;
    if (target instanceof Request) return new URL(target.url).hostname;
  } catch {
    return undefined;
  }
  if (target && typeof target === "object") {
    const opts = target as { hostname?: unknown; host?: unknown };
    if (typeof opts.hostname === "string") return opts.hostname;
    if (typeof opts.host === "string") return opts.host.replace(/:\d+$/, "");
  }
  return undefined;
}

function isVsCodeCoreTraffic(target: unknown): boolean {
  const host = targetHostname(target);
  return host !== undefined && VSCODE_CORE_HOSTS.has(host);
}

/**
 * Record every outbound HTTP attempt: the default imports are Node's own
 * module objects, which the extension's bundle shares, and fetch is global.
 */
function recordOutboundHttp(): void {
  for (const [name, mod] of [
    ["http", http],
    ["https", https],
  ] as const) {
    for (const fn of ["request", "get"] as const) {
      const original = mod[fn];
      (mod as Record<string, unknown>)[fn] = (...args: unknown[]) => {
        if (!isVsCodeCoreTraffic(args[0])) {
          outbound.push(`${name}.${fn} ${describeTarget(args[0])}`);
        }
        return (original as (...a: unknown[]) => unknown)(...args);
      };
      restoreHttp.push(() => ((mod as Record<string, unknown>)[fn] = original));
    }
  }
  const originalFetch = globalThis.fetch;
  globalThis.fetch = ((input: unknown, init?: unknown) => {
    if (!isVsCodeCoreTraffic(input)) {
      outbound.push(`fetch ${String(input instanceof Request ? input.url : input)}`);
    }
    return originalFetch(...([input, init] as Parameters<typeof fetch>));
  }) as typeof fetch;
  restoreHttp.push(() => (globalThis.fetch = originalFetch));
}

/** Pipeline tree running-stage transitions, recorded as the tree fires changes. */
const stageTransitions: string[] = [];
/** The latest description each completed stage of the first run showed (#2289). */
const completedStageDescriptions = new Map<string, string>();

async function recordCompletedStages(p: Provider, issue: number): Promise<void> {
  for (const root of await children(p)) {
    const item = await treeItem(p, root);
    if (item.contextValue !== "issue" || !labelOf(item).startsWith(`#${issue} - `)) continue;
    for (const child of await children(p, root)) {
      const stageItem = await treeItem(p, child);
      if (stageItem.contextValue !== "stage-complete") continue;
      const stage = String((child as { stage?: unknown }).stage ?? labelOf(stageItem));
      completedStageDescriptions.set(stage, String(stageItem.description ?? ""));
    }
  }
}

function startRecordingStages(): void {
  const p = provider("nightgauge.pipelineView");
  const subscribe = p.onDidChangeTreeData;
  assert.ok(subscribe, "The Pipeline tree provider exposes no onDidChangeTreeData");
  let reading = Promise.resolve();
  // Read in order, one change at a time, so no transition is reordered.
  subscribe(() => {
    reading = reading.then(async () => {
      const stage = await runningStage(p, RUN_ISSUE);
      if (stage && stageTransitions.at(-1) !== stage) stageTransitions.push(stage);
      await recordCompletedStages(p, RUN_ISSUE);
    });
  });
}

interface SeededItem {
  number: number;
  title: string;
  repo: string;
}
interface SeededQueueItem {
  issueNumber: number;
  title: string;
  repo: string;
}
interface SeededRun {
  issueNumber: number;
  title: string;
  stage: string;
}

/** The scenario the launcher handed the daemon. */
function scenario(): {
  state: {
    board: Record<string, SeededItem[]>;
    queue: SeededQueueItem[];
    activeRuns: SeededRun[];
    history: Array<{ title: string }>;
    platform: {
      costByModel: Array<{ modelId: string }>;
      trends: Array<{ totalRuns: number }>;
    };
  };
} {
  const file = process.env.NIGHTGAUGE_DEMO_SCENARIO;
  assert.ok(file, "NIGHTGAUGE_DEMO_SCENARIO is unset — the launcher did not wire it");
  return JSON.parse(fs.readFileSync(file, "utf8"));
}

function scenarioBoard(): Record<string, SeededItem[]> {
  return scenario().state.board;
}

/** The demo workspace's repository, as its config names it. */
function demoRepo(): string {
  const config = fs.readFileSync(`${workspaceRoot()}/.nightgauge/config.yaml`, "utf8");
  const match = /^\s+repo:\s*(\S+)/m.exec(config);
  assert.ok(match, "The demo workspace config names no github.repo");
  return match[1];
}

function eventLog(): Array<{ at: number; event: string; data: Record<string, unknown> }> {
  const file = process.env.NIGHTGAUGE_DEMO_EVENT_LOG;
  if (!file || !fs.existsSync(file)) return [];
  return fs
    .readFileSync(file, "utf8")
    .split("\n")
    .filter((line) => line.trim())
    .map((line) => JSON.parse(line));
}

suite("demo mode", () => {
  test("the extension activates on the demo workspace", async () => {
    materializeDemoWorkspace();
    await extension().activate();
    assert.equal(extension().isActive, true);
  });

  test("the demo daemon's handshake shows the Demo badge", async () => {
    // Any IPC call connects the backend; the handshake follows.
    await vscode.commands.executeCommand("nightgauge.showDashboard");
    const badge = await waitFor(
      () =>
        capturedStatusBarItems().find(
          (item) => item.id === "nightgauge.demoMode" && item.text.includes("Demo")
        ),
      10_000,
      "the Demo status bar badge"
    );
    assert.match(badge.accessibilityInformation?.label ?? "", /demo mode/i);
  });

  test("the scenario waits for its start signal", () => {
    const events = eventLog().map((e) => e.event);
    assert.ok(events.includes("ipc.ready"), "The event log recorded no ipc.ready");
    assert.deepEqual(
      events.filter((e) => e !== "ipc.ready"),
      [],
      "The daemon played scenario steps before the start file existed"
    );
  });

  test("the Repositories tree shows the seeded board counts", async () => {
    const p = provider("nightgauge.repositoriesView");
    // Activation starts WorkspaceManager.initialize() without awaiting it, so
    // the tree can still answer "Initializing..." here; wait that out.
    for (let attempt = 0; attempt < 100; attempt++) {
      const roots = await children(p);
      if (!roots.length || labelOf(await treeItem(p, roots[0])) !== "Initializing...") break;
      await delay(100);
    }
    const seeded = scenarioBoard();
    const shown: Record<string, Record<string, number>> = {};
    const expected: Record<string, Record<string, number>> = {};
    for (const repo of await children(p)) {
      const name = labelOf(await treeItem(p, repo));
      shown[name] = {};
      expected[name] = {};
      for (const status of ["Ready", "In Progress", "Backlog"]) {
        expected[name][status] = (seeded[status] ?? []).filter((i) => i.repo === name).length;
      }
      for (const summary of await children(p, repo)) {
        // A status group's label carries its count once its issues load.
        await children(p, summary);
        const match = /^(Ready|In Progress|Backlog): (\d+) issues?$/.exec(
          labelOf(await treeItem(p, summary))
        );
        if (match) shown[name][match[1]] = Number(match[2]);
      }
    }
    assert.ok(Object.keys(shown).length > 0, "The Repositories tree has no repository");
    assert.ok(
      Object.values(expected).some((counts) => Object.values(counts).some((n) => n > 0)),
      `No seeded issue belongs to a repository the tree shows: ${Object.keys(shown).join(", ")}`
    );
    assert.deepEqual(shown, expected, `Repositories tree:\n${await dumpTree(p)}`);
  });

  test("the Pipeline tree shows the seeded active run", async () => {
    // No event announces a run that was already in flight: the extension
    // asks the daemon's run registry (pipeline.runningSummary) once the
    // Pipeline tree is wired (#2105).
    const p = provider("nightgauge.pipelineView");
    const [seeded] = scenario().state.activeRuns;
    assert.ok(seeded, "The reference scenario seeds no active run");
    const expected = { issue: `#${seeded.issueNumber} - ${seeded.title}`, stage: seeded.stage };
    let shown = await activeRun(p);
    for (let attempt = 0; attempt < 100 && !isDeepStrictEqual(shown, expected); attempt++) {
      await delay(100);
      shown = await activeRun(p);
    }
    assert.deepEqual(shown, expected, `Pipeline tree:\n${await dumpTree(p)}`);
  });

  test("the Pipeline tree shows the seeded queue", async () => {
    const p = provider("nightgauge.pipelineView");
    const expected = scenario().state.queue.map((q) => `#${q.issueNumber} - ${q.title}`);
    let shown: string[] = [];
    for (let attempt = 0; attempt < 50 && shown.length < expected.length; attempt++) {
      shown = [];
      for (const root of await children(p)) {
        if (!/^Queued Issues/.test(labelOf(await treeItem(p, root)))) continue;
        for (const child of await children(p, root)) shown.push(labelOf(await treeItem(p, child)));
      }
      if (shown.length < expected.length) await delay(100);
    }
    assert.deepEqual(shown, expected, `Pipeline tree:\n${await dumpTree(p)}`);
  });

  test("the dashboard Overview shows the seeded totals", async () => {
    const repo = demoRepo();
    const seeded = scenarioBoard();
    const count = (status: string) =>
      (seeded[status] ?? []).filter((item) => item.repo === repo).length;
    const expected = `${count("Ready")} Ready ${count("In Progress")} In Progress ${count("In Review")} In Review ${count("Done")} Done`;
    const upNext = scenario()
      .state.queue.map((q, i) => `#${i + 1} #${q.issueNumber} ${q.title}`)
      .join(" .*");
    await vscode.commands.executeCommand("nightgauge.showDashboard");
    const panel = await waitFor(dashboard, 5_000, "the Dashboard panel");
    for (const listener of panel.messageListeners) {
      await listener({ type: "selectTab", tab: "overview" });
    }
    const overview = () => text(tabPanel(panel.panel.webview.html, "overview"));
    await waitFor(
      () => (overview().includes(`Project Board Summary ↻ ${expected}`) ? true : undefined),
      15_000,
      "the Overview's board summary"
    ).catch(() => undefined);
    const body = overview();
    assert.ok(
      body.includes(`Project Board Summary ↻ ${expected}`),
      `Overview board summary is not "${expected}":\n${body.slice(0, 3000)}`
    );
    assert.match(body, new RegExp(`Up next ${upNext}`), `Overview queue:\n${body.slice(0, 3000)}`);
  });

  test("the Runs, Cost and Trends tabs render the daemon's platform data", async () => {
    // The demo profile holds no session token (ADR-026 section 1); the
    // dashboard's token precheck passes in demo mode (section 6, #2105), so
    // these tabs reach platform.getAnalyticsRuns, getCostAnalytics and
    // getAnalyticsTrends, which the daemon answers from scenario state.
    const state = scenario().state;
    const expected: Record<string, (html: string) => boolean> = {
      runs: (html) => text(html).includes(state.history[0].title),
      cost: (html) => html.includes(`>${state.platform.costByModel[0].modelId}<`),
      trends: (html) => html.includes(`${state.platform.trends[0].totalRuns} runs on `),
    };
    await vscode.commands.executeCommand("nightgauge.showDashboard");
    const panel = await waitFor(dashboard, 5_000, "the Dashboard panel");
    for (const [tab, populated] of Object.entries(expected)) {
      for (const listener of panel.messageListeners) {
        await listener({ type: "selectTab", tab });
      }
      const body = () => tabPanel(panel.panel.webview.html, tab);
      await waitFor(
        () => (populated(body()) ? true : undefined),
        15_000,
        `the ${tab} tab's demo data`
      ).catch(() => undefined);
      assert.ok(
        populated(body()),
        `The ${tab} tab does not show the daemon's data:\n${text(body()).slice(0, 2000)}`
      );
      assert.doesNotMatch(text(body()), /sign-in required/i, `The ${tab} tab asks to sign in`);
    }
  });

  test("the start signal plays the scenario", async () => {
    const startFile = process.env.NIGHTGAUGE_DEMO_START_FILE;
    assert.ok(startFile, "NIGHTGAUGE_DEMO_START_FILE is unset — the launcher did not wire it");
    recordOutboundHttp();
    startRecordingStages();
    fs.writeFileSync(startFile, "");
    await waitFor(
      () => eventLog().find((e) => e.event === "stage.start"),
      15_000,
      "the scenario's first stage.start"
    );
  });

  test("the Pipeline tree's active stage walks every stage in order", async () => {
    await waitFor(
      () => (stageTransitions.includes("pipeline-finish") ? true : undefined),
      25_000,
      "the Pipeline tree to reach pipeline-finish"
    ).catch(() => undefined);
    // Up to the first run's last stage; the scenario then starts a second run.
    const firstRun = stageTransitions.slice(0, stageTransitions.indexOf("pipeline-finish") + 1);
    assert.deepEqual(
      firstRun,
      STAGES,
      `Running-stage transitions: ${stageTransitions.join(" -> ") || "(none)"}`
    );
  });

  test("each completed stage shows its registry phases as N/N, not unreported", () => {
    // The scenario reports each stage's registry phases by name (#2289). With
    // names the registry does not know, the tree back-fills every registry
    // phase as unreported and reads "phases not reported (N)".
    for (const stage of STAGES) {
      const registry = PHASE_REGISTRY[stage as ExecutionStage] ?? [];
      if (registry.length === 0) continue;
      const shown = completedStageDescriptions.get(stage) ?? "(never shown complete)";
      const n = registry.length;
      assert.match(shown, new RegExp(`^${n}/${n} phases`), `${stage}: ${shown}`);
    }
  });

  test(
    "the active dashboard tab follows each UI step",
    async () => {
      const caseStart = Date.now();
      const first = await waitFor(dashboard, 5_000, "the Dashboard panel");
      // The dashboard replaces a panel whose webview never loads (#3975), so
      // read the live panel, not the one the case started with.
      let panel = first;
      const live = () => {
        panel = dashboard() ?? panel;
        return panel;
      };
      const recreation = () =>
        panel === first
          ? ""
          : `  the dashboard replaced its panel after ${first.htmlSetAt.length} html assignments ` +
            "that loaded no document\n";
      const activated = () =>
        panel.posted
          .filter(
            (m): m is { type: string; tab: string } =>
              (m as { type?: unknown }).type === "activateTab"
          )
          .map((m) => m.tab);
      // The dashboard holds an activateTab back until the current document has
      // loaded (#3025), so a missing post means no document reported in after
      // the last re-render: say so, with the re-render and message timings.
      // Whether a document reported in after the last re-render, the one
      // question both failure reports answer.
      const loadVerdict = () =>
        missingLoadReport(panel, caseStart) ?? "a document loaded after the last html assignment";
      const documentLoads = () => {
        const since = (at: number | undefined) =>
          at === undefined ? "never" : `${Date.now() - at}ms ago`;
        return (
          `  html set ${panel.htmlSetAt.length} times, last ${since(panel.htmlSetAt.at(-1))}; ` +
          `last webview message ${since(panel.receivedAt.at(-1))}: ${loadVerdict()}\n` +
          recreation() +
          viewStateLine(panel.viewStates, panel.createdAt)
        );
      };
      // VS Code builds a webview's document only once its panel is laid out
      // visible, and the dashboard holds every activateTab until a document has
      // loaded (#3025). The test makes the panel visible itself instead of
      // relying on no other editor taking group One during startup (#3662);
      // the hold then flushes the held posts once, in order.
      // Logged on a pass too, so a product change that leaves the dashboard
      // hidden still shows up even though the reveal keeps the case green.
      // `panel.visible` is the extension host's cached default until the
      // workbench sends a view-state change, so it is not proof of layout.
      const layoutReported = () => panel.viewStates.some((v) => v.cause === "viewState");
      const visibility = () =>
        `${panel.panel.visible ? "visible" : "hidden"}${
          layoutReported() ? "" : " (host default; no view-state change received)"
        }`;
      console.log(
        `[demo] Dashboard before the test's reveal: ${visibility()}; startupEditor=${String(
          vscode.workspace.getConfiguration("workbench").get("startupEditor")
        )}\n${viewStateLine(panel.viewStates, panel.createdAt)}`
      );
      panel.panel.reveal(vscode.ViewColumn.One, true);
      const shown = await waitFor(() => panel.panel.visible, 5_000, "the Dashboard visible").catch(
        () => false
      );
      assert.ok(
        shown,
        `the Dashboard panel never became visible after reveal: ${visibility()}\n${documentLoads()}`
      );
      // Wait for the condition the verdict asserts: a document reported in
      // after the last html assignment, and the held posts were flushed.
      await waitFor(
        () => {
          const p = live();
          // Without captured assignments the posts alone decide, as before.
          const loaded = !p.htmlCaptured || documentLoadedAfterLastHtml(p);
          return loaded && activated().length >= UI_TABS.length ? true : undefined;
        },
        20_000,
        "a document load report and four activateTab messages"
      ).catch(() => undefined);
      live();
      const missing = panel.htmlCaptured ? missingLoadReport(panel, caseStart) : undefined;
      assert.ok(missing === undefined, `${missing}\n${documentLoads()}`);
      assert.deepEqual(
        activated(),
        UI_TABS,
        `activateTab posts ${JSON.stringify(activated())}, expected ${JSON.stringify(UI_TABS)}\n` +
          documentLoads()
      );
      // The webview's own answer: it activated each tab the way a click does.
      // Each step waits for a selectTab naming its tab that arrived at or after
      // that step's own activateTab post, so a timeout names the step and says
      // whether the post was delivered, late, or never answered (#3025).
      const isType = (m: unknown, type: string): m is { type: string; tab: string } =>
        (m as { type?: unknown }).type === type;
      const postIndexes = panel.posted
        .map((m, i) => (isType(m, "activateTab") ? i : -1))
        .filter((i) => i >= 0);
      const origin = panel.postedAt[postIndexes[0]] ?? Date.now();
      const offset = (at: number) => `+${at - origin}ms`;
      const replyAfter = (tab: string, since: number) =>
        panel.received.findIndex(
          (m, i) => isType(m, "selectTab") && m.tab === tab && panel.receivedAt[i] >= since
        );
      // The latest evidence, at or after `since`, that the webview is live: the
      // step's own post being delivered, or any message the webview sent.
      const lastSignOfLife = (p: number, since: number) => {
        let latest = since;
        if (panel.delivered[p] === true) latest = Math.max(latest, panel.deliveredAt[p] ?? since);
        for (const at of panel.receivedAt) if (at >= since) latest = Math.max(latest, at);
        return latest;
      };
      const report = (gaveUpAt: number) => {
        const steps = UI_TABS.map((tab, step) => {
          const p = postIndexes[step];
          const postedAt = panel.postedAt[p];
          const r = replyAfter(tab, postedAt);
          const reply = r >= 0 ? offset(panel.receivedAt[r]) : "none";
          const deliveredAt = panel.deliveredAt[p];
          return `  ${step + 1}. ${tab}: posted ${offset(postedAt)}, delivered ${String(
            panel.delivered[p]
          )}${deliveredAt === undefined ? "" : ` at ${offset(deliveredAt)}`}, reply ${reply}`;
        });
        const sequence = panel.received
          .map((m, i) => (isType(m, "selectTab") ? `${m.tab}@${offset(panel.receivedAt[i])}` : ""))
          .filter(Boolean);
        const lastMessage = panel.receivedAt.at(-1);
        const lastHtml = panel.htmlSetAt.at(-1);
        return [
          ...steps,
          `  selectTab received: ${sequence.join(", ") || "none"}`,
          `  last webview message at ${lastMessage === undefined ? "never" : offset(lastMessage)}`,
          `  html set ${panel.htmlSetAt.length} times, last at ${
            lastHtml === undefined ? "never" : offset(lastHtml)
          }`,
          `  ${loadVerdict()}`,
          ...[recreation().trimEnd()].filter(Boolean),
          viewStateLine(panel.viewStates, panel.createdAt),
          `  gave up at ${offset(gaveUpAt)}`,
        ].join("\n");
      };
      // The wait follows the webview's liveness, not a fixed bound (#2747
      // ADR-002). A post VS Code refused (`delivered === false`) fails at once:
      // the webview was not there to receive it. Otherwise the step may run
      // until REPLY_QUIET_MS pass with no sign of life (its post delivered, or
      // any message from the webview), so a busy webview that is still talking
      // gets more time and a silent one fails. STEP_REPLY_CEILING_MS is the hang
      // guard: a live webview answers in well under a second (#2950 ADR-002).
      const REPLY_QUIET_MS = 30_000;
      const STEP_REPLY_CEILING_MS = 90_000;
      for (const [step, tab] of UI_TABS.entries()) {
        const p = postIndexes[step];
        const postedAt = panel.postedAt[p];
        // Resolves to true on a reply, or to the reason the step gave up.
        const verdict = await waitFor<true | string>(
          () => {
            if (replyAfter(tab, postedAt) >= 0) return true;
            const now = Date.now();
            if (panel.delivered[p] === false) {
              return "VS Code refused its activateTab post (delivered false)";
            }
            if (now - lastSignOfLife(p, postedAt) >= REPLY_QUIET_MS) {
              return `the webview was silent for ${REPLY_QUIET_MS}ms`;
            }
            if (now - postedAt >= STEP_REPLY_CEILING_MS) {
              return `the webview was live but sent no reply within ${STEP_REPLY_CEILING_MS}ms`;
            }
            return undefined;
          },
          // The probe decides; this outer bound only backs up the ceiling.
          STEP_REPLY_CEILING_MS + 1_000,
          `step ${step + 1} (${tab}) selectTab reply`
        ).catch(() => `no reply within ${STEP_REPLY_CEILING_MS}ms`);
        if (verdict !== true) {
          const why = verdict;
          assert.fail(
            `step ${step + 1} (${tab}): no selectTab reply: ${why}\n${report(Date.now())}`
          );
        }
      }
    },
    // The harness's 30 s default would cut the wait off before a step's own
    // verdict and report could print (#2747): 5 s for the panel, 5 s for it to
    // be visible, 20 s for the posts, then up to STEP_REPLY_CEILING_MS from the
    // first post.
    { timeoutMs: 150_000 }
  );

  test("the scenario played to its end without outbound HTTP", async () => {
    await waitFor(
      () => eventLog().find((e) => e.event === "pipeline.complete"),
      20_000,
      "pipeline.complete in the event log"
    );
    for (const restore of restoreHttp.splice(0)) restore();
    assert.deepEqual(outbound, [], "The extension made outbound HTTP calls in demo mode");
  });
});
