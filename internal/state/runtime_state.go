package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/nightgauge/nightgauge/internal/diagnostics"
	"github.com/nightgauge/nightgauge/internal/intelligence/tokens"
	"github.com/nightgauge/nightgauge/internal/runstate"
)

// LicenseSnapshot records the license validation result captured at pipeline start.
// Used by the scheduler to detect mid-pipeline expiry without re-validating.
type LicenseSnapshot struct {
	Tier       string    `json:"tier"`
	Allowed    bool      `json:"allowed"`
	CacheUntil time.Time `json:"cacheUntil"` // zero = no expiry (community tier)
	// Status is one of "active"/"expired"/"revoked"/"suspended", or "" when
	// unknown. Refreshed on every re-validation (#4156) so the most recent
	// confirmed status is visible on the runtime snapshot for diagnostics.
	Status string `json:"status,omitempty"`
}

// RuntimeState holds in-memory-only state for a single pipeline execution.
// This data is NOT persisted — if the process dies, these metrics are lost (acceptable).
// On completion, metrics are written to the execution history JSONL.
type RuntimeState struct {
	mu sync.Mutex

	// capHopAdapter / capHopTried are the cap-recovery provider pin (#1545).
	// Unexported and unserialized — see PinCapAdapter below for the scope
	// argument and for why they are not part of the run record.
	capHopAdapter string
	// quotaOnPlan is what the scheduler recorded about the rejection that ended
	// the run; nil when it recorded none (#4387). In memory only, like the pin.
	quotaOnPlan *bool
	capHopTried map[string]bool

	// Execution identity
	Repo        string `json:"repo"`
	IssueNumber int    `json:"issueNumber"`
	ItemID      string `json:"itemId"`
	Title       string `json:"title,omitempty"`
	// Body is the GitHub issue body captured at pickup (#183), bounded to a
	// sensible excerpt at capture time. Threaded onto the V2 run record and the
	// telemetry wire so the dashboard run-detail page can show what the run is
	// doing without leaving the dashboard. Empty when no issue body was resolved.
	Body   string `json:"body,omitempty"`
	Branch string `json:"branch,omitempty"`
	// RunID is the run identity (canonical lowercase UUIDv7, runstate.NewRunID).
	// IMMUTABLE AFTER CONSTRUCTION — set only by NewRuntimeState, never by a
	// setter (ADR-017 Decision 1). An immutable field written once before the
	// value is shared with any goroutine needs no lock, which is what dissolves
	// the two-locks-one-comparator hazard (F20).
	//
	// The tag carries NO omitempty (ADR-017 step 1): a new-scheme file always
	// carries the key, so a legacy file (key absent) stays distinguishable from
	// a corrupt one (key present but empty).
	RunID string `json:"runId"`

	// Terminal / TerminalAt / TerminalOutcome are the DURABLE half of the
	// terminal latch (ADR-017 Decision 5). The registry's runEntry.terminal is
	// admission control for new resolutions and dies with the process; these
	// travel with the object, are marshalled into every byte the run writes,
	// and are what a fresh process, the gate CLI and the reconciler read.
	// Written under rs.mu by markTerminalLocked (claim step 1c) — never cleared.
	Terminal        bool       `json:"terminal,omitempty"`
	TerminalAt      *time.Time `json:"terminalAt,omitempty"`
	TerminalOutcome string     `json:"terminalOutcome,omitempty"`

	// Abandoned / AbandonedAt record that the force-clear funnel gave up on the
	// DISPATCH (ADR-017 7.1). The run itself may still be alive and streaming,
	// which is why abandonment is not terminality and why there is deliberately
	// no ClearAbandoned: no transition, phase or progress call resets it.
	// Written under rs.mu by markAbandonedLocked.
	Abandoned       bool       `json:"abandoned,omitempty"`
	AbandonedAt     *time.Time `json:"abandonedAt,omitempty"`
	AbandonedReason string     `json:"abandonedReason,omitempty"`

	// Current stage
	Stage      PipelineStage `json:"stage"`
	StartedAt  time.Time     `json:"startedAt"`
	StageStart time.Time     `json:"stageStart"`

	// MergedPR is the run's PR once the forge confirms it MERGED (#2730). The
	// run stays registered through its post-merge follow-up, still reading
	// stage pr-merge, so this is what tells the two apart. Zero until then.
	MergedPR int `json:"mergedPr,omitempty"`
	// MergeNoOp is set when a run that resumed at pr-merge found the PR already
	// merged, so it did no work at all (#2878). A full run whose PR was merged
	// by someone else delivered work and does not set it.
	MergeNoOp bool `json:"mergeNoOp,omitempty"`
	// ResumedAtMerge is set when the run skipped forward to pr-merge (#2878).
	ResumedAtMerge bool `json:"resumedAtMerge,omitempty"`
	// ReadyWithheld is set when a partial delivery must stay out of Ready
	// (#2878): completion writes Backlog rather than In Review.
	ReadyWithheld bool `json:"readyWithheld,omitempty"`

	// Process tracking
	PID         int    `json:"pid,omitempty"`
	WorktreeDir string `json:"worktreeDir,omitempty"`

	// OwnerPID names the OS PROCESS that owns this run — the process that
	// MINTED the runtime (NewRuntimeState) or, for a snapshot rehydrated from
	// disk whose recorded owner has since exited, the process that adopted it
	// (AdoptOwnership). It is NOT `PID` above: that is the STAGE CHILD, and the
	// scheduler path publishes 0 for it while a stage runs, by design (#534) —
	// which is precisely why the run's OWNER needs a field of its own.
	//
	// It exists because the terminal latch is per-RUNTIME-OBJECT, and therefore
	// per-PROCESS (#557). `sealed` lives in memory, so a SECOND process that
	// rehydrated the same run identity could SealAndRemove the snapshot of a run
	// whose owner is still running — and that owner, never having been sealed,
	// re-creates the file at its next stage-boundary persist. Stamping the owner
	// ON THE SNAPSHOT makes ownership an IDENTITY-SCOPED fact that any process
	// can read, so the refusal the IPC server already gives IN-PROCESS for a
	// scheduler-owned run (`run_wrong_owner`, ADR-017 Decision 3) survives the
	// process boundary.
	//
	// Two properties keep it honest. It is EVIDENCE OF LIVENESS, not a lock:
	// nothing is refused once the recorded owner is gone, so a dead owner's run
	// is never stranded. And it is not a durable seal journal — ADR-017 refused
	// one on retention grounds (see closedRunRing) — because it lives on the
	// run's own snapshot and dies with it.
	//
	// 0 means "no owner recorded"; runstate.ProcessAlive(0) is false, so it
	// refuses nothing.
	OwnerPID int `json:"ownerPid,omitempty"`

	// AuthoritativeChangeClass is the post-dev change classification captured
	// DURING the run (while the worktree + diff still exist), so the run record
	// gets the real class even after the worktree is archived (#4129). Empty
	// until a content-producing stage has run.
	AuthoritativeChangeClass string `json:"authoritativeChangeClass,omitempty"`
	// ActualLinesChanged is the pre-merge insertion+deletion count captured
	// when pr-create exits. Pointer semantics distinguish a measured zero-line
	// diff from a run that never reached the measurement point (#369).
	ActualLinesChanged *int `json:"actualLinesChanged,omitempty"`

	// Token/cost metrics (accumulated across stages)
	InputTokens  int     `json:"inputTokens"`
	OutputTokens int     `json:"outputTokens"`
	TotalCostUSD float64 `json:"totalCostUsd"`

	// Stage history.
	//
	// CompletedStages means "stages whose MOST RECENT attempt completed"
	// (#556) — the same current-attempt contract #407 gave StageErrors, and
	// the contract every presence reader already assumed it had. It is stated
	// HERE, once. There are two clear sites: BeginStage, for the stage it
	// starts, and RecordBacktrack, for every stage the rewind will repeat
	// (#2844). SupersededStages is where the displaced attempts go.
	CompletedStages []StageResult `json:"completedStages"`
	// SupersededStages holds every completed attempt that a later BeginStage or
	// RecordBacktrack displaced from CompletedStages — the run's spend ledger
	// for work that happened and was then re-done, or is about to be.
	//
	// It exists because "most recent attempt" and "everything the run spent"
	// are two different questions with one former answer. The durable history
	// record derives estimated_cost_usd and tokens.per_stage by SUMMING the
	// per-entry figures (BuildV2Record, history.go), and internal/ipc's
	// corroborated run spend does the same — so pruning a displaced attempt
	// out of CompletedStages without keeping it somewhere would delete that
	// attempt's dollars and tokens from the permanent record while
	// rs.TotalCostUSD (an independent running sum) kept them. That silent
	// divergence biases the learning corpus low on exactly the runs that cost
	// the most, which is why the pruning is a MOVE and never a delete.
	SupersededStages []StageResult `json:"supersededStages,omitempty"`
	SkippedStages    []string      `json:"skippedStages"`

	// Phase tracking.
	//
	// PhaseHistory carries the CURRENT attempt of every stage, the same
	// most-recent-attempt contract CompletedStages and StageErrors already
	// hold. BeginStage is its only clear site: RecordBacktrack leaves it alone,
	// so a rewound stage keeps its old records until it starts again (#2844).
	// SupersededPhaseHistory is where the displaced records go.
	//
	// It did not hold that contract until #1850, and nothing else in the
	// record did either: BeginStage un-booked a re-entered stage's
	// StageResult and left its phase records in place, so a second attempt
	// inherited the first one's verdicts. The observed run recorded
	// pr-merge/freshness-check `failed` from a punted first attempt, kept it
	// after the second attempt merged the PR, and stamped it 1.3s BEFORE the
	// stage instance it was rendered against had started. A green run painted
	// a red ✗ on itself.
	PhaseHistory []PhaseRecord `json:"phaseHistory"`
	// SupersededPhaseHistory holds every phase record a later BeginStage
	// displaced from PhaseHistory — the run's ledger of phase work that
	// happened and was then re-done.
	//
	// A MOVE and never a delete, for the same reason SupersededStages is: a
	// retro asking "what did the first attempt get through before it punted?"
	// is a real question, and the answer is only wrong when it is presented as
	// the CURRENT attempt's verdict. Keeping the records under a name that
	// says which attempt they belong to answers both questions without either
	// one lying.
	SupersededPhaseHistory []PhaseRecord `json:"supersededPhaseHistory,omitempty"`
	// StageErrors is CURRENT-ATTEMPT state, not a run-long failure log (#407).
	// CONTRACT: a stage has an entry here ⇔ that stage's MOST RECENT attempt
	// failed, OR the pipeline refused before that stage could attempt anything.
	// The refusal writers are real and record entries for stages that never
	// dispatched at all — internal/orchestrator/scheduler.go's pipeline-start
	// preflights, budget-ceiling terminate, branch-fork preflight and mid-run
	// license halt — so "an entry means an attempt happened" would be false.
	// (Gate refusals such as the pr-merge merge verification are the ordinary
	// case: the stage ran and the gate is what failed it.)
	//
	// SetStageError writes on failure; completeStageInternal deletes when — and
	// only when — a completion for the stage both SUCCEEDS (exit 0) and is
	// actually booked (not suppressed by the #230 idempotency guard). A stage
	// that failed and then succeeded on retry therefore has NO entry, and both
	// TS appliers may keep applying stageErrors after completedStages — with
	// this contract, a stage in both maps is the legitimate backtrack case
	// (completed earlier, re-run later, failed) and "most recent attempt
	// failed" is what must win.
	//
	// Rehydration deliberately preserves whatever was on disk: a crash snapshot
	// for a stage that later completes successfully is cleared by that
	// completion, and a terminal failure's stage never completes, so its entry
	// survives.
	StageErrors map[string]string `json:"stageErrors"` // stage → most recent attempt's error message

	// StageHostSlept is the scheduler's structured host-sleep verdict for a
	// stage's most recent attempt (#3158), paired with its StageErrors entry
	// and sharing that current-attempt contract. Only SetStageHostSleptError
	// sets it; SetStageError and the StageErrors clear site delete it. The
	// "[host-slept]" text in the error is display-only: terminal-kind
	// resolution reads this verdict, so agent output echoing the marker
	// cannot reclassify a real failure as infrastructure.
	StageHostSlept map[string]bool `json:"stageHostSlept,omitempty"`
	// StageOperatorStopped is the scheduler's structured verdict that a
	// stage's most recent attempt was stopped by the operator (#1848), with
	// the same current-attempt contract as StageHostSlept. Only
	// SetStageOperatorStoppedError sets it; SetStageError and the StageErrors
	// clear site delete it. Every terminal-kind resolver reads it ahead of the
	// error text, which for a SIGTERM'd stage says nothing about why it died.
	StageOperatorStopped map[string]bool `json:"stageOperatorStopped,omitempty"`

	// Pause state (persisted to runtime-{issue}-{runId}.json for reload recovery)
	Paused bool `json:"paused,omitempty"`

	// Orchestration tracking (populated by Go scheduler engines)
	RetryCount        int                `json:"retryCount,omitempty"`
	EscalationHistory []EscalationRecord `json:"escalationHistory,omitempty"`
	RalphIterations   map[string]int     `json:"ralphIterations,omitempty"` // stage → iteration count

	// Quality gate results (populated after feature-validate)
	GateResults []GateResult `json:"gateResults,omitempty"`

	// PR URL (populated after pr-create)
	PullRequestURL string `json:"prUrl,omitempty"`

	// BudgetEstimate is the pre-flight cost projection the run was dispatched
	// against (#4144): computed once at dispatch and persisted with the runtime, so
	// the history record pairs it with the run's actual cost. Nil when no
	// estimate was made.
	BudgetEstimate *V2BudgetEstimate `json:"budgetEstimate,omitempty"`

	// MergedCommitSha + MergedAt are the post-merge ground-truth breadcrumb
	// (#4133): the merge commit on the base branch and GitHub's ISO-8601 merge
	// timestamp, captured by the post-merge hook. Empty until pr-merge completes
	// (and stay empty when the breadcrumb fetch fails — non-blocking).
	MergedCommitSha string `json:"mergedCommitSha,omitempty"`
	MergedAt        string `json:"mergedAt,omitempty"`

	// PartialDelivery is set when the post-merge hook found that this run's
	// merge left the issue open (a `Refs` PR, #2595). The board then belongs to
	// the hook's Ready, not to completion's In Review (#2706).
	PartialDelivery bool `json:"partialDelivery,omitempty"`

	// PartialRerun is set at run start when the issue carries a pending
	// partial-delivery remainder (#3160): an earlier `Refs` PR delivered the
	// rest of the issue, and this run's whole scope is the listed criteria.
	PartialRerun *PartialRerun `json:"partialRerun,omitempty"`

	// PartialNoOp is set where this run was booked a partial-delivery no-op
	// (#3487): a re-run scoped to a remainder that ended not_pipeline_actionable
	// with no diff. Consumers read it ahead of the gate's kind and the error
	// text, and never infer it from either.
	PartialNoOp bool `json:"partialNoOp,omitempty"`

	// MainCheckVerdict + MainCheckFailing are the post-merge verification of
	// the base branch (#1249, #2055): whether the merge was green (the merge
	// commit's tree is the merged PR head's, the head's required checks passed,
	// and what still runs on the merge commit passed), red, still pending when
	// the bounded wait ran out, showed no checks, or could not be read
	// (hooks.MainCheckVerdict vocabulary). Empty until the post-merge hook has
	// run.
	MainCheckVerdict string   `json:"mainCheckVerdict,omitempty"`
	MainCheckFailing []string `json:"mainCheckFailing,omitempty"`

	// License tracking — in-memory only, never persisted to disk
	License              *LicenseSnapshot `json:"license,omitempty"`
	LicenseExpiredMidRun bool             `json:"licenseExpiredMidRun,omitempty"`

	// StageOutputTails captures the last lines of subagent stdout/stderr per
	// stage, bounded to ~200 lines × ≤1KB/line via the runtime ring buffer
	// (Issue #3001). Populated by StageRunner implementations (IPC + auto)
	// when they have access to the streamed output. On terminal failure, the
	// tail for the failed stage is copied into the V3 RunRecord so operators
	// can diagnose without re-running.
	StageOutputTails map[string]string `json:"stageOutputTails,omitempty"`

	// ToolCalls accumulates the bounded all-tools call log forwarded from
	// each stage's StageRunResult (Issue #144), in stage-completion order.
	// Not persisted with the rest of RuntimeState — copied onto the V2
	// history record's ToolCalls field at run completion via Snapshot().
	ToolCalls []diagnostics.ToolCallRecord `json:"toolCalls,omitempty"`

	// StageModes captures the performance mode resolved at each stage's start
	// (Issue #3215). Keys are stage names; values are one of
	// "efficiency" | "elevated" | "maximum". The map is keyed by stage rather
	// than appended to StageResult so the mode survives stage failures, stalls,
	// and crashes — BuildV2Record reads from this map regardless of how the
	// stage terminated.
	StageModes map[string]string `json:"stageModes,omitempty"`

	// StageAdapters captures the adapter resolved at each stage's start
	// (Issue #3224). Keys are stage names; values are the adapter id (one of
	// "claude" | "codex" | "gemini" | "gemini-sdk" | "copilot" | "grok" |
	// "opencode"). Mirrors StageModes — keyed by stage rather than appended to
	// StageResult so the value survives stage failures, stalls, and crashes.
	// BuildV2Record reads from this map and falls back to V2RunInput's
	// DefaultAdapter when a stage has no entry.
	StageAdapters map[string]string `json:"stageAdapters,omitempty"`

	// RequestedAdapter and RequestedModel are a remote run request's pin
	// (#1656, ADR-022 § 2): what the requester asked the run to execute on.
	// Set once when the run starts and never rewritten, so they sit next to
	// StageAdapters/StageModels (what served) and a cap-hop shows as the
	// difference between the two. Empty on every other run.
	RequestedAdapter string `json:"requestedAdapter,omitempty"`
	RequestedModel   string `json:"requestedModel,omitempty"`

	// RemoteRunID is the platform run id of the trigger this run serves
	// (#2339): correlation, never the run's identity (ADR-017 Decision 2).
	// Set once from the first transition that carries it and never
	// rewritten, so a paused snapshot names the platform run it holds and a
	// window that finds the snapshot after a reload can answer the platform's
	// verbs for that run. Empty on every run no trigger started.
	RemoteRunID string `json:"remoteRunId,omitempty"`

	// Visibility is who reads this run on the hosted service (#2400):
	// VisibilityPrivate when the member who started it chose private, empty
	// for team. Raised by SetVisibility and never lowered, so a run that was
	// private once carries private on every later upload, and a snapshot
	// rehydrated after a restart keeps it.
	Visibility string `json:"visibility,omitempty"`

	// StageModels captures the model that ACTUALLY executed each stage
	// (Issue #42) — after escalation overrides and model-unavailable tier
	// downgrades, which can differ from the run-level predicted model.
	// Mirrors StageModes/StageAdapters: keyed by stage so the value survives
	// stage failures, stalls, and crashes. BuildV2Record projects this map
	// onto V2StageDetail.ModelSelection so outcome records and cost telemetry
	// attribute each stage to the model that ran it.
	StageModels map[string]string `json:"stageModels,omitempty"`

	// StageServedModels captures the CONCRETE model id the CLI's own stream
	// reported for each stage (Issue #580), independent of StageModels above.
	// StageModels mirrors the requested/dispatched value and only diverges
	// from it when a #91 refusal fallback fires; this map is the raw
	// adapters.RunResult.ServedModel observation, which may still be a bare
	// tier alias ("sonnet") when the stream never resolved to anything more
	// specific. Absent/empty means the stream reported nothing — the
	// #299/#397 empty-means-undetermined convention — never a guess.
	StageServedModels map[string]string `json:"stageServedModels,omitempty"`

	// StageOpenCodeSessions captures the OpenCode session id observed for
	// each stage's latest opencode dispatch (#1643), read back from the
	// run's events file (opencodeplugin.Event.SessionID). Mirrors
	// StageServedModels: keyed by stage so the value survives stage
	// failures, stalls, and crashes. Valid for -s reuse ONLY when a retry's
	// adapter, model and worktree all match the attempt that recorded it —
	// that comparison is the caller's (the retry-dispatch wiring that sets
	// RunOptions.ResumeSessionID), not enforced here.
	StageOpenCodeSessions map[string]string `json:"stageOpenCodeSessions,omitempty"`

	// StageModelIdentities captures, for each stage of a multi-provider
	// adapter, the ADR-022 § 2 identity of the model that served it, as the
	// executor reported it for the stage's latest result
	// (adapters.RunResult.ModelProvider, UpstreamModel and Endpoint).
	// BuildV2Record projects it onto V2ModelSelect.
	StageModelIdentities map[string]StageModelIdentity `json:"stageModelIdentities,omitempty"`

	// StageEndpointFailovers records, for each stage, every move of an
	// OpenCode dispatch from one declared endpoint to another serving the
	// same model id (#1679), as [from, to] endpoint ids in order. BuildV2Record
	// projects it onto V2StageDetail.EndpointFailover.
	StageEndpointFailovers map[string][][2]string `json:"stageEndpointFailovers,omitempty"`

	// StageContexts captures, for each stage the executor observed per step,
	// how close the stage's largest single prompt came to the context window
	// it ran with and how many times its session compacted (#1653). The
	// stage's latest attempt wins, like StageModelIdentities. BuildV2Record
	// projects it onto V2StageDetail's context fields.
	StageContexts map[string]StageContext `json:"stageContexts,omitempty"`

	// StageEfforts captures the EFFORT_LEVELS rung actually in force for each
	// stage's dispatch, when Go has direct, first-party evidence of it (Issue
	// #580). Today that evidence exists only for the grok-family adapters'
	// NIGHTGAUGE_GROK_EFFORT dispatch env var. Absent means Go genuinely does
	// not know — never a registry-default guess.
	StageEfforts map[string]string `json:"stageEfforts,omitempty"`

	// Session lineage (#55, lineage_state.go). LastLineageState holds the
	// salted account hash and never reaches history; StageLineages and
	// HandoffEvents do.
	LastLineageState *LineageState                 `json:"lastLineage,omitempty"`
	StageLineages    map[string]StageLineageRecord `json:"stageLineages,omitempty"`
	HandoffEvents    []HandoffEvent                `json:"handoffEvents,omitempty"`

	// Backtracks are the run's backward stage transitions (#3081), recorded
	// by the scheduler's backtrack engine or by pipeline.recordBacktrack.
	Backtracks []BacktrackEvent `json:"backtracks,omitempty"`

	// StageThinking captures the "on"/"off" reasoning state resolved for each
	// stage's dispatch (Issue #580, spike #568 §3's canonical binary thinking
	// axis), derived from the resolved model's registry
	// behavior.thinking_default and the Claude Code disable interlock (#76).
	// Absent when the model has no registry entry or declares no default.
	StageThinking map[string]string `json:"stageThinking,omitempty"`

	// StageServedEfforts / StageServedThinking capture the SERVED envelope
	// the executor reported for each stage (#606), the ServedModel analogues:
	// what the last-mile translation actually dispatched (normalized into
	// EFFORT_LEVELS / the "on"/"off" axis at the adapter boundary),
	// independent of the requested StageEfforts/StageThinking above. Absent
	// means honestly-unreported — the #299/#397 convention — never a copy of
	// the requested value.
	StageServedEfforts map[string]string `json:"stageServedEfforts,omitempty"`
	// StagePluginVersions holds the Nightgauge Claude plugin version each stage's
	// system/init reported (#2723). Absent means the stage reported none.
	StagePluginVersions map[string]string `json:"stagePluginVersions,omitempty"`
	StageServedThinking map[string]string `json:"stageServedThinking,omitempty"`

	// StageModelSelectionModes captures model_routing.mode (manual |
	// automatic | hybrid) active when each stage's model was resolved (Issue
	// #580, resolves #462): distinguishes an operator-pinned model from a
	// router-chosen one, which model_selection.source alone cannot — under
	// `model_routing.mode: manual` every source read "scheduler" regardless
	// of whether a human pinned the model.
	StageModelSelectionModes map[string]string `json:"stageModelSelectionModes,omitempty"`

	// ModelRefusalFallbacks is the append-only record of CLI-internal model
	// swaps observed in the stage stream (#91): on a safety refusal the
	// claude CLI silently retries the turn on a fallback model and the
	// session still exits 0. Attribution only — the scheduler re-records
	// StageModels with the served model and BuildV2Record marks the stage's
	// ModelSelection source as "cli-refusal-fallback"; routing and retry
	// never key off this. See docs/FAILURE_TAXONOMY.md § Model Refusal Fallback.
	ModelRefusalFallbacks []ModelRefusalFallback `json:"modelRefusalFallbacks,omitempty"`

	// StageExecutionPaths captures the execution path resolved at each stage
	// (Issue #3264). Keys are stage names; values are one of "deterministic" |
	// "llm". Recorded by the scheduler when a deterministic-first hook fires
	// — currently only pr-merge; future stages (pr-create has been suggested
	// in epic #3261) can populate this map without schema growth.
	// BuildV2Record reads from this map onto V2StageDetail.ExecutionPath.
	StageExecutionPaths map[string]string `json:"stageExecutionPaths,omitempty"`

	// StageProviderAuth records the provider-key gate's outcome per stage
	// (#3852), keyed by stage name. BuildV2Record copies it onto
	// V2StageDetail.ProviderAuth / ProviderKeyFingerprint / ProviderKeyReason.
	StageProviderAuth map[string]StageProviderAuth `json:"stageProviderAuth,omitempty"`

	// StagePuntReasons captures the machine-readable reason a deterministic-first
	// hook declined and fell through to the LLM path (Issue #297). Keys are stage
	// names; values are the runner's punt reason code (e.g. "missing-dev-context",
	// "dirty-merge-state: BLOCKED"). Only set when ExecutionPath is "llm" AND the
	// deterministic path actually ran and punted — a stage that has no
	// deterministic-first hook records neither field. BuildV2Record reads from
	// this map onto V2StageDetail.PuntReason so a run's history JSONL answers WHY
	// the deterministic path was not taken, which pre-#297 required forensic
	// archaeology across session logs.
	StagePuntReasons map[string]string `json:"stagePuntReasons,omitempty"`

	// StageGateResults captures the post-condition gate outcomes recorded by
	// the stage-gate framework (Issue #3266). Keys are stage names; values
	// are slices because a future stage could register multiple gates. The
	// scheduler appends to this map immediately after a gate runs; the V2
	// writer projects this map onto V2StageDetail.GateResults per stage.
	StageGateResults map[string][]StageGateResult `json:"stageGateResults,omitempty"`

	// StageAnomalies captures per-stage anomaly records (Issue #3267) — e.g.,
	// the atomic-eligible-stage LLM-overrun detector. Additive: scheduler
	// appends entries via AppendStageAnomaly; BuildV2Record projects the map
	// onto V2StageDetail.Anomalies. Older state files omit this map; readers
	// default to nil/empty.
	StageAnomalies map[string][]Anomaly `json:"stageAnomalies,omitempty"`

	// StageRecoveryAttempts captures FailureRecovery registry outcomes per
	// stage (Issue #3268). Additive: scheduler appends entries via
	// AppendRecoveryAttempt; BuildV2Record projects the map onto
	// V2StageDetail.RecoveryAttempts. Older state files omit this map; readers
	// default to nil/empty.
	StageRecoveryAttempts map[string][]RecoveryAttempt `json:"stageRecoveryAttempts,omitempty"`

	// TerminatingStageTokens captures the ground-truth token/cost data for a
	// stage that failed before reaching CompleteStage/CompleteStageWithCost
	// (Issue #146). Keyed by stage name, set from the same
	// inputTokens/outputTokens/cacheReadTokens/actualCostUsd locals already
	// passed to writeStageExitRecord on the failure path. BuildV2Record's
	// failed-stage synthesis branch reads this map to populate the missing
	// tokens.per_stage entry for a stage that is present in `stages` but
	// absent from CompletedStages, mirroring StageOutputTails/ToolCalls
	// (#3001, #144) — data recorded independently of CompletedStages so it
	// survives the stage never completing normally.
	TerminatingStageTokens map[string]StageResult `json:"terminatingStageTokens,omitempty"`

	// pendingStageTokenCounts is a transient handoff from executors to the
	// scheduler's existing completion calls. It is deliberately unexported and
	// unsnapshotted: a count is consumed once by the matching stage completion,
	// so it cannot survive a restart and be booked twice.
	pendingStageTokenCounts map[PipelineStage]tokens.TokenCounts

	// sealed is the IN-MEMORY half of the terminal latch (ADR-017 Decision 5,
	// claim step 4). Set by SealAndRemove once the terminal-stamped snapshot has
	// been written and removed; from then on every Persist returns ErrRunSealed
	// WITHOUT writing, so a transition's in-flight Persist can never re-create
	// the snapshot the claim just deleted (F27). Never serialised — the durable
	// equivalent is the Terminal field the seal just wrote. Read by
	// persistLocked only, inside its own rs.mu critical section, so the check
	// and the write cannot be separated by a scheduler.
	sealed bool
}

