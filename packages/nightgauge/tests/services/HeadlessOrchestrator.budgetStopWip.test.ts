/**
 * HeadlessOrchestrator.budgetStopWip.test.ts
 *
 * Issue #4423: the budget-stop WIP commit is pushed, so it must not carry the
 * issue's knowledge files, which pr-create commits only after a secret scan.
 *
 * Uses real git repositories (bare origin + clone), because the behaviour under
 * test is what the commit and the pushed branch contain.
 */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { execFileSync } from "child_process";
import * as fs from "fs";
import * as os from "os";
import * as path from "path";
import { HeadlessOrchestrator } from "../../src/services/HeadlessOrchestrator";
import type { Logger } from "../../src/utils/logger";
import { failGitReset } from "../helpers/failGitReset";

// Mock skillRunner so importing the orchestrator doesn't pull the real CLI.
vi.mock("../../src/utils/skillRunner", () => ({
  hasActiveProcess: vi.fn().mockReturnValue(false),
  killAllActiveProcesses: vi.fn(),
  getActiveInteractiveProcess: vi.fn().mockReturnValue(null),
  runStageSkillHeadless: vi.fn(),
  getNextStage: vi.fn(),
  getStageLabel: vi.fn((stage: string) => stage),
  resolveModel: vi.fn().mockReturnValue({ model: "sonnet", source: "default" }),
}));

const ISSUE = 252;
const BRANCH = "feat/252-test-branch";
const DECISIONS = ".nightgauge/knowledge/features/252-test/decisions.md";
const OTHER = ".nightgauge/knowledge/features/2520-other/decisions.md";

let root: string;
let originDir: string;
let workDir: string;
let logger: Logger;

function git(cwd: string, ...args: string[]): string {
  return execFileSync("git", args, { cwd, encoding: "utf-8" });
}

function write(rel: string, content: string): void {
  fs.mkdirSync(path.dirname(path.join(workDir, rel)), { recursive: true });
  fs.writeFileSync(path.join(workDir, rel), content);
}

async function budgetStop(): Promise<void> {
  const orch = new HeadlessOrchestrator(null as never, logger, {
    contextFileWaitMs: 0,
  } as never);
  vi.spyOn(
    orch as never as { getWorkingDirectory: () => string },
    "getWorkingDirectory"
  ).mockReturnValue(workDir);
  await (
    orch as unknown as {
      autoCommitWorktreeWIP: (issueNumber: number, stage: string) => Promise<void>;
    }
  ).autoCommitWorktreeWIP(ISSUE, "feature-dev");
}

describe("HeadlessOrchestrator.autoCommitWorktreeWIP (#4423)", () => {
  beforeEach(() => {
    logger = {
      info: vi.fn(),
      warn: vi.fn(),
      error: vi.fn(),
      debug: vi.fn(),
    } as unknown as Logger;
    root = fs.mkdtempSync(path.join(os.tmpdir(), "budget-stop-wip-"));
    originDir = path.join(root, "origin.git");
    workDir = path.join(root, "work");
    fs.mkdirSync(originDir);
    git(originDir, "init", "--quiet", "--bare", "--initial-branch=main");
    git(root, "clone", "--quiet", originDir, workDir);
    git(workDir, "config", "user.email", "test@nightgauge.dev");
    git(workDir, "config", "user.name", "Test");
    git(workDir, "config", "commit.gpgsign", "false");
    git(workDir, "checkout", "--quiet", "-b", BRANCH);
    write("base.txt", "base\n");
    write(DECISIONS, "old\n");
    git(workDir, "add", "-A");
    git(workDir, "commit", "--quiet", "-m", "base commit");
    git(workDir, "push", "--quiet", "-u", "origin", BRANCH);
  });

  afterEach(() => {
    vi.unstubAllEnvs();
    fs.rmSync(root, { recursive: true, force: true });
  });

  it("commits and pushes the source change without the modified decisions.md", async () => {
    write(DECISIONS, "unscanned\n");
    write("base.txt", "changed\n");
    write("src/a.ts", "export {};\n");
    write(OTHER, "another issue's\n");

    await budgetStop();

    expect(logger.warn).not.toHaveBeenCalled();
    expect(git(workDir, "log", "-1", "--format=%s")).toContain("WIP: budget-exceeded");
    const files = git(workDir, "show", "--name-only", "--format=", "HEAD").trim().split("\n");
    expect(files.sort()).toEqual([OTHER, "base.txt", "src/a.ts"]);

    // The push published the source change and the old knowledge content only.
    expect(git(originDir, "rev-parse", BRANCH)).toBe(git(workDir, "rev-parse", "HEAD"));
    expect(git(originDir, "show", `${BRANCH}:base.txt`)).toBe("changed\n");
    expect(git(originDir, "show", `${BRANCH}:${DECISIONS}`)).toBe("old\n");

    // The edit is still there, uncommitted: the state pr-create scans.
    expect(git(workDir, "status", "--porcelain")).toBe(` M ${DECISIONS}\n`);
    expect(fs.readFileSync(path.join(workDir, DECISIONS), "utf-8")).toBe("unscanned\n");
  });

  it("makes no commit and no push when the unstage fails", async () => {
    const head = git(workDir, "rev-parse", "HEAD");
    write(DECISIONS, "unscanned\n");
    write("base.txt", "changed\n");
    failGitReset(path.join(root, "shim"));

    await budgetStop();

    expect(logger.warn).toHaveBeenCalled();
    expect(git(workDir, "rev-parse", "HEAD")).toBe(head);
    expect(git(originDir, "rev-parse", BRANCH)).toBe(head);
  });

  it("makes no commit and no push when only knowledge files changed", async () => {
    const head = git(workDir, "rev-parse", "HEAD");
    write(DECISIONS, "unscanned\n");

    await budgetStop();

    expect(logger.warn).not.toHaveBeenCalled();
    expect(git(workDir, "rev-parse", "HEAD")).toBe(head);
    expect(git(originDir, "rev-parse", BRANCH)).toBe(head);
    expect(git(workDir, "status", "--porcelain")).toBe(` M ${DECISIONS}\n`);
  });
});
