package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/nightgauge/nightgauge/internal/trust"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/deliverable"
	"github.com/nightgauge/nightgauge/internal/depgraph"
	stagecontext "github.com/nightgauge/nightgauge/internal/execution/context"
	"github.com/nightgauge/nightgauge/internal/gateledger"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
	"github.com/nightgauge/nightgauge/internal/review"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"
)

// newAttentionProducerScheduler builds a scheduler through the real constructor
// so the attention store is wired exactly as in production (rooted at tmpDir,
// with the steer + trace listeners attached).
func newAttentionProducerScheduler(t *testing.T) *AutonomousScheduler {
	t.Helper()
	as := NewAutonomousScheduler(nil, nil, nil, nil, DefaultAutonomousConfig(), layouttest.Repo(t))
	as.trustGateOverride = allWritersGate()
	if as.Attention() == nil {
		t.Fatal("attention store not wired by NewAutonomousScheduler")
	}
	t.Cleanup(as.drainBackground) // backstop; see newAutonomousForCascadeTest
	return as
}

func openRequests(t *testing.T, as *AutonomousScheduler) []attention.DecisionRequest {
	t.Helper()
	reqs, err := as.Attention().List(attention.ListFilter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	return reqs
}

// newAttentionProducerRunScheduler builds a bare run-scoped Scheduler wired
// with its own attention store — sufficient for the three Scheduler-bound
// producers (raiseBudgetCeilingHit, raiseBranchProtectionBlock,
// raiseAuthFailure), which touch no other Scheduler field.
func newAttentionProducerRunScheduler(t *testing.T) *Scheduler {
	t.Helper()
	s := &Scheduler{}
	s.SetAttention(newAttentionStore(layouttest.Repo(t)))
	if s.attention == nil {
		t.Fatal("attention store not wired")
	}
	return s
}

func openRunRequests(t *testing.T, s *Scheduler) []attention.DecisionRequest {
	t.Helper()
	reqs, err := s.attention.List(attention.ListFilter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	return reqs
}

// assertSteerSet asserts every producer's card enables the steer rail with a
// non-empty, reasonably short hint (#363: no producer set Steer, so no card
// ever rendered the steer box despite the dashboard copy promising one).
func assertSteerSet(t *testing.T, r attention.DecisionRequest) {
	t.Helper()
	if r.Steer == nil || !r.Steer.Enabled {
		t.Fatalf("producer %q: Steer.Enabled = false/nil, want true", r.Producer)
	}
	if r.Steer.Hint == "" {
		t.Errorf("producer %q: Steer.Hint is empty, want a tailored hint", r.Producer)
	}
	if len(r.Steer.Hint) > 80 {
		t.Errorf("producer %q: Steer.Hint too long (%d chars): %q", r.Producer, len(r.Steer.Hint), r.Steer.Hint)
	}
}

func TestProducerWorkExhaustionEmitsFleetCard(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.raiseWorkExhaustion(3)

	reqs := openRequests(t, as)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Kind != attention.KindChoose || r.Severity != attention.SeverityFYI {
		t.Errorf("kind/severity = %q/%q, want choose/fyi", r.Kind, r.Severity)
	}
	if r.Context.Repo != "" || r.Context.RunID != "" {
		t.Error("work-exhaustion must be fleet-scoped (no repo/run)")
	}
	if r.FindOption("rescan") == nil || r.FindOption("leave") == nil {
		t.Error("expected rescan + leave options")
	}
	if r.DefaultAction != "leave" {
		t.Errorf("default_action = %q, want leave", r.DefaultAction)
	}
	// Every option binds a registered verb (the security boundary).
	for _, o := range r.Options {
		if !attention.IsRegisteredVerb(o.Verb) {
			t.Errorf("option %q binds unregistered verb %q", o.ID, o.Verb)
		}
	}
	assertSteerSet(t, r)
}

// TestIdleBranch_WorkExhaustionUsesLastPromotionEligible (#288) asserts the
// idle branch in runCycle feeds raiseWorkExhaustion the corrected
// LastPromotionEligible count rather than the old (semantically wrong)
// sum-of-rejection-reasons value.
func TestIdleBranch_WorkExhaustionUsesLastPromotionEligible(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.state.Status = "running"
	as.state.LastPromotionEligible = 3
	// The old computation summed LastRejectionReasons — populate it with a
	// different total so a regression back to the old value is caught.
	as.state.LastRejectionReasons = map[string]int{"no-priority": 99}
	as.buildGraphFn = func(_ context.Context) (*depgraph.Graph, error) {
		return buildTestGraph(nil, nil), nil
	}

	as.runCycle(context.Background())

	reqs := openRequests(t, as)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1 (fleet-idle card)", len(reqs))
	}
	r := reqs[0]
	if !strings.Contains(r.Title, "3 Backlog item(s) promotable") {
		t.Errorf("Title = %q, want it to reflect LastPromotionEligible=3, not LastRejectionReasons sum=99", r.Title)
	}
}

func TestProducerOwnerActionHandoffEmitsAndDedups(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.raiseOwnerActionHandoff("octocat/acme", 51, "Rotate Cloudflare token", "owner-action")
	// Re-detection on a later cycle must UPDATE in place, not duplicate.
	as.raiseOwnerActionHandoff("octocat/acme", 51, "Rotate Cloudflare token", "owner-action")

	reqs := openRequests(t, as)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1 (dedup)", len(reqs))
	}
	r := reqs[0]
	if r.Kind != attention.KindHandoff {
		t.Errorf("kind = %q, want handoff", r.Kind)
	}
	if r.Context.Issue != 51 || r.Context.Repo != "octocat/acme" {
		t.Errorf("context = %s#%d, want octocat/acme#51", r.Context.Repo, r.Context.Issue)
	}
	md := r.FindOption("mark-done")
	if md == nil || md.Verb != attention.VerbAutonomousComplete {
		t.Error("mark-done option must bind autonomous.complete")
	}
	if r.DefaultAction != attention.ExpireNoop {
		t.Errorf("default_action = %q, want expire_noop (needs a human)", r.DefaultAction)
	}
	assertSteerSet(t, r)
}

func TestProducerCascadePauseEmitsBlockingFleet(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.raiseCascadePause("octocat/acme", 12, "safety:cascading-failures — 3 failures in 10m")

	reqs := openRequests(t, as)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Kind != attention.KindResume || r.Severity != attention.SeverityBlockingFleet {
		t.Errorf("kind/severity = %q/%q, want resume/blocking_fleet", r.Kind, r.Severity)
	}
	resume := r.FindOption("resume")
	if resume == nil || resume.Verb != attention.VerbAutonomousResume {
		t.Error("resume option must bind autonomous.resume")
	}
	assertSteerSet(t, r)
}

func TestProducerBlockedByDeferralEmitsChoose(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.raiseBlockedByDeferral("octocat/acme", 77, "Add login flow", "blocked by open dependency #70")

	reqs := openRequests(t, as)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Kind != attention.KindChoose || r.Severity != attention.SeverityBlockingRun {
		t.Errorf("kind/severity = %q/%q, want choose/blocking_run", r.Kind, r.Severity)
	}
	if r.FindOption("requeue") == nil || r.FindOption("leave") == nil {
		t.Error("expected requeue + leave options")
	}
	assertSteerSet(t, r)
}

// TestProducerBlockedByDeferralNamesBlockerAndLine: the card carries the
// blocker and the body line it was read from (#4525).
func TestProducerBlockedByDeferralNamesBlockerAndLine(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	const detail = `[blocked-dependency] issue #77 deferred — blocked by open dependencies: ` +
		`octocat/acme#70 "Login" — from issue body line "1. Write Blocked by #70"`
	as.raiseBlockedByDeferral("octocat/acme", 77, "Add login flow", detail)

	reqs := openRequests(t, as)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	if got := reqs[0].Context.Blocker; got != detail {
		t.Errorf("blocker = %q, want %q", got, detail)
	}
	if got := reqs[0].Body; !strings.Contains(got, attention.EscapeMarkdown(detail)) {
		t.Errorf("body %q does not carry the blocker and its line", got)
	}

	// The platform mirror drops a card whose blocker is over its limit.
	as.raiseBlockedByDeferral("octocat/acme", 78, "t", strings.Repeat("x", 2*attentionBlockerMaxBytes))
	for _, r := range openRequests(t, as) {
		if len(r.Context.Blocker) > attentionBlockerMaxBytes || len(r.Body) > attentionBodyMaxBytes {
			t.Errorf("#%d: blocker %d bytes, body %d bytes: over the mirror's limits",
				r.Context.Issue, len(r.Context.Blocker), len(r.Body))
		}
	}
}

// TestProducerArchitectureApprovalEmitsApprove covers the card that replaces
// the transient VSCode toast: before this producer, a gate whose entire purpose
// is a human decision left no durable trace, so missing the toast meant the
// issue sat sidelined with no visible way back in.
func TestProducerArchitectureApprovalEmitsApprove(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.raiseArchitectureApproval("octocat/acme", 900, "Voice session gateway",
		"ARCHITECTURE APPROVAL REQUIRED — production-touching change")

	reqs := openRequests(t, as)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Kind != attention.KindApprove || r.Severity != attention.SeverityBlockingRun {
		t.Errorf("kind/severity = %q/%q, want approve/blocking_run", r.Kind, r.Severity)
	}
	approve := r.FindOption("approve")
	if approve == nil || r.FindOption("leave") == nil {
		t.Fatal("expected approve + leave options")
	}
	if approve.Verb != attention.VerbIssueApproveArchitecture {
		t.Errorf("approve verb = %q, want %q", approve.Verb, attention.VerbIssueApproveArchitecture)
	}
	// The label name must NOT ride in on args — the executor resolves it from
	// config so a surface can only ever grant this one gate.
	for _, k := range []string{"label", "labels", "labelName"} {
		if _, ok := approve.Args[k]; ok {
			t.Errorf("approve args carry %q — the label must be resolved daemon-side, not supplied by the surface", k)
		}
	}
	assertSteerSet(t, r)
}

// untrustedDecision is the gate's refusal the card tests raise.
var untrustedDecision = trust.Decision{Author: "stranger", AuthorLevel: trust.LevelRead,
	Reason: "octocat/acme#900 is not eligible: @stranger has read access to octocat/acme, and the issue does not " +
		"carry `pipeline:approved`; a user with write access or higher must apply `pipeline:approved` to approve it"}

// TestProducerUntrustedAuthorSkipEmitsApprove covers the card the eligibility
// gate (#2130) raises: without it, an issue no writer vouched for silently
// disappears from autonomous consideration. The card says how to approve the
// issue and offers no "promote" action, which would not make it eligible.
func TestProducerUntrustedAuthorSkipEmitsApprove(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.raiseUntrustedAuthorSkip("octocat", "acme", 900, "Stranger's issue", untrustedDecision, "refinement")

	reqs := openRequests(t, as)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Kind != attention.KindApprove {
		t.Errorf("kind = %q, want approve", r.Kind)
	}
	if r.FindOption("leave") == nil {
		t.Fatal("expected a leave option")
	}
	if r.FindOption("promote") != nil {
		t.Error("the card offers promote, which would not make the issue eligible")
	}
	for _, want := range []string{"apply `pipeline:approved`", "@stranger has read access"} {
		if !strings.Contains(r.Body, want) {
			t.Errorf("card body lacks %q: %s", want, r.Body)
		}
	}
	if !strings.Contains(r.Context.Blocker, "permission=read") {
		t.Errorf("blocker = %q, want the permission level", r.Context.Blocker)
	}
	assertSteerSet(t, r)
}

// TestUntrustedAuthorSkipDedupesAcrossGates verifies that both gate sites
// (refinement candidate selection and Backlog->Ready promotion) observing the
// same issue update a single card rather than spawning duplicates.
func TestUntrustedAuthorSkipDedupesAcrossGates(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.raiseUntrustedAuthorSkip("octocat", "acme", 900, "Stranger's issue", untrustedDecision, "refinement")
	as.raiseUntrustedAuthorSkip("octocat", "acme", 900, "Stranger's issue", untrustedDecision, "triage-promotion")

	if got := len(openRequests(t, as)); got != 1 {
		t.Fatalf("got %d requests after both gates observed the same issue, want 1", got)
	}
}

// TestArchitectureApprovalReHaltNeverGrowsTheInbox is the shape that matters in
// production: the gate re-fires on every dispatch attempt, and the operator must
// still end up with exactly one card.
func TestArchitectureApprovalReHaltNeverGrowsTheInbox(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	for i := 0; i < 4; i++ {
		as.raiseArchitectureApproval("octocat/acme", 900, "Voice session gateway",
			"ARCHITECTURE APPROVAL REQUIRED — production-touching change")
	}
	if reqs := openRequests(t, as); len(reqs) != 1 {
		t.Fatalf("got %d requests after 4 re-halts, want 1", len(reqs))
	}
}

