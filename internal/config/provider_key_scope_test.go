package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func f64(v float64) *float64 { return &v }

func TestProviderAPIKeyScopeValidate(t *testing.T) {
	cases := []struct {
		name  string
		scope ProviderAPIKeyScope
		want  string // substring of the error; "" = valid
	}{
		{"valid", ProviderAPIKeyScope{UseFor: ProviderKeyUseFor{Repos: []string{"acme/app"}}, BudgetUSD: f64(150), Expires: "2026-12-15", OnExhausted: "halt"}, ""},
		{"zero budget", ProviderAPIKeyScope{UseFor: ProviderKeyUseFor{Repos: []string{"acme/app"}}, BudgetUSD: f64(0)}, ""},
		{"no repos no budget", ProviderAPIKeyScope{}, ""},
		{"negative budget", ProviderAPIKeyScope{BudgetUSD: f64(-1)}, "budget_usd must be a non-negative"},
		{"missing budget", ProviderAPIKeyScope{UseFor: ProviderKeyUseFor{Repos: []string{"acme/app"}}}, "budget_usd is required"},
		{"expires not a date", ProviderAPIKeyScope{BudgetUSD: f64(1), Expires: "next tuesday"}, "expires must be a date"},
		{"expires datetime", ProviderAPIKeyScope{BudgetUSD: f64(1), Expires: "2026-12-15T00:00:00Z"}, "expires must be a date"},
		{"bad on_exhausted", ProviderAPIKeyScope{BudgetUSD: f64(1), OnExhausted: "retry"}, "on_exhausted must be"},
		{"bad repo", ProviderAPIKeyScope{UseFor: ProviderKeyUseFor{Repos: []string{"app"}}, BudgetUSD: f64(1)}, "owner/name"},
		{"adapters claude", ProviderAPIKeyScope{BudgetUSD: f64(1), UseFor: ProviderKeyUseFor{Adapters: []string{"claude"}}}, ""},
		{"adapters both", ProviderAPIKeyScope{BudgetUSD: f64(1), UseFor: ProviderKeyUseFor{Adapters: []string{"claude-sdk", "claude"}}}, ""},
		{"adapters codex", ProviderAPIKeyScope{BudgetUSD: f64(1), UseFor: ProviderKeyUseFor{Adapters: []string{"codex"}}}, "use_for.adapters entries must be adapters that use the anthropic key (claude, claude-sdk)"},
		{"adapters unknown", ProviderAPIKeyScope{BudgetUSD: f64(1), UseFor: ProviderKeyUseFor{Adapters: []string{"claude-cli"}}}, "use_for.adapters"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.scope.Validate("anthropic")
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Validate = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate = %v, want error containing %q", err, tc.want)
			}
			if !strings.Contains(err.Error(), "provider.anthropic.api_key") {
				t.Errorf("error does not name the path: %v", err)
			}
		})
	}
}

func TestProviderAPIKeyScopeParse(t *testing.T) {
	t.Run("negative budget rejected at load", func(t *testing.T) {
		_, err := parseYAML([]byte("owner: acme\nprovider:\n  anthropic:\n    api_key:\n      budget_usd: -5\n"))
		if err == nil || !strings.Contains(err.Error(), "budget_usd") {
			t.Fatalf("parseYAML = %v; want a budget_usd error", err)
		}
	})
	t.Run("expires not a date rejected at load (nested)", func(t *testing.T) {
		_, err := parseYAML([]byte("project:\n  owner: acme\n  number: 1\nprovider:\n  anthropic:\n    api_key:\n      budget_usd: 5\n      expires: soon\n"))
		if err == nil || !strings.Contains(err.Error(), "expires") {
			t.Fatalf("parseYAML = %v; want an expires error", err)
		}
	})
	t.Run("unquoted date parses", func(t *testing.T) {
		cfg, err := parseYAML([]byte("owner: acme\nprovider:\n  anthropic:\n    api_key:\n      use_for: {repos: [acme/app]}\n      budget_usd: 5\n      expires: 2026-12-15\n"))
		if err != nil {
			t.Fatalf("parseYAML: %v", err)
		}
		if got := cfg.ProviderKeyScope("anthropic").Expires; got != "2026-12-15" {
			t.Fatalf("expires = %q", got)
		}
	})
	t.Run("sequence refused", func(t *testing.T) {
		if _, err := parseYAML([]byte("owner: acme\nprovider:\n  anthropic:\n    api_key: [a, b]\n")); err == nil {
			t.Fatal("a sequence at api_key was accepted")
		}
	})
}

