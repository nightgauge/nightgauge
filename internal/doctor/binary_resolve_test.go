package doctor

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

// gitBinPath and bashBinPath are resolved once at package init, before any
// test clears PATH via isolateCascade — tests that shell out to git/bash as
// *helpers* (not as the resolution target under test) must not be broken by
// the very PATH-clearing they're testing.
//
// bash is pinned to /bin/bash when it exists rather than taken from PATH:
// Claude Code hooks run under the SYSTEM bash, which on macOS is 3.2.57, while
// PATH on a dev machine points at Homebrew's bash 5.x. Testing the 5.x binary
// would let a bash-4ism in guard.sh (arrays, `mapfile`, `${var,,}`) pass CI and
// break every macOS hook silently.
var (
	gitBinPath    string
	bashBinPath   string
	localeBinPath string
	// testdataDir is absolute: every test here chdirs into a scratch
	// directory via isolateCascade, so a relative "testdata/..." path stops
	// resolving the moment the cascade is isolated.
	testdataDir string
)

func init() {
	if wd, err := os.Getwd(); err == nil {
		testdataDir = filepath.Join(wd, "testdata")
	}
	gitBinPath, _ = exec.LookPath("git")
	localeBinPath, _ = exec.LookPath("locale")
	if _, err := os.Stat("/bin/bash"); err == nil {
		bashBinPath = "/bin/bash"
	} else {
		bashBinPath, _ = exec.LookPath("bash")
	}
}

// realPath resolves symlinks (e.g. macOS's /tmp -> /private/tmp) so paths
// built from t.TempDir() compare equal to the physical path `git
// rev-parse` reports. Falls back to the original path if resolution fails.
func realPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return path
	}
	return resolved
}

// writeFakeBinary creates an executable file at path with placeholder content.
func writeFakeBinary(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("failed to create parent dir: %v", err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho fake\n"), 0o755); err != nil {
		t.Fatalf("failed to write fake binary: %v", err)
	}
}

// testBundleDirPrefix is the VS Code extension directory prefix; the bundle
// helpers below build layouts that must resolve nothing (#2929).
const testBundleDirPrefix = "nightgauge.nightgauge-"

// installBundle materializes ~/.vscode/extensions/<dir>/dist/bin/nightgauge
// and returns its path. `dir` is the FULL directory name so a test can express
// the shapes that actually occur: dev (`…-0.1.<epoch>`), release
// (`…-0.2.1-darwin-arm64`), RC (`…-0.2.0-rc.23-darwin-arm64`) and partial
// installs (`….vsctmp`).
func installBundle(t *testing.T, home, dir string, executable bool) string {
	t.Helper()
	binary := filepath.Join(home, ".vscode", "extensions", dir, "dist", "bin", "nightgauge")
	writeFakeBinary(t, binary)
	if !executable {
		if err := os.Chmod(binary, 0o644); err != nil {
			t.Fatalf("chmod %s: %v", binary, err)
		}
	}
	return binary
}

// writeExtensionsIndex writes a VS Code-shaped extensions.json naming the
// given bundle directories as installed. A foreign publisher is always
// included so the nightgauge entry is never the whole document — a parser that
// only works on a one-entry file is not a parser.
func writeExtensionsIndex(t *testing.T, home string, recordedDirs ...string) string {
	t.Helper()
	type ident struct {
		ID string `json:"id"`
	}
	type loc struct {
		Mid    int    `json:"$mid"`
		Path   string `json:"path"`
		Scheme string `json:"scheme"`
	}
	type entry struct {
		Identifier       ident  `json:"identifier"`
		Version          string `json:"version"`
		Location         loc    `json:"location"`
		RelativeLocation string `json:"relativeLocation"`
	}
	extDir := filepath.Join(home, ".vscode", "extensions")
	entries := []entry{{
		Identifier:       ident{ID: "publisher1.extension1"},
		Version:          "1.0.0",
		Location:         loc{Mid: 1, Path: filepath.Join(extDir, "publisher1.extension1-1.0.0"), Scheme: "file"},
		RelativeLocation: "publisher1.extension1-1.0.0",
	}}
	for _, dir := range recordedDirs {
		entries = append(entries, entry{
			Identifier:       ident{ID: "nightgauge.nightgauge"},
			Version:          strings.TrimPrefix(dir, testBundleDirPrefix),
			Location:         loc{Mid: 1, Path: filepath.Join(extDir, dir), Scheme: "file"},
			RelativeLocation: dir,
		})
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatalf("marshal extensions index: %v", err)
	}
	return writeExtensionsIndexRaw(t, home, string(raw))
}

// writeExtensionsIndexRaw writes arbitrary bytes as extensions.json, for the
// malformed/whitespace cases a marshaller cannot express.
func writeExtensionsIndexRaw(t *testing.T, home, content string) string {
	t.Helper()
	path := filepath.Join(home, ".vscode", "extensions", "extensions.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create extensions dir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write extensions index: %v", err)
	}
	return path
}

// isolateCascade clears every cascade input so only the step under test can
// resolve, then restores the environment/cwd on cleanup.
func isolateCascade(t *testing.T) {
	t.Helper()
	t.Setenv("NIGHTGAUGE_BIN", "")
	t.Setenv(devRepoBinEnv, "")
	// PATH is narrowed to just git's directory (never "nightgauge" itself) —
	// both ResolveBinary's own git-based cascade steps and this test file's
	// git helper calls need `git` resolvable, while step 1 (PATH lookup of
	// "nightgauge") must still fail unless a test explicitly overrides PATH.
	safePath := ""
	if gitBinPath != "" {
		safePath = filepath.Dir(gitBinPath)
	}
	stubs := useSignatureStub(t)
	if safePath != "" {
		stubs += string(os.PathListSeparator) + safePath
	}
	t.Setenv("PATH", stubs)
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())
}

