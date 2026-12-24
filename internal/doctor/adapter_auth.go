package doctor

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/providerkey"
)

// Auth sources an AdapterAuth reports (#3853).
const (
	AuthSourceEnv          = "env"
	AuthSourceStoredKey    = "stored_key"
	AuthSourceSubscription = "subscription"
	AuthSourceNone         = "none"
)

// Warning thresholds for a stored provider key (#3853).
const (
	keyBudgetWarnFraction = 0.8
	keyExpiryWarnWindow   = 3 * 24 * time.Hour
)

// AdapterAuth is which credential a run on this adapter authenticates with
// (#3853). It never holds key material: EnvVar is a variable name and
// Fingerprint is keychain.Fingerprint, a one-way digest.
type AdapterAuth struct {
	// Source is env, stored_key, subscription or none.
	Source string `json:"source"`
	// EnvVar names the environment variable a run reads, when it matters.
	EnvVar string `json:"env_var,omitempty"`
	// Fingerprint identifies the keychain-stored key, when there is one.
	Fingerprint string `json:"fingerprint,omitempty"`
	// Reason is why a stored key is not used (providerkey.Reason), or
	// operator_choice when the operator chose this source on a card (#4245).
	Reason string `json:"reason,omitempty"`
	// Prefer and OnPlanExhausted are the provider scope's funding-order modes
	// with their defaults applied (#4244). Set whenever the machine tier has a
	// scope for the provider, with or without a stored key.
	Prefer          string `json:"prefer,omitempty"`
	OnPlanExhausted string `json:"on_plan_exhausted,omitempty"`
	// Budget is the stored key's scope and spend, when a key is stored for
	// a repository its scope selects.
	Budget *AdapterKeyBudget `json:"budget,omitempty"`
}

// AdapterKeyBudget is a stored key's scope, spend and limits.
type AdapterKeyBudget struct {
	ScopeRepos   []string `json:"scope_repos"`
	SpentUSD     float64  `json:"spent_usd"`
	CapUSD       float64  `json:"cap_usd"`
	RemainingUSD float64  `json:"remaining_usd"`
	// Expires is the scope's YYYY-MM-DD expiry; empty never expires.
	Expires     string `json:"expires,omitempty"`
	OnExhausted string `json:"on_exhausted"`
	Exhausted   bool   `json:"exhausted"`
	Expired     bool   `json:"expired"`
	// PlanEpisode is set while prefer: subscription with
	// on_plan_exhausted: use_key, or ask with the key chosen (#4245),
	// reaches for the key because a plan bucket is at its limit (#4244).
	PlanEpisode *AdapterPlanEpisode `json:"plan_episode,omitempty"`
}

// AdapterPlanEpisode is a subscription plan bucket at its limit while the
// stored key stands in for it (#4244).
type AdapterPlanEpisode struct {
	Bucket string `json:"bucket"`
	// ResetsAt is when the bucket refills, RFC 3339 UTC; stages return to
	// the subscription then.
	ResetsAt string `json:"resets_at"`
	// RemainingUSD is the key's budget left (cap - spent, floored at 0).
	RemainingUSD float64 `json:"remaining_usd"`
}

// authProbe resolves the provider-key outcome a run would get. It is nil on
// the default probe, so plain `doctor` never touches the keychain or the
// ledger; only the opt-in `--adapters` path wires it (CheckAdapters).
type authProbe struct {
	resolve func(provider string) (providerkey.Grant, *config.ProviderAPIKeyScope)
	now     func() time.Time
}