// StageOutputBufferLineLimit caps each captured tail at this many lines
// (Issue #3001). Combined with a per-line byte budget elsewhere this keeps
// each per-stage tail bounded to ~200KB.
const StageOutputBufferLineLimit = 200

// StageOutputBufferByteCap is the absolute upper bound applied to any single
// captured tail to defend against pathological log lines. (Issue #3001)
const StageOutputBufferByteCap = 200 * 1024 // 200KB

// PhaseRecord records the lifecycle of a single phase within a stage.
type PhaseRecord struct {
	Stage PipelineStage `json:"stage"`
	Name  string        `json:"name"`
	Index int           `json:"index"`
	Total int           `json:"total"`
	// Status is the phase's lifecycle state. Until #1026 the "skipped" value
	// here was aspirational — no writer produced one, and "failed" did not
	// exist at all, so a failing phase was indistinguishable from a running one.
	// "abandoned" is a phase the stage got past without ever completing (#1009):
	// it sat "running" for twenty-four minutes and the stage then finished, so
	// leaving it running told every reader the run was stuck there.
	//
	// "unreported" (#1246) is the honest end-of-stage back-fill: the stage
	// finished having never said anything about this phase. That is NOT the
	// same claim as "skipped", which asserts the stage decided not to run it.
	// The back-fill used to write "skipped" for both, so a feature-dev that
	// demonstrably ran Testing and Write Dev Context reported them as
	// deliberate skips — the phase markers are unconditional in the skill, and
	// the model simply emits them in only ~11% of runs. A reader cannot act on
	// a distinction the record does not draw.
	// "superseded" (#1850) is a phase ATTEMPT that was displaced rather than
	// judged: the deterministic runner started it, declined to finish it and
	// punted to the LLM path, which then performs the same phase for real.
	// That used to be recorded "failed", which is a verdict on the phase and
	// not on the attempt — so pr-merge exited 0, merged the PR, and still
	// carried a `failed` freshness-check that a human could not tell from a
	// genuine failure without opening this file. A status that contradicts its
	// own stage's exit code is worse than no status at all.
	//
	// "degraded" (#1850) is the other half of that contract: a phase that
	// genuinely did not succeed on a stage that deliberately succeeded anyway.
	// pr-create's write-context is the real case — pr-{N}.json failed to
	// write, the PR exists, and the runner returns success-with-warning
	// because pr-merge degrades to a punt when the file is missing. The phase
	// keeps its real start, its real duration and the fact that it did not
	// succeed; what it loses is the claim that the RUN failed here, which is
	// the claim `failed` makes to every reader of the tree.
	Status      string     `json:"status"` // "running" | "complete" | "passed" | "skipped" | "unreported" | "failed" | "abandoned" | "superseded" | "degraded"
	StartedAt   time.Time  `json:"startedAt"`
	CompletedAt *time.Time `json:"completedAt,omitempty"`
}

// EscalationRecord records a model escalation event during pipeline execution.
type EscalationRecord struct {
	Stage     PipelineStage `json:"stage"`
	FromModel string        `json:"fromModel"`
	ToModel   string        `json:"toModel"`
	Reason    string        `json:"reason"`
	At        time.Time     `json:"at"`
}

// EscalationReasonModelUnavailable is the Reason the sticky model-unavailable
// downgrade (#42) records — the only reason any writer puts on an
// EscalationRecord today. The STRING VALUE is existing on-disk telemetry
// vocabulary and must not change; #446 named it so the two scheduler
// construction sites and the history writer stop spelling it out
// independently. It is mapped onto the model_selection vocabulary by
// modelSelectionSourceForEscalationReason (model_selection_source.go) — the
// history record never carries a raw reason string.
const EscalationReasonModelUnavailable = "model_unavailable"

// The UPWARD escalation reasons (#463) — one per site that raises the model
// tier. Until they existed, only the two model-unavailable DOWNGRADE sites
// appended to EscalationHistory at all: every upward escalation called
// RetryEngine.RecordEscalation, which increments a process-memory counter
// nothing persists, and stopped there. Three records lied as a result —
// AttemptsUntilSuccess undercounted by the escalation count, an upward-escalated
// stage's model was attributed to "scheduler" as though nothing had substituted
// it, and the "escalation" member of the model-selection vocabulary could not
// fire for the one case it names.
//
// Each value is a distinct CAUSE, not a synonym: they are the four different
// answers to "why did this run end up on a stronger model", and collapsing them
// would make the record unable to distinguish a stage that failed from one that
// merely produced no output.
const (
	// EscalationReasonStageFailed — the stage exited non-zero and a stronger
	// model may succeed where this one did not. Both dispatch paths raise it:
	// the Go-direct scheduler and the IPC runner.
	EscalationReasonStageFailed = "stage_failed"
	// EscalationReasonMissingOutput — the stage exited 0 but wrote no output
	// context. Distinct from a failure: the model believed it had finished.
	EscalationReasonMissingOutput = "missing_output"
	// EscalationReasonBudgetStall — a stall-kill with more than half the
	// budget ceiling already consumed, where a stronger model is a better bet
	// than another retry on the same one.
	EscalationReasonBudgetStall = "budget_stall"
)

// EscalationReasons is the closure list for EscalationRecord.Reason: every
// reason a writer emits MUST be listed here. It exists because the record keeps
// no other copy of the reason — modelSelectionSourceForEscalationReason
// collapses it into `model_selection.source`, and no V2/V3 field carries the
// raw string — so a reason that silently falls into the ModelSourceEscalation
// catch-all is not merely coarsened, it is unrecoverable from the record.
//
// TestEscalationReasonsAreDeliberatelyLabeled walks this list and fails for any
// member that maps to ModelSourceEscalation, so adding a reason constant forces
// a labeling decision at test time instead of absorbing it. Answering "the
// catch-all is right for this one" is a one-line allowlist entry in that test.
var EscalationReasons = []string{
	EscalationReasonModelUnavailable,
	EscalationReasonStageFailed,
	EscalationReasonMissingOutput,
	EscalationReasonBudgetStall,
}

// StageResult records the outcome of a completed stage.
type StageResult struct {
	Stage         PipelineStage `json:"stage"`
	StartedAt     time.Time     `json:"startedAt"`
	Duration      time.Duration `json:"duration"`
	ExitCode      int           `json:"exitCode"`
	InputTokens   int           `json:"inputTokens"` // combined: actual input + cache read
	OutputTokens  int           `json:"outputTokens"`
	CacheRead     int           `json:"cacheRead"` // cache read tokens (subset of InputTokens)
	CacheCreation int           `json:"cacheCreation"`
	CostUSD       float64       `json:"costUsd"`
	// CostSource records HOW CostUSD was priced (Issue #682): CostSourceNative
	// (CompleteStageWithCost's CLI-reported figure), CostSourceComputed
	// (CompleteStage, rate-card resolved), CostSourceUnknown (CompleteStage,
	// registry lookup missed — mirrors CostUnstamped below), or
	// CostSourceDeterministic (CompleteStage, no model dispatched at all —
	// an exact $0 that is NOT unstamped, #890). Carried onto
	// V2StageTokens.CostSource by BuildV2Record so it reaches the durable
	// history record TypeScript's HistoryStageTokenUsageSchema validates.
	CostSource string `json:"costSource,omitempty"`
	// CostUnstamped is true when CostUSD is NOT a priced figure: the serving
	// adapter's provider/model could not be resolved against the registry, so
	// CostUSD is a placeholder 0 rather than a fabricated price (#585). Never
	// set for the local-provider (ollama/lm-studio) $0, which is a genuine,
	// intentional cost — see tokens.CalculateCostFor — and never for
	// the deterministic $0 of a stage that dispatched no model at all (#890),
	// which is genuine in exactly the same sense and is labeled
	// CostSourceDeterministic instead.
	CostUnstamped bool `json:"costUnstamped,omitempty"`
}

// NewRuntimeState creates a new runtime state for a pipeline execution.
//
// runID is the run identity (ADR-017 Decision 1). It is a CONSTRUCTOR
// ARGUMENT, not a settable field: RunID is immutable after construction and
// there is no setter. The constructor stores whatever it is given and does NOT
// validate — the refusal lives in Persist, which will not write a state it
// cannot name. That split is deliberate: identity-less construction stays legal
// for the two sites that genuinely have no identity to offer (both of which are
// unpersistable by design, and both of which ADR-017 step 4 deletes), while
// nothing identity-less can ever reach disk.
//
// The constructing process stamps itself as the run's OWNER (#557). Minting the
// runtime is what ownership means on this path: this process holds the only
// object that can be sealed, and it is the one that will keep persisting the
// snapshot. Adoption is the other way in, and it goes through AdoptOwnership.
func NewRuntimeState(repo string, issueNumber int, itemID, runID string) *RuntimeState {
	return &RuntimeState{
		Repo:        repo,
		IssueNumber: issueNumber,
		ItemID:      itemID,
		RunID:       runID,
		OwnerPID:    os.Getpid(),
		StartedAt:   time.Now(),
		StageErrors: make(map[string]string),
	}
}

// MarkTerminal latches the durable half of the terminal latch (ADR-017
// Decision 5, claim step 1c): the run has reached its terminal event and will
// accept no further mutations. outcome is the terminal outcome string recorded
// alongside the marker; it is advisory and may be empty.
//
// The latch is one-way. There is no ClearTerminal, and Persist keeps writing
// until SealAndRemove sets the in-memory `sealed` flag — a Persist that lands
// between MarkTerminal and the seal marshals `terminal: true`, so even the
// snapshot it writes is one that adoption refuses and the reconciler removes
// without emitting. A resurrection that cannot rehydrate is not a resurrection.
func (rs *RuntimeState) MarkTerminal(outcome string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.markTerminalLocked(outcome)
}

