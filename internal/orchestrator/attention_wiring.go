package orchestrator

// Action Center producer wiring (ADR 015 §F). Each producer replaces a
// dead-end that is today silent or one-way: instead of only logging or firing a
// one-way Discord embed, the trigger site calls a `raise*` builder here, which
// routes through the single authoritative store (as.attention) with a stable
// idempotency_key, a declared default_action/expires_at, and options bound to
// registry verbs. Re-detecting the same condition UPDATES the record in place
// (dedup), so calling from a per-cycle loop never spawns duplicates.
//
// Three of these producers are STANDING rather than event-shaped (#108): work
// exhaustion, the owner-action handoff, and the stuck-epic watchdog each
// describe a condition the scheduler re-evaluates on every cycle, not a
// transition it observed once. They declare Standing + a Fingerprint so a
// re-observation refreshes silently, and their trigger sites call
// autoResolveAttention with the complete set they just saw, so a condition that
// stopped being true retracts its own card instead of waiting out a TTL.
//
// All raise paths are fail-open and nil-safe: an attention-write failure or an
// unconfigured store must never break the scheduler.

import (
	"context"
	"errors"
	"fmt"
	"github.com/nightgauge/nightgauge/internal/trust"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/deliverable"
	"github.com/nightgauge/nightgauge/internal/depgraph"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/layout"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
	"github.com/nightgauge/nightgauge/internal/review"
	"github.com/nightgauge/nightgauge/internal/trace"
)

// Producer ids for the three STANDING run-loop producers (#108). A standing
// producer is re-evaluated on every scheduler cycle, so its name is needed
// twice — once to stamp the card, once to retract the cards whose condition
// stopped being observed — and a literal in two places is a name waiting to
// drift.
const (
	producerWorkExhaustion      = "work-exhaustion"
	producerOwnerActionHandoff  = "owner-action-handoff"
	producerStuckEpic           = "watchdog-stuck-epic"
	producerArchitectureApprove = "architecture-approval"
	producerTerminalFailure     = "terminal-failure"
	producerUntrustedAuthor     = "author-trust-gate"
	producerSelfRepoRefusal     = "self-repo-refusal"
	producerRefinementLabels    = "refinement-labels-missing"
	producerRefinementExhausted = "refinement-exhausted"
	producerSafetyRailTrip      = "safety-rail-trip"
	producerEpicIntegration     = "epic-integration"
	producerGatePluginMissing   = "gate-plugin-missing"
	producerProviderBilling     = "provider-billing"
	producerProviderBillingHalt = "provider-billing-halt"
	producerReviewCap           = "review-cap"
	producerResumeNoOp          = "resume-no-op"
	producerHostSlept           = "host-slept"
)

// producerUnverifiedDeliverableStreak is a fourth standing, run-loop-scoped
// producer (#177), but unlike the four above it is scoped to (repo, tier),
// not to the fleet or one issue — a validate run only ever observes one
// repo's tiers per invocation, never the producer's complete condition set.
// See raiseUnverifiedDeliverableStreak / resolveUnverifiedDeliverableStreak.
const producerUnverifiedDeliverableStreak = "unverified-deliverable-streak"

// keyUnverifiedDeliverableStreak builds the sticky (producer, idempotency_key)
// identity for a per-(repo, tier) consecutive-skip streak.
func keyUnverifiedDeliverableStreak(repo string, tier deliverable.Tier) string {
	return fmt.Sprintf("%s:%s:%s", producerUnverifiedDeliverableStreak, repo, tier)
}

// keyWorkExhaustion is the fleet-idle condition's sticky identity. There is one
// fleet, so there is one key.
const keyWorkExhaustion = producerWorkExhaustion + ":fleet"

// keyOwnerActionHandoff / keyStuckEpic build the sticky (producer,
// idempotency_key) identity for a per-issue standing condition.
//
// The stuck-epic key prefix is `stuck-epic`, not the producer name — it shipped
// that way and an idempotency_key is durable identity, so "correcting" it would
// orphan every live card and re-raise each one under a new id.
func keyOwnerActionHandoff(repo string, issue int) string {
	return fmt.Sprintf("%s:%s#%d", producerOwnerActionHandoff, repo, issue)
}

func keyStuckEpic(repo string, epic int) string {
	return fmt.Sprintf("stuck-epic:%s#%d", repo, epic)
}

// keyEpicIntegration identifies the card for an epic whose sub-issues are done
// but whose branch could not be integrated into main (#2560).
func keyEpicIntegration(repo string, epic int) string {
	return fmt.Sprintf("%s:%s#%d", producerEpicIntegration, repo, epic)
}

func keyArchitectureApproval(repo string, issue int) string {
	return fmt.Sprintf("%s:%s#%d", producerArchitectureApprove, repo, issue)
}

func keyReviewCap(repo string, issue int) string {
	return fmt.Sprintf("%s:%s#%d", producerReviewCap, repo, issue)
}

// keyTerminalFailure builds the sticky (producer, idempotency_key) identity
// for the per-issue terminal-failure halt card (#148).
func keyTerminalFailure(repo string, issue int) string {
	return fmt.Sprintf("%s:%s#%d", producerTerminalFailure, repo, issue)
}

// keyRefinementLabels is the per-REPO identity for the missing-required-label
// condition (#993). Scoped to the repo, not an issue: the label is a property
// of the repository, and one card per unrefinable issue would be a hundred
// cards for one missing label.
func keyRefinementLabels(repo string) string {
	return fmt.Sprintf("%s:%s", producerRefinementLabels, repo)
}

// keyRefinementExhausted is the per-issue identity for an issue that has hit
// maxRefinementFailures consecutive refinement failures (#993).
func keyRefinementExhausted(repo string, issue int) string {
	return fmt.Sprintf("%s:%s#%d", producerRefinementExhausted, repo, issue)
}

// IsBranchProtectionPunt reports whether a pr-merge punt reason is a
// branch-protection / required-check / review block that no LLM retry can clear
// — the class that warrants a human-needed Action Center card (ADR 015 §F #6).
// Reasons are prefixed (e.g. "review-not-approved: …"), so match by prefix.
//
// Exported for the IPC raise verb (#305): the extension path reaches the same
// dead end and must gate on the same predicate over the same reason strings,
// rather than re-deciding "is this branch protection?" from prose.
func IsBranchProtectionPunt(reason string) bool {
	for _, p := range []string{
		pmstages.ReasonReviewMissing,
		pmstages.ReasonFailedChecks,
		pmstages.ReasonDirtyState,
		pmstages.ReasonNotMergeable,
	} {
		if strings.HasPrefix(reason, p) {
			return true
		}
	}
	return false
}

// nowRFC3339Nano returns an RFC3339Nano UTC timestamp `d` from now.
func expiryFromNow(d time.Duration) string {
	return time.Now().UTC().Add(d).Format(time.RFC3339Nano)
}

// standingExpiry is the expiry every STANDING producer declares (#108).
//
// For an event, expires_at answers "how long is this worth showing?" — it is
// the only thing that ever removes the card. For a standing condition it
// answers a different question: the card is removed when the condition clears,
// so expiry is purely the safety net for a producer that stopped being
// evaluated at all. The short event TTLs fired routinely on a perfectly healthy
// producer — the stuck-epic watchdog only runs on idle cycles, so its 30-minute
// window lapsed between observations — which is how one standing condition
// became a card per window. attention.StandingExpiry is the declared window for
// exactly this role.
func standingExpiry() string { return expiryFromNow(attention.StandingExpiry) }

// newAttentionStore opens the scheduler's DecisionRequest store: the store of
// the workspace the scheduler serves, STATE/attention/<workspace-key> (#3453).
// A seam so this package's parallel tests, which cannot move the
// machine-state root with t.Setenv, each get a store of their own (see
// TestMain).
var newAttentionStore = attention.New

// Attention returns the DecisionRequest store (nil when unconfigured).
func (as *AutonomousScheduler) Attention() *attention.Store {
	if as == nil {
		return nil
	}
	return as.attention
}

// SetAttention injects the shared store into the inner Scheduler so run-scoped
// producers raise through the same single writer as the fleet-scoped ones.
func (s *Scheduler) SetAttention(store *attention.Store) {
	if s == nil {
		return
	}
	s.attention = store
}

// raiseAttention is the nil-safe, fail-open producer entry point on the
// autonomous scheduler. It fills a fresh id and forwards to the store.
func (as *AutonomousScheduler) raiseAttention(req attention.DecisionRequest) {
	if as == nil {
		return
	}
	raiseThrough(as.attention, req)
}

// raiseAttention is the run-scoped producer entry point on the Scheduler.
func (s *Scheduler) raiseAttention(req attention.DecisionRequest) {
	if s == nil {
		return
	}
	raiseThrough(s.attention, req)
}

// autoResolveAttention retracts every open standing card from producer whose
// idempotency_key is absent from observed — the condition stopped being true.
// Callers must have just evaluated the producer's whole condition set
// successfully; an empty observed slice asserts that nothing holds, and is
// never a way to say "I could not look". Fail-open like every raise path.
func (as *AutonomousScheduler) autoResolveAttention(producer string, observed []string) {
	if as == nil || as.attention == nil {
		return
	}
	n, err := as.attention.AutoResolveUnobserved(producer, observed)
	if err != nil {
		log.Printf("attention: auto-resolve %q failed (fail-open): %v", producer, err)
		return
	}
	if n > 0 {
		log.Printf("attention: retracted %d %q card(s) — condition no longer observed", n, producer)
	}
}

// raiseThrough raises req and returns the live request's id, or "" when nothing
// was raised. Producers may ignore the result: a raise is fail-open.
func raiseThrough(store *attention.Store, req attention.DecisionRequest) string {
	if store == nil {
		return ""
	}
	if req.ID == "" {
		id, err := attention.NewID()
		if err != nil {
			log.Printf("attention: id generation failed (fail-open): %v", err)
			return ""
		}
		req.ID = id
	}
	_, id, err := store.Raise(req)
	if err != nil {
		log.Printf("attention: raise %q failed (fail-open): %v", req.IdempotencyKey, err)
		return ""
	}
	return id
}

// auditAttentionTransition is the store TransitionListener that writes the
// ADR-013 decision_request trace leg for terminal transitions of a run-scoped
// request (ADR 015 §H). Fleet-scoped requests (no run_id) skip the run-trace
// leg and are audited via the journal alone.
func (as *AutonomousScheduler) auditAttentionTransition(entry attention.JournalEntry, req *attention.DecisionRequest) {
	if req == nil || req.Context.RunID == "" {
		return
	}
	switch entry.Action {
	case attention.ActionResolved, attention.ActionExpired, attention.ActionAutoResolved:
	default:
		return
	}
	root := as.steerRootFor(req.Context.Repo)
	w := trace.NewWriter(root, req.Context.RunID, req.Context.Repo, req.Context.Issue)
	payload := trace.DecisionRequestPayload{
		ID:         req.ID,
		Kind:       string(req.Kind),
		Producer:   req.Producer,
		Transition: entry.Action,
	}
	if req.Lifecycle.Resolved != nil {
		payload.OptionID = req.Lifecycle.Resolved.OptionID
		payload.Actor = req.Lifecycle.Resolved.Actor
		payload.Note = req.Lifecycle.Resolved.Note
	}
	if req.Lifecycle.Expired != nil {
		payload.Applied = req.Lifecycle.Expired.Applied
	}
	if req.Lifecycle.AutoResolved != nil {
		// A retraction has no actor and no option: the note carries why the
		// system withdrew the card, so the audit can tell it apart from a
		// decision someone made.
		payload.Note = req.Lifecycle.AutoResolved.Reason
	}
	if req.Context.TraceRef != nil {
		payload.OriginatingSeq = req.Context.TraceRef.Seq
	}
	w.Emit(trace.KindDecisionRequest, req.Context.Stage, payload)
}

// noopOption is the explicit "do nothing but resolve" choice (leave / keep-paused
// / wait / halt in the ADR producer table). It binds the registered no-op verb.
func noopOption(id, label string) attention.Option {
	return attention.Option{ID: id, Label: label, Verb: attention.VerbNoop, Style: attention.StyleDefault}
}

// attentionClock reads attentionNow, or time.Now when it is nil. The terminal
// prune and the unvalidated-dependency wait use it.
func (as *AutonomousScheduler) attentionClock() time.Time {
	if as.attentionNow != nil {
		return as.attentionNow()
	}
	return time.Now()
}

// attentionPruneInterval bounds how often sweepAttentionExpired runs
// PruneTerminal (#3842).
const attentionPruneInterval = time.Hour

// sweepAttentionExpired transitions every open request past its expires_at to
// expired, applying default_action (ADR 015 §C). Piggybacks the scheduler's
// periodic scan alongside stuck-epic detection and the survival sweep. Every E1
// producer's default_action is a no-op / expire_noop, so a NoopExecutor is the
// correct sweep executor — the sweep marks expiry without mutating the fleet.
// It then prunes terminal cards past their 30-day retention (PruneTerminal,
// #3494), at most once per attentionPruneInterval (#3842): the scan runs every
// ~30 s and a prune decodes every card and rewrites the journal. Both fail open
// with a log.
func (as *AutonomousScheduler) sweepAttentionExpired(ctx context.Context) {
	if as == nil || as.attention == nil {
		return
	}
	if n, err := as.attention.SweepExpired(ctx, attention.NoopExecutor{}); err != nil {
		log.Printf("attention: expiry sweep failed (fail-open): %v", err)
	} else if n > 0 {
		log.Printf("attention: expired %d stale DecisionRequest(s)", n)
	}
	t := as.attentionClock()
	if !as.lastAttentionPrune.IsZero() && t.Sub(as.lastAttentionPrune) < attentionPruneInterval {
		return
	}
	// Stamped on failure too, so a failing prune is not retried every scan.
	as.lastAttentionPrune = t
	if n, err := as.attention.PruneTerminal(ctx); err != nil {
		log.Printf("attention: terminal prune failed (fail-open): %v", err)
	} else if n > 0 {
		log.Printf("attention: pruned %d terminal DecisionRequest(s) older than 30 days", n)
	}
}

// --- Producer 1: work exhaustion (fleet-scoped) ------------------------------

// raiseWorkExhaustion surfaces the fleet-idle dead-end: nothing dispatchable
// (remaining==0 && running==0). Fleet-scoped (no run/repo). promotable is the
// count of Backlog candidates the operator could promote.
//
// Standing (#108): "the fleet has nothing to do" is a condition, not an event —
// every idle cycle re-observes it. retractWorkExhaustion clears the card the
// moment work reappears.
func (as *AutonomousScheduler) raiseWorkExhaustion(promotable int) {
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keyWorkExhaustion,
		Kind:           attention.KindChoose,
		Severity:       attention.SeverityFYI,
		Title:          fmt.Sprintf("Fleet idle — %d Backlog item(s) promotable", promotable),
		Body:           "No dispatchable work remains. Re-scan for newly-ready work, or leave the fleet idle.",
		Producer:       producerWorkExhaustion,
		Context:        attention.Context{},
		Standing:       true,
		// The condition is binary: nothing is dispatchable. The promotable
		// tally belongs in the title, not the fingerprint — it moves as backoff
		// windows elapse, and a fingerprint that moves on its own re-alerts
		// every cycle (docs/ATTENTION_PRODUCERS.md invariant 2). The card
		// clears when the fleet has work again, which is the only transition
		// there is.
		Fingerprint: "fleet:idle",
		Options: []attention.Option{
			{ID: "rescan", Label: "Re-scan for work", Verb: attention.VerbAutonomousRescan, Style: attention.StylePrimary},
			noopOption("leave", "Leave idle"),
		},
		DefaultAction: "leave",
		ExpiresAt:     standingExpiry(),
		Steer:         &attention.Steer{Enabled: true, Hint: "Add context for the chosen option"},
	})
}

// retractWorkExhaustion auto-resolves the fleet-idle card once anything is
// dispatchable again. Called from the same cycle branch that would have raised
// it, so "not idle" is always a fresh observation.
func (as *AutonomousScheduler) retractWorkExhaustion() {
	as.autoResolveAttention(producerWorkExhaustion, nil)
}

// --- Producer 2: owner-action handoff (per-issue) ----------------------------

// raiseOwnerActionHandoff surfaces a human-only (owner-action) issue the fleet
// skipped silently. handoff kind: it needs a human, so the default is
// expire_noop (no auto-mutation).
//
// Standing (#108): the issue carries the label until someone removes it or
// closes the issue, and every prioritize pass re-observes that. The scan that
// stops seeing it retracts the card.
func (as *AutonomousScheduler) raiseOwnerActionHandoff(repo string, issue int, title, label string) {
	owner, name := splitRepo(repo)
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keyOwnerActionHandoff(repo, issue),
		Kind:           attention.KindHandoff,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("Owner-action needed: %s (#%d)", title, issue),
		Body:           fmt.Sprintf("Issue #%d carries the human-only label \"%s\"; no pipeline retry can clear it. Complete the checklist, then mark done to requeue dependents.", issue, attention.EscapeMarkdown(label)),
		Producer:       producerOwnerActionHandoff,
		Context:        attention.Context{Repo: repo, Issue: issue, Blocker: "human-only label: " + label},
		Standing:       true,
		// WHICH human-only label is holding the issue. A retitled issue is the
		// same handoff and refreshes silently; a different exclude label is a
		// different ask and re-alerts.
		Fingerprint: "label:" + strings.ToLower(label),
		Options: []attention.Option{
			{ID: "mark-done", Label: "Mark done & requeue dependents", Verb: attention.VerbAutonomousComplete,
				Args: map[string]any{"owner": owner, "repo": name, "issueNumber": issue, "then": "issue.close"}, Style: attention.StylePrimary},
			noopOption("snooze", "Snooze"),
		},
		DefaultAction: attention.ExpireNoop,
		ExpiresAt:     standingExpiry(),
		Steer:         &attention.Steer{Enabled: true, Hint: "Optional note — recorded in the decision audit and visible to dependent work"},
	})
}