// newAuthProbe builds the real probe from the loaded config: the run's
// repository, the machine-tier scope, the OS keychain and the spend ledger.
// The ledger is opened at most once, and only for a repository a scope
// selects, exactly as the scheduler's gate opens it.
func newAuthProbe(cfg *config.Config) *authProbe {
	if cfg == nil {
		return nil
	}
	repo := ""
	if cfg.Owner != "" && cfg.DefaultRepo != "" {
		repo = cfg.Owner + "/" + cfg.DefaultRepo
	}
	resolver := providerkey.NewResolver(nil)
	var (
		once   sync.Once
		ledger *providerkey.Ledger
	)
	openLedger := func() *providerkey.Ledger {
		once.Do(func() {
			dir, err := providerkey.DefaultDir()
			if err != nil {
				return
			}
			ledger, _ = providerkey.Open(dir)
		})
		return ledger
	}
	type answer struct {
		grant providerkey.Grant
		scope *config.ProviderAPIKeyScope
	}
	var mu sync.Mutex
	answers := map[string]answer{} // claude and claude-sdk share one keychain read
	return &authProbe{
		resolve: func(provider string) (providerkey.Grant, *config.ProviderAPIKeyScope) {
			mu.Lock()
			defer mu.Unlock()
			if a, ok := answers[provider]; ok {
				return a.grant, a.scope
			}
			sc := cfg.ProviderKeyScope(provider)
			var l *providerkey.Ledger
			if sc.InScope(repo) {
				l = openLedger()
			}
			a := answer{resolver.Describe(l, sc, provider, repo), sc}
			answers[provider] = a
			return a.grant, a.scope
		},
		now: time.Now,
	}
}

// providerKeyAdapterName is the adapter name the scheduler's gate sees for a
// doctor row: the doctor's canonical claude-headless is the runtime "claude".
func providerKeyAdapterName(canonical string) string {
	if canonical == "claude-headless" {
		return "claude"
	}
	return canonical
}

// applyAuth fills h.Auth and appends a warning for a stored key near or past
// its limits. It sends no model request and never changes OK to false.
func applyAuth(h *AdapterHealth, spec adapterSpec, canonical string, probe adapterProbe) {
	if probe.auth == nil || probe.auth.resolve == nil {
		return
	}
	if provider, ok := providerkey.ProviderForAdapter(providerKeyAdapterName(canonical)); ok {
		g, sc := probe.auth.resolve(provider)
		if (g.Granted() || g.Holds()) && !sc.AllowsAdapter(providerKeyAdapterName(canonical)) {
			// The gate withholds the key from an adapter outside
			// use_for.adapters (#4225), so the row must not claim it.
			g.Auth, g.Env = providerkey.AuthNone, nil
			g.Decision.Allowed, g.Decision.Reason = false, providerkey.ReasonAdapterNotOptedIn
		}
		now := time.Now()
		if probe.auth.now != nil {
			now = probe.auth.now()
		}
		// #4244: a plan episode is reported only on a row the gate actually
		// grants the key for it, after the adapter opt-in override above; a
		// toggled-off, withheld, expired or spent key is not standing in.
		var plan *providerkey.PlanLimit
		if g.Granted() && g.Decision.Reason == providerkey.ReasonPlanExhausted {
			plan = g.Decision.PlanLimit
		}
		h.Auth = grantAuth(g, sc, spec, now, plan)
		h.Warnings = append(h.Warnings, keyWarnings(g, sc, h.Auth.Budget, now)...)
		if spec.kind == kindSDK && h.Auth.Source == AuthSourceStoredKey && !h.OK {
			// The scheduler hands a granted stored key to the stage's
			// environment, so the adapter runs without the variable set.
			h.Installed, h.OK, h.Remediation, h.Code = true, true, "", ""
		}
		return
	}
	switch {
	case spec.kind == kindSDK:
		h.Auth = &AdapterAuth{Source: AuthSourceNone}
		for _, k := range spec.apiKeyEnvs {
			if strings.TrimSpace(probe.getenv(k)) != "" {
				h.Auth = &AdapterAuth{Source: AuthSourceEnv, EnvVar: k}
				break
			}
		}
	case spec.kind == kindCLI && spec.login != "":
		h.Auth = &AdapterAuth{Source: AuthSourceSubscription}
	}
}

