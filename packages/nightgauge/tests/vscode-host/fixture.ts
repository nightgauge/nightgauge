/**
 * Fixture-workspace helpers for the VSCode host smoke tier.
 *
 * The tier runs against ONE VSCode window, and moves that window's single
 * workspace folder between two states:
 *
 *   empty     — the folder as opened: no `.nightgauge/` at all. Nothing in
 *               `activationEvents` matches, so the extension is inert until
 *               the activation suite calls `activate()` explicitly. That is
 *               what makes "was activation clean" answerable at all: if the
 *               window auto-activated on open, activation would race the
 *               loading of this test module and any rejection it threw would
 *               already be lost by the time observers were installed.
 *   populated — `.nightgauge/{config.yaml,pipeline/state.json,knowledge/…}`
 *               copied in from `tests/fixtures/vscode-host/populated/`.
 *
 * One window rather than two launches: a second `runTests()` costs another
 * VSCode boot for no additional signal, and the empty→populated transition
 * has to be observable from inside a single process anyway for the tree-view
 * cases to compare the two.
 */

import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import * as vscode from "vscode";
import { placeCloneData } from "../../demo/workspace-clone";
import { redateWorkspace } from "../../demo/workspace-dates";

/** Absolute path of the (temp) folder VSCode opened as the workspace. */
export function workspaceRoot(): string {
  const folder = vscode.workspace.workspaceFolders?.[0];
  if (!folder) {
    throw new Error(
      "No workspace folder is open. The launcher must pass a folder to " +
        "runTests({ launchArgs: [folder] }) — several providers are only constructed " +
        "when a workspace root exists, so a folderless window would silently test less."
    );
  }
  return folder.uri.fsPath;
}

/** Source tree holding the committed `populated` fixture content. */
function populatedFixtureSource(): string {
  const source = process.env.NIGHTGAUGE_HOST_FIXTURE_SOURCE;
  if (!source) {
    throw new Error(
      "NIGHTGAUGE_HOST_FIXTURE_SOURCE is unset — the launcher did not pass the fixture " +
        "path through extensionTestsEnv."
    );
  }
  if (!fs.existsSync(source)) {
    throw new Error(`Fixture source does not exist: ${source}`);
  }
  return source;
}

export function isPopulated(): boolean {
  return fs.existsSync(path.join(workspaceRoot(), ".nightgauge"));
}

/**
 * Copy the committed `populated` fixture into the open workspace folder.
 *
 * Deliberately additive and idempotent: providers may already hold a handle
 * to the folder, and nothing here should invalidate it. The main window's
 * folder is not a git repository, so the fixture's `.nightgauge/pipeline/`
 * is working-tree content the extension does not read as per-clone data
 * (ADR-024 § 7); no case asserts on it.
 */
export function materializePopulatedFixture(): void {
  const root = workspaceRoot();
  copyTree(populatedFixtureSource(), root);
  if (!isPopulated()) {
    throw new Error(`Populated fixture did not land under ${root}/.nightgauge`);
  }
}

/** One instant per window, so every copy of the demo workspace is dated alike. */
const DEMO_EPOCH_MS = Date.now();

/**
 * Copy the committed demo workspace (`demo/workspace/`, #2107) over the open
 * workspace folder, re-dated to this window's start as `npm run demo` does
 * (#2285). The folder becomes a git repository and the per-clone data the
 * source stages under `.nightgauge/<class>` lands in its clone directory (the
 * per-checkout data, e.g. `.nightgauge/health`, in its checkout directory),
 * where the extension reads it (`demo/workspace-clone.ts`, ADR-024 § 7).
 * Only the demo window calls this, before its first activation, so the main
 * window's folder stays a plain folder outside any git repository.
 */
export function materializeDemoWorkspace(): void {
  const source = process.env.NIGHTGAUGE_HOST_DEMO_WORKSPACE;
  if (!source || !fs.existsSync(source)) {
    throw new Error(`NIGHTGAUGE_HOST_DEMO_WORKSPACE is unset or missing: ${source}`);
  }
  // Re-date a staged copy, not the open folder, which may hold other files.
  const staged = fs.mkdtempSync(path.join(os.tmpdir(), "nightgauge-demo-workspace-"));
  try {
    copyTree(source, staged);
    redateWorkspace(staged, DEMO_EPOCH_MS);
    placeCloneData(staged, workspaceRoot());
    copyTree(staged, workspaceRoot());
  } finally {
    fs.rmSync(staged, { recursive: true, force: true });
  }
}

function copyTree(from: string, to: string): void {
  fs.mkdirSync(to, { recursive: true });
  for (const entry of fs.readdirSync(from, { withFileTypes: true })) {
    const src = path.join(from, entry.name);
    const dest = path.join(to, entry.name);
    if (entry.isDirectory()) {
      copyTree(src, dest);
    } else if (entry.isFile()) {
      fs.copyFileSync(src, dest);
    }
  }
}

/** Resolve after `ms`, without blocking the extension host. */
export function delay(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

/**
 * Poll `probe` until it returns a truthy value or the budget runs out.
 *
 * Webview HTML is assigned synchronously by most of these views but
 * asynchronously by a few (the Dashboard renders after its first data read),
 * so "is the body non-empty" is a question with a settling time.
 *
 * `probe` may return a Promise; it is awaited on each 50ms poll. The optional
 * `detail` runs once, at timeout, and its text is appended to the error after
 * a colon, so a failure names the last state the probe observed.
 */
export async function waitFor<T>(
  probe: () => T | undefined | null | Promise<T | undefined | null>,
  budgetMs: number,
  what: string,
  detail?: () => string | Promise<string>
): Promise<T> {
  const deadline = Date.now() + budgetMs;
  for (;;) {
    const value = await probe();
    if (value) {
      return value;
    }
    if (Date.now() >= deadline) {
      let suffix = "";
      if (detail) {
        try {
          suffix = `: ${await detail()}`;
        } catch (error) {
          suffix = `: (detail failed: ${error instanceof Error ? error.message : String(error)})`;
        }
      }
      throw new Error(`Timed out after ${budgetMs}ms waiting for ${what}${suffix}`);
    }
    await delay(50);
  }
}

/**
 * Wait for a panel's render probe to succeed, then dispose it — with the
 * elapsed time logged and the disposal run unconditionally, pass or fail.
 *
 * #1327: on main's own post-merge run (0415c27c, run 33688162874), Dashboard's
 * first render crossed a uniform render budget by ~74ms under hosted-runner
 * load. The webview suite's dispose call sat *after* the awaited render
 * probe with nothing guarding it, so the timeout skipped disposal and the
 * one flake reported as two failures: the render timeout itself, then "no
 * panel from this suite is left open" as an unrelated-looking follow-on.
 *
 * `dispose` now runs in a `finally`, so a hung render still releases its
 * panel. The elapsed time is logged in a grep-able `render-ms <name> <ms>`
 * line on every case — including a failure — so the distribution is visible
 * in raw CI output regardless of whether this mechanism ever fires again.
 */
export async function waitForRenderThenDispose<T>(
  name: string,
  probe: () => T | undefined | null,
  budgetMs: number,
  dispose: () => void,
  log: (line: string) => void = console.log
): Promise<T> {
  const startedAt = Date.now();
  try {
    return await waitFor(probe, budgetMs, `${name} to render a non-empty body`);
  } finally {
    log(`render-ms ${name} ${Date.now() - startedAt}`);
    dispose();
  }
}
