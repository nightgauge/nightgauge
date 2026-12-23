/**
 * The client version and kind headers (#4329): the extension's own version,
 * set once at activation, and the constant kind `vscode`.
 */

import { describe, it, expect, vi, afterEach } from "vitest";
import { readFileSync } from "node:fs";
import path from "node:path";
import {
  FALLBACK_CLIENT_VERSION,
  clientHeaders,
  setClientVersion,
} from "../../src/platform/clientHeaders";

describe("clientHeaders", () => {
  afterEach(() => {
    setClientVersion(undefined);
  });

  it.each(["1.2.3", "0.8.14-rc.16"])("sends version %s verbatim and nothing else", (version) => {
    setClientVersion(version);
    expect(clientHeaders()).toEqual({
      "X-Nightgauge-Client-Version": version,
      "X-Nightgauge-Client-Kind": "vscode",
    });
  });

  it("sends the fallback before activation has set a version", async () => {
    vi.resetModules();
    const fresh = await import("../../src/platform/clientHeaders");
    expect(fresh.clientHeaders()["X-Nightgauge-Client-Version"]).toBe("0.1.0");
  });

  it.each([
    ["absent", undefined],
    ["empty", ""],
    ["multi-line", "1.2.3\nX-Other: 1"],
    ["newline-terminated", "1.2.3\n"],
    ["over-long", "1".repeat(65)],
  ])("sends the fallback for an %s version", (_name, version) => {
    setClientVersion("9.8.7");
    setClientVersion(version);
    expect(clientHeaders()["X-Nightgauge-Client-Version"]).toBe(FALLBACK_CLIENT_VERSION);
    expect(() => new Headers(clientHeaders())).not.toThrow();
  });

  it("is given the running extension's version in activate(), before any service exists", () => {
    const source = readFileSync(path.resolve(__dirname, "../../src/extension.ts"), "utf-8");
    expect(source).toMatch(
      // Whole statement lines, so a commented-out or nested call does not match.
      /^export async function activate\([^)]*\)[^{]*\{$[\s\S]*?^ {2}setClientVersion\(extensionVersion\(context\)\);$[\s\S]*?^ {4}services = await initializeServices\(context\);$/m
    );
  });
});