func grantAuth(g providerkey.Grant, sc *config.ProviderAPIKeyScope, spec adapterSpec, now time.Time, plan *providerkey.PlanLimit) *AdapterAuth {
	a := &AdapterAuth{Fingerprint: g.Fingerprint}
	if sc != nil {
		a.Prefer, a.OnPlanExhausted = sc.PreferMode(), sc.PlanExhaustedMode()
	}
	switch {
	case g.Auth == providerkey.AuthEnv:
		a.Source, a.EnvVar = AuthSourceEnv, g.EnvVar
	case g.Granted():
		a.Source, a.EnvVar = AuthSourceStoredKey, g.EnvVar
	case spec.kind == kindCLI && spec.login != "":
		a.Source = AuthSourceSubscription
	default:
		a.Source, a.EnvVar = AuthSourceNone, g.EnvVar
	}
	if a.Source != AuthSourceEnv && a.Source != AuthSourceStoredKey && g.Decision.Reason != "" {
		a.Reason = string(g.Decision.Reason)
	}
	switch g.Decision.OperatorChoice {
	case providerkey.ChoiceUseKey, providerkey.ChoiceUseSubscription:
		a.Reason = string(providerkey.ReasonOperatorChoice)
	}
	if g.Fingerprint != "" && sc != nil {
		cap := sc.CapUSD()
		spent := g.Decision.SpentUSD
		remaining := cap - spent
		if remaining < 0 {
			remaining = 0
		}
		a.Budget = &AdapterKeyBudget{
			ScopeRepos:   append([]string{}, sc.UseFor.Repos...),
			SpentUSD:     spent,
			CapUSD:       cap,
			RemainingUSD: remaining,
			Expires:      sc.Expires,
			OnExhausted:  sc.Mode(),
			Exhausted: g.Decision.Reason == providerkey.ReasonExhausted ||
				g.Decision.KeyReason == providerkey.ReasonExhausted,
			Expired: sc.Expired(now),
		}
		if plan != nil {
			a.Budget.PlanEpisode = &AdapterPlanEpisode{Bucket: plan.Bucket,
				ResetsAt: plan.ResetsAt.UTC().Format(time.RFC3339), RemainingUSD: remaining}
		}
	}
	return a
}

func keyWarnings(g providerkey.Grant, sc *config.ProviderAPIKeyScope, b *AdapterKeyBudget, now time.Time) []string {
	switch g.Decision.Reason {
	case providerkey.ReasonDecisionPending:
		return []string{fmt.Sprintf("runs on %s wait for a funding decision: answer the card in the Action Center", g.Provider)}
	case providerkey.ReasonWaitingForReset:
		return []string{fmt.Sprintf("runs on %s wait for plan bucket %s to reset at %s, as the operator chose",
			g.Provider, g.Decision.Episode.Bucket, g.Decision.Episode.ResetsAt.UTC().Format(time.RFC3339))}
	case providerkey.ReasonChoiceUnreadable:
		return []string{fmt.Sprintf("runs on %s are held: the recorded funding choices could not be read (%s/%s under the machine state directory)",
			g.Provider, layout.StateProviderSpend, providerkey.ChoicesFile)}
	}
	if g.Fingerprint == "" || sc == nil || g.Decision.Reason == providerkey.ReasonDisabled {
		return nil // a key the owner switched off is not a problem to warn about (#4251)
	}
	if g.Unusable() {
		then := "runs fall back to the subscription login"
		if g.Halts() {
			then = "runs halt"
		}
		return []string{fmt.Sprintf("stored %s key %s is %s; on_exhausted: %s — %s",
			g.Provider, g.Fingerprint, g.Decision.Reason, sc.Mode(), then)}
	}
	if b == nil {
		return nil
	}
	var out []string
	if b.CapUSD > 0 && b.SpentUSD >= keyBudgetWarnFraction*b.CapUSD && b.SpentUSD < b.CapUSD {
		out = append(out, fmt.Sprintf("stored %s key %s has spent $%.2f of its $%.2f budget (%.0f%%)",
			g.Provider, g.Fingerprint, b.SpentUSD, b.CapUSD, 100*b.SpentUSD/b.CapUSD))
	}
	if b.Expires != "" && !b.Expired {
		if d, err := time.Parse("2006-01-02", b.Expires); err == nil {
			// The key is usable through the end of the expiry day, UTC, so
			// the window is measured to that instant.
			if d.AddDate(0, 0, 1).Sub(now) <= keyExpiryWarnWindow {
				out = append(out, fmt.Sprintf("stored %s key %s expires on %s (end of day UTC)",
					g.Provider, g.Fingerprint, b.Expires))
			}
		}
	}
	return out
}
