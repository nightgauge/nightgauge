/**
 * Behavior tests for ConcurrentPipelineManager
 *
 * Unlike ConcurrentPipelineManager.test.ts which verifies mock calls,
 * these tests verify actual behavioral outcomes:
 * - Slot filling respects maxConcurrent limits
 * - Slot completion triggers auto-fill from queue
 * - Failed slots don't block remaining slots
 * - Abort stops all running slots
 * - pauseFilling/resumeFilling controls queue consumption
 *
 * @see Issue #2230 - Test suite audit
 * @see Issue #1621 - Git worktree-based concurrent pipeline execution
 */

import { describe, it, expect, vi, beforeEach } from "vitest";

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
  window: {
    showErrorMessage: vi.fn().mockResolvedValue(undefined),
    showWarningMessage: vi.fn().mockResolvedValue(undefined),
    showInformationMessage: vi.fn().mockResolvedValue(undefined),
  },
  commands: {
    executeCommand: vi.fn().mockResolvedValue(undefined),
  },
  env: {
    openExternal: vi.fn().mockResolvedValue(true),
  },
  Uri: {
    parse: vi.fn((s: string) => ({ toString: () => s })),
  },
}));

// Mock WorktreeManager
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
    };
  }),
}));

// Slot start looks up preserved work with a real `git` process per slot, whose
// spawn time grows with host load (#4530).
vi.mock("../../src/utils/preservedWip", () => ({
  listPreservedWip: async () => [],
  describePreservedWip: () => "",
}));

// Mock nightgaugeConfig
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

import { ConcurrentPipelineManager } from "../../src/services/ConcurrentPipelineManager";
import { fakeCloneLayout } from "../helpers/cloneLayout";
import { nextCall } from "../helpers/nextCall";
import type { QueueItem as QueueItemType } from "../../src/types/queue";

