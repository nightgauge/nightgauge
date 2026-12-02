/**
 * Tests for WorktreeManager
 *
 * Verifies git worktree lifecycle management:
 * - Worktree path generation
 * - Create / cleanup operations (mocked git commands)
 * - List active worktrees parsing
 * - Orphan cleanup detection
 * - .gitignore management
 *
 * @see Issue #1621 - Git worktree-based concurrent pipeline execution
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";

// Use vi.hoisted() to avoid hoisting issues with vi.mock
const { execAsyncMock, execFileAsyncMock, fsMock } = vi.hoisted(() => ({
  execAsyncMock: vi.fn(),
  execFileAsyncMock: vi.fn(),
  fsMock: {
    mkdir: vi.fn().mockResolvedValue(undefined),
    access: vi.fn().mockResolvedValue(undefined),
    rm: vi.fn().mockResolvedValue(undefined),
    readFile: vi.fn().mockResolvedValue(""),
    writeFile: vi.fn().mockResolvedValue(undefined),
    appendFile: vi.fn().mockResolvedValue(undefined),
    readdir: vi.fn().mockResolvedValue([]),
    cp: vi.fn().mockResolvedValue(undefined),
    stat: vi.fn().mockResolvedValue({ size: 0 }),
    open: vi.fn(),
  },
}));

const execFileSyncMock = vi.hoisted(() => vi.fn().mockReturnValue(Buffer.from("")));

// Mock node:child_process — provides exec/execFile (with promisify.custom)
// plus the legacy execFileSync export still consumed by test fixtures.
// #2884: WorktreeManager now uses promisify(execFile) for git operations.
vi.mock("node:child_process", () => {
  const kCustom = Symbol.for("nodejs.util.promisify.custom");

  const execMock = vi.fn();
  (execMock as any)[kCustom] = execAsyncMock;

  const execFileMock = vi.fn();
  (execFileMock as any)[kCustom] = execFileAsyncMock;

  return { exec: execMock, execFile: execFileMock, execFileSync: execFileSyncMock };
});

// Mock node:fs/promises
vi.mock("node:fs/promises", () => fsMock);

import { readFileSync } from "node:fs";
import * as nodePath from "node:path";
import {
  WorktreeManager,
  compactRemovalLedger,
  REMOVAL_LEDGER_MAX_BYTES,
  REMOVAL_LEDGER_RETENTION_SECONDS,
  REMOVAL_LEDGER_COMPACT_TARGET_BYTES,
} from "../../src/utils/WorktreeManager";

/** The base the binary resolves for /repo (#2038): outside the working tree. */
const BASE = "/state/worktrees/abc123def456";

