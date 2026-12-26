package config

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	yaml "gopkg.in/yaml.v3"
)

// ProviderConfig is one entry of the machine-tier `provider:` block, keyed by
// provider name (`provider.anthropic`). ADR-024 § 5 (amended by #3850).
type ProviderConfig struct {
	// APIKey is the scope of the provider's keychain-stored API key (#3852).
	// The key itself is never in a config file; this block says which runs
	// may use it and how far.
	APIKey *ProviderAPIKeyScope `yaml:"api_key,omitempty" json:"apiKey,omitempty"`
}

// On-exhausted modes for a provider API key scope.
const (
	// OnExhaustedFallback runs the stage on the adapter's default
	// authentication (subscription login) once the key is unusable.
	OnExhaustedFallback = "fallback"
	// OnExhaustedHalt stops dispatch for the scoped repositories and raises an
	// attention card.
	OnExhaustedHalt = "halt"
	// OnExhaustedAsk raises an attention card once the key is spent (marked
	// exhausted, or its cap reached) and holds the scoped stages until the
	// operator chooses the subscription or a halt (#4245). A key that is
	// expired or whose ledger is unreadable behaves as under fallback.
	OnExhaustedAsk = "ask"
)

// Prefer modes for a provider API key scope (#4244): which funding source a
// stage tries first.
const (
	// PreferKey hands an in-scope, enabled stored key to every stage the
	// scope selects (the behaviour before #4244). The default.
	PreferKey = "key"
	// PreferSubscription runs stages on the adapter's default login and
	// reaches for the stored key only as on_plan_exhausted says.
	PreferSubscription = "subscription"
)

// On-plan-exhausted modes for a provider API key scope (#4244). They apply
// only under prefer: subscription; under prefer: key the plan is never read.
const (
	// OnPlanExhaustedUseKey grants the stored key while a subscription plan
	// bucket is at its usage limit, and returns to the subscription when it
	// resets.
	OnPlanExhaustedUseKey = "use_key"
	// OnPlanExhaustedWait never grants the key: the stage runs on the
	// subscription and waits out its limit. The default.
	OnPlanExhaustedWait = "wait"
	// OnPlanExhaustedAsk raises an attention card while a subscription plan
	// bucket is at its limit and holds the scoped stages until the operator
	// chooses the stored key or the wait (#4245).
	OnPlanExhaustedAsk = "ask"
)

// providerKeyExpiresLayout is the only accepted `expires` form.
const providerKeyExpiresLayout = "2006-01-02"