// dispatchAttention runs fn — attention-store I/O started from scheduler
// state — on a tracked background goroutine, never on the caller's.
//
// LOCK ORDER (#2528): attention store lock → as.mu. Store.Resolve holds the
// store lock while it runs an option's verb, and verbs such as
// autonomous.complete call into the scheduler and take as.mu. Code holding
// as.mu therefore must not raise, retract or list attention cards inline:
// on the mark-done path that re-entered the store lock on the goroutine that
// already held it and wedged the daemon. This helper is the single
// enforcement point for every attention call made while as.mu is held.
//
// The rule also covers everything a verb can reach, as.mu held or not (#2750):
// a verb runs on the goroutine that holds the store lock, which is not
// reentrant, so ResumeRepo's reconcile deadlocked on Retry with as.mu already
// released. TestNoInlineAttentionReachableFromAVerb pins this.
//
// Dispatched ops run unordered relative to each other; callers must not
// dispatch a raise and a retract for the same idempotency key in one pass.
func (as *AutonomousScheduler) dispatchAttention(fn func()) {
	if as == nil || as.attention == nil {
		return
	}
	as.goTracked(func(context.Context) { fn() })
}

// --- Producer 3: cascade pause (fleet-scoped) --------------------------------

// raiseCascadePause surfaces the cascading-failure circuit-breaker trip. The
// fleet is stopped → blocking_fleet.
func (as *AutonomousScheduler) raiseCascadePause(repo string, issue int, reason string) {
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: "cascade-pause:fleet",
		Kind:           attention.KindResume,
		Severity:       attention.SeverityBlockingFleet,
		Title:          "Fleet stopped — cascade circuit breaker tripped",
		Body:           "Multiple pipeline failures in a short window tripped the safety breaker. Resume the fleet, or keep it paused for manual triage.",
		Producer:       "cascade-breaker",
		Context:        attention.Context{Repo: repo, Issue: issue, Blocker: reason},
		Options: []attention.Option{
			{ID: "resume", Label: "Resume fleet", Verb: attention.VerbAutonomousResume, Style: attention.StylePrimary},
			noopOption("keep-paused", "Keep paused"),
		},
		DefaultAction: "keep-paused",
		ExpiresAt:     expiryFromNow(30 * 24 * time.Hour), // effectively "none" — a bounded safety net (ADR §C)
		Steer:         &attention.Steer{Enabled: true, Hint: "Anything the resumed run should know"},
	})
}

// --- Producer 5: blockedBy deferral (per-issue) ------------------------------

// raiseBlockedByDeferral surfaces a run deferred because a blockedBy dependency
// is still open. choose kind.
func (as *AutonomousScheduler) raiseBlockedByDeferral(repo string, issue int, title, detail string) {
	detail = clipBytes(detail, attentionBlockerMaxBytes)
	owner, name := splitRepo(repo)
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("blocked-by-deferral:%s#%d", repo, issue),
		Kind:           attention.KindChoose,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("Deferred: #%d blocked by an open dependency", issue),
		Body:           fmt.Sprintf("%s\nRemove a stale blockedBy edge, requeue, or leave deferred.", attention.EscapeMarkdown(detail)),
		Producer:       "blocked-by-deferral",
		Context:        attention.Context{Repo: repo, Issue: issue, Blocker: detail},
		Options: []attention.Option{
			{ID: "requeue", Label: "Requeue now", Verb: attention.VerbQueueAdd,
				Args: map[string]any{"owner": owner, "repo": name, "issueNumber": issue, "title": title}, Style: attention.StyleDefault},
			noopOption("leave", "Leave deferred"),
		},
		DefaultAction: "leave",
		ExpiresAt:     expiryFromNow(72 * time.Hour),
		Steer:         &attention.Steer{Enabled: true, Hint: "Note why to requeue now, or why it should stay deferred"},
	})
}

// --- Producer (unnumbered): not pipeline-actionable (per-issue) -------------

// The platform mirror drops a card whose body or blocker exceeds these.
const (
	attentionBodyMaxBytes    = 8000
	attentionBlockerMaxBytes = 4000
	// noOpReasonMaxBytes leaves the body to the criteria.
	noOpReasonMaxBytes = 1000
)

// noOpJudgeTimeout bounds the merged-diff read behind one card; the judge
// bounds each of its per-criterion greps itself.
const noOpJudgeTimeout = 30 * time.Second

// unmetDetailSeparator is where decidePartialNoOp appends its capped list of
// unmet criteria to a booking detail.
const unmetDetailSeparator = "; unmet on the merged diff: "

// closeRemainderLabel is the close option's button text (#3487).
const closeRemainderLabel = "The remaining criteria are met; close the issue as completed"

// raiseNotPipelineActionable surfaces a run that ended not_pipeline_actionable
// (#3354): an empty plan, a publication-boundary verdict, or a pr-create on a
// branch level with its base. The issue is parked in Backlog with no retry, so
// without this card the verdict and the planner's approach are invisible.
//
// When that run was booked a partial-delivery no-op (partialNoOp, the booking's
// structured flag, never its text) and its remainder is readable, the card
// also lists every open criterion with the judge's evidence and offers the
// close a human otherwise does by hand (#3487). Every other raise is the
// ack-only card. The partial card reads git, so it runs off as.mu
// (dispatchAttention).
func (as *AutonomousScheduler) raiseNotPipelineActionable(repo string, issue int, title, detail string, partialNoOp bool) {
	req := attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("%s:%s#%d", attention.ProducerNotPipelineActionable, repo, issue),
		Kind:           attention.KindHandoff,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("Not pipeline-actionable: %s (#%d)", title, issue),
		// detail already says what was found (an empty plan's approach, a
		// publication-boundary verdict); the body adds only the way back in.
		Body: fmt.Sprintf("%s\n\nThe issue is parked in Backlog and will not be retried. "+
			"Revise the issue or its plan so there is something to build, remove any "+
			"`owner-action` label, and move it to Ready.", attention.EscapeMarkdown(detail)),
		Producer: attention.ProducerNotPipelineActionable,
		Context:  attention.Context{Repo: repo, Issue: issue, Blocker: detail},
		Options: []attention.Option{
			noopOption("ack", "Acknowledge"),
		},
		// Never close: expiry is not a human saying the criteria are met.
		DefaultAction: "ack",
		ExpiresAt:     expiryFromNow(14 * 24 * time.Hour),
		Steer:         &attention.Steer{Enabled: true, Hint: "Optional note: what will change so a later run has work to do"},
	}
	if partialNoOp {
		if r, ok := as.openPartialRemainder(repo, issue); ok {
			req.Body = partialNoOpCardBody(detail, r.pr, r.open)
			// The detail's unmet list quotes raw evidence, which can name the
			// run's worktree and so the OS account; the body lists it redacted.
			reason, _, _ := strings.Cut(detail, unmetDetailSeparator)
			req.Context.Blocker = clipBytes(reason, attentionBlockerMaxBytes)
			req.Context.PR = r.pr
			req.Options = append(req.Options, attention.Option{
				ID: "close", Label: closeRemainderLabel, Verb: attention.VerbIssueCloseRemainder,
				Args: map[string]any{"pr": r.pr, "criteria": r.open, "remainder_fingerprint": r.fingerprint},
			})
		}
	}
	as.raiseAttention(req)
}

// partialRemainder is what a close option is offered over.
type partialRemainder struct {
	pr          int
	fingerprint string
	open        []attention.RemainderCriterion
}

// openPartialRemainder re-judges the remainder the issue's partial re-run was
// scoped to. The record is removed at the start of every unscoped run, so its
// presence is what identifies a partial re-run. Without the fingerprint of the
// body its criteria were reconciled from, a close could cover a criterion the
// card never listed, so none is offered. The card carries the whole record's
// fingerprint. When every criterion is met
// (the automatic close failed, or the run disputed its plan) all are returned:
// the issue is still open on each of them.
func (as *AutonomousScheduler) openPartialRemainder(repo string, issue int) (partialRemainder, bool) {
	none := func(err error) (partialRemainder, bool) {
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("autonomous: %s#%d: no-op card without its close option: %v [#3487]", repo, issue, err)
		}
		return partialRemainder{}, false
	}
	root, err := as.blockedFindingRoot(repo)
	if err != nil || root == "" {
		return none(err)
	}
	rec, err := ReadPartialDeliveryContext(root, issue)
	if err != nil || rec.PR <= 0 || len(rec.Criteria) == 0 {
		return none(err)
	}
	if rec.CriteriaFingerprint == "" {
		return none(errors.New("its remainder was not reconciled with the issue body and the partial PR"))
	}
	fingerprint, err := RemainderFingerprint(rec)
	if err != nil {
		return none(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), noOpJudgeTimeout)
	defer cancel()
	v := JudgeRemainder(ctx, root, rec.MergeSHA, rec.Criteria)
	shown := v.Unmet()
	if len(shown) == 0 {
		shown = v.Criteria
	}
	open := make([]attention.RemainderCriterion, 0, len(shown))
	for _, c := range shown {
		open = append(open, attention.RemainderCriterion{Text: c.Text, Evidence: cardEvidence(root, c.Evidence)})
	}
	return partialRemainder{pr: rec.PR, fingerprint: fingerprint, open: open}, true
}

// cardEvidence keeps the checkout's path out of an evidence line: the card is
// mirrored and a close publishes the line, and the path names the OS account.
// An unreadable merged diff keeps only the judge's reason, whose cause is a
// local git error.
func cardEvidence(root, evidence string) string {
	if unreadable := "undecidable: " + mergedDiffUnreadable; strings.HasPrefix(evidence, unreadable) {
		return unreadable
	}
	return strings.ReplaceAll(evidence, root, "the checkout")
}

