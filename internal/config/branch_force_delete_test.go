package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMachineAllowsBranchForceDelete pins how the machine-tier switch is read
// (#4284): only a value that decodes as boolean true turns it on, and every
// failure leaves forced branch deletion blocked.
func TestMachineAllowsBranchForceDelete(t *testing.T) {
	cases := []struct {
		name     string
		contents string // "" = no machine file
		want     bool
	}{
		{"no machine file", "", false},
		{"no hooks block", "github_user: someone\n", false},
		{"hooks without the key", "hooks:\n  pre_push:\n    timeout_seconds: 60\n", false},
		{"explicit false", "hooks:\n  allow_branch_force_delete: false\n", false},
		{"true", "hooks:\n  allow_branch_force_delete: true\n", true},
		{"true beside push_gate", "hooks:\n  push_gate:\n    block_force_push: true\n  allow_branch_force_delete: true\n", true},
		{"quoted string is not a boolean", "hooks:\n  allow_branch_force_delete: \"true\"\n", false},
		// yaml.v3 decodes yes/no into a bool field, as for every other boolean
		// in the config file.
		{"yes decodes like any config boolean", "hooks:\n  allow_branch_force_delete: yes\n", true},
		{"no", "hooks:\n  allow_branch_force_delete: no\n", false},
		{"number is not a boolean", "hooks:\n  allow_branch_force_delete: 1\n", false},
		{"hooks is not a mapping", "hooks: true\n", false},
		{"unparseable file", "hooks: [\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.contents == "" {
				withNoMachineConfig(t)
			} else {
				withMachineConfig(t, tc.contents)
			}
			if got := MachineAllowsBranchForceDelete(); got != tc.want {
				t.Errorf("MachineAllowsBranchForceDelete() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestBranchForceDeleteIgnoresRepositoryTiers proves a committed project file
// or a local file cannot turn the switch on: it loosens the operator's gate, so
// only the machine tier may (#4284).
func TestBranchForceDeleteIgnoresRepositoryTiers(t *testing.T) {
	withNoMachineConfig(t)
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, ".nightgauge")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	on := "owner: nightgauge\nhooks:\n  allow_branch_force_delete: true\n"
	for _, name := range []string{"config.yaml", "config.local.yaml"} {
		if err := os.WriteFile(filepath.Join(cfgDir, name), []byte(on), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	if MachineAllowsBranchForceDelete() {
		t.Fatal("a project or local tier turned on hooks.allow_branch_force_delete")
	}
}
