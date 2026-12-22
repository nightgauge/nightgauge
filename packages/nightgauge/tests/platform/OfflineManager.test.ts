/**
 * OfflineManager.test.ts
 *
 * Comprehensive unit tests for the OfflineManager class covering:
 * - Initial state (starts offline)
 * - start()/stop() lifecycle
 * - State machine transitions (online → degraded → offline, recovery)
 * - Event emission with ConnectionStateEvent fields
 * - Timeout handling (AbortError treated as failure)
 * - Fallback registry (register, getStrategy)
 * - IHealthChecker injection
 * - dispose() cleanup
 * - Configurable thresholds
 *
 * @see Issue #1459 - Offline detection and degraded mode fallback framework
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { setClientVersion } from "../../src/platform/clientHeaders";
import type { ConnectionStateEvent } from "../../src/platform/types";

// ---------------------------------------------------------------------------
// vscode mock — functional EventEmitter that supports subscribe + fire
// ---------------------------------------------------------------------------
vi.mock("vscode", () => {
  class MockEventEmitter<T> {
    private listeners: ((e: T) => void)[] = [];
    event = (listener: (e: T) => void) => {
      this.listeners.push(listener);
      return {
        dispose: () => {
          const idx = this.listeners.indexOf(listener);
          if (idx >= 0) this.listeners.splice(idx, 1);
        },
      };
    };
    fire(data: T) {
      for (const l of this.listeners) l(data);
    }
    dispose() {
      this.listeners = [];
    }
  }
  return { EventEmitter: MockEventEmitter };
});

// ---------------------------------------------------------------------------
// Global fetch mock
// ---------------------------------------------------------------------------
const fetchMock =
  vi.fn<(input: string | URL | Request | URL, init?: RequestInit) => Promise<Response>>();
vi.stubGlobal("fetch", fetchMock);

// Import after mocks
import { OfflineManager } from "../../src/platform/OfflineManager";

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

function createManager(
  overrides: Partial<{
    baseUrl: string;
    intervalMs: number;
    timeoutMs: number;
    failureThreshold: number;
  }> = {},
  checker?: {
    checkHealth: () => Promise<{ reachable: boolean; degraded?: boolean }>;
  }
) {
  const baseUrl = overrides.baseUrl ?? "https://api.test.com";
  return new OfflineManager(
    {
      getBaseUrl: () => baseUrl,
      intervalMs: overrides.intervalMs ?? 60_000,
      timeoutMs: overrides.timeoutMs ?? 10_000,
      failureThreshold: overrides.failureThreshold ?? 3,
    },
    checker
  );
}

function okResponse(): Promise<Response> {
  return Promise.resolve({ ok: true } as Response);
}

function failResponse(): Promise<Response> {
  return Promise.resolve({ ok: false, status: 500 } as Response);
}

function networkError(): Promise<Response> {
  return Promise.reject(new Error("fetch failed"));
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

describe("OfflineManager", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    fetchMock.mockReset();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  // =========================================================================
  // Initial state
  // =========================================================================
  describe("initial state", () => {
    it("starts in offline state", () => {
      const mgr = createManager();
      expect(mgr.state).toBe("offline");
      mgr.dispose();
    });

    it("does not emit state events before start() is called", () => {
      const mgr = createManager();
      const handler = vi.fn();
      mgr.onStateChanged(handler);
      expect(handler).not.toHaveBeenCalled();
      mgr.dispose();
    });
  });

  // =========================================================================
  // start() / stop()
  // =========================================================================
  describe("start() / stop()", () => {
    it("runs health check immediately on start()", async () => {
      fetchMock.mockImplementation(okResponse);
      const mgr = createManager();
      mgr.start();

      // Flush the immediate _tick() microtask
      await vi.advanceTimersByTimeAsync(0);

      expect(fetchMock).toHaveBeenCalledTimes(1);
      expect(fetchMock).toHaveBeenCalledWith(
        "https://api.test.com/v1/health",
        expect.objectContaining({ signal: expect.any(AbortSignal) })
      );
      mgr.dispose();
    });

    it("runs health check on configured interval", async () => {
      fetchMock.mockImplementation(okResponse);
      const mgr = createManager({ intervalMs: 30_000 });
      mgr.start();

      await vi.advanceTimersByTimeAsync(0); // immediate tick
      expect(fetchMock).toHaveBeenCalledTimes(1);

      await vi.advanceTimersByTimeAsync(30_000); // 1st interval
      expect(fetchMock).toHaveBeenCalledTimes(2);

      await vi.advanceTimersByTimeAsync(30_000); // 2nd interval
      expect(fetchMock).toHaveBeenCalledTimes(3);

      mgr.dispose();
    });

    it("stop() cancels the timer", async () => {
      fetchMock.mockImplementation(okResponse);
      const mgr = createManager({ intervalMs: 10_000 });
      mgr.start();
      await vi.advanceTimersByTimeAsync(0);
      expect(fetchMock).toHaveBeenCalledTimes(1);

      mgr.stop();
      await vi.advanceTimersByTimeAsync(30_000);
      // No additional calls after stop
      expect(fetchMock).toHaveBeenCalledTimes(1);
      mgr.dispose();
    });

    it("start() is idempotent — does not start duplicate timers", async () => {
      fetchMock.mockImplementation(okResponse);
      const mgr = createManager({ intervalMs: 10_000 });
      mgr.start();
      mgr.start(); // second call should be no-op

      await vi.advanceTimersByTimeAsync(0);
      // Only 1 immediate tick, not 2
      expect(fetchMock).toHaveBeenCalledTimes(1);

      await vi.advanceTimersByTimeAsync(10_000);
      // Only 1 interval tick, not 2
      expect(fetchMock).toHaveBeenCalledTimes(2);
      mgr.dispose();
    });
  });

  // =========================================================================
  // State machine — going offline
  // =========================================================================
  describe("state machine — going offline", () => {
    it("transitions offline → degraded → online on first success, then online → degraded on first failure", async () => {
      fetchMock.mockImplementationOnce(okResponse); // tick 0 → online
      const mgr = createManager();
      mgr.start();
      await vi.advanceTimersByTimeAsync(0);
      expect(mgr.state).toBe("online");

      fetchMock.mockImplementationOnce(failResponse); // tick 1 → degraded
      await vi.advanceTimersByTimeAsync(60_000);
      expect(mgr.state).toBe("degraded");
      mgr.dispose();
    });

    it("stays degraded after 2 failures (below threshold=3)", async () => {
      // Start online
      fetchMock.mockImplementationOnce(okResponse);
      const mgr = createManager();
      mgr.start();
      await vi.advanceTimersByTimeAsync(0);
      expect(mgr.state).toBe("online");

      // 1st failure → degraded
      fetchMock.mockImplementationOnce(failResponse);
      await vi.advanceTimersByTimeAsync(60_000);
      expect(mgr.state).toBe("degraded");

      // 2nd failure → still degraded (threshold=3)
      fetchMock.mockImplementationOnce(failResponse);
      await vi.advanceTimersByTimeAsync(60_000);
      expect(mgr.state).toBe("degraded");
      mgr.dispose();
    });

    it("transitions degraded → offline after 3 consecutive failures", async () => {
      fetchMock.mockImplementationOnce(okResponse);
      const mgr = createManager();
      mgr.start();
      await vi.advanceTimersByTimeAsync(0);
      expect(mgr.state).toBe("online");

      // 3 consecutive failures
      fetchMock.mockImplementation(failResponse);
      await vi.advanceTimersByTimeAsync(60_000); // failure 1 → degraded
      expect(mgr.state).toBe("degraded");
      await vi.advanceTimersByTimeAsync(60_000); // failure 2 → still degraded
      expect(mgr.state).toBe("degraded");
      await vi.advanceTimersByTimeAsync(60_000); // failure 3 → offline
      expect(mgr.state).toBe("offline");
      mgr.dispose();
    });

    it("resets consecutive failure count on success", async () => {
      fetchMock.mockImplementationOnce(okResponse);
      const mgr = createManager();
      mgr.start();
      await vi.advanceTimersByTimeAsync(0);

      // 2 failures
      fetchMock.mockImplementationOnce(failResponse);
      await vi.advanceTimersByTimeAsync(60_000);
      fetchMock.mockImplementationOnce(failResponse);
      await vi.advanceTimersByTimeAsync(60_000);
      expect(mgr.state).toBe("degraded");

      // 1 success → back to online, counter reset
      fetchMock.mockImplementationOnce(okResponse);
      await vi.advanceTimersByTimeAsync(60_000);
      expect(mgr.state).toBe("online");

      // 2 more failures — should NOT go offline (counter was reset)
      fetchMock.mockImplementationOnce(failResponse);
      await vi.advanceTimersByTimeAsync(60_000);
      fetchMock.mockImplementationOnce(failResponse);
      await vi.advanceTimersByTimeAsync(60_000);
      expect(mgr.state).toBe("degraded"); // not offline
      mgr.dispose();
    });
  });

  // =========================================================================
  // State machine — coming back online
  // =========================================================================
  describe("state machine — coming back online", () => {
    it("transitions offline → degraded → online on 1 success", async () => {
      const events: ConnectionStateEvent[] = [];
      fetchMock.mockImplementationOnce(okResponse);
      const mgr = createManager();
      mgr.start();
      await vi.advanceTimersByTimeAsync(0); // online

      // Go offline (3 failures)
      fetchMock.mockImplementation(failResponse);
      await vi.advanceTimersByTimeAsync(60_000);
      await vi.advanceTimersByTimeAsync(60_000);
      await vi.advanceTimersByTimeAsync(60_000);
      expect(mgr.state).toBe("offline");

      // Subscribe to events
      mgr.onStateChanged((e) => events.push(e));

      // 1 success → should go offline → degraded → online
      fetchMock.mockImplementationOnce(okResponse);
      await vi.advanceTimersByTimeAsync(60_000);
      expect(mgr.state).toBe("online");

      // Should have 2 events: offline→degraded, degraded→online
      expect(events).toHaveLength(2);
      expect(events[0].previous).toBe("offline");
      expect(events[0].current).toBe("degraded");
      expect(events[1].previous).toBe("degraded");
      expect(events[1].current).toBe("online");
      mgr.dispose();
    });

    it("transitions degraded → online on 1 success", async () => {
      fetchMock.mockImplementationOnce(okResponse);
      const mgr = createManager();
      mgr.start();
      await vi.advanceTimersByTimeAsync(0);

      // 1 failure → degraded
      fetchMock.mockImplementationOnce(failResponse);
      await vi.advanceTimersByTimeAsync(60_000);
      expect(mgr.state).toBe("degraded");

      // 1 success → online
      fetchMock.mockImplementationOnce(okResponse);
      await vi.advanceTimersByTimeAsync(60_000);
      expect(mgr.state).toBe("online");
      mgr.dispose();
    });

    it("does not re-emit if already online and check succeeds", async () => {
      fetchMock.mockImplementation(okResponse);
      const mgr = createManager();
      const handler = vi.fn();

      mgr.start();
      await vi.advanceTimersByTimeAsync(0); // offline → online

      mgr.onStateChanged(handler);

      // Subsequent successes should not fire events
      await vi.advanceTimersByTimeAsync(60_000);
      await vi.advanceTimersByTimeAsync(60_000);
      expect(handler).not.toHaveBeenCalled();
      mgr.dispose();
    });
  });

  // =========================================================================
  // State machine — event emission
  // =========================================================================
  describe("state machine — event emission", () => {
    it("emits ConnectionStateEvent with previous, current, reason, at fields", async () => {
      fetchMock.mockImplementationOnce(okResponse);
      const mgr = createManager();
      const events: ConnectionStateEvent[] = [];
      mgr.onStateChanged((e) => events.push(e));

      mgr.start();
      await vi.advanceTimersByTimeAsync(0);

      // offline → degraded → online (recovery)
      expect(events.length).toBeGreaterThanOrEqual(1);
      const firstEvent = events[0];
      expect(firstEvent).toHaveProperty("previous");
      expect(firstEvent).toHaveProperty("current");
      expect(firstEvent).toHaveProperty("reason");
      expect(firstEvent).toHaveProperty("at");
      expect(typeof firstEvent.at).toBe("string");
      // at should be a valid ISO 8601 timestamp
      expect(new Date(firstEvent.at).toISOString()).toBe(firstEvent.at);
      mgr.dispose();
    });

    it("emits degraded event before online event during recovery from offline", async () => {
      fetchMock.mockImplementationOnce(okResponse);
      const mgr = createManager();
      mgr.start();
      await vi.advanceTimersByTimeAsync(0); // go online first

      // Go offline
      fetchMock.mockImplementation(failResponse);
      await vi.advanceTimersByTimeAsync(60_000);
      await vi.advanceTimersByTimeAsync(60_000);
      await vi.advanceTimersByTimeAsync(60_000);
      expect(mgr.state).toBe("offline");

      const events: ConnectionStateEvent[] = [];
      mgr.onStateChanged((e) => events.push(e));

      // Recover
      fetchMock.mockImplementationOnce(okResponse);
      await vi.advanceTimersByTimeAsync(60_000);

      expect(events).toHaveLength(2);
      expect(events[0].current).toBe("degraded");
      expect(events[1].current).toBe("online");
      mgr.dispose();
    });

    it("does not emit if state does not change", async () => {
      const mgr = createManager();
      const handler = vi.fn();
      mgr.onStateChanged(handler);

      // Stay offline (already offline, fetch fails)
      fetchMock.mockImplementation(failResponse);
      mgr.start();
      await vi.advanceTimersByTimeAsync(0);
      await vi.advanceTimersByTimeAsync(60_000);
      await vi.advanceTimersByTimeAsync(60_000);

      // No transitions emitted — still offline the whole time
      expect(handler).not.toHaveBeenCalled();
      mgr.dispose();
    });
  });

  // =========================================================================
  // Timeout handling
  // =========================================================================
  describe("timeout handling", () => {
    it("treats fetch timeout (AbortError) as failure", async () => {
      fetchMock.mockImplementation(
        () =>
          new Promise((_resolve, reject) => {
            // Simulate AbortError after timeout
            setTimeout(() => reject(new DOMException("Aborted", "AbortError")), 15_000);
          })
      );

      const mgr = createManager({ timeoutMs: 10_000 });
      mgr.start();

      // The tick fires immediately but fetch hangs. Advance past timeout.
      await vi.advanceTimersByTimeAsync(15_000);

      // Should still be offline (failure from initial offline state)
      expect(mgr.state).toBe("offline");
      mgr.dispose();
    });

    it("increments consecutive failures on timeout", async () => {
      // First go online
      fetchMock.mockImplementationOnce(okResponse);
      const mgr = createManager({ timeoutMs: 5_000 });
      mgr.start();
      await vi.advanceTimersByTimeAsync(0);
      expect(mgr.state).toBe("online");

      // Now simulate network errors (treated as failures)
      fetchMock.mockImplementation(networkError);
      await vi.advanceTimersByTimeAsync(60_000); // failure 1 → degraded
      expect(mgr.state).toBe("degraded");
      await vi.advanceTimersByTimeAsync(60_000); // failure 2
      await vi.advanceTimersByTimeAsync(60_000); // failure 3 → offline
      expect(mgr.state).toBe("offline");
      mgr.dispose();
    });
  });

  // =========================================================================
  // Fallback registry
  // =========================================================================
  describe("fallback registry", () => {
    it("register() stores strategy for operationName", () => {
      const mgr = createManager();
      const strategy = () => "fallback-result";
      mgr.register("skillResolve", strategy);
      expect(mgr.getStrategy("skillResolve")).toBe(strategy);
      mgr.dispose();
    });

    it("getStrategy() returns registered strategy", () => {
      const mgr = createManager();
      const strategy = async () => ({ data: 42 });
      mgr.register("analytics", strategy);
      expect(mgr.getStrategy("analytics")).toBe(strategy);
      mgr.dispose();
    });

    it("getStrategy() returns undefined for unknown operation", () => {
      const mgr = createManager();
      expect(mgr.getStrategy("nonexistent")).toBeUndefined();
      mgr.dispose();
    });

    it("getStrategy() is type-safe — generic parameter flows through", () => {
      const mgr = createManager();
      const strategy = () => 42;
      mgr.register<number>("counter", strategy);

      const retrieved = mgr.getStrategy<number>("counter");
      expect(retrieved).toBeDefined();
      // Verify the strategy returns the expected type
      expect(retrieved!()).toBe(42);
      mgr.dispose();
    });
  });

  // =========================================================================
  // IHealthChecker injection
  // =========================================================================
  describe("IHealthChecker injection", () => {
    it("uses injected checker instead of fetch when provided", async () => {
      const checker = {
        checkHealth: vi.fn().mockResolvedValue({ reachable: true }),
      };
      const mgr = createManager({}, checker);
      mgr.start();
      await vi.advanceTimersByTimeAsync(0);

      expect(checker.checkHealth).toHaveBeenCalledTimes(1);
      expect(fetchMock).not.toHaveBeenCalled();
      expect(mgr.state).toBe("online");
      mgr.dispose();
    });

    it("treats checker exception as failure", async () => {
      const checker = {
        checkHealth: vi.fn().mockRejectedValue(new Error("network down")),
      };
      const mgr = createManager({}, checker);
      mgr.start();
      await vi.advanceTimersByTimeAsync(0);

      // Should remain offline (failure from initial offline)
      expect(mgr.state).toBe("offline");
      mgr.dispose();
    });

    it("treats checker { reachable: false } as failure", async () => {
      const checker = {
        checkHealth: vi.fn().mockResolvedValue({ reachable: false }),
      };
      // First go online via fetch, then switch to checker
      fetchMock.mockImplementationOnce(okResponse);
      const mgr = createManager();
      mgr.start();
      await vi.advanceTimersByTimeAsync(0);
      mgr.dispose();

      // Fresh manager with checker
      const mgr2 = createManager({}, checker);
      mgr2.start();
      await vi.advanceTimersByTimeAsync(0);
      expect(mgr2.state).toBe("offline"); // no transition from offline
      mgr2.dispose();
    });
  });

  // =========================================================================
  // dispose()
  // =========================================================================
  describe("dispose()", () => {
    it("stops the timer on dispose", async () => {
      fetchMock.mockImplementation(okResponse);
      const mgr = createManager({ intervalMs: 10_000 });
      mgr.start();
      await vi.advanceTimersByTimeAsync(0);
      expect(fetchMock).toHaveBeenCalledTimes(1);

      mgr.dispose();
      await vi.advanceTimersByTimeAsync(30_000);
      expect(fetchMock).toHaveBeenCalledTimes(1); // no more calls
    });

    it("clears the fallback registry on dispose", () => {
      const mgr = createManager();
      mgr.register("op1", () => "a");
      mgr.register("op2", () => "b");
      expect(mgr.getStrategy("op1")).toBeDefined();

      mgr.dispose();
      expect(mgr.getStrategy("op1")).toBeUndefined();
      expect(mgr.getStrategy("op2")).toBeUndefined();
    });

    it("disposes EventEmitter on dispose", async () => {
      fetchMock.mockImplementation(okResponse);
      const mgr = createManager();
      const handler = vi.fn();
      mgr.onStateChanged(handler);

      mgr.start();
      await vi.advanceTimersByTimeAsync(0); // offline → online
      // handler was called during initial transition
      const callCount = handler.mock.calls.length;

      mgr.dispose();

      // After dispose, no new events should be delivered
      // (EventEmitter.dispose clears listeners)
      expect(handler.mock.calls.length).toBe(callCount);
    });
  });

  // =========================================================================
  // Configurable thresholds
  // =========================================================================
  describe("configurable thresholds", () => {
    it("uses custom failureThreshold of 5 to go offline", async () => {
      fetchMock.mockImplementationOnce(okResponse);
      const mgr = createManager({ failureThreshold: 5 });
      mgr.start();
      await vi.advanceTimersByTimeAsync(0); // online

      fetchMock.mockImplementation(failResponse);

      // 4 failures → still degraded
      for (let i = 0; i < 4; i++) {
        await vi.advanceTimersByTimeAsync(60_000);
      }
      expect(mgr.state).toBe("degraded");

      // 5th failure → offline
      await vi.advanceTimersByTimeAsync(60_000);
      expect(mgr.state).toBe("offline");
      mgr.dispose();
    });

    it("uses custom intervalMs for timer scheduling", async () => {
      fetchMock.mockImplementation(okResponse);
      const mgr = createManager({ intervalMs: 5_000 });
      mgr.start();
      await vi.advanceTimersByTimeAsync(0);
      expect(fetchMock).toHaveBeenCalledTimes(1);

      await vi.advanceTimersByTimeAsync(5_000);
      expect(fetchMock).toHaveBeenCalledTimes(2);

      await vi.advanceTimersByTimeAsync(5_000);
      expect(fetchMock).toHaveBeenCalledTimes(3);
      mgr.dispose();
    });
  });
});

// ===========================================================================
// Credential on the online check (#4114)
// ===========================================================================
describe("OfflineManager credential (#4114)", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    fetchMock.mockReset();
    setClientVersion("9.8.7");
  });

  afterEach(() => {
    setClientVersion(undefined);
    vi.useRealTimers();
  });

  function withCredential(
    getCredential: () => Promise<string | null | undefined>,
    checker?: {
      checkHealth: () => Promise<{
        reachable: boolean;
        degraded?: boolean;
        signInRefused?: boolean;
      }>;
    }
  ) {
    return new OfflineManager(
      {
        getBaseUrl: () => "https://api.test.com",
        intervalMs: 60_000,
        timeoutMs: 10_000,
        failureThreshold: 3,
        getCredential,
      },
      checker
    );
  }

  it("sends the stored credential as Authorization: Bearer", async () => {
    fetchMock.mockImplementation(okResponse);
    const mgr = withCredential(async () => "ng_access_123");
    await mgr.checkNow();
    expect(fetchMock).toHaveBeenCalledTimes(1);
    const init = fetchMock.mock.calls[0][1] as RequestInit;
    expect(init.headers).toEqual({
      Authorization: "Bearer ng_access_123",
      "X-Nightgauge-Client-Version": "9.8.7",
      "X-Nightgauge-Client-Kind": "vscode",
    });
    expect(mgr.state).toBe("online");
    mgr.dispose();
  });

  it("sends the client version and kind without a credential (#4329)", async () => {
    fetchMock.mockImplementation(okResponse);
    const mgr = new OfflineManager({
      getBaseUrl: () => "https://api.test.com",
      intervalMs: 60_000,
      timeoutMs: 10_000,
      failureThreshold: 3,
    });
    await mgr.checkNow();
    const init = fetchMock.mock.calls[0][1] as RequestInit;
    expect(init.headers).toEqual({
      "X-Nightgauge-Client-Version": "9.8.7",
      "X-Nightgauge-Client-Kind": "vscode",
    });
    mgr.dispose();
  });

  it("reports signed_out and makes no request when no credential is stored", async () => {
    const checkHealth = vi.fn();
    const mgr = withCredential(async () => null);
    const mgrWithChecker = withCredential(async () => "", { checkHealth });
    await mgr.checkNow();
    await mgrWithChecker.checkNow();
    expect(fetchMock).not.toHaveBeenCalled();
    expect(checkHealth).not.toHaveBeenCalled();
    expect(mgr.state).toBe("signed_out");
    expect(mgrWithChecker.state).toBe("signed_out");
    mgr.dispose();
    mgrWithChecker.dispose();
  });

  it.each([401, 403])("reports sign_in_refused, not offline, on HTTP %i", async (status) => {
    fetchMock.mockImplementation(() => Promise.resolve({ ok: false, status } as Response));
    const mgr = withCredential(async () => "bad");
    for (let i = 0; i < 5; i++) await mgr.checkNow();
    expect(mgr.state).toBe("sign_in_refused");
    mgr.dispose();
  });

  it("reports sign_in_refused when the checker flags a refusal", async () => {
    const mgr = withCredential(async () => "bad", {
      checkHealth: async () => ({ reachable: false, signInRefused: true }),
    });
    await mgr.checkNow();
    expect(mgr.state).toBe("sign_in_refused");
    mgr.dispose();
  });

  it("reports sign_in_refused when the checker throws Go's refusal text", async () => {
    const mgr = withCredential(async () => "bad", {
      checkHealth: async () => {
        throw new Error("unexpected health response: 401");
      },
    });
    await mgr.checkNow();
    expect(mgr.state).toBe("sign_in_refused");
    mgr.dispose();
  });

  it("goes online on the first success after sign-in", async () => {
    let cred: string | null = null;
    fetchMock.mockImplementation(okResponse);
    const mgr = withCredential(async () => cred);
    await mgr.checkNow();
    expect(mgr.state).toBe("signed_out");
    cred = "ng_access_123";
    await mgr.checkNow();
    expect(mgr.state).toBe("online");
    mgr.dispose();
  });

  it("a network failure after a refusal goes degraded, then offline", async () => {
    fetchMock.mockImplementation(() => Promise.resolve({ ok: false, status: 401 } as Response));
    const mgr = withCredential(async () => "tok");
    const events: ConnectionStateEvent[] = [];
    mgr.onStateChanged((e) => events.push(e));
    await mgr.checkNow();
    expect(mgr.state).toBe("sign_in_refused");

    fetchMock.mockImplementation(failResponse);
    await mgr.checkNow();
    expect(mgr.state).toBe("degraded");
    expect(events.at(-1)?.reason).toBe("1 failure from sign_in_refused");
    await mgr.checkNow();
    await mgr.checkNow();
    expect(mgr.state).toBe("offline");
    mgr.dispose();
  });

  it("recovers from sign_in_refused to online on one success", async () => {
    fetchMock.mockImplementation(() => Promise.resolve({ ok: false, status: 403 } as Response));
    const mgr = withCredential(async () => "tok");
    await mgr.checkNow();
    expect(mgr.state).toBe("sign_in_refused");
    fetchMock.mockImplementation(okResponse);
    await mgr.checkNow();
    expect(mgr.state).toBe("online");
    mgr.dispose();
  });

  it("fires onStateChanged for the credential states", async () => {
    const mgr = withCredential(async () => null);
    const events: ConnectionStateEvent[] = [];
    mgr.onStateChanged((e) => events.push(e));
    await mgr.checkNow();
    expect(events).toEqual([
      expect.objectContaining({ previous: "offline", current: "signed_out" }),
    ]);
    mgr.dispose();
  });

  it("a throwing credential read reports signed_out and logs it", async () => {
    const warn = vi.fn();
    const mgr = new OfflineManager(
      {
        getBaseUrl: () => "https://api.test.com",
        getCredential: async () => {
          throw new Error("keychain locked");
        },
      },
      undefined,
      { debug: vi.fn(), warn }
    );
    await mgr.checkNow();
    expect(mgr.state).toBe("signed_out");
    expect(fetchMock).not.toHaveBeenCalled();
    expect(warn).toHaveBeenCalledWith(expect.stringContaining("keychain locked"));
    mgr.dispose();
  });

  /**
   * A health checker whose calls each return a promise the test settles, so
   * checks can be made to resolve in any order (#4131).
   */
  function controllableChecker() {
    const pending: ((r: { reachable: boolean; signInRefused?: boolean }) => void)[] = [];
    const checker = {
      checkHealth: vi.fn(
        () => new Promise<{ reachable: boolean; signInRefused?: boolean }>((r) => pending.push(r))
      ),
    };
    return { checker, pending };
  }

  it("checkNow during an in-flight check starts a fresh check and resolves with its result", async () => {
    const { checker, pending } = controllableChecker();
    let cred = "old";
    const getCredential = vi.fn(async () => cred);
    const mgr = withCredential(getCredential, checker);
    const first = mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    expect(checker.checkHealth).toHaveBeenCalledTimes(1);

    cred = "new";
    let secondDone = false;
    const second = mgr.checkNow().then(() => (secondDone = true));
    await vi.advanceTimersByTimeAsync(0);
    expect(checker.checkHealth).toHaveBeenCalledTimes(2);
    expect(getCredential).toHaveBeenCalledTimes(2);
    expect(await getCredential.mock.results[1].value).toBe("new");

    // The first check settling does not settle the second request.
    pending[0]({ reachable: false });
    await first;
    await vi.advanceTimersByTimeAsync(0);
    expect(secondDone).toBe(false);
    pending[1]({ reachable: true });
    await second;
    expect(secondDone).toBe(true);
    expect(mgr.state).toBe("online");
    mgr.dispose();
  });

  it("an older check that fails after a newer success leaves the state and failure count alone", async () => {
    const { checker, pending } = controllableChecker();
    const mgr = withCredential(async () => "tok", checker);
    const events: ConnectionStateEvent[] = [];
    mgr.onStateChanged((e) => events.push(e));
    const older = mgr.checkNow();
    // Let the older check reach checkHealth() before the newer one starts.
    await vi.advanceTimersByTimeAsync(0);
    const newer = mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    pending[1]({ reachable: true });
    await newer;
    pending[0]({ reachable: false });
    await older;
    expect(mgr.state).toBe("online");
    expect(events.map((e) => e.current)).toEqual(["degraded", "online"]);

    // Hysteresis is intact: the stale failure did not count toward offline.
    checker.checkHealth.mockImplementation(async () => ({ reachable: false }));
    await mgr.checkNow();
    expect(mgr.state).toBe("degraded");
    await mgr.checkNow();
    expect(mgr.state).toBe("degraded");
    await mgr.checkNow();
    expect(mgr.state).toBe("offline");
    mgr.dispose();
  });

  it("an older check that succeeds after a newer refusal does not undo the refusal", async () => {
    const { checker, pending } = controllableChecker();
    const mgr = withCredential(async () => "tok", checker);
    const older = mgr.checkNow();
    // Let the older check reach checkHealth() before the newer one starts.
    await vi.advanceTimersByTimeAsync(0);
    const newer = mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    pending[1]({ reachable: false, signInRefused: true });
    await newer;
    pending[0]({ reachable: true });
    await older;
    expect(mgr.state).toBe("sign_in_refused");
    mgr.dispose();
  });

  it("a newer check aborts the superseded check's request", async () => {
    const signals: AbortSignal[] = [];
    fetchMock.mockResolvedValueOnce({ ok: true, status: 200 } as Response);
    const mgr = withCredential(async () => "tok");
    await mgr.checkNow();
    expect(mgr.state).toBe("online");
    fetchMock.mockImplementation((_url, init) => {
      const signal = init?.signal as AbortSignal;
      signals.push(signal);
      return new Promise((_resolve, reject) =>
        signal.addEventListener("abort", () => reject(new Error("aborted")))
      );
    });
    void mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    expect(signals).toHaveLength(1);
    void mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    expect(signals).toHaveLength(2);
    expect(signals[0].aborted).toBe(true);
    expect(signals[1].aborted).toBe(false);
    // The aborted request is not a failure: the state stays online.
    expect(mgr.state).toBe("online");
    mgr.dispose();
  });

  it("passes the checker a signal that a newer check aborts (#4135)", async () => {
    const signals: AbortSignal[] = [];
    const checker = {
      checkHealth: vi.fn(
        (signal?: AbortSignal) =>
          new Promise<{ reachable: boolean }>((_resolve, reject) => {
            signals.push(signal!);
            signal!.addEventListener("abort", () => reject(new Error("aborted")));
          })
      ),
    };
    const mgr = new OfflineManager(
      {
        getBaseUrl: () => "https://api.test.com",
        intervalMs: 60_000,
        timeoutMs: 10_000,
        failureThreshold: 1,
        getCredential: async () => "tok",
      },
      checker
    );
    const events: ConnectionStateEvent[] = [];
    mgr.onStateChanged((e) => events.push(e));
    void mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    expect(signals).toHaveLength(1);
    expect(signals[0]).toBeInstanceOf(AbortSignal);
    void mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    expect(signals).toHaveLength(2);
    expect(signals[0].aborted).toBe(true);
    expect(signals[1].aborted).toBe(false);
    // The aborted rejection is not a failure, even at failureThreshold 1.
    expect(events).toEqual([]);
    mgr.dispose();
  });

  it("a superseded checker answer that resolves after abort is not applied (#4135)", async () => {
    const pending: ((r: { reachable: boolean }) => void)[] = [];
    const checker = {
      checkHealth: vi.fn(() => new Promise<{ reachable: boolean }>((r) => pending.push(r))),
    };
    const mgr = withCredential(async () => "tok", checker);
    const older = mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    void mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    pending[0]({ reachable: false });
    await older;
    expect(mgr.state).not.toBe("degraded");
    mgr.dispose();
  });

  it("a check superseded while reading the credential sends no request", async () => {
    let release: (v: string) => void = () => {};
    let calls = 0;
    fetchMock.mockImplementation(() => new Promise(() => {}));
    const mgr = withCredential(() => {
      calls++;
      return calls === 1 ? new Promise<string>((r) => (release = r)) : Promise.resolve("tok");
    });
    void mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    void mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    release("old");
    await vi.advanceTimersByTimeAsync(0);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    mgr.dispose();
  });

  it("a check superseded while reading the credential does not call the checker", async () => {
    const { checker } = controllableChecker();
    let release: (v: string) => void = () => {};
    let calls = 0;
    const mgr = withCredential(() => {
      calls++;
      return calls === 1 ? new Promise<string>((r) => (release = r)) : Promise.resolve("tok");
    }, checker);
    void mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    void mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    expect(checker.checkHealth).toHaveBeenCalledTimes(1);
    release("old");
    await vi.advanceTimersByTimeAsync(0);
    expect(checker.checkHealth).toHaveBeenCalledTimes(1);
    mgr.dispose();
  });

  it("a superseded check that settles first does not apply its answer", async () => {
    const { checker, pending } = controllableChecker();
    const mgr = withCredential(async () => "tok", checker);
    const events: ConnectionStateEvent[] = [];
    mgr.onStateChanged((e) => events.push(e));
    const older = mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    const newer = mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    pending[0]({ reachable: false, signInRefused: true });
    await older;
    expect(events).toEqual([]);
    pending[1]({ reachable: true });
    await newer;
    expect(mgr.state).toBe("online");
    expect(events.map((e) => e.current)).not.toContain("sign_in_refused");
    mgr.dispose();
  });

  it("a periodic tick during an in-flight check joins it", async () => {
    const { checker, pending } = controllableChecker();
    const mgr = withCredential(async () => "tok", checker);
    mgr.start(); // immediate check
    await vi.advanceTimersByTimeAsync(0);
    expect(checker.checkHealth).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(60_000); // interval tick while still in flight
    expect(checker.checkHealth).toHaveBeenCalledTimes(1);
    pending[0]({ reachable: true });
    await vi.advanceTimersByTimeAsync(0);
    expect(mgr.state).toBe("online");
    mgr.dispose();
  });
  it("a check started before sign-in that reads no credential late leaves online alone", async () => {
    const creds: ((c: string | null) => void)[] = [];
    const mgr = withCredential(() => new Promise<string | null>((r) => creds.push(r)), {
      checkHealth: async () => ({ reachable: true }),
    });
    const older = mgr.checkNow();
    // Let the older check reach checkHealth() before the newer one starts.
    await vi.advanceTimersByTimeAsync(0);
    const newer = mgr.checkNow();
    creds[1]("tok");
    await newer;
    expect(mgr.state).toBe("online");
    creds[0](null);
    await older;
    expect(mgr.state).toBe("online");
    mgr.dispose();
  });

  it("a check superseded while reading no credential emits no signed_out before the newer check settles", async () => {
    const { checker, pending } = controllableChecker();
    const creds: ((c: string | null) => void)[] = [];
    const mgr = withCredential(() => new Promise<string | null>((r) => creds.push(r)), checker);
    const events: ConnectionStateEvent[] = [];
    mgr.onStateChanged((e) => events.push(e));
    const older = mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    const newer = mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    creds[1]("tok");
    await vi.advanceTimersByTimeAsync(0);
    // The newer check is waiting on its health check: unsettled.
    expect(checker.checkHealth).toHaveBeenCalledTimes(1);
    creds[0](null);
    await older;
    expect(events.map((e) => e.current)).not.toContain("signed_out");
    expect(mgr.state).not.toBe("signed_out");
    pending[0]({ reachable: true });
    await newer;
    expect(mgr.state).toBe("online");
    expect(events.map((e) => e.current)).not.toContain("signed_out");
    mgr.dispose();
  });

  it("a check started before sign-out that succeeds late leaves signed_out alone", async () => {
    const { checker, pending } = controllableChecker();
    let cred: string | null = "tok";
    const mgr = withCredential(async () => cred, checker);
    const older = mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    cred = null;
    await mgr.checkNow();
    expect(mgr.state).toBe("signed_out");
    pending[0]({ reachable: true });
    await older;
    expect(mgr.state).toBe("signed_out");
    mgr.dispose();
  });

  it("an older check settling first does not clear the newer in-flight check", async () => {
    const { checker, pending } = controllableChecker();
    const mgr = withCredential(async () => "tok", checker);
    const older = mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    void mgr.checkNow();
    await vi.advanceTimersByTimeAsync(0);
    pending[0]({ reachable: true });
    await older;
    mgr.start(); // its immediate tick must join the newer, still in-flight check
    await vi.advanceTimersByTimeAsync(0);
    expect(checker.checkHealth).toHaveBeenCalledTimes(2);
    mgr.dispose();
  });
});
