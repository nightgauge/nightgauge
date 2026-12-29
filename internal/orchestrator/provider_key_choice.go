package orchestrator

import (
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/layout"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
	"github.com/nightgauge/nightgauge/internal/providerkey"
	"github.com/nightgauge/nightgauge/internal/state"
)

// The operator's funding choice under on_plan_exhausted: ask and
// on_exhausted: ask (#4245). The answers live in providerkey.ChoiceStore, on
// the machine; the card lives in the workspace's attention store. The stage
// gate is what enforces a hold. The dispatch checks here only avoid starting a
// run that its first gated stage would defer.

const producerProviderKeyChoice = "provider-key-choice"

// providerKeyHoldMarker opens every hold's reason after the blocked-dependency
// marker, which makes the run a deferral on both delivery paths.
const providerKeyHoldMarker = "provider-key decision"

// isProviderKeyHoldDetail reports whether a run's failure detail is a hold's
// reason. The detail of a blocked-by deferral quotes the blockers' titles and
// the issue's own text (#4525), so only the part in front of the first quote,
// which that text cannot reach, is trusted to carry the marker.
func isProviderKeyHoldDetail(detail string) bool {
	return pmstages.ReasonHeadHas(detail, BlockedDependencyMarker+" "+providerKeyHoldMarker)
}

// DecisionStore is the store the funding card lives in: the injected one, or the
// workspace's own, opened on first use. Every command that can hold a stage
// needs the card, and only the autonomous scheduler injects a store. The other
// run-scoped producers stay on s.attention: nothing in a CLI run retracts their
// standing cards. Nil without a workspace root.
func (s *Scheduler) DecisionStore() *attention.Store {
	if s == nil {
		return nil
	}
	if s.attention != nil {
		return s.attention
	}
	s.decisionStoreOnce.Do(func() {
		if s.workspaceRoot != "" {
			s.decisionStore = newAttentionStore(s.workspaceRoot)
			// A daemon without the autonomous scheduler resolves every card
			// here, so an operator's steer must reach the run's own root.
			s.decisionStore.SetSteerWriter(func(req *attention.DecisionRequest, steerText string) error {
				return WriteOperatorSteer(s.runRoot(req.Context.Repo), req.Context.Issue, steerText, req.Context.Stage)
			})
		}
	})
	return s.decisionStore
}

// providerKeyHoldText is a held stage's reason. It names the pending decision
// and never the key.
func providerKeyHoldText(g providerkey.Grant) string {
	prefix := BlockedDependencyMarker + " " + providerKeyHoldMarker
	ep := g.Decision.Episode
	switch {
	case g.Decision.Reason == providerkey.ReasonWaitingForReset && ep != nil:
		return fmt.Sprintf("%s: waiting for %s plan bucket %s to reset at %s, as the operator chose",
			prefix, ep.Provider, ep.Bucket, ep.ResetsAt.UTC().Format(time.RFC3339))
	case g.Decision.Reason == providerkey.ReasonDecisionPending && ep != nil && ep.Kind == providerkey.EpisodePlan:
		return fmt.Sprintf("%s pending: %s plan bucket %s is at its limit until %s; choose the stored key or the wait in the Action Center",
			prefix, ep.Provider, ep.Bucket, ep.ResetsAt.UTC().Format(time.RFC3339))
	case g.Decision.Reason == providerkey.ReasonDecisionPending:
		return fmt.Sprintf("%s pending: stored %s API key %s is spent (%s); choose the subscription or a halt in the Action Center",
			prefix, g.Provider, g.Fingerprint, g.Decision.KeyReason)
	default:
		return fmt.Sprintf("%s: the recorded %s funding choices could not be read or written (%s/%s under the machine state directory)",
			prefix, g.Provider, layout.StateProviderSpend, providerkey.ChoicesFile)
	}
}

