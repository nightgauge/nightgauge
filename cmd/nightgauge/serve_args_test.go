package main

import (
	"os"
	"strings"
	"testing"
)

// `nightgauge serve status` used to start a second daemon that took over the
// running one's sidecar and deleted it on exit (#3670). Cobra checks Args
// before any hook or RunE, so a positional argument must fail before the
// daemon claims any state.
func TestServeRejectsPositionalArgs(t *testing.T) {
	for name, args := range map[string][]string{
		"subcommand-like": {"serve", "status"},
		"after flags":     {"serve", "--workspace", t.TempDir(), "x"},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			state := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("NIGHTGAUGE_STATE_HOME", state)
			root := rootCmd()
			root.SetArgs(args)
			root.SetOut(&strings.Builder{})
			root.SetErr(&strings.Builder{})
			err := root.Execute()
			if err == nil {
				t.Fatalf("serve %v: want an argument error, got nil", args[1:])
			}
			if msg := err.Error(); !strings.Contains(msg, "unknown command") &&
				!strings.Contains(msg, "accepts 0 arg(s)") {
				t.Fatalf("serve %v: want a positional-argument error, got %q", args[1:], msg)
			}
			entries, err := os.ReadDir(state)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Fatalf("serve %v left %d entr(ies) in the state home, e.g. %s", args[1:], len(entries), entries[0].Name())
			}
		})
	}
}

// The VS Code extension launches `serve --workspace <dir>` with flags only;
// the validator must keep accepting that.
func TestServeArgsAcceptsNoPositionals(t *testing.T) {
	cmd := serveCmd()
	if cmd.Args == nil {
		t.Fatal("serve has no Args validator")
	}
	if err := cmd.Args(cmd, nil); err != nil {
		t.Fatalf("serve with no positionals: %v", err)
	}
	if err := cmd.Args(cmd, []string{"status"}); err == nil {
		t.Fatal("serve accepted a positional argument")
	}
}
