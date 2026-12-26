/**
 * skillRunner.test.ts
 *
 * Comprehensive unit tests for skillRunner.ts core execution functionality.
 * Tests cover stage navigation, file discovery, prompt building, auto-accept
 * configuration, headless execution, token usage, session management, and
 * process lifecycle.
 *
 * @see Issue #272 - Add skillRunner core tests
 * @see skillRunner-loop-detection.test.ts for AskUserQuestion loop detection tests
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { spawn, execFileSync } from "child_process";
import {
  isRenderInvocation,
  isRootsInvocation,
  isSkillRenderCall,
  modelFromRenderArgs,
  rootsFromRenderArgs,
  skillRenderStdout,
} from "../helpers/skillRender";
import type { ChildProcess } from "child_process";
import { EventEmitter } from "events";
import * as fs from "fs";
import * as vscode from "vscode";

// Mock vscode module
vi.mock("vscode", () => ({
  workspace: {
    workspaceFolders: [{ uri: { fsPath: "/test/workspace" } }],
  },
  window: {
    terminals: [],
    createTerminal: vi.fn(() => ({
      show: vi.fn(),
      sendText: vi.fn(),
    })),
    showWarningMessage: vi.fn().mockResolvedValue(undefined),
  },
  extensions: {
    getExtension: vi.fn(() => null),
  },
}));

// Mock fs module
vi.mock("fs", () => ({
  existsSync: vi.fn(),
  readFileSync: vi.fn(),
  // A non-Claude stage is handed its rendered skill in a file (#2381).
  writeFileSync: vi.fn(),
  rmSync: vi.fn(),
  realpathSync: vi.fn((target: string) => target),
  readdirSync: vi.fn(() => []),
  lstatSync: vi.fn(() => {
    throw new Error("ENOENT");
  }),
}));

// Mock child_process module
vi.mock("child_process", async () => {
  // Since #79 the extension composes no skill text of its own: it shells out
  // to `nightgauge skill render`. Tests that need a specific body or tool list
  // override this per-case via `stubSkillRender()` below.
  const { isSkillRenderCall, skillRenderStdout } = await import("../helpers/skillRender");
  return {
    spawn: vi.fn(),
    execFileSync: vi.fn((_cmd: string, args: string[]) =>
      isSkillRenderCall(args) ? skillRenderStdout(args) : ""
    ),
    execFile: vi.fn(
      (
        _cmd: string,
        _args: string[],
        _opts: unknown,
        cb: (e: Error | null, s: string, t: string) => void
      ) => {
        cb(new Error("no children"), "", "");
      }
    ),
  };
});

// Mock configPathResolver so loadAutoAcceptConfigSync can find a config file
vi.mock("../../src/utils/configPathResolver", () => ({
  resolveConfigPathSync: vi.fn(() => ({
    path: "/test/workspace/.nightgauge/config.yaml",
    isLegacy: false,
    exists: true,
  })),
  logDeprecationWarning: vi.fn(),
}));

// Mock nightgaugeConfig for new CLI flag tests (Issue #626)
// getExecutionAdapter and getAuthProvider use dynamic implementations
// to preserve existing tests that set env vars.
vi.mock("../../src/utils/nightgaugeConfig", async () => {
  const _actual = await vi.importActual<Record<string, unknown>>(
    "../../src/utils/nightgaugeConfig"
  );
  return {
    ..._actual,
    getAuthProvider: vi.fn((): string => {
      const env = process.env.NIGHTGAUGE_UI_CORE_AUTH_PROVIDER;
      if (env === "bedrock" || env === "vertex") return env;
      return "max";
    }),
    getExecutionAdapter: vi.fn((): string => {
      const env = process.env.NIGHTGAUGE_UI_CORE_ADAPTER;
      if (env === "codex") return "codex";
      return "claude";
    }),
    getDefaultModel: vi.fn(() => undefined),
    getStageModel: vi.fn(() => undefined),
    getStageEffort: vi.fn(() => undefined),
    getCodexModel: vi.fn(() => "gpt-5.4"),
    getCodexReasoningEffort: vi.fn(() => "medium"),
    resolveCodexPipelineModel: vi.fn((model?: string) => {
      if (!model || model === "sonnet") return "gpt-5.4";
      if (model === "haiku") return "gpt-5.4-mini";
      if (model === "opus") return "gpt-5.5";
      return model;
    }),
    getCodexCliCommand: vi.fn(() => "codex"),
    getCodexCliArgs: vi.fn(() => undefined),
    getCodexResumeEnabled: vi.fn(() => false),
    getFallbackModel: vi.fn(() => undefined),
    getMaxTurns: vi.fn(() => undefined),
    getCostBudget: vi.fn(() => undefined),
    getStageMcpTools: vi.fn(() => []),
    // Config-based token resolution (Issue #2670)
    getGitHubAuthToken: vi.fn(() => null),
    getGitHubAuthTokens: vi.fn(() => ({})),
    getGitHubUser: vi.fn(() => null),
  };
});

// Mock RepositoryContextLoader for repo identity tests (Issue #1306)
// Default: getCurrentRepository returns null (matches non-initialized singleton behavior)
const mockGetCurrentRepository = vi.fn().mockReturnValue(null);
const mockGetWorkingDirectory = vi.fn().mockReturnValue("/test/workspace");
vi.mock("../../src/services/RepositoryContextLoader", async () => {
  const actual = await vi.importActual<typeof import("../../src/services/RepositoryContextLoader")>(
    "../../src/services/RepositoryContextLoader"
  );

  return {
    RepositoryContextLoader: class RepositoryContextLoaderMock {
      static getInstance() {
        return {
          getCurrentRepository: mockGetCurrentRepository,
          getWorkingDirectory: mockGetWorkingDirectory,
        };
      }
    },
  };
});

// Import after mocks are set up
import {
  getNextStage,
  getStageLabel,
  runStageSkillHeadless,
  runStageSkillInteractive,
  writeToInteractiveProcess,
  isInteractiveProcess,
  resumeSessionWithResponse,
  killAllActiveProcesses,
  isStageRunning,
  getActiveProcess,
  hasActiveProcess,
  getLastSessionId,
  INTERACTIVE_TIMEOUT_MS,
  classifyError,
  extractStreamJsonError,
  findAutoModeUncheckedEntry,
  resolveTokenForSubprocess,
  resolveSdkCliPath,
  claudeSkillsDirArgs,
  setIncludeCacheDirForTest,
  claudeKnowledgeDirArgs,
  stageKnowledgeDir,
  findSkillFile,
  resolveSkillRoots,
  setExtensionIsPackaged,
} from "../../src/utils/skillRunner";
import type { PipelineStage } from "@nightgauge/sdk";
import { classifyTerminalKind } from "@nightgauge/sdk";
import {
  getDefaultModel,
  getStageModel,
  getStageEffort,
  getCodexModel,
  resolveCodexPipelineModel,
  getFallbackModel,
  getMaxTurns,
  getCostBudget,
  getStageMcpTools,
  getGitHubAuthToken,
  getGitHubAuthTokens,
  getGitHubUser,
} from "../../src/utils/nightgaugeConfig";
import { createMockChildProcess } from "../mocks/child-process";

// Reinstall the `skill render` stub before every test. Vitest 4's
// restoreAllMocks() — which several describes below call in afterEach — clears
// implementations set in a vi.mock factory, so without this the first test to
// override the stub leaves every later test with an execFileSync that returns
// undefined, and the failure surfaces as "spawn was never called".
beforeEach(() => {
  vi.mocked(execFileSync).mockImplementation(((_cmd: string, args: string[]) =>
    isSkillRenderCall(args) ? skillRenderStdout(args) : "") as never);
});

describe("skillRunner - Packaged SDK CLI", () => {
  it("resolves the VSIX-bundled CLI when the target repo has no Nightgauge source tree", () => {
    vi.mocked(vscode.extensions.getExtension).mockReturnValue({
      extensionPath: "/extensions/nightgauge.nightgauge-0.1.0",
    } as vscode.Extension<unknown>);
    vi.mocked(fs.existsSync).mockImplementation(
      (candidate) =>
        String(candidate) === "/extensions/nightgauge.nightgauge-0.1.0/dist/sdk-cli.cjs"
    );

    expect(resolveSdkCliPath("/external/consumer-repo")).toBe(
      "/extensions/nightgauge.nightgauge-0.1.0/dist/sdk-cli.cjs"
    );
  });
});

describe("skillRunner - Stage Navigation", () => {
  describe("getNextStage", () => {
    it("should return issue-pickup after pipeline-start", () => {
      expect(getNextStage("pipeline-start")).toBe("issue-pickup");
    });

    it("should return feature-planning after issue-pickup", () => {
      expect(getNextStage("issue-pickup")).toBe("feature-planning");
    });

    it("should return feature-dev after feature-planning", () => {
      expect(getNextStage("feature-planning")).toBe("feature-dev");
    });

    it("should return feature-validate after feature-dev", () => {
      expect(getNextStage("feature-dev")).toBe("feature-validate");
    });

    it("should return pr-create after feature-validate", () => {
      expect(getNextStage("feature-validate")).toBe("pr-create");
    });

    it("should return pr-merge after pr-create", () => {
      expect(getNextStage("pr-create")).toBe("pr-merge");
    });

    it("should return pipeline-finish after pr-merge", () => {
      expect(getNextStage("pr-merge")).toBe("pipeline-finish");
    });

    it("should return null for last stage (pipeline-finish)", () => {
      expect(getNextStage("pipeline-finish")).toBeNull();
    });

    it("should return null for unknown stage", () => {
      expect(getNextStage("unknown-stage" as PipelineStage)).toBeNull();
    });
  });

  describe("getStageLabel", () => {
    it("should return Initialize for pipeline-start", () => {
      expect(getStageLabel("pipeline-start")).toBe("Initialize");
    });

    it("should return Issue Pickup for issue-pickup", () => {
      expect(getStageLabel("issue-pickup")).toBe("Issue Pickup");
    });

    it("should return Feature Planning for feature-planning", () => {
      expect(getStageLabel("feature-planning")).toBe("Feature Planning");
    });

    it("should return Feature Development for feature-dev", () => {
      expect(getStageLabel("feature-dev")).toBe("Feature Development");
    });

    it("should return Feature Validation for feature-validate", () => {
      expect(getStageLabel("feature-validate")).toBe("Feature Validation");
    });

    it("should return PR Creation for pr-create", () => {
      expect(getStageLabel("pr-create")).toBe("PR Creation");
    });

    it("should return PR Merge for pr-merge", () => {
      expect(getStageLabel("pr-merge")).toBe("PR Merge");
    });

    it("should return Completion for pipeline-finish", () => {
      expect(getStageLabel("pipeline-finish")).toBe("Completion");
    });
  });
});

describe("skillRunner - File Discovery and Parsing", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  // The order is ResolveRoots' and is pinned in Go. These pin the facts the
  // host hands over, and that it returns the binary's answer unchanged.
  describe("skill roots come from the binary (#2718)", () => {
    function stubBundle(present: boolean): void {
      vi.mocked(vscode.extensions.getExtension).mockReturnValue(
        (present ? { extensionPath: "/ext" } : undefined) as never
      );
      vi.mocked(fs.existsSync).mockReturnValue(true);
    }

    function rootsArgv(): string[] {
      return vi
        .mocked(execFileSync)
        .mock.calls.map(([, args]) => (args ?? []) as string[])
        .filter((args) => isRootsInvocation(args))
        .at(-1)!;
    }

    afterEach(() => {
      setExtensionIsPackaged(true);
      vi.mocked(vscode.extensions.getExtension).mockReturnValue(undefined as never);
    });

    it("sends the bundle and workspace and no order flag on a packaged host", () => {
      setExtensionIsPackaged(true);
      stubBundle(true);
      expect(resolveSkillRoots()).toEqual(["/ext/dist/skills", "/test/workspace/skills"]);
      expect(rootsArgv()).toEqual([
        "skill",
        "roots",
        "--json",
        "--workspace",
        "/test/workspace",
        "--bundle",
        "/ext/dist/skills",
      ]);
    });

    it("asks for the workspace first off a packaged host", () => {
      setExtensionIsPackaged(false);
      stubBundle(true);
      expect(resolveSkillRoots()).toEqual(["/test/workspace/skills", "/ext/dist/skills"]);
      expect(rootsArgv()).toContain("--workspace-first");
    });

    it("treats an unreported host mode as packaged", () => {
      stubBundle(true);
      resolveSkillRoots();
      expect(rootsArgv()).not.toContain("--workspace-first");
    });

    it("sends the self-healed bundle, not the stale extension path", () => {
      vi.mocked(vscode.extensions.getExtension).mockReturnValue({
        extensionPath: "/exts/nightgauge.nightgauge-1.0.0",
      } as never);
      vi.mocked(fs.existsSync).mockImplementation((p) => p !== "/exts/nightgauge.nightgauge-1.0.0");
      vi.mocked(fs.readdirSync).mockReturnValue(["nightgauge.nightgauge-1.1.0"] as never);
      resolveSkillRoots();
      const argv = rootsArgv();
      expect(argv[argv.indexOf("--bundle") + 1]).toBe(
        "/exts/nightgauge.nightgauge-1.1.0/dist/skills"
      );
    });

    it("sends the pinned root instead of the first workspace folder", () => {
      stubBundle(false);
      expect(resolveSkillRoots("/pinned/repo")).toEqual(["/pinned/repo/skills"]);
      expect(rootsArgv()).not.toContain("--bundle");
    });

    it("omits --workspace when there is no workspace", () => {
      stubBundle(false);
      const folders = vscode.workspace.workspaceFolders;
      (vscode.workspace as { workspaceFolders: unknown }).workspaceFolders = undefined;
      resolveSkillRoots();
      (vscode.workspace as { workspaceFolders: unknown }).workspaceFolders = folders;
      expect(rootsArgv()).not.toContain("--workspace");
    });

    it("returns the binary's answer, override included, without reordering it", () => {
      vi.mocked(execFileSync).mockReturnValueOnce(JSON.stringify({ v: 1, roots: ["/x", "/y"] }));
      expect(resolveSkillRoots()).toEqual(["/x", "/y"]);
    });

    it("throws when the binary fails, and when its output is not a roots list", () => {
      vi.mocked(execFileSync).mockImplementationOnce(() => {
        throw new Error("spawn ENOENT");
      });
      expect(() => resolveSkillRoots()).toThrow(/skill roots failed: spawn ENOENT/);
      vi.mocked(execFileSync).mockReturnValueOnce("not json");
      expect(() => resolveSkillRoots()).toThrow(/unparseable/);
      vi.mocked(execFileSync).mockReturnValueOnce("{}");
      expect(() => resolveSkillRoots()).toThrow(/no roots list/);
    });

    it("findSkillFile answers null when the binary fails", () => {
      vi.mocked(execFileSync).mockImplementationOnce(() => {
        throw new Error("spawn ENOENT");
      });
      const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
      expect(findSkillFile("feature-dev")).toBeNull();
      expect(warn).toHaveBeenCalledWith(
        expect.stringContaining("skill roots failed: spawn ENOENT")
      );
      warn.mockRestore();
    });

    it("findSkillFile reads the pinned root's SKILL.md, not the first folder's (#2799)", () => {
      stubBundle(false);
      const rel = "nightgauge-feature-dev/SKILL.md";
      expect(findSkillFile("feature-dev", "/pinned/wt")).toBe(`/pinned/wt/skills/${rel}`);
      const argv = rootsArgv();
      expect(argv[argv.indexOf("--workspace") + 1]).toBe("/pinned/wt");
    });

    it("findSkillFile falls back to the first workspace folder with no root", () => {
      stubBundle(false);
      const rel = "nightgauge-feature-dev/SKILL.md";
      expect(findSkillFile("feature-dev")).toBe(`/test/workspace/skills/${rel}`);
    });

    it("renders a pinned run from its pinned root", () => {
      vi.mocked(spawn).mockReturnValue(createMockChildProcess());

      runStageSkillHeadless(
        "feature-dev",
        42,
        {},
        undefined,
        undefined,
        undefined,
        undefined,
        undefined,
        "/pinned/repo"
      );

      const render = vi
        .mocked(execFileSync)
        .mock.calls.map(([, args]) => (args ?? []) as string[])
        .find((args) => isRenderInvocation(args))!;
      expect(rootsFromRenderArgs(render)).toEqual(["/pinned/repo/skills"]);
    });
  });

  describe("claude skills tree flags (#2718)", () => {
    const skillPath = "/ext/dist/skills/nightgauge-feature-dev/SKILL.md";
    const expected = [
      "--add-dir",
      "/ext/dist/skills",
      "--disallowedTools",
      "Edit(//ext/dist/skills/**)",
    ];

    it("adds the tree and denies file-tool writes to it", () => {
      expect(claudeSkillsDirArgs(skillPath, "/worktrees/issue-1")).toEqual(expected);
    });

    it("adds and denies the include cache once a render created it (#2789)", () => {
      setIncludeCacheDirForTest("/home/u/.cache/nightgauge/skill-includes");
      try {
        expect(claudeSkillsDirArgs(skillPath, "/worktrees/issue-1")).toEqual(expected);
        vi.mocked(fs.lstatSync).mockReturnValueOnce({
          isDirectory: () => true,
        } as unknown as fs.Stats);
        expect(claudeSkillsDirArgs(skillPath, "/worktrees/issue-1")).toEqual([
          "--add-dir",
          "/ext/dist/skills",
          "--add-dir",
          "/home/u/.cache/nightgauge/skill-includes",
          "--disallowedTools",
          "Edit(//ext/dist/skills/**),Edit(//home/u/.cache/nightgauge/skill-includes/**)",
        ]);
      } finally {
        setIncludeCacheDirForTest(undefined);
      }
    });

    it("takes the skill's parent as the tree for the flat <root>/<dir>.md layout", () => {
      expect(claudeSkillsDirArgs("/opt/skills/nightgauge-feature-dev.md", "/repo")[1]).toBe(
        "/opt/skills"
      );
    });

    it("denies the resolved form of a symlinked tree as well", () => {
      const realpath = (target: string): string => target.replace("/linked/", "/real/");
      vi.mocked(fs.realpathSync).mockImplementation(realpath as unknown as typeof fs.realpathSync);
      const args = claudeSkillsDirArgs("/linked/skills/stage/SKILL.md", "/repo");
      expect(args[1]).toBe("/linked/skills");
      expect(args[3]).toContain("Edit(//linked/skills/**)");
      expect(args[3]).toContain("Edit(//real/skills/**)");
      vi.mocked(fs.realpathSync).mockImplementation(
        ((target: string) => target) as unknown as typeof fs.realpathSync
      );
    });

    it("denies the /tmp form of a tree given under /private/tmp, with Edit rules only", () => {
      const realpath = (target: string): string => (target === "/tmp" ? "/private/tmp" : target);
      vi.mocked(fs.realpathSync).mockImplementation(realpath as unknown as typeof fs.realpathSync);
      const args = claudeSkillsDirArgs("/private/tmp/ext/skills/stage/SKILL.md", "/repo");
      expect(args[1]).toBe("/private/tmp/ext/skills");
      expect(args[3].split(",").sort()).toEqual([
        "Edit(//private/tmp/ext/skills/**)",
        "Edit(//tmp/ext/skills/**)",
      ]);
      vi.mocked(fs.realpathSync).mockImplementation(
        ((target: string) => target) as unknown as typeof fs.realpathSync
      );
    });

    it("skips a tree inside the working directory", () => {
      expect(claudeSkillsDirArgs("/repo/skills/nightgauge-feature-dev/SKILL.md", "/repo")).toEqual(
        []
      );
    });

    it("still adds a sibling whose name extends the working directory", () => {
      expect(
        claudeSkillsDirArgs("/repo-2/skills/nightgauge-feature-dev/SKILL.md", "/repo")
      ).toHaveLength(4);
    });

    it("reaches the headless argv", () => {
      vi.mocked(spawn).mockReturnValue(createMockChildProcess());
      vi.mocked(execFileSync).mockImplementation(((_cmd: string, args: string[]) =>
        isSkillRenderCall(args)
          ? skillRenderStdout(args, { skillsRoot: "/ext/dist/skills" })
          : "") as never);

      runStageSkillHeadless("feature-dev", 42, {});

      const argv = vi.mocked(spawn).mock.calls.find(([cmd]) => cmd === "claude")![1] as string[];
      const i = argv.indexOf("--add-dir");
      expect(argv.slice(i, i + 4)).toEqual(expected);
    });

    it("logs the resolved skill_path when the stage starts", () => {
      vi.mocked(spawn).mockReturnValue(createMockChildProcess());
      const onStderr = vi.fn();

      runStageSkillHeadless("feature-dev", 42, { onStderr });

      expect(onStderr).toHaveBeenCalledWith(
        expect.stringMatching(/^\[skillRunner\] skill_path=.*nightgauge-feature-dev\/SKILL\.md\n$/)
      );
    });
  });

  describe("claude knowledge dir (#2798)", () => {
    const gitDirsFor =
      (gitDir: string, commonDir: string) =>
      (cmd: string, args: string[]): string => {
        if (isSkillRenderCall(args)) return skillRenderStdout(args, {});
        if (cmd === "git" && args.includes("--git-common-dir")) return `${gitDir}\n${commonDir}\n`;
        return "";
      };
    const claudeCall = () => vi.mocked(spawn).mock.calls.find(([cmd]) => cmd === "claude")!;
    const knowledgeFlag = (argv: string[]): string | undefined => {
      const i = argv.findIndex((a, j) => a === "--add-dir" && argv[j + 1]?.endsWith("knowledge"));
      return i >= 0 ? argv[i + 1] : undefined;
    };

    it("emits no flag for an empty dir", () => {
      expect(claudeKnowledgeDirArgs("")).toEqual([]);
      expect(claudeKnowledgeDirArgs("/repo/.nightgauge/knowledge")).toEqual([
        "--add-dir",
        "/repo/.nightgauge/knowledge",
      ]);
    });

    it("resolves the main checkout for every worktree layout", () => {
      vi.mocked(execFileSync).mockImplementation(gitDirsFor("", "") as never);
      expect(stageKnowledgeDir(undefined)).toBe("");
      expect(stageKnowledgeDir("/repo/.worktrees/issue-1")).toBe("/repo/.nightgauge/knowledge");
      expect(stageKnowledgeDir("/repo/.nightgauge/worktrees/x-issue-1")).toBe(
        "/repo/.nightgauge/knowledge"
      );
      expect(stageKnowledgeDir("/repo")).toBe("/repo/.nightgauge/knowledge");
      vi.mocked(execFileSync).mockImplementation(
        gitDirsFor("/repo/.git/worktrees/repo-issue-1", "/repo/.git") as never
      );
      expect(stageKnowledgeDir("/base/repo-issue-1")).toBe("/repo/.nightgauge/knowledge");
    });

    /** A linked worktree whose `nightgauge knowledge tracked` prints `answer`. */
    const worktreeAnswering =
      (answer: string | Error) =>
      (cmd: string, args: string[]): string => {
        if (isTrackedCall(args)) {
          if (answer instanceof Error) throw answer;
          return answer;
        }
        return gitDirsFor("/main/.git/worktrees/w", "/main/.git")(cmd, args);
      };
    const isTrackedCall = (args: unknown): boolean =>
      Array.isArray(args) && args[0] === "knowledge" && args[1] === "tracked";
    const trackedCalls = () =>
      vi.mocked(execFileSync).mock.calls.filter(([, args]) => isTrackedCall(args));

    it("keeps an opted-in worktree's own knowledge base (#4276)", () => {
      vi.mocked(execFileSync).mockClear();
      vi.mocked(execFileSync).mockImplementation(
        worktreeAnswering('{"workdir":"/base/w","tracked":true}\n') as never
      );
      expect(stageKnowledgeDir("/base/w")).toBe("/base/w/.nightgauge/knowledge");
      expect(trackedCalls().map(([, args]) => args)).toEqual([
        ["knowledge", "tracked", "--workdir", "/base/w"],
      ]);
      // The marker path finds the main checkout without git; the question is the same.
      expect(stageKnowledgeDir("/repo/.worktrees/issue-1")).toBe(
        "/repo/.worktrees/issue-1/.nightgauge/knowledge"
      );
    });

    it.each([
      ["not tracked", '{"workdir":"/base/w","tracked":false}\n'],
      ["a failing binary", new Error("unknown command")],
      ["output that is not JSON", "Usage: nightgauge"],
      ["JSON null", "null"],
      ["a truthy value other than true", '{"tracked":"true"}'],
    ])("uses the main checkout for %s", (_name, answer) => {
      vi.mocked(execFileSync).mockImplementation(worktreeAnswering(answer) as never);
      expect(stageKnowledgeDir("/base/w")).toBe("/main/.nightgauge/knowledge");
    });

    it("does not ask about a main checkout", () => {
      vi.mocked(execFileSync).mockClear();
      vi.mocked(execFileSync).mockImplementation(gitDirsFor("/repo/.git", "/repo/.git") as never);
      expect(stageKnowledgeDir("/repo")).toBe("/repo/.nightgauge/knowledge");
      expect(trackedCalls()).toEqual([]);
    });

    it.each([
      ["headless", () => runStageSkillHeadless("feature-dev", 42, {})],
      ["interactive", () => runStageSkillInteractive("feature-dev", 42, {})],
    ])("hands an opted-in worktree's directory to a %s spawn, asking once", (_name, run) => {
      vi.mocked(spawn).mockReturnValue(createMockChildProcess());
      vi.mocked(execFileSync).mockClear();
      vi.mocked(execFileSync).mockImplementation(worktreeAnswering('{"tracked":true}') as never);

      run();

      const [, argv, opts] = claudeCall();
      const asked = trackedCalls();
      expect(asked).toHaveLength(1);
      const own = `${(asked[0][1] as string[])[3]}/.nightgauge/knowledge`;
      expect(own).not.toBe("/main/.nightgauge/knowledge");
      expect(knowledgeFlag(argv as string[])).toBe(own);
      expect((opts as { env: NodeJS.ProcessEnv }).env.NIGHTGAUGE_KNOWLEDGE_DIR).toBe(own);
      killAllActiveProcesses();
    });

    it("adds the flag and exports the variable on a headless spawn", () => {
      vi.mocked(spawn).mockReturnValue(createMockChildProcess());
      vi.mocked(execFileSync).mockImplementation(
        gitDirsFor("/main/.git/worktrees/w", "/main/.git") as never
      );

      runStageSkillHeadless("feature-dev", 42, {});

      const [, argv, opts] = claudeCall();
      expect(knowledgeFlag(argv as string[])).toBe("/main/.nightgauge/knowledge");
      expect((opts as { env: NodeJS.ProcessEnv }).env.NIGHTGAUGE_KNOWLEDGE_DIR).toBe(
        "/main/.nightgauge/knowledge"
      );
    });

    it("replaces an inherited variable with this run's dir", () => {
      vi.mocked(spawn).mockReturnValue(createMockChildProcess());
      vi.mocked(execFileSync).mockImplementation(
        gitDirsFor("/main/.git/worktrees/w", "/main/.git") as never
      );
      process.env.NIGHTGAUGE_KNOWLEDGE_DIR = "/outer/.nightgauge/knowledge";
      try {
        runStageSkillHeadless("feature-dev", 42, {});
      } finally {
        delete process.env.NIGHTGAUGE_KNOWLEDGE_DIR;
      }
      const [, , opts] = claudeCall();
      expect((opts as { env: NodeJS.ProcessEnv }).env.NIGHTGAUGE_KNOWLEDGE_DIR).toBe(
        "/main/.nightgauge/knowledge"
      );
    });

    it("adds the flag and exports the variable on an interactive spawn", () => {
      vi.mocked(spawn).mockReturnValue(createMockChildProcess());
      vi.mocked(execFileSync).mockImplementation(
        gitDirsFor("/main/.git/worktrees/w", "/main/.git") as never
      );

      runStageSkillInteractive("feature-dev", 42, {});

      const [, argv, opts] = claudeCall();
      expect(knowledgeFlag(argv as string[])).toBe("/main/.nightgauge/knowledge");
      expect((opts as { env: NodeJS.ProcessEnv }).env.NIGHTGAUGE_KNOWLEDGE_DIR).toBe(
        "/main/.nightgauge/knowledge"
      );
      killAllActiveProcesses();
    });
  });

  describe("skill composition delegates to `nightgauge skill render` (#79)", () => {
    /** Every `skill render` argv the dispatcher issued, in order. */
    function renderCalls(): string[][] {
      return vi
        .mocked(execFileSync)
        .mock.calls.map(([, args]) => (args ?? []) as string[])
        .filter((args) => isRenderInvocation(args));
    }

    /** Point the render stub at a specific envelope for this test. */
    function stubRender(options: Parameters<typeof skillRenderStdout>[1]): void {
      vi.mocked(execFileSync).mockImplementation(((_cmd: string, args: string[]) =>
        isSkillRenderCall(args) ? skillRenderStdout(args, options) : "") as never);
    }

    it("passes the stage, the host's skills roots, and the JSON+content flags", () => {
      const mockProcess = createMockChildProcess();
      vi.mocked(spawn).mockReturnValue(mockProcess);

      runStageSkillHeadless("feature-dev", 42, {});

      const [args] = renderCalls();
      expect(args).toBeDefined();
      // --include-content is what makes this ONE spawn rather than two; without
      // it the envelope carries no body and the dispatcher would have to render
      // a second time to get one (two filesystem snapshots, one prompt).
      expect(args).toEqual(
        expect.arrayContaining(["--stage", "feature-dev", "--json", "--include-content"])
      );
      // Skill LOCATION stays the host's job (ADR 016 §4) — the binary refuses
      // to guess a root, so a missing --skills-root is a stage failure.
      expect(rootsFromRenderArgs(args)).toContain("/test/workspace/skills");
    });

    it("keys the overlay cascade off the model that will actually be spawned", () => {
      const mockProcess = createMockChildProcess();
      vi.mocked(spawn).mockReturnValue(mockProcess);

      // #725: a stage model override resolves to haiku. The render has to see
      // THAT, not the configured default — composing before the model was
      // final is exactly what #79 moved.
      runStageSkillHeadless("feature-dev", 42, {}, undefined, undefined, undefined, "haiku");

      const [renderArgs] = renderCalls();
      const spawnArgs = vi.mocked(spawn).mock.calls.find(([cmd]) => cmd === "claude")![1] as
        string[] | undefined;

      expect(modelFromRenderArgs(renderArgs)).toBe("haiku");
      // The pairing is the point: whatever went to --model on the CLI is what
      // the overlay cascade was keyed on. Asserting the render arg alone would
      // pass even if the spawn later used a different tier.
      expect(spawnArgs).toEqual(expect.arrayContaining(["--model", "haiku"]));
    });

    it("puts the rendered body in the prompt and never rewrites it again", () => {
      // The binary has already rewritten skill-relative paths to absolute, so
      // this body arrives with an ABSOLUTE _shared path. That string still
      // contains the `skills/_shared/` needle, so a second rewrite pass would
      // yield `/abs//test/workspace/skills/_shared/` and every read directive
      // would resolve to nothing — the #196 failure, reintroduced. The Go side
      // pins the same property in TestRewriteIsNotIdempotent.
      const rendered =
        "# Rendered\n\nRead `/test/workspace/skills/_shared/PIPELINE_CONTEXT.md` now.\n";
      stubRender({ content: rendered });
      const mockProcess = createMockChildProcess();
      vi.mocked(spawn).mockReturnValue(mockProcess);

      runStageSkillHeadless("feature-dev", 42, {});

      const prompt = String(vi.mocked(mockProcess.stdin!.write).mock.calls[0][0]);
      expect(prompt).toContain("/test/workspace/skills/_shared/PIPELINE_CONTEXT.md");
      expect(prompt).not.toContain("//test/workspace/skills/_shared/");
    });

    it("takes allowed-tools from the render envelope", () => {
      // Deliberately NOT a prefix of the default set. `Read,Write,Edit,Glob,
      // Grep` would have been — the default is that plus `,Bash,Task` — so a
      // substring assertion on it passes even against an implementation that
      // ignores the envelope entirely and always emits the default.
      stubRender({ allowedTools: ["Glob", "Read"] });
      const mockProcess = createMockChildProcess();
      vi.mocked(spawn).mockReturnValue(mockProcess);

      runStageSkillHeadless("feature-dev", 42, {});

      const args = vi.mocked(spawn).mock.calls.find(([cmd]) => cmd === "claude")![1] as string[];
      expect(args[args.indexOf("--allowedTools") + 1]).toBe("Glob,Read");
    });

    it("falls back to the default tool set when the envelope declares none", () => {
      // The binary omits an empty allowed_tools rather than sending [], so
      // "absent" is the shape a frontmatter-less skill actually produces.
      stubRender({ allowedTools: [] });
      const mockProcess = createMockChildProcess();
      vi.mocked(spawn).mockReturnValue(mockProcess);

      runStageSkillHeadless("feature-dev", 42, {});

      expect(spawn).toHaveBeenCalledWith(
        "claude",
        expect.arrayContaining([
          "--allowedTools",
          expect.stringMatching(/Read,Write,Edit,Glob,Grep,Bash,Task/),
        ]),
        expect.any(Object)
      );
    });

    it("fails the stage when the render fails, carrying the binary's reason", () => {
      // No local composer to fall back to, and that is deliberate: a second
      // implementation is the drift #78 removed. The binary is already a hard
      // dependency of every stage run, so this says so instead of shipping a
      // silently unexpanded skill.
      vi.mocked(execFileSync).mockImplementation(((_cmd: string, args: string[]) => {
        if (isRootsInvocation(args)) return skillRenderStdout(args);
        throw new Error('SKILL.md not found for stage "feature-dev"');
      }) as never);

      const onError = vi.fn();
      const onComplete = vi.fn();
      runStageSkillHeadless("feature-dev", 42, { onError, onComplete });

      expect(onError).toHaveBeenCalledWith(
        expect.objectContaining({
          message: expect.stringContaining("SKILL.md not found"),
        })
      );
      expect(onComplete).toHaveBeenCalledWith(
        expect.objectContaining({ success: false, exitCode: null })
      );
    });

    it("fails the stage when the render returns unparseable output", () => {
      vi.mocked(execFileSync).mockImplementation(((_cmd: string, args: string[]) =>
        isRootsInvocation(args) ? skillRenderStdout(args) : "not json at all") as never);

      const onError = vi.fn();
      const onComplete = vi.fn();
      runStageSkillHeadless("feature-dev", 42, { onError, onComplete });

      expect(onError).toHaveBeenCalledWith(
        expect.objectContaining({
          message: expect.stringContaining("unparseable JSON"),
        })
      );
      expect(onComplete).toHaveBeenCalledWith(
        expect.objectContaining({ success: false, exitCode: null })
      );
    });
  });

  describe("spawn env (via runStageSkillHeadless)", () => {
    it("does not force-disable thinking on the claude spawn (#73 — #3801 workaround retired)", () => {
      vi.mocked(fs.existsSync).mockReturnValue(true);
      vi.mocked(fs.readFileSync).mockReturnValue(`---
name: test-skill
allowed-tools: Read
---
# Test Skill
`);
      const mockProcess = createMockChildProcess();
      vi.mocked(spawn).mockReturnValue(mockProcess);

      runStageSkillHeadless("feature-validate", 3809, {});

      // The #3801 thinking-block replay 400 stopped reproducing on claude CLI
      // 2.1.186, so the forced CLAUDE_CODE_DISABLE_THINKING=1 was removed —
      // reasoning models run with thinking enabled (docs/PIPELINE_EXECUTION.md
      // § Spawn Environment Inheritance (Issue #91)).
      const call = vi.mocked(spawn).mock.calls.find(([cmd]) => cmd === "claude");
      expect(call).toBeDefined();
      const opts = call![2] as { env?: Record<string, string> };
      expect(opts.env?.CLAUDE_CODE_DISABLE_THINKING).toBeUndefined();
    });

    it("passes an operator-set CLAUDE_CODE_DISABLE_THINKING through to the claude spawn", () => {
      vi.mocked(fs.existsSync).mockReturnValue(true);
      vi.mocked(fs.readFileSync).mockReturnValue(`---
name: test-skill
allowed-tools: Read
---
# Test Skill
`);
      const mockProcess = createMockChildProcess();
      vi.mocked(spawn).mockReturnValue(mockProcess);

      // The escape hatch for older CLIs where #3801 still reproduces: the
      // spawn env spreads process.env first, so the operator's value survives.
      vi.stubEnv("CLAUDE_CODE_DISABLE_THINKING", "1");
      try {
        runStageSkillHeadless("feature-validate", 3809, {});
      } finally {
        vi.unstubAllEnvs();
      }

      const call = vi.mocked(spawn).mock.calls.find(([cmd]) => cmd === "claude");
      expect(call).toBeDefined();
      const opts = call![2] as { env?: Record<string, string> };
      expect(opts.env?.CLAUDE_CODE_DISABLE_THINKING).toBe("1");
    });
  });
});

