package orchestrator

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/intelligence/failure"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/internal/terminalkind"
)

// OutcomeTypeBlocked is the run outcome_type for a run that shipped a reviewable
// PR but could not merge because of a required-check / branch-ruleset config
// that no pipeline retry can clear — a human must change repo config. It mirrors
// the TS blockedTerminalState → "blocked" classification (#190) so both
// orchestration paths agree, and it is a first-class, needs-human outcome rather
// than a generic "failure" on the dashboard.
const OutcomeTypeBlocked = "blocked"

// OutcomeTypeDeferred is the run outcome_type for a dispatched issue whose
// blockedBy dependencies were still open when the pipeline picked it up. A
// deferral is NOT a failure — the issue is simply not ready yet — so it books
// as a non-failure "cancelled" run carrying this outcome_type rather than a
// generic failure, keeping the dashboard honest and leaving the issue eligible
// for a later tick once its blocker closes. Issue #305. A run held at any stage
// for a provider-key funding decision books the same way (#4245).
const OutcomeTypeDeferred = "deferred"

// BlockedDependencyMarker opens a deferral's text. ClassifyTerminalKind maps it
// to blocked_dependency, and the extension mirrors it as
// BLOCKED_DEPENDENCY_MARKER (utils/failureComment.ts).
const BlockedDependencyMarker = "[blocked-dependency]"

// OutcomeTypeAwaitingApproval is the run outcome_type for a run the
// architecture-approval gate halted. The pause is a deliberate human hold, not
// a failure, so the run books as "cancelled" with this outcome_type. Unlike a
// deferral the record keeps terminal_failure_kind, because the hold logic reads
// it from the latest run record. Issue #2756.
const OutcomeTypeAwaitingApproval = "awaiting_approval"

// OutcomeTypeIssueClosed is the run outcome_type for a run that stopped
// because its issue was already closed (#3081). Nothing failed: the work is
// done or was withdrawn, so the run books as a "cancelled" skip, never as a
// failed run in the dashboard's or exit-records' failure totals.
const OutcomeTypeIssueClosed = "issue_closed"

// OutcomeTypeNoOp is the run outcome_type for a partial-delivery re-run booked
// a no-op (#3487). It books as "cancelled" and keeps its terminal kind,
// not_pipeline_actionable, which parks the issue and holds it for a human.
// The kind alone never selects it: see ApplyPartialNoOpOutcome.
const OutcomeTypeNoOp = "no_op"

// OutcomeTypeOperatorStopped is the run outcome_type for a run an operator
// stopped (#1848): an operator Stop, a cancel that tore the run down, or a
// pr-merge hand-back interrupted by an admission stop. Nothing about the issue
// failed, so the run books as "cancelled" and never enters failure totals. The
// terminal kind stays operator_stop. It is deliberately NOT a
// IsNonFailureTerminalKind kind: that predicate also decides the live
// pipeline_done success flag, and an interrupted run did not succeed.
const OutcomeTypeOperatorStopped = "operator_stopped"

// UnclassifiedFailureReason is the failure detail EnsureFailureAttribution
// writes when a failed run left neither a stage error nor a terminal kind
// (#1848). It is a visible classifier gap, never a silent blank.
const UnclassifiedFailureReason = "unclassified failure: no stage error recorded"

// UnknownFailureStage is the failure_stage EnsureFailureAttribution writes
// when a failed run's runtime names no current stage (#1848).
const UnknownFailureStage = "unknown"

// RunOutcomeFailed is the V2 run record's failed outcome value.
const RunOutcomeFailed = "failed"

// RunOutcomeCancelled is the V2 run record's cancelled outcome value.
const RunOutcomeCancelled = "cancelled"

// SignalSourceOperator is the stage exit record's signal_source for a stage
// the operator stopped, when the producer named no delivering closure (#1848).
const SignalSourceOperator = "operator"

// EnsureFailureAttribution guarantees that a failed run record names its
// failure stage (failure_stage) and its reason (terminal_failure_detail)
// (#1848). A run booked failed with both empty leaves nothing to triage. An
// empty stage is filled from fallbackStage (the runtime's current stage), else
// "unknown"; an empty reason from fallbackReason (the stage's error), then the
// terminal kind, then UnclassifiedFailureReason. A record whose outcome is not
// "failed" is left untouched. Both run-record writers call it after
// ApplyNonFailureOutcome, which is what lets an operator stop leave as
// "cancelled" without a failure attribution.
func EnsureFailureAttribution(rec *state.V2RunRecord, fallbackStage, fallbackReason string) {
	if rec == nil || rec.Outcome != RunOutcomeFailed {
		return
	}
	if rec.FailureStage == "" {
		rec.FailureStage = fallbackStage
		if rec.FailureStage == "" {
			rec.FailureStage = UnknownFailureStage
		}
	}
	if rec.TerminalFailureDetail == "" {
		switch {
		case fallbackReason != "":
			rec.TerminalFailureDetail = fallbackReason
		case rec.TerminalFailureKind != "":
			rec.TerminalFailureDetail = rec.TerminalFailureKind
		default:
			rec.TerminalFailureDetail = UnclassifiedFailureReason
		}
	}
}

// IsNonFailureTerminalKind reports whether a terminal kind is not a failure —
// a deliberate human hold (#2756) or a stop on an already-closed issue (#3081)
// — so every surface (run record, run state, live pipeline_done event) books
// it the same way.
func IsNonFailureTerminalKind(kind string) bool {
	return kind == TerminalKindArchitectureApprovalRequired || kind == TerminalKindIssueClosed
}

// ApplyNonFailureOutcome rewrites a built run record whose terminal kind is a
// non-failure into outcome "cancelled" with a distinct outcome_type:
// awaiting_approval for a human hold (#2756), issue_closed for a skip on a
// closed issue (#3081). The terminal kind and detail are retained, except for a
// blocked-dependency deferral (#305), which has neither. Every other
// record is left untouched. Both run-record writers call it after
// BuildV2Record so the local history and the telemetry push agree.
func ApplyNonFailureOutcome(rec *state.V2RunRecord) {
	if rec == nil {
		return
	}
	switch rec.TerminalFailureKind {
	case TerminalKindArchitectureApprovalRequired:
		rec.OutcomeType = OutcomeTypeAwaitingApproval
	case TerminalKindIssueClosed:
		rec.OutcomeType = OutcomeTypeIssueClosed
	case TerminalKindOperatorStop:
		rec.OutcomeType = OutcomeTypeOperatorStopped
	case TerminalKindBlockedDependency:
		rec.OutcomeType = OutcomeTypeDeferred
		rec.TerminalFailureKind, rec.TerminalFailureDetail = "", ""
	default:
		return
	}
	rec.Outcome = RunOutcomeCancelled
}

// ApplyPartialNoOpOutcome books a run record as a partial-delivery no-op
// (#3487): outcome "cancelled", outcome_type no_op, kind and detail retained.
// Both run-record writers call it after ApplyNonFailureOutcome, only when the
// booking's structured flag is set; any other not_pipeline_actionable record
// stays a failure record.
func ApplyPartialNoOpOutcome(rec *state.V2RunRecord) {
	if rec == nil || rec.TerminalFailureKind != TerminalKindNotPipelineActionable {
		return
	}
	rec.Outcome = RunOutcomeCancelled
	rec.OutcomeType = OutcomeTypeNoOp
}

