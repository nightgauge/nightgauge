/**
 * HeadlessOrchestrator.providerKeyGrant.test.ts
 *
 * Issue #4227 (step 3 of #4222) — the TS orchestrator must treat the stored
 * provider key exactly the way the Go scheduler treats it:
 *
 *   - when the daemon advertises `provider_key_grant`, ask for the key
 *     (`providerKey.acquire`) BEFORE the stage spawn, carrying the run id, the
 *     issue's repo, the stage and the execution adapter;
 *   - hand the granted one-shot env file's delivery object to the spawner as
 *     the LAST argument of `runStageSkillHeadless` (the spawner mutates
 *     `applied` in place when the file's variables reach the spawn env);
 *   - a `halt` from the gate stops the stage before the spawn — no subprocess,
 *     no settle, the stage fails with `[provider-key-halt]`;
 *   - settle the grant EXACTLY ONCE on every exit path, carrying that
 *     attempt's own BOOKED cost and the `[provider-billing]` rejection signal;
 *     an auto-retry settles its own grant, so only the resolved result's exit
 *     telemetry carries the sum (#4239);
 *   - an older daemon (no feature), an acquire error, no grant, or no run
 *     identity leaves the stage running exactly as it did before the wiring —
 *     no acquire, no settle, `providerEnv` undefined.
 *
 * The key VALUE never passes through this code: the grant carries a file PATH.
 *
 * @see internal/ipc/provider_key_grant.go — the daemon side (#4226)
 * @see services/SkillRunner.ts — the Go scheduler's own providerEnvFile use
 */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import * as fs from "fs";
import * as fsp from "fs/promises";
import * as os from "os";
import * as path from "path";
import { HeadlessOrchestrator } from "../../src/services/HeadlessOrchestrator";
import type { PipelineStateService, PipelineState } from "../../src/services/PipelineStateService";
import type { Logger } from "../../src/utils/logger";
import type { SkillRunResult } from "../../src/utils/skillRunner";
import { runStageSkillHeadless } from "../../src/utils/skillRunner";
import { fakeCloneLayout } from "../helpers/cloneLayout";

const ISSUE = 42;
const RUN_ID = "0192f8a0-0000-7000-8000-000000000042";
const GRANT_ID = "0192f8a0-0000-7000-8000-000000000427";
const ENV_FILE = "/tmp/nightgauge-provider-env-0427";
const REPO = "TestOrg/test-repo";

const ipc = vi.hoisted(() => ({
  supportsFeature: vi.fn(),
  providerKeyAcquire: vi.fn(),
  providerKeySettle: vi.fn(),
  diagnosticsRecordStageExit: vi.fn(),
  call: vi.fn(),
  on: vi.fn(),
}));

vi.mock("../../src/services/IpcClient", () => ({
  IpcClient: {
    getInstance: () => ipc,
  },
}));

// Skip the live-adapter auth preflight (no CLI auth in the test env).
vi.mock("../../src/utils/nightgaugeConfig", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../src/utils/nightgaugeConfig")>()),
  getSkipAuthPreflight: () => true,
  getAuditConfig: () => ({
    enabled: false,
    batchSize: 100,
    flushIntervalMs: 3_600_000,
    offlineQueuePath: "/tmp/provider-key-grant-audit.json",
    offlineQueueMaxSize: 10,
    retryMaxAttempts: 0,
    retryBackoffMs: 0,
    timeoutMs: 1_000,
  }),
}));

vi.mock("../../src/utils/rateLimitCircuitBreaker", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../src/utils/rateLimitCircuitBreaker")>()),
  tripBreakerIfRateLimited: vi.fn().mockResolvedValue(true),
}));

vi.mock("../../src/utils/skillRunner", () => ({
  hasActiveProcess: vi.fn().mockReturnValue(false),
  killAllActiveProcesses: vi.fn(),
  getActiveInteractiveProcess: vi.fn().mockReturnValue(null),
  runStageSkillHeadless: vi.fn(),
  getNextStage: vi.fn(),
  getStageLabel: vi.fn((stage: string) => stage),
  resolveModel: vi.fn().mockReturnValue({ model: "sonnet", source: "default" }),
}));

// Keep the deterministic pr-stage runners out of the picture.
vi.mock("../../src/services/BinaryResolver", () => ({
  BinaryResolver: { fromVSCode: () => ({ resolve: async () => null }) },
}));

