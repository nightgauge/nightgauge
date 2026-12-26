package orchestrator

import (
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/keychain"
	"github.com/nightgauge/nightgauge/internal/providerkey"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"
)

// providerKeyGate is the scheduler's use of the providerkey package: before a
// stage it decides whether the stage gets the keychain-stored key (only on an
// adapter in use_for.adapters, #4225), and after
// it books the stage's cost to the key's ledger.
type providerKeyGate struct {
	// scope returns the machine-tier scope for a provider, nil for none.
	scope    func(provider string) *config.ProviderAPIKeyScope
	resolver *providerkey.Resolver
	// openLedger opens the machine ledger on the first stage a scope
	// selects, so a machine with no scope never creates the directory. A
	// failed open is retried on the next in-scope stage; until one succeeds
	// a run in scope takes the scope's on_exhausted path, because spend that
	// cannot be recorded cannot be capped.
	openLedger func() (*providerkey.Ledger, error)
	ledgerMu   sync.Mutex
	ledger     *providerkey.Ledger
	// reserveMu serialises decide-and-reserve, so concurrent stages on one
	// key cannot each pass the cap on the same recorded spend. reserved holds
	// the estimates of granted stages still running, per provider: they count
	// against the cap until RecordSpend, RecordUnsettled or Release books them
	// out.
	reserveMu sync.Mutex
	reserved  map[string]float64
	// onDecide, when set, observes the adapter each stage was decided for.
	// Tests only; nil in production.
	onDecide func(adapter, repo, stage string)
}

// newProviderKeyGate builds a gate reading scopes through load, over the OS
// keychain and the machine ledger. Neither is touched here.
func newProviderKeyGate(load func(provider string) (*config.ProviderAPIKeyScope, error)) *providerKeyGate {
	return &providerKeyGate{
		scope: func(provider string) *config.ProviderAPIKeyScope {
			sc, err := load(provider)
			if err != nil {
				log.Printf("provider key: machine-tier provider scope unreadable or invalid, no stored key is used: %v", err)
				return nil
			}
			return sc
		},
		resolver: providerkey.NewResolver(nil),
		openLedger: func() (*providerkey.Ledger, error) {
			dir, err := providerkey.DefaultDir()
			if err != nil {
				return nil, err
			}
			return providerkey.Open(dir)
		},
	}
}

// currentLedger returns the open ledger, opening it when open is true and it
// is not open yet.
func (g *providerKeyGate) currentLedger(open bool) *providerkey.Ledger {
	g.ledgerMu.Lock()
	defer g.ledgerMu.Unlock()
	if g.ledger == nil && open && g.openLedger != nil {
		l, err := g.openLedger()
		if err != nil {
			log.Printf("provider key: spend ledger unavailable, a stored key is not used: %v", err)
			return nil
		}
		g.ledger = l
	}
	return g.ledger
}

// stageKeyDecision is decideStage's result. mapped is false for an adapter no
// key provider serves; withheld says the scope refused the stage before the
// keychain or the ledger was read.
type stageKeyDecision struct {
	grant    providerkey.Grant
	scope    *config.ProviderAPIKeyScope
	mapped   bool
	withheld bool
}

// decideStage applies the gate's rules to one stage: the adapter's provider,
// the scope's `enabled` toggle and adapter list, then resolve. BeforeStage and
// the plan-pause coverage check (#4387) share it, so they cannot disagree.
// estimate is called only for a run the scope selects.
func (g *providerKeyGate) decideStage(adapterName, repo string, estimate func() float64,
	resolve func(ledger *providerkey.Ledger, sc *config.ProviderAPIKeyScope, provider string, est float64) providerkey.Grant) stageKeyDecision {
	provider, ok := providerkey.ProviderForAdapter(adapterName)
	if !ok {
		return stageKeyDecision{}
	}
	sc := g.scope(provider)
	d := stageKeyDecision{scope: sc, mapped: true}
	// #4232, #4225: a switched-off key or an adapter that is not opted in is
	// refused before the keychain or the ledger is read. The provider's env
	// var, when set, still wins through resolve below.
	if sc.InScope(repo) && (!sc.Enabled || !sc.AllowsAdapter(adapterName)) && !g.providerEnvSet(provider) {
		d.withheld = true
		d.grant = providerkey.Grant{Provider: provider, Decision: providerkey.Decision{
			Reason: providerkey.ReasonDisabled, OnExhausted: sc.Mode(), CapUSD: sc.CapUSD()}}
		if sc.Enabled {
			d.grant.Decision.Reason = providerkey.ReasonAdapterNotOptedIn
			if p, ok := keychain.LookupProvider(provider); ok {
				d.grant.EnvVar = p.EnvVar
			}
		}
		return d
	}
	est := 0.0
	var ledger *providerkey.Ledger
	if sc.InScope(repo) {
		ledger = g.currentLedger(true)
		if estimate != nil {
			est = estimate()
		}
	}
	d.grant = resolve(ledger, sc, provider, est)
	return d
}

