/**
 * #305: A blockedBy deferral (issue dispatched while its native `blockedBy`
 * dependencies are still open) must NOT be classified as a pipeline failure.
 * The slot orchestrator returns `{ success: false, deferred: true }`; the
 * manager must route it to `onSlotDeferred` — NOT `onSlotFailed` — and must
 * never pause autonomous or halt the queue. The issue stays eligible for a
 * later tick.
 */

import { describe, it, expect, vi, beforeEach } from "vitest";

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
      create: vi.fn().mockImplementation((issueNumber: number, branchName: string) =>
        Promise.resolve({
          path: `/test-repo/.worktrees/issue-${issueNumber}`,
          branch: branchName,
          issueNumber,
          exists: true,
        })
      ),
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

vi.mock("../../src/utils/nightgaugeConfig", () => ({
  getConcurrentPipelineConfig: vi.fn().mockReturnValue({ maxConcurrent: 2 }),
}));

const mockAutonomousPause = vi.fn().mockResolvedValue(undefined);
const mockAutonomousStatus = vi.fn().mockResolvedValue({ status: "running" });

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
      autonomousStatus: mockAutonomousStatus,
      autonomousPause: mockAutonomousPause,
    }),
  },
}));

import { ConcurrentPipelineManager } from "../../src/services/ConcurrentPipelineManager";
import { fakeCloneLayout } from "../helpers/cloneLayout";

// Per-clone data resolves under the git directory (ADR-024 § 7); map the
// fake roots (and their worktrees) to a clone without running git.
beforeEach(() => {
  fakeCloneLayout("/test-repo");
});

interface QueueItem {
  issueNumber: number;
  title: string;
  position: number;
  status: string;
  addedAt: string;
}

function makeQueueItem(issueNumber: number): QueueItem {
  return {
    issueNumber,
    title: `Issue #${issueNumber}`,
    position: 1,
    status: "pending",
    addedAt: new Date().toISOString(),
  };
}

function createControllableFactory() {
  const resolvers = new Map<number, (result: any) => void>();
  const factory = vi.fn().mockImplementation((_workDir: string, issueNumber: number) => {
    const promise = new Promise((resolve) => resolvers.set(issueNumber, resolve));
    return {
      orchestrator: {
        setWorktreeOverride: vi.fn(),
        setRunRepoRoot: vi.fn(),
        setUnattended: vi.fn(),
        // ADR-017 step 3 (#370): the slot resolves its repo through the
        // orchestrator when the queue item and the workspace manifest cannot
        // name one, BEFORE beginRun installs the identity.
        resolveRunRepoSlug: vi.fn().mockResolvedValue("nightgauge/nightgauge"),
        runPipeline: vi.fn().mockReturnValue(promise),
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
        setMeta: vi.fn(),
        dispose: vi.fn(),
      },
    };
  });
  return {
    factory,
    finishWith: (issueNumber: number, payload: any) => resolvers.get(issueNumber)?.(payload),
  };
}

function buildManager(issueNumbers: number[]) {
  const queueService = {
    dequeueIndependent: vi
      .fn()
      .mockResolvedValueOnce(issueNumbers.map(makeQueueItem))
      .mockResolvedValue([]),
    updateActiveSlots: vi.fn().mockResolvedValue(undefined),
    drainBlockedSuccessors: vi.fn().mockResolvedValue([]),
    enqueue: vi.fn().mockResolvedValue(null),
    clear: vi.fn().mockResolvedValue(undefined),
    getQueue: vi.fn().mockResolvedValue({ items: [], status: "idle" }),
  };

  const controllable = createControllableFactory();
  const onSlotFailed = vi.fn();
  const onSlotCompleted = vi.fn();
  const onSlotDeferred = vi.fn();

  const manager = new ConcurrentPipelineManager(
    "/test-repo",
    queueService as any,
    controllable.factory,
    {
      info: vi.fn(),
      warn: vi.fn(),
      error: vi.fn(),
      debug: vi.fn(),
      getChannel: vi.fn(),
    } as any,
    { maxConcurrent: issueNumbers.length }
  );

  manager.setCallbacks({ onSlotFailed, onSlotCompleted, onSlotDeferred });

  return { manager, queueService, controllable, onSlotFailed, onSlotCompleted, onSlotDeferred };
}

describe("ConcurrentPipelineManager — blockedBy deferral (#305)", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockAutonomousStatus.mockResolvedValue({ status: "running" });
  });

  it("routes a deferred result to onSlotDeferred, never onSlotFailed, and does not pause autonomous", async () => {
    const { manager, controllable, onSlotFailed, onSlotDeferred, queueService } = buildManager([
      304,
    ]);

    await manager.fillSlots();
    // The orchestrator's #189 fail-closed guard defers: success=false but
    // deferred=true, with NO failedStage / error.
    controllable.finishWith(304, {
      success: false,
      deferred: true,
      completedStages: [],
      skippedStages: [],
      deferredStages: ["issue-pickup"],
      outcomeType: "deferred",
      totalDurationMs: 3400,
    });

    await manager.settleForTest(304);

    // Routed to the deferral callback — NOT the failure callback.
    expect(onSlotDeferred).toHaveBeenCalledTimes(1);
    expect(onSlotFailed).not.toHaveBeenCalled();

    // No autonomous pause and no successor drain — a deferral is not a failure.
    expect(mockAutonomousPause).not.toHaveBeenCalled();
    expect(queueService.drainBlockedSuccessors).not.toHaveBeenCalled();

    // The deferral callback receives the deferred result.
    const [, issueNumber, result] = onSlotDeferred.mock.calls[0];
    expect(issueNumber).toBe(304);
    expect(result.deferred).toBe(true);
    expect(result.failedStage).toBeUndefined();
  });

  it("fill pass: a deferred item is not started while a non-deferred item takes the freed slot (#4151)", async () => {
    // One slot. Pass 1 dispatches 304, which defers on its open blockers.
    // Pass 2: the queue offers 305 (non-deferred) while 304 is held. The
    // deferral must free the slot for 305 and must not re-dispatch 304.
    const { manager, controllable, queueService, onSlotDeferred } = buildManager([304]);
    (manager as any).maxConcurrent = 1;
    queueService.dequeueIndependent.mockReset();
    queueService.dequeueIndependent
      .mockResolvedValueOnce([makeQueueItem(304)])
      .mockResolvedValueOnce([makeQueueItem(305)])
      .mockResolvedValue([]);

    expect(await manager.fillSlots()).toBe(1);
    controllable.finishWith(304, {
      success: false,
      deferred: true,
      completedStages: [],
      skippedStages: [],
      deferredStages: ["issue-pickup"],
      outcomeType: "deferred",
      totalDurationMs: 10,
    });
    await manager.settleForTest(304);
    expect(onSlotDeferred).toHaveBeenCalledTimes(1);

    await manager.fillSlots();

    const started = controllable.factory.mock.calls.map((c: any[]) => c[1]);
    expect(started.filter((n: number) => n === 305)).toHaveLength(1);
    expect(started.filter((n: number) => n === 304)).toHaveLength(1);
    // The deferred item is never handed back to the queue by the manager.
    expect(
      queueService.enqueue.mock.calls.some((c: any[]) => c[0]?.issueNumber === 304 || c[0] === 304)
    ).toBe(false);
  });
});
