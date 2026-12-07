import { describe, expect, it } from "vitest";
import { NightgaugeBinaryError, resolveNightgaugeBinary } from "../nightgaugeBinary.js";

describe("resolveNightgaugeBinary", () => {
  it.each([
    [{}, "nightgauge"],
    [{ NIGHTGAUGE_BIN: "" }, "nightgauge"],
    [{ NIGHTGAUGE_BIN: "/opt/ng/nightgauge" }, "/opt/ng/nightgauge"],
  ])("resolves %j to %s", (env, want) => {
    expect(resolveNightgaugeBinary(env)).toBe(want);
  });

  it("refuses a relative NIGHTGAUGE_BIN", () => {
    expect(() => resolveNightgaugeBinary({ NIGHTGAUGE_BIN: "bin/nightgauge" })).toThrow(
      NightgaugeBinaryError
    );
  });
});