// decide resolves one stage's grant and, when it needs an unanswered decision,
// records the episode. An answer that landed between the two reads is applied.
// A caller that reserves the grant holds reserveMu, so inFlightUSD stays true.
func (g *providerKeyGate) decide(ledger *providerkey.Ledger, sc *config.ProviderAPIKeyScope, provider, repo string, estimateUSD, inFlightUSD float64) providerkey.Grant {
	for answered := false; ; answered = true {
		grant := g.resolver.ResolveWith(ledger, sc, provider, repo, estimateUSD+inFlightUSD)
		if grant.Decision.Reason != providerkey.ReasonDecisionPending {
			return grant
		}
		rec, err := ledger.Choices().Open(*grant.Decision.Episode, repo, estimateUSD, g.now())
		if err != nil {
			grant.Decision.Reason, grant.Err = providerkey.ReasonChoiceUnreadable, err
			return grant
		}
		if rec.Choice != "" && !answered {
			continue
		}
		grant.Decision.EpisodeKey = rec.Key()
		return grant
	}
}

func (g *providerKeyGate) now() time.Time {
	if g.resolver != nil && g.resolver.Now != nil {
		return g.resolver.Now()
	}
	return time.Now()
}

// resolveRecord evaluates repo against a stored episode's estimate, reserving
// nothing. rec's zero value asks with no estimate. The decision reads the
// keychain and files, so it runs outside reserveMu, which stage starts need.
func (g *providerKeyGate) resolveRecord(ledger *providerkey.Ledger, sc *config.ProviderAPIKeyScope, provider, repo string, rec providerkey.ChoiceRecord) providerkey.Grant {
	g.reserveMu.Lock()
	inFlight := g.reserved[provider]
	g.reserveMu.Unlock()
	return g.decide(ledger, sc, provider, repo, rec.EstimateUSD, inFlight)
}

// providerKeyHoldOf is the reason the run was held for a funding decision, or "".
func (s *Scheduler) providerKeyHoldOf(runID string) string {
	why, _ := s.providerKeyDeferrals.Load(runID)
	hold, _ := why.(string)
	return hold
}

// asksOperator reports whether sc has an ask mode that can take effect.
func asksOperator(sc *config.ProviderAPIKeyScope) bool {
	return sc != nil && sc.Enabled && (sc.Mode() == config.OnExhaustedAsk ||
		sc.PreferMode() == config.PreferSubscription && sc.PlanExhaustedMode() == config.OnPlanExhaustedAsk)
}

// ProviderKeyHeld reports whether repo's runs wait on a funding decision, and
// why. It looks only at episodes a stage or a plan pause (#4425) already opened,
// so it costs one small file read when nothing is held. While the decision is pending it puts the
// card back if none is open. Callers must not hold as.mu or s.mu, nor run
// inside a verb.
func (s *Scheduler) ProviderKeyHeld(repo string) (held bool, reason string) {
	return s.providerKeyHeld(repo, "", false)
}

// providerKeyHeld is ProviderKeyHeld for work whose remote request pinned
// adapter pin, or "". metGate says a stage of the work asked about already met
// the key gate, so its adapter is not predicted.
func (s *Scheduler) providerKeyHeld(repo, pin string, metGate bool) (held bool, reason string) {
	gate := s.providerKeyGateFor()
	if gate == nil || gate.scope == nil {
		return false, ""
	}
	repo = s.qualifiedRepo(repo)
	for _, provider := range providerkey.Providers() {
		sc := gate.scope(provider)
		if !asksOperator(sc) || !sc.InScope(repo) {
			continue
		}
		ledger := gate.currentLedger(true)
		recs, err := ledger.Choices().Records()
		if err != nil {
			recs = []providerkey.ChoiceRecord{{Episode: providerkey.Episode{Provider: provider}}}
		}
		for _, rec := range recs {
			if rec.Provider != provider || !rec.Waiting(gate.now()) {
				continue
			}
			if !metGate && !s.usesKeyAdapter(repo, pin, sc) {
				break
			}
			grant := gate.resolveRecord(ledger, sc, provider, repo, rec)
			if !grant.Holds() {
				continue
			}
			if grant.Err != nil {
				// Never carries key material: choice-store errors only.
				log.Printf("provider key: %s is held: %v", repo, grant.Err)
			}
			s.raiseProviderKeyChoice(grant, sc.UseFor.Repos, nil, attention.Context{Repo: repo})
			s.rememberProviderKeyHold(repo, pin, !metGate)
			return true, providerKeyHoldText(grant)
		}
	}
	return false, ""
}

