package state

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nightgauge/nightgauge/internal/diagnostics"
	"github.com/nightgauge/nightgauge/internal/history"
	"github.com/nightgauge/nightgauge/internal/intelligence/actualsize"
)

// v2RunBodyMax bounds V2RunRecord.Body (#183) — matches the platform's
// telemetry issueBody `.max(8192)` so a body already capped at pickup is never
// re-expanded past the wire ceiling, and any caller-supplied body is clipped
// before it lands in the JSONL history.
const v2RunBodyMax = 8192

// TerminalFailureDetailMax bounds V2RunRecord.TerminalFailureDetail in runes.
// The detail is TAIL-truncated (clipHistoryRunesTail): wrappers and stack
// frames prefix an error, the cause sits at its end.
const TerminalFailureDetailMax = 2048

// clipHistoryRunes truncates s to at most n runes (rune-safe — never splits a
// multi-byte character), returning s unchanged when it already fits.
func clipHistoryRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// clipHistoryRunesTail keeps the LAST n runes of s.
func clipHistoryRunesTail(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// V2RunRecord matches the TypeScript ExecutionHistoryRunRecordV2 / V3 Zod
// schemas exactly. Written to daily YYYY-MM-DD.jsonl files that the VSCode
// dashboard reads.
//
// SchemaVersion is "2" for normal runs and "3" when terminal failure
// preservation fields (TerminalFailureKind, per-stage LastOutputLines) are
// populated (Issue #3001). The TS reader uses a Zod union (V1 ∪ V2 ∪ V3) so
// older daily JSONLs remain valid without migration (ADR-002).
type V2RunRecord struct {
	SchemaVersion string `json:"schema_version"`
	RecordType    string `json:"record_type"`
	IssueNumber   int    `json:"issue_number"`
	// RunID is the UUID v7 join key threading this record to its run's
	// lifecycle trace, exit records, and platform telemetry (#179 / ADR 013).
	// Additive `omitempty`: records written before trace capture omit it, and
	// the TS reader's non-strict z.object() strips it for older readers.
	RunID string `json:"run_id,omitempty"`
	// RequestedAdapter and RequestedModel are a remote run request's pin
	// (#1656, ADR-022 § 2), next to the stages' served adapter and
	// model_selection, so a hop away from the request is visible. Local
	// record only: the platform mapper does not send them.
	RequestedAdapter string `json:"requested_adapter,omitempty"`
	RequestedModel   string `json:"requested_model,omitempty"`
	// Visibility is who reads the run on the hosted service (#2400):
	// "private" when the member who started it chose private, omitted for
	// team. Both telemetry mappers (Go and the extension's uploader) send it
	// on the completion record, so a private run's record never reaches the
	// service without it.
	Visibility string `json:"visibility,omitempty"`
	// Repo is the "owner/name" this run belongs to. Required by the platform's
	// strict ExecutionHistoryRunRecordV4 telemetry contract — without it the
	// VSCode uploader cannot map a run to a repo and the dashboard run list
	// (pipeline_runs) cannot be populated for multi-repo workspaces, where one
	// history file holds runs from several repos. Additive: the local TS reader
	// uses non-strict z.object() (unknown keys are stripped), so older readers
	// ignore it. omitempty keeps it absent on records with no resolved repo.
	Repo  string `json:"repo,omitempty"`
	Title string `json:"title"`
	// Body is the GitHub issue body captured at pickup (#183), a bounded excerpt.
	// Additive `omitempty` — records written before capture omit it, and the TS
	// reader's non-strict z.object() strips it for older readers. Emitted on the
	// telemetry wire as `issueBody` so the dashboard run-detail page can show the
	// issue context without leaving the dashboard.
	Body string `json:"body,omitempty"`
	// Branch is the feature branch the run executed on, or "" when no branch
	// could be determined from any source (#397). NO omitempty, deliberately:
	// the on-disk contract is key-ALWAYS-present, and "" is a load-bearing
	// value meaning "undetermined". An omitted key means something else
	// entirely — a record that predates #397, comes from a foreign producer,
	// or violates this contract — and omitempty would conflate the two.
	//
	// The reason is the bytes, not any one reader. Both TypeScript readers now
	// tolerate BOTH shapes (#397: the V1/V2/V3 schemas in
	// schemas/executionHistory.ts normalize an absent key via .default(""),
	// and DashboardState.importParsedRunRecord coerces a non-string with a
	// typeof check) — which is exactly why the WRITER has to keep the two
	// shapes distinct. So do every non-zod consumer: jq, a human reading the
	// JSONL, the index surface, and the byte-verbatim fixtures under
	// packages/nightgauge/tests/fixtures/undetermined-branch/.
	//
	// A non-empty value is evidence of a branch that actually resolved —
	// nothing fabricates one — for records written from #397 onward. Records
	// written earlier may carry a synthetic `feat/{IssueNumber}` for a run that
	// resolved nothing, and cannot be distinguished after the fact.
	Branch        string   `json:"branch"`
	BaseBranch    string   `json:"base_branch"`
	ExecutionMode string   `json:"execution_mode"`
	StartedAt     string   `json:"started_at"`
	CompletedAt   string   `json:"completed_at"`
	TotalDuration int64    `json:"total_duration_ms"`
	Outcome       string   `json:"outcome"`
	Labels        []string `json:"labels,omitempty"`
	Size          *string  `json:"size"`
	// SizeSource names where Size came from: "label" (the issue's board Size
	// field or a size:* label), "planner" (the run's own
	// planning-{N}.json complexity_assessment) or "estimator"
	// (complexity.Estimator over the issue metadata). Absent when Size is
	// absent, and on records written before #1515.
	//
	// Size is the join key the pre-flight cost estimator matches history on
	// (#112). It used to be read from the label ALONE, and most issues in this
	// workspace carry no size label — so most records were unusable as
	// calibration input while the run's own plan had assessed a size and
	// written it to disk. Recording the source is what keeps the three
	// populations distinguishable now that they share one field.
	SizeSource string `json:"size_source,omitempty"`
	// PlannerSize is the size the feature-planning stage assessed, recorded
	// whenever the planner assessed one — INCLUDING when a label won.
	//
	// A label that disagrees with the planner is the most informative row
	// there is: it is the router's input being wrong, measurably. Nothing
	// relabels on a disagreement (the label is the human's), so the only way
	// the disagreement survives is for both halves to be written down.
	PlannerSize string                   `json:"planner_size,omitempty"`
	Type        *string                  `json:"type"`
	Priority    *string                  `json:"priority,omitempty"`
	Stages      map[string]V2StageDetail `json:"stages"`
	// HandoffEvents lists every dispatch that started a new session lineage
	// and so paid a cold prompt cache (#55), with its estimated cost.
	HandoffEvents []HandoffEvent `json:"handoff_events,omitempty"`
	// PlannedFiles is planning-<N>.json's files_to_create then
	// files_to_modify, captured when the record is built (#3081). Plan
	// fidelity reads it after the planning context has been pruned.
	PlannedFiles []string `json:"planned_files,omitempty"`
	// Backtracks are the run's backward stage transitions (#3081).
	Backtracks []BacktrackEvent `json:"backtracks,omitempty"`
	Tokens     V2Tokens         `json:"tokens"`
	// Reviews is one entry per reviewer process the run started. What they
	// cost is in no other field: Tokens holds the stages' own spend.
	Reviews     []ReviewUsage `json:"reviews,omitempty"`
	OutcomeType string        `json:"outcome_type,omitempty"`
	Files       V2Files       `json:"files"`
	Routing     V2Routing     `json:"routing"`
	// BudgetEstimate is the pre-flight projection this run was dispatched
	// against, persisted so accuracy can be measured from the corpus (#1213).
	//
	// It lived only in the pipeline STATE's pipeline_meta, which is per-run
	// ephemeral and gone once the run ends — so "is the estimate getting
	// better?" was a question nothing on disk could answer, and the estimate's
	// 4.4x miss was noticed by reading Slack messages instead.
	BudgetEstimate    *V2BudgetEstimate  `json:"budget_estimate,omitempty"`
	IsRecovery        bool               `json:"is_recovery,omitempty"`
	GateResults       []GateResult       `json:"gate_results,omitempty"`
	OutcomePrediction *OutcomePrediction `json:"outcome_prediction,omitempty"`
	// ActualLinesChanged is captured before pr-merge and is absent when the run
	// never reached pr-create. It is the non-circular source for
	// OutcomePrediction.ActualSize (#369).
	ActualLinesChanged *int `json:"actual_lines_changed,omitempty"`
	// TerminalFailureKind names what aborted the run (Issue #3001 / V3 only).
	// Absent for successful runs. One of: stall_kill, budget_exceeded,
	// validation_error, subagent_crash, orchestrator_crash. Independent of
	// per-stage failure_category (which buckets failures by responsibility).
	TerminalFailureKind string `json:"terminal_failure_kind,omitempty"`
	// TerminalFailureDetail is the failure text behind TerminalFailureKind
	// (#1329): the failed stage's error, or — for a failure that never started
	// a stage — the raw text the dispatcher forwarded. Bounded to
	// TerminalFailureDetailMax runes, tail-truncated. Absent on success. This
	// is the field that makes a `subagent_crash` (the generic "matched no
	// classifier" fallback) readable without the output channel.
	TerminalFailureDetail string `json:"terminal_failure_detail,omitempty"`
	// FailureStage names the stage a failed run failed at (#1848). Set on
	// every failed record by orchestrator.EnsureFailureAttribution, so a run is
	// never booked failed without saying where. Absent on any other outcome.
	FailureStage string `json:"failure_stage,omitempty"`
	// RecoveryEvents records each Recovery Dialog interaction during a run
	// (Issue #3239). Empty/omitted on runs that did not surface recovery.
	// Additive — schema_version is not bumped.
	RecoveryEvents []RecoveryEvent `json:"recovery_events,omitempty"`
	// PerformanceMode is the dominant mode for this run (Issue #3218).
	// Derived from per-stage modes: most common non-empty value. Matches the
	// HistoryIndexEntry.performance_mode written to index.json.
	PerformanceMode string `json:"performance_mode,omitempty"`
	// AttemptsUntilSuccess is the canonical "how many tries until green" metric
	// (Issue #4172): 1 (the first attempt) + stage retries + model escalations +
	// extra Ralph iterations (iterations beyond the first, summed across stages).
	// Additive `omitempty` — records emitted before #4172 omit it; readers default
	// to 0 (unknown). Computed by ComputeAttemptsUntilSuccess. Local-only for now;
	// the platform/shared-types mirror is coordinated with S8 (#1158).
	AttemptsUntilSuccess int `json:"attempts_until_success,omitempty"`
	// QualityScore is the normalized 0–100 composite score from the model-eval
	// grading engine (Issue #4173), when this run was graded. Absent for ordinary
	// (ungraded) pipeline runs. Additive `omitempty`.
	QualityScore *float64 `json:"quality_score,omitempty"`
	// ToolCalls is the run's aggregated per-tool call log (every tool_use/
	// tool_result pair observed across all stages), forwarded from the TS
	// SkillRunner via pipeline.stageResult and accumulated in RuntimeState.
	// Issue #144 — restores tool-call visibility lost when the second
	// (non-authoritative) TS-side history writer was removed in #143.
	ToolCalls  []diagnostics.ToolCallRecord `json:"tool_calls,omitempty"`
	RecordedAt string                       `json:"recorded_at"`
}

// RecoveryEvent is one Recovery Dialog interaction. Issue #3239.
// Fields mirror the TypeScript telemetry shape so JSONL records correlate
// with VS Code-side audit logs.
type RecoveryEvent struct {
	IssueNumber int    `json:"issue_number"`
	ErrorKind   string `json:"error_kind"`
	Action      string `json:"action"`
	DurationMs  int64  `json:"duration_ms"`
	At          string `json:"at"`
}

// V2PhaseDetail is one phase of one stage, as recorded in the durable run
// record (#1055). A projection of state.PhaseRecord: the stage is implied by
// the map key it hangs under, so it is not repeated here.
type V2PhaseDetail struct {
	Name  string `json:"name"`
	Index int    `json:"index"`
	Total int    `json:"total,omitempty"`
	// Status carries the full vocabulary, "skipped" and "abandoned" included.
	// A phase that did not run must be distinguishable from one that was never
	// recorded, or an index gap reads identically to a silent drop.
	Status      string `json:"status"`
	StartedAt   string `json:"started_at,omitempty"`
	CompletedAt string `json:"completed_at,omitempty"`
	DurationMs  int64  `json:"duration_ms,omitempty"`
}

// V2StageDetail matches HistoryStageDetailSchema.
type V2StageDetail struct {
	Status         string         `json:"status"`
	StartedAt      string         `json:"started_at,omitempty"`
	CompletedAt    string         `json:"completed_at,omitempty"`
	DurationMs     int64          `json:"duration_ms,omitempty"`
	Error          string         `json:"error,omitempty"`
	ExecutionMode  string         `json:"execution_mode,omitempty"`
	ModelSelection *V2ModelSelect `json:"model_selection,omitempty"`
	// ModelEffort and ModelReasoning record the effort/reasoning provenance the
	// stage ran under (Issue #4172), so eval and routing analysis can attribute
	// outcomes to a {model × effort × reasoning} cell. Additive `omitempty`;
	// absent when the pipeline did not thread effort/reasoning into the record.
	ModelEffort    string `json:"model_effort,omitempty"`
	ModelReasoning string `json:"model_reasoning,omitempty"`
	// AttemptsUntilSuccess is the per-stage tries-until-green count (Issue #4172):
	// max(1, Ralph iterations) for this stage. Additive `omitempty`.
	AttemptsUntilSuccess int `json:"attempts_until_success,omitempty"`
	// GateResults records the per-stage post-condition gate outcomes (Issue
	// #3266). One entry per gate that ran for this stage — typically one,
	// since stages have a single registered gate. Additive `omitempty`:
	// records emitted before #3266 omit the field; readers default to nil.
	// This is distinct from V2RunRecord.GateResults (quality gates: build /
	// lint / unit-tests / type-check) — see GateResult vs StageGateResult.
	GateResults []StageGateResult `json:"gate_results,omitempty"`
	// Phases is the per-stage phase record (#1055). Phase telemetry existed
	// only in the transient runtime snapshot: this struct had no phase field
	// and the builder never read snap.PhaseHistory, so every phase-level
	// observation -- which phases ran, in what order, which were skipped,
	// which never completed -- was discarded when the run ended. No ADR
	// excluded it; it was simply never plumbed through.
	//
	// That absence is what let a phase sit "running" past the end of its stage
	// without anyone noticing, and it is why diagnosing a phase-level defect
	// required a human watching the GUI live.
	//
	// Additive `omitempty`: records written before this omit the field and
	// readers default to nil.
	Phases []V2PhaseDetail `json:"phases,omitempty"`
	// EndpointFailover is every move of this stage's OpenCode dispatch from
	// one declared endpoint to another serving the same model id (#1679), as
	// [from, to] endpoint ids in order. Absent when the stage never moved.
	EndpointFailover [][2]string `json:"endpoint_failover,omitempty"`
	// LastOutputLines is the tail of subagent stdout/stderr captured at
	// terminal failure (Issue #3001). Bounded by the runtime ring buffer
	// (≤200 lines × ≤1KB/line ≈ 200KB). Only populated for the stage that
	// failed terminally; absent on success or non-failed stages.
	LastOutputLines string `json:"last_output_lines,omitempty"`
	// FailureCategory is the per-stage classification used by reliability
	// scoring (e.g., `stall-killed-after-retry` from Issue #3005). Free-string
	// at the schema level; the SDK classifier in
	// `packages/nightgauge-sdk/src/analysis/health/failureClassifier.ts`
	// maps known values to weight buckets. Absent on success or for
	// uncategorized failures.
	FailureCategory string `json:"failure_category,omitempty"`
	// PerformanceMode is the performance mode active when the stage began
	// (Issue #3215). One of "efficiency" | "elevated" | "maximum". Captured
	// per-stage because the user can toggle the mode mid-run; the run-level
	// performance_mode field is insufficient for calibration bucketing.
	// Absent on records emitted before #3215 — readers must treat the absence
	// as mode-unknown.
	PerformanceMode string `json:"performance_mode,omitempty"`
	// ExecutionPath records whether this stage ran via the deterministic Go
	// path or the LLM skill path (Issue #3264). One of "deterministic" | "llm".
	// It names what actually consumed resources, so cost attribution derived
	// from it is correct: "deterministic" means the skill was skipped and the
	// stage cost nothing in tokens. A stage where the skill ran and a
	// deterministic fallback later rescued it is "llm" with a
	// "deterministic-recovery: …" PuntReason — it cost full LLM price (#122).
	// Set on records emitted ≥ PR #3264; absent on older records — readers
	// must treat absence as `unknown` rather than defaulting to a value. The
	// deterministic-first pr-merge runner is the first producer of this field;
	// future stages (pr-create has been suggested in epic #3261) can adopt it
	// without schema growth.
	ExecutionPath string `json:"execution_path,omitempty"`
	// PuntReason is the machine-readable reason this stage did not take the
	// plain deterministic-success path (Issue #297). Only set alongside
	// ExecutionPath=="llm", in either of two shapes:
	//
	//   - punt — the deterministic hook ran first and declined, so the skill
	//     ran (e.g. "missing-dev-context", "dirty-merge-state: BLOCKED",
	//     "ci-wait-timeout").
	//   - "deterministic-recovery: …" — the skill ran first and its
	//     post-condition gate failed, and the deterministic fallback then
	//     completed the work. The stage still cost full LLM price, so it is
	//     ExecutionPath=="llm"; recording it as "deterministic" booked LLM
	//     spend as a deterministic saving (#122).
	//
	// Absent on deterministic successes, on LLM-only stages with no
	// deterministic hook, and on records emitted before #297. Lets
	// pipeline-health / retro answer WHY the expensive path ran without the
	// forensic log archaeology #288 required. Readers treat absence as unknown.
	PuntReason string `json:"punt_reason,omitempty"`
	// ProviderAuth records how the stage authenticated with the model
	// provider when the provider-key gate (#3852) had a say: "stored_key"
	// (the keychain key its machine-tier scope granted), "fallback_subscription"
	// (the key was expired, exhausted or capped and the stage ran on the
	// adapter's default login) or "env" (the provider's environment variable
	// won, recorded for any claude stage on the Go-direct executor, scope or
	// not). Absent otherwise. ProviderKeyFingerprint names the key
	// (keychain.Fingerprint, never the key) and ProviderKeyReason the gate's
	// reason for a refusal, or for a grant that took more than the scope's
	// default (plan_exhausted, operator_choice).
	ProviderAuth           string `json:"provider_auth,omitempty"`
	ProviderKeyFingerprint string `json:"provider_key_fingerprint,omitempty"`
	ProviderKeyReason      string `json:"provider_key_reason,omitempty"`
	// Anomalies records orchestrator-detected anomalies for this stage
	// (Issue #3267). Currently used by the atomic-eligible-stage LLM-overrun
	// detector. Additive `omitempty` per ADR-002 — older records omit the
	// field; readers default to nil/empty.
	Anomalies []Anomaly `json:"anomalies,omitempty"`
	// RecoveryAttempts records each FailureRecovery registry attempt that ran
	// for this stage (Issue #3268). Distinct from V2RunRecord.RecoveryEvents
	// (Recovery Dialog interactions, #3239) — RecoveryAttempts is the canonical
	// stage-level audit trail for the deterministic auto-triage framework.
	// Additive `omitempty` per ADR-002 — older records omit the field;
	// readers default to nil/empty.
	RecoveryAttempts []RecoveryAttempt `json:"recovery_attempts,omitempty"`
	// PeakStepInputTokens, ContextWindowTokens and ContextWindowUtilization
	// say how close this stage came to the context window it ran with
	// (#1653). The numerator is the largest prompt a single model step sent
	// (input + cache read + cache write), never the summed pools, which grow
	// with every turn. ContextWindowUtilization is peak ÷ window rounded to 4
	// places. Additive `omitempty`: absent, never 0, when the adapter exposes
	// no per-step prompt size; the window and the utilization are also absent
	// when no window was known, because the window is recorded only as the
	// utilization's denominator.
	PeakStepInputTokens      int     `json:"peak_step_input_tokens,omitempty"`
	ContextWindowTokens      int     `json:"context_window_tokens,omitempty"`
	ContextWindowUtilization float64 `json:"context_window_utilization,omitempty"`
	// CompactionCount is how many compaction lines the stage's latest
	// OpenCode attempt added to the run's events file (#1641, #1653). It is 0
	// when that file is absent: the plugin writes a line for every
	// session.compacted it sees, so no file means no compaction was recorded.
	// A pointer so that 0 is written, while a stage with no events path to
	// count (a non-OpenCode adapter, an OpenCode dispatch without an absolute
	// output file, or any record written before #1653) leaves the key absent.
	CompactionCount *int `json:"compaction_count,omitempty"`
}

// applyStageContext projects one stage's recorded context telemetry onto its
// V2 detail, leaving every unobserved field absent (#1653).
func applyStageContext(detail *V2StageDetail, sc StageContext) {
	if sc.PeakStepInputTokens > 0 {
		detail.PeakStepInputTokens = sc.PeakStepInputTokens
		if sc.ContextWindowTokens > 0 {
			detail.ContextWindowTokens = sc.ContextWindowTokens
			detail.ContextWindowUtilization = contextWindowUtilization(sc.PeakStepInputTokens, sc.ContextWindowTokens)
		}
	}
	if sc.Compactions != nil {
		n := *sc.Compactions
		detail.CompactionCount = &n
	}
}

// contextWindowUtilization is peak ÷ window rounded to 4 places.
func contextWindowUtilization(peak, window int) float64 {
	return math.Round(float64(peak)/float64(window)*1e4) / 1e4
}

// RecoveryAttempt records the outcome of one FailureRecovery registry attempt
// (Issue #3268). Mirrors recovery.RecoveryResult — copied across the package
// boundary because state sits below recovery in the import graph.
type RecoveryAttempt struct {
	Action     string   `json:"action"`              // canonical id (e.g. "skill-exited-without-merging")
	Recovered  bool     `json:"recovered"`           // true = stage marked recovered
	Reason     string   `json:"reason,omitempty"`    // short human-readable explanation
	Evidence   []string `json:"evidence,omitempty"`  // optional detail lines
	FollowUp   string   `json:"follow_up,omitempty"` // "stage can resume" | "issue requires human triage" | …
	CostUSD    float64  `json:"cost_usd"`            // ~0 for deterministic actions
	DurationMs int64    `json:"duration_ms,omitempty"`
	At         string   `json:"at"` // ISO 8601
}

// V2ModelSelect matches the model_selection sub-schema.
//
// Adapter/ServedModel/Effort/Thinking/Mode are the dispatch-envelope fields
// added by Issue #580 (materialized from spike #568 §3). Every one follows
// the #299/#397 empty-means-undetermined convention: omitempty drops an
// unknown field from the wire rather than filling it with a guessed or
// defaulted value. See dispatch_envelope.go
// (internal/orchestrator/resolveDispatchEffort/resolveDispatchThinking/
// resolveDispatchSelectionMode) for exactly what evidence backs each field
// and where that evidence runs out.
type V2ModelSelect struct {
	Model  string `json:"model"`
	Source string `json:"source"`
	// EscalationReason is the RAW EscalationRecord.Reason behind a Source of
	// "escalation" (#463) — a non-vocabulary sibling, deliberately outside the
	// closed MODEL_SELECTION_SOURCES set.
	//
	// It exists because Source is a COLLAPSE:
	// modelSelectionSourceForEscalationReason maps every upward reason onto the
	// single "escalation" member, and nothing else on V2 or V3 carries the
	// reason. Without this field the record cannot tell a stage that FAILED
	// from one that produced NO OUTPUT from one that STALLED over budget —
	// three different stories about the same run, indistinguishable forever.
	// Keeping the detail here rather than widening the vocabulary is what lets
	// attribution stay closed, and strictly validated on the TypeScript side,
	// while the cause survives.
	//
	// Empty for every other Source, the model-unavailable downgrade included:
	// that one has its own dedicated Source member and needs no sibling.
	EscalationReason string `json:"escalation_reason,omitempty"`
	// Adapter is the adapter that served this stage (Issue #580) — a
	// self-contained mirror of V2StageTokens.Adapter (#3224) so a
	// model_selection block does not require cross-referencing the tokens
	// block to know which provider ran it. Same free-string-at-schema-level
	// contract: the TypeScript Zod schema enforces the canonical set.
	Adapter string `json:"adapter,omitempty"`
	// ServedModel is the concrete model id the CLI's own stream reported
	// (adapters.RunResult.ServedModel), independent of Model above — Model
	// may still be an unresolved tier band ("sonnet") when the stream never
	// reported anything more specific. Empty means honestly-unreported, never
	// a guess or a copy of Model.
	ServedModel string `json:"served_model,omitempty"`
	// Effort is the resolved EFFORT_LEVELS rung actually in force for this
	// dispatch (absorbs #434). Populated only where Go has direct evidence,
	// via scheduler.go's dispatch-envelope block (internal/orchestrator/
	// scheduler.go, the wireEffort/effortAttr computation around #606's
	// sticky-substitution comment): on the IPC path (no Go-side adapter) Go
	// RESOLVES the wire effort itself (resolveWireEffort, dispatch_envelope.go)
	// and this field carries that resolved rung; on the grok Go-direct
	// adapter path it is the operator's NIGHTGAUGE_GROK_EFFORT dispatch env
	// var (resolveDispatchEffort) when set, else the same Go-resolved wire
	// effort. Either way, a same-model effort descent the RetryEngine
	// recorded (StickyEffort, #606) substitutes in last — after the mode's
	// effort clamp, but never over the operator env override, so a floor a
	// downgrade just lowered can't re-raise itself into an identical
	// failure. Every other Go-direct adapter's effort is still resolved
	// entirely on the TypeScript side with no Go-visible signal, so it stays
	// empty rather than a registry-default guess.
	Effort string `json:"effort,omitempty"`
	// Thinking is the "on"/"off" reasoning state actually in force (spike
	// #568 §3's canonical binary axis). Derived from the resolved model's
	// registry behavior.thinking_default, overridden to "off" when the Claude
	// Code CLAUDE_CODE_DISABLE_THINKING escape hatch is set for an
	// anthropic-provider stage (#76's interlock). Empty when the model has no
	// registry entry or declares no default.
	Thinking string `json:"thinking,omitempty"`
	// ServedEffort/ServedThinking are the served-envelope analogues of
	// ServedModel (#606): the raw executor report of what the last-mile
	// translation actually dispatched, independent of Effort/Thinking above
	// (which mirror the request and are re-recorded onto the served value
	// when the two diverge, exactly like Model). Empty means
	// honestly-unreported — never a guess or a copy of the requested value.
	ServedEffort   string `json:"served_effort,omitempty"`
	ServedThinking string `json:"served_thinking,omitempty"`
	// PluginVersion is the Nightgauge Claude plugin version the stage's
	// system/init reported (#2723). Empty means it reported none.
	PluginVersion string `json:"plugin_version,omitempty"`
	// Mode is model_routing.mode (manual | automatic | hybrid) active when
	// this stage's model was resolved (resolves #462). Distinguishes an
	// operator-pinned model (manual) from a router-chosen one
	// (automatic/hybrid) — under `model_routing.mode: manual`, Source alone
	// always read "scheduler" and could not tell the two apart.
	Mode string `json:"mode,omitempty"`
	// ModelProvider, UpstreamModel and Endpoint are the ADR-022 § 2 identity
	// of the model that served a stage of a multi-provider adapter
	// (opencode), whose Adapter names no provider: the provider that served
	// Model ("lm-studio", "anthropic", "other"), the model the stage was
	// dispatched with, exactly as passed on -m, and the id of the declared
	// endpoint that served it. When another model served the stage, Model
	// and ModelProvider are the served model's and UpstreamModel is the only
	// record of what was dispatched. Each is absent when not reported.
	ModelProvider string `json:"model_provider,omitempty"`
	UpstreamModel string `json:"upstream_model,omitempty"`
	Endpoint      string `json:"endpoint,omitempty"`
	// LineageID is the stage's session lineage (#55): equal across stages
	// that share a warm prompt cache, new on a provider, model-family,
	// effort-class or expiry handoff. A hash of non-secret fields plus a
	// salted workspace hash. ResumeAttempted/ResumeAccepted record whether a
	// same-stage session resume was looked for and whether it was used.
	LineageID       string `json:"lineage_id,omitempty"`
	ResumeAttempted bool   `json:"resume_attempted,omitempty"`
	ResumeAccepted  bool   `json:"resume_accepted,omitempty"`
}

// V2Tokens matches TokensSchema.
type V2Tokens struct {
	TotalInput         int     `json:"total_input"`
	TotalOutput        int     `json:"total_output"`
	TotalCacheRead     int     `json:"total_cache_read"`
	TotalCacheCreation int     `json:"total_cache_creation"`
	EstimatedCostUSD   float64 `json:"estimated_cost_usd"`
	// CostUnstamped is the run-level OR of every PerStage entry's
	// CostUnstamped (#585, #588): true when EstimatedCostUSD folds in at
	// least one stage whose cost is a placeholder 0 because the serving
	// (provider, model) pair could not be resolved against the pricing
	// registry — not a legitimately free local-provider run, and not the
	// exact $0 of a deterministic stage that dispatched no model at all
	// (#890, cost_source "deterministic"). Consumers that
	// sum or average EstimatedCostUSD across runs (e.g. `cost by-class`) must
	// check this before treating the total as a fully priced figure.
	//
	// The OR is correct and deliberate: one unpriceable stage taints the run
	// total. What #890 fixed is upstream of it — the deterministic bookends
	// were being flagged as unpriceable, so the OR was true for every run
	// ever recorded and the flag carried no information.
	CostUnstamped bool                     `json:"cost_unstamped,omitempty"`
	PerStage      map[string]V2StageTokens `json:"per_stage,omitempty"`
}

// V2StageTokens matches HistoryStageTokenUsageSchema.
type V2StageTokens struct {
	Input         int      `json:"input"`
	Output        int      `json:"output"`
	CacheRead     int      `json:"cache_read"`
	CacheCreation int      `json:"cache_creation"`
	CostUSD       float64  `json:"cost_usd"`
	CacheHitRate  *float64 `json:"cache_hit_rate,omitempty"` // ratio of cache_read / (input + cache_read); nil when no tokens
	// Adapter is the adapter that executed this stage (Issue #3224). One of
	// "claude" | "codex" | "gemini" | "gemini-sdk" | "copilot" | "grok" |
	// "opencode". Free-string at the schema level so adding adapters does not
	// require a Go-side enum bump; the TypeScript Zod schema enforces the
	// canonical set. Empty string maps to absent on the wire via omitempty —
	// readers must treat absence as adapter-unknown rather than defaulting.
	Adapter string `json:"adapter,omitempty"`
	// Model is the model band that served this stage — the SAME value written
	// to V2StageDetail.ModelSelection.Model, resolved once and shared so the
	// two attributions cannot disagree (the Adapter precedent, #3224).
	//
	// It exists because the per-(stage, model) calibration loop reads
	// tokens.per_stage[*].model and nothing wrote it: PostPipelineAnalyzer's
	// `.filter(([, usage]) => usage.model)` dropped every row, so
	// stage-model-calibration.json did not exist in any workspace after
	// hundreds of runs and estimatePipelineCost always fell through to the
	// static baselines. docs/SELF_IMPROVEMENT_LOOP.md described that loop as
	// working; it never produced a single data point (#1213).
	//
	// ASSIGNED, not accumulated, matching Adapter: the tokens of a
	// backtracked stage sum across attempts, but the model that "served" it is
	// the one the last attempt used — the same attempt stages[<name>]
	// describes.
	Model string `json:"model,omitempty"`
	// CostSource records HOW CostUSD was priced (Issue #682): one of
	// state.CostSourceNative (a vendor/CLI-reported measurement),
	// state.CostSourceComputed (rate-card derived), state.CostSourceUnknown
	// (no pricing-registry entry — CostUSD is a placeholder 0), or
	// state.CostSourceDeterministic (no model was dispatched — CostUSD is an
	// exact 0 and CostUnstamped is NOT set, #890). Mirrors the TS
	// `cost_source` enum in HistoryStageTokenUsageSchema. Empty string maps to
	// absent on the wire via omitempty; readers must treat absence as
	// source-unknown, NOT backfill a guess from cost_usd (that manufactured
	// confidence was exactly #682's bug — see
	// executionHistoryReader.ts, "normalizePerStageCostSource", now removed).
	// BuildV2Record folds this across every CompleteStage occurrence
	// accumulated into one stage entry via foldCostSource — the LEAST
	// confident contributor wins, same "never look more confident than the
	// truth" rule CostUnstamped's OR-fold already applies below.
	CostSource string `json:"cost_source,omitempty"`
	// CostUnstamped mirrors StageResult.CostUnstamped (#585, #588): true when
	// CostUSD is a placeholder 0 because the serving (provider, model) pair
	// could not be resolved against the pricing registry — never set for the
	// local-provider (ollama/lm-studio) $0, nor for the deterministic $0 of a
	// stage that dispatched no model (#890, cost_source "deterministic"),
	// both of which are genuine costs. The
	// BuildV2Record fold ORs this across every CompleteStage occurrence
	// accumulated into one stage entry: a single unresolved attempt taints
	// the accumulated cost_usd for the whole entry, even if a later retry on
	// the same stage resolved cleanly. NOT forwarded to the platform V4
	// telemetry payload — see pipelineRunV4Mapper.ts / execution_history_mapper.go.
	CostUnstamped bool `json:"cost_unstamped,omitempty"`
}

// V2BudgetEstimate is the pre-flight projection a run was dispatched against.
//
// Recorded so `nightgauge cost accuracy` can report actual/estimate ratios over
// the corpus, grouped by size, provider and source. Absent on a run the gate
// never estimated — absent means "not estimated", never "estimated at zero".
type V2BudgetEstimate struct {
	// USD is the PUBLISHED projection. Zero with Source "unpriced" means the
	// provider serves a band the registry cannot price; there is no number.
	USD float64 `json:"usd,omitempty"`
	// Source is which input produced USD: "static" | "historical-p75" |
	// "stage-model" | "unpriced". Without it, a calibrated estimate and an
	// uncalibrated one are indistinguishable in the corpus, so no report can
	// say whether calibration is working.
	Source string `json:"source,omitempty"`
	// Provider is the registry provider USD was priced against. A run's
	// estimate is only comparable to its actual within one rate card.
	Provider string `json:"provider,omitempty"`
	// CeilingUSD is the budget ceiling in force for the run.
	CeilingUSD float64 `json:"ceiling_usd,omitempty"`
}

// V2Files matches the v2 files sub-schema.
type V2Files struct {
	ReadCount    int `json:"read_count"`
	WrittenCount int `json:"written_count"`
}

// V2Routing matches the v2 routing sub-schema.
type V2Routing struct {
	ComplexityScore int      `json:"complexity_score"`
	Path            string   `json:"path"`
	SkipStages      []string `json:"skip_stages"`
	// ChangeClass is the authoritative post-dev change classification
	// (docs_only|config_only|source|mixed|empty) computed from the real diff at
	// run completion (#4129). Enables `nightgauge cost by-class`. Additive;
	// omitempty keeps it absent on pre-#4129 records.
	ChangeClass string `json:"change_class,omitempty"`
}

// GateResult records the pass/catch outcome for a single quality gate.
// Mirrors the TypeScript GateMetricRecord Zod schema.
//
// NOTE: This is the *quality-gate* GateResult — build / lint / type-check /
// unit-tests outcomes recorded by feature-validate. It is distinct from
// StageGateResult (Issue #3266), which records the pass/fail outcome of a
// stage post-condition gate run by the orchestrator. The two types coexist:
// the same V2RunRecord can carry both (V2RunRecord.GateResults at the run
// level, V2StageDetail.GateResults at the per-stage level).
type GateResult struct {
	GateName     string `json:"gate_name"` // build, unit-tests, type-check, lint
	Result       string `json:"result"`    // pass | catch
	DurationMs   int64  `json:"duration_ms,omitempty"`
	ErrorSummary string `json:"error_summary,omitempty"` // first line of error when result="catch"
	Timestamp    string `json:"timestamp"`               // ISO 8601
	AttemptID    string `json:"attempt_id,omitempty"`    // groups the rows of one run; judge rows only
	// Findings counts a review's findings per severity (#2839).
	Findings *FindingCounts `json:"findings,omitempty"`
}

// FindingCounts is a review's findings per severity.
type FindingCounts struct {
	Blocker int `json:"blocker"`
	Major   int `json:"major"`
	Nitpick int `json:"nitpick"`
}

// StageGateResult records the outcome of a stage post-condition gate (Issue
// #3266). Mirrors the in-process gates.GateResult value type and is the
// persistence shape written to V2StageDetail.GateResults.
//
// Distinct from GateResult above (quality gates) by both shape (Passed bool
// vs Result string) and semantics (stage post-condition vs build/test pass).
// Adding a new stage gate does not require changing this struct — gates are
// keyed by GateName.
type StageGateResult struct {
	GateName   string   `json:"gate_name"` // e.g. "issue-pickup", "pr-merge"
	Passed     bool     `json:"passed"`    // true = post-condition satisfied
	Reason     string   `json:"reason"`    // short human-readable explanation
	Evidence   []string `json:"evidence,omitempty"`
	DurationMs int64    `json:"duration_ms,omitempty"`
	Timestamp  string   `json:"timestamp"` // ISO 8601
	// Kind discriminates pass/no-op/fail (Issue #3267). One of "ok", "no_op",
	// "fail". When absent on persisted records the classifier infers from
	// Passed: true → "ok", false → "fail" (i.e. legacy records cannot
	// produce a "skill-no-op" outcome retroactively without a backfill).
	Kind string `json:"kind,omitempty"`
	// TerminalKind optionally carries a structured TerminalKind* constant
	// (Issue #9) for KindFail results whose failure shape maps cleanly onto
	// an existing constant. Empty on legacy records and on results with no
	// clean mapping — readers fall back to prose classification via
	// ClassifyTerminalKind/ResolveTerminalKind.
	TerminalKind string `json:"terminal_kind,omitempty"`
}

// Anomaly is a per-stage anomaly record (Issue #3267) appended to
// V2StageDetail.Anomalies when the orchestrator detects a suspicious
// execution pattern that the gate framework couldn't classify as a hard
// failure (e.g. an atomic-eligible stage running through the LLM path
// while the gate still passed). Mirrors the gates.Anomaly in-process
// shape; copied across the package boundary because state sits below
// gates in the import graph.
type Anomaly struct {
	Kind                   string  `json:"kind"`                              // anomaly identifier (e.g. "atomic_llm_overrun")
	Stage                  string  `json:"stage"`                             // pipeline stage name
	ExecutionPath          string  `json:"execution_path"`                    // "deterministic" | "llm"
	StageCostUSD           float64 `json:"stage_cost_usd"`                    // observed stage cost
	DeterministicPredicate string  `json:"deterministic_predicate,omitempty"` // human-readable predicate that should have matched
	Detail                 string  `json:"detail,omitempty"`                  // human-readable finding for kinds with no predicate (#1934)
	Timestamp              string  `json:"timestamp"`                         // ISO 8601
}

// OutcomePrediction mirrors the predicted-vs-actual pairs written to the
// learning corpus (learning.Outcome) for the same run. Each pair uses ONE
// vocabulary on both sides — the consumers compare them for equality, so a
// mixed pair can only ever report a measured 0% (#304). Empty means unknown and
// is excluded from accuracy denominators; it is never defaulted.
// The authoritative definitions live in
// internal/orchestrator/outcome_semantics.go — this type mirrors them onto the
// run record and must not drift.
type OutcomePrediction struct {
	// PredictedSize / ActualSize: small|medium|large. Predicted is the router's
	// complexity score bucketed by orchestrator.SizeBucketForScore, empty when
	// the issue carried no size input to predict from (the board Size field or
	// a size:* label — orchestrator.OutcomeSizeInput). Deliberately NOT the
	// XS|S|M|L|XL label vocabulary — see V2RunRecord.Size for that, and the
	// platform mapper for why the two cannot be conflated.
	//
	// ActualSize is how big the change turned out to be, from lines actually
	// changed and captured at pr-create exit. It is empty when the run never
	// reached that pre-merge seam — and it is emphatically NOT the issue's
	// size:* label rebucketed, which would make it a second reading of one of the
	// inputs PredictedSize is computed from.
	PredictedSize string `json:"predicted_size"`
	ActualSize    string `json:"actual_size,omitempty"`
	// PredictedModel / ActualModel: registry model bands
	// (haiku|sonnet|opus|fable) and NOTHING ELSE. A model reference the registry
	// has no band for records "" — the pair is compared for equality against a
	// band, so a verbatim id (a user-defined local model, #56) would be a
	// guaranteed miss rather than kept attribution; the concrete id lives in the
	// per-stage `model_selection` block instead.
	//
	// Predicted is the router's pickup recommendation for the implementation
	// stage (orchestrator.OutcomeModelBand). Actual is the band THAT stage
	// served (orchestrator.OutcomeActualBand, including a #91 CLI
	// refusal-fallback swap in it) — the adapter mapping inverted against the
	// prediction, not a strongest-band collapse, so a codex run that served
	// gpt-5.6-sol for an "opus" request records "opus" rather than "fable".
	// Empty when the stage never ran, reported no model, or served an id with no
	// registry band. Never a copy of the prediction, and never another stage's
	// model.
	PredictedModel string `json:"predicted_model"`
	ActualModel    string `json:"actual_model,omitempty"`
	// ModelOverrideSource is "label" when the issue's model:pin-/model:max-
	// labels forced or capped the model (#8); ModelOverrideLabel names the
	// labels that took effect. Mirrors learning.Outcome.
	ModelOverrideSource string `json:"model_override_source,omitempty"`
	ModelOverrideLabel  string `json:"model_override_label,omitempty"`
}

// V2IndexEntry matches the TypeScript HistoryIndexEntry interface.
type V2IndexEntry struct {
	IssueNumber int `json:"issue_number"`
	// RunID mirrors V2RunRecord.RunID so the index can be de-duplicated by run
	// identity (Issue #313 — one entry per run). Additive `omitempty`: entries
	// written before this field, and records with no assigned run_id, omit it,
	// and the TS reader's non-strict schema ignores unknown keys.
	RunID       string `json:"run_id,omitempty"`
	Title       string `json:"title"`
	Outcome     string `json:"outcome"`
	OutcomeType string `json:"outcome_type,omitempty"`
	// TerminalFailureKind retains the producer-owned V3 marker in the summary
	// index. Without it a zero-token orchestrator crash is indistinguishable
	// from the phantom backup-write population to dashboard readers (#447).
	TerminalFailureKind string `json:"terminal_failure_kind,omitempty"`
	IsRecovery          bool   `json:"is_recovery,omitempty"`
	// PerformanceMode is the dominant performance mode for this run (Issue #3218).
	// Derived from per-stage PerformanceMode values — the most common non-empty
	// value wins; "elevated" breaks ties over "efficiency". Absent on pre-fix records.
	PerformanceMode        string  `json:"performance_mode,omitempty"`
	CostUSD                float64 `json:"cost_usd"`
	TotalInputTokens       int     `json:"total_input_tokens"`
	TotalOutputTokens      int     `json:"total_output_tokens"`
	TotalCacheReadTokens   int     `json:"total_cache_read_tokens"`
	TotalCacheCreateTokens int     `json:"total_cache_creation_tokens"`
	DurationMs             int64   `json:"duration_ms"`
	StageCount             int     `json:"stage_count"`
	// RecordRichness is the total number of stage details, including failed
	// stages. StageCount counts only complete/skipped stages and is zero for a
	// one-stage orchestrator crash, so it cannot protect restart idempotency.
	RecordRichness int      `json:"record_richness"`
	StartedAt      string   `json:"started_at"`
	RecordedAt     string   `json:"recorded_at"`
	Labels         []string `json:"labels,omitempty"`
	Size           *string  `json:"size"`
	Type           *string  `json:"type"`
	// Branch carries the same key-always-present contract as
	// V2RunRecord.Branch (#397) — see its doc. HistoryIndexEntry on the
	// TypeScript side is a plain interface with no zod default, so an
	// omitempty here would hand `undefined` to a field typed `string` in
	// DashboardState.indexEntryToRunSummary and
	// LocalAuditFallbackService.entryToAuditLogEntry.
	Branch string `json:"branch"`
}

// V2Index matches the TypeScript HistoryIndex interface.
type V2Index struct {
	SchemaVersion string         `json:"schema_version"`
	UpdatedAt     string         `json:"updated_at"`
	TotalRuns     int            `json:"total_runs"`
	Entries       []V2IndexEntry `json:"entries"`
}

const historyIndexSchemaVersion = "2"

// V2RunInput provides the metadata the scheduler passes alongside the
// RuntimeState snapshot for building V2 history records.
type V2RunInput struct {
	Title string
	// Body is the GitHub issue body captured at pickup (#183), sourced from
	// RuntimeState.Body at the call site. Bounded again in BuildV2Record as a
	// safety net. Empty when no issue body was captured.
	Body       string
	Branch     string
	BaseBranch string
	Labels     []string
	// Size is the run's resolved XS|S|M|L|XL bucket, and SizeSource says which
	// of the three sources produced it — both come from
	// orchestrator.ResolveRunSize, which is the single place the precedence is
	// written (#1515). PlannerSize is the planner's own assessment, carried
	// separately so a label/planner disagreement is recorded rather than
	// collapsed.
	Size            string
	SizeSource      string
	PlannerSize     string
	IssueType       string
	ComplexityScore int
	RoutingPath     string
	SkipStages      []string
	// ChangeClass is the authoritative post-dev change classification recorded
	// on V2Routing.ChangeClass for `cost by-class` (#4129). Empty when unknown.
	ChangeClass string
	IsRecovery  bool
	// TerminalFailureKind, when set, bumps the emitted SchemaVersion to "3"
	// and populates the terminal_failure_kind field. Only meaningful for
	// failed runs. (Issue #3001)
	TerminalFailureKind string
	// TerminalFailureDetail is the failure text persisted alongside
	// TerminalFailureKind (#1329). Bounded in BuildV2Record.
	TerminalFailureDetail string
	// StageOutputTails maps stage name → last 200 lines of subagent output
	// captured at terminal failure. Populated on the matching V2StageDetail.
	// (Issue #3001)
	StageOutputTails map[string]string
	// StageFailureCategories maps stage name → failure_category string applied
	// to the matching V2StageDetail. Used by adaptive stall-recovery (Issue
	// #3005) to mark second-stall stages as `stall-killed-after-retry`.
	StageFailureCategories map[string]string
	// DefaultAdapter is the run-level adapter recorded on per-stage tokens
	// when RuntimeState.StageAdapters does not carry a value for the stage
	// (Issue #3224). The scheduler passes the active global adapter here;
	// once the per-stage adapter resolver lands (#3221), every stage records
	// its own adapter via RecordStageAdapter and this fallback stops being
	// read. Empty string means "unknown" — leaves Adapter absent on the wire.
	DefaultAdapter string
	// BudgetEstimate is the pre-flight projection this run was dispatched
	// against (#1213). Nil when the gate did not estimate — the record then
	// omits the block, because "not estimated" and "estimated at zero" are
	// different facts and only one of them belongs in an accuracy ratio.
	BudgetEstimate *V2BudgetEstimate
	// OutcomeType is a first-class, needs-human run outcome (e.g. "blocked" for
	// a pr-merge blocked by a required-check/branch-ruleset config no retry can
	// clear). Distinct from Outcome (complete|failed): it refines a FAILED run
	// so the dashboard shows "blocked" instead of a generic failure. Empty for
	// ordinary runs — omitempty drops it on the wire. Callers derive it with
	// orchestrator.OutcomeTypeForTerminalFailure(errMsg).
	OutcomeType string
	// ToolCalls is the run's aggregated per-tool call log (Issue #144), sourced
	// from RuntimeState.ToolCalls at the call site. Copied verbatim onto
	// V2RunRecord.ToolCalls by BuildV2Record.
	ToolCalls []diagnostics.ToolCallRecord
}

// dirCoordinator serializes and de-duplicates run-record writes for a single
// history directory. Multiple HistoryWriter instances (and multiple terminal
// writers — the interactive notifyComplete funnel, the Go scheduler, the
// crash-recovery synthesizer) target the same on-disk history within one
// process; without cross-instance coordination their append + index
// read-modify-write cycles interleave and (a) append several records for one
// run and (b) tear index.json (Issue #313).
//
// mu makes append+updateIndex a single critical section (atomic per run-end),
// and seen is the idempotency ledger keyed by run: the first full-fidelity
// write for a key wins, and a later write is dropped unless it carries strictly
// more stages (an upgrade), so a degraded skeleton can never bury or duplicate
// the authoritative record.
type dirCoordinator struct {
	mu     sync.Mutex
	seeded bool           // seen lazily hydrated from the on-disk index?
	seen   map[string]int // run key -> richest stage count written for that run
}

var (
	dirCoordinatorsMu sync.Mutex
	dirCoordinators   = map[string]*dirCoordinator{}
)

// coordinatorFor returns the process-wide coordinator for a history directory,
// creating it on first use. Keyed by the resolved history dir so every
// HistoryWriter pointing at the same path shares one lock and one ledger.
func coordinatorFor(dir string) *dirCoordinator {
	dirCoordinatorsMu.Lock()
	defer dirCoordinatorsMu.Unlock()
	c, ok := dirCoordinators[dir]
	if !ok {
		c = &dirCoordinator{seen: map[string]int{}}
		dirCoordinators[dir] = c
	}
	return c
}

// runRecordKey is the idempotency key for a run record: the stable run_id when
// present (the dogfood/interactive path threads a UUID v7 through the runtime),
// falling back to issue+started_at for records written before a run_id was
// assigned. Two writers for the SAME run produce the same key; distinct runs
// (including re-runs, which mint a fresh run_id and start_at) never collide.
func runRecordKey(rec V2RunRecord) string {
	if rec.RunID != "" {
		return "run:" + rec.RunID
	}
	return fallbackRunKey(rec.IssueNumber, rec.StartedAt)
}

// fallbackRunKey is the run-identity key for records that carry no run_id.
// It is NOT repo-qualified on purpose: a history directory belongs to exactly
// one repository, so the directory already scopes the key.
//
// The timestamp is normalized to a whole UTC second (#141). Two writers
// finalizing the SAME run format started_at differently — the Go writer emits a
// local offset with microseconds (…T14:54:43.559048-06:00) while the extension
// emits a UTC millisecond string (…T20:54:43.624Z) — so a raw string comparison
// treated one run as two and every finalize appended another record instead of
// being dropped as a duplicate. Comparing instants, bucketed to the second,
// makes the two agree. Sub-second bucketing is deliberate: the writers observe
// the same completion tens of milliseconds apart, while two genuinely distinct
// runs of one issue can never start within the same second.
func fallbackRunKey(issueNumber int, startedAt string) string {
	return fmt.Sprintf("issue:%d|%s", issueNumber, normalizeStartInstant(startedAt))
}

// normalizeStartInstant reduces an RFC3339 timestamp to a whole-second UTC
// bucket so the same instant compares equal regardless of the offset and
// sub-second precision the producer chose. An unparseable value is returned
// verbatim — a key that is merely as weak as before, never a collision between
// unrelated runs.
func normalizeStartInstant(startedAt string) string {
	t, err := time.Parse(time.RFC3339, startedAt)
	if err != nil {
		return startedAt
	}
	return t.UTC().Truncate(time.Second).Format(time.RFC3339)
}

// recordRichness measures how much stage-level data a record carries. A late
// finalizer's skeleton (empty stages map) scores 0 and can therefore never
// supersede a real record; any run that actually executed scores >= 1.
func recordRichness(rec V2RunRecord) int {
	return len(rec.Stages)
}

// HistoryWriter appends execution records to JSONL files.
type HistoryWriter struct {
	root string
	dir  string
	// retentionDays is the execution-history retention window in days.
	// Zero (the NewHistoryWriter default) means "unset": appendAndIndex's
	// prune pass falls back to DefaultHistoryRetentionDays. internal/state
	// cannot import internal/config (it sits underneath config in the
	// dependency graph — config -> intelligence/routing -> platform ->
	// state — so importing it here would cycle), so a caller that already
	// has internal/config in scope resolves pipeline.logs.history_retention_days
	// itself and calls SetRetentionDays before writing (#674).
	retentionDays int
}

// NewHistoryWriter creates a history writer for the given workspace root.
func NewHistoryWriter(workspaceRoot string) *HistoryWriter {
	return &HistoryWriter{
		root: workspaceRoot,
		dir:  pipelineHistoryDir(workspaceRoot),
	}
}

// DefaultHistoryRetentionDays is the default execution-history retention
// window in days (#674) — kept in sync with
// config.DefaultHistoryRetentionDays and the TypeScript
// DEFAULT_RETENTION_DAYS in
// packages/nightgauge/src/utils/executionHistoryWriter.ts.
const DefaultHistoryRetentionDays = 90

// SetRetentionDays overrides the writer's execution-history retention window
// (days). Zero or negative leaves DefaultHistoryRetentionDays in effect.
// Callers that have loaded the merged config call this once, right after
// NewHistoryWriter, so appendAndIndex's prune pass honors
// pipeline.logs.history_retention_days instead of the hardcoded default
// (#674).
func (hw *HistoryWriter) SetRetentionDays(days int) {
	hw.retentionDays = days
}

// effectiveRetentionDays returns the writer's configured retention window,
// applying the default when unset.
func (hw *HistoryWriter) effectiveRetentionDays() int {
	if hw.retentionDays > 0 {
		return hw.retentionDays
	}
	return DefaultHistoryRetentionDays
}

// WriteRecord appends a pre-built V2RunRecord to today's daily JSONL file and
// updates the index. Used by the orchestrator-crash recovery synthesizer
// (Issue #3001) which constructs the record outside the normal RuntimeState
// flow. Atomic-per-line on POSIX (O_APPEND).
func (hw *HistoryWriter) WriteRecord(record V2RunRecord) error {
	now := time.Now()
	if record.RecordedAt != "" {
		if t, parseErr := time.Parse(time.RFC3339, record.RecordedAt); parseErr == nil {
			// Convert to local time to ensure filename matches local date
			// (consistent with WriteV2 behavior where filename is based on local time.Now())
			now = t.Local()
		}
	}
	return hw.appendAndIndex(record, now)
}

// WriteV2 writes a V2-format run record to the daily YYYY-MM-DD.jsonl file
// and updates the index.json. This is the primary write path for the Go scheduler.
func (hw *HistoryWriter) WriteV2(snap *RuntimeState, success bool, errMsg string, input V2RunInput) error {
	now := time.Now()
	record := hw.BuildV2Record(snap, success, errMsg, input, now)
	return hw.WriteV2Record(record, now)
}

// WriteV2Record writes an already-built V2 run record to the daily
// YYYY-MM-DD.jsonl file and updates the index.json. Callers that also need the
// record object — e.g. the interactive terminal funnel, which pushes the same
// record to the platform telemetry sink — build it once via BuildV2Record and
// pass it here, rather than calling WriteV2 (which builds and writes in one
// step and discards the record). `now` dates the daily file.
func (hw *HistoryWriter) WriteV2Record(record V2RunRecord, now time.Time) error {
	return hw.appendAndIndex(record, now)
}

// appendAndIndex is the single serialized, idempotent run-record write path.
// It holds the per-directory coordinator lock across BOTH the JSONL append and
// the index read-modify-write, so concurrent terminal writers can neither
// interleave (torn index.json) nor emit duplicate/degraded records for one run
// (Issue #313). Idempotency: the first write for a run key wins; a later write
// is dropped unless it carries strictly more stages than what was already
// recorded, in which case it is appended as an upgrade and the index entry for
// that key is replaced. A skeleton (empty stages) therefore never appends or
// overwrites once any real record exists.
func (hw *HistoryWriter) appendAndIndex(record V2RunRecord, now time.Time) error {
	if hw.dir == "" {
		return fmt.Errorf("write history entry: pipeline state directory not resolved for %q", hw.root)
	}
	// recordV2History attaches the scheduler's prediction after BuildV2Record,
	// while the extension path derives it before WriteV2Record. Hydrate at the
	// shared final writer so both paths carry the captured measurement. The
	// pointer mutation is also visible to callers that push this same record to
	// telemetry after the local write.
	if record.ActualLinesChanged != nil {
		if record.OutcomePrediction == nil {
			record.OutcomePrediction = &OutcomePrediction{}
		}
		if record.OutcomePrediction.ActualSize == "" {
			record.OutcomePrediction.ActualSize = actualsize.LearningBucket(hw.root, *record.ActualLinesChanged)
		}
	}

	c := coordinatorFor(hw.dir)
	c.mu.Lock()
	defer c.mu.Unlock()

	hw.seedSeenLocked(c)

	key := runRecordKey(record)
	rich := recordRichness(record)
	if prev, ok := c.seen[key]; ok && rich <= prev {
		// Duplicate (equal richness) or degraded skeleton (fewer stages): the
		// authoritative record for this run already exists. Drop silently — the
		// JSONL append-only log stays one-line-per-run and the index is untouched.
		return nil
	}

	filename := now.Format("2006-01-02") + ".jsonl"
	filePath := filepath.Join(hw.dir, filename)
	if err := history.AppendJSONL(filePath, record); err != nil {
		return fmt.Errorf("write history entry: %w", err)
	}

	// Update index.json (non-critical — failure logged but not returned). Runs
	// under the coordinator lock so the read-modify-write is atomic.
	if indexErr := hw.updateIndexLocked(record); indexErr != nil {
		fmt.Fprintf(os.Stderr, "[history] index update failed: %v\n", indexErr)
	}

	// Prune records older than the retention window (non-critical, same
	// discipline as the index update above). Runs under the same coordinator
	// lock so a prune can never race a concurrent append/index update in this
	// process (#674). This is the ONLY retention enforcement a headless/
	// CLI-only workspace gets — it never runs the VSCode extension's
	// ExecutionHistoryWriter.cleanupOldFiles.
	//
	// `now` is the write's own clock — the SAME instant that chose the daily
	// filename above — and `key` exempts the record just appended, so the
	// prune can never undo the append it rides along with (#1455).
	hw.pruneOldRecordsLocked(now, key)

	c.seen[key] = rich
	return nil
}

// pruneOldRecordsLocked deletes daily JSONL files older than
// effectiveRetentionDays and drops the matching index.json entries, so the
// index never outlives the file it summarizes (#674). Caller MUST hold the
// directory coordinator lock (mirrors updateIndexLocked's contract).
//
// `now` is the instant the append that triggered this prune filed its record
// under — the same value that chose the daily filename — and NOT a second,
// independent clock read. Reading time.Now() here gave the write path two
// clocks: a record filed under `now` was then measured against a different
// instant, so the prune could delete the daily file and the index entry the
// append had just produced. That is the whole of #1455 — a hand-dated test
// fixture flipped to failing the day the wall clock passed record-date plus
// retention, first on the UTC runner and a day later on a UTC-6 machine.
//
// `keepKey` is the run key of the record being written. The append is
// authoritative: its record is never pruned by its own write, even when the
// producer-supplied recorded_at that dates the index entry disagrees with the
// `now` that dated the file. Every OTHER stale entry is still dropped.
//
// Best-effort like updateIndexLocked: errors are logged to stderr, never
// returned, so a disk problem here cannot fail the run-record write it rides
// along with.
func (hw *HistoryWriter) pruneOldRecordsLocked(now time.Time, keepKey string) {
	cutoff := historyDateCutoff(now, hw.effectiveRetentionDays())

	entries, err := os.ReadDir(hw.dir)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "[history] prune: read history dir: %v\n", err)
		}
		return
	}

	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		fileDate, ok := parseDailyHistoryDate(e.Name())
		if !ok || !fileDate.Before(cutoff) {
			continue
		}
		if rmErr := os.Remove(filepath.Join(hw.dir, e.Name())); rmErr != nil {
			fmt.Fprintf(os.Stderr, "[history] prune: remove %s: %v\n", e.Name(), rmErr)
		}
	}

	hw.pruneIndexEntriesLocked(cutoff, keepKey)
}

