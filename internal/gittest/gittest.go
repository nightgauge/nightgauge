// Package gittest is the one place Go tests stand up a real git repository.
//
// Before this package existed, every test file that needed a real git
// fixture copy-pasted its own tiny `exec.Command("git", ...)` wrapper (#680).
// Two independent hermeticity bugs lived in every one of those copies:
//
//   - #680: `git commit` (and several other porcelain commands) may trigger
//     `gc --auto`, which — because `gc.autoDetach` defaults to true — can
//     fork a background `git gc` and return immediately. That child keeps
//     writing into `.git` (new pack files, `gc.log`, deleting the loose
//     objects it just packed) after the foreground command, and often after
//     the whole test function, has returned. `t.TempDir()`'s deferred
//     `RemoveAll` then races that write and fails with ENOTEMPTY, producing
//     a red CI check on a diff that cannot possibly have caused it.
//   - #542: a bare `exec.Command("git", ...)` inherits the operator's (or the
//     CI image's) global and system git config. `commit.gpgsign=true` or a
//     `core.hooksPath` pointed at a refusing hook makes `git commit` fail for
//     reasons that have nothing to do with the code under test, so the
//     suite's greenness depends on the machine it runs on.
//
// Every function here runs git with both classes of ambient state
// neutralised at the environment level (not by writing to the repo's
// `.git/config`) so the very first command against a brand-new
// repository — including the `git init` that creates it — is already
// covered, and a new test cannot forget the step because there is no step to
// forget: it just calls Run. The one exception is a repository that receives
// pushes: receive-pack runs with GIT_CONFIG_COUNT scrubbed, so the environment
// disarm never reaches it. Any fixture that pushes into a repository it built
// must call DisarmReceiveMaintenance on that repository; InitRepo does it for
// every bare repository it creates (#3782).
//
// # That covers the fixtures, not the code under test
//
// Env() applies to git commands THIS package spawns. It does nothing for a
// package whose production code shells out to git itself — internal/git's
// Service.gitExec and commitAll build a bare exec.Command and inherit
// os.Environ() by design, because a real run must honour the operator's hooks
// and signing. Those children still read ~/.gitconfig through HOME.
//
// This was invisible for exactly the reason #542 is worth remembering: this
// package's own #542 regression test passed, so the guard was green while the
// tree was not. Poisoning HOME with commit.gpgsign and a refusing
// core.hooksPath left internal/gittest green and internal/git red on nine
// tests. A green guard is evidence about the guard's pattern, not about the
// tree.
//
// IsolateProcess() closes that half: call it from a package's TestMain and the
// ambient-config neutralisation applies to every child of the test binary,
// code under test included.
package gittest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitBinary is resolved once, at package init — i.e. before any test has had
// a chance to narrow or repoint $PATH (several tests in internal/doctor do
// exactly that, deliberately, to exercise nightgauge's own binary-resolution
// cascade). Fixture setup must keep working under whatever the test under
// exercise does to its own environment, so every invocation below execs this
// resolved path directly rather than re-resolving "git" through the current
// $PATH on every call.
var gitBinary = "git"

func init() {
	if p, err := exec.LookPath("git"); err == nil {
		gitBinary = p
	}
}

// Env returns the process environment (os.Environ(), so PATH/HOME/etc. are
// still inherited normally) layered with the overrides every invocation in
// this package runs under:
//
//   - gc.auto=0 stops porcelain commands from ever invoking the gc --auto
//     heuristic in the first place — the actual fix for #680. This is
//     stronger than only disabling gc.autoDetach: a foreground gc still
//     costs wall-clock time on every command, and still mutates .git for as
//     long as it runs, which is a race window even without detaching.
//   - gc.autoDetach=false is belt-and-braces for the one case gc.auto=0
//     doesn't reach: something running `git gc --auto` (or plain `git gc`)
//     explicitly. If housekeeping runs anyway, it runs in the foreground and
//     is finished before the invoking command returns, instead of forking a
//     child that outlives it.
//   - maintenance.auto=false disarms the newer (Git 2.30+) scheduled
//     maintenance mechanism — a second, independent trigger with the exact
//     same "detach and keep writing" shape as gc --auto, and not covered by
//     gc.auto at all.
//   - core.fsmonitor=false stops git from spawning a fsmonitor--daemon to
//     watch the repository. A watcher holding an open handle into a
//     directory t.TempDir() is about to RemoveAll is the same class of bug
//     as the gc race, just with a different trigger.
//   - GIT_CONFIG_NOSYSTEM plus pointing GIT_CONFIG_GLOBAL/GIT_CONFIG_SYSTEM
//     at /dev/null makes every invocation blind to the operator's or CI
//     image's system and global git config — commit.gpgsign, core.hooksPath,
//     or whatever the next ambient setting turns out to be (#542). This is
//     deliberately a class fix (neutralise every config source outside this
//     package's control) rather than an enumeration of the two settings #542
//     happened to observe.
//   - GIT_OPTIONAL_LOCKS=0 stops git from opportunistically writing things
//     like a refreshed untracked-file cache during otherwise read-only
//     commands, which is the same "unexpected write after the command
//     returns" shape at a smaller scale.
//   - GIT_TERMINAL_PROMPT=0 turns a credential prompt that would otherwise
//     hang a test into an immediate failure.
//   - GIT_AUTHOR_*/GIT_COMMITTER_* give every commit a deterministic identity
//     so `git commit` never needs (and never silently falls back to)
//     user.name/user.email from any config source. A test that wants the
//     identity to also be visible via `git config user.name` (a few do, to
//     assert on it) can still set it locally with Run(t, dir, "config",
//     "user.name", ...) — env identity and repo-local config are not
//     exclusive, env identity just means config is never load-bearing.
//
// All of it is injected via GIT_CONFIG_COUNT/KEY_n/VALUE_n rather than an
// on-disk config file, so it applies before any file exists to write it into.
func Env() []string {
	return append(append(os.Environ(), configBlock...), envTail()...)
}

