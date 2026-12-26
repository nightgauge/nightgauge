package providerkey

import (
	"errors"
	"math"
	"os"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/keychain"
)

const testKey = "sk-ant-test-stored-key-0123456789"

// fakeKeys counts keychain reads so a test can prove a run the scope does not
// select never touches the keychain.
type fakeKeys struct {
	value string
	err   error
	// unusable is a keychain that could not be used, as keychain.Store reports
	// it: in the result, with a nil error.
	unusable error
	calls    int
}

func (f *fakeKeys) ResolveProviderKey(keychain.Provider) (keychain.Result, error) {
	f.calls++
	if f.err != nil {
		return keychain.Result{}, f.err
	}
	if f.value == "" {
		return keychain.Result{Source: keychain.SourceNone, KeychainErr: f.unusable}, nil
	}
	return keychain.Result{Value: f.value, Source: keychain.SourceKeychain}, nil
}

func budget(v float64) *float64 { return &v }

var testNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func scope(cap float64, mode string) *config.ProviderAPIKeyScope {
	return &config.ProviderAPIKeyScope{
		Enabled:     true,
		UseFor:      config.ProviderKeyUseFor{Repos: []string{"acme/app"}},
		BudgetUSD:   budget(cap),
		Expires:     "2026-12-15",
		OnExhausted: mode,
	}
}

func newResolver(t *testing.T, keys *fakeKeys) (*Resolver, *Ledger) {
	t.Helper()
	l, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &Resolver{Keys: keys, Ledger: l, Getenv: func(string) string { return "" },
		Now: func() time.Time { return testNow }}, l
}

func TestDecideMatrix(t *testing.T) {
	sc := scope(10, "")
	cases := []struct {
		name string
		in   DecisionInput
		want Reason
	}{
		{"no scope", DecisionInput{Repo: "acme/app", Now: testNow}, ReasonNoScope},
		{"out of scope", DecisionInput{Scope: sc, Repo: "acme/other", Now: testNow}, ReasonOutOfScope},
		{"granted", DecisionInput{Scope: sc, Repo: "acme/app", Now: testNow, SpentUSD: 5, EstimateUSD: 2}, ReasonGranted},
		{"estimate crosses cap", DecisionInput{Scope: sc, Repo: "acme/app", Now: testNow, SpentUSD: 8, EstimateUSD: 2}, ReasonCapReached},
		{"spent at cap", DecisionInput{Scope: sc, Repo: "acme/app", Now: testNow, SpentUSD: 10}, ReasonCapReached},
		{"zero cap", DecisionInput{Scope: scope(0, ""), Repo: "acme/app", Now: testNow}, ReasonCapReached},
		{"expired", DecisionInput{Scope: sc, Repo: "acme/app", Now: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}, ReasonExpired},
		{"exhausted", DecisionInput{Scope: sc, Repo: "acme/app", Now: testNow, Exhausted: true}, ReasonExhausted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := Decide(tc.in)
			if d.Reason != tc.want || d.Allowed != (tc.want == ReasonGranted) {
				t.Fatalf("Decide = %+v, want %s", d, tc.want)
			}
		})
	}
	if Decide(DecisionInput{Scope: sc, Repo: "acme/app", Now: testNow}).OnExhausted != config.OnExhaustedFallback {
		t.Error("default on_exhausted is not fallback")
	}
}

func TestResolveInScopeGrantsTheKey(t *testing.T) {
	keys := &fakeKeys{value: testKey}
	r, _ := newResolver(t, keys)
	g := r.Resolve(scope(10, ""), "anthropic", "acme/app", 0)
	if !g.Granted() || g.Env["ANTHROPIC_API_KEY"] != testKey || g.Auth != AuthStoredKey {
		t.Fatalf("in-scope run not granted: %+v", g)
	}
	if g.Fingerprint != keychain.Fingerprint(testKey) {
		t.Fatalf("fingerprint = %q", g.Fingerprint)
	}
}

func TestResolveOutOfScopeNeverReadsTheKeychain(t *testing.T) {
	keys := &fakeKeys{value: testKey}
	r, _ := newResolver(t, keys)
	for _, sc := range []*config.ProviderAPIKeyScope{nil, scope(10, "")} {
		g := r.Resolve(sc, "anthropic", "acme/other", 0)
		if g.Granted() || g.Env != nil || g.Auth != AuthNone {
			t.Fatalf("out-of-scope run got %+v", g)
		}
	}
	if keys.calls != 0 {
		t.Fatalf("keychain read %d times for runs the scope does not select", keys.calls)
	}
}

