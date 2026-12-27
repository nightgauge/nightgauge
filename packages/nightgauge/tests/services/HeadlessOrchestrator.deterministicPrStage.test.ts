/**
 * HeadlessOrchestrator.deterministicPrStage.test.ts
 *
 * Deterministic-FIRST pr-create / pr-merge on the TS (VSCode-dogfood) execution
 * path (Issue #300). Verifies that runPipeline invokes the Go `pr-stage` runners
 * BEFORE the LLM skill and reacts to their JSON contract exactly like the Go
 * scheduler:
 *   - created / merged → LLM skill is NOT spawned (~$0 stage), the run completes.
 *   - punt            → the LLM skill IS spawned (fallthrough, no regression).
 *   - rate-limited    → DEFER: LLM skill is NOT spawned, the run fails transient.
 *   - worktree        → the runner is invoked with --workdir = the worktree.
 *
 * This is the money fix: pre-#300 the dogfood path always ran pr-create + pr-merge
 * through the LLM, paying $5–8/run.
 *
 * @see Issue #300 - wire the deterministic-first hooks into HeadlessOrchestrator
 */

import { describe, it, expect, beforeEach, vi } from "vitest";
import { HeadlessOrchestrator } from "../../src/services/HeadlessOrchestrator";
import type { PipelineStateService } from "../../src/services/PipelineStateService";
import type { Logger } from "../../src/utils/logger";
import type { SkillRunResult } from "../../src/utils/skillRunner";
import { runStageSkillHeadless } from "../../src/utils/skillRunner";
import * as fs from "fs";
import { fakeCloneLayout } from "../helpers/cloneLayout";

// Skip the live-adapter auth preflight (no CLI auth in the test env).
vi.mock("../../src/utils/nightgaugeConfig", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../src/utils/nightgaugeConfig")>()),
  getSkipAuthPreflight: () => true,
}));

// Isolate the rate-limit breaker: keep the classifier real, stub the trip so it
// neither touches IPC nor leaks global state between tests.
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
  resolveModel: vi.fn().mockReturnValue({ model: "claude-sonnet-4-6", source: "default" }),
}));

// BinaryResolver returns a fake path so runDeterministicPrStage dispatches to the
// child_process stub below.
vi.mock("../../src/services/BinaryResolver", () => ({
  BinaryResolver: { fromVSCode: () => ({ resolve: async () => binaryPath.value }) },
}));

// Mutable state shared between the hoisted mock factory and the tests.
const {
  prStageCalls,
  prStageCreate,
  prStageMerge,
  gatePrMergePassed,
  prStagePhaseLines,
  gitHeadLeaked,
  prStageBudget,
  prStageRecover,
  prStageMergeQueue,
  prForgeState,
  runRepoSlug,
  binaryPath,
} = vi.hoisted(() => ({
  // #2878: the forge's answer to the resume's PR-state check.
  prForgeState: { value: "OPEN" },
  // #4367: what `gh repo view` answers for the run's repository.
  runRepoSlug: { value: "TestOrg/test-repo" },
  binaryPath: { value: "/fake/nightgauge" as string | null },
  // #2841: what `pr-stage recover` answers, one entry per call; a null entry
  // makes the verb fail.
  prStageRecover: { value: [] as Array<Record<string, unknown> | null> },
  // #2841: per-call pr-stage merge answers, ahead of prStageMerge.
  prStageMergeQueue: { value: [] as Array<Record<string, unknown>> },
  // #2730: what `pr-stage budget` answers; null makes the verb fail.
  prStageBudget: {
    value: {
      queue_wait_ms: 5_400_000,
      cli_timeout_ms: 6_000_000,
      client_timeout_ms: 6_060_000,
      recovery_client_timeout_ms: 7_000_000,
    } as Record<string, number> | null,
  },
  // Issue 1675: when true, the branch's published head commits AGENTS.md
  // with the managed steering block (the fake `git` below serves it).
  gitHeadLeaked: { value: false },
  prStageCalls: { value: [] as Array<{ verb: string; args: string[] }> },
  // Default: both stages succeed deterministically.
  prStageCreate: {
    value: {
      stage: "pr-create",
      path: "created",
      pr_number: 999,
      pr_url: "https://github.com/TestOrg/test-repo/pull/999",
      reason: "rich-context",
      rate_limited: false,
      duration_ms: 4,
    } as Record<string, unknown>,
  },
  prStageMerge: {
    value: {
      stage: "pr-merge",
      path: "merged",
      pr_number: 999,
      pr_state: "MERGED",
      reason: "clean-mergeable: merged",
      rate_limited: false,
      duration_ms: 6,
    } as Record<string, unknown>,
  },
  gatePrMergePassed: { value: true },
  // #1397 — the sentinel-prefixed phase transitions the fake pr-stage binary
  // writes to stderr while it "runs".
  prStagePhaseLines: { value: [] as string[] },
}));

