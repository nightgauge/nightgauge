/**
 * #3444: When a pipeline slot fails due to an ENVIRONMENTAL terminal kind
 * (rate-limit-quota-exhausted, stream idle timeout, network unavailable),
 * haltQueueOnSlotFailure must skip the queue-clear + autonomous-pause + modal.
 *
 * The autonomous scheduler already auto-recovers from these via per-issue
 * backoff + the global quota cooldown set in onPipelineComplete. Halting the
 * queue forces the user to manually click Resume after the cooldown expires
 * (~4h for a quota miss), which defeats the purpose of the environmental
 * classification path.
 *
 * Real failures (validation_error, subagent_crash, stall_kill, gate failures)
 * MUST still trigger haltQueueOnSlotFailure — that is its purpose.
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
    showErrorMessage: (...args: any[]) => mockShowErrorMessage(...args),
    showWarningMessage: (...args: any[]) => mockShowWarningMessage(...args),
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
// #1148: the halt is repo-scoped now. A skip test that watched only the
// fleet-wide verb would keep passing while the skip quietly stopped applying
// to the verb the halt actually uses.
const mockAutonomousPauseRepo = vi.fn().mockResolvedValue(undefined);
const mockAutonomousStatus = vi.fn();
const mockShowWarningMessage = vi.fn().mockResolvedValue(undefined);
const mockShowErrorMessage = vi.fn().mockResolvedValue(undefined);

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

// No git and no forge (#3518): the halt path reads the issue and branch-PR state
// through `gh` (shouldSuppressFailurePage). Every read answers empty, which the
// fail-safe parsers take as "open, no PR", so the suite does not depend on the
// fixture issues' real state on GitHub and makes no network call.
vi.mock("child_process", async (importActual) => {
  const answer = (...args: unknown[]) => {
    const done = args[args.length - 1] as (err: null, out: object) => void;
    done(null, { stdout: "", stderr: "" });
  };
  return { ...(await importActual<object>()), exec: answer, execFile: answer };
});

vi.mock("../../src/services/IpcClient", () => ({
  IpcClient: {
    getInstance: () => ({
      gitComposeBranchName,
      autonomousStatus: mockAutonomousStatus,
      autonomousPause: mockAutonomousPause,
      autonomousPauseRepo: mockAutonomousPauseRepo,
    }),
  },
}));

import { ConcurrentPipelineManager } from "../../src/services/ConcurrentPipelineManager";
import { fakeCloneLayout } from "../helpers/cloneLayout";
import { WorktreeManager } from "../../src/utils/WorktreeManager";
import { formatQuotaRejectionMarker } from "../../src/utils/tokenParser";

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
    failIssue: (issueNumber: number, failedStage: string, errMessage: string) =>
      resolvers.get(issueNumber)?.({
        success: false,
        completedStages: ["issue-pickup"],
        skippedStages: [],
        deferredStages: [],
        failedStage,
        error: new Error(errMessage),
        totalDurationMs: 10000,
      }),
  };
}

function makeManager(queueClear = vi.fn().mockResolvedValue(undefined), issueNumber = 3375) {
  const queueService = {
    dequeueIndependent: vi
      .fn()
      .mockResolvedValueOnce([makeQueueItem(issueNumber)])
      .mockResolvedValue([]),
    updateActiveSlots: vi.fn().mockResolvedValue(undefined),
    drainBlockedSuccessors: vi.fn().mockResolvedValue([]),
    enqueue: vi.fn().mockResolvedValue(null),
    clear: queueClear,
    getQueue: vi.fn().mockResolvedValue({
      items: [makeQueueItem(9999), makeQueueItem(9998)],
      status: "idle",
    }),
  };
  const controllable = createControllableFactory();
  const manager = new ConcurrentPipelineManager(
    "/test-repo",
    queueService as any,
    controllable.factory,
    { info: vi.fn(), warn: vi.fn(), error: vi.fn(), debug: vi.fn(), getChannel: vi.fn() } as any,
    { maxConcurrent: 1 }
  );
  return { manager, controllable, queueService, queueClear };
}

describe("ConcurrentPipelineManager — skip haltQueueOnSlotFailure on environmental kinds (#3444)", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockAutonomousStatus.mockResolvedValue({ status: "running" });
  });

  it("skips halt for rate-limit-quota-exhausted failure", async () => {
    const { manager, controllable, queueClear } = makeManager();
    await manager.fillSlots();
    controllable.failIssue(
      3375,
      "feature-dev",
      "[stall-killed] feature-dev terminated.\nUpstream signal: [rate-limit-quota-exhausted] resetsAt=1715399460"
    );
    await manager.settleForTest(3375);

    expect(mockAutonomousPause).not.toHaveBeenCalled();
    expect(mockAutonomousPauseRepo).not.toHaveBeenCalled();
    expect(queueClear).not.toHaveBeenCalled();
  });

  it("skips halt and keeps the worktree for an exit-0 seven-day quota rejection (#3465)", async () => {
    const { manager, controllable, queueClear } = makeManager(undefined, 3465);
    await manager.fillSlots();
    const resetsAt = Math.floor(Date.now() / 1000) + 6 * 3600;
    controllable.failIssue(
      3465,
      "feature-planning",
      formatQuotaRejectionMarker({ status: "rejected", rateLimitType: "seven_day", resetsAt })
    );
    await manager.settleForTest(3465);

    expect(mockAutonomousPause).not.toHaveBeenCalled();
    expect(mockAutonomousPauseRepo).not.toHaveBeenCalled();
    expect(queueClear).not.toHaveBeenCalled();
    // Every failed slot keeps its worktree (preserveWorktree = !pipelineSucceeded);
    // this pins that the quota marker does not take a cleanup path either.
    expect(vi.mocked(WorktreeManager).mock.results.length).toBeGreaterThan(0);
    const cleanupCalls = vi
      .mocked(WorktreeManager)
      .mock.results.flatMap((r: any) => r.value.cleanup.mock.calls as unknown[][]);
    expect(cleanupCalls.filter((c) => c[0] === 3465)).toEqual([]);
  });

  it("skips halt for stream idle timeout failure", async () => {
    const { manager, controllable, queueClear } = makeManager();
    await manager.fillSlots();
    controllable.failIssue(
      3375,
      "feature-dev",
      "API Error: Stream idle timeout - partial response received"
    );
    await manager.settleForTest(3375);

    expect(mockAutonomousPause).not.toHaveBeenCalled();
    expect(mockAutonomousPauseRepo).not.toHaveBeenCalled();
    expect(queueClear).not.toHaveBeenCalled();
  });

  it("skips halt for extended GitHub network outage failure", async () => {
    const { manager, controllable, queueClear } = makeManager();
    await manager.fillSlots();
    controllable.failIssue(
      3375,
      "feature-dev",
      "network unavailable: extended GitHub connectivity loss (12 consecutive failures over 8m)"
    );
    await manager.settleForTest(3375);

    expect(mockAutonomousPause).not.toHaveBeenCalled();
    expect(mockAutonomousPauseRepo).not.toHaveBeenCalled();
    expect(queueClear).not.toHaveBeenCalled();
  });

  it("skips halt for Anthropic API 529 overload (transient capacity blip)", async () => {
    const { manager, controllable, queueClear } = makeManager();
    await manager.fillSlots();
    controllable.failIssue(
      3375,
      "feature-planning",
      "API Error: 529 Overloaded. This is a server-side issue; please retry."
    );
    await manager.settleForTest(3375);

    expect(mockAutonomousPause).not.toHaveBeenCalled();
    expect(mockAutonomousPauseRepo).not.toHaveBeenCalled();
    expect(queueClear).not.toHaveBeenCalled();
  });

  it("shows a non-blocking warning toast (not a modal) for API 529 overload", async () => {
    const { manager, controllable } = makeManager();
    await manager.fillSlots();
    controllable.failIssue(3375, "feature-dev", "API Error: Overloaded");
    await manager.settleForTest(3375);

    expect(mockShowWarningMessage).toHaveBeenCalledWith(
      expect.stringContaining("overload (529) at feature-dev")
    );
    expect(mockShowErrorMessage).not.toHaveBeenCalled();
  });

  it("STILL triggers halt for validation_error failure (real bug)", async () => {
    const { manager, controllable } = makeManager();
    await manager.fillSlots();
    controllable.failIssue(
      3375,
      "feature-validate",
      "Schema validation failed for context.json: missing required field 'plan'"
    );
    await manager.settleForTest(3375);

    expect(mockAutonomousPause).toHaveBeenCalledTimes(1);
    const [reason, triggeredBy] = mockAutonomousPause.mock.calls[0];
    expect(reason).toContain("haltQueueOnSlotFailure");
    expect(triggeredBy).toBe("haltQueueOnSlotFailure");
  });

  it("STILL triggers halt for subagent_crash failure (real bug)", async () => {
    const { manager, controllable } = makeManager();
    await manager.fillSlots();
    controllable.failIssue(
      3375,
      "feature-dev",
      "subagent crash: exit 1: TypeError: undefined is not a function"
    );
    await manager.settleForTest(3375);

    expect(mockAutonomousPause).toHaveBeenCalledTimes(1);
    const [, triggeredBy] = mockAutonomousPause.mock.calls[0];
    expect(triggeredBy).toBe("haltQueueOnSlotFailure");
  });

  it("skips halt for idle-threshold stall-kill at feature-validate (transient infra event)", async () => {
    const { manager, controllable, queueClear } = makeManager(undefined, 3499);
    await manager.fillSlots();
    controllable.failIssue(
      3499,
      "feature-validate",
      "exceeded stall idle threshold (20m 0s without output)"
    );
    await manager.settleForTest(3499);

    expect(mockAutonomousPause).not.toHaveBeenCalled();
    expect(mockAutonomousPauseRepo).not.toHaveBeenCalled();
    expect(queueClear).not.toHaveBeenCalled();
  });

  it("skips halt for a stage cap kill (transient infra event)", async () => {
    const { manager, controllable, queueClear } = makeManager();
    await manager.fillSlots();
    controllable.failIssue(
      3375,
      "feature-dev",
      "[stall-killed] feature-dev terminated: exceeded stage_hard_cap (60m)"
    );
    await manager.settleForTest(3375);

    expect(mockAutonomousPause).not.toHaveBeenCalled();
    expect(mockAutonomousPauseRepo).not.toHaveBeenCalled();
    expect(queueClear).not.toHaveBeenCalled();
  });

  it("shows a warning toast (not a blocking modal) for stall-kills", async () => {
    const { manager, controllable } = makeManager(undefined, 3499);
    await manager.fillSlots();
    controllable.failIssue(
      3499,
      "feature-validate",
      "[stall-killed] exceeded stall idle threshold (20m 0s without output)"
    );
    await manager.settleForTest(3499);

    // Non-blocking warning — not showErrorMessage
    expect(mockShowWarningMessage).toHaveBeenCalledWith(
      expect.stringContaining("stalled at feature-validate")
    );
    expect(mockShowWarningMessage).not.toHaveBeenCalledWith(expect.stringContaining("runtime cap"));
    expect(mockShowErrorMessage).not.toHaveBeenCalled();
  });

  it("names the runtime cap, not a stall, in the toast for a stage cap kill (#2886)", async () => {
    const { manager, controllable, queueClear } = makeManager(undefined, 3500);
    await manager.fillSlots();
    controllable.failIssue(
      3500,
      "feature-dev",
      "[stage-cap-killed] feature-dev terminated: exceeded stage_hard_cap (60m)"
    );
    await manager.settleForTest(3500);

    expect(mockShowWarningMessage).toHaveBeenCalledWith(
      expect.stringContaining("hit its runtime cap at feature-dev")
    );
    expect(mockShowWarningMessage).not.toHaveBeenCalledWith(expect.stringContaining("stalled"));
    expect(mockShowErrorMessage).not.toHaveBeenCalled();
    expect(mockAutonomousPause).not.toHaveBeenCalled();
    expect(mockAutonomousPauseRepo).not.toHaveBeenCalled();
    expect(queueClear).not.toHaveBeenCalled();
  });
});
