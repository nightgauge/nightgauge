/**
 * Tests for ConcurrentPipelineManager
 *
 * Verifies concurrent pipeline slot management:
 * - Slot creation and tracking
 * - Fill slots from queue
 * - Slot completion and cleanup
 * - Abort all/single slots
 * - Concurrent mode detection
 *
 * @see Issue #1621 - Git worktree-based concurrent pipeline execution
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";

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
    workspaceFolders: [{ uri: { fsPath: "/test-repo" } }],
  },
}));

// Mock WorktreeManager
vi.mock("../../src/utils/WorktreeManager", () => ({
  WorktreeManager: vi.fn(function () {
    return {
      create: vi.fn().mockResolvedValue({
        path: "/test-repo/.worktrees/issue-42",
        branch: "feat/42-test",
        issueNumber: 42,
        exists: true,
      }),
      cleanup: vi.fn().mockResolvedValue(undefined),
      cleanupOrphans: vi.fn().mockResolvedValue(0),
      cleanupAll: vi.fn().mockResolvedValue(undefined),
      listActive: vi.fn().mockResolvedValue([]),
      getRepoRoot: vi.fn().mockReturnValue("/test-repo"),
    };
  }),
}));

// Mock nightgaugeConfig
vi.mock("../../src/utils/nightgaugeConfig", () => ({
  getConcurrentPipelineConfig: vi.fn().mockReturnValue({
    maxConcurrent: 2,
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

const { mockPipelineCancelForOperatorStop } = vi.hoisted(() => ({
  mockPipelineCancelForOperatorStop: vi.fn().mockResolvedValue({ cancelledIssues: [] }),
}));

vi.mock("../../src/services/IpcClient", () => ({
  IpcClient: {
    getInstance: () => ({
      pipelineCancelForOperatorStop: mockPipelineCancelForOperatorStop,
      gitComposeBranchName,
    }),
  },
}));

import {
  ConcurrentPipelineManager,
  describeGitFailure,
} from "../../src/services/ConcurrentPipelineManager";
import { fakeCloneLayout } from "../helpers/cloneLayout";
import * as path from "node:path";

// Per-clone data resolves under the git directory (ADR-024 § 7); map the
// fake roots (and their worktrees) to a clone without running git.
beforeEach(() => {
  fakeCloneLayout("/test-repo");
  fakeCloneLayout("/test-repo/.worktrees/issue-42", path.join("/test-repo", ".git"));
});

// Mock queue service
function createMockQueueService() {
  return {
    dequeueIndependent: vi.fn().mockResolvedValue([]),
    updateActiveSlots: vi.fn().mockResolvedValue(undefined),
  };
}

// Mock orchestrator factory - uses a deferred promise to prevent instant
// completion loops (fire-and-forget runSlotPipeline calls fillSlots recursively)
function createMockOrchestratorFactory() {
  let resolveRun: ((value: any) => void) | undefined;
  const runPromise = new Promise((resolve) => {
    resolveRun = resolve;
  });

  const mockOrchestrator = {
    setWorktreeOverride: vi.fn(),
    setRunRepoRoot: vi.fn(),
    setUnattended: vi.fn(),
    // ADR-017 step 3 (#370): the slot resolves its repo through the
    // orchestrator when the queue item and the workspace manifest cannot
    // name one, BEFORE beginRun installs the identity.
    resolveRunRepoSlug: vi.fn().mockResolvedValue("nightgauge/nightgauge"),
    runPipeline: vi.fn().mockReturnValue(runPromise),
    stop: vi.fn(),
    dispose: vi.fn(),
  };

  const mockStateService = {
    onStateChanged: vi.fn().mockReturnValue({ dispose: vi.fn() }),
    onBatchStateChanged: vi.fn().mockReturnValue({ dispose: vi.fn() }),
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
  };

  return {
    factory: vi.fn().mockReturnValue({
      orchestrator: mockOrchestrator,
      stateService: mockStateService,
    }),
    mockOrchestrator,
    /** Resolve the deferred runPipeline promise */
    completeRun: (result?: any) =>
      resolveRun?.(
        result ?? {
          success: true,
          completedStages: ["issue-pickup"],
          skippedStages: [],
          deferredStages: [],
          totalDurationMs: 5000,
        }
      ),
  };
}

