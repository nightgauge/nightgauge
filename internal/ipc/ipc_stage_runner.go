package ipc

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/nightgauge/nightgauge/internal/intelligence/tokens"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/state"
)

// IpcStageRunner routes stage execution through the TypeScript SkillRunner
// via the IPC pipeline.runStage event + pipeline.stageResult request.
//
// Flow:
//  1. Go emits "pipeline.runStage" event with RunStageParams
//  2. TypeScript SkillRunner spawns Claude CLI, streams output
//  3. TypeScript sends "pipeline.stageResult" request with StageResultParams
//  4. Go receives result, evaluates model escalation on failure, and returns to scheduler
type IpcStageRunner struct {
	server      *Server
	retryEngine *orchestrator.RetryEngine // Evaluates model escalation on stage failures

	// AutonomousMode indicates the pipeline is driven by the autonomous scheduler.
	// When true, the TS SkillRunner uses escalation+pause on stall instead of
	// silent kill. Set by the autonomous scheduler when wiring up the IPC runner.
	// Issue #2656.
	AutonomousMode bool

	// pendingResults holds channels waiting for stage results.
	// Keyed by "issueNumber#stage".
	pendingResults map[string]chan StageResultParams
	// pendingRefs names each pending stage's run. By channel, because two
	// repositories can share an issue number and so a pendingResults key.
	pendingRefs map[chan StageResultParams]orchestrator.RunRef
	mu          sync.Mutex
}

// NewIpcStageRunner creates an IPC-backed stage runner.
// engine may be nil (escalation evaluation is skipped when nil).
func NewIpcStageRunner(srv *Server, engine *orchestrator.RetryEngine) *IpcStageRunner {
	return &IpcStageRunner{
		server:         srv,
		retryEngine:    engine,
		pendingResults: make(map[string]chan StageResultParams),
		pendingRefs:    make(map[chan StageResultParams]orchestrator.RunRef),
	}
}

// pendingRuns lists the stages waiting on the bridge (#3477).
func (r *IpcStageRunner) pendingRuns() []orchestrator.RunRef {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]orchestrator.RunRef, 0, len(r.pendingRefs))
	for _, ref := range r.pendingRefs {
		out = append(out, ref)
	}
	return out
}