// TestArchitectureApprovalRetractsOnlyTheApprovedIssue covers approval granted
// out-of-band (a human adds the label with gh and never touches the card). The
// approved issue's card must clear while every other pending approval survives —
// retracting the whole producer would silently drop decisions nobody made.
func TestArchitectureApprovalRetractsOnlyTheApprovedIssue(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.raiseArchitectureApproval("octocat/acme", 900, "Voice gateway", "gate: production-touching")
	as.raiseArchitectureApproval("octocat/acme", 901, "QuestionSet contract", "gate: trade-off signals")
	as.raiseArchitectureApproval("octocat/other", 12, "Storage ADR", "gate: irreversible")
	if got := len(openRequests(t, as)); got != 3 {
		t.Fatalf("setup: got %d cards, want 3", got)
	}

	as.retractArchitectureApproval("octocat/acme", 900)

	reqs := openRequests(t, as)
	if len(reqs) != 2 {
		t.Fatalf("got %d cards after retracting one, want 2", len(reqs))
	}
	for _, r := range reqs {
		if r.IdempotencyKey == keyArchitectureApproval("octocat/acme", 900) {
			t.Error("the approved issue's card survived — it should have been retracted")
		}
	}

	// Retracting the last one empties the producer's inbox.
	as.retractArchitectureApproval("octocat/acme", 901)
	as.retractArchitectureApproval("octocat/other", 12)
	if got := len(openRequests(t, as)); got != 0 {
		t.Errorf("got %d cards after retracting all, want 0", got)
	}
}

func TestProducerStuckEpicOffersEscalationVerb(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.raiseStuckEpic("octocat/acme", 100, "Auth epic", "3 open sub-issues, 0 eligible")

	reqs := openRequests(t, as)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	esc := reqs[0].FindOption("escalate")
	if esc == nil || esc.Verb != attention.VerbRunRetryWithEscalation {
		t.Error("stuck-epic must offer the run.retryWithEscalation verb (ADR producer 8)")
	}
	assertSteerSet(t, reqs[0])
}

// alertingTransitions counts the journal transitions that would interrupt an
// operator, which is the number that must not grow with observation count.
func alertingTransitions(t *testing.T, as *AutonomousScheduler) int {
	t.Helper()
	entries, err := as.Attention().ReadJournal()
	if err != nil {
		t.Fatalf("ReadJournal: %v", err)
	}
	n := 0
	for _, e := range entries {
		if e.ShouldNotify() {
			n++
		}
	}
	return n
}

// TestRunLoopStandingProducersDeclareStandingAndAFingerprint pins the #108
// migration. These three describe conditions the scheduler re-evaluates every
// cycle, not transitions it observed once; without Standing + a Fingerprint
// every observation is a fresh event and the inbox fills with copies of one
// problem.
func TestRunLoopStandingProducersDeclareStandingAndAFingerprint(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.raiseWorkExhaustion(3)
	as.raiseOwnerActionHandoff("octocat/acme", 51, "Rotate Cloudflare token", "owner-action")
	as.raiseStuckEpic("octocat/acme", 100, "Auth epic", "epic #100 stalled: #101 ready but undispatched")

	reqs := openRequests(t, as)
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3", len(reqs))
	}
	for _, r := range reqs {
		if !r.Standing {
			t.Errorf("producer %q: standing = false, want true", r.Producer)
		}
		if r.Fingerprint == "" {
			t.Errorf("producer %q: no fingerprint — a standing card without one re-alerts every cycle", r.Producer)
		}
		// The safety net, not the card's lifetime: a standing card is removed
		// when its condition clears, so expiry may only fire for a producer
		// that stopped being evaluated at all.
		exp, err := time.Parse(time.RFC3339Nano, r.ExpiresAt)
		if err != nil {
			t.Fatalf("producer %q: unparseable expires_at %q: %v", r.Producer, r.ExpiresAt, err)
		}
		if time.Until(exp) < attention.StandingExpiry-time.Hour {
			t.Errorf("producer %q: expires in %s, want the declared standing window", r.Producer, time.Until(exp))
		}
	}
}

// TestReDetectingOneStalledEpicNeverGrowsTheInbox is the producer-level shape
// of the reported failure: the watchdog re-fires on every idle cycle, and the
// operator must end up with one card and one alert.
func TestReDetectingOneStalledEpicNeverGrowsTheInbox(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	for i := 0; i < 6; i++ {
		// The epic gets retitled between cycles. Prose moves on its own; only
		// the blocker set is material, so every re-detection must refresh the
		// card silently rather than alert.
		as.raiseStuckEpic("octocat/acme", 100, fmt.Sprintf("Auth epic (rev %d)", i),
			"epic #100 stalled: #101 ready but undispatched")
	}
	if got := len(openRequests(t, as)); got != 1 {
		t.Fatalf("six detections of one stalled epic produced %d cards, want 1", got)
	}
	if got := alertingTransitions(t, as); got != 1 {
		t.Errorf("six detections alerted %d times, want 1", got)
	}
}

// TestStandingCardsRetractWhenTheirConditionStopsBeingObserved covers the other
// half of standing semantics: the card clears itself, distinguishably from a
// decision someone made.
func TestStandingCardsRetractWhenTheirConditionStopsBeingObserved(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.raiseWorkExhaustion(3)
	as.raiseStuckEpic("octocat/acme", 100, "Auth epic", "epic #100 stalled: #101 ready but undispatched")
	as.raiseStuckEpic("octocat/acme", 200, "Billing epic", "epic #200 stalled: #201 ready but undispatched")
	if got := len(openRequests(t, as)); got != 3 {
		t.Fatalf("got %d cards before retraction, want 3", got)
	}

	// The fleet finds work again.
	as.retractWorkExhaustion()
	// A later scan sees only the billing epic still stalled.
	as.autoResolveAttention(producerStuckEpic, []string{keyStuckEpic("octocat/acme", 200)})

	open := openRequests(t, as)
	if len(open) != 1 || open[0].Context.Issue != 200 {
		t.Fatalf("want only the still-stalled epic open, got %+v", open)
	}
	all, err := as.Attention().List(attention.ListFilter{IncludeTerminal: true})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	retracted := 0
	for _, r := range all {
		if r.Lifecycle.State == attention.StateAutoResolved {
			retracted++
		}
	}
	if retracted != 2 {
		t.Errorf("%d cards auto-resolved, want 2 — a cleared condition is a system withdrawal, not a human decision", retracted)
	}
}

func TestProducerBudgetCeilingHitEmitsApprove(t *testing.T) {
	t.Parallel()

	s := newAttentionProducerRunScheduler(t)
	s.raiseBudgetCeilingHit("octocat/acme", 42, "run-1", 12.5, 25.0)

	reqs := openRunRequests(t, s)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Kind != attention.KindApprove || r.Severity != attention.SeverityBlockingRun {
		t.Errorf("kind/severity = %q/%q, want approve/blocking_run", r.Kind, r.Severity)
	}
	raise := r.FindOption("raise")
	if raise == nil || raise.Verb != attention.VerbBudgetRaiseCeiling {
		t.Error("raise option must bind budget.raiseCeiling")
	}
	assertSteerSet(t, r)
}

func TestProducerBranchProtectionBlockEmitsUnblock(t *testing.T) {
	t.Parallel()

	s := newAttentionProducerRunScheduler(t)
	s.raiseBranchProtectionBlock("octocat/acme", 42, 99, "run-1", "review-not-approved: needs 1 more approval")

	reqs := openRunRequests(t, s)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Kind != attention.KindUnblock || r.Severity != attention.SeverityBlockingRun {
		t.Errorf("kind/severity = %q/%q, want unblock/blocking_run", r.Kind, r.Severity)
	}
	retry := r.FindOption("retry-after-fix")
	if retry == nil || retry.Verb != attention.VerbAutonomousClearIssueFailures {
		t.Error("retry-after-fix option must bind autonomous.clearIssueFailures")
	}
	assertSteerSet(t, r)
}

func TestProducerAuthFailureEmitsProvideInput(t *testing.T) {
	t.Parallel()

	s := newAttentionProducerRunScheduler(t)
	s.raiseAuthFailure("octocat/acme", 42, "run-1", "token expired")

	reqs := openRunRequests(t, s)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Kind != attention.KindProvideInput || r.Severity != attention.SeverityBlockingRun {
		t.Errorf("kind/severity = %q/%q, want provide_input/blocking_run", r.Kind, r.Severity)
	}
	login := r.FindOption("login-and-retry")
	if login == nil || login.Verb != attention.VerbAutonomousClearIssueFailures {
		t.Error("login-and-retry option must bind autonomous.clearIssueFailures")
	}
	assertSteerSet(t, r)
}

// --- Producer (unnumbered): terminal failure halt (#148) ---------------------

func TestProducerTerminalFailureNamesConflictingFiles(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	reason := "haltQueueOnSlotFailure: [merge-conflict] conflicting files: internal/a.go, b.md"
	if !as.PauseRepo("octocat/acme", reason, "haltQueueOnSlotFailure", 49, "pr-merge") {
		t.Fatal("PauseRepo declined")
	}
	as.RaiseTerminalFailure("octocat/acme", 49, "pr-merge", TerminalKindMergeConflict, 0)

	reqs := openRequests(t, as)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	body := fmt.Sprintf("%+v", reqs[0])
	if !strings.Contains(body, "internal/a.go, b.md") || !strings.Contains(body, "merge_conflict") {
		t.Errorf("card must carry the kind and the files: %s", body)
	}
}

func TestProducerTerminalFailureEmitsUnblockBlockingFleet(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.RaiseTerminalFailure("octocat/acme", 42, "feature-dev", "validation_error", 3.25)

	reqs := openRequests(t, as)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Kind != attention.KindUnblock || r.Severity != attention.SeverityBlockingFleet {
		t.Errorf("kind/severity = %q/%q, want unblock/blocking_fleet", r.Kind, r.Severity)
	}
	if !r.Standing {
		t.Error("terminal-failure card must be Standing")
	}
	if r.Fingerprint == "" {
		t.Error("standing card must declare a fingerprint")
	}
	retry := r.FindOption("retry")
	if retry == nil || retry.Verb != attention.VerbAutonomousClearIssueFailures {
		t.Error("retry option must bind autonomous.clearIssueFailures")
	}
	escalate := r.FindOption("retry-escalate")
	if escalate == nil || escalate.Verb != attention.VerbRunRetryWithEscalation {
		t.Error("retry-escalate option must bind run.retryWithEscalation when attempts remain")
	}
	park := r.FindOption("park")
	if park == nil || park.Verb != attention.VerbNoop {
		t.Error("park option must bind the noop verb")
	}
	if r.Context.Repo != "octocat/acme" || r.Context.Issue != 42 || r.Context.Stage != "feature-dev" {
		t.Errorf("context = %+v, want repo/issue/stage populated", r.Context)
	}
	if r.Context.CostSoFarUSD != 3.25 {
		t.Errorf("CostSoFarUSD = %v, want 3.25", r.Context.CostSoFarUSD)
	}
	assertSteerSet(t, r)
}

// TestProducerTerminalFailureDegradesGracefullyWithoutCost covers #146 not
// having landed yet: an omitted/zero cost must not block the card, and the
// body must not claim a spend that was never observed.
func TestProducerTerminalFailureDegradesGracefullyWithoutCost(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.RaiseTerminalFailure("octocat/acme", 43, "pr-merge", "", 0)

	reqs := openRequests(t, as)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Context.CostSoFarUSD != 0 {
		t.Errorf("CostSoFarUSD = %v, want 0", r.Context.CostSoFarUSD)
	}
	if strings.Contains(r.Body, "Cost so far") {
		t.Error("body must not claim a cost figure when none was observed")
	}
	if r.Context.Stage != "pr-merge" {
		t.Errorf("Stage = %q, want pr-merge", r.Context.Stage)
	}
}

// TestProducerTerminalFailureNoEscalationWhenCapReached covers the lifetime
// failure cap: once LifetimeIssueFailures reaches MaxLifetimeFailuresPerIssue,
// offering "retry with escalation" would be dishonest — the next dispatch is
// refused regardless, so only Retry and Park remain.
func TestProducerTerminalFailureNoEscalationWhenCapReached(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.mu.Lock()
	as.state.LifetimeIssueFailures = map[string]int{"octocat/acme#44": MaxLifetimeFailuresPerIssue}
	as.mu.Unlock()

	as.RaiseTerminalFailure("octocat/acme", 44, "feature-validate", "gate_failure", 0)

	reqs := openRequests(t, as)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.FindOption("retry-escalate") != nil {
		t.Error("retry-escalate must not be offered once the lifetime failure cap is reached")
	}
	if r.FindOption("retry") == nil || r.FindOption("park") == nil {
		t.Error("retry and park must still be offered")
	}
}

