package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/intelligence/complexity"
	"github.com/nightgauge/nightgauge/internal/intelligence/routing"
	"github.com/nightgauge/nightgauge/internal/providerkey"
	"github.com/nightgauge/nightgauge/internal/state"
)

// A plan rejection pauses new autonomous dispatch in every repository. A
// repository is covered (#4387) when the stage gate would hand the stored key,
// because of the plan limit, to every one of its stages that runs on the paused
// plan. Autonomous mode keeps dispatching in covered repositories.

// planPauseProvider is the provider whose plan an account-wide pause waits on.
const planPauseProvider = "anthropic"

// previewStage is the grant BeforeStage would make for a stage of estimate est
// now, without the key. It reserves nothing and opens no funding decision.
func (g *providerKeyGate) previewStage(adapterName, repo string, est float64) providerkey.Grant {
	d := g.decideStage(adapterName, repo, func() float64 { return est },
		func(ledger *providerkey.Ledger, sc *config.ProviderAPIKeyScope, provider string, est float64) providerkey.Grant {
			g.reserveMu.Lock()
			inFlight := g.reserved[provider]
			g.reserveMu.Unlock()
			return g.resolver.ResolveWith(ledger, sc, provider, repo, est+inFlight)
		})
	d.grant.Env = nil
	return d.grant
}

// planPauseAsk is a repository whose stages wait for the operator to choose a
// source for the paused plan, with the largest estimate among them.
type planPauseAsk struct {
	repo        string
	estimateUSD float64
}

// planPauseView is what a plan pause means for the fleet now. Each list is
// sorted; asks is the part of uncovered that waits for an unanswered decision.
type planPauseView struct {
	covered, uncovered []string
	asks               []planPauseAsk
}

// pendingPlanDecision reports whether g waits for the operator's answer about a
// plan limit. A spent key's question (on_exhausted: ask) is not one.
func pendingPlanDecision(g providerkey.Grant) bool {
	return g.Err == nil && g.Decision.Reason == providerkey.ReasonDecisionPending &&
		g.Decision.Episode != nil && g.Decision.Episode.Kind == providerkey.EpisodePlan
}

// planPauseCovered reports whether repo keeps dispatching during a plan pause.
// It does planPauseCheck's I/O, so the same locks must not be held.
func (s *Scheduler) planPauseCovered(ctx context.Context, repo string) bool {
	covered, _ := s.planPauseCheck(ctx, repo)
	return covered
}

// planPauseCheck reports whether repo keeps dispatching during a plan pause
// and, when it does not, the decision it waits for, if any. Anything that
// cannot be read means it does not dispatch. It opens no decision. It reads the
// keychain and files, so callers must not hold as.mu, s.mu or a slot-pool lock.
func (s *Scheduler) planPauseCheck(ctx context.Context, repo string) (covered bool, ask *planPauseAsk) {
	gate := s.providerKeyGateFor()
	if gate == nil || gate.scope == nil {
		return false, nil
	}
	repo = s.qualifiedRepo(repo)
	if !gate.scope(planPauseProvider).InScope(repo) {
		return false, nil // the common case, settled before any config or keychain read
	}
	refuse := func(why any) (bool, *planPauseAsk) {
		log.Printf("provider key: %s stays in the plan pause: %v", repo, why)
		return false, nil
	}
	root, err := s.resolveRunRoot(repo)
	if err != nil {
		return refuse(err)
	}
	if root == "" {
		return refuse("it has no workspace root")
	}
	cfg, err := config.LoadMerged(root)
	if err != nil {
		return refuse(fmt.Errorf("its config is unreadable: %w", err))
	}
	// Stages on one adapter differ only in their estimate, and a key that can
	// pay for the largest can pay for each, so every adapter is asked once.
	router := routing.NewRouter(nil, root)
	estimates := map[string]float64{}
	for _, stage := range state.AllPipelineStages {
		adapter, _ := keyGateAdapter(nil, string(stage), s.adapterExplicit, cfg, os.Getenv)
		if p, ok := providerkey.ProviderForAdapter(adapter); !ok || p != planPauseProvider {
			continue
		}
		estimates[adapter] = max(estimates[adapter], router.Route(ctx, string(stage), complexity.Score{}).EstimatedCost)
	}
	if len(estimates) == 0 {
		return refuse("none of its stages runs on the paused plan")
	}
	// Every adapter is checked, in order, so a refusal of one cannot hide the
	// question another waits on.
	var refusals []error
	for _, adapter := range slices.Sorted(maps.Keys(estimates)) {
		est := estimates[adapter]
		grant := gate.previewStage(adapter, repo, est)
		if grant.Auth == providerkey.AuthStoredKey && grant.Decision.Reason == providerkey.ReasonPlanExhausted && grant.Err == nil {
			continue
		}
		if pendingPlanDecision(grant) && (ask == nil || est > ask.estimateUSD) {
			ask = &planPauseAsk{repo: repo, estimateUSD: est}
		}
		if grant.Err != nil { // keychain, ledger and choice-store errors carry no key material
			refusals = append(refusals, fmt.Errorf("adapter %s: %s: %w", adapter, grant.Decision.Reason, grant.Err))
		} else {
			refusals = append(refusals, fmt.Errorf("adapter %s: the stored key is not standing in for the plan (auth %q, reason %q)",
				adapter, grant.Auth, grant.Decision.Reason))
		}
	}
	if len(refusals) > 0 {
		refuse(errors.Join(refusals...))
		return false, ask
	}
	return true, nil
}