vi.mock("child_process", async () => {
  const actual = await vi.importActual<typeof import("child_process")>("child_process");
  const kCustom = Symbol.for("nodejs.util.promisify.custom");

  const authStatus =
    "Logged in to github.com account testuser (keyring)\n" +
    "  Token: gho_fake\n  Token scopes: 'gist', 'read:org', 'repo', 'workflow'";
  const issueJson = '{"labels":[],"state":"OPEN","title":"Issue #42"}';

  const execMock: any = vi.fn();
  execMock[kCustom] = () => Promise.resolve({ stdout: authStatus, stderr: "" });

  const execFileMock: any = vi.fn();
  execFileMock[kCustom] = (_cmd: string, args: string[]) => {
    const a = args ?? [];
    if (a[0] === "repo" && a.includes(".nameWithOwner")) {
      return Promise.resolve({ stdout: REPO, stderr: "" });
    }
    return Promise.resolve({ stdout: issueJson, stderr: "" });
  };

  return {
    ...actual,
    exec: execMock,
    execFile: execFileMock,
    execSync: vi.fn().mockReturnValue(authStatus),
    execFileSync: vi.fn().mockReturnValue(issueJson),
  };
});

vi.mock("fs", async () => {
  const actual = await vi.importActual<typeof import("fs")>("fs");
  return {
    ...actual,
    existsSync: vi.fn().mockReturnValue(true),
    readFileSync: vi.fn().mockReturnValue("{}"),
    writeFileSync: vi.fn(),
    mkdirSync: vi.fn(),
    appendFileSync: vi.fn(),
  };
});

const ALL_STAGES_STATE: PipelineState = {
  issue_number: ISSUE,
  title: "Test issue",
  branch: "feat/42-test",
  started_at: "2026-01-01T00:00:00.000Z",
  stages: {
    "pipeline-start": { status: "complete", auto_retry_count: 0 },
    "issue-pickup": { status: "complete", auto_retry_count: 0 },
    "feature-planning": { status: "complete", auto_retry_count: 0 },
    // A high retry count keeps a failing stage on the permanent-failure path:
    // these tests pin settle behaviour, not the backoff sleep of a retry.
    "feature-dev": { status: "running", auto_retry_count: 999 },
    "feature-validate": { status: "complete", auto_retry_count: 0 },
    "pr-create": { status: "complete", auto_retry_count: 0 },
    "pr-merge": { status: "complete", auto_retry_count: 0 },
    "pipeline-finish": { status: "complete", auto_retry_count: 0 },
  },
  tokens: {
    input: 0,
    output: 0,
    total_input: 0,
    total_output: 0,
    total_cache_read: 0,
    total_cache_creation: 0,
    estimated_cost_usd: 0,
  },
};

function createMockStateService(runId: string | null = RUN_ID): PipelineStateService {
  return {
    getState: vi.fn().mockResolvedValue(ALL_STAGES_STATE),
    failStage: vi.fn().mockResolvedValue(undefined),
    clearPipeline: vi.fn().mockResolvedValue(undefined),
    getRunId: vi.fn().mockReturnValue(runId),
    getRunRepo: vi.fn().mockReturnValue(REPO),
    beginRun: vi.fn(),
    endRun: vi.fn(),
    initializePipeline: vi.fn().mockResolvedValue(undefined),
    startStage: vi.fn().mockResolvedValue(undefined),
    completeStage: vi.fn().mockResolvedValue(undefined),
    skipStage: vi.fn().mockResolvedValue(undefined),
    deferStage: vi.fn().mockResolvedValue(undefined),
    setExecutionMode: vi.fn().mockResolvedValue(undefined),
    setStageExecutionMode: vi.fn().mockResolvedValue(undefined),
    setStageContextFileSize: vi.fn().mockResolvedValue(undefined),
    updateTokens: vi.fn().mockResolvedValue(undefined),
    validateStageTransition: vi.fn().mockResolvedValue({ allowed: true }),
    onStateChanged: vi.fn().mockReturnValue({ dispose: vi.fn() }),
    clearBatchState: vi.fn().mockResolvedValue(undefined),
    batchUpdate: vi.fn().mockResolvedValue(undefined),
    isPaused: vi.fn().mockResolvedValue(false),
    recordExecutionOutcome: vi.fn().mockResolvedValue({ success: true }),
    setOutcomeType: vi.fn().mockResolvedValue(undefined),
    getBatchState: vi.fn().mockResolvedValue(null),
    clearRetrying: vi.fn().mockResolvedValue(undefined),
    markRetrying: vi.fn().mockResolvedValue(undefined),
    recordAutoRetry: vi.fn().mockResolvedValue(undefined),
    isPipelineComplete: vi.fn().mockReturnValue(false),
    recordToolCall: vi.fn(),
    startPhase: vi.fn().mockResolvedValue(undefined),
    completePhase: vi.fn().mockResolvedValue(undefined),
    hasBatchRunning: vi.fn().mockResolvedValue(false),
    getExecutionMode: vi.fn().mockResolvedValue("automatic"),
    resumePipeline: vi.fn().mockResolvedValue(undefined),
    pausePipeline: vi.fn().mockResolvedValue(undefined),
    setMeta: vi.fn(),
    setLabels: vi.fn().mockResolvedValue(undefined),
    recordBacktrack: vi.fn().mockResolvedValue(undefined),
    failPhase: vi.fn().mockResolvedValue(undefined),
  } as unknown as PipelineStateService;
}

