package orchestrator

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"

	gitpkg "github.com/nightgauge/nightgauge/internal/git"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
)

// refreshResumedBase merges origin/<base> into a resumed run worktree (#2897).
// A seam so scheduler tests do not fetch from fixture remotes.
var refreshResumedBase = pmstages.RefreshResumedBase

// maxNamedBlockers bounds the forge reads one blocked outcome can cost.
const maxNamedBlockers = 10

// namedRefPattern matches `#N` and `owner/repo#N` references in a stage's
// outcome text.
var namedRefPattern = regexp.MustCompile(`(?:\b([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+))?#(\d+)\b`)

// refreshRunBase brings a resumed run worktree up to date with its base before
// the first stage runs (#2897), and reports how far behind it was. It returns
// a non-empty reason when the run must stop: the merge conflicts, or the
// worktree is half updated (pmstages.ErrHalfUpdated, #4345). Any other refresh
// that could not be done (offline, no branch, a held index lock) is logged and
// the run continues on the tree as it is, which is what every run did before.
func refreshRunBase(ctx context.Context, issueNumber int, workdir string) (pmstages.BaseRefresh, string) {
	res, err := refreshResumedBase(ctx, workdir, issueNumber)
	if reason := pmstages.HalfUpdatedStopReason(err); reason != "" {
		return res, reason
	}
	if err != nil {
		log.Printf("#%d: base refresh skipped: %v", issueNumber, err)
		return res, ""
	}
	log.Printf("#%d: worktree is %d commit(s) behind origin/%s — %s", issueNumber, res.Behind, res.Base, res.Outcome)
	if res.Outcome != gitpkg.BaseMergeConflict {
		return res, ""
	}
	return res, res.ConflictReason()
}

// refreshStopKind is the terminal kind of a refreshRunBase stop reason.
func refreshStopKind(reason string) string {
	if strings.HasPrefix(reason, "[environment-halt]") {
		return TerminalKindEnvironmentHalt
	}
	return TerminalKindMergeConflict
}

// closedNamedBlockers returns the references in a stage's blocked outcome
// that the forge reads CLOSED (a merged PR reads closed too), excluding the
// issue itself. An unreadable reference is treated as open: the re-check only
// ever runs on positive evidence that a blocker went away.
func closedNamedBlockers(ctx context.Context, repo string, self int, detail string) []string {
	var closed []string
	seen := map[string]bool{}
	for _, m := range namedRefPattern.FindAllStringSubmatch(detail, -1) {
		if len(seen) >= maxNamedBlockers {
			break
		}
		target, num := m[1], m[2]
		if target == "" {
			target = repo
		}
		n, err := strconv.Atoi(num)
		if err != nil || n <= 0 || target == "" || (strings.EqualFold(target, repo) && n == self) {
			continue
		}
		key := strings.ToLower(target) + "#" + num
		if seen[key] {
			continue
		}
		seen[key] = true
		out, err := reconcileExecGh(ctx, "api", fmt.Sprintf("repos/%s/issues/%d", target, n), "--jq", ".state")
		if err != nil || !strings.EqualFold(strings.TrimSpace(string(out)), "closed") {
			continue
		}
		ref := "#" + num
		if !strings.EqualFold(target, repo) {
			ref = target + ref
		}
		closed = append(closed, ref)
	}
	return closed
}

// BlockerRecheck is the answer to "does a blocked outcome stand?" (#2897).
type BlockerRecheck struct {
	// Ran reports that a closed named blocker triggered a base refresh.
	Ran bool `json:"ran"`
	// Rerun says the base advanced, so the stage runs again on it.
	Rerun bool `json:"rerun"`
	// Closed names the blockers the forge reads closed.
	Closed []string `json:"closed"`
	// Note is appended to the outcome text when the verdict stands, so the
	// record shows the re-check ran.
	Note string `json:"note"`
	// ConflictReason is set when the refresh must stop the run; it replaces the
	// verdict and the run books refreshStopKind: merge_conflict, or
	// environment_halt when a held index lock left the tree half updated.
	ConflictReason string `json:"stop_reason"`
	// ConflictFiles lists the files the conflicting refresh named.
	ConflictFiles []string `json:"conflict_files"`
}

// recheckBlockedOutcome re-checks a stage-declared blocked outcome; any other
// outcome is left alone. See RecheckNamedBlockers.
func recheckBlockedOutcome(ctx context.Context, repo string, issueNumber int, workdir, detail string) BlockerRecheck {
	if !IsStageDeclaredBlockedOutcome(detail) {
		return BlockerRecheck{Closed: []string{}, ConflictFiles: []string{}}
	}
	return RecheckNamedBlockers(ctx, repo, issueNumber, workdir, detail)
}

// RecheckNamedBlockers re-checks a blocked outcome whose named blockers
// include a CLOSED issue or PR (#2897): the run may be working on a base from
// before the blocker merged. It refreshes the base once. When the base
// advanced, the stage re-runs on it; when it did not, the verdict stands with
// a note that the re-check ran. The caller has established that the outcome is
// stage-declared blocked; `pr-stage recheck-blocker` exposes this to the
// extension (#3618).
func RecheckNamedBlockers(ctx context.Context, repo string, issueNumber int, workdir, detail string) BlockerRecheck {
	verdict := BlockerRecheck{Closed: []string{}, ConflictFiles: []string{}}
	if workdir == "" || repo == "" {
		return verdict
	}
	closed := closedNamedBlockers(ctx, repo, issueNumber, detail)
	if len(closed) == 0 {
		return verdict
	}
	verdict.Ran = true
	verdict.Closed = closed
	names := strings.Join(closed, ", ")
	res, reason := refreshRunBase(ctx, issueNumber, workdir)
	switch {
	case reason != "":
		verdict.ConflictReason = reason
		if res.ConflictFiles != nil {
			verdict.ConflictFiles = res.ConflictFiles
		}
	case res.Advanced():
		verdict.Rerun = true
		log.Printf("#%d: named blocker(s) %s closed and base advanced — re-running the stage on the refreshed base", issueNumber, names)
	case res.Outcome == gitpkg.BaseMergeUpToDate:
		verdict.Note = fmt.Sprintf(" (named blocker(s) %s closed; base already contains origin/%s)", names, res.Base)
	default:
		verdict.Note = fmt.Sprintf(" (named blocker(s) %s closed; base refresh could not run)", names)
	}
	return verdict
}