// configBlock is the GIT_CONFIG_COUNT/KEY_n/VALUE_n injection that disarms
// every background writer git can fork (#680). It is one list on purpose:
// Env() hands it to the commands THIS package spawns, and IsolateProcess()
// applies it to the current process so that git spawned by the CODE UNDER
// TEST inherits it too (#1293 — a checkpoint `git commit` inside
// Service.commitAll forked a detached `gc --auto` that raced t.TempDir
// cleanup in the -race pass; Env() never reaches that exec.Command).
var configBlock = []string{
	"GIT_CONFIG_COUNT=4",
	"GIT_CONFIG_KEY_0=gc.auto", "GIT_CONFIG_VALUE_0=0",
	"GIT_CONFIG_KEY_1=gc.autoDetach", "GIT_CONFIG_VALUE_1=false",
	"GIT_CONFIG_KEY_2=maintenance.auto", "GIT_CONFIG_VALUE_2=false",
	"GIT_CONFIG_KEY_3=core.fsmonitor", "GIT_CONFIG_VALUE_3=false",
}

// envTail is the rest of what Env() layers on top of os.Environ().
func envTail() []string {
	return []string{
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=nightgauge-test", "GIT_AUTHOR_EMAIL=nightgauge-test@example.invalid",
		"GIT_COMMITTER_NAME=nightgauge-test", "GIT_COMMITTER_EMAIL=nightgauge-test@example.invalid",
	}
}

// IsolateProcess applies the ambient-config half of Env() to the CURRENT
// process, so that git commands spawned by the CODE UNDER TEST — not just the
// ones this package spawns — are also isolated. Call it from a package's
// TestMain.
//
// This exists because Env() alone does not close #542. Env() covers every
// fixture command a test issues through Run/Command, which made this package's
// own #542 regression test pass and made the gap look closed. But a service
// under test that shells out to git itself — Service.gitExec in internal/git
// builds a bare exec.Command and inherits os.Environ() by design, because in
// PRODUCTION it must respect the operator's hooks and signing config — picks
// up the ambient global config through HOME regardless of what the fixture
// helper did. Poison ~/.gitconfig with commit.gpgsign and a refusing
// core.hooksPath and internal/git still fails, while internal/gittest passes:
// a guard that is green about its own commands says nothing about the tree.
//
// It also applies Env()'s background-writer disarm (configBlock: gc.auto=0,
// gc.autoDetach=false, maintenance.auto=false, core.fsmonitor=false) to the
// process. A detached gc or maintenance forked by a plain exec.Command in the
// code under test otherwise outlives the test and races t.TempDir() cleanup
// (#1293, #2759). Pair it with ReportWritersOnCleanup on fixtures whose
// cleanup has failed before, so a recurrence names its writer.
//
// Test-only. Never call this from production code — respecting the operator's
// git configuration is correct behaviour outside a test binary.
func IsolateProcess() {
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL":   os.DevNull,
		"GIT_CONFIG_SYSTEM":   os.DevNull,
		"GIT_CONFIG_NOSYSTEM": "1",
		// Identity MUST come with the neutralisation, for the reason Env()
		// already documents: with no config source left, `git commit` has
		// nowhere to read user.name/user.email from.
		//
		// Leaving these out passed locally and failed in CI, which is the
		// whole lesson. macOS git AUTO-DERIVES an identity from
		// username@hostname and merely warns; the Linux CI runner refuses with
		// "Author identity unknown" and exit 128. A local green run is not
		// evidence here — the two platforms disagree about whether a missing
		// identity is fatal.
		"GIT_AUTHOR_NAME":     "nightgauge-test",
		"GIT_AUTHOR_EMAIL":    "nightgauge-test@example.invalid",
		"GIT_COMMITTER_NAME":  "nightgauge-test",
		"GIT_COMMITTER_EMAIL": "nightgauge-test@example.invalid",
	} {
		// Setenv only fails on an invalid key; these are literals.
		_ = os.Setenv(k, v)
	}
	// The background-writer disarm (#680) has to reach git processes the code
	// under test spawns with a plain exec.Command, which inherit os.Environ()
	// and never see Env(). Without this, a checkpoint commit in the -race pass
	// forks a detached `gc --auto` that races t.TempDir cleanup (#1293).
	for _, kv := range configBlock {
		k, v, _ := strings.Cut(kv, "=")
		_ = os.Setenv(k, v)
	}
}