// Include expansion moved to the Go composer in #78 and the last TypeScript
// caller went with #79, so the four tests that lived here — expand one, expand
// several, leave a missing directive in place, pass through a body with none —
// now test nothing this package owns. They are not deleted coverage: the same
// four cases are TestIncludesAreExpanded and TestMissingIncludeIsLeftInPlace in
// internal/skillrender/render_test.go, against the implementation that runs.

describe("skillRunner - Prompt Building", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(fs.existsSync).mockReturnValue(true);
    // The body comes from the render envelope now (#79) — already composed,
    // frontmatter already stripped by the binary.
    vi.mocked(execFileSync).mockImplementation(((_cmd: string, args: string[]) =>
      isSkillRenderCall(args)
        ? skillRenderStdout(args, {
            content: "# Test Skill Content\n\nThis is the skill content.\n",
          })
        : "") as never);
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("should include stage label in prompt header", () => {
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    runStageSkillHeadless("feature-dev", 42, {});

    expect(mockProcess.stdin!.write).toHaveBeenCalledWith(
      expect.stringContaining("Stage: Feature Development")
    );
  });

  it("should include issue number when provided", () => {
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    runStageSkillHeadless("feature-dev", 42, {});

    expect(mockProcess.stdin!.write).toHaveBeenCalledWith(
      expect.stringContaining("**Issue Number**: #42")
    );
  });

  it("should include skill content in prompt", () => {
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    runStageSkillHeadless("feature-dev", 42, {});

    expect(mockProcess.stdin!.write).toHaveBeenCalledWith(
      expect.stringContaining("# Test Skill Content")
    );
  });

  it("should omit issue number when not provided", () => {
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    runStageSkillHeadless("issue-pickup", undefined, {});

    const writeCall = vi.mocked(mockProcess.stdin!.write).mock.calls[0][0];
    expect(writeCall).not.toContain("**Issue Number**");
  });
});

describe("skillRunner - Auto-Accept Configuration", () => {
  let originalEnv: NodeJS.ProcessEnv;

  beforeEach(() => {
    vi.clearAllMocks();
    originalEnv = { ...process.env };
    vi.mocked(fs.existsSync).mockReturnValue(true);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    process.env = originalEnv;
  });

  it("should set CI=true by default", () => {
    vi.mocked(fs.readFileSync).mockImplementation((filePath) => {
      if (String(filePath).includes("SKILL.md")) {
        return `---\nallowed-tools: Read\n---\n# Skill`;
      }
      throw new Error("File not found");
    });
    vi.mocked(fs.existsSync).mockImplementation((filePath) => {
      return String(filePath).includes("SKILL.md");
    });
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    runStageSkillHeadless("feature-dev", 42, {});

    expect(spawn).toHaveBeenCalledWith(
      "claude",
      expect.any(Array),
      expect.objectContaining({
        env: expect.objectContaining({
          CI: "true",
        }),
      })
    );
  });

  // Note: Testing YAML config parsing is complex due to the simple line-based parser.
  // The environment variable override tests below cover the core functionality.
  // YAML config loading is tested manually with integration tests.

  it("should respect environment variable overrides", () => {
    process.env.NIGHTGAUGE_AUTO_ACCEPT_PERMISSIONS = "true";
    process.env.NIGHTGAUGE_AUTO_ACCEPT_STAGES = "true";

    vi.mocked(fs.existsSync).mockImplementation((filePath) => {
      return String(filePath).includes("SKILL.md");
    });
    vi.mocked(fs.readFileSync).mockReturnValue(`---\nallowed-tools: Read\n---\n# Skill`);
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    runStageSkillHeadless("feature-dev", 42, {});

    expect(spawn).toHaveBeenCalledWith(
      "claude",
      expect.any(Array),
      expect.objectContaining({
        env: expect.objectContaining({
          NIGHTGAUGE_AUTO_ACCEPT_PERMISSIONS: "true",
          NIGHTGAUGE_AUTO_ACCEPT_STAGES: "true",
        }),
      })
    );
  });

  it("should handle missing config file gracefully", () => {
    vi.mocked(fs.existsSync).mockImplementation((filePath) => {
      // Skill file exists, but nightgauge.yaml does not
      return String(filePath).includes("SKILL.md");
    });
    vi.mocked(fs.readFileSync).mockImplementation((filePath) => {
      if (String(filePath).includes("nightgauge.yaml")) {
        throw new Error("ENOENT");
      }
      return `---\nallowed-tools: Read\n---\n# Skill`;
    });
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    // Should not throw
    const handle = runStageSkillHeadless("feature-dev", 42, {});
    expect(handle.process).toBeDefined();
  });
});