// partialNoOpCardBody lists every open criterion. When they do not fit the
// mirror's body limit each line is shortened, never dropped; the option's args
// keep the full text. The detail's own capped list is left out as a duplicate.
func partialNoOpCardBody(detail string, pr int, open []attention.RemainderCriterion) string {
	reason, _, _ := strings.Cut(detail, unmetDetailSeparator)
	head := fmt.Sprintf("%s\n\nOpen criteria after PR #%d, with the judge's evidence:\n",
		clipEscaped(attention.EscapeMarkdown(reason), noOpReasonMaxBytes), pr)
	tail := "\nIf they are met, choose close to close the issue as completed. Otherwise revise the issue, " +
		"remove any `owner-action` label, and move it to Ready, " + parkedReleaseStep + ": Ready alone " +
		"does not lift its hold. It will not be retried until then."
	perLine := (attentionBodyMaxBytes - len(head) - len(tail)) / max(1, len(open))
	var b strings.Builder
	for _, c := range open {
		// Escaped before clipping so the clip measures what is written; a clip
		// that splits an escape leaves a trailing '\', which is dropped.
		text := attention.EscapeMarkdown(pmstages.CommentSafeACText(c.Text))
		evidence := attention.EscapeMarkdown(pmstages.CommentSafeACText(c.Evidence))
		const bullet, sep, end = "- ", " — ", "\n"
		room := perLine - len(bullet) - len(sep) - len(end)
		if len(text)+len(evidence) > room {
			// The shorter half keeps what it needs; the longer takes the rest.
			textRoom := max(room/2, room-len(evidence))
			text = clipBytes(text, textRoom)
			evidence = clipBytes(evidence, room-len(text))
			text, evidence = strings.TrimRight(text, `\`), strings.TrimRight(evidence, `\`)
		}
		b.WriteString(bullet + text + sep + evidence + end)
	}
	// So many criteria that their bullets alone overflow: the args still hold each.
	return head + clipBytes(b.String(), attentionBodyMaxBytes-len(head)-len(tail)) + tail
}

// clipMarker is the mark clipBytes leaves where it cut.
const clipMarker = "…"

// clipEscaped clips already-escaped Markdown (#3743). A cut that splits an
// escape pair leaves an odd run of backslashes before the marker; the unpaired
// one is dropped so it cannot escape the marker. A complete pair is kept.
func clipEscaped(s string, n int) string {
	clipped := clipBytes(s, n)
	body, cut := strings.CutSuffix(clipped, clipMarker)
	if !cut {
		return clipped
	}
	if run := len(body) - len(strings.TrimRight(body, `\`)); run%2 == 1 {
		body = body[:len(body)-1]
	}
	return body + clipMarker
}

// clipBytes shortens s to at most n bytes on a rune boundary, marking the cut.
func clipBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const cut = clipMarker
	end := n - len(cut)
	if end <= 0 {
		return ""
	}
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + cut
}

// --- Producer (unnumbered): architecture-approval gate (per-issue) -----------

// raiseArchitectureApproval surfaces an issue the architecture-approval gate
// (#4098/#4222) halted before feature-dev because a high-impact decision needs
// human sign-off.
//
// Standing: the condition holds until a human approves — the gate re-raises it
// on every dispatch. The idempotency key is per-issue and carries no timestamp,
// cost, or attempt counter, so repeated halts collapse onto one card instead of
// stacking. That is what makes it safe to raise from the failure path.
//
// Before #180 this had no card at all: the halt was recorded as a crash and the
// only human-visible affordance was a transient VSCode toast, which is gone the
// moment it is dismissed or missed. A gate whose entire purpose is a human
// decision has to survive until the human makes it.
func (as *AutonomousScheduler) raiseArchitectureApproval(repo string, issue int, title, detail string) {
	owner, name := splitRepo(repo)
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keyArchitectureApproval(repo, issue),
		Kind:           attention.KindApprove,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("Architecture approval required — #%d", issue),
		Body: fmt.Sprintf("%s\n\nApproving applies the architecture-approval label and requeues the issue; "+
			"the next run passes the gate and proceeds to feature-dev. "+
			"Leaving it parks the issue off the dispatch path (In progress, no PR exists) — nothing re-dispatches it and the rest of the queue keeps flowing.",
			attention.EscapeMarkdown(detail)),
		Producer: producerArchitectureApprove,
		Standing: true,
		// The condition is binary — the issue is either approved or it is not —
		// so the fingerprint is constant. That is deliberate: it alerts once and
		// stays muted until a human resolves it, instead of re-alerting on every
		// dispatch that re-hits the gate.
		Fingerprint: "awaiting:architecture-approval",
		Context:     attention.Context{Repo: repo, Issue: issue},
		Options: []attention.Option{
			{ID: "approve", Label: "Approve & re-queue", Verb: attention.VerbIssueApproveArchitecture,
				Args:  map[string]any{"owner": owner, "repo": name, "issueNumber": issue, "title": title},
				Style: attention.StyleDefault},
			noopOption("leave", "Leave for review"),
		},
		DefaultAction: "leave",
		ExpiresAt:     standingExpiry(),
		Steer:         &attention.Steer{Enabled: true, Hint: "Note why this architecture is approved, or what needs to change first"},
	})
}

// raiseReviewCapReached surfaces a run parked at the review's round cap (#2865):
// what still stands and where the work is. The ledger holds both, because the
// card is raised outside the run's worktree; without a record it falls back to
// the failure text, so the cap is still named.
func (as *AutonomousScheduler) raiseReviewCapReached(repo string, issue int, title, detail string) {
	rec, err := review.LatestCap(as.steerRootFor(repo), issue)
	if err != nil {
		log.Printf("attention: read review cap record for %s#%d (fail-open): %v", repo, issue, err)
	}
	key := fmt.Sprintf("%s#%d", repo, issue)
	// Each cap has its own fingerprint, so a cap after a release raises a new
	// card instead of matching the released one (#2876).
	fingerprint := fmt.Sprintf("review-cap:fallback:%d", time.Now().UnixNano())
	// The cap record names the cap the run reached; without one, the cap the
	// configuration sets now is the best answer (#3683).
	rounds := 0
	if rec != nil {
		rounds = rec.Outcome.Rounds
	}
	if rounds == 0 {
		cfg, cfgErr := config.Load(as.steerRootFor(repo))
		if cfgErr != nil {
			log.Printf("attention: load config for the review cap of %s#%d, naming the default (fail-open): %v",
				repo, issue, cfgErr)
		}
		rounds = cfg.ResolveReviewMaxRounds()
	}
	var body strings.Builder
	fmt.Fprintf(&body, "The independent review of %s (\"%s\") reached its cap of %d rounds, so the run stopped. "+
		"This issue is parked; the rest of the repository keeps dispatching.\n\n", key, attention.EscapeMarkdown(title), rounds)
	if rec != nil {
		fingerprint = "review-cap:" + rec.RunID
		writeReviewCapRecord(&body, rec, probeReviewCapLocation(as.steerRootFor(repo), rec.Worktree, issue))
	} else {
		fmt.Fprintf(&body, "No review record was found: %s\n\n", attention.EscapeMarkdown(detail))
	}
	body.WriteString("Release re-runs the pipeline with a fresh round count. It does not resume from the worktree.")

	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keyReviewCap(repo, issue),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("Review cap reached — #%d", issue),
		Body:           body.String(),
		Producer:       producerReviewCap,
		Standing:       true,
		Fingerprint:    fingerprint,
		Context: attention.Context{Repo: repo, Issue: issue, Stage: review.Stage,
			Blocker: TerminalKindReviewCapReached},
		Options: []attention.Option{
			{ID: "release", Label: "Release the issue", Verb: attention.VerbAutonomousClearIssueFailures,
				Args: map[string]any{"key": key, "then": "autonomous.rescan"}, Style: attention.StylePrimary},
			noopOption("park", "Keep it parked"),
		},
		DefaultAction: "park",
		ExpiresAt:     standingExpiry(),
		Steer:         &attention.Steer{Enabled: true, Hint: "Note what you changed before releasing the issue"},
	})
}

// keyResumeNoOp is the sticky identity of an issue's no-op merge card.
func keyResumeNoOp(repo string, issue int) string {
	return fmt.Sprintf("%s:%s#%d", producerResumeNoOp, repo, issue)
}

// raiseResumeNoOp surfaces an issue parked after a resumed run merged nothing
// (#2878). Standing like the review cap: the hold lasts until an operator
// releases it, and the release retracts the card.
func (as *AutonomousScheduler) raiseResumeNoOp(repo string, issue int, title string) {
	key := fmt.Sprintf("%s#%d", repo, issue)
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keyResumeNoOp(repo, issue),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("No-op merge — #%d", issue),
		Body: fmt.Sprintf("A run of %s (\"%s\") resumed at pr-merge, found the PR already merged and did no work. "+
			"This issue is parked in Backlog; the rest of the repository keeps dispatching.\n\n"+
			"%s", key, attention.EscapeMarkdown(title), TerminalKindRemediation(TerminalKindResumeNoOp)),
		Producer: producerResumeNoOp,
		Standing: true,
		// A standing card needs a fingerprint or the store refuses it. Each
		// no-op gets its own, as the review cap does (#2876): a constant one
		// would match the record an operator released and suppress the next
		// no-op's card, leaving the issue parked with nothing to act on.
		Fingerprint: fmt.Sprintf("%s:%d", TerminalKindResumeNoOp, time.Now().UnixNano()),
		Context:     attention.Context{Repo: repo, Issue: issue, Stage: "pr-merge", Blocker: TerminalKindResumeNoOp},
		Options: []attention.Option{
			{ID: "release", Label: "Release the issue", Verb: attention.VerbAutonomousClearIssueFailures,
				Args: map[string]any{"key": key, "then": "autonomous.rescan"}, Style: attention.StylePrimary},
			noopOption("park", "Keep it parked"),
		},
		DefaultAction: "park",
		ExpiresAt:     standingExpiry(),
	})
}

// keyHostSlept is the sticky identity of an issue's host-slept card.
func keyHostSlept(repo string, issue int) string {
	return fmt.Sprintf("%s:%s#%d", producerHostSlept, repo, issue)
}

// raiseHostSlept tells the operator that a run of repo#issue lost its stage to
// host sleep (#3136). It is informational: the run is already booked as
// infrastructure and will retry, nothing is halted and no lifetime attempt was
// charged. detail is the host_slept stage error, which carries how long the
// host slept and the remedy. The text never calls the run a validation failure:
// whatever limit expired, it expired while the host slept.
func (as *AutonomousScheduler) raiseHostSlept(repo string, issue int, title, detail string) {
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keyHostSlept(repo, issue),
		Kind:           attention.KindHandoff,
		Severity:       attention.SeverityFYI,
		Title:          fmt.Sprintf("Host slept — #%d will retry", issue),
		Body:           hostSleptCardBody(repo, issue, title, detail),
		Producer:       producerHostSlept,
		Context:        attention.Context{Repo: repo, Issue: issue, Blocker: TerminalKindHostSlept},
		Options: []attention.Option{
			noopOption("acknowledge", "Acknowledge"),
		},
		DefaultAction: "acknowledge",
		ExpiresAt:     standingExpiry(),
	})
}

// hostSleptCardBody renders the host-slept card's body.
func hostSleptCardBody(repo string, issue int, title, detail string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "A run of %s#%d (\"%s\") stopped because the host went to sleep while a stage was running. ", repo, issue, attention.EscapeMarkdown(title))
	b.WriteString("It was booked as infrastructure, not as a failure of the issue: no lifetime attempt was charged, ")
	b.WriteString("the repository keeps dispatching, and the issue returns to Ready and retries after a backoff.\n\n")
	if strings.TrimSpace(detail) != "" {
		b.WriteString(attention.EscapeMarkdown(strings.TrimSpace(strings.TrimPrefix(detail, HostSleptMarker))))
		b.WriteString("\n\n")
	} else {
		b.WriteString(HostSleptPrevention + "\n\n")
	}
	return b.String()
}

// retractResumeNoOp clears the card once the hold is released.
func (as *AutonomousScheduler) retractResumeNoOp(repo string, issue int) {
	as.retractCard(producerResumeNoOp, keyResumeNoOp(repo, issue))
}

// writeReviewCapRecord lists the last catch's findings and where the work is,
// as probed when the card is raised (#3059).
func writeReviewCapRecord(b *strings.Builder, rec *review.CapRecord, loc reviewCapLocation) {
	if len(rec.Outcome.Fix) == 0 {
		b.WriteString("The last review recorded no findings to fix.\n\n")
	} else {
		fmt.Fprintf(b, "Findings still standing, from the last finished review (%d):\n", len(rec.Outcome.Fix))
		for _, f := range rec.Outcome.Fix {
			where := f.File
			if f.Line != nil {
				where = fmt.Sprintf("%s:%d", f.File, *f.Line)
			}
			fmt.Fprintf(b, "- %s %s, %s: %s\n", f.Severity, f.Pass,
				attention.CodeSpan(where), attention.EscapeMarkdown(f.Claim))
		}
		b.WriteString("\n")
	}
	writeReviewCapLocation(b, loc)
}

// keyUntrustedAuthorSkip builds the sticky (producer, idempotency_key)
// identity for an untrusted-author skip card, keyed on repo#issue so
// re-observation from either gate (refinement or triage-promotion) updates
// the same card in place instead of spawning duplicates.
func keyUntrustedAuthorSkip(repo string, issue int) string {
	return fmt.Sprintf("%s:%s#%d", producerUntrustedAuthor, repo, issue)
}

// keySelfRepoRefusal builds the sticky (producer, idempotency_key) identity
// for a self-repo dispatch refusal (#292), keyed on repo#issue so both the
// prioritize-level gate and the enqueueItem defense-in-depth gate update one
// card in place.
func keySelfRepoRefusal(repo string, issue int) string {
	return fmt.Sprintf("%s:%s#%d", producerSelfRepoRefusal, repo, issue)
}

// raiseSelfRepoRefusal surfaces an fyi card when the self-repo guard (#292)
// refuses to dispatch an issue belonging to the repository that built the
// running binary. The refusal must be visible rather than a silent skip: the
// operator needs to know the issue exists and must be worked interactively
// (or the guard explicitly overridden). No repair option is offered — no
// registry verb clears the condition; only working the issue interactively
// or setting autonomous.allow_self_repo does (ADR 015 invariant 3).
func (as *AutonomousScheduler) raiseSelfRepoRefusal(repo string, issue int, title string) {
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keySelfRepoRefusal(repo, issue),
		Kind:           attention.KindHandoff,
		Severity:       attention.SeverityFYI,
		Title:          fmt.Sprintf("Self-repo issue refused — work #%d interactively", issue),
		Body: fmt.Sprintf("#%d (\"%s\") belongs to %s — the repository that built the RUNNING binary. "+
			"Autonomous refuses to dispatch it: a stage editing this repo can be destroyed by the "+
			"unfixed version of itself (#289 lost a completed implementation exactly this way, and a "+
			"fix to the execution machinery does not take effect until rebuild+reload, so the pipeline "+
			"would keep running the broken version while repeatedly trying to fix it). Work the issue "+
			"in an interactive session; to override deliberately, set autonomous.allow_self_repo: true "+
			"or pass --allow-self-repo.",
			issue, attention.EscapeMarkdown(title), repo),
		Producer: producerSelfRepoRefusal,
		Standing: true,
		// Constant fingerprint: the verdict for a given issue cannot change
		// cycle to cycle unless config or the binary's origin changes, so
		// this alerts once and stays muted until resolved or retracted.
		Fingerprint: "refused:self-repo",
		Context:     attention.Context{Repo: repo, Issue: issue, Blocker: "self-repo guard (#292)"},
		Options: []attention.Option{
			noopOption("acknowledge", "Acknowledge (work interactively)"),
		},
		DefaultAction: "acknowledge",
		ExpiresAt:     standingExpiry(),
	})
}

// raiseUntrustedAuthorSkip surfaces a card when the eligibility gate (#2130)
// skips an issue at refinement candidate selection or Backlog→Ready
// promotion. Without it, an issue no writer vouched for silently disappears
// from autonomous consideration instead of being visible to a maintainer who
// can approve it. gateSite names the gate that skipped it ("refinement",
// "triage-promotion").
//
// The card offers no "promote" action: promoting the board status would not
// make the issue eligible, and the daemon applying the approval label would
// make the pipeline vouch for itself. Approval is a maintainer's own act.
func (as *AutonomousScheduler) raiseUntrustedAuthorSkip(owner, repo string, issue int, title string, d trust.Decision, gateSite string) {
	fullRepo := fmt.Sprintf("%s/%s", owner, repo)
	author := d.Author
	if author == "" {
		author = "(unknown)"
	}
	level := string(d.AuthorLevel)
	if level == "" {
		level = "unknown"
	}
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keyUntrustedAuthorSkip(fullRepo, issue),
		Kind:           attention.KindApprove,
		Severity:       attention.SeverityFYI,
		Title:          fmt.Sprintf("Not vouched for, skipped at %s — #%d", gateSite, issue),
		Body: fmt.Sprintf("#%d (\"%s\") was skipped by the eligibility gate at %s. %s. "+
			"Review the issue. Where the pipeline runs as a GitHub App, a user with write access can "+
			"apply `%s` to approve it; any later edit to its title or body voids the approval.",
			issue, attention.EscapeMarkdown(title), gateSite, attention.EscapeMarkdown(d.Reason), trust.ApprovedLabel),
		Producer: producerUntrustedAuthor,
		Standing: true,
		// Constant fingerprint: the verdict for a given issue does not change
		// cycle to cycle until someone approves it, so this alerts once and
		// stays muted until a human resolves it.
		Fingerprint: "skipped:untrusted-author",
		Context: attention.Context{Repo: fullRepo, Issue: issue,
			Blocker: fmt.Sprintf("author=%s permission=%s", author, level)},
		Options:       []attention.Option{noopOption("leave", "Leave skipped")},
		DefaultAction: "leave",
		ExpiresAt:     standingExpiry(),
		Steer:         &attention.Steer{Enabled: true, Hint: "Note why this issue should (or should not) be approved"},
	})
}

// raiseRefinementLabelsMissing surfaces the repo-level provisioning gap that
// makes autonomous refinement unrecordable (#993).
//
// Severity is deliberately not FYI. Before the preflight existed, this
// condition did not degrade — it produced an unbounded loop that rewrote
// human-reviewed issue bodies at the safety rail's cap, indefinitely, with no
// operator-visible signal at all. The card is the signal that was missing.
func (as *AutonomousScheduler) raiseRefinementLabelsMissing(owner, repo string, missing []string) {
	fullRepo := fmt.Sprintf("%s/%s", owner, repo)
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keyRefinementLabels(fullRepo),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("Refinement disabled on %s — missing required label(s)", fullRepo),
		Body: fmt.Sprintf("Autonomous refinement is skipping %s because the repository is missing the "+
			"required label(s) %s. The pipeline uses these labels as its only durable record that an "+
			"issue has been refined, so without them a refined issue is re-selected on every cycle and "+
			"its body is rewritten again. Refinement is skipped for this repo until the labels exist.\n\n"+
			"Fix: `nightgauge label ensure --owner %s --repo %s`",
			fullRepo, strings.Join(missing, ", "), owner, repo),
		Producer: producerRefinementLabels,
		Standing: true,
		// Constant fingerprint: the set of missing labels is a property of the
		// repo and does not change between cycles. Re-raising on every cycle
		// with a varying fingerprint would defeat mute-until-changed.
		Fingerprint: "labels:missing",
		Context:     attention.Context{Repo: fullRepo, Blocker: strings.Join(missing, ",")},
		Options: []attention.Option{
			noopOption("ack", "Acknowledge"),
		},
		DefaultAction: "ack",
		ExpiresAt:     standingExpiry(),
	})
}

// raiseRefinementExhausted surfaces a single issue that has failed refinement
// maxRefinementFailures times in a row and will no longer be retried (#993).
//
// This is the counterpart to the threshold itself: giving up silently would
// trade a visible runaway loop for an invisible stall, which is the worse of
// the two failures.
func (as *AutonomousScheduler) raiseRefinementExhausted(owner, repo string, issue int, title string) {
	fullRepo := fmt.Sprintf("%s/%s", owner, repo)
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keyRefinementExhausted(fullRepo, issue),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("Refinement gave up on #%d after %d failures", issue, maxRefinementFailures),
		Body: fmt.Sprintf("#%d (\"%s\") failed refinement %d times consecutively and will not be retried "+
			"automatically. The most recent reason is recorded in the autonomous state's refinementFailed "+
			"list. A repeated failure here is usually a repo-level problem (a missing label, a revoked "+
			"token) rather than anything about the issue itself — check the daemon log for the reason "+
			"before re-queuing.",
			issue, attention.EscapeMarkdown(title), maxRefinementFailures),
		Producer:      producerRefinementExhausted,
		Standing:      true,
		Fingerprint:   "refinement:exhausted",
		Context:       attention.Context{Repo: fullRepo, Issue: issue},
		Options:       []attention.Option{noopOption("ack", "Acknowledge")},
		DefaultAction: "ack",
		ExpiresAt:     standingExpiry(),
		Steer:         &attention.Steer{Enabled: true, Hint: "Note what should happen to this issue"},
	})
}

// safetyRailKind reduces a CheckBeforeEnqueue reason to the stable name of the
// rail that produced it.
//
// The fingerprint drives mute-until-changed, so it must NOT be the raw reason:
// those embed live counters ("used 412300 + estimate 0 > ceiling 500000"), which
// change on almost every evaluation and would re-alert a condition the operator
// already muted. The rail identity is what actually changed or did not.
//
// Prefix-matched against the reasons CheckBeforeEnqueue constructs
// (internal/orchestrator/safety_rails.go). An unrecognised reason falls back to
// "other" rather than to the raw string — a new rail should show up as one
// steady unknown, not as a stream of distinct fingerprints.
func safetyRailKind(reason string) string {
	switch {
	case strings.HasPrefix(reason, "budget ceiling"):
		return "budget-ceiling"
	case strings.HasPrefix(reason, "circuit breaker"):
		return "circuit-breaker"
	case strings.HasPrefix(reason, "rate limit"):
		return "rate-limit"
	case strings.HasPrefix(reason, "health gate"):
		return "health-gate"
	case strings.HasPrefix(reason, "paused for epic checkpoint"):
		return "epic-checkpoint"
	default:
		return "other"
	}
}

// keySafetyRailTrip is the fleet-scoped identity for a tripped safety rail.// keySafetyRailTrip is the fleet-scoped identity for a tripped safety rail.
// There is one fleet, so there is one key — a second rail tripping while the
// first is unresolved updates the card rather than stacking a new one.
const keySafetyRailTrip = producerSafetyRailTrip + ":fleet"

// raiseSafetyRailTrip surfaces the fleet halt that a tripped safety rail causes.
//
// Every rail already latched a MACHINE halt here — one that survives restart and
// makes ResumeUnlessMachineHalted refuse to auto-resume, logging "resolve the
// card or Resume explicitly". There was no card. The only operator signal was a
// VSCode status-bar icon, or one log line under `nightgauge autonomous run`.
//
// That gap was survivable while the rails that could trip were ones an operator
// had explicitly tuned. It stops being survivable with #991: the epic checkpoint
// defaults to ON and now actually fires, so a routine epic completion stops the
// entire fleet across every repo. A halt this cheap to reach must be this
// visible.
func (as *AutonomousScheduler) raiseSafetyRailTrip(reason string, epicRef string) {
	body := fmt.Sprintf("Autonomous dispatch is stopped across every repository: %s\n\n"+
		"This is a machine-raised halt — it survives a restart, and Start will refuse to "+
		"resume it. Resolve this card, or resume explicitly, once you have decided the "+
		"fleet should continue.", attention.EscapeMarkdown(reason))
	if epicRef != "" {
		body = fmt.Sprintf("Epic %s finished and the between-epic checkpoint paused the fleet for "+
			"human review.\n\n%s\n\nThe checkpoint is `autonomous.safety_rails.epic_checkpoint` "+
			"and defaults to true. Set it to false to run epic after epic unattended.",
			epicRef, body)
	}

	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keySafetyRailTrip,
		Kind:           attention.KindResume,
		// The fleet is stopped, not one run. This is the severity that exists
		// precisely for "interrupt someone".
		Severity: attention.SeverityBlockingFleet,
		Title:    "Autonomous fleet halted by a safety rail",
		Body:     body,
		Producer: producerSafetyRailTrip,
		Standing: true,
		// Fingerprint on the REASON so a different rail tripping re-alerts
		// instead of being muted under the previous rail's resolution.
		Fingerprint:   "rail:" + safetyRailKind(reason),
		Context:       attention.Context{Blocker: reason},
		Options:       []attention.Option{noopOption("ack", "Acknowledge — resume from the Action Center")},
		DefaultAction: "ack",
		ExpiresAt:     standingExpiry(),
		Steer:         &attention.Steer{Enabled: true, Hint: "Note why the fleet should resume"},
	})
}

// resolveSafetyRailTrip retracts the halt card once the fleet is resumed.
func (as *AutonomousScheduler) resolveSafetyRailTrip() {
	if as == nil || as.attention == nil {
		return
	}
	if _, err := as.attention.AutoResolveKey(producerSafetyRailTrip, keySafetyRailTrip); err != nil {
		log.Printf("attention: auto-resolve %q failed (fail-open): %v", producerSafetyRailTrip, err)
	}
}

// resolveRefinementLabels retracts a repo's missing-label card the moment the
// preflight passes for that repo.
//
// A targeted single-key retract, not autoResolveAttention: the refinement cycle
// can stop scanning early when the workspace-wide semaphore is saturated, so a
// given cycle has NOT necessarily observed every repo the producer holds a card
// for — and AutoResolveUnobserved would then retract cards whose condition it
// simply never looked at. An empty observed set must never mean "I could not
// look".
//
// Without this the card outlives its condition: the operator runs
// `nightgauge label ensure`, refinement resumes, and the Action Center still
// says refinement is disabled — the "notification that never clears" failure
// this producer exists to avoid rather than reproduce.
func (as *AutonomousScheduler) resolveRefinementLabels(fullRepo string) {
	if as == nil || as.attention == nil {
		return
	}
	// Also clear the log-once latch, so a repo that regresses warns again
	// instead of failing silently the second time.
	as.mu.Lock()
	delete(as.refinementWarned, "labels:"+fullRepo)
	delete(as.refinementWarned, "labelcheck:"+fullRepo)
	as.mu.Unlock()

	resolved, err := as.attention.AutoResolveKey(producerRefinementLabels, keyRefinementLabels(fullRepo))
	if err != nil {
		log.Printf("attention: auto-resolve %q failed (fail-open): %v", producerRefinementLabels, err)
		return
	}
	if resolved {
		log.Printf("attention: %s now has its required labels — retracted the refinement-disabled card", fullRepo)
	}
}

// resolveRefinementExhausted retracts an issue's give-up card once refinement
// succeeds for it again. Same single-key rationale as above: one refineIssue
// call observes one issue, never the producer's whole set.
func (as *AutonomousScheduler) resolveRefinementExhausted(fullRepo string, issue int) {
	if as == nil || as.attention == nil {
		return
	}
	as.mu.Lock()
	delete(as.refinementWarned, fmt.Sprintf("gaveup:%s#%d", fullRepo, issue))
	as.mu.Unlock()

	if _, err := as.attention.AutoResolveKey(producerRefinementExhausted, keyRefinementExhausted(fullRepo, issue)); err != nil {
		log.Printf("attention: auto-resolve %q failed (fail-open): %v", producerRefinementExhausted, err)
	}
}

// retractArchitectureApproval clears one issue's approval card once the gate is
// demonstrably satisfied — the issue ran to completion, which it cannot do while
// the gate is still blocking it.
//
// This covers approval granted OUT of band: a human who adds the label with gh
// (or writes the approval file) never touches the card, and without this it
// would sit in the inbox indefinitely — the exact "notification that never
// clears" failure this producer is supposed to avoid, not reproduce.
//
// AutoResolveUnobserved retracts whatever is NOT in the observed set, so the
// observed set is every other open card of this producer. Listing is a local
// store read, not a forge call, so this costs no API budget.
func (as *AutonomousScheduler) retractArchitectureApproval(repo string, issue int) {
	as.retractCard(producerArchitectureApprove, keyArchitectureApproval(repo, issue))
}

// retractReviewCap clears a capped issue's card once its hold is released, by
// the card or from the CLI (#2865).
func (as *AutonomousScheduler) retractReviewCap(repo string, issue int) {
	as.retractCard(producerReviewCap, keyReviewCap(repo, issue))
}

func (as *AutonomousScheduler) retractCard(producer, target string) {
	if as == nil || as.attention == nil {
		return
	}
	reqs, err := as.attention.List(attention.ListFilter{})
	if err != nil {
		log.Printf("attention: retract %q list failed (fail-open): %v", producer, err)
		return
	}
	observed := make([]string, 0, len(reqs))
	for _, r := range reqs {
		if r.Producer != producer || r.IdempotencyKey == target {
			continue
		}
		observed = append(observed, r.IdempotencyKey)
	}
	as.autoResolveAttention(producer, observed)
}

// --- Producer (unnumbered): terminal failure halt (per-issue, fleet-blocking) ---

// RaiseTerminalFailure surfaces the terminal stage failure that caused
// haltQueueOnSlotFailure to pause the whole fleet (#148).
//
// Before this, the pause recorded only PauseReason/PauseTriggeredBy on
// AutonomousState — no card at all. One idle-scan cycle later
// raiseWorkExhaustion fired a misleading "Fleet idle — N promotable" over the
// top of it: a halted queue satisfies remaining==0 && running==0 exactly like
// an empty one, so the operator's only card actively recommended the wrong
// action.
//
// blocking_fleet, not blocking_run: haltQueueOnSlotFailure stops the whole
// queue, not just this one issue. Exported so the IPC autonomous.pause
// handler (internal/ipc/server.go) can raise it right after Pause() succeeds,
// carrying whatever structured fields ConcurrentPipelineManager.
// haltQueueOnSlotFailure had in scope at the call site.
//
// stage/terminalKind/costUSD degrade gracefully when empty/zero. costUSD is
// the run's total spend including the failing stage: the IPC "failed" stage
// transition books the terminating stage's cost into TotalCostUSD (#293),
// mirroring the Go scheduler path's #146 plumbing, and the extension passes
// that total through.
func (as *AutonomousScheduler) RaiseTerminalFailure(repo string, issue int, stage, terminalKind string, costUSD float64) {
	if as == nil {
		return
	}
	if stage == "" {
		stage = "unknown"
	}
	if terminalKind == "" {
		terminalKind = "unknown"
	}

	// A run lost to host sleep halts nothing (#3136): PauseRepo declines it,
	// and the host-slept card, not a halt card, is what the operator sees.
	if terminalKind == TerminalKindHostSlept {
		return
	}

	key := fmt.Sprintf("%s#%d", repo, issue)
	as.mu.Lock()
	lifetimeFails := 0
	if as.state != nil && as.state.LifetimeIssueFailures != nil {
		lifetimeFails = as.state.LifetimeIssueFailures[key]
	}
	haltReason := ""
	if as.state != nil {
		if halt, ok := as.state.PausedRepos[repo]; ok {
			haltReason = halt.Reason
		}
	}
	as.mu.Unlock()
	attemptsRemaining := MaxLifetimeFailuresPerIssue - lifetimeFails
	if attemptsRemaining < 0 {
		attemptsRemaining = 0
	}

	var b strings.Builder
	b.WriteString(fmt.Sprintf("Issue #%d failed terminally at %s (%s) and halted dispatch for %s — no further issues in this repository start until it is resolved. Every OTHER repository in the workspace keeps running (#1148), and runs already in flight are untouched.\n\n", issue, stage, terminalKind, repo))
	if terminalKind == TerminalKindAbandonedCommit {
		b.WriteString("A recovery attempt already found committed, unmerged work on this branch (clean tree, ahead of base) but could not resume automatically. The commit is still there — retry will resume at pr-create rather than re-deriving the work from scratch.\n\n")
	}
	if terminalKind == TerminalKindMergeConflict && haltReason != "" {
		// #2841: the halt reason carries the conflicting files.
		b.WriteString(attention.EscapeMarkdown(haltReason) + "\n\n")
	}
	if terminalKind == TerminalKindCommitOrphaned {
		b.WriteString("A killed stage's commit landed off the expected feature branch (most likely a stray `temp-pre-push-<n>` branch left over from a SIGKILL mid pre-push validation) and self-heal could not check out the feature branch to recover it. The commit itself was NOT deleted — the worktree/branch cleanup guard preserves anything ahead of the base branch. Push the stranded branch and open a PR from it by hand before retrying; a plain Retry re-dispatches into a fresh worktree and re-derives the work from scratch instead of reusing the commit.\n\n")
	}
	if costUSD > 0 {
		b.WriteString(fmt.Sprintf("Cost so far: $%.2f.\n\n", costUSD))
	}
	if attemptsRemaining > 0 {
		b.WriteString(fmt.Sprintf("%d attempt(s) remain before the lifetime failure cap (%d) permanently blocks this issue.\n\n", attemptsRemaining, MaxLifetimeFailuresPerIssue))
	} else {
		b.WriteString(fmt.Sprintf("The lifetime failure cap (%d) has been reached — no further automatic retries will be accepted for this issue.\n\n", MaxLifetimeFailuresPerIssue))
	}
	b.WriteString("Retry clears the failure cooldown, releases this repository's halt and re-runs the whole pipeline from issue-pickup — it re-derives work already committed to the branch, it does not resume mid-pipeline. Park leaves this repository halted for manual triage.")

	options := []attention.Option{
		{ID: "retry", Label: "Retry", Verb: attention.VerbAutonomousClearIssueFailures,
			// #1148: resumeRepo, not resume. The halt this card names is scoped
			// to one repository, so its Retry must release exactly that — a
			// fleet-wide resume from a repo-scoped card would clear halts on
			// repos the operator never looked at.
			Args: map[string]any{"key": key, "then": "autonomous.resumeRepo"}, Style: attention.StylePrimary},
	}
	if attemptsRemaining > 0 {
		options = append(options, attention.Option{
			ID: "retry-escalate", Label: "Retry with escalation", Verb: attention.VerbRunRetryWithEscalation,
			Args: map[string]any{"key": key, "issueNumber": issue, "then": "autonomous.resumeRepo"}, Style: attention.StyleDefault,
		})
	}
	options = append(options, noopOption("park", "Park — leave this repository halted for manual triage"))

	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keyTerminalFailure(repo, issue),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingFleet,
		Title:          fmt.Sprintf("%s halted — #%d failed at %s", repo, issue, stage),
		Body:           b.String(),
		Producer:       producerTerminalFailure,
		Context:        attention.Context{Repo: repo, Issue: issue, Stage: stage, CostSoFarUSD: costUSD, Blocker: terminalKind},
		Standing:       true,
		// Material state: which issue, which stage, which terminal kind. No
		// cost and no timestamp — cost moves as the run's own estimate
		// refines and a moving fingerprint would re-alert every cycle
		// (docs/ATTENTION_PRODUCERS.md invariant 2).
		Fingerprint:   fmt.Sprintf("issue:%s#%d stage:%s kind:%s", repo, issue, stage, terminalKind),
		Options:       options,
		DefaultAction: attention.ExpireNoop,
		ExpiresAt:     standingExpiry(),
		Steer:         &attention.Steer{Enabled: true, Hint: "Note what to fix before retrying"},
	})
}

// reconcileTerminalFailureCards re-evaluates the terminal-failure halt
// condition on the idle-scan cycle (#148). RaiseTerminalFailure fires once,
// from the IPC pause handler, with fields this cycle has no way to
// re-derive — so instead of re-raising every cycle, this keeps every open
// terminal-failure card alive for as long as the fleet is still paused for
// that reason, and retracts all of them the instant it is not (Resume()
// cleared the pause, or a human resumed some other way). Mirrors the
// standing-producer auto-resolve contract (docs/ATTENTION_PRODUCERS.md)
// without needing AutonomousState to carry the raise-time fields again.
//
// Fail-open: a list error — or an autonomous state we cannot read at all —
// leaves existing cards untouched rather than retracting them; invariant 1,
// "I could not look" is never "nothing is wrong". Only a state we DID read,
// and which is genuinely no longer halted for this reason, retracts.
func (as *AutonomousScheduler) reconcileTerminalFailureCards() {
	if as == nil || as.attention == nil {
		return
	}
	// Three states, not two (#302). Folding an unreadable state into
	// "not halted" hands it to the retraction branch, which clears every open
	// card while the halt is still in force — invariant 1 violated by the one
	// path that never looked.
	as.mu.Lock()
	readable := as.state != nil
	// One definition of "the fleet is halted on a slot failure", shared with
	// the fleet-idle suppression guard in runCycle (#405) — two copies of the
	// same conjunct is how one state rewrite silently broke both producers at
	// once. It reads the halt LATCH, so no exit-path status rewrite can make
	// the cards retract themselves.
	// #1148: OR the repo-scoped halt in. Scoping the halt to one repository
	// must not retract the card that names the failure — the card IS how the
	// operator learns which repo stopped and why.
	stillHalted := readable && (haltedOnSlotFailure(as.state) || anyRepoHaltedOnSlotFailure(as.state))
	as.mu.Unlock()

	if !readable {
		log.Printf("attention: WARN %q reconcile skipped (fail-open): autonomous state unavailable — retracting nothing", producerTerminalFailure)
		return
	}
	if !stillHalted {
		as.autoResolveAttention(producerTerminalFailure, nil)
		return
	}
	reqs, err := as.attention.List(attention.ListFilter{})
	if err != nil {
		log.Printf("attention: list %q failed (fail-open): %v", producerTerminalFailure, err)
		return
	}
	observed := make([]string, 0, len(reqs))
	for _, r := range reqs {
		if r.Producer == producerTerminalFailure {
			observed = append(observed, r.IdempotencyKey)
		}
	}
	as.autoResolveAttention(producerTerminalFailure, observed)
}

// --- Producer 8: watchdog / stuck-epic (per-epic) ----------------------------

// raiseStuckEpic surfaces an epic the watchdog flagged as stalled (open with
// open sub-issues, zero eligible work, no running pipeline).
//
// Standing (#108): a stalled epic stays stalled until someone unblocks it, and
// the watchdog re-detects it on every idle cycle. summary is StuckEpic.Summary()
// — the blocker set sorted by sub-issue number, each with its board status or
// taxonomy failure kind — so it is material state and doubles as the
// fingerprint. It carries no timestamp, elapsed duration, or counter, which is
// what makes that safe; a different set of blockers is a genuine change and
// re-alerts.
func (as *AutonomousScheduler) raiseStuckEpic(repo string, epic int, title, summary string) {
	owner, name := splitRepo(repo)
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keyStuckEpic(repo, epic),
		Kind:           attention.KindChoose,
		Severity:       attention.SeverityFYI,
		Title:          fmt.Sprintf("Epic stalled: %s (#%d)", title, epic),
		Body:           summary,
		Producer:       producerStuckEpic,
		Context:        attention.Context{Repo: repo, Issue: epic, Blocker: summary},
		Standing:       true,
		Fingerprint:    "stall:" + summary,
		Options: []attention.Option{
			{ID: "escalate", Label: "Escalate model & retry", Verb: attention.VerbRunRetryWithEscalation,
				Args: map[string]any{"issueNumber": epic, "tier": "opus"}, Style: attention.StylePrimary},
			{ID: "requeue", Label: "Requeue epic", Verb: attention.VerbQueueAdd,
				Args: map[string]any{"owner": owner, "repo": name, "issueNumber": epic, "title": title}, Style: attention.StyleDefault},
			noopOption("wait", "Wait"),
		},
		DefaultAction: "wait",
		ExpiresAt:     standingExpiry(),
		Steer:         &attention.Steer{Enabled: true, Hint: "Tell the pipeline what to do differently on retry"},
	})
}

// --- Producer 4: budget ceiling hit (run-scoped, Scheduler) ------------------

// ProposedCeilingUSD is the single rule for "what ceiling should the card
// offer?" — a 50% raise above the enforced ceiling, floored above what the run
// already spent so the offer is never below the bill.
//
// Extracted (#305) because BOTH terminal paths must propose the same number.
// The Go scheduler and the extension's between-stage ceiling check reach the
// same dead end; if each did the arithmetic itself, the two cards would offer
// different ceilings for the same overrun and the parity test would still pass
// on every field that is not a number.
func ProposedCeilingUSD(enforcedCeilingUSD, spentUSD float64) float64 {
	proposed := enforcedCeilingUSD * 1.5
	if proposed <= spentUSD {
		proposed = spentUSD * 1.5
	}
	return proposed
}

// BuildBudgetCeilingHit constructs the budget-ceiling card. Pure: it takes
// scalars and returns the record, so the Go scheduler path and the IPC raise
// verb (#305) produce a byte-identical DecisionRequest from the same inputs
// rather than two hand-aligned builders.
//
// proposedCeilingUSD <= 0 means THE SPEND COULD NOT BE CORROBORATED, and the
// card is built WITHOUT the `budget.raiseCeiling` option (fixed in review).
// Resolving that option persists a workspace-global dollar ceiling override, so
// the offer may only be made when the numbers behind it came from state the
// daemon itself recorded. When they did not, the honest card is the one that
// says a ceiling stop was reported and asks a human to look — never a
// one-click raise whose magnitude nothing corroborated. `costUSD` is likewise
// the RECORDED spend; a builder that had to invent it would be printing a
// caller's assertion as fact on an operator's screen.
func BuildBudgetCeilingHit(repo string, issue int, runID string, costUSD, proposedCeilingUSD float64) attention.DecisionRequest {
	owner, name := splitRepo(repo)

	title := fmt.Sprintf("Budget ceiling hit — $%.2f spent on #%d", costUSD, issue)
	body := fmt.Sprintf("Run #%d hit the pipeline budget ceiling. Raise the ceiling to $%.2f and retry, or halt.", issue, proposedCeilingUSD)
	options := []attention.Option{
		{ID: "raise", Label: fmt.Sprintf("Raise to $%.2f & retry", proposedCeilingUSD), Verb: attention.VerbBudgetRaiseCeiling,
			Args: map[string]any{"owner": owner, "repo": name, "issueNumber": issue, "ceilingUsd": proposedCeilingUSD, "title": ""}, Style: attention.StylePrimary},
		noopOption("halt", "Halt run"),
	}
	if proposedCeilingUSD <= 0 {
		title = fmt.Sprintf("Budget ceiling stop reported for #%d", issue)
		body = fmt.Sprintf(
			"A budget-ceiling stop was reported for #%d, but this daemon has no recorded spend for that run — "+
				"so the raise-and-retry option is deliberately NOT offered here.\n\n"+
				"Resolving that option persists a workspace-wide runtime ceiling override, and the amount would "+
				"have had to come from the report rather than from state this daemon recorded itself. "+
				"Check the run's cost in the pipeline history, then raise the ceiling in config if it should go up.",
			issue)
		options = []attention.Option{
			noopOption("acknowledged", "Acknowledged"),
			noopOption("halt", "Halt run"),
		}
	}

	return attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("budget-ceiling:%s#%d", repo, issue),
		Kind:           attention.KindApprove,
		Severity:       attention.SeverityBlockingRun,
		Title:          title,
		Body:           body,
		Producer:       "budget-ceiling",
		Context:        attention.Context{Repo: repo, Issue: issue, RunID: runID, CostSoFarUSD: costUSD, Blocker: "pipeline budget ceiling exceeded", TraceRef: runTraceRef(runID)},
		Options:        options,
		DefaultAction:  "halt",
		ExpiresAt:      expiryFromNow(1 * time.Hour),
		Steer:          &attention.Steer{Enabled: true, Hint: "Add context for raising the ceiling, or for halting"},
	}
}

// raiseBudgetCeilingHit surfaces a run terminated by the pipeline budget
// ceiling. approve kind. raise-to option carries the proposed higher ceiling.
func (s *Scheduler) raiseBudgetCeilingHit(repo string, issue int, runID string, costUSD, proposedCeilingUSD float64) {
	s.raiseAttention(BuildBudgetCeilingHit(repo, issue, runID, costUSD, proposedCeilingUSD))
}

// --- Producer 6: branch-protection block (run-scoped, Scheduler) -------------

// BuildBranchProtectionBlock constructs the branch-protection card. Pure, for
// the same reason as BuildBudgetCeilingHit (#305).
//
// `reason` must be a pr-merge punt reason as produced by
// stages.Decide — NOT prose. Both paths derive it from the same decision
// matrix over the same PR snapshot, so the card's body and the
// IsBranchProtectionPunt gate read identical text no matter which surface
// observed the block.
func BuildBranchProtectionBlock(repo string, issue, prNumber int, runID, reason string) attention.DecisionRequest {
	return attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("branch-protection:%s#%d", repo, issue),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("PR #%d blocked by branch protection", prNumber),
		Body:           fmt.Sprintf("pr-merge could not merge PR #%d: %s. Fix the failing check / approval on GitHub, then retry.", prNumber, attention.EscapeMarkdown(reason)),
		Producer:       "branch-protection",
		// PR is what the sweep's human-gate producer dedupes against: the same
		// blocked PR seen from a run and from a repo scan is one fact.
		Context: attention.Context{Repo: repo, Issue: issue, PR: prNumber, RunID: runID, Stage: "pr-merge", Blocker: reason, TraceRef: runTraceRef(runID)},
		Options: []attention.Option{
			{ID: "retry-after-fix", Label: "Retry after fix", Verb: attention.VerbAutonomousClearIssueFailures,
				Args: map[string]any{"key": fmt.Sprintf("%s#%d", repo, issue), "then": "autonomous.rescan"}, Style: attention.StylePrimary},
			noopOption("wait", "Wait — human fixing"),
		},
		DefaultAction: attention.ExpireNoop,
		ExpiresAt:     expiryFromNow(48 * time.Hour),
		Steer:         &attention.Steer{Enabled: true, Hint: "Tell the pipeline what to do differently on retry"},
	}
}

// ProducerPrMergeParked names the parked-PR producer (#3339).
const ProducerPrMergeParked = "pr-merge-parked"

func keyPrMergeParked(repo string, issue int) string {
	return fmt.Sprintf("%s:%s#%d", ProducerPrMergeParked, repo, issue)
}

// BuildPrMergeParkedBlock is the card for a failed run whose issue the
// scheduler parked in In review behind its open PR (#3339). It is raised by the
// pr-merge sideline branch, the generic failure revert and orphaned-run
// recovery (#3345), and retracted by reconcilePrMergeParkedCards or a later
// successful run. Without it the issue sits off the dispatch path with nothing
// in the Action Center. The 48h expiry is deliberate: the sweep retracts only
// on evidence, so expiry is the backstop for a card it can never judge. The key
// is distinct from the branch-protection card: that one is raised on a punt,
// this one when the run failed.
func BuildPrMergeParkedBlock(repo string, issue, prNumber int, runID, reason string) attention.DecisionRequest {
	if pmstages.ReasonHeadHas(reason, pmstages.ReasonMergeQueueBaseFailure) {
		return buildPrMergeBaseFailureBlock(repo, issue, prNumber, runID, reason)
	}
	return attention.DecisionRequest{
		IdempotencyKey: keyPrMergeParked(repo, issue),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("#%d: PR #%d parked in In review — pr-merge failed", issue, prNumber),
		Body: fmt.Sprintf("pr-merge failed and PR #%d was parked in In review: %s. Fix the PR or its checks on GitHub, then retry.",
			prNumber, attention.EscapeMarkdown(reason)),
		Producer: ProducerPrMergeParked,
		Context:  attention.Context{Repo: repo, Issue: issue, PR: prNumber, RunID: runID, Stage: "pr-merge", Blocker: reason, TraceRef: runTraceRef(runID)},
		// Standing so the scheduler can retract it once the PR merges or the
		// issue leaves In review (#3345). Each failed run is its own event, so
		// each raise carries its own fingerprint: a failure after a "retry
		// after fix" re-alerts instead of matching the resolved card (#2876).
		Standing:    true,
		Fingerprint: fmt.Sprintf("parked:pr#%d:%d", prNumber, time.Now().UnixNano()),
		Options: []attention.Option{
			{ID: "retry-after-fix", Label: "Retry after fix", Verb: attention.VerbAutonomousClearIssueFailures,
				Args: map[string]any{"key": fmt.Sprintf("%s#%d", repo, issue), "then": "autonomous.rescan"}, Style: attention.StylePrimary},
			noopOption("wait", "Wait — human fixing"),
		},
		DefaultAction: attention.ExpireNoop,
		ExpiresAt:     expiryFromNow(48 * time.Hour),
		Steer:         &attention.Steer{Enabled: true, Hint: "Tell the pipeline what to do differently on retry"},
	}
}

// buildPrMergeBaseFailureBlock is the parked card for a merge-group base
// failure (#3979): the failing job and step also failed without the PR, so
// the PR needs no change. Its primary retry-merge clears the issue's failures
// and marks the base failure for re-admission; the in-review reconcile then
// moves the CLEAN, green PR back to Ready, and the next dispatch resumes at
// pr-merge and re-enqueues the same PR without a feature-dev pass.
func buildPrMergeBaseFailureBlock(repo string, issue, prNumber int, runID, reason string) attention.DecisionRequest {
	return attention.DecisionRequest{
		IdempotencyKey: keyPrMergeParked(repo, issue),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("#%d: PR #%d parked — base failure, the PR needs no change", issue, prNumber),
		Body: fmt.Sprintf("The merge group for PR #%d failed in a check that also failed without the PR: %s. Re-enqueue once the base is green.",
			prNumber, attention.EscapeMarkdown(reason)),
		Producer:    ProducerPrMergeParked,
		Context:     attention.Context{Repo: repo, Issue: issue, PR: prNumber, RunID: runID, Stage: "pr-merge", Blocker: reason, TraceRef: runTraceRef(runID)},
		Standing:    true,
		Fingerprint: fmt.Sprintf("parked:pr#%d:%d", prNumber, time.Now().UnixNano()),
		Options: []attention.Option{
			{ID: "retry-merge", Label: "Retry merge", Verb: attention.VerbAutonomousClearIssueFailures,
				Args: map[string]any{"key": fmt.Sprintf("%s#%d", repo, issue), "then": "autonomous.rescan"}, Style: attention.StylePrimary},
			noopOption("wait", "Wait — base still red"),
		},
		DefaultAction: attention.ExpireNoop,
		ExpiresAt:     expiryFromNow(48 * time.Hour),
	}
}

// parkedPRReason is the parked card's reason: the run's own failure text when
// it has one, else the failure kind, else a generic line (#3345).
func parkedPRReason(kind, detail string) string {
	if d := strings.TrimSpace(detail); d != "" {
		return d
	}
	if k := strings.TrimSpace(kind); k != "" {
		return fmt.Sprintf("pipeline failed (%s) with PR open", k)
	}
	return "run ended with its PR open"
}

// retractPrMergeParked clears one issue's parked card, leaving every other
// card of the producer alone (#3345). Fail-open.
func (as *AutonomousScheduler) retractPrMergeParked(repo string, issue int) {
	if as == nil || as.attention == nil {
		return
	}
	if _, err := as.attention.AutoResolveKey(ProducerPrMergeParked, keyPrMergeParked(repo, issue)); err != nil {
		log.Printf("attention: retract %q failed (fail-open): %v", keyPrMergeParked(repo, issue), err)
	}
}

// reconcilePrMergeParkedCards clears parked cards whose condition ended, read
// from a fresh graph and the PR evidence refreshBlockedReadyPRs just wrote
// (#3345). A card is retracted when its issue is closed, has left In review,
// or its repo's open-PR listing succeeded without the issue's PR in it (merged
// or closed). Missing evidence retracts nothing (#265): an issue absent from
// the graph, or a repo whose listing failed, keeps its card. "In progress" is
// also left alone: a board read racing the failure's In review write shows it,
// and a re-dispatched run clears or re-raises the card when it ends.
func (as *AutonomousScheduler) reconcilePrMergeParkedCards(graph *depgraph.Graph) {
	if as == nil || as.attention == nil || graph == nil {
		return
	}
	reqs, err := as.attention.List(attention.ListFilter{})
	if err != nil {
		log.Printf("attention: %q sweep list failed (fail-open): %v", ProducerPrMergeParked, err)
		return
	}
	// Snapshot under as.mu, release before any store call (lock order #2528).
	as.mu.Lock()
	backed := as.inReviewPRBacked
	queryOK := as.prQueryOKRepos
	as.mu.Unlock()
	for _, r := range reqs {
		if r.Producer != ProducerPrMergeParked {
			continue
		}
		repo, issue := r.Context.Repo, r.Context.Issue
		key := fmt.Sprintf("%s#%d", repo, issue)
		node := graph.Nodes[key]
		if node == nil {
			continue
		}
		status := strings.ToLower(strings.TrimSpace(node.BoardStatus))
		switch {
		case strings.EqualFold(node.State, "CLOSED"):
		case status == "in progress":
			continue
		case !isWorkCompleteStatus(node.BoardStatus):
		case queryOK[repo] && !backed[key]:
		default:
			continue
		}
		log.Printf("attention: retracting %q — %s#%d is no longer parked behind an open PR", r.IdempotencyKey, repo, issue)
		as.retractPrMergeParked(repo, issue)
	}
}

// raiseBranchProtectionBlock surfaces a pr-merge punt caused by branch
// protection / a required check. unblock kind: it needs a human to fix.
func (s *Scheduler) raiseBranchProtectionBlock(repo string, issue, prNumber int, runID, reason string) {
	s.raiseAttention(BuildBranchProtectionBlock(repo, issue, prNumber, runID, reason))
}

// --- Producer 12: abandoned dispatch (run-scoped, extension-only) ------------
//
// TWELVE, not eleven. Number 11 in ADR-015 §F is "Unexercised deliverable"; the
// first cut of this producer labelled itself 11 too, so the same number named
// two different producers depending on which file you read (fixed in review).
// ADR-015 §F carries the authoritative row.
//
// The numbering rule these headers follow (ADR-015 §F, and pinned by
// TestProducerLabelsMatchTheADRNumbering): a number in a header must be the
// ADR's row for THAT producer, and a producer the ADR does not enumerate is
// labelled `(unnumbered)` rather than given a plausible-looking one. Round 3
// declared the invariant and left four headers violating it — 8 named the
// watchdog, the unexercised deliverable AND the branch fork; 9 named both
// `default-branch-health` and the terminal-failure halt.

// ProducerAbandonedDispatch names the force-clear producer (#305/#307).
const ProducerAbandonedDispatch = "abandoned-dispatch"

// AbandonedDispatchSituation names WHICH force-clear the card describes.
//
// One producer, THREE populations, and the first cut printed one fixed body for
// all of them — two of which it was false for (fixed in review). The
// force-clear funnel has two arms and each arm has two booking outcomes, and
// what an operator needs to know differs on every axis: whether a stage ever
// ran, whether a worktree exists to inspect, and whether the dispatch's
// terminal bookkeeping was actually booked by anyone. The situation is decided
// at the call site — `ConcurrentPipelineManager` already holds both facts
// synchronously before it raises — and it selects the body, never the options.
type AbandonedDispatchSituation string

const (
	// AbandonedReservationNeverStarted is the RESERVATION arm: the dispatch
	// wedged inside `startSlotInner` (worktree-manager resolution, a 15s
	// `git ls-remote`, `git worktree add`) and never became a slot. No stage
	// ran, no agent wrote anything, no `notifyStageTransition` ever fired — so
	// there is no uncommitted work to rescue and no recorded state to be stale.
	AbandonedReservationNeverStarted AbandonedDispatchSituation = "reservation-never-started"

	// AbandonedSlotWorktreePreserved is the SLOT arm with the force-clear
	// booking the terminal outcome on the dispatch's behalf: the queue mark and
	// the scheduler seat are released, and the run's per-issue worktree is
	// deliberately left on disk because a killed process may still be writing
	// in it.
	AbandonedSlotWorktreePreserved AbandonedDispatchSituation = "slot-worktree-preserved"

	// AbandonedClaimTakenThenWedged is either arm when the dispatch had already
	// CLAIMED its terminal outcome and then wedged before its callback fired.
	// The force-clear stands down on the claim (booking twice double-charges
	// the cascade breaker and the per-issue lifetime cap), so nobody books it:
	// the queue mark is released but the Go scheduler's running-slot seat is
	// still held. This is the one situation where something IS held and an
	// action IS required, which is exactly what the single fixed body used to
	// deny.
	AbandonedClaimTakenThenWedged AbandonedDispatchSituation = "claim-taken-then-wedged"
)

// AbandonedDispatchSituations returns the closed set, sorted, for validation,
// error text and tests. Derived from one list so a situation added to the
// builder cannot be missing from what the IPC boundary accepts.
func AbandonedDispatchSituations() []string {
	return []string{
		string(AbandonedClaimTakenThenWedged),
		string(AbandonedReservationNeverStarted),
		string(AbandonedSlotWorktreePreserved),
	}
}

// IsAbandonedDispatchSituation reports whether s is one of the three declared
// situations. The IPC verb rejects anything else rather than defaulting: a
// default would silently print the wrong body for an unrecognised arm, which is
// the defect this parameter exists to fix.
func IsAbandonedDispatchSituation(s string) bool {
	for _, v := range AbandonedDispatchSituations() {
		if v == s {
			return true
		}
	}
	return false
}

// BuildAbandonedDispatch constructs the card for a dispatch the extension's
// abort deadline gave up on (ConcurrentPipelineManager.forceClearStuckSlots).
//
// Extension-only BY DESIGN, and the one producer here with no Go counterpart:
// the Go scheduler's terminal defer runs in the same goroutine as its stage
// loop, so nothing else can declare a run abandoned while that defer is still
// owed. There is no Go force-clear funnel to keep in parity — see the
// force-clear-terminal-bookkeeping row in terminal_behaviors.json.
//
// #307 booked the terminal state of a force-cleared dispatch but had no way to
// TELL anyone: its only surfacing was a transient Stop toast and a warn log,
// and its own ledger named this the gap. The card is what survives the toast.
//
// Keyed per (repo, issue), NOT per generation: a wedged slot that force-clears,
// gets re-queued, and wedges again is one condition an operator has to deal
// with once, not a new card per attempt. Store.Raise's open-record dedup is
// what collapses them — an open card for the key is updated in place.
//
// EVENT-SHAPED, NOT STANDING, and the distinction is load-bearing rather than
// cosmetic (fixed in review; the first cut shipped Standing + a constant
// fingerprint "abandoned:force-clear"). Two independent reasons:
//
//  1. The trigger site observes a TRANSITION once. forceClearStuckSlots fires
//     from the abort deadline for one wedged slot; it does not re-answer "is
//     this issue's dispatch abandoned?" on a loop. That is exactly the test
//     docs/ATTENTION_PRODUCERS.md states for event vs standing.
//  2. Standing carries a suppression rule this producer cannot satisfy.
//     ADR-015 §M: a standing raise whose fingerprint equals the latest
//     HUMAN-RESOLVED record for its key returns `suppressed` and writes
//     nothing. A CONSTANT fingerprint can never move, resolved records are
//     never pruned, and no sweep calls AutoResolveUnobserved/AutoResolveKey for
//     this producer — so the first resolution silenced the (repo, issue) key
//     forever. The failure loop was the card's own happy path: the operator
//     clicks Retry → Store.Resolve marks it resolved and re-dispatches → the
//     retried dispatch wedges again (the common case for a wedged worktree) →
//     `suppressed`, and the operator is never told their retry died.
//     TestAbandonedDispatchReRaisesAfterAHumanResolution pins the fix.
//
// Event shape gives the behaviour that was actually wanted at every step:
// repeat force-clears while the card is OPEN update it in place (one card), a
// resolved card's successor is a genuinely new fact and gets a new card, and an
// EXPIRED predecessor is revived under its own id by findExpiredByKey.
//
// INFORMATIONAL / CLEANUP-SAFETY, NOT AN UNBLOCK — re-shaped in review after
// the population was traced. `forceClearStuckSlots` has exactly ONE call site:
// the ABORT_ALL_TIMEOUT_MS branch of `abortAll`, which is reached only from
// `nightgauge.stopPipeline`, `nightgauge.abortPipeline`, and `deactivate()`.
// Before that deadline can fire, `abortAll` has already taken the queue step
// (Stop clears the queue; a reload drops only the dispatched items, #2396) and
// set `userCancelled` on every slot, and the terminal error booked is literally
// "Cancelled by user". So one hundred percent of this producer's population is
// "the operator pressed Stop and a slot took longer than the deadline to
// settle" — a fact about the operator's own action, not a blocked run.
//
// The first cut shipped Kind=unblock, Severity=blocking_run, and a StylePrimary
// "Retry" that cleared the issue's failure cooldown and re-dispatched. Stopping
// three wedged pipelines therefore produced three blocking_run cards each
// recommending you undo your own Stop — the inbox-destroying pattern ADR-015
// §D/§L exist to prevent, at a severity §I routes to alerting while nothing is
// blocked. The Retry was also close to inert: its verb pair is
// clearIssueFailures + `autonomous.rescan`, and `TriggerRescan` is a
// non-blocking channel poke, so with the autonomous loop stopped (the ordinary
// state after a manual Stop) it cleared a cooldown, poked a channel nobody
// reads, and resolved the card while nothing happened.
//
// What survives is the part that is true and useful for the situation the call
// site observed: which of the three the card describes is the `situation`
// argument, and each body states only what holds for that arm (fixed in
// review — one fixed body was false for two of the three). Both options are
// noops in every situation — this card asks a human to look, and does not
// pretend the pipeline can fix it.
func BuildAbandonedDispatch(repo string, issue int, runID, stage string, situation AbandonedDispatchSituation) attention.DecisionRequest {
	title, body, blocker := abandonedDispatchProse(issue, stage, situation)
	if situation == AbandonedReservationNeverStarted {
		// No stage ever began, so the card must not name one. Context.Stage is
		// the field the surfaces render as "last seen in"; a value here would be
		// an invented waypoint.
		stage = ""
	} else if stage == "" {
		stage = "unknown"
	}

	return attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("%s:%s#%d", ProducerAbandonedDispatch, repo, issue),
		// approve + fyi in all three situations, INCLUDING claim-taken-then-
		// wedged. Every card this producer raises follows the operator's own
		// Stop, and ADR-015 §I routes blocking_run to alerting — paging someone
		// about the consequence of the button they just pressed is the pattern
		// §D/§L exist to prevent. The held seat is real, so the BODY names it and
		// names what clears it; the severity stays where the population puts it.
		Kind:     attention.KindApprove,
		Severity: attention.SeverityFYI,
		Title:    title,
		Body:     body,
		Producer: ProducerAbandonedDispatch,
		Context: attention.Context{
			Repo: repo, Issue: issue, RunID: runID, Stage: stage,
			Blocker:  blocker,
			TraceRef: runTraceRef(runID),
		},
		// NO RETRY. Re-dispatching work the operator deliberately cancelled is
		// not a remedy, and offering it as the PRIMARY action told them the
		// opposite of what they had just decided.
		Options: []attention.Option{
			noopOption("acknowledged", "Acknowledged"),
			noopOption("will-inspect", "Will inspect the worktree"),
		},
		DefaultAction: attention.ExpireNoop,
		// The same window branch-protection declares: neither has an
		// auto-retraction path, so expiry is the only thing that clears them.
		ExpiresAt: expiryFromNow(48 * time.Hour),
		Steer:     &attention.Steer{Enabled: true, Hint: "Note what the stopped run left behind, or what to check first"},
	}
}

// abandonedDispatchProse returns the title, body and blocker for one force-clear
// situation. Split out so the three bodies sit side by side and a claim made in
// one is visibly absent from the others.
//
// The shared prologue is deliberately short. Everything after it is
// situation-specific, because the three differ in every fact an operator acts
// on: whether a stage ran, whether there is a worktree to inspect, whether
// anything the daemon recorded can be stale, and whether the dispatch's terminal
// bookkeeping was booked at all.
func abandonedDispatchProse(issue int, stage string, situation AbandonedDispatchSituation) (title, body, blocker string) {
	const prologue = "You stopped the pipeline, and issue #%d's dispatch did not settle before the abort deadline expired. "

	switch situation {
	case AbandonedReservationNeverStarted:
		return fmt.Sprintf("Stop force-cleared #%d before any stage started", issue),
			fmt.Sprintf(prologue+
				"It never became a running slot — it was still inside worktree setup — so NO STAGE RAN, no agent "+
				"wrote anything, and the daemon was never told about the run at all. The extension booked its "+
				"terminal bookkeeping on its behalf: the queue mark and the scheduler seat are released.\n\n"+
				"NOTHING IS BLOCKED and no action is required. One thing is worth knowing: worktree creation may "+
				"have been interrupted part-way. The wedged process removes its own partial tree when it unwinds; "+
				"if it never does, `nightgauge worktree sweep` reclaims it. There is no uncommitted agent work to "+
				"rescue here and no recorded run state to be stale — neither was ever produced.",
				issue),
			"operator Stop: dispatch wedged during worktree setup, before any stage ran (#307 force-clear)"

	case AbandonedClaimTakenThenWedged:
		return fmt.Sprintf("Stop force-cleared #%d%s — its terminal bookkeeping is still owed", issue, atStageClause(stage)),
			fmt.Sprintf(prologue+
				"It had ALREADY CLAIMED its own terminal bookkeeping, so the force-clear stood down rather than "+
				"booking a second one — and then it wedged before its callback fired, so nobody booked it.%s\n\n"+
				"SOMETHING IS STILL HELD, and this is the one case where an action is worth taking:\n\n"+
				"1. The Go scheduler's running-slot seat for #%d was NOT released. Nothing called "+
				"`autonomous.complete` for this dispatch, so `isRunning()` keeps the issue ineligible for "+
				"re-dispatch. It clears if the wedged process finally settles and fires its own callback; "+
				"otherwise it is held until the autonomous scheduler restarts. Restart it if you need #%d "+
				"dispatchable sooner. (The queue mark itself WAS released — that step does not wait on the "+
				"claim.)\n\n"+
				"2. The worktree is PRESERVED on purpose — the stopped process may still have been writing in it, "+
				"so nothing was stashed, committed, or deleted. It may hold uncommitted work. Inspect it before "+
				"re-dispatching: a re-dispatch reuses the same per-issue worktree path.\n\n"+
				"3. The Go-side state for this issue may be stale — the wedged process was killed mid-flight, so "+
				"what the daemon recorded for the run stops wherever it stopped rather than at a real terminal.",
				issue, lastSeenClause(stage), issue, issue),
			"operator Stop: dispatch claimed its terminal outcome then wedged — outcome unbooked (#307 force-clear)"

	default: // AbandonedSlotWorktreePreserved
		return fmt.Sprintf("Stop force-cleared #%d%s — worktree preserved", issue, atStageClause(stage)),
			fmt.Sprintf(prologue+
				"The extension force-cleared it and booked its terminal bookkeeping on its behalf: the queue mark "+
				"and the scheduler seat are released.%s\n\n"+
				"NOTHING IS BLOCKED and no action is required. This card exists because two things are worth "+
				"knowing before you touch that issue again:\n\n"+
				"1. The worktree is PRESERVED on purpose — the stopped process may still have been writing in it, "+
				"so nothing was stashed, committed, or deleted. It may hold uncommitted work. A re-dispatch reuses "+
				"the same per-issue worktree path and re-derives the work from scratch, so inspect it first if the "+
				"run had got anywhere.\n\n"+
				"2. The Go-side state for this issue may be stale — the wedged process was killed mid-flight, so "+
				"what the daemon recorded for the run stops wherever it stopped rather than at a real terminal.",
				issue, lastSeenClause(stage)),
			"operator Stop: dispatch wedged past the abort deadline (#307 force-clear)"
	}
}

// atStageClause renders the title's stage fragment, or nothing when the caller
// could not name a stage. "at unknown" in a title is noise the operator has to
// decode; absence says the same thing without pretending to a waypoint.
func atStageClause(stage string) string {
	if stage == "" {
		return ""
	}
	return " at " + stage
}

// lastSeenClause renders the body's stage sentence, or nothing.
func lastSeenClause(stage string) string {
	if stage == "" {
		return ""
	}
	return " The last stage it was seen in is " + stage + "."
}

// --- Producer 11: unexercised deliverable (run-scoped, Scheduler) ------------

// raiseUnverifiedDeliverable surfaces a run that built a test suite it never
// executed (#152).
//
// FYI severity, deliberately: nothing is blocked and the PR is still created.
// The failure this closes was never "the pipeline let work through" — it was
// that a run could merge with its own deliverable unexercised and produce no
// signal anywhere an operator looks. The stage said so honestly, in prose,
// inside a JSON artifact nobody reads unless already suspicious.
//
// The card carries the idle tier's own stated reason rather than a synthesised
// remediation command. The pipeline does not know how to run a suite it could
// not wire up, and inventing a command it never verified would be a second
// confident-sounding claim about something that did not happen.
func (s *Scheduler) raiseUnverifiedDeliverable(repo string, issue int, runID string, f deliverable.Finding) {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("Issue #%d validated green and its PR was created, but %s\n\n",
		issue, strings.ToLower(f.Summary())))
	b.WriteString("Never executed:\n")
	for _, p := range f.Paths() {
		b.WriteString(fmt.Sprintf("- %s\n", p))
	}
	for _, t := range f.Tiers {
		if reason := f.TierReasons[t]; reason != "" {
			b.WriteString(fmt.Sprintf("\n%s tier: %s\n", t, attention.EscapeMarkdown(reason)))
		}
	}
	b.WriteString("\nVerify the suite manually before relying on it. Each run that ships this way makes the next skip easier to justify and the eventual first execution larger.")

	s.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("unverified-deliverable:%s#%d", repo, issue),
		Kind:           attention.KindApprove,
		Severity:       attention.SeverityFYI,
		Title:          fmt.Sprintf("#%d shipped a test suite that never ran", issue),
		Body:           b.String(),
		Producer:       "unverified-deliverable",
		Context: attention.Context{
			Repo: repo, Issue: issue, RunID: runID, Stage: "feature-validate",
			Blocker: f.Summary(), TraceRef: runTraceRef(runID),
		},
		Options: []attention.Option{
			noopOption("acknowledged", "Acknowledged"),
			noopOption("will-verify", "Will verify manually"),
		},
		DefaultAction: attention.ExpireNoop,
		ExpiresAt:     expiryFromNow(72 * time.Hour),
		Steer:         &attention.Steer{Enabled: true, Hint: "Note how this suite should be wired up"},
	})
}

// --- Producer (unnumbered): unverified-deliverable streak (standing) ---------

// raiseUnverifiedDeliverableStreak surfaces consecutive occurrences of the
// same idle tier for the same repo (#177). raiseUnverifiedDeliverable already
// cards each occurrence individually; this producer is what makes the
// PATTERN visible — three consecutive skips of the same tier read as three
// unrelated one-off FYI cards today, and the precedent argument ("the
// identical gap shipped last time too") gets stronger every occurrence while
// the signal an operator sees stays flat.
//
// Standing, keyed per (repo, tier): the streak count is held in the store's
// durable counter, incremented here, and rendered onto the card — Store.Raise's
// dedup-by-key folds this into the existing card rather than creating a new
// one, escalating Severity as the count climbs. Escalation is severity-only
// and caps at blocking_run: nothing in a growing streak justifies blocking
// the fleet (#152 deliberately chose not to block; a gate that blocks
// legitimate work gets routed around).
//
// The count deliberately does not live on the card (#243). Reading it back out
// of the prior card's Fingerprint made every path that ends a card's life a
// silent reset — an operator acknowledging it, or ExpiresAt elapsing — so the
// streak could never exceed the blocking_run threshold that prompted the
// acknowledgement. A card may be dismissed; the fact it reports may not.
func (s *Scheduler) raiseUnverifiedDeliverableStreak(repo string, tier deliverable.Tier, issue int, runID, reason string) {
	key := keyUnverifiedDeliverableStreak(repo, tier)
	next := 1
	if s.attention != nil {
		n, err := s.attention.IncrementStreak(key)
		if err != nil {
			log.Printf("attention: increment streak %q failed (fail-open): %v", key, err)
		}
		if n > 0 {
			next = n
		}
	}

	severity := attention.SeverityFYI
	if next >= 3 {
		severity = attention.SeverityBlockingRun
	}

	body := fmt.Sprintf("The %s tier has now shipped unexecuted %d consecutive time(s) for %s — most recently on #%d.\n\n",
		tier, next, repo, issue)
	if reason != "" {
		body += fmt.Sprintf("Latest reason: %s\n\n", attention.EscapeMarkdown(reason))
	}
	body += "Each consecutive skip makes the precedent argument for the next one stronger while this card's severity is the only thing tracking that. It clears the moment this tier actually executes for any issue in this repo."

	s.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: key,
		Kind:           attention.KindApprove,
		Severity:       severity,
		Title:          fmt.Sprintf("%s tier unexecuted %d consecutive time(s) — %s", tier, next, repo),
		Body:           body,
		Producer:       producerUnverifiedDeliverableStreak,
		Context: attention.Context{
			Repo: repo, Issue: issue, RunID: runID, Stage: "feature-validate",
			Blocker: reason, TraceRef: runTraceRef(runID),
		},
		Standing: true,
		// The streak count is the material state (docs/ATTENTION_PRODUCERS.md
		// invariant 2): it only advances on a genuinely new occurrence, never
		// on its own with elapsed time. A changed fingerprint re-alerts; an
		// unchanged one (the same run re-processed, which should not happen)
		// refreshes silently.
		Fingerprint: fmt.Sprintf("streak:%d", next),
		Options: []attention.Option{
			noopOption("acknowledged", "Acknowledged"),
			noopOption("will-verify", "Will verify manually"),
		},
		DefaultAction: attention.ExpireNoop,
		ExpiresAt:     standingExpiry(),
		Steer:         &attention.Steer{Enabled: true, Hint: "Note how this tier should be wired up"},
	})
}

// resolveUnverifiedDeliverableStreak resets one (repo, tier) streak the
// moment that tier actually executes for an issue in the repo.
//
// A targeted single-key retract, not autoResolveAttention /
// AutoResolveUnobserved: those assume the caller just observed the
// producer's ENTIRE condition set, which holds for a fleet-wide producer like
// work-exhaustion but not here — one issue's validate run only ever observes
// one repo's tiers, never every repo the producer has open cards for.
func (s *Scheduler) resolveUnverifiedDeliverableStreak(repo string, tier deliverable.Tier) {
	if s == nil || s.attention == nil {
		return
	}
	key := keyUnverifiedDeliverableStreak(repo, tier)

	// Clear the durable count first, and unconditionally. An execution of the
	// tier is the only thing that makes the streak untrue, and it does so
	// whether or not a card is currently open — the operator may have already
	// acknowledged it, or it may have expired. Gating the reset on a
	// successful retract would leave the count standing in exactly those
	// cases (#243).
	if err := s.attention.ResetStreak(key); err != nil {
		log.Printf("attention: reset streak %q failed (fail-open): %v", key, err)
	}

	resolved, err := s.attention.AutoResolveKey(producerUnverifiedDeliverableStreak, key)
	if err != nil {
		log.Printf("attention: auto-resolve %q failed (fail-open): %v", producerUnverifiedDeliverableStreak, err)
		return
	}
	if resolved {
		log.Printf("attention: retracted %q streak card for %s (%s tier executed)", producerUnverifiedDeliverableStreak, repo, tier)
	}
}

// --- Producer 7: definitive auth failure (run-scoped, Scheduler) -------------

// raiseAuthFailure surfaces a fail-closed identity/permission block. Needs the
// operator to re-authenticate. provide_input kind. Two triggers share the
// idempotency key, so they coalesce into one open card: the identity preflight
// (when an identityChecker is wired) and the CatPermission escalation gate in
// the stage loop, which covers the default single-identity path (#4). The
// adapter CLI login condition is not this card; see adapterAuthNotice.ts.
func (s *Scheduler) raiseAuthFailure(repo string, issue int, runID, reason string) {
	s.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("auth-failure:%s#%d", repo, issue),
		Kind:           attention.KindProvideInput,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("Authentication failed for %s", repo),
		Body:           fmt.Sprintf("A definitive auth/permission failure blocked #%d: %s. Re-authenticate the configured identity, then retry.", issue, attention.EscapeMarkdown(reason)),
		Producer:       "auth-preflight",
		Context:        attention.Context{Repo: repo, Issue: issue, RunID: runID, Blocker: reason, TraceRef: runTraceRef(runID)},
		Options: []attention.Option{
			{ID: "login-and-retry", Label: "Re-authenticated — retry", Verb: attention.VerbAutonomousClearIssueFailures,
				Args: map[string]any{"key": fmt.Sprintf("%s#%d", repo, issue), "then": "autonomous.rescan"}, Style: attention.StylePrimary},
			noopOption("halt", "Halt"),
		},
		DefaultAction: "halt",
		ExpiresAt:     expiryFromNow(12 * time.Hour),
		Steer:         &attention.Steer{Enabled: true, Hint: "Add detail on the auth fix before the retry"},
	})
}

// --- Producer (unnumbered): gate plugin missing (per-issue) -----------------

// gatePluginMissingRequest is the card for a stage stopped because its Claude
// plugin did not load (#2723). Parking holds the issue and raises nothing, and a
// card is the only way an operator hears about a stage that never started. Both
// terminal funnels build it here, and the shared key coalesces them.
func gatePluginMissingRequest(repo string, issue int, runID, stage, detail string) attention.DecisionRequest {
	key := fmt.Sprintf("%s#%d", repo, issue)
	// The failure text carries the stage's whole stderr tail; the card needs the
	// reading.
	for _, line := range strings.Split(detail, "\n") {
		if i := strings.Index(line, "[gate-plugin-missing]"); i >= 0 {
			detail = line[i:]
			break
		}
	}
	return attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("%s:%s", producerGatePluginMissing, key),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("#%d stopped: safety gates did not load", issue),
		Body: fmt.Sprintf("%s#%d stopped at %s before doing any work: %s\n\nNext: %s.",
			repo, issue, stage, attention.EscapeMarkdown(detail), ParkedRemediation(TerminalKindGatePluginMissing, detail)),
		Producer: producerGatePluginMissing,
		Context: attention.Context{Repo: repo, Issue: issue, RunID: runID, Stage: stage,
			Blocker: TerminalKindGatePluginMissing, TraceRef: runTraceRef(runID)},
		Options: []attention.Option{
			{ID: "fixed-and-retry", Label: "Fixed — release the issue", Verb: attention.VerbAutonomousClearIssueFailures,
				Args: map[string]any{"key": key, "then": "autonomous.rescan"}, Style: attention.StylePrimary},
			noopOption("park", "Keep it parked"),
		},
		DefaultAction: "park",
		ExpiresAt:     expiryFromNow(24 * time.Hour),
		Steer:         &attention.Steer{Enabled: true, Hint: "Note what you changed before releasing the issue"},
	}
}

// RaiseGatePluginMissing raises the card on the extension's terminal funnel,
// which holds the store and no Scheduler. Fail-open like every raise path.
func RaiseGatePluginMissing(store *attention.Store, repo string, issue int, runID, stage, detail string) {
	raiseThrough(store, gatePluginMissingRequest(repo, issue, runID, stage, detail))
}

// raiseGatePluginMissing raises the card on the Go scheduler's path.
func (s *Scheduler) raiseGatePluginMissing(repo string, issue int, runID, stage, detail string) {
	s.raiseAttention(gatePluginMissingRequest(repo, issue, runID, stage, detail))
}

// --- Producer (unnumbered): provider billing rejection (per-issue) --------

// providerBillingMarkers locate the provider's own message in a failure text
// whose head is the stage's stderr tail.
// providerBillingMessageMaxBytes caps the provider's message on the card.
const providerBillingMessageMaxBytes = 1000

// anthropicBillingMarkers are the markers that name Anthropic as the provider.
var anthropicBillingMarkers = []string{"billing_error", "credit balance is too low"}

var providerBillingMarkers = append([]string{"[provider-billing]", "provider_billing"}, anthropicBillingMarkers...)

// providerBillingMessage returns the failure text's line that carries the
// provider's billing rejection. With none it returns a fixed sentence: the raw
// stderr tail can carry worktree paths that name the OS account.
func providerBillingMessage(detail string) string {
	for _, line := range strings.Split(detail, "\n") {
		lower := strings.ToLower(line)
		for _, m := range providerBillingMarkers {
			if strings.Contains(lower, m) {
				return clipBytes(strings.TrimSpace(line), providerBillingMessageMaxBytes)
			}
		}
	}
	return "the failure text carries no provider message; see the run's stderr"
}

// providerBillingRequest is the card for a stage the provider rejected for
// billing (#3761). Parking holds the issue and raises nothing; the card is how
// the operator learns the fix is credit or authentication, with the provider's
// message. Both terminal funnels build it here, and the shared key coalesces them.
func providerBillingRequest(repo string, issue int, runID, stage, detail string) attention.DecisionRequest {
	key := fmt.Sprintf("%s#%d", repo, issue)
	return attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("%s:%s", producerProviderBilling, key),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("#%d stopped: the model provider rejected it for billing", issue),
		Body: fmt.Sprintf("%s#%d stopped at %s. The provider said: %s\n\nNext: %s.",
			repo, issue, stage, attention.EscapeMarkdown(providerBillingMessage(detail)), ParkedRemediation(TerminalKindProviderBilling, detail)),
		Producer: producerProviderBilling,
		Context: attention.Context{Repo: repo, Issue: issue, RunID: runID, Stage: stage,
			Blocker: TerminalKindProviderBilling, TraceRef: runTraceRef(runID)},
		Options: []attention.Option{
			{ID: "fixed-and-retry", Label: "Fixed — release the issue", Verb: attention.VerbAutonomousClearIssueFailures,
				Args: map[string]any{"key": key, "then": "autonomous.rescan"}, Style: attention.StylePrimary},
			noopOption("park", "Keep it parked"),
		},
		DefaultAction: "park",
		ExpiresAt:     expiryFromNow(24 * time.Hour),
		Steer:         &attention.Steer{Enabled: true, Hint: "Note what you changed before releasing the issue"},
	}
}

// keyProviderBillingHalt is the fleet card's key: one pause, one card.
const keyProviderBillingHalt = producerProviderBillingHalt + ":fleet"

// billingProvider names the provider behind a billing rejection. Anthropic's
// markers are the only ones the classifier recognises (#3761); anything else
// is named generically rather than guessed.
func billingProvider(detail string) string {
	lower := strings.ToLower(detail)
	for _, m := range anthropicBillingMarkers {
		if strings.Contains(lower, m) {
			return "Anthropic"
		}
	}
	return "the model provider"
}

// providerBillingHaltRequest is the fleet card for the dispatch pause a
// billing rejection raises (#3769). The per-issue card releases one issue;
// this one resumes dispatch.
func providerBillingHaltRequest(provider, repo string, issue int, detail, pausedAt string) attention.DecisionRequest {
	return attention.DecisionRequest{
		IdempotencyKey: keyProviderBillingHalt,
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("Dispatch paused: %s rejected #%d for billing", provider, issue),
		Body: fmt.Sprintf("%s rejected %s#%d for billing, so no new stage starts on any repository: "+
			"every other issue would meet the same rejection. Runs already in flight continue. The provider said: %s\n\n"+
			"Next: add credit or fix the account, then resume dispatch.",
			attention.EscapeMarkdown(provider), repo, issue, attention.EscapeMarkdown(providerBillingMessage(detail))),
		Producer: producerProviderBillingHalt,
		Standing: true,
		// One card per pause: a later pause on the same issue, after the
		// operator resolved this one, must alert again rather than be
		// suppressed as an already-answered standing card.
		Fingerprint: fmt.Sprintf("%s#%d@%s", repo, issue, pausedAt),
		Context:     attention.Context{Repo: repo, Issue: issue, Blocker: TerminalKindProviderBilling},
		Options: []attention.Option{
			{ID: "resume", Label: "Resume dispatch", Verb: attention.VerbAutonomousResume, Style: attention.StylePrimary},
			noopOption("keep-paused", "Keep paused"),
		},
		DefaultAction: "keep-paused",
		ExpiresAt:     standingExpiry(),
		Steer:         &attention.Steer{Enabled: true, Hint: "Note what you changed on the account"},
	}
}

// raiseProviderBillingHalt raises the fleet card. Dispatched, never inline.
func (as *AutonomousScheduler) raiseProviderBillingHalt(provider, repo string, issue int, detail, pausedAt string) {
	as.raiseAttention(providerBillingHaltRequest(provider, repo, issue, detail, pausedAt))
}

// resolveProviderBillingHalt retracts the fleet card once dispatch resumes.
func (as *AutonomousScheduler) resolveProviderBillingHalt() {
	if as == nil || as.attention == nil {
		return
	}
	if _, err := as.attention.AutoResolveKey(producerProviderBillingHalt, keyProviderBillingHalt); err != nil {
		log.Printf("attention: auto-resolve %q failed (fail-open): %v", producerProviderBillingHalt, err)
	}
}

// RaiseProviderBilling raises the card on the extension's terminal funnel.
// Fail-open like every raise path.
func RaiseProviderBilling(store *attention.Store, repo string, issue int, runID, stage, detail string) {
	raiseThrough(store, providerBillingRequest(repo, issue, runID, stage, detail))
}

// raiseProviderBilling raises the card on the Go scheduler's path.
func (s *Scheduler) raiseProviderBilling(repo string, issue int, runID, stage, detail string) {
	s.raiseAttention(providerBillingRequest(repo, issue, runID, stage, detail))
}

// --- Producer (unnumbered): branch forked from its remote (run-scoped) -------

// raiseBranchForked surfaces a branch whose remote head is not reachable from
// the local tip (#163). unblock kind: no pipeline retry can clear it — the
// remote carries a commit this worktree never saw, so every push is rejected
// as non-fast-forward until a human decides which side survives.
//
// The card names both SHAs. A fork is only actionable if the operator can see
// what diverged; "your branch has forked" without the two commits sends them
// back to the terminal to re-derive the evidence the pipeline already had.
func (s *Scheduler) raiseBranchForked(repo string, issue int, runID, branch string, fork BranchFork, strandedRef, strandedSHA string) {
	remoteBranch := attention.CodeSpan("origin/" + branch)
	preserved, blocker := "", fmt.Sprintf("origin/%s=%s local=%s", branch, shortSHA(fork.RemoteSHA), shortSHA(fork.LocalSHA))
	if strandedRef != "" {
		preserved = fmt.Sprintf("Local work is preserved at %s = %s.\n\n", attention.CodeSpan(strandedRef), attention.CodeSpan(strandedSHA))
		blocker += fmt.Sprintf(" stranded=%s@%s", strandedRef, shortSHA(strandedSHA))
	}
	s.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("branch-forked:%s#%d", repo, issue),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("Branch %s has forked from origin", branch),
		Body: fmt.Sprintf(
			"#%d cannot push: %s\n\n%s"+
				"No retry clears this. Decide which side survives — reset the local branch onto %s, "+
				"or delete %s if the remote commit is an orphan from a killed run — then retry.",
			issue, attention.EscapeMarkdown(fork.Detail), preserved, remoteBranch, remoteBranch),
		Producer: "branch-fork",
		Context: attention.Context{
			Repo: repo, Issue: issue, RunID: runID,
			Blocker:  blocker,
			TraceRef: runTraceRef(runID),
		},
		Options: []attention.Option{
			{ID: "resolved-retry", Label: "Fork resolved — retry", Verb: attention.VerbAutonomousClearIssueFailures,
				Args: map[string]any{"key": fmt.Sprintf("%s#%d", repo, issue), "then": "autonomous.rescan"}, Style: attention.StylePrimary},
			noopOption("wait", "Leave for manual triage"),
		},
		DefaultAction: attention.ExpireNoop,
		ExpiresAt:     expiryFromNow(48 * time.Hour),
		Steer:         &attention.Steer{Enabled: true, Hint: "Say how the fork was resolved before the retry"},
	})
}

// runTraceRef builds a best-effort ADR-013 trace back-reference for a run-scoped
// request. Producer is the Go binary; seq is unknown at raise time (0) — the
// resolution audit leg re-emits into the same run trace, joined by run_id.
func runTraceRef(runID string) *attention.TraceRef {
	if runID == "" {
		return nil
	}
	return &attention.TraceRef{RunID: runID, Producer: trace.ProducerGo}
}

// splitRepo splits "owner/name" into its parts; returns ("", repo) when there
// is no slash.
func splitRepo(repo string) (owner, name string) {
	for i := 0; i < len(repo); i++ {
		if repo[i] == '/' {
			return repo[:i], repo[i+1:]
		}
	}
	return "", repo
}

// --- Producer (unnumbered): out-of-scope blocker (per-issue, extension-only) ---

// ProducerOutOfScopeBlocker names the durable out-of-scope-blocked producer
// (#1147).
const ProducerOutOfScopeBlocker = "out-of-scope-blocker"

// BlockedFindingsDirName is the directory, under `.git/nightgauge/pipeline/`,
// holding one recorded out-of-scope finding per issue (#1147).
//
// A DIRECTORY rather than a flat `blocked-<issue>.json`, and that is
// load-bearing: runstate.ArchiveRun moves EVERY `*-<issue>.json` sitting
// directly under `.git/nightgauge/pipeline/` into `pipeline/history/<runID>/` when
// a run ends, and skips directories. A finding written flat would be archived
// out of the way by the very run that produced it — which is exactly the
// "discarded context file" #1147 exists to stop.
const BlockedFindingsDirName = "blocked-findings"

// BlockedFindingPath is the one place the finding's location is spelled out on
// the Go side. The extension writes it (utils/blockedFinding.ts) and reads it
// at issue-pickup to defer for zero tokens; the daemon only ever DELETES it,
// when an operator resolves the card below.
//
// For an empty or relative repoRoot, or one outside a git repository, it
// returns "" (layout.PipelineStateDir refuses to resolve one), so a remove or
// stat of the result fails as not-exist instead of touching a path under the
// process's working directory.
func BlockedFindingPath(repoRoot string, issue int) string {
	return pipelineStatePath(repoRoot, filepath.Join(BlockedFindingsDirName,
		fmt.Sprintf("%d.json", issue)))
}

// BuildOutOfScopeBlocker constructs the card for a run that terminated `blocked`
// because a stage discovered the work depends on something outside the issue's
// own scope (#1142 classified it; #1147 made it durable).
//
// EXTENSION-ONLY, like BuildAbandonedDispatch and for the same kind of reason:
// the fork that produces this terminal lives in the TypeScript post-validate
// gate (HeadlessOrchestrator.evaluateFailedStageFeedback). There is no Go
// counterpart to keep in parity, so this builder has exactly one call site —
// the `attention.raise` handler.
//
// NO CALLER-SUPPLIED PROSE, and no new wire field to carry any. The signal's
// rationale and its verbatim evidence are already on the GitHub issue (the
// orchestrator comments them at the same moment it raises this) and in the
// recorded finding on disk; putting them on the card too would mean accepting
// operator-facing text over a socket any local process can reach — the boundary
// this file's neighbours state as "the extension reports a CONDITION; the
// daemon decides what the card says".
//
// THE ONE REAL OPTION IS THE CLEAR, and it is a real one rather than a noop.
// While the finding sits on disk, issue-pickup defers this issue at zero cost
// on every dispatch — which is the feature, and would be a silent permanent
// stall if nothing could retract it. `blocked.clearFinding` deletes the
// recorded finding under the card's OWN Context.Repo with an empty arg surface,
// the same bounded shape as dependabot.enableAlerts and workspace.addRepo. The
// daemon then releases the scheduler's operator-resume hold on the issue and
// rescans (#3170): without that, a run whose Failed entry was held for a human
// stayed skipped after the finding was gone. The deliberate omission is a requeue: re-dispatching before a human has dealt
// with the blocker would walk straight back into the same wall, and offering it
// would be the button-that-does-nothing ADR-015 Invariant 3 forbids.
func BuildOutOfScopeBlocker(repo string, issue int, runID, stage string) attention.DecisionRequest {
	if stage == "" {
		stage = "unknown"
	}
	return attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("%s:%s#%d", ProducerOutOfScopeBlocker, repo, issue),
		// unblock + blocking_run: unlike abandoned-dispatch, nobody asked for
		// this stop, the issue cannot progress until a human acts, and the run
		// it describes delivered nothing.
		Kind:     attention.KindUnblock,
		Severity: attention.SeverityBlockingRun,
		Title:    fmt.Sprintf("#%d is blocked on work outside its scope", issue),
		Body: fmt.Sprintf(
			"A stage in the run for #%d found that this issue depends on work that is not in its "+
				"scope, so the pipeline ended as `blocked` instead of re-planning into the same "+
				"wall. The finding — the signal, its rationale and its evidence verbatim — is "+
				"posted as a comment on the issue and recorded at "+
				"`"+layout.PipelineStateDisplay()+"/%s/%d.json` (`nightgauge layout path pipeline`).\n\n"+
				"UNTIL THAT FINDING IS CLEARED, re-dispatching #%d defers at pickup for zero "+
				"tokens rather than re-running three stages. That is deliberate, and it is why "+
				"this card exists: nothing else retracts it.\n\n"+
				"NO `blockedBy` EDGES WERE CREATED. The blocking work is named in free text, and "+
				"guessing issue numbers out of prose to mutate a real dependency graph can defer "+
				"an issue forever behind an edge nobody meant. Read the comment, add the edges by "+
				"hand with `nightgauge issue add-blocked-by %d <blocker>` if they are genuine, "+
				"then clear the finding here.\n\n"+
				"**Blocker resolved** deletes the finding, releases any scheduler hold on #%d "+
				"(the same release as the review-cap card's Release) and triggers an immediate "+
				"rescan, so the next cycle can dispatch it.",
			issue, BlockedFindingsDirName, issue, issue, issue, issue),
		Producer: ProducerOutOfScopeBlocker,
		Context: attention.Context{
			Repo: repo, Issue: issue, RunID: runID, Stage: stage,
			Blocker:  "out-of-scope dependency discovered by a stage",
			TraceRef: runTraceRef(runID),
		},
		Options: []attention.Option{
			{ID: "cleared", Label: "Blocker resolved — unblock this issue",
				Verb: attention.VerbBlockedFindingClear, Style: attention.StylePrimary},
			noopOption("leave", "Leave blocked"),
		},
		DefaultAction: "leave",
		// The finding is durable and the condition does not decay on its own, so
		// a short window would retract the operator's only handle on it while it
		// is still true. The same 72h window the blockedBy deferral uses, for
		// the same reason. Pickup raises it again whenever no card is open while
		// the finding still defers (#3081), so a resolved or expired card comes
		// back instead of the deferral going silent.
		ExpiresAt: expiryFromNow(72 * time.Hour),
		Steer: &attention.Steer{Enabled: true,
			Hint: "Note which work this actually depends on, or why it should stay blocked"},
	}
}

// ProducerPartialDeliveryCloseRefused names the card for a verify-and-close
// early exit that refused to close an issue over a recorded partial-delivery
// remainder (#3089).
const ProducerPartialDeliveryCloseRefused = "partial-delivery-close-refused"

// BuildPartialDeliveryCloseRefused constructs the card for a run whose planning
// stage answered verify-and-close while the issue's newest trusted
// `<!-- nightgauge:partial-delivery pr=N -->` comment still lists unmet
// criteria and no PR that closes the issue merged after it (#3089).
//
// EXTENSION-ONLY: the early exit lives in the TypeScript HeadlessOrchestrator.
// pr, criteria and unlisted come from the DAEMON's own read
// (hooks.PendingPartialDelivery in the attention.raise handler), never from the
// caller. Criteria are Markdown-escaped, so a "<!--" cannot plant a marker
// and a link or heading in one renders as text (#3076).
func BuildPartialDeliveryCloseRefused(repo string, issue int, runID string, pr int, criteria []string, unlisted bool) attention.DecisionRequest {
	owner, name := splitRepo(repo)
	var list strings.Builder
	if unlisted || len(criteria) == 0 {
		list.WriteString("- (unlisted — check the issue body)\n")
	} else {
		for _, c := range criteria {
			list.WriteString("- " + attention.EscapeMarkdown(c) + "\n")
		}
	}
	return attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("%s:%s#%d", ProducerPartialDeliveryCloseRefused, repo, issue),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("#%d not closed: PR #%d left criteria unmet", issue, pr),
		Body: fmt.Sprintf(
			"Planning concluded #%d is already resolved (verify-and-close), but PR #%d recorded a "+
				"partial delivery on it and no PR that closes the issue has merged since. The "+
				"pipeline refused to close the issue and ended the run `blocked`.\n\n"+
				"Remaining acceptance criteria:\n\n%s\n"+
				"Close the issue if planning's evidence really meets them, or re-run it: the "+
				"re-run re-reads the remaining criteria from PR #%d's partial-delivery comment "+
				"when it starts, and plans and implements only those.",
			issue, pr, list.String(), pr),
		Producer: ProducerPartialDeliveryCloseRefused,
		Context: attention.Context{
			Repo: repo, Issue: issue, RunID: runID, Stage: "feature-planning",
			Blocker:  fmt.Sprintf("partial-delivery remainder from PR #%d", pr),
			TraceRef: runTraceRef(runID),
		},
		Options: []attention.Option{
			{ID: "replan", Label: fmt.Sprintf("Re-run: plan only the criteria PR #%d left unmet", pr),
				Verb:  attention.VerbQueueAdd,
				Args:  map[string]any{"owner": owner, "repo": name, "issueNumber": issue},
				Style: attention.StylePrimary},
			{ID: "close", Label: "Close on planning's evidence", Verb: attention.VerbIssueClose,
				Style: attention.StyleDefault},
			noopOption("leave", "Leave open"),
		},
		DefaultAction: "leave",
		ExpiresAt:     expiryFromNow(72 * time.Hour),
	}
}

// ProducerPartialRemainderMet names the card for a re-admitted partial
// delivery whose every remaining criterion now verifies on main (#3160).
const ProducerPartialRemainderMet = "partial-remainder-met"

// BuildPartialRemainderMet constructs the card the autonomous scheduler raises
// instead of re-dispatching an issue whose partial-delivery remainder all
// verifies on main (#3160). The verdicts come from the scheduler's own
// verifier run; criteria and evidence are Markdown-escaped, so a "<!--" cannot
// plant a marker and a link in one renders as text (#3076).
func BuildPartialRemainderMet(repo string, issue, pr int, verdicts []pmstages.ACVerdict) attention.DecisionRequest {
	owner, name := splitRepo(repo)
	var list strings.Builder
	for _, v := range verdicts {
		list.WriteString("- " + attention.EscapeMarkdown(v.Text))
		if v.Evidence != "" {
			list.WriteString(" (" + v.Source + ": " + attention.EscapeMarkdown(v.Evidence) + ")")
		}
		list.WriteString("\n")
	}
	return attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("%s:%s#%d", ProducerPartialRemainderMet, repo, issue),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("#%d: PR #%d's remaining criteria now verify on main", issue, pr),
		Body: fmt.Sprintf(
			"#%d stayed open after PR #%d, a partial delivery. Before re-running it, the scheduler "+
				"re-checked each remaining criterion against `main` with pr-create's verifier, and every "+
				"one is now met. No run was dispatched, and the issue is held.\n\n"+
				"Verdicts:\n\n%s\n"+
				"Close the issue if this evidence holds, or re-plan it anyway.",
			issue, pr, list.String()),
		Producer: ProducerPartialRemainderMet,
		Context: attention.Context{
			Repo: repo, Issue: issue,
			Blocker: fmt.Sprintf("partial-delivery remainder from PR #%d verifies on main", pr),
		},
		Options: []attention.Option{
			{ID: "close", Label: "Close the issue", Verb: attention.VerbIssueClose,
				Style: attention.StylePrimary},
			{ID: "replan", Label: "Re-plan anyway",
				Verb:  attention.VerbQueueAdd,
				Args:  map[string]any{"owner": owner, "repo": name, "issueNumber": issue},
				Style: attention.StyleDefault},
			noopOption("leave", "Leave open"),
		},
		DefaultAction: "leave",
		ExpiresAt:     expiryFromNow(72 * time.Hour),
	}
}

// ProducerBoardStatusWriteFailed names the run-scoped producer for a project
// board status write the extension could not make (#1501).
const ProducerBoardStatusWriteFailed = "board-status-write-failed"

// BuildBoardStatusWriteFailed constructs the card for a stage transition whose
// board Status write failed on the extension path (#1501).
//
// EXTENSION-ONLY: the Go scheduler's board writes resolve the board through
// ProjectService and already fail loudly in its own log; this card exists
// because the extension's failures were a WARN in a session log nobody reads,
// so the board silently drifted from the pipeline. Like the other raiseable
// producers it carries no caller prose — the extension reports the condition
// and the stage, and every word here is the builder's. The card is
// informational: the run itself is unaffected, so there is no remedy verb to
// offer, and `nightgauge doctor` names the persistent cause (`project_fields`).
func BuildBoardStatusWriteFailed(repo string, issue int, runID, stage string) attention.DecisionRequest {
	if stage == "" {
		stage = "unknown"
	}
	return attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("%s:%s#%d", ProducerBoardStatusWriteFailed, repo, issue),
		Kind:           attention.KindApprove,
		Severity:       attention.SeverityFYI,
		Title:          fmt.Sprintf("#%d: board status was not updated", issue),
		Body: fmt.Sprintf(
			"The run for #%d moved to stage `%s`, but its project board Status could not be "+
				"written, so the board no longer shows where this issue is. The pipeline run "+
				"itself is unaffected.\n\n"+
				"Run `nightgauge doctor`: its `project_fields` check reports a board whose "+
				"Status, Priority or Size field cannot be resolved from the repository's "+
				"project, and `nightgauge project resolve --repo %s` shows which board the "+
				"repository maps to. The session log carries the exact write error.",
			issue, stage, repo),
		Producer: ProducerBoardStatusWriteFailed,
		Context: attention.Context{
			Repo: repo, Issue: issue, RunID: runID, Stage: stage,
			TraceRef: runTraceRef(runID),
		},
		Options: []attention.Option{
			noopOption("acknowledged", "Acknowledged"),
		},
		DefaultAction: attention.ExpireNoop,
		ExpiresAt:     expiryFromNow(48 * time.Hour),
	}
}

// steerRootFor resolves the root a run-scoped artifact for `repo` belongs in:
// the per-repo run root when the scheduler can resolve one, else the daemon's
// launch root.
//
// Extracted (#1407) because two callers need it and only one had it. The trace
// listener resolved the per-repo root from the day it was written; the operator
// steer writer, 1,050 lines away in the same subsystem, closed over the launch
// root instead. The reader — runPipeline, via resolveRunRoot(item.Repo) — uses
// the per-repo root, so on a multi-repo workspace the operator's note was
// written to a directory the run never opens and was silently discarded while
// the card resolved successfully.
func (as *AutonomousScheduler) steerRootFor(repo string) string {
	root := as.workspaceRoot
	if as.scheduler != nil {
		if r := as.scheduler.runRoot(repo); r != "" {
			root = r
		}
	}
	return root
}

// --- Producer (unnumbered): missing credentials (repo-scoped, extension-only) ---

// ProducerMissingCredentials names the activation-time missing-credentials
// producer (#2513).
const ProducerMissingCredentials = "missing-credentials"

// missingCredential is the fixed operator-facing text for one credential id.
type missingCredential struct {
	label   string
	command string
}

// missingCredentials is the CLOSED credential enum. A caller sends ids only;
// every word on the card comes from this table. The command titles are the
// palette titles declared in packages/nightgauge/package.json.
var missingCredentials = map[string]missingCredential{
	"slack-bot-token": {
		label:   "Slack bot token (notifications.slack is enabled)",
		command: "Nightgauge: Configure Slack Notifications",
	},
	"discord-webhook": {
		label:   "Discord webhook URL (notifications.discord is enabled)",
		command: "Nightgauge: Configure Discord Notifications",
	},
	"mattermost-webhook": {
		label:   "Mattermost webhook URL (notifications.mattermost is enabled)",
		command: "Nightgauge: Configure Mattermost Notifications",
	},
	"platform-license": {
		label:   "Platform license key or sign-in (platform upload is enabled)",
		command: "Nightgauge: Activate License** or **Nightgauge: Sign In",
	},
}

// MissingCredentialIDs returns the closed credential enum, sorted.
func MissingCredentialIDs() []string {
	out := make([]string, 0, len(missingCredentials))
	for id := range missingCredentials {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// NormalizeMissingCredentials validates ids against the closed enum and returns
// them sorted and deduplicated. An empty list or an unknown id is an error.
func NormalizeMissingCredentials(ids []string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := missingCredentials[id]; !ok {
			return nil, fmt.Errorf("credentials must be drawn from %s",
				strings.Join(MissingCredentialIDs(), ", "))
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("credentials must name at least one of %s",
			strings.Join(MissingCredentialIDs(), ", "))
	}
	sort.Strings(out)
	return out, nil
}

// BuildMissingCredentials constructs the card the extension raises on
// activation when a feature config marks enabled has no readable credential
// (#2513). The extension ID changed from `nightgauge.nightgauge-vscode` to
// `nightgauge.nightgauge`, and VS Code scopes SecretStorage per extension ID,
// so secrets stored by the old build are unreadable and cannot be migrated.
//
// REPO-SCOPED AND ISSUE-LESS: the condition belongs to the workspace, not a
// run. EVENT-SHAPED, not standing: it is raised once per activation, deduped
// on the sorted credential set while open, and a human resolving it is its
// retraction. The daemon cannot read VS Code SecretStorage, so no scan could
// auto-resolve a standing version (see utils/adapterAuthNotice.ts).
//
// creds must already be normalized. legacy selects between two fixed
// wordings and nothing else.
func BuildMissingCredentials(repo string, creds []string, legacy bool) attention.DecisionRequest {
	var lines strings.Builder
	for _, id := range creds {
		c := missingCredentials[id]
		fmt.Fprintf(&lines, "- %s — run **%s**\n", c.label, c.command)
	}
	why := "If you upgraded from the `nightgauge-vscode` extension, re-enter these: VS Code " +
		"stores secrets per extension identifier, and credentials saved by the old " +
		"identifier cannot be read or migrated."
	if legacy {
		why = "The extension identifier changed from `nightgauge.nightgauge-vscode` to " +
			"`nightgauge.nightgauge`, and data from the old identifier is still on this " +
			"machine. VS Code stores secrets per extension identifier, so credentials saved " +
			"by `nightgauge-vscode` are no longer readable and cannot be migrated. Re-enter them."
	}
	return attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("%s:%s#%s", ProducerMissingCredentials, repo, strings.Join(creds, ",")),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("%d enabled feature(s) have no credential", len(creds)),
		Body: "These features are enabled in config, but their credential is missing, so they " +
			"are silently doing nothing:\n\n" + lines.String() + "\n" + why +
			"\n\nResolve this card once you have re-entered them. If a credential is still " +
			"missing on the next activation, the card comes back.",
		Producer: ProducerMissingCredentials,
		Context: attention.Context{
			Repo:    repo,
			Blocker: "enabled features have no stored credential",
		},
		Options: []attention.Option{
			noopOption("reentered", "I re-entered them"),
		},
		DefaultAction: "reentered",
		ExpiresAt:     expiryFromNow(72 * time.Hour),
	}
}

// --- Producer: epic integration blocked (per-epic, Scheduler) ---------------

// raiseEpicIntegration surfaces an epic left open because its branch holds
// commits main lacks and integration could not finish (#2560). Pending
// integrations (a queued PR waiting on CI) raise nothing: the next sweep
// re-checks them. The fingerprint is the outcome plus the conflicting files,
// so a different blocker re-alerts and a repeat sweep does not.
func (s *Scheduler) raiseEpicIntegration(repo string, epic int, in gh.EpicIntegration) {
	if !in.Blocked() || repo == "" || epic <= 0 {
		return
	}
	log.Printf("epic %s#%d: left open, epic branch not integrated (%s): %s", repo, epic, in.Outcome, in.Error)
	owner, name := splitRepo(repo)
	body := fmt.Sprintf("All sub-issues of %s#%d are closed, but its epic branch %s could not be merged into main (%s). The epic stays open until its branch is on main.",
		repo, epic, attention.CodeSpan(in.Branch), in.Outcome)
	if in.PRURL != "" {
		body += "\n\nEpic PR: " + in.PRURL
	}
	if len(in.ConflictFiles) > 0 {
		files := make([]string, len(in.ConflictFiles))
		for i, f := range in.ConflictFiles {
			files[i] = attention.CodeSpan(f)
		}
		body += "\n\nConflicting files: " + strings.Join(files, ", ")
	}
	if in.Error != "" {
		body += "\n\nError: " + attention.EscapeMarkdown(in.Error)
	}
	s.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keyEpicIntegration(repo, epic),
		Kind:           attention.KindChoose,
		Severity:       attention.SeverityFYI,
		Title:          fmt.Sprintf("Epic #%d not integrated: %s", epic, in.Outcome),
		Body:           body,
		Producer:       producerEpicIntegration,
		Context:        attention.Context{Repo: repo, Issue: epic, Blocker: in.Outcome},
		Standing:       true,
		Fingerprint:    in.Outcome + ":" + strings.Join(in.ConflictFiles, ","),
		Options: []attention.Option{
			{ID: "requeue", Label: "Requeue epic", Verb: attention.VerbQueueAdd,
				Args: map[string]any{"owner": owner, "repo": name, "issueNumber": epic}, Style: attention.StylePrimary},
			noopOption("wait", "Wait"),
		},
		DefaultAction: "wait",
		ExpiresAt:     standingExpiry(),
		Steer:         &attention.Steer{Enabled: true, Hint: "Tell the pipeline how to resolve the epic branch"},
	})
}

// resolveEpicIntegration retracts the integration card once the epic closed,
// which happens only after its branch reached main.
func (s *Scheduler) resolveEpicIntegration(repo string, epic int) {
	if s == nil || s.attention == nil || repo == "" || epic <= 0 {
		return
	}
	if _, err := s.attention.AutoResolveKey(producerEpicIntegration, keyEpicIntegration(repo, epic)); err != nil {
		log.Printf("attention: resolve %s failed (fail-open): %v", keyEpicIntegration(repo, epic), err)
	}
}
