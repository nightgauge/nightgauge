// Package orchestrator — autonomous.go implements the AutonomousScheduler,
// a continuous monitoring loop that sits above the existing Scheduler. It
// builds the cross-repo dependency graph (via depgraph), determines the
// optimal next items to execute based on priority/critical-path analysis,
// fills pipeline slots, and cascades unblocks across repos when items complete.
package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/nightgauge/nightgauge/internal/trust"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/depgraph"
	"github.com/nightgauge/nightgauge/internal/execution"
	"github.com/nightgauge/nightgauge/internal/focus"
	"github.com/nightgauge/nightgauge/internal/forge"
	"github.com/nightgauge/nightgauge/internal/forge/boardcache"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/hooks"
	"github.com/nightgauge/nightgauge/internal/intelligence/baselineGate"
	"github.com/nightgauge/nightgauge/internal/intelligence/routing"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/providerkey"
	"github.com/nightgauge/nightgauge/internal/runstate"
	"github.com/nightgauge/nightgauge/internal/skillrender"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/internal/workorder"
	"github.com/nightgauge/nightgauge/pkg/types"
)

// AutonomousConfig holds configuration for the autonomous scheduler loop.
type AutonomousConfig struct {
	ScanInterval  time.Duration // default 30s — how often to re-scan boards (active cadence)
	MaxConcurrent int           // pipeline slots across all repos
	BudgetCeiling int64         // global token budget (0 = unlimited)
	DebounceRepos bool          // only re-query repos with recent completions
	DryRun        bool          // show what would run without executing
	PickupBacklog bool          // dispatch Backlog items after all Ready items are done (default: false)
	AllowSelfRepo bool          // permit dispatching issues in the running binary's own repo (#292; default false — see docs/AUTONOMOUS_ORCHESTRATOR.md)
	SafetyRails   *SafetyConfig // safety rail overrides (nil = use defaults)

	// IdleScanInterval is the polling cadence used after the loop has been
	// idle for IdleCyclesBeforeBackoff cycles in a row (no candidates AND no
	// running pipelines). When 0 or <= ScanInterval, idle backoff is
	// disabled and the loop ticks at ScanInterval forever. (#3023 phase 1)
	IdleScanInterval time.Duration
	// IdleCyclesBeforeBackoff is the number of consecutive idle cycles
	// before the loop widens to IdleScanInterval. Default 4.
	IdleCyclesBeforeBackoff int

	// RateAwareCadence enables stretching the active scan interval based on
	// measured per-cycle GraphQL cost and remaining rate-limit headroom, so a
	// fixed cadence can't multiply past the hourly budget (#172). Default
	// true. This is orthogonal to IdleScanInterval — idle backoff triggers on
	// no-work, rate-aware cadence triggers on GraphQL pressure; the two
	// compose via "longer interval wins" (see scanCadence()).
	RateAwareCadence bool
	// MaxScanInterval is the ceiling rate-aware cadence stretches to under
	// sustained GraphQL pressure. Default 10 minutes — independent of
	// IdleScanInterval's 5-minute default since they represent different
	// reasons to wait.
	MaxScanInterval time.Duration

	// Refinement fields
	RefinementEnabled       bool          // default: true — enable refinement scan loop
	RefinementInterval      time.Duration // default: 60s (min 30s) — interval between refinement scans
	RefinementMaxConcurrent int           // default: 1 (max 3) — concurrent refinement slots
	RefinementCooldown      time.Duration // default: 5m — per-issue cooldown after refinement

	// RefinementBacklog gates tier-3 refinement — every open issue that is on
	// no project board, or on one without a Ready status or a Priority
	// (autonomous.refinement_backlog, default FALSE). When false the scan only
	// refines what the dispatch scan is about to consume: board Ready, board
	// Backlog-with-priority, and anything explicitly labelled auto-process.
	//
	// Default off because a backlog sweep is unbounded work at a model call
	// each: 165 unrefined issues at the default rate rail is ~17 hours of
	// Sonnet calls on issues that may never dispatch (#1514). Turning it on is
	// a deliberate cost opt-in.
	RefinementBacklog bool

	// AutoActionable controls whether auto-refined issues go to Ready (true) or Backlog (false).
	AutoActionable bool

	// PerRepoMax is the default per-repository concurrency cap
	// (concurrency.per_repo_max). 0 → 1 (serialize per repo). Applies to any
	// repo without a RepositoryMaxConcurrent override.
	PerRepoMax int

	// RepositoryMaxConcurrent maps repo names (short or fully-qualified) to a
	// per-repo concurrency cap that overrides PerRepoMax. The scheduler skips
	// dispatching from a repo when its currently-running count meets or
	// exceeds this cap. Populated by main.go from
	// concurrency.repository_overrides.
	RepositoryMaxConcurrent map[string]int

	// GraphCacheTTL is how long a built dependency graph is reused before
	// BuildGraph is called again. Set to 0 to disable caching (always rebuild).
	// Default: 5 minutes. Cache is always invalidated on TriggerRescan.
	GraphCacheTTL time.Duration

	// DisableEpicBlockedByCascade, when true, disables the default behaviour
	// where a sub-issue is treated as blocked when its parent epic has an open
	// blockedBy dependency. Set via autonomous.disable_epic_blockedby_cascade
	// in .nightgauge/config.yaml. Default: false (cascade enabled).
	DisableEpicBlockedByCascade bool

	// StuckEpicDetectionEnabled gates the no-silent-stall watchdog (#4073). When
	// true (default), each idle cycle scans for epics that are open with open
	// sub-issues but have zero eligible work, no running pipeline, and no
	// sub-issue actively recovering — surfacing them instead of looking "done".
	StuckEpicDetectionEnabled bool
	// StuckEpicWebhookURL is the resolved Discord webhook URL for stalled-epic
	// alerts (resolved by main.go from the configured env var). Empty disables
	// the Discord sink; detection still surfaces via state + the CLI.
	StuckEpicWebhookURL string
	// StuckEpicReAlertAfter is the cooldown before re-alerting on the same
	// still-stalled epic. Default: 6h.
	StuckEpicReAlertAfter time.Duration

	// ExcludeLabels lists human-only labels (autonomous.exclude_labels,
	// default ["owner-action", "blocked"]) that the candidate loop refuses to dispatch —
	// see the skip check beside the type:epic exclusion below. Resolved by
	// main.go via config.AutonomousConfig.ResolvedExcludeLabels(); empty here
	// falls back to defaultExcludeLabels so callers that construct this
	// struct directly (tests, other entry points) still get the safety net.
	// Issue #317.
	ExcludeLabels []string
}

// defaultExcludeLabels mirrors config.DefaultExcludeLabels without importing
// the config package here (autonomous.go stays config-shape-agnostic; main.go
// is the only place that reads config.yaml and bridges it into this runtime
// struct). Both must be changed together — TestDefaultExcludeLabels_MirrorsConfig
// asserts the pair, so the copy cannot drift silently.
//
// "blocked" joined "owner-action" in #1492: the label's own description
// promises the scheduler skips it, and for as long as this slice held only
// owner-action nothing did.
var defaultExcludeLabels = []string{"owner-action", "blocked"}

// resolvedExcludeLabels returns cfg.ExcludeLabels, falling back to
// defaultExcludeLabels when unset (#317).
func resolvedExcludeLabels(cfg []string) []string {
	if len(cfg) == 0 {
		return defaultExcludeLabels
	}
	return cfg
}

// excludedLabelMatch reports whether any of `labels` case-insensitively
// matches an entry in `excludeLabels`, returning the matched label for
// diagnostics. Shared by the autonomous candidate loop and the epic-enqueue
// sub-issue filter (scheduler.go EnqueueEpic) so both paths agree on what
// counts as a human-only issue (#317).
func excludedLabelMatch(labels, excludeLabels []string) (string, bool) {
	for _, exclude := range excludeLabels {
		for _, label := range labels {
			if strings.EqualFold(label, exclude) {
				return label, true
			}
		}
	}
	return "", false
}

// ExcludedLabelMatch is the exported form of excludedLabelMatch for callers
// outside the orchestrator package that need the identical human-only-label
// check before their own enqueue path (e.g. the `queue add` CLI command's
// single-issue branch — see cmd/nightgauge/main.go). Issue #317.
func ExcludedLabelMatch(labels, excludeLabels []string) (string, bool) {
	return excludedLabelMatch(labels, excludeLabels)
}

// DefaultAutonomousConfig returns sensible defaults for the autonomous scheduler.
func DefaultAutonomousConfig() AutonomousConfig {
	return AutonomousConfig{
		ScanInterval:            30 * time.Second,
		MaxConcurrent:           3,
		BudgetCeiling:           0,
		DebounceRepos:           true,
		DryRun:                  false,
		RefinementEnabled:       true,
		RefinementInterval:      60 * time.Second,
		RefinementMaxConcurrent: 1,
		RefinementCooldown:      5 * time.Minute,
		// Tier 3 (the open backlog) is a cost opt-in, off by default (#1514).
		RefinementBacklog: false,
		// #3023 phase 1: when the loop sits idle for 4 cycles in a row
		// (default 2 minutes at base 30s cadence) it widens to 5 minutes.
		// Snaps back to base on any rescan trigger or candidate appearance.
		IdleScanInterval:          5 * time.Minute,
		IdleCyclesBeforeBackoff:   4,
		RateAwareCadence:          true,
		MaxScanInterval:           10 * time.Minute,
		GraphCacheTTL:             5 * time.Minute,
		StuckEpicDetectionEnabled: true,
		StuckEpicReAlertAfter:     6 * time.Hour,
		ExcludeLabels:             defaultExcludeLabels,
	}
}

// RunningItem tracks an in-flight pipeline execution.
type RunningItem struct {
	Repo      string `json:"repo"`
	Number    int    `json:"number"`
	Title     string `json:"title"`
	StartedAt string `json:"startedAt"`
}

// CompletedItem records a successfully completed pipeline run.
type CompletedItem struct {
	Repo        string `json:"repo"`
	Number      int    `json:"number"`
	Title       string `json:"title"`
	CompletedAt string `json:"completedAt"`
}

// FailedItem records a pipeline run that ended in failure.
//
// Items are deduplicated by `{repo, number}` — if the same issue fails
// multiple times, one FailedItem is kept and `AttemptCount` is incremented,
// `FailedAt`/`Reason` are updated to the latest attempt, and `FirstFailedAt`
// is preserved from the first attempt. State files written before this
// schema existed may contain duplicate entries per issue; `loadState`
// migrates them on the next read.
type FailedItem struct {
	Repo          string `json:"repo"`
	Number        int    `json:"number"`
	Title         string `json:"title"`
	FailedAt      string `json:"failedAt"`
	Reason        string `json:"reason,omitempty"`
	AttemptCount  int    `json:"attemptCount,omitempty"`
	FirstFailedAt string `json:"firstFailedAt,omitempty"`

	// Kind is the terminal failure kind (`TerminalKind*`) the entry was
	// recorded with — the same vocabulary the classifier, the run records and
	// docs/FAILURE_TAXONOMY.md already speak, stored verbatim rather than
	// mapped into a second retryability enum that would then have to be kept
	// in lockstep with it. Retryability is derived from it by
	// HoldForTerminalKind.
	//
	// It exists because "sidelined pending a human", "parked as not pipeline
	// work" and "crashed, retry later" were three different states stored as
	// one. The graph reconcile that recovers crashed runs therefore also
	// recovered the ones a human was supposed to look at: an
	// architecture-approval halt was re-admitted 21ms after it was raised and
	// re-dispatched three seconds later, spending a full planning + dev lap on
	// a production-touching change nobody had approved (#1486).
	//
	// Empty is meaningful, and is the only reading of an absent field: an
	// entry written before this field existed, or one whose failure carried no
	// classified kind, is retryable — which is precisely what the reconcile did
	// for every entry before #1486, so old state files keep their behaviour
	// without a migration.
	Kind string `json:"kind,omitempty"`

	// RetryCapped marks an entry recorded when Kind reached its consecutive
	// retry cap (permissionDeniedMaxAttempts). Kind alone cannot hold it:
	// permission_denied retries below the cap, so it is not a held kind. The
	// flag holds the entry for an operator (HoldOperatorResume) instead of
	// letting the reconcile re-admit it into the same denial (#1756).
	RetryCapped bool `json:"retryCapped,omitempty"`

	// ReleasePending marks a HoldArchitectureApproval entry whose approval has
	// landed but whose move back to Ready has not (#2717). The entry stays in
	// the Failed list until every board carrying the issue reads Ready, so a
	// failed board write is retried on the next reconcile instead of leaving
	// the approved issue parked in In progress or In review, where the
	// scheduler never dispatches it. See releaseArchitectureHold.
	ReleasePending bool `json:"releasePending,omitempty"`

	// KeyFallbackRetry marks a provider_billing entry whose stored key is
	// exhausted and whose scope runs on_exhausted: fallback (#4232) or ask
	// (#4245): the pipeline scheduled a retry through the key gate, which runs
	// it on the subscription login or holds it for the operator. The kind's
	// operator hold is lifted — re-admission meets the gate, which withholds
	// the key, instead of the unchanged condition the hold exists to prevent.
	// recordFailureLocked clears it on the next attempt, like RetryCapped.
	KeyFallbackRetry bool `json:"keyFallbackRetry,omitempty"`

	// RetryMerge marks a merge_queue_base_failed entry the operator asked to
	// retry from the parked card (#3979). The in-review reconcile moves its
	// CLEAN, green PR back to Ready once, so the next dispatch re-runs
	// pr-merge and re-enqueues the same PR without a feature-dev pass. Without
	// the flag a base failure is never re-admitted: the base may still be red.
	// recordFailureLocked clears it on the next attempt, like RetryCapped.
	RetryMerge bool `json:"retryMerge,omitempty"`
}

// hold returns the human act this entry waits for: HoldNone for an entry
// carrying a scheduled subscription-login retry (#4232), else the hold its
// Kind names (HoldForTerminalKind), else HoldOperatorResume for an entry
// recorded at its retry cap, else HoldNone.
func (f FailedItem) hold() string {
	if f.KeyFallbackRetry {
		return HoldNone
	}
	if h := HoldForTerminalKind(f.Kind); h != HoldNone {
		return h
	}
	if f.RetryCapped {
		return HoldOperatorResume
	}
	return HoldNone
}

// InReviewWithoutPRItem is a board item in "In review" with no open PR of its
// own behind it (#1496). See AutonomousState.InReviewWithoutPR.
type InReviewWithoutPRItem struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	Title  string `json:"title,omitempty"`
}

// RefinementItem tracks an in-flight or completed refinement operation.
type RefinementItem struct {
	Repo        string `json:"repo"`
	Number      int    `json:"number"`
	Title       string `json:"title"`
	StartedAt   string `json:"startedAt,omitempty"`
	CompletedAt string `json:"completedAt,omitempty"`
	FailedAt    string `json:"failedAt,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// AutonomousState is the persistent state of the autonomous scheduler.
type AutonomousState struct {
	Status        string          `json:"status"` // "running", "paused", "stopped", "complete", "budget_exhausted", "safety_tripped"
	StartedAt     string          `json:"startedAt"`
	LastScanAt    string          `json:"lastScanAt"`
	Running       []RunningItem   `json:"running"`
	Completed     []CompletedItem `json:"completed"`
	Failed        []FailedItem    `json:"failed"`
	Remaining     int             `json:"remaining"`
	TokensSpent   int64           `json:"tokensSpent"`
	TokensCeiling int64           `json:"tokensCeiling"`
	CyclesRun     int             `json:"cyclesRun"`
	Safety        *SafetyState    `json:"safety,omitempty"`

	// BoardRecoveryInFlight is the number of detached BOARD-RECOVERY goroutines
	// still running (#489) — revert-to-Ready, move-to-Done,
	// promote-unblocked, sideline-halt, and nothing else. It counts the
	// goTrackedBoardOp population, not every tracked goroutine: the tracked
	// population also holds the refinement loop, a queued pipeline run and the
	// status-change emit, none of which has a board mutation to lose, and the
	// refinement loop alone would make this field read 1 forever in the default
	// config.
	//
	// Runtime-only: Status() stamps it onto the snapshot it returns, never onto
	// as.state, so the persisted state.json always carries 0 and loadState
	// never resurrects a stale count.
	//
	// It exists because `autonomous.stop` is a PAUSE — it neither cancels nor
	// joins this work, deliberately — so after a stop there can be a tail of
	// board mutations in flight with no other surface reporting it. No
	// omitempty: "zero in flight" is an answer the operator needs, and
	// omitting it would make a settled scheduler indistinguishable from a
	// client too old to know the field.
	BoardRecoveryInFlight int `json:"boardRecoveryInFlight"`

	// EndpointSlots is the scheduler's endpoint slot ledger (#1679): slots
	// in use per declared OpenCode endpoint and every stage waiting for one.
	// Runtime-only, like BoardRecoveryInFlight: stamped onto the snapshot
	// Status() returns, never persisted.
	EndpointSlots *EndpointSlotsStatus `json:"endpointSlots,omitempty"`

	// SleepAssertion reports whether the daemon holds its macOS sleep
	// assertion (caffeinate) while the scheduler runs, and its pid (#3136).
	// Runtime-only, like BoardRecoveryInFlight: stamped onto the snapshot
	// Status() returns, never persisted.
	SleepAssertion *SleepAssertionStatus `json:"sleepAssertion,omitempty"`

	// LifetimeIssueFailures tracks failures across sessions (NOT cleared on
	// Resume). Used to enforce the per-issue terminal-failure cap so a single
	// broken issue cannot be retried indefinitely. Cleared only by an explicit
	// ClearIssueFailures call (manual triage). Key: "repo#number".
	// See #3020 — original incident burned $64.77 retrying the same issue 3x
	// at $21.59/run because Resume() reset the per-session counter.
	LifetimeIssueFailures map[string]int `json:"lifetimeIssueFailures,omitempty"`

	// RetryInReview holds the keys ("repo#number") an operator retried from a
	// parked card (#4289). The in-review reconcile re-admits such an issue's
	// OPEN PR once, whatever its merge state, then consumes the key. A new
	// failure clears it. merge_queue_base_failed keeps its stricter
	// FailedItem.RetryMerge rule (#3979) and is never recorded here.
	RetryInReview map[string]bool `json:"retryInReview,omitempty"`

	// QuarantinedIssues holds the keys ("repo#number") that tripped the
	// per-issue lifetime-failure cap. A quarantined issue is skipped by the
	// dispatch loop but every OTHER issue in the workspace keeps dispatching
	// normally — unlike the old behavior where a single chronically-broken
	// issue set Status="safety_tripped" and paused the entire fleet across
	// every repo (#127). Cleared only by an explicit ClearIssueFailures call
	// or by reconcileStateAgainstGraph pruning a stale entry (issue
	// transferred/deleted/closed). Key: "repo#number".
	QuarantinedIssues map[string]bool `json:"quarantinedIssues,omitempty"`

	// ClosedStops are issues whose last run ended issue_closed (#3081), keyed
	// "repo#number", valued with the stop's time. They stay out of the
	// candidate set until the graph shows the close, so a closed issue the
	// board still lists as Ready is dispatched at most once.
	ClosedStops map[string]string `json:"closedStops,omitempty"`

	// PendingPRRechecks are failed runs whose PR nobody has been able to read
	// since the run ended (#2607): a transient kill after pr-create, or a
	// revert that could not list the repository's open PRs. The PR may merge
	// server-side while the forge is unreachable, and once the issue closes it
	// leaves the graph, so without this list the post-merge path never runs.
	// reconcilePRRechecks re-reads each entry every scan until the forge
	// answers. See autonomous_pr_recheck.go.
	PendingPRRechecks []PRRecheckItem `json:"pendingPrRechecks,omitempty"`

	// Refinement state
	RefinementRunning    []RefinementItem `json:"refinementRunning,omitempty"`
	RefinementCompleted  []RefinementItem `json:"refinementCompleted,omitempty"`
	RefinementFailed     []RefinementItem `json:"refinementFailed,omitempty"`
	LastRefinementScanAt string           `json:"lastRefinementScanAt,omitempty"`

	// Diagnostics from the most recent prioritize() pass. Populated every
	// scan cycle so the UI / IPC consumers can surface "why is autonomous
	// idle?" without grepping go-backend.log. Cleared/overwritten each
	// cycle — historical per-cycle data is in the rotating logs.
	LastNodeCount        int            `json:"lastNodeCount,omitempty"`
	LastCandidateCount   int            `json:"lastCandidateCount,omitempty"`
	LastRejectionReasons map[string]int `json:"lastRejectionReasons,omitempty"`
	// InReviewWithoutPR lists the board items the last prioritize() pass found
	// in "In review" with no open PR behind them (#1496). Nothing dispatches
	// such an item, so without this list it is rejected on every scan with no
	// record anywhere. Only repos whose open-PR query succeeded contribute: a
	// failed query is "unverified", never "no PR".
	InReviewWithoutPR []InReviewWithoutPRItem `json:"inReviewWithoutPR,omitempty"`

	// Diagnostics from the most recent Backlog->Ready promotion scan (either
	// promoteUnblockedOnStartup or promoteUnblockedToReady — #288). Mirrors
	// the LastNodeCount/LastCandidateCount/LastRejectionReasons pattern above
	// so "why hasn't anything promoted?" is answerable without grepping logs.
	// Overwritten by whichever promotion function ran most recently.
	LastPromotionConsidered       int            `json:"lastPromotionConsidered,omitempty"`
	LastPromotionEligible         int            `json:"lastPromotionEligible,omitempty"`
	LastPromotionPromoted         int            `json:"lastPromotionPromoted,omitempty"`
	LastPromotionRejectionReasons map[string]int `json:"lastPromotionRejectionReasons,omitempty"`

	// GraphQL cost tracking for rate-aware cadence (#172). LastCycleGraphQLCost
	// is the most recent cycle's measured cost (remaining diffed before/after
	// runCycle); AvgCycleGraphQLCost is an EWMA (alpha=graphQLCostEWMAAlpha)
	// used by rateAwareCadence() to project consumption at the current cadence.
	LastCycleGraphQLCost int     `json:"lastCycleGraphQLCost,omitempty"`
	AvgCycleGraphQLCost  float64 `json:"avgCycleGraphQLCost,omitempty"`

	// RateLimitPressureActive is true when "github-rate-limit-headroom"
	// dispatch rejections occurred in at least rateLimitPressureThreshold of
	// the last rateLimitPressureWindow cycles (#172, ADR-002) — a scheduler-
	// local anomaly signal so sustained pressure surfaces as an anomaly
	// instead of a routine, invisible occurrence. rejectionWindow is the
	// rolling window itself (true = cycle ended with the rejection); not
	// persisted to JSON — reconstructed from behavior, not needed across
	// restarts.
	RateLimitPressureActive bool   `json:"rateLimitPressureActive,omitempty"`
	rejectionWindow         []bool `json:"-"`

	// Why the scheduler is currently paused/safety-tripped. Recorded on
	// every Pause()/safety-trip transition so future investigations don't
	// depend on log archeology (Issue #3251). Cleared on Resume()/Run().
	// PauseReason is a short human-readable explanation (e.g. "user
	// requested via UI", "haltQueueOnSlotFailure: issue #3239 failed at
	// pr-merge", "safety: rate limit exceeded"). PauseTriggeredBy is a
	// structured tag identifying the caller ("user", "haltQueueOnSlotFailure",
	// "safety:rate-limit", "safety:circuit-breaker", "safety:health-gate",
	// "safety:epic-checkpoint"). PausedAt is ISO-8601.
	PauseReason      string `json:"pauseReason,omitempty"`
	PauseTriggeredBy string `json:"pauseTriggeredBy,omitempty"`
	PausedAt         string `json:"pausedAt,omitempty"`

	// MachineHalt is the latch: a halt the SCHEDULER raised, which only an
	// explicit human Resume may clear (#405). Its presence — not the current
	// Status — is the authoritative answer to "is the fleet halted awaiting
	// triage?".
	//
	// Status cannot carry that fact, because every exit path overwrites it:
	// complete() writes its exit reason unconditionally, so a SIGTERM
	// (VS Code reload, `serve` shutdown) persists "cancelled" over a halted
	// fleet and Stop() persists "stopped". Both look, on the next load, like
	// an ordinary end of session — the halt evaporated and the standing
	// blocking_fleet card retracted on the first cycle with nobody having
	// triaged anything. A separate field survives those writes by
	// construction, and loadState/Run restore Status from it.
	MachineHalt *MachineHaltRecord `json:"machineHalt,omitempty"`

	// PID is the OS process ID of the scheduler that last wrote this state
	// while Status was "running". Set in Run() alongside StartedAt. Lets any
	// reader — in-process or a separate `autonomous status` CLI invocation —
	// independently verify whether the writer is still alive, rather than
	// trusting a possibly-stale on-disk "running" status (Issue #274).
	PID int `json:"pid,omitempty"`

	// RestartedFromRunning is true when loadState() found a persisted
	// "running"/"paused" status, i.e. the process exited without a clean
	// Stop()/complete() call. Run() clears it back to false. Distinguishes
	// "we recovered from an ungraceful exit" (true) from "an operator or the
	// scheduler itself stopped it deliberately" (false). Issue #274.
	//
	// Independent of MachineHalt (#405): HOW the process died and WHY the
	// fleet was halted are two different facts. An ungraceful exit still sets
	// this flag while the latch keeps the halt; a graceful shutdown of a
	// halted fleet leaves it false and the latch still holds. Only the
	// ungraceful-exit rule (persisted status running/paused) sets it — the
	// latch's own status restore never does.
	RestartedFromRunning bool `json:"restartedFromRunning,omitempty"`

	// QuotaCooldownUntil is the ISO-8601 wall-clock time until which the
	// scheduler must NOT dispatch any new pipeline runs because the upstream
	// Anthropic 5-hour rate-limit bucket is known-exhausted. Set when any
	// pipeline run terminates with TerminalKindRateLimitQuotaExhausted (or
	// TerminalKindStreamIdleTimeout when a `resetsAt=<unix>` hint is present
	// in the failure text). Auto-clears at expiry — the next runCycle tick
	// resumes dispatching without operator action.
	//
	// This is distinct from `PauseReason`/`Status="paused"` (operator
	// action) and `Status="safety_tripped"` (manual triage required). A
	// quota cooldown is a transient wait. Issue #3431 — closes the gap left
	// by the per-issue 1-hour backoff in #3398/#3386 which let other Ready
	// items continue dispatching into the same exhausted bucket and burning
	// $2-14 of front-loaded cache_creation tokens per dead session.
	QuotaCooldownUntil  string `json:"quotaCooldownUntil,omitempty"`
	QuotaCooldownReason string `json:"quotaCooldownReason,omitempty"`
	// PlanPauseUntil and FirmCooldownUntil record what holds QuotaCooldownUntil,
	// which stays the later of the two (#4387). The first is the deadline of a
	// subscription-plan rejection, which a stored key can lift for the
	// repositories it covers. The second is the latest deadline of any other
	// cause, which nothing lifts. A cooldown with neither is not lifted.
	PlanPauseUntil    string `json:"planPauseUntil,omitempty"`
	FirmCooldownUntil string `json:"firmCooldownUntil,omitempty"`
	// QuotaCooldownCoveredRepos names the repositories that keep dispatching on
	// the stored key while the plan pause holds the others, sorted.
	QuotaCooldownCoveredRepos []string `json:"quotaCooldownCoveredRepos,omitempty"`

	// PendingRetries lists issues that failed and are waiting out a backoff
	// before re-dispatch, newest deadline last. Projected from the scheduler's
	// in-memory retryBackoff on every persist.
	//
	// This exists because a run in backoff was previously INVISIBLE: the
	// deadline lived only in an unexported map and a log line, so the UI could
	// not distinguish "recovering from a provider outage" from "idle, nothing
	// to do". An operator watching a self-healing fleet saw a stalled one and
	// reasonably started intervening. Only entries whose deadline is still in
	// the future appear — an expired entry means eligible-now, not waiting.
	// Issue #195.
	PendingRetries []PendingRetry `json:"pendingRetries,omitempty"`

	// ConfigWarnings holds config-coherence warnings produced at Run() startup.
	// Cleared and re-generated on each Run() call. Persisted so
	// `autonomous status` can surface them after the fact.
	// Issue #3640.
	ConfigWarnings []ConfigWarning `json:"configWarnings,omitempty"`

	// StuckEpics holds the epics flagged as stalled on the most recent idle scan
	// (#4073). Re-computed each idle cycle; surfaced via `autonomous stuck-epics`
	// and the IPC snapshot. Empty when nothing is stalled.
	StuckEpics []StuckEpic `json:"stuckEpics,omitempty"`

	// PausedRepos is the REPO-SCOPED halt (#1148), keyed "owner/repo".
	//
	// A terminal stage failure is evidence about ONE repository — its code,
	// its tests, its worktree, its branch. Before this, the extension's
	// haltQueueOnSlotFailure answered it by pausing the whole fleet: Status
	// went to "paused" and every OTHER repository in a multi-repo workspace
	// stopped dispatching until a human clicked Resume. The blast radius was
	// the workspace; the evidence was one issue.
	//
	// This is the same shape as QuarantinedIssues (#127) one level up: a
	// targeted, persisted, human-cleared skip that the dispatch loop consults
	// per candidate, leaving every unaffected repo running. It is deliberately
	// NOT the MachineHalt latch — that latch means "the FLEET is waiting on a
	// human", and claiming it for a single repo is the over-reach being fixed.
	// A repo entry is its own latch: it survives restarts because it is
	// persisted, and it is cleared only by ResumeRepo (per-repo Resume) or
	// Resume (the fleet-wide Resume, which means "go again" everywhere).
	PausedRepos map[string]*RepoPauseRecord `json:"pausedRepos,omitempty"`
}

// RepoPauseRecord is one repository's halt (#1148) — the per-repo analogue of
// PauseReason/PauseTriggeredBy/PausedAt plus the structured fields the
// terminal-failure card needs to stay discoverable after a restart.
//
// It carries Issue/Stage because a paused repo that cannot say WHICH issue
// stopped it is exactly the "silently forgotten" state the issue's acceptance
// criteria forbid: the UI renders these fields, so the operator sees "acme/web
// paused — #12 failed at feature-validate" rather than an unexplained gap in
// dispatch.
type RepoPauseRecord struct {
	Repo        string `json:"repo"`
	Reason      string `json:"reason,omitempty"`
	TriggeredBy string `json:"triggeredBy,omitempty"`
	PausedAt    string `json:"pausedAt,omitempty"`
	Issue       int    `json:"issue,omitempty"`
	Stage       string `json:"stage,omitempty"`
}

// MachineHaltRecord is the persisted machine-halt latch (#405). It is written
// exactly where a machine halt is raised and cleared in exactly one place —
// clearMachineHaltLocked, reached only from Resume() (the operator's explicit
// action, including the card options that invoke it) and from the offline
// `nightgauge autonomous resume` primitive.
//
//   - Tag is the raising trigger, the same vocabulary as PauseTriggeredBy
//     ("haltQueueOnSlotFailure", "safety:rail-check", CascadePauseReason). The
//     card producers key off it, so the halt survives even a wipe of the
//     provenance fields.
//   - Status is the status the halt belongs to ("paused" for the slot-failure
//     halt, "safety_tripped" for the safety rails), restored by loadState and
//     by Run() over whatever exit status a shutdown wrote.
type MachineHaltRecord struct {
	Tag    string `json:"tag"`
	Status string `json:"status"`
}

// AutonomousStatusChange is the payload fired by onStatusChange whenever
// state.Status transitions. Carries everything the VSCode extension needs to
// refresh the autonomous badge without re-querying via IPC (Issue #3251).
type AutonomousStatusChange struct {
	Status           string `json:"status"`
	PauseReason      string `json:"pauseReason,omitempty"`
	PauseTriggeredBy string `json:"pauseTriggeredBy,omitempty"`
	RunningCount     int    `json:"runningCount"`
	Remaining        int    `json:"remaining"`
}

// MaxLifetimeFailuresPerIssue is the cap on cross-session failures for a single
// issue before autonomous refuses to retry it without explicit user action.
// Default 2 — first failure may be transient/flaky, second confirms a real
// problem. After the cap is hit, the dispatch loop trips safety mode with a
// reason naming the offending issue so the user can triage and ClearIssueFailures.
const MaxLifetimeFailuresPerIssue = 2

// streamIdleTimeoutBackoff is the per-issue backoff applied when a pipeline
// stage fails with TerminalKindStreamIdleTimeout (Issue #3398). The cause is
// environmental — typically the Anthropic 5-hour rate-limit bucket being
// depleted with overage rejected (`out_of_credits`). One hour is long enough
// to clear most rate-limit windows without keeping the issue parked
// indefinitely, and is far longer than the default exponential backoff
// (which would re-fire under the same API conditions and burn another full
// run's tokens).
const streamIdleTimeoutBackoff = 1 * time.Hour

// stallKillBackoff is the per-issue backoff applied when a pipeline stage is
// stall-killed (agent exceeded the idle or hard-cap threshold). Stall-kills
// are transient — the agent ran out of time or context, not because the issue
// has a code defect. 30 minutes gives the system breathing room before the
// next attempt without parking the issue for the full stream-idle-timeout
// window. The issue does NOT count toward the lifetime failure cap so that
// repeated infrastructure stalls cannot permanently block a valid issue.
const stallKillBackoff = 30 * time.Minute

// isTransientRevertKind reports whether a terminal failure kind is an
// infrastructure event the retry backoff recovers from, not a defect of the
// issue or a stop someone asked for. revertFailedIssueStatus returns such an
// issue to Ready even when its own PR is open (#2554): the re-dispatch resumes
// at pr-merge on that PR. operator_stop is deliberately absent — the operator
// asked the run to end.
func isTransientRevertKind(kind string) bool {
	switch kind {
	case TerminalKindStallKill,
		TerminalKindRunawayProgress,
		TerminalKindStageCapKill,
		TerminalKindHostSlept,
		TerminalKindStreamIdleTimeout,
		TerminalKindRateLimitQuotaExhausted,
		TerminalKindApiOverloaded,
		TerminalKindApiConnectionLost,
		TerminalKindHarnessPermissionCheckUnavailable,
		TerminalKindModelStreamStalled,
		TerminalKindGitHubRateLimited,
		TerminalKindGitHubQuotaLow,
		TerminalKindGitHubNetworkOutage,
		TerminalKindNetworkUnavailable:
		return true
	}
	return false
}

// apiOverloadedBackoff is the per-issue backoff applied when the Anthropic API
// returns a 529 "Overloaded" response (TerminalKindApiOverloaded). Overload is
// a brief capacity blip that clears within minutes — unlike a depleted
// rate-limit bucket — so the backoff is short and NO global quota cooldown is
// applied: only the affected issue waits while the rest of the queue keeps
// flowing. Issue #3835 (WS4).
const apiOverloadedBackoff = 5 * time.Minute

// apiOverloadedBackoffCap bounds the escalating backoff computed by
// apiOverloadedBackoffFor. 30 minutes is 6x the base backoff and stays well
// below the ~4h quota-cooldown window used elsewhere in this file for
// genuinely resource-exhausted states — a sustained 529 outage still gets
// bounded, frequent-enough retries. Issue #194.
const apiOverloadedBackoffCap = 30 * time.Minute

// apiOverloadedMaxAttempts bounds consecutive transient-failure retries
// (TerminalKindApiOverloaded / TerminalKindApiConnectionLost) on the same
// issue before the scheduler stops re-dispatching it. At the cap this is
// roughly 4 hours of escalating backoff — matching the order of magnitude of
// the existing quota-cooldown window. Exceeding it does NOT increment
// LifetimeIssueFailures (a sustained provider outage is never the issue's
// fault); it only stops re-dispatch until an operator or Auto-Triage clears
// it. Issue #194.
const apiOverloadedMaxAttempts = 8

// permissionDeniedBackoff is the per-issue backoff applied when the harness
// denies a tool call (TerminalKindPermissionDenied) — most commonly a stage
// reaching for a forbidden foreground `sleep` wait loop. The stage has turns
// remaining and can pick a different approach on retry, so the backoff is
// short. Issue #289.
const permissionDeniedBackoff = 2 * time.Minute

// permissionDeniedMaxAttempts bounds consecutive permission-denial retries on
// the same issue before the scheduler stops re-dispatching it. A single
// denial is almost always cleared by the stage's next turn; repeated denials
// on the same issue mean the stage keeps reaching for the same forbidden
// pattern and needs a human or a skill-guidance fix, not more retries. The
// cap is terminal: the issue is held for an operator (FailedItem.RetryCapped,
// #1756). Does NOT increment LifetimeIssueFailures either way — a harness
// denial is never the issue's fault. Issue #289.
const permissionDeniedMaxAttempts = 3

// apiOverloadedBackoffFor computes the escalating backoff for the given
// number of PRIOR consecutive transient failures (i.e. retryPlan.Attempts
// before this call), doubling per attempt and capped at
// apiOverloadedBackoffCap. attempts=0 (first failure) yields the base 5m
// backoff so a brief blip still recovers quickly. Issue #194.
func apiOverloadedBackoffFor(attempts int) time.Duration {
	if attempts < 0 {
		attempts = 0
	}
	backoff := apiOverloadedBackoff << attempts
	if backoff <= 0 || backoff > apiOverloadedBackoffCap {
		return apiOverloadedBackoffCap
	}
	return backoff
}

// PendingRetry is the exported, operator-facing view of one waiting issue. It
// is the wire form of retryPlan, carrying everything a UI needs to render
// "Retrying in 4:12 — provider overloaded (attempt 2)" without consulting the
// scheduler.
type PendingRetry struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	Title  string `json:"title,omitempty"`
	// RetryAfter is RFC3339. The UI derives its countdown from this rather than
	// a server-computed "seconds remaining", so the display stays truthful
	// between state pushes instead of freezing at the last snapshot.
	RetryAfter string `json:"retryAfter"`
	// Kind is the terminal failure kind (e.g. api_overloaded). Lets the UI show
	// a provider blip differently from a defect in our own work.
	Kind string `json:"kind,omitempty"`
	// Reason is the operator-facing phrasing of Kind.
	Reason string `json:"reason,omitempty"`
	// Attempts is the consecutive retry count for this issue.
	Attempts int `json:"attempts"`
}

// retryPlan is one issue's pending retry: when it may run again, and why it is
// waiting. The "why" is not decoration — a bare deadline is what made a run in
// backoff indistinguishable from an idle queue, so an operator watching a
// provider outage saw a stalled fleet rather than a recovering one (#195).
type retryPlan struct {
	// Until is the earliest time the issue may be re-dispatched.
	Until time.Time
	// Kind is the terminal failure kind that caused the wait (e.g.
	// api_overloaded), so the UI can distinguish weather from a real defect.
	Kind string
	// Reason is the operator-facing phrasing of Kind.
	Reason string
	// Attempts counts consecutive retries for this issue. It survives
	// re-dispatch (the entry is removed only on success or manual triage), so
	// it is a true consecutive count — and it is the counter #194 needs to
	// escalate backoff and stop an unbounded loop.
	Attempts int
}

// scheduleRetryLocked is the single writer for retryBackoff. It owns the nil-map
// guard that was previously copy-pasted at all eleven call sites and, more
// importantly, makes it impossible to record a deadline without also recording
// the reason the operator needs to see.
//
// Caller must hold as.mu.
func (as *AutonomousScheduler) scheduleRetryLocked(key, kind, reason string, until time.Time) {
	if as.retryBackoff == nil {
		as.retryBackoff = make(map[string]retryPlan)
	}
	as.retryBackoff[key] = retryPlan{
		Until:    until,
		Kind:     kind,
		Reason:   reason,
		Attempts: as.retryBackoff[key].Attempts + 1,
	}
}

// providerBillingFallbackBackoff is the modest per-issue backoff before a
// billing-rejected stored key's stage meets the key gate again (#4232, #4245).
// The retry needs no quota window — the key is exhausted and the gate withholds
// it — so the floor only prevents a hot loop.
const providerBillingFallbackBackoff = 2 * time.Minute

// blockedDependencyBackoff is the modest per-issue backoff applied when a
// dispatched issue is deferred because its blockedBy dependencies are still
// open (TerminalKindBlockedDependency). A deferral is NOT a failure, so the
// issue stays eligible (board → Ready) — the backoff only prevents a hot loop
// if the scheduler re-dispatches it while the blocker is still open. The
// blocker-close requeue (refreshBlockerStates / promoteUnblockedToReady)
// re-dispatches it promptly once the blocker actually closes, so this floor
// need not be long. Issue #305.
const blockedDependencyBackoff = 5 * time.Minute

// githubNetworkOutageCooldown is the GLOBAL dispatch cooldown applied when the
// pipeline-start preflight finds api.github.com unreachable
// (TerminalKindGitHubNetworkOutage). Unlike a quota dip there is no published
// reset time — most blips clear within seconds — so two minutes balances fast
// auto-recovery against hot-looping new dispatches into a dead network. The
// cooldown is global (not per-issue) because an outage affects every repo
// equally: any other Ready item dispatched during the window would fail the
// same preflight. Issue #4002.
const githubNetworkOutageCooldown = 2 * time.Minute

// quotaResetGrace is the buffer added to a parsed `resetsAt` Unix timestamp
// before the global cooldown expires. Anthropic resets the bucket exactly at
// `resetsAt`, but a small clock-skew margin avoids re-arming a millisecond
// before the API agrees that quota is back. Issue #3431.
const quotaResetGrace = 60 * time.Second

// resetsAtPattern extracts `resetsAt=<unix>` from a kill-marker / failure-text
// substring. Matches the canonical form emitted by skillRunner's
// `[rate-limit-quota-exhausted]` marker (e.g.
// `... five_hour bucket; resetsAt=1778428800`). Issue #3431.
var resetsAtPattern = regexp.MustCompile(`resetsAt=(\d{9,11})`)

// parseQuotaResetsAt looks for a `resetsAt=<unix>` token in failure text and
// returns the corresponding wall-clock time. Returns ok=false when the token
// is absent, malformed, or in the past (a past reset is useless for
// scheduling — fall back to the streamIdleTimeoutBackoff floor instead).
func parseQuotaResetsAt(text string, now time.Time) (time.Time, bool) {
	if text == "" {
		return time.Time{}, false
	}
	m := resetsAtPattern.FindStringSubmatch(text)
	if len(m) < 2 {
		return time.Time{}, false
	}
	unix, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	t := time.Unix(unix, 0)
	if !t.After(now) {
		return time.Time{}, false
	}
	return t, true
}

// computeQuotaCooldownUntil returns the wall-clock time until which the global
// dispatch cooldown should hold given a failure text and current time. When
// the text carries a `resetsAt=<unix>` hint, the cooldown runs until that
// time + a small grace; otherwise it falls back to the streamIdleTimeoutBackoff
// floor. The returned time is always at least `now + streamIdleTimeoutBackoff`
// — a parsed reset that's sooner than the floor is widened to the floor (the
// last failure proved the bucket is exhausted; trusting an aggressively-near
// reset risks immediately re-dispatching into the same wall).
func computeQuotaCooldownUntil(failureText string, now time.Time) time.Time {
	floor := now.Add(streamIdleTimeoutBackoff)
	if t, ok := parseQuotaResetsAt(failureText, now); ok {
		hinted := t.Add(quotaResetGrace)
		if hinted.After(floor) {
			return hinted
		}
	}
	return floor
}

// applyQuotaCooldownLocked sets the global Anthropic-quota cooldown that
// suspends all dispatches until the upstream rate-limit bucket resets.
// Caller must hold as.mu.
//
// The cooldown is the LATER of the existing cooldown (if any) and the new
// computed value — multiple concurrent failures all reporting the same
// resetsAt should not shorten the cooldown. planCause says the subscription
// plan rejected the stage, so a stored key may lift the cooldown for the
// repositories it covers (#4387).
//
// Issue #3431.
func (as *AutonomousScheduler) applyQuotaCooldownLocked(label, key, failureText string, planCause bool) {
	until := as.extendCooldownLocked(computeQuotaCooldownUntil(failureText, time.Now()), planCause)
	as.state.QuotaCooldownReason = fmt.Sprintf(
		"%s (Anthropic API quota exhausted; first observed via %s) — dispatch suspended until %s",
		label, key, until.UTC().Format(time.RFC3339))
	log.Printf("autonomous: GLOBAL quota cooldown until %s (triggered by %s for %s)",
		until.UTC().Format(time.RFC3339), label, key)
}

// applyGitHubQuotaCooldownLocked suspends ALL dispatch until the GitHub
// REST/GraphQL rate-limit bucket resets at resetAt. It is the GitHub-API
// sibling of applyQuotaCooldownLocked (which handles the Anthropic bucket) and
// deliberately writes the SAME QuotaCooldownUntil suspend field so the single,
// source-agnostic quotaCooldownActiveLocked gate in runCycle enforces both.
// Unlike the Anthropic path it takes an explicit reset time (the GitHub bucket
// publishes a precise X-RateLimit-Reset; there is no fuzzy text hint to parse)
// and never extends past one hour. Honors the longer of any existing cooldown
// and the new value so an active Anthropic cooldown is never shortened.
// Caller must hold as.mu. Issue #3896.
func (as *AutonomousScheduler) applyGitHubQuotaCooldownLocked(resetAt time.Time, detail string) {
	now := time.Now()
	until := resetAt
	// Defend against a missing/past reset: back off at least a minute so we
	// don't hot-loop dispatching into the same exhausted bucket.
	if !until.After(now) {
		until = now.Add(time.Minute)
	}
	// Cap at one hour — the GitHub bucket is hourly; anything longer is a bad
	// reading and would needlessly stall the queue.
	if max := now.Add(time.Hour); until.After(max) {
		until = max
	}
	until = as.extendCooldownLocked(until, false)
	as.state.QuotaCooldownReason = fmt.Sprintf(
		"GitHub API quota low (%s) — dispatch suspended until %s",
		detail, until.UTC().Format(time.RFC3339))
	log.Printf("autonomous: GitHub quota cooldown until %s (%s)",
		until.UTC().Format(time.RFC3339), detail)
}

// quotaCooldownActiveLocked returns true and the deadline when the global
// quota cooldown is still in effect. Auto-clears stale state in-place.
// Caller must hold as.mu.
func (as *AutonomousScheduler) quotaCooldownActiveLocked() (bool, time.Time) {
	if as.state.QuotaCooldownUntil == "" {
		return false, time.Time{}
	}
	deadline, err := time.Parse(time.RFC3339, as.state.QuotaCooldownUntil)
	if err != nil {
		// Malformed — clear it so we don't re-fail every cycle.
		as.clearCooldownLocked()
		return false, time.Time{}
	}
	if !time.Now().Before(deadline) {
		// Expired — clear it. Next runCycle resumes dispatching.
		as.clearCooldownLocked()
		log.Printf("autonomous: quota cooldown expired at %s, dispatching resumes",
			deadline.UTC().Format(time.RFC3339))
		return false, time.Time{}
	}
	return true, deadline
}

// extendCooldownLocked moves the shared dispatch cooldown to until, never
// earlier, records which kind of cause asked for it, and returns the deadline
// in force. Caller must hold as.mu.
func (as *AutonomousScheduler) extendCooldownLocked(until time.Time, planCause bool) time.Time {
	st := as.state
	if st.PlanPauseUntil == "" && st.FirmCooldownUntil == "" {
		// A cooldown an older binary recorded names no cause, so no key lifts it.
		st.FirmCooldownUntil = st.QuotaCooldownUntil
	}
	own := &st.FirmCooldownUntil
	if planCause {
		own = &st.PlanPauseUntil
	}
	*own = laterDeadline(*own, until).UTC().Format(time.RFC3339)
	effective := laterDeadline(st.QuotaCooldownUntil, until)
	st.QuotaCooldownUntil = effective.UTC().Format(time.RFC3339)
	return effective
}

func laterDeadline(existing string, until time.Time) time.Time {
	if t, err := time.Parse(time.RFC3339, existing); err == nil && t.After(until) {
		return t
	}
	return until
}

// clearCooldownLocked drops the cooldown with every field that describes it.
// Caller must hold as.mu.
func (as *AutonomousScheduler) clearCooldownLocked() {
	as.state.QuotaCooldownUntil = ""
	as.state.QuotaCooldownReason = ""
	as.state.PlanPauseUntil = ""
	as.state.FirmCooldownUntil = ""
	as.state.QuotaCooldownCoveredRepos = nil
}

// runsLocally reports whether dispatched runs execute on this machine, where the
// stored key can fund them.
func (as *AutonomousScheduler) runsLocally() bool {
	if as.dispatcher == nil {
		return true
	}
	_, local := as.dispatcher.(*LocalDispatcher)
	return local
}

// planPauseLiftableLocked reports whether a plan rejection is the only thing
// that holds the active cooldown. A field that does not parse is not proof of
// that. It is never so for runs another host executes, such as the cloud's: they
// do not pass this machine's key gate. Caller must hold as.mu.
func (as *AutonomousScheduler) planPauseLiftableLocked() bool {
	if !as.runsLocally() {
		return false
	}
	now := time.Now()
	plan, err := time.Parse(time.RFC3339, as.state.PlanPauseUntil)
	if err != nil || !now.Before(plan) {
		return false
	}
	if as.state.FirmCooldownUntil == "" {
		return true
	}
	firm, err := time.Parse(time.RFC3339, as.state.FirmCooldownUntil)
	return err == nil && !now.Before(firm)
}

// rejectionQuotaCooldown is the LastRejectionReasons key, always 1, of a cycle
// that dispatched nothing because of the cooldown. The extension reads it.
const rejectionQuotaCooldown = "quota-cooldown"

// graphIncompleteThreshold is the fraction of dropped board items above which
// the scheduler logs a WARNING that its scheduling decisions may be incorrect.
const graphIncompleteThreshold = 0.10

// AutonomousScheduler coordinates cross-repo pipeline execution.
// It sits above the existing Scheduler — uses the depgraph to determine
// what to run and the existing pipeline infrastructure to run it.
type AutonomousScheduler struct {
	// sleepAssertion keeps a macOS host awake while runLoop runs (#3136).
	// Built lazily by sleepAssertionLocked so a scheduler constructed as a
	// struct literal in a test still has one.
	sleepAssertion     *SleepAssertion
	sleepAssertionOnce sync.Once

	scheduler *Scheduler
	// persistedProviderKeyOverride replaces the persisted-snapshot read of the stored
	// provider key a completing run used (#3925). Tests only.
	persistedProviderKeyOverride func(repo string, issue int) completionProviderKey
	// providerKeyGateOverride replaces the scheduler's provider-key gate.
	// Tests only.
	providerKeyGateOverride *providerKeyGate
	// trustGateOverride replaces the scheduler's eligibility gate for the
	// autonomous loop's own decisions. Tests only; nil in production, where
	// the loop asks the scheduler's gate (#2130).
	trustGateOverride *trust.Gate
	ghClient          *gh.Client
	// allRepos is the full, pristine repo list from construction. Used as the
	// source for FilterRepos so repeated filter calls can widen/narrow the
	// active set idempotently (rather than monotonically shrinking).
	allRepos []depgraph.RepoConfig
	repos    []depgraph.RepoConfig

	// keyHeldThisCycle says, for each repository this cycle asked about,
	// whether it waits on a funding decision (#4245). Only the cycle goroutine
	// touches it.
	keyHeldThisCycle map[string]bool

	// enabledRepos is the resolved allowlist passed to FilterRepos (fully-
	// qualified "owner/repo" strings). Set as a side-effect of FilterRepos so
	// that Run() can pass it to ValidateAutonomousConfig without requiring a
	// dependency on *config.Config in the orchestrator package. Nil when no
	// allowlist was applied (scan-all mode). Issue #3640.
	enabledRepos []string
	repoAliases  map[string]string
	// selfRepoSlug is the "owner/repo" of the repository that built the
	// RUNNING binary (#292), memoized at construction via
	// ResolveSelfRepoSlug. "" means identity unknown — the self-repo
	// dispatch guard disables itself rather than refusing blindly.
	selfRepoSlug string
	config       AutonomousConfig
	state        *AutonomousState
	safetyRails  *SafetyRails

	// cascadeTracker fires when N pipeline failures land inside the
	// configured sliding window (#3605 bullet C). When tripped, Pause is
	// invoked with triggeredBy=safety:cascading-failures and is NOT in
	// any auto-resume self-clear path — clearing requires explicit user
	// Resume(). The tracker is shared across repos in the workspace so a
	// fault that fans out across repos (e.g. GitHub rate-limit storm)
	// is detected as a single cascade rather than three independent
	// per-repo failures.
	cascadeTracker *CascadeTracker

	workspaceRoot string

	// hostSleptVerdict answers whether the scheduler recorded the structured
	// host-sleep verdict (RuntimeState.StageHostSlept) for the issue's failed
	// stage (#3255). nil → persistedHostSleptVerdict. NotifyComplete consults
	// it so `[host-slept]` text alone can never book host_slept.
	hostSleptVerdict func(repo string, issue int) bool

	// attention is the single authoritative writer for the Action Center
	// DecisionRequest store (ADR 015). Producers (work exhaustion, owner-action
	// handoff, cascade pause, blockedBy deferral, watchdog) raise through this
	// store; nil-safe via raiseAttention. Constructed at NewAutonomousScheduler
	// rooted at workspaceRoot.
	attention *attention.Store
	// lastAttentionPrune is when sweepAttentionExpired last ran PruneTerminal
	// (#3842). unvalidatedSince is when each closed, unvalidated dependency was
	// first seen as the only hold of a Ready issue, keyed "owner/repo#N"
	// (#4517). attentionNow is the clock of both (nil = time.Now, tests
	// override). All three are touched only from the scheduler's cycle
	// goroutine.
	lastAttentionPrune time.Time
	unvalidatedSince   map[string]time.Time
	attentionNow       func() time.Time

	// survivalWindowDays is the post-merge survival observation window (#4151),
	// resolved from pipeline.survival.window_days at construction. 0 → the sweep
	// applies survival.DefaultWindowDays.
	survivalWindowDays int

	// inReviewRecoveryAttempts bounds how many times reconcileStuckInReviewPRs
	// re-runs pr-merge for a stuck-in-review issue (keyed "repo#number") before
	// leaving it for human triage. Guarded by mu.
	inReviewRecoveryAttempts map[string]int

	// blockedReadyPRIssues is the set (keyed "repo#number") of dispatchable
	// issues whose OPEN PR is BLOCKED — a failing required check or branch-
	// protection block that no pipeline retry can clear (only a human can). It
	// is refreshed on FRESH graph builds by refreshBlockedReadyPRs (one
	// gh-pr-list per repo, quota-safe) and read by prioritize() to skip
	// re-dispatching such issues. Without this guard a failed pr-merge reverts
	// the issue to Ready and the ENTIRE pipeline re-runs against a PR that still
	// can't merge — the wasteful churn seen in the dogfood unmergeable-PR retry loop.
	// Non-destructive: it never moves board status, so once the PR unblocks,
	// merges, or closes, the issue is eligible again on the next fresh scan.
	// Guarded by mu.
	blockedReadyPRIssues map[string]bool

	// inReviewPRBacked is the set (keyed "repo#number") of "In review" nodes
	// with a confirmed OPEN PR, refreshed on FRESH graph builds alongside
	// blockedReadyPRIssues. evaluateDeps requires membership here before
	// treating a dep's "In review" board status as satisfying a blockedBy
	// edge — the status string alone is not evidence a PR actually exists
	// (see #281: the architecture-approval gate parked a zero-implementation
	// issue at "In review" with no PR behind it). Fail-closed: a repo whose
	// PR query fails contributes nothing, so its "In review" deps read as
	// unsatisfied rather than silently satisfied. Guarded by mu.
	inReviewPRBacked map[string]bool

	// readyOpenPRs maps "repo#number" of dispatchable issues whose OPEN PR is
	// not blocked to that PR's number, refreshed on FRESH graph builds by
	// refreshBlockedReadyPRs and copied onto CandidateItem.OpenPRNumber by
	// prioritize() (#2541). Replaced wholesale, never mutated. Guarded by mu.
	readyOpenPRs map[string]int

	// prQueryOKRepos is the set of repos whose open-PR listing SUCCEEDED on
	// the last fresh graph build. Absence from inReviewPRBacked is otherwise
	// ambiguous — it means either "queried, no PR exists" or "the query
	// failed, so nobody looked" — and #265 showed that collapsing those two
	// into one answer is how a diagnostic ends up confidently wrong. Callers
	// that REPORT (rather than gate) must consult this first and say
	// "unverified" when the repo is absent. Gating callers keep failing
	// closed and do not need it. Guarded by mu.
	prQueryOKRepos map[string]bool

	// mu guards scheduler state. LOCK ORDER (#2528): attention store lock →
	// mu. An attention verb running under Store.Resolve may take mu, so code
	// holding mu must never touch the attention store, even indirectly — route
	// that I/O through dispatchAttention.
	mu      sync.Mutex
	running bool
	// runningChangedCh is closed — and replaced with a fresh channel — every
	// time `running` is written, so a caller can WAIT on the transition
	// instead of guessing how long it takes (#494). Lazily created under mu:
	// most tests in this package build the scheduler as a bare struct
	// literal, so the zero value must be usable.
	runningChangedCh chan struct{}
	// runningSeq counts those writes. A waiter that was descheduled long
	// enough to miss a whole transition (started and exited again, say) sees
	// the sequence move and reports the state as it actually is, rather than
	// waiting out its deadline on a transition that already happened.
	runningSeq uint64
	// loopDone is closed when the loop goroutine Start spawned returns
	// (#2891). Replaced per Start under mu; nil until the first Start.
	loopDone chan struct{}
	stopCh   chan struct{} // signals dispatch loop only — one reader

	// Background-goroutine lifecycle (#428). Every detached spawn in this file
	// goes through goTracked so in-flight work can be cancelled and joined.
	//
	// The three fields are one GENERATION, created and retired together by
	// ensureBackgroundLocked / drainBackground: bgWG counts the generation's
	// goroutines, bgCtx is the parent context each detached op derives its
	// deadline from, and bgCancel cancels it. Cancellation reaches in-flight
	// GitHub work through the ctx-aware GraphQL client
	// (http.NewRequestWithContext) for the five board movers, and through
	// exec.CommandContext for the one `gh` subprocess on the path — the
	// sidelineHalt PR-state probe. Stop does NOT cancel (see Stop's doc); the
	// one production path that does is Shutdown, at process teardown (#489).
	//
	// A generation is retired by nilling all three under bgMu; the next use
	// lazily creates the successor. That is what makes the WaitGroup safe to
	// wait on: an Add can never target a WaitGroup someone is already Waiting
	// on, so the sync.WaitGroup reuse rule (a positive-delta Add from a zero
	// counter must happen before Wait) cannot be violated. Lazily initialized
	// under bgMu — most tests in this package construct the scheduler as a bare
	// struct literal, so the zero value must be usable. bgMu is never held
	// while taking mu, and never held across a Wait.
	bgMu     sync.Mutex
	bgWG     *sync.WaitGroup
	bgCtx    context.Context
	bgCancel context.CancelFunc

	// bgInFlight counts tracked goroutines that have been spawned and not yet
	// returned, ACROSS generations — a retired generation's goroutines are
	// still in flight until they return, and a shutdown that ignored them
	// would under-report the tail it is about to abandon. Atomic rather than
	// bgMu-guarded because Shutdown reads it while a WaitGroup Wait is
	// outstanding and Status reads it under mu; bgMu is never held across
	// either.
	//
	// It is the SHUTDOWN's number, not the operator's: it counts everything
	// goTracked spawns, which includes the refinement loop, a queued pipeline
	// run and the status-change emit. Shutdown has to join all of those, and
	// none of them is a board mutation — see bgBoardOps.
	bgInFlight atomic.Int64

	// bgBoardOps counts the subset of bgInFlight that is detached board
	// recovery: the goTrackedBoardOp population (revert-to-Ready,
	// move-to-Done, promote-unblocked, sideline-halt). This is the number
	// reported to operators as AutonomousState.BoardRecoveryInFlight (#489),
	// because `autonomous.stop` is a pause that leaves exactly this work
	// running and the count is the only surface that says so.
	//
	// Kept separate from bgInFlight rather than derived from it: with the
	// default RefinementEnabled the refinement loop is tracked for the whole
	// life of a run, so the total is permanently ≥1 while zero board writes
	// are pending, and a UI line reading "board recovery in flight: 1" off the
	// total would be false in the ordinary running case.
	bgBoardOps atomic.Int64

	// stopRefinementCh signals the refinement goroutine to exit. Kept separate
	// from stopCh so each channel has exactly one reader, eliminating the race
	// where the refinement goroutine drains the shared buffer before the main
	// dispatch loop can observe it. (#3029)
	stopRefinementCh chan struct{}

	// stopRequested is set to true as soon as Stop() is called, before the
	// main loop has had a chance to drain stopCh. The in-flight runCycle
	// reads this flag before every enqueueItem so that a Stop pressed mid-
	// cycle cannot leak additional autonomous.dispatch events to the
	// TypeScript side. Cleared by Run() at startup.
	stopRequested bool

	// rescanCh receives a signal when a pipeline completes, triggering
	// an immediate re-scan instead of waiting for the next tick.
	rescanCh chan struct{}

	// onCycleComplete is an optional callback fired after each scan cycle
	// completes. Used for testing to synchronize on cycle completion.
	onCycleComplete func()

	// dispatcher is the execution substrate for pipeline items. When set via
	// SetDispatcher, all dispatch calls go through this interface instead of
	// the legacy onDispatch/fallback callbacks. Takes precedence over onDispatch.
	dispatcher Dispatcher

	// onDispatch is called when the autonomous scheduler wants to dispatch an
	// issue to the pipeline. When set, the scheduler delegates to this callback
	// (e.g. IPC emit to TypeScript extension) instead of using the Go queue.
	onDispatch func(owner, repo string, issueNumber int, title string, openPRNumber int)

	// onRunNotInFlight is told about an issue whose run this scheduler has
	// judged dead: not in-flight in the compose reconcile's snapshot scan, or
	// closed on the forge (#3567). The IPC server retires the run's registry
	// entry, re-checking liveness itself, and answers settled once nothing for
	// the issue is still counted. Guarded by mu; always fired outside it.
	onRunNotInFlight RunNotInFlightFunc
	// onLiveRunIssues lists the issues the IPC run registry still counts. The
	// closed trigger is driven from it, a small set, rather than from
	// Completed/Failed, which grow for the whole session. Guarded by mu;
	// always called outside it.
	onLiveRunIssues LiveRunIssuesFunc
	// recoveryRetry holds the Running items orphan recovery kept because a
	// live pipeline still owns them, or held because the run registry could
	// not be read (#3555). Each scan cycle re-runs recovery on those still in
	// Running. Keyed by repo#issue. Guarded by mu.
	recoveryRetry map[string]bool
	// closedRetirePending maps repo#issue to when the closure of a live
	// registry issue was first seen. It is re-asked each reconcile until the
	// hook answers settled or closedRetireHorizon passes, then moved to
	// closedRetireSettled. Guarded by mu.
	closedRetirePending map[string]closedRetireRef
	// closedRetireSettled holds closures never to report again. A key is
	// pruned once the registry stops listing the issue as live. Guarded by mu.
	closedRetireSettled map[string]bool

	// dispatchThrottle is the platform's workspace throttle (#2352). It caps
	// the global ceiling only when the scheduler dispatches without the
	// extension: work fed to the extension is capped where the extension
	// opens slots (#2337), never a second time here. Nil caps nothing.
	dispatchThrottle *DispatchThrottle

	// slotPool is the workspace slot pool this scheduler shares with the
	// daemon's headless trigger runs (#3708). Its held slots count against
	// the global ceiling and each repo's cap. Nil shares nothing.
	slotPool *WorkspaceSlotPool

	// onStatusChange is fired whenever state.Status transitions. Used by the
	// IPC server to push an `autonomous.statusChanged` event to the VSCode
	// extension so the status bar badge stays in sync without polling.
	// (Issue #3251.)
	onStatusChange func(snapshot AutonomousStatusChange)

	// perIssueFailureCount tracks how many times each issue has failed since the
	// last Resume(). Used to compute per-issue exponential backoff.
	// Key: "repo#number" (e.g. "acme/mobile#152")
	perIssueFailureCount map[string]int

	// retryBackoff holds the earliest time each failed issue may be retried, and
	// why it is waiting. Key: "repo#number". Cleared on Resume() so explicit user
	// action bypasses the backoff. Not persisted — resets to zero on server
	// restart — but projected into AutonomousState.PendingRetries on every
	// persist so the UI can render the wait (#195).
	//
	// Write ONLY through scheduleRetryLocked: a deadline with no reason attached
	// is what made a retrying run indistinguishable from an idle one.
	retryBackoff map[string]retryPlan

	// blockedFindingLogged de-duplicates the blocked-finding skip log (#2914):
	// key "repo#number" -> the finding identity last logged. Guarded by mu.
	blockedFindingLogged map[string]string

	// lastCycleSignature is the dependency-cycle set last recorded for doctor
	// (#3081); cyclesRecorded says a record was written. Guarded by mu.
	lastCycleSignature string
	cyclesRecorded     bool

	// conflictRestartCount tracks how many times each issue hit the legacy
	// fresh-branch conflict-restart path. As of #4072 the primary conflict path
	// is the BRANCH-PRESERVING conflict-recovery loop: pr-merge captures the
	// conflict context and rewinds (within the same pipeline run) to feature-dev
	// to resolve it on the SAME branch, bounded by
	// pipeline.recovery.conflict_recovery.max_dev_redispatch — that loop never
	// deletes the branch and never round-trips through this counter. This
	// counter remains only as the circuit-breaker exemption for any residual
	// fresh-branch restart signal (conflict-restart-{N}.json); the modern skill
	// no longer emits that signal, so it is effectively dormant. These restarts
	// do NOT count toward the circuit breaker — they are infrastructure
	// failures, not code-quality failures. After MaxConflictRestarts attempts
	// the issue falls through to regular failure handling.
	// Key: "repo#number". Cleared on Resume().
	conflictRestartCount map[string]int

	// recentClosures records the time each issue was added to state.Completed
	// during the current session. Used as a guard in reconcileStateAgainstGraph
	// to prevent re-admitting issues that were just closed — GitHub's
	// read-after-write is not instantaneous and may return stale OPEN state
	// within the first ~60 seconds after a closure (Issue #3661).
	// Key: "repo#number". Not persisted — intentionally resets on restart
	// (the guard window is short and the race window vanishes after a cold start).
	recentClosures map[string]time.Time

	// expiredPendingWarned records which pending queue items have already been
	// warned about as expired reservations (#2717), keyed by
	// "repo#number@addedAt", so the warning fires once per item, not once per
	// cycle. Guarded by mu; not persisted.
	expiredPendingWarned map[string]bool

	// architectureReleaseInFlight marks the issues ("repo#number") whose
	// architecture-hold release board move is running (#2717), so a reconcile
	// that fires while the move is in flight does not start a second one.
	// Guarded by mu; not persisted — a restart re-derives it from the
	// ReleasePending entries the next reconcile reads.
	architectureReleaseInFlight map[string]bool

	// releaseMoveStatus overrides the architecture release's board write in
	// tests; nil writes through projectService.
	releaseMoveStatus func(ctx context.Context, owner, repoName string, project int, ownerType gh.OwnerType, issue int, status string) error
	// stuckInReviewMoveStatus overrides reconcileStuckInReviewPRs' In review
	// → Ready board write in tests (#3979); nil uses the project service.
	stuckInReviewMoveStatus func(ctx context.Context, owner, repoName string, project int, ownerType gh.OwnerType, issue int, status string) error
	// parkedMoveStatus overrides moveParkedToBacklog's board write in tests
	// (#3698); nil uses the project service.
	parkedMoveStatus func(ctx context.Context, owner, repoName string, project int, ownerType gh.OwnerType, issue int, status string) error
	// inReviewMoveStatus overrides moveIssueToInReview's board write in tests
	// (#3345); nil uses the project service.
	inReviewMoveStatus func(ctx context.Context, owner, repoName string, project int, ownerType gh.OwnerType, issue int) error

	// refinementSem limits concurrent refinements (buffered channel as semaphore).
	refinementSem chan struct{}

	// refinementScanOffset is the round-robin start offset for
	// runRefinementCycle's scan of as.repos (#502). Incremented once per
	// cycle and read under as.mu, same as the other refinement bookkeeping
	// fields in this block; zero value is a valid starting offset so no
	// constructor initialization is needed.
	refinementScanOffset uint64

	// refinementCooldown maps "repo#number" → earliest-next-refine time.
	// Prevents re-processing if pipeline:refined is manually removed quickly.
	refinementCooldown map[string]time.Time

	// refinementFailures tracks consecutive refinement failures per issue.
	// Key: "repo#number". NOT shared with dispatch circuit breaker.
	//
	// Read by refinementExhausted at candidate selection (#993). Before that it
	// was write-only: incremented on failure, deleted on success, never
	// compared against anything.
	refinementFailures map[string]int

	// markRefinedFn adds the pipeline:refined label. A field, not a direct
	// call, for the same reason buildGraphFn is one: refineIssue otherwise
	// constructs its own IssueService from a live client, and the failure that
	// matters here — the repo has no pipeline:refined label — is then only
	// reachable against real GitHub. Tests override it to prove the failure is
	// recorded as a failure. Defaulted in NewAutonomousScheduler.
	markRefinedFn func(ctx context.Context, owner, repo string, number int) error

	// refinementLabelCheck caches the per-repo label preflight verdict.
	//
	// GetRepoLabels memoises per owner/repo, but only for the lifetime of ONE
	// IssueService — and runRefinementCycle constructs a fresh one inside the
	// per-repo loop on every cycle, so that cache never survives a tick. Without
	// this the preflight is one extra REST call per active repo every 60s,
	// forever, in a loop whose surrounding code breaks early specifically to
	// avoid per-cycle API spend (#488, and the request ledger in #843).
	//
	// Labels are close to static, so a short TTL is safe: a label deleted inside
	// the window is caught by the next check, and the MarkRefined failure path
	// records it correctly in the meantime.
	refinementLabelCheck map[string]refinementLabelVerdict

	// refinementWarned dedupes the log lines that would otherwise repeat every
	// refinement cycle for a condition that does not change between cycles — a
	// repo missing a required label, an issue that has exhausted its retries.
	// The Action Center card is already idempotent; this keeps the daemon log
	// readable. Key namespace is the caller's ("labels:<repo>", "gaveup:<key>").
	refinementWarned map[string]bool

	// refinementRunner executes one refinement and returns when it has
	// FINISHED — the seam IPC mode is wired through (#1529) and the seam a
	// test injects. When nil, refinement is spawned directly via
	// execution.Manager (CLI mode, refineViaCLI).
	//
	// It is deliberately synchronous. Its fire-and-forget predecessor handed
	// the issue to the extension and returned, so refineIssue's deferred
	// semaphore release fired at HANDOFF: refinement_max_concurrent bounded
	// handoffs rather than refinements, and nothing could tell a failed
	// refinement from a successful one (#503). A runner that returns an error
	// when the refinement failed makes the slot, the failure counter, the
	// cooldown and the pipeline:refined write all agree on one outcome.
	refinementRunner RefinementRunner

	// refinementUnavailableOnce ensures the "refinement not wired" log is
	// emitted at most once per scheduler lifetime, instead of once per cycle.
	refinementUnavailableOnce sync.Once

	// graphCache is the most recently built dependency graph. Protected by mu.
	// Nil when the cache is cold (first run or after invalidation).
	graphCache   *depgraph.Graph
	graphCacheAt time.Time

	// alertedStuckEpics records when each stalled epic ("repo#number") was last
	// alerted, so the watchdog re-alerts at most once per StuckEpicReAlertAfter
	// cooldown instead of every idle cycle (#4073). Guarded by mu.
	alertedStuckEpics map[string]time.Time

	// stuckEpicHistoryFn overrides the per-issue history reader used by the
	// stuck-epic watchdog (active-recovery check + blocker reason). Nil in
	// production (reads the workspace history JSONL); set in tests.
	stuckEpicHistoryFn func(repo string, number int) (*state.V2RunRecord, bool)

	// buildGraphFn is the function used to build the dependency graph.
	// Defaults to depgraph.BuildGraphWithBoards over boardProvider;
	// overridable in tests without a real GitHub client.
	buildGraphFn func(ctx context.Context) (*depgraph.Graph, error)

	// boardProvider is where graph builds read boards from: through
	// boardCache, so a build inside the TTL of the previous cycle — or, in the
	// daemon, of a sweep — issues no board read at all (#845, #847).
	boardProvider depgraph.BoardProvider

	// boardCache is the same shared snapshot cache, held so the scheduler's
	// own board WRITES (every MoveStatus below) invalidate it. Reading through
	// a cache while writing around it would let the daemon serve its pre-move
	// open snapshot — to board.listOpen, board.counts and the sweeps — for up
	// to a TTL after the scheduler moved an issue. NewAutonomousScheduler
	// sets a private cache; the daemon replaces it with its shared one.
	boardCache *boardcache.Cache

	// resolveDepStatesFn batch-resolves the true GitHub state (a forge.DepState)
	// of dependency keys ("owner/repo#number") that have NO node in the graph
	// — the graph only builds nodes from project-board items (depgraph/
	// builder.go), so a blockedBy/depends-on edge can point at an issue
	// (commonly an epic) that was never added to any board (#306). Defaults to
	// wrapping ResolveIssueStatesByKey against a real IssueService;
	// overridable in tests without a real GitHub client. A nil func, or a nil
	// return, means resolution is unavailable — callers must fail closed,
	// never assume the dep is satisfied.
	resolveDepStatesFn func(ctx context.Context, keys []string) map[string]string
	// resolveValidationFn resolves the post-merge validation standing of
	// closed dependencies (#2574, ResolveValidationByKey): known maps a key to
	// the labels its on-board node carries, unknown lists off-board keys. Nil
	// leaves every such dependency unresolved, so it fails closed. Tests
	// override it.
	resolveValidationFn func(ctx context.Context, known map[string][]string, unknown []string) map[string]ValidationState
	// validatedDeps caches dependency keys seen carrying the validation marker
	// (guarded by mu). A marker is never retracted, so a validated dep is not
	// re-read on later passes; every other standing is re-resolved each pass.
	validatedDeps map[string]bool

	// refinementEmptyCache tracks when each repo last returned zero refinement
	// candidates. Repos that return empty results are skipped for
	// refinementEmptyCacheTTL to avoid burning GitHub API quota every 60s on
	// repos that have nothing to refine. Protected by mu.
	// Key: "owner/repo". Cleared when candidates are found for that repo.
	refinementEmptyCache map[string]time.Time

	// reconcileBoardFn runs the board-wide post-merge backstop
	// (github.EpicService.ReconcileBoard) for one board. Defaults to wrapping a
	// real EpicService; overridable in tests without a real GitHub client.
	// Nil means no reconciler is available and reconcileEpicRollup no-ops.
	// See autonomous_epic_rollup_reconcile.go (#656).
	reconcileBoardFn func(ctx context.Context, owner string, projectNumber int, ownerType gh.OwnerType) (*gh.ReconcileResult, error)

	// prStateFn reads a PR's state ("OPEN", "MERGED", "CLOSED") for the
	// PR-recheck sweep; postMergeFn runs the post-merge path for a PR it found
	// MERGED. Nil uses the forge client and Scheduler.runPostMerge. Test seams
	// (#2607); see autonomous_pr_recheck.go.
	prStateFn   func(ctx context.Context, owner, repo string, number int) (string, error)
	postMergeFn func(ctx context.Context, item types.BoardItem, prNumber int) hooks.PostMergeResult
	// prRecheckInFlight is set while a detached PR-recheck sweep runs, so a
	// scan never starts a second one on top of it.
	prRecheckInFlight atomic.Bool

	// lastEpicRollupSweepAt is when reconcileEpicRollup last swept, used to
	// pace it to epicRollupReconcileInterval instead of the cycle cadence.
	// Zero means "never" — the first cycle sweeps. Protected by mu.
	lastEpicRollupSweepAt time.Time

	// baselineEvaluatorFn builds the CI-history evaluator for one repo, plus
	// the branch its baseline is measured on and whether the gate is enabled
	// there. Nil means no evaluator is available and sweepBaselineDeferrals
	// no-ops; overridable in tests without a real GitHub client.
	// See autonomous_baseline_sweep.go (#885).
	baselineEvaluatorFn func(owner, repo string) (eval BaselinePromoteEvaluator, branch string, enabled bool, err error)

	// baselineGreenThreshold is how many consecutive green runs the sweep
	// requires before promoting, mirroring the CLI verb's
	// pipeline.baseline_ci_gate.green_threshold.
	baselineGreenThreshold int

	// lastBaselineSweepAt is when sweepBaselineDeferrals last swept, used to
	// pace it to baselineDeferralSweepInterval instead of the cycle cadence.
	// Zero means "never" — the first cycle sweeps. Protected by mu.
	lastBaselineSweepAt time.Time

	// lastSurvivalSweepAt is when sweepSurvivalRecords last swept, used to pace
	// it to survivalSweepInterval instead of riding graphWasFresh (#992).
	// Zero means "never" — the first cycle sweeps. Protected by mu.
	lastSurvivalSweepAt time.Time
}

// MaxConflictRestarts bounds the LEGACY fresh-branch conflict-restart path
// (residual conflict-restart-{N}.json signal) before treating the issue as a
// true failure. The modern conflict path (#4072) is the branch-preserving
// conflict-recovery loop, whose own bound is
// pipeline.recovery.conflict_recovery.max_dev_redispatch (default 2) — it
// resolves the conflict in-place via a feature-dev rewind and never reaches
// this counter. This constant only matters if a residual fresh-branch signal is
// somehow present, which the current pr-merge skill no longer emits.
const MaxConflictRestarts = 3

// NewAutonomousScheduler creates a new autonomous scheduler that wraps the
// existing Scheduler and uses the depgraph for cross-repo coordination.
//
// repoAliases is the workspace's alias map (depgraph.WorkspaceRepoAliases),
// through which every graph build resolves the short repository names in
// body-declared dependencies. Build it from the whole workspace, not only
// repos: FilterRepos narrows what is scanned, never what a body may name.
func NewAutonomousScheduler(
	scheduler *Scheduler,
	ghClient *gh.Client,
	repos []depgraph.RepoConfig,
	repoAliases map[string]string,
	cfg AutonomousConfig,
	workspaceRoot string,
) *AutonomousScheduler {
	// Build safety config from the autonomous config.
	safetyCfg := DefaultSafetyConfig()
	if cfg.BudgetCeiling > 0 {
		safetyCfg.BudgetCeiling = cfg.BudgetCeiling
	}
	if cfg.SafetyRails != nil {
		if cfg.SafetyRails.BudgetCeiling > 0 {
			safetyCfg.BudgetCeiling = cfg.SafetyRails.BudgetCeiling
		}
		if cfg.SafetyRails.CircuitBreakerMax > 0 {
			safetyCfg.CircuitBreakerMax = cfg.SafetyRails.CircuitBreakerMax
		}
		if cfg.SafetyRails.RateLimitPerHour > 0 {
			safetyCfg.RateLimitPerHour = cfg.SafetyRails.RateLimitPerHour
		}
		if cfg.SafetyRails.HealthGateMin > 0 {
			safetyCfg.HealthGateMin = cfg.SafetyRails.HealthGateMin
		}
		// Unguarded on purpose, unlike its int siblings above. A bool has no
		// "0 = unset" sentinel, so there is nothing to guard ON — which is
		// exactly how an omitted YAML key used to read as an explicit false.
		// The fix lives one layer up: config.ResolveEpicCheckpoint applies the
		// default at both cmd/nightgauge bridges, so orchestrator.SafetyConfig
		// arrives already settled and this is a straight copy of a resolved
		// value. Do not "fix" this line by adding a guard here — that would put
		// the default in a third place (#991).
		safetyCfg.EpicCheckpoint = cfg.SafetyRails.EpicCheckpoint
	}

	// Clamp refinement concurrency to [1, 3].
	refinementSlots := cfg.RefinementMaxConcurrent
	if refinementSlots <= 0 {
		refinementSlots = 1
	}
	if refinementSlots > 3 {
		refinementSlots = 3
	}

	// Clone repos into allRepos so FilterRepos can restart from the pristine
	// list. Without this, repeated FilterRepos calls monotonically shrink the
	// active set and user-toggled repos cannot be re-added without a restart.
	pristine := make([]depgraph.RepoConfig, len(repos))
	copy(pristine, repos)

	as := &AutonomousScheduler{
		scheduler:    scheduler,
		ghClient:     ghClient,
		allRepos:     pristine,
		repos:        repos,
		repoAliases:  repoAliases,
		selfRepoSlug: ResolveSelfRepoSlug(),
		config:       cfg,
		safetyRails:  NewSafetyRails(safetyCfg),
		// #3605 bullet C: cascading-failure circuit breaker. Defaults are
		// 3 failures inside a 30-minute sliding window; env-var overrides
		// (NIGHTGAUGE_CASCADE_FAILURE_THRESHOLD / _WINDOW) take effect
		// without a rebuild. See docs/CASCADE_CIRCUIT_BREAKER.md.
		cascadeTracker: NewCascadeTracker(CascadeTrackerConfig{}),
		workspaceRoot:  workspaceRoot,
		state: &AutonomousState{
			Status:        "stopped",
			TokensCeiling: safetyCfg.BudgetCeiling,
		},
		// stopCh and stopRefinementCh are both buffered (cap=1) so Stop()'s
		// non-blocking sends always succeed even when either loop is mid-cycle.
		// Each channel has exactly one reader (dispatch loop vs. refinement loop)
		// so neither goroutine can drain the other's signal. (#3029)
		stopCh:               make(chan struct{}, 1),
		stopRefinementCh:     make(chan struct{}, 1),
		rescanCh:             make(chan struct{}, 1), // buffered so sends never block
		perIssueFailureCount: make(map[string]int),
		retryBackoff:         make(map[string]retryPlan),
		conflictRestartCount: make(map[string]int),
		refinementSem:        make(chan struct{}, refinementSlots),
		refinementCooldown:   make(map[string]time.Time),
		refinementFailures:   make(map[string]int),
		refinementWarned:     make(map[string]bool),
		refinementLabelCheck: make(map[string]refinementLabelVerdict),
		refinementEmptyCache: make(map[string]time.Time),
	}

	// Wire the epic checkpoint through to the plain Scheduler, which owns the
	// one call site where an epic actually auto-closes. Registered here rather
	// than in Run() so it is live for the scheduler's whole lifetime (#991).
	// SetEpicCheckpointFn is nil-receiver safe.
	scheduler.SetEpicCheckpointFn(func(epicRepo string, epicNumber int) {
		if as.safetyRails != nil {
			as.safetyRails.RecordEpicComplete(epicRepo, epicNumber)
		}
	})

	// Wire the default label marker. Tests override this field to drive the
	// missing-label failure path without a live client (#993).
	as.markRefinedFn = func(ctx context.Context, owner, repo string, number int) error {
		return gh.NewIssueService(as.ghClient).MarkRefined(ctx, owner, repo, number)
	}

	// Wire the default graph builder. Tests override this field to inject a fake
	// without requiring a real GitHub client. The provider is read at call
	// time so SetBoardCache after construction takes effect.
	//
	// Graph builds read boards through a board snapshot cache from
	// construction, so no caller can forget one (#1914): `run --auto` from the
	// CLI never called SetBoardCache and read every board uncached. The daemon
	// replaces this private cache with its shared one.
	as.SetBoardCache(boardcache.New(0))
	as.buildGraphFn = func(ctx context.Context) (*depgraph.Graph, error) {
		return depgraph.BuildGraphWithBoards(ctx, as.ghClient, as.boardProvider, as.repos, as.repoAliases)
	}

	// Wire the default off-board dependency resolver. Tests override this
	// field to inject a fake without requiring a real GitHub client (#306).
	as.resolveDepStatesFn = func(ctx context.Context, keys []string) map[string]string {
		return ResolveIssueStatesByKey(ctx, gh.NewIssueService(as.ghClient), keys)
	}
	// Wire the default post-merge validation resolver (#2574). The marker is
	// read only through the eligibility gate's trusted-comment filter; with
	// no gate the reader is nil and program dependencies fail closed.
	as.resolveValidationFn = func(ctx context.Context, known map[string][]string, unknown []string) map[string]ValidationState {
		var comments TrustedCommentReader
		if s := as.eligibility(); s != nil && s.trustGate != nil {
			comments = s.trustGate
		}
		issueSvc := gh.NewIssueService(as.ghClient)
		return ResolveValidationByKey(ctx, issueSvc, comments, issueSvc, known, unknown)
	}

	// Wire the board-wide post-merge backstop (#656). This is the SAME
	// EpicService.ReconcileBoard the `nightgauge project reconcile` CLI verb
	// runs — the sweep is not reimplemented here, only scheduled. Tests
	// override this field to drive the wiring without a real GitHub client.
	if ghClient != nil {
		epicSvc := gh.NewEpicService(ghClient)
		epicSvc.SetCheckoutResolver(scheduler.EpicCheckout)
		as.reconcileBoardFn = func(ctx context.Context, owner string, projectNumber int, ownerType gh.OwnerType) (*gh.ReconcileResult, error) {
			return epicSvc.ReconcileBoard(ctx, owner, projectNumber, ownerType)
		}
	}

	// Wire the baseline-deferral promote sweep (#885). Wired HERE rather than
	// by each caller on purpose: the daemon is constructed from two places
	// (the CLI and the IPC server on the extension's behalf), and a sweep
	// wired at one call site is a sweep the other silently does not have —
	// which is the same dual-path drift that produced this issue's sibling
	// defects. Tests override the field to drive the sweep without a client.
	//
	// The gate config is read per-repo from the workspace YAML through the
	// SAME loader the CLI verb uses, so `enabled` and `green_threshold` mean
	// one thing everywhere.
	if ghClient != nil && workspaceRoot != "" {
		ciSvc := gh.NewCIService(ghClient)
		as.baselineEvaluatorFn = func(owner, repo string) (BaselinePromoteEvaluator, string, bool, error) {
			cfg := baselineGate.LoadGateConfigFromYAML(
				filepath.Join(workspaceRoot, ".nightgauge", "config.yaml"))
			if !cfg.Enabled {
				return nil, "", false, nil
			}
			as.mu.Lock()
			as.baselineGreenThreshold = cfg.GreenThreshold
			as.mu.Unlock()
			// `main` matches the CLI verb's --branch default. The baseline a
			// deferral was measured against is the default branch's, and
			// nothing in the pause record names another.
			return baselineGate.NewEvaluator(cfg, ciSvc), "main", true, nil
		}
	}

	// Wire the Action Center DecisionRequest store (ADR 015). The store is the
	// single authoritative writer for the workspace's
	// STATE/attention/<workspace-key> (#3453); producers raise through it and resolutions execute registry verbs. The steer writer pins
	// operator steer text as next-stage context; the trace listener audits every
	// terminal transition of a run-scoped request into the ADR-013 decision
	// trace.
	if workspaceRoot != "" {
		as.attention = newAttentionStore(workspaceRoot)
		as.attention.SetSteerWriter(func(req *attention.DecisionRequest, steerText string) error {
			// The steer must land where the RUN will read it (#1407). The
			// reader is runPipeline, which resolves its root per repo via
			// resolveRunRoot(item.Repo); writing to the daemon's launch root
			// put the note in a directory the run never opens, so on a
			// multi-repo workspace the operator's note was silently discarded
			// while the card resolved successfully.
			//
			// Same shape as auditAttentionTransition below, which has resolved
			// the per-repo root since it was written.
			return WriteOperatorSteer(as.steerRootFor(req.Context.Repo), req.Context.Issue, steerText, req.Context.Stage)
		})
		as.attention.Subscribe(as.auditAttentionTransition)
		// Share the one store with the inner Scheduler so run-scoped producers
		// (budget ceiling, branch-protection, auth failure) raise through the
		// same single writer.
		scheduler.SetAttention(as.attention)
	}

	// Load any persisted state from a previous run.
	as.loadState()

	return as
}

// ErrAlreadyRunning is returned by Run and Start when the loop is already up.
var ErrAlreadyRunning = errors.New("autonomous scheduler is already running")

// Run starts the autonomous scheduler loop. It blocks until the context is
// cancelled, Stop() is called, the budget is exhausted, or all items complete.
//
// Run claims `running` on the caller's goroutine, so `go Run(ctx)` leaves a
// window in which the loop has not claimed it yet and Stop() is a no-op
// (#2891). Callers that spawn the loop use Start, which closes that window.
func (as *AutonomousScheduler) Run(ctx context.Context) error {
	as.mu.Lock()
	err := as.claimRunLocked()
	as.mu.Unlock()
	if err != nil {
		return err
	}
	return as.runLoop(ctx)
}

// claimRunLocked marks the loop running and resets the start-of-run state.
// Caller holds as.mu.
func (as *AutonomousScheduler) claimRunLocked() error {
	if as.running {
		return ErrAlreadyRunning
	}
	as.setRunningLocked(true)
	as.stopRequested = false
	// #405 — starting the loop is not triage. A latched machine halt stays in
	// force: the loop comes up alive-but-halted, exactly as the halt left it,
	// and runCycle's `Status != "running"` early return keeps the fleet
	// dormant until a human Resume()s. Forcing "running" here and wiping the
	// provenance is what made the standing terminal-failure cards read
	// "nothing is wrong" one cycle later, and brought back the misleading
	// fleet-idle card #148 suppresses. Every other state starts clean: a
	// fresh Run is not a paused state.
	//
	// The latch also RESTORES the status it belongs to, so a Start after a
	// Stop or a SIGTERM ("stopped"/"cancelled" on disk) reports the halt
	// instead of an exit status the fleet is no longer in.
	if halt := as.state.MachineHalt; halt != nil {
		as.state.Status = halt.Status
		log.Printf("autonomous: starting into a latched machine halt (%s, status=%s) — no dispatch until an explicit Resume: %s",
			halt.Tag, halt.Status, as.state.PauseReason)
	} else {
		as.state.Status = "running"
		as.state.PauseReason = ""
		as.state.PauseTriggeredBy = ""
		as.state.PausedAt = ""
	}
	as.state.StartedAt = time.Now().UTC().Format(time.RFC3339)
	as.state.PID = os.Getpid()
	// A fresh, explicit Run starts clean — any prior restart-reconcile no
	// longer applies (Issue #274). Unconditional: the flag records that the
	// PROCESS died ungracefully, and a Run beginning is what retires it,
	// independent of whether the fleet is dispatching or halted.
	as.state.RestartedFromRunning = false
	as.fireStatusChangeLocked()
	return nil
}

// runLoop is the body of Run after the claim.
func (as *AutonomousScheduler) runLoop(ctx context.Context) error {
	// Catch panics so an unexpected crash is logged to autonomous-exits.jsonl
	// rather than silently killing the goroutine and leaving the UI stuck in
	// RUNNING state forever.
	defer func() {
		if r := recover(); r != nil {
			stack := string(debug.Stack())
			if len(stack) > 4096 {
				stack = stack[:4096]
			}
			panicMsg := fmt.Sprintf("%v", r)
			log.Printf("autonomous: PANIC: %s\n%s", panicMsg, stack)
			as.mu.Lock()
			as.state.Status = "crashed"
			as.setRunningLocked(false)
			as.mu.Unlock()
			as.writeCrashExitEvent(panicMsg, stack)
		}
	}()

	// Hold the host awake for as long as this loop runs (#3136). The deferred
	// Stop runs on every exit, a panic included; `-w` ends the child if the
	// daemon itself dies. The scheduler runs inside the daemon, so its pid is
	// the one caffeinate watches.
	sleepAssertion := as.sleepAssertionHandle()
	if err := sleepAssertion.Start(os.Getpid()); err != nil {
		log.Printf("autonomous: %v — the host may idle-sleep while the scheduler runs", err)
	}
	defer sleepAssertion.Stop()

	// #3864: stopCh is otherwise unread until the main select below, so a Stop
	// sent during startup waited for config validation, orphan recovery and a
	// full initial scan. Check for it at each startup checkpoint.
	if reason, stop := as.stopRequestedDuringStartup(false); stop {
		as.complete(reason)
		return nil
	}

	as.persistState()

	// Run config-coherence validation at startup and persist any warnings.
	// Non-fatal — a panic inside ValidateAutonomousConfig is recovered there.
	// Issue #3640.
	func() {
		warnings := ValidateAutonomousConfig(as.config, as.enabledRepos, nil, nil)
		as.mu.Lock()
		as.state.ConfigWarnings = warnings
		as.mu.Unlock()
		as.persistState()
		for _, w := range warnings {
			log.Printf("autonomous: CONFIG-WARN [%s]: %s", w.Kind, w.Message)
		}
	}()

	// #1848: the pr-merge fix hand-back ends an admission-stopped run as an
	// operator stop instead of booking an exhausted auto-fix.
	as.scheduler.SetAdmissionStopped(as.admissionStopped)

	// #3852: a stored provider key under on_exhausted: halt that can no
	// longer be used stops dispatch for each repository in its scope, until
	// the operator resumes them.
	as.scheduler.OnProviderKeyHalt(func(repo, reason string, issue int, stage string) {
		as.PauseRepo(repo, reason, haltTagProviderKey, issue, stage)
	})

	// Wire up the pipeline-complete callback so we can cascade unblocks.
	prevCallback := as.scheduler.onPipelineComplete
	as.scheduler.OnPipelineComplete(func(repo string, issue int, runtime *state.RuntimeState, success bool) {
		as.onRunPipelineComplete(repo, issue, runtime, success)
		// Chain to any previously registered callback.
		if prevCallback != nil {
			prevCallback(repo, issue, runtime, success)
		}
	})

	// #3023 phase 1: adaptive cadence. We use a *Timer* (single-shot,
	// resettable) instead of a Ticker so we can vary the interval between
	// fires based on observed activity. Base = ScanInterval; after
	// IdleCyclesBeforeBackoff consecutive idle cycles, the loop widens to
	// IdleScanInterval. Any candidate appearance, dispatch, or rescan
	// trigger snaps cadence back to base immediately.
	cadence := as.scanCadence()
	timer := time.NewTimer(cadence)
	defer timer.Stop()
	consecutiveIdleCycles := 0

	// Start refinement scan loop (parallel to dispatch loop). It loops rather
	// than running to completion, so it needs a lifecycle-cancel arm of its own
	// — otherwise waitBackground would block on it until the Run context ends.
	// It is not the only tracked body that outlives its trigger: enqueueItem's
	// RunQueue spawn and runRefinementCycle's per-candidate refineIssue spawns
	// carry the Run/cycle context too, and each merges the generation context in
	// at its own spawn site for the same reason.
	//
	// The arm is genCtx — the generation context goTracked counted this
	// goroutine under — not a pre-captured Done() channel: capturing before the
	// spawn is not atomic with the Add, so a drain landing between the two
	// handed the loop an already-closed channel (born-dead, refinement silently
	// off) while goTracked armed a fresh generation.
	if as.config.RefinementEnabled {
		as.goTracked(func(genCtx context.Context) {
			refinementTicker := time.NewTicker(as.config.RefinementInterval)
			defer refinementTicker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-genCtx.Done():
					return
				case <-as.stopRefinementCh:
					return
				case <-refinementTicker.C:
					as.runRefinementCycle(ctx)
				}
			}
		})
	}

	// Recover orphaned running items from a previous crashed session.
	// These are issues that were dispatched but whose onPipelineComplete callback
	// never fired because the session died. They are stuck "In progress" on the
	// board and blocking dispatch slots.
	if reason, stop := as.stopRequestedDuringStartup(as.config.RefinementEnabled); stop {
		as.complete(reason)
		return nil
	}
	as.recoverOrphanedRunning(ctx)

	// Initial scan
	if reason, stop := as.stopRequestedDuringStartup(as.config.RefinementEnabled); stop {
		as.complete(reason)
		return nil
	}
	as.runCycleWithCostTracking(ctx)
	consecutiveIdleCycles = as.updateIdleCounterAfterCycle(consecutiveIdleCycles)

	resetTimer := func(d time.Duration) {
		if !timer.Stop() {
			// Drain channel non-blockingly — Stop returns false either
			// because the timer already fired (channel has a value) or
			// has been stopped previously (channel empty).
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(d)
	}

	for {
		select {
		case <-ctx.Done():
			as.complete("cancelled")
			return ctx.Err()
		case <-as.stopCh:
			as.complete("stopped")
			return nil
		case <-as.rescanCh:
			// Immediate re-scan triggered by pipeline completion or by an
			// external caller via TriggerRescan() (#3023 phase 1).
			consecutiveIdleCycles = 0 // explicit signal — reset cadence
			as.runCycleWithCostTracking(ctx)
			consecutiveIdleCycles = as.updateIdleCounterAfterCycle(consecutiveIdleCycles)
			resetTimer(as.scanCadence())
		case <-timer.C:
			as.runCycleWithCostTracking(ctx)
			consecutiveIdleCycles = as.updateIdleCounterAfterCycle(consecutiveIdleCycles)
			next := as.scanCadence()
			if consecutiveIdleCycles >= as.idleCyclesBeforeBackoff() && as.config.IdleScanInterval > next {
				next = as.config.IdleScanInterval
			}
			resetTimer(next)
		}
	}
}

// graphQLCostEWMAAlpha is the smoothing factor for AvgCycleGraphQLCost.
// Kept low enough that a single noisy cycle (e.g. a fresh graph build
// overlapping a concurrent dispatch's GitHub calls) can't swing cadence
// wildly, but high enough that the average adapts to a real cost change
// within a handful of cycles.
const graphQLCostEWMAAlpha = 0.3

// maxScanIntervalFloor is the sane minimum applied to MaxScanInterval,
// matching scanCadence's own minimum so the rate-aware ceiling can never be
// configured below the base cadence floor.
const maxScanIntervalFloor = 5 * time.Second

// scanCadence returns the current base scan interval, clamped to a sane
// minimum (5s) so a misconfigured config can't wedge the CPU. When
// RateAwareCadence is enabled (default), the base is then stretched by
// rateAwareCadence() using the live GitHub rate-limit tracker snapshot and
// the measured EWMA per-cycle GraphQL cost, so a fixed cadence can't
// multiply past the hourly budget (#172).
func (as *AutonomousScheduler) scanCadence() time.Duration {
	d := as.config.ScanInterval
	if d < 5*time.Second {
		d = 30 * time.Second
	}
	if !as.config.RateAwareCadence {
		return d
	}
	ceiling := as.config.MaxScanInterval
	if ceiling < maxScanIntervalFloor {
		ceiling = 10 * time.Minute
	}
	remaining, limit, resetAt, ok := as.gitHubQuotaSnapshot()
	if !ok {
		return d
	}
	as.mu.Lock()
	avgCost := as.state.AvgCycleGraphQLCost
	as.mu.Unlock()
	return rateAwareCadence(d, remaining, limit, resetAt, avgCost, dispatchHeadroomFloor(), ceiling)
}

// rateAwareCadence derives the effective active scan interval from measured
// per-cycle GraphQL cost, remaining rate-limit headroom, and time-to-reset
// (#172). It is a pure function so the pacing math is independently
// testable without a live scheduler or GitHub client.
//
// Fails open to `base` whenever the inputs are missing or stale (avgCost <=
// 0, remaining <= 0, or resetAt not in the future) — a cold-start or stale
// signal must never make cadence worse than today's fixed behavior.
// `floor` reuses dispatchHeadroomFloor() so pacing protects the same margin
// the hard dispatch gate already protects.
func rateAwareCadence(base time.Duration, remaining, limit int, resetAt time.Time, avgCost float64, floor int, ceiling time.Duration) time.Duration {
	if avgCost <= 0 || remaining <= 0 || !resetAt.After(time.Now()) {
		return base
	}
	usable := remaining - floor
	if usable <= 0 {
		return ceiling
	}
	allowedCycles := float64(usable) / avgCost
	if allowedCycles < 1 {
		return ceiling
	}
	needed := time.Duration(float64(time.Until(resetAt)) / allowedCycles)
	if needed < base {
		return base
	}
	if needed > ceiling {
		return ceiling
	}
	return needed
}

// idleCyclesBeforeBackoff returns the configured idle threshold with a sane
// fallback for zero values.
func (as *AutonomousScheduler) idleCyclesBeforeBackoff() int {
	n := as.config.IdleCyclesBeforeBackoff
	if n <= 0 {
		return 4
	}
	return n
}

// updateIdleCounterAfterCycle returns the new consecutiveIdleCycles value.
// Increments when the system has nothing useful to dispatch:
//   - Truly idle: no running pipelines and no queued candidates.
//   - No effective capacity: all slots consumed once per-repo caps are applied
//     (e.g. MaxConcurrent=3 but the only active repo has cap=1 and it's full).
//
// Either condition backs off to IdleScanInterval after IdleCyclesBeforeBackoff
// consecutive cycles. When a slot opens, TriggerRescan fires an immediate
// cycle so the longer interval never delays pickup.
func (as *AutonomousScheduler) updateIdleCounterAfterCycle(prev int) int {
	as.mu.Lock()
	remaining := as.state.Remaining
	runningCount := len(as.state.Running)
	as.mu.Unlock()
	if remaining == 0 && runningCount == 0 {
		return prev + 1
	}
	if as.effectiveAvailableSlots() == 0 {
		return prev + 1
	}
	return 0
}

// TriggerRescan signals the scheduler loop to run a cycle immediately,
// bypassing the polling timer. Safe to call from any goroutine. Idempotent:
// if a rescan is already pending, this is a no-op. The send is
// non-blocking because rescanCh is buffered (cap=1).
//
// Used by:
//   - Pipeline completion cascade (existing).
//   - IPC method autonomous.rescan (#3023 phase 1) — fired by the VSCode
//     extension after local promote / queue / drag-to-Ready actions so
//     dispatch is instant rather than waiting for the next poll.
//   - Future: SSE event subscriber receiving project board change events
//     from the platform webhook ingester (#3024 phase 2).
func (as *AutonomousScheduler) TriggerRescan() {
	as.mu.Lock()
	as.graphCache = nil // invalidate: next cycle fetches a fresh graph
	as.mu.Unlock()
	select {
	case as.rescanCh <- struct{}{}:
	default:
		// Channel full — a rescan is already pending, which will pick up
		// any state change the caller wanted to surface anyway.
	}
}

// InvalidateGraphCache clears the cached dependency graph so the next
// runCycle fetches a fresh one from GitHub. Use after manual board changes
// (e.g., project sync-status) that bypass the normal pipeline event path.
func (as *AutonomousScheduler) InvalidateGraphCache() {
	as.mu.Lock()
	as.graphCache = nil
	as.mu.Unlock()
}

// SetDispatcher replaces the execution substrate used for all pipeline
// dispatches. When set, Dispatch calls go through the provided Dispatcher
// interface instead of the legacy onDispatch/fallback callbacks.
// Call before Run() to take effect.
func (as *AutonomousScheduler) SetDispatcher(d Dispatcher) {
	as.dispatcher = d
}

// SetBuildGraph replaces the dependency-graph builder every scan cycle and
// every startup promotion goes through — the one expensive, forge-touching
// call on the dispatch loop's path. Cross-package callers that must drive the
// loop without a forge (and without wall-clock guesses about how long a cycle
// takes) inject it here; in-package tests set buildGraphFn directly.
// Call before Run(); the injected builder runs on the scheduler goroutine
// with as.mu released, so it may call back into the scheduler.
func (as *AutonomousScheduler) SetBuildGraph(fn func(ctx context.Context) (*depgraph.Graph, error)) {
	as.buildGraphFn = fn
}

// SetDispatchThrottle holds the scheduler's own dispatch to the platform's
// workspace throttle (#2352): while the throttle is in force, and the
// scheduler dispatches without the extension, no new run starts above the
// lower of MaxConcurrent and the throttle's cap. A change, or the throttle
// lifting at its resumeAt, wakes the dispatch loop without refetching the
// board. Call before Run().
func (as *AutonomousScheduler) SetDispatchThrottle(d *DispatchThrottle) {
	as.dispatchThrottle = d
	if d == nil {
		return
	}
	d.OnChange(func() {
		select {
		case as.rescanCh <- struct{}{}:
		default:
			// A rescan is already pending.
		}
	})
}

// SetSlotPool shares the workspace's run slots with the daemon's headless
// trigger runs (#3708): slots a trigger holds count against this scheduler's
// global ceiling and per-repo caps, and this scheduler's running runs count
// against the trigger's. A released trigger slot wakes the dispatch loop.
// Call before Run().
func (as *AutonomousScheduler) SetSlotPool(p *WorkspaceSlotPool) {
	as.slotPool = p
	if p == nil {
		return
	}
	p.SetHolder(as)
	p.SetReleaseHook(func() {
		select {
		case as.rescanCh <- struct{}{}:
		default:
		}
	})
}

// SlotsHeld implements SlotHolder: every run in this scheduler's running set,
// including entries still pending in the queue, which slotAvailability leaves
// out (#3553). The queue dequeues a pending item without consulting the pool,
// so a trigger must count it as taken (#3708 review).
func (as *AutonomousScheduler) SlotsHeld() (int, map[string]int) {
	as.mu.Lock()
	defer as.mu.Unlock()
	total, byRepo := 0, map[string]int{}
	for _, r := range as.state.Running {
		total++
		byRepo[r.Repo]++
	}
	return total, byRepo
}

// admitToRunning appends item to the running set unless, re-checked against
// the shared slot pool, no slot is left for it (#3708 review). With a pool the
// re-check and the append happen under the pool's admission lock, so a
// trigger's Acquire cannot take the same slot between them. Reports whether
// the item was admitted. Must be called without as.mu held.
func (as *AutonomousScheduler) admitToRunning(item CandidateItem) bool {
	appendRunning := func() {
		as.mu.Lock()
		as.state.Running = append(as.state.Running, RunningItem{
			Repo:      item.Repo,
			Number:    item.Number,
			Title:     item.Title,
			StartedAt: time.Now().UTC().Format(time.RFC3339),
		})
		as.mu.Unlock()
	}
	if as.slotPool == nil {
		appendRunning()
		return true
	}
	admitted := false
	as.slotPool.Admit(func() {
		if as.slotAvailability().available <= 0 {
			return
		}
		if cap := as.maxConcurrentForRepo(item.Repo); cap > 0 && as.runningCountFrom(item.Repo) >= cap {
			return
		}
		appendRunning()
		admitted = true
	})
	return admitted
}

// wakeSlotPool lets a trigger waiting on the shared pool re-check. Safe with
// or without as.mu held: the pool never takes as.mu under its own lock.
func (as *AutonomousScheduler) wakeSlotPool() {
	if as.slotPool != nil {
		as.slotPool.Wake()
	}
}

// slotPoolHeldFor is the slots the shared pool holds in repo; 0 without one.
func (as *AutonomousScheduler) slotPoolHeldFor(repo string) int {
	if as.slotPool == nil {
		return 0
	}
	return as.slotPool.HeldFor(repo)
}

// dispatchesWithoutExtension reports whether this scheduler starts the runs
// it dispatches itself (the Go queue, or the cloud dispatcher) rather than
// handing them to the extension, which applies the throttle on its own.
func (as *AutonomousScheduler) dispatchesWithoutExtension() bool {
	return as.dispatcher != nil || as.onDispatch == nil
}

// dispatchCeiling is the global concurrency ceiling dispatch may reach now:
// MaxConcurrent, held to the workspace throttle when it applies (#2352).
// Called with as.mu held.
func (as *AutonomousScheduler) dispatchCeilingLocked() int {
	ceiling := as.config.MaxConcurrent
	if as.dispatchThrottle != nil && as.dispatchesWithoutExtension() {
		ceiling = as.dispatchThrottle.Ceiling(ceiling)
	}
	return ceiling
}

// OnDispatch sets a callback for dispatching issues to the pipeline.
// When set, the autonomous scheduler delegates to this callback instead of
// using the Go scheduler queue directly — allowing the TypeScript extension
// to run the pipeline through HeadlessOrchestrator.
// Deprecated: prefer SetDispatcher for new code.
func (as *AutonomousScheduler) OnDispatch(fn func(owner, repo string, issueNumber int, title string, openPRNumber int)) {
	as.onDispatch = fn
}

// NotifyComplete notifies the autonomous scheduler that a dispatched pipeline
// run has completed. Called by the IPC server when the TypeScript extension
// finishes a run that was dispatched via autonomous.dispatch.
//
// conflictRestart should be true when the failure was caused by unresolvable
// merge conflicts (concurrent-branch collision). In that case the circuit
// breaker is NOT incremented — conflicts are infrastructure failures, not
// code-quality failures. After MaxConflictRestarts attempts the issue is
// treated as a true failure.
//
// terminalFailureKind, when non-empty, names the terminal failure category
// (see failure_handler.go). The scheduler routes specific environmental
// kinds (e.g. stream_idle_timeout, network_unavailable) through dedicated
// retry policies that don't penalize the issue for an upstream-API problem.
// Pass "" when unknown.
//
// failureDetail is the raw failure text observed by the caller (e.g. the
// kill marker from skillRunner). Used to extract `resetsAt=<unix>` for
// quota-exhausted failures so the global Anthropic-quota cooldown can run
// until the actual bucket reset rather than a fixed 1-hour floor (#3431).
// Optional — empty falls back to the floor.
//
// Defense-in-depth (#3439): when the caller passes terminalFailureKind=""
// but failureDetail carries a recognizable kill marker, re-classify on the
// Go side via ClassifyTerminalKind. The CLI/auto path already does this
// (Run() wraps the scheduler's onPipelineComplete with a classifier).
// Without this fallback, a TS-side regex miss silently routes a quota-
// exhausted failure into the GENERIC branch, bypassing the global cooldown
// (#3434) and re-enabling the multi-issue cascade #3434 was meant to fix.
//
// An incoming not_pipeline_actionable is read as a structured partial-delivery
// no-op (#3487): that table rule is `signal: false`, so the extension's text
// classifier never sends it. The extension does not send it at all yet (#3487
// steps 3 and 4); this is the Go half of that contract. It is read before any
// re-derivation, and it outranks a conflict-restart signal, which would retry.
func (as *AutonomousScheduler) NotifyComplete(repo string, issueNumber int, success bool, conflictRestart bool, terminalFailureKind string, failureDetail string) {
	partialNoOp := !success && terminalFailureKind == TerminalKindNotPipelineActionable
	if partialNoOp {
		conflictRestart = false
	}
	if !success {
		terminalFailureKind = as.gateNotifyTerminalKind(repo, issueNumber, terminalFailureKind, failureDetail)
	}
	// merged is always false on this path (#1969): the
	// post-merge ground-truth breadcrumb is Go-only
	// (RuntimeState.MergedCommitSha) and has no extension-side equivalent —
	// nothing on the IPC/extension path reads or writes it, so there is no
	// signal to thread through here. See terminal_behaviors.json's
	// board-status-failure-sync note for the fuller "no extension change
	// owed" analysis this mirrors.
	// A billing rejection on a stored provider key pauses only that key's
	// scope (#3925); the key is read from the run's persisted record, before
	// completeRun takes the lock.
	var providerKey completionProviderKey
	if !success && terminalFailureKind == TerminalKindProviderBilling {
		providerKey = as.persistedProviderKey(repo, issueNumber)
	}
	// Likewise a quota rejection: only the run record says whether the plan or
	// a key was rejected (#4387).
	offPlan := false
	if !success && terminalFailureKind == TerminalKindRateLimitQuotaExhausted {
		offPlan = quotaOffPlan(as.persistedRun(repo, issueNumber))
	}
	as.completeRun(repo, issueNumber, runCompletion{
		Success: success, ConflictRestart: conflictRestart, TerminalKind: terminalFailureKind,
		FailureDetail: failureDetail, PartialNoOp: partialNoOp, ProviderKey: providerKey, QuotaOffPlan: offPlan,
	})
}

// persistedProviderKey reads the stored provider key the failed stage of
// repo's issue ran on from the newest persisted runtime snapshot (#3925). Any
// error or missing snapshot returns the zero value: the default login, whose
// billing rejection keeps the fleet-wide pause.
func (as *AutonomousScheduler) persistedProviderKey(repo string, issue int) completionProviderKey {
	if as.persistedProviderKeyOverride != nil {
		return as.persistedProviderKeyOverride(repo, issue)
	}
	rs := as.persistedRun(repo, issue)
	if rs == nil {
		return completionProviderKey{}
	}
	return providerKeyForCompletion(rs, false, TerminalKindProviderBilling)
}

// persistedRun is the newest persisted runtime snapshot of repo's issue, nil
// when there is none or it cannot be read. The caller then takes the wider
// pause.
func (as *AutonomousScheduler) persistedRun(repo string, issue int) *state.RuntimeState {
	root := as.workspaceRoot
	if as.scheduler != nil {
		if r := as.scheduler.runRoot(repo); r != "" {
			root = r
		}
	}
	if root == "" {
		return nil
	}
	stateDir, err := layout.PipelineStateDir(root)
	if err != nil {
		log.Printf("autonomous: %s#%d funding source unknown, the pause stays fleet-wide: %v", repo, issue, err)
		return nil
	}
	rs, err := state.PickPersistedStateForRepoIssue(stateDir, repo, issue)
	if err != nil || rs == nil {
		log.Printf("autonomous: %s#%d funding source unknown, the pause stays fleet-wide: %v", repo, issue, err)
		return nil
	}
	return rs
}

// gateNotifyTerminalKind applies the host-sleep verdict gate to a kind that
// arrived over IPC (#3255). host_slept is booked only on the scheduler's
// structured verdict (#3158 ADR-001): a caller-supplied host_slept without
// one is re-derived from the text, which ResolveTerminalKind strips of the
// marker, and an empty kind is re-derived with the verdict threaded in so a
// genuine sleep still books host_slept. Any other non-empty kind is returned
// unchanged.
func (as *AutonomousScheduler) gateNotifyTerminalKind(repo string, issue int, kind, failureDetail string) string {
	if kind != "" && kind != TerminalKindHostSlept {
		return kind
	}
	verdict := as.lookupHostSleptVerdict(repo, issue)
	if kind == TerminalKindHostSlept {
		if verdict {
			return kind
		}
		derived := ResolveTerminalKind(false, "", false, failureDetail)
		log.Printf("autonomous: NotifyComplete downgraded terminalFailureKind host_slept to %q — no structured host-sleep verdict for %s#%d (#3255)",
			derived, repo, issue)
		return derived
	}
	if failureDetail == "" && !verdict {
		return ""
	}
	reclassified := ResolveTerminalKind(false, "", verdict, failureDetail)
	if reclassified != "" {
		log.Printf("autonomous: NotifyComplete reclassified empty terminalFailureKind from failureDetail: %s (issue %s#%d)",
			reclassified, repo, issue)
	}
	return reclassified
}

func (as *AutonomousScheduler) lookupHostSleptVerdict(repo string, issue int) bool {
	if as.hostSleptVerdict != nil {
		return as.hostSleptVerdict(repo, issue)
	}
	root := as.workspaceRoot
	if as.scheduler != nil {
		if r := as.scheduler.runRoot(repo); r != "" {
			root = r
		}
	}
	if root == "" {
		return false
	}
	since, ok := as.runningSince(repo, issue)
	if !ok {
		return false
	}
	stateDir, err := layout.PipelineStateDir(root)
	if err != nil {
		return false
	}
	return persistedHostSleptVerdict(stateDir, issue, since)
}

// runningSince reports when the scheduler dispatched the issue's in-flight
// run, truncated to the second its RFC 3339 stamp carries. ok is false when
// the issue is not running here, so no snapshot can be attributed to it.
func (as *AutonomousScheduler) runningSince(repo string, issue int) (time.Time, bool) {
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.state == nil {
		return time.Time{}, false
	}
	for _, r := range as.state.Running {
		if r.Repo == repo && r.Number == issue {
			t, err := time.Parse(time.RFC3339, r.StartedAt)
			return t, err == nil
		}
	}
	return time.Time{}, false
}

// persistedHostSleptVerdict reads the newest persisted runtime snapshot for
// the issue and reports its failed stage's StageHostSlept verdict. Any error,
// no snapshot (sealed and removed, or never written by an extension run), or
// a newest snapshot that started before the completing run was dispatched
// (a prior run's leftover) answers false: without this run's verdict the run
// is not booked host_slept.
func persistedHostSleptVerdict(stateDir string, issue int, since time.Time) bool {
	states, err := state.FindPersistedStatesForIssue(stateDir, issue)
	if err != nil || len(states) == 0 {
		return false
	}
	snap := states[0].Snapshot()
	if snap.StartedAt.Before(since.Truncate(time.Second)) {
		return false
	}
	return snap.StageHostSlept[string(snap.Stage)]
}

// FilterRepos restricts the scheduler to only scan repos in the given set.
// Called before Run() (and on every VS Code autonomous.start/resume) to
// scope scanning to the workspace, or to the user's explicit allowlist via
// `autonomous.enabled_repos` in config.yaml.
//
// Format: ["nightgauge/nightgauge", "acme/platform", ...].
// An empty slice is a no-op (keeps existing repos). Filtering is applied
// against the pristine full repo list (allRepos) so repeated calls can
// widen the active set as well as narrow it — previously filtered-out
// repos can be re-added without rebuilding the scheduler.
//
// In addition to filtering the repo scan list, this prunes persisted state
// (completed, failed, running) and in-memory backoff maps so that entries
// from repos outside the allowlist are not displayed or retried.
func (as *AutonomousScheduler) FilterRepos(workspaceRepos []string) {
	if len(workspaceRepos) == 0 {
		return
	}

	// Record the allowlist so Run() can pass it to ValidateAutonomousConfig.
	// Store a copy to guard against callers mutating the slice after return.
	// Issue #3640.
	cp := make([]string, len(workspaceRepos))
	copy(cp, workspaceRepos)
	as.enabledRepos = cp

	allowed := make(map[string]bool, len(workspaceRepos))
	for _, r := range workspaceRepos {
		allowed[strings.ToLower(r)] = true
	}

	// Filter against allRepos (pristine) rather than as.repos so callers can
	// widen the set after a previous narrowing. Fall back to as.repos if
	// allRepos was never populated (defensive — older construction paths).
	source := as.allRepos
	if len(source) == 0 {
		source = as.repos
	}

	var filtered []depgraph.RepoConfig
	for _, r := range source {
		if allowed[strings.ToLower(r.FullName())] {
			filtered = append(filtered, r)
		}
	}
	if len(filtered) == 0 {
		log.Printf("autonomous: FilterRepos matched 0 of %d repos — keeping all to avoid empty scan", len(source))
		return
	}
	log.Printf("autonomous: filtered repos to %d of %d (allowlist applied)", len(filtered), len(source))
	as.repos = filtered

	// Prune persisted state and in-memory maps so entries from repos outside
	// the allowlist don't appear in the UI or affect backoff/circuit-breaker.
	as.pruneStateToRepos(allowed)
}

// ReplaceRepos swaps the scheduler's pristine repo list for a newly resolved
// one, then re-applies any active allowlist on top (#704).
//
// FilterRepos cannot do this job. It filters against allRepos — the list
// captured at construction — so it can re-include a repo it already knows but
// can never introduce one it has not seen. A repository added to the workspace
// manifest while the daemon runs is exactly that case: FilterRepos would match
// zero entries, log "keeping all to avoid empty scan", and the new repo would
// silently never be scheduled while the extension's tree happily displayed it.
// That divergence between surfaces is the thing #704 exists to prevent.
//
// Returns true when the resolved set differs from the current pristine list, so
// callers can stay quiet on a no-op poll.
func (as *AutonomousScheduler) ReplaceRepos(repos []depgraph.RepoConfig) bool {
	if len(repos) == 0 {
		// An empty resolution means "could not read the manifest", never
		// "the workspace has no repositories". Narrowing to nothing on a
		// transient read error would stop all scanning until restart.
		return false
	}

	if sameRepoSet(as.allRepos, repos) {
		return false
	}

	pristine := make([]depgraph.RepoConfig, len(repos))
	copy(pristine, repos)
	as.allRepos = pristine

	active := make([]depgraph.RepoConfig, len(repos))
	copy(active, repos)
	as.repos = active

	log.Printf("autonomous: repo set replaced from workspace manifest (%d repos)", len(repos))

	// Re-apply the allowlist against the NEW pristine list. Without this a
	// manifest change would silently widen the scheduler past the operator's
	// autonomous.enabled_repos scoping.
	if len(as.enabledRepos) > 0 {
		allowlist := make([]string, len(as.enabledRepos))
		copy(allowlist, as.enabledRepos)
		as.FilterRepos(allowlist)
	}
	return true
}

// sameRepoSet reports whether two repo lists describe the same set, ignoring
// order. Used to keep a polling watcher from churning subscribers on every tick.
func sameRepoSet(a, b []depgraph.RepoConfig) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, r := range a {
		seen[strings.ToLower(r.FullName())+"#"+strconv.Itoa(r.Project)]++
	}
	for _, r := range b {
		k := strings.ToLower(r.FullName()) + "#" + strconv.Itoa(r.Project)
		seen[k]--
		if seen[k] < 0 {
			return false
		}
	}
	for _, n := range seen {
		if n != 0 {
			return false
		}
	}
	return true
}

// pruneStateToRepos removes completed, failed, and running entries whose repo
// is not in the allowed set. Also cleans per-issue backoff and failure maps.
func (as *AutonomousScheduler) pruneStateToRepos(allowed map[string]bool) {
	defer as.wakeSlotPool()
	as.mu.Lock()
	defer as.mu.Unlock()

	prevCompleted := len(as.state.Completed)
	prevFailed := len(as.state.Failed)

	as.state.Completed = filterCompleted(as.state.Completed, allowed)
	as.state.Failed = filterFailed(as.state.Failed, allowed)
	as.state.Running = filterRunning(as.state.Running, allowed)

	// Prune refinement state
	as.state.RefinementRunning = filterRefinement(as.state.RefinementRunning, allowed)
	as.state.RefinementCompleted = filterRefinement(as.state.RefinementCompleted, allowed)
	as.state.RefinementFailed = filterRefinement(as.state.RefinementFailed, allowed)

	// Clean in-memory maps (keyed as "owner/repo#number").
	for key := range as.perIssueFailureCount {
		if !repoKeyAllowed(key, allowed) {
			delete(as.perIssueFailureCount, key)
		}
	}
	for key := range as.retryBackoff {
		if !repoKeyAllowed(key, allowed) {
			delete(as.retryBackoff, key)
		}
	}
	for key := range as.conflictRestartCount {
		if !repoKeyAllowed(key, allowed) {
			delete(as.conflictRestartCount, key)
		}
	}
	for key := range as.refinementCooldown {
		if !repoKeyAllowed(key, allowed) {
			delete(as.refinementCooldown, key)
		}
	}
	for key := range as.refinementFailures {
		if !repoKeyAllowed(key, allowed) {
			delete(as.refinementFailures, key)
		}
	}
	// refinementWarned is namespaced ("labels:owner/repo", "gaveup:owner/repo#N"),
	// so strip the namespace before testing the repo key. Without this the map
	// grows without bound across repo add/remove.
	for key := range as.refinementWarned {
		if _, bare, ok := strings.Cut(key, ":"); ok && !repoKeyAllowed(bare, allowed) {
			delete(as.refinementWarned, key)
		}
	}
	for key := range as.refinementLabelCheck {
		if !repoKeyAllowed(key, allowed) {
			delete(as.refinementLabelCheck, key)
		}
	}

	pruned := (prevCompleted - len(as.state.Completed)) + (prevFailed - len(as.state.Failed))
	if pruned > 0 {
		log.Printf("autonomous: pruned %d out-of-workspace entries from persisted state", pruned)
		as.persistStateLocked()
	}
}

// repoKeyAllowed checks whether a map key like "nightgauge/repo#123" belongs
// to one of the allowed repos.
func repoKeyAllowed(key string, allowed map[string]bool) bool {
	// Keys are formatted as "owner/repo#number" by the graph.
	idx := strings.LastIndex(key, "#")
	if idx <= 0 {
		return true // malformed key — keep it to be safe
	}
	return allowed[strings.ToLower(key[:idx])]
}

func filterCompleted(items []CompletedItem, allowed map[string]bool) []CompletedItem {
	out := make([]CompletedItem, 0, len(items))
	for _, item := range items {
		if allowed[strings.ToLower(item.Repo)] {
			out = append(out, item)
		}
	}
	return out
}

func filterFailed(items []FailedItem, allowed map[string]bool) []FailedItem {
	out := make([]FailedItem, 0, len(items))
	for _, item := range items {
		if allowed[strings.ToLower(item.Repo)] {
			out = append(out, item)
		}
	}
	return out
}

func filterRunning(items []RunningItem, allowed map[string]bool) []RunningItem {
	out := make([]RunningItem, 0, len(items))
	for _, item := range items {
		if allowed[strings.ToLower(item.Repo)] {
			out = append(out, item)
		}
	}
	return out
}

func filterRefinement(items []RefinementItem, allowed map[string]bool) []RefinementItem {
	out := make([]RefinementItem, 0, len(items))
	for _, item := range items {
		if allowed[strings.ToLower(item.Repo)] {
			out = append(out, item)
		}
	}
	return out
}

// IsRunning reports whether the scheduler goroutine is currently active.
// Used by the IPC server to distinguish "goroutine alive but blocked" from
// "fresh start with stale persisted status".
func (as *AutonomousScheduler) IsRunning() bool {
	as.mu.Lock()
	defer as.mu.Unlock()
	return as.running
}

// setRunningLocked is the ONLY writer of as.running. Every write also bumps
// runningSeq and wakes the WaitForRunning waiters, so a transition can never
// happen that an observer cannot see — which is the property the callers of
// WaitForRunning are relying on. Caller must hold as.mu.
func (as *AutonomousScheduler) setRunningLocked(v bool) {
	as.running = v
	as.runningSeq++
	if as.runningChangedCh != nil {
		close(as.runningChangedCh)
		as.runningChangedCh = nil
	}
}

// runningChangedLocked returns the channel that will be closed on the next
// write to as.running, creating it on first use. Caller must hold as.mu.
func (as *AutonomousScheduler) runningChangedLocked() chan struct{} {
	if as.runningChangedCh == nil {
		as.runningChangedCh = make(chan struct{})
	}
	return as.runningChangedCh
}

// WaitForRunning blocks until the scheduler goroutine's liveness equals want,
// and reports whether that is what it actually observed.
//
// This is the primitive the autonomous.* IPC handlers use instead of sleeping
// a flat 50ms and assuming the transition landed (#494). A wall-clock guess
// is not synchronisation: when the dispatch loop is mid-cycle the guess
// expires first and the handler answers with a state the scheduler has not
// reached — `autonomous.stop` replying "running" is the visible shape.
//
// It returns early rather than waiting out the deadline in two cases the
// caller cares about: the state already equals want, and the state changed
// while the caller waited but not to want (the loop started and exited again,
// say). On timeout it returns the CURRENT liveness compared against want, so
// a false return always means "the transition did not happen", never "I
// stopped looking". Callers must report the state they read after this
// returns — its verdict is evidence about a moment, not a promise.
func (as *AutonomousScheduler) WaitForRunning(want bool, timeout time.Duration) bool {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	as.mu.Lock()
	startSeq := as.runningSeq
	for {
		if as.running == want {
			as.mu.Unlock()
			return true
		}
		if as.runningSeq != startSeq {
			got := as.running
			as.mu.Unlock()
			return got == want
		}
		changed := as.runningChangedLocked()
		as.mu.Unlock()
		select {
		case <-changed:
		case <-deadline.C:
			return as.IsRunning() == want
		}
		as.mu.Lock()
	}
}

// RunningSiblings returns `owner/repo#number` keys for every in-flight
// pipeline EXCEPT the (repo, issueNumber) caller is asking about. Used by
// the stage-exit diagnostic writer (#3605) so each daily record carries the
// set of sibling pipelines that were live when this stage exited — the
// cross-pipeline forensic anchor for processTree-reaper kills and other
// cross-talk patterns. Returns an empty slice when no siblings ran (the
// common case) so callers can short-circuit the omitempty branch.
func (as *AutonomousScheduler) RunningSiblings(repo string, issueNumber int) []string {
	as.mu.Lock()
	defer as.mu.Unlock()
	out := make([]string, 0, len(as.state.Running))
	for _, r := range as.state.Running {
		if r.Repo == repo && r.Number == issueNumber {
			continue
		}
		out = append(out, fmt.Sprintf("%s#%d", r.Repo, r.Number))
	}
	return out
}

// RateLimitRemaining returns the GitHub GraphQL bucket reading from the
// shared rate-limit tracker. Returns -1 when the tracker is unavailable or
// has no entry yet. Used by the stage-exit diagnostic writer (#3605) to
// snapshot the bucket state at the moment a stage exited so retros can
// correlate near-empty buckets with the failure they likely caused.
func (as *AutonomousScheduler) RateLimitRemaining() int {
	if as.ghClient == nil {
		return -1
	}
	tracker := as.ghClient.RateLimitTracker()
	if tracker == nil {
		return -1
	}
	entry, _, err := tracker.GetBudgetAcrossPools(as.ghClient.RateLimitTrackerUser())
	if err != nil || entry == nil {
		return -1
	}
	return entry.Remaining
}

// gitHubQuotaSnapshot reads the GitHub rate-limit bucket from the shared
// tracker (zero network cost — the tracker is refreshed from X-RateLimit-*
// response headers on every gh call). Returns ok=false when the tracker is
// unavailable or has no observation yet, in which case callers must treat the
// quota as UNKNOWN and never block on it. Issue #3896.
func (as *AutonomousScheduler) gitHubQuotaSnapshot() (remaining, limit int, resetAt time.Time, ok bool) {
	if as.ghClient == nil {
		return 0, 0, time.Time{}, false
	}
	tracker := as.ghClient.RateLimitTracker()
	if tracker == nil {
		return 0, 0, time.Time{}, false
	}
	entry, _, err := tracker.GetBudgetAcrossPools(as.ghClient.RateLimitTrackerUser())
	if err != nil || entry == nil {
		return 0, 0, time.Time{}, false
	}
	return entry.Remaining, entry.Limit, time.Unix(entry.ResetAt, 0), true
}

// minGitHubQuotaHeadroom is the GitHub REST/GraphQL rate-limit floor below
// which the scheduler stops dispatching and waits for the bucket to reset.
// Sized for one full pipeline run (board reads + status updates + PR ops +
// post-merge verify) and kept equal to the TS pipeline-start preflight
// threshold (HeadlessOrchestrator.MIN_RATE_LIMIT_HEADROOM) so the Go gate
// defers an issue BEFORE the TS preflight would terminally fail it. Issue #3896.
const minGitHubQuotaHeadroom = 200

// boardRecoveryTimeout bounds the background board-status recovery ops
// (revert-to-Ready, move-to-Done, promote-unblocked). It must exceed the github
// client's rate-limit reset wait (≈75m, gh.maxFullExhaustionWait) so that when
// the GitHub bucket is exhausted these ops PAUSE and complete after reset
// instead of dying at a 30–60s deadline ("context deadline exceeded") and
// leaving the issue stuck "In progress" — the #94 / recurring failure. These
// run in background goroutines doing idempotent board moves, so a long ceiling
// is safe. Issue #3976.
const boardRecoveryTimeout = 80 * time.Minute

// BackgroundDrainGrace bounds how long a process teardown waits for detached
// board-recovery work before cancelling it (#489). It is deliberately NOT
// boardRecoveryTimeout: that 80-minute ceiling exists so a rate-limited
// MoveStatus can pause and complete, which is the right answer for a live
// process and an unacceptable one for a shutdown — `nightgauge serve` would
// hang for over an hour on a SIGTERM.
//
// 30 seconds is the trade the two failure modes pick out. An abandoned
// MoveStatus leaves an issue "In progress", which the next startup's orphan
// recovery (RecoverOrphanedRunning) reverts to Ready; an unbounded shutdown has
// no such backstop. A fixed constant, not a config knob: there is no workspace
// for which a different value is correct, and a knob would be one more thing
// that can be set to zero.
const BackgroundDrainGrace = 30 * time.Second

// backgroundCancelJoinCeiling bounds the SECOND half of Shutdown: the join
// after the cancel (#489). A cancel is a request, not a guarantee — a tracked
// body that never looks at its context (fireStatusChangeLocked's emit spawn
// discards it, and the listener it calls in `serve` blocks on a write) never
// returns however long the join waits. Without this ceiling the grace would
// bound only the wait BEFORE the cancel, and shutdown would still be unbounded
// on exactly the body that is spawned at teardown.
//
// A ctx-aware op returns in milliseconds once cancelled — an in-flight
// GraphQL request aborts with the request context — so this only has to cover
// scheduling, not work. Shutdown caps it at the caller's grace, so a 50ms
// shutdown stays a 50ms shutdown.
const backgroundCancelJoinCeiling = 5 * time.Second

// backgroundContext returns the current generation's parent context for
// detached background work, creating the generation on first use. Detached
// board-recovery ops derive their boardRecoveryTimeout deadline from the
// context goTracked hands them instead of context.Background(), so
// cancelBackground reaches their in-flight GitHub work. Synchronous callers
// (tests that invoke an op directly, off any tracked goroutine) pass this.
func (as *AutonomousScheduler) backgroundContext() context.Context {
	as.bgMu.Lock()
	defer as.bgMu.Unlock()
	ctx, _ := as.ensureBackgroundLocked()
	return ctx
}

// ensureBackgroundLocked lazily creates the current generation — context,
// cancel func and WaitGroup together — and returns the context and WaitGroup.
// Caller holds bgMu.
func (as *AutonomousScheduler) ensureBackgroundLocked() (context.Context, *sync.WaitGroup) {
	if as.bgCtx == nil {
		as.bgCtx, as.bgCancel = context.WithCancel(context.Background())
		as.bgWG = &sync.WaitGroup{}
	}
	return as.bgCtx, as.bgWG
}

// goTracked spawns fn as background work the scheduler can join. Every
// detached spawn in this file goes through it — an untracked spawn is a
// goroutine that outlives whatever it reads.
// TestEveryDetachedSpawnInAutonomousGoesThroughGoTracked enforces that
// mechanically, without -race.
//
// fn receives the generation context it was counted under, and MUST use that
// rather than re-fetching as.backgroundContext(): a body-side fetch can observe
// a NEWER generation after a drain swap, which would give the goroutine the
// retired generation's WaitGroup and a live context — a drain waiting on work
// it cannot cancel. Taking (wg, ctx) together under bgMu makes
// generation-membership atomic with the Add.
//
// The spawn goes through sync.WaitGroup.Go, not a bare `go` with a deferred
// Done: on a panic the stdlib deliberately does NOT call Done, because a Done
// there would let a parked Wait return and the joining goroutine race the
// fatal panic — in a test binary, a drain that returns into half-torn-down
// state.
//
// The bgInFlight increment happens on the CALLER's goroutine, before the spawn:
// incrementing inside the body would let a Status/Shutdown that runs between
// the spawn and the body's first instruction report zero for work that is
// already committed.
func (as *AutonomousScheduler) goTracked(fn func(ctx context.Context)) {
	as.bgMu.Lock()
	ctx, wg := as.ensureBackgroundLocked()
	as.bgMu.Unlock()
	as.bgInFlight.Add(1)
	wg.Go(func() {
		defer as.bgInFlight.Add(-1)
		fn(ctx)
	})
}

// goTrackedBoardOp is goTracked for a detached BOARD mutation — the ops that
// move an issue's status on the project board (revert-to-Ready, move-to-Done,
// promote-unblocked, sideline-halt). It exists only to keep the operator-facing
// count honest: every such spawn goes through here so BoardRecoveryInFlight
// reports pending board writes and nothing else (#489).
//
// The increment is on the CALLER's goroutine, before the spawn, for the same
// reason goTracked's is: a count taken between the spawn and the body's first
// instruction must not read zero for work already committed. The decrement is
// deferred INSIDE the tracked body, so it lands before goTracked's own
// decrement and the board count can never exceed the total.
func (as *AutonomousScheduler) goTrackedBoardOp(fn func(ctx context.Context)) {
	as.bgBoardOps.Add(1)
	as.goTracked(func(ctx context.Context) {
		defer as.bgBoardOps.Add(-1)
		fn(ctx)
	})
}

// BackgroundInFlight reports how many tracked background goroutines have been
// spawned and not yet returned — ALL of them: board recovery, the refinement
// loop, a queued pipeline run, a status-change emit. It is what Shutdown must
// join, and it is deliberately not the operator-facing number, because a
// running scheduler with the default RefinementEnabled reports at least 1 here
// with nothing whatsoever pending on the board. Use BoardRecoveryInFlight for
// anything an operator reads (#489).
func (as *AutonomousScheduler) BackgroundInFlight() int {
	return int(as.bgInFlight.Load())
}

// BoardRecoveryInFlight reports how many detached board-recovery ops have been
// spawned and not yet returned. This is the population that matters to an
// operator: it survives `autonomous.stop`, which is a pause, so this count is
// what tells them there is still a tail of board mutations running (#489).
func (as *AutonomousScheduler) BoardRecoveryInFlight() int {
	return int(as.bgBoardOps.Load())
}

// cancelBackground cancels the current generation's lifecycle context,
// unblocking in-flight GitHub work in detached board-recovery ops. It does not
// wait and does NOT retire the generation: a spawn after a bare cancel is born
// cancelled, and stays that way until the next drainBackground re-arms.
func (as *AutonomousScheduler) cancelBackground() {
	as.bgMu.Lock()
	cancel := as.bgCancel
	as.bgMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// waitBackground blocks until every goTracked goroutine of the current
// generation has returned. It is the join-only counterpart to drainBackground:
// use it when a test needs the tracked work to COMPLETE, since drainBackground
// cancels first and therefore aborts it.
func (as *AutonomousScheduler) waitBackground() {
	as.bgMu.Lock()
	wg := as.bgWG
	as.bgMu.Unlock()
	if wg != nil {
		wg.Wait()
	}
}

// drainBackground retires the current generation: it cancels the lifecycle
// context, installs a fresh (lazily-created) successor generation, and joins
// the retired generation's goroutines.
//
// It is a TEST-ONLY join — no production path calls it (Stop deliberately
// abstains). The caller owns quiescing untracked spawners first: Run() is
// started with a bare `go` by its callers, so a drain concurrent with a live
// Run's own spawns simply lands those spawns in the SUCCESSOR generation,
// joined by the next drain or the constructor's cleanup backstop. Their work
// context descends from their parent call's generation, so they still die
// promptly.
//
// Ordering matters to what a test may assert: the cancel comes FIRST, so
// in-flight board work is ABORTED, not completed — do not assert on its
// effects. waitBackground is the join-only counterpart when completion is what
// a test needs.
//
// A drain RETIRES a generation, which means a live refinement loop (spawned by
// Run when RefinementEnabled) observes its generation context close and exits
// permanently — Run's spawn is one-shot and nothing restarts it. That is the
// chosen contract, pinned by TestRun_RefinementLoopReleasesDrain.
//
// Tests must call this in the test BODY, right after the action that spawns
// background work. t.Cleanup runs LIFO, so a drain registered at scheduler
// construction runs AFTER a stub restore registered later (stubReconcileGh) —
// and that restore write would still race the live goroutine.
func (as *AutonomousScheduler) drainBackground() {
	as.bgMu.Lock()
	cancel := as.bgCancel
	wg := as.bgWG
	// Retire the generation. The successor is created lazily on next use, so
	// the re-arm is atomic with the cancel and no Add can ever target the
	// WaitGroup this call is about to Wait on.
	as.bgCtx, as.bgCancel, as.bgWG = nil, nil, nil
	as.bgMu.Unlock()

	if cancel != nil {
		cancel()
	}
	// Outside bgMu on purpose: tracked bodies spawn tracked children (the
	// refinement loop calls goTracked per candidate), so a Wait under bgMu
	// deadlocks against its own child's Add.
	if wg != nil {
		wg.Wait()
	}
}

// Shutdown is the bounded teardown: it waits up to grace for detached
// background work to finish, then cancels whatever is left and joins it (#489).
// Call it once, on a process's way out — `internal/ipc`'s Server.Run teardown
// is the production call site, reached when `nightgauge serve` cancels the run
// context from its SIGTERM/SIGINT handler.
//
// It is NOT a pause, and it is not Stop's job. Stop leaves the instance alive
// for autonomous.start/resume to restart, so cancelling there would abort an
// in-flight revertFailedIssueStatus mid-MoveStatus for no reason (see Stop's
// doc). Shutdown cancels because the process is leaving anyway: past that
// point the choice is between a lost board write — recoverable, the next
// startup's orphan recovery reverts a stuck "In progress" — and a shutdown
// that hangs on boardRecoveryTimeout's 80-minute ceiling, which is not.
//
// BOTH halves are bounded, and that is the point. The wait before the cancel
// is bounded by grace; the join AFTER the cancel is bounded by
// backgroundCancelJoinCeiling, because a cancel is a request and not every
// tracked body is obliged to honour it — fireStatusChangeLocked's emit spawn
// discards its context and calls a listener that may block on a write, and it
// is spawned at exactly the moment of teardown (cancelling the run context
// makes the scheduler complete("cancelled"), which fires the status change).
// A Shutdown that cancelled and then joined without a bound would hang the
// serve teardown on such a body forever — reintroducing the unbounded exit
// this whole mechanism exists to remove.
//
// Returning while a goroutine is still parked is therefore a deliberate
// outcome, named in the log as "abandoned": the process is leaving, the parked
// body holds nothing but a pipe or a socket, and the alternative is not
// exiting at all.
//
// The joiner runs on a time.AfterFunc callback rather than a `go` statement.
// autonomous.go admits exactly one detached-spawn construct — the one inside
// goTracked, pinned by TestEveryDetachedSpawnInAutonomousGoesThroughGoTracked
// — and this goroutine could not go through goTracked anyway: it would add
// itself to the very WaitGroup it then waits on. A zero-delay AfterFunc fires
// immediately on a runtime-owned goroutine that holds only `as` and one
// channel, and it is the one goroutine in this file allowed to outlive its
// spawner, on the abandon arm. Do not "simplify" it into a bare `go`.
func (as *AutonomousScheduler) Shutdown(grace time.Duration) {
	n := as.BackgroundInFlight()
	if n == 0 {
		// Nothing detached. Say so rather than staying silent: "no drain line
		// in the log" must not be ambiguous between a quiet shutdown and a
		// teardown that never reached the drain at all.
		log.Printf("autonomous: shutdown drain: no background ops in flight")
		return
	}
	log.Printf("autonomous: shutdown drain: draining %d background op(s) (%d board recovery), up to %s",
		n, as.BoardRecoveryInFlight(), grace)

	joined := make(chan struct{})
	time.AfterFunc(0, func() {
		as.waitBackground()
		close(joined)
	})

	select {
	case <-joined:
		log.Printf("autonomous: shutdown drain: drained")
		return
	case <-time.After(grace):
	}

	still, stillBoard := as.BackgroundInFlight(), as.BoardRecoveryInFlight()
	as.cancelBackground()

	// The cancel is bounded by the grace it already spent, so a caller asking
	// for a 50ms shutdown does not silently get a five-second one.
	joinBound := min(grace, backgroundCancelJoinCeiling)
	select {
	case <-joined:
		if still == 0 {
			// The last op returned in the same instant the grace expired; the
			// cancel reached nothing.
			log.Printf("autonomous: shutdown drain: drained")
			return
		}
		log.Printf("autonomous: shutdown drain: cancelled %d still in flight after %s — "+
			"%d of them mid board write, abandoned; the next startup's orphan recovery reverts those issues",
			still, grace, stillBoard)
	case <-time.After(joinBound):
		log.Printf("autonomous: shutdown drain: abandoned %d op(s) still parked %s after the cancel "+
			"(%d mid board write) — they do not observe cancellation; exiting anyway",
			as.BackgroundInFlight(), joinBound, as.BoardRecoveryInFlight())
	}
}

// Stop signals the autonomous scheduler to stop.
//
// Stop deliberately does NOT cancel or join background work: `autonomous.stop`
// (internal/ipc/server.go) leaves this same scheduler instance alive for
// `autonomous.start`/`autonomous.resume` to restart, and cancelling would abort
// an in-flight revertFailedIssueStatus mid-MoveStatus — leaving the issue stuck
// "In progress", the #94 failure boardRecoveryTimeout exists to prevent.
//
// In addition to signalling stopCh (which the main select loop drains between
// cycles, and stopRequestedDuringStartup drains at runLoop's startup
// checkpoints), this sets stopRequested so that an already-running runCycle can
// observe the stop request mid-iteration and skip remaining dispatches. Without
// that flag, runCycle would keep calling onDispatch for every candidate in its
// already-built list — emitting autonomous.dispatch events to the TypeScript
// extension after the user pressed "Stop Autonomous".
//
// Stop signals and returns; WaitStopped is the join for a loop Start spawned.
func (as *AutonomousScheduler) Stop() {
	as.mu.Lock()
	defer as.mu.Unlock()
	if !as.running {
		return
	}
	as.stopRequested = true
	select {
	case as.stopCh <- struct{}{}:
	default:
	}
	select {
	case as.stopRefinementCh <- struct{}{}:
	default:
	}
}

// stopRequestedDuringStartup reports whether runLoop should exit before
// finishing its startup work (#3864): "stopped" when Stop has been called.
// It drains stopCh so the token cannot reach a later run's main select. Runs
// on the loop goroutine, the only stopCh reader. refinementStarted says whether
// the refinement goroutine is running to consume Stop's stopRefinementCh token;
// when it is not, the token is drained here too, or the next Run's refinement
// loop would read it and exit at once. Context cancellation is left
// to the main select: a pre-cancelled ctx deliberately runs startup and one
// cycle (callers rely on Run(cancelledCtx) as a single pass).
func (as *AutonomousScheduler) stopRequestedDuringStartup(refinementStarted bool) (string, bool) {
	as.mu.Lock()
	stopped := as.stopRequested
	as.mu.Unlock()
	if !stopped {
		return "", false
	}
	select {
	case <-as.stopCh:
	default:
	}
	if !refinementStarted {
		select {
		case <-as.stopRefinementCh:
		default:
		}
	}
	return "stopped", true
}

// onRunPipelineComplete books a run the Go scheduler finished. Run installs it
// as the scheduler's completion callback.
func (as *AutonomousScheduler) onRunPipelineComplete(repo string, issue int, runtime *state.RuntimeState, success bool) {
	// CLI mode (non-IPC) has no conflict-restart signal — pass false.
	// Derive the terminal failure kind from the failed stage's error
	// text so as.onPipelineComplete can route specific environmental
	// kinds (e.g. stream_idle_timeout) through dedicated retry policies
	// instead of penalizing the issue for an upstream-API problem.
	// (#3398)
	// merged carries the post-merge ground-truth breadcrumb
	// (RuntimeState.MergedCommitSha, set only after verifyPRMergeForStage
	// confirms the run's own PR is MERGED) into as.onPipelineComplete
	// (#1969). scheduler.go's runPipeline terminal defer already
	// skips ITS OWN board revert on this signal (shouldSkipBoardRevert),
	// but that defer returns before this callback fires, so without
	// threading the flag through, this wrapper independently re-applies
	// failure accounting, the cascade feed, and its OWN board revert to
	// a run whose merge already landed — #1650's exact repro.
	terminalKind, failureDetail, merged := completionTerminalKind(runtime, success)
	if runtime != nil {
		// #4245: a stage held for a funding decision records no error, so
		// its deferral is read from the scheduler.
		if why, ok := as.scheduler.providerKeyDeferrals.Load(runtime.RunID); ok && !success {
			terminalKind, failureDetail = TerminalKindBlockedDependency, why.(string)
		}
	}
	// The booking's flag, not the kind: other not_pipeline_actionable
	// endings get no close option (#3487).
	partialNoOp := !success && runtime != nil && runtime.Snapshot().PartialNoOp &&
		terminalKind == TerminalKindNotPipelineActionable
	as.completeRun(repo, issue, runCompletion{
		Success: success, TerminalKind: terminalKind, FailureDetail: failureDetail,
		Merged: merged, PartialNoOp: partialNoOp,
		ProviderKey:  providerKeyForCompletion(runtime, success, terminalKind),
		QuotaOffPlan: !success && terminalKind == TerminalKindRateLimitQuotaExhausted && quotaOffPlan(runtime),
	})
	if !success && !merged {
		as.recordTransientRunPR(repo, issue, runtime, terminalKind)
	}
}

// completionTerminalKind derives what the autonomous completion callback
// passes to completeRun for a finished run: the terminal kind, the
// failure detail, and whether the run's own PR already merged. The kind comes
// from the failed stage's structured verdicts first — operator stop (#1848),
// then a partial-delivery no-op booking (#3487), host sleep and the gate — and
// only then from the error text.
func completionTerminalKind(runtime *state.RuntimeState, success bool) (terminalKind, failureDetail string, merged bool) {
	terminalKind = resumeNoOpKind(runtime, success)
	if !success && runtime != nil {
		snap := runtime.Snapshot()
		merged = snap.MergedCommitSha != ""
		if snap.Stage != "" {
			if errMsg, ok := snap.StageErrors[string(snap.Stage)]; ok || snap.PartialNoOp {
				// Prefer the failing stage's gate-sourced structured kind
				// over prose classification of errMsg (Issue #9).
				gateRan := false
				gateTerminalKind := ""
				if grs := snap.StageGateResults[string(snap.Stage)]; len(grs) > 0 {
					gateRan = true
					gateTerminalKind = grs[len(grs)-1].TerminalKind
				}
				terminalKind = ResolveSnapshotTerminalKind(snap, gateRan, gateTerminalKind, errMsg)
				failureDetail = errMsg
			}
		}
	}
	return terminalKind, failureDetail, merged
}

// admissionStopped reports whether Stop was requested and admission has not
// been restarted since (#1848).
func (as *AutonomousScheduler) admissionStopped() bool {
	as.mu.Lock()
	defer as.mu.Unlock()
	return as.stopRequested
}

// SetMaxConcurrent updates the global concurrent-dispatch ceiling at runtime.
// Returns (previous, new) so callers can log/no-op when unchanged. Values <= 0
// are ignored (treated as "no change") to prevent accidentally zeroing the
// scheduler. The new value takes effect on the next runCycle — already-running
// pipelines are not affected.
//
// Wired via IPC `autonomous.setMaxConcurrent` so the SettingsPanel can change
// the slot count without forcing a full restart of autonomous mode (#dup-slots).
func (as *AutonomousScheduler) SetMaxConcurrent(n int) (int, int) {
	as.mu.Lock()
	defer as.mu.Unlock()
	prev := as.config.MaxConcurrent
	if n <= 0 || n == prev {
		return prev, prev
	}
	as.config.MaxConcurrent = n
	as.wakeSlotPool()
	// Wake the loop so the new ceiling is applied immediately rather than
	// waiting for the next ScanInterval tick.
	select {
	case as.rescanCh <- struct{}{}:
	default:
	}
	return prev, n
}

// RunIssue names an issue the IPC run registry counts as running (#3567).
type RunIssue struct {
	Repo   string
	Number int
	// RunID is the registry's run id for the issue, when one is known (#3555).
	RunID string
}

// LiveRunIssuesFunc lists the issues the run registry counts as running.
// known is false when the registry could not be read: the list is then
// meaningless and callers must not treat it as "nothing is running" (#3555).
type LiveRunIssuesFunc func() (runs []RunIssue, known bool)

// RunNotInFlightFunc is told an issue has no live run and answers settled:
// true once nothing for the issue is still counted.
type RunNotInFlightFunc func(repo string, issue int, reason string) (settled bool)

// OnRunNotInFlight registers a callback fired, outside as.mu, for each issue
// the scheduler judges to have no live run (#3567).
func (as *AutonomousScheduler) OnRunNotInFlight(fn RunNotInFlightFunc) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.onRunNotInFlight = fn
}

// OnLiveRunIssues registers the provider of the issues the run registry still
// counts. It drives the closed-on-forge trigger (#3567) and gates orphan
// recovery (#3555): with no provider, or one answering known=false, recovery
// holds every orphan and moves nothing.
func (as *AutonomousScheduler) OnLiveRunIssues(fn LiveRunIssuesFunc) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.onLiveRunIssues = fn
}

// RunNotInFlightHook returns the registered callback, read under as.mu.
func (as *AutonomousScheduler) RunNotInFlightHook() RunNotInFlightFunc {
	as.mu.Lock()
	defer as.mu.Unlock()
	return as.onRunNotInFlight
}

// LiveRunIssues calls the registered provider outside as.mu. known is false
// when no provider is registered or the provider could not read the registry.
func (as *AutonomousScheduler) LiveRunIssues() ([]RunIssue, bool) {
	as.mu.Lock()
	fn := as.onLiveRunIssues
	as.mu.Unlock()
	if fn == nil {
		return nil, false
	}
	return fn()
}

// OnStatusChange registers a callback fired whenever state.Status transitions.
// Used by the IPC server to push an `autonomous.statusChanged` event to the
// VSCode extension so the badge stays in sync (Issue #3251).
func (as *AutonomousScheduler) OnStatusChange(fn func(AutonomousStatusChange)) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.onStatusChange = fn
}

// fireStatusChangeLocked invokes the onStatusChange callback (if set) outside
// the mutex so listener code can call back into the scheduler without
// deadlocking. Caller must hold as.mu.
func (as *AutonomousScheduler) fireStatusChangeLocked() {
	if as.onStatusChange == nil {
		return
	}
	snap := AutonomousStatusChange{
		Status:           as.state.Status,
		PauseReason:      as.state.PauseReason,
		PauseTriggeredBy: as.state.PauseTriggeredBy,
		RunningCount:     len(as.state.Running),
		Remaining:        as.state.Remaining,
	}
	cb := as.onStatusChange
	as.goTracked(func(context.Context) { cb(snap) })
}

// Pause transitions the scheduler to paused state. It keeps state but stops
// scheduling new items. The loop continues ticking but runCycle becomes a no-op.
//
// reason is a short human-readable explanation; triggeredBy is a structured
// tag identifying the caller (Issue #3251). Both are persisted to state.json
// so investigations don't depend on log archeology.
//
// #3444 — Defense-in-depth: when triggeredBy == "haltQueueOnSlotFailure" and a
// quota cooldown is currently active, decline the pause. The TS-side
// haltQueueOnSlotFailure handler is supposed to skip the pause when the
// failure was environmental, but a regex miss there would still allow the
// pause to land — and pause survives until manual Resume, whereas the
// cooldown auto-clears. Skipping here keeps autonomous in "running" so the
// next runCycle tick re-dispatches automatically after the cooldown lapses.
// Real failures (no cooldown set) still pause as expected.
func (as *AutonomousScheduler) Pause(reason, triggeredBy string) {
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.state.Status != "running" {
		return
	}
	// #3444: skip haltQueueOnSlotFailure pause when a fresh quota
	// cooldown is in effect — the cooldown is sufficient to prevent
	// further dispatch and is the auto-recovery path.
	if triggeredBy == haltTagSlotFailure && as.state.QuotaCooldownUntil != "" {
		if until, err := time.Parse(time.RFC3339, as.state.QuotaCooldownUntil); err == nil && time.Now().UTC().Before(until) {
			log.Printf("autonomous: declining haltQueueOnSlotFailure pause — quota cooldown active until %s (%s)",
				as.state.QuotaCooldownUntil, reason)
			return
		}
	}
	as.pauseFleetLocked(reason, triggeredBy)
}

// pauseFleetLocked moves a running fleet to "paused" with its provenance,
// latching the halt when the tag is machine-raised (#405). It reports whether
// it paused. Callers hold as.mu: completeRun raises the provider-billing halt
// (#3769) from under the lock, where Pause() would deadlock.
func (as *AutonomousScheduler) pauseFleetLocked(reason, triggeredBy string) bool {
	if as.state.Status != "running" {
		return false
	}
	as.state.Status = "paused"
	as.state.PauseReason = reason
	as.state.PauseTriggeredBy = triggeredBy
	as.state.PausedAt = time.Now().UTC().Format(time.RFC3339)
	// #405 — a machine-raised pause is a halt: latch it so no exit path
	// can launder it. An operator's own pause is not latched; Start
	// resumes it exactly as it always has.
	if machineRaisedHalts[triggeredBy] {
		as.latchMachineHaltLocked("paused", triggeredBy)
	}
	as.persistStateLocked()
	as.fireStatusChangeLocked()
	return true
}

// raiseProviderBillingHaltLocked pauses the whole fleet on the first stage a
// provider rejects for billing (#3769): every other issue on the account would
// meet the same rejection, so dispatching them only parks each in turn. Runs
// in flight are not aborted, and queued issues are skipped, not touched. When
// the fleet is already halted or not running, a later rejection parks only its
// own issue and leaves the first reason — the triggering issue — in place.
// Caller holds as.mu.
func (as *AutonomousScheduler) raiseProviderBillingHaltLocked(repo string, issue int, detail string) {
	if machineHalted(as.state) || as.state.Status != "running" {
		log.Printf("autonomous: %s#%d %s — fleet already %s; parking this issue only",
			repo, issue, TerminalKindProviderBilling, as.state.Status)
		return
	}
	provider := billingProvider(detail)
	reason := fmt.Sprintf("%s rejected %s#%d for billing — dispatch paused fleet-wide until resumed: %s",
		provider, repo, issue, providerBillingMessage(detail))
	if as.pauseFleetLocked(reason, haltTagProviderBilling) {
		log.Printf("autonomous: %s", reason)
		pausedAt := as.state.PausedAt
		as.dispatchAttention(func() { as.raiseProviderBillingHalt(provider, repo, issue, detail, pausedAt) })
	}
}

// raiseProviderKeyBillingHaltLocked pauses the repositories of the stored
// provider key a stage was rejected on for billing (#3925). Only that key is
// broken: repositories on the default login or another key keep dispatching,
// so the fleet's Status is never touched. The scheduler raises the key's card
// on the Go path. Caller holds as.mu.
func (as *AutonomousScheduler) raiseProviderKeyBillingHaltLocked(repo string, issue int, key completionProviderKey, detail string) {
	provider := key.Provider
	if provider == "" {
		provider = billingProvider(detail)
	}
	repos := providerKeyScopeRepos(key.Repos, repo)
	reason := fmt.Sprintf("%s rejected %s#%d for billing on stored key %s — dispatch paused for %s until resumed: %s",
		provider, repo, issue, key.Fingerprint, strings.Join(repos, ", "), providerBillingMessage(detail))
	for _, r := range repos {
		as.pauseRepoLocked(r, reason, haltTagProviderKey, issue, "")
	}
	log.Printf("autonomous: %s", reason)
}

// providerKeyGate returns the gate whose ledger holds the stored keys.
func (as *AutonomousScheduler) providerKeyGate() *providerKeyGate {
	if as.providerKeyGateOverride != nil {
		return as.providerKeyGateOverride
	}
	if as.scheduler == nil {
		return nil
	}
	return as.scheduler.providerKeyGateFor()
}

// providerKeyScopeRecoverable reports whether provider's machine-tier scope
// runs on_exhausted: fallback (#4232) or ask (#4245) — the modes that make a
// billing-rejected stored key recoverable instead of an operator park: the
// retry meets the key gate, which withholds the key and either lets the stage
// run on the subscription login or holds it for the operator. It reads the scope
// through the gate, the one source the grants themselves use, so a test's
// installed gate answers for it too.
func (as *AutonomousScheduler) providerKeyScopeRecoverable(provider string) (mode string, ok bool) {
	g := as.providerKeyGate()
	// A gate with no scope reader (a test's ledger-only override, or a
	// machine tier that declares nothing) cannot confirm the mode, and an
	// unconfirmed mode is not the recoverable one: park.
	if g == nil || g.scope == nil {
		return "", false
	}
	sc := g.scope(provider)
	if sc == nil {
		return "", false
	}
	return sc.Mode(), sc.Mode() != config.OnExhaustedHalt
}

// PauseRepo halts dispatch for ONE repository (#1148) without touching the
// fleet's Status. Every other repository in the workspace keeps dispatching;
// runs already in flight — in this repo or any other — are never aborted, the
// same contract the fleet-wide halt always had (it suppressed future fills
// only).
//
// It is the machine-raised halt for a terminal stage failure, so like the
// fleet latch it survives restarts (it is persisted state, not a status) and
// is released only by an explicit human action: ResumeRepo for this repo, or
// Resume for the whole fleet. Nothing auto-clears it.
//
// Re-pausing an already-paused repo REFRESHES the record rather than being a
// no-op: the second failure is the current reason the repo is stopped, and
// showing the operator the first one would be stale by construction.
//
// A blank repo is ignored on purpose. A dispatch whose repo identity is
// unknown cannot be scoped, and silently converting that into a fleet-wide
// halt is the behaviour this change exists to remove.
func (as *AutonomousScheduler) PauseRepo(repo, reason, triggeredBy string, issue int, stage string) bool {
	if as == nil || repo == "" {
		return false
	}
	as.mu.Lock()
	defer as.mu.Unlock()
	return as.pauseRepoLocked(repo, reason, triggeredBy, issue, stage)
}

// pauseRepoLocked is PauseRepo under a lock the caller already holds.
func (as *AutonomousScheduler) pauseRepoLocked(repo, reason, triggeredBy string, issue int, stage string) bool {
	if repo == "" || as.state == nil {
		return false
	}
	// #3444 parity: decline a slot-failure halt while a quota cooldown is in
	// force. The cooldown auto-clears; a halt waits for a human. Scoping the
	// halt to a repo does not make it correct to strand that repo over an
	// upstream quota miss.
	//
	// A repository the stored key covers is still dispatching (#4387), so its
	// own failures halt it as they do outside a cooldown.
	if triggeredBy == haltTagSlotFailure && as.state.QuotaCooldownUntil != "" {
		kind := as.latestFailureKindLocked(repo, issue)
		dispatching := as.planPauseLiftableLocked() && as.coveredInPauseLocked(repo) &&
			kind != TerminalKindRateLimitQuotaExhausted && kind != TerminalKindStreamIdleTimeout
		if until, err := time.Parse(time.RFC3339, as.state.QuotaCooldownUntil); err == nil && time.Now().UTC().Before(until) && !dispatching {
			log.Printf("autonomous: declining repo halt for %s — quota cooldown active until %s (%s)",
				repo, as.state.QuotaCooldownUntil, reason)
			return false
		}
	}
	// #3136: a run lost to host sleep is infrastructure. The extension's halt
	// policy skips it by kind; this is the Go side of the same decision, read
	// from the outcome onPipelineComplete already recorded.
	if triggeredBy == haltTagSlotFailure && as.latestFailureKindLocked(repo, issue) == TerminalKindHostSlept {
		log.Printf("autonomous: declining repo halt for %s — #%d lost its stage to host sleep (%s)", repo, issue, reason)
		return false
	}
	if as.state.PausedRepos == nil {
		as.state.PausedRepos = make(map[string]*RepoPauseRecord)
	}
	as.state.PausedRepos[repo] = &RepoPauseRecord{
		Repo:        repo,
		Reason:      reason,
		TriggeredBy: triggeredBy,
		PausedAt:    time.Now().UTC().Format(time.RFC3339),
		Issue:       issue,
		Stage:       stage,
	}
	log.Printf("autonomous: repo halt raised for %s (%s) — other repositories keep dispatching: %s",
		repo, triggeredBy, reason)
	as.persistStateLocked()
	return true
}

// ResumeRepo releases one repository's halt (#1148) and returns whether one
// was in force. It is the per-repo half of Resume: the same clearing of
// per-issue backoff and failure counts that an explicit operator resume
// performs, restricted to this repo's keys so a resume of acme/web cannot
// silently reset another repo's cooldowns.
func (as *AutonomousScheduler) ResumeRepo(repo string) bool {
	if as == nil || repo == "" {
		return false
	}
	as.mu.Lock()
	if as.state == nil || as.state.PausedRepos == nil {
		as.mu.Unlock()
		return false
	}
	if _, ok := as.state.PausedRepos[repo]; !ok {
		as.mu.Unlock()
		return false
	}
	delete(as.state.PausedRepos, repo)
	if len(as.state.PausedRepos) == 0 {
		as.state.PausedRepos = nil
	}
	prefix := repo + "#"
	for k := range as.perIssueFailureCount {
		if strings.HasPrefix(k, prefix) {
			delete(as.perIssueFailureCount, k)
		}
	}
	for k := range as.retryBackoff {
		if strings.HasPrefix(k, prefix) {
			delete(as.retryBackoff, k)
		}
	}
	for k := range as.conflictRestartCount {
		if strings.HasPrefix(k, prefix) {
			delete(as.conflictRestartCount, k)
		}
	}
	// A repo resume is an explicit operator act, so it releases this repo's
	// operator-held failures too (#1486) — otherwise "resume this repo" leaves
	// its not-pipeline-actionable parks excluded from dispatch forever.
	as.releaseOperatorHoldsLocked(repo)
	as.persistStateLocked()
	as.mu.Unlock()
	log.Printf("autonomous: repo halt released for %s", repo)
	// The halt is over, so its card must go with it — same contract as the
	// fleet resume. Dispatched because a card's Retry reaches this under the
	// store lock (#2750); there it queues behind Resolve, finds the card already
	// resolved, and leaves it that way.
	as.dispatchAttention(as.reconcileTerminalFailureCards)
	select {
	case as.rescanCh <- struct{}{}:
	default:
	}
	return true
}

// RepoPaused reports whether dispatch is halted for this repository.
func (as *AutonomousScheduler) RepoPaused(repo string) bool {
	if as == nil || repo == "" {
		return false
	}
	as.mu.Lock()
	defer as.mu.Unlock()
	return repoPaused(as.state, repo)
}

// PausedReposSnapshot returns the current repo halts, sorted by repo, for the
// IPC status payload. A paused repo the UI cannot see is a paused repo that
// gets forgotten, which is the failure mode the per-repo scope would otherwise
// introduce — so this is not optional plumbing.
func (as *AutonomousScheduler) PausedReposSnapshot() []RepoPauseRecord {
	if as == nil {
		return nil
	}
	as.mu.Lock()
	defer as.mu.Unlock()
	return pausedReposSnapshot(as.state)
}

func pausedReposSnapshot(st *AutonomousState) []RepoPauseRecord {
	if st == nil || len(st.PausedRepos) == 0 {
		return nil
	}
	out := make([]RepoPauseRecord, 0, len(st.PausedRepos))
	for _, rec := range st.PausedRepos {
		if rec == nil {
			continue
		}
		out = append(out, *rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Repo < out[j].Repo })
	return out
}

// repoPaused is the single predicate for "this repository is halted".
func repoPaused(st *AutonomousState, repo string) bool {
	if st == nil || repo == "" || st.PausedRepos == nil {
		return false
	}
	_, ok := st.PausedRepos[repo]
	return ok
}

// anyRepoHaltedOnSlotFailure reports whether ANY repository is halted by the
// slot-failure trigger. It is the repo-scoped companion to
// haltedOnSlotFailure, and the two are OR'd wherever the question is "is a
// human still owed a triage decision about a terminal failure?" — the
// standing terminal-failure cards and the fleet-idle suppression. Without it,
// scoping the halt would have silently retracted the very card that names the
// failure.
func anyRepoHaltedOnSlotFailure(st *AutonomousState) bool {
	if st == nil {
		return false
	}
	for _, rec := range st.PausedRepos {
		if rec != nil && rec.TriggeredBy == haltTagSlotFailure {
			return true
		}
	}
	return false
}

// Resume transitions from paused or safety_tripped back to running state.
// When resuming from safety_tripped, the circuit breaker and rate limiter are
// reset so the scheduler can dispatch new items immediately.
// Per-issue backoff and failure counts are also cleared so that all issues
// are eligible for immediate retry on user-initiated resume.
//
// Resume is also the ONLY clearer of the machine-halt latch (#405), so it
// acts whenever one is in force regardless of the current Status: an exit
// path may have written "cancelled"/"stopped" over a halted fleet, and the
// operator answering the card must still release it.
func (as *AutonomousScheduler) Resume() {
	as.mu.Lock()
	defer as.mu.Unlock()
	// A repo-scoped halt (#1148) leaves Status "running", so a status-keyed
	// guard would make the fleet-wide Resume a silent no-op over it — the
	// operator clicks Resume, the badge already says running, and acme/web
	// stays halted forever. Resume means "go again", everywhere.
	if as.state.Status == "paused" || as.state.Status == "safety_tripped" || machineHalted(as.state) ||
		len(as.state.PausedRepos) > 0 {
		as.state.Status = "running"
		as.state.PausedRepos = nil
		// Clear the halt latch and the pause provenance together — one
		// clearer, so nothing can read as half-halted afterwards.
		clearMachineHaltLocked(as.state)
		// Reset safety rails so the circuit breaker doesn't immediately re-trip
		// when the user explicitly chooses to resume after a safety trip.
		if as.safetyRails != nil {
			as.safetyRails.Reset()
		}
		// The halt is over, so its card must go with it — otherwise the fleet is
		// running while the Action Center still says it is stopped. Dispatched:
		// as.mu is held here, and on a verb path the store lock is too (#2750).
		as.dispatchAttention(as.resolveSafetyRailTrip)
		as.dispatchAttention(as.resolveProviderBillingHalt)
		// #3605 bullet C: clearing the cascading-failure breaker is gated on
		// explicit user Resume — never on an automatic / self-clear path. We
		// land here only from operator action, so reset is appropriate.
		if as.cascadeTracker != nil {
			as.cascadeTracker.Reset()
		}
		// Clear per-issue backoff and conflict restart counts so the user's
		// explicit resume bypasses all cooldowns.
		as.perIssueFailureCount = make(map[string]int)
		as.retryBackoff = make(map[string]retryPlan)
		as.conflictRestartCount = make(map[string]int)
		as.refinementCooldown = make(map[string]time.Time)
		as.refinementFailures = make(map[string]int)
		// Re-arm the log-once latches with the counters they belong to. Resetting
		// refinementFailures without this is an asymmetric lifetime: the retry
		// counter starts again but the notification does not, so the SECOND
		// exhaustion of the same issue is completely silent — a stall with no
		// signal, which is the failure the exhaustion card exists to prevent.
		as.refinementWarned = make(map[string]bool)
		as.refinementLabelCheck = make(map[string]refinementLabelVerdict)
		// Resume is the explicit operator act that HoldOperatorResume waits for
		// (#1486): release every not-pipeline-actionable park so the next
		// reconcile re-admits it. Architecture-approval holds are untouched —
		// see releaseOperatorHoldsLocked.
		as.releaseOperatorHoldsLocked("")
		as.persistStateLocked()
		as.fireStatusChangeLocked()
		// Trigger an immediate re-scan
		select {
		case as.rescanCh <- struct{}{}:
		default:
		}
	}
}

// ResumeUnlessMachineHalted is the resume step of the Start action (the IPC
// `autonomous.start` handler). It Resume()s everything Start has always
// resumed, EXCEPT a latched machine halt, which it leaves in force —
// returning false so the caller can say so.
//
// Start and Resume were the same button for a halt (#405): after a crash,
// loadState's paused->stopped downgrade left Start as the only reachable path,
// and Start called Resume() unconditionally. An operator restarting a wedged
// backend and clicking Start therefore cleared a human gate they never
// answered — the blocking_fleet card that named the terminal failure retracted
// on the first cycle. Splitting them makes Resume the one explicit action that
// clears a halt (which is also what the card's own Retry/Park options invoke),
// and leaves Start meaning only "bring the scheduler process back up".
//
// It keys on the latch, not Status, so it holds for every halt shape: a
// slot-failure pause, a safety-rail trip, and any of them after a shutdown
// rewrote Status on the way out.
//
// Returns true when the scheduler was resumed (or when there was nothing to
// resume — Resume() is a no-op on stopped/complete, exactly as before).
func (as *AutonomousScheduler) ResumeUnlessMachineHalted() bool {
	as.mu.Lock()
	halted := machineHalted(as.state)
	tag, reason := "", as.state.PauseReason
	if halted {
		tag = as.state.MachineHalt.Tag
	}
	as.mu.Unlock()
	if halted {
		log.Printf("autonomous: start declined to resume a machine-raised halt (%s) — resolve the card or Resume explicitly: %s", tag, reason)
		return false
	}
	as.Resume()
	return true
}

// ClearMachineHalt releases a latched machine halt in a workspace with no
// live scheduler — the offline half of `nightgauge autonomous resume`, used
// when no daemon is reachable to take an IPC autonomous.resume.
//
// It goes through clearMachineHaltLocked, the same single clearer Resume()
// uses, so the offline path cannot drift into a second definition of "the
// halt is released". Status lands on "stopped" rather than "running": no
// process is dispatching, and claiming otherwise is exactly the stale-status
// lie #274's PID liveness check exists to catch. The next `autonomous run` /
// daemon start comes up clean.
//
// Returns the record that was cleared, or nil when nothing was latched.
func ClearMachineHalt(workspaceRoot string) (*MachineHaltRecord, error) {
	if workspaceRoot == "" {
		return nil, fmt.Errorf("workspace root is required")
	}
	p, err := AutonomousStatePath(workspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve state: %w", err)
	}
	data, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read state: %w", err)
	}
	var st AutonomousState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("parse state: %w", err)
	}
	if !machineHalted(&st) {
		return nil, nil
	}
	cleared := *st.MachineHalt
	clearMachineHaltLocked(&st)
	st.Status = "stopped"
	// Reuse the scheduler's own atomic writer rather than re-implementing
	// temp+rename here; `as` is local and never published.
	as := &AutonomousScheduler{workspaceRoot: workspaceRoot, state: &st}
	as.persistStateLocked()
	return &cleared, nil
}

// ClearIssueFailuresOffline clears per-issue lifetime failure counters in a
// workspace with no live scheduler — the offline half of
// `nightgauge autonomous clear-failures`, mirroring what ClearMachineHalt is
// to `autonomous resume`. key is "owner/repo#number" for one issue, or "" for
// every issue.
//
// It loads state.json into a throwaway scheduler and calls the SAME
// ClearIssueFailures method the IPC handler calls, so "the failures are
// cleared" has exactly one definition: the operator-hold release, the
// quarantine record, the session backoff and the counter itself all move
// together whether or not a daemon happens to be up. The throwaway scheduler
// has no safety rails, so the circuit-breaker flag is reported false — there
// is no live breaker to report on.
//
// Returns (cleared, found). found is false when the workspace has no
// autonomous state file at all, which is a different answer from "nothing to
// clear" and the caller renders it differently.
func ClearIssueFailuresOffline(workspaceRoot, key string) (cleared int, found bool, err error) {
	if workspaceRoot == "" {
		return 0, false, fmt.Errorf("workspace root is required")
	}
	p, err := AutonomousStatePath(workspaceRoot)
	if err != nil {
		return 0, false, fmt.Errorf("resolve state: %w", err)
	}
	data, readErr := os.ReadFile(p)
	if os.IsNotExist(readErr) {
		return 0, false, nil
	}
	if readErr != nil {
		return 0, false, fmt.Errorf("read state: %w", readErr)
	}
	var st AutonomousState
	if unmarshalErr := json.Unmarshal(data, &st); unmarshalErr != nil {
		return 0, false, fmt.Errorf("parse state: %w", unmarshalErr)
	}
	as := &AutonomousScheduler{workspaceRoot: workspaceRoot, state: &st}
	cleared, _ = as.ClearIssueFailures(key)
	return cleared, true, nil
}

// ClearQuotaCooldownOffline clears the global quota cooldown in the
// workspace's state file when no daemon is running, through the same
// ClearQuotaCooldown a live scheduler uses. Returns (cleared, previousUntil,
// found); found is false when the workspace has no autonomous state file.
// Issue #2551.
func ClearQuotaCooldownOffline(workspaceRoot string) (cleared bool, previousUntil string, found bool, err error) {
	if workspaceRoot == "" {
		return false, "", false, fmt.Errorf("workspace root is required")
	}
	p, err := AutonomousStatePath(workspaceRoot)
	if err != nil {
		return false, "", false, fmt.Errorf("resolve state: %w", err)
	}
	data, readErr := os.ReadFile(p)
	if os.IsNotExist(readErr) {
		return false, "", false, nil
	}
	if readErr != nil {
		return false, "", false, fmt.Errorf("read state: %w", readErr)
	}
	var st AutonomousState
	if unmarshalErr := json.Unmarshal(data, &st); unmarshalErr != nil {
		return false, "", false, fmt.Errorf("parse state: %w", unmarshalErr)
	}
	as := &AutonomousScheduler{workspaceRoot: workspaceRoot, state: &st}
	cleared, previousUntil = as.ClearQuotaCooldown()
	return cleared, previousUntil, true, nil
}

// ClearQuotaCooldown unconditionally removes the global Anthropic-quota
// cooldown so the next runCycle dispatches without waiting for the recorded
// deadline. Returns (cleared, previousUntil) — cleared=false when no cooldown
// was active (no-op clear), previousUntil carries the deadline that was in
// effect immediately before the clear (empty when none).
//
// Manual escape hatch for the user when the cooldown is stale (Anthropic
// quota proven recovered, false-positive resetsAt parse, etc.) or when the
// user explicitly wants to start dispatching despite the recorded backoff.
// Persists immediately so the cleared state survives a backend restart.
// Issue #3446.
func (as *AutonomousScheduler) ClearQuotaCooldown() (bool, string) {
	as.mu.Lock()
	defer as.mu.Unlock()
	previous := as.state.QuotaCooldownUntil
	if previous == "" {
		return false, ""
	}
	as.clearCooldownLocked()
	as.persistStateLocked()
	return true, previous
}

// QuotaCooldownSnapshot returns a read-only view of the global dispatch
// cooldown that suspends new pipeline runs while an upstream quota is
// known-exhausted. The same QuotaCooldownUntil field backs both the Anthropic
// 5-hour bucket cooldown (applyQuotaCooldownLocked) and the GitHub API quota
// cooldown (applyGitHubQuotaCooldownLocked), so a single source-agnostic read
// tells a caller whether dispatch is currently suspended for quota reasons.
//
// Unlike quotaCooldownActiveLocked, this accessor is side-effect free — it does
// NOT clear stale/expired state — so it is safe to call from a read-only IPC
// handler. The returned active flag reports whether the recorded deadline is
// still in the future at call time (a malformed deadline reads as inactive).
//
// Issue #3909 — the workflow quota bridge consumes this so a large fan-out can
// distinguish a genuine quota cooldown from a transient status=allowed stall.
func (as *AutonomousScheduler) QuotaCooldownSnapshot() (until, reason string, active bool) {
	as.mu.Lock()
	defer as.mu.Unlock()
	until = as.state.QuotaCooldownUntil
	reason = as.state.QuotaCooldownReason
	if until == "" {
		return "", reason, false
	}
	deadline, err := time.Parse(time.RFC3339, until)
	if err != nil {
		return until, reason, false
	}
	return until, reason, time.Now().Before(deadline)
}

// releaseOperatorHoldsLocked drops the Failed entries held for an explicit
// operator act (HoldOperatorResume: by terminal kind, or recorded at a retry
// cap — FailedItem.hold), so the next graph
// reconcile re-admits them and the candidate filter stops excluding them.
// `scope` is "" for the whole fleet, a "owner/repo" prefix for one repo, or an
// exact "owner/repo#number" key for one issue. Returns the keys released.
//
// It releases ONLY HoldOperatorResume. HoldArchitectureApproval is left in
// place on purpose: an operator resume means "go again", not "I have reviewed
// this architecture", and the gate would re-halt the run anyway — at the price
// of the planning lap that #1486 exists to stop. That grant has exactly two
// forms, the label and the approval file, and neither is a side effect of
// pressing Resume.
//
// Caller MUST hold as.mu.
func (as *AutonomousScheduler) releaseOperatorHoldsLocked(scope string) []string {
	if as.state == nil || len(as.state.Failed) == 0 {
		return nil
	}
	var released []string
	kept := make([]FailedItem, 0, len(as.state.Failed))
	for _, f := range as.state.Failed {
		key := fmt.Sprintf("%s#%d", f.Repo, f.Number)
		inScope := scope == "" || key == scope || f.Repo == scope
		if inScope && f.hold() == HoldOperatorResume {
			released = append(released, key)
			log.Printf("autonomous: released %s — operator resume clears the %q hold", key, f.Kind)
			if f.Kind == TerminalKindReviewCapReached {
				repo, number := f.Repo, f.Number
				as.dispatchAttention(func() { as.retractReviewCap(repo, number) })
			}
			if f.Kind == TerminalKindResumeNoOp {
				repo, number := f.Repo, f.Number
				as.dispatchAttention(func() { as.retractResumeNoOp(repo, number) })
			}
			continue
		}
		kept = append(kept, f)
	}
	if len(released) == 0 {
		return nil
	}
	as.state.Failed = kept
	return released
}

// refundLifetimeFailuresLocked un-charges one lifetime failure per key in
// keys, which may repeat — a single issue that failed twice inside the
// cascade window is refunded twice. Returns the number of refunds applied.
//
// It exists because the lifetime counter is written at the moment of failure,
// before anything knows whether the failures around it share a cause (#1487).
// The cascade breaker is the first place that verdict is available, and by
// then the earlier failures in its window have already been charged; a rule
// that only skipped the increment for the failure that happened to trip the
// breaker would still leave the first two issues at the cap. The refund is
// the cleanest of the three options: deferring every increment until the
// window closes would make the cap unenforceable during the window, and
// tagging increments as provisional would put a second, parallel counter in
// state.json for the same fact.
//
// A key at zero is deleted rather than left at zero, and a key that drops
// back below the cap loses its quarantine record with it — the record is a
// note about why an issue was skipped, and the skip itself is re-derived
// from the counter on every dispatch pass, so a stale record would report a
// quarantine that no longer exists.
//
// Caller MUST hold as.mu.
func (as *AutonomousScheduler) refundLifetimeFailuresLocked(keys []string) int {
	if as.state == nil || len(as.state.LifetimeIssueFailures) == 0 {
		return 0
	}
	refunded := 0
	for _, key := range keys {
		n, ok := as.state.LifetimeIssueFailures[key]
		if !ok || n <= 0 {
			continue
		}
		n--
		refunded++
		if n == 0 {
			delete(as.state.LifetimeIssueFailures, key)
		} else {
			as.state.LifetimeIssueFailures[key] = n
		}
		if n < MaxLifetimeFailuresPerIssue && as.state.QuarantinedIssues != nil {
			delete(as.state.QuarantinedIssues, key)
		}
		log.Printf("autonomous: refunded a lifetime failure for %s — the cascade window is one product fault (now %d/%d)",
			key, n, MaxLifetimeFailuresPerIssue)
	}
	return refunded
}

// ClearIssueFailures resets the lifetime failure counter for a single issue
// (or all issues if key == ""). Used by the IPC handler that the VSCode UI
// invokes when the user manually triages a chronically-failing issue. Returns
// the number of issues whose counters were cleared, plus whether the
// fleet-wide circuit breaker (SafetyRails.ConsecutiveFailures) is still
// tripped.
//
// #3020 — without this, the per-issue terminal-failure cap would permanently
// lock out a fixed issue with no escape hatch short of editing state.json.
//
// This deliberately does NOT touch SafetyRails.ConsecutiveFailures — the
// per-issue lifetime cap and the fleet-wide circuit breaker are separate
// breakers for separate failure modes (a single chronically-failing issue vs.
// a cascade across the fleet), and the circuit breaker already has its own
// explicit reset path (SafetyRails.Reset(), wired to autonomousResume). #150.
func (as *AutonomousScheduler) ClearIssueFailures(key string) (cleared int, circuitBreakerTripped bool) {
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.safetyRails != nil {
		circuitBreakerTripped = as.safetyRails.IsTripped()
	}
	// Released FIRST, and before the LifetimeIssueFailures early returns below
	// (#1486). A HoldOperatorResume kind — not_pipeline_actionable — never
	// increments the lifetime counter, so its key is absent from that map and
	// every return path below would leave the hold in place. Clearing an
	// issue's failures IS the explicit operator act the hold waits for.
	released := as.releaseOperatorHoldsLocked(key)
	// A base failure the operator retries from the parked card (#3979) is
	// re-admitted by the in-review reconcile, which reads this flag.
	if as.markRetryMergeLocked(key) {
		as.persistStateLocked()
	}
	// Every other parked kind is re-admitted through the same reconcile
	// (#4289), which reads RetryInReview.
	if as.markRetryInReviewLocked(key) {
		as.persistStateLocked()
	}
	// An issue is counted once whether it was carrying a lifetime counter, a
	// hold, or both — `cleared` is a count of issues, not of records.
	countReleasedOutside := func(lifetime map[string]int) int {
		n := 0
		for _, k := range released {
			if _, ok := lifetime[k]; !ok {
				n++
			}
		}
		return n
	}
	if as.state.LifetimeIssueFailures == nil {
		if len(released) > 0 {
			as.persistStateLocked()
		}
		return len(released), circuitBreakerTripped
	}
	if key == "" {
		n := len(as.state.LifetimeIssueFailures) + countReleasedOutside(as.state.LifetimeIssueFailures)
		as.state.LifetimeIssueFailures = make(map[string]int)
		as.state.QuarantinedIssues = nil
		as.persistStateLocked()
		return n, circuitBreakerTripped
	}
	if _, ok := as.state.LifetimeIssueFailures[key]; !ok {
		if len(released) > 0 {
			as.persistStateLocked()
		}
		return len(released), circuitBreakerTripped
	}
	delete(as.state.LifetimeIssueFailures, key)
	if as.state.QuarantinedIssues != nil {
		delete(as.state.QuarantinedIssues, key)
	}
	// Also clear any session-level backoff so the cleared issue can dispatch
	// immediately on the next scan.
	if as.perIssueFailureCount != nil {
		delete(as.perIssueFailureCount, key)
	}
	if as.retryBackoff != nil {
		delete(as.retryBackoff, key)
	}
	as.persistStateLocked()
	return 1, circuitBreakerTripped
}

// logIncompleteGraph logs a WARNING when the graph's dropped item count exceeds
// graphIncompleteThreshold, indicating that scheduling decisions may be based on
// an incomplete view of the board.
func logIncompleteGraph(graph *depgraph.Graph) {
	if graph.Stats.DroppedItemsCount <= 0 {
		return
	}
	totalFetched := len(graph.Nodes) + graph.Stats.DroppedItemsCount
	if totalFetched == 0 {
		return
	}
	dropPct := float64(graph.Stats.DroppedItemsCount) / float64(totalFetched)
	if dropPct >= graphIncompleteThreshold {
		log.Printf("autonomous: WARNING graph is incomplete — %d items dropped (%.1f%% of %d fetched); scheduling decisions may be incorrect",
			graph.Stats.DroppedItemsCount, dropPct*100, totalFetched)
	}
}

// issueBackoffDuration returns the backoff delay for the Nth failure of an
// issue. The schedule doubles each failure, capped at 30 minutes:
//
//	1 failure → 2 min, 2 → 4 min, 3 → 8 min, 4 → 16 min, 5+ → 30 min
func issueBackoffDuration(failureCount int) time.Duration {
	if failureCount <= 0 {
		return 0
	}
	minutes := 1 << failureCount // 2, 4, 8, 16, 32 ...
	if minutes > 30 {
		minutes = 30
	}
	return time.Duration(minutes) * time.Minute
}

// Status returns a snapshot of the current autonomous scheduler state.
func (as *AutonomousScheduler) Status() AutonomousState {
	// Read before as.mu is taken: the ledger is under the Scheduler's own
	// lock, and holding both at once would order the two locks here.
	var endpointSlots *EndpointSlotsStatus
	if as.scheduler != nil {
		if slots := as.scheduler.EndpointSlots(); len(slots.Endpoints) > 0 || len(slots.Waiting) > 0 {
			endpointSlots = &slots
		}
	}
	as.mu.Lock()
	defer as.mu.Unlock()
	// Return a deep copy
	snapshot := *as.state
	snapshot.Running = make([]RunningItem, len(as.state.Running))
	copy(snapshot.Running, as.state.Running)
	snapshot.Completed = make([]CompletedItem, len(as.state.Completed))
	copy(snapshot.Completed, as.state.Completed)
	snapshot.Failed = make([]FailedItem, len(as.state.Failed))
	copy(snapshot.Failed, as.state.Failed)
	snapshot.QuotaCooldownCoveredRepos = append([]string(nil), as.state.QuotaCooldownCoveredRepos...)
	// Deep copy refinement state
	snapshot.RefinementRunning = make([]RefinementItem, len(as.state.RefinementRunning))
	copy(snapshot.RefinementRunning, as.state.RefinementRunning)
	snapshot.RefinementCompleted = make([]RefinementItem, len(as.state.RefinementCompleted))
	copy(snapshot.RefinementCompleted, as.state.RefinementCompleted)
	snapshot.RefinementFailed = make([]RefinementItem, len(as.state.RefinementFailed))
	copy(snapshot.RefinementFailed, as.state.RefinementFailed)
	// #1148: deep-copy the repo halts. A shallow struct copy aliases the map,
	// so a caller holding a "snapshot" would see later PauseRepo/ResumeRepo
	// writes — and race with them.
	if len(as.state.PausedRepos) > 0 {
		snapshot.PausedRepos = make(map[string]*RepoPauseRecord, len(as.state.PausedRepos))
		for k, v := range as.state.PausedRepos {
			if v == nil {
				continue
			}
			rec := *v
			snapshot.PausedRepos[k] = &rec
		}
	}
	// Include latest safety state
	if as.safetyRails != nil {
		safetySnap := as.safetyRails.State()
		snapshot.Safety = &safetySnap
	}
	// Live, and stamped on the SNAPSHOT only — as.state must never carry it,
	// or persistStateLocked would write a count that is meaningless the
	// moment the file is closed (#489). Board ops only: the total tracked
	// count includes the refinement loop, so reporting it here would tell an
	// operator board mutations are pending whenever autonomous is running.
	snapshot.BoardRecoveryInFlight = as.BoardRecoveryInFlight()
	snapshot.EndpointSlots = endpointSlots
	sa := as.sleepAssertionHandle().Status()
	snapshot.SleepAssertion = &sa
	return snapshot
}

// sleepAssertionHandle returns the scheduler's sleep assertion, building it on
// first use.
func (as *AutonomousScheduler) sleepAssertionHandle() *SleepAssertion {
	as.sleepAssertionOnce.Do(func() {
		if as.sleepAssertion == nil {
			as.sleepAssertion = NewSleepAssertion()
		}
	})
	return as.sleepAssertion
}

// rateLimitPressureWindow is the rolling window (in cycles) over which
// RateLimitPressureActive is evaluated. rateLimitPressureThreshold is the
// fraction of that window that must have ended in a
// "github-rate-limit-headroom" rejection for pressure to be considered
// active (#172). Named consts so the single-blip-does-not-trip behavior is
// unit-tested and deliberate.
const rateLimitPressureWindow = 20
const rateLimitPressureThreshold = 0.25

// runCycleWithCostTracking wraps runCycle with per-cycle GraphQL cost
// measurement (#172). It snapshots the shared rate-limit tracker's
// `remaining` immediately before and after the cycle — this is free (no
// GraphQL call; the tracker is populated from response headers) — and feeds
// the diff into an EWMA (AvgCycleGraphQLCost) that rateAwareCadence() uses to
// project consumption at the current cadence.
//
// A window reset happening mid-cycle makes `remaining` increase, which would
// read as negative cost; that sample is discarded rather than corrupting the
// average. Cost measurement wraps the call site (not runCycle itself)
// because runCycle has many early-return paths (quota cooldown, no slots,
// safety trip) — measuring at the single caller-side entry/exit avoids
// having to thread the snapshot through every one of them.
func (as *AutonomousScheduler) runCycleWithCostTracking(ctx context.Context) {
	before, _, _, beforeOK := as.gitHubQuotaSnapshot()

	as.runCycle(ctx)

	after, _, _, afterOK := as.gitHubQuotaSnapshot()

	if beforeOK && afterOK {
		cost := before - after
		if cost >= 0 {
			as.mu.Lock()
			as.state.LastCycleGraphQLCost = cost
			if as.state.AvgCycleGraphQLCost <= 0 {
				as.state.AvgCycleGraphQLCost = float64(cost)
			} else {
				as.state.AvgCycleGraphQLCost = graphQLCostEWMAAlpha*float64(cost) +
					(1-graphQLCostEWMAAlpha)*as.state.AvgCycleGraphQLCost
			}
			as.mu.Unlock()
		}
	}

	as.updateRateLimitPressure()
}

// updateRateLimitPressure recomputes RateLimitPressureActive from the
// rolling window of per-cycle "github-rate-limit-headroom" rejections
// (#172, ADR-002). Logs only on the true/false transition edge so it reads
// as an event, not per-cycle noise.
func (as *AutonomousScheduler) updateRateLimitPressure() {
	as.mu.Lock()
	rejected := as.state.LastRejectionReasons["github-rate-limit-headroom"] > 0
	as.state.rejectionWindow = append(as.state.rejectionWindow, rejected)
	if len(as.state.rejectionWindow) > rateLimitPressureWindow {
		as.state.rejectionWindow = as.state.rejectionWindow[len(as.state.rejectionWindow)-rateLimitPressureWindow:]
	}
	count := 0
	for _, r := range as.state.rejectionWindow {
		if r {
			count++
		}
	}
	fraction := float64(count) / float64(len(as.state.rejectionWindow))
	wasActive := as.state.RateLimitPressureActive
	nowActive := fraction >= rateLimitPressureThreshold
	as.state.RateLimitPressureActive = nowActive
	as.mu.Unlock()

	if nowActive && !wasActive {
		log.Printf("autonomous: RateLimitPressureActive=true — github-rate-limit-headroom rejected %d/%d recent cycles (>= %.0f%% threshold)",
			count, len(as.state.rejectionWindow), rateLimitPressureThreshold*100)
	} else if wasActive && !nowActive {
		log.Printf("autonomous: RateLimitPressureActive=false — github-rate-limit-headroom rejections dropped below threshold")
	}
}

// runCycle performs one scan-prioritize-dispatch cycle.
func (as *AutonomousScheduler) runCycle(ctx context.Context) {
	as.mu.Lock()
	if as.state.Status != "running" {
		as.mu.Unlock()
		return // paused or terminal state
	}
	as.mu.Unlock()
	// Items orphan recovery kept or held are retried before dispatch (#3555).
	as.retryHeldRecovery(ctx)
	as.checkKeyHoldsForCycle()
	as.mu.Lock()
	if as.state.Status != "running" {
		as.mu.Unlock()
		return
	}
	// #3431: global Anthropic-quota cooldown gate. When the upstream
	// 5-hour rate-limit bucket is known-exhausted, suspend ALL dispatches
	// until the bucket resets. This is the missing global-half of #3386 /
	// #3425 — the per-issue 1-hour backoff in #3398 protected only the
	// failing issue while letting other Ready items continue feeding work
	// into the same exhausted quota and burning $2-14 of front-loaded
	// cache_creation tokens per dead session.
	//
	// #4387: a pause that only a plan rejection holds does not stop the
	// repositories the stored key covers. The check reads the keychain and
	// files, so it runs outside the lock.
	active, deadline := as.quotaCooldownActiveLocked()
	if active && as.planPauseLiftableLocked() {
		repos := as.repoNamesLocked()
		as.mu.Unlock()
		view := as.scheduler.planPauseSurvey(ctx, repos)
		covered := view.covered
		// #4425: asks what the pause's start could not, such as after a restart
		// or when the plan reading arrived later.
		as.scheduler.raisePlanPauseChoice(view)
		as.mu.Lock()
		if as.state.Status != "running" {
			as.mu.Unlock()
			return
		}
		if active, deadline = as.quotaCooldownActiveLocked(); !active || !as.planPauseLiftableLocked() {
			covered = nil
		}
		as.state.QuotaCooldownCoveredRepos = covered
	} else {
		as.state.QuotaCooldownCoveredRepos = nil
	}
	if active && len(as.state.QuotaCooldownCoveredRepos) > 0 {
		as.state.LastRejectionReasons = nil // the last cycle may have been suppressed
		log.Printf("autonomous: plan pause active until %s — only %s dispatch, on the stored key",
			deadline.UTC().Format(time.RFC3339), strings.Join(as.state.QuotaCooldownCoveredRepos, ", "))
	} else if active {
		as.state.LastScanAt = time.Now().UTC().Format(time.RFC3339)
		reason := as.state.QuotaCooldownReason
		// #3446: Surface the cooldown as a rejection reason so TS-side
		// consumers (status bar, output channel) can render "Autonomous:
		// cooldown until …" without polling additional state. Recorded on
		// every cooldown-blocked cycle so the user sees activity rather
		// than a silent idle.
		as.state.LastRejectionReasons = map[string]int{
			rejectionQuotaCooldown: 1,
		}
		as.state.LastCandidateCount = 0
		as.mu.Unlock()
		log.Printf("autonomous: skipping dispatch — quota cooldown active until %s (%.0fs remaining): %s",
			deadline.UTC().Format(time.RFC3339),
			time.Until(deadline).Seconds(), reason)
		as.persistState()
		if as.onCycleComplete != nil {
			as.onCycleComplete()
		}
		return
	}

	// #3896: GitHub API quota headroom gate. The pipeline-start preflight
	// refuses to launch a run when the GitHub REST/GraphQL bucket is below
	// MIN_RATE_LIMIT_HEADROOM, which — pre-fix — burned the issue at
	// pipeline-start (observed: acmeapp #15/#41 dispatched at 8/5000). Catch
	// it HERE instead: when the bucket (read for free from the shared tracker)
	// is known-low, set a global cooldown until the bucket resets and defer.
	// The existing quotaCooldownActiveLocked gate above then suspends dispatch
	// until reset — no pipeline is started, so no issue is failed. An UNKNOWN
	// reading (tracker empty / no observation yet) never blocks.
	// A low reading only blocks while it is still CURRENT — i.e. its reset
	// window has not already elapsed. A low `remaining` whose `resetAt` is in
	// the past is stale (the hourly bucket has since refilled) and must not
	// gate, or the scheduler could defer in a 1-minute loop on an old reading
	// that no gh call has refreshed because the defer itself suppresses the
	// graph build that would refresh it.
	if remaining, limit, resetAt, ok := as.gitHubQuotaSnapshot(); ok && remaining >= 0 &&
		remaining < minGitHubQuotaHeadroom && time.Now().Before(resetAt) {
		as.state.LastScanAt = time.Now().UTC().Format(time.RFC3339)
		as.state.LastRejectionReasons = map[string]int{"github-quota-low": 1}
		as.state.LastCandidateCount = 0
		as.applyGitHubQuotaCooldownLocked(resetAt,
			fmt.Sprintf("%d/%d remaining, need ≥%d", remaining, limit, minGitHubQuotaHeadroom))
		as.mu.Unlock()
		log.Printf("autonomous: skipping dispatch — GitHub API quota low (%d remaining, need ≥%d), cooldown until %s",
			remaining, minGitHubQuotaHeadroom, resetAt.UTC().Format(time.RFC3339))
		as.persistState()
		if as.onCycleComplete != nil {
			as.onCycleComplete()
		}
		return
	}

	as.state.CyclesRun++
	as.state.LastScanAt = time.Now().UTC().Format(time.RFC3339)
	as.mu.Unlock()

	// 0. (#656) Board-wide epic-rollup backstop. Paced internally to
	// epicRollupReconcileInterval (30m), NOT to the cycle cadence — see the
	// constant's doc comment for the cost argument.
	//
	// Deliberately ABOVE the slot gate and the graph build, and both are
	// load-bearing:
	//
	//   - The slot gate below returns early whenever the fleet is saturated.
	//     Rollup convergence must not be conditional on free pipeline slots;
	//     a busy fleet is exactly when hand-merged PRs accumulate unrolled-up.
	//     This sweep needs no slot — it dispatches nothing.
	//   - It needs no graph either (it sweeps a BOARD by owner/project), and
	//     running it first means the fresh graph built immediately below
	//     observes the repaired board rather than issues this sweep is about
	//     to close.
	//
	// It stays BELOW the two quota gates above, which are the real budget
	// authority: a board-wide sweep is exactly the kind of call that must not
	// run while the GraphQL bucket is known-low.
	//
	// The PR-recheck sweep (#2607) is dispatched here under the same placement
	// argument. It runs detached, because its reads and reverts carry the
	// board-recovery deadline, and on a recovered merge it zeroes the rollup
	// pace so the next rollup sweep brings every configured board to Done.
	as.startPRRecheckSweep()
	as.reconcileEpicRollup(ctx)

	// 0b. (#885) Baseline-deferral promote sweep. Same placement argument as
	// the rollup backstop above and for the same reasons: it dispatches
	// nothing so it must not be conditional on free slots (a saturated fleet
	// is exactly when a deferred item waits longest), it needs no graph, and
	// it stays BELOW the quota gates because it makes forge calls.
	//
	// Paced internally to baselineDeferralSweepInterval, NOT to the cycle
	// cadence. Its sibling `blocked_dependency` is resumed inline in the
	// triage passes below because that decision is free and in-memory; this
	// one asks GitHub about workflow history and cannot ride a 30s tick.
	as.sweepBaselineDeferrals(ctx)

	// 0c. (#992) Finalize due post-merge survival records.
	//
	// Placed here, above the slot gate, for the same reason the rollup backstop
	// at 0a was hoisted: it DISPATCHES NOTHING, and a saturated fleet is exactly
	// when merges pile up waiting to be observed. That argument was written down
	// for the rollup and never applied to this sweep, which sat below the gate
	// and behind `graphWasFresh` as well — three independent conditions, all of
	// which had to hold at once for a verdict to be finalized.
	//
	// The consequence was not a delay. Records aging past 2 × window fold to
	// `unobserved`, which is worthless as evidence, so lateness DESTROYS
	// verdicts rather than postponing them. This workspace accumulated 51 due
	// records, the oldest a month past its window, while the writer ran on every
	// pipeline run and the reader had not run since the loop stopped.
	//
	// Paced internally to survivalSweepInterval rather than riding the graph
	// TTL, so its cadence is its own and does not change when graph pacing does.
	as.sweepSurvivalRecords(ctx)

	// 1. Gate on slot availability BEFORE building the graph.
	// Building the graph costs GraphQL quota. When no effective slots remain
	// (considering both the global cap and any per-repo caps), skip the build
	// entirely. When a pipeline finishes, TriggerRescan fires immediately.
	slots := as.slotAvailability()
	availableSlots := slots.available
	if availableSlots <= 0 {
		as.mu.Lock()
		log.Printf("autonomous: no effective slots available (MaxConcurrent=%d, ceiling=%d, running=%d, pending=%d, reserved=%d), skipping graph build",
			as.config.MaxConcurrent, as.dispatchCeilingLocked(), slots.running, slots.pending, slots.reserved)
		as.mu.Unlock()
		as.persistState()
		if as.onCycleComplete != nil {
			as.onCycleComplete()
		}
		return
	}

	// 2. Build/refresh the cross-repo dependency graph (with TTL cache)
	ttl := as.config.GraphCacheTTL
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	as.mu.Lock()
	cached := as.graphCache
	cachedAt := as.graphCacheAt
	as.mu.Unlock()

	var graph *depgraph.Graph
	graphWasFresh := false
	if cached != nil && time.Since(cachedAt) < ttl {
		log.Printf("autonomous: graph cache hit (age=%s, TTL=%s, nodes=%d)",
			time.Since(cachedAt).Round(time.Second), ttl, len(cached.Nodes))
		graph = cached
	} else {
		graphWasFresh = true
		var buildErr error
		graph, buildErr = as.buildGraph(ctx)
		if buildErr != nil {
			log.Printf("autonomous: graph build failed: %v", buildErr)
			// #1446: a failed build ends the cycle like any other gate above,
			// so it owes the same two closing acts. Without them the
			// CyclesRun/LastScanAt increment taken just above this block never
			// reaches disk, and onCycleComplete — documented as firing after
			// *each* scan cycle, and used as the cycle tick rather than a
			// sleep — never fires, so anything waiting on that tick waits for
			// the next successful build instead of the next cycle.
			as.persistState()
			if as.onCycleComplete != nil {
				as.onCycleComplete()
			}
			return
		}
		log.Printf("autonomous: graph built fresh: %d nodes, scanning %d repos",
			len(graph.Nodes), len(as.repos))
		logIncompleteGraph(graph)
		as.mu.Lock()
		as.graphCache = graph
		as.graphCacheAt = time.Now()
		as.mu.Unlock()
	}

	// 2b. Reconcile completed/failed lists against live GitHub state.
	// Items may have been recorded as "completed" or "failed" in a previous
	// session but the issue is still OPEN on GitHub (e.g., due to a cross-repo
	// routing bug that prevented closing). Re-admit them as candidates.
	readmittedCompleted := as.reconcileStateAgainstGraph(graph)
	// A re-admitted partial delivery whose remainder now verifies on main is
	// held for a human instead of dispatched (#3160). Runs after the reconcile
	// released as.mu, because the vet reads the forge and the tree.
	as.vetPartialReadmits(ctx, readmittedCompleted)

	// 2c. Recover PRs left "sitting" in review — a failed/stale pr-merge leaves
	// the issue in "In review" where it is neither dispatchable nor blocking, so
	// it deadlocks its epic. Move verifiably-stuck (OPEN + BEHIND/DIRTY) PRs back
	// to Ready so pr-merge re-runs and freshens/resolves the branch (#3894).
	// Only on a FRESH graph build (#3896): the sweep makes one gh-pr-list call
	// per repo, so gating it to the graph TTL (instead of every cycle) avoids
	// draining the GitHub quota that the pipeline-start preflight depends on.
	if graphWasFresh {
		// Refresh the "open PR cannot merge" set consumed by prioritize() below
		// FIRST, against the board statuses GitHub actually reports. Gated to
		// fresh builds (one gh-pr-list per repo) for the same quota reason as
		// the in-review sweep; prioritize() reads the cached set every cycle
		// without any GitHub call. Ends the failed-pr-merge → revert-to-Ready →
		// full-re-run churn for PRs a human must unblock.
		//
		// Order matters (#159): the in-review sweep rewrites node.BoardStatus to
		// "Ready" in this same graph to hand an issue back for ONE bounded
		// pr-merge retry. Refreshing after that would let the guard mark a
		// just-handed-back issue blocked (a BEHIND PR that also fails a
		// required check is un-mergeable, #159), stranding it in Ready where the
		// in-review sweep can no longer see it. Snapshotting first gives the
		// recovery its attempt; if that attempt does not fix the PR, the NEXT
		// fresh scan sees a Ready issue with an un-mergeable PR and blocks it.
		as.refreshBlockedReadyPRs(ctx, graph)
		as.reconcilePrMergeParkedCards(graph)
		as.reconcileStuckInReviewPRs(ctx, graph)
	}

	// 2e. (#410) Tear down per-issue docker compose stacks whose run is gone.
	// This reconcile used to ride NewScheduler → loadQueue, so `queue list` ran
	// `docker compose down -v --remove-orphans` as a construction side effect;
	// #403 moved the worktree sweep off that path and left this one behind.
	// Local docker only — no forge quota — and paced with the other sweeps.
	//
	// BEFORE the worktree sweep, deliberately, and the order is load-bearing
	// rather than cosmetic. The sweep can only reclaim worktrees that
	// as.state.Running does NOT cover — it protects with the running set alone —
	// which is precisely the population whose compose protection is the
	// active-worktree half of this pass's union: a run this process did not
	// dispatch (an operator's `nightgauge queue run`, an interactive run, a
	// previous incarnation's run — startup recovery clears Running, so those are
	// never in it). Sweeping first deletes the only evidence that pass has, and
	// the compose reconcile then runs `down -v` on a live run's stack, removing
	// named volumes nothing recovers. Cost of this ordering: a just-retired run's
	// stack waits one graph-TTL cycle.
	if graphWasFresh {
		as.sweepOrphanedComposeProjects(ctx)
	}

	// 2f. (#110) Reclaim pipeline worktrees whose branch already landed on the
	// default branch. Inline post-merge cleanup misses every run that was swept
	// mid-flight, so without a reconcile pass those worktrees accumulate
	// forever. Local git only — no forge quota — but paced with the other
	// sweeps so a workspace of stale worktrees isn't re-stat'ed every cycle.
	if graphWasFresh {
		as.sweepMergedWorktrees()
	}

	// 3. Re-check effective slots after graph build — a pipeline may have
	// completed while we were fetching.
	availableSlots = as.effectiveAvailableSlots()
	if availableSlots <= 0 {
		as.mu.Lock()
		log.Printf("autonomous: all slots occupied after graph build (MaxConcurrent=%d, running=%d), waiting",
			as.config.MaxConcurrent, len(as.state.Running))
		as.mu.Unlock()
		as.persistState()
		if as.onCycleComplete != nil {
			as.onCycleComplete()
		}
		return
	}

	// 4. Prioritize: unblocked, open items sorted by priority rules
	candidates := as.prioritize(ctx, graph)
	log.Printf("autonomous: %d candidates from %d nodes", len(candidates), len(graph.Nodes))

	// 5. Update remaining count
	as.mu.Lock()
	as.state.Remaining = len(candidates)
	as.mu.Unlock()

	// 6. Fill slots with top candidates (safety-checked)
	dispatched, planPaused := 0, false
dispatchLoop:
	for i := 0; i < len(candidates) && dispatched < availableSlots; i++ {
		// Stop-aware bail-out: if Stop() was called since this cycle began,
		// abort the rest of the dispatch loop. Without this, the user's
		// "Stop Autonomous" would not take effect until after every
		// candidate in the already-built list had been dispatched via
		// onDispatch — leaking autonomous.dispatch events to the TypeScript
		// side and re-populating the queue the user just cleared.
		//
		// #3020 follow-up: Pause()/safety_tripped have the same problem.
		// haltQueueOnSlotFailure pauses autonomous AFTER a pipeline failure,
		// but if a runCycle was already mid-flight when Pause() ran, the
		// loop dispatches one more issue before the next tick re-reads
		// state.Status. Observed: #291 stall-killed at 13:25:15, autonomous
		// paused, then #785 dispatched at 13:25:38 — same cycle. Re-check
		// state.Status per-candidate so a Pause mid-cycle takes effect
		// immediately.
		item := candidates[i]
		switch as.dispatchStopFor(item, len(candidates)-i) {
		case dispatchStopFleet:
			break dispatchLoop
		case dispatchStopPlanPause:
			planPaused = true
			continue
		case dispatchStopRepo:
			continue
		}

		// Skip items already running
		if as.isRunning(item.Repo, item.Number) {
			continue
		}

		// Skip if repo is at its per-repo concurrency cap. The cap is the
		// numeric per-repo limit when set, falling back to 1 for the legacy
		// boolean sequential flag, and 0 (no cap) otherwise.
		if cap := as.maxConcurrentForRepo(item.Repo); cap > 0 {
			if as.runningCountFrom(item.Repo) >= cap {
				log.Printf("autonomous: skipping %s#%d — repo at cap (%d running, max %d)",
					item.Repo, item.Number, as.runningCountFrom(item.Repo), cap)
				continue
			}
		}

		// #3020: Per-issue terminal-failure cap. If this issue has already
		// failed MaxLifetimeFailuresPerIssue times across all sessions, refuse
		// to dispatch and trip safety mode so the user must triage. Without
		// this guard, a chronically-broken issue (like #283 in the original
		// incident) could be retried indefinitely after each Resume() — burning
		// $20+ per retry until the global circuit breaker eventually catches it.
		key := fmt.Sprintf("%s#%d", item.Repo, item.Number)
		as.mu.Lock()
		lifetimeFails := 0
		if as.state.LifetimeIssueFailures != nil {
			lifetimeFails = as.state.LifetimeIssueFailures[key]
		}
		as.mu.Unlock()
		if lifetimeFails >= MaxLifetimeFailuresPerIssue {
			// #127: a structural, always-reproducible failure on ONE issue must
			// not pause the whole fleet. Quarantine just this issue — skip its
			// dispatch and record why — and keep the dispatch loop running so
			// every other repo/issue is unaffected. Manual triage
			// (ClearIssueFailures) or graph pruning (reconcileStateAgainstGraph,
			// when the issue is closed/removed/transferred) are the only ways
			// out of quarantine.
			log.Printf("autonomous: quarantining %s#%d — exceeded lifetime failure cap (%d/%d), manual triage required",
				item.Repo, item.Number, lifetimeFails, MaxLifetimeFailuresPerIssue)
			as.mu.Lock()
			if as.state.QuarantinedIssues == nil {
				as.state.QuarantinedIssues = make(map[string]bool)
			}
			alreadyQuarantined := as.state.QuarantinedIssues[key]
			as.state.QuarantinedIssues[key] = true
			as.mu.Unlock()
			if !alreadyQuarantined {
				as.persistState()
			}
			continue
		}

		if as.config.DryRun {
			log.Printf("autonomous [dry-run]: would enqueue %s#%d (%s)", item.Repo, item.Number, item.Title)
			continue
		}

		// GraphQL dispatch headroom check. A pipeline run typically consumes
		// ~1500-2000 GraphQL requests across its stages — board reads, status
		// mutations, PR queries, sub-issue completion checks, etc. Without a
		// pre-dispatch gate, the scheduler will happily start a new pipeline
		// even when remaining=200, blowing through the bucket within minutes
		// and tripping the rate-limit circuit breaker. The per-call floor
		// (default 100) is too low to prevent this — by the time it engages,
		// we've already burned the budget. This check reads the cached tracker
		// state (free) and defers the dispatch loop when headroom is too low.
		// The pre-dispatch gate stops only the loop iteration that would
		// exceed budget; pipelines already in flight continue undisturbed.
		if ok, reason := as.hasDispatchHeadroom(); !ok {
			log.Printf("autonomous: deferring dispatch of %s#%d — %s",
				item.Repo, item.Number, reason)
			as.mu.Lock()
			if as.state.LastRejectionReasons == nil {
				as.state.LastRejectionReasons = make(map[string]int)
			}
			as.state.LastRejectionReasons["github-rate-limit-headroom"]++
			as.mu.Unlock()
			break
		}

		// Safety rail check before each enqueue
		if as.safetyRails != nil {
			allowed, reason := as.safetyRails.CheckBeforeEnqueue(0)
			if !allowed {
				log.Printf("autonomous: safety rail blocked enqueue of %s#%d: %s",
					item.Repo, item.Number, reason)
				as.mu.Lock()
				as.state.Status = "safety_tripped"
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
				as.state.PauseReason = reason
				as.state.PauseTriggeredBy = "safety:rail-check"
				as.state.PausedAt = time.Now().UTC().Format(time.RFC3339)
				// #405 — a safety trip is a machine-raised halt: latch it, or
				// the next graceful shutdown writes "cancelled" over
				// safety_tripped and the trip is gone on restart.
				as.latchMachineHaltLocked("safety_tripped", "safety:rail-check")
				lastEpic := safetySnap.LastEpicRef()
				pausedForCheckpoint := safetySnap.PausedForCheckpoint
				as.fireStatusChangeLocked()
				as.mu.Unlock()
				as.persistState()
				// Raise the card the halt has always deserved and never had
				// (#991). latchMachineHaltLocked makes this survive restart and
				// makes Start refuse to resume it — ResumeUnlessMachineHalted
				// even tells the operator to "resolve the card". Until now there
				// was no card to resolve, and the whole signal was a status-bar
				// icon. Outside the lock: raiseAttention writes to the store.
				epicForCard := ""
				if pausedForCheckpoint {
					epicForCard = lastEpic
				}
				as.raiseSafetyRailTrip(reason, epicForCard)
				if as.onCycleComplete != nil {
					as.onCycleComplete()
				}
				return
			}
		}

		// Refine-if-slot-free, immediately before dispatch (#1514). This is
		// what makes refinement demand-driven: the issue about to run is
		// refined first when a slot and the rate rail allow it, and dispatched
		// unrefined (with a line saying so) when they do not. A cold workspace
		// therefore needs no backlog sweep before the pipeline is useful.
		//
		// Refinement is not a stage the key gate funds, so during a plan pause
		// it would run on the exhausted plan (#4387).
		as.mu.Lock()
		inPause, _ := as.quotaCooldownActiveLocked()
		as.mu.Unlock()
		if inPause {
			log.Printf("[refinement] pre-dispatch: dispatching %s unrefined if it needs refinement — the plan pause is active", key)
		} else {
			as.refineBeforeDispatch(ctx, graph, item)
		}

		// #2865: refinement takes minutes, so what the top of this loop read may
		// be stale. A stopped candidate is simply not started: it stays on the
		// board for the next cycle, charged nothing, which is why the pipeline
		// start is counted only past this point.
		stop := as.dispatchStopFor(item, len(candidates)-i)
		if stop == dispatchClear {
			stop = as.planPauseStopFor(item, len(candidates)-i, true)
		}
		switch stop {
		case dispatchStopFleet:
			break dispatchLoop
		case dispatchStopPlanPause:
			planPaused = true
			continue
		case dispatchStopRepo:
			continue
		}
		// Counted only once the item joins the running set: a refused or
		// deferred item started nothing (#3708).
		if !as.enqueueItem(ctx, item) {
			continue
		}
		if as.safetyRails != nil {
			as.safetyRails.RecordPipelineStart()
		}
		dispatched++
	}

	// 6. Check budget (legacy check — safety rails also enforce this)
	as.mu.Lock()
	if dispatched == 0 && planPaused {
		// A new map: Status() hands the current one to its callers.
		reasons := map[string]int{rejectionQuotaCooldown: 1}
		for r, n := range as.state.LastRejectionReasons {
			reasons[r] = n
		}
		as.state.LastRejectionReasons = reasons
	}
	if as.state.TokensCeiling > 0 && as.state.TokensSpent >= as.state.TokensCeiling {
		as.mu.Unlock()
		as.complete("budget_exhausted")
		as.persistState()
		if as.onCycleComplete != nil {
			as.onCycleComplete()
		}
		return
	}

	// 7. Log idle state but keep scanning — new issues may appear on any
	// repo board at any time. The scheduler only terminates via explicit
	// Stop(), budget exhaustion, or safety trip.
	remaining := as.state.Remaining
	runningCount := len(as.state.Running)
	as.mu.Unlock()

	as.mu.Lock()
	// #1148: a repo-scoped halt is the same fact at a smaller scope — a human
	// still owes a triage decision — so it suppresses the idle card too.
	haltedForTerminalFailure := haltedOnSlotFailure(as.state) || anyRepoHaltedOnSlotFailure(as.state)
	as.mu.Unlock()

	if remaining == 0 && runningCount == 0 {
		log.Printf("autonomous: idle — no candidates or running pipelines, will re-scan next cycle")
		// No-silent-stall watchdog (#4073): an idle cycle is exactly when an epic
		// with open-but-blocked sub-issues and a silently-failed merge looks
		// identical to "done". Surface any such epic with the blocking reason.
		as.surfaceStuckEpics(ctx, graph)
		// #148: a queue halted on a terminal stage failure is NOT the same
		// fact as an empty queue — both satisfy remaining==0 && running==0,
		// but "N promotable, go add work" is false while the scheduler paused
		// itself on purpose. The terminal-failure card (raised at pause time
		// by the IPC handler) is the card that belongs here instead.
		if haltedForTerminalFailure {
			as.retractWorkExhaustion()
		} else {
			// Action Center work-exhaustion producer (ADR 015 §F #1): the fleet is
			// idle with nothing dispatchable — the motivating incident. Raise a
			// fleet-scoped card so the operator can re-scan/promote from any surface
			// instead of learning of it from a bare one-way "stopped" notice.
			as.mu.Lock()
			promotable := as.state.LastPromotionEligible
			as.mu.Unlock()
			as.raiseWorkExhaustion(promotable)
		}
	} else {
		// The fleet has work again. Idleness is a STANDING condition (#108), so
		// the card is retracted rather than left to age out of its own TTL —
		// this branch IS the successful observation that it is no longer true.
		as.retractWorkExhaustion()
	}

	// #148: keep the terminal-failure card(s) alive while still halted for
	// that reason, and retract them the instant the pause clears.
	as.reconcileTerminalFailureCards()

	// Action Center expiry sweep (ADR 015 §C): piggyback the periodic scan so no
	// DecisionRequest lingers past its expires_at.
	as.sweepAttentionExpired(ctx)

	as.persistState()
	if as.onCycleComplete != nil {
		as.onCycleComplete()
	}
}

// haltTagSlotFailure is the PauseTriggeredBy tag the fleet-wide halt on a
// terminal stage failure carries. The extension's haltQueueOnSlotFailure
// handler sends it over IPC (autonomous.pause) and the two card producers
// key off it.
const haltTagSlotFailure = "haltQueueOnSlotFailure"

// haltTagProviderBilling is the PauseTriggeredBy tag of the fleet-wide halt
// the scheduler raises on itself when a provider rejects a stage for billing
// (#3769). Only Resume() clears it.
const haltTagProviderBilling = "providerBilling"

// machineRaisedHalts is the set of PauseTriggeredBy tags that make a Pause()
// a HALT: a pause a human must clear, raised by the scheduler rather than
// requested by a person. pauseFleetLocked latches one (MachineHalt) so no
// exit path can launder it (#405).
//
// Two members: the terminal-stage-failure halt, which arrives through Pause(),
// and the provider-billing halt (#3769), which completeRun raises through
// pauseFleetLocked. The two safety-rail triggers ("safety:rail-check",
// CascadePauseReason) write Status="safety_tripped" inline at their trip
// sites and latch there — same latch, same clearer, different status.
//
// Deliberately EXCLUDED, and the reason the set is a named allowlist rather
// than "anything not tagged user": the two self-clearing breaker tags the
// extension pauses with — "rate-limit-circuit-breaker" and
// "network-outage-circuit-breaker" (see
// packages/nightgauge/src/utils/autonomousAutoResume.ts). Those pauses
// are machine-raised too, but the machine also detects their recovery and
// auto-resumes; latching them would turn a transient outage into a pause that
// waits for a human who was never needed.
//
// Membership is load-bearing in five places: the halt survives a restart
// (loadState), Run() re-enters its loop with it in force, the Start button
// declines to clear it, the standing terminal-failure cards stay raised, and
// the "Fleet idle" card stays suppressed. Adding a tag here is a deliberate
// act, not bookkeeping.
var machineRaisedHalts = map[string]bool{
	haltTagSlotFailure:     true,
	haltTagProviderBilling: true,
}

// machineHalted reports whether a machine-raised halt is latched — the single
// authoritative "this fleet is waiting on a human" predicate (#405). It reads
// the latch, never Status, because every exit path overwrites Status:
// complete() persists "cancelled" on SIGTERM and "stopped" on Stop(), so a
// status-keyed predicate answered "not halted" after any graceful shutdown of
// a halted fleet.
func machineHalted(st *AutonomousState) bool {
	return st != nil && st.MachineHalt != nil
}

// haltedOnSlotFailure reports whether the latched halt is the one the
// scheduler raised on itself after a terminal stage failure — one fact, one
// definition, two hard requirements on it:
//
//   - It gates the "Fleet idle — N promotable" card (#148). A halted queue and
//     an empty queue both satisfy remaining==0 && running==0, but "N
//     promotable, go add work" is false while the scheduler paused itself on
//     purpose. A human-requested pause or a safety trip still gets the honest
//     "nothing to do" card when the queue also happens to be empty — hence the
//     tag check rather than bare machineHalted().
//   - It gates whether the standing terminal-failure cards stay raised
//     (attention_wiring.go). The two used to be separate copies of the same
//     conjunct, so a change to one silently diverged from the other — #405 hit
//     exactly that: the restart laundering retracted the cards AND resurrected
//     the idle card, one defect showing up twice.
func haltedOnSlotFailure(st *AutonomousState) bool {
	return machineHalted(st) && st.MachineHalt.Tag == haltTagSlotFailure
}

// latchMachineHaltLocked records a machine-raised halt. Caller must hold
// as.mu and must have already written the matching Status. Idempotent
// per (status, tag): re-raising the same halt rewrites the same record.
func (as *AutonomousScheduler) latchMachineHaltLocked(status, tag string) {
	if as.state == nil {
		return
	}
	as.state.MachineHalt = &MachineHaltRecord{Tag: tag, Status: status}
}

// clearMachineHaltLocked is the ONE place a machine halt is released: the
// latch and the pause provenance go together, so no caller can clear half of
// it and leave a fleet that reads halted to one predicate and clear to
// another. Reached from Resume() and from ClearMachineHalt (the offline CLI
// path). Caller must hold as.mu, or own st exclusively.
func clearMachineHaltLocked(st *AutonomousState) {
	if st == nil {
		return
	}
	st.MachineHalt = nil
	st.PauseReason = ""
	st.PauseTriggeredBy = ""
	st.PausedAt = ""
}

// CandidateItem is a prioritized item ready for dispatch.
type CandidateItem struct {
	Repo         string
	Number       int
	Title        string
	Priority     string   // P0, P1, P2, P3
	Size         string   // XS, S, M, L, XL
	Labels       []string // issue labels for focus keyword matching
	BoardStatus  string   // project board status: Ready, Backlog, In progress, etc.
	OnCritPath   bool
	UnblockCount int // how many downstream items this unblocks
	// AuthorLogin and LabelsTruncated feed the eligibility gate (#2130) at
	// enqueueItem, so the decision usually costs no issue read.
	AuthorLogin     string
	LabelsTruncated bool
	// OpenPRNumber is the number of the issue's OPEN, not-blocked PR (CLEAN,
	// DIRTY, …) seen on the last fresh graph build, or 0 when there is none.
	// The dispatch carries it so the run resumes at pr-merge instead of
	// re-running pickup→validate on shipped work once the worktree holding
	// pr-{N}.json is gone (#2541).
	OpenPRNumber int
}

// repoContribution is one repo's contribution to a prioritize pass: how many
// graph nodes it owns, how many are open, and how many survived every gate to
// become dispatchable.
type repoContribution struct {
	nodes        int
	open         int
	dispatchable int
}

// logRepoContributions emits one line per repo the scheduler is responsible
// for, naming the board it polled and what that board yielded (#280).
//
// "0 candidates from 87 nodes" is true and useless: it cannot distinguish a
// repo whose work is all blocked from a repo whose issues are on a board
// nobody polls. The second is invisible in every aggregate — the repo simply
// contributes nothing and no gate rejects anything, because there was nothing
// there to reject. A repo reporting nodes=0 while it has open issues on the
// forge IS that condition, and this line is where an operator sees it.
func (as *AutonomousScheduler) logRepoContributions(contrib map[string]*repoContribution) {
	if len(as.repos) == 0 {
		return
	}
	repos := make([]string, 0, len(as.repos))
	project := make(map[string]int, len(as.repos))
	for _, rc := range as.repos {
		full := rc.FullName()
		repos = append(repos, full)
		project[full] = rc.Project
	}
	sort.Strings(repos)
	for _, repo := range repos {
		c := contrib[repo]
		if c == nil {
			c = &repoContribution{}
		}
		msg := fmt.Sprintf("autonomous: repo=%s project=%d nodes=%d open=%d dispatchable=%d",
			repo, project[repo], c.nodes, c.open, c.dispatchable)
		if c.nodes == 0 {
			msg += " — this repo contributed NO nodes; if it has open issues, they are not on project " +
				strconv.Itoa(project[repo]) + " (see `nightgauge doctor` board_population)"
		}
		log.Print(msg)
	}
}

// isWorkCompleteStatus returns true when the board status says the issue's
// pipeline work is waiting on review. Currently this covers "In review". It
// is not evidence of anything a dependent can use: evaluateDeps keys on issue
// state, and an OPEN issue in this status still blocks (#2706).
func isWorkCompleteStatus(status string) bool {
	s := strings.ToLower(strings.TrimSpace(status))
	return s == "in review"
}

// isReadyStatus returns true when the board status indicates the issue is
// explicitly approved for pipeline dispatch. Only "Ready" is dispatchable —
// GitHub's default board template status ("Todo" / "To Do") is NOT treated
// as approved for autonomous dispatch (#270): it collapses the Backlog gate,
// since a stranger's issue can land in that column via board auto-add with
// no triage step at all. Teams that want the default template's "Todo"
// column to mean ready should promote explicitly via isTriagedAndUnblocked's
// Backlog→Ready path, which enforces the author-trust and triage gates.
func isReadyStatus(status string) bool {
	s := strings.ToLower(strings.TrimSpace(status))
	return s == "ready"
}

// isBacklogStatus returns true for issues in the Backlog column. These are
// only dispatched when pickup_backlog is enabled AND all Ready items for
// the repo have been processed.
func isBacklogStatus(status string) bool {
	return strings.EqualFold(strings.TrimSpace(status), "backlog")
}

// isDispatchableStatus returns true for board statuses eligible for autonomous
// dispatch. Issues in "In progress", "In review", "Done", or empty status are
// never dispatched — they are either already being worked on, completed, or
// not yet triaged onto the board.
func isDispatchableStatus(status string, pickupBacklog bool) bool {
	if isReadyStatus(status) {
		return true
	}
	if pickupBacklog && isBacklogStatus(status) {
		return true
	}
	return false
}

// focusAlignmentScore computes a numerical boost (0–20) based on how well an
// issue's labels and title match the active focus lens keywords. Returns 0
// when the lens is nil or "general" (no boost), ensuring backward compatibility.
func (as *AutonomousScheduler) focusAlignmentScore(item *CandidateItem, activeLens *focus.Lens) int {
	if activeLens == nil || activeLens.Name == "general" {
		return 0
	}

	score := 0
	lensKeywords := activeLens.Keywords

	// +2 per keyword match in labels
	for _, label := range item.Labels {
		labelLower := strings.ToLower(label)
		for _, kw := range lensKeywords {
			if strings.Contains(labelLower, strings.ToLower(kw)) {
				score += 2
			}
		}
	}

	// +1 per keyword match in title
	titleLower := strings.ToLower(item.Title)
	for _, kw := range lensKeywords {
		if strings.Contains(titleLower, strings.ToLower(kw)) {
			score++
		}
	}

	if score > 20 {
		score = 20
	}
	return score
}

// rawAdjacency returns the outgoing dependency adjacency list (From -> []To)
// built from ALL edges in g.Edges whose From is a real graph node — including
// edges whose To is NOT a node (a "dangling" dependency reference: an issue,
// commonly an epic, that was never added to any project board — see #306).
//
// This is deliberately more permissive than Graph.Adjacency(), which silently
// drops such edges. That filtering is correct for topology (Waves /
// CriticalPath — a node that isn't in the graph can't be topologically
// ordered) but is the WRONG behavior for candidate-selection dep checks: they
// must distinguish "no dependency" from "dependency of unknown state" so the
// latter can be resolved and, if still unresolved, fail closed — instead of
// the edge just vanishing and the dep reading as silently satisfied.
func rawAdjacency(g *depgraph.Graph) map[string][]string {
	adj := make(map[string][]string, len(g.Edges))
	for _, e := range g.Edges {
		fromKey := g.NodeKey(e.From)
		if _, ok := g.Nodes[fromKey]; !ok {
			continue
		}
		adj[fromKey] = append(adj[fromKey], g.NodeKey(e.To))
	}
	return adj
}

// describeEdgeSource returns a compact, human-readable provenance label for the
// dependency edge(s) between two nodes: "blockedBy" for a real GitHub relation,
// or the parser source ("structured_section", "body_text", "depends_on") plus
// the originating body line for an edge derived from issue-body prose.
//
// Without this, a dispatch blocked by a line of documentation logs identically
// to one blocked by a real relation — the operator sees an idle fleet, removes
// the GraphQL blockedBy relation, and nothing changes because the body text
// re-creates the edge on every graph rebuild. Diagnosing that required reading
// internal/depgraph/parser.go (#126).
func describeEdgeSource(g *depgraph.Graph, fromKey, toKey string) string {
	for _, e := range g.Edges {
		if g.NodeKey(e.From) != fromKey || g.NodeKey(e.To) != toKey {
			continue
		}
		if e.Type == "blockedBy" {
			return "blockedBy"
		}
		if e.SourceLine != "" {
			return fmt.Sprintf("%s from issue body line %q", e.Source, e.SourceLine)
		}
		return e.Source
	}
	return "unknown"
}

// depBlockResult is the outcome of scanning a node's outgoing dependency
// edges for the first unsatisfied blocker.
type depBlockResult struct {
	blocked  bool
	blocker  string // depKey of the blocking dependency, set only if blocked
	status   string // human-readable status for the log line
	offBoard bool   // true when the block came from a dep with no node in the
	// graph (resolved — or left unresolved — via the issue service instead)
	// unvalidated is true when the dep is held by the post-merge validation
	// gate (#2574) rather than by being open.
	unvalidated bool
}

// depKeyNamesNoRepository reports whether depKey's repository is not spelled
// "owner/repo": the dependency is an issue-body reference to a repository the
// workspace cannot identify (depgraph.CrossRepoRef.Unresolved), so no lookup
// can resolve it and the hold reason says which kind of line to fix (#2349).
func depKeyNamesNoRepository(depKey string) bool {
	repo, _, ok := splitNodeKey(depKey)
	return ok && !isOwnerRepo(repo)
}

// countConfirmedDeps counts the keys resolved to something that exists; a
// MISSING key got an answer, but not a dependency.
func countConfirmedDeps(resolved map[string]string) int {
	n := 0
	for _, state := range resolved {
		if state != forge.DepStateMissing {
			n++
		}
	}
	return n
}

// evaluateDeps scans depKeys — a node's outgoing dependency edges from
// rawAdjacency — and reports whether any of them still blocks dispatch.
//
// A dep with a matching node in g.Nodes is evaluated exactly as before this
// fix: OPEN and not work-complete == blocking.
//
// A dep with NO node in g.Nodes is "dangling" (see rawAdjacency) and is
// resolved against `resolved`, the batch lookup populated once per
// prioritize() pass by ResolveIssueStatesByKey:
//   - resolved[depKey] == "CLOSED" -> satisfied; keep scanning other deps.
//   - resolved[depKey] == "OPEN"   -> BLOCKED. The blocker is real and open,
//     it just isn't board-synced.
//   - resolved[depKey] == "PR_MERGED" -> satisfied, with no validation gate: a
//     pull request has no program labels or marker to read, and a line naming
//     one asks for exactly that pull request (#2854).
//   - resolved[depKey] == "PR_OPEN", "PR_CLOSED" or "MISSING" -> BLOCKED, with
//     a reason naming which.
//   - depKey absent from resolved  -> BLOCKED (fail closed). Absence means no
//     issue-state resolver was available, the GitHub lookup for its repo
//     failed, or the batch response gave no verdict — never guess
//     "satisfied" for a blocker of unknown state (#306).
//
// An on-board dep is decided by its issue state, never by its board status: an
// OPEN dep blocks whether it is Done (a `Refs` merge can leave one, #2706), In
// review with an open PR, or anything else. A partial delivery merges a PR and
// stays open, so neither a PR nor a column proves the dependents' contract
// exists; only closure does.
//
// validation (see ResolveValidationByKey) is the post-merge validation gate
// (#2574). A closed dep that is a program member — an on-board node carrying a
// `program:` label, or an off-board issue whose labels say so — satisfies the
// edge only when it carries the trusted validation marker: closure says the
// PR merged, the marker says main was green afterwards. A closed dep whose
// standing is absent from validation fails closed when it could be a program
// member (an off-board dep, whose labels only the resolver knows, or an
// on-board program member). A closed dep that is not a program member keeps
// closure-based release.
func evaluateDeps(depKeys []string, g *depgraph.Graph, resolved map[string]string, validation map[string]ValidationState) depBlockResult {
	for _, depKey := range depKeys {
		depNode, exists := g.Nodes[depKey]
		if !exists {
			state, ok := resolved[depKey]
			switch {
			case !ok && depKeyNamesNoRepository(depKey):
				return depBlockResult{
					blocked: true, blocker: depKey, offBoard: true,
					status: "unresolvable (the issue body names a repository that is not one of the workspace's — failing closed; name it as owner/repo#N)",
				}
			case !ok:
				return depBlockResult{
					blocked: true, blocker: depKey, offBoard: true,
					status: "unresolved (not on any project board and not confirmed via GitHub — failing closed)",
				}
			case strings.EqualFold(state, "OPEN"):
				return depBlockResult{
					blocked: true, blocker: depKey, offBoard: true,
					status: "OPEN (resolved via GitHub — not on any project board)",
				}
			case state == forge.DepStatePRMerged:
				continue
			case state == forge.DepStatePROpen:
				return depBlockResult{
					blocked: true, blocker: depKey, offBoard: true,
					status: "pull request still open (resolved via GitHub — not on any project board)",
				}
			case state == forge.DepStatePRClosed:
				return depBlockResult{
					blocked: true, blocker: depKey, offBoard: true,
					status: "pull request closed without merging — nothing was delivered; failing closed, fix the dependency line",
				}
			case state == forge.DepStateMissing:
				return depBlockResult{
					blocked: true, blocker: depKey, offBoard: true,
					status: "does not exist (no issue or pull request has this number — failing closed; fix the dependency line)",
				}
			}
			// Resolved CLOSED: satisfied unless it is an unvalidated program member.
			if res, held := validationHold(depKey, validation, true); held {
				return res
			}
			continue
		}
		program := workorder.IsProgramMember(depNode.Labels)
		if !strings.EqualFold(depNode.State, "OPEN") {
			if program {
				if res, held := validationHold(depKey, validation, false); held {
					return res
				}
			}
			continue
		}
		if program && isWorkCompleteStatus(depNode.BoardStatus) {
			return depBlockResult{blocked: true, blocker: depKey, unvalidated: true,
				status: depNode.BoardStatus + " (program issue — released only by the post-merge validation marker after it merges)"}
		}
		return depBlockResult{blocked: true, blocker: depKey, status: depNode.BoardStatus}
	}
	return depBlockResult{}
}

// resolveDepValidation resolves the validation standing (ResolveValidationByKey)
// of every dependency in adj that is CLOSED and could be a program member: an
// on-board node with a `program:` label, or an off-board dep resolved CLOSED.
// Keys already seen validated come from the cache without a read.
func (as *AutonomousScheduler) resolveDepValidation(ctx context.Context, g *depgraph.Graph, adj map[string][]string, resolved map[string]string) map[string]ValidationState {
	out := map[string]ValidationState{}
	known := map[string][]string{}
	var unknown []string
	seen := map[string]bool{}
	as.mu.Lock()
	cached := as.validatedDeps
	as.mu.Unlock()
	for _, targets := range adj {
		for _, t := range targets {
			if seen[t] {
				continue
			}
			seen[t] = true
			if node, ok := g.Nodes[t]; ok {
				if strings.EqualFold(node.State, "OPEN") || !workorder.IsProgramMember(node.Labels) {
					continue
				}
				if cached[t] {
					out[t] = ValidationState{Program: true, Validated: true}
					continue
				}
				known[t] = node.Labels
				continue
			}
			if !strings.EqualFold(resolved[t], "CLOSED") {
				continue
			}
			if cached[t] {
				out[t] = ValidationState{Program: true, Validated: true}
				continue
			}
			unknown = append(unknown, t)
		}
	}
	if len(known) == 0 && len(unknown) == 0 {
		return out
	}
	sort.Strings(unknown)
	if as.resolveValidationFn == nil {
		log.Printf("autonomous: WARNING no validation resolver wired — %d closed dependency key(s) will fail closed", len(known)+len(unknown))
		return out
	}
	got := as.resolveValidationFn(ctx, known, unknown)
	as.mu.Lock()
	for k, v := range got {
		out[k] = v
		if v.Program && v.Validated {
			if as.validatedDeps == nil {
				as.validatedDeps = map[string]bool{}
			}
			as.validatedDeps[k] = true
		}
	}
	as.mu.Unlock()
	return out
}

// missingValidationMarkerStatus is the hold reason for a closed program
// dependency without the post-merge validation marker (#2574).
const missingValidationMarkerStatus = "CLOSED without validation marker (" + forge.ValidationMarkerPrefix +
	"--> missing — the post-merge check has not passed; re-run `nightgauge hook post-merge` once main is green)"

// validationHold reports whether closed dependency depKey is held by the
// post-merge validation gate. An unknown standing holds it (fail closed).
func validationHold(depKey string, validation map[string]ValidationState, offBoard bool) (depBlockResult, bool) {
	v, ok := validation[depKey]
	switch {
	case !ok:
		return depBlockResult{blocked: true, blocker: depKey, offBoard: offBoard, unvalidated: true,
			status: "CLOSED, but its program membership or validation marker could not be read — failing closed"}, true
	case v.Program && !v.Validated:
		return depBlockResult{blocked: true, blocker: depKey, offBoard: offBoard, unvalidated: true,
			status: missingValidationMarkerStatus}, true
	}
	return depBlockResult{}, false
}

// prioritize selects and orders open, unblocked items from the graph.
//
// Board status gating (eliminates the race condition where issues are picked
// up before blockedBy relationships are applied):
//   - Only "Ready" (and "Todo"/"To Do") items are dispatched by default
//   - "Backlog" items are dispatched only when pickup_backlog is true AND
//     all Ready items for the same repo have been dispatched/completed
//   - "In progress", "In review", "Done", and empty-status items are never dispatched
//
// Sort order: board status (Ready > Backlog) > critical path > focus alignment
// > priority > smaller size > higher unblock count.
func (as *AutonomousScheduler) prioritize(ctx context.Context, g *depgraph.Graph) []CandidateItem {
	if g == nil || len(g.Nodes) == 0 {
		return nil
	}

	// Load active focus lens for alignment scoring. Gracefully falls back to
	// "general" (no boost) when focus.yaml is missing or unreadable.
	focusManager := focus.NewManager(as.workspaceRoot)
	focusState, _ := focusManager.Load() // error → default "general" state
	var activeLens *focus.Lens
	if focusState != nil {
		activeLens = focusManager.ResolveLens(focusState.ActiveLens, focusState)
	}
	if activeLens != nil && activeLens.Name != "general" {
		log.Printf("autonomous: focus lens active=%q (keywords: %v)", activeLens.Name, activeLens.Keywords)
	}

	// Build sets for fast lookup
	critPathSet := make(map[string]bool)
	for _, id := range g.CriticalPath {
		critPathSet[g.NodeKey(id)] = true
	}

	// Reverse adjacency: for each node, count how many nodes it blocks.
	// Edge semantics: From depends on To, so completing To unblocks From.
	// reverseAdj gives To -> []From, i.e. "what does completing this node unlock?"
	revAdj := g.ReverseAdjacency()

	// Running set for filtering
	as.mu.Lock()
	runningSet := make(map[string]bool)
	for _, r := range as.state.Running {
		runningSet[fmt.Sprintf("%s#%d", r.Repo, r.Number)] = true
	}
	completedSet := make(map[string]bool)
	for _, c := range as.state.Completed {
		completedSet[fmt.Sprintf("%s#%d", c.Repo, c.Number)] = true
	}
	// Items held for a human decision (#1486). Read straight off state.Failed,
	// which the graph reconcile now KEEPS for held kinds instead of re-admitting
	// them, so the exclusion is in force from the instant the halt is recorded —
	// it does not wait for the sideline's asynchronous board move to land. That
	// independence is the whole point: the board move to In review / In progress
	// is a goTrackedBoardOp, and the cycle that raised the halt used to reach
	// dispatch before it completed.
	humanHeldSet := make(map[string]string)
	for _, f := range as.state.Failed {
		if hold := f.hold(); hold != HoldNone {
			humanHeldSet[fmt.Sprintf("%s#%d", f.Repo, f.Number)] = hold
		}
	}
	// Issues an issue_closed stop holds out (#3081).
	closedStopSet := as.closedStopSetLocked(g)
	// Snapshot backoff map under the lock so we don't hold it during the loop.
	backoffSnapshot := make(map[string]time.Time, len(as.retryBackoff))
	for k, v := range as.retryBackoff {
		backoffSnapshot[k] = v.Until
	}
	// Capture the "open PR is BLOCKED" set (refreshed on fresh builds by
	// refreshBlockedReadyPRs). The map is replaced wholesale, never mutated in
	// place, so a captured reference is stable for this pass; a nil map reads as
	// all-false. No GitHub call happens here — the guard is pure map lookup.
	blockedPRSet := as.blockedReadyPRIssues
	prBackedSet := as.inReviewPRBacked
	readyOpenPRSet := as.readyOpenPRs
	prQueryOKSet := as.prQueryOKRepos
	as.mu.Unlock()
	var inReviewWithoutPR []InReviewWithoutPRItem

	now := time.Now()

	// Adjacency: From -> []To (what does this node depend on?). Raw (i.e.
	// NOT g.Adjacency()) so dangling dependency edges — pointing at an issue
	// with no node in the graph, because the graph only creates nodes from
	// project-board items — are still visible here instead of silently
	// vanishing. g.Adjacency() drops those edges entirely, which is correct
	// for topology (an absent node can't be topologically ordered) but was
	// exactly how an off-board blocker went unnoticed and let a blocked issue
	// dispatch (#306).
	adj := rawAdjacency(g)

	// Collect every dangling dep key referenced anywhere in adj — both the
	// direct blockedBy check and the epic-cascade check below read from this
	// same map, keyed by each edge's own From, so one scan over its values
	// finds all of them regardless of which check will consume them — and
	// batch-resolve their true GitHub state ONCE for this pass. This mirrors
	// the per-repo batching discipline of refreshBlockerStates (scheduler.go):
	// N candidates that all share one off-board blocker cost a single lookup,
	// not N. The cache is local to this prioritize() call only — scoped to the
	// current scan/tick, never held across cycles, since blocker state can
	// change between scans.
	danglingDepKeys := make(map[string]bool)
	for _, targets := range adj {
		for _, t := range targets {
			if _, ok := g.Nodes[t]; !ok {
				danglingDepKeys[t] = true
			}
		}
	}
	resolvedDepStates := map[string]string{}
	if len(danglingDepKeys) > 0 {
		keys := make([]string, 0, len(danglingDepKeys))
		for k := range danglingDepKeys {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if as.resolveDepStatesFn != nil {
			if r := as.resolveDepStatesFn(ctx, keys); r != nil {
				resolvedDepStates = r
			}
			log.Printf("autonomous: resolved %d/%d off-board dependency key(s) not on any project board: %v",
				countConfirmedDeps(resolvedDepStates), len(keys), keys)
		} else {
			log.Printf("autonomous: WARNING no issue-state resolver wired — %d off-board dependency key(s) will fail closed (treated as blocked): %v",
				len(keys), keys)
		}
	}

	// (#2574) Resolve the post-merge validation standing of every CLOSED
	// dependency that needs it — an on-board program member, or an off-board
	// dep resolved CLOSED (its labels are unknown) — once for this pass.
	depValidation := as.resolveDepValidation(ctx, g, adj, resolvedDepStates)

	// Build an allowed-repos set from as.repos. When non-empty, only nodes
	// belonging to those repos are dispatched. Cross-repo edges are still
	// evaluated for blocking purposes (the full graph is always built).
	allowedRepos := make(map[string]bool, len(as.repos))
	for _, rc := range as.repos {
		allowedRepos[rc.FullName()] = true
	}

	// Per-reason rejection counts so we can answer "why 0 candidates from N
	// nodes?" in one log line instead of guessing. Without this, the scheduler
	// silently drops items at multiple gates and the only debugging path is to
	// add ad-hoc prints. See #fix-zero-candidates-blackbox.
	rejected := map[string]int{}
	ownSubEdgeLogged := map[string]bool{}
	bump := func(reason string) { rejected[reason]++ }

	// Per-REPO contribution accounting (#280). The aggregate breakdown above
	// answers "why were nodes rejected"; it cannot answer "which repo
	// contributed nothing, and was its board even the right one?" — the
	// question that matters when a repo's issues live on a board nobody polls.
	// A repo showing nodes=0 is the signature of exactly that.
	contrib := map[string]*repoContribution{}
	countIn := func(repo string) *repoContribution {
		c := contrib[repo]
		if c == nil {
			c = &repoContribution{}
			contrib[repo] = c
		}
		return c
	}

	// Owner-action handoffs are a STANDING condition (#108): this pass walks
	// every node, so the keys it collects are the complete set of human-only
	// skips that are true right now, and anything else the producer has open
	// describes an issue that has since been closed, relabelled, or completed.
	var ownerActionObserved []string

	// selfRepoObserved mirrors ownerActionObserved for the self-repo refusal
	// producer (#292): the loop visits every node, so the collected keys are
	// the complete set of refusals true right now, and the post-loop
	// auto-resolve retracts cards for issues that closed or moved.
	var selfRepoObserved []string

	blockedFindingSeen := make(map[string]bool)
	// Open Action Center cards, listed at most once this pass (#3081).
	openCards := &openCardIndex{as: as}
	defer as.forgetClearedBlockedFindings(blockedFindingSeen)

	var candidates []CandidateItem
	for key, node := range g.Nodes {
		// Skip nodes not in the filtered repo set (--repos restriction).
		// The full graph is still built from all repos so cross-repo blocking
		// edges are evaluated; we only restrict which nodes are dispatched.
		if len(allowedRepos) > 0 && !allowedRepos[node.Repo] {
			bump("repo-not-in-filter")
			continue
		}
		// Counted AFTER the repo filter so the summary describes the repos the
		// scheduler is actually responsible for.
		countIn(node.Repo).nodes++

		// Skip closed issues
		if strings.EqualFold(node.State, "CLOSED") {
			bump("closed")
			continue
		}
		countIn(node.Repo).open++

		// Skip an issue whose last run found it closed (#3081), until the
		// graph catches up with the close.
		if closedStopSet[key] {
			bump("closed-stop")
			continue
		}

		// Skip already running or completed
		if runningSet[key] {
			bump("already-running")
			continue
		}
		if completedSet[key] {
			bump("already-completed")
			continue
		}

		// A blocked finding whose every native blockedBy edge has closed is
		// cleared before the holds below are read (#3081): clearing it also
		// releases the operator hold its run left, so the issue runs now.
		finding, hasFinding := as.blockedFindingFor(node.Repo, node.Number)
		if hasFinding {
			if blockers, closed := nativeBlockersAllClosed(g, key, resolvedDepStates); closed {
				if err := as.autoClearBlockedFinding(node.Repo, node.Number, blockers, openCards); err != nil {
					log.Printf("autonomous: %s — could not clear its blocked finding: %v", key, err)
				} else {
					hasFinding = false
					delete(humanHeldSet, key)
				}
			}
		}

		// Skip items a run deliberately handed to a human (#1486): the
		// architecture-approval gate, or a stage's declaration that the issue
		// is not pipeline work. Dispatching walks straight back into a gate
		// only a person can open — ~$4 and ~18 minutes per lap, on a change
		// nobody approved.
		if hold, held := humanHeldSet[key]; held {
			bump("human-hold:" + hold)
			log.Printf("autonomous: skipping %s — held for a human decision, awaiting %s; no rescan releases it", key, hold)
			continue
		}

		// Skip issues with an unresolved out-of-scope finding (#2914). Pickup
		// would defer them for zero tokens, but each lap still dispatched a run
		// and posted a chat message. Re-read every pass, so clearing the
		// finding re-admits the issue on the next cycle.
		if hasFinding {
			blockedFindingSeen[key] = true
			bump("blocked-finding")
			as.noteBlockedFindingSkip(key, finding)
			// Never a silent deferral (#3081): the card that clears it is open.
			as.raiseBlockedFindingCard(node.Repo, node.Number, finding, openCards)
			continue
		}

		// Skip issues still within their per-issue exponential backoff window.
		if retryAt, inBackoff := backoffSnapshot[key]; inBackoff && now.Before(retryAt) {
			log.Printf("autonomous: skipping %s (backoff until %s, %.0fs remaining)",
				key, retryAt.UTC().Format(time.RFC3339),
				retryAt.Sub(now).Seconds())
			bump("backoff")
			continue
		}

		// Skip items with type:epic label (epics are tracked, not dispatched directly)
		isEpic := false
		for _, label := range node.Labels {
			if strings.EqualFold(label, "type:epic") {
				isEpic = true
				break
			}
		}
		if isEpic {
			bump("epic")
			continue
		}

		// Skip issues carrying a human-only label (autonomous.exclude_labels,
		// default ["owner-action"]) — work only a human operator can do (e.g.
		// rotating a cloud credential in a provider dashboard). Dispatching
		// these burns tokens through issue-pickup → planning → feature-dev →
		// validate and then fails at pr-create with nothing to commit (#317).
		// Matched case-insensitively, mirroring the type:epic check above.
		//
		// The exclusion is only as good as the label list it reads. The board
		// scan pages labels (labels(first: 8)) and flags an item whose page did
		// not hold them all; on such an item "no excluded label visible" proves
		// nothing, so it is refused outright — fail CLOSED, the polarity the
		// refinement scan already uses (#993, #998). Nothing is dispatched from
		// a label list that is known to be incomplete.
		if node.LabelsTruncated {
			bump("labels-truncated")
			log.Printf("autonomous: refusing %s — its label list was truncated by the board scan (%d visible), so the human-only exclusion cannot be evaluated; remove labels until it fits or raise the board-scan label page", key, len(node.Labels))
			continue
		}
		if label, excluded := excludedLabelMatch(node.Labels, resolvedExcludeLabels(as.config.ExcludeLabels)); excluded {
			bump("excluded-label:" + strings.ToLower(label))
			log.Printf("autonomous: skipping %s — carries human-only label %q (autonomous.exclude_labels); needs a human, no pipeline retry can clear it", key, label)
			// Action Center owner-action handoff producer (ADR 015 §F #2): the
			// skip is otherwise silent (#320). Raise a handoff card with the
			// checklist + mark-done-and-requeue-dependents. Dedup on issue key
			// keeps re-detection from spawning duplicates.
			as.raiseOwnerActionHandoff(node.Repo, node.Number, node.Title, label)
			ownerActionObserved = append(ownerActionObserved, keyOwnerActionHandoff(node.Repo, node.Number))
			continue
		}

		// Board status gate: only dispatch items whose project board status is
		// explicitly set to "Ready" (or "Backlog" when pickup_backlog is enabled).
		// This eliminates the race condition where issues are dispatched before
		// blockedBy relationships are configured.
		if !isDispatchableStatus(node.BoardStatus, as.config.PickupBacklog) {
			// #1496: an "In review" item with no open PR is not the legitimate
			// awaiting-review case, so it gets its own bucket and is listed for
			// `autonomous status`. Decided from the scan's existing PR evidence
			// (no extra API call); a repo whose PR query failed stays in the
			// plain bucket, since nobody looked.
			if isWorkCompleteStatus(node.BoardStatus) && prQueryOKSet[node.Repo] &&
				!prBackedSet[fmt.Sprintf("%s#%d", node.Repo, node.Number)] {
				bump(fmt.Sprintf("status=%q (no-open-pr)", node.BoardStatus))
				inReviewWithoutPR = append(inReviewWithoutPR, InReviewWithoutPRItem{
					Repo: node.Repo, Number: node.Number, Title: node.Title,
				})
				continue
			}
			bump(fmt.Sprintf("status=%q", node.BoardStatus))
			continue
		}

		// Self-repo guard (#292): never dispatch an issue belonging to the
		// repository that built the RUNNING binary — a stage editing that
		// repo can be destroyed by the unfixed version of itself (#289).
		// Placed after the label/board gates so only an issue that would
		// otherwise dispatch raises a card. The refusal is visible (fyi
		// card + rejection reason), never a silent skip; the escape hatch
		// is autonomous.allow_self_repo / --allow-self-repo.
		if as.selfRepoSlug != "" && !as.config.AllowSelfRepo && strings.EqualFold(node.Repo, as.selfRepoSlug) {
			bump("self-repo-refused")
			log.Printf("autonomous: refusing to dispatch %s — it belongs to the running binary's own repo (%s); work it interactively or set autonomous.allow_self_repo (#292)",
				key, as.selfRepoSlug)
			as.raiseSelfRepoRefusal(node.Repo, node.Number, node.Title)
			selfRepoObserved = append(selfRepoObserved, keySelfRepoRefusal(node.Repo, node.Number))
			continue
		}

		// Skip issues whose OPEN PR is BLOCKED (a failing required check or
		// branch-protection rule). The work already shipped a PR; re-running the
		// entire pipeline can't clear a repo-config block — only a human can, by
		// fixing the check or the required-checks config. Without this guard a
		// failed pr-merge reverts the issue to Ready and it re-runs every cycle,
		// burning tokens on a PR that still can't merge. The set is refreshed on
		// fresh graph builds (refreshBlockedReadyPRs); this is a pure lookup, no
		// GitHub call. Self-healing: once the PR unblocks/merges/closes it leaves
		// the set on the next fresh scan and the issue is eligible again.
		if blockedPRSet[key] {
			bump("open-pr-blocked")
			log.Printf("autonomous: skipping %s — open PR is BLOCKED (required check / branch protection; needs human, no retry can clear)", key)
			continue
		}

		// Check if all dependencies are satisfied. An OPEN dep blocks dispatch
		// whatever its board status (#2706); see evaluateDeps.
		blocked := false
		var blocker, blockerStatus, blockerEdge string
		offBoard, unvalidated := false, false
		if res := evaluateDeps(adj[key], g, resolvedDepStates, depValidation); res.blocked {
			blocked = true
			blocker = res.blocker
			blockerStatus = res.status
			offBoard = res.offBoard
			unvalidated = res.unvalidated
			blockerEdge = describeEdgeSource(g, key, res.blocker)
		}
		if blocked {
			reason := "blocked-by-open-dep"
			if unvalidated {
				reason = "blocked-by-unvalidated-dep"
				log.Printf("autonomous: blocked %s by dep %s (%s, edge=%s)", key, blocker, blockerStatus, blockerEdge)
			} else if offBoard {
				reason = "blocked-by-offboard-dep"
				log.Printf("autonomous: blocked %s by off-board dep %s (%s, edge=%s) — this blocker is not on any project board; fix board hygiene (add it to a board, or correct/remove the blockedBy edge)",
					key, blocker, blockerStatus, blockerEdge)
			} else {
				log.Printf("autonomous: blocked %s by open dep %s (status=%q, edge=%s)",
					key, blocker, blockerStatus, blockerEdge)
			}
			bump(reason)
			continue
		}

		// Epic-level cascade: if this node's parent epic has an open blockedBy,
		// treat the sub-issue as blocked too. This prevents out-of-order
		// execution when epics are wired with blockedBy dependencies but their
		// sub-issues have no individual blockers. Opt-out via
		// DisableEpicBlockedByCascade in AutonomousConfig. The epic is keyed
		// in its own repository (Node.EpicID), never by number in the
		// sub-issue's (#2350).
		if epicID, isSub := node.EpicID(); !as.config.DisableEpicBlockedByCascade && isSub {
			epicKey := g.NodeKey(epicID)
			if epicNode, ok := g.Nodes[epicKey]; ok && strings.EqualFold(epicNode.State, "OPEN") {
				gating, ownSubs := epicCascadeDeps(g, adj, epicKey)
				if len(ownSubs) > 0 && !ownSubEdgeLogged[epicKey] {
					ownSubEdgeLogged[epicKey] = true
					log.Printf("autonomous: ignoring epic %s's edges to its own sub-issues %v in the cascade — an epic blocked by its child is a data defect, not a gate (#1937)",
						epicKey, ownSubs)
				}
				if res := evaluateDeps(gating, g, resolvedDepStates, depValidation); res.blocked {
					blocked = true
					blocker = res.blocker
					offBoard = res.offBoard
					blockerEdge = describeEdgeSource(g, epicKey, res.blocker)
					prefix := "(via epic " + epicRefFor(node, epicID) + ") "
					if res.offBoard {
						prefix = "(via epic " + epicRefFor(node, epicID) + ", off-board) "
					}
					blockerStatus = prefix + res.status
				}
			}
		}
		if blocked {
			reason := "blocked-by-epic-dep"
			if offBoard {
				reason = "blocked-by-offboard-epic-dep"
			}
			bump(reason)
			log.Printf("autonomous: blocked %s by epic dep %s (status=%q, edge=%s)",
				key, blocker, blockerStatus, blockerEdge)
			continue
		}

		// Count downstream unblocks
		unblockCount := len(revAdj[key])

		countIn(node.Repo).dispatchable++
		candidates = append(candidates, CandidateItem{
			Repo:         node.Repo,
			Number:       node.Number,
			Title:        node.Title,
			Priority:     node.Priority,
			Size:         node.Size,
			Labels:       node.Labels,
			BoardStatus:  node.BoardStatus,
			OnCritPath:   critPathSet[key],
			UnblockCount: unblockCount,
			AuthorLogin:  node.AuthorLogin,
			// A truncated label page cannot prove the approval label absent.
			LabelsTruncated: node.LabelsTruncated,
			OpenPRNumber:    readyOpenPRSet[key],
		})
	}

	// The scan is complete, so every owner-action card the producer still holds
	// open for an issue it did NOT just see describes a handoff that is over.
	as.autoResolveAttention(producerOwnerActionHandoff, ownerActionObserved)
	// Same contract for self-repo refusals (#292): a card whose issue the
	// scan no longer refuses (closed, moved off Ready, override enabled)
	// retracts itself instead of waiting out a TTL.
	as.autoResolveAttention(producerSelfRepoRefusal, selfRepoObserved)

	// Holds that would otherwise be silent (#3081): a Ready issue held only by
	// a dependency closed without the validation marker, and a cycle of open
	// blockedBy edges. Both read the whole graph, not just the nodes this loop
	// reached, so their observed sets are complete and their cards retract
	// soundly.
	as.reconcileUnvalidatedDependencies(g, adj, resolvedDepStates, depValidation)
	as.reconcileDependencyCycles(g, now)

	// Dangling epic gate warning: when cascade is disabled, warn if an epic has
	// an open blockedBy but one or more of its sub-issues became candidates.
	// When cascade is enabled this situation is structurally impossible.
	if as.config.DisableEpicBlockedByCascade {
		candidateSet := make(map[string]bool, len(candidates))
		for _, c := range candidates {
			candidateSet[fmt.Sprintf("%s#%d", c.Repo, c.Number)] = true
		}
		for _, node := range g.Nodes {
			if node.EpicNumber != 0 {
				continue // only inspect epics, not sub-issues
			}
			isEpicNode := false
			for _, label := range node.Labels {
				if strings.EqualFold(label, "type:epic") {
					isEpicNode = true
					break
				}
			}
			if !isEpicNode || !strings.EqualFold(node.State, "OPEN") {
				continue
			}
			epicKey := g.NodeKey(node.ID())
			gating, _ := epicCascadeDeps(g, adj, epicKey)
			hasOpenBlocker := evaluateDeps(gating, g, resolvedDepStates, depValidation).blocked
			if !hasOpenBlocker {
				continue
			}
			// Find candidates that are sub-issues of this epic, in whichever
			// repository each lives (#2350).
			var danglingKeys []string
			for _, c := range candidates {
				subKey := fmt.Sprintf("%s#%d", c.Repo, c.Number)
				if !candidateSet[subKey] {
					continue
				}
				subNode, ok := g.Nodes[subKey]
				if ok && subNode.IsSubIssueOf(node) {
					danglingKeys = append(danglingKeys, subKey)
				}
			}
			if len(danglingKeys) > 0 {
				log.Printf("autonomous: WARNING dangling epic gate: epic %s has open blockedBy but sub-issues are schedulable: %v",
					epicKey, danglingKeys)
			}
		}
	}

	// Persist + log the rejection breakdown so 0-candidate cycles are never
	// opaque again. The summary always logs (even with non-zero candidates) so
	// the user can answer "why isn't issue X being picked up?" without
	// instrumenting the binary every time.
	as.mu.Lock()
	as.state.LastRejectionReasons = rejected
	as.state.InReviewWithoutPR = inReviewWithoutPR
	as.state.LastCandidateCount = len(candidates)
	as.state.LastNodeCount = len(g.Nodes)
	as.mu.Unlock()
	if len(rejected) > 0 {
		// Stable, sorted output: "blocked-by-open-dep=4, epic=8, status=\"In progress\"=2"
		keys := make([]string, 0, len(rejected))
		for k := range rejected {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%d", k, rejected[k]))
		}
		log.Printf("autonomous: prioritize rejected %d/%d nodes: %s",
			len(g.Nodes)-len(candidates), len(g.Nodes), strings.Join(parts, ", "))
	}

	as.logRepoContributions(contrib)

	// Sort by priority rules:
	// 0. Board status (Ready > Backlog — Ready always dispatched first)
	// 1. Higher priority (P0 > P1 > P2 > P3) — explicit priority dominates
	//    everything below. A P0 item sitting Ready MUST be picked before a
	//    P1 item, regardless of how favorable that P1 looks on the critical
	//    path or focus lens. Issue #3396: GitLab forge sub-issues (#3349
	//    epic) form a long sequential chain → every sub-issue ends up "on
	//    the critical path" → P1 GitLab work was dispatching while standalone
	//    P0 items (audit-log 404, telemetry consent) sat Ready for hours.
	// 2. Critical path items first (within the same priority)
	// 3. Focus alignment (higher boost = higher priority within non-crit items)
	// 4. Smaller size first (faster unblock cycle)
	// 5. Higher unblock count (items that unblock the most downstream work)
	sort.Slice(candidates, func(i, j int) bool {
		// 0. Board status: Ready items always before Backlog items
		iReady := isReadyStatus(candidates[i].BoardStatus)
		jReady := isReadyStatus(candidates[j].BoardStatus)
		if iReady != jReady {
			return iReady // Ready items first
		}
		// 1. Priority — explicit P0/P1/P2/P3 label dominates all heuristics below.
		pi := candidatePriorityRank(candidates[i].Priority)
		pj := candidatePriorityRank(candidates[j].Priority)
		if pi != pj {
			return pi < pj // lower rank = higher priority
		}
		// 2. Critical path (within the same priority)
		if candidates[i].OnCritPath != candidates[j].OnCritPath {
			return candidates[i].OnCritPath
		}
		// 3. Focus alignment
		boostI := as.focusAlignmentScore(&candidates[i], activeLens)
		boostJ := as.focusAlignmentScore(&candidates[j], activeLens)
		if boostI != boostJ {
			return boostI > boostJ // higher boost first
		}
		// 4. Size (smaller first)
		si := depgraph.SizeWeight(candidates[i].Size)
		sj := depgraph.SizeWeight(candidates[j].Size)
		if si != sj {
			return si < sj
		}
		// 5. Unblock count (higher first)
		if candidates[i].UnblockCount != candidates[j].UnblockCount {
			return candidates[i].UnblockCount > candidates[j].UnblockCount
		}
		// Tie-break: lower issue number (older first)
		return candidates[i].Number < candidates[j].Number
	})

	return candidates
}

// candidatePriorityRank maps priority string to a numeric rank (lower = higher priority).
func candidatePriorityRank(p string) int {
	switch strings.ToUpper(strings.TrimSpace(p)) {
	case "P0":
		return 0
	case "P1":
		return 1
	case "P2":
		return 2
	case "P3":
		return 3
	default:
		return 4
	}
}

// enqueueItem adds an item to the existing scheduler's queue and starts it.
// dispatchStop is what dispatchStopFor found.
type dispatchStop int

const (
	dispatchClear         dispatchStop = iota
	dispatchStopFleet                  // end the dispatch loop
	dispatchStopRepo                   // skip this candidate; other repositories go on
	dispatchStopPlanPause              // as dispatchStopRepo: the plan pause holds the repository
)

// dispatchStopFor re-reads what may have stopped a dispatch since the cycle
// began. The loop asks twice per candidate: on arrival, and after pre-dispatch
// refinement, immediately before the run starts (#2865). remaining counts this
// candidate and those after it.
func (as *AutonomousScheduler) dispatchStopFor(item CandidateItem, remaining int) dispatchStop {
	as.mu.Lock()
	stopRequested := as.stopRequested
	statusNow := as.state.Status
	// #1148: a terminal stage failure is evidence about one repo, so it stops
	// that repo and nothing else. Skipping rather than ending the loop is the
	// whole difference between a repo-scoped halt and a fleet-wide pause. Runs
	// already in flight are untouched: the loop only starts new ones.
	haltedRepo := repoPaused(as.state, item.Repo)
	as.mu.Unlock()
	switch {
	case stopRequested:
		log.Printf("autonomous: stop requested mid-cycle — skipping %d remaining dispatches", remaining)
		return dispatchStopFleet
	case statusNow != "running":
		log.Printf("autonomous: status changed mid-cycle to %q — skipping %d remaining dispatches",
			statusNow, remaining)
		return dispatchStopFleet
	case haltedRepo:
		log.Printf("autonomous: skipping %s#%d — repository halted awaiting triage (Resume %s to continue)",
			item.Repo, item.Number, item.Repo)
		return dispatchStopRepo
	}
	// #4245: the repository waits on a funding decision. The issue stays on the
	// board, charged nothing. Read outside as.mu: it reads files. Each
	// repository is asked once per cycle; a hold that starts later in the cycle
	// is met at the stage gate.
	held, asked := as.keyHeldThisCycle[item.Repo]
	if !asked && as.scheduler != nil {
		var why string
		if held, why = as.scheduler.ProviderKeyHeld(item.Repo); held {
			log.Printf("autonomous: skipping %s#%d and the rest of %s — %s", item.Repo, item.Number, item.Repo, why)
		}
		if as.keyHeldThisCycle == nil {
			as.keyHeldThisCycle = map[string]bool{}
		}
		as.keyHeldThisCycle[item.Repo] = held
	}
	if held {
		return dispatchStopRepo
	}
	return as.planPauseStopFor(item, remaining, false)
}

// checkKeyHoldsForCycle settles the funding-decision cards and forgets the last
// cycle's holds, so an answered repository dispatches again (#4245).
func (as *AutonomousScheduler) checkKeyHoldsForCycle() {
	as.scheduler.CheckProviderKeyHolds()
	as.keyHeldThisCycle = nil
}

// enqueueItem dispatches item and reports whether it joined the running set;
// false means it was refused or deferred and started nothing.
func (as *AutonomousScheduler) enqueueItem(ctx context.Context, item CandidateItem) bool {
	// Defense-in-depth for the self-repo guard (#292): every dispatch path
	// funnels through here, so even a candidate that slipped past the
	// prioritize-level gate (or a future path that forgets it) is refused
	// before any work starts. Loud by contract — never a silent skip.
	if as.selfRepoSlug != "" && !as.config.AllowSelfRepo && strings.EqualFold(item.Repo, as.selfRepoSlug) {
		log.Printf("autonomous: enqueueItem REFUSED %s#%d — self-repo guard (#292); work it interactively or set autonomous.allow_self_repo",
			item.Repo, item.Number)
		as.raiseSelfRepoRefusal(item.Repo, item.Number, item.Title)
		return false
	}
	// The eligibility gate (#2130) runs here, before the running set, the
	// dispatcher (local or cloud) or the extension's onDispatch callback sees
	// the item: every autonomous dispatch funnels through this function, and
	// the queue's own check (DequeueIndependentFor) is the backstop for the
	// routes that do not.
	owner, repoName := splitOwnerRepo(item.Repo)
	if d := as.eligibility().decide(ctx, trust.Subject{Owner: owner, Repo: repoName, Number: item.Number,
		Author: item.AuthorLogin, Labels: item.Labels, LabelsComplete: !item.LabelsTruncated}); !d.Eligible {
		log.Printf("autonomous: enqueueItem REFUSED %s#%d — %s", item.Repo, item.Number, d.Reason)
		as.raiseUntrustedAuthorSkip(owner, repoName, item.Number, item.Title, d, "dispatch")
		return false
	}
	log.Printf("autonomous: dispatching %s#%d (%s)", item.Repo, item.Number, item.Title)

	// Add to running set. A headless trigger may have taken the last slot
	// since the fill pass counted: the item then stays on the board for the
	// next cycle (#3708).
	if !as.admitToRunning(item) {
		log.Printf("autonomous: deferring %s#%d — a headless trigger run holds the slot it was counted against", item.Repo, item.Number)
		return false
	}
	as.persistState()

	// Route through the Dispatcher interface when set (preferred path).
	// Falls back to the legacy onDispatch callback or Go scheduler queue.
	if as.dispatcher != nil {
		if _, err := as.dispatcher.Dispatch(ctx, item); err != nil {
			log.Printf("autonomous: dispatcher error for %s#%d: %v", item.Repo, item.Number, err)
		}
		return true
	}

	// Legacy path: dispatch via callback (IPC → TypeScript HeadlessOrchestrator)
	// when available, otherwise enqueue in Go scheduler queue for CLI-only mode.
	ownerPart, repoPart := splitOwnerRepo(item.Repo)
	if as.onDispatch != nil {
		as.onDispatch(ownerPart, repoPart, item.Number, item.Title, item.OpenPRNumber)
	} else {
		as.scheduler.QueueAdd(QueueEntry{
			Repo:         repoPart,
			IssueNumber:  item.Number,
			Priority:     candidatePriorityRank(item.Priority),
			OpenPRNumber: item.OpenPRNumber,
		})
		// The queue run is long-lived (a full pipeline per entry) and carries
		// the cycle context, which cancelBackground cannot reach — so merge the
		// generation context in: whichever parent ends first ends the run, and
		// a drain's join is bounded instead of waiting out the pipeline.
		as.goTracked(func(genCtx context.Context) {
			qctx, qcancel := context.WithCancel(ctx)
			stop := context.AfterFunc(genCtx, qcancel)
			defer stop()
			defer qcancel()
			summary, err := as.scheduler.RunQueue(qctx)
			if err != nil {
				log.Printf("autonomous: queue processing error for %s#%d: %v",
					item.Repo, item.Number, err)
			}
			as.releaseUnstarted(summary)
		})
	}
	return true
}

// releaseUnstarted takes the entries a queue pass refused before any run
// started (a funding hold, #4245, an open blocker, an ineligible issue) out of
// the running set. No completion callback fires for them, so each would hold
// its slot until a restart. Nothing is recorded as failed.
func (as *AutonomousScheduler) releaseUnstarted(summary QueueRunSummary) {
	released := false
	as.mu.Lock()
	for _, o := range summary.Outcomes {
		if o.Ran {
			continue
		}
		kept := make([]RunningItem, 0, len(as.state.Running))
		for _, r := range as.state.Running {
			// The queue entry carries the bare slug.
			if r.Number == o.IssueNumber && (r.Repo == o.Repo || strings.HasSuffix(r.Repo, "/"+o.Repo)) {
				log.Printf("autonomous: %s#%d did not start — %s", r.Repo, r.Number, o.Detail)
				released = true
				continue
			}
			kept = append(kept, r)
		}
		as.state.Running = kept
	}
	as.mu.Unlock()
	if released {
		as.persistState()
		as.wakeSlotPool()
	}
}

// onPipelineComplete is called when a pipeline run finishes.
// It updates state, records the outcome with safety rails, and triggers an
// immediate re-scan for cascade unblocks.
//
// conflictRestart is the LEGACY fresh-branch conflict-restart signal. As of
// #4072 the primary conflict path is the branch-preserving conflict-recovery
// loop, which resolves the conflict WITHIN a single pipeline run by rewinding to
// feature-dev (scheduler.go) — pr-merge no longer emits conflict-restart-{N}.json
// for the recoverable case, so the TypeScript layer no longer force-deletes the
// remote branch and conflictRestart arrives false. When conflictRestart IS true
// (a residual fresh-branch signal), the circuit breaker is still NOT incremented
// for the first MaxConflictRestarts attempts, after which the issue falls
// through to regular failure handling. Either way the branch is preserved for
// the dev re-dispatch unless an explicit fresh-branch signal is present.
//
// failureDetail is the raw failure text (kill marker, error envelope) used to
// extract `resetsAt=<unix>` for quota-exhausted failures so the global
// Anthropic-quota cooldown runs until the actual bucket reset (#3431).
// Optional — empty falls back to a 1-hour floor.
//
// merged is the post-merge ground-truth breadcrumb (#1969):
// true when this run's own PR was confirmed MERGED before a LATER stage
// failed (RuntimeState.MergedCommitSha != ""). scheduler.go's runPipeline
// terminal defer computes and acts on the equivalent signal for its OWN
// board write (shouldSkipBoardRevert) before this callback ever fires, but
// that defer's skip does not carry over here — this function independently
// increments failure counters, feeds the cascade breaker, and reverts the
// board in the GENERIC branch, so a merged run's later-stage failure must
// tell THIS function too, or it relitigates a verdict the forge already
// gave (#1650: PR #1966 merged, spike-materialize failed downstream). Always
// false from the extension/IPC path (NotifyComplete) — that breadcrumb has
// no extension-side equivalent.
func (as *AutonomousScheduler) onPipelineComplete(repo string, issue int, success bool, conflictRestart bool, terminalFailureKind string, failureDetail string, merged bool) {
	// No runtime reaches this entry, so the run is booked as on the default
	// login: a billing rejection keeps the fleet-wide pause (#3925), and a
	// quota rejection's cooldown is not lifted by a stored key (#4387).
	as.completeRun(repo, issue, runCompletion{
		Success: success, ConflictRestart: conflictRestart, TerminalKind: terminalFailureKind,
		FailureDetail: failureDetail, Merged: merged, ProviderKey: completionProviderKey{}, QuotaOffPlan: true,
	})
}

// runCompletion is what a finished run reports to completeRun.
type runCompletion struct {
	Success         bool
	ConflictRestart bool
	TerminalKind    string
	FailureDetail   string
	Merged          bool
	// PartialNoOp is the structured booking of a partial-delivery no-op
	// (#3487). Only the two entries that carry that signal set it: the Run
	// callback and NotifyComplete.
	PartialNoOp bool
	// ProviderKey is the stored provider key the failed stage ran on, zero
	// for the default login (#3925). A billing rejection on a key pauses the
	// key's scope; on the default login it pauses the fleet (#3769).
	ProviderKey completionProviderKey
	// QuotaOffPlan says a quota rejection did not come from the subscription
	// plan (quotaOffPlan), so no stored key lifts the cooldown it causes.
	QuotaOffPlan bool
}

// completionProviderKey identifies a stored provider key by fingerprint,
// never key material, with the repositories its scope covers (#3925).
type completionProviderKey struct {
	Provider    string
	Fingerprint string
	Repos       []string
}

// Keyed reports whether the stage ran on a stored key.
func (k completionProviderKey) Keyed() bool { return k.Fingerprint != "" }

// providerKeyForCompletion returns the stored key the failed stage of
// runtime ran on. Only a provider_billing failure on a stage recorded as
// stored_key returns one; everything else is the default login.
func providerKeyForCompletion(runtime *state.RuntimeState, success bool, terminalKind string) completionProviderKey {
	if success || runtime == nil || terminalKind != TerminalKindProviderBilling {
		return completionProviderKey{}
	}
	snap := runtime.Snapshot()
	auth, ok := runtime.ProviderAuthFor(snap.Stage)
	if !ok || auth.Auth != string(providerkey.AuthStoredKey) || auth.Fingerprint == "" {
		return completionProviderKey{}
	}
	return completionProviderKey{Provider: auth.Provider, Fingerprint: auth.Fingerprint, Repos: providerKeyScopeRepos(auth.ScopeRepos, snap.Repo)}
}

// completeRun is onPipelineComplete with the partial-delivery no-op booking.
func (as *AutonomousScheduler) completeRun(repo string, issue int, c runCompletion) {
	success, conflictRestart, terminalFailureKind := c.Success, c.ConflictRestart, c.TerminalKind
	failureDetail, merged, partialNoOp := c.FailureDetail, c.Merged, c.PartialNoOp
	// Read the out-of-scope finding before taking as.mu: resolving the run
	// root may shell out, and nothing here may block under the lock (#2895).
	outOfScopeFinding := false
	if !success && IsOutOfScopeBlockedOutcome(failureDetail) {
		_, outOfScopeFinding = as.blockedFindingFor(repo, issue)
	}
	// Mark a billing-rejected stored key exhausted before the lock: the
	// ledger write is file I/O (#2895, #3925).
	keyedBilling := !success && terminalFailureKind == TerminalKindProviderBilling && c.ProviderKey.Keyed()
	if keyedBilling {
		as.providerKeyGate().MarkFingerprintBillingRejected(c.ProviderKey.Fingerprint, fmt.Sprintf("%s#%d", repo, issue))
	}

	// Runs after the deferred unlock: the run below leaves state.Running.
	defer as.wakeSlotPool()
	as.mu.Lock()
	defer as.mu.Unlock()

	now := time.Now().UTC().Format(time.RFC3339)

	// Cascade trip outcome (#3605 bullet C). Hoisted to function scope so the
	// safety-rails block at the end of the function can preserve the cascade
	// trip reason on the persisted Safety state. Set inside the failure
	// branch below; otherwise stays zero-valued and the safety-rails block
	// is a no-op for cascade purposes.
	cascadeTripped := false
	// productFault is set when the cascade breaker trips on a window whose
	// failures all share one terminal kind (#1487): the defect is the
	// pipeline's, so this failure does not consume the issue's lifetime cap.
	productFault := false
	cascadeTripReason := ""

	// Remove from running
	filtered := as.state.Running[:0]
	var title string
	for _, r := range as.state.Running {
		if r.Number == issue && r.Repo == repo {
			title = r.Title
			continue
		}
		filtered = append(filtered, r)
	}
	as.state.Running = filtered

	if success && terminalFailureKind == TerminalKindResumeNoOp {
		success = false
		failureDetail = "the run resumed at pr-merge, found the PR already merged and left the issue open"
	}

	if success {
		as.state.Completed = append(as.state.Completed, CompletedItem{
			Repo:        repo,
			Number:      issue,
			Title:       title,
			CompletedAt: now,
		})
		// Record closure timestamp to guard against GitHub read-after-write
		// race in reconcileStateAgainstGraph (Issue #3661).
		if as.recentClosures == nil {
			as.recentClosures = make(map[string]time.Time)
		}
		key := fmt.Sprintf("%s#%d", repo, issue)
		as.recentClosures[key] = time.Now()
		// Clear all backoff/conflict counts on success.
		// (key already computed above)
		if as.perIssueFailureCount != nil {
			delete(as.perIssueFailureCount, key)
		}
		if as.retryBackoff != nil {
			delete(as.retryBackoff, key)
		}
		if as.conflictRestartCount != nil {
			delete(as.conflictRestartCount, key)
		}
		// #3020: A successful completion clears the lifetime failure count
		// for this issue too — it's no longer chronically broken.
		if as.state.LifetimeIssueFailures != nil {
			delete(as.state.LifetimeIssueFailures, key)
		}
		// #2607: the run that succeeded saw its own PR; nothing is left to recheck.
		as.removePRRecheckLocked(repo, issue)
		// A run cannot complete while the architecture gate is blocking it, so
		// success proves the approval landed — including approval granted
		// out-of-band via the label, which never touches the card.
		as.dispatchAttention(func() { as.retractArchitectureApproval(repo, issue) })
		// A run that succeeded is not parked behind its PR any more (#3345).
		as.dispatchAttention(func() { as.retractPrMergeParked(repo, issue) })
		log.Printf("autonomous: completed %s#%d — triggering cascade re-scan + promotion", repo, issue)

		// Promote newly-unblocked downstream issues from Backlog → Ready.
		// This runs in a goroutine because it makes network calls (graph build +
		// MoveStatus) and we're holding the mutex.
		as.goTrackedBoardOp(func(genCtx context.Context) { as.promoteUnblockedToReady(genCtx, repo, issue) })
	} else {
		key := fmt.Sprintf("%s#%d", repo, issue)

		// #1969: the forge already gave a
		// verdict this failure must not relitigate. merged is true only when
		// the run's own PR was confirmed MERGED (scheduler.go's
		// verifyPRMergeForStage / RuntimeState.MergedCommitSha, the
		// ground-truth breadcrumb) before a LATER stage failed — the
		// shouldSkipBoardRevert condition scheduler.go's own runPipeline
		// terminal defer already applies to its OWN board write. That defer
		// runs and returns before as.onPipelineComplete is ever called
		// (scheduler.go's callback fires after it), so its skip does not
		// reach this wrapper: this wrapper carries no memory of the previous
		// call and independently increments perIssueFailureCount,
		// LifetimeIssueFailures, feeds the cascade breaker, and reverts the
		// board to Ready in the GENERIC branch (below) for exactly this
		// shape of run (#1650's own repro: PR #1966 merged, spike-materialize
		// failed downstream because it was unregistered — Ask 1 of the same
		// issue). Same remedy, same reasoning as branch_forked/
		// commit_orphaned above: no lifetime-cap increment, no cascade feed (a
		// merged run says nothing about the health of the factory), no board
		// revert. The Action Center card (raised below via
		// recordFailureLocked) is the way back in, not an automatic retry
		// that would re-dispatch the issue into redoing already-shipped work.
		if merged {
			detail := failureDetail
			if detail == "" {
				detail = "a later stage failed after this run's own PR was confirmed merged"
			}
			as.recordFailureLocked(repo, issue, title, now, detail, terminalFailureKind)
			log.Printf("autonomous: %s#%d failed at %s but the run's PR already merged — "+
				"skipping failure accounting, cascade feed and board revert (left for human triage, queue continues) — %s",
				repo, issue, terminalFailureKind, detail)
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			return
		}

		// LEGACY fresh-branch conflict restart (#4072 gating). The modern
		// conflict path resolves in-place via the conflict-recovery loop's
		// feature-dev rewind WITHIN the run, so a successful resolution returns
		// here with success=true (handled above) and an exhausted/failed
		// resolution returns with conflictRestart=false → the normal failure
		// path below surfaces it as a true failure (#4073 turns that into a
		// stuck-epic signal). This branch only fires for a residual fresh-branch
		// signal, which the current pr-merge skill no longer emits. When it does
		// fire, don't count toward the circuit breaker for the first
		// MaxConflictRestarts attempts — concurrent-branch collisions are
		// infrastructure, not code failures.
		if conflictRestart {
			if as.conflictRestartCount == nil {
				as.conflictRestartCount = make(map[string]int)
			}
			as.conflictRestartCount[key]++
			restartNum := as.conflictRestartCount[key]

			if restartNum < MaxConflictRestarts {
				// Re-queue with minimal backoff — the branch collision is self-healing
				// once the TypeScript layer creates a fresh branch from current main.
				as.recordFailureLocked(repo, issue, title, now,
					fmt.Sprintf("conflict restart #%d — fresh branch will be created", restartNum), terminalFailureKind)
				// Short backoff: 30s so the fresh branch is ready before the next scan.
				as.scheduleRetryLocked(key, "conflict_restart",
					fmt.Sprintf("branch collision — fresh branch will be created (restart #%d)", restartNum),
					time.Now().Add(30*time.Second))
				log.Printf("autonomous: conflict restart #%d/%d for %s — skipping circuit breaker, retry in 30s",
					restartNum, MaxConflictRestarts, key)
				// Skip circuit-breaker increment — fall through to re-scan.
				as.persistStateLocked()
				select {
				case as.rescanCh <- struct{}{}:
				default:
				}
				return
			}

			// Exceeded max conflict restarts — treat as a genuine failure.
			log.Printf("autonomous: %s exceeded %d conflict restarts, treating as true failure",
				key, MaxConflictRestarts)
		}

		// Environmental GitHub-API quota exhaustion at pipeline-start (#3896).
		// The preflight refused to launch because the GitHub REST/GraphQL
		// bucket was below headroom. Like the Anthropic quota path this is
		// environmental and transient (bucket resets within the hour): apply a
		// GLOBAL GitHub-quota cooldown until reset so no other Ready item keeps
		// dispatching into the same exhausted bucket, revert the issue to Ready,
		// and do NOT count it toward the lifetime-failure cap. The reset time
		// comes from the live tracker reading (refreshed from X-RateLimit-* on
		// the failing run's gh calls); when unavailable the helper floors it to
		// a one-minute backoff.
		if terminalFailureKind == TerminalKindGitHubQuotaLow {
			_, _, resetAt, ok := as.gitHubQuotaSnapshot()
			if !ok {
				resetAt = time.Now().Add(time.Minute)
			}
			as.recordFailureLocked(repo, issue, title, now,
				"github-quota-low (GitHub API) — environmental, will retry after bucket reset", terminalFailureKind)
			as.scheduleRetryLocked(key, terminalFailureKind,
				"GitHub API quota low — waiting for the rate-limit bucket to reset", resetAt)
			as.applyGitHubQuotaCooldownLocked(resetAt, "pipeline-start preflight: bucket below headroom")
			log.Printf("autonomous: github-quota-low for %s — environmental, retry after %s (no lifetime-cap increment)",
				key, resetAt.UTC().Format(time.RFC3339))
			as.persistStateLocked()
			as.goTrackedBoardOp(func(genCtx context.Context) {
				as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
			})
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			return
		}

		// GitHub unreachable at pipeline-start (#4002) — the connectivity
		// sibling of the quota branch above. The preflight could not reach
		// api.github.com (DNS down, no route), so NO auth or quota state is
		// known and nothing about the issue is at fault. Apply the SHORT
		// global cooldown (every repo is equally unreachable; dispatching
		// other Ready items would fail the same preflight), revert the issue
		// to Ready, and do NOT count it toward the lifetime-failure cap.
		// Writing the shared QuotaCooldownUntil field also arms the #3444
		// pause-decline guard, so a racing haltQueueOnSlotFailure cannot
		// pause the queue over the blip.
		if terminalFailureKind == TerminalKindGitHubNetworkOutage {
			resetAt := time.Now().Add(githubNetworkOutageCooldown)
			as.recordFailureLocked(repo, issue, title, now,
				"github-network-outage (api.github.com unreachable) — environmental, will retry after cooldown", terminalFailureKind)
			as.scheduleRetryLocked(key, terminalFailureKind,
				"api.github.com unreachable — network outage", resetAt)
			as.applyGitHubQuotaCooldownLocked(resetAt, "pipeline-start preflight: api.github.com unreachable (network outage)")
			log.Printf("autonomous: github-network-outage for %s — environmental, retry after %s (no lifetime-cap increment, no pause)",
				key, resetAt.UTC().Format(time.RFC3339))
			as.persistStateLocked()
			as.goTrackedBoardOp(func(genCtx context.Context) {
				as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
			})
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			return
		}

		// A stage-declared BLOCKED / not-pipeline-actionable outcome that
		// quotes another tool's usage-limit text is not an Anthropic quota
		// failure: the stage's own adapter worked well enough to reach a
		// verdict. Demote the kind before it reaches the GLOBAL cooldown
		// below (#2551).
		if demoted, ok := DemoteEnvironmentalKindForOutcome(terminalFailureKind, failureDetail); ok {
			log.Printf("autonomous: %s quota kind demoted — stage-declared BLOCKED outcome quotes quota text; no global cooldown (%s → %s)",
				key, terminalFailureKind, demoted)
			terminalFailureKind = demoted
		}

		// A warning is not a rejection: whatever produced this kind, a failure
		// with only `allowed_warning` behind it must not suspend dispatch.
		if demoted, ok := DemoteWarningOnlyQuotaKind(terminalFailureKind, failureDetail); ok {
			log.Printf("autonomous: %s quota kind demoted — warning-only, no hard signal; no global cooldown (%s → %s)",
				key, terminalFailureKind, demoted)
			terminalFailureKind = demoted
		}

		// The demoted BLOCKED outcome is held for this one issue as a
		// non-fault outcome, like not_pipeline_actionable below: no retry, no
		// cooldown, no lifetime-cap increment, no board revert — the extension
		// already parked the issue with its blocked finding (#2551).
		if terminalFailureKind == TerminalKindBlockedOutcomeHold {
			as.recordFailureLocked(repo, issue, title, now, failureDetail, terminalFailureKind)
			log.Printf("autonomous: %s blocked by its stage (non-failure) — held, no retry, no cooldown, no lifetime-cap increment", key)
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			return
		}

		// A stage that stopped because the issue is blocked on out-of-scope
		// work, and recorded the finding, behaved correctly. Book it as a
		// non-fault outcome: no cascade feed, no backoff or retry, no
		// lifetime-cap increment, no board revert. It is not held — the
		// finding on disk defers dispatch, and clearing it re-admits the
		// issue. Without a finding nothing defers the next dispatch, so the
		// general charged path below still applies (#2895).
		if outOfScopeFinding && terminalFailureKind != TerminalKindNotPipelineActionable {
			terminalFailureKind = TerminalKindOutOfScopeBlocked
			as.recordFailureLocked(repo, issue, title, now, failureDetail, terminalFailureKind)
			log.Printf("autonomous: %s blocked on out-of-scope work (non-failure) — finding recorded, no lifetime-cap increment, no backoff; clearing the finding re-admits it", key)
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			return
		}

		// Environmental Anthropic-API failures (#3398 stream_idle_timeout,
		// #3386 rate_limit_quota_exhausted): cause is the upstream API, not
		// the issue. Re-dispatching under the same conditions would burn
		// another full run's worth of tokens and very likely re-fail the
		// same way. Apply a 1-hour per-issue backoff and — critically — a
		// GLOBAL cooldown that suspends ALL dispatches until the bucket
		// resets, so other Ready items don't continue feeding work into
		// the same exhausted quota window (Issue #3431). Exempt the
		// failure from the lifetime-failure cap and the per-issue session
		// counter so the issue is treated as cleanly retryable once API
		// conditions recover.
		if terminalFailureKind == TerminalKindStreamIdleTimeout ||
			terminalFailureKind == TerminalKindRateLimitQuotaExhausted {
			label := "stream-idle-timeout"
			if terminalFailureKind == TerminalKindRateLimitQuotaExhausted {
				label = "rate-limit-quota-exhausted"
			}
			as.recordFailureLocked(repo, issue, title, now,
				fmt.Sprintf("%s (Anthropic API) — environmental, will retry after 1h", label), terminalFailureKind)
			as.scheduleRetryLocked(key, terminalFailureKind, label, time.Now().Add(streamIdleTimeoutBackoff))
			// #3431: GLOBAL cooldown derived from the failure-text resetsAt
			// hint when present (preferred — runs until the actual bucket
			// reset), or the streamIdleTimeoutBackoff floor as a fallback.
			planCause := terminalFailureKind == TerminalKindRateLimitQuotaExhausted && !c.QuotaOffPlan
			as.applyQuotaCooldownLocked(label, key, failureDetail, planCause)
			// #4425: no stage may start during the pause, so the pause itself
			// asks for the funding decision. Spawned: as.mu is held here, and
			// the check reads the keychain and files.
			if planCause && as.scheduler != nil {
				as.goTracked(as.askPlanPauseFunding)
			}
			log.Printf("autonomous: %s for %s — environmental failure, retry in %v (no lifetime-cap increment)",
				label, key, streamIdleTimeoutBackoff)
			as.persistStateLocked()
			as.goTrackedBoardOp(func(genCtx context.Context) {
				as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
			})
			// Trigger an immediate re-scan so other unblocked items proceed
			// while this one waits out its backoff.
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			// Short-circuit: skip the rest of the failure-recording path
			// so safety rails / persist / re-scan don't double-fire below.
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			return
		}

		// A kill the scheduler itself issued is never the issue's fault
		// (#1487). Two stages in flight when an operator pressed Stop exited
		// 143 with no classified kind, were recorded as bare pipeline
		// failures, took their issues to 1/2 on the lifetime cap and — with
		// one unrelated failure — tripped the cascading-failures breaker and
		// halted the fleet the operator had only asked to pause.
		//
		// Two structural predicates, deliberately independent. The stage's own
		// `Cancelled` (via TerminalKindOperatorStop, set in runPipeline) is the
		// precise one but reaches only the CLI-mode executor; `stopRequested`
		// catches every other teardown shape, including a stage killed by the
		// process going down around it, and is safe to read broadly because it
		// is cleared by Run() at startup and is true only between Stop() and
		// the next start. Neither is derived from error text: a SIGTERM'd
		// process's last words are its own, not a description of why it died.
		//
		// Recorded, reverted to Ready and left alone: NO lifetime increment, NO
		// cascade feed, NO safety-rails failure, and no backoff — the stop is
		// what stops re-dispatch, and once the operator resumes, the issue
		// should be immediately eligible again.
		//
		// A kind that already carries a human hold (HoldForTerminalKind) is
		// exempt from the `stopRequested` half (#2577). That kind is the run's
		// own verdict, such as an architecture-approval halt. It is not a stage
		// the teardown killed. Rewriting it to operator_stop reverted the issue
		// to Ready with no Action Center card, and the next dispatch paid for a
		// second planning pass that halted at the same gate. A kill still
		// reaches here as TerminalKindOperatorStop through `Cancelled`.
		if terminalFailureKind == TerminalKindOperatorStop ||
			(as.stopRequested && HoldForTerminalKind(terminalFailureKind) == HoldNone) {
			terminalFailureKind = TerminalKindOperatorStop
			as.recordFailureLocked(repo, issue, title, now,
				"stopped by the operator — not a failure of this issue", terminalFailureKind)
			log.Printf("autonomous: %s was stopped by the operator — no lifetime-cap increment, no cascade-breaker feed",
				key)
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			as.goTrackedBoardOp(func(genCtx context.Context) {
				as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
			})
			return
		}

		// A stage that lost more than HostSleepThreshold to host sleep (#3136)
		// failed because a wall-clock limit expired while the machine slept,
		// not because of anything in the issue. Same recovery as a stall kill:
		// fixed backoff, NO lifetime-cap increment, NO cascade feed, board back
		// to Ready, no repo halt (PauseRepo declines a slot-failure halt for
		// this kind). The card tells the operator how to keep the host awake.
		if terminalFailureKind == TerminalKindHostSlept {
			as.recordFailureLocked(repo, issue, title, now,
				"host slept during the stage (infrastructure) — will retry after backoff", terminalFailureKind)
			as.scheduleRetryLocked(key, terminalFailureKind, "host slept during the stage", time.Now().Add(stallKillBackoff))
			log.Printf("autonomous: host-slept for %s — infrastructure, retry in %v (no lifetime-cap increment, no repo halt)",
				key, stallKillBackoff)
			as.persistStateLocked()
			as.goTrackedBoardOp(func(genCtx context.Context) {
				as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
			})
			as.dispatchAttention(func() { as.raiseHostSlept(repo, issue, title, failureDetail) })
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			return
		}

		// Stall-kills are transient infrastructure events (agent exceeded its
		// idle or hard-cap threshold, not a code defect). Treat them like
		// stream-idle-timeout: apply a fixed backoff, do NOT increment the
		// lifetime failure cap, and do NOT count toward the per-session circuit
		// breaker. This prevents repeated infrastructure stalls from
		// permanently blocking a valid issue or halting the queue. Without
		// this branch, two stall-kills on the same issue exhaust
		// MaxLifetimeFailuresPerIssue (=2) and require manual triage every
		// time — which defeats the purpose of autonomous mode.
		if terminalFailureKind == TerminalKindStallKill || terminalFailureKind == TerminalKindRunawayProgress ||
			terminalFailureKind == TerminalKindStageCapKill {
			failureNote, retryReason, logLabel := "stall-killed (transient) — will retry after backoff",
				"stage stalled and was killed", "stall-kill"
			if terminalFailureKind == TerminalKindStageCapKill {
				failureNote, retryReason, logLabel = "stage-cap-killed (transient) — will retry after backoff",
					"stage reached its runtime cap and was killed", "stage-cap-kill"
			}
			as.recordFailureLocked(repo, issue, title, now, failureNote, terminalFailureKind)
			as.scheduleRetryLocked(key, terminalFailureKind, retryReason, time.Now().Add(stallKillBackoff))
			log.Printf("autonomous: %s for %s — transient, retry in %v (no lifetime-cap increment)",
				logLabel, key, stallKillBackoff)
			as.persistStateLocked()
			as.goTrackedBoardOp(func(genCtx context.Context) {
				as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
			})
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			return
		}

		// API "Overloaded" (Anthropic 529) is a transient capacity blip — nothing
		// is wrong in our code or the issue, and it clears within minutes. Treat
		// it like a stall-kill: short backoff, NO lifetime-cap increment, NO
		// queue pause, board→Ready so the item re-dispatches. Unlike
		// quota-exhaustion it does NOT apply a global cooldown — only this issue
		// waits out the brief backoff while the rest of the queue keeps flowing.
		// Without this branch the error falls through to subagent_crash and halts
		// the whole queue on a momentary API hiccup. Issue #3835 (WS4).
		//
		// api_connection_lost (#4002) is the transport sibling: the Anthropic
		// stream died on a socket close / DNS failure (local network blip)
		// rather than a 529. Identical recovery — the blip clears on its own
		// within seconds-to-minutes and nothing about the issue is at fault.
		//
		// github_rate_limited (#1391) is the GitHub-side sibling: `gh` was
		// throttled mid-stage by a secondary rate limit, an emptied primary
		// bucket, or a 429. Same recovery for the same reason, and deliberately
		// NOT the github_quota_low branch above — that one waits on a reset time
		// read from the PRIMARY-bucket tracker and applies a global cooldown to
		// it, which is the wrong clock for a secondary throttle (the primary
		// bucket can be full while it is active) and a reset a secondary limit
		// never publishes. Exponential backoff converges without needing one.
		//
		// model_stream_stalled (#2176) is the local-endpoint sibling: one
		// model request went silent past its endpoint's timeout while the
		// server still answers fresh requests.
		//
		// harness_permission_check_unavailable (#3941) is the harness-side
		// sibling: Claude Code's auto-mode permission check was out, so the
		// harness refused tool calls. The issue is not at fault.
		if terminalFailureKind == TerminalKindApiOverloaded ||
			terminalFailureKind == TerminalKindApiConnectionLost ||
			terminalFailureKind == TerminalKindHarnessPermissionCheckUnavailable ||
			terminalFailureKind == TerminalKindModelStreamStalled ||
			terminalFailureKind == TerminalKindGitHubRateLimited {
			label := "api-overloaded (Anthropic 529, transient)"
			switch terminalFailureKind {
			case TerminalKindApiConnectionLost:
				label = "api-connection-lost (Anthropic transport drop, transient)"
			case TerminalKindHarnessPermissionCheckUnavailable:
				// #3941: Claude Code's auto-mode permission check outage.
				label = "harness-permission-check-unavailable (Claude Code auto-mode permission check outage, transient)"
			case TerminalKindModelStreamStalled:
				label = "model-stream-stalled (model request never answered, transient)"
			case TerminalKindGitHubRateLimited:
				label = "github-rate-limited (GitHub API throttle mid-stage, transient)"
			}
			priorAttempts := as.retryBackoff[key].Attempts
			if priorAttempts >= apiOverloadedMaxAttempts {
				// Sustained outage: stop re-dispatching, but per AC3/ADR-001 this
				// must NOT fall through to the generic failure path — a provider
				// outage is never the issue's fault, no matter how many
				// consecutive times it recurs. Deliberately do not call
				// scheduleRetryLocked so the key drops out of retryBackoff /
				// PendingRetry — that absence is the "stopped re-dispatching"
				// signal the dashboard already renders correctly.
				as.recordFailureLocked(repo, issue, title, now,
					label+fmt.Sprintf(" — exceeded %d consecutive transient failures, pausing re-dispatch (no lifetime-cap increment)", apiOverloadedMaxAttempts), terminalFailureKind)
				log.Printf("autonomous: %s for %s exceeded %d consecutive transient failures — pausing re-dispatch, no lifetime-cap increment",
					terminalFailureKind, key, apiOverloadedMaxAttempts)
				if as.retryBackoff != nil {
					delete(as.retryBackoff, key)
				}
				as.persistStateLocked()
				as.goTrackedBoardOp(func(genCtx context.Context) {
					as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
				})
				select {
				case as.rescanCh <- struct{}{}:
				default:
				}
				if as.safetyRails != nil {
					as.safetyRails.RecordNonFaultOutcome(0)
					safetySnap := as.safetyRails.State()
					as.state.Safety = &safetySnap
				}
				as.persistStateLocked()
				return
			}
			backoff := apiOverloadedBackoffFor(priorAttempts)
			as.recordFailureLocked(repo, issue, title, now,
				label+" — will retry after backoff", terminalFailureKind)
			as.scheduleRetryLocked(key, terminalFailureKind, label, time.Now().Add(backoff))
			log.Printf("autonomous: %s for %s — transient, retry in %v (attempt %d, no lifetime-cap increment, no pause)",
				terminalFailureKind, key, backoff, priorAttempts+1)
			as.persistStateLocked()
			as.goTrackedBoardOp(func(genCtx context.Context) {
				as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
			})
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			return
		}

		// Adapter auth pre-flight failure (#312). The pipeline-start auth gate
		// refused to launch — an adapter probe timed out after a retry
		// (transient starvation: several cold `claude auth status` probes fired
		// concurrently right after an autonomous restart and lost the CPU race,
		// though auth was fine) or the adapter CLI is definitively logged out.
		// Either way it is NOT a subagent crash. Route it like the other
		// transient infra kinds: fixed backoff, board → Ready, NO
		// LifetimeIssueFailures increment, and — critically — do NOT feed the
		// cascade breaker (this branch returns before the generic path that
		// records the cascade failure), so three burst false-negatives can't
		// trip the circuit breaker and pause the whole queue over a probe that
		// was never a real crash.
		if terminalFailureKind == TerminalKindAdapterAuthFailed {
			detail := failureDetail
			if detail == "" {
				detail = "adapter auth pre-flight failed (probe timed out or logged out)"
			}
			as.recordFailureLocked(repo, issue, title, now,
				"adapter-auth-failed (retryable infra) — will retry after backoff — "+detail, terminalFailureKind)
			as.scheduleRetryLocked(key, terminalFailureKind, "adapter auth pre-flight failed", time.Now().Add(stallKillBackoff))
			log.Printf("autonomous: adapter_auth_failed for %s — retryable infra, retry in %v (no lifetime-cap increment, no cascade feed, no pause)",
				key, stallKillBackoff)
			as.persistStateLocked()
			as.goTrackedBoardOp(func(genCtx context.Context) {
				as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
			})
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			return
		}

		// Harness tool-call denial (#289). Most commonly a stage that reached
		// for a forbidden foreground `sleep` wait loop; the harness rejects the
		// tool call outright and this is NOT a defect in the work — the stage
		// had turns remaining and could have picked a different approach (e.g.
		// a backgrounded command plus its completion notification) on its very
		// next turn. Pre-fix this fell through to the generic subagent_crash
		// path, permanently killing the run, counting toward
		// LifetimeIssueFailures, and tripping haltQueueOnSlotFailure over a
		// single rejected tool call. Route it like adapter_auth_failed: short
		// backoff, board → Ready, NO LifetimeIssueFailures increment, NO
		// cascade-breaker feed, NO pause — but bounded by
		// permissionDeniedMaxAttempts so a stage that keeps reaching for the
		// same denied pattern eventually stops re-dispatching instead of
		// looping forever.
		if terminalFailureKind == TerminalKindPermissionDenied {
			detail := failureDetail
			if detail == "" {
				detail = "harness denied a tool call (e.g. a forbidden foreground sleep wait loop)"
			}
			priorAttempts := as.retryBackoff[key].Attempts
			if priorAttempts >= permissionDeniedMaxAttempts {
				// Terminal until an operator releases it (#1756). The entry is
				// marked RetryCapped, which holds it (FailedItem.hold): the
				// reconcile keeps it instead of re-admitting it and prioritize
				// skips it. The retryBackoff entry is KEPT, so its Attempts
				// count survives: deleting it read back as 0 on the next
				// lookup, and the cap restarted from scratch every lap.
				as.recordFailureLocked(repo, issue, title, now,
					fmt.Sprintf("permission-denied (harness fault) — exceeded %d consecutive denials, held for an operator (no lifetime-cap increment); fix the stage's denied pattern, then release with `nightgauge autonomous clear-failures %s` — %s", permissionDeniedMaxAttempts, key, detail), terminalFailureKind)
				as.markRetryCappedLocked(repo, issue)
				log.Printf("autonomous: permission_denied for %s exceeded %d consecutive denials — held for an operator, no lifetime-cap increment",
					key, permissionDeniedMaxAttempts)
				as.persistStateLocked()
				as.goTrackedBoardOp(func(genCtx context.Context) {
					as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
				})
				select {
				case as.rescanCh <- struct{}{}:
				default:
				}
				if as.safetyRails != nil {
					as.safetyRails.RecordNonFaultOutcome(0)
					safetySnap := as.safetyRails.State()
					as.state.Safety = &safetySnap
				}
				as.persistStateLocked()
				return
			}
			as.recordFailureLocked(repo, issue, title, now,
				"permission-denied (retryable, harness fault) — will retry after backoff — "+detail, terminalFailureKind)
			as.scheduleRetryLocked(key, terminalFailureKind, detail, time.Now().Add(permissionDeniedBackoff))
			log.Printf("autonomous: permission_denied for %s — retryable harness fault, retry in %v (attempt %d, no lifetime-cap increment, no cascade feed, no pause)",
				key, permissionDeniedBackoff, priorAttempts+1)
			as.persistStateLocked()
			as.goTrackedBoardOp(func(genCtx context.Context) {
				as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
			})
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			return
		}

		// Model rejected by the API with the downgrade ladder exhausted (#42).
		// Mid-run rejections fall back to a weaker tier and the run continues,
		// so reaching here means even the weakest tier was refused — an
		// environmental plan/limit condition, not a code or issue defect.
		// Model-specific usage caps reset on Anthropic's rolling windows, so:
		// quota-length backoff, NO lifetime-cap increment, board → Ready. The
		// next run re-attempts the originally-requested model (downgrades are
		// per-run state and reset).
		if terminalFailureKind == TerminalKindModelUnavailable {
			as.recordFailureLocked(repo, issue, title, now,
				"model unavailable on plan (downgrade ladder exhausted) — will retry after backoff", terminalFailureKind)
			as.scheduleRetryLocked(key, terminalFailureKind, "model unavailable from the provider", time.Now().Add(streamIdleTimeoutBackoff))
			log.Printf("autonomous: model_unavailable for %s — environmental, retry in %v (no lifetime-cap increment, no pause)",
				key, streamIdleTimeoutBackoff)
			as.persistStateLocked()
			as.goTrackedBoardOp(func(genCtx context.Context) {
				as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
			})
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			return
		}

		// A network_unavailable readiness refusal (#1989) means the local
		// endpoint (e.g. LM Studio) was unreachable when the readiness check
		// probed it at dispatch time — the pipeline never dispatched into it.
		// That is environmental, exactly the condition the readiness check
		// exists to detect instead of burning a dispatch on, and by
		// construction not the issue's fault. #1989 (AC4 gap in #1646): this
		// kind fell through to the generic path with no block of its own,
		// counting an endpoint blip toward the cascade breaker the same as an
		// unclassified pipeline failure — a flapping or briefly-sleeping local
		// endpoint could trip the breaker and halt autonomous mode.
		//
		// Unlike model_unavailable (an unloaded model/plan tier that will not
		// come back without operator action, so it gets the long
		// rate-limit-window backoff), an unreachable local endpoint routinely
		// clears on its own within minutes — the process restarts, the model
		// finishes loading, a transient DNS/socket hiccup resolves. So this
		// DOES schedule a retry, like model_unavailable, but with the shorter
		// stallKillBackoff already used for the other short-lived local/infra
		// blips above (adapter_auth_failed, worktree_uncommitted) rather than
		// streamIdleTimeoutBackoff's hour-long wait, which is sized for a
		// remote rate-limit window and would be far too long for a local
		// endpoint that is often back within a minute or two. No max-attempts
		// cap (like worktree_uncommitted/budget_ceiling_hit above): a
		// long-flapping endpoint should keep retrying at a fixed cadence
		// rather than eventually pausing re-dispatch, since each individual
		// refusal is still environmental, not a sign of a wedged issue.
		if terminalFailureKind == TerminalKindNetworkUnavailable {
			as.recordFailureLocked(repo, issue, title, now,
				"network unavailable (local endpoint unreachable at dispatch, environmental) — will retry after backoff", terminalFailureKind)
			as.scheduleRetryLocked(key, terminalFailureKind, "local endpoint unreachable at dispatch", time.Now().Add(stallKillBackoff))
			log.Printf("autonomous: network_unavailable for %s — environmental, retry in %v (no lifetime-cap increment, no cascade feed, no pause)",
				key, stallKillBackoff)
			as.persistStateLocked()
			as.goTrackedBoardOp(func(genCtx context.Context) {
				as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
			})
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			return
		}

		// Issue #3542: worktree_uncommitted and budget_ceiling_hit are
		// recoverable events, not code defects. worktree_uncommitted means the
		// scheduler preserved the work into a recovery commit; budget_ceiling_hit
		// means the run hit the USD ceiling (real spend, not a bug). Treat both
		// like stall-kill: fixed backoff, no LifetimeIssueFailures increment, no
		// per-session circuit-breaker count. revertFailedIssueStatus still runs
		// so the board returns to Ready and the issue can be re-dispatched.
		if terminalFailureKind == TerminalKindWorktreeUncommitted ||
			terminalFailureKind == TerminalKindBudgetCeiling {
			as.recordFailureLocked(repo, issue, title, now,
				fmt.Sprintf("%s (recoverable) — will retry after backoff", terminalFailureKind), terminalFailureKind)
			as.scheduleRetryLocked(key, terminalFailureKind, "recoverable — work was preserved", time.Now().Add(stallKillBackoff))
			log.Printf("autonomous: %s for %s — recoverable, retry in %v (no lifetime-cap increment)",
				terminalFailureKind, key, stallKillBackoff)
			as.persistStateLocked()
			as.goTrackedBoardOp(func(genCtx context.Context) {
				as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
			})
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			return
		}

		// Issue #221: a feature-validate run whose unit-test tier executed
		// zero tests is usually an environmental misconfiguration (wrong test
		// command for this repo), not a code defect. Treat it like
		// worktree_uncommitted/budget_ceiling_hit above: fixed backoff, no
		// LifetimeIssueFailures increment, no per-session circuit-breaker
		// count. revertFailedIssueStatus still runs so the board returns to
		// Ready and the issue can be re-dispatched (a corrected test command,
		// or a subsequent commit that adds tests, resolves it on retry).
		if terminalFailureKind == TerminalKindValidationInconclusive {
			as.recordFailureLocked(repo, issue, title, now,
				"validation_inconclusive (zero tests run, recoverable) — will retry after backoff", terminalFailureKind)
			as.scheduleRetryLocked(key, terminalFailureKind, "zero-test run — recoverable", time.Now().Add(stallKillBackoff))
			log.Printf("autonomous: validation_inconclusive for %s — recoverable, retry in %v (no lifetime-cap increment)",
				key, stallKillBackoff)
			as.persistStateLocked()
			as.goTrackedBoardOp(func(genCtx context.Context) {
				as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
			})
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			return
		}

		// Issue #305: blocked-dependency deferral is a NON-FAILURE. The
		// scheduler dispatched an issue whose blockedBy dependencies are still
		// open, so the pipeline deferred before any AI stages ran — the issue
		// simply isn't ready yet, nothing is wrong with it or the factory. Do
		// NOT increment LifetimeIssueFailures, do NOT feed the cascade circuit
		// breaker, and do NOT pause autonomous. Keep the issue ELIGIBLE: revert
		// the board to Ready (like the transient branches, NOT Done) with a
		// modest backoff to avoid hot-looping if it's re-dispatched while still
		// blocked. The blocker-close requeue (refreshBlockerStates /
		// promoteUnblockedToReady) re-dispatches it once the blocker closes.
		if terminalFailureKind == TerminalKindBlockedDependency {
			detail := failureDetail
			if detail == "" {
				detail = "blocked-dependency deferral — blockedBy dependencies still open"
			}
			as.recordFailureLocked(repo, issue, title, now, detail, terminalFailureKind)
			priorAttempts := as.retryBackoff[key].Attempts
			as.scheduleRetryLocked(key, terminalFailureKind, detail, time.Now().Add(blockedDependencyBackoff))
			if strings.Contains(detail, providerKeyHoldMarker) {
				// A funding hold (#4245) uses up none of the attempts the
				// permission-denied and overload caps count.
				plan := as.retryBackoff[key]
				plan.Attempts = priorAttempts
				as.retryBackoff[key] = plan
			}
			log.Printf("autonomous: %s#%d blocked-dependency deferral (non-failure) — board → Ready, retry in %v (no lifetime-cap increment, no pause) — %s",
				repo, issue, blockedDependencyBackoff, detail)
			as.persistStateLocked()
			as.goTrackedBoardOp(func(genCtx context.Context) {
				as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
			})
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			// Action Center blockedBy-deferral producer (ADR 015 §F #5): surface
			// the deferral so the operator can remove a stale edge / requeue /
			// leave, instead of the issue silently backing off (#305/#310).
			// A run deferred for a funding decision (#4245) has its own card. Its
			// detail names the hold on both paths; the live check covers a
			// completion that carries only the generic text.
			as.dispatchAttention(func() {
				if strings.Contains(detail, providerKeyHoldMarker) {
					return
				}
				if held, _ := as.scheduler.ProviderKeyHeld(repo); held {
					return
				}
				as.raiseBlockedByDeferral(repo, issue, title, detail)
			})
			return
		}

		// #4232: a billing rejection on a stored key whose scope runs
		// on_exhausted: fallback or ask is recoverable, not an operator park. The
		// mark above exhausted the key, so the retry meets the gate, which
		// withholds it, and the failed stage re-runs on the subscription
		// login (under ask, once the operator chose it, #4245); later stages
		// skip the key while the mark stands. The retry
		// is naturally once: the re-run records
		// fallback_subscription, so a second billing rejection arrives
		// unkeyed and parks below. halt keeps the parked semantics.
		onExhausted, recoverable := "", false
		if terminalFailureKind == TerminalKindProviderBilling && keyedBilling {
			onExhausted, recoverable = as.providerKeyScopeRecoverable(c.ProviderKey.Provider)
		}
		if recoverable {
			detail := failureDetail
			if detail == "" {
				detail = "no failure text"
			}
			reason := fmt.Sprintf("%s (stored key exhausted — recoverable under on_exhausted: %s) — retrying through the key gate — %s",
				terminalFailureKind, onExhausted, detail)
			as.recordFailureLocked(repo, issue, title, now, reason, terminalFailureKind)
			as.markKeyFallbackRetryLocked(repo, issue)
			as.scheduleRetryLocked(key, terminalFailureKind,
				fmt.Sprintf("stored %s key %s rejected the stage for billing — retrying through the key gate",
					c.ProviderKey.Provider, c.ProviderKey.Fingerprint),
				time.Now().Add(providerBillingFallbackBackoff))
			log.Printf("autonomous: %s#%d %s — stored %s key %s billing-rejected, on_exhausted: %s: retry in %v (no lifetime-cap increment, no cascade feed, no pause) — %s",
				repo, issue, terminalFailureKind, c.ProviderKey.Provider, c.ProviderKey.Fingerprint, onExhausted, providerBillingFallbackBackoff, detail)
			as.persistStateLocked()
			as.goTrackedBoardOp(func(genCtx context.Context) {
				as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
			})
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			return
		}

		// #1631: a context window the prompt outgrew, a permission rule that
		// rejects a tool the stage is allowed, a binary that cannot serve the
		// dispatch. The next attempt meets each unchanged, so a retry is the
		// defect: no retry schedule, no LifetimeIssueFailures increment (the
		// issue is not at fault), no cascade feed (the configuration is, and
		// pausing the fleet does not change it), no pause. The Failed entry
		// carries the kind, so HoldForTerminalKind keeps the graph reconcile
		// from re-admitting it until an operator changes the configuration
		// and clears the issue's failures; its reason names what to change
		// and that command. With no pause, `autonomous resume` has nothing to
		// act on and would leave the entry held.
		if TerminalKindParks(terminalFailureKind) {
			detail := failureDetail
			if detail == "" {
				detail = "no failure text"
			}
			reason := fmt.Sprintf("%s (parked, no retry) — %s — %s",
				terminalFailureKind, ParkedRemediation(terminalFailureKind, detail), detail)
			as.recordFailureLocked(repo, issue, title, now, reason, terminalFailureKind)
			log.Printf("autonomous: %s#%d %s — parked for an operator: no retry, no lifetime-cap increment, no cascade feed, no pause — %s",
				repo, issue, terminalFailureKind, ParkedRemediation(terminalFailureKind, detail))
			if terminalFailureKind == TerminalKindProviderBilling {
				if keyedBilling {
					as.raiseProviderKeyBillingHaltLocked(repo, issue, c.ProviderKey, detail)
				} else {
					as.raiseProviderBillingHaltLocked(repo, issue, detail)
				}
			}
			if terminalFailureKind == TerminalKindReviewCapReached {
				as.dispatchAttention(func() { as.raiseReviewCapReached(repo, issue, title, detail) })
			}
			if terminalFailureKind == TerminalKindResumeNoOp {
				as.dispatchAttention(func() { as.raiseResumeNoOp(repo, issue, title) })
				as.goTrackedBoardOp(func(genCtx context.Context) { as.moveParkedToBacklog(genCtx, repo, issue) })
			}
			// #3684: an oversized plan stopped before feature-dev. Backlog
			// keeps it out of re-dispatch. The label and the one comment are
			// the Scheduler funnel's (labelIfNeedsDecomposition), which every
			// autonomous run passes through.
			if terminalFailureKind == TerminalKindNeedsDecomposition {
				as.goTrackedBoardOp(func(genCtx context.Context) { as.moveParkedToBacklog(genCtx, repo, issue) })
			}
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			return
		}

		// #1241: the issue is not pipeline work at all. A stage read it and
		// declared its deliverable unproducible by any lap of this pipeline —
		// counsel sign-off, a credential only the operator holds, a decision
		// reserved to a human.
		//
		// Nothing here is defective, so nothing here is punished: no
		// LifetimeIssueFailures increment (the issue is fine, it is just not
		// ours), no cascade-breaker feed (one misfiled issue says nothing about
		// the factory's health), and no queue pause — the halt that reported
		// this defect stopped every other issue in a repository on the strength
		// of one legal review.
		//
		// AND NO RETRY, AND NO BOARD REVERT TO READY. This is where it parts
		// company with every transient kind above, and the distinction is the
		// whole point: a transient failure is re-dispatched because the next
		// attempt can differ, and this one cannot. Re-queuing it buys the
		// identical verdict at the identical price, forever. The issue is left
		// exactly where the extension path parked it — labelled `owner-action`
		// (which the candidate filter has excluded since #317) and moved to
		// Backlog — so the way back in is a human removing the label, not a
		// timer.
		if terminalFailureKind == TerminalKindNotPipelineActionable {
			detail := failureDetail
			if detail == "" {
				detail = "not pipeline-actionable — the issue's deliverable requires a human"
			}
			as.recordFailureLocked(repo, issue, title, now, detail, terminalFailureKind)
			log.Printf("autonomous: %s#%d not pipeline-actionable (non-failure) — left parked, no retry, no lifetime-cap increment, no pause — %s",
				repo, issue, detail)
			// The extension path parks the row itself; a Go-path declaration
			// (pr-create on a branch level with its base, #2941) has no one
			// else to, and a row left in Ready is dispatched again. Idempotent.
			as.goTrackedBoardOp(func(genCtx context.Context) { as.moveParkedToBacklog(genCtx, repo, issue) })
			// A blocked finding owns its own card (#1241); otherwise this is
			// the only operator surface for the verdict (#3354). A partial
			// no-op records no finding, so one on disk is an earlier run's and
			// must not withhold the card that offers close (#3487).
			_, hasFinding := as.blockedFindingFor(repo, issue)
			if partialNoOp || !hasFinding {
				as.dispatchAttention(func() { as.raiseNotPipelineActionable(repo, issue, title, detail, partialNoOp) })
			}
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			return
		}

		// Issue #3661: issue-closed is a recoverable non-failure. The issue was
		// already closed (likely by the pipeline itself in a verify-and-close run)
		// when issue-pickup started. Do NOT increment LifetimeIssueFailures, do
		// NOT count toward the per-session circuit breaker, do NOT pause
		// autonomous. Move the board to Done (not Ready) since the issue is
		// genuinely closed.
		// #3151: a stage-boundary or pr-merge check that saw the close
		// mid-run books the same way; its detail names the boundary.
		if terminalFailureKind == TerminalKindIssueClosed {
			detail := failureDetail
			if detail == "" {
				detail = "issue-closed (non-failure) — issue was already closed when pipeline started"
			}
			// A skip, not a failure (#3081): it joins no failed list, and the
			// issue leaves the candidate set until the graph shows the close.
			as.recordClosedStopLocked(fmt.Sprintf("%s#%d", repo, issue), now)
			log.Printf("autonomous: %s#%d issue-closed (skip) — %s; moving board to Done (no lifetime-cap increment)",
				repo, issue, detail)
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			as.goTrackedBoardOp(func(genCtx context.Context) { as.moveIssueToDone(genCtx, repo, issue) })
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			return
		}

		// Issue #163: the run's branch has forked from its remote — the remote
		// head is not reachable from the local tip, so every push is rejected as
		// non-fast-forward. Retrying cannot clear it: the next run rebuilds the
		// same local history against the same unchanged remote and is rejected
		// identically, after regenerating a full implementation to get there.
		// That loop is the defect — a full pipeline's spend per cycle, and a
		// LifetimeIssueFailures increment per cycle, for a condition the pipeline
		// itself created by leaving a killed stage's pushed commit on origin.
		//
		// So: no lifetime-cap increment, no cascade-breaker feed (a forked branch
		// says nothing about the health of the factory), no board revert to Ready
		// — the issue is deliberately left where it is so nothing re-dispatches
		// it. The Action Center card raised by the scheduler's terminal block is the
		// way back in: resolving it clears the failure cooldown and requeues.
		// A self-fork (a rebased PR branch whose origin copy carries no change
		// the local tree lacks, #2699) is recovered before it reaches here, and a
		// genuine fork arrives with its tip pinned at refs/nightgauge/stranded/<N>.
		if terminalFailureKind == TerminalKindBranchForked {
			detail := failureDetail
			if detail == "" {
				detail = "branch forked from origin — pushes rejected as non-fast-forward"
			}
			as.recordFailureLocked(repo, issue, title, now, detail, terminalFailureKind)
			log.Printf("autonomous: %s#%d branch-forked (unrecoverable by retry — left for human triage, queue continues) — %s",
				repo, issue, detail)
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			return
		}

		// Issue #266: a killed stage's commit landed on the wrong branch (a
		// stray `temp-pre-push-<n>` left behind when a SIGKILL bypassed
		// pre_push.go's restore-defer) and self-heal could not recover it
		// because the expected feature branch doesn't exist locally either.
		// Same shape as branch_forked: retrying re-dispatches into a fresh
		// worktree that redoes the work while the actual commit sits preserved
		// (CleanupWorktree/CleanupLocalBranch's ahead-of-base guard refuses to
		// delete the branch/worktree holding it) on a branch nothing re-runs
		// against automatically. No lifetime-cap increment, no cascade feed (a
		// stranded commit says nothing about the health of the factory), no
		// board revert to Ready. The Action Center card is the way back in.
		if terminalFailureKind == TerminalKindCommitOrphaned {
			detail := failureDetail
			if detail == "" {
				detail = "commit stranded off the feature branch after a killed stage — needs a human to push it or open a PR"
			}
			as.recordFailureLocked(repo, issue, title, now, detail, terminalFailureKind)
			log.Printf("autonomous: %s#%d commit-orphaned (unrecoverable by retry — left for human triage, queue continues) — %s",
				repo, issue, detail)
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			return
		}

		// Issue #3691: pr-merge "completed but PR not merged" is an
		// externally-blocked state, not a generic failure. The TS-side
		// diagnostic in HeadlessOrchestrator.diagnosePrMergeBlocker has
		// already determined WHY the PR didn't merge (CI failures, merge
		// conflict, review required, etc.). Does NOT increment
		// LifetimeIssueFailures (a PR exists; the work product is shipped
		// and waiting). Does NOT trip the cascade circuit breaker (a stuck
		// PR is not a sign the pipeline is broken, it's a sign a specific
		// PR needs attention).
		//
		// Sideline the ISSUE, not the factory: the board moves to
		// "In review" (the truthful state — a PR exists) so the scheduler
		// stops re-dispatching it into the same external blocker, while
		// every other Ready issue keeps flowing. Pre-fix this branch paused
		// the whole scheduler AND reverted the board to Ready — the revert
		// re-dispatched the issue straight back into the same red check (real
		// LLM spend burned per futile retry in the dogfood unmergeable-PR
		// retry loop, 2026-07-11), and the pause stopped every unrelated
		// Ready issue.
		// Once the blocker clears, merge the open PR (or move the issue
		// back to Ready to re-run pr-merge).
		// Architecture-approval gate halt (#4098/#4222) — a deliberate,
		// human-owned decision point, not a failure. The gate stops the run
		// BEFORE feature-dev and says so explicitly ("This is NOT a failure").
		//
		// Same shape as pr-merge-unmerged below: sideline the ISSUE, not the
		// factory. No LifetimeIssueFailures increment, no cascade feed (a human
		// decision says nothing about the health of the pipeline), no pause —
		// every other Ready issue keeps flowing. The board moves to "In review",
		// which is both the truthful state and what the TS-side #4222 handler
		// always claimed happened; it never did, because this kind never
		// reached the Go scheduler and the generic path reverted the issue to
		// Ready instead.
		//
		// Critically, NO revert to Ready: re-dispatching walks straight back
		// into a gate only a human can open, burning a full planning stage
		// (~$5 / ~13 min per cycle, observed in a production autonomous run)
		// until the lifetime cap trips the whole scheduler. Human approval — the
		// `approved:architecture` label or an approval file — is the way back
		// in: releaseArchitectureHold moves the issue to Ready, which re-queues
		// it (#2717).
		if terminalFailureKind == TerminalKindArchitectureApprovalRequired {
			detail := failureDetail
			if detail == "" {
				detail = "architecture approval required — a human must approve this decision before feature-dev proceeds"
			}
			as.recordFailureLocked(repo, issue, title, now, detail, terminalFailureKind)
			log.Printf("autonomous: %s#%d architecture-approval-required (human decision point — sidelined to In review, no lifetime-cap increment, no consecutive-failure increment, queue continues) — %s",
				repo, issue, detail)
			// Deliberately NOT RecordCompletion(success=false) — the reasoning
			// below is what RecordNonFaultOutcome now generalises for every
			// environmental/transient/deferral kind. This branch skips the rails
			// entirely rather than calling it, which is equivalent: both leave
			// the counter untouched, and there are no tokens to account for.
			// RecordCompletion increments
			// SafetyRails.ConsecutiveFailures, a SECOND breaker independent of
			// the cascade tracker. Exempting the lifetime cap and the cascade
			// feed but not this one still stops the fleet — three issues queued
			// behind one un-reviewed epic tripped `safety:rail-check` at max 3
			// and halted every unrelated repo, which is the same whole-workspace
			// stop by another route. A run awaiting a human is neither a success
			// nor a failure for rail purposes, so the counter is left untouched
			// rather than reset — a real failure before and after this halt must
			// still add up.
			as.persistStateLocked()
			// The card is the way back in: the gate is deliberately exempt from
			// auto_accept_stages, so nothing but a human resolving this will
			// requeue the issue. Raised after persistState so the record and the
			// card cannot disagree about the issue's state.
			as.dispatchAttention(func() { as.raiseArchitectureApproval(repo, issue, title, detail) })
			as.goTrackedBoardOp(func(genCtx context.Context) { as.sidelineHalt(genCtx, repo, issue, "architecture approval required") })
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			return
		}

		if terminalFailureKind == TerminalKindPrMergeUnmerged || terminalFailureKind == TerminalKindMergeQueueEnqueueFailed ||
			terminalFailureKind == TerminalKindMergeQueueInfraFailed || terminalFailureKind == TerminalKindMergeQueueBaseFailed {
			detail := failureDetail
			if detail == "" {
				detail = "pr-merge: PR was not merged"
			}
			as.recordFailureLocked(repo, issue, title, now, detail, terminalFailureKind)
			log.Printf("autonomous: %s#%d pr-merge-unmerged (externally blocked — sidelined to In review, queue continues) — %s",
				repo, issue, detail)
			if as.safetyRails != nil {
				as.safetyRails.RecordNonFaultOutcome(0)
				safetySnap := as.safetyRails.State()
				as.state.Safety = &safetySnap
			}
			as.persistStateLocked()
			// A PR parked in In review is invisible without a card (#3339).
			// Raised inline on the board-op goroutine, which never holds as.mu.
			as.goTrackedBoardOp(func(genCtx context.Context) {
				if pr := as.sidelineHalt(genCtx, repo, issue, "pr-merge: PR was not merged"); pr > 0 {
					as.raiseAttention(BuildPrMergeParkedBlock(repo, issue, pr, "", detail))
				}
			})
			select {
			case as.rescanCh <- struct{}{}:
			default:
			}
			return
		}

		as.recordFailureLocked(repo, issue, title, now, "pipeline failure", terminalFailureKind)

		// #3605 bullet C: feed the cascading-failure breaker. Only counts
		// genuine pipeline failures (not stall_kill / quota_exhausted /
		// worktree_uncommitted / budget_ceiling, which short-circuited
		// above) so a quiet 30 minutes of legitimate retries doesn't burn
		// down the threshold. When the breaker trips, Pause autonomous with
		// triggeredBy=safety:cascading-failures so the existing IPC status
		// emitter (autonomous.statusChanged) lights up VSCode + Discord and
		// the queue stops dispatching until explicit operator Resume.
		if as.cascadeTracker != nil {
			cascadeReason := terminalFailureKind
			if cascadeReason == "" {
				cascadeReason = UnclassifiedCascadeReason
			}
			cascadeTripped, cascadeTripReason = as.cascadeTracker.RecordFailure(
				repo, issue, cascadeReason, time.Now())
			if cascadeTripped {
				// #1487 — a cascade whose failures all carry ONE terminal kind is
				// the pipeline failing, not N issues failing. The issues are not
				// charged for it: this failure skips the lifetime increment below,
				// and the increments the earlier in-window failures already made
				// are refunded. The verdict is appended to the trip reason so it
				// reaches every surface that renders it — the log line, PauseReason
				// on state.json, the safety-rails TripReason, the Discord status
				// change and the Action Center card — rather than being a silent
				// counter adjustment nothing explains.
				if sharedKind, chargedKeys, shared := as.cascadeTracker.SharedProductFaultKind(time.Now()); shared {
					productFault = true
					refunded := as.refundLifetimeFailuresLocked(chargedKeys)
					cascadeTripReason += fmt.Sprintf(
						" Every failure in the window is %s — a product fault, not the issues': %d earlier lifetime failure(s) refunded, and this one is not charged.",
						sharedKind, refunded)
				}
				log.Printf("autonomous: %s", cascadeTripReason)
				as.state.Status = "safety_tripped"
				as.state.PauseReason = cascadeTripReason
				as.state.PauseTriggeredBy = CascadePauseReason
				as.state.PausedAt = time.Now().UTC().Format(time.RFC3339)
				// #405 — latch it like every other machine-raised halt, so a
				// shutdown between the trip and the operator's triage cannot
				// write the cascade pause away.
				as.latchMachineHaltLocked("safety_tripped", CascadePauseReason)
				// Fire status-change immediately so the IPC server emits
				// autonomous.statusChanged with the cascade pause reason —
				// the Discord notifier subscribes there.
				as.fireStatusChangeLocked()
				// Action Center cascade-pause producer (ADR 015 §F #3): the
				// two-way replacement for the one-way Discord embed — surface a
				// resume/keep-paused/triage card the operator can answer from any
				// surface.
				reason := cascadeTripReason
				as.dispatchAttention(func() { as.raiseCascadePause(repo, issue, reason) })
				// Fall through to persist + revert path so the cascade pause
				// is durable and the failing issue's board status is reset.
			}
		}

		// Apply exponential backoff so a persistently-failing issue doesn't
		// immediately re-trigger and blow through the circuit breaker.
		if as.perIssueFailureCount == nil {
			as.perIssueFailureCount = make(map[string]int)
		}
		if as.retryBackoff == nil {
			as.retryBackoff = make(map[string]retryPlan)
		}
		as.perIssueFailureCount[key]++
		backoff := issueBackoffDuration(as.perIssueFailureCount[key])
		as.scheduleRetryLocked(key, terminalFailureKind, failureDetail, time.Now().Add(backoff))

		// #3020: Increment the lifetime (cross-session) failure count. This
		// survives Resume(), so a chronically-failing issue cannot be retried
		// past the cap without explicit user triage.
		//
		// #1487 — unless the cascade breaker just ruled this window a product
		// fault. The backoff above still applies: "the pipeline is broken" is a
		// reason not to spend the issue's last life on it, not a reason to
		// re-dispatch straight back into the same defect.
		if as.state.LifetimeIssueFailures == nil {
			as.state.LifetimeIssueFailures = make(map[string]int)
		}
		if !productFault {
			as.state.LifetimeIssueFailures[key]++
		}
		lifetime := as.state.LifetimeIssueFailures[key]

		charged := ""
		if productFault {
			charged = " — not charged, product fault"
		}
		log.Printf("autonomous: failed %s#%d (%d times this session, %d lifetime%s), backing off for %v",
			repo, issue, as.perIssueFailureCount[key], lifetime, charged, backoff)

		// Revert board status from "In progress" → "Ready" so the autonomous
		// scheduler can re-pick it up after backoff expires. Without this,
		// failed issues sit at In progress forever and never re-dispatch
		// because prioritize() requires Ready/Backlog status. The revert is
		// idempotent — MoveStatus to Ready is a no-op if the issue is already
		// at Ready (e.g., terminal kill before status moved). Runs in a
		// goroutine to avoid holding as.mu during a network call.
		as.goTrackedBoardOp(func(genCtx context.Context) {
			as.revertFailedIssueStatus(genCtx, repo, issue, terminalFailureKind, failureDetail)
		})
	}

	// Record completion with safety rails (tokens are tracked via AddTokensSpent)
	if as.safetyRails != nil {
		as.safetyRails.RecordCompletion(success, 0)
		safetySnap := as.safetyRails.State()
		// #3605 bullet C: preserve the cascade trip reason on the Safety
		// state so retros / dashboards can surface "what fired me" without
		// re-reading the cascade tracker. Without this overlay, the
		// safety-rails snapshot (which has its own TripReason field for
		// rate-limit / lifetime-cap trips) would clobber the cascade reason.
		if cascadeTripped && cascadeTripReason != "" && safetySnap.TripReason == "" {
			safetySnap.TripReason = cascadeTripReason
		}
		as.state.Safety = &safetySnap
	} else if cascadeTripped && cascadeTripReason != "" {
		// Safety rails missing entirely (test harness path) — surface the
		// trip reason directly so the persisted state isn't silently empty.
		as.state.Safety = &SafetyState{TripReason: cascadeTripReason}
	}

	as.persistStateLocked()

	// Trigger immediate re-scan to cascade unblocks
	select {
	case as.rescanCh <- struct{}{}:
	default:
	}
}

// revertFailedIssueStatus moves a failed issue's board status back to Ready
// so the autonomous scheduler can re-dispatch it after the per-issue backoff
// expires. Without this revert, a pipeline killed mid-flight (cost-cap,
// budget-cap, stall-kill, subagent crash) leaves the issue stuck at "In
// progress" — invisible to prioritize() because isDispatchableStatus only
// matches Ready/Backlog.
//
// Mirror of the recoverOrphanedRunning revert for the in-session case.
// Recovery handles cross-session crashes (orphaned items at startup); this
// handles single-session failures (the immediate followup to a slot fail).
//
// Idempotent + best-effort: a network failure logs a warning but does not
// retry. The next scan will re-evaluate based on whatever board status the
// issue actually has. Skipped entirely when the repo has no project config.
// parent is the lifecycle generation context this op derives its
// boardRecoveryTimeout deadline from — the ctx goTracked handed the calling
// closure, or as.backgroundContext() for a synchronous caller.
//
// Never on top of the issue's own open PR (#1707). Every terminal kind that
// reaches this revert can end a run in a stage after pr-create — a stall-kill,
// an operator stop or an API outage during pr-merge — and Ready is the only
// dispatchable status, so the revert would dispatch the issue again on top of
// the PR it already has. Open-PR evidence decides, as for sidelineHalt (see
// ownOpenPR): an issue an OPEN PR backs moves to "In review", the truthful
// status, where the in-review reconcile re-runs pr-merge once the branch goes
// stale or conflicts. The board status alone cannot answer this: it may be
// "In review" from an earlier run. No other writer puts a PR-less failed run
// in "In review" (#1496): the extension's failure safety nets write it only
// through the guarded CLI, which refuses without an open PR, so on a PR-less
// failure this revert is the only write and the board ends where its log line
// says. An unanswered PR query reverts
// nothing: the issue is left where it is, rather than in Ready, and is queued
// for the PR-recheck sweep, which retries once the forge answers (#2607).
//
// A TRANSIENT kind on an open PR is the exception (#2554): it goes to Ready,
// not In review. The run died on infrastructure (a runaway kill mid-gate, a
// stall, a quota or network blip), the per-issue retry backoff already gates
// the re-dispatch, and an open PR now resumes at pr-merge on that same PR
// (#2541/#2550/#2544) rather than opening a second one. In review had no
// re-dispatch path for a PR that is neither BEHIND nor DIRTY, so #1501 sat
// there with nothing left to run it.
//
// It returns false only when the open-PR list could not be read, so the
// status question is still unanswered; the recheck sweep keeps its entry for
// the next scan on false. Every other outcome, including a refused board
// write, is an answer.
//
// detail is the run's failure text; it becomes the parked card's reason when
// the issue goes to In review behind its open PR (#3345).
func (as *AutonomousScheduler) revertFailedIssueStatus(parent context.Context, repo string, issue int, kind, detail string) bool {
	owner, repoName := splitOwnerRepo(repo)
	var projectNum int
	var ownerType gh.OwnerType
	as.mu.Lock()
	for _, rc := range as.repos {
		if rc.Owner == owner && rc.Name == repoName && rc.Project > 0 {
			projectNum = rc.Project
			ownerType = rc.OwnerType
			break
		}
	}
	as.mu.Unlock()
	if projectNum == 0 {
		log.Printf("autonomous: revert-status: no project config for %s — skipping #%d", repo, issue)
		return true
	}

	ctx, cancel := context.WithTimeout(parent, boardRecoveryTimeout)
	defer cancel()
	pr, found, err := as.ownOpenPR(ctx, owner, repoName, issue)
	if err != nil {
		log.Printf("autonomous: revert-status: NOT moving %s#%d to Ready after pipeline failure — could not list the repository's open PRs (%v), "+
			"so an open PR of its own may back it; status left unchanged, will re-check once the forge answers",
			repo, issue, err)
		as.enqueuePRRecheck(repo, issue, 0, kind)
		return false
	}
	if found && isTransientRevertKind(kind) {
		projSvc := as.projectService(owner, projectNum, ownerType)
		if err := projSvc.MoveStatus(ctx, owner, repoName, issue, "Ready"); err != nil {
			log.Printf("autonomous: revert-status: failed to move %s#%d back to Ready after transient %s (open PR #%d): %v",
				repo, issue, kind, pr, err)
			return true
		}
		log.Printf("autonomous: revert-status: moved %s#%d → Ready after transient %s (open PR #%d; re-dispatch after backoff resumes at pr-merge)",
			repo, issue, kind, pr)
		return true
	}
	if found {
		log.Printf("autonomous: revert-status: NOT moving %s#%d to Ready after pipeline failure — its PR #%d is open; moving it to In review instead",
			repo, issue, pr)
		// A PR parked in In review is invisible without a card (#3345). This
		// runs on the board-op goroutine, which never holds as.mu, so the
		// raise is inline (#3339 ADR-004). Only a write that landed is parked.
		if as.moveIssueToInReview(parent, repo, issue, pr) {
			as.raiseAttention(BuildPrMergeParkedBlock(repo, issue, pr, "", parkedPRReason(kind, detail)))
		}
		return true
	}
	projSvc := as.projectService(owner, projectNum, ownerType)
	if err := projSvc.MoveStatus(ctx, owner, repoName, issue, "Ready"); err != nil {
		log.Printf("autonomous: revert-status: failed to move %s#%d back to Ready after pipeline failure: %v",
			repo, issue, err)
		return true
	}
	log.Printf("autonomous: revert-status: moved %s#%d from In progress → Ready after pipeline failure (will re-dispatch when backoff expires)",
		repo, issue)
	return true
}

// moveIssueToDone moves an issue's board status to Done. Called when
// pipeline-start-failure:issue-closed fires — the issue is already closed so
// Done is the correct terminal board state (not Ready, which would re-dispatch
// it). Modeled after revertFailedIssueStatus. Issue #3661.
func (as *AutonomousScheduler) moveIssueToDone(parent context.Context, repo string, issue int) {
	owner, repoName := splitOwnerRepo(repo)
	var projectNum int
	var ownerType gh.OwnerType
	as.mu.Lock()
	for _, rc := range as.repos {
		if rc.Owner == owner && rc.Name == repoName && rc.Project > 0 {
			projectNum = rc.Project
			ownerType = rc.OwnerType
			break
		}
	}
	as.mu.Unlock()
	if projectNum == 0 {
		log.Printf("autonomous: move-to-done: no project config for %s — skipping #%d", repo, issue)
		return
	}

	ctx, cancel := context.WithTimeout(parent, boardRecoveryTimeout)
	defer cancel()
	projSvc := as.projectService(owner, projectNum, ownerType)
	if err := projSvc.MoveStatus(ctx, owner, repoName, issue, "Done"); err != nil {
		log.Printf("autonomous: move-to-done: failed to move %s#%d to Done after issue-closed: %v",
			repo, issue, err)
		return
	}
	log.Printf("autonomous: move-to-done: moved %s#%d → Done (issue was already closed when pipeline started)",
		repo, issue)
}

// moveIssueToInReview moves an externally-blocked issue's board status to
// "In review" — the truthful state when a PR exists but cannot merge (red
// required check, review requirement, merge conflict). Keeping it OUT of
// Ready stops the scheduler from re-dispatching into the same external
// blocker. Its dependents keep waiting until it closes (#2706). Modeled after
// moveIssueToDone. Best-effort: a network failure logs a warning.
//
// pr is the open PR that backs the issue, the evidence every "In review"
// writer requires (#1496): a caller that has not confirmed one passes 0 and
// nothing is written, so "In review" never stands for a PR that does not exist.
//
// It reports whether the In review write landed (#3345).
func (as *AutonomousScheduler) moveIssueToInReview(parent context.Context, repo string, issue, pr int) bool {
	if pr <= 0 {
		log.Printf("autonomous: move-to-in-review: NOT moving %s#%d to In review — no open PR backs it (#1496)", repo, issue)
		return false
	}
	owner, repoName := splitOwnerRepo(repo)
	var projectNum int
	var ownerType gh.OwnerType
	as.mu.Lock()
	for _, rc := range as.repos {
		if rc.Owner == owner && rc.Name == repoName && rc.Project > 0 {
			projectNum = rc.Project
			ownerType = rc.OwnerType
			break
		}
	}
	as.mu.Unlock()
	if projectNum == 0 {
		log.Printf("autonomous: move-to-in-review: no project config for %s — skipping #%d", repo, issue)
		return false
	}

	ctx, cancel := context.WithTimeout(parent, boardRecoveryTimeout)
	defer cancel()
	move := func() error {
		return as.projectService(owner, projectNum, ownerType).MoveStatus(ctx, owner, repoName, issue, "In review")
	}
	if as.inReviewMoveStatus != nil {
		move = func() error { return as.inReviewMoveStatus(ctx, owner, repoName, projectNum, ownerType, issue) }
	}
	if err := move(); err != nil {
		log.Printf("autonomous: move-to-in-review: failed to move %s#%d to In review after unmerged PR: %v",
			repo, issue, err)
		return false
	}
	log.Printf("autonomous: move-to-in-review: moved %s#%d → In review (open PR #%d, externally blocked — no re-dispatch)",
		repo, issue, pr)
	return true
}

// moveIssueToInProgress moves a sidelined issue's board status to "In
// progress" — the truthful state when no PR backs it (e.g. the
// architecture-approval gate halted before feature-dev ever ran). Modeled
// after moveIssueToDone/moveIssueToInReview. No board status satisfies a
// blockedBy edge, so dependents stay blocked while the issue is open (#2706).
// Best-effort: a network failure logs a warning.
func (as *AutonomousScheduler) moveIssueToInProgress(parent context.Context, repo string, issue int, reason string) {
	owner, repoName := splitOwnerRepo(repo)
	var projectNum int
	var ownerType gh.OwnerType
	as.mu.Lock()
	for _, rc := range as.repos {
		if rc.Owner == owner && rc.Name == repoName && rc.Project > 0 {
			projectNum = rc.Project
			ownerType = rc.OwnerType
			break
		}
	}
	as.mu.Unlock()
	if projectNum == 0 {
		log.Printf("autonomous: move-to-in-progress: no project config for %s — skipping #%d", repo, issue)
		return
	}

	ctx, cancel := context.WithTimeout(parent, boardRecoveryTimeout)
	defer cancel()
	projSvc := as.projectService(owner, projectNum, ownerType)
	if err := projSvc.MoveStatus(ctx, owner, repoName, issue, "In progress"); err != nil {
		log.Printf("autonomous: move-to-in-progress: failed to move %s#%d to In progress (%s): %v",
			repo, issue, reason, err)
		return
	}
	// "no re-dispatch" is a claim about the scheduler, not about the board, so
	// it is read off the thing that actually enforces it: the human hold on the
	// issue's Failed entry, which the candidate filter honours. Pre-#1486 this
	// line was printed unconditionally and was false when it mattered most —
	// the architecture-approval halt it announced had already been re-admitted
	// by the reconcile and was dispatched two seconds later.
	if hold := as.humanHoldFor(repo, issue); hold != HoldNone {
		log.Printf("autonomous: move-to-in-progress: moved %s#%d → In progress (%s — no PR exists, no re-dispatch: held awaiting %s)",
			repo, issue, reason, hold)
		return
	}
	log.Printf("autonomous: move-to-in-progress: moved %s#%d → In progress (%s — no PR exists; the board status is not dispatchable, but nothing holds the issue against a re-admit)",
		repo, issue, reason)
}

// humanHoldFor returns the human action the issue's recorded failure is
// waiting for, or HoldNone when nothing holds it.
func (as *AutonomousScheduler) humanHoldFor(repo string, issue int) string {
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.state == nil {
		return HoldNone
	}
	for _, f := range as.state.Failed {
		if f.Repo == repo && f.Number == issue {
			return f.hold()
		}
	}
	return HoldNone
}

// sidelineHalt parks a halted issue off the dispatch path and picks the
// truthful board status: "In review" only when an OPEN PR actually backs the
// issue (confirmed via openPRMergeStatesForRepo), "In progress" otherwise.
// Both statuses are non-dispatchable via isDispatchableStatus, but only "In
// review" — and only when backed by a confirmed PR — satisfies a blockedBy
// edge (see evaluateDeps). A failed or inconclusive PR query fails toward the
// safer state: "In progress", never asserting a PR exists on an unconfirmed
// query. See #281.
//
// It returns the PR number it parked the issue behind in In review, 0 when it
// chose In progress, so a caller can raise a card naming that PR (#3339).
func (as *AutonomousScheduler) sidelineHalt(parent context.Context, repo string, issue int, reason string) int {
	ctx, cancel := context.WithTimeout(parent, boardRecoveryTimeout)
	defer cancel()
	openPRs, ok := as.openPRMergeStatesForRepo(ctx, repo)
	if ok {
		if pr, hasPR := openPRs[issue]; hasPR {
			as.moveIssueToInReview(parent, repo, issue, pr.Number)
			return pr.Number
		}
	}
	as.moveIssueToInProgress(parent, repo, issue, reason)
	return 0
}

// RecoverOrphanedRunning is the exported entry point for startup orphan
// recovery. It allows the Go binary serve command to reset stuck "In progress"
// items on the GitHub project board as soon as the backend starts, without
// requiring the user to click "Start Autonomous" first. Idempotent — a no-op
// when state.Running is empty, safe to call concurrently with Run().
// Items whose pipeline the run registry still lists stay in Running, and an
// unreadable registry holds every item; both are retried each scan cycle
// (#3555).
//
// Only the orphan reset runs while the scheduler is stopped. The daemon calls
// this at every `serve` start — every extension-host reload — before anyone
// has asked for autonomous mode, and the trailing Backlog->Ready promotion
// scan builds the whole cross-repo graph: one full board read per board plus
// an aliased issue-body query per repo, spent to promote items nobody will
// dispatch. Run() performs the same recovery once the loop is up, and the
// first scan cycle builds the graph regardless, so a stopped scheduler
// defers the promotion rather than losing it.
func (as *AutonomousScheduler) RecoverOrphanedRunning(ctx context.Context) {
	if !as.IsRunning() {
		as.recoverOrphanedRunningState(ctx)
		log.Printf("autonomous: deferring startup Backlog->Ready promotion — scheduler is not running; the graph is built on autonomous.start instead")
		return
	}
	as.recoverOrphanedRunning(ctx)
}

// recoverOrphanedRunning detects items left in state.Running from a previous
// crashed session and moves them back to "Ready" on the project board. This
// runs once at startup before the first scan cycle.
//
// When a session crashes (extension reload, stall kill, process termination),
// onPipelineComplete never fires — leaving issues stuck "In progress" on the
// board and consuming dispatch slots. Without recovery, the scheduler sees zero
// dispatchable items and idles forever.
//
// Recovery itself is conditional on orphaned items existing, but the trailing
// promotion scan is NOT — it always runs, because a clean start (state.Running
// empty) is the overwhelmingly common case and is exactly when triaged,
// unblocked Backlog issues would otherwise never get promoted (#288).
func (as *AutonomousScheduler) recoverOrphanedRunning(ctx context.Context) {
	as.recoverOrphanedRunningState(ctx)

	// Always reconcile Backlog -> Ready at startup, whether or not there was
	// anything to recover — a clean start is the common case (#288).
	//
	// Except on a halted fleet (#405). Promotion is a WRITE to every repo's
	// board that says "this is dispatchable now", and a halted fleet
	// dispatches nothing: the operator would come back to a board reshuffled
	// by a process that was supposed to be waiting for their decision. Orphan
	// recovery above still runs — resetting items the dead session left stuck
	// "In progress" is cleanup of the halt's own wreckage, not new work.
	if halted, tag := as.machineHaltSnapshot(); halted {
		log.Printf("autonomous: skipping startup Backlog->Ready promotion — fleet is halted (%s) and promoting would move board items for a fleet that dispatches nothing", tag)
		return
	}
	as.promoteUnblockedOnStartup(ctx)
}

// buildGraph is the one graph-build entry for the promotion paths. Tests that
// construct the scheduler as a struct literal leave buildGraphFn nil; the
// fallback is the production builder over whatever provider is set (a nil
// provider reads straight from the client).
func (as *AutonomousScheduler) buildGraph(ctx context.Context) (*depgraph.Graph, error) {
	if as.buildGraphFn != nil {
		return as.buildGraphFn(ctx)
	}
	return depgraph.BuildGraphWithBoards(ctx, as.ghClient, as.boardProvider, as.repos, as.repoAliases)
}

// SetBoardCache routes every graph build through a board snapshot cache,
// replacing the private one NewAutonomousScheduler sets. The daemon passes its
// own — the one its board verbs and the attention sweep already read through —
// so six repos on one board are one cached read, and a build inside the TTL of
// the last sweep costs nothing. Wiring-time only: call before Run or
// RecoverOrphanedRunning.
func (as *AutonomousScheduler) SetBoardCache(cache *boardcache.Cache) {
	as.boardProvider = depgraph.CachedBoardProvider(as.ghClient, cache)
	as.boardCache = cache
	if as.scheduler != nil {
		as.scheduler.boardCache = cache
	}
}

// projectService is the one constructor for the scheduler's board writes. It
// wraps the forge service with boardcache.WrapProject so every status move
// drops that board's snapshots in the shared cache (a no-op wrapper when no
// cache is set). Reads that decide dispatch — PickNext's Ready read — do not
// come through here and stay uncached.
func (as *AutonomousScheduler) projectService(owner string, projectNum int, ownerType gh.OwnerType) forge.ProjectService {
	return boardcache.WrapProject(as.boardCache, gh.NewProjectService(as.ghClient, owner, projectNum, ownerType), owner, projectNum)
}

// recoverOrphanedRunningState is the orphan half of recoverOrphanedRunning:
// reset whatever a dead session left in state.Running, and nothing else.
func (as *AutonomousScheduler) recoverOrphanedRunningState(ctx context.Context) {
	as.mu.Lock()
	orphaned := make([]RunningItem, len(as.state.Running))
	copy(orphaned, as.state.Running)
	as.mu.Unlock()

	if len(orphaned) > 0 {
		as.recoverOrphanedRunningItems(ctx, orphaned)
	}
}

// machineHaltSnapshot reports the latch state under as.mu, for callers that
// only need "halted, and which tag" without holding the lock themselves.
func (as *AutonomousScheduler) machineHaltSnapshot() (bool, string) {
	as.mu.Lock()
	defer as.mu.Unlock()
	if !machineHalted(as.state) {
		return false, ""
	}
	return true, as.state.MachineHalt.Tag
}

// recoverOrphanedRunningItems performs the actual orphan-recovery board moves
// for a non-empty set of previously-running items. Split out of
// recoverOrphanedRunning so the promotion scan that follows it is reachable
// unconditionally (#288).
func (as *AutonomousScheduler) recoverOrphanedRunningItems(ctx context.Context, orphaned []RunningItem) {
	// Ask the run registry first, outside as.mu: an item whose pipeline is
	// still executing is not orphaned, and an unread registry is unknown, not
	// empty (#3555). Neither case may touch the board.
	liveRuns, known := as.LiveRunIssues()
	if !known {
		log.Printf("autonomous: recovery: holding %d orphaned item(s) — the running-pipeline registry is unknown; nothing moved, will retry next cycle",
			len(orphaned))
		as.mu.Lock()
		for _, item := range orphaned {
			as.markRecoveryRetryLocked(item.Repo, item.Number)
		}
		as.mu.Unlock()
		return
	}
	var kept []RunningItem
	candidates := make([]RunningItem, 0, len(orphaned))
	for _, item := range orphaned {
		if run, ok := liveRunFor(liveRuns, item.Repo, item.Number); ok {
			log.Printf("autonomous: recovery: keeping %s#%d — its pipeline %s is live", item.Repo, item.Number, run.RunID)
			kept = append(kept, item)
			continue
		}
		candidates = append(candidates, item)
	}
	as.mu.Lock()
	for _, item := range kept {
		as.markRecoveryRetryLocked(item.Repo, item.Number)
	}
	for _, item := range candidates {
		delete(as.recoveryRetry, recoveryRetryKey(item.Repo, item.Number))
	}
	as.mu.Unlock()
	orphaned = candidates
	if len(orphaned) == 0 {
		return
	}

	log.Printf("autonomous: startup recovery — found %d orphaned running item(s) from previous session", len(orphaned))

	// Decouple the board writes from the caller's context deadline so a GitHub
	// rate-limit dip pauses-and-completes (waiting out the ~75m reset on the
	// WithRateLimitWait client) instead of dying at a short caller deadline and
	// leaving items stuck "In progress" — the recurring #3976 failure. Bounded
	// by boardRecoveryTimeout so a wedged call can't hang recovery forever.
	// Mirrors revertFailedIssueStatus / moveIssueToDone / promoteUnblockedToReady;
	// WithoutCancel keeps the caller's context values while shedding its deadline.
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), boardRecoveryTimeout)
	defer cancel()

	recovered := 0
	for _, item := range orphaned {
		owner, repoName := splitOwnerRepo(item.Repo)
		var projectNum int
		var ownerType gh.OwnerType
		for _, rc := range as.repos {
			if rc.Owner == owner && rc.Name == repoName && rc.Project > 0 {
				projectNum = rc.Project
				ownerType = rc.OwnerType
				break
			}
		}

		if projectNum == 0 {
			log.Printf("autonomous: recovery: no project config for %s — skipping #%d", item.Repo, item.Number)
			continue
		}

		// Never Ready for a closed issue: Ready is the dispatchable status, and
		// a session can die after the issue closed (#2750). An unread state is
		// unknown, not open, so the recheck decides once the forge answers.
		closed, err := as.orphanIssueClosed(opCtx, owner, repoName, item.Number)
		if err != nil {
			log.Printf("autonomous: recovery: NOT moving %s#%d to Ready — could not read the issue's state (%v); status left unchanged, will re-check once the forge answers",
				item.Repo, item.Number, err)
			as.enqueuePRRecheck(item.Repo, item.Number, 0, "")
			recovered++
			continue
		}
		if closed {
			log.Printf("autonomous: recovery: NOT moving %s#%d to Ready — the issue is closed; moving it to Done instead",
				item.Repo, item.Number)
			as.moveIssueToDone(context.WithoutCancel(ctx), item.Repo, item.Number)
			recovered++
			continue
		}

		// Never Ready on top of the issue's own open PR, for the reason
		// revertFailedIssueStatus gives: a session can crash in pr-merge,
		// after pr-create opened the PR (#1707).
		pr, found, err := as.ownOpenPR(opCtx, owner, repoName, item.Number)
		if err != nil {
			log.Printf("autonomous: recovery: NOT moving %s#%d to Ready — could not list the repository's open PRs (%v), "+
				"so an open PR of its own may back it; status left unchanged, will re-check once the forge answers",
				item.Repo, item.Number, err)
			as.enqueuePRRecheck(item.Repo, item.Number, 0, "")
			recovered++
			continue
		}
		if found {
			log.Printf("autonomous: recovery: NOT moving %s#%d to Ready — its PR #%d is open; moving it to In review instead",
				item.Repo, item.Number, pr)
			if as.moveIssueToInReview(context.WithoutCancel(ctx), item.Repo, item.Number, pr) {
				as.raiseAttention(BuildPrMergeParkedBlock(item.Repo, item.Number, pr, "", parkedPRReason("", "")))
			}
			recovered++
			continue
		}
		projSvc := as.projectService(owner, projectNum, ownerType)
		if err := projSvc.MoveStatus(opCtx, owner, repoName, item.Number, "Ready"); err != nil {
			log.Printf("autonomous: recovery: failed to move %s#%d back to Ready: %v",
				item.Repo, item.Number, err)
			// Still remove from Running — the item will get re-evaluated by the
			// next scan cycle based on its actual board status.
		} else {
			log.Printf("autonomous: recovery: moved %s#%d from In Progress → Ready (orphaned from crashed session)",
				item.Repo, item.Number)
		}
		recovered++
	}

	// Remove only the items processed here; kept (live) items stay in Running.
	processed := make(map[string]bool, len(orphaned))
	for _, item := range orphaned {
		processed[recoveryRetryKey(item.Repo, item.Number)] = true
	}
	as.mu.Lock()
	remaining := as.state.Running[:0:0]
	for _, ri := range as.state.Running {
		if !processed[recoveryRetryKey(ri.Repo, ri.Number)] {
			remaining = append(remaining, ri)
		}
	}
	if len(remaining) == 0 {
		remaining = nil
	}
	as.state.Running = remaining
	as.mu.Unlock()
	as.wakeSlotPool()
	as.persistState()

	if recovered > 0 {
		log.Printf("autonomous: startup recovery complete — recovered %d orphaned item(s)", recovered)
	}
}

// recoveryRetryKey keys the recovery retry set by repo (case-folded) and issue.
func recoveryRetryKey(repo string, number int) string { return repoIssueKey(repo, number) }

// markRecoveryRetryLocked queues an item for recovery on the next scan cycle.
// Caller holds as.mu.
func (as *AutonomousScheduler) markRecoveryRetryLocked(repo string, number int) {
	if as.recoveryRetry == nil {
		as.recoveryRetry = map[string]bool{}
	}
	as.recoveryRetry[recoveryRetryKey(repo, number)] = true
}

// liveRunFor finds the live run for repo#number, matching the repo
// case-insensitively as issueInRunRegistry does.
func liveRunFor(runs []RunIssue, repo string, number int) (RunIssue, bool) {
	for _, r := range runs {
		if r.Number == number && strings.EqualFold(r.Repo, repo) {
			return r, true
		}
	}
	return RunIssue{}, false
}

// retryHeldRecovery re-runs orphan recovery on the items an earlier recovery
// kept or held that are still in Running (#3555). An item that left Running
// (its pipeline completed) drops out of the set.
func (as *AutonomousScheduler) retryHeldRecovery(ctx context.Context) {
	as.mu.Lock()
	if len(as.recoveryRetry) == 0 {
		as.mu.Unlock()
		return
	}
	var items []RunningItem
	still := make(map[string]bool, len(as.recoveryRetry))
	for _, ri := range as.state.Running {
		k := recoveryRetryKey(ri.Repo, ri.Number)
		if as.recoveryRetry[k] {
			items = append(items, ri)
			still[k] = true
		}
	}
	as.recoveryRetry = still
	as.mu.Unlock()
	if len(items) > 0 {
		as.recoverOrphanedRunningItems(ctx, items)
	}
}

// orphanIssueClosed reads an orphaned item's issue state through the repo's own
// client when one is resolvable. Unlike issueClosedOnForge it reports a failed
// read as an error, so the caller cannot take "could not look" for "open".
func (as *AutonomousScheduler) orphanIssueClosed(ctx context.Context, owner, repoName string, number int) (bool, error) {
	if as.ghClient == nil {
		return false, fmt.Errorf("no forge client")
	}
	var issues issueGetter = gh.NewIssueService(as.ghClient)
	if as.scheduler != nil && as.scheduler.clientResolver != nil {
		issues = as.scheduler.issueServiceFor(ctx, owner, repoName)
	}
	issue, err := issues.GetIssueWithRelations(ctx, owner, repoName, number, gh.NoRelations)
	if err != nil {
		return false, err
	}
	return strings.EqualFold(issue.State, "CLOSED"), nil
}

// isTriagedAndUnblocked returns true if a Backlog node is fully triaged
// (Priority field set + a `type:*` label that isn't `type:epic`) and either
// has no `blockedBy` dependencies or every dependency is closed. Used by
// both startup and cascade promotion paths so the rules stay consistent.
//
// A dependency missing from graph.Nodes (off-board, or in a repo the graph
// build missed) holds the issue: promotion has no state resolver, so an
// unknown blocker is never treated as satisfied (#2744). This matches the
// dispatch gate evaluateDeps (#306).
//
// Pre-#3253 the startup path silently skipped Backlog items with no
// `blockedBy` on the rationale "no dependencies — should already be Ready
// if triaged" — but Priority + type label is itself a triage signal. The
// new rule promotes any Backlog item that meets the triage gate, which
// matches what users expect when they land 12 P1 issues with `type:bug`
// labels and no blockers and start autonomous.
func isTriagedAndUnblocked(node *depgraph.Node, graph *depgraph.Graph, adj map[string][]string, eligible func(*depgraph.Node) bool) bool {
	if node == nil || !strings.EqualFold(node.State, "OPEN") {
		return false
	}
	if !strings.EqualFold(node.BoardStatus, "Backlog") {
		return false
	}
	if node.Priority == "" {
		return false
	}
	// Eligibility gate (#2130): a triage label alone does not vouch for an
	// issue; a user with write access must have authored or approved it. Asked
	// after the cheap board checks so a non-candidate costs no lookup. A nil
	// predicate refuses: fail closed.
	if eligible == nil || !eligible(node) {
		return false
	}
	hasType := false
	for _, label := range node.Labels {
		ll := strings.ToLower(label)
		if ll == "type:epic" {
			return false
		}
		if strings.HasPrefix(ll, "type:") {
			hasType = true
		}
	}
	if !hasType {
		return false
	}
	for _, depKey := range adj[node.ID().String()] {
		depNode, exists := graph.Nodes[depKey]
		// A blocker absent from the graph has an unknown state: fail closed,
		// as evaluateDeps does at dispatch (#306, #2744).
		if !exists || strings.EqualFold(depNode.State, "OPEN") {
			return false
		}
	}
	return true
}

// promotionRejectExcludedLabel is the rejection-tally key for promotionExcluded.
const promotionRejectExcludedLabel = "excluded-label"

// promotionExcluded reports whether an OPEN Backlog node carries a label in
// the resolved autonomous.exclude_labels (#3579). Such an issue needs a human,
// so both promotion sweeps hold it before the triage gate, as the candidate
// loop does at dispatch (#317). Non-Backlog nodes return false so their
// rejection tally stays not-open / not-backlog.
func promotionExcluded(node *depgraph.Node, excludeLabels []string) bool {
	if node == nil || !strings.EqualFold(node.State, "OPEN") || !strings.EqualFold(node.BoardStatus, "Backlog") {
		return false
	}
	_, ok := excludedLabelMatch(node.Labels, resolvedExcludeLabels(excludeLabels))
	return ok
}

// triageRejectionReason mirrors isTriagedAndUnblocked's checks in order and
// returns the first failing reason, or "" if the node is eligible. A blocker
// missing from the graph reports "unresolved-blocker" (#2744). Used only
// to populate the LastPromotionRejectionReasons tally (#288) — it is a
// read-only diagnostic helper and must never be used for gating, so
// isTriagedAndUnblocked stays the single source of truth for the rule itself.
func triageRejectionReason(node *depgraph.Node, graph *depgraph.Graph, adj map[string][]string, eligible func(*depgraph.Node) bool) string {
	if node == nil || !strings.EqualFold(node.State, "OPEN") {
		return "not-open"
	}
	if !strings.EqualFold(node.BoardStatus, "Backlog") {
		return "not-backlog"
	}
	if node.Priority == "" {
		return "no-priority"
	}
	if eligible == nil || !eligible(node) {
		return "not-vouched-for"
	}
	hasType := false
	for _, label := range node.Labels {
		ll := strings.ToLower(label)
		if ll == "type:epic" {
			return "epic"
		}
		if strings.HasPrefix(ll, "type:") {
			hasType = true
		}
	}
	if !hasType {
		return "no-type-label"
	}
	for _, depKey := range adj[node.ID().String()] {
		depNode, exists := graph.Nodes[depKey]
		if !exists {
			return "unresolved-blocker"
		}
		if strings.EqualFold(depNode.State, "OPEN") {
			return "open-blocker"
		}
	}
	return ""
}

// promoteUnblockedOnStartup scans all issues on the board and promotes any
// triaged Backlog item whose blockers are all closed (or that has no
// blockers) to Ready. Unlike promoteUnblockedToReady (which only checks
// downstream of a specific completed item), this checks ALL Backlog items
// — catching promotions that were missed because the session crashed
// before the callback fired and lifting fully-triaged greenfield items
// that never had `blockedBy` set in the first place (#3253).
func (as *AutonomousScheduler) promoteUnblockedOnStartup(ctx context.Context) {
	as.eligibility().resetTrustCycle() // a fresh eligibility cycle (#2130)
	// Same rationale as recoverOrphanedRunning: the startup promotion scan builds
	// the cross-repo graph and issues board moves, all of which hit GitHub. Run
	// them on a boardRecoveryTimeout context detached from the caller's deadline
	// so a rate-limit dip waits out the reset instead of aborting mid-promotion
	// and silently leaving fully-triaged items stuck in Backlog. Issue #3976.
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), boardRecoveryTimeout)
	defer cancel()

	graph, err := as.buildGraph(opCtx)
	if err != nil {
		log.Printf("autonomous: startup promotion: graph build failed: %v", err)
		return
	}
	logIncompleteGraph(graph)

	// rawAdjacency keeps edges to blockers missing from the graph, so
	// promotion holds on them instead of reading them as satisfied (#2744).
	adj := rawAdjacency(graph)
	promoted := 0
	considered := len(graph.Nodes)
	eligible := 0
	rejections := make(map[string]int)

	for _, node := range graph.Nodes {
		if promotionExcluded(node, as.config.ExcludeLabels) {
			rejections[promotionRejectExcludedLabel]++
			continue
		}
		if strings.EqualFold(node.BoardStatus, "Backlog") && node.Priority != "" {
			if d := as.eligibility().decideNode(opCtx, node); !d.Eligible {
				owner, repoName := splitOwnerRepo(node.Repo)
				as.raiseUntrustedAuthorSkip(owner, repoName, node.Number, node.Title, d, "triage-promotion")
			}
		}
		if !isTriagedAndUnblocked(node, graph, adj, as.eligibility().nodeEligible(opCtx)) {
			if reason := triageRejectionReason(node, graph, adj, as.eligibility().nodeEligible(opCtx)); reason != "" {
				rejections[reason]++
			}
			continue
		}
		eligible++

		// A fully-unblocked node whose pickup was deferred with a
		// blocked_dependency queue pause is now re-eligible (Issue #231).
		as.resumeBlockedDependencyPause(node.Repo, node.Number)

		owner, repoName := splitOwnerRepo(node.Repo)
		var projectNum int
		var ownerType gh.OwnerType
		for _, rc := range as.repos {
			if rc.Owner == owner && rc.Name == repoName && rc.Project > 0 {
				projectNum = rc.Project
				ownerType = rc.OwnerType
				break
			}
		}
		if projectNum == 0 {
			continue
		}

		projSvc := as.projectService(owner, projectNum, ownerType)
		if err := projSvc.MoveStatus(opCtx, owner, repoName, node.Number, "Ready"); err != nil {
			log.Printf("autonomous: startup promotion: failed to promote %s#%d to Ready: %v",
				node.Repo, node.Number, err)
			continue
		}
		promoted++
		log.Printf("autonomous: startup promotion: promoted %s#%d from Backlog → Ready (triaged: priority=%s)",
			node.Repo, node.Number, node.Priority)
	}

	as.recordPromotionDiagnostics(considered, eligible, promoted, rejections)
	log.Printf("autonomous: promoteUnblockedOnStartup: considered=%d eligible=%d promoted=%d top_rejections=%s",
		considered, eligible, promoted, topRejectionReasons(rejections))

	if promoted > 0 {
		log.Printf("autonomous: startup promotion: promoted %d issue(s) to Ready", promoted)
	}
}

// promoteUnblockedToReady builds the dependency graph, finds downstream issues
// of the just-completed item, and promotes any that are now fully unblocked
// from Backlog → Ready on the project board. This ensures the autonomous
// scheduler can pick them up on the next scan cycle.
func (as *AutonomousScheduler) promoteUnblockedToReady(parent context.Context, completedRepo string, completedIssue int) {
	as.eligibility().resetTrustCycle() // a fresh eligibility cycle (#2130)
	ctx, cancel := context.WithTimeout(parent, boardRecoveryTimeout)
	defer cancel()

	// Reuse the cached graph if it's less than 30s old — a pipeline completion
	// immediately after a cycle rebuilt the graph would otherwise double the
	// board query cost for no new information.
	as.mu.Lock()
	cached := as.graphCache
	cachedAt := as.graphCacheAt
	as.mu.Unlock()

	var graph *depgraph.Graph
	if cached != nil && time.Since(cachedAt) < 30*time.Second {
		log.Printf("autonomous: promoteUnblockedToReady: reusing fresh graph (age=%s)", time.Since(cachedAt).Round(time.Millisecond))
		graph = cached
	} else {
		var buildErr error
		graph, buildErr = as.buildGraph(ctx)
		if buildErr != nil {
			log.Printf("autonomous: promoteUnblockedToReady: graph build failed: %v", buildErr)
			return
		}
		log.Printf("autonomous: promoteUnblockedToReady: built fresh graph (%d nodes)", len(graph.Nodes))
		logIncompleteGraph(graph)
		as.mu.Lock()
		as.graphCache = graph
		as.graphCacheAt = time.Now()
		as.mu.Unlock()
	}

	// Reverse adjacency: completing "To" unblocks "From".
	// Edge semantics: From depends on To. So revAdj[To] = []From.
	completedKey := fmt.Sprintf("%s#%d", completedRepo, completedIssue)
	revAdj := graph.ReverseAdjacency()
	// rawAdjacency keeps dangling blocker edges for the fail-closed check (#2744).
	adj := rawAdjacency(graph)

	downstreamKeys := revAdj[completedKey]

	// Candidate set is the union of the completed issue's dependents AND every
	// other Backlog node in the already-built graph (#288, defect 1) — an
	// independent issue with no blockedBy edges has no entry in revAdj at all
	// and would otherwise never be considered. Dedup by key so a node that is
	// both a dependent and independently eligible isn't processed twice.
	seen := make(map[string]bool, len(downstreamKeys))
	candidateKeys := make([]string, 0, len(downstreamKeys))
	for _, k := range downstreamKeys {
		if !seen[k] {
			seen[k] = true
			candidateKeys = append(candidateKeys, k)
		}
	}
	for k := range graph.Nodes {
		if !seen[k] {
			seen[k] = true
			candidateKeys = append(candidateKeys, k)
		}
	}

	var promoted int
	considered := len(candidateKeys)
	eligible := 0
	rejections := make(map[string]int)
	for _, downKey := range candidateKeys {
		node, exists := graph.Nodes[downKey]
		if !exists {
			continue
		}
		// Human-only labels hold the issue before the triage gate (#3579).
		if promotionExcluded(node, as.config.ExcludeLabels) {
			rejections[promotionRejectExcludedLabel]++
			continue
		}
		// Triage gate is shared with promoteUnblockedOnStartup so the cascade
		// path doesn't promote items that startup would refuse (#3253).
		if strings.EqualFold(node.BoardStatus, "Backlog") && node.Priority != "" {
			if d := as.eligibility().decideNode(ctx, node); !d.Eligible {
				owner, repoName := splitOwnerRepo(node.Repo)
				as.raiseUntrustedAuthorSkip(owner, repoName, node.Number, node.Title, d, "triage-promotion")
			}
		}
		if !isTriagedAndUnblocked(node, graph, adj, as.eligibility().nodeEligible(ctx)) {
			if reason := triageRejectionReason(node, graph, adj, as.eligibility().nodeEligible(ctx)); reason != "" {
				rejections[reason]++
			}
			continue
		}
		eligible++

		// A fully-unblocked downstream node whose pickup was deferred with a
		// blocked_dependency queue pause is now re-eligible — auto-requeue it
		// without waiting for the deps-gate promote cron (Issue #231).
		as.resumeBlockedDependencyPause(node.Repo, node.Number)

		// Find the repo config to get the project number for MoveStatus.
		owner, repoName := splitOwnerRepo(node.Repo)
		var projectNum int
		var ownerType gh.OwnerType
		for _, rc := range as.repos {
			if rc.Owner == owner && rc.Name == repoName && rc.Project > 0 {
				projectNum = rc.Project
				ownerType = rc.OwnerType
				break
			}
		}
		if projectNum == 0 {
			log.Printf("autonomous: promoteUnblockedToReady: no project config for %s — skipping #%d", node.Repo, node.Number)
			continue
		}

		projSvc := as.projectService(owner, projectNum, ownerType)
		if err := projSvc.MoveStatus(ctx, owner, repoName, node.Number, "Ready"); err != nil {
			log.Printf("autonomous: promoteUnblockedToReady: failed to promote %s#%d to Ready: %v",
				node.Repo, node.Number, err)
			continue
		}
		promoted++
		log.Printf("autonomous: promoted %s#%d from Backlog → Ready (%s)",
			node.Repo, node.Number, promotionCause(downstreamKeys, downKey, completedKey))
	}

	as.recordPromotionDiagnostics(considered, eligible, promoted, rejections)
	log.Printf("autonomous: promoteUnblockedToReady: considered=%d eligible=%d promoted=%d top_rejections=%s",
		considered, eligible, promoted, topRejectionReasons(rejections))

	if promoted > 0 {
		log.Printf("autonomous: promoteUnblockedToReady: promoted %d issue(s) to Ready", promoted)
	}
}

// promotionCause names why promoteUnblockedToReady moved key. Its candidates
// include every Backlog node (#288), so most promotions are not caused by the
// completed issue. Saying "unblocked by" for those is how #2702, which depends
// on nothing, was reported as released by #2684 (#2706).
func promotionCause(dependents []string, key, completedKey string) string {
	if slices.Contains(dependents, key) {
		return "unblocked by " + completedKey
	}
	return "backlog sweep after " + completedKey + ", not a dependent"
}

// recordPromotionDiagnostics overwrites the LastPromotion* diagnostics fields
// on AutonomousState after a promotion scan (either promoteUnblockedOnStartup
// or promoteUnblockedToReady). Same overwrite-per-cycle semantics as the
// existing LastNodeCount/LastCandidateCount/LastRejectionReasons fields (#288).
func (as *AutonomousScheduler) recordPromotionDiagnostics(considered, eligible, promoted int, rejections map[string]int) {
	as.mu.Lock()
	as.state.LastPromotionConsidered = considered
	as.state.LastPromotionEligible = eligible
	as.state.LastPromotionPromoted = promoted
	as.state.LastPromotionRejectionReasons = rejections
	as.mu.Unlock()
	as.persistState()
}

// topRejectionReasons formats a rejection-reason tally for a single log line,
// e.g. "[not-backlog:12 no-priority:5 open-blocker:2]", sorted by count
// descending (ties broken alphabetically for stable output). Returns "[]" for
// an empty tally.
func topRejectionReasons(rejections map[string]int) string {
	type reasonCount struct {
		reason string
		count  int
	}
	counts := make([]reasonCount, 0, len(rejections))
	for reason, count := range rejections {
		counts = append(counts, reasonCount{reason, count})
	}
	sort.Slice(counts, func(i, j int) bool {
		if counts[i].count != counts[j].count {
			return counts[i].count > counts[j].count
		}
		return counts[i].reason < counts[j].reason
	})
	parts := make([]string, 0, len(counts))
	for _, rc := range counts {
		parts = append(parts, fmt.Sprintf("%s:%d", rc.reason, rc.count))
	}
	return "[" + strings.Join(parts, " ") + "]"
}

// resumeBlockedDependencyPause resumes a queue item paused with kind=
// "blocked_dependency" (Issue #231) once the autonomous scheduler considers the
// node fully unblocked, so autonomous mode auto-requeues it without waiting for
// the deps-gate promote cron. Additive and kind-scoped: it only resumes when a
// paused blocked_dependency item exists for this issue number — baseline_ci_red
// and upstream_failure pauses are untouched. No-op when the queue scheduler is
// absent (e.g. delegated-dispatch mode).
func (as *AutonomousScheduler) resumeBlockedDependencyPause(repo string, number int) {
	if as.scheduler == nil {
		return
	}
	for _, item := range as.scheduler.ListPausedByKind("blocked_dependency") {
		if !queueItemMatches(item, repo, number) {
			continue
		}
		if as.scheduler.ResumePaused(repo, number) {
			log.Printf("autonomous: resumed blocked_dependency pause for %s#%d — blockers now closed", repo, number)
		}
		return
	}
}

// isRunning checks if an item is already in the running set.
func (as *AutonomousScheduler) isRunning(repo string, number int) bool {
	as.mu.Lock()
	defer as.mu.Unlock()
	for _, r := range as.state.Running {
		if r.Repo == repo && r.Number == number {
			return true
		}
	}
	return false
}

// anyRunningFrom returns true if any currently-running item belongs to the
// given repo. Used to enforce sequential mode. Must be called without as.mu held.
func (as *AutonomousScheduler) anyRunningFrom(repo string) bool {
	return as.runningCountFrom(repo) > 0
}

// runningCountFrom returns the number of currently-running items for the
// given repo, including slots a headless trigger holds in the shared pool
// (#3708). Used to enforce per-repo concurrency caps. Must be called without
// as.mu held.
func (as *AutonomousScheduler) runningCountFrom(repo string) int {
	count := as.slotPoolHeldFor(repo)
	as.mu.Lock()
	defer as.mu.Unlock()
	for _, r := range as.state.Running {
		if r.Repo == repo {
			count++
		}
	}
	return count
}

// isSequentialRepo returns true if the given repo is configured for sequential
// mode (at most 1 concurrent pipeline). Equivalent to
// `maxConcurrentForRepo(repo) == 1` — when an explicit numeric cap is set, it
// takes precedence over any legacy `Sequential: true` flag.
func (as *AutonomousScheduler) isSequentialRepo(repo string) bool {
	return as.maxConcurrentForRepo(repo) == 1
}

// dispatchHeadroomFloorEnv overrides the GraphQL-remaining threshold below
// which the scheduler defers dispatching a NEW pipeline. Set to a positive
// integer to override; 0 disables the gate; invalid values fall back to the
// default. Pipelines currently in flight are unaffected — this only gates
// new dispatches so the bucket doesn't get fully exhausted.
const dispatchHeadroomFloorEnv = "NIGHTGAUGE_GITHUB_DISPATCH_FLOOR"

// defaultDispatchHeadroomFloor is the GraphQL-remaining threshold at which
// the scheduler defers a new dispatch. Each pipeline run burns ~1500-2000
// GraphQL requests across its stages (board reads, status mutations, PR
// queries, sub-issue checks). Gating at 2000 leaves enough quota for one
// pipeline to finish without exhausting the bucket; combined with the
// in-flight count, this keeps two concurrent pipelines from racing the bucket
// to zero. Per-call rateLimitFloor (default 100) is the lower backstop.
const defaultDispatchHeadroomFloor = 2000

// dispatchHeadroomFloor reads the env-override lazily so it can be retuned
// without restarting the binary. Returns 0 to disable the gate entirely.
func dispatchHeadroomFloor() int {
	v := os.Getenv(dispatchHeadroomFloorEnv)
	if v == "" {
		return defaultDispatchHeadroomFloor
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return defaultDispatchHeadroomFloor
	}
	return n
}

// hasDispatchHeadroom reports whether GitHub's GraphQL quota has enough
// headroom to safely dispatch a new pipeline. It reads the shared rate-limit
// tracker (populated by every GitHub response's X-RateLimit-* headers), so
// the check is free — no fresh GraphQL probe needed.
//
// Returns (true, "") when safe to dispatch. Returns (false, reason) when the
// remaining quota is below the configured floor; reason is a human-readable
// string suitable for logging and the state.LastRejectionReasons map.
//
// Behavior:
//   - No ghClient / no tracker / no entry yet  → allow (no data to gate on)
//   - Floor == 0 (disabled)                    → allow
//   - Reset within 30s                         → allow (let reset clear it)
//   - Otherwise: gate iff Remaining < floor
func (as *AutonomousScheduler) hasDispatchHeadroom() (bool, string) {
	if as.ghClient == nil {
		return true, ""
	}
	tracker := as.ghClient.RateLimitTracker()
	if tracker == nil {
		return true, ""
	}
	floor := dispatchHeadroomFloor()
	if floor <= 0 {
		return true, ""
	}
	entry, _, err := tracker.GetBudgetAcrossPools(as.ghClient.RateLimitTrackerUser())
	if err != nil || entry == nil {
		return true, ""
	}
	// If reset is imminent, don't gate — the bucket is about to refill and
	// holding back here just adds latency.
	now := time.Now().Unix()
	if entry.ResetAt > 0 && entry.ResetAt-now < 30 {
		return true, ""
	}
	if entry.Remaining < floor {
		resetIn := time.Duration(entry.ResetAt-now) * time.Second
		if resetIn < 0 {
			resetIn = 0
		}
		reason := fmt.Sprintf(
			"github graphql headroom too low (remaining=%d < floor=%d, resets in %s)",
			entry.Remaining, floor, resetIn.Round(time.Second))
		return false, reason
	}
	return true, ""
}

// pendingReservationTTL bounds how long a pending queue item may hold a
// board-scan slot (#2717). fillSlots takes a Go-side item within one debounce
// window of the queue.changed event that announces it, so an item still
// pending after several windows is not about to be taken; reserving its slot
// for longer only stalls the board scan, which is what kept the whole fleet
// idle behind two approval queue items in #2717.
const pendingReservationTTL = 2 * time.Minute

// slotAvailability is effectiveAvailableSlots' answer with the reservation
// counts the `no effective slots available` log reports (#2717).
type slotAvailability struct {
	available int
	// pending is every pending queue item; reserved is the subset that held a
	// slot (fresh and in a repository that is not halted).
	pending  int
	reserved int
	// running is the state.Running entries actually in flight: an entry
	// whose issue is still a pending queue item has not been taken, and is
	// represented by reserved while fresh and by nothing once expired (#3553).
	running int
}

// effectiveAvailableSlots returns how many additional pipelines can be
// dispatched right now. See slotAvailability.
//
// Must be called without as.mu held.
func (as *AutonomousScheduler) effectiveAvailableSlots() int {
	return as.slotAvailability().available
}

// slotAvailability computes the dispatchable slots, considering both the
// global MaxConcurrent ceiling (held to the workspace throttle when it
// applies, #2352) and any per-repo caps, less the slots reserved for pending
// queue items. available is 0 when all effective capacity is consumed.
//
// When every active repo has an explicit cap, the per-repo sum is the binding
// limit (e.g. MaxConcurrent=3 but only one repo with cap=1 means at most 1
// slot, not 3). When any repo has no per-repo cap, the global ceiling is the
// only constraint — that repo can absorb any remaining global capacity.
//
// A state.Running entry that is still a pending queue item is not counted as
// running (#3553). When a pending reservation expires for the first time this
// calls Scheduler.NotifyPendingWake, which emits queue.changed.
//
// Must be called without as.mu held.
func (as *AutonomousScheduler) slotAvailability() slotAvailability {
	var pendingItems []QueueItem
	if as.scheduler != nil {
		// Read before as.mu: the queue has its own lock and is never read
		// under the autonomous one.
		pendingItems = as.scheduler.QueuePendingItems()
	}
	// An item whose repository waits on a funding decision (#4245) will not be
	// dequeued, so it reserves no slot.
	// The last check's answer is used: this runs under the slot pool's
	// admission lock, where nothing may read the keychain.
	keyHeld := map[string]bool{}
	for _, it := range pendingItems {
		if as.scheduler.knownProviderKeyHold(it) {
			keyHeld[repoIssueKey(it.Repo, it.IssueNumber)] = true
		}
	}

	pendingKeys := make(map[string]bool, len(pendingItems))
	for _, it := range pendingItems {
		pendingKeys[repoIssueKey(it.Repo, it.IssueNumber)] = true
	}

	// Slots a headless trigger holds in the shared pool (#3708). Read before
	// as.mu: the pool has its own lock.
	poolHeld := 0
	if as.slotPool != nil {
		poolHeld = as.slotPool.HeldTotal()
	}

	as.mu.Lock()
	running := 0
	for _, r := range as.state.Running {
		if !pendingKeys[repoIssueKey(r.Repo, r.Number)] {
			running++
		}
	}
	globalAvail := as.dispatchCeilingLocked() - running - poolHeld
	repos := as.repos
	reserved, released := as.pendingReservationsLocked(pendingItems, keyHeld, time.Now())
	as.mu.Unlock()

	if released && as.scheduler != nil {
		// A released reservation wakes a dequeue, so the item is taken now
		// rather than at the next window reload (#3553). Outside as.mu.
		as.scheduler.NotifyPendingWake()
	}

	res := slotAvailability{pending: len(pendingItems), reserved: reserved, running: running}
	if globalAvail <= 0 {
		return res
	}

	// Reserve slots for items already sitting in the explicit queue — they are
	// about to be dispatched by fillSlots and should not be crowded out by
	// board-scan candidates in the same runCycle (#3532).
	globalAvail -= reserved
	if globalAvail <= 0 {
		return res
	}
	res.available = as.repoBoundSlots(repos, globalAvail)
	return res
}

// pendingReservationsLocked counts the pending queue items that hold a
// board-scan slot (#2717). An item reserves nothing when the fleet or its
// repository is halted — fillSlots will not take it, so the slot would sit
// idle until the halt lifts — or when it has been pending longer than
// pendingReservationTTL; the first time an item expires, a warning names it
// and released reports it, so the caller can wake a dequeue (#3553).
//
// Caller MUST hold as.mu.
func (as *AutonomousScheduler) pendingReservationsLocked(items []QueueItem, keyHeld map[string]bool, now time.Time) (reserved int, released bool) {
	if len(items) == 0 || machineHalted(as.state) {
		return 0, false
	}
	for _, it := range items {
		if repoPaused(as.state, it.Repo) || keyHeld[repoIssueKey(it.Repo, it.IssueNumber)] {
			continue
		}
		age := now.Sub(it.AddedAt)
		if !it.AddedAt.IsZero() && age > pendingReservationTTL {
			key := fmt.Sprintf("%s#%d@%d", it.Repo, it.IssueNumber, it.AddedAt.UnixNano())
			if !as.expiredPendingWarned[key] {
				if as.expiredPendingWarned == nil {
					as.expiredPendingWarned = make(map[string]bool)
				}
				as.expiredPendingWarned[key] = true
				released = true
				log.Printf("autonomous: WARNING pending queue item %s#%d has not been taken for %s (limit %s) — releasing its slot reservation to the board scan",
					it.Repo, it.IssueNumber, age.Round(time.Second), pendingReservationTTL)
			}
			continue
		}
		reserved++
	}
	return reserved, released
}

// repoBoundSlots applies the per-repo caps to globalAvail.
func (as *AutonomousScheduler) repoBoundSlots(repos []depgraph.RepoConfig, globalAvail int) int {
	if len(repos) == 0 {
		// No repos configured — global ceiling is the only constraint.
		return globalAvail
	}

	// Sum remaining capacity across active repos. If any repo lacks a per-repo
	// cap, the global ceiling is the binding constraint (that repo is uncapped).
	totalRepoCap := 0
	for _, rc := range repos {
		cap := as.maxConcurrentForRepo(rc.FullName())
		if cap == 0 {
			return globalAvail
		}
		rem := cap - as.runningCountFrom(rc.FullName())
		if rem > 0 {
			totalRepoCap += rem
		}
	}
	if totalRepoCap < globalAvail {
		return totalRepoCap
	}
	return globalAvail
}

// maxConcurrentForRepo returns the per-repo concurrency cap. 0 means
// "no per-repo cap" (the scheduler defers to the global cap).
//
// Resolution order:
//  1. RepositoryMaxConcurrent override (when > 0) wins.
//  2. Otherwise PerRepoMax (concurrency.per_repo_max, default 1).
//
// Always returns >= 1 — every repo has a per-repo cap (default serialize).
// Accepts both short and fully-qualified ("owner/repo") names.
func (as *AutonomousScheduler) maxConcurrentForRepo(repo string) int {
	if v, ok := as.config.RepositoryMaxConcurrent[repo]; ok && v > 0 {
		return v
	}
	parts := strings.SplitN(repo, "/", 2)
	short := parts[len(parts)-1]
	if v, ok := as.config.RepositoryMaxConcurrent[short]; ok && v > 0 {
		return v
	}
	if as.config.PerRepoMax > 0 {
		return as.config.PerRepoMax
	}
	return 1 // concurrency.per_repo_max default — serialize per repo
}

// complete transitions the scheduler to a terminal state and writes a
// persistent exit event to .git/nightgauge/logs/autonomous-exits.jsonl
// so that crashes and shutdowns can be diagnosed after the fact.
func (as *AutonomousScheduler) complete(reason string) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.state.Status = reason
	as.setRunningLocked(false)
	as.persistStateLocked()
	as.fireStatusChangeLocked()
	log.Printf("autonomous: scheduler completed with status=%s (cycles=%d, completed=%d, failed=%d)",
		reason, as.state.CyclesRun, len(as.state.Completed), len(as.state.Failed))
	as.writeExitEvent(reason)
}

// writeExitEvent appends a JSON line to the autonomous exit log for
// post-mortem diagnosis. Called under as.mu.
func (as *AutonomousScheduler) writeExitEvent(reason string) {
	if as.workspaceRoot == "" {
		return
	}
	logDir, err := layout.CloneLogsDir(as.workspaceRoot)
	if err != nil {
		log.Printf("autonomous: exit event not recorded: %v", err)
		return
	}
	_ = os.MkdirAll(logDir, 0755)
	logPath := filepath.Join(logDir, "autonomous-exits.jsonl")

	runningNums := make([]int, 0, len(as.state.Running))
	for _, r := range as.state.Running {
		runningNums = append(runningNums, r.Number)
	}

	entry := map[string]interface{}{
		"timestamp":    time.Now().UTC().Format(time.RFC3339),
		"reason":       reason,
		"cycles":       as.state.CyclesRun,
		"completed":    len(as.state.Completed),
		"failed":       len(as.state.Failed),
		"running":      runningNums,
		"tokens_spent": as.state.TokensSpent,
		"pid":          os.Getpid(),
	}
	if as.state.Safety != nil {
		entry["safety"] = as.state.Safety
	}

	data, err := json.Marshal(entry)
	if err != nil {
		log.Printf("autonomous: failed to marshal exit event: %v", err)
		return
	}
	data = append(data, '\n')

	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		log.Printf("autonomous: failed to open exit log: %v", err)
		return
	}
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		log.Printf("autonomous: failed to write exit event: %v", err)
	}
}

// writeCrashExitEvent writes a crash exit record to autonomous-exits.jsonl.
// Safe to call from a panic recovery — does not acquire as.mu and reads only
// as.workspaceRoot which is set at construction and never mutated.
func (as *AutonomousScheduler) writeCrashExitEvent(panicMsg, stackTrace string) {
	if as.workspaceRoot == "" {
		return
	}
	logDir, err := layout.CloneLogsDir(as.workspaceRoot)
	if err != nil {
		log.Printf("autonomous: exit event not recorded: %v", err)
		return
	}
	_ = os.MkdirAll(logDir, 0755)
	logPath := filepath.Join(logDir, "autonomous-exits.jsonl")

	entry := map[string]interface{}{
		"timestamp":     time.Now().UTC().Format(time.RFC3339),
		"reason":        "crashed",
		"pid":           os.Getpid(),
		"error_message": panicMsg,
		"stack_trace":   stackTrace,
	}

	data, err := json.Marshal(entry)
	if err != nil {
		log.Printf("autonomous: failed to marshal crash exit event: %v", err)
		return
	}
	data = append(data, '\n')

	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		log.Printf("autonomous: failed to open exit log for crash event: %v", err)
		return
	}
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		log.Printf("autonomous: failed to write crash exit event: %v", err)
	}
}

// persistState writes the autonomous state to disk atomically.
func (as *AutonomousScheduler) persistState() {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.persistStateLocked()
}

// persistStateLocked writes state to disk. Caller must hold as.mu.
// pendingRetriesLocked projects retryBackoff into its exported form, keeping
// only entries still in the future and ordering them by deadline so the
// soonest-to-run is first and the serialized output is stable across writes
// (Go map iteration is randomized; an unsorted slice would churn the state file
// and any diff of it).
//
// Caller must hold as.mu.
func (as *AutonomousScheduler) pendingRetriesLocked() []PendingRetry {
	if len(as.retryBackoff) == 0 {
		return nil
	}
	// Titles are not carried on retryPlan — they live on the failure record the
	// same handler just wrote. Index them once rather than scanning per entry.
	titles := make(map[string]string, len(as.state.Failed))
	for _, f := range as.state.Failed {
		titles[fmt.Sprintf("%s#%d", f.Repo, f.Number)] = f.Title
	}

	now := time.Now()
	out := make([]PendingRetry, 0, len(as.retryBackoff))
	for key, plan := range as.retryBackoff {
		if !plan.Until.After(now) {
			continue // expired: eligible now, not waiting
		}
		repo, number, ok := splitRepoIssueKey(key)
		if !ok {
			continue
		}
		out = append(out, PendingRetry{
			Repo:       repo,
			Number:     number,
			Title:      titles[key],
			RetryAfter: plan.Until.UTC().Format(time.RFC3339),
			Kind:       plan.Kind,
			Reason:     plan.Reason,
			Attempts:   plan.Attempts,
		})
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RetryAfter != out[j].RetryAfter {
			return out[i].RetryAfter < out[j].RetryAfter
		}
		if out[i].Repo != out[j].Repo {
			return out[i].Repo < out[j].Repo
		}
		return out[i].Number < out[j].Number
	})
	return out
}

// splitRepoIssueKey parses the "owner/repo#number" key used throughout the
// scheduler's in-memory maps.
func splitRepoIssueKey(key string) (repo string, number int, ok bool) {
	i := strings.LastIndex(key, "#")
	if i <= 0 || i == len(key)-1 {
		return "", 0, false
	}
	n, err := strconv.Atoi(key[i+1:])
	if err != nil {
		return "", 0, false
	}
	return key[:i], n, true
}

func (as *AutonomousScheduler) persistStateLocked() {
	if as.workspaceRoot == "" {
		return
	}
	// Project the in-memory backoff map onto the exported state before every
	// write, so "this issue is waiting, and why" reaches the UI on the same
	// state push that removed it from Running (#195). Rebuilt from scratch each
	// time rather than mutated, so a retry that dispatched or an issue that was
	// cleared simply stops appearing.
	as.state.PendingRetries = as.pendingRetriesLocked()
	data, err := json.MarshalIndent(as.state, "", "  ")
	if err != nil {
		log.Printf("autonomous: failed to marshal state: %v", err)
		return
	}
	// One autonomous scheduler per checkout (ADR-024 § 7): its state is an
	// unkeyed singleton in CHECKOUT. A workspace root outside a git checkout
	// has none, and the write is logged and skipped rather than landing in
	// the working tree.
	if _, err := layout.WriteCheckoutFile(as.workspaceRoot, AutonomousStateName, bytes.NewReader(data)); err != nil {
		log.Printf("autonomous: failed to write state: %v", err)
	}
}

// loadState reads persisted state from disk. Called on construction.
func (as *AutonomousScheduler) loadState() {
	if as.workspaceRoot == "" {
		return
	}
	p, err := AutonomousStatePath(as.workspaceRoot)
	if err != nil {
		log.Printf("autonomous: failed to resolve state: %v", err)
		return
	}
	data, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		log.Printf("autonomous: failed to read state: %v", err)
		return
	}
	var loaded AutonomousState
	if err := json.Unmarshal(data, &loaded); err != nil {
		log.Printf("autonomous: failed to parse state: %v", err)
		return
	}
	// Only restore non-terminal states as "stopped" (need explicit restart).
	// Terminal states (complete, budget_exhausted, safety_tripped) are preserved as-is.
	//
	// RestartedFromRunning records HOW the process died — a persisted
	// running/paused status means nobody called Stop()/complete() (#274). It
	// is deliberately independent of the halt latch below.
	reconciledOnLoad := false
	if loaded.Status == "running" || loaded.Status == "paused" {
		loaded.Status = "stopped"
		loaded.RestartedFromRunning = true
		reconciledOnLoad = true
	}
	// #405 — the machine-halt latch outranks whatever status reached disk.
	// The halt is a human-must-triage state exactly like safety_tripped: the
	// scheduler stopped the whole fleet and raised a blocking_fleet card
	// asking a person to decide. Nothing about a process ending resolves
	// that, so no exit status may answer the card on the operator's behalf —
	// and every exit path writes one, which is why the fact cannot live in
	// Status. complete() persists "cancelled" on SIGTERM (VS Code reload,
	// `serve` shutdown) and "stopped" on Stop(); a hard crash leaves the raw
	// "paused" that the downgrade above then rewrites. All three used to come
	// back as an ordinary ended session, with Start the only way forward and
	// Start the path that erased the provenance the standing-card predicate
	// reads.
	if halt := loaded.MachineHalt; halt != nil && loaded.Status != halt.Status {
		log.Printf("autonomous: restoring latched machine halt across restart (tag=%s, status=%s, exit status was %q): %s",
			halt.Tag, halt.Status, loaded.Status, loaded.PauseReason)
		loaded.Status = halt.Status
		reconciledOnLoad = true
	}
	// Preserve stale Running items on load so RecoverOrphanedRunning can
	// observe them and reset each board item to "Ready". Previously loadState
	// nil'd Running here, which ran BEFORE the serve-startup recovery
	// goroutine fired — so recovery saw an empty list and the GitHub project
	// board kept the items stuck "In progress" indefinitely. Clearing now
	// happens inside RecoverOrphanedRunning after the board writes succeed.
	if len(loaded.Running) > 0 {
		log.Printf("autonomous: carrying %d orphaned running item(s) forward for recovery", len(loaded.Running))
	}
	// Refinement orphans have no board-status side effect — safe to drop.
	if len(loaded.RefinementRunning) > 0 {
		log.Printf("autonomous: clearing %d stale refinement running items from previous session", len(loaded.RefinementRunning))
		loaded.RefinementRunning = nil
	}
	// Migrate legacy duplicate Failed entries (one-per-attempt) into the
	// deduplicated {repo, number} → AttemptCount shape. Idempotent.
	if before := len(loaded.Failed); before > 0 {
		loaded.Failed = dedupeFailedItems(loaded.Failed)
		if after := len(loaded.Failed); after < before {
			log.Printf("autonomous: migrated %d legacy failure rows into %d deduplicated entries",
				before, after)
		}
	}
	as.state = &loaded
	log.Printf("autonomous: loaded state from disk (status=%s, completed=%d, failed=%d)",
		loaded.Status, len(loaded.Completed), len(loaded.Failed))
	// Flush the load-time reconcile immediately rather than leaving it in
	// memory only — otherwise a process that crashes again before the next
	// scan cycle leaves state.json claiming "running" forever (Issue #274).
	// This covers the preserved-halt branch too: it still writes
	// RestartedFromRunning, and a second crash must not lose it. loadState
	// runs single-threaded during construction, before `as` is exposed to
	// other goroutines, so no additional locking is needed here (consistent
	// with the unguarded as.state assignment above).
	if reconciledOnLoad {
		as.persistStateLocked()
	}
}

// recordFailureLocked appends a failure for a specific issue, deduplicating
// against any prior FailedItem for the same `{repo, number}`. Caller MUST
// hold `as.mu`.
//
// Why this exists: the previous implementation appended a new FailedItem per
// attempt, so an issue that failed six times produced six rows in both the
// state file and the status display. Besides the display clutter, the state
// file grew unboundedly for retry-heavy issues. Dedup-on-write keeps one row
// per issue with `AttemptCount` + first/last timestamps.
// latestFailureKindLocked returns the kind of the latest recorded failure of
// repo#number, or "" when none is recorded. Caller holds as.mu.
func (as *AutonomousScheduler) latestFailureKindLocked(repo string, number int) string {
	if as.state == nil || number == 0 {
		return ""
	}
	for i := range as.state.Failed {
		if f := as.state.Failed[i]; f.Repo == repo && f.Number == number {
			return f.Kind
		}
	}
	return ""
}

func (as *AutonomousScheduler) recordFailureLocked(repo string, number int, title, failedAt, reason, kind string) {
	// A new attempt supersedes an operator retry of an In-review issue (#4289).
	delete(as.state.RetryInReview, fmt.Sprintf("%s#%d", repo, number))
	for i := range as.state.Failed {
		f := &as.state.Failed[i]
		if f.Repo == repo && f.Number == number {
			f.FailedAt = failedAt
			f.Reason = reason
			// Kind tracks the latest attempt alongside FailedAt/Reason: a
			// human-decision halt on the newest attempt must hold the item
			// even when an earlier attempt was a plain crash, and equally a
			// retryable crash after an approval landed must not keep it held.
			f.Kind = kind
			// The cap branch sets it again after this write; any other
			// attempt is not at a cap.
			f.RetryCapped = false
			// A new attempt's outcome supersedes an earlier approval's
			// pending board move (#2717): a fresh architecture halt waits
			// for a fresh approval.
			f.ReleasePending = false
			// A new attempt's outcome supersedes an earlier key-fallback
			// retry schedule (#4232): only the branch that wrote this
			// attempt re-arms the flag.
			f.KeyFallbackRetry = false
			f.RetryMerge = false
			if f.AttemptCount < 1 {
				// Legacy entry without count — treat as one prior attempt.
				f.AttemptCount = 1
			}
			f.AttemptCount++
			if f.FirstFailedAt == "" {
				f.FirstFailedAt = failedAt
			}
			if f.Title == "" && title != "" {
				f.Title = title
			}
			return
		}
	}
	as.state.Failed = append(as.state.Failed, FailedItem{
		Repo:          repo,
		Number:        number,
		Title:         title,
		FailedAt:      failedAt,
		Reason:        reason,
		Kind:          kind,
		AttemptCount:  1,
		FirstFailedAt: failedAt,
	})
}

// markRetryCappedLocked flags the issue's Failed entry as recorded at its
// retry cap, which holds it for an operator (FailedItem.hold). Call it right
// after the recordFailureLocked that wrote the capped attempt. Caller must
// hold as.mu.
func (as *AutonomousScheduler) markRetryCappedLocked(repo string, number int) {
	for i := range as.state.Failed {
		if f := &as.state.Failed[i]; f.Repo == repo && f.Number == number {
			f.RetryCapped = true
			return
		}
	}
}

// markRetryMergeLocked flags every merge_queue_base_failed entry in scope
// (an issue key, or "" for all) for one re-admission by the in-review
// reconcile (#3979). Reports whether any entry changed. Caller must hold
// as.mu.
func (as *AutonomousScheduler) markRetryMergeLocked(scope string) bool {
	if as.state == nil {
		return false
	}
	changed := false
	for i := range as.state.Failed {
		f := &as.state.Failed[i]
		if f.Kind != TerminalKindMergeQueueBaseFailed || f.RetryMerge {
			continue
		}
		if scope != "" && fmt.Sprintf("%s#%d", f.Repo, f.Number) != scope {
			continue
		}
		f.RetryMerge = true
		changed = true
	}
	return changed
}

// markRetryInReviewLocked records an operator retry of one parked issue for
// one re-admission by the in-review reconcile (#4289). The bulk scope "" is
// not a parked-card action and records nothing, and a
// merge_queue_base_failed entry keeps its own RetryMerge rule (#3979).
// Reports whether the state changed. Caller must hold as.mu.
func (as *AutonomousScheduler) markRetryInReviewLocked(key string) bool {
	if as.state == nil || key == "" || as.state.RetryInReview[key] {
		return false
	}
	for _, f := range as.state.Failed {
		if fmt.Sprintf("%s#%d", f.Repo, f.Number) == key && f.Kind == TerminalKindMergeQueueBaseFailed {
			return false
		}
	}
	if as.state.RetryInReview == nil {
		as.state.RetryInReview = map[string]bool{}
	}
	as.state.RetryInReview[key] = true
	return true
}

// markKeyFallbackRetryLocked flags the issue's Failed entry as carrying a
// scheduled retry through the key gate (#4232, #4245), which lifts the kind's
// operator hold (FailedItem.hold). Call it right after the
// recordFailureLocked that wrote the attempt. Caller must hold as.mu.
func (as *AutonomousScheduler) markKeyFallbackRetryLocked(repo string, number int) {
	for i := range as.state.Failed {
		if f := &as.state.Failed[i]; f.Repo == repo && f.Number == number {
			f.KeyFallbackRetry = true
			return
		}
	}
}

// dedupeFailedItems collapses legacy duplicate FailedItem entries (one per
// attempt) into a single entry per `{repo, number}` with summed AttemptCount,
// earliest FirstFailedAt, and latest FailedAt/Reason. Idempotent — safe to
// run on already-deduplicated state.
func dedupeFailedItems(items []FailedItem) []FailedItem {
	if len(items) == 0 {
		return items
	}
	type key struct {
		repo   string
		number int
	}
	order := make([]key, 0, len(items))
	merged := make(map[key]*FailedItem, len(items))
	for _, f := range items {
		k := key{f.Repo, f.Number}
		attempts := f.AttemptCount
		if attempts < 1 {
			attempts = 1
		}
		existing, ok := merged[k]
		if !ok {
			copy := f
			copy.AttemptCount = attempts
			if copy.FirstFailedAt == "" {
				copy.FirstFailedAt = copy.FailedAt
			}
			merged[k] = &copy
			order = append(order, k)
			continue
		}
		existing.AttemptCount += attempts
		// FailedAt/Reason = latest by timestamp.
		if f.FailedAt > existing.FailedAt {
			existing.FailedAt = f.FailedAt
			if f.Reason != "" {
				existing.Reason = f.Reason
			}
			// Kind follows FailedAt/Reason — the merged row must describe the
			// latest attempt, or a legacy duplicate pair could collapse a
			// human-decision hold into a retryable one (#1486).
			existing.Kind = f.Kind
			existing.RetryCapped = f.RetryCapped
		}
		// FirstFailedAt = earliest non-empty timestamp.
		candidateFirst := f.FirstFailedAt
		if candidateFirst == "" {
			candidateFirst = f.FailedAt
		}
		if existing.FirstFailedAt == "" || candidateFirst < existing.FirstFailedAt {
			existing.FirstFailedAt = candidateFirst
		}
		if existing.Title == "" && f.Title != "" {
			existing.Title = f.Title
		}
	}
	out := make([]FailedItem, 0, len(order))
	for _, k := range order {
		out = append(out, *merged[k])
	}
	return out
}

// reconcileStateAgainstGraph removes items from the completed/failed lists
// whose issues are still OPEN on GitHub. This handles cases where the pipeline
// recorded success/failure but failed to close the issue (e.g., cross-repo
// routing bug) or where VS Code restarted with stale state. Items whose issues
// are genuinely CLOSED remain in the lists to avoid re-processing.
// architectureApprovalLabel resolves the label a human applies to grant the
// architecture-approval gate, from pipeline.architecture_approval.approval_label
// with the same default the gate uses. Read through config so the reconcile and
// `nightgauge approval-gate` can never disagree about which label is the grant.
func (as *AutonomousScheduler) architectureApprovalLabel() string {
	if as == nil || as.workspaceRoot == "" {
		return config.DefaultArchitectureApprovalLabel
	}
	cfg, err := config.Load(as.workspaceRoot)
	if err != nil || cfg == nil {
		return config.DefaultArchitectureApprovalLabel
	}
	return cfg.Pipeline.ResolveArchitectureApprovalLabel()
}

// holdReleased reports whether the human action that a held FailedItem is
// waiting for has landed, and names what it looked at either way.
//
// HoldArchitectureApproval is released by exactly the two grants
// `nightgauge approval-gate` reads: the approval label on the issue, or
// `.git/nightgauge/pipeline/approval-<n>.json` carrying `{"approved": true}`. A
// truncated label list (#998) can only hide a label that IS there, so it can
// only extend the hold — the safe direction, and the approval file still
// releases it.
//
// HoldOperatorResume is never released here. The kind means a person must do
// something outside the pipeline, so nothing the pipeline observes about the
// issue can stand in for that; the release paths are Resume, ResumeRepo and
// ClearIssueFailures, which drop the entry outright.
//
// Deliberately NOT a board-status check. The sideline's board move is
// asynchronous (goTrackedBoardOp), so at reconcile time the row can still read
// the status it had before the halt — which makes "the status changed" and "the
// move has not landed yet" indistinguishable. That ambiguity is bug #1486's
// third symptom, and reading the board here would reintroduce it.
//
// Caller MUST hold as.mu.
func (as *AutonomousScheduler) holdReleased(f FailedItem, node *depgraph.Node, approvalLabel string) (bool, string) {
	switch f.hold() {
	case HoldArchitectureApproval:
		for _, l := range node.Labels {
			if strings.EqualFold(l, approvalLabel) {
				return true, fmt.Sprintf("issue carries the %q label", approvalLabel)
			}
		}
		if as.architectureApprovalFileGranted(f.Repo, f.Number) {
			return true, fmt.Sprintf("%s/approval-%d.json grants approval", layout.PipelineStateDisplay(), f.Number)
		}
		return false, fmt.Sprintf("the %q label or an approval file", approvalLabel)
	case HoldOperatorResume:
		return false, "an explicit `autonomous resume` / clear-failures for the issue"
	}
	return true, "kind is retryable"
}

// architectureApprovalFileGranted reports whether the issue's approval file
// grants the architecture gate, read from the repo root the run itself would
// use so a multi-repo workspace looks in the checkout the approving human
// wrote to. An unresolvable root or an unreadable/absent file is "not
// approved" — the hold stands, which is the direction that cannot bypass a
// human.
func (as *AutonomousScheduler) architectureApprovalFileGranted(repo string, issue int) bool {
	root := as.workspaceRoot
	if as.scheduler != nil {
		if resolved, err := as.scheduler.resolveRunRoot(repo); err == nil && resolved != "" {
			root = resolved
		}
	}
	if root == "" {
		return false
	}
	b, err := os.ReadFile(pipelineStatePath(root, fmt.Sprintf("approval-%d.json", issue)))
	if err != nil {
		return false
	}
	var v struct {
		Approved bool `json:"approved"`
	}
	return json.Unmarshal(b, &v) == nil && v.Approved
}

// resumeNoOpKind names a run that resumed at pr-merge, did no work and left the
// issue open (#2878). It parks at once: Ready was withheld, so no second run
// would ever come. A closed issue was simply finished and has no kind.
func resumeNoOpKind(runtime *state.RuntimeState, success bool) string {
	if success && runtime != nil {
		if snap := runtime.Snapshot(); snap.MergeNoOp && snap.ReadyWithheld {
			return TerminalKindResumeNoOp
		}
	}
	return ""
}

// moveParkedToBacklog moves a parked issue to Backlog. The Failed entry is what
// holds it, so a failed move leaves the park standing.
func (as *AutonomousScheduler) moveParkedToBacklog(parent context.Context, repo string, issue int) {
	owner, repoName := splitOwnerRepo(repo)
	var projectNum int
	var ownerType gh.OwnerType
	as.mu.Lock()
	for _, rc := range as.repos {
		if rc.Owner == owner && rc.Name == repoName && rc.Project > 0 {
			projectNum, ownerType = rc.Project, rc.OwnerType
			break
		}
	}
	as.mu.Unlock()
	if projectNum == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(parent, boardRecoveryTimeout)
	defer cancel()
	const status = "Backlog"
	move := func() error {
		return as.projectService(owner, projectNum, ownerType).MoveStatus(ctx, owner, repoName, issue, status)
	}
	if as.parkedMoveStatus != nil {
		move = func() error {
			return as.parkedMoveStatus(ctx, owner, repoName, projectNum, ownerType, issue, status)
		}
	}
	if err := move(); err != nil {
		log.Printf("autonomous: could not move parked %s#%d to Backlog: %v", repo, issue, err)
	}
}

// parkedOnBoard names what parks an issue on the board: an excluded label or
// Backlog. Such an issue stays out of re-admission (#2878); the next reconcile
// after the park is lifted re-admits it.
func (as *AutonomousScheduler) parkedOnBoard(node *depgraph.Node) (string, bool) {
	if label, excluded := excludedLabelMatch(node.Labels, resolvedExcludeLabels(as.config.ExcludeLabels)); excluded {
		return fmt.Sprintf("label %q", label), true
	}
	if strings.EqualFold(node.BoardStatus, "Backlog") {
		return "Backlog", true
	}
	return "", false
}

// reconcileStateAgainstGraph re-admits or holds completed and failed entries
// against the live graph. It returns the completed items it re-admitted, for
// vetPartialReadmits (#3160).
// closedRetireKey is the pending/settled key, the graph's node key form.
func closedRetireKey(repo string, issue int) string {
	return fmt.Sprintf("%s#%d", repo, issue)
}

// noteClosedRunsLocked records each live registry issue whose graph node is
// closed and returns the closures to ask about this cycle (#3567). A pending
// closure past closedRetireHorizon moves to settled without being asked; a
// settled key is pruned once the registry no longer lists the issue, so a
// retired or long-live closure is never re-added with a fresh timestamp.
// Caller holds as.mu.
func (as *AutonomousScheduler) noteClosedRunsLocked(
	g *depgraph.Graph, live []RunIssue, now time.Time,
) []closedRetireRef {
	if as.closedRetirePending == nil {
		as.closedRetirePending = map[string]closedRetireRef{}
	}
	if as.closedRetireSettled == nil {
		as.closedRetireSettled = map[string]bool{}
	}
	liveKeys := make(map[string]bool, len(live))
	for _, r := range live {
		key := closedRetireKey(r.Repo, r.Number)
		liveKeys[key] = true
		if _, ok := as.closedRetirePending[key]; ok || as.closedRetireSettled[key] {
			continue
		}
		node := closedRetireNode(g, r.Repo, r.Number)
		if node == nil || !strings.EqualFold(node.State, forgeStateClosed) {
			continue
		}
		as.closedRetirePending[key] = closedRetireRef{r.Repo, r.Number, now}
	}
	for key := range as.closedRetireSettled {
		if !liveKeys[key] {
			delete(as.closedRetireSettled, key)
		}
	}
	var refs []closedRetireRef
	for key, r := range as.closedRetirePending {
		if now.Sub(r.since) > closedRetireHorizon {
			delete(as.closedRetirePending, key)
			as.closedRetireSettled[key] = true
			continue
		}
		refs = append(refs, r)
	}
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].repo != refs[j].repo {
			return refs[i].repo < refs[j].repo
		}
		return refs[i].issue < refs[j].issue
	})
	return refs
}

// closedRetireNode finds the graph node for a registry run. The registry repo
// may be a bare name or differ in case from the graph's owner/name key, so a
// miss on the exact key falls back to the same matching the IPC retire uses:
// case-insensitive slug, or trailing name when one side has no owner (#3567).
func closedRetireNode(g *depgraph.Graph, repo string, issue int) *depgraph.Node {
	if n, ok := g.Nodes[closedRetireKey(repo, issue)]; ok {
		return n
	}
	name := func(s string) string { return s[strings.LastIndex(s, "/")+1:] }
	for _, n := range g.Nodes {
		if n == nil || n.Number != issue {
			continue
		}
		if strings.EqualFold(n.Repo, repo) ||
			((!strings.Contains(n.Repo, "/") || !strings.Contains(repo, "/")) &&
				strings.EqualFold(name(n.Repo), name(repo))) {
			return n
		}
	}
	return nil
}

// closedRetireRef is a closed issue whose run the IPC registry may still count
// (#3567), with when the closure was first seen.
type closedRetireRef struct {
	repo  string
	issue int
	since time.Time
}

// closedRetireHorizon bounds how long a closure is re-asked: two liveness
// windows, by which time a dead run's lease has aged out. A run still sending
// traffic past it is live, and the compose reconcile covers it if it dies.
const closedRetireHorizon = 2 * runstate.LivenessWindow

const (
	// forgeStateClosed is the forge's state for a closed issue.
	forgeStateClosed = "CLOSED"
	// retireReasonClosed is the retire reason for an issue closed on the forge.
	retireReasonClosed = "issue closed on forge"
	// retireReasonNotInFlight is the retire reason format for a snapshot with
	// no live evidence; the argument is the run id.
	retireReasonNotInFlight = "not in-flight: snapshot of run %s has no live evidence"
)

func (as *AutonomousScheduler) reconcileStateAgainstGraph(g *depgraph.Graph) []CompletedItem {
	// Resolved before the lock: config.Load reads the filesystem, and the
	// architecture-approval hold below needs the same label name the gate
	// itself resolves (pipeline.architecture_approval.approval_label) rather
	// than a second hard-coded copy of the default.
	approvalLabel := as.architectureApprovalLabel()

	// Called before the lock: the provider takes the IPC registry's locks.
	// known is ignored: an unknown registry yields no list, which only means
	// the closed-on-forge trigger asks about nothing this reconcile.
	liveRuns, _ := as.LiveRunIssues()

	// Closures to ask the registry about (#3567), collected under as.mu and
	// fired by this deferred call, which runs AFTER the deferred unlock below.
	var closedRefs []closedRetireRef
	var notify RunNotInFlightFunc
	defer func() {
		if notify == nil {
			return
		}
		var settled []string
		for _, r := range closedRefs {
			if notify(r.repo, r.issue, retireReasonClosed) {
				settled = append(settled, closedRetireKey(r.repo, r.issue))
			}
		}
		if len(settled) == 0 {
			return
		}
		as.mu.Lock()
		defer as.mu.Unlock()
		for _, k := range settled {
			if _, ok := as.closedRetirePending[k]; ok {
				delete(as.closedRetirePending, k)
				as.closedRetireSettled[k] = true
			}
		}
	}()

	as.mu.Lock()
	defer as.mu.Unlock()
	notify = as.onRunNotInFlight
	if notify != nil && as.onLiveRunIssues != nil {
		closedRefs = as.noteClosedRunsLocked(g, liveRuns, time.Now())
	}

	// Prune recentClosures entries older than 60 seconds to prevent unbounded
	// growth (Issue #3661).
	for k, ts := range as.recentClosures {
		if time.Since(ts) >= 60*time.Second {
			delete(as.recentClosures, k)
		}
	}

	// Reconcile completed list
	kept := make([]CompletedItem, 0, len(as.state.Completed))
	readmitted := 0
	var readmittedItems []CompletedItem
	for _, c := range as.state.Completed {
		key := fmt.Sprintf("%s#%d", c.Repo, c.Number)
		node, exists := g.Nodes[key]
		if exists && strings.EqualFold(node.State, "OPEN") {
			// Skip re-admission if the closure was recorded within the last
			// 60 seconds — GitHub read-after-write race (Issue #3661). The
			// issue was just closed by this process; the stale OPEN read is
			// expected and transient.
			if ts, ok := as.recentClosures[key]; ok && time.Since(ts) < 60*time.Second {
				log.Printf("autonomous: skipping re-admit for %s — closed %v ago (within 60s race guard window)", key, time.Since(ts).Round(time.Second))
				kept = append(kept, c)
				continue
			}
			if why, parked := as.parkedOnBoard(node); parked {
				log.Printf("autonomous: keeping completed %s — still OPEN but parked by %s", key, why)
				kept = append(kept, c)
				continue
			}
			// Issue is still open on GitHub — remove from completed so it
			// becomes a candidate again.
			readmitted++
			readmittedItems = append(readmittedItems, c)
			log.Printf("autonomous: re-admitting %s — marked completed but still OPEN on GitHub", key)
			continue
		}
		kept = append(kept, c)
	}
	as.state.Completed = kept

	// Reconcile failed list — re-admit items still OPEN so they can be retried,
	// and prune items whose issue is CLOSED or no longer on the project board.
	//
	// "Still OPEN" is NOT on its own a licence to re-admit (#1486). A run that
	// halted on a human decision point — the architecture-approval gate, or a
	// stage declaring the issue not pipeline work — is recorded in the same
	// `state.Failed` list as a crash, and its issue is of course still open:
	// that is what it means to be waiting for a person. Re-admitting it here
	// hands it straight back to the candidate loop, which is how an approval
	// gate raised at 16:53:15.322 was re-dispatched at 16:53:18.575. Held kinds
	// leave the reconcile only when the human action their message names has
	// landed.
	keptFailed := make([]FailedItem, 0, len(as.state.Failed))
	readmittedFailed := 0
	prunedFailed := 0
	heldFailed := 0
	for _, f := range as.state.Failed {
		key := fmt.Sprintf("%s#%d", f.Repo, f.Number)
		node, exists := g.Nodes[key]
		if !exists && as.hasPRRecheckLocked(f.Repo, f.Number) {
			// (#2607) Its PR may have merged while nobody could read it,
			// closing the issue: the recheck sweep owns this entry until the
			// forge answers.
			keptFailed = append(keptFailed, f)
			log.Printf("autonomous: keeping failed %s — absent from the board, but its PR re-check is pending", key)
			continue
		}
		if !exists {
			// Issue no longer on project board — safe to drop.
			prunedFailed++
			log.Printf("autonomous: pruned failed %s — issue no longer on project board", key)
			continue
		}
		if strings.EqualFold(node.State, "OPEN") {
			if f.hold() == HoldArchitectureApproval && f.ReleasePending {
				// The release was observed on an earlier pass (or asked for
				// by the card) and its board move has not landed: keep the
				// entry and retry the move (#2717).
				heldFailed++
				keptFailed = append(keptFailed, as.continueArchitectureReleaseLocked(f, "retrying the Ready move"))
				continue
			}
			if hold := f.hold(); hold != HoldNone {
				released, why := as.holdReleased(f, node, approvalLabel)
				if !released {
					// Kept, not re-admitted: the entry IS the hold, and the
					// candidate loop reads it (see prioritize).
					heldFailed++
					keptFailed = append(keptFailed, f)
					log.Printf("autonomous: holding %s — %s (%s) awaits %s, not the rescan", key, f.Kind, hold, why)
					continue
				}
				if hold == HoldArchitectureApproval {
					// The approved issue sits in In progress or In review,
					// statuses the scheduler never dispatches, so dropping
					// the entry here would leave it parked forever (#2717).
					// The shared release keeps the entry until the issue is
					// back in Ready on every board that carries it.
					log.Printf("autonomous: approval landed for %s — %s hold: %s; moving it to Ready", key, hold, why)
					heldFailed++
					keptFailed = append(keptFailed, as.beginArchitectureReleaseLocked(f))
					continue
				}
				log.Printf("autonomous: releasing %s — %s hold cleared: %s", key, hold, why)
			}
			if why, parked := as.parkedOnBoard(node); parked {
				log.Printf("autonomous: keeping failed %s — still OPEN but parked by %s", key, why)
				keptFailed = append(keptFailed, f)
				continue
			}
			// Still open and not held — re-admit for potential retry.
			readmittedFailed++
			log.Printf("autonomous: re-admitting %s — marked failed but still OPEN on GitHub", key)
			continue
		}
		// Issue is CLOSED — prune the stale failure entry.
		prunedFailed++
		log.Printf("autonomous: pruned closed failure %s (attempts=%d)", key, f.AttemptCount)
	}
	as.state.Failed = keptFailed

	// Prune stale LifetimeIssueFailures/QuarantinedIssues keys (#127). Both
	// maps key on "repo#number" and are NOT cleared by Resume() — that's the
	// point, it's what makes the cap survive across sessions (#3020). But it
	// also means a key for an issue that was transferred to another repo or
	// deleted outright becomes permanently unclearable by rescan: the key no
	// longer exists in the live graph under that repo, so no future dispatch
	// cycle will ever see it again to naturally age it out, and manual
	// ClearIssueFailures requires knowing the exact stale key. Use the same
	// g.Nodes[key] existence check already used for Failed pruning above, for
	// consistency and to avoid a second source of truth.
	prunedLifetime := 0
	for key := range as.state.LifetimeIssueFailures {
		if _, exists := g.Nodes[key]; !exists {
			delete(as.state.LifetimeIssueFailures, key)
			prunedLifetime++
			log.Printf("autonomous: pruned stale lifetimeIssueFailures entry %s — issue no longer on project board", key)
		}
	}
	prunedQuarantine := 0
	for key := range as.state.QuarantinedIssues {
		if _, exists := g.Nodes[key]; !exists {
			delete(as.state.QuarantinedIssues, key)
			prunedQuarantine++
			log.Printf("autonomous: pruned stale quarantine entry %s — issue no longer on project board", key)
		}
	}

	if readmitted > 0 || readmittedFailed > 0 || prunedFailed > 0 || heldFailed > 0 || prunedLifetime > 0 || prunedQuarantine > 0 {
		log.Printf("autonomous: reconciled state — re-admitted %d completed + %d failed items still OPEN; held %d awaiting a human; pruned %d closed failures, %d stale lifetime-failure keys, %d stale quarantine keys",
			readmitted, readmittedFailed, heldFailed, prunedFailed, prunedLifetime, prunedQuarantine)
		as.persistStateLocked()
	}
	return readmittedItems
}

// AddTokensSpent atomically adds tokens to the spent counter.
// Called by pipeline stage completion handlers. Also feeds the safety rails
// token tracker so budget ceiling checks use live data.
func (as *AutonomousScheduler) AddTokensSpent(tokens int64) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.state.TokensSpent += tokens
	// Mirror into safety rails for budget ceiling enforcement
	if as.safetyRails != nil {
		as.safetyRails.mu.Lock()
		as.safetyRails.state.TokensUsed = as.state.TokensSpent
		as.safetyRails.mu.Unlock()
	}
}

// SafetyRails returns the safety rails instance for external integration
// (e.g., health score updates, epic checkpoint recording).
func (as *AutonomousScheduler) SafetyRails() *SafetyRails {
	return as.safetyRails
}

// RefinementRunner executes the refine skill for one issue and returns only
// when that refinement has finished — nil for success, an error naming the
// failure otherwise. The refinement semaphore slot is held for the whole call,
// in every mode (#503), so refinement_max_concurrent bounds in-flight
// refinements rather than dispatches.
type RefinementRunner func(ctx context.Context, owner, repo string, issueNumber int) error

// WithRefinementRunner installs the synchronous refinement runner. When unset,
// refinement is spawned directly through execution.Manager (CLI mode).
func (as *AutonomousScheduler) WithRefinementRunner(fn RefinementRunner) {
	as.refinementRunner = fn
}

// WithIPCRefinement routes refinement through the scheduler's StageRunner, the
// same bridge every pipeline stage crosses in extension (IPC) mode. Call it
// from the IPC entry point once the stage runner is attached; the CLI path is
// untouched and keeps using execution.Manager directly.
func (as *AutonomousScheduler) WithIPCRefinement() {
	as.refinementRunner = as.refineViaStageRunner
}

// refinementIsViable reports whether the scheduler has a path to actually
// execute a refinement. True when a refinement runner is registered — in
// extension (IPC) mode WithIPCRefinement registers one that crosses the stage
// bridge — or when the underlying execution manager has a CLI adapter. When
// both are absent refinement would synchronously panic on adapter.BuildCommand,
// so the cycle skips entirely and says so once.
func (as *AutonomousScheduler) refinementIsViable() bool {
	if as.refinementRunner != nil {
		return true
	}
	if as.scheduler == nil {
		return false
	}
	execMgr := as.scheduler.ExecMgr()
	if execMgr == nil {
		return false
	}
	return execMgr.HasAdapter()
}

// runRefinementCycle scans for unrefined issues and dispatches the refinement
// skill for each candidate. Runs on its own ticker, separate from the dispatch
// loop. Refinement failures do NOT trip the dispatch circuit breaker.
func (as *AutonomousScheduler) runRefinementCycle(ctx context.Context) {
	// A new refinement cycle asks the forge again (#2130): an approval or a
	// permission change since the last cycle must count, and an edit made
	// after an approval must void it.
	as.eligibility().resetTrustCycle()
	as.mu.Lock()
	if as.state.Status != "running" {
		as.mu.Unlock()
		return
	}
	as.state.LastRefinementScanAt = time.Now().UTC().Format(time.RFC3339)
	as.mu.Unlock()

	// Skip entirely if there is no working path to execute refinement. Prevents
	// a backend-killing nil-pointer panic in refineViaCLI when a Scheduler
	// arrives with neither a CLI adapter nor a registered refinement runner.
	if !as.refinementIsViable() {
		as.refinementUnavailableOnce.Do(func() {
			log.Printf("[refinement] disabled: no refinement runner registered and no CLI adapter configured — skipping refinement cycles")
		})
		return
	}

	// Safety rail: refinement rate limit
	if as.safetyRails != nil {
		allowed, reason := as.safetyRails.CheckBeforeRefine()
		if !allowed {
			log.Printf("[refinement] rate limit blocked: %s", reason)
			return
		}
	}

	// Scan each repo for unrefined issues. The scan's starting point rotates
	// round-robin across cycles (#502): the refinement semaphore below is
	// SCHEDULER-WIDE, so a fixed scan order lets repos[0] win the single slot
	// every cycle for as long as it has unrefined candidates, starving every
	// other repo — either they short-circuit on the exhaustion break below or
	// scan and find the slot already taken. Rotating which repo is scanned
	// first circulates the acquisition opportunity; the two #488 gates (the
	// exhaustion break and the per-candidate acquisition refusal) are
	// unchanged.
	//
	// as.repos is snapshotted here under as.mu rather than re-read per
	// iteration: ReplaceRepos and FilterRepos reassign as.repos from
	// goroutines (the manifest poller, IPC workspace-update handlers) that
	// run concurrently with this ticker and take no lock of their own. A
	// stale `numRepos` bound combined with a live re-read of as.repos is a
	// reachable index-out-of-range panic if the set shrinks mid-scan; a
	// snapshot restores the same once-evaluated-slice-header semantics
	// `range as.repos` used to give for free.
	//
	// The offset itself only advances past the repo that actually won a
	// slot this cycle (tracked as winnerAbsIdx below), not once per tick.
	// Advancing unconditionally aliases with the busy/free alternation that
	// a refinement spanning more than one tick produces (RefinementMaxConcurrent
	// default 1): a cycle that breaks immediately because the semaphore is
	// still held from the previous cycle still consumed a rotation step, and
	// with exactly two repos two such steps (one free, one busy) net back to
	// the same starting repo — reproducing the indefinite starvation #502
	// was filed to remove, just on a period of 2 instead of 1.
	const refinementEmptyTTL = 5 * time.Minute
	as.mu.Lock()
	repos := as.repos
	numRepos := len(repos)
	scanStart := 0
	if numRepos > 0 {
		scanStart = int(as.refinementScanOffset % uint64(numRepos))
	}
	as.mu.Unlock()
	if numRepos > 1 {
		log.Printf("[refinement] cycle scan starting at repo offset %d/%d", scanStart, numRepos)
	}
	// Order and skip decisions for this whole cycle are taken from ONE
	// snapshot (#1514): the cached board graph the dispatch scan already
	// built, the human-hold set, and the open-PR sets. No forge call, and the
	// tier cap it carries is workspace-wide precisely because it is answered
	// before the per-repo loop starts.
	view := as.refinementView()

	winnerAbsIdx := -1
	for scanIdx := 0; scanIdx < numRepos; scanIdx++ {
		absIdx := (scanStart + scanIdx) % numRepos
		rc := repos[absIdx]
		// Cycle-level quota short-circuit (#488). The refinement semaphore is
		// SCHEDULER-WIDE — one channel shared by every repo — so once it is
		// saturated, no repo scanned later in this cycle can dispatch anything.
		// Stop scanning here rather than letting repos 1..N-1 each pay a
		// paginated GraphQL list call every cycle just to refuse: that is the
		// GitHub API budget class epic #482 addressed. Guarding on c > 0 keeps
		// a nil or zero-capacity channel (len == cap == 0) from reading as
		// saturation. Deliberately unlogged — a long refinement would otherwise
		// print this line on every cycle.
		if c := cap(as.refinementSem); c > 0 && len(as.refinementSem) == c {
			break // semaphore exhausted — end this cycle's scanning before spending API calls (#488)
		}

		owner := rc.Owner
		repo := rc.Name
		fullRepo := fmt.Sprintf("%s/%s", owner, repo)

		// Skip repos that recently returned no candidates to avoid burning
		// GitHub API quota every 60s on repos with nothing to refine.
		as.mu.Lock()
		lastEmpty := as.refinementEmptyCache[fullRepo]
		as.mu.Unlock()
		if !lastEmpty.IsZero() && time.Since(lastEmpty) < refinementEmptyTTL {
			continue
		}

		issueSvc := gh.NewIssueService(as.ghClient)

		// Label preflight (#993). Refinement cannot record completion in a repo
		// without pipeline:refined — MarkRefined hard-errors — and the candidate
		// query excludes issues that CARRY the label, so a label absent from the
		// repo makes the exclusion inert and every issue a permanent candidate.
		// The verdict is cached per repo for refinementLabelTTL — GetRepoLabels'
		// own memoisation is per IssueService, and this loop builds a fresh one
		// every cycle, so relying on it would mean one REST call per repo per
		// tick forever. Skipping the REPO rather than failing the cycle keeps a
		// correctly-provisioned repo working while a misprovisioned sibling is
		// reported.
		//
		// It refuses ONLY on the labels that make the loop misbehave, not on the
		// whole registry: a repo that has simply never had an epic is missing
		// type:epic, and disabling its refinement for that would trade a runaway
		// loop for a silent stall.
		blockers, advisory, err := as.refinementLabelsMissing(ctx, issueSvc, owner, repo)
		if err != nil {
			// Fail closed: an unverifiable repo is not a verified-good repo, and
			// the failure mode we are guarding rewrites issue bodies.
			as.refinementWarnOnce("labelcheck:"+fullRepo, func() {
				log.Printf("[refinement] %s: could not verify required labels, skipping: %v", fullRepo, err)
			})
			continue
		}
		if len(blockers) > 0 {
			as.refinementWarnOnce("labels:"+fullRepo, func() {
				log.Printf("[refinement] %s: skipping — repo is missing required label(s) %v; run `nightgauge label ensure --owner %s --repo %s`",
					fullRepo, blockers, owner, repo)
				as.raiseRefinementLabelsMissing(owner, repo, blockers)
			})
			continue
		}
		if len(advisory) > 0 {
			// Not fatal, but worth exactly one line: these change behaviour
			// (auto-process absent sends everything to Backlog) without failing.
			as.refinementWarnOnce("labels-advisory:"+fullRepo, func() {
				log.Printf("[refinement] %s: proceeding, but missing non-blocking label(s) %v; `nightgauge label ensure --owner %s --repo %s` provisions them",
					fullRepo, advisory, owner, repo)
			})
		}
		// The condition no longer holds — retract any card raised earlier.
		as.resolveRefinementLabels(fullRepo)

		// gh.LabelEpic IS "type:epic" — the literal that used to sit beside it
		// here was a no-op duplicate, and exactly the drift a registry exists
		// to prevent.
		//
		// The listing is unlimited where it used to ask for 5 (#1514). The
		// call is the SAME single query either way — the limit only trims the
		// survivors client-side — and trimming before the ordering below is
		// what made the scan pick the five OLDEST unrefined issues rather than
		// the five about to dispatch. The per-cycle cap of five is applied by
		// planRefinement, after ordering.
		listed, err := issueSvc.ListIssuesExcludingLabels(ctx, owner, repo,
			[]string{gh.LabelRefined, gh.LabelEpic}, 0)
		if err != nil {
			log.Printf("[refinement] %s: failed to list unrefined issues: %v", fullRepo, err)
			continue
		}

		// Order by dispatch relevance and drop what can never dispatch.
		plan, skips := view.planRefinement(fullRepo, listed)
		logRefinementSkips(fullRepo, skips)
		candidates := make([]gh.UnrefinedIssue, 0, len(plan))
		for _, c := range plan {
			candidates = append(candidates, c.issue)
		}

		// An all-skipped repo caches as empty for the same reason a
		// literally-empty one does: nothing here is refinable right now, and
		// re-listing it every 60s spends quota to learn that again. The TTL is
		// short enough that a board change takes effect on its own.
		if len(candidates) == 0 {
			as.mu.Lock()
			as.refinementEmptyCache[fullRepo] = time.Now()
			as.mu.Unlock()
			continue
		}

		// Clear empty cache when candidates are found so the next cycle
		// won't skip this repo while it still has work to do.
		as.mu.Lock()
		delete(as.refinementEmptyCache, fullRepo)
		as.mu.Unlock()

		log.Printf("[refinement] %s: %d candidate(s) in dispatch order: %v", fullRepo, len(candidates), planNumbersOf(plan))

		now := time.Now()
		dispatched := 0

		for i, candidate := range candidates {
			key := fmt.Sprintf("%s#%d", fullRepo, candidate.Number)

			// Eligibility gate (#2130): an issue no writer vouched for must not
			// reach refinement — its title and body would be handed straight to
			// the model. Fail closed.
			if d := as.eligibility().decide(ctx, trust.Subject{
				Owner: owner, Repo: repo, Number: candidate.Number,
				Author: candidate.AuthorLogin, Labels: candidate.Labels, LabelsComplete: true,
			}); !d.Eligible {
				log.Printf("[refinement] %s#%d: skipping — %s", fullRepo, candidate.Number, d.Reason)
				as.raiseUntrustedAuthorSkip(owner, repo, candidate.Number, candidate.Title, d, "refinement")
				continue
			}

			// Skip if already being refined
			as.mu.Lock()
			alreadyRefining := false
			for _, r := range as.state.RefinementRunning {
				if r.Repo == fullRepo && r.Number == candidate.Number {
					alreadyRefining = true
					break
				}
			}
			as.mu.Unlock()
			if alreadyRefining {
				continue
			}

			// Skip if being dispatched through pipeline
			if as.isRunning(fullRepo, candidate.Number) {
				continue
			}

			// Skip if within per-issue cooldown
			as.mu.Lock()
			cooldownUntil, hasCooldown := as.refinementCooldown[key]
			as.mu.Unlock()
			if hasCooldown && now.Before(cooldownUntil) {
				continue
			}

			// Skip an issue that has failed refinement maxRefinementFailures
			// times in a row (#993). The cooldown above bounds how OFTEN an
			// issue is retried; nothing bounded how MANY times, so a
			// deterministic failure — a missing pipeline:refined label being
			// the motivating case — retried forever at the rail's cap. The
			// counter is only cleared by a success or an operator resume, so
			// this is a genuine terminal state rather than a longer cooldown.
			if as.refinementExhausted(key) {
				as.refinementWarnOnce("gaveup:"+key, func() {
					log.Printf("[refinement] %s#%d: giving up after %d consecutive failures",
						fullRepo, candidate.Number, maxRefinementFailures)
					as.raiseRefinementExhausted(owner, repo, candidate.Number, candidate.Title)
				})
				continue
			}

			// Try to acquire the refinement semaphore (non-blocking).
			//
			// The acquisition GATES the dispatch (#488): everything below —
			// RecordRefinementStart, the dispatch log, the goTracked spawn,
			// dispatched++ — may only run for a candidate that actually holds a
			// slot. A `break` inside the select would bind to the SELECT, not to
			// this loop, so a refusal used to fall straight through into a
			// dispatch holding nothing; refineIssue's unconditional
			// `<-as.refinementSem` release then parked forever on the empty
			// channel and drainBackground's join never returned.
			acquired := false
			select {
			case as.refinementSem <- struct{}{}:
				acquired = true
			default:
			}
			if !acquired {
				// Refusal stops THIS REPO's dispatching for the rest of the
				// cycle — the `break` leaves the candidate loop, not the repo
				// loop (#488). The semaphore itself is scheduler-wide, so a
				// slot freed mid-cycle can still be won by a later repo, but
				// only if the cycle-level exhaustion check at the top of the
				// repo loop still passed when that repo was scanned; when the
				// semaphore is already saturated at scan time, that check — not
				// this break — is what stops workspace-wide scanning.
				log.Printf("[refinement] %s: all %d refinement slots occupied", fullRepo, as.config.RefinementMaxConcurrent)
				break
			}

			if as.safetyRails != nil {
				as.safetyRails.RecordRefinementStart()
			}

			log.Printf("[refinement] Refining issue #%d (%s) — %d of %d unrefined",
				candidate.Number, candidate.Title, i+1, len(candidates))

			// candidates is built from plan in order, so plan[i] is this
			// candidate's ordering record — the selection tier the per-issue
			// log line names.
			tier := plan[i].tier
			boardStatus := plan[i].boardStatus

			// Same merge as enqueueItem's RunQueue spawn: refineIssue is a real
			// adapter invocation carrying the cycle context, so the generation
			// context is folded in to keep a drain's join bounded.
			as.goTracked(func(genCtx context.Context) {
				rctx, rcancel := context.WithCancel(ctx)
				stop := context.AfterFunc(genCtx, rcancel)
				defer stop()
				defer rcancel()
				as.refineIssue(rctx, owner, repo, candidate, refinementOrigin{
					tier:        tier,
					source:      refinementSourceCycle,
					boardStatus: boardStatus,
				})
			})
			dispatched++
		}

		if dispatched > 0 {
			winnerAbsIdx = absIdx
			as.persistState()
		}
	}

	// Advance the rotation only past a repo that actually won a slot this
	// cycle. A cycle that dispatched nothing — every repo saturated or empty
	// — leaves the offset where it was, so the next cycle gets a fair retry
	// from the same starting point instead of burning a rotation step on a
	// tick that never reached a repo at all.
	if winnerAbsIdx >= 0 {
		as.mu.Lock()
		as.refinementScanOffset = uint64((winnerAbsIdx + 1) % numRepos)
		as.mu.Unlock()
	}
}

// refinementWarnOnce runs fn the first time it sees key, and never again for
// the lifetime of the scheduler. Used for conditions that are re-evaluated
// every cycle but whose truth does not change between cycles, so the operator
// sees one line instead of one per minute.
func (as *AutonomousScheduler) refinementWarnOnce(key string, fn func()) {
	as.mu.Lock()
	if as.refinementWarned == nil {
		as.refinementWarned = make(map[string]bool)
	}
	seen := as.refinementWarned[key]
	if !seen {
		as.refinementWarned[key] = true
	}
	as.mu.Unlock()
	if !seen {
		fn()
	}
}

// refinementLabelTTL is how long a label preflight verdict stays good. Sized
// like refinementEmptyTTL: long enough that the check is not a per-cycle API
// call, short enough that provisioning a label takes effect without a restart.
const refinementLabelTTL = 5 * time.Minute

// refinementLabelVerdict is one repo's cached preflight result.
type refinementLabelVerdict struct {
	blockers  []string
	advisory  []string
	checkedAt time.Time
}

// refinementLabelsMissing splits the repo's missing required labels into the
// ones that must stop the refinement loop and the ones merely worth reporting.
//
// Only a SUCCESSFUL check is cached. An error must be retried on the next cycle
// rather than latched for the TTL, or one transient API failure pauses
// refinement for five minutes.
func (as *AutonomousScheduler) refinementLabelsMissing(ctx context.Context, issueSvc *gh.IssueService, owner, repo string) (blockers, advisory []string, err error) {
	if issueSvc == nil {
		return nil, nil, fmt.Errorf("issue service is required")
	}
	cacheKey := owner + "/" + repo

	as.mu.Lock()
	cached, ok := as.refinementLabelCheck[cacheKey]
	as.mu.Unlock()
	if ok && time.Since(cached.checkedAt) < refinementLabelTTL {
		return cached.blockers, cached.advisory, nil
	}

	repoLabels, err := issueSvc.GetRepoLabels(ctx, owner, repo)
	if err != nil {
		return nil, nil, err
	}
	blockers = gh.MissingRefinementBlockers(repoLabels)
	blocking := make(map[string]bool, len(blockers))
	for _, b := range blockers {
		blocking[b] = true
	}
	for _, name := range gh.MissingRequiredLabels(repoLabels) {
		if !blocking[name] {
			advisory = append(advisory, name)
		}
	}

	as.mu.Lock()
	if as.refinementLabelCheck == nil {
		as.refinementLabelCheck = make(map[string]refinementLabelVerdict)
	}
	as.refinementLabelCheck[cacheKey] = refinementLabelVerdict{
		blockers:  blockers,
		advisory:  advisory,
		checkedAt: time.Now(),
	}
	as.mu.Unlock()
	return blockers, advisory, nil
}

// maxRefinementFailures is the consecutive-failure threshold after which the
// candidate loop stops re-selecting an issue. Deliberately low: every retry
// spends a model call rewriting an issue body, so the cost of over-retrying is
// destroyed issue text, while the cost of giving up early is one attention
// item asking a human to look.
const maxRefinementFailures = 3

// recordRefinementFailure moves an in-flight refinement from Running → Failed
// and increments the consecutive-failure counter the candidate loop reads.
//
// Shared by refineIssue's two failure paths so they cannot drift. Before #993
// only the skill-invocation path recorded a failure; a MarkRefined error fell
// through to the SUCCESS path, which appends to RefinementCompleted and — in
// the same critical section — DELETES this counter. That delete is why adding
// a threshold alone would have fixed nothing: the counter was being reset by
// the very path the failure took.
func (as *AutonomousScheduler) recordRefinementFailure(fullRepo, key string, issue gh.UnrefinedIssue, cause error) {
	as.mu.Lock()
	as.state.RefinementRunning = removeRefinementItem(as.state.RefinementRunning, fullRepo, issue.Number)
	as.state.RefinementFailed = append(as.state.RefinementFailed, RefinementItem{
		Repo:     fullRepo,
		Number:   issue.Number,
		Title:    issue.Title,
		FailedAt: time.Now().UTC().Format(time.RFC3339),
		Reason:   cause.Error(),
	})
	as.refinementFailures[key]++
	failures := as.refinementFailures[key]
	as.mu.Unlock()
	as.persistState()
	log.Printf("[refinement] Failed #%d (%d consecutive): %v", issue.Number, failures, cause)
}

// refinementExhausted reports whether an issue has hit the consecutive-failure
// threshold, so the candidate loop can skip it instead of re-dispatching model
// work that has already failed maxRefinementFailures times.
func (as *AutonomousScheduler) refinementExhausted(key string) bool {
	as.mu.Lock()
	defer as.mu.Unlock()
	return as.refinementFailures[key] >= maxRefinementFailures
}

// refinementOrigin is the provenance of one refinement: which selection tier
// the issue came from, whether the refinement cycle or the pre-dispatch hook
// (#1522) ran it, and the board status it had when refinement started. tier is
// log-only; source and boardStatus decide the board move on completion
// (refinementBoardTarget, #2505).
type refinementOrigin struct {
	tier   int
	source string
	// boardStatus is the issue's board status at refinement start, read off
	// the cached board graph. Empty when the issue is on no polled board.
	boardStatus string
}

const (
	refinementSourceCycle       = "cycle"
	refinementSourcePreDispatch = "pre-dispatch"
)

// tierLabel renders the selection tier for the log line. "?" when the caller
// had no tier to hand over, which is honest rather than a fabricated 3.
func (o refinementOrigin) tierLabel() string {
	if o.tier <= 0 {
		return "?"
	}
	return strconv.Itoa(o.tier)
}

// sourceLabel renders the origin for the log line, never empty.
func (o refinementOrigin) sourceLabel() string {
	if o.source == "" {
		return "unknown"
	}
	return o.source
}

// refineIssue runs the refinement skill for a single issue. It manages state
// transitions, label updates, and board status. Releases the refinement
// semaphore when done — after the refinement itself has finished, in every
// mode (#503).
func (as *AutonomousScheduler) refineIssue(ctx context.Context, owner, repo string, issue gh.UnrefinedIssue, origin refinementOrigin) {
	fullRepo := fmt.Sprintf("%s/%s", owner, repo)
	key := fmt.Sprintf("%s#%d", fullRepo, issue.Number)

	defer func() {
		// Release semaphore
		<-as.refinementSem
	}()

	// Recover from any panic in the refinement path so one broken skill
	// cannot kill the whole backend process. The dispatch loop keeps
	// running; this issue is marked failed and enters the normal cooldown.
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		log.Printf("[refinement] panic recovered while refining %s#%d: %v\n%s",
			fullRepo, issue.Number, r, debug.Stack())
		as.mu.Lock()
		as.state.RefinementRunning = removeRefinementItem(as.state.RefinementRunning, fullRepo, issue.Number)
		as.state.RefinementFailed = append(as.state.RefinementFailed, RefinementItem{
			Repo:     fullRepo,
			Number:   issue.Number,
			Title:    issue.Title,
			FailedAt: time.Now().UTC().Format(time.RFC3339),
			Reason:   fmt.Sprintf("panic: %v", r),
		})
		as.refinementFailures[key]++
		as.mu.Unlock()
		as.persistState()
	}()
	now := time.Now().UTC().Format(time.RFC3339)

	// Mark as running + set cooldown
	as.mu.Lock()
	as.state.RefinementRunning = append(as.state.RefinementRunning, RefinementItem{
		Repo:      fullRepo,
		Number:    issue.Number,
		Title:     issue.Title,
		StartedAt: now,
	})
	as.refinementCooldown[key] = time.Now().Add(as.config.RefinementCooldown)
	as.mu.Unlock()
	as.persistState()

	// Run the refinement. Both arms are synchronous, so the deferred semaphore
	// release above fires when the refinement has finished, not when it was
	// handed to someone else (#503).
	var refineErr error
	if as.refinementRunner != nil {
		// Registered runner — the stage bridge in extension (IPC) mode.
		refineErr = as.refinementRunner(ctx, owner, repo, issue.Number)
	} else {
		// CLI path — invoke skill directly via execution.Manager
		refineErr = as.refineViaCLI(ctx, owner, repo, issue.Number)
	}

	issueSvc := gh.NewIssueService(as.ghClient)

	if refineErr != nil {
		log.Printf("[refinement] failed %s#%d (tier=%s, source=%s): %v",
			fullRepo, issue.Number, origin.tierLabel(), origin.sourceLabel(), refineErr)
		as.recordRefinementFailure(fullRepo, key, issue, refineErr)
		return
	}

	log.Printf("[refinement] refined %s#%d (tier=%s, source=%s)",
		fullRepo, issue.Number, origin.tierLabel(), origin.sourceLabel())

	// Adding pipeline:refined is the ONLY durable record that this issue is
	// done. Candidacy is re-derived every cycle from live GitHub labels
	// (ListIssuesExcludingLabels), and state.RefinementCompleted is write-only —
	// nothing reads it back. So a swallowed failure here does not degrade
	// gracefully: it re-queues the issue forever, rewriting a human-reviewed
	// body up to the safety rail's cap every hour, indefinitely (#993).
	// Treating it as a refinement failure both records the reason and feeds
	// the consecutive-failure threshold the candidate loop now honours.
	markRefined := as.markRefinedFn
	if markRefined == nil {
		markRefined = func(ctx context.Context, owner, repo string, number int) error {
			return issueSvc.MarkRefined(ctx, owner, repo, number)
		}
	}
	if err := markRefined(ctx, owner, repo, issue.Number); err != nil {
		as.recordRefinementFailure(fullRepo, key, issue, fmt.Errorf("mark refined: %w", err))
		return
	}

	// Determine board target status
	hasAutoProcess := false
	for _, l := range issue.Labels {
		if l == gh.LabelAutoProcess {
			hasAutoProcess = true
			break
		}
	}

	// A pre-dispatch refinement, or one of an issue a human already moved to
	// Ready or past it, leaves the board status alone (#2505).
	targetStatus, move := refinementBoardTarget(origin, hasAutoProcess, as.config.AutoActionable)
	if move {
		// Move status on project board (best-effort — may not be on board yet)
		for _, rc := range as.repos {
			if rc.Owner == owner && rc.Name == repo && rc.Project > 0 {
				projSvc := as.projectService(owner, rc.Project, rc.OwnerType)
				if err := projSvc.MoveStatus(ctx, owner, repo, issue.Number, targetStatus); err != nil {
					log.Printf("[refinement] #%d: failed to move to %s: %v", issue.Number, targetStatus, err)
				}
				break
			}
		}
	} else {
		log.Printf("[refinement] #%d: board status left unchanged (source=%s, status=%q)",
			issue.Number, origin.sourceLabel(), origin.boardStatus)
	}

	// Remove auto-process label if present (consumed, not permanent)
	if hasAutoProcess {
		issueDetail, err := issueSvc.GetIssueWithRelations(ctx, owner, repo, issue.Number, gh.NoRelations)
		if err == nil {
			repoLabels, err := issueSvc.GetRepoLabels(ctx, owner, repo)
			if err == nil {
				if labelID, ok := repoLabels[gh.LabelAutoProcess]; ok {
					if err := issueSvc.RemoveLabels(ctx, issueDetail.NodeID, []string{labelID}); err != nil {
						log.Printf("[refinement] #%d: failed to remove auto-process label: %v", issue.Number, err)
					}
				}
			}
		}
	}

	// Move from Running → Completed
	as.mu.Lock()
	as.state.RefinementRunning = removeRefinementItem(as.state.RefinementRunning, fullRepo, issue.Number)
	as.state.RefinementCompleted = append(as.state.RefinementCompleted, RefinementItem{
		Repo:        fullRepo,
		Number:      issue.Number,
		Title:       issue.Title,
		CompletedAt: time.Now().UTC().Format(time.RFC3339),
	})
	delete(as.refinementFailures, key)
	as.mu.Unlock()
	as.persistState()
	// Success makes the give-up condition untrue — retract the card rather than
	// leaving an "abandoned" notice on an issue that just refined cleanly.
	as.resolveRefinementExhausted(fullRepo, issue.Number)
	if move {
		log.Printf("[refinement] Completed #%d → %s", issue.Number, targetStatus)
	} else {
		log.Printf("[refinement] Completed #%d (board status unchanged)", issue.Number)
	}
}

// refineSkillRoots is the seam through which refinement resolves its skill
// roots. It exists so a test can point the search somewhere it controls:
// skillrender.DefaultRoots reads os.Executable() to derive the bundle root,
// which a test cannot influence, and the whole point of #1029 is that the
// bundle root must be searched.
var refineSkillRoots = skillrender.DefaultRoots

// refinementModel resolves the model refinement dispatches on, through the
// same per-stage chain as a pipeline stage (#2384): the issue-refine
// environment override, then pipeline.stage_models, and otherwise the built-in
// haiku default (stageDefaultModels, #2512) clamped into the performance mode's
// routed-tier envelope with model_routing.max_model applied. Refinement runs
// before pickup, so it has no routed tier. No mode pins issue-refine, so under
// maximum the envelope [opus, opus] raises it to opus.
// The issue has no job class before pickup, so eval advice never re-picks it.
func refinementModel(workspaceRoot string) string {
	mode := routing.ResolvePerformanceMode(workspaceRoot)
	model, _ := stageBaseModel(workspaceRoot, mode, state.StageIssueRefine, "", "")
	return normalizeDispatchTier(model)
}

// refineStageOptions composes the dispatch for the issue-refine skill.
//
// Extracted from refineViaCLI so the composition is assertable without an
// execution manager. The three fields that matter are SkillPath, Prompt and
// AllowedTools: before #1029 the first was a literal join under workspaceRoot
// and the other two were absent, so refinement spawned a prompt-less process
// in this repository and failed to locate its skill at all in every other one.
func (as *AutonomousScheduler) refineStageOptions(owner, repo string, issueNumber int, adapterName string) (execution.StageOptions, error) {
	// Same composer the pipeline stages use (scheduler.go, skillrender.Render).
	// Locating through DefaultRoots is what gives refinement the bundle root
	// #874 added: <binary>/../skills ahead of <workspaceRoot>/skills (#2718),
	// and the only root that exists in a workspace that is not the nightgauge
	// source tree.
	model := refinementModel(as.workspaceRoot)
	rendered, err := skillrender.Render(skillrender.Options{
		Stage:       string(state.StageIssueRefine),
		Model:       model,
		Adapter:     adapterName,
		SkillsRoots: refineSkillRoots(as.workspaceRoot),
		Headless:    true, // every stage this dispatches runs non-interactively (#2390)
		Warn:        func(msg string) { log.Printf("[refinement] %s", msg) },
	})
	if err != nil {
		return execution.StageOptions{}, fmt.Errorf("refinement skill render failed: %w", err)
	}
	logResolvedSkillPath(issueNumber, state.StageIssueRefine, rendered.SkillPath)

	fullRepo := fmt.Sprintf("%s/%s", owner, repo)
	return execution.StageOptions{
		Repo:        fullRepo,
		IssueNumber: issueNumber,
		Stage:       string(state.StageIssueRefine),
		SkillPath:   rendered.SkillPath,
		Model:       model,
		Timeout:     5 * time.Minute,
		CostBudget:  PipelineBudgetCeilingUSD(as.workspaceRoot),
		TargetRepo:  fullRepo,
		// Without these two the resolved SkillPath is never read by any
		// adapter: execution.Manager pipes Prompt on stdin and passes
		// AllowedTools through to the adapter. A roots-only fix would move the
		// failure from "skill not found" to "spawns and does nothing", which
		// is strictly harder to detect.
		AllowedTools: rendered.AllowedTools, // Headless: the tools a headless run is granted
		Prompt: execution.BuildPrompt(
			state.StageIssueRefine,
			rendered.Content,
			issueNumber,
			filepath.Dir(rendered.SkillPath),
			"", "",
		),
	}, nil
}

// refineViaCLI invokes the issue-refine skill directly via execution.Manager.
func (as *AutonomousScheduler) refineViaCLI(ctx context.Context, owner, repo string, issueNumber int) error {
	execMgr := as.scheduler.ExecMgr()
	if execMgr == nil {
		return fmt.Errorf("execution manager not available")
	}

	opts, err := as.refineStageOptions(owner, repo, issueNumber, execMgr.AdapterName())
	if err != nil {
		return err
	}

	result, err := execMgr.RunStage(ctx, opts)
	if err != nil {
		return fmt.Errorf("skill execution failed: %w", err)
	}
	if result != nil && result.ExitCode != 0 {
		return fmt.Errorf("skill exited with code %d", result.ExitCode)
	}

	return nil
}

// refineViaStageRunner invokes the issue-refine skill through the scheduler's
// StageRunner — in extension (IPC) mode that is IpcStageRunner, so refinement
// crosses the same pipeline.runStage / pipeline.stageResult bridge every
// pipeline stage crosses, and this call returns only when the extension has
// delivered the stage result (#1529, #503).
//
// The envelope is composed exactly as the scheduler composes a normal IPC
// stage: refineStageOptions supplies the rendered skill, its headless tool
// allowance, the prompt and the refinement timeout; Effort and Thinking are
// resolved by resolveWireEffort/resolveWireThinking, because on this path the
// scheduler is the ONLY resolver (#340/#581). No adapter is named — the
// extension owns per-stage adapter selection (#611).
func (as *AutonomousScheduler) refineViaStageRunner(ctx context.Context, owner, repo string, issueNumber int) error {
	if as.scheduler == nil || as.scheduler.stageRunner == nil {
		return fmt.Errorf("no stage runner available for refinement")
	}
	fullRepo := fmt.Sprintf("%s/%s", owner, repo)

	// The adapter name is empty for the same reason StageRunParams carries no
	// Adapter field: Go holds no adapter on this path, so anything it named
	// here would be a guess at the extension's own decision.
	opts, err := as.refineStageOptions(owner, repo, issueNumber, "")
	if err != nil {
		return err
	}

	// The refinement runs in the TARGET repo's checkout, not the launch root:
	// the daemon is multi-repo, and the refine skill reads the repository it
	// is refining an issue for. resolveRunRoot refuses rather than silently
	// rooting one repo's work in another (#882).
	runRoot, err := as.scheduler.resolveRunRoot(fullRepo)
	if err != nil {
		return fmt.Errorf("resolve repo root: %w", err)
	}

	// Refinement is not a pipeline run, so it has no run to borrow an identity
	// from; it mints its own so the stage's trace, phase and progress calls are
	// booked somewhere real instead of being dropped by an empty id (ADR-017
	// step 0b, which the dispatch boundary asserts).
	runID, err := runstate.NewRunID()
	if err != nil {
		return fmt.Errorf("mint run identity: %w", err)
	}

	// The refinement timeout is the SLOT's deadline, not just the skill's. On
	// the bridge, RunStage waits on the extension's reply until the context
	// ends — so without a deadline here a reply that never arrives (an
	// extension host that went away mid-stage) would hold a refinement slot for
	// the life of the daemon.
	runCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	result, err := as.scheduler.stageRunner.RunStage(runCtx, StageRunParams{
		Stage:        state.StageIssueRefine,
		IssueNumber:  issueNumber,
		Repo:         fullRepo,
		Model:        opts.Model,
		Effort:       resolveWireEffort(as.workspaceRoot, state.StageIssueRefine, 0),
		Thinking:     resolveWireThinking(opts.Model, routing.ResolvePerformanceMode(as.workspaceRoot)),
		Timeout:      opts.Timeout,
		SkillPath:    opts.SkillPath,
		TargetRepo:   fullRepo,
		WorktreePath: runRoot,
		RunID:        runID,
		AllowedTools: opts.AllowedTools,
		Prompt:       opts.Prompt,
	})
	if err != nil {
		return fmt.Errorf("refinement stage failed: %w", err)
	}
	if result != nil && result.ExitCode != 0 {
		if result.ErrorText != "" {
			return fmt.Errorf("refinement stage exited with code %d: %s", result.ExitCode, result.ErrorText)
		}
		return fmt.Errorf("refinement stage exited with code %d", result.ExitCode)
	}
	return nil
}

// removeRefinementItem removes a refinement item by repo+number from a slice.
func removeRefinementItem(items []RefinementItem, repo string, number int) []RefinementItem {
	filtered := items[:0]
	for _, r := range items {
		if r.Repo == repo && r.Number == number {
			continue
		}
		filtered = append(filtered, r)
	}
	return filtered
}