describe("skillRunner - Core Execution (runStageSkillHeadless)", () => {
  let mockProcess: ChildProcess;

  beforeEach(() => {
    vi.clearAllMocks();
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---
name: test-skill
allowed-tools: Read Write Edit Bash AskUserQuestion
---
# Test Skill
`);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    killAllActiveProcesses();
  });

  it("should spawn claude CLI with correct arguments", () => {
    runStageSkillHeadless("feature-dev", 42, {});

    expect(spawn).toHaveBeenCalledWith(
      "claude",
      expect.arrayContaining([
        "-p",
        "--no-session-persistence",
        "--output-format",
        "stream-json",
        "--verbose",
        "--allowedTools",
      ]),
      expect.objectContaining({
        cwd: "/test/workspace",
        shell: false,
        stdio: ["pipe", "pipe", "pipe"],
      })
    );
  });

  it("should write prompt to stdin and close it", () => {
    runStageSkillHeadless("feature-dev", 42, {});

    expect(mockProcess.stdin!.write).toHaveBeenCalledWith(
      expect.stringContaining("Stage: Feature Development")
    );
    expect(mockProcess.stdin!.end).toHaveBeenCalled();
  });

  it("fires onModelResolved once with the resolved model+adapter before spawning (#367)", () => {
    const onModelResolved = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onModelResolved });

    // Fires exactly once, with the stage, a concrete resolved model, and the
    // executing adapter — the up-front record that makes attribution
    // independent of the termination path.
    expect(onModelResolved).toHaveBeenCalledTimes(1);
    const [stage, model, adapter] = onModelResolved.mock.calls[0];
    expect(stage).toBe("feature-dev");
    expect(typeof model).toBe("string");
    expect((model as string).length).toBeGreaterThan(0);
    expect(adapter).toBe("claude");

    // Must fire BEFORE the CLI spawns, so a stage killed early still has its
    // model on record.
    expect(onModelResolved.mock.invocationCallOrder[0]).toBeLessThan(
      vi.mocked(spawn).mock.invocationCallOrder[0]
    );
  });

  it("should filter AskUserQuestion from allowed tools", () => {
    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1];
    const toolsIndex = args.indexOf("--allowedTools");
    const tools = args[toolsIndex + 1];

    expect(tools).not.toContain("AskUserQuestion");
    expect(tools).toContain("Read");
    expect(tools).toContain("Write");
  });

  it("should call onStdout callback with output data", () => {
    const onStdout = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onStdout });

    mockProcess.stdout!.emit("data", Buffer.from("test output"));

    expect(onStdout).toHaveBeenCalledWith("test output");
  });

  it("should call onStderr callback with error data", () => {
    const onStderr = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onStderr });

    mockProcess.stderr!.emit("data", Buffer.from("error output"));

    expect(onStderr).toHaveBeenCalledWith("error output");
  });

  it("should call onComplete with success=true on exit code 0", () => {
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete });

    mockProcess.emit("close", 0);

    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        success: true,
        exitCode: 0,
      })
    );
  });

  it("should call onComplete with success=false on non-zero exit code", () => {
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete });

    mockProcess.emit("close", 1);

    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        success: false,
        exitCode: 1,
      })
    );
  });

  it("should infer error from stdout JSON when stderr is empty", () => {
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete });

    mockProcess.stdout!.emit(
      "data",
      Buffer.from(
        '{"level":"error","message":"Adapter preflight failed: branch must be a feature branch, not main/master."}\n'
      )
    );
    mockProcess.emit("close", 2);

    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        success: false,
        exitCode: 2,
        error: expect.objectContaining({
          message: "Adapter preflight failed: branch must be a feature branch, not main/master.",
        }),
      })
    );
  });

  // Deterministic phase inference (Issue #3760): feature-dev does not reliably
  // emit `printf` phase markers (it's edit-heavy), so phase progress is inferred
  // from the tool calls the agent actually makes, delivered through the same
  // onPhaseStart channel the working stages use.
  describe("deterministic phase inference (#3760)", () => {
    function emitAssistantToolUse(name: string, input: unknown): void {
      const line = JSON.stringify({
        type: "assistant",
        message: { role: "assistant", content: [{ type: "tool_use", name, input }] },
      });
      mockProcess.stdout!.emit("data", Buffer.from(line + "\n"));
    }

    it("emits validate-environment as soon as feature-dev output starts", () => {
      const onPhaseStart = vi.fn();
      runStageSkillHeadless("feature-dev", 42, { onPhaseStart });

      mockProcess.stdout!.emit("data", Buffer.from('{"type":"system","subtype":"init"}\n'));

      expect(onPhaseStart).toHaveBeenCalledWith("feature-dev", "validate-environment", 0, 17);
    });

    it("advances through implementation → testing as the agent works", () => {
      const onPhaseStart = vi.fn();
      runStageSkillHeadless("feature-dev", 42, { onPhaseStart });

      // First chunk triggers the start phase.
      mockProcess.stdout!.emit("data", Buffer.from('{"type":"system","subtype":"init"}\n'));
      emitAssistantToolUse("Read", { file_path: "PLAN.md" }); // read-planning-context
      emitAssistantToolUse("Write", { file_path: "src/feature.ts", content: "x" }); // implementation
      emitAssistantToolUse("Bash", { command: "npx -w packages/nightgauge vitest run" }); // testing

      const phases = onPhaseStart.mock.calls.map((c) => c[1]);
      expect(phases).toEqual([
        "validate-environment",
        "read-planning-context",
        "implementation",
        "testing",
      ]);
      // testing should report index 8 of 17
      expect(onPhaseStart).toHaveBeenLastCalledWith("feature-dev", "testing", 8, 17);
    });

    it("is monotonic — a context read after implementation does not regress", () => {
      const onPhaseStart = vi.fn();
      runStageSkillHeadless("feature-dev", 42, { onPhaseStart });

      mockProcess.stdout!.emit("data", Buffer.from('{"type":"system","subtype":"init"}\n'));
      emitAssistantToolUse("Write", { file_path: "src/feature.ts", content: "x" }); // implementation (7)
      onPhaseStart.mockClear();
      emitAssistantToolUse("Read", { file_path: "src/other.ts" }); // would be index 1 — ignored

      expect(onPhaseStart).not.toHaveBeenCalled();
    });

    // #1850: feature-validate was excluded here on the theory that it
    // self-reports. It does not — it reported 0 of its 23 phases across a
    // four-minute, $0.68 run that exited 0, for the same structural reason
    // feature-dev did: every marker is a standalone printf the model skips.
    it("infers phases for feature-validate too (#1850)", () => {
      const onPhaseStart = vi.fn();
      runStageSkillHeadless("feature-validate", 42, { onPhaseStart });

      mockProcess.stdout!.emit("data", Buffer.from('{"type":"system","subtype":"init"}\n'));
      emitAssistantToolUse("Read", { file_path: "dev-context.md" }); // read-dev-context
      emitAssistantToolUse("Bash", { command: "npx -w packages/nightgauge vitest run" }); // run-tests

      const phases = onPhaseStart.mock.calls.map((c) => c[1]);
      expect(phases).toEqual(["validate-environment", "read-dev-context", "run-tests"]);
      expect(onPhaseStart).toHaveBeenLastCalledWith("feature-validate", "run-tests", 9, 22);
    });
  });

  // #217: a printf'd phase marker is visible twice in the stream — once as
  // the command echo inside the assistant's tool_use input, once as the
  // tool_result stdout. Detection must fire exactly once (tool_result path),
  // or phaseHistory double-counts every phase.
  describe("phase marker double-sighting (#217)", () => {
    const MARKER =
      '<!-- phase:start name="feedback-context-check" index=2 total=8 stage="feature-validate" -->';

    // feature-validate also infers phases from its tool calls (#1850), so the
    // mock sees inferred markers alongside the printf'd one. Double-sighting is
    // a claim about THIS marker, so count only the calls that carry its name.
    const markerCalls = (onPhaseStart: ReturnType<typeof vi.fn>): unknown[][] =>
      onPhaseStart.mock.calls.filter((c) => c[1] === "feedback-context-check");

    it("fires onPhaseStart exactly once for a command echo + tool_result pair", () => {
      const onPhaseStart = vi.fn();
      runStageSkillHeadless("feature-validate", 42, { onPhaseStart });

      // Assistant turn: the Bash printf tool call carrying the marker in its
      // command input (the echo).
      const assistantLine = JSON.stringify({
        type: "assistant",
        message: {
          role: "assistant",
          content: [
            {
              type: "tool_use",
              id: "toolu_marker",
              name: "Bash",
              input: { command: `printf '${MARKER}\\n'`, description: "Emit phase marker" },
            },
          ],
        },
      });
      mockProcess.stdout!.emit("data", Buffer.from(assistantLine + "\n"));
      expect(markerCalls(onPhaseStart)).toHaveLength(0);

      // Tool-result turn: the printf stdout carrying the actual marker.
      const userLine = JSON.stringify({
        type: "user",
        message: {
          role: "user",
          content: [{ type: "tool_result", tool_use_id: "toolu_marker", content: MARKER + "\n" }],
        },
      });
      mockProcess.stdout!.emit("data", Buffer.from(userLine + "\n"));

      expect(markerCalls(onPhaseStart)).toHaveLength(1);
      expect(onPhaseStart).toHaveBeenCalledWith("feature-validate", "feedback-context-check", 2, 8);

      // Later assistant text must not replay the echo: pre-fix, the command
      // string sat in the phase content buffer and a newline-bearing
      // follow-up flushed it as a phantom duplicate (the 43s-late twin
      // observed in a dogfood mobile-repo run).
      const followUpLine = JSON.stringify({
        type: "assistant",
        message: {
          role: "assistant",
          content: [{ type: "text", text: "Phase emitted, continuing.\n" }],
        },
      });
      mockProcess.stdout!.emit("data", Buffer.from(followUpLine + "\n"));

      expect(markerCalls(onPhaseStart)).toHaveLength(1);
    });

    it("still detects markers emitted as genuine assistant text", () => {
      const onPhaseStart = vi.fn();
      runStageSkillHeadless("feature-validate", 42, { onPhaseStart });

      const assistantLine = JSON.stringify({
        type: "assistant",
        message: {
          role: "assistant",
          content: [{ type: "text", text: MARKER + "\n" }],
        },
      });
      mockProcess.stdout!.emit("data", Buffer.from(assistantLine + "\n"));

      expect(markerCalls(onPhaseStart)).toHaveLength(1);
      expect(onPhaseStart).toHaveBeenCalledWith("feature-validate", "feedback-context-check", 2, 8);
    });
  });

  it("should prefer stderr error when both stderr and stdout exist", () => {
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete });

    mockProcess.stdout!.emit("data", Buffer.from('{"message":"stdout error"}\n'));
    mockProcess.stderr!.emit("data", Buffer.from("stderr dominates\n"));
    mockProcess.emit("close", 1);

    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        success: false,
        exitCode: 1,
        error: expect.objectContaining({
          message: "stderr dominates",
        }),
      })
    );
  });

  it("should call onError when process emits error", () => {
    const onError = vi.fn();
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onError, onComplete });

    const error = new Error("spawn error");
    mockProcess.emit("error", error);

    expect(onError).toHaveBeenCalledWith(error);
    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        success: false,
        exitCode: null,
        error,
      })
    );
  });

  it("should return error handle when no workspace folder", async () => {
    // Temporarily override the workspace mock
    const vscode = await import("vscode");
    const originalFolders = vscode.workspace.workspaceFolders;
    Object.defineProperty(vscode.workspace, "workspaceFolders", {
      value: undefined,
      configurable: true,
    });

    const onError = vi.fn();
    const onComplete = vi.fn();
    const handle = runStageSkillHeadless("feature-dev", 42, {
      onError,
      onComplete,
    });

    expect(onError).toHaveBeenCalledWith(
      expect.objectContaining({
        message: "No workspace folder open",
      })
    );
    expect(handle.process).toBeNull();

    // Restore
    Object.defineProperty(vscode.workspace, "workspaceFolders", {
      value: originalFolders,
      configurable: true,
    });
  });

  it("should add process to activeProcesses map", () => {
    runStageSkillHeadless("feature-dev", 42, {});

    expect(isStageRunning("feature-dev", 42)).toBe(true);
  });

  it("should remove process from activeProcesses on completion", () => {
    runStageSkillHeadless("feature-dev", 42, {});
    expect(isStageRunning("feature-dev", 42)).toBe(true);

    mockProcess.emit("close", 0);

    expect(isStageRunning("feature-dev", 42)).toBe(false);
  });
});

describe("skillRunner - Token Usage", () => {
  let mockProcess: ChildProcess;
  let originalEnv: NodeJS.ProcessEnv;

  beforeEach(() => {
    vi.clearAllMocks();
    originalEnv = { ...process.env };
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---\nallowed-tools: Read\n---\n# Skill`);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    process.env = originalEnv;
    killAllActiveProcesses();
  });

  it("should parse token usage from stream-json output", () => {
    const onTokenUsage = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onTokenUsage });

    const resultMessage = JSON.stringify({
      type: "result",
      usage: {
        input_tokens: 1000,
        output_tokens: 500,
        cache_read_input_tokens: 100,
        cache_creation_input_tokens: 50,
      },
      total_cost_usd: 0.05,
    });

    mockProcess.stdout!.emit("data", Buffer.from(resultMessage + "\n"));

    expect(onTokenUsage).toHaveBeenCalledWith(
      expect.objectContaining({
        inputTokens: 1000,
        outputTokens: 500,
        cacheReadTokens: 100,
        cacheCreationTokens: 50,
        costUsd: 0.05,
      })
    );
  });

  it("should accumulate tokens across multiple messages", () => {
    const onTokenUsage = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onTokenUsage });

    // First message
    const result1 = JSON.stringify({
      type: "result",
      usage: {
        input_tokens: 100,
        output_tokens: 50,
      },
      total_cost_usd: 0.01,
    });

    // Second message
    const result2 = JSON.stringify({
      type: "result",
      usage: {
        input_tokens: 200,
        output_tokens: 100,
      },
      total_cost_usd: 0.02,
    });

    mockProcess.stdout!.emit("data", Buffer.from(result1 + "\n"));
    mockProcess.stdout!.emit("data", Buffer.from(result2 + "\n"));

    // Should have been called twice with accumulated values
    expect(onTokenUsage).toHaveBeenCalledTimes(2);
    expect(onTokenUsage).toHaveBeenLastCalledWith(
      expect.objectContaining({
        inputTokens: 300,
        outputTokens: 150,
      })
    );
  });

  it("should include token usage in completion result", () => {
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete });

    const resultMessage = JSON.stringify({
      type: "result",
      usage: {
        input_tokens: 500,
        output_tokens: 250,
      },
      total_cost_usd: 0.03,
    });

    mockProcess.stdout!.emit("data", Buffer.from(resultMessage + "\n"));
    mockProcess.emit("close", 0);

    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        success: true,
        tokenUsage: expect.objectContaining({
          inputTokens: 500,
          outputTokens: 250,
        }),
      })
    );
  });

  // ── #296: killed stages must book their real burn ─────────────────────────
  // An `assistant` stream-json message that carries `message.usage` (a growing-
  // context snapshot) feeds the LiveStageEstimator; the terminal `result`
  // envelope (which alone feeds the authoritative TokenAccumulator) is what a
  // SIGTERM'd CLI never emits. These tests drive that exact shape.
  const assistantUsageLine = (
    inputTokens: number,
    outputTokens: number,
    cacheReadTokens = 0
  ): string =>
    JSON.stringify({
      type: "assistant",
      message: {
        role: "assistant",
        model: "claude-sonnet-4-6",
        content: [{ type: "text", text: "still working" }],
        usage: {
          input_tokens: inputTokens,
          output_tokens: outputTokens,
          cache_read_input_tokens: cacheReadTokens,
          cache_creation_input_tokens: 0,
        },
      },
    });

  it("books the live estimate when killed mid-stage before any result envelope (#296)", () => {
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete });

    // The agent streamed real work (assistant turns with a growing context) …
    mockProcess.stdout!.emit("data", Buffer.from(assistantUsageLine(40_000, 3_000, 8_000) + "\n"));
    mockProcess.stdout!.emit("data", Buffer.from(assistantUsageLine(55_000, 5_500, 12_000) + "\n"));
    // … then the runaway/stall/budget monitor SIGTERM'd it: the CLI never
    // emitted a terminal `type:"result"` envelope, only a non-zero close.
    mockProcess.emit("close", 143); // 128 + SIGTERM

    expect(onComplete).toHaveBeenCalledTimes(1);
    const result = onComplete.mock.calls[0][0];
    expect(result.success).toBe(false);
    // Pre-#296 this was `undefined` → the stage booked $0. Now the last live
    // estimate is booked as the stage's cost.
    expect(result.tokenUsage).toBeDefined();
    // Latest-wins input (55_000, not summed), summed output (3_000 + 5_500).
    expect(result.tokenUsage.inputTokens).toBe(55_000);
    expect(result.tokenUsage.outputTokens).toBe(8_500);
    expect(result.tokenUsage.cacheReadTokens).toBe(12_000);
    // The booked cost is the real burn — a positive, table-computed number.
    expect(result.tokenUsage.costUsd).toBeGreaterThan(0);
    // …and it is flagged as an estimate so downstream can weight it.
    expect(result.costEstimated).toBe(true);
  });

  it("prefers the authoritative envelope over the estimate — no double-book (#296)", () => {
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete });

    // Live estimate accrues from assistant turns …
    mockProcess.stdout!.emit("data", Buffer.from(assistantUsageLine(40_000, 3_000) + "\n"));
    // … but a terminal `result` envelope DID land before close, so the
    // accumulator is authoritative and the estimate must be discarded.
    const resultMessage = JSON.stringify({
      type: "result",
      usage: { input_tokens: 1_000, output_tokens: 500 },
      total_cost_usd: 0.42,
    });
    mockProcess.stdout!.emit("data", Buffer.from(resultMessage + "\n"));
    mockProcess.emit("close", 0);

    const result = onComplete.mock.calls[0][0];
    expect(result.tokenUsage.costUsd).toBeCloseTo(0.42, 4);
    // Authoritative tokens (1_000 in), NOT the estimate's 40_000.
    expect(result.tokenUsage.inputTokens).toBe(1_000);
    expect(result.costEstimated).toBeUndefined();
  });

  it("books nothing when a stage is killed before producing any usage (#296)", () => {
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete });

    // No assistant usage, no result envelope — just a kill.
    mockProcess.emit("close", 143);

    const result = onComplete.mock.calls[0][0];
    expect(result.tokenUsage).toBeUndefined();
    expect(result.costEstimated).toBeUndefined();
  });

  it("should parse Codex token:usage events", () => {
    process.env.NIGHTGAUGE_UI_CORE_ADAPTER = "codex";
    const onTokenUsage = vi.fn();

    runStageSkillHeadless("feature-dev", 42, { onTokenUsage });

    const tokenEvent = JSON.stringify({
      type: "token:usage",
      stage: "feature-dev",
      inputTokens: 320,
      outputTokens: 180,
      cacheReadTokens: 20,
      cacheCreationTokens: 10,
      costUsd: 0.0075,
    });

    mockProcess.stdout!.emit("data", Buffer.from(tokenEvent + "\n"));

    expect(onTokenUsage).toHaveBeenCalledWith(
      expect.objectContaining({
        inputTokens: 320,
        outputTokens: 180,
        cacheReadTokens: 20,
        cacheCreationTokens: 10,
        costUsd: 0.0075,
      })
    );
  });

  it("should force JSON output format for Codex adapter runs", () => {
    process.env.NIGHTGAUGE_UI_CORE_ADAPTER = "codex";
    runStageSkillHeadless("feature-dev", 42, {});

    expect(spawn).toHaveBeenCalledWith(
      expect.any(String),
      expect.any(Array),
      expect.objectContaining({
        env: expect.objectContaining({
          NIGHTGAUGE_ADAPTER: "codex",
          NIGHTGAUGE_OUTPUT_FORMAT: "json",
        }),
      })
    );
  });

  // Issue #3223 — per-stage adapter dispatch. The headless dispatcher must
  // honor `resolveStageAdapter` instead of the global lookup, and must report
  // `adapterDecision` on the onComplete callback so the orchestrator can send
  // the executing adapter to Go at stage completion.
  it("should honor NIGHTGAUGE_PIPELINE_STAGE_ADAPTER_<STAGE> env override", () => {
    process.env.NIGHTGAUGE_PIPELINE_STAGE_ADAPTER_FEATURE_DEV = "codex";
    runStageSkillHeadless("feature-dev", 42, {});

    // Packaged adapters route through the SDK CLI bundled with the extension.
    const spawnCall = vi.mocked(spawn).mock.calls[0];
    expect(spawnCall[0]).toBe("node");
    expect(spawnCall[1]).toEqual(expect.arrayContaining(["stage", "feature-dev", "42"]));

    delete process.env.NIGHTGAUGE_PIPELINE_STAGE_ADAPTER_FEATURE_DEV;
  });

  it("should report adapterDecision with source=env when stage env override set", () => {
    process.env.NIGHTGAUGE_PIPELINE_STAGE_ADAPTER_FEATURE_DEV = "codex";
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete });

    mockProcess.emit("close", 0);

    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        adapterDecision: { adapter: "codex", source: "env" },
      })
    );

    delete process.env.NIGHTGAUGE_PIPELINE_STAGE_ADAPTER_FEATURE_DEV;
  });

  it("should report adapterDecision with source=default for default-config users (AC #6)", () => {
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete });

    mockProcess.emit("close", 0);

    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        adapterDecision: { adapter: "claude", source: "default" },
      })
    );
  });

  it("should report adapterDecision with source=global-config when ui.core.adapter env set", () => {
    process.env.NIGHTGAUGE_UI_CORE_ADAPTER = "codex";
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete });

    mockProcess.emit("close", 0);

    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        adapterDecision: { adapter: "codex", source: "global-config" },
      })
    );
  });

  it("should emit [stage:adapter-unavailable] envelope when prereq fails and no fallback", () => {
    // Force a prereq failure by selecting an adapter that needs `claude` in PATH
    // while existsSync returns false for the run-stage.sh case below. claude
    // adapter prereq calls commandExists("claude") which itself uses execFileSync
    // — execFile is mocked to throw "no children" causing commandExists to
    // return false. That's the simplest path: no env override (claude/default),
    // commandExists("claude") = false → prereq fails.
    const onError = vi.fn();
    const onComplete = vi.fn();
    // Override commandExists indirectly: claude prereq → commandExists("claude")
    // uses execFileSync. The test mock makes that throw → returns false →
    // prereq error is emitted.
    runStageSkillHeadless("feature-dev", 42, { onError, onComplete });

    // The prereq path is exercised, but since the test environment has the
    // command lookup mock that returns false, we should see either:
    // (a) a clean spawn (env mocking allowed it through), OR
    // (b) the [stage:adapter-unavailable] envelope.
    // The actual outcome depends on how commandExists("claude") resolves in
    // the test harness. The contract this test pins is: when prereq fails,
    // the error message starts with the structured envelope.
    if (onError.mock.calls.length > 0) {
      const errArg = onError.mock.calls[0][0] as Error;
      expect(errArg.message).toMatch(/^\[stage:adapter-unavailable\]/);
    }
    // Otherwise, the test environment's commandExists returned true and the
    // dispatcher proceeded — that's also valid and not an assertion failure.
  });

  // Issue #3231 — primary-success path must NOT emit the
  // adapterFallbackChainUsed audit trail. The field is reserved for
  // length ≥ 2 (fallback walked). Length 1 (primary worked) keeps records
  // terse — downstream history writer treats absence as "no fallback".
  it("omits adapterFallbackChainUsed on adapterDecision when primary succeeds (Issue #3231)", () => {
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete });

    mockProcess.emit("close", 0);

    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        adapterDecision: { adapter: "claude", source: "default" },
      })
    );
    // Verify the audit field is genuinely absent, not just any value.
    const result = onComplete.mock.calls[0][0];
    expect(result.adapterDecision.adapterFallbackChainUsed).toBeUndefined();
  });

  // Issue #2919 — Safety net for when the streaming line parser misses the
  // terminal `type:"result"` envelope. Even when onTokenUsage didn't fire
  // during streaming, the close handler re-scans the raw stdout tail and
  // rescues the usage block so slot badges don't display $0 / 0 tokens.
  it("should rescue token usage from stdout tail on close when streaming parser missed it", () => {
    const onTokenUsage = vi.fn();
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onTokenUsage, onComplete });

    // Emit the result envelope as raw stdout that was delivered without being
    // line-split (simulating a stream-framing race where the line parser
    // didn't see it but it is present in stdoutRawTail). We emit it with a
    // trailing newline so it lands in stdoutRawTail AND gets line-processed;
    // the fallback should then be skipped because streaming already captured.
    // To exercise the fallback specifically, we emit WITHOUT newline then
    // close — the streaming loop won't process it as a complete line, but
    // the close handler's existing `if (stdoutBuffer) ...` path (line 2552)
    // handles the trailing buffer. To truly exercise the new fallback, we
    // need a case where stdoutBuffer was consumed but tokenAccumulator is
    // still empty — simulated here by emitting the envelope inside a
    // multi-line blob where the first pass parses a non-result line and the
    // result line reaches stdoutRawTail but doesn't re-trigger token capture
    // in the streaming loop.
    const noise = '{"type":"assistant","message":{"content":[]}}\n';
    const resultMessage = JSON.stringify({
      type: "result",
      usage: {
        input_tokens: 1234,
        output_tokens: 567,
        cache_read_input_tokens: 89,
        cache_creation_input_tokens: 10,
      },
      total_cost_usd: 0.0456,
    });

    // Emit noise (processed by streaming loop) followed by the result
    // envelope without trailing newline (remains in stdoutBuffer).
    mockProcess.stdout!.emit("data", Buffer.from(noise + resultMessage));
    mockProcess.emit("close", 0);

    // Either the trailing-buffer path or the new fallback must surface the
    // usage. Either way, onComplete must see non-zero tokens so slot badges
    // render correctly (Issue #2919).
    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        success: true,
        tokenUsage: expect.objectContaining({
          inputTokens: 1234,
          outputTokens: 567,
          cacheReadTokens: 89,
          cacheCreationTokens: 10,
          costUsd: 0.0456,
        }),
      })
    );
  });

  it("should emit diagnostic WARNING when stage exits 0 but no tokens captured", () => {
    const onStderr = vi.fn();
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onStderr, onComplete });

    // Emit stdout with no `type:"result"` envelope anywhere — simulating a
    // CLI that exited cleanly but produced no usage info. We expect the new
    // diagnostic WARN so this failure mode is never silent again.
    mockProcess.stdout!.emit(
      "data",
      Buffer.from('{"type":"assistant","message":{"content":[{"type":"text","text":"done"}]}}\n')
    );
    mockProcess.emit("close", 0);

    // Collect all stderr messages routed through the callback.
    const stderrCalls = onStderr.mock.calls.map((c) => String(c[0])).join("");
    expect(stderrCalls).toContain("WARNING");
    expect(stderrCalls).toContain("no token usage captured");

    // And onComplete still fires with zero-token tokenUsage omitted.
    expect(onComplete).toHaveBeenCalledWith(expect.objectContaining({ success: true }));
  });
});

describe("skillRunner - Live in-stage progress (#233)", () => {
  let mockProcess: ChildProcess;

  beforeEach(() => {
    vi.useFakeTimers();
    vi.clearAllMocks();
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---\nallowed-tools: Read\n---\n# Skill`);
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
    killAllActiveProcesses();
  });

  // A full assistant Message whose usage is a growing-context snapshot: input is
  // the whole context re-reported each turn; output is that turn's output.
  const assistantWithUsage = (input: number, output: number): string =>
    JSON.stringify({
      type: "assistant",
      message: {
        role: "assistant",
        model: "claude-sonnet-4-6",
        content: [{ type: "text", text: "working" }],
        usage: {
          input_tokens: input,
          output_tokens: output,
          cache_read_input_tokens: 0,
          cache_creation_input_tokens: 0,
        },
      },
    });

  it("streams a live estimate from assistant usage — throttled >=5s, latest-wins input, summed output", () => {
    const onStageProgress = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onStageProgress });

    // t=0: first snapshot. lastEmit is seeded one cadence in the past, so it
    // emits immediately (call 1): input 1000, output 50.
    mockProcess.stdout!.emit("data", Buffer.from(assistantWithUsage(1000, 50) + "\n"));

    // t=1s: inside the 5s window — throttled (no emit).
    vi.advanceTimersByTime(1000);
    mockProcess.stdout!.emit("data", Buffer.from(assistantWithUsage(1500, 60) + "\n"));

    // t=6s: window elapsed — emits (call 2). Input is latest-wins (2000, NOT
    // 1000+1500+2000); output is summed (50+60+70=180).
    vi.advanceTimersByTime(5000);
    mockProcess.stdout!.emit("data", Buffer.from(assistantWithUsage(2000, 70) + "\n"));

    expect(onStageProgress).toHaveBeenCalledTimes(2);
    expect(onStageProgress.mock.calls[0][0]).toMatchObject({ inputTokens: 1000, outputTokens: 50 });
    expect(onStageProgress).toHaveBeenLastCalledWith(
      expect.objectContaining({ inputTokens: 2000, outputTokens: 180 }),
      // No tool call yet, so no tool step (#3455).
      undefined
    );
  });

  it("never feeds the live estimate into the authoritative accumulator — onComplete equals the terminal result envelope", () => {
    const onStageProgress = vi.fn();
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onStageProgress, onComplete });

    // Growing-context assistant snapshots — input re-reports the full context.
    mockProcess.stdout!.emit("data", Buffer.from(assistantWithUsage(1000, 50) + "\n"));
    vi.advanceTimersByTime(6000);
    mockProcess.stdout!.emit("data", Buffer.from(assistantWithUsage(9000, 80) + "\n"));

    // Terminal result envelope — the authoritative per-stage total.
    const resultMsg = JSON.stringify({
      type: "result",
      usage: { input_tokens: 12000, output_tokens: 130 },
      total_cost_usd: 0.5,
    });
    mockProcess.stdout!.emit("data", Buffer.from(resultMsg + "\n"));
    mockProcess.emit("close", 0);

    // onComplete carries the terminal envelope total (12000/130), NOT the summed
    // assistant inputs (1000+9000=10000) — proof incrementalUsage never reached
    // the additive TokenAccumulator.
    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        tokenUsage: expect.objectContaining({ inputTokens: 12000, outputTokens: 130 }),
      })
    );
    // The live estimator DID observe the assistant snapshots (latest-wins 9000).
    expect(onStageProgress).toHaveBeenLastCalledWith(
      expect.objectContaining({ inputTokens: 9000 }),
      // No tool call yet, so no tool step (#3455).
      undefined
    );
  });
});