// providerKeyHeldItems returns the reason of every item that waits on a funding
// decision, by repoIssueKey. Each repository is asked once per adapter pin, and
// once more for items a stage already held.
func (s *Scheduler) providerKeyHeldItems(items []QueueItem) map[string]string {
	type ask struct {
		repo, pin string
		met       bool
	}
	answers := map[ask]string{}
	held := map[string]string{}
	for _, it := range items {
		q := ask{it.Repo, it.RequestedAdapter, it.FundingHeld}
		why, asked := answers[q]
		if !asked {
			_, why = s.providerKeyHeld(q.repo, q.pin, q.met)
			answers[q] = why
		}
		if why != "" {
			held[repoIssueKey(it.Repo, it.IssueNumber)] = why
		}
	}
	return held
}

// usesKeyAdapter reports whether any stage of repo is predicted to run on an
// adapter the scope hands the key to. A stage on another adapter needs no
// decision, so a repository with none is not held. A request's pin, then the
// invocation's --adapter, serves every stage and outranks config, as at
// dispatch.
func (s *Scheduler) usesKeyAdapter(repo, pin string, sc *config.ProviderAPIKeyScope) bool {
	if strings.TrimSpace(pin) == "" {
		pin = s.adapterExplicit
	}
	var cfg *config.Config
	if root := s.runRoot(repo); root != "" {
		c, err := config.LoadMerged(root)
		if err != nil {
			log.Printf("provider key: config unreadable, predicting %s's adapters without it: %v", repo, err)
		} else {
			cfg = c
		}
	}
	for _, stage := range state.AllPipelineStages {
		if a, _ := keyGateAdapter(nil, string(stage), pin, cfg, os.Getenv); sc.AllowsAdapter(a) {
			return true
		}
	}
	return false
}

// qualifiedRepo adds the scheduler's owner to a bare slug, which a queue entry
// may carry and a scope never does.
func (s *Scheduler) qualifiedRepo(repo string) string {
	if s.owner != "" && !strings.Contains(repo, "/") {
		return s.owner + "/" + repo
	}
	return repo
}

// knownProviderKeyHold reports whether item was held when last checked. It
// reads memory only, so it is safe under a caller's lock.
func (s *Scheduler) knownProviderKeyHold(item QueueItem) bool {
	if s == nil {
		return false
	}
	s.providerKeyHoldMu.Lock()
	defer s.providerKeyHoldMu.Unlock()
	pins, held := s.providerKeyHolds[s.qualifiedRepo(item.Repo)]
	return pins[item.RequestedAdapter] || held && item.FundingHeld
}

// rememberProviderKeyHold notes a hold for the release check. whole says every
// item of repo with this adapter pin waits, not only the ones a stage already
// held.
func (s *Scheduler) rememberProviderKeyHold(repo, pin string, whole bool) {
	s.providerKeyHoldMu.Lock()
	defer s.providerKeyHoldMu.Unlock()
	if s.providerKeyHolds == nil {
		s.providerKeyHolds = map[string]map[string]bool{}
	}
	if s.providerKeyHolds[repo] == nil {
		s.providerKeyHolds[repo] = map[string]bool{}
	}
	if whole {
		s.providerKeyHolds[repo][pin] = true
	}
}

// CheckProviderKeyHolds retracts the cards whose decision is no longer needed
// (the plan reset, the cap was raised, a new key was stored, another process
// answered) and wakes the queue when a held repository is released. The
// daemon's minute tick, each autonomous cycle and each RunAuto poll call it;
// like ProviderKeyHeld, never under a lock or inside a verb.
func (s *Scheduler) CheckProviderKeyHolds() {
	if s == nil {
		return
	}
	s.reconcileProviderKeyChoices()
	s.providerKeyHoldMu.Lock()
	repos := make([]string, 0, len(s.providerKeyHolds))
	for r := range s.providerKeyHolds {
		repos = append(repos, r)
	}
	s.providerKeyHoldMu.Unlock()
	released := false
	for _, r := range repos {
		// Asked for work that met the gate: the widest hold decides the wake.
		if held, _ := s.providerKeyHeld(r, "", true); held {
			continue
		}
		s.providerKeyHoldMu.Lock()
		delete(s.providerKeyHolds, r)
		s.providerKeyHoldMu.Unlock()
		log.Printf("provider key: %s is no longer held for a funding decision", r)
		released = true
	}
	if released {
		s.NotifyPendingWake()
	}
}

