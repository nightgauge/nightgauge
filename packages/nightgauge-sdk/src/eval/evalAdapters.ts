/**
 * Adapter-parameterized spawn profiles for the live cell executor (Issue #107).
 *
 * `LiveCellExecutor` historically spoke only the Claude CLI's flag shape
 * (`--print --output-format json --model <id> --dangerously-skip-permissions`)
 * and parsed only Claude's single-JSON-object result — so no non-Claude adapter
 * could run a live eval cell (the pre-registered executor limitation in
 * docs/spikes/77-...). A profile captures the three things that genuinely differ
 * per adapter, behind one interface, so the executor stays provider-neutral and
 * adding an adapter is one data entry, not an executor change:
 *
 *   1. the CLI command + flag shape for a headless, permissionless run;
 *   2. how the effort and reasoning axes reach the CLI (#571) — REAL knobs
 *      only, the same ones the production pipeline emits. Claude: `--effort`
 *      (the flag skillRunner pushes, verified on CLI 2.1.233) plus the
 *      thinking env parameters (`CLAUDE_CODE_DISABLE_THINKING`,
 *      `MAX_THINKING_TOKENS`). Codex: `-c model_reasoning_effort=<effort>`
 *      (the CodexAdapter translation). An axis value an adapter has no knob
 *      for throws {@link UnsupportedCellError} — the cell fails as
 *      unsupported instead of running mislabeled;
 *   3. how the CLI's stdout is normalized to {usage, durationMs, isError}.
 *
 * Four adapters spawn a headless local CLI this way — `claude` (anthropic),
 * `codex` (openai), `gemini` (google) and `copilot` (copilot, #2). Gemini and
 * Copilot have a model flag but no effort or thinking knob, so any effort cell
 * on them fails as unsupported; their profiles still serve command
 * resolution, output parsing and the adapter × stage matrix's control facts.
 * `lm-studio` resolves to a profile too (#1622, ADR-022's `opencode` + local-model case), but it is an HTTP
 * adapter, not a spawned CLI — its spawn/parse methods throw until the live
 * spawn leg is wired (#1658). The **measurement** half of #107 (rerun the
 * preamble A/B on codex) is a separate follow-up that consumes this spawn.
 * Adding another adapter is a new profile entry here, not an executor edit.
 *
 * @see docs/spikes/77-measure-the-behavioral-preamble-hypothesis-on-the-eval-axis.md
 * @see packages/nightgauge-sdk/src/cli/adapterQuery.ts — summarizeCodexJsonOutput (reused)
 */

import {
  EFFORT_LEVELS,
  type EffortLevel,
  type Provider,
  type ReasoningLevel,
  type TokenUsage,
} from "./modelEvalSchemas.js";
import { CLAUDE_OWN_TOOLS_ENV, withClaudeOwnTools } from "../cli/adapters/claudeOwnTools.js";
import { providerFor } from "./modelRegistry.js";
import {
  summarizeCodexJsonOutput,
  summarizeCopilotOutput,
  summarizeGeminiStreamJsonOutput,
} from "../cli/adapterQuery.js";

/** Token usage reported by the Claude CLI `result` object. */
export interface ClaudeJsonUsage {
  input_tokens?: number;
  output_tokens?: number;
  cache_read_input_tokens?: number;
  cache_creation_input_tokens?: number;
}

/** The single JSON object emitted by `claude --print --output-format json`. */
export interface ClaudeJsonResult {
  type?: string;
  subtype?: string;
  is_error?: boolean;
  duration_ms?: number;
  result?: string;
  total_cost_usd?: number;
  usage?: ClaudeJsonUsage;
}

/**
 * Normalized telemetry from one spawned adapter invocation — the common shape
 * every profile's {@link EvalAdapterProfile.parseResult} produces from its own
 * CLI dialect, so the executor never branches on adapter.
 *
 * `durationMs` is the CLI-reported wall time when the adapter emits one (Claude
 * does; Codex's JSONL does not, so it reports 0 and the executor falls back to
 * its own measured elapsed time). `isError` is the adapter's own failure signal,
 * used only for the no-deterministic-checks fallback verdict.
 */
