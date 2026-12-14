package hooks

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

// readFileIfExists returns the file's contents and whether it existed; the
// silent-default test reads the side-channel log to assert the diagnostic
// landed there even though stderr was empty.
func readFileIfExists(t *testing.T, path string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false
		}
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b), true
}

// TestGuardShell exercises the claude-plugins/nightgauge/hooks/lib/guard.sh
// resolution chain across the conditions that triggered the #3234 incident:
//
//   - missing binary, default policy → graceful skip (exit 0, warning)
//   - missing binary, announce / gate policies → TestGuardShellMissingBinaryPolicy
//   - canonical-repo binary visible from inside a worktree → resolves correctly
//   - PATH-resolvable binary takes precedence
//
// The shell script is executed via bash so we exercise the actual code that
// runs on the user's machine, not a Go reimplementation.
//
// @see Issue #3234 — Stop hook hard-fails on missing binary in worktree mode.
func TestGuardShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("guard.sh is bash-only")
	}

	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Fatalf("findRepoRoot: %v", err)
	}
	guardPath := filepath.Join(repoRoot, "claude-plugins", "nightgauge", "hooks", "lib", "guard.sh")
	if _, err := os.Stat(guardPath); err != nil {
		t.Fatalf("guard.sh not found at %s: %v", guardPath, err)
	}

	t.Run("missing binary, non-blocking + verbose → exit 0 with skip warning on stderr", func(t *testing.T) {
		// Verbose mode (NIGHTGAUGE_HOOK_SILENT=false) restores the pre-#3262
		// behavior — stderr carries the [hook-skipped] line for users who are
		// debugging hooks. The silent-default subtest below covers the new
		// default.
		stdout, stderr, code := runGuard(t, guardPath, map[string]string{
			"PATH":                   "/nonexistent",
			"HOME":                   t.TempDir(),
			"NIGHTGAUGE_HOOK_SILENT": "false",
		}, t.TempDir())
		if code != 0 {
			t.Errorf("expected exit 0 (graceful skip), got %d. stdout=%q stderr=%q", code, stdout, stderr)
		}
		if !strings.Contains(stderr, "[hook-skipped]") {
			t.Errorf("expected '[hook-skipped]' warning, got stderr=%q", stderr)
		}
	})

	t.Run("missing binary, default silent → empty stderr, side-channel log captures", func(t *testing.T) {
		// #3262: silent-by-default is the new contract. The Claude CLI surfaces
		// hook stderr to the parent agent as a stop-hook-error notification
		// regardless of exit code, so the graceful-skip path MUST NOT emit
		// stderr in default mode. The diagnostic still has to land somewhere
		// the user can find it — the side-channel log file.
		home := t.TempDir()
		logFile := filepath.Join(home, "hook-warnings.log")
		stdout, stderr, code := runGuard(t, guardPath, map[string]string{
			"PATH":                "/nonexistent",
			"HOME":                home,
			"NIGHTGAUGE_HOOK_LOG": logFile,
		}, t.TempDir())
		if code != 0 {
			t.Errorf("expected exit 0 (silent graceful skip), got %d. stdout=%q stderr=%q", code, stdout, stderr)
		}
		if strings.Contains(stderr, "[hook-skipped]") {
			t.Errorf("silent default must not emit [hook-skipped] to stderr (would surface as stop-hook-error notification per #3262), got stderr=%q", stderr)
		}
		if strings.TrimSpace(stderr) != "" {
			t.Errorf("silent default must produce empty stderr, got stderr=%q", stderr)
		}
		logContent, ok := readFileIfExists(t, logFile)
		if !ok {
			t.Fatalf("side-channel log %s was not created", logFile)
		}
		if !strings.Contains(logContent, "[hook-skipped]") {
			t.Errorf("expected '[hook-skipped]' in side-channel log, got %q", logContent)
		}
		if !strings.Contains(logContent, "nightgauge binary not found") {
			t.Errorf("expected 'binary not found' diagnostic in side-channel log, got %q", logContent)
		}
	})

	t.Run("default policy is non-blocking and silent", func(t *testing.T) {
		// Neither NIGHTGAUGE_HOOK_ON_MISSING_BINARY nor NIGHTGAUGE_HOOK_SILENT
		// is set — guard.sh defaults to skip + silent (#3262). The
		// test asserts both: graceful exit 0 AND empty stderr (so no
		// stop-hook-error notification surfaces to the parent agent).
		stdout, stderr, code := runGuard(t, guardPath, map[string]string{
			"PATH": "/nonexistent",
			"HOME": t.TempDir(),
		}, t.TempDir())
		if code != 0 {
			t.Errorf("expected exit 0 (default = graceful skip), got %d. stdout=%q stderr=%q", code, stdout, stderr)
		}
		if strings.TrimSpace(stderr) != "" {
			t.Errorf("default mode must produce empty stderr (silent by default per #3262), got stderr=%q", stderr)
		}
	})

	t.Run("canonical repo binary is found from inside a worktree", func(t *testing.T) {
		// Build a fake repo with a worktree subdir, drop a fake binary in
		// canonical_repo/bin/nightgauge, source guard.sh from inside the
		// worktree subdir. The canonical binary resolves only in a verified
		// core checkout with the development setting on (#2758).
		fakeRepo := t.TempDir()
		runShell(t, fakeRepo, "git init -q && git config user.email t@t && git config user.name t && git commit --allow-empty -qm init")
		runShell(t, fakeRepo, "mkdir -p .worktrees/fake-issue && git worktree add -q -b fake-branch .worktrees/fake-issue HEAD 2>/dev/null || git worktree add -q .worktrees/fake-issue HEAD")
		runShell(t, fakeRepo, "mkdir -p bin && printf '#!/bin/bash\necho fake-binary\n' > bin/nightgauge && chmod +x bin/nightgauge")
		worktreeDir := filepath.Join(fakeRepo, ".worktrees", "fake-issue")

		// Setting off, and setting on in an unverified repository: never resolved.
		unverified := []map[string]string{
			{"PATH": "/nonexistent", "HOME": t.TempDir()},
			{"PATH": "/nonexistent", "HOME": t.TempDir(), "NIGHTGAUGE_DEV_REPO_BIN": "1"},
		}
		for _, env := range unverified {
			if out, _, _ := runGuard(t, guardPath, env, worktreeDir); strings.Contains(out, filepath.Join(fakeRepo, "bin", "nightgauge")) {
				t.Errorf("unverified canonical bin resolved with env %v: stdout=%q", env, out)
			}
		}

		runShell(t, fakeRepo, "printf 'module github.com/nightgauge/nightgauge\\n' > go.mod && git remote add origin https://github.com/nightgauge/nightgauge.git")
		stdout, stderr, code := runGuard(t, guardPath, map[string]string{
			"PATH":                    "/nonexistent",
			"HOME":                    t.TempDir(),
			"NIGHTGAUGE_DEV_REPO_BIN": "1",
		}, worktreeDir)
		if code != 0 {
			t.Errorf("expected exit 0 (canonical resolved), got %d. stdout=%q stderr=%q", code, stdout, stderr)
		}
		if !strings.Contains(stdout, filepath.Join(fakeRepo, "bin", "nightgauge")) {
			t.Errorf("expected canonical bin path printed, got stdout=%q", stdout)
		}
	})

	t.Run("PATH-resolvable binary takes precedence", func(t *testing.T) {
		fakeBin := t.TempDir()
		bin := filepath.Join(fakeBin, "nightgauge")
		if err := os.WriteFile(bin, []byte("#!/bin/bash\necho path-binary\n"), 0755); err != nil {
			t.Fatal(err)
		}
		stdout, _, code := runGuard(t, guardPath, map[string]string{
			"PATH": fakeBin,
			"HOME": t.TempDir(),
		}, t.TempDir())
		if code != 0 {
			t.Errorf("expected exit 0, got %d. stdout=%q", code, stdout)
		}
		if !strings.Contains(stdout, bin) {
			t.Errorf("expected PATH-bin path %q, got stdout=%q", bin, stdout)
		}
	})
}