// TestTerminalFailureReHaltNeverGrowsTheInbox mirrors
// TestArchitectureApprovalReHaltNeverGrowsTheInbox: repeated raises for the
// same issue collapse onto one card via the idempotency key.
func TestTerminalFailureReHaltNeverGrowsTheInbox(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	for i := 0; i < 3; i++ {
		as.RaiseTerminalFailure("octocat/acme", 45, "feature-dev", "validation_error", 1.0)
	}
	if reqs := openRequests(t, as); len(reqs) != 1 {
		t.Fatalf("got %d requests after 3 re-halts, want 1", len(reqs))
	}
}

// TestReconcileTerminalFailureCardsRetractsOnceResumed exercises the idle-scan
// reconciliation loop directly (#148): the card raised at pause time must
// survive every reconcile call while still halted for that reason, and must
// be gone the instant Resume() clears the pause.
func TestReconcileTerminalFailureCardsRetractsOnceResumed(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.state.Status = "running"
	as.Pause("haltQueueOnSlotFailure: issue #46 failed at feature-dev", "haltQueueOnSlotFailure")
	as.RaiseTerminalFailure("octocat/acme", 46, "feature-dev", "validation_error", 2.0)

	// Still halted: repeated reconciles must not retract the card.
	as.reconcileTerminalFailureCards()
	as.reconcileTerminalFailureCards()
	if reqs := openRequests(t, as); len(reqs) != 1 {
		t.Fatalf("card retracted while still halted: got %d requests, want 1", len(reqs))
	}

	// perIssueFailureCount/retryBackoff/etc. are required by Resume()'s reset
	// logic elsewhere in the scheduler; nil maps here are fine since Resume()
	// only ranges over them.
	as.perIssueFailureCount = map[string]int{}
	as.retryBackoff = map[string]retryPlan{}
	as.conflictRestartCount = map[string]int{}
	as.refinementCooldown = map[string]time.Time{}
	as.refinementFailures = map[string]int{}
	as.Resume()
	as.reconcileTerminalFailureCards()

	reqs := openRequests(t, as)
	for _, r := range reqs {
		if r.Producer == producerTerminalFailure {
			t.Errorf("terminal-failure card survived Resume(): %+v", r)
		}
	}
}

// TestReconcileTerminalFailureCardsNilStateRetractsNothing pins the third of
// the three states the reconcile must distinguish (#302, per the #166 rule).
//
// The function's own header states invariant 1 — "I could not look" is never
// "nothing is wrong" — and the List error path honors it. The nil-state path
// did not: `as.state != nil && ...` folds an unreadable state into
// `stillHalted == false`, which is the *legitimately not halted* branch, and
// that branch retracts every open terminal-failure card. The halt is still in
// force; the operator's inbox just goes quiet.
//
// Serial: redirects the standard logger (via captureLog).
func TestReconcileTerminalFailureCardsNilStateRetractsNothing(t *testing.T) {
	as := newAttentionProducerScheduler(t)
	as.state.Status = "running"
	as.Pause("haltQueueOnSlotFailure: issue #47 failed at feature-validate", "haltQueueOnSlotFailure")
	as.RaiseTerminalFailure("octocat/acme", 47, "feature-validate", "gate_failure", 3.0)

	if reqs := openRequests(t, as); len(reqs) != 1 {
		t.Fatalf("setup: got %d requests, want 1", len(reqs))
	}

	// The state is unreadable — not "resumed". Nothing about the halt changed.
	as.mu.Lock()
	as.state = nil
	as.mu.Unlock()

	out := captureLog(t, func() { as.reconcileTerminalFailureCards() })

	var survived bool
	for _, r := range openRequests(t, as) {
		if r.Producer == producerTerminalFailure {
			survived = true
		}
	}
	if !survived {
		t.Error("nil autonomous state retracted the terminal-failure card — 'I could not look' was treated as 'nothing is wrong'")
	}
	if !strings.Contains(out, "autonomous state unavailable") {
		t.Errorf("the skip is silent — nothing names why the reconcile declined to act; got %q", out)
	}
	// Same volume as the sibling fail-open skips (the zero-roots worktree sweep
	// logs `autonomous: worktree sweep: WARN ...`): an unreadable state that
	// suppresses a whole producer's reconciliation is a warning, not a debug
	// line, and an operator grepping WARN must find it.
	if !strings.Contains(out, "WARN") {
		t.Errorf("a fail-open that suppresses reconciliation is a warning, not a debug line; got %q", out)
	}
}

// TestReconcileTerminalFailureCardsRetractsWhenGenuinelyNotHalted keeps the
// middle state honest: a *readable* state that is no longer halted must still
// retract, or the #302 fix would turn the fail-open into a card that never
// clears.
//
// The un-halt goes through Resume(), the production clearer. Since #405 that
// is the only thing that un-halts a fleet: hand-wiping Status and
// PauseTriggeredBy leaves the latch — and therefore the card — standing, which
// is exactly the property the latch exists to give.
func TestReconcileTerminalFailureCardsRetractsWhenGenuinelyNotHalted(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.state.Status = "running"
	as.Pause("haltQueueOnSlotFailure: issue #48 failed at feature-dev", "haltQueueOnSlotFailure")
	as.RaiseTerminalFailure("octocat/acme", 48, "feature-dev", "validation_error", 1.0)

	as.Resume()

	as.reconcileTerminalFailureCards()

	for _, r := range openRequests(t, as) {
		if r.Producer == producerTerminalFailure {
			t.Errorf("card survived a readable, un-halted state: %+v", r)
		}
	}
}

// --- Producer (unnumbered): unverified-deliverable streak (#177) -------------

func TestUnverifiedDeliverableStreakFirstOccurrenceRaisesFYIStreakOne(t *testing.T) {
	t.Parallel()

	s := newAttentionProducerRunScheduler(t)
	s.raiseUnverifiedDeliverableStreak("octocat/acme", deliverable.TierE2E, 42, "run-1", "no framework detected")

	reqs := openRunRequests(t, s)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Producer != producerUnverifiedDeliverableStreak {
		t.Errorf("producer = %q, want %q", r.Producer, producerUnverifiedDeliverableStreak)
	}
	if !r.Standing {
		t.Error("streak card must be Standing")
	}
	if r.Fingerprint != "streak:1" {
		t.Errorf("fingerprint = %q, want streak:1", r.Fingerprint)
	}
	if r.Severity != attention.SeverityFYI {
		t.Errorf("severity = %q, want fyi at streak 1", r.Severity)
	}
	assertSteerSet(t, r)
}

// TestUnverifiedDeliverableStreakReoccurrenceUpdatesInPlace asserts a second
// consecutive occurrence for the same (repo, tier) updates the existing card
// rather than duplicating it, and escalates the fingerprint to streak:2 while
// staying at FYI severity (escalation only crosses into blocking_run at 3+).
func TestUnverifiedDeliverableStreakReoccurrenceUpdatesInPlace(t *testing.T) {
	t.Parallel()

	s := newAttentionProducerRunScheduler(t)
	s.raiseUnverifiedDeliverableStreak("octocat/acme", deliverable.TierE2E, 42, "run-1", "no framework detected")
	s.raiseUnverifiedDeliverableStreak("octocat/acme", deliverable.TierE2E, 43, "run-2", "no framework detected")

	reqs := openRunRequests(t, s)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests after 2 occurrences, want 1 (in-place update): %+v", len(reqs), reqs)
	}
	r := reqs[0]
	if r.Fingerprint != "streak:2" {
		t.Errorf("fingerprint = %q, want streak:2", r.Fingerprint)
	}
	if r.Severity != attention.SeverityFYI {
		t.Errorf("severity = %q, want fyi at streak 2", r.Severity)
	}
}

// TestUnverifiedDeliverableStreakEscalatesAtThreeOccurrences asserts the
// severity ladder crosses into blocking_run (never blocking_fleet) once the
// streak reaches 3 consecutive occurrences.
func TestUnverifiedDeliverableStreakEscalatesAtThreeOccurrences(t *testing.T) {
	t.Parallel()

	s := newAttentionProducerRunScheduler(t)
	for i, issue := range []int{42, 43, 44} {
		s.raiseUnverifiedDeliverableStreak("octocat/acme", deliverable.TierUnit, issue, fmt.Sprintf("run-%d", i), "reason")
	}

	reqs := openRunRequests(t, s)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests after 3 occurrences, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Fingerprint != "streak:3" {
		t.Errorf("fingerprint = %q, want streak:3", r.Fingerprint)
	}
	if r.Severity != attention.SeverityBlockingRun {
		t.Errorf("severity = %q, want blocking_run at streak 3", r.Severity)
	}
}

// TestUnverifiedDeliverableStreakResetsOnExecution asserts a tier executing
// resets the streak: the next occurrence starts back at streak:1, not resumes
// from where it left off.
func TestUnverifiedDeliverableStreakResetsOnExecution(t *testing.T) {
	t.Parallel()

	s := newAttentionProducerRunScheduler(t)
	s.raiseUnverifiedDeliverableStreak("octocat/acme", deliverable.TierIntegration, 42, "run-1", "reason")
	s.raiseUnverifiedDeliverableStreak("octocat/acme", deliverable.TierIntegration, 43, "run-2", "reason")

	s.resolveUnverifiedDeliverableStreak("octocat/acme", deliverable.TierIntegration)

	if reqs := openRunRequests(t, s); len(reqs) != 0 {
		t.Fatalf("card survived resolveUnverifiedDeliverableStreak: got %d open requests, want 0", len(reqs))
	}

	s.raiseUnverifiedDeliverableStreak("octocat/acme", deliverable.TierIntegration, 44, "run-3", "reason")
	reqs := openRunRequests(t, s)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests after reset+re-raise, want 1", len(reqs))
	}
	if reqs[0].Fingerprint != "streak:1" {
		t.Errorf("fingerprint after reset = %q, want streak:1 (not resumed)", reqs[0].Fingerprint)
	}
}

// TestUnverifiedDeliverableStreakResolveIsScopedToOneTier asserts
// resolveUnverifiedDeliverableStreak only retracts the (repo, tier) key it
// was called with, leaving other open tiers' streak cards for the same repo
// untouched — the exact mistake AutoResolveUnobserved would make here.
func TestUnverifiedDeliverableStreakResolveIsScopedToOneTier(t *testing.T) {
	t.Parallel()

	s := newAttentionProducerRunScheduler(t)
	s.raiseUnverifiedDeliverableStreak("octocat/acme", deliverable.TierUnit, 42, "run-1", "reason")
	s.raiseUnverifiedDeliverableStreak("octocat/acme", deliverable.TierE2E, 42, "run-1", "reason")

	s.resolveUnverifiedDeliverableStreak("octocat/acme", deliverable.TierUnit)

	reqs := openRunRequests(t, s)
	if len(reqs) != 1 {
		t.Fatalf("got %d open requests, want 1 (e2e streak untouched)", len(reqs))
	}
	if reqs[0].IdempotencyKey != keyUnverifiedDeliverableStreak("octocat/acme", deliverable.TierE2E) {
		t.Errorf("surviving card key = %q, want the e2e streak card", reqs[0].IdempotencyKey)
	}
}

// Acknowledging the streak card must not reset the streak (#243).
//
// #242 recovered the count by parsing the Fingerprint of an OPEN card, and
// ListFilter excludes terminal requests by default — so resolving the card
// sent the next occurrence back to streak:1. Because the card escalates to
// blocking_run at 3 and both its options are noop verbs that resolve it, the
// only action that unblocks a run was also the one that erased the evidence,
// capping the count at 3 forever.
func TestUnverifiedDeliverableStreakSurvivesAcknowledgement(t *testing.T) {
	t.Parallel()

	s := newAttentionProducerRunScheduler(t)
	repo, tier := "octocat/acme", deliverable.TierUnit

	for i, issue := range []int{42, 43, 44} {
		s.raiseUnverifiedDeliverableStreak(repo, tier, issue, fmt.Sprintf("run-%d", i), "reason")
	}

	reqs := openRunRequests(t, s)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	if _, err := s.attention.Resolve(
		context.Background(), reqs[0].ID, "acknowledged", "operator", "", "", nil,
	); err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	// The tier still has not executed, so the fourth skip continues the streak.
	s.raiseUnverifiedDeliverableStreak(repo, tier, 45, "run-3", "reason")

	key := keyUnverifiedDeliverableStreak(repo, tier)

	// Assert the operator-visible observable first: the card must report the
	// continued count, not restart. This is what made the defect self-defeating
	// — at 3 the card blocks a run, and clearing it to proceed sent the next
	// card back to streak:1, capping the count at the threshold forever.
	var card *attention.DecisionRequest
	for _, r := range openRunRequests(t, s) {
		if r.IdempotencyKey == key {
			c := r
			card = &c
			break
		}
	}
	if card == nil {
		t.Fatal("no open streak card after the fourth occurrence")
	}
	if card.Fingerprint != "streak:4" {
		t.Errorf("card fingerprint = %q, want streak:4 (a re-raise after acknowledgement must continue, not restart)", card.Fingerprint)
	}
	if card.Severity != attention.SeverityBlockingRun {
		t.Errorf("severity = %q, want blocking_run to persist past an acknowledgement at count 4", card.Severity)
	}

	if got := s.attention.StreakCount(key); got != 4 {
		t.Errorf("streak after acknowledgement = %d, want 4 (acknowledging a card must not rewrite history)", got)
	}
}