vi.mock("child_process", async () => {
  const actual = await vi.importActual<typeof import("child_process")>("child_process");
  const kCustom = Symbol.for("nodejs.util.promisify.custom");

  const authStatus =
    "Logged in to github.com account testuser (keyring)\n" +
    "  Token: gho_fake\n  Token scopes: 'gist', 'read:org', 'repo', 'workflow'";
  // Issue is OPEN at pipeline-start (so the run isn't short-circuited as
  // already-closed); the reconcile `-q .state` branch below returns CLOSED so
  // reconcileCompletionSideEffects is satisfied post-merge.
  const issueJson = '{"labels":[],"state":"OPEN","title":"Test issue #300"}';

  const execMock: any = vi.fn();
  execMock[kCustom] = () => Promise.resolve({ stdout: authStatus, stderr: "" });

  const execFileMock: any = vi.fn();
  execFileMock[kCustom] = (cmd: string, args: string[]) => {
    const a = args ?? [];
    const isBinary = typeof cmd === "string" && cmd.includes("nightgauge");

    if (cmd === "git" && gitHeadLeaked.value) {
      const g = a[0] === "-C" ? a.slice(2) : a;
      const ok = (stdout: string) => Promise.resolve({ stdout, stderr: "" });
      if (g[0] === "symbolic-ref") return ok("fix/300-x\n");
      if (g[0] === "config" && g[2]?.endsWith(".remote")) return ok("origin\n");
      if (g[0] === "config" && g[2]?.endsWith(".merge")) return ok("refs/heads/fix/300-x\n");
      if (g[0] === "fetch") return ok("");
      if (g[0] === "rev-parse") return ok("abc123def4567890\n");
      if (g[0] === "ls-tree") return ok("AGENTS.md\0README.md\0");
      if (g[0] === "show") {
        return ok(
          "# Rules\n\n<!-- BEGIN NIGHTGAUGE MANAGED STEERING -->\ngenerated\n<!-- END NIGHTGAUGE MANAGED STEERING -->\n"
        );
      }
      // merge-base / log / push: nothing publishable from this fake clone.
      return Promise.reject(new Error(`git ${g.join(" ")}: not in this fixture`));
    }

    if (isBinary && a[0] === "pr-stage" && a[1] === "budget") {
      if (prStageBudget.value === null) return Promise.reject(new Error("no budget verb"));
      return Promise.resolve({ stdout: JSON.stringify(prStageBudget.value), stderr: "" });
    }

    if (isBinary && a[0] === "pr-stage" && a[1] === "recover") {
      prStageCalls.value.push({ verb: "recover", args: a });
      const answer = prStageRecover.value.shift();
      if (!answer) return Promise.reject(new Error("recover verb failed"));
      return Promise.resolve({ stdout: JSON.stringify(answer), stderr: "" });
    }

    if (isBinary && a[0] === "pr-stage") {
      const verb = a[1]; // "create" | "merge"
      prStageCalls.value.push({ verb, args: a });
      const payload = verb === "create" ? prStageCreate.value : prStageMerge.value;
      return Promise.resolve({ stdout: JSON.stringify(payload), stderr: "" });
    }

    if (isBinary && a[0] === "gate" && a[2] === "pr-merge") {
      const passed = gatePrMergePassed.value;
      const stdout = JSON.stringify({
        stage: "pr-merge",
        gate_name: "pr-merge",
        passed,
        reason: passed ? "PR is MERGED" : "PR #999 is not MERGED (state=OPEN)",
        evidence: [passed ? "state=MERGED" : "state=OPEN"],
      });
      if (passed) return Promise.resolve({ stdout, stderr: "" });
      const err: any = new Error("gate failed");
      err.code = 2;
      err.stdout = stdout;
      return Promise.reject(err);
    }

    if (isBinary && a[0] === "gate" && a[2] === "pr-create") {
      return Promise.resolve({
        stdout: JSON.stringify({
          stage: "pr-create",
          gate_name: "pr-create",
          passed: true,
          reason: "PR exists (OPEN)",
          evidence: ["pr=999"],
        }),
        stderr: "",
      });
    }

    // #2841: a rewind replays feature-dev and feature-validate; #2878: a retired
    // run replays everything from issue-pickup.
    if (
      isBinary &&
      a[0] === "gate" &&
      ["issue-pickup", "feature-planning", "feature-dev", "feature-validate"].includes(a[2])
    ) {
      return Promise.resolve({
        stdout: JSON.stringify({
          stage: a[2],
          gate_name: a[2],
          passed: true,
          reason: "ok",
          evidence: [],
        }),
        stderr: "",
      });
    }

    // #2878: the hook withholds Ready on a no-op that left the issue open.
    if (isBinary && a[0] === "hook") {
      return Promise.resolve({
        stdout: JSON.stringify({ readyWithheld: a.includes("--already-merged") }),
        stderr: "",
      });
    }

    if (isBinary && a[0] === "epic") {
      return Promise.resolve({ stdout: "{}", stderr: "" });
    }

    if (a[0] === "pr") {
      // The resume's forge check (#2878).
      if (a.includes("-q") && a.includes(".state")) {
        return Promise.resolve({ stdout: prForgeState.value, stderr: "" });
      }
      // Pre-merge branch-behind guard reads mergeStateStatus; CLEAN → proceed.
      if (a.includes("-q") && a.includes(".mergeStateStatus")) {
        return Promise.resolve({ stdout: "CLEAN", stderr: "" });
      }
      return Promise.resolve({
        stdout: JSON.stringify({ state: "MERGED", statusCheckRollup: [] }),
        stderr: "",
      });
    }

    // resolvePostMergeNwo
    if (a[0] === "repo" && a.includes('.owner.login + "/" + .name')) {
      return Promise.resolve({ stdout: "TestOrg/test-repo", stderr: "" });
    }

    // resolveRunRepoSlug: gh repo view --json nameWithOwner -q .nameWithOwner
    if (a[0] === "repo" && a.includes(".nameWithOwner")) {
      return Promise.resolve({ stdout: runRepoSlug.value, stderr: "" });
    }

    // reconcileCompletionSideEffects: gh issue view -q .state → CLOSED
    if (a.includes("-q") && a.includes(".state")) {
      return Promise.resolve({ stdout: "CLOSED", stderr: "" });
    }

    return Promise.resolve({ stdout: issueJson, stderr: "" });
  };

  // #1397: the deterministic pr-stage call moved from execFile to spawn, so the
  // extension can consume the CLI's phase transitions AS THEY HAPPEN rather
  // than only when the process exits. pr-merge waits out CI on a 30s x 30
  // budget, so an exit-only reader shows 0/14 for up to fifteen minutes.
  const { EventEmitter } = await vi.importActual<typeof import("events")>("events");
  const { Readable } = await vi.importActual<typeof import("stream")>("stream");

  const spawnMock: any = vi.fn((cmd: string, args: string[]) => {
    const a = args ?? [];
    const child: any = new EventEmitter();
    child.stdout = new Readable({ read() {} });
    child.stderr = new Readable({ read() {} });
    child.kill = vi.fn();

    const isBinary = typeof cmd === "string" && cmd.includes("nightgauge");
    const isPrStage = isBinary && a[0] === "pr-stage";
    if (isPrStage) {
      const verb = a[1]; // "create" | "merge"
      prStageCalls.value.push({ verb, args: a });
      const payload =
        verb === "create"
          ? prStageCreate.value
          : (prStageMergeQueue.value.shift() ?? prStageMerge.value);
      setImmediate(() => {
        // stderr first, as the real binary does: the transitions are reported
        // during the run, the result only at the end.
        for (const line of prStagePhaseLines.value) child.stderr.push(`${line}\n`);
        child.stdout.push(JSON.stringify(payload));
        child.stdout.push(null);
        child.stderr.push(null);
        child.emit("close", 0);
      });
    } else {
      setImmediate(() => {
        child.stdout.push(null);
        child.stderr.push(null);
        child.emit("close", 0);
      });
    }
    return child;
  });

  return {
    ...actual,
    exec: execMock,
    execFile: execFileMock,
    spawn: spawnMock,
    execSync: vi.fn().mockReturnValue(authStatus),
    execFileSync: vi.fn().mockReturnValue(issueJson),
  };
});

// A valid PRContextSchema pr-{N}.json so validateStageContextOutput passes on
// the deterministic pr-create path (mirrors what the Go runner writes, #300).
const validPrContext = JSON.stringify({
  schema_version: "1.0",
  issue_number: 300,
  pr_number: 999,
  pr_url: "https://github.com/TestOrg/test-repo/pull/999",
  title: "feat(#300): deterministic-first",
  base_branch: "main",
  status: "open",
  reviewers: [],
  preflight_results: {
    json_validation: "skipped",
    yaml_validation: "skipped",
    version_consistency: "skipped",
    security_scan: "skipped",
    coverage_check: "skipped",
    scope_drift_check: "skipped",
  },
  created_at: "2026-07-19T00:00:00Z",
});