export interface SpawnTelemetry {
  usage: TokenUsage;
  durationMs: number;
  isError: boolean;
}

/**
 * Everything one adapter invocation needs beyond the prompt: the argv and the
 * spawn-env OVERLAY (merged over `process.env`). Env is how the Claude CLI
 * takes its thinking parameters, so it is a first-class part of the plan —
 * not an executor-side afterthought.
 *
 * A key mapped to `undefined` is OWNED-AND-CLEARED: the spawner must REMOVE
 * it from the child environment, not inherit the ambient value. This is what
 * keeps cells honest against operator environments — the pipeline documents
 * `export CLAUDE_CODE_DISABLE_THINKING=1` as a workaround (skillRunner,
 * claude.go), and an ambient disable var leaking into a `reasoning: "high"`
 * cell would silently negate the axis while the record still says the level
 * was applied.
 */
export interface EvalSpawnPlan {
  args: string[];
  env: Record<string, string | undefined>;
}

/**
 * A cell axis value the adapter has no real knob for (#571). The executor
 * lets this propagate, so the runner records the cell as an error with this
 * message — the cell FAILS AS UNSUPPORTED instead of running with a label
 * the spawn never honored.
 */
export class UnsupportedCellError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "UnsupportedCellError";
  }
}

/**
 * Per-adapter spawn profile: the sole place adapter-specific CLI shape,
 * effort/reasoning wiring, and output parsing live. The executor holds one of
 * these and is otherwise adapter-agnostic.
 */
export interface EvalAdapterProfile {
  /** Canonical adapter key for logs/errors, e.g. `claude` or `codex`. */
  readonly adapter: string;
  /** Registry provider this profile serves (drives model resolution + pricing). */
  readonly provider: Provider;
  /**
   * Whether this adapter has a thinking/reasoning knob SEPARATE from its
   * effort knob (#571). Claude does (`--effort` + the thinking env params);
   * Codex does not (`model_reasoning_effort` is its only budget knob, and the
   * effort axis drives it). The runner's registry interlock reads this to
   * exclude `reasoning !== "none"` cells for knobless adapters BEFORE any
   * workspace is acquired; {@link buildSpawnPlan} still throws as
   * defense-in-depth for callers that bypass the interlock.
   */
  readonly hasSeparateThinkingKnob: boolean;
  /** CLI command invoked when neither an override nor the env var is set. */
  readonly defaultCommand: string;
  /** Env var overriding the CLI command (e.g. `NIGHTGAUGE_CODEX_CLI_COMMAND`). */
  readonly commandEnvVar: string;

  /**
   * Resolve the CLI command: explicit `override` wins (the executor's `command`
   * option), then the profile's env var, then the built-in default.
   */
  resolveCommand(override?: string): string;

  /**
   * CLI args + spawn-env overlay for a headless, permissionless run of `model`
   * at the cell's `effort` and `reasoning` (#571). Both axes are expressed
   * through the adapter's REAL knobs — never prompt keywords. Throws
   * {@link UnsupportedCellError} when the adapter has no knob for a value; it
   * never silently drops an axis, because a dropped axis is a mislabeled
   * measurement. Per-model level validity (`supported_efforts`, the
   * thinking-disable interlock) is the runner's registry interlock, upstream
   * of this call.
   */
  buildSpawnPlan(model: string, effort: EffortLevel, reasoning: ReasoningLevel): EvalSpawnPlan;

  /** Normalize the CLI's stdout to {@link SpawnTelemetry}, or `null` if unparseable. */
  parseResult(stdout: string): SpawnTelemetry | null;
}

// ---------------------------------------------------------------------------
// Claude (anthropic) profile — the original hardcoded behavior, extracted.
// ---------------------------------------------------------------------------

/**
 * Extract the Claude CLI result object. `--output-format json` emits exactly one
 * JSON object, but we scan from the last line as a defence against any leading
 * diagnostics on stdout.
 */
