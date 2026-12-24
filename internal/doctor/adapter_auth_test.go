package doctor

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/keychain"
	"github.com/nightgauge/nightgauge/internal/providerkey"
)

const fakeStoredKey = "sk-ant-doctor-auth-test-0123456789"

type fakeKeys struct{ value string }

func (f fakeKeys) ResolveProviderKey(keychain.Provider) (keychain.Result, error) {
	if f.value == "" {
		return keychain.Result{Source: keychain.SourceKeychain}, nil
	}
	return keychain.Result{Value: f.value, Source: keychain.SourceKeychain}, nil
}

type authCase struct {
	env       map[string]string
	key       string
	scope     *config.ProviderAPIKeyScope
	spent     float64
	exhausted bool
	now       time.Time
	// planLimits, when set, is the resolver's PlanLimits (#4244).
	planLimits func(string, time.Time) []providerkey.PlanLimit
}

const authRepo = "acme/widgets"

// authProbeFor runs the real providerkey.Resolver over a fake keychain and a
// temp ledger, so the doctor is tested against the policy a run applies.
func authProbeFor(t *testing.T, c authCase) adapterProbe {
	t.Helper()
	ledger, err := providerkey.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	getenv := func(k string) string { return c.env[k] }
	res := &providerkey.Resolver{Keys: fakeKeys{c.key}, Getenv: getenv, Now: func() time.Time { return c.now },
		PlanLimits: c.planLimits}
	if c.key != "" {
		fp := keychain.Fingerprint(c.key)
		if c.spent > 0 {
			if err := ledger.Record(fp, "run", authRepo, "dev", c.spent); err != nil {
				t.Fatal(err)
			}
		}
		if c.exhausted {
			if err := ledger.MarkExhausted(fp, "billing"); err != nil {
				t.Fatal(err)
			}
		}
	}
	p := fakeProbe{}.toProbe()
	p.getenv = getenv
	p.auth = &authProbe{
		resolve: func(provider string) (providerkey.Grant, *config.ProviderAPIKeyScope) {
			return res.Describe(ledger, c.scope, provider, authRepo), c.scope
		},
		now: func() time.Time { return c.now },
	}
	return p
}

func usd(v float64) *float64 { return &v }

func scope(budget float64, expires, mode string) *config.ProviderAPIKeyScope {
	return &config.ProviderAPIKeyScope{Enabled: true, UseFor: config.ProviderKeyUseFor{Repos: []string{authRepo}},
		BudgetUSD: usd(budget), Expires: expires, OnExhausted: mode}
}

var authNow = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func TestAdapterAuth_EnvWins(t *testing.T) {
	p := authProbeFor(t, authCase{env: map[string]string{"ANTHROPIC_API_KEY": "x"}, key: fakeStoredKey,
		scope: scope(10, "", ""), now: authNow})
	h := checkAdapter("claude-sdk", p)
	if h.Auth == nil || h.Auth.Source != AuthSourceEnv || h.Auth.EnvVar != "ANTHROPIC_API_KEY" || h.Auth.Budget != nil {
		t.Fatalf("auth = %+v", h.Auth)
	}
}

func TestAdapterAuth_StoredKeyBudget(t *testing.T) {
	p := authProbeFor(t, authCase{key: fakeStoredKey, scope: scope(10, "2027-06-30", "halt"), spent: 2.5, now: authNow})
	h := checkAdapter("claude-sdk", p)
	a := h.Auth
	if a == nil || a.Source != AuthSourceStoredKey || a.Fingerprint != keychain.Fingerprint(fakeStoredKey) {
		t.Fatalf("auth = %+v", a)
	}
	b := a.Budget
	if b == nil || b.SpentUSD != 2.5 || b.CapUSD != 10 || b.RemainingUSD != 7.5 || b.Expires != "2027-06-30" ||
		b.OnExhausted != "halt" || len(b.ScopeRepos) != 1 || b.Exhausted || b.Expired {
		t.Fatalf("budget = %+v", b)
	}
	if !h.OK || len(h.Warnings) != 0 {
		t.Fatalf("ok=%v warnings=%v", h.OK, h.Warnings)
	}
	raw, _ := json.Marshal(h)
	if strings.Contains(string(raw), fakeStoredKey) {
		t.Fatal("row JSON carries the key")
	}
}

