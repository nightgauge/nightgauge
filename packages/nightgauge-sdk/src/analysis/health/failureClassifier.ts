/**
 * Failure Category Classifier
 *
 * Classifies pipeline failure outcomes into one of three categories using
 * heuristic error-text pattern matching. Used by analyzeReliability to
 * apply differential weighting so infrastructure and transient failures
 * don't unfairly depress the health score.
 *
 * Categories:
 *   - infrastructure: Pipeline tooling/runtime failures (schema errors, I/O)
 *   - agent: Transient/recoverable AI-side failures (timeouts, rate limits)
 *   - organic: True implementation failures (the default)
 *
 * @see Issue #1260 - Classify infrastructure vs. organic failures
 * @see docs/FAILURE_TAXONOMY.md for full taxonomy documentation
 */

export type FailureCategory = "infrastructure" | "agent" | "organic";

/**
 * Differential weights for failure categories used in reliability scoring.
 *
 * Infrastructure failures count 5% — they reflect tooling issues, not code quality.
 * Agent failures count 50% — transient but worth tracking.
 * Organic failures count 100% — true implementation failures get full weight.
 */
export const FAILURE_CATEGORY_WEIGHTS: Record<FailureCategory, number> = {
  infrastructure: 0.05,
  agent: 0.5,
  organic: 1.0,
};

/**
 * Classify a pipeline failure by its error text and stage name.
 *
 * Uses case-insensitive substring matching against known error patterns.
 * The default when no pattern matches (or when errorText is absent) is
 * `'organic'` — the conservative choice that penalises unknown failures
 * fully rather than silently excusing them.
 *
 * @param errorText - The error message or stack trace from the failed stage
 * @param _stage    - The pipeline stage name (reserved for future per-stage rules)
 * @returns The failure category
 */
