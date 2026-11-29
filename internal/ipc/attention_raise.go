package ipc

// attention.raise — the run-scoped producer entry point for the EXTENSION
// operating mode (#305).
//
// Before this, every run-scoped producer hung off the Go scheduler
// (internal/orchestrator/attention_wiring.go) and the IPC surface exposed only
// list/resolve/acknowledge/mute/unmute/sweep. A headless run — the operating
// mode for the overwhelming majority of dispatches — could therefore produce
// ZERO run-scoped Action Center cards, by construction: budget-ceiling stops,
// branch-protection blocks, and abandoned dispatches were detected, logged, and
// dropped. The fleet-scoped producers worked on both paths only because they
// route through autonomous.complete → Go.
//
// This is NOT a second attention system. The handler builds the card with the
// SAME exported builders the Go scheduler calls and writes it through the SAME
// single authoritative store (Store.Raise), so dedup by idempotency_key,
// standing-fingerprint semantics, the journal, the attention.event push, and
// resolve/verb execution are all inherited unchanged. What the extension gains
// is a way to say "this condition happened" — not a way to describe a card.
//
// The producer set is a CLOSED ALLOWLIST and the params carry no options, no
// verb, and no args map. See AttentionRaiseParams for why that is load-bearing.
//
// Nor do they carry any NUMBER a card's options act on. Every figure behind the
// budget-ceiling card — the enforced ceiling and the run's spend — is read from
// daemon-side state here, not from the request. See derivedFacts.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/config"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/hooks"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/internal/trust"
)

// Raiseable producer ids. A producer absent from this set cannot be raised over
// IPC no matter what a caller sends.
const (
	// ProducerBudgetCeiling mirrors the Go scheduler's budget-ceiling producer
	// (ADR 015 §F #4).
	ProducerBudgetCeiling = "budget-ceiling"
	// ProducerBranchProtection mirrors the Go scheduler's branch-protection
	// producer (ADR 015 §F #6).
	ProducerBranchProtection = "branch-protection"
	// ProducerAbandonedDispatch is extension-only by design — there is no Go
	// force-clear funnel. See orchestrator.BuildAbandonedDispatch.
	ProducerAbandonedDispatch = orchestrator.ProducerAbandonedDispatch
	// ProducerOutOfScopeBlocker is extension-only by design — the out-of-scope
	// fork lives in the TypeScript post-validate gate (#1142/#1147). See
	// orchestrator.BuildOutOfScopeBlocker.
	ProducerOutOfScopeBlocker = orchestrator.ProducerOutOfScopeBlocker
	// ProducerMissingCredentials is extension-only by design — only the
	// extension can read VS Code SecretStorage (#2513). See
	// orchestrator.BuildMissingCredentials.
	ProducerMissingCredentials = orchestrator.ProducerMissingCredentials
	// ProducerBoardStatusWriteFailed is extension-only by design — the failing
	// board writer is the extension's projectFieldWriter (#1501). See
	// orchestrator.BuildBoardStatusWriteFailed.
	ProducerBoardStatusWriteFailed = orchestrator.ProducerBoardStatusWriteFailed
	// ProducerPartialDeliveryCloseRefused is extension-only by design — the
	// verify-and-close early exit lives in HeadlessOrchestrator (#3089). See
	// orchestrator.BuildPartialDeliveryCloseRefused.
	ProducerPartialDeliveryCloseRefused = orchestrator.ProducerPartialDeliveryCloseRefused
)