vi.mock("fs", async () => {
  const actual = await vi.importActual<typeof import("fs")>("fs");
  return {
    ...actual,
    existsSync: vi.fn().mockReturnValue(true),
    readFileSync: vi.fn().mockImplementation((p: string) => {
      if (typeof p === "string" && p.includes("pr-")) return validPrContext;
      return "{}";
    }),
    writeFileSync: vi.fn(),
    mkdirSync: vi.fn(),
  };
});

function makeState(runningStage: "pr-create" | "pr-merge") {
  const complete = { status: "complete", auto_retry_count: 0 };
  const running = { status: "running", auto_retry_count: 0 };
  const pending = { status: "pending", auto_retry_count: 0 };
  return {
    schema_version: "1.0",
    issue_number: 300,
    stages: {
      "pipeline-start": complete,
      "issue-pickup": complete,
      "feature-planning": complete,
      "feature-dev": complete,
      "feature-validate": complete,
      "pr-create": runningStage === "pr-create" ? running : complete,
      "pr-merge": runningStage === "pr-merge" ? running : pending,
      "pipeline-finish": complete,
    },
    tokens: {
      total_input: 0,
      total_output: 0,
      total_cache_read: 0,
      total_cache_creation: 0,
      estimated_cost_usd: 0,
    },
  };
}

function createMockStateService(runningStage: "pr-create" | "pr-merge"): PipelineStateService {
  return {
    getState: vi.fn().mockResolvedValue(makeState(runningStage)),
    failStage: vi.fn().mockResolvedValue(undefined),
    clearPipeline: vi.fn().mockResolvedValue(undefined),
    // ADR-017 step 3 (#370): every run-bearing entry point receives or
    // mints an identity, and initializePipeline refuses without one.
    getRunId: vi.fn().mockReturnValue(null),
    getRunRepo: vi.fn().mockReturnValue(""),
    beginRun: vi.fn(),
    endRun: vi.fn(),
    initializePipeline: vi.fn().mockResolvedValue(undefined),
    startStage: vi.fn().mockResolvedValue(undefined),
    completeStage: vi.fn().mockResolvedValue(undefined),
    skipStage: vi.fn().mockResolvedValue(undefined),
    deferStage: vi.fn().mockResolvedValue(undefined),
    notifyPipelineComplete: vi.fn().mockResolvedValue(undefined),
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
    skipPhase: vi.fn().mockResolvedValue(undefined),
  } as unknown as PipelineStateService;
}

/** Skill mock that always reports success (used only on the punt fallthrough). */
function mockSkillSuccess() {
  vi.mocked(runStageSkillHeadless).mockImplementation((_stage, _issue, callbacks) => {
    Promise.resolve().then(() => {
      void callbacks?.onComplete?.({ success: true, exitCode: 0 } as SkillRunResult);
    });
    return { kill: vi.fn(), process: null } as any;
  });
}

const WORKTREE = "/tmp/nightgauge-worktrees/issue-300";