// historyDateCutoff is the local-midnight cutoff for retention: a daily file
// or index entry dated strictly before this instant is out of the retention
// window. Mirrors the TypeScript ExecutionHistoryWriter.cleanupOldFiles cutoff
// (now, minus retentionDays, truncated to local midnight). `now` is supplied by
// the caller — the write path passes the instant it filed its record under, so
// the append and the prune share one clock (#1455).
func historyDateCutoff(now time.Time, retentionDays int) time.Time {
	local := now.Local()
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, local.Location()).
		AddDate(0, 0, -retentionDays)
}

// pruneIndexEntriesLocked drops index.json entries dated before cutoff — the
// same cutoff pruneOldRecordsLocked just used to delete daily files — so an
// index entry never outlives the daily file it summarizes. Deliberately
// re-evaluated against the cutoff rather than "did THIS call just delete this
// entry's file": an entry orphaned by an earlier process, a manual `rm`, or a
// version of this binary that predates pruning is cleaned up too, not just
// entries this exact call happens to touch.
//
// keepKey — the run key of the record the calling append just wrote — is the
// one exception (#1455). The entry's date comes from recorded_at (started_at
// as a fallback), a producer-supplied field that need not equal the `now` the
// daily filename was derived from; without the exemption the prune could drop
// the index entry for a record that is demonstrably on disk in a surviving
// daily file. An empty keepKey exempts nothing.
func (hw *HistoryWriter) pruneIndexEntriesLocked(cutoff time.Time, keepKey string) {
	idx, ok := hw.readIndex()
	if !ok || len(idx.Entries) == 0 {
		return
	}

	kept := idx.Entries[:0]
	dropped := 0
	for _, e := range idx.Entries {
		d, ok := entryHistoryDate(e)
		if ok && d.Before(cutoff) && indexEntryKey(e) != keepKey {
			dropped++
			continue
		}
		kept = append(kept, e)
	}
	if dropped == 0 {
		return
	}

	idx.Entries = kept
	idx.TotalRuns = len(kept)
	idx.UpdatedAt = time.Now().Format(time.RFC3339)
	if err := writeIndexAtomic(filepath.Join(hw.dir, "index.json"), idx); err != nil {
		fmt.Fprintf(os.Stderr, "[history] prune: write index: %v\n", err)
	}
}

