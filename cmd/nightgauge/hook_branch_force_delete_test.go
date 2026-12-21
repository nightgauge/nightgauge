package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWorkflowGate_BranchForceDeleteSwitch drives `nightgauge hook
// workflow-gate` end to end for hooks.allow_branch_force_delete (#4284): the
// switch is read from the machine tier in a repository with no nightgauge
// config, a repository tier cannot turn it on, and it opens forced branch
// deletion only.
func TestWorkflowGate_BranchForceDeleteSwitch(t *testing.T) {
	t.Setenv("NIGHTGAUGE_SKIP_WORKFLOW_GATE", "")
	on := "hooks:\n  allow_branch_force_delete: true\n"
	cases := []struct {
		name      string
		machine   string // machine-tier config.yaml ("" = none)
		project   string // repository .nightgauge/config.yaml ("" = none)
		command   string
		wantBlock bool
	}{
		{"no config blocks branch -D", "", "", "git branch -D feat/x", true},
		{"machine switch allows branch -D", on, "", "git branch -D feat/x", false},
		{"machine switch allows --delete --force", on, "", "git branch --delete --force feat/x", false},
		{"machine switch allows bash -c git -C", on, "", "bash -c 'git -C /repo branch -D feat/x'", false},
		{"machine switch keeps reset --hard blocked", on, "", "git reset --hard HEAD", true},
		{"machine switch keeps a chained reset blocked", on, "", "git branch -D feat/x && git reset --hard", true},
		{"machine switch applies in an opted-in repo", on, "owner: nightgauge\n", "git branch -D feat/x", false},
		{"project tier cannot turn it on", "", "owner: nightgauge\n" + on, "git branch -D feat/x", true},
		{"machine false blocks", "hooks:\n  allow_branch_force_delete: false\n", "", "git branch -D feat/x", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			machineHome := t.TempDir()
			t.Setenv("NIGHTGAUGE_CONFIG_HOME", machineHome)
			if tc.machine != "" {
				if err := os.WriteFile(filepath.Join(machineHome, "config.yaml"), []byte(tc.machine), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			root := t.TempDir()
			if tc.project != "" {
				if err := os.MkdirAll(filepath.Join(root, ".nightgauge"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, ".nightgauge", "config.yaml"), []byte(tc.project), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			t.Chdir(root)

			payload, err := json.Marshal(map[string]any{
				"tool_name":  "Bash",
				"tool_input": map[string]string{"command": tc.command},
			})
			if err != nil {
				t.Fatal(err)
			}
			out := strings.TrimSpace(runHookCmd(t, hookWorkflowGateCmd, string(payload)))
			if !tc.wantBlock {
				if out != "" {
					t.Fatalf("%q: want no decision (allowed), got %s", tc.command, out)
				}
				return
			}
			var parsed preToolUseOutput
			if err := json.Unmarshal([]byte(out), &parsed); err != nil {
				t.Fatalf("%q: want a denial, got %q (%v)", tc.command, out, err)
			}
			if parsed.HookSpecificOutput.PermissionDecision != "deny" {
				t.Fatalf("%q: permissionDecision = %q, want deny", tc.command, parsed.HookSpecificOutput.PermissionDecision)
			}
		})
	}
}