func TestAdapterAuth_SubscriptionWithoutKey(t *testing.T) {
	p := authProbeFor(t, authCase{scope: scope(10, "", ""), now: authNow})
	h := checkAdapter("claude", p)
	if h.Auth == nil || h.Auth.Source != AuthSourceSubscription || h.Auth.Reason != "no_stored_key" {
		t.Fatalf("auth = %+v", h.Auth)
	}
}

func TestAdapterAuth_SwitchedOffKeyStillReportsItsBudget(t *testing.T) {
	off := scope(10, "2026-12-05", "fallback") // near expiry and past 80%: neither warns while it is off
	off.Enabled = false
	p := authProbeFor(t, authCase{key: fakeStoredKey, scope: off, spent: 8.5, now: authNow})
	h := checkAdapter("claude", p)
	a := h.Auth
	if a == nil || a.Source != AuthSourceSubscription || a.Reason != string(providerkey.ReasonDisabled) ||
		a.Fingerprint != keychain.Fingerprint(fakeStoredKey) {
		t.Fatalf("auth = %+v", a)
	}
	if b := a.Budget; b == nil || b.SpentUSD != 8.5 || b.CapUSD != 10 || b.RemainingUSD != 1.5 || b.Exhausted {
		t.Fatalf("budget = %+v", b)
	}
	if len(h.Warnings) != 0 {
		t.Fatalf("a switched-off key warned: %v", h.Warnings)
	}

	p = authProbeFor(t, authCase{scope: off, now: authNow})
	if a := checkAdapter("claude", p).Auth; a == nil || a.Reason != string(providerkey.ReasonDisabled) || a.Fingerprint != "" || a.Budget != nil {
		t.Fatalf("no stored key: auth = %+v", a)
	}
}

func TestAdapterAuth_BudgetWarning(t *testing.T) {
	p := authProbeFor(t, authCase{key: fakeStoredKey, scope: scope(10, "", ""), spent: 8.5, now: authNow})
	h := checkAdapter("claude-sdk", p)
	if len(h.Warnings) != 1 || !strings.Contains(h.Warnings[0], "$8.50 of its $10.00 budget") {
		t.Fatalf("warnings = %v", h.Warnings)
	}
}

func TestAdapterAuth_ExpiryWarning(t *testing.T) {
	p := authProbeFor(t, authCase{key: fakeStoredKey, scope: scope(10, "2026-12-05", ""), now: authNow})
	h := checkAdapter("claude-sdk", p)
	if len(h.Warnings) != 1 || !strings.Contains(h.Warnings[0], "expires on 2026-12-05") {
		t.Fatalf("warnings = %v", h.Warnings)
	}
	p = authProbeFor(t, authCase{key: fakeStoredKey, scope: scope(10, "2026-12-20", ""), now: authNow})
	if h := checkAdapter("claude-sdk", p); len(h.Warnings) != 0 {
		t.Fatalf("far expiry warned: %v", h.Warnings)
	}
}

