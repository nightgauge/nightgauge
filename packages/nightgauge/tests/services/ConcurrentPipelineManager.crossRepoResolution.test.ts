/**
 * Cross-repo, per-command worktree resolution tests for ConcurrentPipelineManager.
 *
 * Reproduces the #4117 acceptance criteria: in a multi-root `.code-workspace`
 * with several open repos, each queued item must dispatch into the worktree of
 * the repo IT targets (via `item.repoName` → `resolveWorktreeManager()` →
 * `WorkspaceManager.findRepositoryByGitHub()`), not the single fixed root the
 * manager was constructed with — and an item whose repo isn't open in this
 * workspace must fail gracefully (no crash, no impact on sibling items).
 *
 * This exercises `resolveWorktreeManager()` end-to-end with a REAL cross-repo
 * `workspaceManager` (existing perRepoCap tests pass `repoName` but never wire
 * a `workspaceManager`, so they never exercise this path; existing
 * notifierReconcile/haltSkipResolved tests wire one but always resolve to the
 * SAME path as the default root, so the "different repo → new WorktreeManager"
 * branch was previously untested).
 *
 * @see Issue #2245 - Cross-repo pipeline worktree creation (resolveWorktreeManager)
 * @see Issue #4117 - Agent runner gated on a single nightgaugeRoot
 */

import { describe, it, expect, vi, beforeEach, type Mock } from "vitest";

// Mock vscode
vi.mock("vscode", () => ({
  EventEmitter: class {
    private listeners: Array<(...args: any[]) => void> = [];
    event = (listener: (...args: any[]) => void) => {
      this.listeners.push(listener);
      return {
        dispose: () => {
          this.listeners = this.listeners.filter((l) => l !== listener);
        },
      };
    };
    fire = (data: any) => {
      this.listeners.forEach((l) => l(data));
    };
    dispose = vi.fn();
  },
  workspace: {
    workspaceFolders: [{ uri: { fsPath: "/workspace/repo-a" } }],
  },
  window: {
    showErrorMessage: vi.fn().mockResolvedValue(undefined),
    showWarningMessage: vi.fn().mockResolvedValue(undefined),
  },
  commands: {
    executeCommand: vi.fn().mockResolvedValue(undefined),
  },
}));

// Mock WorktreeManager so each instance's `create()`/`getRepoRoot()` reflects
// the repo root it was constructed with — lets the test tell a default-root
// worktree apart from a cross-repo one.
vi.mock("../../src/utils/WorktreeManager", () => ({
  WorktreeManager: vi.fn(function (this: unknown, repoRoot: string) {
    return {
      create: vi.fn().mockImplementation(async (issueNumber: number, branchName: string) => ({
        path: `${repoRoot}/.worktrees/issue-${issueNumber}`,
        branch: branchName,
        issueNumber,
        exists: true,
      })),
      cleanup: vi.fn().mockResolvedValue(undefined),
      cleanupOrphans: vi.fn().mockResolvedValue(0),
      cleanupAll: vi.fn().mockResolvedValue(undefined),
      listActive: vi.fn().mockResolvedValue([]),
      getRepoRoot: vi.fn().mockReturnValue(repoRoot),
      getWorktreePath: vi
        .fn()
        .mockImplementation((n: number) => `${repoRoot}/.worktrees/issue-${n}`),
    };
  }),
}));

vi.mock("../../src/utils/nightgaugeConfig", () => ({
  getConcurrentPipelineConfig: vi.fn().mockReturnValue({
    maxConcurrent: 3,
  }),
}));

/**
 * #889 — `startSlot` now asks the Go binary for THE branch name over
 * `git.composeBranchName` and fails closed if it cannot. These tests are about
 * dispatch, not naming, so they need a stand-in that answers; a faithful one
 * (prefix from labels, number once) keeps any name assertions meaningful.
 */
const gitComposeBranchName = vi.fn(
  async (issueNumber: number, title: string, labels?: string[]) => {
    const prefix = labels?.some((l) => l.toLowerCase().replace(/^type:/, "") === "bug")
      ? "fix/"
      : "feat/";
    const slug = title
      .toLowerCase()
      .replace(/[^a-z0-9]+/g, "-")
      .replace(/^-|-$/g, "")
      .replace(new RegExp(`^${issueNumber}-`), "")
      .substring(0, 50);
    return { name: `${prefix}${issueNumber}-${slug}` };
  }
);

vi.mock("../../src/services/IpcClient", () => ({
  IpcClient: {
    getInstance: () => ({
      gitComposeBranchName,
    }),
  },
}));

