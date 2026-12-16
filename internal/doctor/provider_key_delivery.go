package doctor

// The `provider_key_delivery` arm (#4174).
//
// A machine-tier provider key scope is in force and a key is stored, yet no
// recent stage in scope ran on it and its ledger is empty. Before #4174 every
// extension-run stage was decided with an empty adapter name and silently got
// no key; this arm makes that class of gap loud the next time it opens.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/providerkey"
	"github.com/nightgauge/nightgauge/internal/state"
)

const (
	providerKeyDeliveryCheck  = "provider_key_delivery"
	providerKeyDeliveryCode   = "NGD053"
	providerKeyDeliveryWindow = 7 * 24 * time.Hour
)

// providerKeyDeliveryInput is everything the arm reads, injected for tests.
type providerKeyDeliveryInput struct {
	scope func(provider string) *config.ProviderAPIKeyScope
	// fingerprint returns the stored key's fingerprint, "" when none.
	fingerprint func(provider string) string
	// ledgerHasEntries reports whether the key's ledger records any spend.
	ledgerHasEntries func(fp string) bool
	records          []state.V2RunRecord
	now              time.Time
}

func providerKeyDeliveryFindings(in providerKeyDeliveryInput) ([]Finding, string) {
	var findings []Finding
	var notes []string
	since := in.now.Add(-providerKeyDeliveryWindow)
	for _, p := range providerkey.Providers() {
		sc := in.scope(p)
		if sc == nil || len(sc.UseFor.Repos) == 0 || sc.Expired(in.now) {
			continue
		}
		fp := in.fingerprint(p)
		if fp == "" {
			notes = append(notes, p+": no stored key")
			continue
		}
		stages, delivered := 0, false
		repos := map[string]bool{}
		for _, r := range in.records {
			if !sc.InScope(r.Repo) {
				continue
			}
			if t, err := time.Parse(time.RFC3339, r.StartedAt); err != nil || t.Before(since) {
				continue
			}
			for _, st := range r.Stages {
				stages++
				repos[r.Repo] = true
				if st.ProviderAuth == string(providerkey.AuthStoredKey) {
					delivered = true
				}
			}
		}
		if stages == 0 {
			notes = append(notes, p+": no recent stages in scope")
			continue
		}
		if delivered || in.ledgerHasEntries(fp) {
			notes = append(notes, p+": stored key reached a stage")
			continue
		}
		var rs []string
		for r := range repos {
			rs = append(rs, r)
		}
		sort.Strings(rs)
		findings = append(findings, newFinding(providerKeyDeliveryCheck, providerKeyDeliveryCode, SeverityWarning,
			fmt.Sprintf("provider-key-undelivered: stored %s key %s never reached a stage", p, fp),
			fmt.Sprintf("A %s API key scope is in force for %s and a key is stored, but none of the %d "+
				"stages run there in the last %s used it (provider_auth stored_key) and its spend ledger "+
				"is empty. Check the adapter auth row of `nightgauge doctor --adapters claude`, update "+
				"the VS Code extension, and see #4174.",
				p, strings.Join(rs, ", "), stages, providerKeyDeliveryWindow),
			map[string]string{"provider": p, "fingerprint": fp, "stages": fmt.Sprint(stages),
				"repos": strings.Join(rs, ","), "window": providerKeyDeliveryWindow.String()},
			nil,
			manualRemedy("verify", "Verify the stored key reaches a stage", providerKeyDeliveryCheck,
				"Run `nightgauge doctor --adapters claude` and read the auth row",
				"Update the Nightgauge VS Code extension and re-run a stage in scope")))
	}
	if len(findings) > 0 {
		return findings, fmt.Sprintf("%d stored key(s) in scope never delivered", len(findings))
	}
	if len(notes) == 0 {
		return nil, "no provider key scope in force"
	}
	return nil, strings.Join(notes, "; ")
}

// providerKeyDeliveryLive wires the arm to the machine config, keychain,
// ledger and this workspace's history.
func providerKeyDeliveryLive(_ context.Context, env *Env) ([]Finding, string) {
	cfg := env.Cfg
	if cfg == nil {
		return nil, "no configuration loaded"
	}
	resolver := providerkey.NewResolver(nil)
	var ledger *providerkey.Ledger
	dir, err := providerkey.DefaultDir()
	if err == nil {
		ledger, err = providerkey.Open(dir)
	}
	if err != nil {
		return nil, fmt.Sprintf("provider-spend ledger could not be opened: %v", err)
	}
	records, err := state.NewHistoryWriter(env.Cwd).ReadRecentV2(0, int(providerKeyDeliveryWindow/(24*time.Hour)))
	if err != nil {
		return nil, fmt.Sprintf("pipeline history could not be read: %v", err)
	}
	return providerKeyDeliveryFindings(providerKeyDeliveryInput{
		scope: cfg.ProviderKeyScope,
		fingerprint: func(p string) string {
			sc := cfg.ProviderKeyScope(p)
			repo := ""
			if sc != nil && len(sc.UseFor.Repos) > 0 {
				repo = sc.UseFor.Repos[0]
			}
			return resolver.ResolveWith(ledger, sc, p, repo, 0).Fingerprint
		},
		ledgerHasEntries: func(fp string) bool {
			rec, ok, err := ledger.Snapshot(fp)
			return err == nil && ok && (rec.SpentUSD > 0 || len(rec.Recent) > 0)
		},
		records: records,
		now:     env.Now,
	})
}