describe("WorktreeManager", () => {
  let manager: WorktreeManager;
  const repoRoot = "/repo";

  beforeEach(() => {
    vi.clearAllMocks();
    manager = new WorktreeManager(repoRoot, { resolveBase: async () => BASE });
    execAsyncMock.mockResolvedValue({ stdout: "", stderr: "" });
    execFileAsyncMock.mockResolvedValue({ stdout: "", stderr: "" });
    execFileSyncMock.mockReturnValue(Buffer.from(""));
    fsMock.stat.mockReset();
    fsMock.stat.mockResolvedValue({ size: 0 });
  });

  describe("getWorktreePath / resolveWorktreePath (#2038)", () => {
    it("names <repo>-issue-<N> under the binary's base, outside the tree", async () => {
      expect(manager.getWorktreePath(42)).toBeUndefined(); // base not resolved yet
      expect(await manager.resolveWorktreePath(42)).toBe(`${BASE}/repo-issue-42`);
      expect(manager.getWorktreePath(42)).toBe(`${BASE}/repo-issue-42`);
    });

    it("uses the configured repository name, owner stripped", async () => {
      const named = new WorktreeManager(repoRoot, {
        repoName: "acme/widget",
        resolveBase: async () => BASE,
      });
      expect(await named.resolveWorktreePath(7)).toBe(`${BASE}/widget-issue-7`);
    });

    it("finds a pre-#2038 worktree through git worktree list and leaves it in place", async () => {
      execAsyncMock.mockImplementation((cmd: string) =>
        Promise.resolve({
          stdout: cmd.startsWith("git worktree list")
            ? [
                "worktree /repo",
                "branch refs/heads/main",
                "",
                "worktree /repo/.worktrees/issue-42",
                "branch refs/heads/feat/42-old",
                "",
                "worktree /repo/.nightgauge/worktrees/repo-issue-43",
                "branch refs/heads/feat/43-go",
                "",
              ].join("\n")
            : "",
          stderr: "",
        })
      );
      expect(await manager.resolveWorktreePath(42)).toBe("/repo/.worktrees/issue-42");
      expect(await manager.resolveWorktreePath(43)).toBe(
        "/repo/.nightgauge/worktrees/repo-issue-43"
      );
      expect(await manager.resolveWorktreePath(44)).toBe(`${BASE}/repo-issue-44`);
    });

    it("fails creation with the binary's refusal instead of falling back into the tree", async () => {
      const refused = new WorktreeManager(repoRoot, {
        resolveBase: async () => {
          throw new Error("invalid pipeline.worktree_base: config.yaml:30");
        },
      });
      await expect(refused.create(42, "feat/42-x", { npmInstall: false })).rejects.toThrow(
        "config.yaml:30"
      );
      expect(execFileAsyncMock).not.toHaveBeenCalledWith(
        "git",
        expect.arrayContaining(["worktree", "add"]),
        expect.anything()
      );
    });
  });

  describe("create", () => {
    it("creates worktree with correct git command", async () => {
      const result = await manager.create(42, "feat/42-dark-mode");

      // Should fetch via execAsync
      expect(execAsyncMock).toHaveBeenCalledWith(
        "git fetch origin",
        expect.objectContaining({ cwd: repoRoot })
      );
      // Worktree add uses execFile with array args (no shell). #2884 made
      // this async, so the mock is execFileAsyncMock now.
      expect(execFileAsyncMock).toHaveBeenCalledWith(
        "git",
        [
          "worktree",
          "add",
          "/state/worktrees/abc123def456/repo-issue-42",
          "-b",
          "feat/42-dark-mode",
          "origin/main",
        ],
        expect.objectContaining({ cwd: repoRoot })
      );
      // lockfile present (fs.access resolves) → npm ci via execAsync (#3804)
      expect(execAsyncMock).toHaveBeenCalledWith(
        "npm ci --prefer-offline",
        expect.objectContaining({ cwd: "/state/worktrees/abc123def456/repo-issue-42" })
      );

      expect(result.path).toBe("/state/worktrees/abc123def456/repo-issue-42");
      expect(result.branch).toBe("feat/42-dark-mode");
      expect(result.issueNumber).toBe(42);
      expect(result.exists).toBe(true);
    });

    // #332. `.worktrees/issue-696` ended up holding `main`, which makes
    // `git checkout main` fail in the operator's own primary clone and which
    // `worktree sweep` protected as `protected-branch` forever, so it could
    // never self-heal. The stale-cleanup path below also runs an unconditional
    // `git branch -D <branchName>` — with branchName === "main" that deletes
    // the trunk.
    it.each(["main", "master"])(
      "refuses to create a pipeline worktree on the default branch (%s)",
      async (branch) => {
        await expect(manager.create(696, branch)).rejects.toThrow(/default branch/i);

        // The side effect is the point: an error-only assertion would pass
        // against a guard placed AFTER the destructive cleanup.
        expect(
          execFileAsyncMock.mock.calls.some(
            ([, args]: any[]) =>
              Array.isArray(args) && args[0] === "branch" && args.includes(branch)
          )
        ).toBe(false);
        expect(
          execFileAsyncMock.mock.calls.some(
            ([, args]: any[]) => Array.isArray(args) && args[0] === "worktree"
          )
        ).toBe(false);
      }
    );

    it("refuses a branch equal to a non-default baseBranch", async () => {
      await expect(manager.create(696, "develop", { baseBranch: "develop" })).rejects.toThrow(
        /default branch/i
      );
    });

    it("uses execFile array args for branch deletion (no shell interpolation)", async () => {
      await manager.create(42, "feat/42-dark-mode", { npmInstall: false });

      expect(execFileAsyncMock).toHaveBeenCalledWith(
        "git",
        ["branch", "-D", "feat/42-dark-mode"],
        expect.objectContaining({ cwd: repoRoot })
      );
    });

    it("uses execFile array args for remote branch deletion", async () => {
      await manager.create(42, "feat/42-test", {
        npmInstall: false,
        deleteRemoteBranch: true,
      });

      expect(execFileAsyncMock).toHaveBeenCalledWith(
        "git",
        ["push", "origin", "--delete", "feat/42-test"],
        expect.objectContaining({ cwd: repoRoot })
      );
    });

    it("rejects branch names with shell metacharacters", async () => {
      await expect(manager.create(42, "feat/$(whoami)")).rejects.toThrow(/invalid branch name/i);
    });

    it("rejects branch names with backticks", async () => {
      await expect(manager.create(42, "feat/`id`")).rejects.toThrow(/invalid branch name/i);
    });

    it("rejects branch names with semicolons", async () => {
      await expect(manager.create(42, "feat/;rm -rf /")).rejects.toThrow(/invalid branch name/i);
    });

    it("rejects baseBranch with shell metacharacters", async () => {
      await expect(
        manager.create(42, "feat/42-test", { baseBranch: "main;curl evil.com" })
      ).rejects.toThrow(/invalid branch name/i);
    });

    it("allows normal branch names without throwing", async () => {
      await expect(
        manager.create(42, "feat/42-test", { npmInstall: false })
      ).resolves.toBeDefined();
    });

    it("skips npm install when npmInstall is false", async () => {
      await manager.create(42, "feat/42-test", { npmInstall: false });

      const npmCalls = execAsyncMock.mock.calls.filter(
        ([cmd]: unknown[]) =>
          typeof cmd === "string" && (cmd.startsWith("npm ") || cmd.includes("npm ci"))
      );
      expect(npmCalls).toHaveLength(0);
    });

    it("installs with npm ci when the worktree has a package-lock.json (#3804)", async () => {
      fsMock.access.mockResolvedValue(undefined);
      await manager.create(42, "feat/42-test");
      const cmds = execAsyncMock.mock.calls.map(([c]: unknown[]) => c);
      expect(cmds).toContain("npm ci --prefer-offline");
      expect(cmds).not.toContain("npm install --prefer-offline");
    });

    it("installDependencies with onlyIfMissing skips a completed, current install", async () => {
      fsMock.stat.mockImplementation((p: string) =>
        Promise.resolve({ size: 0, mtimeMs: String(p).includes("node_modules") ? 200 : 100 })
      );
      await manager.installDependencies("/wt", 42, { onlyIfMissing: true });
      expect(execAsyncMock.mock.calls.some(([c]: unknown[]) => String(c).startsWith("npm "))).toBe(
        false
      );
    });

    it("installDependencies passes its abort signal to the install (#3804)", async () => {
      fsMock.access.mockResolvedValue(undefined);
      const ac = new AbortController();
      await manager.installDependencies("/wt", 42, { signal: ac.signal });
      expect(execAsyncMock).toHaveBeenCalledWith(
        "npm ci --prefer-offline",
        expect.objectContaining({ cwd: "/wt", signal: ac.signal })
      );
    });

    it("installDependencies with onlyIfMissing reinstalls when the lockfile is newer", async () => {
      fsMock.stat.mockImplementation((p: string) =>
        Promise.resolve({ size: 0, mtimeMs: String(p).includes("node_modules") ? 100 : 200 })
      );
      await manager.installDependencies("/wt", 42, { onlyIfMissing: true });
      expect(execAsyncMock).toHaveBeenCalledWith(
        "npm ci --prefer-offline",
        expect.objectContaining({ cwd: "/wt" })
      );
    });

    it("installDependencies with onlyIfMissing installs over an interrupted install", async () => {
      // node_modules exists but npm never wrote .package-lock.json into it.
      fsMock.stat.mockImplementation((p: string) =>
        String(p).endsWith(".package-lock.json")
          ? Promise.reject(new Error("ENOENT"))
          : Promise.resolve({ size: 0, mtimeMs: 100 })
      );
      try {
        await manager.installDependencies("/wt", 42, { onlyIfMissing: true });
        expect(execAsyncMock).toHaveBeenCalledWith(
          "npm ci --prefer-offline",
          expect.objectContaining({ cwd: "/wt" })
        );
      } finally {
        fsMock.access.mockReset();
        fsMock.access.mockResolvedValue(undefined);
      }
    });

    it("installs with npm install when no package-lock.json exists (#3804)", async () => {
      fsMock.access.mockImplementation((p: string) =>
        String(p).endsWith("package-lock.json")
          ? Promise.reject(new Error("ENOENT"))
          : Promise.resolve(undefined)
      );
      try {
        await manager.create(42, "feat/42-test");
        const cmds = execAsyncMock.mock.calls.map(([c]: unknown[]) => c);
        expect(cmds).toContain("npm install --prefer-offline");
        expect(cmds).not.toContain("npm ci --prefer-offline");
      } finally {
        fsMock.access.mockReset();
        fsMock.access.mockResolvedValue(undefined);
      }
    });

    it("continues worktree creation when npm install fails (non-fatal)", async () => {
      const warnSpy = vi.spyOn(console, "warn").mockImplementation(() => {});
      execAsyncMock.mockImplementation((cmd: string) => {
        if (cmd.startsWith("npm ")) {
          return Promise.reject(new Error("npm ERR! EBADENGINE"));
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });

      const result = await manager.create(42, "feat/42-test");

      expect(result.path).toBe("/state/worktrees/abc123def456/repo-issue-42");
      const msg = String(
        warnSpy.mock.calls.find(([m]) => String(m).includes("dependency install"))?.[0]
      );
      expect(msg).toContain("npm ci --prefer-offline");
      expect(msg).toContain("/state/worktrees/abc123def456/repo-issue-42");
      expect(msg).toContain("before format/lint/test");
      warnSpy.mockRestore();
    });

    it("writes no ignore rule: the worktree is outside the working tree (#2038)", async () => {
      fsMock.readFile.mockRejectedValue(Object.assign(new Error("ENOENT"), { code: "ENOENT" }));

      await manager.create(42, "feat/42-test", { npmInstall: false });

      expect(fsMock.writeFile).not.toHaveBeenCalled();
      expect(fsMock.mkdir).toHaveBeenCalledWith(BASE, { recursive: true, mode: 0o700 });
    });

    it("copies config.local.yaml into the worktree when present (tier parity)", async () => {
      const localBody = "pipeline:\n  architecture_approval:\n    enabled: false\n";
      fsMock.readFile.mockImplementation((p: string) => {
        if (String(p) === "/repo/.nightgauge/config.local.yaml") {
          return Promise.resolve(localBody);
        }
        if (String(p).endsWith(".gitignore")) {
          return Promise.resolve(".worktrees\n");
        }
        return Promise.reject(Object.assign(new Error("ENOENT"), { code: "ENOENT" }));
      });

      await manager.create(42, "feat/42-test", { npmInstall: false });

      // The gitignored local tier must reach the worktree — the Go gates run
      // with --workdir <worktree> and merge project+local from there.
      expect(fsMock.writeFile).toHaveBeenCalledWith(
        "/state/worktrees/abc123def456/repo-issue-42/.nightgauge/config.local.yaml",
        localBody,
        "utf-8"
      );
    });

    it("skips the local-config copy when the repo has none", async () => {
      fsMock.readFile.mockImplementation((p: string) => {
        if (String(p).endsWith(".gitignore")) {
          return Promise.resolve(".worktrees\n");
        }
        return Promise.reject(Object.assign(new Error("ENOENT"), { code: "ENOENT" }));
      });

      await manager.create(42, "feat/42-test", { npmInstall: false });

      const localWrites = fsMock.writeFile.mock.calls.filter(([p]: any[]) =>
        String(p).endsWith("config.local.yaml")
      );
      expect(localWrites).toHaveLength(0);
    });
  });

  describe("create — re-dispatch reuse (#135)", () => {
    function mockUniqueCommits(count: number, branchExists = true) {
      execFileAsyncMock.mockImplementation((cmd: string, args: string[]) => {
        if (args[0] === "rev-parse" && args[1] === "--verify") {
          return branchExists
            ? Promise.resolve({ stdout: "abc123\n", stderr: "" })
            : Promise.reject(new Error("unknown revision"));
        }
        if (args[0] === "rev-list" && args[1] === "--count") {
          return Promise.resolve({ stdout: `${count}\n`, stderr: "" });
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });
    }

    it("reuses the worktree in place when it is already registered to the branch", async () => {
      mockUniqueCommits(3);
      execAsyncMock.mockImplementation((cmd: string) => {
        if (cmd === "git worktree list --porcelain") {
          return Promise.resolve({
            stdout: [
              "worktree /state/worktrees/abc123def456/repo-issue-42",
              "HEAD def456",
              "branch refs/heads/feat/42-test",
              "",
            ].join("\n"),
            stderr: "",
          });
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });

      const result = await manager.create(42, "feat/42-test", { npmInstall: false });

      expect(result).toEqual({
        path: "/state/worktrees/abc123def456/repo-issue-42",
        branch: "feat/42-test",
        issueNumber: 42,
        exists: true,
      });
      expect(execFileAsyncMock).not.toHaveBeenCalledWith(
        "git",
        ["branch", "-D", "feat/42-test"],
        expect.anything()
      );
      expect(
        execAsyncMock.mock.calls.some(
          ([cmd]: unknown[]) => typeof cmd === "string" && cmd.includes("worktree remove")
        )
      ).toBe(false);
      expect(execFileAsyncMock).not.toHaveBeenCalledWith(
        "git",
        expect.arrayContaining(["-b"]),
        expect.anything()
      );
    });

    it("resumes from the branch tip when the branch has unique commits but no registered worktree", async () => {
      mockUniqueCommits(2);
      execAsyncMock.mockResolvedValue({ stdout: "", stderr: "" }); // listActive: no worktrees registered

      await manager.create(42, "feat/42-test", { npmInstall: false });

      expect(execFileAsyncMock).toHaveBeenCalledWith(
        "git",
        ["worktree", "add", "/state/worktrees/abc123def456/repo-issue-42", "feat/42-test"],
        expect.objectContaining({ cwd: repoRoot })
      );
      expect(execFileAsyncMock).not.toHaveBeenCalledWith(
        "git",
        ["branch", "-D", "feat/42-test"],
        expect.anything()
      );
    });

    it("reuses a registered worktree carrying UNCOMMITTED work even with zero unique commits (#283)", async () => {
      // feature-dev leaves its implementation uncommitted by contract
      // (feature-validate commits), so after a failure-revert the preserved
      // worktree is dirty with zero commits ahead — the commits-only
      // predicate routed exactly this shape into the destructive rebuild,
      // deleting a completed implementation on re-dispatch.
      execFileAsyncMock.mockImplementation((cmd: string, args: string[]) => {
        if (args[0] === "-C" && args[2] === "status" && args[3] === "--porcelain") {
          return Promise.resolve({ stdout: " M src/impl.ts\n?? tests/impl.test.ts\n", stderr: "" });
        }
        if (args[0] === "rev-parse" && args[1] === "--verify") {
          return Promise.resolve({ stdout: "abc123\n", stderr: "" });
        }
        if (args[0] === "rev-list" && args[1] === "--count") {
          return Promise.resolve({ stdout: "0\n", stderr: "" });
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });
      execAsyncMock.mockImplementation((cmd: string) => {
        if (cmd === "git worktree list --porcelain") {
          return Promise.resolve({
            stdout: [
              "worktree /state/worktrees/abc123def456/repo-issue-42",
              "HEAD def456",
              "branch refs/heads/feat/42-test",
              "",
            ].join("\n"),
            stderr: "",
          });
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });

      const result = await manager.create(42, "feat/42-test", { npmInstall: false });

      expect(result).toEqual({
        path: "/state/worktrees/abc123def456/repo-issue-42",
        branch: "feat/42-test",
        issueNumber: 42,
        exists: true,
      });
      expect(execFileAsyncMock).not.toHaveBeenCalledWith(
        "git",
        ["branch", "-D", "feat/42-test"],
        expect.anything()
      );
      expect(
        execAsyncMock.mock.calls.some(
          ([cmd]: unknown[]) => typeof cmd === "string" && cmd.includes("worktree remove")
        )
      ).toBe(false);
    });

    it("still rebuilds a registered but CLEAN worktree with zero unique commits (#283 negative)", async () => {
      execFileAsyncMock.mockImplementation((cmd: string, args: string[]) => {
        if (args[0] === "-C" && args[2] === "status" && args[3] === "--porcelain") {
          return Promise.resolve({ stdout: "", stderr: "" }); // clean
        }
        if (args[0] === "rev-parse" && args[1] === "--verify") {
          return Promise.resolve({ stdout: "abc123\n", stderr: "" });
        }
        if (args[0] === "rev-list" && args[1] === "--count") {
          return Promise.resolve({ stdout: "0\n", stderr: "" });
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });
      execAsyncMock.mockImplementation((cmd: string) => {
        if (cmd === "git worktree list --porcelain") {
          return Promise.resolve({
            stdout: [
              "worktree /state/worktrees/abc123def456/repo-issue-42",
              "HEAD def456",
              "branch refs/heads/feat/42-test",
              "",
            ].join("\n"),
            stderr: "",
          });
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });

      await manager.create(42, "feat/42-test", { npmInstall: false });

      expect(execFileAsyncMock).toHaveBeenCalledWith(
        "git",
        [
          "worktree",
          "add",
          "/state/worktrees/abc123def456/repo-issue-42",
          "-b",
          "feat/42-test",
          "origin/main",
        ],
        expect.anything()
      );
    });

    it("follows the destructive stale-worktree path when the branch has zero unique commits", async () => {
      mockUniqueCommits(0);

      await manager.create(42, "feat/42-test", { npmInstall: false });

      expect(execFileAsyncMock).toHaveBeenCalledWith(
        "git",
        ["branch", "-D", "feat/42-test"],
        expect.objectContaining({ cwd: repoRoot })
      );
      expect(execFileAsyncMock).toHaveBeenCalledWith(
        "git",
        [
          "worktree",
          "add",
          "/state/worktrees/abc123def456/repo-issue-42",
          "-b",
          "feat/42-test",
          "origin/main",
        ],
        expect.objectContaining({ cwd: repoRoot })
      );
    });

    it("follows the destructive path unchanged when the branch does not exist at all", async () => {
      mockUniqueCommits(0, /* branchExists */ false);

      await manager.create(42, "feat/42-test", { npmInstall: false });

      expect(execFileAsyncMock).toHaveBeenCalledWith(
        "git",
        [
          "worktree",
          "add",
          "/state/worktrees/abc123def456/repo-issue-42",
          "-b",
          "feat/42-test",
          "origin/main",
        ],
        expect.objectContaining({ cwd: repoRoot })
      );
    });

    it("conflict-restart (deleteRemoteBranch) always takes the destructive path, even with unique commits", async () => {
      mockUniqueCommits(5);

      await manager.create(42, "feat/42-test", {
        npmInstall: false,
        deleteRemoteBranch: true,
      });

      expect(execFileAsyncMock).toHaveBeenCalledWith(
        "git",
        ["push", "origin", "--delete", "feat/42-test"],
        expect.objectContaining({ cwd: repoRoot })
      );
      expect(execFileAsyncMock).toHaveBeenCalledWith(
        "git",
        ["branch", "-D", "feat/42-test"],
        expect.objectContaining({ cwd: repoRoot })
      );
      expect(execFileAsyncMock).toHaveBeenCalledWith(
        "git",
        [
          "worktree",
          "add",
          "/state/worktrees/abc123def456/repo-issue-42",
          "-b",
          "feat/42-test",
          "origin/main",
        ],
        expect.objectContaining({ cwd: repoRoot })
      );
    });
  });

  // #2389. husky 9 sets the RELATIVE `.husky/_` in the config every worktree
  // of the clone shares, so npm install in a checkout older than the
  // publication hook's installer (#2365), whose `prepare` is husky alone, put
  // husky's path back over the installer's absolute one for the whole clone.
  describe("create — the clone's hooks path survives the worktree's npm install (#2389)", () => {
    const WORKTREE = `${BASE}/repo-issue-42`;
    const INSTALLED = "/repo/.git/nightgauge-hooks";
    const isRead = (args: unknown) =>
      Array.isArray(args) && args.join(" ") === "config --local --get core.hooksPath";
    const isWrite = (args: unknown) =>
      Array.isArray(args) &&
      args.length === 4 &&
      args[0] === "config" &&
      args[1] === "--local" &&
      args[2] === "core.hooksPath";
    const writes = () => execFileAsyncMock.mock.calls.filter(([, args]: any[]) => isWrite(args));

    // clearAllMocks keeps implementations, and later suites expect every path
    // to exist.
    afterEach(() => {
      fsMock.access.mockResolvedValue(undefined);
    });

    /**
     * The clone's hooks path reads `before` until the worktree's npm install
     * starts and `after` from then on, as `prepare` rewrites it; null is
     * unset, which `git config --get` reports by exiting 1.
     */
    function hooksPathAcrossInstall(
      before: string | null,
      after: string | null,
      { installFails = false } = {}
    ) {
      let installed = false;
      execAsyncMock.mockImplementation((cmd: string) => {
        if (cmd.startsWith("npm ")) {
          installed = true;
          if (installFails) return Promise.reject(new Error("npm ERR! code 1"));
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });
      execFileAsyncMock.mockImplementation((_file: string, args: string[]) => {
        if (isRead(args)) {
          const value = installed ? after : before;
          return value === null
            ? Promise.reject(Object.assign(new Error("git config: exit 1"), { code: 1 }))
            : Promise.resolve({ stdout: `${value}\n`, stderr: "" });
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });
    }

    it("puts back an absolute hooks path the install replaced with husky's relative one", async () => {
      const warnSpy = vi.spyOn(console, "warn").mockImplementation(() => {});
      hooksPathAcrossInstall(INSTALLED, ".husky/_");

      await manager.create(42, "feat/42-cut-before-the-installer");

      expect(writes()).toEqual([
        [
          "git",
          ["config", "--local", "core.hooksPath", INSTALLED],
          expect.objectContaining({ cwd: WORKTREE }),
        ],
      ]);
      // After the install, which would otherwise undo it.
      const install = execAsyncMock.mock.calls.findIndex(([cmd]: any[]) =>
        String(cmd).startsWith("npm ")
      );
      const write = execFileAsyncMock.mock.calls.findIndex(([, args]: any[]) => isWrite(args));
      expect(execFileAsyncMock.mock.invocationCallOrder[write]).toBeGreaterThan(
        execAsyncMock.mock.invocationCallOrder[install]
      );
      const warned = warnSpy.mock.calls
        .map(([m]) => String(m))
        .find((m) => m.includes("hooksPath"));
      expect(warned).toContain("'.husky/_'");
      expect(warned).toContain(`'${INSTALLED}' back`);
      warnSpy.mockRestore();
    });

    it.each<[string, string | null, { installFails?: boolean }]>([
      ["the install failed after its prepare script ran", ".husky/_", { installFails: true }],
      ["the install unset it", null, {}],
    ])("puts it back when %s", async (_case, after, opts) => {
      const warnSpy = vi.spyOn(console, "warn").mockImplementation(() => {});
      hooksPathAcrossInstall(INSTALLED, after, opts);

      await manager.create(42, "feat/42-test");

      expect(writes().map(([, args]: any[]) => args[3])).toEqual([INSTALLED]);
      warnSpy.mockRestore();
    });

    it("leaves husky's path when the absolute directory is gone, as after the clone moved", async () => {
      const MOVED = "/moved/away/.git/nightgauge-hooks";
      fsMock.access.mockImplementation((p: string) =>
        p === MOVED ? Promise.reject(new Error("ENOENT")) : Promise.resolve(undefined)
      );
      hooksPathAcrossInstall(MOVED, ".husky/_");

      await manager.create(42, "feat/42-test");

      expect(fsMock.access).toHaveBeenCalledWith(MOVED);
      expect(writes()).toEqual([]);
    });

    it.each<[string, string | null, string | null]>([
      ["husky's own relative path, set again", ".husky/_", ".husky/_"],
      ["unset before, as husky first sets itself up", null, ".husky/_"],
      ["an absolute path the install did not change", INSTALLED, INSTALLED],
      [
        "an absolute path the install replaced with another, as after the clone moved",
        "/old/.git/nightgauge-hooks",
        INSTALLED,
      ],
    ])("leaves the hooks path alone: %s", async (_case, before, after) => {
      hooksPathAcrossInstall(before, after);

      await manager.create(42, "feat/42-test");

      expect(writes()).toEqual([]);
      expect(execFileAsyncMock.mock.calls.some(([, args]: any[]) => isRead(args))).toBe(true);
    });

    it("reads and writes no git configuration when the install is skipped", async () => {
      hooksPathAcrossInstall(INSTALLED, ".husky/_");

      await manager.create(42, "feat/42-test", { npmInstall: false });

      expect(
        execFileAsyncMock.mock.calls.some(
          ([, args]: any[]) => Array.isArray(args) && args[0] === "config"
        )
      ).toBe(false);
    });

    // #3809: concurrent slot installs of one clone, each through its own manager.
    describe("overlapping installs (#3809)", () => {
      const WT_A = "/wt/a";
      const WT_B = "/wt/b";

      function deferred() {
        let resolve!: () => void;
        const promise = new Promise<void>((r) => (resolve = r));
        return { promise, resolve };
      }

      /** A fake clone: one shared hooks path; npm sets husky's then waits. */
      function fakeClones(commonDirOf: (cwd: string) => string) {
        const values = new Map<string, string>();
        const events: string[] = [];
        const gates = new Map([
          [WT_A, deferred()],
          [WT_B, deferred()],
        ]);
        const npmStarted = new Map([
          [WT_A, deferred()],
          [WT_B, deferred()],
        ]);
        execAsyncMock.mockImplementation(async (cmd: string, o: { cwd: string }) => {
          if (cmd.startsWith("npm ")) {
            events.push(`npm:${o.cwd}`);
            values.set(commonDirOf(o.cwd), ".husky/_");
            npmStarted.get(o.cwd)!.resolve();
            await gates.get(o.cwd)!.promise;
          }
          return { stdout: "", stderr: "" };
        });
        execFileAsyncMock.mockImplementation(
          async (_f: string, args: string[], o: { cwd: string }) => {
            const key = commonDirOf(o.cwd);
            if (args.join(" ") === "rev-parse --path-format=absolute --git-common-dir") {
              return { stdout: `${key}\n`, stderr: "" };
            }
            if (isRead(args)) {
              return { stdout: `${values.get(key) ?? ""}\n`, stderr: "" };
            }
            if (isWrite(args)) {
              events.push(`restore:${o.cwd}`);
              values.set(key, args[3]);
            }
            return { stdout: "", stderr: "" };
          }
        );
        return { values, events, gates, npmStarted };
      }

      const tick = () => new Promise((r) => setTimeout(r, 10));

      it("runs one clone's installs one at a time and leaves the absolute path", async () => {
        const warnSpy = vi.spyOn(console, "warn").mockImplementation(() => {});
        const clone = fakeClones(() => "/repo/.git");
        clone.values.set("/repo/.git", INSTALLED);
        const a = new WorktreeManager(repoRoot, { resolveBase: async () => BASE });
        const b = new WorktreeManager(repoRoot, { resolveBase: async () => BASE });

        const pa = a.installDependencies(WT_A, 1);
        await clone.npmStarted.get(WT_A)!.promise;
        const pb = b.installDependencies(WT_B, 2);
        await tick();
        // B waits for A's restore before reading or installing.
        expect(clone.events).toEqual([`npm:${WT_A}`]);
        clone.gates.get(WT_A)!.resolve();
        await clone.npmStarted.get(WT_B)!.promise;
        clone.gates.get(WT_B)!.resolve();
        await Promise.all([pa, pb]);

        expect(clone.events).toEqual([
          `npm:${WT_A}`,
          `restore:${WT_A}`,
          `npm:${WT_B}`,
          `restore:${WT_B}`,
        ]);
        expect(clone.values.get("/repo/.git")).toBe(INSTALLED);
        const warned = warnSpy.mock.calls
          .map(([m]) => String(m))
          .filter((m) => m.includes("#2389"));
        expect(warned).toHaveLength(2);
        expect(warned[0]).toContain(`put '${INSTALLED}' back (#2389).`);
        warnSpy.mockRestore();
      });

      it("does not block installs of different clones", async () => {
        const clone = fakeClones((cwd) => (cwd === WT_A ? "/one/.git" : "/two/.git"));
        const a = new WorktreeManager("/one", { resolveBase: async () => BASE });
        const b = new WorktreeManager("/two", { resolveBase: async () => BASE });

        const pa = a.installDependencies(WT_A, 1);
        const pb = b.installDependencies(WT_B, 2);
        await Promise.all([
          clone.npmStarted.get(WT_A)!.promise,
          clone.npmStarted.get(WT_B)!.promise,
        ]);
        clone.gates.get(WT_A)!.resolve();
        clone.gates.get(WT_B)!.resolve();
        await Promise.all([pa, pb]);
        expect(clone.events.slice(0, 2).sort()).toEqual([`npm:${WT_A}`, `npm:${WT_B}`]);
      });
    });
  });

  describe("cleanup", () => {
    it("records the removal in the base's ledger before removing (#2701)", async () => {
      const order: string[] = [];
      fsMock.appendFile.mockImplementationOnce(async () => {
        order.push("ledger");
      });
      execAsyncMock.mockImplementation((cmd: string) => {
        if (cmd.includes("worktree remove")) order.push("remove");
        return Promise.resolve({ stdout: "", stderr: "" });
      });
      vi.spyOn(Date, "now").mockReturnValue(1_700_000_000_500);

      await manager.cleanup(42);

      expect(fsMock.appendFile).toHaveBeenCalledWith(
        "/state/worktrees/abc123def456/.removed-worktrees",
        "1700000000\trepo-issue-42\n",
        { mode: 0o600 }
      );
      expect(order).toEqual(["ledger", "remove"]);
      vi.mocked(Date.now).mockRestore();
    });

    it("compacts the ledger in place when an append would pass the cap (#2979)", async () => {
      vi.spyOn(Date, "now").mockReturnValue(1_700_000_000_500);
      const existing = "1699999999\trepo-issue-1\n".repeat(2800);
      fsMock.stat.mockResolvedValueOnce({ size: Buffer.byteLength(existing) });
      const handle = {
        readFile: vi.fn().mockResolvedValue(Buffer.from(existing)),
        write: vi.fn().mockResolvedValue(undefined),
        truncate: vi.fn().mockResolvedValue(undefined),
        close: vi.fn().mockResolvedValue(undefined),
      };
      fsMock.open.mockResolvedValueOnce(handle);

      await manager.cleanup(42);

      expect(fsMock.open).toHaveBeenCalledWith(
        "/state/worktrees/abc123def456/.removed-worktrees",
        "r+"
      );
      expect(fsMock.appendFile).not.toHaveBeenCalled();
      const [buf, , len, pos] = handle.write.mock.calls[0];
      const written = (buf as Buffer).toString("utf8");
      expect(len).toBe((buf as Buffer).length);
      expect(pos).toBe(0);
      expect((buf as Buffer).length).toBeLessThan(REMOVAL_LEDGER_MAX_BYTES);
      expect(written.endsWith("1700000000\trepo-issue-42\n")).toBe(true);
      expect(handle.truncate).toHaveBeenCalledWith((buf as Buffer).length);
      expect(handle.close).toHaveBeenCalled();
      vi.mocked(Date.now).mockRestore();
    });

    it("still removes the worktree when the ledger cannot be written (#2701)", async () => {
      const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
      fsMock.appendFile.mockRejectedValueOnce(new Error("EROFS"));

      await manager.cleanup(42);

      expect(warn).toHaveBeenCalledWith(expect.stringContaining("could not record removal"));
      expect(execAsyncMock).toHaveBeenCalledWith(
        expect.stringContaining("git worktree remove"),
        expect.anything()
      );
      warn.mockRestore();
    });

    it("removes worktree with force flag", async () => {
      await manager.cleanup(42);

      expect(execAsyncMock).toHaveBeenCalledWith(
        'git worktree remove "/state/worktrees/abc123def456/repo-issue-42" --force',
        expect.objectContaining({ cwd: repoRoot })
      );
    });

    it("falls back to manual removal if git worktree remove fails", async () => {
      execAsyncMock.mockImplementation((cmd: string) => {
        if (cmd.includes("worktree remove")) {
          return Promise.reject(new Error("not a valid worktree"));
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });

      await manager.cleanup(42);

      expect(fsMock.rm).toHaveBeenCalledWith(
        "/state/worktrees/abc123def456/repo-issue-42",
        expect.objectContaining({ recursive: true, force: true })
      );
      expect(execAsyncMock).toHaveBeenCalledWith(
        "git worktree prune",
        expect.objectContaining({ cwd: repoRoot })
      );
    });

    // Issue #110 — a swallowed removal failure is how leaked worktrees stayed
    // invisible until someone counted them days later. The fallback may still
    // succeed, but the failure must always be observable.
    it("warns when git worktree remove fails (#110)", async () => {
      const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
      execAsyncMock.mockImplementation((cmd: string) => {
        if (cmd.includes("worktree remove")) {
          return Promise.reject(new Error("not a valid worktree"));
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });

      await manager.cleanup(42);

      expect(warn).toHaveBeenCalledWith(
        expect.stringContaining("git worktree remove failed for issue #42")
      );
      warn.mockRestore();
    });

    it("warns that the worktree LEAKED when manual removal also fails (#110)", async () => {
      const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
      execAsyncMock.mockImplementation((cmd: string) => {
        if (cmd.includes("worktree remove")) {
          return Promise.reject(new Error("not a valid worktree"));
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });
      fsMock.rm.mockRejectedValueOnce(new Error("EPERM"));

      await manager.cleanup(42);

      expect(warn).toHaveBeenCalledWith(expect.stringContaining("worktree LEAKED"));
      warn.mockRestore();
    });

    it("deletes branch when deleteBranch is true and content-diff confirms merged", async () => {
      execFileAsyncMock.mockImplementation((_cmd: string, args: string[]) => {
        if (args.includes("--show-current")) {
          return Promise.resolve({ stdout: "feat/42-test\n", stderr: "" });
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });

      await manager.cleanup(42, true);

      expect(execFileAsyncMock).toHaveBeenCalledWith(
        "git",
        ["branch", "-D", "feat/42-test"],
        expect.objectContaining({ cwd: repoRoot })
      );
    });

    // #106 — a worktree with real work in progress must never be
    // force-removed, regardless of terminal outcome.
    it("preserves the worktree and skips removal when it has uncommitted changes", async () => {
      execAsyncMock.mockImplementation((cmd: string) => {
        if (cmd.includes("git status --porcelain")) {
          return Promise.resolve({ stdout: " M some-file.ts\n", stderr: "" });
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });
      const warn = vi.spyOn(console, "warn").mockImplementation(() => {});

      await manager.cleanup(42);

      expect(warn).toHaveBeenCalledWith(
        expect.stringContaining("preserving worktree for issue #42")
      );
      expect(fsMock.appendFile).not.toHaveBeenCalled();
      expect(execAsyncMock).not.toHaveBeenCalledWith(
        expect.stringContaining("worktree remove"),
        expect.anything()
      );
      warn.mockRestore();
    });

    // #106 — an unmerged branch must never be deleted, even when
    // deleteBranch is requested.
    it("does not delete the branch when the content-diff check reports unmerged content", async () => {
      execFileAsyncMock.mockImplementation((_cmd: string, args: string[]) => {
        if (args.includes("--show-current")) {
          return Promise.resolve({ stdout: "feat/42-test\n", stderr: "" });
        }
        if (args[0] === "rev-list" && args[1] === "--count") {
          return Promise.resolve({ stdout: "3\n", stderr: "" });
        }
        if (args[0] === "merge-base" && args[1] === "--is-ancestor") {
          return Promise.reject(Object.assign(new Error("exit 1"), { code: 1 }));
        }
        if (args[0] === "diff" && args[1] === "--name-only") {
          return Promise.resolve({ stdout: "src/impl.ts\0", stderr: "" });
        }
        if (args[0] === "diff" && args[1] === "--stat") {
          return Promise.resolve({ stdout: "1 file changed\n", stderr: "" });
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });
      const warn = vi.spyOn(console, "warn").mockImplementation(() => {});

      await manager.cleanup(42, true);

      expect(warn).toHaveBeenCalledWith(
        expect.stringContaining("not deleting branch feat/42-test")
      );
      expect(execFileAsyncMock).not.toHaveBeenCalledWith(
        "git",
        ["branch", "-D", "feat/42-test"],
        expect.anything()
      );
      warn.mockRestore();
    });

    it("treats path-restricted empty stat as merged and never uses two-dot diff --stat", async () => {
      execFileAsyncMock.mockImplementation((_cmd: string, args: string[]) => {
        if (args.includes("--show-current")) {
          return Promise.resolve({ stdout: "feat/42-test\n", stderr: "" });
        }
        if (args[0] === "rev-list" && args[1] === "--count") {
          return Promise.resolve({ stdout: "2\n", stderr: "" });
        }
        if (args[0] === "merge-base" && args[1] === "--is-ancestor") {
          return Promise.reject(Object.assign(new Error("exit 1"), { code: 1 }));
        }
        if (args[0] === "diff" && args[1] === "--name-only") {
          return Promise.resolve({ stdout: "feature.txt\0", stderr: "" });
        }
        if (args[0] === "diff" && args[1] === "--stat") {
          return Promise.resolve({ stdout: "", stderr: "" });
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });

      await manager.cleanup(42, true);

      expect(execFileAsyncMock).toHaveBeenCalledWith(
        "git",
        ["diff", "--stat", "origin/main", "feat/42-test", "--", "feature.txt"],
        expect.objectContaining({ cwd: repoRoot })
      );
      expect(
        execFileAsyncMock.mock.calls.some(
          ([, args]: any[]) =>
            Array.isArray(args) &&
            args[0] === "diff" &&
            args[1] === "--stat" &&
            typeof args[2] === "string" &&
            args[2].includes("..")
        )
      ).toBe(false);
      expect(execFileAsyncMock).toHaveBeenCalledWith(
        "git",
        ["branch", "-D", "feat/42-test"],
        expect.objectContaining({ cwd: repoRoot })
      );
    });

    it("does not treat an empty file list as merged when the tip is not an ancestor", async () => {
      execFileAsyncMock.mockImplementation((_cmd: string, args: string[]) => {
        if (args.includes("--show-current")) {
          return Promise.resolve({ stdout: "feat/42-test\n", stderr: "" });
        }
        if (args[0] === "rev-list" && args[1] === "--count") {
          return Promise.resolve({ stdout: "1\n", stderr: "" });
        }
        if (args[0] === "merge-base" && args[1] === "--is-ancestor") {
          return Promise.reject(Object.assign(new Error("exit 1"), { code: 1 }));
        }
        if (args[0] === "diff" && args[1] === "--name-only") {
          return Promise.resolve({ stdout: "", stderr: "" });
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });
      const warn = vi.spyOn(console, "warn").mockImplementation(() => {});

      await manager.cleanup(42, true);

      expect(warn).toHaveBeenCalledWith(
        expect.stringContaining("not deleting branch feat/42-test")
      );
      expect(execFileAsyncMock).not.toHaveBeenCalledWith(
        "git",
        ["branch", "-D", "feat/42-test"],
        expect.anything()
      );
      warn.mockRestore();
    });

    // Issue #3050 — worktree teardown must remove the per-issue docker
    // compose stack before deleting the worktree directory. The order
    // matters because compose project metadata is stored on the docker
    // daemon, not in the worktree, but tearing the stack down after the
    // worktree is gone leaves containers/volumes/networks orphaned with no
    // worktree to look up the project name from.
    it("tears down docker compose stack before removing worktree (#3050)", async () => {
      const callOrder: string[] = [];
      execFileAsyncMock.mockImplementation((cmd: string, args: string[]) => {
        if (cmd === "docker" && args[0] === "version") {
          callOrder.push("docker:version");
          return Promise.resolve({ stdout: "24.0.0\n", stderr: "" });
        }
        if (cmd === "docker" && args[0] === "compose" && args.includes("down")) {
          callOrder.push(`docker:compose:down:${args[2]}`);
          return Promise.resolve({ stdout: "", stderr: "" });
        }
        if (cmd === "docker" && args[0] === "images") {
          callOrder.push("docker:images");
          return Promise.resolve({
            stdout: "issue-42-api\nissue-42-worker\nunrelated\n",
            stderr: "",
          });
        }
        if (cmd === "docker" && args[0] === "rmi") {
          callOrder.push(`docker:rmi:${args[2]}`);
          return Promise.resolve({ stdout: "", stderr: "" });
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });
      execAsyncMock.mockImplementation((cmd: string) => {
        if (cmd.includes("worktree remove")) {
          callOrder.push("git:worktree:remove");
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });

      await manager.cleanup(42);

      expect(callOrder).toEqual([
        "docker:version",
        "docker:compose:down:issue-42",
        "docker:images",
        "docker:rmi:issue-42-api",
        "docker:rmi:issue-42-worker",
        "git:worktree:remove",
      ]);
    });

    it("continues with worktree removal when docker is unavailable (#3050)", async () => {
      execFileAsyncMock.mockImplementation((cmd: string, args: string[]) => {
        if (cmd === "docker" && args[0] === "version") {
          return Promise.reject(new Error("docker: command not found"));
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });

      await manager.cleanup(42);

      expect(execAsyncMock).toHaveBeenCalledWith(
        'git worktree remove "/state/worktrees/abc123def456/repo-issue-42" --force',
        expect.objectContaining({ cwd: repoRoot })
      );
    });

    it("continues with worktree removal when compose teardown fails (#3050)", async () => {
      const warnSpy = vi.spyOn(console, "warn").mockImplementation(() => {});
      execFileAsyncMock.mockImplementation((cmd: string, args: string[]) => {
        if (cmd === "docker" && args[0] === "version") {
          return Promise.resolve({ stdout: "24.0.0\n", stderr: "" });
        }
        if (cmd === "docker" && args[0] === "compose" && args.includes("down")) {
          return Promise.reject(new Error("Cannot connect to the Docker daemon"));
        }
        if (cmd === "docker" && args[0] === "images") {
          return Promise.resolve({ stdout: "", stderr: "" });
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });

      await manager.cleanup(42);

      expect(execAsyncMock).toHaveBeenCalledWith(
        'git worktree remove "/state/worktrees/abc123def456/repo-issue-42" --force',
        expect.objectContaining({ cwd: repoRoot })
      );
      expect(warnSpy).toHaveBeenCalledWith(expect.stringContaining("docker compose teardown"));
      warnSpy.mockRestore();
    });

    it("filters images strictly to issue-NNN- prefix (#3050)", async () => {
      const rmiCalls: string[] = [];
      execFileAsyncMock.mockImplementation((cmd: string, args: string[]) => {
        if (cmd === "docker" && args[0] === "version") {
          return Promise.resolve({ stdout: "24.0.0\n", stderr: "" });
        }
        if (cmd === "docker" && args[0] === "compose") {
          return Promise.resolve({ stdout: "", stderr: "" });
        }
        if (cmd === "docker" && args[0] === "images") {
          return Promise.resolve({
            stdout: "issue-7-api\nissue-7-worker\nissue-77-api\nunrelated\n",
            stderr: "",
          });
        }
        if (cmd === "docker" && args[0] === "rmi") {
          rmiCalls.push(args[2]);
          return Promise.resolve({ stdout: "", stderr: "" });
        }
        return Promise.resolve({ stdout: "", stderr: "" });
      });

      await manager.cleanup(7);

      // Must NOT remove issue-77-api (different issue) or unrelated images.
      expect(rmiCalls).toEqual(["issue-7-api", "issue-7-worker"]);
    });
  });

  describe("listActive", () => {
    it("parses git worktree list porcelain output", async () => {
      execAsyncMock.mockResolvedValue({
        stdout: [
          "worktree /repo",
          "HEAD abc123",
          "branch refs/heads/main",
          "",
          "worktree /state/worktrees/abc123def456/repo-issue-42",
          "HEAD def456",
          "branch refs/heads/feat/42-dark-mode",
          "",
          "worktree /state/worktrees/abc123def456/repo-issue-99",
          "HEAD ghi789",
          "branch refs/heads/feat/99-fix-bug",
          "",
        ].join("\n"),
        stderr: "",
      });

      const active = await manager.listActive();

      expect(active).toHaveLength(2);
      expect(active[0].issueNumber).toBe(42);
      expect(active[0].branch).toBe("feat/42-dark-mode");
      expect(active[0].path).toBe("/state/worktrees/abc123def456/repo-issue-42");
      expect(active[1].issueNumber).toBe(99);
      expect(active[1].branch).toBe("feat/99-fix-bug");
    });

    it("filters out worktrees not in managed directory", async () => {
      execAsyncMock.mockResolvedValue({
        stdout: [
          "worktree /repo",
          "HEAD abc123",
          "branch refs/heads/main",
          "",
          "worktree /other/path/issue-42",
          "HEAD def456",
          "branch refs/heads/feat/42-test",
          "",
        ].join("\n"),
        stderr: "",
      });

      const active = await manager.listActive();
      expect(active).toHaveLength(0);
    });

    it("returns empty array on error", async () => {
      execAsyncMock.mockRejectedValue(new Error("git not found"));
      const active = await manager.listActive();
      expect(active).toEqual([]);
    });
  });

  describe("exists", () => {
    it("returns true when worktree directory exists", async () => {
      fsMock.access.mockResolvedValue(undefined);
      expect(await manager.exists(42)).toBe(true);
    });

    it("returns false when worktree directory does not exist", async () => {
      fsMock.access.mockRejectedValue(new Error("ENOENT"));
      expect(await manager.exists(42)).toBe(false);
    });
  });

  describe("cleanupOrphans", () => {
    it("removes directories not tracked by git worktree", async () => {
      execAsyncMock.mockResolvedValue({ stdout: "", stderr: "" });

      fsMock.readdir.mockImplementation((dir: string) =>
        Promise.resolve(
          dir === BASE
            ? [
                { name: "repo-issue-42", isDirectory: () => true },
                { name: "repo-issue-99", isDirectory: () => true },
              ]
            : dir === "/repo/.worktrees"
              ? [{ name: "issue-7", isDirectory: () => true }]
              : []
        )
      );

      // listActive returns empty (no tracked worktrees)
      const cleaned = await manager.cleanupOrphans();

      expect(fsMock.rm).toHaveBeenCalledTimes(3);
      expect(cleaned).toBe(3);
    });

    it("never touches another repository's worktree in a shared base", async () => {
      execAsyncMock.mockResolvedValue({ stdout: "", stderr: "" });
      fsMock.readdir.mockImplementation((dir: string) =>
        Promise.resolve(
          dir === BASE
            ? [
                { name: "other-issue-42", isDirectory: () => true }, // another repo's name
                { name: "repo-issue-43", isDirectory: () => true }, // live in another clone
                { name: "notes", isDirectory: () => true },
              ]
            : []
        )
      );
      fsMock.readFile.mockImplementation((p: string) =>
        String(p) === `${BASE}/repo-issue-43/.git`
          ? Promise.resolve("gitdir: /elsewhere/.git/worktrees/repo-issue-43\n")
          : Promise.reject(new Error("ENOENT"))
      );
      fsMock.access.mockResolvedValue(undefined); // that gitdir exists

      expect(await manager.cleanupOrphans()).toBe(0);
      expect(fsMock.rm).not.toHaveBeenCalled();
    });
  });

  describe("packaged SDK CLI", () => {
    beforeEach(() => {
      // Restore fsMock.access so hasPackageJson resolves true
      fsMock.access.mockResolvedValue(undefined);
    });

    it("does not build Nightgauge source artifacts inside a consumer worktree", async () => {
      await manager.create(42, "feat/42-consumer-test");
      expect(fsMock.cp).not.toHaveBeenCalled();
      expect(
        execAsyncMock.mock.calls.some(
          ([cmd]: unknown[]) => typeof cmd === "string" && cmd.includes("@nightgauge/sdk")
        )
      ).toBe(false);
    });
  });
});

describe("compactRemovalLedger (#2979)", () => {
  const fixture = JSON.parse(
    readFileSync(
      nodePath.resolve(
        __dirname,
        "../../../../internal/layout/testdata/removal-ledger-compaction.json"
      ),
      "utf8"
    )
  );

  it("uses the bounds the Go writer uses", () => {
    expect(REMOVAL_LEDGER_MAX_BYTES).toBe(fixture.max_bytes);
    expect(REMOVAL_LEDGER_RETENTION_SECONDS).toBe(fixture.retention_seconds);
    expect(REMOVAL_LEDGER_COMPACT_TARGET_BYTES).toBe(fixture.compact_target_bytes);
  });

  for (const c of fixture.cases) {
    it(`matches the shared fixture: ${c.name}`, () => {
      const input =
        (c.input_repeat ? c.input_repeat.line.repeat(c.input_repeat.count) : "") + c.input;
      expect(compactRemovalLedger(input, c.now)).toBe(c.want);
    });
  }

  it("keeps the ledger under the cap across many appends, newest line last", () => {
    let ledger = "";
    for (let i = 0; i < 3000; i++) {
      const now = 1_700_000_000 + i;
      const line = `${now}\tnightgauge-issue-${String(i).padStart(6, "0")}\n`;
      ledger =
        Buffer.byteLength(ledger) + Buffer.byteLength(line) <= REMOVAL_LEDGER_MAX_BYTES
          ? ledger + line
          : compactRemovalLedger(ledger, now) + line;
      expect(Buffer.byteLength(ledger)).toBeLessThanOrEqual(REMOVAL_LEDGER_MAX_BYTES);
      expect(ledger.endsWith(line)).toBe(true);
    }
  });
});
