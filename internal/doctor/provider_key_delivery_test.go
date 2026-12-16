package doctor

import (
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/state"
)

func TestProviderKeyDeliveryFindings(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cap := 50.0
	scope := &config.ProviderAPIKeyScope{UseFor: config.ProviderKeyUseFor{Repos: []string{"acme/app"}},
		BudgetUSD: &cap, Expires: "2026-12-31"}
	expired := &config.ProviderAPIKeyScope{UseFor: scope.UseFor, BudgetUSD: &cap, Expires: "2026-12-01"}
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