// ClaimTerminal is claim steps 1b–1d of ADR-017 Decision 5 as ONE critical
// section under rs.mu, and it exists because rs.mu is unexported: the claim
// lives in internal/ipc, which cannot hold this mutex itself, so the three
// mutations the sequence declares to be atomic have to be composed here or they
// are not atomic at all.
//
//	1b. replay the dispatcher's terminal payload (#309) — these are the LAST
//	    mutations the run will ever accept, and they run INSIDE the claim rather
//	    than before it: latching first would refuse them (silently dropping
//	    execution_path / punt_reason from every extension-path history record),
//	    and running them before the claim but outside the lock reintroduces the
//	    unlocked resolve-then-mutate window Decision 5 exists to delete;
//	1c. latch the DURABLE half of the terminal latch (the registry's
//	    runEntry.terminal is the caller's to set, in the same runtimesMu hold);
//	1d. snapshot, so the seconds of unlocked work that follow run against a copy
//	    and never against the live pointer.
//
// The caller holds runtimesMu across this call — lock order runtimesMu → rs.mu,
// never the reverse. This is the one exported RuntimeState method the claim
// invokes under runtimesMu, and it is sound for the reason C16's rule is really
// about: it ACQUIRES rs.mu once from a caller that holds no rs.mu, so there is
// no re-entry and no cycle.
//
// Both maps are keyed by stage name and may be nil; the …Locked recorders ignore
// empty values, so an absent map is a no-op.
//
// outcomeFor derives the terminal outcome string from the run's terminating
// stage. It is a callback rather than a plain string because the caller's
// outcome depends on that stage (#266's pr-merge ground truth) and reading the
// stage before the claim would put a resolve-then-mutate window back exactly
// where Decision 5 removed one. It must be pure and must not touch this
// RuntimeState — it runs inside rs.mu. nil records an empty outcome.
func (rs *RuntimeState) ClaimTerminal(executionPaths, puntReasons map[string]string, outcomeFor func(stage PipelineStage) string) *RuntimeState {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for stg, path := range executionPaths {
		rs.recordExecutionPathLocked(PipelineStage(stg), path)
	}
	for stg, reason := range puntReasons {
		rs.recordStagePuntReasonLocked(PipelineStage(stg), reason)
	}
	outcome := ""
	if outcomeFor != nil {
		outcome = outcomeFor(rs.Stage)
	}
	rs.markTerminalLocked(outcome)
	return rs.snapshotLocked()
}

// markTerminalLocked is MarkTerminal's body for callers that already hold rs.mu
// — the claim sequence's step 1c calls this form, because sync.Mutex is not
// reentrant (C16, F36).
func (rs *RuntimeState) markTerminalLocked(outcome string) {
	if rs.Terminal {
		return
	}
	now := time.Now().UTC()
	rs.Terminal = true
	rs.TerminalAt = &now
	rs.TerminalOutcome = outcome
}

// MarkAbandoned stamps the durable abandonment marker (ADR-017 7.1): the
// force-clear funnel gave up on this DISPATCH. The run may still be alive and
// streaming, so this is emphatically not terminality — the reconciler needs
// TWO independent conditions (abandoned AND outside the liveness window) before
// it removes such a snapshot, and a fresh abandoned run keeps its crash
// snapshot (the F4 correction).
//
// There is no ClearAbandoned by design: no transition, phase or progress call
// resets the flag, so a live abandoned run's next Persist cannot erase it.
func (rs *RuntimeState) MarkAbandoned(at time.Time, reason string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.markAbandonedLocked(at, reason)
}

// markAbandonedLocked is MarkAbandoned's body for callers already holding rs.mu.
func (rs *RuntimeState) markAbandonedLocked(at time.Time, reason string) {
	if rs.Abandoned {
		return
	}
	stamp := at.UTC()
	rs.Abandoned = true
	rs.AbandonedAt = &stamp
	rs.AbandonedReason = reason
}

// SetStageChild records the PID of the stage's child process (ADR-017 7.2).
//
// Wired in step 5: pipeline.notifyStageTransition feeds it the wire's stagePid
// on every extension-path transition. Deliberately NOT SetProcess, which also
// writes WorktreeDir — this is the one-field setter. A stage's terminal
// transition sends 0, so a finished child cannot vouch for the run and the
// PID-reuse window is bounded by one stage rather than by the whole run.
//
// BOTH PATHS USE IT (#534). The extension path writes the wire's pid here; the
// scheduler path writes only the ZERO, from runPipeline's stage-start persist,
// where runtime.PID still holds the previous stage's exited child (SetProcess in
// internal/execution/manager.go runs after cmd.Start(), and the scheduler then
// blocks until that stage exits). The scheduler's LIVE pid still arrives solely
// through SetProcess; nothing but that zero is written from this seam on the
// scheduler arm, so the two writers cannot fight over a pid value.
//
// The value reaches disk through the caller's existing Persist — the transition
// handler's on the extension path, the stage-start persist's on the scheduler
// path. No persist site exists for this setter alone, which is what makes the
// liveness ladder's arm 3 cheap.
func (rs *RuntimeState) SetStageChild(pid int) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.setStageChildLocked(pid)
}

// setStageChildLocked is SetStageChild's body for callers already holding rs.mu.
func (rs *RuntimeState) setStageChildLocked(pid int) {
	rs.PID = pid
}

// StageChildPID reads the recorded pid under rs.mu — ladder arm 3 (ADR-017 7.2)
// asking a LIVE runtime whether its stage child is still there. A lock-safe
// single-field read rather than Snapshot(), for TargetRepo's reason: deep-copying
// every stage record to read one int is a cost that scales with the run.
//
// The reconciler's own arm 3 reads PID off a snapshot it loaded from disk, where
// no mutex applies; this is the registry-side reader.
func (rs *RuntimeState) StageChildPID() int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.PID
}

// SeedRunContext fills the run's descriptive fields from a transition that
// carries them and returns the run's resulting Repo.
//
// Latest-wins for Branch; first-wins for Repo and Title, because the run's
// target repo is resolved asynchronously by the dispatcher and the first
// transition to carry it is the authority (#307's persist gate depends on it).
//
// It exists so the IPC transition handler stops writing these fields directly:
// they are run CONTENT, owned by rs.mu (ADR-017 Decision 12), and the handler
// held the REGISTRY's mutex while writing them — a torn read against any
// concurrent snapshotLocked/persistLocked, on fields that end up in every byte
// the run writes.
func (rs *RuntimeState) SeedRunContext(repo, title, branch string) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if title != "" && rs.Title == "" {
		rs.Title = title
	}
	if branch != "" {
		rs.Branch = branch
	}
	if repo != "" && rs.Repo == "" {
		rs.Repo = repo
	}
	return rs.Repo
}

// TargetRepo returns the run's target repo under rs.mu, or "" before a
// repo-carrying transition has seeded one.
//
// It exists because SeedRunContext WRITES Repo under rs.mu (ADR-017 Decision
// 12: repo is run CONTENT), so every reader outside the constructor path must
// take the same mutex — the IPC transition handler and the progress handler run
// in separate goroutines and the race detector proves the unlocked read. A
// lock-safe single-field read rather than Snapshot(): the progress path calls it
// at >= 1 per 5s per run, and deep-copying every stage record to read one string
// is a cost that scales with the run (the same argument FeatureBranch makes).
func (rs *RuntimeState) TargetRepo() string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.Repo
}

// IsTerminal reports whether the durable terminal marker is latched.
func (rs *RuntimeState) IsTerminal() bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.Terminal
}

// CurrentStage returns the stage most recently begun by BeginStage, or "" when
// none has been begun.
func (rs *RuntimeState) CurrentStage() PipelineStage {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.Stage
}

// IsSealed reports whether SealAndRemove has run on this object. In-memory
// only — a fresh process that loads the same snapshot sees Terminal, not this.
func (rs *RuntimeState) IsSealed() bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.sealed
}

// OwnedByThisProcess reports whether this process may perform the run's
// destructive, file-owning operation (SealAndRemove) — see OwnerPID and #557.
//
// True in all three of the ordinary cases: this process minted the runtime, the
// snapshot records no owner at all, or the recorded owner has exited. It is
// false ONLY while a different, still-running process owns the run.
func (rs *RuntimeState) OwnedByThisProcess() bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	_, foreign := rs.liveForeignOwnerLocked()
	return !foreign
}

// liveForeignOwnerLocked answers one question: does a DIFFERENT, still-running
// process own this run? Caller holds rs.mu.
//
// The probe is runstate.ProcessAlive, the ONE liveness probe (#341) — a second
// copy of that decision is two answers to "is the writer still there?" waiting
// to disagree.
//
// PID REUSE FAILS IN THE SAFE DIRECTION and that is why a bare pid suffices. A
// recycled pid makes a gone owner look alive, which SKIPS a seal: the snapshot
// is left non-terminal for the reconciler's ladder and retention table to
// dispose of, which is the pre-#557 disposition of every scheduler-path run
// anyway. The opposite error — a live owner read as gone — is the resurrection
// this refusal exists to prevent, and no pid accident produces it.
func (rs *RuntimeState) liveForeignOwnerLocked() (pid int, foreign bool) {
	if rs.OwnerPID == 0 || rs.OwnerPID == os.Getpid() {
		return rs.OwnerPID, false
	}
	return rs.OwnerPID, runstate.ProcessAlive(rs.OwnerPID)
}

// AdoptOwnership transfers ownership of a REHYDRATED snapshot to this process
// when the process that owned it is gone, and reports the owner it replaced.
//
// It is the second way a process comes to own a run (NewRuntimeState is the
// first), and it is what keeps the invariant statable as AT MOST ONE live owner
// per run identity: without it, two processes could each adopt one dead owner's
// snapshot, each be allowed to seal, and the second one's seal would resurrect
// through the first one's unsealed runtime — the same defect as #557 with the
// scheduler replaced by another adopter.
//
// A LIVE foreign owner is left exactly as it is. Adoption is not a takeover:
// the whole point is that this process must keep naming the owner it found, so
// its own seal stays refused for as long as that owner is running.
func (rs *RuntimeState) AdoptOwnership() (previous int, moved bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if _, foreign := rs.liveForeignOwnerLocked(); foreign {
		return rs.OwnerPID, false
	}
	self := os.Getpid()
	if rs.OwnerPID == self {
		return rs.OwnerPID, false
	}
	previous = rs.OwnerPID
	rs.OwnerPID = self
	return previous, true
}

// BeginStage marks the start of a new pipeline stage.
//
// A CLEAR SITE for the CompletedStages contract (#556); RecordBacktrack is the
// other, for the whole range a rewind repeats (#2844). An entry means "this
// stage's MOST RECENT attempt completed", so beginning a stage that is already
// booked as complete must un-book it: the retry engine rewinds `stageIdx` on a
// backtrack and re-dispatches an earlier stage, and until this moved, that
// stage stayed in CompletedStages for the whole of its second attempt.
//
// The consumer that made this a defect rather than a nicety is the extension.
// PipelineStateService.applyRuntimeSnapshot paints completedStages FIRST and
// only then marks `stage` running, guarded by `!stages[goState.stage]` — a
// guard that is correct and must stay, because it is what stops a terminal
// snapshot (whose `stage` is the last completed stage) flipping a finished row
// back to running. With the stage present in both, the guard was false and a
// re-dispatched stage rendered COMPLETE for its entire second attempt: the
// operator watched a stage they could not see running, and #534's fix survived
// on the rewind path.
//
// Displaced attempts MOVE to SupersededStages rather than being dropped; see
// the field comment for why deleting them would corrupt the cost record.
func (rs *RuntimeState) BeginStage(stage PipelineStage) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.Stage = stage
	rs.StageStart = time.Now()
	// A no-op ends the run it books, so a stage that begins is not one
	// (#3487). Every retry, escalation, relap and resume passes through here.
	rs.PartialNoOp = false

	// Un-book any completed attempt of this stage. Almost always zero or one
	// entry, but the loop is written for N because nothing prevents a run
	// backtracking through the same stage twice.
	rs.supersedeCompletedLocked(func(s PipelineStage) bool { return s == stage })

	// Displace the previous attempt's phase records for the same reason and by
	// the same rule (#1850). Un-booking the StageResult and leaving the phase
	// records behind left the two halves of one stage's record describing
	// different attempts: the header said "running, attempt 2" and the phase
	// rows still carried attempt 1's verdicts, including its failures.
	//
	// Every downstream consumer reads PhaseHistory positionally by stage+name
	// — the tree's per-stage rows, BuildV2Record's V2StageDetail.Phases, and
	// the first-writer-wins guards in SkipPhase/UnreportedPhase — so a stale
	// record does not merely sit there. It OUTRANKS the new attempt: those two
	// guards return early on any existing stage+name match, so attempt 2's
	// honest record was silently discarded in favour of attempt 1's.
	keptPhases := rs.PhaseHistory[:0]
	for _, p := range rs.PhaseHistory {
		if p.Stage == stage {
			rs.SupersededPhaseHistory = append(rs.SupersededPhaseHistory, p)
			continue
		}
		keptPhases = append(keptPhases, p)
	}
	rs.PhaseHistory = keptPhases
}

// supersedeCompletedLocked moves every completed attempt of a stage match
// accepts from CompletedStages to SupersededStages, keeping order. The caller
// holds rs.mu.
func (rs *RuntimeState) supersedeCompletedLocked(match func(PipelineStage) bool) {
	kept := rs.CompletedStages[:0]
	for _, sr := range rs.CompletedStages {
		if match(sr.Stage) {
			rs.SupersededStages = append(rs.SupersededStages, sr)
			continue
		}
		kept = append(kept, sr)
	}
	rs.CompletedStages = kept
}

// CompleteStage records the completion of the current stage.
// model is the AI model used (e.g., "claude-sonnet-4-6"). adapter is the
// execution adapter that served the stage (e.g., "claude", "grok",
// "codex") — it selects the PROVIDER cost is priced against (#585), so a
// grok-served stage prices at grok's registry rates even when model is
// still a bare routing-tier alias ("sonnet") the CLI stream never resolved
// to a concrete id. adapter == "" keeps the pre-#585 anthropic-default
// pricing, byte-identical for any caller not yet carrying adapter context.
// If the (adapter's provider, model) pair cannot be resolved, cost is
// recorded as explicitly unstamped rather than a fabricated $0 or another
// provider's rate — see tokens.CalculateCostFor.
//
// counts carries every billable pool (#358): taking input/output alone here
// while the caller's other cost path prices cache would produce two different
// costs for one stage. Cache creation is also persisted on StageResult so the
// history writer can retain it per stage and in run totals (#390).
//
// counts.Input is NON-cached input (what CalculateCost prices at the base
// rate), but StageResult.InputTokens is the COMBINED count with CacheRead as a
// subset — readers subtract (history.go does `InputTokens - CacheRead`) and
// divide by it for the cache-hit rate. So the recorded input adds CacheRead
// back in, exactly as CompleteStageWithCost does.
func (rs *RuntimeState) CompleteStage(exitCode int, counts tokens.TokenCounts, model, adapter string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()

	// Settle the stage's phase records at this boundary (#1885): complete and
	// back-fill on success, abandon-only on failure. See
	// settleStagePhasesLocked for the two arms' rationale.
	rs.settleStagePhasesLocked(rs.Stage, exitCode)

	counts = rs.consumeCurrentStageTokenCountsLocked(counts)
	cost, stamped := tokens.CalculateCostFor(adapter, model, counts)
	// stamped mirrors !CostUnstamped exactly (both come from the same
	// CalculateCostFor call) — so CostSource and CostUnstamped can
	// never disagree about whether this occurrence was priced (#682).
	costSource := CostSourceComputed
	if !stamped {
		costSource = CostSourceUnknown
	}
	// A stage that dispatched NO model is not an unpriceable stage (#890).
	// No model name and not one billable token means nothing was sent to any
	// provider: the deterministic bookends and the deterministic execution
	// paths of pr-create / pr-merge all land here. CalculateCostFor
	// still reports stamped=false for them, because ("", "") resolves against
	// no rate card — but that is a lookup that never had anything TO find,
	// not the registry miss CostUnstamped was built to flag. With every pool
	// at zero the price is exactly $0 under every rate card in the registry,
	// so there is no placeholder here that a real figure could have replaced,
	// which is the entire premise of the unstamped contract (#585).
	//
	// Four such stages appear in every run, so leaving them unstamped made
	// the run-level OR true unconditionally and self-invalidated every
	// `cost by-class` bucket. The label stays DISTINCT from the priced-$0
	// cases so the durable record can still tell "ran nothing" from "ran
	// something we could not price".
	//
	// Deliberately narrow: a stage that names a model keeps whatever
	// stamped-ness the registry gives it, even at zero tokens. Both
	// conditions must hold, so this cannot absorb a real dispatch whose
	// token attribution merely went missing unless that dispatch ALSO lost
	// its model name — and such a record has no evidence of a dispatch at all
	// left in it.
	if model == "" && counts.Input == 0 && counts.Output == 0 && counts.CacheRead == 0 &&
		counts.CacheCreation5m == 0 && counts.CacheCreation1h == 0 {
		cost, stamped, costSource = 0, true, CostSourceDeterministic
	}
	rs.completeStageInternalLocked(
		exitCode,
		counts.Input+counts.CacheRead,
		counts.Output,
		counts.CacheRead,
		counts.CacheCreation5m+counts.CacheCreation1h,
		cost,
		!stamped,
		costSource,
	)
}

// CompleteStageWithCost records stage completion using the actual cost from
// Claude CLI (total_cost_usd) instead of recalculating from token counts.
// This is more accurate because it accounts for cache_read tokens at their
// lower per-token rate. cacheCreationTokens accepts the optional flat cache
// creation total from completion paths that do not carry the TTL split.
func (rs *RuntimeState) CompleteStageWithCost(exitCode, inputTokens, outputTokens, cacheReadTokens int, actualCostUsd float64, cacheCreationTokens ...int) {
	rs.mu.Lock()
	defer rs.mu.Unlock()

	// Settle the stage's phase records at this boundary (#1885). This path
	// previously called neither closeRunningPhasesLocked nor any successor: a
	// stray running phase on a native-cost completion (the common case for
	// agentic stages) was never even settled to `abandoned` — it stayed
	// "running" forever.
	rs.settleStagePhasesLocked(rs.Stage, exitCode)

	counts := tokens.TokenCounts{
		Input:     inputTokens,
		Output:    outputTokens,
		CacheRead: cacheReadTokens,
	}
	if len(cacheCreationTokens) > 0 && cacheCreationTokens[0] > 0 {
		// A legacy unsplit total is conservatively attributed to the cheaper
		// 5-minute tier. Executor handoffs with an explicit split merge below.
		counts.CacheCreation5m = cacheCreationTokens[0]
	}
	counts = rs.consumeCurrentStageTokenCountsLocked(counts)
	rs.completeStageInternalLocked(
		exitCode,
		counts.Input+counts.CacheRead,
		counts.Output,
		counts.CacheRead,
		counts.CacheCreation5m+counts.CacheCreation1h,
		actualCostUsd,
		false,            // the CLI-reported actual cost is always a priced figure
		CostSourceNative, // by definition — this IS the vendor-reported cost (#682)
	)
}

// RecordStageTokenCounts stages executor-observed cache pools for the matching
// completion call. Repeated observations merge by per-pool max so overlapping
// sources cannot double-count the same stream snapshot.
func (rs *RuntimeState) RecordStageTokenCounts(stage PipelineStage, counts tokens.TokenCounts) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.pendingStageTokenCounts == nil {
		rs.pendingStageTokenCounts = make(map[PipelineStage]tokens.TokenCounts)
	}
	current := rs.pendingStageTokenCounts[stage]
	current.CacheRead = max(current.CacheRead, counts.CacheRead)
	current.CacheCreation5m = max(current.CacheCreation5m, counts.CacheCreation5m)
	current.CacheCreation1h = max(current.CacheCreation1h, counts.CacheCreation1h)
	rs.pendingStageTokenCounts[stage] = current
}

