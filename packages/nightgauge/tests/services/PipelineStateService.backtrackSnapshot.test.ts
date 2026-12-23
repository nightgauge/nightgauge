/**
 * Issue #2845: the Go snapshot carries the run's backtrack history, and
 * applyRuntimeSnapshot derives backtrack_count and conflict_redispatch_count
 * from it so a resumed run keeps both bounds.
 */

import { describe, it, expect, vi, beforeEach } from "vitest";
import type { GoRuntimeState } from "../../src/services/PipelineStateService";

const ipcHandlers = new Map<string, (data: unknown) => void>();
const ipcCalls: Array<{ method: string; params: Record<string, unknown> }> = [];

vi.mock("../../src/services/IpcClient", () => ({
  IpcClient: {
    getInstance: () => ({
      on: vi.fn((event: string, handler: (data: unknown) => void) => {
        ipcHandlers.set(event, handler);
        return { dispose: vi.fn() };
      }),
      call: vi.fn((method: string, params: Record<string, unknown>) => {
        ipcCalls.push({ method, params });
        return Promise.resolve({ status: "ok" });
      }),
    }),
  },
}));

vi.mock("vscode", () => ({
  EventEmitter: class {
    private _h: Array<(v: unknown) => void> = [];
    event = (cb: (v: unknown) => void) => {
      this._h.push(cb);
      return { dispose: () => {} };
    };
    fire(v: unknown) {
      for (const h of this._h) h(v);
    }
    dispose() {}
  },
  Disposable: class {
    dispose() {}
  },
  window: {
    createOutputChannel: vi.fn(() => ({
      appendLine: vi.fn(),
      show: vi.fn(),
      clear: vi.fn(),
      dispose: vi.fn(),
    })),
  },
}));

async function makeService(issueNumber: number) {
  const { PipelineStateService } = await import("../../src/services/PipelineStateService");
  const { uuidV7 } = await import("@nightgauge/sdk");
  PipelineStateService.resetInstance();
  const svc = PipelineStateService.createForWorktree("/tmp/repo", issueNumber);
  svc.beginRun(uuidV7(), "nightgauge/nightgauge", issueNumber);
  return svc;
}

beforeEach(() => {
  ipcCalls.length = 0;
  ipcHandlers.clear();
});

describe("applyRuntimeSnapshot backtrack history (#2845)", () => {
  it("derives backtracks, backtrack_count and conflict_redispatch_count", async () => {
    const svc = await makeService(2845);
    svc.applyRuntimeSnapshot({
      issueNumber: 2845,
      backtracks: [
        {
          from_stage: "feature-validate",
          to_stage: "feature-dev",
          signal_type: "TEST_FAILURE",
          reason: "r",
          at: "2026-01-01T00:00:00Z",
        },
        {
          from_stage: "pr-merge",
          to_stage: "feature-dev",
          signal_type: "CONFLICT_RESOLUTION_NEEDED",
          at: "2026-01-01T00:01:00Z",
        },
        {
          from_stage: "pr-merge",
          to_stage: "feature-dev",
          signal_type: "CONFLICT_RESOLUTION_NEEDED",
          at: "2026-01-01T00:02:00Z",
        },
        {
          from_stage: "pr-merge",
          to_stage: "feature-dev",
          signal_type: "MERGE_QUEUE_CODE_FAILURE",
          at: "2026-01-01T00:03:00Z",
        },
      ],
    });
    const state = await svc.getState();
    expect(state?.backtracks).toHaveLength(4);
    expect(state?.backtracks?.[0]).toMatchObject({
      from_stage: "feature-validate",
      to_stage: "feature-dev",
      rationale: "r",
      timestamp: "2026-01-01T00:00:00Z",
    });
    expect(state?.backtrack_count).toBe(1);
    expect(state?.conflict_redispatch_count).toBe(2);
  });

  it("yields zero counts when the snapshot has no backtracks", async () => {
    const svc = await makeService(2845);
    svc.applyRuntimeSnapshot({ issueNumber: 2845 });
    const state = await svc.getState();
    expect(state?.backtrack_count).toBe(0);
    expect(state?.conflict_redispatch_count).toBe(0);
  });
});

/**
 * Issue #2844: after a rewind Go moves the stages it will repeat from
 * completedStages to supersededStages. Both appliers must follow Go.
 */