describe("HeadlessOrchestrator deterministic-first pr-stage (Issue #300)", () => {
  let mockLogger: Logger;

  beforeEach(() => {
    prStageBudget.value = {
      queue_wait_ms: 5_400_000,
      cli_timeout_ms: 6_000_000,
      client_timeout_ms: 6_060_000,
      recovery_client_timeout_ms: 7_000_000,
    };
    vi.clearAllMocks();
    // The worktree's per-clone data resolves under its git dir (ADR-024 § 7).
    fakeCloneLayout(WORKTREE);
    prStageCalls.value = [];
    prStageRecover.value = [];
    prStageMergeQueue.value = [];
    prStagePhaseLines.value = [];
    gatePrMergePassed.value = true;
    prForgeState.value = "OPEN";
    binaryPath.value = "/fake/nightgauge";
    // Reset to the deterministic-success defaults each test.
    prStageCreate.value = {
      stage: "pr-create",
      path: "created",
      pr_number: 999,
      pr_url: "https://github.com/TestOrg/test-repo/pull/999",
      reason: "rich-context",
      rate_limited: false,
      duration_ms: 4,
    };
    prStageMerge.value = {
      stage: "pr-merge",
      path: "merged",
      pr_number: 999,
      pr_state: "MERGED",
      reason: "clean-mergeable: merged",
      rate_limited: false,
      duration_ms: 6,
    };
    mockLogger = {
      info: vi.fn(),
      warn: vi.fn(),
      error: vi.fn(),
      debug: vi.fn(),
    } as unknown as Logger;
  });

  it("pr-merge: deterministic 'merged' skips the LLM skill and passes --workdir = worktree", async () => {
    mockSkillSuccess(); // must NOT be invoked
    const state = createMockStateService("pr-merge");
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);

    const runPromise = orchestrator.runPipeline(300);
    const result = await runPromise;

    // The LLM skill was never spawned for pr-merge (the ~$0 win).
    const skillStages = vi.mocked(runStageSkillHeadless).mock.calls.map((c) => c[0]);
    expect(skillStages).not.toContain("pr-merge");

    // The deterministic runner was invoked in the worktree (#288 context-locality).
    const mergeCall = prStageCalls.value.find((c) => c.verb === "merge");
    expect(mergeCall).toBeDefined();
    expect(mergeCall!.args).toContain("--workdir");
    expect(mergeCall!.args[mergeCall!.args.indexOf("--workdir") + 1]).toBe(WORKTREE);

    expect(result.success).toBe(true);
  });

  // ── Phase reporting on this route (#1397) ───────────────────────────────
  //
  // #1247 gave the deterministic runners real phase reporting, but only the Go
  // scheduler attached a reporter. This route runs the SAME runners in a
  // separate process, so it reported nothing and showed 0/14 for the whole
  // stage — two routes to one stage, one instrumented and one not, and the
  // uninstrumented one is the route an ordinary VS Code user takes.

  const phaseLine = (t: Record<string, unknown>): string =>
    "@@nightgauge-phase@@" +
    JSON.stringify({
      stage: "pr-merge",
      name: "ci-gate",
      index: 3,
      total: 14,
      status: "running",
      ...t,
    });

  it("pr-merge: streamed phase transitions are recorded as they arrive (#1397)", async () => {
    prStagePhaseLines.value = [
      phaseLine({ name: "read-pr-context", index: 0, status: "running" }),
      phaseLine({ name: "read-pr-context", index: 0, status: "complete" }),
      phaseLine({ name: "ci-gate", index: 3, status: "running" }),
      phaseLine({ name: "ci-gate", index: 3, status: "complete" }),
      phaseLine({ name: "output-summary", index: 12, status: "skipped" }),
    ];
    mockSkillSuccess();
    const state = createMockStateService("pr-merge");
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);

    await orchestrator.runPipeline(300);

    // Every transition reached the state service with its registry position —
    // the tree renders "n/14" from index/total.
    expect(vi.mocked(state.startPhase).mock.calls).toEqual(
      expect.arrayContaining([
        ["pr-merge", "read-pr-context", 14, 0],
        ["pr-merge", "ci-gate", 14, 3],
      ])
    );
    expect(vi.mocked(state.completePhase).mock.calls).toEqual(
      expect.arrayContaining([
        ["pr-merge", "read-pr-context", 14],
        ["pr-merge", "ci-gate", 14],
      ])
    );
    expect(vi.mocked(state.skipPhase).mock.calls).toEqual(
      expect.arrayContaining([["pr-merge", "output-summary", 14, 12]])
    );
  });

  it("pr-merge: falls back to the result array when nothing streamed (#1397)", async () => {
    // An older binary streams nothing but still returns the array. The durable
    // record must still be written — and exactly once, which is why the array
    // is applied ONLY when the stream was silent.
    prStagePhaseLines.value = [];
    prStageMerge.value = {
      ...prStageMerge.value,
      phases: [
        { stage: "pr-merge", name: "merge", index: 9, total: 14, status: "running" },
        { stage: "pr-merge", name: "merge", index: 9, total: 14, status: "complete" },
      ],
    };
    mockSkillSuccess();
    const state = createMockStateService("pr-merge");
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);

    await orchestrator.runPipeline(300);

    expect(vi.mocked(state.startPhase).mock.calls).toEqual([["pr-merge", "merge", 14, 9]]);
    expect(vi.mocked(state.completePhase).mock.calls).toEqual([["pr-merge", "merge", 14]]);
  });

  it("pr-merge: a streamed run does NOT also replay the array — no double records (#1397)", async () => {
    // The array and the stream carry the SAME transitions. Applying both would
    // record every phase twice, which is a worse record than none.
    prStagePhaseLines.value = [phaseLine({ name: "merge", index: 9, status: "running" })];
    prStageMerge.value = {
      ...prStageMerge.value,
      phases: [{ stage: "pr-merge", name: "merge", index: 9, total: 14, status: "running" }],
    };
    mockSkillSuccess();
    const state = createMockStateService("pr-merge");
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);

    await orchestrator.runPipeline(300);

    expect(vi.mocked(state.startPhase).mock.calls).toEqual([["pr-merge", "merge", 14, 9]]);
  });

  it("pr-merge: a malformed phase line never fails the stage (#1397)", async () => {
    // This is a progress channel. A bad line must not take down the merge that
    // was reporting progress.
    prStagePhaseLines.value = [
      "@@nightgauge-phase@@{not json",
      "2026/09/04 gh: ordinary log output",
      phaseLine({ name: "merge", index: 9, status: "running" }),
    ];
    mockSkillSuccess();
    const state = createMockStateService("pr-merge");
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);

    const result = await orchestrator.runPipeline(300);

    expect(result.success).toBe(true);
    expect(vi.mocked(state.startPhase).mock.calls).toEqual([["pr-merge", "merge", 14, 9]]);
  });

  it("pr-merge: the client limit is the binary's, not a constant (#2730)", async () => {
    mockSkillSuccess();
    const state = createMockStateService("pr-merge");
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);
    const timers = vi.spyOn(globalThis, "setTimeout");
    try {
      await orchestrator.runPipeline(300);
      const delays = timers.mock.calls.map((c) => c[1]);
      expect(delays).toContain(6_060_000);
      expect(delays).not.toContain(20 * 60_000);
    } finally {
      timers.mockRestore();
    }
  });

  it("pr-merge: a verified merge tells Go, so status reads it as follow-up (#2730)", async () => {
    mockSkillSuccess();
    const state = createMockStateService("pr-merge");
    const notifyPrMerged = vi.fn().mockResolvedValue(undefined);
    (state as unknown as { notifyPrMerged: typeof notifyPrMerged }).notifyPrMerged = notifyPrMerged;
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);
    const context = vi
      .spyOn(
        orchestrator as unknown as { prNumberFromContext(n: number): number },
        "prNumberFromContext"
      )
      .mockReturnValue(999);

    await orchestrator.runPipeline(300);

    expect(context).toHaveBeenCalledWith(300);
    expect(notifyPrMerged).toHaveBeenCalledWith(999);
  });

  it("pr-merge: a run resumed at pr-merge that finds it already merged is a no-op (#2878)", async () => {
    mockSkillSuccess();
    const run = async () => {
      const state = createMockStateService("pr-merge");
      const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
      orchestrator.setWorktreeOverride(WORKTREE);
      return orchestrator.runPipeline(300);
    };

    expect((await run()).mergeNoOp).toBe(false);

    prStageMerge.value = { ...prStageMerge.value, reason: "already-merged" };
    expect((await run()).mergeNoOp).toBe(true);
  });

  describe("a resume on a remembered pr-create (#2878)", () => {
    function resumed(stages: Record<string, { status: string }> = {}) {
      const state = createMockStateService("pr-merge");
      const remembered = makeState("pr-merge");
      vi.mocked(state.getState).mockResolvedValue({
        ...remembered,
        stages: { ...remembered.stages, ...stages },
      } as never);
      const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
      orchestrator.setWorktreeOverride(WORKTREE);
      vi.spyOn(
        orchestrator as unknown as { issueIsOpen(n: number): Promise<boolean> },
        "issueIsOpen"
      ).mockResolvedValue(true);
      return { state, orchestrator };
    }

    function startedStages(state: PipelineStateService) {
      return vi.mocked(state.startStage).mock.calls.map(([stage]) => stage);
    }

    it("replays planning from a skipped state when the PR merged", async () => {
      mockSkillSuccess();
      prForgeState.value = "MERGED";
      const { state, orchestrator } = resumed({ "feature-planning": { status: "skipped" } });
      await orchestrator.runPipeline(300);
      expect(startedStages(state)).toContain("feature-planning");
    });

    it("replays a stage left deferred when the PR merged", async () => {
      mockSkillSuccess();
      prForgeState.value = "MERGED";
      const { state, orchestrator } = resumed({ "feature-dev": { status: "deferred" } });
      await orchestrator.runPipeline(300);
      expect(startedStages(state)).toContain("feature-dev");
    });

    it("still goes straight to pr-merge when the PR is open", async () => {
      mockSkillSuccess();
      const { state, orchestrator } = resumed({ "feature-planning": { status: "skipped" } });
      await orchestrator.runPipeline(300);
      expect(startedStages(state)).not.toContain("feature-planning");
    });
  });

  describe("the post-merge hook's early returns (#2878)", () => {
    type Hookable = {
      mergeNoOp: boolean;
      postMergeHookAnswer: string | null;
      invokePostMergeHook(n: number): Promise<void>;
      resolvePostMergeNwo(n: number): Promise<{ owner: string; repo: string }>;
    };

    function orchestratorWithNoOp() {
      const orchestrator = new HeadlessOrchestrator(
        createMockStateService("pr-merge"),
        mockLogger,
        {
          contextFileWaitMs: 0,
        }
      ) as unknown as Hookable;
      orchestrator.mergeNoOp = true;
      orchestrator.postMergeHookAnswer = "withhold";
      return orchestrator;
    }

    it("does not park when the binary cannot be resolved", async () => {
      const orchestrator = orchestratorWithNoOp();
      binaryPath.value = null;
      await orchestrator.invokePostMergeHook(300);
      expect(orchestrator.mergeNoOp).toBe(false);
      // No hook answer releases nothing (#2745).
      expect(orchestrator.postMergeHookAnswer).toBeNull();
    });

    it("does not park when the owner cannot be resolved", async () => {
      const orchestrator = orchestratorWithNoOp();
      vi.spyOn(orchestrator, "resolvePostMergeNwo").mockResolvedValue({ owner: "", repo: "" });
      await orchestrator.invokePostMergeHook(300);
      expect(orchestrator.mergeNoOp).toBe(false);
    });

    // #2745: Ready is written only on the hook's own answer.
    type Answerable = Hookable & {
      applyPostMergeHookAnswer(stdout: string, alreadyMerged: boolean): void;
    };

    it("withholds Ready when the hook is skipped on a run that was not already merged", async () => {
      const orchestrator = orchestratorWithNoOp();
      orchestrator.mergeNoOp = false;
      orchestrator.postMergeHookAnswer = "release";
      binaryPath.value = null;
      await orchestrator.invokePostMergeHook(300);
      expect(orchestrator.postMergeHookAnswer).toBeNull();
      expect(orchestrator.mergeNoOp).toBe(false);
    });

    it("withholds Ready, without parking, when the hook withholds it on a fresh merge", () => {
      const orchestrator = orchestratorWithNoOp() as unknown as Answerable;
      orchestrator.applyPostMergeHookAnswer('{"readyWithheld":true}', false);
      expect(orchestrator.postMergeHookAnswer).toBe("withhold");
      expect(orchestrator.mergeNoOp).toBe(false);
    });

    it("releases Ready when the hook answers without withholding it", () => {
      const orchestrator = orchestratorWithNoOp() as unknown as Answerable;
      orchestrator.applyPostMergeHookAnswer('{"readyWithheld":false}', false);
      expect(orchestrator.postMergeHookAnswer).toBe("release");
      expect(orchestrator.mergeNoOp).toBe(false);
    });

    it("withholds Ready when the hook's answer is unparseable", () => {
      const orchestrator = orchestratorWithNoOp() as unknown as Answerable;
      orchestrator.applyPostMergeHookAnswer("not json", false);
      expect(orchestrator.postMergeHookAnswer).toBeNull();
      expect(orchestrator.mergeNoOp).toBe(false);
    });

    it("does not confirm the merge when post-merge verification is skipped", async () => {
      const orchestrator = orchestratorWithNoOp() as unknown as {
        postMergeVerifyConfirmed: boolean;
        verifyPostMergeState(n: number): Promise<Error | null>;
      };
      orchestrator.postMergeVerifyConfirmed = true;
      // The unresolved binary is one of the paths that skips the gate.
      binaryPath.value = null;
      await expect(orchestrator.verifyPostMergeState(300)).resolves.toBeNull();
      expect(orchestrator.postMergeVerifyConfirmed).toBe(false);
    });
  });

  it("pr-merge: no budget means no timed run, so it is a runner error (#2730)", async () => {
    prStageBudget.value = null;
    mockSkillSuccess();
    const state = createMockStateService("pr-merge");
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);
    await orchestrator.runPipeline(300);
    expect(prStageCalls.value.some((c) => c.verb === "merge")).toBe(false);
    const skillStages = vi.mocked(runStageSkillHeadless).mock.calls.map((c) => c[0]);
    expect(skillStages).toContain("pr-merge");
  });

  it("pr-merge: 'punt' records the reason and falls through to the LLM skill", async () => {
    prStageMerge.value = {
      stage: "pr-merge",
      path: "punt",
      pr_number: 999,
      pr_state: "OPEN",
      reason: "dirty-merge-state: BLOCKED",
      rate_limited: false,
      duration_ms: 3,
    };
    mockSkillSuccess(); // MUST be invoked on the fallthrough
    const state = createMockStateService("pr-merge");
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);

    const runPromise = orchestrator.runPipeline(300);
    const result = await runPromise;

    // Deterministic path was attempted, punted, and the LLM skill then ran.
    expect(prStageCalls.value.some((c) => c.verb === "merge")).toBe(true);
    const skillStages = vi.mocked(runStageSkillHeadless).mock.calls.map((c) => c[0]);
    expect(skillStages).toContain("pr-merge");

    // The punt reason was logged (observability preserved on the fallthrough).
    const info = vi.mocked(mockLogger.info).mock.calls;
    const puntLog = info.find(
      (args) => typeof args[0] === "string" && args[0].includes("deterministic path punted")
    );
    expect(puntLog).toBeDefined();
    expect(result.success).toBe(true);
  });

  it("pr-merge: 'rate_limited' DEFERS — the LLM skill is NOT run (#3976)", async () => {
    prStageMerge.value = {
      stage: "pr-merge",
      path: "punt",
      pr_number: 999,
      pr_state: "OPEN",
      reason: "rate-limited",
      rate_limited: true,
      duration_ms: 2,
    };
    mockSkillSuccess(); // must NOT be invoked
    const state = createMockStateService("pr-merge");
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);

    const runPromise = orchestrator.runPipeline(300);
    const result = await runPromise;

    const skillStages = vi.mocked(runStageSkillHeadless).mock.calls.map((c) => c[0]);
    expect(skillStages).not.toContain("pr-merge");
    expect(result.success).toBe(false);
    // The stage failed with a transient rate-limit marker (routes to cooldown,
    // NOT a burned issue).
    expect(vi.mocked(state.failStage)).toHaveBeenCalledWith(
      "pr-merge",
      expect.stringContaining("github-quota-low")
    );
  });

  it("pr-merge: 'refused' fails the stage — the LLM skill is NOT run (issue 1675)", async () => {
    prStageMerge.value = {
      stage: "pr-merge",
      path: "refused",
      pr_number: 999,
      pr_state: "OPEN",
      reason: "generated-steering-committed: PR head abc carries generated Nightgauge steering",
      rate_limited: false,
      duration_ms: 2,
    };
    mockSkillSuccess(); // must NOT be invoked
    const state = createMockStateService("pr-merge");
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);

    const result = await orchestrator.runPipeline(300);

    const skillStages = vi.mocked(runStageSkillHeadless).mock.calls.map((c) => c[0]);
    expect(skillStages).not.toContain("pr-merge");
    expect(result.success).toBe(false);
    expect(vi.mocked(state.failStage)).toHaveBeenCalledWith(
      "pr-merge",
      expect.stringContaining("generated-steering-committed")
    );
  });

  it("pr-create: 'blocked' (security rescan) fails the stage — the LLM skill is NOT run (issue 3419)", async () => {
    prStageCreate.value = {
      stage: "pr-create",
      path: "blocked",
      reason: "security-scan-failed",
      terminal_detail: "1 critical secret finding(s) in the changed files",
      rate_limited: false,
      duration_ms: 2,
    };
    mockSkillSuccess(); // must NOT be invoked
    const state = createMockStateService("pr-create");
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);

    const result = await orchestrator.runPipeline(300);

    const skillStages = vi.mocked(runStageSkillHeadless).mock.calls.map((c) => c[0]);
    expect(skillStages).not.toContain("pr-create");
    expect(result.success).toBe(false);
    expect(vi.mocked(state.failStage)).toHaveBeenCalledWith(
      "pr-create",
      expect.stringContaining("[pr-create-gate-stop] security_scan: 1 critical secret finding(s)")
    );
  });

  it("pr-merge: a punt is still gated — a leaked published head never reaches the LLM skill (issue 1675)", async () => {
    gitHeadLeaked.value = true;
    try {
      prStageMerge.value = {
        stage: "pr-merge",
        path: "punt",
        pr_number: 999,
        pr_state: "OPEN",
        reason: "ci-wait-timeout",
        rate_limited: false,
        duration_ms: 3,
      };
      mockSkillSuccess(); // must NOT be invoked
      const state = createMockStateService("pr-merge");
      const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
      orchestrator.setWorktreeOverride(WORKTREE);

      const result = await orchestrator.runPipeline(300);

      const skillStages = vi.mocked(runStageSkillHeadless).mock.calls.map((c) => c[0]);
      expect(skillStages).not.toContain("pr-merge");
      expect(result.success).toBe(false);
      expect(vi.mocked(state.failStage)).toHaveBeenCalledWith(
        "pr-merge",
        expect.stringContaining("nightgauge preflight managed-steering --fix")
      );
    } finally {
      gitHeadLeaked.value = false;
    }
  });

  it("pr-create: deterministic 'created' skips the LLM skill and passes --repo + --workdir", async () => {
    mockSkillSuccess(); // must NOT be invoked for pr-create OR pr-merge
    const state = createMockStateService("pr-create");
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);

    const runPromise = orchestrator.runPipeline(300);
    const result = await runPromise;

    // Neither pr-create nor pr-merge spawned the LLM skill (both deterministic).
    const skillStages = vi.mocked(runStageSkillHeadless).mock.calls.map((c) => c[0]);
    expect(skillStages).not.toContain("pr-create");
    expect(skillStages).not.toContain("pr-merge");

    // The create runner was invoked with the resolved repo slug and worktree.
    const createCall = prStageCalls.value.find((c) => c.verb === "create");
    expect(createCall).toBeDefined();
    expect(createCall!.args).toContain("--repo");
    expect(createCall!.args[createCall!.args.indexOf("--repo") + 1]).toBe("TestOrg/test-repo");
    expect(createCall!.args[createCall!.args.indexOf("--workdir") + 1]).toBe(WORKTREE);

    expect(result.success).toBe(true);
  });

  // #309: the observability regression. The per-stage execution-path decision the
  // deterministic-first hook records must reach pipeline.notifyComplete, which the
  // Go handler replays onto the authoritative history stage record. Assert the
  // wire payload directly (firePipelineComplete → notifyPipelineComplete): a
  // deterministic pr-merge threads execution_path="deterministic", no punt reason.
  it("pr-merge: deterministic path threads execution_path='deterministic' into notifyComplete (#309)", async () => {
    mockSkillSuccess();
    const state = createMockStateService("pr-merge");
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);

    const runPromise = orchestrator.runPipeline(300);
    await runPromise;

    expect(vi.mocked(state.notifyPipelineComplete)).toHaveBeenCalledTimes(1);
    const payload = vi.mocked(state.notifyPipelineComplete).mock.calls[0][0];
    expect(payload.stageExecutionPaths?.["pr-merge"]).toBe("deterministic");
    // A deterministic success never records a punt reason.
    expect(payload.stagePuntReasons?.["pr-merge"]).toBeUndefined();
  });

  // #309: a punted pr-create must thread execution_path="llm" + the punt reason,
  // so history answers WHY the expensive LLM path ran — the exact platform#209
  // blind spot this issue is about.
  it("pr-create: punt threads execution_path='llm' + punt_reason into notifyComplete (#309)", async () => {
    prStageCreate.value = {
      stage: "pr-create",
      path: "punt",
      pr_number: 0,
      reason: "missing-validate-context",
      rate_limited: false,
      duration_ms: 3,
    };
    mockSkillSuccess(); // the LLM skill runs on the fallthrough
    const state = createMockStateService("pr-create");
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);

    const runPromise = orchestrator.runPipeline(300);
    await runPromise;

    expect(vi.mocked(state.notifyPipelineComplete)).toHaveBeenCalledTimes(1);
    const payload = vi.mocked(state.notifyPipelineComplete).mock.calls[0][0];
    expect(payload.stageExecutionPaths?.["pr-create"]).toBe("llm");
    expect(payload.stagePuntReasons?.["pr-create"]).toBe("missing-validate-context");
    // pr-merge still ran deterministically after the pr-create fallthrough.
    expect(payload.stageExecutionPaths?.["pr-merge"]).toBe("deterministic");
  });

  // #3012: a no-diff punt was settled by the verb; the run ends with its
  // verdict and the LLM skill (which would open an empty PR) never runs.
  describe("a no-diff-against-base punt settles instead of running the LLM (#3012)", () => {
    const runNoDiff = async (extra: Record<string, unknown>) => {
      prStageCreate.value = {
        stage: "pr-create",
        path: "punt",
        pr_number: 0,
        reason: "no-diff-against-base",
        rate_limited: false,
        duration_ms: 3,
        ...extra,
      } as typeof prStageCreate.value;
      mockSkillSuccess(); // must NOT be invoked
      const state = createMockStateService("pr-create");
      const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
      orchestrator.setWorktreeOverride(WORKTREE);
      const result = await orchestrator.runPipeline(300);
      const skillStages = vi.mocked(runStageSkillHeadless).mock.calls.map((c) => c[0]);
      return { result, state, skillStages };
    };

    it("closed: fails pr-create with the issue_closed detail and skips the skill", async () => {
      const detail = "issue_closed: pr-create found branch b level with main [#2941]";
      const { result, state, skillStages } = await runNoDiff({
        settled: true,
        issue_closed: true,
        terminal_detail: detail,
      });
      expect(skillStages).not.toContain("pr-create");
      expect(skillStages).not.toContain("pr-merge");
      expect(prStageCalls.value.some((c) => c.verb === "merge")).toBe(false);
      expect(result.success).toBe(false);
      expect(vi.mocked(state.failStage)).toHaveBeenCalledWith("pr-create", detail);
    });

    it("open: fails pr-create with the not-pipeline-actionable detail", async () => {
      const detail =
        "[not-pipeline-actionable] pr-create: branch b has no diff against main [#2941]";
      const { result, state, skillStages } = await runNoDiff({
        settled: true,
        issue_closed: false,
        terminal_detail: detail,
      });
      expect(skillStages).not.toContain("pr-create");
      expect(result.success).toBe(false);
      expect(vi.mocked(state.failStage)).toHaveBeenCalledWith("pr-create", detail);
    });

    it("unsettled (older binary): still skips the skill and parks", async () => {
      const { result, state, skillStages } = await runNoDiff({});
      expect(skillStages).not.toContain("pr-create");
      expect(result.success).toBe(false);
      expect(vi.mocked(state.failStage)).toHaveBeenCalledWith(
        "pr-create",
        expect.stringContaining("[not-pipeline-actionable]")
      );
    });
  });

  // ── Queue conflict recovery (#2841) ─────────────────────────────────────
  //
  // Red-proof: restoring the old `refused` branch (delete the conflict arm of
  // runDeterministicPrStage) fails every test here on the recover call.

  const QUEUE_REASON =
    "merge-queue-failed: merge conflict with main: PR #999 is CONFLICTING (mergeStateStatus DIRTY)";
  const refused = {
    stage: "pr-merge",
    path: "refused",
    pr_number: 999,
    reason: QUEUE_REASON,
    rate_limited: false,
  };
  const rewind = {
    outcome: "rewind",
    reason: "rebase conflict",
    conflicting_files: ["src/a.ts"],
    max_dev_redispatch: 2,
    backtrack_signal: {
      signal_type: "CONFLICT_RESOLUTION_NEEDED",
      emitted_by_stage: "pr-merge",
      backtrack_target_stage: "feature-dev",
      rationale: "conflict",
      evidence: ["src/a.ts"],
      severity: "blocking",
    },
  };
  const run = async () => {
    mockSkillSuccess();
    const state = createMockStateService("pr-merge");
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);
    const result = await orchestrator.runPipeline(300);
    const stages = vi.mocked(runStageSkillHeadless).mock.calls.map((c) => c[0]);
    return { state, result, stages };
  };
  const verbs = (verb: string) => prStageCalls.value.filter((c) => c.verb === verb);

  it("a recovered queue conflict completes pr-merge with no failure", async () => {
    prStageMergeQueue.value = [refused];
    prStageRecover.value = [{ outcome: "recovered", reason: "merged", conflicting_files: [] }];
    const { state, result, stages } = await run();

    expect(verbs("recover")[0].args).toContain(QUEUE_REASON);
    expect(result.success).toBe(true);
    expect(result.failedStage).toBeUndefined();
    expect(state.failStage).not.toHaveBeenCalled();
    expect(stages).not.toContain("pr-merge");
  });

  it("hands recovery the branch updates already made (#4362)", async () => {
    prStageMergeQueue.value = [{ ...refused, branch_updates: 2 }];
    prStageRecover.value = [{ outcome: "recovered", reason: "merged", conflicting_files: [] }];
    await run();

    const args = verbs("recover")[0].args;
    expect(args[args.indexOf("--branch-updates-used") + 1]).toBe("2");
  });

  it("hands recovery the run's repository (#4367)", async () => {
    prStageMergeQueue.value = [refused];
    prStageRecover.value = [{ outcome: "recovered", reason: "merged", conflicting_files: [] }];
    await run();

    const args = verbs("recover")[0].args;
    expect(args).toContain("--repo");
    expect(args[args.indexOf("--repo") + 1]).toBe("TestOrg/test-repo");
  });

  it("omits --repo from recovery when the run's repository is unresolved (#4367)", async () => {
    prStageMergeQueue.value = [refused];
    prStageRecover.value = [{ outcome: "recovered", reason: "merged", conflicting_files: [] }];
    runRepoSlug.value = "";
    try {
      await run();
    } finally {
      runRepoSlug.value = "TestOrg/test-repo";
    }

    expect(verbs("recover")).toHaveLength(1);
    expect(verbs("recover")[0].args).not.toContain("--repo");
  });

  it("a real conflict rewinds to feature-dev and the replay lands the merge", async () => {
    prStageMergeQueue.value = [refused];
    prStageRecover.value = [rewind];
    const { state, result, stages } = await run();

    expect(stages).toContain("feature-dev");
    expect(stages).not.toContain("pr-merge");
    expect(verbs("merge")).toHaveLength(2);
    expect(state.failStage).not.toHaveBeenCalled();
    expect(result.failedStage).toBeUndefined();
    expect(result.terminalKind).toBeUndefined();
  });

  it("stops at exactly max_dev_redispatch and halts naming the files", async () => {
    prStageMergeQueue.value = [refused, refused, refused];
    prStageRecover.value = [rewind, rewind, rewind];
    const { result, stages } = await run();

    expect(stages.filter((s) => s === "feature-dev")).toHaveLength(2);
    expect(verbs("merge")).toHaveLength(3);
    expect(result.failedStage).toBe("pr-merge");
    expect(result.terminalKind).toBe("merge_conflict");
    expect(result.error?.message).toContain("[merge-conflict]");
    expect(result.error?.message).toContain("src/a.ts");
  });

  // ── Resume keeps the conflict budget (#2845) ──────────────────────────
  //
  // Red-proof: dropping the conflictRedispatchCount restore in runPipeline
  // gives the resumed run a fresh budget, so it rewinds and both cases fail.

  const conflictBt = {
    stage: "pr-merge",
    reason: "conflict",
    timestamp: "2026-07-19T00:00:00Z",
    from_stage: "pr-merge",
    to_stage: "feature-dev",
    signal_type: "CONFLICT_RESOLUTION_NEEDED",
    rationale: "conflict",
    attempt_number: 1,
  };
  const resumeRun = async (prior: number) => {
    mockSkillSuccess();
    const state = createMockStateService("pr-merge");
    vi.mocked(state.getState).mockResolvedValue({
      ...makeState("pr-merge"),
      backtracks: Array.from({ length: prior }, () => conflictBt),
      backtrack_count: 0,
      conflict_redispatch_count: prior,
    } as never);
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);
    const result = await orchestrator.runPipeline(300);
    const stages = vi.mocked(runStageSkillHeadless).mock.calls.map((c) => c[0]);
    return { result, stages };
  };

  it("a resumed run that spent its budget halts without another rewind", async () => {
    prStageMergeQueue.value = [refused];
    prStageRecover.value = [rewind];
    const { result, stages } = await resumeRun(2);

    expect(stages).not.toContain("feature-dev");
    expect(result.failedStage).toBe("pr-merge");
    expect(result.terminalKind).toBe("merge_conflict");
    const restored = vi
      .mocked(mockLogger.info)
      .mock.calls.find((c) => String(c[0]).includes("Restored backtrack"));
    expect(restored?.[1]).toMatchObject({ conflictRedispatchCount: 2, traversedEdges: 0 });
  });

  it("a resumed run with one rewind left gets exactly one", async () => {
    prStageMergeQueue.value = [refused, refused];
    prStageRecover.value = [rewind, rewind];
    const { result, stages } = await resumeRun(1);

    expect(stages.filter((s) => s === "feature-dev")).toHaveLength(1);
    expect(result.terminalKind).toBe("merge_conflict");
  });

  it("escapes control characters in the escalated file list", async () => {
    prStageMergeQueue.value = [refused];
    prStageRecover.value = [{ ...rewind, conflicting_files: ["a\nb\u001b[31m.txt"] }];
    const { result } = await resumeRun(2);

    expect(result.error?.message).toContain("a\\nb\\x1b[31m.txt");
    expect([...(result.error?.message ?? "")].some((c) => c.charCodeAt(0) < 0x20)).toBe(false);
  });

  it.each([
    ["escalated", { outcome: "escalated", reason: "no", conflicting_files: ["b.go"] }, "b.go"],
    ["unmatched", { outcome: "unmatched", reason: "off", conflicting_files: [] }, "could not"],
    ["a verb error", null, "recovery could not run"],
  ])("%s halts as merge_conflict and never reaches the LLM", async (_n, answer, text) => {
    prStageMergeQueue.value = [refused];
    prStageRecover.value = [answer as Record<string, unknown> | null];
    const { result, stages } = await run();

    expect(stages).not.toContain("pr-merge");
    expect(result.failedStage).toBe("pr-merge");
    expect(result.terminalKind).toBe("merge_conflict");
    expect(result.error?.message).toContain(text);
  });

  // ── Merge-group code failure (#3339) ──────────────────────────────────
  //
  // Red-proof: dropping the code-failure arm (isRecoverableQueueRefusal back
  // to conflict-only) leaves the verb uncalled and the run failed.

  const CODE_REASON =
    'merge-queue-failed: merge-group code failure: job "test" step "Run go test" failed in the repository\'s own check';
  const codeRefused = { ...refused, reason: CODE_REASON };
  const codeRewind = {
    outcome: "rewind",
    action: "merge-queue-code-failure",
    reason: "merge-group code failure in the PR's own check",
    conflicting_files: [],
    // 0: a code rewind that went through the conflict counter would halt at
    // once, so the rewind tests below prove the Go ledger is the only bound.
    max_dev_redispatch: 0,
    backtrack_signal: {
      signal_type: "MERGE_QUEUE_CODE_FAILURE",
      emitted_by_stage: "pr-merge",
      backtrack_target_stage: "feature-dev",
      rationale: "check test failed",
      evidence: ["Job log excerpt:\nFAIL TestThing"],
      severity: "warning",
    },
  };
  const runWithRunId = async (runId: string | null) => {
    mockSkillSuccess();
    const state = createMockStateService("pr-merge");
    vi.mocked(state.getRunId).mockReturnValue(runId);
    const orchestrator = new HeadlessOrchestrator(state, mockLogger, { contextFileWaitMs: 0 });
    orchestrator.setWorktreeOverride(WORKTREE);
    const result = await orchestrator.runPipeline(300);
    const stages = vi.mocked(runStageSkillHeadless).mock.calls.map((c) => c[0]);
    return { state, result, stages };
  };

  it("a merge-group code failure rewinds to feature-dev with the signal, passing --run-id", async () => {
    prStageMergeQueue.value = [codeRefused];
    prStageRecover.value = [codeRewind];
    const writes = vi.spyOn(fs, "writeFileSync");
    const { state, result, stages } = await runWithRunId("run-abc");

    const args = verbs("recover")[0].args;
    expect(args).toContain(CODE_REASON);
    expect(args[args.indexOf("--run-id") + 1]).toBe("run-abc");
    expect(stages).toContain("feature-dev");
    expect(stages).not.toContain("pr-merge");
    expect(verbs("merge")).toHaveLength(2);
    expect(state.failStage).not.toHaveBeenCalled();
    expect(result.failedStage).toBeUndefined();
    const feedback = writes.mock.calls.find((c) => String(c[0]).includes("feedback-300"));
    expect(String(feedback?.[1])).toContain("MERGE_QUEUE_CODE_FAILURE");
    expect(String(feedback?.[1])).toContain("FAIL TestThing");
  });

  it("is bounded by the Go ledger, not max_dev_redispatch: escalated fails the run as a plain refusal", async () => {
    prStageMergeQueue.value = [codeRefused, codeRefused];
    prStageRecover.value = [
      codeRewind,
      { outcome: "escalated", reason: "already sent back to feature-dev once" },
    ];
    const { result, stages } = await runWithRunId("run-abc");

    expect(stages.filter((s) => s === "feature-dev")).toHaveLength(1);
    expect(stages).not.toContain("pr-merge");
    expect(result.failedStage).toBe("pr-merge");
    expect(result.terminalKind).toBeUndefined();
    expect(result.error?.message).toContain("deterministic pr-merge refused");
    expect(result.error?.message).toContain("already sent back to feature-dev once");
    expect(result.error?.message).not.toContain("[merge-conflict]");
  });

  it("omits --run-id when the run has none, so Go escalates", async () => {
    prStageMergeQueue.value = [codeRefused];
    prStageRecover.value = [{ outcome: "escalated", reason: "no run id" }];
    const { result } = await runWithRunId(null);

    expect(verbs("recover")[0].args).not.toContain("--run-id");
    expect(result.failedStage).toBe("pr-merge");
    expect(result.terminalKind).toBeUndefined();
  });

  it("a non-conflict refusal stays a plain refusal with no recovery", async () => {
    prStageMerge.value = { ...refused, reason: "generated steering on the head" };
    const { result } = await run();

    expect(verbs("recover")).toHaveLength(0);
    expect(result.failedStage).toBe("pr-merge");
    expect(result.terminalKind).toBeUndefined();
  });
});