// RunStage implements orchestrator.StageRunner by sending the stage to TypeScript
// via IPC and waiting for the result.
func (r *IpcStageRunner) RunStage(ctx context.Context, params orchestrator.StageRunParams) (*orchestrator.StageRunResult, error) {
	// The run identity is asserted at the dispatch boundary — before the
	// pending channel is registered and before pipeline.runStage is emitted
	// (ADR-017 step 0b). The scheduler mints the id before it can reach a
	// stage, so this is unreachable by construction; it is here because the
	// alternative failure mode is silent, both today and after step 4.
	//
	// TODAY, an empty id dispatched down the Go-scheduler IPC path costs the
	// stage its lifecycle trace: `runId` reaches the extension's spawn call,
	// which hands it to the SDK TraceRecorder; with nothing there the recorder
	// falls back to `run-state.json` and, when that does not resolve either,
	// disables itself as a silent no-op (skillRunner.ts:3013-3019). The stage
	// runs, burns its tokens, and writes no trace.
	//
	// ONCE Decision 3's `run_id_required` lands (step 4), the same empty
	// dispatch would additionally have every notifyPhaseTransition and
	// notifyStageProgress call for that stage hard-rejected by the server and
	// swallowed by PipelineBridge's bare `.catch(warn)` — phase markers and live
	// progress gone with no error anywhere. This assertion pre-empts both.
	// Failing at t=0 costs nothing: no child process has spawned.
	if params.RunID == "" {
		return &orchestrator.StageRunResult{ExitCode: 1}, fmt.Errorf(
			"run identity missing at stage dispatch (issue #%d, stage %s) — ADR-017 step 0b: a stage may not be dispatched without the run id its progress and phase calls will be booked under",
			params.IssueNumber, params.Stage,
		)
	}

	key := fmt.Sprintf("%d#%s", params.IssueNumber, params.Stage)

	// Create pending result channel
	ch := make(chan StageResultParams, 1)
	r.mu.Lock()
	r.pendingResults[key] = ch
	if r.pendingRefs == nil {
		r.pendingRefs = make(map[chan StageResultParams]orchestrator.RunRef)
	}
	r.pendingRefs[ch] = orchestrator.RunRef{Repo: params.Repo, Issue: params.IssueNumber}
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		delete(r.pendingResults, key)
		delete(r.pendingRefs, ch)
		r.mu.Unlock()
	}()

	// Build RunStageParams for TypeScript.
	//
	// Model is the authoritative dispatch tier (#340) — resolveDispatchModel
	// has already applied escalation, sticky downgrades and every floor, and
	// the TS SkillRunner spawns on it verbatim. params.Prompt is deliberately
	// NOT forwarded: the extension composes its own prompt on this path (see
	// RunStageParams), and a field nobody reads cannot be distinguished from
	// one that broke.
	ipcParams := RunStageParams{
		Stage:       string(params.Stage),
		IssueNumber: params.IssueNumber,
		Model:       params.Model,
		// The effort/thinking halves of the dispatch envelope (#581) —
		// resolved next to Model by the same authority and executed
		// verbatim by the TS SkillRunner (effort) / recorded alongside the
		// dispatch (thinking).
		Effort:   params.Effort,
		Thinking: params.Thinking,
		// Empty on every ordinary dispatch (#611 unchanged); non-empty only for
		// a cap-recovery provider hop (#1545). See RunStageParams.AdapterPin.
		AdapterPin:          params.AdapterPin,
		AdapterPinRequested: params.AdapterPinRequested,
		MaxTokens:           params.MaxTokens,
		TimeoutMs:           int(params.Timeout / time.Millisecond),
		SkillContent:        params.SkillContent,
		ContextFile:         params.ContextFile,
		OutputFile:          params.OutputFile,
		WorktreeDir:         params.WorktreePath,
		Repo:                params.Repo,
		AllowedTools:        params.AllowedTools,
		SkillFallbackUsed:   params.SkillFallbackUsed,
		AutonomousMode:      r.AutonomousMode,
		// The run identity the scheduler minted and stamped on this dispatch
		// (#228, ADR-017). Read from params.RunID and never re-derived from
		// params.Runtime: one authority per value, so the two cannot disagree.
		RunID:     params.RunID,
		LineageID: params.LineageID,
	}

	// Emit event to TypeScript
	r.server.Emit("pipeline.runStage", ipcParams)

	// Wait for result with context timeout
	select {
	case result := <-ch:
		exitCode := result.ExitCode
		if !result.Success && exitCode == 0 {
			exitCode = 1 // Ensure non-zero exit on failure
		}

		if params.Runtime != nil {
			cacheCreation5m, cacheCreation1h := tokens.NormalizeCacheCreation(
				result.CacheCreationTokens,
				result.CacheCreation5mTokens,
				result.CacheCreation1hTokens,
			)
			params.Runtime.RecordStageTokenCounts(params.Stage, tokens.TokenCounts{
				CacheRead:       result.CacheReadTokens,
				CacheCreation5m: cacheCreation5m,
				CacheCreation1h: cacheCreation1h,
			})
		}

		// Evaluate model escalation when stage fails.
		// This mirrors the auto-mode pattern in scheduler.go and keeps the
		// RetryEngine as the single source of truth for escalation state.
		//
		// Model rejection is checked FIRST (#42): when the API refused the
		// selected model (unknown ID / not on plan / model-specific usage
		// cap), escalating UP the ladder would be refused the same way — the
		// correct move is a sticky tier DOWNGRADE. FallbackRecorded tells the
		// scheduler to notify + retry; the substitution itself lives on the
		// shared RetryEngine so the re-dispatch resolves the weaker tier.
		escalationRecorded := false
		fallbackRecorded := false
		fallbackFrom, fallbackTo, fallbackReason := "", "", ""
		if exitCode != 0 && r.retryEngine != nil {
			// #1545: the rejection is attributed to the model in flight before
			// it is routed. A structured `rate_limit_event` carries no model at
			// all, so skillRunner's `[rate-limit-quota-exhausted]` stamp reads
			// account-wide by default and the tier ladder that exists for
			// exactly this case is never consulted — every Fable cap idling the
			// whole fleet for an hour with opus, sonnet and haiku available.
			// DecideCapRecovery reads result.ServedModel, the concrete id the
			// adapter reported serving, and descends when a tier remains.
			//
			// Only the DESCENT arm is decided here. The provider walk needs the
			// workspace's pipeline.adapter_fallback_chain and a live adapter
			// health probe, neither of which this runner holds — so an
			// exhausted ladder returns no fallback and the scheduler's own
			// cap-recovery block (which has both) decides the hop or the
			// cooldown. One authority per decision; this arm is the half that
			// must happen here because RecordDowngrade must land before the
			// scheduler re-resolves the dispatch model.
			capDecision := orchestrator.DecideCapRecovery(orchestrator.CapRecoveryInput{
				Kind:          orchestrator.ResolveTerminalKind(false, "", false, result.ErrorText),
				DispatchModel: params.Model,
				ServedModel:   result.ServedModel,
				Engine:        r.retryEngine,
			})
			if capDecision.Verdict != orchestrator.CapRecoveryNotApplicable {
				// params.Model is a registry BAND, and a band cannot name its
				// provider (#340) — so this evaluation resolved every
				// extension-side rejection against anthropic, and the #606
				// same-model effort descent was unreachable for xai dispatches
				// no matter what the extension actually spawned (#611).
				//
				// result.ServedModel answers it, and it is the only thing on
				// this path that can: the CONCRETE id the adapter process was
				// spawned with, read out of the adapter's own env after model
				// preflight (#91/#340) — i.e. after the extension's
				// auto-router picked the adapter and after walkAdapterFallback
				// had its chance to replace that pick at stage start. Go
				// cannot re-derive any of that (config.ResolveStageAdapter is
				// a DIFFERENT chain, not the same one spelled twice), and a
				// re-derivation that guessed wrong would apply an xai rung to
				// a claude dispatch — the very bleed #611 is closing.
				// Unreported or unknown to the registry ⇒ "" ⇒ the historical
				// anthropic inference, unchanged. DecideCapRecovery resolves it
				// the same way and carries the resulting decision below.
				if capDecision.Verdict == orchestrator.CapRecoveryDescendTier {
					dg := capDecision.Downgrade
					log.Printf("#%d: stage %s — %s", params.IssueNumber, params.Stage, capDecision.Why)
					r.retryEngine.RecordDowngrade(params.Model, dg)
					fallbackRecorded = true
					fallbackFrom, fallbackTo = params.Model, dg.NewTier
					fallbackReason = capDecision.Why
				} else {
					log.Printf("#%d: stage %s — model %s rejected and the tier ladder is spent; leaving the provider walk to the scheduler",
						params.IssueNumber, params.Stage, params.Model)
				}
			} else if blocked, reason := orchestrator.EscalationBlockedByCategory(result.ErrorText, result.LastOutputLines); blocked {
				// #878: a permission failure is not a capability shortfall.
				// The extension path escalates on the same RetryEngine as the
				// Go-direct path, so a gate on only one of them means the
				// expensive re-dispatch survives on whichever path the operator
				// happens to be running — the exact shape the terminal-parity
				// manifest exists to prevent.
				log.Printf("#%d: stage %s failed — NOT escalating model: %s (no model can supply a missing credential)",
					params.IssueNumber, params.Stage, reason)
			} else if orchestrator.IsWarningOnlyQuotaStall(orchestrator.ClassifyTerminalKind(result.ErrorText), result.ErrorText) {
				// #2711: this runner records the escalation before the
				// scheduler sees the failure, and only the extension path
				// stamps the soft-quota marker.
				log.Printf("#%d: stage %s failed — NOT escalating model: it stalled after a quota warning, and a stronger tier spends more of that bucket",
					params.IssueNumber, params.Stage)
			} else {
				decision := r.retryEngine.EvaluateEscalation(string(params.Stage), params.Model)
				if decision.ShouldEscalate {
					log.Printf("#%d: stage %s failed — escalating model to %s",
						params.IssueNumber, params.Stage, decision.NewModel)
					r.retryEngine.RecordEscalation(string(params.Stage), decision.NewModel)
					// The DURABLE half, written HERE rather than by the
					// scheduler (#463). The scheduler's EscalationRecorded
					// branch has no from/to models to write — it asks the retry
					// engine for CurrentModel after the fact — whereas this
					// site holds both. Every RecordEscalation call in the repo
					// now has an AppendEscalation beside it, which is what
					// stops one dispatch path telling a different story about
					// the same run from the other.
					if params.Runtime != nil {
						params.Runtime.AppendEscalation(state.EscalationRecord{
							Stage:     params.Stage,
							FromModel: params.Model,
							ToModel:   decision.NewModel,
							Reason:    state.EscalationReasonStageFailed,
							At:        time.Now(),
						})
					}
					escalationRecorded = true
				}
			}
		}

		// Surface the executor's error text as a Go error so the scheduler's
		// stall-recovery / classification paths fire (Issue #3207). Without
		// this, IPC-mode stall-kills arrived at the scheduler with err==nil
		// and ClassifyTerminalKind(err.Error()) never matched, so the daily
		// JSONL either dropped the record or mis-classified it.
		var stageErr error
		if !result.Success && result.ErrorText != "" {
			stageErr = fmt.Errorf("%s", result.ErrorText)
		}

		return &orchestrator.StageRunResult{
			ExitCode: exitCode,
			// #1848: the extension's Stop cancels the stage context with
			// ErrOperatorStop before it kills the process, so a result that
			// arrives after that cancel is the stop's own SIGTERM exit.
			Cancelled:          !result.Success && orchestrator.IsOperatorStop(ctx),
			InputTokens:        result.InputTokens,
			OutputTokens:       result.OutputTokens,
			CacheReadTokens:    result.CacheReadTokens,
			CostUsd:            result.CostUsd,
			FeedbackFile:       result.FeedbackFile,
			EscalationRecorded: escalationRecorded,
			FallbackRecorded:   fallbackRecorded,
			FallbackFromModel:  fallbackFrom,
			FallbackToModel:    fallbackTo,
			FallbackReason:     fallbackReason,
			ErrorText:          result.ErrorText,
			LastOutputLines:    result.LastOutputLines,
			// #3605 stage-exit diagnostic record fields. Empty when TS
			// SkillRunner hasn't been updated to populate them yet — Go
			// still writes a (terser) diagnostic record using its own
			// signal-source visibility plus zero values here.
			SessionID:           result.SessionID,
			Signal:              result.Signal,
			SignalSource:        result.SignalSource,
			KillCeiling:         result.KillCeiling,
			KillCeilingValue:    result.KillCeilingValue,
			ElapsedMs:           result.ElapsedMs,
			IdleMsAtExit:        result.IdleMsAtExit,
			CacheCreationTokens: result.CacheCreationTokens,
			LastBashCommand:     result.LastBashCommand,
			LastBashExit:        result.LastBashExit,
			RecentBash:          result.RecentBash,
			StopHookErrored:     result.StopHookErrored,
			StderrTail:          result.StderrTail,
			ToolCalls:           result.ToolCalls,
			// #3666 follow-up: budget-kill + shipped-partially via IPC.
			// Replaces the budget-overrun-{N}.json disk contract, which
			// silently broke for multi-repo workspaces (Go couldn't locate
			// the per-issue worktree from workspaceRoot alone).
			BudgetExceeded:   result.BudgetExceeded,
			ShippedPartially: result.ShippedPartially,
			ShippedPRNumber:  result.ShippedPRNumber,
			// #91 served-model attribution, observed by the TS SkillRunner's
			// stream parser and forwarded verbatim. Empty when TS hasn't been
			// updated or the stream carried no model info — Go then falls
			// back to attributing the requested model as before.
			ServedModel: result.ServedModel,
			// #606 served-envelope attribution, the ServedModel analogues.
			ServedEffort:            result.ServedEffort,
			ServedThinking:          result.ServedThinking,
			PluginVersion:           result.PluginVersion,
			RefusalFallbackFrom:     result.RefusalFallbackFrom,
			RefusalFallbackTo:       result.RefusalFallbackTo,
			RefusalFallbackCategory: result.RefusalFallbackCategory,
		}, stageErr
	case <-ctx.Done():
		// Send abort to TypeScript
		r.server.Emit("pipeline.abort", AbortParams{
			IssueNumber: params.IssueNumber,
			Reason:      "context_cancelled",
		})
		// #1848: a cancel whose cause is an operator stop is not a failure of
		// the stage. Read the cause structurally, never from the error text.
		return &orchestrator.StageRunResult{
			ExitCode:  1,
			Cancelled: orchestrator.IsOperatorStop(ctx),
		}, ctx.Err()
	}
}

