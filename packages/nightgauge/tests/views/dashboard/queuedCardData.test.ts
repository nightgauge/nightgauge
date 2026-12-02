import { describe, it, expect } from "vitest";
import { toQueuedCardData } from "../../../src/views/dashboard/queuedCardData";
import type { QueueItem } from "../../../src/types/queue";

const base: QueueItem = {
  issueNumber: 3291,
  title: "show dropped items",
  position: 1,
  status: "pending",
  addedAt: "2026-12-01T00:00:00Z",
};

describe("toQueuedCardData (Issue #3291)", () => {
  it("carries dropped status and dropReason", () => {
    const card = toQueuedCardData({ ...base, status: "dropped", dropReason: "issue closed" });
    expect(card.status).toBe("dropped");
    expect(card.dropReason).toBe("issue closed");
  });

  it("omits dropReason on a non-dropped item", () => {
    expect(toQueuedCardData({ ...base, dropReason: "stale" }).dropReason).toBeUndefined();
  });

  it("maps completed to ready and passes pausedReason through", () => {
    expect(toQueuedCardData({ ...base, status: "completed" }).status).toBe("ready");
    const pausedReason = { kind: "upstream_failure" as const, failed_run_id: "1-2" };
    expect(toQueuedCardData({ ...base, status: "paused", pausedReason }).pausedReason).toBe(
      pausedReason
    );
  });
});