func TestAdapterAuth_UnusableKeyWarnsNamingOnExhausted(t *testing.T) {
	cases := []struct {
		name string
		c    authCase
		want string
	}{
		{"expired", authCase{key: fakeStoredKey, scope: scope(10, "2026-11-01", "halt"), now: authNow},
			"is expired; on_exhausted: halt — runs halt"},
		{"exhausted", authCase{key: fakeStoredKey, scope: scope(10, "", ""), exhausted: true, now: authNow},
			"is exhausted; on_exhausted: fallback — runs fall back to the subscription login"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := authProbeFor(t, tc.c)
			p.lookPath = func(string) (string, error) { return "/bin/claude", nil }
			p.runVersion = func(string) (string, error) { return "99.0.0 (Claude Code)", nil }
			h := checkAdapter("claude", p)
			if !h.OK {
				t.Fatalf("unusable key made the adapter unusable: %+v", h)
			}
			found := false
			for _, w := range h.Warnings {
				found = found || strings.Contains(w, tc.want)
			}
			if !found {
				t.Fatalf("warnings = %v", h.Warnings)
			}
			if h.Auth.Source != AuthSourceSubscription || h.Auth.Budget == nil {
				t.Fatalf("auth = %+v", h.Auth)
			}
			n := 0
			for _, f := range adapterHealthFindings([]AdapterHealth{h}) {
				if f.Code == codeAdapterWarnings {
					n++
					if f.Severity != SeverityWarning {
						t.Fatalf("finding severity = %v", f.Severity)
					}
				}
			}
			if n != 1 {
				t.Fatalf("want one %s finding, got %d", codeAdapterWarnings, n)
			}
		})
	}
}

func TestAdapterAuth_DefaultProbeLeavesAuthNil(t *testing.T) {
	if defaultAdapterProbe().auth != nil {
		t.Fatal("default probe wires the keychain")
	}
	h := checkAdapter("claude-sdk", fakeProbe{}.toProbe())
	if h.Auth != nil {
		t.Fatalf("auth = %+v", h.Auth)
	}
}

func TestAdapterAuth_NonKeyAdapters(t *testing.T) {
	p := authProbeFor(t, authCase{env: map[string]string{"GOOGLE_API_KEY": "g"}, now: authNow})
	if h := checkAdapter("gemini-sdk", p); h.Auth == nil || h.Auth.Source != AuthSourceEnv || h.Auth.EnvVar != "GOOGLE_API_KEY" {
		t.Fatalf("gemini-sdk auth = %+v", h.Auth)
	}
	if h := checkAdapter("codex", p); h.Auth == nil || h.Auth.Source != AuthSourceSubscription {
		t.Fatalf("codex auth = %+v", h.Auth)
	}
	if h := checkAdapter("gemini", p); h.Auth != nil {
		t.Fatalf("gemini auth = %+v", h.Auth)
	}
}

// #4232: the default use_for.adapters now include claude, so the claude CLI
// row claims the stored key by default; an explicit list that leaves claude
// out is what withholds it again (#4225's withheld path).
func TestAdapterAuth_ClaudeDefaultOptedIn(t *testing.T) {
	p := authProbeFor(t, authCase{key: fakeStoredKey, scope: scope(10, "", ""), now: authNow})
	if h := checkAdapter("claude", p); h.Auth == nil || h.Auth.Source != AuthSourceStoredKey {
		t.Fatalf("claude auth under the default adapters = %+v; want the stored key", h.Auth)
	}
	withheld := scope(10, "", "")
	withheld.UseFor.Adapters = []string{"claude-sdk"}
	p = authProbeFor(t, authCase{key: fakeStoredKey, scope: withheld, now: authNow})
	if h := checkAdapter("claude", p); h.Auth == nil || h.Auth.Source == AuthSourceStoredKey || h.Auth.Reason != "adapter_not_opted_in" {
		t.Fatalf("withheld claude auth = %+v", h.Auth)
	}
	opted := scope(10, "", "")
	opted.UseFor.Adapters = []string{"claude"}
	p = authProbeFor(t, authCase{key: fakeStoredKey, scope: opted, now: authNow})
	if h := checkAdapter("claude", p); h.Auth == nil || h.Auth.Source != AuthSourceStoredKey {
		t.Fatalf("opted-in auth = %+v", h.Auth)
	}
}

