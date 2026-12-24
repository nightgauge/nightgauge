/**
 * PipelineBridge.test.ts — Unit tests for the PipelineBridge service.
 *
 * Tests the community skill fallback notification behavior added in Issue #1474.
 *
 * Coverage:
 *  - Shows warning notification when skillFallbackUsed=true
 *  - Does NOT show warning when skillFallbackUsed=false (or omitted)
 *  - Notification fires without blocking stage execution
 *  - "Reconnect" action handler calls offlineManager.start() when present
 *  - "Reconnect" action handler is a no-op when offlineManager is null
 *
 * @see Issue #1474 — Community Skill Fallback for Offline and Free Tier
 * @see src/services/PipelineBridge.ts — implementation under test
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";

// ─── Mocks ──────────────────────────────────────────────────────────────────

const mockShowWarningMessage = vi.fn();
const mockIpcCall = vi.fn();

vi.mock("vscode", () => ({
  window: {
    createOutputChannel: vi.fn(() => ({
      appendLine: vi.fn(),
      show: vi.fn(),
      clear: vi.fn(),
      dispose: vi.fn(),
    })),
    createStatusBarItem: vi.fn(() => ({
      text: "",
      tooltip: "",
      command: undefined,
      show: vi.fn(),
      hide: vi.fn(),
      dispose: vi.fn(),
    })),
    showWarningMessage: (...args: unknown[]) => mockShowWarningMessage(...args),
  },
  StatusBarAlignment: {
    Left: 1,
    Right: 2,
  },
  workspace: {
    workspaceFolders: [{ uri: { fsPath: "/mock/workspace" } }],
  },
}));

// Mock SkillRunner so no real Claude CLI is invoked
vi.mock("../../src/services/SkillRunner", () => ({
  SkillRunner: vi.fn(function () {
    return {
      runStage: vi.fn().mockResolvedValue({
        success: true,
        exitCode: 0,
        inputTokens: 100,
        outputTokens: 50,
      }),
      abort: vi.fn(),
      isRunning: false,
    };
  }),
}));

// Import after mocks
import { PipelineBridge } from "../../src/services/PipelineBridge";
import { Logger } from "../../src/utils/logger";

// ─── Helpers ────────────────────────────────────────────────────────────────

/** Minimal IpcClient stub with controllable event dispatch. */
function makeIpcClient() {
  const handlers = new Map<string, (data: unknown) => void>();
  return {
    on: vi.fn((event: string, handler: (data: unknown) => void) => {
      handlers.set(event, handler);
      return { dispose: vi.fn() };
    }),
    call: mockIpcCall.mockResolvedValue({}),
    emit: (event: string, data: unknown) => {
      handlers.get(event)?.(data);
    },
    _handlers: handlers,
  };
}

/** Minimal OfflineManager stub. */
function makeOfflineManager() {
  return {
    start: vi.fn(),
    register: vi.fn(),
    getStrategy: vi.fn(),
    state: "online" as const,
    dispose: vi.fn(),
  };
}

function createLogger(): Logger {
  return new Logger("PipelineBridge-Test");
}

type FakeIpcClient = ReturnType<typeof makeIpcClient>;

/** Build base IPC runStage params. */
function makeRunStageParams(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    stage: "feature-dev",
    issueNumber: 42,
    model: "claude-sonnet-4-20250514",
    timeoutMs: 60_000,
    worktreeDir: "/mock/worktree",
    repo: "nightgauge/test",
    // Required on the wire since ADR-017 step 0b — the Go emitter refuses to
    // dispatch a stage without one, so no real event omits it.
    runId: "01890a5d-ac96-774b-bcce-b302099a8057",
    ...overrides,
  };
}

// ─── Tests ───────────────────────────────────────────────────────────────────