// consumeCurrentStageTokenCountsLocked merges and consumes the current stage's
// executor handoff. The caller holds rs.mu through the matching stage booking,
// so a concurrent duplicate completion cannot win the idempotency race after
// this method has removed the pending counts.
func (rs *RuntimeState) consumeCurrentStageTokenCountsLocked(direct tokens.TokenCounts) tokens.TokenCounts {
	pending := rs.pendingStageTokenCounts[rs.Stage]
	delete(rs.pendingStageTokenCounts, rs.Stage)
	direct.CacheRead = max(direct.CacheRead, pending.CacheRead)

	// The scheduler's calculated-cost path carries the same creation tokens as
	// one UNSPLIT 5m total, while the executor handoff carries their real TTL
	// split. Per-pool max would therefore book the same tokens twice. Prefer the
	// richer pending split and assign only a larger direct total's remainder to
	// 5m; with no handoff, preserve the direct counts as-is.
	pendingCreation := pending.CacheCreation5m + pending.CacheCreation1h
	if pendingCreation > 0 {
		directCreation := direct.CacheCreation5m + direct.CacheCreation1h
		direct.CacheCreation5m = pending.CacheCreation5m + max(0, directCreation-pendingCreation)
		direct.CacheCreation1h = pending.CacheCreation1h
	}
	return direct
}

// completeStageInternalLocked appends one completed occurrence. The caller
// holds rs.mu so pending-token consumption and the idempotency decision are one
// atomic transaction.
func (rs *RuntimeState) completeStageInternalLocked(exitCode, inputTokens, outputTokens, cacheReadTokens, cacheCreationTokens int, cost float64, costUnstamped bool, costSource string) {
	// No-stage-begun guard (#2536): a completion that arrives before any
	// BeginStage has no stage name and no start time, so booking it would
	// record Stage "" with Duration time.Since(time.Time{}) — MaxInt64 — and
	// skew every duration-based health finding. Book nothing, retire nothing.
	if rs.Stage == "" || rs.StageStart.IsZero() {
		log.Printf("state: WARNING: stage completion with no stage begun (stage=%q, start=%v) — not booked",
			rs.Stage, rs.StageStart)
		return
	}

	// Idempotency guard (#230): if this exact stage occurrence was already
	// completed — same Stage AND the same BeginStage-stamped StageStart — skip
	// it so a residual double-complete yields exactly one completedStages entry
	// and never double-counts tokens/cost. A legitimate retry re-runs
	// BeginStage, which advances StageStart, so its completion carries a
	// distinct StartedAt and still appends.
	if n := len(rs.CompletedStages); n > 0 {
		last := rs.CompletedStages[n-1]
		if last.Stage == rs.Stage && last.StartedAt.Equal(rs.StageStart) {
			return
		}
	}
	// The same occurrence may already have been moved by RecordBacktrack
	// (#2844): a late duplicate must not book the rewound stage complete again
	// or count its cost twice.
	for _, sr := range rs.SupersededStages {
		if sr.Stage == rs.Stage && sr.StartedAt.Equal(rs.StageStart) {
			return
		}
	}

	// THE CLEAR SITE for the StageErrors contract (#407): an entry means "this
	// stage's MOST RECENT attempt failed" (or that the pipeline refused before
	// the stage could attempt at all), so a SUCCEEDING completion for the stage
	// retires the previous attempt's entry. Without a clear site StageErrors
	// was write-only in production — the only writer was SetStageError and
	// nothing ever removed a key — so a stage that failed and then succeeded on
	// retry sat in BOTH CompletedStages and StageErrors for the rest of the
	// run. Both TS snapshot appliers apply stageErrors AFTER completedStages,
	// so that stage rendered "failed" forever; countFailedStages saw it, and
	// outcomeDisplay downgraded a fully green run to "Complete — 1 stage
	// failed" plus a contradiction warning. history.go's V2 stage detail
	// stamped it "failed" in the durable record too.
	//
	// TWO conditions guard the delete, and both are load-bearing:
	//
	//   exitCode == 0 — a FAILING booking must clear nothing. The Go scheduler
	//   books every stage's exit at the top of its post-run block, then EMITS
	//   pipeline.stateChanged and PERSISTS the runtime to disk, and only after
	//   that reaches the branches that call SetStageError. An unconditional
	//   clear therefore broadcast and wrote to disk a retry whose second
	//   attempt had just failed as "complete, no error" — both TS appliers
	//   render that green and countFailedStages returns 0. With the gate, the
	//   previous attempt's entry survives that window until SetStageError
	//   overwrites it with the new attempt's text.
	//
	//   after the #230 guard — a completion the guard suppresses books nothing,
	//   so it must retire nothing. Clearing ahead of the guard laundered a
	//   stage whose only booked occurrence exited 1 into a "complete" durable
	//   record: BuildV2Record never reads StageResult.ExitCode, it stamps
	//   "complete" for every CompletedStages entry and only a StageErrors entry
	//   flips it to "failed" (internal/state/history.go, "Check for stage
	//   error").
	//
	// No call ORDER between a failure path's booking and its SetStageError is
	// load-bearing any more — a failing booking clears nothing, so neither
	// sequence can lose the error. Do not reintroduce that argument.
	//
	// SETTLED (#407): recovery is NOT a distinct UI state and gets no
	// StageResult field. A stage that failed and then succeeded renders as
	// plain success; the failure-then-recovery history already lives in the
	// retry-engine records, the outcome records, and the stage exit records.
	// Do not reintroduce a "recovered" status here.
	if exitCode == 0 {
		delete(rs.StageErrors, string(rs.Stage))
		delete(rs.StageHostSlept, string(rs.Stage))
		delete(rs.StageOperatorStopped, string(rs.Stage))
		// THE CLEAR SITE for the phase-verdict contract (#1850): a phase
		// cannot report `failed` on a stage whose exit code is 0 and whose
		// StageErrors entry is empty — which, one line up, is exactly the
		// state this branch has just established.
		//
		// The two production paths that could produce that contradiction are
		// both fixed at their source: BeginStage now displaces a previous
		// attempt's records, and a deterministic punt records `superseded`
		// rather than `failed`. This is the invariant those fixes serve,
		// asserted where it becomes decidable rather than left implicit in
		// them — a third path added later inherits it for free.
		//
		// It DOWNGRADES rather than deletes, and downgrades to `degraded`
		// rather than `unreported`: the record has a real start, a real
		// duration and real evidence that an attempt happened and did not
		// succeed. Rewriting it to `unreported` would claim the stage never
		// said anything about the phase, which is the one thing we know is
		// false. Dropping it would destroy the evidence outright.
		//
		// `degraded` is not a euphemism for `failed`. It is the exact state
		// pr-create's write-context lands in: pr-{N}.json did not write, the
		// PR exists, and the runner returns success-with-warning ON PURPOSE
		// because the downstream consumer (pr-merge) degrades gracefully to a
		// punt when the context file is missing. The stage's green is policy,
		// not an accident, so by this issue's own dichotomy it is the phase
		// VERDICT that must stop rendering as a failure — while still saying,
		// in one word and with its real duration attached, that this phase did
		// not succeed.
		rs.degradeFailedPhasesLocked(rs.Stage)
	}

	result := StageResult{
		Stage:         rs.Stage,
		StartedAt:     rs.StageStart,
		Duration:      time.Since(rs.StageStart),
		ExitCode:      exitCode,
		InputTokens:   inputTokens,
		OutputTokens:  outputTokens,
		CacheRead:     cacheReadTokens,
		CacheCreation: cacheCreationTokens,
		CostUSD:       cost,
		CostSource:    costSource,
		CostUnstamped: costUnstamped,
	}
	rs.CompletedStages = append(rs.CompletedStages, result)
	rs.InputTokens += inputTokens
	rs.OutputTokens += outputTokens
	rs.TotalCostUSD += cost
}

// LastStageDurationMs returns the wall-clock duration of the most recently
// completed stage in milliseconds, or 0 when no stage has completed yet.
// Mutex-safe — used by the IPC telemetry emitter to populate the platform's
// `stage_completed` durationMs field.
func (rs *RuntimeState) LastStageDurationMs() int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if len(rs.CompletedStages) == 0 {
		return 0
	}
	d := rs.CompletedStages[len(rs.CompletedStages)-1].Duration.Milliseconds()
	if d < 0 {
		return 0
	}
	return int(d)
}

// SkipStage records a skipped stage.
func (rs *RuntimeState) SkipStage(stage PipelineStage) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.SkippedStages = append(rs.SkippedStages, string(stage))
}

// IsStageSkipped reports whether the named stage was skipped on this run (its
// output context was never written). Used by skip-aware prerequisite resolution
// so a fast-tracked run (e.g. docs-only skips feature-planning + feature-validate)
// consumes the nearest upstream stage that actually ran instead of failing on a
// missing context file.
func (rs *RuntimeState) IsStageSkipped(stage PipelineStage) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for _, s := range rs.SkippedStages {
		if s == string(stage) {
			return true
		}
	}
	return false
}

// SetAuthoritativeChangeClass records the post-dev change classification on the
// runtime so it survives worktree archival and is read back at record time.
func (rs *RuntimeState) SetAuthoritativeChangeClass(class string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.AuthoritativeChangeClass = class
}

// SetActualLinesChanged records the pre-merge diff measurement on the runtime
// so terminal writers never have to recompute it after pr-merge. Negative
// values are invalid and leave the prior measurement untouched.
func (rs *RuntimeState) SetActualLinesChanged(lines int) {
	if lines < 0 {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.ActualLinesChanged = &lines
}

// SetWorktree stamps the run's worktree as soon as it is provisioned — BEFORE
// the child process exists (#399).
//
// The worktree is knowable the moment `git worktree add` returns, but the only
// writer used to be SetProcess, which runs after cmd.Start() succeeds. Every
// error exit in the window between the two (model validation, stdin/stdout/
// stderr pipes, the spawn itself) therefore left WorktreeDir empty on a run
// whose worktree exists on disk, and the scheduler's stageWorkspace fell back
// to the workspace root — so failure-path work (branch resolution, gates,
// cleanup) looked at the wrong tree.
//
// Deliberately NOT SetProcess, which also writes PID (the SetStageChild
// precedent): a run that never spawned must not acquire a process identity as
// a side effect of learning where its worktree is. Nothing may read a
// non-empty WorktreeDir as evidence that a child started — PID is that
// evidence, and it stays 0 here.
//
// Idempotent: RunStage's post-start SetProcess re-stamps the same path.
// SetMergedPR records that the run's PR is forge-confirmed MERGED (#2730), so a
// run still doing post-merge follow-up reads as that, not as waiting to merge.
func (rs *RuntimeState) SetMergedPR(pr int) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.MergedPR = pr
}

// SetMergeNoOp records that this run resumed at pr-merge and found the PR
// already merged (#2878). A run that did not resume there is not a no-op.
func (rs *RuntimeState) SetMergeNoOp() {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.MergeNoOp = rs.ResumedAtMerge
}

// SetResumedAtMerge records that the run skipped forward to pr-merge (#2878).
func (rs *RuntimeState) SetResumedAtMerge() {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.ResumedAtMerge = true
}

// SetReadyWithheld records that a partial delivery stays out of Ready (#2878).
func (rs *RuntimeState) SetReadyWithheld() {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.ReadyWithheld = true
}

func (rs *RuntimeState) SetWorktree(worktreeDir string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.WorktreeDir = worktreeDir
}

// SetProcess records the child process PID and worktree path.
func (rs *RuntimeState) SetProcess(pid int, worktreeDir string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.PID = pid
	rs.WorktreeDir = worktreeDir
}

// phaseStartDedupeWindow bounds BeginPhase's consecutive-duplicate guard.
// A marker sighted more than once for a single emission (command echo,
// tool_result stdout, text narration) arrives within seconds; a legitimate
// re-run of the same phase (stage retry) takes longer and follows other
// records. 60s absorbs the worst observed straggler (a buffered echo flushed
// 43s late in #217) without eating real re-runs.
const phaseStartDedupeWindow = 60 * time.Second

// BeginPhase records the start of a new phase within a stage.
//
// Consecutive duplicate guard (#217): skills emit markers via
// `printf '<!-- phase:start ... -->'`, and the extension may sight the same
// marker more than once in one tool call (command echo vs tool_result
// stdout). Only the immediately preceding record is compared — and only
// while it is still running and recent — so a later legitimate re-emission
// of the phase appends normally. Naive global dedupe would be wrong: stage
// retries re-emit markers for phases that genuinely run again.
//
// Settles the stage's previously active phase as `complete` before starting
// the next one (#1885, AC1), mirroring `phaseTracker.ts`'s `onPhaseDetected`:
// a phase transition IS the evidence the previous phase finished, and on the
// Go path nothing else ever said so — the previous phase sat "running" until
// the stage's own boundary settled it, which made every phase but the last
// one of a stage invisible as anything but "running" for the phase's own
// duration and then either "complete" (never, on this path) or "abandoned".
func (rs *RuntimeState) BeginPhase(stage PipelineStage, name string, index, total int) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if n := len(rs.PhaseHistory); n > 0 {
		last := rs.PhaseHistory[n-1]
		if last.Stage == stage && last.Name == name && last.Index == index &&
			last.Status == "running" && time.Since(last.StartedAt) < phaseStartDedupeWindow {
			return
		}
	}
	rs.completeRunningPhasesLocked(stage)
	rs.PhaseHistory = append(rs.PhaseHistory, PhaseRecord{
		Stage:     stage,
		Name:      name,
		Index:     index,
		Total:     total,
		Status:    "running",
		StartedAt: time.Now(),
	})
}

// CompletePhase marks the last running phase with the given name as complete.
func (rs *RuntimeState) CompletePhase(stage PipelineStage, name string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	// Walk backwards to find the most recent running phase matching name+stage.
	for i := len(rs.PhaseHistory) - 1; i >= 0; i-- {
		p := &rs.PhaseHistory[i]
		if p.Stage == stage && p.Name == name && p.Status == "running" {
			now := time.Now()
			p.Status = "complete"
			p.CompletedAt = &now
			return
		}
	}
}

// SkipPhase records a phase the stage decided not to run (#1026).
//
// PhaseRecord.Status has advertised "skipped" since it was written, and nothing
// ever produced one: the extension's skipPhase updated its own in-memory state,
// fired a view event, and sent no IPC at all. So the live GUI knew about a
// skipped phase and the durable record — the thing a retro or a survival
// verdict reads afterwards — did not. The two could not agree, by construction.
//
// A skip is terminal on arrival: there is no running record to close, so unlike
// CompletePhase this appends rather than amends. Idempotent on stage+name so a
// re-notification cannot double-count.
func (rs *RuntimeState) SkipPhase(stage PipelineStage, name string, index, total int) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for i := range rs.PhaseHistory {
		if rs.PhaseHistory[i].Stage == stage && rs.PhaseHistory[i].Name == name {
			return
		}
	}
	now := time.Now()
	rs.PhaseHistory = append(rs.PhaseHistory, PhaseRecord{
		Stage:       stage,
		Name:        name,
		Index:       index,
		Total:       total,
		Status:      "skipped",
		StartedAt:   now,
		CompletedAt: &now,
	})
}

// PassPhase records a phase the run advanced beyond without ever reporting it
// (#1924).
//
// Phases within a stage are an ORDERED list, so observing index N is itself
// evidence about every index below N: the run is past them. That is real
// information, available the moment N arrives, and it is what turns a handful
// of landmark observations into continuous live progress.
//
// It is deliberately NOT "complete". A completed phase was seen to run and seen
// to close; a passed one was only ever inferred from ordering. BeginPhase
// closing the previous running record as complete is evidence; this is not, and
// collapsing the two would manufacture completions the run cannot defend — the
// same mistake #1246 corrected when a back-fill claimed fourteen phases were
// skipped on a run whose own gate record proved two of them ran.
//
// It is also stronger than "unreported", which is what the end-of-stage
// back-fill writes: unreported carries no ordering claim at all, while passed
// says the run demonstrably moved beyond this phase DURING the stage. Both are
// terminal on arrival.
//
// Same append-and-idempotent shape as SkipPhase and UnreportedPhase: keyed on
// stage+name, and an existing record always wins because it carries evidence
// this one does not.
func (rs *RuntimeState) PassPhase(stage PipelineStage, name string, index, total int) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.passPhaseLocked(stage, name, index, total)
}

func (rs *RuntimeState) passPhaseLocked(stage PipelineStage, name string, index, total int) {
	for i := range rs.PhaseHistory {
		if rs.PhaseHistory[i].Stage == stage && rs.PhaseHistory[i].Name == name {
			return
		}
	}
	now := time.Now()
	rs.PhaseHistory = append(rs.PhaseHistory, PhaseRecord{
		Stage:       stage,
		Name:        name,
		Index:       index,
		Total:       total,
		Status:      "passed",
		StartedAt:   now,
		CompletedAt: &now,
	})
}

// UnreportedPhase records a phase the stage never reported (#1246).
//
// Distinct from SkipPhase by design. A skip is a decision the stage made and
// can defend; "unreported" is an absence of evidence, which is what the
// end-of-stage back-fill actually observes. Collapsing the two let the tree
// state that fourteen phases were skipped on a run whose own gate record and
// session log prove two of them ran.
//
// Same append-and-idempotent shape as SkipPhase: terminal on arrival, keyed on
// stage+name so a re-notification cannot double-count, and it never overwrites
// a phase that already has a real outcome — an existing record always wins,
// because it carries evidence this one does not.
func (rs *RuntimeState) UnreportedPhase(stage PipelineStage, name string, index, total int) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.unreportedPhaseLocked(stage, name, index, total)
}

// unreportedPhaseLocked is UnreportedPhase's body for callers already holding
// rs.mu — settleStagePhasesLocked's back-fill loop calls this form.
func (rs *RuntimeState) unreportedPhaseLocked(stage PipelineStage, name string, index, total int) {
	for i := range rs.PhaseHistory {
		if rs.PhaseHistory[i].Stage == stage && rs.PhaseHistory[i].Name == name {
			return
		}
	}
	now := time.Now()
	rs.PhaseHistory = append(rs.PhaseHistory, PhaseRecord{
		Stage:       stage,
		Name:        name,
		Index:       index,
		Total:       total,
		Status:      "unreported",
		StartedAt:   now,
		CompletedAt: &now,
	})
}

// ObservePhase records a terminal outcome ("complete" or "skipped") that the
// runner proved from the stage's artifacts after it exited (#1887), returning
// whether it wrote anything.
//
// First-writer-wins against every record that carries evidence: a marker, an
// inference result, a skip, a fail or a pass keeps its outcome. The one record
// it may replace is `unreported`, which by definition is the absence of
// evidence — the success boundary back-fills it before the stage gate (and so
// the reconciler) has run, and leaving it in place would discard the proof.
func (rs *RuntimeState) ObservePhase(stage PipelineStage, name string, index, total int, status string) bool {
	if status != "complete" && status != "skipped" {
		return false
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	now := time.Now()
	for i := range rs.PhaseHistory {
		p := &rs.PhaseHistory[i]
		if p.Stage != stage || p.Name != name {
			continue
		}
		if p.Status != "unreported" {
			return false
		}
		p.Status = status
		p.CompletedAt = &now
		return true
	}
	rs.PhaseHistory = append(rs.PhaseHistory, PhaseRecord{
		Stage:       stage,
		Name:        name,
		Index:       index,
		Total:       total,
		Status:      status,
		StartedAt:   now,
		CompletedAt: &now,
	})
	return true
}

// FailPhase closes the most recent running record for stage+name as failed
// (#1026), or appends a terminal record when the phase never started.
//
// The extension's failPhase was an empty body taking four arguments — it had a
// live caller, so a failing phase looked to every durable consumer exactly like
// a phase that was still running. That is worse than no record: `feature-dev`
// left sync-project-status in status "running" for twenty-four minutes, and
// nothing could distinguish "in progress" from "died here".
func (rs *RuntimeState) FailPhase(stage PipelineStage, name string, index, total int) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	now := time.Now()
	for i := len(rs.PhaseHistory) - 1; i >= 0; i-- {
		p := &rs.PhaseHistory[i]
		if p.Stage == stage && p.Name == name && p.Status == "running" {
			p.Status = "failed"
			p.CompletedAt = &now
			return
		}
	}
	rs.PhaseHistory = append(rs.PhaseHistory, PhaseRecord{
		Stage:       stage,
		Name:        name,
		Index:       index,
		Total:       total,
		Status:      "failed",
		StartedAt:   now,
		CompletedAt: &now,
	})
}