// reconcileProviderKeyChoices withdraws every unanswered decision its scope no
// longer needs, and retracts the cards of decisions that are answered,
// withdrawn or ended. A source that cannot be read is not evidence of
// anything, so an error changes nothing.
func (s *Scheduler) reconcileProviderKeyChoices() {
	gate := s.providerKeyGateFor()
	if gate == nil || gate.scope == nil {
		return
	}
	scopes := map[string]*config.ProviderAPIKeyScope{}
	for _, p := range providerkey.Providers() {
		if sc := gate.scope(p); asksOperator(sc) && len(sc.UseFor.Repos) > 0 {
			scopes[p] = sc
		}
	}
	store := s.DecisionStore()
	cards, err := openProviderKeyChoices(store)
	if err != nil && len(scopes) > 0 {
		log.Printf("attention: list %q cards failed, none is retracted: %v", producerProviderKeyChoice, err)
	}
	if len(scopes) == 0 && len(cards) == 0 {
		return // a machine that never asks opens no ledger
	}
	ledger := gate.currentLedger(true)
	recs, err := ledger.Choices().Records()
	if err != nil {
		log.Printf("provider key: funding choices unreadable, no card is retracted: %v", err)
		return
	}
	var observed, unneeded []string
	for _, rec := range recs {
		if rec.Choice != "" || !rec.Waiting(gate.now()) {
			continue
		}
		if sc := scopes[rec.Provider]; sc != nil {
			// The decision depends on the scope, not on which of its
			// repositories asks, so the first one answers for all.
			grant := gate.resolveRecord(ledger, sc, rec.Provider, sc.UseFor.Repos[0], rec)
			if grant.Err != nil {
				log.Printf("provider key: a pending funding decision could not be checked, no card is retracted: %v", grant.Err)
				return
			}
			if grant.Decision.EpisodeKey == rec.Key() {
				observed = append(observed, providerKeyChoiceKey(rec.Episode))
				continue
			}
		}
		unneeded = append(unneeded, rec.Key())
	}
	if len(unneeded) > 0 {
		if err := ledger.Choices().Withdraw(unneeded, gate.now()); err != nil {
			log.Printf("provider key: could not withdraw a funding decision that is no longer needed: %v", err)
		}
	}
	// Retracting locks the store and reads every card, so ask only when a card
	// has lost its decision.
	if !slices.ContainsFunc(cards, func(c attention.DecisionRequest) bool { return !slices.Contains(observed, c.IdempotencyKey) }) {
		return
	}
	if n, err := store.AutoResolveUnobserved(producerProviderKeyChoice, observed); err != nil {
		log.Printf("attention: auto-resolve %q failed (fail-open): %v", producerProviderKeyChoice, err)
	} else if n > 0 {
		log.Printf("attention: retracted %d %q card(s): the decision is no longer needed", n, producerProviderKeyChoice)
	}
}

func openProviderKeyChoices(store *attention.Store) ([]attention.DecisionRequest, error) {
	if store == nil {
		return nil, nil
	}
	all, err := store.List(attention.ListFilter{})
	if err != nil {
		return nil, err
	}
	var out []attention.DecisionRequest
	for _, r := range all {
		if r.Producer == producerProviderKeyChoice {
			out = append(out, r)
		}
	}
	return out, nil
}

