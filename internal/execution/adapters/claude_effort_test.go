package adapters

import (
	"slices"
	"strings"
	"testing"
)

// Both claude-spawning adapters pass the envelope's effort to the CLI, and
// leave the flag out without one (#4569).
func TestClaudeAdaptersPassEffort(t *testing.T) {
	for _, a := range []SkillRunner{NewClaudeAdapter(), NewClaudeSdkAdapter()} {
		_, args, _ := a.BuildCommand(RunOptions{Model: "opus", Effort: "low"})
		if i := slices.Index(args, "--effort"); i < 0 || i+1 >= len(args) || args[i+1] != "low" {
			t.Errorf("%s: args = %v, want --effort low", a.Name(), args)
		}
		_, args, _ = a.BuildCommand(RunOptions{Model: "opus"})
		if slices.Contains(args, "--effort") {
			t.Errorf("%s: --effort passed without one: %v", a.Name(), args)
		}
	}
}

func TestClaudeAdaptersValidateEffort(t *testing.T) {
	for _, a := range []SkillRunner{NewClaudeAdapter(), NewClaudeSdkAdapter()} {
		v, ok := a.(interface {
			ValidateEffort(model, effort string) error
		})
		if !ok {
			t.Fatalf("%s has no effort preflight", a.Name())
		}
		for _, tc := range []struct{ model, effort string }{
			{"opus", "low"}, {"opus", ""}, {"claude-haiku-4-5-20251001", ""}, {"my-local-model", "high"},
		} {
			if err := v.ValidateEffort(tc.model, tc.effort); err != nil {
				t.Errorf("%s: ValidateEffort(%q, %q) = %v, want nil", a.Name(), tc.model, tc.effort, err)
			}
		}
		for _, tc := range []struct{ model, effort, want string }{
			{"claude-haiku-4-5-20251001", "high", "no effort levels"}, {"opus", "extreme", "supports: low"},
		} {
			if err := v.ValidateEffort(tc.model, tc.effort); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: ValidateEffort(%q, %q) = %v, want an error naming %q", a.Name(), tc.model, tc.effort, err, tc.want)
			}
		}
	}
}