// SupersedePhase closes the most recent running record for stage+name as
// `superseded` (#1850): the attempt was displaced, not judged.
//
// Same amend-or-append shape as FailPhase, and deliberately NOT the same
// meaning. FailPhase asserts the phase reported an error, which is a claim
// about the work. This asserts only that THIS attempt stopped short and handed
// the work to a path that is about to do it — the deterministic runner punting
// to the skill. On the observed run those two were conflated, so a pr-merge
// that punted once and then merged the PR reported `failed` on the phase that
// made the punt decision, on a stage whose exit code was 0 and whose
// stageErrors was empty.
//
// The record keeps the attempt's real StartedAt and a real CompletedAt: it is
// evidence of something that happened and took time, not a zero-width
// placeholder standing in for silence. That is the whole distinction against
// `unreported`.
func (rs *RuntimeState) SupersedePhase(stage PipelineStage, name string, index, total int) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	now := time.Now()
	for i := len(rs.PhaseHistory) - 1; i >= 0; i-- {
		p := &rs.PhaseHistory[i]
		if p.Stage == stage && p.Name == name && p.Status == "running" {
			p.Status = "superseded"
			p.CompletedAt = &now
			return
		}
	}
	rs.PhaseHistory = append(rs.PhaseHistory, PhaseRecord{
		Stage:       stage,
		Name:        name,
		Index:       index,
		Total:       total,
		Status:      "superseded",
		StartedAt:   now,
		CompletedAt: &now,
	})
}

// RecordSettledPhase appends a phase record that is terminal on arrival and
// carries its own measured bounds (#1651).
//
// The scheduler's feature-dev sub-sessions use it to record one entry per
// session. BeginPhase cannot: each session's own skill markers call
// BeginPhase too, which settles every running phase of the stage, so a
// sub-session record opened with it would be closed by the first marker the
// session emitted and report that instant as its duration. Recording after
// the session returns, with the times the scheduler measured, is the only
// shape that keeps the duration true.
func (rs *RuntimeState) RecordSettledPhase(stage PipelineStage, name string, index, total int, status string, startedAt, completedAt time.Time) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	done := completedAt
	rs.PhaseHistory = append(rs.PhaseHistory, PhaseRecord{
		Stage:       stage,
		Name:        name,
		Index:       index,
		Total:       total,
		Status:      status,
		StartedAt:   startedAt,
		CompletedAt: &done,
	})
}

// CloseRunningPhases terminates any phase of `stage` still marked running
// (#1009), returning how many it closed.
//
// A phase that never receives its completion transition stays "running"
// forever. On the observed run `sync-project-status` sat running for
// twenty-four minutes while the stage worked on — and then the stage finished,
// and the record still said running. A retro, a stall watchdog, or anyone
// asking "where did it get stuck?" reads that as the answer, and it is not: the
// stage got past it and never said so.
//
// Deliberately called at the STAGE boundary rather than on a timer. A timeout
// would have to guess how long a phase may legitimately take — the observed one
// ran twenty minutes and was healthy. Stage completion is the moment the
// question becomes decidable: whatever is still running then did not finish,
// and "abandoned" is honest where "running" is a lie.
func (rs *RuntimeState) CloseRunningPhases(stage PipelineStage) int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.closeRunningPhasesLocked(stage)
}

// closeRunningPhasesLocked is CloseRunningPhases for callers already holding
// the mutex — settleStagePhasesLocked's abnormal-boundary arm does, and
// calling the exported form there would deadlock.
func (rs *RuntimeState) closeRunningPhasesLocked(stage PipelineStage) int {
	now := time.Now()
	closed := 0
	for i := range rs.PhaseHistory {
		p := &rs.PhaseHistory[i]
		if p.Stage == stage && p.Status == "running" {
			p.Status = "abandoned"
			p.CompletedAt = &now
			closed++
		}
	}
	return closed
}

// completeRunningPhasesLocked settles every currently-running phase of stage
// as `complete`, returning how many it settled. Used both by BeginPhase (to
// close out the phase a new one is displacing, #1885 AC1) and by
// settleStagePhasesLocked's successful-boundary arm (to close out the last
// phase a stage never explicitly completed, AC2). Callers hold rs.mu.
func (rs *RuntimeState) completeRunningPhasesLocked(stage PipelineStage) int {
	now := time.Now()
	completed := 0
	for i := range rs.PhaseHistory {
		p := &rs.PhaseHistory[i]
		if p.Stage == stage && p.Status == "running" {
			p.Status = "complete"
			p.CompletedAt = &now
			completed++
		}
	}
	return completed
}

// settleStagePhasesLocked closes out stage's phase records at a stage
// boundary (#1885), mirroring `phaseTracker.ts`'s `completeStagePhases`.
//
// A SUCCESSFUL boundary (exitCode == 0) completes the last active phase
// rather than abandoning it — the stage got all the way to its own
// completion call, which is not what "abandoned" means (AC2) — and then
// back-fills every PhaseRegistry phase name the stage never reported at all
// as `unreported`, so the denominator downstream readers see is the
// registry's total rather than however many PhaseHistory records happen to
// exist (AC4). unreportedPhaseLocked is idempotent per stage+name, so a
// phase that DID report (complete, skipped, failed, ...) keeps its real
// outcome; only genuine silence is filled.
//
// An ABNORMAL boundary (non-zero exit code, abort, crash) still abandons a
// still-running phase (#1009, AC3) and runs no back-fill: a stage that did
// not finish did not finish covering its own phase list either, and marking
// its untouched phases `unreported` would claim they got a fair chance to
// report when the stage never reached them.
//
// Callers hold rs.mu.
func (rs *RuntimeState) settleStagePhasesLocked(stage PipelineStage, exitCode int) {
	if exitCode != 0 {
		rs.closeRunningPhasesLocked(stage)
		return
	}
	rs.completeRunningPhasesLocked(stage)
	names := RegistryPhaseNames(stage)
	for i, name := range names {
		rs.unreportedPhaseLocked(stage, name, i, len(names))
	}
}

// degradeFailedPhasesLocked rewrites every `failed` phase of `stage` to
// `degraded`, returning how many it rewrote. Callers hold the mutex.
//
// Only ever called on a SUCCEEDING completion. On a failing one a `failed`
// phase is the most useful record in the file — it says where the stage died —
// and must survive untouched.
func (rs *RuntimeState) degradeFailedPhasesLocked(stage PipelineStage) int {
	rewritten := 0
	for i := range rs.PhaseHistory {
		p := &rs.PhaseHistory[i]
		if p.Stage == stage && p.Status == "failed" {
			p.Status = "degraded"
			rewritten++
		}
	}
	return rewritten
}

// SetLicenseSnapshot records the license validation result from pipeline
// preflight or a later mid-run re-validation (#4156).
func (rs *RuntimeState) SetLicenseSnapshot(tier string, allowed bool, status string, cacheUntil time.Time) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.License = &LicenseSnapshot{
		Tier:       tier,
		Allowed:    allowed,
		Status:     status,
		CacheUntil: cacheUntil,
	}
}

// IsLicenseExpired reports whether the license snapshot indicates the license
// has expired. Returns false when no snapshot is set or CacheUntil is zero
// (community tier — no expiry).
func (rs *RuntimeState) IsLicenseExpired() bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.License == nil || rs.License.CacheUntil.IsZero() {
		return false
	}
	return time.Now().After(rs.License.CacheUntil)
}

// SetBranch records the feature branch name (populated after issue-pickup).
func (rs *RuntimeState) SetBranch(branch string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.Branch = branch
}

// FeatureBranch returns the recorded feature branch, or "" before issue-pickup
// has resolved one. A lock-safe single-field read: the branch-fork pre-flight
// (#163) needs it once per stage, and taking a full Snapshot (a deep copy of
// every stage record) to read one string is a cost that scales with the run.
func (rs *RuntimeState) FeatureBranch() string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.Branch
}

// SetGateResults stores quality gate results (populated after feature-validate).
func (rs *RuntimeState) SetGateResults(results []GateResult) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.GateResults = results
}

// SetPRURL records the pull request URL (populated after pr-create).
func (rs *RuntimeState) SetPRURL(url string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.PullRequestURL = url
}

// SetBudgetEstimate records the run's pre-flight cost estimate (#4144).
func (rs *RuntimeState) SetBudgetEstimate(est *V2BudgetEstimate) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.BudgetEstimate = est
}

// BudgetEstimateCopy returns a copy of the run's pre-flight estimate under the
// run's lock, or nil when none is recorded (or rs is nil).
func (rs *RuntimeState) BudgetEstimateCopy() *V2BudgetEstimate {
	if rs == nil {
		return nil
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return copyBudgetEstimate(rs.BudgetEstimate)
}

// PRURL returns the run's pull request URL under the run's lock, or "" when
// none is recorded (or rs is nil). The platform run events read it (#3455).
func (rs *RuntimeState) PRURL() string {
	if rs == nil {
		return ""
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.PullRequestURL
}

// LatestPhaseLabel describes the stage's most recent phase record as a short
// activity line, "<name> (<index+1>/<total>) <status>", or "" when the stage
// has none (#3455), or "<name> <status>" when the record has no total.
// Indexes are stored 0-based; the label is 1-based. Status is the runtime's
// own word (running, complete, skipped, ...), not the platform phase enum.
func (rs *RuntimeState) LatestPhaseLabel(stage PipelineStage) string {
	if rs == nil {
		return ""
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for i := len(rs.PhaseHistory) - 1; i >= 0; i-- {
		p := rs.PhaseHistory[i]
		if p.Stage != stage || p.Name == "" {
			continue
		}
		if p.Total > 0 {
			return fmt.Sprintf("%s (%d/%d) %s", p.Name, p.Index+1, p.Total, p.Status)
		}
		return fmt.Sprintf("%s %s", p.Name, p.Status)
	}
	return ""
}

// PhasePosition returns the 0-based index and total of the stage's most recent
// record for the named phase, or ok=false when there is none (#3455). A
// "complete" phase transition that carries no position of its own reads the
// one its "start" recorded for its platform event.
func (rs *RuntimeState) PhasePosition(stage PipelineStage, name string) (index, total int, ok bool) {
	if rs == nil {
		return 0, 0, false
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for i := len(rs.PhaseHistory) - 1; i >= 0; i-- {
		p := rs.PhaseHistory[i]
		if p.Stage == stage && p.Name == name {
			return p.Index, p.Total, true
		}
	}
	return 0, 0, false
}

// SetMergeOutcome records the post-merge ground-truth breadcrumb (#4133): the
// merge commit SHA and ISO-8601 merge timestamp captured by the post-merge
// hook. Empty values are ignored so a non-blocking breadcrumb-fetch failure
// never overwrites a previously captured SHA with "".
func (rs *RuntimeState) SetMergeOutcome(sha, mergedAt string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if sha != "" {
		rs.MergedCommitSha = sha
	}
	if mergedAt != "" {
		rs.MergedAt = mergedAt
	}
}

// SetPartialDelivery records that this run's merge left the issue open (#2706).
func (rs *RuntimeState) SetPartialDelivery() {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.PartialDelivery = true
}

// PartialRerun is the remainder a re-admitted partial-delivery run targets
// (#3160): the PR that delivered the rest of the issue and the criteria its
// partial-delivery comment listed as still unmet.
type PartialRerun struct {
	PR       int      `json:"pr"`
	Criteria []string `json:"criteria"`
}

// SetPartialRerun records this run's partial-delivery scope (#3160). A zero
// PR clears it. An empty criteria list with a PR is a resolved remainder: every
// listed criterion left the issue body, so the run is scoped to nothing rather
// than widened to the whole issue (#3235).
func (rs *RuntimeState) SetPartialRerun(pr int, criteria []string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if pr <= 0 {
		rs.PartialRerun = nil
		return
	}
	rs.PartialRerun = &PartialRerun{PR: pr, Criteria: append([]string(nil), criteria...)}
}

// MarkPartialNoOp records that the run is booked a partial-delivery no-op
// (#3487). Only the scheduler's partial-delivery bookings call it, each
// immediately before the return that ends the run; BeginStage clears it.
func (rs *RuntimeState) MarkPartialNoOp() {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.PartialNoOp = true
}

// PartialRerunScope returns a copy of this run's partial-delivery scope, or
// nil when the run is not a partial-delivery re-run (#3160).
func (rs *RuntimeState) PartialRerunScope() *PartialRerun {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return copyPartialRerun(rs.PartialRerun)
}

func copyPartialRerun(p *PartialRerun) *PartialRerun {
	if p == nil {
		return nil
	}
	return &PartialRerun{PR: p.PR, Criteria: append([]string(nil), p.Criteria...)}
}

// SetMainCheckOutcome records the post-merge observation of the base branch
// (#1249). An empty verdict is ignored so a caller that has nothing to say
// cannot erase an earlier observation. failing is copied.
func (rs *RuntimeState) SetMainCheckOutcome(verdict string, failing []string) {
	if verdict == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.MainCheckVerdict = verdict
	rs.MainCheckFailing = nil
	if len(failing) > 0 {
		rs.MainCheckFailing = append([]string(nil), failing...)
	}
}

// SetLicenseExpiredMidRun sets the flag that indicates the license expired
// during a running pipeline. Non-blocking — allows the current run to finish.
func (rs *RuntimeState) SetLicenseExpiredMidRun(expired bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.LicenseExpiredMidRun = expired
}

// HasLicenseExpiredMidRun reports whether the license expired during this run.
func (rs *RuntimeState) HasLicenseExpiredMidRun() bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.LicenseExpiredMidRun
}

// SetPaused sets the paused flag on the runtime state (thread-safe).
func (rs *RuntimeState) SetPaused(paused bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.Paused = paused
}

// SetStageError records the error message for a stage's most recent attempt.
//
// One half of the StageErrors contract (#407): this is the only writer, and
// completeStageInternal is the only clear site — and it clears only when a
// completion for the stage both succeeds and is actually booked. An entry
// therefore means "this stage's LATEST attempt failed", or — for the writers
// that refuse before dispatch — "the pipeline refused before this stage could
// attempt anything". It never means "this stage failed at some point in the
// run".
//
// Callers that record a failure the pipeline is about to retry are correct to
// write here unconditionally: the retry's SUCCESSFUL completion retires the
// entry, and a retry that fails again overwrites it here with its own text.
// Callers on a terminal path (pipeline-start preflights, budget-ceiling
// terminate, branch-fork preflight, mid-run license halt, gate refusals,
// exhausted retries) write an entry that no completion will ever clear — and
// the first four write it for a stage that never dispatched at all — which is
// exactly right.
func (rs *RuntimeState) SetStageError(stage PipelineStage, errMsg string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.StageErrors[string(stage)] = errMsg
	delete(rs.StageHostSlept, string(stage))
	delete(rs.StageOperatorStopped, string(stage))
}

// SetStageOperatorStoppedError records a stage error together with the
// scheduler's verdict that the operator stopped the stage (#1848). It is the
// only writer of StageOperatorStopped; a later SetStageError clears it.
func (rs *RuntimeState) SetStageOperatorStoppedError(stage PipelineStage, errMsg string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.StageErrors[string(stage)] = errMsg
	delete(rs.StageHostSlept, string(stage))
	if rs.StageOperatorStopped == nil {
		rs.StageOperatorStopped = make(map[string]bool)
	}
	rs.StageOperatorStopped[string(stage)] = true
}

// SetStageHostSleptError records a stage error together with the scheduler's
// structured host-sleep verdict, under one lock (#3158). It is the only
// writer of StageHostSlept; a later SetStageError for the stage clears it.
func (rs *RuntimeState) SetStageHostSleptError(stage PipelineStage, errMsg string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.StageErrors[string(stage)] = errMsg
	if rs.StageHostSlept == nil {
		rs.StageHostSlept = make(map[string]bool)
	}
	rs.StageHostSlept[string(stage)] = true
}

// RecordStageOutputTail stores the last lines of a stage's subagent output for
// later inclusion in a terminal-failure RunRecord (Issue #3001). Trims to the
// last StageOutputBufferLineLimit lines and StageOutputBufferByteCap bytes so a
// single pathological log line cannot blow up memory or the JSONL file.
func (rs *RuntimeState) RecordStageOutputTail(stage PipelineStage, raw string) {
	if raw == "" {
		return
	}
	tail := TruncateOutputTail(raw)
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageOutputTails == nil {
		rs.StageOutputTails = make(map[string]string)
	}
	rs.StageOutputTails[string(stage)] = tail
}

// AppendStageOutputTail adds evidence the ORCHESTRATOR observed for a stage to
// that stage's captured tail, keeping whatever the subagent already reported.
//
// RecordStageOutputTail replaces, because its one caller owns the whole
// subagent tail. This appends, because its callers own a single line the
// subagent could not have printed: a git or forge operation the scheduler
// itself performs on the stage's behalf (#878).
//
// The observed #878 run died on a credential-less epic-branch push that
// `Scheduler.ensureEpicBranchForItem` performs AFTER the stage returns. That
// failure was non-blocking and log-only, so nothing downstream could see it:
// the post-condition check one block later found a missing output context,
// looked in the tail for a first cause, found only the subagent's own clean
// chatter, and recorded the symptom as the run's terminal reason — the exact
// misattribution #878 reports. A cause the daemon logged has to reach the
// evidence the record is built from, or every consumer of that evidence is
// structurally blind to it.
//
// Appends at the END so the line survives TruncateOutputTail (which keeps the
// LAST lines) and so firstCauseFromOutputTail — last match wins — reports the
// thing that happened last.
func (rs *RuntimeState) AppendStageOutputTail(stage PipelineStage, raw string) {
	if raw == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageOutputTails == nil {
		rs.StageOutputTails = make(map[string]string)
	}
	joined := raw
	if existing := rs.StageOutputTails[string(stage)]; existing != "" {
		joined = strings.TrimRight(existing, "\n") + "\n" + raw
	}
	rs.StageOutputTails[string(stage)] = TruncateOutputTail(joined)
}

// ClearStageOutputTail drops any captured tail for a stage.
//
// A stage that fails and is then re-dispatched (model escalation, recovery
// retry, or a reconcile that clears the failure) can end the run recorded
// `complete` while StageOutputTails still holds the SUPERSEDED attempt's
// failure evidence — so the V3 record shows a successful stage carrying a
// crash tail. Callers clear on the success path so the tail is only ever the
// terminating attempt's (#533).
func (rs *RuntimeState) ClearStageOutputTail(stage PipelineStage) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	delete(rs.StageOutputTails, string(stage))
}

// RecordTerminatingStageTokens stores the ground-truth token/cost data for a
// stage on the failure path, so BuildV2Record's synthesis branch can populate
// tokens.per_stage even when the stage never reached CompleteStage (Issue
// #146). A multi-attempt run's most recent record for a stage wins.
// inputTokens is COMBINED input — non-cached plus cache reads — the way
// CompleteStage's StageResult carries it and BuildV2Record reads it (Input =
// InputTokens - CacheRead). A caller holding the non-cached pool adds
// cacheReadTokens to it.
//
// KNOWN GAP (#682, mirrors the pre-existing CostUnstamped gap noted at the
// call site below): this constructor has no costSource parameter, so the
// synthesized StageResult always carries CostSource == "" — BuildV2Record's
// synthesis branch therefore writes an absent cost_source for any stage whose
// only record came from this path. Both call sites (internal/ipc/server.go,
// internal/orchestrator/scheduler.go) already know the right label — they
// call this immediately after CompleteStage/CompleteStageWithCost, which
// picked native vs. computed/unknown from the exact same actualCostUsd — but
// threading it through was left out of scope here, same as #585/#588 left
// costUnstamped out. A future caller that DOES pass one is not silently
// dropped: the field exists and BuildV2Record already carries it through.
func (rs *RuntimeState) RecordTerminatingStageTokens(stage PipelineStage, inputTokens, outputTokens, cacheReadTokens int, actualCostUsd float64) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.TerminatingStageTokens == nil {
		rs.TerminatingStageTokens = make(map[string]StageResult)
	}
	rs.TerminatingStageTokens[string(stage)] = StageResult{
		Stage:        stage,
		ExitCode:     -1,
		InputTokens:  inputTokens,
		OutputTokens: outputTokens,
		CacheRead:    cacheReadTokens,
		CostUSD:      actualCostUsd,
	}
}

// RecordToolCalls appends a stage's tool-call log onto the run-level
// accumulator (Issue #144). Entries missing a Stage tag are tagged with the
// given stage so the aggregated ToolCalls slice on the history record
// remains attributable even if the TS side omits it.
func (rs *RuntimeState) RecordToolCalls(stage PipelineStage, calls []diagnostics.ToolCallRecord) {
	if len(calls) == 0 {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for _, c := range calls {
		if c.Stage == "" {
			c.Stage = string(stage)
		}
		rs.ToolCalls = append(rs.ToolCalls, c)
	}
}

// RecordStageMode records the performance mode active at the start of a stage
// (Issue #3215). Called by the scheduler immediately after BeginStage so the
// captured value reflects mode resolution at stage entry — subsequent mid-run
// toggles do not retroactively change it. Empty mode strings are ignored to
// keep the JSONL output free of "" stubs.
func (rs *RuntimeState) RecordStageMode(stage PipelineStage, mode string) {
	if mode == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageModes == nil {
		rs.StageModes = make(map[string]string)
	}
	rs.StageModes[string(stage)] = mode
}

// StageMode returns the recorded mode for a stage, or "" when absent.
func (rs *RuntimeState) StageMode(stage PipelineStage) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageModes == nil {
		return ""
	}
	return rs.StageModes[string(stage)]
}

// RecordStageAdapter records the adapter that executed a stage (Issue #3224).
// Mirrors RecordStageMode: called by the scheduler at stage start with the
// resolved adapter id. Empty adapter strings are ignored to keep the JSONL
// output free of "" stubs and to preserve the omitempty contract on the wire.
func (rs *RuntimeState) RecordStageAdapter(stage PipelineStage, adapter string) {
	if adapter == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageAdapters == nil {
		rs.StageAdapters = make(map[string]string)
	}
	rs.StageAdapters[string(stage)] = adapter
}

// StageAdapter returns the recorded adapter for a stage, or "" when absent.
func (rs *RuntimeState) StageAdapter(stage PipelineStage) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageAdapters == nil {
		return ""
	}
	return rs.StageAdapters[string(stage)]
}

