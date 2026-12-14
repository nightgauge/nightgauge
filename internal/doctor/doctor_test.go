package doctor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/config"
	gh "github.com/nightgauge/nightgauge/internal/github"
)

// TestRunDoctor_NilClient verifies that a nil GitHub client causes required auth
// checks to fail and produces ExitCode 2 (broken environment).
func TestRunDoctor_NilClient(t *testing.T) {
	ctx := context.Background()
	result := RunDoctor(ctx, nil, nil, nil)
	if !hasResult(result, "complexity_model") {
		t.Fatal("expected RunDoctor to emit the complexity_model check")
	}

	if result.ExitCode != 2 {
		t.Errorf("expected ExitCode 2, got %d", result.ExitCode)
	}
	if result.Healthy {
		t.Error("expected Healthy=false when client is nil")
	}
	if result.V != SchemaVersion {
		t.Errorf("expected schema version V=%d, got %d", SchemaVersion, result.V)
	}

	authCheck, ran := checkResult(result, "github_auth")
	if !ran {
		t.Fatal("expected github_auth check to be present")
	}
	if checkPassed(authCheck) {
		t.Error("expected github_auth not to pass when client is nil")
	}
	if len(authCheck.Findings) == 0 {
		t.Error("expected github_auth to raise a finding when client is nil")
	}

	// api_user and scopes should both be skipped (not passed)
	for _, id := range []string{"api_user", "scopes"} {
		if r, _ := checkResult(result, id); checkPassed(r) {
			t.Errorf("expected %s not to pass when client is nil", id)
		}
	}

	// At least one error mentioning authentication
	if len(result.Errors) == 0 {
		t.Fatal("expected at least one error when client is nil")
	}
	hasAuthError := false
	for _, e := range result.Errors {
		if strings.Contains(strings.ToLower(e), "auth") || strings.Contains(strings.ToLower(e), "github") {
			hasAuthError = true
			break
		}
	}
	if !hasAuthError {
		t.Errorf("expected an auth-related error in result.Errors, got: %v", result.Errors)
	}
}

// TestRunDoctor_NilConfig_NilClient verifies that a nil config produces warnings
// about the missing config.yaml (not hard errors), while a nil client still
// causes required auth failures that drive ExitCode to 2.
func TestRunDoctor_NilConfig_NilClient(t *testing.T) {
	ctx := context.Background()
	result := RunDoctor(ctx, nil, nil, nil)

	// With nil client, ExitCode must be 2 (auth is a required check)
	if result.ExitCode != 2 {
		t.Errorf("expected ExitCode 2 (auth fails), got %d", result.ExitCode)
	}

	// config check should be present and not-ok (fresh repo)
	configCheck, ran := checkResult(result, "config")
	if !ran {
		t.Fatal("expected config check to be present")
	}
	if checkPassed(configCheck) {
		t.Error("expected config not to pass when cfg is nil")
	}

	// Config absence is a blocker (ADR-025, #2091) with the config init remedy.
	hasConfigWarning := false
	for _, w := range result.Errors {
		if strings.Contains(w, "config") || strings.Contains(w, "config init") {
			hasConfigWarning = true
			break
		}
	}
	if !hasConfigWarning {
		t.Errorf("expected a config-related error when cfg is nil, got errors: %v", result.Errors)
	}
}

// TestRunDoctor_ValidConfig_NilClient verifies that a properly configured project
// with a missing auth client still exits as broken (ExitCode 2) because auth
// is a required check, while config/project checks pass.
func TestRunDoctor_ValidConfig_NilClient(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{
		Owner:         "nightgauge",
		ProjectNumber: 42,
	}
	repo := t.TempDir()
	writeRepoConfig(t, repo)
	t.Chdir(repo)
	result := RunDoctor(ctx, cfg, nil, nil)

	if result.ExitCode != 2 {
		t.Errorf("expected ExitCode 2 with nil client (auth required), got %d", result.ExitCode)
	}

	// project check should pass since cfg has all required fields
	projectCheck, ran := checkResult(result, "project")
	if !ran {
		t.Fatal("expected project check to be present")
	}
	if !checkPassed(projectCheck) {
		t.Errorf("expected project to pass with valid cfg, got: %s", findingsText(projectCheck.Findings))
	}
	if !strings.Contains(projectCheck.Detail, "42") {
		t.Errorf("expected project detail to mention project number 42, got: %q", projectCheck.Detail)
	}

	// config check should pass
	configCheck, ran := checkResult(result, "config")
	if !ran {
		t.Fatal("expected config check to be present")
	}
	if !checkPassed(configCheck) {
		t.Errorf("expected config to pass with valid cfg, got: %s", findingsText(configCheck.Findings))
	}
}

