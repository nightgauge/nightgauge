// Package gitstate memoizes read-only git queries the orchestrator repeats
// after every stage against an unchanged workspace (#4192).
//
// A query's answer is cached under a fingerprint of the repository state it
// reads, computed from files alone (no git process): HEAD, the ref HEAD points
// to, the index, packed-refs, the repository config, the loose refs a
// caller names, and any further files the caller names. Contents are hashed,
// never mtimes, so a rewrite within one timestamp tick cannot alias.
//
// Correctness comes before hit rate. Any doubt about the fingerprint (no
// repository, a reftable refs backend, an unreadable file, a GIT_* location
// variable redirecting git) is an error, and callers then run git exactly as
// they would without the memo. Failed queries are never cached.
package gitstate

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/nightgauge/nightgauge/internal/gitdirs"
)

// Inputs names the state a query reads beyond HEAD, the index, packed-refs
// and the config, which every fingerprint covers.
type Inputs struct {
	// Refs are short ref names as a git command line spells them
	// ("origin/main", "main"). Every loose file git's DWIM rules could
	// resolve each name to is hashed.
	Refs []string
	// WorktreeFiles are paths relative to the queried directory whose
	// content and mode are hashed (a protected file, a .gitignore).
	WorktreeFiles []string
	// CommonFiles are paths relative to the common git dir whose content is
	// hashed (logs/refs/stash, info/exclude).
	CommonFiles []string
}

// ErrUnsupported reports repository state the fingerprint cannot describe.
var ErrUnsupported = errors.New("gitstate: repository state not fingerprintable")

// locationEnv redirect which repository git reads; with any of them set the
// fingerprint could describe a different repository than the query.
var locationEnv = []string{
	"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
}

// refDWIM is git's rev-parse resolution order for a short ref name.
var refDWIM = []string{
	"%s", "refs/%s", "refs/tags/%s", "refs/heads/%s", "refs/remotes/%s", "refs/remotes/%s/HEAD",
}

// Fingerprint returns a digest of the repository state dir's git queries read.
// It spawns no git process beyond gitdirs.Resolve, which is cached per path.
func Fingerprint(dir string, in Inputs) (string, error) {
	for _, k := range locationEnv {
		if os.Getenv(k) != "" {
			return "", fmt.Errorf("%w: %s is set", ErrUnsupported, k)
		}
	}
	dirs, err := gitdirs.Resolve(dir)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(dirs.CommonDir, "reftable")); err == nil {
		return "", fmt.Errorf("%w: reftable refs backend", ErrUnsupported)
	}
	h := sha256.New()
	add := func(label, path string) error { return hashFile(h, label, path) }

	head, err := os.ReadFile(filepath.Join(dirs.GitDir, "HEAD"))
	if err != nil {
		return "", err
	}
	writeRecord(h, "HEAD", head)
	if target, ok := strings.CutPrefix(strings.TrimSpace(string(head)), "ref: "); ok {
		if err := add("head-ref", refPath(dirs, target)); err != nil {
			return "", err
		}
	}
	// The whole index, not its trailer: with index.skipHash (implied by
	// feature.manyFiles) the trailer is all zeros on every write.
	if err := add("index", filepath.Join(dirs.GitDir, "index")); err != nil {
		return "", err
	}
	for _, p := range []string{
		filepath.Join(dirs.CommonDir, "packed-refs"),
		filepath.Join(dirs.CommonDir, "config"),
		filepath.Join(dirs.GitDir, "config.worktree"),
	} {
		if err := add("file", p); err != nil {
			return "", err
		}
	}
	for _, name := range in.Refs {
		for _, pattern := range refDWIM {
			if err := add("ref", refPath(dirs, fmt.Sprintf(pattern, name))); err != nil {
				return "", err
			}
		}
	}
	for _, rel := range in.CommonFiles {
		if err := add("common", filepath.Join(dirs.CommonDir, rel)); err != nil {
			return "", err
		}
	}
	for _, rel := range in.WorktreeFiles {
		if err := hashWorktreeFile(h, filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// refPath locates a loose ref: per-worktree refs (HEAD-like names,
// refs/bisect, refs/worktree, refs/rewritten) live in the git dir, the rest in
// the common dir.
func refPath(d gitdirs.Dirs, ref string) string {
	if !strings.HasPrefix(ref, "refs/") ||
		strings.HasPrefix(ref, "refs/bisect/") ||
		strings.HasPrefix(ref, "refs/worktree/") ||
		strings.HasPrefix(ref, "refs/rewritten/") {
		return filepath.Join(d.GitDir, filepath.FromSlash(ref))
	}
	return filepath.Join(d.CommonDir, filepath.FromSlash(ref))
}

func writeRecord(h io.Writer, label string, content []byte) {
	fmt.Fprintf(h, "%s\x00%d\x00", label, len(content))
	_, _ = h.Write(content)
}

// hashFile hashes a file's content; a missing file (or a directory where a
// loose ref could be, or a file where a parent directory could be) hashes as
// absent, any other read error fails.
func hashFile(h io.Writer, label, path string) error {
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		writeRecord(h, label+":"+path, b)
	case errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || isDir(path):
		writeRecord(h, label+":absent:"+path, nil)
	default:
		return err
	}
	return nil
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// hashWorktreeFile hashes a working-tree path's mode and content (a symlink's
// target, not what it points to), or its absence.
func hashWorktreeFile(h io.Writer, path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		writeRecord(h, "wt:absent:"+path, nil)
		return nil
	}
	if err != nil {
		return err
	}
	label := fmt.Sprintf("wt:%o:%s", info.Mode(), path)
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(path)
		if err != nil {
			return err
		}
		writeRecord(h, label, []byte(target))
	case info.IsDir():
		writeRecord(h, label, nil)
	default:
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		writeRecord(h, label, b)
	}
	return nil
}