export function classifyFailureCategory(
  errorText: string | undefined,
  _stage: string
): FailureCategory {
  if (!errorText) return "organic";
  const t = errorText.toLowerCase();

  // Premature turn end (#74): the agent ended its turn on a promise with no
  // state change. Agent-class by definition — and matched BEFORE the
  // infrastructure block because the embedded gate reason usually names the
  // missing context file, which would otherwise bucket this as
  // infrastructure (0.05) and hide an agent behavior failure (0.5).
  //
  // dev_produced_no_changes (#202) rides the same branch: it is a narrower
  // premature turn end (feature-dev delegated the work into a worktree the
  // pipeline never reads) and carries the same `agent` weight. Its marker is
  // listed explicitly rather than relying on the "premature turn end" wrapper,
  // so the classification survives any caller that records only the gate
  // reason.
  if (
    t.includes("premature turn end") ||
    t.includes("premature_turn_end") ||
    t.includes("[dev-produced-no-changes]") ||
    t.includes("dev_produced_no_changes") ||
    t.includes("[dev-worktree-unchanged]") ||
    t.includes("dev_worktree_unchanged") ||
    t.includes("[dev-handoff-missing]") ||
    t.includes("dev_handoff_missing") ||
    // Leaving the assigned worktree is the stage's own behavior, not the
    // environment and not the issue's code (#230).
    t.includes("[stage:worktree-containment]") ||
    t.includes("containment_breach") ||
    t.includes("exited 0 but did not write expected output context")
  ) {
    return "agent";
  }

  // Infrastructure: pipeline tooling/runtime failures
  if (
    t.includes("schema validation") ||
    t.includes("pre-condition failed") ||
    t.includes("context file") ||
    t.includes("enoent") ||
    t.includes("eacces") ||
    t.includes("eperm") ||
    t.includes("invalid json") ||
    t.includes("not valid json") ||
    t.includes("unparseable json") ||
    t.includes("extension lifecycle") ||
    t.includes("failed to read") ||
    t.includes("cannot read") ||
    t.includes("pipeline state") ||
    // Stage cost cap kill (Issue #3002): pipeline guardrail firing, not a
    // code defect. Treated as infrastructure so cap-triggered terminations
    // do not depress the reliability score.
    t.includes("[cost-cap-exceeded]") ||
    t.includes("cost cap exceeded") ||
    // Baseline-CI gate deferral (Issue #3004): the pipeline correctly held
    // an issue because `main`'s recent CI runs of a referenced workflow are
    // failing. Deferral is not a failure — it is a controlled hold. Counted
    // as infrastructure (0.05 weight) so the pause appears in trends without
    // tanking the reliability score.
    t.includes("[baseline-ci-deferred]") ||
    t.includes("baseline ci deferred") ||
    t.includes("baseline-ci red") ||
    // Native blockedBy deferral (Issue #231): issue-pickup correctly held an
    // issue because it has an OPEN native `blockedBy` dependency (blocker's PR
    // not merged). Deferral is not a failure — it is a controlled hold, auto-
    // resumed when the blockers close. Counted as infrastructure (0.05 weight)
    // so the pause appears in trends without tanking the reliability score.
    t.includes("[blocked-dependency]") ||
    t.includes("blocked by open dependency") ||
    // Adapter auth pre-flight failure (Issue #312): the pipeline-start auth
    // gate refused to launch (probe timed out under a burst, or the adapter
    // CLI is logged out). Environmental — a probe starvation or a credential
    // state, not the issue's code — so it counts at the 0.05 infrastructure
    // weight rather than depressing reliability like an organic failure.
    // Matched before the "timeout"/"api error" agent block so a timed-out
    // probe still lands here. Issue #312.
    t.includes("[adapter-auth-failed]") ||
    t.includes("adapter_auth_failed") ||
    // Anthropic API transport drop (#4002, wording widened in #227). Matched
    // here for the same reason as adapter-auth above: the bare `api error`
    // pattern in the agent block below would otherwise claim it, scoring an
    // Anthropic socket drop at the 0.5 agent weight instead of 0.05
    // infrastructure. A dropped connection is not the agent's behavior — the
    // run had no say in it — and letting it depress the agent reliability
    // score makes the dogfooding metric describe Anthropic's uptime rather
    // than the pipeline's.
    t.includes("api_connection_lost") ||
    // #3941: Claude Code's permission-check outage is the harness's, not the agent's.
    t.includes("harness_permission_check_unavailable") ||
    t.includes("[harness-permission-check-unavailable]") ||
    (t.includes("api error") && t.includes("connection closed"))
  ) {
    return "infrastructure";
  }

  // No changes produced (Issue #317): pr-create's deterministic create
  // fallback confirmed the feature branch has zero commits ahead of base —
  // genuinely nothing to open a PR for (e.g. a human-only `owner-action`
  // issue dispatched before the exclusion existed). This is a planning/scope
  // failure — the dispatcher's responsibility — not a pipeline tooling/
  // runtime defect, so it does NOT belong in the infrastructure bucket
  // (0.05). Weighted `agent` (0.5), the same bucket as premature_turn_end:
  // both are "the run ended without producing state", attributable to the
  // run's own behavior rather than the environment, but not a full-weight
  // organic implementation bug. Matched BEFORE the agent timeout/rate-limit
  // block below (no overlap expected, but keeps ordering consistent with the
  // Go classifier).
  if (t.includes("[no-changes-produced]") || t.includes("no_changes_produced")) {
    return "agent";
  }

  // Branch forked from its remote (#163). Infrastructure (0.05), not organic:
  // the dominant cause is the pipeline's own kill path leaving a pushed commit
  // on origin that nothing tracks, and the other observed cause is an operator
  // pushing to a pipeline-owned branch. Neither says anything about the quality
  // of the implementation the run produced — charging it full organic weight
  // would depress reliability for a tooling defect. Matched before the agent
  // block so a push rejection is never read as a transient API condition.
  if (
    t.includes("[branch-forked]") ||
    t.includes("branch_forked") ||
    t.includes("non-fast-forward")
  ) {
    return "infrastructure";
  }

  // Agent: transient/recoverable AI-side failures
  if (
    t.includes("timeout") ||
    t.includes("etimedout") ||
    t.includes("rate limit") ||
    t.includes("503") ||
    t.includes("502") ||
    t.includes("504") ||
    t.includes("context exhausted") ||
    t.includes("token limit") ||
    t.includes("maximum context") ||
    t.includes("api error") ||
    t.includes("overloaded") ||
    // Stall-killed: subagent exceeded time threshold (Issue #2871)
    t.includes("stall kill threshold") ||
    t.includes("stalled and killed") ||
    t.includes("heartbeat stall") ||
    // Stall-killed after adaptive retry exhausted (Issue #3005). The first
    // stall already consumed its rewind slot; a second stall is terminal but
    // the underlying cause is still agent-class.
    t.includes("stall-killed-after-retry") ||
    // Stopped at the stage's runtime cap (#2812): stall-class by recovery.
    t.includes("[stage-cap-killed]") ||
    t.includes("stage-cap-killed-after-retry")
  ) {
    return "agent";
  }

  // Default: organic (implementation failure — full weight). Both
  // subagent_crash and validation_failed (#326) rely on this fallthrough
  // rather than a dedicated block above — neither's marker text collides
  // with the infrastructure/agent buckets, and organic full weight is
  // exactly the taxonomy classification both kinds require.
  return "organic";
}

