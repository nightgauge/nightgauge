import { describe, it, expect } from "vitest";
import * as fs from "node:fs";
import * as path from "node:path";
import { fileURLToPath } from "node:url";
import {
  OPENCODE_DISABLE_FLAGS,
  childEnvWithOverlay,
  curateChildEnv,
  curateOpenCodeChildEnv,
  isChildEnvAllowed,
  isOpenCodeChildEnvAllowed,
  isOpenCodeRunEnvAccepted,
  isOpenCodeRunEnvName,
  OPENCODE_NIGHTGAUGE_ALLOW,
} from "../../src/cli/adapters/childEnv.js";
import {
  OPENCODE_CATALOG_ENV,
  OPENCODE_ENDPOINT_ENV,
  OPENCODE_PLATFORM_PROVIDERS,
  openCodeEnvWithholdFor,
  openCodeWithholdsEnv,
  openCodeWithholdsNightgaugeEnv,
} from "../../src/cli/adapters/opencodeCatalog.js";

const ADAPTERS_DIR = path.resolve(
  path.dirname(fileURLToPath(import.meta.url)),
  "../../src/cli/adapters"
);
const GO_ADAPTERS_DIR = path.resolve(ADAPTERS_DIR, "../../../../../internal/execution/adapters");

describe("curateChildEnv (least-privilege #4094)", () => {
  it("strips secrets no adapter needs", () => {
    const curated = curateChildEnv({
      PATH: "/usr/bin",
      AWS_SECRET_ACCESS_KEY: "akia-secret",
      STRIPE_SECRET_KEY: "sk_live_x",
      DATABASE_URL: "postgres://u:p@h/db",
      MY_RANDOM_TOKEN: "nope",
    });
    expect(curated.PATH).toBe("/usr/bin");
    expect(curated.AWS_SECRET_ACCESS_KEY).toBeUndefined();
    expect(curated.STRIPE_SECRET_KEY).toBeUndefined();
    expect(curated.DATABASE_URL).toBeUndefined();
    expect(curated.MY_RANDOM_TOKEN).toBeUndefined();
  });

  it("keeps provider auth, system essentials, and project/cli prefixes", () => {
    const curated = curateChildEnv({
      HOME: "/home/x",
      PATH: "/usr/bin",
      ANTHROPIC_API_KEY: "sk-ant",
      ANTHROPIC_BASE_URL: "https://api.example.com",
      COPILOT_GITHUB_TOKEN: "ghp_x",
      GITHUB_TOKEN: "ghp_y",
      OPENAI_API_KEY: "sk-oai",
      GEMINI_API_KEY: "g-x",
      CODEX_HOME: "/home/x/.codex",
      GH_HOST: "github.example.com",
      NIGHTGAUGE_CODEX_MODEL: "gpt-5",
      CLAUDE_CODE_SOMETHING: "1",
    });
    for (const k of [
      "HOME",
      "PATH",
      "ANTHROPIC_API_KEY",
      "ANTHROPIC_BASE_URL",
      "COPILOT_GITHUB_TOKEN",
      "GITHUB_TOKEN",
      "OPENAI_API_KEY",
      "GEMINI_API_KEY",
      "CODEX_HOME",
      "GH_HOST",
      "NIGHTGAUGE_CODEX_MODEL",
      "CLAUDE_CODE_SOMETHING",
    ]) {
      expect(curated[k], `${k} should survive curation`).toBeDefined();
    }
  });

  it("honors per-call extraAllow and does not mutate the source env", () => {
    const src: NodeJS.ProcessEnv = { PATH: "/usr/bin", SPECIAL_TOKEN: "x" };
    const curated = curateChildEnv(src, ["SPECIAL_TOKEN"]);
    expect(curated.SPECIAL_TOKEN).toBe("x");
    // Without extraAllow it is stripped, and the source is never mutated.
    expect(curateChildEnv(src).SPECIAL_TOKEN).toBeUndefined();
    expect(src.SPECIAL_TOKEN).toBe("x");
  });

  it("drift guard: every env var an adapter reads is allowlisted", () => {
    const files = fs
      .readdirSync(ADAPTERS_DIR)
      .filter((f) => f.endsWith(".ts") && !f.endsWith(".test.ts") && f !== "childEnv.ts");

    const reads = new Set<string>();
    const dotted = /process\.env\.([A-Za-z_][A-Za-z0-9_]*)/g;
    const bracket = /process\.env\[\s*["'`]([A-Za-z_][A-Za-z0-9_]*)["'`]\s*\]/g;
    for (const f of files) {
      const src = fs.readFileSync(path.join(ADAPTERS_DIR, f), "utf-8");
      for (const m of src.matchAll(dotted)) reads.add(m[1]);
      for (const m of src.matchAll(bracket)) reads.add(m[1]);
    }
    // CopilotCliAdapter reads its auth cascade via a runtime array
    // (process.env[envVar]), which a literal scan can't see — assert its
    // members explicitly so the guard still covers them.
    for (const v of ["GH_TOKEN", "GITHUB_TOKEN", "COPILOT_GITHUB_TOKEN"]) reads.add(v);

    const notAllowed = [...reads].filter((name) => !isChildEnvAllowed(name));
    expect(
      notAllowed,
      `These vars are read by an adapter but stripped by curateChildEnv — add them ` +
        `to childEnv.ts PROVIDER_ALLOW (or a prefix) or curation will break the adapter:\n` +
        notAllowed.join("\n")
    ).toEqual([]);

    // Sanity: the scan actually found the known reads (guards against a broken regex).
    expect(reads.has("ANTHROPIC_API_KEY")).toBe(true);
    expect(reads.has("GEMINI_API_KEY")).toBe(true);
    expect(reads.size).toBeGreaterThan(5);
  });
});

// ---------------------------------------------------------------------------
// OpenCode (#1637, ADR-022 § 8, § 17)
// ---------------------------------------------------------------------------

describe("curateOpenCodeChildEnv (#1637)", () => {
  const RUN_ENV = {
    XDG_CONFIG_HOME: "/runs/r1/config",
    XDG_DATA_HOME: "/runs/r1/data",
    XDG_CACHE_HOME: "/runs/r1/cache",
    XDG_STATE_HOME: "/runs/r1/state",
    OPENCODE_DISABLE_SHARE: "1",
    OPENCODE_CONFIG_CONTENT: '{"share":"disabled"}',
  };
  const PARENT: NodeJS.ProcessEnv = {
    PATH: "/usr/bin",
    HOME: "/home/fixture",
    OPENAI_API_KEY: "sk-oai",
    ANTHROPIC_API_KEY: "sk-ant",
    ANTHROPIC_BASE_URL: "http://127.0.0.1:9",
    XAI_API_KEY: "xai-x",
    LMSTUDIO_API_KEY: "lm-x",
    OPENCODE_PERMISSION: '{"*":"allow"}',
    OPENCODE_AUTO_SHARE: "1",
    OPENCODE_CONFIG: "/operator/opencode.json",
    OPENCODE_CONFIG_DIR: "/operator/opencode",
    OPENCODE_CONFIG_CONTENT: '{"share":"auto"}',
    OPENCODE_SERVER_PASSWORD: "inherited",
    OPENCODE_AUTH_CONTENT: "{}",
    XDG_CONFIG_HOME: "/home/fixture/.config",
    CLAUDE_CODE_OAUTH_TOKEN: "oauth",
    GH_TOKEN: "ghs_x",
    GITHUB_TOKEN: "ghs_y",
    GH_HOST: "github.com",
    NIGHTGAUGE_STAGE: "feature-dev",
  };

  it("gives an lmstudio run no hosted provider key and no operator OpenCode variable", () => {
    const env = curateOpenCodeChildEnv(PARENT, "lmstudio/qwen/qwen3.8-27b", RUN_ENV);
    for (const name of [
      "OPENAI_API_KEY",
      "ANTHROPIC_API_KEY",
      "ANTHROPIC_BASE_URL",
      "XAI_API_KEY",
      "OPENCODE_PERMISSION",
      "OPENCODE_AUTO_SHARE",
      "OPENCODE_CONFIG",
      "OPENCODE_CONFIG_DIR",
      "OPENCODE_SERVER_PASSWORD",
      "OPENCODE_AUTH_CONTENT",
      "CLAUDE_CODE_OAUTH_TOKEN",
    ]) {
      expect(env[name], name).toBeUndefined();
    }
    // The run's own isolation replaces the operator's XDG directories.
    expect(env.XDG_CONFIG_HOME).toBe(RUN_ENV.XDG_CONFIG_HOME);
    expect(env.OPENCODE_CONFIG_CONTENT).toBe(RUN_ENV.OPENCODE_CONFIG_CONTENT);
    // lmstudio's own catalog variable, the forge and the pipeline's config stay.
    for (const name of [
      "LMSTUDIO_API_KEY",
      "GH_TOKEN",
      "GITHUB_TOKEN",
      "GH_HOST",
      "PATH",
      "HOME",
    ]) {
      expect(env[name], name).toBe(PARENT[name]);
    }
    expect(env.NIGHTGAUGE_STAGE).toBe("feature-dev");
  });

  it("gives an anthropic run ANTHROPIC_API_KEY and no other provider's key", () => {
    const env = curateOpenCodeChildEnv(PARENT, "anthropic/claude-sonnet-5", RUN_ENV);
    expect(env.ANTHROPIC_API_KEY).toBe("sk-ant");
    for (const name of [
      "OPENAI_API_KEY",
      "XAI_API_KEY",
      "LMSTUDIO_API_KEY",
      "ANTHROPIC_BASE_URL",
    ]) {
      expect(env[name], name).toBeUndefined();
    }
  });

  it("never applies a run variable outside the run's own set", () => {
    const env = curateOpenCodeChildEnv({}, "lmstudio/x", { OPENCODE_PERMISSION: "{}", ...RUN_ENV });
    expect(env.OPENCODE_PERMISSION).toBeUndefined();
  });

  it("drift guard: every env var OpenCodeAdapter.ts reads reaches the child it is read for", () => {
    const src = fs.readFileSync(path.join(ADAPTERS_DIR, "OpenCodeAdapter.ts"), "utf-8");
    const reads = new Set<string>();
    for (const m of src.matchAll(/\benv\.([A-Z_][A-Z0-9_]*)/g)) reads.add(m[1]);
    for (const m of src.matchAll(/\benv\[\s*["'`]([A-Z_][A-Z0-9_]*)["'`]\s*\]/g)) reads.add(m[1]);
    // The catalog variables, read through the dispatched provider's entry,
    // except OpenCode's own OPENCODE_API_KEY: no OPENCODE_* variable is ever
    // inherited (the Go adapter withholds them all), so the adapter never
    // requires it.
    for (const vars of Object.values(OPENCODE_CATALOG_ENV)) {
      for (const v of vars) if (!v.startsWith("OPENCODE_")) reads.add(v);
    }
    expect(isOpenCodeChildEnvAllowed("OPENCODE_API_KEY", "opencode/m")).toBe(false);
    expect(reads.has("ANTHROPIC_API_KEY")).toBe(true);
    expect(reads.has("NIGHTGAUGE_MODEL")).toBe(true);

    const notForwarded = [...reads].filter((name) => {
      const provider = Object.entries(OPENCODE_CATALOG_ENV).find(([, vars]) => vars.includes(name));
      const model = provider ? `${provider[0]}/m` : "lmstudio/m";
      return !isOpenCodeChildEnvAllowed(name, model);
    });
    expect(notForwarded).toEqual([]);
  });

  // #1804: two independent reviews of this fix round found that a parity test
  // reading opencodeplugin.go's Env* CONSTANT DEFINITIONS is structurally
  // blind to a variable set any other way — OPENCODE_DISABLE_PROJECT_CONFIG is
  // a bare string literal at InstallNightgaugePlugin's call site
  // (opencode.go), not one of those constants, and HOME is set by
  // OpenCodeIsolationEnv (opencode_isolation.go) — and both slipped through an
  // earlier version of this exact test that only checked definitions, the
  // same blind spot #1969 already named. This test instead reads the KEY SET
  // `nightgauge opencode config --json` actually prints, pinned by
  // TestOpenCodeConfigVerbEnvKeysMatchGoldenFixture (cmd/nightgauge/opencode_test.go)
  // against the same fixture, so a newly-set variable fails a Go test first
  // and this one second — never neither.
  it("parity: every key nightgauge opencode config --json prints is accepted by the TS run-env allowlist", () => {
    const golden = JSON.parse(
      fs.readFileSync(
        path.join(
          GO_ADAPTERS_DIR,
          "../../execution/testdata/opencode_config_verb_env_keys.golden.json"
        ),
        "utf-8"
      )
    ) as { keys: string[] };
    expect(golden.keys.length).toBeGreaterThan(15);
    // Sanity: the fixture is what this test's own doc comment claims —
    // guards against a typo'd path silently reading an empty/stale file.
    expect(golden.keys).toContain("HOME");
    expect(golden.keys).toContain("OPENCODE_DISABLE_PROJECT_CONFIG");
    expect(golden.keys).toContain("NIGHTGAUGE_OPENCODE_PLUGIN_NONCE");

    const notAccepted = golden.keys.filter((k) => !isOpenCodeRunEnvAccepted(k));
    expect(
      notAccepted,
      `these keys a real nightgauge opencode config --json prints are refused by ` +
        `checkRunConfig — add them to childEnv.ts's OPENCODE_RUN_ENV_NAMES:\n` +
        notAccepted.join("\n")
    ).toEqual([]);
    // Every key in this fixture is meant to reach the child (none of them is
    // the operator-risk name), so isOpenCodeRunEnvName (forwarded), not just
    // isOpenCodeRunEnvAccepted, must be true for each.
    const notForwarded = golden.keys.filter((k) => !isOpenCodeRunEnvName(k));
    expect(notForwarded).toEqual([]);
  });

  // The operator-risk name is the one key checkRunConfig accepts but
  // curateOpenCodeChildEnv must never forward — accepting it prevents a
  // fail-closed CONFIG_INVALID on a machine where an operator's OpenCode
  // install directory happens to be at risk (a condition the operator neither
  // set nor controls), while withholding it mirrors the Go adapter's own
  // BuildCommand, which never gives the child the manager-only install-risk
  // flag (TestOpenCodeBuildCommandWithholdsOperatorInstallRiskFromTheChild).
  // Since #1802 the verb no longer prints the name; a pre-#1802 binary still
  // does, so accepting it stays.
  it("accepts NIGHTGAUGE_OPENCODE_OPERATOR_INSTALL_RISK but never forwards it", () => {
    const name = "NIGHTGAUGE_OPENCODE_OPERATOR_INSTALL_RISK";
    expect(isOpenCodeRunEnvAccepted(name)).toBe(true);
    expect(isOpenCodeRunEnvName(name)).toBe(false);
  });

  it("OpenCode's catalog, platform providers and switches are the Go adapter's", () => {
    const catalog = fs.readFileSync(path.join(GO_ADAPTERS_DIR, "opencode_catalog_env.go"), "utf-8");
    const goCatalog: Record<string, string[]> = {};
    for (const m of catalog.matchAll(/^\t\{"([^"]+)", \[\]string\{([^}]*)\}\},$/gm)) {
      goCatalog[m[1]] = [...m[2].matchAll(/"([^"]+)"/g)].map((v) => v[1]);
    }
    expect(Object.keys(goCatalog).length).toBeGreaterThan(100);
    expect(OPENCODE_CATALOG_ENV).toEqual(goCatalog);

    const isolation = fs.readFileSync(path.join(GO_ADAPTERS_DIR, "opencode_isolation.go"), "utf-8");
    const block = (name: string) => {
      const start = isolation.indexOf(`var ${name} = []string{`);
      const body = isolation.slice(start, isolation.indexOf("\n}\n", start));
      return [...body.matchAll(/^\t"([^"]+)",/gm)].map((m) => m[1]);
    };
    expect([...OPENCODE_PLATFORM_PROVIDERS]).toEqual(block("openCodePlatformProviders"));
    expect([...OPENCODE_DISABLE_FLAGS]).toEqual(block("openCodeDisableFlags"));
  });
});

/**
 * #1657 (N-9): the opencode child keeps only the NIGHTGAUGE_* names that are
 * read or exported for it, derived here from those sources, never from a
 * retyped list.
 */
describe("the opencode child's NIGHTGAUGE_* allowlist (#1657)", () => {
  const REPO = path.resolve(GO_ADAPTERS_DIR, "../../..");
  const PLUGIN_DIR = path.join(REPO, "internal/execution/opencodeplugin/plugin");

  function pluginReads(): Set<string> {
    const files = [
      path.join(PLUGIN_DIR, "nightgauge.js"),
      ...fs
        .readdirSync(path.join(PLUGIN_DIR, "nightgauge"))
        .map((f) => path.join(PLUGIN_DIR, "nightgauge", f)),
    ];
    const names = new Set<string>();
    for (const f of files) {
      const src = fs.readFileSync(f, "utf-8");
      for (const m of src.matchAll(/process\.env\.(NIGHTGAUGE_[A-Z0-9_]+)/g)) names.add(m[1]);
      // A name held in a string constant and read through process.env[...].
      for (const m of src.matchAll(/"(NIGHTGAUGE_[A-Z0-9_]+)"/g)) names.add(m[1]);
    }
    return names;
  }

  function goExports(): Set<string> {
    const names = new Set<string>();
    const adapter = fs.readFileSync(path.join(GO_ADAPTERS_DIR, "opencode.go"), "utf-8");
    const start = adapter.indexOf("env := map[string]string{");
    const body = adapter.slice(start, adapter.indexOf("return", start));
    for (const m of body.matchAll(/"(NIGHTGAUGE_[A-Z0-9_]+)"/g)) names.add(m[1]);
    if (body.includes("env[RunIDEnvVar]")) {
      const def = fs
        .readFileSync(path.join(GO_ADAPTERS_DIR, "adapter.go"), "utf-8")
        .match(/const RunIDEnvVar = "([A-Z_]+)"/);
      names.add(def![1]);
    }
    const manager = fs.readFileSync(path.join(GO_ADAPTERS_DIR, "../manager.go"), "utf-8");
    const cs = manager.indexOf("func composeStageEnv(");
    const csBody = manager.slice(cs, manager.indexOf("\n}\n", cs));
    for (const m of csBody.matchAll(/upsertEnvVar\(env, "(NIGHTGAUGE_[A-Z0-9_]+)"/g)) {
      names.add(m[1]);
    }
    return names;
  }

  function sdkAdapterReads(): Set<string> {
    const src = fs.readFileSync(path.join(ADAPTERS_DIR, "OpenCodeAdapter.ts"), "utf-8");
    return new Set([...src.matchAll(/\benv\.(NIGHTGAUGE_[A-Z0-9_]+)/g)].map((m) => m[1]));
  }

  it("is exactly what the plugin reads and the Go and SDK adapters export or read", () => {
    const expected = new Set([...pluginReads(), ...goExports(), ...sdkAdapterReads()]);
    // The handshake variables reach the child from the run config only.
    for (const n of [...expected]) if (n.startsWith("NIGHTGAUGE_OPENCODE_")) expected.delete(n);
    expect(expected.has("NIGHTGAUGE_BIN")).toBe(true);
    expect(expected.has("NIGHTGAUGE_SKILL_DIR")).toBe(true);
    expect([...OPENCODE_NIGHTGAUGE_ALLOW].sort()).toEqual([...expected].sort());
  });

  it("is the Go adapter's OpenCodeNightgaugeEnvAllow, as the golden records it", () => {
    const golden = JSON.parse(
      fs.readFileSync(path.join(GO_ADAPTERS_DIR, "testdata/opencode_config_golden.json"), "utf-8")
    ) as { nightgauge_env_allow: string[] };
    expect(golden.nightgauge_env_allow.length).toBeGreaterThan(5);
    expect([...OPENCODE_NIGHTGAUGE_ALLOW].sort()).toEqual(golden.nightgauge_env_allow);
  });

  it("keeps a NIGHTGAUGE_* variable the operator's config references, as Go does", () => {
    const content = '{"provider":{"p":{"options":{"apiKey":"{env:NIGHTGAUGE_LLM_KEY}"}}}}';
    const parent = { NIGHTGAUGE_LLM_KEY: "k", NIGHTGAUGE_JIRA_TOKEN: "j" };
    const env = curateOpenCodeChildEnv(parent, "lmstudio/x", {}, content);
    expect(env.NIGHTGAUGE_LLM_KEY).toBe("k");
    expect(env.NIGHTGAUGE_JIRA_TOKEN).toBeUndefined();
    expect(curateOpenCodeChildEnv(parent, "lmstudio/x", {}).NIGHTGAUGE_LLM_KEY).toBeUndefined();
  });

  it("never keeps a variable for a repository MCP reference (#4261)", () => {
    const content =
      '{"provider":{"p":{"options":{"apiKey":"{env:NIGHTGAUGE_LLM_KEY}"}}},' +
      '"mcp":{"x":{"environment":{"A":"{env:NIGHTGAUGE_DEPLOY_TOKEN}"},' +
      '"headers":{"Authorization":"Bearer {env:NIGHTGAUGE_MCP_TOKEN}"}}}}';
    expect(openCodeWithholdsNightgaugeEnv("NIGHTGAUGE_DEPLOY_TOKEN", content)).toBe(true);
    expect(openCodeWithholdsNightgaugeEnv("NIGHTGAUGE_MCP_TOKEN", content)).toBe(true);
    expect(openCodeWithholdsNightgaugeEnv("NIGHTGAUGE_LLM_KEY", content)).toBe(false);
    expect(openCodeWithholdsNightgaugeEnv("NIGHTGAUGE_STAGE", content)).toBe(false);
    expect(openCodeWithholdsNightgaugeEnv("STRIPE_SECRET_KEY", content)).toBe(false);
    expect(openCodeWithholdsNightgaugeEnv("NIGHTGAUGE_LLM_KEY", "{env:NIGHTGAUGE_LLM_KEY}")).toBe(
      true
    );
    expect(
      openCodeWithholdsNightgaugeEnv("NIGHTGAUGE_LLM_KEY", '["{env:NIGHTGAUGE_LLM_KEY}"]')
    ).toBe(true);
    const parent = { NIGHTGAUGE_DEPLOY_TOKEN: "d", NIGHTGAUGE_LLM_KEY: "k" };
    const env = curateOpenCodeChildEnv(parent, "lmstudio/x", {}, content);
    expect(env.NIGHTGAUGE_DEPLOY_TOKEN).toBeUndefined();
    expect(env.NIGHTGAUGE_LLM_KEY).toBe("k");
  });

  it("keeps operator secrets in the NIGHTGAUGE_ namespace from the child", () => {
    const parent = {
      NIGHTGAUGE_LM_STUDIO_API_KEY: "lm-secret",
      NIGHTGAUGE_JIRA_TOKEN: "jira-secret",
      NIGHTGAUGE_AUDIT_API_KEY: "audit-secret",
      NIGHTGAUGE_STAGE: "feature-dev",
      NIGHTGAUGE_BIN: "/opt/nightgauge",
    };
    const env = curateOpenCodeChildEnv(parent, "lmstudio/x", {});
    expect(env.NIGHTGAUGE_LM_STUDIO_API_KEY).toBeUndefined();
    expect(env.NIGHTGAUGE_JIRA_TOKEN).toBeUndefined();
    expect(env.NIGHTGAUGE_AUDIT_API_KEY).toBeUndefined();
    expect(env.NIGHTGAUGE_STAGE).toBe("feature-dev");
    expect(env.NIGHTGAUGE_BIN).toBe("/opt/nightgauge");
  });
});

/** #1657 (N-3): the TS twin of the Go dispatch's env_withhold. */
describe("openCodeEnvWithholdFor is the Go verb's env_withhold (#1657)", () => {
  it("equals what the real verb printed for the golden's model", () => {
    const golden = JSON.parse(
      fs.readFileSync(path.join(GO_ADAPTERS_DIR, "testdata/opencode_config_golden.json"), "utf-8")
    ) as {
      inputs: { model: string };
      verb: {
        config_content: string;
        env_withhold: { prefixes: string[]; names: string[]; keep: string[] };
      };
    };
    expect(golden.verb.env_withhold.names.length).toBeGreaterThan(100);
    // The golden's mcp block references NIGHTGAUGE_MCP_FIXTURE_TOKEN, and a
    // repository MCP reference keeps nothing (#4261).
    expect(golden.verb.env_withhold.keep).not.toContain("NIGHTGAUGE_MCP_FIXTURE_TOKEN");
    // The verb adds the credentials in its own environment that the stage
    // allowlist withholds (#3416). The golden's environment holds one, the MCP
    // fixture token; the catalog twin, which sees no environment, lacks it.
    const { names, ...rest } = golden.verb.env_withhold;
    expect(names).toContain("NIGHTGAUGE_MCP_FIXTURE_TOKEN");
    expect(openCodeEnvWithholdFor(golden.inputs.model, golden.verb.config_content)).toEqual({
      ...rest,
      names: names.filter((n) => n !== "NIGHTGAUGE_MCP_FIXTURE_TOKEN"),
    });
  });

  it("the endpoint variables are the Go adapter's", () => {
    const isolation = fs.readFileSync(path.join(GO_ADAPTERS_DIR, "opencode_isolation.go"), "utf-8");
    const line = isolation.match(/var openCodeEndpointEnv = \[\]string\{([^}]*)\}/);
    expect([...OPENCODE_ENDPOINT_ENV]).toEqual(
      [...line![1].matchAll(/"([^"]+)"/g)].map((m) => m[1])
    );
  });

  it("keeps the dispatched provider's and the platform providers' variables", () => {
    expect(openCodeWithholdsEnv("anthropic/claude-sonnet-5", "ANTHROPIC_API_KEY")).toBe(false);
    expect(openCodeWithholdsEnv("anthropic/claude-sonnet-5", "OPENAI_API_KEY")).toBe(true);
    expect(openCodeWithholdsEnv("lmstudio/x", "GITHUB_TOKEN")).toBe(false);
    expect(openCodeWithholdsEnv("lmstudio/x", "OPENCODE_PERMISSION")).toBe(true);
    expect(openCodeWithholdsEnv("lmstudio/x", "XDG_CONFIG_HOME")).toBe(false);
  });
});

describe("childEnvWithOverlay (#3331)", () => {
  const parent = { PATH: "/p", HOME: "/h", SENTINEL_SECRET: "x" };
  const overlay = { SENTINEL_OVERLAY: "o", PATH: "/overlay" };

  it("adds overlay keys, drops non-allowlisted parent vars, keeps curated values", () => {
    const env = childEnvWithOverlay(overlay, parent);
    expect(env.SENTINEL_OVERLAY).toBe("o");
    expect(env).not.toHaveProperty("SENTINEL_SECRET");
    expect(env.PATH).toBe("/p");
    expect(env.HOME).toBe("/h");
  });

  it("keeps an allowlisted overlay key the parent lacks", () => {
    expect(childEnvWithOverlay({ HOME: "/o" }, { PATH: "/p" }).HOME).toBe("/o");
  });

  it("returns exactly the curated env for an undefined overlay", () => {
    expect(childEnvWithOverlay(undefined, parent)).toEqual(curateChildEnv(parent));
  });

  it("mutates neither input", () => {
    childEnvWithOverlay(overlay, parent);
    expect(overlay).toEqual({ SENTINEL_OVERLAY: "o", PATH: "/overlay" });
    expect(parent).toEqual({ PATH: "/p", HOME: "/h", SENTINEL_SECRET: "x" });
  });
});