type entry struct {
	fp  string
	val any
}

type call struct {
	done chan struct{}
	val  any
	err  error
}

var (
	mu       sync.Mutex
	memo     = map[string]entry{}
	inflight = map[string]*call{}
)

// Do returns run's result for (kind, dir) at fingerprint fp, running it at
// most once per fingerprint. One entry is kept per (kind, absolute dir): a new
// fingerprint replaces the old one, so memory stays bounded in a long-lived
// process. Concurrent misses for one key share a single run. Errors are never
// cached. clone copies a value so no caller can mutate the cached one; nil
// means the value is immutable.
func Do[T any](kind, dir, fp string, run func() (T, error), clone func(T) T) (T, error) {
	if clone == nil {
		clone = func(v T) T { return v }
	}
	abs := dir
	if a, err := filepath.Abs(dir); err == nil {
		abs = a
	}
	var zero T
	key := fmt.Sprintf("%s\x00%T\x00%s", kind, zero, filepath.Clean(abs))
	callKey := key + "\x00" + fp

	mu.Lock()
	if e, ok := memo[key]; ok && e.fp == fp {
		mu.Unlock()
		return clone(e.val.(T)), nil
	}
	if c, ok := inflight[callKey]; ok {
		mu.Unlock()
		<-c.done
		if c.err != nil {
			return zero, c.err
		}
		return clone(c.val.(T)), nil
	}
	c := &call{done: make(chan struct{})}
	inflight[callKey] = c
	mu.Unlock()

	finished := false
	defer func() {
		if !finished {
			// run panicked: release the waiters with an error, cache nothing.
			c.err = fmt.Errorf("gitstate: %s query panicked", kind)
			mu.Lock()
			delete(inflight, callKey)
			mu.Unlock()
			close(c.done)
		}
	}()
	v, err := run()
	finished = true
	c.val, c.err = v, err

	mu.Lock()
	delete(inflight, callKey)
	if err == nil {
		memo[key] = entry{fp: fp, val: v}
	}
	mu.Unlock()
	close(c.done)
	if err != nil {
		return v, err
	}
	return clone(v), nil
}

// Cached runs run through Do when dir's fingerprint can be computed, and
// directly (uncached) when it cannot.
func Cached[T any](kind, dir string, in Inputs, run func() (T, error), clone func(T) T) (T, error) {
	fp, err := Fingerprint(dir, in)
	if err != nil {
		return run()
	}
	return Do(kind, dir, fp, run, clone)
}

// CloneSlice copies a slice of values, keeping nil as nil.
func CloneSlice[E any](s []E) []E {
	if s == nil {
		return nil
	}
	return append([]E(nil), s...)
}