// Terminal failure kinds — what aborted the pipeline run (Issue #3001).
//
// Independent of state.GateResult / failure_category which classify failures by
// responsibility for weighted reliability scoring. Terminal kind = "what
// stopped the run", failure_category = "who is to blame for reliability".
//
// Mirrors TS TerminalFailureKindSchema in
// packages/nightgauge/src/schemas/executionHistory.ts.
const (
	TerminalKindStallKill = "stall_kill"
	// TerminalKindOperatorStop is set when the SCHEDULER killed the stage —
	// an operator pressed Stop, or a cancel tore the run down — rather than
	// the stage failing. The process takes SIGTERM and exits 143 with no
	// classifiable error text of its own, so before #1487 it was recorded as a
	// bare `pipeline_failure`: it charged the issue a lifetime failure and fed
	// the cascading-failures breaker. Two stages killed by one Stop, plus one
	// unrelated failure, tripped the fleet breaker and took two issues to 1/2
	// for the crime of being in flight when a human pressed a button.
	//
	// It is derived structurally and never from error text — the two
	// predicates are execution.Manager's own `Cancelled` (a CLI that traps
	// SIGTERM and exits 0 is otherwise indistinguishable from success, #564)
	// and the scheduler's `stopRequested`. Neither is a string a
	// terminalkind rule could match, which is why this kind is absent from
	// internal/terminalkind/table.json alongside the other declared-but-
	// unmatched kinds.
	//
	// Exempt from the lifetime failure cap and from the cascade breaker: a
	// kill the scheduler itself issued is never the issue's fault.
	TerminalKindOperatorStop       = "operator_stop"
	TerminalKindBudgetExceeded     = "budget_exceeded"
	TerminalKindValidationError    = "validation_error"
	TerminalKindSubagentCrash      = "subagent_crash"
	TerminalKindOrchestratorCrash  = "orchestrator_crash"
	TerminalKindNetworkUnavailable = "network_unavailable" // Issue #3296
	// TerminalKindStreamIdleTimeout is set when the Anthropic API closes a
	// streaming response mid-flight while the agent is actively producing
	// tokens (Issue #3398). The CLI surfaces this as
	// `API Error: Stream idle timeout - partial response received`. Distinct
	// from stall_kill (where the agent is silent and the harness's idle
	// watchdog fires) and from network_unavailable (where connectivity is
	// lost). The cause is environmental — typically observed when the user's
	// 5-hour rate-limit bucket is depleted with overage rejected
	// (`out_of_credits`). Treat as a transient infra failure: do NOT count
	// toward the lifetime failure cap and use a backoff long enough to clear
	// the rate-limit window.
	TerminalKindStreamIdleTimeout = "stream_idle_timeout"
	// TerminalKindRateLimitQuotaExhausted is the silent sibling of
	// stream_idle_timeout (Issue #3386). Pre-fix, an idle stall fired
	// whenever the agent's next API turn blocked waiting for the Anthropic
	// rate-limit bucket to reset (overage rejected, `out_of_credits`).
	// Visually identical to a true stall_kill, but the agent isn't wedged —
	// the API is. Detected by the TS skillRunner when its idle watchdog
	// fires AND the last observed rate_limit_event indicated quota
	// exhaustion; surfaced in the kill marker as
	// `[rate-limit-quota-exhausted]`. Routes through the same retry policy
	// as stream_idle_timeout: 1-hour backoff, no lifetime-cap increment,
	// preserved worktree.
	//
	// The kind is believed only when it describes the stage's OWN adapter
	// error. A stage that reached a verdict (BLOCKED, not-pipeline-actionable)
	// and quotes another tool's usage-limit text as evidence did not hit the
	// Anthropic quota, so DemoteEnvironmentalKindForOutcome strips the kind
	// before it can reach the global cooldown (#2551).
	TerminalKindRateLimitQuotaExhausted = "rate_limit_quota_exhausted"
	// TerminalKindWorktreeUncommitted is set when a stage fails or is killed
	// but the worktree contained uncommitted work that was successfully
	// auto-recovered into a recovery commit. This is a recoverable condition
	// — the work was preserved; the pipeline can re-run from the next stage.
	// Does NOT increment LifetimeIssueFailures and does NOT revert board
	// status. Issue #3542.
	TerminalKindWorktreeUncommitted = "worktree_uncommitted"
	// TerminalKindBudgetCeiling is set when the USD-based pipeline budget
	// ceiling fires and kills a running stage. Distinct from
	// TerminalKindBudgetExceeded (the token-based safety-rails ceiling). Does
	// NOT increment LifetimeIssueFailures — the cost was real spend, not a
	// code defect — and does NOT revert board status. Issue #3542.
	TerminalKindBudgetCeiling = "budget_ceiling_hit"
	// TerminalKindIssueClosed is set when issue-pickup detects the issue is
	// already CLOSED before any AI stages run. This is a recoverable,
	// non-failure state — the issue was likely closed by the pipeline itself
	// (verify-and-close) and the autonomous re-admit path picked it up due to
	// a GitHub read-after-write race. Does NOT increment LifetimeIssueFailures.
	// Board status moves to Done (not Ready) since the issue is genuinely
	// closed. Does NOT pause autonomous. Issue #3661.
	TerminalKindIssueClosed = "issue_closed"
	// TerminalKindPrMergeUnmerged is set when the pr-merge stage's Claude
	// session exited cleanly (exit_code=0, stage marker says "ok") but the
	// PR was not actually merged — the agent gave up on RALPH or hit a real
	// blocker without surfacing it explicitly. The TS-side post-pipeline
	// diagnostic in HeadlessOrchestrator.diagnosePrMergeBlocker classifies
	// the actual blocker (ci_failures / merge_conflict / review_required /
	// pr_closed_without_merge / agent_gave_up) and stamps the error text
	// with `[pr-merge-unmerged:<blocker>]`. Recoverable: does NOT increment
	// LifetimeIssueFailures (the work product is partially shipped — a PR
	// exists) and does NOT pause autonomous: the issue moves to In review with
	// a card and the queue continues. Issue #3691. Also set when pr-merge stops after a fix
	// hand-back with `auto-fix-exhausted: ci-wait-timeout` or
	// `auto-fix-exhausted: dirty-merge-state` (#4471), or because a PR that is
	// only behind its base could not be updated: `dirty-merge-state: BEHIND`,
	// `base-kept-moving:` or `branch-update-failed:` (#4473).
	TerminalKindPrMergeUnmerged = "pr_merge_unmerged"
	// TerminalKindMergeConflict is set when conflict recovery could not land a
	// merge-queue conflict (#2841). Unlike pr_merge_unmerged it halts: the
	// operator must resolve the named files. A conflict recovery handles never
	// reaches this kind, so only an unresolved one charges the lifetime cap.
	TerminalKindMergeConflict = "merge_conflict"
	// TerminalKindMergeQueueEnqueueFailed is set when pr-merge's enqueue still
	// failed after its transient-error retries (#2729). The PR is green and
	// unmerged, so it is routed like TerminalKindPrMergeUnmerged (non-fault,
	// sidelined to In review), and the in-review reconcile moves a CLEAN, green
	// PR with this kind back to Ready.
	TerminalKindMergeQueueEnqueueFailed = "merge_queue_enqueue_failed"
	// TerminalKindMergeQueueInfraFailed is set when the merge group kept
	// failing in a job step before the repository's own checks ran, through
	// every re-enqueue (#3198). An upstream outage, not the PR: routed exactly
	// like TerminalKindMergeQueueEnqueueFailed (non-fault, In review, and the
	// in-review reconcile returns a CLEAN, green PR to Ready).
	TerminalKindMergeQueueInfraFailed = "merge_queue_infra_failed"
	// TerminalKindMergeQueueBaseFailed is set when a merge-group job failed in
	// one of the repository's own checks and the same job and step also failed
	// in another run without the PR, a default-branch push or another PR's
	// merge group (#3979). The base is red, not the PR: routed like
	// TerminalKindMergeQueueInfraFailed (non-fault, In review, no model
	// escalation, no recovery rewind), but never re-admitted automatically,
	// which would re-enqueue onto a base that is still red. The parked card's
	// Retry merge sets FailedItem.RetryMerge, and the in-review reconcile then
	// re-admits the CLEAN, green PR once.
	TerminalKindMergeQueueBaseFailed = "merge_queue_base_failed"
	// TerminalKindRunawayProgress is set when the progress-based runaway
	// monitor fires: the stage made no new forward-progress signal for the
	// configured window. Same recovery path as stall_kill (30m backoff, no
	// lifetime-cap increment, board→Ready). Issue #3783.
	TerminalKindRunawayProgress = "runaway_progress"
	// TerminalKindStageCapKill is set when a stage is stopped at
	// pipeline.stage_hard_caps, pipeline.stage_time_caps or its own stage
	// timeout (`[stage-timeout]`, #2885). Same recovery as
	// stall_kill, through terminalkind.IsStallShapedKill, but the stage reached
	// a limit rather than going idle, so the two are counted apart. Issue #2812.
	TerminalKindStageCapKill = "stage_cap_kill"
	// TerminalKindHostSlept is set when a stage failed and the host slept for
	// more than HostSleepThreshold during it: its wall-clock span exceeded its
	// monotonic (awake) span. Whatever limit expired, it expired while the
	// host slept, so the run is infrastructure, not a defect of the issue:
	// stall_kill's recovery (backoff, no lifetime-cap increment, board back to
	// Ready, no repo halt). The verdict is structured runtime state
	// (RuntimeState.StageHostSlept, #3158); the HostSleptMarker the scheduler
	// writes into the stage error is display-only for the Go failure charge.
	// Issue #3136.
	TerminalKindHostSlept = "host_slept"
	// TerminalKindApiOverloaded is set when the Anthropic API returns a 529
	// "Overloaded" response — the service was momentarily at capacity. Surfaced
	// by the Claude CLI as a result envelope with `is_error:true` and the
	// message `API Error: Overloaded`. This is a TRANSIENT infrastructure
	// failure: nothing is wrong in our code or the issue, and it clears on its
	// own within minutes. Treated like stream_idle_timeout — short backoff, no
	// lifetime-cap increment, board→Ready, and NO queue pause — so a brief
	// capacity blip can't halt the whole autonomous queue and page the operator.
	// Unlike rate-limit-quota-exhausted it does NOT apply a global cooldown
	// (overload ≠ depleted bucket). Issue #3835 (WS4).
	TerminalKindApiOverloaded = "api_overloaded"
	// TerminalKindGitHubQuotaLow is set when the pipeline-start preflight
	// refuses to launch because the GitHub REST/GraphQL API rate-limit bucket
	// is below the headroom needed for one run. This is the GitHub-API sibling
	// of TerminalKindRateLimitQuotaExhausted (which is the Anthropic bucket):
	// environmental, not a code or issue defect, and the bucket resets within
	// the hour. Emitted by HeadlessOrchestrator.preCheckAuth as
	// `[pipeline-start-failure] github-quota-low (... resetInSec=N)`. Routed
	// like the Anthropic quota path: per-issue backoff, a GLOBAL cooldown until
	// the bucket resets so other Ready items don't keep dispatching into the
	// same exhausted quota, no lifetime-cap increment, board → Ready. Issue #3896.
	TerminalKindGitHubQuotaLow = "github_quota_low"
	// TerminalKindApiConnectionLost is set when the Anthropic API transport
	// drops mid-stage — the Claude CLI surfaces it as a result envelope with
	// `is_error:true` and a message like `API Error: The socket connection
	// was closed unexpectedly` (also "socket hang up" and DNS/conn-reset
	// variants during a local network blip). TRANSIENT infrastructure
	// failure, the transport sibling of TerminalKindApiOverloaded: same
	// recovery — short backoff, no lifetime-cap increment, board → Ready,
	// NO queue pause. A seconds-long Wi-Fi/DNS blip must not halt the
	// autonomous queue and page the operator. Issue #4002.
	TerminalKindApiConnectionLost = "api_connection_lost"
	// TerminalKindHarnessPermissionCheckUnavailable is set when Claude Code's
	// auto-mode permission check was briefly unavailable: the harness refused
	// tool calls and ended on an is_error result envelope whose `errors` array
	// carries `[auto_mode_unchecked] ...`. A harness outage, not an agent
	// fault, so it is recovered like api_connection_lost: short escalating
	// backoff, no lifetime-cap increment, board → Ready, no queue pause.
	// Issue #3941.
	TerminalKindHarnessPermissionCheckUnavailable = "harness_permission_check_unavailable"
	// TerminalKindModelStreamStalled is set when execution.Manager's
	// idle-stream watchdog stops a stage whose model request went silent past
	// its endpoint's header/chunk timeout while no tool ran (#2176). Distinct
	// from stall_kill, a stage that stopped emitting while tools ran. The
	// model server answers a fresh request, so it is retried like
	// api_connection_lost: short escalating backoff, no lifetime-cap
	// increment, no queue pause.
	TerminalKindModelStreamStalled = "model_stream_stalled"
	// TerminalKindGitHubNetworkOutage is set when the pipeline-start
	// preflight cannot reach api.github.com at all (`gh auth status` exits
	// non-zero with a connectivity error — DNS down, no route). The
	// connectivity sibling of TerminalKindGitHubQuotaLow: environmental and
	// transient. Pre-fix this was misreported as github-auth-failed ("Run
	// `gh auth login`") even though auth was fine. Routed with a SHORT
	// GLOBAL dispatch cooldown (an outage affects every repo equally; there
	// is no published reset time), per-issue backoff, no lifetime-cap
	// increment, board → Ready, no pause. Emitted by
	// HeadlessOrchestrator.preCheckAuth as
	// `[pipeline-start-failure] github-network-outage`. Issue #4002.
	TerminalKindGitHubNetworkOutage = "github_network_outage"
	// TerminalKindGitHubRateLimited is set when GITHUB ITSELF throttled a `gh`
	// call MID-STAGE: a secondary rate limit ("You have exceeded a secondary
	// rate limit", "was submitted too quickly"), a primary bucket emptying
	// during the run ("API rate limit exceeded for user ID"), or a 429. The
	// vendor-CLI sibling of TerminalKindGitHubQuotaLow, which is Nightgauge's
	// OWN pipeline-start preflight marker and therefore a different producer
	// describing the same underlying condition.
	//
	// Before #1391 every one of those wordings matched no rule and fell to
	// TerminalKindSubagentCrash — a LIFETIME kind — so the pipeline abandoned a
	// run that a short backoff would have recovered, incremented
	// LifetimeIssueFailures, and fed the cascade breaker for a window that
	// clears on its own.
	//
	// Routed with api_overloaded / api_connection_lost rather than with
	// github_quota_low: that branch reads a reset time off the live PRIMARY
	// bucket tracker and applies a GLOBAL cooldown to it, which is the wrong
	// clock here — the primary bucket can be full while a secondary throttle is
	// active, and a secondary limit publishes no reset at all. So: short
	// exponential per-issue backoff, NO global cooldown, no lifetime-cap
	// increment, no queue pause, board → Ready, capped consecutive attempts.
	// Issue #1391.
	TerminalKindGitHubRateLimited = "github_rate_limited"
	// TerminalKindModelUnavailable is set when the Anthropic API REJECTS the
	// selected model rather than failing transiently (#42): unknown/invalid
	// model ID (HTTP 404 `not_found_error` with message `model: <id>`), a
	// model not offered on the current plan, or a model-specific usage cap
	// (e.g. Fable on Claude Code Max plans, Opus weekly caps). Distinct from
	// api_overloaded / rate_limit_quota_exhausted — those are transient and
	// retried on the SAME model with backoff; this kind means retrying the
	// same model cannot succeed, so it triggers the tier-downgrade fallback
	// instead (RetryEngine.EvaluateDowngrade: fable → opus → sonnet → haiku,
	// sticky for the remainder of the run).
	TerminalKindModelUnavailable = "model_unavailable"
	// TerminalKindPrematureTurnEnd is set when a stage's session exits
	// cleanly (exit_code=0) but its post-condition gate reports
	// gates.KindNoOp — the skill ended its turn without producing the
	// stage's expected output (missing/empty context file, no branch, no
	// state change). This is the "ending a turn on a promise" failure mode
	// (#74): the model narrates intent or asks an implicit question instead
	// of doing the work, then stops. Detected structurally via the
	// stage-gate framework, never by text heuristics on the final message.
	// Exception: pr-merge's no-op keeps the richer
	// TerminalKindPrMergeUnmerged classification (#3691) — its matcher runs
	// first in ClassifyTerminalKind. Agent-class for weighted reliability
	// scoring (the behavior is the agent's, not the environment's).
	TerminalKindPrematureTurnEnd = "premature_turn_end"
	// TerminalKindGitTransportAuthFailed is set when a git or forge transport
	// refused the credentials the machine offered — `invalid auth method` from
	// go-git against an SSH remote, `Permission denied (publickey)` from ssh,
	// `could not read Username` when the CLI has no credential helper and
	// prompts are disabled, `Bad credentials` from the forge API. Environment
	// class: nothing in the issue, the plan or the model produced it and
	// nothing any of them can do will clear it.
	//
	// It exists because the failure had no name (#878). The observed run died
	// on a credential-less epic-branch push, and every mechanism downstream saw
	// only what it could observe locally: the post-condition check saw a
	// missing output context and booked validation_error, and the classifier
	// saw the retained symptom phrase and answered premature_turn_end — the
	// kind for an agent that ended its turn on a promise. `terminal_kind` is
	// what the V2 run record carries and what recovery routing and the retro
	// path key on, so booking a credential fault as agent behaviour is corpus
	// poisoning: it teaches the learning loop that the stage under-performed
	// when the machine was simply not authenticated.
	//
	// Distinct from TerminalKindAdapterAuthFailed (the MODEL adapter is logged
	// out, refused at pipeline start) and from TerminalKindPermissionDenied
	// (#289, the harness denied a tool call). Those two are about who refused;
	// this one is the git/forge remote. Matched above premature-turn-end
	// because the composed post-condition reason contains BOTH spellings and
	// the earlier rule takes the whole string.
	TerminalKindGitTransportAuthFailed = "git_transport_auth_failed"
	// TerminalKindDevProducedNoChanges is set when feature-dev's gate finds the
	// stage workspace empty — clean working tree, branch level with its base —
	// while the dev context reports files changed. A narrower, better-named
	// TerminalKindPrematureTurnEnd: the gate's Kind is still KindNoOp, but the
	// verdict names WHAT was missing instead of only that something was.
	//
	// Distinct from TerminalKindNoChangesProduced, which means the opposite in
	// a way that matters for triage: that kind says the issue genuinely had no
	// code to write (a dispatch-eligibility gap — a human-only task was
	// dispatched, and producing nothing was correct). This kind says the issue
	// had work, the stage did it, and the pipeline cannot see it. Bucketing
	// #202 as no_changes_produced would have read as "nothing to do here" for
	// a run that spent 31 minutes writing five files.
	//
	// Classified `agent` (0.5 weight) alongside premature_turn_end: this is
	// the stage's own turn-ending/delegation behavior, not the environment and
	// not the issue. Issue #202.
	TerminalKindDevProducedNoChanges = "dev_produced_no_changes"

	// TerminalKindDevWorktreeUnchanged: feature-dev ended with the stage
	// workspace byte-identical to its fingerprint at dispatch while
	// planning-N.json lists files to create or modify. Distinct from
	// DevProducedNoChanges, which asks whether ANY work is present: a leftover
	// diff from an earlier attempt satisfies that and still booked a 31 s
	// do-nothing run as success (#3510). Classified `agent`. Issue #3533.
	TerminalKindDevWorktreeUnchanged = "dev_worktree_unchanged"

	// TerminalKindDevStepCapReached: feature-dev ran as bounded sub-sessions
	// (#1651) and spent its session bound — the unchecked-task count it
	// started with, never more than the hard cap — with plan tasks still
	// unchecked. The finished steps' work is on disk; a retry of the stage
	// re-reads the plan and resumes from the next unchecked task. Distinct
	// from DevProducedNoChanges: this stage did produce work.
	TerminalKindDevStepCapReached = "dev_step_cap_reached"

	// TerminalKindDevStepProgressUnproven: a feature-dev sub-session (#1651)
	// could not be shown to have made progress because the work tree could
	// not be fingerprinted (git failed on it), before or after the session.
	// Environment class: the worktree, not the model or the issue. As with
	// DevStepCapReached, the earlier steps' work is on disk.
	TerminalKindDevStepProgressUnproven = "dev_step_progress_unproven"
	// TerminalKindDevHandoffMissing is the exact inverse of
	// DevProducedNoChanges: the dev context is absent or reports nothing, and
	// git finds the changed files sitting in the stage workspace. The stage did
	// the work and ended before writing its handoff.
	//
	// Kept distinct because the recovery is opposite. DevProducedNoChanges
	// means there is nothing to salvage and a retry must redo the work.
	// This kind means the work EXISTS: it has to be committed to the branch
	// before anything sweeps the worktree, and a retry must build on it. In
	// #221 the two were conflated — the gate reported "dev context records zero
	// file changes" over a tree holding 206 insertions across 7 files plus a
	// new package, and the halt card told the operator the stage had produced
	// nothing. One worktree sweep from destroying $7.40 of passing code.
	//
	// Classified `agent` (0.5 weight) alongside premature_turn_end: ending a
	// turn without writing the handoff is the stage's own behavior. Issue #223.
	TerminalKindDevHandoffMissing = "dev_handoff_missing"
	// TerminalKindContainmentBreach is set when the write-containment check
	// (#129) finds a stage wrote into a repository it does not own. The stage
	// exits 0 and reports success — it did work, just not where the pipeline
	// can use it — so nothing else in the chain marks it failed.
	//
	// #230: this had no kind at all. The breach forced success=false in
	// skillRunner and stopped there, so the record carried an empty
	// terminal_kind, the Action Center card read `blocker: "unclassified"`,
	// and the operator was never told which repository had been written into —
	// while a manifest on disk named the repo, every escaped path, and a
	// restorable patch. One breach reached an issue's lifetime failure cap and
	// halted the fleet with no actionable reason.
	//
	// Classified `agent` (0.5 weight) alongside premature_turn_end and
	// dev_handoff_missing: leaving the assigned worktree is the stage's own
	// behavior, not the environment and not the issue.
	TerminalKindContainmentBreach = "containment_breach"
	// TerminalKindBlockedDependency is set when the autonomous scheduler
	// dispatches an issue whose blockedBy dependencies are still OPEN — the
	// pipeline defers the run at pickup, before any AI stage. This is a
	// NON-FAILURE deferral, not a crash: the issue simply isn't ready yet.
	// Does NOT increment LifetimeIssueFailures, does NOT feed the cascade
	// circuit breaker, and does NOT pause autonomous. The issue stays ELIGIBLE
	// (board → Ready, modest per-issue backoff to avoid hot-looping) so the
	// blocker-close requeue re-dispatches it once the blocker closes. Booked as
	// a "cancelled" run with outcome_type "deferred" (see OutcomeTypeDeferred).
	// Also set when any stage, earlier ones done or not, waits on a provider-key
	// funding decision (#4245); its answer or the plan's reset re-dispatches it.
	// The TS layer stamps the failure text with the `[blocked-dependency]`
	// marker. Issue #305.
	TerminalKindBlockedDependency = "blocked_dependency"
	// TerminalKindAdapterAuthFailed is set when the pipeline-start adapter auth
	// gate refuses to launch: an adapter's `claude auth status` probe either
	// timed out after a retry (transient starvation — several cold probes fired
	// concurrently after an autonomous restart and lost the CPU race, though
	// auth was fine) or came back definitively logged out. Environmental /
	// credential state, NOT a subagent process death — pre-fix this bucketed
	// into subagent_crash, so three burst false-negatives paused the queue and
	// fed the cascade breaker as real crashes. Routed like the other transient
	// infra kinds: short per-issue backoff, board → Ready, NO LifetimeIssueFailures
	// increment, NO cascade feed, NO pause. Emitted by
	// HeadlessOrchestrator's adapter-auth gate with the `[adapter-auth-failed]`
	// marker embedded in the failure text; the timeout vs logged-out distinction
	// is carried in the human-readable reason. Issue #312.
	TerminalKindAdapterAuthFailed = "adapter_auth_failed"
	// TerminalKindNoChangesProduced is set when pr-create's post-condition gate
	// and the deterministic create fallback both agree there is genuinely
	// nothing to open a PR for: the feature branch has zero commits ahead of
	// base and the working tree has no source changes. Pre-fix this bucketed
	// into subagent_crash — a dispatch-eligibility gap (#317) let a human-only
	// issue (labeled `owner-action`: work only an operator can do, e.g.
	// rotating a cloud credential) run the full pipeline through
	// feature-validate, which CORRECTLY produced zero commits, and then failed
	// at pr-create with "nothing to commit". That is not a process crash — the
	// model did exactly the right thing (write no code for a task with no code
	// to write); the defect was dispatching it at all. Emitted by
	// HeadlessOrchestrator's deterministic create-fallback with the
	// `[no-changes-produced]` marker embedded in the failure text (mirrors the
	// `[adapter-auth-failed]` / `[blocked-dependency]` marker pattern — no
	// other stable substring in the gate/fallback text is specific enough:
	// "pr context file missing" also covers a genuine crash-before-write, and
	// "no commits ahead of" also appears in feature-validate's DIFFERENT
	// lost-implementation check, which must stay a real defect). Classified
	// `agent` (0.5 weight, not `infrastructure`'s 0.05): this is a planning/
	// scope failure — the dispatcher's responsibility, analogous to
	// TerminalKindPrematureTurnEnd's "agent ended its turn on a promise"
	// bucket — not a pipeline tooling/runtime defect. Issue #317.
	TerminalKindNoChangesProduced = "no_changes_produced"
	// TerminalKindNotPipelineActionable is set when a stage DECLARES that the
	// issue's deliverable cannot be produced by any pipeline lap — counsel
	// sign-off, a credential only an operator holds, a physical or legal act, a
	// decision reserved to a human. The declaration is structural: a
	// NOT_PIPELINE_ACTIONABLE feedback signal in the stage's own deliverable,
	// never a text reading of its final message.
	//
	// This is NOT a failure and NOT a deferral, and it is worth being precise
	// about why it is neither:
	//
	//   A FAILURE says something went wrong. Nothing did. The stage read the
	//   issue, saw that no code could satisfy it, and said so — which is the
	//   correct behaviour, and the ONLY correct behaviour: the alternative is a
	//   stage that fabricates a docs commit to look productive over a legal
	//   review it is not licensed to perform.
	//
	//   A DEFERRAL (TerminalKindBlockedDependency) says "not yet". This says
	//   "not ever, by this pipeline". A deferral keeps the issue eligible
	//   because a blocker will close; here nothing closes, so keeping it
	//   eligible only guarantees the same discovery next tick, at the same
	//   price. #1241's specimen — the specimen run — a privacy-policy legal
	//   review — spent a planning stage and $0.25 of dev to conclude what its
	//   own issue body said in its first line.
	//
	// Routing therefore matches TerminalKindBranchForked rather than the
	// transient kinds: no LifetimeIssueFailures increment (the issue is not
	// defective and neither is the factory), no cascade-breaker feed, no board
	// revert to Ready, and no retry schedule — nothing should re-dispatch it.
	// The way back in is the human: the extension path applies the
	// `owner-action` label (the DEFAULT sole entry of
	// autonomous.exclude_labels, honoured by the candidate filter since #317),
	// parks the row in Backlog, writes the durable blocked finding, comments on
	// the issue and raises the Action Center card.
	//
	// It does NOT pause the queue. Discovering that one issue was misfiled says
	// nothing about the other work in the repository, and halting the fleet
	// over it is how #1241 was reported in the first place — as an autonomous
	// halt on a dogfood workspace repository whose sole open issue was that legal
	// review.
	TerminalKindNotPipelineActionable = "not_pipeline_actionable"
	// TerminalKindValidationFailed is set when feature-validate honestly fails
	// its quality gates: the skill exits 0 but writes
	// `validation_status: "failed"` (+ an errorCategory) and deliberately
	// leaves the code uncommitted on disk for retry rather than exiting
	// non-zero, delegating the halt decision to the orchestrator. Pre-fix this
	// had no matcher and fell through to the generic subagent_crash fallback
	// (observed in the dogfood workspace) — hiding an honest, organic quality-gate catch
	// behind a label that implies a process crash. This is exactly the
	// scenario docs/FAILURE_TAXONOMY.md already declared "Feature-validate
	// test failure → organic, weight 1.0" for; the taxonomy was right, the
	// classifier just never implemented it. Emitted by
	// HeadlessOrchestrator.verifyPostValidateState with the
	// `[validation-failed]` marker embedded in the failure text (mirrors the
	// `[adapter-auth-failed]` / `[no-changes-produced]` marker pattern).
	// Classified `organic` (1.0 weight, the classifyFailureCategory default —
	// no dedicated category block needed, same as subagent_crash): this is a
	// true implementation failure caught by the pipeline's own quality gate,
	// not a tooling/runtime defect and not a planning/scope failure. Issue
	// #326.
	TerminalKindValidationFailed = "validation_failed"
	// TerminalKindValidationInconclusive is set when feature-validate's unit-
	// test tier RAN but executed zero tests: `validation_status:
	// "inconclusive"` (context-and-board.md Step 6.1, ahead of the
	// failed-tests check so a zero-test run can never fall into `failed` — a
	// suite that ran nothing vacuously "passed" pre-fix). This is usually an
	// environmental misconfiguration (the wrong test command for this repo)
	// rather than a code defect, so unlike TerminalKindValidationFailed it
	// does NOT increment LifetimeIssueFailures and does NOT feed the cascade
	// circuit breaker — same recoverable treatment as
	// TerminalKindWorktreeUncommitted / TerminalKindBudgetCeiling (#3542):
	// fixed backoff, board → Ready so the issue is re-dispatched (a corrected
	// test command, or a subsequent commit that adds tests, resolves it on
	// retry). Emitted by HeadlessOrchestrator.verifyPostValidateState with the
	// `[validation-inconclusive]` marker (mirrors the `[validation-failed]`
	// marker pattern). Issue #221.
	TerminalKindValidationInconclusive = "validation_inconclusive"
	// TerminalKindBranchForked is set when the run's branch and its remote
	// counterpart have diverged: the remote head is not reachable from the
	// local tip, so every push from this worktree is rejected as
	// non-fast-forward. Two causes produce it — a stage killed mid-push that
	// had already pushed, and an operator pushing to a pipeline-owned branch —
	// and neither can be cleared by retrying. Pre-fix it surfaced as a generic
	// stage failure and the run was re-dispatched, regenerating a full
	// implementation (~$25) to reach a guaranteed rejection, once per cycle,
	// until the lifetime failure cap tripped on a condition the pipeline
	// itself created (#163).
	//
	// Emitted by the Go scheduler's pre-stage fork pre-flight (CheckBranchFork)
	// with the `[branch-forked]` marker, and matched on the skills' push-time
	// `PUSH REJECTED: non-fast-forward` sentence so a fork that first surfaces
	// at push time classifies identically. Requires human action (or the
	// post-run orphan reclamation) — the autonomous scheduler neither counts it
	// toward LifetimeIssueFailures nor feeds the cascade breaker with it, and
	// does not re-dispatch: an automatic retry is precisely the loop this kind
	// exists to stop.
	TerminalKindBranchForked = "branch_forked"
	// TerminalKindArchitectureApprovalRequired is set when the architecture-
	// approval gate (#4098/#4222) halts a run BEFORE feature-dev because the
	// issue is a high-impact, human-owned decision: ≥2 trade-off signals or a
	// risk_high routing verdict, with no `approved:architecture` label and no
	// approval file. The gate's own message says "This is NOT a failure" — the
	// pipeline stopped on purpose, exactly as designed.
	//
	// Pre-fix it had no matcher and fell through to the generic
	// subagent_crash fallback, which is wrong three times over: it labelled a
	// deliberate human gate a process death, it counted toward
	// LifetimeIssueFailures, and it reverted the board to Ready so the
	// scheduler re-dispatched into a gate only a human can open. Observed in a
	// production autonomous run: ~$5 and ~13 minutes per attempt to rediscover
	// the same "a human must decide this", with the SECOND attempt due to hit
	// MaxLifetimeFailuresPerIssue and trip the whole scheduler to
	// safety_tripped — a full workspace stop caused by a safety feature
	// working correctly.
	//
	// Routed like TerminalKindPrMergeUnmerged (sideline the issue, not the
	// factory): NO LifetimeIssueFailures increment, NO cascade feed (a human
	// decision point says nothing about the health of the factory), NO pause,
	// and the board moves to "In review" — the truthful state, and what the
	// #4222 handler always claimed happened but never did, because the kind
	// never reached the Go scheduler. Deliberately does NOT revert to Ready:
	// as with TerminalKindBranchForked, an automatic retry is precisely the
	// loop this kind exists to stop. The way back in is human approval (label
	// or approval file), which re-queues the issue.
	TerminalKindArchitectureApprovalRequired = "architecture_approval_required"
	// TerminalKindAbandonedCommit marks a stage killed/crashed after it
	// committed valid, unmerged work but before pr-create ran (#191). Distinct
	// from TerminalKindWorktreeUncommitted (#3542, which covers *uncommitted*
	// work preserved via a recovery commit) — here the work is already a clean
	// commit on the branch; the gap is that nothing created a PR from it. Not
	// derived by ClassifyTerminalKind from error text — it is set by the
	// AbandonedCommitRecoverable recovery action itself when it fires and
	// cannot fully self-heal via the deterministic PRCreateRunner, mirroring
	// how gate-sourced kinds override ResolveTerminalKind.
	TerminalKindAbandonedCommit = "abandoned_commit"
	// TerminalKindCommitOrphaned is the backstop for the specific stranding
	// #266 was filed for: a stage killed (SIGKILL) mid `nightgauge pre-push
	// validate` bypasses pre_push.go's restore-defer (a defer cannot run
	// against SIGKILL), leaving the worktree checked out on a stray
	// `temp-pre-push-<n>` branch. If feature-validate's later commit step then
	// commits without checking which branch it landed on, the commit is valid
	// but sits on a branch nobody expects. Unlike TerminalKindAbandonedCommit
	// (work is on the correct feature branch, just missing a PR), here the
	// commit is on the WRONG branch — self-heal (feedback-and-commit.md Step
	// 5.1) checks out the expected feature branch before committing and is the
	// primary fix; this kind exists for the case self-heal itself cannot
	// recover from (the expected feature branch doesn't exist locally either),
	// where the skill fails loudly rather than silently committing onto the
	// wrong ref. Emitted via the `[commit-orphaned]` marker (mirrors
	// `[branch-forked]` / `[validation-failed]`). Recoverable: does NOT
	// increment LifetimeIssueFailures — the commit is not lost, CleanupWorktree
	// and CleanupLocalBranch's ahead-of-base guard (also added in #266) refuse
	// to delete the branch/worktree holding it, so a human can push it or open
	// a PR by hand.
	TerminalKindCommitOrphaned = "commit_orphaned"

	// TerminalKindCommitContractHalt is the orchestrator's #1608 commit-contract
	// halt on feature-validate: the implementation was lost, or the deterministic
	// backstop commit failed (#3873). It deliberately takes the default fault
	// routing, the same as subagent_crash: no hold, no board-revert skip.
	TerminalKindCommitContractHalt = "commit_contract_halt"

	// TerminalKindPermissionDenied is set when the harness denies a tool call
	// outright — most commonly a stage reaching for a foreground `sleep` wait
	// loop, which the host blocks and reports as `is_error: true,
	// tool_use_result: "User rejected tool use"`. A denial is the harness
	// saying "not that way", not a defect in the work: the stage had turns
	// remaining and could pick a different approach (e.g. a backgrounded
	// command plus its completion notification) on its very next turn. Pre-fix
	// this fell through to the generic subagent_crash fallback, which
	// permanently killed the run, counted toward LifetimeIssueFailures, and
	// tripped haltQueueOnSlotFailure over a single rejected tool call — pausing
	// the whole fleet for a retryable mistake (#289).
	//
	// Routed like TerminalKindAdapterAuthFailed: short backoff, board → Ready,
	// NO LifetimeIssueFailures increment, NO cascade-breaker feed, NO pause —
	// but bounded by permissionDeniedMaxAttempts so a stage that keeps
	// reaching for the same denied pattern eventually stops re-dispatching
	// instead of looping forever. Classified `infrastructure` (harness
	// behavior, not a code or issue defect) in docs/FAILURE_TAXONOMY.md.
	TerminalKindPermissionDenied = "permission_denied"
	// TerminalKindEnvironmentHalt is set when a project-declared
	// preflight.environment check fails in a stage's Phase 0 (#101) and the
	// stage halts on the `[environment-halt]` marker. The operator's local
	// environment is broken, not the code, so the kind PARKS (TerminalKindParks):
	// no escalation, no retry, no LifetimeIssueFailures increment, no
	// cascade-breaker feed, no pause, and a hold released with `nightgauge
	// autonomous clear-failures`. The run is also excluded from the
	// calibration corpus (learning.IsCalibrationExcludedKind).
	TerminalKindEnvironmentHalt = "environment_halt"
	// TerminalKindGatePluginMissing: a bundled build's Claude stage did not load
	// the Nightgauge plugin exactly once, so the stage runner stopped it before
	// any work on the `[gate-plugin-missing]` marker (#2723). The next attempt
	// meets the same install, and the run measured the install, not the model, so
	// it PARKS and records no outcome row, as TerminalKindEnvironmentHalt does.
	// Parking alone raises no card; raiseGatePluginMissing does.
	TerminalKindGatePluginMissing = "gate_plugin_missing"
	// TerminalKindProviderBilling: the model provider rejected the stage for
	// billing (#3761) — Anthropic's `billing_error` / `Credit balance is too low`.
	// Every retry meets the same account until an operator adds credit or
	// switches authentication, and the run measured the account, not the model,
	// so it PARKS and records no outcome row. raiseProviderBilling raises the
	// card that carries the provider's message.
	TerminalKindProviderBilling = "provider_billing"
	// Gate-sourced structured kinds for the KindFail sites that used to emit an
	// empty TerminalKind (#1237). Every one of them fell through
	// ResolveTerminalKind's prose ladder, which has no clause for the
	// scheduler's `stage gate failed: <reason>` wrapper, so the generic `exit `
	// clause booked each honest quality-gate failure as subagent_crash — an
	// infrastructure crash that never happened. The gate now names the failure
	// at the point it detects it; the table rules for these kinds exist only
	// for text-classified paths and historical records. The constants are
	// mirrored in gates/gate.go (import cycle) and pinned equal by
	// TestGateTerminalKindConstantsMirrorOrchestrator.
	//
	// TerminalKindStageContextUnreadable: the gate could not READ a file the
	// stage's contract says it wrote — the stage context (`dev-N.json`,
	// `planning-N.json`, …), the planning stage's `plan_file`, or
	// `gate-metrics.jsonl` — for a reason other than absence (absence is the
	// no-op / premature_turn_end path). EISDIR, ENOTDIR, EACCES: a filesystem
	// or permissions fault, not a defect in the work. Infrastructure.
	TerminalKindStageContextUnreadable = "stage_context_unreadable"
	// TerminalKindDevBuildVerificationMissing: the dev context carries no
	// `build_verification` object at all — the skill skipped the verification
	// step the dev completion contract requires (#55). The agent's behaviour,
	// not the code's.
	TerminalKindDevBuildVerificationMissing = "dev_build_verification_missing"
	// TerminalKindDevBuildVerificationFailed: `build_verification.status` is
	// "failed" — the stage ran the build and it broke. Organic implementation
	// failure caught by the pipeline's own gate.
	TerminalKindDevBuildVerificationFailed = "dev_build_verification_failed"
	// TerminalKindDevTestsFailed: `tests_status.failed` > 0 — the stage's own
	// test run recorded failures. Organic, like the build case.
	TerminalKindDevTestsFailed = "dev_tests_failed"
	// TerminalKindPrMergeLookupFailed: pr-merge's gate could not establish the
	// PR's state — `gh pr view` failed (or was rate-limited) on every attempt
	// AND the local-git fallback found no merge commit. The merge may well have
	// happened; the gate simply could not see it. Infrastructure.
	TerminalKindPrMergeLookupFailed = "pr_merge_lookup_failed"
	// The three kinds below (#1631) are the ones the scheduler PARKS: no
	// retry of any shape, no LifetimeIssueFailures increment, no cascade
	// feed, and a hold only an operator releases (HoldForTerminalKind). Each
	// names a condition the next attempt would meet unchanged — the same
	// prompt against the same context window, the same permission rule, the
	// same binary — and each is a fault of the configuration, not of the
	// issue. TerminalKindParks and TerminalKindRemediation are their one
	// definition; docs/FAILURE_TAXONOMY.md carries the prose. #101 adds
	// TerminalKindEnvironmentHalt to the parked set: a broken local
	// environment is met unchanged by every retry until an operator fixes it.
	//
	// TerminalKindContextWindowExceeded: the prompt outgrew the context the
	// model server has the model loaded with. Classified only from the model
	// request's own failure (opencode's `AI_APICallError: <server message>`),
	// never from model text. Not an agent failure. Re-routing to a model that
	// fits (#1645) and decomposing the issue (#1655) are its recoveries. The
	// scheduler's own pre-dispatch refusals (the context-budget fit check and
	// the capacity check) are classified into it too, and the issue is parked
	// with the remediation.
	TerminalKindContextWindowExceeded = "context_window_exceeded"
	// TerminalKindAdapterPermissionRejected: the adapter rejected a call to a
	// tool the stage's allowed tools grant (#1624's
	// `[adapter-permission-rejected]` marker). The usual source is an
	// explicit `deny` in the permission map Nightgauge generates (#1638,
	// #1815): a `*.env` read, an edit under the skill or binary directory, a
	// destructive bash pattern. A `deny` prints no stderr notice, so the
	// parser names the permission from the stream's rejected tool_use event.
	// The narrower case is an `ask` rule from OpenCode config outside that
	// map, such as a repository's or the user's opencode.json, which opencode
	// auto-rejects headless; the generated map never holds `ask`. Whatever
	// permission the marker names, the kind is the same and parks: a `read` rejection retried would
	// let the model or the issue text that sent it to a secret file loop the
	// issue. Distinct from TerminalKindPermissionDenied, the harness refusing
	// a tool the stage was NOT allowed, which retries.
	TerminalKindAdapterPermissionRejected = "adapter_permission_rejected"
	// TerminalKindAdapterIncompatible: the adapter's binary cannot serve the
	// dispatch — below the compat manifest's floor or unreadable (#1627,
	// ADR-022 § 20; a newer version is never refused). Mirrors
	// adapters.OpenCodeIncompatible, the kind the refusal itself carries.
	TerminalKindAdapterIncompatible = "adapter_incompatible"
	// TerminalKindAdapterProviderNoRoute: OpenCode's provider config routes no
	// model by the dispatched -m (#3305): 2.x ends the run on one error event,
	// error.type `provider.no-route`, exit 1, and the parser writes
	// `[opencode-provider-failure] adapter_provider_no_route`. It parks: the
	// next attempt asks for the same unrouted model. Mirrors
	// adapters.OpenCodeProviderNoRoute.
	TerminalKindAdapterProviderNoRoute = "adapter_provider_no_route"
	// TerminalKindAdapterProviderTransport: the provider endpoint refused or
	// dropped the connection, error.type `provider.transport` (#3305), either
	// as a retry storm the manager stopped past adapters.OpenCodeRetryMaxAttempts
	// or adapters.OpenCodeRetryMaxElapsed, or as a terminal error event. An
	// ordinary retryable failure: a server that comes back answers the next
	// attempt. Mirrors adapters.OpenCodeProviderTransport.
	TerminalKindAdapterProviderTransport = "adapter_provider_transport"
	// TerminalKindAdapterProviderError: any other `provider.*` error.type
	// (#3305), such as `provider.internal` for a provider 500 retried past the
	// bound. Retryable. Mirrors adapters.OpenCodeProviderError.
	TerminalKindAdapterProviderError = "adapter_provider_error"
	// TerminalKindDevContextStale: FeatureDevGate found a dev-N.json older
	// than the feature-dev stage it was judging (#2637) — the retry wrote no
	// handoff and inherited the prior attempt's. Its contents are not this
	// attempt's evidence, so it is never judged on them. It PARKS: the fault
	// is the pipeline's (a stale handoff survived into a retry), not the
	// issue's, so nothing is charged to the lifetime cap or the cascade
	// breaker; and an uncharged retry of a stage that keeps writing nothing
	// would loop with no cap to stop it.
	TerminalKindDevContextStale = "dev_context_stale"
	// TerminalKindReviewCapReached: feature-validate's independent review reached
	// its round cap with findings standing (#2865). It parks: the fault, if any,
	// is one issue's, so it must not stop the repository, and a retry of the same
	// tree buys the same review. The Action Center card lists the findings and
	// says where the work is when the card is raised: the worktree, the issue
	// branch, or nowhere (#3059). It is not
	// TerminalKindNotPipelineActionable, whose claim is that no lap can produce
	// the deliverable and whose path labels the issue owner-action.
	TerminalKindReviewCapReached = "review_cap_reached"
	// TerminalKindNeedsDecomposition: FeaturePlanningGate found the plan too
	// large for its issue (#3684) — more files than
	// pipeline.size_gate.thresholds.max_planned_files, or sized L/XL for an
	// XS/S/M issue. It parks: a retry of the same issue writes the same plan,
	// and the fault is the issue's scope, not the repository's. The autonomous
	// path labels the issue needs-decomposition, comments once and moves it to
	// Backlog.
	TerminalKindNeedsDecomposition = "needs_decomposition"
	// TerminalKindBinTamper: an OpenCode stage's own copy of the nightgauge
	// binary (its NIGHTGAUGE_BIN) changed between the spawn and the reap
	// (#3688, ADR-022 amendment 2026-11-27). The execution manager discards
	// the stage's output and fails it with `[bin-tamper] bin_tamper: ...`. It
	// parks: a stage that rewrote the binary its gates run through wants an
	// operator, and a retry gives the same issue and model the same chance.
	TerminalKindBinTamper = "bin_tamper"
	// TerminalKindResumeNoOp: a run resumed at pr-merge, found the PR
	// already merged, did no work and left the issue open (#2878). A run reports
	// the kind with success and the report parks the issue: Ready was withheld,
	// so no further dispatch would come.
	TerminalKindResumeNoOp = "resume_no_op"
)