export function parseClaudeResult(stdout: string): ClaudeJsonResult | null {
  const trimmed = stdout.trim();
  if (!trimmed) return null;
  const candidates = [trimmed, ...trimmed.split(/\r?\n/).reverse()];
  for (const candidate of candidates) {
    const s = candidate.trim();
    if (!s.startsWith("{")) continue;
    try {
      const obj = JSON.parse(s) as unknown;
      if (obj && typeof obj === "object") return obj as ClaudeJsonResult;
    } catch {
      // Try the next candidate.
    }
  }
  return null;
}

/**
 * The Claude Code escape hatch that turns extended thinking OFF — the same env
 * var the pipeline documents as the operator workaround (skillRunner,
 * internal/execution/adapters/claude.go, internal/preflight/thinking_effort.go).
 * `reasoning: "none"` is expressed through it, and the registry's
 * thinking-disable interlock (ThinkingDisableConflict) guards the combinations
 * a model rejects.
 */
export const CLAUDE_DISABLE_THINKING_ENV = "CLAUDE_CODE_DISABLE_THINKING";

/**
 * The Claude Code thinking-budget parameter (a real CLI env knob, present in
 * the installed CLI). Replaces the old prompt-keyword ladder ("Think" /
 * "Think hard" / "Ultrathink") with the budgets those keywords historically
 * bought, so the reasoning axis is applied for real instead of hinted at.
 */
export const CLAUDE_MAX_THINKING_TOKENS_ENV = "MAX_THINKING_TOKENS";

/**
 * Thinking-token budgets per reasoning level for {@link CLAUDE_MAX_THINKING_TOKENS_ENV}.
 * The values are the documented budgets of the keyword ladder this replaces:
 * think ≈ 4k, think hard ≈ 10k, ultrathink ≈ 32k.
 */
export const CLAUDE_THINKING_BUDGETS: Record<Exclude<ReasoningLevel, "none">, number> = {
  low: 4_000,
  medium: 10_000,
  high: 31_999,
};

export const claudeEvalProfile: EvalAdapterProfile = {
  adapter: "claude",
  provider: "anthropic",
  hasSeparateThinkingKnob: true,
  defaultCommand: "claude",
  commandEnvVar: "NIGHTGAUGE_CLAUDE_CLI_COMMAND",

  resolveCommand(override) {
    return override ?? process.env[this.commandEnvVar] ?? this.defaultCommand;
  },

  buildSpawnPlan(model, effort, reasoning) {
    // Effort rides the CLI's own `--effort` flag — the exact knob the
    // production pipeline emits (skillRunner `args.push("--effort", ...)`),
    // verified on the installed CLI (2.1.233: low, medium, high, xhigh, max).
    // Every EFFORT_LEVELS value is on the flag, so there is no unsupported
    // effort VALUE for this adapter; per-model level membership is the
    // runner's registry interlock.
    const args = [
      "--print",
      "--output-format",
      "json",
      "--model",
      model,
      // The workspace is a disposable, isolated dir — allow edits/bash without prompts.
      "--dangerously-skip-permissions",
      "--effort",
      effort,
    ];
    // Reasoning rides the CLI's real thinking parameters (#571), not prompt
    // keywords: `none` disables thinking via the pipeline's documented escape
    // hatch; the levels set an explicit thinking budget. BOTH keys are pinned
    // in EVERY plan — the one not in use is owned-and-cleared (`undefined` →
    // removed from the child env). The pipeline blesses an ambient
    // `export CLAUDE_CODE_DISABLE_THINKING=1` operator workaround
    // (skillRunner), and without the pin it leaks into every eval spawn and
    // silently disables thinking on cells labeled reasoning low/medium/high —
    // the exact mislabeled-axis failure class v3 records exist to prevent.
    // Symmetrically, an ambient MAX_THINKING_TOKENS must not shadow a
    // `none` cell's disabled thinking.
    const env: EvalSpawnPlan["env"] =
      reasoning === "none"
        ? {
            [CLAUDE_DISABLE_THINKING_ENV]: "1",
            [CLAUDE_MAX_THINKING_TOKENS_ENV]: undefined,
          }
        : {
            [CLAUDE_DISABLE_THINKING_ENV]: undefined,
            [CLAUDE_MAX_THINKING_TOKENS_ENV]: String(CLAUDE_THINKING_BUDGETS[reasoning]),
          };
    // A cell is measured with a stage's tools, never with this machine's extras.
    return { args: withClaudeOwnTools(args), env: { ...env, ...CLAUDE_OWN_TOOLS_ENV } };
  },

  parseResult(stdout) {
    const parsed = parseClaudeResult(stdout);
    if (!parsed) return null;
    return {
      usage: {
        input: parsed.usage?.input_tokens ?? 0,
        output: parsed.usage?.output_tokens ?? 0,
        cache_read: parsed.usage?.cache_read_input_tokens ?? 0,
        cache_creation: parsed.usage?.cache_creation_input_tokens ?? 0,
      },
      durationMs: parsed.duration_ms ?? 0,
      isError: parsed.is_error === true,
    };
  },
};