func TestProviderAPIKeyScopeExpired(t *testing.T) {
	s := &ProviderAPIKeyScope{Expires: "2026-12-15"}
	for _, tc := range []struct {
		at   time.Time
		want bool
	}{
		{time.Date(2026, 12, 15, 23, 59, 59, 0, time.UTC), false},
		{time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC), true},
		{time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), false},
	} {
		if got := s.Expired(tc.at); got != tc.want {
			t.Errorf("Expired(%s) = %v, want %v", tc.at, got, tc.want)
		}
	}
	if (&ProviderAPIKeyScope{}).Expired(time.Now()) {
		t.Error("no expiry reported expired")
	}
	if !(&ProviderAPIKeyScope{Expires: "garbage"}).Expired(time.Now()) {
		t.Error("an unparseable expiry must count as expired")
	}
}

func TestProviderAPIKeyScopeInScope(t *testing.T) {
	s := &ProviderAPIKeyScope{UseFor: ProviderKeyUseFor{Repos: []string{"Acme/App"}}}
	if !s.InScope("acme/app") {
		t.Error("case-insensitive match failed")
	}
	if s.InScope("acme/other") || s.InScope("") {
		t.Error("out-of-scope repo matched")
	}
	var nilScope *ProviderAPIKeyScope
	if nilScope.InScope("acme/app") || nilScope.Mode() != OnExhaustedFallback {
		t.Error("nil scope must select nothing and default to fallback")
	}
}

func TestProviderAPIKeyScopeAdapters(t *testing.T) {
	t.Run("credential-shaped entry is not echoed", func(t *testing.T) {
		key := "sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789"
		sc := ProviderAPIKeyScope{BudgetUSD: f64(1), UseFor: ProviderKeyUseFor{Adapters: []string{key}}}
		err := sc.Validate("anthropic")
		if err == nil || !strings.Contains(err.Error(), "use_for.adapters") {
			t.Fatalf("Validate = %v, want a use_for.adapters error", err)
		}
		if strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "abcdefghijklmnop") {
			t.Fatalf("error echoes the credential: %v", err)
		}
	})
	t.Run("an adapter of another provider is rejected", func(t *testing.T) {
		sc := ProviderAPIKeyScope{BudgetUSD: f64(1), UseFor: ProviderKeyUseFor{Adapters: []string{"claude"}}}
		if err := sc.Validate("openai"); err == nil || !strings.Contains(err.Error(), "use_for.adapters") {
			t.Fatalf("Validate(openai) = %v, want a use_for.adapters error", err)
		}
	})
	t.Run("default includes both claude adapters", func(t *testing.T) {
		var nilScope *ProviderAPIKeyScope
		for _, sc := range []*ProviderAPIKeyScope{nilScope, {}, {UseFor: ProviderKeyUseFor{Adapters: []string{" "}}}} {
			if got := sc.EffectiveAdapters(); len(got) != 2 || got[0] != "claude" || got[1] != "claude-sdk" {
				t.Fatalf("EffectiveAdapters = %v, want [claude claude-sdk]", got)
			}
			if !sc.AllowsAdapter("claude") || !sc.AllowsAdapter("claude-sdk") {
				t.Fatal("default list must allow claude and claude-sdk (#4232)")
			}
		}
	})
	t.Run("listed adapters are allowed", func(t *testing.T) {
		sc := &ProviderAPIKeyScope{UseFor: ProviderKeyUseFor{Adapters: []string{" claude "}}}
		if !sc.AllowsAdapter("claude") || sc.AllowsAdapter("claude-sdk") || sc.AllowsAdapter("") {
			t.Fatalf("AllowsAdapter wrong for %v", sc.EffectiveAdapters())
		}
	})
	t.Run("parses from yaml", func(t *testing.T) {
		cfg, err := parseYAML([]byte("owner: acme\nprovider:\n  anthropic:\n    api_key:\n" +
			"      use_for: {repos: [acme/app], adapters: [claude]}\n      budget_usd: 5\n"))
		if err != nil {
			t.Fatal(err)
		}
		sc := cfg.ProviderKeyScope("anthropic")
		if sc == nil || !sc.AllowsAdapter("claude") || len(sc.UseFor.Repos) != 1 {
			t.Fatalf("parsed scope = %+v", sc)
		}
	})
	t.Run("unknown adapter rejected at load", func(t *testing.T) {
		_, err := parseYAML([]byte("owner: acme\nprovider:\n  anthropic:\n    api_key:\n" +
			"      use_for: {adapters: [gemini]}\n      budget_usd: 5\n"))
		if err == nil || !strings.Contains(err.Error(), "use_for.adapters") {
			t.Fatalf("parseYAML = %v; want a use_for.adapters error", err)
		}
	})
}

