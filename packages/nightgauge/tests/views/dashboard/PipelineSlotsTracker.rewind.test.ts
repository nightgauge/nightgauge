/**
 * PipelineSlotsTracker: the slot card after a run goes back to an earlier stage
 * (#2844). Until the target stage begins, Go's `stage` still names the stage the
 * run came from, which has ended.
 */

import { describe, it, expect, vi } from "vitest";
import { PipelineSlotsTracker } from "../../../src/views/dashboard/PipelineSlotsTracker";

vi.mock("vscode", () => ({
  EventEmitter: class {
    private listeners: Array<(...a: unknown[]) => void> = [];
    event = (cb: (...a: unknown[]) => void) => {
      this.listeners.push(cb);
      return { dispose: vi.fn() };
    };
    fire(...args: unknown[]) {
      this.listeners.forEach((l) => l(...args));
    }
    dispose() {}
  },
  Disposable: class {
    static from(...d: unknown[]) {
      return { dispose: vi.fn() };
    }
    dispose() {}
  },
}));

type Handler = (data: unknown) => void;

function createMockIpc() {
  const handlers: Record<string, Handler[]> = {};
  return {
    on: vi.fn((event: string, cb: Handler) => {
      (handlers[event] ??= []).push(cb);
      return { dispose: vi.fn() };
    }),
    fire(event: string, data: unknown) {
      (handlers[event] ?? []).forEach((cb) => cb(data));
    },
  };
}

describe("PipelineSlotsTracker after a rewind (#2844)", () => {
  const at = (minute: number) => `2026-01-01T00:0${minute}:00Z`;
  const rewound = {
    issueNumber: 2844,
    stage: "feature-validate",
    stageStart: at(3),
    completedStages: [
      { stage: "issue-pickup", startedAt: at(0) },
      { stage: "feature-planning", startedAt: at(1) },
    ],
    supersededStages: [
      { stage: "feature-dev", startedAt: at(2) },
      { stage: "feature-validate", startedAt: at(3) },
    ],
  };

  function stagesAfter(state: Record<string, unknown>) {
    const ipc = createMockIpc();
    const tracker = new PipelineSlotsTracker(ipc as any);
    ipc.fire("pipeline.stateChanged", { issueNumber: 2844, state });
    return tracker.getSnapshot(2844)!.stages;
  }

  it("shows no replayed stage as complete or running before the target begins", () => {
    const stages = stagesAfter(rewound);
    expect(stages["feature-validate"]).toBeUndefined();
    expect(stages["feature-dev"]).toBeUndefined();
    expect(stages["feature-planning"]?.status).toBe("complete");
  });

  it("shows the re-dispatched stage as running", () => {
    const stages = stagesAfter({ ...rewound, stage: "feature-dev", stageStart: at(5) });
    expect(stages["feature-dev"]?.status).toBe("running");
  });

  it("keeps a failed origin stage failed", () => {
    const stages = stagesAfter({ ...rewound, stageErrors: { "feature-validate": "tests red" } });
    expect(stages["feature-validate"]?.status).toBe("failed");
  });
});
