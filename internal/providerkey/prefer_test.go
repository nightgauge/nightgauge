package providerkey

import (
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/keychain"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/usagestore"
)

// preferScope is scope(cap, "") with prefer: subscription and onPlan.
func preferScope(cap float64, onPlan string) *config.ProviderAPIKeyScope {
	sc := scope(cap, "")
	sc.Prefer, sc.OnPlanExhausted = config.PreferSubscription, onPlan
	return sc
}

// planLimits is a Resolver.PlanLimits returning limits and counting calls.
func planLimits(calls *int, limits ...PlanLimit) func(string, time.Time) []PlanLimit {
	return func(string, time.Time) []PlanLimit {
		*calls++
		return limits
	}
}

var fiveHour = PlanLimit{Bucket: "five_hour", ResetsAt: testNow.Add(2 * time.Hour)}

// TestResolvePreferKeyIgnoresThePlan: prefer unset or key decides as before
// #4244 and never consults the plan, whatever on_plan_exhausted says.
func TestResolvePreferKeyIgnoresThePlan(t *testing.T) {
	for _, prefer := range []string{"", config.PreferKey} {
		keys := &fakeKeys{value: testKey}
		r, _ := newResolver(t, keys)
		calls := 0
		r.PlanLimits = planLimits(&calls, fiveHour)
		sc := scope(10, "")
		sc.Prefer, sc.OnPlanExhausted = prefer, config.OnPlanExhaustedUseKey
		g := r.Resolve(sc, "anthropic", "acme/app", 0)
		if !g.Granted() || g.Decision.Reason != ReasonGranted || g.Decision.PlanLimit != nil || calls != 0 {
			t.Fatalf("prefer=%q: %+v (plan reads %d)", prefer, g, calls)
		}
	}
}

// TestResolvePreferSubscriptionWait: under wait the stage runs on the
// subscription even while the plan is out, and the keychain is not read.
func TestResolvePreferSubscriptionWait(t *testing.T) {
	for _, onPlan := range []string{"", config.OnPlanExhaustedWait} {
		keys := &fakeKeys{value: testKey}
		r, _ := newResolver(t, keys)
		calls := 0
		r.PlanLimits = planLimits(&calls, fiveHour)
		g := r.Resolve(preferScope(10, onPlan), "anthropic", "acme/app", 0)
		if g.Granted() || g.Env != nil || g.Auth != AuthNone || g.Decision.Reason != ReasonPreferSubscription {
			t.Fatalf("on_plan_exhausted=%q: %+v", onPlan, g)
		}
		if g.Unusable() || g.Halts() || keys.calls != 0 || calls != 0 {
			t.Fatalf("on_plan_exhausted=%q: unusable/halts, or keychain %d / plan %d reads", onPlan, keys.calls, calls)
		}
	}
}

// TestResolveUseKeyWhilePlanIsOut: a bucket at its limit grants the key with
// reason plan_exhausted; once it resets the stage is back on the subscription
// and the keychain is not read.
func TestResolveUseKeyWhilePlanIsOut(t *testing.T) {
	keys := &fakeKeys{value: testKey}
	r, _ := newResolver(t, keys)
	calls := 0
	sevenDay := PlanLimit{Bucket: "seven_day", ResetsAt: testNow.Add(48 * time.Hour)}
	r.PlanLimits = planLimits(&calls, fiveHour, sevenDay)
	sc := preferScope(10, config.OnPlanExhaustedUseKey)
	g := r.Resolve(sc, "anthropic", "acme/app", 1)
	if !g.Granted() || g.Auth != AuthStoredKey || g.Env["ANTHROPIC_API_KEY"] != testKey {
		t.Fatalf("plan out, use_key: %+v", g)
	}
	if g.Decision.Reason != ReasonPlanExhausted || g.Decision.PlanLimit == nil || *g.Decision.PlanLimit != sevenDay {
		t.Fatalf("decision = %+v, want plan_exhausted on seven_day, the last to reset", g.Decision)
	}

	r.PlanLimits = planLimits(&calls) // the bucket reset
	before := keys.calls
	g = r.Resolve(sc, "anthropic", "acme/app", 1)
	if g.Granted() || g.Decision.Reason != ReasonPreferSubscription || g.Auth != AuthNone || keys.calls != before {
		t.Fatalf("after the reset: %+v (keychain reads %d→%d)", g, before, keys.calls)
	}
}

// TestResolveUseKeyCapReachedKeepsOnExhausted: the key's own limits still
// apply during a plan episode, and on_exhausted decides what happens.
func TestResolveUseKeyCapReachedKeepsOnExhausted(t *testing.T) {
	keys := &fakeKeys{value: testKey}
	r, l := newResolver(t, keys)
	calls := 0
	r.PlanLimits = planLimits(&calls, fiveHour)
	_ = l.Record(keychain.Fingerprint(testKey), "run", "acme/app", "dev", 3)
	sc := preferScope(3, config.OnPlanExhaustedUseKey)
	g := r.Resolve(sc, "anthropic", "acme/app", 0)
	if g.Granted() || g.Decision.Reason != ReasonCapReached || g.Auth != AuthFallbackSubscription || g.Halts() {
		t.Fatalf("cap reached under fallback: %+v", g)
	}
	sc.OnExhausted = config.OnExhaustedHalt
	if g := r.Resolve(sc, "anthropic", "acme/app", 0); !g.Halts() || g.Decision.Reason != ReasonCapReached {
		t.Fatalf("cap reached under halt: %+v", g)
	}
}