// TestWriteMachineValueFlipsToggleWithoutClobbering pins the write path
// behind `nightgauge auth provider enable|disable` (#4232): the yaml.Node
// round-trip flips only the `enabled` leaf — every other key in the scope
// block, and the comments the operator wrote on it, survive both flips.
func TestWriteMachineValueFlipsToggleWithoutClobbering(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	original := "provider:\n  anthropic:\n    api_key:\n" +
		"      # the operator's own note\n" +
		"      use_for:\n        repos: [acme/app]\n        adapters: [claude]\n" +
		"      budget_usd: 200\n      expires: 2027-01-12\n      on_exhausted: fallback\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(swapMachineConfigPath(func() (string, error) { return path, nil }))

	for _, enabled := range []bool{true, false} {
		gotPath, err := WriteMachineValue("provider.anthropic.api_key.enabled", enabled)
		if err != nil || gotPath != path {
			t.Fatalf("WriteMachineValue(%t) = (%q, %v); want (%q, nil)", enabled, gotPath, err, path)
		}
		sc, err := MachineProviderKeyScope("anthropic")
		if err != nil || sc == nil {
			t.Fatalf("MachineProviderKeyScope = (%+v, %v); want the scope", sc, err)
		}
		if sc.Enabled != enabled {
			t.Fatalf("Enabled = %t; want %t after the flip", sc.Enabled, enabled)
		}
		if sc.BudgetUSD == nil || *sc.BudgetUSD != 200 {
			t.Fatalf("budget_usd changed: %v", sc.BudgetUSD)
		}
		if sc.Expires != "2027-01-12" || sc.Mode() != OnExhaustedFallback {
			t.Fatalf("expires/on_exhausted changed: %q %q", sc.Expires, sc.Mode())
		}
		if len(sc.UseFor.Repos) != 1 || sc.UseFor.Repos[0] != "acme/app" ||
			!sc.AllowsAdapter("claude") || sc.AllowsAdapter("claude-sdk") {
			t.Fatalf("use_for changed: %+v", sc.UseFor)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"the operator's own note",
		"repos: [acme/app]",
		"adapters: [claude]",
		"budget_usd: 200",
		"expires: 2027-01-12",
		"on_exhausted: fallback",
		"enabled: false",
	} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("the rewritten machine config lost %q:\n%s", want, data)
		}
	}
}

// TestWriteMachineValueCreatesTheScopeWhenAbsent covers `enable` on a
// machine that has never carried a scope: the nested keys are created
// around the toggle and the result parses back to the same scope.
func TestWriteMachineValueCreatesTheScopeWhenAbsent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	t.Cleanup(swapMachineConfigPath(func() (string, error) { return path, nil }))

	if _, err := WriteMachineValue("provider.anthropic.api_key.enabled", true); err != nil {
		t.Fatal(err)
	}
	sc, err := MachineProviderKeyScope("anthropic")
	if err != nil || sc == nil {
		t.Fatalf("MachineProviderKeyScope = (%+v, %v); want a scope", sc, err)
	}
	if !sc.Enabled {
		t.Fatal("Enabled = false; want true after creation")
	}
	if len(sc.UseFor.Repos) != 0 {
		t.Fatalf("a created scope must name no repository: %+v", sc.UseFor)
	}
}

