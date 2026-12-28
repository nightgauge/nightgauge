package stages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	gitpkg "github.com/nightgauge/nightgauge/internal/git"
)

// BaseRefresh is what RefreshResumedBase did to a resumed worktree (#2897).
type BaseRefresh struct {
	// Base is the branch merged in, without the origin/ prefix.
	Base string `json:"base"`
	// Behind and Ahead are counted against origin/<Base> after the fetch and
	// before the merge.
	Behind int `json:"behind"`
	Ahead  int `json:"ahead"`
	// Outcome is one of the git.BaseMerge* values.
	Outcome string `json:"outcome"`
	// ConflictFiles names the conflicted paths: the files that stopped the
	// merge, or the CHANGELOGs that were resolved.
	ConflictFiles []string `json:"conflict_files,omitempty"`
	// Reason is git's own explanation when the merge stopped without
	// conflicted paths (an untracked file in the way, an autostash that would
	// not reapply), or why a conflicted CHANGELOG.md could not be resolved,
	// such as a deletion on one side (#4374).
	Reason string `json:"reason,omitempty"`
	// MergedPR is the merged PR whose head the branch sat on when the refresh
	// reset it to the base (git.BaseMergeResetToBase, #4080).
	MergedPR int `json:"merged_pr,omitempty"`
	// Stash is the message of the stash entry holding uncommitted work the
	// refresh set aside (git.BaseMergeSetAside, #3669). It is also set, with no
	// Outcome, when a held index lock or an ended context stopped the refresh
	// after the stash, and may be set with a conflict when the fast-forward after
	// it failed. A cancelled stash push leaves it empty; only the error then names
	// the entry that may exist.
	Stash string `json:"stash,omitempty"`
	// SetAside lists every uncommitted or untracked path that was stashed.
	SetAside []string `json:"set_aside,omitempty"`
}

// Advanced reports whether the refresh moved the branch onto a newer base.
func (r BaseRefresh) Advanced() bool {
	return r.Outcome == gitpkg.BaseMergeMerged || r.Outcome == gitpkg.BaseMergeChangelogResolved ||
		r.Outcome == gitpkg.BaseMergeResetToBase || r.Outcome == gitpkg.BaseMergeSetAside
}

// ConflictReason is the stop reason for a conflicting refresh, or "" when
// the refresh did not conflict. The [merge-conflict] marker makes every
// re-classification of the text agree with the merge_conflict kind the caller
// books. The scheduler and `pr-stage refresh-base` share it, so the Go and
// extension runtimes stop with identical text (#2962).
func (r BaseRefresh) ConflictReason() string {
	if r.Outcome != gitpkg.BaseMergeConflict {
		return ""
	}
	where := strings.Join(r.ConflictFiles, ", ")
	if where == "" {
		where = "the worktree"
	}
	reason := fmt.Sprintf("[merge-conflict] resumed worktree conflicts with origin/%s in %s", r.Base, where)
	if r.Reason != "" {
		reason += " (" + r.Reason + ")"
	}
	return reason + " — resolve the merge by hand"
}

