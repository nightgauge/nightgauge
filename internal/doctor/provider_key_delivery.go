package doctor

// The `provider_key_delivery` arm (#4174).
//
// A machine-tier provider key scope is in force and a key is stored, yet no
// recent stage in scope ran on it and its ledger is empty. Before #4174 every
// extension-run stage was decided with an empty adapter name and silently got
// no key; this arm makes that class of gap loud the next time it opens.
//
// It also warns when a pipeline stage resolves to an adapter of the scope's
// provider that is not in use_for.adapters (#4225): the gate withholds the key
// from that stage, which runs on the adapter's default login.
//
// A scope whose `enabled` toggle is false reports the toggle off instead of
// NGD053 (#4232): no stage reaching the key is the configured behavior.

import (
	"context"
	"fmt"
	"os"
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
	// stageAdapters maps each pipeline stage to the adapter it resolves to.
	// nil skips the adapter-opt-in check.
	stageAdapters func() map[string]string
	// repo is the owner/name whose config stageAdapters resolves. The
	// adapter-opt-in check runs only when it is in use_for.repos (#4225).
	repo string
}

// notOptedInStages returns "stage→adapter" pairs whose adapter uses provider's
// key but is not in sc's use_for.adapters, sorted, and the distinct adapters.
func notOptedInStages(sc *config.ProviderAPIKeyScope, provider string, stageAdapters map[string]string) (pairs, adapters []string) {
	seen := map[string]bool{}
	for st, a := range stageAdapters {
		if p, ok := providerkey.ProviderForAdapter(a); !ok || p != provider || sc.AllowsAdapter(a) {
			continue
		}
		pairs = append(pairs, st+"→"+a)
		if !seen[a] {
			seen[a] = true
			adapters = append(adapters, a)
		}
	}
	sort.Strings(pairs)
	sort.Strings(adapters)
	return pairs, adapters
}