// Command builds "git <args...>" run in dir with Env() applied. Use this
// directly (instead of Run) when a caller needs to inspect the error itself
// — e.g. asserting a ref does NOT exist — rather than failing the test on a
// non-zero exit.
func Command(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command(gitBinary, args...)
	cmd.Dir = dir
	cmd.Env = Env()
	return cmd
}

// Run executes "git <args...>" in dir, fails the test via t.Fatalf on a
// non-zero exit (including the git binary being missing), and returns
// combined stdout+stderr with surrounding whitespace trimmed. This is the
// one function nearly every fixture needs.
func Run(t testing.TB, dir string, args ...string) string {
	t.Helper()
	out, err := Command(dir, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %s (in %s): %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// InitRepo runs `git init <args...>` in dir and returns dir, so a fixture
// can write `repo := gittest.InitRepo(t, t.TempDir(), "-b", "main")` instead
// of a separate init call. Plain Run(t, dir, "init", ...) is equivalent —
// this exists for call-site readability only, except that a bare repository
// (the shape fixtures push into) also gets DisarmReceiveMaintenance (#3782).
func InitRepo(t testing.TB, dir string, args ...string) string {
	t.Helper()
	Run(t, dir, append([]string{"init"}, args...)...)
	for _, a := range args {
		if a == "--bare" {
			DisarmReceiveMaintenance(t, dir)
			break
		}
	}
	return dir
}

// ClonedRepo builds a bare origin with one commit on main and returns
// (clone, origin): clone is a checkout of origin with a committer identity
// configured, so fixtures can commit, merge and push in it. The origin's
// repo-local config carries the receive-pack disarm (DisarmReceiveMaintenance),
// and every directory it creates is removed through ReportWritersOnCleanup,
// which names any writer that outlives the test (#3782).
func ClonedRepo(t testing.TB) (string, string) {
	t.Helper()
	originDir := t.TempDir()
	ReportWritersOnCleanup(t, originDir)
	origin := InitRepo(t, originDir, "--bare", "-q", "-b", "main")
	seedDir := t.TempDir()
	ReportWritersOnCleanup(t, seedDir)
	seed := InitRepo(t, seedDir, "-q", "-b", "main")
	SetConfig(t, seed, "user.email", "fixture@example.invalid", "user.name", "Fixture")
	Run(t, seed, "commit", "-q", "--allow-empty", "-m", "init")
	Run(t, seed, "push", "-q", origin, "main")
	clone := t.TempDir()
	ReportWritersOnCleanup(t, clone)
	Run(t, clone, "clone", "-q", origin, ".")
	SetConfig(t, clone, "user.email", "fixture@example.invalid", "user.name", "Fixture")
	return clone, origin
}

// receiveDisarm is the repo-local config DisarmReceiveMaintenance writes.
var receiveDisarm = [][2]string{
	{"receive.autogc", "false"},
	{"gc.auto", "0"},
	{"gc.autoDetach", "false"},
	{"maintenance.auto", "false"},
}

// DisarmReceiveMaintenance writes the background-writer disarm into the
// repo-local config of a repository that receives pushes (#3782). A push over
// the local transport runs `git receive-pack` inside that repository with
// GIT_CONFIG_COUNT unset (git scrubs local_repo_env), so configBlock never
// reaches it, and receive-pack's default receive.autogc then forks
// `git maintenance run --auto --detach`, which keeps writing the repository
// after the push and the test have returned. Repo-local config is read
// regardless of the environment, so it is the only place the disarm holds.
func DisarmReceiveMaintenance(t testing.TB, repo string) {
	t.Helper()
	kv := make([]string, 0, 2*len(receiveDisarm))
	for _, p := range receiveDisarm {
		kv = append(kv, p[0], p[1])
	}
	SetConfig(t, repo, kv...)
}

// InitialCommit writes an empty .gitkeep into the checkout at dir and commits
// it as "Initial commit", returning the commit hash. It is the subprocess
// replacement for the go-git fixture helper internal/git used to export
// (#3192), so the release CLI no longer links go-git for a test's sake.
func InitialCommit(t testing.TB, dir string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, ".gitkeep"), nil, 0o644); err != nil {
		t.Fatalf("write .gitkeep: %v", err)
	}
	Run(t, dir, "add", ".gitkeep")
	Run(t, dir, "commit", "-q", "-m", "Initial commit")
	return Run(t, dir, "rev-parse", "HEAD")
}

// SetRemote adds url as the origin remote of the checkout at dir.
func SetRemote(t testing.TB, dir, url string) {
	t.Helper()
	Run(t, dir, "remote", "add", "origin", url)
}
