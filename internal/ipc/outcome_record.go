package ipc

import (
	"sort"
	"time"

	"github.com/nightgauge/nightgauge/internal/intelligence/learning"
	"github.com/nightgauge/nightgauge/internal/intelligence/routing"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/state"
)

// outcomeDecision is the three-state verdict for whether a terminal pipeline
// event should append a learning/calibration outcome (#304).
//
// Three states, three values — deliberately NOT a bool. "recorded", "skipped
// because the run was a non-failure deferral" and "skipped because the failure
// was environmental" are genuinely different, and collapsing the two skips into
// one `false` is how a caller ends up logging "failed to record" for a run that
// was never supposed to produce a record. The zero value is outcomeUnset so a
// forgotten assignment cannot masquerade as a valid decision.
type outcomeDecision int

const (
	// outcomeUnset is the zero value: no decision was made. Never returned by
	// learningOutcomeFor; present so an uninitialized variable is not silently
	// read as "record it".
	outcomeUnset outcomeDecision = iota
	// outcomeRecord: append the outcome to the learning corpus.
	outcomeRecord
	// outcomeSkipDeferred: the run was a blocked-dependency deferral (#305).
	// A deferral did no work — no model ran, no size signal exists — so booking
	// it as Success:false would poison the reliability loop with a non-failure.
	outcomeSkipDeferred
	// outcomeSkipNetworkUnavailable: the run died to an unreachable network
	// (#3296). Cost/duration/token data from a half-completed network-killed run
	// is environmental noise, not signal about model or stage performance.
	// Exact parity with the Go scheduler's skip in scheduler.go.
	outcomeSkipNetworkUnavailable
	// outcomeSkipEnvironmentHalt: a project-declared preflight.environment
	// check halted the run in Phase 0 (#101). The operator's environment was
	// broken; nothing about the model or the issue was measured. Exact parity
	// with the Go scheduler's skip in scheduler.go.
	outcomeSkipEnvironmentHalt
	// outcomeSkipGatePluginMissing: the stage was stopped before any work
	// because its Claude plugin did not load (#2723). Exact parity with the Go
	// scheduler's skip in scheduler.go.
	outcomeSkipGatePluginMissing
	// outcomeSkipProviderBilling: the provider rejected the stage for billing
	// (#3761); the run measured the account, not the model. Exact parity with
	// the Go scheduler's skip in scheduler.go.
	outcomeSkipProviderBilling
	// outcomeSkipAwaitingApproval: the architecture-approval gate held the run
	// for a human (#2756). A deliberate pause is not a failure. Exact parity
	// with the Go scheduler's skip in scheduler.go.
	outcomeSkipAwaitingApproval
	// outcomeSkipNoOp: the run was booked a partial-delivery no-op (#3487),
	// outcome_type no_op. Every corpus reader counts success:false as a
	// failure. Exact parity with the Go scheduler's skip in scheduler.go.
	outcomeSkipNoOp
)

// String names the decision for logs. Distinct strings per state so a log line
// says which of the two skips happened.
func (d outcomeDecision) String() string {
	switch d {
	case outcomeRecord:
		return "record"
	case outcomeSkipDeferred:
		return "skip-deferred"
	case outcomeSkipNetworkUnavailable:
		return "skip-network-unavailable"
	case outcomeSkipEnvironmentHalt:
		return "skip-environment-halt"
	case outcomeSkipGatePluginMissing:
		return "skip-gate-plugin-missing"
	case outcomeSkipProviderBilling:
		return "skip-provider-billing"
	case outcomeSkipAwaitingApproval:
		return "skip-awaiting-approval"
	case outcomeSkipNoOp:
		return "skip-no-op"
	default:
		return "unset"
	}
}

