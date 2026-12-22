package doctor

import (
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/state"
)

func TestProviderKeyDeliveryFindings(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cap := 50.0
	scope := &config.ProviderAPIKeyScope{Enabled: true, UseFor: config.ProviderKeyUseFor{Repos: []string{"acme/app"}},
		BudgetUSD: &cap, Expires: "2026-12-31"}
	expired := &config.ProviderAPIKeyScope{Enabled: true, UseFor: scope.UseFor, BudgetUSD: &cap, Expires: "2026-12-01"}
	rec := func(auth string) state.V2RunRecord {
		return state.V2RunRecord{Repo: "acme/app", StartedAt: now.Add(-time.Hour).Format(time.RFC3339),
			Stages: map[string]state.V2StageDetail{"feature-dev": {ProviderAuth: auth}}}
	}
	in := func(sc *config.ProviderAPIKeyScope, ledger bool, recs ...state.V2RunRecord) providerKeyDeliveryInput {
		return providerKeyDeliveryInput{
			scope:            func(string) *config.ProviderAPIKeyScope { return sc },
			fingerprint:      func(string) string { return "fp123" },
			ledgerHasEntries: func(string) bool { return ledger },
			records:          recs, now: now,
		}
	}
	if f, _ := providerKeyDeliveryFindings(in(scope, false, rec(""))); len(f) != 1 || f[0].Code != providerKeyDeliveryCode {
		t.Fatalf("undelivered key not warned: %+v", f)
	}
	for name, c := range map[string]providerKeyDeliveryInput{
		"delivered":  in(scope, false, rec("stored_key")),
		"ledger":     in(scope, true, rec("")),
		"no scope":   in(nil, false, rec("")),
		"expired":    in(expired, false, rec("")),
		"no records": in(scope, false),
		"out of window or scope": in(scope, false,
			state.V2RunRecord{Repo: "acme/app", StartedAt: now.Add(-8 * 24 * time.Hour).Format(time.RFC3339),
				Stages: map[string]state.V2StageDetail{"feature-dev": {}}},
			state.V2RunRecord{Repo: "acme/other", StartedAt: now.Format(time.RFC3339),
				Stages: map[string]state.V2StageDetail{"feature-dev": {}}}),
	} {
		if f, _ := providerKeyDeliveryFindings(c); len(f) != 0 {
			t.Errorf("%s: unexpected finding %+v", name, f)
		}
	}
}

// #4232 AC 1: with the enabled toggle off the arm reports the toggle instead
// of NGD053 — no stage reaching the key is the configured behavior, not a
// delivery gap. The same input with the toggle on must still warn, proving
// the toggle is what silences it.
func TestProviderKeyDeliveryFindings_ToggleOffNotes(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cap := 50.0
	sc := &config.ProviderAPIKeyScope{UseFor: config.ProviderKeyUseFor{Repos: []string{"acme/app"}},
		BudgetUSD: &cap, Expires: "2026-12-31"} // Enabled left false
	in := providerKeyDeliveryInput{
		scope:            func(string) *config.ProviderAPIKeyScope { return sc },
		fingerprint:      func(string) string { return "fp123" },
		ledgerHasEntries: func(string) bool { return false },
		records: []state.V2RunRecord{{Repo: "acme/app", StartedAt: now.Add(-time.Hour).Format(time.RFC3339),
			Stages: map[string]state.V2StageDetail{"feature-dev": {}}}},
		now:           now,
		stageAdapters: func() map[string]string { return map[string]string{"feature-dev": "claude"} },
		repo:          "acme/app",
	}
	f, summary := providerKeyDeliveryFindings(in)
	if len(f) != 0 {
		t.Fatalf("toggle-off scope produced findings: %+v", f)
	}
	for _, want := range []string{"toggle off", "provider.anthropic.api_key.enabled"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary %q does not mention %q", summary, want)
		}
	}
	sc.Enabled = true
	f, summary = providerKeyDeliveryFindings(in)
	if len(f) != 1 || f[0].Code != providerKeyDeliveryCode || strings.Contains(summary, "toggle off") {
		t.Fatalf("toggle-on scope: findings %+v summary %q", f, summary)
	}
}

