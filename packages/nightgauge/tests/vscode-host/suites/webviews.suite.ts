/**
 * Every webview panel the extension can open: does it create, render a
 * non-empty body, and dispose cleanly?
 *
 * Twelve `createWebviewPanel` call sites exist under `src/`. Nine are
 * reachable through a registered command and are opened that way, because
 * that exercises the *activated* extension's real instance — its real
 * services, its real extension context. Three have no command that can reach
 * them from a cold window (`PipelineSummary` only with real pipeline state on
 * disk; `ApprovalDialog` and `RecoveryDialog` have no command at all) and are
 * constructed directly from the view class.
 *
 * The direct-construction cases are honest about what they cover: a second
 * copy of the module, bundled into this test, not the copy inside
 * `dist/extension.cjs`. They still answer the smoke question — the class
 * builds a panel and renders HTML — but they do not prove the wiring that
 * would call them in production exists. `RecoveryDialog` is now constructed
 * from `registerRetryCommands`, but that path only opens after a
 * recovery-shaped retry failure, so this suite still constructs the panel
 * directly rather than invoking `nightgauge.retryStage`.
 *
 * What is deliberately NOT here: any assertion about the *content* of the
 * rendered body. "Does it come up with the right data" is the data-arrival
 * tier (#746). This tier asks only "does it come up".
 */

import * as assert from "node:assert/strict";
import * as vscode from "vscode";
import { suite, test } from "../harness.js";
import { capturedPanels, panelsCreatedBy, type CapturedPanel } from "../observe.js";
import {
  delay,
  materializePopulatedFixture,
  waitFor,
  waitForRenderThenDispose,
} from "../fixture.js";
import { extension } from "./activation.suite.js";
import { assignmentsBeforeFirstLoad } from "../../launcher/documentLoad.js";

import { PipelineSummary } from "../../../src/views/summary/PipelineSummary.js";
import { ApprovalDialog } from "../../../src/views/approval/ApprovalDialog.js";
import { RecoveryDialog } from "../../../src/views/recovery/RecoveryDialog.js";
import type { PipelineState } from "../../../src/services/PipelineStateService.js";

/**
 * How long a panel gets to assign `webview.html` after it is created.
 *
 * Why 5 s stays, measured rather than asserted (#1327): every case prints
 * `render-ms <panel> <n>` so the distribution is visible in each CI run. The
 * first hosted run with that logging (PR #1441, 2026-09-04) measured the two
 * heaviest panels at Dashboard 203 ms and BrownfieldDashboard 201 ms, with
 * every other panel at 0 ms (rendered before the first probe) — roughly 25x
 * headroom under this budget. The 5 074 ms failure that motivated the issue
 * was therefore runner starvation, not render cost, so the budget is not
 * widened and the render is not "made faster"; what changed is that a
 * timed-out render now still disposes its panel, so one starved run reports
 * as one failure instead of cascading into the leaked-panel assertion. If a
 * future run shows the heavy panels drifting toward the budget, the per-case
 * `render-ms` lines are the measurement to derive a new one from.
 */
const RENDER_BUDGET_MS = 5_000;

interface PanelCase {
  /** Human name, as used in the issue's list of twelve. */
  name: string;
  /** The `viewType` string passed to `createWebviewPanel`. */
  viewType: string;
  /** How the panel is brought up. */
  open: () => Promise<void>;
  /** True when `open()` goes through a registered command. */
  viaCommand?: string;
  /**
   * Also require the panel's first document to report in after exactly one
   * html assignment before it is disposed (#3984).
   */
  loadCheck?: boolean;
}

function extensionUri(): vscode.Uri {
  return extension().extensionUri;
}

/**
 * A pipeline state minimal enough to render a summary and shaped like the
 * real one. Content is irrelevant to this tier; the panel only has to build.
 */