func TestResolveEnvKeyBypassesScope(t *testing.T) {
	keys := &fakeKeys{value: testKey}
	r, l := newResolver(t, keys)
	r.Getenv = func(k string) string {
		if k == "ANTHROPIC_API_KEY" {
			return "sk-from-env"
		}
		return ""
	}
	_ = l.MarkExhausted(keychain.Fingerprint(testKey), "provider_billing")
	g := r.Resolve(scope(0, config.OnExhaustedHalt), "anthropic", "acme/other", 100)
	if g.Auth != AuthEnv || g.Env != nil || g.Halts() || keys.calls != 0 {
		t.Fatalf("env-sourced key was gated: %+v (keychain calls %d)", g, keys.calls)
	}
}

func TestResolveCapCrossingFallsBack(t *testing.T) {
	keys := &fakeKeys{value: testKey}
	r, l := newResolver(t, keys)
	fp := keychain.Fingerprint(testKey)
	sc := scope(3, "")

	if g := r.Resolve(sc, "anthropic", "acme/app", 1); !g.Granted() {
		t.Fatalf("first stage not granted: %+v", g)
	}
	_ = l.Record(fp, "run", "acme/app", "feature-dev", 2.5)
	g := r.Resolve(sc, "anthropic", "acme/app", 1)
	if g.Granted() || g.Decision.Reason != ReasonCapReached || g.Auth != AuthFallbackSubscription || g.Halts() {
		t.Fatalf("stage after cap crossing: %+v", g)
	}
	if g.Decision.SpentUSD != 2.5 || g.Decision.CapUSD != 3 {
		t.Fatalf("decision numbers = %+v", g.Decision)
	}
}

func TestResolveHaltMode(t *testing.T) {
	keys := &fakeKeys{value: testKey}
	r, l := newResolver(t, keys)
	_ = l.MarkExhausted(keychain.Fingerprint(testKey), "provider_billing")
	g := r.Resolve(scope(100, config.OnExhaustedHalt), "anthropic", "acme/app", 0)
	if !g.Halts() || g.Decision.Reason != ReasonExhausted || g.Env != nil {
		t.Fatalf("exhausted key under halt: %+v", g)
	}
}

func TestResolveExpired(t *testing.T) {
	keys := &fakeKeys{value: testKey}
	r, _ := newResolver(t, keys)
	r.Now = func() time.Time { return time.Date(2026, 12, 16, 0, 0, 1, 0, time.UTC) }
	g := r.Resolve(scope(100, ""), "anthropic", "acme/app", 0)
	if g.Granted() || g.Decision.Reason != ReasonExpired || g.Auth != AuthFallbackSubscription {
		t.Fatalf("expired key: %+v", g)
	}
}

func TestResolveNoStoredKeyIsSilent(t *testing.T) {
	r, _ := newResolver(t, &fakeKeys{})
	g := r.Resolve(scope(100, config.OnExhaustedHalt), "anthropic", "acme/app", 0)
	if g.Granted() || g.Halts() || g.Auth != AuthNone || g.Decision.Reason != ReasonNoStoredKey {
		t.Fatalf("no stored key: %+v", g)
	}
	r2, _ := newResolver(t, &fakeKeys{err: errors.New("locked")})
	if g := r2.Resolve(scope(100, config.OnExhaustedHalt), "anthropic", "acme/app", 0); g.Halts() || g.Err == nil {
		t.Fatalf("keychain error: %+v", g)
	}
}

func TestResolveRestartKeepsSpend(t *testing.T) {
	keys := &fakeKeys{value: testKey}
	r, l := newResolver(t, keys)
	_ = l.Record(keychain.Fingerprint(testKey), "run", "acme/app", "feature-dev", 5)
	l2, err := Open(ledgerDir(l))
	if err != nil {
		t.Fatal(err)
	}
	r2 := &Resolver{Keys: keys, Ledger: l2, Getenv: r.Getenv, Now: r.Now}
	if g := r2.Resolve(scope(5, ""), "anthropic", "acme/app", 0); g.Decision.Reason != ReasonCapReached {
		t.Fatalf("a restarted resolver forgot the spend: %+v", g)
	}
}

func ledgerDir(l *Ledger) string { return l.dir }