// #4225 AC 5: a stage resolving to an Anthropic adapter outside
// use_for.adapters is reported; other providers' adapters are not.
func TestProviderKeyDeliveryFindings_AdapterNotOptedIn(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cap := 50.0
	scope := func(adapters ...string) *config.ProviderAPIKeyScope {
		return &config.ProviderAPIKeyScope{Enabled: true, UseFor: config.ProviderKeyUseFor{Repos: []string{"acme/app"},
			Adapters: adapters}, BudgetUSD: &cap, Expires: "2026-12-31"}
	}
	in := func(sc *config.ProviderAPIKeyScope, stages map[string]string, recs ...state.V2RunRecord) providerKeyDeliveryInput {
		return providerKeyDeliveryInput{
			scope:            func(string) *config.ProviderAPIKeyScope { return sc },
			fingerprint:      func(string) string { return "fp123" },
			ledgerHasEntries: func(string) bool { return true },
			records:          recs, now: now,
			stageAdapters: func() map[string]string { return stages },
			repo:          "acme/app",
		}
	}
	mixed := map[string]string{"feature-dev": "claude", "feature-validate": "claude-sdk", "pr-create": "codex"}

	// #4232: the default adapters include claude now, so the withholding
	// case is a scope whose explicit list leaves claude out.
	f, _ := providerKeyDeliveryFindings(in(scope("claude-sdk"), mixed))
	if len(f) != 1 || f[0].Code != providerKeyDeliveryCode || f[0].Severity != SeverityWarning {
		t.Fatalf("explicit claude-sdk-only list with a claude stage: %+v", f)
	}
	text := f[0].Title + " " + f[0].Cause
	for _, want := range []string{"feature-dev→claude", "provider.anthropic.api_key.use_for.adapters", "#4232", "acme/app"} {
		if !strings.Contains(text, want) {
			t.Errorf("finding does not name %q: %s", want, text)
		}
	}
	for _, unwanted := range []string{"pr-create", "codex", "feature-validate"} {
		if strings.Contains(f[0].Evidence["stages"], unwanted) {
			t.Errorf("finding names %q: %s", unwanted, f[0].Evidence["stages"])
		}
	}
	if f[0].Evidence["config_key"] != "provider.anthropic.api_key.use_for.adapters" {
		t.Errorf("config_key = %q", f[0].Evidence["config_key"])
	}

	for name, c := range map[string]providerKeyDeliveryInput{
		"claude opted in": in(scope("claude-sdk", "claude"), mixed),
		"all claude-sdk":  in(scope(), map[string]string{"feature-dev": "claude-sdk"}),
		"codex only":      in(scope(), map[string]string{"feature-dev": "codex"}),
		"no scope":        in(nil, mixed),
		"repo out of scope": func() providerKeyDeliveryInput {
			c := in(scope(), mixed)
			c.repo = "acme/other"
			return c
		}(),
		"repo unknown": func() providerKeyDeliveryInput {
			c := in(scope(), mixed)
			c.repo = ""
			return c
		}(),
	} {
		if f, _ := providerKeyDeliveryFindings(c); len(f) != 0 {
			t.Errorf("%s: unexpected finding %+v", name, f)
		}
	}

	// The undelivered finding carries the opt-in hint when a recorded stage
	// was withheld the key.
	undelivered := in(scope(), nil, state.V2RunRecord{Repo: "acme/app", StartedAt: now.Add(-time.Hour).Format(time.RFC3339),
		Stages: map[string]state.V2StageDetail{"feature-dev": {ProviderKeyReason: "adapter_not_opted_in"}}})
	undelivered.ledgerHasEntries = func(string) bool { return false }
	f, _ = providerKeyDeliveryFindings(undelivered)
	if len(f) != 1 || !strings.Contains(f[0].Title, "provider-key-undelivered") ||
		!strings.Contains(f[0].Cause, "use_for.adapters") {
		t.Fatalf("undelivered finding without the opt-in hint: %+v", f)
	}
}

