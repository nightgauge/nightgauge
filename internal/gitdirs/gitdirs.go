// Package gitdirs resolves the git directories of a path with one git
// process, cached per absolute path for the life of the process (#4107).
//
// Before it existed, layout.GitDir, layout.GitCommonDir, gitworktree's lock
// key and the scheduler's recovery-commit refusal each spawned their own
// `git rev-parse` for the same paths, with three separate caches or none.
// The package imports only the standard library so every one of them can
// depend on it.
package gitdirs

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// Dirs is a path's git directories: absolute, cleaned and symlink-evaluated.
type Dirs struct {
	// GitDir is `--absolute-git-dir`: the common dir for a main checkout,
	// <common>/worktrees/<name> for a linked worktree.
	GitDir string
	// CommonDir is `--git-common-dir`, shared by every worktree of a clone.
	CommonDir string
}

type call struct {
	done chan struct{}
	d    Dirs
	err  error
}

var (
	mu       sync.Mutex
	cache    = map[string]Dirs{}
	inflight = map[string]*call{}
)

// Resolve answers both directories of the repository dir is in with one
// `git rev-parse --path-format=absolute --absolute-git-dir --git-common-dir`,
// run with the inherited GIT_* location variables cleared: a GIT_DIR set by a
// hook would otherwise answer for a different repository.
//
// Successes are cached by the absolute, cleaned spelling of dir; a directory
// does not change which repository it belongs to. Failures are never cached,
// so a path that becomes a repository later resolves on the next call.
// Concurrent misses for one path share a single git process.
//
// A failure to run git wraps the exec error, so callers can tell "git ran and
// refused" (*exec.ExitError) from "git could not run". A directory with no
// repository candidate above it fails with ErrNotRepository and spawns nothing.
func Resolve(dir string) (Dirs, error) {
	key := dir
	if abs, err := filepath.Abs(dir); err == nil {
		key = abs
	}
	key = filepath.Clean(key)

	mu.Lock()
	if d, ok := cache[key]; ok {
		mu.Unlock()
		return d, nil
	}
	if c, ok := inflight[key]; ok {
		mu.Unlock()
		<-c.done
		return c.d, c.err
	}
	c := &call{done: make(chan struct{})}
	inflight[key] = c
	mu.Unlock()

	c.d, c.err = resolveFn(key)

	mu.Lock()
	delete(inflight, key)
	if c.err == nil {
		cache[key] = c.d
	}
	mu.Unlock()
	close(c.done)
	return c.d, c.err
}

// ErrNotRepository reports a directory git would refuse as outside any
// repository: neither it nor any ancestor holds a `.git` entry or a `HEAD`.
// It stands in for git's own exit 128 on that path, without the process.
var ErrNotRepository = errors.New("not a git repository")

// revParseArgs asks for the git dir, then the common dir: parseDirs reads the
// answer in that order, one line each.
var revParseArgs = []string{"rev-parse", "--path-format=absolute", "--absolute-git-dir", "--git-common-dir"}

// resolveFn is the lookup Resolve runs on a cache miss; tests replace it to
// count calls.
var resolveFn = resolve

func resolve(dir string) (Dirs, error) {
	if noRepositoryAbove(dir) {
		return Dirs{}, fmt.Errorf("git %s in %s: %w", strings.Join(revParseArgs, " "), dir, ErrNotRepository)
	}
	cmd := exec.Command("git", revParseArgs...)
	cmd.Dir = dir
	cmd.Env = withoutLocationEnv(os.Environ())
	out, err := cmd.Output()
	if err != nil {
		return Dirs{}, fmt.Errorf("git %s in %s: %w", strings.Join(revParseArgs, " "), dir, err)
	}
	d, err := parseDirs(string(out))
	if err != nil {
		return Dirs{}, fmt.Errorf("git %s in %s: %w", strings.Join(revParseArgs, " "), dir, err)
	}
	return d, nil
}

// parseDirs reads revParseArgs' answer: exactly two absolute paths, the git
// dir then the common dir, each symlink-evaluated (kept as is when evaluation
// fails) and cleaned.
func parseDirs(out string) (Dirs, error) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 {
		return Dirs{}, fmt.Errorf("want a git dir and a common dir, got %q", out)
	}
	clean := func(line string) (string, error) {
		p := strings.TrimSpace(line)
		if p == "" || !filepath.IsAbs(p) {
			return "", fmt.Errorf("want absolute paths, got %q", out)
		}
		if evaluated, err := filepath.EvalSymlinks(p); err == nil {
			p = evaluated
		}
		return filepath.Clean(p), nil
	}
	gitDir, err := clean(lines[0])
	if err != nil {
		return Dirs{}, err
	}
	commonDir, err := clean(lines[1])
	if err != nil {
		return Dirs{}, err
	}
	return Dirs{GitDir: gitDir, CommonDir: commonDir}, nil
}

// discoveryMarkers are the entries git's repository discovery looks for in
// each directory it walks: a `.git` (directory or gitfile), or a `HEAD` that
// makes the directory itself a git dir.
var discoveryMarkers = []string{".git", "HEAD"}

// noRepositoryAbove reports whether git's repository discovery must fail from
// dir: dir is an existing directory, and neither it nor any ancestor, on its
// lexical or its symlink-evaluated path, holds a `.git` entry (a repository or
// a worktree's gitfile) or a `HEAD` (dir inside a bare repository or a git
// dir). Discovery looks for nothing else once the GIT_* location variables are
// cleared, so a true answer is exactly a lookup git would refuse. Any doubt
// answers false and git decides: in the test suites most of the git-dir
// lookups that failed were for temporary directories outside any repository,
// and they are never cached (#4107).
func noRepositoryAbove(dir string) bool {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	paths := []string{dir}
	if evaluated, err := filepath.EvalSymlinks(dir); err == nil && evaluated != dir {
		paths = append(paths, evaluated)
	}
	for _, p := range paths {
		for {
			for _, name := range discoveryMarkers {
				if _, err := os.Lstat(filepath.Join(p, name)); !errors.Is(err, os.ErrNotExist) {
					return false
				}
			}
			parent := filepath.Dir(p)
			if parent == p {
				break
			}
			p = parent
		}
	}
	return true
}

// locationEnv are the variables that redirect which repository git reads.
var locationEnv = []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY"}

// withoutLocationEnv returns env without the GIT_* variables that redirect
// which repository git reads.
func withoutLocationEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		drop := false
		for _, k := range locationEnv {
			if strings.HasPrefix(kv, k+"=") {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	return out
}