// decideAndReserve resolves one stage and reserves a grant's estimate under one
// lock, opening the funding decision the stage may wait on.
func (g *providerKeyGate) decideAndReserve(ledger *providerkey.Ledger, sc *config.ProviderAPIKeyScope, provider, repo string, est float64) providerkey.Grant {
	g.reserveMu.Lock()
	defer g.reserveMu.Unlock()
	grant := g.decide(ledger, sc, provider, repo, est, g.reserved[provider])
	if grant.Granted() {
		if g.reserved == nil {
			g.reserved = map[string]float64{}
		}
		g.reserved[provider] += est
		grant.ReservedUSD = est
	}
	return grant
}

// BeforeStage decides one stage and returns the scope's repositories, which a
// halt pauses. estimate is called only for a run the scope selects. A stage in
// a scope whose `enabled` toggle is false is refused with disabled and runs on
// its default login (#4232). A stage whose adapter is not in the scope's
// use_for.adapters (default claude, claude-sdk) is refused with
// adapter_not_opted_in and runs on its default login (#4225). An adapter
// that maps to no key provider is logged once per stage when any provider
// scope is configured (#4174), so an unresolved adapter is never silent.
func (g *providerKeyGate) BeforeStage(adapterName, repo, stage string, estimate func() float64) (providerkey.Grant, []string) {
	if g == nil {
		return providerkey.Grant{}, nil
	}
	if g.onDecide != nil {
		g.onDecide(adapterName, repo, stage)
	}
	d := g.decideStage(adapterName, repo, estimate,
		func(ledger *providerkey.Ledger, sc *config.ProviderAPIKeyScope, provider string, est float64) providerkey.Grant {
			return g.decideAndReserve(ledger, sc, provider, repo, est)
		})
	if !d.mapped {
		if g.anyScope() {
			why := "maps to no key provider"
			if adapterName == "" {
				why = "unresolved"
			}
			log.Printf("provider key: no stored key considered for %s in %s: adapter %q %s", stage, repo, adapterName, why)
		}
		return providerkey.Grant{}, nil
	}
	grant, sc, provider := d.grant, d.scope, d.grant.Provider
	if d.withheld {
		if grant.Decision.Reason == providerkey.ReasonDisabled {
			log.Printf("provider key: no stored %s key for %s in %s: the API-key toggle is off (provider.%s.api_key.enabled is false); it runs on the adapter's default login",
				provider, stage, repo, provider)
		} else {
			log.Printf("provider key: no stored %s key for %s in %s: adapter %q is not in provider.%s.api_key.use_for.adapters (%s); it runs on the adapter's default login",
				provider, stage, repo, adapterName, provider, strings.Join(sc.EffectiveAdapters(), ", "))
		}
		return grant, append([]string(nil), sc.UseFor.Repos...)
	}
	if pl := grant.Decision.PlanLimit; grant.Granted() && pl != nil {
		// #4244: names the bucket and its reset, never the key.
		log.Printf("provider key: %s stored key %s used for %s in %s: plan bucket %s is at its limit until %s (prefer: subscription, on_plan_exhausted: %s)",
			provider, grant.Fingerprint, stage, repo, pl.Bucket, pl.ResetsAt.UTC().Format(time.RFC3339), sc.PlanExhaustedMode())
	}
	if grant.Err != nil {
		// Never carries key material: keychain and ledger errors only.
		log.Printf("provider key: %s stored key not used for %s (%s): %v", provider, repo, grant.Decision.Reason, grant.Err)
	} else if !grant.Granted() && !grant.Unusable() && !grant.Holds() && (sc != nil || g.anyScope()) {
		// no_scope and out_of_scope were silent (#4187); an unusable key is
		// logged by applyProviderKeyGrant, with the stage.
		log.Printf("provider key: no stored key for %s in %s: adapter %q %s %s", stage, repo, adapterName, provider, grant.Decision.Reason)
	}
	var repos []string
	if sc != nil {
		repos = append(repos, sc.UseFor.Repos...)
	}
	return grant, repos
}

