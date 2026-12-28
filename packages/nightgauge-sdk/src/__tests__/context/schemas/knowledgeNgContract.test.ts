/**
 * The `ng:` block against internal/knowledge/testdata/ng, which the Go test
 * ng_contract_test.go reads too. A key or value added to one side fails that
 * side's test until the contract has it, and then the other side's.
 */
import * as fs from "node:fs";
import * as path from "node:path";
import { describe, expect, it } from "vitest";
import {
  KnowledgeClassificationSchema,
  KnowledgeEntrySchema,
  KnowledgeLifecycleSchema,
  KnowledgeNGSchema,
  MemoryTypeSchema,
  effectiveNG,
} from "../../../context/schemas/index.js";
import { KnowledgeService } from "../../../services/KnowledgeService.js";

interface NgContract {
  keys: string[];
  values: Record<string, string[]>;
  cases: {
    file: string;
    ng: Record<string, unknown>;
    unknown?: Record<string, unknown>;
  }[];
  invalid: { key: string; value: string }[];
}

const fixtures = path.resolve(__dirname, "../../../../../../internal/knowledge/testdata/ng");
const contract = JSON.parse(
  fs.readFileSync(path.join(fixtures, "contract.json"), "utf-8")
) as NgContract;

async function readEntry(file: string) {
  const { entry } = await new KnowledgeService(fixtures).read(path.join(fixtures, file));
  if (entry === null) throw new Error(`${file} does not parse`);
  return entry;
}

describe("ng contract", () => {
  it("declares exactly the contract's keys", () => {
    expect(Object.keys(KnowledgeNGSchema.shape).sort()).toEqual([...contract.keys].sort());
  });

  it("allows exactly the contract's values", () => {
    expect({
      memory_type: MemoryTypeSchema.options,
      classification: KnowledgeClassificationSchema.options,
      lifecycle: KnowledgeLifecycleSchema.options,
    }).toEqual(contract.values);
  });

  it.each(contract.cases)("reads $file with its defaults", async ({ file, ng, unknown }) => {
    expect(Object.keys(ng).sort()).toEqual([...contract.keys].sort());
    expect(effectiveNG(await readEntry(file))).toEqual({ ...ng, ...unknown });
  });

  it("authors every key in every-key.md", async () => {
    const { ng } = await readEntry("every-key.md");
    expect(Object.keys(ng ?? {}).sort()).toEqual([...contract.keys].sort());
  });

  it.each(contract.invalid)("rejects $key = '$value'", ({ key, value }) => {
    const result = KnowledgeEntrySchema.safeParse({ type: "note", ng: { [key]: value } });
    expect(result.success).toBe(false);
    expect(result.error?.issues.map((i) => i.path)).toEqual([["ng", key]]);
  });

  it("adds no default when it parses", async () => {
    // update() writes the parsed entry back, so a default added here would
    // land on disk as if someone had authored it.
    expect(await readEntry("no-block.md")).not.toHaveProperty("ng");
    const entry = await readEntry("draft-defaults.md");
    expect(entry.ng).toEqual({ scope: "nightgauge" });
    effectiveNG(entry);
    expect(entry.ng).toEqual({ scope: "nightgauge" });
  });

  it("gives the defaults for a missing entry", () => {
    const want = contract.cases.find((c) => c.file === "no-block.md")?.ng;
    expect(effectiveNG(null)).toEqual(want);
    expect(effectiveNG(undefined)).toEqual(want);
  });
});