const SMOKE_PIPELINE_STATE: PipelineState = {
  issue_number: 745,
  title: "VSCode host smoke tests",
  branch: "feat/745-vscode-host-smoke-tests",
  // All six stage keys are present deliberately. `getStageTimelineHtml()`
  // indexes `state.stages[name].status` for every name in its own hardcoded
  // stage order with no guard, so a state missing any one of them throws and
  // the panel renders nothing — see known-issues.ts. A smoke fixture that
  // tripped that would be testing the fixture, not the panel.
  stages: {
    "issue-pickup": { status: "complete" },
    "feature-planning": { status: "complete" },
    "feature-dev": { status: "complete" },
    "feature-validate": { status: "complete" },
    "pr-create": { status: "complete" },
    "pr-merge": { status: "complete" },
  },
  started_at: "2026-08-19T00:00:00Z",
  updated_at: "2026-08-19T01:00:00Z",
};

const PANEL_CASES: PanelCase[] = [
  {
    name: "Dashboard",
    viewType: "nightgaugeDashboard",
    viaCommand: "nightgauge.showDashboard",
    open: () => run("nightgauge.showDashboard"),
    loadCheck: true,
  },
  {
    name: "SettingsPanel",
    viewType: "nightgaugeSettings",
    viaCommand: "nightgauge.showSettings",
    open: () => run("nightgauge.showSettings"),
  },
  {
    name: "OutputWindow",
    viewType: "nightgaugeOutputWindow",
    viaCommand: "nightgauge.showOutputWindow",
    open: () => run("nightgauge.showOutputWindow"),
  },
  {
    name: "BrownfieldDashboard",
    viewType: "nightgaugeBrownfieldDashboard",
    viaCommand: "nightgauge.showBrownfieldDashboard",
    // Refuses with a warning when the workspace has no `.nightgauge/`, which
    // is why the populated fixture is materialized before this suite runs.
    open: () => run("nightgauge.showBrownfieldDashboard"),
  },
  {
    name: "GettingStartedPanel",
    viewType: "nightgaugeGettingStarted",
    viaCommand: "nightgauge.showGettingStarted",
    open: () => run("nightgauge.showGettingStarted"),
  },
  {
    name: "NotifierSettingsPanel",
    viewType: "nightgaugeNotifierSettings",
    viaCommand: "nightgauge.showNotifierSettings",
    open: () => run("nightgauge.showNotifierSettings"),
  },
  {
    name: "TelemetrySettingsPanel",
    viewType: "nightgaugeTelemetrySettings",
    viaCommand: "nightgauge.openTelemetrySettingsPanel",
    open: () => run("nightgauge.openTelemetrySettingsPanel"),
  },
  {
    name: "KnowledgeValueDashboard",
    viewType: "nightgaugeKnowledgeValueDashboard",
    viaCommand: "nightgauge.openKnowledgeValueDashboard",
    open: () => run("nightgauge.openKnowledgeValueDashboard"),
  },
  {
    name: "DoctorPanel",
    viewType: "nightgaugeDoctor",
    // The panel runs doctor.run against the demo daemon, which answers it
    // with fictional findings.
    viaCommand: "nightgauge.runDoctor",
    open: () => run("nightgauge.runDoctor"),
  },
  {
    name: "PipelineSummary",
    viewType: "nightgaugePipelineSummary",
    // `nightgauge.showPipelineSummary` bails with a warning unless
    // PipelineStateService can read real completed-run state.
    open: async () => {
      await new PipelineSummary(extensionUri()).show(SMOKE_PIPELINE_STATE);
    },
  },
  {
    name: "ApprovalDialog",
    viewType: "nightgaugeApprovalDialog",
    // `show()` resolves only when the user acts, so it is intentionally not
    // awaited here; the case disposes the panel, which settles it.
    open: async () => {
      void new ApprovalDialog(extensionUri()).show(
        "planning" as never,
        745,
        "# Plan\n\nvscode-host smoke tier.\n"
      );
      await delay(0);
    },
  },
  {
    name: "RecoveryDialog",
    viewType: "nightgaugeRecoveryDialog",
    open: async () => {
      void new RecoveryDialog(extensionUri()).show({
        issueNumber: 745,
        triggeringStage: "feature-dev",
        producingStage: "planning",
        errorKind: "MISSING_INPUT_FILE",
        errorDetail: "vscode-host smoke tier",
        runState: "paused",
        availableActions: ["open-run-state-directory", "cancel"],
      });
      await delay(0);
    },
  },
];

async function run(command: string): Promise<void> {
  await vscode.commands.executeCommand(command);
}

