/**
 * Every claude the extension starts gets the repository's MCP servers and none
 * of the operator's. The files are real; only the launch is recorded. The rules
 * themselves are tested in the SDK (tests/cli/claudeOwnTools.test.ts).
 */
import { execFileSync, spawn } from "child_process";
import * as fs from "fs";
import * as os from "os";
import * as path from "path";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { CLAUDE_OWN_TOOLS_ENV } from "@nightgauge/sdk";
import { setClaudeManagedDirForTest } from "@nightgauge/sdk/dist/cli/adapters/claudeOwnTools";
import { isSkillRenderCall, skillRenderStdout } from "../helpers/skillRender";
import { createMockChildProcess } from "../mocks/child-process";
import {
  killAllActiveProcesses,
  resumeSessionWithResponse,
  runStageSkillHeadless,
  runStageSkillInteractive,
  type SkillRunResult,
} from "../../src/utils/skillRunner";
import { setStageBudgetResolver } from "../../src/utils/stageBudget";

const repo = vi.hoisted(() => ({ dir: "" }));

vi.mock("vscode", () => ({
  workspace: {
    get workspaceFolders() {
      return [{ uri: { fsPath: repo.dir } }];
    },
  },
  window: { terminals: [], showWarningMessage: vi.fn().mockResolvedValue(undefined) },
  extensions: { getExtension: vi.fn(() => null) },
}));

vi.mock("child_process", () => ({ spawn: vi.fn(), execFile: vi.fn(), execFileSync: vi.fn() }));

vi.mock("../../src/services/RepositoryContextLoader", () => ({
  RepositoryContextLoader: {
    getInstance: () => ({
      getCurrentRepository: () => null,
      getWorkingDirectory: () => repo.dir,
    }),
  },
}));

const servers = {
  fromSettings: { command: "settings-server" },
  fromMcpJson: { type: "http", url: "https://example.test/mcp", headers: { A: "${TOKEN}" } },
};

let scratch: string;
let restoreManaged: () => void;

beforeEach(() => {
  scratch = fs.mkdtempSync(path.join(os.tmpdir(), "claude-own-tools-"));
  repo.dir = path.join(scratch, "repo");
  fs.mkdirSync(path.join(repo.dir, ".claude"), { recursive: true });
  vi.stubEnv("CLAUDE_CONFIG_DIR", path.join(scratch, "user"));
  vi.stubEnv("NIGHTGAUGE_UI_CORE_ADAPTER", "claude");
  restoreManaged = setClaudeManagedDirForTest(path.join(scratch, "managed"));
  vi.mocked(execFileSync).mockImplementation(((_cmd: string, args: string[]) =>
    isSkillRenderCall(args)
      ? skillRenderStdout(args, { allowedTools: ["Read"], mcpTools: ["all"] })
      : "") as never);
});

afterEach(() => {
  setStageBudgetResolver(null);
  killAllActiveProcesses();
  restoreManaged();
  vi.unstubAllEnvs();
  vi.mocked(spawn).mockReset();
  fs.rmSync(scratch, { recursive: true, force: true });
});

function declareServers(): void {
  const write = (file: string, mcpServers: unknown): void =>
    fs.writeFileSync(path.join(repo.dir, file), JSON.stringify({ mcpServers }));
  write(".claude/settings.json", { fromSettings: servers.fromSettings });
  write(".mcp.json", { fromMcpJson: servers.fromMcpJson });
}

const launches = [
  ["headless", () => runStageSkillHeadless("feature-dev", 42, {})],
  ["interactive", () => runStageSkillInteractive("feature-dev", 42, {})],
  ["resumed", () => resumeSessionWithResponse("session-1", "answer", {})],
] as const;

describe.each(launches)("a %s claude", (_name, run) => {
  it("starts with the repository's servers, in a file removed when it ends", () => {
    declareServers();
    const child = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(child);

    run();

    const [command, args, options] = vi.mocked(spawn).mock.calls[0];
    expect(command).toBe("claude");
    expect(args).toContain("--strict-mcp-config");
    const config = args[args.indexOf("--mcp-config") + 1];
    expect(JSON.parse(fs.readFileSync(config, "utf-8"))).toEqual({ mcpServers: servers });
    expect((options as { env: NodeJS.ProcessEnv }).env).toMatchObject(CLAUDE_OWN_TOOLS_ENV);

    child.emit("close", 0, null);
    expect(fs.existsSync(config)).toBe(false);
  });

  it("starts with no servers in a repository that declares none", () => {
    vi.mocked(spawn).mockReturnValue(createMockChildProcess());

    run();

    const args = vi.mocked(spawn).mock.calls[0][1];
    expect(args).toContain("--strict-mcp-config");
    expect(args).not.toContain("--mcp-config");
    expect(args[args.indexOf("--disallowedTools") + 1].split(",")).toContain("mcp__*");
  });

  it("leaves no file behind when the launch fails", () => {
    declareServers();
    let config = "";
    vi.mocked(spawn).mockImplementation(((_command: string, args: string[]) => {
      config = args[args.indexOf("--mcp-config") + 1];
      throw new Error("ENOENT");
    }) as never);

    expect(run).toThrow("ENOENT");
    expect(config).not.toBe("");
    expect(fs.existsSync(config)).toBe(false);
  });
});

it("ends a headless stage whose servers cannot be written, with the reason", async () => {
  declareServers();
  setStageBudgetResolver(async () => {
    throw new Error("no budget");
  });
  vi.stubEnv("TMPDIR", path.join(scratch, "missing"));

  const result = await new Promise<SkillRunResult>((resolve) => {
    runStageSkillHeadless("feature-dev", 42, { onComplete: resolve });
  });

  expect(result.success).toBe(false);
  expect(result.error?.message).toMatch(/^the repository's MCP servers could not be written/);
  expect(spawn).not.toHaveBeenCalled();
});

it("`mcp-tools: all` allows the servers of both files", () => {
  declareServers();
  vi.mocked(spawn).mockReturnValue(createMockChildProcess());

  runStageSkillHeadless("feature-dev", 42, {});

  const args = vi.mocked(spawn).mock.calls[0][1];
  expect(args[args.indexOf("--allowedTools") + 1].split(",")).toEqual([
    "Read",
    "mcp__fromSettings__*",
    "mcp__fromMcpJson__*",
  ]);
});

it("reports a declared server that does not start", () => {
  fs.writeFileSync(
    path.join(repo.dir, ".mcp.json"),
    JSON.stringify({ mcpServers: { docs: { url: "https://example.test/mcp" } } })
  );
  vi.mocked(spawn).mockReturnValue(createMockChildProcess());
  const onStderr = vi.fn();

  runStageSkillHeadless("feature-dev", 42, { onStderr });

  expect(onStderr).toHaveBeenCalledWith(
    expect.stringMatching(/^\[skillRunner\] MCP server "docs" is not started: .*no type/)
  );
});
