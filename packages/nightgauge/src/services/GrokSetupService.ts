/**
 * GrokSetupService - Grok Build TUI plugin/skill installation management
 *
 * Installs the Nightgauge plugin via `grok plugin` when possible, and always
 * copies bundled skills into ~/.grok/skills so Grok works even if plugin
 * install is flaky. The skills are the VSIX's canonical tree (dist/skills),
 * the one `scripts/install-agent-skills.sh` installs (#2762). The workspace's
 * `skills/` is used only by the separate development command,
 * installSkillsFromWorkspace().
 *
 * An upgrade re-syncs installed skills on activation, whatever
 * `plugins.autoPrompt` says: that setting governs install offers only.
 */

import * as vscode from "vscode";
import * as fs from "fs";
import * as path from "path";
import * as os from "os";
import { exec, execFile } from "child_process";
import { promisify } from "util";
import { ConfigBridge } from "./ConfigBridge";
import { DEFAULT_CONFIG } from "../config/schema";
import { getPrefixedMainChannel } from "../utils/logger";
import {
  copySkillsTree,
  installWorkspaceSkills,
  reportSkillCopy,
  resolveBundledSkillsDir,
  stampInstalledVersion,
  staleInstalledVersion,
} from "./bundledSkills";
import { ensureStableMarketplace, isVersionKeyedSource } from "./stableMarketplace";

const execAsync = promisify(exec);
const execFileAsync = promisify(execFile);

const TARGET = "grok";

const DEFAULT_MARKETPLACE_URL = "https://github.com/nightgauge/nightgauge.git";

function grokHome(): string {
  return process.env.GROK_HOME || path.join(os.homedir(), ".grok");
}

function getMarketplaceUrl(): string {
  const configBridge = ConfigBridge.getInstance();
  if (!configBridge.isInitialized()) {
    return DEFAULT_CONFIG.ui?.plugins?.marketplace_url ?? DEFAULT_MARKETPLACE_URL;
  }
  return (
    configBridge.getUI()?.plugins?.marketplace_url ??
    DEFAULT_CONFIG.ui?.plugins?.marketplace_url ??
    DEFAULT_MARKETPLACE_URL
  );
}

interface GrokPluginEntry {
  name: string;
  source?: string;
}

/**
 * The source path of a `grok plugin marketplace list --json` entry that is ours
 * (`nightgauge` or `nightgauge-*`), local, absolute and missing on disk; else undefined.
 */
function deadMarketplacePath(entry: unknown): string | undefined {
  if (typeof entry !== "object" || entry === null) {
    return undefined;
  }
  const { name, kind, source } = entry as { name?: unknown; kind?: unknown; source?: unknown };
  if (typeof name !== "string" || !(name === "nightgauge" || name.startsWith("nightgauge-"))) {
    return undefined;
  }
  if (kind !== "local" || typeof source !== "object" || source === null) {
    return undefined;
  }
  const sourcePath = (source as { path?: unknown }).path;
  if (typeof sourcePath !== "string" || !path.isAbsolute(sourcePath)) {
    return undefined;
  }
  return fs.existsSync(sourcePath) ? undefined : sourcePath;
}