// Per-clone data resolves under the git directory (ADR-024 § 7); map the
// fake roots (and their worktrees) to a clone without running git.
beforeEach(() => {
  fakeCloneLayout("/test-repo");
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
  epicOrder?: number;
  repoName?: string;
  epicNumber?: number;
  epicRepo?: string;
}

function makeQueueItem(issueNumber: number, title = `Issue #${issueNumber}`): QueueItem {
  return {
    issueNumber,
    title,
    position: 1,
    status: "pending",
    addedAt: new Date().toISOString(),
  };
}

/**
 * Creates a mock orchestrator factory with per-issue deferred promises.
 * Each issue gets its own resolve function so tests can complete them
 * independently.
 */
function createControllableFactory() {
  const resolvers = new Map<number, (result: any) => void>();
  const rejecters = new Map<number, (error: Error) => void>();
  const orchestrators = new Map<number, any>();
  const stateServices = new Map<number, any>();
  const runStarts = new Map<number, Promise<void>>();

  const factory = vi.fn().mockImplementation((_workDir: string, issueNumber: number) => {
    const promise = new Promise((resolve, reject) => {
      resolvers.set(issueNumber, resolve);
      rejecters.set(issueNumber, reject);
    });
    let markStarted!: () => void;
    runStarts.set(issueNumber, new Promise<void>((resolve) => (markStarted = resolve)));

    const orchestrator = {
      setWorktreeOverride: vi.fn(),
      setRunRepoRoot: vi.fn(),
      setRepoOverride: vi.fn(),
      setUnattended: vi.fn(),
      // ADR-017 step 3 (#370): the slot resolves its repo through the
      // orchestrator when the queue item and the workspace manifest cannot
      // name one, BEFORE beginRun installs the identity.
      resolveRunRepoSlug: vi.fn().mockResolvedValue("nightgauge/nightgauge"),
      runPipeline: vi.fn(() => {
        markStarted();
        return promise;
      }),
      stop: vi.fn(),
      dispose: vi.fn(),
    };
    orchestrators.set(issueNumber, orchestrator);

    const stateService = {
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
    };
    stateServices.set(issueNumber, stateService);

    return { orchestrator, stateService };
  });

  return {
    factory,
    /** Complete a specific issue's pipeline */
    completeIssue: (issueNumber: number, result?: any) =>
      resolvers.get(issueNumber)?.(
        result ?? {
          success: true,
          completedStages: ["issue-pickup", "feature-planning", "feature-dev"],
          skippedStages: [],
          deferredStages: [],
          totalDurationMs: 30000,
        }
      ),
    /** Fail a specific issue's pipeline */
    failIssue: (issueNumber: number, result?: any) =>
      resolvers.get(issueNumber)?.(
        result ?? {
          success: false,
          completedStages: ["issue-pickup"],
          skippedStages: [],
          deferredStages: [],
          failedStage: "feature-dev",
          totalDurationMs: 10000,
        }
      ),
    /** Resolves once the issue's runPipeline is called; its slot must be started. */
    runStarted: (issueNumber: number) => runStarts.get(issueNumber),
    getOrchestrator: (issueNumber: number) => orchestrators.get(issueNumber),
    getStateService: (issueNumber: number) => stateServices.get(issueNumber),
  };
}

function createMockQueueService() {
  return {
    dequeueIndependent: vi.fn().mockResolvedValue([]),
    updateActiveSlots: vi.fn().mockResolvedValue(undefined),
    drainBlockedSuccessors: vi.fn().mockResolvedValue([]),
    drainEpicItems: vi.fn().mockResolvedValue([]),
    enqueue: vi.fn().mockResolvedValue(null),
    clear: vi.fn().mockResolvedValue(undefined),
    getQueue: vi.fn().mockResolvedValue({ items: [], status: "idle" }),
  };
}

function createMockLogger() {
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

describe("ConcurrentPipelineManager — behavioral tests", () => {
  let mockQueue: ReturnType<typeof createMockQueueService>;
  let controllable: ReturnType<typeof createControllableFactory>;
  let mockLogger: ReturnType<typeof createMockLogger>;

  beforeEach(() => {
    mockQueue = createMockQueueService();
    controllable = createControllableFactory();
    mockLogger = createMockLogger();
  });

  describe("slot filling respects maxConcurrent", () => {
    it("fills up to maxConcurrent=2 and no more", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 2 }
      );

      // Queue has 3 items but only 2 slots available
      mockQueue.dequeueIndependent.mockResolvedValueOnce([makeQueueItem(10), makeQueueItem(20)]);

      const filled = await manager.fillSlots();

      expect(filled).toBe(2);
      expect(manager.activeSlotCount).toBe(2);
      expect(manager.availableSlotCount).toBe(0);
      expect(manager.isRunning(10)).toBe(true);
      expect(manager.isRunning(20)).toBe(true);
    });

    it("does not start new slots when at capacity", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 1 }
      );

      mockQueue.dequeueIndependent.mockResolvedValueOnce([makeQueueItem(10)]);
      await manager.fillSlots();

      expect(manager.activeSlotCount).toBe(1);
      expect(manager.availableSlotCount).toBe(0);

      // Second fill: even if dequeueIndependent returns items,
      // no new slots should be created because we're at capacity
      mockQueue.dequeueIndependent.mockResolvedValue([]);
      const filled2 = await manager.fillSlots();
      expect(filled2).toBe(0);

      // Still only 1 active slot
      expect(manager.activeSlotCount).toBe(1);
    });
  });

  describe("slot completion triggers auto-fill", () => {
    it("completes a slot and auto-fills from queue", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 2 }
      );

      // Initial fill: 2 slots
      mockQueue.dequeueIndependent.mockResolvedValueOnce([makeQueueItem(10), makeQueueItem(20)]);
      await manager.fillSlots();
      expect(manager.activeSlotCount).toBe(2);

      // When issue 10 completes, fillSlots is called automatically in the
      // finally block of runSlotPipeline. Set up queue to return issue 30.
      mockQueue.dequeueIndependent.mockResolvedValue([makeQueueItem(30)]);

      controllable.completeIssue(10);
      // Await slot 10's whole lifecycle, cleanup and refill included.
      await manager.settleForTest(10);
      expect(manager.isRunning(10)).toBe(false);

      // Issue 10 completed and was cleaned up
      expect(manager.isRunning(10)).toBe(false);
      // Issue 20 is still running (its promise hasn't resolved)
      expect(manager.isRunning(20)).toBe(true);
    });
  });

  describe("failed slot does not block others", () => {
    it("other slots continue when one fails", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 2 }
      );

      mockQueue.dequeueIndependent.mockResolvedValueOnce([makeQueueItem(10), makeQueueItem(20)]);
      mockQueue.dequeueIndependent.mockResolvedValue([]);
      await manager.fillSlots();

      expect(manager.activeSlotCount).toBe(2);

      // Fail issue 10
      controllable.failIssue(10);

      // Await slot 10's whole lifecycle, cleanup and queue halt included.
      await manager.settleForTest(10);
      expect(manager.isRunning(10)).toBe(false);

      // Issue 20 should still be running
      expect(manager.isRunning(20)).toBe(true);
      // Issue 10 should be cleaned up
      expect(manager.isRunning(10)).toBe(false);
    });

    it("drains blocked successors when a slot fails", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 2 }
      );

      mockQueue.dequeueIndependent.mockResolvedValueOnce([
        { ...makeQueueItem(10), epicOrder: 0, repoName: "example-org/platform" },
      ]);
      mockQueue.dequeueIndependent.mockResolvedValue([]);
      await manager.fillSlots();

      // Not settleForTest(10): with a repository named, the halt that follows the
      // drain asks the forge with real `gh` calls.
      const drained = nextCall(mockQueue.drainBlockedSuccessors);
      controllable.failIssue(10);
      await drained;
      // The failed issue is named by its repository too (#2382).
      expect(mockQueue.drainBlockedSuccessors).toHaveBeenCalledWith(10, "example-org/platform");
    });

    // #2382: example-org/platform#20 and example-org/app#20 are different
    // epics, each with a running sub-issue.
    it("stops and counts only the named repository's epic", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 2 }
      );
      const sub = (n: number, repo: string): QueueItem => ({
        ...makeQueueItem(n),
        repoName: repo,
        epicNumber: 20,
        epicRepo: repo,
      });
      mockQueue.dequeueIndependent.mockResolvedValueOnce([
        sub(21, "example-org/platform"),
        sub(31, "example-org/app"),
      ]);
      mockQueue.dequeueIndependent.mockResolvedValue([]);
      await manager.fillSlots();

      const platform = { repo: "Example-Org/Platform", number: 20 };
      const app = { repo: "example-org/app", number: 20 };
      expect(manager.getSlotsByEpic(platform).map((s) => s.issueNumber)).toEqual([21]);
      expect(manager.getSlotsByEpic(app).map((s) => s.issueNumber)).toEqual([31]);
      expect(manager.getActiveSlots().map((s) => s.epicRepo)).toEqual([
        "example-org/platform",
        "example-org/app",
      ]);

      // epic_total: a queued sub-issue of each epic, plus the running one.
      const queued = [sub(22, "example-org/platform"), sub(32, "example-org/app")];
      expect(manager.epicTotal(queued as QueueItemType[], platform)).toBe(2);

      const stopped = await manager.abortEpic(platform);
      expect(stopped).toBe(1);
      expect(mockQueue.drainEpicItems).toHaveBeenCalledWith(platform);
      expect(manager.isRunning(31)).toBe(true);
    });

    // @see Issue #2967 — Pipeline failures must not silently auto-continue the queue
    it("clears pending queue items when a slot fails", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 2 }
      );

      mockQueue.dequeueIndependent.mockResolvedValueOnce([makeQueueItem(10)]);
      mockQueue.dequeueIndependent.mockResolvedValue([]);
      // Simulate the queue still having pending work behind the running slot
      mockQueue.getQueue.mockResolvedValue({
        items: [makeQueueItem(20), makeQueueItem(30)],
        status: "processing",
      });

      await manager.fillSlots();
      expect(mockQueue.clear).not.toHaveBeenCalled();

      controllable.failIssue(10);
      await manager.settleForTest(10);
      expect(mockQueue.clear).toHaveBeenCalledTimes(1);
    });

    it("does not auto-continue the queue after a slot failure", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 2 }
      );

      mockQueue.dequeueIndependent.mockResolvedValueOnce([makeQueueItem(10)]);
      mockQueue.dequeueIndependent.mockResolvedValue([]);
      mockQueue.getQueue.mockResolvedValue({
        items: [makeQueueItem(20)],
        status: "processing",
      });

      await manager.fillSlots();

      // Baseline: the initial fillSlots has already called dequeueIndependent once.
      const dequeueCallsBeforeFailure = mockQueue.dequeueIndependent.mock.calls.length;

      controllable.failIssue(10);
      // Pure-negative assertion: await the full lifecycle (no observable
      // positive signal on the halt path), then assert dequeue was not called.
      await manager.settleForTest(10);

      // Critical: the post-cleanup code path must NOT call dequeueIndependent.
      expect(mockQueue.dequeueIndependent.mock.calls.length).toBe(dequeueCallsBeforeFailure);
    });

    it("continues auto-fill on successful completion", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 2 }
      );

      mockQueue.dequeueIndependent.mockResolvedValueOnce([makeQueueItem(10)]);
      mockQueue.dequeueIndependent.mockResolvedValue([]);

      await manager.fillSlots();

      const dequeueCallsBeforeCompletion = mockQueue.dequeueIndependent.mock.calls.length;

      controllable.completeIssue(10);
      await manager.settleForTest(10);
      expect(mockQueue.dequeueIndependent.mock.calls.length).toBeGreaterThan(
        dequeueCallsBeforeCompletion
      );

      // Success path SHOULD re-fill — dequeueIndependent is called again.
      expect(mockQueue.dequeueIndependent.mock.calls.length).toBeGreaterThan(
        dequeueCallsBeforeCompletion
      );
      // And the queue must NOT be cleared on success.
      expect(mockQueue.clear).not.toHaveBeenCalled();
    });
  });

  describe("abort behavior", () => {
    it("abortSlot stops specific issue and frees the slot", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 2 }
      );

      mockQueue.dequeueIndependent.mockResolvedValueOnce([makeQueueItem(10), makeQueueItem(20)]);
      mockQueue.dequeueIndependent.mockResolvedValue([]);
      await manager.fillSlots();

      const orch10 = controllable.getOrchestrator(10);
      const stopped = nextCall(orch10!.stop);
      const result = manager.abortSlot(10);
      expect(result).toBe(true);

      // stop() should have been called on issue 10's orchestrator
      await stopped;
      expect(orch10!.stop).toHaveBeenCalled();

      // aborting non-existent slot returns false
      expect(manager.abortSlot(999)).toBe(false);
    });
  });

  describe("pauseFilling and resumeFilling", () => {
    it("paused manager does not fill new slots", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 2 }
      );

      manager.pauseFilling();

      mockQueue.dequeueIndependent.mockResolvedValue([makeQueueItem(10)]);
      const filled = await manager.fillSlots();

      // Should not fill when paused
      expect(filled).toBe(0);
    });

    it("resumed manager fills slots again", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 2 }
      );

      manager.pauseFilling();

      mockQueue.dequeueIndependent.mockResolvedValue([makeQueueItem(10)]);
      const filled1 = await manager.fillSlots();
      expect(filled1).toBe(0);

      manager.resumeFilling();

      mockQueue.dequeueIndependent.mockResolvedValue([makeQueueItem(20)]);
      const filled2 = await manager.fillSlots();
      expect(filled2).toBe(1);
    });

    it("resets shutdown guard after last slot drains on stop-after-current", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 2 }
      );

      // Start an issue, then call pauseFilling (simulating "stop after current")
      mockQueue.dequeueIndependent.mockResolvedValueOnce([makeQueueItem(42)]).mockResolvedValue([]);
      await manager.fillSlots();
      expect(manager.activeSlotCount).toBe(1);

      manager.pauseFilling();
      expect(manager.isShutdownInProgress).toBe(true);

      // Complete the running issue successfully
      controllable.completeIssue(42);

      // Deterministically await the slot completion handler.
      await manager.settleForTest(42);
      expect(manager.isShutdownInProgress).toBe(false);
      expect(manager.activeSlotCount).toBe(0);
    });
  });

  describe("onSlotsChanged event", () => {
    it("fires when slots are added", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 2 }
      );

      const slotChanges: any[][] = [];
      manager.onSlotsChanged((slots: any[]) => slotChanges.push([...slots]));

      mockQueue.dequeueIndependent.mockResolvedValue([makeQueueItem(42)]);
      await manager.fillSlots();

      // At least one change event should have fired with the new slot
      expect(slotChanges.length).toBeGreaterThanOrEqual(1);
      const lastChange = slotChanges[slotChanges.length - 1];
      expect(lastChange.some((s: any) => s.issueNumber === 42)).toBe(true);
    });
  });

  describe("callbacks", () => {
    it("fires onSlotCompleted when a slot finishes successfully", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 2 }
      );

      const completions: Array<{
        slotIndex: number;
        issueNumber: number;
        success: boolean;
      }> = [];
      manager.setCallbacks({
        onSlotCompleted: (slotIndex, issueNumber, result) => {
          completions.push({
            slotIndex,
            issueNumber,
            success: result.success,
          });
        },
      });

      mockQueue.dequeueIndependent.mockResolvedValueOnce([makeQueueItem(42)]);
      mockQueue.dequeueIndependent.mockResolvedValue([]);
      await manager.fillSlots();

      controllable.completeIssue(42);
      await manager.waitForAll();

      expect(completions).toHaveLength(1);
      expect(completions[0].issueNumber).toBe(42);
      expect(completions[0].success).toBe(true);
    });

    it("fires onSlotFailed when a slot fails", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 2 }
      );

      const failures: Array<{ issueNumber: number }> = [];
      manager.setCallbacks({
        onSlotFailed: (_slotIndex, issueNumber) => {
          failures.push({ issueNumber });
        },
      });

      mockQueue.dequeueIndependent.mockResolvedValueOnce([makeQueueItem(99)]);
      mockQueue.dequeueIndependent.mockResolvedValue([]);
      await manager.fillSlots();

      controllable.failIssue(99);
      await manager.waitForAll();

      expect(failures).toHaveLength(1);
      expect(failures[0].issueNumber).toBe(99);
    });

    it("fires onAllComplete when last slot finishes and queue is empty", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 2 }
      );

      let allCompleteFired = false;
      manager.setCallbacks({
        onAllComplete: () => {
          allCompleteFired = true;
        },
      });

      mockQueue.dequeueIndependent.mockResolvedValueOnce([makeQueueItem(10)]);
      mockQueue.dequeueIndependent.mockResolvedValue([]);
      await manager.fillSlots();

      controllable.completeIssue(10);
      await manager.waitForAll();

      expect(allCompleteFired).toBe(true);
    });
  });

  describe("getSlotStateService returns per-slot service", () => {
    it("each slot gets its own stateService from the factory", async () => {
      const manager = new ConcurrentPipelineManager(
        "/test-repo",
        mockQueue as any,
        controllable.factory,
        mockLogger as any,
        { maxConcurrent: 2 }
      );

      mockQueue.dequeueIndependent.mockResolvedValue([makeQueueItem(10), makeQueueItem(20)]);
      await manager.fillSlots();

      const svc0 = manager.getSlotStateService(0);
      const svc1 = manager.getSlotStateService(1);

      expect(svc0).toBeDefined();
      expect(svc1).toBeDefined();
      // Each slot should have its own state service (not shared)
      expect(svc0).not.toBe(svc1);
    });
  });

  describe("worktree creation failure and re-enqueue", () => {
    it(
      "sets fillAgain when startSlot fails so re-enqueued items are retried",
      { timeout: 15000 },
      async () => {
        // Override WorktreeManager.create to fail for issue 20
        const { WorktreeManager } = await import("../../src/utils/WorktreeManager");
        const WTMock = vi.mocked(WorktreeManager);

        WTMock.mockImplementation(function () {
          return {
            create: vi.fn().mockImplementation((issueNumber: number, branchName: string) => {
              if (issueNumber === 20) {
                return Promise.reject(
                  new Error("could not lock config file .git/config: File exists")
                );
              }
              return Promise.resolve({
                path: `/test-repo/.worktrees/issue-${issueNumber}`,
                branch: branchName,
                issueNumber,
                exists: true,
              });
            }),
            cleanup: vi.fn().mockResolvedValue(undefined),
            cleanupOrphans: vi.fn().mockResolvedValue(0),
            cleanupAll: vi.fn().mockResolvedValue(undefined),
            listActive: vi.fn().mockResolvedValue([]),
            getRepoRoot: vi.fn().mockReturnValue("/test-repo"),
            getWorktreePath: vi
              .fn()
              .mockImplementation((n: number) => `/test-repo/.worktrees/issue-${n}`),
          } as any;
        });

        const manager = new ConcurrentPipelineManager(
          "/test-repo",
          mockQueue as any,
          controllable.factory,
          mockLogger as any,
          { maxConcurrent: 3 }
        );

        // First dequeue: return issues 10 and 20
        mockQueue.dequeueIndependent.mockResolvedValueOnce([makeQueueItem(10), makeQueueItem(20)]);
        // Second dequeue (after fillAgain triggers): return issue 20 again
        mockQueue.dequeueIndependent.mockResolvedValueOnce([makeQueueItem(20)]);
        // Third dequeue: empty
        mockQueue.dequeueIndependent.mockResolvedValue([]);

        await manager.fillSlots();

        // Issue 10 should be running (create succeeded)
        expect(manager.isRunning(10)).toBe(true);

        // Enqueue should have been called to re-enqueue the failed item
        expect(mockQueue.enqueue).toHaveBeenCalledWith(20, "Issue #20", undefined, undefined, {});

        // dequeueIndependent should have been called at least twice:
        // once for initial batch, once for fillAgain after re-enqueue
        expect(mockQueue.dequeueIndependent.mock.calls.length).toBeGreaterThanOrEqual(2);
      }
    );
  });
});