// entryHistoryDate returns the local calendar date the entry's daily file was
// written under — RecordedAt (write time) preferred, StartedAt as a fallback
// for entries missing it. Mirrors the filename WriteRecord/WriteV2Record
// derive their daily file from. An entry whose date cannot be parsed from
// either field returns (zero, false) — the caller keeps it rather than
// guessing.
func entryHistoryDate(e V2IndexEntry) (time.Time, bool) {
	if t, err := time.Parse(time.RFC3339, e.RecordedAt); err == nil {
		return truncateToLocalDate(t), true
	}
	if t, err := time.Parse(time.RFC3339, e.StartedAt); err == nil {
		return truncateToLocalDate(t), true
	}
	return time.Time{}, false
}

// truncateToLocalDate converts t to local time and zeroes its time-of-day
// component, for date-only (no time-of-day) comparisons against
// historyDateCutoff.
func truncateToLocalDate(t time.Time) time.Time {
	local := t.Local()
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, local.Location())
}

// parseDailyHistoryDate parses a "YYYY-MM-DD.jsonl" filename's date. Returns
// false for any name that doesn't match that shape (index.json, temp files,
// sidecars, etc.) so prune logic never treats an unrelated file
// as history. Mirrors the filename validation duplicated in ReadRecentV2 and
// readAllDailyRecords.
func parseDailyHistoryDate(name string) (time.Time, bool) {
	if len(name) != len("2006-01-02.jsonl") || !strings.HasSuffix(name, ".jsonl") {
		return time.Time{}, false
	}
	base := strings.TrimSuffix(name, ".jsonl")
	if len(base) != 10 || base[4] != '-' || base[7] != '-' {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02", base)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// seedSeenLocked hydrates the coordinator's idempotency ledger from the on-disk
// index on first use, so a writer started in a fresh process (e.g. the
// crash-recovery synthesizer after a restart) still recognizes runs already
// recorded by a previous process and does not re-append them. The index
// entry's RecordRichness is the exact stage-detail count used by the writer,
// so exact re-emissions drop while genuinely richer records can upgrade.
// Caller must hold c.mu.
func (hw *HistoryWriter) seedSeenLocked(c *dirCoordinator) {
	if c.seeded {
		return
	}
	c.seeded = true
	idx, ok := hw.readIndex()
	if ok {
		for _, e := range idx.Entries {
			key := indexEntryKey(e)
			if prev, exists := c.seen[key]; !exists || e.RecordRichness > prev {
				c.seen[key] = e.RecordRichness
			}
		}
		return
	}

	// An old/corrupt index cannot seed identity safely. Reconstruct identity
	// from the append-only source of truth before the next append, so a v1→v2
	// projection upgrade cannot duplicate a run already on disk (#447).
	entries := hw.rebuildIndexEntriesFromJSONL()
	for _, e := range entries {
		key := indexEntryKey(e)
		if prev, exists := c.seen[key]; !exists || e.RecordRichness > prev {
			c.seen[key] = e.RecordRichness
		}
	}
	// Upgrade the derived projection even when the incoming record is a
	// duplicate and returns before updateIndexLocked.
	upgraded := V2Index{
		SchemaVersion: historyIndexSchemaVersion,
		UpdatedAt:     time.Now().Format(time.RFC3339),
		TotalRuns:     len(entries),
		Entries:       entries,
	}
	if err := writeIndexAtomic(filepath.Join(hw.dir, "index.json"), upgraded); err != nil {
		fmt.Fprintf(os.Stderr, "[history] index schema upgrade failed: %v\n", err)
	}
}

// computeAccumulatedTokens sums token metrics across the final per-stage
// token map — including any stage entries synthesized on the failure path
// (Issue #146) — rather than snap.CompletedStages, so totals and per-stage
// entries can never diverge. Using per-stage data as the source of truth
// ensures interim records (written after a partial pipeline) show correct
// accumulated totals instead of reading from global accumulators that may not
// yet reflect all completed stages.
func computeAccumulatedTokens(perStageTokens map[string]V2StageTokens) (input, output, cacheRead, cacheCreation int, costUSD float64, costUnstamped bool) {
	for _, t := range perStageTokens {
		input += t.Input + t.CacheRead // Input is non-cached; combined matches StageResult.InputTokens semantics
		output += t.Output
		cacheRead += t.CacheRead
		cacheCreation += t.CacheCreation
		costUSD += t.CostUSD
		costUnstamped = costUnstamped || t.CostUnstamped
	}
	return
}

// BuildV2Record constructs a V2RunRecord from a RuntimeState snapshot.
func (hw *HistoryWriter) BuildV2Record(snap *RuntimeState, success bool, errMsg string, input V2RunInput, now time.Time) V2RunRecord {
	outcome := "complete"
	if !success {
		outcome = "failed"
	}

	startedAt := now.Format(time.RFC3339)
	durationMs := int64(0)
	if !snap.StartedAt.IsZero() {
		startedAt = snap.StartedAt.Format(time.RFC3339)
		durationMs = now.Sub(snap.StartedAt).Milliseconds()
	}

	// The branch is recorded exactly as it resolved — including not at all
	// (#397). Until #397 this substituted `feat/{IssueNumber}` when nothing
	// named a branch, which is the one value the field must never hold: it is
	// indistinguishable from a real branch to every reader, so a record that
	// knew nothing looked exactly like a record that knew. Empty means "no
	// branch was determined"; see V2RunRecord.Branch for the key-presence half
	// of the contract.
	branch := input.Branch

	baseBranch := input.BaseBranch
	if baseBranch == "" {
		baseBranch = "main"
	}

	// Build per-stage details and token records
	stages := make(map[string]V2StageDetail)
	perStageTokens := make(map[string]V2StageTokens)

	// #1055: group the run's phase records by stage once, so each stage detail
	// can carry its own. Built from snap.PhaseHistory, which the builder simply
	// never read — the data was present on every run and thrown away.
	phasesByStage := make(map[string][]V2PhaseDetail, len(snap.PhaseHistory))
	for _, pr := range snap.PhaseHistory {
		d := V2PhaseDetail{
			Name:   pr.Name,
			Index:  pr.Index,
			Total:  pr.Total,
			Status: pr.Status,
		}
		if !pr.StartedAt.IsZero() {
			d.StartedAt = pr.StartedAt.Format(time.RFC3339)
			if pr.CompletedAt != nil {
				d.CompletedAt = pr.CompletedAt.Format(time.RFC3339)
				d.DurationMs = pr.CompletedAt.Sub(pr.StartedAt).Milliseconds()
			}
		}
		key := string(pr.Stage)
		phasesByStage[key] = append(phasesByStage[key], d)
	}
	// Registry order, not arrival order (#1008): markers can arrive out of
	// order and the index is the authoritative position, so sorting here keeps
	// the durable record readable without changing what was observed.
	for k := range phasesByStage {
		sort.SliceStable(phasesByStage[k], func(i, j int) bool {
			return phasesByStage[k][i].Index < phasesByStage[k][j].Index
		})
	}

	// EVERY attempt, superseded ones first (#556). CompletedStages now means
	// "most recent attempt", so it is no longer the run's spend ledger: a stage
	// the retry engine rewound has its earlier attempt in SupersededStages, and
	// summing only CompletedStages would erase that attempt's tokens and
	// dollars from estimated_cost_usd and tokens.per_stage — the
	// bias-calibration-low defect the accumulate-never-assign rule below
	// exists to prevent, arriving by a different door. Chronological order
	// also means a stage's LAST attempt writes the detail fields, so
	// stages[<name>] describes the attempt that actually stands.
	for _, sr := range snap.AllStageAttempts() {
		stageName := string(sr.Stage)
		stageStarted := sr.StartedAt.Format(time.RFC3339)
		stageCompleted := sr.StartedAt.Add(sr.Duration).Format(time.RFC3339)

		// Issue #3224 / #580: resolve once, shared by V2StageTokens.Adapter
		// below AND V2ModelSelect.Adapter, so the two attributions can never
		// disagree with each other.
		stageAdapter := snap.StageAdapters[stageName]
		if stageAdapter == "" {
			stageAdapter = input.DefaultAdapter
		}

		detail := V2StageDetail{
			Status:          "complete",
			StartedAt:       stageStarted,
			CompletedAt:     stageCompleted,
			DurationMs:      sr.Duration.Milliseconds(),
			PerformanceMode: snap.StageModes[stageName],
			ExecutionPath:   snap.StageExecutionPaths[stageName],
			PuntReason:      snap.StagePuntReasons[stageName],
			Phases:          phasesByStage[stageName],
		}
		snap.StageProviderAuth[stageName].apply(&detail)

		// Attribute the stage to the model that ACTUALLY ran it (#42) — after
		// escalation overrides, model-unavailable downgrades, and CLI-internal
		// refusal fallbacks (#91). Source distinguishes a plain scheduler
		// resolution from a run where model changes occurred (escalation,
		// fallback, or the CLI's silent refusal swap), so consumers can flag
		// substituted stages without diffing against the predicted model.
		//
		// Every value written here comes from ModelSelectionSources
		// (model_selection_source.go), the vocabulary the SDK enum validates.
		// The escalation branch maps the reason instead of passing it through:
		// until #446 it assigned esc.Reason verbatim, so the record carried a
		// terminal-kind string no reader's enum listed.
		// Hoisted so the token accumulator below reads the SAME value the
		// model_selection block writes — two attributions of one fact must not
		// be able to drift (#1213).
		stageModel := snap.StageModels[stageName]
		if m := stageModel; m != "" {
			source := ModelSourceScheduler
			for _, fb := range snap.ModelRefusalFallbacks {
				if fb.Stage == stageName {
					source = ModelSourceCLIRefusalFallback
					break
				}
			}
			escalationReason := ""
			if source == ModelSourceScheduler {
				// The LAST matching record, not the first (#463). A stage can
				// now carry more than one — a model-unavailable downgrade and
				// then an upward escalation, in either order — and the model
				// the stage actually ran is the one the LAST substitution
				// chose. First-match was indistinguishable from last-match
				// while only the downgrade sites wrote here.
				for i := len(snap.EscalationHistory) - 1; i >= 0; i-- {
					esc := snap.EscalationHistory[i]
					if string(esc.Stage) != stageName {
						continue
					}
					source = modelSelectionSourceForEscalationReason(esc.Reason)
					// Carry the raw reason ONLY where the mapping collapsed it.
					// The downgrade reason has its own Source member, so
					// repeating it here would be a second copy two readers
					// could disagree about.
					if source == ModelSourceEscalation {
						escalationReason = esc.Reason
					}
					break
				}
			}
			detail.ModelSelection = &V2ModelSelect{
				Model:            m,
				Source:           source,
				EscalationReason: escalationReason,
				Adapter:          stageAdapter,
				ServedModel:      snap.StageServedModels[stageName],
				Effort:           snap.StageEfforts[stageName],
				Thinking:         snap.StageThinking[stageName],
				// #606 served-envelope attribution, the ServedModel analogues.
				ServedEffort:   snap.StageServedEfforts[stageName],
				ServedThinking: snap.StageServedThinking[stageName],
				PluginVersion:  snap.StagePluginVersions[stageName],
				Mode:           snap.StageModelSelectionModes[stageName],
				// ADR-022 § 2 identity of a multi-provider adapter's stage.
				ModelProvider: snap.StageModelIdentities[stageName].Provider,
				UpstreamModel: snap.StageModelIdentities[stageName].Upstream,
				Endpoint:      snap.StageModelIdentities[stageName].Endpoint,
				// #55 session lineage attribution.
				LineageID:       snap.StageLineages[stageName].LineageID,
				ResumeAttempted: snap.StageLineages[stageName].ResumeAttempted,
				ResumeAccepted:  snap.StageLineages[stageName].ResumeAccepted,
			}
		}

		// Per-stage tries-until-green: set only when the stage looped (Ralph
		// iterations > 1). Absent/0 means the clean default of a single attempt,
		// keeping ordinary records lean. Issue #4172.
		if iters := snap.RalphIterations[stageName]; iters > 1 {
			detail.AttemptsUntilSuccess = iters
		}

		if moves := snap.StageEndpointFailovers[stageName]; len(moves) > 0 {
			detail.EndpointFailover = append([][2]string(nil), moves...)
		}

		// Check for stage error
		if stageErr, ok := snap.StageErrors[stageName]; ok && stageErr != "" {
			detail.Status = "failed"
			detail.Error = stageErr
		}

		stages[stageName] = detail

		// stageAdapter was resolved once, above, and is reused here (Issue
		// #3224): prefer per-stage adapter recorded by the resolver (#3221),
		// falling back to the run-level default when absent. Empty string is
		// left as-is so omitempty drops the key on the wire.

		// ACCUMULATE, never assign. CompletedStages is an append-only slice and
		// one stage can land in it more than once: the retry/backtrack engine
		// rewinds to an earlier stage (scheduler.go, "Evaluate backtrack
		// signals"), and completeStageInternal's dedup guard only suppresses a
		// repeat with an identical StageStart — a genuine second attempt gets a
		// fresh StageStart and appends. Assigning into a map keyed by stage name
		// would keep only the final attempt, and since the run totals are now
		// summed from THIS map, every earlier attempt's spend would disappear
		// from estimated_cost_usd — reintroducing the bias-calibration-low
		// defect this issue exists to remove, on exactly the expensive runs
		// (the ones that had to backtrack) where accuracy matters most.
		acc := perStageTokens[stageName]
		acc.Input += sr.InputTokens - sr.CacheRead // actual non-cached input tokens
		acc.Output += sr.OutputTokens
		acc.CacheRead += sr.CacheRead
		acc.CacheCreation += sr.CacheCreation
		acc.CostUSD += sr.CostUSD
		// OR, never assign: if ANY folded occurrence of this stage was
		// unstamped, the accumulated cost_usd above is tainted by a
		// placeholder-zero contribution even when a later retry resolved
		// cleanly (#585, #588). Losing the flag on a subsequent stamped
		// attempt would make the fold look more honest than the sum it
		// actually is.
		acc.CostUnstamped = acc.CostUnstamped || sr.CostUnstamped
		// WEAKEST WINS, never assign (#682): the accumulated cost_usd above
		// sums every occurrence, so a stage folded from a native attempt and a
		// computed attempt is now PART measured, part estimated — reporting
		// "native" for that sum would claim more confidence than the whole
		// actually earned. foldCostSource ranks native > computed > unknown
		// and keeps the lower rank, one priority level above CostUnstamped's
		// OR-fold just above.
		acc.CostSource = foldCostSource(acc.CostSource, sr.CostSource)
		acc.Adapter = stageAdapter
		// Assign, like Adapter and for the same reason — see the field's doc.
		acc.Model = stageModel

		// Cache hit rate: cache_read / (input + cache_read), recomputed from the
		// accumulated totals so it describes the stage as a whole rather than
		// only its last attempt.
		if combined := acc.Input + acc.CacheRead; combined > 0 {
			rate := float64(acc.CacheRead) / float64(combined)
			acc.CacheHitRate = &rate
		}

		perStageTokens[stageName] = acc
	}

	for _, skipped := range snap.SkippedStages {
		stages[skipped] = V2StageDetail{
			Status: "skipped",
			// A skipped stage can still hold phase records — the tracker
			// auto-skips registry phases — so carry them rather than dropping
			// the one signal that says the skip was recorded, not silent.
			Phases: phasesByStage[string(skipped)],
		}
	}

	// If there's a global error but no specific stage error, attach to the last stage
	if errMsg != "" && !success {
		if snap.Stage != "" {
			stageName := string(snap.Stage)
			if detail, ok := stages[stageName]; ok {
				detail.Status = "failed"
				detail.Error = errMsg
				stages[stageName] = detail
			} else {
				// Stage failed before CompletedStages got an entry — synthesize
				// a minimal failed detail so the timeline isn't lost.
				failedDetail := V2StageDetail{
					Status:          "failed",
					StartedAt:       snap.StageStart.Format(time.RFC3339),
					Error:           errMsg,
					PerformanceMode: snap.StageModes[stageName],
					ExecutionPath:   snap.StageExecutionPaths[stageName],
					PuntReason:      snap.StagePuntReasons[stageName],
				}
				snap.StageProviderAuth[stageName].apply(&failedDetail)
				stages[stageName] = failedDetail

				// Synthesize the matching perStageTokens entry from the
				// terminating stage's ground-truth token/cost data (Issue
				// #146) so tokens.per_stage and tokens.estimated_cost_usd
				// aren't silently missing this stage's spend.
				if sr, ok := snap.TerminatingStageTokens[stageName]; ok {
					var cacheHitRate *float64
					if sr.InputTokens > 0 {
						rate := float64(sr.CacheRead) / float64(sr.InputTokens)
						cacheHitRate = &rate
					}
					stageAdapter := snap.StageAdapters[stageName]
					if stageAdapter == "" {
						stageAdapter = input.DefaultAdapter
					}
					perStageTokens[stageName] = V2StageTokens{
						Input:         sr.InputTokens - sr.CacheRead,
						Output:        sr.OutputTokens,
						CacheRead:     sr.CacheRead,
						CacheCreation: sr.CacheCreation,
						CostUSD:       sr.CostUSD,
						CacheHitRate:  cacheHitRate,
						Adapter:       stageAdapter,
						// Same source as the accumulate path above (#1213). A
						// stage that failed on its terminating attempt still
						// spent tokens on a known model, and a calibration
						// corpus that silently omits the expensive failures is
						// biased in the direction that matters most.
						Model: snap.StageModels[stageName],
						// RecordTerminatingStageTokens has no costSource
						// parameter today (#682, same known gap as
						// costUnstamped below), so this is always "" on this
						// path — carried through for struct-literal
						// completeness so a future caller that DOES pass one
						// is not silently dropped here.
						CostSource: sr.CostSource,
						// RecordTerminatingStageTokens has no costUnstamped
						// parameter today, so this is always false on this
						// path — carried through for struct-literal
						// completeness so a future caller that DOES pass one
						// is not silently dropped here (#585, #588).
						CostUnstamped: sr.CostUnstamped,
					}
				}
			}
		}
	}

	// Attach per-stage output tails (Issue #3001) — captured by the runtime
	// ring buffer at terminal failure. Only populates fields on stages we
	// already know about; missing stages are left absent (no synthesis).
	for stageName, tail := range input.StageOutputTails {
		if tail == "" {
			continue
		}
		if detail, ok := stages[stageName]; ok {
			detail.LastOutputLines = tail
			stages[stageName] = detail
		}
	}

	// Attach per-stage failure_category overrides (Issue #3005). Mirrors the
	// output-tails pattern: only populates fields on existing stages.
	for stageName, category := range input.StageFailureCategories {
		if category == "" {
			continue
		}
		if detail, ok := stages[stageName]; ok {
			detail.FailureCategory = category
			stages[stageName] = detail
		}
	}

	// Attach per-stage gate_results (Issue #3266). Mirrors the output-tails
	// pattern: only populates fields on existing stages.
	for stageName, gateResults := range snap.StageGateResults {
		if len(gateResults) == 0 {
			continue
		}
		if detail, ok := stages[stageName]; ok {
			copied := make([]StageGateResult, len(gateResults))
			copy(copied, gateResults)
			detail.GateResults = copied
			stages[stageName] = detail
		}
	}

	// Attach per-stage anomalies (Issue #3267). Same pattern.
	for stageName, anomalies := range snap.StageAnomalies {
		if len(anomalies) == 0 {
			continue
		}
		if detail, ok := stages[stageName]; ok {
			copied := make([]Anomaly, len(anomalies))
			copy(copied, anomalies)
			detail.Anomalies = copied
			stages[stageName] = detail
		}
	}

	// Attach per-stage recovery attempts (Issue #3268). Same pattern.
	for stageName, attempts := range snap.StageRecoveryAttempts {
		if len(attempts) == 0 {
			continue
		}
		if detail, ok := stages[stageName]; ok {
			copied := make([]RecoveryAttempt, len(attempts))
			copy(copied, attempts)
			detail.RecoveryAttempts = copied
			stages[stageName] = detail
		}
	}

	// Attach per-stage context-window telemetry (#1653). Same pattern.
	for stageName, sc := range snap.StageContexts {
		if detail, ok := stages[stageName]; ok {
			applyStageContext(&detail, sc)
			stages[stageName] = detail
		}
	}

	// Nullable string pointers for size/type
	var sizePtr, typePtr *string
	sizeSource := input.SizeSource
	if input.Size != "" {
		sizePtr = &input.Size
	} else {
		// A source for a size that is not there names the provenance of
		// nothing, and reads to a consumer scanning populated fields as a
		// record that has a size. The two are written together or not at all.
		sizeSource = ""
	}
	if input.IssueType != "" {
		typePtr = &input.IssueType
	}

	skipStages := input.SkipStages
	if skipStages == nil {
		skipStages = []string{}
	}

	routingPath := input.RoutingPath
	if routingPath == "" {
		routingPath = "standard"
	}

	// Compute token totals from per-stage data rather than global accumulators.
	// This ensures interim records (written mid-pipeline after N completed stages)
	// always reflect the correct accumulated values for those N stages.
	accInput, accOutput, accCacheRead, accCacheCreation, accCostUSD, accCostUnstamped := computeAccumulatedTokens(perStageTokens)

	// Bump schema_version to "3" when V3-only fields are populated (Issue #3001).
	schemaVersion := "2"
	if input.TerminalFailureKind != "" || hasOutputTails(stages) {
		schemaVersion = "3"
	}

	rec := V2RunRecord{
		SchemaVersion: schemaVersion,
		RecordType:    "run",
		IssueNumber:   snap.IssueNumber,
		RunID:         snap.RunID,
		Repo:          snap.Repo,
		// The remote run request's pin (#1656), never rewritten by a hop.
		RequestedAdapter: snap.RequestedAdapter,
		RequestedModel:   snap.RequestedModel,
		Visibility:       snap.Visibility,
		Title:            input.Title,
		Branch:           branch,
		BaseBranch:       baseBranch,
		ExecutionMode:    "automatic",
		StartedAt:        startedAt,
		CompletedAt:      now.Format(time.RFC3339),
		TotalDuration:    durationMs,
		Outcome:          outcome,
		// Issue body captured at pickup (#183). Bounded here as a safety net in
		// case a caller (e.g. the IPC path reading a runtime state the extension
		// populated) supplies an unbounded value; the pickup capture already caps
		// it. 8192 matches the platform issueBody .max(8192) telemetry bound.
		Body:          clipHistoryRunes(input.Body, v2RunBodyMax),
		Labels:        input.Labels,
		Size:          sizePtr,
		SizeSource:    sizeSource,
		PlannerSize:   input.PlannerSize,
		Type:          typePtr,
		Stages:        stages,
		HandoffEvents: snap.HandoffEvents,
		PlannedFiles:  readPlannedFiles(hw.root, snap.IssueNumber),
		Backtracks:    snap.Backtracks,
		Tokens: V2Tokens{
			TotalInput:         accInput,
			TotalOutput:        accOutput,
			TotalCacheRead:     accCacheRead,
			TotalCacheCreation: accCacheCreation,
			EstimatedCostUSD:   accCostUSD,
			CostUnstamped:      accCostUnstamped,
			PerStage:           perStageTokens,
		},
		Files: V2Files{},
		Routing: V2Routing{
			ComplexityScore: input.ComplexityScore,
			Path:            routingPath,
			SkipStages:      skipStages,
			ChangeClass:     input.ChangeClass,
		},
		BudgetEstimate:      input.BudgetEstimate,
		IsRecovery:          input.IsRecovery,
		TerminalFailureKind: input.TerminalFailureKind,
		// Only meaningful next to a kind: a successful run carries no detail.
		TerminalFailureDetail: clipHistoryRunesTail(input.TerminalFailureDetail, TerminalFailureDetailMax),
		OutcomeType:           input.OutcomeType,
		PerformanceMode:       dominantPerformanceMode(stages),
		RecordedAt:            now.Format(time.RFC3339),
		ToolCalls:             input.ToolCalls,
	}
	reviews, err := ReviewUsageForRun(hw.root, snap.RunID)
	if err != nil && hw.dir != "" {
		log.Printf("history: run %s's record may be missing what its reviewers cost: %v", snap.RunID, err)
	}
	rec.Reviews = reviews
	if snap.ActualLinesChanged != nil {
		lines := *snap.ActualLinesChanged
		rec.ActualLinesChanged = &lines
		rec.OutcomePrediction = &OutcomePrediction{
			ActualSize: actualsize.LearningBucket(hw.root, lines),
		}
	}
	// Set the canonical tries-until-green only when the run actually retried,
	// escalated, or looped — a clean run omits it (readers default to 1). #4172.
	if a := ComputeAttemptsUntilSuccess(snap.RalphIterations, snap.RetryCount, len(snap.EscalationHistory)); a > 1 {
		rec.AttemptsUntilSuccess = a
	}
	return rec
}

// ComputeAttemptsUntilSuccess returns the canonical "tries until green" count for
// a run (Issue #4172): the first attempt, plus every stage retry, plus every
// model escalation, plus each extra Ralph iteration (iterations beyond the first,
// summed across stages). A clean run with no retries/escalations/Ralph loops
// returns 1. Pure and deterministic — no dependency on clock or state mutation.
func ComputeAttemptsUntilSuccess(ralphIterations map[string]int, retryCount, escalationCount int) int {
	attempts := 1 + retryCount + escalationCount
	for _, iters := range ralphIterations {
		if iters > 1 {
			attempts += iters - 1
		}
	}
	return attempts
}

// hasOutputTails reports whether any stage carries a non-empty
// LastOutputLines field (Issue #3001 — V3 schema marker).
func hasOutputTails(stages map[string]V2StageDetail) bool {
	for _, s := range stages {
		if s.LastOutputLines != "" {
			return true
		}
	}
	return false
}

// dominantPerformanceMode returns the most common non-empty PerformanceMode
// across all stages, used to derive the run-level performance_mode field
// (Issue #3218). Returns empty string when no stage has a mode set.
func dominantPerformanceMode(stages map[string]V2StageDetail) string {
	counts := map[string]int{}
	for _, s := range stages {
		if s.PerformanceMode != "" {
			counts[s.PerformanceMode]++
		}
	}
	best := ""
	bestCount := 0
	// Deterministic winner order: maximum > elevated > efficiency
	for _, mode := range []string{"maximum", "elevated", "efficiency"} {
		if counts[mode] > bestCount {
			best = mode
			bestCount = counts[mode]
		}
	}
	return best
}

// indexEntryKey mirrors runRecordKey for an already-projected index entry, so
// the index can be de-duplicated by run identity. The index carries run_id
// (additive field) on records written since Issue #313; older entries fall back
// to issue+started_at.
func indexEntryKey(e V2IndexEntry) string {
	if e.RunID != "" {
		return "run:" + e.RunID
	}
	return fallbackRunKey(e.IssueNumber, e.StartedAt)
}

// buildIndexEntry projects a run record onto its index entry.
func buildIndexEntry(record V2RunRecord) V2IndexEntry {
	stageCount := 0
	for _, stage := range record.Stages {
		if stage.Status == "complete" || stage.Status == "skipped" {
			stageCount++
		}
	}
	return V2IndexEntry{
		IssueNumber:            record.IssueNumber,
		RunID:                  record.RunID,
		Title:                  record.Title,
		Outcome:                record.Outcome,
		OutcomeType:            record.OutcomeType,
		TerminalFailureKind:    record.TerminalFailureKind,
		IsRecovery:             record.IsRecovery,
		PerformanceMode:        record.PerformanceMode,
		CostUSD:                record.Tokens.EstimatedCostUSD,
		TotalInputTokens:       record.Tokens.TotalInput,
		TotalOutputTokens:      record.Tokens.TotalOutput,
		TotalCacheReadTokens:   record.Tokens.TotalCacheRead,
		TotalCacheCreateTokens: record.Tokens.TotalCacheCreation,
		DurationMs:             record.TotalDuration,
		StageCount:             stageCount,
		RecordRichness:         recordRichness(record),
		StartedAt:              record.StartedAt,
		RecordedAt:             record.RecordedAt,
		Labels:                 record.Labels,
		Size:                   record.Size,
		Type:                   record.Type,
		Branch:                 record.Branch,
	}
}

// readIndex loads index.json. It returns a fresh empty index when the file is
// absent, and (false) when the file exists but is unparseable or uses an older
// projection schema — signaling the caller to rebuild from the JSONL source of
// truth rather than silently discarding fields added to the index.
func (hw *HistoryWriter) readIndex() (V2Index, bool) {
	fresh := V2Index{SchemaVersion: historyIndexSchemaVersion, Entries: []V2IndexEntry{}}
	data, err := os.ReadFile(filepath.Join(hw.dir, "index.json"))
	if err != nil {
		return fresh, os.IsNotExist(err) // missing == clean start; other errors == "rebuild"
	}
	var existing V2Index
	if json.Unmarshal(data, &existing) == nil && existing.SchemaVersion == historyIndexSchemaVersion {
		if existing.Entries == nil {
			existing.Entries = []V2IndexEntry{}
		}
		return existing, true
	}
	return fresh, false
}

// updateIndexLocked de-duplicates the index by run key, prepends the new
// entry (most-recent-first), and writes back atomically (temp file + rename).
// The caller MUST hold the directory coordinator lock so the read-modify-write
// cannot interleave with a concurrent completion (Issue #313 — torn index.json).
//
// When the existing index is present but unparseable, the entries are REBUILT
// from the daily JSONL files (the append-only source of truth) instead of
// silently starting fresh — automating the rebuild an operator previously did
// by hand.
func (hw *HistoryWriter) updateIndexLocked(record V2RunRecord) error {
	indexPath := filepath.Join(hw.dir, "index.json")

	idx, ok := hw.readIndex()
	if !ok {
		// Existing index is corrupt: reconstruct entries from the JSONL records.
		idx = V2Index{SchemaVersion: historyIndexSchemaVersion, Entries: hw.rebuildIndexEntriesFromJSONL()}
	}

	entry := buildIndexEntry(record)
	key := indexEntryKey(entry)

	// Drop any prior entry for this run (an upgrade replacing a leaner record,
	// or a re-open of the JSONL that already contained it) so the index holds
	// exactly one entry per run.
	deduped := idx.Entries[:0]
	for _, e := range idx.Entries {
		if indexEntryKey(e) == key {
			continue
		}
		deduped = append(deduped, e)
	}
	idx.Entries = append([]V2IndexEntry{entry}, deduped...)
	idx.TotalRuns = len(idx.Entries)
	idx.UpdatedAt = time.Now().Format(time.RFC3339)

	return writeIndexAtomic(indexPath, idx)
}

// writeIndexAtomic marshals and writes the index via a temp file + rename so a
// reader never observes a partially written index.json.
func writeIndexAtomic(indexPath string, idx V2Index) error {
	outData, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal index: %w", err)
	}
	tmpPath := indexPath + ".tmp"
	if err := os.WriteFile(tmpPath, outData, 0644); err != nil {
		return fmt.Errorf("write tmp index: %w", err)
	}
	if err := os.Rename(tmpPath, indexPath); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("rename index: %w", err)
	}
	return nil
}

