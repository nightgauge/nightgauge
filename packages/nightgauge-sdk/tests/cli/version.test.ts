import { readFileSync } from "node:fs";
import { afterEach, describe, expect, it, vi } from "vitest";

describe("nightgauge-sdk --version", () => {
  const originalArgv = process.argv;

  afterEach(() => {
    process.argv = originalArgv;
    vi.unstubAllEnvs();
    vi.restoreAllMocks();
  });

  it("prints the version in package.json", async () => {
    const pkg = JSON.parse(
      readFileSync(new URL("../../package.json", import.meta.url), "utf8")
    ) as { version: string };

    // The entry point runs on import and validates the environment first, so
    // clear the caller's settings. This adapter needs no API key.
    vi.resetModules();
    for (const name of Object.keys(process.env)) {
      if (name.startsWith("NIGHTGAUGE_")) vi.stubEnv(name, undefined);
    }
    vi.stubEnv("NIGHTGAUGE_ADAPTER", "claude-headless");
    process.argv = ["node", "nightgauge-sdk", "--version"];
    const info = vi.spyOn(console, "info").mockImplementation(() => {});

    await import("../../src/cli/index.js");

    expect(info).toHaveBeenCalledTimes(1);
    expect(String(info.mock.calls[0]?.[0]).split(/\s+/)[0]).toBe(`nightgauge-sdk/${pkg.version}`);
  });
});
