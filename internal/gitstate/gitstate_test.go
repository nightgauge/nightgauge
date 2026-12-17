package gitstate

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

var testInputs = Inputs{
	Refs:          []string{"origin/main", "main"},
	WorktreeFiles: []string{"guarded.txt"},
	CommonFiles:   []string{"logs/refs/stash"},
}

func repo(t *testing.T) string {
	t.Helper()
	clone, _ := gittest.ClonedRepo(t)
	if err := os.WriteFile(filepath.Join(clone, "guarded.txt"), []byte("aaaa"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, clone, "add", "guarded.txt")
	gittest.Run(t, clone, "commit", "-q", "-m", "guarded")
	return clone
}

func fp(t *testing.T, dir string) string {
	t.Helper()
	f, err := Fingerprint(dir, testInputs)
	if err != nil {
		t.Fatalf("Fingerprint: %v", err)
	}
	return f
}

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFingerprintStableOnUnchangedState(t *testing.T) {
	dir := repo(t)
	if a, b := fp(t, dir), fp(t, dir); a != b {
		t.Fatalf("fingerprint moved on unchanged state: %s vs %s", a, b)
	}
}

func TestFingerprintMovesOnEveryInput(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, dir string)
	}{
		{"commit", func(t *testing.T, dir string) {
			write(t, dir, "new.txt", "x")
			gittest.Run(t, dir, "add", "new.txt")
			gittest.Run(t, dir, "commit", "-q", "-m", "new")
		}},
		{"staged edit", func(t *testing.T, dir string) {
			write(t, dir, "other.txt", "x")
			gittest.Run(t, dir, "add", "other.txt")
		}},
		{"base ref update", func(t *testing.T, dir string) {
			gittest.Run(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
		}},
		{"packed-refs rewrite", func(t *testing.T, dir string) {
			gittest.Run(t, dir, "pack-refs", "--all")
		}},
		{"same-size worktree edit", func(t *testing.T, dir string) {
			write(t, dir, "guarded.txt", "bbbb")
		}},
		{"worktree delete", func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "guarded.txt")); err != nil {
				t.Fatal(err)
			}
		}},
		{"stash push", func(t *testing.T, dir string) {
			write(t, dir, "guarded.txt", "cc")
			gittest.Run(t, dir, "stash", "push", "-q")
		}},
		{"branch switch", func(t *testing.T, dir string) {
			gittest.Run(t, dir, "checkout", "-q", "-b", "other")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := repo(t)
			before := fp(t, dir)
			tc.mutate(t, dir)
			if after := fp(t, dir); after == before {
				t.Fatalf("fingerprint did not move after %s", tc.name)
			}
		})
	}
}

func TestFingerprintMovesOnStashDrop(t *testing.T) {
	dir := repo(t)
	write(t, dir, "guarded.txt", "cc")
	gittest.Run(t, dir, "stash", "push", "-q")
	before := fp(t, dir)
	gittest.Run(t, dir, "stash", "drop", "-q")
	if fp(t, dir) == before {
		t.Fatal("fingerprint did not move after stash drop")
	}
}

func TestFingerprintRefusesUnsupportedState(t *testing.T) {
	if _, err := Fingerprint(t.TempDir(), Inputs{}); err == nil {
		t.Fatal("non-repository fingerprinted")
	}
	dir := repo(t)
	t.Run("reftable", func(t *testing.T) {
		if err := os.Mkdir(filepath.Join(dir, ".git", "reftable"), 0o755); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(filepath.Join(dir, ".git", "reftable"))
		if _, err := Fingerprint(dir, Inputs{}); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("reftable: err = %v, want ErrUnsupported", err)
		}
	})
	t.Run("GIT_DIR", func(t *testing.T) {
		t.Setenv("GIT_DIR", filepath.Join(dir, ".git"))
		if _, err := Fingerprint(dir, Inputs{}); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("GIT_DIR: err = %v, want ErrUnsupported", err)
		}
	})
}

