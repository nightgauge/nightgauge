/**
 * #3291: dropped queue items render as dropped, show their escaped reason,
 * and are counted apart from the queued items in the header.
 */
import { describe, it, expect } from "vitest";
import { getPipelineSlotsHtml } from "../../../../src/views/dashboard/tabs/OverviewTabHtml";
import type { QueuedCardData } from "../../../../src/views/dashboard/SlotCardTypes";

function card(overrides: Partial<QueuedCardData> = {}): QueuedCardData {
  return {
    issueNumber: 1,
    title: "t",
    position: 1,
    status: "pending",
    isBlocked: false,
    blockerCount: 0,
    blockerNumbers: [],
    labels: [],
    ...overrides,
  };
}

const html = (queued: QueuedCardData[]) =>
  getPipelineSlotsHtml({ maxConcurrent: 1, queueStatus: "idle", slots: [], queued });

describe("Pipeline Slots dropped items (#3291)", () => {
  it("marks the card dropped and shows the escaped reason", () => {
    const out = html([card({ status: "dropped", dropReason: "<script>x</script>" })]);
    expect(out).toContain('class="slot-queued-card dropped"');
    expect(out).toContain("⊘ Dropped: &lt;script&gt;x&lt;/script&gt;");
    expect(out).not.toContain("<script>x");
  });

  it("does not mark a pending card dropped", () => {
    const out = html([card()]);
    expect(out).not.toContain("slot-queued-dropped");
    expect(out).not.toContain('slot-queued-card dropped"');
  });

  it("counts dropped items separately in the header", () => {
    const out = html([card(), card({ issueNumber: 2, status: "dropped" })]);
    expect(out).toContain("0 running · 1 queued · 1 dropped");
    expect(html([card()])).not.toContain("dropped");
  });

  it("renders a plain Dropped chip when no reason is given", () => {
    const out = html([card({ status: "dropped" })]);
    expect(out).toContain("⊘ Dropped</span>");
    expect(out).not.toContain("Dropped:");
  });
});
