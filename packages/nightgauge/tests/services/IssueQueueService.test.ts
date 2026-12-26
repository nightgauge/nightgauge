/**
 * IssueQueueService Tests — IPC Delegation Pattern
 *
 * Tests verify that the rewritten IssueQueueService delegates all operations
 * to the Go backend via IPC and relays queue.changed events.
 *
 * @see Issue #1898 - Consolidate Queue into Go
 */

import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { IssueQueueService } from "../../src/services/IssueQueueService";
import type { QueueCallbacks } from "../../src/types/queue";

// --- Mock IPC client ---

const mockQueueAdd = vi.fn().mockResolvedValue(undefined);
const mockQueueList = vi.fn().mockResolvedValue({
  schema_version: "2.0",
  status: "idle",
  items: [],
  updated_at: new Date().toISOString(),
});
const mockQueueRemove = vi.fn().mockResolvedValue(undefined);
const mockQueueRemoveRemoteRun = vi.fn().mockResolvedValue({ removed: true });
const mockQueueComplete = vi.fn().mockResolvedValue(undefined);
const mockQueueClear = vi.fn().mockResolvedValue(undefined);
const mockQueueDropProcessing = vi.fn().mockResolvedValue({ dropped: 2, kept: 1 });
let mockIpcConnected = true;
const mockQueueDequeueIndependent = vi.fn().mockResolvedValue([]);
const mockQueueEnqueueEpic = vi.fn().mockResolvedValue(undefined);

const eventHandlers = new Map<string, Set<(data: unknown) => void>>();
const mockOn = vi.fn((event: string, handler: (data: unknown) => void) => {
  if (!eventHandlers.has(event)) {
    eventHandlers.set(event, new Set());
  }
  eventHandlers.get(event)!.add(handler);
  return { dispose: () => eventHandlers.get(event)?.delete(handler) };
});

vi.mock("../../src/services/IpcClient", () => ({
  IpcClient: {
    getInstance: () => ({
      queueAdd: mockQueueAdd,
      queueList: mockQueueList,
      queueRemove: mockQueueRemove,
      queueRemoveRemoteRun: mockQueueRemoveRemoteRun,
      queueClear: mockQueueClear,
      queueComplete: mockQueueComplete,
      queueDropProcessing: mockQueueDropProcessing,
      queueDequeueIndependent: mockQueueDequeueIndependent,
      queueEnqueueEpic: mockQueueEnqueueEpic,
      on: mockOn,
      get isConnected() {
        return mockIpcConnected;
      },
    }),
  },
}));

// --- Mock vscode ---

vi.mock("vscode", () => ({
  EventEmitter: class {
    private listeners: Array<(data: any) => void> = [];
    fire(data: any) {
      this.listeners.forEach((l) => l(data));
    }
    event = (listener: (data: any) => void) => {
      this.listeners.push(listener);
      return { dispose: () => {} };
    };
    dispose() {}
  },
  Disposable: class {
    dispose() {}
  },
}));

// --- Mock getRepoIdentity ---

const mockGetRepoIdentity = vi.fn().mockResolvedValue({ owner: "test-owner", repo: "test-repo" });
vi.mock("../../src/utils/configPathResolver", () => ({
  getRepoIdentity: (...args: unknown[]) => mockGetRepoIdentity(...args),
}));