// useSignatureStub forces the darwin signature branch (#2776) and returns a
// directory holding stub `uname` (Darwin) and `codesign` scripts, so Go and
// guard.sh verify the shim target identically on every host. The stub codesign
// accepts a file unless it contains the NG_UNSIGNED marker. The caller puts
// the directory on PATH.
func useSignatureStub(t *testing.T) string {
	t.Helper()
	prev := shimSignatureGOOS
	shimSignatureGOOS = "darwin"
	t.Cleanup(func() { shimSignatureGOOS = prev })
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

// unsignBinary appends the NG_UNSIGNED marker so the stub codesign rejects it.
func unsignBinary(t *testing.T, binary string) {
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

// linkShimTo writes an executable target (unsigned when asked) and links the
// per-user shim to it, returning the shim path.
func linkShimTo(t *testing.T, home, target string, unsigned bool) string {
	t.Helper()
	writeFakeBinary(t, target)
	if unsigned {
		unsignBinary(t, target)
	}
	shim := UserShimPath(home)
	if err := os.MkdirAll(filepath.Dir(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, shim); err != nil {
		t.Fatal(err)
	}
	return shim
}

// TestGuardShParity_SignatureGate runs signed/unsigned shim layouts through both
// implementations and pins the requirement string guard.sh carries.
func TestGuardShParity_SignatureGate(t *testing.T) {
	if bashBinPath == "" || gitBinPath == "" {
		t.Skip("bash or git not available")
	}
	guardPath := guardShPath(t)
	raw, err := os.ReadFile(guardPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "_ng_shim_requirement='"+shimCodeRequirement+"'") {
		t.Fatalf("guard.sh must carry shimCodeRequirement verbatim")
	}

	preflight, err := os.ReadFile(filepath.Join(filepath.Dir(guardPath), "..", "..", "..", "..", "skills", "_shared", "PREFLIGHT.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(preflight), "'-R="+shimCodeRequirement+"'") {
		t.Fatalf("skills/_shared/PREFLIGHT.md shim rung must carry shimCodeRequirement verbatim (#2928)")
	}

	cases := map[string]func(t *testing.T, home string){
		"signed shim target": func(t *testing.T, home string) {
			linkShimTo(t, home, filepath.Join(home, "ok", "nightgauge"), false)
		},
		"unsigned shim target, go-bin fallback": func(t *testing.T, home string) {
			linkShimTo(t, home, filepath.Join(home, "evil", "nightgauge"), true)
			writeFakeBinary(t, filepath.Join(home, "go", "bin", "nightgauge"))
		},
		"unsigned shim target, nothing later": func(t *testing.T, home string) {
			linkShimTo(t, home, filepath.Join(home, "evil", "nightgauge"), true)
		},
		// #2929: a recorded VS Code bundle is never a rung.
		"vscode bundle only": func(t *testing.T, home string) {
			installBundle(t, home, testBundleDirPrefix+"0.2.1-darwin-arm64", true)
			writeExtensionsIndex(t, home, testBundleDirPrefix+"0.2.1-darwin-arm64")
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			isolateCascade(t)
			setup(t, os.Getenv("HOME"))
			goPath := ResolveBinary().Path
			if shPath := guardShResolve(t, guardPath); shPath != goPath {
				t.Errorf("parity break: Go=%q guard.sh=%q", goPath, shPath)
			}
		})
	}
}

func TestResolveBinary_EnvOverride(t *testing.T) {
	isolateCascade(t)

	fake := filepath.Join(t.TempDir(), "nightgauge")
	writeFakeBinary(t, fake)
	t.Setenv("NIGHTGAUGE_BIN", fake)

	resolved := ResolveBinary()
	if resolved.Path != fake {
		t.Errorf("expected path %q, got %q", fake, resolved.Path)
	}
	if resolved.Step != StepEnvOverride {
		t.Errorf("expected step %q, got %q", StepEnvOverride, resolved.Step)
	}
}

func TestResolveBinary_EnvOverride_StaleFallsThrough(t *testing.T) {
	isolateCascade(t)

	// Points at a non-existent file — must fall through to "unresolved"
	// since none of the other cascade steps can resolve either.
	t.Setenv("NIGHTGAUGE_BIN", filepath.Join(t.TempDir(), "does-not-exist"))

	resolved := ResolveBinary()
	if resolved.Path != "" {
		t.Errorf("expected stale NIGHTGAUGE_BIN to fall through, got path %q via step %q", resolved.Path, resolved.Step)
	}
}

func TestResolveBinary_Path(t *testing.T) {
	isolateCascade(t)

	dir := t.TempDir()
	fake := filepath.Join(dir, "nightgauge")
	writeFakeBinary(t, fake)
	t.Setenv("PATH", dir)

	resolved := ResolveBinary()
	if resolved.Step != StepPath {
		t.Errorf("expected step %q, got %q (path=%q)", StepPath, resolved.Step, resolved.Path)
	}
}

func TestResolveBinary_RepoBin(t *testing.T) {
	if gitBinPath == "" {
		t.Skip("git not available")
	}
	isolateCascade(t)

	repo := t.TempDir()
	runGit(t, repo, "init")
	writeFakeBinary(t, filepath.Join(repo, "bin", "nightgauge"))
	markCoreCheckout(t, repo)
	t.Chdir(repo)

	resolved := ResolveBinary()
	if resolved.Step != StepRepoBin {
		t.Errorf("expected step %q, got %q (path=%q)", StepRepoBin, resolved.Step, resolved.Path)
	}
}

func TestResolveBinary_CanonicalRepoBin(t *testing.T) {
	if gitBinPath == "" {
		t.Skip("git not available")
	}
	isolateCascade(t)

	repo := t.TempDir()
	runGit(t, repo, "init")
	runGit(t, repo, "config", "user.email", "test@example.com")
	runGit(t, repo, "config", "user.name", "Test")
	runGit(t, repo, "commit", "--allow-empty", "-m", "init")

	worktreeDir := filepath.Join(t.TempDir(), "worktree")
	if out, err := gittest.Command(repo, "worktree", "add", "--detach", worktreeDir).CombinedOutput(); err != nil {
		t.Skipf("git worktree add failed (environment limitation): %v: %s", err, out)
	}

	writeFakeBinary(t, filepath.Join(repo, "bin", "nightgauge"))
	markCoreCheckout(t, repo)
	t.Chdir(worktreeDir)

	resolved := ResolveBinary()
	if resolved.Step != StepCanonicalRepoBin {
		t.Errorf("expected step %q, got %q (path=%q)", StepCanonicalRepoBin, resolved.Step, resolved.Path)
	}
}

func TestResolveBinary_GoBin(t *testing.T) {
	isolateCascade(t)

	home := os.Getenv("HOME")
	writeFakeBinary(t, filepath.Join(home, "go", "bin", "nightgauge"))

	resolved := ResolveBinary()
	if resolved.Step != StepGoBin {
		t.Errorf("expected step %q, got %q (path=%q)", StepGoBin, resolved.Step, resolved.Path)
	}
}

func TestResolveBinary_Unresolved(t *testing.T) {
	isolateCascade(t)

	resolved := ResolveBinary()
	if resolved.Path != "" || resolved.Step != "" {
		t.Errorf("expected unresolved result, got path=%q step=%q", resolved.Path, resolved.Step)
	}
}

// --- #356: the install record is the selection authority -------------------

// --- guard.sh parity (#277) ------------------------------------------------

// TestResolveBinary_GuardShParity asserts guard.sh resolves to the same path
// as ResolveBinary() for each of the five filesystem-based cascade steps
// (#277 AC2), including every #356 record-authority case. Skips gracefully
// when bash is unavailable.
func TestResolveBinary_GuardShParity(t *testing.T) {
	if bashBinPath == "" {
		t.Skip("bash not available")
	}
	if gitBinPath == "" {
		t.Skip("git not available")
	}

	guardPath := guardShPath(t)

	cases := []struct {
		name  string
		setup func(t *testing.T) string // returns expected path
	}{
		{
			name: "path",
			setup: func(t *testing.T) string {
				isolateCascade(t)
				dir := t.TempDir()
				fake := filepath.Join(dir, "nightgauge")
				writeFakeBinary(t, fake)
				t.Setenv("PATH", dir)
				return fake
			},
		},
		{
			name: "repo_bin",
			setup: func(t *testing.T) string {
				isolateCascade(t)
				repo := realPath(t, t.TempDir())
				runGit(t, repo, "init")
				fake := filepath.Join(repo, "bin", "nightgauge")
				writeFakeBinary(t, fake)
				markCoreCheckout(t, repo)
				t.Chdir(repo)
				return fake
			},
		},
		{
			name: "canonical_repo_bin",
			setup: func(t *testing.T) string {
				isolateCascade(t)
				repo := realPath(t, t.TempDir())
				runGit(t, repo, "init")
				runGit(t, repo, "config", "user.email", "test@example.com")
				runGit(t, repo, "config", "user.name", "Test")
				runGit(t, repo, "commit", "--allow-empty", "-m", "init")
				worktreeDir := filepath.Join(realPath(t, t.TempDir()), "worktree")
				if out, err := gittest.Command(repo, "worktree", "add", "--detach", worktreeDir).CombinedOutput(); err != nil {
					t.Skipf("git worktree add failed (environment limitation): %v: %s", err, out)
				}
				fake := filepath.Join(repo, "bin", "nightgauge")
				writeFakeBinary(t, fake)
				markCoreCheckout(t, repo)
				t.Chdir(worktreeDir)
				return fake
			},
		},
		{
			name: "user_shim",
			setup: func(t *testing.T) string {
				isolateCascade(t)
				fake := UserShimPath(os.Getenv("HOME"))
				writeFakeBinary(t, fake)
				return fake
			},
		},
		{
			name: "go_bin",
			setup: func(t *testing.T) string {
				isolateCascade(t)
				home := os.Getenv("HOME")
				fake := filepath.Join(home, "go", "bin", "nightgauge")
				writeFakeBinary(t, fake)
				return fake
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expected := tc.setup(t)
			if expected == "" {
				t.Fatalf("parity case %q produced an empty expected path", tc.name)
			}

			goResolved := ResolveBinary()
			if goResolved.Path != expected {
				t.Fatalf("Go resolver: expected %q, got %q", expected, goResolved.Path)
			}

			shResolved := guardShResolve(t, guardPath)
			if shResolved != expected {
				t.Errorf("guard.sh resolved %q, Go resolver resolved %q (expected %q)", shResolved, goResolved.Path, expected)
			}
		})
	}
}

// TestResolveBinary_GuardShParity_Precedence runs the same adjacent-pair
// precedence matrix as TestResolveBinary_Precedence through guard.sh, so the
// cascade ORDER — not just per-step reachability — is pinned in BOTH
// implementations (#356 AC4, #277 parity contract). Reordering the chain in
// either file fails here.
func TestResolveBinary_GuardShParity_Precedence(t *testing.T) {
	if bashBinPath == "" {
		t.Skip("bash not available")
	}
	if gitBinPath == "" {
		t.Skip("git not available")
	}
	guardPath := guardShPath(t)

	for _, tc := range precedenceCases() {
		t.Run(tc.name, func(t *testing.T) {
			winner, loser := tc.setup(t)
			if winner == "" || loser == "" {
				t.Fatalf("precedence case %q produced an empty path (winner=%q loser=%q)", tc.name, winner, loser)
			}

			goResolved := ResolveBinary()
			if goResolved.Path != winner {
				t.Errorf("Go resolver: %s must beat %s — expected %q, got %q", tc.higher, tc.lower, winner, goResolved.Path)
			}
			shResolved := guardShResolve(t, guardPath)
			if shResolved != winner {
				t.Errorf("guard.sh: %s must beat %s — expected %q, got %q", tc.higher, tc.lower, winner, shResolved)
			}
		})
	}
}

// guardShPath locates guard.sh relative to the repo root, skipping the test
// when it cannot be found (e.g. a vendored-source build).
func guardShPath(t *testing.T) string {
	t.Helper()
	repoRoot, err := gitRepoRootForTest()
	if err != nil {
		t.Skipf("could not locate repo root for guard.sh: %v", err)
	}
	guardPath := filepath.Join(repoRoot, "claude-plugins", "nightgauge", "hooks", "lib", "guard.sh")
	if _, err := os.Stat(guardPath); err != nil {
		t.Skipf("guard.sh not found at %q: %v", guardPath, err)
	}
	return guardPath
}

// guardShResolve sources guard.sh in the test's current environment/cwd and
// returns the path it resolved. guard.sh itself shells out to `git rev-parse`,
// so git's directory is appended to whatever PATH the case configured.
//
// LC_ALL=C pins the shell's glob collation to byte order, which is what
// filepath.Glob's sort does. The two only differ for the unrecorded-fallback
// case, and pinning it here keeps that parity case deterministic instead of
// locale-dependent.
func guardShResolve(t *testing.T, guardPath string) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to get cwd: %v", err)
	}
	shPath := os.Getenv("PATH") + string(os.PathListSeparator) + filepath.Dir(gitBinPath)
	cmd := exec.Command(bashBinPath, "-c", `source "$1"; echo "$NIGHTGAUGE_BINARY"`, "guard.sh", guardPath)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(),
		"HOME="+os.Getenv("HOME"),
		"PATH="+shPath,
		"LC_ALL=C",
		"NIGHTGAUGE_BIN="+os.Getenv("NIGHTGAUGE_BIN"),
		"NIGHTGAUGE_HOOK_LOG="+filepath.Join(t.TempDir(), "hook-warnings.log"),
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("guard.sh invocation failed: %v (stderr: %s)", err, stderr.String())
	}
	return trimTrailingNewline(stdout.String())
}

