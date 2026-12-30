/**
 * #3804: a slot worktree installs dependencies.
 *
 * `ConcurrentPipelineManager` is the only production caller of
 * `WorktreeManager.create()`. It used to pass `npmInstall: false`, so every
 * slot worktree started without node_modules and format, lint, test and the
 * gate failed or cost the agent turns. The slot still creates with
 * `npmInstall: false` (fillSlots serializes creation, and an install there
 * would delay every later slot), then installs in its own run before any
 * stage starts, so installs overlap across slots.
 */

import { describe, it, expect, vi, beforeEach } from "vitest";

const order = vi.hoisted(() => [] as string[]);
const installMock = vi.hoisted(() =>
  vi.fn(async (worktreePath: string, _issue: number, _opts?: unknown) => {
    await Promise.resolve();
    order.push(`installed:${worktreePath}`);
  })
);
const createMock = vi.hoisted(() =>
  vi.fn(async (issueNumber: number, branchName: string, _opts?: unknown) => {
    await Promise.resolve();
    order.push(`created:${issueNumber}`);
    return {
      path: `/test-repo/.worktrees/issue-${issueNumber}`,
      branch: branchName,
      issueNumber,
      exists: true,
    };
  })
);

vi.mock("vscode", () => ({
  EventEmitter: class {
    private listeners: Array<(...args: any[]) => void> = [];
    event = (listener: (...args: any[]) => void) => {
      this.listeners.push(listener);
      return { dispose: () => {} };
    };
    fire = (data: any) => this.listeners.forEach((l) => l(data));
    dispose = vi.fn();
  },
  workspace: { workspaceFolders: [{ uri: { fsPath: "/test-repo" } }] },
  window: {
    showErrorMessage: vi.fn().mockResolvedValue(undefined),
    showWarningMessage: vi.fn().mockResolvedValue(undefined),
    showInformationMessage: vi.fn().mockResolvedValue(undefined),
  },
  commands: { executeCommand: vi.fn().mockResolvedValue(undefined) },
  env: { openExternal: vi.fn().mockResolvedValue(true) },
  Uri: { parse: vi.fn((s: string) => ({ toString: () => s })) },
}));

vi.mock("../../src/utils/WorktreeManager", () => ({
  WorktreeManager: vi.fn(function () {
    return {
      create: createMock,
      installDependencies: installMock,
      cleanup: vi.fn().mockResolvedValue(undefined),
      cleanupOrphans: vi.fn().mockResolvedValue(0),
      cleanupAll: vi.fn().mockResolvedValue(undefined),
      listActive: vi.fn().mockResolvedValue([]),
      getRepoRoot: vi.fn().mockReturnValue("/test-repo"),
      getWorktreePath: vi
        .fn()
        .mockImplementation((n: number) => `/test-repo/.worktrees/issue-${n}`),
    };
  }),
}));

// Slot start looks up preserved work with a real `git` process per slot, whose
// spawn time grows with host load (#4530).
vi.mock("../../src/utils/preservedWip", () => ({
  listPreservedWip: async () => [],
  describePreservedWip: () => "",
}));

vi.mock("../../src/utils/nightgaugeConfig", () => ({
  getConcurrentPipelineConfig: vi.fn().mockReturnValue({ maxConcurrent: 3 }),
}));

vi.mock("../../src/services/IpcClient", () => ({
  IpcClient: {
    getInstance: () => ({
      gitComposeBranchName: vi.fn(async (issueNumber: number) => ({
        name: `feat/${issueNumber}-issue`,
      })),
      autonomousStatus: vi.fn().mockResolvedValue({ status: "running" }),
      autonomousPause: vi.fn().mockResolvedValue(undefined),
    }),
  },
}));

import { ConcurrentPipelineManager } from "../../src/services/ConcurrentPipelineManager";
import { fakeCloneLayout } from "../helpers/cloneLayout";

const SUCCESS = {
  success: true,
  completedStages: [],
  skippedStages: [],
  deferredStages: [],
  totalDurationMs: 1,
};

