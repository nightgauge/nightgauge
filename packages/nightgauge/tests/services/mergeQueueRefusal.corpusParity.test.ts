/**
 * mergeQueueRefusal.corpusParity.test.ts
 *
 * The extension's merge-queue refusal classifier asserts the same corpus as Go's
 * recovery.IsQueueCodeFailureText (#4288), so a job named after a structured
 * token cannot route a refusal differently on either side.
 */

import { describe, it, expect } from "vitest";
import { readFileSync } from "node:fs";
import path from "node:path";
import {
  isQueueCodeFailureRefusal,
  isRecoverableQueueRefusal,
  reasonHead,
} from "../../src/services/mergeQueueRefusal";

const REPO_ROOT = path.resolve(__dirname, "../../../..");
const CORPUS_PATH = path.join(
  REPO_ROOT,
  "internal/orchestrator/recovery/testdata/queue-refusal-corpus.json"
);

interface CorpusCase {
  id: string;
  input: string;
  code_failure: boolean;
}

const corpus = JSON.parse(readFileSync(CORPUS_PATH, "utf8")) as { cases: CorpusCase[] };

describe("merge-queue refusal corpus parity (#4288)", () => {
  it("has cases", () => {
    expect(corpus.cases.length).toBeGreaterThan(0);
  });

  for (const c of corpus.cases) {
    it(`${c.id}: code_failure=${c.code_failure}`, () => {
      expect(isQueueCodeFailureRefusal(c.input)).toBe(c.code_failure);
    });
  }

  it("reasonHead stops at the first double quote and lowercases", () => {
    expect(reasonHead('A: B "c" d')).toBe("a: b ");
    expect(reasonHead("NO QUOTE")).toBe("no quote");
  });

  it("still recovers a merge conflict refusal", () => {
    expect(
      isRecoverableQueueRefusal("pr-merge refused: merge-queue-failed: merge conflict with main")
    ).toBe(true);
  });
});