// CAP-RECOVERY PROVIDER PIN (#1545) — run-scoped, because the run is the only
// correct scope for it.
//
// When a provider's usage cap exhausts a run's whole tier ladder, the scheduler
// walks pipeline.adapter_fallback_chain and re-points the run at another
// provider. That decision must survive to the NEXT stage — re-resolving the
// configured adapter would send the very next dispatch back into the cap the
// run is recovering from — so it is state, not a local.
//
// It lives HERE rather than on the Scheduler because a Scheduler is shared: the
// wave orchestrator runs several pipelines against one instance concurrently.
// A pin held there is both a data race and, worse, a cross-run leak — issue A's
// hop would silently re-point issue B's adapter, and a run that never hit a cap
// would be moved off its configured provider by one that did. RuntimeState is
// minted per run and already carries the mutex every recorder here holds.
//
// Both fields are deliberately UNEXPORTED and absent from the JSON projection:
// they are in-flight routing state, not part of the run record. What the record
// keeps is the OUTCOME — StageAdapters, written by RecordStageAdapter at the
// moment of the hop.

// PinCapAdapter pins adapter for the remainder of the run and marks it tried,
// so a later walk in the same run cannot cycle back onto it.
func (rs *RuntimeState) PinCapAdapter(adapter string) {
	if adapter == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.capHopAdapter = adapter
	if rs.capHopTried == nil {
		rs.capHopTried = make(map[string]bool)
	}
	rs.capHopTried[adapter] = true
}

// RecordQuotaOnPlan records whether the usage-cap rejection that ended the run
// came from a stage on a Claude adapter (#4387). StageAdapter cannot tell: the
// scheduler records it only on a provider hop.
func (rs *RuntimeState) RecordQuotaOnPlan(onPlan bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.quotaOnPlan = &onPlan
}

// QuotaOnPlan returns what RecordQuotaOnPlan recorded; known is false when it
// recorded nothing.
func (rs *RuntimeState) QuotaOnPlan() (onPlan, known bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.quotaOnPlan == nil {
		return false, false
	}
	return *rs.quotaOnPlan, true
}

// CapAdapterPin returns the pinned cap-recovery adapter, or "" when this run has
// not hopped. "" is the ordinary case and means "nothing pinned": every
// consumer treats it exactly as it did before the pin existed.
func (rs *RuntimeState) CapAdapterPin() string {
	if rs == nil {
		return ""
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.capHopAdapter
}

// SetRequestedPin records a remote run request's adapter and model (#1656).
// It is set-once: the first non-empty adapter wins and nothing afterwards,
// a cap-hop included, rewrites it.
func (rs *RuntimeState) SetRequestedPin(adapter, model string) {
	if adapter == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.RequestedAdapter != "" {
		return
	}
	rs.RequestedAdapter = adapter
	rs.RequestedModel = model
}

// SetRemoteRunID records the platform run id of the trigger this run serves
// (#2339). Set-once: an empty id, or any id after the first, changes nothing.
func (rs *RuntimeState) SetRemoteRunID(remoteRunID string) {
	if remoteRunID == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.RemoteRunID != "" {
		return
	}
	rs.RemoteRunID = remoteRunID
}

// SetVisibility raises the run's visibility (#2400): private once any caller
// says private, never lowered. Any other value changes nothing.
func (rs *RuntimeState) SetVisibility(visibility string) {
	if visibility != VisibilityPrivate {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.Visibility = VisibilityPrivate
}

// RunVisibility returns the run's visibility: VisibilityPrivate or empty
// (team). Safe on a nil runtime, which is team.
func (rs *RuntimeState) RunVisibility() string {
	if rs == nil {
		return ""
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.Visibility
}

// RequestedPin returns the remote run request's adapter and model, or two
// empty strings when the run was not requested with a pin.
func (rs *RuntimeState) RequestedPin() (adapter, model string) {
	if rs == nil {
		return "", ""
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.RequestedAdapter, rs.RequestedModel
}

// CapAdaptersTried returns a COPY of the adapters this run has already hopped
// to. A copy because the walk reads it outside the lock; handing out the live
// map would reintroduce the race this scope move exists to remove.
func (rs *RuntimeState) CapAdaptersTried() map[string]bool {
	if rs == nil {
		return nil
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if len(rs.capHopTried) == 0 {
		return nil
	}
	out := make(map[string]bool, len(rs.capHopTried))
	for k, v := range rs.capHopTried {
		out[k] = v
	}
	return out
}

// ModelRefusalFallback records one CLI-internal model swap observed in a
// stage's stream (#91): the claude CLI's system/model_refusal_fallback event.
type ModelRefusalFallback struct {
	Stage           string `json:"stage"`
	OriginalModel   string `json:"original_model"`
	FallbackModel   string `json:"fallback_model"`
	RefusalCategory string `json:"refusal_category,omitempty"`
}

// RecordModelRefusalFallback appends a CLI refusal fallback observed during a
// stage (#91). FallbackModel is required; empty appends are ignored.
func (rs *RuntimeState) RecordModelRefusalFallback(stage PipelineStage, original, fallback, category string) {
	if fallback == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.ModelRefusalFallbacks = append(rs.ModelRefusalFallbacks, ModelRefusalFallback{
		Stage:           string(stage),
		OriginalModel:   original,
		FallbackModel:   fallback,
		RefusalCategory: category,
	})
}

// LastRefusalServedModel returns the fallback model of the most recent CLI
// refusal fallback, or "" when none was observed. Run-level consumers (the
// learning outcome's ActualModel) use this as the served model when the CLI
// swapped mid-run (#91).
func (rs *RuntimeState) LastRefusalServedModel() string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if len(rs.ModelRefusalFallbacks) == 0 {
		return ""
	}
	return rs.ModelRefusalFallbacks[len(rs.ModelRefusalFallbacks)-1].FallbackModel
}

// RecordStageModel records the model that actually executes a stage (Issue
// #42). Mirrors RecordStageAdapter: called by the scheduler at stage dispatch
// with the fully-resolved model (after escalation overrides and
// model-unavailable downgrades). Empty model strings are ignored to preserve
// the omitempty contract on the wire.
func (rs *RuntimeState) RecordStageModel(stage PipelineStage, model string) {
	if model == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageModels == nil {
		rs.StageModels = make(map[string]string)
	}
	rs.StageModels[string(stage)] = model
}

// StageModel returns the recorded model for a stage, or "" when absent.
func (rs *RuntimeState) StageModel(stage PipelineStage) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageModels == nil {
		return ""
	}
	return rs.StageModels[string(stage)]
}

// RecordStageServedModel records the concrete model id the CLI's own stream
// reported for a stage (Issue #580). Mirrors RecordStageModel/RecordStageAdapter:
// called by the scheduler at stage completion with
// adapters.RunResult.ServedModel verbatim. Empty strings are ignored — the
// stream reporting nothing is the honest default (absent), not a stored ""
// distinct from absence — to preserve the omitempty contract on the wire.
func (rs *RuntimeState) RecordStageServedModel(stage PipelineStage, model string) {
	if model == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageServedModels == nil {
		rs.StageServedModels = make(map[string]string)
	}
	rs.StageServedModels[string(stage)] = model
}

// RecordStagePluginVersion records the plugin version a stage reported loading
// (#2723). Empty is ignored, as for RecordStageServedModel.
func (rs *RuntimeState) RecordStagePluginVersion(stage PipelineStage, version string) {
	if version == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StagePluginVersions == nil {
		rs.StagePluginVersions = make(map[string]string)
	}
	rs.StagePluginVersions[string(stage)] = version
}

// RecordStageOpenCodeSession records the OpenCode session id observed for a
// stage's latest opencode dispatch (#1643). Mirrors
// RecordStageServedModel/RecordStageAdapter: empty ids are ignored to
// preserve the omitempty contract on the wire.
func (rs *RuntimeState) RecordStageOpenCodeSession(stage PipelineStage, sessionID string) {
	if sessionID == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageOpenCodeSessions == nil {
		rs.StageOpenCodeSessions = make(map[string]string)
	}
	rs.StageOpenCodeSessions[string(stage)] = sessionID
}

// StageOpenCodeSession returns the recorded OpenCode session id for a stage,
// or "" when absent.
func (rs *RuntimeState) StageOpenCodeSession(stage PipelineStage) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageOpenCodeSessions == nil {
		return ""
	}
	return rs.StageOpenCodeSessions[string(stage)]
}

// StageModelIdentity is the ADR-022 § 2 identity of the model that served a
// stage of a multi-provider adapter: the provider that served it, the model
// dispatched on -m, and the id of the declared endpoint that served it.
type StageModelIdentity struct {
	Provider string `json:"provider,omitempty"`
	Upstream string `json:"upstream,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
}

// RecordStageModelIdentity records the identity the executor reported for a
// stage's latest result, replacing any earlier one. A zero identity, which
// every single-provider adapter reports, clears it, so a stage re-run on
// another adapter, as cap recovery does, never keeps the identity of the
// adapter it left.
func (rs *RuntimeState) RecordStageModelIdentity(stage PipelineStage, id StageModelIdentity) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if id == (StageModelIdentity{}) {
		delete(rs.StageModelIdentities, string(stage))
		return
	}
	if rs.StageModelIdentities == nil {
		rs.StageModelIdentities = make(map[string]StageModelIdentity)
	}
	rs.StageModelIdentities[string(stage)] = id
}

// RecordEndpointFailover appends one [from, to] endpoint move to stage's
// failover record (#1679).
func (rs *RuntimeState) RecordEndpointFailover(stage PipelineStage, from, to string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageEndpointFailovers == nil {
		rs.StageEndpointFailovers = make(map[string][][2]string)
	}
	rs.StageEndpointFailovers[string(stage)] = append(rs.StageEndpointFailovers[string(stage)], [2]string{from, to})
}

// StageContext is one stage attempt's context-window telemetry (#1653).
// Every field follows the empty-means-unobserved convention: a zero
// PeakStepInputTokens means the adapter exposed no per-step prompt size, a
// zero ContextWindowTokens means no window was known, and a nil Compactions
// means the stage had no events path to count. A counted 0, including a count
// taken when the events file is absent, is recorded as 0.
type StageContext struct {
	PeakStepInputTokens int  `json:"peakStepInputTokens,omitempty"`
	ContextWindowTokens int  `json:"contextWindowTokens,omitempty"`
	Compactions         *int `json:"compactions,omitempty"`
}

// RecordStageContext records a stage attempt's peak single-step prompt size,
// the context window it ran with, and its compaction count (#1653), replacing
// any earlier attempt's. It sits beside CompleteStageWithCost at the
// scheduler's stage completion. Negative values are treated as unobserved;
// an attempt with nothing observed records nothing.
func (rs *RuntimeState) RecordStageContext(stage PipelineStage, peak, window int, compactions *int) {
	sc := StageContext{PeakStepInputTokens: max(peak, 0), ContextWindowTokens: max(window, 0)}
	if compactions != nil {
		n := max(*compactions, 0)
		sc.Compactions = &n
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if sc == (StageContext{}) {
		delete(rs.StageContexts, string(stage))
		return
	}
	if rs.StageContexts == nil {
		rs.StageContexts = make(map[string]StageContext)
	}
	rs.StageContexts[string(stage)] = sc
}

// StageModelIdentityOf returns the recorded identity of a stage, or the zero
// identity when none was reported.
func (rs *RuntimeState) StageModelIdentityOf(stage PipelineStage) StageModelIdentity {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.StageModelIdentities[string(stage)]
}

// StageServedModel returns the recorded served model id for a stage, or ""
// when the stream never reported one.
func (rs *RuntimeState) StageServedModel(stage PipelineStage) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageServedModels == nil {
		return ""
	}
	return rs.StageServedModels[string(stage)]
}

// RecordStageEffort records the EFFORT_LEVELS rung actually in force for a
// stage's dispatch (Issue #580), when Go has direct evidence of it. Mirrors
// RecordStageAdapter: empty strings are ignored to preserve the omitempty
// contract on the wire — callers pass "" precisely when they have no genuine
// evidence, and that must read as absent, not as a stored empty value.
func (rs *RuntimeState) RecordStageEffort(stage PipelineStage, effort string) {
	if effort == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageEfforts == nil {
		rs.StageEfforts = make(map[string]string)
	}
	rs.StageEfforts[string(stage)] = effort
}

// StageEffort returns the recorded effort for a stage, or "" when absent.
func (rs *RuntimeState) StageEffort(stage PipelineStage) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageEfforts == nil {
		return ""
	}
	return rs.StageEfforts[string(stage)]
}

// RecordStageThinking records the "on"/"off" thinking state resolved for a
// stage's dispatch (Issue #580). Mirrors RecordStageAdapter: empty strings
// are ignored — an undeclared registry default must read as absent, not as
// a stored empty value.
func (rs *RuntimeState) RecordStageThinking(stage PipelineStage, thinking string) {
	if thinking == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageThinking == nil {
		rs.StageThinking = make(map[string]string)
	}
	rs.StageThinking[string(stage)] = thinking
}

// StageThinkingState returns the recorded thinking state for a stage, or ""
// when absent. (Named StageThinkingState, not StageThinking, to avoid
// colliding with the StageThinking map field of the same name.)
func (rs *RuntimeState) StageThinkingState(stage PipelineStage) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageThinking == nil {
		return ""
	}
	return rs.StageThinking[string(stage)]
}

// RecordStageServedEffort records the effort the executor reported as
// actually dispatched (#606), the ServedModel analogue. Empty strings are
// ignored — honestly-unreported must read as absent, never as a stored
// empty value, and never as a copy of the requested effort.
func (rs *RuntimeState) RecordStageServedEffort(stage PipelineStage, effort string) {
	if effort == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageServedEfforts == nil {
		rs.StageServedEfforts = make(map[string]string)
	}
	rs.StageServedEfforts[string(stage)] = effort
}

// StageServedEffort returns the recorded served effort for a stage, or ""
// when the executor reported none.
func (rs *RuntimeState) StageServedEffort(stage PipelineStage) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageServedEfforts == nil {
		return ""
	}
	return rs.StageServedEfforts[string(stage)]
}

// RecordStageServedThinking records the thinking state the executor reported
// first-hand evidence for (#606) — today only the disable interlock's "off".
// Empty strings are ignored, same contract as RecordStageServedEffort.
func (rs *RuntimeState) RecordStageServedThinking(stage PipelineStage, thinking string) {
	if thinking == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageServedThinking == nil {
		rs.StageServedThinking = make(map[string]string)
	}
	rs.StageServedThinking[string(stage)] = thinking
}

// StageServedThinkingState returns the recorded served thinking for a stage,
// or "" when the executor reported none. (Named like StageThinkingState to
// avoid colliding with the StageServedThinking map field.)
func (rs *RuntimeState) StageServedThinkingState(stage PipelineStage) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageServedThinking == nil {
		return ""
	}
	return rs.StageServedThinking[string(stage)]
}

// RecordStageModelSelectionMode records model_routing.mode (manual |
// automatic | hybrid) active when a stage's model was resolved (Issue #580,
// resolves #462). Unlike its siblings this value is never empty in practice
// — modelRoutingMode is total and defaults to "automatic" — but the empty
// guard is kept for symmetry with every other Record* method here and to
// protect a future caller that has no config context.
func (rs *RuntimeState) RecordStageModelSelectionMode(stage PipelineStage, mode string) {
	if mode == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageModelSelectionModes == nil {
		rs.StageModelSelectionModes = make(map[string]string)
	}
	rs.StageModelSelectionModes[string(stage)] = mode
}

// StageModelSelectionMode returns the recorded routing mode for a stage, or
// "" when absent.
func (rs *RuntimeState) StageModelSelectionMode(stage PipelineStage) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageModelSelectionModes == nil {
		return ""
	}
	return rs.StageModelSelectionModes[string(stage)]
}

// AppendEscalation records a model-change event (upward escalation or
// model-unavailable downgrade, distinguished by Reason) on the run's
// EscalationHistory. Issue #42 added the first writer for this field — it
// existed in the schema but was never populated, so AttemptsUntilSuccess
// accounting derived from it was always zero.
func (rs *RuntimeState) AppendEscalation(rec EscalationRecord) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.EscalationHistory = append(rs.EscalationHistory, rec)
}

// RecordExecutionPath records the execution path used for a stage (Issue
// #3264). Mirrors RecordStageMode/RecordStageAdapter: called by the scheduler
// when the deterministic-first pr-merge hook decides whether to run the
// deterministic Go path or fall through to the LLM skill. Empty path strings
// are ignored to keep the JSONL output free of "" stubs and to preserve the
// omitempty contract on the wire — callers always pass "deterministic" or
// "llm" explicitly.
func (rs *RuntimeState) RecordExecutionPath(stage PipelineStage, path string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.recordExecutionPathLocked(stage, path)
}

// recordExecutionPathLocked is RecordExecutionPath's body for callers that
// already hold rs.mu — the terminal claim replays the dispatcher's
// StageExecutionPaths payload (#309) inside its critical section, as claim
// step 1b, because those are the last mutations the run will ever accept
// (ADR-017 Decision 5; C16 — sync.Mutex is not reentrant).
func (rs *RuntimeState) recordExecutionPathLocked(stage PipelineStage, path string) {
	if path == "" {
		return
	}
	if rs.StageExecutionPaths == nil {
		rs.StageExecutionPaths = make(map[string]string)
	}
	rs.StageExecutionPaths[string(stage)] = path
}

// StageProviderAuth is one stage's provider-key gate outcome (#3852). It holds
// a key fingerprint, never key material.
type StageProviderAuth struct {
	Auth        string `json:"auth,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Reason      string `json:"reason,omitempty"`
	// Provider and ScopeRepos name the key's provider and the repositories
	// its scope covers, so a billing rejection on the key can pause exactly
	// those repositories instead of the fleet (#3925).
	Provider   string   `json:"provider,omitempty"`
	ScopeRepos []string `json:"scopeRepos,omitempty"`
}

// apply copies a recorded outcome onto a V2 stage detail; the zero value
// writes nothing.
func (a StageProviderAuth) apply(d *V2StageDetail) {
	d.ProviderAuth = a.Auth
	d.ProviderKeyFingerprint = a.Fingerprint
	d.ProviderKeyReason = a.Reason
}

// RecordProviderAuth records how stage authenticated with the model provider.
// provider and scopeRepos name the key's provider and the repositories its
// scope covers (#3925); scopeRepos is copied, and a caller with no scope
// passes nil. An empty auth and reason records nothing; an empty auth with a
// reason records a stage the key was withheld from (adapter_not_opted_in,
// #4225).
func (rs *RuntimeState) RecordProviderAuth(stage PipelineStage, auth, fingerprint, reason, provider string, scopeRepos []string) {
	if auth == "" && reason == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageProviderAuth == nil {
		rs.StageProviderAuth = make(map[string]StageProviderAuth)
	}
	rs.StageProviderAuth[string(stage)] = StageProviderAuth{
		Auth: auth, Fingerprint: fingerprint, Reason: reason,
		Provider: provider, ScopeRepos: append([]string(nil), scopeRepos...),
	}
}

// ProviderAuthFor returns stage's recorded provider-key outcome (#3925).
func (rs *RuntimeState) ProviderAuthFor(stage PipelineStage) (StageProviderAuth, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	a, ok := rs.StageProviderAuth[string(stage)]
	if ok {
		a.ScopeRepos = append([]string(nil), a.ScopeRepos...)
	}
	return a, ok
}

// StageExecutionPath returns the recorded execution path for a stage, or ""
// when absent (Issue #3264).
func (rs *RuntimeState) StageExecutionPath(stage PipelineStage) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageExecutionPaths == nil {
		return ""
	}
	return rs.StageExecutionPaths[string(stage)]
}

// RecordStagePuntReason records the machine-readable reason a deterministic-first
// hook declined and fell through to the LLM path (Issue #297). Paired with
// RecordExecutionPath(stage, "llm") so the history record answers both WHICH
// path ran and WHY the deterministic one was skipped. Empty reasons are ignored
// to preserve the omitempty contract — callers pass the runner's reason code.
func (rs *RuntimeState) RecordStagePuntReason(stage PipelineStage, reason string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.recordStagePuntReasonLocked(stage, reason)
}

// recordStagePuntReasonLocked is RecordStagePuntReason's body for callers that
// already hold rs.mu — claim step 1b's twin to recordExecutionPathLocked
// (ADR-017 Decision 5, C16).
func (rs *RuntimeState) recordStagePuntReasonLocked(stage PipelineStage, reason string) {
	if reason == "" {
		return
	}
	if rs.StagePuntReasons == nil {
		rs.StagePuntReasons = make(map[string]string)
	}
	rs.StagePuntReasons[string(stage)] = reason
}

// StagePuntReason returns the recorded deterministic-path punt reason for a
// stage, or "" when absent (Issue #297).
func (rs *RuntimeState) StagePuntReason(stage PipelineStage) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StagePuntReasons == nil {
		return ""
	}
	return rs.StagePuntReasons[string(stage)]
}

