/**
 * pr-create Phase 2.3 (Proactive Main Branch Merge): runs the shipped
 * STALE_BRANCH_MERGE.md block verbatim under bash (and zsh when installed)
 * against a real temporary clone with a bare origin (#3867, #2781).
 *
 * The block's stale-branch-merge-conflict classification is tested in Go,
 * where the classifier lives: internal/intelligence/failure/taxonomy_test.go.
 */

import { spawnSync, execFileSync } from "node:child_process";
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { afterEach, describe, expect, it } from "vitest";

const BLOCK_PATH = fileURLToPath(new URL("../../_shared/STALE_BRANCH_MERGE.md", import.meta.url));
const BRANCH = "feat/3867-fixture";

function liftBlock(): string {
  const doc = readFileSync(BLOCK_PATH, "utf8");
  const start = doc.indexOf('MERGE_BASE="${BASE_BRANCH:-main}"');
  if (start < 0) throw new Error("block start not found in STALE_BRANCH_MERGE.md");
  const end = doc.indexOf("\nfi\n", start);
  if (end < 0) throw new Error("block end not found in STALE_BRANCH_MERGE.md");
  const block = doc.slice(start, end + 4);
  for (const marker of ["stale-branch-merge-conflict", "merge-in-progress", "push-failed"]) {
    if (!block.includes(marker)) throw new Error(`lifted block lacks ${marker}: bounds drifted`);
  }
  return block;
}

const BLOCK = liftBlock();

function shells(): string[] {
  const out = ["bash"];
  if (spawnSync("sh", ["-c", "command -v zsh"]).status === 0) out.push("zsh");
  return out;
}

const tmpDirs: string[] = [];
afterEach(() => {
  while (tmpDirs.length) rmSync(tmpDirs.pop()!, { recursive: true, force: true });
});

function baseEnv(home: string, stub: string): NodeJS.ProcessEnv {
  const env: NodeJS.ProcessEnv = { ...process.env };
  delete env.NIGHTGAUGE_BIN;
  delete env.BASE_BRANCH;
  for (const k of Object.keys(env)) if (k.startsWith("GIT_")) delete env[k];
  const cfg: [string, string][] = [
    ["gc.auto", "0"],
    ["gc.autoDetach", "false"],
    ["maintenance.auto", "false"],
    ["core.fsmonitor", "false"],
    ["commit.gpgsign", "false"],
    ["core.hooksPath", "/dev/null"],
  ];
  cfg.forEach(([k, v], i) => {
    env[`GIT_CONFIG_KEY_${i}`] = k;
    env[`GIT_CONFIG_VALUE_${i}`] = v;
  });
  return {
    ...env,
    GIT_CONFIG_COUNT: String(cfg.length),
    GIT_CONFIG_NOSYSTEM: "1",
    HOME: home,
    PATH: `${stub}:${process.env.PATH}`,
    GIT_AUTHOR_NAME: "Fixture",
    GIT_AUTHOR_EMAIL: "fixture@example.invalid",
    GIT_COMMITTER_NAME: "Fixture",
    GIT_COMMITTER_EMAIL: "fixture@example.invalid",
    LC_ALL: "C",
  };
}

interface Repo {
  root: string;
  ws: string;
  origin: string;
  env: NodeJS.ProcessEnv;
  git: (...args: string[]) => string;
  gitOrigin: (...args: string[]) => string;
}

/** Stub nightgauge: `git push-branch` pushes (or exits pushExit); everything else exits 0. */
function writeStub(dir: string, pushExit = 0): void {
  mkdirSync(dir, { recursive: true });
  const push =
    pushExit === 0
      ? "exec git push -q origin HEAD"
      : `echo "stub push failed" >&2; exit ${pushExit}`;
  const file = join(dir, "nightgauge");
  writeFileSync(
    file,
    `#!/bin/sh\nif [ "$1" = git ] && [ "$2" = push-branch ]; then\n  ${push}\nfi\nexit 0\n`
  );
  chmodSync(file, 0o755);
}

