/**
 * terminalKindTable.generated.ts — GENERATED. DO NOT EDIT.
 *
 * Source:    internal/terminalkind/table.json
 * Generator: cmd/terminalkind-codegen (`make generate-terminal-kind-table`)
 *
 * This is the canonical terminal-kind rule table (#306), the single definition
 * of how a failed stage's error text becomes a `terminal_kind`. Go embeds the
 * same file; this module is how TypeScript sees it. Hand-editing it is caught
 * by the drift check wired into .husky/pre-commit, scripts/ci-local.sh and
 * TestGeneratedTypeScriptIsInSync — the way to change classification is to edit
 * table.json and regenerate, which updates every consumer at once.
 *
 * See terminalKind.ts for the interpreter and internal/terminalkind/table.go
 * for its Go twin.
 */

/** A named check the table references as a `@name` term because it cannot be a literal. */
export interface TerminalKindPredicateDoc {
  name: string;
  description: string;
  go: string;
  ts: string;
  why_both_sides_agree: string;
  /** Strings the predicate MUST accept — asserted in Go and in TypeScript. */
  probes_true: string[];
  /** Strings the predicate MUST reject — asserted in Go and in TypeScript. */
  probes_false: string[];
}

/** A term that can never be satisfied, preserved verbatim with its reason. */
export interface TerminalKindDeadTerm {
  term: string;
  rule: string;
  why: string;
}

/** One rung of the ladder. Clauses are OR-ed; the terms of a clause are AND-ed. */
export interface TerminalKindRule {
  id: string;
  kind: string;
  /** Whether the extension may forward this rule's kind to Go over IPC. */
  signal: boolean;
  clauses: string[][];
  why: string;
}

/**
 * A SIGNAL-ONLY rule: matched by the reaction path and never by the record.
 *
 * This is the one declared place where the kind the fleet reacts to may differ
 * from the kind the run record carries. Extensions are consulted ONLY when the
 * rule table itself projects no signal, so an extension can never overrule a
 * kind projected by a `signal: true` RULE — the widest it can reach is text the
 * signal SUBSET ignores. A kind the record names through a NON-signal rule is
 * not protected, and the one declared extension deliberately diverges from
 * exactly that case (a usage limit naming a model records `model_unavailable`
 * and reacts `rate_limit_quota_exhausted`).
 */
export interface TerminalKindSignalExtension {
  id: string;
  kind: string;
  clauses: string[][];
  why: string;
}

export interface TerminalKindTable {
  $comment: string[];
  schema_version: number;
  /**
   * The input shape Classify/Match receive and the ordering guarantee: `exit N: `
   * plus the last 3 non-empty stderr lines a CLI stage wrote (never stdout,
   * capped at 2KB before the line split), matched as one string where the
   * first satisfied rule wins regardless of which line its terms sit on.
   */
  input_contract: string;
  predicates: TerminalKindPredicateDoc[];
  dead_terms: TerminalKindDeadTerm[];
  kinds_without_rules: string[];
  rules: TerminalKindRule[];
  signal_extensions: TerminalKindSignalExtension[];
}

/** The prefix marking a term as a named-predicate reference. */
export const TERMINAL_KIND_PREDICATE_REF = "@";

/**
 * The prefix marking a term as a WORD-BOUNDED literal: satisfied only when the
 * text contains it with a non-word character (or a string edge) on each side.
 * A word character is [0-9a-z_] against the already-lowercased text.
 */
export const TERMINAL_KIND_WORD_BOUNDARY_REF = "~";

