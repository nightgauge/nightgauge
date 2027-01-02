package hooks

import (
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/careful"
	"github.com/nightgauge/nightgauge/internal/config"
)

// TestEvaluatePreToolUse_EveryCheckStillDenies pins that folding the four hooks
// into one process dropped none of them: each case is a call only one of the
// checks denies.
func TestEvaluatePreToolUse_EveryCheckStillDenies(t *testing.T) {
	cases := []struct {
		name    string
		stage   string
		careful bool
		input   []byte
		want    string // in the reason; "" means allowed
	}{
		{name: "workflow gate, destructive git", input: makeGateInput("Bash", BashToolInput{Command: "git reset --hard"}), want: "Destructive git operation"},
		{name: "workflow gate, sensitive file", input: makeGateInput("Write", FileToolInput{FilePath: "/x/.env"}), want: "sensitive file"},
		{name: "careful gate", careful: true, input: makeGateInput("Bash", BashToolInput{Command: `psql -c "DROP TABLE users"`}), want: "/careful is ON"},
		{name: "stage gate", stage: "feature-planning", input: makeGateInput("Bash", BashToolInput{Command: "gh pr create"}), want: "feature-planning stage"},
		{name: "foreground full gate", input: makeGateInput("Bash", BashToolInput{Command: "bash scripts/ci-local.sh"}), want: "full local gate"},
		{name: "ordinary command", input: makeGateInput("Bash", BashToolInput{Command: "ls -la"})},
		{name: "ordinary edit", input: makeGateInput("Edit", FileToolInput{FilePath: "/x/main.go"})},
		{name: "malformed payload", input: []byte("{not json")},
		{name: "empty payload"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(skipWorkflowGateEnv, "")
			t.Setenv("NIGHTGAUGE_STAGE", tc.stage)
			root := gittestRepo(t)
			t.Chdir(root)
			if tc.careful {
				if err := careful.Enable(root, 0, ""); err != nil {
					t.Fatal(err)
				}
			}
			got := EvaluatePreToolUse(tc.input, GateSettings{})
			if tc.want == "" {
				if got.Decision != "allow" {
					t.Fatalf("want allow, got %+v", got)
				}
				return
			}
			if got.Decision != "block" || !strings.Contains(got.Reason, tc.want) {
				t.Fatalf("want a block naming %q, got %+v", tc.want, got)
			}
		})
	}
}

// TestGateSettings_ReadOnlyWhenNeeded: reading the configuration starts git
// processes, and the gate runs before every tool call, so a command that no
// configurable rule covers must read none of it.
func TestGateSettings_ReadOnlyWhenNeeded(t *testing.T) {
	t.Setenv(skipWorkflowGateEnv, "")
	t.Setenv("NIGHTGAUGE_STAGE", "")
	t.Chdir(gittestRepo(t))

	cases := []struct {
		name, command, want string
	}{
		{"ordinary command", "go test ./... && git status", ""},
		{"push", "git push origin topic", "push"},
		{"destructive git", "git branch -D topic", "delete"},
		{"sanitization match", "cat ../../../etc/hosts", "mode"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var read []string
			settings := GateSettings{
				SanitizationMode: func() config.SanitizationMode {
					read = append(read, "mode")
					return config.SanitizationModeBlock
				},
				PushGate:               func() *config.PushGateConfig { read = append(read, "push"); return nil },
				AllowBranchForceDelete: func() bool { read = append(read, "delete"); return false },
			}
			EvaluateGateWithSettings(makeGateInput("Bash", BashToolInput{Command: tc.command}), settings)
			if got := strings.Join(read, ","); got != tc.want {
				t.Errorf("%q read settings %q, want %q", tc.command, got, tc.want)
			}
		})
	}
}