// TestWriteMachineValueRefusesSymlink keeps the machine file's guard: a
// machine config that is a symlink is refused, exactly as the other
// machine-tier writers do (#4232).
func TestWriteMachineValueRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.yaml")
	link := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(real, []byte("owner: acme\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	t.Cleanup(swapMachineConfigPath(func() (string, error) { return link, nil }))

	if _, err := WriteMachineValue("provider.anthropic.api_key.enabled", true); err == nil {
		t.Fatal("WriteMachineValue through a symlink = nil error; want refusal")
	}
}

// TestProviderAPIKeyScopePreferModes covers prefer and on_plan_exhausted
// (#4244): accepted values, defaults, refusals that never echo the value,
// `config show` defaults, redaction and the repository-tier refusal.
func TestProviderAPIKeyScopePreferModes(t *testing.T) {
	const pasted = "sk-ant-api03-PASTEDKEYPASTEDKEY"
	t.Run("accepted values", func(t *testing.T) {
		for _, p := range []string{"", PreferKey, PreferSubscription} {
			for _, o := range []string{"", OnPlanExhaustedUseKey, OnPlanExhaustedWait, OnPlanExhaustedAsk} {
				s := ProviderAPIKeyScope{BudgetUSD: f64(1), Prefer: p, OnPlanExhausted: o}
				if err := s.Validate("anthropic"); err != nil {
					t.Errorf("prefer=%q on_plan_exhausted=%q: %v", p, o, err)
				}
			}
		}
		for _, m := range []string{"", OnExhaustedFallback, OnExhaustedHalt, OnExhaustedAsk} {
			s := ProviderAPIKeyScope{BudgetUSD: f64(1), OnExhausted: m}
			if err := s.Validate("anthropic"); err != nil {
				t.Errorf("on_exhausted=%q: %v", m, err)
			}
		}
	})
	t.Run("refused values name the allowed ones and not the value", func(t *testing.T) {
		for _, tc := range []struct {
			scope ProviderAPIKeyScope
			want  string
		}{
			{ProviderAPIKeyScope{Prefer: pasted}, `provider.anthropic.api_key.prefer must be "key" or "subscription"`},
			{ProviderAPIKeyScope{OnPlanExhausted: pasted}, `provider.anthropic.api_key.on_plan_exhausted must be "use_key", "wait" or "ask"`},
			{ProviderAPIKeyScope{OnExhausted: pasted}, `provider.anthropic.api_key.on_exhausted must be "fallback", "halt" or "ask"`},
		} {
			err := tc.scope.Validate("anthropic")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Validate = %v, want %q", err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), pasted) {
				t.Errorf("error echoes the value: %v", err)
			}
		}
	})
	t.Run("defaults", func(t *testing.T) {
		var nilScope *ProviderAPIKeyScope
		if nilScope.PreferMode() != PreferKey || nilScope.PlanExhaustedMode() != OnPlanExhaustedWait {
			t.Fatal("nil scope defaults wrong")
		}
		s := &ProviderAPIKeyScope{Prefer: PreferSubscription, OnPlanExhausted: OnPlanExhaustedUseKey}
		if s.PreferMode() != PreferSubscription || s.PlanExhaustedMode() != OnPlanExhaustedUseKey {
			t.Fatal("explicit modes not returned")
		}
	})
	t.Run("parsed from yaml and refused at load", func(t *testing.T) {
		cfg, err := parseYAML([]byte("owner: acme\nprovider:\n  anthropic:\n    api_key:\n" +
			"      budget_usd: 5\n      prefer: subscription\n      on_plan_exhausted: use_key\n"))
		if err != nil {
			t.Fatalf("parseYAML: %v", err)
		}
		sc := cfg.ProviderKeyScope("anthropic")
		if sc.PreferMode() != PreferSubscription || sc.PlanExhaustedMode() != OnPlanExhaustedUseKey {
			t.Fatalf("modes not parsed: %#v", sc)
		}
		_, err = parseYAML([]byte("owner: acme\nprovider:\n  anthropic:\n    api_key:\n      prefer: " + pasted + "\n"))
		if err == nil || !strings.Contains(err.Error(), "prefer must be") || strings.Contains(err.Error(), pasted) {
			t.Fatalf("parseYAML = %v; want a prefer refusal without the value", err)
		}
	})
	t.Run("config show states the defaults", func(t *testing.T) {
		cfg := &Config{Provider: map[string]*ProviderConfig{"anthropic": {APIKey: &ProviderAPIKeyScope{BudgetUSD: f64(1)}}}}
		out, err := Render(cfg, "", false, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"prefer: key", "on_plan_exhausted: wait"} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in:\n%s", want, out)
			}
		}
		if cfg.Provider["anthropic"].APIKey.Prefer != "" {
			t.Error("Render mutated cfg")
		}
	})
	t.Run("redaction keeps both visible", func(t *testing.T) {
		out, err := RedactYAMLBytes([]byte("provider:\n  anthropic:\n    api_key:\n" +
			"      prefer: subscription\n      on_plan_exhausted: use_key\n"))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"prefer: subscription", "on_plan_exhausted: use_key"} {
			if !strings.Contains(string(out), want) {
				t.Errorf("%q redacted:\n%s", want, out)
			}
		}
	})
	t.Run("repository tier refuses both keys", func(t *testing.T) {
		withNoMachineConfig(t)
		dir := t.TempDir()
		writeProjectYAML(t, dir, "owner: acme\nprovider:\n  anthropic:\n    api_key:\n"+
			"      prefer: subscription\n      on_plan_exhausted: use_key\n")
		_, err := LoadMerged(dir)
		if !errors.Is(err, ErrRepoTierCredential) {
			t.Fatalf("LoadMerged: err = %v, want ErrRepoTierCredential", err)
		}
		if !strings.Contains(err.Error(), "prefer, on_plan_exhausted") {
			t.Errorf("the refusal does not name both keys as machine-owned: %v", err)
		}
	})
}
