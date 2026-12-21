package providerkey

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/keychain"
	"github.com/nightgauge/nightgauge/internal/usagestore"
)

// Reason says why a stored key was or was not granted to a stage.
type Reason string

const (
	// ReasonGranted: the stage receives the stored key.
	ReasonGranted Reason = "granted"
	// ReasonNoScope: the machine tier has no provider.<name>.api_key scope.
	ReasonNoScope Reason = "no_scope"
	// ReasonOutOfScope: the run's repository is not in use_for.repos.
	ReasonOutOfScope Reason = "out_of_scope"
	// ReasonDisabled: the machine tier has a scope for the provider, but its
	// `enabled` toggle is false (#4232) — the operator turned the stored key
	// off, so no stage gets it whatever the rest of the scope says. Like
	// ReasonAdapterNotOptedIn it is not Unusable(): the key itself is fine,
	// so on_exhausted never applies.
	ReasonDisabled Reason = "disabled"
	// ReasonNoStoredKey: in scope, but the keychain holds no key.
	ReasonNoStoredKey Reason = "no_stored_key"
	// ReasonExpired: past the scope's expires date.
	ReasonExpired Reason = "expired"
	// ReasonExhausted: the ledger marks the key exhausted (a provider billing
	// rejection, #3761).
	ReasonExhausted Reason = "exhausted"
	// ReasonCapReached: recorded spend plus the stage estimate reaches
	// budget_usd.
	ReasonCapReached Reason = "cap_reached"
	// ReasonLedgerUnreadable: the ledger could not be read, so the spend is
	// unknown and the key is not used.
	ReasonLedgerUnreadable Reason = "ledger_unreadable"
	// ReasonNotDelivered: the key was granted, but the stage reported it did
	// not receive it (#3856), so it ran on the adapter's default login and no
	// spend is booked to the key.
	ReasonNotDelivered Reason = "not_delivered"
	// ReasonAdapterNotOptedIn: in scope, but the stage's adapter is not in
	// use_for.adapters (#4225), so it runs on the adapter's default login. It
	// is not Unusable(): the key is fine, so on_exhausted never applies.
	ReasonAdapterNotOptedIn Reason = "adapter_not_opted_in"
	// ReasonPreferSubscription: the scope says prefer: subscription and no
	// plan bucket calls for the key (#4244), so the stage runs on the
	// adapter's default login and the keychain is not read. It is not
	// Unusable(): the key is fine, so on_exhausted never applies.
	ReasonPreferSubscription Reason = "prefer_subscription"
	// ReasonPlanExhausted: a grant. The scope says prefer: subscription with
	// on_plan_exhausted: use_key and a subscription plan bucket is at its
	// limit (#4244), so the stage receives the stored key under every usual
	// condition (expiry, exhausted mark, cap).
	ReasonPlanExhausted Reason = "plan_exhausted"
)

// Unusable reports whether r is a reason the scope's on_exhausted mode
// applies to: the run is in scope and a key exists, but it may not be used.
func (r Reason) Unusable() bool {
	switch r {
	case ReasonExpired, ReasonExhausted, ReasonCapReached, ReasonLedgerUnreadable:
		return true
	}
	return false
}

// ProviderForAdapter returns the provider whose stored key adapter may be
// handed, and false for an adapter that is never handed one. The scheduler's
// gate and the doctor's auth section both read it (#3853). The map itself is
// config's, the one source of truth (#4225).
func ProviderForAdapter(adapter string) (string, bool) {
	return config.ProviderKeyAdapterProvider(adapter)
}

// Providers returns the distinct providers any adapter may be handed a key
// for, sorted.
func Providers() []string {
	return config.ProviderKeyProviders()
}

// DecisionInput is everything Decide reads. It holds no key material.
type DecisionInput struct {
	Scope       *config.ProviderAPIKeyScope
	Repo        string
	Now         time.Time
	SpentUSD    float64
	Exhausted   bool
	EstimateUSD float64
}

// Decision is Decide's answer.
type Decision struct {
	Allowed     bool
	Reason      Reason
	OnExhausted string
	SpentUSD    float64
	CapUSD      float64
	// PlanLimit is the subscription bucket at its limit behind a
	// plan-driven grant (ReasonPlanExhausted), nil otherwise (#4244).
	PlanLimit *PlanLimit
}