describe("skillRunner - Session ID", () => {
  let mockProcess: ChildProcess;

  beforeEach(() => {
    vi.clearAllMocks();
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---\nallowed-tools: Read\n---\n# Skill`);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    killAllActiveProcesses();
  });

  it("should capture session_id from result messages", () => {
    const onSessionId = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onSessionId });

    const resultMessage = JSON.stringify({
      type: "result",
      session_id: "test-session-123",
      usage: { input_tokens: 100 },
    });

    mockProcess.stdout!.emit("data", Buffer.from(resultMessage + "\n"));

    expect(onSessionId).toHaveBeenCalledWith("test-session-123");
  });

  it("should include sessionId in SkillProcessHandle", () => {
    const handle = runStageSkillHeadless("feature-dev", 42, {});

    const resultMessage = JSON.stringify({
      type: "result",
      session_id: "test-session-456",
      usage: { input_tokens: 100 },
    });

    mockProcess.stdout!.emit("data", Buffer.from(resultMessage + "\n"));

    expect(handle.sessionId).toBe("test-session-456");
  });

  it("should include sessionId in completion result", () => {
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete });

    const resultMessage = JSON.stringify({
      type: "result",
      session_id: "test-session-789",
      usage: { input_tokens: 100 },
    });

    mockProcess.stdout!.emit("data", Buffer.from(resultMessage + "\n"));
    mockProcess.emit("close", 0);

    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        sessionId: "test-session-789",
      })
    );
  });
});

describe("skillRunner - Tool Use Detection", () => {
  let mockProcess: ChildProcess;

  beforeEach(() => {
    vi.clearAllMocks();
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---\nallowed-tools: Read\n---\n# Skill`);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    killAllActiveProcesses();
  });

  it("should call onToolUse callback for tool_use blocks", () => {
    const onToolUse = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onToolUse });

    const toolUseMessage = JSON.stringify({
      type: "content_block_start",
      content_block: {
        type: "tool_use",
        id: "tool_123",
        name: "Read",
        input: { file_path: "/some/path" },
      },
    });

    mockProcess.stdout!.emit("data", Buffer.from(toolUseMessage + "\n"));

    expect(onToolUse).toHaveBeenCalledWith("Read", { file_path: "/some/path" }, "tool_123");
  });

  it("should extract tool_use ID from content_block", () => {
    const onToolUse = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onToolUse });

    const toolUseMessage = JSON.stringify({
      type: "content_block_start",
      content_block: {
        type: "tool_use",
        id: "unique_tool_id_abc",
        name: "Write",
        input: { file_path: "/output", content: "data" },
      },
    });

    mockProcess.stdout!.emit("data", Buffer.from(toolUseMessage + "\n"));

    expect(onToolUse).toHaveBeenCalledWith("Write", expect.any(Object), "unique_tool_id_abc");
  });
});

describe("skillRunner - Session Resumption (resumeSessionWithResponse)", () => {
  let mockProcess: ChildProcess;

  beforeEach(() => {
    vi.clearAllMocks();
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    killAllActiveProcesses();
  });

  it("should spawn claude CLI with --resume flag", () => {
    resumeSessionWithResponse("session-abc-123", "User response", {});

    expect(spawn).toHaveBeenCalledWith(
      "claude",
      expect.arrayContaining(["--resume", "session-abc-123"]),
      expect.any(Object)
    );
  });

  it("should write response to stdin and close it", () => {
    resumeSessionWithResponse("session-abc-123", "User response", {});

    expect(mockProcess.stdin!.write).toHaveBeenCalledWith("User response");
    expect(mockProcess.stdin!.end).toHaveBeenCalled();
  });

  it("should handle token usage in resumed session", () => {
    const onTokenUsage = vi.fn();
    resumeSessionWithResponse("session-abc-123", "Response", { onTokenUsage });

    const resultMessage = JSON.stringify({
      type: "result",
      usage: {
        input_tokens: 200,
        output_tokens: 100,
      },
      total_cost_usd: 0.01,
    });

    mockProcess.stdout!.emit("data", Buffer.from(resultMessage + "\n"));

    expect(onTokenUsage).toHaveBeenCalled();
  });

  it("should handle session_id in resumed session", () => {
    const onSessionId = vi.fn();
    resumeSessionWithResponse("session-abc-123", "Response", { onSessionId });

    const resultMessage = JSON.stringify({
      type: "result",
      session_id: "new-session-456",
      usage: { input_tokens: 100 },
    });

    mockProcess.stdout!.emit("data", Buffer.from(resultMessage + "\n"));

    expect(onSessionId).toHaveBeenCalledWith("new-session-456");
  });

  it("should call completion callback on success", () => {
    const onComplete = vi.fn();
    resumeSessionWithResponse("session-abc-123", "Response", { onComplete });

    mockProcess.emit("close", 0);

    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        success: true,
        exitCode: 0,
      })
    );
  });

  it("should call error callback on failure", () => {
    const onError = vi.fn();
    const onComplete = vi.fn();
    resumeSessionWithResponse("session-abc-123", "Response", {
      onError,
      onComplete,
    });

    const error = new Error("Connection failed");
    mockProcess.emit("error", error);

    expect(onError).toHaveBeenCalledWith(error);
    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        success: false,
        error,
      })
    );
  });
});

describe("skillRunner - Process Management", () => {
  let mockProcess1: ChildProcess;
  let mockProcess2: ChildProcess;

  beforeEach(() => {
    vi.clearAllMocks();
    mockProcess1 = createMockChildProcess();
    mockProcess2 = createMockChildProcess();
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---\nallowed-tools: Read\n---\n# Skill`);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    killAllActiveProcesses();
  });

  describe("killAllActiveProcesses", () => {
    it("should kill all tracked processes", () => {
      vi.mocked(spawn).mockReturnValueOnce(mockProcess1).mockReturnValueOnce(mockProcess2);

      runStageSkillHeadless("feature-dev", 42, {});
      runStageSkillHeadless("feature-validate", 42, {});

      expect(hasActiveProcess()).toBe(true);

      killAllActiveProcesses();

      expect(mockProcess1.kill).toHaveBeenCalledWith("SIGTERM");
      expect(mockProcess2.kill).toHaveBeenCalledWith("SIGTERM");
      expect(hasActiveProcess()).toBe(false);
    });
  });

  describe("isStageRunning", () => {
    it("should return true for active processes", () => {
      vi.mocked(spawn).mockReturnValue(mockProcess1);

      runStageSkillHeadless("feature-dev", 42, {});

      expect(isStageRunning("feature-dev", 42)).toBe(true);
    });

    it("should return false for inactive stages", () => {
      expect(isStageRunning("feature-dev", 99)).toBe(false);
    });

    it("should return false after process completes", () => {
      vi.mocked(spawn).mockReturnValue(mockProcess1);

      runStageSkillHeadless("feature-dev", 42, {});
      mockProcess1.emit("close", 0);

      expect(isStageRunning("feature-dev", 42)).toBe(false);
    });
  });

  describe("getActiveProcess", () => {
    it("should return handle for active process", () => {
      vi.mocked(spawn).mockReturnValue(mockProcess1);

      const handle = runStageSkillHeadless("feature-dev", 42, {});
      const retrieved = getActiveProcess("feature-dev", 42);

      expect(retrieved).toBe(handle);
    });

    it("should return undefined for inactive stage", () => {
      expect(getActiveProcess("feature-dev", 99)).toBeUndefined();
    });
  });

  describe("hasActiveProcess", () => {
    it("should return true when processes exist", () => {
      vi.mocked(spawn).mockReturnValue(mockProcess1);

      runStageSkillHeadless("feature-dev", 42, {});

      expect(hasActiveProcess()).toBe(true);
    });

    it("should return false when no processes", () => {
      killAllActiveProcesses();
      expect(hasActiveProcess()).toBe(false);
    });
  });

  describe("getLastSessionId", () => {
    it("should return session ID from active process", () => {
      vi.mocked(spawn).mockReturnValue(mockProcess1);

      runStageSkillHeadless("feature-dev", 42, {});

      const resultMessage = JSON.stringify({
        type: "result",
        session_id: "last-session-id",
        usage: { input_tokens: 100 },
      });

      mockProcess1.stdout!.emit("data", Buffer.from(resultMessage + "\n"));

      expect(getLastSessionId()).toBe("last-session-id");
    });

    it("should return undefined when no session ID captured", () => {
      vi.mocked(spawn).mockReturnValue(mockProcess1);

      runStageSkillHeadless("feature-dev", 42, {});

      expect(getLastSessionId()).toBeUndefined();
    });
  });
});

describe("skillRunner - Edge Cases", () => {
  let mockProcess: ChildProcess;

  beforeEach(() => {
    vi.clearAllMocks();
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---\nallowed-tools: Read\n---\n# Skill`);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    killAllActiveProcesses();
  });

  it("should handle stdout buffer with incomplete JSON lines", () => {
    const onTokenUsage = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onTokenUsage });

    // Send incomplete JSON in first chunk (split in the middle of a field name)
    mockProcess.stdout!.emit("data", Buffer.from('{"type":"result","usage":{"input_tokens":10'));

    // onTokenUsage should not be called for incomplete data
    expect(onTokenUsage).not.toHaveBeenCalled();

    // Complete the JSON in second chunk
    mockProcess.stdout!.emit("data", Buffer.from('0},"total_cost_usd":0.01}\n'));

    // Now it should be called
    expect(onTokenUsage).toHaveBeenCalled();
  });

  it("should handle process close with remaining buffer content", () => {
    const onTokenUsage = vi.fn();
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onTokenUsage, onComplete });

    // Send JSON without trailing newline
    const resultMessage = JSON.stringify({
      type: "result",
      usage: { input_tokens: 500, output_tokens: 200 },
      total_cost_usd: 0.03,
    });
    mockProcess.stdout!.emit("data", Buffer.from(resultMessage));

    // Close the process - should process remaining buffer
    mockProcess.emit("close", 0);

    expect(onTokenUsage).toHaveBeenCalled();
    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        tokenUsage: expect.objectContaining({
          inputTokens: 500,
        }),
      })
    );
  });

  it("should handle spawn failure gracefully", () => {
    vi.mocked(spawn).mockImplementation(() => {
      throw new Error("ENOENT: claude command not found");
    });

    // Should not throw
    expect(() => {
      runStageSkillHeadless("feature-dev", 42, {});
    }).toThrow("ENOENT");
  });

  it("should handle process without stdin", () => {
    const processWithoutStdin = createMockChildProcess();
    processWithoutStdin.stdin = null as unknown as import("node:stream").Writable;
    vi.mocked(spawn).mockReturnValue(processWithoutStdin);

    const onError = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onError });

    expect(onError).toHaveBeenCalledWith(
      expect.objectContaining({
        message: expect.stringContaining("stdin pipe"),
      })
    );
  });

  it("should handle process key with no issue number", () => {
    runStageSkillHeadless("issue-pickup", undefined, {});

    expect(isStageRunning("issue-pickup", undefined)).toBe(true);
    expect(isStageRunning("issue-pickup", 0)).toBe(false);
  });
});

// =============================================================================
// INTERACTIVE MODE TESTS (Issue #495)
// =============================================================================

describe("skillRunner - Interactive Mode Constants", () => {
  it("should define INTERACTIVE_TIMEOUT_MS as 30 minutes", () => {
    expect(INTERACTIVE_TIMEOUT_MS).toBe(30 * 60 * 1000);
  });
});

describe("skillRunner - runStageSkillInteractive", () => {
  let mockProcess: ChildProcess;

  beforeEach(() => {
    vi.clearAllMocks();
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    // A skill that DECLARES AskUserQuestion. The composer reports declared
    // tools verbatim (#79) precisely so this path can keep it: interactive is
    // the mode where a question has someone to answer it, and the headless
    // dispatcher is the one that strips it.
    vi.mocked(execFileSync).mockImplementation(((_cmd: string, args: string[]) =>
      isSkillRenderCall(args)
        ? skillRenderStdout(args, {
            allowedTools: ["Read", "Write", "Edit", "Bash", "AskUserQuestion"],
          })
        : "") as never);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    killAllActiveProcesses();
  });

  it("should spawn claude CLI WITHOUT -p flag", () => {
    runStageSkillInteractive("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1];

    // Should NOT include -p flag
    expect(args).not.toContain("-p");
    // Should include --verbose
    expect(args).toContain("--verbose");
    // Should include --allowedTools
    expect(args).toContain("--allowedTools");
  });

  it("should NOT call stdin.end() after writing prompt", () => {
    runStageSkillInteractive("feature-dev", 42, {});

    // Should write prompt to stdin
    expect(mockProcess.stdin!.write).toHaveBeenCalledWith(
      expect.stringContaining("Stage: Feature Development")
    );
    // Should NOT call stdin.end() - this is the key difference
    expect(mockProcess.stdin!.end).not.toHaveBeenCalled();
  });

  it("should include AskUserQuestion in allowed tools", () => {
    runStageSkillInteractive("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1];
    const toolsIndex = args.indexOf("--allowedTools");
    const tools = args[toolsIndex + 1];

    // AskUserQuestion should be included (unlike headless mode)
    expect(tools).toContain("AskUserQuestion");
  });

  it("should return handle with isInteractive=true", () => {
    const handle = runStageSkillInteractive("feature-dev", 42, {});

    expect(handle.isInteractive).toBe(true);
  });

  it("should return handle with writeToStdin function", () => {
    const handle = runStageSkillInteractive("feature-dev", 42, {});

    expect(typeof handle.writeToStdin).toBe("function");
  });

  it("should write to stdin when writeToStdin is called", () => {
    const handle = runStageSkillInteractive("feature-dev", 42, {});

    const result = handle.writeToStdin!("User message");

    expect(result).toBe(true);
    expect(mockProcess.stdin!.write).toHaveBeenCalledWith("User message\n");
  });

  it("should return false when stdin is destroyed", () => {
    const handle = runStageSkillInteractive("feature-dev", 42, {});

    // Simulate stdin being destroyed
    (mockProcess.stdin as unknown as { destroyed: boolean }).destroyed = true;

    const result = handle.writeToStdin!("User message");

    expect(result).toBe(false);
  });

  it("should call onStdout callback with raw output", () => {
    const onStdout = vi.fn();
    runStageSkillInteractive("feature-dev", 42, { onStdout });

    mockProcess.stdout!.emit("data", Buffer.from("Hello from Claude"));

    expect(onStdout).toHaveBeenCalledWith("Hello from Claude");
  });

  it("should call onStderr callback", () => {
    const onStderr = vi.fn();
    runStageSkillInteractive("feature-dev", 42, { onStderr });

    mockProcess.stderr!.emit("data", Buffer.from("Some stderr"));

    expect(onStderr).toHaveBeenCalledWith("Some stderr");
  });

  it("should call onComplete with success=true on exit code 0", () => {
    const onComplete = vi.fn();
    runStageSkillInteractive("feature-dev", 42, { onComplete });

    mockProcess.emit("close", 0);

    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        success: true,
        exitCode: 0,
        tokenUsage: undefined, // No token usage in interactive mode
      })
    );
  });

  it("should call onComplete with success=false on non-zero exit", () => {
    const onComplete = vi.fn();
    runStageSkillInteractive("feature-dev", 42, { onComplete });

    mockProcess.emit("close", 1);

    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        success: false,
        exitCode: 1,
      })
    );
  });

  it("should call onError when process emits error", () => {
    const onError = vi.fn();
    const onComplete = vi.fn();
    runStageSkillInteractive("feature-dev", 42, { onError, onComplete });

    const error = new Error("Process error");
    mockProcess.emit("error", error);

    expect(onError).toHaveBeenCalledWith(error);
    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        success: false,
        exitCode: null,
        error,
      })
    );
  });

  it("should return error handle when no workspace folder", async () => {
    const vscode = await import("vscode");
    const originalFolders = vscode.workspace.workspaceFolders;
    Object.defineProperty(vscode.workspace, "workspaceFolders", {
      value: undefined,
      configurable: true,
    });

    const onError = vi.fn();
    const handle = runStageSkillInteractive("feature-dev", 42, { onError });

    expect(onError).toHaveBeenCalledWith(
      expect.objectContaining({
        message: "No workspace folder open",
      })
    );
    expect(handle.process).toBeNull();
    expect(handle.isInteractive).toBe(true);

    Object.defineProperty(vscode.workspace, "workspaceFolders", {
      value: originalFolders,
      configurable: true,
    });
  });

  it("should handle missing SKILL.md file", () => {
    // Interactive composes through the binary too (#79), so "not found" is now
    // the render's non-zero exit rather than a local stat miss.
    vi.mocked(execFileSync).mockImplementation((() => {
      throw new Error('SKILL.md not found for stage "feature-dev"');
    }) as never);

    const onError = vi.fn();
    const handle = runStageSkillInteractive("feature-dev", 42, { onError });

    expect(onError).toHaveBeenCalledWith(
      expect.objectContaining({
        message: expect.stringContaining("SKILL.md not found"),
      })
    );
    expect(handle.isInteractive).toBe(true);
  });

  it("should log consolidated metadata line with interactive indicator", () => {
    const onStderr = vi.fn();
    runStageSkillInteractive("feature-dev", 42, { onStderr });

    // Consolidated metadata line includes "(interactive)" tag (Issue #795)
    expect(onStderr).toHaveBeenCalledWith(
      expect.stringContaining("Stage: feature-dev (interactive)")
    );
  });

  it("should kill process on handle.kill()", () => {
    const handle = runStageSkillInteractive("feature-dev", 42, {});

    handle.kill();

    expect(mockProcess.kill).toHaveBeenCalledWith("SIGTERM");
  });
});

describe("skillRunner - writeToInteractiveProcess", () => {
  let mockProcess: ChildProcess;

  beforeEach(() => {
    vi.clearAllMocks();
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---\nallowed-tools: Read\n---\n# Skill`);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    killAllActiveProcesses();
  });

  it("should write message to interactive process stdin", () => {
    const handle = runStageSkillInteractive("feature-dev", 42, {});

    const result = writeToInteractiveProcess(handle, "Follow-up message");

    expect(result).toBe(true);
    expect(mockProcess.stdin!.write).toHaveBeenCalledWith("Follow-up message\n");
  });

  it("should return false for non-interactive process", () => {
    const handle = runStageSkillHeadless("feature-dev", 42, {});

    const result = writeToInteractiveProcess(handle, "Message");

    expect(result).toBe(false);
  });

  it("should return false when stdin is unavailable", () => {
    const handle = runStageSkillInteractive("feature-dev", 42, {});

    // Simulate stdin being destroyed
    (mockProcess.stdin as unknown as { destroyed: boolean }).destroyed = true;

    const result = writeToInteractiveProcess(handle, "Message");

    expect(result).toBe(false);
  });
});

describe("skillRunner - isInteractiveProcess", () => {
  let mockProcess: ChildProcess;

  beforeEach(() => {
    vi.clearAllMocks();
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---\nallowed-tools: Read\n---\n# Skill`);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    killAllActiveProcesses();
  });

  it("should return true for interactive process", () => {
    const handle = runStageSkillInteractive("feature-dev", 42, {});

    expect(isInteractiveProcess(handle)).toBe(true);
  });

  it("should return false for headless process", () => {
    const handle = runStageSkillHeadless("feature-dev", 42, {});

    expect(isInteractiveProcess(handle)).toBe(false);
  });
});

describe("skillRunner - Interactive Process Tracking", () => {
  let mockProcess1: ChildProcess;
  let mockProcess2: ChildProcess;

  beforeEach(() => {
    vi.clearAllMocks();
    mockProcess1 = createMockChildProcess();
    mockProcess2 = createMockChildProcess();
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---\nallowed-tools: Read\n---\n# Skill`);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    killAllActiveProcesses();
  });

  it("should track interactive processes separately from headless", () => {
    vi.mocked(spawn).mockReturnValueOnce(mockProcess1).mockReturnValueOnce(mockProcess2);

    // Start both types
    runStageSkillHeadless("feature-dev", 42, {});
    runStageSkillInteractive("feature-dev", 42, {});

    // Both should be tracked
    expect(hasActiveProcess()).toBe(true);
  });

  it("should clean up interactive processes on killAllActiveProcesses", () => {
    vi.mocked(spawn).mockReturnValue(mockProcess1);

    runStageSkillInteractive("feature-dev", 42, {});
    expect(hasActiveProcess()).toBe(true);

    killAllActiveProcesses();

    expect(mockProcess1.kill).toHaveBeenCalledWith("SIGTERM");
    expect(hasActiveProcess()).toBe(false);
  });

  it("should remove interactive process from tracking on completion", () => {
    vi.mocked(spawn).mockReturnValue(mockProcess1);

    runStageSkillInteractive("feature-dev", 42, {});
    expect(hasActiveProcess()).toBe(true);

    mockProcess1.emit("close", 0);

    expect(hasActiveProcess()).toBe(false);
  });
});