// Mock logger
function createMockLogger() {
  return {
    info: vi.fn(),
    warn: vi.fn(),
    error: vi.fn(),
    debug: vi.fn(),
    getChannel: vi.fn(),
  };
}

describe("ConcurrentPipelineManager", () => {
  let manager: ConcurrentPipelineManager;
  let mockQueue: ReturnType<typeof createMockQueueService>;
  let orchestratorMocks: ReturnType<typeof createMockOrchestratorFactory>;
  let mockLogger: ReturnType<typeof createMockLogger>;

  beforeEach(() => {
    mockQueue = createMockQueueService();
    orchestratorMocks = createMockOrchestratorFactory();
    mockLogger = createMockLogger();

    manager = new ConcurrentPipelineManager(
      "/test-repo",
      mockQueue as any,
      orchestratorMocks.factory,
      mockLogger as any,
      { maxConcurrent: 2 }
    );
  });

  describe("isConcurrentEnabled", () => {
    it("returns true when maxConcurrent > 1", () => {
      expect(manager.isConcurrentEnabled).toBe(true);
    });

    it("returns true when maxConcurrent is 1 (unified worktree path, #1831)", () => {
      const singleSlot = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        orchestratorMocks.factory,
        mockLogger as any,
        { maxConcurrent: 1 }
      );
      expect(singleSlot.isConcurrentEnabled).toBe(true);
    });
  });

  describe("maxConcurrentSlots", () => {
    it("returns configured maxConcurrent value", () => {
      expect(manager.maxConcurrentSlots).toBe(2);
    });

    it("returns 1 for single-slot mode", () => {
      const singleSlot = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        orchestratorMocks.factory,
        mockLogger as any,
        { maxConcurrent: 1 }
      );
      expect(singleSlot.maxConcurrentSlots).toBe(1);
    });
  });

  describe("slot counting", () => {
    it("starts with zero active slots", () => {
      expect(manager.activeSlotCount).toBe(0);
      expect(manager.availableSlotCount).toBe(2);
    });
  });

  describe("fillSlots", () => {
    it("returns 0 when no items in queue", async () => {
      mockQueue.dequeueIndependent.mockResolvedValue([]);
      const filled = await manager.fillSlots();
      expect(filled).toBe(0);
    });

    it("dequeues independent issues from queue", async () => {
      mockQueue.dequeueIndependent.mockResolvedValue([
        {
          issueNumber: 42,
          title: "Test issue",
          position: 1,
          status: "pending",
          addedAt: new Date().toISOString(),
        },
      ]);

      const filled = await manager.fillSlots();
      expect(filled).toBe(1);

      expect(mockQueue.dequeueIndependent).toHaveBeenCalledWith(2, []);
    });

    it("passes running items with repo to dequeueIndependent (per-repo cap)", async () => {
      // First fill with one item
      mockQueue.dequeueIndependent.mockResolvedValueOnce([
        {
          issueNumber: 42,
          title: "First",
          position: 1,
          status: "pending",
          addedAt: new Date().toISOString(),
        },
      ]);
      await manager.fillSlots();

      // Second fill should pass the running item as {repo, number} so the
      // scheduler can enforce per-repo concurrency caps.
      mockQueue.dequeueIndependent.mockResolvedValueOnce([]);
      await manager.fillSlots();

      expect(mockQueue.dequeueIndependent).toHaveBeenLastCalledWith(1, [{ repo: "", number: 42 }]);
    });
  });

  describe("getActiveSlots", () => {
    it("returns empty array initially", () => {
      expect(manager.getActiveSlots()).toEqual([]);
    });

    it("returns slot info after filling", async () => {
      mockQueue.dequeueIndependent.mockResolvedValue([
        {
          issueNumber: 42,
          title: "Test",
          position: 1,
          status: "pending",
          addedAt: new Date().toISOString(),
        },
      ]);

      await manager.fillSlots();
      const slots = manager.getActiveSlots();

      expect(slots).toHaveLength(1);
      expect(slots[0].issueNumber).toBe(42);
      expect(slots[0].slotIndex).toBe(0);
    });
  });

  describe("isRunning", () => {
    it("returns false for non-running issues", () => {
      expect(manager.isRunning(42)).toBe(false);
    });

    it("returns true for running issues", async () => {
      mockQueue.dequeueIndependent.mockResolvedValue([
        {
          issueNumber: 42,
          title: "Test",
          position: 1,
          status: "pending",
          addedAt: new Date().toISOString(),
        },
      ]);

      await manager.fillSlots();
      expect(manager.isRunning(42)).toBe(true);
      expect(manager.isRunning(99)).toBe(false);
    });
  });

  describe("abortSlot", () => {
    it("returns false for non-existent slot", () => {
      expect(manager.abortSlot(999)).toBe(false);
    });
  });

  describe("callbacks", () => {
    it("fires onSlotStarted when slot begins", async () => {
      const onSlotStarted = vi.fn();
      manager.setCallbacks({ onSlotStarted });

      mockQueue.dequeueIndependent.mockResolvedValue([
        {
          issueNumber: 42,
          title: "Test Issue",
          position: 1,
          status: "pending",
          addedAt: new Date().toISOString(),
        },
      ]);

      await manager.fillSlots();

      expect(onSlotStarted).toHaveBeenCalledWith(
        0,
        42,
        "Test Issue",
        expect.anything(),
        undefined,
        undefined,
        undefined,
        expect.any(String)
      );
    });

    it("marks the slot orchestrator unattended so budget prompts auto-escalate", async () => {
      mockQueue.dequeueIndependent.mockResolvedValue([
        {
          issueNumber: 42,
          title: "Test Issue",
          position: 1,
          status: "pending",
          addedAt: new Date().toISOString(),
        },
      ]);

      await manager.fillSlots();

      // Autonomous concurrent slots have no human at the modal — the
      // orchestrator must be told so budget/ceiling escalations resolve
      // automatically instead of blocking on showWarningMessage.
      expect(orchestratorMocks.mockOrchestrator.setUnattended).toHaveBeenCalledWith(true);
    });
  });

  describe("single-slot mode (maxConcurrent=1, #1831)", () => {
    let singleSlotManager: ConcurrentPipelineManager;
    let singleSlotQueue: ReturnType<typeof createMockQueueService>;
    let singleSlotMocks: ReturnType<typeof createMockOrchestratorFactory>;

    beforeEach(() => {
      singleSlotQueue = createMockQueueService();
      singleSlotMocks = createMockOrchestratorFactory();

      singleSlotManager = new ConcurrentPipelineManager(
        "/test-repo",
        singleSlotQueue as any,
        singleSlotMocks.factory,
        mockLogger as any,
        { maxConcurrent: 1 }
      );
    });

    it("fills single slot with one issue", async () => {
      singleSlotQueue.dequeueIndependent.mockResolvedValue([
        {
          issueNumber: 42,
          title: "Single slot test",
          position: 1,
          status: "pending",
          addedAt: new Date().toISOString(),
        },
      ]);

      const filled = await singleSlotManager.fillSlots();
      expect(filled).toBe(1);
      expect(singleSlotManager.activeSlotCount).toBe(1);
      expect(singleSlotManager.availableSlotCount).toBe(0);
    });

    it("has no available slots when one issue is running", async () => {
      singleSlotQueue.dequeueIndependent.mockResolvedValue([
        {
          issueNumber: 42,
          title: "First",
          position: 1,
          status: "pending",
          addedAt: new Date().toISOString(),
        },
      ]);

      await singleSlotManager.fillSlots();
      expect(singleSlotManager.availableSlotCount).toBe(0);

      // Second fill should dequeue nothing (no slots available)
      singleSlotQueue.dequeueIndependent.mockResolvedValue([]);
      const filled2 = await singleSlotManager.fillSlots();
      expect(filled2).toBe(0);
    });
  });

  describe("getSlotStateService (#1634)", () => {
    it("returns undefined when no slot is active at the given index", () => {
      expect(manager.getSlotStateService(0)).toBeUndefined();
      expect(manager.getSlotStateService(1)).toBeUndefined();
    });

    it("returns the stateService for an active slot index", async () => {
      mockQueue.dequeueIndependent.mockResolvedValue([
        {
          issueNumber: 42,
          title: "Test Issue",
          position: 1,
          status: "pending",
          addedAt: new Date().toISOString(),
        },
      ]);

      await manager.fillSlots();

      const service = manager.getSlotStateService(0);
      expect(service).toBeDefined();
      expect(service).toBe(orchestratorMocks.factory.mock.results[0].value.stateService);
    });

    it("returns undefined for an inactive slot index when another slot is active", async () => {
      mockQueue.dequeueIndependent.mockResolvedValue([
        {
          issueNumber: 42,
          title: "Test Issue",
          position: 1,
          status: "pending",
          addedAt: new Date().toISOString(),
        },
      ]);

      await manager.fillSlots();

      expect(manager.getSlotStateService(0)).toBeDefined();
      expect(manager.getSlotStateService(1)).toBeUndefined();
    });
  });

  describe("stateService disposal on slot cleanup (#1634)", () => {
    it("calls dispose on stateService when slot pipeline completes", async () => {
      mockQueue.dequeueIndependent.mockResolvedValueOnce([
        {
          issueNumber: 42,
          title: "Test Issue",
          position: 1,
          status: "pending",
          addedAt: new Date().toISOString(),
        },
      ]);
      // No more items after slot completes
      mockQueue.dequeueIndependent.mockResolvedValue([]);
      mockQueue.updateActiveSlots = vi.fn().mockResolvedValue(undefined);
      // Add drainBlockedSuccessors mock (called after failed runs)
      (mockQueue as any).drainBlockedSuccessors = vi.fn().mockResolvedValue([]);

      await manager.fillSlots();

      const { stateService } = orchestratorMocks.factory.mock.results[0].value;

      // Complete the pipeline run to trigger cleanup
      orchestratorMocks.completeRun();
      await manager.waitForAll();

      expect(stateService.dispose).toHaveBeenCalled();
    });
  });

  describe("already-resolved issues skip successor drain", () => {
    it("does not drain blocked successors when issue was already closed", async () => {
      mockQueue.dequeueIndependent.mockResolvedValueOnce([
        {
          issueNumber: 99,
          title: "Already Closed Issue",
          position: 1,
          status: "pending",
          addedAt: new Date().toISOString(),
          epicOrder: 1,
        },
      ]);
      mockQueue.dequeueIndependent.mockResolvedValue([]);
      mockQueue.updateActiveSlots = vi.fn().mockResolvedValue(undefined);
      const drainMock = vi.fn().mockResolvedValue([]);
      (mockQueue as any).drainBlockedSuccessors = drainMock;

      await manager.fillSlots();

      // Resolve with already-resolved outcome (issue was already closed)
      orchestratorMocks.completeRun({
        success: false,
        completedStages: [],
        skippedStages: [],
        deferredStages: [],
        failedStage: "pipeline-start",
        outcomeType: "already-resolved",
        totalDurationMs: 100,
      });
      await manager.waitForAll();

      expect(drainMock).not.toHaveBeenCalled();
    });

    it("still drains blocked successors on real failures", async () => {
      mockQueue.dequeueIndependent.mockResolvedValueOnce([
        {
          issueNumber: 100,
          title: "Real Failure",
          position: 1,
          status: "pending",
          addedAt: new Date().toISOString(),
          epicOrder: 1,
        },
      ]);
      mockQueue.dequeueIndependent.mockResolvedValue([]);
      mockQueue.updateActiveSlots = vi.fn().mockResolvedValue(undefined);
      const drainMock = vi.fn().mockResolvedValue([]);
      (mockQueue as any).drainBlockedSuccessors = drainMock;

      await manager.fillSlots();

      // Resolve with a real failure (no outcomeType)
      orchestratorMocks.completeRun({
        success: false,
        completedStages: ["issue-pickup"],
        skippedStages: [],
        deferredStages: [],
        failedStage: "feature-dev",
        totalDurationMs: 30000,
      });
      await manager.waitForAll();

      // The slot names no repository here; behavior.test covers one that does.
      expect(drainMock).toHaveBeenCalledWith(100, undefined);
    });
  });

  describe("Go-side queue adds wake fillSlots (#2717)", () => {
    // A daemon QueueAddItem announces itself only through queue.changed, never
    // through onItemAdded. Before #2717 that change recorded remote run ids
    // and nothing else, so the item sat pending while the daemon reserved a
    // slot for it.
    type QueueListener = (state: any) => void;

    function managerWithQueueEvents(config: { autoStart?: boolean } = {}) {
      let listener: QueueListener | undefined;
      const queue = {
        ...createMockQueueService(),
        onQueueChanged: vi.fn((cb: QueueListener) => {
          listener = cb;
          return { dispose: vi.fn() };
        }),
        getConfig: vi.fn().mockReturnValue({ autoStart: config.autoStart ?? true }),
        getQueue: vi.fn().mockResolvedValue(null),
      };
      const orch = createMockOrchestratorFactory();
      const mgr = new ConcurrentPipelineManager(
        "/test-repo",
        queue as any,
        orch.factory,
        createMockLogger() as any,
        { maxConcurrent: 3 }
      );
      return { mgr, queue, emit: (state: any) => listener?.(state) };
    }

    const pendingItem = (issueNumber: number) => ({
      issueNumber,
      repo: "o/r",
      title: `Issue ${issueNumber}`,
      position: issueNumber,
      status: "pending",
      addedAt: new Date().toISOString(),
    });

    afterEach(() => {
      vi.useRealTimers();
    });

    it("starts a pending Go-side item within one debounce cycle, with one run active", async () => {
      vi.useFakeTimers();
      const { mgr, queue, emit } = managerWithQueueEvents();
      queue.dequeueIndependent.mockResolvedValueOnce([pendingItem(1)]);
      await mgr.fillSlots();
      expect(mgr.getActiveSlots()).toHaveLength(1);

      queue.dequeueIndependent.mockResolvedValueOnce([pendingItem(2), pendingItem(3)]);
      const fill = vi.spyOn(mgr, "fillSlots");
      emit({ status: "waiting", items: [pendingItem(2), pendingItem(3)] });
      expect(fill).not.toHaveBeenCalled();

      await vi.advanceTimersByTimeAsync(150);

      expect(fill).toHaveBeenCalledTimes(1);
      // The timer starts fillSlots without awaiting it; settle that dispatch
      // before reading slot state, or the assertion races it under load.
      await fill.mock.results[0].value;
      expect(queue.dequeueIndependent).toHaveBeenLastCalledWith(2, [{ repo: "", number: 1 }]);
      expect(mgr.getActiveSlots().length).toBeGreaterThan(1);
      mgr.dispose();
    });

    it("coalesces a burst of queue changes into one fill", async () => {
      vi.useFakeTimers();
      const { mgr, emit } = managerWithQueueEvents();
      const fill = vi.spyOn(mgr, "fillSlots");
      emit({ status: "waiting", items: [pendingItem(2)] });
      emit({ status: "waiting", items: [pendingItem(2), pendingItem(3)] });
      await vi.advanceTimersByTimeAsync(150);
      expect(fill).toHaveBeenCalledTimes(1);
      await fill.mock.results[0].value;
      mgr.dispose();
    });

    it("does not fill a paused queue, with autoStart off, or with no pending item", async () => {
      vi.useFakeTimers();
      const paused = managerWithQueueEvents();
      const off = managerWithQueueEvents({ autoStart: false });
      const fills = [vi.spyOn(paused.mgr, "fillSlots"), vi.spyOn(off.mgr, "fillSlots")];

      paused.emit({ status: "paused", items: [pendingItem(2)] });
      off.emit({ status: "waiting", items: [pendingItem(2)] });
      paused.emit({ status: "processing", items: [{ ...pendingItem(4), status: "processing" }] });
      await vi.advanceTimersByTimeAsync(150);

      for (const fill of fills) expect(fill).not.toHaveBeenCalled();
      paused.mgr.dispose();
      off.mgr.dispose();
    });

    it("re-arms one later pass when a pass takes nothing while items are pending (#3553)", async () => {
      vi.useFakeTimers();
      const { mgr, queue } = managerWithQueueEvents();
      // Items queued while the dequeue's gates ran: this pass takes nothing.
      queue.getQueue.mockResolvedValue({
        status: "waiting",
        items: [pendingItem(2), pendingItem(3)],
      });
      queue.dequeueIndependent.mockResolvedValueOnce([]);
      await mgr.fillSlots();
      expect(mgr.getActiveSlots()).toHaveLength(0);

      queue.dequeueIndependent.mockResolvedValueOnce([pendingItem(2), pendingItem(3)]);
      const fill = vi.spyOn(mgr, "fillSlots");
      await vi.advanceTimersByTimeAsync(150);
      expect(fill).toHaveBeenCalledTimes(1);
      await fill.mock.results[0].value;
      expect(mgr.getActiveSlots()).toHaveLength(2);
      mgr.dispose();
    });

    it("re-arms only once while every pass stays empty (#3553)", async () => {
      vi.useFakeTimers();
      const { mgr, queue } = managerWithQueueEvents();
      queue.getQueue.mockResolvedValue({ status: "waiting", items: [pendingItem(2)] });
      queue.dequeueIndependent.mockResolvedValue([]);
      await mgr.fillSlots();
      const fill = vi.spyOn(mgr, "fillSlots");
      await vi.advanceTimersByTimeAsync(150);
      await fill.mock.results[0]?.value;
      await vi.advanceTimersByTimeAsync(1000);
      expect(fill).toHaveBeenCalledTimes(1);
      mgr.dispose();
    });

    it("re-arms again after a pass that dequeued (#3553)", async () => {
      vi.useFakeTimers();
      const { mgr, queue } = managerWithQueueEvents();
      queue.getQueue.mockResolvedValue({ status: "waiting", items: [pendingItem(2)] });
      queue.dequeueIndependent.mockResolvedValueOnce([]);
      await mgr.fillSlots();
      // The re-armed pass dequeues, then finds nothing more.
      queue.dequeueIndependent.mockResolvedValueOnce([pendingItem(2)]);
      queue.dequeueIndependent.mockResolvedValue([]);
      const fill = vi.spyOn(mgr, "fillSlots");
      await vi.advanceTimersByTimeAsync(150);
      await fill.mock.results[0].value;
      expect(mgr.getActiveSlots()).toHaveLength(1);
      // A later empty pass, after one that dequeued, re-arms once more.
      await mgr.fillSlots();
      await vi.advanceTimersByTimeAsync(150);
      expect(fill).toHaveBeenCalledTimes(3);
      await fill.mock.results[2].value;
      mgr.dispose();
    });

    it("cancels a scheduled fill on dispose", async () => {
      vi.useFakeTimers();
      const { mgr, emit } = managerWithQueueEvents();
      const fill = vi.spyOn(mgr, "fillSlots");
      emit({ status: "waiting", items: [pendingItem(2)] });
      mgr.dispose();
      await vi.advanceTimersByTimeAsync(150);
      expect(fill).not.toHaveBeenCalled();
    });
  });

  describe("dispose", () => {
    it("aborts all slots on dispose", async () => {
      mockQueue.dequeueIndependent.mockResolvedValue([
        {
          issueNumber: 42,
          title: "Test",
          position: 1,
          status: "pending",
          addedAt: new Date().toISOString(),
        },
      ]);

      await manager.fillSlots();
      manager.dispose();

      expect(orchestratorMocks.mockOrchestrator.stop).toHaveBeenCalled();
    });
  });
});