// PlanLimit is one subscription plan bucket at its usage limit (#4244).
type PlanLimit struct {
	// Bucket is the vendor's bucket name ("five_hour", "seven_day").
	Bucket string
	// ResetsAt is when the bucket refills; the plan episode ends then.
	ResetsAt time.Time
}

// planBucketRE is the shape of a vendor plan bucket name ("five_hour").
var planBucketRE = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)

// AccountPlanLimits returns provider's subscription plan buckets at their
// limit at now, read from the account's rate-limit store (#4244). Only the
// anthropic provider has plan state; any other provider, and a store that is
// missing or unreadable, has none.
func AccountPlanLimits(provider string, now time.Time) []PlanLimit {
	if provider != "anthropic" {
		return nil
	}
	store, err := usagestore.ForAccount()
	if err != nil {
		return nil
	}
	var out []PlanLimit
	for _, r := range store.LimitedBuckets(now) {
		if !planBucketRE.MatchString(r.RateLimitType) {
			continue // the name reaches logs and doctor output: never an arbitrary string
		}
		out = append(out, PlanLimit{Bucket: r.RateLimitType, ResetsAt: time.Unix(r.ResetsAt, 0).UTC()})
	}
	return out
}

// Decide is the pure scope/toggle/expiry/cap policy. The order is fixed:
// scope, then the enabled toggle (#4232), then expiry, then the exhausted
// mark, then the cap. A stage is refused the key when spent + estimate >=
// budget_usd, so a cap of 0 grants nothing.
func Decide(in DecisionInput) Decision {
	d := Decision{OnExhausted: in.Scope.Mode(), SpentUSD: in.SpentUSD, CapUSD: in.Scope.CapUSD()}
	est := in.EstimateUSD
	if est < 0 || math.IsNaN(est) || math.IsInf(est, 0) {
		est = 0
	}
	switch {
	case in.Scope == nil:
		d.Reason = ReasonNoScope
	case !in.Scope.InScope(in.Repo):
		d.Reason = ReasonOutOfScope
	case !in.Scope.Enabled:
		d.Reason = ReasonDisabled
	case in.Scope.Expired(in.Now):
		d.Reason = ReasonExpired
	case in.Exhausted:
		d.Reason = ReasonExhausted
	case in.Scope.BudgetUSD == nil || in.SpentUSD+est >= d.CapUSD:
		d.Reason = ReasonCapReached
	default:
		d.Allowed, d.Reason = true, ReasonGranted
	}
	return d
}

// Auth is how a stage authenticated with the provider, for the run record.
type Auth string

const (
	// AuthNone: nothing from this gate; the adapter's default authentication.
	AuthNone Auth = ""
	// AuthStoredKey: the stage received the keychain-stored key.
	AuthStoredKey Auth = "stored_key"
	// AuthFallbackSubscription: the key was unusable and the stage ran on
	// the adapter's default authentication (subscription login).
	AuthFallbackSubscription Auth = "fallback_subscription"
	// AuthEnv: the provider's environment variable is set; it wins and no
	// scope or cap applies (ADR-024 resolution order).
	AuthEnv Auth = "env"
)

// Grant is one stage's provider-key outcome. Env carries the key only when
// the stage is granted it; nothing else in a Grant holds key material.
type Grant struct {
	Provider    string
	EnvVar      string
	Auth        Auth
	Fingerprint string
	Decision    Decision
	// Env is {EnvVar: key} for a granted stage, nil otherwise.
	Env map[string]string
	// Err is a keychain or ledger problem behind a refusal. It never carries
	// the key.
	Err error
	// ReservedUSD is the estimate a caller holds against the key while the
	// granted stage runs, released when its cost is recorded (#3852).
	ReservedUSD float64
}

// Granted reports whether the stage receives the stored key.
func (g Grant) Granted() bool { return g.Auth == AuthStoredKey && len(g.Env) > 0 }

// Unusable reports whether the scope's on_exhausted mode applies: a stored
// key exists for a run the scope selects, but it may not be used.
func (g Grant) Unusable() bool { return g.Fingerprint != "" && g.Decision.Reason.Unusable() }