function errorText(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

/** Matches `phrase` in an execFile error's message, stderr or stdout. */
function isAlreadyError(error: unknown, phrase: string): boolean {
  const e = error as { message?: unknown; stderr?: unknown; stdout?: unknown } | null;
  return [e?.message, e?.stderr, e?.stdout].some(
    (part) => typeof part === "string" && part.includes(phrase)
  );
}

function isAtPath(entry: GrokPluginEntry, dir: string): boolean {
  return typeof entry.source === "string" && path.resolve(entry.source) === path.resolve(dir);
}

export class GrokSetupService implements vscode.Disposable {
  private static readonly DISMISSED_KEY = "nightgauge.grokSetup.dismissed";
  private static readonly INSTALLED_KEY = "nightgauge.grokSetup.installed";

  private readonly context: vscode.ExtensionContext;
  private readonly outputChannel: vscode.OutputChannel;

  constructor(context: vscode.ExtensionContext) {
    this.context = context;
    this.outputChannel = getPrefixedMainChannel("grok-setup");
  }

  /**
   * Activation: re-sync installed skills a different extension version
   * installed, then offer an install when `plugins.autoPrompt` allows it.
   */
  async checkAndPromptSetup(): Promise<void> {
    const staleVersion = staleInstalledVersion(this.context, TARGET, this.skillsInstalled());
    if (staleVersion) {
      this.outputChannel.appendLine(`Re-syncing Grok skills to extension ${staleVersion}...`);
      await this.resyncSkills(staleVersion);
      return;
    }

    const autoPrompt = vscode.workspace
      .getConfiguration("nightgauge")
      .get<boolean>("plugins.autoPrompt", true);
    if (!autoPrompt) {
      return;
    }

    const dismissed = this.context.globalState.get<boolean>(GrokSetupService.DISMISSED_KEY, false);
    if (dismissed) {
      return;
    }

    const status = await this.getStatus();
    if (!status.grokCliAvailable) {
      return;
    }

    if (status.nightgaugeInstalled) {
      await this.context.globalState.update(GrokSetupService.INSTALLED_KEY, true);
      return;
    }

    await this.prompt(false);
  }

  /**
   * The `nightgauge.setupGrok` command: always offers to install or update,
   * whatever `plugins.autoPrompt` or an earlier "Don't Show Again" says.
   */
  async showSetupPrompt(): Promise<void> {
    await this.context.globalState.update(GrokSetupService.DISMISSED_KEY, false);
    const status = await this.getStatus();
    if (!status.grokCliAvailable) {
      vscode.window.showInformationMessage(
        "The `grok` CLI was not found on PATH. Install Grok, then run " +
          "'Nightgauge: Setup Grok Skills' again. Nothing was written."
      );
      return;
    }
    await this.prompt(status.nightgaugeInstalled);
  }

  private async prompt(installed: boolean): Promise<void> {
    const action = installed ? "Update" : "Install";
    const selection = await vscode.window.showInformationMessage(
      installed
        ? "Update the Nightgauge Grok skills to this extension's version?"
        : "Nightgauge skills are not installed for Grok. Install them now?",
      {
        modal: true,
        detail:
          `Copies the skills bundled with this extension into ${path.join(grokHome(), "skills")} ` +
          "and installs the Nightgauge Grok plugin. Only directories Nightgauge installed " +
          "are replaced.",
      },
      action,
      "Later",
      "Don't Show Again"
    );

    if (selection === action) {
      await this.installAssets();
    } else if (selection === "Don't Show Again") {
      await this.context.globalState.update(GrokSetupService.DISMISSED_KEY, true);
    }
  }

  private skillsInstalled(): boolean {
    return fs.existsSync(path.join(grokHome(), "skills", "nightgauge-issue-create", "SKILL.md"));
  }

  private async getStatus(): Promise<{
    grokCliAvailable: boolean;
    nightgaugeInstalled: boolean;
  }> {
    try {
      await execAsync("grok --version");
    } catch {
      return { grokCliAvailable: false, nightgaugeInstalled: false };
    }

    if (this.skillsInstalled()) {
      return { grokCliAvailable: true, nightgaugeInstalled: true };
    }

    try {
      const { stdout } = await execAsync("grok plugin list");
      if (stdout.includes("nightgauge")) {
        return { grokCliAvailable: true, nightgaugeInstalled: true };
      }
    } catch {
      // plugin list failed — treat as not installed and fall through to prompt
    }

    return { grokCliAvailable: true, nightgaugeInstalled: false };
  }

  /** The `nightgauge` entries of `grok plugin list --json`, or undefined when unreadable. */
  private async listGrokPlugins(): Promise<GrokPluginEntry[] | undefined> {
    try {
      const { stdout } = await execFileAsync("grok", ["plugin", "list", "--json"]);
      const parsed: unknown = JSON.parse(String(stdout));
      if (!Array.isArray(parsed)) {
        return undefined;
      }
      return parsed.filter(
        (entry): entry is GrokPluginEntry =>
          typeof entry === "object" && entry !== null && entry.name === "nightgauge"
      );
    } catch {
      return undefined;
    }
  }

  private isStale(entry: GrokPluginEntry): boolean {
    return (
      typeof entry.source === "string" &&
      isVersionKeyedSource(entry.source, this.context.extensionPath)
    );
  }

  /**
   * Grok copies an installed plugin under `$GROK_HOME/installed-plugins`, so an
   * entry installed from a version-keyed extension directory stays frozen at
   * that version. Grok has no in-place repoint and `plugin uninstall` removes
   * one entry by name, so stale entries are uninstalled one at a time (the list
   * re-read after each) and the plugin is reinstalled from the stable copy.
   * A live marketplace source is never removed; one whose local directory is
   * gone is pruned separately by removeDeadMarketplaces. No-op when nothing is stale.
   * Returns "unreadable" when the plugin list cannot be read.
   */
  private async repointStalePlugins(
    stablePluginDir: string
  ): Promise<"none" | "repointed" | "failed" | "unreadable"> {
    let entries = await this.listGrokPlugins();
    if (!entries) {
      return "unreadable";
    }
    const firstStale = entries.find((entry) => this.isStale(entry));
    if (!firstStale) {
      return "none";
    }
    this.outputChannel.appendLine(
      `Repointing Grok plugin from ${firstStale.source} to ${stablePluginDir}`
    );
    const bound = entries.length;
    for (let i = 0; i < bound && entries.some((entry) => this.isStale(entry)); i++) {
      try {
        await execFileAsync("grok", ["plugin", "uninstall", "nightgauge", "--confirm"]);
      } catch (error) {
        this.outputChannel.appendLine(
          `WARNING: grok plugin uninstall nightgauge failed: ${errorText(error)}`
        );
        return "failed";
      }
      const next = await this.listGrokPlugins();
      if (!next) {
        this.outputChannel.appendLine("WARNING: grok plugin list failed during the repoint");
        return "failed";
      }
      entries = next;
    }
    if (entries.some((entry) => this.isStale(entry))) {
      this.outputChannel.appendLine("WARNING: a version-keyed Grok plugin entry remains");
      return "failed";
    }
    if (!entries.some((entry) => isAtPath(entry, stablePluginDir))) {
      if (!(await this.installGrokPlugin(stablePluginDir))) {
        return "failed";
      }
    }
    this.outputChannel.appendLine(`✓ Grok plugin repointed to ${stablePluginDir}`);
    return "repointed";
  }

  /**
   * Remove every `nightgauge` marketplace whose local source directory no longer
   * exists (an upgrade deleted the old `<ext>/dist`), mirroring the shell
   * installer's `dead_grok_entries marketplaces`. A live source is never removed:
   * `marketplace remove` also uninstalls that marketplace's plugins, so callers
   * reinstall from the stable copy. Never throws; returns the number removed.
   */
  private async removeDeadMarketplaces(deadPaths?: string[]): Promise<number> {
    let removed = 0;
    for (const deadPath of deadPaths ?? (await this.listDeadMarketplaces())) {
      try {
        await execFileAsync("grok", ["plugin", "marketplace", "remove", deadPath]);
        this.outputChannel.appendLine(`Removed dead Grok marketplace ${deadPath}`);
        removed++;
      } catch (error) {
        this.outputChannel.appendLine(
          `WARNING: could not remove dead Grok marketplace ${deadPath}: ${errorText(error)}`
        );
      }
    }
    return removed;
  }

  /** Source paths of dead `nightgauge` marketplaces; empty (with a WARNING) when unreadable. */
  private async listDeadMarketplaces(): Promise<string[]> {
    let parsed: unknown;
    try {
      const { stdout } = await execFileAsync("grok", ["plugin", "marketplace", "list", "--json"]);
      parsed = JSON.parse(String(stdout));
    } catch (error) {
      this.outputChannel.appendLine(
        `WARNING: could not read Grok's marketplaces; dead entries were not checked: ${errorText(error)}`
      );
      return [];
    }
    if (!Array.isArray(parsed)) {
      this.outputChannel.appendLine(
        "WARNING: could not read Grok's marketplaces; dead entries were not checked"
      );
      return [];
    }
    return parsed
      .map((entry) => deadMarketplacePath(entry))
      .filter((deadPath): deadPath is string => deadPath !== undefined);
  }

  /** `grok plugin install <target> --trust`; "already installed" counts as success. */
  private async installGrokPlugin(target: string): Promise<boolean> {
    try {
      await execFileAsync("grok", ["plugin", "install", target, "--trust"]);
      this.outputChannel.appendLine(`✓ grok plugin install ${target}`);
      return true;
    } catch (error) {
      if (isAlreadyError(error, "already installed")) {
        return true;
      }
      this.outputChannel.appendLine(
        `WARNING: grok plugin install ${target} failed: ${errorText(error)}`
      );
      return false;
    }
  }

  private async installPluginBestEffort(): Promise<void> {
    const bundledPath = ensureStableMarketplace(this.context, (message) =>
      this.outputChannel.appendLine(`WARNING: ${message}`)
    )?.path;
    // grok's handling of a `#ref` suffix is unverified, so hand it the bare URL.
    const marketplaceSource = bundledPath ?? getMarketplaceUrl().split("#")[0];
    await this.removeDeadMarketplaces();
    try {
      await execFileAsync("grok", ["plugin", "marketplace", "add", marketplaceSource]);
    } catch (error) {
      // Grok keys sources by path: re-adding the same one is the steady state.
      if (!isAlreadyError(error, "already configured")) {
        this.outputChannel.appendLine(
          `WARNING: grok plugin marketplace add failed: ${errorText(error)}`
        );
      }
    }

    const pluginDir = bundledPath ? path.join(bundledPath, "claude-plugins", "nightgauge") : "";
    if (pluginDir && fs.existsSync(pluginDir)) {
      const repoint = await this.repointStalePlugins(pluginDir);
      if (repoint === "repointed" || repoint === "failed") {
        return;
      }
      if (repoint === "none") {
        const entries = await this.listGrokPlugins();
        if (entries?.some((entry) => isAtPath(entry, pluginDir))) {
          return;
        }
      }
      await this.installGrokPlugin(pluginDir);
      return;
    }
    await this.installGrokPlugin("nightgauge");
  }

  /**
   * Activation upgrade path: remove dead `nightgauge` marketplaces, re-point a
   * version-keyed plugin entry, and reinstall from the stable copy when a removal
   * uninstalled the plugin. Quiet when nothing needs doing.
   */
  private async repointPluginIfVersionKeyed(): Promise<void> {
    try {
      await execAsync("grok --version");
    } catch {
      return;
    }
    const bundledPath = ensureStableMarketplace(this.context, (message) =>
      this.outputChannel.appendLine(`WARNING: ${message}`)
    )?.path;
    if (!bundledPath) {
      return;
    }
    const pluginDir = path.join(bundledPath, "claude-plugins", "nightgauge");
    if (!fs.existsSync(pluginDir)) {
      return;
    }
    // Only a plugin installed before the removal may be reinstalled after it: one
    // the user deliberately uninstalled stays uninstalled.
    const deadPaths = await this.listDeadMarketplaces();
    let hadPlugin = false;
    if (deadPaths.length > 0) {
      const before = await this.listGrokPlugins();
      if (!before) {
        // Unknown whether the plugin is installed: removing could strand it uninstalled.
        this.outputChannel.appendLine(
          "WARNING: could not read Grok's plugins; dead marketplaces were not removed"
        );
        deadPaths.length = 0;
      } else {
        hadPlugin = before.some((entry) => entry.name === "nightgauge");
      }
    }
    const removed = await this.removeDeadMarketplaces(deadPaths);
    const repoint = await this.repointStalePlugins(pluginDir);
    if (removed === 0 || !hadPlugin) {
      return;
    }
    if (repoint === "unreadable") {
      // The removal may have uninstalled the plugin; "already installed" is success.
      await this.installGrokPlugin(pluginDir);
    } else if (repoint === "none") {
      // Removing a dead marketplace uninstalled its plugin: reinstall from stable.
      const entries = await this.listGrokPlugins();
      if (!entries || !entries.some((entry) => entry.name === "nightgauge")) {
        await this.installGrokPlugin(pluginDir);
      }
    }
  }

  /**
   * The default install reads the VSIX bundle only, never the workspace.
   * Returns true when no skill was skipped.
   */
  private async copySkills(): Promise<boolean> {
    const dest = path.join(grokHome(), "skills");
    const source = resolveBundledSkillsDir(this.context.extensionPath);
    if (!source) {
      throw new Error("No bundled Grok skills found (dist/skills).");
    }
    const result = await copySkillsTree(
      source,
      dest,
      (message) => this.outputChannel.appendLine(`WARNING: ${message}`),
      { prune: true }
    );
    const complete = reportSkillCopy("Grok", result, this.outputChannel);
    await stampInstalledVersion(this.context, TARGET);
    return complete;
  }

  /**
   * Activation re-sync of installed skills, without opening the output
   * channel. A plugin entry still installed from a version-keyed extension
   * directory is re-pointed to the stable copy (#2802); one already there is
   * left alone.
   */
  private async resyncSkills(version: string): Promise<void> {
    try {
      if (await this.copySkills()) {
        vscode.window.showInformationMessage(`Nightgauge updated its Grok skills to ${version}.`);
      }
      await this.repointPluginIfVersionKeyed();
    } catch (error) {
      const errorMessage = error instanceof Error ? error.message : String(error);
      this.outputChannel.appendLine(`✗ Re-sync failed: ${errorMessage}`);
      vscode.window.showErrorMessage(`Failed to update Grok skills: ${errorMessage}`);
    }
  }

  /**
   * Development only: install ~/.grok/skills from the open workspace's
   * `skills/`, behind workspace trust and a modal confirmation.
   */
  async installSkillsFromWorkspace(): Promise<void> {
    await installWorkspaceSkills("Grok", path.join(grokHome(), "skills"), this.outputChannel);
  }

  private async installAssets(): Promise<void> {
    this.outputChannel.show(true);
    this.outputChannel.appendLine("Starting Grok skill installation...\n");

    try {
      await this.installPluginBestEffort();
      const complete = await this.copySkills();
      await this.context.globalState.update(GrokSetupService.INSTALLED_KEY, true);
      if (complete) {
        this.outputChannel.appendLine("✓ Nightgauge Grok skills installed");
        vscode.window.showInformationMessage(
          "Nightgauge Grok skills installed. Try /nightgauge-issue-create or /issue-create."
        );
      }
    } catch (error) {
      const errorMessage = error instanceof Error ? error.message : String(error);
      this.outputChannel.appendLine(`✗ Installation failed: ${errorMessage}`);
      vscode.window.showErrorMessage(`Failed to install Grok skills: ${errorMessage}`);
    }
  }

  dispose(): void {
    this.outputChannel.dispose();
  }
}
