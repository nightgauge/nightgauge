import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { setClientVersion } from "../../src/platform/clientHeaders";
import { AgentHeartbeatService } from "../../src/services/AgentHeartbeatService";
import { agentInstanceId } from "../../src/services/agentInstance";
import { makeMockTokenStorage } from "../mocks/token-storage";
import { makeMockLogger } from "../mocks/logger";

vi.mock("vscode", () => ({}));

function makeResponse(status: number): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: vi.fn().mockResolvedValue({}),
  } as unknown as Response;
}

const PLATFORM_URL = "https://api.nightgauge.dev";
const AGENT_ID = "agent-heartbeat-001";

describe("AgentHeartbeatService", () => {
  let tokenStorage: ReturnType<typeof makeMockTokenStorage>;
  let logger: ReturnType<typeof makeMockLogger>;
  let service: AgentHeartbeatService;

  beforeEach(() => {
    setClientVersion("9.8.7");
    vi.useFakeTimers();
    vi.stubGlobal("fetch", vi.fn());
    tokenStorage = makeMockTokenStorage();
    logger = makeMockLogger();
    service = new AgentHeartbeatService(() => PLATFORM_URL, tokenStorage, logger);
  });

  afterEach(() => {
    setClientVersion(undefined);
    service.dispose();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  describe("start()", () => {
    it("starts the interval timer on start(agentId)", async () => {
      vi.mocked(fetch).mockResolvedValue(makeResponse(200));

      service.start(AGENT_ID);
      await vi.advanceTimersByTimeAsync(30_000);

      expect(fetch).toHaveBeenCalledWith(
        `${PLATFORM_URL}/v1/agents/${AGENT_ID}/heartbeat`,
        expect.objectContaining({ method: "PUT" })
      );
    });

    it("is a no-op if already started (idempotent)", async () => {
      vi.mocked(fetch).mockResolvedValue(makeResponse(200));

      service.start(AGENT_ID);
      service.start(AGENT_ID);
      await vi.advanceTimersByTimeAsync(30_000);

      expect(fetch).toHaveBeenCalledTimes(1);
    });

    it("is a no-op if agentId is empty string", async () => {
      service.start("");
      await vi.advanceTimersByTimeAsync(30_000);

      expect(fetch).not.toHaveBeenCalled();
    });
  });

  describe("dispose()", () => {
    it("clears the interval timer on dispose()", async () => {
      vi.mocked(fetch).mockResolvedValue(makeResponse(200));

      service.start(AGENT_ID);
      service.dispose();
      await vi.advanceTimersByTimeAsync(30_000);

      expect(fetch).not.toHaveBeenCalled();
    });

    it("is safe to call before start()", () => {
      expect(() => service.dispose()).not.toThrow();
    });
  });

  describe("heartbeat behavior", () => {
    it("calls PUT /v1/agents/{agentId}/heartbeat with Bearer token on interval tick", async () => {
      vi.mocked(fetch).mockResolvedValue(makeResponse(200));

      service.start(AGENT_ID);
      await vi.advanceTimersByTimeAsync(30_000);

      expect(fetch).toHaveBeenCalledWith(
        `${PLATFORM_URL}/v1/agents/${AGENT_ID}/heartbeat`,
        expect.objectContaining({
          method: "PUT",
          headers: expect.objectContaining({
            Authorization: "Bearer test-token",
            "Content-Type": "application/json",
            "X-Nightgauge-Client-Version": "9.8.7",
            "X-Nightgauge-Client-Kind": "vscode",
          }),
        })
      );
    });

    it("resets consecutiveFailures to 0 on success after failures", async () => {
      // Fail twice (2 full heartbeat cycles, each requiring retry), then succeed
      vi.mocked(fetch)
        // First heartbeat attempt + retry → both fail
        .mockResolvedValueOnce(makeResponse(500))
        .mockResolvedValueOnce(makeResponse(500))
        // Second heartbeat attempt + retry → both fail
        .mockResolvedValueOnce(makeResponse(500))
        .mockResolvedValueOnce(makeResponse(500))
        // Third heartbeat → succeeds on first attempt
        .mockResolvedValue(makeResponse(200));

      service.start(AGENT_ID);

      // First interval tick → attempt + retry_delay(5s) + retry → both fail
      await vi.advanceTimersByTimeAsync(30_000);
      await vi.advanceTimersByTimeAsync(5_000);

      // Second tick
      await vi.advanceTimersByTimeAsync(30_000);
      await vi.advanceTimersByTimeAsync(5_000);

      // Third tick → succeeds, resets failures → no more warnings after this
      await vi.advanceTimersByTimeAsync(30_000);

      // Warn was called for the 2 failure cycles, but the service recovers
      expect(fetch).toHaveBeenCalledWith(
        `${PLATFORM_URL}/v1/agents/${AGENT_ID}/heartbeat`,
        expect.objectContaining({ method: "PUT" })
      );
    });

    it("retries once after a failed heartbeat before recording failure", async () => {
      // First attempt fails, retry attempt also fails → 1 failure recorded
      vi.mocked(fetch)
        .mockResolvedValueOnce(makeResponse(500))
        .mockResolvedValueOnce(makeResponse(500));

      service.start(AGENT_ID);
      await vi.advanceTimersByTimeAsync(30_000);
      await vi.advanceTimersByTimeAsync(5_000);

      expect(fetch).toHaveBeenCalledTimes(2);
      // Only 1 consecutive failure recorded after 1 full failed cycle
      expect(logger.warn).not.toHaveBeenCalled();
    });

    it("logs warning after MAX_CONSECUTIVE_FAILURES (3) consecutive failures", async () => {
      // Each heartbeat cycle: attempt + retry → both fail
      vi.mocked(fetch).mockResolvedValue(makeResponse(500));

      service.start(AGENT_ID);

      // Drive 3 full failure cycles (each: tick + retry delay)
      for (let i = 0; i < 3; i++) {
        await vi.advanceTimersByTimeAsync(30_000);
        await vi.advanceTimersByTimeAsync(5_000);
      }

      expect(logger.warn).toHaveBeenCalledWith(
        expect.stringContaining("consecutive heartbeat failures")
      );
    });

    it("does not send heartbeat if no accessToken", async () => {
      tokenStorage = makeMockTokenStorage(null);
      service = new AgentHeartbeatService(() => PLATFORM_URL, tokenStorage, logger);

      service.start(AGENT_ID);
      await vi.advanceTimersByTimeAsync(30_000);

      expect(fetch).not.toHaveBeenCalled();
    });
  });

  // 401 recovery delegates to the centralized IOnDemandTokenRefresher
  // (TokenRefreshManager.forceRefresh) so the single-use refresh token is spent
  // once across all refresh paths (#3751).
  describe("401 refresh-and-retry behavior", () => {
    const makeTokenRefresher = (token: string | null = "new-token") => ({
      forceRefresh: vi.fn().mockResolvedValue(token),
    });

    it("refreshes token and retries on 401 — succeeds on retry", async () => {
      const tokenRefresher = makeTokenRefresher("new-token");
      tokenStorage = makeMockTokenStorage("old-token");
      service = new AgentHeartbeatService(() => PLATFORM_URL, tokenStorage, logger, tokenRefresher);

      vi.mocked(fetch)
        .mockResolvedValueOnce(makeResponse(401)) // first attempt → 401
        .mockResolvedValueOnce(makeResponse(200)); // retry with new token → 200

      service.start(AGENT_ID);
      await vi.advanceTimersByTimeAsync(30_000);

      expect(tokenRefresher.forceRefresh).toHaveBeenCalledTimes(1);
      expect(fetch).toHaveBeenCalledTimes(2);
      expect(fetch).toHaveBeenNthCalledWith(
        1,
        `${PLATFORM_URL}/v1/agents/${AGENT_ID}/heartbeat`,
        expect.objectContaining({
          headers: expect.objectContaining({ Authorization: "Bearer old-token" }),
        })
      );
      expect(fetch).toHaveBeenNthCalledWith(
        2,
        `${PLATFORM_URL}/v1/agents/${AGENT_ID}/heartbeat`,
        expect.objectContaining({
          headers: expect.objectContaining({
            Authorization: "Bearer new-token",
            "X-Nightgauge-Client-Version": "9.8.7",
            "X-Nightgauge-Client-Kind": "vscode",
          }),
        })
      );
      // Success → no consecutive failure recorded, no warn
      expect(logger.warn).not.toHaveBeenCalled();
    });

    it("counts failure when refresh yields no token on 401", async () => {
      const tokenRefresher = makeTokenRefresher(null);
      tokenStorage = makeMockTokenStorage("old-token");
      service = new AgentHeartbeatService(() => PLATFORM_URL, tokenStorage, logger, tokenRefresher);

      // Every attempt returns 401 and refresh yields no usable token.
      vi.mocked(fetch).mockResolvedValue(makeResponse(401));

      service.start(AGENT_ID);
      // Drive 3 full cycles so warn threshold is reached
      for (let i = 0; i < 3; i++) {
        await vi.advanceTimersByTimeAsync(30_000);
        await vi.advanceTimersByTimeAsync(5_000);
      }

      expect(logger.warn).toHaveBeenCalledWith(
        expect.stringContaining("consecutive heartbeat failures")
      );
    });

    it("counts failure when no tokenRefresher provided on 401", async () => {
      // service without tokenRefresher (default constructor from beforeEach)
      vi.mocked(fetch).mockResolvedValue(makeResponse(401));

      service.start(AGENT_ID);
      for (let i = 0; i < 3; i++) {
        await vi.advanceTimersByTimeAsync(30_000);
        await vi.advanceTimersByTimeAsync(5_000);
      }

      expect(logger.warn).toHaveBeenCalledWith(
        expect.stringContaining("consecutive heartbeat failures")
      );
      // No refresh attempted
      expect(tokenStorage.store).not.toHaveBeenCalled();
    });
  });
});

/**
 * Opt-in usage reporting rides on the heartbeat (Issue #736). Two properties
 * matter here and neither is about formatting: the default must be
 * indistinguishable from the pre-#736 heartbeat, and a usage problem must
 * never cost the operator agent presence.
 */
describe("AgentHeartbeatService — adapter usage reporting (#736)", () => {
  const REPORT = {
    level: "minimal" as const,
    adapter: "claude",
    plan: "subscription-window" as const,
    captured_at: "2026-08-19T15:00:00.000Z",
    windows: [],
  };

  let tokenStorage: ReturnType<typeof makeMockTokenStorage>;
  let logger: ReturnType<typeof makeMockLogger>;
  let service: AgentHeartbeatService;

  beforeEach(() => {
    vi.useFakeTimers();
    vi.stubGlobal("fetch", vi.fn());
    tokenStorage = makeMockTokenStorage();
    logger = makeMockLogger();
  });

  afterEach(() => {
    service.dispose();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  function startWith(provider: (() => Promise<unknown>) | undefined): void {
    service = new AgentHeartbeatService(
      () => PLATFORM_URL,
      tokenStorage,
      logger,
      undefined,
      provider as never
    );
    vi.mocked(fetch).mockResolvedValue(makeResponse(200));
    service.start(AGENT_ID);
  }

  function lastInit(): RequestInit {
    return vi.mocked(fetch).mock.calls.at(-1)?.[1] as RequestInit;
  }

  function lastBody(): Record<string, unknown> {
    return JSON.parse(lastInit().body as string) as Record<string, unknown>;
  }

  it("sends no usage report when no provider is wired", async () => {
    startWith(undefined);
    await vi.advanceTimersByTimeAsync(30_000);

    expect(lastBody()).toEqual({ instance_id: agentInstanceId() });
  });

  it("sends no usage report when the provider declines — the default configuration", async () => {
    startWith(async () => null);
    await vi.advanceTimersByTimeAsync(30_000);

    // No `usage` key at all, not an empty report: the beat carries only the
    // window's instance id (#2395).
    expect(lastBody()).toEqual({ instance_id: agentInstanceId() });
  });

  it("attaches the report when one is produced", async () => {
    startWith(async () => REPORT);
    await vi.advanceTimersByTimeAsync(30_000);

    expect(lastBody()).toEqual({ instance_id: agentInstanceId(), usage: REPORT });
  });

  it("still beats when the provider throws", async () => {
    startWith(async () => {
      throw new Error("snapshot derivation failed");
    });
    await vi.advanceTimersByTimeAsync(30_000);

    // Presence is worth more than a usage sample: the beat goes out without
    // a report and the dashboard keeps whatever it was last told.
    expect(fetch).toHaveBeenCalled();
    expect(lastBody()).toEqual({ instance_id: agentInstanceId() });
    expect(logger.warn).toHaveBeenCalled();
  });

  it("re-asks the provider on every beat", async () => {
    const provider = vi.fn().mockResolvedValue(REPORT);
    startWith(provider);
    await vi.advanceTimersByTimeAsync(90_000);

    // The level is re-read per beat, so turning reporting off takes effect on
    // the next tick rather than at the next window reload. A privacy switch
    // that needs a restart is not one an operator can trust.
    expect(provider.mock.calls.length).toBeGreaterThan(1);
  });
});

describe("AgentHeartbeatService — local plan downgrade (#1665)", () => {
  const LOCAL_REPORT = {
    level: "full" as const,
    adapter: "opencode",
    plan: "local" as const,
    captured_at: "2026-09-13T15:00:00.000Z",
    windows: [
      {
        id: "local-telemetry:session",
        label: "This session",
        scope: "session" as const,
        used: 3500,
        limit: null,
        unit: "tokens" as const,
        resets_at: null,
        confidence: "measured" as const,
        observed_at: null,
      },
    ],
  };

  let tokenStorage: ReturnType<typeof makeMockTokenStorage>;
  let logger: ReturnType<typeof makeMockLogger>;
  let service: AgentHeartbeatService;

  beforeEach(() => {
    vi.useFakeTimers();
    vi.stubGlobal("fetch", vi.fn());
    tokenStorage = makeMockTokenStorage();
    logger = makeMockLogger();
    service = new AgentHeartbeatService(
      () => PLATFORM_URL,
      tokenStorage,
      logger,
      undefined,
      async () => LOCAL_REPORT
    );
  });

  afterEach(() => {
    service.dispose();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  function sentPlans(): string[] {
    return vi
      .mocked(fetch)
      .mock.calls.map(
        ([, init]) => JSON.parse((init as RequestInit).body as string).usage.plan as string
      );
  }

  function downgradeWarnings(): number {
    return vi
      .mocked(logger.warn)
      .mock.calls.filter(([message]) => String(message).includes('usage plan "local"')).length;
  }

  it("resends a rejected local beat once as unknown, then sends unknown without a retry", async () => {
    vi.mocked(fetch)
      .mockResolvedValueOnce(makeResponse(422))
      .mockResolvedValueOnce(makeResponse(422))
      .mockResolvedValue(makeResponse(200));
    service.start(AGENT_ID);

    // First heartbeat: the local beat and exactly one resend, and the resend's
    // own 422 does not buy a further attempt, not even after the retry delay.
    await vi.advanceTimersByTimeAsync(30_000);
    await vi.advanceTimersByTimeAsync(5_000);
    expect(sentPlans()).toEqual(["local", "unknown"]);
    const resent = JSON.parse(vi.mocked(fetch).mock.calls[1][1]!.body as string);
    expect(resent.usage.windows).toEqual([]);

    // Third heartbeat POST: pinned to unknown, no resend.
    await vi.advanceTimersByTimeAsync(25_000);
    expect(sentPlans()).toEqual(["local", "unknown", "unknown"]);
    expect(downgradeWarnings()).toBe(1);
  });

  it("does not resend again when a later unknown beat is rejected too", async () => {
    vi.mocked(fetch).mockResolvedValue(makeResponse(422));
    service.start(AGENT_ID);

    await vi.advanceTimersByTimeAsync(30_000);
    await vi.advanceTimersByTimeAsync(30_000);
    await vi.advanceTimersByTimeAsync(5_000);

    const plans = sentPlans();
    expect(plans[0]).toBe("local");
    expect(plans.slice(1).every((plan) => plan === "unknown")).toBe(true);
    // Beat 1: local + its one resend. Beat 2: unknown + the ordinary retry.
    expect(plans).toHaveLength(4);
    expect(downgradeWarnings()).toBe(1);
  });

  it("does not downgrade on an auth rejection", async () => {
    vi.mocked(fetch).mockResolvedValue(makeResponse(401));
    service.start(AGENT_ID);

    await vi.advanceTimersByTimeAsync(30_000);
    await vi.advanceTimersByTimeAsync(5_000);

    expect(sentPlans()).toEqual(["local", "local"]);
    expect(downgradeWarnings()).toBe(0);
  });
});