// Halts reports whether the stage must not be dispatched (on_exhausted: halt).
func (g Grant) Halts() bool { return g.Unusable() && g.Decision.OnExhausted == config.OnExhaustedHalt }

// KeySource resolves a provider key; *keychain.Store satisfies it.
type KeySource interface {
	ResolveProviderKey(p keychain.Provider) (keychain.Result, error)
}

// Resolver turns a scope and a stage into a Grant. It reads the keychain
// only for a run the scope selects, and never when the provider's
// environment variable is set.
type Resolver struct {
	Keys   KeySource
	Ledger *Ledger
	Getenv func(string) string
	Now    func() time.Time
	// PlanLimits reports a provider's subscription plan buckets at their
	// limit at a time (#4244). It is read only under prefer: subscription
	// with on_plan_exhausted: use_key. nil means AccountPlanLimits.
	PlanLimits func(provider string, now time.Time) []PlanLimit

	mu sync.Mutex
	// fpCache maps a key's SHA-256 to its keychain.Fingerprint, which is a
	// deliberately slow scrypt, so it is computed once per key per process.
	fpCache map[string]string
}

// NewResolver returns a resolver over the OS keychain and ledger.
func NewResolver(ledger *Ledger) *Resolver {
	return &Resolver{Keys: keychain.New(), Ledger: ledger, Getenv: os.Getenv, Now: time.Now}
}

func (r *Resolver) fingerprint(key string) string {
	sum := sha256.Sum256([]byte(key))
	h := hex.EncodeToString(sum[:])
	r.mu.Lock()
	defer r.mu.Unlock()
	if fp, ok := r.fpCache[h]; ok {
		return fp
	}
	fp := keychain.Fingerprint(key)
	if r.fpCache == nil {
		r.fpCache = map[string]string{}
	}
	r.fpCache[h] = fp
	return fp
}

var errNoLedger = errors.New("providerkey: no ledger")

// Resolve decides one stage of a run in repo. estimateUSD is the stage's
// expected spend; 0 enforces the cap on recorded spend only.
func (r *Resolver) Resolve(scope *config.ProviderAPIKeyScope, providerName, repo string, estimateUSD float64) Grant {
	return r.ResolveWith(r.Ledger, scope, providerName, repo, estimateUSD)
}

// ResolveWith is Resolve against ledger rather than r.Ledger, for a caller
// that opens the ledger lazily and must not mutate a shared Resolver to do it.
// A nil ledger refuses an in-scope key (ReasonLedgerUnreadable).
func (r *Resolver) ResolveWith(ledger *Ledger, scope *config.ProviderAPIKeyScope, providerName, repo string, estimateUSD float64) Grant {
	p, ok := keychain.LookupProvider(providerName)
	if !ok {
		return Grant{Provider: providerName, Decision: Decision{Reason: ReasonNoScope}}
	}
	g := Grant{Provider: p.Name, EnvVar: p.EnvVar}
	getenv := r.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if strings.TrimSpace(getenv(p.EnvVar)) != "" {
		g.Auth = AuthEnv
		return g
	}
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	g.Decision = Decide(DecisionInput{Scope: scope, Repo: repo, Now: now()})
	if g.Decision.Reason == ReasonNoScope || g.Decision.Reason == ReasonOutOfScope ||
		g.Decision.Reason == ReasonDisabled {
		return g // the keychain is never touched for a run the scope does not select or that the toggle turns off (#4232)
	}
	var planLimit *PlanLimit
	if scope.PreferMode() == config.PreferSubscription {
		if planLimit = r.PlanLimitFor(scope, p.Name, now()); planLimit == nil {
			// The stage runs on the subscription; the keychain is not read (#4244).
			g.Decision = Decision{Reason: ReasonPreferSubscription, OnExhausted: scope.Mode(), CapUSD: scope.CapUSD()}
			return g
		}
	}
	refused := func(reason Reason, err error) Grant {
		g.Decision = Decision{Reason: reason, OnExhausted: scope.Mode(), CapUSD: scope.CapUSD()}
		g.Err = err
		if reason.Unusable() {
			g.Auth = AuthFallbackSubscription
		}
		return g
	}
	res, err := r.Keys.ResolveProviderKey(p)
	switch {
	case err != nil:
		return refused(ReasonNoStoredKey, err)
	case res.Source == keychain.SourceEnv:
		g.Auth, g.Decision = AuthEnv, Decision{}
		return g
	case res.Value == "":
		return refused(ReasonNoStoredKey, res.KeychainErr)
	}
	g.Fingerprint = r.fingerprint(res.Value)
	if ledger == nil {
		return refused(ReasonLedgerUnreadable, errNoLedger)
	}
	rec, _, lerr := ledger.Snapshot(g.Fingerprint)
	if lerr != nil {
		return refused(ReasonLedgerUnreadable, lerr)
	}
	g.Decision = Decide(DecisionInput{Scope: scope, Repo: repo, Now: now(),
		SpentUSD: rec.SpentUSD, Exhausted: rec.Exhausted, EstimateUSD: estimateUSD})
	switch {
	case g.Decision.Allowed:
		g.Auth = AuthStoredKey
		g.Env = map[string]string{p.EnvVar: res.Value}
		if planLimit != nil {
			g.Decision.Reason, g.Decision.PlanLimit = ReasonPlanExhausted, planLimit
		}
	case g.Decision.Reason.Unusable():
		g.Auth = AuthFallbackSubscription
	}
	return g
}

