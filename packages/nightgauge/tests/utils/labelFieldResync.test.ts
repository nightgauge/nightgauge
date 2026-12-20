import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import {
  LabelFieldResyncer,
  configFolders,
  type LabelFieldResyncDeps,
} from "../../src/utils/labelFieldResync";
import type { Logger } from "../../src/utils/logger";

function makeLogger() {
  return { info: vi.fn(), warn: vi.fn(), debug: vi.fn(), error: vi.fn() };
}

function makeDeps(exec: LabelFieldResyncDeps["exec"], binary: string | null = "/bin/ng") {
  return {
    resolveBinary: vi.fn(async () => binary),
    exec: vi.fn(exec),
    resolveCwds: () => ["/ws"],
  };
}

const synced = async () => ({ stdout: JSON.stringify({ result: "synced" }) });

// #4091: label events re-sync custom fields through `project sync-fields`.
describe("LabelFieldResyncer", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  it("coalesces a burst of label events on one issue into one sync", async () => {
    const deps = makeDeps(synced);
    const r = new LabelFieldResyncer(makeLogger() as unknown as Logger, deps, 100);
    r.schedule("acme/app", 42);
    r.schedule("acme/app", 42);
    r.schedule("acme/app", 42);
    await vi.advanceTimersByTimeAsync(150);
    expect(deps.exec).toHaveBeenCalledExactlyOnceWith(
      "/bin/ng",
      ["project", "sync-fields", "42", "--repo", "acme/app", "--json"],
      "/ws"
    );
  });

  it("one issue's failure does not block another and is logged with issue and field", async () => {
    const deps = makeDeps(async (_b, args) => {
      if (args[2] === "1") {
        throw Object.assign(new Error("Command failed"), {
          stderr: 'Error: set custom field Component from label "component:x" on #1: boom',
        });
      }
      return synced();
    });
    const logger = makeLogger();
    const r = new LabelFieldResyncer(logger as unknown as Logger, deps, 100);
    r.schedule("acme/app", 1);
    r.schedule("acme/app", 2);
    await vi.advanceTimersByTimeAsync(150);
    expect(deps.exec).toHaveBeenCalledTimes(2);
    expect(logger.warn).toHaveBeenCalledWith(
      "Custom-field re-sync failed",
      expect.objectContaining({
        issueNumber: 1,
        error: expect.stringContaining("Component"),
      })
    );
    expect(logger.info).toHaveBeenCalledWith(
      "Re-synced custom fields from labels",
      expect.objectContaining({ issueNumber: 2 })
    );
  });

  it("not-on-board is logged at debug only", async () => {
    const deps = makeDeps(async () => ({ stdout: JSON.stringify({ result: "not-on-board" }) }));
    const logger = makeLogger();
    await new LabelFieldResyncer(logger as unknown as Logger, deps).sync("acme/app", 7);
    expect(logger.warn).not.toHaveBeenCalled();
    expect(logger.debug).toHaveBeenCalled();
  });

  it("warns and skips without a binary", async () => {
    const deps = makeDeps(synced, null);
    const logger = makeLogger();
    await new LabelFieldResyncer(logger as unknown as Logger, deps).sync("acme/app", 7);
    expect(deps.exec).not.toHaveBeenCalled();
    expect(logger.warn).toHaveBeenCalled();
  });

  it("dispose cancels pending syncs", async () => {
    const deps = makeDeps(synced);
    const r = new LabelFieldResyncer(makeLogger() as unknown as Logger, deps, 100);
    r.schedule("acme/app", 42);
    r.dispose();
    await vi.advanceTimersByTimeAsync(150);
    expect(deps.exec).not.toHaveBeenCalled();
  });

  it("a later event resets the debounce (trailing edge)", async () => {
    const deps = makeDeps(synced);
    const r = new LabelFieldResyncer(makeLogger() as unknown as Logger, deps, 100);
    r.schedule("acme/app", 42);
    await vi.advanceTimersByTimeAsync(60);
    r.schedule("acme/app", 42);
    await vi.advanceTimersByTimeAsync(60);
    expect(deps.exec).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(60);
    expect(deps.exec).toHaveBeenCalledTimes(1);
  });

  it("runs at most two syncs at once", async () => {
    let inFlight = 0;
    let peak = 0;
    const deps = makeDeps(async () => {
      inFlight++;
      peak = Math.max(peak, inFlight);
      await new Promise((res) => setTimeout(res, 50));
      inFlight--;
      return synced();
    });
    const r = new LabelFieldResyncer(makeLogger() as unknown as Logger, deps, 10);
    for (let n = 1; n <= 5; n++) r.schedule("acme/app", n);
    await vi.advanceTimersByTimeAsync(500);
    expect(deps.exec).toHaveBeenCalledTimes(5);
    expect(peak).toBe(2);
  });

  it("never rejects when a dependency throws", async () => {
    const logger = makeLogger();
    const deps = {
      ...makeDeps(synced),
      resolveBinary: vi.fn(async () => Promise.reject(new Error("x"))),
    };
    await expect(
      new LabelFieldResyncer(logger as unknown as Logger, deps).sync("a/b", 1)
    ).resolves.toBeUndefined();
    expect(logger.warn).toHaveBeenCalledWith(
      "Custom-field re-sync failed",
      expect.objectContaining({ issueNumber: 1 })
    );
  });

  it("warns on exit 0 with non-JSON output", async () => {
    const logger = makeLogger();
    await new LabelFieldResyncer(
      logger as unknown as Logger,
      makeDeps(async () => ({ stdout: "oops" }))
    ).sync("a/b", 1);
    expect(logger.warn).toHaveBeenCalled();
  });
});

