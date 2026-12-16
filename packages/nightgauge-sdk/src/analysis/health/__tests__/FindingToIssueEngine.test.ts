/**
 * FindingToIssueEngine — sub-issues and board sync go through the nightgauge
 * binary (#3939), not the deleted hook scripts.
 *
 * Stub `nightgauge` and `gh` binaries record every argv element, so the
 * assertions name the exact verbs and arguments the engine runs.
 */

import { mkdtempSync, readFileSync, rmSync, writeFileSync, existsSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { FindingToIssueEngine } from "../FindingToIssueEngine.js";
import { findingToLabels } from "../severityMapping.js";
import type { Finding, HealthAnalysisResult } from "../types.js";

let dir: string;
let savedBin: string | undefined;
let savedPath: string | undefined;

/** Each invocation is one line: argv elements joined by \x1f, newlines escaped. */
const RECORDER = `
log="$STUB_DIR/$(basename "$0").log"
first=1
for a in "$@"; do
  if [ $first -eq 0 ]; then printf '\\037' >> "$log"; fi
  first=0
  printf '%s' "$a" | sed 's/$/\\\\n/' | tr -d '\\n' >> "$log"
done
printf '\\n' >> "$log"
`;

function writeStub(name: string, body: string): void {
  writeFileSync(join(dir, name), `#!/bin/sh\nSTUB_DIR='${dir}'\n${RECORDER}\n${body}\n`, {
    mode: 0o755,
  });
}

function calls(name: string): string[][] {
  const log = join(dir, `${name}.log`);
  if (!existsSync(log)) return [];
  return readFileSync(log, "utf-8")
    .split("\n")
    .filter((l) => l !== "")
    .map((l) => l.split("\x1f").map((a) => a.replace(/\\n$/, "").replace(/\\n/g, "\n")));
}

function finding(id: string, title: string): Finding {
  return {
    id,
    dimension: "reliability",
    severity: "high",
    title,
    description: "line one\nline two",
    impact: "impact",
    recommendation: "fix it",
    evidence: {},
    confidence: "high",
  } as Finding;
}

function analysis(findings: Finding[]): HealthAnalysisResult {
  return {
    dimensions: {
      reliability: {
        dimension: "reliability",
        score: 10,
        status: "critical",
        findings,
        metrics: {},
        hasEnoughData: true,
        sampleSize: 10,
      },
    },
    crossReferences: [],
    overallScore: 10,
    summary: "",
    analyzedAt: "2026-12-07T00:00:00Z",
  } as unknown as HealthAnalysisResult;
}

beforeEach(() => {
  dir = mkdtempSync(join(tmpdir(), "finding-to-issue-"));
  savedBin = process.env.NIGHTGAUGE_BIN;
  savedPath = process.env.PATH;
  writeStub(
    "nightgauge",
    `if [ "$1" = issue ] && [ "$2" = create-sub ]; then
  printf '{"number":4242,"url":"https://github.com/o/r/issues/4242"}\\n'
fi`
  );
  writeStub(
    "gh",
    `case "$1 $2" in
  "issue create") echo https://github.com/o/r/issues/100 ;;
  "issue list") echo '[]' ;;
esac`
  );
  process.env.NIGHTGAUGE_BIN = join(dir, "nightgauge");
  process.env.PATH = `${dir}:${savedPath ?? ""}`;
});

afterEach(() => {
  if (savedBin === undefined) delete process.env.NIGHTGAUGE_BIN;
  else process.env.NIGHTGAUGE_BIN = savedBin;
  process.env.PATH = savedPath;
  rmSync(dir, { recursive: true, force: true });
});

/** The board add of the stub epic (#100); every epic test expects exactly one. */
const EPIC_ADD = ["project", "add", "100", "--repo", "o/r"];

// Each case spawns stub `nightgauge`/`gh` shell processes per verb; under the
// full gate's load alongside the Go suites that can exceed vitest's 5 s
// default, so every case gets an explicit budget (#3888).
const STUB_SPAWN_TIMEOUT_MS = 30_000;

describe(
  "FindingToIssueEngine nightgauge verbs (#3939)",
  { timeout: STUB_SPAWN_TIMEOUT_MS },
  () => {
    it("creates sub-issues with issue create-sub and adds them to the board", async () => {
      const tricky = 'Quote " dollar $HOME tick `id`';
      const engine = new FindingToIssueEngine({ repository: "o/r" });
      const result = await engine.generate(
        analysis([finding("f1", tricky), finding("f2", "Second"), finding("f3", "Third")])
      );

      const ng = calls("nightgauge");
      const creates = ng.filter((c) => c[0] === "issue" && c[1] === "create-sub");
      expect(creates).toHaveLength(3);

      const first = creates[0];
      expect(first.slice(0, 3)).toEqual(["issue", "create-sub", "100"]);
      expect(first[3]).toBe("--title");
      expect(first[4]).toContain(tricky);
      expect(first[5]).toBe("--body");
      expect(first[6]).toContain("line one\nline two");
      expect(first.slice(-3)).toEqual(["--repo", "o/r", "--json"]);
      const labels = findingToLabels(finding("f1", tricky));
      expect(labels.length).toBeGreaterThan(0);
      expect(first.slice(7, -3)).toEqual(labels.flatMap((l) => ["--labels", l]));

      // Each create-sub is followed by a board add of the new issue.
      for (const c of creates) {
        expect(ng[ng.indexOf(c) + 1]).toEqual(["project", "add", "4242", "--repo", "o/r"]);
      }

      for (const si of result.epicGroups[0].subIssues) {
        expect(si.issueNumber).toBe(4242);
        expect(si.issueUrl).toBe("https://github.com/o/r/issues/4242");
      }
      expect(result.issuesCreated).toBe(3);
    });

    it("adds the epic to the board with project add (#3950)", async () => {
      const engine = new FindingToIssueEngine({ repository: "o/r" });
      const result = await engine.generate(
        analysis([finding("f1", "A"), finding("f2", "B"), finding("f3", "C")])
      );
      const ng = calls("nightgauge");
      expect(ng[0]).toEqual(["project", "add", "100", "--repo", "o/r"]);
      expect(ng.findIndex((c) => c[1] === "create-sub")).toBeGreaterThan(0);
      expect(result.epicGroups[0].epicNumber).toBe(100);
      expect(result.epicGroups[0].projectAddError).toBeUndefined();
    });

    it("adds a standalone issue to the board with project add", async () => {
      const engine = new FindingToIssueEngine({ repository: "o/r" });
      const result = await engine.generate(analysis([finding("f1", "Only one")]));

      expect(calls("nightgauge")).toEqual([["project", "add", "100", "--repo", "o/r"]]);
      expect(result.generatedIssues[0].issueNumber).toBe(100);
    });

    it("returns no issue number when issue create-sub fails", async () => {
      writeStub("nightgauge", "echo 'gh: parent not found' >&2; exit 1");
      const engine = new FindingToIssueEngine({ repository: "o/r" });
      const result = await engine.generate(
        analysis([finding("f1", "A"), finding("f2", "B"), finding("f3", "C")])
      );
      expect(result.epicGroups[0].subIssues).toHaveLength(3);
      expect(result.epicGroups[0].subIssues.every((si) => si.issueNumber === undefined)).toBe(true);
      for (const si of result.epicGroups[0].subIssues) {
        expect(si.error).toMatch(/create-sub \d+ failed: gh: parent not found/);
      }
      expect(calls("nightgauge").filter((c) => c[0] === "project")).toEqual([EPIC_ADD]);
    });

    it("keeps the issue number when project add fails", async () => {
      writeStub(
        "nightgauge",
        `if [ "$1" = project ]; then echo 'board unreachable' >&2; exit 1; fi
printf '{"number":4242,"url":"https://github.com/o/r/issues/4242"}\\n'`
      );
      const engine = new FindingToIssueEngine({ repository: "o/r" });
      const epic = await engine.generate(
        analysis([finding("f1", "A"), finding("f2", "B"), finding("f3", "C")])
      );
      expect(epic.epicGroups[0].subIssues.map((si) => si.issueNumber)).toEqual([4242, 4242, 4242]);
      expect(epic.epicGroups[0].epicNumber).toBe(100);
      expect(epic.epicGroups[0].projectAddError).toMatch(
        /project add 100 failed: board unreachable$/
      );
      for (const si of epic.epicGroups[0].subIssues) {
        expect(si.error).toBeUndefined();
        expect(si.projectAddError).toMatch(/project add 4242 failed: board unreachable$/);
      }
      const solo = await engine.generate(analysis([finding("f9", "Solo")]));
      expect(solo.generatedIssues[0].issueNumber).toBe(100);
      expect(solo.generatedIssues[0].projectAddError).toMatch(
        /project add 100 failed: board unreachable$/
      );
    });

    it("omits --repo when no repository is configured", async () => {
      const engine = new FindingToIssueEngine();
      await engine.generate(analysis([finding("f1", "A"), finding("f2", "B"), finding("f3", "C")]));
      const ng = calls("nightgauge");
      expect(ng.length).toBe(7);
      for (const c of ng) expect(c).not.toContain("--repo");
    });

    it("ignores create-sub output without a numeric number", async () => {
      writeStub("nightgauge", `printf '{"issue_number":1}\\n'`);
      const engine = new FindingToIssueEngine({ repository: "o/r" });
      const result = await engine.generate(
        analysis([finding("f1", "A"), finding("f2", "B"), finding("f3", "C")])
      );
      expect(result.epicGroups[0].subIssues).toHaveLength(3);
      expect(result.epicGroups[0].subIssues.every((si) => si.issueNumber === undefined)).toBe(true);
      expect(result.epicGroups[0].subIssues[0].error).toMatch(/no numeric "number"/);
      expect(calls("nightgauge").filter((c) => c[0] === "project")).toEqual([EPIC_ADD]);
    });

    it("reports a relative NIGHTGAUGE_BIN as the create-sub error", async () => {
      process.env.NIGHTGAUGE_BIN = "relative/nightgauge";
      const engine = new FindingToIssueEngine({ repository: "o/r" });
      const result = await engine.generate(
        analysis([finding("f1", "A"), finding("f2", "B"), finding("f3", "C")])
      );
      for (const si of result.epicGroups[0].subIssues) {
        expect(si.issueNumber).toBeUndefined();
        expect(si.error).toMatch(/not an absolute path/);
      }
      expect(calls("nightgauge")).toEqual([]);
    });

    it("reports non-JSON create-sub output as the error", async () => {
      writeStub("nightgauge", "echo created");
      const engine = new FindingToIssueEngine({ repository: "o/r" });
      const result = await engine.generate(
        analysis([finding("f1", "A"), finding("f2", "B"), finding("f3", "C")])
      );
      expect(result.epicGroups[0].subIssues[0].error).toMatch(/non-JSON output: created/);
      expect(calls("nightgauge").filter((c) => c[0] === "project")).toEqual([EPIC_ADD]);
    });

    it("falls back to the error message when a failed verb wrote no stderr", async () => {
      writeStub("nightgauge", "exit 3");
      const engine = new FindingToIssueEngine({ repository: "o/r" });
      const result = await engine.generate(
        analysis([finding("f1", "A"), finding("f2", "B"), finding("f3", "C")])
      );
      expect(result.epicGroups[0].subIssues[0].error).toMatch(
        /create-sub 100 failed: Command failed/
      );
    });

    it("reports a failed gh issue create on the issue and the epic", async () => {
      writeStub(
        "gh",
        `case "$1 $2" in
  "issue create") echo 'HTTP 403' >&2; exit 1 ;;
  "issue list") echo '[]' ;;
esac`
      );
      const engine = new FindingToIssueEngine({ repository: "o/r" });
      const solo = await engine.generate(analysis([finding("f9", "Solo")]));
      expect(solo.generatedIssues[0].issueNumber).toBeUndefined();
      expect(solo.generatedIssues[0].error).toBe("gh issue create failed: HTTP 403");

      const epic = await engine.generate(
        analysis([finding("f1", "A"), finding("f2", "B"), finding("f3", "C")])
      );
      expect(epic.epicGroups[0].epicError).toBe("gh issue create failed: HTTP 403");
      expect(epic.epicGroups[0].subIssues[0].error).toBe("gh issue create failed: HTTP 403");
      expect(epic.epicGroups[0].projectAddError).toBeUndefined();
      expect(calls("nightgauge").some((c) => c[0] === "project")).toBe(false);
    });
  }
);
