/**
 * A claude process starts with only the run's own tools. The cases are the Go
 * adapter's own fixture (claude_own_tools_test.go reads it too), so the two
 * languages cannot answer differently.
 */
import { EventEmitter } from "node:events";
import { spawn } from "node:child_process";
import * as fs from "node:fs";
import { tmpdir, userInfo } from "node:os";
import * as path from "node:path";
import { fileURLToPath } from "node:url";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  CLAUDE_OWN_TOOLS_ENV,
  setClaudeManagedDirForTest,
  withClaudeOwnTools,
  writeClaudeMcpConfig,
} from "../../src/cli/adapters/claudeOwnTools.js";
import { createCliQueryFn } from "../../src/cli/adapters/cliQueryHelper.js";

vi.mock("node:child_process", async (importOriginal) => ({
  ...(await importOriginal<typeof import("node:child_process")>()),
  spawn: vi.fn(),
}));

interface ArgsCase {
  name: string;
  args: string[];
  mcp_config?: string;
  managed?: boolean;
  want_args: string[];
}

interface ServersCase {
  name: string;
  os?: string;
  files: Record<string, unknown>;
  user_files?: Record<string, unknown>;
  managed_files?: Record<string, unknown>;
  want: Record<string, unknown> | null;
  want_warnings?: string[];
}

const fixture = JSON.parse(
  fs.readFileSync(
    path.resolve(
      path.dirname(fileURLToPath(import.meta.url)),
      "../../../../internal/execution/adapters/testdata/claude-own-tools.json"
    ),
    "utf-8"
  )
) as { env: Record<string, string>; args: ArgsCase[]; servers: ServersCase[] };

let scratch: string;
let cwd: string;
let managed: string;
let restoreManaged: () => void;

beforeEach(() => {
  scratch = fs.mkdtempSync(path.join(tmpdir(), "claude-own-tools-"));
  cwd = path.join(scratch, "worktree");
  managed = path.join(scratch, "managed");
  fs.mkdirSync(cwd);
  fs.mkdirSync(managed);
  vi.stubEnv("HOME", path.join(scratch, "home"));
  restoreManaged = setClaudeManagedDirForTest(managed);
});

afterEach(() => {
  restoreManaged();
  vi.unstubAllEnvs();
  vi.mocked(spawn).mockReset();
  fs.rmSync(scratch, { recursive: true, force: true });
});

/** A fixture file given as a string is its text; anything else is its JSON. */
function put(file: string, content: unknown): void {
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.writeFileSync(file, typeof content === "string" ? content : JSON.stringify(content));
}

describe("withClaudeOwnTools", () => {
  it.each(fixture.args)("$name", ({ args, mcp_config, managed: installed, want_args }) => {
    if (installed) put(path.join(managed, "managed-mcp.json"), {});
    expect(withClaudeOwnTools(args, mcp_config)).toEqual(
      want_args.map((a) => a.replace("{config}", mcp_config ?? ""))
    );
  });

  it("leaves the MCP tools of servers the operator's own arguments name callable", () => {
    const args = withClaudeOwnTools(["-p", "--mcp-config=/operator/servers.json"]);
    expect(args[args.indexOf("--disallowedTools") + 1]).not.toContain("mcp__*");
  });
});

describe("writeClaudeMcpConfig", () => {
  it.each(fixture.servers.filter((tc) => !tc.os || tc.os === process.platform))("$name", (tc) => {
    const user = path.join(scratch, "user");
    for (const [dir, files] of [
      [cwd, tc.files],
      [user, tc.user_files],
      [managed, tc.managed_files],
    ] as const) {
      for (const [name, content] of Object.entries(files ?? {})) {
        put(path.join(dir, name.replace("{user}", userInfo().username)), content);
      }
    }

    const { path: file, warnings } = writeClaudeMcpConfig(cwd, { CLAUDE_CONFIG_DIR: user });

    expect(warnings).toEqual(
      (tc.want_warnings ?? []).map((w) => w.replace("{managed}", () => managed))
    );
    if (tc.want === null) {
      expect(file).toBeUndefined();
      return;
    }
    try {
      expect(JSON.parse(fs.readFileSync(file as string, "utf-8"))).toEqual({
        mcpServers: tc.want,
      });
      expect(fs.statSync(file as string).mode & 0o777).toBe(0o600);
      expect(path.relative(cwd, file as string).startsWith("..")).toBe(true);
    } finally {
      fs.rmSync(file as string, { force: true });
    }
  });

  it("throws when the servers cannot be written", () => {
    put(path.join(cwd, ".mcp.json"), { mcpServers: { a: { command: "a" } } });
    vi.stubEnv("TMPDIR", path.join(scratch, "missing"));
    expect(() => writeClaudeMcpConfig(cwd, {})).toThrow(/could not be written/);
  });
});

describe("the claude-headless query", () => {
  /** Runs one query and returns what its child was started with. */
  async function launch(code: number) {
    const seen: { args: string[]; env: NodeJS.ProcessEnv; config?: string } = { args: [], env: {} };
    vi.mocked(spawn).mockImplementation(((
      _cmd: string,
      args: string[],
      opts: { env: NodeJS.ProcessEnv }
    ) => {
      seen.args = args;
      seen.env = opts.env;
      const at = args.indexOf("--mcp-config");
      if (at >= 0) seen.config = fs.readFileSync(args[at + 1], "utf-8");
      const child = Object.assign(new EventEmitter(), {
        stdout: new EventEmitter(),
        stderr: new EventEmitter(),
        stdin: { write: vi.fn(), end: vi.fn(), on: vi.fn() },
      });
      process.nextTick(() => child.emit("close", code));
      return child;
    }) as unknown as typeof spawn);
    const query = createCliQueryFn({
      command: "claude",
      args: ["--print"],
      adapter: "claude-headless",
    });
    const run = async () => {
      for await (const _ of query({ prompt: "p", options: { cwd } })) {
        // Drain: only the launch is under test.
      }
    };
    return { seen, run };
  }

  it.each([0, 1])("gets the repository's servers in a file removed after exit %i", async (code) => {
    put(path.join(cwd, ".mcp.json"), { mcpServers: { db: { command: "db-server" } } });
    const { seen, run } = await launch(code);
    if (code === 0) await run();
    else await expect(run()).rejects.toThrow();

    expect(seen.args).toContain("--strict-mcp-config");
    expect(JSON.parse(seen.config as string)).toEqual({
      mcpServers: { db: { command: "db-server" } },
    });
    expect(seen.env).toMatchObject(fixture.env);
    const file = seen.args[seen.args.indexOf("--mcp-config") + 1];
    await vi.waitFor(() => expect(fs.existsSync(file)).toBe(false));
  });

  it("leaves out a server that the settings its child reads turn off", async () => {
    put(path.join(cwd, ".mcp.json"), { mcpServers: { db: { command: "db-server" } } });
    // The child is not given CLAUDE_CONFIG_DIR, so it reads the home's settings.
    vi.stubEnv("CLAUDE_CONFIG_DIR", path.join(scratch, "user"));
    put(path.join(scratch, "home", ".claude", "settings.json"), { disabledMcpjsonServers: ["db"] });
    const { seen, run } = await launch(0);
    await run();
    expect(seen.env.CLAUDE_CONFIG_DIR).toBeUndefined();
    expect(seen.args).not.toContain("--mcp-config");
  });

  it("sets the fixture's environment on every process", () => {
    expect(CLAUDE_OWN_TOOLS_ENV).toEqual(fixture.env);
  });
});
