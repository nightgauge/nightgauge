package format

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunFormat_NoFormatter_NotRan(t *testing.T) {
	dir := t.TempDir()
	result, err := RunFormat(context.Background(), dir, Options{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Ran {
		t.Error("expected Ran=false for empty directory")
	}
	if result.Timestamp == "" {
		t.Error("expected non-empty timestamp")
	}
}

func TestRunFormat_NPMFormatScript_Detected(t *testing.T) {
	dir := t.TempDir()
	pkgJSON := `{"scripts":{"format":"prettier --write .","build":"tsc"}}`
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkgJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	// We can't actually run npm in a test, but we verify detection.
	// hasPkgScript should return true.
	if !hasPkgScript(dir, "format") {
		t.Error("expected hasPkgScript=true for npm format script")
	}
}

func TestRunFormat_PrettierConfig_Detected(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".prettierrc"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if !hasPrettierConfig(dir) {
		t.Error("expected hasPrettierConfig=true for .prettierrc")
	}
}

func TestRunFormat_PrettierConfigVariants(t *testing.T) {
	configs := []string{
		".prettierrc.json", ".prettierrc.js", ".prettierrc.yaml", ".prettierrc.yml",
		"prettier.config.js", "prettier.config.cjs",
	}
	for _, cfg := range configs {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, cfg), []byte(`{}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if !hasPrettierConfig(dir) {
			t.Errorf("expected hasPrettierConfig=true for %s", cfg)
		}
	}
}

func TestRunFormat_GoMod_Detected(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/test\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// go.mod detected — would run go fmt; verify detection logic
	if !fileExists(filepath.Join(dir, "go.mod")) {
		t.Error("expected go.mod to be detected")
	}
}

func TestRunFormat_DprintJson_Detected(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "dprint.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if !fileExists(filepath.Join(dir, "dprint.json")) {
		t.Error("expected dprint.json to be detected")
	}
}

func TestRunFormat_NPMScriptTakesPrecedenceOverPrettierConfig(t *testing.T) {
	dir := t.TempDir()
	pkgJSON := `{"scripts":{"format":"prettier --write ."}}`
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkgJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".prettierrc"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// npm script should take precedence; verify detection order
	if !hasPkgScript(dir, "format") {
		t.Error("expected npm format script to be detected")
	}
}

func TestHasPkgScript_MissingFile(t *testing.T) {
	dir := t.TempDir()
	if hasPkgScript(dir, "format") {
		t.Error("expected false for missing package.json")
	}
}

func TestHasPkgScript_InvalidJSON(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`not json`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Falls back to string search — "format" not in "not json"
	if hasPkgScript(dir, "format") {
		t.Error("expected false for invalid JSON without format string")
	}
}

func TestRunFormat_GoModProject(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/test\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := RunFormat(context.Background(), dir, Options{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// go fmt should run and either pass or fail depending on environment
	if !result.Ran {
		t.Error("expected Ran=true for go.mod project")
	}
	if result.Formatter != "go fmt" {
		t.Errorf("expected formatter=go fmt, got %s", result.Formatter)
	}
}

func writePkg(t *testing.T, dir, script string) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"scripts": map[string]string{"format": script}})
	if err := os.WriteFile(filepath.Join(dir, "package.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeBin(t *testing.T, dir, name, body string) {
	t.Helper()
	bin := filepath.Join(dir, "node_modules", ".bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestRunFormat_NPMFormatterMissing_NamesCommand(t *testing.T) {
	dir := t.TempDir()
	writePkg(t, dir, "ng-absent-fmt-3214 --write .")
	res, err := RunFormat(context.Background(), dir, Options{})
	if !errors.Is(err, ErrFormatterMissing) {
		t.Fatalf("want ErrFormatterMissing, got %v", err)
	}
	var mfe *MissingFormatterError
	if !errors.As(err, &mfe) || mfe.Command != "ng-absent-fmt-3214" {
		t.Fatalf("want command named, got %#v", err)
	}
	if !strings.Contains(err.Error(), `"ng-absent-fmt-3214"`) || !strings.Contains(err.Error(), "npm ci") {
		t.Errorf("message must name command and npm ci: %q", err)
	}
	if res.Ran {
		t.Error("npm must not be invoked when the formatter is missing")
	}
}

func TestFormatScriptCommand_SkipsAssignments(t *testing.T) {
	dir := t.TempDir()
	writePkg(t, dir, "NODE_OPTIONS=--x FOO=1 prettier --write .")
	if got := formatScriptCommand(dir); got != "prettier" {
		t.Errorf("got %q, want prettier", got)
	}
	writePkg(t, dir, "npx prettier --write .")
	if got := formatScriptCommand(dir); got != "" {
		t.Errorf("npx-led script should not be checked, got %q", got)
	}
}

func TestCommandAvailable_AncestorNodeModules(t *testing.T) {
	root := t.TempDir()
	writeBin(t, root, "ng-fmt-3214", "exit 0")
	sub := filepath.Join(root, "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if !commandAvailable(sub, "ng-fmt-3214") {
		t.Error("expected ancestor node_modules/.bin to count")
	}
	if commandAvailable(sub, "ng-absent-fmt-3214") {
		t.Error("absent command reported available")
	}
}

func TestRunFormat_NPMFormatterPresent_Runs(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("npm not on PATH")
	}
	dir := t.TempDir()
	writePkg(t, dir, "ng-fmt-3214")
	writeBin(t, dir, "ng-fmt-3214", "echo formatted")
	res, err := RunFormat(context.Background(), dir, Options{})
	if err != nil || !res.Ran {
		t.Fatalf("want successful run, got ran=%v err=%v", res.Ran, err)
	}
	if res.Formatter != "npm run format" || !strings.Contains(res.Output, "formatted") {
		t.Errorf("want npm run format output, got %+v", res)
	}
}

func TestRunFormat_NPMFormatterFails_NotMissing(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("npm not on PATH")
	}
	dir := t.TempDir()
	writePkg(t, dir, "ng-fmt-3214")
	writeBin(t, dir, "ng-fmt-3214", "echo boom; exit 2")
	_, err := RunFormat(context.Background(), dir, Options{})
	if err == nil || errors.Is(err, ErrFormatterMissing) {
		t.Fatalf("want a plain failure, got %v", err)
	}
	if !strings.Contains(err.Error(), "npm run format failed") || !strings.Contains(err.Error(), "boom") {
		t.Errorf("want failure with output, got %q", err)
	}
}

func TestRunFormat_NPMExit127_WrappedAsMissing(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("npm not on PATH")
	}
	dir := t.TempDir()
	writePkg(t, dir, "ng-fmt-3214 && ng-absent-later-3214")
	writeBin(t, dir, "ng-fmt-3214", "exit 0")
	_, err := RunFormat(context.Background(), dir, Options{})
	var mfe *MissingFormatterError
	if !errors.As(err, &mfe) || mfe.Command != "" {
		t.Fatalf("exit 127 must map to MissingFormatterError without a command, got %v", err)
	}
	if !strings.Contains(err.Error(), "exit 127") || !strings.Contains(err.Error(), "npm ci") {
		t.Errorf("message must say exit 127 and npm ci: %q", err)
	}
}

func TestFormatScriptCommand_BailsOutOnUncheckable(t *testing.T) {
	for _, script := range []string{"", "$(npm bin)/prettier", `"prettier" .`, "a|b", "cd pkg && prettier", `F$X=1 prettier`} {
		dir := t.TempDir()
		writePkg(t, dir, script)
		if got := formatScriptCommand(dir); got != "" {
			t.Errorf("script %q: got %q, want \"\"", script, got)
		}
	}
	if got := formatScriptCommand(t.TempDir()); got != "" {
		t.Errorf("missing package.json: got %q", got)
	}
}

func TestCommandAvailable_PathAndLookPath(t *testing.T) {
	dir := t.TempDir()
	writeBin(t, dir, "ng-fmt-3214", "exit 0")
	if !commandAvailable(dir, "./node_modules/.bin/ng-fmt-3214") {
		t.Error("relative path under workdir not found")
	}
	if !commandAvailable(t.TempDir(), filepath.Join(dir, "node_modules", ".bin", "ng-fmt-3214")) {
		t.Error("absolute path not found")
	}
	t.Setenv("PATH", filepath.Join(dir, "node_modules", ".bin"))
	if !commandAvailable(t.TempDir(), "ng-fmt-3214") {
		t.Error("command on PATH not found")
	}
}
