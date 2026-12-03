/**
 * #3487: a partial-delivery no-op does not join a sequential run's Failed
 * issues list, decided on the run result's structured field only.
 */

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("vscode", () => {
  class EventEmitter<T> {
    private handlers: Array<(e: T) => void> = [];
    event = (handler: (e: T) => void) => {
      this.handlers.push(handler);
      return { dispose: () => {} };
    };
    fire(e: T) {
      this.handlers.forEach((h) => h(e));
    }
    dispose() {
      this.handlers = [];
    }
  }
  return { EventEmitter, Disposable: class {} };
});

import {
  createSequentialFailedList,
  settleSequentialFailedList,
} from "../../src/bootstrap/slotEnding";
import { CompletedIssuesService } from "../../src/services/CompletedIssuesService";
import { endedPartialNoOp } from "../../src/services/partialNoOp";

function makeMemento() {
  const store: Record<string, unknown> = {};
  return {
    get: (key: string, defaultValue?: unknown) => (key in store ? store[key] : defaultValue),
    update: (key: string, value: unknown) => {
      store[key] = value;
      return Promise.resolve();
    },
    keys: () => Object.keys(store),
  };
}

describe("settleSequentialFailedList (#3487)", () => {
  it("takes a partial-delivery no-op off the Failed issues list", () => {
    const failed = { removeFromFailed: vi.fn() };
    const settled = settleSequentialFailedList(
      { success: false, partialNoOp: { remainder: undefined } },
      3487,
      failed
    );
    expect(settled).toBe(true);
    expect(failed.removeFromFailed).toHaveBeenCalledWith(3487);
  });

  it("keeps an ordinary failure on the list, whatever its text says", () => {
    const failed = { removeFromFailed: vi.fn() };
    expect(settleSequentialFailedList({ success: false }, 12, failed)).toBe(false);
    expect(failed.removeFromFailed).not.toHaveBeenCalled();
  });

  it("does not treat a success as a no-op", () => {
    expect(endedPartialNoOp({ success: true, partialNoOp: {} })).toBe(false);
    expect(endedPartialNoOp({ success: false, partialNoOp: {} })).toBe(true);
    expect(endedPartialNoOp({ success: false })).toBe(false);
  });
});

describe("createSequentialFailedList against the real Failed list (#3518)", () => {
  let service: CompletedIssuesService;
  const failedNumbers = () => service.getFailed().map((f) => f.issue_number);

  beforeEach(() => {
    CompletedIssuesService.resetInstance();
    service = CompletedIssuesService.getInstance(makeMemento() as never);
  });

  afterEach(() => {
    CompletedIssuesService.resetInstance();
  });

  it("shows an ordinary failed run in the Failed list after it completes", () => {
    const tracker = createSequentialFailedList(service);
    tracker.stageFailed(12, "Fix it", "feat/12-fix", "feature-dev", "tests failed");
    tracker.completed({ success: false });
    expect(failedNumbers()).toEqual([12]);
    expect(service.getFailedIssue(12)?.failed_stage).toBe("feature-dev");
  });

  it("leaves a partial-delivery no-op out of the Failed list once it completes", () => {
    const tracker = createSequentialFailedList(service);
    tracker.stageFailed(3487, "No-op", "feat/3487-x", "feature-dev", "gate: no changes");
    expect(failedNumbers()).toEqual([3487]);
    tracker.completed({ success: false, partialNoOp: { remainder: undefined } });
    expect(failedNumbers()).toEqual([]);
  });

  it("settles only the run that failed: a later no-op does not remove an earlier failure", () => {
    const tracker = createSequentialFailedList(service);
    tracker.stageFailed(12, "Fix it", "feat/12-fix", "feature-dev", "tests failed");
    tracker.completed({ success: false });
    // The next run books a no-op without a stage error; nothing was recorded for it.
    tracker.completed({ success: false, partialNoOp: {} });
    expect(failedNumbers()).toEqual([12]);
  });
});
