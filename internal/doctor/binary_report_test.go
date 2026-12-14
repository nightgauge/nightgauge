package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

// TestRunDoctor_ReportsHookResolutionFromCwd covers #356 AC3: doctor says
// which binary the HOOKS resolve from the current directory, and a VS Code
// bundle on disk is neither resolved nor reported (#2929).
func TestRunDoctor_ReportsHookResolutionFromCwd(t *testing.T) {
	isolateCascade(t)
	home := os.Getenv("HOME")
	installBundle(t, home, testBundleDirPrefix+"0.2.1-darwin-arm64", true)
	writeExtensionsIndex(t, home, testBundleDirPrefix+"0.2.1-darwin-arm64")
	shim := linkShimTo(t, home, filepath.Join(home, "extension", "nightgauge"), false)

	result := RunDoctor(context.Background(), nil, nil, nil)
	check, _ := checkResult(result, "binary")
	if !checkPassed(check) {
		t.Fatalf("expected binary check OK with a signed shim, got error %q", findingsText(check.Findings))
	}
	for _, want := range []string{shim, string(StepUserShim), "hooks resolve"} {
		if !strings.Contains(check.Detail, want) {
			t.Errorf("Detail must name %q, got %q", want, check.Detail)
		}
	}
	if strings.Contains(check.Detail, "bundle") {
		t.Errorf("Detail must not report a VS Code bundle inventory, got %q", check.Detail)
	}
}

// TestRunDoctor_NotFoundIgnoresVSCodeBundle: with only a recorded VS Code
// bundle on disk the binary is not found, and the evidence lists the rungs
// actually searched (#2929).
func TestRunDoctor_NotFoundIgnoresVSCodeBundle(t *testing.T) {
	isolateCascade(t)
	home := os.Getenv("HOME")
	installBundle(t, home, testBundleDirPrefix+"0.2.1-darwin-arm64", true)
	writeExtensionsIndex(t, home, testBundleDirPrefix+"0.2.1-darwin-arm64")

	result := RunDoctor(context.Background(), nil, nil, nil)
	check, _ := checkResult(result, "binary")
	if checkPassed(check) {
		t.Fatalf("a VS Code bundle must not resolve, got OK with detail %q", check.Detail)
	}
	text := findingsText(check.Findings)
	if strings.Contains(text, "VSCode") || !strings.Contains(text, "per-user shim") {
		t.Errorf("not-found finding must name the shim and no VS Code rung, got %q", text)
	}
	if result.InstallInstructions == "" {
		t.Error("a genuinely unresolved binary must still carry install instructions")
	}
}

func TestRunDoctor_CrossStepVersionMismatchWarns(t *testing.T) {
	repoBin, shimTarget := setupCrossStepVersionBinaries(
		t,
		"nightgauge v0.1.0-12-g11111111",
		"nightgauge v0.2.0-34-g22222222",
		true,
	)

	result := RunDoctor(context.Background(), nil, nil, nil)
	check, _ := checkResult(result, "binary")
	if checkPassed(check) {
		t.Fatalf("expected a cross-step version mismatch warning, got OK with detail %q", check.Detail)
	}
	for _, want := range []string{
		"nightgauge v0.1.0-12-g11111111",
		"nightgauge v0.2.0-34-g22222222",
		repoBin,
		shimTarget,
		string(StepRepoBin),
	} {
		if !strings.Contains(findingsText(check.Findings), want) {
			t.Errorf("cross-step warning must name %q, got %q", want, findingsText(check.Findings))
		}
	}
	if !containsPrefix(result.Warnings, "stale binary: hooks resolve "+repoBin) {
		t.Errorf("cross-step finding must be present in Warnings, got %v", result.Warnings)
	}
	if containsString(result.FailedChecks, "binary") {
		t.Errorf("cross-step staleness must stay warning-only, got FailedChecks %v", result.FailedChecks)
	}
}

