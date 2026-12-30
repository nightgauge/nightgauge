import { describe, expect, it, vi } from "vitest";

import { nextCall } from "./nextCall";

describe("nextCall", () => {
  it("resolves on the next call, not for one already made", async () => {
    const mock = vi.fn();
    mock();
    let seen = false;
    const called = nextCall(mock).then(() => (seen = true));
    await Promise.resolve();
    expect(seen).toBe(false);
    mock();
    await called;
    expect(seen).toBe(true);
  });

  it("keeps the mock's this, arguments and return value", async () => {
    const mock = vi.fn(function (this: { base: number }, n: number) {
      return this.base + n;
    });
    const called = nextCall(mock);
    expect(mock.call({ base: 40 }, 2)).toBe(42);
    await called;
    expect(mock).toHaveBeenCalledWith(2);
  });
});