// providerEnvSet reports whether provider's environment variable is set, read
// through the resolver's Getenv: a set variable wins over any scope.
func (g *providerKeyGate) providerEnvSet(provider string) bool {
	p, ok := keychain.LookupProvider(provider)
	if !ok {
		return false
	}
	getenv := os.Getenv
	if g.resolver != nil && g.resolver.Getenv != nil {
		getenv = g.resolver.Getenv
	}
	return strings.TrimSpace(getenv(p.EnvVar)) != ""
}

// anyScope reports whether any key provider has a scope configured.
func (g *providerKeyGate) anyScope() bool {
	for _, p := range providerkey.Providers() {
		if g.scope(p) != nil {
			return true
		}
	}
	return false
}

// keyGateAdapter predicts the adapter an extension-run (IPC) stage will use,
// for the provider-key gate only (#4174): the extension resolves its adapter
// itself, so the Go side has none. Precedence, best evidence first: the
// dispatch pin, the adapter the extension reported for this stage's previous
// attempt, the shared config chain, then the extension's default "claude".
// A predicted claude is refused the key unless use_for.adapters opts claude in
// (#4225), so an IPC stage gets the key by default only when the pin, the
// runtime record or the config names claude-sdk.
// Predicting claude for a stage the extension runs on another adapter is safe:
// the extension withholds the env and the withhold path books nothing. The
// reverse (predicting a non-key adapter for a stage that runs claude) sends no
// key; BeforeStage's log line and doctor's NGD053 report it.
func keyGateAdapter(runtime *state.RuntimeState, stage, pin string, cfg *config.Config, getenv func(string) string) (adapter, source string) {
	norm := func(a string) string {
		a = strings.TrimSpace(a)
		if a == "claude-headless" {
			return "claude"
		}
		return a
	}
	if a := norm(pin); a != "" {
		return a, "pin"
	}
	if runtime != nil {
		if a := norm(runtime.StageAdapter(state.PipelineStage(stage))); a != "" {
			return a, "runtime"
		}
	}
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	if r := config.ResolveStageAdapter(cfg, stage, getenv); norm(r.Adapter) != "" {
		return norm(r.Adapter), r.Source
	}
	return "claude", "default"
}

// RecordSpend books a granted stage's cost to its key, whatever the stage's
// outcome. A stage that did not receive the key books nothing.
func (g *providerKeyGate) RecordSpend(grant providerkey.Grant, runID, repo, stage string, costUSD float64) {
	if g == nil || !grant.Granted() {
		return
	}
	defer g.Release(grant)
	l := g.currentLedger(false)
	if l == nil {
		return
	}
	if err := l.Record(grant.Fingerprint, runID, repo, stage, costUSD); err != nil {
		log.Printf("provider key %s: could not record $%.4f for %s %s: %v", grant.Fingerprint, costUSD, repo, stage, err)
	}
}

// RecordUnsettled ends a grant nobody settled (#4240): it books the grant's
// estimate to its key as unsettled, then releases the reservation. It returns
// the amount booked, zero when nothing could be recorded, so a late settle never
// takes back an estimate the ledger does not hold.
func (g *providerKeyGate) RecordUnsettled(grant providerkey.Grant, grantID, runID, repo, stage string) (bookedUSD float64) {
	if g == nil || !grant.Granted() {
		return 0
	}
	defer g.Release(grant)
	l := g.currentLedger(false)
	if l == nil {
		return 0
	}
	if err := l.RecordUnsettled(grant.Fingerprint, grantID, runID, repo, stage, grant.ReservedUSD); err != nil {
		log.Printf("provider key %s: could not record the unsettled $%.4f estimate for %s %s: %v", grant.Fingerprint, grant.ReservedUSD, repo, stage, err)
		return 0
	}
	return grant.ReservedUSD
}