// TestRunDoctor_MissingProject verifies NGD011's severity split (#3760): an
// unlinked board (ProjectNumber=0) is a warning, because single-issue runs need
// no board; a number without an owner is a blocker. ExitCode is 2 in both cases
// from the nil client's auth checks, so the assertions key on the finding.
func TestRunDoctor_MissingProject(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name     string
		cfg      *config.Config
		severity Severity
		state    string
	}{
		{"zero project number", &config.Config{Owner: "nightgauge", ProjectNumber: 0}, SeverityWarning, "unlinked"},
		{"zero project number and owner", &config.Config{}, SeverityWarning, "unlinked"},
		{"empty owner", &config.Config{Owner: "", ProjectNumber: 42}, SeverityBlocker, "owner_missing"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := RunDoctor(ctx, tc.cfg, nil, nil)

			projectCheck, ran := checkResult(result, "project")
			if !ran {
				t.Fatal("expected project check to be present")
			}
			if len(projectCheck.Findings) != 1 {
				t.Fatalf("expected one project finding, got %d", len(projectCheck.Findings))
			}
			f := projectCheck.Findings[0]
			if f.Code != "NGD011" {
				t.Errorf("expected NGD011, got %s", f.Code)
			}
			if f.Severity != tc.severity {
				t.Errorf("expected severity %s, got %s", tc.severity, f.Severity)
			}
			if f.Evidence["state"] != tc.state {
				t.Errorf("expected state %q, got %q", tc.state, f.Evidence["state"])
			}

			inErrors, inWarnings := false, false
			for _, e := range result.Errors {
				inErrors = inErrors || e == f.Title
			}
			for _, w := range result.Warnings {
				inWarnings = inWarnings || w == f.Title
			}
			if tc.severity == SeverityBlocker && (!inErrors || inWarnings) {
				t.Errorf("blocker must be in Errors only; errors=%v warnings=%v", result.Errors, result.Warnings)
			}
			if tc.severity == SeverityWarning && (inErrors || !inWarnings) {
				t.Errorf("warning must be in Warnings only; errors=%v warnings=%v", result.Errors, result.Warnings)
			}
		})
	}
}

// TestRunDoctor_BinaryNotInPath exercises the full RunDoctor binary check path
// when nightgauge is not in PATH. Since RunDoctor runs with a nil client
// (auth always fails), the result has ExitCode 2, but the binary check specifically
// should populate InstallInstructions and emit a warning.
func TestRunDoctor_BinaryNotInPath(t *testing.T) {
	origPath := os.Getenv("PATH")
	t.Cleanup(func() { _ = os.Setenv("PATH", origPath) })

	// Empty PATH so exec.LookPath("nightgauge") fails
	_ = os.Setenv("PATH", "")
	// Unset NIGHTGAUGE_BIN and HOME/repo-relative cascade steps so none of
	// the other five cascade steps accidentally resolve in CI.
	t.Setenv("NIGHTGAUGE_BIN", "")
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())

	ctx := context.Background()
	result := RunDoctor(ctx, nil, nil, nil)

	binaryCheck, _ := checkResult(result, "binary")
	if checkPassed(binaryCheck) {
		t.Skip("nightgauge still found with empty PATH (hard-coded path) — skipping")
	}

	// Binary check failed: InstallInstructions must be populated
	if result.InstallInstructions == "" {
		t.Error("expected InstallInstructions to be populated when binary is missing")
	}
	if !strings.Contains(result.InstallInstructions, "go install") {
		t.Errorf("expected InstallInstructions to mention 'go install', got: %q", result.InstallInstructions)
	}

	// A binary the hooks cannot resolve is a blocker (ADR-025 NGD001, #2091).
	hasBinaryWarning := false
	for _, w := range result.Errors {
		if strings.Contains(w, "nightgauge") || strings.Contains(w, "binary") || strings.Contains(w, "PATH") {
			hasBinaryWarning = true
			break
		}
	}
	if !hasBinaryWarning {
		t.Errorf("expected binary error in result.Errors, got: %v", result.Errors)
	}
}