// raiseProviderKeyChoice raises the episode's card unless it is already open:
// one card per episode, however many stages wait on it. The hold stands without
// a card, so a card that could not be raised is logged. paused is as for
// BuildProviderKeyChoice.
func (s *Scheduler) raiseProviderKeyChoice(grant providerkey.Grant, repos, paused []string, at attention.Context) {
	if grant.Err != nil ||
		grant.Decision.Reason != providerkey.ReasonDecisionPending || grant.Decision.EpisodeKey == "" {
		return
	}
	store := s.DecisionStore()
	open, err := openProviderKeyChoices(store)
	if err != nil {
		log.Printf("attention: list %q cards failed, raising anyway: %v", producerProviderKeyChoice, err)
	}
	for _, r := range open {
		if r.Fingerprint == grant.Decision.EpisodeKey {
			return
		}
	}
	req := BuildProviderKeyChoice(grant, providerKeyScopeRepos(repos, at.Repo), paused, at)
	id := raiseThrough(store, req)
	if id == "" {
		log.Printf("provider key: the pending decision %s has no card: the workspace's attention store could not be used (workspace root %q)",
			grant.Decision.EpisodeKey, s.workspaceRoot)
		return
	}
	choices := make([]string, 0, len(req.Options))
	for _, o := range req.Options {
		choices = append(choices, o.ID)
	}
	log.Printf("provider key: a funding decision is needed; see `nightgauge attention list`, answer with "+
		"`nightgauge attention resolve %s --option <%s>`", id, strings.Join(choices, "|"))
}

// raisePlanPauseChoice asks which source to use for a plan pause that holds
// autonomous dispatch (#4425), so the question does not wait for a stage that
// the pause keeps from starting. The scope and the episode are the provider's,
// so the first asking repository opens the decision for all. It does file and
// keychain I/O; callers must not hold as.mu or s.mu.
func (s *Scheduler) raisePlanPauseChoice(v planPauseView) {
	if len(v.asks) == 0 {
		return
	}
	gate, first := s.providerKeyGateFor(), v.asks[0]
	sc := gate.scope(planPauseProvider)
	grant := gate.resolveRecord(gate.currentLedger(true), sc, planPauseProvider, first.repo,
		providerkey.ChoiceRecord{EstimateUSD: first.estimateUSD})
	if grant.Err != nil {
		// Never carries key material: choice-store and keychain errors only.
		log.Printf("provider key: the plan pause could not ask for a funding decision: %v", grant.Err)
		return
	}
	if !pendingPlanDecision(grant) {
		return // answered, or no longer needed, since the survey
	}
	s.raiseProviderKeyChoice(grant, sc.UseFor.Repos, v.uncovered, attention.Context{Repo: first.repo})
	for _, a := range v.asks {
		s.rememberProviderKeyHold(a.repo, "", true)
	}
}

func providerKeyChoiceKey(e providerkey.Episode) string {
	return producerProviderKeyChoice + ":" + e.ID()
}