// TerminalKindParks reports whether the scheduler parks a failure of this
// kind rather than retrying it (#1631): the in-run model escalation is
// skipped, the autonomous scheduler schedules no retry, charges no lifetime
// failure and feeds no cascade breaker, and HoldForTerminalKind holds the
// entry for an operator.
func TerminalKindParks(kind string) bool {
	switch kind {
	case TerminalKindContextWindowExceeded, TerminalKindAdapterPermissionRejected, TerminalKindAdapterIncompatible,
		TerminalKindAdapterProviderNoRoute, TerminalKindEnvironmentHalt, TerminalKindDevContextStale, TerminalKindGatePluginMissing,
		TerminalKindProviderBilling,
		TerminalKindReviewCapReached, TerminalKindNeedsDecomposition, TerminalKindResumeNoOp, TerminalKindBinTamper:
		return true
	}
	return false
}

// parkedReleaseStep ends every parked kind's remediation. It names
// clear-failures, not `autonomous resume`: a park pauses nothing, so the fleet
// stays running, and Resume and ResumeRepo act only on a pause. Clearing the
// issue's failures releases the hold whatever the fleet's status is.
const parkedReleaseStep = "then release the issue with `nightgauge autonomous clear-failures <owner/repo#N>`"

// TerminalKindRemediation is the operator's next step for a parked kind, ""
// for every other kind. It reaches the failed entry's reason and the log line.
func TerminalKindRemediation(kind string) string {
	switch kind {
	case TerminalKindEnvironmentHalt:
		return "a project-declared preflight.environment check failed, so the local environment is broken, not the code; " +
			"apply the remedy the check names (in the failure text), " + parkedReleaseStep +
			" — a retry meets the same environment"
	case TerminalKindGatePluginMissing:
		return "the stage's Claude process did not load this build's Nightgauge plugin exactly once, so its safety gates " +
			"cannot be trusted; the failure text names the reading. Reinstall the build so its bundled plugin is intact, " +
			"or update Claude Code if it rejected the plugin, " + parkedReleaseStep + " — a retry meets the same install"
	case TerminalKindProviderBilling:
		return "the model provider rejected the stage for billing (the failure text carries its message); add credit " +
			"to the provider account, or switch the adapter to a subscription login or another provider; if autonomous " +
			"dispatch paused fleet-wide on the rejection, run `nightgauge autonomous resume`; " +
			parkedReleaseStep + " — a retry meets the same account"
	case TerminalKindContextWindowExceeded:
		return "the prompt outgrew the context the model server has the model loaded with; " +
			"reload the model with a larger context, route the stage to a model with a larger one, " +
			"or split the issue, " + parkedReleaseStep +
			" — a retry on the same model and adapter meets the same limit"
	case TerminalKindAdapterPermissionRejected:
		return "OpenCode asked before a tool the stage's allowed tools grant and rejected it headless; " +
			"the permission map Nightgauge generates holds only `allow` and `deny`, and denies reading `*.env` and " +
			"`*.env.*` files outright, so the `ask` rule comes from OpenCode config outside that map, such as the " +
			"repository's or the user's opencode.json. Find the rule for the permission the stage's stderr names (`tool=<permission>`); " +
			"for `tool=read`, check whether the issue text asks the stage to read secret files and remove that " +
			"ask. Change a rule only if the stage should have that tool, never by loosening a rule that guards " +
			"secret files, " + parkedReleaseStep
	case TerminalKindDevContextStale:
		return "feature-dev's gate found only a prior attempt's dev-N.json, so this attempt wrote no handoff and was " +
			"not judged on the old one; file a pipeline-gap issue with the run's evidence, delete or regenerate the " +
			"stale dev-N.json in the pipeline state directory, " + parkedReleaseStep
	case TerminalKindReviewCapReached:
		return "the independent review reached its round cap with findings standing; the Action Center card lists " +
			"them and says where the work is (worktree, branch, or none). Finish the fixes where the card points or narrow the issue, " +
			parkedReleaseStep + " — a release re-runs the pipeline with a fresh round count"
	case TerminalKindNeedsDecomposition:
		return "the plan is too large for the issue (the failure text names the planned file count, the " +
			"max_planned_files threshold and both sizes); split the issue into sub-issues, or relabel its size, " +
			parkedReleaseStep + " — a retry of the same issue writes the same plan"
	case TerminalKindResumeNoOp:
		return "a run resumed at pr-merge and found the PR already merged, so nothing was delivered; check the " +
			"issue's remaining acceptance criteria and its stale pr-N.json in the pipeline state directory, " +
			parkedReleaseStep + ", then move the issue from Backlog to Ready to re-run it"
	case TerminalKindAdapterProviderNoRoute:
		return "OpenCode's provider config routes no model by the name the stage was dispatched with " +
			"(error type provider.no-route); fix the model id in the stage's routing or add the model to the " +
			"provider's opencode config, " + parkedReleaseStep + " — a retry asks for the same model"
	case TerminalKindBinTamper:
		return "the stage changed its own copy of the nightgauge binary (the failure text names what differed), so its " +
			"gates and hooks cannot be trusted and its output was discarded; read the run's preserved OpenCode session and " +
			"tool call evidence to see what the stage ran, and fix the issue text or routing that led it there, " + parkedReleaseStep
	case TerminalKindAdapterIncompatible:
		return "the adapter's binary cannot serve this dispatch; install a version at or above the floor the refusal names " +
			"or pin the adapter's binary to it, " + parkedReleaseStep
	}
	return ""
}