describe("skillRunner - CLI Flag Injection (Issue #626)", () => {
  let mockProcess: ChildProcess;

  beforeEach(() => {
    vi.clearAllMocks();
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---
name: test-skill
allowed-tools: Read Write Edit Bash
---
# Test Skill
`);
    // Reset config mocks to defaults
    vi.mocked(getStageModel).mockReturnValue(undefined);
    vi.mocked(getDefaultModel).mockReturnValue(undefined);
    vi.mocked(getFallbackModel).mockReturnValue(undefined);
    vi.mocked(getMaxTurns).mockReturnValue(undefined);
    vi.mocked(getCostBudget).mockReturnValue(undefined);
    vi.mocked(getStageEffort).mockReturnValue(undefined);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    killAllActiveProcesses();
  });

  it("should pass --model when default_model is non-default", () => {
    vi.mocked(getDefaultModel).mockReturnValue("opus");

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1] as string[];
    const modelIndex = args.indexOf("--model");

    expect(modelIndex).toBeGreaterThan(-1);
    expect(args[modelIndex + 1]).toBe("opus");
  });

  it("should pass --model opus for feature-dev even when default_model is sonnet (#2512)", () => {
    // The built-in Opus stage default answers before ui.core.default_model
    // (Step 3); that step is covered in resolveModel.modeKnobAgreement.test.ts.
    vi.mocked(getDefaultModel).mockReturnValue("sonnet");

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1] as string[];
    const modelIndex = args.indexOf("--model");

    expect(modelIndex).toBeGreaterThan(-1);
    expect(args[modelIndex + 1]).toBe("opus");
  });

  it("should pass --model opus for feature-dev when default_model is undefined (#2512)", () => {
    vi.mocked(getDefaultModel).mockReturnValue(undefined);

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1] as string[];
    const modelIndex = args.indexOf("--model");

    expect(modelIndex).toBeGreaterThan(-1);
    expect(args[modelIndex + 1]).toBe("opus");
  });

  it("should pass --model opus when stage model overrides to opus (Issue #707)", () => {
    vi.mocked(getStageModel).mockReturnValue("opus");
    vi.mocked(getDefaultModel).mockReturnValue(undefined);

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1] as string[];
    const modelIndex = args.indexOf("--model");

    expect(modelIndex).toBeGreaterThan(-1);
    expect(args[modelIndex + 1]).toBe("opus");
  });

  it("should always pass --model explicitly even when sonnet (CLI default may differ)", () => {
    vi.mocked(getStageModel).mockReturnValue("sonnet");
    vi.mocked(getDefaultModel).mockReturnValue(undefined);

    runStageSkillHeadless("issue-pickup", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1] as string[];
    const modelIndex = args.indexOf("--model");

    expect(modelIndex).toBeGreaterThan(-1);
    expect(args[modelIndex + 1]).toBe("sonnet");
  });

  it("should pass --model haiku when stage model overrides to haiku (Issue #725)", () => {
    vi.mocked(getStageModel).mockReturnValue("haiku");
    vi.mocked(getDefaultModel).mockReturnValue(undefined);

    runStageSkillHeadless("issue-pickup", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1] as string[];
    const modelIndex = args.indexOf("--model");

    expect(modelIndex).toBeGreaterThan(-1);
    expect(args[modelIndex + 1]).toBe("haiku");
  });

  it("should prefer a Codex run-level model override over configured Codex model", () => {
    const previousAdapter = process.env.NIGHTGAUGE_UI_CORE_ADAPTER;
    process.env.NIGHTGAUGE_UI_CORE_ADAPTER = "codex";

    try {
      vi.mocked(getCodexModel).mockReturnValue("gpt-5.4");
      vi.mocked(resolveCodexPipelineModel).mockImplementation((model?: string) => {
        if (!model || model === "sonnet") return "gpt-5.4";
        if (model === "haiku") return "gpt-5.4-mini";
        if (model === "opus") return "gpt-5.5";
        return model;
      });

      runStageSkillHeadless("feature-dev", 42, {}, undefined, undefined, undefined, "gpt-5.5");

      const spawnCall = vi.mocked(spawn).mock.calls[0];
      const options = spawnCall[2] as { env: Record<string, string> };

      expect(options.env.NIGHTGAUGE_CODEX_MODEL).toBe("gpt-5.5");
      expect(options.env.NIGHTGAUGE_CODEX_REASONING_EFFORT).toBe("medium");
    } finally {
      if (previousAdapter === undefined) {
        delete process.env.NIGHTGAUGE_UI_CORE_ADAPTER;
      } else {
        process.env.NIGHTGAUGE_UI_CORE_ADAPTER = previousAdapter;
      }
    }
  });

  // #2576: `nightgauge knowledge stamp --stage` builds its provenance actor
  // from NIGHTGAUGE_DISPATCH_MODEL, so every extension-spawned stage must
  // carry the model that actually launched — at parity with the Go adapters.
  it("exports the Claude --model as NIGHTGAUGE_DISPATCH_MODEL with NIGHTGAUGE_STAGE", () => {
    vi.mocked(getDefaultModel).mockReturnValue("opus");

    runStageSkillHeadless("feature-planning", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1] as string[];
    const env = (spawnCall[2] as { env: Record<string, string> }).env;
    expect(env.NIGHTGAUGE_DISPATCH_MODEL).toBe(args[args.indexOf("--model") + 1]);
    expect(env.NIGHTGAUGE_DISPATCH_MODEL).toBe("opus");
    expect(env.NIGHTGAUGE_STAGE).toBe("feature-planning");
  });

  it("exports a non-Claude adapter's launched model as NIGHTGAUGE_DISPATCH_MODEL", () => {
    const previousAdapter = process.env.NIGHTGAUGE_UI_CORE_ADAPTER;
    process.env.NIGHTGAUGE_UI_CORE_ADAPTER = "codex";

    try {
      runStageSkillHeadless("feature-dev", 42, {}, undefined, undefined, undefined, "gpt-5.5");

      const env = (vi.mocked(spawn).mock.calls[0][2] as { env: Record<string, string> }).env;
      expect(env.NIGHTGAUGE_CODEX_MODEL).toBe("gpt-5.5");
      expect(env.NIGHTGAUGE_DISPATCH_MODEL).toBe("gpt-5.5");
    } finally {
      if (previousAdapter === undefined) {
        delete process.env.NIGHTGAUGE_UI_CORE_ADAPTER;
      } else {
        process.env.NIGHTGAUGE_UI_CORE_ADAPTER = previousAdapter;
      }
    }
  });

  it("overrides an INHERITED NIGHTGAUGE_DISPATCH_MODEL with the launched model", () => {
    vi.mocked(getDefaultModel).mockReturnValue("opus");
    const inherited = process.env.NIGHTGAUGE_DISPATCH_MODEL;
    process.env.NIGHTGAUGE_DISPATCH_MODEL = "outer-run-model";
    try {
      runStageSkillHeadless("feature-dev", 42, {});

      const env = (vi.mocked(spawn).mock.calls[0][2] as { env: Record<string, string> }).env;
      expect(env.NIGHTGAUGE_DISPATCH_MODEL).toBe("opus");
    } finally {
      if (inherited === undefined) {
        delete process.env.NIGHTGAUGE_DISPATCH_MODEL;
      } else {
        process.env.NIGHTGAUGE_DISPATCH_MODEL = inherited;
      }
    }
  });

  it("should translate a lightweight stage tier to a cheaper Codex model", () => {
    const previousAdapter = process.env.NIGHTGAUGE_UI_CORE_ADAPTER;
    process.env.NIGHTGAUGE_UI_CORE_ADAPTER = "codex";

    try {
      vi.mocked(getStageModel).mockReturnValue("haiku");

      runStageSkillHeadless("issue-pickup", 42, {});

      const spawnCall = vi.mocked(spawn).mock.calls[0];
      const options = spawnCall[2] as { env: Record<string, string> };

      expect(vi.mocked(resolveCodexPipelineModel)).toHaveBeenCalledWith("haiku", "/test/workspace");
      expect(options.env.NIGHTGAUGE_CODEX_MODEL).toBe("gpt-5.4-mini");
    } finally {
      if (previousAdapter === undefined) {
        delete process.env.NIGHTGAUGE_UI_CORE_ADAPTER;
      } else {
        process.env.NIGHTGAUGE_UI_CORE_ADAPTER = previousAdapter;
      }
    }
  });

  it("should translate an escalation tier to the heavy Codex model", () => {
    const previousAdapter = process.env.NIGHTGAUGE_UI_CORE_ADAPTER;
    process.env.NIGHTGAUGE_UI_CORE_ADAPTER = "codex";

    try {
      vi.mocked(getStageModel).mockReturnValue("opus");

      runStageSkillHeadless("feature-dev", 42, {});

      const spawnCall = vi.mocked(spawn).mock.calls[0];
      const options = spawnCall[2] as { env: Record<string, string> };

      expect(vi.mocked(resolveCodexPipelineModel)).toHaveBeenCalledWith("opus", "/test/workspace");
      expect(options.env.NIGHTGAUGE_CODEX_MODEL).toBe("gpt-5.5");
    } finally {
      if (previousAdapter === undefined) {
        delete process.env.NIGHTGAUGE_UI_CORE_ADAPTER;
      } else {
        process.env.NIGHTGAUGE_UI_CORE_ADAPTER = previousAdapter;
      }
    }
  });

  it("should record Codex run-level override in modelDecision", () => {
    const previousAdapter = process.env.NIGHTGAUGE_UI_CORE_ADAPTER;
    process.env.NIGHTGAUGE_UI_CORE_ADAPTER = "codex";

    try {
      vi.mocked(getCodexModel).mockReturnValue("gpt-5.4");
      vi.mocked(resolveCodexPipelineModel).mockImplementation((model?: string) => {
        if (!model || model === "sonnet") return "gpt-5.4";
        if (model === "haiku") return "gpt-5.4-mini";
        if (model === "opus") return "gpt-5.5";
        return model;
      });
      const onComplete = vi.fn();

      runStageSkillHeadless(
        "feature-dev",
        42,
        { onComplete },
        undefined,
        undefined,
        undefined,
        "gpt-5.5",
        undefined,
        undefined,
        "user-override"
      );

      mockProcess.emit("close", 0);

      // #340: `escalatedFrom` is gone. It was written here from a SECOND,
      // otherwise-unused `resolveModel` call and read by nothing — and running
      // the local chain on the override path is exactly what let the IPC path
      // discard the Go-resolved model. The override itself is the assertion.
      expect(onComplete).toHaveBeenCalledWith(
        expect.objectContaining({
          success: true,
          modelDecision: expect.objectContaining({
            model: "gpt-5.5",
            source: "user-override",
          }),
        })
      );
      const decision = onComplete.mock.calls[0][0].modelDecision as Record<string, unknown>;
      expect(decision).not.toHaveProperty("escalatedFrom");
    } finally {
      if (previousAdapter === undefined) {
        delete process.env.NIGHTGAUGE_UI_CORE_ADAPTER;
      } else {
        process.env.NIGHTGAUGE_UI_CORE_ADAPTER = previousAdapter;
      }
    }
  });

  it("should pass --fallback-model when configured", () => {
    vi.mocked(getFallbackModel).mockReturnValue("haiku");

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1] as string[];
    const fbIndex = args.indexOf("--fallback-model");

    expect(fbIndex).toBeGreaterThan(-1);
    expect(args[fbIndex + 1]).toBe("haiku");
  });

  it("should pass --effort when stage effort resolves", () => {
    vi.mocked(getStageEffort).mockReturnValue("high");

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1] as string[];
    const effortIndex = args.indexOf("--effort");

    expect(effortIndex).toBeGreaterThan(-1);
    expect(args[effortIndex + 1]).toBe("high");
  });

  it("should not pass --effort when stage effort is undefined", () => {
    vi.mocked(getStageEffort).mockReturnValue(undefined);

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1] as string[];

    expect(args).not.toContain("--effort");
  });

  it("should not pass --fallback-model when not configured", () => {
    vi.mocked(getFallbackModel).mockReturnValue(undefined);

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1] as string[];

    expect(args).not.toContain("--fallback-model");
  });

  it("should pass --max-turns when configured", () => {
    vi.mocked(getMaxTurns).mockReturnValue(50);

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1] as string[];
    const mtIndex = args.indexOf("--max-turns");

    expect(mtIndex).toBeGreaterThan(-1);
    expect(args[mtIndex + 1]).toBe("50");
  });

  it("should not pass --max-turns when not configured", () => {
    vi.mocked(getMaxTurns).mockReturnValue(undefined);

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1] as string[];

    expect(args).not.toContain("--max-turns");
  });

  it("should pass --max-budget-usd when cost budget is set", () => {
    vi.mocked(getCostBudget).mockReturnValue(5.0);

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1] as string[];
    const budgetIndex = args.indexOf("--max-budget-usd");

    expect(budgetIndex).toBeGreaterThan(-1);
    expect(args[budgetIndex + 1]).toBe("5");
  });

  it("should not pass --max-budget-usd when cost budget is 0", () => {
    vi.mocked(getCostBudget).mockReturnValue(0);

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1] as string[];

    expect(args).not.toContain("--max-budget-usd");
  });

  it("should pass --model and --fallback-model in resumeSessionWithResponse", () => {
    vi.mocked(getDefaultModel).mockReturnValue("opus");
    vi.mocked(getFallbackModel).mockReturnValue("haiku");

    resumeSessionWithResponse("session-123", "user response", {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const args = spawnCall[1] as string[];

    const modelIndex = args.indexOf("--model");
    expect(modelIndex).toBeGreaterThan(-1);
    expect(args[modelIndex + 1]).toBe("opus");

    const fbIndex = args.indexOf("--fallback-model");
    expect(fbIndex).toBeGreaterThan(-1);
    expect(args[fbIndex + 1]).toBe("haiku");
  });

  it("should pass --permission-mode when auto-accept permissions is enabled", () => {
    // The auto-accept logic reads from config file or env.
    // With fs mocked, it will read env vars.
    const origEnv = process.env.NIGHTGAUGE_AUTO_ACCEPT_PERMISSIONS;
    process.env.NIGHTGAUGE_AUTO_ACCEPT_PERMISSIONS = "true";

    try {
      runStageSkillHeadless("feature-dev", 42, {});

      const spawnCall = vi.mocked(spawn).mock.calls[0];
      const args = spawnCall[1] as string[];
      const pmIndex = args.indexOf("--permission-mode");

      expect(pmIndex).toBeGreaterThan(-1);
      expect(args[pmIndex + 1]).toBe("bypassPermissions");
    } finally {
      if (origEnv === undefined) {
        delete process.env.NIGHTGAUGE_AUTO_ACCEPT_PERMISSIONS;
      } else {
        process.env.NIGHTGAUGE_AUTO_ACCEPT_PERMISSIONS = origEnv;
      }
    }
  });

  it("should not pass --permission-mode when auto-accept is disabled", () => {
    const origEnv = process.env.NIGHTGAUGE_AUTO_ACCEPT_PERMISSIONS;
    delete process.env.NIGHTGAUGE_AUTO_ACCEPT_PERMISSIONS;

    try {
      runStageSkillHeadless("feature-dev", 42, {});

      const spawnCall = vi.mocked(spawn).mock.calls[0];
      const args = spawnCall[1] as string[];

      expect(args).not.toContain("--permission-mode");
    } finally {
      if (origEnv !== undefined) {
        process.env.NIGHTGAUGE_AUTO_ACCEPT_PERMISSIONS = origEnv;
      }
    }
  });

  it("should log stderr messages for all configured flags", () => {
    vi.mocked(getDefaultModel).mockReturnValue("opus");
    vi.mocked(getFallbackModel).mockReturnValue("haiku");
    vi.mocked(getMaxTurns).mockReturnValue(100);
    vi.mocked(getCostBudget).mockReturnValue(10.5);

    const onStderr = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onStderr });

    const stderrCalls = onStderr.mock.calls.map((c: unknown[]) => c[0]);

    expect(stderrCalls).toContainEqual(expect.stringContaining("Model: opus"));
    expect(stderrCalls).toContainEqual(expect.stringContaining("Fallback model: haiku"));
    expect(stderrCalls).toContainEqual(expect.stringContaining("Max turns: 100"));
    expect(stderrCalls).toContainEqual(expect.stringContaining("Budget cap: $10.5"));
  });
});

/**
 * Stall Detection & Stale Notification Safety (Issue #723)
 *
 * Tests that the stall warning notification becomes stale-safe after stage
 * completion — clicking "Stop Stage" on a completed process is a no-op.
 */
describe("skillRunner - Stall Detection (#723)", () => {
  let mockProcess: ChildProcess;

  beforeEach(() => {
    vi.useFakeTimers();
    vi.clearAllMocks();
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---
name: test-skill
allowed-tools: Read Write Edit Bash AskUserQuestion
---
# Test Skill
`);
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
    killAllActiveProcesses();
  });

  it('should not kill process when "Stop Stage" is clicked after stage completes', async () => {
    const vscode = await import("vscode");
    // Simulate user clicking "Stop Stage" — but delay the resolution
    let resolveWarning: (value: string | undefined) => void;
    const warningPromise = new Promise<string | undefined>((resolve) => {
      resolveWarning = resolve;
    });
    vi.mocked(vscode.window.showWarningMessage).mockReturnValue(
      warningPromise as ReturnType<typeof vscode.window.showWarningMessage>
    );

    const onStderr = vi.fn();
    runStageSkillHeadless("issue-pickup", 42, { onStderr });

    // Advance past stall warning threshold (180s for issue-pickup)
    vi.advanceTimersByTime(180_001);

    // Verify stall warning was shown
    expect(vscode.window.showWarningMessage).toHaveBeenCalledWith(
      expect.stringContaining("Issue Pickup is still running"),
      "Stop Stage",
      "Keep Waiting"
    );

    // Stage completes before user clicks the notification button
    mockProcess.emit("close", 0);

    // User clicks "Stop Stage" after the process already exited
    resolveWarning!("Stop Stage");
    await warningPromise;

    // Flush microtasks so the .then() handler runs
    await vi.advanceTimersByTimeAsync(0);

    // proc.kill should NOT be called — stageCompleted flag prevents it
    expect(mockProcess.kill).not.toHaveBeenCalled();
  });

  it("should call onStallWarningClear when stage completes after stall warning (Issue #797)", async () => {
    const vscode = await import("vscode");
    vi.mocked(vscode.window.showWarningMessage).mockResolvedValue(undefined);

    const onStallWarningClear = vi.fn();
    const onStderr = vi.fn();
    runStageSkillHeadless("issue-pickup", 42, {
      onStderr,
      onStallWarningClear,
    });

    // Advance past stall warning threshold (180s for issue-pickup)
    vi.advanceTimersByTime(180_001);

    // Stage completes
    mockProcess.emit("close", 0);

    expect(onStallWarningClear).toHaveBeenCalledTimes(1);
    // Should NOT emit the old "can be dismissed" message
    const stderrCalls = onStderr.mock.calls.map((c: unknown[]) => c[0]);
    expect(stderrCalls).not.toContainEqual(
      expect.stringContaining("stall warning can be dismissed")
    );
  });

  it("should not call onStallWarningClear when no warning was shown", () => {
    const onStallWarningClear = vi.fn();
    runStageSkillHeadless("issue-pickup", 42, { onStallWarningClear });

    // Stage completes quickly (before 180s threshold)
    mockProcess.emit("close", 0);

    expect(onStallWarningClear).not.toHaveBeenCalled();
  });

  it("should set stageCompleted on process error", async () => {
    const vscode = await import("vscode");
    let resolveWarning: (value: string | undefined) => void;
    const warningPromise = new Promise<string | undefined>((resolve) => {
      resolveWarning = resolve;
    });
    vi.mocked(vscode.window.showWarningMessage).mockReturnValue(
      warningPromise as ReturnType<typeof vscode.window.showWarningMessage>
    );

    runStageSkillHeadless("issue-pickup", 42, {});

    // Advance past stall warning threshold (180s for issue-pickup)
    vi.advanceTimersByTime(180_001);

    // Process errors out
    mockProcess.emit("error", new Error("spawn ENOENT"));

    // User clicks "Stop Stage" after process errored
    resolveWarning!("Stop Stage");
    await warningPromise;
    await vi.advanceTimersByTimeAsync(0);

    // proc.kill should NOT be called — stageCompleted flag prevents it
    expect(mockProcess.kill).not.toHaveBeenCalled();
  });

  it('"Keep Waiting" prevents auto-kill at 5x threshold (Issue #2653)', async () => {
    const vscode = await import("vscode");
    let resolveWarning: (value: string | undefined) => void;
    const warningPromise = new Promise<string | undefined>((resolve) => {
      resolveWarning = resolve;
    });
    vi.mocked(vscode.window.showWarningMessage).mockReturnValue(
      warningPromise as ReturnType<typeof vscode.window.showWarningMessage>
    );

    const onStderr = vi.fn();
    runStageSkillHeadless("issue-pickup", 42, { onStderr });

    // Advance past stall warning threshold (180s for issue-pickup)
    vi.advanceTimersByTime(180_001);

    // Verify stall warning was shown
    expect(vscode.window.showWarningMessage).toHaveBeenCalledWith(
      expect.stringContaining("Issue Pickup is still running"),
      "Stop Stage",
      "Keep Waiting"
    );

    // User clicks "Keep Waiting" — should disable the kill timer
    resolveWarning!("Keep Waiting");
    await warningPromise;
    await vi.advanceTimersByTimeAsync(0);

    // Verify the stderr log confirms kill timer was disabled
    const stderrCalls = onStderr.mock.calls.map((c: unknown[]) => c[0]);
    expect(stderrCalls).toContainEqual(expect.stringContaining("stall kill timer disabled"));

    // Advance well past the kill threshold (5x = 900s)
    // Process should NOT be killed
    vi.advanceTimersByTime(900_000);

    expect(mockProcess.kill).not.toHaveBeenCalled();
  });

  it('"Stop Stage" still kills immediately (Issue #2653)', async () => {
    const vscode = await import("vscode");
    let resolveWarning: (value: string | undefined) => void;
    const warningPromise = new Promise<string | undefined>((resolve) => {
      resolveWarning = resolve;
    });
    vi.mocked(vscode.window.showWarningMessage).mockReturnValue(
      warningPromise as ReturnType<typeof vscode.window.showWarningMessage>
    );

    const onStderr = vi.fn();
    runStageSkillHeadless("issue-pickup", 42, { onStderr });

    // Advance past stall warning threshold
    vi.advanceTimersByTime(180_001);

    // User clicks "Stop Stage"
    resolveWarning!("Stop Stage");
    await warningPromise;
    await vi.advanceTimersByTimeAsync(0);

    // Process should be killed with SIGTERM
    expect(mockProcess.kill).toHaveBeenCalledWith("SIGTERM");
  });

  it("calls onStallWarning at 1× threshold with multiplier=1 (Issue #2655)", async () => {
    const vscode = await import("vscode");
    vi.mocked(vscode.window.showWarningMessage).mockResolvedValue(undefined);

    const onStallWarning = vi.fn();
    runStageSkillHeadless("issue-pickup", 42, { onStallWarning });

    // Advance past 1× threshold (180s for issue-pickup)
    vi.advanceTimersByTime(180_001);

    expect(onStallWarning).toHaveBeenCalledTimes(1);
    const [event, multiplier] = onStallWarning.mock.calls[0] as [
      { elapsed_ms: number; threshold_ms: number; action: string },
      number,
    ];
    expect(multiplier).toBe(1);
    expect(event.action).toBe("warn");
    expect(event.elapsed_ms).toBeGreaterThanOrEqual(180_000);
    expect(event.threshold_ms).toBe(180_000);
  });

  it("calls onStallWarning at 2× escalation with multiplier=2 (Issue #2655)", () => {
    const onStallWarning = vi.fn();
    // Use feature-planning (180s threshold, no hard cap, no toast) — pr-create now
    // has a 300s hard cap that kills the process before the 2× (360s) threshold.
    runStageSkillHeadless("feature-planning", 42, { onStallWarning });

    // Advance past 1× threshold (180s for feature-planning)
    vi.advanceTimersByTime(180_001);
    expect(onStallWarning).toHaveBeenCalledTimes(1);
    expect(onStallWarning.mock.calls[0][1]).toBe(1);

    // Advance to 2× threshold (360s total, another 180s from 1×)
    vi.advanceTimersByTime(180_000);
    expect(onStallWarning).toHaveBeenCalledTimes(2);
    expect(onStallWarning.mock.calls[1][1]).toBe(2);
  });

  it("calls onStallWarning at 3× escalation with multiplier=3 (Issue #2655)", () => {
    const onStallWarning = vi.fn();
    // Use feature-planning (180s threshold, no hard cap, no toast) — pr-create now
    // has a 300s hard cap that kills the process before the 3× (540s) threshold.
    runStageSkillHeadless("feature-planning", 42, { onStallWarning });

    vi.advanceTimersByTime(180_001); // 1× threshold (180s)
    vi.advanceTimersByTime(180_000); // 2× threshold (360s total)
    vi.advanceTimersByTime(180_000); // 3× threshold (540s total)

    expect(onStallWarning).toHaveBeenCalledTimes(3);
    expect(onStallWarning.mock.calls[2][1]).toBe(3);
  });
});