describe("PipelineBridge — skillFallbackUsed notification", () => {
  let ipc: FakeIpcClient;
  let logger: Logger;
  let offlineManager: ReturnType<typeof makeOfflineManager>;

  beforeEach(() => {
    vi.clearAllMocks();
    ipc = makeIpcClient();
    logger = createLogger();
    offlineManager = makeOfflineManager();
    mockShowWarningMessage.mockResolvedValue(undefined);
  });

  // ── Notification shown ─────────────────────────────────────────────────

  it("shows warning notification when skillFallbackUsed=true", async () => {
    new PipelineBridge(ipc as any, logger, null, null, offlineManager as any);

    const params = makeRunStageParams({ skillFallbackUsed: true });
    ipc.emit("pipeline.runStage", params);

    // Allow microtasks to flush
    await vi.waitFor(() => {
      expect(mockShowWarningMessage).toHaveBeenCalledWith(
        "Using community skill — platform unavailable",
        "Reconnect"
      );
    });
  });

  it("does NOT show warning when skillFallbackUsed=false", async () => {
    new PipelineBridge(ipc as any, logger, null, null, offlineManager as any);

    const params = makeRunStageParams({ skillFallbackUsed: false });
    ipc.emit("pipeline.runStage", params);

    await vi.waitFor(() => {
      expect(mockIpcCall).toHaveBeenCalledWith("pipeline.stageResult", expect.any(Object));
    });

    expect(mockShowWarningMessage).not.toHaveBeenCalled();
  });

  it("does NOT show warning when skillFallbackUsed is omitted", async () => {
    new PipelineBridge(ipc as any, logger, null, null, offlineManager as any);

    const params = makeRunStageParams(); // no skillFallbackUsed field
    ipc.emit("pipeline.runStage", params);

    await vi.waitFor(() => {
      expect(mockIpcCall).toHaveBeenCalledWith("pipeline.stageResult", expect.any(Object));
    });

    expect(mockShowWarningMessage).not.toHaveBeenCalled();
  });

  // ── Non-blocking ───────────────────────────────────────────────────────

  it("stage execution proceeds without waiting for notification dismissal", async () => {
    // showWarningMessage never resolves (simulates user ignoring the prompt)
    mockShowWarningMessage.mockReturnValue(new Promise(() => {}));

    new PipelineBridge(ipc as any, logger, null, null, offlineManager as any);

    const params = makeRunStageParams({ skillFallbackUsed: true });
    ipc.emit("pipeline.runStage", params);

    // pipeline.stageResult must still be sent even though notification is pending
    await vi.waitFor(() => {
      expect(mockIpcCall).toHaveBeenCalledWith(
        "pipeline.stageResult",
        expect.objectContaining({ issueNumber: 42, success: true })
      );
    });
  });

  // ── Reconnect action handler ───────────────────────────────────────────

  it("calls offlineManager.start() when user clicks Reconnect", async () => {
    mockShowWarningMessage.mockResolvedValue("Reconnect");

    new PipelineBridge(ipc as any, logger, null, null, offlineManager as any);

    const params = makeRunStageParams({ skillFallbackUsed: true });
    ipc.emit("pipeline.runStage", params);

    await vi.waitFor(() => {
      expect(offlineManager.start).toHaveBeenCalledTimes(1);
    });
  });

  it("does NOT call offlineManager.start() when user dismisses without clicking Reconnect", async () => {
    mockShowWarningMessage.mockResolvedValue(undefined); // dismissed

    new PipelineBridge(ipc as any, logger, null, null, offlineManager as any);

    const params = makeRunStageParams({ skillFallbackUsed: true });
    ipc.emit("pipeline.runStage", params);

    await vi.waitFor(() => {
      expect(mockShowWarningMessage).toHaveBeenCalled();
    });

    // Give the .then() a chance to run
    await Promise.resolve();

    expect(offlineManager.start).not.toHaveBeenCalled();
  });

  it("is a no-op when offlineManager is null and user clicks Reconnect", async () => {
    mockShowWarningMessage.mockResolvedValue("Reconnect");

    // No offlineManager injected
    new PipelineBridge(ipc as any, logger, null, null, null);

    const params = makeRunStageParams({ skillFallbackUsed: true });
    ipc.emit("pipeline.runStage", params);

    // Should not throw — optional chaining handles null offlineManager
    await vi.waitFor(() => {
      expect(mockShowWarningMessage).toHaveBeenCalled();
    });
  });
});