// AppendStageGateResult records a stage post-condition gate outcome (Issue
// #3266). Multiple results per stage are supported but the registry only
// runs one gate per stage today.
func (rs *RuntimeState) AppendStageGateResult(stage PipelineStage, result StageGateResult) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageGateResults == nil {
		rs.StageGateResults = make(map[string][]StageGateResult)
	}
	key := string(stage)
	rs.StageGateResults[key] = append(rs.StageGateResults[key], result)
}

// AppendStageGateResultToDisk persists a stage post-condition gate result for
// a run driven from outside the in-process scheduler (Issue #210) — the
// `nightgauge gate verify --record` CLI seam the TypeScript
// HeadlessOrchestrator uses. It is the one writer of a run's snapshot that
// lives in a DIFFERENT OS PROCESS, so the IPC server's in-memory terminal latch
// cannot cover it; ADR-017 Decision 5 closes that cross-process half with three
// rules, all implemented here.
//
//  1. LOAD-OR-SKIP. The create-on-miss fallback is deleted. It used to fall back
//     to a fresh RuntimeState and Persist it, which resurrects a snapshot the
//     terminal claim had just removed — from a process with no registry and no
//     closedRuns — producing a second, contradictory pipeline_done at the next
//     server start (F22). With no snapshot for the issue the gate's VERDICT
//     STILL RUNS AND IS RETURNED; only the --record write is skipped, loudly.
//     A skipped gate record is an annoyance; a gate record written into a
//     resurrected or guessed file is corruption.
//  2. IT REFUSES A TERMINAL SNAPSHOT. The durable `terminal` marker is exactly
//     the cross-process latch the in-memory one cannot be.
//  3. IT WRITES THROUGH PersistExisting, NOT Persist, so the read-modify-write
//     cannot re-create a file removed between the load and the write. The
//     residual is a narrow rename race, named in the ADR as R-1.
//
// ADDRESSING IS STILL BY ISSUE, and that is a known interim. The resolution is
// PickPersistedStateForIssue — the standard pick: newest non-terminal, then
// newest overall. Under ADR-017 Decision 8's per-run filenames a re-run issue
// ACCUMULATES snapshots (nothing marks them terminal until step 4), so
// "more than one candidate" is the steady state for any issue dispatched twice,
// not the rare concurrency it looked like when one shared file was overwritten.
// Refusing on it would disable the record for every re-run issue permanently.
//
// Newest-non-terminal is the RIGHT answer here rather than a guess, because of
// who calls this: the gate CLI is spawned BY the run that produced the verdict,
// so that run's snapshot is the newest non-terminal one and any older
// non-terminal snapshot is an orphan of a prior dispatch. The one residual
// mis-attribution is two TRULY CONCURRENT dispatches of a single issue — the
// zombie case — where the newest is not necessarily the caller. That is closed
// by exact addressing (`--run-id`, defaulting to NIGHTGAUGE_RUN_ID from the
// stage environment) in ADR-017 step 7; it is not closed here.
//
// Zero candidates remains a loud SKIP: with no snapshot for the issue the
// gate's VERDICT STILL RUNS AND IS RETURNED, only the --record write is
// dropped.
func AppendStageGateResultToDisk(stateDir string, issueNumber int, stage PipelineStage, result StageGateResult) error {
	rs, err := PickPersistedStateForIssue(stateDir, issueNumber)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf(
				"gate record skipped for #%d (verdict still returned, record NOT written): no run snapshot in %s — the run never persisted, or its snapshot was already sealed away",
				issueNumber, stateDir)
		}
		return fmt.Errorf("gate record skipped for #%d (verdict still returned): scan %s: %w", issueNumber, stateDir, err)
	}
	if rs.Terminal {
		return fmt.Errorf(
			"gate record skipped for #%d (verdict still returned, record NOT written): the only snapshot (run %s) is TERMINAL — a gate result cannot be recorded onto a run that already reached its terminal event",
			issueNumber, rs.RunID)
	}
	rs.AppendStageGateResult(stage, result)
	if err := rs.PersistExisting(stateDir); err != nil {
		return fmt.Errorf("gate record skipped for #%d (verdict still returned): %w", issueNumber, err)
	}
	return nil
}

// AppendStageAnomaly records an anomaly observed during stage execution
// (Issue #3267). Multiple anomalies per stage are supported (a stage could
// trip more than one detector in the future).
func (rs *RuntimeState) AppendStageAnomaly(stage PipelineStage, anomaly Anomaly) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageAnomalies == nil {
		rs.StageAnomalies = make(map[string][]Anomaly)
	}
	key := string(stage)
	rs.StageAnomalies[key] = append(rs.StageAnomalies[key], anomaly)
}

// StageAnomaliesFor returns a copy of the recorded anomalies for a stage.
func (rs *RuntimeState) StageAnomaliesFor(stage PipelineStage) []Anomaly {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageAnomalies == nil {
		return nil
	}
	src := rs.StageAnomalies[string(stage)]
	if len(src) == 0 {
		return nil
	}
	out := make([]Anomaly, len(src))
	copy(out, src)
	return out
}

// AppendRecoveryAttempt records a FailureRecovery registry outcome for a
// stage (Issue #3268). Multiple attempts per stage are supported — the
// registry's per-run cap bounds the total across all stages, not per-stage.
func (rs *RuntimeState) AppendRecoveryAttempt(stage PipelineStage, attempt RecoveryAttempt) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageRecoveryAttempts == nil {
		rs.StageRecoveryAttempts = make(map[string][]RecoveryAttempt)
	}
	key := string(stage)
	rs.StageRecoveryAttempts[key] = append(rs.StageRecoveryAttempts[key], attempt)
}

// StageRecoveryAttemptsFor returns a copy of the recorded recovery attempts
// for a stage (Issue #3268).
func (rs *RuntimeState) StageRecoveryAttemptsFor(stage PipelineStage) []RecoveryAttempt {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageRecoveryAttempts == nil {
		return nil
	}
	src := rs.StageRecoveryAttempts[string(stage)]
	if len(src) == 0 {
		return nil
	}
	out := make([]RecoveryAttempt, len(src))
	copy(out, src)
	return out
}

// StageGateResultsFor returns a copy of the recorded gate results for a stage.
func (rs *RuntimeState) StageGateResultsFor(stage PipelineStage) []StageGateResult {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageGateResults == nil {
		return nil
	}
	src := rs.StageGateResults[string(stage)]
	if len(src) == 0 {
		return nil
	}
	out := make([]StageGateResult, len(src))
	copy(out, src)
	return out
}

// StageOutputTail returns the captured tail for a stage, or "" when absent.
func (rs *RuntimeState) StageOutputTail(stage PipelineStage) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.StageOutputTails == nil {
		return ""
	}
	return rs.StageOutputTails[string(stage)]
}

// TruncateOutputTail keeps only the last StageOutputBufferLineLimit lines and
// caps the total byte length at StageOutputBufferByteCap. The byte cap wins —
// even a single very long line is sliced from its tail.
//
// Exported because the Go scheduler's CLI runner needs the SAME bounds before
// it hands a captured process tail to RecordStageOutputTail (#533). It briefly
// had its own copy of the caps and the walk, and the two implementations
// already disagreed on trailing newlines and on which cap is applied first.
// One implementation, one pair of constants.
//
// The result is CLONED rather than returned as a slice of `raw`. Slicing a Go
// string is O(1) and shares the caller's backing array, so a 20KB tail of a CLI
// stage's ~40MB output accumulator would pin all 40MB for the lifetime of the
// run — the tail is stored in StageOutputTails until the run ends (#533).
func TruncateOutputTail(raw string) string {
	if len(raw) > StageOutputBufferByteCap {
		raw = raw[len(raw)-StageOutputBufferByteCap:]
	}
	// Count lines and slice from the back. Bounded by the byte cap applied
	// above, so this never walks more than StageOutputBufferByteCap bytes
	// however large the caller's buffer is.
	newlineCount := 0
	cut := 0
	for i := len(raw) - 1; i >= 0; i-- {
		if raw[i] == '\n' {
			newlineCount++
			if newlineCount > StageOutputBufferLineLimit {
				cut = i + 1
				break
			}
		}
	}
	if cut > 0 {
		raw = raw[cut:]
	}
	return strings.Clone(raw)
}

// ErrRunSealed is returned by every write path on a runtime whose terminal
// snapshot has already been written and removed by SealAndRemove (ADR-017
// Decision 5, claim step 4). It is the in-memory half of the terminal latch:
// the transition, phase and progress handlers gain no guard of their own, they
// simply call Persist and get this back.
var ErrRunSealed = errors.New("run is sealed: its terminal snapshot was written and removed")

// ErrNoRunIdentity is returned when a write is attempted on a RuntimeState
// whose RunID is not a canonical run identity (ADR-017 Decision 1). Two shapes
// reach it, and the second is why the predicate is IsIdentity rather than
// `!= ""`:
//
//   - EMPTY — the common case. Such a state has no correct filename and no
//     correct owner; writing `runtime-42-.json` would recreate the
//     shared-namespace collision the run identity exists to kill. This is the
//     same call #307 made when it refused to persist a repo-less runtime.
//   - PRESENT BUT NOT AN IDENTITY — the dangerous case. The RunID is
//     interpolated into the snapshot filename, so a value carrying `/` or `..`
//     is an arbitrary-path write on Persist and an arbitrary-path DELETE on
//     SealAndRemove; and a merely non-canonical value (a UUIDv4, a ULID) writes
//     a file that snapshotFilePattern cannot match, so it is invisible to every
//     discovery path — a silent phantom run. THIS IS THE ONE SINK: every write
//     goes through persistLocked, so validating here closes both halves for
//     every caller, including any future one.
var ErrNoRunIdentity = errors.New("runtime state's run id is not a valid run identity: refusing to persist")

// ErrSealWriteFailed reports that SealAndRemove could not WRITE the
// terminal-stamped snapshot (claim step 4). It exists so the caller's log can
// be honest per branch: on this branch the terminal marker never reached disk
// and the stale snapshot was removed instead, whereas a bare remove failure
// leaves a file that DOES carry `terminal: true`. Saying "the snapshot is
// terminal-marked either way" covers only the second case, and the difference
// is exactly what a reader needs to know about what is left on disk.
//
// The seal is latched on both branches: a run that reached its terminal claim
// never re-opens to further writes, whatever the filesystem did.
var ErrSealWriteFailed = errors.New("seal and remove: the terminal snapshot could not be written")

// ErrNotRunOwner reports that SealAndRemove was called on a run this process
// does not own while the process that DOES own it is still alive (#557).
//
// The terminal latch is per-runtime-object: `sealed` is in-memory, so it can
// only stop THIS process from re-creating the snapshot it just removed. A
// second process that rehydrated the same run identity — the `serve` daemon
// observing a `nightgauge run` scheduler in another process — holds no such
// latch over the owner, so its seal removes a live run's file and the owner
// re-creates it at the next stage boundary. That is the resurrection, and the
// seal is where it is refused, because the seal is the ONE destructive,
// file-owning operation on a run.
//
// This refusal is NOT a capability check and NOT a lock. It is the same refusal
// resolveRun already gives in-process for a scheduler-owned run
// (`run_wrong_owner`) — "that is not this process's run to close" — made
// portable across processes by putting the owner on the snapshot. It is scoped
// by LIVENESS, so a run whose owner has genuinely died is sealed exactly as
// before and is never stranded.
var ErrNotRunOwner = errors.New("seal and remove: this process does not own the run and the owning process is still alive")

// Persist writes the current state atomically to {stateDir}/runtime-{issue}-{runId}.json.
//
// It is a Lock/defer-Unlock wrapper over persistLocked so the two forms cannot
// drift (ADR-017 Decision 5's lock-discipline table, C16). rs.mu is held across
// the MARSHAL AND THE WRITE, not just the snapshot: a marshal-under-lock
// followed by an unlocked write lets a stale byte slice land after a removal
// (F27), and it also lets two concurrent Persist calls on one runtime collide
// on AtomicWriteFile's single temp path. Holding the run's own mutex across its
// own file write serialises writers within the process, at a cost of a few
// milliseconds of contention on a mutex whose only other holders are that same
// run's mutations.
//
// Uses the atomic+fsync write contract so that a reader observes either the
// prior version or the new version, never partial JSON — even on power loss
// between rename and the next disk flush.
func (rs *RuntimeState) Persist(stateDir string) error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.persistLocked(stateDir)
}

// PersistExisting is Persist restricted to updating a snapshot that is ALREADY
// on disk: if the target file is absent it fails instead of creating it
// (ADR-017 Decision 5). This is what the cross-process gate seam writes
// through, so a read-modify-write cannot re-create a file that a terminal claim
// removed between the load and the write.
func (rs *RuntimeState) PersistExisting(stateDir string) error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.sealed {
		return ErrRunSealed
	}
	// Validated BEFORE the identity becomes a path component, not merely
	// non-empty: this method composes a filename and stats it.
	if !runstate.IsIdentity(rs.RunID) {
		return ErrNoRunIdentity
	}
	target := filepath.Join(stateDir, SnapshotFilename(rs.IssueNumber, rs.RunID))
	if _, err := os.Stat(target); err != nil {
		return fmt.Errorf("persist existing %s: %w", filepath.Base(target), err)
	}
	return rs.persistLocked(stateDir)
}