// learningOutcomeFor derives the learning/calibration outcome for one terminal
// extension-path run from the SAME authoritative V2 run record that is about to
// be written to history (#304). Deriving both sinks from one record is the
// lesson of #261: a second, independently-built "mirror" record drifts.
//
// record is the built (and, for a deferral, already-overridden) run record.
// cls is the run's issue-{N}.json classification — the PREDICTION side of every
// predicted-vs-actual pair below. snap may be nil — every field it contributes
// has a record-derived fallback, so the mapper is exercisable against captured
// fixtures with no live runtime.
//
// Returns the outcome plus the three-state decision. The outcome is only
// meaningful when the decision is outcomeRecord.
func learningOutcomeFor(
	record state.V2RunRecord,
	cls issueClassification,
	sizeRes orchestrator.SizeResolution,
	snap *state.RuntimeState,
	repo string,
	now time.Time,
) (learning.Outcome, outcomeDecision) {
	// Read the deferral off the record rather than re-deriving it from the
	// notifyComplete params: #305 owns that classification, and reading its
	// result means this follows any change there instead of drifting from it.
	if record.OutcomeType == orchestrator.OutcomeTypeDeferred {
		return learning.Outcome{}, outcomeSkipDeferred
	}
	if record.OutcomeType == orchestrator.OutcomeTypeAwaitingApproval {
		return learning.Outcome{}, outcomeSkipAwaitingApproval
	}
	if record.OutcomeType == orchestrator.OutcomeTypeNoOp {
		return learning.Outcome{}, outcomeSkipNoOp
	}
	if record.TerminalFailureKind == orchestrator.TerminalKindNetworkUnavailable {
		return learning.Outcome{}, outcomeSkipNetworkUnavailable
	}
	if record.TerminalFailureKind == orchestrator.TerminalKindEnvironmentHalt {
		return learning.Outcome{}, outcomeSkipEnvironmentHalt
	}
	if record.TerminalFailureKind == orchestrator.TerminalKindGatePluginMissing {
		return learning.Outcome{}, outcomeSkipGatePluginMissing
	}
	if record.TerminalFailureKind == orchestrator.TerminalKindProviderBilling {
		return learning.Outcome{}, outcomeSkipProviderBilling
	}

	// Post-#266 ground truth: the record's outcome is authoritative (a run whose
	// PR merged is "complete" even if a late per-stage kill reported failure).
	success := record.Outcome == "complete"
	// The issue's model:* labels (#8), parsed by the same rule the resolvers
	// apply, so a forced row is attributed on this writer too.
	labels, _ := routing.ParseModelLabels(cls.Labels)

	return learning.Outcome{
		IssueNumber: record.IssueNumber,
		Repo:        resolveOutcomeRepo(record, repo),
		// PREDICTED vs ACTUAL, through the SAME helpers the corpus's other
		// writer (Scheduler.recordOutcome) uses — see
		// internal/orchestrator/outcome_semantics.go for the three rules and why
		// each holds. Both readers test the two halves for equality, so a pair
		// written in two vocabularies reports a *measured* 0% forever, and a
		// fabricated half is counted as a measurement of nothing.
		//
		// ActualSize comes from the pre-merge line count captured on RuntimeState
		// at pr-create exit and projected onto the built run record. It is absent
		// when that stage never ran; it is never re-derived from the size:* input.
		//
		// The size comes in as a RESOLUTION, produced by the same
		// orchestrator.RunSizeResolution the scheduler calls — board Size field
		// → size:* label → the planner's own assessment → the estimator (#1515).
		// The board term is empty on this path and always will be under the
		// current wire contract: issue-{N}.json carries `labels` and `routing`,
		// never the board field. Resolving it here instead of accepting the
		// caller's resolution is how the two writers ended up keying one corpus
		// field's presence on two different sources.
		PredictedSize:       orchestrator.OutcomePredictedSize(sizeRes, cls.ComplexityScore),
		SizeSource:          orchestrator.OutcomeSizeSource(sizeRes, cls.ComplexityScore),
		ActualSize:          measuredActualSize(record),
		PredictedModel:      orchestrator.OutcomeModelBand(cls.PredictedModel),
		ActualModel:         servedDevModel(record, snap, cls.PredictedModel),
		ModelOverrideSource: labels.Source(),
		ModelOverrideLabel:  labels.Label,
		Success:             success,
		DurationMs:          record.TotalDuration,
		InputTokens:         record.Tokens.TotalInput,
		OutputTokens:        record.Tokens.TotalOutput,
		CostUSD:             record.Tokens.EstimatedCostUSD,
		ComplexityScore:     record.Routing.ComplexityScore,
		FailedStage:         failedStageFor(record, snap, success),
		TerminalKind:        orchestrator.OutcomeTerminalKind(success, record.TerminalFailureKind),
		PredictedSize5:      orchestrator.OutcomePredictedSize5(sizeRes, cls.ComplexityScore),
		CompletedAt:         completedAtFor(record, now),
	}, outcomeRecord
}

func measuredActualSize(record state.V2RunRecord) string {
	if record.OutcomePrediction == nil {
		return ""
	}
	return record.OutcomePrediction.ActualSize
}

