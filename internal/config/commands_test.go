package config

import (
	"testing"

	"github.com/nightgauge/nightgauge/internal/detect"
)

// TestLoadCommandOverrides_MergesEveryTier pins #3493: each commands.* key
// reaches the overrides from whichever tier sets it, and a later tier
// overriding one key leaves an earlier tier's other keys in place.
func TestLoadCommandOverrides_MergesEveryTier(t *testing.T) {
	withMachineConfig(t, `
commands:
  format: machine-format
  test: machine-test
`)
	dir := t.TempDir()
	writeProjectYAML(t, dir, `
owner: demo
commands:
  lint: project-lint
  typecheck: project-typecheck
  build: project-build
  test: project-test
`)
	writeLocalYAML(t, dir, `
commands:
  test: local-test
  analyze: local-analyze
`)

	got, err := LoadCommandOverrides(dir)
	if err != nil {
		t.Fatalf("LoadCommandOverrides: %v", err)
	}
	want := detect.CommandOverrides{
		Format:    "machine-format",
		Lint:      "project-lint",
		Typecheck: "project-typecheck",
		Build:     "project-build",
		Test:      "local-test",
		Analyze:   "local-analyze",
	}
	if got != want {
		t.Errorf("overrides = %+v, want %+v", got, want)
	}
}

func TestLoadCommandOverrides_NoneConfigured(t *testing.T) {
	withNoMachineConfig(t)
	dir := t.TempDir()
	writeProjectYAML(t, dir, "owner: demo\n")
	got, err := LoadCommandOverrides(dir)
	if err != nil {
		t.Fatalf("LoadCommandOverrides: %v", err)
	}
	if got != (detect.CommandOverrides{}) {
		t.Errorf("overrides = %+v, want none", got)
	}
}

func TestLoadCommandOverrides_BrokenConfigErrors(t *testing.T) {
	withNoMachineConfig(t)
	dir := t.TempDir()
	writeProjectYAML(t, dir, "commands: [unterminated\n")
	if _, err := LoadCommandOverrides(dir); err == nil {
		t.Fatal("want an error for an unparseable project config")
	}
}

func TestCommandsConfigOverrides_Nil(t *testing.T) {
	var c *CommandsConfig
	if c.Overrides() != (detect.CommandOverrides{}) {
		t.Error("nil CommandsConfig must yield no overrides")
	}
}