// ParkedRemediation is TerminalKindRemediation with the failure text in hand:
// a context_window_exceeded that the capacity check produced (#1655) is not
// a prompt that outgrew a loaded window, so it gets its own next step.
func ParkedRemediation(kind, detail string) string {
	if kind == TerminalKindContextWindowExceeded && strings.Contains(detail, capacityRefusalPhrase) {
		return "the issue's size exceeds the capacity the ADR-023 table gives the context window of a model " +
			"this run's size-sensitive stages resolve to; decompose the issue into sub-issues within the cap, " +
			"or route those stages to a model with a larger window (pipeline.size_gate.routes.reject_action: " +
			"soft-route with capacity_fallback_models, or the stage's model configuration), " + parkedReleaseStep
	}
	return TerminalKindRemediation(kind)
}

// Hold* name the human action that releases a Failed entry whose terminal kind
// records a human DECISION POINT rather than a fault. They answer the question
// the scheduler's state could not answer before #1486: given that this issue is
// in `state.Failed` and its issue is still OPEN, may the rescan re-admit it?
const (
	// HoldNone — the kind is retryable and the rescan re-admits it on its own.
	// This is the value for every kind that is not a human decision point, and
	// for the empty kind, so a state file written before FailedItem.Kind
	// existed keeps exactly the behaviour it had.
	HoldNone = ""
	// HoldArchitectureApproval — released by the grant the gate itself reads:
	// the configured approval label on the issue (default
	// `approved:architecture`), or `.git/nightgauge/pipeline/approval-<n>.json`
	// with `{"approved": true}`. Both are what `nightgauge approval-gate`
	// consults, so the reconcile and the gate cannot disagree about whether a
	// human approved the decision.
	HoldArchitectureApproval = "architecture-approval"
	// HoldOperatorResume — released only by an explicit operator act:
	// `autonomous resume` (fleet or repo) or clearing the issue's failures.
	// Nothing the pipeline does on its own can clear it, which is the point —
	// the kind means a person must do something outside the pipeline.
	HoldOperatorResume = "operator-resume"
)

