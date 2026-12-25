/**
 * Keeps knowledge files out of the machine-made WIP commits (Issue #4423).
 *
 * `pr-create` secret-scans an issue's knowledge files and only then commits
 * them, and it looks only at uncommitted ones. A WIP commit that stages the
 * whole worktree would carry a tracked knowledge file past that scan.
 */

import { execFile } from "child_process";
import { promisify } from "util";

// #2884: never a sync subprocess — this runs on the extension host event loop.
const execFileAsync = promisify(execFile);

const GIT_TIMEOUT_MS = 15_000;

/** Room for the path list of a very large commit; the 1 MiB default is not. */
const GIT_MAX_BUFFER = 64 * 1024 * 1024;

/** The knowledge base, from the repository root. */
const KNOWLEDGE_DIR = ".nightgauge/knowledge";

/**
 * Pathspec for the issue's knowledge files. It must match `knowledgePathspec`
 * in `internal/orchestrator/stages/prcreate_knowledge.go`, which decides what
 * `pr-create` scans. Without an issue number it covers the whole knowledge base.
 */
export function knowledgePathspec(issueNumber?: number): string {
  return issueNumber
    ? `:(top,glob)${KNOWLEDGE_DIR}/features/${issueNumber}-*/**`
    : `:(top)${KNOWLEDGE_DIR}`;
}

/**
 * Unstage the issue's knowledge files, leaving them as they are on disk, and
 * return the paths that are still staged.
 *
 * Call it after `git add -A`: an exclude pathspec on `git add` exits 1 where
 * the knowledge directory is ignored. Throws when git fails; the caller must
 * then not commit.
 */
export async function unstageKnowledge(cwd: string, issueNumber?: number): Promise<string[]> {
  const options = {
    cwd,
    encoding: "utf-8" as const,
    timeout: GIT_TIMEOUT_MS,
    maxBuffer: GIT_MAX_BUFFER,
    env: { ...process.env, GIT_TERMINAL_PROMPT: "0" },
  };
  await execFileAsync("git", ["reset", "-q", "--", knowledgePathspec(issueNumber)], options);
  const { stdout } = await execFileAsync(
    "git",
    ["diff", "--cached", "--name-only", "--no-renames", "-z"],
    options
  );
  return stdout.split("\0").filter((p) => p.length > 0);
}
