/**
 * adapterResolver.keyGateParity.test.ts
 *
 * Issue #4427: the extension names a stage's adapter when it acquires the
 * stored provider key, and the daemon's plan-pause coverage check resolves the
 * same stage with `keyGateAdapter`. Both must agree on the stage env variable
 * and the config keys, so this file and TestKeyGateAdapter_ExtensionParity read
 * the same cases. Two inputs have one reader and are left out: only Go reads
 * NIGHTGAUGE_ADAPTER, only the extension reads NIGHTGAUGE_UI_CORE_ADAPTER.
 *
 * @see internal/orchestrator/provider_key_gate_test.go
 */

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { PIPELINE_STAGE_ORDER, type PipelineStage } from "@nightgauge/sdk";

vi.mock("vscode", () => ({ workspace: { workspaceFolders: undefined } }));

import { resolveStageAdapter } from "../../../src/utils/resolvers/adapterResolver";

interface ParityCase {
  name: string;
  yaml: string;
  env: Record<string, string>;
  want: Record<string, string>;
}

const CASES = JSON.parse(
  fs.readFileSync(
    path.resolve(
      __dirname,
      "../../../../../internal/orchestrator/testdata/stage_adapter_parity_cases.json"
    ),
    "utf-8"
  )
) as ParityCase[];

/** The stages the extension spawns: the SDK's order without its bookends. */
const SPAWNED_STAGES = PIPELINE_STAGE_ORDER.filter(
  (stage) => stage !== "pipeline-start" && stage !== "pipeline-finish"
);

describe("resolveStageAdapter matches the daemon's keyGateAdapter (#4427)", () => {
  let root: string;

  beforeEach(() => {
    vi.stubEnv("NIGHTGAUGE_UI_CORE_ADAPTER", "");
    root = fs.mkdtempSync(path.join(os.tmpdir(), "adapter-parity-"));
    fs.mkdirSync(path.join(root, ".nightgauge"));
  });

  afterEach(() => {
    vi.unstubAllEnvs();
    fs.rmSync(root, { recursive: true, force: true });
  });

  it.each(CASES)("$name", ({ yaml, env, want }) => {
    fs.writeFileSync(path.join(root, ".nightgauge", "config.yaml"), yaml);

    expect(Object.keys(want)).toEqual(expect.arrayContaining(SPAWNED_STAGES));
    // The Go test checks that `want` names every stage the daemon knows, which
    // is more than the SDK's type lists.
    const got = Object.fromEntries(
      Object.keys(want).map((stage) => [
        stage,
        resolveStageAdapter(stage as PipelineStage, root, env).adapter,
      ])
    );

    expect(got).toEqual(want);
  });
});