// RefreshResumedBase brings a resumed run worktree up to date with
// origin/<base> before its stages run (#2897). A re-dispatch reuses the
// surviving worktree as it was, so a blocker that has since merged to the base
// stays invisible and the run re-blocks on work that already landed.
//
// It fetches origin/<base>, counts how far HEAD is behind and ahead, and when
// behind computes the merge outside the worktree (mergeDetached, git 2.38 or
// later), then fast-forwards onto it with --autostash, so uncommitted work
// survives without touching the stash list every worktree shares. No merge is
// ever in progress in the worktree, so none can be left there. A branch with no
// commits of its own fast-forwards: a merge commit there would read as one
// commit of work to ResolvePreservedResume and skip planning and dev on the
// next dispatch. It never rebases and never pushes the branch (#2699).
//
// A branch still sitting on the head of a MERGED PR (a partial delivery's
// re-run, #4080) restarts from origin/<base> instead: the base already holds
// that work as a squash commit, so merging it again conflicts on any later
// edit to the same files. See resetMergedHead for the exact conditions; it
// deletes origin/<branch> only when that ref is the merged PR's head.
//
// A branch with no commits of its own whose uncommitted work overlaps the
// base (a run stopped at the review cap, #3669) sets that work aside in a
// stash entry named for the issue and the date, then fast-forwards; see
// setAside. A branch with commits still stops on such an overlap.
//
// Conflicts confined to CHANGELOG.md files are resolved as a union
// (git.ResolveChangelogUnion, #2560) when both sides still have the file. Any
// other conflict, including a CHANGELOG.md deleted on one side and changed on
// the other (#4374), returns git.BaseMergeConflict naming the files, with the
// worktree untouched.
//
// A command that fails because another git process holds the index lock runs
// again until the lock is released, for at most 10 s over the whole refresh
// (#4345); see indexLock. A lock that outlasts the wait is an error naming the
// lock file, never a conflict.
//
// An error means the refresh could not be done (no branch, another issue's
// branch, a failed fetch, a merge git could not compute, a held index lock, an
// ended context) and Outcome is empty. The tree is then as it was found, or clean
// with its work in the stash entry Stash names, unless git was killed while it
// was writing the tree (the error then matches the context's, and the run is
// over), or the error matches ErrHalfUpdated: a held lock kept
// uncommitted work from being fully set aside or put back, or an earlier run left
// a merge open with unmerged paths or autostashed edits, or was killed in a
// fast-forward that left the edits in MERGE_AUTOSTASH. Callers must stop the
// run when HalfUpdatedStopReason(err) is not empty: no stage may run on such a
// tree.
func RefreshResumedBase(ctx context.Context, workdir string, issueNumber int) (BaseRefresh, error) {
	res := BaseRefresh{Base: recordedBaseBranch(workdir, issueNumber)}
	branch, err := gitOutput(ctx, workdir, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return res, errors.New("HEAD is not on a branch")
	}
	if !regexp.MustCompile(fmt.Sprintf(`^[^/]+/%d-`, issueNumber)).MatchString(branch) {
		return res, fmt.Errorf("branch %s is not issue #%d's", branch, issueNumber)
	}
	if mergeInProgress(ctx, workdir) {
		return res, openMergeError(ctx, workdir)
	}
	if id := autostashID(ctx, workdir); id != "" {
		return res, leftoverAutostashError(workdir, id)
	}
	if out, err := gitCombined(ctx, workdir, "fetch", "--quiet", "origin", res.Base); err != nil {
		return res, fmt.Errorf("fetch origin %s: %v: %s", res.Base, err, firstLine(out))
	}
	remote := "origin/" + res.Base
	if res.Behind, err = revCount(ctx, workdir, "HEAD.."+remote); err != nil {
		return res, fmt.Errorf("count commits behind %s: %w", remote, err)
	}
	if res.Ahead, err = revCount(ctx, workdir, remote+"..HEAD"); err != nil {
		return res, fmt.Errorf("count commits ahead of %s: %w", remote, err)
	}
	if res.Behind == 0 {
		res.Outcome = gitpkg.BaseMergeUpToDate
		return res, nil
	}
	lock, err := newIndexLock(ctx, workdir)
	if err != nil {
		return res, err
	}
	if res.Ahead > 0 {
		pr, ok, err := resetMergedHead(ctx, lock, workdir, branch, remote)
		if err != nil {
			return res, err
		}
		if ok {
			res.Outcome = gitpkg.BaseMergeResetToBase
			res.MergedPR = pr
			return res, nil
		}
	}

	// An autostash that cannot reapply leaves the edits in a stash entry on
	// the list every worktree shares, so a dirty file the merge would touch
	// stops the refresh before anything is stashed.
	before, err := dirtyPaths(ctx, workdir)
	if err != nil {
		return res, fmt.Errorf("list uncommitted work: %w", err)
	}
	if overlap, err := dirtyOverlap(ctx, workdir, before, remote); err != nil {
		return res, fmt.Errorf("compare uncommitted work with %s: %w", remote, err)
	} else if len(overlap) > 0 {
		if res.Ahead == 0 {
			return setAside(ctx, lock, workdir, issueNumber, res, remote, time.Now())
		}
		res.ConflictFiles = overlap
		return stopped(res, "uncommitted changes touch files the base also changed"), nil
	}

	// A branch with no commits fast-forwards to the base itself.
	ffArgs := []string{"merge", "--autostash", "--ff-only"}
	target := remote
	var resolved []string
	if res.Ahead > 0 {
		merge, err := mergeDetached(ctx, workdir, remote, fmt.Sprintf("Merge %s into %s", remote, branch))
		if err != nil {
			return res, err
		}
		if merge.commit == "" {
			res.ConflictFiles = merge.conflicts
			return stopped(res, merge.reason), nil
		}
		target, resolved = merge.commit, merge.conflicts
		// mergeDetached checked the base's signature. The merge commit is the
		// refresh's own, and unsigned unless commit.gpgsign is set.
		ffArgs = append(ffArgs, "--no-verify-signatures")
	}
	out, err := lock.run(ctx, func(out string) error {
		return lock.checkEdits(ctx, before, out)
	}, append(ffArgs, target)...)
	if isLockError(err) {
		return res, err
	}
	if err != nil {
		if ctx.Err() != nil { // git was killed, not refused (#4375)
			return res, cancelledMergeError(ctx, workdir, before)
		}
		return stopped(res, failureLine(out)), nil
	}
	if err := lock.checkReapplied(ctx, out); err != nil {
		return res, err
	}
	res.ConflictFiles = resolved
	if why := autostashLeftover(out); why != "" {
		return stopped(res, why), nil
	}
	res.Outcome = gitpkg.BaseMergeMerged
	if len(resolved) > 0 {
		res.Outcome = gitpkg.BaseMergeChangelogResolved
	}
	return res, nil
}