// TestRunDoctor_BinaryOffPathResolvable_Degraded verifies that a binary
// resolvable only via NIGHTGAUGE_BIN (off PATH) is reported as OK, and that
// the binary check alone never drives ExitCode to 2 (#277 AC3).
func TestRunDoctor_BinaryOffPathResolvable_Degraded(t *testing.T) {
	tmpDir := t.TempDir()
	fakeBinary := filepath.Join(tmpDir, "nightgauge")
	if err := os.WriteFile(fakeBinary, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("failed to create fake binary: %v", err)
	}

	origPath := os.Getenv("PATH")
	t.Cleanup(func() { _ = os.Setenv("PATH", origPath) })
	_ = os.Setenv("PATH", "")
	t.Setenv("NIGHTGAUGE_BIN", fakeBinary)

	cfg := &config.Config{Owner: "nightgauge", ProjectNumber: 42}
	ctx := context.Background()
	result := RunDoctor(ctx, cfg, nil, nil)

	binaryCheck, _ := checkResult(result, "binary")
	if !checkPassed(binaryCheck) {
		t.Fatalf("expected binary to pass when resolvable via NIGHTGAUGE_BIN, got: %s", findingsText(binaryCheck.Findings))
	}
	if !strings.Contains(binaryCheck.Detail, "NIGHTGAUGE_BIN") {
		t.Errorf("expected binary.Detail to mention the resolving step, got: %q", binaryCheck.Detail)
	}

	// ExitCode is driven by the nil client (auth required failure), never by
	// the binary check itself — assert the binary check contributed no
	// warning/error.
	for _, w := range result.Warnings {
		if strings.Contains(strings.ToLower(w), "binary") {
			t.Errorf("resolvable off-PATH binary must not produce a warning, got: %q", w)
		}
	}
	for _, fc := range result.FailedChecks {
		if fc == "binary" {
			t.Error("binary check must never appear in FailedChecks — it is warning-only")
		}
	}
}

// TestRunDoctor_FailedChecksNamesRequiredFailures verifies that a required
// check failure is named in result.FailedChecks so PREFLIGHT.md can print
// the failing check(s) on exit 2 (#277 AC4).
func TestRunDoctor_FailedChecksNamesRequiredFailures(t *testing.T) {
	ctx := context.Background()
	result := RunDoctor(ctx, nil, nil, nil)

	if result.ExitCode != 2 {
		t.Fatalf("expected ExitCode 2 with nil client, got %d", result.ExitCode)
	}

	found := false
	for _, fc := range result.FailedChecks {
		if fc == "github_auth" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected FailedChecks to contain %q, got: %v", "github_auth", result.FailedChecks)
	}
}

// TestRunDoctor_UnhealthyAdapterIsWarningNotError guards the issue's core
// guarantee (#4031): an unhealthy adapter is surfaced as a WARNING and appears
// in result.Adapters, never as a required failure that adds to result.Errors.
func TestRunDoctor_UnhealthyAdapterIsWarningNotError(t *testing.T) {
	ctx := context.Background()
	// ollama was removed (#2128) → not ready, with the migration as remediation.

	result := RunDoctor(ctx, nil, nil, []string{"ollama"})

	if len(result.Adapters) != 1 || result.Adapters[0].Adapter != "ollama" {
		t.Fatalf("expected one ollama adapter entry, got %+v", result.Adapters)
	}
	if result.Adapters[0].OK {
		t.Error("expected the removed ollama adapter to be not-OK")
	}
	if !strings.Contains(result.Adapters[0].Remediation, "openai-compatible") {
		t.Errorf("expected the migration remediation, got %q", result.Adapters[0].Remediation)
	}
	for _, e := range result.Errors {
		if strings.Contains(e, "ollama") {
			t.Errorf("adapter readiness must never appear in Errors, got: %v", result.Errors)
		}
	}
	hasAdapterWarning := false
	for _, w := range result.Warnings {
		if strings.Contains(w, "ollama") {
			hasAdapterWarning = true
		}
	}
	if !hasAdapterWarning {
		t.Errorf("expected an ollama warning, got warnings: %v", result.Warnings)
	}
}

// TestRunDoctor_NoAdapterSectionByDefault verifies the adapter section is
// omitted entirely when no adapters are requested (default doctor behavior
// unchanged — skill preflight parses the same shape as before).
func TestRunDoctor_NoAdapterSectionByDefault(t *testing.T) {
	result := RunDoctor(context.Background(), nil, nil, nil)
	if result.Adapters != nil {
		t.Errorf("expected nil Adapters when none requested, got %+v", result.Adapters)
	}
}

