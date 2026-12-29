package git

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/nightgauge/nightgauge/internal/scan"
)

// errCommitRefused marks a commit that commitAll refused because of the secret
// scan.
var errCommitRefused = errors.New("refusing to commit")

// refuseStagedSecrets returns an error when the staged changes hold a secret or
// could not be scanned, so commitAll never publishes one (#4434). A missing
// gitleaks is logged, not refused: gitleaks is optional on user machines, and
// pr-create's knowledge commit treats it the same way.
func (s *Service) refuseStagedSecrets(ctx context.Context) error {
	n, err := s.scanStaged(ctx)
	switch {
	case errors.Is(err, scan.ErrGitleaksUnavailable):
		log.Printf("git: committing %s without a secret scan: %v", s.repoPath, err)
		return nil
	case err != nil:
		return fmt.Errorf("%w: the secret scan of the staged changes could not run: %w", errCommitRefused, err)
	case n > 0:
		// The finding text stays out of the error: it can hold the secret.
		return fmt.Errorf("%w: gitleaks reports at least %d finding(s) in the staged changes; "+
			"run `gitleaks git --staged --redact --verbose` in %s to see them (it misses files that "+
			".gitattributes marks -diff or binary, so check those by hand), then remove the secret "+
			"or add a false positive to .gitleaksignore", errCommitRefused, n, s.repoPath)
	}
	return nil
}

// scanStaged runs the shared gitleaks invocation over the staged changes and
// returns the finding count, a lower bound (scan.GitleaksFindings).
//
// The invocation reads commits, so it is given one that never enters the
// repository: a commit of the staged tree on top of HEAD, written to a temporary
// object directory that borrows the repository's objects. `gitleaks git
// --staged` is not used because it honours attributes such as `-diff`, with
// which a tree could hide its own secret (#3828).
func (s *Service) scanStaged(ctx context.Context) (int, error) {
	object := func(env []string, args ...string) (string, error) {
		out, err := s.gitOutputEnv(ctx, env, args...)
		return strings.TrimSpace(out), err
	}
	tree, err := object(nil, "write-tree")
	if err != nil {
		return 0, err
	}
	objects, err := object(nil, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return 0, err
	}
	scratch, err := os.MkdirTemp("", "nightgauge-staged-scan-")
	if err != nil {
		return 0, fmt.Errorf("create scratch object directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	// An alternates file, not GIT_ALTERNATE_OBJECT_DIRECTORIES: that variable
	// is a path list, which a separator in the repository path would split.
	if err := os.MkdirAll(filepath.Join(scratch, "info"), 0o700); err != nil {
		return 0, fmt.Errorf("create scratch object directory: %w", err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "info", "alternates"), []byte(objects+"\n"), 0o600); err != nil {
		return 0, fmt.Errorf("write scratch alternates: %w", err)
	}
	// The scratch commit is never kept, so its identity is a placeholder; git
	// refuses to write a commit without one.
	env := []string{
		"GIT_OBJECT_DIRECTORY=" + scratch,
		"GIT_AUTHOR_NAME=nightgauge", "GIT_AUTHOR_EMAIL=nightgauge@localhost",
		"GIT_COMMITTER_NAME=nightgauge", "GIT_COMMITTER_EMAIL=nightgauge@localhost",
	}

	parent, err := object(nil, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil {
		// Only an unborn branch has no HEAD commit; it still has a symbolic
		// HEAD. Its stand-in parent is an empty commit, because log.showRoot
		// can hide the patch of a commit without a parent.
		if _, symErr := object(nil, "symbolic-ref", "--quiet", "HEAD"); symErr != nil {
			return 0, err
		}
		empty, err := object(env, "hash-object", "-w", "-t", "tree", "--stdin")
		if err != nil {
			return 0, err
		}
		if parent, err = object(env, "commit-tree", empty, "-m", "scan base"); err != nil {
			return 0, err
		}
	}
	commit, err := object(env, "commit-tree", tree, "-p", parent, "-m", "scan")
	if err != nil {
		return 0, err
	}
	return scan.RunGitleaks(ctx, s.repoPath, parent+".."+commit, env)
}