// An expired streak card must not reset the streak either (#243). Occurrences
// spaced further apart than ExpiresAt are exactly the slow-burn case #177 cares
// about, where cost accrues against N files before the first execution.
func TestUnverifiedDeliverableStreakSurvivesCardExpiry(t *testing.T) {
	t.Parallel()

	s := newAttentionProducerRunScheduler(t)
	repo, tier := "octocat/acme", deliverable.TierE2E
	key := keyUnverifiedDeliverableStreak(repo, tier)

	s.raiseUnverifiedDeliverableStreak(repo, tier, 42, "run-0", "reason")
	s.raiseUnverifiedDeliverableStreak(repo, tier, 43, "run-1", "reason")

	// Simulate the card aging out: no open card remains, but the tier has still
	// never executed.
	for _, r := range openRunRequests(t, s) {
		if r.IdempotencyKey == key {
			if _, err := s.attention.Resolve(
				context.Background(), r.ID, "acknowledged", "expiry", "", "", nil,
			); err != nil {
				t.Fatalf("Resolve: %v", err)
			}
		}
	}

	s.raiseUnverifiedDeliverableStreak(repo, tier, 44, "run-2", "reason")

	if got := s.attention.StreakCount(key); got != 3 {
		t.Fatalf("streak after card no longer open = %d, want 3", got)
	}
}

// Executing the tier is the one thing that clears the count — and it must clear
// it even when no card is open to retract, since the operator may already have
// acknowledged it (#243).
func TestUnverifiedDeliverableStreakResetsOnExecutionWithNoOpenCard(t *testing.T) {
	t.Parallel()

	s := newAttentionProducerRunScheduler(t)
	repo, tier := "octocat/acme", deliverable.TierUnit
	key := keyUnverifiedDeliverableStreak(repo, tier)

	s.raiseUnverifiedDeliverableStreak(repo, tier, 42, "run-0", "reason")
	s.raiseUnverifiedDeliverableStreak(repo, tier, 43, "run-1", "reason")

	for _, r := range openRunRequests(t, s) {
		if r.IdempotencyKey == key {
			if _, err := s.attention.Resolve(
				context.Background(), r.ID, "acknowledged", "operator", "", "", nil,
			); err != nil {
				t.Fatalf("Resolve: %v", err)
			}
		}
	}

	s.resolveUnverifiedDeliverableStreak(repo, tier)

	if got := s.attention.StreakCount(key); got != 0 {
		t.Fatalf("streak after execution = %d, want 0", got)
	}
	s.raiseUnverifiedDeliverableStreak(repo, tier, 44, "run-2", "reason")
	if got := s.attention.StreakCount(key); got != 1 {
		t.Fatalf("streak after execution then one skip = %d, want 1", got)
	}
}

// One tier's streak must not disturb another's.
func TestUnverifiedDeliverableStreakCountsAreScopedPerTier(t *testing.T) {
	t.Parallel()

	s := newAttentionProducerRunScheduler(t)
	repo := "octocat/acme"

	s.raiseUnverifiedDeliverableStreak(repo, deliverable.TierUnit, 42, "run-0", "reason")
	s.raiseUnverifiedDeliverableStreak(repo, deliverable.TierUnit, 43, "run-1", "reason")
	s.raiseUnverifiedDeliverableStreak(repo, deliverable.TierE2E, 44, "run-2", "reason")

	s.resolveUnverifiedDeliverableStreak(repo, deliverable.TierUnit)

	if got := s.attention.StreakCount(keyUnverifiedDeliverableStreak(repo, deliverable.TierUnit)); got != 0 {
		t.Errorf("unit streak = %d, want 0 after execution", got)
	}
	if got := s.attention.StreakCount(keyUnverifiedDeliverableStreak(repo, deliverable.TierE2E)); got != 1 {
		t.Errorf("e2e streak = %d, want 1 (untouched by the unit tier executing)", got)
	}
}

// --- #305: the Go call sites ARE the shared builders ------------------------

// buildersIdentity renders the fields that must match across the Go and IPC
// paths, through JSON so a persisted record (whose option Args have been
// through a JSON round-trip) compares equal to an in-memory expectation.
func buildersIdentity(t *testing.T, r attention.DecisionRequest) string {
	t.Helper()
	r.ID = ""
	r.CreatedAt = ""
	r.ExpiresAt = ""
	r.SchemaVersion = attention.SchemaVersion
	r.Lifecycle = attention.Lifecycle{State: attention.StateOpen}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var norm any
	if err := json.Unmarshal(raw, &norm); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	out, err := json.MarshalIndent(norm, "", "  ")
	if err != nil {
		t.Fatalf("re-marshal: %v", err)
	}
	return string(out)
}

// TestRunScopedProducersDelegateToSharedBuilders is the Go half of the #305
// parity contract. The IPC raise verb builds its card by calling
// orchestrator.BuildBudgetCeilingHit / BuildBranchProtectionBlock; this asserts
// the SCHEDULER call site persists exactly what those builders produce and
// nothing else.
//
// Together the two halves mean the extension path and the Go path cannot drift:
// there is one builder per producer, and both call sites are pinned to it. A
// future edit that "just tweaks the title" at the scheduler call site turns
// this red instead of silently giving the operator two different cards for one
// condition depending on which surface saw it.
func TestRunScopedProducersDelegateToSharedBuilders(t *testing.T) {
	t.Parallel()

	t.Run("budget-ceiling", func(t *testing.T) {
		s := newAttentionProducerRunScheduler(t)
		s.raiseBudgetCeilingHit("octocat/acme", 42, "run-1", 12.5, 25.0)

		reqs := openRunRequests(t, s)
		if len(reqs) != 1 {
			t.Fatalf("got %d requests, want 1", len(reqs))
		}
		want := BuildBudgetCeilingHit("octocat/acme", 42, "run-1", 12.5, 25.0)
		if got, wantJSON := buildersIdentity(t, reqs[0]), buildersIdentity(t, want); got != wantJSON {
			t.Errorf("scheduler card != BuildBudgetCeilingHit\n got: %s\nwant: %s", got, wantJSON)
		}
	})

	t.Run("branch-protection", func(t *testing.T) {
		s := newAttentionProducerRunScheduler(t)
		const reason = "review-not-approved: REVIEW_REQUIRED"
		s.raiseBranchProtectionBlock("octocat/acme", 42, 99, "run-1", reason)

		reqs := openRunRequests(t, s)
		if len(reqs) != 1 {
			t.Fatalf("got %d requests, want 1", len(reqs))
		}
		want := BuildBranchProtectionBlock("octocat/acme", 42, 99, "run-1", reason)
		if got, wantJSON := buildersIdentity(t, reqs[0]), buildersIdentity(t, want); got != wantJSON {
			t.Errorf("scheduler card != BuildBranchProtectionBlock\n got: %s\nwant: %s", got, wantJSON)
		}
	})
}

// TestProposedCeilingUSDIsOneRule pins the arithmetic BOTH paths use to compute
// the ceiling the card offers. Before #305 it lived inline at the scheduler
// call site, which is why the extension had nothing to reuse and would have had
// to re-derive it in TypeScript — two implementations of one number, with
// nothing that fails when they disagree.
func TestProposedCeilingUSDIsOneRule(t *testing.T) {
	t.Parallel()

	cases := []struct {
		ceiling, spent, want float64
	}{
		// A 50% raise above the enforced ceiling when spend is under it.
		{ceiling: 10, spent: 8, want: 15},
		// A between-stage overrun that the plain raise already clears.
		{ceiling: 10, spent: 12.5, want: 15},
		// Exactly at the proposal is still not ABOVE it, so the floor applies.
		{ceiling: 10, spent: 15, want: 22.5},
		// A run that blew far past its ceiling: offering a ceiling below the
		// bill would be an offer that cannot help.
		{ceiling: 10, spent: 100, want: 150},
	}
	for _, tc := range cases {
		if got := ProposedCeilingUSD(tc.ceiling, tc.spent); got != tc.want {
			t.Errorf("ProposedCeilingUSD(%v, %v) = %v, want %v", tc.ceiling, tc.spent, got, tc.want)
		}
		if got := ProposedCeilingUSD(tc.ceiling, tc.spent); got <= tc.spent {
			t.Errorf("ProposedCeilingUSD(%v, %v) = %v, which is not above the spend", tc.ceiling, tc.spent, got)
		}
	}
}

// TestProducerAbandonedDispatchIsAnInformationalStopCard covers the one
// producer with no Go counterpart (#307's force-clear funnel). Keyed per
// (repo, issue) so a slot that wedges repeatedly collapses onto one card via
// Store.Raise's open-record dedup, instead of one card per force-clear.
//
// INFORMATIONAL, not an unblock, because the whole population is an operator
// Stop: `forceClearStuckSlots` is reached only from `abortAll`'s deadline, and
// `abortAll` only from stopPipeline / abortPipeline / deactivate. A
// blocking_run card recommending a re-dispatch would tell the operator to undo
// their own Stop, at a severity ADR-015 §I routes to alerting.
func TestProducerAbandonedDispatchIsAnInformationalStopCard(t *testing.T) {
	t.Parallel()

	r := BuildAbandonedDispatch("octocat/acme", 42, "run-1", "feature-dev", AbandonedSlotWorktreePreserved)

	if r.Producer != ProducerAbandonedDispatch {
		t.Errorf("producer = %q, want %q", r.Producer, ProducerAbandonedDispatch)
	}
	if r.Kind != attention.KindApprove || r.Severity != attention.SeverityFYI {
		t.Errorf("kind/severity = %q/%q, want approve/fyi — an operator's own Stop blocks nothing",
			r.Kind, r.Severity)
	}
	// EVENT-SHAPED. The force-clear funnel observes a transition once; it does
	// not re-answer "is this dispatch abandoned?" on a loop, which is the test
	// docs/ATTENTION_PRODUCERS.md states. Declaring Standing would also opt this
	// producer into ADR-015 §M suppression — and with no fingerprint that can
	// move and no auto-resolve call site, the first human resolution would
	// silence the (repo, issue) key permanently. See
	// TestAbandonedDispatchReRaisesAfterAHumanResolution in internal/ipc.
	if r.Standing || r.Fingerprint != "" {
		t.Errorf("standing=%v fingerprint=%q: abandoned-dispatch is an EVENT — standing here "+
			"inherits §M suppression it has no way to lapse", r.Standing, r.Fingerprint)
	}
	if want := "abandoned-dispatch:octocat/acme#42"; r.IdempotencyKey != want {
		t.Errorf("idempotency_key = %q, want %q (per-issue, NOT per force-clear generation)", r.IdempotencyKey, want)
	}
	// A second force-clear of the same issue must be the SAME key, or a wedged
	// slot that keeps re-wedging buries the inbox.
	again := BuildAbandonedDispatch("octocat/acme", 42, "run-2", "pr-create", AbandonedSlotWorktreePreserved)
	if again.IdempotencyKey != r.IdempotencyKey {
		t.Errorf("repeat force-clear changed identity: key %q→%q", r.IdempotencyKey, again.IdempotencyKey)
	}
	// NO RETRY, and no primary anything: every option is a noop acknowledgement.
	// Re-dispatching work the operator just cancelled is not a remedy, and the
	// verb pair the first cut used (clearIssueFailures + a non-blocking
	// TriggerRescan poke) did nothing at all with the autonomous loop stopped —
	// the ordinary state after a manual Stop.
	if r.FindOption("retry") != nil {
		t.Error("abandoned-dispatch must not offer `retry`: it re-dispatches deliberately-cancelled work")
	}
	for _, o := range r.Options {
		if o.Verb != attention.VerbNoop {
			t.Errorf("option %q binds %q, want noop", o.ID, o.Verb)
		}
		if o.Style == attention.StylePrimary {
			t.Errorf("option %q is StylePrimary — this card recommends no action", o.ID)
		}
	}
	if r.DefaultAction != attention.ExpireNoop {
		t.Errorf("default_action = %q, want %q — expiry must not silently retry a wedged issue",
			r.DefaultAction, attention.ExpireNoop)
	}
	// The two facts worth an operator's attention survive the re-shape.
	for _, want := range []string{"stopped the pipeline", "worktree is PRESERVED", "may be stale"} {
		if !strings.Contains(r.Body, want) {
			t.Errorf("body does not mention %q", want)
		}
	}
	assertSteerSet(t, r)

	// An unknown stage degrades to a named placeholder rather than an empty
	// gap in the title.
	if noStage := BuildAbandonedDispatch("octocat/acme", 42, "", "", AbandonedSlotWorktreePreserved); noStage.Context.Stage != "unknown" {
		t.Errorf("empty stage = %q, want %q", noStage.Context.Stage, "unknown")
	}
	// No run id is a HANDLED case: the force-clear caller often has none.
	if noRun := BuildAbandonedDispatch("octocat/acme", 42, "", "feature-dev", AbandonedSlotWorktreePreserved); noRun.Context.TraceRef != nil {
		t.Error("an empty runId must produce no trace back-reference, not a synthetic one")
	}
}