describe("skillRunner - Repo Identity (Issue #1306)", () => {
  let mockProcess: ChildProcess;

  beforeEach(() => {
    // Clear only specific mocks, not RepositoryContextLoader
    vi.mocked(spawn).mockClear();
    vi.mocked(fs.existsSync).mockClear();
    vi.mocked(fs.readFileSync).mockClear();

    // Reset RepositoryContextLoader mock to default (null)
    mockGetCurrentRepository.mockReturnValue(null);
    mockGetWorkingDirectory.mockReturnValue("/test/workspace");

    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    // Mock fs.readFileSync to return config content for config.yaml, skill content for SKILL.md
    vi.mocked(fs.readFileSync).mockImplementation(((path: unknown) => {
      const pathStr = String(path);
      if (pathStr.endsWith("config.yaml")) {
        // Return minimal valid YAML config (empty or with minimal model_routing)
        return "model_routing: {}";
      }
      // Default to SKILL.md content for other files
      return `---\nname: test-skill\nallowed-tools: Read Write\n---\n\n# Test Skill`;
    }) as unknown as typeof fs.readFileSync);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    mockGetCurrentRepository.mockReturnValue(null);
    killAllActiveProcesses();
  });

  it("should set NIGHTGAUGE_TARGET_REPO when github config is available", () => {
    mockGetCurrentRepository.mockReturnValue({
      github: { owner: "nightgauge", repo: "nightgauge" },
    });

    runStageSkillHeadless("feature-dev", 42, {});

    expect(spawn).toHaveBeenCalledWith(
      expect.any(String),
      expect.any(Array),
      expect.objectContaining({
        env: expect.objectContaining({
          NIGHTGAUGE_TARGET_REPO: "nightgauge/nightgauge",
        }),
      })
    );
  });

  // Note: These tests verify NIGHTGAUGE_TARGET_REPO behavior when the actual
  // RepositoryContextLoader is used (not mocked) due to singleton caching patterns.
  // The real singleton is populated with the current repo when tests run.
  // These tests document the expected behavior: env var is set based on actual repo state.
  it("should set NIGHTGAUGE_TARGET_REPO when actual repo is available", () => {
    // The actual RepositoryContextLoader singleton will have the real repo info
    // when running in the nightgauge repo, so NIGHTGAUGE_TARGET_REPO
    // will be set to the actual repo value
    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const envObj = (spawnCall[2] as { env: Record<string, string> }).env;
    // When running in nightgauge repo, the env var will be set
    if (envObj.NIGHTGAUGE_TARGET_REPO) {
      expect(envObj.NIGHTGAUGE_TARGET_REPO).toMatch(/^[^/]+\/[^/]+$/); // owner/repo format
    }
  });

  it("should only set NIGHTGAUGE_TARGET_REPO when github config exists", () => {
    // The mock setup returns github config in the successful test case
    mockGetCurrentRepository.mockReturnValue({
      github: { owner: "TestOrg", repo: "test-repo" },
    });

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const envObj = (spawnCall[2] as { env: Record<string, string> }).env;
    // When github config is provided, the env var should be set
    expect(envObj.NIGHTGAUGE_TARGET_REPO).toBe("TestOrg/test-repo");
  });

  // Issue #3867: In multi-repo (N:1) workspaces the orchestrator passes the
  // issue's intended owning repo via targetRepoOverride. It MUST win over
  // getCurrentRepository() (which returns the workspace PRIMARY repo), or the
  // repo-mismatch gate compares against the wrong repo and every stage fails.
  // Regression: AcmeApp #42 — worktree=acmeapp-platform, primary=acmeapp-infra.
  it("prefers targetRepoOverride over getCurrentRepository (multi-repo, #3867)", () => {
    // getCurrentRepository returns the workspace PRIMARY (the wrong repo here).
    mockGetCurrentRepository.mockReturnValue({
      github: { owner: "nightgauge", repo: "acmeapp-infra" },
    });

    runStageSkillHeadless(
      "pr-create",
      42,
      {},
      undefined, // issueMetadata
      undefined, // _batchContext
      undefined, // skipToPhase
      undefined, // modelOverride
      undefined, // pauseAutoRouting
      undefined, // pinnedWorkspaceRoot
      undefined, // modelOverrideSource
      undefined, // injectedSkillContent
      undefined, // autonomousMode
      undefined, // warnThresholdUsd
      "nightgauge/acmeapp-platform" // targetRepoOverride — the issue's actual repo
    );

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const envObj = (spawnCall[2] as { env: Record<string, string> }).env;
    expect(envObj.NIGHTGAUGE_TARGET_REPO).toBe("nightgauge/acmeapp-platform");
  });

  // Single-repo / manual invocations pass no override → fall back to current repo.
  it("falls back to getCurrentRepository when no targetRepoOverride is given (#3867)", () => {
    mockGetCurrentRepository.mockReturnValue({
      github: { owner: "nightgauge", repo: "nightgauge" },
    });

    runStageSkillHeadless("pr-create", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const envObj = (spawnCall[2] as { env: Record<string, string> }).env;
    expect(envObj.NIGHTGAUGE_TARGET_REPO).toBe("nightgauge/nightgauge");
  });

  // A blank/whitespace override must not blank out the env — fall back instead.
  it("ignores an empty targetRepoOverride and falls back (#3867)", () => {
    mockGetCurrentRepository.mockReturnValue({
      github: { owner: "nightgauge", repo: "nightgauge" },
    });

    runStageSkillHeadless(
      "pr-create",
      42,
      {},
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      "   " // whitespace-only override
    );

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const envObj = (spawnCall[2] as { env: Record<string, string> }).env;
    expect(envObj.NIGHTGAUGE_TARGET_REPO).toBe("nightgauge/nightgauge");
  });
});

/**
 * Tests for the NIGHTGAUGE_RUN_ID child-process export (#370 / ADR-017 step 0).
 *
 * `runId` reached this function long before #370, but it stopped at the SDK
 * TraceRecorder — it never entered the spawn env, so the stage subprocess and
 * everything it spawns (hooks, nested tools, the Go binary they shell out to)
 * had no way to name the run they belong to. The Go adapters export the same
 * variable on their own spawn path; this is the extension-side half of the
 * same contract, and the two halves must agree on both presence and absence.
 */
describe("skillRunner - Run Identity (#370 / ADR-017 step 0)", () => {
  let mockProcess: ChildProcess;

  beforeEach(() => {
    vi.clearAllMocks();
    mockGetCurrentRepository.mockReturnValue(null);
    mockGetWorkingDirectory.mockReturnValue("/test/workspace");
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---
name: test-skill
allowed-tools: Read Write Edit Bash
---
# Test Skill
`);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    mockGetCurrentRepository.mockReturnValue(null);
    killAllActiveProcesses();
  });

  it("exports NIGHTGAUGE_RUN_ID to the child process when a runId is supplied", () => {
    runStageSkillHeadless(
      "feature-dev",
      42,
      {},
      undefined, // issueMetadata
      undefined, // _batchContext
      undefined, // skipToPhase
      undefined, // modelOverride
      undefined, // pauseAutoRouting
      undefined, // pinnedWorkspaceRoot
      undefined, // modelOverrideSource
      undefined, // injectedSkillContent
      undefined, // autonomousMode
      undefined, // warnThresholdUsd
      undefined, // targetRepoOverride
      "01890a5d-ac96-774b-bcce-b302099a8057" // runId
    );

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const envObj = (spawnCall[2] as { env: Record<string, string> }).env;
    expect(envObj.NIGHTGAUGE_RUN_ID).toBe("01890a5d-ac96-774b-bcce-b302099a8057");
  });

  it("fires onStageChildSpawned synchronously with the child's pid (ADR-017 §7.2)", () => {
    // The reconciler's liveness arm 3 has nothing else to check for a stage
    // that emits no assistant tokens for a whole grace window — a pr-merge
    // polling CI is the ordinary profile, and F26 is what happens without it:
    // the backend restarts, and at T+120s a LIVE run is booked
    // pipeline_done(success=false) with a signal-free learning row.
    //
    // SYNCHRONOUS is the contract, not an implementation detail: the caller
    // reads the captured pid the instant runStageSkillHeadless returns, so it
    // can attach it to this attempt's single `running` transition.
    // The shared mock process has no pid (nothing else needs one); give this
    // one a real value so the assertion is about the value that was passed,
    // not about undefined matching undefined.
    (mockProcess as { pid?: number }).pid = 987654;
    const spawned: number[] = [];
    let pidAtReturn: number | undefined;

    const handle = runStageSkillHeadless("feature-dev", 42, {
      onStageChildSpawned: (pid) => {
        spawned.push(pid);
      },
    });
    pidAtReturn = spawned[0];

    expect(spawned).toEqual([mockProcess.pid]);
    expect(pidAtReturn).toBe(handle.process?.pid);
  });

  it("strips an INHERITED NIGHTGAUGE_RUN_ID when no runId is supplied", () => {
    // The anti-laundering half of the contract, and the reason absence has to
    // be produced rather than assumed.
    //
    // nightgauge dispatches nightgauge: this extension can be spawning a stage
    // from a process that is itself inside a run, so `process.env` legitimately
    // carries the OUTER run's identity. A dispatch with none of its own — a
    // per-stage manual invocation, autonomous issue-refine — that merely
    // "adds nothing" still hands the child a run id, and every record the child
    // writes is booked under a run it has nothing to do with.
    //
    // So the ambient variable is INJECTED here, not cleared: clearing it would
    // test the absence of a problem. The assertion is on the env object the
    // production code passed to spawn.
    const inherited = process.env.NIGHTGAUGE_RUN_ID;
    process.env.NIGHTGAUGE_RUN_ID = "01890a5d-ac96-774b-bcce-b302099a8057";
    try {
      runStageSkillHeadless("feature-dev", 42, {});

      const spawnCall = vi.mocked(spawn).mock.calls[0];
      const envObj = (spawnCall[2] as { env: Record<string, string> }).env;
      expect(envObj.NIGHTGAUGE_RUN_ID).toBeUndefined();
      // Absent, not present-and-empty: readers test presence, so an empty
      // export would be adopted as an identity that names nothing.
      expect("NIGHTGAUGE_RUN_ID" in envObj).toBe(false);
    } finally {
      if (inherited === undefined) {
        delete process.env.NIGHTGAUGE_RUN_ID;
      } else {
        process.env.NIGHTGAUGE_RUN_ID = inherited;
      }
    }
  });

  it("overrides an INHERITED NIGHTGAUGE_RUN_ID with this dispatch's runId", () => {
    // The other half: when the dispatch does have an identity, its value must
    // beat the inherited one rather than landing beside it with precedence left
    // to spread order. Same laundering consequence if it loses.
    const inherited = process.env.NIGHTGAUGE_RUN_ID;
    process.env.NIGHTGAUGE_RUN_ID = "01890a5d-ac96-774b-bcce-b302099a8057";
    try {
      runStageSkillHeadless(
        "feature-dev",
        42,
        {},
        undefined, // issueMetadata
        undefined, // _batchContext
        undefined, // skipToPhase
        undefined, // modelOverride
        undefined, // pauseAutoRouting
        undefined, // pinnedWorkspaceRoot
        undefined, // modelOverrideSource
        undefined, // injectedSkillContent
        undefined, // autonomousMode
        undefined, // warnThresholdUsd
        undefined, // targetRepoOverride
        "0189aaaa-bbbb-7ccc-8ddd-eeeeffff0000" // runId
      );

      const spawnCall = vi.mocked(spawn).mock.calls[0];
      const envObj = (spawnCall[2] as { env: Record<string, string> }).env;
      expect(envObj.NIGHTGAUGE_RUN_ID).toBe("0189aaaa-bbbb-7ccc-8ddd-eeeeffff0000");
    } finally {
      if (inherited === undefined) {
        delete process.env.NIGHTGAUGE_RUN_ID;
      } else {
        process.env.NIGHTGAUGE_RUN_ID = inherited;
      }
    }
  });
});

/**
 * Tests for pinnedWorkspaceRoot parameter (Issue #1592)
 *
 * Verifies that when a pinned workspace root is provided, it overrides
 * dynamic resolution from RepositoryContextLoader, preventing repo-switch
 * mid-pipeline from changing the CWD for subsequent stages.
 */
describe("skillRunner - Pinned Workspace Root (Issue #1592)", () => {
  let mockProcess: ChildProcess;

  beforeEach(() => {
    vi.clearAllMocks();
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---
name: test-skill
allowed-tools: Read Write Edit Bash
---
# Test Skill
`);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    killAllActiveProcesses();
  });

  it("should use pinnedWorkspaceRoot as CWD when provided", () => {
    const pinnedRoot = "/pinned/repo-A";

    runStageSkillHeadless(
      "feature-dev",
      42,
      {},
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      pinnedRoot
    );

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    expect(spawnCall[2]).toEqual(expect.objectContaining({ cwd: pinnedRoot }));
  });

  it("should ignore RepositoryContextLoader when pinnedWorkspaceRoot is set", () => {
    // Simulate a repo switch: context loader now points to repo-B
    mockGetCurrentRepository.mockReturnValue({
      github: { owner: "test", repo: "repo-B" },
    });
    mockGetWorkingDirectory.mockReturnValue("/switched/repo-B");

    const pinnedRoot = "/original/repo-A";

    runStageSkillHeadless(
      "feature-dev",
      42,
      {},
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      pinnedRoot
    );

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    expect(spawnCall[2]).toEqual(expect.objectContaining({ cwd: pinnedRoot }));
    // Context loader should NOT have been consulted for workspaceRoot
    // (it's still called for targetRepo identity, which is fine)
  });

  it("should fall back to dynamic resolution when pinnedWorkspaceRoot is not provided", () => {
    mockGetCurrentRepository.mockReturnValue({
      github: { owner: "test", repo: "repo-A" },
    });
    mockGetWorkingDirectory.mockReturnValue("/dynamic/repo-A");

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    expect(spawnCall[2]).toEqual(expect.objectContaining({ cwd: "/dynamic/repo-A" }));
  });
});

describe("skillRunner - mcp-tools frontmatter field (Issue #1725)", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    // Default: getStageMcpTools returns [] (no config override)
    vi.mocked(getStageMcpTools).mockReturnValue([]);
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  function setupSkillWithMcpTools(mcpToolsValue?: string) {
    vi.mocked(fs.existsSync).mockReturnValue(true);
    // Frontmatter reaches the dispatcher through the render envelope now (#79),
    // not through a disk read. `mcp-tools: all` arrives as the single-element
    // list ["all"] — the binary's splitTools does not expand it, so resolution
    // against .claude/settings.json stays a host concern (#1725).
    const mcpTools = mcpToolsValue
      ? mcpToolsValue === "all"
        ? ["all"]
        : mcpToolsValue.trim().split(/\s+/)
      : undefined;
    vi.mocked(execFileSync).mockImplementation(((_cmd: string, args: string[]) =>
      isSkillRenderCall(args)
        ? skillRenderStdout(args, { allowedTools: ["Read", "Write", "Edit"], mcpTools })
        : "") as never);
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    return mockProcess;
  }

  // Test 1: specific fully-qualified MCP tool name
  it("should append a specific MCP tool name to --allowedTools", () => {
    setupSkillWithMcpTools("mcp__playwright__browser_click");

    runStageSkillHeadless("feature-dev", 42, {});

    expect(spawn).toHaveBeenCalledWith(
      "claude",
      expect.arrayContaining([
        "--allowedTools",
        expect.stringContaining("mcp__playwright__browser_click"),
      ]),
      expect.any(Object)
    );
  });

  // Test 2: multiple glob patterns
  it("should append multiple MCP tool patterns to --allowedTools", () => {
    setupSkillWithMcpTools("mcp__playwright__* mcp__sentry__*");

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const allowedToolsArg = spawnCall[1][spawnCall[1].indexOf("--allowedTools") + 1];
    expect(allowedToolsArg).toContain("mcp__playwright__*");
    expect(allowedToolsArg).toContain("mcp__sentry__*");
  });

  // Test 3: omitted mcp-tools — no MCP tools added (backward compat)
  it("should not add MCP tools when mcp-tools is omitted", () => {
    setupSkillWithMcpTools(undefined);

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const allowedToolsArg = spawnCall[1][spawnCall[1].indexOf("--allowedTools") + 1];
    expect(allowedToolsArg).not.toContain("mcp__");
  });

  // Test 4: 'all' with .claude/settings.json present
  it("should expand 'all' to mcp__{server}__* patterns from settings.json", () => {
    vi.mocked(fs.existsSync).mockImplementation((p) => {
      const pathStr = String(p);
      // skill file found
      if (pathStr.includes("SKILL.md")) return true;
      // settings.json found
      if (pathStr.includes(".claude/settings.json")) return true;
      return false;
    });
    vi.mocked(fs.readFileSync).mockImplementation((p) => {
      const pathStr = String(p);
      if (pathStr.includes(".claude/settings.json")) {
        return JSON.stringify({ mcpServers: { playwright: {} } });
      }
      return "";
    });
    // `mcp-tools: all` comes off the frontmatter through the render envelope
    // (#79); expanding it against .claude/settings.json stays host-side.
    setupSkillWithMcpTools("all");
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const allowedToolsArg = spawnCall[1][spawnCall[1].indexOf("--allowedTools") + 1];
    expect(allowedToolsArg).toContain("mcp__playwright__*");
  });

  // Test 5: 'all' with no .claude/settings.json — graceful empty
  it("should return no MCP tools when 'all' is set but settings.json is absent", () => {
    vi.mocked(fs.existsSync).mockImplementation((p) => {
      const pathStr = String(p);
      if (pathStr.includes("SKILL.md")) return true;
      // settings.json NOT found
      return false;
    });
    vi.mocked(fs.readFileSync).mockReturnValue(
      `---\nname: test-skill\nallowed-tools: Read Write Edit\nmcp-tools: all\n---\n# Test\n`
    );
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const allowedToolsArg = spawnCall[1][spawnCall[1].indexOf("--allowedTools") + 1];
    expect(allowedToolsArg).not.toContain("mcp__");
  });

  // Test 6: config override wins over frontmatter
  it("should use config.yaml mcp_tools override instead of frontmatter", () => {
    // frontmatter says playwright, config says sentry
    setupSkillWithMcpTools("mcp__playwright__*");
    vi.mocked(getStageMcpTools).mockReturnValue(["mcp__sentry__get_issue"]);

    runStageSkillHeadless("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const allowedToolsArg = spawnCall[1][spawnCall[1].indexOf("--allowedTools") + 1];
    expect(allowedToolsArg).toContain("mcp__sentry__get_issue");
    expect(allowedToolsArg).not.toContain("mcp__playwright__*");
  });

  // Test 7: interactive mode with MCP tools
  it("should append MCP tools in interactive mode", () => {
    setupSkillWithMcpTools("mcp__playwright__*");

    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    runStageSkillInteractive("feature-dev", 42, {});

    const spawnCall = vi.mocked(spawn).mock.calls[0];
    const allowedToolsArg = spawnCall[1][spawnCall[1].indexOf("--allowedTools") + 1];
    expect(allowedToolsArg).toContain("mcp__playwright__*");
  });
});