// CorrectUnsettled replaces the bookedUSD RecordUnsettled returned with the
// stage's reported cost. The reservation was released with the booking, so this
// must not release one: that would take another stage's.
func (g *providerKeyGate) CorrectUnsettled(fp, grantID string, costUSD, bookedUSD float64) {
	if g == nil || fp == "" {
		return
	}
	l := g.currentLedger(false)
	if l == nil {
		return
	}
	if err := l.CorrectUnsettled(fp, grantID, costUSD, bookedUSD); err != nil {
		log.Printf("provider key %s: could not correct the unsettled $%.4f estimate to $%.4f: %v", fp, bookedUSD, costUSD, err)
	}
}

// Release returns a granted stage's reservation. RecordSpend and
// RecordUnsettled call it; a path
// that ends the stage without booking its cost calls it directly.
func (g *providerKeyGate) Release(grant providerkey.Grant) {
	if g == nil || !grant.Granted() || grant.ReservedUSD == 0 {
		return
	}
	g.reserveMu.Lock()
	defer g.reserveMu.Unlock()
	g.reserved[grant.Provider] -= grant.ReservedUSD
	if g.reserved[grant.Provider] <= 1e-9 {
		delete(g.reserved, grant.Provider)
	}
}

// MarkBillingRejected marks a granted stage's key exhausted at once: the
// provider rejected the stage for billing (#3761), whatever the ledger says.
// A stage that did not receive the key marks nothing.
func (g *providerKeyGate) MarkBillingRejected(grant providerkey.Grant, repo, stage string) {
	if g == nil || !grant.Granted() {
		return
	}
	g.MarkFingerprintBillingRejected(grant.Fingerprint, repo+" "+stage)
}

// MarkFingerprintBillingRejected marks the key with fingerprint fp exhausted
// after a billing rejection (#3925). It is the one writer of that mark: the
// scheduler reaches it with a live grant, the completion path with the
// fingerprint recorded on the run. The ledger keeps the first reason, so a
// second mark for the same rejection is harmless.
func (g *providerKeyGate) MarkFingerprintBillingRejected(fp, what string) {
	if g == nil || fp == "" {
		return
	}
	l := g.currentLedger(true)
	if l == nil {
		return
	}
	if err := l.MarkExhausted(fp, TerminalKindProviderBilling); err != nil {
		log.Printf("provider key %s: could not mark exhausted after a billing rejection: %v", fp, err)
		return
	}
	log.Printf("provider key %s: marked exhausted — the provider rejected %s for billing", fp, what)
}

// providerKeyScopeRepos is a key's scope as the repositories a halt pauses:
// a sorted, de-duplicated copy that always includes repo. Entries are matched
// as config.ProviderAPIKeyScope.InScope matches them — trimmed and
// case-insensitive — and an entry naming repo is replaced by repo's own
// spelling, so the halt lands on the key the dispatcher reads.
func providerKeyScopeRepos(scope []string, repo string) []string {
	repo = strings.TrimSpace(repo)
	seen := map[string]bool{}
	var repos []string
	add := func(r string) {
		r = strings.TrimSpace(r)
		if r == "" {
			return
		}
		if repo != "" && strings.EqualFold(r, repo) {
			r = repo
		}
		k := strings.ToLower(r)
		if seen[k] {
			return
		}
		seen[k] = true
		repos = append(repos, r)
	}
	add(repo)
	for _, r := range scope {
		add(r)
	}
	sort.Strings(repos)
	return repos
}

// providerKeyGateFor returns the scheduler's gate, built on first use. Both
// runners deliver a grant (#3856); a stage that reports the key withheld
// (StageRunResult.ProviderEnvWithheld) has its reservation released and books
// no spend. The scope is read from the machine tier alone (#4187): the gate is
// built once, so a scope read through the first caller's workspace root made
// every later stage depend on that root's project config, and a root with
// none (the autonomous workspace root) returned no scope at all.
func (s *Scheduler) providerKeyGateFor() *providerKeyGate {
	if s == nil {
		return nil
	}
	s.providerKeyOnce.Do(func() {
		if s.providerKey == nil {
			s.providerKey = newProviderKeyGate(config.MachineProviderKeyScope)
		}
	})
	return s.providerKey
}