// HoldForTerminalKind reports which human action releases a Failed entry
// recorded with this terminal kind, or HoldNone when the graph reconcile may
// re-admit it unaided.
//
// The two held kinds are the two that halt a run on purpose and say so:
// TerminalKindArchitectureApprovalRequired ("This is NOT a failure — a human
// must approve this decision") and TerminalKindNotPipelineActionable ("the
// deliverable requires a human"). Both already refuse a retry and a board
// revert to Ready at the point they are raised; before #1486 the graph
// reconcile then undid that within the same cycle, because `state.Failed` had
// no notion of WHY an item was in it.
//
// The kinds that are unrecoverable by retry but not human decisions —
// branch_forked, commit_orphaned, abandoned_commit — are deliberately NOT held.
// Each has an automatic reclamation path that resolves it without a person, and
// holding them would strand work waiting for an operator act that the taxonomy
// never asks for.
//
// The kinds TerminalKindParks names (#1631) are held for an operator too: a
// context window, a permission rule or a binary that the pipeline cannot
// change and a re-dispatch would meet unchanged. A park does not pause the
// fleet, so of the release paths only clearing the issue's failures applies
// while the fleet runs; TerminalKindRemediation names it.
func HoldForTerminalKind(kind string) string {
	switch kind {
	case TerminalKindArchitectureApprovalRequired:
		return HoldArchitectureApproval
	case TerminalKindNotPipelineActionable, TerminalKindBlockedOutcomeHold, TerminalKindPartialRemainderMet:
		return HoldOperatorResume
	}
	// The parked kinds (#1631) are faults of the configuration, not decisions
	// reserved to a person, but nothing the pipeline observes changes that
	// configuration either: re-admitting one re-dispatches into the same
	// window, rule or binary. An operator changes it and clears the issue's
	// failures.
	if TerminalKindParks(kind) {
		return HoldOperatorResume
	}
	return HoldNone
}