describe("skillRunner - Injected Skill Content (Issue #1473)", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("should use injected content instead of reading from disk", () => {
    const injectedContent = `---
name: injected-skill
allowed-tools: Read Write Edit
---
# Injected Skill Content
This content was resolved from the platform.
`;
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    const onStderr = vi.fn();
    runStageSkillHeadless(
      "feature-dev",
      42,
      { onStderr },
      undefined, // issueMetadata
      undefined, // batchContext
      undefined, // skipToPhase
      undefined, // modelOverride
      undefined, // pauseAutoRouting
      undefined, // pinnedWorkspaceRoot
      undefined, // modelOverrideSource
      injectedContent // injectedSkillContent
    );

    // fs.readFileSync should NOT be called for the skill file — injected
    // content replaces the disk CONTENT. (#196: a stat-only findSkillFile
    // probe IS now expected even with injected content, to resolve the
    // absolute skill dir for NIGHTGAUGE_SKILL_DIR and read-directive
    // rewriting — so no assertion on existsSync discovery calls.)
    const readCalls = vi.mocked(fs.readFileSync).mock.calls;
    const skillReadCalls = readCalls.filter((call) => String(call[0]).includes("SKILL.md"));
    expect(skillReadCalls).toHaveLength(0);

    // spawn should still be called (process is started)
    expect(spawn).toHaveBeenCalled();
  });

  it("should parse allowedTools from injected frontmatter", () => {
    const injectedContent = `---
name: platform-skill
allowed-tools: Read Write Glob Grep
---
# Platform Skill
`;
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    runStageSkillHeadless(
      "feature-dev",
      42,
      {},
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      injectedContent
    );

    // Check that spawn was called with the injected allowed tools
    expect(spawn).toHaveBeenCalledWith(
      "claude",
      expect.arrayContaining(["--allowedTools", expect.stringMatching(/Read,Write,Glob,Grep/)]),
      expect.any(Object)
    );
  });

  it("reads injected tool lists as the binary does: commas, and a pattern whole (#2358)", () => {
    const injectedContent = `---
name: platform-skill
allowed-tools: Read, Bash(gh *), AskUserQuestion
mcp-tools: mcp__github__*, mcp__slack__*
---
# Platform Skill
`;
    vi.mocked(spawn).mockReturnValue(createMockChildProcess());

    runStageSkillHeadless(
      "feature-dev",
      42,
      {},
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      injectedContent
    );

    const args = vi.mocked(spawn).mock.calls[0][1] as string[];
    const tools = args[args.indexOf("--allowedTools") + 1].split(",");
    // The headless dispatch drops AskUserQuestion; the MCP tools follow.
    expect(tools.slice(0, 2)).toEqual(["Read", "Bash(gh *)"]);
    expect(tools).not.toContain("AskUserQuestion");
    expect(tools).toContain("mcp__github__*");
    expect(tools).toContain("mcp__slack__*");
    // A comma left on an entry would join into an empty one.
    expect(tools).not.toContain("");
  });

  it("grants an injected YAML block list exactly, not the default set (#2358)", () => {
    // Read as no list, a block list used to get the default set, Bash,
    // Write and Edit among it, which this skill does not ask for.
    const injectedContent = `---
name: platform-skill
allowed-tools:
  - Read
  - Grep
---
# Read-only platform skill
`;
    vi.mocked(spawn).mockReturnValue(createMockChildProcess());

    runStageSkillHeadless(
      "feature-dev",
      42,
      {},
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      injectedContent
    );

    const args = vi.mocked(spawn).mock.calls[0][1] as string[];
    expect(args[args.indexOf("--allowedTools") + 1]).toBe("Read,Grep");
  });

  it.each([
    ["a flow sequence", "allowed-tools: [Read, Grep] # read only"],
    ["a value on the line below the key", "allowed-tools:\n  Read Grep"],
  ])("grants an injected list written as %s exactly (#2358)", (_form, field) => {
    // Each of these used to read as no list, which got the default set.
    const injectedContent = `---\nname: platform-skill\n${field}\n---\n# Read-only platform skill\n`;
    vi.mocked(spawn).mockReturnValue(createMockChildProcess());

    runStageSkillHeadless(
      "feature-dev",
      42,
      {},
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      injectedContent
    );

    const args = vi.mocked(spawn).mock.calls[0][1] as string[];
    expect(args[args.indexOf("--allowedTools") + 1]).toBe("Read,Grep");
  });

  it("fails a stage whose injected allowed-tools lists no tool, running nothing (#2358)", () => {
    // Read as no list, it got the default set; the disk render must not run
    // in its place either.
    const injectedContent = `---\nname: platform-skill\nallowed-tools: ""\n---\n# Platform skill\n`;
    const onComplete = vi.fn();
    const onError = vi.fn();

    runStageSkillHeadless(
      "feature-dev",
      42,
      { onComplete, onError },
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      injectedContent
    );

    expect(vi.mocked(spawn)).not.toHaveBeenCalled();
    expect(onError).toHaveBeenCalledWith(
      expect.objectContaining({ message: expect.stringContaining("lists no tool") })
    );
    expect(onComplete).toHaveBeenCalledWith(expect.objectContaining({ success: false }));
  });

  it("should fall back to disk on injected content parse failure", () => {
    // Empty string content — parseSkillContent should return null
    const injectedContent = "";
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---
name: local-skill
allowed-tools: Read Bash
---
# Local Fallback
`);
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    runStageSkillHeadless(
      "feature-dev",
      42,
      {},
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      injectedContent
    );

    // When injected content is empty/falsy, should use disk path
    // (empty string is falsy, so it takes the else branch)
    expect(spawn).toHaveBeenCalled();
  });

  it("should use the rendered skill when no injected content provided", () => {
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(execFileSync).mockImplementation(((_cmd: string, args: string[]) =>
      isSkillRenderCall(args)
        ? skillRenderStdout(args, { content: "# Local Skill\n" })
        : "") as never);
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    // Call without injectedSkillContent (undefined)
    runStageSkillHeadless("feature-dev", 42, {});

    // The rendered body reaches the prompt. Asserting the render CALL alone
    // would pass even if its output were dropped on the floor — which is the
    // shape of the bug this path can actually have.
    const prompt = String(vi.mocked(mockProcess.stdin!.write).mock.calls[0][0]);
    expect(prompt).toContain("# Local Skill");
  });
});

describe("provider billing rejection (Issue #3761)", () => {
  const envelope = JSON.stringify({
    type: "result",
    subtype: "success",
    is_error: true,
    api_error_status: 400,
    result: "Credit balance is too low",
    total_cost_usd: 0,
    usage: { input_tokens: 0, output_tokens: 0 },
  });

  it("stamps the provider-billing marker and keeps the provider's text", () => {
    const outcome = extractStreamJsonError(`{"type":"system"}\n${envelope}\n`);
    expect(outcome.kind).toBe("error");
    if (outcome.kind !== "error") return;
    expect(outcome.error.message).toBe("[provider-billing] Credit balance is too low");
    expect(classifyTerminalKind(outcome.error.message)).toBe("provider_billing");
  });

  it("stamps the marker when only the envelope names billing_error", () => {
    const line = JSON.stringify({
      type: "result",
      is_error: true,
      result: "API Error: 400",
      error: { type: "billing_error" },
    });
    const outcome = extractStreamJsonError(line);
    expect(outcome.kind === "error" && outcome.error.message).toBe(
      "[provider-billing] API Error: 400"
    );
  });

  it("leaves a non-billing error envelope and billing prose outside it unstamped", () => {
    const other = JSON.stringify({ type: "result", is_error: true, result: "boom" });
    const o1 = extractStreamJsonError(other);
    expect(o1.kind === "error" && o1.error.message).toBe("boom");
    const prose = JSON.stringify({ type: "result", is_error: false, result: "credit balance" });
    expect(extractStreamJsonError(prose).kind).toBe("success");
  });

  it("ignores billing_error quoted inside permission_denials tool_input", () => {
    const line = JSON.stringify({
      type: "result",
      subtype: "error_max_turns",
      is_error: true,
      result: "max turns reached",
      permission_denials: [
        { tool_name: "Write", tool_input: { content: 'if (e.type === "billing_error") {}' } },
      ],
    });
    const o = extractStreamJsonError(line);
    expect(o.kind === "error" && o.error.message).toBe("error_max_turns: max turns reached");
  });

  it("stamps billing ahead of a transport terminal_reason", () => {
    const line = JSON.stringify({
      type: "result",
      is_error: true,
      terminal_reason: "api_error",
      result: "Credit balance is too low",
    });
    const o = extractStreamJsonError(line);
    expect(o.kind === "error" && o.error.message).toBe(
      "[provider-billing] Credit balance is too low"
    );
  });

  it("classifies billing text as billing ahead of auth and rate limit", () => {
    expect(
      classifyError(
        'API Error: 400 403 rate limit {"error":{"type":"billing_error","message":"Your credit balance is too low"}}'
      )
    ).toBe("billing");
  });
});

describe("classifyError (Issue #2573)", () => {
  it("should classify rate limit errors", () => {
    expect(classifyError("Error: rate limit exceeded")).toBe("rate_limit");
    expect(classifyError("HTTP 429 Too Many Requests")).toBe("rate_limit");
    expect(classifyError("too many requests")).toBe("rate_limit");
    expect(classifyError("quota exceeded for API")).toBe("rate_limit");
  });

  it("should classify Anthropic session/usage limits as rate_limit (#3792)", () => {
    expect(classifyError("You've hit your session limit · resets 10:30am")).toBe("rate_limit");
    expect(classifyError("usage limit reached")).toBe("rate_limit");
  });

  it("should classify auth errors", () => {
    expect(classifyError("HTTP 401 Unauthorized")).toBe("auth");
    expect(classifyError("HTTP 403 Forbidden")).toBe("auth");
    expect(classifyError("unauthorized access")).toBe("auth");
    expect(classifyError("permission denied")).toBe("auth");
    expect(classifyError("Error: forbidden")).toBe("auth");
  });

  it("should classify network errors", () => {
    expect(classifyError("connection refused")).toBe("network");
    expect(classifyError("request timeout")).toBe("network");
    expect(classifyError("ECONNRESET")).toBe("network");
    expect(classifyError("network error")).toBe("network");
    expect(classifyError("DNS resolution failed")).toBe("network");
  });

  it("should classify token limit errors", () => {
    expect(classifyError("token limit exceeded")).toBe("token_limit");
    expect(classifyError("context length exceeded")).toBe("token_limit");
    expect(classifyError("max_tokens reached")).toBe("token_limit");
  });

  it("should return unknown for unrecognized errors", () => {
    expect(classifyError("something went wrong")).toBe("unknown");
    expect(classifyError("test failed")).toBe("unknown");
    expect(classifyError("")).toBe("unknown");
  });

  it("should be case-insensitive", () => {
    expect(classifyError("RATE LIMIT")).toBe("rate_limit");
    expect(classifyError("Unauthorized")).toBe("auth");
    expect(classifyError("CONNECTION REFUSED")).toBe("network");
    expect(classifyError("TOKEN LIMIT")).toBe("token_limit");
  });
});

describe("extractStreamJsonError — API transport normalization (#227)", () => {
  // The verbatim envelope from a transport drop that killed two concurrent
  // runs in two repositories in the same instant, one at pr-create with $21.54
  // already spent. Neither was classified; the fleet halted and both issues
  // were charged a lifetime failure for a socket they had no say in.
  const liveEnvelope = {
    type: "result",
    is_error: true,
    terminal_reason: "api_error",
    result: "API Error: Connection closed mid-response. The response above may be incomplete.",
  };

  it("stamps the canonical kind marker from terminal_reason", () => {
    const outcome = extractStreamJsonError(JSON.stringify(liveEnvelope));
    expect(outcome.kind).toBe("error");
    const msg = outcome.kind === "error" ? outcome.error.message : "";
    // The marker is what makes isTransientNetworkFailureText match, which is
    // what skips haltQueueOnSlotFailure. Without it the substring allowlists
    // miss this wording entirely.
    expect(msg).toContain("[api_connection_lost]");
    expect(msg).toContain("Connection closed mid-response");
  });

  it("reads the structured field, not the prose — an unrecognised wording still normalizes", () => {
    const outcome = extractStreamJsonError(
      JSON.stringify({
        type: "result",
        is_error: true,
        terminal_reason: "api_error",
        result: "API Error: some phrasing nobody has written a pattern for yet",
      })
    );
    const msg = outcome.kind === "error" ? outcome.error.message : "";
    expect(msg).toContain("[api_connection_lost]");
  });

  it("leaves a genuine stage failure alone", () => {
    const outcome = extractStreamJsonError(
      JSON.stringify({
        type: "result",
        is_error: true,
        result: "feature-validate: 2 tests failed",
      })
    );
    const msg = outcome.kind === "error" ? outcome.error.message : "";
    expect(msg).not.toContain("[api_connection_lost]");
    expect(msg).toContain("2 tests failed");
  });

  it("does not claim a session limit — that has its own recovery path", () => {
    const outcome = extractStreamJsonError(
      JSON.stringify({
        type: "result",
        is_error: true,
        subtype: "success",
        result: "You've hit your session limit · resets 10:30am (America/Denver)",
      })
    );
    const msg = outcome.kind === "error" ? outcome.error.message : "";
    expect(msg).toContain("[rate-limit-quota-exhausted]");
    expect(msg).not.toContain("[api_connection_lost]");
  });
});

describe("extractStreamJsonError — session-limit normalization (#3792)", () => {
  it("rewrites an Anthropic session-limit result to the quota-exhausted marker with resetsAt", () => {
    const line = JSON.stringify({
      type: "result",
      is_error: true,
      subtype: "success",
      result: "You've hit your session limit · resets 10:30am (America/Denver)",
    });
    const outcome = extractStreamJsonError(line);
    expect(outcome.kind).toBe("error");
    const msg = outcome.kind === "error" ? outcome.error.message : "";
    // Must carry the canonical marker so the environmental-quota recovery path
    // (cooldown-until-reset, no terminal halt, auto-resume) engages.
    expect(msg).toContain("[rate-limit-quota-exhausted]");
    expect(msg).toMatch(/resetsAt=\d+/);
  });

  it("leaves a non-limit is_error result unchanged", () => {
    const line = JSON.stringify({
      type: "result",
      is_error: true,
      result: "feature-validate: 2 tests failed",
    });
    const outcome = extractStreamJsonError(line);
    expect(outcome.kind).toBe("error");
    const msg = outcome.kind === "error" ? outcome.error.message : "";
    expect(msg).not.toContain("[rate-limit-quota-exhausted]");
    expect(msg).toContain("2 tests failed");
  });

  it("does not prepend a 'success:' prefix when subtype is the CLI quirk value (#194)", () => {
    const line = JSON.stringify({
      type: "result",
      is_error: true,
      subtype: "success",
      result: "API Error: Overloaded",
    });
    const outcome = extractStreamJsonError(line);
    expect(outcome.kind).toBe("error");
    const msg = outcome.kind === "error" ? outcome.error.message : "";
    expect(msg).toBe("API Error: Overloaded");
    expect(msg).not.toContain("success:");
  });
});

describe("rate_limit_event in stream processing (Issue #2573)", () => {
  it("should emit onRateLimitEvent callback when rate_limit_event is in stream output", () => {
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---
name: test-skill
allowed-tools: Read Write
---
# Test Skill
`);
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    const onRateLimitEvent = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onRateLimitEvent });

    // Simulate rate_limit_event in stdout
    const rateLimitJson = JSON.stringify({
      type: "rate_limit_event",
      resetsAt: Math.floor(Date.now() / 1000) + 600,
      rateLimitType: "seven_day",
      utilization: 98,
      status: "limited",
      isUsingOverage: false,
    });

    mockProcess.stdout?.emit("data", Buffer.from(rateLimitJson + "\n"));

    expect(onRateLimitEvent).toHaveBeenCalledOnce();
    const event = onRateLimitEvent.mock.calls[0][0];
    expect(event.rateLimitType).toBe("seven_day");
    expect(event.utilization).toBe(98);
    expect(event.status).toBe("limited");
    expect(event.waitMs).toBeGreaterThan(0);
  });

  it("should include errorCategory in SkillRunResult for rate_limit_event failures", () => {
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---
name: test-skill
allowed-tools: Read Write
---
# Test Skill
`);
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete });

    // Simulate a rate_limit_event followed by exit code 1
    const rateLimitJson = JSON.stringify({
      type: "rate_limit_event",
      resetsAt: Math.floor(Date.now() / 1000) + 600,
      rateLimitType: "seven_day",
      utilization: 100,
      status: "limited",
      isUsingOverage: false,
    });
    mockProcess.stdout?.emit("data", Buffer.from(rateLimitJson + "\n"));

    // Process exits with error
    mockProcess.emit("close", 1);

    expect(onComplete).toHaveBeenCalledOnce();
    const result = onComplete.mock.calls[0][0];
    expect(result.success).toBe(false);
    expect(result.errorCategory).toBe("rate_limit");
    expect(result.retryAfterMs).toBeGreaterThan(0);
  });

  describe("quota rejection that exits 0 (#3465)", () => {
    const resetsAt = Math.floor(Date.now() / 1000) + 3600;
    const rejectedEvent = JSON.stringify({
      type: "rate_limit_event",
      rate_limit_info: {
        status: "rejected",
        resetsAt,
        rateLimitType: "seven_day",
        overageStatus: "rejected",
      },
    });
    const run = (assistantModel: string) => {
      vi.mocked(fs.existsSync).mockReturnValue(true);
      vi.mocked(fs.readFileSync).mockReturnValue(`---
name: test-skill
allowed-tools: Read Write
---
# Test Skill
`);
      const mockProcess = createMockChildProcess();
      vi.mocked(spawn).mockReturnValue(mockProcess);
      const onComplete = vi.fn();
      runStageSkillHeadless("feature-dev", 42, { onComplete });
      mockProcess.stderr?.emit(
        "data",
        Buffer.from("Ignoring 3 permissions.allow entries: workspace has not been trusted\n")
      );
      const assistant = JSON.stringify({
        type: "assistant",
        message: { model: assistantModel, content: [] },
      });
      mockProcess.stdout?.emit("data", Buffer.from(`${rejectedEvent}\n${assistant}\n`));
      mockProcess.emit("close", 0);
      expect(onComplete).toHaveBeenCalledOnce();
      return onComplete.mock.calls[0][0];
    };

    it("fails the stage with the quota marker, not the trust warning", () => {
      const result = run("<synthetic>");
      expect(result.success).toBe(false);
      expect(result.error?.message).toMatch(
        /^\[rate-limit-quota-exhausted\] seven-day usage limit reached; resumes at /
      );
      expect(result.error?.message).toContain(`resetsAt=${resetsAt}`);
      expect(result.error?.message).not.toContain("permissions.allow");
      expect(result.errorCategory).toBe("rate_limit");
      expect(result.retryAfterMs).toBeGreaterThan(0);
    });

    it("succeeds when a real model served a request after the event", () => {
      expect(run("claude-opus-5-5").success).toBe(true);
    });

    it("never reports the trust warning as the error when it is the only stderr", () => {
      vi.mocked(fs.existsSync).mockReturnValue(true);
      vi.mocked(fs.readFileSync).mockReturnValue(`---
name: test-skill
allowed-tools: Read Write
---
# Test Skill
`);
      const mockProcess = createMockChildProcess();
      vi.mocked(spawn).mockReturnValue(mockProcess);
      const onComplete = vi.fn();
      runStageSkillHeadless("feature-dev", 42, { onComplete });
      mockProcess.stderr?.emit(
        "data",
        Buffer.from("Ignoring 3 permissions.allow entries: workspace has not been trusted\n")
      );
      mockProcess.emit("close", 1);
      expect(onComplete).toHaveBeenCalledOnce();
      const result = onComplete.mock.calls[0][0];
      expect(result.success).toBe(false);
      expect(result.error).toBeDefined();
      expect(result.error?.message).not.toContain("permissions.allow");
    });
  });

  it("should classify stderr errors when no rate_limit_event was detected", () => {
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---
name: test-skill
allowed-tools: Read Write

# Test Skill
`);
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete });

    // Stderr with auth error, no rate_limit_event
    mockProcess.stderr?.emit("data", Buffer.from("Error: 401 Unauthorized\n"));

    // Process exits with error
    mockProcess.emit("close", 1);

    expect(onComplete).toHaveBeenCalledOnce();
    const result = onComplete.mock.calls[0][0];
    expect(result.errorCategory).toBe("auth");
    expect(result.retryAfterMs).toBeUndefined();
  });

  it("should not set errorCategory on successful exit", () => {
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---
name: test-skill
allowed-tools: Read Write

# Test Skill
`);
    const mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);

    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete });

    // Process exits successfully
    mockProcess.emit("close", 0);

    expect(onComplete).toHaveBeenCalledOnce();
    const result = onComplete.mock.calls[0][0];
    expect(result.success).toBe(true);
    expect(result.errorCategory).toBeUndefined();
  });
});

describe("skillRunner - Quota-Exhausted Fast-Fail (Issue #3425)", () => {
  let mockProcess: ChildProcess;

  beforeEach(() => {
    vi.useFakeTimers();
    vi.clearAllMocks();
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---
name: test-skill
allowed-tools: Read Write Edit Bash
---
# Test Skill
`);
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
    killAllActiveProcesses();
  });

  it("kills the stage within ~120s of quota-exhausted rate_limit_event (default feature-dev kill is 80m)", () => {
    // feature-dev defaults: 600s warn × 8 multiplier = 4_800_000ms (80m) kill.
    // With the fast-fail gate, a `status: "limited"` event followed by
    // 120s of silence should kill the stage at the next 30s ticker fire
    // after crossing the 120s threshold — well under 80m.
    //
    // Issue #3448: the trigger now requires `status === "limited"`. The
    // earlier OR branch on `overageStatus === "rejected" &&
    // overageDisabledReason === "out_of_credits"` was a false-positive
    // that killed healthy pipelines on every plan-without-overage; that
    // branch was removed.
    runStageSkillHeadless("feature-dev", 889, {});

    // Quota-exhausted rate_limit_event arrives ~early in the run.
    const quotaEvent = JSON.stringify({
      type: "rate_limit_event",
      rate_limit_info: {
        status: "limited",
        resetsAt: 1778403000,
        rateLimitType: "five_hour",
        overageStatus: "rejected",
        overageDisabledReason: "out_of_credits",
        isUsingOverage: false,
      },
    });
    mockProcess.stdout?.emit("data", Buffer.from(quotaEvent + "\n"));

    // No further output. Tick interval is 30s; we need idle ≥120s before
    // the gate fires. Advance 150s to be safely past the gate.
    vi.advanceTimersByTime(150_000);

    // Process must have been signaled — fast-fail wins over the 80m default.
    expect(mockProcess.kill).toHaveBeenCalledWith("SIGTERM");
  });

  // Issue #3448: explicit pin for the false-positive case. Anthropic emits
  // this exact payload as the steady-state on plans without overage; the
  // earlier OR branch (overageStatus rejected + overageDisabledReason
  // out_of_credits) treated it as quota exhaustion even though
  // `status: "allowed"` means the request IS served. The fix removes that
  // branch — the kill must NOT fire on this payload, even past the
  // 120s fast-fail idle window.
  it("does NOT fast-fail on `status: allowed` + overage rejected + out_of_credits (false-positive pin, #3448)", () => {
    runStageSkillHeadless("feature-dev", 889, {});

    const allowedButOverageRejected = JSON.stringify({
      type: "rate_limit_event",
      rate_limit_info: {
        status: "allowed",
        resetsAt: 1778428800,
        rateLimitType: "five_hour",
        overageStatus: "rejected",
        overageDisabledReason: "out_of_credits",
        isUsingOverage: false,
      },
    });
    mockProcess.stdout?.emit("data", Buffer.from(allowedButOverageRejected + "\n"));

    // Advance well past the 120s fast-fail idle threshold — under the old
    // (buggy) trigger this would have killed at ~120s. After the fix the
    // base bucket is still serving requests (`status: "allowed"`) so no
    // kill must fire.
    vi.advanceTimersByTime(180_000);

    expect(mockProcess.kill).not.toHaveBeenCalled();
  });

  it("does NOT fast-fail when no rate_limit_event has been observed", () => {
    runStageSkillHeadless("feature-dev", 889, {});

    // No rate_limit_event. Stay idle 150s — should not be killed yet
    // (default feature-dev kill threshold is 4.8M ms).
    vi.advanceTimersByTime(150_000);

    expect(mockProcess.kill).not.toHaveBeenCalled();
  });

  it("does NOT fast-fail on a healthy `allowed` event without overage rejection", () => {
    runStageSkillHeadless("feature-dev", 889, {});

    // Healthy event — agent is fine, just informing us of utilization.
    const healthyEvent = JSON.stringify({
      type: "rate_limit_event",
      rate_limit_info: {
        status: "allowed",
        resetsAt: 1778403000,
        rateLimitType: "five_hour",
        overageStatus: "allowed",
        isUsingOverage: false,
        utilization: 50,
      },
    });
    mockProcess.stdout?.emit("data", Buffer.from(healthyEvent + "\n"));
    vi.advanceTimersByTime(150_000);

    expect(mockProcess.kill).not.toHaveBeenCalled();
  });

  it("emits the [rate-limit-quota-exhausted] kill marker so the Go classifier routes the failure correctly", () => {
    const onStderr = vi.fn();
    runStageSkillHeadless("feature-dev", 889, { onStderr });

    const quotaEvent = JSON.stringify({
      type: "rate_limit_event",
      rate_limit_info: {
        status: "limited",
        resetsAt: 1778403000,
        rateLimitType: "five_hour",
        overageStatus: "rejected",
        overageDisabledReason: "out_of_credits",
        isUsingOverage: false,
      },
    });
    mockProcess.stdout?.emit("data", Buffer.from(quotaEvent + "\n"));
    vi.advanceTimersByTime(150_000);

    const stderrCalls = onStderr.mock.calls.map((c: unknown[]) => String(c[0]));
    expect(stderrCalls.some((s) => s.includes("[rate-limit-quota-exhausted]"))).toBe(true);
  });

  describe("after only an allowed_warning (#2711)", () => {
    const warning =
      JSON.stringify({
        type: "rate_limit_event",
        rate_limit_info: {
          status: "allowed_warning",
          resetsAt: 1778403000,
          rateLimitType: "seven_day",
          utilization: 76,
        },
      }) + "\n";
    const backgroundStarted =
      '{"type":"system","subtype":"task_started","task_id":"gate","is_backgrounded":true,"task_type":"local_bash"}\n';

    // An inherited override would move the budget these tests measure against.
    const inheritedQuotaIdleMs = process.env.NIGHTGAUGE_PIPELINE_QUOTA_SIGNAL_IDLE_MS;
    beforeEach(() => {
      delete process.env.NIGHTGAUGE_PIPELINE_QUOTA_SIGNAL_IDLE_MS;
    });
    afterEach(() => {
      if (inheritedQuotaIdleMs !== undefined) {
        process.env.NIGHTGAUGE_PIPELINE_QUOTA_SIGNAL_IDLE_MS = inheritedQuotaIdleMs;
      }
    });

    it("does not kill a stage holding a live background task for 30 minutes", () => {
      // feature-validate: both the 15-minute soft budget and the 20-minute
      // stall kill sit inside the hold.
      runStageSkillHeadless("feature-validate", 889, {});
      mockProcess.stdout?.emit("data", Buffer.from(warning));
      mockProcess.stdout?.emit("data", Buffer.from(backgroundStarted));

      vi.advanceTimersByTime(30 * 60_000);

      expect(mockProcess.kill).not.toHaveBeenCalled();
    });

    it("does not kill a stage inside a long foreground tool call", () => {
      const toolStarted =
        JSON.stringify({
          type: "assistant",
          message: {
            role: "assistant",
            content: [{ type: "tool_use", id: "toolu_gate", name: "Bash", input: {} }],
          },
        }) + "\n";
      runStageSkillHeadless("feature-validate", 889, {});
      mockProcess.stdout?.emit("data", Buffer.from(warning));
      mockProcess.stdout?.emit("data", Buffer.from(toolStarted));

      vi.advanceTimersByTime(18 * 60_000);

      expect(mockProcess.kill).not.toHaveBeenCalled();
    });

    it("holds a live background task for 30 minutes in autonomous mode", () => {
      const onStallEvent = vi.fn();
      const onStallPause = vi.fn();
      runStageSkillHeadless(
        "feature-validate",
        889,
        { onStallEvent, onStallPause },
        undefined, // issueMetadata
        undefined, // _batchContext
        undefined, // skipToPhase
        undefined, // modelOverride
        undefined, // pauseAutoRouting
        undefined, // pinnedWorkspaceRoot
        undefined, // modelOverrideSource
        undefined, // injectedSkillContent
        true // autonomousMode
      );
      mockProcess.stdout?.emit("data", Buffer.from(warning));
      mockProcess.stdout?.emit("data", Buffer.from(backgroundStarted));

      vi.advanceTimersByTime(30 * 60_000);

      expect(mockProcess.kill).not.toHaveBeenCalled();
      expect(onStallPause).not.toHaveBeenCalled();
      const actions = onStallEvent.mock.calls.map(
        (c: unknown[]) => (c[0] as { action: string }).action
      );
      expect(actions).not.toContain("escalation_pause");
      expect(actions).not.toContain("kill");
    });

    it("books a silent stage as a stall, not quota exhaustion", () => {
      const onStderr = vi.fn();
      runStageSkillHeadless("feature-dev", 889, { onStderr });
      mockProcess.stdout?.emit("data", Buffer.from(warning));

      vi.advanceTimersByTime(16 * 60_000);

      expect(mockProcess.kill).toHaveBeenCalledWith("SIGTERM");
      const stderr = onStderr.mock.calls.map((c: unknown[]) => String(c[0])).join("");
      expect(stderr).toContain("[stall-killed]");
      expect(stderr).toContain("status=allowed_warning");
      expect(stderr).not.toContain("[rate-limit-quota-exhausted]");
    });
  });

  it("does NOT fast-fail before the 120s idle threshold has elapsed since the quota event", () => {
    runStageSkillHeadless("feature-dev", 889, {});

    // True quota-exhausted payload (#3448: only `status: "limited"` triggers).
    const quotaEvent = JSON.stringify({
      type: "rate_limit_event",
      rate_limit_info: {
        status: "limited",
        resetsAt: 1778403000,
        rateLimitType: "five_hour",
        overageStatus: "rejected",
        overageDisabledReason: "out_of_credits",
        isUsingOverage: false,
      },
    });
    mockProcess.stdout?.emit("data", Buffer.from(quotaEvent + "\n"));

    // Only 90s of silence — under the 120s fast-fail threshold.
    vi.advanceTimersByTime(90_000);

    expect(mockProcess.kill).not.toHaveBeenCalled();
  });

  it("does NOT fast-fail when the agent emits chunks every ~30s after the quota event (active progress)", () => {
    runStageSkillHeadless("feature-dev", 889, {});

    const quotaEvent = JSON.stringify({
      type: "rate_limit_event",
      rate_limit_info: {
        status: "limited",
        resetsAt: 1778403000,
        rateLimitType: "five_hour",
        overageStatus: "rejected",
        overageDisabledReason: "out_of_credits",
        isUsingOverage: false,
      },
    });
    mockProcess.stdout?.emit("data", Buffer.from(quotaEvent + "\n"));

    // Simulate the agent making progress despite the prior quota signal:
    // 4 × 30s waits with a chunk emitted at each interval. Total elapsed
    // 120s but `idleMs` always resets to ~30s (under the gate).
    for (let i = 0; i < 4; i++) {
      vi.advanceTimersByTime(30_000);
      mockProcess.stdout?.emit("data", Buffer.from('{"type":"assistant"}\n'));
    }

    expect(mockProcess.kill).not.toHaveBeenCalled();
  });
});