// rebuildIndexEntriesFromJSONL reconstructs the index entry list from every
// daily JSONL file on disk — the append-only records are the source of truth.
// Records are de-duplicated by run key (richest wins) and returned
// most-recent-first, matching the live prepend ordering.
func (hw *HistoryWriter) rebuildIndexEntriesFromJSONL() []V2IndexEntry {
	records := dedupeRichestByKey(hw.readAllDailyRecords())
	// readAllDailyRecords returns oldest-first; reverse into most-recent-first.
	entries := make([]V2IndexEntry, 0, len(records))
	for i := len(records) - 1; i >= 0; i-- {
		entries = append(entries, buildIndexEntry(records[i]))
	}
	return entries
}

// ReadRecentV2 reads the last N V2RunRecords from daily YYYY-MM-DD.jsonl files.
// It reads up to days most recent daily files (defaults to 7 when days <= 0).
// Returns records in chronological order (oldest first).
// Skips malformed JSON lines.
func (hw *HistoryWriter) ReadRecentV2(n int, days int) ([]V2RunRecord, error) {
	if days <= 0 {
		days = 7
	}

	entries, err := os.ReadDir(hw.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read history dir: %w", err)
	}

	// Collect daily JSONL filenames (YYYY-MM-DD.jsonl) sorted descending.
	var dailyFiles []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if len(name) == len("2006-01-02.jsonl") && strings.HasSuffix(name, ".jsonl") {
			// Validate it looks like a date file (not index.json, a sidecar, etc.)
			base := strings.TrimSuffix(name, ".jsonl")
			if len(base) == 10 && base[4] == '-' && base[7] == '-' {
				dailyFiles = append(dailyFiles, name)
			}
		}
	}

	// Sort descending (most recent first) — lexicographic works for YYYY-MM-DD.
	for i := 0; i < len(dailyFiles); i++ {
		for j := i + 1; j < len(dailyFiles); j++ {
			if dailyFiles[i] < dailyFiles[j] {
				dailyFiles[i], dailyFiles[j] = dailyFiles[j], dailyFiles[i]
			}
		}
	}

	// Read up to `days` files.
	if len(dailyFiles) > days {
		dailyFiles = dailyFiles[:days]
	}

	// Reverse to ascending order so we read oldest-first files, preserving
	// chronological order within the final slice.
	for i, j := 0, len(dailyFiles)-1; i < j; i, j = i+1, j-1 {
		dailyFiles[i], dailyFiles[j] = dailyFiles[j], dailyFiles[i]
	}

	var records []V2RunRecord
	for _, fname := range dailyFiles {
		filePath := filepath.Join(hw.dir, fname)
		data, err := os.ReadFile(filePath)
		if err != nil {
			continue // Skip unreadable files
		}
		for _, line := range splitLines(data) {
			if len(line) == 0 {
				continue
			}
			var rec V2RunRecord
			if err := json.Unmarshal(line, &rec); err != nil {
				continue // Skip malformed lines
			}
			records = append(records, rec)
		}
	}

	// Collapse any duplicate records for a run to the single richest one
	// (Issue #313), so a consumer never sees a degraded skeleton buried under —
	// or shadowing — the authoritative record, even on history files that were
	// written before the single-flight writer landed.
	records = dedupeRichestByKey(records)

	// Trim to last N records if n > 0.
	if n > 0 && len(records) > n {
		records = records[len(records)-n:]
	}
	return records, nil
}