// ---------------------------------------------------------------------------
// Codex (openai) profile — the non-Claude leg unblocked by #107.
// ---------------------------------------------------------------------------

/**
 * Effort values the Codex CLI's `model_reasoning_effort` config accepts —
 * mirrors the production CodexAdapter's `CODEX_REASONING_EFFORTS` translation
 * table. Every {@link EFFORT_LEVELS} value is currently in it; the guard exists
 * so a future ladder extension fails as unsupported instead of shipping an
 * unknown value to the CLI.
 */
const CODEX_EFFORT_VALUES: ReadonlySet<string> = new Set(["none", ...EFFORT_LEVELS]);

export const codexEvalProfile: EvalAdapterProfile = {
  adapter: "codex",
  provider: "openai",
  hasSeparateThinkingKnob: false,
  defaultCommand: "codex",
  commandEnvVar: "NIGHTGAUGE_CODEX_CLI_COMMAND",

  resolveCommand(override) {
    return override ?? process.env[this.commandEnvVar] ?? this.defaultCommand;
  },

  buildSpawnPlan(model, effort, reasoning) {
    // Codex has exactly ONE budget knob — `model_reasoning_effort` — and the
    // production pipeline drives it from the EFFORT axis (CodexAdapter's
    // NIGHTGAUGE_CODEX_REASONING_EFFORT translation). There is no separate
    // thinking parameter, so a cell requesting an independent reasoning
    // budget cannot be honored: running it anyway would label one knob with
    // two axes. `none` means "no separate thinking request" and is the only
    // reasoning value a codex cell supports.
    if (reasoning !== "none") {
      throw new UnsupportedCellError(
        `codex has no thinking knob separate from 'model_reasoning_effort', which the ` +
          `effort axis drives — reasoning '${reasoning}' cannot be applied for model ` +
          `'${model}'. Use reasoning 'none' for codex cells and vary the effort axis instead.`
      );
    }
    if (!CODEX_EFFORT_VALUES.has(effort)) {
      throw new UnsupportedCellError(
        `codex 'model_reasoning_effort' has no '${effort}' value ` +
          `(accepted: ${[...CODEX_EFFORT_VALUES].join(", ")}) — refusing to run mislabeled.`
      );
    }
    return {
      args: [
        // `--dangerously-bypass-approvals-and-sandbox` disables BOTH the filesystem
        // sandbox and approval prompts — the documented mode for ephemeral, fully
        // isolated environments (the eval worktree is exactly that). `--json` emits
        // the JSONL event stream we parse below. Mirrors the pipeline's CodexAdapter.
        "exec",
        "--dangerously-bypass-approvals-and-sandbox",
        "--json",
        "--model",
        model,
        "-c",
        `model_reasoning_effort=${effort}`,
      ],
      env: {},
    };
  },

  parseResult(stdout) {
    // Empty stdout means Codex produced nothing to parse — mirror Claude's
    // "unparseable" signal so the executor throws rather than record a phantom
    // zero-token run. Non-empty output is summarized by the single-source-of-truth
    // Codex JSONL parser (shared with the pipeline); an early exit with no
    // `turn.completed` usage payload yields zero tokens (honest — Codex reported none).
    if (!stdout.trim()) return null;
    const summary = summarizeCodexJsonOutput(stdout);
    return {
      usage: {
        input: summary.usage?.input_tokens ?? 0,
        output: summary.usage?.output_tokens ?? 0,
        cache_read: summary.usage?.cache_read_input_tokens ?? 0,
        cache_creation: summary.usage?.cache_creation_input_tokens ?? 0,
      },
      // Codex's JSONL carries no wall-clock duration; the executor substitutes its
      // own measured elapsed time when a profile reports 0.
      durationMs: 0,
      isError: summary.hasExplicitFailure,
    };
  },
};

