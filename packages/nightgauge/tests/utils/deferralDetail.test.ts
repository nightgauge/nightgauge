import { readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";
import { deferralDetail, describeBlockers } from "../../src/utils/deferralDetail";

describe("describeBlockers (#4525)", () => {
  it("names a native blocker without a line", () => {
    expect(
      describeBlockers([{ number: 47, title: "Epic", state: "OPEN", repo: "acme/platform" }])
    ).toBe('acme/platform#47 "Epic"');
  });

  it("shows the body line a dependency was read from", () => {
    expect(
      describeBlockers([
        { number: 7, state: "OPEN", source: "body", sourceLine: "1. Write\t`Blocked by #7`" },
      ])
    ).toBe('#7 — from issue body line "1. Write `Blocked by #7`"');
  });

  it("names every blocker", () => {
    expect(
      describeBlockers([
        { number: 1, state: "OPEN", repo: "acme/app" },
        { number: 2, state: "OPEN", repo: "acme/app", sourceLine: "Depends on #2" },
      ])
    ).toBe('acme/app#1, acme/app#2 — from issue body line "Depends on #2"');
  });

  it("cuts a long line", () => {
    const text = describeBlockers([{ number: 7, state: "OPEN", sourceLine: "x".repeat(500) }]);
    expect(text).toBe(`#7 — from issue body line "${"x".repeat(200)}…"`);
  });

  it("still names every blocker when the full text would exceed the card's limit", () => {
    const blockers = Array.from({ length: 40 }, (_, i) => ({
      number: 1000 + i,
      state: "OPEN",
      repo: "acme/app",
      title: "é".repeat(100),
      sourceLine: "é".repeat(200),
    }));
    const text = describeBlockers(blockers);
    expect(Buffer.byteLength(text)).toBeLessThan(4000);
    for (const b of blockers) expect(text).toContain(`acme/app#${b.number}`);
  });
});

describe("deferralDetail (#4525)", () => {
  it("prefers the funding hold, then the deferral reason, then the error", () => {
    const error = new Error("error");
    expect(deferralDetail({ fundingHold: "hold", deferredReason: "reason", error }, 7)).toBe(
      "hold"
    );
    expect(deferralDetail({ deferredReason: "reason", error }, 7)).toBe("reason");
    expect(deferralDetail({ error }, 7)).toBe("error");
  });

  it("falls back to a generic reason", () => {
    expect(deferralDetail({}, 7)).toBe(
      "[blocked-dependency] issue #7 deferred — blocked by open dependencies"
    );
  });
});

// bootstrap/services.ts is impractical to instantiate, so its call site is
// pinned by source, as tests/bootstrap/agentCommandWiring.test.ts does.
it("bootstrap reports the deferral detail to the scheduler (#4525)", () => {
  const source = readFileSync(path.resolve(__dirname, "../../src/bootstrap/services.ts"), "utf-8");
  expect(source).toMatch(/"blocked_dependency",\s*deferralDetail\(result, issueNumber\)/);
});