// OnProviderKeyHalt installs the callback that halts dispatch for a
// repository when a stored key under on_exhausted: halt is unusable (#3852).
// The autonomous scheduler wires it to PauseRepo.
func (s *Scheduler) OnProviderKeyHalt(fn func(repo, reason string, issue int, stage string)) {
	if s == nil {
		return
	}
	s.onProviderKeyHalt = fn
}

// haltTagProviderKey is the PauseRepo trigger for a provider-key halt.
const haltTagProviderKey = "providerKeyExhausted"

// applyProviderKeyGrant records the gate's outcome on the run and reports
// whether the stage must not be dispatched. A halt pauses every repository in
// the key's scope and raises the card; the caller books the stage. A hold
// (grant.Holds, #4245) also stops the stage, but the caller books a deferral:
// nothing is recorded on the run and no repository is paused.
func (s *Scheduler) applyProviderKeyGrant(grant providerkey.Grant, scope []string, item types.BoardItem, runtime *state.RuntimeState, stage state.PipelineStage) (halt bool, reason string) {
	repos := providerKeyScopeRepos(scope, item.Repo)
	runID := ""
	if runtime != nil {
		runID = runtime.RunID
	}
	if grant.Holds() {
		s.raiseProviderKeyChoice(grant, repos, nil, attention.Context{Repo: item.Repo, Issue: item.Number, RunID: runID, Stage: string(stage)})
		s.rememberProviderKeyHold(s.qualifiedRepo(item.Repo), "", false)
		reason = providerKeyHoldText(grant)
		log.Printf("#%d: %s is held — %s", item.Number, stage, reason)
		return true, reason
	}
	// A stage withheld the key for its adapter (#4225), because the operator
	// turned the key off (#4232) or because prefer: subscription kept it on
	// the subscription (#4244) is recorded with its reason and no auth, so the
	// run record and doctor can name it.
	if runtime != nil && (grant.Auth != providerkey.AuthNone ||
		grant.Decision.Reason == providerkey.ReasonAdapterNotOptedIn ||
		grant.Decision.Reason == providerkey.ReasonDisabled ||
		grant.Decision.Reason == providerkey.ReasonPreferSubscription) {
		runtime.RecordProviderAuth(stage, string(grant.Auth), grant.Fingerprint, providerKeyRecordReason(grant), grant.Provider, repos)
	}
	if !grant.Unusable() {
		return false, ""
	}
	reason = providerKeyRefusalText(grant)
	if !grant.Halts() {
		log.Printf("#%d: %s — %s runs on the adapter's default login (on_exhausted: %s)", item.Number, reason, stage, grant.Decision.OnExhausted)
		return false, ""
	}
	if s.onProviderKeyHalt != nil {
		for _, r := range repos {
			s.onProviderKeyHalt(r, reason, item.Number, string(stage))
		}
	}
	s.raiseAttention(BuildProviderKeyExhausted(grant, repos, item.Repo, item.Number, runID, string(stage)))
	return true, reason
}

// providerKeyRecordReason is the run record's reason: empty for an ordinary
// grant and for the environment's key, plan_exhausted for a grant the
// subscription's plan limit called for (#4244), and operator_choice for a
// stage on the source the operator chose on a card (#4245).
func providerKeyRecordReason(g providerkey.Grant) string {
	switch g.Decision.OperatorChoice {
	case providerkey.ChoiceUseKey, providerkey.ChoiceUseSubscription:
		return string(providerkey.ReasonOperatorChoice)
	}
	if g.Granted() && g.Decision.Reason == providerkey.ReasonPlanExhausted {
		return string(providerkey.ReasonPlanExhausted)
	}
	if g.Granted() || g.Auth == providerkey.AuthEnv {
		return ""
	}
	return string(g.Decision.Reason)
}

// providerKeyRefusalText names the key, the reason, the spend and the cap.
// It carries the fingerprint, never the key.
func providerKeyRefusalText(g providerkey.Grant) string {
	return fmt.Sprintf("stored %s API key %s is unusable (%s): $%.2f recorded of a $%.2f cap",
		g.Provider, g.Fingerprint, g.Decision.Reason, g.Decision.SpentUSD, g.Decision.CapUSD)
}