// PlanLimitFor is the subscription plan bucket at its limit that scope's
// prefer: subscription with on_plan_exhausted: use_key reacts to at now, or
// nil (#4244): nil for any other mode, and when no bucket is at its limit.
// With several at their limit the one that resets last is returned: the plan
// episode ends only then.
func (r *Resolver) PlanLimitFor(scope *config.ProviderAPIKeyScope, provider string, now time.Time) *PlanLimit {
	if scope.PreferMode() != config.PreferSubscription || scope.PlanExhaustedMode() != config.OnPlanExhaustedUseKey {
		return nil
	}
	limits := r.PlanLimits
	if limits == nil {
		limits = AccountPlanLimits
	}
	var last *PlanLimit
	for _, l := range limits(provider, now) {
		if last == nil || l.ResetsAt.After(last.ResetsAt) {
			last = &l
		}
	}
	return last
}

// Describe is ResolveWith for a status report rather than a run (#4251). For
// a key the enabled toggle turns off, or one prefer: subscription leaves on the
// shelf (#4244), it also reads the stored key's
// fingerprint and the ledger's spend for it, so a report can show the budget
// while the key is off. The grant is still refused, with no Auth and no Env, and
// keeps its reason with one exception: under on_plan_exhausted: use_key, a key
// that could not stand in for the next plan episode carries expired, exhausted
// or cap_reached instead of prefer_subscription. A run's gate calls ResolveWith,
// which never touches the keychain for a switched-off key (#4232). Without a ledger, a stored key, or with the key
// coming from the environment, Describe returns what ResolveWith does.
func (r *Resolver) Describe(ledger *Ledger, scope *config.ProviderAPIKeyScope, providerName, repo string) Grant {
	g := r.ResolveWith(ledger, scope, providerName, repo, 0)
	if (g.Decision.Reason != ReasonDisabled && g.Decision.Reason != ReasonPreferSubscription) ||
		ledger == nil || r.Keys == nil {
		return g
	}
	p, _ := keychain.LookupProvider(providerName)
	res, err := r.Keys.ResolveProviderKey(p)
	if err != nil || res.Source == keychain.SourceEnv || res.Value == "" {
		return g
	}
	fp := r.fingerprint(res.Value)
	rec, _, lerr := ledger.Snapshot(fp)
	if lerr != nil {
		return g
	}
	g.Fingerprint, g.Decision.SpentUSD = fp, rec.SpentUSD
	if g.Decision.Reason == ReasonPreferSubscription && scope.PlanExhaustedMode() == config.OnPlanExhaustedUseKey {
		// #4244: the key is the stand-in for the next plan episode, so report
		// whether it could stand in: an exhausted, capped or expired key
		// carries that reason, and the report warns before the episode.
		now := time.Now
		if r.Now != nil {
			now = r.Now
		}
		d := Decide(DecisionInput{Scope: scope, Repo: repo, Now: now(),
			SpentUSD: rec.SpentUSD, Exhausted: rec.Exhausted})
		if d.Reason.Unusable() {
			d.Allowed = false
			g.Decision = d
		}
	}
	return g
}