// mergedPRHead is a merged PR whose head ref is the branch being refreshed.
type mergedPRHead struct {
	Number     int    `json:"number"`
	HeadRefOid string `json:"headRefOid"`
}

// mergedPRHeadsArgs is the gh argv mergedPRHeadsOnForge runs. It lists only
// MERGED PRs, so an open PR's head can never trigger resetMergedHead.
func mergedPRHeadsArgs(branch string) []string {
	return []string{"pr", "list", "--head", branch, "--state", "merged", "--json", "number,headRefOid"}
}

// mergedPRHeadsOnForge lists the MERGED PRs with branch as their head. A seam
// for tests.
var mergedPRHeadsOnForge = func(ctx context.Context, workdir, branch string) ([]mergedPRHead, error) {
	cmd := exec.CommandContext(ctx, "gh", mergedPRHeadsArgs(branch)...)
	cmd.Dir = workdir
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return nil, fmt.Errorf("%w: %s", err, firstLine(string(exitErr.Stderr)))
		}
		return nil, err
	}
	return decodeMergedPRHeads(out)
}

// decodeMergedPRHeads parses `gh pr list --json number,headRefOid` output.
func decodeMergedPRHeads(out []byte) ([]mergedPRHead, error) {
	var prs []mergedPRHead
	if err := json.Unmarshal(out, &prs); err != nil {
		return nil, fmt.Errorf("decode merged PRs: %w", err)
	}
	return prs, nil
}