// runGuard sources guard.sh and prints $NIGHTGAUGE_BINARY. cwd controls
// where guard.sh runs from (lets us simulate worktree vs canonical repo).
//
// The test always appends the system git location to PATH so guard.sh's
// `git rev-parse` calls work. Tests that want to suppress PATH-based binary
// resolution still get nothing matching `nightgauge` from the system
// PATH (only git lives there).
func runGuard(t *testing.T, guardPath string, env map[string]string, cwd string) (stdout, stderr string, exitCode int) {
	t.Helper()
	gitPath := lookupGitDir(t)
	// Append common system paths for git, mkdir, date, dirname — guard.sh uses
	// all four. Tests still suppress PATH-based binary resolution because
	// `nightgauge` is not present in /bin or /usr/bin on a clean system.
	systemPaths := gitPath + ":/bin:/usr/bin"
	if existing, ok := env["PATH"]; ok && existing != "" {
		env["PATH"] = existing + ":" + systemPaths
	} else {
		env["PATH"] = systemPaths
	}
	cmd := exec.Command("bash", "-c", `source "`+guardPath+`" && echo "$NIGHTGAUGE_BINARY"`)
	cmd.Dir = cwd
	cmd.Env = []string{}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var outBuf, errBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if exitErr, ok := err.(*exec.ExitError); ok {
		return outBuf.String(), errBuf.String(), exitErr.ExitCode()
	}
	if err != nil {
		t.Fatalf("guard.sh execution error: %v", err)
	}
	return outBuf.String(), errBuf.String(), 0
}

