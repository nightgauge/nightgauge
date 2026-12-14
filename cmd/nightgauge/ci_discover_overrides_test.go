package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCIDiscoverCommands_LocalTierAnalyze pins Part K of #3493: a
// config.local.yaml commands.analyze reaches `ci discover-commands`, the same
// command `build run` runs, because both read the merged tiers.
func TestCIDiscoverCommands_LocalTierAnalyze(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("NIGHTGAUGE_CONFIG_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	dir := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("pubspec.yaml", "name: demo\n")
	write(".nightgauge/config.yaml", "owner: demo\ncommands:\n  lint: project-lint\n")
	write(".nightgauge/config.local.yaml", "commands:\n  analyze: local-analyze\n")

	out := captureStdout(t, func() {
		root := rootCmd()
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		root.SetArgs([]string{"ci", "discover-commands", "--workdir", dir, "--json"})
		if err := root.Execute(); err != nil {
			t.Fatalf("ci discover-commands: %v", err)
		}
	})
	var result struct {
		Commands []string `json:"commands"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("parse output %q: %v", out, err)
	}
	want := "dart fix --apply|project-lint|local-analyze|flutter test"
	if got := strings.Join(result.Commands, "|"); got != want {
		t.Errorf("commands = %q, want %q", got, want)
	}
}

// TestCIDiscoverCommands_BrokenConfigFails: discovery fails on a config that
// cannot load, as `build run` does, instead of silently dropping overrides.
func TestCIDiscoverCommands_BrokenConfigFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("NIGHTGAUGE_CONFIG_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".nightgauge"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".nightgauge", "config.yaml"), []byte("commands: [unterminated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := rootCmd()
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"ci", "discover-commands", "--workdir", dir, "--json"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "load config") {
		t.Fatalf("want a load-config error, got %v", err)
	}
}