function makeLogger(): Logger {
  return {
    info: vi.fn(),
    warn: vi.fn(),
    error: vi.fn(),
    debug: vi.fn(),
  } as unknown as Logger;
}

function makeOrchestrator(state: PipelineStateService): HeadlessOrchestrator {
  // The stage runners resolve the per-clone layout for the workspace root;
  // fill the helper cache without git (nothing is created on disk).
  fakeCloneLayout("/tmp/ws");
  const orch = new HeadlessOrchestrator(state, makeLogger(), {
    contextFileWaitMs: 0,
  } as never);
  vi.spyOn(
    orch as never as { getWorkingDirectory: () => string },
    "getWorkingDirectory"
  ).mockReturnValue("/tmp/ws");
  // resolveRunRepoSlug() answers from the override without a gh call.
  orch.setRepoOverride(REPO);
  return orch;
}

interface SpawnOptions {
  /** What onComplete fires with (merged over a clean exit-0). */
  complete?: Partial<SkillRunResult>;
  /** When false the spawner leaves `applied` untouched (the file never landed). */
  applyKey?: boolean;
}

/**
 * Every skill reports the configured result. The LAST positional argument of
 * the call is the provider-env delivery; a real spawner mutates `applied` in
 * place when the granted file's variables reach the spawn env.
 */
function mockSpawn(options: SpawnOptions = {}): void {
  vi.mocked(runStageSkillHeadless).mockImplementation((...args: any[]) => {
    const callbacks = args[2] as { onComplete?: (r: SkillRunResult) => void } | undefined;
    const delivery = args[args.length - 1] as { file: string; applied: boolean } | undefined;
    if (delivery && options.applyKey !== false) {
      delivery.applied = true;
    }
    Promise.resolve().then(() => {
      void callbacks?.onComplete?.({
        success: true,
        exitCode: 0,
        ...options.complete,
      } as SkillRunResult);
    });
    return { kill: vi.fn(), process: null } as any;
  });
}

/** The delivery object the spawner received (last positional argument). */
function deliveredProviderEnv(): unknown {
  const calls = vi.mocked(runStageSkillHeadless).mock.calls;
  if (calls.length === 0) return "NO_SPAWN";
  return calls[0][calls[0].length - 1];
}

