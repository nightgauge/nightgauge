package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMachineProviderKeyScope reads the scope from the machine tier alone
// (#4187).
//
// Serial: swaps the process-wide machine config path.
func TestMachineProviderKeyScope(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	t.Cleanup(swapMachineConfigPath(func() (string, error) { return path, nil }))
	scope := "provider:\n  anthropic:\n    api_key:\n      use_for:\n        repos: [acme/app]\n      budget_usd: 5\n"
	for _, tc := range []struct {
		name, body, wantErr string
		write, wantScope    bool
	}{
		{name: "no machine file"},
		{name: "no provider block", write: true, body: "github_user: someone\n"},
		{name: "scope", write: true, body: scope, wantScope: true},
		{name: "unparseable", write: true, body: "provider: [\n", wantErr: "machine config"},
		{name: "invalid scope", write: true, body: strings.Replace(scope, "budget_usd: 5", "budget_usd: -1", 1), wantErr: "budget_usd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(path)
			if tc.write {
				if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			sc, err := MachineProviderKeyScope("anthropic")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if (sc != nil) != tc.wantScope || (sc != nil && !sc.InScope("acme/app")) {
				t.Fatalf("scope = %+v, want present=%v", sc, tc.wantScope)
			}
		})
	}
}