// resetMergedHead resets a branch that still sits on a merged PR's head to
// remote (#4080), reporting the PR. It acts only when the worktree is fully
// clean, the forge reports a MERGED PR whose head is exactly HEAD (so a branch
// with later commits is left alone), and origin/<branch> is absent or at that
// same head. A remote branch at the merged head is deleted first, as
// delete-on-merge would have done, so the next push is not rejected as a
// fork; a failed deletion leaves everything as found. Any other case returns
// false and the caller merges as before, except an index lock that outlasts the
// wait, which is an error: merging instead would report a false conflict. The
// forge remote is origin, as in RefreshResumedBase's fetch; remote is the
// origin/<base> ref to reset to.
func resetMergedHead(ctx context.Context, lock *indexLock, workdir, branch, remote string) (int, bool, error) {
	status, err := gitOutput(ctx, workdir, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		log.Printf("resume: cannot read the status of %s: %v", workdir, err)
		return 0, false, nil
	}
	if status != "" {
		return 0, false, nil
	}
	head, err := gitOutput(ctx, workdir, "rev-parse", "HEAD")
	if err != nil {
		log.Printf("resume: cannot resolve HEAD in %s: %v", workdir, err)
		return 0, false, nil
	}
	prs, err := mergedPRHeadsOnForge(ctx, workdir, branch)
	if err != nil {
		log.Printf("resume: cannot list merged PRs for %s: %v", branch, err)
		return 0, false, nil
	}
	pr := 0
	for _, p := range prs {
		if p.Number > 0 && p.HeadRefOid == head {
			pr = p.Number
			break
		}
	}
	if pr == 0 {
		return 0, false, nil
	}
	ls, err := gitOutput(ctx, workdir, "ls-remote", "--heads", "origin", "refs/heads/"+branch)
	if err != nil {
		log.Printf("resume: cannot read origin/%s: %v", branch, err)
		return 0, false, nil
	}
	if ls != "" {
		if fields := strings.Fields(ls); len(fields) == 0 || fields[0] != head {
			log.Printf("resume: origin/%s moved past merged PR #%d's head; merging instead", branch, pr)
			return 0, false, nil
		}
		if out, err := gitCombined(ctx, workdir, "push", "origin", "--delete", branch); err != nil {
			log.Printf("resume: cannot delete merged branch origin/%s: %v: %s", branch, err, firstLine(out))
			return 0, false, nil
		}
	}
	if out, err := lock.run(ctx, nil, "reset", "--hard", remote); isLockError(err) {
		return 0, false, err
	} else if err != nil {
		log.Printf("resume: cannot reset %s to %s: %v: %s", branch, remote, err, firstLine(out))
		return 0, false, nil
	}
	return pr, true, nil
}

// setAside stashes every uncommitted and untracked path of a branch with no
// commits of its own, then fast-forwards it to remote (#3669). The work was
// left by an earlier run, typically one stopped at the review cap, and would
// otherwise stop every resume at pipeline-start. The stash entry is never
// popped; its message names the issue and the date so `git stash list` finds
// it. A failed stash leaves the tree as found; a failed fast-forward after the
// stash stops the run with a reason naming the entry. An index lock that
// outlasts the wait, or a context that ends, is an error instead, naming the
// entry if one was made or may have been.
//
// The lock can also stop `git stash push -u` halfway: it stores the entry and
// deletes the untracked files before its own `git reset --hard` needs the lock.
// finishStash then does that reset (#4345).
func setAside(ctx context.Context, lock *indexLock, workdir string, issueNumber int, res BaseRefresh, remote string, now time.Time) (BaseRefresh, error) {
	paths, err := dirtyPaths(ctx, workdir)
	if err != nil {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		return stopped(res, "cannot list uncommitted work to set aside: "+err.Error()), nil
	}
	msg := fmt.Sprintf("nightgauge #%d: set aside uncommitted work before refreshing onto %s (%s UTC)",
		issueNumber, remote, now.UTC().Format("2006-01-02"))
	before, err := stashEntries(ctx, workdir, msg)
	if err != nil {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		return stopped(res, "cannot list stash entries before setting work aside: "+err.Error()), nil
	}
	// The stash list is shared by every worktree and the message carries only
	// the date, so a new commit ID, not the text, shows this stash was made.
	var made []string
	out, err := lock.run(ctx, func(string) error {
		check, cancel := treeCheckContext(ctx)
		defer cancel()
		after, err := stashEntries(check, workdir, msg)
		if err != nil {
			return lock.heldChanged(fmt.Sprintf("uncommitted work may already be stashed as %q: cannot list stash entries: %v", msg, err))
		}
		for _, id := range after {
			if !slices.Contains(before, id) {
				made = append(made, id)
			}
		}
		if len(made) > 0 {
			return errStashStored
		}
		return nil
	}, "stash", "push", "-u", "-m", msg)
	if errors.Is(err, errStashStored) {
		res.Stash = msg
		if err := finishStash(ctx, lock, workdir, msg, made); err != nil {
			return res, err
		}
		err = nil
	}
	if isLockError(err) {
		return res, err
	}
	if err != nil {
		if ctx.Err() != nil {
			// Stash stays empty: the entry is not known to exist.
			return res, fmt.Errorf("uncommitted work may already be stashed as %q: %w", msg, ctx.Err())
		}
		return stopped(res, "could not stash uncommitted work: "+firstLine(out)), nil
	}
	out, err = lock.run(ctx, nil, "merge", "--ff-only", remote)
	if isLockError(err) {
		res.Stash = msg
		return res, fmt.Errorf("uncommitted work was stashed as %q but the fast-forward did not run: %w", msg, err)
	}
	if err != nil {
		if ctx.Err() != nil {
			res.Stash = msg
			return res, fmt.Errorf("uncommitted work was stashed as %q but the fast-forward did not finish: %w", msg, ctx.Err())
		}
		return stopped(res, fmt.Sprintf("uncommitted work was stashed as %q but the fast-forward failed: %s",
			msg, failureLine(out))), nil
	}
	res.Outcome = gitpkg.BaseMergeSetAside
	res.Stash = msg
	res.SetAside = paths
	log.Printf("#%d: set aside uncommitted work in stash %q before refreshing onto %s: %s",
		issueNumber, msg, remote, strings.Join(paths, ", "))
	return res, nil
}