// TestRunDoctor_ProjectMappingMismatch verifies that a workspace manifest
// whose repositories[].project_number disagrees with the runtime-resolved
// autonomous.repositories.<repo>.project_number is a required failure
// (ExitCode 2), never a warning — issue #271.
func TestRunDoctor_ProjectMappingMismatch(t *testing.T) {
	dir := t.TempDir()
	vscodeDir := filepath.Join(dir, ".vscode")
	if err := os.MkdirAll(vscodeDir, 0o755); err != nil {
		t.Fatalf("mkdir .vscode: %v", err)
	}
	manifest := `
workspace:
  name: test-workspace
repositories:
  - name: nightgauge/nightgauge
    path: .
    project_number: 1
`
	if err := os.WriteFile(filepath.Join(vscodeDir, "nightgauge-workspace.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	t.Chdir(dir)

	cfg := &config.Config{
		Owner:       "nightgauge",
		DefaultRepo: "primary-repo", // not the manifest's repo, so cross-repo mapping applies
		Autonomous: &config.AutonomousConfig{
			Repositories: map[string]*config.RepositoryConfig{
				"nightgauge/nightgauge": {ProjectNumber: 4},
			},
		},
	}

	result := RunDoctor(context.Background(), cfg, nil, nil)

	if result.ExitCode != 2 {
		t.Fatalf("expected ExitCode 2 on project mapping mismatch, got %d (errors=%v)", result.ExitCode, result.Errors)
	}
	check, ran := checkResult(result, "project_mapping")
	if !ran {
		t.Fatal("expected project_mapping check to be present")
	}
	if checkPassed(check) {
		t.Error("expected project_mapping not to pass on mismatch")
	}
	if !strings.Contains(findingsText(check.Findings), "workspace yaml says project 1") || !strings.Contains(findingsText(check.Findings), "runtime config resolves to 4") {
		t.Errorf("expected mismatch detail naming both project numbers, got: %q", findingsText(check.Findings))
	}
}

// TestRunDoctor_ProjectMappingAgrees verifies that a matching manifest and
// runtime config produces a passing project_mapping check.
func TestRunDoctor_ProjectMappingAgrees(t *testing.T) {
	dir := t.TempDir()
	vscodeDir := filepath.Join(dir, ".vscode")
	if err := os.MkdirAll(vscodeDir, 0o755); err != nil {
		t.Fatalf("mkdir .vscode: %v", err)
	}
	manifest := `
workspace:
  name: test-workspace
repositories:
  - name: nightgauge/nightgauge
    path: .
    project_number: 4
`
	if err := os.WriteFile(filepath.Join(vscodeDir, "nightgauge-workspace.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	t.Chdir(dir)

	cfg := &config.Config{
		Owner:       "nightgauge",
		DefaultRepo: "primary-repo",
		Autonomous: &config.AutonomousConfig{
			Repositories: map[string]*config.RepositoryConfig{
				"nightgauge/nightgauge": {ProjectNumber: 4},
			},
		},
	}

	result := RunDoctor(context.Background(), cfg, nil, nil)

	check, ran := checkResult(result, "project_mapping")
	if !ran {
		t.Fatal("expected project_mapping check to be present")
	}
	if !checkPassed(check) {
		t.Errorf("expected project_mapping to pass when sources agree, got: %q", findingsText(check.Findings))
	}
}

// TestDoctorResult_Schema verifies that DoctorResult carries the JSON v2
// version and a result for every expected check (regression guard).
func TestDoctorResult_Schema(t *testing.T) {
	ctx := context.Background()
	result := RunDoctor(ctx, nil, nil, nil)

	if result.V != SchemaVersion {
		t.Errorf("expected schema version V=%d, got %d", SchemaVersion, result.V)
	}

	// These check keys must always be present. The leak carriers are in the
	// list because a carrier that silently stops registering is exactly the
	// failure they exist to prevent (#330, #332, #341): a missing key renders
	// as no output at all, which reads as health.
	expectedKeys := []string{
		"binary", "gh", "github_auth", "api_user", "scopes", "rate_limit", "config", "project",
		"orphaned_processes",
	}
	// With no client the auth-dependent checks are skipped, which is still a
	// result (an info finding), never an absence.
	present := map[string]CheckStatus{}
	for _, r := range result.Results {
		present[r.ID] = r.Status
	}
	for _, key := range expectedKeys {
		if _, ok := present[key]; !ok {
			t.Errorf("expected a result for check %q", key)
		}
	}
	for _, key := range []string{"api_user", "scopes", "rate_limit", "github_identity"} {
		if present[key] != StatusSkipped {
			t.Errorf("check %q = %s, want skipped with no client", key, present[key])
		}
	}
}

// TestReadOrgWarning verifies the read:org advisory warning honors the
// admin:org/write:org org-scope hierarchy (#23): admin:org alone must not
// produce the warning, while a token with neither admin:org, write:org, nor
// read:org still does.
func TestReadOrgWarning(t *testing.T) {
	tests := []struct {
		name       string
		scopes     []string
		wantWarned bool
	}{
		{"admin:org satisfies, no warning", []string{"repo", "project", "admin:org"}, false},
		{"write:org satisfies, no warning", []string{"repo", "project", "write:org"}, false},
		{"read:org satisfies, no warning", []string{"repo", "project", "read:org"}, false},
		{"no org scope warns", []string{"repo", "project"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := readOrgWarning(tt.scopes)
			if warned := got != ""; warned != tt.wantWarned {
				t.Errorf("readOrgWarning(%v) = %q, wantWarned=%v", tt.scopes, got, tt.wantWarned)
			}
		})
	}
}

// withAdapterProbe swaps the always-on adapter probe for the duration of a
// test, so a RunDoctor assertion depends on the injected environment rather
// than on whether the developer happens to have a coding agent installed.
func withAdapterProbe(t *testing.T, p adapterProbe) {
	t.Helper()
	prev := newAdapterProbe
	newAdapterProbe = func() adapterProbe { return p }
	t.Cleanup(func() { newAdapterProbe = prev })
}

// TestRunDoctor_NoUsableAdapterDegradesButNeverBreaks is #862's regression
// guard, and it asserts BOTH halves of the fix.
//
// The defect: with no coding agent installed the verdict read
// "healthy — environment ready for pipeline operations" at exit 0.
//
// The correction that is just as load-bearing: it must NOT become exit 2.
// PREFLIGHT halts a skill immediately on exit 2 and runs inside an agent
// session, so the only way this fires mid-run is a probe false negative — and
// under exit 2 that would halt a pipeline that was working fine.
func TestRunDoctor_NoUsableAdapterDegradesButNeverBreaks(t *testing.T) {
	ctx := context.Background()
	withAdapterProbe(t, fakeProbe{}.toProbe()) // nothing installed, no keys

	result := RunDoctor(ctx, nil, nil, nil)

	item, ran := checkResult(result, "ai_adapter")
	if !ran {
		t.Fatal("expected an ai_adapter row on the DEFAULT run, with no --adapters passed")
	}
	if checkPassed(item) {
		t.Errorf("expected the row to fail with no usable adapter, got %+v", item)
	}
	// The invariant is not "exit code != 2" — this scenario already exits 2 on
	// the nil-client auth failure. It is that the adapter row never CHANGES the
	// exit code: the same environment with a usable adapter must land on the
	// same verdict. That is what keeps a probe false negative from halting a
	// working run through PREFLIGHT's exit-2 gate.
	withAdapterProbe(t, fakeProbe{paths: map[string]string{"claude": "/opt/claude"}}.toProbe())
	control := RunDoctor(ctx, nil, nil, nil)
	if result.ExitCode != control.ExitCode {
		t.Errorf("adapter availability must not move the exit code: %d without an adapter vs %d with one",
			result.ExitCode, control.ExitCode)
	}

	for _, name := range result.FailedChecks {
		if name == "ai_adapter" {
			t.Error("ai_adapter must not appear in FailedChecks — it is warning-only")
		}
	}
	found := false
	for _, w := range result.Warnings {
		if strings.Contains(w, "no usable AI coding agent") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected the adapter warning to reach Warnings, got %v", result.Warnings)
	}
}

// TestRunDoctor_UsableAdapterAddsNoWarning verifies the other direction: a
// machine that can run a stage is unchanged by this check — the row passes and
// contributes no warning, so an otherwise-healthy environment still reads
// healthy.
func TestRunDoctor_UsableAdapterAddsNoWarning(t *testing.T) {
	ctx := context.Background()
	withAdapterProbe(t, fakeProbe{paths: map[string]string{"claude": "/opt/claude"}}.toProbe())

	result := RunDoctor(ctx, nil, nil, nil)

	item, ran := checkResult(result, "ai_adapter")
	if !ran {
		t.Fatal("expected an ai_adapter row")
	}
	if !checkPassed(item) {
		t.Errorf("expected the row to pass with claude usable, got %+v", item)
	}
	for _, w := range result.Warnings {
		if strings.Contains(w, "AI coding agent") {
			t.Errorf("a usable adapter must add no adapter warning, got %q", w)
		}
	}
}

// TestRunDoctor_EmitsStrandedBranchesArm pins the wiring, not the classifier
// (#912). checkStrandedBranches has its own tests in leaked_state_test.go and
// every one of them passes while nothing in RunDoctor calls it — which is
// precisely the leak the arm exists to close, one level up. Asserted on
// presence rather than verdict: the row's OK depends on the machine the test
// runs on, its existence does not.
func TestRunDoctor_EmitsStrandedBranchesArm(t *testing.T) {
	ctx := context.Background()
	result := RunDoctor(ctx, nil, nil, nil)

	if !hasResult(result, "stranded_branches") {
		t.Fatalf("stranded_branches missing from doctor's checks; got %v", checkKeys(result))
	}
}

func checkKeys(r DoctorResult) []string {
	keys := make([]string, 0, len(r.Results))
	for _, res := range r.Results {
		keys = append(keys, res.ID)
	}
	sort.Strings(keys)
	return keys
}

func writeRepoConfig(t *testing.T, root string) {
	t.Helper()
	dir := filepath.Join(root, ".nightgauge")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("project:\n  owner: nightgauge\n  number: 42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestRunDoctor_ConfigWithoutRepoFileBlocks is #2205 under ADR-025 (#2091): a
// loaded config (defaults or a user-global file) in a repository with no
// .nightgauge/config.yaml is a blocker offering the manual config init remedy
// and naming what was loaded.
func TestRunDoctor_ConfigWithoutRepoFileBlocks(t *testing.T) {
	t.Chdir(t.TempDir())
	result := RunDoctor(context.Background(), config.DefaultConfig(), nil, nil)
	check, _ := checkResult(result, "config")
	if checkPassed(check) {
		t.Fatalf("config passed with no repository config: %+v", check)
	}
	if !strings.Contains(findingsText(check.Findings), "nightgauge config init --detect") || !strings.Contains(findingsText(check.Findings), "loaded:") {
		t.Errorf("config warning must name config init --detect and the loaded files, got %q", findingsText(check.Findings))
	}
	if !containsString(result.FailedChecks, "config") {
		t.Error("a missing repository config is a blocker")
	}
}

// TestRunDoctor_ConfigNamesLoadedFiles: with a repository file, the row names it.
func TestRunDoctor_ConfigNamesLoadedFiles(t *testing.T) {
	repo := t.TempDir()
	writeRepoConfig(t, repo)
	t.Chdir(repo)
	result := RunDoctor(context.Background(), &config.Config{Owner: "o", ProjectNumber: 1}, nil, nil)
	check, _ := checkResult(result, "config")
	if !checkPassed(check) || !strings.Contains(check.Detail, filepath.Join(".nightgauge", "config.yaml")) {
		t.Fatalf("config row must pass and name the repository file, got %+v", check)
	}
}

// hasResult reports whether the run produced a result for check id.
func hasResult(r DoctorResult, id string) bool {
	for _, res := range r.Results {
		if res.ID == id {
			return true
		}
	}
	return false
}

// runRegistered runs one registered check against env.
func runRegistered(t *testing.T, id string, env *Env) []Finding {
	t.Helper()
	for _, c := range DefaultRegistry().Checks() {
		if c.ID == id {
			return c.Run(context.Background(), env)
		}
	}
	t.Fatalf("check %s is not registered", id)
	return nil
}

type statusTransport int

func (s statusTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: int(s), Status: http.StatusText(int(s)), Request: r,
		Header: http.Header{"Content-Type": {"application/json"}},
		Body:   io.NopCloser(strings.NewReader(`{"message":"Bad credentials"}`))}, nil
}

func onlyFinding(t *testing.T, fs []Finding, code string, sev Severity) Finding {
	t.Helper()
	if len(fs) != 1 || fs[0].Code != code || fs[0].Severity != sev {
		t.Fatalf("want one %s %s finding, got %s", sev, code, findingsText(fs))
	}
	if fs[0].Fingerprint == "" || fs[0].Docs != DocsAnchor(code) || fs[0].Cause == "" {
		t.Errorf("finding lacks fingerprint, docs or cause: %+v", fs[0])
	}
	return fs[0]
}

// TestGitHubFindings pins the #2091 severities and remedies.
func TestGitHubFindings(t *testing.T) {
	t.Run("401 is an auth blocker", func(t *testing.T) {
		client := gh.NewClientWithHTTPClient(&http.Client{Transport: statusTransport(http.StatusUnauthorized)})
		f := onlyFinding(t, runRegistered(t, "github_auth", &Env{Client: client}), "NGD004", SeverityBlocker)
		if f.Evidence["http_status"] != "401" || f.Remedies[0].Kind != RemedyManual {
			t.Errorf("want http_status=401 and a manual remedy, got %+v", f)
		}
	})
	t.Run("no client is an auth blocker", func(t *testing.T) {
		onlyFinding(t, runRegistered(t, "github_auth", &Env{}), "NGD004", SeverityBlocker)
	})
	t.Run("missing config offers manual remedies naming real commands", func(t *testing.T) {
		for _, tc := range []struct {
			fs   []Finding
			sev  Severity
			want string
		}{
			{first(configFindings(nil, nil, "/w")), SeverityBlocker, "nightgauge config init --detect"},
			{first(configFindings(config.DefaultConfig(), nil, t.TempDir())), SeverityBlocker, "nightgauge config init --detect"},
			{first(configFindings(nil, errors.New("bad yaml"), "/w")), SeverityBlocker, "Fix the problem"},
			// #3760: no board linked is a warning; a number with no owner is a blocker.
			{first(projectFindings(&config.Config{Owner: "o"}, "/w")), SeverityWarning, "nightgauge config init --owner o --project N"},
			{first(projectFindings(&config.Config{ProjectNumber: 7}, "/w")), SeverityBlocker, "nightgauge config init --owner <owner> --project N"},
		} {
			f := onlyFinding(t, tc.fs, tc.fs[0].Code, tc.sev)
			if len(f.Remedies) != 1 {
				t.Fatalf("%s: want exactly one remedy, got %+v", f.Code, f.Remedies)
			}
			r := f.Remedies[0]
			if r.Kind != RemedyManual || r.Verb != "" || !strings.Contains(strings.Join(r.Steps, "\n"), tc.want) {
				t.Errorf("%s: want a manual remedy naming %q, got %+v", f.Code, tc.want, r)
			}
			if f.Code == "NGD011" && !strings.Contains(strings.Join(r.Steps, "\n"), "docs/PROJECT_SETUP.md") {
				t.Errorf("NGD011: want a remedy step pointing at docs/PROJECT_SETUP.md, got %+v", r.Steps)
			}
			text := f.Title + f.Cause + r.Summary + r.Preview + strings.Join(r.Steps, "\n")
			if strings.Contains(text, "nightgauge repo-init") {
				t.Errorf("%s: names the nonexistent `nightgauge repo-init`: %q", f.Code, text)
			}
		}
	})
	t.Run("failed board read is a blocker", func(t *testing.T) {
		cfg := &config.Config{Owner: "o", DefaultRepo: "r", ProjectNumber: 7}
		fs, _ := boardPopulationFindings(cfg, boardPopulation{}, errors.New("list open items on project 7: forbidden"))
		onlyFinding(t, fs, "NGD013", SeverityBlocker)
	})
	t.Run("budget pressure warns", func(t *testing.T) {
		fs, _ := rateLimitFindings(&gh.RateLimitInfo{Remaining: 10, Limit: 5000}, nil)
		onlyFinding(t, fs, "NGD007", SeverityWarning)
	})
	t.Run("identity summary is info", func(t *testing.T) {
		fs, _ := githubIdentityFindings(nil, &gh.RateLimitInfo{Limit: 5000})
		f := onlyFinding(t, fs, "NGD009", SeverityInfo)
		if f.Evidence["kind"] != "personal_token" || f.Evidence["graphql_ceiling_per_hour"] != "5000" {
			t.Errorf("identity evidence = %v", f.Evidence)
		}
	})
	t.Run("stale binary remedy", func(t *testing.T) {
		p := binaryProbe{found: true, resolved: ResolvedBinary{Path: "/a/bin/nightgauge", Step: StepRepoBin},
			resolvedVersion: "nightgauge v0.1.0-3-gabc1234", shimTargetPath: "/b/nightgauge", shimTargetVersion: "nightgauge v0.2.0",
			stale: "stale binary: diverges"}
		checkout := t.TempDir()
		writeFile := func(name, body string) {
			if err := os.WriteFile(filepath.Join(checkout, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		writeFile("go.mod", "module github.com/nightgauge/nightgauge\n\ngo 1.22\n")
		writeFile("Makefile", "all:\n\nbuild-cli:\n\tgo build\n")
		if err := os.Mkdir(filepath.Join(checkout, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		root := sourceCheckoutRoot(checkout)
		if root != checkout {
			t.Fatalf("sourceCheckoutRoot = %q, want %q", root, checkout)
		}
		fs, _ := binaryFindings(p, root)
		f := onlyFinding(t, fs, "NGD001", SeverityWarning)
		for _, k := range []string{"resolved_path", "resolved_version", "shim_target_path", "shim_target_version"} {
			if f.Evidence[k] == "" {
				t.Errorf("evidence lacks %s: %v", k, f.Evidence)
			}
		}
		if r := f.Remedies[0]; r.Kind != RemedyAuto || r.Verb != verbBuildCLI || !strings.Contains(r.Preview, "make build-cli") {
			t.Errorf("in the checkout the remedy is auto make build-cli, got %+v", r)
		}
		rc := p
		rc.resolvedVersion = "nightgauge 0.8.0-rc.3"
		fs, _ = binaryFindings(rc, root)
		if r := fs[0].Remedies[0]; r.Kind != RemedyManual || r.Verb == verbBuildCLI {
			t.Errorf("a release binary is never rebuilt from the checkout (#2721), got %+v", r)
		}
		bundled := p
		bundled.resolved.Step = StepUserShim
		fs, _ = binaryFindings(bundled, root)
		if r := fs[0].Remedies[0]; r.Kind != RemedyManual {
			t.Errorf("a rebuild cannot change a shim-resolved hook binary, got %+v", r)
		}
		fs, _ = binaryFindings(p, sourceCheckoutRoot(t.TempDir()))
		if r := fs[0].Remedies[0]; r.Kind != RemedyManual || !strings.Contains(strings.Join(r.Steps, " "), installCommand) {
			t.Errorf("outside the checkout the remedy is manual install, got %+v", r)
		}
		if fs, _ := binaryFindings(binaryProbe{found: true, detail: "ok"}, ""); len(fs) != 0 {
			t.Errorf("a binary that does not diverge now must not warn: %s", findingsText(fs))
		}
		onlyFinding(t, first(binaryFindings(binaryProbe{}, "")), "NGD001", SeverityBlocker)
	})
}

func first(fs []Finding, _ string) []Finding { return fs }

func TestIsReleaseVersion(t *testing.T) {
	for line, want := range map[string]bool{
		"nightgauge 0.8.0-rc.3":                          true,
		"nightgauge v0.8.0":                              true,
		"0.8.1-main.g3d5dba3":                            true,
		"nightgauge v0.7.2-70-g0a198e35":                 false,
		"nightgauge v0.7.2-70-g0a198e35-dirty":           false,
		"nightgauge dev":                                 false,
		"nightgauge dev+abc1234":                         false,
		"nightgauge 0.7.3-0.20261027102022-0a198e354e6e": false,
		"nightgauge 0.8.0-rc.3-SNAPSHOT-3d5dba31":        false,
		"": false,
	} {
		if got := isReleaseVersion(line); got != want {
			t.Errorf("isReleaseVersion(%q) = %v, want %v", line, got, want)
		}
	}
	if !sameBuild("nightgauge 0.8.0-rc.3", "nightgauge 0.8.0-rc.3") {
		t.Error("matching RC version strings are the same build")
	}
}

func TestSameBuild(t *testing.T) {
	describe := "nightgauge v0.7.2-70-g0a198e35"
	pseudo := "nightgauge 0.7.3-0.20261027102022-0a198e354e6e"
	cases := []struct {
		a, b string
		want bool
	}{
		{describe, pseudo, true},
		{describe + "-dirty", pseudo, true},
		{"nightgauge v0.7.2-70-g1111111a", pseudo, false},
		{describe, "nightgauge 0.7.3-0.20261027102022-1111111a2222", false},
		{"nightgauge v0.1.0", "nightgauge v0.2.0", false},
		{"nightgauge v0.1.0", "nightgauge v0.1.0", true},
		{describe, "nightgauge v0.7.2", false},
		{"nightgauge dev+abc1234", describe, false},
	}
	for _, c := range cases {
		if got := sameBuild(c.a, c.b); got != c.want {
			t.Errorf("sameBuild(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
	for line, want := range map[string]string{
		describe:              "0a198e35",
		pseudo:                "0a198e354e6e",
		"nightgauge v0.7.2":   "",
		"nightgauge dev+abc1": "",
	} {
		if got := buildCommit(line); got != want {
			t.Errorf("buildCommit(%q) = %q, want %q", line, got, want)
		}
	}
}