// ClassifyTerminalKind returns the terminal failure kind for the given error
// text, or "" when nothing matches; callers fall back to
// TerminalKindSubagentCrash (the most generic).
//
// THE LADDER IS DATA (#306). The ordered rule table lives in
// internal/terminalkind/table.json and this is a delegation to its interpreter.
// It is not a mirror of anything and nothing mirrors it: the SDK's
// classifyTerminalKind and the extension's signal ladder interpret the SAME
// table, the SDK's copy generated from it with a byte-equality drift check. The
// three used to be hand-written ladders held aligned by comments, and they
// disagreed on 19 of 98 real and synthetic inputs.
//
// @see Issue #3001, #306
func ClassifyTerminalKind(errorText string) string {
	return terminalkind.Classify(errorText)
}

// ResolveTerminalKind prefers a gate-sourced structured terminal kind over
// prose classification of the synthesized error text (Issue #9). Falls
// back to ClassifyTerminalKind for non-gate failures and for gate
// failures that didn't set a structured kind (including all historical
// records persisted before this field existed).
//
// hostSlept is the scheduler's structured host-sleep verdict
// (RuntimeState.StageHostSlept, #3158). It outranks the gate (#3136): the gate
// judged a stage that ran out of wall clock while the host slept. The
// "[host-slept]" marker in errorText is display-only and is stripped before
// prose classification, so text echoing it keeps the kind it would otherwise
// have had instead of becoming uncharged infrastructure.
func ResolveTerminalKind(gateRan bool, gateTerminalKind string, hostSlept bool, errorText string) string {
	if hostSlept {
		return TerminalKindHostSlept
	}
	if gateRan && gateTerminalKind != "" {
		return gateTerminalKind
	}
	return ClassifyTerminalKind(strings.ReplaceAll(errorText, HostSleptMarker, ""))
}