func TestResolveFailsClosedOnLedger(t *testing.T) {
	t.Run("nil ledger", func(t *testing.T) {
		r := &Resolver{Keys: &fakeKeys{value: testKey}, Getenv: func(string) string { return "" },
			Now: func() time.Time { return testNow }}
		g := r.Resolve(scope(100, config.OnExhaustedHalt), "anthropic", "acme/app", 0)
		if g.Env != nil || g.Decision.Reason != ReasonLedgerUnreadable || !g.Halts() || g.Err == nil {
			t.Fatalf("nil ledger: %+v", g)
		}
	})
	t.Run("corrupt ledger", func(t *testing.T) {
		r, l := newResolver(t, &fakeKeys{value: testKey})
		if err := os.WriteFile(l.Path(), []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		g := r.Resolve(scope(100, ""), "anthropic", "acme/app", 0)
		if g.Env != nil || g.Decision.Reason != ReasonLedgerUnreadable || g.Auth != AuthFallbackSubscription {
			t.Fatalf("corrupt ledger: %+v", g)
		}
	})
}

func TestDecideOrderAndGuards(t *testing.T) {
	expired := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	sc := scope(10, "")
	for _, tc := range []struct {
		name string
		in   DecisionInput
		want Reason
	}{
		{"expired beats exhausted", DecisionInput{Scope: sc, Repo: "acme/app", Now: expired, Exhausted: true}, ReasonExpired},
		{"exhausted beats cap", DecisionInput{Scope: sc, Repo: "acme/app", Now: testNow, Exhausted: true, SpentUSD: 50}, ReasonExhausted},
		{"scope beats expiry", DecisionInput{Scope: sc, Repo: "acme/other", Now: expired}, ReasonOutOfScope},
		{"no budget refuses", DecisionInput{Scope: &config.ProviderAPIKeyScope{Enabled: true, UseFor: config.ProviderKeyUseFor{Repos: []string{"acme/app"}}},
			Repo: "acme/app", Now: testNow}, ReasonCapReached},
		{"NaN estimate is zero", DecisionInput{Scope: sc, Repo: "acme/app", Now: testNow, SpentUSD: 9, EstimateUSD: math.NaN()}, ReasonGranted},
		{"Inf estimate is zero", DecisionInput{Scope: sc, Repo: "acme/app", Now: testNow, SpentUSD: 10, EstimateUSD: math.Inf(1)}, ReasonCapReached},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if d := Decide(tc.in); d.Reason != tc.want {
				t.Fatalf("Decide = %+v, want %s", d, tc.want)
			}
		})
	}
}

// TestDecideToggleOffRefuses pins #4232's master switch: with `enabled`
// false no in-scope run is granted the key, whatever the expiry, the
// exhausted mark or the cap say — and the refusal is not Unusable, so
// on_exhausted never applies to a key the operator merely turned off.
func TestDecideToggleOffRefuses(t *testing.T) {
	off := scope(10, "")
	off.Enabled = false
	expired := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		in   DecisionInput
		want Reason
	}{
		{"toggle off refuses an in-scope run", DecisionInput{Scope: off, Repo: "acme/app", Now: testNow}, ReasonDisabled},
		{"toggle off beats expiry", DecisionInput{Scope: off, Repo: "acme/app", Now: expired}, ReasonDisabled},
		{"toggle off beats the exhausted mark", DecisionInput{Scope: off, Repo: "acme/app", Now: testNow, Exhausted: true}, ReasonDisabled},
		{"toggle off beats the cap", DecisionInput{Scope: off, Repo: "acme/app", Now: testNow, SpentUSD: 50}, ReasonDisabled},
		{"out of scope beats the toggle", DecisionInput{Scope: off, Repo: "acme/other", Now: testNow}, ReasonOutOfScope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Decide(tc.in)
			if d.Reason != tc.want || d.Allowed {
				t.Fatalf("Decide = %+v, want %s", d, tc.want)
			}
		})
	}
	if ReasonDisabled.Unusable() {
		t.Error("disabled must not be Unusable: the key is fine, the operator turned it off")
	}
}

// TestResolveDisabledNeverReadsTheKeychain pins the other half of the same
// rule: the toggle refuses the run before the keychain or the ledger is
// read, and the refusal neither halts nor falls back — the stage simply
// runs on the adapter's default login.
func TestResolveDisabledNeverReadsTheKeychain(t *testing.T) {
	keys := &fakeKeys{value: testKey}
	r, _ := newResolver(t, keys)
	sc := scope(10, "")
	sc.Enabled = false
	g := r.Resolve(sc, "anthropic", "acme/app", 0)
	if g.Granted() || g.Env != nil || g.Auth != AuthNone || g.Fingerprint != "" {
		t.Fatalf("disabled scope got %+v", g)
	}
	if g.Decision.Reason != ReasonDisabled {
		t.Fatalf("reason = %q, want disabled", g.Decision.Reason)
	}
	if g.Unusable() || g.Halts() {
		t.Fatal("a disabled key is not unusable and never halts")
	}
	if keys.calls != 0 {
		t.Fatalf("keychain read %d times for a scope the toggle turns off", keys.calls)
	}
}

