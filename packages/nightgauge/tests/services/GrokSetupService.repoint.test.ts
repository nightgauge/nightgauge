/**
 * Re-pointing a Grok plugin installed from a version-keyed extension
 * directory to the stable marketplace copy (#2802).
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import * as fs from "fs";
import * as os from "os";
import * as path from "path";
import { resetMainChannelForTests } from "../../src/utils/logger";

const mockExecAsync = vi.hoisted(() => vi.fn());
const appended = vi.hoisted(() => [] as string[]);

vi.mock("vscode", () => ({
  window: {
    createOutputChannel: vi.fn(() => ({
      show: vi.fn(),
      appendLine: vi.fn((line: string) => appended.push(line.replace(/^\[grok-setup\] /, ""))),
      dispose: vi.fn(),
    })),
    showInformationMessage: vi.fn(),
    showErrorMessage: vi.fn(),
    showWarningMessage: vi.fn(),
  },
  workspace: {
    getConfiguration: vi.fn(() => ({ get: vi.fn().mockReturnValue(true) })),
    workspaceFolders: [],
  },
}));

vi.mock("child_process", () => ({ exec: vi.fn(), execFile: vi.fn() }));
vi.mock("util", () => ({ promisify: vi.fn(() => mockExecAsync) }));

interface Entry {
  name: string;
  source: string;
}

function cliError(message: string): Error {
  return Object.assign(new Error(`Command failed: grok\n${message}`), { stderr: message });
}

interface Marketplace {
  name: string;
  kind: string;
  source: { path: string };
}

/**
 * A stateful fake grok: `plugins` is the installed list; uninstall drops the first entry.
 * `marketplace remove <path>` drops that marketplace and its plugins; `removeError` fails
 * the removal of `removeErrorPath` (every path when unset).
 */
function fakeGrok(opts: {
  plugins: Entry[];
  addError?: Error;
  cli?: boolean;
  marketplaces?: Marketplace[];
  listMarketplacesError?: Error;
  removeError?: Error;
  removeErrorPath?: string;
  /** `plugin list` fails on this 1-based call and every later one. */
  listPluginsErrorFrom?: number;
}): {
  plugins: Entry[];
  marketplaces: Marketplace[];
} {
  const state = { plugins: [...opts.plugins], marketplaces: [...(opts.marketplaces ?? [])] };
  let listCalls = 0;
  mockExecAsync.mockImplementation(async (cmd: unknown, args?: unknown) => {
    const argv = Array.isArray(args) ? (args as string[]) : [];
    const command = typeof cmd === "string" ? cmd : "";
    if (opts.cli === false) {
      throw Object.assign(new Error("spawn grok ENOENT"), { code: "ENOENT" });
    }
    if (command.includes("--version")) return { stdout: "grok 1.0.0", stderr: "" };
    if (argv[1] === "list") {
      listCalls++;
      if (opts.listPluginsErrorFrom !== undefined && listCalls >= opts.listPluginsErrorFrom) {
        throw cliError("list failed");
      }
      return { stdout: JSON.stringify(state.plugins), stderr: "" };
    }
    if (argv[1] === "marketplace" && argv[2] === "list") {
      if (opts.listMarketplacesError) throw opts.listMarketplacesError;
      return { stdout: JSON.stringify(state.marketplaces), stderr: "" };
    }
    if (argv[1] === "marketplace" && argv[2] === "remove") {
      const dir = argv[3];
      if (opts.removeError && (!opts.removeErrorPath || opts.removeErrorPath === dir)) {
        throw opts.removeError;
      }
      state.marketplaces = state.marketplaces.filter((m) => m.source.path !== dir);
      state.plugins = state.plugins.filter((p) => !p.source.startsWith(dir + path.sep));
      return { stdout: "", stderr: "" };
    }
    if (argv[1] === "marketplace" && argv[2] === "add") {
      if (opts.addError) throw opts.addError;
      return { stdout: "", stderr: "" };
    }
    if (argv[1] === "uninstall") {
      state.plugins.shift();
      return { stdout: "", stderr: "" };
    }
    if (argv[1] === "install") {
      state.plugins.push({ name: "nightgauge", source: argv[2] });
      return { stdout: "", stderr: "" };
    }
    return { stdout: "", stderr: "" };
  });
  return state;
}