// runShell runs an arbitrary bash command in a directory, failing the test on
// non-zero exit. Used to set up fake repo / worktree fixtures.
func runShell(t *testing.T, cwd, script string) {
	t.Helper()
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = cwd
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("shell setup failed (cwd=%s): %v\noutput: %s", cwd, err, out)
	}
}

// lookupGitDir returns the directory containing the system `git` binary so
// the test can include it in PATH without dragging the rest of the system
// PATH along.
func lookupGitDir(t *testing.T) string {
	t.Helper()
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not found on system PATH: %v", err)
	}
	return filepath.Dir(gitBin)
}

// findRepoRoot walks up from the test's directory until it finds the repo's
// claude-plugins directory. Used because go test's cwd is the package dir.
func findRepoRoot() (string, error) {
	pwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	dir := pwd
	for {
		if _, err := os.Stat(filepath.Join(dir, "claude-plugins")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", os.ErrNotExist
		}
		dir = parent
	}
}

// runHookWrapper runs a real plugin wrapper script with no binary resolvable
// (empty PATH apart from system tools, empty HOME) from cwd, and returns its
// stdout, stderr, exit code and side-channel log.
func runHookWrapper(t *testing.T, repoRoot, wrapper, cwd string, extraEnv map[string]string) (stdout, stderr string, code int, log string) {
	t.Helper()
	logFile := filepath.Join(t.TempDir(), "hook-warnings.log")
	env := map[string]string{
		"HOME":                t.TempDir(),
		"PATH":                lookupGitDir(t) + ":/bin:/usr/bin",
		"NIGHTGAUGE_HOOK_LOG": logFile,
	}
	for k, v := range extraEnv {
		env[k] = v
	}
	cmd := exec.Command(hookBash(t), filepath.Join(repoRoot, "claude-plugins", "nightgauge", "hooks", wrapper))
	cmd.Dir = cwd
	cmd.Stdin = strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"ls"}}`)
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var outBuf, errBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("%s failed to run: %v", wrapper, err)
		}
		code = exitErr.ExitCode()
	}
	log, _ = readFileIfExists(t, logFile)
	return outBuf.String(), errBuf.String(), code, log
}

// TestGuardShellMissingBinaryPolicy pins #2765: with no binary, the session
// gets ONE visible warning (SessionStart binary-check.sh), the safety gates
// deny in a repository that opted in and stay out of the way elsewhere, and
// nothing ever reaches stderr or exits non-zero (#3262).
func TestGuardShellMissingBinaryPolicy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("guard.sh is bash-only")
	}
	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Fatalf("findRepoRoot: %v", err)
	}

	optedIn := gittestRepo(t)
	optIn(t, optedIn)
	notOptedIn := gittestRepo(t)

	t.Run("binary-check announces once with a systemMessage", func(t *testing.T) {
		stdout, stderr, code, log := runHookWrapper(t, repoRoot, "binary-check.sh", notOptedIn, nil)
		if code != 0 || strings.TrimSpace(stderr) != "" {
			t.Fatalf("announce must exit 0 with empty stderr, got code=%d stderr=%q", code, stderr)
		}
		lines := strings.Split(strings.TrimSpace(stdout), "\n")
		if len(lines) != 1 {
			t.Fatalf("want exactly one stdout line, got %q", stdout)
		}
		var msg struct {
			SystemMessage string `json:"systemMessage"`
		}
		if err := json.Unmarshal([]byte(lines[0]), &msg); err != nil {
			t.Fatalf("stdout is not valid JSON: %v\n%s", err, stdout)
		}
		if !strings.Contains(msg.SystemMessage, "NOT enforcing") || !strings.Contains(msg.SystemMessage, "go install") {
			t.Errorf("systemMessage must say the gates are off and how to install, got %q", msg.SystemMessage)
		}
		if !strings.Contains(log, "[hook-skipped]") {
			t.Errorf("announce should also leave a side-channel line, got %q", log)
		}
	})

	t.Run("binary-check is silent when the binary resolves", func(t *testing.T) {
		fakeBin := t.TempDir()
		if err := os.WriteFile(filepath.Join(fakeBin, "nightgauge"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		stdout, stderr, code, _ := runHookWrapper(t, repoRoot, "binary-check.sh", notOptedIn,
			map[string]string{"PATH": fakeBin + ":" + lookupGitDir(t) + ":/bin:/usr/bin"})
		if code != 0 || stdout != "" || strings.TrimSpace(stderr) != "" {
			t.Fatalf("a resolved binary must produce no output, got code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
	})

	for _, wrapper := range []string{"workflow-gate.sh", "prompt-sanitize.sh"} {
		t.Run(wrapper+" denies in an opted-in repository", func(t *testing.T) {
			stdout, stderr, code, log := runHookWrapper(t, repoRoot, wrapper, optedIn, nil)
			if code != 0 || strings.TrimSpace(stderr) != "" {
				t.Fatalf("gate must deny by decision (exit 0, no stderr), got code=%d stderr=%q", code, stderr)
			}
			var out struct {
				HookSpecificOutput struct {
					HookEventName            string `json:"hookEventName"`
					PermissionDecision       string `json:"permissionDecision"`
					PermissionDecisionReason string `json:"permissionDecisionReason"`
				} `json:"hookSpecificOutput"`
			}
			if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &out); err != nil {
				t.Fatalf("stdout is not valid JSON: %v\n%s", err, stdout)
			}
			d := out.HookSpecificOutput
			if d.HookEventName != "PreToolUse" || d.PermissionDecision != "deny" || d.PermissionDecisionReason == "" {
				t.Fatalf("want a PreToolUse deny with a reason, got %+v", d)
			}
			if !strings.Contains(log, "[hook-denied]") {
				t.Errorf("want a [hook-denied] side-channel line, got %q", log)
			}
		})

		t.Run(wrapper+" skips in a repository that did not opt in", func(t *testing.T) {
			stdout, stderr, code, log := runHookWrapper(t, repoRoot, wrapper, notOptedIn, nil)
			if code != 0 || stdout != "" || strings.TrimSpace(stderr) != "" {
				t.Fatalf("want a silent skip, got code=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
			if !strings.Contains(log, "[hook-skipped]") {
				t.Errorf("want a [hook-skipped] side-channel line, got %q", log)
			}
		})
	}

	t.Run("gate denies from a worktree of an opted-in canonical checkout", func(t *testing.T) {
		repo := gittestRepo(t)
		gittest.Run(t, repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "--allow-empty", "-qm", "init")
		wt := filepath.Join(t.TempDir(), "wt")
		gittest.Run(t, repo, "worktree", "add", "-q", wt, "HEAD")
		optIn(t, repo) // uncommitted: present only in the canonical checkout
		stdout, _, code, _ := runHookWrapper(t, repoRoot, "workflow-gate.sh", wt, nil)
		if code != 0 || !strings.Contains(stdout, `"permissionDecision":"deny"`) {
			t.Fatalf("worktree of an opted-in checkout must be gated, got code=%d stdout=%q", code, stdout)
		}
	})

	t.Run("stop-verification never blocks without the binary", func(t *testing.T) {
		stdout, stderr, code, _ := runHookWrapper(t, repoRoot, "stop-verification.sh", optedIn, nil)
		if code != 0 || stdout != "" || strings.TrimSpace(stderr) != "" {
			t.Fatalf("stop-verification must skip (blocking a stop would trap the session), got code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
	})
}

// TestGuardShellUserShim pins step 3a (#2765): ~/.nightgauge/bin/nightgauge
// resolves behind PATH and ahead of ~/go/bin.
func TestGuardShellUserShim(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("guard.sh is bash-only")
	}
	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Fatalf("findRepoRoot: %v", err)
	}
	guardPath := filepath.Join(repoRoot, "claude-plugins", "nightgauge", "hooks", "lib", "guard.sh")

	writeExe := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	home := t.TempDir()
	shim := filepath.Join(home, ".nightgauge", "bin", "nightgauge")
	writeExe(shim)
	writeExe(filepath.Join(home, "go", "bin", "nightgauge"))

	// The signature stub makes step 3a's code-signature gate (#3286) behave
	// identically on every host; the real codesign would reject these stubs.
	stubs := signatureStubDir(t)
	stdout, _, code := runGuard(t, guardPath, map[string]string{"PATH": stubs, "HOME": home}, t.TempDir())
	if code != 0 || strings.TrimSpace(stdout) != shim {
		t.Fatalf("shim must win over ~/go/bin, got code=%d stdout=%q", code, stdout)
	}

	pathDir := t.TempDir()
	onPath := filepath.Join(pathDir, "nightgauge")
	writeExe(onPath)
	stdout, _, _ = runGuard(t, guardPath, map[string]string{"PATH": pathDir, "HOME": home}, t.TempDir())
	if strings.TrimSpace(stdout) != onPath {
		t.Fatalf("PATH must win over the shim, got stdout=%q", stdout)
	}
}

// TestGuardShellUserShimSignature covers #3286: step 3a verifies the shim's
// symlink target against the pinned code-signature requirement, and a refused
// shim falls through to ~/go/bin with a [stale-binary] line naming it.
func TestGuardShellUserShimSignature(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("guard.sh is bash-only")
	}
	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Fatalf("findRepoRoot: %v", err)
	}
	guardPath := filepath.Join(repoRoot, "claude-plugins", "nightgauge", "hooks", "lib", "guard.sh")
	writeExe := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	setup := func(t *testing.T, unsigned bool) (home, shim, target, goBin string) {
		home = t.TempDir()
		target = filepath.Join(home, "elsewhere", "nightgauge")
		writeExe(target)
		if unsigned {
			unsign(t, target)
		}
		shim = filepath.Join(home, ".nightgauge", "bin", "nightgauge")
		if err := os.MkdirAll(filepath.Dir(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		// Relative link, exercising the resolve-against-link-dir branch.
		if err := os.Symlink("../../elsewhere/nightgauge", shim); err != nil {
			t.Fatal(err)
		}
		goBin = filepath.Join(home, "go", "bin", "nightgauge")
		writeExe(goBin)
		return
	}

	t.Run("unsigned target refused, go-bin selected", func(t *testing.T) {
		home, shim, _, goBin := setup(t, true)
		stdout, stderr, code := runGuard(t, guardPath, map[string]string{
			"PATH": signatureStubDir(t), "HOME": home, "NIGHTGAUGE_HOOK_SILENT": "false",
		}, t.TempDir())
		if code != 0 || strings.TrimSpace(stdout) != goBin {
			t.Fatalf("want go-bin %q, got code=%d stdout=%q", goBin, code, stdout)
		}
		for _, want := range []string{"[stale-binary] per-user shim " + shim, "elsewhere/nightgauge",
			"its code signature did not verify", "resolution fell through to running " + goBin} {
			if !strings.Contains(stderr, want) {
				t.Errorf("stderr %q missing %q", stderr, want)
			}
		}
	})

	t.Run("unsigned target with nothing later reports no binary", func(t *testing.T) {
		home, shim, _, goBin := setup(t, true)
		if err := os.Remove(goBin); err != nil {
			t.Fatal(err)
		}
		stdout, stderr, code := runGuard(t, guardPath, map[string]string{
			"PATH": signatureStubDir(t), "HOME": home, "NIGHTGAUGE_HOOK_SILENT": "false",
		}, t.TempDir())
		if code != 0 || stdout != "" || !strings.Contains(stderr, "[hook-skipped]") {
			t.Fatalf("want the missing-binary skip, got code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		want := "[stale-binary] per-user shim " + shim
		if !strings.Contains(stderr, want) || !strings.Contains(stderr, "resolution fell through to no binary") {
			t.Fatalf("stderr %q missing the no-binary rejection line", stderr)
		}
	})

	t.Run("signed target selects the shim silently", func(t *testing.T) {
		home, shim, _, _ := setup(t, false)
		stdout, stderr, _ := runGuard(t, guardPath, map[string]string{
			"PATH": signatureStubDir(t), "HOME": home, "NIGHTGAUGE_HOOK_SILENT": "false",
		}, t.TempDir())
		if strings.TrimSpace(stdout) != shim || strings.Contains(stderr, "[stale-binary]") {
			t.Fatalf("stdout=%q stderr=%q", stdout, stderr)
		}
	})

	t.Run("non-darwin keeps an unsigned shim", func(t *testing.T) {
		// The signature stubs with uname reporting Linux: the gate must not run
		// at all, so a rejecting codesign on PATH cannot refuse the shim.
		stubs := signatureStubDir(t)
		if err := os.WriteFile(filepath.Join(stubs, "uname"), []byte("#!/bin/sh\necho Linux\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		home, shim, _, _ := setup(t, true)
		stdout, _, _ := runGuard(t, guardPath, map[string]string{"PATH": stubs, "HOME": home}, t.TempDir())
		if strings.TrimSpace(stdout) != shim {
			t.Fatalf("stdout=%q", stdout)
		}
	})
}

// hookBash returns /bin/bash when present: the interpreter the wrappers run
// under, and what Claude Code hooks actually execute under — bash 3.2.57 on macOS, where
// PATH would otherwise hand us Homebrew's bash 5.x. A bash-4ism in guard.sh
// (arrays, `mapfile`, `${var,,}`) would pass CI against 5.x and break every
// macOS hook silently.
func hookBash(t *testing.T) string {
	t.Helper()
	if _, err := os.Stat("/bin/bash"); err == nil {
		return "/bin/bash"
	}
	path, err := exec.LookPath("bash")
	if err != nil {
		t.Skipf("bash not available: %v", err)
	}
	return path
}

// signatureStubDir writes stub `uname` (Darwin) and `codesign` scripts so
// guard.sh's code-signature gate (#2776) runs its darwin branch identically
// on every host. The stub codesign accepts a file unless it contains the
// NG_UNSIGNED marker, so ordinary bundle stubs count as signed.
func signatureStubDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	stubs := map[string]string{
		"uname":    "#!/bin/sh\necho Darwin\n",
		"codesign": "#!/bin/sh\nfor last in \"$@\"; do :; done\n! grep -q NG_UNSIGNED \"$last\"\n",
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatalf("write %s stub: %v", name, err)
		}
	}
	return dir
}

// unsign appends the NG_UNSIGNED marker so the stub codesign rejects binary.
func unsign(t *testing.T, binary string) {
	t.Helper()
	f, err := os.OpenFile(binary, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open %s: %v", binary, err)
	}
	defer f.Close()
	if _, err := f.WriteString("# NG_UNSIGNED\n"); err != nil {
		t.Fatalf("unsign %s: %v", binary, err)
	}
}

// TestGuardShellIgnoresVSCodeBundle pins #2929: the VS Code extensions glob and
// its extensions.json record are gone. An executable, recorded bundle with no
// shim, no PATH binary and no ~/go/bin hits the missing-binary policy.
func TestGuardShellIgnoresVSCodeBundle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("guard.sh is bash-only")
	}
	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Fatalf("findRepoRoot: %v", err)
	}
	guardPath := filepath.Join(repoRoot, "claude-plugins", "nightgauge", "hooks", "lib", "guard.sh")
	home := t.TempDir()
	ext := filepath.Join(home, ".vscode", "extensions")
	bundle := filepath.Join(ext, "nightgauge.nightgauge-0.8.0", "dist", "bin", "nightgauge")
	if err := os.MkdirAll(filepath.Dir(bundle), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundle, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	index := `[{"identifier":{"id":"nightgauge.nightgauge"},"relativeLocation":"nightgauge.nightgauge-0.8.0"}]`
	if err := os.WriteFile(filepath.Join(ext, "extensions.json"), []byte(index), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := runGuard(t, guardPath, map[string]string{
		"PATH": signatureStubDir(t) + ":/bin:/usr/bin", "HOME": home, "NIGHTGAUGE_HOOK_SILENT": "false",
	}, t.TempDir())
	if strings.Contains(stdout, bundle) {
		t.Fatalf("a VS Code bundle must never resolve, got stdout=%q", stdout)
	}
	if code != 0 || !strings.Contains(stderr, "[hook-skipped]") {
		t.Fatalf("want the missing-binary skip, got code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if strings.Contains(stderr, "install record") || strings.Contains(stderr, "[stale-binary]") {
		t.Fatalf("no install-record or divergence line may be emitted, got stderr=%q", stderr)
	}
}

// TestGuardShellShimRejectionIsNotRepeated pins the side-channel dedupe: a
// refused shim is a standing condition, so repeated hook runs append its
// [stale-binary] line once, not once per tool call.
func TestGuardShellShimRejectionIsNotRepeated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("guard.sh is bash-only")
	}
	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Fatalf("findRepoRoot: %v", err)
	}
	guardPath := filepath.Join(repoRoot, "claude-plugins", "nightgauge", "hooks", "lib", "guard.sh")
	home := t.TempDir()
	target := filepath.Join(home, "elsewhere", "nightgauge")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("#!/bin/sh\nexit 0\n# NG_UNSIGNED\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	shim := filepath.Join(home, ".nightgauge", "bin", "nightgauge")
	if err := os.MkdirAll(filepath.Dir(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, shim); err != nil {
		t.Fatal(err)
	}
	goBin := filepath.Join(home, "go", "bin", "nightgauge")
	if err := os.MkdirAll(filepath.Dir(goBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(t.TempDir(), "hook-warnings.log")
	for i := 0; i < 3; i++ {
		runGuard(t, guardPath, map[string]string{
			"PATH": signatureStubDir(t), "HOME": home, "NIGHTGAUGE_HOOK_LOG": logFile,
		}, t.TempDir())
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if n := strings.Count(string(raw), "[stale-binary] per-user shim"); n != 1 {
		t.Fatalf("want one [stale-binary] line across three runs, got %d:\n%s", n, raw)
	}
}

const (
	// preToolUsePayload is a realistic PreToolUse response (#354/#355) — the
	// shape whose first byte must be `{`.
	preToolUsePayload = `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"stub"}}`
	// stopPayload is a realistic Stop response.
	stopPayload = `{"decision":"block","reason":"stub"}`
)

type wrapperRun struct {
	stdout   string
	stderr   string
	exitCode int
	log      string
}

// runWrapper executes one of the real hook wrapper scripts through bash from a
// cwd with no git repo and no binary on PATH, so only HOME-relative rungs
// (the shim and ~/go/bin) can resolve.
func runWrapper(t *testing.T, repoRoot, wrapper, home, stdin string, extraEnv map[string]string) wrapperRun {
	t.Helper()
	logFile := filepath.Join(t.TempDir(), "hook-warnings.log")

	env := map[string]string{
		"HOME":                filepath.Clean(home),
		"PATH":                signatureStubDir(t) + ":" + lookupGitDir(t) + ":/bin:/usr/bin",
		"LC_ALL":              "C",
		"NIGHTGAUGE_BIN":      "",
		"NIGHTGAUGE_HOOK_LOG": logFile,
	}
	for k, v := range extraEnv {
		env[k] = v
	}

	cmd := exec.Command(hookBash(t), filepath.Join(repoRoot, "claude-plugins", "nightgauge", "hooks", wrapper))
	cmd.Dir = t.TempDir()
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = []string{}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var out, errBuf strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	code := 0
	if err := cmd.Run(); err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("wrapper %s failed to run: %v", wrapper, err)
		}
		code = exitErr.ExitCode()
	}
	logContent, _ := readFileIfExists(t, logFile)
	return wrapperRun{stdout: out.String(), stderr: errBuf.String(), exitCode: code, log: logContent}
}

// binaryStub writes an executable stand-in for the binary at path. It exits 0
// for the `forge auth token` call guard.sh makes and otherwise prints payload.
func binaryStub(t *testing.T, path, payload string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\nif [ \"$1\" = \"forge\" ]; then exit 0; fi\n"
	if payload != "" {
		body += "printf '%s\\n' '" + payload + "'\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestGuardShellStaleBinaryStdoutContract covers #356 AC2 on the surviving
// [stale-binary] path (a refused shim, #3286): the signal must not put a
// single byte on hook stdout, for any hook event shape.
// Each case asserts stdout is EXACTLY what the binary produced — not "starts
// with", not "contains".
func TestGuardShellStaleBinaryStdoutContract(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("guard.sh is bash-only")
	}
	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Fatalf("findRepoRoot: %v", err)
	}

	cases := []struct {
		name    string
		wrapper string
		stdin   string
		payload string // what the resolved binary prints; "" = prints nothing
	}{
		{
			name:    "PreToolUse hookSpecificOutput",
			wrapper: "workflow-gate.sh",
			stdin:   `{"tool_name":"Write","tool_input":{"file_path":"x.go"}}`,
			payload: preToolUsePayload,
		},
		{
			name:    "PostToolUse silent allow",
			wrapper: "format-on-save.sh",
			stdin:   `{"tool_name":"Write","tool_input":{"file_path":"x.go"}}`,
			payload: "",
		},
		{
			name:    "Stop decision",
			wrapper: "stop-verification.sh",
			stdin:   `{"stop_hook_active":false}`,
			payload: stopPayload,
		},
	}

	for _, tc := range cases {
		for _, silent := range []string{"true", "false"} {
			t.Run(tc.name+"/silent="+silent, func(t *testing.T) {
				home := t.TempDir()
				target := binaryStub(t, filepath.Join(home, "elsewhere", "nightgauge"), tc.payload)
				unsign(t, target)
				shim := filepath.Join(home, ".nightgauge", "bin", "nightgauge")
				if err := os.MkdirAll(filepath.Dir(shim), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, shim); err != nil {
					t.Fatal(err)
				}
				binaryStub(t, filepath.Join(home, "go", "bin", "nightgauge"), tc.payload)

				run := runWrapper(t, repoRoot, tc.wrapper, home, tc.stdin, map[string]string{
					"NIGHTGAUGE_HOOK_SILENT": silent,
				})

				// The shim refusal must actually be active, or this
				// case proves nothing about the signal's stdout discipline.
				signalled := strings.Contains(run.log, "[stale-binary]") || strings.Contains(run.stderr, "[stale-binary]")
				if !signalled {
					t.Fatalf("stale-binary signal never fired; log=%q stderr=%q", run.log, run.stderr)
				}

				want := ""
				if tc.payload != "" {
					want = tc.payload + "\n"
				}
				if run.stdout != want {
					t.Errorf("stdout must be byte-identical to the binary's output.\n  got  %q\n  want %q", run.stdout, want)
				}
				if want != "" {
					var doc map[string]any
					if err := json.Unmarshal([]byte(run.stdout), &doc); err != nil {
						t.Fatalf("stdout is not a single valid JSON document: %v (stdout=%q)", err, run.stdout)
					}
					if len(doc) == 0 {
						t.Errorf("decoded hook output is empty, got %q", run.stdout)
					}
				}
			})
		}
	}
}