// errStashStored ends the stash push retries once the entry exists: a repeat
// would stash again.
var errStashStored = errors.New("the stash entry is already stored")

// finishStash completes a stash push the index lock stopped after it stored one
// of the new entries made. The reset discards tracked edits, so it runs only
// when an entry is known to hold them. Every error matches ErrHalfUpdated,
// because the tree is then only partly set aside.
func finishStash(ctx context.Context, lock *indexLock, workdir, msg string, made []string) error {
	id := ""
	check, cancel := treeCheckContext(ctx)
	defer cancel()
	for _, candidate := range made {
		holds, err := stashHoldsTree(check, workdir, candidate)
		if err != nil {
			return fmt.Errorf("%w: the index lock %s interrupted a stash and its entry %q could not be checked: %w; "+
				"compare it with `git stash show -p %s`", ErrHalfUpdated, lock.path, msg, err, candidate)
		}
		if holds {
			id = candidate
			break
		}
	}
	if id == "" {
		return lock.heldChanged(fmt.Sprintf("a new stash entry %q does not match this worktree, "+
			"so its uncommitted work may be only partly stashed; compare it with `git stash show -p %s`", msg, made[0]))
	}
	out, err := lock.run(ctx, nil, "reset", "--hard", "HEAD")
	if err == nil {
		return nil
	}
	advice := fmt.Sprintf("uncommitted work was stashed as %q but the tracked edits could not be reset; "+
		"run `git reset --hard`, then recover the work with `git stash apply %s`", msg, id)
	var held *indexLockError
	if errors.As(err, &held) {
		held.detail, held.treeChanged = advice, true
		return held
	}
	return fmt.Errorf("%w: %s: %w: %s", ErrHalfUpdated, advice, err, failureLine(out))
}

// stashHoldsTree reports whether stash entry id was made on HEAD and resetting
// the tracked files loses nothing: they are either still what the entry holds,
// or already reset. Another worktree can add an entry with the same message.
func stashHoldsTree(ctx context.Context, workdir, id string) (bool, error) {
	head, err := gitOutput(ctx, workdir, "rev-parse", "HEAD")
	if err != nil {
		return false, err
	}
	parent, err := gitOutput(ctx, workdir, "rev-parse", id+"^1")
	if err != nil || parent != head {
		return false, err
	}
	for _, commit := range []string{id, "HEAD"} {
		_, err := gitOutput(ctx, workdir, "diff", "--quiet", "--ignore-submodules", commit, "--")
		if err == nil {
			return true, nil
		}
		if !exitedWith(err, 1) { // 1 means the trees differ
			return false, err
		}
	}
	return false, nil
}