func TestCachedRunsOncePerStateAndNeverCachesFailure(t *testing.T) {
	dir := repo(t)
	runs := 0
	run := func() ([]string, error) { runs++; return []string{"a"}, nil }
	for i := 0; i < 3; i++ {
		got, err := Cached("test.once", dir, testInputs, run, CloneSlice[string])
		if err != nil || len(got) != 1 {
			t.Fatalf("Cached = %v, %v", got, err)
		}
		got[0] = "mutated"
	}
	if runs != 1 {
		t.Fatalf("runs = %d on unchanged state, want 1", runs)
	}
	if got, _ := Cached("test.once", dir, testInputs, run, CloneSlice[string]); got[0] != "a" {
		t.Fatalf("caller mutation reached the cache: %v", got)
	}
	write(t, dir, "guarded.txt", "zzzz")
	if _, _ = Cached("test.once", dir, testInputs, run, CloneSlice[string]); runs != 2 {
		t.Fatalf("runs = %d after a state change, want 2", runs)
	}

	fails := 0
	failing := func() ([]string, error) { fails++; return nil, errors.New("boom") }
	for i := 0; i < 2; i++ {
		if _, err := Cached("test.fail", dir, testInputs, failing, CloneSlice[string]); err == nil {
			t.Fatal("error swallowed")
		}
	}
	if fails != 2 {
		t.Fatalf("failure cached: runs = %d, want 2", fails)
	}

	plain := t.TempDir()
	bypass := 0
	for i := 0; i < 2; i++ {
		_, _ = Cached("test.bypass", plain, testInputs, func() (int, error) { bypass++; return 0, nil }, nil)
	}
	if bypass != 2 {
		t.Fatalf("unfingerprintable dir cached: runs = %d, want 2", bypass)
	}
}

func TestDoConcurrentMissesShareOneRun(t *testing.T) {
	dir := t.TempDir()
	var runs atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	run := func() (int, error) {
		if runs.Add(1) == 1 {
			close(started)
		}
		<-release
		return 7, nil
	}
	var wg sync.WaitGroup
	call := func() {
		defer wg.Done()
		if v, err := Do("test.concurrent", dir, "fp", run, nil); err != nil || v != 7 {
			t.Errorf("Do = %d, %v", v, err)
		}
	}
	wg.Add(1)
	go call()
	<-started
	for i := 0; i < 7; i++ {
		wg.Add(1)
		go call()
	}
	// The first run is still held, so no caller can be served from the memo:
	// a second run here would mean the in-flight call was not shared.
	time.Sleep(50 * time.Millisecond)
	if n := runs.Load(); n != 1 {
		t.Fatalf("runs = %d while the first is in flight, want 1", n)
	}
	close(release)
	wg.Wait()
	if n := runs.Load(); n != 1 {
		t.Fatalf("runs = %d, want 1", n)
	}
}

func TestDoSharesAnErrorWithoutCachingIt(t *testing.T) {
	dir := t.TempDir()
	started := make(chan struct{})
	release := make(chan struct{})
	var runs atomic.Int32
	failing := func() (int, error) {
		if runs.Add(1) == 1 {
			close(started)
		}
		<-release
		return 0, errors.New("boom")
	}
	errs := make(chan error, 2)
	go func() { _, err := Do("test.err", dir, "fp", failing, nil); errs <- err }()
	<-started
	go func() { _, err := Do("test.err", dir, "fp", failing, nil); errs <- err }()
	time.Sleep(50 * time.Millisecond)
	close(release)
	for i := 0; i < 2; i++ {
		if err := <-errs; err == nil {
			t.Fatal("a caller did not receive the shared error")
		}
	}
	if n := runs.Load(); n != 1 {
		t.Fatalf("runs = %d for concurrent failing callers, want 1", n)
	}
	if _, err := Do("test.err", dir, "fp", func() (int, error) { return 1, nil }, nil); err != nil {
		t.Fatalf("failure was cached: %v", err)
	}
}

func TestDoReleasesWaitersWhenRunPanics(t *testing.T) {
	dir := t.TempDir()
	func() {
		defer func() { _ = recover() }()
		_, _ = Do("test.panic", dir, "fp", func() (int, error) { panic("boom") }, nil)
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if v, err := Do("test.panic", dir, "fp", func() (int, error) { return 3, nil }, nil); err != nil || v != 3 {
			t.Errorf("after panic: Do = %d, %v", v, err)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a panicked run left its key in flight")
	}
}

// The pipeline runs in linked worktrees, where HEAD and the index live in the
// worktree's git dir and branches in the common dir.
func TestFingerprintMovesInALinkedWorktree(t *testing.T) {
	main := repo(t)
	wt := filepath.Join(t.TempDir(), "wt")
	gittest.Run(t, main, "worktree", "add", "-q", "-b", "feat", wt)
	steps := []struct {
		name   string
		mutate func()
	}{
		{"staged edit", func() { write(t, wt, "s.txt", "x"); gittest.Run(t, wt, "add", "s.txt") }},
		{"commit", func() { gittest.Run(t, wt, "commit", "-q", "-m", "s") }},
		{"stash push", func() { write(t, wt, "guarded.txt", "dd"); gittest.Run(t, wt, "stash", "push", "-q") }},
		{"stash drop", func() { gittest.Run(t, wt, "stash", "drop", "-q") }},
		{"base ref update", func() { gittest.Run(t, main, "update-ref", "refs/remotes/origin/main", "feat") }},
	}
	for _, s := range steps {
		before := fp(t, wt)
		s.mutate()
		if fp(t, wt) == before {
			t.Fatalf("linked worktree: fingerprint did not move after %s", s.name)
		}
	}
}