func TestResolvedStageAdapters(t *testing.T) {
	t.Parallel()
	none := func(string) string { return "" }
	got := resolvedStageAdapters(nil, none)
	if len(got) != len(state.AllPipelineStages) || got["feature-dev"] != "claude" {
		t.Fatalf("no config: %v", got)
	}
	cfg := &config.Config{Pipeline: &config.PipelineConfig{StageAdapters: map[string]string{
		"feature-dev": "claude-headless", "feature-validate": "claude-sdk"}}}
	got = resolvedStageAdapters(cfg, none)
	if got["feature-dev"] != "claude" || got["feature-validate"] != "claude-sdk" || got["pr-create"] != "claude" {
		t.Fatalf("stage config: %v", got)
	}
}

// The opt-in hint is absent when no stage was withheld, and both findings
// fire together when the key is undelivered and a stage is not opted in.
func TestProviderKeyDeliveryFindings_HintOnlyWhenWithheld(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cap := 50.0
	sc := &config.ProviderAPIKeyScope{Enabled: true, UseFor: config.ProviderKeyUseFor{Repos: []string{"acme/app"}},
		BudgetUSD: &cap, Expires: "2026-12-31"}
	in := providerKeyDeliveryInput{
		scope:            func(string) *config.ProviderAPIKeyScope { return sc },
		fingerprint:      func(string) string { return "fp123" },
		ledgerHasEntries: func(string) bool { return false },
		records: []state.V2RunRecord{{Repo: "acme/app", StartedAt: now.Add(-time.Hour).Format(time.RFC3339),
			Stages: map[string]state.V2StageDetail{"feature-dev": {}}}},
		now:           now,
		stageAdapters: func() map[string]string { return map[string]string{"feature-dev": "claude-sdk"} },
		repo:          "acme/app",
	}
	f, _ := providerKeyDeliveryFindings(in)
	if len(f) != 1 || strings.Contains(f[0].Cause, "use_for.adapters") {
		t.Fatalf("undelivered finding with no withheld stage: %+v", f)
	}
	// #4232: claude is in the default adapters, so the withheld stage comes
	// from a scope whose explicit list leaves claude out.
	sc.UseFor.Adapters = []string{"claude-sdk"}
	in.stageAdapters = func() map[string]string { return map[string]string{"feature-dev": "claude"} }
	f, summary := providerKeyDeliveryFindings(in)
	if len(f) != 2 || summary != "2 provider key delivery finding(s)" {
		t.Fatalf("findings = %d, summary = %q", len(f), summary)
	}
	if f[0].Fingerprint == f[1].Fingerprint {
		t.Fatal("the two findings share a fingerprint")
	}
}

// #4244: under prefer: subscription a key no stage reached is configured
// behavior, not a delivery gap.
func TestProviderKeyDeliveryFindings_PreferSubscriptionNotes(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cap := 50.0
	sc := &config.ProviderAPIKeyScope{Enabled: true, UseFor: config.ProviderKeyUseFor{Repos: []string{"acme/app"}},
		BudgetUSD: &cap, Prefer: config.PreferSubscription, OnPlanExhausted: config.OnPlanExhaustedUseKey}
	in := providerKeyDeliveryInput{
		scope:            func(string) *config.ProviderAPIKeyScope { return sc },
		fingerprint:      func(string) string { return "" },
		ledgerHasEntries: func(string) bool { return false },
		records: []state.V2RunRecord{{Repo: "acme/app", StartedAt: now.Add(-time.Hour).Format(time.RFC3339),
			Stages: map[string]state.V2StageDetail{"feature-dev": {}}}},
		now:           now,
		stageAdapters: func() map[string]string { return map[string]string{"feature-dev": "claude"} },
		repo:          "acme/app",
	}
	f, summary := providerKeyDeliveryFindings(in)
	if len(f) != 0 || !strings.Contains(summary, "prefer: subscription (on_plan_exhausted: use_key)") {
		t.Fatalf("prefer: subscription: findings %+v summary %q", f, summary)
	}
	sc.Prefer = config.PreferKey
	in.fingerprint = func(string) string { return "fp123" }
	if f, _ = providerKeyDeliveryFindings(in); len(f) != 1 {
		t.Fatalf("prefer: key: findings %+v, want the undelivered warning", f)
	}
}
