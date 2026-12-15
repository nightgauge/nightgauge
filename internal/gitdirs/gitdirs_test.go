package gitdirs

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

func TestMain(m *testing.M) {
	gittest.IsolateProcess()
	os.Exit(m.Run())
}

func evalDir(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatalf("EvalSymlinks(%s): %v", p, err)
	}
	return filepath.Clean(r)
}

func newRepo(t *testing.T) string {
	t.Helper()
	repo := gittest.InitRepo(t, t.TempDir(), "-b", "main")
	gittest.InitialCommit(t, repo)
	return repo
}

func TestResolveMainCheckout(t *testing.T) {
	repo := newRepo(t)
	d, err := Resolve(repo)
	if err != nil {
		t.Fatal(err)
	}
	want := evalDir(t, filepath.Join(repo, ".git"))
	if d.GitDir != want || d.CommonDir != want {
		t.Fatalf("Resolve(main checkout) = %+v, want both %s", d, want)
	}
}

func TestResolveLinkedWorktreesAndCache(t *testing.T) {
	repo := newRepo(t)
	base := t.TempDir()
	wt1, wt2 := filepath.Join(base, "wt1"), filepath.Join(base, "wt2")
	gittest.Run(t, repo, "worktree", "add", "-b", "wt1", wt1)
	gittest.Run(t, repo, "worktree", "add", "-b", "wt2", wt2)

	d1, err := Resolve(wt1)
	if err != nil {
		t.Fatal(err)
	}
	d2, err := Resolve(wt2)
	if err != nil {
		t.Fatal(err)
	}
	common := evalDir(t, filepath.Join(repo, ".git"))
	if d1.CommonDir != common || d2.CommonDir != common {
		t.Fatalf("common dirs %s, %s; want %s", d1.CommonDir, d2.CommonDir, common)
	}
	if d1.GitDir == d2.GitDir || d1.GitDir == common {
		t.Fatalf("linked worktrees need distinct git dirs: %s, %s", d1.GitDir, d2.GitDir)
	}
	if d1.GitDir != filepath.Join(common, "worktrees", "wt1") {
		t.Fatalf("wt1 git dir = %s", d1.GitDir)
	}

	// The second answer comes from the cache: with the worktree's .git file
	// gone, git could no longer resolve it.
	if err := os.Remove(filepath.Join(wt1, ".git")); err != nil {
		t.Fatal(err)
	}
	again, err := Resolve(wt1)
	if err != nil || again != d1 {
		t.Fatalf("cached Resolve(wt1) = %+v, %v; want %+v", again, err, d1)
	}
}

func TestResolveFailureIsNotCached(t *testing.T) {
	dir := t.TempDir()
	if _, err := Resolve(dir); !errors.Is(err, ErrNotRepository) {
		t.Fatalf("Resolve(%s) of a non-repository = %v, want ErrNotRepository", dir, err)
	}
	gittest.InitRepo(t, dir)
	d, err := Resolve(dir)
	if err != nil {
		t.Fatalf("Resolve after git init: %v (a failure was cached)", err)
	}
	if want := evalDir(t, filepath.Join(dir, ".git")); d.GitDir != want {
		t.Fatalf("GitDir = %s, want %s", d.GitDir, want)
	}
}

// TestResolveLeavesACandidateToGit: a `HEAD` that is not a repository is still
// a candidate, so git runs and refuses it, and its exit error reaches the
// caller. A path that is not a directory also goes to git.
func TestResolveLeavesACandidateToGit(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "HEAD"), []byte("not a ref\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := Resolve(sub)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("Resolve(%s) = %v, want git's exit error", sub, err)
	}

	// git's own refusal is not cached either: once dir is a repository, the
	// same path resolves.
	if err := os.Remove(filepath.Join(dir, "HEAD")); err != nil {
		t.Fatal(err)
	}
	gittest.InitRepo(t, dir)
	d, err := Resolve(sub)
	if err != nil {
		t.Fatalf("Resolve(%s) after git init: %v (git's failure was cached)", sub, err)
	}
	if want := evalDir(t, filepath.Join(dir, ".git")); d.CommonDir != want {
		t.Fatalf("CommonDir = %s, want %s", d.CommonDir, want)
	}

	missing := filepath.Join(t.TempDir(), "missing")
	if _, err := Resolve(missing); err == nil || errors.Is(err, ErrNotRepository) {
		t.Fatalf("Resolve(%s) = %v, want git's own failure", missing, err)
	}
}

func TestResolveSpellingsShareKey(t *testing.T) {
	repo := newRepo(t)
	d, err := Resolve(repo + string(filepath.Separator) + ".")
	if err != nil {
		t.Fatal(err)
	}
	// Remove the repository: only a cache hit on the cleaned key can answer.
	if err := os.RemoveAll(filepath.Join(repo, ".git")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Dir(repo))
	for _, spelling := range []string{repo, repo + "/", filepath.Base(repo), "./" + filepath.Base(repo)} {
		got, err := Resolve(spelling)
		if err != nil || got != d {
			t.Fatalf("Resolve(%q) = %+v, %v; want cached %+v", spelling, got, err, d)
		}
	}
}