func TestDescribeReportsASwitchedOffKeyWithoutGrantingIt(t *testing.T) {
	keys := &fakeKeys{value: testKey}
	r, l := newResolver(t, keys)
	fp := keychain.Fingerprint(testKey)
	if err := l.Record(fp, "run", "acme/app", "dev", 3.25); err != nil {
		t.Fatal(err)
	}
	sc := scope(10, "")
	sc.Enabled = false
	g := r.Describe(l, sc, "anthropic", "acme/app")
	if g.Decision.Reason != ReasonDisabled || g.Granted() || g.Env != nil || g.Auth != AuthNone {
		t.Fatalf("Describe granted a switched-off key: %+v", g)
	}
	if g.Fingerprint != fp || g.Decision.SpentUSD != 3.25 || g.Decision.CapUSD != 10 {
		t.Fatalf("fingerprint/spend = %q/%v/%v, want %q/3.25/10", g.Fingerprint, g.Decision.SpentUSD, g.Decision.CapUSD, fp)
	}
	if keys.calls != 1 {
		t.Fatalf("keychain read %d times, want 1 (the report's own read)", keys.calls)
	}
	if run := r.ResolveWith(l, sc, "anthropic", "acme/app", 0); run.Fingerprint != "" || keys.calls != 1 {
		t.Fatalf("the run path touched the keychain after Describe: %+v, calls %d", run, keys.calls)
	}

	none, _ := newResolver(t, &fakeKeys{})
	if g := none.Describe(l, sc, "anthropic", "acme/app"); g.Fingerprint != "" || g.Decision.SpentUSD != 0 {
		t.Fatalf("no stored key still reported one: %+v", g)
	}
	if g := r.Describe(nil, sc, "anthropic", "acme/app"); g.Fingerprint != "" {
		t.Fatalf("no ledger still reported a fingerprint: %+v", g)
	}
	envKeys := &Resolver{Keys: envSourceKeys{}, Getenv: func(string) string { return "" }, Now: func() time.Time { return testNow }}
	if g := envKeys.Describe(l, sc, "anthropic", "acme/app"); g.Fingerprint != "" {
		t.Fatalf("an environment key was described as stored: %+v", g)
	}
	on := scope(10, "")
	if got, want := r.Describe(l, on, "anthropic", "acme/app"), r.ResolveWith(l, on, "anthropic", "acme/app", 0); got.Fingerprint != want.Fingerprint ||
		got.Decision != want.Decision || got.Auth != want.Auth {
		t.Fatalf("Describe differs from ResolveWith for an enabled key: %+v vs %+v", got, want)
	}
}

func TestLedgerRecordKeepsTotalFinite(t *testing.T) {
	l, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []float64{math.NaN(), math.Inf(1), -3, 1} {
		if err := l.Record("fp", "r", "acme/app", "s", v); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := l.Spent("fp"); err != nil || got != 1 {
		t.Fatalf("Spent = %v (err %v), want 1", got, err)
	}
	if err := l.Record("", "r", "acme/app", "s", 1); err == nil {
		t.Fatal("an empty fingerprint was recorded")
	}
}

type envSourceKeys struct{}

func (envSourceKeys) ResolveProviderKey(keychain.Provider) (keychain.Result, error) {
	return keychain.Result{Value: "sk-env", Source: keychain.SourceEnv}, nil
}

func TestResolveOtherBranches(t *testing.T) {
	r, _ := newResolver(t, &fakeKeys{value: testKey})
	if g := r.Resolve(scope(10, ""), "no-such-provider", "acme/app", 0); g.Env != nil || g.Auth != AuthNone {
		t.Fatalf("unknown provider: %+v", g)
	}
	r.Keys = envSourceKeys{}
	if g := r.Resolve(scope(10, ""), "anthropic", "acme/app", 0); g.Auth != AuthEnv || g.Env != nil {
		t.Fatalf("keychain-reported env source: %+v", g)
	}
}

func TestProviders_SortedDistinct(t *testing.T) {
	got := Providers()
	if len(got) != 1 || got[0] != "anthropic" {
		t.Fatalf("Providers() = %v", got)
	}
}
