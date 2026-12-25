/**
 * knowledgeStaging.test.ts
 *
 * Issue #4423: WIP commits leave out the knowledge files pr-create has not
 * scanned yet. The commit behaviour itself is covered, on real repositories, in
 * preserveWorkInProgress.test.ts and HeadlessOrchestrator.budgetStopWip.test.ts.
 */

import { describe, it, expect, vi } from "vitest";
import { execFileSync } from "child_process";
import * as fs from "fs";
import * as os from "os";
import * as path from "path";
import { failGitReset } from "../helpers/failGitReset";
import { knowledgePathspec, unstageKnowledge } from "../../src/utils/knowledgeStaging";

describe("knowledgePathspec (#4423)", () => {
  it("matches the pathspec pr-create scans and commits", () => {
    const goSource = fs.readFileSync(
      path.resolve(__dirname, "../../../../internal/orchestrator/stages/prcreate_knowledge.go"),
      "utf-8"
    );
    const format =
      /func knowledgePathspec\(issueNumber int\) string \{\s*return fmt\.Sprintf\("([^"]+)", issueNumber\)/.exec(
        goSource
      )?.[1];

    expect(format).toBeDefined();
    expect(knowledgePathspec(4423)).toBe(format!.replace("%d", "4423"));
  });

  it("covers the whole knowledge base without an issue number", () => {
    expect(knowledgePathspec()).toBe(":(top).nightgauge/knowledge");
  });
});

describe("unstageKnowledge (#4423)", () => {
  it("throws when only the reset fails, so the caller does not commit", async () => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), "ng-unstage-"));
    execFileSync("git", ["init", "--quiet"], { cwd: dir });
    failGitReset(path.join(dir, "shim"));
    try {
      await expect(unstageKnowledge(dir, 4423)).rejects.toThrow();
    } finally {
      vi.unstubAllEnvs();
      fs.rmSync(dir, { recursive: true, force: true });
    }
  });
});
