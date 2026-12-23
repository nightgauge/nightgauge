package build

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunBuild_NoFiles_Skipped(t *testing.T) {
	isolatedTiers(t)
	dir := t.TempDir()
	result, err := RunBuild(context.Background(), dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Ran {
		t.Error("expected Ran=false for empty directory")
	}
	if result.Status != "skipped" {
		t.Errorf("expected status=skipped, got %s", result.Status)
	}
	if result.Timestamp == "" {
		t.Error("expected non-empty timestamp")
	}
}

func TestRunBuild_GoMod_Detected(t *testing.T) {
	isolatedTiers(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/test\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := RunBuild(context.Background(), dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.Ran {
		t.Error("expected Ran=true for directory with go.mod")
	}
	if len(result.Commands) == 0 || result.Commands[0] != "go build ./..." {
		t.Errorf("expected commands=[go build ./...], got %v", result.Commands)
	}
	if result.Timestamp == "" {
		t.Error("expected non-empty timestamp")
	}
	if _, err := os.Stat(filepath.Join(goTelemetryDir(t), "local")); !os.IsNotExist(err) {
		t.Errorf("the go child wrote telemetry into the temporary home (stat: %v)", err)
	}
}

func TestRunBuild_PackageJSON_WithBuildScript(t *testing.T) {
	isolatedTiers(t)
	dir := t.TempDir()
	pkgJSON := `{"scripts":{"build":"echo built"}}`
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkgJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := RunBuild(context.Background(), dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.Ran {
		t.Error("expected Ran=true for package.json with build script")
	}
	if len(result.Commands) == 0 || result.Commands[0] != "npm run build" {
		t.Errorf("expected commands=[npm run build], got %v", result.Commands)
	}
}

func TestRunBuild_PackageJSON_NoBuildScript_Skipped(t *testing.T) {
	isolatedTiers(t)
	dir := t.TempDir()
	pkgJSON := `{"scripts":{"test":"echo test"}}`
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkgJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := RunBuild(context.Background(), dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Ran {
		t.Error("expected Ran=false for package.json without build script")
	}
	if result.Status != "skipped" {
		t.Errorf("expected status=skipped, got %s", result.Status)
	}
}

func TestIsStaleSDK(t *testing.T) {
	cases := []struct {
		output string
		want   bool
	}{
		{"RECOVERABLE: stale_sdk_dist detected", true},
		{"Error: SDK dist/index.js not found", true},
		{"SDK dist is stale — rebuild required", true},
		{"Build failed: some other error", false},
		{"", false},
	}
	for _, c := range cases {
		got := isStaleSDK(c.output)
		if got != c.want {
			t.Errorf("isStaleSDK(%q) = %v, want %v", c.output, got, c.want)
		}
	}
}

func TestHasBuildScript(t *testing.T) {
	dir := t.TempDir()
	pkgPath := filepath.Join(dir, "package.json")

	if err := os.WriteFile(pkgPath, []byte(`{"scripts":{"build":"tsc","test":"vitest"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if !hasBuildScript(pkgPath) {
		t.Error("expected hasBuildScript=true")
	}

	if err := os.WriteFile(pkgPath, []byte(`{"scripts":{"test":"vitest"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if hasBuildScript(pkgPath) {
		t.Error("expected hasBuildScript=false")
	}
}

func TestRunBuild_Pubspec_FlutterAnalyze(t *testing.T) {
	isolatedTiers(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pubspec.yaml"), []byte("name: demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := RunBuild(context.Background(), dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// #195: pubspec.yaml must route to the Flutter compile-correctness gate
	// instead of returning skipped (internal/ci already knew flutter).
	if !result.Ran {
		t.Error("expected Ran=true for directory with pubspec.yaml")
	}
	if len(result.Commands) == 0 || result.Commands[0] != "flutter analyze" {
		t.Errorf("expected commands=[flutter analyze], got %v", result.Commands)
	}
	if result.Status == "skipped" {
		t.Errorf("status = skipped — flutter project must not be skipped")
	}
}

func TestRunBuild_PubspecTakesPrecedenceOverPackageJSON(t *testing.T) {
	isolatedTiers(t)
	// A Flutter repo with tooling package.json (e.g. for husky) is a Flutter
	// repo — detection order matches internal/ci via the shared detector.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pubspec.yaml"), []byte("name: demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"scripts":{"build":"echo built"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := RunBuild(context.Background(), dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Commands) == 0 || result.Commands[0] != "flutter analyze" {
		t.Errorf("expected flutter analyze to win, got %v", result.Commands)
	}
}

func TestGoModTakesPrecedenceOverPackageJSON(t *testing.T) {
	isolatedTiers(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/test\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"scripts":{"build":"npm run something"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := RunBuild(context.Background(), dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// go.mod takes precedence
	if len(result.Commands) == 0 || result.Commands[0] != "go build ./..." {
		t.Errorf("expected go.mod to take precedence, got commands=%v", result.Commands)
	}
}

func flutterDir(t *testing.T, script, configYAML string) string {
	t.Helper()
	return flutterDirMode(t, script, configYAML, 0o755)
}

func flutterDirMode(t *testing.T, script, configYAML string, mode os.FileMode) string {
	t.Helper()
	isolatedTiers(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pubspec.yaml"), []byte("name: demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if script != "" {
		if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "scripts", "flutter-analyze.sh"), []byte(script), mode); err != nil {
			t.Fatal(err)
		}
	}
	if configYAML != "" {
		if err := os.MkdirAll(filepath.Join(dir, ".nightgauge"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".nightgauge", "config.yaml"), []byte(configYAML), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestRunBuild_Flutter_RunsRepoAnalyzeScript(t *testing.T) {
	dir := flutterDir(t, "#!/bin/sh\necho script-ran\nexit 0\n", "")
	result, err := RunBuild(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "passed" || len(result.Commands) != 1 || result.Commands[0] != "bash scripts/flutter-analyze.sh" {
		t.Fatalf("got status=%s commands=%v output=%q", result.Status, result.Commands, result.Output)
	}
	if !strings.Contains(result.Output, "script-ran") {
		t.Errorf("script did not run: %q", result.Output)
	}
}

func TestRunBuild_Flutter_NonExecutableScriptStillRuns(t *testing.T) {
	dir := flutterDirMode(t, "echo script-ran\nexit 0\n", "", 0o644)
	result, err := RunBuild(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "passed" || !strings.Contains(result.Output, "script-ran") {
		t.Fatalf("got status=%s output=%q", result.Status, result.Output)
	}
}

func TestRunBuild_Flutter_ScriptFailureFails(t *testing.T) {
	dir := flutterDir(t, "#!/bin/sh\nexit 3\n", "")
	result, err := RunBuild(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "failed" {
		t.Errorf("status = %s, want failed", result.Status)
	}
}

func TestRunBuild_Flutter_ConfiguredAnalyzeWins(t *testing.T) {
	dir := flutterDir(t, "#!/bin/sh\nexit 3\n", "owner: demo\ncommands:\n  analyze: echo configured-ran\n")
	result, err := RunBuild(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "passed" || result.Commands[0] != "echo configured-ran" || !strings.Contains(result.Output, "configured-ran") {
		t.Fatalf("got status=%s commands=%v output=%q", result.Status, result.Commands, result.Output)
	}
}

func TestRunBuild_Flutter_BrokenConfigFails(t *testing.T) {
	dir := flutterDir(t, "#!/bin/sh\nexit 0\n", "commands: [unterminated\n")
	result, err := RunBuild(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "failed" {
		t.Errorf("status = %s, want failed on broken config", result.Status)
	}
}

// isolatedTiers points the machine tier at an empty directory so a
// developer's ~/.nightgauge/config.yaml cannot reach these tests.
func isolatedTiers(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("NIGHTGAUGE_CONFIG_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	// With a new home, `go build` starts a detached process that writes its
	// telemetry there and can outlive the build, so removing the temp dir failed
	// with "directory not empty" under load. Mode off starts none.
	dir := goTelemetryDir(t)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mode"), []byte("off"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func goTelemetryDir(t *testing.T) string {
	t.Helper()
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "go", "telemetry")
}

func writeTier(t *testing.T, dir, name, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".nightgauge"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".nightgauge", name), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestRunBuild_CommandsBuildOverride pins #3493: a configured commands.build
// replaces the detected build command, and runs where none was detected.
func TestRunBuild_CommandsBuildOverride(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
	}{
		{"go", map[string]string{"go.mod": "module example.com/x\n", "broken.go": "package x\nfunc {\n"}},
		{"node without build script", map[string]string{"package.json": `{"scripts":{"test":"x"}}`}},
		{"flutter", map[string]string{"pubspec.yaml": "name: demo\n"}},
		{"unknown", map[string]string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolatedTiers(t)
			dir := t.TempDir()
			for name, body := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			writeTier(t, dir, "config.yaml", "owner: demo\ncommands:\n  build: echo override-ran\n")
			result, err := RunBuild(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			if !result.Ran || result.Status != "passed" || len(result.Commands) != 1 ||
				result.Commands[0] != "echo override-ran" || !strings.Contains(result.Output, "override-ran") {
				t.Fatalf("got ran=%v status=%s commands=%v output=%q", result.Ran, result.Status, result.Commands, result.Output)
			}
		})
	}
}

// TestRunBuild_Flutter_LocalTierAnalyze pins Part K of #3493: a
// config.local.yaml commands.analyze reaches build run, as it reaches ci
// discovery through config.LoadCommandOverrides.
func TestRunBuild_Flutter_LocalTierAnalyze(t *testing.T) {
	dir := flutterDir(t, "#!/bin/sh\nexit 3\n", "owner: demo\n")
	writeTier(t, dir, "config.local.yaml", "commands:\n  analyze: echo local-ran\n")
	result, err := RunBuild(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "passed" || len(result.Commands) != 1 || result.Commands[0] != "echo local-ran" {
		t.Fatalf("got status=%s commands=%v output=%q", result.Status, result.Commands, result.Output)
	}
}

// TestRunBuild_Go_BrokenConfigFails: a config that cannot load fails the
// check for every framework, not only Flutter (#3493).
func TestRunBuild_Go_BrokenConfigFails(t *testing.T) {
	isolatedTiers(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTier(t, dir, "config.yaml", "commands: [unterminated\n")
	result, err := RunBuild(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "failed" || !strings.Contains(result.Output, "load config for build command") {
		t.Fatalf("got status=%s output=%q", result.Status, result.Output)
	}
}