function buildManager(issueNumber: number) {
  const waiting = [
    {
      issueNumber,
      title: `Issue #${issueNumber}`,
      position: 1,
      status: "pending",
      addedAt: new Date().toISOString(),
      repoName: "acme/api",
    },
  ];
  const queueService = {
    dequeueIndependent: vi.fn(async (n: number) => waiting.splice(0, Math.max(0, n))),
    updateActiveSlots: vi.fn().mockResolvedValue(undefined),
    drainBlockedSuccessors: vi.fn().mockResolvedValue([]),
    enqueue: vi.fn().mockResolvedValue(null),
    complete: vi.fn().mockResolvedValue(undefined),
    clear: vi.fn().mockResolvedValue(undefined),
    getQueue: vi.fn(async () => ({ items: [...waiting], status: "waiting" })),
    removeRemoteRun: vi.fn().mockResolvedValue(false),
    onQueueChanged: () => ({ dispose: () => {} }),
  };
  let resolveRun: (r: unknown) => void = () => {};
  let markStarted!: () => void;
  const runStarted = new Promise<void>((resolve) => (markStarted = resolve));
  const factory = vi.fn().mockImplementation((_dir: string, n: number) => ({
    orchestrator: {
      setWorktreeOverride: vi.fn(),
      setRunRepoRoot: vi.fn(),
      setUnattended: vi.fn(),
      setRepoOverride: vi.fn(),
      resolveRunRepoSlug: vi.fn(async () => "acme/api"),
      runPipeline: vi.fn(() => {
        order.push(`run:${n}`);
        markStarted();
        return new Promise((resolve) => (resolveRun = resolve));
      }),
      stop: vi.fn(),
      gracefulStop: vi.fn().mockResolvedValue(undefined),
      dispose: vi.fn(),
    },
    stateService: {
      hasRunState: vi.fn(() => true),
      isPaused: vi.fn(() => false),
      onStateChanged: vi.fn().mockReturnValue({ dispose: vi.fn() }),
      onPhaseStart: vi.fn().mockReturnValue({ dispose: vi.fn() }),
      onPhaseComplete: vi.fn().mockReturnValue({ dispose: vi.fn() }),
      onUnifiedTokenUsage: vi.fn().mockReturnValue({ dispose: vi.fn() }),
      getState: vi.fn().mockResolvedValue(null),
      beginRun: vi.fn(),
      endRun: vi.fn(),
      getRunId: vi.fn().mockReturnValue(`run-${n}`),
      getIssueNumber: vi.fn().mockReturnValue(n),
      initEmpty: vi.fn(),
      setMeta: vi.fn(),
      dispose: vi.fn(),
    },
  }));
  const manager = new ConcurrentPipelineManager(
    "/test-repo",
    queueService as any,
    factory,
    { info: vi.fn(), warn: vi.fn(), error: vi.fn(), debug: vi.fn(), getChannel: vi.fn() } as any,
    { maxConcurrent: 3 }
  );
  manager.setCallbacks({ onSlotCompleted: vi.fn(), onSlotFailed: vi.fn() });
  const finish = async () => {
    resolveRun(SUCCESS);
    await manager.settleForTest(issueNumber);
  };
  return { manager, finish, runStarted };
}

describe("ConcurrentPipelineManager — slot worktrees install dependencies (#3804)", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    order.length = 0;
    fakeCloneLayout("/test-repo");
  });

  it("installs the slot worktree's dependencies before any stage runs", async () => {
    const { manager, finish, runStarted } = buildManager(3804);
    await manager.fillSlots();
    await runStarted;
    expect(order).toContain("run:3804");

    const path = "/test-repo/.worktrees/issue-3804";
    expect(installMock).toHaveBeenCalledWith(path, 3804, {
      onlyIfMissing: true,
      signal: expect.any(AbortSignal),
    });
    expect(order.indexOf(`installed:${path}`)).toBeGreaterThan(-1);
    expect(order.indexOf(`installed:${path}`)).toBeLessThan(order.indexOf("run:3804"));
    expect(order.indexOf("created:3804")).toBeLessThan(order.indexOf(`installed:${path}`));
    await finish();
  });

  it("keeps the install out of the serialized create() call", async () => {
    const { manager, finish, runStarted } = buildManager(3805);
    await manager.fillSlots();
    await runStarted;
    expect(order).toContain("run:3805");
    const [issue, branch, opts] = createMock.mock.calls[0];
    expect(issue).toBe(3805);
    expect(branch).toBe("feat/3805-issue");
    expect((opts as { npmInstall?: boolean }).npmInstall).toBe(false);
    await finish();
  });

  it("still runs the pipeline when the install throws (non-fatal)", async () => {
    installMock.mockRejectedValueOnce(new Error("spawn npm ENOENT"));
    const { manager, finish, runStarted } = buildManager(3806);
    await manager.fillSlots();
    await runStarted;
    expect(order).toContain("run:3806");
    await finish();
  });
  it("runs no stage when the slot is stopped while the install is pending", async () => {
    // The install ends only when its signal aborts, as a killed npm child does.
    let markInstalling!: () => void;
    const installing = new Promise<void>((resolve) => (markInstalling = resolve));
    installMock.mockImplementationOnce(
      (_p: string, _n: number, opts?: unknown) =>
        new Promise<void>((_resolve, reject) => {
          (opts as { signal: AbortSignal }).signal.addEventListener("abort", () =>
            reject(new Error("AbortError"))
          );
          markInstalling();
        })
    );
    const { manager } = buildManager(3807);
    await manager.fillSlots();
    await installing;
    expect(installMock).toHaveBeenCalled();
    expect(manager.abortSlot(3807)).toBe(true);
    await manager.settleForTest(3807).catch(() => {});
    expect(order).not.toContain("run:3807");
  });
});