// ---------------------------------------------------------------------------
// Gemini (google) and Copilot (copilot) profiles — model flag only (#2).
// ---------------------------------------------------------------------------

/**
 * Throw for the effort/reasoning axes on a CLI with neither knob. The eval
 * schema has no "no effort" value, so every cell carries one; running it would
 * record an effort the spawn never applied (#571).
 */
function refuseEffortAxes(adapter: string, model: string, effort: EffortLevel): never {
  throw new UnsupportedCellError(
    `${adapter} CLI has no effort or thinking knob — effort '${effort}' cannot be applied for ` +
      `model '${model}'. Only the model axis is controllable on ${adapter}.`
  );
}

/**
 * Gemini CLI: `gemini --output-format stream-json --model <id>`, prompt on
 * stdin, mirroring internal/execution/adapters/gemini.go (which passes the
 * prompt positionally; the CLI reads stdin when it is not a TTY).
 */
export const geminiEvalProfile: EvalAdapterProfile = {
  adapter: "gemini",
  provider: "google",
  hasSeparateThinkingKnob: false,
  defaultCommand: "gemini",
  commandEnvVar: "NIGHTGAUGE_GEMINI_CLI_COMMAND",

  resolveCommand(override) {
    return override ?? process.env[this.commandEnvVar] ?? this.defaultCommand;
  },

  buildSpawnPlan(model, effort, _reasoning) {
    return refuseEffortAxes("gemini", model, effort);
  },

  parseResult(stdout) {
    if (!stdout.trim()) return null;
    const summary = summarizeGeminiStreamJsonOutput(stdout);
    return {
      usage: {
        input: summary.usage?.input_tokens ?? 0,
        output: summary.usage?.output_tokens ?? 0,
        cache_read: summary.usage?.cache_read_input_tokens ?? 0,
        cache_creation: summary.usage?.cache_creation_input_tokens ?? 0,
      },
      durationMs: 0,
      isError: summary.hasExplicitFailure,
    };
  },
};

/**
 * Copilot CLI: `copilot --allow-all-tools --model <id>`, prompt on stdin,
 * mirroring internal/execution/adapters/copilot.go. The CLI reports premium
 * requests, never tokens, so parsed usage is always zero tokens.
 */
export const copilotEvalProfile: EvalAdapterProfile = {
  adapter: "copilot",
  provider: "copilot",
  hasSeparateThinkingKnob: false,
  defaultCommand: "copilot",
  commandEnvVar: "NIGHTGAUGE_COPILOT_CLI_COMMAND",

  resolveCommand(override) {
    return override ?? process.env[this.commandEnvVar] ?? this.defaultCommand;
  },

  buildSpawnPlan(model, effort, _reasoning) {
    return refuseEffortAxes("copilot", model, effort);
  },

  parseResult(stdout) {
    if (!stdout.trim()) return null;
    const summary = summarizeCopilotOutput(stdout);
    return {
      usage: { input: 0, output: 0, cache_read: 0, cache_creation: 0 },
      durationMs: 0,
      isError: summary.hasExplicitFailure,
    };
  },
};

// ---------------------------------------------------------------------------
// LM Studio (lm-studio) profile — resolution-only; the live spawn leg is #1658.
// ---------------------------------------------------------------------------

/**
 * LM Studio has no local CLI process this executor spawns like Claude/Codex —
 * it is an OpenAI-compatible HTTP server (the generic OpenAI-compatible backend (`OpenAiCompatibleAdapter`, #2128), fetch/SSE
 * over `/chat/completions`), so there is no argv/stdout dialect to build or
 * parse here. This profile exists so `resolveEvalAdapterProfileForAdapter`
 * (#1622) can resolve `opencode` + a local model to a real, provider-correct
 * profile object rather than throwing `other`/unwired — the exact case
 * ADR-022 calls out. Wiring the executor to actually run an lm-studio cell
 * (HTTP instead of spawn) is the eval leg tracked by #1658; until then both
 * methods throw {@link UnsupportedCellError} so an accidental invocation
 * fails loudly instead of shelling out to a CLI that does not exist.
 */
