import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { SDK_VERSION, sdkClientHeaders } from "../src/clientHeaders.js";

describe("sdkClientHeaders", () => {
  it("sends the version in package.json and the kind sdk", () => {
    const pkg = JSON.parse(readFileSync(new URL("../package.json", import.meta.url), "utf8")) as {
      version: string;
    };

    expect(SDK_VERSION).toBe(pkg.version);
    expect(sdkClientHeaders()).toEqual({
      "X-Nightgauge-Client-Version": pkg.version,
      "X-Nightgauge-Client-Kind": "sdk",
    });
  });

  it.each([
    ["a release", "1.2.3", "1.2.3"],
    ["a prerelease with build metadata", "1.2.3-rc.1+abc", "1.2.3-rc.1+abc"],
    ["64 characters", "1".repeat(64), "1".repeat(64)],
    ["65 characters", "1".repeat(65), "dev"],
    ["an empty string", "", "dev"],
    ["a line break", "1.2.3\r\nX-Other: 1", "dev"],
    ["a trailing line break", "1.2.3\n", "dev"],
    ["a space", "1.2.3 beta", "dev"],
    ["a slash", "1.2.3/beta", "dev"],
    ["a non-ASCII character", "1.2.3-✓", "dev"],
  ])("given %s (%j), sends %j", (_name, version, want) => {
    expect(sdkClientHeaders(version)["X-Nightgauge-Client-Version"]).toBe(want);
  });
});