// TestAbandonedDispatchBodySaysOnlyWhatIsTrueOfItsSituation is the round-4
// pin for the one-body-three-situations defect.
//
// The force-clear funnel has two arms and two booking outcomes, and round 3
// printed a single fmt.Sprintf for all of them. It promised a preserved
// worktree that "may hold uncommitted work" to a dispatch that wedged before
// any worktree existed, and "NOTHING IS BLOCKED and no action is required" to
// one still holding the Go scheduler's seat. Each body is now asserted to
// CARRY its own facts and to NOT carry the other situations' — the second half
// is what a shared body would break.
func TestAbandonedDispatchBodySaysOnlyWhatIsTrueOfItsSituation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		situation   AbandonedDispatchSituation
		stage       string
		mustSay     []string
		mustNotSay  []string
		wantStage   string
		titleHas    string
		titleHasNot string
	}{
		{
			situation: AbandonedReservationNeverStarted,
			stage:     "", // the reservation arm has no stage to report
			mustSay: []string{
				"NO STAGE RAN",
				"NOTHING IS BLOCKED and no action is required",
				"nightgauge worktree sweep",
			},
			mustNotSay: []string{
				// Both were false here and both were printed.
				"may hold uncommitted work",
				"The last stage it was seen in",
			},
			wantStage:   "",
			titleHas:    "before any stage started",
			titleHasNot: "unknown",
		},
		{
			situation: AbandonedSlotWorktreePreserved,
			stage:     "feature-dev",
			mustSay: []string{
				"worktree is PRESERVED",
				"may hold uncommitted work",
				"NOTHING IS BLOCKED and no action is required",
				"The last stage it was seen in is feature-dev",
			},
			mustNotSay: []string{"SOMETHING IS STILL HELD"},
			wantStage:  "feature-dev",
			titleHas:   "worktree preserved",
		},
		{
			situation: AbandonedClaimTakenThenWedged,
			stage:     "pr-create",
			mustSay: []string{
				"SOMETHING IS STILL HELD",
				"running-slot seat for #42 was NOT released",
				"autonomous scheduler restarts",
				"worktree is PRESERVED",
			},
			mustNotSay: []string{
				// The exact sentence round 3 showed in the one case where an
				// action WAS required.
				"NOTHING IS BLOCKED and no action is required",
			},
			wantStage: "pr-create",
			titleHas:  "terminal bookkeeping is still owed",
		},
	}

	for _, tc := range cases {
		t.Run(string(tc.situation), func(t *testing.T) {
			r := BuildAbandonedDispatch("octocat/acme", 42, "run-1", tc.stage, tc.situation)
			for _, want := range tc.mustSay {
				if !strings.Contains(r.Body, want) {
					t.Errorf("body for %s does not say %q", tc.situation, want)
				}
			}
			for _, never := range tc.mustNotSay {
				if strings.Contains(r.Body, never) {
					t.Errorf("body for %s says %q, which is not true of this situation", tc.situation, never)
				}
			}
			if !strings.Contains(r.Title, tc.titleHas) {
				t.Errorf("title %q does not contain %q", r.Title, tc.titleHas)
			}
			if tc.titleHasNot != "" && strings.Contains(r.Title, tc.titleHasNot) {
				t.Errorf("title %q contains %q", r.Title, tc.titleHasNot)
			}
			if r.Context.Stage != tc.wantStage {
				t.Errorf("context.stage = %q, want %q", r.Context.Stage, tc.wantStage)
			}
			// The situation selects PROSE ONLY. Everything a card can DO must be
			// identical across all three, or a caller-chosen enum would be
			// choosing an operation — the boundary AttentionRaiseParams exists to
			// hold.
			if want := "abandoned-dispatch:octocat/acme#42"; r.IdempotencyKey != want {
				t.Errorf("idempotency_key = %q, want %q — the situation must not fork identity", r.IdempotencyKey, want)
			}
			if r.Kind != attention.KindApprove || r.Severity != attention.SeverityFYI {
				t.Errorf("kind/severity = %q/%q, want approve/fyi in every situation", r.Kind, r.Severity)
			}
			if len(r.Options) != 2 {
				t.Fatalf("options = %d, want 2 in every situation", len(r.Options))
			}
			for _, o := range r.Options {
				if o.Verb != attention.VerbNoop {
					t.Errorf("option %q binds %q, want noop in every situation", o.ID, o.Verb)
				}
			}
			if r.Options[0].ID != "acknowledged" || r.Options[1].ID != "will-inspect" {
				t.Errorf("option ids = %q/%q, want acknowledged/will-inspect — stable ids let one key's "+
					"successive raises share a record", r.Options[0].ID, r.Options[1].ID)
			}
		})
	}
}

// TestAbandonedDispatchSituationsAreClosed pins the enum the IPC boundary
// validates against to the set the builder actually switches on.
func TestAbandonedDispatchSituationsAreClosed(t *testing.T) {
	t.Parallel()

	declared := AbandonedDispatchSituations()
	if len(declared) != 3 {
		t.Fatalf("AbandonedDispatchSituations() = %v, want the three declared situations", declared)
	}
	for _, s := range declared {
		if !IsAbandonedDispatchSituation(s) {
			t.Errorf("IsAbandonedDispatchSituation(%q) = false for a declared situation", s)
		}
	}
	for _, s := range []string{"", "slot", "reservation", "SLOT-WORKTREE-PRESERVED", "unknown"} {
		if IsAbandonedDispatchSituation(s) {
			t.Errorf("IsAbandonedDispatchSituation(%q) = true — the set must be closed", s)
		}
	}
	// Bodies must be distinct: a situation that fell through to a shared
	// default would pass every "must say" assertion above and still be the
	// defect this parameter exists to fix.
	seen := map[string]string{}
	for _, s := range declared {
		r := BuildAbandonedDispatch("octocat/acme", 7, "", "feature-dev", AbandonedDispatchSituation(s))
		if prior, dup := seen[r.Body]; dup {
			t.Errorf("situations %q and %q produce the identical body", prior, s)
		}
		seen[r.Body] = s
	}
}

// TestIsBranchProtectionPuntMatchesDecideReasons pins the gate to the reason
// strings stages.Decide actually emits — the predicate and its inputs are now
// used from two packages, so a rename on either side must fail here rather than
// silently stop carding branch-protection blocks.
func TestIsBranchProtectionPuntMatchesDecideReasons(t *testing.T) {
	t.Parallel()

	blocking := []pmstages.PRViewSnapshot{
		{State: "OPEN", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ReviewDecision: "REVIEW_REQUIRED"},
		{State: "OPEN", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ReviewDecision: "CHANGES_REQUESTED"},
		{State: "OPEN", Mergeable: "CONFLICTING", MergeStateStatus: "DIRTY"},
		{State: "OPEN", Mergeable: "MERGEABLE", MergeStateStatus: "BLOCKED"},
		{State: "OPEN", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
			StatusCheckRollup: []pmstages.PRStatusCheckRow{{Name: "ci", Conclusion: "FAILURE"}}},
	}
	for _, snap := range blocking {
		d := pmstages.Decide(snap)
		if !d.Punt {
			t.Fatalf("Decide(%+v) did not punt", snap)
		}
		if !IsBranchProtectionPunt(d.Reason) {
			t.Errorf("IsBranchProtectionPunt(%q) = false, want true", d.Reason)
		}
	}

	notBlocking := []pmstages.PRViewSnapshot{
		{State: "MERGED"},
		{State: "CLOSED"},
		{State: "OPEN", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ReviewDecision: "APPROVED"},
	}
	for _, snap := range notBlocking {
		if d := pmstages.Decide(snap); IsBranchProtectionPunt(d.Reason) {
			t.Errorf("IsBranchProtectionPunt(%q) = true for %+v, want false", d.Reason, snap)
		}
	}

	// IsBranchProtectionPunt over bare Decide() is NOT the whole gate, and this
	// is the trap: a PR whose only blocker is a queued required check decides
	// `dirty-merge-state: BLOCKED`, which IS a branch-protection punt by
	// prefix — yet the Go runner never reaches that punt, because
	// DeterministicRunner.Run tests MergeBlockedByPendingCI first and waits.
	// Any surface reusing this predicate must apply the same precondition or it
	// cards in-flight CI as a human-needed block (#297/#305).
	pendingCI := []pmstages.PRViewSnapshot{
		{State: "OPEN", Mergeable: "MERGEABLE", MergeStateStatus: "BLOCKED",
			StatusCheckRollup: []pmstages.PRStatusCheckRow{{Name: "ci", Conclusion: ""}}},
		{State: "OPEN", Mergeable: "MERGEABLE", MergeStateStatus: "UNSTABLE",
			StatusCheckRollup: []pmstages.PRStatusCheckRow{{Name: "ci", Conclusion: "PENDING"}}},
		// #1027: no check run created yet — pr-merge's first snapshot. Same
		// trap, one step earlier.
		{State: "OPEN", Mergeable: "MERGEABLE", MergeStateStatus: "BLOCKED"},
	}
	for _, snap := range pendingCI {
		d := pmstages.Decide(snap)
		if !IsBranchProtectionPunt(d.Reason) {
			t.Errorf("premise changed: Decide(%+v) = %q is no longer a branch-protection punt, "+
				"so the pending-CI precondition below is testing nothing", snap, d.Reason)
		}
		if !pmstages.MergeBlockedByPendingCI(snap) {
			t.Errorf("MergeBlockedByPendingCI(%+v) = false, want true — in-flight CI would be "+
				"carded as branch protection", snap)
		}
	}

	// The wait outcomes the runner punts AFTER the predicate held are not
	// branch protection either: they mean CI never concluded / never started
	// within budget, and no human can "fix the failing check" that implies.
	for _, reason := range []string{pmstages.ReasonCIWaitTimeout, pmstages.ReasonNoChecksCreated} {
		if IsBranchProtectionPunt(reason) {
			t.Errorf("IsBranchProtectionPunt(%q) = true, want false — a CI-wait outcome is not a human-needed block", reason)
		}
	}
}

// --- Auth failure from the CatPermission escalation gate (#4) ----------------

// TestEscalationGatePermissionRaisesAuthFailureCard pins the default
// single-identity trigger: no identityChecker is wired, and a permission
// failure in a stage's output still raises exactly one auth-failure card.
func TestEscalationGatePermissionRaisesAuthFailureCard(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"http 401":            "remote: HTTP 401: Bad credentials",
		"invalid auth method": "error: failed to push some refs: invalid auth method",
	}
	for name, tail := range cases {
		t.Run(name, func(t *testing.T) {
			s := newAttentionProducerRunScheduler(t)
			item := types.BoardItem{Repo: "octocat/acme", Number: 42}
			blocked, reason := s.permissionBlockedEscalation(item, "run-1", "stage failed", tail)
			if !blocked {
				t.Fatalf("permission tail %q did not block escalation", tail)
			}
			reqs := openRunRequests(t, s)
			if len(reqs) != 1 {
				t.Fatalf("got %d requests, want 1", len(reqs))
			}
			r := reqs[0]
			if r.IdempotencyKey != "auth-failure:octocat/acme#42" || r.Producer != "auth-preflight" {
				t.Errorf("key/producer = %q/%q", r.IdempotencyKey, r.Producer)
			}
			if r.Kind != attention.KindProvideInput || r.Severity != attention.SeverityBlockingRun {
				t.Errorf("kind/severity = %q/%q, want provide_input/blocking_run", r.Kind, r.Severity)
			}
			if r.FindOption("login-and-retry") == nil {
				t.Error("missing login-and-retry option")
			}
			if r.Context.Blocker != reason {
				t.Errorf("card blocker = %q, want classifier reason %q (never the raw tail)", r.Context.Blocker, reason)
			}
		})
	}
}