export const lmStudioEvalProfile: EvalAdapterProfile = {
  adapter: "opencode",
  provider: "lm-studio",
  hasSeparateThinkingKnob: false,
  defaultCommand: "lms",
  commandEnvVar: "NIGHTGAUGE_LM_STUDIO_CLI_COMMAND",

  resolveCommand(override) {
    return override ?? process.env[this.commandEnvVar] ?? this.defaultCommand;
  },

  buildSpawnPlan(_model, _effort, _reasoning) {
    throw new UnsupportedCellError(
      "lm-studio live eval spawn is not wired yet — it is an HTTP adapter " +
        "(OpenAiCompatibleAdapter), not a spawned CLI process. Wiring the live spawn leg is #1658."
    );
  },

  parseResult(_stdout) {
    throw new UnsupportedCellError(
      "lm-studio has no CLI stdout to parse — it is an HTTP adapter (OpenAiCompatibleAdapter), " +
        "not a spawned CLI process. Wiring the live spawn leg is #1658."
    );
  },
};

// ---------------------------------------------------------------------------
// Resolution
// ---------------------------------------------------------------------------

/** Provider → wired spawn profile. Adding a provider is one entry here. */
const PROFILES_BY_PROVIDER: Partial<Record<Provider, EvalAdapterProfile>> = {
  anthropic: claudeEvalProfile,
  openai: codexEvalProfile,
  google: geminiEvalProfile,
  copilot: copilotEvalProfile,
  "lm-studio": lmStudioEvalProfile,
};

/**
 * The spawn profile for a registry `provider`, or `undefined` when its live
 * CLI is not wired. The non-throwing lookup for callers that must stay
 * total — the runner's registry interlock consults profile facts (e.g.
 * {@link EvalAdapterProfile.hasSeparateThinkingKnob}) for providers that HAVE
 * a profile without turning an unwired provider into a crash.
 */
export function maybeResolveEvalAdapterProfile(provider: Provider): EvalAdapterProfile | undefined {
  return PROFILES_BY_PROVIDER[provider];
}

/**
 * The spawn profile for a registry `provider`. Throws for a provider with no
 * profile entry at all (ollama/other) — an honest, actionable
 * error instead of silently spawning the wrong CLI. `lm-studio` resolves to
 * {@link lmStudioEvalProfile}, whose spawn/parse methods throw separately
 * because its live spawn leg is not wired yet (#1658).
 */
export function resolveEvalAdapterProfile(provider: Provider): EvalAdapterProfile {
  const profile = PROFILES_BY_PROVIDER[provider];
  if (!profile) {
    const wired = Object.values(PROFILES_BY_PROVIDER)
      .map((p) => p.adapter)
      .join(", ");
    throw new Error(
      `live eval spawn is not implemented for provider '${provider}'. ` +
        `Wired adapters: ${wired}. Add an EvalAdapterProfile in evalAdapters.ts to enable it.`
    );
  }
  return profile;
}

/**
 * The spawn profile for an execution-adapter name (any layer's vocabulary:
 * `claude`, `claude-headless`, `codex`, …) and the model it dispatches to,
 * resolved through the registry's adapter+model→provider mapping
 * ({@link providerFor}, ADR-022). `opencode` is multi-provider: the model
 * decides the provider, so `model` is required — an empty model throws
 * naming the missing model rather than guessing a provider.
 */
export function resolveEvalAdapterProfileForAdapter(
  adapter: string,
  model: string
): EvalAdapterProfile {
  if (adapter === "opencode" && !model) {
    throw new Error(
      "resolveEvalAdapterProfileForAdapter: opencode requires a model to resolve its provider (ADR-022)"
    );
  }
  return resolveEvalAdapterProfile(providerFor(adapter, model));
}