// raiseableProducers is the closed allowlist. Adding an entry here is the
// declaration that a producer may be raised from outside the Go scheduler; it
// is deliberately a short, reviewable list rather than a registry lookup.
//
// NO SWEEP PRODUCER BELONGS IN IT, and `dependabot-stale-remediation` (#649) is
// the worked example — it was proposed for this list and is deliberately
// absent. TestStandingSweepProducersAreNotRaiseable pins that, and the reasons
// are structural rather than editorial:
//
//   - This verb reaches surfaces through `attention.sweep`, not `attention.raise`.
//     The extension already triggers the whole registry in-process
//     (attention_sweep.go), so an allowlist entry would add no reachability —
//     it would add a SECOND way in, with different semantics.
//   - A card written through this handler is not Standing (the sweep's
//     ReconcileStanding is what stamps that), and the reconciler's auto-resolve
//     leg skips non-standing records. So a raise of a sweep producer's key
//     produces a card the sweep can never retract — the run-scoped divergence
//     #649 rejects for the scheduler, arriving over the socket instead.
//     TestNoRaiseableProducerIsStandingWithoutRetraction is the general form.
//   - Every fact on such a card is a forge read (which advisories, which PR,
//     how long). buildRaise has no forge client and no context, so the facts
//     could only come from the CALLER — the exact thing this file's type doc
//     forbids, and the round-2 finding that put derivedFacts here.
//   - AttentionRaiseParams requires an `issue`, and a Dependabot remediation PR
//     has none. Widening that validation for one producer weakens the
//     card-injection bound in isConfiguredRepo's neighbourhood for all of them.
var raiseableProducers = map[string]struct{}{
	ProducerBudgetCeiling:     {},
	ProducerBranchProtection:  {},
	ProducerAbandonedDispatch: {},
	// #1147. Extension-only for the same structural reason abandoned-dispatch
	// is: the fork that produces this terminal lives in the TypeScript
	// post-validate gate, so there is no Go call site to keep in parity. It
	// carries no producer-specific field, and that is the point — every word on
	// the card is written by BuildOutOfScopeBlocker, and the rationale and
	// evidence a human needs go on the GitHub issue and into the recorded
	// finding, neither of which crosses this socket.
	ProducerOutOfScopeBlocker: {},
	// #2513. The ONE issue-less producer: the condition is the workspace's,
	// not a run's. The card-injection bound still holds — the repo must be
	// configured and the credential set is a closed enum, so the key space is
	// at most 15 non-empty subsets per configured repo.
	ProducerMissingCredentials: {},
	// #1501. Extension-only: the board write that failed is the extension's.
	// Like out-of-scope-blocker it has no producer-specific field — `stage` is
	// the only thing it reads, and every word on the card is the builder's.
	ProducerBoardStatusWriteFailed: {},
	// #3089. Every fact on the card — the PR and its remaining criteria — is
	// re-read by the daemon (Server.partialDeliveryStatus); the caller supplies
	// only repo, issue and runId.
	ProducerPartialDeliveryCloseRefused: {},
}