// BuildProviderKeyChoice is the card of one episode awaiting the operator.
// Pure, like the other builders. It names the key by fingerprint only. at
// carries the repository, issue, run and stage that met the decision. paused
// names the repositories a plan pause holds, nil when a stage asks.
func BuildProviderKeyChoice(g providerkey.Grant, repos, paused []string, at attention.Context) attention.DecisionRequest {
	ep, d := *g.Decision.Episode, g.Decision
	option := func(id, label string, style attention.OptionStyle) attention.Option {
		return attention.Option{ID: id, Label: label, Verb: attention.VerbProviderKeyChoose, Style: style}
	}
	left := max(d.CapUSD-d.SpentUSD, 0)
	req := attention.DecisionRequest{
		IdempotencyKey: providerKeyChoiceKey(ep),
		Kind:           attention.KindChoose,
		Severity:       attention.SeverityBlockingRun,
		Producer:       producerProviderKeyChoice,
		Standing:       true,
		Fingerprint:    d.EpisodeKey,
		DefaultAction:  attention.ExpireNoop,
		Context:        at,
	}
	req.Context.CostSoFarUSD = d.SpentUSD
	req.Context.TraceRef = runTraceRef(at.RunID)
	held := fmt.Sprintf("Held until you choose: %s. Nothing is recorded as failed.", strings.Join(repos, ", "))
	if ep.Kind == providerkey.EpisodePlan {
		reset := ep.ResetsAt.UTC().Format(time.RFC3339)
		if len(paused) > 0 {
			held += fmt.Sprintf(" New autonomous dispatch is paused on the %s plan in: %s.", ep.Provider, strings.Join(paused, ", "))
		}
		req.Title = fmt.Sprintf("%s plan limit reached (%s): use the stored API key or wait?", ep.Provider, ep.Bucket)
		req.Body = fmt.Sprintf("The %s subscription's plan bucket %s is at its limit and resets at %s.\n\n"+
			"- Stored API key %s: $%.2f left ($%.2f recorded of a $%.2f cap).\n"+
			"- Subscription: usable again at the reset.\n\n"+
			"%s Either choice ends at the reset; then stages run on the subscription again.",
			ep.Provider, ep.Bucket, reset, g.Fingerprint, left, d.SpentUSD, d.CapUSD, held)
		req.Context.Blocker = "plan limit " + ep.Bucket + " until " + reset
		req.Options = []attention.Option{
			option(providerkey.ChoiceUseKey, "Use the stored key", attention.StylePrimary),
			option(providerkey.ChoiceWait, "Wait for the reset", attention.StyleDefault),
		}
		req.ExpiresAt = ep.ResetsAt.UTC().Format(time.RFC3339Nano)
		return req
	}
	why := "it is marked exhausted (the provider rejected a stage for billing)"
	if d.KeyReason == providerkey.ReasonCapReached {
		why = "its recorded spend plus the next stage's estimate reaches the cap"
	}
	req.Title = fmt.Sprintf("Stored %s API key %s is spent: use the subscription or halt?", ep.Provider, ep.Fingerprint)
	req.Body = fmt.Sprintf("The stored %s API key %s can no longer be used: %s. Recorded spend $%.2f of a $%.2f cap.\n\n"+
		"- Subscription: stages run on the adapter's default login.\n"+
		"- Halt: dispatch stops for the scope until you resume it, as under `on_exhausted: halt`.\n\n"+
		"%s The choice stays with this key: it applies whenever the key is spent, and a new key is asked about again.",
		ep.Provider, ep.Fingerprint, why, d.SpentUSD, d.CapUSD, held)
	req.Context.Blocker = "provider key " + string(d.KeyReason)
	req.Options = []attention.Option{
		option(providerkey.ChoiceUseSubscription, "Use the subscription", attention.StylePrimary),
		option(providerkey.ChoiceHalt, "Halt", attention.StyleDefault),
	}
	req.ExpiresAt = standingExpiry()
	return req
}

// ExecuteProviderKeyChoice is the only implementation of the
// providerKey.choose verb. The episode is the persisted card's fingerprint and
// the choice is the declared option's id, so a surface can name neither.
func ExecuteProviderKeyChoice(store *providerkey.ChoiceStore, req *attention.DecisionRequest, opt attention.Option, now time.Time) error {
	switch {
	case opt.Verb != attention.VerbProviderKeyChoose:
		return fmt.Errorf("%s: wrong verb %q", attention.VerbProviderKeyChoose, opt.Verb)
	case len(opt.Args) != 0:
		return fmt.Errorf("%s: %w", attention.VerbProviderKeyChoose, attention.ErrVerbArgsNotAccepted)
	case req == nil || req.Producer != producerProviderKeyChoice:
		return fmt.Errorf("%s: the request is not a funding decision", attention.VerbProviderKeyChoose)
	}
	return store.Answer(req.Fingerprint, opt.ID, now)
}

// ChooseProviderKey records a card's answer in the scheduler's own choice
// store. It runs inside a verb, so it does no attention I/O.
func (s *Scheduler) ChooseProviderKey(req *attention.DecisionRequest, opt attention.Option) error {
	gate := s.providerKeyGateFor()
	if gate == nil {
		return fmt.Errorf("%s: scheduler not configured", attention.VerbProviderKeyChoose)
	}
	return ExecuteProviderKeyChoice(gate.currentLedger(true).Choices(), req, opt, gate.now())
}