export const TERMINAL_KIND_TABLE: TerminalKindTable = {
  "$comment": [
    "CANONICAL TERMINAL-KIND RULE TABLE (#306) — the single definition of how a failure's error",
    "text becomes a terminal_kind. There is no second ladder to keep aligned: every consumer",
    "INTERPRETS this file.",
    "",
    "  Go   internal/terminalkind    embeds this file (go:embed) and interprets it.",
    "       orchestrator.ClassifyTerminalKind delegates here. AUTHORITATIVE: it writes",
    "       terminal_kind into the run record and drives the scheduler's recovery routing.",
    "  SDK  packages/nightgauge-sdk/src/analysis/health/terminalKindTable.generated.ts is",
    "       GENERATED from this file by `make generate-terminal-kind-table`; classifyTerminalKind",
    "       interprets it. A drift check (pre-commit, ci-local, and a Go test) fails if the",
    "       generated module is not byte-identical to what this file renders.",
    "  Ext  packages/nightgauge/src/services/terminalKindSignal.ts runs the SAME ladder",
    "       and returns the winning rule's kind only when that rule is `signal: true`, so on",
    "       every rule it either answers Go's answer or answers nothing. The single declared",
    "       exception is signal_extensions below, and it is data, not code.",
    "",
    "SEMANTICS. Rules are evaluated IN ORDER; the first rule with a satisfied clause wins.",
    "A rule fires when ANY of its clauses is satisfied (OR); a clause is satisfied when EVERY",
    "one of its terms holds (AND). A term is either a literal — satisfied when the lowercased",
    "error text CONTAINS it — a WORD-BOUNDED literal `~text`, satisfied when the text contains it",
    "with a non-word character on each side — or a predicate reference `@name`, satisfied when",
    "that named predicate returns true for the lowercased text. No match anywhere yields the empty kind;",
    "callers fall back to subagent_crash (the most generic). Matching is ASCII-only in",
    "practice: every term here is ASCII, and the two languages' case folding differs on 56",
    "non-ASCII code points (see the package doc in table.go).",
    "",
    "SIGNAL EXTENSIONS are rules the REACTION path has and the RECORD path does not — the one",
    "declared place where the kind the fleet reacts to may differ from the kind the run record",
    "carries. They are consulted ONLY when the rule ladder projects no SIGNAL, so an extension",
    "can never overrule a kind projected by a `signal: true` RULE — the widest it can reach is",
    "text the signal SUBSET ignores. Read that bound exactly: a kind the record names through a",
    "NON-signal rule is NOT protected, and the one declared extension deliberately diverges from",
    "precisely that case — `Claude Opus 4.5 usage limit reached; resets at 5pm` records",
    "model_unavailable (a plan restriction) and makes the fleet react rate_limit_quota_exhausted",
    "(an environmental window), which is what main did and what the corpus now pins. Every",
    "extension is pinned by corpus rows whose expected_signal differs from expected, which the",
    "corpus well-formedness test permits for declared extensions and for nothing else, and every",
    "CLAUSE of every extension must be necessary to one of those rows.",
    "",
    "ORDER IS THE CONTRACT. Many real failure strings satisfy two rules and the earlier one",
    "wins on purpose — see budget-ceiling-hit vs budget-enforcer, runaway-ceiling vs",
    "cost-cap-exceeded, and the four narrow no-op kinds vs premature-turn-end. Moving a rule is",
    "a routing change, not a refactor.",
    "",
    "TO CHANGE BEHAVIOUR: edit this file, run `make generate-terminal-kind-table`, and update the",
    "shared corpus (internal/terminalkind/testdata/corpus.json) in the same commit. Every",
    "consumer follows automatically; none of them can be changed on its own."
  ],
  "schema_version": 2,
  "input_contract": "errorText is `exit N: ` followed by the LAST 3 non-empty lines a CLI stage wrote to its OWN stderr, hard-capped at 2KB before the line split (internal/orchestrator/scheduler.go: stderrFailureReason, stderrReasonMaxLines=3, stderrReasonMaxBytes=2048). It is stderr FIRST; when stderr is entirely silent and stdout carries no transcript, the same bounded tail of stdout is used instead (#1556, scheduler.go: vendorStdoutFailureReason). A stdout WITH a transcript in it is still refused outright — stdout for an agentic CLI is the whole streaming-JSON transcript (model prose, tool_result payloads), and classifying that would misroute an ordinary tool-output line quoting a table term. The narrowing exists because a vendor CLI that refuses to start prints one plain line to stdout and exits non-zero with an empty stderr, and discarding it made a model cap book subagent_crash — a lifetime failure kind — instead of the tier descent its own text asks for. Since #533 this text is frequently ADAPTER-AUTHORED: whatever the vendor CLI happened to print, not a string Nightgauge synthesized, so a rule written for one producer's exact wording can be satisfied by an unrelated CLI's incidental phrasing. Match is over the WHOLE joined string, not per-line: a clause's terms need not share a line, and a rule earlier in `rules` wins even when its match sits on an earlier line than a later rule's more specific match on the real failure. There is no structured envelope alternative — adapter stderr reaches Classify exactly as printed, by design (#565); the mitigation for a false hit is rule ORDER, not a second input shape.",
  "predicates": [
    {
      "name": "mentions_registry_model",
      "description": "True when the text names a model from the model registry — by concrete id (`claude-opus-4-5-20251101`), display name (`Claude Opus 4.5`), or tier (`opus`/`sonnet`/`haiku`/…), all compared lowercased. Registry-derived rather than hardcoded so new models are covered as the registry evolves (#42).",
      "go": "internal/terminalkind/predicates.go — iterates models.All().",
      "ts": "packages/nightgauge-sdk/src/analysis/health/terminalKind.ts — iterates MODEL_REGISTRY.",
      "why_both_sides_agree": "Both registries are the SAME FILE: packages/nightgauge-sdk/src/eval/model-registry.json is canonical and internal/models/model-registry.json is a byte copy kept in sync by scripts/sync-model-registry.sh, with internal/models/registry_test.go (TestParityWithCanonicalSDKRegistry) failing on drift. The predicate is additionally pinned by dedicated corpus rows on both sides — id, display name, tier, and the negative case.",
      "probes_true": [
        "gpt-5.6-terra",
        "GPT-5.6 Sol",
        "opus"
      ],
      "probes_false": [
        "no recognisable engine is named in this text",
        "exit 1: the stage died"
      ]
    },
    {
      "name": "merge_queue_base_failure_reason",
      "description": "True when `merge-queue-base-failure` occurs before the text's first double quote. pr-merge %q-quotes every PR-authored job and step name after its reason token, so the head holds only pr-merge's own words (#4288).",
      "go": "internal/terminalkind/predicates.go — reasonHead + containment.",
      "ts": "packages/nightgauge-sdk/src/analysis/health/terminalKind.ts — reasonHead + containment.",
      "why_both_sides_agree": "Both cut at the first U+0022 and test plain containment of the same token; the probes below pin a wrapped genuine reason and a forged quoted job and step name.",
      "probes_true": [
        "merge-queue-base-failure",
        "pr-merge refused: merge-queue-base-failure: base failure: job \"go\" step \"test\" also failed in run 9 (push)"
      ],
      "probes_false": [
        "pr-merge refused: merge-queue-failed: merge-group code failure: job \"merge-queue-base-failure\" step \"test\" failed",
        "merge-queue-failed: merge-group code failure: job \"go\" step \"merge-queue-base-failure\" failed"
      ]
    },
    {
      "name": "merge_queue_infra_exhausted_reason",
      "description": "True when `merge-queue-infra-exhausted` occurs before the text's first double quote (#4288); see merge_queue_base_failure_reason.",
      "go": "internal/terminalkind/predicates.go — reasonHead + containment.",
      "ts": "packages/nightgauge-sdk/src/analysis/health/terminalKind.ts — reasonHead + containment.",
      "why_both_sides_agree": "Same head cut and containment as merge_queue_base_failure_reason, pinned by the probes below.",
      "probes_true": [
        "merge-queue-infra-exhausted",
        "exit 1: merge-queue-infra-exhausted: infrastructure failure: job \"e2e\" step \"install\" failed"
      ],
      "probes_false": [
        "pr-merge refused: merge-queue-failed: merge-group code failure: job \"merge-queue-infra-exhausted\" step \"test\" failed",
        "merge-queue-failed: merge-group code failure: job \"go\" step \"merge-queue-infra-exhausted\" failed"
      ]
    }
  ],
  "dead_terms": [
    {
      "term": "exitSignalSource",
      "rule": "runaway-progress",
      "why": "PRESERVED VERBATIM AND PROVABLY UNREACHABLE. Terms are matched against the LOWERCASED error text, and this one carries capitals, so its clause (`exitSignalSource` AND `runaway-progress`) can never be satisfied by any input. It has been dead in Go since it was written; the SDK mirror silently omitted it, which is precisely the kind of one-sided difference #306 exists to remove. Lowercasing it would be a live routing change and is out of scope for a unification, so it stays exactly as Go has it and is declared here instead: the schema lint requires every term with an uppercase character to be listed, and the corpus pins the fall-through (row runaway-progress-exit-signal-source-dead-branch)."
    }
  ],
  "kinds_without_rules": [
    "orchestrator_crash",
    "abandoned_commit",
    "operator_stop",
    "resume_no_op"
  ],
  "rules": [
    {
      "id": "bin-tamper",
      "kind": "bin_tamper",
      "signal": false,
      "clauses": [
        [
          "[bin-tamper]"
        ]
      ],
      "why": "The execution manager found that an OpenCode stage's own copy of the nightgauge binary, the NIGHTGAUGE_BIN it ran its gates and hooks through, changed between the spawn and the reap (#3688, ADR-022 amendment 2026-11-27): its SHA-256, size, mode, device, inode or ctime, or its directory's entries. It discards the stage's output and fails it with `[bin-tamper] bin_tamper: ...`, whatever the stage exited with. FIRST in the ladder: the verdict is the parent's own in-process check, and the rest of the text is whatever a stage that rewrote its own gates chose to print, which can carry any phrase a rule below keys on. Parks: a retry would hand the same issue text and model the same chance, and the event wants an operator's eyes, not a backoff. Not a signal: only the Go manager dispatches opencode."
    },
    {
      "id": "pre-merge-conflict",
      "kind": "merge_conflict",
      "signal": false,
      "clauses": [
        [
          "[pre-merge-conflict]"
        ]
      ],
      "why": "The extension's pre-merge guard found a true conflict against the base branch before pr-merge ran (#4471). Its producer was removed in #4362, so the marker now appears only in older records. Separate from merge-conflict and above api-cloudflare-challenge because the text names the PR and its conflicting files: PR #4035 with a file named cloudflare.ts satisfies that rule's `403` and `cloudflare`."
    },
    {
      "id": "pr-merge-auto-fix-exhausted",
      "kind": "pr_merge_unmerged",
      "signal": false,
      "clauses": [
        [
          "auto-fix-exhausted: ci-wait-timeout"
        ],
        [
          "auto-fix-exhausted: dirty-merge-state"
        ]
      ],
      "why": "pr-merge stopped after at least one fix hand-back and the PR is still open: its checks did not finish, or its merge state stayed unmergeable, such as BLOCKED (#4471). A BEHIND state with this prefix appears only in older records, since #4362 reports it without `auto-fix-exhausted`. The scheduler and HeadlessOrchestrator write `auto-fix-exhausted: \u003creason\u003e`, and the reason quotes check names, so this sits above every rule a check named `timeout`, `network` or `cloudflare` could match. Only these two reasons are listed: the others, such as failed-ci-checks, keep their own classification."
    },
    {
      "id": "pr-merge-behind-base",
      "kind": "pr_merge_unmerged",
      "signal": false,
      "clauses": [
        [
          "dirty-merge-state: behind"
        ],
        [
          "base-kept-moving:"
        ],
        [
          "branch-update-failed:"
        ]
      ],
      "why": "pr-merge could not bring a pull request that is only behind its base up to date, and the PR is still open (#4473). Since #4362 the scheduler writes these reasons bare and HeadlessOrchestrator writes them after `pr-merge failed: `. The terms are the reasons stages.IsBehindPunt accepts; a test there fails when one has no rule. `branch-update-failed: ` is followed by the forge's own error text, so this sits above every rule a `timeout`, `network` or `403` with `cloudflare` in it could match. `behind` is part of the first term, so an unprefixed `dirty-merge-state: BLOCKED` keeps its own classification."
    },
    {
      "id": "api-cloudflare-challenge",
      "kind": "api_overloaded",
      "signal": true,
      "clauses": [
        [
          "attention required!",
          "cloudflare"
        ],
        [
          "403",
          "cloudflare"
        ]
      ],
      "why": "A Cloudflare challenge in front of the model API (#3256, folded into #3269): the Claude CLI reports `Failed to authenticate. API Error: 403 Attention Required! | Cloudflare` (api_error_status 403) for an upstream, transient edge block — a probe minutes later succeeded with nothing changed on the machine. It is not a logged-out CLI, so it must not reach adapter-auth-failed and send the operator to re-authenticate, and it is not an issue defect. It reuses api_overloaded rather than adding a kind: that kind already routes to a short per-issue backoff with no lifetime-cap increment and no queue pause, and the distinct rule id keeps it separable in dashboards. FIRST in the table because `Failed to authenticate` is exactly the wording an auth rule would claim. Every clause requires `cloudflare`, so a 403 without a Cloudflare marker (a GitHub throttle, a permission_error) keeps its current classification, pinned by a negative corpus row."
    },
    {
      "id": "host-slept",
      "kind": "host_slept",
      "signal": false,
      "clauses": [
        [
          "[host-slept]"
        ]
      ],
      "why": "The scheduler measured that the failed stage's wall-clock span exceeded its monotonic (awake) span by more than 60 s, so whatever limit expired did so while the host slept (#3136). It replaces the stage error with `[host-slept] the host slept for \u003cd\u003e during \u003cstage\u003e ...` (orchestrator.HostSleptStageError). First in the ladder because the verdict is the orchestrator's own, measured from the clock, and must outrank every reading of the text; it serves the extension's halt policy and display. Not a signal rule (#3255): only the structured verdict (RuntimeState.StageHostSlept) books host_slept, which the extension reads as stage_host_slept, so marker text echoed into another failure must not signal host_slept."
    },
    {
      "id": "merge-conflict",
      "kind": "merge_conflict",
      "signal": false,
      "clauses": [
        [
          "[merge-conflict]"
        ]
      ],
      "why": "Conflict recovery could not land a merge-queue conflict (#2841). HeadlessOrchestrator stamps the marker on the escalation, which names the conflicting files. First in the ladder because those file names and the refusal text are free-form: a path holding `timeout` or `network` must not reclassify a conflict."
    },
    {
      "id": "commit-contract-halt",
      "kind": "commit_contract_halt",
      "signal": false,
      "clauses": [
        [
          "[commit-contract-halt]"
        ],
        [
          "commit_contract_halt"
        ]
      ],
      "why": "The orchestrator halted feature-validate on the #1608 commit contract: the implementation was lost, or the deterministic backstop commit failed (#3873). HeadlessOrchestrator stamps the marker on both messages. Ahead of the rules git stderr in the backstop message could match (branch_forked `non-fast-forward`, stall_kill `hard cap`, subagent_crash `exit `). The bare kind name is matched too, as other marker rules do, so a record that already names the kind keeps it."
    },
    {
      "id": "merge-queue-enqueue-exhausted",
      "kind": "merge_queue_enqueue_failed",
      "signal": false,
      "clauses": [
        [
          "merge-queue-enqueue-exhausted"
        ]
      ],
      "why": "pr-merge's enqueue still failed after its transient-error retries (#2729); a permanent enqueue rejection keeps the `merge-queue-enqueue-failed` reason and its existing path. Matched before the network, timeout and crash heuristics because the wrapped forge cause is free text (`502`, `timeout`, `connection reset`) and must not move a green, unmerged PR to a retryable or crash kind."
    },
    {
      "id": "merge-queue-infra-exhausted",
      "kind": "merge_queue_infra_failed",
      "signal": false,
      "clauses": [
        [
          "@merge_queue_infra_exhausted_reason"
        ]
      ],
      "why": "The merge group kept failing in a job step before the repository's own checks ran, through every re-enqueue pr-merge spent (#3198): an upstream outage, and the PR needs no change. Matched before the network, timeout and crash heuristics because the reason names a workflow job and step, free text such as `Install dependencies (network)`, and must not move a green, unmerged PR to a retryable or crash kind. The token must sit before the first double quote (@merge_queue_infra_exhausted_reason, #4288), so a job named after it cannot forge the kind."
    },
    {
      "id": "merge-queue-base-failure",
      "kind": "merge_queue_base_failed",
      "signal": false,
      "clauses": [
        [
          "@merge_queue_base_failure_reason"
        ]
      ],
      "why": "A merge-group job failed in one of the repository's own checks, and the same job and step also failed in another completed run that does not contain the PR, a default-branch push or another PR's merge group (#3979): the base is red, and the PR needs no change. Matched before the network, timeout and crash heuristics for the same reason as merge-queue-infra-exhausted: the reason quotes a job, a step and a run URL as free text. The token must sit before the first double quote (@merge_queue_base_failure_reason, #4288), so a code failure whose job is named `merge-queue-base-failure` is not a base failure."
    },
    {
      "id": "stamped-stage-stop",
      "kind": "budget_exceeded",
      "signal": false,
      "clauses": [
        [
          "stage_budget_exceeded:"
        ],
        [
          "[cost-cap-exceeded]"
        ]
      ],
      "why": "The two markers the execution manager stamps on stderr when IT stopped the stage: a #1652 stage budget (`[stage-budget] stage_budget_exceeded:\u003cdimension\u003e`, internal/execution/stage_budget.go) and the OpenCode cost watchdog (`[cost-cap-exceeded]`). First in the ladder because the stop is the manager's own decision and the rest of stderr is whatever the CLI printed while it was being killed: an `overloaded` retry notice, an `API Error ... connection closed`, or an `AI_APICallError` connection line OpenCode prints when killed mid-request. Ordered below those rules, the stop was classified as a retryable kind and retried, spending the budget again (#2016). Only the stamped forms are here; the bare wordings stay in cost-cap-exceeded and budget-enforcer at their existing precedence."
    },
    {
      "id": "network-unavailable",
      "kind": "network_unavailable",
      "signal": false,
      "clauses": [
        [
          "network unavailable: extended github connectivity loss"
        ],
        [
          "ai_apicallerror",
          "cannot connect to api"
        ]
      ],
      "why": "The TS stall watchdog observed N consecutive connectivity failures and the Go scheduler cancelled the active stage with cause ErrNetworkUnavailable. First in the ladder because the message surfaces from context.Cause and must not be claimed by a generic `exit`/`stall` rule below. The second clause is a model server that is not listening, as opencode 1.18.30 reports it after about 60 s of its own retries (#1631): `AI_APICallError: Cannot connect to API: Unable to connect. Is the computer able to access the url?` (internal/terminalkind/testdata/opencode/server-down.stderr). #1631 expected `ECONNREFUSED 127.0.0.1:1234`, and OpenCode never prints it (ADR-022 § Failure wording). Both terms are required: `AI_APICallError` is the wrapper OpenCode's log puts around a failed MODEL request and nothing else, so neither a stage's own `cannot connect to api` prose nor an unrelated provider error takes this kind. network_unavailable rather than api_connection_lost because nothing reached a server at all, and because its routing suits a down local server: outcome recording skips the run as environmental noise, and the retry backs off without a global cooldown, since the only connectivity cooldown is the extension's GitHub probe, which a down local server never trips."
    },
    {
      "id": "adapter-incompatible",
      "kind": "adapter_incompatible",
      "signal": false,
      "clauses": [
        [
          "adapter_incompatible"
        ],
        [
          "is experimental and does not dispatch by default"
        ]
      ],
      "why": "The adapter's binary cannot serve the dispatch (#1627, ADR-022 § 20): opencode below the compat manifest's floor, or a version that could not be read. A version above max-tested is never refused (ADR-022 § 20, 2026-09-25 amendment). `*OpenCodeIncompatibleError` stamps its kind first — `adapter_incompatible: \u003creason\u003e. \u003cremediation\u003e` — and execution.Manager wraps it as `dispatch refused for adapter \"opencode\": …`. Before this rule every such refusal satisfied only the `exit ` fallback, so a refusal that no retry can clear was booked subagent_crash and retried. Second in the ladder, above everything that reads free text: the reason quotes a failed self-test's probe output and the binary's path, either of which can carry a word a generic rule below keys on, and the stamp is the adapter's own verdict. The second clause is opencode's experimental enable gate refusing because NIGHTGAUGE_EXPERIMENTAL_OPENCODE=1 is not set (openCodeGate): only the operator's environment can clear it, so no retry helps, and before this clause it too fell to the `exit ` fallback as subagent_crash (dogfooding session 2)."
    },
    {
      "id": "opencode-provider-no-route",
      "kind": "adapter_provider_no_route",
      "signal": false,
      "clauses": [
        [
          "[opencode-provider-failure]",
          "adapter_provider_no_route"
        ]
      ],
      "why": "OpenCode 2.x ended the run on one error event whose error.type is `provider.no-route` (#3305, captured on 2.2.7: internal/execution/adapters/testdata/opencode-cli/stream-no-route.jsonl): the provider config routes no model by the dispatched -m, and the run exits 1. The parser (internal/execution/opencode_usage.go) writes `[opencode-provider-failure] adapter_provider_no_route` from error.type alone, never from the message. Parks: the next attempt asks for the same unrouted model. Both terms are required, so a stage's own prose naming the kind takes nothing. Above model-stream-stalled and every free-text rule, because the marker is the parser's own verdict. Not a signal: only the Go manager dispatches opencode."
    },
    {
      "id": "opencode-provider-transport",
      "kind": "adapter_provider_transport",
      "signal": false,
      "clauses": [
        [
          "[opencode-provider-failure]",
          "adapter_provider_transport"
        ]
      ],
      "why": "The provider endpoint refused or dropped the connection, error.type `provider.transport` (#3305, captured on 2.2.7: internal/execution/adapters/testdata/opencode-cli/stream-retry-transport.jsonl). OpenCode 2.x retries it without end, so execution.Manager's retry watchdog stops the stage past adapters.OpenCodeRetryMaxAttempts or OpenCodeRetryMaxElapsed and writes `[opencode-provider-failure] adapter_provider_transport`; a terminal error event of that type writes the same. Retryable: a server that comes back answers the next attempt. Distinct from network_unavailable, whose 1.x clause reads OpenCode's own `AI_APICallError` log line; the 2.x marker carries no provider message. Both terms are required."
    },
    {
      "id": "opencode-provider-error",
      "kind": "adapter_provider_error",
      "signal": false,
      "clauses": [
        [
          "[opencode-provider-failure]",
          "adapter_provider_error"
        ]
      ],
      "why": "Any other `provider.*` error.type OpenCode 2.x reported (#3305), such as `provider.internal` for a provider 500 it retried past adapters.OpenCodeRetryMaxAttempts or OpenCodeRetryMaxElapsed (captured on 2.2.7: internal/execution/adapters/testdata/opencode-cli/stream-retry-internal.jsonl), written as `[opencode-provider-failure] adapter_provider_error`. Retryable. Both terms are required."
    },
    {
      "id": "model-stream-stalled",
      "kind": "model_stream_stalled",
      "signal": false,
      "clauses": [
        [
          "[model-stream-stalled]"
        ]
      ],
      "why": "execution.Manager's idle-stream watchdog (#2176): a stage dispatched to a declared model endpoint printed no stream event and its session database showed no progress for longer than the endpoint's header/chunk timeout while no tool ran, so the model request was abandoned and the stage stopped. OpenCode's own headerTimeout/chunkTimeout do not cover a server that answers the headers and then holds the body. Retryable: the server answers a fresh request (#1659 leg 1 run 10); one request wedged. Above stream-idle-timeout and the stall rules, whose `timeout` and `stall` wordings the notice also carries, because the marker is the manager's own verdict. Not a signal: only the Go manager dispatches opencode."
    },
    {
      "id": "stream-idle-timeout",
      "kind": "stream_idle_timeout",
      "signal": true,
      "clauses": [
        [
          "stream idle timeout"
        ]
      ],
      "why": "Anthropic stream idle timeout (#3398), surfaced by the Claude CLI as a result envelope with is_error:true and the message `API Error: Stream idle timeout - partial response received`. Above the stall-kill rules: the literal `timeout` in that text would otherwise bucket a mid-stream API cut into an infrastructure stall."
    },
    {
      "id": "api-overloaded",
      "kind": "api_overloaded",
      "signal": true,
      "clauses": [
        [
          "overloaded"
        ]
      ],
      "why": "Anthropic 529 (#3835 WS4) — a transient capacity blip the CLI reports as `API Error: Overloaded`. Above the stall-kill and crash rules so a momentary overload routes to the transient path (short backoff, no pause) instead of reading as a code fault. `overloaded` is distinctive to this API error in failure text."
    },
    {
      "id": "api-connection-lost",
      "kind": "api_connection_lost",
      "signal": true,
      "clauses": [
        [
          "socket connection was closed"
        ],
        [
          "socket hang up"
        ],
        [
          "api_connection_lost"
        ],
        [
          "api error",
          "econnreset"
        ],
        [
          "api error",
          "econnrefused"
        ],
        [
          "api error",
          "enotfound"
        ],
        [
          "api error",
          "eai_again"
        ],
        [
          "api error",
          "getaddrinfo"
        ],
        [
          "api error",
          "fetch failed"
        ],
        [
          "api error",
          "connection reset"
        ],
        [
          "api error",
          "connection refused"
        ],
        [
          "api error",
          "connection closed"
        ]
      ],
      "why": "Anthropic transport drop (#4002): the result envelope carries the raw transport error, canonically `API Error: The socket connection was closed unexpectedly`. Above the crash rules so a seconds-long blip is not misread as a process death. The bare error-code alternatives are gated on `api error` so an unrelated stage failure that merely mentions ECONNRESET (a failing integration test, say) does not misclassify. #227 added `connection closed`: the live wording `API Error: Connection closed mid-response` matched none of the socket patterns and halted the fleet on a blip."
    },
    {
      "id": "provider-billing",
      "kind": "provider_billing",
      "signal": true,
      "clauses": [
        [
          "[provider-billing]"
        ],
        [
          "provider_billing"
        ],
        [
          "billing_error"
        ],
        [
          "credit balance is too low"
        ]
      ],
      "why": "The provider rejected the request for billing (#3761): Anthropic's `API Error: 400 {\"type\":\"error\",\"error\":{\"type\":\"billing_error\",\"message\":\"Your credit balance is too low ...\"}}`. skillRunner stamps `[provider-billing]` on an is_error result envelope that carries it; the raw `billing_error` / `credit balance is too low` clauses cover the Go CLI path, where the reason is the CLI's own `API Error:` line. Before this rule the text fell through to subagent_crash, which retries and charges the lifetime cap for a fault every retry meets unchanged until an operator adds credit or switches authentication, so the kind PARKS. Placed directly above rate-limit-quota-exhausted: grok's 402 `usage balance exhausted` keeps that window kind, and no earlier rule claims billing text (api-connection-lost's `api error` clauses need a connection error code)."
    },
    {
      "id": "harness-permission-check-unavailable",
      "kind": "harness_permission_check_unavailable",
      "signal": true,
      "clauses": [
        [
          "[harness-permission-check-unavailable]"
        ],
        [
          "harness_permission_check_unavailable"
        ]
      ],
      "why": "Claude Code's auto-mode permission check was briefly unavailable, so the harness refused tool calls and ended on an is_error result envelope whose top-level `errors` array carries `[auto_mode_unchecked] ...` (#3941). Both producers stamp `[harness-permission-check-unavailable]` from that array: skillRunner on the extension path and vendorStdoutFailureReason on the Go CLI path. There is deliberately no raw `auto_mode_unchecked` clause: the agent's own `result` prose can carry the token, and only the harness's `errors` array is evidence. Before this rule the agent's closing `result` text fell through to subagent_crash, which charged a lifetime attempt and halted the repository for an outage the next dispatch usually does not meet. The kind is transient: recovered like api_connection_lost with a short per-issue backoff, no lifetime charge and no queue halt. Placed directly below provider-billing so a reason carrying both resolves to billing, which parks."
    },
    {
      "id": "rate-limit-quota-exhausted",
      "kind": "rate_limit_quota_exhausted",
      "signal": true,
      "clauses": [
        [
          "[rate-limit-quota-exhausted]"
        ],
        [
          "rate-limit-quota-exhausted"
        ],
        [
          "rate_limit_quota_exhausted"
        ],
        [
          "usage balance exhausted"
        ]
      ],
      "why": "Stamped by skillRunner (#3386) when an idle stall coincides with a quota-exhausted rate_limit_event. Above the stall-kill rules: the kill reason embeds `idle` / `stall idle threshold` and would otherwise retry in minutes against a bucket that resets in hours. `usage balance exhausted` is the FOURTH producer of this same taxonomy kind (#560, split from #533's AC2): the grok Build CLI's own vendor 402 wording — `API error (status 402 Payment Required): Grok Build usage balance exhausted` — reaching the classifier as an ordinary stderr/API-error reason, not through skillRunner's bracketed stamp. Pre-#560 it satisfied no rule and fell through to subagent_crash, exactly the misclassification the sibling adapter-auth-failed clause (#591) was added to stop for grok's auth failures; this is the same fix for grok's billing failures. Added here rather than as a new rule/kind because a 402 usage-balance exhaustion IS a rate-limit-quota-exhausted event by meaning — one authority for one classification, per the route the issue recommends over widening the SDK-only `QUOTA_RE` regex in grokStream.ts, which would leave the Go CLI path unfixed and create a second authority for the same answer."
    },
    {
      "id": "adapter-auth-failed",
      "kind": "adapter_auth_failed",
      "signal": true,
      "clauses": [
        [
          "[adapter-auth-failed]"
        ],
        [
          "adapter-auth-failed"
        ],
        [
          "adapter_auth_failed"
        ],
        [
          "not signed in"
        ],
        [
          "ai_apicallerror",
          "unauthorized"
        ]
      ],
      "why": "The pipeline-start auth gate refused to launch (#312) — an adapter probe timed out after a retry (transient starvation under a concurrent dispatch burst) or the adapter CLI is logged out. Above the subagent-crash fallback, whose `exit ` substring would otherwise feed the cascade breaker a false crash. All three spellings: the wrapped pipeline-start form carries the marker BARE, which the SDK mirror missed on a real observed failure (#306). `not signed in` is the FOURTH producer of this same taxonomy kind (#591): the grok Build CLI's own vendor text — `Error: Not signed in. To authenticate without a browser, run: grok login --device-code…` — when credentials are absent. That text carries none of the three markers above; it never passes through the pipeline-start probe at all because the CLI fails too fast for the probe to run, so it reaches the classifier only as the adapter's raw stderr reason (#533's cliFailureText carry) and fell all the way through to subagent_crash before this clause existed. MOVED HERE FROM BELOW model-unavailable/issue-closed/…/stall-kill BY #565: adapter-auth-failed and rate-limit-quota-exhausted are the two rules that exist specifically to classify RAW, unmarked vendor CLI stderr (#560/#591 are the same fix for two different grok failures) rather than a pipeline-stamped marker, and every rule between the old and new position matches on bare, generic-sounding literals (`hard cap`, `budget ceiling`, `premature turn end`, …) that a vendor CLI's own unrelated log chatter can satisfy incidentally. #565's negative-control corpus row (multiline-grok-hard-cap-notice-then-not-signed-in) pins the concrete case this closes: a retry-configuration line mentioning `hard cap` printed before the real `Not signed in` failure used to win under stall-kill's old higher position, sending an unauthenticated CLI through backoff-and-retry recovery for a failure retrying can never fix. Matching is over the WHOLE joined string, not per line, so position IN THE TEXT never protected this — only position in the RULE TABLE does. The `ai_apicallerror`+`unauthorized` clause is the FIFTH producer (#1631): a model server that refused OpenCode's credentials with a 401, which opencode 1.18.30 reports as `AI_APICallError: Unauthorized` — the HTTP reason phrase, since the capture's 401 had no body (internal/terminalkind/testdata/opencode/auth.stderr). A conjunction because each half alone belongs to someone else: bare `unauthorized` is a forge refusal's word too, which git-transport-auth-failed below claims in its `401 unauthorized` form, and a bare `AI_APICallError` is any failed model request."
    },
    {
      "id": "environment-halt",
      "kind": "environment_halt",
      "signal": true,
      "clauses": [
        [
          "[environment-halt]"
        ],
        [
          "environment_halt"
        ]
      ],
      "why": "A project-declared preflight.environment check failed in a stage's Phase 0 (#101): the operator's local environment (a service down, emulator storage full, PATH order) is broken, not the code. `nightgauge preflight environment` and the shared PREFLIGHT.md Layer 3 stamp the bracketed marker. Next to adapter-auth-failed and above the subagent-crash fallback, whose `exit ` substring would otherwise book an environment halt as a crash and feed the cascade breaker. The resumed-worktree base refresh stamps it too, when a held index lock left the tree half updated (#4345). No other text carries the marker literal, so its position among the other marker rules changes no other classification. Deliberately not matched on prose such as `environment check failed`, which a test runner's own output can print."
    },
    {
      "id": "gate-plugin-missing",
      "kind": "gate_plugin_missing",
      "signal": true,
      "clauses": [
        [
          "[gate-plugin-missing]"
        ],
        [
          "gate_plugin_missing"
        ]
      ],
      "why": "A bundled build's Claude stage did not load the Nightgauge plugin exactly once, so the stage runner stopped it before any work (#2723). Both stage runners stamp the bracketed marker, the same shape as environment-halt beside it and for the same reasons: above the subagent-crash fallback, whose `exit ` substring would book it as a crash and feed the cascade breaker, and unique to this producer, so its position changes no other classification. The no-bundle warning prints the separate `[gate-plugin-warning]` literal, so a warning in the stderr of an unrelated failure does not park that failure."
    },
    {
      "id": "context-window-exceeded",
      "kind": "context_window_exceeded",
      "signal": false,
      "clauses": [
        [
          "ai_apicallerror",
          "context_length_exceeded"
        ],
        [
          "ai_apicallerror",
          "maximum context length is"
        ],
        [
          "ai_apicallerror",
          "greater than the context length"
        ],
        [
          "ai_apicallerror",
          "prompt too long; exceeded"
        ],
        [
          "ai_apicallerror",
          "exceeds the available context size"
        ]
      ],
      "why": "The prompt outgrew the context the model server has the model loaded with (#1631) — the most common small-context failure, and one no same-configuration retry can clear: the next attempt sends the same prompt to the same window. Before this rule it satisfied only the `exit ` fallback, so it was booked subagent_crash, fed the cascade breaker and was retried into the same wall. The server words are the five fragments OpenCode's own overflow recogniser matches for the servers a local model runs on — the OpenAI-compatible `context_length_exceeded` code and `maximum context length is N tokens`, LM Studio's `greater than the context length`, Ollama's `prompt too long; exceeded (max) context length`, and the llama.cpp server's `exceeds the available context size` — as OpenCode's source attributes them; opencode 1.18.30 names each of those failures ContextOverflowError itself (internal/terminalkind/testdata/opencode/overflow-*.jsonl). EVERY CLAUSE REQUIRES `ai_apicallerror`, and that is the security property, not a formality: the fleet parks an issue on this kind, so model-authored text must not reach it. `AI_APICallError: \u003cmessage\u003e` is the line opencode's log writes when a MODEL REQUEST fails, carrying the server's own error message, and the model's own output is on the stream, never on stderr; a model that writes `context length exceeded` into its reply produces the words without the wrapper and matches nothing (corpus row opencode-text-part-overflow-wording-does-not-classify, TestOpenCodeTextPartDoesNotClassify). Above model-unavailable and every rule that reads bare generic literals, because the line is raw adapter stderr, the same reason adapter-auth-failed sits high (#565)."
    },
    {
      "id": "model-unavailable",
      "kind": "model_unavailable",
      "signal": false,
      "clauses": [
        [
          "not_found_error",
          "model"
        ],
        [
          "model not found"
        ],
        [
          "invalid model"
        ],
        [
          "unknown model"
        ],
        [
          "ai_apicallerror",
          "model '",
          "' not found"
        ],
        [
          "ai_apicallerror",
          "not found, try pulling it"
        ],
        [
          "not available on your",
          "@mentions_registry_model"
        ],
        [
          "not included in your",
          "@mentions_registry_model"
        ],
        [
          "not offered on your",
          "@mentions_registry_model"
        ],
        [
          "not supported on your",
          "@mentions_registry_model"
        ],
        [
          "reached your",
          "@mentions_registry_model"
        ],
        [
          "usage limit",
          "@mentions_registry_model"
        ],
        [
          "usage cap",
          "@mentions_registry_model"
        ],
        [
          "weekly limit",
          "@mentions_registry_model"
        ]
      ],
      "why": "The API rejected the model (#42). BELOW the explicit quota marker — an explicit stamp beats a heuristic — and above the generic rules. The plan-restriction and usage-cap wordings are each gated on the mentions_registry_model predicate so an unrelated failure that merely says `limit` or `not found` does not misclassify; the 404 `not_found_error` shape and the invalid/unknown-model wordings are specific enough to stand alone. The `reached your` clause is the CURRENT Anthropic CLI's own cap wording (#1556) — `You've reached your Fable limit. Switch to another model, …` — and carries the same registry-model gate as its siblings, which is what keeps it off the account-level `You've hit your weekly limit` envelopes that name no model and must stay on the quota path. Its verb differs from those captured rows (`reached` vs `hit`), so it could not reach them even with the gate removed. The two `ai_apicallerror` clauses are an Ollama server asked for a model it has not pulled (#1631), which it answers with a 404 that opencode 1.18.30 prints as `AI_APICallError: \u003cserver message\u003e`. Ollama 0.32.11's chat handler says `model '\u003cname\u003e' not found` (captured from a real `ollama serve`: internal/terminalkind/testdata/opencode/ollama-model-not-pulled.stderr), and its scheduler says `model \"\u003cname\u003e\" not found, try pulling it first` when a model's files are missing (server/routes.go handleScheduleError at v0.32.11). The quoted name splits `model not found`, and the `not_found_error` type is only in the response body on the stream, so before these clauses the line fell to the `exit ` fallback and was booked subagent_crash. Each requires OpenCode's wrapper, so a stage's own prose saying a model was not found matches neither."
    },
    {
      "id": "issue-closed",
      "kind": "issue_closed",
      "signal": false,
      "clauses": [
        [
          "pipeline-start-failure",
          "issue-closed"
        ],
        [
          "issue_closed"
        ],
        [
          "pr-merge refused: issue-closed"
        ]
      ],
      "why": "Issue-closed non-failure (#3661): issue-pickup found the issue already CLOSED before any AI stage ran. Above the generic rules so the `exit` substring in the wrapper text does not bucket it into subagent_crash. The deterministic pr-merge runner finds the same state later and writes `deterministic pr-merge refused: issue-closed` (#4471)."
    },
    {
      "id": "blocked-dependency",
      "kind": "blocked_dependency",
      "signal": false,
      "clauses": [
        [
          "[blocked-dependency]"
        ],
        [
          "blocked_dependency"
        ]
      ],
      "why": "Blocked-dependency deferral (#305): the scheduler dispatched an issue whose blockedBy dependencies are still open and the pipeline defers before any AI stage runs. NOT a failure. Above the generic rules so neither the `pipeline-start-failure` wrapper nor `exit` claims it."
    },
    {
      "id": "architecture-approval-required",
      "kind": "architecture_approval_required",
      "signal": true,
      "clauses": [
        [
          "architecture approval required"
        ],
        [
          "[architecture-approval-required]"
        ],
        [
          "architecture_approval_required"
        ]
      ],
      "why": "The architecture-approval gate halted the run before feature-dev because a human must approve a high-impact decision (#4098/#4222). NOT a failure. The sentinel is the human-readable ARCHITECTURE_APPROVAL_REQUIRED_MARKER text rather than a bracketed token — it is already load-bearing in failureComment.ts and ConcurrentPipelineManager.ts — so that is what the first clause matches, lowercased."
    },
    {
      "id": "github-quota-low",
      "kind": "github_quota_low",
      "signal": true,
      "clauses": [
        [
          "github-quota-low"
        ],
        [
          "github_quota_low"
        ],
        [
          "pipeline-start-failure",
          "github api quota too low"
        ]
      ],
      "why": "GitHub REST/GraphQL quota too low at the pipeline-start preflight (#3896). Environmental and transient: the bucket resets within the hour. Emitted by HeadlessOrchestrator.preCheckAuth as `[pipeline-start-failure] github-quota-low`; the legacy descriptive wording is kept as a conjunction so it cannot claim an unrelated pipeline-start failure."
    },
    {
      "id": "github-network-outage",
      "kind": "github_network_outage",
      "signal": true,
      "clauses": [
        [
          "github-network-outage"
        ],
        [
          "github_network_outage"
        ]
      ],
      "why": "api.github.com unreachable at the pipeline-start preflight (#4002) — the connectivity sibling of github-quota-low. Above the generic rules so the `pipeline-start-failure` wrapper does not bucket it elsewhere."
    },
    {
      "id": "github-rate-limited",
      "kind": "github_rate_limited",
      "signal": false,
      "clauses": [
        [
          "secondary rate limit"
        ],
        [
          "api rate limit exceeded"
        ],
        [
          "was submitted too quickly"
        ],
        [
          "too many requests",
          "github"
        ],
        [
          "http 429",
          "github"
        ]
      ],
      "why": "GitHub itself throttled a `gh` call MID-STAGE (#1391) — the vendor-CLI sibling of github-quota-low, which is Nightgauge's OWN pipeline-start preflight marker and therefore a semantically different producer. Before this rule EVERY GitHub throttle wording fell through to subagent_crash, a LIFETIME failure kind, so the pipeline abandoned a run that a short backoff would have recovered and booked the outcome against the wrong class in the learning corpus. A NEW KIND rather than rate_limit_quota_exhausted: that is the ANTHROPIC bucket and its recovery waits out a published five-hour reset. A new kind rather than github_quota_low: that one's recovery reads a reset time from the live PRIMARY-bucket tracker and applies a global cooldown keyed to it, which is the wrong clock for a secondary limit — the primary bucket can be full while a secondary throttle is active. github_rate_limited routes with api_overloaded / api_connection_lost instead: short exponential per-issue backoff, no global cooldown, no lifetime-cap increment, capped consecutive attempts — which converges on the secondary limit (clears in minutes) and on the primary one alike, without needing a reset time that is reliably published for neither. Placed with its github siblings, below the Anthropic quota block so Anthropic wording is never stolen, and far above the subagent_crash fallback. The two generic literals are conjoined with `github` because `too many requests` and `http 429` are shapes any vendor emits; the bare-half negative-control rows in the corpus are what stop that conjunction being widened to a disjunction with every suite green."
    },
    {
      "id": "pr-merge-unmerged",
      "kind": "pr_merge_unmerged",
      "signal": false,
      "clauses": [
        [
          "[pr-merge-unmerged"
        ],
        [
          "pr_merge_unmerged"
        ],
        [
          "pr-merge reported success",
          "is not merged"
        ]
      ],
      "why": "pr-merge completed but the PR is not merged (#3691). HeadlessOrchestrator.diagnosePrMergeBlocker classifies the blocker and stamps `[pr-merge-unmerged:\u003cblocker\u003e]`, so the prefix is matched without its closing bracket. The post-merge verification gate is a SECOND route to the same state and phrases it without the stamp; pre-fix that route fell through to the generic failure path and every CI-blocked merge incremented LifetimeIssueFailures until the cap tripped the whole scheduler. Above premature-turn-end, which would otherwise claim the same no-op shape and describe the wrong problem."
    },
    {
      "id": "containment-breach",
      "kind": "containment_breach",
      "signal": false,
      "clauses": [
        [
          "[stage:worktree-containment]"
        ],
        [
          "containment_breach"
        ]
      ],
      "why": "Write-containment breach (#129, classified in #230), emitted by the TS worktreeContainment check as `[stage:worktree-containment]`. Above the stage-behaviour rules because a breaching stage usually ALSO exits 0 cleanly, and premature_turn_end would otherwise claim it."
    },
    {
      "id": "not-pipeline-actionable",
      "kind": "not_pipeline_actionable",
      "signal": false,
      "clauses": [
        [
          "[not-pipeline-actionable]"
        ],
        [
          "not_pipeline_actionable"
        ],
        [
          "[partial-delivery]"
        ]
      ],
      "why": "A stage DECLARED the issue's deliverable is not producible by any pipeline lap (#1241) — counsel sign-off, an operator-only credential, a human decision. Ordered ahead of dev-produced-no-changes and premature-turn-end because it arrives THROUGH them: a correct refusal leaves an empty workspace, the gate reports its KindNoOp verdict, and the scheduler wraps that into a `premature turn end:` string carrying the `[dev-produced-no-changes]` marker. Both later rules match the same text and both name an AGENT failure — which is what convicted the honest refusal in the specimen run and halted the repository. Matching first is the point of the marker: the stage's own declaration outranks the gate's inference about an empty tree. `[partial-delivery]` is the same ending by another route (#4471): planning found the issue already resolved while a recorded partial delivery still has unmet criteria, so another lap has nothing to build. The marker also covers `remainder check could not run`: that run is refused at the same point for the same reason, it may not close the issue over a partial delivery, and no crash happened."
    },
    {
      "id": "dev-produced-no-changes",
      "kind": "dev_produced_no_changes",
      "signal": false,
      "clauses": [
        [
          "[dev-produced-no-changes]"
        ],
        [
          "dev_produced_no_changes"
        ]
      ],
      "why": "A NARROWER premature turn end (#202), so it MUST be matched first: the scheduler wraps every KindNoOp gate reason into a `premature turn end:` string, which means the generic rule below would swallow this kind on every text-classified path and only the gate path would ever report it."
    },
    {
      "id": "dev-worktree-unchanged",
      "kind": "dev_worktree_unchanged",
      "signal": false,
      "clauses": [
        [
          "[dev-worktree-unchanged]"
        ],
        [
          "dev_worktree_unchanged"
        ]
      ],
      "why": "feature-dev ended with the stage workspace byte-identical to its fingerprint at dispatch while planning-N.json lists files to change (#3533). A leftover diff from an earlier attempt satisfies every 'is some work present?' check, so #3510's 31 s do-nothing run was booked a success. Agent class: the stage claimed success over planned work it did not do. Matched beside dev-produced-no-changes, ahead of the generic premature-turn-end and subagent-crash rules that the scheduler's wrappers would otherwise hand it to."
    },
    {
      "id": "dev-handoff-missing",
      "kind": "dev_handoff_missing",
      "signal": false,
      "clauses": [
        [
          "[dev-handoff-missing]"
        ],
        [
          "dev_handoff_missing"
        ]
      ],
      "why": "The inverse kind (#223), matched here for the same reason and with the same urgency: its gate reason is embedded in exactly the `premature turn end:` wrapper on some paths. The distinction is what tells a triager whether there is anything on disk worth saving."
    },
    {
      "id": "dev-step-cap-reached",
      "kind": "dev_step_cap_reached",
      "signal": false,
      "clauses": [
        [
          "[dev-step-cap-reached]"
        ],
        [
          "dev_step_cap_reached"
        ]
      ],
      "why": "feature-dev ran as bounded sub-sessions (#1651) and used every session its bound allows — the plan's unchecked-task count when the stage started, never more than the hard cap — with plan tasks still unchecked. The work so far is on disk and a retry resumes from the next unchecked task, so it must not read as dev_produced_no_changes or as a crash. Its only producer is the step loop's own marker."
    },
    {
      "id": "dev-step-progress-unproven",
      "kind": "dev_step_progress_unproven",
      "signal": false,
      "clauses": [
        [
          "[dev-step-progress-unproven]"
        ],
        [
          "dev_step_progress_unproven"
        ]
      ],
      "why": "The feature-dev step loop (#1651) could not fingerprint the work tree (git failed on it) around a sub-session that checked no plan task, so it cannot tell a step that changed files from one that changed nothing; it stops rather than count the step as progress. Environment class: the worktree is the fault, not the model or the issue, and the earlier steps' work is on disk. It must not read as dev_produced_no_changes, which it has not shown, or as subagent_crash, which git's own `exit status` text would otherwise match. Its only producer is the step loop's own marker."
    },
    {
      "id": "git-transport-auth-failed",
      "kind": "git_transport_auth_failed",
      "signal": false,
      "clauses": [
        [
          "[push-auth-failed]"
        ],
        [
          "invalid auth method"
        ],
        [
          "permission denied (publickey"
        ],
        [
          "could not read username"
        ],
        [
          "could not read password"
        ],
        [
          "invalid username or password"
        ],
        [
          "authentication failed for"
        ],
        [
          "authentication required"
        ],
        [
          "ssh: unable to authenticate"
        ],
        [
          "bad credentials"
        ],
        [
          "http 401"
        ],
        [
          "401 unauthorized"
        ]
      ],
      "why": "A git or forge transport refused the credentials the machine offered (#878) — environment class, and the one thing on this ladder that no rerun, no stronger model and no better plan can clear. PLACED ABOVE premature-turn-end DELIBERATELY, and that position is the whole fix: the post-condition site composes its reason as `\u003cfirst cause\u003e — then \u003cpost-condition symptom\u003e` (#878's first half), so the string carries `invalid auth method` AND `exited 0 but did not write expected output context` — a clause of premature-turn-end. Matching is over the whole joined string, so whichever rule sits earlier takes it, and the observed run booked a credential-less epic-branch push as an agent that ended its turn on a promise. terminal_kind is what the V2 run record carries and what recovery routing and the retro path consume, so that misattribution teaches the learning loop the stage under-performed when the machine was simply not authenticated. TERMS ARE THE TRANSPORT'S OWN WORDING, matching the git-auth spellings orchestrator.permissionPhrases already acts on so the escalation gate and the recorded kind agree on the same evidence: go-git's `invalid auth method` (transport.ErrInvalidAuthMethod, what it returns for an *http.BasicAuth against an SSH remote — #593), ssh's `permission denied (publickey`, git's credential-prompt failures, and the forge API's `bad credentials`. THE TERMS ARE A DELIBERATE SUBSET OF permissionPhrases, NOT A COPY OF IT, and the difference is not an oversight — the two lists answer different questions at different costs. The gate asks \"could a stronger model possibly fix this?\" and pays one skipped retry for a false yes, matching PER LINE against a curated classifier. This ladder asks \"what is this failure CALLED?\", matches the WHOLE joined string, is first-match-wins, and sits above sixteen other rules — so a term here that appears in someone else's failure prose silently retitles their failure. Every spelling that is unambiguous at that price is present, including `authentication required`, `http 401` and `401 unauthorized` (a 401 is a credential refusal and nothing else; the written forms are used because the bare code appears in issue numbers and temp paths, the same trap that made permissionPhrases spell them out). FOUR SPELLINGS FROM THAT LIST ARE DELIBERATELY ABSENT, each pinned by a corpus row that would go red. Bare `permission denied`: corpus row permission-denied-negative-eacces pins a filesystem EACCES as unmatched, and the permission-denied rule below already refuses that literal for the same reason — so this rule takes only the `(publickey` form, which no filesystem error carries. Bare `authentication failed`: corpus row git-transport-auth-negative-bare-authentication-failed pins a MODEL adapter's own logged-out text, a different remedy — hence the narrowed `authentication failed for`, git's own wording. Bare `unauthorized`/`forbidden` and the 403 forms: 403 is GitHub's THROTTLE code as much as its refusal code, so `403 forbidden; browser_session limit exceeded` is corpus row boundary-negative-left-edge-session-limit, expected unmatched, and would be stolen. A run whose only evidence is a bare 403 therefore still books validation_error while the gate still declines to escalate it: that divergence is the conservative answer on both sides, not a gap — the gate's wrong answer costs a retry, this rule's wrong answer mislabels someone else's failure. BELOW adapter-auth-failed (#312) on purpose: that is the MODEL adapter refusing to launch, a different remedy from a git remote refusing a key, and it must keep its signal:true reaction. signal:false like its neighbours: this is a RECORD-attribution rule, and the fleet's reaction to a credential fault is unchanged by it. The bracketed `[push-auth-failed]` literal (#2742) is stamped by `nightgauge git push-branch` when it exits 4 and carried into the slot error by verifyPostValidateState, so a refused feature-validate push is classified by its terminal marker rather than by whichever earlier log line (a pre-push `Result: BLOCKED` summary) a free-text rule would otherwise reach first."
    },
    {
      "id": "premature-turn-end",
      "kind": "premature_turn_end",
      "signal": false,
      "clauses": [
        [
          "premature turn end"
        ],
        [
          "premature_turn_end"
        ],
        [
          "exited 0 but did not write expected output context"
        ]
      ],
      "why": "The stage exited 0 but produced no state change (#74) — the agent ended its turn on a promise. Two structural producers: the gate hook stamps `premature turn end:` on a gates.KindNoOp result, and validateStageOutput (#2870) emits `exited 0 but did not write expected output context` when the context file is missing entirely. That check only runs on exit-0 paths, so the phrase always means this failure mode (it previously bucketed into validation_error)."
    },
    {
      "id": "worktree-uncommitted",
      "kind": "worktree_uncommitted",
      "signal": false,
      "clauses": [
        [
          "worktree_uncommitted"
        ],
        [
          "stop_hook_uncommitted"
        ]
      ],
      "why": "The scheduler auto-recovered uncommitted work into a recovery commit (#3542) — a failure whose WORK SURVIVED. `stop_hook_uncommitted` is the forward-compatible alias for a stop-hook kill marker carrying the same meaning. Above the generic exit/stall rules so they cannot shadow it."
    },
    {
      "id": "budget-ceiling-hit",
      "kind": "budget_ceiling_hit",
      "signal": false,
      "clauses": [
        [
          "budget_ceiling_hit"
        ],
        [
          "pipeline budget ceiling"
        ]
      ],
      "why": "USD-based pipeline budget ceiling kill (#3542). MUST precede the token-based budget rule: `PIPELINE BUDGET CEILING` lowercased CONTAINS `budget ceiling`, so the later rule would otherwise claim it and report the wrong ceiling. The SDK mirror had these two the wrong way round while carrying a comment saying they must be in this order (#306)."
    },
    {
      "id": "runaway-progress",
      "kind": "runaway_progress",
      "signal": false,
      "clauses": [
        [
          "[runaway-progress-exceeded]"
        ],
        [
          "runaway-progress-exceeded"
        ],
        [
          "exitSignalSource",
          "runaway-progress"
        ]
      ],
      "why": "Progress-based runaway kill (#3783). Recovers like a stall (backoff, no lifetime-cap increment) but keeps its own kind so the monitor's false-positive rate stays measurable. Above the runaway-ceiling and stall rules."
    },
    {
      "id": "runaway-ceiling",
      "kind": "stall_kill",
      "signal": false,
      "clauses": [
        [
          "[runaway-ceiling-exceeded]"
        ],
        [
          "runaway-ceiling-exceeded"
        ],
        [
          "runaway cost ceiling exceeded"
        ]
      ],
      "why": "Runaway-ceiling kill (#3508) — a safety rail, not the operator's spending decision, so it recovers like a stall rather than a budget stop. MUST precede cost-cap-exceeded so the two ceilings do not swap recoveries."
    },
    {
      "id": "cost-cap-exceeded",
      "kind": "budget_exceeded",
      "signal": false,
      "clauses": [
        [
          "[cost-cap-exceeded]"
        ],
        [
          "cost-cap-exceeded"
        ],
        [
          "cost cap exceeded"
        ]
      ],
      "why": "A cost-cap kill is budget_exceeded even though the underlying TS kill path is stall-shaped (an idle SIGTERM on a polling tick), so it must be claimed before the stall rules — otherwise a run that deliberately spent its cap is retried as a transient stall and spends it again (#3002/#3207)."
    },
    {
      "id": "zombie-run",
      "kind": "stall_kill",
      "signal": false,
      "clauses": [
        [
          "stage-no-output-timeout"
        ]
      ],
      "why": "Zombie-run guard (#252). `[stage-no-output-timeout]` is the first-output watchdog killing a stage that never produced any session output; its producer is HeadlessOrchestrator. It is transient-stall shaped: retry with backoff is the right recovery and it should not count against the lifetime failure cap. This row carried a second clause until #470 retired it — #427 had deleted its only producer, so it could no longer match anything."
    },
    {
      "id": "stage-cap-kill",
      "kind": "stage_cap_kill",
      "signal": false,
      "clauses": [
        [
          "[stage-cap-killed]"
        ],
        [
          "exceeded stage_hard_cap"
        ],
        [
          "exceeded stage_time_cap"
        ],
        [
          "[stage-timeout]"
        ]
      ],
      "why": "A stage stopped at `pipeline.stage_hard_caps` or `pipeline.stage_time_caps` (#2812), or at its own stage timeout: `[stage-timeout]` is execution.Manager's notice for that deadline (#2171, #2885). It was working and ran out of time, so it reads differently from an idle kill and recovers exactly like one. MUST precede stall-kill. The clauses are the exact producer wordings, not bare `hard cap`, so an idle kill's stderr tail or report text that merely names a cap stays stall_kill."
    },
    {
      "id": "stall-kill",
      "kind": "stall_kill",
      "signal": false,
      "clauses": [
        [
          "[stall-killed]"
        ],
        [
          "stall-killed"
        ],
        [
          "stall kill threshold"
        ],
        [
          "stalled and killed"
        ],
        [
          "heartbeat stall"
        ],
        [
          "exceeded stall idle threshold"
        ],
        [
          "hard cap"
        ]
      ],
      "why": "Stall-kill markers (#3207) as PipelineBridge writes them into the IPC stage result, plus the auto-mode wordings. All three real phrasings differ by a word, so a matcher written for one leaves the others unclassified — which is exactly what had happened to the SDK mirror, on the most common failure this machine produces (#306)."
    },
    {
      "id": "budget-enforcer",
      "kind": "budget_exceeded",
      "signal": false,
      "clauses": [
        [
          "pipeline_budget_exceeded"
        ],
        [
          "stage_budget_exceeded"
        ],
        [
          "budget exceeded"
        ],
        [
          "budget ceiling"
        ]
      ],
      "why": "Budget-enforcer reasons (internal/orchestrator/budget_enforcer.go BudgetDecision.Reason). `budget ceiling` is intentionally here as well as in budget-ceiling-hit above: this rule is reachable only for text the USD-ceiling rule did not claim."
    },
    {
      "id": "validation-error",
      "kind": "validation_error",
      "signal": false,
      "clauses": [
        [
          "schema validation"
        ],
        [
          "invalid json"
        ],
        [
          "not valid json"
        ],
        [
          "unparseable json"
        ],
        [
          "missing prerequisite"
        ]
      ],
      "why": "Schema / output-validation failures. The `did not write expected output context` phrase deliberately lives in premature-turn-end instead: its only producer, validateStageOutput, runs exclusively on exit-0 paths."
    },
    {
      "id": "no-changes-produced",
      "kind": "no_changes_produced",
      "signal": false,
      "clauses": [
        [
          "[no-changes-produced]"
        ],
        [
          "no_changes_produced"
        ]
      ],
      "why": "pr-create's deterministic fallback confirmed the feature branch has zero commits ahead of base (#317) — genuinely nothing to open a PR for. Deliberately NOT matched on the bare phrase `no commits ahead of`: that phrase also appears in feature-validate's unrelated lost-implementation check, which must keep its organic classification."
    },
    {
      "id": "needs-decomposition",
      "kind": "needs_decomposition",
      "signal": false,
      "clauses": [
        [
          "[needs-decomposition]"
        ],
        [
          "needs_decomposition"
        ]
      ],
      "why": "FeaturePlanningGate found the plan oversized for its issue (#3684): more files than pipeline.size_gate.thresholds.max_planned_files, or an L/XL plan for an XS/S/M issue. It parks before feature-dev, so a retry is never paid for the same plan. The gate's reason opens with the marker."
    },
    {
      "id": "review-cap-reached",
      "kind": "review_cap_reached",
      "signal": false,
      "clauses": [
        [
          "[review-cap-reached]"
        ],
        [
          "review_cap_reached"
        ]
      ],
      "why": "The independent review reached its round cap with findings standing (#2865). Above validation-failed because it is a narrower claim about the same stage: a cap says something about one issue, so it parks instead of halting the repository. Its producers are verifyPostValidateState and the review's own summary."
    },
    {
      "id": "validation-failed",
      "kind": "validation_failed",
      "signal": false,
      "clauses": [
        [
          "[validation-failed]"
        ],
        [
          "validation_failed"
        ]
      ],
      "why": "feature-validate exited 0 but wrote validation_status=\"failed\" and left the code uncommitted for retry (#326) — a real organic implementation failure caught by the pipeline's own gate, not a process death."
    },
    {
      "id": "validation-inconclusive",
      "kind": "validation_inconclusive",
      "signal": false,
      "clauses": [
        [
          "[validation-inconclusive]"
        ],
        [
          "validation_inconclusive"
        ]
      ],
      "why": "feature-validate ran zero tests (#221): the gate learned nothing, usually from an environmental misconfiguration. Kept adjacent to validation-failed because the two validation-status outcomes make opposite claims about the code."
    },
    {
      "id": "branch-forked",
      "kind": "branch_forked",
      "signal": false,
      "clauses": [
        [
          "[branch-forked]"
        ],
        [
          "branch_forked"
        ],
        [
          "non-fast-forward"
        ],
        [
          "push rejected",
          "fetch first"
        ]
      ],
      "why": "The branch forked from its remote (#163). Two entry points, one kind: the Go scheduler's pre-stage fork preflight stamps `[branch-forked]` before the stage spends a token, and a fork that first surfaces at push time is recognised by the skills' `PUSH REJECTED: non-fast-forward` sentence. `non-fast-forward` is enough alone — git emits it for exactly this condition — but `rejected` is not, so it must co-occur with a push. Above the crash fallback, whose `exit ` substring made every retry look like a fresh crash instead of the same unrecoverable fork."
    },
    {
      "id": "commit-orphaned",
      "kind": "commit_orphaned",
      "signal": false,
      "clauses": [
        [
          "[commit-orphaned]"
        ],
        [
          "commit_orphaned"
        ]
      ],
      "why": "A commit stranded on the wrong branch after a SIGKILL bypassed pre_push.go's restore-defer (#266). Emitted by feature-validate's branch-identity guard when HEAD is not on the issue's expected feature branch and self-heal cannot recover it. Unrecoverable by retry."
    },
    {
      "id": "adapter-permission-rejected",
      "kind": "adapter_permission_rejected",
      "signal": false,
      "clauses": [
        [
          "[adapter-permission-rejected]"
        ]
      ],
      "why": "The adapter rejected, by itself, a call to a tool the stage's allowed tools GRANT (#1624, #1631), and the parser (internal/execution/opencode_usage.go) ended the stage's stderr with `[adapter-permission-rejected] tool=\u003cpermission\u003e`. The usual source is an explicit `deny` in the permission map Nightgauge generates (#1638, #1815): the tool is granted but the call is not, such as a read of a `*.env` file, an edit under the skill or binary directory, a destructive bash pattern or a directory outside the allow-list. A `deny` prints no stderr notice, so the parser names the permission from the stream's own rejected `tool_use` event and records a drift marker that says so. The narrower remaining case is an `ask` rule from OpenCode config outside that map, such as a repository's or the user's opencode.json, which opencode auto-rejects headless with an `auto-rejecting` notice on stderr; the generated map itself never holds `ask` (ADR-022 § 9). The rejection parks like every other permission, because a retry would let the model or the issue text loop the issue against a guard that must not be loosened. The next attempt runs under the same rule and is rejected identically, so the kind is parked after one dispatch, not retried, and not charged to the issue. The permission the marker names never changes the kind: it is the model's tool choice. MUST precede permission-denied: that rule is the harness saying `not that way` to a tool the stage was NOT allowed, which a short backoff and a different approach can clear. The parser gives one stage one marker, but a reason can join text from more than one source (a stage's error and its tail, a composed first-cause reason), and where both appear the configuration defect is the one no retry clears, so it names the failure. The marker, not the notice, is matched: the notice's patterns are the model's own tool input, which the parser strips before anything is kept (ADR-022 § 9)."
    },
    {
      "id": "permission-denied",
      "kind": "permission_denied",
      "signal": false,
      "clauses": [
        [
          "[permission-denied]"
        ],
        [
          "permission_denied"
        ],
        [
          "user rejected tool use"
        ],
        [
          "tool_use_result",
          "rejected"
        ]
      ],
      "why": "Harness tool-call denial (#289) — most commonly a stage reaching for a forbidden foreground `sleep` wait loop, surfaced as `tool_use_result: \"User rejected tool use\"`. A denial is the harness saying \"not that way\", not a defect; above the crash fallback, whose `exit ` substring turned one rejected tool call into a permanently killed run and a fleet-wide pause. Deliberately NOT matched on the bare phrase `permission denied`: a filesystem `EACCES: permission denied` is an infrastructure fault with the opposite recovery."
    },
    {
      "id": "stage-context-unreadable",
      "kind": "stage_context_unreadable",
      "signal": false,
      "clauses": [
        [
          "stage_context_unreadable"
        ],
        [
          "stage gate failed: failed to read"
        ],
        [
          "stage gate failed: failed to stat"
        ]
      ],
      "why": "A post-condition gate could not READ a file the stage's contract says it wrote (#1237) — the stage context, planning's plan_file, or gate-metrics.jsonl — for a reason other than absence (EISDIR, ENOTDIR, EACCES). Absence is the no-op path and classifies premature_turn_end; this is a filesystem fault, not a defect in the work. The gate sets the kind structurally; these clauses cover text-classified paths and records written before the sweep. Gated on the scheduler's `stage gate failed:` wrapper so an unrelated stage that merely says `failed to read` keeps its own classification. Above the crash fallback, whose `exit ` substring booked every one of these as a process death."
    },
    {
      "id": "dev-build-verification-missing",
      "kind": "dev_build_verification_missing",
      "signal": false,
      "clauses": [
        [
          "dev_build_verification_missing"
        ],
        [
          "dev context lacks build_verification"
        ]
      ],
      "why": "feature-dev's gate found no build_verification object in the dev context (#1237): the skill skipped the verification step the completion contract requires (#55). The agent's behaviour, not the code's — and not a crash, which is what the `exit ` fallback called it."
    },
    {
      "id": "dev-build-verification-failed",
      "kind": "dev_build_verification_failed",
      "signal": false,
      "clauses": [
        [
          "dev_build_verification_failed"
        ],
        [
          "build_verification.status=failed"
        ]
      ],
      "why": "feature-dev ran its build and recorded status=failed (#1237). An organic implementation failure caught by the pipeline's own gate, in the same family as validation_failed; recording it as subagent_crash sent auto-triage down a crash-recovery path for a fault that never happened."
    },
    {
      "id": "dev-context-stale",
      "kind": "dev_context_stale",
      "signal": false,
      "clauses": [
        [
          "[dev-context-stale]"
        ],
        [
          "dev_context_stale"
        ]
      ],
      "why": "feature-dev's gate found a dev-N.json older than the stage it was judging (#2637): the retry wrote no handoff and inherited the prior attempt's. Parked and not judged on the old contents, so a stale tests_status is never booked as dev_tests_failed. Placed before dev-tests-failed for that reason."
    },
    {
      "id": "dev-tests-failed",
      "kind": "dev_tests_failed",
      "signal": false,
      "clauses": [
        [
          "dev_tests_failed"
        ],
        [
          "dev context records failing tests"
        ]
      ],
      "why": "feature-dev's own test run recorded tests_status.failed \u003e 0 (#1237). Organic, like the build case, and kept apart from it because the two say different things about what to fix."
    },
    {
      "id": "pr-merge-lookup-failed",
      "kind": "pr_merge_lookup_failed",
      "signal": false,
      "clauses": [
        [
          "pr_merge_lookup_failed"
        ],
        [
          "gh pr view failed after retries"
        ]
      ],
      "why": "pr-merge's gate could not establish the PR's state (#1237): `gh pr view` failed or was rate-limited on every attempt AND the local-git fallback found no merge commit. The merge may well have happened — the gate could not see it. Infrastructure, not the code; distinct from pr_merge_unmerged, which is a PR the gate DID see and found open."
    },
    {
      "id": "subagent-crash",
      "kind": "subagent_crash",
      "signal": false,
      "clauses": [
        [
          "subagent crash"
        ],
        [
          "exit "
        ],
        [
          "killed by signal"
        ]
      ],
      "why": "Process death / non-zero exit fallback. Everything specific is matched above because scheduler.SetStageError prefixes almost every stage error with `exit N: `, so this rule can claim any string that reaches it — a rule appended after it would be dead code."
    }
  ],
  "signal_extensions": [
    {
      "id": "session-usage-limit-quota",
      "kind": "rate_limit_quota_exhausted",
      "clauses": [
        [
          "~session limit"
        ],
        [
          "~usage limit"
        ]
      ],
      "why": "THE ONE DELIBERATE RECORD-VS-REACTION DIVERGENCE, restored as data (#3792). A bare Anthropic session/usage-limit line — `You've hit your usage limit · resets 3pm`, `Claude AI usage limit reached|\u003cunix\u003e`, codex's `usage limit reached for this account` — is an environmental quota window, but no RULE above classifies it: the two `usage limit`/`weekly limit` clauses belong to model-unavailable and are gated on a model actually being named, and with no model named the record ladder answers nothing. Go's NotifyComplete then falls back to subagent_crash, which increments LifetimeIssueFailures and feeds the cascade breaker for a window that clears on its own, instead of applyQuotaCooldownLocked + RecordNonFaultOutcome. skillRunner normalises this shape to `[rate-limit-quota-exhausted]` ONLY on the Claude stream-json result-envelope path, so the extension is live defense-in-depth for the plain-text/Codex paths (extractTailError) — which is exactly what ConcurrentPipelineManager's surviving raw-text halt condition says in place. Precedence: the pre-#306 extension ladder evaluated this at position 3, ahead of overloaded / github-network-outage / socket-drop / adapter-auth / architecture-approval; here every signal RULE outranks it instead. That narrowing only affects text carrying BOTH a signal marker and session/usage-limit wording — no producer emits that shape, and in every such case the old ladder's answer contradicted its own record, which is the split #306 removes. Where the record DOES classify the text (a usage limit that names a model → model_unavailable) the extension still fires, because the record ladder marks that rule non-signal: that pair is pinned by corpus rows with expected != expected_signal and is the whole reason this section is declared rather than implied. FIDELITY TO THE ORIGINAL REGEX, EXACTLY. The terms are `~`-prefixed because plain containment is strictly wider than `\\b…\\b` and would also claim `usage limits` / `usage limited` / `session limits` — a global quota cooldown for a validation failure or a GitHub-token message — and the boundary-negative-* corpus rows make deleting the `~` red rather than invisible. One thing is NARROWER than main: `\\s+` was one-or-more whitespace and a literal term is exactly one space, so `usage  limit` and a phrase split across lines (`usage\\nlimit`, which extractTailError produces when it joins the last three non-empty lines) no longer signal. That is disclosed here, in table.go's WordBoundaryRef doc and in docs/FAILURE_TAXONOMY.md, and pinned by boundary-negative-usage-limit-double-space; closing it means a whitespace-run term kind reproduced character-for-character in both interpreters."
    }
  ]
};