/** Dispose any live panel of this viewType so the next open really creates one. */
async function closeExistingPanels(viewType: string): Promise<void> {
  const live = capturedPanels().filter((entry) => entry.viewType === viewType && !entry.disposed);
  for (const entry of live) {
    entry.panel.dispose();
  }
  if (live.length > 0) {
    await waitFor(
      () => live.every((entry) => entry.disposed) || undefined,
      2_000,
      `pre-existing ${viewType} panel(s) to dispose`
    );
  }
}

suite("webviews", () => {
  test("the populated fixture is in place", () => {
    // Idempotent, and repeated here so this suite does not depend on the
    // tree-view suite having run first.
    materializePopulatedFixture();
  });

  test("all twelve createWebviewPanel call sites are covered by a case", () => {
    // A count, not a list of files — but it is derived from the case table,
    // so adding a thirteenth panel without a case fails here rather than
    // going unnoticed. The companion grep lives in docs/TESTING.md.
    assert.equal(PANEL_CASES.length, 12);
    const viewTypes = PANEL_CASES.map((entry) => entry.viewType);
    assert.equal(new Set(viewTypes).size, 12, "Duplicate viewType in the panel case table");
  });

  for (const panelCase of PANEL_CASES) {
    test(`${panelCase.name} creates, renders, and disposes`, async () => {
      // Every one of these views is a singleton that reveals an existing
      // panel instead of building a new one. `GettingStartedPanel` is already
      // open by the time this suite runs — `activate()` auto-opens it once
      // per installation, and a fresh --user-data-dir is always the first
      // time — so without this, its case would assert on a panel nobody
      // created and pass for the wrong reason.
      await closeExistingPanels(panelCase.viewType);

      const created = await panelsCreatedBy(async () => {
        await panelCase.open();
      });

      const match = created.find((entry) => entry.viewType === panelCase.viewType);
      assert.ok(
        match,
        `Opening ${panelCase.name}` +
          (panelCase.viaCommand ? ` via ${panelCase.viaCommand}` : "") +
          ` created no webview panel with viewType "${panelCase.viewType}". ` +
          `Panels created instead: ${JSON.stringify(created.map((entry) => entry.viewType))}`
      );

      // Elapsed time is logged and the panel is disposed unconditionally —
      // pass or timeout — so a render that never settles cannot skip
      // disposal and cascade into "no panel from this suite is left open"
      // as a second, unrelated-looking failure (#1327).
      // A load-checked case also waits, within the same budget, for the first
      // document to report in, so the count below is read before disposal.
      let assignmentsBeforeLoad: number | undefined;
      const html = await waitForRenderThenDispose(
        panelCase.name,
        () => {
          const body = match.panel.webview.html;
          if (!body || body.trim().length === 0) return undefined;
          if (!panelCase.loadCheck || !match.htmlCaptured) return body;
          assignmentsBeforeLoad = assignmentsBeforeFirstLoad(match);
          return assignmentsBeforeLoad === undefined ? undefined : body;
        },
        RENDER_BUDGET_MS,
        () => match.panel.dispose()
      );
      assert.ok(html.length > 0);
      if (panelCase.loadCheck && !match.htmlCaptured) {
        console.log(`[webviews] ${panelCase.name}: load check did not run (html not captured)`);
      } else if (panelCase.loadCheck) {
        // The dashboard defers every render while a document loads (#3984):
        // more than one assignment here is the churn that kept #3975's panel
        // from ever loading.
        assert.equal(
          assignmentsBeforeLoad,
          1,
          `${panelCase.name}'s first document loaded after ${String(assignmentsBeforeLoad)} ` +
            "html assignments " +
            `(${match.htmlSetAt.length} in total, ${match.receivedAt.length} webview messages)`
        );
      }

      await waitFor(
        () => match.disposed || undefined,
        2_000,
        `${panelCase.name} to fire onDidDispose`
      );
    });
  }

  test("no panel from this suite is left open", () => {
    const leaked = capturedPanels().filter((entry: CapturedPanel) => !entry.disposed);
    assert.deepEqual(
      leaked.map((entry) => entry.viewType),
      [],
      "Panels still open at the end of the webview suite"
    );
  });
});
