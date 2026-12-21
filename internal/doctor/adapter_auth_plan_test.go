package doctor

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/providerkey"
)

// TestAdapterAuth_PlanEpisode (#4244): the doctor row states prefer and
// on_plan_exhausted, and names the plan bucket, its reset and the key's
// remaining budget while a use_key episode runs. It never carries the key.
func TestAdapterAuth_PlanEpisode(t *testing.T) {
	sc := scope(10, "2027-06-30", "fallback")
	sc.Prefer, sc.OnPlanExhausted = config.PreferSubscription, config.OnPlanExhaustedUseKey
	resets := authNow.Add(90 * time.Minute)
	limits := []providerkey.PlanLimit{{Bucket: "five_hour", ResetsAt: resets}}

	p := authProbeFor(t, authCase{key: fakeStoredKey, scope: sc, spent: 4, now: authNow,
		planLimits: func(string, time.Time) []providerkey.PlanLimit { return limits }})

	h := checkAdapter("claude-sdk", p)
	if h.Auth.Source != AuthSourceStoredKey || h.Auth.Reason != "" {
		t.Fatalf("auth during the episode = %+v, want stored_key", h.Auth)
	}
	b := h.Auth.Budget
	if b == nil || h.Auth.Prefer != "subscription" || h.Auth.OnPlanExhausted != "use_key" {
		t.Fatalf("auth = %+v, budget = %+v", h.Auth, b)
	}
	e := b.PlanEpisode
	if e == nil || e.Bucket != "five_hour" || e.ResetsAt != "2026-12-03T13:30:00Z" || e.RemainingUSD != 6 {
		t.Fatalf("plan episode = %+v", e)
	}
	raw, _ := json.Marshal(h)
	for _, want := range []string{`"prefer":"subscription"`, `"on_plan_exhausted":"use_key"`,
		`"plan_episode":{"bucket":"five_hour","resets_at":"2026-12-03T13:30:00Z","remaining_usd":6}`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("row JSON lacks %s: %s", want, raw)
		}
	}
	if strings.Contains(string(raw), fakeStoredKey) {
		t.Fatal("row JSON carries the key")
	}

	limits = nil // the bucket reset
	if h := checkAdapter("claude-sdk", p); h.Auth.Budget == nil || h.Auth.Budget.PlanEpisode != nil ||
		h.Auth.Reason != string(providerkey.ReasonPreferSubscription) {
		t.Fatalf("after the reset: %+v / %+v", h.Auth, h.Auth.Budget)
	}

	sc.OnPlanExhausted = config.OnPlanExhaustedWait
	limits = []providerkey.PlanLimit{{Bucket: "five_hour", ResetsAt: resets}}
	if h := checkAdapter("claude-sdk", p); h.Auth.Budget == nil || h.Auth.Budget.PlanEpisode != nil ||
		h.Auth.OnPlanExhausted != "wait" {
		t.Fatalf("episode under wait: %+v", h.Auth.Budget)
	}
}

// TestAdapterAuth_DefaultPreferModes: an unset scope reports the defaults.
func TestAdapterAuth_DefaultPreferModes(t *testing.T) {
	p := authProbeFor(t, authCase{key: fakeStoredKey, scope: scope(10, "", ""), now: authNow})
	h := checkAdapter("claude-sdk", p)
	if b := h.Auth.Budget; b == nil || h.Auth.Prefer != "key" || h.Auth.OnPlanExhausted != "wait" || b.PlanEpisode != nil {
		t.Fatalf("auth = %+v, budget = %+v", h.Auth, b)
	}
}

// TestAdapterAuth_PreferModesWithoutAKey (#4244): the scope's modes are shown
// when no key is stored, so the budget is absent, and only when there is a scope.
func TestAdapterAuth_PreferModesWithoutAKey(t *testing.T) {
	sc := scope(10, "", "")
	sc.Prefer, sc.OnPlanExhausted = config.PreferSubscription, config.OnPlanExhaustedUseKey
	h := checkAdapter("claude-sdk", authProbeFor(t, authCase{scope: sc, now: authNow,
		planLimits: func(string, time.Time) []providerkey.PlanLimit { return nil }}))
	if h.Auth.Budget != nil || h.Auth.Prefer != "subscription" || h.Auth.OnPlanExhausted != "use_key" {
		t.Fatalf("auth without a stored key = %+v", h.Auth)
	}
	h = checkAdapter("claude-sdk", authProbeFor(t, authCase{now: authNow}))
	if h.Auth.Prefer != "" || h.Auth.OnPlanExhausted != "" {
		t.Fatalf("auth without a scope = %+v", h.Auth)
	}
}

// TestAdapterAuth_PlanEpisodeOnlyWhenGranted (#4244): during an episode the
// row names it only when the gate grants the key for it.
func TestAdapterAuth_PlanEpisodeOnlyWhenGranted(t *testing.T) {
	limits := func(string, time.Time) []providerkey.PlanLimit {
		return []providerkey.PlanLimit{{Bucket: "five_hour", ResetsAt: authNow.Add(time.Hour)}}
	}
	mk := func() *config.ProviderAPIKeyScope {
		sc := scope(10, "2027-06-30", "fallback")
		sc.Prefer, sc.OnPlanExhausted = config.PreferSubscription, config.OnPlanExhaustedUseKey
		return sc
	}
	disabled := mk()
	disabled.Enabled = false
	notOptedIn := mk()
	notOptedIn.UseFor.Adapters = []string{"codex"}
	for name, c := range map[string]authCase{
		"disabled":     {key: fakeStoredKey, scope: disabled, now: authNow, planLimits: limits},
		"not-opted-in": {key: fakeStoredKey, scope: notOptedIn, now: authNow, planLimits: limits},
		"cap-reached":  {key: fakeStoredKey, scope: mk(), spent: 10, now: authNow, planLimits: limits},
		"exhausted":    {key: fakeStoredKey, scope: mk(), exhausted: true, now: authNow, planLimits: limits},
	} {
		h := checkAdapter("claude-sdk", authProbeFor(t, c))
		if h.Auth == nil || h.Auth.Source == AuthSourceStoredKey {
			t.Fatalf("%s: auth = %+v, want the key refused", name, h.Auth)
		}
		if h.Auth.Budget != nil && h.Auth.Budget.PlanEpisode != nil {
			t.Errorf("%s: plan episode on a refused row: %+v", name, h.Auth.Budget.PlanEpisode)
		}
	}
}

// TestAdapterAuth_CappedStandInKeyWarns (#4244): outside an episode a stand-in
// key at its cap is reported, before the episode that would need it.
func TestAdapterAuth_CappedStandInKeyWarns(t *testing.T) {
	sc := scope(10, "2027-06-30", "fallback")
	sc.Prefer, sc.OnPlanExhausted = config.PreferSubscription, config.OnPlanExhaustedUseKey
	h := checkAdapter("claude-sdk", authProbeFor(t, authCase{key: fakeStoredKey, scope: sc, spent: 10, now: authNow,
		planLimits: func(string, time.Time) []providerkey.PlanLimit { return nil }}))
	if len(h.Warnings) != 1 || !strings.Contains(h.Warnings[0], string(providerkey.ReasonCapReached)) {
		t.Fatalf("warnings for a capped stand-in key = %q, want one naming cap_reached", h.Warnings)
	}
}
