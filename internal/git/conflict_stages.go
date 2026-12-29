package git

import (
	"fmt"
	"strings"
)

// The index stages git gives the versions of a conflicted path when the base is
// merged into a branch.
const (
	StageAncestor = 1
	StageBranch   = 2
	StageBase     = 3
)

// ConflictStages records, by index stage, which versions of a conflicted path
// git has.
type ConflictStages [StageBase + 1]bool

// BothSides reports whether the branch and the base both still have the path.
// The common ancestor is not needed: a file both sides added has two versions
// to union.
func (s ConflictStages) BothSides() bool {
	return s[StageBranch] && s[StageBase]
}

// ParseConflictEntries reads the "<mode> <object> <stage>\t<path>" entries that
// `git merge-tree -z` and `git ls-files -u -z` print into the conflicted paths,
// once each in git's order, and the stages of each.
func ParseConflictEntries(entries []string) ([]string, map[string]ConflictStages, error) {
	var paths []string
	stages := map[string]ConflictStages{}
	for _, entry := range entries {
		info, path, ok := strings.Cut(entry, "\t")
		meta := strings.Split(info, " ")
		if !ok || path == "" || len(meta) != 3 || len(meta[2]) != 1 {
			return nil, nil, fmt.Errorf("unexpected conflict entry %q", entry)
		}
		stage := int(meta[2][0]) - '0'
		if stage < StageAncestor || stage > StageBase {
			return nil, nil, fmt.Errorf("unexpected conflict entry %q", entry)
		}
		s, seen := stages[path]
		if !seen {
			paths = append(paths, path)
		}
		s[stage] = true
		stages[path] = s
	}
	return paths, stages, nil
}