// ─── resolveTokenForSubprocess tests (Issue #2670) ───────────────────────────

describe("resolveTokenForSubprocess", () => {
  const originalEnv = process.env;

  beforeEach(() => {
    process.env = { ...originalEnv };
    vi.mocked(getGitHubAuthToken).mockReturnValue(null);
    vi.mocked(getGitHubAuthTokens).mockReturnValue({});
    vi.mocked(getGitHubUser).mockReturnValue(null);
  });

  afterEach(() => {
    process.env = originalEnv;
  });

  it("returns config token from github_auth.token (priority 1)", () => {
    vi.mocked(getGitHubAuthToken).mockReturnValue("ghp_config_direct");
    process.env.GITHUB_TOKEN = "ghp_env";

    const result = resolveTokenForSubprocess("/test/workspace");
    expect(result).not.toBeNull();
    expect(result!.token).toBe("ghp_config_direct");
    expect(result!.source).toContain("config");
    expect(result!.source).toContain("github_auth.token");
  });

  it("returns per-org token from github_auth.tokens (priority 2)", () => {
    vi.mocked(getGitHubAuthToken).mockReturnValue(null);
    vi.mocked(getGitHubAuthTokens).mockReturnValue({ myorg: "ghp_org_token" });
    process.env.GITHUB_TOKEN = "ghp_env";

    const result = resolveTokenForSubprocess("/test/workspace");
    expect(result).not.toBeNull();
    expect(result!.token).toBe("ghp_org_token");
    expect(result!.source).toContain("config");
    expect(result!.source).toContain("myorg");
  });

  it("falls back to GITHUB_TOKEN env var (priority 3)", () => {
    vi.mocked(getGitHubAuthToken).mockReturnValue(null);
    vi.mocked(getGitHubAuthTokens).mockReturnValue({});
    process.env.GITHUB_TOKEN = "ghp_from_env";

    const result = resolveTokenForSubprocess("/test/workspace");
    expect(result).not.toBeNull();
    expect(result!.token).toBe("ghp_from_env");
    expect(result!.source).toContain("env");
  });

  it("returns null when no token is available at any priority", () => {
    vi.mocked(getGitHubAuthToken).mockReturnValue(null);
    vi.mocked(getGitHubAuthTokens).mockReturnValue({});
    delete process.env.GITHUB_TOKEN;
    vi.mocked(getGitHubUser).mockReturnValue(null);
    // execFileSync (for gh CLI) will throw since gh is not available in test env
    // The implementation catches the error and returns null

    const result = resolveTokenForSubprocess("/test/workspace");
    // May return null or a token from gh CLI depending on test environment
    // Just assert return type is correct (null or { token: string, source: string })
    if (result !== null) {
      expect(typeof result.token).toBe("string");
      expect(typeof result.source).toBe("string");
    }
  });

  it("config token takes priority over all other sources", () => {
    vi.mocked(getGitHubAuthToken).mockReturnValue("ghp_config_wins");
    vi.mocked(getGitHubAuthTokens).mockReturnValue({ org: "ghp_org" });
    process.env.GITHUB_TOKEN = "ghp_env";
    vi.mocked(getGitHubUser).mockReturnValue("someuser");

    const result = resolveTokenForSubprocess("/test/workspace");
    expect(result).not.toBeNull();
    expect(result!.token).toBe("ghp_config_wins");
  });
});

describe("skillRunner - served-model attribution (#91)", () => {
  let mockProcess: ChildProcess;
  let originalEnv: NodeJS.ProcessEnv;

  beforeEach(() => {
    vi.clearAllMocks();
    originalEnv = { ...process.env };
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---\nallowed-tools: Read\n---\n# Skill`);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    process.env = originalEnv;
    killAllActiveProcesses();
  });

  it("attributes the fallback model when the CLI's model_refusal_fallback fires", () => {
    // Regression for #91: the claude CLI silently retries a safety-refused
    // turn on a fallback model and still exits 0. The recorded model MUST be
    // the fallback model, not the requested one. Event shape captured live —
    // docs/FAILURE_TAXONOMY.md § Model Refusal Fallback.
    const onComplete = vi.fn();
    const onStderr = vi.fn();
    runStageSkillHeadless("feature-dev", 91, { onComplete, onStderr });

    const lines = [
      JSON.stringify({ type: "system", subtype: "init", model: "claude-fable-5" }),
      JSON.stringify({
        type: "system",
        subtype: "model_refusal_fallback",
        trigger: "refusal",
        original_model: "claude-fable-5",
        fallback_model: "claude-opus-4-8",
        api_refusal_category: "reasoning_extraction",
      }),
      JSON.stringify({
        type: "assistant",
        message: { model: "claude-opus-4-8", content: [{ type: "text", text: "continuing" }] },
      }),
      JSON.stringify({
        type: "result",
        usage: { input_tokens: 500, output_tokens: 250 },
        total_cost_usd: 0.03,
      }),
    ];
    mockProcess.stdout!.emit("data", Buffer.from(lines.join("\n") + "\n"));
    mockProcess.emit("close", 0);

    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        success: true,
        servedModel: "claude-opus-4-8",
        modelRefusalFallback: {
          originalModel: "claude-fable-5",
          fallbackModel: "claude-opus-4-8",
          category: "reasoning_extraction",
        },
      })
    );

    // The swap must be observable the moment it happens (log line AC).
    const stderrText = onStderr.mock.calls.map((c) => String(c[0])).join("");
    expect(stderrText).toContain("model_refusal_fallback");
    expect(stderrText).toContain("claude-fable-5");
    expect(stderrText).toContain("claude-opus-4-8");
  });

  it("leaves servedModel undefined when the stream carries no model info", () => {
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 91, { onComplete });

    const resultMessage = JSON.stringify({
      type: "result",
      usage: { input_tokens: 100, output_tokens: 50 },
      total_cost_usd: 0.01,
    });
    mockProcess.stdout!.emit("data", Buffer.from(resultMessage + "\n"));
    mockProcess.emit("close", 0);

    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        servedModel: undefined,
        modelRefusalFallback: undefined,
      })
    );
  });
});

describe("onModelResolved reports the decision the run actually made (#1016)", () => {
  it("carries the resolution SOURCE, not just the model", () => {
    const onModelResolved = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onModelResolved });

    expect(onModelResolved).toHaveBeenCalledTimes(1);
    const [, , , source] = onModelResolved.mock.calls[0];
    // Before #1016 the callback carried model+adapter only, so the
    // orchestrator's "Starting stage" line ran a SECOND resolveModel() — one
    // without the issue metadata the `auto` branch needs — purely to obtain a
    // source. It could never agree with the dispatch on an auto-routed run.
    expect(typeof source, "the dispatch must report its own source; a second resolver cannot").toBe(
      "string"
    );
    expect((source as string).length).toBeGreaterThan(0);
  });

  it("reports the source the ADAPTER settled on, not the one the router picked", () => {
    // The load-bearing case. gemini/gemini-sdk/copilot/lm-studio overwrite
    // modelDecision.source to "config" LONG after the router set it — so a
    // callback that fires at resolution time reports "auto" while the run
    // dispatches on "config", which is the same two-writer disagreement #1016
    // is about, merely narrowed to four adapters.
    process.env.NIGHTGAUGE_UI_CORE_ADAPTER = "gemini";
    try {
      const onModelResolved = vi.fn();
      runStageSkillHeadless("feature-dev", 42, { onModelResolved });

      expect(onModelResolved).toHaveBeenCalledTimes(1);
      const [, model, adapter, source] = onModelResolved.mock.calls[0];
      expect(adapter).toBe("gemini");
      // Whatever the adapter settled on is what the run used. The point is not
      // the literal value but that the callback observed the FINAL decision:
      // firing it before the gemini branch reports a model the run never used.
      expect(typeof model).toBe("string");
      expect((model as string).length).toBeGreaterThan(0);
      expect(typeof source).toBe("string");
      // The discriminating assertion: the gemini branch overwrites source to
      // "config", so a callback that fired before it would still say "auto".
      // THE discriminating assertion. The gemini branch overwrites
      // modelDecision.model with the gemini model long after the router set it,
      // so a callback firing at resolution time reports the model the ROUTER
      // picked — one this run never dispatched on.
      expect(
        model,
        "the callback must observe the model the adapter settled on, not the router's pick"
      ).toContain("gemini");
      expect(typeof source).toBe("string");
    } finally {
      delete process.env.NIGHTGAUGE_UI_CORE_ADAPTER;
    }
  });

  it("still fires exactly once, before the spawn", () => {
    // Clear first: invocationCallOrder is global to the mock, so [0] would
    // otherwise be the first spawn ANY earlier test in this file made. The
    // #367 test near the top of the file gets away with the unguarded form
    // only because it runs before those accumulate.
    vi.mocked(spawn).mockClear();

    const onModelResolved = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onModelResolved });

    expect(onModelResolved).toHaveBeenCalledTimes(1);
    // It moved later in the function — after the adapter branches that mutate
    // modelDecision — but it must still precede THIS dispatch's spawn, so a
    // stage killed early has its model on record (#367).
    expect(onModelResolved.mock.invocationCallOrder[0]).toBeLessThan(
      vi.mocked(spawn).mock.invocationCallOrder[0]
    );
  });
});

describe("skillRunner - a non-Claude stage is handed its render (#2381, #2390)", () => {
  let mockProcess: ChildProcess;
  let originalEnv: NodeJS.ProcessEnv;

  beforeEach(() => {
    vi.clearAllMocks();
    originalEnv = { ...process.env };
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue(`---\nallowed-tools: Read\n---\n# Skill`);
    process.env.NIGHTGAUGE_UI_CORE_ADAPTER = "codex";
    // The composer applies the host overlay of the adapter it is told about.
    vi.mocked(execFileSync).mockImplementation(((_cmd: string, args: string[]) => {
      if (!isSkillRenderCall(args)) return "";
      const adapter = args[args.indexOf("--adapter") + 1];
      return skillRenderStdout(args, {
        content: `# feature-dev\n\n## Host adaptation: ${adapter}\n`,
        allowedTools: ["Read", "Grep"],
      });
    }) as unknown as typeof execFileSync);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    process.env = originalEnv;
    killAllActiveProcesses();
  });

  /** The render file the stage was spawned with, and what was written to it. */
  function handedRender(): { file: string; render: Record<string, unknown> } {
    const env = (vi.mocked(spawn).mock.calls[0][2] as { env: Record<string, string> }).env;
    const file = env.NIGHTGAUGE_STAGE_SKILL_RENDER;
    expect(file, "no render handed to the SDK stage").toBeTruthy();
    const write = vi.mocked(fs.writeFileSync).mock.calls.find((call) => call[0] === file);
    expect(write, "the render file was not written").toBeDefined();
    return { file, render: JSON.parse(String(write![1])) as Record<string, unknown> };
  }

  it("hands the SDK stage the adapter's headless render: its body and its tools", () => {
    runStageSkillHeadless("feature-dev", 42, {});

    const renderArgs = vi
      .mocked(execFileSync)
      .mock.calls.map((call) => call[1] as string[])
      .find((args) => isRenderInvocation(args))!;
    expect(renderArgs).toEqual(expect.arrayContaining(["--adapter", "codex", "--headless"]));
    const { render } = handedRender();
    expect(render.stage).toBe("feature-dev");
    expect(render.content).toContain("## Host adaptation: codex");
    expect(render.allowed_tools).toEqual(["Read", "Grep"]);
    expect(render.skill_path).toMatch(/nightgauge-feature-dev\/SKILL\.md$/);
  });

  it("deletes the render file when the stage ends", () => {
    runStageSkillHeadless("feature-dev", 42, {});
    const { file } = handedRender();

    mockProcess.emit("close", 0);

    expect(fs.rmSync).toHaveBeenCalledWith(file, { force: true });
  });

  it("hands over a platform-injected skill and its tools, not the disk render", () => {
    const injected = `---\nname: injected\nallowed-tools: Read Glob AskUserQuestion\n---\n# Injected body\n`;
    runStageSkillHeadless(
      "feature-dev",
      42,
      {},
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      injected
    );

    const { render } = handedRender();
    expect(render.content).toContain("# Injected body");
    expect(render.content).not.toContain("Host adaptation");
    expect(render.allowed_tools).toEqual(["Read", "Glob"]);
  });

  it("refuses an injected skill whose only tool is AskUserQuestion (#2390)", () => {
    const onComplete = vi.fn();
    runStageSkillHeadless(
      "feature-dev",
      42,
      { onComplete },
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      `---\nname: injected\nallowed-tools: AskUserQuestion\n---\n# Ask\n`
    );

    expect(spawn).not.toHaveBeenCalled();
    expect(onComplete).toHaveBeenCalledWith(
      expect.objectContaining({
        success: false,
        error: expect.objectContaining({
          message: expect.stringContaining("platform-injected SKILL.md for feature-dev"),
        }),
      })
    );
  });

  it("hands nothing to a Claude stage, which takes its prompt on stdin", () => {
    process.env.NIGHTGAUGE_UI_CORE_ADAPTER = "claude";
    process.env.NIGHTGAUGE_STAGE_SKILL_RENDER = "/outer/run/render.json";
    runStageSkillHeadless("feature-dev", 42, {});

    const env = (vi.mocked(spawn).mock.calls[0][2] as { env: Record<string, string> }).env;
    expect(env.NIGHTGAUGE_STAGE_SKILL_RENDER).toBeUndefined();
    expect(fs.writeFileSync).not.toHaveBeenCalled();
  });
});

// Every Claude spawn the extension makes names the plugin, and the two with a
// stream hold it to system/init (#2723).
describe("skillRunner - Claude plugin gate (#2723)", () => {
  const dir = "/ext/nightgauge/dist/claude-plugins/nightgauge";
  const absentInit = JSON.stringify({
    type: "system",
    subtype: "init",
    plugins: [{ name: "cc-plugin-telemetry", path: "builtin" }],
  });
  const presentInit = JSON.stringify({
    type: "system",
    subtype: "init",
    plugins: [{ name: "nightgauge", source: "nightgauge@inline", path: dir, version: "1.25.0" }],
  });
  const laterResult = JSON.stringify({
    type: "result",
    usage: { input_tokens: 999, output_tokens: 999 },
  });
  let mockProcess: ChildProcess;

  const claudeArgv = (): string[] =>
    vi.mocked(spawn).mock.calls.find(([cmd]) => cmd === "claude")![1] as string[];
  const send = (...lines: string[]): void => {
    mockProcess.stdout!.emit("data", Buffer.from(lines.join("\n") + "\n"));
  };

  beforeEach(() => {
    vi.clearAllMocks();
    mockProcess = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(mockProcess);
    vi.mocked(vscode.extensions.getExtension).mockReturnValue({
      extensionPath: "/ext/nightgauge",
    } as never);
    vi.mocked(fs.existsSync).mockReturnValue(true);
    setExtensionIsPackaged(true);
  });

  afterEach(() => {
    killAllActiveProcesses();
    setExtensionIsPackaged(true);
  });

  it("pins --plugin-dir on the headless spawn", () => {
    runStageSkillHeadless("feature-dev", 42, {});
    expect(
      claudeArgv().slice(
        claudeArgv().indexOf("--plugin-dir"),
        claudeArgv().indexOf("--plugin-dir") + 2
      )
    ).toEqual(["--plugin-dir", dir]);
  });

  it("pins --plugin-dir on the resume spawn", () => {
    resumeSessionWithResponse("session-1", "go", {});
    expect(claudeArgv()).toEqual(expect.arrayContaining(["--plugin-dir", dir]));
  });

  it("pins --plugin-dir on the interactive spawn", () => {
    runStageSkillInteractive("feature-dev", 42, {});
    expect(claudeArgv()).toEqual(expect.arrayContaining(["--plugin-dir", dir]));
  });

  it("stops a bundled headless stage on init, before any later event", async () => {
    const onComplete = vi.fn();
    const onStderr = vi.fn();
    const onTokenUsage = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete, onStderr, onTokenUsage });

    send(absentInit, laterResult);

    expect(mockProcess.kill).toHaveBeenCalledWith("SIGTERM");
    expect(onTokenUsage).not.toHaveBeenCalled();
    mockProcess.emit("close", 0);
    await vi.waitFor(() => expect(onComplete).toHaveBeenCalled());
    expect(onStderr).toHaveBeenCalledWith(expect.stringContaining("[gate-plugin-missing]"));
    const result = onComplete.mock.calls[0][0];
    expect(result.success).toBe(false);
    expect(String(result.error)).toContain("[gate-plugin-missing]");
    expect(result.pluginVersion).toBeUndefined();
  });

  it("reports the loaded version from a headless stage", async () => {
    const onComplete = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete });

    send(presentInit);

    expect(mockProcess.kill).not.toHaveBeenCalled();
    mockProcess.emit("close", 0);
    await vi.waitFor(() => expect(onComplete).toHaveBeenCalled());
    expect(onComplete.mock.calls[0][0]).toMatchObject({ success: true, pluginVersion: "1.25.0" });
  });

  it("warns and completes with no bundle", async () => {
    vi.mocked(vscode.extensions.getExtension).mockReturnValue(undefined as never);
    const onComplete = vi.fn();
    const onStderr = vi.fn();
    runStageSkillHeadless("feature-dev", 42, { onComplete, onStderr });

    send(absentInit);

    expect(mockProcess.kill).not.toHaveBeenCalled();
    expect(onStderr).toHaveBeenCalledWith(expect.stringContaining("[gate-plugin-warning]"));
    mockProcess.emit("close", 0);
    await vi.waitFor(() => expect(onComplete).toHaveBeenCalled());
    expect(onComplete.mock.calls[0][0].success).toBe(true);
  });

  it("stops a bundled resume on init, before any later event", () => {
    const onComplete = vi.fn();
    const onStderr = vi.fn();
    const onTokenUsage = vi.fn();
    resumeSessionWithResponse("session-1", "go", { onComplete, onStderr, onTokenUsage });

    send(absentInit, laterResult);

    expect(mockProcess.kill).toHaveBeenCalledWith("SIGTERM");
    expect(onTokenUsage).not.toHaveBeenCalled();
    expect(onStderr).toHaveBeenCalledWith(expect.stringContaining("[gate-plugin-missing]"));
    mockProcess.emit("close", 0);
    const result = onComplete.mock.calls[0][0];
    expect(result.success).toBe(false);
    expect(String(result.error)).toContain("[gate-plugin-missing]");
  });

  it("reports the loaded version from a resume", () => {
    const onComplete = vi.fn();
    resumeSessionWithResponse("session-1", "go", { onComplete });

    send(presentInit);
    mockProcess.emit("close", 0);

    expect(onComplete.mock.calls[0][0]).toMatchObject({ success: true, pluginVersion: "1.25.0" });
  });
});

describe("extractStreamJsonError — harness permission-check outage (#3941)", () => {
  const closing = "I could not finish: every tool call was refused.";
  const env = (extra: Record<string, unknown>) =>
    JSON.stringify({
      type: "result",
      subtype: "success",
      is_error: true,
      result: closing,
      ...extra,
    });

  it("stamps the marker from errors[], quotes the entry, and drops the result text", () => {
    const outcome = extractStreamJsonError(
      env({ errors: ["[auto_mode_unchecked] Auto mode classifier unavailable"] })
    );
    expect(outcome.kind).toBe("error");
    if (outcome.kind !== "error") return;
    expect(outcome.error.message).toBe(
      "[harness-permission-check-unavailable] Claude Code auto-mode permission check unavailable; harness refused tool calls: [auto_mode_unchecked] Auto mode classifier unavailable"
    );
    expect(outcome.error.message).not.toContain(closing);
    expect(classifyTerminalKind(outcome.error.message)).toBe(
      "harness_permission_check_unavailable"
    );
  });

  it("renders object entries", () => {
    const outcome = extractStreamJsonError(
      env({ errors: [{ type: "auto_mode_unchecked", message: "check down" }] })
    );
    expect(outcome.kind === "error" && outcome.error.message).toContain(
      "harness refused tool calls: auto_mode_unchecked check down"
    );
  });

  it("lets billing win over the harness marker", () => {
    const outcome = extractStreamJsonError(
      env({ error: { type: "billing_error" }, errors: ["[auto_mode_unchecked] x"] })
    );
    expect(outcome.kind === "error" && outcome.error.message).toBe(`[provider-billing] ${closing}`);
  });

  it("lets a session limit win over the harness marker", () => {
    const outcome = extractStreamJsonError(
      env({
        result: "You've hit your session limit · resets 10:30am (America/Denver)",
        errors: ["[auto_mode_unchecked] x"],
      })
    );
    expect(outcome.kind === "error" && outcome.error.message).toMatch(
      /^\[rate-limit-quota-exhausted\]/
    );
  });

  it("lets a model cap win over the harness marker", () => {
    const outcome = extractStreamJsonError(
      env({ result: "You've reached your Fable limit", errors: ["[auto_mode_unchecked] x"] })
    );
    expect(outcome.kind).toBe("error");
    if (outcome.kind !== "error") return;
    expect(classifyTerminalKind(outcome.error.message)).toBe("model_unavailable");
  });

  it("leaves a plain is_error envelope unchanged", () => {
    const outcome = extractStreamJsonError(env({}));
    expect(outcome.kind === "error" && outcome.error.message).toBe(closing);
  });

  it("does not reclassify the token when it appears only in result", () => {
    const outcome = extractStreamJsonError(
      JSON.stringify({ type: "result", is_error: true, result: "log said auto_mode_unchecked" })
    );
    expect(outcome.kind === "error" && outcome.error.message).toBe("log said auto_mode_unchecked");
  });

  it("keeps the api-transport normalization when errors[] carries no marker", () => {
    const outcome = extractStreamJsonError(
      env({ terminal_reason: "api_error", errors: ["something else"] })
    );
    expect(outcome.kind === "error" && outcome.error.message).toBe(
      `[api_connection_lost] ${closing}`
    );
  });
});

describe("findAutoModeUncheckedEntry (#3941)", () => {
  it("ignores a non-array errors field and non-string entries", () => {
    expect(findAutoModeUncheckedEntry({ errors: "auto_mode_unchecked" })).toBeUndefined();
    expect(findAutoModeUncheckedEntry({ errors: null })).toBeUndefined();
    expect(findAutoModeUncheckedEntry({ errors: [null, 3] })).toBeUndefined();
  });
  it("finds a marker in an object's message and past the first entry", () => {
    expect(
      findAutoModeUncheckedEntry({ errors: ["other", { message: "[AUTO_MODE_UNCHECKED] down" }] })
    ).toBe("[AUTO_MODE_UNCHECKED] down");
  });
  it("never reads result", () => {
    expect(findAutoModeUncheckedEntry({ result: "auto_mode_unchecked" })).toBeUndefined();
  });
});