function makeRepo(pushExit = 0): Repo {
  const root = mkdtempSync(join(tmpdir(), "ng-3867-"));
  tmpDirs.push(root);
  const home = join(root, "home");
  mkdirSync(home);
  const stub = join(root, "bin");
  writeStub(stub, pushExit);
  const env = baseEnv(home, stub);
  const origin = join(root, "origin.git");
  const ws = join(root, "ws");
  const run = (cwd: string, args: string[]) =>
    execFileSync("git", args, {
      cwd,
      env,
      encoding: "utf8",
      stdio: ["ignore", "pipe", "pipe"],
    }).trim();
  run(root, ["init", "-q", "--bare", "-b", "main", origin]);
  run(root, ["clone", "-q", origin, ws]);
  const git = (...args: string[]) => run(ws, args);
  git("checkout", "-q", "-B", "main");
  writeFileSync(join(ws, "f.txt"), "base\n");
  git("add", "f.txt");
  git("commit", "-q", "-m", "base");
  git("push", "-q", "-u", "origin", "main");
  git("checkout", "-q", "-b", BRANCH);
  writeFileSync(join(ws, "feature.txt"), "feature\n");
  git("add", "feature.txt");
  git("commit", "-q", "-m", "feature");
  git("push", "-q", "-u", "origin", BRANCH);
  return { root, ws, origin, env, git, gitOrigin: (...args) => run(origin, args) };
}

/** Advance origin/main by n commits; conflicting edits touch the line the feature edits. */
function advanceMain(r: Repo, n: number, kind: "compatible" | "conflicting"): void {
  r.git("checkout", "-q", "main");
  for (let i = 1; i <= n; i++) {
    const file = kind === "conflicting" ? "f.txt" : `main-${i}.txt`;
    writeFileSync(join(r.ws, file), `main change ${i}\n`);
    r.git("add", file);
    r.git("commit", "-q", "-m", `main ${i}`);
  }
  r.git("push", "-q", "origin", "main");
  r.git("checkout", "-q", BRANCH);
}

/** Feature edits the same line of f.txt that a conflicting main edits. */
function featureTouchesF(r: Repo): void {
  writeFileSync(join(r.ws, "f.txt"), "feature edit\n");
  r.git("commit", "-q", "-am", "feature edits f");
  r.git("push", "-q", "origin", BRANCH);
}

function runBlock(sh: string, r: Repo) {
  const file = join(r.root, "block.sh");
  writeFileSync(file, BLOCK);
  const res = spawnSync(sh, [file], { cwd: r.ws, env: r.env, encoding: "utf8" });
  return { status: res.status, stdout: res.stdout, stderr: res.stderr };
}

const isAncestor = (r: Repo, a: string, b: string) =>
  spawnSync("git", ["merge-base", "--is-ancestor", a, b], { cwd: r.ws, env: r.env }).status === 0;
const hasMergeHead = (r: Repo) =>
  spawnSync("git", ["rev-parse", "-q", "--verify", "MERGE_HEAD"], { cwd: r.ws, env: r.env })
    .status === 0;
const originTip = (r: Repo) => r.gitOrigin("rev-parse", `refs/heads/${BRANCH}`);