// #1656: a remote run request's pin rides on the dequeued queue item and is
// handed to the slot's orchestrator, which dispatches every stage on it. An
// item without one hands over nothing.
describe("ConcurrentPipelineManager — remote run request pin (#1656)", () => {
  it("passes the dequeued item's requested pin to runPipeline, and none for an unpinned item", async () => {
    const mockQueue = createMockQueueService();
    const controllable = createControllableFactory();
    const manager = new ConcurrentPipelineManager(
      "/test-repo",
      mockQueue as any,
      controllable.factory,
      createMockLogger() as any,
      { maxConcurrent: 2 }
    );
    mockQueue.dequeueIndependent.mockResolvedValueOnce([
      {
        ...makeQueueItem(1656),
        requestedAdapter: "opencode",
        requestedModel: "lmstudio/qwen/qwen3.8-27b",
      },
      makeQueueItem(1657),
    ]);

    await manager.fillSlots();
    await Promise.all([controllable.runStarted(1656), controllable.runStarted(1657)]);
    expect(controllable.getOrchestrator(1656)?.runPipeline).toHaveBeenCalledTimes(1);
    expect(controllable.getOrchestrator(1657)?.runPipeline).toHaveBeenCalledTimes(1);

    const pinned = controllable.getOrchestrator(1656).runPipeline.mock.calls[0];
    expect(pinned[0]).toBe(1656);
    expect(pinned[3]).toEqual({ adapter: "opencode", model: "lmstudio/qwen/qwen3.8-27b" });
    expect(controllable.getOrchestrator(1657).runPipeline.mock.calls[0][3]).toBeUndefined();
  });

  it("begins a triggered run with the trigger's platform run id, and an untriggered one without", async () => {
    const mockQueue = createMockQueueService();
    const controllable = createControllableFactory();
    const manager = new ConcurrentPipelineManager(
      "/test-repo",
      mockQueue as any,
      controllable.factory,
      createMockLogger() as any,
      { maxConcurrent: 2 }
    );
    // The queued item carries the trigger's run id, and the slot adopts it
    // from there (#2344).
    mockQueue.dequeueIndependent.mockResolvedValueOnce([
      { ...makeQueueItem(1658), remoteRunId: "platform-run-1658" },
      makeQueueItem(1659),
    ]);

    await manager.fillSlots();
    // fillSlots awaits each slot's start, and beginRun is part of it.
    expect(controllable.getStateService(1658)?.beginRun).toHaveBeenCalledTimes(1);
    expect(controllable.getStateService(1659)?.beginRun).toHaveBeenCalledTimes(1);
    expect(controllable.getStateService(1658).beginRun.mock.calls[0][3]).toBe("platform-run-1658");
    expect(controllable.getStateService(1659).beginRun.mock.calls[0][3]).toBeUndefined();
  });
});