describe("describeGitFailure (#3907)", () => {
  it("keeps the exit code and drops checkout progress", () => {
    const d = describeGitFailure(
      Object.assign(new Error("Command failed: git worktree add"), {
        code: 128,
        stderr: "Updating files:  50% (1/2)\rUpdating files: 100% (2/2), done.\n",
      })
    );
    expect(d.exitCode).toBe(128);
    expect(d.stderrTail).toBeUndefined();
  });

  it("reports the signal of a killed git", () => {
    const d = describeGitFailure(Object.assign(new Error("x"), { code: null, signal: "SIGTERM" }));
    expect(d).toEqual({ signal: "SIGTERM" });
  });

  it("keeps the fatal lines that follow progress", () => {
    const d = describeGitFailure(
      Object.assign(new Error("Command failed"), {
        code: 128,
        stderr: "Updating files: 100% (2/2), done.\nfatal: could not lock config file\n",
      })
    );
    expect(d.stderrTail).toBe("fatal: could not lock config file");
  });

  it("falls back to the message body after Command failed:", () => {
    const d = describeGitFailure(new Error("Command failed: git x\nfatal: bad ref"));
    expect(d.stderrTail).toBe("fatal: bad ref");
  });

  it("keeps only the last five lines", () => {
    const stderr = ["a", "b", "c", "d", "e", "f", "g"].join("\n");
    expect(describeGitFailure(Object.assign(new Error("x"), { stderr })).stderrTail).toBe(
      "c\nd\ne\nf\ng"
    );
  });

  it("ignores non-numeric codes and non-object input", () => {
    expect(describeGitFailure(Object.assign(new Error("x"), { code: "ENOENT" }))).toEqual({});
    expect(describeGitFailure(null)).toEqual({});
    expect(describeGitFailure("boom")).toEqual({});
  });
});