// readAllDailyRecords reads every daily YYYY-MM-DD.jsonl file in the history
// directory (no day window), oldest-first, skipping malformed lines. Used to
// rebuild the index from the append-only source of truth (Issue #313).
func (hw *HistoryWriter) readAllDailyRecords() []V2RunRecord {
	entries, err := os.ReadDir(hw.dir)
	if err != nil {
		return nil
	}
	var dailyFiles []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if len(name) == len("2006-01-02.jsonl") && strings.HasSuffix(name, ".jsonl") {
			base := strings.TrimSuffix(name, ".jsonl")
			if len(base) == 10 && base[4] == '-' && base[7] == '-' {
				dailyFiles = append(dailyFiles, name)
			}
		}
	}
	// Ascending (oldest-first) — lexicographic works for YYYY-MM-DD.
	for i := 0; i < len(dailyFiles); i++ {
		for j := i + 1; j < len(dailyFiles); j++ {
			if dailyFiles[i] > dailyFiles[j] {
				dailyFiles[i], dailyFiles[j] = dailyFiles[j], dailyFiles[i]
			}
		}
	}
	var records []V2RunRecord
	for _, fname := range dailyFiles {
		data, err := os.ReadFile(filepath.Join(hw.dir, fname))
		if err != nil {
			continue
		}
		for _, line := range splitLines(data) {
			if len(line) == 0 {
				continue
			}
			var rec V2RunRecord
			if err := json.Unmarshal(line, &rec); err != nil {
				continue
			}
			records = append(records, rec)
		}
	}
	return records
}