function makeContext(extensionPath: string, installedVersion?: string) {
  return {
    globalState: {
      get: vi.fn((key: string, def?: unknown) =>
        key === "nightgauge.grokSetup.installedVersion" ? (installedVersion ?? def) : def
      ),
      update: vi.fn().mockResolvedValue(undefined),
    },
    extensionPath,
    globalStorageUri: {
      fsPath: path.join(path.dirname(path.dirname(extensionPath)), "globalStorage"),
    },
    extension: { packageJSON: { version: "2.0.0" } },
  };
}

function calls(sub: string): string[][] {
  return mockExecAsync.mock.calls
    .map((c) => (Array.isArray(c[1]) ? (c[1] as string[]) : []))
    .filter((argv) => argv[1] === sub);
}

describe("GrokSetupService re-point (#2802)", () => {
  let tmpRoot: string;
  let extensionPath: string;
  let stable: string;
  let stablePlugin: string;
  let stalePlugin: string;
  let prevGrokHome: string | undefined;

  beforeEach(async () => {
    vi.clearAllMocks();
    appended.length = 0;
    resetMainChannelForTests();
    tmpRoot = fs.mkdtempSync(path.join(os.tmpdir(), "ng-grok-repoint-"));
    extensionPath = path.join(tmpRoot, "extensions", "nightgauge.nightgauge-1.0.0");
    const dist = path.join(extensionPath, "dist");
    stalePlugin = path.join(dist, "claude-plugins", "nightgauge");
    fs.mkdirSync(path.join(stalePlugin, "skills", "issue-create"), { recursive: true });
    fs.writeFileSync(path.join(stalePlugin, "skills", "issue-create", "SKILL.md"), "# x\n");
    fs.mkdirSync(path.join(dist, ".claude-plugin"), { recursive: true });
    fs.writeFileSync(path.join(dist, ".claude-plugin", "marketplace.json"), "{}");
    fs.mkdirSync(path.join(dist, "skills", "nightgauge-issue-create"), { recursive: true });
    fs.writeFileSync(path.join(dist, "skills", "nightgauge-issue-create", "SKILL.md"), "# s\n");
    stable = path.join(tmpRoot, "globalStorage", "claude-marketplace");
    stablePlugin = path.join(stable, "claude-plugins", "nightgauge");
    prevGrokHome = process.env.GROK_HOME;
    process.env.GROK_HOME = path.join(tmpRoot, "grok-home");
    const vscode = await import("vscode");
    vi.mocked(vscode.window.showInformationMessage).mockResolvedValue("Install" as never);
  });

  afterEach(() => {
    if (prevGrokHome === undefined) delete process.env.GROK_HOME;
    else process.env.GROK_HOME = prevGrokHome;
    fs.rmSync(tmpRoot, { recursive: true, force: true });
  });

  async function runSetup(installedVersion?: string, viaActivation = false): Promise<void> {
    if (installedVersion) {
      // An earlier version installed the skills, so activation re-syncs.
      const skill = path.join(tmpRoot, "grok-home", "skills", "nightgauge-issue-create");
      fs.mkdirSync(skill, { recursive: true });
      fs.writeFileSync(path.join(skill, "SKILL.md"), "# old\n");
      fs.writeFileSync(path.join(skill, ".nightgauge-installed"), "x");
    }
    const { GrokSetupService } = await import("../../src/services/GrokSetupService");
    const service = new GrokSetupService(makeContext(extensionPath, installedVersion) as never);
    if (viaActivation) await service.checkAndPromptSetup();
    else await service.showSetupPrompt();
  }

  const warnings = (): string[] => appended.filter((l) => l.startsWith("WARNING"));
  const already = (): Error => cliError(`Error: Marketplace source already configured: ${stable}`);

  it("fresh install adds the stable source and installs from it, silently", async () => {
    const state = fakeGrok({ plugins: [] });
    await runSetup();
    expect(calls("marketplace")).toContainEqual(["plugin", "marketplace", "add", stable]);
    expect(calls("install")).toEqual([["plugin", "install", stablePlugin, "--trust"]]);
    expect(state.plugins).toEqual([{ name: "nightgauge", source: stablePlugin }]);
    expect(warnings()).toEqual([]);
  });

  it("re-points a version-keyed entry by uninstall then install from stable", async () => {
    const state = fakeGrok({
      plugins: [{ name: "nightgauge", source: stalePlugin }],
      addError: already(),
    });
    await runSetup();
    expect(calls("uninstall")).toEqual([["plugin", "uninstall", "nightgauge", "--confirm"]]);
    expect(calls("install")).toEqual([["plugin", "install", stablePlugin, "--trust"]]);
    expect(state.plugins).toEqual([{ name: "nightgauge", source: stablePlugin }]);
    expect(calls("marketplace").some((a) => a[2] === "remove")).toBe(false);
    expect(appended).toContain(`✓ Grok plugin repointed to ${stablePlugin}`);
    expect(warnings()).toEqual([]);
  });

  it("is a no-op when only the stable entry exists", async () => {
    fakeGrok({ plugins: [{ name: "nightgauge", source: stablePlugin }], addError: already() });
    await runSetup();
    expect(calls("install")).toEqual([]);
    expect(calls("uninstall")).toEqual([]);
    expect(calls("update")).toEqual([]);
    expect(warnings()).toEqual([]);
  });

  it("warns on a genuine marketplace add failure", async () => {
    fakeGrok({ plugins: [], addError: cliError("network unreachable") });
    await runSetup();
    expect(
      warnings().some((l) => l.startsWith("WARNING: grok plugin marketplace add failed"))
    ).toBe(true);
  });

  it("keeps uninstalling until no stale entry remains, then reinstalls stable", async () => {
    const state = fakeGrok({
      plugins: [
        { name: "nightgauge", source: stablePlugin },
        { name: "nightgauge", source: stalePlugin },
      ],
      addError: already(),
    });
    await runSetup();
    expect(calls("uninstall")).toHaveLength(2);
    expect(state.plugins).toEqual([{ name: "nightgauge", source: stablePlugin }]);
    expect(warnings()).toEqual([]);
  });

  it("re-points on the activation upgrade re-sync", async () => {
    const state = fakeGrok({ plugins: [{ name: "nightgauge", source: stalePlugin }] });
    await runSetup("1.0.0", true);
    expect(calls("uninstall")).toHaveLength(1);
    expect(state.plugins).toEqual([{ name: "nightgauge", source: stablePlugin }]);
  });

  it("leaves a stable entry alone on the upgrade re-sync", async () => {
    fakeGrok({ plugins: [{ name: "nightgauge", source: stablePlugin }] });
    await runSetup("1.0.0", true);
    expect(calls("list")).toHaveLength(1);
    expect(calls("install")).toEqual([]);
    expect(calls("uninstall")).toEqual([]);
  });

  it("issues no plugin calls on the upgrade re-sync without the grok CLI", async () => {
    fakeGrok({ plugins: [], cli: false });
    await runSetup("1.0.0", true);
    expect(mockExecAsync.mock.calls.filter((c) => Array.isArray(c[1]))).toEqual([]);
  });

  describe("dead marketplace sources (#3050)", () => {
    const local = (name: string, dir: string): Marketplace => ({
      name,
      kind: "local",
      source: { path: dir },
    });
    const removes = (): string[][] => calls("marketplace").filter((a) => a[2] === "remove");

    it("removes dead nightgauge marketplaces and reinstalls from stable", async () => {
      const gone = path.join(tmpRoot, "extensions", "nightgauge.nightgauge-0.9.0", "dist");
      const goneToo = path.join(tmpRoot, "gone-fork");
      const state = fakeGrok({
        plugins: [{ name: "nightgauge", source: path.join(gone, "claude-plugins", "nightgauge") }],
        marketplaces: [local("nightgauge", gone), local("nightgauge-foo", goneToo)],
      });
      await runSetup();
      expect(removes()).toEqual([
        ["plugin", "marketplace", "remove", gone],
        ["plugin", "marketplace", "remove", goneToo],
      ]);
      expect(appended).toContain(`Removed dead Grok marketplace ${gone}`);
      expect(state.plugins).toEqual([{ name: "nightgauge", source: stablePlugin }]);
      expect(warnings()).toEqual([]);
    });

    it("never removes a live or foreign marketplace", async () => {
      const otherLive = path.join(tmpRoot, "extensions");
      fakeGrok({
        plugins: [],
        marketplaces: [
          local("nightgauge", stable),
          local("nightgauge-dev", otherLive),
          local("someone-else", path.join(tmpRoot, "missing")),
          local("nightgaugefoo", path.join(tmpRoot, "missing")),
          { name: "nightgauge", kind: "git", source: { path: path.join(tmpRoot, "missing") } },
          local("nightgauge", "relative/missing"),
        ],
      });
      await runSetup();
      expect(removes()).toEqual([]);
      expect(warnings()).toEqual([]);
    });

    it("warns and still installs when the marketplace list is unreadable", async () => {
      const state = fakeGrok({ plugins: [], listMarketplacesError: cliError("boom") });
      await runSetup();
      expect(
        warnings().some((l) => l.startsWith("WARNING: could not read Grok's marketplaces"))
      ).toBe(true);
      expect(removes()).toEqual([]);
      expect(state.plugins).toEqual([{ name: "nightgauge", source: stablePlugin }]);
    });

    it("warns on a failed removal and still removes the other dead entries", async () => {
      const gone = path.join(tmpRoot, "gone");
      const goneToo = path.join(tmpRoot, "gone-too");
      const state = fakeGrok({
        plugins: [],
        marketplaces: [local("nightgauge", gone), local("nightgauge-x", goneToo)],
        removeError: cliError("locked"),
        removeErrorPath: gone,
      });
      await runSetup();
      expect(
        warnings().some((l) =>
          l.startsWith(`WARNING: could not remove dead Grok marketplace ${gone}`)
        )
      ).toBe(true);
      expect(state.marketplaces.map((m) => m.source.path)).toEqual([gone]);
      expect(state.plugins).toEqual([{ name: "nightgauge", source: stablePlugin }]);
    });

    it("does not reinstall a deliberately uninstalled plugin on activation", async () => {
      fakeGrok({ plugins: [], marketplaces: [local("nightgauge", stable)] });
      await runSetup("1.0.0", true);
      expect(calls("install")).toEqual([]);
    });

    it("does not reinstall a deliberately uninstalled plugin when a dead marketplace is removed", async () => {
      const gone = path.join(tmpRoot, "extensions", "nightgauge.nightgauge-0.9.0", "dist");
      fakeGrok({ plugins: [], marketplaces: [local("nightgauge", gone)] });
      await runSetup("1.0.0", true);
      expect(removes()).toEqual([["plugin", "marketplace", "remove", gone]]);
      expect(calls("install")).toEqual([]);
    });

    it("reinstalls stable when the plugin list fails after a dead marketplace is removed", async () => {
      const gone = path.join(tmpRoot, "extensions", "nightgauge.nightgauge-0.9.0", "dist");
      const state = fakeGrok({
        plugins: [{ name: "nightgauge", source: path.join(gone, "claude-plugins", "nightgauge") }],
        marketplaces: [local("nightgauge", gone)],
        listPluginsErrorFrom: 2,
      });
      await runSetup("1.0.0", true);
      expect(removes()).toEqual([["plugin", "marketplace", "remove", gone]]);
      expect(state.plugins).toEqual([{ name: "nightgauge", source: stablePlugin }]);
    });

    it("keeps dead marketplaces on activation when the plugin list is unreadable", async () => {
      const gone = path.join(tmpRoot, "extensions", "nightgauge.nightgauge-0.9.0", "dist");
      fakeGrok({
        plugins: [{ name: "nightgauge", source: path.join(gone, "claude-plugins", "nightgauge") }],
        marketplaces: [local("nightgauge", gone)],
        listPluginsErrorFrom: 1,
      });
      await runSetup("1.0.0", true);
      expect(removes()).toEqual([]);
      expect(calls("install")).toEqual([]);
    });

    it("removes a dead entry and reinstalls stable on the activation re-sync", async () => {
      const gone = path.join(tmpRoot, "extensions", "nightgauge.nightgauge-0.9.0", "dist");
      const state = fakeGrok({
        plugins: [{ name: "nightgauge", source: path.join(gone, "claude-plugins", "nightgauge") }],
        marketplaces: [local("nightgauge", gone)],
      });
      await runSetup("1.0.0", true);
      expect(removes()).toEqual([["plugin", "marketplace", "remove", gone]]);
      expect(state.plugins).toEqual([{ name: "nightgauge", source: stablePlugin }]);
    });
  });
});
