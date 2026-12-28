package stages

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	gitpkg "github.com/nightgauge/nightgauge/internal/git"
)

const (
	// mergeTreeConflictExit is `git merge-tree --write-tree` on a conflict.
	mergeTreeConflictExit = 1
	// gitUsageExit is git refusing its arguments, as before 2.38.
	gitUsageExit = 129
)

// The index stages git gives the versions of a conflicted path.
const (
	stageAncestor = 1
	stageBranch   = 2
	stageBase     = 3
)

// detachedMerge is a merge of the base computed without touching the worktree
// or its index (#4345).
type detachedMerge struct {
	// commit is the merge commit, or "" when the run has to stop.
	commit string
	// conflicts names the conflicted paths. With a commit they are the
	// CHANGELOGs that were resolved.
	conflicts []string
	// reason says why a CHANGELOG could not be resolved (such as a deletion on
	// one side), why the base was refused, or that the conflict names no path.
	reason string
}

// mergeDetached merges remote into HEAD as a commit no ref points to yet. The
// caller fast-forwards onto it. `git merge` would open the merge in the
// worktree, and aborting it needs the index lock that may be what stopped it,
// so a held lock could leave the merge in progress. Here MERGE_HEAD is never
// written and the worktree's index lock is never taken.
//
// Conflicts confined to CHANGELOG.md files are resolved as a union, provided
// both sides still have the file: one deleted on one side and changed on the
// other is stopped with a reason, as either choice would lose work (#4374). An
// error means the merge could not be computed, not that it conflicts.
func mergeDetached(ctx context.Context, workdir, remote, msg string) (detachedMerge, error) {
	// Resolved once: a concurrent fetch may move remote between commands.
	head, err := gitOutput(ctx, workdir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return detachedMerge{}, fmt.Errorf("resolve HEAD: %w", err)
	}
	base, err := gitOutput(ctx, workdir, "rev-parse", "--verify", remote+"^{commit}")
	if err != nil {
		return detachedMerge{}, fmt.Errorf("resolve %s: %w", remote, err)
	}

	// `git merge` checks the base's signature under this setting, and refuses
	// an untrusted key unless gpg.minTrustLevel says otherwise. verify-commit
	// accepts one, so it is given that default.
	if gitConfigTrue(ctx, workdir, "merge.verifySignatures") {
		args := []string{"verify-commit", base}
		if _, err := gitOutput(ctx, workdir, "config", "gpg.minTrustLevel"); err != nil {
			args = append([]string{"-c", "gpg.minTrustLevel=marginal"}, args...)
		}
		if _, err := gitPlumbing(ctx, workdir, nil, nil, args...); ctx.Err() != nil {
			return detachedMerge{}, ctx.Err()
		} else if err != nil {
			return detachedMerge{reason: fmt.Sprintf("%s has no valid signature: %v", remote, err)}, nil
		}
	}

	out, err := gitPlumbing(ctx, workdir, nil, nil,
		"merge-tree", "--write-tree", "-z", "--no-messages", head, base)
	if ctx.Err() != nil {
		return detachedMerge{}, ctx.Err()
	}
	if exitedWith(err, gitUsageExit) {
		return detachedMerge{}, fmt.Errorf("compute the merge of %s (needs git 2.38 or later): %w", remote, err)
	}
	// On a conflict it still prints a tree, then the conflicted entries.
	conflicted := exitedWith(err, mergeTreeConflictExit)
	if err != nil && !conflicted {
		return detachedMerge{}, fmt.Errorf("compute the merge of %s: %w", remote, err)
	}
	fields := strings.Split(strings.TrimRight(string(out), "\x00\n"), "\x00")
	tree := fields[0]
	if tree == "" || (!conflicted && len(fields) > 1) {
		return detachedMerge{}, fmt.Errorf("compute the merge of %s: unexpected merge-tree output %q", remote, out)
	}

	var m detachedMerge
	if conflicted {
		var stages map[string]conflictStages
		if m.conflicts, stages, err = parseConflictEntries(fields[1:]); err != nil {
			return detachedMerge{}, fmt.Errorf("compute the merge of %s: %w", remote, err)
		}
		if len(m.conflicts) == 0 {
			m.reason = "git reports a conflict in no particular file, such as a directory renamed two ways"
			return m, nil
		}
		for _, p := range m.conflicts {
			if filepath.Base(p) != "CHANGELOG.md" {
				return m, nil
			}
		}
		// The merged tree holds the surviving version without markers, so its
		// content alone would look resolved.
		for _, p := range m.conflicts {
			if m.reason = stages[p].missingSide(p, remote); m.reason != "" {
				return m, nil
			}
		}
		resolved := map[string][]byte{}
		for _, p := range m.conflicts {
			content, err := gitPlumbing(ctx, workdir, nil, nil, "cat-file", "blob", tree+":"+p)
			if err == nil {
				content, err = gitpkg.ResolveChangelogUnion(content)
			}
			if ctx.Err() != nil {
				return detachedMerge{}, ctx.Err()
			}
			if err != nil {
				m.reason = fmt.Sprintf("%s: %v", p, err)
				return m, nil
			}
			resolved[p] = content
		}
		if tree, err = replaceBlobs(ctx, workdir, tree, resolved); err != nil {
			return detachedMerge{}, fmt.Errorf("write the resolved changelogs: %w", err)
		}
	}

	args := []string{"commit-tree", tree, "-p", head, "-p", base, "-m", msg}
	// commit-tree ignores commit.gpgsign, which `git merge` honours.
	if gitConfigTrue(ctx, workdir, "commit.gpgsign") {
		args = append(args, "-S")
	}
	commit, err := gitPlumbing(ctx, workdir, nil, nil, args...)
	if err != nil {
		return detachedMerge{}, fmt.Errorf("commit the merge of %s: %w", remote, err)
	}
	m.commit = strings.TrimSpace(string(commit))
	return m, nil
}