import { ConcurrentPipelineManager } from "../../src/services/ConcurrentPipelineManager";
import { WorktreeManager } from "../../src/utils/WorktreeManager";
import { fakeCloneLayout } from "../helpers/cloneLayout";
import * as path from "node:path";

// Per-clone data resolves under the git directory (ADR-024 § 7); map the
// fake roots (and their worktrees) to a clone without running git.
beforeEach(() => {
  fakeCloneLayout("/workspace/repo-a");
  fakeCloneLayout("/workspace/repo-a/.worktrees/issue-10", path.join("/workspace/repo-a", ".git"));
  fakeCloneLayout("/workspace/repo-b");
  fakeCloneLayout("/workspace/repo-b/.worktrees/issue-20", path.join("/workspace/repo-b", ".git"));
});

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

interface QueueItem {
  issueNumber: number;
  title: string;
  position: number;
  status: string;
  addedAt: string;
  repoName?: string;
}

function makeItem(issueNumber: number, repoName?: string): QueueItem {
  return {
    issueNumber,
    title: `Issue #${issueNumber}`,
    position: 1,
    status: "pending",
    addedAt: new Date().toISOString(),
    repoName,
  };
}

/** Never-resolving orchestrator so started slots stay "running" for inspection. */
function createPendingFactory() {
  return vi.fn().mockImplementation((_workDir: string, _issueNumber: number) => ({
    orchestrator: {
      setRepoOverride: vi.fn(),
      setRunRepoRoot: vi.fn(),
      setUnattended: vi.fn(),
      // ADR-017 step 3 (#370): the slot resolves its repo through the
      // orchestrator when the queue item and the workspace manifest cannot
      // name one, BEFORE beginRun installs the identity.
      resolveRunRepoSlug: vi.fn().mockResolvedValue("nightgauge/nightgauge"),
      runPipeline: vi.fn().mockReturnValue(new Promise(() => {})),
      stop: vi.fn(),
      dispose: vi.fn(),
    },
    stateService: {
      onStateChanged: vi.fn().mockReturnValue({ dispose: vi.fn() }),
      onPhaseStart: vi.fn().mockReturnValue({ dispose: vi.fn() }),
      onPhaseComplete: vi.fn().mockReturnValue({ dispose: vi.fn() }),
      onUnifiedTokenUsage: vi.fn().mockReturnValue({ dispose: vi.fn() }),
      getState: vi.fn().mockResolvedValue(null),
      // ADR-017 step 3 (#370): the manager installs the dispatch's run
      // identity on the slot's own state service before anything emits.
      beginRun: vi.fn(),
      endRun: vi.fn(),
      getRunId: vi.fn().mockReturnValue(null),
      initEmpty: vi.fn(),
      initializePipeline: vi.fn().mockResolvedValue(undefined),
      setMeta: vi.fn(),
      dispose: vi.fn(),
    },
  }));
}

/**
 * Mock WorkspaceManager whose `findRepositoryByGitHub` resolves a fixed set of
 * "owner/repo" identities to local paths, mirroring a multi-root
 * `.code-workspace` with several open folders. Unknown identities resolve to
 * undefined — the "repo not open in this workspace" case.
 */
function makeWorkspaceManager(repos: Record<string, string>) {
  return {
    findRepositoryByGitHub: vi.fn((ownerSlashRepo: string) => {
      const path = repos[ownerSlashRepo];
      return path ? { path } : undefined;
    }),
  };
}

function makeQueueService(items: QueueItem[]) {
  return {
    dequeueIndependent: vi.fn().mockResolvedValueOnce(items).mockResolvedValue([]),
    updateActiveSlots: vi.fn().mockResolvedValue(undefined),
    enqueue: vi.fn().mockResolvedValue({ issueNumber: 0, position: 0 }),
  };
}

