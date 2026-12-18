package config

import (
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
	t.Run("default is claude-sdk only", func(t *testing.T) {
		var nilScope *ProviderAPIKeyScope
		for _, sc := range []*ProviderAPIKeyScope{nilScope, {}, {UseFor: ProviderKeyUseFor{Adapters: []string{" "}}}} {
			if got := sc.EffectiveAdapters(); len(got) != 1 || got[0] != "claude-sdk" {
				t.Fatalf("EffectiveAdapters = %v, want [claude-sdk]", got)
			}
			if sc.AllowsAdapter("claude") || !sc.AllowsAdapter("claude-sdk") {
				t.Fatal("default list must allow claude-sdk and refuse claude")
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
