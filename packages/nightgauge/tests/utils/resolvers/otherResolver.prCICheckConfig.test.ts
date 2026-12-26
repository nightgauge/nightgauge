/**
 * otherResolver.prCICheckConfig.test.ts
 *
 * Tests for `getPrCICheckConfig` (Issue #4325). `pr.ci_check_timeout` is read
 * by the Go layer only, so its env var must not affect the auto-fix settings.
 * Each auto-fix env var overrides its own key and leaves the other to the file.
 */

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";

vi.mock("vscode", () => ({
  workspace: {
    workspaceFolders: undefined,
  },
}));

import { getPrCICheckConfig } from "../../../src/utils/resolvers/otherResolver";

const PR_CONFIG =
  "pr:\n  auto_fix_ci: false\n  auto_fix_max_attempts: 4\n  ci_check_timeout: 900\n";

describe("getPrCICheckConfig", () => {
  let tmp: string;

  function writeConfig(yaml: string): void {
    fs.mkdirSync(path.join(tmp, ".nightgauge"), { recursive: true });
    fs.writeFileSync(path.join(tmp, ".nightgauge", "config.yaml"), yaml, "utf-8");
  }

  beforeEach(() => {
    tmp = fs.mkdtempSync(path.join(os.tmpdir(), "nightgauge-prci-"));
    vi.stubEnv("NIGHTGAUGE_PR_AUTO_FIX_CI", undefined);
    vi.stubEnv("NIGHTGAUGE_PR_AUTO_FIX_MAX_ATTEMPTS", undefined);
    vi.stubEnv("NIGHTGAUGE_PR_CI_CHECK_TIMEOUT", undefined);
  });

  afterEach(() => {
    vi.unstubAllEnvs();
    fs.rmSync(tmp, { recursive: true, force: true });
  });

  it("still reads the config file when only NIGHTGAUGE_PR_CI_CHECK_TIMEOUT is set", () => {
    vi.stubEnv("NIGHTGAUGE_PR_CI_CHECK_TIMEOUT", "120");
    writeConfig(PR_CONFIG);
    expect(getPrCICheckConfig(tmp)).toEqual({ autoFixCI: false, autoFixMaxAttempts: 4 });
  });

  it("returns the defaults when there is no config file", () => {
    expect(getPrCICheckConfig(tmp)).toEqual({ autoFixCI: true, autoFixMaxAttempts: 2 });
  });

  it("lets NIGHTGAUGE_PR_AUTO_FIX_MAX_ATTEMPTS override the config file", () => {
    vi.stubEnv("NIGHTGAUGE_PR_AUTO_FIX_MAX_ATTEMPTS", "5");
    writeConfig(PR_CONFIG);
    expect(getPrCICheckConfig(tmp)).toEqual({ autoFixCI: false, autoFixMaxAttempts: 5 });
  });

  it("lets NIGHTGAUGE_PR_AUTO_FIX_CI override the config file", () => {
    vi.stubEnv("NIGHTGAUGE_PR_AUTO_FIX_CI", "true");
    writeConfig(PR_CONFIG);
    expect(getPrCICheckConfig(tmp)).toEqual({ autoFixCI: true, autoFixMaxAttempts: 4 });
  });

  it("applies both overrides over the config file", () => {
    vi.stubEnv("NIGHTGAUGE_PR_AUTO_FIX_CI", "true");
    vi.stubEnv("NIGHTGAUGE_PR_AUTO_FIX_MAX_ATTEMPTS", "5");
    writeConfig(PR_CONFIG);
    expect(getPrCICheckConfig(tmp)).toEqual({ autoFixCI: true, autoFixMaxAttempts: 5 });
  });

  it("keeps the config file's attempt count when the override is not a number", () => {
    vi.stubEnv("NIGHTGAUGE_PR_AUTO_FIX_MAX_ATTEMPTS", "nope");
    writeConfig(PR_CONFIG);
    expect(getPrCICheckConfig(tmp)).toEqual({ autoFixCI: false, autoFixMaxAttempts: 4 });
  });

  it("applies both overrides when there is no config file", () => {
    vi.stubEnv("NIGHTGAUGE_PR_AUTO_FIX_CI", "false");
    vi.stubEnv("NIGHTGAUGE_PR_AUTO_FIX_MAX_ATTEMPTS", "5");
    expect(getPrCICheckConfig(tmp)).toEqual({ autoFixCI: false, autoFixMaxAttempts: 5 });
  });
});