// ResolveSnapshotTerminalKind resolves the terminal kind of a runtime
// snapshot's current (failed) stage. The scheduler's structured operator-stop
// verdict (RuntimeState.StageOperatorStopped, #1848) outranks everything: a
// stopped stage's error text is whatever a SIGTERM'd process last said, and the
// stop must not be re-derived from it. A partial-delivery no-op booking
// (RuntimeState.PartialNoOp, #3487) is next: the feature-dev gate has already
// stamped the empty diff dev_produced_no_changes, and the booking's text
// quotes criteria. Otherwise it is ResolveTerminalKind over the stage's
// host-sleep verdict and errorText.
func ResolveSnapshotTerminalKind(snap *state.RuntimeState, gateRan bool, gateTerminalKind, errorText string) string {
	if snap == nil {
		return ResolveTerminalKind(gateRan, gateTerminalKind, false, errorText)
	}
	stage := string(snap.Stage)
	if snap.StageOperatorStopped[stage] {
		return TerminalKindOperatorStop
	}
	if snap.PartialNoOp {
		return TerminalKindNotPipelineActionable
	}
	return ResolveTerminalKind(gateRan, gateTerminalKind, snap.StageHostSlept[stage], errorText)
}

// OutcomeTypeForTerminalFailure maps a terminal failure's error text to a
// first-class run outcome_type for the platform/dashboard. Today it recognizes
// exactly one non-generic outcome: OutcomeTypeBlocked — a pr-merge blocked by a
// required-check / branch-ruleset config that no pipeline retry can clear (the
// run shipped a reviewable PR; a human must change repo config). Surfacing it as
// "blocked" rather than a generic "failure" keeps the dashboard honest and stops
// a needs-human hold from reading as a pipeline defect. Returns "" for every
// other failure, leaving the run's default failure representation intact. Shares
// its detection with the CatRulesetBlocked failure category via
// failure.IsRulesetBlocked so both classifications stay in lockstep.
func OutcomeTypeForTerminalFailure(errorText string) string {
	if failure.IsRulesetBlocked(errorText) {
		return OutcomeTypeBlocked
	}
	return ""
}

// CurrentRunSidecar is the on-disk record of an in-flight pipeline run.
// Written at stage-start, removed on clean shutdown. A stale sidecar on
// scheduler startup signals an orchestrator crash; loadQueue synthesizes a
// terminal-failure RunRecord and pauses the queue.
//
// @see Issue #3001 ADR-003
type CurrentRunSidecar struct {
	IssueNumber int    `json:"issue_number"`
	Repo        string `json:"repo"`
	// RunID is the run identity of the in-flight run (ADR-017 Decision 8).
	// NO omitempty — this binary always writes it, so a reader that finds the
	// key absent is looking at a sidecar from before ADR-017 and can say so.
	//
	// It exists because the sidecar is the TypeScript side's INDEX into a run:
	// CliPipelineReconciliationService reads it and then composes the snapshot
	// filename, which under the new `runtime-{issue}-{runId}.json` layout it
	// cannot do from the issue number alone. Carrying the identity here is also
	// what lets the `pid` liveness check corroborate a SPECIFIC RUN rather than
	// an issue.
	RunID      string    `json:"run_id"`
	ItemID     string    `json:"item_id,omitempty"`
	Title      string    `json:"title,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	Stage      string    `json:"stage"`
	StageStart time.Time `json:"stage_started_at"`
	PID        int       `json:"pid,omitempty"`
}

// writeCurrentRunSidecar persists the in-flight run state atomically in the
// checkout's CHECKOUT (layout.CheckoutCurrentRun, ADR-024 § 7): the sidecar is
// an unkeyed singleton, so each checkout's orchestrator owns its own and a
// linked worktree's run never overwrites the main checkout's. Best effort:
// errors are logged but never block the pipeline.
func writeCurrentRunSidecar(workspaceRoot string, sc CurrentRunSidecar) error {
	if workspaceRoot == "" {
		return nil
	}
	data, err := json.MarshalIndent(sc, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal sidecar: %w", err)
	}
	if _, err := layout.WriteCheckoutFile(workspaceRoot, layout.CheckoutCurrentRun, bytes.NewReader(data)); err != nil {
		return fmt.Errorf("write sidecar: %w", err)
	}
	return nil
}

// removeCurrentRunSidecar deletes the in-flight sidecar. No-op when absent.
func removeCurrentRunSidecar(workspaceRoot string) {
	if workspaceRoot == "" {
		return
	}
	p := checkoutStatePath(workspaceRoot, layout.CheckoutCurrentRun)
	if p == "" {
		return
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		log.Printf("failure: failed to remove current-run sidecar: %v", err)
	}
}

// readCurrentRunSidecar reads the sidecar if present. Returns (nil, nil) when
// absent so callers can distinguish missing-file from parse-error.
func readCurrentRunSidecar(workspaceRoot string) (*CurrentRunSidecar, error) {
	if workspaceRoot == "" {
		return nil, nil
	}
	p := checkoutStatePath(workspaceRoot, layout.CheckoutCurrentRun)
	data, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var sc CurrentRunSidecar
	if err := json.Unmarshal(data, &sc); err != nil {
		return nil, fmt.Errorf("parse sidecar: %w", err)
	}
	return &sc, nil
}

// FailedRunID composes the canonical identifier for a failed run, used by
// QueuePausedReason.FailedRunID to correlate paused queue items with the
// failed RunRecord in the daily JSONL.
func FailedRunID(issueNumber int, startedAt time.Time) string {
	return fmt.Sprintf("%d-%s", issueNumber, startedAt.UTC().Format(time.RFC3339))
}

// SynthesizeOrchestratorCrashRecord constructs a V3 RunRecord from a stale
// current-run.json sidecar. Used during scheduler startup when an in-flight
// sidecar is detected — the previous orchestrator process died mid-stage and
// no terminal record was written by the normal failure path.
//
// The synthesized record carries:
//   - outcome:                 "failed"
//   - terminal_failure_kind:   "orchestrator_crash"
//   - is_recovery:             true (analytics excludes recovery runs from
//     cost-trend baselines per Issue #1261)
//   - StageDetail for the in-flight stage marked "failed" with a synthetic
//     error message so `failure_category` lands in the infrastructure bucket
//     when the SDK classifier sees it.
//   - branch: "" — ALWAYS. The sidecar does not carry the run's branch, so this
//     synthesizer never knows one, and "" is the record's way of saying so
//     (#397). Until #397 it wrote `feat/{IssueNumber}` whenever the issue
//     number was positive, i.e. on essentially every crash record: a value that
//     reads to every consumer exactly like a branch the run really used.
//
// @see Issue #3001 ADR-003, Issue #397
func SynthesizeOrchestratorCrashRecord(sc CurrentRunSidecar, now time.Time) state.V2RunRecord {
	stageName := sc.Stage
	if stageName == "" {
		stageName = "unknown"
	}
	stageStarted := sc.StageStart
	if stageStarted.IsZero() {
		stageStarted = sc.StartedAt
	}
	startedAt := sc.StartedAt
	if startedAt.IsZero() {
		startedAt = now
	}
	totalDurationMs := now.Sub(startedAt).Milliseconds()
	if totalDurationMs < 0 {
		totalDurationMs = 0
	}

	stages := map[string]state.V2StageDetail{
		stageName: {
			Status:          "failed",
			StartedAt:       stageStarted.UTC().Format(time.RFC3339),
			CompletedAt:     now.UTC().Format(time.RFC3339),
			DurationMs:      now.Sub(stageStarted).Milliseconds(),
			Error:           "orchestrator process crashed mid-stage",
			LastOutputLines: "",
		},
	}

	rec := state.V2RunRecord{
		SchemaVersion:       "3", // V3 record — terminal_failure_kind populated.
		RecordType:          "run",
		IssueNumber:         sc.IssueNumber,
		Title:               sc.Title,
		Branch:              "", // undetermined — the sidecar never carried one (#397)
		BaseBranch:          "main",
		ExecutionMode:       "automatic",
		StartedAt:           startedAt.UTC().Format(time.RFC3339),
		CompletedAt:         now.UTC().Format(time.RFC3339),
		TotalDuration:       totalDurationMs,
		Outcome:             "failed",
		Stages:              stages,
		Tokens:              state.V2Tokens{},
		Files:               state.V2Files{},
		Routing:             state.V2Routing{Path: "standard", SkipStages: []string{}},
		IsRecovery:          true,
		TerminalFailureKind: TerminalKindOrchestratorCrash,
		RecordedAt:          now.UTC().Format(time.RFC3339),
	}
	return rec
}

// PipelineFailureMode is the operator-configurable behavior on terminal failure.
//
//   - FailureModeHalt           — pause queue, require operator action (default)
//   - FailureModeContinueQueue  — keep dispatching the next queued item
//   - FailureModeAutoResume     — single retry of the same item, then halt
//
// @see Issue #3001 ADR-004
const (
	FailureModeHalt          = "halt"
	FailureModeContinueQueue = "continue-queue"
	FailureModeAutoResume    = "auto-resume"
)

// GetPipelineFailureMode reads pipeline.failure_mode from .nightgauge/config.yaml
// with env-var override. Defaults to "halt" — the conservative choice for
// customer onboarding.
//
// Env override: NIGHTGAUGE_PIPELINE_FAILURE_MODE
func GetPipelineFailureMode(workspaceRoot string) string {
	if v := os.Getenv("NIGHTGAUGE_PIPELINE_FAILURE_MODE"); v != "" {
		switch v {
		case FailureModeHalt, FailureModeContinueQueue, FailureModeAutoResume:
			return v
		}
	}
	if workspaceRoot == "" {
		return FailureModeHalt
	}
	configPath := filepath.Join(workspaceRoot, ".nightgauge", "config.yaml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		return FailureModeHalt
	}
	inPipeline := false
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "pipeline:" {
			inPipeline = true
			continue
		}
		if inPipeline && trimmed != "" && !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			inPipeline = false
		}
		if inPipeline && strings.HasPrefix(trimmed, "failure_mode:") {
			parts := strings.SplitN(trimmed, ":", 2)
			if len(parts) == 2 {
				val := strings.TrimSpace(parts[1])
				val = strings.Trim(val, `"'`)
				switch val {
				case FailureModeHalt, FailureModeContinueQueue, FailureModeAutoResume:
					return val
				}
			}
		}
	}
	return FailureModeHalt
}

