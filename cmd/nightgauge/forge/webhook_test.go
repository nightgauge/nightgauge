package forgecmd

import (
	"testing"

	"github.com/spf13/cobra"
)

// A positional argument must fail validation before RunE can bind a
// listener (#3670).
func TestWebhookServeRejectsPositionalArgs(t *testing.T) {
	cmd := webhookServeCmd()
	if cmd.Args == nil {
		t.Fatal("forge webhook serve has no Args validator")
	}
	if err := cmd.Args(cmd, nil); err != nil {
		t.Fatalf("no positionals: %v", err)
	}
	if err := cmd.Args(cmd, []string{"status"}); err == nil {
		t.Fatal("forge webhook serve accepted a positional argument")
	}
	ran := false
	cmd.RunE = func(*cobra.Command, []string) error { ran = true; return nil }
	cmd.SetArgs([]string{"status"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("Execute with a positional argument returned nil")
	}
	if ran {
		t.Fatal("RunE ran despite the positional argument")
	}
}