/**
 * Terminal failure kinds — what aborted the pipeline run (Issue #3001).
 *
 * Independent of `FailureCategory` (which buckets failures by responsibility
 * for weighted reliability scoring). The terminal kind answers "what stopped
 * the run"; the category answers "who/what is to blame".
 *
 * Mirrors the Zod `TerminalFailureKindSchema` in
 * `packages/nightgauge/src/schemas/executionHistory.ts`.
 */
export type TerminalFailureKind =
  | "stall_kill"
  | "stage_cap_kill" // #2812/#2885 — stopped at a stage cap or stage timeout; recovers like stall_kill
  | "host_slept" // Issue #3136 — the host slept >60 s during the failed stage; recovers like stall_kill
  | "budget_exceeded"
  | "validation_error"
  | "subagent_crash"
  // Declared-but-unmatched, mirroring Go: set structurally (a gate override),
  // never derived from error text, so classifyTerminalKind has no matcher.
  | "orchestrator_crash"
  | "network_unavailable" // Issue #3296
  | "stream_idle_timeout" // Issue #3398
  | "rate_limit_quota_exhausted" // Issue #3386
  | "worktree_uncommitted" // Issue #3542 — failure recovered, work preserved
  | "budget_ceiling_hit" // Issue #3542 — USD pipeline ceiling tripped
  | "issue_closed" // Issue #3661 — issue already closed when pipeline started (non-failure)
  | "api_overloaded" // Issue #3835 — Anthropic 529 "Overloaded"; transient, retried without queue pause
  | "github_quota_low" // Issue #3896 — GitHub API quota below headroom at pipeline-start; transient, cooldown until reset
  | "model_stream_stalled" // Issue #2176 — model request never answered past the endpoint's header/chunk timeout; transient, retried without queue pause
  | "api_connection_lost" // Issue #4002 — Anthropic API transport drop (socket close / DNS blip); transient, retried without queue pause
  | "harness_permission_check_unavailable" // Issue #3941 — Claude Code auto-mode permission check outage; transient, retried without queue pause
  | "github_network_outage" // Issue #4002 — api.github.com unreachable at pipeline-start; transient, short global cooldown
  | "github_rate_limited" // Issue #1391 — GitHub throttled a `gh` call mid-stage (secondary rate limit / emptied primary bucket / 429); transient, short per-issue backoff, no global cooldown
  | "model_unavailable" // Issue #42 — API rejected the selected model (not on plan / unknown / model usage cap); triggers tier-downgrade fallback
  | "git_transport_auth_failed" // Issue #878 — a git or forge transport refused the credentials the machine offered (`invalid auth method` from go-git against an SSH remote, `Permission denied (publickey)`, `could not read Username` with prompts disabled, `Bad credentials` from the forge API). Environment class: no rerun, stronger model or better plan clears it. Matched ABOVE premature_turn_end because the post-condition site composes `<first cause> — then <symptom>` and the symptom phrase is a premature-turn-end clause
  | "premature_turn_end" // Issue #74 — stage exited 0 but its gate reported no state change (agent ended its turn on a promise)
  | "dev_produced_no_changes" // Issue #202 — feature-dev's gate found the stage workspace empty (clean tree, branch level with base) despite a truthful dev context; the work landed where the pipeline never reads
  | "containment_breach" // Issue #230 — the write-containment check (#129) found the stage wrote into a repository it does not own; it exits 0 and reports success, so nothing else marks it failed
  | "dev_handoff_missing" // Issue #223 — the inverse of the above: the dev context is absent or empty and git finds the changed files right there; the stage did the work and ended without writing its handoff, so the work must be preserved rather than re-derived
  | "dev_step_cap_reached" // Issue #1651 — feature-dev ran as bounded sub-sessions and spent its session bound with plan tasks still unchecked; the finished steps' work is on disk and a retry resumes from the next unchecked task
  | "dev_worktree_unchanged" // Issue #3533 — feature-dev ended with the stage workspace byte-identical to its start while the plan lists files to change; a leftover diff from an earlier attempt no longer books a do-nothing run as success
  | "dev_step_progress_unproven" // Issue #1651 — the feature-dev step loop could not fingerprint the work tree around a sub-session that checked no plan task, so it could not prove the step made progress and stopped; environment class, the earlier steps' work is on disk
  | "adapter_auth_failed" // Issue #312 — adapter auth pre-flight failed (probe timed out after retry, or definitively logged out); retryable infra
  | "no_changes_produced" // Issue #317 — pr-create's deterministic fallback confirmed zero commits ahead of base; genuinely nothing to open a PR for (e.g. a dispatched human-only issue)
  | "resume_no_op" // Issue #2878 — a run that resumed at pr-merge found the PR already merged, did no work and left the issue open; one issue is parked, the repository keeps dispatching
  | "needs_decomposition" // Issue #3684 — the planning gate found the plan too large for its issue (more files than max_planned_files, or an L/XL plan for an XS/S/M issue); the issue parks before feature-dev
  | "review_cap_reached" // Issue #2865 — the independent review reached its round cap with findings standing; one issue is parked, the repository keeps dispatching, and the work stays uncommitted in the run's worktree
  | "validation_failed" // Issue #326 — feature-validate honestly failed its quality gates (validation_status="failed"); organic implementation failure, not a subagent crash
  | "branch_forked" // Issue #163 — the run's branch diverged from its remote (killed mid-push, or an operator pushed to it); every push is rejected non-fast-forward and no retry clears it
  | "runaway_progress" // Issue #3783 — the progress-based runaway monitor fired; treated like stall_kill (30m backoff, no lifetime-cap increment)
  | "merge_conflict" // Issue #2841 — conflict recovery could not land a merge-queue conflict
  | "merge_queue_enqueue_failed" // Issue #2729 — pr-merge's enqueue still failed after transient retries
  | "merge_queue_infra_failed" // Issue #3198 — the merge group failed before the build or test ran on every re-enqueue; the PR needs no change
  | "merge_queue_base_failed" // Issue #3979 — the merge group failed in a check that also failed without the PR; the PR needs no change
  | "pr_merge_unmerged" // Issue #3691 — pr-merge's session exited cleanly but the PR was not actually merged
  | "blocked_dependency" // Issue #305 — the autonomous scheduler dispatched an issue whose blockedBy dependencies are still open; a non-failure deferral
  | "architecture_approval_required" // Issue #4098/#4222 — the architecture-approval gate halted the run before feature-dev for a human-owned decision
  | "not_pipeline_actionable" // Issue #1241 — a stage DECLARED the issue's deliverable is not producible by any pipeline lap (counsel sign-off, an operator-only credential, a human decision); not a failure and not a deferral, so the issue is labelled owner-action and left parked rather than retried
  | "partial_remainder_met" // Issue #3160 — every remaining criterion of a partial delivery verifies on the base branch; the re-admit is held for a human to close the issue, not dispatched
  | "out_of_scope_blocked" // Issue #2895 — a stage stopped correctly on out-of-scope work and recorded the blocked finding; non-fault, no backoff, no lifetime-cap increment; clearing the finding re-admits it
  | "blocked_outcome_hold" // Issue #2551 — a stage-declared BLOCKED outcome misread as an environmental quota failure; held for that one issue, no retry, no global cooldown
  | "validation_inconclusive" // Issue #221 — feature-validate's unit-test tier ran but executed zero tests; usually an environmental misconfiguration
  // Declared-but-unmatched, mirroring Go: set by the recovery action from
  // structured evidence, never derived from error text, so
  // classifyTerminalKind has no matcher for it either.
  | "operator_stop" // Issue #1487 — the SCHEDULER killed the stage: an operator pressed Stop, or a cancel tore the run down. Derived from execution.Manager's own Cancelled flag and the scheduler's stopRequested, never from error text — a SIGTERM'd process exits 143 with its own last words, which say nothing about why it died. Exempt from the per-issue lifetime failure cap and from the cascading-failures breaker: a kill the scheduler itself issued is never the issue's fault
  | "abandoned_commit" // Issue #191 — a stage committed valid, unmerged work but was killed/crashed before pr-create ran
  | "commit_orphaned" // Issue #266 — a killed stage's commit landed on the wrong branch (a stray temp-pre-push-<n> left by a SIGKILL bypassing the pre-push restore-defer) and feature-validate's branch-identity self-heal could not recover it; unrecoverable by retry
  | "commit_contract_halt" // Issue #3873 — the orchestrator halted feature-validate on the #1608 commit contract (implementation lost, or the deterministic backstop commit failed); retryable fault, not held
  | "permission_denied" // Issue #289 — the harness denied a tool call outright (commonly a foreground `sleep` wait loop, reported as "User rejected tool use"). A denial is the harness saying "not that way", not a defect: the stage had turns left and could pick another approach. Routed like adapter_auth_failed — short backoff, board → Ready, no lifetime-cap increment, no cascade feed, no pause — but bounded by a max-attempt cap so a stage that keeps reaching for the same denied pattern stops re-dispatching
  // Gate-sourced kinds from the #1237 sweep: every KindFail site in the stage
  // gates now classifies itself instead of falling through the prose ladder to
  // subagent_crash.
  | "stage_context_unreadable" // Issue #1237 — a gate could not read a file the stage's contract says it wrote (context, plan_file, gate-metrics.jsonl) for a reason other than absence; filesystem fault, not the work
  | "dev_build_verification_missing" // Issue #1237 — feature-dev's context has no build_verification object: the skill skipped the verification step the completion contract requires (#55)
  | "dev_build_verification_failed" // Issue #1237 — feature-dev ran its build and recorded status=failed; organic implementation failure
  | "dev_context_stale" // Issue #2637 — feature-dev's gate found a prior attempt's dev context; parked, not judged on it
  | "dev_tests_failed" // Issue #1237 — feature-dev's own test run recorded failures; organic implementation failure
  | "pr_merge_lookup_failed" // Issue #1237 — pr-merge's gate could not establish the PR's state (gh failed on every attempt and local git found no merge commit); infrastructure
  // Parked kinds (#1631): the next attempt on the same model and adapter
  // meets the same condition, so there is no retry, no lifetime-cap
  // increment, no cascade feed, and the entry is held for an operator.
  | "context_window_exceeded" // Issue #1631 — the prompt outgrew the context the model server has the model loaded with; classified only from the adapter's own failed-request line (`AI_APICallError: …`), never from model text. Not an agent failure; parked with remediation until re-route (#1645) and decomposition (#1655) land
  | "adapter_permission_rejected" // Issue #1631 — the adapter auto-rejected a tool the stage's allowed tools grant (#1624's `[adapter-permission-rejected]` marker): an `ask` rule from OpenCode's own `.env` read guard or a repository's or the user's opencode.json, the same kind whatever tool it names. Distinct from permission_denied, which retries
  | "provider_billing" // Issue #3761 — the model provider rejected the stage for billing (`[provider-billing]`, `billing_error`); parked until credit is added or auth switched, excluded from the calibration corpus
  | "gate_plugin_missing" // Issue #2723 — a bundled build's Claude stage did not load the Nightgauge plugin exactly once (`[gate-plugin-missing]`); parked and excluded from the calibration corpus
  | "environment_halt" // Issue #101 — a project-declared preflight.environment check failed in Phase 0 (`[environment-halt]`); the operator's environment, not the code; parked and excluded from the calibration corpus
  | "adapter_provider_no_route" // Issue #3305 — OpenCode 2.x reported error type provider.no-route: the provider config routes no model by the dispatched -m; parked
  | "adapter_provider_transport" // Issue #3305 — OpenCode 2.x reported provider.transport (a refused or dropped connection), stopped past the retry bound or as a terminal error; retryable
  | "adapter_provider_error" // Issue #3305 — any other provider.* error type OpenCode 2.x reported, such as provider.internal retried past the bound; retryable
  | "bin_tamper" // Issue #3688 — an OpenCode stage changed its own copy of the nightgauge binary (`[bin-tamper]`); its output is discarded and the issue parks
  | "adapter_incompatible"; // Issue #1631 — the adapter's binary cannot serve the dispatch (below the compat floor or unreadable; #1627; a newer version is never refused); install a build at or above the floor