// dedupeRichestByKey collapses records that share a run key to a single record,
// keeping the richest (most stages); on a tie the later record wins (freshest
// among equally complete). Input order is otherwise preserved by keeping each
// run at the position of its first occurrence (Issue #313).
func dedupeRichestByKey(records []V2RunRecord) []V2RunRecord {
	if len(records) < 2 {
		return records
	}
	pos := make(map[string]int, len(records)) // key -> index in out
	out := make([]V2RunRecord, 0, len(records))
	for _, rec := range records {
		key := runRecordKey(rec)
		if i, ok := pos[key]; ok {
			if recordRichness(rec) >= recordRichness(out[i]) {
				out[i] = rec // upgrade in place (>= keeps the freshest on ties)
			}
			continue
		}
		pos[key] = len(out)
		out = append(out, rec)
	}
	return out
}

func splitLines(data []byte) [][]byte {
	var lines [][]byte
	start := 0
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' {
			lines = append(lines, data[start:i])
			start = i + 1
		}
	}
	if start < len(data) {
		lines = append(lines, data[start:])
	}
	return lines
}

// ExtractSizeFromLabels extracts the XS/S/M/L/XL size bucket from a `size:*`
// label. Returns "" when no size label is present, which leaves
// V2RunRecord.Size null.
//
// Size is the JOIN KEY the pre-flight cost estimator matches run history on
// (#112) — a wrong bucket poisons calibration for every future run of that
// size, an absent one only skips this record — so an unrecognized value never
// falls back to a default here. The consumer tolerates the absence instead.
func ExtractSizeFromLabels(labels []string) string {
	for _, l := range labels {
		lower := strings.ToLower(strings.TrimSpace(l))
		if !strings.HasPrefix(lower, "size:") {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(strings.TrimPrefix(lower, "size:"))) {
		case "XS":
			return "XS"
		case "S":
			return "S"
		case "M":
			return "M"
		case "L":
			return "L"
		case "XL":
			return "XL"
		}
	}
	return ""
}

// ExtractTypeFromLabels extracts the issue type from labels.
func ExtractTypeFromLabels(labels []string) string {
	for _, l := range labels {
		lower := strings.ToLower(l)
		if lower == "bug" || lower == "type:bug" {
			return "bug"
		}
		if lower == "enhancement" || lower == "type:feature" || lower == "feature" {
			return "feature"
		}
		if strings.HasPrefix(lower, "type:") {
			return strings.TrimPrefix(lower, "type:")
		}
	}
	return ""
}