// planPauseSurvey runs planPauseCheck on every one of repos. It does the same
// I/O, so the same locks must not be held.
func (s *Scheduler) planPauseSurvey(ctx context.Context, repos []string) planPauseView {
	var v planPauseView
	if s == nil {
		return v
	}
	for _, r := range slices.Sorted(slices.Values(repos)) {
		covered, ask := s.planPauseCheck(ctx, r)
		if covered {
			v.covered = append(v.covered, r)
			continue
		}
		v.uncovered = append(v.uncovered, r)
		if ask != nil {
			v.asks = append(v.asks, *ask)
		}
	}
	return v
}

// askPlanPauseFunding raises the funding card for a plan pause in force
// (#4425). It takes as.mu, and releases it before any keychain or file read.
func (as *AutonomousScheduler) askPlanPauseFunding(ctx context.Context) {
	as.mu.Lock()
	active, _ := as.quotaCooldownActiveLocked()
	ask := active && as.planPauseLiftableLocked()
	repos := as.repoNamesLocked()
	as.mu.Unlock()
	if ask {
		as.scheduler.raisePlanPauseChoice(as.scheduler.planPauseSurvey(ctx, repos))
	}
}

// repoNamesLocked is the full name of every configured repository. Caller must
// hold as.mu.
func (as *AutonomousScheduler) repoNamesLocked() []string {
	repos := make([]string, 0, len(as.repos))
	for _, rc := range as.repos {
		repos = append(repos, rc.FullName())
	}
	return repos
}

// quotaOffPlan reports whether a quota rejection says nothing about the paused
// provider's plan: the failed stage ran on an API key or on another provider's
// adapter, or no record says which adapter it ran on. A stored key does not lift
// the pause such a rejection causes.
func quotaOffPlan(runtime *state.RuntimeState) bool {
	if runtime == nil {
		return true
	}
	stage := runtime.Snapshot().Stage
	if auth, ok := runtime.ProviderAuthFor(stage); ok &&
		(auth.Auth == string(providerkey.AuthStoredKey) || auth.Auth == string(providerkey.AuthEnv)) {
		return true
	}
	// The scheduler's verdict for a run it executed, else the adapter the
	// extension reported. The gate records no auth for a stage no key scope
	// selects: on a Claude adapter that is the default login, the plan.
	if onPlan, known := runtime.QuotaOnPlan(); known {
		return !onPlan
	}
	return !rejectedOnPlan(runtime.StageAdapter(stage), "")
}

// rejectedOnPlan reports whether a stage on adapter, rejected by provider ("" when
// unknown), ran on the paused provider's adapter.
func rejectedOnPlan(adapter, provider string) bool {
	p, ok := providerkey.ProviderForAdapter(adapter)
	return ok && p == planPauseProvider && (provider == "" || provider == planPauseProvider)
}

// coveredInPauseLocked reports whether repo was covered when last checked.
// Caller must hold as.mu.
func (as *AutonomousScheduler) coveredInPauseLocked(repo string) bool {
	return slices.ContainsFunc(as.state.QuotaCooldownCoveredRepos, func(r string) bool { return strings.EqualFold(r, repo) })
}

// planPauseStopFor is the dispatch loop's cooldown check. dispatchStopFor reads
// the coverage the cycle found; recheck, immediately before a run starts, asks
// the key gate again, so a key that is spent, expired or out of scope ends the
// repository's dispatch at once. An uncovered repository stays so for the cycle.
func (as *AutonomousScheduler) planPauseStopFor(item CandidateItem, remaining int, recheck bool) dispatchStop {
	as.mu.Lock()
	active, deadline := as.quotaCooldownActiveLocked()
	liftable := active && as.planPauseLiftableLocked()
	covered := liftable && as.coveredInPauseLocked(item.Repo)
	as.mu.Unlock()
	switch {
	case !active:
		return dispatchClear
	case !liftable:
		log.Printf("autonomous: quota cooldown active until %s — skipping %d remaining dispatches",
			deadline.UTC().Format(time.RFC3339), remaining)
		return dispatchStopFleet
	case !covered:
		return dispatchStopPlanPause
	case !recheck || as.scheduler.planPauseCovered(context.Background(), item.Repo):
		return dispatchClear
	}
	log.Printf("autonomous: skipping %s#%d — the stored key no longer covers %s, which waits for the plan reset at %s",
		item.Repo, item.Number, item.Repo, deadline.UTC().Format(time.RFC3339))
	as.mu.Lock()
	as.state.QuotaCooldownCoveredRepos = slices.DeleteFunc(slices.Clone(as.state.QuotaCooldownCoveredRepos),
		func(r string) bool { return strings.EqualFold(r, item.Repo) })
	as.mu.Unlock()
	return dispatchStopPlanPause
}