// DeliverStageResult delivers a stage result from TypeScript to the waiting RunStage call.
// Called by the pipeline.stageResult IPC handler.
func (r *IpcStageRunner) DeliverStageResult(result StageResultParams) bool {
	key := fmt.Sprintf("%d#%s", result.IssueNumber, result.Stage)
	r.mu.Lock()
	ch, ok := r.pendingResults[key]
	r.mu.Unlock()

	if !ok {
		return false // No pending request for this stage
	}

	// Non-blocking send (channel is buffered with capacity 1)
	select {
	case ch <- result:
		return true
	default:
		return false
	}
}

// Verify IpcStageRunner implements the StageRunner interface at compile time.
var _ orchestrator.StageRunner = (*IpcStageRunner)(nil)

// RegisterStageResultHandler registers the pipeline.stageResult IPC method
// on the given server, routing results to the IpcStageRunner.
func RegisterStageResultHandler(srv *Server, runner *IpcStageRunner) {
	srv.methods["pipeline.stageResult"] = func(_ context.Context, params json.RawMessage) (interface{}, error) {
		var p StageResultParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, fmt.Errorf("invalid params: %w", err)
		}
		if !runner.DeliverStageResult(p) {
			return nil, fmt.Errorf("no pending stage for #%d/%s", p.IssueNumber, p.Stage)
		}
		return map[string]string{"status": "ok"}, nil
	}
}
