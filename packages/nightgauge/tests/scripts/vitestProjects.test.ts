/**
 * The git-fixture tests run in their own vitest project, once each (#4299).
 *
 * Array options concatenate under `extends: true`, so a config that reads
 * correctly can still collect a file twice. These tests therefore ask vitest
 * what it collects instead of evaluating the globs.
 */

import { describe, it, expect, beforeAll } from "vitest";
import { execFile } from "node:child_process";
import { readdirSync } from "node:fs";
import { join, relative, resolve, sep } from "node:path";
import { promisify } from "node:util";
import config from "../../vitest.config";

const PACKAGE_DIR = resolve(__dirname, "../..");

// A separate copy on purpose: comparing against the config's own array would
// pass when a file is dropped from it.
const GIT_FIXTURE_TESTS = [
  "tests/arrival/dashboardDiscoveryTab.test.ts",
  "tests/orchestrator/context/ContextAssembler.devBaseRef.test.ts",
  "tests/services/HeadlessOrchestrator.budgetStopWip.test.ts",
  "tests/services/HeadlessOrchestrator.validateCommitContract.test.ts",
  "tests/services/OpenCodeSetupService.test.ts",
  "tests/utils/preserveWorkInProgress.test.ts",
  "tests/utils/preservedWip.test.ts",
  "tests/utils/skillRunner.worktreeContainment.test.ts",
  "tests/utils/worktreeContainment.test.ts",
];

// Below the hook limit, so a hung child is killed and the failure names it.
const LIST_TIMEOUT_MS = 50_000;

interface ListedFile {
  file: string;
  projectName?: string;
}

/** What `vitest list` collects, with package-relative POSIX paths. */
async function listCollectedFiles(): Promise<ListedFile[]> {
  // The child must not see this worker's own VITEST_* variables.
  const env = Object.fromEntries(
    Object.entries(process.env).filter(([name]) => !name.startsWith("VITEST"))
  );
  const { stdout } = await promisify(execFile)(
    process.execPath,
    [join(PACKAGE_DIR, "node_modules/vitest/vitest.mjs"), "list", "--filesOnly", "--json"],
    { cwd: PACKAGE_DIR, env, maxBuffer: 16 * 1024 * 1024, timeout: LIST_TIMEOUT_MS }
  );
  return (JSON.parse(stdout) as ListedFile[]).map((entry) => ({
    ...entry,
    file: relative(PACKAGE_DIR, entry.file).split(sep).join("/"),
  }));
}

/** Every *.test.ts under tests/ that vitest should run. */
function testFilesOnDisk(): string[] {
  return readdirSync(join(PACKAGE_DIR, "tests"), { recursive: true, encoding: "utf8" })
    .map((file) => `tests/${file.split(sep).join("/")}`)
    .filter((file) => file.endsWith(".test.ts") && !file.startsWith("tests/playwright/"));
}

/** The inline project named `name` in vitest.config.ts. */
function projectOptions(name: string) {
  for (const project of config.test?.projects ?? []) {
    if (typeof project === "object" && "test" in project && project.test?.name === name) {
      return project.test;
    }
  }
  throw new Error(`vitest.config.ts has no inline project named "${name}"`);
}

describe("vitest projects", () => {
  let listed: ListedFile[];
  const filesIn = (project: string) =>
    listed.filter((entry) => entry.projectName === project).map((entry) => entry.file);

  // Starts a real vitest process, so it needs more than the default hook limit.
  beforeAll(async () => {
    listed = await listCollectedFiles();
  }, 60_000);

  it("collects exactly the git-fixture files in git-fixtures", () => {
    expect(filesIn("git-fixtures").sort()).toEqual([...GIT_FIXTURE_TESTS].sort());
  });

  it("does not collect a git-fixture file in unit", () => {
    const unit = filesIn("unit");
    expect(unit).toContain("tests/scripts/vitestProjects.test.ts");
    expect(unit.filter((file) => GIT_FIXTURE_TESTS.includes(file))).toEqual([]);
  });

  it("collects every test file exactly once", () => {
    expect(listed.map((entry) => entry.file).sort()).toEqual(testFilesOnDisk().sort());
  });

  it("bounds git-fixtures to two workers and 60-second limits", () => {
    expect(projectOptions("git-fixtures")).toMatchObject({
      maxWorkers: 2,
      hookTimeout: 60_000,
      testTimeout: 60_000,
    });
  });

  it("leaves the limits of every other file unchanged", () => {
    expect(config.test?.testTimeout).toBe(15_000);
    expect(config.test?.hookTimeout).toBeUndefined();
    expect(config.test?.maxWorkers).toBeUndefined();
    const unit = projectOptions("unit");
    expect(unit.testTimeout).toBeUndefined();
    expect(unit.hookTimeout).toBeUndefined();
    expect(unit.maxWorkers).toBeUndefined();
  });
});