// StageBlockedOutcomePrefix is the prefix the extension synthesizes at the
// START of the slot error for a run a stage ended BLOCKED
// (packages/nightgauge/src/services/ConcurrentPipelineManager.ts, the
// `BLOCKED — PR unmerged: …` template). Quoted stage evidence can only follow
// it, after `Remediation:`, so a prefix test is structural, not a free-text
// match. Keep the two in step (#2551).
const StageBlockedOutcomePrefix = "BLOCKED — "

// TerminalKindBlockedOutcomeHold is a scheduler-local routing value, not a
// table kind: a stage-declared BLOCKED outcome whose text was misread as an
// environmental quota or stream-idle failure. It is held for that one issue
// as a non-fault outcome — no retry, no global cooldown, no lifetime-cap
// increment (#2551).
const TerminalKindBlockedOutcomeHold = "blocked_outcome_hold"

// TerminalKindPartialRemainderMet is a scheduler-local routing value, not a
// table kind: a re-admitted partial delivery whose every remaining criterion
// now verifies on main (#3160). No run is dispatched; the scheduler posts the
// verdicts, raises a card, and holds the issue for a human to close it, since
// closing over a recorded remainder is never the pipeline's call (#3089).
const TerminalKindPartialRemainderMet = "partial_remainder_met"

// TerminalKindOutOfScopeBlocked is a scheduler-local routing value, not a
// table kind: a run its stage stopped correctly because the issue is blocked
// on out-of-scope work, with the blocked finding recorded on disk. It is a
// non-fault outcome — no retry, no backoff, no lifetime-cap increment — and it
// is NOT held: the finding defers dispatch at pickup, so clearing it re-admits
// the issue without clear-failures (#2895).
const TerminalKindOutOfScopeBlocked = "out_of_scope_blocked"

// outOfScopeBlockerMarker is the blocker HeadlessOrchestrator.ts books for an
// out-of-scope stop (`out-of-scope: <SIGNAL_TYPE>`), as it appears in the
// ConcurrentPipelineManager.ts slot error `BLOCKED — PR unmerged: out-of-scope:
// …`. Keep both TS sites in step with this matcher (#2895).
const outOfScopeBlockerMarker = "unmerged: out-of-scope: "

// IsOutOfScopeBlockedOutcome reports whether detail is the synthesized slot
// error for an out-of-scope blocker stop: the StageBlockedOutcomePrefix
// followed, before any `Remediation:` evidence, by the out-of-scope blocker.
func IsOutOfScopeBlockedOutcome(detail string) bool {
	d := strings.TrimSpace(detail)
	if !strings.HasPrefix(d, StageBlockedOutcomePrefix) {
		return false
	}
	head := strings.TrimPrefix(d, StageBlockedOutcomePrefix)
	if i := strings.Index(head, "Remediation:"); i >= 0 {
		head = head[:i]
	}
	return strings.Contains(head, outOfScopeBlockerMarker)
}

// IsStageDeclaredBlockedOutcome reports whether detail is an outcome a stage
// declared itself — the repo-synthesized BLOCKED slot error, or a detail the
// record ladder classifies not_pipeline_actionable. Such an outcome means the
// stage's own adapter worked well enough to reach a verdict (#2551).
func IsStageDeclaredBlockedOutcome(detail string) bool {
	if strings.HasPrefix(strings.TrimSpace(detail), StageBlockedOutcomePrefix) {
		return true
	}
	return ClassifyTerminalKind(detail) == TerminalKindNotPipelineActionable
}

// DemoteEnvironmentalKindForOutcome strips an environmental Anthropic-API kind
// (rate_limit_quota_exhausted, stream_idle_timeout) from a stage-declared
// outcome. The quota text such an outcome carries is quoted evidence about
// some other tool, and treating it as the scheduler's own quota applied a
// GLOBAL dispatch cooldown over one issue's verdict (#2551). Returns the
// record ladder's not_pipeline_actionable when that is its answer, otherwise
// TerminalKindBlockedOutcomeHold, and true; (kind, false) when nothing is
// demoted.
func DemoteEnvironmentalKindForOutcome(kind, detail string) (string, bool) {
	if kind != TerminalKindRateLimitQuotaExhausted && kind != TerminalKindStreamIdleTimeout {
		return kind, false
	}
	if !IsStageDeclaredBlockedOutcome(detail) {
		return kind, false
	}
	if ClassifyTerminalKind(detail) == TerminalKindNotPipelineActionable {
		return TerminalKindNotPipelineActionable, true
	}
	return TerminalKindBlockedOutcomeHold, true
}

// DemoteWarningOnlyQuotaKind turns a quota kind whose detail reports a soft
// `status=allowed_warning` into a stall. A cooldown that runs to resetsAt stops
// the whole fleet, so it needs a hard signal: no request was rejected here
// (#2711). A detail with no status stays quota, because the provider's own
// rejection text carries none.
func DemoteWarningOnlyQuotaKind(kind, detail string) (string, bool) {
	if kind != TerminalKindRateLimitQuotaExhausted || !IsWarningOnlyQuotaDetail(detail) {
		return kind, false
	}
	return TerminalKindStallKill, true
}

// softQuotaKillMarker is the part of skillRunner's kill marker that names a
// soft status. Matching the bare status token would also match the failure
// text of a genuine exhaustion that merely quotes it.
const softQuotaKillMarker = "after rate_limit_event (status=allowed_warning"

// limitedQuotaKillMarker is the same skillRunner.ts marker naming a hard
// status=limited. The veto is anchored to it because detail also carries the
// stage's stderr tail, and agent output that merely contains status=limited
// must not disable the warning-only guard (#2737).
const limitedQuotaKillMarker = "after rate_limit_event (status=limited"

// IsWarningOnlyQuotaDetail reports whether detail carries skillRunner's kill
// marker for a stage that stopped after a soft quota warning, and no
// skillRunner marker for a status=limited event.
func IsWarningOnlyQuotaDetail(detail string) bool {
	return strings.Contains(detail, softQuotaKillMarker) &&
		!strings.Contains(detail, limitedQuotaKillMarker)
}

// IsWarningOnlyQuotaStall reports a stall kill that followed a soft quota
// warning. It is booked as a stall (#2711), but quota is still under pressure:
// a stronger tier spends more of the bucket that just warned.
func IsWarningOnlyQuotaStall(kind, detail string) bool {
	return terminalkind.IsStallShapedKill(kind) && IsWarningOnlyQuotaDetail(detail)
}