// TestEscalationGateInfraFailureRaisesNoAuthCard: a non-permission failure must
// not raise an auth card.
func TestEscalationGateInfraFailureRaisesNoAuthCard(t *testing.T) {
	t.Parallel()

	s := newAttentionProducerRunScheduler(t)
	item := types.BoardItem{Repo: "octocat/acme", Number: 42}
	if blocked, _ := s.permissionBlockedEscalation(item, "run-1", "dial tcp: connection refused"); blocked {
		t.Fatal("infra failure blocked escalation as a permission failure")
	}
	if reqs := openRunRequests(t, s); len(reqs) != 0 {
		t.Fatalf("got %d requests, want 0", len(reqs))
	}
}

// TestAuthFailureTriggersCoalesce: the identity preflight and the CatPermission
// gate share one idempotency key, so firing both leaves one open card.
func TestAuthFailureTriggersCoalesce(t *testing.T) {
	t.Parallel()

	s := newAttentionProducerRunScheduler(t)
	s.WithIdentityChecker(&fakeIdentityChecker{allowed: false, reason: "token expired"})
	item := types.BoardItem{Repo: "octocat/acme", Number: 42, ID: "I_42"}
	rt := state.NewRuntimeState(item.Repo, item.Number, item.ID, testRunID())
	if ok, _ := s.preflightIdentity(context.Background(), item, rt); ok {
		t.Fatal("identity preflight should block")
	}
	if blocked, _ := s.permissionBlockedEscalation(item, rt.RunID, "remote: HTTP 401: Bad credentials"); !blocked {
		t.Fatal("permission gate should block")
	}
	if reqs := openRunRequests(t, s); len(reqs) != 1 {
		t.Fatalf("got %d open requests, want 1 (coalesced)", len(reqs))
	}
}