const producerProviderKeyExhausted = "provider-key-exhausted"

// BuildProviderKeyExhausted is the card for a stored provider key under
// on_exhausted: halt that can no longer be used. Pure, like the other
// builders. It names the key's fingerprint, the recorded spend, the cap, the
// reason and every repository whose dispatch it halted.
func BuildProviderKeyExhausted(g providerkey.Grant, repos []string, repo string, issue int, runID, stage string) attention.DecisionRequest {
	what := map[providerkey.Reason]string{
		providerkey.ReasonExpired:          "it is past its expires date",
		providerkey.ReasonExhausted:        "it is marked exhausted (the provider rejected a stage for billing)",
		providerkey.ReasonCapReached:       "its recorded spend plus the next stage's estimate reaches the cap",
		providerkey.ReasonLedgerUnreadable: "its spend ledger could not be read, so the cap cannot be checked",
	}[g.Decision.Reason]
	return attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("%s:%s:%s", producerProviderKeyExhausted, g.Provider, g.Fingerprint),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("Stored %s API key %s exhausted — dispatch halted", g.Provider, g.Fingerprint),
		Body: fmt.Sprintf("The stored %s API key %s can no longer be used: %s. Recorded spend $%.2f of a $%.2f cap.\n\n"+
			"Halted repositories: %s (stopped before %s on %s#%d).\n\n"+
			"Next: %s; then resume the halted repositories.",
			g.Provider, g.Fingerprint, what, g.Decision.SpentUSD, g.Decision.CapUSD,
			strings.Join(repos, ", "), stage, repo, issue, providerKeyNextStep(g)),
		Producer: producerProviderKeyExhausted,
		Context: attention.Context{Repo: repo, Issue: issue, RunID: runID, Stage: stage,
			CostSoFarUSD: g.Decision.SpentUSD, Blocker: "provider key " + string(g.Decision.Reason), TraceRef: runTraceRef(runID)},
		Options: []attention.Option{
			noopOption("acknowledged", "Acknowledged"),
		},
		DefaultAction: "acknowledged",
		ExpiresAt:     expiryFromNow(24 * time.Hour),
		Steer:         &attention.Steer{Enabled: true, Hint: "Note what you changed before resuming the repositories"},
	}
}

// providerKeyNextStep is the card's remedy for the refusal reason.
func providerKeyNextStep(g providerkey.Grant) string {
	switch g.Decision.Reason {
	case providerkey.ReasonExhausted:
		return fmt.Sprintf("the exhausted mark is kept for this key's fingerprint, so raising the cap does not clear it: "+
			"add credit and store the key again, or a new one, with `nightgauge auth provider set %s` "+
			"(a new key has a new fingerprint), or set `on_exhausted: fallback`", g.Provider)
	case providerkey.ReasonLedgerUnreadable:
		return "repair or remove the unreadable spend ledger (provider-spend/ledger.json under the machine state directory), " +
			"or set `on_exhausted: fallback`"
	default:
		return fmt.Sprintf("raise `provider.%s.api_key.budget_usd` or `expires` in the machine-tier config, store a new key "+
			"with `nightgauge auth provider set %s`, or set `on_exhausted: fallback`", g.Provider, g.Provider)
	}
}

// providerKeyState is the scheduler's lazily built gate.
type providerKeyState struct {
	providerKeyOnce   sync.Once
	providerKey       *providerKeyGate
	onProviderKeyHalt func(repo, reason string, issue int, stage string)

	// providerKeyHolds are the repositories last seen waiting on a funding
	// decision (#4245), each with the adapter pins ("" for none) whose items
	// all wait; CheckProviderKeyHolds wakes the queue when one clears.
	providerKeyHoldMu sync.Mutex
	providerKeyHolds  map[string]map[string]bool
	// decisionStore is the attention store DecisionStore opens when none was
	// injected.
	decisionStoreOnce sync.Once
	decisionStore     *attention.Store
	// providerKeyDeferrals maps a run id to the hold that deferred it, for the
	// completion callback: a held stage records no error on the run.
	providerKeyDeferrals sync.Map
}