function makeLogger() {
  return {
    info: vi.fn(),
    warn: vi.fn(),
    error: vi.fn(),
    debug: vi.fn(),
    getChannel: vi.fn(),
  };
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

describe("ConcurrentPipelineManager — per-command cross-repo worktree resolution (#4117)", () => {
  beforeEach(() => {
    (WorktreeManager as unknown as Mock).mockClear();
  });

  it("dispatches each queued item into ITS target repo's worktree, not the manager's fixed default root", async () => {
    const workspaceManager = makeWorkspaceManager({
      "org/repo-a": "/workspace/repo-a", // same as the manager's default root
      "org/repo-b": "/workspace/repo-b", // a DIFFERENT repo in the same workspace
    });
    const queue = makeQueueService([makeItem(10, "org/repo-a"), makeItem(20, "org/repo-b")]);
    const logger = makeLogger();

    const manager = new ConcurrentPipelineManager(
      "/workspace/repo-a", // the manager's single fixed default root
      queue as any,
      createPendingFactory(),
      logger as any,
      { maxConcurrent: 3 },
      workspaceManager as any
    );

    const started = await manager.fillSlots();

    expect(started).toBe(2);
    const slots = manager.getActiveSlots();
    const slotFor = (issueNumber: number) => slots.find((s) => s.issueNumber === issueNumber);

    // #10 targets the same repo the manager defaults to — dispatched there.
    expect(slotFor(10)?.worktreePath).toBe("/workspace/repo-a/.worktrees/issue-10");
    // #20 targets a DIFFERENT repo — must land in repo-b's worktree, not
    // repo-a's, even though the manager was constructed with repo-a as its
    // single fixed root.
    expect(slotFor(20)?.worktreePath).toBe("/workspace/repo-b/.worktrees/issue-20");

    expect(workspaceManager.findRepositoryByGitHub).toHaveBeenCalledWith("org/repo-a");
    expect(workspaceManager.findRepositoryByGitHub).toHaveBeenCalledWith("org/repo-b");
  });

  it("pins each run's OWN repo root on its orchestrator, so a per-repo ceiling override reaches it (#305)", async () => {
    // The budget-ceiling remedy is per-repo on both sides: the daemon writes
    // `.nightgauge/pipeline/budget-override.json` under the CARD's repo root
    // (`Server.repoRoot(repo)`), and the run reads it under
    // `HeadlessOrchestrator.getRunRepoRoot()`. The factory seeds `mainRepoRoot`
    // from the RUNNER root — one fixed path for every slot — so without this
    // pin a cross-repo run reads repo-a's override file while the operator's
    // click wrote repo-b's, and the remedy is inert exactly as it was before
    // #305 wired it.
    const workspaceManager = makeWorkspaceManager({
      "org/repo-a": "/workspace/repo-a",
      "org/repo-b": "/workspace/repo-b",
    });
    const queue = makeQueueService([makeItem(10, "org/repo-a"), makeItem(20, "org/repo-b")]);
    const factory = createPendingFactory();

    const manager = new ConcurrentPipelineManager(
      "/workspace/repo-a", // the RUNNER root — what mainRepoRoot would be for both
      queue as any,
      factory,
      makeLogger() as any,
      { maxConcurrent: 3 },
      workspaceManager as any
    );

    await manager.fillSlots();

    const pinnedFor = (issueNumber: number) => {
      const call = factory.mock.calls.findIndex((c: unknown[]) => c[1] === issueNumber);
      expect(call).toBeGreaterThanOrEqual(0);
      const built = factory.mock.results[call].value as {
        orchestrator: { setRunRepoRoot: Mock };
      };
      expect(built.orchestrator.setRunRepoRoot).toHaveBeenCalledTimes(1);
      return built.orchestrator.setRunRepoRoot.mock.calls[0][0];
    };

    expect(pinnedFor(10)).toBe("/workspace/repo-a");
    // The one that matters: repo-b's run must NOT be pinned to the runner root.
    expect(pinnedFor(20)).toBe("/workspace/repo-b");
  });

  it("reuses the existing default WorktreeManager instance when the resolved repo has the same root (no redundant construction)", async () => {
    const workspaceManager = makeWorkspaceManager({
      "org/repo-a": "/workspace/repo-a",
    });
    const queue = makeQueueService([makeItem(10, "org/repo-a")]);
    const logger = makeLogger();

    new ConcurrentPipelineManager(
      "/workspace/repo-a",
      queue as any,
      createPendingFactory(),
      logger as any,
      { maxConcurrent: 3 },
      workspaceManager as any
    );

    // Constructor itself creates exactly one WorktreeManager (the default).
    expect(WorktreeManager).toHaveBeenCalledTimes(1);
  });

  it("fails gracefully — no crash, sibling items unaffected — when an item's repo isn't open in this workspace", async () => {
    const workspaceManager = makeWorkspaceManager({
      "org/repo-a": "/workspace/repo-a",
      // "org/repo-missing" intentionally NOT registered — simulates a
      // dashboard trigger for a repo the user hasn't opened as a folder.
    });
    const queue = makeQueueService([makeItem(10, "org/repo-a"), makeItem(99, "org/repo-missing")]);
    const logger = makeLogger();
    const onSlotFailed = vi.fn();

    const manager = new ConcurrentPipelineManager(
      "/workspace/repo-a",
      queue as any,
      createPendingFactory(),
      logger as any,
      { maxConcurrent: 3 },
      workspaceManager as any
    );
    manager.setCallbacks({ onSlotFailed });

    await expect(manager.fillSlots()).resolves.not.toThrow();
    const started = await manager.fillSlots();

    // The valid item still starts normally...
    expect(manager.isRunning(10)).toBe(true);
    // ...and the unresolvable item fails without crashing the fill loop, with
    // a clear, actionable error surfaced via the normal failure callback.
    expect(onSlotFailed).toHaveBeenCalledWith(
      expect.any(Number),
      99,
      expect.objectContaining({
        message: expect.stringContaining("not open in this workspace"),
      }),
      0,
      "org/repo-missing"
    );
    expect(manager.isRunning(99)).toBe(false);
    void started;

    // The unresolvable item is re-enqueued rather than silently dropped, so
    // it isn't lost — matching the existing slot-start-failure recovery path.
    // ...under its own repository, never the default one (#3907).
    expect(queue.enqueue).toHaveBeenCalledWith(99, "Issue #99", undefined, undefined, {
      repoOverride: { owner: "org", repo: "repo-missing" },
    });
  });

  it("re-enqueues a local slot-start failure under its own repository (#3907)", async () => {
    const workspaceManager = makeWorkspaceManager({
      "org/repo-a": "/workspace/repo-a",
      "org/repo-b": "/workspace/repo-b",
    });
    const item = makeItem(20, "org/repo-b");
    const queue = makeQueueService([item]);
    queue.dequeueIndependent.mockReset();
    queue.dequeueIndependent
      .mockResolvedValueOnce([item])
      // The retry dequeues what was re-enqueued, so a lost repository shows.
      .mockImplementationOnce(async () => {
        const call = queue.enqueue.mock.calls.at(-1);
        if (!call) return [];
        const repo = (call[4] as { repoOverride?: { owner: string; repo: string } } | undefined)
          ?.repoOverride;
        return [makeItem(call[0] as number, repo ? `${repo.owner}/${repo.repo}` : undefined)];
      })
      .mockResolvedValue([]);
    const logger = makeLogger();
    const manager = new ConcurrentPipelineManager(
      "/workspace/repo-a",
      queue as any,
      createPendingFactory(),
      logger as any,
      { maxConcurrent: 3 },
      workspaceManager as any
    );

    // repo-b's first worktree creation fails; every later one succeeds.
    let repoBFailed = false;
    let repoBCreates = 0;
    const origCreate = (WorktreeManager as unknown as Mock).getMockImplementation()!;
    (WorktreeManager as unknown as Mock).mockImplementation(function (
      this: unknown,
      repoRoot: string
    ) {
      const real = origCreate.call(this, repoRoot);
      const create = real.create;
      real.create = vi.fn(async (...args: unknown[]) => {
        if (repoRoot === "/workspace/repo-b") repoBCreates++;
        if (repoRoot === "/workspace/repo-b" && !repoBFailed) {
          repoBFailed = true;
          throw Object.assign(new Error("Command failed: git worktree add"), {
            code: 128,
            stderr: "Updating files: 100% (2/2), done.\nfatal: boom\n",
          });
        }
        return create(...args);
      });
      return real;
    });
    try {
      // fillAgain retries the re-enqueued item inside the same fill.
      await manager.fillSlots();
      expect(repoBFailed).toBe(true);
      expect(queue.enqueue).toHaveBeenCalledWith(20, "Issue #20", undefined, undefined, {
        repoOverride: { owner: "org", repo: "repo-b" },
      });
      expect(logger.error).toHaveBeenCalledWith(
        "Failed to create worktree for concurrent pipeline",
        expect.objectContaining({ gitExitCode: 128, gitStderr: "fatal: boom" })
      );
      // The retried slot runs in repo-b's checkout.
      expect(repoBCreates).toBe(2);
      expect(manager.isRunning(20)).toBe(true);
      // No worktree for #20 is ever made in the default repository.
      const repoAManagers = (WorktreeManager as unknown as Mock).mock.results
        .map((r) => r.value)
        .filter((m) => m.getRepoRoot() === "/workspace/repo-a");
      for (const m of repoAManagers) {
        expect(m.create).not.toHaveBeenCalledWith(20, expect.anything(), expect.anything());
      }
    } finally {
      (WorktreeManager as unknown as Mock).mockImplementation(origCreate);
    }
  });
});