describe("IssueQueueService (IPC delegation)", () => {
  let service: IssueQueueService;

  beforeEach(() => {
    IssueQueueService.resetInstance();
    eventHandlers.clear();
    vi.clearAllMocks();
    service = IssueQueueService.getInstance("/test/workspace");
  });

  afterEach(() => {
    IssueQueueService.resetInstance();
  });

  describe("enqueue()", () => {
    it("delegates to IPC queueAdd with correct params", async () => {
      const result = await service.enqueue(42, "Test issue", ["type:feature"]);

      // Trailing args are priority (unused here), remoteRunId (#4120), the
      // attached flag (#2344), the remote run request's adapter and model
      // (#1656) and the visibility (#2400) — all undefined for a plain
      // enqueue with no repoOverride/runId/pin, which is a team run.
      expect(mockQueueAdd).toHaveBeenCalledWith(
        "test-owner",
        "test-repo",
        42,
        "Test issue",
        ["type:feature"],
        undefined,
        undefined,
        undefined,
        undefined,
        undefined,
        undefined,
        undefined
      );
      expect(result).not.toBeNull();
      expect(result!.issueNumber).toBe(42);
      expect(result!.title).toBe("Test issue");
      expect(result!.status).toBe("pending");
    });

    it("forwards remoteRunId to IPC queueAdd (#4120)", async () => {
      await service.enqueue(42, "Test issue", ["type:feature"], undefined, {
        remoteRunId: "49b2019e-6ab7-4866-935e-235a32765bc7",
      });

      expect(mockQueueAdd).toHaveBeenCalledWith(
        "test-owner",
        "test-repo",
        42,
        "Test issue",
        ["type:feature"],
        undefined,
        "49b2019e-6ab7-4866-935e-235a32765bc7",
        undefined,
        undefined,
        undefined,
        undefined,
        undefined
      );
    });

    it("queues an attached remote run again as attached, and never the flag alone (#2344)", async () => {
      await service.enqueue(42, "Test issue", ["type:feature"], undefined, {
        remoteRunId: "run-attached",
        remoteRunAttached: true,
      });
      expect(mockQueueAdd.mock.calls[0].slice(6)).toEqual([
        "run-attached",
        true,
        undefined,
        undefined,
        undefined,
        undefined,
      ]);

      await service.enqueue(43, "Other issue", [], undefined, { remoteRunAttached: true });
      expect(mockQueueAdd.mock.calls[1].slice(6)).toEqual([
        undefined,
        undefined,
        undefined,
        undefined,
        undefined,
        undefined,
      ]);
    });

    it("forwards a remote run request's adapter and model to IPC queueAdd (#1656)", async () => {
      await service.enqueue(42, "Test issue", ["type:feature"], undefined, {
        remoteRunId: "49b2019e-6ab7-4866-935e-235a32765bc7",
        requestedAdapter: "opencode",
        requestedModel: "lmstudio/qwen/qwen3.8-27b",
      });

      expect(mockQueueAdd).toHaveBeenCalledWith(
        "test-owner",
        "test-repo",
        42,
        "Test issue",
        ["type:feature"],
        undefined,
        "49b2019e-6ab7-4866-935e-235a32765bc7",
        undefined,
        "opencode",
        "lmstudio/qwen/qwen3.8-27b",
        undefined,
        undefined
      );
    });

    it("a private choice reaches the daemon's start request (#2400)", async () => {
      const item = await service.enqueue(42, "Test issue", ["type:feature"], undefined, {
        visibility: "private",
      });

      expect(mockQueueAdd).toHaveBeenCalledTimes(1);
      expect(mockQueueAdd.mock.calls[0][10]).toBe("private");
      expect(item?.visibility).toBe("private");
    });

    it("forwards an autonomous dispatch's open PR to IPC queueAdd (#2541)", async () => {
      const item = await service.enqueue(42, "Test issue", [], undefined, { openPrNumber: 2526 });
      expect(mockQueueAdd.mock.calls[0][11]).toBe(2526);
      expect(item?.openPrNumber).toBe(2526);

      await service.enqueue(43, "Other issue", [], undefined, { openPrNumber: 0 });
      expect(mockQueueAdd.mock.calls[1][11]).toBeUndefined();
    });

    it("a team run names no visibility in the start request (#2400)", async () => {
      await service.enqueue(42, "Test issue", ["type:feature"]);

      expect(mockQueueAdd.mock.calls[0][10]).toBeUndefined();
    });

    it("a private epic reaches queue.enqueueEpic as private (#2400)", async () => {
      await service.enqueue(7, "Epic", ["type:epic"], undefined, { visibility: "private" });

      expect(mockQueueEnqueueEpic).toHaveBeenCalledTimes(1);
      expect(mockQueueEnqueueEpic.mock.calls[0][6]).toBe("private");
    });

    it("returns null when getRepoIdentity fails", async () => {
      mockGetRepoIdentity.mockResolvedValueOnce(null);

      const result = await service.enqueue(42, "Test");

      expect(mockQueueAdd).not.toHaveBeenCalled();
      expect(result).toBeNull();
    });

    it("fires onItemAdded callback", async () => {
      const onItemAdded = vi.fn();
      service.setCallbacks({ onItemAdded });

      await service.enqueue(42, "Test issue");

      expect(onItemAdded).toHaveBeenCalledWith(
        expect.objectContaining({ issueNumber: 42, title: "Test issue" })
      );
    });

    it("routes epic issues to queueEnqueueEpic", async () => {
      await service.enqueue(100, "Epic issue", ["type:epic"]);

      expect(mockQueueEnqueueEpic).toHaveBeenCalledWith(
        "test-owner",
        "test-repo",
        100,
        "Epic issue",
        ["type:epic"],
        undefined,
        undefined
      );
      expect(mockQueueAdd).not.toHaveBeenCalled();
    });

    it("names each eligible sub-issue by repository and number (#2382)", async () => {
      const eligible = [
        { repo: "example-org/platform", number: 21 },
        { repo: "example-org/app", number: 21 },
      ];

      await service.enqueueEpicFiltered(20, "Epic", ["type:epic"], eligible);

      expect(mockQueueEnqueueEpic).toHaveBeenCalledWith(
        "test-owner",
        "test-repo",
        20,
        "Epic",
        ["type:epic"],
        eligible
      );
    });

    it("refuses enqueue when shutdownGuard returns true", async () => {
      service.setShutdownGuard(() => true);

      const result = await service.enqueue(42, "Stop-race", ["type:feature"]);

      expect(result).toBeNull();
      expect(mockQueueAdd).not.toHaveBeenCalled();
      expect(mockQueueEnqueueEpic).not.toHaveBeenCalled();
    });

    it("refuses epic enqueue when shutdownGuard returns true", async () => {
      service.setShutdownGuard(() => true);

      const result = await service.enqueue(100, "Epic during stop", ["type:epic"]);

      expect(result).toBeNull();
      expect(mockQueueEnqueueEpic).not.toHaveBeenCalled();
    });

    it("refuses direct enqueueEpic() when shutdownGuard returns true", async () => {
      service.setShutdownGuard(() => true);

      const result = await service.enqueueEpic(100, "Epic direct", ["type:epic"]);

      expect(result).toBeNull();
      expect(mockQueueEnqueueEpic).not.toHaveBeenCalled();
    });

    it("still enqueues when shutdownGuard returns false", async () => {
      service.setShutdownGuard(() => false);

      const result = await service.enqueue(42, "Normal");

      expect(result).not.toBeNull();
      expect(mockQueueAdd).toHaveBeenCalled();
    });

    it("allows enqueue again after shutdownGuard is cleared (null)", async () => {
      service.setShutdownGuard(() => true);
      expect(await service.enqueue(42, "Blocked")).toBeNull();

      service.setShutdownGuard(null);

      const result = await service.enqueue(42, "Allowed");
      expect(result).not.toBeNull();
      expect(mockQueueAdd).toHaveBeenCalled();
    });

    it("shows blocked warning and cancels if user declines", async () => {
      const onBlockedWarning = vi.fn().mockResolvedValue(false);
      service.setCallbacks({ onBlockedWarning });

      const result = await service.enqueue(
        42,
        "Blocked issue",
        ["type:bug"],
        [
          {
            number: 99,
            title: "Blocker",
            url: "https://github.com/test/99",
            state: "OPEN" as const,
          },
        ]
      );

      expect(onBlockedWarning).toHaveBeenCalled();
      expect(result).toBeNull();
      expect(mockQueueAdd).not.toHaveBeenCalled();
    });
  });

  describe("dequeueIndependent()", () => {
    it("delegates to IPC and returns converted items", async () => {
      mockQueueDequeueIndependent.mockResolvedValueOnce([
        {
          repo: "test-owner/test-repo",
          issueNumber: 42,
          title: "Dequeued item",
          priority: 0,
          status: "pending",
          addedAt: "2026-01-01T00:00:00Z",
          position: 1,
        },
      ]);

      const items = await service.dequeueIndependent(2, [
        { repo: "acme/repo", number: 10 },
        { repo: "acme/repo", number: 20 },
      ]);

      expect(mockQueueDequeueIndependent).toHaveBeenCalledWith(
        2,
        [
          { repo: "acme/repo", number: 10 },
          { repo: "acme/repo", number: 20 },
        ],
        expect.stringMatching(/^dequeue-\d+$/)
      );
      expect(items).toHaveLength(1);
      expect(items[0].issueNumber).toBe(42);
      expect(items[0].title).toBe("Dequeued item");
      expect(items[0].remoteRunId).toBeUndefined();
    });

    // #2344: the slot adopts the platform run id from the item it dequeues.
    it("carries the platform run id an item was queued for", async () => {
      mockQueueDequeueIndependent.mockResolvedValueOnce([
        {
          repo: "acme/api",
          issueNumber: 7,
          title: "Triggered",
          priority: 0,
          status: "processing",
          addedAt: "2026-01-01T00:00:00Z",
          position: 1,
          remoteRunId: "49b2019e-6ab7-4866-935e-235a32765bc7",
        },
      ]);

      const [triggered] = await service.dequeueIndependent(1, []);

      expect(triggered.remoteRunId).toBe("49b2019e-6ab7-4866-935e-235a32765bc7");
      expect(triggered.repoName).toBe("acme/api");
      expect(triggered.remoteRunAttached).toBeUndefined();
    });

    // #2344: a run attached to the operator's item is only detached by a cancel.
    it("carries whether the run was attached to the operator's own item", async () => {
      mockQueueDequeueIndependent.mockResolvedValueOnce([
        {
          repo: "acme/api",
          issueNumber: 8,
          title: "Queued here, then triggered",
          priority: 0,
          status: "processing",
          addedAt: "2026-01-01T00:00:00Z",
          position: 1,
          remoteRunId: "run-attached",
          remoteRunAttached: true,
        },
      ]);

      const [attached] = await service.dequeueIndependent(1, []);

      expect(attached.remoteRunId).toBe("run-attached");
      expect(attached.remoteRunAttached).toBe(true);
    });

    // The slot manager bases a sub-issue on epic/<N>-* only when the epic
    // lives in the sub-issue's own repository (#2377), so the epic's
    // repository must survive the IPC conversion.
    it("carries a sub-issue's epic and the epic's repository", async () => {
      mockQueueDequeueIndependent.mockResolvedValueOnce([
        {
          repo: "acme/app",
          issueNumber: 21,
          title: "Sub-issue",
          priority: 0,
          status: "pending",
          addedAt: "2026-01-01T00:00:00Z",
          position: 1,
          epicNumber: 20,
          epicRepo: "acme/platform",
        },
      ]);

      const [item] = await service.dequeueIndependent(1, []);

      expect(item.repoName).toBe("acme/app");
      expect(item.epicNumber).toBe(20);
      expect(item.epicRepo).toBe("acme/platform");
    });

    it("fires onItemRemoved callback for each dequeued item", async () => {
      const onItemRemoved = vi.fn();
      service.setCallbacks({ onItemRemoved });

      mockQueueDequeueIndependent.mockResolvedValueOnce([
        {
          issueNumber: 1,
          title: "A",
          status: "pending",
          addedAt: "",
          position: 1,
          repo: "",
          priority: 0,
        },
        {
          issueNumber: 2,
          title: "B",
          status: "pending",
          addedAt: "",
          position: 2,
          repo: "",
          priority: 0,
        },
      ]);

      await service.dequeueIndependent(2, []);

      expect(onItemRemoved).toHaveBeenCalledTimes(2);
      expect(onItemRemoved).toHaveBeenCalledWith(1);
      expect(onItemRemoved).toHaveBeenCalledWith(2);
    });
  });

  describe("dequeue()", () => {
    it("delegates to dequeueIndependent(1, [])", async () => {
      mockQueueDequeueIndependent.mockResolvedValueOnce([
        {
          issueNumber: 42,
          title: "Next",
          status: "pending",
          addedAt: "",
          position: 1,
          repo: "",
          priority: 0,
        },
      ]);

      const item = await service.dequeue();

      expect(mockQueueDequeueIndependent).toHaveBeenCalledWith(
        1,
        [],
        expect.stringMatching(/^dequeue-\d+$/)
      );
      expect(item).not.toBeNull();
      expect(item!.issueNumber).toBe(42);
    });

    it("returns null when queue is empty", async () => {
      mockQueueDequeueIndependent.mockResolvedValueOnce([]);

      const item = await service.dequeue();

      expect(item).toBeNull();
    });
  });

  describe("removeRemoteRun()", () => {
    // #2344: a cancel before the slot opens removes only that run's item.
    it("removes the queued item of one remote run and says whether it did", async () => {
      expect(await service.removeRemoteRun("run-1")).toBe(true);
      expect(mockQueueRemoveRemoteRun).toHaveBeenCalledWith("run-1");
      expect(mockQueueRemove).not.toHaveBeenCalled();

      mockQueueRemoveRemoteRun.mockResolvedValueOnce({ removed: false });
      expect(await service.removeRemoteRun("run-2")).toBe(false);
    });
  });

  describe("remove()", () => {
    it("delegates to IPC queueRemove", async () => {
      const result = await service.remove(42);

      expect(mockQueueRemove).toHaveBeenCalledWith(42, undefined);
      expect(result).toBe(true);
    });

    it("scopes the removal to a repository when given one (#2382)", async () => {
      await service.remove(21, "example-org/platform");

      expect(mockQueueRemove).toHaveBeenCalledWith(21, "example-org/platform");
    });

    it("fires onItemRemoved callback", async () => {
      const onItemRemoved = vi.fn();
      service.setCallbacks({ onItemRemoved });

      await service.remove(42);

      expect(onItemRemoved).toHaveBeenCalledWith(42);
    });
  });

  // #2382: example-org/platform#20 and example-org/app#20 are different
  // epics, and each has a queued sub-issue #21.
  describe("drainEpicItems()", () => {
    const queued = (repo: string, epicRepo: string) => ({
      repo,
      issueNumber: 21,
      title: `${repo}#21`,
      position: 1,
      status: "pending",
      addedAt: new Date().toISOString(),
      epicNumber: 20,
      epicRepo,
    });

    it("drains only the named repository's epic, removing each item by repository", async () => {
      mockQueueList.mockResolvedValueOnce({
        schema_version: "2.0",
        status: "idle",
        items: [
          queued("example-org/platform", "example-org/platform"),
          queued("example-org/app", "example-org/app"),
        ],
        updated_at: new Date().toISOString(),
      });

      const drained = await service.drainEpicItems({
        repo: "Example-Org/Platform",
        number: 20,
      });

      expect(drained.map((d) => d.repoName)).toEqual(["example-org/platform"]);
      expect(mockQueueRemove).toHaveBeenCalledTimes(1);
      expect(mockQueueRemove).toHaveBeenCalledWith(21, "example-org/platform");
    });

    it("drains a single-repository epic as before", async () => {
      mockQueueList.mockResolvedValueOnce({
        schema_version: "2.0",
        status: "idle",
        items: [queued("example-org/app", "example-org/app")],
        updated_at: new Date().toISOString(),
      });

      const drained = await service.drainEpicItems({ repo: "example-org/app", number: 20 });

      expect(drained).toHaveLength(1);
      expect(mockQueueRemove).toHaveBeenCalledWith(21, "example-org/app");
    });
  });

  // #2382: a failure of example-org/platform#21 blocks only what
  // platform#21 blocks, not what example-org/app#21 blocks.
  describe("drainBlockedSuccessors()", () => {
    const blockedItem = (n: number, repo: string, blocker: { number: number; repo?: string }) => ({
      repo,
      issueNumber: n,
      title: `${repo}#${n}`,
      position: 1,
      status: "pending",
      addedAt: new Date().toISOString(),
      blockedBy: [{ ...blocker, title: "blocker", state: "OPEN" }],
    });

    it("drains only the items the failed repository's issue blocks", async () => {
      mockQueueList.mockResolvedValueOnce({
        schema_version: "2.0",
        status: "idle",
        items: [
          // Blocked by platform#21 (no repository: the item's own).
          blockedItem(22, "example-org/platform", { number: 21 }),
          // Blocked by platform#21, named across repositories.
          blockedItem(40, "example-org/app", { number: 21, repo: "example-org/platform" }),
          // Blocked by app#21: a different issue.
          blockedItem(23, "example-org/app", { number: 21 }),
        ],
        updated_at: new Date().toISOString(),
      });

      const drained = await service.drainBlockedSuccessors(21, "example-org/platform");

      expect(drained.map((d) => `${d.repoName}#${d.issueNumber}`)).toEqual([
        "example-org/platform#22",
        "example-org/app#40",
      ]);
      expect(mockQueueRemove).toHaveBeenCalledWith(22, "example-org/platform");
      expect(mockQueueRemove).toHaveBeenCalledWith(40, "example-org/app");
      expect(mockQueueRemove).toHaveBeenCalledTimes(2);
    });
  });

  describe("complete()", () => {
    it("forwards a funding hold, and nothing extra without one (#4245)", async () => {
      await service.complete("o/r", 7, true);
      expect(mockQueueComplete).toHaveBeenLastCalledWith("o/r", 7, true);
      await service.complete("o/r", 7);
      expect(mockQueueComplete).toHaveBeenLastCalledWith("o/r", 7);
    });
  });

  describe("clear()", () => {
    it("delegates to IPC queueClear", async () => {
      await service.clear();

      expect(mockQueueClear).toHaveBeenCalled();
    });

    it("fires onQueueCleared callback", async () => {
      const onQueueCleared = vi.fn();
      service.setCallbacks({ onQueueCleared });

      await service.clear();

      expect(onQueueCleared).toHaveBeenCalled();
    });
  });

  describe("dropProcessing()", () => {
    // #2396: a window reload removes the items of the runs that end, hands
    // the dispatches not begun back to waiting, and keeps every waiting item,
    // so it neither clears the queue nor tells anyone it did.
    afterEach(() => {
      mockIpcConnected = true;
    });

    it("sends the hand-back over IPC, never clears, and fires no callback", async () => {
      const onQueueCleared = vi.fn();
      const onItemRemoved = vi.fn();
      service.setCallbacks({ onQueueCleared, onItemRemoved });
      const handBack = [{ repo: "o/r", issueNumber: 7, remoteRunId: "run-7" }];

      expect(await service.dropProcessing(handBack)).toEqual({ dropped: 2, kept: 1 });

      expect(mockQueueDropProcessing).toHaveBeenCalledWith(handBack, []);
      expect(mockQueueClear).not.toHaveBeenCalled();
      expect(onQueueCleared).not.toHaveBeenCalled();
      expect(onItemRemoved).not.toHaveBeenCalled();
    });

    it("names the dequeue whose answer has not arrived, and only that one", async () => {
      let answer!: (items: unknown[]) => void;
      mockQueueDequeueIndependent.mockReturnValueOnce(new Promise((resolve) => (answer = resolve)));
      const dequeue = service.dequeueIndependent(2, []);
      const dispatch = mockQueueDequeueIndependent.mock.calls.at(-1)?.[2];
      expect(dispatch).toMatch(/^dequeue-\d+$/);

      await service.dropProcessing();
      expect(mockQueueDropProcessing).toHaveBeenLastCalledWith([], [dispatch]);

      answer([]);
      await dequeue;
      await service.dropProcessing();
      expect(mockQueueDropProcessing).toHaveBeenLastCalledWith([], []);
    });

    it("never starts a daemon on the way out", async () => {
      mockIpcConnected = false;
      expect(await service.dropProcessing()).toEqual({ dropped: 0, kept: 0 });
      expect(mockQueueDropProcessing).not.toHaveBeenCalled();
    });
  });

  describe("getQueue()", () => {
    it("delegates to IPC queueList and converts state", async () => {
      mockQueueList.mockResolvedValueOnce({
        schema_version: "2.0",
        status: "waiting",
        items: [
          {
            repo: "test-owner/test-repo",
            issueNumber: 42,
            title: "Item",
            priority: 0,
            status: "pending",
            addedAt: "2026-01-01T00:00:00Z",
            position: 1,
          },
        ],
        updated_at: "2026-01-01T00:00:00Z",
      });

      const state = await service.getQueue();

      expect(state).not.toBeNull();
      expect(state!.schema_version).toBe("2.0");
      expect(state!.status).toBe("waiting");
      expect(state!.items).toHaveLength(1);
      expect(state!.items[0].issueNumber).toBe(42);
    });
  });

  describe("getQueueLength()", () => {
    it("returns item count from IPC", async () => {
      mockQueueList.mockResolvedValueOnce({
        schema_version: "2.0",
        status: "waiting",
        items: [
          {
            issueNumber: 1,
            title: "A",
            status: "pending",
            addedAt: "",
            position: 1,
            repo: "",
            priority: 0,
          },
          {
            issueNumber: 2,
            title: "B",
            status: "pending",
            addedAt: "",
            position: 2,
            repo: "",
            priority: 0,
          },
        ],
        updated_at: "",
      });

      const length = await service.getQueueLength();

      expect(length).toBe(2);
    });
  });

  describe("isQueued()", () => {
    it("returns true when issue is in queue", async () => {
      mockQueueList.mockResolvedValueOnce({
        schema_version: "2.0",
        status: "waiting",
        items: [
          {
            issueNumber: 42,
            title: "A",
            status: "pending",
            addedAt: "",
            position: 1,
            repo: "",
            priority: 0,
          },
        ],
        updated_at: "",
      });

      expect(await service.isQueued(42)).toBe(true);
    });

    it("returns false when issue is not in queue", async () => {
      mockQueueList.mockResolvedValueOnce({
        schema_version: "2.0",
        status: "idle",
        items: [],
        updated_at: "",
      });

      expect(await service.isQueued(42)).toBe(false);
    });
  });

  describe("queue.changed event relay", () => {
    it("fires onQueueChanged when IPC emits queue.changed", async () => {
      const listener = vi.fn();
      service.onQueueChanged(listener);

      // Simulate IPC event
      const handlers = eventHandlers.get("queue.changed");
      expect(handlers).toBeDefined();
      expect(handlers!.size).toBeGreaterThan(0);

      const ipcState = {
        schema_version: "2.0",
        status: "waiting",
        items: [
          {
            repo: "x/y",
            issueNumber: 42,
            title: "Changed",
            priority: 0,
            status: "pending",
            addedAt: "2026-01-01T00:00:00Z",
            position: 1,
          },
        ],
        updated_at: "2026-01-01T00:00:00Z",
      };

      for (const handler of handlers!) {
        handler(ipcState);
      }

      expect(listener).toHaveBeenCalledTimes(1);
      const firedState = listener.mock.calls[0][0];
      expect(firedState.schema_version).toBe("2.0");
      expect(firedState.items).toHaveLength(1);
      expect(firedState.items[0].issueNumber).toBe(42);
    });
  });

  describe("enqueueEpic()", () => {
    it("delegates to IPC queueEnqueueEpic", async () => {
      const result = await service.enqueueEpic(100, "Epic", ["type:epic"]);

      expect(mockQueueEnqueueEpic).toHaveBeenCalledWith(
        "test-owner",
        "test-repo",
        100,
        "Epic",
        ["type:epic"],
        undefined,
        undefined
      );
      expect(result).not.toBeNull();
      expect(result!.issueNumber).toBe(100);
    });
  });

  describe("getConfig() / setConfig()", () => {
    it("returns default config", () => {
      const config = service.getConfig();
      expect(config.maxQueueSize).toBe(20);
      expect(config.autoStart).toBe(true);
      expect(config.autoStartDelay).toBe(2000);
    });

    it("merges config updates", () => {
      service.setConfig({ autoStartDelay: 5000 });
      const config = service.getConfig();
      expect(config.autoStartDelay).toBe(5000);
      expect(config.autoStart).toBe(true);
    });
  });

  describe("singleton pattern", () => {
    it("returns same instance on multiple calls", () => {
      const instance1 = IssueQueueService.getInstance("/test/workspace");
      const instance2 = IssueQueueService.getInstance("/test/workspace");
      expect(instance1).toBe(instance2);
    });

    it("resets instance correctly", () => {
      const instance1 = IssueQueueService.getInstance("/test/workspace");
      IssueQueueService.resetInstance();
      const instance2 = IssueQueueService.getInstance("/test/workspace");
      expect(instance1).not.toBe(instance2);
    });
  });
});