// outcomePredictionFrom projects the outcome's predicted-vs-actual routing
// fields onto the run record, mirroring what scheduler.recordOutcome returns to
// recordV2History. One derivation, both sinks.
func outcomePredictionFrom(o learning.Outcome) *state.OutcomePrediction {
	return &state.OutcomePrediction{
		PredictedSize:       o.PredictedSize,
		ActualSize:          o.ActualSize,
		PredictedModel:      o.PredictedModel,
		ActualModel:         o.ActualModel,
		ModelOverrideSource: o.ModelOverrideSource,
		ModelOverrideLabel:  o.ModelOverrideLabel,
	}
}

// resolveOutcomeRepo prefers the record's resolved repo and falls back to the
// repo the extension named on the wire.
func resolveOutcomeRepo(record state.V2RunRecord, repo string) string {
	if record.Repo != "" {
		return record.Repo
	}
	return repo
}

// servedDevModel resolves the model the run's IMPLEMENTATION stage actually
// served, normalized onto its registry band. Returns "" when that stage never
// ran or reported no model — an honest unknown the caller logs about, and one
// every reader excludes from its denominator.
//
// `predicted` is the pair's other half, and it is an INPUT because the served
// value can be an adapter's concrete id whose provider serves several bands
// (codex gpt-5.6-sol is both opus and fable). Collapsing that to its strongest
// band books a MISS for a run served exactly as predicted — see
// orchestrator.OutcomeActualBand.
//
// Apples to apples: the prediction half of this pair is the router's
// pickup_recommendation.dev_model, which is a recommendation FOR feature-dev.
// This field used to be the served model of whichever stage dominated the run's
// COST — a different quantity. On this machine's real history the dominant-cost
// stage is feature-dev in well under half of runs, so a run that died in
// issue-pickup on opus booked a routing MISS against a dev-stage prediction for
// a stage that never ran, and no routing improvement could move it. The
// mismatch is invisible today only because model diversity is nil — i.e. it
// would surface exactly when the routing feature the corpus exists to calibrate
// started being used.
//
// The record is the authority (it is the same artifact notifyComplete is about
// to write, and its per-stage model_selection already carries the #91 CLI
// refusal-fallback served model); the runtime is the fallback for a snapshot
// that observed a dev-stage refusal swap the record has not yet absorbed.
func servedDevModel(record state.V2RunRecord, snap *state.RuntimeState, predicted string) string {
	return orchestrator.OutcomeActualBand(rawServedDevModel(record, snap), predicted)
}

// rawServedDevModel is servedDevModel BEFORE the band normalization — the id
// the implementation stage actually reported, or "" when it reported none.
//
// The diagnostic needs it because those two inputs produce the same empty band
// for different reasons: "the stage reported nothing" and "the stage served an
// id the registry has no band for" (every gemini / lm-studio / ollama run, and
// a codex id the registry does not carry). Logging one sentence for both told
// exactly the operators with the second problem that their stage never ran.
func rawServedDevModel(record state.V2RunRecord, snap *state.RuntimeState) string {
	if m := stageModel(record, string(orchestrator.OutcomeModelStage)); m != "" {
		return m
	}
	return orchestrator.OutcomeServedDevModel(snap)
}

// sortedStageNames returns the record's stage names in a stable order.
func sortedStageNames(record state.V2RunRecord) []string {
	names := make([]string, 0, len(record.Stages))
	for name := range record.Stages {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func stageModel(record state.V2RunRecord, stage string) string {
	if stage == "" {
		return ""
	}
	detail, ok := record.Stages[stage]
	if !ok || detail.ModelSelection == nil {
		return ""
	}
	return detail.ModelSelection.Model
}

// failedStageFor names the stage a failed run died in — empty on success, as on
// the Go path. Prefers the live runtime's terminal stage; falls back to the
// record's own failed stage (sorted for determinism) so a captured record maps
// identically with no runtime, and to orchestrator.FailedStagePreDispatch when
// no stage is known (#3687).
func failedStageFor(record state.V2RunRecord, snap *state.RuntimeState, success bool) string {
	if success {
		return ""
	}
	if snap != nil && snap.Stage != "" {
		return string(snap.Stage)
	}
	for _, name := range sortedStageNames(record) {
		if record.Stages[name].Status == "failed" {
			return name
		}
	}
	return orchestrator.FailedStagePreDispatch
}

// completedAtFor parses the record's completion timestamp so the corpus entry
// and the history record agree to the second. Falls back to now when the record
// carries no parseable timestamp — never the zero time, which would sort every
// such outcome to the front of the corpus.
func completedAtFor(record state.V2RunRecord, now time.Time) time.Time {
	if record.CompletedAt != "" {
		if t, err := time.Parse(time.RFC3339, record.CompletedAt); err == nil {
			return t
		}
	}
	return now
}
