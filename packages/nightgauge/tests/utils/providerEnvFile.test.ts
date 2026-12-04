import { describe, it, expect, afterEach, beforeAll, afterAll } from "vitest";
import * as fs from "fs";
import * as os from "os";
import * as path from "path";
import { consumeProviderEnvFile } from "../../src/utils/providerEnvFile";

const KEY = "sk-ant-api03-test-secret-3856";

const written: string[] = [];
let seq = 0;

// consumeProviderEnvFile accepts only files directly in os.tmpdir(), so point
// the temp directory at a private mkdtemp directory for the suite instead of
// writing predictable names into the shared one.
const TMP_VARS = ["TMPDIR", "TMP", "TEMP"] as const;
const savedTmp: Partial<Record<(typeof TMP_VARS)[number], string>> = {};
let tmpRoot = "";

beforeAll(() => {
  tmpRoot = fs.mkdtempSync(path.join(os.tmpdir(), "ng-provider-env-test-"));
  for (const v of TMP_VARS) {
    savedTmp[v] = process.env[v];
    process.env[v] = tmpRoot;
  }
});

afterAll(() => {
  for (const v of TMP_VARS) {
    if (savedTmp[v] === undefined) delete process.env[v];
    else process.env[v] = savedTmp[v];
  }
  fs.rmSync(tmpRoot, { recursive: true, force: true });
});

afterEach(() => {
  for (const f of written.splice(0)) fs.rmSync(f, { force: true });
});

function writeEnvFile(content: unknown): string {
  const file = path.join(tmpRoot, `nightgauge-provider-env-${process.pid}${seq++}.json`);
  written.push(file);
  fs.writeFileSync(file, typeof content === "string" ? content : JSON.stringify(content), {
    mode: 0o600,
  });
  return file;
}

describe("consumeProviderEnvFile (#3856)", () => {
  it.each(["claude", "claude-sdk"])("applies the key for %s and deletes the file", (adapter) => {
    const file = writeEnvFile({ ANTHROPIC_API_KEY: KEY });
    expect(consumeProviderEnvFile(file, adapter)).toEqual({ ANTHROPIC_API_KEY: KEY });
    expect(fs.existsSync(file)).toBe(false);
  });

  it.each(["codex", "gemini", "opencode", "copilot"])(
    "withholds the key from %s and still deletes the file",
    (adapter) => {
      const file = writeEnvFile({ ANTHROPIC_API_KEY: KEY });
      expect(consumeProviderEnvFile(file, adapter)).toEqual({});
      expect(fs.existsSync(file)).toBe(false);
    }
  );

  it("refuses a file naming a variable a grant cannot carry", () => {
    const file = writeEnvFile({ ANTHROPIC_API_KEY: KEY, PATH: "/evil" });
    expect(consumeProviderEnvFile(file, "claude")).toEqual({});
    expect(fs.existsSync(file)).toBe(false);
  });

  it("returns nothing for a malformed or missing file", () => {
    const file = writeEnvFile("not json");
    expect(consumeProviderEnvFile(file, "claude")).toEqual({});
    expect(fs.existsSync(file)).toBe(false);
    expect(consumeProviderEnvFile(file, "claude")).toEqual({});
  });

  it.each([null, [], 7, { ANTHROPIC_API_KEY: 1 }, { ANTHROPIC_API_KEY: "" }])(
    "refuses the payload %j and still deletes the file",
    (payload) => {
      const file = writeEnvFile(payload);
      expect(consumeProviderEnvFile(file, "claude")).toEqual({});
      expect(fs.existsSync(file)).toBe(false);
    }
  );

  it("refuses, and never deletes, a path Go's writer could not have made", () => {
    const dir = fs.mkdtempSync(path.join(tmpRoot, "ng-provider-env-other-"));
    const elsewhere = path.join(dir, "nightgauge-provider-env-1.json");
    const misnamed = path.join(tmpRoot, `not-a-provider-env-${process.pid}.json`);
    written.push(misnamed);
    for (const f of [elsewhere, misnamed]) {
      fs.writeFileSync(f, JSON.stringify({ ANTHROPIC_API_KEY: KEY }));
      expect(consumeProviderEnvFile(f, "claude")).toEqual({});
      expect(fs.existsSync(f)).toBe(true);
    }
    expect(consumeProviderEnvFile("relative/nightgauge-provider-env-1.json", "claude")).toEqual({});
    fs.rmSync(dir, { recursive: true, force: true });
  });
});