describe.each(["applyRuntimeSnapshot", "pipeline.stateChanged"] as const)(
  "stages after a rewind, through %s (#2844)",
  (via) => {
    const ISSUE = 2844;
    const at = (minute: number) => `2026-01-01T00:0${minute}:00Z`;
    const PICKUP = { stage: "issue-pickup", startedAt: at(0), duration: 1 };
    const PLANNING = { stage: "feature-planning", startedAt: at(1), duration: 1 };
    const DEV = { stage: "feature-dev", startedAt: at(2), duration: 1 };
    const VALIDATE = { stage: "feature-validate", startedAt: at(3), duration: 1 };

    const beforeRewind: GoRuntimeState = {
      issueNumber: ISSUE,
      stage: "feature-validate",
      stageStart: at(3),
      completedStages: [PICKUP, PLANNING, DEV, VALIDATE],
    };
    // feature-validate went back to feature-dev, which has not started yet.
    const rewound: GoRuntimeState = {
      ...beforeRewind,
      completedStages: [PICKUP, PLANNING],
      supersededStages: [DEV, VALIDATE],
      phaseHistory: [
        { stage: "feature-dev", name: "implementation", index: 1, total: 2, status: "complete" },
      ],
    };

    async function applyAll(...snapshots: GoRuntimeState[]) {
      const svc = await makeService(ISSUE);
      for (const state of snapshots) {
        if (via === "applyRuntimeSnapshot") {
          svc.applyRuntimeSnapshot(state);
        } else {
          const handler = ipcHandlers.get("pipeline.stateChanged");
          expect(handler).toBeDefined();
          handler!({ issueNumber: ISSUE, stage: state.stage, state });
        }
      }
      return (await svc.getState())!.stages;
    }

    it("shows a rewound stage as neither complete nor running", async () => {
      const stages = await applyAll(beforeRewind, rewound);
      expect(stages["feature-dev"]).toBeUndefined();
      expect(stages["feature-validate"]).toBeUndefined();
      expect(stages["issue-pickup"]?.status).toBe("complete");
      expect(stages["feature-planning"]?.status).toBe("complete");
    });

    it("keeps a replayed stage failed when Go reports it failed", async () => {
      const stages = await applyAll(beforeRewind, {
        ...rewound,
        stageErrors: { "feature-validate": "tests red" },
      });
      expect(stages["feature-validate"]).toMatchObject({ status: "failed", error: "tests red" });
      expect(stages["feature-dev"]).toBeUndefined();
    });

    it("shows a re-dispatched stage as running", async () => {
      const stages = await applyAll(beforeRewind, rewound, {
        ...rewound,
        stage: "feature-dev",
        stageStart: at(5),
      });
      expect(stages["feature-dev"]?.status).toBe("running");
      expect(stages["feature-validate"]).toBeUndefined();
    });
  }
);

describe("pipeline.stateChanged carry of earlier stages (#2844)", () => {
  it("keeps a failed stage failed when Go supersedes it without an error entry", async () => {
    const svc = await makeService(2844);
    const fire = (state: GoRuntimeState) =>
      ipcHandlers.get("pipeline.stateChanged")!({ issueNumber: 2844, stage: state.stage, state });
    fire({
      issueNumber: 2844,
      stage: "feature-validate",
      stageErrors: { "feature-validate": "tests red" },
    });
    fire({
      issueNumber: 2844,
      stage: "feature-dev",
      supersededStages: [{ stage: "feature-validate", startedAt: "2026-01-01T00:03:00Z" }],
    });
    expect((await svc.getState())?.stages["feature-validate"]).toMatchObject({
      status: "failed",
      error: "tests red",
    });
  });

  it("still restores a complete stage a recreated runtime lost", async () => {
    const svc = await makeService(2844);
    const fire = (state: GoRuntimeState) =>
      ipcHandlers.get("pipeline.stateChanged")!({ issueNumber: 2844, stage: state.stage, state });
    fire({
      issueNumber: 2844,
      stage: "feature-dev",
      completedStages: [{ stage: "issue-pickup", startedAt: "2026-01-01T00:00:00Z" }],
    });
    fire({ issueNumber: 2844, stage: "feature-dev", completedStages: [] });
    expect((await svc.getState())?.stages["issue-pickup"]?.status).toBe("complete");
  });
});