func TestRunDoctor_CrossStepMatchingVersionsAreHealthy(t *testing.T) {
	const version = "nightgauge v0.2.0-34-g22222222"
	repoBin, shimTarget := setupCrossStepVersionBinaries(t, version, version, true)

	result := RunDoctor(context.Background(), nil, nil, nil)
	check, _ := checkResult(result, "binary")
	if !checkPassed(check) {
		t.Fatalf("matching cross-step versions must be healthy, got %q", findingsText(check.Findings))
	}
	for _, want := range []string{repoBin, shimTarget, version, string(StepRepoBin)} {
		if !strings.Contains(check.Detail, want) {
			t.Errorf("matching comparison detail must name %q, got %q", want, check.Detail)
		}
	}
	for _, warning := range result.Warnings {
		if strings.Contains(warning, repoBin) || strings.Contains(warning, shimTarget) {
			t.Errorf("matching versions must not emit a binary warning, got %q", warning)
		}
	}
}

func TestRunDoctor_CrossStepComparisonRequiresVerifiedShimTarget(t *testing.T) {
	_, unshimTarget := setupCrossStepVersionBinaries(
		t,
		"nightgauge v0.1.0-12-g11111111",
		"nightgauge v0.2.0-34-g22222222",
		false,
	)

	result := RunDoctor(context.Background(), nil, nil, nil)
	check, _ := checkResult(result, "binary")
	if !checkPassed(check) {
		t.Fatalf("an unverified shim target must not drive cross-step staleness, got %q", findingsText(check.Findings))
	}
	for _, warning := range result.Warnings {
		if strings.Contains(warning, unshimTarget) {
			t.Errorf("an unverified shim target must not emit a comparison warning, got %q", warning)
		}
	}
}

// TestRunDoctor_FetchForksNoBackgroundWriter pins the #2761 root cause. A
// doctor run really fetches from origin, and an unisolated fetch forks a
// detached `git maintenance run --auto` that writes into .git after RunDoctor
// returns. That race cannot be asserted by timing, so this reads git's own
// trace: the fetch must have run, and it must not have started maintenance.
func TestRunDoctor_FetchForksNoBackgroundWriter(t *testing.T) {
	setupCrossStepVersionBinaries(t, "nightgauge v1", "nightgauge v1", true)
	repo, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	origin := t.TempDir()
	gittest.Run(t, origin, "init", "--initial-branch=main")
	gittest.Run(t, origin, "commit", "--allow-empty", "-m", "base")
	runGit(t, repo, "remote", "set-url", "origin", "file://"+origin)

	trace := filepath.Join(t.TempDir(), "git-trace.log")
	t.Setenv("GIT_TRACE", trace)
	RunDoctor(context.Background(), nil, nil, nil)

	raw, err := os.ReadFile(trace)
	if err != nil {
		t.Fatalf("read git trace: %v", err)
	}
	if !strings.Contains(string(raw), "fetch origin main") {
		t.Fatalf("the doctor run must fetch origin or this test proves nothing; trace:\n%s", raw)
	}
	if strings.Contains(string(raw), "maintenance run") {
		t.Errorf("a fetch under the doctor run forked background maintenance; trace:\n%s", raw)
	}
}

// TestRunDoctor_FixtureOriginStaysOffTheNetwork pins the other half of #2761:
// markCoreCheckout's origin is the real repository, so a fixture that may use
// ssh or https downloads it into the temp repo on every doctor run.
func TestRunDoctor_FixtureOriginStaysOffTheNetwork(t *testing.T) {
	setupCrossStepVersionBinaries(t, "nightgauge v1", "nightgauge v1", true)
	repo, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	trace := filepath.Join(t.TempDir(), "git-trace.log")
	t.Setenv("GIT_TRACE", trace)
	RunDoctor(context.Background(), nil, nil, nil)

	raw, err := os.ReadFile(trace)
	if err != nil {
		t.Fatalf("read git trace: %v", err)
	}
	if !strings.Contains(string(raw), "fetch origin main") {
		t.Fatalf("the doctor run must attempt its fetch or this test proves nothing; trace:\n%s", raw)
	}
	// The ssh command line carries git-upload-pack, so this names the transport
	// itself and holds on a machine or runner with no GitHub credentials.
	if strings.Contains(string(raw), "git-upload-pack") {
		t.Errorf("the fixture's fetch reached a network transport; trace:\n%s", raw)
	}
	if _, err := os.Stat(filepath.Join(repo, ".git", "refs", "remotes", "origin", "main")); err == nil {
		t.Error("the fixture fetched origin/main from a network remote")
	}
}