describe("HeadlessOrchestrator provider-key grant (#4227)", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    // clearAllMocks keeps queued once-values; a failed retry test must not
    // hand its unused grant or spawn to the next test.
    ipc.providerKeyAcquire.mockReset();
    vi.mocked(runStageSkillHeadless).mockReset();
    ipc.supportsFeature.mockImplementation((feature: string) => feature === "provider_key_grant");
    ipc.providerKeyAcquire.mockResolvedValue({});
    ipc.providerKeySettle.mockResolvedValue(undefined);
    ipc.diagnosticsRecordStageExit.mockResolvedValue({ recorded: true });
    ipc.call.mockResolvedValue({});
    ipc.on.mockReturnValue({ dispose: vi.fn() });
  });

  afterEach(() => {
    vi.unstubAllEnvs();
  });

  it("acquires before the spawn, delivers the env file, and settles the booked cost", async () => {
    ipc.providerKeyAcquire.mockResolvedValue({
      grantId: GRANT_ID,
      providerEnvFile: ENV_FILE,
      fingerprint: "fingerprint-1",
      halt: false,
    });
    mockSpawn({
      complete: {
        tokenUsage: {
          inputTokens: 100,
          outputTokens: 50,
          cacheReadTokens: 10,
          cacheCreationTokens: 5,
          costUsd: 1.25,
        },
      },
    });
    const state = createMockStateService();
    const orch = makeOrchestrator(state);

    const result = await orch.runStage("feature-dev", ISSUE);

    expect(result.success).toBe(true);
    // Acquire carries the run identity, the issue's repo, the issue, the
    // stage and the execution adapter — and nothing else.
    expect(ipc.providerKeyAcquire).toHaveBeenCalledTimes(1);
    expect(ipc.providerKeyAcquire).toHaveBeenCalledWith(
      RUN_ID,
      REPO,
      ISSUE,
      "feature-dev",
      expect.any(String)
    );
    // The spawn received the granted file's delivery, applied by the spawner.
    expect(deliveredProviderEnv()).toEqual({ file: ENV_FILE, applied: true });
    // Settled exactly once with the BOOKED cost and the spawner's verdict.
    expect(ipc.providerKeySettle).toHaveBeenCalledTimes(1);
    expect(ipc.providerKeySettle).toHaveBeenCalledWith(GRANT_ID, RUN_ID, true, 1.25, false);
    // The resolved result still carries the same booked figure.
    expect(result.exitTelemetry?.tokenUsage?.costUsd).toBe(1.25);
  });

  it("settles applied=false and cost 0 when the spawner never applied the key", async () => {
    ipc.providerKeyAcquire.mockResolvedValue({
      grantId: GRANT_ID,
      providerEnvFile: ENV_FILE,
      halt: false,
    });
    mockSpawn({ applyKey: false });
    const orch = makeOrchestrator(createMockStateService());

    const result = await orch.runStage("feature-dev", ISSUE);

    expect(result.success).toBe(true);
    expect(deliveredProviderEnv()).toEqual({ file: ENV_FILE, applied: false });
    expect(ipc.providerKeySettle).toHaveBeenCalledTimes(1);
    expect(ipc.providerKeySettle).toHaveBeenCalledWith(GRANT_ID, RUN_ID, false, 0, false);
  });

  it("settles the cost on a FAILED stage exit too", async () => {
    ipc.providerKeyAcquire.mockResolvedValue({
      grantId: GRANT_ID,
      providerEnvFile: ENV_FILE,
      halt: false,
    });
    mockSpawn({
      complete: {
        success: false,
        exitCode: 1,
        error: new Error("build failed"),
        tokenUsage: {
          inputTokens: 10,
          outputTokens: 5,
          cacheReadTokens: 0,
          cacheCreationTokens: 0,
          costUsd: 0.75,
        },
      },
    });
    const orch = makeOrchestrator(createMockStateService());

    const result = await orch.runStage("feature-dev", ISSUE);

    expect(result.success).toBe(false);
    expect(ipc.providerKeySettle).toHaveBeenCalledTimes(1);
    expect(ipc.providerKeySettle).toHaveBeenCalledWith(GRANT_ID, RUN_ID, true, 0.75, false);
  });

  it("books each auto-retry attempt's cost once across the settled grants (#4239)", async () => {
    vi.stubEnv("NIGHTGAUGE_RETRY_INITIAL_DELAY_MS", "1");
    const retryGrantId = "0192f8a0-0000-7000-8000-000000004239";
    const retryEnvFile = "/tmp/nightgauge-provider-env-4239";
    ipc.providerKeyAcquire
      .mockResolvedValueOnce({ grantId: GRANT_ID, providerEnvFile: ENV_FILE, halt: false })
      .mockResolvedValueOnce({ grantId: retryGrantId, providerEnvFile: retryEnvFile, halt: false });

    const usage = (costUsd: number) => ({
      inputTokens: 10,
      outputTokens: 5,
      cacheReadTokens: 0,
      cacheCreationTokens: 0,
      costUsd,
    });
    mockSpawn({
      complete: {
        success: false,
        exitCode: 1,
        error: new Error("API Error: 500"),
        tokenUsage: usage(0.75),
      },
    });
    const failingSpawn = vi.mocked(runStageSkillHeadless).getMockImplementation()!;
    mockSpawn({ complete: { tokenUsage: usage(1.25) } });
    vi.mocked(runStageSkillHeadless).mockImplementationOnce(failingSpawn);

    const state = createMockStateService();
    vi.mocked(state.getState).mockResolvedValue({
      ...ALL_STAGES_STATE,
      stages: {
        ...ALL_STAGES_STATE.stages,
        "feature-dev": { status: "running", auto_retry_count: 0 },
      },
    });
    const orch = makeOrchestrator(state);

    const result = await orch.runStage("feature-dev", ISSUE);

    expect(result.success).toBe(true);
    expect(runStageSkillHeadless).toHaveBeenCalledTimes(2);
    expect(ipc.providerKeyAcquire).toHaveBeenCalledTimes(2);
    const settledTotal = ipc.providerKeySettle.mock.calls.reduce(
      (sum, [, , , costUsd]) => sum + costUsd,
      0
    );
    expect(settledTotal).toBe(2);
    // Each grant carries only its own attempt's cost; the nested one ends first.
    expect(ipc.providerKeySettle.mock.calls).toEqual([
      [retryGrantId, RUN_ID, true, 1.25, false],
      [GRANT_ID, RUN_ID, true, 0.75, false],
    ]);
    // The stage's exit telemetry still reports both attempts (#109).
    expect(result.exitTelemetry?.tokenUsage?.costUsd).toBe(2);
  });

  it("carries the billing-rejection signal into the settle", async () => {
    ipc.providerKeyAcquire.mockResolvedValue({
      grantId: GRANT_ID,
      providerEnvFile: ENV_FILE,
      halt: false,
    });
    mockSpawn({
      complete: {
        success: false,
        exitCode: 1,
        error: new Error("[provider-billing] credit balance too low"),
      },
    });
    const orch = makeOrchestrator(createMockStateService());

    const result = await orch.runStage("feature-dev", ISSUE);

    expect(result.success).toBe(false);
    expect(ipc.providerKeySettle).toHaveBeenCalledTimes(1);
    expect(ipc.providerKeySettle).toHaveBeenCalledWith(GRANT_ID, RUN_ID, true, 0, true);
  });

  it("halts the stage before the spawn when the gate halts", async () => {
    ipc.providerKeyAcquire.mockResolvedValue({ halt: true, reason: "scheduler_owned" });
    mockSpawn();
    const state = createMockStateService();
    const orch = makeOrchestrator(state);

    const result = await orch.runStage("feature-dev", ISSUE);

    expect(result.success).toBe(false);
    expect(result.error?.message).toContain("[provider-key-halt]");
    expect(result.error?.message).toContain("scheduler_owned");
    // No subprocess, no settle — the halt happens before the spawn.
    expect(runStageSkillHeadless).not.toHaveBeenCalled();
    expect(ipc.providerKeySettle).not.toHaveBeenCalled();
    expect(state.failStage).toHaveBeenCalledWith(
      "feature-dev",
      expect.stringContaining("[provider-key-halt]")
    );
  });

  it("defers a stage held for the operator's funding decision (#4245)", async () => {
    const reason =
      "[blocked-dependency] provider-key decision pending: anthropic plan bucket five_hour is at its limit";
    ipc.providerKeyAcquire.mockResolvedValue({ halt: true, reason });
    mockSpawn();
    const state = createMockStateService();
    const onStageError = vi.fn();

    const result = await makeOrchestrator(state).runStage("feature-dev", ISSUE, { onStageError });

    expect(result.success).toBe(false);
    expect(result.deferredReason).toBe(reason);
    expect(runStageSkillHeadless).not.toHaveBeenCalled();
    expect(ipc.providerKeySettle).not.toHaveBeenCalled();
    // Held, not failed.
    expect(state.deferStage).toHaveBeenCalledWith("feature-dev");
    expect(state.failStage).not.toHaveBeenCalled();
    expect(onStageError).not.toHaveBeenCalled();
  });

  it("runs the stage untouched on an older daemon without the feature", async () => {
    ipc.supportsFeature.mockReturnValue(false);
    mockSpawn();
    const orch = makeOrchestrator(createMockStateService());

    const result = await orch.runStage("feature-dev", ISSUE);

    expect(result.success).toBe(true);
    expect(ipc.providerKeyAcquire).not.toHaveBeenCalled();
    expect(ipc.providerKeySettle).not.toHaveBeenCalled();
    expect(deliveredProviderEnv()).toBeUndefined();
  });

  it("runs the stage untouched when acquire errors", async () => {
    ipc.providerKeyAcquire.mockRejectedValue(new Error("daemon unavailable"));
    mockSpawn();
    const orch = makeOrchestrator(createMockStateService());

    const result = await orch.runStage("feature-dev", ISSUE);

    // An acquire error never blocks the stage: it runs on the default login.
    expect(result.success).toBe(true);
    expect(ipc.providerKeySettle).not.toHaveBeenCalled();
    expect(deliveredProviderEnv()).toBeUndefined();
  });

  it("runs the stage untouched when the daemon grants nothing", async () => {
    // No key configured: the daemon answers without a grant id.
    ipc.providerKeyAcquire.mockResolvedValue({ halt: false });
    mockSpawn();
    const orch = makeOrchestrator(createMockStateService());

    const result = await orch.runStage("feature-dev", ISSUE);

    expect(result.success).toBe(true);
    expect(ipc.providerKeySettle).not.toHaveBeenCalled();
    expect(deliveredProviderEnv()).toBeUndefined();
  });

  it("does not acquire without a run identity", async () => {
    mockSpawn();
    const orch = makeOrchestrator(createMockStateService(null));

    const result = await orch.runStage("feature-dev", ISSUE);

    expect(result.success).toBe(true);
    expect(ipc.providerKeyAcquire).not.toHaveBeenCalled();
    expect(ipc.providerKeySettle).not.toHaveBeenCalled();
    expect(deliveredProviderEnv()).toBeUndefined();
  });

  describe("the adapter named in the acquire request (#4427)", () => {
    const STAGE_ENV = "NIGHTGAUGE_PIPELINE_STAGE_ADAPTER_FEATURE_DEV";

    beforeEach(() => {
      vi.stubEnv("NIGHTGAUGE_UI_CORE_ADAPTER", "codex");
      vi.stubEnv(STAGE_ENV, "");
      mockSpawn();
    });

    const acquiredAdapter = () => {
      const [, , , , adapter] = ipc.providerKeyAcquire.mock.calls[0] ?? [];
      return adapter;
    };

    it("is the stage's own adapter when it overrides the global one", async () => {
      vi.stubEnv(STAGE_ENV, "claude");

      await makeOrchestrator(createMockStateService()).runStage("feature-dev", ISSUE);

      expect(acquiredAdapter()).toBe("claude");
    });

    it("is the global adapter when the stage has no override", async () => {
      await makeOrchestrator(createMockStateService()).runStage("feature-dev", ISSUE);

      expect(acquiredAdapter()).toBe("codex");
    });

    it("comes from the config of the workspace the stage is spawned in", async () => {
      vi.stubEnv("NIGHTGAUGE_UI_CORE_ADAPTER", "");
      const root = await fsp.mkdtemp(path.join(os.tmpdir(), "acquire-adapter-"));
      const config = path.join(root, ".nightgauge", "config.yaml");
      const yaml =
        "ui:\n  core:\n    adapter: codex\npipeline:\n  stage_adapters:\n    feature-dev: gemini\n";
      await fsp.mkdir(path.dirname(config));
      await fsp.writeFile(config, yaml);
      const read = vi.mocked(fs.readFileSync);
      const stubbed = read.getMockImplementation()!;
      read.mockImplementation(((file: fs.PathOrFileDescriptor) =>
        file === config ? yaml : "{}") as unknown as typeof fs.readFileSync);
      try {
        // The working directory (/tmp/ws) has no adapter configured.
        const orch = makeOrchestrator(createMockStateService());
        fakeCloneLayout(root);
        (orch as unknown as { pinnedWorkspaceRoot: string }).pinnedWorkspaceRoot = root;

        await orch.runStage("feature-dev", ISSUE);

        expect(acquiredAdapter()).toBe("gemini");
      } finally {
        read.mockImplementation(stubbed);
        await fsp.rm(root, { recursive: true, force: true });
      }
    });

    it("is a remote run request's pin before any stage override", async () => {
      vi.stubEnv(STAGE_ENV, "claude");
      const orch = makeOrchestrator(createMockStateService());
      (orch as unknown as { requestedPin: { adapter: string } }).requestedPin = {
        adapter: "gemini",
      };

      await orch.runStage("feature-dev", ISSUE);

      expect(acquiredAdapter()).toBe("gemini");
    });

    it("does not block the stage when its configured adapter was retired", async () => {
      vi.stubEnv(STAGE_ENV, "lm-studio");
      const orch = makeOrchestrator(createMockStateService());
      const { logger } = orch as unknown as { logger: Logger };

      await orch.runStage("feature-dev", ISSUE);

      expect(ipc.providerKeyAcquire).not.toHaveBeenCalled();
      expect(logger.warn).toHaveBeenCalledWith(
        expect.stringContaining("providerKey.acquire failed"),
        expect.objectContaining({ stage: "feature-dev" })
      );
      // The spawner owns the config error, so the stage still reaches it.
      expect(runStageSkillHeadless).toHaveBeenCalledTimes(1);
    });
  });
});