func providerKeyDeliveryFindings(in providerKeyDeliveryInput) ([]Finding, string) {
	var findings []Finding
	var notes []string
	since := in.now.Add(-providerKeyDeliveryWindow)
	var stageAdapters map[string]string
	if in.stageAdapters != nil {
		stageAdapters = in.stageAdapters()
	}
	for _, p := range providerkey.Providers() {
		sc := in.scope(p)
		if sc == nil || len(sc.UseFor.Repos) == 0 || sc.Expired(in.now) {
			continue
		}
		if !sc.Enabled {
			// #4232: the operator turned the stored key off. Report the
			// toggle instead of NGD053 — no stage reaching the key is the
			// configured behavior, not a delivery gap.
			notes = append(notes, p+": API-key toggle off (provider."+p+".api_key.enabled is false)")
			continue
		}
		configKey := "provider." + p + ".api_key.use_for.adapters"
		var pairs, optOut []string
		if sc.InScope(in.repo) {
			pairs, optOut = notOptedInStages(sc, p, stageAdapters)
		}
		if len(pairs) > 0 {
			findings = append(findings, newFinding(providerKeyDeliveryCheck, providerKeyDeliveryCode, SeverityWarning,
				fmt.Sprintf("provider-key-adapter-not-opted-in: %d stage(s) resolve to %s, outside %s",
					len(pairs), strings.Join(optOut, ", "), configKey),
				fmt.Sprintf("The stored %s key is scoped to %s, but in %s these stages resolve to an adapter "+
					"outside %s (%s): %s. The gate withholds the key from them and they run on the "+
					"adapter's default login. The default adapters now include claude (#4232), so this "+
					"scope's explicit use_for.adapters list is what withholds it: add claude to %s, or "+
					"move the stage to claude-sdk with pipeline.stage_adapters.<stage>.",
					p, strings.Join(sc.UseFor.Repos, ", "), in.repo, configKey, strings.Join(sc.EffectiveAdapters(), ", "),
					strings.Join(pairs, ", "), configKey),
				map[string]string{"provider": p, "stages": strings.Join(pairs, ","),
					"adapters": strings.Join(optOut, ","), "repos": strings.Join(sc.UseFor.Repos, ","), "repo": in.repo,
					"config_key": configKey},
				[]string{"adapter-not-opted-in", p},
				manualRemedy("configure", "Opt the adapter in or move the stage", providerKeyDeliveryCheck,
					"Add the adapter to "+configKey+" in the machine config",
					"Or set pipeline.stage_adapters.<stage>: claude-sdk")))
		}
		if sc.PreferMode() == config.PreferSubscription {
			// #4244: stages run on the subscription by design, and reach the
			// key only while a plan bucket is at its limit under use_key, so a
			// key no stage reached is the configured behavior. Checked before
			// the fingerprint: the live resolver returns before the keychain
			// read under prefer: subscription, so fp is empty here.
			notes = append(notes, p+": prefer: subscription (on_plan_exhausted: "+sc.PlanExhaustedMode()+")")
			continue
		}
		fp := in.fingerprint(p)
		if fp == "" {
			notes = append(notes, p+": no stored key")
			continue
		}
		stages, delivered, withheld := 0, false, false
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
				if st.ProviderKeyReason == string(providerkey.ReasonAdapterNotOptedIn) {
					withheld = true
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
		hint := ""
		if len(pairs) > 0 || withheld {
			hint = fmt.Sprintf(" Stages here resolve to an adapter that is not in %s, so the gate "+
				"withholds the key from them (#4225).", configKey)
		}
		findings = append(findings, newFinding(providerKeyDeliveryCheck, providerKeyDeliveryCode, SeverityWarning,
			fmt.Sprintf("provider-key-undelivered: stored %s key %s never reached a stage", p, fp),
			fmt.Sprintf("A %s API key scope is in force for %s and a key is stored, but none of the %d "+
				"stages run there in the last %s used it (provider_auth stored_key) and its spend ledger "+
				"is empty. Check the adapter auth row of `nightgauge doctor --adapters claude`, update "+
				"the VS Code extension, and see #4174.%s",
				p, strings.Join(rs, ", "), stages, providerKeyDeliveryWindow, hint),
			map[string]string{"provider": p, "fingerprint": fp, "stages": fmt.Sprint(stages),
				"repos": strings.Join(rs, ","), "window": providerKeyDeliveryWindow.String()},
			nil,
			manualRemedy("verify", "Verify the stored key reaches a stage", providerKeyDeliveryCheck,
				"Run `nightgauge doctor --adapters claude` and read the auth row",
				"Update the Nightgauge VS Code extension and re-run a stage in scope")))
	}
	if len(findings) > 0 {
		return findings, fmt.Sprintf("%d provider key delivery finding(s)", len(findings))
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
		records:       records,
		now:           env.Now,
		stageAdapters: func() map[string]string { return resolvedStageAdapters(cfg, os.Getenv) },
		repo:          cfgRepoSlug(cfg),
	})
}

// resolvedStageAdapters maps every pipeline stage to the adapter it resolves
// to, named as the provider-key gate sees it: claude-headless is claude, and
// an unresolved stage runs the CLI default, claude.
func resolvedStageAdapters(cfg *config.Config, getenv func(string) string) map[string]string {
	out := map[string]string{}
	for _, st := range state.AllPipelineStages {
		a := providerKeyAdapterName(strings.TrimSpace(config.ResolveStageAdapter(cfg, string(st), getenv).Adapter))
		if a == "" {
			a = "claude"
		}
		out[string(st)] = a
	}
	return out
}

// cfgRepoSlug is the owner/name the loaded config belongs to, "" when unknown.
func cfgRepoSlug(cfg *config.Config) string {
	if cfg == nil || cfg.Owner == "" || cfg.DefaultRepo == "" {
		return ""
	}
	return cfg.Owner + "/" + cfg.DefaultRepo
}