func setupCrossStepVersionBinaries(
	t *testing.T,
	resolvedVersion string,
	shimTargetVersion string,
	shimSigned bool,
) (string, string) {
	t.Helper()
	if gitBinPath == "" {
		t.Skip("git not available")
	}
	isolateCascade(t)

	home := os.Getenv("HOME")
	shimTarget := filepath.Join(home, "extension", "dist", "bin", "nightgauge")
	linkShimTo(t, home, shimTarget, !shimSigned)
	writeVersionBinary(t, shimTarget, shimTargetVersion)
	if !shimSigned {
		unsignBinary(t, shimTarget)
	}

	repo := realPath(t, t.TempDir())
	runGit(t, repo, "init")
	repoBin := filepath.Join(repo, "bin", "nightgauge")
	writeVersionBinary(t, repoBin, resolvedVersion)
	markCoreCheckout(t, repo)
	t.Chdir(repo)
	return repoBin, realPath(t, shimTarget)
}

func writeVersionBinary(t *testing.T, path, version string) {
	t.Helper()
	writeFakeBinary(t, path)
	body := "#!/bin/sh\nprintf '%s\\n' \"" + version + "\"\n"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write version binary %s: %v", path, err)
	}
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

// TestRunDoctor_CrossStepDevBuildIsUnversionedNotStale is #2201: a plain `go
// build` reports `dev` and cannot be ordered against a release shim target, so it
// is info ("unversioned"), never "stale".
func TestRunDoctor_CrossStepDevBuildIsUnversionedNotStale(t *testing.T) {
	for _, dev := range []string{"nightgauge dev", "nightgauge dev+57f00c5e0123"} {
		t.Run(dev, func(t *testing.T) {
			setupCrossStepVersionBinaries(t, dev, "nightgauge v0.4.8-16-gd8d5adde", true)
			result := RunDoctor(context.Background(), nil, nil, nil)
			check, _ := checkResult(result, "binary")
			if !checkPassed(check) {
				t.Fatalf("a dev build must be info, got %q", findingsText(check.Findings))
			}
			if !strings.Contains(check.Detail, "unversioned") {
				t.Errorf("detail must say unversioned, got %q", check.Detail)
			}
			for _, w := range result.Warnings {
				if strings.Contains(w, "stale binary") {
					t.Errorf("dev build reported as stale: %q", w)
				}
			}
		})
	}
}

// TestRunDoctor_CrossStepIsolationEnvDowngradesToInfo covers the declared
// isolation escape hatch (#2201).
func TestRunDoctor_CrossStepIsolationEnvDowngradesToInfo(t *testing.T) {
	setupCrossStepVersionBinaries(t, "nightgauge v0.1.0", "nightgauge v0.2.0", true)
	t.Setenv(binaryIsolatedEnv, "1")
	result := RunDoctor(context.Background(), nil, nil, nil)
	check, _ := checkResult(result, "binary")
	if !checkPassed(check) || !strings.Contains(check.Detail, "intentionally isolated") {
		t.Fatalf("isolation must downgrade to info, got OK=%v detail=%q err=%q", checkPassed(check), check.Detail, findingsText(check.Findings))
	}
}

func containsPrefix(list []string, prefix string) bool {
	for _, s := range list {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}
