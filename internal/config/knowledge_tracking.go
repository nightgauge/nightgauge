package config

import (
	"errors"
	"os/exec"
	"strings"
)

// Paths KnowledgeTracked asks git about. Neither exists in any repository: the
// answer must come from the ignore rules alone.
const (
	managedIgnoreFile     = ".nightgauge/.gitignore"
	siblingIgnoreProbe    = ".nightgauge/nightgauge-ignore-probe"
	knowledgeIgnoreProbe  = ".nightgauge/knowledge/features/nightgauge-ignore-probe"
	checkIgnoreFieldCount = 4 // source, line, pattern, path
)

// KnowledgeTracked reports whether the checkout containing dir commits its
// knowledge base: its managed .nightgauge/.gitignore denies by default and
// `!/knowledge/` (or an equivalent rule) un-ignores the knowledge base.
//
// git answers, not a parse of the file. Two probes are needed because
// `git check-ignore` prints the same "no match" for a path a rule un-ignores
// inside an un-ignored directory and for a path no rule mentions: only a
// sibling path that the managed file ignores shows that the file is in force.
//
// It answers false, the default, for a directory outside git, for a repository
// without the managed file, and whenever git fails. It judges dir's own
// checkout: a linked worktree and its main checkout can answer differently, so
// do not pass MainCheckoutRoot when asking about a worktree.
func KnowledgeTracked(dir string) bool {
	root := gitToplevel(dir)
	if root == "" {
		return false
	}
	// --no-index: the rules decide, whether or not a path is already tracked.
	cmd := exec.Command("git", "check-ignore", "--no-index", "-v", "-n", "-z", "--stdin")
	cmd.Dir = root
	cmd.Stdin = strings.NewReader(siblingIgnoreProbe + "\x00" + knowledgeIgnoreProbe + "\x00")
	out, err := cmd.Output()
	if err != nil {
		// Exit 1 means "no path is ignored", which is an answer.
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			return false
		}
	}
	fields := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	if len(fields) != 2*checkIgnoreFieldCount {
		return false
	}
	sibling, knowledge := fields[:checkIgnoreFieldCount], fields[checkIgnoreFieldCount:]
	return sibling[0] == managedIgnoreFile && ignoredBy(sibling) && !ignoredBy(knowledge)
}

// ignoredBy reports whether one check-ignore record names a rule that ignores
// the path. An empty source is no match; a leading "!" is a negation.
func ignoredBy(record []string) bool {
	return record[0] != "" && !strings.HasPrefix(record[2], "!")
}
