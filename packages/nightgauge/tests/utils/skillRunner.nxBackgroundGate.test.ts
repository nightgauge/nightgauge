/**
 * skillRunner.nxBackgroundGate.test.ts
 *
 * Regression tests for Issue #4332: the Nx stall-multiple escalation
 * (`nx-stall-multiple`) killed a `feature-validate` stage whose own gate was
 * still running and writing to its declared log, because booked cost was $0.0000
 * (below `minCostToActivateUsd`) so `ProgressMonitor.check()` returned before
 * `pollExternalProgress()` could refresh `msSinceLastActivity`.
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { spawn } from "child_process";
import * as fs from "fs";

const gateLogState = vi.hoisted(() => ({ size: 100 }));

vi.mock("vscode", () => ({
  workspace: {
    workspaceFolders: [{ uri: { fsPath: "/test/workspace" } }],
  },
  window: {
    terminals: [],
    createTerminal: vi.fn(() => ({ show: vi.fn(), sendText: vi.fn() })),
    showWarningMessage: vi.fn().mockResolvedValue(undefined),
  },
  extensions: {
    getExtension: vi.fn(() => null),
  },
}));

vi.mock("fs", () => ({
  existsSync: vi.fn(),
  readFileSync: vi.fn(),
  writeFileSync: vi.fn(),
  mkdirSync: vi.fn(),
  statSync: vi.fn((p: unknown) => {
    if (String(p) === "/tmp/gate.log") {
      return { size: gateLogState.size };
    }
    const err = new Error(
      `ENOENT: no such file or directory, stat '${String(p)}'`
    ) as NodeJS.ErrnoException;
    err.code = "ENOENT";
    throw err;
  }),
}));

vi.mock("child_process", async () => {
  const { isSkillRenderCall, skillRenderStdout } = await import("../helpers/skillRender");
  return {
    spawn: vi.fn(),
    execFileSync: vi.fn((_cmd: string, args: string[]) =>
      isSkillRenderCall(args) ? skillRenderStdout(args) : ""
    ),
    execFile: vi.fn(
      (
        _cmd: string,
        _args: string[],
        _opts: unknown,
        cb: (e: Error | null, s: string, t: string) => void
      ) => {
        cb(new Error("no children"), "", "");
      }
    ),
  };
});

vi.mock("../../src/utils/configPathResolver", () => ({
  resolveConfigPathSync: vi.fn(() => ({
    path: "/test/workspace/.nightgauge/config.yaml",
    isLegacy: false,
    exists: false,
  })),
  logDeprecationWarning: vi.fn(),
}));

vi.mock("../../src/utils/nightgaugeConfig", async () => {
  const actual = await vi.importActual<Record<string, unknown>>("../../src/utils/nightgaugeConfig");
  return {
    ...actual,
    getAuthProvider: vi.fn(() => "max"),
    getPerformanceMode: vi.fn(() => "elevated"),
  };
});

vi.mock("../../src/services/RepositoryContextLoader", () => ({
  RepositoryContextLoader: {
    getInstance: vi.fn(() => ({
      getCurrentRepository: vi.fn().mockReturnValue(null),
      getWorkingDirectory: vi.fn().mockReturnValue("/test/workspace"),
    })),
  },
}));

import { runStageSkillHeadless, killAllActiveProcesses } from "../../src/utils/skillRunner";
import { createMockChildProcess, type MockChildProcess } from "../mocks/child-process";

const MOCK_SKILL_CONTENT = `---
name: feature-validate
allowed-tools: Read Write Edit Bash
---
# Feature Validate
`;

const TASK_STARTED =
  '{"type":"system","subtype":"task_started","task_id":"gate1","tool_use_id":"toolu_gate1","is_backgrounded":true,"task_type":"local_bash"}';
const ASSISTANT_TEXT =
  '{"type":"assistant","message":{"content":[{"type":"text","text":"waiting for gate"}]}}';

describe("Nx stall-multiple background-work gate (#4332)", () => {
  const originalEnv = process.env;
  let proc: MockChildProcess;

  beforeEach(() => {
    vi.clearAllMocks();
    vi.useFakeTimers();
    gateLogState.size = 100;
    process.env = {
      ...originalEnv,
      VITEST: "true",
    };
    delete process.env.NIGHTGAUGE_PIPELINE_STALL_IDLE_MS;
    delete process.env.NIGHTGAUGE_PIPELINE_STALL_THRESHOLD_MS;
    vi.mocked(fs.existsSync).mockImplementation((p: unknown) => {
      const filePath = String(p);
      return (
        filePath.includes("SKILL.md") ||
        /skills[\\/]/.test(filePath) ||
        /nightgauge-sdk[\\/]dist[\\/]cli[\\/]index\.js/.test(filePath)
      );
    });
    vi.mocked(fs.readFileSync).mockReturnValue(MOCK_SKILL_CONTENT);
    proc = createMockChildProcess();
    vi.mocked(spawn).mockReturnValue(proc);
  });

  afterEach(() => {
    killAllActiveProcesses();
    vi.useRealTimers();
    process.env = { ...originalEnv, VITEST: "true" };
    vi.restoreAllMocks();
  });

  it("does not kill a stage at $0 booked cost while a background task is inside backgroundTaskCeilingMs, and logs once", () => {
    const onStderr = vi.fn();
    void runStageSkillHeadless("feature-validate", 42, { onStderr });

    proc.stdout.emit("data", Buffer.from(`${TASK_STARTED}\n`));

    // feature-validate warn threshold is 300s -> 8x = 40m, 9x = 45m, 10x = 50m;
    // both clocks are well past the 120s window, while the background task is
    // still inside the 90m backgroundTaskCeilingMs.
    for (let t = 0; t < 50 * 60_000; t += 30_000) {
      vi.advanceTimersByTime(30_000);
    }

    expect(proc.kill).not.toHaveBeenCalled();

    const deferralLines = onStderr.mock.calls
      .map((c) => String(c[0]))
      .filter((line) => line.includes("[runaway-nx-background-gate]"));
    expect(deferralLines).toHaveLength(1);
    expect(deferralLines[0]).toContain("Kill deferred");
  });

  it("kills a stage when the background task passes backgroundTaskCeilingMs and the declared log does not grow", () => {
    const onStderr = vi.fn();
    void runStageSkillHeadless("feature-validate", 42, { onStderr });

    proc.stdout.emit("data", Buffer.from(`${TASK_STARTED}\n`));
    proc.stdout.emit(
      "data",
      Buffer.from('NIGHTGAUGE_PROGRESS:{"log":"/tmp/gate.log","label":"ci-local.sh"}\n')
    );

    // Inside the 90m backgroundTaskCeilingMs, the stage stays alive past 8x (40m).
    for (let t = 0; t < 90 * 60_000; t += 30_000) {
      vi.advanceTimersByTime(30_000);
    }
    expect(proc.kill).not.toHaveBeenCalled();

    // Past 90m with gateLogState.size unchanged, the next Nx tick (95m = 19x) kills it
    // before the 20m idle-stall threshold expires from 90m.
    for (let t = 0; t < 6 * 60_000 && !vi.mocked(proc.kill).mock.calls.length; t += 30_000) {
      vi.advanceTimersByTime(30_000);
    }

    expect(proc.kill).toHaveBeenCalled();
    const stderr = onStderr.mock.calls.map((c) => String(c[0])).join("");
    expect(stderr).toContain("nx-stall-multiple");
  });

  it("defers when the background task passes backgroundTaskCeilingMs inside backgroundTaskHardCeilingMs and its declared log keeps growing", () => {
    const onStderr = vi.fn();
    void runStageSkillHeadless("feature-validate", 42, { onStderr });

    proc.stdout.emit("data", Buffer.from(`${TASK_STARTED}\n`));
    proc.stdout.emit(
      "data",
      Buffer.from('NIGHTGAUGE_PROGRESS:{"log":"/tmp/gate.log","label":"ci-local.sh"}\n')
    );

    // Advance past 90m up to 100m (20x), growing the declared log on each tick after 90m.
    for (let t = 0; t < 100 * 60_000; t += 30_000) {
      if (t >= 89 * 60_000) {
        gateLogState.size += 64;
      }
      vi.advanceTimersByTime(30_000);
    }

    expect(proc.kill).not.toHaveBeenCalled();
  });

  it("still kills a stage with no background task, no in-flight tool call, and no declared source when both clocks pass the window", () => {
    const onStderr = vi.fn();
    void runStageSkillHeadless("feature-validate", 42, { onStderr });

    // Non-tool stdout every 10m keeps raw idle < 20m stallKillMs without
    // refreshing productive progress or tool activity.
    for (let t = 0; t < 41 * 60_000 && !vi.mocked(proc.kill).mock.calls.length; t += 30_000) {
      if (t % (10 * 60_000) === 0) {
        proc.stdout.emit("data", Buffer.from(`${ASSISTANT_TEXT}\n`));
      }
      vi.advanceTimersByTime(30_000);
    }

    expect(proc.kill).toHaveBeenCalled();
    const stderr = onStderr.mock.calls.map((c) => String(c[0])).join("");
    expect(stderr).toContain("nx-stall-multiple");
  });
});