describe("PipelineBridge — error classification in stageResult (Issue #2573)", () => {
  let ipc: FakeIpcClient;
  let logger: Logger;

  beforeEach(() => {
    vi.clearAllMocks();
    ipc = makeIpcClient();
    logger = createLogger();
  });

  it("includes errorCategory and retryAfterMs in pipeline.stageResult when present", async () => {
    // Mock SkillRunner to return a result with error classification
    const { SkillRunner: MockSkillRunner } = await import("../../src/services/SkillRunner");
    vi.mocked(MockSkillRunner).mockImplementation(function () {
      return {
        runStage: vi.fn().mockResolvedValue({
          success: false,
          exitCode: 1,
          inputTokens: 100,
          outputTokens: 50,
          cacheReadTokens: 0,
          cacheCreationTokens: 0,
          costUsd: 0.01,
          durationMs: 5000,
          errorCategory: "rate_limit",
          retryAfterMs: 300000,
        }),
        abort: vi.fn(),
        isRunning: false,
      } as any;
    });

    new PipelineBridge(ipc as any, logger);

    const params = makeRunStageParams();
    ipc.emit("pipeline.runStage", params);

    await vi.waitFor(() => {
      expect(mockIpcCall).toHaveBeenCalledWith(
        "pipeline.stageResult",
        expect.objectContaining({
          errorCategory: "rate_limit",
          retryAfterMs: 300000,
        })
      );
    });
  });

  it("finalizes the last running phase when the stage completes (no orphan spinner)", async () => {
    // The phase tracker only completes phase N when N+1 starts. The terminal
    // phase of a stage therefore needs an explicit close at stage end, or the
    // tree view spinner outlives the stage transition. Regression coverage for
    // the Go-driven path: the legacy HeadlessOrchestrator path already calls
    // completeStagePhases in onStageComplete; PipelineBridge must too.
    const { SkillRunner: MockSkillRunner } = await import("../../src/services/SkillRunner");
    vi.mocked(MockSkillRunner).mockImplementation(function () {
      return {
        runStage: vi.fn(async (_params: unknown, callbacks: any) => {
          // Simulate the skill emitting a single phase marker mid-stage.
          callbacks.onStdout?.(
            "feature-dev",
            '<!-- phase:start name="write-dev-context" index=16 total=17 stage="feature-dev" -->\n'
          );
          // Yield so the stream handler/phase tracker process the marker
          // before the runStage promise resolves and we hit the
          // post-stage completeStagePhases call.
          await Promise.resolve();
          return {
            success: true,
            exitCode: 0,
            inputTokens: 100,
            outputTokens: 50,
            cacheReadTokens: 0,
            cacheCreationTokens: 0,
            costUsd: 0.01,
            durationMs: 5000,
          };
        }),
        abort: vi.fn(),
        isRunning: false,
      } as any;
    });

    const stateService = {
      startPhase: vi.fn().mockResolvedValue(undefined),
      completePhase: vi.fn().mockResolvedValue(undefined),
      skipPhase: vi.fn().mockResolvedValue(undefined),
      markPhaseUnreported: vi.fn().mockResolvedValue(undefined),
    };

    const outputWindow = {
      show: vi.fn(),
      setIssueNumber: vi.fn(),
      updateStageStatus: vi.fn(),
      appendLine: vi.fn(),
      addStallWarning: vi.fn(),
      removeStallWarnings: vi.fn(),
    };

    new PipelineBridge(ipc as any, logger, stateService as any, null, null, outputWindow as any);

    const params = makeRunStageParams({ stage: "feature-dev" });
    ipc.emit("pipeline.runStage", params);

    // Wait for the terminal pipeline.stageResult to confirm the stage finished.
    await vi.waitFor(() => {
      expect(mockIpcCall).toHaveBeenCalledWith(
        "pipeline.stageResult",
        expect.objectContaining({ stage: "feature-dev", success: true })
      );
    });

    // The phase tracker enqueues mutations on a per-stage promise chain.
    // Drain microtasks until completePhase fires (or fail loudly).
    await vi.waitFor(() => {
      expect(stateService.completePhase).toHaveBeenCalledWith(
        "feature-dev",
        "write-dev-context",
        expect.any(Number)
      );
    });
  });

  it("does not include errorCategory when stage succeeds", async () => {
    // Reset SkillRunner mock to return success
    const { SkillRunner: MockSkillRunner } = await import("../../src/services/SkillRunner");
    vi.mocked(MockSkillRunner).mockImplementation(function () {
      return {
        runStage: vi.fn().mockResolvedValue({
          success: true,
          exitCode: 0,
          inputTokens: 100,
          outputTokens: 50,
          cacheReadTokens: 0,
          cacheCreationTokens: 0,
          costUsd: 0.01,
          durationMs: 5000,
        }),
        abort: vi.fn(),
        isRunning: false,
      } as any;
    });

    new PipelineBridge(ipc as any, logger);

    const params = makeRunStageParams();
    ipc.emit("pipeline.runStage", params);

    await vi.waitFor(() => {
      expect(mockIpcCall).toHaveBeenCalledWith(
        "pipeline.stageResult",
        expect.objectContaining({ success: true })
      );
    });

    // errorCategory should be undefined on success
    const stageResultCall = mockIpcCall.mock.calls.find(
      (c: unknown[]) => c[0] === "pipeline.stageResult"
    );
    expect(stageResultCall?.[1]?.errorCategory).toBeUndefined();
  });
});