// A parked stop raises no card by itself, and an operator has no other way to
// hear about a stage that never started (#2723). Both funnels leave one card.
func TestGatePluginMissingRaisesOneCard(t *testing.T) {
	t.Parallel()

	store := newAttentionStore(layouttest.Repo(t))
	s := &Scheduler{attention: store}
	detail := "stderr tail\nexit 1: [gate-plugin-missing] stopped before any work: system/init lists no nightgauge plugin\nmore tail"

	s.raiseGatePluginMissing("acme/repo", 2723, "run-1", "feature-dev", detail)
	RaiseGatePluginMissing(store, "acme/repo", 2723, "run-1", "feature-dev", detail)

	reqs, err := store.List(attention.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(reqs) != 1 {
		t.Fatalf("got %d cards, want 1", len(reqs))
	}
	card := reqs[0]
	if card.Producer != producerGatePluginMissing || card.Context.Blocker != TerminalKindGatePluginMissing {
		t.Errorf("card = %+v", card)
	}
	if !strings.Contains(card.Body, "system/init lists no nightgauge plugin") || !strings.Contains(card.Body, "clear-failures") {
		t.Errorf("body names neither the reading nor the release step: %q", card.Body)
	}
	if strings.Contains(card.Body, "stderr tail") {
		t.Errorf("body carries the stderr tail: %q", card.Body)
	}
	for _, o := range card.Options {
		if !attention.IsRegisteredVerb(o.Verb) {
			t.Errorf("option %s has unregistered verb %q", o.ID, o.Verb)
		}
	}
}

func TestGatePluginMissingParks(t *testing.T) {
	t.Parallel()

	if !TerminalKindParks(TerminalKindGatePluginMissing) {
		t.Error("a retry meets the same install, so the kind must park")
	}
	if TerminalKindRemediation(TerminalKindGatePluginMissing) == "" {
		t.Error("a parked kind must name the operator's next step")
	}
}

// A billing rejection parks (#3761); each funnel raises the card that carries
// the provider's message, and both leave one card.
func TestProviderBillingRaisesOneCardWithTheProviderMessage(t *testing.T) {
	t.Parallel()

	store := newAttentionStore(layouttest.Repo(t))
	s := &Scheduler{attention: store}
	detail := "stderr tail\nexit 1: [provider-billing] Credit balance is too low\nmore tail"

	s.raiseProviderBilling("acme/repo", 3761, "run-1", "feature-dev", detail)
	RaiseProviderBilling(store, "acme/repo", 3761, "run-1", "feature-dev", detail)

	reqs, err := store.List(attention.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(reqs) != 1 {
		t.Fatalf("got %d cards, want 1", len(reqs))
	}
	card := reqs[0]
	if card.Producer != producerProviderBilling || card.Context.Blocker != TerminalKindProviderBilling {
		t.Errorf("card = %+v", card)
	}
	if !strings.Contains(card.Body, "Credit balance is too low") || !strings.Contains(card.Body, "add credit") ||
		!strings.Contains(card.Body, "clear-failures") {
		t.Errorf("body lacks the provider message or the next step: %q", card.Body)
	}
	if strings.Contains(card.Body, "stderr tail") {
		t.Errorf("body carries the stderr tail: %q", card.Body)
	}
}

// The observed Go CLI reason classifies as provider_billing and parks (#3761).
func TestProviderBillingClassifiesAndParks(t *testing.T) {
	t.Parallel()

	raw := `exit 1: API Error: 400 {"type":"error","error":{"type":"billing_error","message":"Your credit balance is too low to access the Anthropic API."}}`
	if got := ResolveTerminalKind(false, "", false, raw); got != TerminalKindProviderBilling {
		t.Fatalf("ResolveTerminalKind = %q, want %q", got, TerminalKindProviderBilling)
	}
	if !TerminalKindParks(TerminalKindProviderBilling) {
		t.Error("a retry meets the same account, so the kind must park")
	}
	if HoldForTerminalKind(TerminalKindProviderBilling) != HoldOperatorResume {
		t.Error("a parked billing failure must hold for an operator")
	}
	if !strings.Contains(TerminalKindRemediation(TerminalKindProviderBilling), "credit") {
		t.Error("the remediation must name the billing fix")
	}
}

// TestProducerReviewCapNamesTheFindingsAndTheWorktree is AC 2 and AC 3.
func TestProducerReviewCapNamesTheFindingsAndTheWorktree(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	line := 12
	stored, err := json.Marshal(review.Outcome{Verdict: "catch", Fix: []review.Finding{
		{Pass: "correctness", File: "a.go", Line: &line, Claim: "nil deref on empty slice", Severity: "blocker"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := gateledger.Append(as.workspaceRoot, gateledger.Event{
		RunID: "r", Event: gateledger.EventReviewCap, Kind: gateledger.KindReview, Tree: "t3",
		Issue: 2865, Review: stored, Worktree: "/tmp/wt-2865",
	}); err != nil {
		t.Fatal(err)
	}

	as.raiseReviewCapReached("octocat/acme", 2865, "Capped", "text")
	reqs := openRequests(t, as)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if !strings.Contains(r.Title, "Review cap") || r.Context.Blocker != TerminalKindReviewCapReached {
		t.Errorf("the card must name the cap: title=%q blocker=%q", r.Title, r.Context.Blocker)
	}
	for _, want := range []string{"a.go:12", "nil deref on empty slice", "/tmp/wt-2865", "no longer exists"} {
		if !strings.Contains(r.Body, want) {
			t.Errorf("body lacks %q:\n%s", want, r.Body)
		}
	}
	if strings.Contains(r.Title+r.Body, "unclassified") {
		t.Errorf("the card reads unclassified:\n%s", r.Body)
	}
	assertSteerSet(t, r)
	if r.Options[0].Verb != attention.VerbAutonomousClearIssueFailures {
		t.Errorf("first option verb = %q", r.Options[0].Verb)
	}
	if then, _ := r.Options[0].Args["then"].(string); strings.Contains(then, "resume") {
		t.Errorf("nothing is paused, so the release must not resume: %q", then)
	}
}

// TestProducerReviewCapEscapesFindingText: reviewer text renders literally, so
// a finding cannot add links or emphasis to the card (#2875). Paths render as
// code spans, where Markdown is inert, so they stay exact (#3129).
func TestProducerReviewCapEscapesFindingText(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	stored, err := json.Marshal(review.Outcome{Verdict: "catch", Fix: []review.Finding{
		{Pass: "security", File: "x[y](z).go", Claim: "see [here](http://evil) **now**", Severity: "major"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := gateledger.Append(as.workspaceRoot, gateledger.Event{
		RunID: "r", Event: gateledger.EventReviewCap, Kind: gateledger.KindReview, Tree: "t4",
		Issue: 2875, Review: stored, Worktree: "/tmp/<wt>",
	}); err != nil {
		t.Fatal(err)
	}
	as.raiseReviewCapReached("octocat/acme", 2875, "Capped", "text")
	reqs := openRequests(t, as)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	body := reqs[0].Body
	for _, want := range []string{"`x[y](z).go`", `see \[here\](http\://evil) \*\*now\*\*`, "`/tmp/<wt>`"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	for _, raw := range []string{"[here](http://evil)", "**now**"} {
		if strings.Contains(body, raw) {
			t.Errorf("body carries raw markdown %q:\n%s", raw, body)
		}
	}
}

// TestProducerReviewCapFallsBackToTheFailureText: a missing record still names
// the cap.
func TestProducerReviewCapFallsBackToTheFailureText(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.raiseReviewCapReached("octocat/acme", 2865, "Capped", "[review-cap-reached] stopped")
	reqs := openRequests(t, as)
	if len(reqs) != 1 || !strings.Contains(reqs[0].Body, attention.EscapeMarkdown("[review-cap-reached] stopped")) {
		t.Fatalf("no fallback card: %+v", reqs)
	}
}

// TestReviewCapCardRetractsOnRelease covers a release from the CLI, which never
// touches the card.
func TestReviewCapCardRetractsOnRelease(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.state.Failed = []FailedItem{{Repo: "octocat/acme", Number: 2865, Kind: TerminalKindReviewCapReached}}
	as.raiseReviewCapReached("octocat/acme", 2865, "Capped", "text")
	if len(openRequests(t, as)) != 1 {
		t.Fatal("card not raised")
	}
	if cleared, _ := as.ClearIssueFailures("octocat/acme#2865"); cleared != 1 {
		t.Fatalf("cleared %d, want 1", cleared)
	}
	as.drainBackground()
	if reqs := openRequests(t, as); len(reqs) != 0 {
		t.Fatalf("the card outlived the release: %+v", reqs)
	}
}

// TestReviewCapOnAnUnchangedTreeFillsTheCard drives the real path (#2876): three
// catches, a consult of the third tree, then the card.
func TestReviewCapOnAnUnchangedTreeFillsTheCard(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	root := as.workspaceRoot
	dir, err := layout.PipelineStateDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	findings := filepath.Join(t.TempDir(), "findings.json")
	body := `{"schema":1,"findings":[{"pass":"correctness","file":"a.go","line":12,` +
		`"claim":"nil deref on empty slice","severity":"blocker","fix":"guard it"}]}`
	if err := os.WriteFile(findings, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	s := review.Session{Root: root, Issue: 2876, PipelineRun: "run", Now: time.Unix(1000, 0)}
	for _, tree := range []string{"t0", "t1", "t2"} {
		s.Tree = tree
		if _, err := review.Record(context.Background(), s, tree, findings, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	s.Tree = "t2"
	if p, err := review.Consult(s); err != nil || !p.CapReached {
		t.Fatalf("the unchanged tree must cap: %+v, %v", p, err)
	}

	as.raiseReviewCapReached("octocat/acme", 2876, "Capped", "text")
	reqs := openRequests(t, as)
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	for _, want := range []string{"`a.go:12`", "nil deref on empty slice", "`" + root + "`"} {
		if !strings.Contains(reqs[0].Body, want) {
			t.Errorf("body lacks %q:\n%s", want, reqs[0].Body)
		}
	}
	if strings.Contains(reqs[0].Body, "No review record was found") {
		t.Errorf("the card fell back:\n%s", reqs[0].Body)
	}
}

// TestReviewCapAfterReleaseRaisesANewCard: a later cap after an operator resolution must not match the
// released card's fingerprint (#2876).
func TestReviewCapAfterReleaseRaisesANewCard(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	appendCap := func(runID string) {
		stored, err := json.Marshal(review.Outcome{Verdict: "catch", Fix: []review.Finding{}})
		if err != nil {
			t.Fatal(err)
		}
		if err := gateledger.Append(as.workspaceRoot, gateledger.Event{
			RunID: runID, Event: gateledger.EventReviewCap, Kind: gateledger.KindReview, Tree: "t2",
			Issue: 2865, Review: stored, Worktree: "/tmp/wt",
		}); err != nil {
			t.Fatal(err)
		}
	}
	appendCap("review-2865-1")
	as.raiseReviewCapReached("octocat/acme", 2865, "Capped", "text")
	first := openRequests(t, as)
	if len(first) != 1 {
		t.Fatalf("first cap raised %d cards, want 1", len(first))
	}
	if _, err := as.attention.Resolve(
		context.Background(), first[0].ID, "park", "operator", "", "", nil,
	); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	appendCap("review-2865-2")
	as.raiseReviewCapReached("octocat/acme", 2865, "Capped", "text")
	if reqs := openRequests(t, as); len(reqs) != 1 {
		t.Fatalf("the second cap must raise one card, got %d", len(reqs))
	}
}

// A path renders as a code span, verbatim, whatever Markdown punctuation it holds (#3129).
func TestReviewCapRecordRendersPathsAsCodeSpans(t *testing.T) {
	t.Parallel()

	line := 7
	rec := &review.CapRecord{
		Worktree: "/tmp/a_b/*c*/d`e",
		Outcome: review.Outcome{Fix: []review.Finding{{
			Pass: "correctness", Severity: "high", File: "x_y/*z*.go", Line: &line, Claim: "bad_thing",
		}}},
	}
	var b strings.Builder
	writeReviewCapRecord(&b, rec, reviewCapLocation{Worktree: rec.Worktree, Base: "origin/main"})
	body := b.String()
	for _, want := range []string{
		"The run's worktree ``/tmp/a_b/*c*/d`e`` no longer exists, so the work is not there.",
		"- high correctness, `x_y/*z*.go:7`: bad\\_thing\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
}

// TestBuildPrMergeParkedBlock pins the parked-PR card's identity (#3339).
func TestBuildPrMergeParkedBlock(t *testing.T) {
	t.Parallel()

	const reason = "merge-queue-failed: merge-group code failure: job \"test\""
	req := BuildPrMergeParkedBlock("octocat/acme", 42, 99, "run-1", reason)
	if req.IdempotencyKey != "pr-merge-parked:octocat/acme#42" || req.Producer != ProducerPrMergeParked {
		t.Errorf("key = %q", req.IdempotencyKey)
	}
	if req.IdempotencyKey == BuildBranchProtectionBlock("octocat/acme", 42, 99, "run-1", reason).IdempotencyKey {
		t.Error("parked card must not share the branch-protection key")
	}
	if req.Kind != attention.KindUnblock || req.Severity != attention.SeverityBlockingRun {
		t.Errorf("kind/severity = %s/%s", req.Kind, req.Severity)
	}
	if req.Context.Issue != 42 || req.Context.PR != 99 || req.Context.Blocker != reason || req.Context.Stage != "pr-merge" {
		t.Errorf("context = %+v", req.Context)
	}
	if !strings.Contains(req.Title, "#42") || !strings.Contains(req.Title, "PR #99") || !strings.Contains(req.Body, reason) {
		t.Errorf("title/body = %q / %q", req.Title, req.Body)
	}
	if len(req.Options) == 0 || req.Options[0].Verb != attention.VerbAutonomousClearIssueFailures {
		t.Errorf("options = %+v", req.Options)
	}
}

// #3487: a partial re-run's no-op card lists every open criterion and offers
// the close; expiry and every other no-op stay ack-only.

const cardFingerprint = "sha256:scoped"

// seedPartialRerun leaves on disk what a partial re-run of #7 does.
func seedPartialRerun(t *testing.T, root string, rec PartialDeliveryFile) {
	t.Helper()
	rec.CriteriaFingerprint = cardFingerprint
	if err := WritePartialDeliveryContext(root, 7, rec); err != nil {
		t.Fatal(err)
	}
}

func onlyNoOpCard(t *testing.T, as *AutonomousScheduler) attention.DecisionRequest {
	t.Helper()
	reqs := openRequests(t, as)
	if len(reqs) != 1 {
		t.Fatalf("open cards = %d, want 1", len(reqs))
	}
	if ack := reqs[0].FindOption("ack"); ack == nil || ack.Verb != attention.VerbNoop || reqs[0].DefaultAction != "ack" {
		t.Fatalf("ack must stay the noop default: %+v", reqs[0])
	}
	return reqs[0]
}

func closeArgs(t *testing.T, req attention.DecisionRequest) (pr int, fingerprint string, open []attention.RemainderCriterion) {
	t.Helper()
	opt := req.FindOption("close")
	if opt == nil || opt.Verb != attention.VerbIssueCloseRemainder || opt.Label != closeRemainderLabel {
		t.Fatalf("close option = %+v", opt)
	}
	raw, err := json.Marshal(opt.Args)
	if err != nil {
		t.Fatal(err)
	}
	var args struct {
		PR          int                            `json:"pr"`
		Fingerprint string                         `json:"remainder_fingerprint"`
		Criteria    []attention.RemainderCriterion `json:"criteria"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		t.Fatal(err)
	}
	return args.PR, args.Fingerprint, args.Criteria
}

type acceptingCloser int

func (c *acceptingCloser) CloseRemainder(context.Context, string, int, int, string, []attention.RemainderCriterion) error {
	*c++
	return nil
}

func bookedNoOpDetail() string {
	return decidePartialNoOp(7, &state.PartialRerun{PR: 5, Criteria: []string{"A"}}, operatorRevision{}, "", false,
		RemainderVerdict{Criteria: []CriterionVerdict{{Text: "capped list", Evidence: "undecidable"}}}).Detail
}

// #3487: every partial booking's card offers close on the structured kind,
// whatever its text. The same text without the kind, as an older build sends
// it, gets the ack-only card.
func TestNotPipelineActionableCard_OffersCloseOnTheBooking(t *testing.T) {
	t.Parallel()

	scope := &state.PartialRerun{PR: 5, Criteria: []string{"A"}}
	booked := bookedNoOpDetail()
	for name, detail := range map[string]string{
		"book":                   booked,
		"dispute":                decidePartialNoOp(7, scope, operatorRevision{}, "step 2", false, RemainderVerdict{}).Detail,
		"close failed":           PartialCloseFailedDetail(7, 5, fmt.Errorf("forge down")),
		"no diff after dev":      pmstages.PartialRerunNoDiffDetail(7, 5, "feat/7-x", "main", 1),
		"no diff after validate": pmstages.NoDiffBeforePRCreateDetail(7, "feat/7-x", "main", 1),
		"no diff at pr-create":   pmstages.NoDiffTerminalDetail(7, "feat/7-x", "main", false, 1),
		"extension book": "[not-pipeline-actionable] feature-dev: partial-delivery re-run of #7 wrote no changes, " +
			"so the run ends as a no-op, not a failure; the remaining criteria stay open on the issue [#3163] — gate",
		"extension no diff": "[not-pipeline-actionable] pr-create: the feature branch has no diff against its " +
			"base, so there is nothing to open a PR for; #7 waits in Backlog for a human [#3012]",
		"wrapped":                 "stage feature-dev failed: " + booked,
		"no marker":               "nothing was left to build",
		"quotes another kind":     booked + " handles [merge-conflict]",
		"quotes a usage-cap kind": booked + " retries when overloaded",
	} {
		// Text that quotes another kind classifies as that kind, so only the
		// others reach the card at all without the booking.
		if strings.Contains(detail, "[not-pipeline-actionable]") && !strings.HasPrefix(name, "quotes") {
			t.Run(name+"/text only", func(t *testing.T) {
				t.Parallel()
				as := newAttentionProducerScheduler(t)
				seedPartialRerun(t, as.workspaceRoot, PartialDeliveryFile{PR: 5, Criteria: []string{"A"}})
				addRunning(as, "o/r", 7, "re-run")
				as.NotifyComplete("o/r", 7, false, false, "", detail)
				as.drainBackground()
				if card := onlyNoOpCard(t, as); card.FindOption("close") != nil {
					t.Errorf("text alone offered a close: %+v", card.Options)
				}
			})
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			as := newAttentionProducerScheduler(t)
			seedPartialRerun(t, as.workspaceRoot, PartialDeliveryFile{PR: 5, Criteria: []string{"A"}})
			addRunning(as, "o/r", 7, "re-run")
			as.NotifyComplete("o/r", 7, false, false, TerminalKindNotPipelineActionable, detail)
			as.drainBackground()
			card := onlyNoOpCard(t, as)
			if !strings.Contains(card.Body, "autonomous clear-failures") {
				t.Errorf("body omits the hold's release step: %q", card.Body)
			}
			wantFingerprint, err := RemainderFingerprint(PartialDeliveryFile{PR: 5, Criteria: []string{"A"}, CriteriaFingerprint: cardFingerprint})
			if err != nil {
				t.Fatal(err)
			}
			if pr, fingerprint, open := closeArgs(t, card); pr != 5 || fingerprint != wantFingerprint || len(open) != 1 || open[0].Text != "A" {
				t.Errorf("args = %d %q %+v", pr, fingerprint, open)
			}
			// The verb decodes these args strictly: the stored card must pass it.
			var got acceptingCloser
			if err := attention.ExecuteCloseRemainder(attention.WithResolver(context.Background(), "jane"),
				&got, &card, *card.FindOption("close"), []string{"o/r"}); err != nil || got != 1 {
				t.Errorf("the verb refuses the producer's card: %v", err)
			}
		})
	}
}

func TestNotPipelineActionableCard_OtherEndingsStayAckOnly(t *testing.T) {
	t.Parallel()

	booked := bookedNoOpDetail()
	rec := PartialDeliveryFile{PR: 5, Criteria: []string{"still open"}}
	write := func(t *testing.T, root, stage, body string) {
		t.Helper()
		path, err := stagecontext.ContextPath(root, 7, stage)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, detail string
		booked       bool // the structured flag
		setup        func(t *testing.T, as *AutonomousScheduler)
	}{
		{name: "publication boundary", detail: "[not-pipeline-actionable] publication-boundary verdict " + strings.Repeat("d", attentionBlockerMaxBytes)},
		{name: "empty plan", detail: "[not-pipeline-actionable] plan lists no files to create or modify"},
		{name: "booking text without the booking", detail: booked},
		{name: "another ending quoting a stop", detail: "[not-pipeline-actionable] publication-boundary: the issue quotes " + booked},
		{name: "no-diff text without the booking", detail: pmstages.NoDiffBeforePRCreateDetail(7, "feat/7-x", "main", 1)},
		{name: "no record", booked: true, detail: booked, setup: func(t *testing.T, as *AutonomousScheduler) {
			if err := RemovePartialDeliveryContext(as.workspaceRoot, 7); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "no diff without a record", booked: true, detail: pmstages.NoDiffBeforePRCreateDetail(7, "feat/7-x", "main", 1), setup: func(t *testing.T, as *AutonomousScheduler) {
			if err := RemovePartialDeliveryContext(as.workspaceRoot, 7); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "corrupt record", booked: true, detail: booked, setup: func(t *testing.T, as *AutonomousScheduler) {
			write(t, as.workspaceRoot, partialDeliveryContextType, "{")
		}},
		{name: "no PR", booked: true, detail: booked, setup: func(t *testing.T, as *AutonomousScheduler) {
			seedPartialRerun(t, as.workspaceRoot, PartialDeliveryFile{Criteria: []string{"still open"}})
		}},
		{name: "no criteria", booked: true, detail: booked, setup: func(t *testing.T, as *AutonomousScheduler) {
			seedPartialRerun(t, as.workspaceRoot, PartialDeliveryFile{PR: 5})
		}},
		{name: "no fingerprint", booked: true, detail: booked, setup: func(t *testing.T, as *AutonomousScheduler) {
			// A report another read wrote must not stand in for the record's own.
			write(t, as.workspaceRoot, "ac-reconcile", `{"ac_fingerprint":"sha256:later"}`)
			if err := WritePartialDeliveryContext(as.workspaceRoot, 7, rec); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "no root", booked: true, detail: booked, setup: func(_ *testing.T, as *AutonomousScheduler) {
			as.workspaceRoot = ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			as := newAttentionProducerScheduler(t)
			seedPartialRerun(t, as.workspaceRoot, rec)
			if tc.setup != nil {
				tc.setup(t, as)
			}
			as.raiseNotPipelineActionable("o/r", 7, "title", tc.detail, tc.booked)
			req := onlyNoOpCard(t, as)
			if len(req.Options) != 1 || req.Context.PR != 0 || req.Context.Blocker != tc.detail ||
				!strings.HasPrefix(req.Body, attention.EscapeMarkdown(tc.detail)+"\n\nThe issue is parked in Backlog") || strings.Contains(req.Body, "still open") {
				t.Errorf("card = %+v, want the ack-only card of any other ending", req)
			}
		})
	}
}

func TestNotPipelineActionableCard_OpenRemainder(t *testing.T) {
	t.Parallel()

	booked := bookedNoOpDetail()
	if reason, listed, ok := strings.Cut(booked, unmetDetailSeparator); !ok || reason == "" || !strings.Contains(listed, "capped list") {
		t.Fatalf("unmetDetailSeparator no longer matches decidePartialNoOp: %q", booked)
	}

	t.Run("partial, then re-raised", func(t *testing.T) {
		t.Parallel()
		as := newAttentionProducerScheduler(t)
		var criteria []string
		for i := range 7 {
			criteria = append(criteria, fmt.Sprintf("criterion-%d is handled", i))
		}
		seedPartialRerun(t, as.workspaceRoot, PartialDeliveryFile{PR: 5, Criteria: criteria})
		as.raiseNotPipelineActionable("o/r", 7, "title", booked, true)
		req := onlyNoOpCard(t, as)
		_, _, open := closeArgs(t, req)
		if len(open) != len(criteria) {
			t.Fatalf("args carry %d criteria, want %d", len(open), len(criteria))
		}
		const evidence = "undecidable: the partial PR's merge commit is unknown"
		for i, c := range criteria {
			if !strings.Contains(req.Body, "- "+c+" — "+evidence+"\n") || open[i].Text != c || open[i].Evidence != evidence {
				t.Errorf("card lacks %q with its evidence:\n%s", c, req.Body)
			}
		}
		if req.Context.PR != 5 || strings.Contains(req.Body, "capped list") {
			t.Errorf("card = %+v", req)
		}

		seedPartialRerun(t, as.workspaceRoot, PartialDeliveryFile{PR: 9, Criteria: []string{"the later criterion"}})
		as.raiseNotPipelineActionable("o/r", 7, "title", booked, true)
		req = onlyNoOpCard(t, as)
		if pr, _, open := closeArgs(t, req); pr != 9 || req.Context.PR != 9 || len(open) != 1 || open[0].Text != "the later criterion" {
			t.Errorf("re-raise kept the previous run's card: %+v", req)
		}

		if err := RemovePartialDeliveryContext(as.workspaceRoot, 7); err != nil {
			t.Fatal(err)
		}
		as.raiseNotPipelineActionable("o/r", 7, "title", "unscoped run", false)
		if req = onlyNoOpCard(t, as); req.FindOption("close") != nil || !strings.Contains(req.Body, "unscoped run") {
			t.Errorf("an unscoped run kept a stale close: %+v", req)
		}
	})

	t.Run("only the unmet", func(t *testing.T) {
		t.Parallel()
		as := newAttentionProducerScheduler(t)
		dir, merge := mergedPartialRepo(t, false)
		as.workspaceRoot = dir
		const unmet = "Add `matchHeader` to `scan/scan.go`"
		seedPartialRerun(t, dir, PartialDeliveryFile{PR: 5, Criteria: []string{closeCrit, unmet}, MergeSHA: merge})
		as.raiseNotPipelineActionable("o/r", 7, "title", booked, true)
		if _, _, open := closeArgs(t, onlyNoOpCard(t, as)); len(open) != 1 || open[0].Text != unmet {
			t.Errorf("open = %+v, want only the unmet criterion", open)
		}
	})

	t.Run("met but the close failed", func(t *testing.T) {
		t.Parallel()
		as := newAttentionProducerScheduler(t)
		dir, merge := mergedPartialRepo(t, false)
		as.workspaceRoot = dir
		seedPartialRerun(t, dir, PartialDeliveryFile{PR: 5, Criteria: []string{closeCrit}, MergeSHA: merge})
		as.raiseNotPipelineActionable("o/r", 7, "title", PartialCloseFailedDetail(7, 5, fmt.Errorf("forge down")), true)
		req := onlyNoOpCard(t, as)
		if _, _, open := closeArgs(t, req); len(open) != 1 || open[0].Text != closeCrit || !strings.Contains(req.Body, "forge down") {
			t.Errorf("card = %+v", req)
		}
	})

	// The evidence is mirrored and, on a close, published: a checkout path
	// names the OS account.
	t.Run("evidence carries no local path", func(t *testing.T) {
		t.Parallel()
		as := newAttentionProducerScheduler(t)
		root, sha := as.workspaceRoot, strings.Repeat("a", 40)
		v := JudgeRemainder(context.Background(), root, sha, []string{"A"})
		if !strings.Contains(v.Criteria[0].Evidence, root) {
			t.Fatalf("precondition: the judge's evidence names no path: %+v", v)
		}
		detail := decidePartialNoOp(7, &state.PartialRerun{PR: 5, Criteria: []string{"A"}}, operatorRevision{}, "", false, v).Detail
		if !strings.Contains(detail, root) {
			t.Fatalf("precondition: the booked detail names no path: %q", detail)
		}
		seedPartialRerun(t, root, PartialDeliveryFile{PR: 5, Criteria: []string{"A"}, MergeSHA: sha})
		as.raiseNotPipelineActionable("o/r", 7, "title", detail, true)
		req := onlyNoOpCard(t, as)
		_, _, open := closeArgs(t, req)
		if strings.Contains(req.Body, root) || strings.Contains(req.Context.Blocker, root) || open[0].Evidence != "undecidable: the merged diff could not be read" {
			t.Errorf("evidence = %q, body:\n%s", open[0].Evidence, req.Body)
		}
		if got := cardEvidence("/home/jane/app", "could not search: chdir /home/jane/app: gone"); strings.Contains(got, "jane") {
			t.Errorf("evidence = %q", got)
		}
	})

	for _, n := range []int{40, 1500} {
		t.Run(fmt.Sprintf("%d long criteria fit the mirror", n), func(t *testing.T) {
			t.Parallel()
			as := newAttentionProducerScheduler(t)
			var criteria []string
			for i := range n {
				criteria = append(criteria, fmt.Sprintf("criterion-%d %s", i, strings.Repeat("é", 300)))
			}
			seedPartialRerun(t, as.workspaceRoot, PartialDeliveryFile{PR: 5, Criteria: criteria})
			as.raiseNotPipelineActionable("o/r", 7, "title", booked+strings.Repeat("é", 5000), true)
			req := onlyNoOpCard(t, as)
			if len(req.Body) > attentionBodyMaxBytes || len(req.Context.Blocker) > attentionBlockerMaxBytes {
				t.Fatalf("body %d blocker %d bytes", len(req.Body), len(req.Context.Blocker))
			}
			if !utf8.ValidString(req.Body) || !utf8.ValidString(req.Context.Blocker) {
				t.Error("clipped inside a rune")
			}
			if !strings.Contains(req.Body, "choose close") {
				t.Error("the way forward was clipped")
			}
			if _, _, open := closeArgs(t, req); len(open) != n {
				t.Errorf("args carry %d criteria, want %d", len(open), n)
			}
			if n > 40 {
				return // too many to show; the args hold them
			}
			for i := range criteria {
				if !strings.Contains(req.Body, fmt.Sprintf("- criterion-%d ", i)) {
					t.Errorf("criterion %d was dropped", i)
				}
			}
			if !strings.Contains(req.Body, "undecidable") {
				t.Error("the evidence was dropped")
			}
		})
	}
}

func TestClipBytes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		n    int
		want string
	}{
		{"abc", 3, "abc"}, {"abcdef", 5, "ab…"}, {"ééé", 5, "é…"}, {"ééé", 4, "…"},
		{"abcd", 3, ""}, {"abcd", 0, ""}, {"abcd", -2, ""}, {"", 0, ""},
	} {
		if got := clipBytes(tc.in, tc.n); got != tc.want {
			t.Errorf("clipBytes(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
		}
	}
}

// TestReviewCapCardNamesTheCapTheRunReached: the card names the cap stored with
// the record, and without a record the cap the workspace config sets (#3683).
func TestReviewCapCardNamesTheCapTheRunReached(t *testing.T) {
	t.Parallel()

	t.Run("from the record", func(t *testing.T) {
		t.Parallel()
		as := newAttentionProducerScheduler(t)
		stored, err := json.Marshal(review.Outcome{Verdict: "catch", Fix: []review.Finding{}, Rounds: 4})
		if err != nil {
			t.Fatal(err)
		}
		if err := gateledger.Append(as.workspaceRoot, gateledger.Event{
			RunID: "review-3683-1", Event: gateledger.EventReviewCap, Kind: gateledger.KindReview,
			Tree: "t3", Issue: 3683, Review: stored, Worktree: "/tmp/wt",
		}); err != nil {
			t.Fatal(err)
		}
		as.raiseReviewCapReached("octocat/acme", 3683, "Capped", "text")
		reqs := openRequests(t, as)
		if len(reqs) != 1 || !strings.Contains(reqs[0].Body, "cap of 4 rounds") {
			t.Fatalf("the card must name the stored cap: %+v", reqs)
		}
	})
	t.Run("from the config", func(t *testing.T) {
		t.Parallel()
		as := newAttentionProducerScheduler(t)
		dir := filepath.Join(as.workspaceRoot, ".nightgauge")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := "owner: o\nproject:\n  number: 1\nreview:\n  max_rounds: 2\n"
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		as.raiseReviewCapReached("octocat/acme", 3683, "Capped", "[review-cap-reached] stopped")
		reqs := openRequests(t, as)
		if len(reqs) != 1 || !strings.Contains(reqs[0].Body, "cap of 2 rounds") {
			t.Fatalf("the card must name the configured cap: %+v", reqs)
		}
	})
}

// TestResumeNoOpAfterReleaseRaisesANewCard: a later no-op after an operator
// resolution must not match the released card's fingerprint (#3076).
func TestResumeNoOpAfterReleaseRaisesANewCard(t *testing.T) {
	t.Parallel()

	as := newAttentionProducerScheduler(t)
	as.raiseResumeNoOp("octocat/acme", 51, "No-op")
	first := openRequests(t, as)
	if len(first) != 1 {
		t.Fatalf("first no-op raised %d cards, want 1", len(first))
	}
	if _, err := as.attention.Resolve(
		context.Background(), first[0].ID, "park", "operator", "", "", nil,
	); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	as.raiseResumeNoOp("octocat/acme", 51, "No-op")
	if reqs := openRequests(t, as); len(reqs) != 1 {
		t.Fatalf("the second no-op must raise one card, got %d", len(reqs))
	}
}

// #3979: a base failure parks with a card that says the PR needs no change and
// offers a primary retry-merge, not "Retry after fix".
func TestBuildPrMergeParkedBlock_BaseFailure(t *testing.T) {
	t.Parallel()

	v := pmstages.MergeGroupVerdict{Class: pmstages.MergeGroupCode, Job: "Go build & test", Step: "Test"}
	reason := pmstages.MergeQueueBaseFailureReason(v, pmstages.OtherRunFailure{RunID: 7, URL: "https://github.com/o/r/actions/runs/7", Event: "push"})
	req := BuildPrMergeParkedBlock("octocat/acme", 42, 99, "run-1", reason)
	if req.IdempotencyKey != "pr-merge-parked:octocat/acme#42" || req.Producer != ProducerPrMergeParked || !req.Standing {
		t.Errorf("key/producer/standing = %q/%q/%v", req.IdempotencyKey, req.Producer, req.Standing)
	}
	if !strings.Contains(req.Title, "base failure") || !strings.Contains(req.Title, "the PR needs no change") || !strings.Contains(req.Title, "PR #99") {
		t.Errorf("title = %q", req.Title)
	}
	if !strings.Contains(req.Body, "the PR needs no change") || !strings.Contains(req.Body, "Re-enqueue once the base is green") ||
		strings.Contains(req.Body, "Fix the PR") {
		t.Errorf("body = %q", req.Body)
	}
	if len(req.Options) == 0 {
		t.Fatal("no options")
	}
	primary := req.Options[0]
	if primary.ID != "retry-merge" || primary.Style != attention.StylePrimary || primary.Verb != attention.VerbAutonomousClearIssueFailures ||
		primary.Args["key"] != "octocat/acme#42" || primary.Args["then"] != "autonomous.rescan" {
		t.Errorf("primary option = %+v", primary)
	}
	for _, o := range req.Options {
		if o.ID == "retry-after-fix" {
			t.Errorf("base card offers %q, which asks for a fix the PR does not need", o.ID)
		}
	}
}

// #4288: a code failure whose job is named after the base-failure token gets
// the ordinary parked card, not the retry-merge base card.
func TestBuildPrMergeParkedBlock_ForgedBaseTokenInJobName(t *testing.T) {
	t.Parallel()

	v := pmstages.MergeGroupVerdict{Class: pmstages.MergeGroupCode, Job: pmstages.ReasonMergeQueueBaseFailure, Step: "Test"}
	req := BuildPrMergeParkedBlock("octocat/acme", 42, 99, "run-1", "pr-merge refused: "+pmstages.MergeQueueCodeFailureReason(v))
	if strings.Contains(req.Title, "base failure") || len(req.Options) == 0 || req.Options[0].ID != "retry-after-fix" {
		t.Errorf("forged base token routed to the base card: title=%q options=%+v", req.Title, req.Options)
	}
}