// TestResolveUseKeyKeepsScopeAndToggle: out of scope or switched off, a plan
// episode grants nothing, and neither the keychain nor the plan is read.
func TestResolveUseKeyKeepsScopeAndToggle(t *testing.T) {
	keys := &fakeKeys{value: testKey}
	r, _ := newResolver(t, keys)
	calls := 0
	r.PlanLimits = planLimits(&calls, fiveHour)
	sc := preferScope(10, config.OnPlanExhaustedUseKey)
	if g := r.Resolve(sc, "anthropic", "acme/other", 0); g.Granted() || g.Decision.Reason != ReasonOutOfScope {
		t.Fatalf("out of scope: %+v", g)
	}
	sc.Enabled = false
	if g := r.Resolve(sc, "anthropic", "acme/app", 0); g.Granted() || g.Decision.Reason != ReasonDisabled {
		t.Fatalf("disabled: %+v", g)
	}
	if keys.calls != 0 || calls != 0 {
		t.Fatalf("keychain %d / plan %d reads", keys.calls, calls)
	}
}

// TestAccountPlanLimitsReadsTheStore: the default PlanLimits reads the
// account's rate-limit store; a missing store, an expired reading and any
// other provider have none.
func TestAccountPlanLimitsReadsTheStore(t *testing.T) {
	root := t.TempDir()
	t.Setenv(layout.EnvStateHome, root)
	if got := AccountPlanLimits("anthropic", testNow); len(got) != 0 {
		t.Fatalf("missing store: %+v", got)
	}
	resets := testNow.Add(time.Hour)
	if err := usagestore.New(root).Record([]usagestore.Reading{{RateLimitType: "five_hour", Utilization: 100,
		ResetsAt: resets.Unix(), Status: "limited", ObservedAt: testNow}}, testNow); err != nil {
		t.Fatal(err)
	}
	got := AccountPlanLimits("anthropic", testNow)
	if len(got) != 1 || got[0].Bucket != "five_hour" || !got[0].ResetsAt.Equal(resets) {
		t.Fatalf("AccountPlanLimits = %+v", got)
	}
	if got := AccountPlanLimits("openai", testNow); len(got) != 0 {
		t.Fatalf("non-anthropic provider has plan state: %+v", got)
	}
	if got := AccountPlanLimits("anthropic", testNow.Add(2*time.Hour)); len(got) != 0 {
		t.Fatalf("after the reset: %+v", got)
	}
	// A bucket name that is not a plain identifier never reaches a log line.
	if err := usagestore.New(root).Record([]usagestore.Reading{{RateLimitType: "x\nforged log line", Utilization: 100,
		ResetsAt: resets.Add(-time.Minute).Unix(), Status: "limited", ObservedAt: testNow}}, testNow); err != nil {
		t.Fatal(err)
	}
	if got := AccountPlanLimits("anthropic", testNow); len(got) != 1 || got[0].Bucket != "five_hour" {
		t.Fatalf("AccountPlanLimits with an odd bucket name = %+v", got)
	}
}

// TestDescribeReportsAPreferSubscriptionKey: doctor still sees the budget of a
// key prefer: subscription keeps on the shelf.
func TestDescribeReportsAPreferSubscriptionKey(t *testing.T) {
	keys := &fakeKeys{value: testKey}
	r, l := newResolver(t, keys)
	calls := 0
	r.PlanLimits = planLimits(&calls)
	_ = l.Record(keychain.Fingerprint(testKey), "run", "acme/app", "dev", 1.5)
	g := r.Describe(l, preferScope(10, config.OnPlanExhaustedUseKey), "anthropic", "acme/app")
	if g.Granted() || g.Decision.Reason != ReasonPreferSubscription || g.Decision.SpentUSD != 1.5 || g.Fingerprint == "" {
		t.Fatalf("Describe = %+v", g)
	}
}

// TestDescribeReportsAnUnusableStandInKey: under prefer: subscription with
// use_key, a capped, exhausted or expired key reports that reason outside an
// episode, so the report warns before the next episode needs it (#4244).
func TestDescribeReportsAnUnusableStandInKey(t *testing.T) {
	keys := &fakeKeys{value: testKey}
	r, l := newResolver(t, keys)
	calls := 0
	r.PlanLimits = planLimits(&calls)
	_ = l.Record(keychain.Fingerprint(testKey), "run", "acme/app", "dev", 10)
	g := r.Describe(l, preferScope(10, config.OnPlanExhaustedUseKey), "anthropic", "acme/app")
	if g.Granted() || g.Decision.Reason != ReasonCapReached || g.Decision.SpentUSD != 10 {
		t.Fatalf("Describe of a capped stand-in key = %+v", g)
	}
	if g = r.Describe(l, preferScope(10, config.OnPlanExhaustedAsk), "anthropic", "acme/app"); g.Decision.Reason != ReasonCapReached {
		t.Fatalf("Describe under ask = %+v", g)
	}
	// Under wait the key never stands in, so its state is not a reason.
	g = r.Describe(l, preferScope(10, config.OnPlanExhaustedWait), "anthropic", "acme/app")
	if g.Decision.Reason != ReasonPreferSubscription {
		t.Fatalf("Describe under wait = %+v", g)
	}

	expired := preferScope(20, config.OnPlanExhaustedUseKey)
	expired.Expires = testNow.AddDate(0, 0, -2).Format("2006-01-02")
	if g = r.Describe(l, expired, "anthropic", "acme/app"); g.Decision.Reason != ReasonExpired {
		t.Fatalf("Describe of an expired stand-in key = %+v", g)
	}
	if err := l.MarkExhausted(keychain.Fingerprint(testKey), "billing"); err != nil {
		t.Fatal(err)
	}
	if g = r.Describe(l, preferScope(20, config.OnPlanExhaustedUseKey), "anthropic", "acme/app"); g.Decision.Reason != ReasonExhausted {
		t.Fatalf("Describe of an exhausted stand-in key = %+v", g)
	}
}