describe.each(shells())("STALE_BRANCH_MERGE block under %s", (sh) => {
  it("up-to-date: exits 0 and changes nothing", () => {
    const r = makeRepo();
    const head = r.git("rev-parse", "HEAD");
    const tip = originTip(r);
    const res = runBlock(sh, r);
    expect(res.status, res.stderr).toBe(0);
    expect(res.stdout).toContain("no merge needed");
    expect(r.git("rev-parse", "HEAD")).toBe(head);
    expect(originTip(r)).toBe(tip);
  });

  it.each([1, 5])("behind %i: merges origin/main and pushes the merge", (n) => {
    const r = makeRepo();
    advanceMain(r, n, "compatible");
    const res = runBlock(sh, r);
    expect(res.status, res.stderr).toBe(0);
    expect(res.stdout).toContain(`${n} commit(s) behind`);
    expect(res.stdout).toContain("Merge successful");
    expect(r.git("rev-list", "--parents", "-n1", "HEAD").split(" ")).toHaveLength(3);
    expect(isAncestor(r, "origin/main", "HEAD")).toBe(true);
    expect(originTip(r)).toBe(r.git("rev-parse", "HEAD"));
  });

  it("conflict: exits 1, names the file, aborts the merge, pushes nothing", () => {
    const r = makeRepo();
    featureTouchesF(r);
    advanceMain(r, 1, "conflicting");
    const head = r.git("rev-parse", "HEAD");
    const tip = originTip(r);
    const res = runBlock(sh, r);
    expect(res.status).toBe(1);
    expect(res.stderr).toContain("Outcome: stale-branch-merge-conflict");
    expect(res.stderr).toContain("Conflicting files: f.txt");
    expect(hasMergeHead(r)).toBe(false);
    expect(r.git("status", "--porcelain")).toBe("");
    expect(r.git("rev-parse", "HEAD")).toBe(head);
    expect(originTip(r)).toBe(tip);
  });

  it.each([
    [1, "ERROR: Failed to push merged branch"],
    [3, "origin rejected"],
    [4, "refused this machine's credentials"],
  ])("push-failed (stub exit %i): exits 1, keeps the local merge", (code, line) => {
    const r = makeRepo(code);
    advanceMain(r, 1, "compatible");
    const tip = originTip(r);
    const res = runBlock(sh, r);
    expect(res.status).toBe(1);
    expect(res.stderr).toContain(line);
    expect(originTip(r)).toBe(tip);
    expect(isAncestor(r, "origin/main", "HEAD")).toBe(true);
  });

  it("merge-in-progress: exits 1 and leaves the open merge as found", () => {
    const r = makeRepo();
    featureTouchesF(r);
    advanceMain(r, 1, "conflicting");
    spawnSync("git", ["merge", "--no-edit", "origin/main"], { cwd: r.ws, env: r.env });
    expect(hasMergeHead(r)).toBe(true);
    const unmerged = r.git("ls-files", "-u");
    expect(unmerged).not.toBe("");
    const tip = originTip(r);
    const res = runBlock(sh, r);
    expect(res.status).toBe(1);
    expect(res.stderr).toContain("A merge is already in progress");
    expect(res.stderr).not.toContain("stale-branch-merge-conflict");
    expect(hasMergeHead(r)).toBe(true);
    expect(r.git("ls-files", "-u")).toBe(unmerged);
    expect(originTip(r)).toBe(tip);
  });

  describe("batch: sibling A merged 3 commits to main before B's pr-create", () => {
    it("compatible change: B is merged and pushed", () => {
      const r = makeRepo();
      advanceMain(r, 3, "compatible");
      const res = runBlock(sh, r);
      expect(res.status, res.stderr).toBe(0);
      expect(res.stdout).toContain("3 commit(s) behind");
      expect(originTip(r)).toBe(r.git("rev-parse", "HEAD"));
      expect(isAncestor(r, "origin/main", originTip(r))).toBe(true);
    });

    it("breaking change on B's line: stale-branch-merge-conflict, exit 1", () => {
      const r = makeRepo();
      featureTouchesF(r);
      advanceMain(r, 3, "conflicting");
      const res = runBlock(sh, r);
      expect(res.status).toBe(1);
      expect(res.stderr).toContain("Outcome: stale-branch-merge-conflict");
    });

    it("B already merged A's main: up-to-date, exit 0", () => {
      const r = makeRepo();
      advanceMain(r, 3, "compatible");
      r.git("merge", "-q", "--no-edit", "origin/main");
      r.git("push", "-q", "origin", BRANCH);
      const head = r.git("rev-parse", "HEAD");
      const res = runBlock(sh, r);
      expect(res.status, res.stderr).toBe(0);
      expect(res.stdout).toContain("no merge needed");
      expect(r.git("rev-parse", "HEAD")).toBe(head);
    });
  });
});