// ProviderAPIKeyScope is `provider.<name>.api_key` in the machine tier: which
// repositories may use the stored key, its USD spend cap, its expiry and what
// happens once it is exhausted. A repository tier may not carry it
// (repoTierProtectedKeys).
type ProviderAPIKeyScope struct {
	// Enabled turns the stored key on for stages (#4232). Default false:
	// a scope that does not name the toggle grants nothing, whatever the
	// rest of the block says. `nightgauge auth provider enable|disable
	// <provider>` flips it in the machine-tier config without touching
	// the rest of the scope block.
	Enabled bool              `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	UseFor  ProviderKeyUseFor `yaml:"use_for,omitempty" json:"useFor,omitempty"`
	// BudgetUSD is the spend cap. Required when UseFor names a repository; 0
	// means nothing may be spent.
	BudgetUSD *float64 `yaml:"budget_usd,omitempty" json:"budgetUsd,omitempty"`
	// Expires is a YYYY-MM-DD date; the key is unusable from the start of the
	// next day, UTC. "" never expires.
	Expires string `yaml:"expires,omitempty" json:"expires,omitempty"`
	// OnExhausted is fallback (default), halt or ask (#4245).
	OnExhausted string `yaml:"on_exhausted,omitempty" json:"onExhausted,omitempty"`
	// Prefer is key (default) or subscription (#4244).
	Prefer string `yaml:"prefer,omitempty" json:"prefer,omitempty"`
	// OnPlanExhausted is wait (default), use_key (#4244) or ask (#4245). Inert under
	// prefer: key.
	OnPlanExhausted string `yaml:"on_plan_exhausted,omitempty" json:"onPlanExhausted,omitempty"`
}

// ProviderKeyUseFor selects the runs a stored key serves.
type ProviderKeyUseFor struct {
	// Repos lists owner/name repositories. Empty means no run uses the key.
	Repos []string `yaml:"repos,omitempty" json:"repos,omitempty"`
	// Adapters lists the adapters a stage must run on to be handed the key
	// (#4225). Empty means DefaultProviderKeyAdapters. Each entry must be an
	// adapter that uses this provider's key.
	Adapters []string `yaml:"adapters,omitempty" json:"adapters,omitempty"`
}

// providerKeyAdapters maps each adapter whose harness authenticates with a
// provider API key from its environment to that provider (#3852). Only these
// adapters are ever handed a stored key: the opencode adapter withholds every
// other model service's key by design (ADR-022 § 8), and a codex or gemini
// stage has no use for an Anthropic key. It lives here, not in providerkey,
// so use_for.adapters validation can read it without an import cycle (#4225).
var providerKeyAdapters = map[string]string{
	"claude":     "anthropic",
	"claude-sdk": "anthropic",
}

// DefaultProviderKeyAdapters is use_for.adapters when unset (#4225). Both
// Claude-family adapters are in it (#4232): the narrow default's rationale
// — plan-included credits cover the Agent SDK but not Claude Code — was
// disproved by a 2026-12-18 probe (`claude -p` on the included credits
// succeeded; only `claude --bg` sessions were refused). The
// `provider.<name>.api_key.enabled` toggle gates every grant whatever this
// list says, and a scope that names use_for.adapters explicitly keeps its
// own list: a purchased-console key's narrow default is the one its
// operator wrote.
var DefaultProviderKeyAdapters = []string{"claude", "claude-sdk"}

// ProviderKeyAdapterProvider returns the provider whose stored key adapter
// may be handed, and false for an adapter that is never handed one.
func ProviderKeyAdapterProvider(adapter string) (string, bool) {
	p, ok := providerKeyAdapters[adapter]
	return p, ok
}

// ProviderKeyProviders returns the distinct providers any adapter may be
// handed a key for, sorted.
func ProviderKeyProviders() []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range providerKeyAdapters {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// providerKeyAdaptersFor returns the adapters that use provider's key, sorted.
func providerKeyAdaptersFor(provider string) []string {
	var out []string
	for a, p := range providerKeyAdapters {
		if p == provider {
			out = append(out, a)
		}
	}
	sort.Strings(out)
	return out
}

// UnmarshalYAML refuses a scalar or sequence at `provider.<name>.api_key`
// without quoting it: a scalar there is a pasted key, and yaml.v3's type
// errors would carry the value into a log.
func (s *ProviderAPIKeyScope) UnmarshalYAML(n *yaml.Node) error {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	if n == nil || n.Kind != yaml.MappingNode {
		return errProviderKeyNotMapping
	}
	type plain ProviderAPIKeyScope
	var p plain
	if err := n.Decode(&p); err != nil {
		return fmt.Errorf("provider.*.api_key: %w", err)
	}
	*s = ProviderAPIKeyScope(p)
	return nil
}

// providerKeyNotInConfigHint is the operator's next step whenever a config
// file holds what looks like a provider API key.
const providerKeyNotInConfigHint = "A model-provider API key is never read from a config file: " +
	"run `nightgauge auth provider set <name>` or set the provider's environment variable"

var errProviderKeyNotMapping = errors.New("provider.*.api_key must be a mapping " +
	"(enabled, use_for, budget_usd, expires, on_exhausted, prefer, on_plan_exhausted) (value redacted). " + providerKeyNotInConfigHint)

// Validate reports the first problem with the scope. name is the provider,
// used only in the message.
func (s *ProviderAPIKeyScope) Validate(name string) error {
	if s == nil {
		return nil
	}
	path := "provider." + redactCredentialShaped(name) + ".api_key"
	if s.BudgetUSD != nil {
		b := *s.BudgetUSD
		if math.IsNaN(b) || math.IsInf(b, 0) || b < 0 {
			return fmt.Errorf("%s.budget_usd must be a non-negative number of US dollars", path)
		}
	} else if len(s.UseFor.Repos) > 0 {
		return fmt.Errorf("%s.budget_usd is required when use_for.repos names a repository: "+
			"a stored key is always used under a spend cap", path)
	}
	if s.Expires != "" {
		if _, err := time.Parse(providerKeyExpiresLayout, s.Expires); err != nil {
			return fmt.Errorf("%s.expires must be a date in YYYY-MM-DD form", path)
		}
	}
	switch s.OnExhausted {
	case "", OnExhaustedFallback, OnExhaustedHalt, OnExhaustedAsk:
	default:
		return fmt.Errorf("%s.on_exhausted must be %q, %q or %q", path, OnExhaustedFallback, OnExhaustedHalt, OnExhaustedAsk)
	}
	switch s.Prefer {
	case "", PreferKey, PreferSubscription:
	default:
		return fmt.Errorf("%s.prefer must be %q or %q", path, PreferKey, PreferSubscription)
	}
	switch s.OnPlanExhausted {
	case "", OnPlanExhaustedUseKey, OnPlanExhaustedWait, OnPlanExhaustedAsk:
	default:
		return fmt.Errorf("%s.on_plan_exhausted must be %q, %q or %q",
			path, OnPlanExhaustedUseKey, OnPlanExhaustedWait, OnPlanExhaustedAsk)
	}
	for _, r := range s.UseFor.Repos {
		owner, repo, ok := strings.Cut(strings.TrimSpace(r), "/")
		if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
			return fmt.Errorf("%s.use_for.repos entries must be owner/name, got %q", path, redactCredentialShaped(r))
		}
	}
	for _, a := range s.UseFor.Adapters {
		if p, ok := ProviderKeyAdapterProvider(strings.TrimSpace(a)); !ok || p != name {
			allowed := strings.Join(providerKeyAdaptersFor(name), ", ")
			if allowed == "" {
				allowed = "none"
			}
			return fmt.Errorf("%s.use_for.adapters entries must be adapters that use the %s key (%s), got %q",
				path, redactCredentialShaped(name), allowed, adapterNameForError(a))
		}
	}
	return nil
}

// adapterNameRE is the shape of an adapter name. An entry of any other shape
// is never echoed: credshape does not recognise every provider's key, and a
// pasted key is not an adapter name either way.
var adapterNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// adapterNameForError is a use_for.adapters entry as an error may quote it.
func adapterNameForError(a string) string {
	a = strings.TrimSpace(a)
	if !adapterNameRE.MatchString(a) {
		return "<redacted: not an adapter name>"
	}
	return redactCredentialShaped(a)
}

// EffectiveAdapters is UseFor.Adapters trimmed, or DefaultProviderKeyAdapters
// when it names none.
func (s *ProviderAPIKeyScope) EffectiveAdapters() []string {
	var out []string
	if s != nil {
		for _, a := range s.UseFor.Adapters {
			if a = strings.TrimSpace(a); a != "" {
				out = append(out, a)
			}
		}
	}
	if len(out) == 0 {
		return append([]string(nil), DefaultProviderKeyAdapters...)
	}
	return out
}

// AllowsAdapter reports whether a stage on adapter may be handed the key: the
// adapter is in EffectiveAdapters.
func (s *ProviderAPIKeyScope) AllowsAdapter(adapter string) bool {
	adapter = strings.TrimSpace(adapter)
	if adapter == "" {
		return false
	}
	for _, a := range s.EffectiveAdapters() {
		if a == adapter {
			return true
		}
	}
	return false
}

// Mode is OnExhausted with its default applied.
func (s *ProviderAPIKeyScope) Mode() string {
	if s == nil || s.OnExhausted == "" {
		return OnExhaustedFallback
	}
	return s.OnExhausted
}

// PreferMode is Prefer with its default applied.
func (s *ProviderAPIKeyScope) PreferMode() string {
	if s == nil || s.Prefer == "" {
		return PreferKey
	}
	return s.Prefer
}

// PlanExhaustedMode is OnPlanExhausted with its default applied.
func (s *ProviderAPIKeyScope) PlanExhaustedMode() string {
	if s == nil || s.OnPlanExhausted == "" {
		return OnPlanExhaustedWait
	}
	return s.OnPlanExhausted
}

// CapUSD is the spend cap, 0 when unset.
func (s *ProviderAPIKeyScope) CapUSD() float64 {
	if s == nil || s.BudgetUSD == nil {
		return 0
	}
	return *s.BudgetUSD
}

// Expired reports whether the key is past its expiry at now: from the start
// of the day after Expires, UTC. An unparseable Expires (which Validate
// refuses) counts as expired, so a bad date never widens access.
func (s *ProviderAPIKeyScope) Expired(now time.Time) bool {
	if s == nil || s.Expires == "" {
		return false
	}
	d, err := time.Parse(providerKeyExpiresLayout, s.Expires)
	if err != nil {
		return true
	}
	return !now.UTC().Before(d.AddDate(0, 0, 1))
}

// InScope reports whether repo (owner/name) is in UseFor.Repos, compared
// case-insensitively.
func (s *ProviderAPIKeyScope) InScope(repo string) bool {
	if s == nil {
		return false
	}
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return false
	}
	for _, r := range s.UseFor.Repos {
		if strings.EqualFold(strings.TrimSpace(r), repo) {
			return true
		}
	}
	return false
}

// ValidateProviderConfig validates every provider entry, in name order so the
// reported error is stable.
func ValidateProviderConfig(providers map[string]*ProviderConfig) error {
	names := make([]string, 0, len(providers))
	for n := range providers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		p := providers[n]
		if p == nil {
			continue
		}
		if err := p.APIKey.Validate(n); err != nil {
			return err
		}
	}
	return nil
}

// ProviderKeyScope returns the API-key scope for provider name, or nil.
func (c *Config) ProviderKeyScope(name string) *ProviderAPIKeyScope {
	if c == nil || c.Provider == nil {
		return nil
	}
	p := c.Provider[name]
	if p == nil {
		return nil
	}
	return p.APIKey
}

// MachineProviderKeyScope returns the machine-tier API-key scope for provider
// name, or nil when the machine tier declares none (#4187). The scope is
// machine-tier by contract (repository tiers have their provider block
// stripped), so it is read from the machine file alone: no workspace root's
// project or local tier can hide it. LoadMerged(root) returned no scope for a
// root with no project config, or an unparseable one, and the scheduler's gate
// bound itself to the first root it saw.
func MachineProviderKeyScope(name string) (*ProviderAPIKeyScope, error) {
	data, err := readMachineConfigBytes()
	if err != nil {
		if errors.Is(err, errConfigNotFound) {
			return nil, nil
		}
		return nil, err
	}
	root, err := mergeYAMLDocuments(data)
	if err != nil {
		return nil, fmt.Errorf("machine config: %w", err)
	}
	out, err := yaml.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("serialize machine config: %w", err)
	}
	var doc struct {
		Provider map[string]*ProviderConfig `yaml:"provider,omitempty"`
	}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		return nil, fmt.Errorf("parse machine config provider block: %w", err)
	}
	if err := ValidateProviderConfig(doc.Provider); err != nil {
		return nil, fmt.Errorf("machine config: %w", err)
	}
	return (&Config{Provider: doc.Provider}).ProviderKeyScope(name), nil
}