describe("configFolders", () => {
  it("lists every configured folder, else the first, else none", () => {
    const has = (p: string) => p.startsWith("/b/") || p.startsWith("/d/");
    expect(configFolders(["/a", "/b", "/d"], has)).toEqual(["/b", "/d"]);
    expect(configFolders(["/a", "/c"], has)).toEqual(["/a"]);
    expect(configFolders([], has)).toEqual([]);
  });
});

describe("LabelFieldResyncer multi-root", () => {
  it("tries the next config folder when one answers other-board", async () => {
    const logger = makeLogger();
    const exec = vi.fn(async (_b: string, _a: string[], cwd: string) => ({
      stdout: JSON.stringify({ result: cwd === "/a" ? "other-board" : "synced" }),
    }));
    await new LabelFieldResyncer(logger as unknown as Logger, {
      resolveBinary: async () => "/bin/ng",
      exec,
      resolveCwds: () => ["/a", "/b"],
    }).sync("acme/b", 7);
    expect(exec.mock.calls.map((c) => c[2])).toEqual(["/a", "/b"]);
    expect(logger.info).toHaveBeenCalled();
  });

  it("tries the next folder when one folder's run fails", async () => {
    const logger = makeLogger();
    const exec = vi.fn(async (_b: string, _a: string[], cwd: string) => {
      if (cwd === "/a") throw new Error("load config: bad yaml");
      return { stdout: JSON.stringify({ result: "synced" }) };
    });
    await new LabelFieldResyncer(logger as unknown as Logger, {
      resolveBinary: async () => "/bin/ng",
      exec,
      resolveCwds: () => ["/a", "/b"],
    }).sync("acme/b", 7);
    expect(exec).toHaveBeenCalledTimes(2);
    expect(logger.info).toHaveBeenCalled();
    expect(logger.warn).not.toHaveBeenCalled();
  });

  it("reports the failure when every folder fails", async () => {
    const logger = makeLogger();
    await new LabelFieldResyncer(logger as unknown as Logger, {
      resolveBinary: async () => "/bin/ng",
      exec: async () => {
        throw new Error("write failed: field Priority on #1");
      },
      resolveCwds: () => ["/a", "/b"],
    }).sync("acme/x", 1);
    expect(logger.warn).toHaveBeenCalledWith(
      "Custom-field re-sync failed",
      expect.objectContaining({ error: expect.stringContaining("Priority") })
    );
  });

  it("warns when no folder owns the board", async () => {
    const logger = makeLogger();
    await new LabelFieldResyncer(logger as unknown as Logger, {
      resolveBinary: async () => "/bin/ng",
      exec: async () => ({ stdout: JSON.stringify({ result: "other-board" }) }),
      resolveCwds: () => ["/a"],
    }).sync("acme/x", 1);
    expect(logger.warn).toHaveBeenCalled();
  });
});