// TestAdapterAuth_FundingDecision: a held row reports the hold with a warning
// and the key's budget, and a source the operator chose says so (#4245).
func TestAdapterAuth_FundingDecision(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	sc := scope(10, "", config.OnExhaustedAsk)
	ep := &providerkey.Episode{Kind: providerkey.EpisodePlan, Provider: "anthropic", Bucket: "five_hour", ResetsAt: now.Add(time.Hour)}
	for _, tc := range []struct {
		name         string
		decision     providerkey.Decision
		granted      bool
		source, warn string
		reason       string
	}{
		{"pending", providerkey.Decision{Reason: providerkey.ReasonDecisionPending, Episode: ep}, false, AuthSourceSubscription, "answer the card", "decision_pending"},
		{"waiting", providerkey.Decision{Reason: providerkey.ReasonWaitingForReset, Episode: ep}, false, AuthSourceSubscription, "2026-12-10T13:00:00Z", "waiting_for_reset"},
		{"unreadable", providerkey.Decision{Reason: providerkey.ReasonChoiceUnreadable}, false, AuthSourceSubscription, "could not be read", "choice_unreadable"},
		{"key pending", providerkey.Decision{Reason: providerkey.ReasonDecisionPending, KeyReason: providerkey.ReasonExhausted}, false, AuthSourceSubscription, "answer the card", "decision_pending"},
		{"chosen subscription", providerkey.Decision{Reason: providerkey.ReasonCapReached, OperatorChoice: providerkey.ChoiceUseSubscription}, false, AuthSourceSubscription, "fall back to the subscription", "operator_choice"},
		{"chosen key", providerkey.Decision{Allowed: true, Reason: providerkey.ReasonPlanExhausted, OperatorChoice: providerkey.ChoiceUseKey}, true, AuthSourceStoredKey, "", "operator_choice"},
	} {
		g := providerkey.Grant{Provider: "anthropic", EnvVar: "ANTHROPIC_API_KEY", Fingerprint: "fp1", Decision: tc.decision}
		if tc.granted {
			g.Auth, g.Env = providerkey.AuthStoredKey, map[string]string{"ANTHROPIC_API_KEY": "x"}
		}
		probe := adapterProbe{auth: &authProbe{
			resolve: func(string) (providerkey.Grant, *config.ProviderAPIKeyScope) { return g, sc },
			now:     func() time.Time { return now },
		}}
		h := &AdapterHealth{}
		applyAuth(h, adapterSpec{kind: kindCLI, login: "claude login"}, "claude-headless", probe)
		if h.Auth.Source != tc.source || h.Auth.Reason != tc.reason || h.Auth.Budget == nil {
			t.Errorf("%s: auth = %+v", tc.name, h.Auth)
		} else if want := tc.decision.KeyReason == providerkey.ReasonExhausted; h.Auth.Budget.Exhausted != want {
			t.Errorf("%s: budget.exhausted = %v, want %v", tc.name, h.Auth.Budget.Exhausted, want)
		}
		if got := strings.Join(h.Warnings, "\n"); (tc.warn == "") != (got == "") || !strings.Contains(got, tc.warn) {
			t.Errorf("%s: warnings = %q, want %q", tc.name, got, tc.warn)
		}
	}

	// A held key an adapter is not opted in to holds nothing on that adapter.
	only := scope(10, "", config.OnExhaustedAsk)
	only.UseFor.Adapters = []string{"claude-sdk"}
	h := &AdapterHealth{}
	applyAuth(h, adapterSpec{kind: kindCLI, login: "claude login"}, "claude-headless", adapterProbe{auth: &authProbe{
		resolve: func(string) (providerkey.Grant, *config.ProviderAPIKeyScope) {
			return providerkey.Grant{Provider: "anthropic", Decision: providerkey.Decision{Reason: providerkey.ReasonDecisionPending, Episode: ep}}, only
		},
		now: func() time.Time { return now },
	}})
	if h.Auth.Reason != "adapter_not_opted_in" || len(h.Warnings) != 0 {
		t.Errorf("adapter not opted in: auth = %+v, warnings = %v", h.Auth, h.Warnings)
	}
}