/**
 * Every `TerminalFailureKind` union member, in declaration order. TS union
 * types have no runtime representation, so this array is the enumerable
 * source the parity test diffs against Go's `TerminalKind*` constants.
 */
export const ALL_TERMINAL_FAILURE_KINDS: readonly TerminalFailureKind[] = [
  "stall_kill",
  "stage_cap_kill", // #2812/#2885 — stopped at a stage cap or stage timeout; recovers like stall_kill
  "host_slept", // Issue #3136 — the host slept >60 s during the failed stage; recovers like stall_kill
  "budget_exceeded",
  "validation_error",
  "subagent_crash",
  "orchestrator_crash",
  "network_unavailable",
  "stream_idle_timeout",
  "rate_limit_quota_exhausted",
  "worktree_uncommitted",
  "budget_ceiling_hit",
  "issue_closed",
  "api_overloaded",
  "github_quota_low",
  "api_connection_lost",
  "harness_permission_check_unavailable",
  "model_stream_stalled",
  "github_network_outage",
  "github_rate_limited",
  "model_unavailable",
  "git_transport_auth_failed",
  "premature_turn_end",
  "dev_produced_no_changes",
  "containment_breach",
  "dev_handoff_missing",
  "dev_step_cap_reached",
  "dev_worktree_unchanged",
  "dev_step_progress_unproven",
  "adapter_auth_failed",
  "no_changes_produced",
  "review_cap_reached",
  "needs_decomposition",
  "resume_no_op",
  "validation_failed",
  "branch_forked",
  "runaway_progress",
  "merge_conflict",
  "merge_queue_enqueue_failed",
  "merge_queue_infra_failed",
  "merge_queue_base_failed",
  "pr_merge_unmerged",
  "blocked_dependency",
  "architecture_approval_required",
  "validation_inconclusive",
  "not_pipeline_actionable",
  "blocked_outcome_hold",
  "out_of_scope_blocked",
  "partial_remainder_met",
  "operator_stop",
  "abandoned_commit",
  "commit_orphaned",
  "commit_contract_halt",
  "permission_denied",
  "stage_context_unreadable",
  "dev_build_verification_missing",
  "dev_build_verification_failed",
  "dev_context_stale",
  "dev_tests_failed",
  "pr_merge_lookup_failed",
  "context_window_exceeded",
  "adapter_permission_rejected",
  "environment_halt",
  "gate_plugin_missing",
  "provider_billing",
  "adapter_provider_no_route",
  "adapter_provider_transport",
  "adapter_provider_error",
  "bin_tamper",
  "adapter_incompatible",
];

/**
 * TERMINAL-KIND CLASSIFICATION lives in ./terminalKind.ts (#306).
 *
 * It used to live below this line, and that was the defect round 3's review
 * found twice: the no-literals guard could only fence a WINDOW of this file, so
 * a marker declared above the window — or a branch added to an entry point
 * below it — was invisible to every suite while the fleet reacted to a kind the
 * run record did not carry. The interpreter is now a module whose ENTIRE
 * contents are scanned against an explicit literal allowlist, which is only
 * possible because `classifyFailureCategory` above (a different taxonomy, with
 * a hundred literals of its own) is not in it.
 *
 * `TerminalFailureKind` and `ALL_TERMINAL_FAILURE_KINDS` stay here: they are the
 * kind VOCABULARY, diffed against Go's `TerminalKind*` constants by
 * failureClassifier.parity.test.ts (#229), and they match nothing.
 */