// SealAndRemove is claim step 4 of ADR-017 Decision 5, performed as ONE
// operation under rs.mu and holding NO registry lock: write the
// terminal-stamped snapshot, os.Remove that same path, then latch `sealed` so
// every later Persist returns ErrRunSealed without writing.
//
// THE PATH IS THE IDENTITY. Because the filename carries the run id, this
// cannot take a successor's file even in principle — the strongest available
// form of an identity-checked destructive write, and the direct fix for the
// bare-issue delete that let a zombie destroy a live run's crash snapshot.
//
// Write-then-remove is idempotent if the reconciler removed the file first: the
// write re-creates it as terminal and the remove takes it away again, net
// nothing. It calls persistLocked, NEVER Persist — re-entering the exported
// method from inside its own lock is F36 (sync.Mutex is not reentrant, C16).
func (rs *RuntimeState) SealAndRemove(stateDir string) error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	// The REMOVE half validated explicitly, ahead of the write. persistLocked
	// refuses the same predicate a line later, so this is belt-and-braces — but
	// this method is the only one that calls os.Remove on a composed path, and
	// an identity that is not an identity is an arbitrary-path DELETE. The
	// refusal must not depend on the ordering of the two statements below.
	if !runstate.IsIdentity(rs.RunID) {
		return fmt.Errorf("seal and remove for #%d: %w", rs.IssueNumber, ErrNoRunIdentity)
	}
	// An already-sealed runtime writes nothing and removes nothing — the same
	// refusal every other write path gives. Stated here rather than left to
	// persistLocked so the write-failure branch below is about genuine write
	// failures only.
	if rs.sealed {
		return ErrRunSealed
	}
	// CROSS-PROCESS OWNERSHIP (#557), enforced HERE because this is the one
	// destructive, file-owning operation on a run — every future caller of
	// SealAndRemove inherits the refusal for the same reason persistLocked's
	// identity validation is stated once at the single sink.
	//
	// Deliberately NOT extended to Persist/PersistExisting: the gate CLI is a
	// legitimate short-lived foreign writer through the cross-process gate seam,
	// and refusing its read-modify-write would break a working path to fix one
	// that is not about writing at all. Resurrection needs a REMOVE to resurrect
	// from; declining the remove is sufficient and is the whole of the change.
	if pid, foreign := rs.liveForeignOwnerLocked(); foreign {
		return fmt.Errorf("seal and remove %s: %w (owner pid %d)",
			SnapshotFilename(rs.IssueNumber, rs.RunID), ErrNotRunOwner, pid)
	}
	target := filepath.Join(stateDir, SnapshotFilename(rs.IssueNumber, rs.RunID))
	if err := rs.persistLocked(stateDir); err != nil {
		// THE WRITE-FAILURE BRANCH STILL SEALS AND STILL REMOVES (F27).
		// Returning here left the run unsealed AND left the stale NON-terminal
		// snapshot on disk — the one shape adoption happily rehydrates, which
		// is R-4's richer-record overwrite: a restart adopts the dead run, its
		// next call produces a record strictly richer by one stage, and the
		// history layer accepts that as an upgrade over the authoritative one.
		// The authoritative record was already durably written in claim step 2,
		// so removing the stale file costs at worst R-4's adopt-empty noise,
		// which is strictly better than resurrection.
		rs.sealed = true
		if rmErr := os.Remove(target); rmErr != nil && !os.IsNotExist(rmErr) {
			return fmt.Errorf("seal and remove %s: %w (%v) AND the stale non-terminal snapshot could not be removed: %v",
				filepath.Base(target), ErrSealWriteFailed, err, rmErr)
		}
		return fmt.Errorf("seal and remove %s: %w (%v); the stale non-terminal snapshot was REMOVED instead",
			filepath.Base(target), ErrSealWriteFailed, err)
	}
	if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
		// The seal is still latched below: a failed remove leaves a snapshot
		// that carries `terminal: true`, which adoption refuses and the
		// reconciler removes without emitting. Re-opening the run to further
		// writes would be strictly worse.
		rs.sealed = true
		return fmt.Errorf("seal and remove %s: %w", filepath.Base(target), err)
	}
	rs.sealed = true
	return nil
}

// persistLocked is Persist's body for callers that already hold rs.mu —
// SealAndRemove is the one in-tree caller (ADR-017 Decision 5, C16).
//
// It enforces both refusals inside the caller's critical section, so neither
// check can be separated from the write by a scheduler:
//   - a SEALED runtime writes nothing and returns ErrRunSealed;
//   - a runtime whose RunID is not a canonical identity writes nothing and
//     returns ErrNoRunIdentity. THE PREDICATE IS runstate.IsIdentity, NOT
//     `!= ""`: rs.RunID is interpolated into the target path two statements
//     later, so an unvalidated value is an arbitrary-path write. This is the
//     single sink the one composer lives behind — Persist, PersistExisting and
//     SealAndRemove all land here — which is what makes validating at this one
//     line sufficient for the whole state layer.
func (rs *RuntimeState) persistLocked(stateDir string) error {
	if rs.sealed {
		return ErrRunSealed
	}
	if !runstate.IsIdentity(rs.RunID) {
		return fmt.Errorf("persist runtime for #%d: %q: %w", rs.IssueNumber, rs.RunID, ErrNoRunIdentity)
	}

	snap := rs.snapshotLocked()

	if err := os.MkdirAll(stateDir, 0755); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}

	data, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}

	target := filepath.Join(stateDir, SnapshotFilename(snap.IssueNumber, snap.RunID))
	return AtomicWriteFile(target, data, 0644)
}

// AtomicWriteFile writes data to target using the durable write contract:
// write-temp → fsync(file) → rename → fsync(parent dir). Directory fsync is
// best-effort (no-op on macOS / Windows / certain FUSE mounts).
//
// Exposed so callers across internal/* can share one durability primitive
// without each re-deriving the temp+rename pattern.
func AtomicWriteFile(target string, data []byte, perm os.FileMode) error {
	tmp := target + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("open tmp: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("write tmp: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("fsync tmp: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("close tmp: %w", err)
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("rename: %w", err)
	}
	// Best-effort directory fsync — ignored on platforms that disallow it.
	if dir, err := os.Open(filepath.Dir(target)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

// TotalDuration returns the elapsed time since pipeline start.
func (rs *RuntimeState) TotalDuration() time.Duration {
	return time.Since(rs.StartedAt)
}

// AllStageAttempts returns every completed stage attempt the run booked, in
// chronological order: the attempts BeginStage or RecordBacktrack displaced, then the
// current-attempt entries.
//
// THIS IS THE ACCOUNTING VIEW, and every reader that sums tokens, cost or
// duration must use it rather than CompletedStages alone (#556). Since
// CompletedStages became "most recent attempt", it is no longer the run's
// spend ledger: a rewound stage's first attempt lives in SupersededStages, and
// a summer that reads only CompletedStages under-reports exactly the runs that
// retried — which is to say the expensive ones — and biases the calibration
// corpus low without ever disagreeing with itself.
//
// CompletedStages remains the right read for "what is the state of this stage
// NOW": stage status, presence tests, and the extension's stage rows.
func (rs *RuntimeState) AllStageAttempts() []StageResult {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	all := make([]StageResult, 0, len(rs.SupersededStages)+len(rs.CompletedStages))
	all = append(all, rs.SupersededStages...)
	all = append(all, rs.CompletedStages...)
	return all
}

// BookedStage returns the most recent booked attempt of stage — the entry the
// run's spend ledger and summary hold for it (#1934).
//
// Readers that print or act on a stage's cost must read it here rather than
// re-deriving from the executor's result: the booking merges the executor's
// cache pools (RecordStageTokenCounts), which a result can arrive without, so
// a re-derivation priced the same stage without its cache tokens — 4–9x under
// the figure this run then recorded.
func (rs *RuntimeState) BookedStage(stage PipelineStage) (StageResult, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for i := len(rs.CompletedStages) - 1; i >= 0; i-- {
		if rs.CompletedStages[i].Stage == stage {
			return rs.CompletedStages[i], true
		}
	}
	return StageResult{}, false
}

// HasCompletedStage reports whether the run has EVER completed the named stage,
// counting attempts BeginStage or RecordBacktrack superseded.
//
// The distinction matters for irreversible side effects: "has this run been to
// pr-create" is a question about history, not about the current attempt, and
// answering it from CompletedStages alone would say "no" for the whole of a
// re-dispatch — long enough to disown a PR the run really did open.
func (rs *RuntimeState) HasCompletedStage(stage PipelineStage) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for _, sr := range rs.CompletedStages {
		if sr.Stage == stage {
			return true
		}
	}
	for _, sr := range rs.SupersededStages {
		if sr.Stage == stage {
			return true
		}
	}
	return false
}

// IsComplete returns true if all 6 stages are completed or skipped.
func (rs *RuntimeState) IsComplete() bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return len(rs.CompletedStages)+len(rs.SkippedStages) >= 6
}

// Snapshot returns a copy of the runtime state (safe for concurrent reads).
// The returned copy has its own mutex and is safe to use independently.
func (rs *RuntimeState) Snapshot() *RuntimeState {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.snapshotLocked()
}

// snapshotLocked creates a deep copy while the caller already holds rs.mu.
func (rs *RuntimeState) snapshotLocked() *RuntimeState {
	snap := &RuntimeState{
		MergedPR:                 rs.MergedPR,
		MergeNoOp:                rs.MergeNoOp,
		ResumedAtMerge:           rs.ResumedAtMerge,
		ReadyWithheld:            rs.ReadyWithheld,
		Repo:                     rs.Repo,
		IssueNumber:              rs.IssueNumber,
		ItemID:                   rs.ItemID,
		Title:                    rs.Title,
		Body:                     rs.Body,
		Branch:                   rs.Branch,
		RunID:                    rs.RunID,
		RequestedAdapter:         rs.RequestedAdapter,
		RequestedModel:           rs.RequestedModel,
		RemoteRunID:              rs.RemoteRunID,
		Visibility:               rs.Visibility,
		Stage:                    rs.Stage,
		StartedAt:                rs.StartedAt,
		StageStart:               rs.StageStart,
		PID:                      rs.PID,
		OwnerPID:                 rs.OwnerPID,
		WorktreeDir:              rs.WorktreeDir,
		AuthoritativeChangeClass: rs.AuthoritativeChangeClass,
		InputTokens:              rs.InputTokens,
		OutputTokens:             rs.OutputTokens,
		TotalCostUSD:             rs.TotalCostUSD,
		Paused:                   rs.Paused,
		LicenseExpiredMidRun:     rs.LicenseExpiredMidRun,
		PullRequestURL:           rs.PullRequestURL,
		BudgetEstimate:           copyBudgetEstimate(rs.BudgetEstimate),
		MergedCommitSha:          rs.MergedCommitSha,
		MergedAt:                 rs.MergedAt,
		PartialDelivery:          rs.PartialDelivery,
		PartialRerun:             copyPartialRerun(rs.PartialRerun),
		PartialNoOp:              rs.PartialNoOp,
		MainCheckVerdict:         rs.MainCheckVerdict,
		MainCheckFailing:         append([]string(nil), rs.MainCheckFailing...),
		// The two durable latch halves travel with every copy and therefore
		// with every byte persistLocked writes (ADR-017 Decision 5/12): the
		// snapshot IS what a fresh process, the gate CLI and the reconciler
		// read to learn that this run is over.
		Terminal:        rs.Terminal,
		TerminalOutcome: rs.TerminalOutcome,
		Abandoned:       rs.Abandoned,
		AbandonedReason: rs.AbandonedReason,
	}
	if rs.ActualLinesChanged != nil {
		lines := *rs.ActualLinesChanged
		snap.ActualLinesChanged = &lines
	}
	if rs.TerminalAt != nil {
		at := *rs.TerminalAt
		snap.TerminalAt = &at
	}
	if rs.AbandonedAt != nil {
		at := *rs.AbandonedAt
		snap.AbandonedAt = &at
	}
	if rs.License != nil {
		licenseCopy := *rs.License
		snap.License = &licenseCopy
	}
	snap.CompletedStages = make([]StageResult, len(rs.CompletedStages))
	copy(snap.CompletedStages, rs.CompletedStages)
	if len(rs.SupersededStages) > 0 {
		snap.SupersededStages = make([]StageResult, len(rs.SupersededStages))
		copy(snap.SupersededStages, rs.SupersededStages)
	}
	snap.SkippedStages = make([]string, len(rs.SkippedStages))
	copy(snap.SkippedStages, rs.SkippedStages)
	snap.PhaseHistory = make([]PhaseRecord, len(rs.PhaseHistory))
	copy(snap.PhaseHistory, rs.PhaseHistory)
	if len(rs.SupersededPhaseHistory) > 0 {
		snap.SupersededPhaseHistory = make([]PhaseRecord, len(rs.SupersededPhaseHistory))
		copy(snap.SupersededPhaseHistory, rs.SupersededPhaseHistory)
	}
	snap.StageErrors = make(map[string]string, len(rs.StageErrors))
	for k, v := range rs.StageErrors {
		snap.StageErrors[k] = v
	}
	snap.StageOperatorStopped = nil
	if len(rs.StageOperatorStopped) > 0 {
		snap.StageOperatorStopped = make(map[string]bool, len(rs.StageOperatorStopped))
		for k, v := range rs.StageOperatorStopped {
			snap.StageOperatorStopped[k] = v
		}
	}
	snap.StageHostSlept = nil
	if len(rs.StageHostSlept) > 0 {
		snap.StageHostSlept = make(map[string]bool, len(rs.StageHostSlept))
		for k, v := range rs.StageHostSlept {
			snap.StageHostSlept[k] = v
		}
	}
	snap.RetryCount = rs.RetryCount
	snap.EscalationHistory = make([]EscalationRecord, len(rs.EscalationHistory))
	copy(snap.EscalationHistory, rs.EscalationHistory)
	if rs.RalphIterations != nil {
		snap.RalphIterations = make(map[string]int, len(rs.RalphIterations))
		for k, v := range rs.RalphIterations {
			snap.RalphIterations[k] = v
		}
	}
	if len(rs.GateResults) > 0 {
		snap.GateResults = make([]GateResult, len(rs.GateResults))
		copy(snap.GateResults, rs.GateResults)
	}
	if len(rs.StageOutputTails) > 0 {
		snap.StageOutputTails = make(map[string]string, len(rs.StageOutputTails))
		for k, v := range rs.StageOutputTails {
			snap.StageOutputTails[k] = v
		}
	}
	if len(rs.ToolCalls) > 0 {
		snap.ToolCalls = make([]diagnostics.ToolCallRecord, len(rs.ToolCalls))
		copy(snap.ToolCalls, rs.ToolCalls)
	}
	if len(rs.StageModes) > 0 {
		snap.StageModes = make(map[string]string, len(rs.StageModes))
		for k, v := range rs.StageModes {
			snap.StageModes[k] = v
		}
	}
	if len(rs.StageModels) > 0 {
		snap.StageModels = make(map[string]string, len(rs.StageModels))
		for k, v := range rs.StageModels {
			snap.StageModels[k] = v
		}
	}
	if len(rs.StageServedModels) > 0 {
		snap.StageServedModels = make(map[string]string, len(rs.StageServedModels))
		for k, v := range rs.StageServedModels {
			snap.StageServedModels[k] = v
		}
	}
	if len(rs.StageOpenCodeSessions) > 0 {
		snap.StageOpenCodeSessions = make(map[string]string, len(rs.StageOpenCodeSessions))
		for k, v := range rs.StageOpenCodeSessions {
			snap.StageOpenCodeSessions[k] = v
		}
	}
	if len(rs.StageModelIdentities) > 0 {
		snap.StageModelIdentities = make(map[string]StageModelIdentity, len(rs.StageModelIdentities))
		for k, v := range rs.StageModelIdentities {
			snap.StageModelIdentities[k] = v
		}
	}
	if len(rs.StageEndpointFailovers) > 0 {
		snap.StageEndpointFailovers = make(map[string][][2]string, len(rs.StageEndpointFailovers))
		for k, v := range rs.StageEndpointFailovers {
			snap.StageEndpointFailovers[k] = append([][2]string(nil), v...)
		}
	}
	if len(rs.StageContexts) > 0 {
		snap.StageContexts = make(map[string]StageContext, len(rs.StageContexts))
		for k, v := range rs.StageContexts {
			if v.Compactions != nil {
				n := *v.Compactions
				v.Compactions = &n
			}
			snap.StageContexts[k] = v
		}
	}
	if rs.LastLineageState != nil {
		ll := *rs.LastLineageState
		snap.LastLineageState = &ll
	}
	if len(rs.StageLineages) > 0 {
		snap.StageLineages = make(map[string]StageLineageRecord, len(rs.StageLineages))
		for k, v := range rs.StageLineages {
			snap.StageLineages[k] = v
		}
	}
	snap.HandoffEvents = append([]HandoffEvent(nil), rs.HandoffEvents...)
	snap.Backtracks = append([]BacktrackEvent(nil), rs.Backtracks...)
	if len(rs.StageEfforts) > 0 {
		snap.StageEfforts = make(map[string]string, len(rs.StageEfforts))
		for k, v := range rs.StageEfforts {
			snap.StageEfforts[k] = v
		}
	}
	if len(rs.StageThinking) > 0 {
		snap.StageThinking = make(map[string]string, len(rs.StageThinking))
		for k, v := range rs.StageThinking {
			snap.StageThinking[k] = v
		}
	}
	if len(rs.StagePluginVersions) > 0 {
		snap.StagePluginVersions = make(map[string]string, len(rs.StagePluginVersions))
		for k, v := range rs.StagePluginVersions {
			snap.StagePluginVersions[k] = v
		}
	}
	if len(rs.StageServedEfforts) > 0 {
		snap.StageServedEfforts = make(map[string]string, len(rs.StageServedEfforts))
		for k, v := range rs.StageServedEfforts {
			snap.StageServedEfforts[k] = v
		}
	}
	if len(rs.StageServedThinking) > 0 {
		snap.StageServedThinking = make(map[string]string, len(rs.StageServedThinking))
		for k, v := range rs.StageServedThinking {
			snap.StageServedThinking[k] = v
		}
	}
	if len(rs.StageModelSelectionModes) > 0 {
		snap.StageModelSelectionModes = make(map[string]string, len(rs.StageModelSelectionModes))
		for k, v := range rs.StageModelSelectionModes {
			snap.StageModelSelectionModes[k] = v
		}
	}
	if len(rs.ModelRefusalFallbacks) > 0 {
		snap.ModelRefusalFallbacks = make([]ModelRefusalFallback, len(rs.ModelRefusalFallbacks))
		copy(snap.ModelRefusalFallbacks, rs.ModelRefusalFallbacks)
	}
	if len(rs.StageAdapters) > 0 {
		snap.StageAdapters = make(map[string]string, len(rs.StageAdapters))
		for k, v := range rs.StageAdapters {
			snap.StageAdapters[k] = v
		}
	}
	if len(rs.StageProviderAuth) > 0 {
		snap.StageProviderAuth = make(map[string]StageProviderAuth, len(rs.StageProviderAuth))
		for k, v := range rs.StageProviderAuth {
			v.ScopeRepos = append([]string(nil), v.ScopeRepos...)
			snap.StageProviderAuth[k] = v
		}
	}
	if len(rs.StageExecutionPaths) > 0 {
		snap.StageExecutionPaths = make(map[string]string, len(rs.StageExecutionPaths))
		for k, v := range rs.StageExecutionPaths {
			snap.StageExecutionPaths[k] = v
		}
	}
	if len(rs.StagePuntReasons) > 0 {
		snap.StagePuntReasons = make(map[string]string, len(rs.StagePuntReasons))
		for k, v := range rs.StagePuntReasons {
			snap.StagePuntReasons[k] = v
		}
	}
	if len(rs.StageGateResults) > 0 {
		snap.StageGateResults = make(map[string][]StageGateResult, len(rs.StageGateResults))
		for k, v := range rs.StageGateResults {
			copied := make([]StageGateResult, len(v))
			copy(copied, v)
			snap.StageGateResults[k] = copied
		}
	}
	if len(rs.StageAnomalies) > 0 {
		snap.StageAnomalies = make(map[string][]Anomaly, len(rs.StageAnomalies))
		for k, v := range rs.StageAnomalies {
			copied := make([]Anomaly, len(v))
			copy(copied, v)
			snap.StageAnomalies[k] = copied
		}
	}
	if len(rs.StageRecoveryAttempts) > 0 {
		snap.StageRecoveryAttempts = make(map[string][]RecoveryAttempt, len(rs.StageRecoveryAttempts))
		for k, v := range rs.StageRecoveryAttempts {
			copied := make([]RecoveryAttempt, len(v))
			copy(copied, v)
			snap.StageRecoveryAttempts[k] = copied
		}
	}
	if len(rs.TerminatingStageTokens) > 0 {
		snap.TerminatingStageTokens = make(map[string]StageResult, len(rs.TerminatingStageTokens))
		for k, v := range rs.TerminatingStageTokens {
			snap.TerminatingStageTokens[k] = v
		}
	}
	return snap
}

// copyBudgetEstimate returns a copy of est so a snapshot never aliases the
// live runtime's estimate (nil stays nil).
func copyBudgetEstimate(est *V2BudgetEstimate) *V2BudgetEstimate {
	if est == nil {
		return nil
	}
	c := *est
	return &c
}
