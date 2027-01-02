// Package orchestrator implements the board-driven scheduling algorithm
// with cross-repo coordination, dependency ordering, and merge serialization.
package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/nightgauge/nightgauge/internal/trust"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/ci"
	"github.com/nightgauge/nightgauge/internal/cmd/followup"
	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/deliverable"
	"github.com/nightgauge/nightgauge/internal/diagnostics"
	"github.com/nightgauge/nightgauge/internal/dockercompose"
	"github.com/nightgauge/nightgauge/internal/execution"
	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/execution/codexprovision"
	stagecontext "github.com/nightgauge/nightgauge/internal/execution/context"
	"github.com/nightgauge/nightgauge/internal/execution/opencodeplugin"
	"github.com/nightgauge/nightgauge/internal/forge"
	"github.com/nightgauge/nightgauge/internal/forge/boardcache"
	"github.com/nightgauge/nightgauge/internal/git"
	"github.com/nightgauge/nightgauge/internal/gitdirs"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/hooks"
	changeClassifier "github.com/nightgauge/nightgauge/internal/intelligence/changeClassifier"
	"github.com/nightgauge/nightgauge/internal/intelligence/complexity"
	"github.com/nightgauge/nightgauge/internal/intelligence/learning"
	"github.com/nightgauge/nightgauge/internal/intelligence/routing"
	"github.com/nightgauge/nightgauge/internal/intelligence/survival"
	"github.com/nightgauge/nightgauge/internal/intelligence/tokens"
	"github.com/nightgauge/nightgauge/internal/knowledge"
	kbworkspace "github.com/nightgauge/nightgauge/internal/knowledge/workspace"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/models"
	"github.com/nightgauge/nightgauge/internal/orchestrator/gates"
	"github.com/nightgauge/nightgauge/internal/orchestrator/recovery"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
	"github.com/nightgauge/nightgauge/internal/platform"
	"github.com/nightgauge/nightgauge/internal/providerkey"
	"github.com/nightgauge/nightgauge/internal/reclaim"
	"github.com/nightgauge/nightgauge/internal/runstate"
	"github.com/nightgauge/nightgauge/internal/skillrender"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/internal/terminalkind"
	"github.com/nightgauge/nightgauge/internal/trace"
	"github.com/nightgauge/nightgauge/internal/workorder"
	"github.com/nightgauge/nightgauge/pkg/types"
)

// StageRunner abstracts skill execution for pipeline stages.
// Two implementations: ExecutionManagerRunner (auto mode) and IpcStageRunner (VSCode mode).
type StageRunner interface {
	RunStage(ctx context.Context, params StageRunParams) (*StageRunResult, error)
}

// telemetryService is the interface for platform telemetry operations used by the scheduler.
// *platform.TelemetryService satisfies this interface.
type telemetryService interface {
	EmitPipelineEvent(ctx context.Context, event platform.PipelineEvent)
	PushPipelineRun(ctx context.Context, record state.V2RunRecord)
	// SyncQueue mirrors the current queue snapshot to the platform so the web
	// dashboard shows live queued/working items. Fire-and-forget.
	SyncQueue(ctx context.Context, items []platform.QueueSyncItem)
}

// StageRunParams is the cross-mode stage execution request.
type StageRunParams struct {
	Stage       state.PipelineStage
	IssueNumber int
	Repo        string
	Model       string
	// Effort/Thinking complete the dispatch envelope next to Model (#581,
	// spike #568 §4.1: "the wire grows effort and thinking alongside model").
	// Resolved by resolveWireEffort/resolveWireThinking on the IPC path,
	// where the scheduler is the only resolver (#340) and the extension
	// executes the wire effort verbatim. On the Go-direct adapter path
	// Thinking stays env/adapter-owned (dispatch_envelope.go) and Effort is
	// resolved for the xai adapters (#606), with NIGHTGAUGE_GROK_EFFORT
	// demoted to operator override, and for the claude CLI (#4569).
	// RunOptions threads it to the CLI's --effort.
	Effort   string
	Thinking string
	// AdapterPin is the ONE thing Go may say about the adapter, and it is a
	// recovery instruction rather than a selection (#1545).
	//
	// #611 established that Go must not name the adapter on this path: the
	// extension owns per-stage selection (auto-router + stage-start fallback
	// walk), Go cannot re-derive that chain, and a guess would apply one
	// provider's decisions to another's dispatch. That reasoning is untouched
	// and this field is EMPTY on every ordinary dispatch, so the normal path
	// still carries no adapter at all.
	//
	// It is non-empty only after a usage cap exhausted the tier ladder and the
	// cap-recovery provider walk placed the stage on another provider. That is
	// not a guess at the extension's decision — it is a decision only the
	// scheduler can make, because only the scheduler knows the ladder is spent,
	// and it is useless unless the next dispatch actually lands there. The
	// extension honours it above every other rung for the same reason: the
	// configured adapter is the one whose cap just cost the run a stage.
	AdapterPin string
	// AdapterPinRequested marks AdapterPin as a remote run request's pin
	// (#1656) rather than a cap-recovery hop. A requested pin never walks the
	// fallback chain: an adapter that cannot serve it fails the stage, because
	// the requester asked for it and must not be served by another.
	AdapterPinRequested bool
	MaxTokens           int
	CostBudget          float64
	Timeout             time.Duration
	SkillPath           string
	ContextFile         string
	OutputFile          string
	TargetRepo          string
	WorktreePath        string // Absolute path for Claude CLI working directory (IPC mode only)
	// Runtime is NON-OPTIONAL for production dispatches (ADR-017 step 0b).
	// runPipeline constructs the runtime before it can reach a stage, so a nil
	// Runtime here is a programming error, not a supported configuration —
	// only tests construct it nil.
	Runtime *state.RuntimeState
	// RunID is the run identity this stage is dispatched under, populated from
	// Runtime.RunID at the single production construction site. Non-optional
	// for pipeline dispatches: IpcStageRunner.RunStage refuses to emit without
	// it rather than sending an empty id the server's identity-bearing verbs
	// would then hard-reject, silently, one swallowed `.catch` at a time
	// (ADR-017 Decision 10).
	RunID string
	// StageBudgets is pipeline.stage_budgets (#1652): the Go executor
	// resolves the stage's turn, wall-clock and token ceilings from it. The
	// extension-hosted runner does not read it yet.
	StageBudgets map[string]config.StageBudget
	AllowedTools []string
	Prompt       string
	PhaseEventFn func(stage, name string, index, total int)
	// PhasePassedFn reports a phase the run advanced beyond without ever
	// reporting it (#1924).
	PhasePassedFn func(stage, name string, index, total int)
	// Streamer receives the output of a stage this process starts itself
	// (#4570). nil when nobody listens; the extension-hosted runner never
	// reads it.
	Streamer          adapters.OutputStreamer
	SkillContent      string // Resolved skill body from platform; empty = use local file
	SkillFallbackUsed bool   // True when platform resolution failed and community skill is used
	RetroFindings     string // Prior failure findings injected on escalated retry; empty = first attempt
	IsEscalatedRetry  bool   // True when this is an escalated retry with a better model

	// ResumeSessionID threads to adapters.RunOptions.ResumeSessionID (#1643):
	// the OpenCode session id to resume, set only when this dispatch's
	// adapter, model and worktree all match the attempt that recorded it
	// (resolveResumeSessionID). Empty on every ordinary dispatch and every
	// adapter/model/worktree hop.
	ResumeSessionID string
	// LineageID is the dispatch's session lineage (#55), carried on the IPC
	// dispatch so the extension records the same id the history does.
	LineageID string
	// ProviderEnv is the keychain-stored provider key the provider-key gate
	// granted this stage (#3852), {ANTHROPIC_API_KEY: key}, or nil. Both
	// runners deliver it: the Go-direct runner in the stage env, the IPC
	// runner through a one-shot 0600 file whose path, never the key, crosses
	// IPC (#3856). It is never logged.
	ProviderEnv map[string]string
}

// openCodeCompactionCount reports how many "compaction" events the run's
// OpenCode events file at path holds (#1653), through the one reader of that
// file, opencodeplugin.CompactionCount, which contains the path to its run
// dir, bounds the read and keeps no line content. A missing file counts 0.
// A file the reader refuses (a symlink out of the run dir, a non-regular
// file) or cannot read also counts 0, and the refusal is logged rather than
// failing the stage: this is telemetry.
//
// The count needs no wait for the file to settle. session.js appends a
// compaction line synchronously inside the opencode process, while the
// session.compacted event is handled, so every compaction line is on disk
// before the CLI exits. Only the terminal "stop_verify" line is written
// after exit (#1810), and that is what WaitForRunEvent exists for.
func openCodeCompactionCount(path string) int {
	n, err := opencodeplugin.CompactionCount(path)
	if err != nil {
		log.Printf("context telemetry: compaction count unavailable, counting 0: %v", err)
		return 0
	}
	return n
}

// stageContextProbe carries one stage attempt's context-telemetry baseline
// (#1653) from before its session to after it. The zero value is an attempt
// that ran no model session (a deterministic, refused or rate-limited arm).
type stageContextProbe struct {
	session           bool
	eventsPath        string
	eventsOK          bool
	compactionsBefore int
}

// beginStageContext starts a session attempt's probe. The events file is per
// run and per output file, so a retry of a stage appends to the file its
// earlier attempts wrote: the baseline taken here makes the attempt's count
// the file's growth across its own dispatch. Only OpenCode writes the file.
func beginStageContext(adapterName, outputFile, runID string) stageContextProbe {
	p := stageContextProbe{session: true}
	if adapterName == "opencode" {
		p.eventsPath, p.eventsOK = opencodeplugin.EventsPath(outputFile, runID)
	}
	if p.eventsOK {
		p.compactionsBefore = openCodeCompactionCount(p.eventsPath)
	}
	return p
}

// compactionNote names the context compactions of an OpenCode attempt that
// ended with no state change (#2180). A session can end with its task
// unfinished after compacting (OpenCode 2.x exposes no hook to resume it,
// #3302); the note tells that apart from a model that simply stopped. It is
// empty for any other attempt.
func (p stageContextProbe) compactionNote() string {
	if !p.eventsOK {
		return ""
	}
	n := max(openCodeCompactionCount(p.eventsPath)-p.compactionsBefore, 0)
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(" (after %d context compaction(s): the session may have ended after compacting with its task unfinished)", n)
}

// record replaces the stage's context entry with this attempt's: the
// result's peak, the dispatch window and the compaction delta for a session
// attempt, and an empty entry, which clears the stage's, for an attempt that
// ran no session.
func (p stageContextProbe) record(rt *state.RuntimeState, stage state.PipelineStage, result *StageRunResult, window int) {
	if !p.session {
		rt.RecordStageContext(stage, 0, 0, nil)
		return
	}
	var compactions *int
	if p.eventsOK {
		n := max(openCodeCompactionCount(p.eventsPath)-p.compactionsBefore, 0)
		compactions = &n
	}
	peak := 0
	if result != nil {
		peak = result.PeakStepInputTokens
	}
	rt.RecordStageContext(stage, peak, window, compactions)
}

// StageRunResult is the cross-mode stage execution result.
type StageRunResult struct {
	ExitCode int
	// ProviderEnvWithheld is true when the stage was granted ProviderEnv but
	// did not receive it (#3856): the IPC runner could not write the key file,
	// or the extension did not apply it (a non-claude adapter, or a build that
	// predates the field). The scheduler then books no spend to the key.
	ProviderEnvWithheld bool
	// Cancelled is true when execution.Manager itself asked this stage to
	// exit — CancelWithGrace / StopExecution SIGTERM'd it (#564). It is
	// carried through from adapters.RunResult rather than re-derived, because
	// this is the ONE component that knows a stop was requested: the process
	// exits 143 (or traps SIGTERM and exits 0) with no error text a classifier
	// could tell apart from a genuine crash. It classifies to
	// TerminalKindOperatorStop, which is exempt from the issue's lifetime
	// failure cap (#1487).
	Cancelled bool
	// RecoverableExit carries adapters.RunResult.RecoverableExit (#2168): a
	// non-zero exit whose only errors the session recovered from. The
	// scheduler hands such a stage to its post-condition gate.
	RecoverableExit    bool
	InputTokens        int
	OutputTokens       int
	CacheReadTokens    int     // Cache read input tokens (billed at lower rate)
	CostUsd            float64 // Actual cost from Claude CLI (total_cost_usd); 0 = use calculated fallback
	FeedbackFile       string  // path to feedback context file, if written by stage
	EscalationRecorded bool    // True when the runner evaluated and recorded escalation (IPC mode)
	// FallbackRecorded is the model-unavailable sibling of EscalationRecorded
	// (#42): the runner classified the failure as an API model rejection and
	// recorded a sticky tier DOWNGRADE on the RetryEngine. The scheduler
	// retries the stage (the model resolution picks up the substitution) and
	// fans out the user-facing notification from FallbackFromModel/ToModel.
	FallbackRecorded  bool
	FallbackFromModel string
	FallbackToModel   string
	// FallbackReason is DecideCapRecovery's own operator-facing sentence for
	// the descent above (#1545) — carried rather than re-derived so the log
	// line, the run record and the Action Center card cannot tell three
	// different stories about one decision. Empty from a runner that did not
	// produce one; the card falls back to a generic sentence rather than
	// going unraised.
	FallbackReason string
	// ── #91 served-model attribution ────────────────────────────────────
	// ServedModel is the model that ACTUALLY served the stage per the CLI
	// stream (last observed). Empty when the stream carried no model info.
	// The claude CLI silently retries safety-refused turns on a fallback
	// model (its internal model_refusal_fallback event) and still exits 0,
	// so the requested model is not guaranteed to be the serving one. Cost,
	// exit-record, telemetry, and history attribution use this when set.
	// Distinct from FallbackFromModel/ToModel above, which record OUR #42
	// retry-engine downgrade, not the CLI's internal swap — this field must
	// never feed routing, sticky downgrades, or retries.
	// See docs/FAILURE_TAXONOMY.md § Model Refusal Fallback.
	ServedModel string
	// ModelProvider, UpstreamModel and Endpoint are the ADR-022 § 2 identity
	// a multi-provider adapter (opencode) reports beside ServedModel, which
	// is then the served model's recorded form: the provider that served it,
	// the model dispatched on -m, and the id of the declared endpoint that
	// served it (adapters.RunResult). Attribution only, like ServedModel.
	ModelProvider string
	UpstreamModel string
	Endpoint      string
	// ServedEffort/ServedThinking are the envelope analogues of ServedModel
	// (#606, mirroring the #91 flow): what the executor's last-mile
	// translation ACTUALLY dispatched — the codex reasoning vocabulary value,
	// the grok effort after normalization into EFFORT_LEVELS, the disable
	// interlock's "off" — never a copy of the requested wire envelope. Empty
	// means honestly-unreported (adapter with no effort axis, no first-hand
	// evidence). Attribution only, same rule as ServedModel: never feeds
	// routing, sticky substitutions, or retries.
	ServedEffort   string
	ServedThinking string
	// PluginVersion is the Nightgauge Claude plugin version the stage reported
	// loading (#2723). Empty when it reported none.
	PluginVersion string
	// RefusalFallback* echo the CLI's model_refusal_fallback event when one
	// was observed (#91). Attribution + notification only.
	RefusalFallbackFrom     string
	RefusalFallbackTo       string
	RefusalFallbackCategory string
	// ErrorText is the human-readable error reason for a non-zero exit, propagated
	// from the executor (IPC: from skillRunner stall-kill / cost-cap markers).
	// Issue #3207 — without this, IPC stall-kill failures arrived at the scheduler
	// with err==nil and ClassifyTerminalKind never matched, so the daily JSONL
	// either dropped the record or mis-classified it as subagent_crash.
	ErrorText string
	// LastOutputLines is the trailing stderr/stdout snippet (≤200 lines, ≤200KB)
	// captured by the executor at terminal failure — populated on the matching
	// V3 record's StageDetail.last_output_lines so retros have evidence.
	LastOutputLines string
	// PeakStepInputTokens is the largest prompt a single model step sent
	// (adapters.RunResult.PeakStepInputTokens): the numerator of the stage's
	// context-window utilization (#1653). 0 means the adapter exposes no
	// per-step prompt size.
	PeakStepInputTokens int

	// ── #3605 stage-exit diagnostic record fields ─────────────────────
	// Forwarded verbatim from StageResultParams (IPC mode) for persistence
	// by internal/diagnostics.WriteStageExitRecord at stage end. All
	// optional — absent values yield a terser exit record but never a
	// missing one. See docs/STAGE_EXIT_DIAGNOSTIC.md.

	// SessionID is the claude CLI conversation id captured by TS.
	SessionID string
	// Signal is the POSIX signal name delivered to the subprocess.
	Signal string
	// SignalSource names the in-binary code path that delivered Signal.
	SignalSource string
	// KillCeiling is the stable name of the LIMIT that terminated the stage
	// and KillCeilingValue is its resolved value plus derivation (#161).
	KillCeiling      string
	KillCeilingValue string
	// ElapsedMs is total wall time from stage start to exit (ms).
	ElapsedMs int64
	// IdleMsAtExit is ms since the last subprocess output chunk at exit.
	IdleMsAtExit int64
	// CacheCreationTokens is the cache-creation token count for the stage.
	CacheCreationTokens int
	// LastBashCommand is the most recent Bash tool_use input.
	LastBashCommand string
	// LastBashExit is the exit code of the matching Bash tool_result.
	LastBashExit *int
	// RecentBash is the tail of the stage's Bash history (oldest first, at
	// most 10), each entry with its own exit code. Superset of
	// LastBashCommand/LastBashExit — its last element is that same command
	// (#156).
	RecentBash []diagnostics.RecentBashEntry
	// StopHookErrored is true when the stream included a stop-hook-error.
	StopHookErrored bool
	// StderrTail is the last 4 KB of stderr from the SkillRunner ring buffer.
	StderrTail string
	// ToolCalls is the stage's bounded all-tools call log, forwarded
	// verbatim from TS via pipeline.stageResult. Superset of RecentBash —
	// covers every tool, not just Bash. (Issue #144)
	ToolCalls []diagnostics.ToolCallRecord

	// ── #3666 follow-up: budget-kill + shipped-partially via IPC ────────
	// BudgetExceeded is true when the BudgetEnforcer killed this stage.
	// Set independently of (err != nil) so the scheduler can take the
	// budget-aware branch without parsing the error text.
	BudgetExceeded bool
	// ShippedPartially is true when BudgetExceeded fired but the stage's
	// work product shipped (e.g. pr-create killed AFTER opening the PR).
	// Scheduler advances to next stage rather than retrying. See #3666.
	ShippedPartially bool
	// ShippedPRNumber is the PR the killed stage produced (0 when
	// ShippedPartially is false). Logged for operator visibility.
	ShippedPRNumber int
}

// LicenseChecker is the preflight hook for license validation.
// Returns nil result with nil error when running community tier (allow).
type LicenseChecker interface {
	CheckLicense(ctx context.Context, issueNumber int) (*LicenseCheckResult, error)
}

// LicenseCheckResult is the preflight license check outcome.
type LicenseCheckResult struct {
	Allowed    bool   `json:"allowed"`
	Tier       string `json:"tier"`
	Reason     string `json:"reason,omitempty"`
	ActionURL  string `json:"actionUrl,omitempty"`
	CacheUntil string `json:"cacheUntil,omitempty"` // ISO 8601 — re-validate when now > this
	// Status is one of "active"/"expired"/"revoked"/"suspended", or "" when
	// unknown. A CONFIRMED "revoked"/"suspended" status re-validated mid-run
	// halts the pipeline (see Scheduler.revalidateLicense) rather than merely
	// flagging-and-continuing like a passive cache-expiry. Issue #4156.
	Status string `json:"status,omitempty"`
}

// IdentityChecker is the preflight hook for per-repo GitHub identity assertion
// (#4068). Before dispatching any stage for a target repo, the scheduler asserts
// the resolved identity is the one configured for that repo's owner AND has push
// (and, when a required-review ruleset gates the base branch, admin/bypass) — so
// a read-only or wrong-user identity is rejected at preflight rather than
// surfacing later as a silent un-mergeable PR.
//
// CheckIdentity returns (allowed, reason). reason is the specific blocker when
// allowed=false (surfaced via SetStageError). Implementations MUST treat "no
// github_user configured for the repo's owner" as allowed (skip) so
// single-identity repos and CLI mode are unaffected. A nil checker on the
// scheduler disables the gate entirely.
type IdentityChecker interface {
	CheckIdentity(ctx context.Context, owner, repo string, issueNumber int) (bool, string)
}

// ExecutionManagerRunner wraps the existing execution.Manager as a StageRunner.
type ExecutionManagerRunner struct {
	execMgr *execution.Manager
}

// Bounds on the failure reason a CLI stage's stderr may contribute to
// StageRunResult.ErrorText — the shape the TS SkillRunner's inferProcessError
// already produces for the IPC path (last few non-empty stderr lines).
//
// ErrorText is CURATED BY CONTRACT (internal/ipc/pipeline_messages.go): it is
// the human-readable failure REASON, and it is the string ClassifyTerminalKind
// reads. The classifier is an ordered, first-match-wins, case-insensitive
// SUBSTRING ladder; its corpus is single-line reasons of a couple of hundred
// characters. Feeding it a buffer instead of a reason is how a `go test` line
// containing "hard cap" becomes a stall_kill and a lint line quoting
// "cost-cap-exceeded" becomes budget_exceeded. LastOutputLines is the raw
// evidence field and is deliberately never classified.
const (
	stderrReasonMaxLines = 3
	stderrReasonMaxBytes = 2 * 1024
)

// stderrFailureReason extracts the reason a CLI adapter printed on its OWN
// stderr: the last stderrReasonMaxLines non-empty lines, hard-capped at
// stderrReasonMaxBytes. Returns "" when stderr carried nothing.
//
// STDOUT IS DELIBERATELY NOT A SOURCE. For a CLI adapter, stdout is the whole
// streaming-JSON transcript — every assistant turn and every `tool_result`
// (bash output, file contents, web fetches). That is model- and tool-authored
// prose, and routing it into the substring classifier misroutes ordinary
// crashes onto uncapped recovery branches (#533 review). A CLI stage whose
// stderr is silent therefore yields an EMPTY ErrorText and keeps its pre-#533
// subagent_crash routing, which is the honest answer: we do not know why it
// died. The motivating failure needs nothing more — grok writes
// `Error: Couldn't set model …: "unknown model id"` to stderr.
//
// #1556 narrowed "empty ErrorText" to "empty ErrorText when there is also no
// vendor line on a transcript-free stdout" — see vendorStdoutFailureReason.
// The bound above is unchanged: a stdout with a transcript in it is still
// refused outright.
//
// The result is cloned: strings.Join returns its single element unchanged, and
// that element is a slice of the caller's stderr buffer, which would otherwise
// be pinned for the lifetime of the run.
func stderrFailureReason(stderr string) string {
	return boundedReasonTail(stderr)
}

// vendorResultEvent is the terminal envelope an agentic CLI writes as the last
// line of its streaming-JSON transcript. Only the error-gated fields are
// modelled: `result` carries the MODEL's answer on a successful run and the
// VENDOR's reason on a failed one, so `is_error` is what makes reading it safe.
type vendorResultEvent struct {
	Type    string          `json:"type"`
	IsError bool            `json:"is_error"`
	Result  string          `json:"result"`
	Error   json.RawMessage `json:"error"`
	// Errors is Claude Code's top-level `errors` array. It is read only for
	// the `auto_mode_unchecked` harness marker (#3941); entries are strings
	// or objects carrying `type`/`message`.
	Errors json.RawMessage `json:"errors"`
}

// autoModeUncheckedEntry returns the first `errors` entry naming Claude Code's
// `auto_mode_unchecked` permission-check outage, or "" (#3941). Only `errors`
// is read, never `result`: the agent may write the token in its own prose.
func (ev vendorResultEvent) autoModeUncheckedEntry() string {
	if len(ev.Errors) == 0 {
		return ""
	}
	var entries []json.RawMessage
	if json.Unmarshal(ev.Errors, &entries) != nil {
		return ""
	}
	for _, raw := range entries {
		var text string
		if json.Unmarshal(raw, &text) != nil {
			var obj struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			}
			if json.Unmarshal(raw, &obj) != nil {
				continue
			}
			text = strings.TrimSpace(obj.Type) + " " + strings.TrimSpace(obj.Message)
		}
		text = strings.TrimSpace(text)
		if strings.Contains(strings.ToLower(text), "auto_mode_unchecked") {
			return text
		}
	}
	return ""
}

// errorText renders the envelope's `error` field. Most CLIs write a string;
// Anthropic's API errors arrive as an object, `{"type":"billing_error",
// "message":"..."}` (#3761), whose type and message are the reason. The bool
// reports the object shape, whose text supplements `result` rather than losing
// to it: a `result` of "API Error: 400" names no cause.
func (ev vendorResultEvent) errorText() (string, bool) {
	if len(ev.Error) == 0 {
		return "", false
	}
	var s string
	if json.Unmarshal(ev.Error, &s) == nil {
		return strings.TrimSpace(s), false
	}
	var obj struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if json.Unmarshal(ev.Error, &obj) != nil {
		return "", false
	}
	return strings.TrimSpace(strings.TrimSpace(obj.Type) + " " + strings.TrimSpace(obj.Message)), true
}

// vendorStdoutFailureReason is the LAST RESORT for a CLI stage that exited
// non-zero having written nothing at all to its stderr (#1556).
//
// The rule above — stdout is never a classification source — is about the
// agentic TRANSCRIPT: assistant turns and tool_result payloads are model- and
// tool-authored prose that must never reach a substring classifier. Two shapes
// are not that prose, and both are refused today for no reason anyone argued:
//
//  1. The transcript's own terminal envelope, when it declares an error:
//
//     {"type":"result","is_error":true,"api_error_status":429,
//     "result":"You've reached your Fable limit. Switch to another model, …"}
//
//     `result` holds model output on a successful run, so it is read ONLY when
//     the vendor set is_error — the same field, gated by the vendor's own
//     verdict on whether it holds an answer or a reason.
//
//  2. A stdout carrying no transcript at all, which is what a CLI that refuses
//     to start work leaves behind: one plain line, then a non-zero exit.
//
// Discarding both is what made an Anthropic model cap classify as
// subagent_crash — a LIFETIME failure kind — so #1545's fable→opus→sonnet→haiku
// descent was never consulted, and a cap that clears on its own instead
// consumed the issue's lifetime budget and booked a cascade strike.
//
// Everything else is still refused, structurally rather than by trusting the
// caller: a line opening a JSON object or array means a transcript was being
// written, so the plain-text branch cannot see one.
func vendorStdoutFailureReason(stdout string) string {
	lines := strings.Split(stdout, "\n")

	// Last envelope wins: it is the one that ended the run.
	sawTranscript := false
	for i := len(lines) - 1; i >= 0; i-- {
		t := strings.TrimSpace(lines[i])
		if t == "" {
			continue
		}
		if t[0] != '{' && t[0] != '[' {
			continue
		}
		sawTranscript = true
		var ev vendorResultEvent
		if json.Unmarshal([]byte(t), &ev) != nil || ev.Type != "result" || !ev.IsError {
			continue
		}
		errText, structured := ev.errorText()
		// A quota, model-cap or billing reason in `result`/`error` outranks
		// the harness stamp: the permission check is itself a model call, so
		// it fails alongside them, and their recovery paths must still engage.
		claimed := false
		switch ClassifyTerminalKind(strings.TrimSpace(ev.Result + " " + errText)) {
		case TerminalKindProviderBilling, TerminalKindRateLimitQuotaExhausted, TerminalKindModelUnavailable:
			claimed = true
		}
		if entry := ev.autoModeUncheckedEntry(); entry != "" && !claimed {
			// #3941: the harness refused tool calls; the agent's `result` is
			// its own closing prose, not the reason. A structured `error`
			// rides along so a billing rejection still wins in the table.
			reason := "[harness-permission-check-unavailable] " + entry
			if errText != "" {
				reason += " " + errText
			}
			return boundedReasonTail(reason)
		}
		result := strings.TrimSpace(ev.Result)
		if structured && errText != "" && result != "" {
			return boundedReasonTail(result + " " + errText)
		}
		if result != "" {
			return boundedReasonTail(result)
		}
		if errText != "" {
			return boundedReasonTail(errText)
		}
	}
	if sawTranscript {
		// A transcript with no error envelope tells us nothing we are allowed
		// to classify. "We do not know why it died" stays the honest answer.
		return ""
	}
	return boundedReasonTail(stdout)
}

// boundedReasonTail is the shared bound both reason sources apply: the last
// stderrReasonMaxLines non-empty lines, hard-capped at stderrReasonMaxBytes.
// Returns "" when the text carried nothing.
func boundedReasonTail(stderr string) string {
	if len(stderr) > stderrReasonMaxBytes {
		stderr = stderr[len(stderr)-stderrReasonMaxBytes:]
		// Drop the partial first line the byte cut left behind, unless that
		// would empty the reason (one line longer than the whole cap).
		if i := strings.IndexByte(stderr, '\n'); i >= 0 && i+1 < len(stderr) {
			stderr = stderr[i+1:]
		}
	}
	lines := strings.Split(stderr, "\n")
	picked := make([]string, 0, stderrReasonMaxLines)
	for i := len(lines) - 1; i >= 0 && len(picked) < stderrReasonMaxLines; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" {
			picked = append(picked, t)
		}
	}
	if len(picked) == 0 {
		return ""
	}
	slices.Reverse(picked)
	return strings.Clone(strings.Join(picked, "\n"))
}

// cliFailureText derives the two failure-evidence fields from a CLI stage's
// captured output (#533).
//
// The two fields have DIFFERENT contracts and therefore different sources:
//
//	ErrorText       — curated reason, read by ClassifyTerminalKind. Stderr
//	                  first, bounded by stderrFailureReason; when stderr is
//	                  silent, a stdout carrying no transcript, bounded the same
//	                  way (vendorStdoutFailureReason, #1556). Empty when neither
//	                  produced vendor-authored text.
//	LastOutputLines — raw forensic evidence, never classified. The combined
//	                  stdout+stderr tail, bounded by the same caps
//	                  RecordStageOutputTail applies (state.TruncateOutputTail).
//
// Each source is bounded before the join so combining never materializes a copy
// of a multi-megabyte buffer, and the join is bounded again.
func cliFailureText(stdout, stderr string) (errorText, lastOutputLines string) {
	combined := state.TruncateOutputTail(stdout)
	if errTail := state.TruncateOutputTail(stderr); errTail != "" {
		if combined != "" && !strings.HasSuffix(combined, "\n") {
			combined += "\n"
		}
		combined += errTail
	}
	reason := stderrFailureReason(stderr)
	if reason == "" {
		// Stderr said nothing. Rather than book "we do not know why it died"
		// over a diagnostic the process did print, fall back to a stdout that
		// carries no transcript (#1556).
		reason = vendorStdoutFailureReason(stdout)
	}
	reason = withAPIErrorEvidence(reason, stderr, stdout)
	return reason, state.TruncateOutputTail(combined)
}

// apiErrorLinePrefix opens the line the Claude CLI prints when it gives up on
// the model API, e.g. `API Error: Can't reach the API server — check your
// internet or DNS (ENOTFOUND)`.
const apiErrorLinePrefix = "API Error:"

// withAPIErrorEvidence adds the two pieces of transport evidence the bounded
// reason tail can miss (#3238). A network outage mid-stage was booked
// unclassified because the CLI's final `API Error:` line fell outside the
// last-three-lines window (later stderr noise pushed it out), or was written
// to stdout beside a transcript, which vendorStdoutFailureReason refuses.
//
//  1. The last `API Error:` line from stderr, or from a stdout line that is
//     not transcript JSON, is appended when the reason lacks it. Only lines
//     that START with the prefix are taken, so transcript prose and tool
//     output never reach the classifier (#533, #1556).
//  2. When the reason still classifies to nothing and the transcript ends on
//     api_retry events with a null error_status and no is_error envelope, an
//     `[api_connection_lost]` marker is appended. It runs only on an
//     otherwise-unclassified reason, so any kind the text does carry wins.
func withAPIErrorEvidence(reason, stderr, stdout string) string {
	if line := lastAPIErrorLine(stderr, stdout); line != "" && !strings.Contains(reason, line) {
		reason = appendReasonLine(reason, line)
	}
	if terminalkind.Classify(reason) != "" {
		return reason
	}
	if marker := apiRetryExhaustionMarker(stdout); marker != "" {
		reason = appendReasonLine(reason, marker)
	}
	return reason
}

func appendReasonLine(reason, line string) string {
	if len(line) > stderrReasonMaxBytes {
		line = line[:stderrReasonMaxBytes]
	}
	if reason == "" {
		return strings.Clone(line)
	}
	return reason + "\n" + line
}

// lastAPIErrorLine returns the last line starting with `API Error:` in
// stderr, else in the non-JSON lines of stdout. "" when neither has one.
func lastAPIErrorLine(stderr, stdout string) string {
	if line := lastPrefixedLine(stderr, false); line != "" {
		return line
	}
	return lastPrefixedLine(stdout, true)
}

func lastPrefixedLine(text string, skipJSON bool) string {
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		t := strings.TrimSpace(lines[i])
		if t == "" || (skipJSON && (t[0] == '{' || t[0] == '[')) {
			continue
		}
		if strings.HasPrefix(t, apiErrorLinePrefix) {
			return strings.Clone(t)
		}
	}
	return ""
}

// transcriptEvent models the stream-json fields apiRetryExhaustionMarker reads.
type transcriptEvent struct {
	Type        string          `json:"type"`
	Subtype     string          `json:"subtype"`
	IsError     bool            `json:"is_error"`
	ErrorStatus json.RawMessage `json:"error_status"`
}

// apiRetryExhaustionMarker returns an `[api_connection_lost]` marker when the
// stdout transcript ends on api_retry system events whose error_status is
// null: the CLI retried the model API with no HTTP answer at all, which is
// transport loss. It walks back from the end over the trailing system events
// and stops at the first assistant or result event. An is_error result, or
// any api_retry carrying an HTTP status, yields "" — that run has a reason of
// its own.
func apiRetryExhaustionMarker(stdout string) string {
	lines := strings.Split(stdout, "\n")
	retries := 0
	for i := len(lines) - 1; i >= 0; i-- {
		t := strings.TrimSpace(lines[i])
		if t == "" || t[0] != '{' {
			continue
		}
		var ev transcriptEvent
		if json.Unmarshal([]byte(t), &ev) != nil {
			continue
		}
		if ev.Type != "system" {
			if ev.Type == "result" && ev.IsError {
				return ""
			}
			break
		}
		if ev.Subtype != "api_retry" {
			continue
		}
		if s := strings.TrimSpace(string(ev.ErrorStatus)); s != "" && s != "null" {
			return ""
		}
		retries++
	}
	if retries == 0 {
		return ""
	}
	return fmt.Sprintf("[api_connection_lost] API retries exhausted: %d api_retry event(s), error_status null", retries)
}

// stageFailureText is the single text every terminal-failure classification
// input derives from.
//
// err.Error() WINS whenever the executor returned an error, so IPC mode and
// CLI mode's non-exit failures behave exactly as before. Only when err is nil
// — the CLI-mode non-zero-exit shape, where execution.Manager reports the exit
// on the result and the reason on the result's stderr — does the runner's
// carried ErrorText supply the text. Returning "" for both leaves the caller
// on its pre-#533 behavior, which is what a runner with no evidence should do.
func stageFailureText(err error, result *StageRunResult) string {
	if err != nil {
		return err.Error()
	}
	if result != nil {
		return result.ErrorText
	}
	return ""
}

// terminalFailureReason renders the reason persisted on the runtime snapshot,
// which recordV2History re-classifies into the V3 record's
// terminal_failure_kind. Extracted so the classification consequences of the
// #533 carry are testable at the same seam the scheduler uses.
//
// `%v` of a nil error renders the literal "<nil>", which is what every
// CLI-mode failure recorded before #533 — so when there is no Go error but the
// runner carried the process's own reason, print that instead. The "exit N: "
// prefix stays either way: retro tooling and the terminal-kind corpus already
// match against it, and it is what keeps an unrecognized failure classifying as
// subagent_crash rather than falling out of the ladder entirely.
func terminalFailureReason(exitCode int, err error, failText string) string {
	if err == nil && failText != "" {
		return fmt.Sprintf("exit %d: %s", exitCode, failText)
	}
	return fmt.Sprintf("exit %d: %v", exitCode, err)
}

// RunStage implements StageRunner by delegating to execution.Manager.
// stageOptionsFromParams projects StageRunParams onto execution.StageOptions.
// Extracted from ExecutionManagerRunner.RunStage (#1749) so the CostBudget
// (and every other field) carry is assertable without spawning a process,
// mirroring the cliRunResultToStageResult extraction below for the same
// reason on the result side.
func stageOptionsFromParams(params StageRunParams) execution.StageOptions {
	return execution.StageOptions{
		Repo:            params.Repo,
		IssueNumber:     params.IssueNumber,
		Stage:           string(params.Stage),
		SkillPath:       params.SkillPath,
		ContextFile:     params.ContextFile,
		OutputFile:      params.OutputFile,
		Model:           params.Model,
		Effort:          params.Effort,
		MaxTokens:       params.MaxTokens,
		CostBudget:      params.CostBudget,
		StageBudgets:    params.StageBudgets,
		Timeout:         params.Timeout,
		Runtime:         params.Runtime,
		AllowedTools:    params.AllowedTools,
		Prompt:          params.Prompt,
		TargetRepo:      params.TargetRepo,
		PhaseEventFn:    params.PhaseEventFn,
		PhasePassedFn:   params.PhasePassedFn,
		Streamer:        params.Streamer,
		ResumeSessionID: params.ResumeSessionID,
		ProviderEnv:     params.ProviderEnv,
	}
}

func (r *ExecutionManagerRunner) RunStage(ctx context.Context, params StageRunParams) (*StageRunResult, error) {
	opts := stageOptionsFromParams(params)

	result, err := r.execMgr.RunStage(ctx, opts)
	if err != nil {
		out := &StageRunResult{}
		if result != nil {
			out.ExitCode = result.ExitCode
			// Carry the evidence even on the error return: err.Error() still
			// wins for classification, but LastOutputLines is what lands on
			// the V3 record's StageDetail for retros regardless of err.
			out.ErrorText, out.LastOutputLines = cliFailureText(result.Stdout, result.Stderr)
			// A failed stage's peak is the one that says it hit the window.
			out.PeakStepInputTokens = result.PeakStepInputTokens
		}
		return out, err
	}

	return cliRunResultToStageResult(result), nil
}

// cliRunResultToStageResult projects a completed execution.Manager RunResult
// (err == nil from RunStage) onto the cross-mode StageRunResult. Extracted
// from ExecutionManagerRunner.RunStage (#564) so the failure-text carry —
// including the graceful-stop exit-0 case below — is unit-testable at the
// exact seam the scheduler uses, without spawning a process.
//
// CLI mode's terminal shape (#533): execution.Manager turns a non-zero exit
// into result.ExitCode and returns a NIL error, with the reason on
// result.Stderr. Every classification input in runPipeline used to derive
// only from that nil err, so ClassifyTerminalKind was handed the literal
// string "exit 1: <nil>" and answered subagent_crash (#520) for EVERY
// CLI-mode failure of every adapter — which then routed to an upward model
// escalation instead of, for a rejected model, the #42 sticky downgrade.
//
// Gated on result.ExitCode != 0 OR result.Cancelled (#564): ExitCode != 0 was
// the only failure predicate CLI mode had at #533 time. result.Cancelled adds
// the one exit-0 failure mode CLI mode actually has — operator cancel
// (Manager.CancelWithGrace) SIGTERMs the stage and only THEN cancels its
// context, so a CLI that traps SIGTERM and exits 0 is otherwise
// indistinguishable from a healthy finish, and its stderr (its own
// explanation for dying) would be silently dropped. Cancelled is set by
// execution.Manager alone — see adapters.RunResult.Cancelled — so this stays
// the ONLY place that reads it; nothing here re-derives "was this a stop"
// from ctx.Err() or the exit code.
//
// Neither arm becomes a plain "stderr is non-empty" check: that would
// re-publish a HEALTHY stage's stderr — deprecation notices, progress
// chatter — as a failure reason, which is exactly the regression #533's own
// review flagged and the reason the gate exists at all.
func cliRunResultToStageResult(result *adapters.RunResult) *StageRunResult {
	errorText, lastOutputLines := "", ""
	if result.ExitCode != 0 || result.Cancelled {
		errorText, lastOutputLines = cliFailureText(result.Stdout, result.Stderr)
	}

	return &StageRunResult{
		ExitCode: result.ExitCode,
		// Carried, not re-derived — see StageRunResult.Cancelled (#564/#1487).
		Cancelled:       result.Cancelled,
		RecoverableExit: result.RecoverableExit,
		InputTokens:     result.InputTokens,
		OutputTokens:    result.OutputTokens,
		// The cache pools the adapter stream measured (#1651): dropping them
		// here recorded every Go-direct stage's cache reads as 0.
		CacheReadTokens:     result.CacheReadTokens,
		CacheCreationTokens: result.CacheCreationTokens,
		PeakStepInputTokens: result.PeakStepInputTokens,
		// #91 served-model attribution, tracked by the execution manager's
		// stream reader, and a multi-provider adapter's ADR-022 § 2 identity.
		ServedModel:             result.ServedModel,
		PluginVersion:           result.PluginVersion,
		ModelProvider:           result.ModelProvider,
		UpstreamModel:           result.UpstreamModel,
		Endpoint:                result.Endpoint,
		RefusalFallbackFrom:     result.RefusalFallbackFrom,
		RefusalFallbackTo:       result.RefusalFallbackTo,
		RefusalFallbackCategory: result.RefusalFallbackCategory,
		ErrorText:               errorText,
		LastOutputLines:         lastOutputLines,
	}
}

// issueGetter abstracts issue operations used by the scheduler for testability.
type issueGetter interface {
	// GetIssueWithRelations reads one issue with only the relationship
	// connections in rels read whole. It is the scheduler's only single-issue
	// read, so every caller names the lists it uses and a list it would
	// discard can neither cost it requests nor fail it.
	GetIssueWithRelations(ctx context.Context, owner, repo string, number int, rels gh.IssueRelations) (*types.Issue, error)
	// GetIssuesByNumbersWithoutRelations reads issues without their
	// subIssues, blockedBy and blocking connections: the read for callers
	// that need only an issue's state or body. It is the scheduler's only
	// batch read, so no batch read here can fail on a relationship list.
	GetIssuesByNumbersWithoutRelations(ctx context.Context, owner, repo string, numbers []int) (map[int]*types.Issue, error)
	// GetDependencyStates reads what each number is, an issue, a pull request
	// or nothing, and where it stands, as forge.DepState values.
	GetDependencyStates(ctx context.Context, owner, repo string, numbers []int) (map[int]string, error)
	GetEpicProgress(ctx context.Context, epicNodeID string) (*types.EpicProgress, error)
	GetEpicProgressByNumber(ctx context.Context, owner, repo string, number int) (*types.EpicProgress, error)
	CloseIssue(ctx context.Context, issueID string) error
	RemoveBlockedBy(ctx context.Context, blocked, blocker forge.IssueRef) error
}

// Scheduler reads the project board and dispatches pipeline executions.
type Scheduler struct {
	// providerKeyState is the provider-key gate (#3852): built on first use,
	// it decides per stage whether a keychain-stored provider key is passed.
	providerKeyState

	// partialDeliveryRead replaces readPartialDelivery's forge read in tests
	// (#3160). nil in production.
	partialDeliveryRead func(ctx context.Context, repo string, issue int) (hooks.PartialDeliveryStatus, error)
	// noDiffCommenter replaces the issue commenter the partial re-run stop
	// and the re-admit vet post through, in tests (#3160). nil in production.
	noDiffCommenter NoDiffCommenter
	// partialRemainderVerify and issueCommentPost replace the re-admit vet's
	// tree verifier and comment post in tests (#3160). nil in production.
	partialRemainderVerify func(workdir string, issue int, criteria []string) []pmstages.ACVerdict
	issueCommentPost       func(ctx context.Context, repo string, issue int, body string) error
	// acReconcileBody and acEmptyNotify replace the issue-body read and the
	// no-criteria note behind the pre-planning ac-reconcile regeneration
	// (#3228), in tests. nil in production.
	acReconcileBody func(ctx context.Context, item types.BoardItem) (string, error)
	acEmptyNotify   func(ctx context.Context, item types.BoardItem) error
	// issueBodyEditedAt replaces the issue body's last-edit read behind the
	// partial-delivery scope reconcile (#3235), in tests. nil in production.
	issueBodyEditedAt func(ctx context.Context, item types.BoardItem) (*time.Time, error)
	// partialPRRead replaces the partial PR's read — creation time, body and
	// merge commit — behind the same reconcile (#3235) and the remainder
	// judge's merge SHA (#3423), in tests. nil in production.
	partialPRRead func(ctx context.Context, repo string, pr int) (partialPR, error)
	// partialRemainderClose replaces the forge writes that close an issue
	// whose partial-delivery remainder is met on the merged diff (#3423).
	partialRemainderClose func(ctx context.Context, item types.BoardItem, pr int, v RemainderVerdict) (PartialCloseResult, error)
	// partialCheckoutAtBase replaces checkoutAtBase, the re-admit vet's
	// check that its checkout is clean and on origin's base, in tests. nil in
	// production.
	partialCheckoutAtBase func(root string) error

	// endpointSlots is the per-endpoint slot ledger of endpoint-aware
	// OpenCode dispatch (#1679), guarded by mu (endpoint_select.go).
	endpointSlots *endpointLedger

	client *gh.Client
	// landedQueueMerges holds, by repoIssueKey(repo, PR number), the
	// merge-group commit of a queue merge the deterministic pr-merge stage
	// booked while the PR still read OPEN (#3253). verifyPRMerged re-checks it
	// on every call and marks it verified; the post-merge hook's PR verifier
	// then reads that PR as MERGED.
	landedQueueMerges sync.Map // string -> landedQueueMerge
	// closingMergeReader overrides the forge read ResolveRerunTarget makes
	// (#3081); nil reads through s.client. Tests set it.
	closingMergeReader ClosingMergeReader
	boardSvc           *gh.BoardService
	issueSvc           issueGetter
	epicSvc            *gh.EpicService
	execMgr            *execution.Manager
	stateSvc           *state.BoardStateService
	owner              string
	projectNumber      int
	// boardCache is the autonomous scheduler's board snapshot cache (the
	// daemon's shared one, or the private one NewAutonomousScheduler sets),
	// set by AutonomousScheduler.SetBoardCache, so the post-merge board sync
	// in checkEpicCompletion invalidates it. Nil for a Scheduler used alone.
	boardCache    *boardcache.Cache
	workspaceRoot string
	// ephemeralQueue is SchedulerConfig.EphemeralQueue (#3605): the queue is
	// never loaded from, written to or crash-recovered from the queue file.
	ephemeralQueue bool

	// attention is the shared Action Center DecisionRequest store (ADR 015),
	// injected by NewAutonomousScheduler via SetAttention so the run-scoped
	// producers (budget ceiling, branch-protection block, definitive auth
	// failure) raise through the same single writer as the fleet-scoped ones.
	// nil in CLI/auto mode (no daemon) — raiseAttention is nil-safe.
	attention *attention.Store

	// clientResolver, when set, resolves a GitHub client scoped to a specific
	// (owner, repo) using that repo's configured token/identity. The default
	// issueSvc is built from a single startup client tied to the primary repo's
	// config, which is wrong for cross-repo work: a sub/epic in another repo may
	// require a different configured github_user (and thus a different token).
	// EnqueueEpic resolves a per-repo issueGetter through this when available so
	// private cross-repo epics use the correct configured identity (#3700).
	// nil → fall back to the default issueSvc.
	clientResolver func(ctx context.Context, owner, repo string) (*gh.Client, error)

	// runEndFilerFactory builds the filer that files a run's discovered work
	// when the run ends without success (#3685). Tests replace it.
	runEndFilerFactory func(workspace, repo string, issue int) followup.FilerFactory
	// applyNeedsDecompositionFn replaces the forge behind labelIfNeedsDecomposition
	// in tests (#3684); nil means ApplyNeedsDecompositionForge over repoClient.
	applyNeedsDecompositionFn func(ctx context.Context, repo string, issue int, detail string) error

	// issueStateRead, when set, replaces the stage-boundary issue-state read
	// (#3151). nil in production: readIssueState resolves the per-repo client.
	issueStateRead issueStateReader

	// repoPathResolver, when set, maps an "owner/repo" slug to that repo's
	// filesystem root. A run's on-disk state — trace, runtime-{issue}-{runId}.json,
	// stage-context, exit-records, worktrees — must all root at the run's
	// TARGET repo in a multi-repo workspace, not the scheduler's single launch
	// root, or the state is split across two repos (#229; mirrors the IPC
	// server's pipelineStateDir fix for #215/#218). The IPC server wires this
	// from its ClientResolver.RepoPath; CLI/auto mode wires an equivalent built
	// from the workspace repo registry (#882). Nil, or a "" answer for a repo
	// that is not the launch repo, makes resolveRunRoot REFUSE the run rather
	// than root it at the launch repo.
	repoPathResolver func(repo string) string

	// affinity caches per-repo file sets for one scan, and affinityDeps are the
	// pre-dispatch repo-affinity gate's test seams (#139). Zero in production.
	affinity     affinityCycle
	affinityDeps affinityDeps

	// repoRootsResolver, when set, enumerates every registered repo filesystem
	// root the scheduler can dispatch to. Crash recovery reads the
	// current-run.json sidecar, but since #229 the sidecar is written at the
	// run's TARGET repo root (via runRoot) — so a cross-repo run that crashes
	// leaves its sidecar outside the launch root. Scanning only the launch root
	// would miss it, leaving the run orphaned with no synthesized terminal
	// record. Mirrors the IPC server's pipelineStateScanRoots fix (#218); the
	// IPC server wires this from ClientResolver.RegisteredPaths, and CLI/auto
	// mode wires an equivalent from the workspace repo registry (#882). Nil
	// leaves only the launch root scanned (#239).
	repoRootsResolver func() []string

	// launchRepo is the "owner/repo" slug of the repo the scheduler was
	// launched in, resolved from SchedulerConfig.RuntimeConfig at construction.
	// It is the ONLY repo whose runs may legitimately root at the launch root
	// when no repoPathResolver is wired — see resolveRunRoot, which refuses a
	// run for any other repo rather than writing that run's worktree, branch
	// and pipeline state into a real-but-wrong repository (#882). "" when the
	// launch root carries no config that names a repo.
	launchRepo     string
	launchRepoOnce sync.Once

	// composeLister and composeTeardown are seams over the docker compose CLI so
	// reconcileOrphanedComposeProjects' DECISION is testable without a docker
	// daemon. The decision is the whole risk: teardown runs `down -v
	// --remove-orphans`, so a test asserting only "no error" would pass against
	// the #296 bug, which returned success while destroying a live run's
	// volumes. nil → the real dockercompose package.
	composeLister   func(ctx context.Context) ([]dockercompose.Project, error)
	composeTeardown func(ctx context.Context, name string, opts dockercompose.TeardownOptions) (dockercompose.TeardownResult, error)

	// epicBranchEnsurer is a seam over the epic base-branch auto-create so the
	// #878 evidence routing is testable without a real remote and a real
	// credential fault. What is under test is not the push — it is that a
	// failure the SCHEDULER observed on the stage's behalf reaches the run's
	// evidence, and therefore reaches the escalation gate and the recorded
	// terminal kind. Returns the failure text, or "" when the branch was
	// ensured. nil -> the real ensureEpicBranchForItem.
	epicBranchEnsurer func(ctx context.Context, workspaceRoot string, item types.BoardItem) string

	// epicMergeChecker reports whether item.Repo's default branch can take an
	// epic MERGE (#3358). nil -> gh.SettingsService.CheckEpicMerge on s.client.
	// Successful probes are cached per repository in epicMergeCache.
	epicMergeChecker func(ctx context.Context, repo string) (gh.EpicMergeCheck, error)
	epicMergeMu      sync.Mutex
	epicMergeCache   map[string]gh.EpicMergeCheck

	// StageRunner abstracts skill execution (auto mode vs IPC mode)
	stageRunner StageRunner

	// LicenseChecker validates license before pipeline stages (nil = community tier)
	licenseChecker LicenseChecker

	// identityChecker asserts the resolved per-repo GitHub identity has push
	// (and admin/bypass when needed) before dispatch (#4068). nil disables the
	// gate — single-identity repos and CLI mode are unaffected.
	identityChecker IdentityChecker

	// SkillService resolves optimized skill content from the platform (nil = use local files)
	skillService *platform.SkillService

	// Orchestration engines
	retryEngine  *RetryEngine
	budgetEngine *BudgetEnforcer
	ralphEngine  *RalphLoopController

	// stageGates is the post-condition verification registry (Issue #3266).
	// Defaults to gates.Default(); injectable for tests. Stages without an
	// entry skip Verify entirely.
	stageGates map[state.PipelineStage]gates.StageGate

	// Concurrency limits
	maxPerRepo               int
	repoConcurrencyOverrides map[string]int
	repoRunning              map[string]int
	mu                       sync.Mutex
	scalingConfig            *ScalingConfig // Dynamic agent scaling (nil = use defaults)

	// dispatchThrottle is the platform's workspace throttle RunAuto and an
	// epic's waves hold new dispatch to (#2352); nil caps nothing. Guarded
	// by mu.
	dispatchThrottle *DispatchThrottle
	// onThrottleWait, when set, is called as waitForThrottleRoom starts to
	// wait; tests use it to know the wait began.
	onThrottleWait func()

	// Budget-aware retry tracking (Issue #2338 — max 1 budget retry per stage per run)
	budgetRetries map[string]int

	// Merge serialization
	mergeLocks map[string]*sync.Mutex

	// prMergeRunner is the deterministic-first hook for the pr-merge stage
	// (Issue #3264). When non-nil, the scheduler invokes it before the LLM
	// skill path; on `merged` the skill is skipped, on `punt` the skill runs
	// as it does today. nil disables the hook (every pr-merge runs LLM).
	// Tests inject deterministic fakes via WithPRMergeRunner.
	prMergeRunner pmstages.PRMergeRunner
	// prAutoFixMaxAttempts bounds the pr-merge fix hand-back loop
	// (pr.auto_fix_max_attempts, #2504). 0 → config.DefaultAutoFixMaxAttempts.
	prAutoFixMaxAttempts int

	// prCreateRunner is the deterministic-first hook for the pr-create stage
	// (Issue #3265). Mirrors prMergeRunner: on `created` the skill is skipped,
	// on `punt` the skill runs as today. nil disables the hook. Tests inject
	// deterministic fakes via WithPRCreateRunner.
	prCreateRunner pmstages.PRCreateRunner

	// issuePickupRunner is the deterministic-first hook for issue-pickup
	// (#1904). On success the skill is skipped; on punt the LLM path runs and
	// the atomic-LLM-overrun anomaly can flag it. nil disables the hook.
	issuePickupRunner IssuePickupRunner

	// recoveryRegistry is the FailureRecovery registry consulted on stage
	// failure (Issue #3268). When non-nil, the scheduler invokes
	// TryRecover after stall-rewind doesn't apply and before model
	// escalation; on Recovered=true the stage advances. nil disables the
	// framework (every stage failure follows the legacy retry/escalation
	// path). Tests inject deterministic fakes via WithRecoveryRegistry.
	recoveryRegistry *recovery.Registry

	// recordOutcomes gates the pipeline learning system's corpus write. The
	// Recorder itself is built per run against the run's TARGET repo root, not
	// held here: pinning one Recorder at construction rooted it at the daemon's
	// LAUNCH root, so in a multi-repo workspace a run's outcome landed in a
	// different repo than the run record it was derived from (#215/#232 say
	// both belong in the target repo) — and the extension path, which does root
	// per run, would write to a second file for the same run (#304).
	recordOutcomes bool

	// telemetrySvc pushes completed run records to the platform (optional).
	telemetrySvc telemetryService
	// telemetryEnabled is the resolved config gate for platform telemetry.
	telemetryEnabled bool

	// Queue — authoritative, file-backed
	queue []QueueItem
	// dispatchEnded latches when the window this daemon serves hands its
	// queue back (QueueDropProcessing, #2396): from then on DequeueIndependent
	// takes nothing, including a dequeue already reading blockers when the
	// drop lands. The daemon is the window's own stdio child and ends with it,
	// so nothing it marked processing afterwards would ever be released.
	dispatchEnded atomic.Bool
	// dequeuedBy maps each item a DequeueIndependentFor call marked
	// processing (repoIssueKey) to the dispatch token its caller passed
	// (#2396), so QueueDropProcessing can hand back the items of a dequeue
	// whose answer the window never read. In memory only: a token names one
	// call of this process. Guarded by mu.
	dequeuedBy map[string]string
	// noOpBlockers holds the issues (repoIssueKey) whose run ended a
	// partial-delivery no-op (#3487). Such an issue stays open with no queue
	// item, so the dequeue guard would not otherwise see it blocking. It holds
	// a successor only while that blocker reads OPEN, so closing the issue
	// releases it. In memory only: after a restart pickup's dependency check
	// defers the successor instead. Guarded by mu.
	noOpBlockers map[string]bool

	// OnFailureStatus: "ready" (default), "backlog", or "unchanged"
	onFailureStatus string

	// excludeLabels lists human-only labels (autonomous.exclude_labels,
	// default ["owner-action"]) that EnqueueEpic refuses to enqueue as
	// sub-issues, and that queueAddCmd checks before a direct `queue add`.
	// Issue #317.
	excludeLabels []string

	// trustGate decides whether an issue may be worked (internal/trust,
	// #2130). Built from the startup client and the per-repo resolver, with
	// autonomous.trusted_bots from RuntimeConfig.
	trustGate *trust.Gate

	// adapterExplicit mirrors SchedulerConfig.AdapterExplicit (#54).
	adapterExplicit string
	// runDefaultAdapter is the adapter the run started with — stages without
	// a stage_adapters entry revert to it after a per-stage switch (#54).
	runDefaultAdapter adapters.SkillRunner

	// capAdapterUsable probes whether a fallback-chain candidate is installed
	// and authenticated. Defaults to AdapterUsableForCapHop; overridden in tests
	// so the decision never shells a vendor CLI.
	capAdapterUsable func(adapter string) (bool, string)

	// capCandidateModel resolves a fallback-chain candidate's configured
	// model, for opencode's cap-hop skip check (#1643). Defaults to reading
	// the machine-tier opencode: block; overridden in tests so the decision
	// never reads disk.
	capCandidateModel func(adapter string) string

	// Callbacks
	onStageStart    func(repo string, issue int, stage string, title string)
	onStageComplete func(repo string, issue int, stage string, err error, cost StageCost, model string)
	// evaluatePostMergeFn performs the post-merge evaluation. A field, not a
	// direct call, for the same reason buildGraphFn is one: checkEpicCompletion
	// otherwise constructs its own GitHub services from a live client, so the
	// only branch that matters here — result.AutoClosed == true — is
	// unreachable in a test. Without this seam, deleting the epic.go call site
	// breaks no test, which is the unpinned-wiring shape #991 exists to fix.
	// Defaulted in NewScheduler.
	evaluatePostMergeFn func(ctx context.Context, issueSvc hooks.IssueFetcher, issueCloser hooks.IssueCloser,
		epicSvc hooks.EpicAutoCloser, prVerifier hooks.PRVerifier, boardSvc hooks.BoardSyncer,
		input hooks.PostMergeInput) hooks.PostMergeResult
	// mainCheckReaderFn builds the reader EvaluatePostMerge uses to observe the
	// base branch after a merge (#1249). A seam for the same reason as
	// evaluatePostMergeFn, plus one more: *github.CIService speaks REST to
	// api.github.com whatever GraphQL URL the client was built with, so a
	// hand-built test Scheduler must get no reader rather than a live one.
	// Defaulted in NewScheduler.
	mainCheckReaderFn func(client *gh.Client) hooks.MainCheckReader

	// epicCheckpoint latches the autonomous scheduler's between-epic safety
	// pause when an epic auto-closes.
	//
	// Mirrors the SetAttention shape: one writer, nil-safe on both ends (#991).
	// nil in CLI mode.
	// It receives the epic's own repository with its number (#2377).
	epicCheckpoint     func(epicRepo string, epicNumber int)
	onPipelineComplete func(repo string, issue int, runtime *state.RuntimeState, success bool)
	// admissionStopped reports whether the autonomous scheduler's admission
	// was stopped (#1848). Set by the autonomous scheduler; nil when none
	// drives this scheduler. Read only by the pr-merge fix hand-back, which
	// must end an interrupted run as an operator stop, not a failure.
	admissionStopped func() bool
	onQueueChanged   func(QueueState)
	onStateChanged   func(repo string, issue int, runtime *state.RuntimeState)
	onModelFallback  func(repo string, issue int, stage, fromModel, toModel, reason string)
	onPhaseDetected  func(repo string, issue int, stage, name string, index, total int)
	onStageOutput    func(repo string, issue int, stage, stream, line string)
	// onPhaseSettled is onPhaseDetected's terminal arm (#1247). A skill-driven
	// stage only ever needed the start half here, because the extension owned
	// the completion side; a deterministic stage has no extension in the loop,
	// so without this the live view would watch phases open and never close.
	onPhaseSettled    func(repo string, issue int, stage, name string, index, total int, status string)
	onScalingDecision func(epicNumber int, decision ScalingDecision)

	// activeStages tracks the cancel function for each currently-running
	// per-issue stage context (Issue #3296). When the TS-side stall watchdog
	// observes ≥ N consecutive *connectivity* failures (DNS/ECONNREFUSED) and
	// fires pipeline.cancelActiveForNetworkOutage, the scheduler walks this
	// map and cancels each ctx with cause ErrNetworkUnavailable so the LLM
	// subprocess exits immediately instead of burning tokens until Anthropic's
	// stream-idle-timeout fires (the failure mode behind #3216 / $20.87 lost).
	//
	// Keyed by RUN ID, not issue number (#2415): an issue number names an
	// issue only within one repository, so under the number key a concurrent
	// run of the same number in another repository overwrote this run's
	// cancel function, and either run's stage end deleted the other's.
	activeStages   map[string]activeStage
	activeStagesMu sync.Mutex

	// activeRuntimes tracks the live RuntimeState for each currently-running
	// pipeline, keyed by RUN ID (ADR-017 follow-up R-5, #379). Used by IPC
	// mode (IpcStageRunner) so the IPC server can update PhaseHistory on the
	// scheduler's runtime when TypeScript reports phase markers via
	// pipeline.notifyPhaseTransition. Without this, IPC-mode runs have an
	// empty PhaseHistory in every pipeline.stateChanged snapshot, which means
	// the tree view loses phase counts ("17/17 phases") on already-completed
	// stages whenever the extension reloads mid-pipeline.
	//
	// It was keyed by issue number until #379, with an identity guard at each
	// write site checking rt.RunID against the caller's. ADR-017 identifies a
	// compensating check of exactly that shape as the signature of a wrong
	// key: the guard existed because the key could not distinguish two runs of
	// one issue. Keying on the identity removes the guard rather than
	// duplicating it, and makes LookupRunByID a map hit instead of a scan.
	activeRuntimes   map[string]*state.RuntimeState
	activeRuntimesMu sync.Mutex

	// runningSiblingsFn, when non-nil, returns the set of `owner/repo#number`
	// keys for in-flight pipelines other than (repo, issueNumber). Used by
	// the stage-exit diagnostic writer (#3605) so each daily record carries
	// the cross-pipeline forensic context (which sibling pipelines were
	// live at the moment this stage exited). nil disables sibling capture —
	// the record still writes, with an empty siblings list.
	runningSiblingsFn func(repo string, issueNumber int) []string

	// rateLimitRemainingFn, when non-nil, returns the GitHub GraphQL bucket
	// reading at call time. Used by the stage-exit diagnostic writer (#3605)
	// to correlate near-empty buckets with the stage failures they likely
	// caused. Return -1 when unavailable. nil disables the field — the
	// record still writes, with RateLimitRemainingAtExit omitted.
	rateLimitRemainingFn func() int
}

// ErrNetworkUnavailable is the cancel cause used when extended GitHub
// connectivity loss aborts an active LLM stage. Failure handling treats this
// kind specially: the failure is environmental, not model-related, so the
// pipeline skips auto-retro and calibration update, preserves the worktree,
// and resets board status to "Ready" for re-pickup once connectivity returns.
// See docs/FAILURE_TAXONOMY.md (terminal_failure_kind="network_unavailable").
var ErrNetworkUnavailable = errors.New("network unavailable: extended GitHub connectivity loss")

// ErrOperatorStop is the cancel cause used when an operator stops a running
// issue from the extension (#1848). It is the IPC-mode counterpart of
// execution.Manager's stopRequested: the extension's Stop kills the stage
// subprocess, which exits 143 with no text a classifier can tell from a crash,
// so the stop travels as this structural cause on the stage context instead.
// A stage whose context carries it reports StageRunResult.Cancelled, which
// books TerminalKindOperatorStop.
var ErrOperatorStop = errors.New("stopped by the operator")

// IsOperatorStop reports whether ctx was cancelled by an operator stop
// (ErrOperatorStop). Every consumer reads the cause through this predicate,
// never from error text.
func IsOperatorStop(ctx context.Context) bool {
	return ctx != nil && errors.Is(context.Cause(ctx), ErrOperatorStop)
}

// QueueEntry represents an issue queued for pipeline execution (legacy alias).
type QueueEntry struct {
	Repo        string `json:"repo"`
	IssueNumber int    `json:"issueNumber"`
	Priority    int    `json:"priority"`
	// RemoteRunID is the run_id from the platform command payload, when set
	// by a remote-triggered pipeline.run command (#3557).
	RemoteRunID string `json:"remoteRunId,omitempty"`
	// Visibility is who reads the run on the hosted service (#2400):
	// state.VisibilityPrivate when the member who started it chose private,
	// empty for team.
	Visibility string `json:"visibility,omitempty"`
	// OpenPRNumber is the issue's open PR the autonomous scan saw (#2541), so
	// the run resumes at pr-merge when the worktree holding pr-{N}.json is
	// gone. 0 (omitted) when there is none.
	OpenPRNumber int `json:"openPrNumber,omitempty"`
	// Status and DropReason mirror the item's (#3278), so `queue list` can
	// show an item the queue will not run, and why.
	Status     string `json:"status,omitempty"`
	DropReason string `json:"dropReason,omitempty"`
}

// QueueStatusDropped marks an item the queue took off its run list without
// running it (#3278). The item stays in the persisted queue, with DropReason,
// so `queue list` shows it; dispatch skips it; `queue add` re-queues it and
// `queue remove`/`queue clear` delete it.
const QueueStatusDropped = "dropped"

// QueueItem represents a queued issue with full metadata (authoritative).
type QueueItem struct {
	Repo        string `json:"repo"`
	IssueNumber int    `json:"issueNumber"`
	Title       string `json:"title"`
	Priority    int    `json:"priority"`
	// Status is one of pending|ready|processing|completed|failed|paused|dropped.
	// "paused" (Issue #3001) means the item was waiting behind a pipeline that
	// hit a terminal failure; PausedReason carries the cause. Items only resume
	// via explicit operator action — never auto-resume when failure_mode=halt.
	Status string   `json:"status"`
	Labels []string `json:"labels,omitempty"`
	// LabelsTruncated is true when Labels is a known-incomplete prefix of the
	// issue's labels (the board scan pages them, #998). DequeueIndependent
	// holds such an item instead of dispatching it: the human-only label
	// guard cannot be evaluated on a partial set.
	LabelsTruncated bool               `json:"labelsTruncated,omitempty"`
	BlockedBy       []QueueBlockingRef `json:"blockedBy,omitempty"`
	EpicOrder       *int               `json:"epicOrder,omitempty"`
	IsBatch         bool               `json:"isBatch,omitempty"`
	EpicNumber      *int               `json:"epicNumber,omitempty"`
	// EpicRepo is the repository ("owner/name") of the epic EpicNumber names.
	// A sub-issue of a cross-repository epic sits in another repository, where
	// EpicNumber names a different issue and epic/<N>-* is that issue's
	// branch, so a consumer bases the sub-issue on the epic branch only when
	// EpicRepo is its own repository (#2377).
	EpicRepo string `json:"epicRepo,omitempty"`
	// OpenPRNumber is the issue's open PR the autonomous scan saw (#2541), so
	// the run resumes at pr-merge when the worktree holding pr-{N}.json is
	// gone. 0 (omitted) when there is none.
	OpenPRNumber int       `json:"openPrNumber,omitempty"`
	AddedAt      time.Time `json:"addedAt"`
	Position     int       `json:"position"` // 1-indexed
	// PausedReason is set when Status == "paused" (Issue #3001). Discriminated
	// by Kind so future paused reasons (manual hold, license check) can be
	// added without re-shaping callers.
	PausedReason *QueuePausedReason `json:"pausedReason,omitempty"`
	// DropReason is set when Status == QueueStatusDropped (#3278): why the
	// queue did not run the item.
	DropReason string `json:"dropReason,omitempty"`
	// RemoteRunID is the run_id from the platform command payload for
	// remote-triggered runs. Preferred over the locally-generated runstate
	// UUID when set (#3557).
	RemoteRunID string `json:"remoteRunId,omitempty"`
	// RunID is a run identity the caller minted for the run this item starts
	// (#3605). When it passes runstate.IsIdentity it outranks RemoteRunID as
	// the run's id, and RemoteRunID is then recorded on the run only as the
	// remote run it serves. A non-empty value that is not an identity is
	// logged and ignored, never adopted (ADR-017 Decision 1).
	RunID string `json:"runId,omitempty"`
	// RemoteRunAttached is true when RemoteRunID was attached to an item
	// queued for the issue before its trigger arrived (#2344): the item is
	// the operator's own work and also serves the remote run, so cancelling
	// the run detaches the run id instead of removing the item.
	RemoteRunAttached bool `json:"remoteRunAttached,omitempty"`
	// RequestedAdapter and RequestedModel are a remote run request's pin
	// (#1656, ADR-022 § 2), already accepted by ValidateRemotePin. Every
	// stage of the run dispatches on them, and the run record keeps them next
	// to what served. Empty on every other item.
	RequestedAdapter string `json:"requestedAdapter,omitempty"`
	RequestedModel   string `json:"requestedModel,omitempty"`
	// Visibility is who reads the item's run on the hosted service (#2400):
	// state.VisibilityPrivate when the member who queued it chose private,
	// empty for team. The run the item starts carries it on every upload, and
	// the queue sync names it per item. Raised, never lowered: a private
	// request for an issue already waiting here makes that item private.
	Visibility string `json:"visibility,omitempty"`
	// RequestedPriority is the priority an item added in the cloud was given
	// (#2440): critical, high, medium or low. The queue sync reports it in
	// place of the issue's priority label, so the item keeps the priority it
	// was added with once this machine's row replaces the cloud row. Empty on
	// every other item.
	RequestedPriority string `json:"requestedPriority,omitempty"`
	// FundingHeld is true once a run of the item was held for a funding
	// decision (#4245). Its stage met the key gate, so the item waits while a
	// decision is open even where config predicts an adapter without the key
	// (a pinned adapter, or one the extension chose).
	FundingHeld bool `json:"fundingHeld,omitempty"`
}

// QueuePausedReason explains why a queue item is paused.
//
// Kind values:
//   - "upstream_failure" — pipeline run for an earlier item hit a terminal
//     failure; FailedRunID points to the failed RunRecord. (Issue #3001)
//   - "baseline_ci_red" — issue acceptance criteria require a CI baseline
//     that is currently red on `main`. The Workflow/Job/FailedRuns/
//     LookbackRuns fields carry the gate's evidence so a daily promote
//     sweep can re-evaluate without re-parsing the issue body. (Issue #3004)
//   - "blocked_dependency" — issue has an OPEN native `blockedBy` dependency
//     (blocker's PR not merged). The BlockingIssues field names the open
//     blockers so the deps-gate promote sweep (and the autonomous cascade)
//     can resume the item once they all close. A controlled hold, not a
//     failure. (Issue #231)
//   - "excluded_label" — the item carries a human-only label
//     (autonomous.exclude_labels, default ["owner-action"]) and was paused by
//     DequeueIndependent instead of being dispatched. Label carries the label
//     that matched (Summary repeats it as prose). The item is held, not
//     discarded, so an operator who queued it can see why it is not running.
//     (Issue #1146)
//   - "labels_truncated" — the item's label list is a known-incomplete
//     prefix (LabelsTruncated), so the human-only label guard could not be
//     evaluated and the item is held rather than dispatched: fail closed.
//     (Issue #998)
//
// FailedRunID is empty for kinds that are not associated with a specific
// failed RunRecord (e.g. baseline_ci_red, blocked_dependency).
type QueuePausedReason struct {
	Kind        string `json:"kind"`
	FailedRunID string `json:"failed_run_id,omitempty"`
	Summary     string `json:"summary,omitempty"`

	// Workflow / Job / FailedRuns / LookbackRuns are populated when
	// Kind == "baseline_ci_red". Empty/zero for other kinds.
	Workflow     string `json:"workflow,omitempty"`
	Job          string `json:"job,omitempty"`
	FailedRuns   int    `json:"failed_runs,omitempty"`
	LookbackRuns int    `json:"lookback_runs,omitempty"`

	// BlockingIssues names the open blockers when Kind == "blocked_dependency".
	// Empty for other kinds. (Issue #231)
	BlockingIssues []QueueBlockingRef `json:"blocking_issues,omitempty"`

	// Label is the human-only label that matched when Kind ==
	// "excluded_label". Empty for other kinds. Carried structurally rather
	// than only inside Summary so readers can render it without parsing
	// prose — the dashboard and the queue tree both name it. (Issue #1146)
	Label string `json:"label,omitempty"`
}

// QueueBlockingRef is a reference to a blocking issue within a queue item.
type QueueBlockingRef struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	State  string `json:"state"`
	// Repo is the blocker's repository ("owner/name"). Empty means the queue
	// item's own repository. An epic's blockers, and a sub-issue's, can live
	// in another repository than the sub-issue, where the same number names a
	// different issue (#2377).
	Repo string `json:"repo,omitempty"`
}

// queueBlockerKey keys the blocker b of a queue item in itemRepo by
// repository and number (repoIssueKey).
func queueBlockerKey(itemRepo string, b QueueBlockingRef) string {
	repo := b.Repo
	if repo == "" {
		repo = itemRepo
	}
	return repoIssueKey(repo, b.Number)
}

// QueueState is the persistent queue state.
type QueueState struct {
	SchemaVersion string      `json:"schema_version"`
	Status        string      `json:"status"` // idle|waiting|processing|paused
	Items         []QueueItem `json:"items"`
	UpdatedAt     time.Time   `json:"updated_at"`
}

// queueSchemaVersion is the persisted queue schema version.
//
// 2.0 → 2.1 (Issue #3001): added per-item "paused" status and structured
// PausedReason. Additive — readers default missing fields to undefined and
// treat unknown statuses as "pending".
//
// 2.1 → 2.2 (Issue #3004): added "baseline_ci_red" PausedReason kind and the
// Workflow/Job/FailedRuns/LookbackRuns fields on QueuePausedReason. Additive
// — readers that don't recognize the kind treat it the same as any other
// paused item (no auto-resume).
//
// 2.2 → 2.3 (Issue #231): added "blocked_dependency" PausedReason kind and the
// BlockingIssues field on QueuePausedReason. Additive — 2.2 readers ignore the
// unknown kind (it parses as a generic paused item) and the BlockingIssues
// field is omitempty, so older records remain valid without a migration.
//
// 2.3 → 2.4 (Issue #1146): added "excluded_label" PausedReason kind and the
// Label field on QueuePausedReason, emitted when DequeueIndependent holds an
// item carrying a human-only label instead of dispatching it. Additive — 2.3
// readers ignore the unknown kind (it parses as a generic paused item) and the
// Label field is omitempty, so older records remain valid without a migration.
const queueSchemaVersion = "2.4"

// SchedulerConfig holds configuration for the scheduler.
type SchedulerConfig struct {
	Owner         string
	OwnerType     gh.OwnerType
	ProjectNumber int
	// MaxPerRepo is the default per-repository concurrency cap (concurrency.
	// per_repo_max). 0 → 1 (serialize per repo).
	MaxPerRepo int
	// RepoConcurrencyOverrides overrides MaxPerRepo for specific repos
	// (concurrency.repository_overrides), keyed by short name or "owner/repo".
	RepoConcurrencyOverrides map[string]int
	WorkspaceRoot            string
	Adapter                  adapters.SkillRunner
	// AdapterExplicit is the raw per-invocation adapter override (--adapter
	// flag or NIGHTGAUGE_ADAPTER env), "" when the adapter came from config
	// or the default. When set, per-stage pipeline.stage_adapters overrides
	// are skipped — the invocation pinned the adapter for the whole run (#54).
	AdapterExplicit string
	// OnFailureStatus controls where issues move on the project board when a
	// pipeline run fails. Valid values: "ready" (default), "backlog", "unchanged".
	OnFailureStatus string
	// ExcludeLabels lists human-only labels (autonomous.exclude_labels) that
	// EnqueueEpic must never enqueue as sub-issues. Empty falls back to
	// defaultExcludeLabels (["owner-action", "blocked"]). Issue #317, #1492.
	ExcludeLabels []string
	// RuntimeConfig is the loaded config.Config for this repo, used at
	// startup to cross-check a multi-repo workspace manifest's
	// project_number against the runtime-resolved board (#271). Nil skips
	// the check (e.g. single-repo invocations with no loaded config).
	RuntimeConfig *config.Config
	// EphemeralQueue keeps the scheduler's queue in memory only (#3605): it
	// neither loads, writes nor crash-recovers the checkout's queue file. A
	// second scheduler on a checkout (the headless trigger, #3586) sets it so
	// it never reads or overwrites the queue the checkout's own scheduler
	// owns. False is the persisted queue.
	EphemeralQueue bool
}

// NewScheduler creates a board-driven scheduler.
func NewScheduler(client *gh.Client, cfg SchedulerConfig) *Scheduler {
	maxPerRepo := cfg.MaxPerRepo
	if maxPerRepo <= 0 {
		maxPerRepo = 1
	}

	execMgr := execution.NewManager(cfg.WorkspaceRoot, cfg.Adapter)

	onFailureStatus := cfg.OnFailureStatus
	if onFailureStatus == "" {
		onFailureStatus = "ready"
	}

	excludeLabels := resolvedExcludeLabels(cfg.ExcludeLabels)

	s := &Scheduler{
		// Default to the real evaluator; tests override to drive the
		// AutoClosed branch without a live GitHub client (#991).
		evaluatePostMergeFn:      hooks.EvaluatePostMerge,
		mainCheckReaderFn:        func(c *gh.Client) hooks.MainCheckReader { return gh.NewCIService(c) },
		client:                   client,
		boardSvc:                 gh.NewBoardService(client, cfg.Owner, cfg.ProjectNumber, cfg.OwnerType),
		issueSvc:                 gh.NewIssueService(client),
		epicSvc:                  gh.NewEpicService(client),
		execMgr:                  execMgr,
		stateSvc:                 state.NewBoardStateServiceForClient(client, cfg.Owner, cfg.ProjectNumber, cfg.OwnerType),
		owner:                    cfg.Owner,
		projectNumber:            cfg.ProjectNumber,
		workspaceRoot:            cfg.WorkspaceRoot,
		stageRunner:              &ExecutionManagerRunner{execMgr: execMgr},
		retryEngine:              NewRetryEngine(retryConfigForWorkspace(cfg.WorkspaceRoot)),
		budgetEngine:             NewBudgetEnforcer(DefaultBudgetConfig()),
		ralphEngine:              NewRalphLoopController(DefaultRalphConfig()),
		stageGates:               defaultStageGatesFromEnv(),
		maxPerRepo:               maxPerRepo,
		repoConcurrencyOverrides: cfg.RepoConcurrencyOverrides,
		repoRunning:              make(map[string]int),
		budgetRetries:            make(map[string]int),
		mergeLocks:               make(map[string]*sync.Mutex),
		recordOutcomes:           true,
		onFailureStatus:          onFailureStatus,
		excludeLabels:            excludeLabels,
		adapterExplicit:          cfg.AdapterExplicit,
		runDefaultAdapter:        cfg.Adapter,
		prAutoFixMaxAttempts:     prAutoFixMaxAttempts(cfg.RuntimeConfig),
		prCreateRunner:           NewDefaultPRCreateRunner(client),
		issuePickupRunner:        NewDeterministicIssuePickupRunner(),
		launchRepo:               launchRepoSlug(cfg.RuntimeConfig),
		ephemeralQueue:           cfg.EphemeralQueue,
	}
	// Wire FailureRecovery registry (Issue #3268). Reuses the same runners
	// as the deterministic-first hooks so a recovery and a deterministic
	// merge use a single source of truth.
	// Bound after the literal so the review filer resolves each repository's
	// client through s, honouring a resolver wired later (#2837).
	s.prMergeRunner = newPRMergeRunner(client, cfg.RuntimeConfig, s.reviewFilingClient)
	runtimeCfg := cfg.RuntimeConfig
	s.runEndFilerFactory = func(workspace, repo string, issue int) followup.FilerFactory {
		return followup.ForgeFilerFactory(s.client, runtimeCfg, s.reviewFilingClient, workspace, repo, issue)
	}
	s.recoveryRegistry = recovery.Default(cfg.WorkspaceRoot, s.prMergeRunner, s.prCreateRunner)
	s.trustGate = newSchedulerTrustGate(s, trustedBotsFrom(cfg.RuntimeConfig), cfg.RuntimeConfig.AppOwners(),
		cfg.RuntimeConfig.ConfiguredGitHubLogins())
	// loadQueue is also the only entry to orchestrator crash recovery, so an
	// ephemeral queue skips both (#3605).
	if !s.ephemeralQueue {
		s.loadQueue()
	}
	warnProjectMappingMismatch(cfg.RuntimeConfig, cfg.WorkspaceRoot)
	return s
}

// warnProjectMappingMismatch logs a loud but non-fatal warning when a
// multi-repo workspace manifest's project_number disagrees with the
// runtime-resolved board (#271). Issues land on the board the manifest
// names, but PickNext only ever polls the runtime-resolved board — this
// startup check surfaces the split immediately instead of letting it
// silently strand Ready items. Never blocks scheduler construction; the
// loud, blocking failure mode is `nightgauge doctor`'s job.
func warnProjectMappingMismatch(runtimeCfg *config.Config, workspaceRoot string) {
	if runtimeCfg == nil {
		return
	}
	mismatches, err := config.CheckWorkspaceProjectMapping(runtimeCfg, workspaceRoot)
	if err != nil {
		return // no workspace manifest — nothing to cross-check
	}
	for _, m := range mismatches {
		log.Printf("WARN scheduler: %s", m)
	}
}

// applyStageAdapter re-points the execution manager at the adapter the
// canonical config chain resolves for this stage (#54):
// NIGHTGAUGE_PIPELINE_STAGE_ADAPTER_<STAGE> env → pipeline.stage_adapters.
// <stage> → ui.core.adapter → the run's initial adapter. Called only on the
// Go-direct path (IPC mode has no Go-side adapter; the VSCode resolver owns
// per-stage selection there) and only when the invocation did not pin the
// adapter explicitly. An unresolvable adapter name is a stage failure with
// remediation, never a silent fallback.
func (s *Scheduler) applyStageAdapter(stage, workspaceRoot, pin, pinSource string) error {
	cfg, err := config.Load(workspaceRoot)
	if err != nil {
		cfg = nil // no readable config — resolution falls through to the run default
	}
	res := config.ResolveStageAdapter(cfg, stage, os.Getenv)
	target := res.Adapter
	// A cap-recovery provider hop outranks every configured source (#1545). It
	// is not a preference: the configured provider is the one whose usage cap
	// just cost this run a stage, and re-pointing back to it here would send
	// the very next stage into the same wall. The pin is run-scoped state —
	// see RuntimeState.PinCapAdapter for why it cannot live on the Scheduler.
	// A remote run request's pin (#1656) outranks them the same way: the
	// requester chose the adapter, and ValidateRemotePin already accepted it.
	if pin != "" {
		target = pin
		res.Source = pinSource
	}
	if target == "" || res.Source == "adapter-env" {
		// Nothing stage-specific resolved (adapter-env is the invocation
		// override, already active) — restore the run default in case an
		// earlier stage switched away from it.
		if s.runDefaultAdapter != nil && s.execMgr.AdapterName() != s.runDefaultAdapter.Name() {
			s.execMgr.SetAdapter(s.runDefaultAdapter)
			log.Printf("stage %s: adapter restored to run default %q", stage, s.runDefaultAdapter.Name())
		}
		return nil
	}
	registry := adapters.NewRegistry()
	runner, gerr := registry.Get(target)
	if gerr != nil {
		return fmt.Errorf("stage %q adapter %q (from %s) is not a known adapter: %w — fix pipeline.stage_adapters.%s / ui.core.adapter or the stage env override", stage, target, res.Source, gerr, stage)
	}
	if s.execMgr.AdapterName() != runner.Name() {
		s.execMgr.SetAdapter(runner)
		log.Printf("stage %s: adapter %q (source=%s)", stage, runner.Name(), res.Source)
	}
	return nil
}

// descentProviderForDispatch names the provider a stage's next dispatch will
// EXECUTE on, from the strongest evidence each path actually has (#611). It is
// the one input to both provider-scoped descent decisions — the sticky-effort
// rung the wire carries, and the ladder an API rejection walks — so the write
// key and the read key cannot come from different notions of "who is running
// this".
//
// activeAdapter is Go's own adapter and wins whenever it is set: on the
// Go-direct path applyStageAdapter has already re-pointed execMgr for this
// stage, so it IS the executing adapter — first-hand, and known before the
// stage runs.
//
// On the IPC path Go holds no adapter (SchedulerConfig.Adapter is nil there by
// construction) and MUST NOT infer one. The extension's resolveStageAdapter is
// not config.ResolveStageAdapter with different spelling: it adds a
// ConfigBridge-sourced global rung, the AutoProviderRouter and a hardcoded
// default, omits the NIGHTGAUGE_ADAPTER rung Go has, and then lets
// walkAdapterFallback replace the decision outright at stage start when prereq
// validation fails. A Go-side re-derivation is wrong in both directions —
// blind to an auto-router-selected grok, and confidently wrong (an xai rung on
// a claude dispatch) whenever the walker hops. So the evidence used instead is
// what the ADAPTER ITSELF reported for this stage's previous attempt: the
// concrete id its process was spawned with, after every one of those decisions
// (StageResultParams.ServedModel → RecordStageServedModel).
//
// "" when there is no such evidence — a stage's first IPC dispatch, or an
// adapter whose served id the registry does not know. Every consumer reads ""
// as the historical anthropic inference, so an unknown provider simply gets no
// provider-scoped rung. That is the safe direction: the failure mode of
// guessing is exactly the cross-provider bleed this keying exists to stop.
func descentProviderForDispatch(rt *state.RuntimeState, stage state.PipelineStage, activeAdapter string) string {
	if activeAdapter != "" {
		return DowngradeProviderForAdapter(activeAdapter)
	}
	if rt == nil {
		return ""
	}
	return DowngradeProviderForServedModel(rt.StageServedModel(stage))
}

// retryConfigForWorkspace returns the default retry config with the
// conflict-recovery re-dispatch bound resolved from the workspace config
// (pipeline.recovery.conflict_recovery.max_dev_redispatch / env override), so the
// RetryEngine's per-edge conflict limit matches the conflict-recovery action's
// configured bound (#4072).
func retryConfigForWorkspace(workspaceRoot string) RetryConfig {
	cfg := DefaultRetryConfig()
	cfg.MaxConflictRedispatch = recovery.GetConflictMaxDevRedispatch(workspaceRoot)
	cfg.Exclusions = routing.ResolveExclusions(workspaceRoot)
	cfg.ModelLadder = routing.EscalationLadderExcluding(routing.BandWireProvider, cfg.Exclusions)
	return cfg
}

// formatConflictExhaustion builds the terminal failure reason for an exhausted
// conflict-recovery loop, naming the conflicting files carried in the recovery
// action's evidence (entries prefixed "conflicting_file="). Used when the
// in-memory edge bound terminates the loop on the skill-crash path, so the
// persisted terminal state names the files just like the normal-path escalation
// (#4072 review).
func formatConflictExhaustion(evidence []string) string {
	var files []string
	for _, e := range evidence {
		if f := strings.TrimPrefix(e, "conflicting_file="); f != e {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return "conflict recovery exhausted: max feature-dev re-dispatches did not resolve the rebase conflict"
	}
	return fmt.Sprintf("conflict recovery exhausted: max feature-dev re-dispatches did not resolve the rebase conflict in %s",
		strings.Join(files, ", "))
}

// WithClientResolver injects a per-repo GitHub client resolver so cross-repo
// operations (e.g. EnqueueEpic) authenticate with the identity configured for
// the target repo rather than the scheduler's single startup client. The IPC
// server wires its ClientResolver here; CLI/auto mode leaves it nil and uses
// the default issueSvc. See #3700.
func (s *Scheduler) WithClientResolver(fn func(ctx context.Context, owner, repo string) (*gh.Client, error)) {
	s.clientResolver = fn
}

// WithRepoPathResolver injects a resolver mapping an "owner/repo" slug to that
// repo's filesystem root so a run's trace, runtime-{issue}-{runId}.json, stage-context,
// exit-records, and worktrees all root at the run's TARGET repo — not the
// scheduler's launch root — in a multi-repo workspace (#229). The resolver is
// also forwarded to the execution manager so worktree resolution stays
// consistent with run state. The IPC server wires this from its
// ClientResolver.RepoPath; CLI/auto mode wires an equivalent built from the
// workspace repo registry (Scheduler.WithWorkspaceRepoRegistry, #882).
//
// A wired resolver that returns "" for a repo is a REFUSAL, not a fallback:
// resolveRunRoot fails the run closed rather than rooting it at the launch
// repo. Leaving the resolver nil is only safe for a scheduler that will never
// be handed a repo other than the one it was launched in.
func (s *Scheduler) WithRepoPathResolver(fn func(repo string) string) {
	s.repoPathResolver = fn
	if s.execMgr != nil {
		s.execMgr.SetRepoPathResolver(fn)
	}
}

// WithWorkspaceRepoRegistry builds the repo→path registry a CLI-mode scheduler
// needs and wires it into BOTH resolvers (#882). It is the CLI's equivalent of
// the IPC server's ClientResolver wiring, discovered from the launch root
// instead of handed over at daemon start.
//
// Leaving this unwired is not a neutral omission. Without it resolveRunRoot has
// no registry to consult, so `nightgauge queue add <N> --repo <other/repo>` —
// the documented way to queue cross-repo work — ran entirely inside the LAUNCH
// repo: an empty worktree under launch/.nightgauge/worktrees/, history and
// trace under launch/.nightgauge/pipeline/, and an epic branch cut from the
// LAUNCH repo's default branch and pushed to the LAUNCH repo's remote. The
// target repo received nothing.
//
// A repo the discovery cannot see is NOT silently rooted at the launch repo:
// resolveRunRoot refuses the run instead.
func (s *Scheduler) WithWorkspaceRepoRegistry(launchRoot string) {
	if launchRoot == "" {
		return
	}
	paths := config.WorkspaceRepoPaths(launchRoot)
	if len(paths) == 0 {
		return
	}
	s.WithRepoPathResolver(func(repo string) string { return paths[repo] })

	roots := make([]string, 0, len(paths))
	seen := make(map[string]bool, len(paths))
	for _, root := range paths {
		if seen[root] {
			continue
		}
		seen[root] = true
		roots = append(roots, root)
	}
	s.WithRepoRootsResolver(func() []string { return roots })
}

// WithRepoRootsResolver injects an enumerator of every registered repo
// filesystem root so orchestrator-crash recovery can scan each repo's
// current-run.json sidecar, not just the launch root's. Because #229 roots a
// run's sidecar at its TARGET repo (via runRoot), a cross-repo run that crashes
// leaves its sidecar under a non-launch repo root; scanning only the launch
// root would never reconcile it. The IPC server wires this from its
// ClientResolver.RegisteredPaths; CLI/auto mode wires an equivalent from the
// workspace repo registry (Scheduler.WithWorkspaceRepoRegistry, #882).
// Nil leaves only the launch root scanned (#239).
func (s *Scheduler) WithRepoRootsResolver(fn func() []string) {
	s.repoRootsResolver = fn
}

// launchRepoSlug returns the "owner/repo" the launch root's own config names,
// or "" when no config was loaded or it does not name both halves.
// prNumberFromURLRE captures the number of a pull request URL.
var prNumberFromURLRE = regexp.MustCompile(`/pull/(\d+)`)

// reviewFilingClient resolves the review filer's client for owner/repo through
// the client resolver as it is when called, so one wired after NewScheduler
// is honoured (#2837). (nil, nil) means none is wired: use the startup client.
func (s *Scheduler) reviewFilingClient(ctx context.Context, owner, repo string) (*gh.Client, error) {
	if s.clientResolver == nil {
		return nil, nil
	}
	return s.clientResolver(ctx, owner, repo)
}

// newPRMergeRunner builds the deterministic pr-merge runner with the
// configured merge-queue wait budget (pipeline.merge_queue.wait_timeout,
// #2214) and CI-wait budget (pr.ci_check_timeout, #2504).
func newPRMergeRunner(client *gh.Client, cfg *config.Config, resolve followup.ClientResolver) *pmstages.DeterministicRunner {
	r := pmstages.NewDeterministicRunner()
	if client != nil && cfg != nil {
		r.SetReviewFiling(followup.ReviewFiling(client, cfg, resolve))
	}
	var p *config.PipelineConfig
	var pr *config.PRConfig
	if cfg != nil {
		p = cfg.Pipeline
		pr = cfg.PR
	}
	r.SetMergeQueueWaitTimeout(p.ResolveMergeQueueWaitTimeout())
	r.SetCIWaitTimeout(pr.ResolveCICheckTimeout())
	r.SetBranchUpdater(repoBranchUpdater{client: client, resolve: resolve})
	return r
}

// repoBranchUpdater merges a PR's base into it with the client configured for
// the PR's repository, or the scheduler's own when there is none (#4362).
type repoBranchUpdater struct {
	client  *gh.Client
	resolve followup.ClientResolver
}

func (u repoBranchUpdater) UpdatePRBranch(ctx context.Context, owner, repo string, number int, expectedHeadSHA string) error {
	client := u.client
	if u.resolve != nil {
		scoped, err := u.resolve(ctx, owner, repo)
		if err != nil {
			return fmt.Errorf("resolve GitHub client for %s/%s: %w", owner, repo, err)
		}
		if scoped != nil {
			client = scoped
		}
	}
	if client == nil {
		return fmt.Errorf("no GitHub client for %s/%s", owner, repo)
	}
	return gh.NewPRService(client).UpdatePRBranch(ctx, owner, repo, number, expectedHeadSHA)
}

func launchRepoSlug(cfg *config.Config) string {
	if cfg == nil || cfg.Owner == "" || cfg.DefaultRepo == "" {
		return ""
	}
	return cfg.Owner + "/" + cfg.DefaultRepo
}

// repoSlugsMatch reports whether two repo identifiers name the same repository.
//
// Tolerant of a missing owner on EITHER side, because they are not written by
// the same producer: a board item's Repo is normally "owner/name", but the IPC
// pipeline.runItem verb accepts a bare repo name, and a config may name only
// half. Comparing strictly would read a bare "acme" as different from
// "owner/acme" and refuse a perfectly ordinary single-repo run — a false
// refusal is the one failure mode a fail-closed gate cannot afford, because it
// stops work that was never in danger.
func repoSlugsMatch(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if strings.EqualFold(a, b) {
		return true
	}
	short := func(v string) string {
		if i := strings.LastIndex(v, "/"); i >= 0 {
			return v[i+1:]
		}
		return v
	}
	// Only fall back to short-name comparison when one side omitted its owner.
	// Two fully-qualified slugs with different owners are different repos.
	if strings.Contains(a, "/") && strings.Contains(b, "/") {
		return false
	}
	return strings.EqualFold(short(a), short(b))
}

// launchRepoIdentity returns the "owner/repo" the LAUNCH ROOT is, or "" when it
// cannot be determined. Config first (the authoritative declaration), then the
// launch root's `origin` remote, which is what makes the identity knowable for
// a checkout whose config names only a project board.
//
// Cached: a run resolves this once per call site and the answer cannot change
// for the life of the process.
func (s *Scheduler) launchRepoIdentity() string {
	s.launchRepoOnce.Do(func() {
		if s.launchRepo != "" {
			return
		}
		s.launchRepo = originRepoSlug(s.execMgr.WorkspaceRoot())
	})
	return s.launchRepo
}

// originRepoSlug reads "owner/repo" from the `origin` remote of the git repo at
// root, or returns "" when the remote is absent or is not a FORGE url.
//
// A local-path remote (`/tmp/fixtures/origin`, `../mirror.git`) yields "" on
// purpose. Its trailing two path segments look exactly like an owner/repo pair
// — a fixture pushing to `.../001/origin` reads as the repo "001/origin" — and
// a WRONG launch identity is worse than none: it turns the fail-closed gate
// into a refusal machine for runs that were never in danger.
func originRepoSlug(root string) string {
	if root == "" {
		return ""
	}
	out, err := exec.Command("git", "-C", root, "config", "--get", "remote.origin.url").Output()
	if err != nil {
		return ""
	}
	url := strings.TrimSuffix(strings.TrimSpace(string(out)), ".git")

	var path string
	switch {
	case strings.HasPrefix(url, "https://"), strings.HasPrefix(url, "http://"), strings.HasPrefix(url, "ssh://"):
		rest := url[strings.Index(url, "://")+3:]
		i := strings.Index(rest, "/")
		if i < 0 {
			return ""
		}
		path = rest[i+1:]
	case !strings.HasPrefix(url, "/") && !strings.HasPrefix(url, ".") &&
		strings.Contains(url, "@") && strings.Contains(url, ":"):
		// scp-style: user@host:owner/repo
		path = url[strings.Index(url, ":")+1:]
	default:
		return "" // local path, file://, or unrecognized — not a forge identity
	}

	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 2 {
		return ""
	}
	owner, name := parts[len(parts)-2], parts[len(parts)-1]
	if owner == "" || name == "" {
		return ""
	}
	return owner + "/" + name
}

// RepoRoot resolves the checkout of repo ("owner/name") by the rules a run in
// that repository is rooted by (resolveRunRoot), and errors when this
// workspace has none. The IPC server uses it to find an epic's branch in the
// epic's own repository (#2377).
func (s *Scheduler) RepoRoot(repo string) (string, error) {
	return s.resolveRunRoot(repo)
}

// runRoot resolves the filesystem root a run's on-disk state belongs in — the
// run's target repo in a multi-repo workspace so trace, runtime-{issue}-{runId}.json,
// stage-context, and exit-records never split across repos (mirrors
// Server.pipelineStateDir, #215). Returns "" when the target repo's root cannot
// be resolved safely; callers that cannot refuse (best-effort bookkeeping) must
// treat "" as "no root" rather than substituting the launch root (#882).
func (s *Scheduler) runRoot(repo string) string {
	root, err := s.resolveRunRoot(repo)
	if err != nil {
		return ""
	}
	return root
}

// resolveRunRoot resolves the filesystem root for a run targeting repo, and
// FAILS CLOSED whenever it can see that the launch root is not that repo's.
//
// WHY REFUSING BEATS FALLING BACK (#882). The previous behavior returned the
// execution manager's workspace root whenever the resolver was nil or the repo
// was unregistered. That is not a harmless default: in CLI/auto mode — where
// the resolver was always nil — a run queued with `queue add <N> --repo
// <other/repo>` created its worktree, wrote its history and trace, and created
// AND PUSHED its epic branch inside the LAUNCH repo. The launch repo is a real
// repository with a real remote; publishing another repo's work there is worse
// than not running at all.
//
// The arms, in order:
//
//  1. The item names no repo: nothing to mismatch, launch root.
//  2. A wired resolver answered: that is the target repo's root, authoritative.
//  3. The launch root's own identity is KNOWN (its config names owner +
//     defaultRepo, or its `origin` remote does) and it IS the target repo: the
//     launch root is that repo's root by definition. The single-repo case,
//     unchanged — including when the registry simply has no entry for it.
//  4. The launch root's identity is KNOWN and it is NOT the target repo:
//     REFUSE, naming the repo that could not be resolved. This is the whole
//     point of the gate, and it holds whether or not a resolver is wired.
//  5. The launch root's identity is UNKNOWN: there is no evidence of a
//     mismatch to act on — no config names the launch repo and it has no
//     origin remote — so the launch root stands, with a warning. Refusing here
//     would strand every run in a workspace that merely declines to name
//     itself, which is a worse failure than the one being prevented: it stops
//     work that was never in danger.
func (s *Scheduler) resolveRunRoot(repo string) (string, error) {
	launchRoot := s.execMgr.WorkspaceRoot()
	if repo == "" {
		return launchRoot, nil // arm 1
	}
	if s.repoPathResolver != nil {
		if root := s.repoPathResolver(repo); root != "" {
			return root, nil // arm 2
		}
	}
	launch := s.launchRepoIdentity()
	if launch == "" {
		log.Printf("WARN: cannot identify the repository at the launch root %q (no config names it and it has no origin remote) — "+
			"rooting the run for %q there unverified (#882)", launchRoot, repo)
		return launchRoot, nil // arm 5
	}
	if repoSlugsMatch(repo, launch) {
		return launchRoot, nil // arm 3
	}
	return "", fmt.Errorf( // arm 4
		"cannot resolve a filesystem root for repo %q: this workspace's registry has no path for it and the launch root is %q. "+
			"Refusing to run rather than rooting this run's worktree, pipeline state and branches at the launch repo, "+
			"which would write — and push — another repository's work into a real repository that is not its own. "+
			"Add the repo to the workspace (a checkout carrying .nightgauge/config.yaml beside the launch repo, or a "+
			"repositories[] entry in .vscode/nightgauge-workspace.yaml) and re-queue the issue",
		repo, launch)
}

// errNoForgeClient is returned by every noForgeIssues method.
var errNoForgeClient = errors.New("no forge client")

// noForgeIssues is the issueGetter issueServiceFor returns when the scheduler
// has no forge client. Every method fails with errNoForgeClient without
// touching a network, so callers need no client check of their own (#3514).
type noForgeIssues struct{}

var _ issueGetter = noForgeIssues{}

func (noForgeIssues) GetIssueWithRelations(context.Context, string, string, int, gh.IssueRelations) (*types.Issue, error) {
	return nil, errNoForgeClient
}

func (noForgeIssues) GetIssuesByNumbersWithoutRelations(context.Context, string, string, []int) (map[int]*types.Issue, error) {
	return nil, errNoForgeClient
}

func (noForgeIssues) GetDependencyStates(context.Context, string, string, []int) (map[int]string, error) {
	return nil, errNoForgeClient
}

func (noForgeIssues) GetEpicProgress(context.Context, string) (*types.EpicProgress, error) {
	return nil, errNoForgeClient
}

func (noForgeIssues) GetEpicProgressByNumber(context.Context, string, string, int) (*types.EpicProgress, error) {
	return nil, errNoForgeClient
}

func (noForgeIssues) CloseIssue(context.Context, string) error { return errNoForgeClient }

func (noForgeIssues) RemoveBlockedBy(context.Context, forge.IssueRef, forge.IssueRef) error {
	return errNoForgeClient
}

// issueServiceFor returns an issueGetter scoped to (owner, repo). When a
// clientResolver is wired it resolves a repo-specific client (correct token /
// configured github_user); otherwise it falls back to the default issueSvc.
// Resolver errors are non-fatal — we log and fall back so a transient resolver
// failure never blocks enqueue outright. A fallback *gh.IssueService with no
// client becomes noForgeIssues, whose methods fail with errNoForgeClient
// instead of dereferencing the nil client (#3514). A nil issueSvc stays nil.
func (s *Scheduler) issueServiceFor(ctx context.Context, owner, repo string) issueGetter {
	if s.clientResolver != nil {
		client, err := s.clientResolver(ctx, owner, repo)
		if err == nil && client != nil {
			return gh.NewIssueService(client)
		}
		if err == nil {
			err = errNoForgeClient
		}
		log.Printf("WARN: client resolver failed for %s/%s (%v) — using default client", owner, repo, err)
	}
	if is, ok := s.issueSvc.(*gh.IssueService); ok && !is.HasClient() {
		log.Printf("WARN: no forge client for %s/%s — issue reads and writes fail with %q", owner, repo, errNoForgeClient)
		return noForgeIssues{}
	}
	return s.issueSvc
}

// WithPRMergeRunner overrides the deterministic-first runner for the pr-merge
// stage (Issue #3264). Used by tests to inject a fake; production code should
// rely on the constructor's default.
func (s *Scheduler) WithPRMergeRunner(r pmstages.PRMergeRunner) {
	s.prMergeRunner = r
}

// WithPRCreateRunner overrides the deterministic-first runner for the
// pr-create stage (Issue #3265). Used by tests to inject a fake; production
// relies on the constructor's default.
func (s *Scheduler) WithPRCreateRunner(r pmstages.PRCreateRunner) {
	s.prCreateRunner = r
}

// WithRecoveryRegistry overrides the FailureRecovery registry (Issue #3268).
// Used by tests to inject a controlled set of actions and a small per-run
// cap. Pass nil to disable recovery entirely.
func (s *Scheduler) WithRecoveryRegistry(r *recovery.Registry) {
	s.recoveryRegistry = r
}

// activeStage is one running stage's cancel function and the run it belongs
// to, held in Scheduler.activeStages under the run's identity.
type activeStage struct {
	repo   string
	issue  int
	cancel context.CancelCauseFunc
}

// registerActiveStage stores the cancel function for a run's stage context,
// under the run's identity. Used by CancelAllForNetworkOutage to abort live
// LLM subprocesses when the TS-side watchdog detects an extended connectivity
// outage (#3296).
func (s *Scheduler) registerActiveStage(runID, repo string, issueNumber int, cancel context.CancelCauseFunc) {
	if runID == "" || issueNumber <= 0 || cancel == nil {
		return
	}
	s.activeStagesMu.Lock()
	defer s.activeStagesMu.Unlock()
	if s.activeStages == nil {
		s.activeStages = make(map[string]activeStage)
	}
	s.activeStages[runID] = activeStage{repo: repo, issue: issueNumber, cancel: cancel}
}

// unregisterActiveStage removes the cancel function for a run's stage. Called
// at the end of each stage's execution.
func (s *Scheduler) unregisterActiveStage(runID string) {
	s.activeStagesMu.Lock()
	defer s.activeStagesMu.Unlock()
	delete(s.activeStages, runID)
}

// registerRuntime stores the live RuntimeState for an active pipeline under
// its own run identity. Used in IPC mode so the IPC server can record phase
// transitions onto the scheduler's runtime via RecordPhaseStart /
// RecordPhaseComplete.
//
// A runtime with no identity is not registered. Registering one under the
// empty key would make the map's key meaningless for that entry and let the
// next identity-less run overwrite it — the collision the re-key exists to
// remove, reintroduced through the back door.
func (s *Scheduler) registerRuntime(rt *state.RuntimeState) {
	if rt == nil || rt.RunID == "" {
		return
	}
	s.activeRuntimesMu.Lock()
	defer s.activeRuntimesMu.Unlock()
	if s.activeRuntimes == nil {
		s.activeRuntimes = make(map[string]*state.RuntimeState)
	}
	s.activeRuntimes[rt.RunID] = rt
}

// unregisterRuntime removes one run. Called via defer at the end of
// runPipeline so a completed run can be GC'd.
//
// Keyed by identity, this deletes exactly the run that finished. Keyed by
// issue number it deleted whatever was registered for that issue, which on a
// re-run was not necessarily the same run.
func (s *Scheduler) unregisterRuntime(runID string) {
	if runID == "" {
		return
	}
	s.activeRuntimesMu.Lock()
	defer s.activeRuntimesMu.Unlock()
	delete(s.activeRuntimes, runID)
}

// LookupRunByID returns the scheduler-owned runtime carrying runID, or nil.
//
// Since #379 the registry is keyed by identity, so this is a map hit rather
// than the scan it was under the issue-number key.
//
// It is the step-3 arm of ADR-017 Decision 11's resolution order: a
// run-progress OR administrative call carrying a live scheduler run's id is
// SERVED from this runtime and never adopted into the IPC registry, and a
// terminal call carrying one is still refused `run_wrong_owner` — the
// scheduler books its own terminal record. Takes activeRuntimesMu and must
// never be called while the IPC server holds its own runtimesMu — the two
// registry locks are never held together (Decision 5's lock-discipline table).
func (s *Scheduler) LookupRunByID(runID string) *state.RuntimeState {
	if runID == "" {
		return nil
	}
	s.activeRuntimesMu.Lock()
	defer s.activeRuntimesMu.Unlock()
	return s.activeRuntimes[runID]
}

// IsRunLive reports whether runID names a run this scheduler is currently
// executing. Feeds the reconciler's skip predicate (ADR-017 7.2) — a live
// scheduler run's snapshot must never be reconciled as an orphan.
func (s *Scheduler) IsRunLive(runID string) bool {
	return s.LookupRunByID(runID) != nil
}

// RecordPhaseStartForRun records a phase:start transition on the scheduler's
// runtime for runID.
//
// Before #379 this looked the runtime up by ISSUE NUMBER and then compared
// rt.RunID against the caller's, logging and refusing on a mismatch. That
// comparison was a compensating check for a key that could not tell two runs
// of one issue apart — the shape ADR-017 itself names as the signature of a
// wrong key. With the registry keyed on identity the lookup either finds the
// named run or finds nothing, so there is no second run to mis-address and
// nothing left to compensate for. The guard is deleted, not moved.
//
// Safe no-op when no runtime is registered (the HeadlessOrchestrator path keys
// its runtimes in the IPC server's own registry instead), and equally a no-op
// for an id this scheduler does not own — which is the guard's old job, now
// done by the lookup itself.
func (s *Scheduler) RecordPhaseStartForRun(runID string, issue int, stage, name string, index, total int) {
	rt := s.LookupRunByID(runID)
	if rt == nil {
		return
	}
	rt.BeginPhase(state.PipelineStage(stage), name, index, total)
	// The IPC server never emits a scheduler-owned run's phases (#3455).
	s.emitPhaseTelemetry(rt, rt.TargetRepo(), issue, stage, name, index, total, platform.PhaseStart)
}

// RecordPhaseCompleteForRun is RecordPhaseStartForRun's complete arm. It
// resolves by identity for the same reason.
func (s *Scheduler) RecordPhaseCompleteForRun(runID string, issue int, stage, name string) {
	rt := s.LookupRunByID(runID)
	if rt == nil {
		return
	}
	rt.CompletePhase(state.PipelineStage(stage), name)
	if index, total, ok := rt.PhasePosition(state.PipelineStage(stage), name); ok {
		s.emitPhaseTelemetry(rt, rt.TargetRepo(), issue, stage, name, index, total, platform.PhaseComplete)
	}
}

// RunIDForIssue returns the identity of the scheduler-owned run for repo's
// issue, or "" when the scheduler is not running it. It is how the IPC
// server's scheduler-sourced emitters stamp a real `runId` on their envelopes
// (ADR-017 Decision 6) instead of fabricating one.
//
// A derived scan rather than a second map, following the IPC registry's own
// "THERE IS NO SECOND MAP" rule: the registry holds at most the concurrency
// limit's worth of entries, and a derived index cannot drift from its source.
//
// An issue number names an issue only within one repository (#2414), so a run
// in another repository is never this one: with app#21 and platform#21 both
// live, each resolves to its own run, and once one has unregistered a late
// event for it does not borrow the other's id. A caller or a runtime that
// names no repository ("owner/name", compared case-insensitively) matches by
// number, and only when that names exactly one run — the rule the extension's
// slot lookup follows. When more than one run matches it returns the empty
// string rather than picking one, because an arbitrary choice here would be
// stamped onto an event envelope as though it were resolved — exactly the
// confidently-wrong answer the re-key exists to stop.
func (s *Scheduler) RunIDForIssue(repo string, issueNumber int) string {
	if issueNumber <= 0 {
		return ""
	}
	s.activeRuntimesMu.Lock()
	defer s.activeRuntimesMu.Unlock()
	var exact, byNumber []string
	for runID, rt := range s.activeRuntimes {
		if rt == nil || rt.IssueNumber != issueNumber {
			continue
		}
		if repo != "" && rt.Repo != "" {
			if strings.EqualFold(rt.Repo, repo) {
				exact = append(exact, runID)
			}
			continue
		}
		byNumber = append(byNumber, runID)
	}
	matches := exact
	if len(matches) == 0 {
		matches = byNumber
	}
	if len(matches) > 1 {
		sort.Strings(matches)
		log.Printf("scheduler: %s#%d has more than one live run %v — refusing to guess which one an envelope means (ADR-017 R-5)",
			repo, issueNumber, matches)
		return ""
	}
	if len(matches) == 1 {
		return matches[0]
	}
	return ""
}

// CancelAllForNetworkOutage cancels every actively-running stage context with
// cause ErrNetworkUnavailable. Returns the issue numbers whose stages were
// signalled, one entry per run, so two repositories' runs of one number list
// it twice (#2415). Safe to call when no stages are active (returns nil).
//
// Invoked by the IPC handler `pipeline.cancelActiveForNetworkOutage` after
// the TS-side stall watchdog observes the threshold of consecutive
// connectivity failures. Each cancelled stage's failure handler classifies
// the run with terminal_failure_kind="network_unavailable" and skips
// auto-retro / calibration update so the noisy bookkeeping for an
// environmental failure doesn't pollute learning data.
func (s *Scheduler) CancelAllForNetworkOutage() []int {
	s.activeStagesMu.Lock()
	defer s.activeStagesMu.Unlock()
	if len(s.activeStages) == 0 {
		return nil
	}
	cancelled := make([]int, 0, len(s.activeStages))
	for _, st := range s.activeStages {
		st.cancel(ErrNetworkUnavailable)
		cancelled = append(cancelled, st.issue)
	}
	sort.Ints(cancelled)
	log.Printf("CancelAllForNetworkOutage: cancelled %d active stage(s): %v", len(cancelled), cancelled)
	return cancelled
}

// CancelForOperatorStop cancels the active stage context of every run of
// repo#issueNumber with cause ErrOperatorStop, so the stage reports Cancelled
// and the run books operator_stop instead of a pipeline failure (#1848). An
// empty repo matches any repository; issueNumber <= 0 matches every active
// run (Stop All). Returns the signalled issue numbers, one entry per run.
func (s *Scheduler) CancelForOperatorStop(repo string, issueNumber int) []int {
	s.activeStagesMu.Lock()
	defer s.activeStagesMu.Unlock()
	var cancelled []int
	for _, st := range s.activeStages {
		if repo != "" && st.repo != repo {
			continue
		}
		if issueNumber > 0 && st.issue != issueNumber {
			continue
		}
		st.cancel(ErrOperatorStop)
		cancelled = append(cancelled, st.issue)
	}
	sort.Ints(cancelled)
	if len(cancelled) > 0 {
		log.Printf("CancelForOperatorStop: stopped %d active stage(s): %v", len(cancelled), cancelled)
	}
	return cancelled
}

// WithStageRunner sets a custom StageRunner implementation.
// Used by IPC server to route stage execution through TypeScript SkillRunner.
func (s *Scheduler) WithStageRunner(runner StageRunner) {
	s.stageRunner = runner
}

// WithStageGates overrides the post-condition gate registry. Used by tests to
// inject a stub gate that returns passed=false on demand. nil restores the
// default registry (gates.Default()).
func (s *Scheduler) WithStageGates(reg map[state.PipelineStage]gates.StageGate) {
	if reg == nil {
		s.stageGates = gates.Default()
		return
	}
	s.stageGates = reg
}

// defaultStageGatesFromEnv builds the stage-gate registry, honouring the
// NIGHTGAUGE_DISABLE_GATES env var (comma-separated stage names) so
// integration tests that cannot satisfy a gate's external dependencies
// (e.g., `gh pr view` in pr-merge) can selectively disable them. Empty
// env var = full default registry.
func defaultStageGatesFromEnv() map[state.PipelineStage]gates.StageGate {
	reg := gates.Default()
	disabled := os.Getenv("NIGHTGAUGE_DISABLE_GATES")
	if disabled == "" {
		return reg
	}
	for _, name := range strings.Split(disabled, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		delete(reg, state.PipelineStage(name))
	}
	return reg
}

// RetryEngine returns the retry engine for use by external runners.
// Used by IpcStageRunner to evaluate model escalation on stage failures.
func (s *Scheduler) RetryEngine() *RetryEngine {
	return s.retryEngine
}

// ExecMgr returns the execution manager for direct skill invocation.
// Used by AutonomousScheduler for refinement (non-pipeline skill runs).
func (s *Scheduler) ExecMgr() *execution.Manager {
	return s.execMgr
}

// WithLicenseChecker sets the license validation hook for pipeline preflight.
// Used by IPC server to route license checks through TypeScript PlatformApiClient.
func (s *Scheduler) WithLicenseChecker(lc LicenseChecker) {
	s.licenseChecker = lc
}

// WithIdentityChecker sets the per-repo identity assertion hook for pipeline
// preflight (#4068). nil disables the gate. Production wires a checker that
// resolves the configured github_user for the target owner and verifies push
// (and admin/bypass) via the GitHub collaborator-permission endpoint; tests
// inject a fake to exercise the dispatch gate deterministically.
func (s *Scheduler) WithIdentityChecker(ic IdentityChecker) {
	s.identityChecker = ic
}

// WithSkillService sets the platform skill resolution service.
// When set, paid-tier pipeline runs resolve skills from the platform instead of local files.
func (s *Scheduler) WithSkillService(svc *platform.SkillService) {
	s.skillService = svc
}

// WithTelemetryService enables platform telemetry for run records.
// When telemetryEnabled is true, recordOutcome() calls PushPipelineRun after each run.
func (s *Scheduler) WithTelemetryService(svc telemetryService, enabled bool) {
	s.telemetrySvc = svc
	s.telemetryEnabled = enabled
}

// preflightLicense checks the user's license before pipeline execution.
// Returns (allowed, tier) where tier is the license tier string.
// When no licenseChecker is configured (CLI mode), returns (true, "community").
func (s *Scheduler) preflightLicense(ctx context.Context, item types.BoardItem, runtime *state.RuntimeState) (bool, string) {
	if s.licenseChecker == nil {
		return true, "community" // No checker = CLI mode = community tier (allow)
	}
	preflightCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result, err := s.licenseChecker.CheckLicense(preflightCtx, item.Number)
	if err != nil {
		log.Printf("#%d: license preflight error (degrading to community): %v", item.Number, err)
		return true, "community" // Fail-open for errors
	}
	if !result.Allowed {
		log.Printf("#%d: license preflight blocked: %s", item.Number, result.Reason)
		runtime.SetStageError("pipeline-start", result.Reason)
		s.emitStateChanged(item.Repo, item.Number, runtime)
		return false, ""
	}

	// Store license snapshot for mid-pipeline expiry detection.
	runtime.SetLicenseSnapshot(result.Tier, result.Allowed, result.Status, parseLicenseCacheUntil(item.Number, result.CacheUntil))

	log.Printf("#%d: license preflight passed: tier=%s status=%s", item.Number, result.Tier, result.Status)
	return true, result.Tier
}

// parseLicenseCacheUntil parses a LicenseCheckResult.CacheUntil (ISO 8601)
// into a time.Time. Returns the zero value (no expiry — community tier, or a
// malformed value) on any parse failure, logging the malformed case so a
// platform-side format regression is visible.
func parseLicenseCacheUntil(issueNumber int, cacheUntil string) time.Time {
	if cacheUntil == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, cacheUntil)
	if err != nil {
		log.Printf("#%d: license: ignoring malformed cacheUntil %q: %v", issueNumber, cacheUntil, err)
		return time.Time{}
	}
	return t
}

// revalidateLicense re-checks the license mid-pipeline (#4156). Unlike
// preflightLicense (which blocks the whole run on any invalid result),
// revalidateLicense only halts progression for a CONFIRMED revoked/suspended
// status — the one signal IpcLicenseChecker.CheckLicense guarantees is not a
// transient/offline degradation (see internal/ipc/license_checker.go). Every
// other outcome (fail-open community, active, expired, a checker error) is
// treated as "still allowed" so a flaky connection can never falsely block a
// run that started with a valid license.
//
// Returns (stillAllowed, status). status is the confirmed status when
// stillAllowed is false, for logging/error-message purposes.
func (s *Scheduler) revalidateLicense(ctx context.Context, item types.BoardItem, runtime *state.RuntimeState) (bool, string) {
	if s.licenseChecker == nil {
		return true, ""
	}
	revalCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result, err := s.licenseChecker.CheckLicense(revalCtx, item.Number)
	if err != nil {
		// The IpcLicenseChecker implementation never returns a non-nil error
		// from ctx.Done() (it resolves to a result) — this branch only fires
		// for a genuinely unexpected checker failure. Treat as transient.
		log.Printf("#%d: license re-validation error (not blocking, transient): %v", item.Number, err)
		return true, ""
	}
	if !result.Allowed && (result.Status == "revoked" || result.Status == "suspended") {
		return false, result.Status
	}

	// Refresh the snapshot so the next staleness check reuses the new
	// cacheUntil window instead of re-validating on every stage.
	tier := result.Tier
	if tier == "" {
		tier = "community"
	}
	runtime.SetLicenseSnapshot(tier, result.Allowed, result.Status, parseLicenseCacheUntil(item.Number, result.CacheUntil))
	return true, result.Status
}

// preflightIdentity asserts the resolved per-repo GitHub identity can actually
// mutate the target repo BEFORE any stage runs (#4068, epic #4067 item 1).
// Mirrors preflightLicense: a bounded check that returns (allowed, reason) and
// short-circuits the run on failure. On a blocked identity it records the
// specific reason via SetStageError so the failure surfaces as a pipeline-failed
// outcome (and flows to the epic-flag path) rather than a silent un-mergeable PR.
//
// Skippable by design: when no identityChecker is wired (CLI mode / single-repo)
// or the checker reports the repo's owner has no configured github_user, the
// gate allows the run so single-identity workspaces are unaffected.
func (s *Scheduler) preflightIdentity(ctx context.Context, item types.BoardItem, runtime *state.RuntimeState) (bool, string) {
	if s.identityChecker == nil {
		return true, "" // No checker = gate disabled (CLI / single-identity).
	}
	owner, repo := splitOwnerRepo(item.Repo)
	if owner == "" || repo == "" {
		// Can't assert against an unqualified repo; don't block on a parsing gap.
		log.Printf("#%d: identity preflight skipped — repo %q is not owner/name", item.Number, item.Repo)
		return true, ""
	}
	preflightCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	allowed, reason := s.identityChecker.CheckIdentity(preflightCtx, owner, repo, item.Number)
	if allowed {
		log.Printf("#%d: identity preflight passed for %s/%s", item.Number, owner, repo)
		return true, ""
	}
	log.Printf("#%d: identity preflight blocked: %s", item.Number, reason)
	runtime.SetStageError("pipeline-start", "identity preflight: "+reason)
	s.emitStateChanged(item.Repo, item.Number, runtime)
	// Action Center definitive-auth-failure producer (ADR 015 §F #7): the
	// fail-closed identity preflight blocked dispatch. Surface a provide_input
	// card so the operator can re-authenticate and retry.
	s.raiseAuthFailure(item.Repo, item.Number, runtime.RunID, reason)
	return false, reason
}

// permissionBlockedEscalation runs the CatPermission escalation gate over a
// failed stage's texts and, when it blocks, raises the Action Center
// auth-failure card (#4). This is the trigger that fires on the default
// single-identity path, where preflightIdentity is disabled. Only the
// classifier's reason reaches the card, never the raw texts, which can carry
// credential-bearing output.
func (s *Scheduler) permissionBlockedEscalation(item types.BoardItem, runID string, texts ...string) (bool, string) {
	blocked, reason := EscalationBlockedByCategory(texts...)
	if blocked {
		s.raiseAuthFailure(item.Repo, item.Number, runID, reason)
	}
	return blocked, reason
}

// PickNext selects the highest-priority unblocked ready issue to execute.
func (s *Scheduler) PickNext(ctx context.Context) (*types.BoardItem, error) {
	// One scan, one permission-cache cycle (#2130, #842).
	s.resetTrustCycle()
	s.resetAffinityCycle()
	items, err := s.boardSvc.ListItems(ctx, "Ready")
	if err != nil {
		return nil, fmt.Errorf("fetch ready items: %w", err)
	}

	// Build parent epic map for transitive blocking checks.
	// If an epic is blocked by another epic (cross-epic dependency),
	// all of its sub-issues are transitively blocked even if they
	// don't have direct blockedBy entries.
	//
	// Keyed by the sub-issue's repository and number: a sub-issue can live in
	// another repository than its epic, and keyed by number alone an unrelated
	// issue sharing that number was held as "parent epic is blocked" (#2377).
	subIssueToEpicIdx := make(map[string]int) // "owner/repo#N" (lower-cased) → index in items
	for i, item := range items {
		if item.IsEpic {
			for _, si := range item.SubIssues {
				repo := si.Repo
				if repo == "" {
					repo = item.Repo
				}
				subIssueToEpicIdx[repoIssueKey(repo, si.Number)] = i
			}
		}
	}

	// Filter out blocked items, items in repos at capacity, and items whose
	// repo waits on a funding decision (#4245), asked once per repo.
	keyHeld := map[string]string{}
	keyChecked := map[string]bool{}
	var candidates []types.BoardItem
	for _, item := range items {
		// Board-driven autonomous pickup does not dispatch PR-shaped items,
		// INCLUDING Dependabot remediation PRs. #345 re-keyed the fast-track
		// ROUTE below onto the pull request (isDependabotRemediationPR) but
		// deliberately did NOT widen this filter, and the reason is not
		// squeamishness — widening it alone ships a guaranteed-failing loop.
		//
		// Three things are missing, none of them in this file, and the first is
		// fatal on its own:
		//
		//  1. THE PIPELINE'S FIRST STAGE RESOLVES AN ISSUE BY NUMBER. issue-pickup
		//     runs `nightgauge git branch-create --issue <N>`, which reads the
		//     issue by number (IssueService.GetIssueWithRelations) to derive the
		//     branch prefix and slug (cmd/nightgauge/main.go, `branch-create`). GraphQL's
		//     `repository.issue(number:)` returns null for a pull request number,
		//     so the call errors, the skill exits 1, and the stage fails. Nothing
		//     in the pipeline knows how to check out a PR's existing head branch
		//     instead of creating one — that is skills/nightgauge-issue-pickup
		//     work, not scheduler work.
		//
		//  2. NO TRUST ANSWER EXISTS FOR A PR. The author-trust gate immediately
		//     below refuses any item whose author is not affirmatively trusted,
		//     and internal/github/board.go's PullRequest branch populates no
		//     AuthorAssociation and no author login at all (types.BoardItem has
		//     no field for one). A bot-authored remediation PR is therefore
		//     indistinguishable from a stranger's pull request here, and
		//     Dependabot's labels are not a substitute — any account that can
		//     label can forge them.
		//
		//  3. THE EXTENSION CANNOT HAND OVER A PR-SHAPED ITEM EITHER. The
		//     `pipeline.runItem` IPC builds its types.BoardItem from
		//     {owner, repo, issueNumber, title, id}, dropping IsPR and Labels.
		//
		// The authoritative alert→PR join needed for (2) already exists —
		// forge.SecurityService.ListOpenAlerts returns Remediation.PRNumber
		// (#343) — so the trust question has a real answer available; it just
		// cannot be asked usefully until (1) exists. Until then this filter stays
		// closed, because a scheduler that picks up a PR it cannot drive books a
		// failure every scan instead of doing nothing.
		if item.IsPR {
			continue
		}

		if !keyChecked[item.Repo] {
			keyChecked[item.Repo] = true
			if held, why := s.ProviderKeyHeld(item.Repo); held {
				keyHeld[item.Repo] = why
			}
		}
		if why := keyHeld[item.Repo]; why != "" {
			log.Printf("%s#%d: skipping — %s", item.Repo, item.Number, why)
			continue
		}

		// Eligibility gate (#2130), deliberately redundant with the refinement
		// and promotion gates upstream: an item that reached Ready by any route
		// (board auto-add, a hand-set status, a future code path) is still
		// dispatched only when a user with write access vouched for it.
		if d := s.decideItem(ctx, item); !d.Eligible {
			log.Printf("#%d: skipping — %s", item.Number, d.Reason)
			continue
		}

		// Check blocking relationships
		blocked, err := s.isBlocked(ctx, item)
		if err != nil {
			log.Printf("warn: failed to check blocking for #%d: %v", item.Number, err)
			continue
		}
		if blocked {
			continue
		}

		// Check parent epic blocking (cross-epic transitive blocking).
		// If this issue is a sub-issue of an epic that has open blockedBy
		// entries, the sub-issue is transitively blocked.
		if epicIdx, ok := subIssueToEpicIdx[repoIssueKey(item.Repo, item.Number)]; ok {
			epicItem := items[epicIdx]
			epicBlocked := false
			for _, b := range epicItem.BlockedBy {
				if strings.EqualFold(b.State, "OPEN") {
					epicBlocked = true
					break
				}
			}
			if epicBlocked {
				log.Printf("%s#%d: skipping — parent epic %s#%d is blocked", item.Repo, item.Number, epicItem.Repo, epicItem.Number)
				continue
			}
		}

		// Check repo concurrency limit
		s.mu.Lock()
		running := s.repoRunning[item.Repo]
		s.mu.Unlock()
		if running >= s.capForRepo(item.Repo) {
			continue
		}

		candidates = append(candidates, item)
	}

	if len(candidates) == 0 {
		return nil, nil // Nothing to run
	}

	// Sort: priority descending, then issue number ascending (oldest first)
	sort.Slice(candidates, func(i, j int) bool {
		pi := priorityRank(candidates[i].Priority)
		pj := priorityRank(candidates[j].Priority)
		if pi != pj {
			return pi < pj // Lower rank = higher priority
		}
		return candidates[i].Number < candidates[j].Number
	})

	// Pre-dispatch repo affinity (#139): checked only for the candidate about
	// to dispatch, since the body costs a read. A refusal falls through to the
	// next candidate.
	for i := range candidates {
		c := candidates[i]
		if v := s.repoAffinity(ctx, c.Repo, c.Number, c.Title); v.Refused() {
			log.Printf("#%d: skipping — %s", c.Number, v.Reason)
			continue
		}
		return &candidates[i], nil
	}
	return nil, nil
}

// SetDispatchThrottle holds the auto-scheduler loop (RunAuto) to the
// platform's workspace throttle (#2352): while it is in force, no new
// pipeline starts while as many run as its cap allows. Running pipelines are
// never stopped. Nil caps nothing.
func (s *Scheduler) SetDispatchThrottle(d *DispatchThrottle) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dispatchThrottle = d
}

// followsDispatchThrottle reports whether a workspace throttle is followed
// at all (#2352).
func (s *Scheduler) followsDispatchThrottle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dispatchThrottle != nil
}

// throttleHoldsDispatch reports whether the workspace throttle allows no
// further pipeline now: as many run as its cap.
func (s *Scheduler) throttleHoldsDispatch() bool {
	return s.throttleRoom(1) == 0
}

// throttleRoom is how many of want more pipelines the workspace throttle
// lets start now (#2352): want when no throttle is followed or in force,
// otherwise what its cap leaves above the pipelines running, never below 0.
func (s *Scheduler) throttleRoom(want int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dispatchThrottle == nil || want <= 0 {
		return want
	}
	running := 0
	for _, n := range s.repoRunning {
		running += n
	}
	room := s.dispatchThrottle.Ceiling(running+want) - running
	if room < 0 {
		return 0
	}
	return room
}

// throttleRoomWait is how often waitForThrottleRoom looks again while the
// workspace throttle holds dispatch, for the room a running pipeline makes
// when it ends; a throttle change wakes it at once.
const throttleRoomWait = 2 * time.Second

// waitForThrottleRoom waits until the workspace throttle lets at least one
// more pipeline start, and returns how many of want may (#2352). It returns
// 0 only when ctx ends first.
func (s *Scheduler) waitForThrottleRoom(ctx context.Context, want int) int {
	waiting := false
	for {
		s.mu.Lock()
		throttle := s.dispatchThrottle
		s.mu.Unlock()
		var changed <-chan struct{}
		if throttle != nil {
			changed = throttle.Changed()
		}
		if room := s.throttleRoom(want); room > 0 {
			return room
		}
		if !waiting {
			waiting = true
			log.Printf("the workspace throttle holds dispatch; %d pipeline(s) wait for room", want)
			if s.onThrottleWait != nil {
				s.onThrottleWait()
			}
		}
		select {
		case <-ctx.Done():
			return 0
		case <-changed:
		case <-time.After(throttleRoomWait):
		}
	}
}

// RunAuto continuously polls the board and dispatches pipelines.
// A backstop sweep ticker fires every sweepMultiplier * pollInterval to close
// any epics whose sub-issues are all done but which the on-merge trigger missed.
// While the workspace throttle holds dispatch (#2352), a poll starts nothing.
func (s *Scheduler) RunAuto(ctx context.Context, pollInterval time.Duration) error {
	log.Printf("Starting auto-scheduler (poll every %s)", pollInterval)

	const sweepMultiplier = 10
	sweepTicker := time.NewTicker(sweepInterval(pollInterval, sweepMultiplier))
	defer sweepTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sweepTicker.C:
			go s.runEpicBackstopSweep(ctx)
		default:
		}

		s.autoPoll(ctx)

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// autoPoll is one RunAuto poll. It settles the funding-decision cards first,
// whatever the throttle says: a decision nobody needs must not stay open
// because dispatch is held (#4245).
func (s *Scheduler) autoPoll(ctx context.Context) {
	s.CheckProviderKeyHolds()
	if s.throttleHoldsDispatch() {
		log.Printf("auto-scheduler: the workspace throttle holds dispatch; waiting")
	} else if item, err := s.PickNext(ctx); err != nil {
		log.Printf("scheduler error: %v", err)
	} else if item != nil && s.throttleHoldsDispatch() {
		// The throttle changed while the board was read.
		log.Printf("auto-scheduler: the workspace throttle holds dispatch; #%d waits", item.Number)
	} else if item != nil {
		log.Printf("dispatching #%d: %s (%s)", item.Number, item.Title, item.Repo)
		go s.dispatchItem(ctx, *item)
	}
}

// sweepInterval computes the backstop sweep interval from the poll interval and multiplier.
// Extracted for testability.
func sweepInterval(pollInterval time.Duration, multiplier int) time.Duration {
	return pollInterval * time.Duration(multiplier)
}

// runEpicBackstopSweep checks all repos with items on the project board for
// open epics that should be closed. This catches epics that the on-merge
// trigger missed (e.g., due to eventual consistency or a crash).
func (s *Scheduler) runEpicBackstopSweep(ctx context.Context) {
	if s.epicSvc == nil {
		return
	}
	s.epicSvc.SetCheckoutResolver(s.EpicCheckout)

	// Collect unique repos from board items (all statuses). Only each item's
	// repo is used, so the read sends the lean board document, which selects
	// no relationship connection: neither their first pages nor a long list
	// on any item can cost this sweep requests or stop it.
	items, err := s.boardSvc.ListItemsWithRelations(ctx, "", gh.NoRelations)
	if err != nil {
		log.Printf("backstop sweep: failed to list board items: %v", err)
		return
	}

	repos := make(map[string]struct{})
	for _, item := range items {
		if item.Repo != "" {
			repos[item.Repo] = struct{}{}
		}
	}

	for fullRepo := range repos {
		owner, repoName := splitOwnerRepo(fullRepo)
		if owner == "" || repoName == "" {
			continue
		}

		result, err := s.epicSvc.AutoClose(ctx, owner, repoName, s.projectNumber)
		if err != nil {
			log.Printf("backstop sweep %s: error: %v", fullRepo, err)
			continue
		}
		for _, item := range result.Summary {
			switch {
			case item.Status == "closed":
				s.resolveEpicIntegration(fullRepo, item.EpicNumber)
			case item.Integration != nil:
				s.raiseEpicIntegration(fullRepo, item.EpicNumber, *item.Integration)
			}
		}
		if result.Closed > 0 {
			log.Printf("backstop sweep %s: closed %d stalled epic(s)", fullRepo, result.Closed)
		}
	}
}

// RunQueue processes all queued issues sequentially.
//
// The returned QueueRunSummary accounts for EVERY entry the pass consumed, and
// the error is non-nil only when the pass itself could not proceed (a cancelled
// context). A per-issue terminal failure does not abort the batch — that part
// is deliberate — but it is recorded in the summary so the caller can report it
// and, in `queue run`'s case, exit non-zero (#875). Before this, the failure was
// swallowed with no return value carrying it: the whole visible output of a run
// where nothing succeeded was "Processing 1 queued issues..." and exit 0.
//
// The summary is a RETURN VALUE rather than a log line on purpose. RunQueue has
// three callers on two very different surfaces — the CLI, the IPC server's
// pipeline.run verb, and the autonomous scheduler's per-candidate spawn — and
// only the CLI has a stdout an operator is reading. Printing here would put the
// summary on a daemon's log for the other two and still leave the CLI with no
// way to derive an exit status from it.
func (s *Scheduler) RunQueue(ctx context.Context) (QueueRunSummary, error) {
	s.mu.Lock()
	// Dropped items are not run again; they stay listed until re-queued,
	// removed or cleared (#3278).
	var queue, kept []QueueItem
	for _, item := range s.queue {
		if item.Status == QueueStatusDropped {
			kept = append(kept, item)
			continue
		}
		queue = append(queue, item)
	}
	s.queue = kept
	s.recalculatePositions()
	s.persistQueue()
	s.emitQueueChangedUnlocked()
	s.mu.Unlock()

	summary := QueueRunSummary{}
	ran := false // whether the current entry entered the pipeline
	s.resetTrustCycle()
	s.resetAffinityCycle()
	record := func(entry QueueItem, kind QueueOutcomeKind, terminalKind, detail string) {
		summary.Outcomes = append(summary.Outcomes, QueueOutcome{
			Repo:         entry.Repo,
			IssueNumber:  entry.IssueNumber,
			Kind:         kind,
			TerminalKind: terminalKind,
			Detail:       detail,
			Ran:          ran,
		})
		// An item the queue took off its list without running it is kept as
		// dropped, with the reason, instead of vanishing (#3278).
		if kind == QueueOutcomeNotDispatched || kind == QueueOutcomeBlocked {
			s.queueDrop(entry, detail)
		}
	}

	for _, entry := range queue {
		select {
		case <-ctx.Done():
			return summary, ctx.Err()
		default:
		}

		ran = false
		log.Printf("processing queue: #%d (%s)", entry.IssueNumber, entry.Repo)

		// One board ITEM, not the whole board (#908). This used to page the
		// entire project at first:100 — 17 points per page, 34 for this repo's
		// board — and then discard 99% of it to find one row, once per queue
		// entry. GetItem asks the same question with a server-side
		// `owner/repo#N` filter in a single unpaginated page.
		//
		// The read stays INSIDE the loop on purpose: runPipeline executes a
		// whole pipeline between iterations, so board state genuinely moves and
		// hoisting it out would serve stale statuses. The waste was never the
		// per-entry read, it was reading a whole board to answer a one-row
		// question.
		// The old scan matched on issue NUMBER ALONE, ignoring the repo
		// entirely — on a shared board two repos with the same issue number
		// collided and the first row won. GetItem filters on owner/repo#N, so
		// the identity has to be resolved properly rather than guessed.
		entryRepo := entry.Repo
		if entryRepo == "" {
			// An entry that names no repo at all is only dispatchable against
			// the launch repo, which is what resolveRunRoot would root it at.
			entryRepo = s.launchRepo
		}
		owner, repoName := splitOwnerRepo(entryRepo)
		if owner == "" {
			// A bare slug carries no owner; the scheduler's configured one is
			// the only other answer available, and it is the owner the board
			// itself is bound to.
			owner = s.owner
		}
		item, err := s.boardSvc.GetItem(ctx, owner, repoName, entry.IssueNumber)
		if err != nil {
			// "Not on the board" and "I could not look" must never collapse
			// into each other. Absence makes the caller skip the entry, which
			// is the destructive answer — a transient forge failure reported as
			// absence silently drops queued work.
			if errors.Is(err, forge.ErrNotFound) {
				log.Printf("queue: issue #%d not found on board", entry.IssueNumber)
				record(entry, QueueOutcomeNotDispatched, "", "not found on project board")
				continue
			}
			log.Printf("queue: failed to fetch board: %v", err)
			record(entry, QueueOutcomeNotDispatched, "", fmt.Sprintf("board fetch failed: %v", err))
			continue
		}
		if item == nil {
			log.Printf("queue: issue #%d not found on board", entry.IssueNumber)
			record(entry, QueueOutcomeNotDispatched, "", "not found on project board")
			continue
		}

		// The eligibility gate (#2130) runs for queued work too: `nightgauge
		// run <issue>` and `queue add` reach the pipeline through here.
		if d := s.decideItem(ctx, *item); !d.Eligible {
			log.Printf("queue: skipping #%d — %s", entry.IssueNumber, d.Reason)
			record(entry, QueueOutcomeNotDispatched, "", d.Reason)
			continue
		}

		// Check blocking relationships before dispatching (mirrors PickNext behavior)
		blocked, err := s.isBlocked(ctx, *item)
		if err != nil {
			log.Printf("queue: failed to check blocking for #%d: %v", entry.IssueNumber, err)
			record(entry, QueueOutcomeNotDispatched, "", fmt.Sprintf("blocking check failed: %v", err))
			continue
		}
		if blocked {
			log.Printf("queue: skipping #%d — has open blockers", entry.IssueNumber)
			record(entry, QueueOutcomeBlocked, "", "has open blockers")
			continue
		}

		if held, why := s.providerKeyHeld(item.Repo, entry.RequestedAdapter, false); held {
			log.Printf("queue: skipping #%d — %s", entry.IssueNumber, why)
			record(entry, QueueOutcomeBlocked, "", why)
			continue
		}

		// Pre-dispatch repo affinity (#139).
		if v := s.repoAffinity(ctx, item.Repo, item.Number, item.Title); v.Refused() {
			log.Printf("queue: skipping #%d — %s", entry.IssueNumber, v.Reason)
			record(entry, QueueOutcomeNotDispatched, "", v.Reason)
			continue
		}

		item.OpenPRNumber = entry.OpenPRNumber
		// The entry left s.queue above, so the run takes its identity, pin and
		// visibility from the entry itself rather than a queue lookup (#3605).
		ran = true
		ok, terminalKind := s.runPipelineSeeded(ctx, *item, seedFromQueueItem(entry))
		switch {
		case ok:
			record(entry, QueueOutcomeCompleted, "", "")
		case terminalKind == TerminalKindBlockedDependency:
			why := "deferred: the run waits on an open blocker"
			if held, hold := s.providerKeyHeld(item.Repo, entry.RequestedAdapter, false); held {
				why = hold
			}
			record(entry, QueueOutcomeBlocked, "", why)
		default:
			record(entry, QueueOutcomeFailed, terminalKind, "")
		}
	}

	return summary, nil
}

// QueueAdd adds issues to the execution queue.
// Accepts QueueEntry (legacy) or QueueItem; QueueEntry is promoted to QueueItem internally.
// Duplicate repository+issue identities are silently skipped.
func (s *Scheduler) QueueAdd(entries ...QueueEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range entries {
		if existing := s.queueItemUnlocked(e.Repo, e.IssueNumber); existing != nil {
			existing.Visibility = state.RaiseVisibility(existing.Visibility, e.Visibility)
			requeueDroppedUnlocked(existing)
			continue
		}
		item := QueueItem{
			Repo:         e.Repo,
			IssueNumber:  e.IssueNumber,
			Priority:     e.Priority,
			Status:       "pending",
			AddedAt:      time.Now().UTC(),
			Position:     len(s.queue) + 1,
			RemoteRunID:  e.RemoteRunID,
			Visibility:   state.RaiseVisibility("", e.Visibility),
			OpenPRNumber: e.OpenPRNumber,
		}
		s.queue = append(s.queue, item)
	}
	s.persistQueue()
	s.emitQueueChangedUnlocked()
}

// QueueAddItem adds rich queue items to the execution queue.
// Duplicate repository+issue identities are skipped, with one exception: a
// remote run's trigger for an issue already waiting here, on an item that
// serves no remote run, attaches its run id to that item and marks it
// attached (#2344). The extension's slot adopts the run id from the item it
// dequeues, so without it the triggered run would start under no run id and
// the platform's verbs could never reach it. An item a dispatch has taken,
// or one already serving another remote run, is left as it is: the
// extension places a trigger for an issue it is dispatching on that
// dispatch itself.
//
// A private request (#2400) raises the waiting item it duplicates to private,
// so the run that serves it uploads as private. The raise is never undone.
func (s *Scheduler) QueueAddItem(items ...QueueItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range items {
		items[i].Visibility = state.RaiseVisibility("", items[i].Visibility)
		if existing := s.queueItemUnlocked(items[i].Repo, items[i].IssueNumber); existing != nil {
			existing.Visibility = state.RaiseVisibility(existing.Visibility, items[i].Visibility)
			if items[i].RemoteRunID != "" && existing.RemoteRunID == "" && existing.Status != "processing" {
				existing.RemoteRunID = items[i].RemoteRunID
				existing.RemoteRunAttached = true
			}
			requeueDroppedUnlocked(existing)
			continue
		}
		if items[i].RemoteRunID == "" {
			items[i].RemoteRunAttached = false
		}
		if items[i].Status == "" {
			items[i].Status = "pending"
		}
		if items[i].AddedAt.IsZero() {
			items[i].AddedAt = time.Now().UTC()
		}
		items[i].Position = len(s.queue) + 1
		s.queue = append(s.queue, items[i])
	}
	s.persistQueue()
	s.emitQueueChangedUnlocked()
}

// queueItemUnlocked returns the queued item with the exact repository+issue
// identity, or nil. The pointer is into s.queue and valid only under s.mu.
func (s *Scheduler) queueItemUnlocked(repo string, issueNumber int) *QueueItem {
	for i := range s.queue {
		if s.queue[i].Repo == repo && s.queue[i].IssueNumber == issueNumber {
			return &s.queue[i]
		}
	}
	return nil
}

// QueuePendingItems returns a snapshot of the queue's items with status
// "pending". The autonomous scheduler reserves board-scan slots for them so
// fillSlots is not crowded out (#3532), and reads Repo and AddedAt to bound
// that reservation (#2717): a pending item in a halted repository, or one no
// fillSlots has taken within pendingReservationTTL, reserves nothing.
func (s *Scheduler) QueuePendingItems() []QueueItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []QueueItem
	for _, item := range s.queue {
		if item.Status == "pending" {
			out = append(out, item)
		}
	}
	return out
}

// queueRunSeed is what a queue item contributes to the run it starts: the
// caller-minted identity, the remote run it serves, the remote request's pin
// and its visibility (#3605). RunQueue builds it from the entry it dispatches;
// every other caller resolves it from s.queue.
type queueRunSeed struct {
	RunID            string
	RemoteRunID      string
	RequestedAdapter string
	RequestedModel   string
	Visibility       string
}

// seedFromQueueItem copies a queue item's run-start values into a seed.
func seedFromQueueItem(item QueueItem) queueRunSeed {
	return queueRunSeed{
		RunID:            item.RunID,
		RemoteRunID:      item.RemoteRunID,
		RequestedAdapter: item.RequestedAdapter,
		RequestedModel:   item.RequestedModel,
		Visibility:       item.Visibility,
	}
}

// queueItemSeed returns the seed of the queued item for repo#issueNumber, or
// the zero seed when the issue is not queued. Used by runPipeline for the
// dispatch paths that leave the item in s.queue while it runs (#3557, #3605).
func (s *Scheduler) queueItemSeed(repo string, issueNumber int) queueRunSeed {
	s.mu.Lock()
	defer s.mu.Unlock()
	if item := s.queueItemUnlocked(repo, issueNumber); item != nil {
		return seedFromQueueItem(*item)
	}
	return queueRunSeed{}
}

// QueueItemRequestedPin returns the remote run request's adapter and model
// for a queued issue (#1656), and whether the issue is queued at all. RunQueue
// takes its items off the queue before running them (#3605), so this reports
// a run's pin only while its item is still queued.
func (s *Scheduler) QueueItemRequestedPin(repo string, issueNumber int) (adapter, model string, queued bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.queue {
		if item.Repo == repo && item.IssueNumber == issueNumber {
			return item.RequestedAdapter, item.RequestedModel, true
		}
	}
	return "", "", false
}

// QueueItemRequestedPinForRemoteRun returns a queued issue's remote run
// request pin only when the item was queued for the remote run remoteRunID
// (the trigger's ack run id). A run that is not that request — a local run of
// the same issue — never inherits the pin (#1656).
func (s *Scheduler) QueueItemRequestedPinForRemoteRun(repo string, issueNumber int, remoteRunID string) (adapter, model string) {
	if remoteRunID == "" {
		return "", ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.queue {
		if item.Repo == repo && item.IssueNumber == issueNumber && item.RemoteRunID == remoteRunID {
			return item.RequestedAdapter, item.RequestedModel
		}
	}
	return "", ""
}

// QueueAddPinnedItem queues a remote run request's item only when the issue
// is not already queued, deciding and inserting under one lock (#1656).
// QueueAddItem skips a duplicate silently, which for a pinned item would
// run the issue without the pin the requester asked for; this reports it.
func (s *Scheduler) QueueAddPinnedItem(item QueueItem) (added bool) {
	return s.QueueAddIfAbsent(item)
}

// QueueAddIfAbsent queues item only when its repository and issue are not
// already queued, deciding and inserting under one lock, and reports whether
// it did. A remote run request's pin (#1656) and an item added in the cloud
// (#2440) are queued through it.
func (s *Scheduler) QueueAddIfAbsent(item QueueItem) (added bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing := s.queueItemUnlocked(item.Repo, item.IssueNumber); existing != nil {
		// A dropped item is not queued work: adding the issue again re-queues
		// it (#3278).
		if existing.Status != QueueStatusDropped {
			return false
		}
		item.Status = "pending"
		item.DropReason = ""
		if item.AddedAt.IsZero() {
			item.AddedAt = time.Now().UTC()
		}
		item.Position = existing.Position
		*existing = item
		s.persistQueue()
		s.emitQueueChangedUnlocked()
		return true
	}
	if item.Status == "" {
		item.Status = "pending"
	}
	if item.AddedAt.IsZero() {
		item.AddedAt = time.Now().UTC()
	}
	item.Position = len(s.queue) + 1
	s.queue = append(s.queue, item)
	s.persistQueue()
	s.emitQueueChangedUnlocked()
	return true
}

// OperatorAdapter is the adapter the operator pinned for this machine
// (`--adapter`, else NIGHTGAUGE_ADAPTER), or "". A remote run request for any
// other adapter is refused (#1656).
func (s *Scheduler) OperatorAdapter() string {
	if s != nil && s.adapterExplicit != "" {
		return s.adapterExplicit
	}
	return os.Getenv("NIGHTGAUGE_ADAPTER")
}

// QueueList returns the current queue as legacy entries.
func (s *Scheduler) QueueList() []QueueEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make([]QueueEntry, len(s.queue))
	for i, item := range s.queue {
		result[i] = QueueEntry{
			Repo:        item.Repo,
			IssueNumber: item.IssueNumber,
			Priority:    item.Priority,
			Status:      item.Status,
			DropReason:  item.DropReason,
		}
	}
	return result
}

// GetState returns the full queue state with rich metadata.
func (s *Scheduler) GetState() QueueState {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := make([]QueueItem, len(s.queue))
	copy(items, s.queue)
	return QueueState{
		SchemaVersion: queueSchemaVersion,
		Status:        s.queueStatusLocked(),
		Items:         items,
		UpdatedAt:     time.Now().UTC(),
	}
}

// QueueRemoveRemoteRun takes a cancelled remote run off the queue (#2344):
// the one item carrying remoteRunID. The trigger's own item is removed while
// no dispatch has taken it; an item a dispatch has dequeued (processing) is
// left to that dispatch, which drops a cancelled remote run itself. An item
// the run was attached to (RemoteRunAttached) is the operator's own work, so
// it keeps its place, waiting or dequeued, and only loses the run id. No
// other item, whatever its repository or issue number, is touched. Reports
// whether the queue no longer carries the run.
func (s *Scheduler) QueueRemoveRemoteRun(remoteRunID string) bool {
	if remoteRunID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.queue {
		item := &s.queue[i]
		if item.RemoteRunID != remoteRunID {
			continue
		}
		if item.RemoteRunAttached {
			item.RemoteRunID = ""
			item.RemoteRunAttached = false
		} else if item.Status == "processing" {
			continue
		} else {
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			s.recalculatePositions()
		}
		s.persistQueue()
		s.emitQueueChangedUnlocked()
		return true
	}
	return false
}

// queueItemMatches reports whether a queue item is repo's issue issueNumber.
// An issue number names an issue only within one repository, so a non-empty
// repo ("owner/name", compared case-insensitively) does not match another
// repository's item with the number; an empty repo matches by number alone.
func queueItemMatches(item QueueItem, repo string, issueNumber int) bool {
	return item.IssueNumber == issueNumber && (repo == "" || strings.EqualFold(item.Repo, repo))
}

// QueueHas reports whether repo's issue issueNumber is queued, in any
// status: an item stays queued, marked processing, for the whole of its run.
// The repository is compared case-insensitively (queueItemMatches).
func (s *Scheduler) QueueHas(repo string, issueNumber int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.queue {
		if item.Status != QueueStatusDropped && queueItemMatches(item, repo, issueNumber) {
			return true
		}
	}
	return false
}

// QueueWithdrawWaiting removes the item for repo and issueNumber only while
// it still waits for a slot (pending or ready), and reports whether it did.
// An item a dispatch has taken, or one held paused, stays. It undoes an item
// added in the cloud whose acknowledgement was refused because another
// connection of the agent already took the command (#2440).
func (s *Scheduler) QueueWithdrawWaiting(repo string, issueNumber int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.queue {
		item := s.queue[i]
		if item.Repo != repo || item.IssueNumber != issueNumber {
			continue
		}
		if item.Status != "pending" && item.Status != "ready" {
			return false
		}
		s.queue = append(s.queue[:i], s.queue[i+1:]...)
		s.recalculatePositions()
		s.persistQueue()
		s.emitQueueChangedUnlocked()
		return true
	}
	return false
}

// QueueRemove removes repo's issue issueNumber from the queue. An issue number
// names an issue only within one repository, so a non-empty repo ("owner/name",
// compared case-insensitively) leaves another repository's item with the same
// number in place (#2382). An empty repo removes every item with the number,
// the form the CLI's `queue remove N` uses.
func (s *Scheduler) QueueRemove(repo string, issueNumber int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	filtered := s.queue[:0]
	for _, e := range s.queue {
		if !queueItemMatches(e, repo, issueNumber) {
			filtered = append(filtered, e)
		}
	}
	s.queue = filtered
	s.recalculatePositions()
	s.persistQueue()
	s.emitQueueChangedUnlocked()
}

// PauseDeferred adds a queue item in `paused` status with the given reason,
// or if an item with the issue number already exists, marks it paused.
// Used by the baseline-CI gate (Issue #3004) to defer dispatch when the
// referenced workflow is currently red on `main`.
//
// Idempotent: calling twice for the same issue updates the PausedReason
// without duplicating the queue entry. The entry is matched by repository and
// number (queueItemMatches): an issue number names an issue only within one
// repository, so another repository's queued item with the number is left
// alone (#2416).
func (s *Scheduler) PauseDeferred(item QueueItem, reason QueuePausedReason) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := reason
	for i := range s.queue {
		if queueItemMatches(s.queue[i], item.Repo, item.IssueNumber) {
			s.queue[i].Status = "paused"
			s.queue[i].PausedReason = &r
			s.persistQueue()
			s.emitQueueChangedUnlocked()
			return
		}
	}
	if item.Status == "" {
		item.Status = "paused"
	}
	if item.AddedAt.IsZero() {
		item.AddedAt = time.Now().UTC()
	}
	item.PausedReason = &r
	item.Position = len(s.queue) + 1
	s.queue = append(s.queue, item)
	s.persistQueue()
	s.emitQueueChangedUnlocked()
}

// ListPausedByKind returns a snapshot of queue items paused with the given
// PausedReason.Kind. Used by the daily promote sweep (Issue #3004) to find
// candidates for re-evaluation. Returns an empty slice when none match.
func (s *Scheduler) ListPausedByKind(kind string) []QueueItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []QueueItem
	for _, item := range s.queue {
		if item.Status != "paused" || item.PausedReason == nil {
			continue
		}
		if item.PausedReason.Kind != kind {
			continue
		}
		out = append(out, item)
	}
	return out
}

// ResumePaused clears the paused status from repo's queue entry for
// issueNumber (matched by queueItemMatches, #2416). Returns true when an item
// was resumed. Used by the promote command (Issue #3004) to lift a baseline-CI
// deferral when the last green-threshold runs are all success.
func (s *Scheduler) ResumePaused(repo string, issueNumber int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.queue {
		if !queueItemMatches(s.queue[i], repo, issueNumber) {
			continue
		}
		if s.queue[i].Status != "paused" {
			return false
		}
		s.queue[i].Status = "pending"
		s.queue[i].PausedReason = nil
		s.persistQueue()
		s.emitQueueChangedUnlocked()
		return true
	}
	return false
}

// QueueClear empties the queue.
func (s *Scheduler) QueueClear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = nil
	s.dequeuedBy = nil
	s.persistQueue()
	s.emitQueueChangedUnlocked()
}

// queueDrop marks an item the queue will not run as dropped, with the reason,
// and logs a line naming it (#3278). The item stays in the queue so `queue
// list` shows it; an item no longer in the queue is put back as dropped.
func (s *Scheduler) queueDrop(item QueueItem, reason string) {
	if reason == "" {
		reason = "not dispatched"
	}
	log.Printf("queue: dropped %s#%d: %s", item.Repo, item.IssueNumber, reason)
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing := s.queueItemUnlocked(item.Repo, item.IssueNumber); existing != nil {
		existing.Status = QueueStatusDropped
		existing.DropReason = reason
		existing.PausedReason = nil
	} else {
		item.Status = QueueStatusDropped
		item.DropReason = reason
		item.PausedReason = nil
		s.queue = append(s.queue, item)
	}
	s.recalculatePositions()
	s.persistQueue()
	s.emitQueueChangedUnlocked()
}

// requeueDroppedUnlocked returns a dropped item to pending: queueing an issue
// again is the operator saying "try it now". Caller must hold s.mu.
func requeueDroppedUnlocked(item *QueueItem) {
	if item.Status != QueueStatusDropped {
		return
	}
	item.Status = "pending"
	item.DropReason = ""
	item.AddedAt = time.Now().UTC()
}

// QueueHandBack names a dispatch a closing window had dequeued but not begun
// to start (#2396): QueueDropProcessing puts its item back to waiting, serving
// the platform run the dispatch served when the window let it go.
type QueueHandBack struct {
	Repo              string
	IssueNumber       int
	RemoteRunID       string
	RemoteRunAttached bool
	// Visibility raises the item's visibility (#2400): a private remote run
	// the window attached to the dispatch makes the item private.
	Visibility string
}

// QueueDropProcessing is what a window reload or close does to the queue
// (#2396). It reports how many dispatched ("processing") items it removed and
// how many it put back to waiting.
//
// The window's runs end with it and nothing else would release their marks,
// so the items those runs took are removed. The queue outlives the window, so
// everything still waiting stays for the next one: pending, ready and paused
// items, a pending re-queue of an issue whose run is ending, and the platform
// runs the waiting items carry. QueueClear, which the operator's Stop uses,
// would drop all of those.
//
// A dispatch whose run had not begun is waiting work too, so its item goes
// back to "pending" instead of being removed: each one handBack names (the
// window dequeued it and had not begun its start), with the platform run it
// served, and each one a dequeue whose answer the window never read had
// marked (its dispatch token is in unanswered).
//
// It also ends dispatch for this process: every later DequeueIndependent, and
// one already reading blockers, takes nothing (dispatchEnded).
func (s *Scheduler) QueueDropProcessing(handBack []QueueHandBack, unanswered []string) (dropped, kept int) {
	s.dispatchEnded.Store(true)
	s.mu.Lock()
	defer s.mu.Unlock()

	back := make(map[string]QueueHandBack, len(handBack))
	for _, h := range handBack {
		back[repoIssueKey(h.Repo, h.IssueNumber)] = h
	}
	unread := make(map[string]bool, len(unanswered))
	for _, token := range unanswered {
		if token != "" {
			unread[token] = true
		}
	}

	remaining := make([]QueueItem, 0, len(s.queue))
	for _, item := range s.queue {
		if item.Status != "processing" {
			remaining = append(remaining, item)
			continue
		}
		key := repoIssueKey(item.Repo, item.IssueNumber)
		token := s.dequeuedBy[key]
		delete(s.dequeuedBy, key)
		if h, ok := back[key]; ok {
			item.Status = "pending"
			item.RemoteRunID = h.RemoteRunID
			item.RemoteRunAttached = h.RemoteRunID != "" && h.RemoteRunAttached
			item.Visibility = state.RaiseVisibility(item.Visibility, h.Visibility)
			remaining = append(remaining, item)
			kept++
			continue
		}
		if unread[token] {
			item.Status = "pending"
			remaining = append(remaining, item)
			kept++
			continue
		}
		dropped++
	}
	if dropped == 0 && kept == 0 {
		return 0, 0
	}
	s.queue = remaining
	s.recalculatePositions()
	s.persistQueue()
	s.emitQueueChangedUnlocked()
	return dropped, kept
}

// DequeueIndependent removes and returns up to maxSlots items that have no
// unresolved blockers among runningIssues or items ahead in the queue.
// capForRepo returns the per-repository concurrency cap: an explicit
// repository_overrides entry (by "owner/repo" then short name), else
// maxPerRepo (concurrency.per_repo_max default).
func (s *Scheduler) capForRepo(repo string) int {
	if s.repoConcurrencyOverrides != nil {
		if v, ok := s.repoConcurrencyOverrides[repo]; ok && v > 0 {
			return v
		}
		short := repo
		if i := strings.LastIndex(repo, "/"); i >= 0 {
			short = repo[i+1:]
		}
		if v, ok := s.repoConcurrencyOverrides[short]; ok && v > 0 {
			return v
		}
	}
	if s.maxPerRepo > 0 {
		return s.maxPerRepo
	}
	return 1
}

func (s *Scheduler) DequeueIndependent(ctx context.Context, maxSlots int, running []RunningItem) []QueueItem {
	return s.DequeueIndependentFor(ctx, "", maxSlots, running)
}

// DequeueIndependentFor is DequeueIndependent for a caller that names its
// dispatch (#2396): each item this call marks processing records dispatch, so
// a window that closes before it reads the answer can hand those items back
// (QueueDropProcessing's unanswered tokens). An empty dispatch records none.
//
// Items queued while the gates ran have no verdict in the first round. When
// slots remain, the call re-runs the gates and decides them in one more round;
// any still undecided after it emit queue.changed so a later pass takes them
// (#3553).
func (s *Scheduler) DequeueIndependentFor(ctx context.Context, dispatch string, maxSlots int, running []RunningItem) []QueueItem {
	// The window this daemon serves has handed its queue back (#2396).
	if s.dispatchEnded.Load() {
		return nil
	}

	// Refresh blocker states from GitHub before acquiring the lock.
	// This ensures we don't skip items whose blockers have been closed
	// since the queue was last persisted.
	s.refreshBlockerStates(ctx)

	// The eligibility gate (#2130), decided before the lock because it may
	// read the forge. This is the one place a queued item claims a slot, so
	// every route into the queue is covered: IPC queue.add, the extension's
	// autonomous.dispatch handler, cloud queue_add, Action Center retries,
	// EnqueueEpic sub-issues and `nightgauge queue add`.
	verdicts := s.queueEligibility(ctx)
	// Pre-dispatch repo affinity (#139), decided before the lock for the same
	// reason: it reads the forge and git.
	affinity := s.queueAffinity(ctx, verdicts)
	// Items waiting on a funding decision (#4245), read before the lock because
	// it reads files. They stay pending.
	keyHeld := s.providerKeyHeldItems(s.QueuePendingItems())

	s.mu.Lock()
	// A window that closed while this dequeue read blockers has dropped or
	// handed back every dispatched item; anything marked now would never be
	// released.
	if s.dispatchEnded.Load() {
		s.mu.Unlock()
		log.Printf("queue: dequeue refused — the window this daemon serves handed its queue back (#2396)")
		return nil
	}
	dequeued, undecided := s.dequeueRoundLocked(dispatch, maxSlots, running, verdicts, affinity, keyHeld)
	s.mu.Unlock()
	if undecided == 0 || len(dequeued) >= maxSlots {
		return dequeued
	}

	// Items queued after the gate ran (#3553): decide them in this same call,
	// once, instead of leaving them for a pass nothing schedules.
	verdicts = s.queueEligibility(ctx)
	affinity = s.queueAffinity(ctx, verdicts)
	keyHeld = s.providerKeyHeldItems(s.QueuePendingItems())
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dispatchEnded.Load() {
		log.Printf("queue: second dequeue round refused — the window this daemon serves handed its queue back (#2396)")
		return dequeued
	}
	seen := append(append([]RunningItem(nil), running...), runningItemsOf(dequeued)...)
	more, undecided := s.dequeueRoundLocked(dispatch, maxSlots-len(dequeued), seen, verdicts, affinity, keyHeld)
	dequeued = append(dequeued, more...)
	if undecided > 0 {
		// Still undecided: wake the extension so a later pass takes it.
		s.emitQueueChangedUnlocked()
	}
	return dequeued
}

// runningItemsOf names items a dequeue round took, so a later round in the
// same call counts them as in flight.
func runningItemsOf(items []QueueItem) []RunningItem {
	out := make([]RunningItem, 0, len(items))
	for _, it := range items {
		out = append(out, RunningItem{Repo: it.Repo, Number: it.IssueNumber})
	}
	return out
}

// NotifyPendingWake re-emits the queue state so the extension schedules a
// fill pass for pending items (#3553). It is the wake a released pending
// reservation sends; callers must not hold the autonomous scheduler's lock.
func (s *Scheduler) NotifyPendingWake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.emitQueueChangedUnlocked()
}

// dequeueRoundLocked is one dequeue pass over s.queue against the given gate
// verdicts. It returns the items it marked processing and how many pending
// items had no verdict (queued after the gate ran). Caller must hold s.mu.
func (s *Scheduler) dequeueRoundLocked(dispatch string, maxSlots int, running []RunningItem,
	verdicts map[string]trust.Decision, affinity map[string]affinityVerdict, keyHeld map[string]string) (dequeued []QueueItem, undecided int) {

	// Issues already in flight (for the blockedBy guard) and per-repo
	// in-flight counts (for the per-repo cap). Seeded from the caller's
	// running set; both grow as we dequeue this call.
	//
	// The guard keys issues by repository and number (repoIssueKey): an
	// issue number names an issue only within one repository, and a queued
	// sub-issue's blocker can sit in another repository (#2377). A running
	// item that names no repository holds a blocker of its number in any.
	inFlight := make(map[string]bool)
	inFlightAnyRepo := make(map[int]bool)
	repoInFlight := make(map[string]int)
	for _, r := range running {
		if r.Repo == "" {
			inFlightAnyRepo[r.Number] = true
		} else {
			inFlight[repoIssueKey(r.Repo, r.Number)] = true
		}
		repoInFlight[r.Repo]++
	}

	queued := make(map[string]bool, len(s.queue))
	for _, item := range s.queue {
		queued[repoIssueKey(item.Repo, item.IssueNumber)] = true
	}

	var toRemoveIdx []int
	// pausedByLabel records that the human-only label guard below rewrote at
	// least one item's status, so the queue is persisted and re-emitted even
	// when nothing was dequeued.
	pausedByLabel := false

	for i, item := range s.queue {
		if len(dequeued) >= maxSlots {
			break
		}

		// Paused guard (Issue #3001): items paused after a terminal failure
		// are skipped over until the operator explicitly resumes them via the
		// dashboard Retry / Skip / Discard actions or ResumePausedItems().
		if item.Status == "paused" {
			// An item held only because no writer had vouched for it is
			// released once one has (#2130): applying pipeline:approved is the
			// whole approval, with no second step in the queue.
			if item.PausedReason != nil && item.PausedReason.Kind == pausedRepoAffinity {
				if v, ok := affinity[repoIssueKey(item.Repo, item.IssueNumber)]; ok && !v.Refused() {
					log.Printf("DequeueIndependent: releasing #%d — repo affinity now dispatches (%s)", item.IssueNumber, v.Reason)
					s.queue[i].Status = "pending"
					s.queue[i].PausedReason = nil
					pausedByLabel = true
				}
			}
			if item.PausedReason != nil && item.PausedReason.Kind == pausedNotVouchedFor {
				if d, ok := verdicts[repoIssueKey(item.Repo, item.IssueNumber)]; ok && d.Eligible {
					log.Printf("DequeueIndependent: releasing #%d — now vouched for (%s)", item.IssueNumber, d.Via)
					s.queue[i].Status = "pending"
					s.queue[i].PausedReason = nil
					pausedByLabel = true
				}
			}
			continue
		}

		// Processing guard (Issue #232): items already dispatched are kept in
		// s.queue (see below — they are no longer spliced out) so their
		// in-flight state is visible to queueStatusLocked() and cloud sync.
		// Skip them here so a later DequeueIndependent call doesn't
		// re-dispatch a run that is already executing.
		if item.Status == "processing" || item.Status == QueueStatusDropped {
			continue
		}

		// #4245: the repository waits on a funding decision. The item stays
		// pending; CheckProviderKeyHolds wakes a dequeue on release.
		if why := keyHeld[repoIssueKey(item.Repo, item.IssueNumber)]; why != "" {
			log.Printf("DequeueIndependent: holding %s#%d — %s", item.Repo, item.IssueNumber, why)
			continue
		}

		// Human-only label guard (#1146): exclude_labels was enforced only on
		// the two enqueue routes (the autonomous candidate loop in
		// autonomous.go, and EnqueueEpic below), so any item that reached the
		// queue by another route — dashboard trigger, epic drag, manual "Add
		// to Queue", retry, a remote command, or `queue.add` over IPC — was
		// dispatched regardless of its labels. This is the chokepoint where a
		// slot is actually claimed, so the guard here catches every route.
		//
		// The item is paused rather than removed: an operator put it in the
		// queue on purpose and silently discarding it would hide both the item
		// and the reason. Pausing keeps the row visible with a machine-readable
		// PausedReason, reuses the existing operator affordances (Retry / Skip /
		// Discard), and — because the paused guard above short-circuits before
		// this one — the skip is logged exactly once instead of every cycle.
		//
		// A label list known to be incomplete cannot clear this guard (#998):
		// the excluded label may be exactly the one that did not fit the page.
		// Held with its own reason so the operator sees the cause, not a
		// spurious "no excluded label" pass.
		if item.LabelsTruncated {
			log.Printf("DequeueIndependent: holding #%d — its label list is truncated (%d visible), so the human-only label guard cannot be evaluated", item.IssueNumber, len(item.Labels))
			s.queue[i].Status = "paused"
			s.queue[i].PausedReason = &QueuePausedReason{
				Kind:    "labels_truncated",
				Summary: fmt.Sprintf("label list truncated at %d labels; human-only label guard (autonomous.exclude_labels) cannot be evaluated", len(item.Labels)),
			}
			pausedByLabel = true
			continue
		}
		d, decided := verdicts[repoIssueKey(item.Repo, item.IssueNumber)]
		if !decided {
			// Queued after the gate ran: the caller's next round decides it.
			undecided++
			continue
		}
		if !d.Eligible {
			log.Printf("DequeueIndependent: holding #%d — %s", item.IssueNumber, d.Reason)
			s.queue[i].Status = "paused"
			s.queue[i].PausedReason = &QueuePausedReason{Kind: pausedNotVouchedFor, Summary: d.Reason}
			pausedByLabel = true
			continue
		}
		if v, ok := affinity[repoIssueKey(item.Repo, item.IssueNumber)]; ok && v.Refused() {
			log.Printf("DequeueIndependent: holding #%d — %s", item.IssueNumber, v.Reason)
			s.queue[i].Status = "paused"
			s.queue[i].PausedReason = &QueuePausedReason{Kind: pausedRepoAffinity, Summary: v.Reason}
			pausedByLabel = true
			continue
		}
		if label, excluded := excludedLabelMatch(item.Labels, resolvedExcludeLabels(s.excludeLabels)); excluded {
			log.Printf("DequeueIndependent: skipping #%d — carries human-only label %q (autonomous.exclude_labels)", item.IssueNumber, label)
			s.queue[i].Status = "paused"
			s.queue[i].PausedReason = &QueuePausedReason{
				Kind:    "excluded_label",
				Label:   label,
				Summary: fmt.Sprintf("carries human-only label %q (autonomous.exclude_labels)", label),
			}
			pausedByLabel = true
			continue
		}

		// blockedBy guard: skip if blocked by any OPEN issue that is running,
		// dequeued, still in queue, or ended a partial-delivery no-op (#3487)
		if len(item.BlockedBy) > 0 {
			blocked := false
			for _, b := range item.BlockedBy {
				if !strings.EqualFold(b.State, "OPEN") {
					continue
				}
				key := queueBlockerKey(item.Repo, b)
				if inFlight[key] || queued[key] || inFlightAnyRepo[b.Number] || s.noOpBlockers[key] {
					blocked = true
					break
				}
			}
			if blocked {
				continue
			}
		}

		// Per-repo concurrency cap: never dispatch more than capForRepo(repo)
		// issues from a single repository at once (concurrency.per_repo_max /
		// repository_overrides). The workspace ceiling (maxSlots) still bounds
		// the total across all repos. This is the guard the IPC dispatch path
		// previously lacked — two same-repo issues could run under the global
		// cap alone. An empty repo is "unknown" and not grouped (production
		// queue items always carry a repo).
		if item.Repo != "" && repoInFlight[item.Repo] >= s.capForRepo(item.Repo) {
			continue
		}

		// NOTE: epicOrder guard was removed here. It blocked items when ANY
		// sibling with lower epicOrder was still queued, regardless of actual
		// dependencies. For non-linear dependency graphs (e.g., #2058 depends
		// only on #2053 but has epicOrder=5), this caused the pipeline to stall
		// after the first sub-issue completed. The blockedBy guard above already
		// handles real intra-epic ordering via GitHub's blockedBy relationships.

		item.Status = "processing"
		dequeued = append(dequeued, item)
		// A no-op issue dispatched again is in flight, which the guard sees:
		// its hold has nothing left to do (#3487).
		delete(s.noOpBlockers, repoIssueKey(item.Repo, item.IssueNumber))
		inFlight[repoIssueKey(item.Repo, item.IssueNumber)] = true
		repoInFlight[item.Repo]++
		toRemoveIdx = append(toRemoveIdx, i)
	}

	// Mark dequeued items as "processing" in place instead of splicing them
	// out (Issue #232). This keeps in-flight items visible in s.queue so
	// queueStatusLocked() and cloud sync can report "processing" instead of
	// "idle" while a fleet is running. completeQueueItemLocked removes them
	// once the pipeline reaches a terminal state.
	for _, idx := range toRemoveIdx {
		s.queue[idx].Status = "processing"
		if dispatch != "" {
			if s.dequeuedBy == nil {
				s.dequeuedBy = make(map[string]string)
			}
			s.dequeuedBy[repoIssueKey(s.queue[idx].Repo, s.queue[idx].IssueNumber)] = dispatch
		}
	}

	if len(dequeued) > 0 || pausedByLabel {
		s.recalculatePositions()
		s.persistQueue()
		s.emitQueueChangedUnlocked()
	}

	return dequeued, undecided
}

// HoldNoOpSuccessors keeps the queued issues that repo's issueNumber blocks
// from dispatching while it stays open after a partial-delivery no-op (#3487).
// Items it does not block still fill the freed slot.
func (s *Scheduler) HoldNoOpSuccessors(repo string, issueNumber int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.noOpBlockers == nil {
		s.noOpBlockers = make(map[string]bool)
	}
	s.noOpBlockers[repoIssueKey(repo, issueNumber)] = true
}

// ReleaseNoOpBlocker drops the hold HoldNoOpSuccessors placed for repo's
// issueNumber once that issue is closed, and marks it CLOSED on every queued
// item it blocks, so the next dequeue dispatches them without waiting for a
// forge read (#3487). The no-op card's close calls it; a close by hand is
// released by refreshBlockerStates instead.
func (s *Scheduler) ReleaseNoOpBlocker(repo string, issueNumber int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := repoIssueKey(repo, issueNumber)
	delete(s.noOpBlockers, key)
	changed := false
	for i := range s.queue {
		for j, b := range s.queue[i].BlockedBy {
			if queueBlockerKey(s.queue[i].Repo, b) == key && strings.EqualFold(b.State, "OPEN") {
				s.queue[i].BlockedBy[j].State = "CLOSED"
				changed = true
			}
		}
	}
	if changed {
		s.persistQueue()
		s.emitQueueChangedUnlocked()
	}
}

// completeQueueItemLocked removes the matching "processing" queue item
// (repo + issue number) once its pipeline run reaches a terminal state
// (Issue #232). No-op when no such item exists — runs dispatched via the
// autonomous board-scan path (RunPipelineForItem -> dispatchItem ->
// runPipeline) never touch s.queue, so this only matters for items that came
// through DequeueIndependent. Caller must hold s.mu.
func (s *Scheduler) completeQueueItemLocked(repo string, issueNumber int) {
	for i, item := range s.queue {
		if item.Status != "processing" || item.IssueNumber != issueNumber || item.Repo != repo {
			continue
		}
		delete(s.dequeuedBy, repoIssueKey(repo, issueNumber))
		s.queue = append(s.queue[:i], s.queue[i+1:]...)
		s.recalculatePositions()
		s.persistQueue()
		s.emitQueueChangedUnlocked()
		return
	}
}

// CompleteQueueItem is the exported, lock-acquiring wrapper around
// completeQueueItemLocked. Called from runPipeline's terminal defer on every
// exit path (success, failure, cancellation) so a dequeued item never lingers
// in the queue as "processing" after its run ends. (Issue #232)
func (s *Scheduler) CompleteQueueItem(repo string, issueNumber int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.completeQueueItemLocked(repo, issueNumber)
}

// ReleaseHeldQueueItem returns a dequeued item to pending when its run was held
// for a funding decision (#4245), with its pin, visibility and open PR, so the
// queue runs it again once the hold ends. The held run already ended under its
// own identity, so the item drops its run ids and the next run mints one. An
// item queued again for the issue meanwhile takes its place.
func (s *Scheduler) ReleaseHeldQueueItem(repo string, issueNumber int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := -1
	for i, item := range s.queue {
		if item.IssueNumber != issueNumber || item.Repo != repo {
			continue
		}
		switch item.Status {
		case "processing":
			at = i
		case "pending", "ready", "paused":
			s.completeQueueItemLocked(repo, issueNumber)
			return
		}
	}
	if at < 0 {
		return
	}
	delete(s.dequeuedBy, repoIssueKey(repo, issueNumber))
	item := &s.queue[at]
	item.Status = "pending"
	item.RunID, item.RemoteRunID, item.RemoteRunAttached = "", "", false
	item.FundingHeld = true
	s.persistQueue()
	s.emitQueueChangedUnlocked() // the answer may have landed already
}

// ExcludeLabels returns the resolved set of human-only labels (#317) this
// scheduler refuses to enqueue — the same list EnqueueEpic filters sub-issues
// against. Exported so callers with their own single-issue enqueue path
// (e.g. the `queue add` CLI command) can apply the identical check before
// calling QueueAdd directly.
func (s *Scheduler) ExcludeLabels() []string {
	// Resolve through the single default (#1146): a Scheduler may be built
	// without a config-supplied list, and every caller — the CLI `queue add`,
	// the IPC `queue.add` door check, and the DequeueIndependent backstop —
	// must see the same set rather than an empty one that disables the guard.
	return resolvedExcludeLabels(s.excludeLabels)
}

// EnqueueEpic fetches sub-issues from GitHub and enqueues them with epicOrder.
//
// When eligibleSubIssues is non-empty, only the sub-issues it names, by
// repository and number, are enqueued (an empty IssueRef.Repo names the epic's
// own repository). This is the drag-to-queue path where TypeScript has
// already filtered out Backlog/in-review sub-issues and ones with an open PR.
// Pass nil or an empty slice for the unfiltered autonomous path (the set of
// open sub-issues that isn't CLOSED is enqueued as before).
// @see Issue #2992 — epic drag filter.
//
// Each sub-issue it would enqueue is read for its blocker list first, and a
// read that fails, at all or part way through the list, fails the call with
// nothing enqueued.
//
// visibility is state.VisibilityPrivate when the member queuing the epic
// chose private (#2400): every sub-issue item is private, and one already
// waiting is raised. "" (team) otherwise.
func (s *Scheduler) EnqueueEpic(ctx context.Context, owner, repo string, epicNumber int, title string, labels []string, eligibleSubIssues []IssueRef, visibility string) error {
	fullRepo := owner + "/" + repo
	log.Printf("EnqueueEpic: fetching epic #%d from %s", epicNumber, fullRepo)
	// Resolve a client scoped to the epic's repo so private cross-repo epics use
	// that repo's configured identity instead of the scheduler's startup client
	// (which is tied to the primary repo's config). See #3700.
	//
	// The queue items are built from the epic's sub-issue list and blocker
	// list and each sub-issue's blocker list, so those are the lists read
	// whole; a blocking list, on the epic or on a sub-issue, is never read.
	issueSvc := s.issueServiceFor(ctx, owner, repo)
	issue, err := issueSvc.GetIssueWithRelations(ctx, owner, repo, epicNumber, gh.RelationSubIssues|gh.RelationBlockedBy)
	if err != nil {
		return fmt.Errorf("get epic #%d: %w", epicNumber, err)
	}
	log.Printf("EnqueueEpic: epic #%d has %d sub-issues, title=%q", epicNumber, len(issue.SubIssues), issue.Title)

	// Build the eligible-sub-issue set when a whitelist was supplied. It is
	// keyed by repository and number: an epic's sub-issues can share a number
	// across repositories, and a bare number admitted both (#2382).
	var eligibleSet map[string]struct{}
	if len(eligibleSubIssues) > 0 {
		eligibleSet = make(map[string]struct{}, len(eligibleSubIssues))
		for _, ref := range eligibleSubIssues {
			refRepo := ref.Repo
			if refRepo == "" {
				refRepo = fullRepo
			}
			eligibleSet[repoIssueKey(refRepo, ref.Number)] = struct{}{}
		}
		log.Printf("EnqueueEpic: filter active — eligible=%d, total=%d", len(eligibleSet), len(issue.SubIssues))
	}

	// Choose the sub-issues to enqueue before reading any of them. One that
	// is closed, outside the caller's whitelist, or human-only is never
	// enqueued, so a failed read of it must not fail the rest.
	var toEnqueue []types.SubIssueRef
	for _, si := range issue.SubIssues {
		// Skip closed sub-issues — no point queuing work that's already done.
		if strings.EqualFold(si.State, "CLOSED") {
			continue
		}
		// Apply the caller-provided whitelist (drag path). A nil/empty set
		// means no filter — autonomous path keeps its existing behaviour.
		if eligibleSet != nil {
			siRepo := fullRepo
			if si.Repo != "" {
				siRepo = si.Repo
			}
			if _, ok := eligibleSet[repoIssueKey(siRepo, si.Number)]; !ok {
				log.Printf("EnqueueEpic: skipping sub-issue %s#%d — not in eligible set", siRepo, si.Number)
				continue
			}
		}
		// Skip sub-issues carrying a human-only label (autonomous.exclude_labels,
		// default ["owner-action"]) — mirrors the autonomous candidate loop's
		// exclusion (autonomous.go) so epic expansion can't route a human-only
		// sub-issue into the pipeline either. Issue #317.
		if label, excluded := excludedLabelMatch(si.Labels, s.excludeLabels); excluded {
			log.Printf("EnqueueEpic: skipping sub-issue #%d — carries human-only label %q (autonomous.exclude_labels)", si.Number, label)
			continue
		}
		toEnqueue = append(toEnqueue, si)
	}

	// Fetch per-sub-issue blockedBy relationships before taking the lock.
	// The epic query only returns lightweight SubIssueRef (no blocking data),
	// so each sub-issue is read for its own blocker list, and only that list.
	//
	// Keyed by the sub-issue's repository and number: an epic's sub-issues can
	// share a number across repositories, and keyed by number the second one
	// read replaced the first one's blockers (#2377).
	subIssueBlockedBy := make(map[string][]types.BlockingRef, len(toEnqueue))
	for _, si := range toEnqueue {
		// Determine owner/repo for this sub-issue (may differ in cross-repo epics)
		siOwner, siRepo := owner, repo
		if si.Repo != "" && si.Repo != fullRepo {
			parts := strings.SplitN(si.Repo, "/", 2)
			if len(parts) == 2 {
				siOwner, siRepo = parts[0], parts[1]
			}
		}
		// Resolve per sub-issue repo — a cross-repo sub-issue may need a
		// different configured identity than the epic's repo (#3700). The
		// resolver caches clients, so same-repo sub-issues reuse one client.
		siIssue, err := s.issueServiceFor(ctx, siOwner, siRepo).GetIssueWithRelations(ctx, siOwner, siRepo, si.Number, gh.RelationBlockedBy)
		if err != nil {
			// Enqueued without its blockers, or without the ones past the
			// part of the list that was read, the sub-issue would be
			// dispatched by DequeueIndependent while one is still open.
			return fmt.Errorf("enqueue epic #%d: blockers of sub-issue %s/%s#%d: %w", epicNumber, siOwner, siRepo, si.Number, err)
		}
		subIssueBlockedBy[repoIssueKey(siOwner+"/"+siRepo, si.Number)] = siIssue.BlockedBy
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	epicOrder := 0
	for _, si := range toEnqueue {
		// Use the sub-issue's own repo if it differs from the epic's repo
		// (cross-repo epics). Without this, all sub-issues are routed to the
		// epic's repo, causing pipeline runs in the wrong repository.
		subIssueRepo := fullRepo
		if si.Repo != "" {
			subIssueRepo = si.Repo
		}
		order := epicOrder
		item := QueueItem{
			Repo:        subIssueRepo,
			IssueNumber: si.Number,
			Title:       si.Title,
			Status:      "pending",
			Labels:      labels,
			EpicOrder:   &order,
			EpicNumber:  &epicNumber,
			EpicRepo:    fullRepo,
			IsBatch:     true,
			AddedAt:     time.Now().UTC(),
			// A private epic's sub-issues each run private (#2400).
			Visibility: state.RaiseVisibility("", visibility),
		}
		// Epic-level blockers apply to all sub-issues. Each keeps its own
		// repository: copied as a bare number onto a sub-issue in another
		// repository, it was re-read and matched there as that repository's
		// issue with the same number.
		for _, b := range issue.BlockedBy {
			item.BlockedBy = append(item.BlockedBy, queueBlockingRef(b, fullRepo))
		}
		// Sub-issue-level blockers (e.g., #1335 blockedBy #1336 within the epic)
		for _, b := range subIssueBlockedBy[repoIssueKey(subIssueRepo, si.Number)] {
			item.BlockedBy = append(item.BlockedBy, queueBlockingRef(b, subIssueRepo))
		}
		// Skip if already in queue (e.g., re-enqueued individually after a
		// prior failure). Without this, the same issue can be dequeued into
		// multiple concurrent slots — causing duplicate runs.
		if existing := s.queueItemUnlocked(subIssueRepo, si.Number); existing != nil {
			existing.Visibility = state.RaiseVisibility(existing.Visibility, visibility)
			log.Printf("EnqueueEpic: skipping sub-issue #%d — already in queue", si.Number)
			epicOrder++
			continue
		}
		item.Position = len(s.queue) + 1
		s.queue = append(s.queue, item)
		epicOrder++
	}

	log.Printf("EnqueueEpic: added %d open sub-issues to queue (total queue: %d)", epicOrder, len(s.queue))
	s.persistQueue()
	s.emitQueueChangedUnlocked()
	return nil
}

// queueBlockingRef is the queue's record of blocker b of an issue in
// ownerRepo, the repository b's number is read in when b names none.
func queueBlockingRef(b types.BlockingRef, ownerRepo string) QueueBlockingRef {
	repo := b.Repo
	if repo == "" {
		repo = ownerRepo
	}
	return QueueBlockingRef{Number: b.Number, Title: b.Title, State: b.State, Repo: repo}
}

// OnQueueChanged sets a callback for queue state changes.
func (s *Scheduler) OnQueueChanged(fn func(QueueState)) {
	s.onQueueChanged = fn
}

// persistQueue writes the current queue to disk atomically.
// Must be called with s.mu held.
func (s *Scheduler) persistQueue() {
	if s.workspaceRoot == "" || s.ephemeralQueue {
		return
	}
	st := QueueState{
		SchemaVersion: queueSchemaVersion,
		Status:        s.queueStatusLocked(),
		Items:         s.queue,
		UpdatedAt:     time.Now().UTC(),
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		log.Printf("queue: failed to marshal state: %v", err)
		return
	}
	// The queue is this checkout's (ADR-024 § 7): one scheduler per checkout,
	// so the file is an unkeyed singleton in CHECKOUT, never in CLONE where a
	// linked worktree's scheduler would overwrite it.
	if _, err := layout.WriteCheckoutFile(s.workspaceRoot, layout.CheckoutQueueState, bytes.NewReader(data)); err != nil {
		log.Printf("queue: failed to write queue state: %v", err)
		return
	}

	// Mirror the snapshot to the platform so the web dashboard shows live
	// queued/working items. Fire-and-forget — never blocks the scheduler.
	s.syncQueueToCloudLocked()
}

// syncQueueToCloudLocked pushes the current queue snapshot to the platform.
// Must be called with s.mu held (it reads s.queue). No-op when telemetry is
// disabled or unconfigured. The telemetry service stamps the machine id and
// origin and pushes in a goroutine, so this returns immediately.
func (s *Scheduler) syncQueueToCloudLocked() {
	if s.telemetrySvc == nil || !s.telemetryEnabled {
		return
	}
	items := make([]platform.QueueSyncItem, 0, len(s.queue))
	for _, it := range s.queue {
		status := queueStatusToPlatform(it.Status)
		if status == "" {
			continue // terminal/unsyncable — keep it out of the live snapshot
		}
		priority := it.RequestedPriority
		if priority == "" {
			priority = queuePriorityFromLabels(it.Labels)
		}
		items = append(items, platform.QueueSyncItem{
			IssueNumber:  it.IssueNumber,
			Position:     it.Position,
			Priority:     priority,
			Status:       status,
			RepoFullName: it.Repo,
			Title:        it.Title,
			// A private item's run is its creator's alone on the hosted
			// service (#2400); a team item omits the field.
			Visibility: state.RaiseVisibility("", it.Visibility),
		})
	}
	s.telemetrySvc.SyncQueue(context.Background(), items)
}

// queueStatusToPlatform maps a local queue item status to the platform's queue
// status enum (pending|processing). Returns "" for terminal/unsyncable states
// (completed, failed, unknown) so finished items don't linger in the live cloud
// snapshot. "paused" maps to pending — it is still waiting in the queue.
func queueStatusToPlatform(status string) string {
	switch status {
	case "processing":
		return "processing"
	case "pending", "ready", "paused":
		return "pending"
	default:
		return ""
	}
}

// queuePriorityFromLabels derives the platform priority enum from issue labels
// (priority:critical|high|medium|low), mirroring the board's priorityFromLabels.
// Defaults to "medium" when no priority label is present.
func queuePriorityFromLabels(labels []string) string {
	for _, l := range labels {
		switch l {
		case "priority:critical":
			return "critical"
		case "priority:high":
			return "high"
		case "priority:medium":
			return "medium"
		case "priority:low":
			return "low"
		}
	}
	return "medium"
}

// loadQueue reads queue state from disk on startup.
//
// On startup it also runs the orchestrator-crash recovery synthesizer (Issue
// #3001): if a current-run.json sidecar is present, the previous orchestrator
// process died mid-stage. The synthesizer writes a terminal-failure RunRecord
// (failure_category: orchestrator_crash) to the daily JSONL and pauses any
// remaining queued items so the operator can investigate.
func (s *Scheduler) loadQueue() {
	if s.workspaceRoot == "" {
		return
	}
	p := checkoutStatePath(s.workspaceRoot, layout.CheckoutQueueState)
	data, err := os.ReadFile(p)
	switch {
	case os.IsNotExist(err):
		// Queue file missing — proceed to recovery scan with empty queue.
	case err != nil:
		log.Printf("queue: failed to read queue state: %v", err)
		return
	default:
		var st QueueState
		if err := json.Unmarshal(data, &st); err != nil {
			log.Printf("queue: failed to parse queue state: %v", err)
			return
		}
		s.mu.Lock()
		s.queue = st.Items
		s.mu.Unlock()
		log.Printf("queue: loaded %d items from disk (schema %s)", len(st.Items), st.SchemaVersion)
	}

	s.recoverOrchestratorCrash()
	// CONSTRUCTION REMOVES NO WORKTREE, CONTAINER, VOLUME OR BRANCH — and it
	// never touches a LIVE run's state (#403, then #410 for the half #403
	// missed). loadQueue runs from NewScheduler, and getQueueScheduler builds a
	// Scheduler for `queue add|list|run|remove|clear` and the
	// deps-gate/baseline-gate promote commands, so anything destructive here runs
	// as a side effect of being constructed, on behalf of a process that can see
	// no other process's in-flight runs.
	//
	// #403 removed the merged-worktree sweep from this line and left
	// reconcileOrphanedComposeProjects sitting right beside it, which made
	// `queue list` — a printf loop — run `docker compose down -v
	// --remove-orphans` plus image removal against every `issue-NNN` stack whose
	// worktree it could not see. Its protection was the same
	// activeWorktreeIssues scan the worktree sweep had, and had exactly the same
	// blind spot: a live run whose worktree is registered in a root this process
	// does not scan reads as orphaned, and `down -v` destroys named volumes
	// nothing recovers.
	//
	// Both reconciles now have ONE production caller each, the autonomous
	// reconcile cycle, because that is the only process holding an authoritative
	// in-flight set (as.state.Running) for the runs whose state it is about to
	// destroy. See runMergedWorktreeSweep and
	// (*AutonomousScheduler).sweepOrphanedComposeProjects.
	//
	// WHAT CONSTRUCTION STILL WRITES, named rather than implied by a banner:
	// recoverOrchestratorCrashAt synthesizes a terminal-failure RunRecord into
	// the daily JSONL, pauses and persists queue-state.json, and unlinks
	// the checkout's current-run.json (`.git/nightgauge-worktree/`). That is bookkeeping about a run
	// whose process is GONE — the gate is runstate.ProcessAlive on the pid the
	// sidecar carries, so a live run is left entirely alone: no record, no pause,
	// no unlink. Writing a crash record for a dead orchestrator is not the same
	// act as deleting live state, and the sidecar is the TypeScript side's index
	// into a run, so removing one belonging to a live run would have been the
	// same class of construction side effect #403/#410 exist to end.
}

// reconcileOrphanedComposeProjects tears down per-issue docker compose stacks
// (`issue-NNN`) whose run is gone, so a crash that bypassed CleanupWorktree
// cannot leave containers, volumes, networks, or images squatting host ports
// across pipeline runs. Soft-fail: errors are logged and teardown continues for
// the remaining projects. See Issue #3050.
//
// inFlight and determined are PARAMETERS, not something this function resolves
// (#410). It used to ride NewScheduler → loadQueue and compute its own
// protection from s.activeWorktreeIssues(), which is a worktree scan of the
// roots THIS process knows about — so `queue list` ran `docker compose down -v`
// against a fleet it could not see. The caller must now state whose in-flight
// set this is; the one production caller is
// (*AutonomousScheduler).sweepOrphanedComposeProjects, which unions
// as.state.Running (authoritative for the runs it dispatched) with the
// active-worktree scan.
//
// determined=false means the caller could not READ one of its in-flight
// sources. Every project would then be torn down with `down -v
// --remove-orphans` on the strength of a set nobody obtained. Doing nothing
// leaves stale containers squatting ports, which a later cycle fixes; guessing
// destroys a live run's named volumes, which nothing recovers.
//
// roots bounds the CANDIDATES (#442). `docker compose ls` is host-global and the
// in-flight set is scoped to the roots the caller scanned, so a live run outside
// those roots is protected by nothing in inFlight. A project whose compose
// ConfigFiles do not resolve inside a root is therefore not a candidate at all —
// it is skipped and the skip is logged, because the skip is the only evidence
// that the pass was narrower than `compose ls` makes it look. The same roots
// slice that built inFlight must be passed here; see composeProjectWithinRoots
// for the containment rule.
//
// ctx is the CALLER's context, not a fresh Background (#410). The pass now runs
// inside the autonomous cycle, so an orchestrator shutdown must cancel it rather
// than wait on docker; the 60s budget is derived from the cycle context and
// remains a soft cap on the whole fan-out.
func (s *Scheduler) reconcileOrphanedComposeProjects(ctx context.Context, inFlight map[int]bool, determined bool, roots []string) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	lister := s.composeLister
	if lister == nil {
		lister = dockercompose.ListIssueProjects
	}
	teardown := s.composeTeardown
	if teardown == nil {
		teardown = dockercompose.TeardownProject
	}

	projects, err := lister(ctx)
	if err != nil {
		log.Printf("compose-reconcile: list compose projects failed: %v", err)
		return
	}
	if len(projects) == 0 {
		return
	}
	if !determined {
		log.Printf("compose-reconcile: WARN the in-flight set is undetermined (the caller could not read one of its sources) — skipping teardown of %d compose project(s) rather than risk destroying a live run's volumes", len(projects))
		return
	}
	for _, p := range projects {
		if inside, reason := composeProjectWithinRoots(p.ConfigFiles, roots); !inside {
			log.Printf("compose-reconcile: skipped %s: %s", p.Name, reason)
			continue
		}
		if inFlight[p.IssueNumber] {
			continue
		}
		// "no run in flight", not "no matching worktree" (#410): the protecting
		// set is now a union, and a worktree is only half of it. A log naming a
		// check that is no longer the one performed is the same defect as the
		// sweep's "content already on <base>" line for a door that compared
		// nothing.
		log.Printf("compose-reconcile: tearing down orphaned compose project %s (no run in flight for #%d)",
			p.Name, p.IssueNumber)
		if _, err := teardown(ctx, p.Name, dockercompose.TeardownOptions{
			RemoveImages: true,
		}); err != nil {
			log.Printf("compose-reconcile: teardown of %s failed: %v", p.Name, err)
		}
	}
}

// activeWorktreeIssuesFor returns the issue numbers held by an active worktree
// across a CALLER-SUPPLIED root set, plus whether that answer is DETERMINED. The
// scan itself lives in execution.ActiveWorktreeIssues — the one implementation
// shared with `doctor` and `cleanup` (#323); the scheduler's only distinct
// contribution is knowing which roots to scan.
//
// determined=false means "I could not find out", which is not the same as "no
// worktrees exist", and the difference decides whether a destructive caller may
// act. See execution.ActiveWorktreeIssues for why (#296).
//
// The roots are a PARAMETER and there is deliberately no self-resolving variant:
// a destructive caller resolves repoScanRoots() ONCE and passes the same slice
// here and to the pass it protects, so the `determined` bit describes exactly the
// roots that are then acted on. Resolving twice is not equivalent — the resolver
// is a live callback over workspace registration, so a repo added or dropped
// between the two calls yields a verdict about a root set that was never swept.
func (s *Scheduler) activeWorktreeIssuesFor(roots []string) (map[int]bool, bool) {
	return execution.ActiveWorktreeIssues(roots)
}

// repoScanRoots returns every filesystem root a workspace-wide reconcile must
// inspect: the scheduler's launch root plus every repo registered with the
// roots resolver. Since #229 a run's on-disk state (current-run.json sidecar,
// worktrees) is rooted at its TARGET repo, so a cross-repo run leaves state
// outside the launch root — scanning only the launch root would miss it
// (mirrors the IPC pipelineStateScanRoots fix, #218). Deduplicated: the primary
// repo is typically both the launch root and a registered path, and each run's
// state lives under exactly one root, so there is no duplicate reconciliation.
// A nil resolver returns only the launch root (#239); CLI/auto mode wires one
// from the workspace repo registry (#882).
func (s *Scheduler) repoScanRoots() []string {
	seen := make(map[string]bool)
	var roots []string
	add := func(root string) {
		if root == "" || seen[root] {
			return
		}
		seen[root] = true
		roots = append(roots, root)
	}
	add(s.workspaceRoot)
	if s.repoRootsResolver != nil {
		for _, p := range s.repoRootsResolver() {
			add(p)
		}
	}
	return roots
}

// recoverOrchestratorCrash synthesizes a terminal-failure RunRecord from any
// stale current-run.json sidecar across every registered repo root and pauses
// the queue. Safe to call when no sidecar exists. (Issue #3001 ADR-003, #239)
func (s *Scheduler) recoverOrchestratorCrash() {
	now := time.Now().UTC()
	for _, root := range s.repoScanRoots() {
		s.recoverOrchestratorCrashAt(root, now)
	}
}

// recoverOrchestratorCrashAt reconciles a single repo root's sidecar. The
// synthesized crash record is written to the SAME root the sidecar lives under
// — the run's target repo in a multi-repo workspace — so the daily JSONL stays
// with the rest of that run's on-disk state (#229), matching where a normal run
// records history via runRoot.
//
// Guards, in order:
//
//  1. LIVENESS. A sidecar is not evidence of a crash — it is evidence of a RUN,
//     and it is present for the entire life of a healthy one. The recorded pid is
//     the orchestrator's own (writeCurrentRunSidecar stamps os.Getpid() at stage
//     start), so `runstate.ProcessAlive` distinguishes the two cases with the
//     tree's one liveness probe (#341). Without this check, constructing a
//     Scheduler in a second terminal — `nightgauge queue list`, a printf loop —
//     destroyed the live run's sidecar (the TypeScript side's INDEX into that
//     run), invented a terminal-failure record for a run that was still
//     executing, and paused the queue. That is the construction side effect
//     #403/#410 exist to end, one noun outside the banner's list (#410).
//  2. Clock sanity: only synthesizes when the sidecar's StartedAt is in the past
//     (defense against clock skew or stale workspace moves).
func (s *Scheduler) recoverOrchestratorCrashAt(root string, now time.Time) {
	sc, err := readCurrentRunSidecar(root)
	if err != nil {
		log.Printf("recovery: failed to read current-run sidecar at %s: %v", root, err)
		return
	}
	if sc == nil {
		return
	}
	if runstate.ProcessAlive(sc.PID) {
		log.Printf("recovery: current-run sidecar at %s names LIVE pid %d (#%d, stage=%s, run_id=%s) — that run is still executing; no crash record, no queue pause, no sidecar removal",
			root, sc.PID, sc.IssueNumber, sc.Stage, sc.RunID)
		return
	}
	if !sc.StartedAt.Before(now) {
		log.Printf("recovery: sidecar StartedAt %s is in the future — skipping (likely clock skew)",
			sc.StartedAt)
		removeCurrentRunSidecar(root)
		return
	}
	rec := SynthesizeOrchestratorCrashRecord(*sc, now)
	hw := state.NewHistoryWriter(root)
	// pipeline.logs.history_retention_days drives the prune pass
	// appendAndIndex runs on every write below (#674).
	if cfg, cfgErr := config.Load(root); cfgErr == nil && cfg != nil {
		hw.SetRetentionDays(cfg.Pipeline.ResolveHistoryRetentionDays())
	}
	if writeErr := hw.WriteRecord(rec); writeErr != nil {
		log.Printf("recovery: failed to write synthesized crash record for #%d: %v",
			sc.IssueNumber, writeErr)
	} else {
		log.Printf("recovery: synthesized terminal-failure RunRecord for #%d (orchestrator_crash, stage=%s) from %s",
			sc.IssueNumber, sc.Stage, root)
	}

	// Pause downstream queued items so they don't dispatch before the
	// operator decides what to do with the crashed run.
	reason := QueuePausedReason{
		Kind:        "upstream_failure",
		FailedRunID: FailedRunID(sc.IssueNumber, sc.StartedAt),
		Summary:     fmt.Sprintf("orchestrator crash mid-stage %s", sc.Stage),
	}
	s.mu.Lock()
	paused := s.pauseQueuedItemsUnlocked(reason)
	if paused > 0 {
		s.persistQueue()
	}
	s.mu.Unlock()
	if paused > 0 {
		log.Printf("recovery: paused %d queued item(s) after orchestrator crash (run_id=%s)",
			paused, reason.FailedRunID)
	}

	removeCurrentRunSidecar(root)
}

// queueStatusLocked returns the queue status. Must be called with s.mu held.
//
// Per ADR-005 (Issue #3001), the top-level "paused" status is *derived* from
// per-item state — true iff any item carries Status="paused". This keeps the
// two paused semantics (queue-level vs item-level) reconciled.
func (s *Scheduler) queueStatusLocked() string {
	if len(s.queue) == 0 {
		return "idle"
	}
	// Precedence (Issue #232): processing > paused > waiting > idle. A
	// dispatched item stays in s.queue with Status == "processing" instead
	// of being spliced out, so its presence must outrank "paused"/"waiting"
	// — otherwise a running fleet still reads as idle/waiting on disk, in
	// the VSCode tree, and via the cloud sync mirror.
	for _, item := range s.queue {
		if item.Status == "processing" {
			return "processing"
		}
	}
	for _, item := range s.queue {
		if item.Status == "paused" {
			return "paused"
		}
	}
	return "waiting"
}

// pauseQueuedItemsUnlocked marks every pending/ready item in the queue as
// paused with the given reason. Used by terminal-failure handling when
// pipeline.failure_mode == "halt". Items already in a terminal state
// (completed, failed) are left as-is. Caller must hold s.mu.
//
// @see Issue #3001
func (s *Scheduler) pauseQueuedItemsUnlocked(reason QueuePausedReason) int {
	count := 0
	for i := range s.queue {
		st := s.queue[i].Status
		if st == "pending" || st == "ready" || st == "" {
			s.queue[i].Status = "paused"
			r := reason // copy so each item owns its struct
			s.queue[i].PausedReason = &r
			count++
		}
	}
	return count
}

// ResumePausedItems clears the paused status from every item with the given
// FailedRunID, restoring them to "pending" so the dispatcher picks them up
// again. Returns the number of items resumed. Used by the operator-driven
// "Skip and continue" / "Discard failed run" actions. (Issue #3001)
func (s *Scheduler) ResumePausedItems(failedRunID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for i := range s.queue {
		if s.queue[i].Status != "paused" {
			continue
		}
		if s.queue[i].PausedReason == nil {
			continue
		}
		if failedRunID != "" && s.queue[i].PausedReason.FailedRunID != failedRunID {
			continue
		}
		s.queue[i].Status = "pending"
		s.queue[i].PausedReason = nil
		count++
	}
	if count > 0 {
		s.persistQueue()
		s.emitQueueChangedUnlocked()
	}
	return count
}

// emitQueueChangedUnlocked fires the queue change callback. Must be called with s.mu held.
// The callback receives a snapshot copy of the state.
func (s *Scheduler) emitQueueChangedUnlocked() {
	if s.onQueueChanged == nil {
		return
	}
	items := make([]QueueItem, len(s.queue))
	copy(items, s.queue)
	st := QueueState{
		SchemaVersion: queueSchemaVersion,
		Status:        s.queueStatusLocked(),
		Items:         items,
		UpdatedAt:     time.Now().UTC(),
	}
	// Fire callback outside critical path — caller holds lock
	go s.onQueueChanged(st)
}

// recalculatePositions renumbers queue items 1..N over the items actually
// waiting. "processing" items are skipped (Issue #232) so an in-flight item
// doesn't occupy a position slot among the waiting items; its
// Position is left at whatever it last held.
func (s *Scheduler) recalculatePositions() {
	pos := 1
	for i := range s.queue {
		if s.queue[i].Status == "processing" {
			continue
		}
		s.queue[i].Position = pos
		pos++
	}
}

// containsInt checks if a slice contains a specific integer.
func containsInt(slice []int, val int) bool {
	for _, v := range slice {
		if v == val {
			return true
		}
	}
	return false
}

// OnStageStart sets a callback for when a stage begins.
func (s *Scheduler) OnStageStart(fn func(repo string, issue int, stage string, title string)) {
	s.onStageStart = fn
}

// OnStageComplete sets a callback for when a stage completes.
func (s *Scheduler) OnStageComplete(fn func(repo string, issue int, stage string, err error, cost StageCost, model string)) {
	s.onStageComplete = fn
}

// EpicCheckout opens the checkout of epicRepo ("owner/name") that the epic
// service integrates the epic branch in before closing an epic (#2560). It is
// the checkout runs in that repository are rooted at, where the epic's own
// sub-issues created the branch, and it must have that repository as origin:
// epic/<N>-* names #N of the repository it was pushed to (#2377, #2388).
func (s *Scheduler) EpicCheckout(epicRepo string) (*git.Service, error) {
	if s == nil {
		return nil, fmt.Errorf("no scheduler to resolve %s's checkout", epicRepo)
	}
	root, err := s.RepoRoot(epicRepo)
	if err != nil {
		return nil, err
	}
	svc, err := git.NewService(root)
	if err != nil {
		return nil, err
	}
	if err := svc.RequireOriginRepo(epicRepo); err != nil {
		return nil, err
	}
	return svc, nil
}

// SetEpicCheckpointFn injects the autonomous scheduler's epic-checkpoint
// recorder, so the fleet-scoped SafetyRails pause fires from the one place an
// epic actually closes.
//
// fn receives the epic's own repository ("owner/name") and number (#2377).
//
// Nil-receiver guard is required: NewAutonomousScheduler is called with a nil
// *Scheduler throughout the test suite.
func (s *Scheduler) SetEpicCheckpointFn(fn func(epicRepo string, epicNumber int)) {
	if s == nil {
		return
	}
	s.epicCheckpoint = fn
}

// OnPipelineComplete sets a callback invoked when a pipeline finishes (success or failure).
// The callback receives a snapshot of RuntimeState with accumulated token metrics.
func (s *Scheduler) OnPipelineComplete(fn func(repo string, issue int, runtime *state.RuntimeState, success bool)) {
	s.onPipelineComplete = fn
}

// SetAdmissionStopped installs the predicate that reports an autonomous
// admission stop (#1848). nil clears it.
func (s *Scheduler) SetAdmissionStopped(fn func() bool) {
	s.admissionStopped = fn
}

// handbackInterrupted reports whether a pr-merge fix hand-back was interrupted
// by the operator rather than ended by the PR (#1848): the stage context was
// cancelled (an operator stop, or a cancel tearing the run down) or autonomous
// admission was stopped. A network-outage cancel is not a stop; the scheduler
// classifies it from its own cause.
func (s *Scheduler) handbackInterrupted(ctx context.Context) bool {
	if ctx.Err() != nil {
		return !errors.Is(context.Cause(ctx), ErrNetworkUnavailable)
	}
	return s.admissionStopped != nil && s.admissionStopped()
}

// OnStateChanged sets a callback invoked on every runtime state mutation.
func (s *Scheduler) OnStateChanged(fn func(repo string, issue int, runtime *state.RuntimeState)) {
	s.onStateChanged = fn
}

// OnModelFallback sets a callback invoked when a stage's model is rejected by
// the API and the run falls back to a weaker tier (#42). The IPC server wires
// this to the `pipeline.modelFallback` event so the extension surfaces a
// VSCode notification and Discord embed naming the original model, the
// rejection reason, and the substituted model.
func (s *Scheduler) OnModelFallback(fn func(repo string, issue int, stage, fromModel, toModel, reason string)) {
	s.onModelFallback = fn
}

// fireModelFallback fans a model-unavailable substitution out to the
// registered callback (best-effort — nil callback is a no-op).
func (s *Scheduler) fireModelFallback(repo string, issue int, stage state.PipelineStage, fromModel, toModel, reason string) {
	if s.onModelFallback != nil {
		s.onModelFallback(repo, issue, string(stage), fromModel, toModel, reason)
	}
}

// OnPhaseDetected sets a callback invoked when a phase marker is detected in skill output.
func (s *Scheduler) OnPhaseDetected(fn func(repo string, issue int, stage, name string, index, total int)) {
	s.onPhaseDetected = fn
}

// OnStageOutput sets a callback invoked for each line a stage's own process
// prints, already redacted of the run's secrets (#4570). stream is "stdout" or
// "stderr"; both may call at once. Only stages this process starts itself
// report here: the extension records the ones it hosts.
func (s *Scheduler) OnStageOutput(fn func(repo string, issue int, stage, stream, line string)) {
	s.onStageOutput = fn
}

// stageOutputStreamer hands a stage's output to the OnStageOutput callback.
type stageOutputStreamer struct {
	fn    func(repo string, issue int, stage, stream, line string)
	repo  string
	issue int
	stage string
}

func (o *stageOutputStreamer) OnOutput(stream string, data []byte) {
	o.fn(o.repo, o.issue, o.stage, stream, strings.TrimRight(string(data), "\r\n"))
}

func (o *stageOutputStreamer) OnComplete(adapters.RunResult) {}

// stageStreamer is the streamer of one stage's dispatch, nil when nobody
// listens.
func (s *Scheduler) stageStreamer(repo string, issue int, stage state.PipelineStage) adapters.OutputStreamer {
	if s.onStageOutput == nil {
		return nil
	}
	return &stageOutputStreamer{fn: s.onStageOutput, repo: repo, issue: issue, stage: string(stage)}
}

// OnPhaseSettled sets a callback invoked when a phase reaches a terminal
// status ("complete", "failed", "skipped"). Wired by the IPC server to the
// phase.complete / phase.fail / phase.skip events the extension already
// consumes from the marker path.
func (s *Scheduler) OnPhaseSettled(fn func(repo string, issue int, stage, name string, index, total int, status string)) {
	s.onPhaseSettled = fn
}

// OnScalingDecision sets a callback invoked when the wave orchestrator makes a
// dynamic concurrency scaling decision for a wave. The UI can display this to
// show why concurrency was adjusted (config ceiling, budget constraint, etc.).
func (s *Scheduler) OnScalingDecision(fn func(epicNumber int, decision ScalingDecision)) {
	s.onScalingDecision = fn
}

// WithScalingConfig sets the agent teams scaling configuration from config.yaml.
func (s *Scheduler) WithScalingConfig(cfg *ScalingConfig) {
	s.scalingConfig = cfg
}

// SetRunningSiblingsFn injects the lookup used by the stage-exit diagnostic
// writer (#3605) to enumerate sibling pipelines at exit. nil is allowed.
// The autonomous scheduler typically wires this to its RunningSiblings.
func (s *Scheduler) SetRunningSiblingsFn(fn func(repo string, issueNumber int) []string) {
	s.runningSiblingsFn = fn
}

// SetRateLimitRemainingFn injects the lookup used by the stage-exit diagnostic
// writer (#3605) to snapshot the GitHub GraphQL bucket at exit. The function
// returns -1 when the reading is unavailable; nil disables the field.
func (s *Scheduler) SetRateLimitRemainingFn(fn func() int) {
	s.rateLimitRemainingFn = fn
}

// emitStateChanged fires the onStateChanged callback with a snapshot of the runtime state.
func (s *Scheduler) emitStateChanged(repo string, issue int, runtime *state.RuntimeState) {
	if s.onStateChanged != nil {
		s.onStateChanged(repo, issue, runtime.Snapshot())
	}
}

// stagePrerequisites maps each stage to its input context prerequisite.
// Matches the TypeScript STAGE_INPUT_PREREQUISITES in HeadlessOrchestrator.ts.
var stagePrerequisites = map[state.PipelineStage]struct {
	Stage       state.PipelineStage
	ContextType string
}{
	state.StageFeaturePlanning: {state.StageIssuePickup, "issue"},
	state.StageFeatureDev:      {state.StageFeaturePlanning, "planning"},
	state.StageFeatureValidate: {state.StageFeatureDev, "dev"},
	state.StagePRCreate:        {state.StageFeatureValidate, "validate"},
	state.StagePRMerge:         {state.StagePRCreate, "pr"},
	// spike-materialize runs after pr-merge for type:spike issues. pr-merge
	// is terminal (no output context), so the prerequisite is pr-create's
	// "pr" context — same as pr-merge itself.
	state.StageSpikeMaterialize: {state.StagePRCreate, "pr"},
	// followup-materialize (#480) runs last on every issue; same reasoning.
	state.StageFollowupMaterialize: {state.StagePRCreate, "pr"},
}

// stageOutputContextType maps stages to their output context file prefix.
var stageOutputContextType = map[state.PipelineStage]string{
	state.StageIssuePickup:     "issue",
	state.StageFeaturePlanning: "planning",
	state.StageFeatureDev:      "dev",
	state.StageFeatureValidate: "validate",
	state.StagePRCreate:        "pr",
}

// validateStageOutput verifies that the given stage wrote its expected
// output context file. Returns nil when the file exists or when the stage
// is terminal (no output expected, e.g. pr-merge). Returns an error
// describing the missing file otherwise.
//
// A skill exiting 0 does not guarantee it produced its output context —
// silent exits, malformed runs, or early aborts all leave the file absent.
// Without this check the missing file is later discovered by the next
// stage's prerequisite validation, which (a) blames the wrong stage and
// (b) loses the model-escalation opportunity that a stage failure offers.
//
// @see Issue #2870
func validateStageOutput(stage state.PipelineStage, workspaceRoot string, issueNumber int) error {
	ctxType, ok := stageOutputContextType[stage]
	if !ok {
		return nil // terminal stage — no output context expected
	}
	outputFile, err := stagecontext.ContextPath(workspaceRoot, issueNumber, ctxType)
	if err != nil {
		return fmt.Errorf("stage %s: %w", stage, err)
	}
	if _, statErr := os.Stat(outputFile); os.IsNotExist(statErr) {
		return fmt.Errorf("stage %s exited 0 but did not write expected output context: %s", stage, outputFile)
	}
	if stage == state.StageFeaturePlanning {
		spliceACReconcile(workspaceRoot, issueNumber, outputFile)
		splicePartialDelivery(workspaceRoot, issueNumber, outputFile)
		spliceOperatorSteer(workspaceRoot, issueNumber, outputFile)
	}
	return nil
}

// spliceACReconcile overwrites planning-{N}.json's `ac_reconcile` field with the
// verbatim contents of ac-reconcile-{N}.json (#1011).
//
// This is the Go-path twin of ContextAssembler.spliceACReconcile. Both exist
// because the two dispatch paths share no post-stage step: the extension
// validates the planning context against a Zod schema and can splice there, and
// this path has no schema in the loop at all — validateStageOutput otherwise
// only stats the file and never opens it. Fixing one and not the other would
// leave `nightgauge run <issue>` producing exactly the truncated handoff the
// extension no longer produces, which is the dual-path drift class this
// repository keeps finding.
//
// Best-effort by design: a missing or malformed report leaves the field alone
// rather than failing a stage that succeeded. The stage is instructed not to
// write the field, so "left alone" means the skeleton's null.
func spliceACReconcile(workspaceRoot string, issueNumber int, planningFile string) {
	reportPath, err := stagecontext.ContextPath(workspaceRoot, issueNumber, "ac-reconcile")
	if err != nil {
		return
	}
	reportRaw, err := os.ReadFile(reportPath)
	if err != nil {
		return
	}
	var report map[string]any
	if err := json.Unmarshal(reportRaw, &report); err != nil {
		log.Printf("#%d: ac_reconcile report is not valid JSON, leaving planning context alone: %v", issueNumber, err)
		return
	}

	planningRaw, err := os.ReadFile(planningFile)
	if err != nil {
		return
	}
	var planning map[string]any
	if err := json.Unmarshal(planningRaw, &planning); err != nil {
		// The extension path reports this through schema validation; here there
		// is no validator, so say it rather than swallowing it.
		log.Printf("#%d: planning context is not valid JSON, cannot splice ac_reconcile: %v", issueNumber, err)
		return
	}

	planning["ac_reconcile"] = report
	merged, err := json.MarshalIndent(planning, "", "  ")
	if err != nil {
		return
	}
	if err := os.WriteFile(planningFile, merged, 0o644); err != nil {
		log.Printf("#%d: could not persist the spliced planning context: %v", issueNumber, err)
		return
	}
	if acs, ok := report["acceptance_criteria"].([]any); ok {
		log.Printf("#%d: spliced ac_reconcile (%d criteria, aggregate=%v)", issueNumber, len(acs), report["aggregate_status"])
	}
}

// hasUncommittedWork returns true when the worktree has staged, unstaged, or
// untracked DELIVERABLE files — indicating work that was done but never
// committed. Uses a git subprocess (not go-git) for reliability in worktree
// subdirectories, consistent with the recovery-action shell-out pattern.
// Issue #3542.
//
// Bookkeeping directories are excluded (#202). Before ADR-024 § 7 most runs
// wrote `.nightgauge/attention/*.json` and their pipeline state in the tree,
// and a consumer repo may not ignore it; both now live under the git dir. Counting them made the pipeline's own exhaust answer "was
// work lost?" — which has two costs, both silent. The recovery commit swept
// pipeline state into the user's branch via `git add -A`, and, worse, ANY
// failure with an unset terminal kind got reclassified as
// worktree_uncommitted: a kind that means "recovered, not a failure" and so
// skips the LifetimeIssueFailures increment and the board revert. A real
// defect laundered into a non-event by a JSON file the pipeline wrote itself.
// #332 widened the scope from "deliverable paths only" to "everything that is
// not the pipeline's own UNTRACKED exhaust". #202's mechanism is untouched by
// that: the state files it named — the run's own dev-{N}.json, attention cards,
// containment records — are written fresh by each run and are never committed,
// so they stay untracked and stay excluded. What the widening admits is a
// change to a bookkeeping file someone TRACKED, which is a decision rather than
// exhaust, and which the pre-#332 scope made invisible to the rescue that
// exists to preserve it.
func hasUncommittedWork(worktreePath string) bool {
	if worktreePath == "" {
		return false
	}
	out, err := exec.Command("git", "-C", worktreePath, "status", "--porcelain", "--untracked-files=all").Output()
	if err != nil {
		return false
	}
	for _, path := range reclaim.ClassifyStatus(string(out)).Blocking {
		if path == "AGENTS.md" && onlyManagedAgentsChange(worktreePath) {
			continue
		}
		return true
	}
	return false
}

// untrackedExhaust lists the pipeline's own untracked bookkeeping in a
// worktree — the files a recovery commit must never publish. Returns nil when
// git cannot answer, and the caller then stages nothing extra: failing toward
// "nothing is exhaust" would publish it, so the read happens before any
// mutation and an unreadable tree is treated as having none to exclude only
// because `git add -A` will likewise have staged nothing readable.
func untrackedExhaust(worktreePath string) []string {
	out, err := exec.Command("git", "-C", worktreePath, "status", "--porcelain", "--untracked-files=all").Output()
	if err != nil {
		log.Printf("recovery: cannot read %s to separate exhaust from work: %v", worktreePath, err)
		return nil
	}
	return reclaim.ClassifyStatus(string(out)).Exhaust
}

// hasUnmergedIndex reports whether the worktree's index carries conflict stages
// — a merge or rebase stopped at a conflict. `ls-files -u -z` prints nothing at
// all when the index is clean, so an empty result is an unambiguous "no". A git
// error answers false: this guards a rescue, and a repo git cannot read has no
// rescue to guard.
func hasUnmergedIndex(worktreePath string) bool {
	out, err := exec.Command("git", "-C", worktreePath, "ls-files", "-u", "-z").Output()
	if err != nil {
		return false
	}
	return len(out) > 0
}

// stagedDeletions names the tracked files the CURRENTLY STAGED change deletes,
// and reports how many staged entries there are in total, after git's own
// rename detection has run.
//
// Rename detection is the load-bearing part and the reason this reads the index
// rather than the pre-`add` porcelain. A filesystem rename appears before
// staging as `" D old"` plus `"?? new"` — indistinguishable, by column alone,
// from the mid-transformation tree this guard exists to catch. `git add -A`
// resolves it to a single `R`, so the `D` entries collected here are only
// deletions that are NOT half of a rename. A column-blind check on the
// pre-staging porcelain would fire on every refactor that moves a file.
//
// The PATHS are returned, not just a count, because the guard withholds the
// deletions rather than refusing the whole tree (#1108) — it needs to name them
// to `git reset`, and the caller needs to name them to the operator.
//
// A git error answers (nil, 0) — this guards a rescue, and a tree git cannot
// read gets no guard rather than a fabricated verdict.
func stagedDeletions(worktreePath string) ([]string, int) {
	out, err := exec.Command("git", "-C", worktreePath, "diff", "--cached", "--find-renames", "--name-status", "-z").Output()
	if err != nil {
		return nil, 0
	}
	fields := strings.Split(string(out), "\x00")
	var deletions []string
	total := 0
	for i := 0; i < len(fields); i++ {
		status := fields[i]
		if status == "" {
			continue
		}
		// -z emits status and path as separate NUL-terminated fields; a rename
		// or copy emits status, source, destination — consume the extra path so
		// a rename is never miscounted as two entries.
		paths := 1
		if status[0] == 'R' || status[0] == 'C' {
			paths = 2
		}
		var first string
		if i+1 < len(fields) {
			first = fields[i+1]
		}
		i += paths
		total++
		if status[0] == 'D' && first != "" {
			deletions = append(deletions, first)
		}
	}
	return deletions, total
}

// unstagePaths removes the named paths from the index without touching the
// working tree, in batches so a tree with thousands of entries cannot overflow
// the argument list. `git reset -- <path>` restores the index entry from HEAD,
// which for a deletion means the file stays gone on disk and the deletion stays
// out of the commit.
func unstagePaths(worktreePath string, paths []string) error {
	const batch = 100
	for start := 0; start < len(paths); start += batch {
		end := min(start+batch, len(paths))
		args := append([]string{"-C", worktreePath, "reset", "-q", "--"}, paths[start:end]...)
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("git reset: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func onlyManagedAgentsChange(worktreePath string) bool {
	working, err := os.ReadFile(filepath.Join(worktreePath, "AGENTS.md"))
	if err != nil {
		return false
	}
	committed, err := exec.Command("git", "-C", worktreePath, "show", "HEAD:AGENTS.md").Output()
	if err != nil {
		committed = nil // untracked file: only a pure managed block is ignorable
	}
	return codexprovision.IsOnlyManagedSteeringChange(string(committed), string(working))
}

// RecoveryOutcome describes what a rescue published and what it held back.
//
// A rescue is not all-or-nothing (#1108). The coherence guard's judgement is
// per change-kind: a preponderance of DELETIONS is evidence that the deletions
// are mid-transformation, and says nothing about modifications and additions,
// which carry no such risk. When the guard declines one kind the other kinds
// are still committed, and what stayed behind is named here so the caller can
// report exactly what was withheld and why instead of a bare success.
type RecoveryOutcome struct {
	// WithheldDeletions are the tracked-file deletions kept out of the recovery
	// commit. They remain deleted in the worktree, unstaged, for the next
	// attempt or for a human.
	WithheldDeletions []string
	// WithheldReason explains the withholding in one sentence. Empty when
	// nothing was withheld.
	WithheldReason string
}

// ErrOnlyKnowledgeUncommitted reports that a rescue made no commit: the only
// changes are the issue's knowledge files or generated steering, which stay
// uncommitted (#4423).
var ErrOnlyKnowledgeUncommitted = errors.New("only the issue's knowledge files or generated steering changed; pr-create commits knowledge files after a secret scan")

// RecoverUncommittedWork stages all changes, creates a recovery commit, and
// pushes it to origin. Best-effort and non-fatal: a failed push logs a warning
// but the local recovery commit is still preserved on the worktree. Returns an
// error only when staging or committing fails (the work is then still on disk
// for manual recovery). Issue #3542.
//
// The returned RecoveryOutcome names anything the coherence guard held back
// (#1108); a nil error with a non-empty WithheldReason is a PARTIAL rescue and
// callers are expected to report it rather than announce a plain success.
//
// The issue's knowledge files are never committed here, because this commit is
// pushed and they have not been scanned for secrets (#4423). When nothing else
// is staged it returns ErrOnlyKnowledgeUncommitted.
//
// Exported for `nightgauge worktree recover` (#223). Until then this lived only
// on the Go scheduler's failure path, so a run driven by the extension's
// HeadlessOrchestrator — which is most of them — had no recovery at all. #221
// ended with a finished implementation sitting uncommitted in a worktree
// precisely because nothing on that path could reach this function.
func RecoverUncommittedWork(worktreePath string, issueNumber int, stage string) (RecoveryOutcome, error) {
	var outcome RecoveryOutcome
	if worktreePath == "" {
		return outcome, fmt.Errorf("worktreePath is empty")
	}
	// An unmerged index is not uncommitted work and this rescue cannot handle it
	// (#301). `git status --porcelain` reports a conflicted path as `UU`, which
	// reclaim.ClassifyStatus correctly calls Blocking, so hasUncommittedWork says
	// "work to save" and lands here — but `git add -A` COLLAPSES the :2:/:3:
	// index stages (verified: `git show :2:<path>` afterwards is
	// "in the index, but not at stage 2"), and the commit then writes files full
	// of conflict markers onto whatever HEAD a rebase happens to have detached
	// to. The caller treats a nil return as "recovered", which reclassifies a
	// real failure as worktree_uncommitted — a kind that skips the
	// lifetime-failure increment and the board revert. Refuse instead: the caller
	// logs the reason and preserves the worktree.
	if hasUnmergedIndex(worktreePath) {
		return outcome, fmt.Errorf("worktree has an unmerged index (a merge or rebase is stopped at a conflict) — refusing to stage it, which would collapse the conflict stages and commit conflict markers")
	}
	// A recovery commit may only land on the run's own feature branch in the
	// run's own linked worktree (#1907). The fallback that resolved a run with
	// no recorded worktree to the operator's primary checkout committed that
	// operator's unrelated uncommitted edits straight onto `main`; only the
	// forge's branch protection stopped the push. Both properties are checked
	// here, at the single commit point, so no caller can route around them.
	if err := recoveryCommitTargetRefusal(worktreePath); err != nil {
		return outcome, err
	}
	// Read the tree BEFORE staging: `git add -A` collapses the distinction
	// this rescue turns on. A staged deletion and an untracked scaffold look
	// alike in the index, and only one of them is work.
	exhaust := untrackedExhaust(worktreePath)

	if err := exec.Command("git", "-C", worktreePath, "add", "-A").Run(); err != nil {
		return outcome, fmt.Errorf("git add: %w", err)
	}
	// Unstage the pipeline's own exhaust (#202). `git add -A` alone swept the
	// run's `.nightgauge/` state into the recovery commit and pushed it to the
	// issue branch, so a rescue meant to preserve the user's work also
	// published pipeline exhaust into their PR.
	//
	// Only the UNTRACKED bookkeeping is unstaged, never the whole
	// `.nightgauge`/`.claude` tree (#332). Resetting the tree wholesale
	// destroyed the very thing being rescued when a stage's deliverable WAS
	// bookkeeping: `.worktrees/issue-701` held 209 staged deletions under
	// `.nightgauge/pipeline/assessments/`, and `git reset -- .nightgauge`
	// restores every one of them from HEAD — the rescue erased the whole
	// deliverable and reported success. #237/#248 taught the dev gate that a
	// bookkeeping-only deliverable is real work; this path never learned it.
	//
	// Unstaged afterwards rather than excluded via `add`'s pathspec: naming a
	// gitignored path in an exclude pathspec makes `git add` exit 1 ("paths
	// are ignored by one of your .gitignore files"), which would turn this
	// rescue into a hard failure in every repo that DOES ignore `.nightgauge`
	// — the #3365 case this function exists for. `git reset` exits 0 whether
	// the path is ignored, untracked, or absent.
	if len(exhaust) > 0 {
		resetArgs := append([]string{"-C", worktreePath, "reset", "-q", "--"}, exhaust...)
		if err := exec.Command("git", resetArgs...).Run(); err != nil {
			log.Printf("#%d: unstaging pipeline exhaust before recovery commit failed (non-fatal): %v", issueNumber, err)
		}
	}
	// Knowledge files wait for pr-create's secret scan (#4423). A modified
	// tracked one is not exhaust, so the reset above leaves it staged.
	if issueNumber > 0 {
		if err := unstagePaths(worktreePath, []string{pmstages.KnowledgePathspec(issueNumber)}); err != nil {
			return outcome, fmt.Errorf("refusing a recovery commit that could publish unscanned knowledge files: %w", err)
		}
	}
	// Generated Codex steering is exhaust too, but it lives INSIDE a tracked
	// file, so unstaging the path would also drop the user's own AGENTS.md
	// edits. Stage AGENTS.md without the managed block instead (issue 1675).
	if _, err := codexprovision.SanitizeStagedAgentsMd(context.Background(), worktreePath); err != nil {
		return outcome, fmt.Errorf("refusing a recovery commit that would publish generated steering: %w", err)
	}
	// Checked after both unstages: either one can empty the index (#4423).
	if exec.Command("git", "-C", worktreePath, "diff", "--cached", "--quiet").Run() == nil {
		return outcome, ErrOnlyKnowledgeUncommitted
	}
	// Withhold the DELETIONS from a tree that is mostly the deletion of tracked
	// files (#1053, narrowed by #1108). A stage that removes generated output
	// intending to regenerate it, and dies before regenerating, leaves exactly
	// this shape: the sources still declare the artifacts, the artifacts are
	// gone, and the tree cannot build. Observed on a real run — 89 generated
	// files deleted against 10 edited, and the surviving sources still carried
	// `part 'router.g.dart';` for a file the commit removed.
	//
	// The judgement is right; the granularity was wrong. #1053 refused the WHOLE
	// tree, and on the observed #1108 run that discarded 11 hand-edited source
	// and test files — the entire deliverable, verified afterwards to analyze
	// clean and pass its tests — because 89 regeneratable artifacts happened to
	// be missing alongside them. A deleted generated artifact and an edited
	// source file are different kinds of change, and the mid-transformation
	// signal from the former says nothing about the latter.
	//
	// So the ratio decides ONE kind's fate: a preponderance of deletions blocks
	// publishing the deletions, and modifications, additions and renames — none
	// of which can leave a half-transformed tree — are committed as usual. The
	// incoherent half never reaches the branch or `origin`, which is the whole
	// safety property #1053 bought; nothing is lost either way, because a
	// withheld deletion is still deleted on disk and still present in HEAD.
	//
	// Renames are untouched: `git add -A` has already resolved `D`+`??` pairs
	// into a single `R`, so no rename's source is in the withheld set and the
	// #1053 both-halves-committed hazard cannot recur.
	//
	// A PURELY deletional change is explicitly allowed through whole. That is the
	// #332/#701 shape — a stage whose deliverable IS removal, such as the 209
	// staged deletions under `.nightgauge/pipeline/assessments/` that an earlier
	// category-blind guard destroyed — and `TestWorktreeRecover_RescuesBookkeeping
	// OnlyDeliverable` pins it. Deliberate removal arrives as removals and
	// nothing else; the mid-transformation tree is the one that deletes most of
	// itself AND still carries the edits that triggered the deletion. Requiring
	// a non-deletion entry is what separates the two.
	if deletions, total := stagedDeletions(worktreePath); len(deletions) > 0 && len(deletions) < total && len(deletions)*2 > total {
		if err := unstagePaths(worktreePath, deletions); err != nil {
			// The kinds could not be separated, so the only safe answer is the
			// whole-tree refusal. Restore the index and leave the work on disk.
			if resetErr := exec.Command("git", "-C", worktreePath, "reset", "-q").Run(); resetErr != nil {
				log.Printf("#%d: restoring the index after refusing the recovery commit failed (non-fatal): %v", issueNumber, resetErr)
			}
			return outcome, fmt.Errorf(
				"staged change is %d deletion(s) of tracked files out of %d entries (e.g. %q) and the deletions could not be withheld (%v) — refusing to publish a tree that is most likely mid-transformation; the work is preserved in the worktree",
				len(deletions), total, deletions[0], err)
		}
		outcome.WithheldDeletions = deletions
		outcome.WithheldReason = fmt.Sprintf(
			"withheld %d deletion(s) of tracked files out of %d staged entries (e.g. %q) — a deletion-dominated tree is most likely mid-transformation; the deletions stay in the worktree while the remaining %d change(s) were committed",
			len(deletions), total, deletions[0], total-len(deletions))
		log.Printf("#%d: recovery %s", issueNumber, outcome.WithheldReason)
	}
	msg := fmt.Sprintf("feat(#%d): [auto-recovery] %s work recovered after stop-hook failure", issueNumber, stage)
	if err := exec.Command("git", "-C", worktreePath, "commit", "-m", msg).Run(); err != nil {
		return outcome, fmt.Errorf("git commit: %w", err)
	}
	if err := exec.Command("git", "-C", worktreePath, "push", "origin", "HEAD").Run(); err != nil {
		log.Printf("#%d: recovery commit push failed (non-fatal): %v", issueNumber, err)
	}
	return outcome, nil
}

// isGitWorkTree reports whether dir exists and lies inside a git work tree.
// A missing dir answers true so the caller still reaches EnsureWorktree, whose
// "repo root not found" error names the fault.
func isGitWorkTree(dir string) bool {
	if _, err := os.Stat(dir); err != nil {
		return true
	}
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--is-inside-work-tree").Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// recoveryCommitTargetRefusal returns a non-nil error when worktreePath is not
// a tree the pipeline may commit a rescue into (#1907):
//
//   - the repository's primary checkout. Pipeline runs get a dedicated linked
//     worktree, so everything uncommitted in one is the run's own work; the
//     primary checkout is shared with the operator, whose unrelated edits a
//     rescue there cannot tell apart from the stage's and would sweep in. The
//     refusal names the dirty paths so the operator sees what was left alone.
//   - a detached HEAD or the default branch. A recovery commit belongs on the
//     run's feature branch; without one there is nowhere safe to put it.
func recoveryCommitTargetRefusal(worktreePath string) error {
	dirs, err := gitdirs.Resolve(worktreePath)
	if err != nil {
		return fmt.Errorf("cannot resolve the git directory of %s — refusing a recovery commit", worktreePath)
	}
	if dirs.GitDir == dirs.CommonDir {
		return fmt.Errorf("%s is the repository's primary checkout, not a pipeline worktree — refusing a recovery commit that could absorb the operator's uncommitted changes; dirty paths left untouched: %s",
			worktreePath, strings.Join(dirtyPaths(worktreePath), ", "))
	}
	branch, err := exec.Command("git", "-C", worktreePath, "symbolic-ref", "--quiet", "--short", "HEAD").Output()
	if err != nil {
		return fmt.Errorf("HEAD in %s is detached — refusing a recovery commit that no feature branch would carry", worktreePath)
	}
	name := strings.TrimSpace(string(branch))
	if name == execution.DetectDefaultBranch(worktreePath) || name == "main" || name == "master" {
		return fmt.Errorf("HEAD in %s is on the default branch %q — refusing a recovery commit; it belongs on the run's feature branch", worktreePath, name)
	}
	return nil
}

// dirtyPaths lists the paths `git status --porcelain` reports, for naming in a
// refusal. Best-effort: nil when git cannot answer.
func dirtyPaths(worktreePath string) []string {
	out, err := exec.Command("git", "-C", worktreePath, "status", "--porcelain", "--untracked-files=all").Output()
	if err != nil {
		return nil
	}
	var paths []string
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if len(line) > 3 {
			paths = append(paths, line[3:])
		}
	}
	return paths
}

// schedulerTerminalOutcome derives the terminal outcome string the Go
// scheduler latches into RuntimeState.TerminalOutcome (#440).
//
// IT IS DELIBERATELY THE SAME THREE STRINGS the extension path's outcomeFor
// closure produces at internal/ipc/server.go's pipeline.notifyComplete —
// "complete", "cancelled", "failed". The marker is read by the orphan
// reconciler and by every consumer of a sealed snapshot, none of which know
// which dispatch path produced the run; a fourth spelling here would be a
// path-dependent vocabulary in a field whose whole purpose is to be
// path-independent. That is the same one-corpus-one-meaning rule the outcome
// recorder states for `success` and `costUsd`.
//
// A DEFERRAL IS "cancelled", NOT "failed". blocked_dependency means the run
// waits on something outside it — an open blocker at pickup, or a funding
// decision before any stage (#4245) — and nothing went wrong. The scheduler
// excludes it from outcome recording for this reason, and the extension path
// maps its Deferred flag to "cancelled" rather than to a failure.
//
// A PARTIAL-DELIVERY NO-OP IS "cancelled" too (#3487), as both run-record
// writers book it. It is keyed on the booking's flag, never on the kind.
func schedulerTerminalOutcome(success bool, terminalFailureKind string, partialNoOp bool) string {
	switch {
	case success:
		return "complete"
	case partialNoOp, terminalFailureKind == TerminalKindBlockedDependency:
		return "cancelled"
	default:
		return "failed"
	}
}

// loadWorktreePath resolves the worktree directory for an issue's pipeline run.
// Prefers the durable run-state.json record (worktree_path); falls back to the
// workspace root, which is what the Go scheduler passes to RunStage as
// StageRunParams.WorktreePath. Returns "" only when neither is available.
// Issue #3542.
func loadWorktreePath(workspaceRoot string, issueNumber int) string {
	if baseDir, err := layout.CheckoutDir(workspaceRoot); err == nil {
		if rs, err := runstate.Load(baseDir); err == nil && rs != nil &&
			rs.IssueNumber == issueNumber && rs.WorktreePath != nil && *rs.WorktreePath != "" {
			return *rs.WorktreePath
		}
	}
	return workspaceRoot
}

// stageSkillRoots is the root list for a stage of issue's run. liveRoot is the
// tree the run's stages execute in (stageWorkspace: runtime.WorktreeDir, else
// the repository root), the input the extension passes too, so the hosts agree
// on the checkout as well as the order (#2718).
//
// The workspace root's CONTENT is frozen per run (#2813): it is a snapshot of
// the worktree's skills/ taken before the run's first render, so a stage cannot
// rewrite the instructions a later stage of the same run executes. runID is the
// dispatching run's own identity (RuntimeState.RunID), never the checkout-wide
// run-state record, which names one issue while the scheduler runs several in
// one checkout. With no run ID, or a snapshot that cannot be taken, it fails
// closed: the workspace root is omitted, so a worktree-only skill fails render
// as not found instead of silently reading the mutable tree.
func stageSkillRoots(workspaceRoot, liveRoot string, issueNumber int, runID string) []string {
	// A liveRoot with no skills/ (gone, or a worktree of a tree whose skills
	// are uncommitted) falls back to the repository root. Either way the
	// choice is made once, at the run's first render, and then frozen.
	root := liveRoot
	if info, err := os.Stat(filepath.Join(root, "skills")); err != nil || !info.IsDir() {
		root = workspaceRoot
	}
	snapshot := ""
	if runID == "" {
		log.Printf("WARN scheduler: issue #%d: no run id, omitting the workspace skills root", issueNumber)
	} else {
		var err error
		snapshot, err = runSkillSnapshot(workspaceRoot, root, issueNumber, runID)
		if err != nil {
			log.Printf("WARN scheduler: issue #%d: cannot snapshot %s/skills for run %s, "+
				"omitting the workspace skills root: %v", issueNumber, root, runID, err)
		}
	}
	bundle, refusal := skillrender.ExecutableBundleRoot()
	if refusal != nil {
		log.Printf("WARN scheduler: issue #%d: omitting the bundled skills tree: %v", issueNumber, refusal)
	}
	plugin := func() string {
		pluginRoot, pluginRefusal := skillrender.PluginSkillsRoot()
		if pluginRefusal != nil {
			log.Printf("WARN scheduler: issue #%d: omitting the plugin skills tree: %v", issueNumber, pluginRefusal)
		}
		return pluginRoot
	}
	return skillrender.ResolveRoots(skillrender.RootInputs{
		Workspace: snapshot,
		Bundle:    bundle,
		Override:  os.Getenv(skillrender.SkillsRootEnv),
		Plugin:    frozenPluginSkillsRoot(workspaceRoot, plugin, issueNumber, runID),
	})
}

// frozenPluginSkillsRoot is the Claude Code plugin's skills tree as it stood at
// the run's first render (#3755). Claude Code updates the `#stable` clone in
// place, so the live tree is never handed to a stage: like the workspace root
// it is snapshotted per run ID and fails closed (omitted) without one. A plugin
// absent at run start freezes as absent, so a mid-run install cannot add it.
// live is called only to take the first snapshot, so later stages of the run
// do not walk the marketplace tree again (#3669).
func frozenPluginSkillsRoot(workspaceRoot string, live func() string, issueNumber int, runID string) string {
	if runID == "" {
		return ""
	}
	snap, err := runPluginSkillSnapshot(workspaceRoot, live, issueNumber, runID)
	if err != nil {
		log.Printf("WARN scheduler: issue #%d: cannot snapshot plugin skills for run %s, "+
			"omitting the plugin skills root: %v", issueNumber, runID, err)
		return ""
	}
	dir := filepath.Join(snap, "skills")
	if entries, err := os.ReadDir(dir); err != nil || len(entries) == 0 {
		return ""
	}
	return dir
}

// refusePreDispatch books a stage the pipeline declines to DISPATCH — the
// prerequisite gate and the skill-render failure — and returns the terminal
// failure kind the caller must assign to terminalFailureKind before it
// returns. Issue #620.
//
// Three things have to happen together at such a site, and each is easy to get
// right in isolation while breaking one of the others, which is why they live
// in one function rather than open-coded twice.
//
//  1. BeginStage(stage) BEFORE SetStageError(stage, reason). Nothing is
//     dispatched, but StageErrors is keyed by stage and every reader that asks
//     "what went wrong" indexes it with the CURRENT stage
//     (snap.StageErrors[string(snap.Stage)]): IPC terminal-notify,
//     scheduler_exit_record.go's fallback, the outcome-recording site,
//     autonomous reporting. Without BeginStage the key and snap.Stage name
//     different stages and all of them read "" — the #444 invariant.
//
//  2. The #3542 uncommitted-work rescue runs HERE, not in the terminal defer.
//     A refusal does not imply a clean tree: the stage BEFORE the refused one
//     may have left a complete implementation uncommitted, because feature-dev
//     deliberately does not commit (AGENTS.md #1608) — it verifies and hands
//     off to feature-validate. Booking a non-empty kind is exactly the
//     condition the defer's rescue is gated on (`terminalFailureKind == ""`),
//     so a site that sets a kind and returns has SWITCHED THE RESCUE OFF for
//     that run. Left that way, a feature-validate SKILL.md that will not
//     compose strands the whole implementation in the worktree AND (because
//     validation_error is not in the defer's skipBoardRevert set) reverts the
//     board to Ready, so the re-dispatch regenerates it in a fresh worktree:
//     the composite loss shape the #3365 incident and the #3542 recovery exist
//     to prevent.
//
//  3. The refusal reason survives the rescue. The defer's copy REPLACES the
//     stage error with a bare "worktree_uncommitted: work auto-recovered after
//     <stage> failure", which would erase the one thing #620 adds — the
//     operator-actionable cause. Here the marker is PREFIXED instead. The
//     composed text still classifies worktree_uncommitted, because
//     internal/terminalkind/table.json orders the worktree-uncommitted rule
//     ahead of the validation-error rule, so the marker wins wherever the kind
//     is re-derived from prose (autonomous.go's onPipelineComplete wrapper,
//     NotifyComplete's defense-in-depth re-classify) — and it still names the
//     refusal that ended the run.
//
// The kind is validation_error when there was nothing to rescue, or when the
// rescue itself refused (an unmerged index) or failed: "missing prerequisite"
// is already a rule literal in the terminal-kind table whose corpus row names
// this exact producer, and its rationale — a pipeline-plumbing fault, not an
// implementation failure — applies verbatim to a skill that will not compose.
// It is set explicitly rather than left to the defer's fallback, which would
// stamp subagent_crash on a run where no subagent ever started.
//
// The stage-skip trace event carries the refusal reason verbatim, never the
// recovery-prefixed form: the trace answers "why was this stage skipped", and
// that answer must stay stable and greppable whether or not a rescue happened.
func (s *Scheduler) refusePreDispatch(
	item types.BoardItem,
	runtime *state.RuntimeState,
	workspaceRoot string,
	stage state.PipelineStage,
	tracer *trace.Writer,
	source string,
	reason string,
) (kind string, workRecovered bool) {
	log.Printf("#%d: %s", item.Number, reason)
	runtime.BeginStage(stage)
	runtime.SetStageError(stage, reason)

	kind = TerminalKindValidationError
	// loadWorktreePath, not stageWorkspace: the defer's rescue resolves the
	// tree this way, and the two must never disagree about which tree gets
	// rescued.
	if worktreePath := loadWorktreePath(workspaceRoot, item.Number); worktreePath != "" && hasUncommittedWork(worktreePath) {
		log.Printf("#%d: stage %s refused before dispatch with uncommitted work in the worktree — attempting recovery",
			item.Number, stage)
		if rec, recErr := RecoverUncommittedWork(worktreePath, item.Number, string(stage)); recErr != nil {
			log.Printf("#%d: uncommitted work recovery failed: %v — worktree preserved at %s",
				item.Number, recErr, worktreePath)
		} else {
			if rec.WithheldReason != "" {
				log.Printf("#%d: recovery was partial — %s (worktree %s)", item.Number, rec.WithheldReason, worktreePath)
			}
			// THE RESCUE IS NOT THE CAUSE (#875). Pre-fix this line read
			// `kind = TerminalKindWorktreeUncommitted`, and a run that could
			// never have proceeded — no SKILL.md to dispatch — was filed under
			// the hygiene condition the rescue happened to find. In the observed
			// run the "uncommitted work" was two pipeline-owned bookkeeping
			// files; it was not why the stage was refused and no operator acting
			// on it would have got anywhere. The kind is what
			// docs/OUTCOME_RECORDING.md and the retro path consume, so booking
			// the downstream condition there is corpus poisoning, not a
			// mislabel. The refusal reason came first and it stays the kind.
			log.Printf("#%d: uncommitted work recovered — retaining terminal_failure_kind=%s (first cause), work-recovered recorded as context",
				item.Number, kind)
			workRecovered = true
			// Reason FIRST, marker second. The marker is retained because it is
			// load-bearing in a way the kind is not: the autonomous path
			// re-derives recoverability by classifying THIS TEXT
			// (autonomous.go's onPipelineComplete wrapper, NotifyComplete's
			// defense-in-depth re-classify), and worktree_uncommitted is what
			// tells it the work survived — no LifetimeIssueFailures increment,
			// fixed backoff. The two answers are to different questions: the
			// kind answers "why did this run fail", the marker answers "did the
			// work survive", and after this fix each is recorded by whichever
			// mechanism actually knows.
			runtime.SetStageError(stage, fmt.Sprintf("%s — %s: work auto-recovered after %s failure",
				reason, TerminalKindWorktreeUncommitted, stage))
		}
	}

	s.emitStateChanged(item.Repo, item.Number, runtime)
	tracer.Emit(trace.KindStageSkip, string(stage), trace.StageSkipPayload{
		Source: source,
		Reason: reason,
	})
	return kind, workRecovered
}

// PipelineBudgetCeilingUSD resolves pipeline.token_budget_ceiling.ceiling_usd
// through the tier-merged config (machine → project → local via config.Load),
// mirroring the TypeScript-side getPipelineCeilingConfig resolution so the Go
// scheduler's budget-aware model escalation (Issue #3542) uses the same ceiling
// the TS ceiling enforcement does. The env override wins over all file tiers.
// Returns the maintainer-set default of $75 when the key is absent.
//
// EXPORTED (#305) because the ENFORCED ceiling must never cross a wire. The IPC
// `attention.raise` verb derives it here, in-process, exactly as the scheduler
// does — a raise that accepted the ceiling as a parameter would let any caller
// with socket access decide the number a `budget.raiseCeiling` option persists
// to the workspace on one operator click. Deriving it here also removes the
// second implementation: before #305 the extension resolved its own ceiling in
// TypeScript and sent the result back, so "the enforced ceiling" had two
// readers that could disagree with nothing failing.
func PipelineBudgetCeilingUSD(workspaceRoot string) float64 {
	const defaultCeilingUSD = 75.0
	// A runtime override raised via the Action Center `budget.raiseCeiling` verb
	// (ADR 015 §B) wins when higher than the configured/default ceiling — this is
	// the "runtime ceiling override honored before the budget_ceiling_hit
	// terminal" the ADR names. Env override still takes precedence below.
	base := defaultCeilingUSD
	if v := os.Getenv("NIGHTGAUGE_PIPELINE_TOKEN_BUDGET_CEILING_CEILING_USD"); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil && n > 0 {
			return maxFloat64(n, readBudgetCeilingOverrideUSD(workspaceRoot))
		}
	}
	if workspaceRoot == "" {
		return base
	}
	if cfg, err := config.Load(workspaceRoot); err == nil && cfg != nil && cfg.Pipeline != nil && cfg.Pipeline.TokenBudgetCeiling != nil {
		if n := cfg.Pipeline.TokenBudgetCeiling.CeilingUSD; n > 0 {
			base = n
		}
	}
	return maxFloat64(base, readBudgetCeilingOverrideUSD(workspaceRoot))
}

// pipelineStageBudgets reads pipeline.stage_budgets (#1652) through the tier
// merge into a copy the caller owns. nil, the built-in defaults, when the
// workspace sets none or its config cannot be read. runPipeline calls it once
// per run (#2257); a stage must never trigger a re-read.
func pipelineStageBudgets(workspaceRoot string) map[string]config.StageBudget {
	if workspaceRoot == "" {
		return nil
	}
	cfg, err := config.Load(workspaceRoot)
	if err != nil || cfg == nil || cfg.Pipeline == nil {
		return nil
	}
	return maps.Clone(cfg.Pipeline.StageBudgets)
}

func maxFloat64(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

// newRunID is runstate.NewRunID behind a package var so the run-identity
// preflight's failure path is reachable from a test. NewRunID fails only on a
// clock fault or a CSPRNG read error, neither of which a test can provoke — and
// the whole point of that preflight is WHERE it fails from (below the terminal
// defer, so the run is still booked), which is exactly the kind of claim that
// rots silently if nothing exercises it. Production never reassigns this.
var newRunID = runstate.NewRunID

// failurePausesQueue reports whether a failed run pauses the queued items. A held
// kind stops one issue, for a person, so pausing would turn it back into a
// repository stop (#2865). A deferral is not a failure (#305).
func failurePausesQueue(terminalFailureKind, mode string) bool {
	return mode == FailureModeHalt && terminalFailureKind != TerminalKindBlockedDependency &&
		HoldForTerminalKind(terminalFailureKind) == HoldNone
}

// shouldSkipBoardRevert decides whether a failed run's board Status write
// (back to Ready/Backlog, see the call site below) must be skipped rather
// than applied. Extracted to a pure function so #1969's new condition —
// mergedCommitSha != "" — is unit-testable without standing up the whole of
// runPipeline.
//
// Issue #3542 supplies the first two terminal-kind conditions
// (worktree_uncommitted, budget_ceiling_hit); #163 and #266 add
// branch_forked and commit_orphaned. All four, plus workRecovered, share one
// reason: re-dispatching regenerates work that already exists somewhere the
// revert does not see (a recovery commit, spent budget, a branch that will
// only fork again). #1969 adds a fifth for the opposite direction — not
// "there's unseen work," but "the forge already gave a verdict and it must
// not be relitigated": mergedCommitSha is runtime's post-merge ground-truth
// breadcrumb, set ONLY after verifyPRMergeForStage confirms the PR's
// MERGED state and checkEpicCompletion has run. A later stage failing (the
// unregistered spike-materialize stage, #1969's own bug) must not undo a
// Status write the successful merge already justified.
func shouldSkipBoardRevert(workRecovered bool, terminalFailureKind string, mergedCommitSha string) bool {
	return workRecovered ||
		terminalFailureKind == TerminalKindWorktreeUncommitted ||
		terminalFailureKind == TerminalKindBudgetCeiling ||
		terminalFailureKind == TerminalKindBranchForked ||
		terminalFailureKind == TerminalKindCommitOrphaned ||
		mergedCommitSha != ""
}

// runPipeline executes the full 6-stage pipeline for a board item.
//
// The loop integrates retry, budget, and RALPH engines:
// 1. Check budget ceiling before each stage
// 2. Execute stage via StageRunner (auto mode or IPC mode)
// 3. Record tokens with BudgetEnforcer
// 4. Evaluate model escalation signals (same-stage retry with better model)
// 5. Evaluate backtrack signals (rewind to earlier stage)
// 6. For feature-validate: run RALPH loop for self-healing
//
// PATH WARNING (#257): the VSCode extension NEVER enters this function.
// Extension-mode runs — the mode this product is primarily operated in — go
// queue.dequeueIndependent over IPC → ConcurrentPipelineManager.fillSlots →
// HeadlessOrchestrator, and their terminal bookkeeping runs in
// ConcurrentPipelineManager.runSlotPipeline's finally block plus the IPC
// pipeline.notifyComplete handler. A behavior added ONLY here is invisible in
// that mode with no error, no failed test, and no log line (#210, #254).
// Before adding a terminal-path behavior below, answer: which of the two
// paths reaches this, and is the other intentionally excluded? Then record it
// in internal/orchestrator/testdata/terminal_behaviors.json — the parity
// tests (terminal_parity_test.go and the TS twin) fail until you do.
// The return pair is the run's own terminal accounting: `success` mirrors the
// pipeline.complete callback's flag and `terminalKind` the terminal_failure_kind
// written to the run record. RunQueue needs both to build its end-of-run summary
// and its exit status (#875); every other caller may ignore them.
func (s *Scheduler) runPipeline(ctx context.Context, item types.BoardItem) (success bool, terminalKind string) {
	return s.runPipelineSeeded(ctx, item, s.queueItemSeed(item.Repo, item.Number))
}

// runPipelineSeeded is runPipeline with the queue item's run-start values
// supplied by the caller (#3605). RunQueue takes its items off s.queue before
// dispatching them, so it passes each entry's own seed; a lookup by repo and
// issue would find nothing there.
func (s *Scheduler) runPipelineSeeded(ctx context.Context, item types.BoardItem, seed queueRunSeed) (success bool, terminalKind string) {
	// Track repo concurrency
	s.mu.Lock()
	s.repoRunning[item.Repo]++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.repoRunning[item.Repo]--
		s.mu.Unlock()
	}()

	// Root this run's on-disk state (trace, runtime-{issue}-{runId}.json,
	// stage-context, exit-records, worktrees) at the run's TARGET repo, not the
	// scheduler's launch root, so multi-repo state is never split (#229).
	// Resolved BEFORE the runtime exists because the run_id resolution below
	// reads run-state.json underneath it, and RunID is now a constructor
	// argument (ADR-017 Decision 1 — immutable, no setter).
	//
	// FAILS CLOSED (#882). When the target repo's root cannot be resolved, the
	// error is carried to the repo-root preflight below the terminal defer —
	// same shape as runIDMintErr, and for the same reason: a bare return here
	// sits ABOVE the terminal defer, so it would leak the concurrency slot and
	// leave the board In Progress. The launch root is used ONLY as the
	// bookkeeping root for the refusal record itself (the daemon's own
	// workspace, where the operator looks); the run is refused before any
	// worktree, branch, push or stage dispatch can reach the wrong repository.
	workspaceRoot, runRootErr := s.resolveRunRoot(item.Repo)
	if runRootErr != nil {
		log.Printf("#%d: cannot resolve a run root for %s: %v — the run will be refused at preflight (#882)",
			item.Number, item.Repo, runRootErr)
		workspaceRoot = s.execMgr.WorkspaceRoot()
	}

	// Resolve run_id for telemetry correlation (#3557). Prefer a caller-minted
	// RunID (#3605), then the RemoteRunID from the platform command payload
	// (for remote-triggered runs); fall back to run-state.json; then mint
	// locally. When RunID wins, RemoteRunID is recorded as the remote run the
	// run serves instead of being dropped.
	//
	// This block RUNS BEFORE THE CONSTRUCTOR (ADR-017 step 1): the identity is a
	// constructor fact, so it cannot be stamped on afterwards.
	//
	// EVERY BORROWED VALUE IS VALIDATED BEFORE IT IS ACCEPTED (ADR-017
	// Decision 1). `remoteRunId` arrives on the local IPC socket, which ADR-015
	// documents as UNAUTHENTICATED, and run-state.json is a file on disk; under
	// step 1 the identity is interpolated into the snapshot FILENAME, so an
	// unvalidated value is an arbitrary-path write (`../`) and a merely
	// non-canonical one (a UUIDv4, a `run_01H…` ULID) writes a file the
	// discovery regex cannot match — invisible to orphan reconciliation, the
	// gate seam, getState, the wave orchestrator and the extension's gate map,
	// silently. A present-but-invalid value is therefore IGNORED and the run
	// mints its own identity LOUDLY, which is strictly better than a run whose
	// every snapshot is a phantom. The consequence is named: a platform id that
	// is not a canonical UUIDv7 loses platform correlation until ADR-017
	// Decision 2 threads `remoteRunId` as its own correlation attribute rather
	// than as the identity. (The state layer refuses the same predicate at the
	// persist sink, so this guard is the loud half, not the only half.)
	//
	// runIDMintErr carries a mint failure forward to the run-identity preflight
	// below the terminal defer (ADR-017 step 0b) — see below.
	var runID string
	var runIDMintErr error
	var servedRemoteRunID string
	{
		if seed.RunID != "" {
			if runstate.IsIdentity(seed.RunID) {
				runID = seed.RunID
				servedRemoteRunID = seed.RemoteRunID
			} else {
				log.Printf("#%d: ignoring non-identity run id %q from the queue item (ADR-017 Decision 1)",
					item.Number, seed.RunID)
			}
		}
		if remoteRunID := seed.RemoteRunID; runID == "" && remoteRunID != "" {
			if runstate.IsIdentity(remoteRunID) {
				runID = remoteRunID
			} else {
				log.Printf("#%d: ignoring non-identity run id %q from remote — minting locally (ADR-017 Decision 1)",
					item.Number, remoteRunID)
			}
		}
		if runID == "" {
			if baseDir, dirErr := layout.CheckoutDir(workspaceRoot); dirErr == nil {
				if rs, err := runstate.Load(baseDir); err == nil && rs != nil {
					// The record must name this issue (#3081): run-state.json
					// is per clone and outlives the run that wrote it.
					adopted, why := adoptableRunStateID(rs, item.Number)
					if adopted != "" {
						runID = adopted
					} else if why != "" {
						log.Printf("#%d: not adopting run id from run-state.json (%s) — minting locally (ADR-017 Decision 1)",
							item.Number, why)
					}
				}
			}
		}
		// Lifecycle trace fallback (#179 / ADR 013): when neither a remote id
		// nor run-state.json resolved a run_id, generate one here so the run
		// is still traced AND joined — exit records, telemetry, and the V3
		// record all read runtime.RunID, so stamping it threads one key
		// through every store.
		//
		// A mint failure is fatal for the run (ADR-017 step 0b) — but it is NOT
		// aborted here. This point is ABOVE the terminal defer, so a bare return
		// would exit outside the funnel every other pre-dispatch fatal exits
		// through: the autonomous scheduler's Running entry would never be
		// cleared (leaking a MaxConcurrent slot and pinning the issue), the
		// board would stay In Progress, and there would be no pipeline_done, no
		// history record, no outcome. So record the error, construct with an
		// empty identity, and let the run-identity preflight below the terminal
		// defer — beside the license and identity preflights — refuse the run
		// and book the failure. Nothing between here and there reads RunID in a
		// way that misbehaves on empty: trace.NewWriter returns a nil (no-op)
		// writer for an empty id, registerRuntime keys on the issue number, and
		// Persist REFUSES an identity-less runtime outright (ADR-017 Decision 1)
		// rather than writing a nameless file.
		if runID == "" {
			id, idErr := newRunID()
			if idErr != nil {
				runIDMintErr = idErr
				log.Printf("#%d: cannot mint a run identity: %v — the run will be refused at preflight (ADR-017)",
					item.Number, idErr)
			} else {
				runID = id
			}
		}
	}

	runtime := state.NewRuntimeState(item.Repo, item.Number, item.ID, runID)
	runtime.Title = item.Title
	if servedRemoteRunID != "" {
		runtime.SetRemoteRunID(servedRemoteRunID)
	}
	// A remote run request's pin (#1656) is a fact of the run from its start.
	if seed.RequestedAdapter != "" {
		runtime.SetRequestedPin(seed.RequestedAdapter, seed.RequestedModel)
	}
	// Who reads the run on the hosted service (#2400) is a fact of the run
	// from its start, read before the first event is emitted, so the run's
	// first stage event already carries it. An issue the scheduler picked
	// from the board on its own has no queue item and stays team.
	runtime.SetVisibility(seed.Visibility)
	// Capture the issue body at pickup (#183) so the run record + telemetry can
	// show the issue context (title, labels, body) on the dashboard run-detail
	// page without leaving the dashboard. Title/labels are already on the board
	// item; the body is fetched here (best-effort — a fetch failure leaves it
	// empty and the run proceeds). Bounded to a sensible excerpt at capture.
	runtime.Body = s.captureIssueBody(ctx, item)

	// Per-run lifecycle decision trace writer (#179 / ADR 013). Nil-safe and
	// fail-open: emit calls below never block or fail the pipeline.
	tracer := trace.NewWriter(workspaceRoot, runtime.RunID, item.Repo, item.Number)

	// Register the runtime so IPC-mode phase transitions (which arrive via
	// the IPC server's pipeline.notifyPhaseTransition handler) can update
	// PhaseHistory on this runtime. Without registration the IPC path leaves
	// PhaseHistory empty for the entire run, and any extension reload
	// mid-pipeline loses phase counts on already-completed stages.
	s.registerRuntime(runtime)
	defer s.unregisterRuntime(runtime.RunID)

	// Stage budgets are read once, here, into a snapshot every stage of this
	// run dispatches under (#2257). The config is a tracked file inside the
	// checkout the stages write to, so a re-read per stage would let one
	// stage raise the ceilings of the stages that follow it.
	stageBudgets := pipelineStageBudgets(workspaceRoot)

	// Reset orchestration engines for this pipeline run
	s.retryEngine.Reset()
	s.budgetEngine.Reset()
	s.ralphEngine.Reset()

	// Issue #3217: push the active performance mode into the BudgetEnforcer
	// so its decisions / log lines carry mode context and the maximum-mode
	// observe-only path can fire. The ceiling is observe-only under maximum
	// by this constant alone: no config key and no TS mode profile changes it
	// (#2378).
	pipelineMode := string(routing.ResolvePerformanceMode(workspaceRoot))
	disableBudgetCeiling := pipelineMode == string(routing.ModeMaximum)
	s.budgetEngine.SetPerformanceMode(pipelineMode, disableBudgetCeiling)

	// Load issue context to extract complexity and predicted model for outcome recording.
	// Non-fatal: missing or malformed context results in zero values.
	// At PICKUP the worktree does not exist yet and issue-pickup has not written
	// the context, so on a first run this is definitionally empty. It is read
	// here anyway because the routing decisions below want whatever is already
	// known; the value that reaches the CORPUS is re-resolved at recording time
	// (#994), which is the only point at which the file is guaranteed to exist.
	complexityScore, issueRoutingPath, predictedModel := loadIssueContext(
		workspaceRoot, loadWorktreePath(workspaceRoot, item.Number), item.Repo, item.Number)

	// Job-class attribution at pickup (#606): the labels are already read
	// here, and the conservative type-label mapping is the same one the TS
	// resolver applies (jobClassForIssue) — so eval-advice consumption keys
	// on exact job-class entries on BOTH paths, closing the (model, *, *)
	// backoff asymmetry (the dual-path family #340 removed). "" when no type
	// label directly names an eval job class: no advice, the axis query
	// alone decides.
	issueJobClass := routing.JobClassForLabels(item.Labels)

	// Issue-label model pin / cap (#8), parsed once per run so a malformed or
	// conflicting label warns once rather than on every stage. Both resolvers
	// apply it inside plannedStageBase / resolveDispatchModel.
	modelLabels, modelLabelWarnings := routing.ParseModelLabels(item.Labels)
	for _, w := range modelLabelWarnings {
		log.Printf("#%d: model label: %s", item.Number, w)
	}

	// Per-stage model_routing.minimum_model floors (#366), loaded once for the
	// run. Applied at dispatch below so an autonomous run honors a configured
	// minimum tier — parity with the TS SkillRunner's enforceMinimumModel.
	modelFloors := configModelFloors(workspaceRoot)

	// run.retryWithEscalation (ADR 015 §B): a resolution of the watchdog
	// DecisionRequest wrote a consume-once forced model tier for this issue.
	// Apply it as the predicted model for the whole run and clear it so the
	// escalation applies to this retry only.
	if forcedTier, ok := ConsumeEscalationOverride(workspaceRoot, item.Number); ok {
		log.Printf("#%d: run.retryWithEscalation applied — forcing model tier %q for this run", item.Number, forcedTier)
		predictedModel = forcedTier
		// A forced escalation is a run-wide FLOOR, not merely a prediction
		// (#340). The prediction alone stopped being sufficient once
		// stageBaseModel gained the lightweight-stage defaults, which sit
		// ABOVE the prediction: an operator escalating a stalled pr-create
		// would have watched the retry re-run it on haiku.
		modelFloors = raiseStageFloors(modelFloors, forcedTier)
	}

	// Trace the scheduler's model-routing decision for the dev stage (#179).
	// Recomputed with the stateless router so the persisted decision carries
	// the full rationale and rejected alternatives, not just the cached model
	// name from issue context (whose model_selection fields were observed
	// empty in real local data).
	{
		rec := routing.NewRouter(nil, workspaceRoot).Route(ctx, "feature-dev", complexity.Score{Value: complexityScore})
		tracer.Emit(trace.KindModelRouting, "", trace.ModelRoutingPayload{
			ForStage:         "feature-dev",
			Model:            rec.Model,
			Reasoning:        rec.Reasoning,
			EstimatedCostUSD: rec.EstimatedCost,
			Alternatives:     traceAlternatives(rec.Alternatives),
			Trigger:          "scheduler_pickup",
		})
	}

	// Re-route if performance-mode.yaml has been updated since the issue context was written.
	// Non-fatal: routing failure falls back to the cached model.
	rerouteWorktree := loadWorktreePath(workspaceRoot, item.Number)
	if s.shouldReRoute(workspaceRoot, rerouteWorktree, item.Repo, item.Number) {
		if rec, rerouteErr := s.reRouteContext(ctx, workspaceRoot, rerouteWorktree, item.Repo, item.Number, predictedModel); rerouteErr != nil {
			log.Printf("#%d: re-routing failed: %v — using cached model %s", item.Number, rerouteErr, predictedModel)
		} else {
			predictedModel = rec.Model
			tracer.Emit(trace.KindModelRouting, "", trace.ModelRoutingPayload{
				ForStage:         "feature-dev",
				Model:            rec.Model,
				Reasoning:        rec.Reasoning,
				EstimatedCostUSD: rec.EstimatedCost,
				Alternatives:     traceAlternatives(rec.Alternatives),
				Trigger:          "performance_mode_reroute",
			})
		}
	}

	// Emit pipeline.complete callback on exit (success or failure).
	// success is set to true after all stages complete.
	pipelineSuccess := false
	// terminalFailureKind names what aborted the run when pipelineSuccess=false
	// (Issue #3001). Set by the failure-handling code paths below; "" means
	// "no terminal-kind reason was identified" — recordV2History writes a V2
	// record in that case.
	var terminalFailureKind string
	// branchForkEvidence carries the pre-flight's fork comparison to the
	// terminal block, which raises the one Action Center card for both the
	// pre-flight and the push-time branch_forked paths (#2699).
	var branchForkEvidence BranchFork
	// workRecovered is set by either #3542 rescue site when uncommitted work
	// was preserved into a recovery commit. Separate from terminalFailureKind
	// on purpose (#875): "work survived" and "why the run failed" are different
	// facts, and encoding the first as the second is what made a run that could
	// not compose its SKILL.md file its post-mortem under worktree_uncommitted.
	// The consumers below that mean "work survived" read THIS.
	workRecovered := false
	// stallRetryCount tracks the number of adaptive stall-recovery rewinds
	// already taken in this run (Issue #3005). At most 1 — the second
	// stall-kill is terminal regardless of which stage stalls.
	stallRetryCount := 0
	// recoveryAttemptsThisRun bounds the FailureRecovery registry's per-run
	// budget (Issue #3268). Each matched action — whether it actually
	// recovered or declined — counts toward the cap. Reset implicitly at
	// pipeline start; never persisted across runs.
	recoveryAttemptsThisRun := 0
	// stageFailureCategories carries per-stage failure_category overrides
	// applied to the V3 record. Used by adaptive stall-recovery (Issue #3005)
	// to mark second-stall stages as `stall-killed-after-retry`.
	stageFailureCategories := make(map[string]string)
	// The merge-queue code-failure record and its rewind ledger are scoped to
	// this run (#3198): a later run of the issue, or a different run that
	// meets the same failing check, gets its own rewind. Deleted however the
	// run ends.
	defer func() {
		for _, ws := range []string{stageWorkspace(runtime, workspaceRoot), workspaceRoot} {
			if err := recovery.ClearMergeQueueFailureState(ws, item.Number); err != nil {
				log.Printf("#%d: clearing the merge-queue failure state in %s failed: %v", item.Number, ws, err)
			}
		}
	}()
	// Publish the run's outcome to the caller. Registered BEFORE the terminal
	// defer below so it runs AFTER it (defers are LIFO) and therefore observes
	// the final values that defer settles — the #3542 rescue's reclassification
	// included. Deliberately outside the content-pinned fence: it reads the
	// terminal state, it does not participate in producing it.
	defer func() {
		success = pipelineSuccess
		terminalKind = terminalFailureKind
	}()
	// Read by the completion callback in the defer below, then done with (#4245).
	// The held item goes back to pending last, once the run's bookkeeping and
	// worktree have settled, so a dequeue it wakes meets a finished run.
	defer func() {
		if _, held := s.providerKeyDeferrals.LoadAndDelete(runtime.RunID); held {
			s.ReleaseHeldQueueItem(item.Repo, item.Number)
		}
	}()

	// terminal-parity:begin runPipeline-terminal-defer (#257 — this region is
	// content-pinned by testdata/terminal_behaviors.json; any edit fails
	// terminal_parity_test.go until the manifest is updated, which is the
	// moment to check the extension path for the same behavior)
	defer func() {
		// Issue #3542: before notifying the autonomous scheduler or reverting
		// the board, check for uncommitted work in the worktree. The #3365
		// incident lost $61.51 of complete work because the failure cleanup
		// path found no commits and reverted the board to Ready. Recover the
		// work into a commit and reclassify the terminal kind so it is NOT
		// counted as an agent failure — no LifetimeIssueFailures increment, no
		// board revert. Runs before onPipelineComplete so the autonomous
		// callback (which re-derives the kind via ClassifyTerminalKind on the
		// stage error text) sees the recoverable kind.
		if !pipelineSuccess && terminalFailureKind == "" {
			preSnap := runtime.Snapshot()
			worktreePath := loadWorktreePath(workspaceRoot, item.Number)
			if worktreePath != "" && hasUncommittedWork(worktreePath) {
				log.Printf("#%d: failure cleanup: uncommitted work detected in worktree — attempting recovery",
					item.Number)
				if rec, recErr := RecoverUncommittedWork(worktreePath, item.Number, string(preSnap.Stage)); recErr != nil {
					log.Printf("#%d: uncommitted work recovery failed: %v — worktree preserved at %s",
						item.Number, recErr, worktreePath)
				} else {
					if rec.WithheldReason != "" {
						log.Printf("#%d: recovery was partial — %s (worktree %s)", item.Number, rec.WithheldReason, worktreePath)
					}
					log.Printf("#%d: uncommitted work recovered — setting terminal_failure_kind=%s",
						item.Number, TerminalKindWorktreeUncommitted)
					terminalFailureKind = TerminalKindWorktreeUncommitted
					workRecovered = true
					// Overwrite the failed stage's error text with the recovery
					// marker so the autonomous onPipelineComplete wrapper — which
					// re-derives the terminal kind via ClassifyTerminalKind — sees
					// worktree_uncommitted and skips the lifetime-failure increment.
					if preSnap.Stage != "" {
						runtime.SetStageError(preSnap.Stage,
							fmt.Sprintf("worktree_uncommitted: work auto-recovered after %s failure", preSnap.Stage))
					}
				}
			}
		}

		// A failed run never reached the pr-create seam that measures its diff;
		// measure it now, while the worktree exists, so the outcome row and the
		// V2 record carry the same size (#3687). No-op when already measured.
		if !pipelineSuccess {
			MeasureUnsuccessfulActualSize(workspaceRoot, item.Number, runtime, true, false)
		}
		snap := runtime.Snapshot()
		// A partial-delivery no-op (#3487) is not a failure. Read from the
		// booking's flag: other not_pipeline_actionable endings are failures.
		partialNoOp := !pipelineSuccess && snap.PartialNoOp

		// Terminal trace event (#179): the run's outcome with the terminal
		// failure kind, closing the per-run decision trace.
		tracer.Emit(trace.KindOutcome, "", trace.OutcomePayload{
			Success:             pipelineSuccess,
			TerminalFailureKind: terminalFailureKind,
			TotalCostUSD:        snap.TotalCostUSD,
		})

		// Remove the item from the queue on every exit path — success,
		// failure, cancellation. No-op when the run wasn't dispatched via
		// DequeueIndependent (e.g. the autonomous board-scan path). (Issue #232)
		// A partial-delivery no-op leaves its issue open with no queue item:
		// hold what it blocks until it closes (#3487). Before the item leaves
		// the queue, so no dequeue sees the blocker unheld.
		if partialNoOp {
			s.HoldNoOpSuccessors(item.Repo, item.Number)
		}
		// A run held for a funding decision (#4245) keeps its item: the defer
		// above returns it to pending.
		hold := s.providerKeyHoldOf(runtime.RunID)
		if hold == "" {
			s.CompleteQueueItem(item.Repo, item.Number)
		}

		if s.onPipelineComplete != nil {
			s.onPipelineComplete(item.Repo, item.Number, snap, pipelineSuccess)
		}
		if s.telemetrySvc != nil && s.telemetryEnabled {
			// Total run duration + outcome so the platform transitions the live
			// row from 'running' to complete/failed (#1047). Copy the bool so the
			// pointer doesn't alias the loop/closure variable.
			// An approval hold (#2756), a partial no-op (#3487) or a deferral
			// (#4245) is never a red row.
			doneSuccess := pipelineSuccess || partialNoOp || IsNonFailureTerminalKind(terminalFailureKind) ||
				terminalFailureKind == TerminalKindBlockedDependency
			totalDurationMs := 0
			if !snap.StartedAt.IsZero() {
				totalDurationMs = int(time.Since(snap.StartedAt).Milliseconds())
			}
			s.emitRunEvent(context.Background(), snap, platform.PipelineEvent{
				RunID:           snap.RunID,
				Visibility:      snap.Visibility,
				IssueNumber:     item.Number,
				EventType:       "pipeline_done",
				Stage:           "",
				Timestamp:       time.Now(),
				TotalDurationMs: totalDurationMs,
				Success:         &doneSuccess,
				Metadata: map[string]interface{}{
					"success":             pipelineSuccess,
					"total_input_tokens":  snap.InputTokens,
					"total_output_tokens": snap.OutputTokens,
				},
				SchemaVersion: "1",
			})
		}
		// Failure-preservation classification (Issue #3001): when the pipeline
		// failed and no caller already classified the kind, derive it from the
		// stage error so the V3 record's terminal_failure_kind is populated.
		// We classify BEFORE recordOutcome so network-unavailable runs can
		// skip the calibration update entirely (Issue #3296).
		if !pipelineSuccess && terminalFailureKind == "" && snap.Stage != "" {
			if errMsg, ok := snap.StageErrors[string(snap.Stage)]; ok {
				terminalFailureKind = ResolveSnapshotTerminalKind(snap, false, "", errMsg)
				if terminalFailureKind == "" {
					// Unclassifiable — fall back to the most generic kind so
					// the record still distinguishes "failed" from "complete"
					// in dashboards that group by terminal kind.
					terminalFailureKind = TerminalKindSubagentCrash
				}
			}
		}

		// TERMINAL LATCH — the durable half (ADR-017 Decision 5 step 1c, #440).
		//
		// The latch and the seal were EXTENSION-PATH-ONLY until this line. The
		// IPC funnel latches in ClaimTerminal and seals in SealAndRemove; this
		// path had neither, so a finished or crashed Go-scheduler run left a
		// NON-TERMINAL snapshot on disk indefinitely and only the orphan
		// reconciler's 14-day cap ever collected it. Every reader of the
		// canonical snapshots then had to special-case this path — #410's
		// ActiveIssuesFromSnapshots reader is liveness-bounded rather than
		// terminality-based for exactly this reason — and ADR-017 §7.4's
		// disposition reasoning, which assumes terminality is meaningful, was
		// simply not true here. The two dispatch paths silently disagreed
		// about what a snapshot on disk means; they no longer do.
		//
		// LATCHED HERE, at outcome determination, because this is the first
		// point where terminalFailureKind is final: the classification block
		// above is what turns a bare `pipelineSuccess == false` into the kind
		// the outcome string is derived from. Latching earlier would stamp an
		// outcome the run had not finished deciding.
		//
		// The latch does NOT freeze the runtime — markTerminalLocked sets the
		// durable marker and nothing else. The bookkeeping below (outcome
		// recording, the V3 record, cleanup) still mutates and still persists;
		// what changes is that every Persist from here on marshals
		// `terminal: true`, so even a snapshot that lands between this line and
		// the seal is one adoption refuses and the reconciler removes without
		// emitting. Writes stop at the seal, not here.
		runtime.MarkTerminal(schedulerTerminalOutcome(pipelineSuccess, terminalFailureKind, partialNoOp))

		// The terminal states below record NOTHING, and the extension path skips
		// the same ones (internal/ipc/outcome_record.go) — one corpus, one meaning
		// per field, or `success` and `costUsd` carry two meanings across the
		// file's two writers with no discriminator to tell them apart.
		//
		//   network_unavailable (#3296) — the cost / duration / token data from
		//   a half-completed network-killed run is environmental noise, not
		//   signal about model or stage performance.
		//
		//   environment_halt (#101) — a project-declared preflight.environment
		//   check halted the run in Phase 0: the operator's environment was
		//   broken, so the row would measure the environment, not the model.
		//
		//   gate_plugin_missing (#2723) — the stage was stopped before any work
		//   because its plugin did not load: the row would measure the install.
		//
		//   provider_billing (#3761) — the provider rejected the stage for
		//   billing: the row would measure the account.
		//
		//   A partial-delivery no-op (#3487) records nothing either, keyed on
		//   its flag rather than a kind: every reader of the corpus counts a
		//   success:false row as a failure.
		//
		//   blocked_dependency (#305) — a deferral is not a failure, and at
		//   pickup it did no work: no AI stage ran, so the row would book
		//   success:false at ~$0. A run held for a funding decision (#4245) can
		//   have run earlier stages; it is unfinished, and the run that resumes
		//   it books the outcome.
		//   Left in, five such deferrals in the recent half of a 20-run corpus
		//   flip the cost-optimization loop to `closing` ("cost per run
		//   decreasing") and the reliability loop to `degrading` ("failure rate
		//   increasing") — credit for savings and blame for failures from runs
		//   that never executed a stage. Both verdict strings feed Phase 4
		//   proposal generation in the continuous-improvement skill.
		var outcomePrediction *state.OutcomePrediction
		switch terminalFailureKind {
		case TerminalKindNetworkUnavailable:
			log.Printf("#%d: skipping outcome recording (terminal_failure_kind=%s — environmental, not model)",
				item.Number, TerminalKindNetworkUnavailable)
		case TerminalKindBlockedDependency:
			log.Printf("#%d: skipping outcome recording (terminal_failure_kind=%s — deferral, no work done)",
				item.Number, TerminalKindBlockedDependency)
		case TerminalKindEnvironmentHalt:
			log.Printf("#%d: skipping outcome recording (terminal_failure_kind=%s — operator environment broken, not model)",
				item.Number, TerminalKindEnvironmentHalt)
		case TerminalKindGatePluginMissing:
			log.Printf("#%d: skipping outcome recording (terminal_failure_kind=%s — stage stopped before any work)",
				item.Number, TerminalKindGatePluginMissing)
		case TerminalKindProviderBilling:
			log.Printf("#%d: skipping outcome recording (terminal_failure_kind=%s — provider account rejected for billing, not model)",
				item.Number, TerminalKindProviderBilling)
		case TerminalKindArchitectureApprovalRequired:
			log.Printf("#%d: skipping outcome recording (terminal_failure_kind=%s — awaiting human approval, not a failure)",
				item.Number, TerminalKindArchitectureApprovalRequired)
		default:
			if partialNoOp {
				log.Printf("#%d: skipping outcome recording (partial-delivery no-op, not a failure)", item.Number)
				break
			}
			// recordOutcome re-resolves the prediction from the run's worktree
			// before writing the row (#994) — the values here were read at
			// pickup, before the file existed.
			outcomePrediction = s.recordOutcome(item, snap, pipelineSuccess, complexityScore, workspaceRoot, terminalFailureKind)
		}

		// Write V2/V3-format execution history to daily JSONL (dashboard reads
		// these) and push the same record to platform telemetry (#261).
		s.recordV2History(item, snap, pipelineSuccess, workspaceRoot, complexityScore, issueRoutingPath, terminalFailureKind, stageFailureCategories, outcomePrediction)

		// Pause downstream queued items on terminal failure when the operator
		// has not opted into continue-queue / auto-resume (Issue #3001 ADR-004).
		// Always remove the in-flight sidecar — its purpose is detecting an
		// orchestrator crash, not preserving a normally-handled failure.
		if !pipelineSuccess {
			mode := GetPipelineFailureMode(workspaceRoot)
			if failurePausesQueue(terminalFailureKind, mode) {
				reason := QueuePausedReason{
					Kind:        "upstream_failure",
					FailedRunID: FailedRunID(item.Number, snap.StartedAt),
					Summary:     fmt.Sprintf("stage %s: %s", snap.Stage, terminalFailureKind),
				}
				s.mu.Lock()
				paused := s.pauseQueuedItemsUnlocked(reason)
				if paused > 0 {
					s.persistQueue()
					s.emitQueueChangedUnlocked()
				}
				s.mu.Unlock()
				if paused > 0 {
					log.Printf("#%d: failure_mode=halt — paused %d downstream queued item(s) (run_id=%s)",
						item.Number, paused, reason.FailedRunID)
				}
			} else {
				log.Printf("#%d: failure_mode=%s, kind=%q — leaving queue running after terminal failure",
					item.Number, mode, terminalFailureKind)
			}
		}
		removeCurrentRunSidecar(workspaceRoot)

		// ORDER: the worktree goes first, then the branch (#1561).
		//
		// git refuses to delete a branch a worktree still has checked out, and on
		// the success path the run's OWN worktree is holding it — so with the
		// branch delete first, `git branch -D` failed on every successful run,
		// after the remote copy had already been deleted unconditionally. The
		// extension has always done it this way round and says why:
		// "a live worktree blocks the branch delete, so order matters"
		// (ConcurrentPipelineManager.cleanupSlot, legacy issue 3969). This brings
		// Go into line with it.

		// Remove the worktree for every terminal outcome — merged, failed,
		// abandoned/discarded — not only on success (#106). CleanupWorktree
		// itself preserves a worktree with uncommitted tracked changes (logs
		// SkipDirty and returns without removing), so a failed run a developer
		// still needs to inspect is never silently destroyed here.
		//
		// Except a run paused by cancellation (#2258): run-state resumes it at
		// the interrupted stage, and that stage's inputs live in this worktree. A
		// run held for a funding decision (#4245) resumes the same way.
		// A branch_forked run's verified tip would survive cleanup only as an
		// unreferenced object (#2699). Pin it outside refs/heads/ first, then
		// raise the one Action Center card naming the ref and the SHA — for
		// the pre-flight and the push-time paths alike.
		if terminalFailureKind == TerminalKindBranchForked {
			s.preserveBranchForkedRun(ctx, item, runtime, workspaceRoot, branchForkEvidence)
		}

		if s.execMgr != nil {
			if !pipelineSuccess && (ctx.Err() != nil || hold != "") {
				log.Printf("#%d: run paused — keeping its worktree for the resume", item.Number)
			} else if err := s.execMgr.CleanupWorktree(item.Repo, item.Number); err != nil {
				log.Printf("#%d: worktree cleanup failed: %v", item.Number, err)
			}
			// The run's OpenCode per-run root goes at every terminal outcome
			// too, with the session database and transcripts in it (ADR-022
			// § 22). Unlike the worktree nothing in it is worth keeping for
			// inspection: the stage's output is already captured.
			// A failed run keeps its session database and logs first (#2171).
			if !pipelineSuccess {
				s.execMgr.PreserveOpenCodeFailureEvidence(runtime.RunID, fmt.Sprintf("#%d", item.Number))
			}
			if err := s.execMgr.CleanupOpenCodeRunRoot(runtime.RunID); err != nil {
				log.Printf("#%d: opencode per-run root cleanup failed: %v", item.Number, err)
			}
		}

		// Clean up the feature branch after the pipeline completes.
		//
		// A shipped run's branch is spent: the PR merged, so origin's copy and
		// the local ref both go. A FAILED run is the #163 case and is handled
		// deliberately, because the pre-fix behaviour here was to delete origin's
		// copy unconditionally — which is wrong in both directions. It destroys
		// the remote branch of an open PR that is holding the work, and (because
		// the branch name was only ever looked up in the main workspace root, so
		// every worktree-isolated run resolved "") it in practice deleted nothing
		// at all, leaving a killed stage's pushed commit orphaned on origin to
		// fork the branch on the next attempt.
		//
		// So: PR present → keep origin's copy, drop only the local ref. No PR →
		// ReclaimOrphanedRemoteBranch, which drops origin's copy ONLY when its
		// head is contained in this run's local history (proof the pipeline
		// pushed it) and leaves anyone else's commit standing for the next
		// attempt's fork pre-flight to report.
		if branchName := resolveFeatureBranch(runtime, workspaceRoot, item.Number); branchName != "" && s.execMgr != nil {
			switch {
			case pipelineSuccess:
				// Content-diff gate before any local branch delete (#106): even
				// on the success path, never hand CleanupBranch's unconditional
				// `git branch -D` a branch that isn't actually merged into the
				// default branch — reuses the same squash-merge-safe check the
				// worktree reclamation sweep relies on.
				// Log what HAPPENED, not what was attempted (#1561). The
				// local delete soft-fails by design — git refuses to delete a
				// branch a worktree still holds, and that is not a reason to
				// fail a shipped run — but the remote copy is deleted FIRST
				// and unconditionally, so a failed local delete leaves the two
				// sides asymmetric. Reporting "cleaned up feature branch" for
				// that state told the reader the opposite of the WARN printed
				// two lines above it.
				res, err := s.execMgr.CleanupBranchAndRemoteIfMerged(item.Repo, branchName)
				if err != nil {
					log.Printf("#%d: branch cleanup failed for %s: %v", item.Number, branchName, err)
				} else {
					log.Printf("#%d: %s", item.Number, describeShippedBranchCleanup(branchName, res))
				}
			case LoadPRURL(stageWorkspace(runtime, workspaceRoot), item.Number) != "":
				log.Printf("#%d: run failed but PR exists — keeping origin/%s (the PR holds the work), dropping local ref only",
					item.Number, branchName)
				_, _ = s.execMgr.CleanupLocalBranch(item.Repo, branchName)
			default:
				// Reclaim from the repo root, not the worktree: linked worktrees
				// share the ref store and object database, so the branch tip is
				// resolvable from either — but the worktree may already have been
				// pruned by the time this runs, and the repo root has not.
				res := ReclaimOrphanedRemoteBranch(context.Background(), workspaceRoot, branchName)
				if res.Deleted {
					log.Printf("#%d: orphaned-push reclamation — %s", item.Number, res.Reason)
				} else {
					log.Printf("#%d: orphaned-push reclamation declined — %s", item.Number, res.Reason)
				}
				_, _ = s.execMgr.CleanupLocalBranch(item.Repo, branchName)
			}
		}

		// Issue #3685: a run that ends without success never reaches the
		// post-merge followup-materialize stage, so file its discovered work
		// here, before the board revert and the seal clear the run's state.
		// Best-effort: a failure is logged and never changes the terminal kind.
		if !pipelineSuccess {
			s.materializeOnRunEnd(stageWorkspace(runtime, workspaceRoot), item.Repo, item.Number)
		}

		// Revert board status on failure so the autonomous scheduler can re-dispatch.
		// Skips revert if issue is already "In Review" (PR was opened before failure),
		// if its current status cannot be read (FailPipeline reports why), or if
		// configured as "unchanged" (legacy behavior), or if shouldSkipBoardRevert
		// (above runPipeline) says this failure's cause must not be relitigated
		// by a re-dispatch — see its doc comment for the five reasons.
		skipBoardRevert := shouldSkipBoardRevert(workRecovered, terminalFailureKind, snap.MergedCommitSha)
		if !pipelineSuccess && !skipBoardRevert && s.stateSvc != nil && s.onFailureStatus != "unchanged" {
			var targetStatus state.BoardStatus
			switch s.onFailureStatus {
			case "backlog":
				targetStatus = state.StatusBacklog
			default: // "ready"
				targetStatus = state.StatusReady
			}
			moved, err := s.stateSvc.FailPipeline(context.Background(), item.ID, targetStatus)
			if err != nil {
				log.Printf("#%d: failed to revert board status after pipeline failure: %v", item.Number, err)
			} else if moved {
				log.Printf("#%d: pipeline failed — moved issue back to %s on project board", item.Number, targetStatus)
			} else {
				log.Printf("#%d: pipeline failed — issue is In Review, leaving board status unchanged", item.Number)
			}
		}

		// SEAL AND REMOVE — claim step 4 (ADR-017 Decision 5, #440), the second
		// half of the parity this path was missing. LAST in the defer, after
		// every piece of terminal bookkeeping above has run: the record, the
		// outcome, the branch and worktree cleanup and the board revert all
		// still need a runtime they can persist, and the seal is the operation
		// that ends writing. Sealing earlier would turn each of those persists
		// into an ErrRunSealed no-op.
		//
		// THE PATH IS THE IDENTITY. SnapshotFilename composes this run's own
		// runId, so the remove cannot take a successor's file even in
		// principle — the property that makes this safe to do on a path where
		// a re-dispatch of the same issue may already be running.
		//
		// Rooted at workspaceRoot, which in runPipeline is s.runRoot(item.Repo)
		// — the run's OWN repo root, not the scheduler's launch root. That is
		// the directory every other persist on this path writes to, and since
		// #410 it is also the in-flight source ActiveIssuesFromSnapshots scans.
		// Sealing anywhere else would leave the real snapshot behind and remove
		// nothing.
		//
		// Best-effort with three distinct outcomes, kept distinct in the log
		// because they leave three different things on disk (the extension
		// path's seal at internal/ipc/server.go makes the same three-way
		// distinction, and for the same reason).
		if stateDir, dirErr := layout.PipelineStateDir(workspaceRoot); dirErr == nil {
			if err := runtime.SealAndRemove(stateDir); err != nil {
				switch {
				case errors.Is(err, state.ErrNotRunOwner):
					// NOT A FAILURE — the correct refusal (#557). The snapshot
					// belongs to a live foreign process; sealing would remove a
					// file whose owner re-creates it at its next persist,
					// resurrecting the run.
					log.Printf("#%d: DECLINED to seal run %s — its snapshot belongs to a live owner process, not to this one: %v",
						item.Number, snap.RunID, err)
				case errors.Is(err, state.ErrSealWriteFailed):
					// The terminal marker never reached disk, but the seal is
					// latched and the stale NON-TERMINAL snapshot was removed
					// rather than left for a restart to rehydrate.
					log.Printf("#%d: seal for run %s could NOT WRITE the terminal marker; the stale snapshot was removed instead (non-fatal): %v",
						item.Number, snap.RunID, err)
				case errors.Is(err, state.ErrNoRunIdentity):
					// A run refused at the identity preflight never persisted a
					// snapshot under a composed name, so there is nothing to
					// seal. Expected, not a defect.
					log.Printf("#%d: no run identity — nothing to seal (the run was refused before it persisted): %v",
						item.Number, err)
				default:
					// The file on disk DOES carry `terminal: true`; only its
					// removal failed. Adoption refuses that snapshot and the
					// reconciler removes it without emitting.
					log.Printf("#%d: seal-and-remove for run %s failed AFTER the snapshot was terminal-marked (non-fatal): %v",
						item.Number, snap.RunID, err)
				}
			}
		}
	}()
	// terminal-parity:end runPipeline-terminal-defer

	// Set board status to In Progress (non-fatal: board sync failure should not abort pipeline)
	if s.stateSvc != nil {
		if err := s.stateSvc.StartPipeline(ctx, item.ID, state.StageIssuePickup); err != nil {
			log.Printf("#%d: board sync unavailable, continuing: %v", item.Number, err)
		}
	}

	// Repo-root preflight (#882): refuse a run whose TARGET repo has no
	// resolvable filesystem root. Everything downstream — the worktree, the
	// epic base branch (created from a default branch and PUSHED to a remote),
	// the trace, the history record — is rooted at the value resolved above. If
	// that value is not the target repo's root it is some OTHER real
	// repository's root, and the run publishes work into a project it has
	// nothing to do with. Refusing books the failure through the terminal
	// funnel exactly as the run-identity, license and identity preflights do.
	if runRootErr != nil {
		reason := "repo root preflight: " + runRootErr.Error()
		log.Printf("#%d: %s", item.Number, reason)
		runtime.SetStageError("pipeline-start", reason)
		s.emitStateChanged(item.Repo, item.Number, runtime)
		return // Pipeline blocked by repo-root check
	}

	// Run-identity preflight (ADR-017 step 0b): refuse a run whose identity is
	// not a canonical run identity. Every store this run would write — exit
	// records, telemetry, the V3 record — is keyed by run_id, and every stage
	// would dispatch without one. The mint above records its failure instead of
	// returning, because a return there sits above the terminal defer; refusing
	// here books the failure exactly as a license or identity block is booked.
	// First of the three preflights because it is the only one that costs
	// nothing to check.
	//
	// THE PREDICATE IS runstate.IsIdentity, NOT `== ""` (ADR-017 Decision 1).
	// The resolution above already ignores a non-identity from either borrowed
	// source, so this branch should be unreachable for a present-but-invalid
	// id — which is exactly why it must exist: if any future path ever seeds
	// one, the run fails LOUDLY here, through the terminal funnel (booked,
	// board reset, concurrency slot released) instead of running to completion
	// while every single Persist is silently refused at the state sink.
	if !runstate.IsIdentity(runtime.RunID) {
		reason := "run identity preflight: no run_id resolved for this run"
		if runtime.RunID != "" {
			reason = fmt.Sprintf("run identity preflight: run_id %q is not a canonical run identity", runtime.RunID)
		}
		if runIDMintErr != nil {
			reason = fmt.Sprintf("run identity preflight: cannot mint a run_id: %v", runIDMintErr)
		}
		log.Printf("#%d: %s", item.Number, reason)
		runtime.SetStageError("pipeline-start", reason)
		s.emitStateChanged(item.Repo, item.Number, runtime)
		return // Pipeline blocked by run-identity check
	}
	// License preflight check (before any stage)
	allowed, tier := s.preflightLicense(ctx, item, runtime)
	if !allowed {
		return // Pipeline blocked by license check
	}

	// Identity preflight check (#4068): assert the resolved per-repo identity
	// has push (and admin/bypass when a review ruleset gates the branch) on the
	// target repo BEFORE any stage runs. Fail fast with a surfaced reason rather
	// than producing an un-mergeable PR as the wrong (read-only) user.
	if ok, _ := s.preflightIdentity(ctx, item, runtime); !ok {
		return // Pipeline blocked by identity check
	}

	// Issue #3542: resolve the USD budget ceiling once per run — it is config,
	// not runtime state, so re-reading it inside the stall-kill retry path
	// would just re-parse the same file.
	pipelineBudgetCeilingUSD := PipelineBudgetCeilingUSD(workspaceRoot)

	stages := []state.PipelineStage{
		state.StageIssuePickup,
		state.StageFeaturePlanning,
		state.StageFeatureDev,
		state.StageFeatureValidate,
		state.StagePRCreate,
		state.StagePRMerge,
	}

	// A Dependabot REMEDIATION PULL REQUEST skips feature-planning and
	// feature-dev. The decision, the skip bookkeeping and the trace emission are
	// all inside applyDependabotFastTrack rather than inlined here, so a test
	// that calls it observes the same code the run does — see the seam note on
	// the function.
	stages = applyDependabotFastTrack(item, stages, runtime, tracer)

	// Post-merge filers: spike-materialize on spikes, then followup-materialize
	// on every issue (#3054, #480).
	stages = appendPostMergeStages(item, stages)

	// Routing fast-track (#4126): honor the deterministic routing Decision and
	// skip the stages it marks skippable, on top of any Dependabot/spike
	// adjustments above. deriveRoutingDecision re-derives from the item's
	// labels/board fields + the repo's routing config (force_full_pipeline +
	// change_rules, #4125) rather than trusting the AI-authored skip_stages in
	// issue-{N}.json — so the risk_high floor, force_full_pipeline override, and
	// config-driven change_rules all flow through deterministically. Skipped
	// stages are marked via runtime.SkipStage so they still count toward success
	// (completed + skipped == STAGE_ORDER). Only feature-planning and
	// feature-validate are skippable here; feature-dev/pr-create/pr-merge always
	// run so every pipeline still produces and merges a PR.
	routingDecision := deriveRoutingDecision(workspaceRoot, item)
	// Trace the deterministic change-class / fast-track resolution with the
	// matched rule and full rationale (#179), regardless of whether it skips
	// anything — "no fast-track" is a decision too.
	tracer.Emit(trace.KindChangeClass, "", trace.ChangeClassPayload{
		SuggestedRoute:    routingDecision.SuggestedRoute,
		MatchedChangeRule: routingDecision.MatchedChangeRule,
		SkipStages:        routingDecision.SkipStages,
		Rationale:         routingDecision.Rationale,
		RiskHigh:          routingDecision.RiskHigh,
		RiskReasons:       routingDecision.RiskReasons,
		ChangeType:        routingDecision.ChangeType,
		ComplexityScore:   routingDecision.ComplexityScore,
	})
	// High-risk model floor: feature-dev and feature-validate dispatch on at
	// least Opus for a risk_high issue, applied with the minimum_model floors
	// so the performance mode's ceiling still caps it.
	modelFloors = raiseRiskFloors(modelFloors, routingDecision)
	if routingDecision.MatchedChangeRule == "" && !routingDecision.RiskHigh {
		// Distinguishable from a matched rule (#1968): no rule matched, so the
		// route skips nothing.
		log.Printf("#%d: routing %q: no change rule matched — running the full stage list",
			item.Number, routingDecision.SuggestedRoute)
	}
	if skips := schedulerSkippableStages(routingDecision.SkipStages); len(skips) > 0 {
		kept := make([]state.PipelineStage, 0, len(stages))
		for _, st := range stages {
			if skips[st] {
				runtime.SkipStage(st)
				tracer.Emit(trace.KindStageSkip, string(st), trace.StageSkipPayload{
					Source:            "routing",
					Reason:            fmt.Sprintf("route %q skips %s", routingDecision.SuggestedRoute, st),
					MatchedChangeRule: routingDecision.MatchedChangeRule,
				})
				log.Printf("#%d: routing %q (rule=%q) — skipping %s stage",
					item.Number, routingDecision.SuggestedRoute, routingDecision.MatchedChangeRule, st)
				continue
			}
			kept = append(kept, st)
		}
		stages = kept
	}

	// The per-repo merge lock serializes pr-merge across parallel pipelines for
	// the same repo. It is held ONLY while the pr-merge stage runs — not across
	// the whole pipeline — because a stage can rewind out of pr-merge (e.g.
	// conflict-recovery rewinds pr-merge → feature-dev, #4072) and later re-enter
	// it. A function-scoped `defer Unlock()` would (a) self-deadlock on the
	// non-reentrant mutex when pr-merge is re-entered within one run, and (b)
	// block other issues' merges while this one redoes feature-dev. heldMergeLock
	// tracks the single lock this goroutine holds; releaseMergeLock drops it.
	var heldMergeLock *sync.Mutex
	releaseMergeLock := func() {
		if heldMergeLock != nil {
			heldMergeLock.Unlock()
			heldMergeLock = nil
		}
	}
	defer releaseMergeLock() // safety net: release on any return path

	// Carries the file-named terminal reason captured when the conflict-recovery
	// bound is exhausted, applied at the terminal SetStageError so the failure
	// names the conflicting files even on the skill-crash path where the on-disk
	// escalation never fired. Hoisted OUT of the loop so a model-escalation
	// `continue` (which re-runs the SAME stage) does not discard it;
	// conflictExhaustionStage scopes it to its stage so it can never bleed into a
	// later stage's terminal failure (#4072 review).
	conflictExhaustionReason := ""
	conflictExhaustionStage := state.PipelineStage("")

	// Records WHICH #3873 non-terminal reconcile arm (if any) ended this run, so
	// the completion block below can pick the run's terminal board status per-arm
	// (#398). Hoisted OUT of the loop for exactly that reason: the per-iteration
	// reconciledNonTerminal flag dies with the iteration that breaks the loop,
	// and the completion block runs after it. reconcileNone — the zero value —
	// is every normal completion.
	reconciledArm := reconcileNone

	// Durable run-state (#1964): record the run as running — or resume the
	// paused/interrupted attempt of this issue and re-enter at its recorded
	// stage — and book the terminal transition when the run returns. The
	// defer runs before the terminal defer above (LIFO), after every return
	// path below has settled pipelineSuccess.
	lifecycle, resumeFrom := beginRunLifecycle(workspaceRoot, item.Number,
		resolveFeatureBranch(runtime, workspaceRoot, item.Number))
	// Prepare the run's skill snapshot before its first render (#2813). Only
	// beginRunLifecycle knows whether this run resumed a paused or interrupted
	// record of THIS issue; when it did, the run adopts its run-start copy under
	// whatever run ID it now carries, otherwise it discards the issue's copies
	// and renders current skills.
	resetSkillSnapshotForRun(workspaceRoot, item.Number, runtime.RunID, lifecycle.resumed)
	defer func() {
		hold := s.providerKeyHoldOf(runtime.RunID)
		lifecycle.finish(ctx, pipelineSuccess, hold)
		// A run that will not resume no longer needs its skill snapshot (#2813);
		// an interrupted or held (paused) run keeps it for the resume to adopt.
		if pipelineSuccess || ctx.Err() == nil && hold == "" {
			dropSkillSnapshot(workspaceRoot, item.Number)
		}
	}()

	stageIdx := resumeStageIndex(stages, resumeFrom)
	// A dispatch carrying the issue's open PR (#2541) starts at pr-merge
	// instead of re-running pickup→validate on shipped work.
	if stageIdx == 0 {
		if i := dispatchedPRResumeIndex(ctx, stages, workspaceRoot, item.Repo, item.Number, item.OpenPRNumber); i > 0 {
			log.Printf("#%d: skipping %v — %s", item.Number, stages[:i], dispatchedPRResumeReason)
			stageIdx = i
			runtime.SetResumedAtMerge()
		}
	}
	if stageIdx > 0 {
		log.Printf("#%d: resuming at %s — skipping %v, completed by an earlier attempt of this run",
			item.Number, stages[stageIdx], stages[:stageIdx])
		if b := resolveFeatureBranch(runtime, workspaceRoot, item.Number); b != "" {
			runtime.SetBranch(b)
		}
	}
	// Every dispatched run works in its own linked worktree (#2258). The run
	// worktree used to be provisioned lazily, inside the first dispatch or the
	// deterministic issue-pickup hook, and only when a Go-side adapter was
	// configured. A run with no adapter (IPC mode) — observed on a trivial /
	// docs-only fast-track route (#1907) — never got one: every stage was
	// dispatched with the workspace root as its working directory, so it ran
	// in, and its recovery committed into, the operator's primary checkout.
	// Provision it once, here, before any stage runs, and refuse the run when
	// that fails rather than fall back to the primary checkout. A repo root
	// that is not a git work tree is no checkout at all, so there is nothing to
	// isolate and nothing a worktree could be added from.
	if stageIdx < len(stages) && s.execMgr != nil && isGitWorkTree(s.execMgr.RepoRoot(item.Repo)) {
		if _, reason := s.runWorktree(runtime, item); reason != "" {
			terminalFailureKind, workRecovered = s.refusePreDispatch(item, runtime, workspaceRoot, stages[stageIdx], tracer,
				"run-worktree-preflight",
				fmt.Sprintf("run worktree unavailable (%s) — refusing to run stages in the primary checkout %s", reason, workspaceRoot))
			return
		}
	}
	// A re-dispatch whose dev work survived starts at feature-validate (#2730).
	// This asks after provisioning because the answer depends on the run's
	// worktree: the workspace root is the primary checkout, not the issue branch.
	if stageIdx == 0 {
		runWorkspace := stageWorkspace(runtime, workspaceRoot)
		if i, reason := preservedWorkResumeIndex(ctx, stages, runWorkspace, item.Number); i > 0 {
			log.Printf("#%d: skipping %v — resuming from preserved work: %s", item.Number, stages[:i], reason)
			stageIdx = i
			if b := resolveFeatureBranch(runtime, workspaceRoot, item.Number); b != "" {
				runtime.SetBranch(b)
			}
		}
	}
	// A re-dispatch reuses the surviving worktree as it was, so a blocker that
	// has since merged stays invisible and the run re-blocks on landed work
	// (#2897). Merge the base in before the first stage. This runs after the
	// preserved-resume decision, which counts the branch's own commits, and is
	// skipped at a pr-merge resume, whose stage owns bringing an open PR up to
	// date. A fresh worktree is level with its base, so it costs one fetch.
	if stageIdx < len(stages) && runtime.WorktreeDir != "" && stages[stageIdx] != state.StagePRMerge {
		if _, reason := refreshRunBase(ctx, item.Number, runtime.WorktreeDir); reason != "" {
			_, workRecovered = s.refusePreDispatch(item, runtime, workspaceRoot, stages[stageIdx], tracer,
				"base-refresh", reason)
			terminalFailureKind = refreshStopKind(reason)
			return
		}
	}
	// A re-admitted partial delivery (#3160): the remainder its comment lists
	// is the run's whole scope. Only a run that still has feature-dev ahead of
	// it can use a scope, so a pr-merge or later resume makes no forge read.
	if stagesInclude(stages[stageIdx:], state.StageFeatureDev) {
		s.scopePartialRerun(ctx, runtime, item, stageWorkspace(runtime, workspaceRoot))
	}

	// One blocked-outcome re-check per run (#2897), so a blocker that stays
	// closed cannot re-run a stage forever.
	blockerRechecked := false

	// One billing-fallback retry per run (#4232): a stored key the provider
	// rejected for billing is exhausted, and on_exhausted: fallback re-runs
	// the stage once on the default login (under ask, #4245, the re-run meets
	// the key gate, which holds it for the operator). The second rejection — on the
	// default login, with no key to fall back from — parks like any other.
	providerBillingRetried := false

	// One extra feature-dev lap per run when a partial re-run's feature-dev
	// ignores an operator-revised plan (#3163); relapNote restates the rule
	// in that lap's prompt.
	operatorRelapped := false
	relapNote := ""

	// The first feature-dev dispatch of a run archives the dev-{N}.json an
	// earlier run left (#3081), so this run never inherits that handoff. A
	// later feature-dev lap in the same run (a validate backtrack) keeps the
	// handoff this run wrote. A run that enters past feature-dev (a resume
	// or a dispatched PR) already owns its dev handoff, so it never archives.
	priorDevArchived := startsPastFeatureDev(stages, stageIdx)

	// A run entering at or before feature-planning (a card retry) is a fresh
	// attempt: archive every handoff an earlier attempt left for the stages
	// after planning, keeping only the operator's steer (#3565).
	// Success also stands in for the dispatch-time dev archive (#3081)
	// below, so a later feature-dev lap keeps the dev handoff this run
	// writes. After an error that archive still runs once.
	if startsAtOrBeforeFeaturePlanning(stages, stageIdx) {
		archived, err := archivePriorAttemptHandoffs(stageWorkspace(runtime, workspaceRoot), item.Number, time.Now())
		for _, a := range archived {
			log.Printf("#%d: archived prior attempt's handoff to %s (#3565)", item.Number, a)
		}
		if err != nil {
			log.Printf("#%d: could not archive every prior attempt handoff: %v", item.Number, err)
		} else {
			priorDevArchived = true
		}
	}

	// Endpoint-aware OpenCode dispatch (#1679): the slot a stage holds on a
	// declared endpoint, the endpoints it has lost, and how often it has
	// failed over. Reset whenever the loop moves to another stage.
	var endpointHeld endpointLease
	defer func() { endpointHeld.Release() }()
	var endpointStage state.PipelineStage
	endpointLost := map[string]bool{}
	endpointFailovers := 0
	endpointFailoverFrom := ""

	// The pre-flight estimate rides the run's first stage_started only
	// (#3455, #3496). It is computed once at dispatch, whether or not
	// telemetry is on, and kept on the runtime so telemetry and the history
	// record carry the one figure the run was dispatched against (#4144).
	preflightEstimateSent := false
	runtime.SetBudgetEstimate(preflightBudgetEstimate(
		completedRunCosts(workspaceRoot),
		s.runSizeResolution(item, runtime, workspaceRoot).Size,
		s.preflightProvider(runtime), pipelineBudgetCeilingUSD))

	for stageIdx < len(stages) {
		stage := stages[stageIdx]
		if stage != endpointStage {
			endpointStage = stage
			endpointLost = map[string]bool{}
			endpointFailovers = 0
			endpointFailoverFrom = ""
		}
		endpointHeld.Release()

		// Drop a conflict-exhaustion reason captured for a different stage (a
		// model-escalation retry stays on the same stage and must keep it).
		if conflictExhaustionReason != "" && stage != conflictExhaustionStage {
			conflictExhaustionReason = ""
		}

		select {
		case <-ctx.Done():
			return
		default:
		}

		// followup-materialize (#480) runs on every issue, so it must not
		// spend a dispatch to find an empty capture: skip it deterministically
		// when the run recorded no discoveries.
		if stage == state.StageFollowupMaterialize && !followupCaptureHasRecords(stageWorkspace(runtime, workspaceRoot), item.Number) {
			runtime.SkipStage(stage)
			recordFollowupSkip(tracer, item.Number)
			stageIdx++
			continue
		}

		// Stage-boundary issue-state check (#3151): an issue closed after
		// pickup ends the run as issue_closed — the same non-failure booking
		// pickup's own closed check gets — instead of spending the next stage
		// and holding the repository's slot. Skipped for issue-pickup and once
		// this run has merged; fails open on a read error.
		if closed, detail := s.issueClosedAtBoundary(ctx, item, stage, runtime); closed {
			log.Printf("#%d: %s — ending the run before dispatch", item.Number, detail)
			runtime.BeginStage(stage)
			runtime.SetStageError(stage, detail)
			s.emitStateChanged(item.Repo, item.Number, runtime)
			terminalFailureKind = TerminalKindIssueClosed
			return
		}

		// No-diff boundary before pr-create (#3269): a run whose feature-dev
		// and feature-validate left the branch level with its base, with
		// criteria still open, has nothing to open a PR for. It ends here as a
		// no-op booked not_pipeline_actionable (no lifetime-cap increment)
		// rather than reaching pr-create.
		if stage == state.StagePRCreate {
			if detail, stopped := s.stopNoDiffBeforePRCreate(ctx, item, stageWorkspace(runtime, workspaceRoot)); stopped {
				runtime.BeginStage(stage)
				runtime.SetStageError(stage, detail)
				if runtime.PartialRerunScope() != nil {
					runtime.MarkPartialNoOp()
				}
				s.emitStateChanged(item.Repo, item.Number, runtime)
				terminalFailureKind = TerminalKindNotPipelineActionable
				return
			}
		}

		lifecycle.stage(stage, runtime.FeatureBranch())

		// For merge stage, acquire the per-repo lock; for any other stage, drop a
		// lock still held from a prior pr-merge iteration that rewound away.
		if stage == state.StagePRMerge {
			if heldMergeLock == nil {
				lock := s.getMergeLock(item.Repo)
				lock.Lock()
				heldMergeLock = lock
			}
		} else {
			releaseMergeLock()
		}

		// Check pipeline budget before running stage
		budgetDecision := s.budgetEngine.CheckPipelineBudget()
		if budgetDecision.ShouldTerminate {
			log.Printf("#%d: pipeline budget exceeded (%d tokens > %d ceiling, $%.4f accumulated, mode=%s) — aborting",
				item.Number, budgetDecision.UsedTokens, budgetDecision.CeilingTokens, runtime.TotalCostUSD, budgetDecision.PerformanceMode)
			// Enter the stage before failing it (mirrors the branch-fork
			// preflight below). Nothing is dispatched — the point is that no
			// tokens are spent — but every snap.Stage-keyed reader (IPC
			// terminal-notify, the exit-record fallback, outcome recording,
			// autonomous reporting) derives "what went wrong" from the
			// CURRENT stage: without this, StageErrors keys the budget
			// refusal under the refused stage while snap.Stage still names
			// the PREVIOUS one, and every one of those readers misses it.
			runtime.BeginStage(stage)
			runtime.SetStageError(stage, budgetDecision.Reason)
			s.emitStateChanged(item.Repo, item.Number, runtime)
			// Issue #3001: record the terminal kind so the V3 record names what
			// stopped the run, not just "failed".
			terminalFailureKind = TerminalKindBudgetExceeded
			// Action Center budget-ceiling producer (ADR 015 §F #4): surface an
			// approve card offering budget.raiseCeiling (a runtime override that
			// PipelineBudgetCeilingUSD honors) + retry, or halt. Propose a 50%
			// raise above the current ceiling, floored above the current spend.
			proposed := ProposedCeilingUSD(PipelineBudgetCeilingUSD(workspaceRoot), runtime.TotalCostUSD)
			s.raiseBudgetCeilingHit(item.Repo, item.Number, runtime.RunID, runtime.TotalCostUSD, proposed)
			return
		}
		if budgetDecision.ShouldWarn {
			log.Printf("#%d: pipeline budget warning: %s (mode=%s)", item.Number, budgetDecision.Reason, budgetDecision.PerformanceMode)
		}

		// Eligibility re-check (#2130), before every stage and on a fresh
		// cache: the dispatch-time decision cannot see an edit made while the
		// run is in flight, and every stage reads the issue again. Booked like
		// the budget refusal above: the stage is entered, then failed, before
		// anything is dispatched.
		if d := s.stageEligibility(ctx, item); !d.Eligible {
			reason := "eligibility: " + d.Reason
			log.Printf("#%d: stopping before %s — %s", item.Number, stage, reason)
			runtime.BeginStage(stage)
			runtime.SetStageError(stage, reason)
			s.emitStateChanged(item.Repo, item.Number, runtime)
			return
		}

		// Validate context prerequisite (previous stage output exists). Resolve
		// the prerequisite skip-aware (#4126): when the immediate prior stage was
		// skipped (docs-only skips planning + validate) its context was never
		// written, so consume the nearest upstream stage that actually ran. Check
		// in the worktree where the stage executed, not the main root.
		prereqCtxType, prereqCtxOK := effectivePrereqContextType(stage, runtime)
		if prereqCtxOK {
			ctxPath, ctxErr := stagecontext.ContextPath(stageWorkspace(runtime, workspaceRoot), item.Number, prereqCtxType)
			if ctxErr != nil {
				ctxPath = ctxErr.Error()
			}
			if _, err := os.Stat(ctxPath); ctxErr != nil || os.IsNotExist(err) {
				// "missing prerequisite" is load-bearing prose, not decoration
				// (#620): internal/terminalkind/table.json already routes it to
				// validation_error, and the corpus row that pins it names THIS
				// producer ("the stage pre-condition check that refuses to run a
				// stage whose input context is absent"). Keeping the phrase means
				// the explicit kind set below and every independent
				// re-derivation from the text — autonomous.go's
				// onPipelineComplete wrapper, NotifyComplete's defense-in-depth
				// re-classify — land on the same answer instead of disagreeing.
				reason := fmt.Sprintf(
					"missing prerequisite: stage %s needs the %s context (resolved skip-aware) and %s does not exist",
					stage, prereqCtxType, ctxPath)
				// Pre-#620 this was `log.Printf(...); return` — no BeginStage,
				// no SetStageError, no kind — so the terminal defer's
				// ClassifyTerminalKind("") produced "" and the run was booked
				// terminal with an empty cause. refusePreDispatch books all
				// three, and rescues any uncommitted work first: booking a kind
				// is what disables the defer's own #3542 rescue, so the rescue
				// has to happen on this side of the return.
				terminalFailureKind, workRecovered = s.refusePreDispatch(item, runtime, workspaceRoot, stage, tracer,
					"prerequisite-preflight", reason)
				return // Pipeline failed — missing prerequisite
			}
		}

		// Branch-fork pre-flight (#163). One `git ls-remote` at the stage
		// boundary, before a single token is spent. If the remote branch head is
		// not reachable from the local tip, the branch has forked and every push
		// this run makes is already doomed — pre-fix that was discovered at push
		// time, i.e. after a full pipeline had regenerated the whole
		// implementation (~$25) to reach a guaranteed rejection, once per retry
		// cycle. See branchForkPreflightApplies for which stages it gates, and
		// CheckBranchFork for why every non-answer (offline, no origin) is
		// fail-open — an unreachable remote must never manufacture a block.
		if branchForkPreflightApplies(stage) {
			if branch := resolveFeatureBranch(runtime, workspaceRoot, item.Number); branch != "" {
				fork := CheckBranchFork(ctx, stageWorkspace(runtime, workspaceRoot), branch)
				if fork.Forked() {
					// A self-fork (#2699) — origin carries no change the local
					// tree lacks — is recovered by a commit descending
					// from origin's tip and a plain push. A genuine fork falls
					// through to the block below unchanged.
					ws := stageWorkspace(runtime, workspaceRoot)
					rec := ReconcileSelfFork(ctx, ws, branch)
					if rec.Outcome != SelfForkRecovered {
						log.Printf("#%d: self-fork not recovered (%s): %s", item.Number, rec.Outcome, rec.Detail)
					} else {
						if _, _, err := runGit(ctx, ws, "push", "origin", "refs/heads/"+branch+":refs/heads/"+branch); err == nil {
							log.Printf("#%d: [self-fork-recovered] %s", item.Number, rec.Detail)
							fork = CheckBranchFork(ctx, ws, branch)
						} else {
							// Put the branch back so the block below pins the tip
							// the stage produced, not the unpushed recovery commit.
							log.Printf("#%d: self-fork recovery push failed: %v", item.Number, err)
							if rbErr := RollbackSelfFork(ctx, ws, rec); rbErr != nil {
								log.Printf("#%d: self-fork rollback failed: %v", item.Number, rbErr)
							}
						}
					}
				}
				if fork.Forked() {
					reason := fmt.Sprintf("[branch-forked] %s", fork.Detail)
					log.Printf("#%d: stage %s blocked before dispatch — %s", item.Number, stage, reason)
					// Enter the stage before failing it. Nothing is dispatched
					// (the point is that no tokens are spent), but the run record
					// keys its failure detail off the CURRENT stage: without this
					// the record would name the terminal kind and drop the
					// sentence carrying the two SHAs — which is the only part a
					// post-mortem can act on.
					runtime.BeginStage(stage)
					runtime.SetStageError(stage, reason)
					terminalFailureKind = TerminalKindBranchForked
					s.emitStateChanged(item.Repo, item.Number, runtime)
					tracer.Emit(trace.KindStageSkip, string(stage), trace.StageSkipPayload{
						Source: "branch-fork-preflight",
						Reason: fork.Detail,
					})
					// The Action Center card is raised by the terminal block, after
					// the tip is pinned, so it can name the stranded ref (#2699).
					branchForkEvidence = fork
					return
				}
			}
		}

		// Per-stage adapter resolution (#54): only meaningful on the
		// Go-direct path (execMgr holds an adapter) and when the invocation
		// did not pin one via --adapter / NIGHTGAUGE_ADAPTER.
		//
		// Hoisted above the render (#79). Overlay keys are provider-scoped for
		// tier bands — Resolve matches a concrete id across providers, but
		// "sonnet" only inside one — so rendering before this ran keyed the
		// cascade off the PREVIOUS stage's adapter in a mixed-adapter pipeline.
		// The error is still consumed by the dispatch switch below, unchanged;
		// only the re-point moves, and it touches nothing but execMgr's adapter.
		var adapterResolveErr error
		// A cap-recovery hop (#1545) re-points the adapter even when the
		// invocation pinned one: `--adapter grok` states which provider to
		// PREFER, and a provider that has just refused the run for the next
		// seven days cannot be served by preferring it harder.
		capPin := runtime.CapAdapterPin()
		// A remote run request (#1656) pins the adapter and model for every
		// stage. A cap-hop still outranks it, as a hop: the requested pair
		// stays on the record untouched, and the hop is recorded beside it.
		requestedAdapter, requestedModel := runtime.RequestedPin()
		stagePin, stagePinSource := capPin, "cap-fallback"
		if capPin == "" && requestedAdapter != "" {
			stagePin, stagePinSource = requestedAdapter, "remote-request"
		}
		if (s.adapterExplicit == "" || stagePin != "") && s.execMgr != nil && s.execMgr.HasAdapter() {
			adapterResolveErr = s.applyStageAdapter(string(stage), workspaceRoot, stagePin, stagePinSource)
		}

		// Resolve the dispatch model BEFORE composing the skill (#79). Overlays
		// must key off the model that actually executes, not a configured tier
		// alias — so every escalation, floor, and downgrade below has to have
		// been applied by the time Render runs. The behavioral preamble still
		// applies after the prompt is assembled; only the resolution moves.
		// The run's routed tier is per stage for feature-dev: the Decision's
		// size can put implementation on Opus (routedStageModel), while every
		// other stage keeps the run-wide prediction.
		// Cache affinity (#55) reads what the previous dispatch left warm; a
		// requested model is dispatched as requested, so it gets no prior.
		var prior *affinityPrior
		if !(requestedModel != "" && capPin == "") {
			prior = dispatchAffinityPrior(runtime, s.currentAdapterName(), time.Now())
		}
		model, affinity := s.resolveDispatchModelWithAffinity(stage, item.Number, workspaceRoot,
			predictedModel, routingDecision, modelFloors, issueJobClass, modelLabels, prior)

		// Record the corpus's routing PREDICTION from the selection dispatch
		// just used (#2537): PlannedStageModel over the very inputs above, so
		// a pickup, a perf-mode re-route and a planner re-derivation are all
		// reflected, and prediction and dispatch cannot run different
		// selectors. Non-fatal: a missing context only loses the prediction.
		if stage == state.StageFeatureDev {
			planned := PlannedStageModel(workspaceRoot, stage, predictedModel,
				routingDecision, modelFloors, issueJobClass, modelLabels)
			if err := stampDispatchDevModel(workspaceRoot, stageWorkspace(runtime, workspaceRoot), item.Repo, item.Number, planned); err != nil {
				log.Printf("#%d: could not record dispatch_dev_model %q: %v", item.Number, planned, err)
			}
		}
		// The requested model is dispatched as requested: no escalation, floor
		// or descent rewrites it. After a cap-hop the run is on another
		// adapter, which the requested model does not name, so the ordinary
		// resolution applies there.
		// pinnedModel is the requested model while it is in force; every
		// mechanism below that would swap the model (the capacity soft-route,
		// the context-budget re-route) refuses the stage instead.
		pinnedModel := ""
		if requestedModel != "" && capPin == "" {
			model = requestedModel
			pinnedModel = requestedModel
		}

		// Compose SKILL.md through the one renderer (#78), overlay-aware (#79).
		// With no overlay files present this is byte-identical to a base-only
		// render: an unmatched key contributes nothing (ADR 016 §2).
		adapterName := ""
		if s.execMgr != nil && s.execMgr.HasAdapter() {
			adapterName = s.execMgr.AdapterName()
		}

		// An OpenCode stage never dispatches a tier: the router's haiku|sonnet
		// band names no provider, and the adapter never infers one (ADR-022
		// § 5). The operator's opencode.model names both, so a stage whose
		// model is not provider-qualified runs it, pinned: no tier the
		// capacity or context-budget routes would swap in can dispatch on
		// OpenCode either. A requested model (#1656) is already pinned.
		if adapterName == "opencode" && pinnedModel == "" {
			if configured := openCodeConfiguredModel(workspaceRoot, model); configured != "" {
				log.Printf("#%d: stage %s dispatches opencode.model %s in place of %s", item.Number, stage, configured, model)
				model, pinnedModel = configured, configured
			}
		}

		// Dispatch-time OpenCode readiness (#1646, ADR-022 § Endpoints):
		// before anything is created, probe the SPECIFIC local endpoint this
		// stage would dispatch to — never "some local server somewhere"
		// (2026-09-12 multiple-endpoints amendment). A slow-but-healthy local
		// model is not this check's business (#1657 watches liveness once
		// the stage is running); this refuses only a server that does not
		// answer or a model it has not loaded, before a subagent spawns and
		// the failure would otherwise land as a generic subagent_crash.
		//
		// Endpoint-aware dispatch (#1679): when other declared endpoints
		// serve the same model id, the stage runs on the healthy one with
		// the most free slots, waits for a slot when all are full, and is
		// refused as an environment failure naming every endpoint tried
		// when none is healthy. It never moves to a hosted provider.
		if adapterName == "opencode" {
			lease, verdict := s.acquireOpenCodeEndpoint(ctx, endpointRequest{
				WorktreeDir: workspaceRoot, Model: model, Repo: item.Repo, Issue: item.Number,
				Stage: stage, Exclude: endpointLost,
			})
			if !verdict.Ready {
				if ctx.Err() != nil {
					return // cancelled while waiting for a slot
				}
				reason := fmt.Sprintf("opencode readiness: %s", verdict.Reason)
				terminalFailureKind, workRecovered = s.refusePreDispatch(item, runtime, workspaceRoot, stage, tracer,
					"opencode-readiness", reason)
				// refusePreDispatch's own return is always
				// TerminalKindValidationError; this dispatch already knows the
				// precise environmental kind the probe found.
				terminalFailureKind = verdict.Kind
				return
			}
			endpointHeld = lease
			if lease.Endpoint != "" && lease.Model != model {
				log.Printf("#%d: stage %s dispatches %s on endpoint %s (endpoint-aware dispatch)",
					item.Number, stage, lease.Model, lease.Endpoint)
				model = lease.Model
				if pinnedModel != "" {
					pinnedModel = model
				}
			}
			if endpointFailoverFrom != "" && lease.Endpoint != "" {
				runtime.RecordEndpointFailover(stage, endpointFailoverFrom, lease.Endpoint)
				log.Printf("#%d: stage %s failed over from endpoint %s to %s", item.Number, stage, endpointFailoverFrom, lease.Endpoint)
				endpointFailoverFrom = ""
			}
		}

		// descentProvider names the provider this dispatch will execute on
		// (#611) — execMgr's adapter on the Go-direct path, and on the IPC
		// path what the adapter itself reported for this stage's previous
		// attempt. Both provider-scoped descent decisions below (the sticky
		// effort rung on the wire, and the ladder an API rejection walks) read
		// this ONE value, so a descent cannot be written under one provider
		// and read under another. See descentProviderForDispatch for why the
		// IPC arm is evidence rather than a re-derivation of the extension's
		// adapter resolution.
		descentProvider := descentProviderForDispatch(runtime, stage, adapterName)
		// model_routing.excluded_models / excluded_efforts (#2063): the
		// automatic selection above may not land on an excluded rung. A pinned
		// (requested or opencode-configured) model is explicit and passes.
		if pinnedModel == "" {
			eligible, exErr := eligibleDispatchModel(workspaceRoot, stage, model, descentProvider)
			if exErr != nil {
				terminalFailureKind, workRecovered = s.refusePreDispatch(item, runtime, workspaceRoot, stage, tracer,
					"no-eligible-rung", exErr.Error())
				return
			}
			if eligible != model {
				log.Printf("#%d: stage %s — model_routing exclusions moved %s → %s", item.Number, stage, model, eligible)
				model = eligible
			}
		}
		skillData, err := skillrender.Render(skillrender.Options{
			Stage:       string(stage),
			Model:       model,
			Adapter:     adapterName,
			SkillsRoots: stageSkillRoots(workspaceRoot, stageWorkspace(runtime, workspaceRoot), item.Number, runtime.RunID),
			Headless:    true, // every stage this dispatches runs non-interactively (#2390)
			Warn:        func(msg string) { log.Printf("#%d: %s", item.Number, msg) },
		})
		if err != nil {
			// A render failure means the stage has no prompt to dispatch: the
			// SKILL.md could not be located, read, or composed. Distinct from
			// the prerequisite refusal above on purpose (#620) — that one says
			// "the previous stage's handoff is missing" (look upstream), this
			// one says "this stage's skill did not compose" (look at the skills
			// tree / overlays / adapter). A shared generic string would put one
			// message on two different operator actions, which is the failure
			// mode this fix exists to remove, so the two never share prose.
			reason := fmt.Sprintf("skill render failed: stage %s could not compose its SKILL.md (model=%q, adapter=%q): %v",
				stage, model, adapterName, err)
			// Same three-part booking as the prerequisite refusal above, and
			// the same reason for doing the #3542 rescue on this side of the
			// return — with a sharper worked example. This site is reachable at
			// feature-validate, i.e. immediately after feature-dev, which does
			// not commit (AGENTS.md #1608). A broken overlay, a missing skills
			// root or an adapter mismatch there refuses the stage with the
			// entire implementation still uncommitted on disk. A dedicated
			// skill-render terminal kind would be truer than validation_error,
			// but it is a cross-surface change (terminalkind table + TS schema
			// + generated SDK mirror + FAILURE_TAXONOMY) and belongs in its own
			// issue.
			terminalFailureKind, workRecovered = s.refusePreDispatch(item, runtime, workspaceRoot, stage, tracer,
				"skill-render", reason)
			return
		}
		logResolvedSkillPath(item.Number, stage, skillData.SkillPath)

		// A model on a local OpenCode endpoint is in no registry, so
		// OverlayKeys resolves no window for it. Its window is the context
		// limit the dispatch's own OpenCode config is built with (#1651).
		// On the IPC path execMgr holds no adapter; a pinned run's adapter is
		// the requested one, so windows are resolved for the requested pair.
		windowAdapter := adapterName
		if windowAdapter == "" && pinnedModel != "" {
			windowAdapter = requestedAdapter
		}
		if skillData.ContextWindow <= 0 && windowAdapter == "opencode" {
			skillData.ContextWindow = openCodeDispatchWindow(ctx, workspaceRoot, model)
		}

		// Capacity-aware sizing (#1655): the issue's size against the cap the
		// ADR 023 capacity table gives the smallest window among this and the
		// remaining size-sensitive stages.
		capacity := s.enforceIssueCapacity(ctx, capacityDispatch{
			item: item, runtime: runtime, workspaceRoot: workspaceRoot, stage: stage,
			remaining: stages[stageIdx+1:], tracer: tracer, adapterName: windowAdapter,
			model: model, skillData: skillData, decision: routingDecision,
			predictedModel: predictedModel, modelFloors: modelFloors, jobClass: issueJobClass,
			modelLabels: modelLabels,
			pinnedModel: pinnedModel,
		})
		if capacity.refused {
			terminalFailureKind, workRecovered = TerminalKindContextWindowExceeded, capacity.workRecovered
			return
		}
		model, skillData = capacity.model, capacity.skillData

		// Context-budget fit check (ADR 023, #1645). skillData.ContextWindow
		// is the descriptor OverlayKeys just resolved for the render above,
		// or, for a local OpenCode model, the limit its run config is built
		// with, so the check reads the window the dispatch runs with. Zero means unknown/unresolved
		// (a hosted model absent from the registry, or a local provider
		// whose limit did not resolve): ADR 023 §4's fail-open branch, so
		// dispatch proceeds unchecked exactly as it did before this issue —
		// only the branch taken is logged, so a trace can distinguish
		// "checked and passed" from "not checked".
		//
		// ADR 023 Q3/Q5 order: the full render when it fits; else the
		// stage's compact profile when it has one and it fits; else the
		// one-hop re-route, else refusal.
		skillProfileReason := ""
		if skillData.ContextWindow > 0 {
			fit := skillrender.Fit(string(stage), skillData.Content, skillData.ContextWindow)
			compactNote := ""
			// A self-hosted/local endpoint prefers the compact profile even
			// when the full render fits (#2186): prefill on a local model
			// costs far more wall clock than window fit suggests.
			localDispatch := isLocalDispatch(windowAdapter, model, workspaceRoot)
			if !fit.Fits || localDispatch {
				compactData, compactErr := skillrender.Render(skillrender.Options{
					Stage:       string(stage),
					Model:       model,
					Adapter:     adapterName,
					SkillsRoots: stageSkillRoots(workspaceRoot, stageWorkspace(runtime, workspaceRoot), item.Number, runtime.RunID),
					Headless:    true, // every stage this dispatches runs non-interactively (#2390)
					Profile:     skillrender.ProfileCompact,
					Warn:        func(msg string) { log.Printf("#%d: %s", item.Number, msg) },
				})
				hasCompact := compactErr == nil && compactData.Profile == skillrender.ProfileCompact
				compactContent := ""
				if hasCompact {
					compactContent = compactData.Content
				}
				decision, decided := skillrender.DecideProfileFor(string(stage), skillData.Content, skillData.ContextWindow, hasCompact, compactContent, localDispatch)
				if decision == skillrender.DecisionCompactLocal {
					// Supply the compact profile's phase includes when they
					// still fit: on a local endpoint each include left as a
					// "Read ... now" directive costs a model turn of minutes.
					supplied, supErr := skillrender.Render(skillrender.Options{
						Stage:          string(stage),
						Model:          model,
						Adapter:        adapterName,
						SkillsRoots:    stageSkillRoots(workspaceRoot, stageWorkspace(runtime, workspaceRoot), item.Number, runtime.RunID),
						Headless:       true, // every stage this dispatches runs non-interactively (#2390)
						Profile:        skillrender.ProfileCompact,
						SupplyIncludes: true,
						Warn:           func(msg string) { log.Printf("#%d: %s", item.Number, msg) },
					})
					if supErr == nil && supplied.Profile == skillrender.ProfileCompact && len(supplied.SuppliedIncludes) > 0 {
						if supFit := skillrender.Fit(string(stage), supplied.Content, skillData.ContextWindow); supFit.Fits {
							compactData, decided = supplied, supFit
							log.Printf("#%d: stage %s context budget: compact profile supplies its includes %v", item.Number, stage, supplied.SuppliedIncludes)
						}
					}
					log.Printf("#%d: stage %s context budget: local endpoint — dispatching the compact profile (reason local_endpoint, estimated %d tokens; full render estimated %d, fits=%v)",
						item.Number, stage, decided.EstimatedTokens, fit.EstimatedTokens, fit.Fits)
					compactData.ContextWindow = skillData.ContextWindow
					skillData = compactData
					fit = decided
					skillProfileReason = "local_endpoint"
				} else if decision == skillrender.DecisionCompact {
					log.Printf("#%d: stage %s context budget: full render estimated %d tokens against a %d-token budget (window %d) — dispatching the compact profile (estimated %d tokens)",
						item.Number, stage, fit.EstimatedTokens, fit.Budget, fit.Window, decided.EstimatedTokens)
					// The compact render resolved the same descriptor; a
					// local window came from the endpoint, not the render.
					compactData.ContextWindow = skillData.ContextWindow
					skillData = compactData
					fit = decided
					skillProfileReason = "window"
				} else if hasCompact && !fit.Fits {
					compactNote = fmt.Sprintf("; its compact profile estimated %d tokens and does not fit either", decided.EstimatedTokens)
					log.Printf("#%d: stage %s context budget: the compact profile does not fit either (estimated %d tokens against %d)",
						item.Number, stage, decided.EstimatedTokens, decided.Budget)
				}
			}
			if !fit.Fits {
				log.Printf("#%d: stage %s context budget exceeded: estimated %d tokens against a %d-token budget (window %d, share %.2f) — attempting one re-route",
					item.Number, stage, fit.EstimatedTokens, fit.Budget, fit.Window, fit.Share)
				rerouted := false
				if pinnedModel != "" {
					// A remote run request's model is never swapped (#1656):
					// the stage is refused below, naming the pin.
					compactNote += fmt.Sprintf("; the run is pinned to %s by a remote run request, so it is not re-routed to another model", pinnedModel)
				} else if alt, ok := nextContextBudgetReroute(skillData.Provider, skillData.ResolvedModel, skillData.ContextWindow); ok {
					altSkillData, altErr := skillrender.Render(skillrender.Options{
						Stage:       string(stage),
						Model:       alt.ID,
						Adapter:     adapterName,
						SkillsRoots: stageSkillRoots(workspaceRoot, stageWorkspace(runtime, workspaceRoot), item.Number, runtime.RunID),
						Headless:    true, // every stage this dispatches runs non-interactively (#2390)
						Warn:        func(msg string) { log.Printf("#%d: %s", item.Number, msg) },
					})
					if altErr == nil {
						altFit := skillrender.Fit(string(stage), altSkillData.Content, alt.ContextWindow)
						log.Printf("#%d: stage %s context-budget re-route: %s (window %d) -> %s (window %d), fits=%v",
							item.Number, stage, skillData.ResolvedModel, skillData.ContextWindow, alt.ID, alt.ContextWindow, altFit.Fits)
						if altFit.Fits {
							model = alt.ID
							skillData = altSkillData
							rerouted = true
						} else {
							fit = altFit
						}
					}
				}
				// Bounded at exactly one hop (AC5): whether or not a
				// candidate existed to try, a re-routed attempt that still
				// does not fit — or no candidate at all — refuses here. This
				// never loops back to try a second candidate, and it never
				// retries the (stage, model) pair the FIRST Fit already
				// rejected.
				if !rerouted {
					reason := fmt.Sprintf(
						"context_window_exceeded: stage %s estimated %d tokens exceeds its %d-token budget (window %d, share %.2f)%s",
						stage, fit.EstimatedTokens, fit.Budget, fit.Window, fit.Share, compactNote)
					_, workRecovered = s.refusePreDispatch(item, runtime, workspaceRoot, stage, tracer,
						"context-budget", reason)
					// refusePreDispatch's own return is always
					// TerminalKindValidationError (#620's fallback for every
					// caller); this is the first production call site that
					// overrides it, classifying the refusal into the
					// terminal kind #1631 declared and parked specifically
					// for this recovery (failure_handler.go).
					terminalFailureKind = TerminalKindContextWindowExceeded
					return
				}
			} else {
				log.Printf("#%d: stage %s context budget: fits (profile %s%s, estimated %d tokens, budget %d, window %d, share %.2f)",
					item.Number, stage, renderProfileName(skillData), profileReasonSuffix(skillProfileReason), fit.EstimatedTokens, fit.Budget, fit.Window, fit.Share)
			}
		} else {
			log.Printf("#%d: stage %s context budget: unknown-window branch (no resolved model descriptor) — dispatching unchecked", item.Number, stage)
		}

		// Platform skill resolution for paid tiers
		var resolvedSkillContent string
		var skillFallbackUsed bool
		if s.skillService != nil && tier != "" && tier != "community" {
			opts := &platform.SkillResolveOptions{
				ComplexityScore: complexityScore,
			}
			resolved, resolveErr := s.skillService.Resolve(ctx, string(stage), opts)
			if resolveErr == nil {
				resolvedSkillContent = resolved.Content
				log.Printf("#%d: stage %s — using platform skill (tier=%s, variant=%s)",
					item.Number, stage, tier, resolved.Variant)
			} else {
				skillFallbackUsed = true
				log.Printf("#%d: stage %s — platform skill resolve failed, using community skill: %v",
					item.Number, stage, resolveErr)
			}
		}

		// Determine context file paths (skip-aware input; worktree-rooted).
		// Reuses prereqCtxType/prereqCtxOK computed above (#49) — the same
		// effectivePrereqContextType result feeds both the prerequisite gate
		// and the prompt's Invocation Context block.
		//
		// Provision the run's worktree before the paths are rooted (#2170):
		// RunStage creates it only at dispatch, so the first stages' context
		// paths fell back to the primary checkout. A failure here is left to
		// RunStage, which reports it as the stage's worktree-setup error.
		_, _ = s.runWorktree(runtime, item)
		ws := stageWorkspace(runtime, workspaceRoot)
		var contextFile string
		if prereqCtxOK {
			// The prerequisite gate above already refused an unresolvable
			// workspace, so an error here leaves the path unset.
			contextFile, _ = stagecontext.ContextPath(ws, item.Number, prereqCtxType)
		}

		// Build prompt for stdin delivery. The absolute skill dir rewrites
		// skill-relative read directives so they resolve from cross-repo
		// worktrees (#196). effectiveContextType/contextFile (#49) surface the
		// skip-aware prerequisite resolution to the skill body so fast-tracked
		// feature-dev knows to read issue-{N}.json instead of planning-{N}.json.
		effectiveContextType := ""
		if prereqCtxOK {
			effectiveContextType = string(prereqCtxType)
		}
		// The orchestrator, not the planning model, writes the scope every
		// later stage judges (#3228): ac-reconcile-{N}.json is rebuilt from the
		// issue body as it is now, on every planning attempt, overwriting any
		// earlier run's report. A failure fails the stage; the old report is
		// never a fallback.
		if stage == state.StageFeaturePlanning {
			if err := s.regenerateACReconcileFor(ctx, item, ws); err != nil {
				terminalFailureKind, workRecovered = s.refusePreDispatch(item, runtime, workspaceRoot, stage, tracer,
					"ac-reconcile", "ac-reconcile regeneration failed: "+err.Error())
				return
			}
		}

		if stage == state.StageFeatureDev && !priorDevArchived {
			priorDevArchived = true
			devPath, pathErr := stagecontext.ContextPath(ws, item.Number, "dev")
			if pathErr != nil {
				log.Printf("#%d: could not resolve the dev context to archive a prior attempt's: %v", item.Number, pathErr)
			} else if archived, err := archivePriorHandoff(devPath, time.Now()); err != nil {
				log.Printf("#%d: could not archive prior dev context %s: %v", item.Number, devPath, err)
			} else if archived != "" {
				log.Printf("#%d: archived prior attempt's dev context to %s (#3081)", item.Number, archived)
			}
		}

		prompt := execution.BuildPrompt(stage, skillData.Content, item.Number, filepath.Dir(skillData.SkillPath), effectiveContextType, contextFile)

		// Epic project-memory forward injection (#4096): for a sub-issue that
		// belongs to an epic, append the bounded, semi-trusted context that
		// completed sibling sub-issues accumulated — on the two stages where
		// codebase context helps. Returns "" (no-op) for non-epic work or when
		// nothing has accumulated yet, keeping those prompts byte-identical.
		if item.ParentNumber > 0 &&
			(stage == state.StageFeaturePlanning || stage == state.StageFeatureDev) {
			prompt += s.epicContextSection(item)
		}

		// Planning hand-off (#2181): feature-dev starts from the plan's text
		// and file lists instead of re-reading what planning summarised. ""
		// (no-op) when planning was fast-tracked or its plan is unreadable.
		if stage == state.StageFeatureDev && effectiveContextType == "planning" {
			prompt += renderPlanHandoffForPrompt(ws, item.Number)
		}

		// Partial-delivery re-run scope (#3160). "" for an unscoped run, so its
		// prompt stays byte-identical.
		prompt += partialRerunPromptBlock(stage, runtime.PartialRerunScope())

		// Operator-revised plan (#3163): the steer and the rule that the
		// revised plan binds. "" when planning carries neither.
		if stage == state.StageFeatureDev {
			prompt += OperatorRevisionPromptBlock(ws, item.Number)
			if relapNote != "" {
				prompt += "\n\n## Operator-Revised Plan Ignored\n\n" + relapNote + "\n"
			}
		}

		// Determine output context file path (worktree-rooted). contextFile
		// (input) was already resolved above alongside effectiveContextType.
		var outputFile string
		if ctxType, ok := stageOutputContextType[stage]; ok {
			// "" on a resolver error: validateStageOutput reports that error
			// after the stage.
			outputFile, _ = stagecontext.ContextPath(ws, item.Number, ctxType)
		}

		// Behavioral preamble for the Haiku tier (#77 → #106): measured
		// +7.9 composite / +11.1pp pass rate on Haiku, ≈0 on Sonnet/Opus
		// (measured skip — Haiku only). Applied after ALL escalations so a
		// stage that just escalated off Haiku gets the unmodified prompt.
		prompt = execution.WithBehavioralPreamble(prompt, model)

		runtime.BeginStage(stage)
		// Resolve the perf mode once: reused for the per-stage history record
		// (RecordStageMode) and the stage_started telemetry event (mapped to the
		// dashboard's vocabulary, omitted when unresolvable — e.g. 'frontier').
		stagePerfMode := routing.ResolvePerformanceMode(workspaceRoot)
		runtime.RecordStageMode(stage, string(stagePerfMode))
		// Attribute the stage to the model that actually dispatches (#42) —
		// after escalation overrides, sticky downgrades, and the pr-create /
		// feature-validate adjustments above.
		runtime.RecordStageModel(stage, model)
		// Dispatch envelope (#580 → #581 → #606): effort/thinking/mode
		// alongside the model above. On the IPC path (no Go-side adapter) the
		// scheduler RESOLVES effort and thinking onto the wire — the selection
		// query's rung plus the Go-owned effort chain (dispatch_envelope.go) —
		// and the record carries the wire value the extension executes
		// verbatim, the same epistemic status as the Model field. On the
		// Go-direct adapter path the thinking axis stays env/adapter-owned
		// (the #580 observation functions answer, honestly absent when Go has
		// no direct evidence) — but the EFFORT axis reaches the grok and
		// claude adapters through RunOptions (#606, #4569): for xai the effort
		// rung IS the downgrade ladder (#532), and the claude CLI otherwise
		// runs at whatever the user's own settings say.
		wireEffort, wireThinking := "", ""
		grokEnvEffortSet := false
		if adapterName == "" {
			wireEffort = resolveWireEffort(workspaceRoot, stage, routingDecision.ComplexityScore)
			wireThinking = resolveWireThinking(model, stagePerfMode)
		} else if models.ProviderForAdapter(adapterName) == "xai" {
			// The operator's NIGHTGAUGE_GROK_EFFORT override owns the
			// dispatch when set (in ANY grok vocabulary — dispatchGrokEffort
			// in the adapter applies the same precedence): resolve no wire
			// effort then, so the envelope neither competes with the
			// override nor mis-attributes a value that never dispatched.
			grokEnvEffortSet = strings.TrimSpace(os.Getenv("NIGHTGAUGE_GROK_EFFORT")) != ""
			if !grokEnvEffortSet {
				wireEffort = resolveWireEffort(workspaceRoot, stage, routingDecision.ComplexityScore)
			}
		} else if adapters.IsClaudeCLI(adapterName) {
			// The claude CLI takes `--effort` per invocation (#4569).
			wireEffort = resolveClaudeEffort(workspaceRoot, stage, routingDecision.ComplexityScore, model)
		}
		// Excluded efforts (#2063) descend to the next lower allowed rung of
		// the dispatched model — the same descent the candidate ladder applies.
		if wireEffort != "" {
			effortProvider := descentProvider
			if effortProvider == "" {
				effortProvider = routing.BandWireProvider
			}
			wireEffort = routing.EligibleEffort(effortProvider, routing.TierBand(model), wireEffort,
				routing.ResolveExclusions(workspaceRoot))
		}
		// Sticky effort substitution (#606): a same-model effort descent
		// recorded by the RetryEngine overrides the resolved wire effort,
		// LAST — after the mode's effort clamps — for the #42 reason: a floor
		// re-raising what an API rejection just lowered would re-fail
		// identically. `model` has already been rerouted by ApplyDowngrades,
		// so the substituted tier and this lookup key always agree. Never
		// over an operator env override, which outranks the pipeline.
		//
		// Keyed by the EXECUTING dispatch's provider as well as the tier
		// (#611): the substitution is a rung on one provider's ladder, and in
		// a mixed-adapter run a tier-only lookup handed an xai descent's
		// effort to the next stage that resolved to that tier on any other
		// adapter — a legal EFFORT_LEVELS value with the wrong provenance.
		// descentProvider is "" whenever nobody can name the executing
		// provider first-hand, and an unnamed dispatch deliberately reads no
		// rung: substituting one there would re-create the same bleed from a
		// guess instead of from a missing key.
		if !grokEnvEffortSet {
			if sticky := s.retryEngine.StickyEffort(descentProvider, model); sticky != "" {
				wireEffort = sticky
			}
		}
		// Attribution: the operator env override (resolveDispatchEffort, xai
		// only, EFFORT_LEVELS values — a grok-native rung honestly attributes
		// nothing, per the pinned #580 filter) wins exactly as it wins at the
		// adapter boundary; the wire effort answers otherwise.
		effortAttr := resolveDispatchEffort(adapterName)
		if effortAttr == "" && !grokEnvEffortSet {
			effortAttr = wireEffort
		}
		thinkingAttr := wireThinking
		if thinkingAttr == "" {
			thinkingAttr = resolveDispatchThinking(adapterName, model)
		}
		runtime.RecordStageModelSelectionMode(stage, resolveDispatchSelectionMode(workspaceRoot))
		runtime.RecordStageEffort(stage, effortAttr)
		runtime.RecordStageThinking(stage, thinkingAttr)

		// Clear the stage-child pid BEFORE the stage-start persist below (#534).
		//
		// At this instant runtime.PID still holds the PREVIOUS stage's EXITED
		// child: SetProcess (internal/execution/manager.go) is the only writer on
		// the scheduler path, it runs after cmd.Start(), and the scheduler then
		// blocks until that stage exits. Persisting without clearing would write
		// a snapshot with a correct stage and a fresh mtime around a dead pid —
		// asserting it more confidently than the old stage-boundary-only write
		// did, and handing the liveness ladder's arm 3 a pid that a recycled
		// process makes read as live.
		//
		// Zero means "no child is executing this run right now", which is exactly
		// true here. It mirrors the discipline the extension path already applies
		// on a stage's terminal transition (see SetStageChild in
		// internal/state/runtime_state.go). SetStageChild, not SetProcess: this
		// must not disturb WorktreeDir.
		runtime.SetStageChild(0)

		// Persist the runtime snapshot at stage START (#534).
		//
		// runtime-{issue}-{runId}.json is what the extension mirrors a
		// scheduler-owned run from (CliPipelineReconciliationService composes the
		// filename from the sidecar's identity, PipelineStateService turns the
		// snapshot into stage statuses). Written only on stage COMPLETION, it had
		// no file at all during the first stage — the run was absent from the
		// Pipeline tree until issue-pickup finished — and thereafter named the
		// stage that had just completed, which applyRuntimeSnapshot correctly
		// skips, so the live stage showed pending for the whole run.
		//
		// workspaceRoot is runPipeline's LOCAL value (s.runRoot(item.Repo), the
		// run's TARGET repo per #229), matching the stage-completion persist
		// below — NOT s.workspaceRoot, which would split a cross-repo run's state
		// across two repos on every stage. Pinned by
		// TestRunPipeline_StageStartSnapshotLandsInTheRunsTargetRepo, which runs a
		// cross-repo dispatch where the two roots differ; without it this line's
		// correctness rested on this comment. Every runtime-snapshot persist in
		// this file now roots the same way: the post-merge breadcrumb in
		// verifyPRMergeForStage was the last launch-rooted one, and #441 moved it
		// onto s.runRoot(item.Repo) too (pinned by
		// TestVerifyPRMergeForStage_BreadcrumbLandsInTheRunsTargetRepo).
		//
		// BEFORE emitStateChanged below, not after: that callback ships
		// runtime.Snapshot() over the wire, and emitting first would describe this
		// stage with the previous stage's dead pid while the file for the same
		// stage carries 0. Nothing reads the wire snapshot's pid today; the order
		// is what keeps it from mattering if something ever does.
		//
		// Best-effort, exactly like the completion persist: log and continue.
		//
		// The terminal latch does NOT cover this write, and saying it did would be
		// a false invariant: nothing seals a scheduler-owned runtime. SealAndRemove
		// has one in-tree caller — notifyComplete (internal/ipc/server.go) — and
		// resolveRun refuses terminal verbs against a scheduler-owned run
		// (run_wrong_owner), so rs.sealed is false for this run's entire life and
		// the guard never fires here. What makes the extra write safe is narrower
		// and true: it re-creates exactly the file the stage-completion persist
		// already re-creates, from the same sole writer, into the same directory.
		// RESIDUAL, pre-existing and not closed by this change: another process
		// can adopt this run's non-terminal snapshot (loadRunSnapshot in
		// internal/ipc/run_registry.go), seal the FILE from there, and this
		// scheduler's own unsealed runtime re-creates it at the next stage start.
		if persistErr := persistPipelineState(runtime, workspaceRoot); persistErr != nil {
			log.Printf("#%d: failed to persist state at %s start: %v", item.Number, stage, persistErr)
		}

		s.emitStateChanged(item.Repo, item.Number, runtime)

		// Crash-recovery sidecar (Issue #3001): record the in-flight run at
		// stage-start. Removed on clean completion (success and failure paths
		// both call removeCurrentRunSidecar). A stale sidecar at scheduler
		// startup signals an orchestrator process crash → the synthesizer in
		// loadQueue writes a terminal-failure RunRecord and pauses the queue.
		if sidecarErr := writeCurrentRunSidecar(workspaceRoot, CurrentRunSidecar{
			IssueNumber: item.Number,
			Repo:        item.Repo,
			// The identity the extension's CLI-run reconciler needs to compose
			// runtime-{issue}-{runId}.json (ADR-017 Decision 8).
			RunID:      runtime.RunID,
			ItemID:     item.ID,
			Title:      item.Title,
			StartedAt:  runtime.StartedAt,
			Stage:      string(stage),
			StageStart: time.Now().UTC(),
			PID:        os.Getpid(),
		}); sidecarErr != nil {
			log.Printf("#%d: failed to write current-run sidecar: %v", item.Number, sidecarErr)
		}

		// Check license expiry / re-validate before each stage (#4156).
		//
		// IsLicenseExpired() is true once now() has passed the cached
		// snapshot's CacheUntil (the ~5-minute TTL from the original
		// preflight/last re-validation) — reused here as the re-validation
		// cadence so this doesn't introduce a second timer concept.
		//
		// Two independent things happen on staleness:
		//  1. Passive notice (pre-existing): flag once so onPipelineComplete
		//     emits pipeline.licenseExpired after the run finishes.
		//  2. Active re-validation: actually re-check with the server. A
		//     CONFIRMED revoked/suspended result HALTS the run immediately —
		//     continuing to execute under a definitively invalid license
		//     defeats license enforcement. Any other outcome (including a
		//     transient unreachable-server timeout) does NOT block — see
		//     revalidateLicense / IpcLicenseChecker for the fail-open/closed
		//     split — so flaky connectivity never falsely blocks a run that
		//     started with a valid license.
		if runtime.IsLicenseExpired() {
			if !runtime.HasLicenseExpiredMidRun() {
				log.Printf("#%d: license expired mid-pipeline at stage %s — run continues, notify on completion",
					item.Number, stage)
				runtime.SetLicenseExpiredMidRun(true)
			}
			if stillAllowed, confirmedStatus := s.revalidateLicense(ctx, item, runtime); !stillAllowed {
				log.Printf("#%d: license re-validation confirmed %s mid-pipeline at stage %s — halting run",
					item.Number, confirmedStatus, stage)
				runtime.SetStageError(stage, fmt.Sprintf("license %s — execution halted", confirmedStatus))
				s.emitStateChanged(item.Repo, item.Number, runtime)
				return
			}
		}

		// Trace the stage boundary with its dispatch context (#179).
		tracer.Emit(trace.KindStageStart, string(stage), trace.StageStartPayload{
			Model:              model,
			PerformanceMode:    string(stagePerfMode),
			EscalatedRetry:     s.retryEngine.CurrentModel(string(stage)) != "",
			SkillProfile:       renderProfileName(skillData),
			SkillProfileReason: skillProfileReason,
		})

		if s.onStageStart != nil {
			s.onStageStart(item.Repo, item.Number, string(stage), item.Title)
		}
		if s.telemetrySvc != nil && s.telemetryEnabled {
			started := platform.PipelineEvent{
				RunID:       runtime.RunID,
				Visibility:  runtime.RunVisibility(),
				IssueNumber: item.Number,
				EventType:   "stage_started",
				Stage:       string(stage),
				Timestamp:   time.Now(),
				// Run-creation context so the platform materialises a live
				// status='running' row on the first stage (#1047).
				Repo:   item.Repo,
				Origin: "local_cli",
				// Branch + perf mode enrich the running row's branch column and
				// mode badge. Branch is empty on issue-pickup (resolved only after
				// it completes); later stages carry it and the platform enriches
				// the row. Mode is mapped to the dashboard vocabulary and omitted
				// when unresolvable ('frontier' → "").
				Branch:        runtime.Branch,
				Mode:          routing.DashboardPerformanceMode(stagePerfMode),
				Metadata:      map[string]interface{}{"model": model},
				SchemaVersion: "1",
			}
			if !preflightEstimateSent {
				preflightEstimateSent = true
				stampPreflightEstimate(&started, runtime.BudgetEstimateCopy())
			}
			s.emitRunEvent(ctx, runtime, started)
		}

		// Update board with current stage
		if s.stateSvc != nil {
			_ = s.stateSvc.SetPipelineStage(ctx, item.ID, stage)
		}

		log.Printf("#%d: stage %s — model=%s, tools=%d, prompt=%d chars",
			item.Number, stage, model, len(skillData.AllowedTools), len(prompt))

		// Phase callbacks for this stage (#1924, #3455): record in runtime, send
		// to the platform, notify the host.
		phaseEventFn, phasePassedFn := s.stagePhaseCallbacks(runtime, workspaceRoot, item, stage)

		// Check if this is an escalated retry — load retro findings if so
		isEscalated := s.retryEngine.CurrentModel(string(stage)) != ""
		retroFindings := ""
		if isEscalated {
			retroFindings = loadLatestRetro(workspaceRoot, item.Number, string(stage))
			if retroFindings != "" {
				log.Printf("#%d: stage %s escalated retry — injecting retro findings (%d chars)",
					item.Number, stage, len(retroFindings))
			}
		}

		// Session resume (#1643 AC 5): reuse the prior attempt's OpenCode
		// session only when THIS dispatch's adapter, model and worktree all
		// match the attempt that recorded it — any hop (a cap-hop, a tier
		// descent, a different worktree) starts a fresh session instead.
		// The session lineage (#55) gates the resume as well: a session is
		// never resumed across an account, repo, issue, run or provider change.
		dispatchNow := time.Now()
		lineage := computeDispatchLineage(runtime, workspaceRoot, item.Repo, item.Number,
			adapterName, model, effortAttr, dispatchNow)
		resumeSessionID, resumeAttempted, resumeAccepted := resolveResumeSessionID(
			runtime, stage, adapterName, model, workspaceRoot, lineage.resumeAllowed())
		lineage.record(runtime, stage, item.Number, adapterName, model, affinity,
			resumeAttempted, resumeAccepted, dispatchNow)

		// Run the stage via StageRunner interface
		stageParams := StageRunParams{
			Stage:       stage,
			IssueNumber: item.Number,
			Repo:        item.Repo,
			Model:       model,
			// The effort/thinking halves of the dispatch envelope (#581).
			// On the IPC path the extension executes them verbatim; on the
			// Go-direct path only Effort is set, for the grok and claude
			// adapters. See the wire-envelope block above.
			Effort:   wireEffort,
			Thinking: wireThinking,
			// Empty on every ordinary dispatch; set only after a usage cap
			// exhausted the tier ladder and the provider walk re-pointed the
			// run (#1545). See StageRunParams.AdapterPin.
			AdapterPin:          stagePin,
			AdapterPinRequested: capPin == "" && requestedAdapter != "",
			// Stage-aware + model-aware last-resort context deadline (#73).
			// Replaces a blind 30-min literal that killed frontier-mode Fable
			// stages before their own progress-gated hard cap could apply.
			Timeout:      routing.ResolveStageTimeoutLocal(string(stage), adapterName, model, adapterName == "opencode" && execution.OpenCodeDeclaredEndpointLocal(model, workspaceRoot)),
			CostBudget:   PipelineBudgetCeilingUSD(workspaceRoot),
			StageBudgets: stageBudgets,
			SkillPath:    skillData.SkillPath,
			ContextFile:  contextFile,
			OutputFile:   outputFile,
			TargetRepo:   item.Repo,
			WorktreePath: stageWorkspace(runtime, workspaceRoot), // the run's linked worktree (#2258)
			Runtime:      runtime,
			// The run identity this dispatch is booked under (ADR-017 step 0b).
			// Guaranteed non-empty: the run-identity preflight above refuses the
			// run rather than letting it reach a stage without one, so the
			// dispatch-boundary assertion in IpcStageRunner.RunStage is a
			// backstop, not a live branch.
			RunID: runtime.RunID,
			// Every stage the scheduler dispatches runs non-interactively, so
			// each render above is Headless: the tools that cannot work there
			// are already stripped, and a skill left with none was refused
			// (#79, #2390).
			AllowedTools:      skillData.AllowedTools,
			Prompt:            prompt,
			PhaseEventFn:      phaseEventFn,
			PhasePassedFn:     phasePassedFn,
			Streamer:          s.stageStreamer(item.Repo, item.Number, stage),
			SkillContent:      resolvedSkillContent, // Platform-resolved; empty = TypeScript uses local file
			SkillFallbackUsed: skillFallbackUsed,    // True when platform failed for paid tier
			RetroFindings:     retroFindings,
			IsEscalatedRetry:  isEscalated,
			ResumeSessionID:   resumeSessionID,
			LineageID:         runtime.StageLineage(stage).LineageID,
		}

		// Provider-key gate (#3852): a keychain-stored provider key is passed
		// only to a stage whose repository its machine-tier scope names, while
		// it is unexpired, not exhausted, and its recorded spend plus this
		// stage's estimate is under the cap. An unusable key either falls
		// back to the adapter's default login or, under on_exhausted: halt,
		// stops the run here — booked like the budget refusal above — and
		// halts dispatch for every repository in the key's scope.
		pkGate := s.providerKeyGateFor()
		// On the IPC path the extension resolves the adapter, so adapterName
		// is empty: predict it for the key gate only (#4174). Every other
		// consumer of adapterName keeps its "must not infer" rule.
		keyAdapter := adapterName
		if keyAdapter == "" {
			gateCfg, cfgErr := config.LoadMerged(workspaceRoot)
			if cfgErr != nil {
				log.Printf("provider key: config unreadable, predicting %s's adapter without it: %v", stage, cfgErr)
				gateCfg = nil
			}
			keyAdapter, _ = keyGateAdapter(runtime, string(stage), stagePin, gateCfg, os.Getenv)
		}
		pkGrant, pkScope := pkGate.BeforeStage(keyAdapter, item.Repo, string(stage), func() float64 {
			return routing.NewRouter(nil, workspaceRoot).Route(ctx, string(stage), complexity.Score{Value: complexityScore}).EstimatedCost
		})
		if pkGate != nil {
			halt, reason := s.applyProviderKeyGrant(pkGrant, pkScope, item, runtime, stage)
			if halt && pkGrant.Holds() {
				// #4245: the stage waits for the operator's funding decision.
				// The run is deferred, not failed, and no stage error is set.
				s.providerKeyDeferrals.Store(runtime.RunID, reason)
				terminalFailureKind = TerminalKindBlockedDependency
				return
			}
			if halt {
				log.Printf("#%d: stopping before %s — %s (on_exhausted: halt)", item.Number, stage, reason)
				runtime.BeginStage(stage)
				runtime.SetStageError(stage, reason)
				s.emitStateChanged(item.Repo, item.Number, runtime)
				terminalFailureKind = TerminalKindBudgetExceeded
				return
			}
			stageParams.ProviderEnv = pkGrant.Env
		}

		// stageStartedAt anchors the diagnostic record's ElapsedMs fallback
		// when the TS SkillRunner doesn't forward its own ElapsedMs (e.g.
		// deterministic-merge fast path or pre-TS-update builds). Issue #3605.
		stageStartedAt := time.Now()
		// #3533: fingerprint the feature-dev workspace before the stage runs,
		// so its gate can tell "this attempt changed nothing" from "a leftover
		// diff is present". Fails open: no fingerprint, no check.
		var stageStartFingerprint string
		if stage == state.StageFeatureDev {
			if fp, fpErr := gates.WorkTreeFingerprint(stageWorkspace(runtime, workspaceRoot)); fpErr == nil {
				stageStartFingerprint = fp
			} else {
				log.Printf("[scheduler] #%d feature-dev start fingerprint unavailable: %v", item.Number, fpErr)
			}
		}

		// Deterministic-first hook for pr-merge (Issue #3264). Pre-flight via
		// `gh pr view`; if the PR is already MERGED or clean+mergeable+CI-green,
		// merge directly (zero LLM tokens) and skip the skill. On punt, fall
		// through to the existing skill path with execution_path="llm". The
		// post-stage verifyPRMerged gate runs regardless of which path produced
		// the result. See docs/PR_MERGE_STAGE.md.
		var result *StageRunResult
		var stageRunErr error

		// adapterResolveErr was produced by the hoisted per-stage adapter
		// resolution above (#79) — the render needs the adapter, so the
		// re-point runs there and only its outcome is consumed here.
		// Both pr-merge passes, before and after a fix hand-back, draw on one
		// branch-update limit (#4362).
		dispatchCtx := ctx
		if stage == state.StagePRMerge {
			dispatchCtx = pmstages.WithBranchUpdateBudget(ctx, 0)
		}
		deterministicMerged, detMergePRState, mergeRateLimited, mergeRefusal := s.tryDeterministicPRMerge(dispatchCtx, stage, runtime, item, workspaceRoot)
		deterministicCreated := false
		createRateLimited := false
		var createRefusal error
		if !deterministicMerged && !mergeRateLimited && mergeRefusal == nil {
			deterministicCreated, createRateLimited, createRefusal = s.tryDeterministicPRCreate(ctx, stage, runtime, item, workspaceRoot)
		}
		// Deterministic-first hook for issue-pickup (#1904): every adapter
		// takes it; the skill runs only when it punts.
		if stage == state.StageIssuePickup && s.tryDeterministicIssuePickup(ctx, stage, runtime, item, workspaceRoot) {
			deterministicCreated = true
		}
		// prStageRateLimited is true when the deterministic pr-merge/pr-create
		// path declined because GitHub is rate-limited. The LLM path is skipped
		// (it would re-shell `gh` into the same exhausted bucket); the failure
		// block below short-circuits this to the environmental recovery path
		// (#3896) via a github-quota-low marker. Issue #3976.
		prStageRateLimited := mergeRateLimited || createRateLimited
		var ctxProbe stageContextProbe // zero: this attempt ran no session
		switch {
		case deterministicMerged || deterministicCreated:
			result = &StageRunResult{ExitCode: 0}
		case adapterResolveErr != nil:
			result = &StageRunResult{ExitCode: 1}
			stageRunErr = adapterResolveErr
		case mergeRefusal != nil:
			// Refused by a deterministic gate (issue 1675): fail the stage, never
			// hand the head to the LLM skill.
			result = &StageRunResult{ExitCode: 1}
			stageRunErr = mergeRefusal
		case createRefusal != nil:
			// A branch level with its base (#2941): the criteria are settled
			// and the LLM path must not open the empty PR.
			result = &StageRunResult{ExitCode: 1}
			stageRunErr = createRefusal
		case prStageRateLimited:
			result = &StageRunResult{ExitCode: 1}
			stageRunErr = fmt.Errorf("github-quota-low: %s deterministic path rate-limited; deferring until GitHub bucket reset (LLM fallback skipped to avoid quota/token burn) [#3976]", stage)
		default:
			// Context-window telemetry baseline (#1653), taken before the
			// session so its compaction count is this attempt's alone.
			ctxProbe = beginStageContext(adapterName, outputFile, runtime.RunID)
			// Wrap the stage context so CancelAllForNetworkOutage can abort
			// this LLM subprocess directly when the TS watchdog detects an
			// extended connectivity outage (Issue #3296).
			stageCtx, cancelStage := context.WithCancelCause(dispatchCtx)
			s.registerActiveStage(runtime.RunID, item.Repo, item.Number, cancelStage)
			if stage == state.StageFeatureDev {
				// Bounded sub-sessions when ADR-023 Q7 enables them (#1651).
				result, stageRunErr = s.runFeatureDevStage(stageCtx, stageParams, skillData.ContextWindow, ws)
			} else if stage == state.StagePRMerge {
				// The skill only fixes; CI wait and merge go back to the
				// deterministic runner (#2504).
				result, stageRunErr = s.runPRMergeSkillWithFixHandback(stageCtx, stageParams, runtime, item, workspaceRoot)
			} else {
				result, stageRunErr = s.stageRunner.RunStage(stageCtx, stageParams)
			}
			s.unregisterActiveStage(runtime.RunID)
			// If the cancellation cause was ErrNetworkUnavailable, surface a
			// typed error to the failure handler so it can classify the
			// terminal kind correctly (skip retro/calibration, reset to Ready).
			if cause := context.Cause(stageCtx); errors.Is(cause, ErrNetworkUnavailable) {
				stageRunErr = ErrNetworkUnavailable
			}
			// An operator stop (#1848) is carried as the stage context's cause,
			// whichever runner ran the stage: mark the result Cancelled so the
			// failure path below books operator_stop, not a pipeline failure.
			if IsOperatorStop(stageCtx) {
				if result == nil {
					result = &StageRunResult{ExitCode: 1}
				}
				result.Cancelled = true
			}
			cancelStage(nil) // release ctx resources
		}
		// A granted key the stage never received books nothing (#3856): free
		// its reservation and record the stage as run on the default login.
		if result != nil && result.ProviderEnvWithheld && pkGrant.Granted() {
			log.Printf("#%d: stored %s API key %s was not applied to %s — no spend is booked to it",
				item.Number, pkGrant.Provider, pkGrant.Fingerprint, stage)
			pkGate.Release(pkGrant)
			runtime.RecordProviderAuth(stage, string(providerkey.AuthFallbackSubscription), pkGrant.Fingerprint, string(providerkey.ReasonNotDelivered), pkGrant.Provider, nil)
			pkGrant = providerkey.Grant{}
		}
		// Every arm records this attempt's context telemetry, so a retry that
		// took a deterministic, refused or rate-limited arm clears what an
		// earlier session attempt left (#1653). The window is the one this
		// dispatch ran with: the registry context_window for a hosted id, or
		// the limit.context the OpenCode run config was built with for a
		// local model.
		ctxProbe.record(runtime, stage, result, skillData.ContextWindow)
		err = stageRunErr
		// pr-merge refused because the issue closed while the PR waited
		// (#3151): not a stage failure — end the run issue_closed.
		if errors.Is(err, errMergeRefusedIssueClosed) {
			log.Printf("#%d: %v — ending the run without merging", item.Number, err)
			// Book what the session reported before ending: a stage that
			// ran on the stored key still spent it (#3852).
			pkCost := 0.0
			if result != nil {
				pkCost = result.CostUsd
			}
			pkGate.RecordSpend(pkGrant, runtime.RunID, item.Repo, string(stage), pkCost)
			runtime.SetStageError(stage, err.Error())
			s.emitStateChanged(item.Repo, item.Number, runtime)
			terminalFailureKind = TerminalKindIssueClosed
			return
		}
		// The stage's endpoint slot is free once its session has ended.
		endpointHeld.Release()

		exitCode := 0
		inputTokens, outputTokens, cacheReadTokens, cacheCreationTokens := 0, 0, 0, 0
		var actualCostUsd float64
		if result != nil {
			exitCode = result.ExitCode
			inputTokens = result.InputTokens
			outputTokens = result.OutputTokens
			cacheReadTokens = result.CacheReadTokens
			cacheCreationTokens = result.CacheCreationTokens
			actualCostUsd = result.CostUsd
			// Capture last_output_lines so the V3 record's StageDetail carries
			// the trailing stderr/stdout snippet when this stage fails terminally.
			// Issue #3207 — IPC-mode stall-kill / cost-cap kills now propagate
			// the executor-captured tail through StageRunResult instead of being
			// silently discarded.
			if result.LastOutputLines != "" {
				runtime.RecordStageOutputTail(stage, result.LastOutputLines)
			}
			// Accumulate this stage's all-tools call log onto the run-level
			// ToolCalls slice so recordV2History can attach it to the
			// authoritative V2RunRecord (Issue #144).
			if len(result.ToolCalls) > 0 {
				runtime.RecordToolCalls(stage, result.ToolCalls)
			}
		}

		// #91 served-model attribution: the model that served the stage is not
		// guaranteed to be the one requested — the claude CLI can silently
		// retry a safety-refused turn on a fallback model
		// (model_refusal_fallback) and still exit 0, and a non-Claude adapter
		// translates the tier band into a concrete id before spawning. Cost,
		// exit-record, telemetry, and history sinks below use servedModel;
		// routing, escalation, and retry decisions stay on the requested
		// `model`.
		//
		// The comparison is sound only because `model` is what the executor
		// was actually asked to run (#340). While the IPC path re-resolved the
		// model in TypeScript, the executor measured divergence against its own
		// private resolution — so a Go-resolves-Y / TS-resolves-X /
		// CLI-serves-X stage reported no servedModel at all and this
		// correction could never fire.
		// See docs/FAILURE_TAXONOMY.md § Model Refusal Fallback.
		servedModel := model
		if result != nil && result.ServedModel != "" {
			servedModel = result.ServedModel
		}
		// #580: record the CLI stream's raw ServedModel verbatim (possibly
		// empty), independent of the servedModel fallback above — this is the
		// honestly-unreported-when-empty concrete id, not the
		// request-or-served value servedModel computes.
		if result != nil {
			runtime.RecordStageServedModel(stage, result.ServedModel)
			runtime.RecordStagePluginVersion(stage, result.PluginVersion)
			// Session resume (#1643 AC 5): record the OpenCode session this
			// dispatch used, read back from the run's own events file
			// (opencodeplugin.Event.SessionID) — the SAME source #1624
			// already writes. A retry of this stage reuses it only when
			// resolveResumeSessionID's adapter/model/worktree match holds;
			// every other adapter never opens this file at all.
			if adapterName == "opencode" {
				if sessionID := latestOpenCodeSessionID(outputFile, runtime.RunID); sessionID != "" {
					runtime.RecordStageOpenCodeSession(stage, sessionID)
				}
			}
			// A multi-provider adapter's stage also records the provider that
			// served it, the -m it was dispatched with and its endpoint
			// (ADR-022 § 2): once servedModel re-records the model below, the
			// upstream model is the only record of what was dispatched.
			runtime.RecordStageModelIdentity(stage, state.StageModelIdentity{
				Provider: result.ModelProvider, Upstream: result.UpstreamModel, Endpoint: result.Endpoint,
			})
			// #606 served-envelope attribution, mirroring the servedModel flow
			// exactly: the raw executor report lands on the served_* fields,
			// and the requested-value fields are re-recorded onto the served
			// value below only when the two diverge — requested vs served stay
			// epistemically distinct end to end.
			runtime.RecordStageServedEffort(stage, result.ServedEffort)
			runtime.RecordStageServedThinking(stage, result.ServedThinking)
			if result.ServedEffort != "" && result.ServedEffort != effortAttr {
				runtime.RecordStageEffort(stage, result.ServedEffort)
			}
			if result.ServedThinking != "" && result.ServedThinking != thinkingAttr {
				runtime.RecordStageThinking(stage, result.ServedThinking)
			}
		}
		if result != nil && result.RefusalFallbackTo != "" {
			runtime.RecordModelRefusalFallback(stage, result.RefusalFallbackFrom,
				result.RefusalFallbackTo, result.RefusalFallbackCategory)
			log.Printf("#%d: stage %s — claude CLI model_refusal_fallback: %s → %s (category %q); attributing served model (#91)",
				item.Number, stage, result.RefusalFallbackFrom, result.RefusalFallbackTo, result.RefusalFallbackCategory)
			if s.telemetrySvc != nil && s.telemetryEnabled {
				s.emitRunEvent(ctx, runtime, platform.PipelineEvent{
					RunID:       runtime.RunID,
					Visibility:  runtime.RunVisibility(),
					IssueNumber: item.Number,
					EventType:   "model_refusal_fallback",
					Stage:       string(stage),
					Timestamp:   time.Now(),
					Metadata: map[string]interface{}{
						"original_model":       result.RefusalFallbackFrom,
						"fallback_model":       result.RefusalFallbackTo,
						"api_refusal_category": result.RefusalFallbackCategory,
					},
					SchemaVersion: "1",
				})
			}
		}
		if servedModel != model {
			// Re-record so the V2 per-stage ModelSelection carries the
			// serving model — the dispatch-time RecordStageModel only knew
			// the request.
			runtime.RecordStageModel(stage, servedModel)
		}

		// #2168: a non-zero exit whose only errors the session recovered from
		// (a rejected tool call followed by completed steps, a retried stream
		// error) does not fail the stage by itself. The post-condition gate
		// below decides: a failed gate still fails the stage. Only a stage
		// that has a gate is handed over; without one the exit code stands.
		if recoveredExitDefersToGate(err, exitCode, result, s.stageGates[stage]) {
			log.Printf("#%d: stage %s exited %d with only recovered errors — deferring to the post-condition gate (#2168); recovered errors: %s",
				item.Number, stage, exitCode, result.ErrorText)
			exitCode = 0
		}

		// Record tokens with budget enforcer
		s.budgetEngine.RecordStageTokens(string(stage), inputTokens, outputTokens)

		// Use actual cost from Claude CLI when available; fall back to calculated cost
		if actualCostUsd > 0 {
			runtime.CompleteStageWithCost(exitCode, inputTokens, outputTokens, cacheReadTokens, actualCostUsd)
		} else {
			runtime.CompleteStage(exitCode, tokens.TokenCounts{
				Input: inputTokens, Output: outputTokens, CacheRead: cacheReadTokens,
				// Unsplit cache-creation count booked as 5m per the
				// CalculateCost convention. Per-stage 5m/1h split is #390.
				CacheCreation5m: cacheCreationTokens,
			}, servedModel, adapterName)
		}
		// Every reader below reports THIS figure, never a re-derivation from
		// result (#1934): the booking holds cache pools the result can lack.
		stageCost, _ := stageCostFromBooking(runtime, stage)
		// A stage that ran on the stored provider key books its cost to the
		// key's ledger (#3852), success or failure, before anything else can
		// return.
		pkGate.RecordSpend(pkGrant, runtime.RunID, item.Repo, string(stage), stageCost.CostUSD)
		if detail, diverged := recordCostDivergence(runtime, stage, stageCost, adapterName, servedModel, time.Now()); diverged {
			log.Printf("#%d: Anomaly: cost sources disagree beyond %.0fx on stage %s — %s",
				item.Number, costDivergenceRatio, stage, detail)
		}
		s.emitStateChanged(item.Repo, item.Number, runtime)

		// Populate metadata after specific stages for Discord/UI enrichment
		switch stage {
		case state.StageIssuePickup:
			// Resolve worktree-first (#163): on a worktree-isolated run
			// issue-{N}.json is written inside the worktree, so the main-root
			// lookup this used to do returned "" and the run carried no branch at
			// all — which is what left the post-run cleanup and the fork
			// pre-flight with nothing to act on.
			if b := resolveFeatureBranch(runtime, workspaceRoot, item.Number); b != "" {
				runtime.SetBranch(b)
			}
			// Auto-create epic branch if this is a sub-issue and config allows
			if item.ParentNumber != 0 {
				ensure := s.ensureEpicBranchForItem
				if s.epicBranchEnsurer != nil {
					ensure = s.epicBranchEnsurer
				}
				// #878: this push is the scheduler's, not the subagent's, and
				// it is non-blocking — the observed run's `invalid auth method`
				// reached the daemon log and nothing else. The post-condition
				// check further down this same loop body then reported a
				// missing output context, scanned the stage's tail for a first
				// cause, and found nothing, because the only place that cause
				// existed was a log line. Appending it to the stage's evidence
				// is what makes the cause visible to every consumer built on
				// that evidence: the escalation gate (no model can supply a
				// credential) and the recorded terminal kind.
				if epicFailure := ensure(ctx, workspaceRoot, item); epicFailure != "" {
					runtime.AppendStageOutputTail(stage, epicFailure)
				}
			}
			// Scaffold the knowledge base HERE rather than in the skill
			// (#1205). The skill's bash block called `knowledge scaffold`
			// with its cwd inside the run's worktree, so the PRD and
			// decisions landed in <worktree>/.nightgauge/knowledge —
			// gitignored, and deleted with the worktree at reclamation. Every
			// later reader (feature-dev's "read knowledge_path/PRD.md" rule,
			// /nightgauge:retro's outcome append, the sidebar) then found
			// nothing, which is why this workspace's root KB still ended at
			// 390- after hundreds of runs.
			// Repair the context the skill fallback left broken BEFORE the
			// post-condition gate reads it (#1919). Only a skill-path run that
			// reported success: the deterministic runner wrote the file from a
			// typed struct, and a failed stage never reaches the gate. Ordered
			// ahead of resolveFeatureBranch's own re-read above is not
			// possible — that ran before the stage's context was final — so
			// the runtime's branch is refreshed here too.
			s.recoverPickupAfterSkill(ctx, runtime, err, exitCode, workspaceRoot, item)
			if runtime != nil && runtime.FeatureBranch() == "" {
				if b := resolveFeatureBranch(runtime, workspaceRoot, item.Number); b != "" {
					runtime.SetBranch(b)
				}
			}
			s.scaffoldKnowledgeAtPickup(workspaceRoot, stageWorkspace(runtime, workspaceRoot), item)
		case state.StageFeatureValidate:
			if gr := loadGateResults(workspaceRoot, item.Number); len(gr) > 0 {
				runtime.SetGateResults(gr)
				// Trace the quality gates (build/lint/test) the validate
				// stage ran (#179). Result vocabulary is "pass" | "catch".
				for _, q := range gr {
					tracer.Emit(trace.KindGateResult, string(stage), trace.GateResultPayload{
						GateName:   q.GateName,
						Source:     "quality_gate",
						Passed:     q.Result == "pass",
						Reason:     q.ErrorSummary,
						DurationMs: q.DurationMs,
					})
				}
			}
		case state.StagePRCreate:
			if u := LoadPRURL(stageWorkspace(runtime, workspaceRoot), item.Number); u != "" {
				runtime.SetPRURL(u)
				s.emitStateChanged(item.Repo, item.Number, runtime)
			}
		}

		// Stage post-condition gate (Issue #3266). Runs only when the skill
		// reported success (err == nil && exitCode == 0); a failed skill is
		// already on the failure path. A failed gate synthesizes an error
		// that maps onto the existing stage-failure branch below — the
		// retry/backtrack engine handles it like any other stage failure.
		// gateRes is hoisted out of the success block so the failure branch
		// (Issue #3268 FailureRecovery registry) can read the gate's Kind
		// and Reason when constructing a StageFailure.
		var gateRes gates.GateResult
		var gateRan bool
		if err == nil && exitCode == 0 {
			if gate, ok := s.stageGates[stage]; ok && gate != nil {
				// Trivial-change gate relaxation (#4128): for the PR gates, opt-in
				// config can relax the retry/sleep overhead when the AUTHORITATIVE
				// post-dev diff classifies as a configured trivial class. Drift-safe:
				// the classification runs on the real changed files.
				// #2637: gates judging a context file need to know whether this
				// attempt wrote it.
				gateCtx := gates.WithStageStartFingerprint(gates.WithStageStart(ctx, stageStartedAt), stageStartFingerprint)
				if stage == state.StagePRCreate || stage == state.StagePRMerge {
					gateCtx = s.gateRelaxContext(gateCtx, stage, workspaceRoot, item, runtime)
				}
				// Gates inspect the stage's output (context files), which live in
				// the worktree on isolated runs — check there, not the main root.
				gateRes = gate.Verify(gateCtx, item.Number, stageWorkspace(runtime, workspaceRoot))
				gateRan = true
				runtime.AppendStageGateResult(stage, gateRes.ToStageGateResult())
				if gateRes.Passed {
					s.reconcileAgenticPhases(runtime, item.Repo, item.Number, stage,
						stageWorkspace(runtime, workspaceRoot), stageStartedAt)
				}
				tracer.Emit(trace.KindGateResult, string(stage), trace.GateResultPayload{
					GateName:   gateRes.GateName,
					Source:     "stage_gate",
					Passed:     gateRes.Passed,
					ResultKind: string(gateRes.Kind),
					Reason:     gateRes.Reason,
					Evidence:   gateRes.Evidence,
					DurationMs: gateRes.DurationMs,
					Trigger:    "post_stage",
				})

				// Capture the authoritative change_class once feature-dev has
				// produced the diff (#4129) — DURING the run, while the worktree
				// still exists, so the run record gets the real class even after
				// the worktree is archived. Best-effort; empty stays empty.
				if gateRes.Passed && runtime.AuthoritativeChangeClass == "" {
					if cc := authoritativeChangeClass(stageWorkspace(runtime, workspaceRoot)); cc != "" {
						runtime.SetAuthoritativeChangeClass(cc)
					}
				}

				// Unexercised deliverable (#152). The validate gate has just
				// re-derived the verdict and, if the run built a suite nothing
				// executed, rewritten the artifact. Read it back here rather
				// than plumbing a second return value through GateResult: the
				// artifact is the thing pr-create and every later consumer
				// read, so a card raised from anything else could disagree
				// with the PR body describing the same run.
				if stage == state.StageFeatureValidate && gateRes.Passed {
					if doc, derr := deliverable.ReadValidateContext(
						stageWorkspace(runtime, workspaceRoot), item.Number); derr == nil {
						if f := deliverable.FindingFromArtifact(doc); f.Detected() {
							log.Printf("#%d: %s", item.Number, f.Summary())
							s.raiseUnverifiedDeliverable(item.Repo, item.Number, runtime.RunID, f)
							for _, t := range f.Tiers {
								s.raiseUnverifiedDeliverableStreak(item.Repo, t, item.Number, runtime.RunID, f.TierReasons[t])
							}
						}
						// A tier that DID run this issue resets its streak,
						// independent of whether any tier was idle (#177) — the
						// reset is "this tier executed", not "nothing was
						// detected".
						exec := deliverable.ExecutionFromArtifact(doc)
						if exec.Unit {
							s.resolveUnverifiedDeliverableStreak(item.Repo, deliverable.TierUnit)
						}
						if exec.Integration {
							s.resolveUnverifiedDeliverableStreak(item.Repo, deliverable.TierIntegration)
						}
						if exec.E2E {
							s.resolveUnverifiedDeliverableStreak(item.Repo, deliverable.TierE2E)
						}
					}
				}
				if !gateRes.Passed {
					log.Printf("#%d: stage %s post-condition gate FAILED: %s",
						item.Number, stage, gateRes.Reason)
					// KindNoOp on a clean exit is the "ended a turn on a
					// promise" failure (#74): the skill exited 0 but produced
					// no state change. Stamp a distinct marker so
					// ClassifyTerminalKind records premature_turn_end instead
					// of a generic gate failure (pr-merge's no-op still
					// classifies as pr_merge_unmerged — its matcher runs
					// first and the gate reason phrasing is preserved here).
					if gateRes.Kind == gates.KindNoOp {
						err = fmt.Errorf("premature turn end: stage exited 0 with no state change (gate no-op): %s%s", gateRes.Reason, ctxProbe.compactionNote())
					} else {
						err = gateFailureError(gateRes)
					}
					exitCode = 2
				} else {
					log.Printf("#%d: stage %s post-condition gate passed (%s)",
						item.Number, stage, gateRes.Reason)
				}

				// Anomaly detection (Issue #3267). Atomic-eligible stages that
				// run via the LLM path AND whose gate still passed AND whose
				// stage cost crossed the floor get an anomaly record persisted
				// on V2StageDetail.Anomalies. Non-blocking: a successful run
				// is not turned into a failure, only flagged.
				if gates.IsAtomicEligible(stage) {
					anomalyCost := stageCost.CostUSD
					anomalyFloor := getAnomalyFloorUSD(workspaceRoot)
					executionPath := runtime.StageExecutionPath(stage)
					if anomaly := gates.DetectAtomicLLMOverrun(stage, executionPath, anomalyCost, gateRes.Passed, anomalyFloor); anomaly != nil {
						runtime.AppendStageAnomaly(stage, anomaly.ToState())
						log.Printf("#%d: Anomaly: LLM run on atomic-eligible stage stage=%s cost=$%.4f predicate=%q",
							item.Number, stage, anomaly.StageCostUSD, anomaly.DeterministicPredicate)
						if s.telemetrySvc != nil && s.telemetryEnabled {
							s.emitRunEvent(ctx, runtime, platform.PipelineEvent{
								RunID:       runtime.RunID,
								Visibility:  runtime.RunVisibility(),
								IssueNumber: item.Number,
								EventType:   "pipeline.anomaly",
								Stage:       string(stage),
								Timestamp:   time.Now(),
								Metadata: map[string]interface{}{
									"anomaly_kind":            string(anomaly.Kind),
									"execution_path":          anomaly.ExecutionPath,
									"stage_cost_usd":          anomaly.StageCostUSD,
									"deterministic_predicate": anomaly.DeterministicPredicate,
									"floor_usd":               anomalyFloor,
								},
								SchemaVersion: "1",
							})
						}
					}
				}
			}
		}

		// A zero-change feature-dev on a partial re-run (#3163). The relap and
		// the named-dispute ending are decided first: the usual zero-change
		// case is a branch still level with its base, and the level-branch stop
		// below would otherwise end the run before either could apply.
		//
		// The remainder is re-judged once, deterministically, against the
		// earlier PR's merged diff (#3423): all met closes the issue as
		// completed, anything else books it to Backlog with the unmet list.
		var partialNoOp partialNoOpDecision
		var remainder *RemainderVerdict
		judgeRemainder := func() RemainderVerdict {
			if remainder == nil {
				v := s.judgePartialRemainder(ctx, runtime.PartialRerunScope(), item.Number, stageWorkspace(runtime, workspaceRoot))
				remainder = &v
			}
			return *remainder
		}
		if stage == state.StageFeatureDev && gateRan && gateRes.Kind == gates.KindNoOp {
			sws := stageWorkspace(runtime, workspaceRoot)
			planningPath, _ := stagecontext.ContextPath(sws, item.Number, "planning")
			rev, dispute := readOperatorRevision(planningPath), planRevisionDispute(sws, item.Number)
			var verdict RemainderVerdict
			if scope := runtime.PartialRerunScope(); scope != nil && dispute == "" && (!rev.binding() || operatorRelapped) {
				verdict = judgeRemainder()
			}
			partialNoOp = decidePartialNoOp(item.Number, runtime.PartialRerunScope(), rev, dispute, operatorRelapped, verdict)
			switch partialNoOp.Action {
			case partialNoOpRelap:
				operatorRelapped = true
				relapNote = partialNoOp.Steer
				// Lap 1's dev-{N}.json would read as stale to the gate on lap 2,
				// booking a second no-write a failure (dev_context_stale) instead
				// of the no-op it is. Remove it so lap 2 starts with none.
				if devPath, perr := stagecontext.ContextPath(sws, item.Number, "dev"); perr == nil {
					if rerr := os.Remove(devPath); rerr != nil && !os.IsNotExist(rerr) {
						log.Printf("#%d: partial re-run: could not remove lap 1 dev context: %v", item.Number, rerr)
					}
				}
				log.Printf("#%d: partial re-run: feature-dev wrote no changes on an operator-revised plan — re-dispatching it once [#3163]", item.Number)
				continue
			case partialNoOpDispute:
				log.Printf("#%d: %s", item.Number, partialNoOp.Detail)
				runtime.SetStageError(stage, partialNoOp.Detail)
				runtime.MarkPartialNoOp()
				terminalFailureKind = TerminalKindNotPipelineActionable
				return
			case partialNoOpClose:
				detail, kind := s.endPartialRemainderMet(ctx, item, runtime.PartialRerunScope().PR, verdict)
				runtime.SetStageError(stage, detail)
				if kind == TerminalKindNotPipelineActionable { // the close failed
					runtime.MarkPartialNoOp()
				}
				s.emitStateChanged(item.Repo, item.Number, runtime)
				terminalFailureKind = kind
				return
			}
		}

		// A partial-delivery re-run whose feature-dev left the branch level with
		// its base ends here, before feature-validate (#3160). Both a clean exit
		// and a gate no-op verdict (zero files recorded, or files claimed but
		// none on disk) reach it; the branch-against-base comparison inside is
		// what decides. Either way there is nothing to validate. A remainder
		// met on the earlier PR's merged diff closes the issue, ending the run
		// issue_closed (#3423); any other remainder is posted and stays open.
		if stage == state.StageFeatureDev &&
			((err == nil && exitCode == 0) || (gateRan && gateRes.Kind == gates.KindNoOp)) {
			if detail, stopped, met := s.stopNoDiffPartialRerun(ctx, runtime, item, stageWorkspace(runtime, workspaceRoot), judgeRemainder); stopped {
				kind := TerminalKindNotPipelineActionable
				if met {
					detail, kind = s.endPartialRemainderMet(ctx, item, runtime.PartialRerunScope().PR, judgeRemainder())
					s.emitStateChanged(item.Repo, item.Number, runtime)
				}
				runtime.SetStageError(stage, detail)
				if kind == TerminalKindNotPipelineActionable {
					runtime.MarkPartialNoOp()
				}
				terminalFailureKind = kind
				return
			}
		}

		// Any other zero-change partial re-run on a branch NOT level with its
		// base is still not a failure (#3163): its verdict may be right
		// (platform#1750) or wrong (#1051), and neither says anything about the
		// factory. It ends not_pipeline_actionable — no cascade strike, no
		// lifetime-cap increment.
		if partialNoOp.Action == partialNoOpBook {
			log.Printf("#%d: %s", item.Number, partialNoOp.Detail)
			runtime.SetStageError(stage, partialNoOp.Detail)
			runtime.MarkPartialNoOp()
			terminalFailureKind = TerminalKindNotPipelineActionable
			return
		}

		// #3835 WS1: reconcile false-alarm failures on terminal stages. A
		// terminal stage (pr-create, pr-merge) can complete the real work —
		// create or merge the PR — and then exit non-zero on a SECONDARY error
		// (API 429, a post-merge step glitch, an interactive AskUserQuestion
		// fallback, the ruleset-precheck false positive). Previously that paged
		// the operator and paused autonomous on work that actually landed
		// (#3806 recorded a pr-merge failure 12s AFTER its PR merged). The
		// post-condition gate is the source of truth for "did the work land"
		// (#3266) but only runs on a clean exit above — so re-run it here when
		// the skill reported failure. If it passes, the work is done: clear the
		// error instead of failing, paging, and retrying completed work.
		if (err != nil || exitCode != 0) && !gateRan && isTerminalStage(stage) {
			if gate, ok := s.stageGates[stage]; ok && gate != nil {
				recon := gate.Verify(gates.WithStageStartFingerprint(gates.WithStageStart(ctx, stageStartedAt), stageStartFingerprint), item.Number, stageWorkspace(runtime, workspaceRoot))
				gateRan = true
				gateRes = recon
				runtime.AppendStageGateResult(stage, recon.ToStageGateResult())
				tracer.Emit(trace.KindGateResult, string(stage), trace.GateResultPayload{
					GateName:   recon.GateName,
					Source:     "stage_gate",
					Passed:     recon.Passed,
					ResultKind: string(recon.Kind),
					Reason:     recon.Reason,
					Evidence:   recon.Evidence,
					DurationMs: recon.DurationMs,
					Trigger:    "terminal_reconcile",
				})
				if recon.Passed {
					log.Printf("#%d: stage %s reported failure (exit=%d) but post-condition gate passed (%s) — reconciling to success (#3835)",
						item.Number, stage, exitCode, recon.Reason)
					err = nil
					exitCode = 0
					if s.telemetrySvc != nil && s.telemetryEnabled {
						s.emitRunEvent(ctx, runtime, platform.PipelineEvent{
							RunID:         runtime.RunID,
							Visibility:    runtime.RunVisibility(),
							IssueNumber:   item.Number,
							EventType:     "pipeline.failure_reconciled",
							Stage:         string(stage),
							Timestamp:     time.Now(),
							Metadata:      map[string]interface{}{"gate_reason": recon.Reason},
							SchemaVersion: "1",
						})
					}
				}
			}
		}

		// #3873 Case 1: non-terminal complement to the #3835 terminal reconcile
		// above. A non-terminal `feature-*` stage can exit non-zero in pre-flight
		// (the ~120ms / zero-token deaths) on an issue whose work ALREADY landed
		// in a prior run — the PR merged, the issue closed. Recording that as a
		// success:false exit-record re-introduces false-failure paging (the TS
		// notifier and health consumers treat it as a real failure). The terminal
		// block can't cover these stages: it calls the PR-context post-condition
		// gate, which feature-* stages have no equivalent for. So run a lightweight
		// forge resolution check here instead — issue CLOSED or branch PR
		// merged/open — and on a positive result clear the failure so the written
		// record is success:true. Guarded on !isTerminalStage so the two blocks are
		// mutually exclusive and the terminal path (#3835 WS1) is untouched. Fails
		// closed: any query error returns false → the failure is preserved.
		//
		// reconciledNonTerminal records that THIS stage's failure was cleared by
		// the reconcile below (#299). Two things key off it, both at the end of
		// this iteration: the #2870 output-context check is skipped for the
		// reconciled stage, and the run then finishes rather than advancing.
		// Scoped to one loop iteration on purpose: it must never leak to the
		// next stage.
		//
		// reconciledArm carries the same fact PAST the loop (the completion block
		// needs it, #398), so it is declared above the loop — and cleared here,
		// each iteration, so it can only ever describe how the run ENDED. Today a
		// fired arm always breaks the loop in the same iteration, so the clear is
		// a no-op; it exists so a future `continue` inserted between the reconcile
		// and the break cannot leave a stale Done on a run that went on to finish
		// normally.
		reconciledNonTerminal := false
		reconciledArm = reconcileNone
		if (err != nil || exitCode != 0) && !isTerminalStage(stage) {
			// Resolve worktree-first (#299). The bare workspace-root lookup this
			// used to do answers "" on every worktree-isolated run, because
			// issue-{N}.json is written INSIDE the worktree — and with an empty
			// branch reconcileIssueResolved silently drops the branch-PR half of
			// the check, so a stage that died AFTER its PR merged was recorded
			// success:false and paged.
			branch := resolveFeatureBranch(runtime, workspaceRoot, item.Number)
			// The run's two IDENTITY facts, which are what let the PR probe tell
			// THIS run's open PR from a prior run's (#398): the PR number this
			// run's pr-create recorded in pr-{N}.json, and whether pr-create ran
			// at all. Both are content-free on purpose — a head-SHA or ancestry
			// comparison misclassifies in BOTH directions here (see
			// prOpenPROwnedByRun), because the rewind re-dispatch commits on the
			// branch and issue-pickup resets it to the pushed tip. Read from the
			// checkout the stages actually executed in, the same way the recovery
			// registry reads it (#275). A missing record answers 0, which the
			// probe's fail-closed rule handles.
			recordedPRNumber := loadPRNumberForRecovery(stageWorkspace(runtime, workspaceRoot), item.Number)
			runReachedPRCreate := hasReachedPRCreate(runtime)
			// issue-pickup is exempt: it is the stage that CREATES the branch
			// (SetBranch fires immediately after it, in the post-stage metadata
			// switch), so on a failed pickup no branch can exist by construction
			// and the line would fire on every one of them. The log must mean "a
			// branch should exist but nothing could name it" (#299).
			if branch == "" && stage != state.StageIssuePickup {
				// Nothing could name the branch, so only the issue-closed half of
				// the check can run. Pre-#299 that degradation was silent, which
				// is precisely why the worktree blindness survived: a check that
				// cannot name its subject must say so rather than quietly
				// answering "no". Deliberately does NOT claim which sources were
				// consulted — a runtime that died before the execution manager
				// stamped its worktree never had one to consult.
				log.Printf("#%d: non-terminal stage %s failed but no feature branch could be determined "+
					"from any source — skipping the PR-landed reconcile check; only the issue-closed "+
					"check runs (#299)",
					item.Number, stage)
			}
			// Bound the (up to two) sequential gh calls so a slow / rate-limited
			// GitHub never blocks the stage loop indefinitely. 15s matches the TS
			// notifier's execFile timeout and the gate's gh budget. On timeout the
			// helper's exec errors → fails closed (failure preserved).
			reconCtx, cancelRecon := context.WithTimeout(ctx, 15*time.Second)
			arm := reconcileIssueResolved(reconCtx, item, branch, recordedPRNumber, runReachedPRCreate)
			cancelRecon()
			if arm.reconciled() {
				// Name the evidence, not the category. The pre-#398 line said
				// "closed / branch PR landed" for every arm, so a reconcile driven
				// by an open PR read in the log exactly like one driven by a merge.
				log.Printf("#%d: non-terminal stage %s reported failure (exit=%d, err=%v) but %s — reconciling to success (#3873)",
					item.Number, stage, exitCode, err, arm.evidence())
				err = nil
				exitCode = 0
				reconciledNonTerminal = true
				reconciledArm = arm
				if s.telemetrySvc != nil && s.telemetryEnabled {
					s.emitRunEvent(ctx, runtime, platform.PipelineEvent{
						RunID:       runtime.RunID,
						Visibility:  runtime.RunVisibility(),
						IssueNumber: item.Number,
						EventType:   "pipeline.failure_reconciled",
						Stage:       string(stage),
						Timestamp:   time.Now(),
						Metadata: map[string]interface{}{
							"reason": "non-terminal stage; issue resolved on forge",
							"arm":    arm.String(),
						},
						SchemaVersion: "1",
					})
				}
			}
		}

		// Protected paths (#1970). Runs after every stage, whatever its exit
		// and after both reconciles, so neither a clean exit, a disabled gate
		// nor a reconcile-to-success can let a stage's change to the
		// publication-boundary allowlist through. A hit fails the stage.
		if pp := gates.CheckProtectedPaths(stageWorkspace(runtime, workspaceRoot)); !pp.Passed {
			runtime.AppendStageGateResult(stage, pp.ToStageGateResult())
			tracer.Emit(trace.KindGateResult, string(stage), trace.GateResultPayload{
				GateName:   pp.GateName,
				Source:     "protected_paths",
				Passed:     false,
				ResultKind: string(pp.Kind),
				Reason:     pp.Reason,
				Evidence:   pp.Evidence,
				DurationMs: pp.DurationMs,
				Trigger:    "post_stage",
			})
			log.Printf("#%d: stage %s %s", item.Number, stage, pp.Reason)
			err = fmt.Errorf("stage gate failed: %s", pp.Reason)
			exitCode = 2
			gateRan = true
			gateRes = pp
			reconciledNonTerminal = false
			reconciledArm = reconcileNone
		}

		// Persist state to disk after each stage completes
		if persistErr := persistPipelineState(runtime, workspaceRoot); persistErr != nil {
			log.Printf("#%d: failed to persist state: %v", item.Number, persistErr)
		}

		// Issue #3605: persist per-stage forensic record (success or failure)
		// to .git/nightgauge/pipeline/exit-records/<UTC-day>.jsonl. Healthy
		// runs anchor what "normal" looks like for ratio-based health analysis;
		// failed runs make the next post-mortem debuggable in 30 seconds
		// instead of an hour. Best-effort — a write failure logs but never
		// blocks pipeline progress. See docs/STAGE_EXIT_DIAGNOSTIC.md.
		// Record the terminating stage's ground-truth token/cost data on the
		// failure path (Issue #146) — so BuildV2Record's failed-stage synthesis
		// branch can populate tokens.per_stage even when this stage never
		// reaches CompleteStage/CompleteStageWithCost above (e.g. a terminal
		// kill before the run loop returns here). Success already flows
		// through CompletedStages normally; recording it unconditionally would
		// let a stale synthesized entry mask a real per-stage bug there.
		// The booked figures, not the result's (#1899): a stage priced from
		// tokens has no CLI-reported cost, so the result's would record $0.
		if exitCode != 0 || err != nil {
			recordTerminatingStageTokens(runtime, stage, stageCost.Input, stageCost.Output, stageCost.CacheRead, stageCost.CostUSD)
		}

		prStateAtExit := detMergePRState
		s.writeStageExitRecord(item, stage, runtime, result, exitCode, err,
			actualCostUsd, servedModel, inputTokens, outputTokens, cacheReadTokens,
			stageStartedAt, workspaceRoot, prStateAtExit, SizeBucketForScore(complexityScore))

		// Trace the stage exit summary (#179). Full forensics stay in the
		// exit-records store, joined by run_id (ADR 013 non-duplication rule).
		{
			exitPayload := trace.StageExitPayload{
				Success:   err == nil && exitCode == 0,
				ExitCode:  exitCode,
				ElapsedMs: time.Since(stageStartedAt).Milliseconds(),
				Model:     servedModel,
				CostUSD:   stageCost.CostUSD,
			}
			// stageFailureText, not err.Error(): a CLI-mode failure arrives with
			// err == nil and the reason on the result, so gating on `err != nil`
			// left every CLI stage's trace exit with no terminal kind at all
			// (#533).
			if !exitPayload.Success {
				if failText := stageFailureText(err, result); failText != "" {
					exitPayload.TerminalKind = ReclassifyForHostSleep(
						ResolveTerminalKind(gateRan, gateRes.TerminalKind, false, failText),
						HostSleptDuration(stageStartedAt, time.Now()))
				}
			}
			if gateRan {
				exitPayload.GateKind = string(gateRes.Kind)
			}
			if !exitPayload.Success && isPartialNoOpSettlement(err) {
				exitPayload.TerminalKind = TerminalKindNotPipelineActionable
				exitPayload.GateKind = diagnostics.GateKindPartialNoOp
			}
			tracer.Emit(trace.KindStageExit, string(stage), exitPayload)
		}

		if s.onStageComplete != nil {
			s.onStageComplete(item.Repo, item.Number, string(stage), err, stageCost, servedModel)
		}

		if err != nil || exitCode != 0 {
			// Network-unavailable abort (Issue #3296): short-circuit before any
			// retry / escalation / stall-recovery logic. The cancellation came
			// from outside (TS watchdog observed sustained connectivity loss);
			// retrying or escalating model would just spend more tokens against
			// the same outage. Mark terminal kind, record stage error, return.
			// Operator stop (#1487): the scheduler killed this stage. Checked
			// FIRST, and structurally — a SIGTERM'd stage exits 143 with
			// whatever its last words happened to be, so every text-based
			// classification below would answer for the wrong question. Short
			// circuit before retry, escalation and stall recovery, all of which
			// would relaunch work an operator just asked to stop.
			if result != nil && result.Cancelled {
				terminalFailureKind = TerminalKindOperatorStop
				// The structured verdict, not the text, is what the autonomous
				// completion callback and both run-record writers read (#1848).
				runtime.SetStageOperatorStoppedError(stage, terminalFailureReason(exitCode, err, "stage stopped by the operator"))
				s.emitStateChanged(item.Repo, item.Number, runtime)
				log.Printf("#%d: stage %s stopped by the operator (exit %d) — not the issue's failure, no retry, no escalation",
					item.Number, stage, exitCode)
				return
			}

			// A partial re-run that pr-create's no-diff settlement parked
			// (#3487). Booked here, where the run returns, and ahead of every
			// retry, recovery and escalation: the branch is level with its
			// base, so another attempt reaches the same stop.
			if isPartialNoOpSettlement(err) {
				runtime.SetStageError(stage, err.Error())
				runtime.MarkPartialNoOp()
				terminalFailureKind = TerminalKindNotPipelineActionable
				s.emitStateChanged(item.Repo, item.Number, runtime)
				log.Printf("#%d: stage %s ended a partial-delivery no-op — no retry, no escalation", item.Number, stage)
				return
			}

			// Host sleep (#3136): a stage whose wall-clock span exceeds its
			// awake span by more than HostSleepThreshold failed because a limit
			// expired while the host slept. Short circuit before retry,
			// escalation and stall recovery — none of them addresses a sleeping
			// host — and book it as infrastructure.
			if s.bookHostSleptStage(item.Number, stage, runtime, stageStartedAt,
				ResolveTerminalKind(gateRan, gateRes.TerminalKind, false, stageFailureText(err, result)),
				stageFailureText(err, result)) {
				terminalFailureKind = TerminalKindHostSlept
				s.emitStateChanged(item.Repo, item.Number, runtime)
				return
			}

			if errors.Is(err, ErrNetworkUnavailable) {
				terminalFailureKind = TerminalKindNetworkUnavailable
				runtime.SetStageError(stage, err.Error())
				s.emitStateChanged(item.Repo, item.Number, runtime)
				log.Printf("#%d: stage %s aborted by network-outage circuit breaker — no retry, no escalation",
					item.Number, stage)
				if s.telemetrySvc != nil && s.telemetryEnabled {
					s.emitRunEvent(ctx, runtime, platform.PipelineEvent{
						RunID:       runtime.RunID,
						Visibility:  runtime.RunVisibility(),
						IssueNumber: item.Number,
						EventType:   "stage_error",
						Stage:       string(stage),
						Timestamp:   time.Now(),
						Metadata: map[string]interface{}{
							"error":            err.Error(),
							"failure_category": "network",
							"abort_source":     "watchdog_connectivity_threshold",
						},
						SchemaVersion: "1",
					})
				}
				return
			}

			// Deterministic PR-stage GitHub rate-limit deferral (Issue #3976).
			// The deterministic pr-merge/pr-create path declined because the
			// GitHub bucket is exhausted, and the LLM path was deliberately
			// skipped. Short-circuit BEFORE retry / model-escalation / recovery —
			// all of which would re-run the stage straight into the same wall —
			// and route to the environmental recovery path: the github-quota-low
			// marker classifies to TerminalKindGitHubQuotaLow, whose
			// onPipelineComplete handler applies a GLOBAL quota cooldown until the
			// bucket resets, reverts the issue to Ready, and does NOT count it
			// toward the lifetime-failure cap (#3896). The #3835 reconcile gate
			// above already cleared err/exitCode if the merge actually landed, so
			// reaching here means the work genuinely did not land.
			if prStageRateLimited {
				terminalFailureKind = TerminalKindGitHubQuotaLow
				runtime.SetStageError(stage, err.Error())
				s.emitStateChanged(item.Repo, item.Number, runtime)
				log.Printf("#%d: stage %s deferred — GitHub rate limit; no LLM fallback, will retry after bucket reset [#3976]",
					item.Number, stage)
				if s.telemetrySvc != nil && s.telemetryEnabled {
					s.emitRunEvent(ctx, runtime, platform.PipelineEvent{
						RunID:       runtime.RunID,
						Visibility:  runtime.RunVisibility(),
						IssueNumber: item.Number,
						EventType:   "stage_error",
						Stage:       string(stage),
						Timestamp:   time.Now(),
						Metadata: map[string]interface{}{
							"error":            err.Error(),
							"failure_category": "github_rate_limit",
							"execution_path":   "deterministic",
						},
						SchemaVersion: "1",
					})
				}
				return
			}

			// Endpoint failover (#1679): a stage that lost its endpoint
			// before its first step finished (no usage reported) is
			// re-dispatched, after a backoff, on another endpoint serving the
			// same model id — at most once per endpoint serving it. Checked
			// before every retry, escalation and recovery path, none of which
			// can help a server that stopped answering.
			if endpointHeld.Endpoint != "" {
				lostKind := ResolveTerminalKind(gateRan, gateRes.TerminalKind, false, stageFailureText(err, result))
				noStep := result == nil || (result.InputTokens == 0 && result.OutputTokens == 0)
				if endpointFailoverDecision(endpointHeld, lostKind, noStep, endpointFailovers) {
					endpointFailovers++
					endpointLost[endpointHeld.Endpoint] = true
					endpointFailoverFrom = endpointHeld.Endpoint
					log.Printf("#%d: stage %s lost endpoint %s (%s) before its first step; failing over (%d/%d)",
						item.Number, stage, endpointHeld.Endpoint, lostKind, endpointFailovers, endpointHeld.Candidates-1)
					if sleepEndpointFailoverBackoff(ctx, endpointFailovers) {
						continue // Re-dispatch the same stage on another endpoint
					}
				}
			}

			// Budget-aware retry: check if partial work was committed (Issue #2338).
			//
			// PRIMARY signal — in-memory from IPC (#3666 follow-up). The TS
			// HeadlessOrchestrator now stamps BudgetExceeded / ShippedPartially /
			// ShippedPRNumber directly on the StageRunResult so the scheduler
			// reads what TS observed without disk-path coordination. This
			// replaces the budget-overrun-{N}.json file lookup, which silently
			// broke for multi-repo workspaces (TS wrote to the per-issue
			// worktree, Go read from workspaceRoot — they diverged for any
			// non-primary repo, e.g. acme/dashboard#443).
			if result != nil && result.BudgetExceeded {
				if result.ShippedPartially {
					// A budget-killed pr-merge cannot be trusted as "shipped"
					// without a MERGED check — otherwise this fast-advance skips
					// the verifier and reports phantom success (#4070 review).
					if stage == state.StagePRMerge && s.verifyPRMergeForStage(ctx, item, runtime, "budget-shipped") {
						return
					}
					log.Printf("#%d: stage %s budget-killed but shipped (PR #%d) — advancing to next stage (no retry needed)",
						item.Number, stage, result.ShippedPRNumber)
					runtime.CompleteStageWithCost(0, 0, 0, 0, 0)
					err = nil
					exitCode = 0
					terminalFailureKind = ""
					stageIdx++
					continue
				}
				// Non-shipped budget kill — fall through to the disk-file
				// path below, which still handles the #2338 WIP-retry case
				// for stages that did commit partial work without producing
				// a PR (feature-dev, feature-validate, etc.).
			}

			// LEGACY / FALLBACK — disk-file budget-overrun signal (#2338).
			// Kept for backward compatibility with older TS extensions that
			// don't yet stamp BudgetExceeded on the IPC result, and for the
			// WIP-retry path that still uses the WIPBranch field. Resolves
			// via loadWorktreePath so single-repo runs still find the file.
			overrunBase := loadWorktreePath(workspaceRoot, item.Number)
			overrunFile := pipelineStatePath(overrunBase, fmt.Sprintf("budget-overrun-%d.json", item.Number))
			if overrun, readErr := ReadBudgetOverrun(overrunFile); readErr == nil {
				stageKey := fmt.Sprintf("%s:%d", string(stage), item.Number)
				if overrun.ShippedPartially {
					// Same MERGED guard as the in-memory path: a budget-shipped
					// pr-merge must still be verified before it counts (#4070).
					if stage == state.StagePRMerge && s.verifyPRMergeForStage(ctx, item, runtime, "budget-shipped") {
						os.Remove(overrunFile)
						return
					}
					log.Printf("#%d: stage %s budget-killed but shipped (PR #%d, %.1fx overrun) — advancing to next stage (no retry needed)",
						item.Number, stage, overrun.ShippedPRNumber, overrun.OverrunRatio)
					os.Remove(overrunFile)
					runtime.CompleteStageWithCost(0, 0, 0, 0, 0)
					err = nil
					exitCode = 0
					terminalFailureKind = ""
					stageIdx++
					continue
				}
				if overrun.WIPCommitted && overrun.OverrunRatio < 3.0 && s.budgetRetries[stageKey] < 1 {
					s.budgetRetries[stageKey]++
					log.Printf("#%d: stage %s budget-killed (%.1fx overrun, WIP on %s) — retrying with partial work",
						item.Number, stage, overrun.OverrunRatio, overrun.WIPBranch)
					os.Remove(overrunFile)
					continue // Retry same stage (stageIdx not incremented)
				}
				log.Printf("#%d: stage %s budget-killed (%.1fx overrun) — no retry (retries=%d, wip=%v)",
					item.Number, stage, overrun.OverrunRatio, s.budgetRetries[stageKey], overrun.WIPCommitted)
				os.Remove(overrunFile)
			}

			// If the runner already evaluated and recorded escalation (IPC mode), retry directly.
			if result != nil && result.EscalationRecorded {
				tracer.Emit(trace.KindComplexityEscalation, string(stage), trace.EscalationPayload{
					Direction: "up",
					FromModel: model,
					ToModel:   s.retryEngine.CurrentModel(string(stage)),
					Reasoning: "stage failed; escalation evaluated and recorded by the IPC runner",
					Trigger:   "runner_recorded",
				})
				log.Printf("#%d: stage %s failed — escalation recorded by runner, retrying",
					item.Number, stage)
				continue
			}

			// If the runner classified an API model rejection and recorded the
			// sticky tier downgrade (IPC mode, #42), notify + retry directly —
			// the model resolution above picks up the substitution.
			if result != nil && result.FallbackRecorded {
				runtime.AppendEscalation(state.EscalationRecord{
					Stage:     stage,
					FromModel: result.FallbackFromModel,
					ToModel:   result.FallbackToModel,
					Reason:    state.EscalationReasonModelUnavailable,
					At:        time.Now(),
				})
				tracer.Emit(trace.KindComplexityEscalation, string(stage), trace.EscalationPayload{
					Direction: "down",
					FromModel: result.FallbackFromModel,
					ToModel:   result.FallbackToModel,
					Reasoning: "model rejected by API; sticky downgrade for the rest of the run",
					Trigger:   "model_unavailable",
				})
				log.Printf("#%d: stage %s — model %s rejected by API; falling back to %s for the rest of the run",
					item.Number, stage, result.FallbackFromModel, result.FallbackToModel)
				// The card is raised HERE as well as at the cap-recovery block
				// below, because this branch is the IPC path's descent and it
				// `continue`s before that block is ever reached (#1545). The
				// IPC path is where the reported harm happened, so a card that
				// only fired on the Go-direct arm would be absent from exactly
				// the mode it was written for.
				s.raiseCapFallback(item, runtime, stage, CapRecoveryDecision{
					Verdict:   CapRecoveryDescendTier,
					Downgrade: DowngradeDecision{NewTier: result.FallbackToModel},
					Why:       capDescentReason(result.FallbackReason, result.FallbackFromModel, result.FallbackToModel),
				})
				s.fireModelFallback(item.Repo, item.Number, stage,
					result.FallbackFromModel, result.FallbackToModel, result.ErrorText)
				continue
			}

			// Adaptive stall-recovery (Issue #3005). Runs BEFORE model
			// escalation: stall-kill is rarely a model-capacity issue, and
			// re-planning is a more accurate response. Cost-cap kills (#3002)
			// are NEVER retried — operator's per-stage cap contract takes
			// precedence. See ADR-004.
			stallErrMsg := stageFailureText(err, result)
			stallKind := ResolveTerminalKind(gateRan, gateRes.TerminalKind, false, stallErrMsg)
			isStallKill := terminalkind.IsStallShapedKill(stallKind)
			isCostCapKill := HasCostCapKillMarker(stallErrMsg)
			softQuotaStall := isStallKill && IsWarningOnlyQuotaDetail(stallErrMsg)
			if isStallKill && !isCostCapKill {
				// Issue #3542: budget-aware model escalation. When a stall-kill
				// occurs AND the pipeline has already burned >50% of its USD
				// budget ceiling, a same-model stall-retry is likely to burn
				// the rest of the budget the same way. Prefer escalating the
				// model (sonnet → opus) — a stronger model is more likely to
				// finish within the remaining budget than a re-plan retry.
				// Not after a quota warning (#2711): the stronger model spends
				// the bucket that warned.
				if pipelineBudgetCeilingUSD > 0 && !softQuotaStall {
					budgetRatio := runtime.TotalCostUSD / pipelineBudgetCeilingUSD
					if budgetRatio > 0.5 {
						escalation := s.retryEngine.EvaluateEscalation(string(stage), model)
						if escalation.ShouldEscalate {
							log.Printf("#%d: stall-kill with >50%% budget consumed ($%.2f/$%.2f) — escalating model to %s",
								item.Number, runtime.TotalCostUSD, pipelineBudgetCeilingUSD, escalation.NewModel)
							s.retryEngine.RecordEscalation(string(stage), escalation.NewModel)
							// The DURABLE half (#463). RecordEscalation only
							// bumps a process-memory counter on the retry
							// engine; nothing persists it, so before this the
							// run's own record showed no escalation at all.
							runtime.AppendEscalation(state.EscalationRecord{
								Stage:     stage,
								FromModel: model,
								ToModel:   escalation.NewModel,
								Reason:    state.EscalationReasonBudgetStall,
								At:        time.Now(),
							})
							tracer.Emit(trace.KindComplexityEscalation, string(stage), trace.EscalationPayload{
								Direction: "up",
								FromModel: model,
								ToModel:   escalation.NewModel,
								Reasoning: fmt.Sprintf("stall-kill with >50%% of budget ceiling consumed ($%.2f/$%.2f) — a stronger model is more likely to finish within the remaining budget than a re-plan retry", runtime.TotalCostUSD, pipelineBudgetCeilingUSD),
								Trigger:   "stall_budget",
							})
							continue // retry same stage with the escalated model
						}
					}
				}

				if stallRetryCount == 0 &&
					GetAdaptiveStallRecoveryEnabled(workspaceRoot) &&
					RetryInPlaceOnTimeout(stage, stallErrMsg, workspaceRoot, item.Number) {
					stallRetryCount++
					log.Printf("#%d: %s — %s hit its stage timeout after feature-dev finished; retrying %s in place rather than rewinding to feature-planning",
						item.Number, StallRetriedOutcome, stage, stage)
					continue // retry the same stage; the plan and implementation already passed their gates
				}

				if stallRetryCount == 0 &&
					CanRewindFromStage(stage) &&
					GetAdaptiveStallRecoveryEnabled(workspaceRoot) {

					signal := ClassifyStallSignal(stage, stallErrMsg, workspaceRoot, item.Number)
					if writeErr := WriteSyntheticFeedbackContext(workspaceRoot, item.Number, signal); writeErr != nil {
						log.Printf("#%d: stall-recovery: failed to write feedback context: %v",
							item.Number, writeErr)
					} else {
						feedbackPath := pipelineStatePath(workspaceRoot, fmt.Sprintf("feedback-%d.json", item.Number))
						decision, btErr := s.retryEngine.EvaluateBacktrack(feedbackPath)
						if btErr != nil {
							log.Printf("#%d: stall-recovery: failed to evaluate backtrack: %v",
								item.Number, btErr)
						} else if decision.ShouldBacktrack {
							s.retryEngine.RecordBacktrack(string(stage), string(decision.TargetStage), decision.SignalType)
							recordRunBacktrack(runtime, workspaceRoot, item.Number, stage, decision.TargetStage, decision.SignalType, decision.Rationale) // durable (#3081, #2844)
							stallRetryCount++
							tracer.Emit(trace.KindBacktrack, string(stage), trace.BacktrackPayload{
								FromStage:   string(stage),
								TargetStage: string(decision.TargetStage),
								SignalType:  decision.SignalType,
								Rationale:   decision.Rationale,
								Trigger:     "stall_recovery",
							})
							log.Printf("#%d: %s — stall-kill in %s, rewinding to %s (signal=%s)",
								item.Number, StallRetriedOutcome, stage, decision.TargetStage, signal.SignalType)
							if s.telemetrySvc != nil && s.telemetryEnabled {
								s.emitRunEvent(ctx, runtime, platform.PipelineEvent{
									RunID:       runtime.RunID,
									Visibility:  runtime.RunVisibility(),
									IssueNumber: item.Number,
									EventType:   "stall_retried",
									Stage:       string(stage),
									Timestamp:   time.Now(),
									Metadata: map[string]interface{}{
										"signal_type":  signal.SignalType,
										"target_stage": string(decision.TargetStage),
										"killed_stage": string(stage),
										"retry_count":  stallRetryCount,
									},
									SchemaVersion: "1",
								})
							}
							for i, st := range stages {
								if st == decision.TargetStage {
									stageIdx = i
									break
								}
							}
							continue // Rewind — re-run from feature-planning
						} else {
							log.Printf("#%d: stall-recovery: backtrack blocked (limit=%v, oscillation=%v) — falling through to terminal",
								item.Number, decision.LimitReached, decision.OscillationBlocked)
						}
					}
				} else if stallRetryCount >= 1 {
					// Second stall-kill in the same run — terminal. Mark the
					// stage detail with the agent-bucket failure_category and
					// set terminal_failure_kind so the V3 record reads
					// correctly. Then fall through to the terminal path
					// (skipping model escalation — escalation on a re-stall
					// after a re-plan retry is double-spend).
					afterRetryCategory := killedAfterRetryCategory(stallKind)
					stageFailureCategories[string(stage)] = afterRetryCategory
					terminalFailureKind = stallKind
					log.Printf("#%d: stall-kill after retry — marking stage %s as %s",
						item.Number, stage, afterRetryCategory)
					// stallErrMsg, not `%v` of err: in CLI mode err is nil, so
					// the old form persisted the literal "exit 1: <nil>" — the
					// exact string #533 exists to remove — on the one path this
					// change made reachable for CLI mode at all (pre-#533
					// stallErrMsg was always "", so isStallKill was false and
					// this branch never ran). It is also the text the sibling
					// telemetry call below already reports.
					runtime.SetStageError(stage, terminalFailureReason(exitCode, err, stallErrMsg))
					s.emitStateChanged(item.Repo, item.Number, runtime)
					if s.telemetrySvc != nil && s.telemetryEnabled {
						s.emitRunEvent(ctx, runtime, platform.PipelineEvent{
							RunID:       runtime.RunID,
							Visibility:  runtime.RunVisibility(),
							IssueNumber: item.Number,
							EventType:   "stage_error",
							Stage:       string(stage),
							Timestamp:   time.Now(),
							Metadata: map[string]interface{}{
								"error":            stallErrMsg,
								"exit_code":        exitCode,
								"model":            model,
								"failure_category": afterRetryCategory,
							},
							SchemaVersion: "1",
						})
					}
					return // Pipeline failed terminally on second stall
				}
			}

			// FailureRecovery registry (Issue #3268). Consult after
			// stall-recovery doesn't apply and BEFORE model escalation —
			// most matched cases are deterministically resolvable, so
			// recovering for free is preferable to spending tokens on a
			// stronger model. When the registry returns matched=false the
			// caller falls through to escalation unchanged.
			if s.recoveryRegistry != nil {
				// stageFailureText, not err.Error(): CLI mode's failures arrive
				// with err == nil, so every recovery matcher saw an empty
				// StageError and TerminalKind="" — the auto-triage registry was
				// structurally blind on the whole CLI path (#533). Safe to widen
				// only because ErrorText is now the adapter's own stderr reason
				// and never the model-authored stdout transcript, which the
				// matchers would otherwise pattern-match against.
				stageErrText := stageFailureText(err, result)
				// Recovery actions read `.git/nightgauge/pipeline/*-{N}.json` and run git/
				// gh against the tree the stages executed in. On worktree-isolated
				// runs that is the worktree, not the canonical root — so resolve it
				// the same way the deterministic dispatch and the LLM path do (#275).
				// Passing the bare root made pr-{N}.json invisible (PRNumber=0) and
				// pointed every git-op recovery (branch-out-of-date rebase,
				// SkillExitedWithoutCreatingPR re-run) at the main checkout.
				recoveryWS := stageWorkspace(runtime, workspaceRoot)
				failure := recovery.StageFailure{
					Stage:          stage,
					GateName:       "",
					GateKind:       gates.KindOK,
					Reason:         "",
					Evidence:       nil,
					StageError:     stageErrText,
					TerminalKind:   ResolveTerminalKind(gateRan, gateRes.TerminalKind, false, stageErrText),
					PRNumber:       loadPRNumberForRecovery(recoveryWS, item.Number),
					Workspace:      recoveryWS,
					IssueNumber:    item.Number,
					Repo:           item.Repo,
					AttemptOrdinal: recoveryAttemptsThisRun + 1,
					RunID:          runtime.RunID,
				}
				if heldMergeLock != nil {
					// A CI wait on an updated head yields the lock (#2980).
					failure.YieldMergeLock = func() func() {
						lock := heldMergeLock
						releaseMergeLock()
						return func() {
							lock.Lock()
							heldMergeLock = lock
						}
					}
				}
				if gateRan {
					failure.GateName = gateRes.GateName
					failure.GateKind = gateRes.Kind
					failure.Reason = gateRes.Reason
					failure.Evidence = gateRes.Evidence
				}
				// dispatchCtx: a recovery that re-runs the merge runner draws on
				// the stage run's branch-update limit too (#4362).
				if result, matched := s.recoveryRegistry.TryRecover(dispatchCtx, failure, recoveryAttemptsThisRun); matched {
					// Cap-exempt actions (conflict-recovery) carry their own
					// per-edge bound and must not draw from the global per-run
					// pool, or an unrelated earlier recovery would silently
					// shorten the configured max_dev_redispatch (#4072 review).
					if !s.recoveryRegistry.IsCapExempt(result.Action) {
						recoveryAttemptsThisRun++
					}
					runtime.AppendRecoveryAttempt(stage, recovery.ToStateRecoveryAttempt(result))
					tracer.Emit(trace.KindRecoveryRetry, string(stage), trace.RecoveryRetryPayload{
						Action:         result.Action,
						Recovered:      result.Recovered,
						Reason:         result.Reason,
						Evidence:       result.Evidence,
						FollowUp:       result.FollowUp,
						AttemptOrdinal: failure.AttemptOrdinal,
						DurationMs:     result.DurationMs,
					})
					// Persist the recovery attempt immediately so the
					// runtime-{issue}-{runId}.json snapshot reflects it before the
					// next iteration runs; the success block's persist
					// is skipped on the failure→recovery path.
					if persistErr := persistPipelineState(runtime, workspaceRoot); persistErr != nil {
						log.Printf("#%d: failed to persist state after recovery attempt: %v", item.Number, persistErr)
					}
					if s.telemetrySvc != nil && s.telemetryEnabled {
						s.emitRunEvent(ctx, runtime, platform.PipelineEvent{
							RunID:       runtime.RunID,
							Visibility:  runtime.RunVisibility(),
							IssueNumber: item.Number,
							EventType:   "pipeline.recovery_attempt",
							Stage:       string(stage),
							Timestamp:   time.Now(),
							Metadata: map[string]interface{}{
								"action":          result.Action,
								"recovered":       result.Recovered,
								"reason":          result.Reason,
								"follow_up":       result.FollowUp,
								"cost_usd":        result.CostUSD,
								"duration_ms":     result.DurationMs,
								"attempt_ordinal": failure.AttemptOrdinal,
							},
							SchemaVersion: "1",
						})
					}
					if result.Recovered {
						log.Printf("#%d: stage %s self-healed via %s (%s)",
							item.Number, stage, result.Action, result.Reason)
						err = nil
						exitCode = 0
						stageIdx++
						continue
					}
					// A deterministic action may decline to recover the stage
					// in place yet set up a backward rewind by emitting a
					// feedback signal (e.g. conflict-recovery-loop emits
					// CONFLICT_RESOLUTION_NEEDED targeting feature-dev — #4072).
					// When the action signals the stage can resume via the
					// feedback-rewind path, honor the feedback file: rewind to
					// the target stage instead of falling through to terminal.
					// The LLM work happens in the rewound stage, keeping the
					// recovery action itself deterministic.
					if result.FollowUp == recovery.FollowUpStageCanResume && result.BacktrackTargetStage != "" {
						// A deterministic action set BacktrackTargetStage directly on
						// the result (abandoned-commit-recoverable, #191) — resume at
						// that stage without going through the feedback-file signal
						// mechanism conflict-recovery-loop uses. This is a one-shot
						// rewind: the target stage's Matches() predicate excludes
						// itself, so the action cannot re-fire and loop, unlike the
						// conflict-recovery edge below which is a deliberately-repeated
						// bounded loop.
						targetStage := state.PipelineStage(result.BacktrackTargetStage)
						s.retryEngine.RecordBacktrack(string(stage), result.BacktrackTargetStage, result.Action)
						recordRunBacktrack(runtime, workspaceRoot, item.Number, stage, targetStage, result.Action, "") // durable (#3081, #2844)
						tracer.Emit(trace.KindBacktrack, string(stage), trace.BacktrackPayload{
							FromStage:   string(stage),
							TargetStage: result.BacktrackTargetStage,
							SignalType:  result.Action,
							Rationale:   result.Reason,
							Trigger:     "recovery_resume",
						})
						log.Printf("#%d: recovery %s — resuming %s → %s",
							item.Number, result.Action, stage, result.BacktrackTargetStage)
						if detail, ok := recordValidationSkipped(runtime, stages, stage, targetStage,
							result.Action, result.Reason, time.Now()); ok {
							log.Printf("#%d: WARNING validation skipped: %s", item.Number, detail)
						}
						err = nil
						exitCode = 0
						for i, st := range stages {
							if st == targetStage {
								stageIdx = i
								break
							}
						}
						continue // Re-run from the target stage
					}
					if result.FollowUp == recovery.FollowUpStageCanResume {
						// A deterministic action declined to recover the stage in
						// place but set up a backward rewind by emitting a feedback
						// signal (conflict-recovery-loop → CONFLICT_RESOLUTION_NEEDED
						// targeting feature-dev, #4072). Honor the feedback file via
						// the conflict-specific evaluator: that edge is bounded by a
						// PER-EDGE count (MaxConflictRedispatch) instead of the
						// open-ended-ping-pong oscillation block, so the loop
						// re-dispatches feature-dev up to the configured bound and
						// then declines → terminal failure naming the files. Using the
						// conflict-only evaluator (not the generic one) keeps this the
						// SOLE consumer of the conflict signal — the generic post-stage
						// rewind sites skip it, avoiding a feature-dev self-loop (#4072).
						feedbackFile := pipelineStatePath(workspaceRoot, fmt.Sprintf("feedback-%d.json", item.Number))
						decision, btErr := s.retryEngine.EvaluateConflictBacktrack(feedbackFile)
						if btErr != nil {
							log.Printf("#%d: recovery %s requested resume but backtrack eval failed: %v",
								item.Number, result.Action, btErr)
						} else if decision.ShouldBacktrack {
							s.retryEngine.RecordBacktrack(string(stage), string(decision.TargetStage), decision.SignalType)
							recordRunBacktrack(runtime, workspaceRoot, item.Number, stage, decision.TargetStage, decision.SignalType, decision.Rationale) // durable (#3081, #2844)
							tracer.Emit(trace.KindBacktrack, string(stage), trace.BacktrackPayload{
								FromStage:   string(stage),
								TargetStage: string(decision.TargetStage),
								SignalType:  decision.SignalType,
								Rationale:   decision.Rationale,
								Trigger:     "conflict_recovery",
							})
							log.Printf("#%d: recovery %s — rewinding %s → %s (signal=%s)",
								item.Number, result.Action, stage, decision.TargetStage, decision.SignalType)
							err = nil
							exitCode = 0
							for i, st := range stages {
								if st == decision.TargetStage {
									stageIdx = i
									break
								}
							}
							continue // Re-run from the target stage
						} else {
							log.Printf("#%d: recovery %s requested resume but backtrack declined (limit=%v, oscillation=%v) — escalating: %v",
								item.Number, result.Action, decision.LimitReached, decision.OscillationBlocked, result.Evidence)
							// Conflict bound exhausted: surface a file-named terminal
							// reason so the skill-crash path (where the on-disk
							// escalation never fired) still names the conflicting files,
							// matching the normal-path Execute escalation (#4072 review).
							if decision.LimitReached {
								conflictExhaustionReason = formatConflictExhaustion(result.Evidence)
								conflictExhaustionStage = stage
							}
						}
					}
					log.Printf("#%d: stage %s recovery action %s declined (%s) — falling through",
						item.Number, stage, result.Action, result.Reason)
					// abandoned-commit-recoverable (#191) matched AND found the
					// branch ahead-of-base with a clean tree — but could
					// neither self-heal via the deterministic runner nor set
					// up a backtrack (e.g. no live workspace to resume into).
					// Stamp the richer kind so triage sees "work exists on the
					// branch" instead of a generic crash. Guarded on the
					// ahead_of_base evidence marker so a bare Matches() hit
					// with nothing actually ahead of base (declined with no
					// evidence) doesn't misreport as this kind.
					if result.Action == "abandoned-commit-recoverable" && slices.Contains(result.Evidence, "ahead_of_base=true") {
						terminalFailureKind = TerminalKindAbandonedCommit
					}
				}
			}

			// Model rejected by the API (#42): substitute the next-best tier
			// instead of escalating upward — a stronger model on a plan that
			// already refused this one would be rejected the same way. The
			// substitution is sticky for the rest of the run; the retry below
			// re-dispatches this stage and the model resolution picks it up.
			failText := stageFailureText(err, result)
			// A stage that declared the issue blocked on a now-closed issue or
			// PR may have judged a base from before it merged (#2897): refresh
			// once and re-run the stage on the newer base.
			if !blockerRechecked && runtime.WorktreeDir != "" && IsStageDeclaredBlockedOutcome(failText) {
				recheck := recheckBlockedOutcome(ctx, item.Repo, item.Number, runtime.WorktreeDir, failText)
				if recheck.Ran {
					blockerRechecked = true
				}
				if recheck.ConflictReason != "" {
					runtime.SetStageError(stage, recheck.ConflictReason)
					s.emitStateChanged(item.Repo, item.Number, runtime)
					log.Printf("#%d: stage %s blocked, and the base refresh stopped the run: %s", item.Number, stage, recheck.ConflictReason)
					terminalFailureKind = refreshStopKind(recheck.ConflictReason)
					return
				}
				if recheck.Rerun {
					continue
				}
				if recheck.Note != "" {
					failText += recheck.Note
					if err != nil {
						err = fmt.Errorf("%w%s", err, recheck.Note)
					}
				}
			}
			resolvedFailureKind := ResolveTerminalKind(gateRan, gateRes.TerminalKind, false, failText)
			modelRejected := resolvedFailureKind == TerminalKindModelUnavailable
			// Auth-shaped failure (#591): the adapter CLI itself is not logged
			// in, or the pipeline-start auth gate refused to launch. No
			// downgrade/substitution path exists for this kind (unlike
			// modelRejected below) — see the escalation gate further down for
			// why it is excluded from escalation too.
			authFailed := resolvedFailureKind == TerminalKindAdapterAuthFailed
			if authFailed {
				terminalFailureKind = TerminalKindAdapterAuthFailed
			}
			// Parked kinds (#1631): an overflowed context window, a permission
			// rule that rejects an allowed tool, a binary that cannot serve the
			// dispatch. Re-running the stage on a stronger model sends the same
			// prompt to the same window under the same rule and binary, so
			// escalation is skipped below and the kind is recorded as is.
			parked := TerminalKindParks(resolvedFailureKind)
			if parked {
				terminalFailureKind = resolvedFailureKind
			}
			if resolvedFailureKind == TerminalKindGatePluginMissing {
				s.raiseGatePluginMissing(item.Repo, item.Number, runtime.RunID, string(stage), failText)
			}
			if resolvedFailureKind == TerminalKindProviderBilling {
				pkGate.MarkBillingRejected(pkGrant, item.Repo, string(stage))
				// #4232: on_exhausted: fallback retries a billing-rejected
				// stage once on the default login. The mark above exhausted
				// the key, so this retry's BeforeStage resolves
				// AuthFallbackSubscription and the stage re-runs without it;
				// later stages skip the key the same way while the mark
				// stands. Under ask (#4245) the retry's gate raises the card
				// and defers the run. halt keeps today's semantics — the card,
				// the park, the halt at the next stage. A rejection that ran
				// on the default login (no grant) is never retried here:
				// there is no key to fall back from.
				if pkGrant.Granted() && pkGrant.Decision.OnExhausted != config.OnExhaustedHalt && !providerBillingRetried {
					providerBillingRetried = true
					terminalFailureKind = ""
					log.Printf("#%d: stage %s — the provider rejected the stored %s key %s for billing; on_exhausted: %s — asking the key gate once more",
						item.Number, stage, pkGrant.Provider, pkGrant.Fingerprint, pkGrant.Decision.OnExhausted)
					continue // Retry same stage (stageIdx not incremented)
				}
				s.raiseProviderBilling(item.Repo, item.Number, runtime.RunID, string(stage), failText)
			}
			// #3684: an oversized plan stopped before feature-dev. Label the
			// issue and post the one comment naming the counts and sizes.
			s.labelIfNeedsDecomposition(ctx, item.Repo, item.Number, resolvedFailureKind, failText)
			// A budget stop (#1652, ADR-004): the stage was stopped at a
			// budget the operator set — a stage budget or a cost cap — and a
			// stronger model re-dispatched under the same budget spends it
			// again. It is recorded as the stop it is and never retried.
			budgetStopped := resolvedFailureKind == TerminalKindBudgetExceeded
			if budgetStopped {
				terminalFailureKind = TerminalKindBudgetExceeded
			}
			// A spent merge-queue infrastructure bound (#3198): pr-merge
			// already re-enqueued the PR as many times as it may. Re-running
			// pr-merge on another model would spend another round of
			// re-enqueues on the same outage, so the outcome is terminal. A
			// base failure (#3979) is the same: the base branch is red, and
			// no model can change that from this PR.
			queueInfraSpent := resolvedFailureKind == TerminalKindMergeQueueInfraFailed ||
				resolvedFailureKind == TerminalKindMergeQueueBaseFailed
			if queueInfraSpent {
				terminalFailureKind = resolvedFailureKind
			}
			// USAGE-CAP RECOVERY (#42 descent, #1545 attribution + provider
			// walk). One decision covers both cap kinds and both dispatch
			// paths — see DecideCapRecovery for why the order is tier ladder →
			// provider walk → global cooldown, and why an account-wide reading
			// is only earned by surviving the first two.
			//
			// The wire model is a band, and a band cannot name its provider
			// (#340), so the ladder is keyed on the provider the dispatch
			// actually EXECUTED on (#611). Both halves of that evidence go in
			// and DecideCapRecovery resolves them in the same precedence
			// descentProviderForDispatch uses: servedModel, the adapter's own
			// first-hand report, then adapterName, execMgr's adapter on the
			// Go-direct path. Resolving it there rather than passing
			// descentProvider keeps ONE resolution for both dispatch paths, so
			// a descent cannot be recorded under one provider and looked up
			// under another.
			capInput := CapRecoveryInput{
				Kind:           resolvedFailureKind,
				DispatchModel:  model,
				ServedModel:    servedModel,
				Adapter:        adapterName,
				Tried:          runtime.CapAdaptersTried(),
				Engine:         s.retryEngine,
				AdapterUsable:  s.capAdapterUsableFn(),
				CandidateModel: s.capCandidateModelFn(workspaceRoot),
			}
			// The chain is read from disk only for a failure the ladder
			// actually governs. Every other stage failure — the overwhelming
			// majority — must not pay a config.Load for a decision that will
			// return not-applicable on its first line.
			if isCapRejection(resolvedFailureKind) {
				capInput.Chain = s.capFallbackChain(workspaceRoot)
			}
			capDecision := DecideCapRecovery(capInput)
			switch capDecision.Verdict {
			case CapRecoveryDescendTier:
				dg := capDecision.Downgrade
				s.retryEngine.RecordDowngrade(model, dg)
				runtime.AppendEscalation(state.EscalationRecord{
					Stage:     stage,
					FromModel: model,
					ToModel:   dg.NewTier,
					Reason:    state.EscalationReasonModelUnavailable,
					At:        time.Now(),
				})
				tracer.Emit(trace.KindComplexityEscalation, string(stage), trace.EscalationPayload{
					Direction: "down",
					FromModel: model,
					ToModel:   dg.NewTier,
					Reasoning: capDecision.Why,
					Trigger:   "model_unavailable",
				})
				log.Printf("#%d: stage %s — %s", item.Number, stage, capDecision.Why)
				s.raiseCapFallback(item, runtime, stage, capDecision)
				s.fireModelFallback(item.Repo, item.Number, stage, model, dg.NewTier, failText)
				continue // Retry same stage on the substituted tier
			case CapRecoveryHopProvider:
				// The ladder is spent, so the next dispatch must leave this
				// provider entirely. Pin the hop for the rest of the run, mark
				// it tried so the walk cannot cycle, and clear the sticky
				// downgrades so the new provider starts at the top of ITS
				// ladder rather than partway down one it never refused.
				runtime.PinCapAdapter(capDecision.NextAdapter)
				s.retryEngine.ClearDowngrades()
				runtime.RecordStageAdapter(stage, capDecision.NextAdapter)
				tracer.Emit(trace.KindComplexityEscalation, string(stage), trace.EscalationPayload{
					Direction: "lateral",
					FromModel: model,
					ToModel:   model,
					Reasoning: capDecision.Why,
					Trigger:   "adapter_fallback_chain",
				})
				log.Printf("#%d: stage %s — %s", item.Number, stage, capDecision.Why)
				s.raiseCapFallback(item, runtime, stage, capDecision)
				continue // Re-run the same stage on the next provider
			case CapRecoveryCoolDown:
				// Both recoveries are exhausted. EffectiveKind is the INCOMING
				// kind, unchanged, which is what routes a genuine account-wide
				// exhaustion to the global cooldown — and keeps a plain
				// model_unavailable (an unknown id, a plan restriction) out of
				// it, because that says nothing about the account's quota.
				log.Printf("#%d: stage %s — %s", item.Number, stage, capDecision.Why)
				terminalFailureKind = capDecision.EffectiveKind
				runtime.RecordQuotaOnPlan(rejectedOnPlan(keyAdapter, capDecision.Provider))
			}

			// Stage failed — evaluate model escalation before giving up.
			// Skipped on a model rejection: escalation moves UP the ladder,
			// which cannot help when the plan refused the current model.
			// Skipped on an auth-shaped failure for the same reason (#591):
			// escalation is for capability-shaped failures, and a stronger
			// model cannot fix a CLI that isn't logged in.
			//
			// #878 generalizes that last one past the adapter's own login.
			// authFailed above is keyed on TerminalKindAdapterAuthFailed — the
			// pipeline-start auth gate and the adapter CLI's "not signed in".
			// A CREDENTIAL failure inside the stage's own work (the observed
			// case: `git push` refused with `invalid auth method`) carries none
			// of those markers, so it read as a plain stage failure and bought
			// a second full dispatch at a higher tier. The category classifier
			// answers the general question — is this a permission failure? —
			// over everything we know about the failure, the captured output
			// tail included, because the cause is usually several lines above
			// whatever symptom ended the stage.
			catBlocked, catReason := s.permissionBlockedEscalation(item, runtime.RunID, failText, runtime.StageOutputTail(stage))
			if catBlocked {
				log.Printf("#%d: stage %s failed — NOT escalating model: %s (no model can supply a missing credential)",
					item.Number, stage, catReason)
			}
			// A usage cap is excluded from upward escalation for the same
			// reason a model rejection is, and #1545 makes the exclusion cover
			// the rate-limit kind too: escalating a capped run to a STRONGER
			// tier walks toward the caps that fill first, which is the opposite
			// of the descent the cap called for.
			capRejected := capDecision.Verdict != CapRecoveryNotApplicable
			if parked {
				log.Printf("#%d: stage %s failed — NOT escalating model: %s is parked, not retried (%s)",
					item.Number, stage, resolvedFailureKind, TerminalKindRemediation(resolvedFailureKind))
			}
			if budgetStopped {
				log.Printf("#%d: stage %s failed — NOT escalating model: it was stopped at its budget (budget_exceeded), which a retry would spend again",
					item.Number, stage)
			}
			if softQuotaStall {
				log.Printf("#%d: stage %s failed — NOT escalating model: it stalled after a quota warning, and a stronger tier spends more of that bucket",
					item.Number, stage)
			}
			if queueInfraSpent {
				log.Printf("#%d: stage %s failed — NOT escalating model: the merge group failed outside the PR (%s); another model cannot change that",
					item.Number, stage, resolvedFailureKind)
			}
			if !modelRejected && !capRejected && !authFailed && !catBlocked && !parked && !budgetStopped && !softQuotaStall && !queueInfraSpent {
				escalation := s.retryEngine.EvaluateEscalation(string(stage), model)
				if escalation.ShouldEscalate {
					log.Printf("#%d: stage %s failed — escalating model to %s",
						item.Number, stage, escalation.NewModel)
					s.retryEngine.RecordEscalation(string(stage), escalation.NewModel)
					// #463 — see the budget-stall site above.
					runtime.AppendEscalation(state.EscalationRecord{
						Stage:     stage,
						FromModel: model,
						ToModel:   escalation.NewModel,
						Reason:    state.EscalationReasonStageFailed,
						At:        time.Now(),
					})
					tracer.Emit(trace.KindComplexityEscalation, string(stage), trace.EscalationPayload{
						Direction: "up",
						FromModel: model,
						ToModel:   escalation.NewModel,
						Reasoning: "stage failed; retrying on a stronger model",
						Trigger:   "stage_failure",
					})
					// Retry same stage (don't increment stageIdx)
					continue
				}
			}

			terminalReason := terminalFailureReason(exitCode, err, failText)
			if conflictExhaustionReason != "" {
				terminalReason = conflictExhaustionReason
			}
			runtime.SetStageError(stage, terminalReason)
			s.emitStateChanged(item.Repo, item.Number, runtime)
			// Log and telemetry use terminalReason so the file-named conflict
			// exhaustion propagates consistently with the persisted state (it
			// already defaults to "exit N: err", so the non-conflict path is
			// unchanged) (#4072 review).
			log.Printf("#%d: stage %s failed (exit %d): %s", item.Number, stage, exitCode, terminalReason)
			if s.telemetrySvc != nil && s.telemetryEnabled {
				s.emitRunEvent(ctx, runtime, platform.PipelineEvent{
					RunID:       runtime.RunID,
					Visibility:  runtime.RunVisibility(),
					IssueNumber: item.Number,
					EventType:   "stage_error",
					Stage:       string(stage),
					Timestamp:   time.Now(),
					Metadata: map[string]interface{}{
						"error":     terminalReason,
						"exit_code": exitCode,
						"model":     model,
					},
					SchemaVersion: "1",
				})
			}
			return // Pipeline failed
		}

		// The stage did NOT fail — drop any tail a superseded attempt left
		// behind (#533). Reaching here means one of three things, and all three
		// converge on this line: the stage exited clean, the #3835 terminal
		// reconcile cleared the failure, or the #3873 non-terminal reconcile
		// did. Without this, a stage that failed once and then succeeded on a
		// retry / recovery / reconcile is written to the V3 record as
		// `complete` while StageOutputTails still holds the FAILED attempt's
		// crash tail — a successful stage carrying someone else's evidence.
		//
		// Captured first (#878): the tail is the ONLY place a failure the stage
		// logged but did not exit on survives, and the post-condition check
		// immediately below reports a symptom whose cause lives there. Clearing
		// it before that check ran is what left the observed run attributing a
		// credential-less `git push` to "issue context file missing".
		outputTailBeforeClear := runtime.StageOutputTail(stage)
		runtime.ClearStageOutputTail(stage)

		// #2870: A stage exit code 0 doesn't guarantee the skill produced its
		// output context file. Verify the expected output exists; treat a
		// missing file as a stage failure so the actual offender is named
		// (vs blaming the next stage's prerequisite check), telemetry sees
		// the failure, and model escalation gets a chance to recover.
		//
		// Skipped for a stage whose failure the #3873 reconcile just cleared
		// (#299). That reconcile's premise is that the work ALREADY landed on
		// the forge, so there is no output left for this stage to have written —
		// the exit code is 0 only because the failure was reconciled away, not
		// because a skill ran and produced anything. Validating it here finds
		// the missing context and re-manufactures the very failure the reconcile
		// removed, terminating the run validation_error: the false-failure
		// signal survives with a different label. Deliberately scoped to that
		// one stage; every other stage in the run still gets the #2870 check.
		if outputErr := validateStageOutput(stage, stageWorkspace(runtime, workspaceRoot), item.Number); outputErr != nil && !reconciledNonTerminal {
			// FIRST CAUSE FIRST (#878, same defect class as #875). This check is
			// a post-condition: it can only ever report that the output is
			// absent, never why. When the stage's own output already named a
			// cause — a push that could not authenticate, a command that could
			// not reach the forge — that cause is the run's terminal reason and
			// the missing context is its consequence, not a second, competing
			// explanation. The observed run recorded "issue context file
			// missing" for a `git push` that had failed with `invalid auth
			// method` immediately above, sending whoever read the record at the
			// wrong problem.
			//
			// The symptom is RETAINED as trailing context rather than dropped:
			// "which post-condition tripped" is still the fastest way to see
			// where in the stage the run died.
			stageFailReason := outputErr.Error()
			firstCause := firstCauseFromOutputTail(outputTailBeforeClear)
			if firstCause != "" {
				stageFailReason = firstCause + " — then " + outputErr.Error()
				log.Printf("#%d: stage %s post-condition failed, but its first cause is upstream: %s",
					item.Number, stage, firstCause)
			}
			runtime.SetStageError(stage, stageFailReason)
			s.emitStateChanged(item.Repo, item.Number, runtime)
			log.Printf("#%d: %s", item.Number, stageFailReason)
			if s.telemetrySvc != nil && s.telemetryEnabled {
				s.emitRunEvent(ctx, runtime, platform.PipelineEvent{
					RunID:       runtime.RunID,
					Visibility:  runtime.RunVisibility(),
					IssueNumber: item.Number,
					EventType:   "stage_error",
					Stage:       string(stage),
					Timestamp:   time.Now(),
					Metadata: map[string]interface{}{
						"error":     stageFailReason,
						"exit_code": 0,
						"model":     model,
						"reason":    "missing_output_context",
					},
					SchemaVersion: "1",
				})
			}
			// Issue #3001: missing output context is a validation_error —
			// UNLESS the tail already named the cause (#878).
			//
			// The reason string above composes cause-then-symptom; the KIND was
			// hardcoded, so every missing output booked validation_error and a
			// credential-less `git push` was recorded as a stage that wrote a
			// malformed context. terminal_kind is what the V2 record carries
			// and what recovery routing and the retro path key on, so that
			// pointed the learning corpus at the pipeline's output contract
			// instead of at the machine's credentials.
			//
			// The FIRST CAUSE is classified, not the composed string: the
			// composition retains the symptom phrase, which is itself a clause
			// of premature-turn-end, so classifying the whole reason would make
			// the answer depend on rule order rather than on the evidence. The
			// rule table (#306) stays the only authority for what a cause is
			// called — this site decides only WHICH TEXT to classify, and falls
			// back to the symptom's own kind when the table does not recognise
			// the cause (a filesystem EACCES, say, which is deliberately
			// unmatched).
			//
			// Computed into a local so the escalate-and-retry path below does
			// not leave a stale terminal kind behind for the next attempt.
			missingOutputKind := TerminalKindValidationError
			if firstCause != "" {
				if causeKind := ResolveTerminalKind(false, "", false, firstCause); causeKind != "" {
					missingOutputKind = causeKind
				}
			}
			// A stage that slept through its run and then wrote no output is
			// host_slept like any other failure of it (#3136), and it is booked
			// BEFORE escalation (#3157), as the stage-error path does: sleep
			// already explains the missing output, so a stronger model would
			// spend an escalated retry on a failure no model caused.
			if s.bookHostSleptStage(item.Number, stage, runtime, stageStartedAt, missingOutputKind, outputErr.Error()) {
				terminalFailureKind = TerminalKindHostSlept
				s.emitStateChanged(item.Repo, item.Number, runtime)
				return // Pipeline failed: host slept
			}
			// Stronger model may produce the missing context — try escalation
			// before giving up, mirroring the regular failure path. UNLESS the
			// stage's own output already named a permission failure (#878):
			// this site is a POST-CONDITION check, so it reports the symptom
			// ("no output context") for a cause that happened earlier and is
			// sitting in the tail. The observed run's cause was a
			// credential-less `git push`; escalating re-sent the whole prompt
			// at a higher tier to reach the identical failure.
			catBlocked, catReason := s.permissionBlockedEscalation(item, runtime.RunID, outputTailBeforeClear, outputErr.Error())
			if catBlocked {
				log.Printf("#%d: stage %s missing output — NOT escalating model: %s (no model can supply a missing credential)",
					item.Number, stage, catReason)
			}
			escalation := s.retryEngine.EvaluateEscalation(string(stage), model)
			if !catBlocked && escalation.ShouldEscalate {
				log.Printf("#%d: stage %s missing output — escalating model to %s",
					item.Number, stage, escalation.NewModel)
				s.retryEngine.RecordEscalation(string(stage), escalation.NewModel)
				// #463 — see the budget-stall site above. A distinct reason
				// from stage_failed: the model believed it had finished.
				runtime.AppendEscalation(state.EscalationRecord{
					Stage:     stage,
					FromModel: model,
					ToModel:   escalation.NewModel,
					Reason:    state.EscalationReasonMissingOutput,
					At:        time.Now(),
				})
				tracer.Emit(trace.KindComplexityEscalation, string(stage), trace.EscalationPayload{
					Direction: "up",
					FromModel: model,
					ToModel:   escalation.NewModel,
					Reasoning: "stage exited 0 but produced no output context; a stronger model may produce it",
					Trigger:   "missing_output",
				})
				continue // Retry same stage
			}
			terminalFailureKind = missingOutputKind
			return // Pipeline failed
		}

		if s.telemetrySvc != nil && s.telemetryEnabled {
			s.emitRunEvent(ctx, runtime, platform.PipelineEvent{
				RunID:       runtime.RunID,
				Visibility:  runtime.RunVisibility(),
				IssueNumber: item.Number,
				EventType:   "stage_completed",
				Stage:       string(stage),
				Timestamp:   time.Now(),
				DurationMs:  int(result.ElapsedMs),
				// The booked figures (#1899), as the live line reads them, on
				// the top-level fields the platform's stage_completed wire
				// reads (#233). Before, they were unset there and the cost in
				// Metadata was the result's CostUsd, 0 whenever the stage was
				// priced from tokens: every such stage reached analytics as $0.
				InputTokens:     stageCost.Input,
				OutputTokens:    stageCost.Output,
				CacheReadTokens: stageCost.CacheRead,
				CostUsd:         stageCost.CostUSD,
				Metadata: map[string]interface{}{
					"input_tokens":      stageCost.Input,
					"output_tokens":     stageCost.Output,
					"cache_read_tokens": stageCost.CacheRead,
					"cost_usd":          stageCost.CostUSD,
					// Served model (#91): differs from the requested model when
					// the CLI's refusal fallback swapped mid-stage.
					"model": servedModel,
				},
				SchemaVersion: "1",
			})
		}

		// #1515: feature-planning has just written its assessment. If the
		// issue carries no size:* label, put the planner's size on it — one
		// additive REST call, no model spend — so the router and the pre-flight
		// cost estimate have a size for the NEXT run of this issue, and the
		// backlog stops being the reason calibration has nothing to join on.
		// Never overwrites a label that already exists, agreeing or not.
		if stage == state.StageFeaturePlanning && s.client != nil {
			BackfillPlannerSizeLabel(ctx, gh.NewIssueService(s.client), item.Repo, item.Number,
				item.Labels, workspaceRoot, stageWorkspace(runtime, workspaceRoot))
		}

		// #1909: a size-less issue was routed at pickup from an assumed M.
		// Now that the planner has assessed a size, re-derive the Decision so
		// feature-dev's tier and the recorded route come from that size.
		if stage == state.StageFeaturePlanning {
			if next, ok := plannerRoutingDecision(workspaceRoot, stageWorkspace(runtime, workspaceRoot), item, routingDecision); ok {
				log.Printf("#%d: re-routed from the planner's size %s (was an assumed M): route %s → %s, complexity %d → %d (#1909)",
					item.Number, next.EffectiveSize, routingDecision.SuggestedRoute, next.SuggestedRoute,
					routingDecision.ComplexityScore, next.ComplexityScore)
				routingDecision = next
				issueRoutingPath = next.SuggestedRoute
				// The run record reads complexity and route from here, and
				// recordOutcome re-reads them from the issue context, so both
				// carry the planner's size rather than the assumed M.
				complexityScore = next.ComplexityScore
				if err := recordPlannerRoutingDecision(workspaceRoot, stageWorkspace(runtime, workspaceRoot), item, next); err != nil {
					log.Printf("#%d: could not write the re-derived routing into the issue context (non-fatal): %v", item.Number, err)
				}
				tracer.Emit(trace.KindChangeClass, "", trace.ChangeClassPayload{
					SuggestedRoute:    next.SuggestedRoute,
					MatchedChangeRule: next.MatchedChangeRule,
					SkipStages:        next.SkipStages,
					Rationale:         next.Rationale,
					RiskHigh:          next.RiskHigh,
					RiskReasons:       next.RiskReasons,
					ChangeType:        next.ChangeType,
					ComplexityScore:   next.ComplexityScore,
				})
			}
		}

		// Issue #3542: after a successful feature-dev stage, check whether the
		// Stop hook signaled incomplete tasks (stop-hook-status-{N}.json). In
		// the #3365 incident the stop hook returned OK=false while the agent
		// was finishing up — the agent kept working and the budget ceiling
		// killed it mid-cleanup with uncommitted work. The stage still reports
		// exit 0, so detect the sentinel here and recover any uncommitted work
		// into a commit before continuing to feature-validate.
		if stage == state.StageFeatureDev {
			sentinelPath := pipelineStatePath(workspaceRoot, fmt.Sprintf("stop-hook-status-%d.json", item.Number))
			if _, statErr := os.Stat(sentinelPath); statErr == nil {
				// Consume the sentinel before recovering — it is a one-shot
				// signal, and removing it first keeps it out of the recovery
				// commit's `git add -A`.
				_ = os.Remove(sentinelPath)
				worktreePath := loadWorktreePath(workspaceRoot, item.Number)
				if worktreePath != "" && hasUncommittedWork(worktreePath) {
					log.Printf("#%d: stop hook signaled incomplete tasks — recovering uncommitted feature-dev work",
						item.Number)
					if rec, recErr := RecoverUncommittedWork(worktreePath, item.Number, string(stage)); recErr != nil {
						log.Printf("#%d: stop-hook fallback commit failed: %v — worktree preserved at %s",
							item.Number, recErr, worktreePath)
					} else if rec.WithheldReason != "" {
						log.Printf("#%d: stop-hook fallback commit was partial — %s (worktree %s)",
							item.Number, rec.WithheldReason, worktreePath)
					} else {
						log.Printf("#%d: stop-hook fallback commit successful", item.Number)
					}
				}
			}
		}

		// Stage succeeded — check for feedback signals (backtrack evaluation)
		feedbackFile := pipelineStatePath(workspaceRoot, fmt.Sprintf("feedback-%d.json", item.Number))
		if _, statErr := os.Stat(feedbackFile); statErr == nil {
			backtrack, btErr := s.retryEngine.EvaluateBacktrack(feedbackFile)
			if btErr != nil {
				log.Printf("#%d: failed to evaluate backtrack: %v", item.Number, btErr)
			} else if backtrack.ShouldBacktrack {
				log.Printf("#%d: backtracking from %s to %s — %s",
					item.Number, stage, backtrack.TargetStage, backtrack.Rationale)
				s.retryEngine.RecordBacktrack(string(stage), string(backtrack.TargetStage), backtrack.SignalType)
				recordRunBacktrack(runtime, workspaceRoot, item.Number, stage, backtrack.TargetStage, backtrack.SignalType, backtrack.Rationale) // durable (#3081, #2844)
				tracer.Emit(trace.KindBacktrack, string(stage), trace.BacktrackPayload{
					FromStage:   string(stage),
					TargetStage: string(backtrack.TargetStage),
					SignalType:  backtrack.SignalType,
					Rationale:   backtrack.Rationale,
					Trigger:     "feedback",
				})

				// Find target stage index and rewind
				for i, st := range stages {
					if st == backtrack.TargetStage {
						stageIdx = i
						break
					}
				}
				continue // Re-run from target stage
			} else if backtrack.OscillationBlocked {
				log.Printf("#%d: backtrack blocked — oscillation detected (%s→%s)",
					item.Number, stage, backtrack.TargetStage)
			} else if backtrack.LimitReached {
				log.Printf("#%d: backtrack blocked — max backtracks exceeded",
					item.Number)
			}
		}

		// source is the execution path the stage took: "deterministic" for
		// the Go deterministic-first runners (issue-pickup #1904, pr-create,
		// pr-merge), "llm" otherwise.
		source := runtime.StageExecutionPath(stage)
		if source == "" {
			source = "llm"
		}
		log.Printf("#%d: stage %s complete — model=%s source=%s, tokens: %s, cost: %s",
			item.Number, stage, completionLogModel(model, source), source, stageCost.TokenSummary(), stageCost.CostSummary())

		// Post-stage verification for pr-merge: the skill's exit code is not
		// sufficient evidence that the PR actually merged. Query GitHub and
		// confirm state=MERGED before moving to pipeline-finish (#2843). The
		// helper also owns the post-merge sub-issue close + epic auto-close.
		if stage == state.StagePRMerge {
			if s.verifyPRMergeForStage(ctx, item, runtime, "") {
				return // Pipeline failed — board revert + outcome=failed via deferred path
			}
		}

		// #299: a stage whose failure the #3873 reconcile cleared ends the run
		// here, and falling through to the completion block below is what makes
		// the written record a success. The reconcile's premise is that the
		// work ALREADY landed on the forge (PR merged or in review, or the issue
		// closed), so there is nothing left for the remaining stages to produce.
		// Continuing instead re-manufactures the failure that was just cleared:
		// the pre-flight death wrote no output context, so the NEXT stage's
		// prerequisite check fails on exactly that missing file and the run is
		// recorded failed anyway — a different terminal kind carrying the same
		// false-failure signal. Clearing err/exitCode without stopping only
		// moves where the phantom failure surfaces.
		if reconciledNonTerminal {
			log.Printf("#%d: stage %s was reconciled against the forge (#3873) — the issue's work has already "+
				"landed, so the run finishes here instead of re-running the remaining stages (#299)",
				item.Number, stage)
			break
		}

		stageIdx++
	}

	// Log pipeline cost summary
	snap := runtime.Snapshot()
	log.Printf("#%d: ═══ Pipeline Complete ═══", item.Number)
	for _, row := range stageAttemptRows(snap.AllStageAttempts()) {
		c := stageCostOf(row.Result)
		log.Printf("#%d:   %-20s %s  %s",
			item.Number, row.Label, c.TokenSummary(), c.CostSummary())
	}
	log.Printf("#%d:   %-20s TOTAL  $%.4f", item.Number, "─────────────────", snap.TotalCostUSD)
	// Best effort: the run's record logs a ledger that cannot be read.
	reviews, _ := state.ReviewUsageForRun(workspaceRoot, snap.RunID)
	if line := reviewCostSummary(reviews); line != "" {
		log.Printf("#%d:   %-20s %s", item.Number, "reviews", line)
	}

	// Pipeline complete — update board. The terminal status is per-arm (#398):
	// only a run the #3873 reconcile ended against a CLOSED issue is Done, since
	// Done means "the issue is closed" everywhere else in the system. Every other
	// ending — including the MERGED-PR arm, which by construction runs only after
	// the issue answered NOT-closed — stays In Review, the pipeline's
	// long-standing terminal status for a run that leaves work on the forge.
	//
	// Logged unconditionally, before the nil check: the board write is optional
	// (headless / test runs have no board service) but the status the run
	// RESOLVED is the decision, and it must be visible either way. The write's
	// failure is not the decision, so it gets its own line rather than editing
	// this one.
	// Ask the forge whether the issue is closed RIGHT NOW (#1562).
	//
	// A run that reached pr-merge merged its own PR, and the PR body's
	// `Closes #N` closes the issue AT MERGE — typically twenty minutes before
	// this line runs. Every earlier reading of the issue's state was taken
	// before that merge, so resolving the terminal status from one recorded
	// In Review for an issue GitHub had already closed, on every self-completed
	// run.
	//
	// Only asked when this run actually merged something: without a merge there
	// is no new closure this run could have caused, the arms already covered
	// the reconcile cases, and a forge round-trip on every completion is not
	// worth paying for an answer that cannot have changed. issueClosedOnForge
	// fails closed, so an unreachable forge keeps the conservative In Review.
	issueClosedNow := false
	if reconciledArm == reconcileNone && runtime.Snapshot().MergedAt != "" {
		issueClosedNow = issueClosedOnForge(ctx, item.Repo, item.Number)
	}

	completionStatus := completionBoardStatus(reconciledArm, issueClosedNow, runtime.Snapshot().PartialDelivery)
	completionStatus = withheldCompletionStatus(completionStatus, runtime.Snapshot().ReadyWithheld)
	log.Printf("#%d: pipeline complete — resolved terminal board status %s (arm %s: %s%s)",
		item.Number, completionStatus, reconciledArm, reconciledArm.completionReason(),
		map[bool]string{true: "; the issue is CLOSED on the forge, so the run is done, not in review"}[issueClosedNow])
	if s.stateSvc != nil {
		// Never discard this error. The board is what an operator and every
		// dashboard read; a run that resolved Done/In Review and then failed to
		// write it looks identical to one that was never asked to.
		if completeErr := s.stateSvc.CompletePipeline(ctx, item.ID, completionStatus); completeErr != nil {
			log.Printf("#%d: board status %s NOT written: %v", item.Number, completionStatus, completeErr)
		}
	}

	// Mark pipeline as successful before defer fires.
	// Note: parent-epic auto-close already fired immediately after pr-merge
	// verification above, so we do not call checkEpicCompletion again here —
	// double-firing would be a harmless no-op but pollutes logs.
	pipelineSuccess = true
	// The named returns are settled by the publish defer above, which runs
	// after every other terminal defer.
	return
}

// RunPipelineForItem executes the full pipeline for a known BoardItem.
// Unlike RunQueue, this bypasses the project board lookup — the caller
// supplies the item directly. Used by pipeline.runItem IPC method (testing
// and direct-dispatch use cases).
//
// It refuses an issue the eligibility gate (#2130) does not pass. The IPC
// handler asks first, so a refusal reaches the caller as an error; this check
// keeps any other caller from bypassing the gate.
func (s *Scheduler) RunPipelineForItem(ctx context.Context, item types.BoardItem) {
	owner, repo := splitOwnerRepo(item.Repo)
	if d := s.Eligibility(ctx, owner, repo, item.Number); !d.Eligible {
		log.Printf("#%d: refusing dispatch — %s", item.Number, d.Reason)
		return
	}
	s.dispatchItem(ctx, item)
}

// dispatchItem routes a board item to either wave orchestration (for epics
// with parallel-eligible sub-issues) or the standard sequential pipeline.
func (s *Scheduler) dispatchItem(ctx context.Context, item types.BoardItem) {
	if item.IsEpic && len(item.SubIssues) > 0 {
		log.Printf("#%d: detected epic with %d sub-issues — attempting wave orchestration",
			item.Number, len(item.SubIssues))
		if s.RunEpicWaves(ctx, item) {
			return // Wave orchestration handled the epic
		}
		// No wave plan: a sequential strategy, or a plan that could not be built
		log.Printf("#%d: no wave plan (sequential strategy, or the plan failed; see above) — falling back to sequential queue", item.Number)
		ownerPart, repoPart := splitOwnerRepo(item.Repo)
		if err := s.EnqueueEpic(ctx, ownerPart, repoPart, item.Number, item.Title, item.Labels, nil, ""); err != nil {
			log.Printf("#%d: failed to enqueue epic sub-issues: %v", item.Number, err)
		}
		return
	}
	s.runPipeline(ctx, item)
}

// isBlocked checks if any blockedBy issue is still OPEN, using the BlockedBy
// data already populated on the BoardItem by the project-board GraphQL query
// (see internal/github/board.go nodeToItem). This avoids a per-Ready-item
// GetIssue round-trip on every scheduler tick — the dominant source of GitHub
// API consumption in autonomous mode for single-repo workspaces.
//
// It auto-removes circular blockedBy relationships where an issue is blocked
// by its own parent epic (which can never resolve).
func (s *Scheduler) isBlocked(ctx context.Context, item types.BoardItem) (bool, error) {
	for _, blocker := range item.BlockedBy {
		if !strings.EqualFold(blocker.State, "OPEN") {
			continue
		}

		// Detect circular dependency: issue blocked by its own parent epic.
		// This can never resolve (epic waits for sub-issue, sub-issue waits for epic).
		// Auto-remove the relationship and skip this blocker. The parent is
		// matched by repository as well as number (#2369): when the epic lives
		// in another repository, a blocker that merely shares its number is a
		// real dependency, and removing it deleted a legitimate relationship
		// and dispatched over an open blocker.
		if blockerIsOwnParent(item, blocker) {
			// This branch never actually removed anything before #956. It was
			// guarded on item.NodeID, and BoardItem.NodeID is not populated on
			// the GitHub path -- nodeToItem sets only item.ID, and the board
			// query does not select the issue's own node id. So the log line
			// below printed on every scan and the mutation never ran (#955).
			//
			// The ref-based signature is what fixes it: the numbers and
			// repositories are all present on a board item, so no node ID is
			// needed. The log now follows the call and reports what happened,
			// because a line that announces a repair before attempting it is
			// how the original defect stayed invisible.
			if s.issueSvc != nil {
				itemOwner, itemRepo := s.linkRepoFor(item.Repo)
				blockerOwner, blockerRepo := s.linkRepoFor(blocker.Repo)
				if blockerOwner == "" || blockerRepo == "" {
					blockerOwner, blockerRepo = itemOwner, itemRepo
				}
				if removeErr := s.issueSvc.RemoveBlockedBy(ctx,
					forge.IssueRef{Owner: itemOwner, Repo: itemRepo, Number: item.Number},
					forge.IssueRef{Owner: blockerOwner, Repo: blockerRepo, Number: blocker.Number},
				); removeErr != nil {
					log.Printf("WARN: failed to remove circular blockedBy for #%d (blocked by parent epic #%d): %v",
						item.Number, blocker.Number, removeErr)
				} else {
					log.Printf("AUTO-FIX: removed circular blockedBy — #%d was blocked by its parent epic #%d",
						item.Number, blocker.Number)
				}
			}
			continue
		}

		return true, nil
	}
	return false, nil
}

// epicRepoOf returns the repository of item's parent epic: ParentRepo, or the
// item's own repository when the board read recorded none.
func epicRepoOf(item types.BoardItem) string {
	if item.ParentRepo != "" {
		return item.ParentRepo
	}
	return item.Repo
}

// epicContextSection is the accumulated context of item's parent epic for its
// prompt (#4096). It is read from the pipeline state of the epic's own
// repository, as the wave orchestrator writes it: epic-context-{N}.json names
// #N of the repository whose checkout holds it, and the same-numbered file in
// another checkout is another epic's (#2377). "" when item has no parent,
// nothing has accumulated, or the epic's repository has no checkout here.
func (s *Scheduler) epicContextSection(item types.BoardItem) string {
	if item.ParentNumber <= 0 {
		return ""
	}
	root := s.runRoot(epicRepoOf(item))
	if root == "" {
		return ""
	}
	return renderEpicContextForPrompt(root, item.ParentNumber)
}

// blockerIsOwnParent reports whether blocker is item's own parent epic: the
// parent's number in the parent's repository. An empty ParentRepo, or an empty
// blocker Repo, means the item's own repository.
func blockerIsOwnParent(item types.BoardItem, blocker types.BlockingRef) bool {
	if item.ParentNumber <= 0 || blocker.Number != item.ParentNumber {
		return false
	}
	parentRepo := epicRepoOf(item)
	blockerRepo := blocker.Repo
	if blockerRepo == "" {
		blockerRepo = item.Repo
	}
	return strings.EqualFold(parentRepo, blockerRepo)
}

// refreshBlockerStates fetches fresh blocker state from GitHub for all queued
// items that have blockedBy entries. This prevents items from staying stuck
// when their blockers have been closed since the queue was last persisted.
func (s *Scheduler) refreshBlockerStates(ctx context.Context) {
	if s.issueSvc == nil {
		return
	}
	s.mu.Lock()
	// Collect items that need refresh (have OPEN blockers).
	type refreshTarget struct {
		queueIdx   int
		blockerIdx int
		repo       string
		number     int
	}
	var targets []refreshTarget
	for i, item := range s.queue {
		for j, b := range item.BlockedBy {
			if strings.EqualFold(b.State, "OPEN") {
				// A blocker is read in its own repository; one that names
				// none is in the item's (#2377).
				repo := b.Repo
				if repo == "" {
					repo = item.Repo
				}
				targets = append(targets, refreshTarget{
					queueIdx:   i,
					blockerIdx: j,
					repo:       repo,
					number:     b.Number,
				})
			}
		}
	}
	s.mu.Unlock()

	if len(targets) == 0 {
		return
	}

	// Group targets by repo so each repo can be served by a single batched
	// GraphQL query instead of one round-trip per blocker. A queue of 10
	// items × 2 OPEN blockers in one repo collapses from 20 serial GetIssue
	// calls to 1 aliased GraphQL request. Only each blocker's State is read,
	// so the batch skips relationships: a blocker's own long blocking list
	// costs no follow-up read and cannot fail the refresh.
	type result struct {
		target refreshTarget
		state  string
	}
	byRepo := make(map[string][]int)
	for _, t := range targets {
		byRepo[t.repo] = append(byRepo[t.repo], t.number)
	}

	stateByRepoNumber := make(map[string]map[int]string, len(byRepo))
	for repo, nums := range byRepo {
		owner, name := splitOwnerRepo(repo)
		issues, err := s.issueSvc.GetIssuesByNumbersWithoutRelations(ctx, owner, name, nums)
		if err != nil {
			// Per-repo failure is non-fatal: other repos still get refreshed.
			log.Printf("WARN: refreshBlockerStates: batch fetch failed for %s: %v", repo, err)
			continue
		}
		m := make(map[int]string, len(issues))
		for n, iss := range issues {
			m[n] = iss.State
		}
		stateByRepoNumber[repo] = m
	}

	var results []result
	for _, t := range targets {
		repoStates, ok := stateByRepoNumber[t.repo]
		if !ok {
			continue
		}
		state, ok := repoStates[t.number]
		if !ok {
			// Issue not in batch response (deleted/inaccessible). Leave as-is.
			continue
		}
		results = append(results, result{target: t, state: state})
	}

	// Apply updates under lock.
	s.mu.Lock()
	changed := false
	for _, r := range results {
		idx := r.target.queueIdx
		bIdx := r.target.blockerIdx
		if idx < len(s.queue) && bIdx < len(s.queue[idx].BlockedBy) &&
			s.queue[idx].BlockedBy[bIdx].Number == r.target.number {
			if !strings.EqualFold(s.queue[idx].BlockedBy[bIdx].State, r.state) {
				log.Printf("refreshBlockerStates: #%d blocker #%d state %s → %s",
					s.queue[idx].IssueNumber, r.target.number,
					s.queue[idx].BlockedBy[bIdx].State, r.state)
				s.queue[idx].BlockedBy[bIdx].State = r.state
				changed = true
			}
		}
		// A blocker read as no longer open needs no no-op hold (#3487).
		if !strings.EqualFold(r.state, "OPEN") {
			delete(s.noOpBlockers, repoIssueKey(r.target.repo, r.target.number))
		}
	}
	if changed {
		s.persistQueue()
	}
	s.mu.Unlock()
}

// getMergeLock returns the per-repo merge mutex.
func (s *Scheduler) getMergeLock(repo string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	lock, ok := s.mergeLocks[repo]
	if !ok {
		lock = &sync.Mutex{}
		s.mergeLocks[repo] = lock
	}
	return lock
}

func priorityRank(p types.Priority) int {
	switch p {
	case types.PriorityP0:
		return 0
	case types.PriorityP1:
		return 1
	case types.PriorityP2:
		return 2
	case types.PriorityP3:
		return 3
	default:
		return 4 // No priority = lowest
	}
}

// linkRepoFor resolves a BoardItem's "owner/repo" string into its parts,
// falling back to the scheduler's own owner when the item does not carry one.
// A board shared across repositories yields items whose Repo is set; a
// single-repo board may leave it empty, and an empty owner or repo would build
// a REST path like "/repos/owner//issues/12" -- a 404 that reads as "the issue
// is absent" rather than as the malformed path it is.
func (s *Scheduler) linkRepoFor(itemRepo string) (string, string) {
	owner, repo := splitOwnerRepo(itemRepo)
	if owner == "" || repo == "" {
		return s.owner, repo
	}
	return owner, repo
}

func splitOwnerRepo(fullRepo string) (string, string) {
	parts := strings.SplitN(fullRepo, "/", 2)
	if len(parts) == 2 {
		return parts[0], parts[1]
	}
	return "", fullRepo
}

// isOwnerRepo reports whether repo is spelled "owner/name". A dependency key
// whose repository is not is the name an issue body gave a repository the
// workspace cannot identify (depgraph.CrossRepoRef.Unresolved, #2349).
func isOwnerRepo(repo string) bool {
	owner, name, ok := strings.Cut(repo, "/")
	return ok && owner != "" && name != ""
}

// IssueRef names one issue by repository ("owner/name") and number.
type IssueRef struct {
	Repo   string
	Number int
}

// repoIssueKey keys an issue by repository and number ("owner/repo#N"), with
// the repository lower-cased: GitHub compares repository names
// case-insensitively, and an issue number names an issue only within one
// repository.
func repoIssueKey(repo string, number int) string {
	return strings.ToLower(repo) + "#" + strconv.Itoa(number)
}

// splitNodeKey parses a graph node key ("owner/repo#number") into its repo
// ("owner/repo") and issue number. ok is false for malformed keys (no '#', or
// a non-numeric suffix).
func splitNodeKey(key string) (repo string, number int, ok bool) {
	idx := strings.LastIndex(key, "#")
	if idx <= 0 || idx == len(key)-1 {
		return "", 0, false
	}
	num, err := strconv.Atoi(key[idx+1:])
	if err != nil {
		return "", 0, false
	}
	return key[:idx], num, true
}

// ResolveIssueStatesByKey batch-resolves the current GitHub state of the given
// graph node keys ("owner/repo#number") via issueSvc.GetDependencyStates, as
// forge.DepState values: a key may name an issue, a pull request or a number
// that does not exist (#2854). Keys are grouped by repo so any number of keys
// sharing a repo cost exactly ONE GraphQL round trip — the same batching discipline as
// refreshBlockerStates above (a queue of N items spread across R repos
// collapses from N calls to R). Used by the autonomous scheduler's
// candidate-selection dep check to resolve "dangling" dependency edges that
// reference an issue with no node in the graph (#306), and by `nightgauge
// next` / `nightgauge program status` so the program frontier resolves those
// edges exactly as dispatch does (#2573).
//
// Keys the resolver couldn't confirm — a malformed key, a per-repo fetch
// error, or a number the batch response gave no verdict on — are left OUT of
// the returned map. forge.DepStateMissing is a verdict, not one of these: GitHub
// confirmed the number does not exist. Callers must treat
// absence as "still unresolved" and apply their own fail-open/fail-closed
// policy; this helper never guesses a state.
//
// A key whose repository is not "owner/repo" — the name an issue body gave a
// repository the workspace cannot identify (depgraph's Unresolved reference)
// — names no issue GitHub could return, so it is left out without a request.
func ResolveIssueStatesByKey(ctx context.Context, issueSvc issueGetter, keys []string) map[string]string {
	if issueSvc == nil || len(keys) == 0 {
		return nil
	}

	byRepo := make(map[string][]int)
	for _, key := range keys {
		repo, num, ok := splitNodeKey(key)
		if !ok {
			log.Printf("WARN: ResolveIssueStatesByKey: malformed node key %q, skipping", key)
			continue
		}
		if !isOwnerRepo(repo) {
			continue // an unresolvable repository name — see the doc comment
		}
		byRepo[repo] = append(byRepo[repo], num)
	}

	resolved := make(map[string]string, len(keys))
	for repo, nums := range byRepo {
		owner, name := splitOwnerRepo(repo)
		states, err := issueSvc.GetDependencyStates(ctx, owner, name, nums)
		if err != nil {
			log.Printf("WARN: ResolveIssueStatesByKey: batch fetch failed for %s: %v", repo, err)
			continue
		}
		for n, state := range states {
			resolved[fmt.Sprintf("%s#%d", repo, n)] = state
		}
	}
	return resolved
}

// ValidationState is a closed dependency's standing under the post-merge
// validation gate (#2574). It is workorder's type, so dispatch and `nightgauge
// next` / `program status` judge a closed blocker by one definition.
type ValidationState = workorder.ValidationState

// TrustedCommentReader lists an issue's comments by authors who may vouch for
// it (trust.Gate.TrustedComments).
type TrustedCommentReader interface {
	TrustedComments(ctx context.Context, owner, repo string, number int) ([]trust.Comment, error)
}

// ClosingMergeReader reads the latest merge of a pull request that closes an
// issue (#2629); gh.IssueService implements it.
type ClosingMergeReader interface {
	LatestClosingMerge(ctx context.Context, owner, repo string, number int) (*gh.ClosingMerge, error)
}

// MarkerValidates reports whether a closed issue's trusted comments validate
// its latest closing merge (#2629). Only the newest marker by comment time
// counts. It validates when no merged closing PR is known, when it names the
// latest merge's SHA, or when it was written no earlier than that merge (a
// legacy marker, or a merge the closing-PR list does not show). A reopened
// issue closed again by a newer merge stays unvalidated until a marker for
// that merge exists.
func MarkerValidates(cs []trust.Comment, latest *gh.ClosingMerge) bool {
	var newest *trust.Comment
	for i := range cs {
		if !forge.HasValidationMarker(cs[i].Body) {
			continue
		}
		if newest == nil || cs[i].CreatedAt.After(newest.CreatedAt) {
			newest = &cs[i]
		}
	}
	if newest == nil {
		return false
	}
	if latest == nil || forge.HasValidationMarkerFor(newest.Body, latest.SHA) {
		return true
	}
	return !latest.MergedAt.After(newest.CreatedAt)
}

// ResolveValidationByKey resolves the validation state of closed dependency
// keys ("owner/repo#N"). known maps a key to labels the caller already holds
// (an on-board node); keys in unknown have their labels read, batched per
// repository like ResolveIssueStatesByKey. A key whose labels name no program
// is {Program: false} with no further read; a program member's trusted
// comments and latest closing merge are read and judged by MarkerValidates.
//
// A key the resolver could not decide — a failed label, comment or closing-
// merge read, an issue absent from the batch, no comment or merge reader — is
// left OUT of the map, and
// callers fail closed on it. The marker is only ever read from trusted
// comments, so a marker pasted by anyone else never releases a dependent.
func ResolveValidationByKey(ctx context.Context, issueSvc issueGetter, comments TrustedCommentReader, merges ClosingMergeReader, known map[string][]string, unknown []string) map[string]ValidationState {
	labels := make(map[string][]string, len(known))
	for k, l := range known {
		labels[k] = l
	}
	if issueSvc != nil {
		byRepo := make(map[string][]int)
		for _, key := range unknown {
			repo, num, ok := splitNodeKey(key)
			if !ok || !isOwnerRepo(repo) {
				continue
			}
			byRepo[repo] = append(byRepo[repo], num)
		}
		for repo, nums := range byRepo {
			owner, name := splitOwnerRepo(repo)
			issues, err := issueSvc.GetIssuesByNumbersWithoutRelations(ctx, owner, name, nums)
			if err != nil {
				log.Printf("WARN: ResolveValidationByKey: label fetch failed for %s: %v", repo, err)
				continue
			}
			for n, iss := range issues {
				labels[fmt.Sprintf("%s#%d", repo, n)] = append([]string{}, iss.Labels...)
			}
		}
	}

	out := make(map[string]ValidationState, len(labels))
	for key, l := range labels {
		if !workorder.IsProgramMember(l) {
			out[key] = ValidationState{}
			continue
		}
		if comments == nil || merges == nil {
			continue
		}
		repo, num, ok := splitNodeKey(key)
		if !ok || !isOwnerRepo(repo) {
			continue
		}
		owner, name := splitOwnerRepo(repo)
		cs, err := comments.TrustedComments(ctx, owner, name, num)
		if err != nil {
			log.Printf("WARN: ResolveValidationByKey: comment read failed for %s: %v", key, err)
			continue
		}
		latest, err := merges.LatestClosingMerge(ctx, owner, name, num)
		if err != nil {
			log.Printf("WARN: ResolveValidationByKey: closing-merge read failed for %s: %v", key, err)
			continue
		}
		out[key] = ValidationState{Program: true, Validated: MarkerValidates(cs, latest)}
	}
	return out
}

// issueBodyCaptureMax bounds the issue body captured at pickup (#183) to a
// sensible excerpt so runtime-{issue}-{runId}.json / the JSONL history stay lean and the
// telemetry wire's issueBody .max(8192) is never exceeded. The platform enforces
// the same ceiling; capping here keeps the on-disk state small too.
const issueBodyCaptureMax = 8192

// captureIssueBody fetches the dispatched issue's body at pickup so the run
// record and telemetry can surface issue context on the dashboard run-detail
// page (#183). Best-effort and non-fatal: a missing client, an unparseable
// repo, or a GetIssue error leaves the body empty and the run proceeds. The
// result is bounded to issueBodyCaptureMax runes.
func (s *Scheduler) captureIssueBody(ctx context.Context, item types.BoardItem) string {
	owner, repo := splitOwnerRepo(item.Repo)
	if owner == "" || repo == "" {
		return ""
	}
	issueSvc := s.issueServiceFor(ctx, owner, repo)
	if issueSvc == nil {
		return ""
	}
	issue, err := issueSvc.GetIssueWithRelations(ctx, owner, repo, item.Number, gh.NoRelations)
	if err != nil || issue == nil {
		if err != nil {
			log.Printf("#%d: issue-context capture (body): issue read failed (non-fatal): %v", item.Number, err)
		}
		return ""
	}
	return clipRunes(issue.Body, issueBodyCaptureMax)
}

// clipRunes truncates s to at most n runes (rune-safe — never splits a
// multi-byte character), returning s unchanged when it already fits.
func clipRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// loadIssueContext reads the issue context JSON and extracts complexity score,
// routing path, and predicted model. Returns zero values if the file is missing
// or malformed.
//
// predictedModel is the router's recommendation VERBATIM and is EMPTY when the
// context names none. It used to default to "sonnet" HERE, which put a
// fabricated prediction into the learning corpus on every unrouted run — and
// the corpus's readers cannot tell a fabricated prediction from a measured one,
// so it was counted as a routing measurement of nothing (#304).
//
// The default was not deleted, it MOVED: resolveDispatchModel applies
// defaultDispatchModel to the value it dispatches on, so the minimum-model
// floor, the sticky model-unavailable downgrade, per-stage model attribution
// and cost accounting all behave exactly as they did when the default lived
// here. What changed is only that the recording path sees the raw value. Do not
// reintroduce a default in this function: one caller wants "what did the router
// say" and the other wants "what will we run", and they are not the same
// question.
// SEARCHES EVERY WORKTREE LAYOUT, NOT JUST THE ROOT (#994). This used to read
// `<workspaceRoot>/.nightgauge/pipeline/issue-{N}.json` and nothing else, while
// the issue-pickup stage writes that file into the run's WORKTREE — so on the
// autonomous path it found nothing, every time, and every one of the corpus's
// rows carried complexityScore 0 and predictedModel "". The comment in
// recordOutcome had described this outcome exactly, as a known consequence,
// without it being read as a bug.
//
// repo and worktreeDir may be "" — the candidate list degrades to the old
// single-root behaviour, which is still correct for a run with no worktree.
func loadIssueContext(workspaceRoot, worktreeDir, repo string, issueNumber int) (complexityScore int, routingPath string, predictedModel string) {
	var data []byte
	var err error
	for _, path := range execution.IssueContextCandidates(workspaceRoot, worktreeDir, repo, issueNumber) {
		data, err = os.ReadFile(path)
		if err == nil {
			break
		}
	}
	if err != nil || len(data) == 0 {
		return 0, "", ""
	}
	var ctx struct {
		Routing struct {
			ComplexityScore int `json:"complexity_score"`
			// THE KEY IS `suggested_route`, NOT `path` (#1484). This decoded
			// `routing.path` — a key no producer has ever written. The issue
			// context's schema (RoutingSchema in
			// packages/nightgauge-sdk/src/context/schemas/issue.ts) names the
			// field `suggested_route`; `path` is the RUN RECORD's spelling of
			// the same value, one layer downstream. So this always returned "",
			// which recordOutcome coerces to "standard", which is why every run
			// record reported the standard route — including trivial-route runs
			// whose own trace showed the fast-track firing.
			SuggestedRoute       string `json:"suggested_route"`
			PickupRecommendation struct {
				DevModel string `json:"dev_model"`
			} `json:"pickup_recommendation"`
		} `json:"routing"`
	}
	if err := json.Unmarshal(data, &ctx); err != nil {
		return 0, "", ""
	}
	return ctx.Routing.ComplexityScore, ctx.Routing.SuggestedRoute,
		ctx.Routing.PickupRecommendation.DevModel
}

// dependabotFastTrackReason is the rationale recorded on every stage the
// fast-track removes. Named rather than inlined so the trace payload and the
// test assert the same string.
const dependabotFastTrackReason = "dependency updates are mechanical — planning and dev stages add no value"

// applyDependabotFastTrack is THE Dependabot routing seam: the predicate, the
// skip bookkeeping, the trace emission and the resulting stage order, in one
// function, because runPipeline calls exactly this and nothing else.
//
// The one-function shape is deliberate and is the fix for a specific review
// finding. When the predicate lived at the call site and only the pure stage
// helpers were extracted, a test could assert everything the helpers computed
// while the call site was free to consult a different predicate, drop
// runtime.SkipStage, or drop the tracer emission — all three mutations left the
// whole orchestrator package green. Splitting a decision from the bookkeeping
// that makes it count leaves the bookkeeping unobserved, so they are not split.
//
// rt.SkipStage is not optional decoration. A run reports success on
// `completed + skipped == STAGE_ORDER`, so a stage that is removed from the
// order without being marked skipped makes a COMPLETED fast-tracked run report
// FAILURE. The trace emission is the routing rationale (#179): it is how an
// operator reading a run's trace learns why planning and dev never ran.
func applyDependabotFastTrack(
	item types.BoardItem,
	full []state.PipelineStage,
	rt *state.RuntimeState,
	tracer *trace.Writer,
) []state.PipelineStage {
	if !isDependabotRemediationPR(item) {
		return full
	}
	kept, skipped := dependabotFastTrackRoute(full)
	log.Printf("#%d: Dependabot remediation PR detected — skipping %d stages (%s)",
		item.Number, len(skipped), joinStages(skipped))
	for _, st := range skipped {
		rt.SkipStage(st)
		tracer.Emit(trace.KindStageSkip, string(st), trace.StageSkipPayload{
			Source: "dependabot",
			Reason: dependabotFastTrackReason,
		})
	}
	return kept
}

// isDependabotRemediationPR reports whether a board item is the artifact
// Dependabot ACTUALLY produces: an open PULL REQUEST carrying Dependabot's own
// labels.
//
// The `item.IsPR` half is the entire point of #345 and is not a redundant
// belt-and-braces check. Dependabot does not open issues — it opens pull
// requests — so keying the fast-track on labels alone routed on a board item
// that only ever exists when a human hand-creates and hand-labels one. Both
// halves are required and neither is sufficient: a label-only test fires for a
// hand-made issue and never for the real artifact, and an IsPR-only test would
// fast-track every pull request on the board past planning and dev.
//
// This predicate decides a ROUTE, not a TRUST answer. The worst outcome of a
// wrong answer here is a pull request that runs the full pipeline, or one that
// skips planning and dev when it should not have. Whether a PR-shaped board
// item may be DISPATCHED at all is a separate, security-bearing question
// answered upstream in PickNext — see the note there.
func isDependabotRemediationPR(item types.BoardItem) bool {
	return item.IsPR && gh.IsDependabotIssue(item.Labels)
}

// dependabotFastTrackSkipSet is the EXACT set of stages the Dependabot
// fast-track removes from a run, and it is deliberately just these two.
//
// feature-validate, pr-create and pr-merge are absent because a dependency bump
// still has to compile, still has to pass CI, and still has to go through the
// same merge gate as everything else. Adding a stage here weakens the merge
// gate; #345's whole premise is that landing a bump LATE beats landing a broken
// one.
func dependabotFastTrackSkipSet() []state.PipelineStage {
	return []state.PipelineStage{state.StageFeaturePlanning, state.StageFeatureDev}
}

// dependabotFastTrackRoute partitions full into the stages a fast-tracked run
// RUNS and the stages it SKIPS, preserving order in both halves.
//
// It walks `full` once and routes each member to exactly one side, rather than
// filtering for `kept` and returning the skip set literal for `skipped`. The
// difference matters: the run reports success on
// `completed + skipped == STAGE_ORDER`, so `skipped` must name stages that were
// actually in the order — a literal would over-report a skip-set member that
// the order does not contain, and a stage in neither half makes a successful
// fast-tracked run report failure. Partitioning by construction makes both
// errors unrepresentable.
func dependabotFastTrackRoute(full []state.PipelineStage) (kept, skipped []state.PipelineStage) {
	skip := make(map[state.PipelineStage]bool, 2)
	for _, st := range dependabotFastTrackSkipSet() {
		skip[st] = true
	}
	kept = make([]state.PipelineStage, 0, len(full))
	for _, st := range full {
		if skip[st] {
			skipped = append(skipped, st)
			continue
		}
		kept = append(kept, st)
	}
	return kept, skipped
}

// joinStages renders a stage list for a log line.
func joinStages(stages []state.PipelineStage) string {
	names := make([]string, len(stages))
	for i, st := range stages {
		names[i] = string(st)
	}
	return strings.Join(names, ", ")
}

// deriveRoutingDecision computes the authoritative routing Decision for a queued
// item deterministically (#4126). Unlike the AI-authored skip_stages persisted
// in issue-{N}.json, this is a pure function of the item's labels/board fields
// plus the repo's routing config — so the risk_high floor, force_full_pipeline
// override, and config-driven change_rules (#4125) all flow through reliably.
// A missing/unreadable config leaves routing.DefaultChangeRules() in force.
// traceAlternatives converts router alternatives to the trace payload shape
// (#179). Returns nil for an empty slice so omitempty keeps the event terse.
func traceAlternatives(alts []routing.Alternative) []trace.RoutingAlternative {
	if len(alts) == 0 {
		return nil
	}
	out := make([]trace.RoutingAlternative, len(alts))
	for i, a := range alts {
		out[i] = trace.RoutingAlternative{Model: a.Model, TradeOff: a.TradeOff}
	}
	return out
}

func deriveRoutingDecision(workspaceRoot string, item types.BoardItem) routing.Decision {
	return deriveRoutingDecisionWithPlannerSize(workspaceRoot, item, "")
}

// deriveRoutingDecisionWithPlannerSize is deriveRoutingDecision with the size
// feature-planning assessed as the last size source before the default M
// (#1909). A board size or `size:*` label still wins over it.
func deriveRoutingDecisionWithPlannerSize(workspaceRoot string, item types.BoardItem, plannerSize string) routing.Decision {
	in := routing.DeriveInput{
		Title:         item.Title,
		Labels:        item.Labels,
		BoardSize:     string(item.Size),
		BoardPriority: string(item.Priority),
		PlannerSize:   plannerSize,
	}
	if cfg, err := config.Load(workspaceRoot); err == nil && cfg != nil && cfg.Routing != nil {
		in.ForceFullPipeline = cfg.Routing.ForceFullPipeline
		in.ChangeRules = cfg.Routing.ChangeRules
	}
	return routing.Derive(in)
}

// plannerRoutingDecision re-derives a run's routing Decision from the size
// feature-planning assessed, when the Decision the run started from had no
// size and assumed M (#1909). ok=false leaves prior in force: the size came
// from a real source, or the plan named no usable size.
//
// Routing is decided at pickup and the planner's size only exists after
// feature-planning, so without this the default M routed the whole run. The
// re-derived Decision replaces the run's for everything still ahead of it —
// feature-dev's implementation tier (ImplementationBand) and the route the run
// record carries. It does NOT newly skip a stage: the only skippable stage
// still ahead is feature-validate, and a planner's smaller size removing
// validation mid-run would trade rigor for a size nobody set. The skip set
// stays the one the run started with.
func plannerRoutingDecision(workspaceRoot, worktreeDir string, item types.BoardItem, prior routing.Decision) (routing.Decision, bool) {
	if prior.SizeSource != routing.SizeSourceDefault {
		return prior, false
	}
	assessment := execution.LoadPlannerAssessment(workspaceRoot, worktreeDir, item.Repo, item.Number)
	size := PlannerSizeFromAssessment(assessment.SizeLabel, assessment.Score)
	if size == "" {
		return prior, false
	}
	next := deriveRoutingDecisionWithPlannerSize(workspaceRoot, item, size)
	next.SkipStages = prior.SkipStages
	return next, true
}

// gateRelaxContext returns ctx augmented with the gate-relaxation flag (#4128)
// when the repo has opted the named PR gate into trivial-change relaxation AND
// the authoritative post-dev diff classifies into the configured class set. The
// classification runs on the REAL changed files (changedFilesAgainstBase), so a
// mislabeled "docs" change that actually touched source is never relaxed — the
// classifier is the drift-revoke check. A telemetry event records the decision
// (relaxed or not) for the audit trail.
func (s *Scheduler) gateRelaxContext(ctx context.Context, stage state.PipelineStage, workspaceRoot string, item types.BoardItem, runtime *state.RuntimeState) context.Context {
	gateName := string(stage) // "pr-create" | "pr-merge"
	cfg, err := config.Load(workspaceRoot)
	if err != nil || cfg == nil {
		return ctx
	}
	relaxClasses := cfg.Pipeline.RelaxClassesFor(gateName)
	if len(relaxClasses) == 0 {
		return ctx // relaxation is strictly opt-in; default is the full gate
	}

	relaxed, class := gates.RelaxDecision(changedFilesAgainstBase(stageWorkspace(runtime, workspaceRoot)), relaxClasses)
	if s.telemetrySvc != nil && s.telemetryEnabled {
		s.emitRunEvent(ctx, runtime, platform.PipelineEvent{
			RunID:       runtime.RunID,
			Visibility:  runtime.RunVisibility(),
			IssueNumber: item.Number,
			EventType:   "gate.relaxation",
			Stage:       gateName,
			Timestamp:   time.Now(),
			Metadata: map[string]interface{}{
				"relaxed":      relaxed,
				"change_class": class,
			},
			SchemaVersion: "1",
		})
	}
	if relaxed {
		log.Printf("#%d: %s gate relaxed for trivial change (class=%s)", item.Number, gateName, class)
		return gates.WithRelaxed(ctx, true)
	}
	return ctx
}

// changedFilesAgainstBase lists files changed on the current branch relative to
// origin/main (falling back to main), name-only. Fail-safe: any error returns
// nil, so RelaxDecision classifies it as Empty and the gate is NOT relaxed —
// the conservative direction.
//
// Delegates to internal/ci so the unexercised-deliverable check (#152) and this
// gate resolve the same base. They used to be two hand-written copies of the
// same git invocation, which is how they would have drifted.
func changedFilesAgainstBase(workspaceRoot string) []string {
	return ci.ChangedFilesAgainstDefaultBase(workspaceRoot)
}

// effectivePrereqContextType returns the input-context prefix a stage should
// consume, walking back past any SKIPPED prerequisite stages (#4126/#4129). A
// skipped stage wrote no output context, so a fast-tracked run (docs-only skips
// feature-planning + feature-validate) must fall back to the nearest upstream
// stage that actually ran — ultimately issue-pickup's "issue" context. Returns
// ("", false) when the stage has no prerequisite (issue-pickup).
func effectivePrereqContextType(stage state.PipelineStage, runtime *state.RuntimeState) (string, bool) {
	prereq, ok := stagePrerequisites[stage]
	if !ok {
		return "", false
	}
	for runtime != nil && runtime.IsStageSkipped(prereq.Stage) {
		next, ok := stagePrerequisites[prereq.Stage]
		if !ok {
			break // reached the base; consume whatever prereq currently names
		}
		prereq = next
	}
	return prereq.ContextType, true
}

// stageWorkspace returns the directory the pipeline stages actually executed in
// for this run: the isolated worktree when one was created (the `nightgauge
// run` CLI and autonomous worktree mode), else the main workspace root (in-place
// VSCode/headless runs, where WorktreeDir is empty). Post-condition gates and the
// post-dev change classification MUST use this, not workspaceRoot — otherwise on
// a worktree-isolated run they inspect the main tree (which has none of the
// stage's output) and fail: the issue-pickup gate read the main root and failed
// "issue context file missing" although the subagent had written the context in
// the worktree.
func stageWorkspace(runtime *state.RuntimeState, workspaceRoot string) string {
	if runtime != nil && runtime.WorktreeDir != "" {
		return runtime.WorktreeDir
	}
	return workspaceRoot
}

// resolveRecordedChangeClass returns the change_class to record on the run
// record (#4129). It prefers the value captured DURING the run (when the
// worktree + diff still existed); only if that is empty — e.g. an in-place run,
// or a failure before any content stage — does it fall back to classifying the
// current tree, which may be empty if the worktree was already archived.
func resolveRecordedChangeClass(snap *state.RuntimeState, workspaceRoot string) string {
	if snap != nil && snap.AuthoritativeChangeClass != "" {
		return snap.AuthoritativeChangeClass
	}
	return authoritativeChangeClass(stageWorkspace(snap, workspaceRoot))
}

// authoritativeChangeClass classifies the run's REAL post-dev diff (#4129) so
// it can be recorded on the run record's routing.change_class for the
// `cost by-class` reporter. Uses the same authoritative classifier as the gate
// drift-revoke (#4128); fail-safe to "" when the diff can't be computed.
func authoritativeChangeClass(workspaceRoot string) string {
	files := changedFilesAgainstBase(workspaceRoot)
	if len(files) == 0 {
		return ""
	}
	return string(changeClassifier.ClassifyDefault(files))
}

// schedulerSkippableStages maps a routing Decision's skip_stages to the subset
// the scheduler is allowed to skip. Only feature-planning and feature-validate
// are honored — feature-dev/pr-create/pr-merge always run so every pipeline
// still produces and merges a PR, even if a change_rule lists them. The result
// is keyed by state.PipelineStage for direct membership checks in the loop.
func schedulerSkippableStages(skip []string) map[state.PipelineStage]bool {
	out := map[state.PipelineStage]bool{}
	for _, s := range skip {
		switch s {
		case string(state.StageFeaturePlanning):
			out[state.StageFeaturePlanning] = true
		case string(state.StageFeatureValidate):
			out[state.StageFeatureValidate] = true
		}
	}
	return out
}

// routeSkippedStageNames returns the stages routing skipped on this run, as
// recorded by runtime.SkipStage (#1968).
func routeSkippedStageNames(runtime *state.RuntimeState) []string {
	var out []string
	for _, st := range []state.PipelineStage{state.StageFeaturePlanning, state.StageFeatureValidate} {
		if runtime.IsStageSkipped(st) {
			out = append(out, string(st))
		}
	}
	return out
}

// loadLatestRetro reads the most recent retro file for an issue and returns
// a summary of findings for injection into escalated retry context.
func loadLatestRetro(workspaceRoot string, issueNumber int, failedStage string) string {
	retroDir, err := layout.RetrosDir(workspaceRoot)
	if err != nil {
		return ""
	}
	entries, err := os.ReadDir(retroDir)
	if err != nil {
		return ""
	}

	// Find the most recent retro for this issue (files are date-prefixed, sorted ascending)
	var latestRetroPath string
	prefix := fmt.Sprintf("_%d_retro.json", issueNumber)
	for _, e := range entries {
		if !e.IsDir() && len(e.Name()) > len(prefix) && e.Name()[len(e.Name())-len(prefix):] == prefix {
			latestRetroPath = filepath.Join(retroDir, e.Name())
		}
	}
	if latestRetroPath == "" {
		return ""
	}

	data, err := os.ReadFile(latestRetroPath)
	if err != nil {
		return ""
	}

	var retro struct {
		IssueNumber int    `json:"issue_number"`
		FailedStage string `json:"failed_stage"`
		Findings    []struct {
			Category       string   `json:"category"`
			Severity       string   `json:"severity"`
			Summary        string   `json:"summary"`
			Evidence       []string `json:"evidence"`
			Recommendation string   `json:"recommendation"`
		} `json:"findings"`
	}
	if err := json.Unmarshal(data, &retro); err != nil {
		return ""
	}

	if len(retro.Findings) == 0 {
		return ""
	}

	// Build a concise summary for injection
	summary := fmt.Sprintf("PRIOR FAILURE (stage: %s):\n", retro.FailedStage)
	for _, f := range retro.Findings {
		summary += fmt.Sprintf("- [%s/%s] %s\n", f.Category, f.Severity, f.Summary)
		if f.Recommendation != "" {
			summary += fmt.Sprintf("  Fix: %s\n", f.Recommendation)
		}
		for _, e := range f.Evidence {
			summary += fmt.Sprintf("  Evidence: %s\n", e)
		}
	}
	return summary
}

// branchForkPreflightApplies reports whether the branch-fork pre-flight (#163)
// gates a stage.
//
// It gates the stages whose work is only useful if the local tip can eventually
// be pushed — planning, dev, validate, pr-create — which is where the entire
// wasted spend lives. It deliberately does NOT gate:
//
//   - issue-pickup, which is the stage that creates the branch. There is
//     nothing to compare yet.
//   - pr-merge, which merges server-side and does not depend on the local tip.
//     A remote branch that legitimately moved ahead (GitHub's "Update branch",
//     a merge queue) would otherwise block a merge that was never at risk; the
//     branch-out-of-date recovery already owns that case.
//   - spike-materialize, which reads a merged artifact and pushes nothing.
func branchForkPreflightApplies(stage state.PipelineStage) bool {
	switch stage {
	case state.StageFeaturePlanning,
		state.StageFeatureDev,
		state.StageFeatureValidate,
		state.StagePRCreate:
		return true
	}
	return false
}

// resolveFeatureBranch resolves the run's feature branch from the most
// authoritative source that has it: the live runtime (populated at issue-pickup
// via SetBranch), then the issue context in the worktree the stages actually
// executed in, then the main workspace root.
//
// Pre-#163 the post-run branch cleanup consulted only the last of the three. On
// a worktree-isolated run issue-{N}.json is written INSIDE the worktree, so the
// lookup returned "" and the cleanup silently no-opped — which is how a killed
// stage's pushed commit survived to fork the branch on the next attempt. A
// cleanup that cannot name its branch does nothing and says nothing, so the
// gap was invisible until the fork it caused was diagnosed two attempts later.
//
// #299 finished the conversion: this is now the ONLY caller of
// loadFeatureBranch. Until #299, two sites read the bare workspace root — the
// #3873 non-terminal reconcile (which then skipped the branch-PR probe and
// paged on an issue whose PR had merged) and recordV2History (which persisted
// no branch on every worktree-isolated run). Call this, never loadFeatureBranch
// directly: the bare lookup is correct only for in-place runs, and nothing at a
// call site distinguishes the two.
func resolveFeatureBranch(runtime *state.RuntimeState, workspaceRoot string, issueNumber int) string {
	if runtime != nil {
		if b := runtime.FeatureBranch(); b != "" {
			return b
		}
	}
	if ws := stageWorkspace(runtime, workspaceRoot); ws != workspaceRoot {
		if b := loadFeatureBranch(ws, issueNumber); b != "" {
			return b
		}
	}
	return loadFeatureBranch(workspaceRoot, issueNumber)
}

// loadFeatureBranch reads the branch name from the issue context JSON.
func loadFeatureBranch(workspaceRoot string, issueNumber int) string {
	path := pipelineStatePath(workspaceRoot, fmt.Sprintf("issue-%d.json", issueNumber))
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var ctx struct {
		Branch string `json:"branch"`
	}
	if err := json.Unmarshal(data, &ctx); err != nil {
		return ""
	}
	return ctx.Branch
}

// shouldReRoute returns true if the checkout's performance-mode.yaml
// (layout.CheckoutPerformanceMode) is strictly newer than the issue context
// file. Non-fatal: missing files return false (no re-route).
// resolveIssueContextPath returns the first candidate issue-context path that
// EXISTS, or "" when none does.
//
// Separate from loadIssueContext because two callers need the PATH rather than
// the contents: shouldReRoute stats it, and reRouteContext rewrites it. Both
// used to hardcode `<workspaceRoot>/.nightgauge/pipeline/issue-{N}.json`, which
// made shouldReRoute return false on exactly the worktree-isolated runs whose
// prediction it was supposed to repair — and would have made reRouteContext
// write a SECOND context file at the root, diverging from the one the stages
// actually read (#994).
// scaffoldKnowledgeAtPickup creates the issue's knowledge directory under
// config.RunKnowledgeRoot and stamps knowledge_path into the run's context file.
//
// A worktree that commits its knowledge base gets the directory itself, and
// pr-create commits it to the issue's branch (#4276). Otherwise the directory
// goes to the main checkout: git ignores it, so in the worktree it would be
// deleted when the worktree is reclaimed (#1205).
//
// In the first case a draft written before pickup is an untracked file in the
// main checkout. It moves into the worktree before the scaffold runs (#4393).
//
// The path written into the context file is ABSOLUTE, because it is read from
// two different cwds — the stages run in the worktree, the sidebar and retro
// read from the root — and only an absolute path is correct from both. Both
// TypeScript readers already accept either form.
//
// Non-fatal throughout. The knowledge base is an enrichment; a pickup that
// otherwise succeeded must not fail because a directory could not be written.
// Every failure is logged, because a silent skip here is exactly the failure
// mode that let the original bug run for hundreds of pipelines.
func (s *Scheduler) scaffoldKnowledgeAtPickup(workspaceRoot, worktreeDir string, item types.BoardItem) {
	// Canonicalize BEFORE reading config. The scheduler's own root is a
	// worktree in the dogfood shape, and a worktree created before a config
	// change carries a stale copy — or none. The config that governs the
	// repository is the one in the main checkout.
	root := workspaceRoot
	if canonical := config.MainCheckoutRoot(workspaceRoot); canonical != "" {
		root = canonical
	}

	cfg, err := config.Load(root)
	if err != nil || cfg == nil {
		return
	}
	// False with knowledge off too. Either way a draft stays where it is.
	if !cfg.Knowledge.IsAutoScaffold() {
		return
	}

	knowledgeRoot := config.RunKnowledgeRoot(workspaceRoot, worktreeDir)
	if primary := config.MainCheckoutRoot(knowledgeRoot); primary != "" && primary != knowledgeRoot {
		if err := knowledge.CarryDraft(primary, knowledgeRoot, item.Number); err != nil {
			log.Printf("#%d: knowledge draft not carried over cleanly (non-fatal): %v", item.Number, err)
		}
	}
	result, err := knowledge.ScaffoldWithConfig(knowledgeRoot, item.Number, item.Title, nil,
		cfg.Knowledge.IsEnabled(), cfg.Knowledge.IsWorkspaceScoped())
	if err != nil {
		log.Printf("#%d: knowledge scaffold failed (non-fatal): %v", item.Number, err)
		return
	}
	if result.KnowledgePath == "" {
		return
	}
	// A skipped result is still a usable path — an idempotent rerun returns the
	// directory that already exists, and the context file still needs it.
	absPath := filepath.Join(knowledgeRoot, result.KnowledgePath)
	if err := stampKnowledgePath(workspaceRoot, worktreeDir, item, absPath); err != nil {
		log.Printf("#%d: knowledge scaffolded at %s but knowledge_path was not "+
			"stamped into the context file (non-fatal): %v", item.Number, absPath, err)
		return
	}
	if result.Skipped {
		log.Printf("#%d: knowledge base already present at %s", item.Number, absPath)
	} else {
		log.Printf("#%d: knowledge scaffolded at %s", item.Number, absPath)
	}

	// The workspace-level tree (product/, cross-repo/, architecture/) was the
	// skill's Step 8.3.5 and carried the same cwd exposure. Idempotent, and
	// opportunistic — a workspace with no marker file simply has none.
	if !cfg.Knowledge.IsWorkspaceScoped() {
		return
	}
	wsRoot, err := kbworkspace.DetectWorkspaceRoot(root)
	if err != nil {
		return
	}
	// Seeding a tree git tracks would leave that checkout dirty (#4401). Ask
	// about wsRoot, where InitTree writes: it can lie outside this repository.
	if config.KnowledgeTracked(wsRoot) {
		log.Printf("#%d: workspace knowledge tree at %s not seeded: git tracks the knowledge base "+
			"there; run `nightgauge knowledge workspace-init` by hand", item.Number, wsRoot)
		return
	}
	if _, err := kbworkspace.InitTree(kbworkspace.InitTreeInput{WorkspaceRoot: wsRoot}); err != nil {
		log.Printf("#%d: workspace knowledge tree init failed (non-fatal): %v", item.Number, err)
	}
}

// stampKnowledgePath writes knowledge_path into the run's issue context file,
// wherever IssueContextCandidates finds it (#994) — on a worktree-isolated run
// that is inside the worktree, not at the root.
func stampKnowledgePath(workspaceRoot, worktreeDir string, item types.BoardItem, knowledgePath string) error {
	contextPath := resolveIssueContextPath(workspaceRoot, worktreeDir, item.Repo, item.Number)
	if contextPath == "" {
		return fmt.Errorf("no issue context file found for #%d", item.Number)
	}

	data, err := os.ReadFile(contextPath)
	if err != nil {
		return fmt.Errorf("read context: %w", err)
	}
	var raw map[string]interface{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("parse context: %w", err)
	}
	if existing, ok := raw["knowledge_path"].(string); ok && existing == knowledgePath {
		return nil
	}
	raw["knowledge_path"] = knowledgePath

	updated, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal context: %w", err)
	}

	// Atomic write: temp file + rename, so a reader never sees a half-written
	// context (#1210).
	tmpPath := contextPath + ".tmp"
	if err := os.WriteFile(tmpPath, updated, 0o644); err != nil {
		return fmt.Errorf("write temp context: %w", err)
	}
	if err := os.Rename(tmpPath, contextPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename context: %w", err)
	}
	return nil
}

func resolveIssueContextPath(workspaceRoot, worktreeDir, repo string, issueNumber int) string {
	for _, path := range execution.IssueContextCandidates(workspaceRoot, worktreeDir, repo, issueNumber) {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

func (s *Scheduler) shouldReRoute(workspaceRoot, worktreeDir, repo string, issueNumber int) bool {
	// The operator's performance-mode pin is per checkout (ADR-024 § 7).
	perfModePath := checkoutStatePath(workspaceRoot, layout.CheckoutPerformanceMode)
	perfModeInfo, err := os.Stat(perfModePath)
	if err != nil {
		return false
	}
	contextPath := resolveIssueContextPath(workspaceRoot, worktreeDir, repo, issueNumber)
	if contextPath == "" {
		return false
	}
	contextInfo, err := os.Stat(contextPath)
	if err != nil {
		return false
	}
	return perfModeInfo.ModTime().After(contextInfo.ModTime())
}

// reRouteContext re-routes an in-flight issue when performance-mode changed.
// Updates routing.pickup_recommendation.dev_model in the issue context JSON
// using a fresh router call. Writes atomically (temp + rename). Returns the
// full recommendation so the caller can trace the decision with its
// reasoning and rejected alternatives (#179).
func (s *Scheduler) reRouteContext(ctx context.Context, workspaceRoot, worktreeDir, repo string, issueNumber int, oldModel string) (routing.Recommendation, error) {
	var rec routing.Recommendation
	err := rewriteIssueContextRouting(workspaceRoot, worktreeDir, repo, issueNumber, func(routingRaw map[string]interface{}) {
		// Extract complexity score (preserved — not re-estimated)
		complexityScore := 0
		if cs, ok := routingRaw["complexity_score"].(float64); ok {
			complexityScore = int(cs)
		}

		// Get fresh recommendation using the stateless router (reads current perf-mode)
		router := routing.NewRouter(nil, workspaceRoot)
		rec = router.Route(ctx, "feature-dev", complexity.Score{Value: complexityScore})

		// Update only routing fields — complexity and other invariants are unchanged
		if pickupRec, ok := routingRaw["pickup_recommendation"].(map[string]interface{}); ok {
			pickupRec["dev_model"] = rec.Model
		} else {
			routingRaw["pickup_recommendation"] = map[string]interface{}{"dev_model": rec.Model}
		}
		routingRaw["rationale"] = rec.Reasoning
	})
	if err != nil {
		return routing.Recommendation{}, err
	}

	if rec.Model != oldModel {
		log.Printf("[router] re-evaluated #%d due to perf-mode change: dev_model=%s→%s",
			issueNumber, oldModel, rec.Model)
	}

	return rec, nil
}

// rewriteIssueContextRouting is the one read-modify-write of the issue
// context's `routing` object (issue-{N}.json) the scheduler performs: it
// resolves the file the stages actually read (the worktree's on an isolated
// run — writing to the root unconditionally would leave the real context
// untouched while creating a decoy beside it, #994), hands `routing` to edit,
// and writes the result atomically (temp + rename). A context whose routing is
// absent or null is left without one — a partial object would fail the
// schema's required fields — while edit still runs, on a detached map.
func rewriteIssueContextRouting(workspaceRoot, worktreeDir, repo string, issueNumber int, edit func(routingRaw map[string]interface{})) error {
	contextPath := resolveIssueContextPath(workspaceRoot, worktreeDir, repo, issueNumber)
	if contextPath == "" {
		contextPath = pipelineStatePath(workspaceRoot, fmt.Sprintf("issue-%d.json", issueNumber))
	}

	data, err := os.ReadFile(contextPath)
	if err != nil {
		return fmt.Errorf("read context: %w", err)
	}

	var raw map[string]interface{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("unmarshal context: %w", err)
	}

	routingRaw, ok := raw["routing"].(map[string]interface{})
	if !ok {
		routingRaw = map[string]interface{}{}
	}
	edit(routingRaw)

	updated, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal context: %w", err)
	}

	// Atomic write: temp file + rename to avoid partial writes
	tmpPath := contextPath + ".tmp"
	if err := os.WriteFile(tmpPath, updated, 0o644); err != nil {
		return fmt.Errorf("write temp context: %w", err)
	}
	if err := os.Rename(tmpPath, contextPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename context: %w", err)
	}
	return nil
}

// stampDispatchDevModel writes routing.pickup_recommendation.dispatch_dev_model,
// the feature-dev model PlannedStageModel selects — the prediction both
// outcome writers score (#2537). dev_model is left alone: it is the router's
// run-wide tier every reasoning stage reads.
func stampDispatchDevModel(workspaceRoot, worktreeDir, repo string, issueNumber int, model string) error {
	return rewriteIssueContextRouting(workspaceRoot, worktreeDir, repo, issueNumber, func(routingRaw map[string]interface{}) {
		if pickupRec, ok := routingRaw["pickup_recommendation"].(map[string]interface{}); ok {
			pickupRec["dispatch_dev_model"] = model
		} else {
			routingRaw["pickup_recommendation"] = map[string]interface{}{"dispatch_dev_model": model}
		}
	})
}

// recordPlannerRoutingDecision writes a planner-re-derived Decision (#1909)
// into the issue context the later stages and the run record read: the route
// (`suggested_route`), the complexity (`complexity_score`, the same Fibonacci
// scale the schema carries) and the rationale. skip_stages is not touched —
// the re-derivation keeps the skip set the run started with — and neither is
// pickup_recommendation.dev_model: the run-wide tier every reasoning stage
// shares stays the router's, and only feature-dev's dispatch is raised
// (routedStageModel).
func recordPlannerRoutingDecision(workspaceRoot, worktreeDir string, item types.BoardItem, d routing.Decision) error {
	return rewriteIssueContextRouting(workspaceRoot, worktreeDir, item.Repo, item.Number, func(routingRaw map[string]interface{}) {
		routingRaw["suggested_route"] = d.SuggestedRoute
		routingRaw["complexity_score"] = d.ComplexityScore
		routingRaw["rationale"] = d.Rationale
	})
}

// loadGateResults reads quality gate results for the given issue.
func loadGateResults(workspaceRoot string, issueNumber int) []state.GateResult {
	results, err := state.ReadGateMetricsForIssue(workspaceRoot, issueNumber)
	if err != nil {
		log.Printf("#%d: failed to read gate metrics: %v", issueNumber, err)
		return nil
	}
	return results
}

// stagePhaseCallbacks builds the marker-driven phase emitters for one stage
// dispatch (#3496: extracted so they are testable). event is a phase that
// started: it is recorded on the runtime, sent to the platform as a started
// stage_progress, and reported through onPhaseDetected. passed is a phase the
// run demonstrably moved past without reporting (#1924): terminal on arrival,
// sent as completed, and deliberately not routed through onPhaseDetected's
// "a phase started" channel but through onPhaseSettled.
func (s *Scheduler) stagePhaseCallbacks(runtime *state.RuntimeState, workspaceRoot string, item types.BoardItem, stage state.PipelineStage) (event, passed func(pStage, pName string, pIndex, pTotal int)) {
	event = func(pStage, pName string, pIndex, pTotal int) {
		recordPhaseProgress(runtime, workspaceRoot, item.Number, stage, pName, pIndex, pTotal, false)
		s.emitPhaseTelemetry(runtime, item.Repo, item.Number, string(stage), pName, pIndex, pTotal, platform.PhaseStart)
		if s.onPhaseDetected != nil {
			s.onPhaseDetected(item.Repo, item.Number, pStage, pName, pIndex, pTotal)
		}
	}
	passed = func(pStage, pName string, pIndex, pTotal int) {
		recordPhaseProgress(runtime, workspaceRoot, item.Number, stage, pName, pIndex, pTotal, true)
		s.emitPhaseTelemetry(runtime, item.Repo, item.Number, string(stage), pName, pIndex, pTotal, platform.PhasePassed)
		if s.onPhaseSettled != nil {
			s.onPhaseSettled(item.Repo, item.Number, pStage, pName, pIndex, pTotal, string(platform.PhasePassed))
		}
	}
	return event, passed
}

// LoadPRURL reads the PR URL from the pr-create stage's output context
// (pr-<N>.json — prefix "pr", matching stageOutputContextType[StagePRCreate]
// and loadPRNumberForRecovery, not "pr-create"). Exported for the IPC server,
// whose extension-owned runs record the PR the same way (#3455).
func LoadPRURL(workspaceRoot string, issueNumber int) string {
	path, err := stagecontext.ContextPath(workspaceRoot, issueNumber, "pr")
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var ctx struct {
		PullRequestURL string `json:"pr_url"`
	}
	if err := json.Unmarshal(data, &ctx); err != nil {
		return ""
	}
	return ctx.PullRequestURL
}

// loadPRNumberForRecovery loads pr_number from pr-{N}.json if present so the
// FailureRecovery registry's StageFailure carries enough context for actions
// to dispatch on. Returns 0 when the file is absent or malformed — the
// recovery actions treat 0 as "unknown PR" and decline accordingly.
func loadPRNumberForRecovery(workspaceRoot string, issueNumber int) int {
	path := pipelineStatePath(workspaceRoot, fmt.Sprintf("pr-%d.json", issueNumber))
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var ctx struct {
		PrNumber int `json:"pr_number"`
	}
	if err := json.Unmarshal(data, &ctx); err != nil {
		return 0
	}
	return ctx.PrNumber
}

// recordOutcome builds a learning.Outcome from the pipeline result, records it
// under the run's TARGET repo root, and returns the predicted-vs-actual routing
// decisions for the run record.
//
// runRoot is the same root recordV2History writes the run record to (#215/#232:
// a run's persisted state lands in its target repo, never the daemon's launch
// root). The corpus follows the record — one run, one repo, one pair of files —
// so `nightgauge intelligence loop-verdicts --workdir <repo>` and `nightgauge
// learn tune --workdir <repo>` see the outcomes for exactly the history they
// are reading beside.
// resolveOutcomePrediction returns the complexity score and predicted model to
// record, preferring a freshly-read issue context over the caller's pickup-time
// values.
//
// Separate and named so it can be driven in a test. Inlined at the call site it
// was unfalsifiable — the first version of this fix was inlined, and deleting
// it left the entire suite green (#994).
//
// Each half is upgraded independently: a context that carries a model but no
// score must not discard a score the caller already had, and vice versa.
//
// The model half is routing.pickup_recommendation.dispatch_dev_model — the
// feature-dev selection dispatch makes (PlannedStageModel, #2537) — and never
// the router's run-wide dev_model, which the scheduler overrides with the
// stage default on every feature-dev. A context without the field records no
// prediction (excluded from accuracy) rather than a tier dispatch never used.
func (s *Scheduler) resolveOutcomePrediction(runRoot, worktreeDir, repo string, issueNumber, pickupScore int) (int, string) {
	score := pickupScore
	freshScore, _, _ := loadIssueContext(runRoot, worktreeDir, repo, issueNumber)
	if freshScore > 0 {
		score = freshScore
	}
	return score, loadDispatchDevModel(runRoot, worktreeDir, repo, issueNumber)
}

// loadDispatchDevModel reads routing.pickup_recommendation.dispatch_dev_model
// from the issue context, "" when the file or field is absent.
func loadDispatchDevModel(workspaceRoot, worktreeDir, repo string, issueNumber int) string {
	for _, path := range execution.IssueContextCandidates(workspaceRoot, worktreeDir, repo, issueNumber) {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var ctx struct {
			Routing struct {
				PickupRecommendation struct {
					DispatchDevModel string `json:"dispatch_dev_model"`
				} `json:"pickup_recommendation"`
			} `json:"routing"`
		}
		if json.Unmarshal(data, &ctx) != nil {
			return ""
		}
		return ctx.Routing.PickupRecommendation.DispatchDevModel
	}
	return ""
}

func (s *Scheduler) recordOutcome(item types.BoardItem, snap *state.RuntimeState, success bool, complexityScore int, runRoot string, terminalFailureKind string) *state.OutcomePrediction {
	if !s.recordOutcomes || runRoot == "" {
		return nil
	}
	failedStage := OutcomeFailedStage(success, string(snap.Stage))

	// RE-RESOLVE THE PREDICTION HERE, not at pickup (#994).
	//
	// The caller's values were read before the stage loop — therefore before
	// issue-pickup wrote the context, and before the worktree it writes into
	// existed. That is why every row in the corpus carried complexityScore 0
	// and predictedModel "" for the life of the product, while the real
	// issue-{N}.json files in the field carry both.
	//
	// This is the recording boundary, and it is the first moment at which the
	// file is guaranteed to exist and its location is known. Only ever an
	// upgrade: a re-read that finds nothing keeps whatever the caller had, so a
	// run whose context genuinely never appeared is no worse off.
	var predictedModel string
	complexityScore, predictedModel = s.resolveOutcomePrediction(
		runRoot, snap.WorktreeDir, item.Repo, item.Number, complexityScore)
	// Predicted vs actual, in the vocabulary the corpus's OTHER writer uses —
	// see internal/orchestrator/outcome_semantics.go for the three rules both
	// paths obey. The helpers are shared precisely so they cannot drift: this
	// writer used to record actualModel := predictedModel (a copy — a
	// guaranteed match on every row, in raw model-id vocabulary) against an IPC
	// writer that recorded a normalized measurement, so one corpus field
	// carried two meanings with no discriminator (#304 round 2).
	//
	// ActualModel is what the IMPLEMENTATION stage actually served, because
	// PredictedModel is the router's recommendation FOR that stage. Empty when
	// it never ran — an absent value is excluded from the accuracy denominator,
	// a copied one is counted as a measurement of nothing.
	//
	// ActualSize comes only from a measured diff (the pr-create seam, or the
	// failed-run measurement at the terminal boundary, #3687) — never from the
	// size:* label, one of the same pre-run inputs the prediction came from.
	//
	// The three-source size precedence, shared with the extension writer
	// (#1515). Until this, PredictedSize was keyed on the issue's `size:*`
	// label alone, and 12 of 14 runs completed on 2026-09-06 carried no such
	// label — so the corpus recorded "" for the size prediction on nearly every
	// run while the run's OWN plan had assessed a size and written it down.
	sizeRes := s.runSizeResolution(item, snap, runRoot)
	// The run's model:* labels (#8); warnings were already logged at pickup.
	modelLabels, _ := routing.ParseModelLabels(item.Labels)
	outcome := learning.Outcome{
		IssueNumber:         item.Number,
		Repo:                item.Repo,
		PredictedSize:       OutcomePredictedSize(sizeRes, complexityScore),
		SizeSource:          OutcomeSizeSource(sizeRes, complexityScore),
		PredictedModel:      OutcomeModelBand(predictedModel),
		ActualModel:         OutcomeActualBand(OutcomeServedDevModel(snap), predictedModel),
		ModelOverrideSource: modelLabels.Source(),
		ModelOverrideLabel:  modelLabels.Label,
		Success:             success,
		DurationMs:          snap.TotalDuration().Milliseconds(),
		InputTokens:         snap.InputTokens,
		OutputTokens:        snap.OutputTokens,
		CostUSD:             snap.TotalCostUSD,
		ComplexityScore:     complexityScore,
		FailedStage:         failedStage,
		TerminalKind:        OutcomeTerminalKind(success, terminalFailureKind),
		PredictedSize5:      OutcomePredictedSize5(sizeRes, complexityScore),
		CompletedAt:         time.Now(),
	}
	// A measured diff (pr-create seam, or a failed run's late measurement)
	// sizes the row directly in both vocabularies (#3687).
	OutcomeApplyMeasuredSize(&outcome, runRoot, snap.ActualLinesChanged)
	// Loud on every unattributed field, matching the extension writer
	// (internal/ipc/server.go). An empty value is recoverable — every consumer
	// excludes a pair with an empty half rather than booking it as a miss — but
	// only if somebody knows it happened: the pre-#304 corpus was 100%
	// model-less for the life of the product and nobody noticed. On this
	// machine's canonical roots the autonomous writer is the blind one:
	// loadIssueContext reads <runRoot>/.nightgauge/pipeline/issue-{N}.json and
	// stages write that file into the run's WORKTREE, so an autonomous row can
	// carry score 0 and no prediction at all.
	//
	// WHICH cause fired is the whole point, and there are three (see
	// OutcomePredictedModelDiagnostic): absent, or present-but-unregistered on
	// either half. The sentences live in outcome_semantics.go beside the rule
	// that produces the empty band, so this writer and the extension's cannot
	// name different causes for one corpus field.
	if outcome.PredictedModel == "" {
		log.Printf("#%d: %s", item.Number,
			OutcomePredictedModelDiagnostic(item.Number, predictedModel))
	}
	if outcome.ActualModel == "" {
		log.Printf("#%d: %s", item.Number,
			OutcomeActualModelDiagnostic(OutcomeServedDevModel(snap)))
	}
	if complexityScore <= 0 {
		log.Printf("#%d: learning outcome has no routing.complexity_score — no issue context reached this handler, so the run records no size prediction at all (#304)",
			item.Number)
	}
	LogSizeResolution(item.Number, sizeRes)
	if err := learning.NewRecorder(runRoot).Record(outcome); err != nil {
		log.Printf("#%d: failed to record outcome: %v", item.Number, err)
	}

	// The telemetry push happens in recordV2History with the exact record
	// written to history — a previous "mirror" builder here drifted and pushed
	// sparse/wrong records to the platform (#261). Return the prediction so
	// the caller can thread it into that single record.
	return &state.OutcomePrediction{
		PredictedSize:       outcome.PredictedSize,
		ActualSize:          outcome.ActualSize,
		PredictedModel:      outcome.PredictedModel,
		ActualModel:         outcome.ActualModel,
		ModelOverrideSource: outcome.ModelOverrideSource,
		ModelOverrideLabel:  outcome.ModelOverrideLabel,
	}
}

// runSizeResolution applies the three-source size precedence for one run
// (#1515), assembling the arguments this path has: the board Size field the
// scheduler dispatched against, the item's labels, and the plan the run's own
// feature-planning stage wrote into its worktree.
func (s *Scheduler) runSizeResolution(item types.BoardItem, snap *state.RuntimeState, runRoot string) SizeResolution {
	worktreeDir, body := "", ""
	if snap != nil {
		worktreeDir, body = snap.WorktreeDir, snap.Body
	}
	return RunSizeResolution(runRoot, worktreeDir, item.Repo, item.Number,
		string(item.Size), item.Labels, item.Title, body)
}

// LogSizeResolution says where a run's size came from, and says it loudly when
// it came from nowhere.
//
// The #112 warning now fires only when ALL THREE sources are absent, which is
// the whole point of the change: it used to fire on any run without a `size:*`
// label and therefore on nearly every run, which is how an operator learns to
// read it as noise. A planner-sourced size is reported too — it is the run
// telling us the backlog's labels are missing, and BackfillPlannerSizeLabel
// acts on exactly that after the planning stage.
func LogSizeResolution(issueNumber int, res SizeResolution) {
	if res.Size == "" {
		log.Printf("#%d: no size from ANY source — no size:* label, no planner assessment in planning-%d.json, "+
			"and too few signals for the estimator; this run record cannot calibrate the pre-flight cost estimate (#112, #1515)",
			issueNumber, issueNumber)
		return
	}
	if res.Disagrees() {
		log.Printf("#%d: size label %q disagrees with the planner's assessment %q — the LABEL wins and nothing is relabelled; "+
			"both are recorded so the disagreement is itself learnable (#1515)",
			issueNumber, res.LabelSize, res.PlannerSize)
		return
	}
	if res.Source != SizeSourceLabel {
		log.Printf("#%d: size %q resolved from the %s, not a size:* label (#1515)", issueNumber, res.Size, res.Source)
	}
}

// recordV2History writes a V2/V3-format execution history record to the daily JSONL
// file that the VSCode dashboard reads. When terminalFailureKind is non-empty
// (Issue #3001), the record is bumped to V3 with the kind and per-stage output
// tails populated. Non-fatal: errors are logged but not propagated.
func (s *Scheduler) recordV2History(
	item types.BoardItem,
	snap *state.RuntimeState,
	success bool,
	workspaceRoot string,
	complexityScore int,
	routingPath string,
	terminalFailureKind string,
	stageFailureCategories map[string]string,
	prediction *state.OutcomePrediction,
) {
	hw := state.NewHistoryWriter(workspaceRoot)
	// pipeline.logs.history_retention_days drives the prune pass
	// appendAndIndex runs on every write below (#674).
	if cfg, cfgErr := config.Load(workspaceRoot); cfgErr == nil && cfg != nil {
		hw.SetRetentionDays(cfg.Pipeline.ResolveHistoryRetentionDays())
	}
	// Resolve worktree-first (#299): snap carries the run's WorktreeDir, so this
	// consults the live runtime and the worktree the stages ran in before the
	// workspace root. The bare root lookup answered "" for every
	// worktree-isolated run, and BuildV2Record then substituted a synthetic
	// `feat/{N}` — a value no reader could tell apart from a real branch. #397
	// deleted that substitution; BuildV2Record now records what resolved, or
	// nothing.
	branch := resolveFeatureBranch(snap, workspaceRoot, item.Number)
	if branch == "" {
		// The record will carry `"branch": ""` — key present, value empty, which
		// is the record's own way of saying "undetermined" (#397). Announcing it
		// here is still worth a line: this is the only place that knows WHICH run
		// failed to resolve, and a run that reaches history without a branch is a
		// resolution gap worth seeing in the log rather than only on disk.
		log.Printf("#%d: no feature branch could be determined from any source — the history record "+
			"will carry an EMPTY branch, which is how a record says \"undetermined\"; nothing is "+
			"fabricated in its place (#299, #397)", item.Number)
	}

	issueType := state.ExtractTypeFromLabels(item.Labels)

	// Same resolution, same rule, same inputs as recordOutcome's (#1515). The
	// record's `size` is the join key the VSCode pre-flight estimator matches
	// history on, so a record written without it is unusable as calibration
	// input (#112) — and the issue's label was only ever one of the three
	// places the run's size is actually known.
	sizeRes := s.runSizeResolution(item, snap, workspaceRoot)

	errMsg := ""
	if !success && snap.Stage != "" {
		if stageErr, ok := snap.StageErrors[string(snap.Stage)]; ok {
			errMsg = stageErr
		}
	}

	if routingPath == "" {
		routingPath = "standard"
	}

	input := state.V2RunInput{
		Title:                  item.Title,
		Body:                   snap.Body,
		Branch:                 branch,
		BaseBranch:             "main",
		Labels:                 item.Labels,
		Size:                   sizeRes.Size,
		SizeSource:             sizeRes.Source,
		PlannerSize:            sizeRes.PlannerSize,
		IssueType:              issueType,
		ComplexityScore:        complexityScore,
		RoutingPath:            routingPath,
		SkipStages:             snap.SkippedStages,
		ChangeClass:            resolveRecordedChangeClass(snap, workspaceRoot),
		TerminalFailureKind:    terminalFailureKind,
		TerminalFailureDetail:  errMsg,
		StageOutputTails:       snap.StageOutputTails,
		StageFailureCategories: stageFailureCategories,
		OutcomeType:            OutcomeTypeForTerminalFailure(errMsg),
		ToolCalls:              snap.ToolCalls,
		// The pre-flight estimate the run was dispatched against (#4144);
		// nil leaves the record without a budget_estimate block.
		BudgetEstimate: snap.BudgetEstimate,
	}

	// Build ONCE, write, and push the SAME record. The telemetry push used to
	// go through a separate "mirror" builder that drifted from this one and
	// shipped sparse/wrong records to the platform (#261) — the record written
	// to history is the single source of truth for both sinks.
	now := time.Now()
	record := hw.BuildV2Record(snap, success, errMsg, input, now)
	// #2756: an architecture-approval hold is a non-failure.
	ApplyNonFailureOutcome(&record)
	if !success && snap.PartialNoOp {
		ApplyPartialNoOpOutcome(&record)
	}
	// #1848: a record still booked failed names its stage and reason.
	EnsureFailureAttribution(&record, string(snap.Stage), errMsg)

	// Attach gate results (best-effort — missing file is not an error) and the
	// predicted-vs-actual routing decisions from recordOutcome.
	gateResults, gateErr := state.ReadGateMetricsForIssue(workspaceRoot, item.Number)
	if gateErr != nil {
		log.Printf("#%d: warning: failed to read gate metrics: %v", item.Number, gateErr)
	}
	record.GateResults = gateResults
	record.OutcomePrediction = prediction

	if err := hw.WriteV2Record(record, now); err != nil {
		log.Printf("#%d: failed to write V2 history: %v", item.Number, err)
	} else {
		log.Printf("#%d: V2 execution history recorded (terminal_kind=%q)",
			item.Number, terminalFailureKind)
	}

	if s.telemetrySvc != nil && s.telemetryEnabled {
		s.telemetrySvc.PushPipelineRun(context.Background(), record)
	}
}

// SizeBucketForScore maps a complexity score to the learning corpus's size
// vocabulary (small|medium|large). This is the ONLY vocabulary
// learning.Outcome.PredictedSize / ActualSize are ever written in — the
// calibration loop compares the two for equality, so a second vocabulary in
// the same field can only ever report 0% accuracy (#304).
//
// It is a pure bucketing of whatever score it is handed, INCLUDING 0 (→
// "small") — so corpus writers must not call it directly. They call
// OutcomePredictedSize, which decides whether the run had a size to predict at
// all before bucketing; diagnostic callers (the stage-exit record) may bucket
// unconditionally because nothing compares that value to a measurement.
func SizeBucketForScore(score int) string {
	switch {
	case score <= 3:
		return "small"
	case score <= 6:
		return "medium"
	default:
		return "large"
	}
}

// isHaikuModel checks whether a model string refers to Haiku.
//
// #582 keep-with-reason (band-retirement sweep, PR #607): the substring match
// survives deliberately. The input is the DISPATCH model — bands plus claude-*
// ids on this path — and the substring covers every Haiku spelling that
// vocabulary has ever used ("haiku", "claude-haiku-4-5", the older dated
// "claude-3-5-haiku-*" forms an operator env override can still pin), which
// `models.ClaudeIDTier`'s prefix classifier does not. A single-band substring
// is not a closed-set enumeration (gate-clean by design); rewriting it to a
// registry resolution would change behavior for the legacy-id population,
// outside this sweep's byte-identical boundary.
func isHaikuModel(model string) bool {
	return strings.Contains(model, "haiku")
}

// defaultDispatchModel is the tier an autonomous stage dispatches on when the
// router recommended no model for it — the general-purpose default, spelled as
// a registry BAND so the floor, the downgrade ladder and the escalation ladder
// all recognize it. Applied in exactly one place (resolveDispatchModel), and
// never on the corpus-recording path: what the pipeline chose in the absence of
// a recommendation is a dispatch decision, not a prediction to score (#304).
//
// ONE rule for every unresolved model, deliberately. Before #304 the default
// was applied inside loadIssueContext, so it covered a context file that named
// no dev_model but NOT a context file that was missing or unparseable — that
// rarer population reached dispatch as "" and silently lost the floor, the
// sticky downgrade, per-stage attribution and cost accounting. Both populations
// now resolve here. That is a deliberate behavior change for the missing-file
// case; a stage the operator floored to a premium tier should not run the
// provider default, with no log line, because a context file failed to parse.
const defaultDispatchModel = tierSonnet

// tierSonnet is the sonnet registry BAND, spelled out rather than reached for
// as routing.ModelSonnet (#340). The three stage-specific haiku exclusions
// below all escalate to sonnet, and until #340 they wrote the concrete id — so
// resolveDispatchModel emitted two vocabularies on one field. Both this
// package's ladders and the extension's band-keyed lookups fail SILENTLY on a
// concrete id, which is why the ONE vocabulary is spelled the same way
// everywhere it is produced.
const tierSonnet = "sonnet"

// resolveDispatchModel returns the model a stage will actually dispatch on,
// after every override the run can apply: the per-stage base routing, then
// escalation, the configured minimum floor, sticky model-unavailable
// downgrades, and the three stage-specific haiku exclusions.
//
// Extracted from the dispatch path in #79 so the result is available BEFORE
// the skill is composed. Overlay keys are derived from this value (ADR 016 §2)
// — resolving it after the render would have keyed the cascade off the
// pre-escalation tier, so a stage escalated from haiku to sonnet would have run
// sonnet against haiku's overlays. The ordering INSIDE this function is
// load-bearing and unchanged from the inline version: the floor lands before
// ApplyDowngrades so a model-unavailable downgrade stays the final safety net
// (a floor must never force a run back onto a tier the API just rejected).
//
// This is the ONLY router on both dispatch paths since #340. Everything the
// TypeScript resolveModel chain used to contribute on the IPC path — the
// performance-mode pin AND envelope, pipeline.stage_models and its env
// overrides, model_routing.mode, the lightweight-stage defaults — is applied by
// stageBaseModel (dispatch_routing.go) before the first line below. The mode's
// ceiling is applied again after the raising mechanisms, where this function
// (not stageBaseModel) is the one that knows what they produced.
//
// The RETURN VALUE is always a registry band when the registry recognizes it
// (normalizeDispatchTier, last line). The wire, both executors and every ladder
// in this package speak that one vocabulary; a concrete id reaching a band-keyed
// consumer fails silently rather than loudly.
func (s *Scheduler) resolveDispatchModel(
	stage state.PipelineStage,
	issueNumber int,
	workspaceRoot string,
	predictedModel string,
	decision routing.Decision,
	modelFloors map[string]string,
	jobClass string,
	labels routing.ModelLabelOverride,
) string {
	model, _ := s.resolveDispatchModelWithAffinity(stage, issueNumber, workspaceRoot,
		predictedModel, decision, modelFloors, jobClass, labels, nil)
	return model
}

// resolveDispatchModelWithAffinity is resolveDispatchModel with the
// cache-affinity slot (#55) fed by prior, the previous dispatch's warm cache;
// nil leaves it out. The decision is returned whether or not it kept the
// previous model, because its PenaltyUSD prices a lineage handoff.
//
// The slot sits after the label cap and before the floor and ceiling, and it
// applies only to a base the PIPELINE chose: an explicit per-stage model, a
// performance-mode pin, a model:pin label, and a retry escalation all bypass
// it (a requested pin is handled by the caller, which passes nil). A kept
// model is accepted only when the label cap and floorAndCeil leave it
// unchanged, so affinity can never exceed the mode ceiling, and the
// stage-specific safety floors below still run after it.
func (s *Scheduler) resolveDispatchModelWithAffinity(
	stage state.PipelineStage,
	issueNumber int,
	workspaceRoot string,
	predictedModel string,
	decision routing.Decision,
	modelFloors map[string]string,
	jobClass string,
	labels routing.ModelLabelOverride,
	prior *affinityPrior,
) (string, AffinityDecision) {
	// Per-stage base routing. An unrouted run still ends on the general-purpose
	// default tier, and that default lives in stageBaseModel's last branch and
	// nowhere else (#304): it used to live in loadIssueContext, where the same
	// value also reached the learning corpus and was recorded as a routing
	// prediction the router never made. Deleting it there was right; deleting
	// it outright was not, because four mechanisms below key on tier
	// RECOGNITION and silently no-op on "" — the model_routing.minimum_model
	// floor (#366) returns the selection untouched, the sticky
	// model-unavailable downgrade (#42) reports model_not_in_registry,
	// RecordStageModel drops the empty value so the run record carries no
	// per-stage attribution, and tokens.CalculateCost("") returns a
	// truthful-looking $0.
	// The base, the floor and the ceiling are PlannedStageModel's (#2537) —
	// the same selection the learning corpus records as its prediction — with
	// retry escalation slotted between base and floor, the one runtime input
	// the prediction cannot know.
	mode, envelope, baseModel, explicitBase := plannedStageBase(
		workspaceRoot, stage, predictedModel, decision, jobClass, labels)
	model := baseModel
	// Escalation override if set, otherwise the base.
	if override := s.retryEngine.CurrentModel(string(stage)); override != "" {
		model = override
	}
	// An issue's model:max-<band> label (#8) caps what the pipeline chose,
	// escalation included — a cap any later raise can escape caps nothing.
	// The minimum_model floor and the mode ceiling below still bind it, and an
	// explicit per-stage model ignores the label entirely.
	if !explicitBase {
		model = labels.ApplyModelLabelCap(model)
	}
	var affinity AffinityDecision
	if prior != nil {
		affinity = ApplyCacheAffinity(prior.input(string(stage), model))
		pipelineChosen := !explicitBase && labels.Pin == "" &&
			routing.ModeStagePin(mode, string(stage)) == "" &&
			s.retryEngine.CurrentModel(string(stage)) == ""
		if affinity.Kept {
			kept := affinity.Model
			if pipelineChosen && labels.ApplyModelLabelCap(kept) == kept &&
				floorAndCeil(stage, kept, baseModel, explicitBase, modelFloors, envelope) == kept {
				log.Printf("#%d: stage %s — cache affinity keeps %s over %s (cold start $%.4f > saving $%.4f)",
					issueNumber, stage, kept, model, affinity.PenaltyUSD, affinity.SavingUSD)
				model = kept
			} else {
				affinity.Kept, affinity.Model, affinity.Reason = false, model, AffinityBounded
			}
		}
	}
	// Per-stage model_routing.minimum_model floor (#366) so an autonomous run
	// honors a configured minimum tier — parity with the TS SkillRunner's
	// enforceMinimumModel — then the mode's ceiling. Before RecordStageModel
	// too, so attribution reflects the floored tier.
	//
	// The performance mode's CEILING binds everything the pipeline chose (#340,
	// #19). Escalation and the minimum_model floor both only RAISE, and TS
	// re-clamps its own enforceMinimumModel result to the envelope ceiling for
	// the same reason: a cost-capping mode that any later mechanism can raise
	// out of caps nothing. So Efficiency tops out at sonnet even after a failed
	// stage escalates, and an operator forcing a tier through
	// run.retryWithEscalation gets it within the band they selected.
	//
	// The clamp is applied to what the RAISING MECHANISMS PRODUCED, never
	// skipped on the provenance of the base they raised. Gating it on
	// `explicitBase` was the round-2 defect: under `model_routing.mode: manual`
	// — which every recommended docs/CONFIGURATION.md profile sets, and where
	// the built-in table then counted as explicit for EVERY stage —
	// the flag was true on every stage, so the ceiling never bound escalation,
	// the floor or the forced tier for the operators most likely to have chosen
	// a cost-capping mode.
	//
	// Two rules, and only these:
	//   - An explicit per-stage model (the env override, pipeline.stage_models,
	//     the manual-mode table) is the operator overriding the MODE for that
	//     stage. resolveModel Step 1 returns it unclamped; so does this. That
	//     exemption covers the operator's OWN value — it is the strongest tier
	//     this stage can end on when nothing raised it, and a floor may never
	//     LOWER a dispatch below it (forcing a tier must never downgrade).
	//   - The floor half of the envelope is not applied here. It would re-raise
	//     a tier the sticky #42 downgrade just lowered — the ONE thing the
	//     ordering below exists to prevent.
	//
	// The envelope is the stage's ROUTED-TIER envelope, not the raw mode band:
	// a `fable` ceiling belongs only to the heavy reasoning stages, so a
	// run-wide floor (or a forced tier) cannot put feature-validate or the
	// plumbing on Fable under `frontier` — the exact behavior #19 deleted for
	// having "empirically failed validation in dogfooding". stageBaseModel
	// clamps its own branches against the same narrowed envelope.
	if bounded := floorAndCeil(stage, model, baseModel, explicitBase, modelFloors, envelope); bounded != model {
		log.Printf("#%d: stage %s — minimum-model floor / performance mode %s moved %s → %s",
			issueNumber, stage, mode, model, bounded)
		model = bounded
	}
	// Reroute through any sticky model-unavailable downgrades (#42): once the
	// API rejected a tier this run, every later stage resolving to it runs on
	// the substituted tier instead of re-failing identically.
	model = s.retryEngine.ApplyDowngrades(model)

	// For pr-create, escalate from haiku to sonnet when the diff is large.
	// Large diffs cause haiku to stall before producing a complete PR.
	//
	// Only over a base the PIPELINE chose. In `resolveModel` this rule is
	// structural rather than stated: the escalation lives inside Step 1.5, the
	// stage-default branch, which Step 1 returns before ever reaching
	// whenever `getStageModel` answers. Evaluating it here on the resolved
	// model regardless of provenance made it fire over an explicit
	// `pipeline.stage_models` entry, a `NIGHTGAUGE_PIPELINE_STAGE_MODEL_*`
	// override, and (before #2512 made the built-in table a pipeline choice in
	// every mode) the `model_routing.mode: manual` table. One workspace and one
	// 900-line diff then ran pr-create on sonnet autonomously and haiku from
	// the extension.
	//
	// So: explicit operator configuration wins, on both resolvers. An operator
	// who names haiku for pr-create gets haiku; the escalation exists to keep
	// the PIPELINE's own cheap default from stalling, not to overrule a choice.
	if stage == state.StagePRCreate && !explicitBase && isHaikuModel(model) {
		threshold := getLargeDiffThreshold(workspaceRoot)
		if threshold > 0 {
			if diffLines := getDiffLineCount(workspaceRoot); diffLines > threshold {
				log.Printf("#%d: pr-create diff is %d lines (threshold %d) — escalating to sonnet",
					issueNumber, diffLines, threshold)
				model = tierSonnet
			}
		}
	}

	// For feature-validate, disable haiku auto-routing unless the dev-stage
	// build verification already passed. Haiku is too lightweight to reliably
	// run real build/test commands without shortcutting them (Issue #3041).
	if stage == state.StageFeatureValidate && isHaikuModel(model) {
		if !devContextBuildPassed(workspaceRoot, issueNumber) {
			log.Printf("#%d: feature-validate: dev build_verification not passed — disabling haiku, escalating to sonnet",
				issueNumber)
			model = tierSonnet
		}
	}

	// pr-merge's LLM path only runs when the deterministic runner punted —
	// exclusively the judgment-heavy instances (blocked merge state, failing
	// checks, dirty state). Issue size does not predict punt difficulty, so
	// haiku is never the right tier here regardless of what config/calibration
	// resolved (#197 — a haiku pr-merge improvised an admin
	// bypass). Floor: sonnet.
	if stage == state.StagePRMerge && isHaikuModel(model) {
		log.Printf("#%d: pr-merge LLM path runs only on deterministic punts — flooring haiku to sonnet (#197)",
			issueNumber)
		model = tierSonnet
	}

	return normalizeDispatchTier(model), affinity
}

// devContextBuildPassed reads dev-{N}.json and returns true when
// build_verification.ran=true and build_verification.status="passed".
// Returns false on any read/parse error (safe default: don't allow haiku).
func devContextBuildPassed(workspaceRoot string, issueNumber int) bool {
	p := pipelineStatePath(workspaceRoot, fmt.Sprintf("dev-%d.json", issueNumber))
	data, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	var ctx struct {
		BuildVerification struct {
			Ran    bool   `json:"ran"`
			Status string `json:"status"`
		} `json:"build_verification"`
	}
	if err := json.Unmarshal(data, &ctx); err != nil {
		return false
	}
	return ctx.BuildVerification.Ran && ctx.BuildVerification.Status == "passed"
}

// getDiffLineCount returns total lines changed (insertions + deletions) vs main.
// Returns 0 on any error so callers fall through to the default model.
func getDiffLineCount(workspaceRoot string) int {
	cmd := exec.Command("git", "diff", "main", "--shortstat")
	cmd.Dir = workspaceRoot
	out, err := cmd.Output()
	if err != nil {
		return 0
	}
	re := regexp.MustCompile(`(\d+) insertion`)
	insMatch := re.FindStringSubmatch(string(out))
	ins := 0
	if len(insMatch) > 1 {
		ins, _ = strconv.Atoi(insMatch[1])
	}
	re = regexp.MustCompile(`(\d+) deletion`)
	delMatch := re.FindStringSubmatch(string(out))
	del := 0
	if len(delMatch) > 1 {
		del, _ = strconv.Atoi(delMatch[1])
	}
	return ins + del
}

// cleanupMergedRemoteBranch deletes a just-merged PR's remote head branch
// after the deterministic pr-merge path (Issue #589). The deterministic
// runner's Merge call no longer passes `gh pr merge --delete-branch` — that
// flag shells `git checkout <base>` locally, which fails from a linked
// worktree because the primary checkout already holds it (the punt this
// issue fixes). Cleanup moves here instead, through the common-dir-aware git
// service's BranchDeleteRemote: a push-based ref deletion that needs no
// checkout at all, so it works unchanged from a linked worktree.
//
// Non-blocking: the merge is already confirmed by the time this runs, so no
// outcome fails the stage. A repo with delete_branch_on_merge enabled (see
// `nightgauge repo enable-delete-branch`) usually has deleted the branch
// already, and BranchDeleteRemote confirms that on the remote before it is
// reported as "already absent".
//
// Any other failure (auth, network, protection) is reported as itself and
// RETURNED ("" otherwise), so the caller can put it in the stage's captured
// output where an operator will see it. It used to be logged as "likely
// already deleted server-side" for every error, which hid a broken push
// behind the one repository setting that made it harmless (#1921).
func (s *Scheduler) cleanupMergedRemoteBranch(issueNumber int, workdir, headRefName string) string {
	if headRefName == "" {
		return ""
	}
	gitSvc, err := git.NewService(workdir)
	if err != nil {
		failure := fmt.Sprintf("#%d: pr-merge deterministic path: remote branch cleanup for %s skipped — git service unavailable: %v",
			issueNumber, headRefName, err)
		log.Print(failure)
		return failure
	}
	alreadyAbsent, err := gitSvc.BranchDeleteRemote(headRefName)
	switch {
	case err != nil:
		failure := fmt.Sprintf("#%d: pr-merge deterministic path: remote branch %s is still on origin — cleanup failed: %v",
			issueNumber, headRefName, err)
		log.Print(failure)
		return failure
	case alreadyAbsent:
		log.Printf("#%d: pr-merge deterministic path: remote branch %s already absent on origin (deleted server-side)",
			issueNumber, headRefName)
	default:
		log.Printf("#%d: pr-merge deterministic path: deleted remote branch %s after merge", issueNumber, headRefName)
	}
	return ""
}

// ensureEpicBranchForItem creates the epic base branch when dispatching the first
// sub-issue of an epic. It is non-blocking: errors are logged and do not abort
// the pipeline. The TypeScript enforceEpicBaseBranch() will fall back to main
// if the branch still does not exist.
//
// It RETURNS the failure text ("" on success) rather than only logging it
// (#878). Non-blocking has never meant invisible: the observed run's whole
// terminal failure was this function's `invalid auth method`, and because the
// only record of it was a log.Printf, the post-condition check a few hundred
// lines below reported "issue context file missing" as the run's cause and the
// escalation gate re-dispatched a 67,610-character prompt at a higher tier to
// hit the identical credential. The caller appends what comes back to the
// stage's captured evidence, which is where every downstream consumer looks.
func (s *Scheduler) ensureEpicBranchForItem(ctx context.Context, workspaceRoot string, item types.BoardItem) string {
	// The epic branch belongs to the epic's own repository, and workspaceRoot
	// is this sub-issue's checkout. For a parent in another repository,
	// epic/<N>-* here is the branch of this repository's own #N, and one
	// created here would never be merged by the epic's completion PR. The
	// sub-issue is based on its own default branch instead (#2377).
	if item.ParentNumber > 0 && git.EpicBranchParent(item.Repo, item.ParentNumber, item.ParentRepo) == 0 {
		log.Printf("#%d: parent epic %s#%d lives in another repository — no epic branch in %s",
			item.Number, item.ParentRepo, item.ParentNumber, item.Repo)
		return ""
	}
	if !getAutoCreateEpicBranch(workspaceRoot) {
		log.Printf("#%d: auto_create_epic_branch disabled — skipping epic branch creation", item.Number)
		return ""
	}
	// A default branch that refuses merge commits would land the whole epic as
	// one squashed commit (#3358). Skip the epic branch so each story lands on
	// the default branch as its own squash commit. A probe error fails open:
	// MergeEpicPR re-checks and refuses before any squash.
	if check, ok := s.epicMergeCheck(ctx, item.Repo); ok && !check.Allowed {
		line := fmt.Sprintf("epic branch skipped: %s cannot take an epic %s (%s); stories merge to %s one squash commit each",
			check.Base, check.Method, check.Reason, check.Base)
		log.Printf("#%d: %s", item.Number, line)
		return line
	}

	gitSvc, err := git.NewService(workspaceRoot)
	if err != nil {
		return logEpicBranchFailure(item.Number, fmt.Sprintf("git service unavailable: %v", err))
	}

	// Prefer ParentTitle from board data; fall back to GitHub API. Only the
	// title is used, so the epic's sub-issue list is not read. The guard above
	// leaves only a parent in this item's repository, so it is read there.
	epicTitle := item.ParentTitle
	if epicTitle == "" {
		owner, repo := splitOwnerRepo(item.Repo)
		epicIssue, apiErr := s.issueSvc.GetIssueWithRelations(ctx, owner, repo, item.ParentNumber, gh.NoRelations)
		if apiErr != nil {
			return logEpicBranchFailure(item.Number,
				fmt.Sprintf("fetch epic #%d title: %v", item.ParentNumber, apiErr))
		}
		epicTitle = epicIssue.Title
	}

	branchName, created, err := gitSvc.EnsureEpicBranch(item.ParentNumber, epicTitle)
	if err != nil {
		return logEpicBranchFailure(item.Number, err.Error())
	}

	if created {
		log.Printf("#%d: epic branch created: %s", item.Number, branchName)
	} else {
		log.Printf("#%d: epic branch already exists: %s", item.Number, branchName)
	}
	return ""
}

// epicMergeCheck returns the cached or freshly probed epic-merge policy for
// repo. ok is false when no probe is available or it failed (logged).
func (s *Scheduler) epicMergeCheck(ctx context.Context, repo string) (gh.EpicMergeCheck, bool) {
	s.epicMergeMu.Lock()
	c, hit := s.epicMergeCache[repo]
	s.epicMergeMu.Unlock()
	if hit {
		return c, true
	}
	checker := s.epicMergeChecker
	if checker == nil {
		if s.client == nil {
			return gh.EpicMergeCheck{}, false
		}
		checker = func(ctx context.Context, repo string) (gh.EpicMergeCheck, error) {
			owner, name := splitOwnerRepo(repo)
			return gh.NewSettingsService(s.client).CheckEpicMerge(ctx, owner, name)
		}
	}
	c, err := checker(ctx, repo)
	if err != nil {
		log.Printf("epic merge policy probe for %s failed (creating the epic branch as before): %v", repo, err)
		return gh.EpicMergeCheck{}, false
	}
	s.epicMergeMu.Lock()
	defer s.epicMergeMu.Unlock()
	if s.epicMergeCache == nil {
		s.epicMergeCache = map[string]gh.EpicMergeCheck{}
	}
	s.epicMergeCache[repo] = c
	return c, true
}

// logEpicBranchFailure logs an epic-branch auto-create failure and returns the
// same one-line text for the caller to record as stage evidence, so the log and
// the run record cannot drift apart (#878).
func logEpicBranchFailure(issueNumber int, detail string) string {
	line := "epic branch auto-create: " + detail
	log.Printf("#%d: %s", issueNumber, line)
	return line
}

// getAutoCreateEpicBranch returns whether epic branch auto-creation is enabled.
// Reads from NIGHTGAUGE_PIPELINE_AUTO_CREATE_EPIC_BRANCH env var (default true),
// then falls back to config.yaml pipeline.auto_create_epic_branch.
func getAutoCreateEpicBranch(workspaceRoot string) bool {
	if v := os.Getenv("NIGHTGAUGE_PIPELINE_AUTO_CREATE_EPIC_BRANCH"); v != "" {
		return v != "false" && v != "0"
	}

	configPath := filepath.Join(workspaceRoot, ".nightgauge", "config.yaml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		return true // default: enabled
	}
	inPipeline := false
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "pipeline:" {
			inPipeline = true
			continue
		}
		if inPipeline && trimmed != "" && !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(line, " ") {
			inPipeline = false
		}
		if inPipeline && strings.HasPrefix(trimmed, "auto_create_epic_branch:") {
			parts := strings.SplitN(trimmed, ":", 2)
			if len(parts) == 2 {
				val := strings.TrimSpace(parts[1])
				return val != "false" && val != "no" && val != "0"
			}
		}
	}
	return true // default: enabled
}

// getLargeDiffThreshold returns the configured lines-changed threshold for
// pr-create model escalation. Reads from NIGHTGAUGE_PIPELINE_LARGE_DIFF_THRESHOLD
// env var, then falls back to config.yaml pipeline.large_diff_threshold, then default 500.
func getLargeDiffThreshold(workspaceRoot string) int {
	const defaultThreshold = 500

	if v := os.Getenv("NIGHTGAUGE_PIPELINE_LARGE_DIFF_THRESHOLD"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}

	configPath := filepath.Join(workspaceRoot, ".nightgauge", "config.yaml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		return defaultThreshold
	}
	inPipeline := false
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "pipeline:" {
			inPipeline = true
			continue
		}
		if inPipeline && trimmed != "" && !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(line, " ") {
			inPipeline = false
		}
		if inPipeline && strings.HasPrefix(trimmed, "large_diff_threshold:") {
			parts := strings.SplitN(trimmed, ":", 2)
			if len(parts) == 2 {
				if n, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil && n >= 0 {
					return n
				}
			}
		}
	}
	return defaultThreshold
}

// getAnomalyFloorUSD returns the configured cost floor for the
// atomic-LLM-overrun anomaly detector (Issue #3267). Resolution order:
// env var NIGHTGAUGE_PIPELINE_ANOMALY_FLOOR_USD → config.yaml
// pipeline.anomaly_floor_usd → DefaultAnomalyFloorUSD ($0.01).
// isTerminalStage reports whether a stage's success is defined by work landing
// on the forge (an open or merged PR). For these stages the post-condition gate
// is an unambiguous real-world check, so a non-zero skill exit that nonetheless
// satisfies the gate is a false alarm to be reconciled, not a failure (#3835).
func isTerminalStage(stage state.PipelineStage) bool {
	return stage == state.StagePRCreate || stage == state.StagePRMerge
}

func getAnomalyFloorUSD(workspaceRoot string) float64 {
	if v := os.Getenv("NIGHTGAUGE_PIPELINE_ANOMALY_FLOOR_USD"); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil && n > 0 {
			return n
		}
	}

	configPath := filepath.Join(workspaceRoot, ".nightgauge", "config.yaml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		return gates.DefaultAnomalyFloorUSD
	}
	inPipeline := false
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "pipeline:" {
			inPipeline = true
			continue
		}
		if inPipeline && trimmed != "" && !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(line, " ") {
			inPipeline = false
		}
		if inPipeline && strings.HasPrefix(trimmed, "anomaly_floor_usd:") {
			parts := strings.SplitN(trimmed, ":", 2)
			if len(parts) == 2 {
				if n, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64); err == nil && n > 0 {
					return n
				}
			}
		}
	}
	return gates.DefaultAnomalyFloorUSD
}

// verifyPRMerged is the single fail-closed authority on whether the pr-merge
// stage actually landed. It queries GitHub to confirm the PR reached state
// MERGED AND that the linked issue is CLOSED, naming the precise blocker when
// it did not. Called after EVERY pr-merge attempt (deterministic and LLM
// paths) so a skill that returns exit 0 without merging — masked cleanup
// failure, a ruleset/review block treated as non-fatal, CI flipping red
// between the mergeability check and the record write — yields an explicit
// pipeline-failed outcome rather than outcome=complete on an unmerged PR.
// See issues #2843 and #4070.
//
// Blocker classification (when state != MERGED) reuses the deterministic
// runner's reason vocabulary (pmstages.ReasonNotMergeable / ReasonDirtyState
// / ReasonReviewMissing) so telemetry buckets stay consistent across the two
// pr-merge paths and the precise reason flows into stage_error metadata for
// the stuck-epic detector (#4073) to consume.
//
// Returns (true, "") on confirmed merge (with the linked issue CLOSED, or when
// the issue-state check is inconclusive) or when verification isn't applicable
// (no PR URL recorded, or no GitHub client wired — test scheduler path).
// Returns (false, reason) when the PR URL is known but the PR is not MERGED,
// unless it reads OPEN as a landed queue merge the pr-merge stage recorded and
// the scheduler's own compare finds its merge-group commit on the base branch
// (#3253, acceptLandedQueueMerge): that merge happened, so it returns true.
//
// Inconclusive-on-transient-error policy: a GetPR/GetIssue error (GitHub
// eventual-consistency, transient API failure) must NOT flap the pipeline into
// a hard failure. Such errors are treated as inconclusive — logged, then we
// trust the MERGED signal — matching the existing empty-prURL / nil-client
// tolerance. We only fail closed on an OBSERVED non-MERGED PR or an OBSERVED
// still-OPEN linked issue.
func (s *Scheduler) verifyPRMerged(ctx context.Context, prURL string, issueNumber int) (bool, string) {
	if prURL == "" {
		log.Printf("verifyPRMerged: no PR URL recorded — deferring to pr-merge skill exit code")
		return true, ""
	}
	owner, repoName, number, err := parsePRURL(prURL)
	if err != nil {
		return false, fmt.Sprintf("could not parse PR URL %q: %v", prURL, err)
	}
	if s.client == nil {
		// Tests that skip wiring a GitHub client shouldn't fail pipelines; log
		// and trust the skill's exit code in that case.
		log.Printf("verifyPRMerged: no GitHub client configured, skipping verification for %s/%s#%d", owner, repoName, number)
		return true, ""
	}
	prSvc := gh.NewPRService(s.client)
	pr, err := prSvc.GetPR(ctx, owner, repoName, number)
	if err != nil {
		// Inconclusive: a transient fetch error must not be reported as a
		// non-merge. Log and trust the upstream MERGED signal (#4070).
		log.Printf("verifyPRMerged: fetch PR %s/%s#%d failed (%v) — inconclusive, trusting pr-merge result", owner, repoName, number, err)
		return true, ""
	}
	if pr.State != "MERGED" {
		if s.acceptLandedQueueMerge(ctx, prSvc, pr, owner+"/"+repoName, number) {
			return true, ""
		}
		blocker := classifyMergeBlocker(pr)
		return false, fmt.Sprintf("PR %s/%s#%d not merged — %s", owner, repoName, number, blocker)
	}
	// MERGED is authoritative; a landed queue merge recorded for it is done.
	s.landedQueueMerges.Delete(repoIssueKey(owner+"/"+repoName, number))

	// PR is MERGED — this is the authoritative success signal and the fail-closed
	// guard against phantom success (a non-MERGED PR returned above with a named
	// blocker). The linked issue's closure is OWNED by the post-merge path
	// (checkEpicCompletion → EvaluatePostMerge → CloseIssue), which runs AFTER
	// this verifier. So a still-OPEN linked issue here is NOT a merge failure: it
	// is either GitHub's `Closes #N` auto-close not yet propagated, or a PR whose
	// body lacks the keyword (the explicit CloseIssue will handle it). Surface it
	// as a warning rather than hard-failing a genuinely merged PR — hard-failing
	// here would revert a successful merge to Ready and read as a stall (#4070
	// review: assert-before-close race).
	if issueNumber > 0 {
		issue, issErr := s.issueServiceFor(ctx, owner, repoName).GetIssueWithRelations(ctx, owner, repoName, issueNumber, gh.NoRelations)
		switch {
		case issErr != nil:
			log.Printf("verifyPRMerged: PR %s/%s#%d is MERGED but reading issue #%d failed (%v) — trusting MERGED (close owned by post-merge)",
				owner, repoName, number, issueNumber, issErr)
		case issue.State != "CLOSED":
			log.Printf("verifyPRMerged: PR %s/%s#%d is MERGED but linked issue #%d is still %s — the post-merge close will reconcile it",
				owner, repoName, number, issueNumber, issue.State)
		}
	}
	return true, ""
}

// landedQueueMerge is the merge-group commit oid of a queue merge the
// pr-merge stage booked while its PR still read OPEN (#3253). verified is set
// once verifyPRMerged's own compare found oid on the base branch.
type landedQueueMerge struct {
	oid      string
	verified bool
}

// recordLandedQueueMerge keeps a landed queue merge of PR prNumber in repo for
// verifyPRMerged to re-check (#3253).
func (s *Scheduler) recordLandedQueueMerge(repo string, prNumber int, oid string) {
	s.landedQueueMerges.Store(repoIssueKey(repo, prNumber), landedQueueMerge{oid: oid})
}

// acceptLandedQueueMerge decides a PR that does not read MERGED against the
// landed queue merge recorded for it (#3253). It never trusts the stage: the
// PR must read OPEN, and the scheduler's own compare must find the recorded
// merge-group commit on the base branch. A compare it cannot read, a commit
// off the base or a CLOSED PR keeps the not-merged verdict (#4070) and drops
// the record. An accepted record stays, marked verified, so a later
// verification re-checks it rather than failing a merge that landed, and the
// post-merge hook's verifier reads the PR as MERGED.
func (s *Scheduler) acceptLandedQueueMerge(ctx context.Context, prSvc *gh.PRService, pr *types.PullRequest, repo string, number int) bool {
	key := repoIssueKey(repo, number)
	v, ok := s.landedQueueMerges.Load(key)
	if !ok {
		return false
	}
	landed := v.(landedQueueMerge)
	if pr.State != "OPEN" || landed.oid == "" || pr.NodeID == "" {
		log.Printf("verifyPRMerged: PR %s#%d reads %s with landed merge-group commit %q (node %q) recorded — not merged",
			repo, number, pr.State, landed.oid, pr.NodeID)
		s.landedQueueMerges.Delete(key)
		return false
	}
	on, err := prSvc.MergeGroupOnBase(ctx, pr.NodeID, landed.oid)
	if err != nil {
		log.Printf("verifyPRMerged: PR %s#%d reads OPEN and comparing its merge-group commit %s with %s failed (%v) — not merged",
			repo, number, landed.oid, pr.BaseRef, err)
		s.landedQueueMerges.Delete(key)
		return false
	}
	if !on {
		log.Printf("verifyPRMerged: PR %s#%d reads OPEN and its merge-group commit %s is not on %s — not merged",
			repo, number, landed.oid, pr.BaseRef)
		s.landedQueueMerges.Delete(key)
		return false
	}
	log.Printf("verifyPRMerged: merge-group commit %s is on %s; PR %s#%d still reads OPEN — booking the merge (#3253)",
		landed.oid, pr.BaseRef, repo, number)
	landed.verified = true
	s.landedQueueMerges.Store(key, landed)
	return true
}

// landedQueueVerified reports whether verifyPRMerged accepted PR prNumber in
// repo as a landed queue merge (#3253).
func (s *Scheduler) landedQueueVerified(repo string, prNumber int) bool {
	v, ok := s.landedQueueMerges.Load(repoIssueKey(repo, prNumber))
	return ok && v.(landedQueueMerge).verified
}

// landedQueuePRVerifier is the post-merge hook's PR verifier. It reads a PR
// verifyPRMerged accepted as a landed queue merge as MERGED (#3253), which
// the hook requires before it closes the issue or rolls up the board, and
// passes every other read to the embedded service.
type landedQueuePRVerifier struct {
	*gh.PRService
	sched *Scheduler
}

func (v landedQueuePRVerifier) GetPRState(ctx context.Context, owner, repo string, prNumber int) (string, error) {
	if v.sched.landedQueueVerified(owner+"/"+repo, prNumber) {
		return "MERGED", nil
	}
	return v.PRService.GetPRState(ctx, owner, repo, prNumber)
}

// verifyPRMergeForStage runs the post-stage MERGED verification for a pr-merge
// stage and handles a non-MERGED result (record the named blocker as a stage
// error, emit state, fire failure telemetry). It returns true when verification
// FAILED — the caller MUST abort the pipeline (return) — and false when the
// merge is confirmed, in which case it also triggers the post-merge close +
// epic-completion check. reasonPrefix labels how the (unverified) merge was
// reached ("" for the normal success tail, "budget-shipped" for the budget
// fast-advance) so EVERY route to "pr-merge done" passes through one MERGED
// check — no path reports merge success without it (#4070).
func (s *Scheduler) verifyPRMergeForStage(ctx context.Context, item types.BoardItem, runtime *state.RuntimeState, reasonPrefix string) bool {
	snap := runtime.Snapshot()
	merged, reason := s.verifyPRMerged(ctx, snap.PullRequestURL, item.Number)
	if merged {
		if m := prNumberFromURLRE.FindStringSubmatch(snap.PullRequestURL); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				runtime.SetMergedPR(n)
			}
		}
	}
	if !merged {
		label := reason
		if reasonPrefix != "" {
			label = reasonPrefix + ": " + reason
		}
		runtime.SetStageError(state.StagePRMerge, fmt.Sprintf("pr-merge verification: %s", label))
		s.emitStateChanged(item.Repo, item.Number, runtime)
		log.Printf("#%d: pr-merge stage produced no verified merge — failing pipeline (%s)", item.Number, label)
		if s.telemetrySvc != nil && s.telemetryEnabled {
			s.emitRunEvent(ctx, runtime, platform.PipelineEvent{
				RunID:       runtime.RunID,
				Visibility:  runtime.RunVisibility(),
				IssueNumber: item.Number,
				EventType:   "stage_error",
				Stage:       string(state.StagePRMerge),
				Timestamp:   time.Now(),
				Metadata: map[string]interface{}{
					"error":           "pr-merge verification failed",
					"reason":          label,
					"skill_exit_code": 0,
				},
				SchemaVersion: "1",
			})
		}
		return true
	}
	// Confirmed merged — own the sub-issue close + parent-epic auto-close.
	var mergedPRNumber int
	if _, _, prNum, parseErr := parsePRURL(snap.PullRequestURL); parseErr == nil {
		mergedPRNumber = prNum
	}
	s.runPostMerge(ctx, item, runtime, mergedPRNumber)
	return false
}

// runPostMerge is the post-merge path for a PR already confirmed MERGED: the
// issue close and epic rollup, the main-check verdict and validation marker
// (checkEpicCompletion), the run-record breadcrumb, the survival record, and
// the main-check Action Center card. verifyPRMergeForStage calls it for a run
// that reached its merge stage; the autonomous PR-recheck sweep calls it for a
// run a transient failure killed before it saw its PR merge (#2607), with a nil
// runtime because that run's record has already ended — so the breadcrumb is
// skipped and everything else runs exactly as it does for a live run.
func (s *Scheduler) runPostMerge(ctx context.Context, item types.BoardItem, runtime *state.RuntimeState, mergedPRNumber int) hooks.PostMergeResult {
	// A nil runtime is the recheck sweep: a real merge seen late, not a no-op.
	alreadyMerged := runtime != nil && runtime.Snapshot().MergeNoOp
	pmResult := s.checkEpicCompletion(ctx, item, mergedPRNumber, alreadyMerged)

	// (#2706) completion must not overwrite the hook's Ready on a `Refs` merge,
	// and must not write the Ready the hook withheld (#2878).
	if runtime != nil && pmResult.PartialDelivery {
		if pmResult.ReadyWithheld {
			runtime.SetReadyWithheld()
		} else {
			runtime.SetPartialDelivery()
		}
	}

	// (#4133) Persist the post-merge ground-truth breadcrumb onto runtime state
	// so the run record carries the merge commit SHA + mergedAt. Best-effort:
	// SetMergeOutcome ignores empty values and a persist failure is logged, not
	// fatal — the merge has already happened.
	//
	// ROOTED AT THE RUN'S TARGET REPO (#441, over #229/#410), the same
	// s.runRoot(item.Repo) that runPipeline binds to its local `workspaceRoot`
	// and that every other Persist in this file writes through — this is a
	// runtime-{issue}-{runId}.json write, so it belongs beside the run's other
	// snapshots and nowhere else. It used to go to s.workspaceRoot, the
	// scheduler's LAUNCH root, which filed the breadcrumb under the wrong repo
	// identity on a cross-repo run: since #410 each repo root's own
	// .nightgauge/pipeline/ IS that root's in-flight source for
	// state.ActiveIssuesFromSnapshots, so the launch repo's scan saw a phantom
	// issue while the target repo's scan missed a real one. Contrast the
	// survival record below, which is deliberately launch-rooted.
	//
	// The non-empty guard is on the RESOLVED run root, not on s.workspaceRoot:
	// runRoot falls back to the execution manager's root for an unknown or empty
	// repo, and an empty root would make filepath.Join yield the cwd-relative
	// ".nightgauge/pipeline" — writing a run's state into whatever directory the
	// process happens to be in. Skip the breadcrumb instead.
	if runtime != nil && (pmResult.MergedCommitSha != "" || pmResult.MergedAt != "") {
		runtime.SetMergeOutcome(pmResult.MergedCommitSha, pmResult.MergedAt)
		// (#1249) The run record carries what main did with the merge, next to
		// the breadcrumb that names the commit it did it to.
		if mc := pmResult.MainChecks; mc != nil {
			runtime.SetMainCheckOutcome(string(mc.Verdict), mc.FailingNames())
		}
		if runRoot := s.runRoot(item.Repo); runRoot != "" {
			if persistErr := persistPipelineState(runtime, runRoot); persistErr != nil {
				log.Printf("#%d: warning: failed to persist merge breadcrumb: %v", item.Number, persistErr)
			}
		}
	}

	// (#4151) Seed a pending post-merge survival record for eligible single-issue
	// merges. Best-effort and strictly non-blocking — the merge has already
	// landed; a store failure is logged, never fatal. The reconcile sweep later
	// finalizes the record (survived / reverted / broke / unobserved).
	//
	// LAUNCH-ROOTED ON PURPOSE — this is NOT the breadcrumb's bug repeated (#441
	// adjudication). The survival journal is a single append-only file at
	// survival.NewStore(<root>).Path() whose records are self-describing: each one
	// carries its own Repo + Number (survival.NewPending(item.Repo, …)) and the
	// detector resolves the repo to query from rec.Repo, never from the store's
	// root. Both readers are launch-root global and there is no per-repo scan to
	// pair with — sweepSurvivalRecords does survival.NewStore(as.workspaceRoot)
	// and feeds gh.NewOutcomeService(as.workspaceRoot) — so run-rooting only the
	// WRITER would make a cross-repo run's record unreadable by the sweep and it
	// would age out to "unobserved". The breadcrumb is the opposite shape: a
	// per-run snapshot file whose reader scans one repo root at a time and
	// infers the owning repo from WHERE the file is.
	if pmResult.SurvivalEligible && s.workspaceRoot != "" {
		store := survival.NewStore(s.workspaceRoot)
		rec := survival.NewPending(item.Repo, item.Number, mergedPRNumber, pmResult.MergedCommitSha, pmResult.MergedAt, pmResult.BaseRef)
		rec.MergedBy = pmResult.MergedBy
		if mc := pmResult.MainChecks; mc != nil {
			rec.MainCheckVerdict = string(mc.Verdict)
			rec.MainCheckFailing = mc.FailingNames()
		}
		if added, appErr := store.Append(rec); appErr != nil {
			log.Printf("#%d: warning: failed to record survival breadcrumb: %v", item.Number, appErr)
		} else if added {
			log.Printf("#%d: recorded pending survival record (merge %s)", item.Number, survivalShortSHA(pmResult.MergedCommitSha))
		}
	}

	// (#1249) File the observation in the Action Center: a red merge raises the
	// branch's standing merge-commit-checks card, a green one retracts it.
	// s.attention is only wired on the autonomous path; the CLI hook is the
	// writer everywhere else (cmd/nightgauge/post_merge_report.go).
	if mc := pmResult.MainChecks; mc != nil {
		owner, repo := splitOwnerRepo(item.Repo)
		if note := hooks.ReportMainChecks(s.attention, owner, repo, pmResult.BaseRef, item.Number, mergedPRNumber, *mc); note != "" {
			log.Printf("#%d: post-merge: %s", item.Number, note)
		}
	}
	return pmResult
}

// survivalShortSHA abbreviates a commit SHA for log lines.
func survivalShortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// classifyMergeBlocker builds a precise, telemetry-stable reason string for a
// PR that did not reach MERGED. It reuses the deterministic runner's reason
// vocabulary so the scheduler verifier and the deterministic Decide() path
// bucket the same blockers identically (#4070).
func classifyMergeBlocker(pr *types.PullRequest) string {
	switch {
	case pr.Mergeable == "CONFLICTING":
		return fmt.Sprintf("%s: %s", pmstages.ReasonNotMergeable, pr.Mergeable)
	case pr.MergeStateStatus == "DIRTY" ||
		pr.MergeStateStatus == "BEHIND" ||
		pr.MergeStateStatus == "BLOCKED" ||
		pr.MergeStateStatus == "UNSTABLE":
		return fmt.Sprintf("%s: %s", pmstages.ReasonDirtyState, pr.MergeStateStatus)
	case pr.ReviewStatus == "REVIEW_REQUIRED" || pr.ReviewStatus == "CHANGES_REQUESTED":
		return fmt.Sprintf("%s: %s", pmstages.ReasonReviewMissing, pr.ReviewStatus)
	default:
		return fmt.Sprintf("unflipped (state=%s)", pr.State)
	}
}

// errMergeRefusedIssueClosed marks a pr-merge refusal for an issue closed
// mid-run (#3151). Its text starts with the issue_closed kind so the stage
// error classifies as TerminalKindIssueClosed.
var errMergeRefusedIssueClosed = errors.New("issue_closed")

// tryDeterministicPRMerge runs the deterministic-first hook for the pr-merge
// stage (Issue #3264). When the runner reports `merged`, it records
// execution_path="deterministic" on the runtime, emits a telemetry event,
// and returns true so the caller skips s.stageRunner.RunStage. Otherwise it
// records execution_path="llm" and returns false so the LLM path runs as
// today. Always returns false for non-pr-merge stages or when the runner is
// unset.
//
// The third return value (rateLimited) is true when the deterministic runner
// punted SPECIFICALLY because GitHub is rate-limited. The caller must NOT fall
// through to the LLM path in that case — the skill would re-shell `gh pr merge`
// into the same exhausted bucket, a near-certain re-failure that burns
// $5–$25 of tokens and can leave the issue stuck "In review". Instead the
// caller fails the stage with a github-quota-low marker so it routes through
// the environmental recovery path (#3896). Issue #3976.
//
// The fourth return value (refusal) is non-nil when the runner REFUSED the
// merge (PathRefused) — generated steering on the PR head (issue 1675). The
// caller fails the stage with it and must not fall through to the LLM path,
// which could merge the same head.
func (s *Scheduler) tryDeterministicPRMerge(
	ctx context.Context,
	stage state.PipelineStage,
	runtime *state.RuntimeState,
	item types.BoardItem,
	workspaceRoot string,
) (bool, string, bool, error) {
	if stage != state.StagePRMerge || s.prMergeRunner == nil {
		return false, "", false, nil
	}

	// Read pr-{N}.json (and run `gh` from) the worktree the run's stages executed
	// in, not the canonical root (#275). pr-create writes pr-{N}.json into the
	// worktree's `.nightgauge/pipeline/`; on worktree-isolated runs the canonical
	// root has no such file, so a bare workspaceRoot made the runner punt
	// `missing-pr-context` and fall through to the LLM path every time. Mirrors the
	// pr-create fix and stageWorkspace's documented contract.
	stageWS := stageWorkspace(runtime, workspaceRoot)
	// #1247: hand the runner a phase reporter so its waypoints reach the
	// durable PhaseHistory and the live tree instead of the stage rendering
	// 0/14 for its whole duration and 14/14 skipped on success.
	phases := s.newDeterministicPhaseReporter(runtime, item.Repo, item.Number)
	detResult, detErr := s.prMergeRunner.Run(pmstages.WithPhaseReporter(ctx, phases), item.Number, item.Repo, stageWS)
	if detErr == nil && detResult.Reason == pmstages.ReasonRateLimited {
		// Rate-limit punt → defer, do NOT run the LLM path. Leave execution_path
		// unset: neither path produced a result this attempt; the post-cooldown
		// retry records it accurately. Issue #3976.
		log.Printf("#%d: pr-merge deterministic path rate-limited — deferring (no LLM fallback) until GitHub bucket resets [#3976]",
			item.Number)
		return false, detResult.PRState, true, nil
	}
	if detErr == nil && detResult.Path == pmstages.PathRefused && detResult.Reason == pmstages.ReasonIssueClosed {
		// The issue closed while the PR waited and the PR body would close it
		// again on merge (#3151): never merge, never fall back to the LLM.
		runtime.RecordExecutionPath(stage, "deterministic")
		runtime.RecordStagePuntReason(stage, detResult.Reason)
		return false, detResult.PRState, false, fmt.Errorf("%w: #%d was closed before pr-merge merged PR #%d",
			errMergeRefusedIssueClosed, item.Number, detResult.PRNumber)
	}
	if detErr == nil && detResult.Path == pmstages.PathRefused {
		// A refusal is a gate, not a punt: no LLM fallback (issue 1675). A
		// merge-queue failure or expired queue wait (#2214) arrives here too:
		// the failing merge-group checks are in the reason, and the stage
		// failure routes through the normal CI-failure handling and retro.
		runtime.RecordExecutionPath(stage, "deterministic")
		runtime.RecordStagePuntReason(stage, detResult.Reason)
		log.Printf("#%d: pr-merge refused (PR #%d): %s", item.Number, detResult.PRNumber, detResult.Reason)
		return false, detResult.PRState, false, fmt.Errorf("pr-merge refused: %s", detResult.Reason)
	}
	if detErr == nil && detResult.Path == pmstages.PathMerged {
		runtime.SetMergedPR(detResult.PRNumber)
		if detResult.LandedOnBase && detResult.MergeCommitOID != "" && detResult.PRNumber > 0 {
			// The PR may still read OPEN: verifyPRMerged re-checks this commit
			// against the base before taking the merged path (#3253).
			s.recordLandedQueueMerge(item.Repo, detResult.PRNumber, detResult.MergeCommitOID)
			log.Printf("#%d: PR #%d merge-group commit %s landed on the base while the PR reads OPEN; verification will re-check it (#3253)",
				item.Number, detResult.PRNumber, detResult.MergeCommitOID)
		}
		if detResult.Reason == pmstages.ReasonAlreadyMerged {
			runtime.SetMergeNoOp()
		}
		runtime.RecordExecutionPath(stage, "deterministic")
		log.Printf("#%d: pr-merge deterministic path: %s (PR #%d, %s, %dms)",
			item.Number, detResult.Path, detResult.PRNumber, detResult.Reason, detResult.DurationMs)
		if s.telemetrySvc != nil && s.telemetryEnabled {
			s.emitRunEvent(ctx, runtime, platform.PipelineEvent{
				RunID:       runtime.RunID,
				Visibility:  runtime.RunVisibility(),
				IssueNumber: item.Number,
				EventType:   "stage_deterministic",
				Stage:       string(stage),
				Timestamp:   time.Now(),
				Metadata: map[string]interface{}{
					"path":        string(detResult.Path),
					"pr_number":   detResult.PRNumber,
					"pr_state":    detResult.PRState,
					"reason":      detResult.Reason,
					"duration_ms": detResult.DurationMs,
				},
				SchemaVersion: "1",
			})
		}
		// post-merge-cleanup is a registry phase whose work lives HERE, not in
		// the runner — so the runner deliberately neither claims nor skips it
		// (phaseCaller in prMergePhases) and the owner of the teardown reports
		// it.
		if phases != nil {
			idx, total := pmstages.PhasePosition("pr-merge", "post-merge-cleanup")
			phases.PhaseStart(string(stage), "post-merge-cleanup", idx, total)
		}
		if failure := s.cleanupMergedRemoteBranch(item.Number, stageWS, detResult.HeadRefName); failure != "" {
			runtime.AppendStageOutputTail(stage, failure)
		}
		if phases != nil {
			phases.PhaseComplete(string(stage), "post-merge-cleanup")
		}
		return true, detResult.PRState, false, nil
	}

	runtime.RecordExecutionPath(stage, "llm")
	puntReason := detResult.Reason
	if detErr != nil {
		puntReason = fmt.Sprintf("%s: %v", pmstages.ReasonUnexpected, detErr)
		log.Printf("#%d: pr-merge deterministic path errored — falling through to LLM: %v",
			item.Number, detErr)
	} else {
		log.Printf("#%d: pr-merge deterministic path punted (%s) — falling through to LLM",
			item.Number, detResult.Reason)
	}
	runtime.RecordStagePuntReason(stage, puntReason)
	s.emitStagePunt(ctx, runtime, stage, item.Number, puntReason)
	// Action Center branch-protection producer (ADR 015 §F #6): a punt on a
	// branch-protection / required-check / review block is a human-needed
	// dead-end no LLM retry can clear — surface an unblock card naming the exact
	// blocker. Other punts (CI wait, unexpected) fall through silently.
	if IsBranchProtectionPunt(detResult.Reason) {
		s.raiseBranchProtectionBlock(item.Repo, item.Number, detResult.PRNumber, runtime.RunID, detResult.Reason)
	}
	return false, "", false, nil
}

// prMergeFixMarker is pr-merge-fix-{N}.json: the pr-merge skill writes it
// after pushing a CI fix and ends its session instead of waiting on CI
// (#2504). See skills/_shared/AUTO_FIX_LOOP.md.
type prMergeFixMarker struct {
	Result   string `json:"result"`
	PRNumber int    `json:"pr_number"`
	HeadSHA  string `json:"head_sha"`
	Attempt  int    `json:"attempt"`
}

// prMergeFixMarkerResult is the only marker result the scheduler acts on.
const prMergeFixMarkerResult = "fix-pushed"

// prAutoFixMaxAttempts resolves pr.auto_fix_max_attempts from cfg (nil-safe).
func prAutoFixMaxAttempts(cfg *config.Config) int {
	var pr *config.PRConfig
	if cfg != nil {
		pr = cfg.PR
	}
	return pr.ResolveAutoFixMaxAttempts()
}

// consumePRMergeFixMarker reads and removes the fix-pushed marker. It reports
// false when the marker is absent, unparseable or carries another result.
func consumePRMergeFixMarker(path string) (prMergeFixMarker, bool) {
	var m prMergeFixMarker
	if path == "" {
		return m, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return m, false
	}
	_ = os.Remove(path)
	if json.Unmarshal(data, &m) != nil || m.Result != prMergeFixMarkerResult {
		log.Printf("WARN pr-merge: ignoring malformed fix marker %s", path)
		return prMergeFixMarker{}, false
	}
	return m, true
}

// addStageRunUsage folds a later session's usage into the stage's total so a
// multi-session stage is billed for every session it ran.
func addStageRunUsage(total, next *StageRunResult) *StageRunResult {
	if total == nil {
		return next
	}
	if next == nil {
		return total
	}
	merged := *next
	merged.InputTokens += total.InputTokens
	merged.OutputTokens += total.OutputTokens
	merged.CacheReadTokens += total.CacheReadTokens
	merged.CacheCreationTokens += total.CacheCreationTokens
	merged.CostUsd += total.CostUsd
	return &merged
}

// runPRMergeSkillWithFixHandback runs the pr-merge skill and, each time it
// reports a pushed CI fix (pr-merge-fix-{N}.json), hands the PR back to the
// deterministic runner, which waits for CI and merges or enqueues (#2504).
// A fresh failed-ci-checks punt re-runs the skill while fewer than
// pr.auto_fix_max_attempts sessions have run; every other outcome ends the
// stage. A PR that is only behind its base is updated by the runner, which is
// not a fix attempt; if it still ends behind, the stage fails with that reason
// and not as an exhausted auto-fix (#4362). Without a marker the skill's own
// result stands.
func (s *Scheduler) runPRMergeSkillWithFixHandback(
	ctx context.Context,
	params StageRunParams,
	runtime *state.RuntimeState,
	item types.BoardItem,
	workspaceRoot string,
) (*StageRunResult, error) {
	markerPath := pipelineStatePath(stageWorkspace(runtime, workspaceRoot),
		fmt.Sprintf("pr-merge-fix-%d.json", item.Number))
	if markerPath != "" {
		_ = os.Remove(markerPath) // a marker from an earlier run is not this session's
	}
	maxAttempts := s.prAutoFixMaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = config.DefaultAutoFixMaxAttempts
	}
	fail := func(total *StageRunResult, err error) (*StageRunResult, error) {
		failed := *total
		failed.ExitCode = 1
		failed.ErrorText = err.Error()
		return &failed, err
	}
	var total *StageRunResult
	for attempt := 1; ; attempt++ {
		res, err := s.stageRunner.RunStage(ctx, params)
		total = addStageRunUsage(total, res)
		if err != nil || total == nil || total.ExitCode != 0 {
			return total, err
		}
		marker, ok := consumePRMergeFixMarker(markerPath)
		if !ok {
			return total, nil
		}
		log.Printf("#%d: pr-merge skill pushed fix %d/%d (PR #%d, %s) — handing back to the deterministic path",
			item.Number, attempt, maxAttempts, marker.PRNumber, marker.HeadSHA)
		merged, _, rateLimited, refusal := s.tryDeterministicPRMerge(ctx, state.StagePRMerge, runtime, item, workspaceRoot)
		// The stage needed the LLM; the runner only finished it.
		runtime.RecordExecutionPath(state.StagePRMerge, "llm")
		switch {
		case merged:
			return total, nil
		case s.handbackInterrupted(ctx):
			// #1848: the operator stopped the run (or admission) while the PR
			// waited. That is not an exhausted auto-fix: end the stage
			// Cancelled so the run books operator_stop, keeps its failure
			// budget, and resumes into pr-merge for the still-open PR.
			log.Printf("#%d: pr-merge hand-back for PR #%d interrupted by an operator stop — not a failure",
				item.Number, marker.PRNumber)
			stopped := *total
			stopped.ExitCode = 1
			stopped.Cancelled = true
			stopped.ErrorText = "pr-merge hand-back interrupted by an operator stop"
			return &stopped, nil
		case rateLimited:
			return fail(total, fmt.Errorf("github-quota-low: pr-merge deterministic path rate-limited after auto-fix; deferring until GitHub bucket reset [#3976]"))
		case refusal != nil:
			return fail(total, refusal)
		}
		reason := runtime.StagePuntReason(state.StagePRMerge)
		if pmstages.IsBehindPunt(reason) {
			return fail(total, errors.New(reason))
		}
		if !strings.HasPrefix(reason, pmstages.ReasonFailedChecks) || attempt >= maxAttempts {
			return fail(total, fmt.Errorf("auto-fix-exhausted: %s (after %d of %d fix attempts)", reason, attempt, maxAttempts))
		}
	}
}

// parsePRURL extracts owner, repo, and number from a GitHub PR URL.
// Accepts both web URLs ("https://github.com/OWNER/REPO/pull/NUMBER") and
// API URLs ("https://api.github.com/repos/OWNER/REPO/pulls/NUMBER").
func parsePRURL(prURL string) (owner, repo string, number int, err error) {
	trimmed := strings.TrimSuffix(strings.TrimSpace(prURL), "/")
	parts := strings.Split(trimmed, "/")
	// Web URL  : [..., OWNER, REPO, "pull",  NUMBER] — number is parts[N-1], repo parts[N-3], owner parts[N-4]
	// API URL  : [..., OWNER, REPO, "pulls", NUMBER] — same offsets, different separator keyword.
	if len(parts) < 4 {
		return "", "", 0, fmt.Errorf("too few path segments")
	}
	last := parts[len(parts)-1]
	n, convErr := strconv.Atoi(last)
	if convErr != nil {
		return "", "", 0, fmt.Errorf("trailing segment %q is not a number", last)
	}
	sep := parts[len(parts)-2]
	if sep != "pull" && sep != "pulls" {
		return "", "", 0, fmt.Errorf("expected pull/pulls segment, got %q", sep)
	}
	if len(parts) < 4 {
		return "", "", 0, fmt.Errorf("missing owner/repo segments")
	}
	return parts[len(parts)-4], parts[len(parts)-3], n, nil
}

// tryDeterministicPRCreate runs the deterministic-first hook for the pr-create
// stage (Issue #3265). When the runner reports `created`, it records
// execution_path="deterministic" on the runtime, emits a telemetry event,
// captures the PR URL on the runtime so verifyPRMerged can re-use it, and
// returns true so the caller skips s.stageRunner.RunStage. Otherwise it
// records execution_path="llm" and returns (false, false) so the LLM path runs
// as today. Always returns (false, false) for non-pr-create stages or when the
// runner is unset.
//
// The second return value (rateLimited) is true when the punt was caused by a
// GitHub rate limit (the runner wraps the in-process client error, so we
// substring-match the rate-limit signal in the reason). As with pr-merge, the
// caller must defer rather than run the LLM path on a rate-limit punt. #3976.
//
// The third return value is non-nil when the run must end here, with neither a
// PR nor the LLM path: a branch with no diff against its base (#2941). It
// carries the terminal text settleNoDiffRun chose.
func (s *Scheduler) tryDeterministicPRCreate(
	ctx context.Context,
	stage state.PipelineStage,
	runtime *state.RuntimeState,
	item types.BoardItem,
	workspaceRoot string,
) (bool, bool, error) {
	if stage != state.StagePRCreate || s.prCreateRunner == nil {
		return false, false, nil
	}

	// Read stage context from the directory the run's stages actually executed
	// in — the isolated worktree when one exists, else workspaceRoot (#275). The
	// deterministic runner projects issue/dev/validate context from
	// `<workdir>/.nightgauge/pipeline/*-{N}.json`, and on worktree-isolated runs
	// (`pipeline.worktree_base` set) those files live ONLY in the worktree, never
	// in the canonical root — they are gitignored per-worktree local state. Passing
	// the bare workspaceRoot made DecideCreate see HasDev=false and punt
	// `missing-dev-context` on EVERY worktree-mode run (the dogfood workspace was 0-for-N),
	// forcing the expensive LLM fallback. stageWorkspace mirrors what the LLM path
	// (line ~2874) and the post-condition gates already use for the same reason.
	stageWS := stageWorkspace(runtime, workspaceRoot)
	// #1247 — see tryDeterministicPRMerge.
	phases := s.newDeterministicPhaseReporter(runtime, item.Repo, item.Number)
	// #1968: tell the runner which stages this run's route skipped, so a
	// route-skipped feature-validate is treated as satisfied rather than as a
	// missing-validate-context punt.
	detCtx := pmstages.WithRouteSkippedStages(pmstages.WithPhaseReporter(ctx, phases), routeSkippedStageNames(runtime))
	detResult, detErr := s.prCreateRunner.Run(detCtx, item.Number, item.Repo, stageWS)
	// The commit owner (#1179) runs inside the runner, before its create/punt
	// decision, so its outcome is reported on EVERY path — including the punt
	// that the trivial route takes when routing skipped feature-validate.
	if detResult.CommitReason != "" {
		log.Printf("#%d: pr-create commit owner: %s%s",
			item.Number, detResult.CommitReason, commitSHASuffix(detResult.CommitSHA))
	}
	if detErr == nil && detResult.Path == pmstages.CreatePathPunt && ReasonIndicatesRateLimit(detResult.Reason) {
		// Rate-limit punt → defer, do NOT run the LLM path (#3976). Leave
		// execution_path unset; the post-cooldown retry records it accurately.
		log.Printf("#%d: pr-create deterministic path rate-limited (%s) — deferring (no LLM fallback) until GitHub bucket resets [#3976]",
			item.Number, detResult.Reason)
		return false, true, nil
	}
	if detErr == nil && detResult.Path == pmstages.CreatePathPunt && detResult.Reason == pmstages.ReasonNoDiffAgainstBase {
		// The LLM path would open the empty PR the deterministic path just
		// declined (#2942), so the run ends here with the criteria settled.
		runtime.RecordExecutionPath(stage, "deterministic")
		runtime.RecordStagePuntReason(stage, detResult.Reason)
		return false, false, s.settleNoDiffRun(ctx, runtime.PartialRerunScope(), item, detResult)
	}
	if detErr == nil && detResult.Path == pmstages.CreatePathBlocked {
		// #3419: a security_scan stop survived the deterministic rescan. The
		// stage ends here: re-rendering the pr-create skill would only repeat
		// the stop the rescan just confirmed.
		runtime.RecordExecutionPath(stage, "deterministic")
		runtime.RecordStagePuntReason(stage, detResult.Reason)
		msg := fmt.Sprintf("[pr-create-gate-stop] security_scan: %s", detResult.Detail)
		log.Printf("#%d: pr-create deterministic path blocked: %s", item.Number, msg)
		return false, false, errors.New(msg)
	}
	if detErr == nil && detResult.Path == pmstages.CreatePathCreated {
		runtime.RecordExecutionPath(stage, "deterministic")
		if detResult.PRURL != "" {
			runtime.SetPRURL(detResult.PRURL)
		}
		log.Printf("#%d: pr-create deterministic path: %s (PR #%d, %s, %dms)",
			item.Number, detResult.Path, detResult.PRNumber, detResult.Reason, detResult.DurationMs)
		if s.telemetrySvc != nil && s.telemetryEnabled {
			s.emitRunEvent(ctx, runtime, platform.PipelineEvent{
				RunID:       runtime.RunID,
				Visibility:  runtime.RunVisibility(),
				IssueNumber: item.Number,
				EventType:   "stage_deterministic",
				Stage:       string(stage),
				Timestamp:   time.Now(),
				Metadata: map[string]interface{}{
					"path":         string(detResult.Path),
					"pr_number":    detResult.PRNumber,
					"pr_url":       detResult.PRURL,
					"reason":       detResult.Reason,
					"duration_ms":  detResult.DurationMs,
					"commit_owner": detResult.CommitReason,
					"commit_sha":   detResult.CommitSHA,
					"commit_made":  detResult.CommitPerformed,
				},
				SchemaVersion: "1",
			})
		}
		return true, false, nil
	}

	runtime.RecordExecutionPath(stage, "llm")
	puntReason := detResult.Reason
	if detErr != nil {
		puntReason = fmt.Sprintf("%s: %v", pmstages.ReasonUnexpected, detErr)
		log.Printf("#%d: pr-create deterministic path errored — falling through to LLM: %v",
			item.Number, detErr)
	} else {
		if detResult.Detail != "" {
			log.Printf("#%d: pr-create deterministic path punted (%s: %s) — falling through to LLM",
				item.Number, detResult.Reason, detResult.Detail)
		} else {
			log.Printf("#%d: pr-create deterministic path punted (%s) — falling through to LLM",
				item.Number, detResult.Reason)
		}
	}
	runtime.RecordStagePuntReason(stage, puntReason)
	s.emitStagePunt(ctx, runtime, stage, item.Number, puntReason)
	return false, false, nil
}

// settleNoDiffRun ends a pr-create whose branch is level with its base
// (#2941). It comments the criteria on the issue and closes it when every one
// is met and its Delivery order does not say refs (#3510); otherwise the
// comment names what is unmet and the returned text
// parks the issue, which the autonomous scheduler moves to Backlog so it
// cannot loop through Ready. A comment or close that fails leaves the issue
// open and parked: closing on an unrecorded verdict is the worse error. A
// parked partial re-run returns a partialNoOpSettlementError (#3487): this only
// names the ending, and the run loop books it where the run returns.
func (s *Scheduler) settleNoDiffRun(ctx context.Context, scope *state.PartialRerun, item types.BoardItem, res pmstages.PRCreateResult) error {
	var commenter NoDiffCommenter
	if s.client != nil {
		commenter = gh.NewIssueService(s.client)
	}
	var closer NoDiffCloser
	if s.issueSvc != nil {
		closer = s.issueSvc
	}
	// The issue body is read only when every criterion is met, to check its
	// Delivery order; no issue service leaves it unread, which holds (#3510).
	var issueBody func(context.Context) (string, error)
	if s.issueSvc != nil {
		owner, name := splitRepo(item.Repo)
		issueBody = IssueBodyReader(s.issueSvc, owner, name, item.Number)
	}
	detail, closed := SettleNoDiff(ctx, commenter, closer, item.NodeID, issueBody, item.Number, res)
	log.Printf("#%d: pr-create deterministic path: %s", item.Number, detail)
	if !closed && scope != nil {
		return partialNoOpSettlementError{detail: detail}
	}
	return errors.New(detail)
}

// commitSHASuffix renders " (<sha>)" for a non-empty commit SHA, so the
// commit-owner log line reads the same whether or not the SHA was resolvable.
func commitSHASuffix(sha string) string {
	if sha == "" {
		return ""
	}
	return " (" + sha + ")"
}

// emitStagePunt emits the stage_punt telemetry event recording that a
// deterministic-first hook declined and the LLM path ran instead (Issue #297).
// The companion of the stage_deterministic event: together they make the
// execution-path decision observable on BOTH outcomes, so dashboards can
// distinguish "deterministic won" from "punted to LLM because <reason>" without
// scraping session logs. No-op when telemetry is disabled.
func (s *Scheduler) emitStagePunt(ctx context.Context, runtime *state.RuntimeState, stage state.PipelineStage, issueNumber int, reason string) {
	if s.telemetrySvc == nil || !s.telemetryEnabled {
		return
	}
	s.emitRunEvent(ctx, runtime, platform.PipelineEvent{
		RunID:       runtime.RunID,
		Visibility:  runtime.RunVisibility(),
		IssueNumber: issueNumber,
		EventType:   "stage_punt",
		Stage:       string(stage),
		Timestamp:   time.Now(),
		Metadata: map[string]interface{}{
			"execution_path": "llm",
			"reason":         reason,
		},
		SchemaVersion: "1",
	})
}

// ReasonIndicatesRateLimit reports whether a deterministic PR-stage punt reason
// carries a GitHub rate-limit signal. pr-merge sets the canonical
// pmstages.ReasonRateLimited (matched exactly by the caller); pr-create surfaces
// it inside a create/push-failed reason wrapping the underlying client error, so
// we substring-match the same signals internal/github keys on. Issue #3976.
// Exported so the `pr-stage` CLI verb (#300) computes the rate_limited flag with
// the exact same rule the scheduler uses to decide defer-vs-LLM-fallthrough.
func ReasonIndicatesRateLimit(reason string) bool {
	r := strings.ToLower(reason)
	return strings.Contains(r, "rate-limited") ||
		strings.Contains(r, "rate limit") ||
		strings.Contains(r, "secondary rate") ||
		strings.Contains(r, "abuse detection") ||
		strings.Contains(r, "too many requests") ||
		strings.Contains(r, "429")
}

// NewDefaultPRCreateRunner builds a production pr-create runner wired with the
// given GitHub client. When `client` is nil (test scheduler path) the runner is
// constructed without GitHub clients, so every Run punts and the LLM path runs
// as today. Exported so the `pr-stage` CLI verb (#300) can construct the SAME
// deterministic runner the scheduler uses — the TS HeadlessOrchestrator invokes
// that verb for its deterministic-first pr-create path instead of maintaining a
// second, divergent create implementation.
func NewDefaultPRCreateRunner(client *gh.Client) pmstages.PRCreateRunner {
	r := pmstages.NewDeterministicPRCreateRunner()
	if client != nil {
		r = r.WithPRCreateClient(&schedulerPRCreateAdapter{client: client, prSvc: gh.NewPRService(client)}).
			WithGitClient(pmstages.NewExecGitClient())
	}
	return r
}

// schedulerPRCreateAdapter bridges internal/github.PRService into the
// stages.prCreateClient interface so the deterministic runner can call
// CreatePR / ListOpenPRsForBranch / GetRepoID without importing
// internal/github (which would create a cycle through pkg/types).
type schedulerPRCreateAdapter struct {
	client *gh.Client
	prSvc  *gh.PRService
}

func (a *schedulerPRCreateAdapter) GetRepoID(ctx context.Context, owner, repo string) (string, error) {
	return a.client.GetRepositoryID(ctx, owner, repo)
}

func (a *schedulerPRCreateAdapter) CreatePR(ctx context.Context, repoID, title, body, head, base string) (*pmstages.CreatedPR, error) {
	pr, err := a.prSvc.CreatePR(ctx, repoID, title, body, head, base)
	if err != nil {
		return nil, err
	}
	return &pmstages.CreatedPR{Number: pr.Number, URL: pr.URL, NodeID: pr.NodeID}, nil
}

func (a *schedulerPRCreateAdapter) ListOpenPRsForBranch(ctx context.Context, owner, repo, head string) ([]pmstages.CreatedPR, error) {
	prs, err := a.prSvc.ListPRs(ctx, owner, repo, "OPEN", head)
	if err != nil {
		return nil, err
	}
	out := make([]pmstages.CreatedPR, 0, len(prs))
	for _, pr := range prs {
		out = append(out, pmstages.CreatedPR{Number: pr.Number, URL: pr.URL, NodeID: pr.NodeID})
	}
	return out, nil
}

// recoveredExitDefersToGate reports whether a stage's non-zero exit is handed
// to its post-condition gate instead of failing the stage (#2168): the runner
// returned no error, the adapter marked the exit recoverable (every error it
// saw was one the session recovered from), the stage was not cancelled, and
// the stage has a gate to decide. Without a gate the exit code stands.
func recoveredExitDefersToGate(err error, exitCode int, result *StageRunResult, gate gates.StageGate) bool {
	return err == nil && exitCode != 0 && result != nil && result.RecoverableExit && !result.Cancelled && gate != nil
}

// completionLogModel is the model the stage-complete log line names: "none"
// when a deterministic runner did the work, since no model ran.
func completionLogModel(model, source string) string {
	if source == "deterministic" {
		return "none"
	}
	return model
}

// describeShippedBranchCleanup states what the shipped-run branch cleanup
// observed and did (#1901). It never claims a copy survived that was not seen,
// nor that a copy is "the only one" unless the other was observed gone.
func describeShippedBranchCleanup(branch string, res execution.ShippedBranchCleanup) string {
	switch {
	case res.AlreadyGone():
		return fmt.Sprintf("feature branch %s already gone locally and on origin — nothing to clean up", branch)
	case res.Declined:
		return fmt.Sprintf("feature branch %s kept (%s) — the merged-content gate declined; "+
			"see the branch cleanup line above", branch, strings.Join(res.Survivors(), " and "))
	}
	survivors := res.Survivors()
	if len(survivors) == 0 {
		return fmt.Sprintf("cleaned up feature branch %s", branch)
	}
	return fmt.Sprintf("feature branch %s only partly cleaned up — still present: %s; "+
		"see the branch cleanup line above", branch, strings.Join(survivors, " and "))
}

// preserveBranchForkedRun pins a branch_forked run's local tip at
// refs/nightgauge/stranded/<issue> and raises the branch-forked card naming
// it (#2699). evidence is the pre-flight's comparison; on the push-time path
// it is empty and the card falls back to the stage error.
func (s *Scheduler) preserveBranchForkedRun(ctx context.Context, item types.BoardItem,
	runtime *state.RuntimeState, workspaceRoot string, evidence BranchFork) {
	branch := evidence.Branch
	if branch == "" {
		branch = resolveFeatureBranch(runtime, workspaceRoot, item.Number)
	}
	if branch == "" {
		log.Printf("#%d: branch_forked run has no resolvable branch — nothing to preserve", item.Number)
		return
	}
	if evidence.Detail == "" {
		snap := runtime.Snapshot()
		evidence = BranchFork{State: ForkStateForked, Branch: branch,
			Detail: snap.StageErrors[string(snap.Stage)]}
		if evidence.Detail == "" {
			evidence.Detail = "push rejected as non-fast-forward"
		}
	}
	ref, sha, err := PreserveStrandedTip(ctx, workspaceRoot, item.Number, branch)
	if err != nil {
		log.Printf("#%d: could not pin stranded tip of %s: %v", item.Number, branch, err)
	} else {
		log.Printf("#%d: stranded tip of %s preserved at %s = %s", item.Number, branch, ref, sha)
	}
	if evidence.LocalSHA == "" {
		evidence.LocalSHA = sha
	}
	s.raiseBranchForked(item.Repo, item.Number, runtime.RunID, branch, evidence, ref, sha)
}

// logResolvedSkillPath records which SKILL.md a stage runs (#2718), so the
// skills tree in use is read from the log instead of inferred from
// NIGHTGAUGE_SKILL_DIR.
func logResolvedSkillPath(issue int, stage state.PipelineStage, skillPath string) {
	log.Printf("#%d: stage %s skill_path=%s", issue, stage, skillPath)
}

// bookHostSleptStage reports whether the failed stage that started at
// startedAt lost more than HostSleepThreshold to host sleep and its failure
// kind is one host sleep explains (#3136). When it did, the stage error is
// replaced with HostSleptStageError, the marker every downstream classifier
// reads as host_slept, and the original failure text is logged.
func (s *Scheduler) bookHostSleptStage(issue int, stage state.PipelineStage, runtime *state.RuntimeState,
	startedAt time.Time, kind, failText string) bool {
	now := time.Now()
	slept := measureHostSleep(startedAt, now)
	if ReclassifyForHostSleep(kind, slept) != TerminalKindHostSlept {
		return false
	}
	wall := now.Round(0).Sub(startedAt.Round(0))
	if wall < slept {
		wall = slept
	}
	runtime.SetStageHostSleptError(stage, HostSleptStageError(string(stage), wall, slept))
	log.Printf("#%d: stage %s failed after the host slept %s — booked host_slept, no retry in this run, no escalation (was %q: %s)",
		issue, stage, formatSleep(slept), kind, failText)
	return true
}

// maxNPAGateDetail bounds the evidence appended to a not_pipeline_actionable
// gate failure, so the run's error text stays a one-line record.
const maxNPAGateDetail = 600

// gateFailureError builds the run error for a failed post-stage gate. A
// not_pipeline_actionable verdict carries its evidence (the planner's
// approach, #3354) after the reason: that text becomes the failure detail the
// autonomous scheduler records and puts on the operator's card. The reason
// stays first so ClassifyTerminalKind still matches its marker. A
// needs_decomposition verdict carries its key=value evidence the same way
// (#3684): the autonomous action reads the counts and sizes from it.
func gateFailureError(gateRes gates.GateResult) error {
	if (gateRes.TerminalKind == gates.TerminalKindNotPipelineActionable ||
		gateRes.TerminalKind == gates.TerminalKindNeedsDecomposition) && len(gateRes.Evidence) > 0 {
		ev := strings.Join(gateRes.Evidence, "; ")
		if len(ev) > maxNPAGateDetail {
			ev = ev[:maxNPAGateDetail] + "…"
		}
		return fmt.Errorf("stage gate failed: %s; %s", gateRes.Reason, ev)
	}
	return fmt.Errorf("stage gate failed: %s", gateRes.Reason)
}

// preflightProvider names the provider the run is dispatched to, for its
// pre-flight estimate (#4144): a remote request's adapter pin (#1656) outranks
// the run's default adapter, the same precedence the stage loop applies.
func (s *Scheduler) preflightProvider(runtime *state.RuntimeState) string {
	if adapter, _ := runtime.RequestedPin(); adapter != "" {
		return models.ProviderForAdapter(adapter)
	}
	if s.runDefaultAdapter != nil {
		return models.ProviderForAdapter(s.runDefaultAdapter.Name())
	}
	return ""
}