// Issue #3619 — 5xx backoff in PipelineBridge.handleRunStage()
// Verifies that transient Anthropic 5xx errors trigger exponential backoff
// retries inside the TS execution layer before forwarding the final result
// to Go. This mirrors the HeadlessOrchestrator path so the Go scheduler
// never sees intermediate failures.
describe("PipelineBridge — 5xx backoff (Issue #3619)", () => {
  let ipc: FakeIpcClient;
  let logger: Logger;

  beforeEach(() => {
    vi.clearAllMocks();
    vi.useFakeTimers();
    ipc = makeIpcClient();
    logger = createLogger();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("retries on 5xx up to max_auto_attempts with backoff before forwarding failure", async () => {
    const { SkillRunner: MockSkillRunner } = await import("../../src/services/SkillRunner");
    let callCount = 0;
    vi.mocked(MockSkillRunner).mockImplementation(function () {
      return {
        runStage: vi.fn(async () => {
          callCount++;
          if (callCount <= 2) {
            return {
              success: false,
              exitCode: 1,
              inputTokens: 100,
              outputTokens: 50,
              cacheReadTokens: 0,
              cacheCreationTokens: 0,
              costUsd: 0.01,
              errorText: "API Error: 500 Internal Server Error",
            };
          }
          return {
            success: true,
            exitCode: 0,
            inputTokens: 100,
            outputTokens: 50,
            cacheReadTokens: 0,
            cacheCreationTokens: 0,
            costUsd: 0.01,
          };
        }),
        abort: vi.fn(),
        isRunning: false,
      } as any;
    });

    new PipelineBridge(ipc as any, logger);
    const params = makeRunStageParams();
    ipc.emit("pipeline.runStage", params);

    // Drain two backoff delays (5s each with default config)
    await vi.runAllTimersAsync();

    await vi.waitFor(() => {
      expect(mockIpcCall).toHaveBeenCalledWith(
        "pipeline.stageResult",
        expect.objectContaining({ success: true })
      );
    });

    // pipeline.stageResult must be called exactly once — Go never sees the intermediate failures
    expect(
      mockIpcCall.mock.calls.filter((c: unknown[]) => c[0] === "pipeline.stageResult")
    ).toHaveLength(1);
    // SkillRunner was called 3 times total (2 failures + 1 success)
    expect(callCount).toBe(3);
  });

  it("forwards failure immediately when max_auto_attempts exhausted", async () => {
    const { SkillRunner: MockSkillRunner } = await import("../../src/services/SkillRunner");
    let callCount = 0;
    vi.mocked(MockSkillRunner).mockImplementation(function () {
      return {
        runStage: vi.fn(async () => {
          callCount++;
          return {
            success: false,
            exitCode: 1,
            inputTokens: 100,
            outputTokens: 50,
            cacheReadTokens: 0,
            cacheCreationTokens: 0,
            costUsd: 0.01,
            errorText: "API Error: 502 Bad Gateway",
          };
        }),
        abort: vi.fn(),
        isRunning: false,
      } as any;
    });

    new PipelineBridge(ipc as any, logger);
    const params = makeRunStageParams();
    ipc.emit("pipeline.runStage", params);

    await vi.runAllTimersAsync();

    await vi.waitFor(() => {
      expect(mockIpcCall).toHaveBeenCalledWith(
        "pipeline.stageResult",
        expect.objectContaining({ success: false })
      );
    });

    // One final result forwarded to Go
    expect(
      mockIpcCall.mock.calls.filter((c: unknown[]) => c[0] === "pipeline.stageResult")
    ).toHaveLength(1);
    // initial attempt + max_auto_attempts (3) retries = 4 total calls
    expect(callCount).toBe(4);
  });

  it("does NOT retry non-5xx failures — pass through immediately", async () => {
    const { SkillRunner: MockSkillRunner } = await import("../../src/services/SkillRunner");
    let callCount = 0;
    vi.mocked(MockSkillRunner).mockImplementation(function () {
      return {
        runStage: vi.fn(async () => {
          callCount++;
          return {
            success: false,
            exitCode: 1,
            inputTokens: 100,
            outputTokens: 50,
            cacheReadTokens: 0,
            cacheCreationTokens: 0,
            costUsd: 0.01,
            errorText: "Validation failed: missing acceptance criteria",
          };
        }),
        abort: vi.fn(),
        isRunning: false,
      } as any;
    });

    new PipelineBridge(ipc as any, logger);
    const params = makeRunStageParams();
    ipc.emit("pipeline.runStage", params);

    await vi.waitFor(() => {
      expect(mockIpcCall).toHaveBeenCalledWith(
        "pipeline.stageResult",
        expect.objectContaining({ success: false })
      );
    });

    // No backoff — called exactly once
    expect(callCount).toBe(1);
  });
});

describe("PipelineBridge — rate-limit messages (#4398)", () => {
  afterEach(() => vi.clearAllMocks());

  it.each([
    [
      "limited",
      97,
      "\u23F8 Pipeline paused \u2014 rate limited (five_hour)\n   Utilization: 97%\n   Resuming in ~1m",
    ],
    [
      "limited",
      undefined,
      "\u23F8 Pipeline paused \u2014 rate limited (five_hour)\n   Resuming in ~1m",
    ],
    [
      "limited",
      0,
      "\u23F8 Pipeline paused \u2014 rate limited (five_hour)\n   Utilization: 0%\n   Resuming in ~1m",
    ],
    ["allowed", 0, "\u26A0 Approaching rate limit (five_hour). Utilization: 0%"],
    ["allowed", undefined, "\u26A0 Approaching rate limit (five_hour)."],
  ])("status %s with utilization %s", async (status, utilization, expected) => {
    const { SkillRunner: MockSkillRunner } = await import("../../src/services/SkillRunner");
    vi.mocked(MockSkillRunner).mockImplementation(function () {
      return {
        runStage: vi.fn(async (_params: unknown, callbacks: any) => {
          callbacks.onRateLimitEvent({
            resetsAt: 1786001400,
            rateLimitType: "five_hour",
            utilization,
            status,
            isUsingOverage: false,
            waitMs: 60_000,
          });
          return { success: true, exitCode: 0, inputTokens: 1, outputTokens: 1 };
        }),
        abort: vi.fn(),
        isRunning: false,
      } as any;
    });
    const outputWindow = {
      show: vi.fn(),
      setIssueNumber: vi.fn(),
      updateStageStatus: vi.fn(),
      appendLine: vi.fn(),
      addStallWarning: vi.fn(),
      removeStallWarnings: vi.fn(),
    };
    const ipc = makeIpcClient();
    new PipelineBridge(ipc as any, createLogger(), null, null, null, outputWindow as any);

    ipc.emit("pipeline.runStage", makeRunStageParams());

    await vi.waitFor(() =>
      expect(mockIpcCall).toHaveBeenCalledWith("pipeline.stageResult", expect.anything())
    );
    const messages = outputWindow.appendLine.mock.calls
      .map(([text]) => String(text))
      .filter((text) => text.includes("rate limit") || text.includes("rate limited"));
    expect(messages).toHaveLength(1);
    expect(messages[0]).toBe(expected);
  });
});

// Issue #3605 — verify the stage-exit diagnostic fields populated by the
// SkillRunner are forwarded verbatim into the pipeline.stageResult IPC call
// so the Go scheduler can persist them in the daily JSONL exit-record.
describe("PipelineBridge — stage-exit diagnostic forwarding (Issue #3605)", () => {
  let ipc: FakeIpcClient;
  let logger: Logger;

  beforeEach(() => {
    vi.clearAllMocks();
    ipc = makeIpcClient();
    logger = createLogger();
  });

  it("forwards signal / signalSource / idleMsAtExit / lastBashCommand / stopHookErrored / stderrTail verbatim", async () => {
    const { SkillRunner: MockSkillRunner } = await import("../../src/services/SkillRunner");
    vi.mocked(MockSkillRunner).mockImplementation(function () {
      return {
        runStage: vi.fn().mockResolvedValue({
          success: false,
          exitCode: 137,
          inputTokens: 1000,
          outputTokens: 200,
          cacheReadTokens: 5000,
          cacheCreationTokens: 80,
          costUsd: 0.42,
          durationMs: 397_123,
          errorText: "[stall-killed] feature-dev terminated",
          // ── Diagnostic fields under test
          sessionId: "abc-123",
          signal: "SIGKILL",
          signalSource: "stall-kill",
          elapsedMs: 397_123,
          idleMsAtExit: 4_521,
          lastBashCommand: "nightgauge project move-status 3591 in-progress",
          lastBashExit: 1,
          recentBash: [
            { cmd: "npm run -w packages/nightgauge vitest run", exit: 0 },
            { cmd: "nightgauge project move-status 3591 in-progress", exit: 1 },
          ],
          stopHookErrored: true,
          stderrTail: "[skillRunner] Stage exceeded stall idle threshold (20m).",
        }),
        abort: vi.fn(),
        isRunning: false,
      } as any;
    });

    new PipelineBridge(ipc as any, logger);

    const params = makeRunStageParams();
    ipc.emit("pipeline.runStage", params);

    await vi.waitFor(() => {
      expect(mockIpcCall).toHaveBeenCalledWith(
        "pipeline.stageResult",
        expect.objectContaining({
          sessionId: "abc-123",
          signal: "SIGKILL",
          signalSource: "stall-kill",
          elapsedMs: 397_123,
          idleMsAtExit: 4_521,
          lastBashCommand: "nightgauge project move-status 3591 in-progress",
          lastBashExit: 1,
          // #156: additive — the single-slot fields above keep their meaning,
          // and the ring carries the context they cannot.
          recentBash: [
            { cmd: "npm run -w packages/nightgauge vitest run", exit: 0 },
            { cmd: "nightgauge project move-status 3591 in-progress", exit: 1 },
          ],
          stopHookErrored: true,
          stderrTail: "[skillRunner] Stage exceeded stall idle threshold (20m).",
          cacheCreationTokens: 80,
        })
      );
    });
  });

  // The catch path is the one that matters most: it runs when the stage threw,
  // which is exactly when an operator needs to know what the agent was doing.
  // It previously forwarded only tokens + errorText, so every exit record born
  // on this path named the failure and its cost but could not say what command
  // was in flight — causation had to be reconstructed by hand from raw session
  // logs. Reachable whenever SkillRunner returns a result and a later step in
  // the try block throws. (#147)
  it("forwards forensic anchors on the CATCH path when a later step throws", async () => {
    const { SkillRunner: MockSkillRunner } = await import("../../src/services/SkillRunner");
    vi.mocked(MockSkillRunner).mockImplementation(function () {
      return {
        runStage: vi.fn().mockResolvedValue({
          success: false,
          exitCode: 143,
          inputTokens: 212,
          outputTokens: 63_293,
          cacheReadTokens: 16_654_393,
          cacheCreationTokens: 222_112,
          costUsd: 7.28,
          durationMs: 2_400_980,
          errorText: "[runaway-progress] feature-validate terminated",
          sessionId: "ddfe5686-ba8e-4ce8-93b7-a27794bc0396",
          signal: "SIGTERM",
          signalSource: "runaway-progress",
          elapsedMs: 2_400_980,
          idleMsAtExit: 621,
          lastBashCommand: "flutter test integration_test/app_e2e/scoring_test.dart",
          lastBashExit: 1,
          recentBash: [
            { cmd: "flutter pub get", exit: 0 },
            { cmd: "flutter test integration_test/app_e2e/scoring_test.dart", exit: 1 },
          ],
          stopHookErrored: false,
          stderrTail: "Timed out after 30s waiting for: finder to match: widget with key",
        }),
        abort: vi.fn(),
        isRunning: false,
      } as any;
    });

    // Make the FIRST stageResult call throw so control reaches the catch path;
    // the catch's own call must still succeed or there is nothing to assert.
    let stageResultCalls = 0;
    mockIpcCall.mockImplementation(async (method: string) => {
      if (method === "pipeline.stageResult") {
        stageResultCalls += 1;
        if (stageResultCalls === 1) throw new Error("transport blip");
      }
      return {};
    });

    new PipelineBridge(ipc as any, logger);
    ipc.emit("pipeline.runStage", makeRunStageParams());

    await vi.waitFor(() => expect(stageResultCalls).toBe(2));

    const catchCall = mockIpcCall.mock.calls.filter(
      (c: unknown[]) => c[0] === "pipeline.stageResult"
    )[1];
    const payload = catchCall?.[1] as Record<string, unknown> | undefined;

    // The whole point of the record: what was it doing when it died?
    expect(payload?.lastBashCommand).toBe(
      "flutter test integration_test/app_e2e/scoring_test.dart"
    );
    expect(payload?.stderrTail).toBe(
      "Timed out after 30s waiting for: finder to match: widget with key"
    );
    expect(payload?.lastBashExit).toBe(1);
    // #156: the catch path must carry the ring too. #149 was a dropped
    // catch-path branch and #154 was a layer skipped in the middle; a field
    // that reaches Go only on the success path is a field that is absent from
    // exactly the records a post-mortem opens.
    expect(payload?.recentBash).toEqual([
      { cmd: "flutter pub get", exit: 0 },
      { cmd: "flutter test integration_test/app_e2e/scoring_test.dart", exit: 1 },
    ]);
    // And the surrounding context that makes it interpretable.
    expect(payload?.signalSource).toBe("runaway-progress");
    expect(payload?.sessionId).toBe("ddfe5686-ba8e-4ce8-93b7-a27794bc0396");
    expect(payload?.idleMsAtExit).toBe(621);
    expect(payload?.success).toBe(false);
  });

  it("omits diagnostic fields when SkillRunner leaves them undefined (healthy run)", async () => {
    const { SkillRunner: MockSkillRunner } = await import("../../src/services/SkillRunner");
    vi.mocked(MockSkillRunner).mockImplementation(function () {
      return {
        runStage: vi.fn().mockResolvedValue({
          success: true,
          exitCode: 0,
          inputTokens: 1000,
          outputTokens: 200,
          cacheReadTokens: 5000,
          cacheCreationTokens: 0,
          costUsd: 0.12,
          durationMs: 5_000,
          // No signal / signalSource / lastBashCommand etc. — healthy run.
        }),
        abort: vi.fn(),
        isRunning: false,
      } as any;
    });

    new PipelineBridge(ipc as any, logger);

    const params = makeRunStageParams();
    ipc.emit("pipeline.runStage", params);

    await vi.waitFor(() => {
      expect(mockIpcCall).toHaveBeenCalledWith(
        "pipeline.stageResult",
        expect.objectContaining({ success: true })
      );
    });
    const stageResultCall = mockIpcCall.mock.calls.find(
      (c: unknown[]) => c[0] === "pipeline.stageResult"
    );
    const payload = stageResultCall?.[1] as Record<string, unknown> | undefined;
    expect(payload?.signal).toBeUndefined();
    expect(payload?.signalSource).toBeUndefined();
    expect(payload?.lastBashCommand).toBeUndefined();
    expect(payload?.recentBash).toBeUndefined();
    expect(payload?.stopHookErrored).toBeUndefined();
    expect(payload?.stderrTail).toBeUndefined();
  });
});

// ─────────────────────────────────────────────────────────────────────────
// License status forwarding (Issue #4156)
// ─────────────────────────────────────────────────────────────────────────

describe("PipelineBridge — license status forwarding (Issue #4156)", () => {
  let ipc: FakeIpcClient;
  let logger: Logger;

  beforeEach(() => {
    vi.clearAllMocks();
    ipc = makeIpcClient();
    logger = createLogger();
  });

  /** Minimal LicensePreflight stub returning a fixed validate() result. */
  function makeLicensePreflight(result: Record<string, unknown>) {
    return {
      clearCache: vi.fn(),
      validate: vi.fn().mockResolvedValue(result),
    };
  }

  async function emitValidateLicenseAndAwaitResult(issueNumber = 42) {
    ipc.emit("pipeline.validateLicense", { issueNumber });
    await vi.waitFor(() => {
      expect(mockIpcCall).toHaveBeenCalledWith("pipeline.licenseResult", expect.anything());
    });
    const call = mockIpcCall.mock.calls.find((c: unknown[]) => c[0] === "pipeline.licenseResult");
    return call?.[1] as Record<string, unknown> | undefined;
  }

  it("forwards a confirmed status (active) verbatim", async () => {
    const licensePreflight = makeLicensePreflight({
      allowed: true,
      tier: "pro",
      cacheUntil: "2099-01-01T00:00:00Z",
      status: "active",
      offline: false,
    });
    new PipelineBridge(ipc as any, logger, null, licensePreflight as any);

    const payload = await emitValidateLicenseAndAwaitResult();
    expect(payload?.status).toBe("active");
    expect(payload?.allowed).toBe(true);
  });

  it("forwards a confirmed revoked status so Go can cache it", async () => {
    const licensePreflight = makeLicensePreflight({
      allowed: false,
      tier: "community",
      cacheUntil: "2099-01-01T00:00:00Z",
      status: "revoked",
      reason: "Your license has been revoked. Contact support for assistance.",
      actionUrl: "https://github.com/nightgauge/nightgauge/issues",
      offline: false,
    });
    new PipelineBridge(ipc as any, logger, null, licensePreflight as any);

    const payload = await emitValidateLicenseAndAwaitResult();
    expect(payload?.status).toBe("revoked");
    expect(payload?.allowed).toBe(false);
  });

  it("withholds status when the result is offline/degraded, even though the UI-facing status says community", async () => {
    // LicensePreflight.communityResult() reports status:"community" for
    // rendering purposes even on a network failure — PipelineBridge must NOT
    // forward that as a confirmed status, or it would overwrite Go's cached
    // last-confirmed-revoked/suspended status with a spurious "clean" one.
    const licensePreflight = makeLicensePreflight({
      allowed: true,
      tier: "community",
      cacheUntil: "2099-01-01T00:00:00Z",
      status: "community",
      offline: true,
    });
    new PipelineBridge(ipc as any, logger, null, licensePreflight as any);

    const payload = await emitValidateLicenseAndAwaitResult();
    expect(payload?.status).toBe("");
  });

  it("sends status=community when no LicensePreflight is configured (CLI mode)", async () => {
    new PipelineBridge(ipc as any, logger, null, null);

    const payload = await emitValidateLicenseAndAwaitResult();
    expect(payload?.status).toBe("community");
    expect(payload?.allowed).toBe(true);
    expect(payload?.tier).toBe("community");
  });
});

// ─── Run identity mapping (#370 / ADR-017 step 0b) ───────────────────────────

describe("PipelineBridge — run identity mapping (#370 / ADR-017 step 0b)", () => {
  let ipc: FakeIpcClient;
  let logger: Logger;

  beforeEach(() => {
    vi.clearAllMocks();
    ipc = makeIpcClient();
    logger = createLogger();
  });

  // The bridge is the only construction site of SkillRunner's RunStageParams,
  // and the id it forwards is the one the Go scheduler minted. If this mapping
  // drops, the stage subprocess loses NIGHTGAUGE_RUN_ID and the SDK
  // TraceRecorder silently disables — no error, no failing spawn, just a run
  // that records nothing. Verbatim forwarding is the whole contract.
  it("forwards ipcParams.runId onto the SkillRunner params", async () => {
    const { SkillRunner: MockSkillRunner } = await import("../../src/services/SkillRunner");
    let seenParams: { runId?: string } | undefined;
    vi.mocked(MockSkillRunner).mockImplementation(function () {
      return {
        runStage: vi.fn(async (p: { runId?: string }) => {
          seenParams = p;
          return {
            success: true,
            exitCode: 0,
            inputTokens: 100,
            outputTokens: 50,
          };
        }),
        abort: vi.fn(),
        isRunning: false,
      } as any;
    });

    new PipelineBridge(ipc as any, logger);

    ipc.emit(
      "pipeline.runStage",
      makeRunStageParams({ runId: "01890a5d-ac96-774b-bcce-b302099a8057" })
    );

    await vi.waitFor(() => {
      expect(mockIpcCall).toHaveBeenCalledWith("pipeline.stageResult", expect.any(Object));
    });

    expect(seenParams?.runId).toBe("01890a5d-ac96-774b-bcce-b302099a8057");
  });
});

// #1656: the adapter pin reaches every pipeline stage, not only refinement.
// Before #1656 handleRunStage built its RunStageParams without it, so neither
// a #1545 cap hop nor a remote run request's pin ever reached SkillRunner.
describe("PipelineBridge — adapter pin forwarding (#1545, #1656)", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  async function forwardedParams(overrides: Record<string, unknown>) {
    const { SkillRunner } = await import("../../src/services/SkillRunner");
    const runStage = vi.fn().mockResolvedValue({
      success: true,
      exitCode: 0,
      inputTokens: 1,
      outputTokens: 1,
    });
    vi.mocked(SkillRunner).mockImplementation(function () {
      return { runStage, abort: vi.fn(), isRunning: false } as any;
    });
    const ipc = makeIpcClient();
    new PipelineBridge(ipc as any, createLogger(), null, null, makeOfflineManager() as any);
    ipc.emit("pipeline.runStage", makeRunStageParams(overrides));
    await vi.waitFor(() => expect(runStage).toHaveBeenCalledTimes(1));
    return runStage.mock.calls[0][0];
  }

  it("forwards a remote run request's pin and its requested mark", async () => {
    const params = await forwardedParams({
      adapterPin: "opencode",
      adapterPinRequested: true,
      model: "lmstudio/qwen/qwen3.8-27b",
    });
    expect(params.adapterPin).toBe("opencode");
    expect(params.adapterPinRequested).toBe(true);
    expect(params.model).toBe("lmstudio/qwen/qwen3.8-27b");
  });

  it("forwards a cap hop's pin without the requested mark", async () => {
    const params = await forwardedParams({ adapterPin: "codex" });
    expect(params.adapterPin).toBe("codex");
    expect(params.adapterPinRequested).toBeUndefined();
  });

  it("forwards no pin on an ordinary dispatch", async () => {
    const params = await forwardedParams({});
    expect(params.adapterPin).toBeUndefined();
    expect(params.adapterPinRequested).toBeUndefined();
  });
});
