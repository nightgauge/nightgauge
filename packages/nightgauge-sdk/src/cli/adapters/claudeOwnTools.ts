/**
 * A claude process starts with the tools its run declares, not with the
 * operator's.
 *
 * The twin of internal/execution/adapters/claude_own_tools.go, which says what
 * each part does and why.
 * internal/execution/adapters/testdata/claude-own-tools.json holds both to the
 * same answers, so change them together.
 */

import { execFileSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { readPipelineMcpServersJson } from "../../context/codexMcpConfig.js";

/** Set on every claude process. */
export const CLAUDE_OWN_TOOLS_ENV: Readonly<Record<string, string>> = {
  CLAUDE_CODE_DISABLE_ARTIFACT: "1",
  ENABLE_CLAUDEAI_MCP_SERVERS: "false",
};

/** Built-in tools that reach past the run, to the operator's account, phone or other sessions. */
const ACCOUNT_TOOLS = [
  "ListAgents",
  "PushNotification",
  "RemoteTrigger",
  "SavePlugin",
  "SendMessage",
];

const DENY_FLAG = "--disallowedTools";
const MCP_CONFIG_FLAG = "--mcp-config";

/**
 * `args` limited to the run's own tools. `mcpConfig` is the file
 * {@link writeClaudeMcpConfig} wrote; without one no MCP server starts.
 */
export function withClaudeOwnTools(args: readonly string[], mcpConfig?: string): string[] {
  const out = [...args];
  const deny = [...ACCOUNT_TOOLS];
  if (!managedMcpInstalled()) {
    out.push("--strict-mcp-config");
    if (mcpConfig) out.push(MCP_CONFIG_FLAG, mcpConfig);
    // An operator's NIGHTGAUGE_CLAUDE_CLI_ARGS may name servers of its own.
    if (!out.some((a) => a === MCP_CONFIG_FLAG || a.startsWith(`${MCP_CONFIG_FLAG}=`))) {
      deny.push("mcp__*");
    }
  }
  // One flag with one value: the skills tree's deny rules are already there.
  const at = out.indexOf(DENY_FLAG);
  if (at >= 0 && at + 1 < out.length) {
    out[at + 1] = [out[at + 1], ...deny].join(",");
    return out;
  }
  return [...out, DENY_FLAG, deny.join(",")];
}

/** What {@link writeClaudeMcpConfig} wrote. */
export interface ClaudeMcpConfig {
  /** The private file, unset when no server starts. The caller removes it once the process has ended. */
  path?: string;
  /** Each declared server that does not start, and why. Never a value. */
  warnings: string[];
}

/**
 * Write the MCP servers a claude process in `cwd` starts with to a private file:
 * the repository's, as declared, so no variable's value reaches the file. `env` is
 * the environment that process gets. Throws when they cannot be written.
 */
export function writeClaudeMcpConfig(cwd: string, env: NodeJS.ProcessEnv): ClaudeMcpConfig {
  if (managedMcpInstalled()) return { warnings: [] };
  const { servers: declared, problems } = readPipelineMcpServersJson(cwd);
  const warnings = [...problems];
  if (declared.size === 0) return { warnings };
  const { off, unreadable } = disabledMcpServers(cwd, env.CLAUDE_CONFIG_DIR);
  if (unreadable) {
    warnings.push(
      `no MCP server of the repository is started: ${unreadable} cannot be read, and it may turn one off`
    );
    return { warnings };
  }
  const servers = new Map<string, unknown>();
  for (const name of [...declared.keys()].sort()) {
    if (off.has(name)) continue;
    const problem = serverProblem(declared.get(name));
    if (problem) warnings.push(`MCP server ${JSON.stringify(name)} is not started: ${problem}`);
    else servers.set(name, declared.get(name));
  }
  if (servers.size === 0) return { warnings };
  const file = path.join(os.tmpdir(), `nightgauge-mcp-${randomUUID()}.json`);
  try {
    fs.writeFileSync(file, JSON.stringify({ mcpServers: Object.fromEntries(servers) }), {
      mode: 0o600,
      flag: "wx",
    });
  } catch (err) {
    fs.rmSync(file, { force: true });
    const detail = err instanceof Error ? err.message : String(err);
    throw new Error(`the repository's MCP servers could not be written: ${detail}`, { cause: err });
  }
  return { path: file, warnings };
}

/** Why Claude Code would skip a declared server, or undefined. */
function serverProblem(entry: unknown): string | undefined {
  const text = (v: unknown): boolean => v === undefined || v === null || typeof v === "string";
  const s = (entry ?? {}) as { type?: string; command?: string; url?: string };
  if (
    typeof entry !== "object" ||
    entry === null ||
    Array.isArray(entry) ||
    ![s.type, s.command, s.url].every(text)
  ) {
    return "its entry is not an object with text fields";
  }
  if (s.type === "sdk") return "only a host application can register an sdk server";
  if (!s.command && !s.url) return "it names neither a command nor a url";
  if (!s.command && !s.type) return 'it has a url but no type (add "type": "http")';
  return undefined;
}

/**
 * The repository servers turned off in a settings file. Claude Code applies
 * `disabledMcpjsonServers` to .mcp.json itself, but not to a file passed with
 * --mcp-config. (It does apply an organization's allow and deny lists there.)
 *
 * A broken file of the user or the repository turns off none, as in the CLI. One
 * that an organization installed may turn off any server, so `unreadable` names it.
 */
function disabledMcpServers(
  cwd: string,
  configDir: string | undefined
): { off: Set<string>; unreadable: string | undefined } {
  const userDir = configDir || path.join(os.homedir(), ".claude");
  const off = new Set<string>();
  for (const file of [
    path.join(cwd, ".claude", "settings.json"),
    path.join(cwd, ".claude", "settings.local.json"),
    path.join(userDir, "settings.json"),
    // The CLI's copy of the settings an organization serves. Running sessions
    // rewrite it, so a broken one is no policy.
    path.join(userDir, "remote-settings.json"),
  ]) {
    try {
      addDisabledMcpServers(off, file);
    } catch {
      // Broken: it turns off none.
    }
  }
  const { files, unreadable } = managedSettingsFiles();
  for (const file of files) {
    try {
      addDisabledMcpServers(off, file);
    } catch {
      return { off, unreadable: file };
    }
  }
  return { off, unreadable };
}

/** Add the servers one settings file turns off. A missing or empty file turns off none. */
function addDisabledMcpServers(off: Set<string>, file: string): void {
  let raw: Buffer;
  try {
    raw = fs.readFileSync(file);
  } catch (err) {
    if ((err as NodeJS.ErrnoException).code === "ENOENT") return;
    throw err;
  }
  if (file.endsWith(".plist")) {
    // A configuration profile.
    raw = execFileSync("/usr/bin/plutil", ["-convert", "json", "-o", "-", "-"], {
      input: raw,
      stdio: ["pipe", "pipe", "ignore"],
      timeout: 10_000,
    });
  }
  const text = raw.toString("utf-8").trim(); // a byte order mark too
  if (!text) return;
  const settings = JSON.parse(text) as { disabledMcpjsonServers?: unknown } | null;
  if (typeof settings !== "object" || Array.isArray(settings)) throw new Error("not an object");
  for (const name of [settings?.disabledMcpjsonServers].flat()) {
    if (typeof name === "string") off.add(name);
  }
}

/**
 * The settings files an organization can install on this machine:
 * managed-settings.json, the drop-ins beside it and, on macOS, a configuration
 * profile for the user or the machine. `unreadable` is the drop-in directory
 * when it cannot be listed.
 */
function managedSettingsFiles(): { files: string[]; unreadable: string | undefined } {
  const files = [path.join(managedDir, "managed-settings.json")];
  const dropIns = path.join(managedDir, "managed-settings.d");
  let unreadable: string | undefined;
  try {
    for (const name of fs.readdirSync(dropIns).sort()) {
      if (name.endsWith(".json") && !name.startsWith(".")) files.push(path.join(dropIns, name));
    }
  } catch (err) {
    if ((err as NodeJS.ErrnoException).code !== "ENOENT") unreadable = dropIns;
  }
  if (process.platform === "darwin") {
    const profile = "com.anthropic.claudecode.plist";
    files.push(path.join(managedPreferencesDir, profile));
    try {
      files.push(path.join(managedPreferencesDir, os.userInfo().username, profile));
    } catch {
      // No user name, so no profile of the user's.
    }
  }
  return { files, unreadable };
}

/** Where an organization installs the Claude Code files that outrank every other setting. */
let managedDir =
  process.platform === "darwin"
    ? "/Library/Application Support/ClaudeCode"
    : process.platform === "win32"
      ? "C:\\Program Files\\ClaudeCode"
      : "/etc/claude-code";

/** Where macOS keeps installed profiles. */
let managedPreferencesDir = "/Library/Managed Preferences";

/** Test seam: use another directory of managed files, profiles included. Returns what restores the machine's own. */
export function setClaudeManagedDirForTest(dir: string): () => void {
  const saved = [managedDir, managedPreferencesDir];
  managedDir = managedPreferencesDir = dir;
  return () => {
    [managedDir, managedPreferencesDir] = saved;
  };
}

/** Whether an organization's managed-mcp.json decides the MCP servers. */
function managedMcpInstalled(): boolean {
  return fs.existsSync(path.join(managedDir, "managed-mcp.json"));
}