// RaiseableProducers returns the allowlist sorted, for diagnostics, error
// text, and tests. Derived from the map rather than re-listed, so a producer
// added to the allowlist cannot be missing from what the daemon reports.
func RaiseableProducers() []string {
	out := make([]string, 0, len(raiseableProducers))
	for p := range raiseableProducers {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// outcomeNotApplicable is the fifth genuine result: the daemon evaluated the
// producer's own precondition and it does not hold, so no card was raised and
// nothing failed. Distinct from every RaiseOutcome AND from an error —
// "branch protection is not what is blocking this PR" is an answer, not a
// write and not a fault.
const outcomeNotApplicable = "not_applicable"

// derivedFacts are the numbers behind a card, resolved from DAEMON-SIDE state
// and never from the request.
//
// This type is the fix for the round-2 security finding, and its existence is
// the point: before it, `costUsd` and `ceilingUsd` were params. A card's option
// args are executed verbatim by Server.ExecuteVerb on resolve, and
// `budget.raiseCeiling` writes .git/nightgauge/pipeline/budget-override.json, which
// orchestrator.PipelineBudgetCeilingUSD takes as max(config, override) — a
// workspace-global spend control. Accepting either number over the socket (#263
// — reachable by any local process, including a pipeline agent's Bash, which is
// the prompt-injection threat model in docs/security/WORKFLOW_FANOUT_SECURITY.md)
// made that control caller-settable on an arbitrary repo and issue, with no
// breach having occurred.
type derivedFacts struct {
	// enforcedCeilingUSD is what the ceiling actually IS right now, read
	// in-process exactly as the scheduler reads it.
	enforcedCeilingUSD float64
	// spentUSD is the run's own recorded spend, and spendCorroborated says
	// whether the daemon found such a record at all. An uncorroborated spend
	// does NOT suppress the card — the operator still learns their run stopped
	// — it suppresses the raise-and-retry OPTION, because that option's
	// magnitude would otherwise have no source but the report itself.
	spentUSD          float64
	spendCorroborated bool
}

// partialDeliveryTimeout bounds the daemon's forge read for the
// partial-delivery-close-refused raise.
const partialDeliveryTimeout = 30 * time.Second

// readPartialDelivery reads repo#issue's partial-delivery remainder with the
// repo's own identity and trusted bots. s.partialDeliveryStatus replaces it in
// tests.
func (s *Server) readPartialDelivery(repo string, issue int) (hooks.PartialDeliveryStatus, error) {
	ctx, cancel := context.WithTimeout(context.Background(), partialDeliveryTimeout)
	defer cancel()
	if s.partialDeliveryStatus != nil {
		return s.partialDeliveryStatus(ctx, repo, issue)
	}
	owner, name, _ := strings.Cut(repo, "/")
	if s.resolver == nil {
		return hooks.PartialDeliveryStatus{}, fmt.Errorf("no client resolver")
	}
	client, err := s.resolver.Resolve(ctx, owner, name)
	if err != nil {
		return hooks.PartialDeliveryStatus{}, err
	}
	ws := s.repoRoot(repo)
	var bots, appOwners, logins []string
	if cfg, err := config.Load(ws); err == nil && cfg != nil {
		appOwners = cfg.AppOwners()
		logins = cfg.ConfiguredGitHubLogins()
		if cfg.Autonomous != nil {
			bots = cfg.Autonomous.TrustedBots
		}
	}
	status, err := hooks.PendingPartialDelivery(ctx, hooks.NewPartialDeliveryReader(client, bots), owner, name, issue)
	if err != nil {
		return status, err
	}
	// Reconcile like `nightgauge issue partial-delivery`: a remainder whose
	// every listed criterion was ticked or removed is not pending, so no card
	// is raised over a valid close (#3719). A failed body read keeps the
	// comment's list, so the card is still raised as before.
	// Configured like the CLI's and the scheduler's gate, so a body a stage
	// identity edited (ticking the criteria) is still vouched for.
	gate := trust.NewGate(gh.NewTrustForge(client), bots).WithAppOwners(appOwners...).
		WithStageIdentities(func(ctx context.Context) ([]string, error) {
			return gh.StageIdentities(ctx, logins)
		})
	reads := orchestrator.NewPartialScopeReads(client, gate, owner, name, issue)
	status, _ = orchestrator.ReconcilePendingPartialDelivery(ctx, reads, ws, issue, status)
	return status, nil
}

// handleAttentionRaise validates a closed-producer raise and writes it through
// the single authoritative store.
func (s *Server) handleAttentionRaise(_ context.Context, raw json.RawMessage) (interface{}, error) {
	var p AttentionRaiseParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("attention.raise: parse params: %w", err)
	}
	if _, ok := raiseableProducers[p.Producer]; !ok {
		// Names the allowlist rather than echoing the rejected value, so a
		// caller learns what IS raiseable without the daemon reflecting
		// arbitrary input back into its own error text.
		return nil, fmt.Errorf("attention.raise: producer must be one of %s",
			strings.Join(RaiseableProducers(), ", "))
	}
	if !strings.Contains(p.Repo, "/") {
		return nil, fmt.Errorf("attention.raise: repo must be \"owner/name\"")
	}
	if p.Producer == ProducerMissingCredentials {
		if p.Issue != 0 {
			return nil, fmt.Errorf("attention.raise: %s is repo-scoped and takes no issue", ProducerMissingCredentials)
		}
	} else if p.Issue <= 0 {
		return nil, fmt.Errorf("attention.raise: issue is required")
	}
	// A (repo, issue) the daemon knows nothing about is not a condition it can
	// have observed. Without this, the verb is an unbounded card-injection
	// primitive: dedup is per (producer, repo, issue) and issue numbers are
	// unbounded, so a caller could fill the attention store with plausible
	// cards naming repos this workspace has never heard of.
	if !s.isConfiguredRepo(p.Repo) {
		return nil, fmt.Errorf("attention.raise: repo is not configured in this workspace")
	}

	req, applicable, err := s.buildRaise(p)
	if err != nil {
		return nil, err
	}
	if !applicable {
		return AttentionRaiseResult{Outcome: outcomeNotApplicable}, nil
	}

	store := s.attentionStore()
	if store == nil {
		// An ERROR, not another outcome: the caller asked for a card and none
		// exists anywhere. Callers are fail-open and swallow this, but they
		// swallow a fault, not a decision.
		return nil, fmt.Errorf("attention.raise: attention store not configured")
	}
	id, err := attention.NewID()
	if err != nil {
		return nil, fmt.Errorf("attention.raise: %w", err)
	}
	req.ID = id
	outcome, liveID, err := store.Raise(req)
	if err != nil {
		return nil, fmt.Errorf("attention.raise: %w", err)
	}
	switch outcome {
	case attention.OutcomeCreated, attention.OutcomeUpdated, attention.OutcomeRefreshed:
		// `refreshed` re-entered this contract in review, and it is NOT the
		// standing branch coming back. Store.Raise now refuses to let any raise
		// strip a remedy off an open card: when the stored record offers an
		// option bound to a real verb and this one offers only noops, the
		// observation is recorded and the payload is kept. That is reachable on
		// this verb by construction — the uncorroborated budget-ceiling card is
		// exactly a noop-only variant of a key the corroborated card also
		// raises — so declaring it is the honest contract, not drift.
		return AttentionRaiseResult{Outcome: string(outcome), ID: liveID}, nil
	default:
		// `suppressed` only. Unreachable while every raiseable producer is
		// event-shaped, which TestNoRaiseableProducerIsStandingWithoutRetraction
		// enforces. Loud rather than silent: a standing producer added to the
		// allowlist would otherwise start returning an outcome this contract
		// never declared, and the TS union would accept it as `never`.
		return nil, fmt.Errorf(
			"attention.raise: store returned %q, which only standing producers can produce — "+
				"no raiseable producer may be standing (see RaiseableProducers)", outcome)
	}
}

// isConfiguredRepo reports whether "owner/name" is a repo this daemon has a
// filesystem root for. Server.repoRoot falls back to workspaceRoot for an
// unknown repo, so it cannot answer this — the registry must be asked directly.
//
// NOT A NEW CONSTRAINT on the paths that raise. The same registry already
// decides where a run's runtime-{issue}-{runId}.json is written (`pipelineStateDir` →
// `repoRoot`), and #307 records the fallback as cross-contamination: an
// unregistered repo's run state lands in the daemon's launch root. Every repo
// a run can legitimately be dispatched for is registered at daemon start by
// cmd/nightgauge's registerWorkspaceReposInResolver (the primary repo plus each
// sibling carrying .nightgauge/config.yaml). A raise for a repo outside that
// set is dropped — the caller is fail-open, so the run is unaffected — and that
// is the correct trade against an unbounded card-injection primitive.
func (s *Server) isConfiguredRepo(repo string) bool {
	if s.resolver == nil {
		// No registry to check against. Fail CLOSED: a server with no repo
		// configuration has no run to have observed a condition for, and the
		// only production wiring that leaves resolver nil is a partially
		// constructed test server.
		return false
	}
	return s.resolver.RepoPath(repo) != ""
}

// recordedRunSpendUSD returns the spend the DAEMON recorded for this run, and
// whether a run record produced by the NORMAL run flow corroborates it.
//
// THE TRUST MODEL THIS SITS INSIDE (ADR-015 §N). The daemon socket is a
// trusted-operator channel: every pre-existing bookkeeping verb —
// `pipeline.notifyStageTransition`, `queue.*`, `autonomous.*`,
// `workspace.setRoot` — already accepts caller data unauthenticated, and
// putting an identity on that channel is #370's rework, not this verb's job.
// What THIS path must guarantee inside that model is narrower and absolute:
// **the raise must not be able to mint or inflate the state it is corroborated
// against.** Round 3 failed exactly there — a single
// `notifyStageTransition{status:"complete", costUsd:1e6}` created a runtime out
// of nothing, and the very next raise built a $1.5M `budget.raiseCeiling`
// option out of it. Two rules close that, and neither depends on the socket
// being authenticated:
//
//  1. EXACT REPO, BOTH ARMS. The runtime map is keyed by bare issue number
//     (#370's re-keying target), so a raise naming repo A must not be
//     corroborated by a run of repo B's issue with the same number. Round 3
//     cross-checked the repo but accepted an EMPTY one — and
//     `notifyStageTransition` seeds `rt.Repo` only when the caller sends it, so
//     omitting one field re-opened the hole for every configured repo at once.
//     An unattributed runtime now corroborates nothing, which is the same call
//     #307 made when it refused to PERSIST one (server.go's `repo != ""` gate).
//
//  2. REAL PROGRESSION. A record only corroborates when it shows a stage the
//     daemon watched BEGIN and then finish: stage attempts whose `StartedAt` is
//     non-zero (`AllStageAttempts`, which since #556 spans both the standing
//     entries and the ones a backtrack superseded). That timestamp is stamped by `BeginStage`, which
//     only the "running" transition calls — so the created-on-miss "complete"
//     that mints a runtime in one call books a stage with a ZERO StartedAt and
//     an empty Stage, and corroborates nothing. The figure returned is the sum
//     over those stages rather than the `TotalCostUSD` accumulator, so a spend
//     booked onto a run with no begun stage cannot reach a card even when other
//     stages did run.
//
// Residual exposure, stated rather than implied: a caller willing to spend two
// calls (`running`, then `complete`) can still book a stage. That is the
// pre-existing telemetry-forgery surface of `notifyStageTransition` itself,
// unchanged by #305 and owned by #370 — see ADR-015 §N.
//
// Two sources, checked in order: the live RuntimeState the extension path
// accumulates through `pipeline.notifyStageTransition`, and the same runtime
// persisted to the run's own repo `.git/nightgauge/pipeline` dir. Both go through
// the identical predicate, because the persisted file is written from the same
// runtime.
func (s *Server) recordedRunSpendUSD(repo string, issue int) (float64, bool) {
	// The registry is keyed by run identity now (ADR-017 step 4), so the
	// live-runtime arm goes through the DERIVED ISSUE INDEX: the
	// non-abandoned, non-terminal entry for repo#issue with the newest lease.
	// That is strictly better than the old bare-issue key it replaces — a
	// zombie of the same issue can no longer be the runtime this raise is
	// corroborated against, because the live successor holds the newer lease.
	if current, _ := s.currentRunForIssue(repo, issue); current != nil {
		if spend, corroborated := corroboratedRunSpendUSD(current.rs.Snapshot(), repo); corroborated {
			return spend, true
		}
	}
	stateDir := s.pipelineStateDir(repo)
	if stateDir == "" {
		return 0, false
	}
	// Issue-addressed via the STANDARD PICK (ADR-017 Decision 8): newest
	// non-terminal, then newest overall.
	//
	// Refusing on >1 candidate was the earlier shape, and under per-run
	// filenames it is wrong: a re-run issue accumulates snapshots (nothing sets
	// the durable terminal marker until ADR-017 step 4), so the refusal would
	// fire permanently for every issue dispatched more than once and the card
	// would silently drop its raiseCeiling option forever. The raise is being
	// computed FOR the run currently in flight, whose snapshot is the newest
	// non-terminal one; an older non-terminal snapshot is an orphan of a prior
	// dispatch. The residual — two truly concurrent dispatches of one issue —
	// is closed by threading the raise's own run identity in ADR-017 step 7.
	rs, err := state.PickPersistedStateForIssue(stateDir, issue)
	if err != nil {
		return 0, false
	}
	if rs.Terminal {
		// Every candidate was terminal: the run this raise belongs to has
		// already ended, so its spend is history's to report, not the card's.
		log.Printf("attention: #%d has only TERMINAL run snapshots in %s — spend corroboration skipped (#305)", issue, stateDir)
		return 0, false
	}
	return corroboratedRunSpendUSD(rs, repo)
}

// corroboratedRunSpendUSD applies the two rules above to one run record and
// returns the spend attributable to stages that actually ran.
//
// Takes a snapshot/loaded copy, never the live registry entry, so it never
// reads a RuntimeState another goroutine is mutating.
func corroboratedRunSpendUSD(rt *state.RuntimeState, repo string) (float64, bool) {
	if rt == nil || rt.Repo == "" || rt.Repo != repo {
		return 0, false
	}
	total := 0.0
	begun := 0
	// Every attempt, not just the standing ones (#556): a rewound stage's first
	// attempt moved to SupersededStages, and corroboration that under-counts
	// spend is corroboration that fails on exactly the runs worth raising.
	for _, sr := range rt.AllStageAttempts() {
		// StartedAt is BeginStage's stamp and Stage is what BeginStage set; a
		// terminal transition that created its own runtime carries neither.
		if sr.StartedAt.IsZero() || sr.Stage == "" {
			continue
		}
		begun++
		total += sr.CostUSD
	}
	if begun == 0 || total <= 0 {
		return 0, false
	}
	return total, true
}

// buildRaise validates the producer-specific fields and constructs the card
// through the shared orchestrator builder. The second return reports whether
// the producer's own precondition holds; a false with a nil error is the
// not_applicable answer, never a swallowed failure.
//
// A METHOD, not a function, because the budget-ceiling card's numbers come from
// the server (see derivedFacts) — the round-2 fix that stopped a caller from
// choosing the ceiling a resolve would persist.
func (s *Server) buildRaise(p AttentionRaiseParams) (attention.DecisionRequest, bool, error) {
	switch p.Producer {
	case ProducerBudgetCeiling:
		// SERVER-DERIVED, STRICTER THAN THE SCHEDULER. scheduler.go's call site
		// is `ProposedCeilingUSD(PipelineBudgetCeilingUSD(root),
		// runtime.TotalCostUSD)`. The ceiling input is the same in-process read;
		// the spend input is DELIBERATELY not `TotalCostUSD` — that accumulator
		// is writable by a single created-on-miss transition, so this path sums
		// only stage attempts with a BeginStage-stamped StartedAt (see
		// corroboratedRunSpendUSD). The scheduler trusts its own accumulator
		// because it wrote it; this handler cannot, because any socket caller
		// can have.
		//
		// THE ROOT IS THE RUN'S REPO, not s.workspaceRoot (fixed in review).
		// `s.workspaceRoot` is a MUTABLE pointer to whichever repo owns the
		// focused editor (`workspace.setRoot`, sent from
		// `resolveActiveRepository`), so in a multi-repo workspace a raise and
		// its resolve could read and write two different budget-override.json
		// files — the remedy inert again, in the way #305 exists to close.
		// `repoRoot` is the same per-repo registry that already decides where a
		// run's runtime-{issue}-{runId}.json lives (#215/#307), and `ExecuteVerb`'s
		// `budget.raiseCeiling` arm now writes through it too, so read and write
		// agree per repo and stop moving with the operator's cursor.
		facts := derivedFacts{enforcedCeilingUSD: orchestrator.PipelineBudgetCeilingUSD(s.repoRoot(p.Repo))}
		facts.spentUSD, facts.spendCorroborated = s.recordedRunSpendUSD(p.Repo, p.Issue)

		proposed := 0.0
		if facts.spendCorroborated {
			proposed = orchestrator.ProposedCeilingUSD(facts.enforcedCeilingUSD, facts.spentUSD)
		}
		// proposed == 0 builds the card WITHOUT the raiseCeiling option. The
		// card still goes up: "your run stopped on budget" is worth telling an
		// operator even when the daemon cannot corroborate the amount, and
		// staying silent would reintroduce exactly the hole #305 exists to
		// close. What it must not do is offer a one-click write whose number
		// nothing but the request vouches for.
		return orchestrator.BuildBudgetCeilingHit(p.Repo, p.Issue, p.RunID, facts.spentUSD, proposed), true, nil

	case ProducerBranchProtection:
		if p.PR <= 0 {
			return attention.DecisionRequest{}, false,
				fmt.Errorf("attention.raise: %s requires pr", ProducerBranchProtection)
		}
		// The merge state is REQUIRED, not defaulted. Filling a missing field
		// with "UNKNOWN" would send Decide down the not-mergeable branch and
		// produce a card asserting the PR cannot merge, when the truth is that
		// nobody looked. A caller that could not read the PR must not raise.
		if strings.TrimSpace(p.PRState) == "" || strings.TrimSpace(p.Mergeable) == "" ||
			strings.TrimSpace(p.MergeStateStatus) == "" {
			return attention.DecisionRequest{}, false,
				fmt.Errorf("attention.raise: %s requires prState, mergeable and mergeStateStatus", ProducerBranchProtection)
		}
		// ONE TABLE, N INTERPRETERS (#306's discipline). The caller sends the
		// `gh pr view` projection; stages.Decide — the same pure decision
		// matrix the deterministic pr-merge runner uses — produces the reason
		// string, and IsBranchProtectionPunt gates on it. The extension has a
		// prose renderer of its own (describeMergeBlocker) for the operator-
		// facing error line; it is deliberately NOT what reaches the card,
		// because two renderers would put two different sentences on the same
		// condition depending on which path observed it.
		snap := pmstages.PRViewSnapshot{
			State:            p.PRState,
			Mergeable:        p.Mergeable,
			MergeStateStatus: p.MergeStateStatus,
			// Empty is MEANINGFUL, not missing: GitHub returns "" when the
			// branch ruleset requires no reviewers, which Decide reads as
			// "review not blocking".
			ReviewDecision: p.ReviewDecision,
		}
		for _, c := range p.Checks {
			snap.StatusCheckRollup = append(snap.StatusCheckRollup,
				pmstages.PRStatusCheckRow{Name: c.Name, Conclusion: c.Conclusion})
		}
		// IN-FLIGHT CI IS NOT BRANCH PROTECTION, and Decide() cannot tell you
		// that. The Go path's pending-CI arm lives OUTSIDE the matrix, in
		// DeterministicRunner.Run: it tests MergeBlockedByPendingCI first,
		// waits out the bounded CI budget, and on exhaustion punts
		// `ci-wait-timeout` — a reason IsBranchProtectionPunt deliberately does
		// not match. Classifying with bare Decide() therefore read a queued
		// required check as `dirty-merge-state: BLOCKED` and carded it as
		// branch protection, telling the operator to fix a failing check that
		// does not exist. That is not an edge case: prmerge.go's own comment
		// records that pr-merge starts right after pr-create, so on repos whose
		// CI takes minutes the FIRST snapshot is always BLOCKED/UNSTABLE with
		// pending checks (#297).
		//
		// Gate on the exported predicate, never a re-implementation: three
		// copies of this matrix is how the paths drift apart again (#257).
		if pmstages.MergeBlockedByPendingCI(snap) {
			return attention.DecisionRequest{}, false, nil
		}
		d := pmstages.Decide(snap)
		if !d.Punt || !orchestrator.IsBranchProtectionPunt(d.Reason) {
			// Not blocked at all, or blocked by something outside the
			// human-needed class. The Go path stays silent here too.
			return attention.DecisionRequest{}, false, nil
		}
		return orchestrator.BuildBranchProtectionBlock(p.Repo, p.Issue, p.PR, p.RunID, d.Reason), true, nil

	case ProducerAbandonedDispatch:
		// REQUIRED, and validated against the closed set rather than defaulted.
		// One producer covers three force-clear situations whose operator-facing
		// facts differ — whether a stage ran, whether there is a worktree
		// holding uncommitted work, whether the dispatch's terminal outcome was
		// booked by anyone. Defaulting an unrecognised value would print a
		// confident wrong body, which is the defect this parameter fixes; the
		// caller always knows which arm it is in, synchronously.
		if !orchestrator.IsAbandonedDispatchSituation(p.Situation) {
			return attention.DecisionRequest{}, false,
				fmt.Errorf("attention.raise: %s requires situation to be one of %s",
					ProducerAbandonedDispatch,
					strings.Join(orchestrator.AbandonedDispatchSituations(), ", "))
		}
		return orchestrator.BuildAbandonedDispatch(p.Repo, p.Issue, p.RunID, p.Stage,
			orchestrator.AbandonedDispatchSituation(p.Situation)), true, nil

	case ProducerOutOfScopeBlocker:
		// NO producer-specific validation, because there is no
		// producer-specific FIELD. `stage` is the only thing this arm reads
		// beyond the shared repo/issue/runId, it is optional (the builder
		// renders "unknown"), and it selects nothing — not an option, not a
		// number, not a body. Every operator-facing word is the builder's.
		//
		// Nor is there a precondition to evaluate daemon-side: unlike
		// branch-protection, whose block may turn out to be in-flight CI, the
		// condition here was DECIDED by the caller's own post-validate fork over
		// the deliverable it holds, and the daemon has no vantage point from
		// which to second-guess it. There is therefore no not_applicable answer.
		return orchestrator.BuildOutOfScopeBlocker(p.Repo, p.Issue, p.RunID, p.Stage), true, nil

	case ProducerMissingCredentials:
		// Ids from a closed enum, sorted and deduped so the idempotency key is
		// independent of the caller's order. The extension decided the
		// condition (only it can read SecretStorage); every word is the
		// builder's.
		creds, err := orchestrator.NormalizeMissingCredentials(p.Credentials)
		if err != nil {
			return attention.DecisionRequest{}, false,
				fmt.Errorf("attention.raise: %s: %w", ProducerMissingCredentials, err)
		}
		return orchestrator.BuildMissingCredentials(p.Repo, creds, p.LegacyIDDetected), true, nil
	case ProducerBoardStatusWriteFailed:
		// No producer-specific field and no daemon-side precondition: the
		// caller observed the failed write, and the card it builds offers no
		// verb, so nothing a caller sends can act on anything.
		return orchestrator.BuildBoardStatusWriteFailed(p.Repo, p.Issue, p.RunID, p.Stage), true, nil

	case ProducerPartialDeliveryCloseRefused:
		// DAEMON-DERIVED. The remainder is re-read here through the trust
		// filter; a read failure raises nothing (the caller still refuses the
		// close), and a remainder that is not pending is not_applicable.
		status, err := s.readPartialDelivery(p.Repo, p.Issue)
		if err != nil {
			return attention.DecisionRequest{}, false,
				fmt.Errorf("attention.raise: %s: %w", ProducerPartialDeliveryCloseRefused, err)
		}
		if !status.Pending {
			return attention.DecisionRequest{}, false, nil
		}
		return orchestrator.BuildPartialDeliveryCloseRefused(p.Repo, p.Issue, p.RunID,
			status.PR, status.Criteria, status.Unlisted), true, nil
	}
	// Unreachable: the allowlist check ran first. Kept so a producer added to
	// the allowlist and not to the switch is a loud failure, not a silent
	// "raised nothing".
	return attention.DecisionRequest{}, false,
		fmt.Errorf("attention.raise: producer %q is allowlisted but has no builder", p.Producer)
}