func TestResolveIgnoresInheritedGitDir(t *testing.T) {
	repo := newRepo(t)
	other := newRepo(t)
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	d, err := Resolve(repo)
	if err != nil {
		t.Fatal(err)
	}
	if want := evalDir(t, filepath.Join(repo, ".git")); d.CommonDir != want {
		t.Fatalf("CommonDir = %s, want %s (GIT_DIR leaked)", d.CommonDir, want)
	}
}

func TestResolveConcurrent(t *testing.T) {
	repo := newRepo(t)
	const n = 16
	results := make([]Dirs, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = Resolve(repo)
		}()
	}
	wg.Wait()
	want := evalDir(t, filepath.Join(repo, ".git"))
	for i := range n {
		if errs[i] != nil || results[i].GitDir != want || results[i].CommonDir != want {
			t.Fatalf("goroutine %d: %+v, %v; want both %s", i, results[i], errs[i], want)
		}
	}
}

// stubResolve swaps the lookup for fn, counting calls, and blocks every call
// until release is closed, so concurrent callers all miss the cache together.
func stubResolve(t *testing.T, fn func(string) (Dirs, error)) (calls *atomic.Int32, release chan struct{}) {
	t.Helper()
	calls = new(atomic.Int32)
	release = make(chan struct{})
	orig := resolveFn
	resolveFn = func(dir string) (Dirs, error) {
		calls.Add(1)
		<-release
		return fn(dir)
	}
	t.Cleanup(func() { resolveFn = orig })
	return calls, release
}

func resolveConcurrently(key string, n int, release chan struct{}) []error {
	errs := make([]error, n)
	var wg sync.WaitGroup
	var started sync.WaitGroup
	for i := range n {
		wg.Add(1)
		started.Add(1)
		go func() {
			defer wg.Done()
			started.Done()
			_, errs[i] = Resolve(key)
		}()
	}
	started.Wait()
	// Give the goroutines time to reach the in-flight wait before the one
	// lookup returns; a late arrival hits the cache, which counts the same.
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	return errs
}

func TestResolveConcurrentMissesShareOneLookup(t *testing.T) {
	key := filepath.Join(t.TempDir(), "shared")
	want := Dirs{GitDir: "/g", CommonDir: "/c"}
	calls, release := stubResolve(t, func(string) (Dirs, error) { return want, nil })
	for i, err := range resolveConcurrently(key, 16, release) {
		if err != nil {
			t.Fatalf("goroutine %d: %v", i, err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("lookups = %d, want 1 shared by every concurrent caller", got)
	}
}

func TestResolveConcurrentFailureIsSharedNotCached(t *testing.T) {
	key := filepath.Join(t.TempDir(), "failing")
	boom := errors.New("boom")
	calls, release := stubResolve(t, func(string) (Dirs, error) { return Dirs{}, boom })
	for i, err := range resolveConcurrently(key, 8, release) {
		if !errors.Is(err, boom) {
			t.Fatalf("goroutine %d: %v, want the shared failure", i, err)
		}
	}
	before := calls.Load()
	if _, err := Resolve(key); !errors.Is(err, boom) {
		t.Fatalf("next Resolve = %v, want a fresh failure", err)
	}
	if calls.Load() != before+1 {
		t.Fatalf("lookups %d -> %d: a failure was cached", before, calls.Load())
	}
}

// TestResolveFollowsASymlinkIntoARepository: a link outside any repository
// that points into one has no `.git` above its lexical path, only above its
// evaluated one; it must still reach git and resolve. So must a directory
// several levels inside a repository.
func TestResolveFollowsASymlinkIntoARepository(t *testing.T) {
	repo := newRepo(t)
	deep := filepath.Join(repo, "a", "b", "c")
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(deep, link); err != nil {
		t.Fatal(err)
	}
	want := evalDir(t, filepath.Join(repo, ".git"))
	for _, dir := range []string{link, deep} {
		d, err := Resolve(dir)
		if err != nil {
			t.Fatalf("Resolve(%s): %v", dir, err)
		}
		if d.GitDir != want || d.CommonDir != want {
			t.Fatalf("Resolve(%s) = %+v, want both %s", dir, d, want)
		}
	}
}

func TestParseDirs(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		want      Dirs
		ok        bool
	}{
		{"two lines", "/g\n/c\n", Dirs{GitDir: "/g", CommonDir: "/c"}, true},
		{"uncleaned", "/g/./x/..\n/c//\n", Dirs{GitDir: "/g", CommonDir: "/c"}, true},
		{"one line", "/g\n", Dirs{}, false},
		{"three lines", "/g\n/c\n/t\n", Dirs{}, false},
		{"relative", "g\n/c\n", Dirs{}, false},
		{"blank line", "/g\n \n", Dirs{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseDirs(tc.out)
			if (err == nil) != tc.ok || got != tc.want {
				t.Fatalf("parseDirs(%q) = %+v, %v; want %+v, ok=%v", tc.out, got, err, tc.want, tc.ok)
			}
		})
	}
}

func TestWithoutLocationEnv(t *testing.T) {
	got := withoutLocationEnv([]string{"PATH=/bin", "GIT_DIR=/x", "GIT_WORK_TREE=/y", "GIT_DIRX=keep"})
	if len(got) != 2 || got[0] != "PATH=/bin" || got[1] != "GIT_DIRX=keep" {
		t.Fatalf("withoutLocationEnv = %v", got)
	}
}