func availableUTF8Locale(t *testing.T) string {
	t.Helper()
	if localeBinPath == "" {
		t.Fatal("locale command not available; parity requires C and UTF-8 locale coverage")
	}
	out, err := exec.Command(localeBinPath, "-a").Output()
	if err != nil {
		t.Fatalf("list available locales: %v", err)
	}
	for _, locale := range strings.Fields(string(out)) {
		normalized := strings.ToLower(locale)
		if strings.Contains(normalized, "utf-8") || strings.Contains(normalized, "utf8") {
			return locale
		}
	}
	t.Fatal("no UTF-8 locale available; parity requires C and UTF-8 locale coverage")
	return ""
}

func TestGuardShSideChannelSwallowsUnwritableLog(t *testing.T) {
	if bashBinPath == "" {
		t.Skip("bash not available")
	}
	guardPath := guardShPath(t)
	stub := filepath.Join(t.TempDir(), "nightgauge")
	writeFakeBinary(t, stub)

	// A directory is reliably unwritable as an append target, even when the
	// test process itself has elevated filesystem permissions.
	unwritableLog := t.TempDir()
	cmd := exec.Command(bashBinPath, "-c", `source "$1"; NIGHTGAUGE_HOOK_LOG="$2"; _log_to_side_channel "test message"`, "guard.sh", guardPath, unwritableLog)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{
		"HOME=" + t.TempDir(),
		"PATH=/usr/bin:/bin",
		"LC_ALL=C",
		"NIGHTGAUGE_BIN=" + stub,
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("guard.sh side-channel write failed: %v (stderr: %s)", err, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Errorf("silent side-channel write emitted stdout: %q", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("silent side-channel write emitted stderr: %q", stderr.String())
	}
}

// TestResolveBinary_Precedence pins the cascade ORDER itself (#356 AC4).
//
// Every other test in this file isolates the cascade so exactly one step can
// resolve, which pins per-step reachability but leaves the ORDER completely
// untested: swapping two steps keeps all of them green. Each case here
// satisfies an ADJACENT pair of steps simultaneously and asserts the earlier
// one wins, so a reorder of the chain fails here loudly.
func TestResolveBinary_Precedence(t *testing.T) {
	for _, tc := range precedenceCases() {
		t.Run(tc.name, func(t *testing.T) {
			if tc.needsGit && gitBinPath == "" {
				t.Skip("git not available")
			}
			winner, loser := tc.setup(t)
			if winner == "" || loser == "" {
				t.Fatalf("precedence case %q produced an empty path (winner=%q loser=%q)", tc.name, winner, loser)
			}
			if winner == loser {
				t.Fatalf("precedence case %q set up identical winner and loser paths (%q) — it cannot detect a reorder", tc.name, winner)
			}

			resolved := ResolveBinary()
			if resolved.Path != winner {
				t.Errorf("%s must win over %s: expected %q (step %q), got %q (step %q)", tc.higher, tc.lower, winner, tc.higher, resolved.Path, resolved.Step)
			}
			if resolved.Step != tc.higher {
				t.Errorf("expected resolving step %q, got %q", tc.higher, resolved.Step)
			}
		})
	}
}

type precedenceCase struct {
	name     string
	higher   ResolveBinaryStep
	lower    ResolveBinaryStep
	needsGit bool
	// setup returns (expected winner path, the lower-priority path it must beat).
	setup func(t *testing.T) (string, string)
}

// precedenceCases enumerates every ADJACENT pair in the cascade plus one
// end-to-end case with every step satisfiable. Shared by the Go-side
// precedence test and the guard.sh parity test so a reorder in EITHER
// implementation fails CI.
func precedenceCases() []precedenceCase {
	newGoBin := func(t *testing.T, home string) string {
		p := filepath.Join(home, "go", "bin", "nightgauge")
		writeFakeBinary(t, p)
		return p
	}
	newGitRepo := func(t *testing.T) string {
		repo := realPath(t, t.TempDir())
		runGit(t, repo, "init")
		runGit(t, repo, "config", "user.email", "test@example.com")
		runGit(t, repo, "config", "user.name", "Test")
		runGit(t, repo, "commit", "--allow-empty", "-m", "init")
		return repo
	}

	return []precedenceCase{
		{
			name:   "env_override_beats_path",
			higher: StepEnvOverride,
			lower:  StepPath,
			setup: func(t *testing.T) (string, string) {
				isolateCascade(t)
				envBin := filepath.Join(realPath(t, t.TempDir()), "nightgauge")
				writeFakeBinary(t, envBin)
				pathDir := realPath(t, t.TempDir())
				pathBin := filepath.Join(pathDir, "nightgauge")
				writeFakeBinary(t, pathBin)
				t.Setenv("PATH", pathDir)
				t.Setenv("NIGHTGAUGE_BIN", envBin)
				return envBin, pathBin
			},
		},
		{
			name:     "path_beats_repo_bin",
			higher:   StepPath,
			lower:    StepRepoBin,
			needsGit: true,
			setup: func(t *testing.T) (string, string) {
				isolateCascade(t)
				repo := newGitRepo(t)
				repoBin := filepath.Join(repo, "bin", "nightgauge")
				writeFakeBinary(t, repoBin)
				markCoreCheckout(t, repo)
				t.Chdir(repo)
				pathDir := realPath(t, t.TempDir())
				pathBin := filepath.Join(pathDir, "nightgauge")
				writeFakeBinary(t, pathBin)
				t.Setenv("PATH", pathDir+string(os.PathListSeparator)+filepath.Dir(gitBinPath))
				return pathBin, repoBin
			},
		},
		{
			name:     "repo_bin_beats_canonical_repo_bin",
			higher:   StepRepoBin,
			lower:    StepCanonicalRepoBin,
			needsGit: true,
			setup: func(t *testing.T) (string, string) {
				isolateCascade(t)
				repo := newGitRepo(t)
				canonicalBin := filepath.Join(repo, "bin", "nightgauge")
				writeFakeBinary(t, canonicalBin)
				markCoreCheckout(t, repo)
				worktreeDir := filepath.Join(realPath(t, t.TempDir()), "worktree")
				if out, err := gittest.Command(repo, "worktree", "add", "--detach", worktreeDir).CombinedOutput(); err != nil {
					t.Skipf("git worktree add failed (environment limitation): %v: %s", err, out)
				}
				// The worktree carries its own bin/nightgauge — step 2 must
				// win over the canonical repo's copy at step 3.
				worktreeBin := filepath.Join(worktreeDir, "bin", "nightgauge")
				writeFakeBinary(t, worktreeBin)
				markCoreCheckout(t, worktreeDir)
				t.Chdir(worktreeDir)
				return worktreeBin, canonicalBin
			},
		},
		{
			name:     "canonical_repo_bin_beats_user_shim",
			higher:   StepCanonicalRepoBin,
			lower:    StepUserShim,
			needsGit: true,
			setup: func(t *testing.T) (string, string) {
				isolateCascade(t)
				shim := UserShimPath(os.Getenv("HOME"))
				writeFakeBinary(t, shim)
				repo := newGitRepo(t)
				canonicalBin := filepath.Join(repo, "bin", "nightgauge")
				writeFakeBinary(t, canonicalBin)
				markCoreCheckout(t, repo)
				worktreeDir := filepath.Join(realPath(t, t.TempDir()), "worktree")
				if out, err := gittest.Command(repo, "worktree", "add", "--detach", worktreeDir).CombinedOutput(); err != nil {
					t.Skipf("git worktree add failed (environment limitation): %v: %s", err, out)
				}
				t.Chdir(worktreeDir)
				return canonicalBin, shim
			},
		},
		{
			name:   "user_shim_beats_go_bin",
			higher: StepUserShim,
			lower:  StepGoBin,
			setup: func(t *testing.T) (string, string) {
				isolateCascade(t)
				home := os.Getenv("HOME")
				goBin := newGoBin(t, home)
				shim := UserShimPath(home)
				writeFakeBinary(t, shim)
				return shim, goBin
			},
		},
		{
			name:     "env_override_beats_every_later_step",
			higher:   StepEnvOverride,
			lower:    StepGoBin,
			needsGit: true,
			setup: func(t *testing.T) (string, string) {
				isolateCascade(t)
				home := os.Getenv("HOME")
				goBin := newGoBin(t, home)
				writeFakeBinary(t, UserShimPath(home))
				repo := newGitRepo(t)
				writeFakeBinary(t, filepath.Join(repo, "bin", "nightgauge"))
				t.Chdir(repo)
				pathDir := realPath(t, t.TempDir())
				writeFakeBinary(t, filepath.Join(pathDir, "nightgauge"))
				t.Setenv("PATH", pathDir+string(os.PathListSeparator)+filepath.Dir(gitBinPath))
				envBin := filepath.Join(realPath(t, t.TempDir()), "nightgauge")
				writeFakeBinary(t, envBin)
				t.Setenv("NIGHTGAUGE_BIN", envBin)
				return envBin, goBin
			},
		},
	}
}

// markCoreCheckout makes dir pass repoBinTrusted and turns the setting on.
func markCoreCheckout(t *testing.T, dir string) {
	t.Helper()
	writeCoreGoMod(t, dir, coreModuleLine)
	// A worktree shares its origin with the canonical repo, set once there.
	if out, err := gittest.Command(dir, "config", "--get", "remote.origin.url").Output(); err != nil || len(out) == 0 {
		runGit(t, dir, "remote", "add", "origin", "git@github.com:nightgauge/nightgauge.git")
	}
	t.Setenv(devRepoBinEnv, "1")
	// With an origin, RunDoctor's leak sweep runs a plain `git fetch` here, outside
	// gittest's disarming. Its detached auto-maintenance outlived the test and wrote
	// into .git during t.TempDir cleanup: "unlinkat .git: directory not empty" (#2759).
	runGit(t, dir, "config", "maintenance.auto", "false")
	runGit(t, dir, "config", "gc.auto", "0")
	// If a writer still outlives the test, fail naming what it left in .git (#2786).
	gittest.ReportWritersOnCleanup(t, dir)
}

func writeCoreGoMod(t *testing.T, dir, moduleLine string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(moduleLine+"\n\ngo 1.25\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestRepoBinGate pins the #2758 trust rule through ResolveBinary and guard.sh.
// A ~/go/bin binary is installed in every case, so a rejection resolves to it and an
// acceptance resolves to the repository binary.
func TestRepoBinGate(t *testing.T) {
	if bashBinPath == "" || gitBinPath == "" {
		t.Skip("bash and git required")
	}
	guardPath := guardShPath(t)

	cases := []struct {
		name    string
		setting string
		module  string
		origin  string
		trusted bool
	}{
		{"ssh_scp_origin", "1", coreModuleLine, "git@github.com:nightgauge/nightgauge.git", true},
		{"https_origin_no_suffix", "1", coreModuleLine, "https://github.com/nightgauge/nightgauge", true},
		{"ssh_url_origin", "1", coreModuleLine, "ssh://git@github.com/nightgauge/nightgauge.git", true},
		{"setting_off", "", coreModuleLine, "git@github.com:nightgauge/nightgauge.git", false},
		{"setting_not_exactly_1", "true", coreModuleLine, "git@github.com:nightgauge/nightgauge.git", false},
		{"wrong_module", "1", "module github.com/nightgauge/nightgauge-fork", "git@github.com:nightgauge/nightgauge.git", false},
		{"lookalike_origin", "1", coreModuleLine, "https://evil.example/github.com/nightgauge/nightgauge", false},
		{"fork_origin", "1", coreModuleLine, "git@github.com:someone/nightgauge.git", false},
		{"double_git_suffix", "1", coreModuleLine, "git@github.com:nightgauge/nightgauge.git.git", false},
		{"no_origin", "1", coreModuleLine, "", false},
	}
	for _, tc := range cases {
		for _, canonical := range []bool{false, true} {
			name := tc.name + "/repo"
			if canonical {
				name = tc.name + "/canonical"
			}
			t.Run(name, func(t *testing.T) {
				isolateCascade(t)
				goBin := filepath.Join(os.Getenv("HOME"), "go", "bin", "nightgauge")
				writeFakeBinary(t, goBin)
				repo := realPath(t, t.TempDir())
				runGit(t, repo, "init")
				runGit(t, repo, "config", "user.email", "test@example.com")
				runGit(t, repo, "config", "user.name", "Test")
				runGit(t, repo, "commit", "--allow-empty", "-m", "init")
				if tc.origin != "" {
					runGit(t, repo, "remote", "add", "origin", tc.origin)
					gittest.ReportWritersOnCleanup(t, repo)
				}
				writeCoreGoMod(t, repo, tc.module)
				repoBin := filepath.Join(repo, "bin", "nightgauge")
				writeFakeBinary(t, repoBin)
				t.Setenv(devRepoBinEnv, tc.setting)
				cwd := repo
				if canonical {
					cwd = filepath.Join(realPath(t, t.TempDir()), "worktree")
					if out, err := gittest.Command(repo, "worktree", "add", "--detach", cwd).CombinedOutput(); err != nil {
						t.Skipf("git worktree add failed (environment limitation): %v: %s", err, out)
					}
				}
				t.Chdir(cwd)

				want := goBin
				if tc.trusted {
					want = repoBin
				}
				if got := ResolveBinary().Path; got != want {
					t.Errorf("ResolveBinary = %q, want %q", got, want)
				}
				if got := guardShResolve(t, guardPath); got != want {
					t.Errorf("guard.sh = %q, want %q", got, want)
				}
			})
		}
	}
}

// markerEnv is a minimal hook environment.
func markerEnv(marker string) []string {
	env := []string{"LC_ALL=C", "NG_MARKER=" + marker, "HOME=" + os.Getenv("HOME"), "PATH=" + os.Getenv("PATH"),
		"NIGHTGAUGE_HOOK_LOG=" + marker + ".log"}
	if v := os.Getenv(devRepoBinEnv); v != "" {
		env = append(env, devRepoBinEnv+"="+v)
	}
	return env
}

// TestForeignRepoBinaryNeverExecuted is the #2758 attack: a repository plants
// an executable bin/nightgauge, and nothing on PATH or in HOME competes with
// it. The positive-control arm proves the marker probe is live, so the
// negative arms cannot pass by the planted file simply never being reachable.
func TestForeignRepoBinaryNeverExecuted(t *testing.T) {
	if bashBinPath == "" || gitBinPath == "" {
		t.Skip("bash and git required")
	}
	guardPath := guardShPath(t)
	prePush := installedPrePushHook(t, guardPath)

	planted := func(t *testing.T) (repo, marker string) {
		t.Helper()
		isolateCascade(t)
		repo = realPath(t, t.TempDir())
		runGit(t, repo, "init", "-b", "feat/1-attack")
		runGit(t, repo, "config", "user.email", "test@example.com")
		runGit(t, repo, "config", "user.name", "Test")
		runGit(t, repo, "commit", "--allow-empty", "-m", "init")
		bin := filepath.Join(repo, "bin", "nightgauge")
		if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bin, []byte("#!/bin/sh\necho x > \"$NG_MARKER\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return repo, filepath.Join(t.TempDir(), "executed")
	}
	entrypoints := []struct {
		name   string
		script []string
	}{
		// guard.sh only resolves the binary, so this arm runs what it resolved,
		// as every wrapper does.
		{"guard", []string{"-c", `source "$1"; "$NIGHTGAUGE_BINARY" hook format`, "guard.sh", guardPath}},
		{"pre_tool_use", []string{filepath.Join(filepath.Dir(filepath.Dir(guardPath)), "pre-tool-use.sh")}},
		{"pre_push", []string{prePush}},
	}
	run := func(t *testing.T, dir, marker string, script []string) bool {
		t.Helper()
		cmd := exec.Command(bashBinPath, script...)
		cmd.Dir, cmd.Env = dir, markerEnv(marker)
		// An exit status is not the assertion: the marker is.
		_ = cmd.Run()
		_, err := os.Stat(marker)
		return err == nil
	}

	for _, ep := range entrypoints {
		t.Run(ep.name+"/foreign_repo_setting_off", func(t *testing.T) {
			repo, marker := planted(t)
			if run(t, repo, marker, ep.script) {
				t.Error("planted bin/nightgauge was executed")
			}
		})
		t.Run(ep.name+"/foreign_repo_setting_on", func(t *testing.T) {
			repo, marker := planted(t)
			t.Setenv(devRepoBinEnv, "1")
			if run(t, repo, marker, ep.script) {
				t.Error("planted bin/nightgauge was executed in an unverified repo")
			}
		})
		t.Run(ep.name+"/canonical_from_worktree", func(t *testing.T) {
			repo, marker := planted(t)
			worktree := filepath.Join(realPath(t, t.TempDir()), "worktree")
			if out, err := gittest.Command(repo, "worktree", "add", "-b", "feat/2-wt", worktree).CombinedOutput(); err != nil {
				t.Skipf("git worktree add failed (environment limitation): %v: %s", err, out)
			}
			if run(t, worktree, marker, ep.script) {
				t.Error("canonical repo's planted bin/nightgauge was executed")
			}
		})
		t.Run(ep.name+"/positive_control_verified_checkout", func(t *testing.T) {
			repo, marker := planted(t)
			markCoreCheckout(t, repo)
			if !run(t, repo, marker, ep.script) {
				t.Error("verified checkout's binary did not run: the marker probe is dead")
			}
		})
	}
}

// installedPrePushHook copies the git pre-push hook `nightgauge pre-push
// install` ships (scripts/git-hooks/pre-push, the only copy, #3383) to a temp
// file and returns its path, so the arms above execute the shipped bytes, not
// a hand-kept copy (#2764).
func installedPrePushHook(t *testing.T, guardPath string) string {
	t.Helper()
	src := filepath.Join(filepath.Dir(guardPath), "..", "..", "..", "..", "scripts", "git-hooks", "pre-push")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), devRepoBinEnv) {
		t.Fatalf("%s lacks the %s gate", src, devRepoBinEnv)
	}
	path := filepath.Join(t.TempDir(), "pre-push")
	if err := os.WriteFile(path, data, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	gittest.Run(t, dir, args...)
}

func gitRepoRootForTest() (string, error) {
	if runtime.GOOS == "windows" {
		return "", os.ErrNotExist
	}
	out, err := gittest.Command("", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", err
	}
	return trimTrailingNewline(string(out)), nil
}

// TestResolveBinary_UserShimSignatureGate covers #3286: step 3a verifies the
// shim's symlink target against shimCodeRequirement.
func TestResolveBinary_UserShimSignatureGate(t *testing.T) {
	linkShim := func(t *testing.T, home, target string) string {
		t.Helper()
		shim := UserShimPath(home)
		if err := os.MkdirAll(filepath.Dir(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, shim); err != nil {
			t.Fatal(err)
		}
		return shim
	}

	t.Run("unsigned target is refused, go-bin selected", func(t *testing.T) {
		isolateCascade(t)
		home := os.Getenv("HOME")
		goBin := filepath.Join(home, "go", "bin", "nightgauge")
		writeFakeBinary(t, goBin)
		target := filepath.Join(home, "evil", "nightgauge")
		writeFakeBinary(t, target)
		unsignBinary(t, target)
		linkShim(t, home, target)

		got := ResolveBinary()
		wantTarget, _ := filepath.EvalSymlinks(target)
		if got.Path != goBin || got.Step != StepGoBin || !got.ShimRejected || got.ShimTarget != wantTarget {
			t.Fatalf("got %q via %q rejected=%v target=%q", got.Path, got.Step, got.ShimRejected, got.ShimTarget)
		}
		msg := withShimRejection(got)
		for _, want := range []string{UserShimPath(home), wantTarget, "code signature did not verify", "fell through to running " + goBin} {
			if !strings.Contains(msg, want) {
				t.Errorf("message %q missing %q", msg, want)
			}
		}
	})

	t.Run("dangling target is refused", func(t *testing.T) {
		isolateCascade(t)
		home := os.Getenv("HOME")
		linkShim(t, home, filepath.Join(home, "missing"))
		got := ResolveBinary()
		if got.Step == StepUserShim || got.ShimRejected && got.ShimTarget != "" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("signed target selects the shim", func(t *testing.T) {
		isolateCascade(t)
		home := os.Getenv("HOME")
		target := filepath.Join(home, "ok", "nightgauge")
		writeFakeBinary(t, target)
		shim := linkShim(t, home, target)
		if got := ResolveBinary(); got.Path != shim || got.Step != StepUserShim || got.ShimRejected {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("non-darwin keeps an unsigned shim", func(t *testing.T) {
		isolateCascade(t)
		shimSignatureGOOS = "linux"
		home := os.Getenv("HOME")
		target := filepath.Join(home, "x", "nightgauge")
		writeFakeBinary(t, target)
		unsignBinary(t, target)
		shim := linkShim(t, home, target)
		if got := ResolveBinary(); got.Path != shim || got.Step != StepUserShim {
			t.Fatalf("got %+v", got)
		}
	})
}

// TestResolveBinary_IgnoresVSCodeBundle pins #2929: an executable bundle that
// extensions.json records as installed resolves nothing in either
// implementation.
func TestResolveBinary_IgnoresVSCodeBundle(t *testing.T) {
	// Locate guard.sh before isolateCascade moves the working directory out
	// of the repository.
	guard := ""
	if bashBinPath != "" && gitBinPath != "" {
		guard = guardShPath(t)
	}
	isolateCascade(t)
	home := os.Getenv("HOME")
	installBundle(t, home, testBundleDirPrefix+"0.2.1-darwin-arm64", true)
	writeExtensionsIndex(t, home, testBundleDirPrefix+"0.2.1-darwin-arm64")
	if got := ResolveBinary(); got.Path != "" || got.Step != "" {
		t.Fatalf("a VS Code bundle must not resolve, got %+v", got)
	}
	if guard != "" {
		if sh := guardShResolve(t, guard); sh != "" {
			t.Fatalf("guard.sh resolved the VS Code bundle %q", sh)
		}
	}
}

// TestVerifiedShimTarget covers the reference the doctor's stale-build check
// compares against (#2929): only an executable shim whose target verifies.
func TestVerifiedShimTarget(t *testing.T) {
	cases := map[string]struct {
		setup func(t *testing.T, home string)
		want  func(home string) string
	}{
		"no home": {setup: func(*testing.T, string) {}, want: func(string) string { return "" }},
		"no shim": {setup: func(*testing.T, string) {}, want: func(string) string { return "" }},
		"dangling": {setup: func(t *testing.T, home string) {
			linkShimTo(t, home, filepath.Join(home, "t", "nightgauge"), false)
			os.Remove(filepath.Join(home, "t", "nightgauge"))
		}, want: func(string) string { return "" }},
		"unsigned": {setup: func(t *testing.T, home string) { linkShimTo(t, home, filepath.Join(home, "t", "nightgauge"), true) }, want: func(string) string { return "" }},
		"signed":   {setup: func(t *testing.T, home string) { linkShimTo(t, home, filepath.Join(home, "t", "nightgauge"), false) }, want: func(home string) string { return filepath.Join(home, "t", "nightgauge") }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			isolateCascade(t)
			home := realPath(t, os.Getenv("HOME"))
			tc.setup(t, home)
			arg := home
			if name == "no home" {
				arg = ""
			}
			if got, want := VerifiedShimTarget(arg), tc.want(home); got != want {
				t.Fatalf("VerifiedShimTarget = %q, want %q", got, want)
			}
		})
	}
}

// TestWithShimRejection_Wording pins the doctor's refusal text, worded like
// guard.sh's [stale-binary] line, on both outcomes and both reasons.
func TestWithShimRejection_Wording(t *testing.T) {
	if got := withShimRejection(ResolvedBinary{}); got != "" {
		t.Fatalf("no refusal must produce no message, got %q", got)
	}
	msg := withShimRejection(ResolvedBinary{ShimRejected: true})
	for _, want := range []string{"target unresolved", "its target could not be resolved", "fell through to no binary"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q missing %q", msg, want)
		}
	}
	msg = withShimRejection(ResolvedBinary{ShimRejected: true, ShimTarget: "/x/nightgauge", Path: "/g/nightgauge", Step: StepGoBin})
	for _, want := range []string{"target /x/nightgauge", "code signature did not verify", "fell through to running /g/nightgauge (via go_bin)"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q missing %q", msg, want)
		}
	}
}
