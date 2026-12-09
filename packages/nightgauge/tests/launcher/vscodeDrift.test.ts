import { describe, expect, it } from "vitest";
import { VSCODE_VERSION } from "./acquireVSCode";
import {
  STABLE_RELEASES_URL,
  checkDrift,
  compareVersions,
  fetchStableReleases,
  parseLatestStable,
  runDriftCheck,
} from "./vscodeDrift";

async function run(fetchLatest: () => Promise<unknown>, pinned = "1.149.0") {
  const logged: string[] = [];
  const errors: string[] = [];
  const code = await runDriftCheck({
    fetchLatest,
    pinned,
    log: (m) => logged.push(m),
    error: (m) => errors.push(m),
  });
  return { code, out: [...logged, ...errors].join("\n"), logged, errors };
}

describe("compareVersions", () => {
  it("orders by major, minor and patch numerically", () => {
    expect(compareVersions("1.149.0", "1.150.0")).toBeLessThan(0);
    expect(compareVersions("1.149.1", "1.149.0")).toBeGreaterThan(0);
    expect(compareVersions("2.0.0", "1.999.999")).toBeGreaterThan(0);
    expect(compareVersions("1.100.0", "1.99.9")).toBeGreaterThan(0);
    expect(compareVersions("1.149.0", "1.149.0")).toBe(0);
  });

  it("rejects a non MAJOR.MINOR.PATCH input", () => {
    expect(() => compareVersions("1.149", "1.149.0")).toThrow(/MAJOR\.MINOR\.PATCH/);
    expect(() => compareVersions("1.149.0", "1.150.0-insider")).toThrow();
  });
});

describe("parseLatestStable", () => {
  it("returns the first (newest) entry", () => {
    expect(parseLatestStable(["1.150.0", "1.149.2"])).toBe("1.150.0");
  });

  it.each([
    ["a non-array", { version: "1.150.0" }],
    ["an empty array", []],
    ["a non-version first entry", ["latest", "1.149.0"]],
    ["a non-string first entry", [1150]],
  ])("throws on %s", (_label, body) => {
    expect(() => parseLatestStable(body)).toThrow();
  });
});

describe("checkDrift", () => {
  it("classifies behind, current and ahead", () => {
    expect(checkDrift("1.149.0", "1.150.0").status).toBe("behind");
    expect(checkDrift("1.149.0", "1.149.0").status).toBe("current");
    expect(checkDrift("1.149.0", "1.148.3").status).toBe("ahead");
  });

  it("treats the pinned constant against itself as current", () => {
    expect(checkDrift(VSCODE_VERSION, VSCODE_VERSION).status).toBe("current");
  });
});

describe("runDriftCheck", () => {
  it("exits 1 naming both versions when the pin is behind", async () => {
    const r = await run(async () => ["1.150.0", "1.149.0"]);
    expect(r.code).toBe(1);
    expect(r.errors.join("\n")).toContain("1.149.0");
    expect(r.errors.join("\n")).toContain("1.150.0");
  });

  it("exits 1 when behind by a multi-digit minor", async () => {
    const r = await run(async () => ["1.100.0"], "1.99.9");
    expect(r.code).toBe(1);
    expect(r.errors.join("\n")).toContain("pinned 1.99.9, latest stable 1.100.0");
    expect(r.out).not.toContain("could not run");
  });

  it("exits 0 printing the pin when current", async () => {
    const r = await run(async () => ["1.149.0"]);
    expect(r.code).toBe(0);
    expect(r.logged.join("\n")).toContain("1.149.0");
    expect(r.errors).toEqual([]);
  });

  it("exits 0 printing the pin when ahead", async () => {
    const r = await run(async () => ["1.148.3"]);
    expect(r.code).toBe(0);
    expect(r.logged.join("\n")).toContain("1.149.0 is ahead of the latest stable release 1.148.3");
    expect(r.errors).toEqual([]);
  });

  it.each([
    ["a rejected lookup", async () => Promise.reject(new Error("HTTP 503 Service Unavailable"))],
    ["a non-array body", async () => ({ releases: [] })],
    ["an empty array", async () => []],
    ["a non-version first entry", async () => ["garbage"]],
  ])("exits 1 with 'could not run' on %s, never 'up to date'", async (_label, fetchLatest) => {
    const r = await run(fetchLatest);
    expect(r.code).toBe(1);
    expect(r.errors.join("\n")).toContain("drift check could not run");
    expect(r.errors.join("\n")).toContain(STABLE_RELEASES_URL);
    expect(r.out).not.toMatch(/latest stable release\.|up to date/);
    expect(r.logged).toEqual([]);
  });
});

describe("fetchStableReleases", () => {
  it("throws on a non-2xx response, so the check reports it could not run", async () => {
    const fake = (async () =>
      new Response("<html>oops</html>", {
        status: 503,
        statusText: "Service Unavailable",
      })) as typeof fetch;
    await expect(fetchStableReleases(fake)).rejects.toThrow("HTTP 503 Service Unavailable");
    const r = await run(() => fetchStableReleases(fake));
    expect(r.code).toBe(1);
    expect(r.errors.join("\n")).toContain("drift check could not run");
  });

  it("rejects a non-JSON body", async () => {
    const fake = (async () => new Response("not json", { status: 200 })) as typeof fetch;
    const r = await run(() => fetchStableReleases(fake));
    expect(r.code).toBe(1);
    expect(r.errors.join("\n")).toContain("drift check could not run");
  });

  it("returns the parsed body on success", async () => {
    const fake = (async () => Response.json(["1.150.0"])) as typeof fetch;
    expect(await fetchStableReleases(fake)).toEqual(["1.150.0"]);
  });
});