// stashEntries lists the commit IDs of the stash entries carrying msg.
func stashEntries(ctx context.Context, workdir, msg string) ([]string, error) {
	out, err := gitOutput(ctx, workdir, "stash", "list", "--format=%H %gs")
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, line := range strings.Split(out, "\n") {
		if id, subject, ok := strings.Cut(line, " "); ok && strings.HasSuffix(subject, msg) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// stopped books a refresh that has to stop the run, with git's reason if any.
func stopped(res BaseRefresh, why string) BaseRefresh {
	res.Outcome = gitpkg.BaseMergeConflict
	res.Reason = why
	return res
}

// autostashLeftover names an autostash git could not reapply. git then keeps
// the edits in a stash entry, which is shared with every worktree, so the run
// must stop rather than continue on a tree missing them.
func autostashLeftover(out string) string {
	for _, line := range autostashLeftoverLines {
		if strings.Contains(out, line) {
			return "the uncommitted changes conflict with the merged base and were left in a stash entry"
		}
	}
	return ""
}

// autostashLeftoverLines are what git prints, while still exiting 0, when it
// kept an autostash in a stash entry. git 2.56 replaced the first line with the
// other two: one for a reapply that could not run, one for a conflict.
var autostashLeftoverLines = []string{
	"Applying autostash resulted in conflicts",
	"could not apply autostash; your changes are safe in the stash",
	"Your local changes are stashed, however applying them",
}

// dirtyOverlap lists which of paths, the uncommitted or untracked ones, remote
// changed since it forked from HEAD.
func dirtyOverlap(ctx context.Context, workdir string, paths []string, remote string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	dirty := map[string]bool{}
	for _, p := range paths {
		dirty[p] = true
	}
	changed, err := gitOutput(ctx, workdir, "diff", "--name-only", "-z", "HEAD..."+remote)
	if err != nil {
		return nil, err
	}
	var overlap []string
	for _, p := range strings.Split(changed, "\x00") {
		if p != "" && dirty[p] {
			overlap = append(overlap, p)
		}
	}
	return overlap, nil
}

// dirtyPaths lists the uncommitted and untracked paths, a rename's source
// included, in status order.
func dirtyPaths(ctx context.Context, workdir string) ([]string, error) {
	// Untrimmed: a porcelain entry's leading status column may be a space.
	cmd := exec.CommandContext(ctx, "git", "status", "--porcelain", "-z", "--untracked-files=all")
	cmd.Dir = workdir
	raw, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var paths []string
	entries := strings.Split(string(raw), "\x00")
	for i := 0; i < len(entries); i++ {
		e := entries[i]
		if len(e) < 4 {
			continue
		}
		paths = append(paths, e[3:])
		if e[0] == 'R' || e[0] == 'C' {
			i++ // the rename's source path follows
			if i < len(entries) && entries[i] != "" {
				paths = append(paths, entries[i])
			}
		}
	}
	return paths, nil
}

// openMergeError reports a merge an earlier run left open. With unmerged paths,
// or with uncommitted edits still in MERGE_AUTOSTASH, no stage may run on the
// tree. A merge with every path staged is left for the stage: feature-validate
// concludes it (#2755).
func openMergeError(ctx context.Context, workdir string) error {
	conflicts, err := unmergedPaths(ctx, workdir)
	if err != nil {
		return fmt.Errorf("a merge is already in progress; list its conflicts: %w", err)
	}
	id := autostashID(ctx, workdir)
	if len(conflicts) == 0 && id == "" {
		return errors.New("a merge is already in progress")
	}
	detail := "finish it or run `git merge --abort`"
	if id != "" {
		detail += ", which also restores the uncommitted changes in " + mergeAutostashRef
	}
	return fmt.Errorf("%w: a merge is already in progress in %s; %s", ErrHalfUpdated, workdir, detail)
}

func mergeInProgress(ctx context.Context, workdir string) bool {
	path, err := gitOutput(ctx, workdir, "rev-parse", "--path-format=absolute", "--git-path", "MERGE_HEAD")
	if err != nil {
		return false
	}
	_, err = os.Stat(path)
	return err == nil
}

func unmergedPaths(ctx context.Context, workdir string) ([]string, error) {
	out, err := gitOutput(ctx, workdir, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

func revCount(ctx context.Context, workdir, rng string) (int, error) {
	out, err := gitOutput(ctx, workdir, "rev-list", "--count", rng)
	if err != nil {
		return 0, err
	}
	var n int
	if _, err := fmt.Sscanf(out, "%d", &n); err != nil {
		return 0, err
	}
	return n, nil
}

func gitCombined(ctx context.Context, workdir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = workdir
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// failureLine is git's first error line. A failed fast-forward prints its
// progress ("Updating a..b") before the error.
func failureLine(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "error: ") || strings.HasPrefix(line, "fatal: ") {
			return line
		}
	}
	return firstLine(out)
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