// conflictStages records, by index stage, which versions of a conflicted path
// git has.
type conflictStages [stageBase + 1]bool

// missingSide says which side lacks path, or "" when both have it. The common
// ancestor is not needed: a file both sides added has two versions to union.
func (s conflictStages) missingSide(path, remote string) string {
	switch {
	case s[stageBranch] && s[stageBase]:
		return ""
	case s[stageAncestor] && s[stageBranch]:
		return fmt.Sprintf("%s: deleted on one side (%s) and changed on the other", path, remote)
	case s[stageAncestor] && s[stageBase]:
		return path + ": deleted on one side (the issue branch) and changed on the other"
	default: // a rename conflict
		return path + ": only one side of the merge has this file, or neither"
	}
}

// parseConflictEntries reads merge-tree's "<mode> <object> <stage>\t<path>"
// entries into the conflicted paths, once each in git's order, and the stages
// of each.
func parseConflictEntries(entries []string) ([]string, map[string]conflictStages, error) {
	var paths []string
	stages := map[string]conflictStages{}
	for _, entry := range entries {
		info, path, ok := strings.Cut(entry, "\t")
		meta := strings.Split(info, " ")
		if !ok || path == "" || len(meta) != 3 || len(meta[2]) != 1 || meta[2] < "1" || meta[2] > "3" {
			return nil, nil, fmt.Errorf("unexpected merge-tree entry %q", entry)
		}
		s, seen := stages[path]
		if !seen {
			paths = append(paths, path)
		}
		s[meta[2][0]-'0'] = true
		stages[path] = s
	}
	return paths, stages, nil
}

// replaceBlobs returns tree with the content of the given paths replaced and
// their modes kept. It works in a temporary index, not the worktree's.
func replaceBlobs(ctx context.Context, workdir, tree string, contents map[string][]byte) (string, error) {
	dir, err := os.MkdirTemp("", "nightgauge-merge-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}

	if _, err := gitPlumbing(ctx, workdir, env, nil, "read-tree", tree); err != nil {
		return "", err
	}
	for path, content := range contents {
		entry, err := gitPlumbing(ctx, workdir, nil, nil, "ls-tree", "--full-tree", "-z", tree, "--", path)
		if err != nil {
			return "", err
		}
		mode, _, ok := strings.Cut(string(entry), " ")
		if !ok {
			return "", fmt.Errorf("%s is not in the merged tree", path)
		}
		blob, err := gitPlumbing(ctx, workdir, nil, content, "hash-object", "-w", "--stdin")
		if err != nil {
			return "", err
		}
		info := mode + "," + strings.TrimSpace(string(blob)) + "," + path
		if _, err := gitPlumbing(ctx, workdir, env, nil, "update-index", "--cacheinfo", info); err != nil {
			return "", err
		}
	}
	out, err := gitPlumbing(ctx, workdir, env, nil, "write-tree")
	return strings.TrimSpace(string(out)), err
}

// exitedWith reports whether err is a command that ended with exit code code.
func exitedWith(err error, code int) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == code
}

func gitConfigTrue(ctx context.Context, workdir, key string) bool {
	v, err := gitOutput(ctx, workdir, "config", "--type=bool", key)
	return err == nil && v == "true"
}

// gitPlumbing runs git with extra environment and stdin and returns its stdout
// untrimmed. An error carries the first line of stderr.
func gitPlumbing(ctx context.Context, workdir string, env []string, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = workdir
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = bytes.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		name := args[0]
		if name == "-c" && len(args) > 2 { // a setting, then the command
			name = args[2]
		}
		if line := firstLine(stderr.String()); line != "" {
			return out, fmt.Errorf("git %s: %w: %s", name, err, line)
		}
		return out, fmt.Errorf("git %s: %w", name, err)
	}
	return out, nil
}
