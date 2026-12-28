package stages

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	gitpkg "github.com/nightgauge/nightgauge/internal/git"
)

// isolateGitIdentity gives the git processes RefreshResumedBase spawns an
// identity and no user config: its merge commits run through plain exec, and
// the Linux runner refuses a commit with no identity where macOS only warns.
func isolateGitIdentity(t *testing.T) {
	t.Helper()
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL":   os.DevNull,
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME":     "t",
		"GIT_AUTHOR_EMAIL":    "t@example.com",
		"GIT_COMMITTER_NAME":  "t",
		"GIT_COMMITTER_EMAIL": "t@example.com",
	} {
		t.Setenv(k, v)
	}
}

// baseRefreshRepos returns an upstream on main and a clone of it on issue
// 42's branch, level with origin/main.
func baseRefreshRepos(t *testing.T) (upstream, clone string) {
	t.Helper()
	isolateGitIdentity(t)
	stubmergedPRHeads(t, nil, nil)
	upstream = t.TempDir()
	gitT(t, upstream, "init", "-q", "-b", "main")
	writeFileT(t, filepath.Join(upstream, "a.txt"), "a\n")
	writeFileT(t, filepath.Join(upstream, "CHANGELOG.md"),
		"# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- base entry\n")
	gitT(t, upstream, "add", ".")
	gitT(t, upstream, "commit", "-q", "-m", "base")

	clone = filepath.Join(t.TempDir(), "clone")
	gitT(t, filepath.Dir(clone), "clone", "-q", upstream, clone)
	gitT(t, clone, "checkout", "-q", "-b", "feat/42-thing")
	return upstream, clone
}

// advanceUpstream lands a commit on upstream main touching path.
func advanceUpstream(t *testing.T, upstream, path, body string) string {
	t.Helper()
	writeFileT(t, filepath.Join(upstream, path), body)
	gitT(t, upstream, "add", ".")
	gitT(t, upstream, "commit", "-q", "-m", "blocker merged")
	return gitT(t, upstream, "rev-parse", "HEAD")
}

// stubmergedPRHeads makes the forge report prs (or err) for every branch, so
// no test shells out to gh.
func stubmergedPRHeads(t *testing.T, prs []mergedPRHead, err error) {
	t.Helper()
	orig := mergedPRHeadsOnForge
	mergedPRHeadsOnForge = func(context.Context, string, string) ([]mergedPRHead, error) {
		return prs, err
	}
	t.Cleanup(func() { mergedPRHeadsOnForge = orig })
}

// squashMergedRepos builds a partial delivery (#4080): issue 42's branch
// commits c.txt and is pushed, upstream main lands the same content as a
// squash commit, then a later upstream commit edits c.txt. It returns the
// merged head.
func squashMergedRepos(t *testing.T) (upstream, clone, mergedHead string) {
	t.Helper()
	upstream, clone = baseRefreshRepos(t)
	commitFile(t, clone, "c.txt", "delivered\n")
	gitT(t, clone, "push", "-q", "origin", "feat/42-thing")
	mergedHead = gitT(t, clone, "rev-parse", "HEAD")
	advanceUpstream(t, upstream, "c.txt", "delivered\n")
	advanceUpstream(t, upstream, "c.txt", "edited after the merge\n")
	return upstream, clone, mergedHead
}

func remoteBranchSHA(t *testing.T, upstream string) string {
	t.Helper()
	out := gitT(t, upstream, "for-each-ref", "--format=%(objectname)", "refs/heads/feat/42-thing")
	return strings.TrimSpace(out)
}

func commitFile(t *testing.T, dir, path, body string) {
	t.Helper()
	writeFileT(t, filepath.Join(dir, path), body)
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "-q", "-m", "work on "+path)
}

func assertNoMergeInProgress(t *testing.T, dir string) {
	t.Helper()
	if mergeInProgress(context.Background(), dir) {
		t.Fatal("MERGE_HEAD left behind")
	}
	if out := gitT(t, dir, "stash", "list"); out != "" {
		t.Fatalf("stash list is not empty: %s", out)
	}
}

func TestRefreshResumedBase_UpToDateIsANoOp(t *testing.T) {
	_, clone := baseRefreshRepos(t)
	before := gitT(t, clone, "rev-parse", "HEAD")

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != gitpkg.BaseMergeUpToDate || res.Behind != 0 || res.Advanced() {
		t.Fatalf("got %+v, want up to date", res)
	}
	if after := gitT(t, clone, "rev-parse", "HEAD"); after != before {
		t.Fatalf("HEAD moved %s -> %s", before, after)
	}
}

func TestRefreshResumedBase_FastForwardsABranchWithNoCommits(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	blocker := advanceUpstream(t, upstream, "blocker.txt", "landed\n")

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != gitpkg.BaseMergeMerged || res.Behind != 1 || res.Ahead != 0 {
		t.Fatalf("got %+v, want a one-commit merge", res)
	}
	if head := gitT(t, clone, "rev-parse", "HEAD"); head != blocker {
		t.Fatalf("HEAD = %s, want the fast-forwarded base %s", head, blocker)
	}
	// A merge commit here would read as dev work to ResolvePreservedResume.
	if ahead, err := commitsAhead(context.Background(), clone, "origin/main"); err != nil || ahead != 0 {
		t.Fatalf("ahead of origin/main = %d (%v), want 0", ahead, err)
	}
}

func TestRefreshResumedBase_MergesIntoABranchWithItsOwnCommits(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	commitFile(t, clone, "work.txt", "work\n")
	work := gitT(t, clone, "rev-parse", "HEAD")
	blocker := advanceUpstream(t, upstream, "blocker.txt", "landed\n")

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != gitpkg.BaseMergeMerged || res.Behind != 1 || res.Ahead != 1 {
		t.Fatalf("got %+v, want a merge", res)
	}
	gitT(t, clone, "merge-base", "--is-ancestor", blocker, "HEAD")
	if parents := strings.Fields(gitT(t, clone, "log", "-1", "--format=%P")); len(parents) != 2 || parents[0] != work || parents[1] != blocker {
		t.Fatalf("HEAD has parents %v, want %s then %s", parents, work, blocker)
	}
	if msg := gitT(t, clone, "log", "-1", "--format=%B"); msg != "Merge origin/main into feat/42-thing" {
		t.Fatalf("message = %q", msg)
	}
}

func TestRefreshResumedBase_KeepsUncommittedWork(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	commitFile(t, clone, "work.txt", "work\n")
	writeFileT(t, filepath.Join(clone, "a.txt"), "a\nedited, not committed\n")
	writeFileT(t, filepath.Join(clone, "new.txt"), "untracked\n")
	advanceUpstream(t, upstream, "blocker.txt", "landed\n")

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != gitpkg.BaseMergeMerged {
		t.Fatalf("got %+v, want merged", res)
	}
	if b, _ := os.ReadFile(filepath.Join(clone, "a.txt")); string(b) != "a\nedited, not committed\n" {
		t.Fatalf("uncommitted edit lost: %q", b)
	}
	if _, err := os.Stat(filepath.Join(clone, "new.txt")); err != nil {
		t.Fatalf("untracked file lost: %v", err)
	}
	if _, err := os.Stat(filepath.Join(clone, "blocker.txt")); err != nil {
		t.Fatalf("base change not merged: %v", err)
	}
	assertNoMergeInProgress(t, clone)
}

func TestRefreshResumedBase_ResolvesAChangelogOnlyConflict(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	commitFile(t, clone, "CHANGELOG.md",
		"# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- base entry\n- branch entry\n")
	advanceUpstream(t, upstream, "CHANGELOG.md",
		"# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- base entry\n- blocker entry\n")

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != gitpkg.BaseMergeChangelogResolved || !res.Advanced() {
		t.Fatalf("got %+v, want changelog_resolved", res)
	}
	b, _ := os.ReadFile(filepath.Join(clone, "CHANGELOG.md"))
	if !strings.Contains(string(b), "- branch entry") || !strings.Contains(string(b), "- blocker entry") ||
		strings.Contains(string(b), "<<<<<<<") {
		t.Fatalf("CHANGELOG not unioned:\n%s", b)
	}
	assertNoMergeInProgress(t, clone)
}

func TestRefreshResumedBase_RealConflictLeavesTheTreeAsFound(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	commitFile(t, clone, "a.txt", "branch side\n")
	writeFileT(t, filepath.Join(clone, "dirty.txt"), "uncommitted\n")
	gitT(t, clone, "add", "dirty.txt")
	before := gitT(t, clone, "rev-parse", "HEAD")
	advanceUpstream(t, upstream, "a.txt", "base side\n")

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != gitpkg.BaseMergeConflict || len(res.ConflictFiles) != 1 || res.ConflictFiles[0] != "a.txt" {
		t.Fatalf("got %+v, want a conflict naming a.txt", res)
	}
	if after := gitT(t, clone, "rev-parse", "HEAD"); after != before {
		t.Fatalf("HEAD moved %s -> %s", before, after)
	}
	if b, _ := os.ReadFile(filepath.Join(clone, "dirty.txt")); string(b) != "uncommitted\n" {
		t.Fatalf("uncommitted work lost: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(clone, "a.txt")); string(b) != "branch side\n" {
		t.Fatalf("a.txt = %q, want the branch side restored", b)
	}
	assertNoMergeInProgress(t, clone)
}

func TestRefreshResumedBase_DirtyFileTheBaseChangedStopsBeforeStashing(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	commitFile(t, clone, "work.txt", "work\n")
	writeFileT(t, filepath.Join(clone, "a.txt"), "uncommitted side\n")
	advanceUpstream(t, upstream, "a.txt", "base side\n")

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != gitpkg.BaseMergeConflict || res.Reason == "" ||
		len(res.ConflictFiles) != 1 || res.ConflictFiles[0] != "a.txt" {
		t.Fatalf("got %+v, want a stop naming a.txt", res)
	}
	if b, _ := os.ReadFile(filepath.Join(clone, "a.txt")); string(b) != "uncommitted side\n" {
		t.Fatalf("uncommitted edit changed: %q", b)
	}
	assertNoMergeInProgress(t, clone)
}

func TestRefreshResumedBase_RefusesAnotherIssuesBranch(t *testing.T) {
	_, clone := baseRefreshRepos(t)
	gitT(t, clone, "checkout", "-q", "-b", "feat/7-other")

	if _, err := RefreshResumedBase(context.Background(), clone, 42); err == nil {
		t.Fatal("want an error on another issue's branch")
	}
}

func TestRefreshResumedBase_FetchFailureIsAnError(t *testing.T) {
	_, clone := baseRefreshRepos(t)
	gitT(t, clone, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone"))
	before := gitT(t, clone, "rev-parse", "HEAD")

	if _, err := RefreshResumedBase(context.Background(), clone, 42); err == nil {
		t.Fatal("want an error when origin cannot be fetched")
	}
	if after := gitT(t, clone, "rev-parse", "HEAD"); after != before {
		t.Fatalf("HEAD moved %s -> %s", before, after)
	}
}

func TestBaseRefreshConflictReason(t *testing.T) {
	if got := (BaseRefresh{Base: "main", Outcome: gitpkg.BaseMergeMerged}).ConflictReason(); got != "" {
		t.Fatalf("non-conflict reason = %q, want empty", got)
	}
	if got := (BaseRefresh{Base: "main", Outcome: gitpkg.BaseMergeSetAside, Stash: "s"}).ConflictReason(); got != "" {
		t.Fatalf("set_aside reason = %q, want empty", got)
	}
	got := BaseRefresh{Base: "main", Outcome: gitpkg.BaseMergeConflict,
		ConflictFiles: []string{"a.txt", "b.txt"}, Reason: "why"}.ConflictReason()
	want := "[merge-conflict] resumed worktree conflicts with origin/main in a.txt, b.txt (why) — resolve the merge by hand"
	if got != want {
		t.Fatalf("reason = %q, want %q", got, want)
	}
	if got := (BaseRefresh{Base: "dev", Outcome: gitpkg.BaseMergeConflict}).ConflictReason(); !strings.Contains(got, "origin/dev in the worktree") {
		t.Fatalf("reason without files = %q", got)
	}
}

func TestRefreshResumedBase_ResetsABranchOnAmergedPRHead(t *testing.T) {
	upstream, clone, merged := squashMergedRepos(t)
	stubmergedPRHeads(t, []mergedPRHead{{Number: 7, HeadRefOid: merged}}, nil)

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != gitpkg.BaseMergeResetToBase || res.MergedPR != 7 || !res.Advanced() ||
		res.ConflictReason() != "" {
		t.Fatalf("got %+v, want a reset to base for PR #7", res)
	}
	if head, base := gitT(t, clone, "rev-parse", "HEAD"), gitT(t, clone, "rev-parse", "origin/main"); head != base {
		t.Fatalf("HEAD = %s, want origin/main %s", head, base)
	}
	if sha := remoteBranchSHA(t, upstream); sha != "" {
		t.Fatalf("merged remote branch still at %s, want it deleted", sha)
	}
	if b, _ := os.ReadFile(filepath.Join(clone, "c.txt")); string(b) != "edited after the merge\n" {
		t.Fatalf("c.txt = %q, want the base's content", b)
	}
	assertNoMergeInProgress(t, clone)
}

// The control for the test above: the same fixture with no merged PR is the
// bug, a merge conflict on c.txt.
func TestRefreshResumedBase_SquashMergedBranchWithoutAMergedPRConflicts(t *testing.T) {
	upstream, clone, merged := squashMergedRepos(t)

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != gitpkg.BaseMergeConflict || len(res.ConflictFiles) != 1 || res.ConflictFiles[0] != "c.txt" {
		t.Fatalf("got %+v, want a conflict naming c.txt", res)
	}
	if head := gitT(t, clone, "rev-parse", "HEAD"); head != merged {
		t.Fatalf("HEAD moved to %s", head)
	}
	if sha := remoteBranchSHA(t, upstream); sha != merged {
		t.Fatalf("remote branch at %q, want it untouched at %s", sha, merged)
	}
}

// Pushed or not, a commit after the merged PR's head keeps the branch on the
// old merge path; pushed, only the exact HEAD match stops the reset.
func TestRefreshResumedBase_KeepsCommitsAfterTheMergedHead(t *testing.T) {
	for _, push := range []bool{false, true} {
		t.Run(fmt.Sprintf("pushed=%v", push), func(t *testing.T) {
			upstream, clone, merged := squashMergedRepos(t)
			commitFile(t, clone, "later.txt", "later\n")
			before := gitT(t, clone, "rev-parse", "HEAD")
			wantRemote := merged
			if push {
				gitT(t, clone, "push", "-q", "origin", "feat/42-thing")
				wantRemote = before
			}
			stubmergedPRHeads(t, []mergedPRHead{{Number: 7, HeadRefOid: merged}}, nil)

			res, err := RefreshResumedBase(context.Background(), clone, 42)
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != gitpkg.BaseMergeConflict || res.MergedPR != 0 ||
				len(res.ConflictFiles) != 1 || res.ConflictFiles[0] != "c.txt" {
				t.Fatalf("got %+v, want the old merge path's conflict on c.txt", res)
			}
			if after := gitT(t, clone, "rev-parse", "HEAD"); after != before {
				t.Fatalf("HEAD moved %s -> %s", before, after)
			}
			if sha := remoteBranchSHA(t, upstream); sha != wantRemote {
				t.Fatalf("remote branch at %q, want it untouched at %s", sha, wantRemote)
			}
			assertNoMergeInProgress(t, clone)
		})
	}
}

// Uncommitted work, untracked or a tracked edit, keeps the branch on the old
// merge path, which here conflicts on c.txt and leaves the work in place.
func TestRefreshResumedBase_KeepsAMergedHeadWithUncommittedWork(t *testing.T) {
	for name, path := range map[string]string{"untracked": "new.txt", "tracked edit": "a.txt"} {
		t.Run(name, func(t *testing.T) {
			upstream, clone, merged := squashMergedRepos(t)
			writeFileT(t, filepath.Join(clone, path), "uncommitted\n")
			stubmergedPRHeads(t, []mergedPRHead{{Number: 7, HeadRefOid: merged}}, nil)

			res, err := RefreshResumedBase(context.Background(), clone, 42)
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != gitpkg.BaseMergeConflict || res.MergedPR != 0 ||
				len(res.ConflictFiles) != 1 || res.ConflictFiles[0] != "c.txt" {
				t.Fatalf("got %+v, want the old merge path's conflict on c.txt", res)
			}
			if head := gitT(t, clone, "rev-parse", "HEAD"); head != merged {
				t.Fatalf("HEAD moved to %s", head)
			}
			if b, _ := os.ReadFile(filepath.Join(clone, path)); string(b) != "uncommitted\n" {
				t.Fatalf("uncommitted work in %s lost: %q", path, b)
			}
			if sha := remoteBranchSHA(t, upstream); sha != merged {
				t.Fatalf("remote branch at %q, want it untouched", sha)
			}
			assertNoMergeInProgress(t, clone)
		})
	}
}

// GitHub usually deletes the head branch on merge: with no remote branch the
// reset needs no push, and an unrelated merged PR listed first is skipped.
func TestRefreshResumedBase_ResetsWhenTheMergedBranchIsAlreadyDeleted(t *testing.T) {
	upstream, clone, merged := squashMergedRepos(t)
	gitT(t, upstream, "update-ref", "-d", "refs/heads/feat/42-thing")
	stubmergedPRHeads(t, []mergedPRHead{{Number: 3, HeadRefOid: "0000"}, {Number: 0, HeadRefOid: merged},
		{Number: 7, HeadRefOid: merged}}, nil)

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != gitpkg.BaseMergeResetToBase || res.MergedPR != 7 {
		t.Fatalf("got %+v, want a reset to base for PR #7", res)
	}
	if head, base := gitT(t, clone, "rev-parse", "HEAD"), gitT(t, clone, "rev-parse", "origin/main"); head != base {
		t.Fatalf("HEAD = %s, want origin/main %s", head, base)
	}
}

// A refused deletion leaves the branch, local and remote, as found and takes
// the old merge path.
func TestRefreshResumedBase_FailedDeletionDoesNotReset(t *testing.T) {
	upstream, clone, merged := squashMergedRepos(t)
	hook := filepath.Join(upstream, ".git", "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stubmergedPRHeads(t, []mergedPRHead{{Number: 7, HeadRefOid: merged}}, nil)

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != gitpkg.BaseMergeConflict || res.MergedPR != 0 {
		t.Fatalf("got %+v, want the old merge path's conflict", res)
	}
	if head := gitT(t, clone, "rev-parse", "HEAD"); head != merged {
		t.Fatalf("HEAD moved to %s", head)
	}
	if sha := remoteBranchSHA(t, upstream); sha != merged {
		t.Fatalf("remote branch at %q, want it kept at %s", sha, merged)
	}
}

func TestDecodeMergedPRHeads(t *testing.T) {
	got, err := decodeMergedPRHeads([]byte(`[{"headRefOid":"abc","number":7}]`))
	if err != nil || len(got) != 1 || got[0] != (mergedPRHead{Number: 7, HeadRefOid: "abc"}) {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := decodeMergedPRHeads([]byte("not json")); err == nil {
		t.Fatal("want an error on malformed output")
	}
}

func TestRefreshResumedBase_KeepsAMergedHeadWhoseRemoteMoved(t *testing.T) {
	upstream, clone, merged := squashMergedRepos(t)
	// Someone pushed later work to the remote branch.
	other := filepath.Join(t.TempDir(), "other")
	gitT(t, filepath.Dir(other), "clone", "-q", "-b", "feat/42-thing", upstream, other)
	commitFile(t, other, "pushed.txt", "pushed\n")
	gitT(t, other, "push", "-q", "origin", "feat/42-thing")
	pushed := gitT(t, other, "rev-parse", "HEAD")
	stubmergedPRHeads(t, []mergedPRHead{{Number: 7, HeadRefOid: merged}}, nil)

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome == gitpkg.BaseMergeResetToBase {
		t.Fatalf("got %+v, want no reset when the remote branch moved", res)
	}
	if sha := remoteBranchSHA(t, upstream); sha != pushed {
		t.Fatalf("remote branch at %q, want the later push %s kept", sha, pushed)
	}
	if head := gitT(t, clone, "rev-parse", "HEAD"); head != merged {
		t.Fatalf("HEAD moved to %s", head)
	}
}

// An open PR or no PR lists no merged head, and an unreadable forge is the
// same: the branch merges exactly as before.
func TestRefreshResumedBase_OpenOrNoPRStillMerges(t *testing.T) {
	for name, stub := range map[string]func(*testing.T){
		"no merged PR":     func(t *testing.T) { stubmergedPRHeads(t, nil, nil) },
		"unreadable forge": func(t *testing.T) { stubmergedPRHeads(t, nil, errors.New("gh: offline")) },
	} {
		t.Run(name, func(t *testing.T) {
			upstream, clone := baseRefreshRepos(t)
			stub(t)
			commitFile(t, clone, "work.txt", "work\n")
			blocker := advanceUpstream(t, upstream, "blocker.txt", "landed\n")

			res, err := RefreshResumedBase(context.Background(), clone, 42)
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != gitpkg.BaseMergeMerged || res.MergedPR != 0 {
				t.Fatalf("got %+v, want a merge", res)
			}
			gitT(t, clone, "merge-base", "--is-ancestor", blocker, "HEAD")
		})
	}
	// An open PR on a branch an earlier PR merged from: the forge's only merged
	// head is an ancestor of HEAD, and the open PR at HEAD is never listed. The
	// stub replaces gh, so TestMergedPRHeadsArgs_OnlyListsMergedPRs is what
	// guards that an open PR's head is never returned as merged.
	t.Run("open PR after an earlier merged PR", func(t *testing.T) {
		upstream, clone := baseRefreshRepos(t)
		commitFile(t, clone, "earlier.txt", "earlier\n")
		earlier := gitT(t, clone, "rev-parse", "HEAD")
		commitFile(t, clone, "work.txt", "work\n")
		gitT(t, clone, "push", "-q", "origin", "feat/42-thing")
		openHead := gitT(t, clone, "rev-parse", "HEAD")
		stubmergedPRHeads(t, []mergedPRHead{{Number: 7, HeadRefOid: earlier}}, nil)
		blocker := advanceUpstream(t, upstream, "blocker.txt", "landed\n")

		res, err := RefreshResumedBase(context.Background(), clone, 42)
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != gitpkg.BaseMergeMerged || res.MergedPR != 0 {
			t.Fatalf("got %+v, want a merge", res)
		}
		gitT(t, clone, "merge-base", "--is-ancestor", blocker, "HEAD")
		gitT(t, clone, "merge-base", "--is-ancestor", openHead, "HEAD")
		if sha := remoteBranchSHA(t, upstream); sha != openHead {
			t.Fatalf("remote branch at %q, want the open PR's head %s untouched", sha, openHead)
		}
	})
}

// The production seam must list only MERGED PRs: listing open ones too would
// reset a branch whose PR is still open.
func TestMergedPRHeadsArgs_OnlyListsMergedPRs(t *testing.T) {
	args := mergedPRHeadsArgs("feat/42-thing")
	follows := func(flag, value string) bool {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == flag {
				return args[i+1] == value
			}
		}
		return false
	}
	if !follows("--state", "merged") || !follows("--head", "feat/42-thing") {
		t.Fatalf("argv = %q, want --state merged and --head feat/42-thing", args)
	}
}

// A run stopped at the review cap leaves uncommitted work on a branch with no
// commits; a resume sets it aside instead of failing at pipeline-start (#3669).
func TestRefreshResumedBase_SetsAsideUncommittedWorkOnABranchWithNoCommits(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	writeFileT(t, filepath.Join(clone, "a.txt"), "uncommitted side\n")
	writeFileT(t, filepath.Join(clone, "new.txt"), "untracked\n")
	base := advanceUpstream(t, upstream, "a.txt", "base side\n")

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != gitpkg.BaseMergeSetAside || res.ConflictReason() != "" || !res.Advanced() {
		t.Fatalf("got %+v, want set_aside", res)
	}
	if head := gitT(t, clone, "rev-parse", "HEAD"); head != base {
		t.Fatalf("HEAD = %s, want origin/main %s", head, base)
	}
	if st := gitT(t, clone, "status", "--porcelain", "--untracked-files=all"); st != "" {
		t.Fatalf("worktree not clean: %s", st)
	}
	stashes := strings.Split(strings.TrimSpace(gitT(t, clone, "stash", "list")), "\n")
	if len(stashes) != 1 || !strings.Contains(stashes[0], "#42") || !strings.Contains(res.Stash, "#42") {
		t.Fatalf("stash list = %q, stash = %q; want one entry naming #42", stashes, res.Stash)
	}
	if !regexp.MustCompile(`^nightgauge #42: .* onto origin/main \(\d{4}-\d{2}-\d{2} UTC\)$`).MatchString(res.Stash) {
		t.Fatalf("stash message %q does not name the issue, base and date", res.Stash)
	}
	got := strings.Join(res.SetAside, ",")
	if !strings.Contains(got, "a.txt") || !strings.Contains(got, "new.txt") {
		t.Fatalf("SetAside = %v, want a.txt and new.txt", res.SetAside)
	}
	// The work is recoverable from the entry.
	if b := gitT(t, clone, "show", "stash@{0}:a.txt"); b != "uncommitted side" {
		t.Fatalf("stashed a.txt = %q", b)
	}
	if b := gitT(t, clone, "show", "stash@{0}^3:new.txt"); b != "untracked" {
		t.Fatalf("stashed new.txt = %q", b)
	}
}

// With branch commits, a CHANGELOG-only committed conflict is still unioned
// and unrelated uncommitted work is kept without a stash entry (#3669 AC 5).
func TestRefreshResumedBase_ChangelogUnionKeepsUnrelatedUncommittedWork(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	commitFile(t, clone, "CHANGELOG.md",
		"# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- base entry\n- branch entry\n")
	writeFileT(t, filepath.Join(clone, "other.txt"), "uncommitted\n")
	advanceUpstream(t, upstream, "CHANGELOG.md",
		"# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- base entry\n- blocker entry\n")

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != gitpkg.BaseMergeChangelogResolved {
		t.Fatalf("got %+v, want changelog_resolved", res)
	}
	if b, _ := os.ReadFile(filepath.Join(clone, "other.txt")); string(b) != "uncommitted\n" {
		t.Fatalf("uncommitted work lost: %q", b)
	}
	assertNoMergeInProgress(t, clone)
}

// The resolved changelogs keep their mode, their final newline and any path,
// and the rest of the merge is in the same commit.
func TestRefreshResumedBase_ChangelogUnionWritesOnlyTheContent(t *testing.T) {
	const head = "# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- base entry\n"
	upstream, clone := baseRefreshRepos(t)
	nested := "my, pkg/CHANGELOG.md"
	if err := os.MkdirAll(filepath.Join(upstream, filepath.Dir(nested)), 0o755); err != nil {
		t.Fatal(err)
	}
	advanceUpstream(t, upstream, nested, head)
	gitT(t, upstream, "update-index", "--chmod=+x", nested)
	gitT(t, upstream, "commit", "-q", "-m", "executable")
	gitT(t, upstream, "checkout", "-q", "-f", "main")
	gitT(t, clone, "pull", "-q", "origin", "main")
	for _, p := range []string{"CHANGELOG.md", nested} {
		commitFile(t, clone, p, head+"- branch entry\n")
	}
	writeFileT(t, filepath.Join(upstream, "CHANGELOG.md"), head+"- blocker entry\n")
	writeFileT(t, filepath.Join(upstream, "blocker.txt"), "landed\n")
	advanceUpstream(t, upstream, nested, head+"- blocker entry\n")

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil || res.Outcome != gitpkg.BaseMergeChangelogResolved || len(res.ConflictFiles) != 2 {
		t.Fatalf("got %+v, %v; want two changelogs resolved", res, err)
	}
	for p, mode := range map[string]string{"CHANGELOG.md": "100644", nested: "100755"} {
		if b, _ := os.ReadFile(filepath.Join(clone, p)); string(b) != head+"- blocker entry\n- branch entry\n" {
			t.Fatalf("%s = %q", p, b)
		}
		if entry := gitT(t, clone, "ls-tree", "HEAD", "--", p); !strings.HasPrefix(entry, mode+" ") {
			t.Fatalf("%s is %q, want mode %s", p, entry, mode)
		}
	}
	if st := gitT(t, clone, "status", "--porcelain"); st != "" {
		t.Fatalf("status = %q, want clean", st)
	}
	if _, err := os.Stat(filepath.Join(clone, "blocker.txt")); err != nil {
		t.Fatalf("base change not merged: %v", err)
	}
}

// A merge git cannot compute, as before git 2.38, skips the refresh: it is an
// error, not a conflict that stops the run.
func TestRefreshResumedBase_UncomputableMergeIsAnError(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	commitFile(t, clone, "work.txt", "work\n")
	advanceUpstream(t, upstream, "blocker.txt", "landed\n")
	before := gitT(t, clone, "rev-parse", "HEAD")

	stubGit(t, "if [ \"$1\" = merge-tree ]; then echo 'usage: git merge-tree' >&2; exit 129; fi")

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err == nil || !strings.Contains(err.Error(), "git 2.38") || !strings.Contains(err.Error(), "usage: git merge-tree") {
		t.Fatalf("err = %v, want git's own message and the version needed", err)
	}
	if res.Outcome != "" || HalfUpdatedStopReason(err) != "" {
		t.Fatalf("got %+v, %v; want a skipped refresh", res, err)
	}
	if after := gitT(t, clone, "rev-parse", "HEAD"); after != before {
		t.Fatalf("HEAD moved %s -> %s", before, after)
	}
}

// stubGit puts a git on PATH that runs script before the real one.
func stubGit(t *testing.T, script string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	writeExecutable(t, filepath.Join(bin, "git"), "#!/bin/sh\n"+script+"\nexec '"+realGit+"' \"$@\"\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	writeFileT(t, path, body)
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// changelogConflictRepos has CHANGELOG.md conflicting between issue 42's branch
// and the base.
func changelogConflictRepos(t *testing.T, branchExtra string) (upstream, clone string) {
	t.Helper()
	const head = "# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- base entry\n"
	upstream, clone = baseRefreshRepos(t)
	commitFile(t, clone, "CHANGELOG.md", branchExtra+head+"- branch entry\n")
	advanceUpstream(t, upstream, "CHANGELOG.md", head+"- blocker entry\n")
	return upstream, clone
}

// A CHANGELOG conflict is resolved only when nothing else conflicts and its
// markers can be read; otherwise the run stops with the tree as found.
func TestRefreshResumedBase_ChangelogConflictThatStillStops(t *testing.T) {
	for _, tc := range []struct {
		name, extra, files, reason string
		other                      bool
	}{
		{"another file conflicts too", "", "CHANGELOG.md,a.txt", "", true},
		{"unreadable markers", ">>>>>>> stray\n", "CHANGELOG.md", "CHANGELOG.md: line 1: unexpected conflict end marker", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream, clone := changelogConflictRepos(t, tc.extra)
			if tc.other {
				commitFile(t, clone, "a.txt", "branch side\n")
				advanceUpstream(t, upstream, "a.txt", "base side\n")
			}
			before := gitT(t, clone, "rev-parse", "HEAD")
			res, err := RefreshResumedBase(context.Background(), clone, 42)
			if err != nil || res.Outcome != gitpkg.BaseMergeConflict ||
				strings.Join(res.ConflictFiles, ",") != tc.files || res.Reason != tc.reason {
				t.Fatalf("got %+v, %v; want a conflict in %s, reason %q", res, err, tc.files, tc.reason)
			}
			if after := gitT(t, clone, "rev-parse", "HEAD"); after != before {
				t.Fatalf("HEAD moved %s -> %s", before, after)
			}
			if st := gitT(t, clone, "status", "--porcelain"); st != "" {
				t.Fatalf("status = %q, want clean", st)
			}
			assertNoMergeInProgress(t, clone)
		})
	}
}

// With the CHANGELOG.md gone on one side there is nothing to union: git leaves
// the edited file in the merged tree without markers, which read as resolved
// and restored the deleted file (#4374).
func TestRefreshResumedBase_ChangelogDeletedOnOneSideStops(t *testing.T) {
	const edited = "# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- base entry\n- new entry\n"
	for _, tc := range []struct {
		name, deletedBy string
		onBranch        bool
	}{
		{"deleted on the branch, edited on the base", "the issue branch", true},
		{"edited on the branch, deleted on the base", "origin/main", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream, clone := baseRefreshRepos(t)
			deleter := upstream
			if tc.onBranch {
				deleter = clone
				advanceUpstream(t, upstream, "CHANGELOG.md", edited)
			} else {
				commitFile(t, clone, "CHANGELOG.md", edited)
			}
			gitT(t, deleter, "rm", "-q", "CHANGELOG.md")
			gitT(t, deleter, "commit", "-q", "-m", "drop the changelog")
			before := gitT(t, clone, "rev-parse", "HEAD")

			res, err := RefreshResumedBase(context.Background(), clone, 42)
			want := "CHANGELOG.md: deleted on one side (" + tc.deletedBy + ") and changed on the other"
			if err != nil || res.Outcome != gitpkg.BaseMergeConflict ||
				strings.Join(res.ConflictFiles, ",") != "CHANGELOG.md" || res.Reason != want {
				t.Fatalf("got %+v, %v; want a conflict in CHANGELOG.md, reason %q", res, err, want)
			}
			if after := gitT(t, clone, "rev-parse", "HEAD"); after != before {
				t.Fatalf("HEAD moved %s -> %s", before, after)
			}
			if st := gitT(t, clone, "status", "--porcelain"); st != "" {
				t.Fatalf("status = %q, want clean", st)
			}
			b, err := os.ReadFile(filepath.Join(clone, "CHANGELOG.md"))
			if tc.onBranch {
				if !os.IsNotExist(err) {
					t.Fatalf("CHANGELOG.md came back (%v):\n%s", err, b)
				}
			} else if err != nil || string(b) != edited {
				t.Fatalf("CHANGELOG.md = %q, %v; want the branch's edit", b, err)
			}
			assertNoMergeInProgress(t, clone)
		})
	}
}

// Both sides adding the file leaves no common ancestor, but two versions to
// union all the same.
func TestRefreshResumedBase_ChangelogAddedOnBothSidesIsUnioned(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	const head = "# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n"
	path := filepath.Join("pkg", "CHANGELOG.md")
	for _, dir := range []string{upstream, clone} {
		if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	commitFile(t, clone, path, head+"- branch entry\n")
	advanceUpstream(t, upstream, path, head+"- blocker entry\n")

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil || res.Outcome != gitpkg.BaseMergeChangelogResolved {
		t.Fatalf("got %+v, %v; want changelog_resolved", res, err)
	}
	b, _ := os.ReadFile(filepath.Join(clone, path))
	if !strings.Contains(string(b), "- branch entry") || !strings.Contains(string(b), "- blocker entry") ||
		strings.Contains(string(b), "<<<<<<<") {
		t.Fatalf("CHANGELOG not unioned:\n%s", b)
	}
	assertNoMergeInProgress(t, clone)
}

// Every conflicted changelog is checked, not only the first: here the root one
// could be unioned and the one after it was deleted (#4374).
func TestRefreshResumedBase_OneDeletedChangelogStopsTheOthers(t *testing.T) {
	upstream, clone := changelogConflictRepos(t, "")
	path := filepath.Join("pkg", "CHANGELOG.md")
	if err := os.MkdirAll(filepath.Join(upstream, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	advanceUpstream(t, upstream, path, "# Changelog\n\n- package entry\n")
	gitT(t, clone, "fetch", "-q", "origin")
	gitT(t, clone, "checkout", "-q", "origin/main", "--", path)
	gitT(t, clone, "commit", "-q", "-m", "add the package changelog")
	gitT(t, clone, "merge", "-q", "-s", "ours", "-m", "take the base", "origin/main")
	gitT(t, clone, "rm", "-q", path)
	gitT(t, clone, "commit", "-q", "-m", "drop the package changelog")
	advanceUpstream(t, upstream, path, "# Changelog\n\n- package entry\n- new entry\n")
	advanceUpstream(t, upstream, "CHANGELOG.md", "# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- another base entry\n")
	head := gitT(t, clone, "rev-parse", "HEAD")

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	want := "pkg/CHANGELOG.md: deleted on one side (the issue branch) and changed on the other"
	if err != nil || res.Outcome != gitpkg.BaseMergeConflict ||
		strings.Join(res.ConflictFiles, ",") != "CHANGELOG.md,pkg/CHANGELOG.md" || res.Reason != want {
		t.Fatalf("got %+v, %v; want a conflict in both, reason %q", res, err, want)
	}
	if got := gitT(t, clone, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD moved to %s", got)
	}
	assertNoMergeInProgress(t, clone)
}

// A changelog each side moved elsewhere has no path with two versions.
func TestRefreshResumedBase_ChangelogMovedTwoWaysStops(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	for dir, to := range map[string]string{clone: "x", upstream: "y"} {
		if err := os.Mkdir(filepath.Join(dir, to), 0o755); err != nil {
			t.Fatal(err)
		}
		gitT(t, dir, "mv", "CHANGELOG.md", to+"/CHANGELOG.md")
		gitT(t, dir, "commit", "-q", "-m", "move the changelog")
	}
	head := gitT(t, clone, "rev-parse", "HEAD")

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil || res.Outcome != gitpkg.BaseMergeConflict ||
		strings.Join(res.ConflictFiles, ",") != "CHANGELOG.md,x/CHANGELOG.md,y/CHANGELOG.md" ||
		res.Reason != "CHANGELOG.md: only one side of the merge has this file, or neither" {
		t.Fatalf("got %+v, %v; want a conflict in all three with a reason", res, err)
	}
	if got := gitT(t, clone, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD moved to %s", got)
	}
	assertNoMergeInProgress(t, clone)
}

func TestParseConflictEntries(t *testing.T) {
	paths, stages, err := parseConflictEntries([]string{
		"100644 aa 1\tb c", "100644 bb 3\tb c", "100644 cc 2\ta"})
	if err != nil || strings.Join(paths, ",") != "b c,a" ||
		stages["b c"] != (conflictStages{stageAncestor: true, stageBase: true}) ||
		stages["a"] != (conflictStages{stageBranch: true}) {
		t.Fatalf("got %q, %v, %v", paths, stages, err)
	}
	for _, bad := range []string{"", "a.txt", "100644 aa 2\t", "100644 2\ta", "100644 aa 0\ta", "100644 aa 4\ta"} {
		if _, _, err := parseConflictEntries([]string{bad}); err == nil || !strings.Contains(err.Error(), "unexpected merge-tree entry") {
			t.Errorf("%q: err = %v, want it refused", bad, err)
		}
	}
}

// A directory the branch split in two leaves git no single place for the base's
// new file there: a conflict that names no path, not a merge that failed to run.
func TestRefreshResumedBase_ConflictWithoutAPathStops(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	writeFileT(t, filepath.Join(upstream, "z", "a"), "first file\nof the directory\n")
	advanceUpstream(t, upstream, filepath.Join("z", "b"), "second file\nquite different\n")
	gitT(t, clone, "pull", "-q", "--ff-only", "origin", "main")
	for from, to := range map[string]string{"a": "x", "b": "y"} {
		if err := os.Mkdir(filepath.Join(clone, to), 0o755); err != nil {
			t.Fatal(err)
		}
		gitT(t, clone, "mv", "z/"+from, to+"/"+from)
	}
	gitT(t, clone, "commit", "-q", "-m", "split z")
	head := gitT(t, clone, "rev-parse", "HEAD")
	advanceUpstream(t, upstream, filepath.Join("z", "new"), "landed\n")

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil || res.Outcome != gitpkg.BaseMergeConflict || !strings.Contains(res.Reason, "no particular file") {
		t.Fatalf("got %+v, %v; want a stop with a reason", res, err)
	}
	if got := gitT(t, clone, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD moved to %s", got)
	}
	assertNoMergeInProgress(t, clone)
}

// commit-tree ignores commit.gpgsign and the fast-forward checks only the new
// commit, so both signature settings of `git merge` are applied by hand.
func TestRefreshResumedBase_HonoursTheSignatureSettings(t *testing.T) {
	setup := func(t *testing.T) string {
		upstream, clone := baseRefreshRepos(t)
		commitFile(t, clone, "work.txt", "work\n")
		advanceUpstream(t, upstream, "blocker.txt", "landed\n")
		gpg := filepath.Join(t.TempDir(), "gpg")
		writeExecutable(t, gpg, "#!/bin/sh\ncat >/dev/null\necho '[GNUPG:] SIG_CREATED ' >&2\n"+
			"echo '-----BEGIN PGP SIGNATURE-----'\necho x\necho '-----END PGP SIGNATURE-----'\n")
		// Pinned: a developer's global config may sign with SSH instead.
		gitT(t, clone, "config", "gpg.format", "openpgp")
		gitT(t, clone, "config", "gpg.program", gpg)
		gitT(t, clone, "config", "commit.gpgsign", "true")
		return clone
	}
	t.Run("commit.gpgsign", func(t *testing.T) {
		clone := setup(t)
		// The local gate turns signing off through these variables, which
		// outrank the clone's config.
		t.Setenv("GIT_CONFIG_COUNT", "1")
		t.Setenv("GIT_CONFIG_KEY_0", "commit.gpgsign")
		t.Setenv("GIT_CONFIG_VALUE_0", "true")
		res, err := RefreshResumedBase(context.Background(), clone, 42)
		if err != nil || res.Outcome != gitpkg.BaseMergeMerged {
			t.Fatalf("got %+v, %v; want merged", res, err)
		}
		if c := gitT(t, clone, "cat-file", "commit", "HEAD"); !strings.Contains(c, "\ngpgsig ") {
			t.Fatalf("the merge commit is not signed:\n%s", c)
		}
	})
	t.Run("merge.verifySignatures", func(t *testing.T) {
		clone := setup(t)
		gitT(t, clone, "config", "merge.verifySignatures", "true")
		res, err := RefreshResumedBase(context.Background(), clone, 42)
		if err != nil || res.Outcome != gitpkg.BaseMergeConflict || !strings.Contains(res.Reason, "origin/main has no valid signature") {
			t.Fatalf("got %+v, %v; want a stop on the unsigned base", res, err)
		}
	})
	// The refresh's own merge commit is unsigned here; only the base counts.
	for _, tc := range []struct{ trust, minTrust, outcome string }{
		{"FULLY", "", gitpkg.BaseMergeMerged},
		{"UNDEFINED", "", gitpkg.BaseMergeConflict},
		{"UNDEFINED", "undefined", gitpkg.BaseMergeMerged},
	} {
		t.Run("signed base, trust "+tc.trust+", minimum "+tc.minTrust, func(t *testing.T) {
			upstream, clone := baseRefreshRepos(t)
			commitFile(t, clone, "work.txt", "work\n")
			gpg := filepath.Join(t.TempDir(), "gpg")
			writeExecutable(t, gpg, "#!/bin/sh\ncat >/dev/null\ncase \"$*\" in\n"+
				"*--verify*) printf '[GNUPG:] NEWSIG\\n[GNUPG:] GOODSIG 0123456789ABCDEF Test\\n[GNUPG:] TRUST_"+tc.trust+" 0 pgp\\n'; exit 0;;\nesac\n"+
				"echo '[GNUPG:] SIG_CREATED ' >&2\n"+
				"echo '-----BEGIN PGP SIGNATURE-----'\necho x\necho '-----END PGP SIGNATURE-----'\n")
			gitT(t, upstream, "config", "gpg.format", "openpgp")
			gitT(t, upstream, "config", "gpg.program", gpg)
			gitT(t, upstream, "config", "commit.gpgsign", "true")
			advanceUpstream(t, upstream, "blocker.txt", "landed\n")
			gitT(t, clone, "config", "gpg.program", gpg)
			gitT(t, clone, "config", "commit.gpgsign", "false")
			gitT(t, clone, "config", "merge.verifySignatures", "true")
			if tc.minTrust != "" {
				gitT(t, clone, "config", "gpg.minTrustLevel", tc.minTrust)
			}
			res, err := RefreshResumedBase(context.Background(), clone, 42)
			if err != nil || res.Outcome != tc.outcome {
				t.Fatalf("got %+v, %v; want %s", res, err, tc.outcome)
			}
		})
	}
}

// git prints its progress before the error of a failed fast-forward; the stop
// reason must be the error.
func TestRefreshResumedBase_FailedFastForwardNamesGitsError(t *testing.T) {
	for _, commits := range []bool{false, true} {
		t.Run(fmt.Sprintf("commits=%v", commits), func(t *testing.T) {
			upstream, clone := baseRefreshRepos(t)
			if commits {
				commitFile(t, clone, "work.txt", "work\n")
			}
			if err := os.Mkdir(filepath.Join(clone, "x"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFileT(t, filepath.Join(clone, "x", "foo"), "untracked\n")
			advanceUpstream(t, upstream, "x", "a file now\n")
			res, err := RefreshResumedBase(context.Background(), clone, 42)
			if err != nil || res.Outcome != gitpkg.BaseMergeConflict || !strings.HasPrefix(res.Reason, "error: ") {
				t.Fatalf("got %+v, %v; want a stop with git's error", res, err)
			}
		})
	}
}

// cancelOnceExists cancels ctx when path appears.
func cancelOnceExists(ctx context.Context, cancel context.CancelFunc, path string) {
	for ctx.Err() == nil {
		if _, err := os.Stat(path); err == nil {
			cancel()
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Cancelling while the merge is computed is a cancellation, not a conflict.
func TestRefreshResumedBase_CancelledWhileComputingTheMerge(t *testing.T) {
	for _, step := range []string{"merge-tree", "cat-file"} {
		t.Run(step, func(t *testing.T) {
			_, clone := changelogConflictRepos(t, "")
			started := filepath.Join(t.TempDir(), "started")
			stubGit(t, "if [ \"$1\" = "+step+" ]; then : > '"+started+"'; exec sleep 30; fi")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go cancelOnceExists(ctx, cancel, started)
			res, err := RefreshResumedBase(ctx, clone, 42)
			if !errors.Is(err, context.Canceled) || res.Outcome != "" {
				t.Fatalf("got %+v, %v; want context.Canceled and no outcome", res, err)
			}
		})
	}
}

// A fast-forward, or the stash before it, killed by a cancellation is a
// cancellation, not a conflict to resolve by hand (#4375).
func TestRefreshResumedBase_CancelledDuringTheFastForward(t *testing.T) {
	for _, tc := range []struct {
		name, command  string
		commits, dirty bool
		stashed        bool
		// names: the error names the entry that holds, or may hold, the work.
		names bool
	}{
		{name: "no commits", command: "merge --autostash"},
		{name: "own commits", command: "merge --autostash", commits: true},
		{name: "after setting work aside", command: "merge --ff-only", dirty: true, stashed: true, names: true},
		{name: "while setting work aside", command: "stash push", dirty: true, names: true},
		{name: "before setting work aside", command: "stash list", dirty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream, clone := baseRefreshRepos(t)
			if tc.commits {
				commitFile(t, clone, "work.txt", "work\n")
			}
			advanceUpstream(t, upstream, "a.txt", "base\n")
			if tc.dirty {
				writeFileT(t, filepath.Join(clone, "a.txt"), "uncommitted\n")
			}
			started := filepath.Join(t.TempDir(), "started")
			stubGit(t, "if [ \"$1 $2\" = '"+tc.command+"' ]; then : > '"+started+"'; exec sleep 30; fi")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go cancelOnceExists(ctx, cancel, started)
			res, err := RefreshResumedBase(ctx, clone, 42)
			if !errors.Is(err, context.Canceled) || res.Outcome != "" || res.ConflictReason() != "" {
				t.Fatalf("got %+v, %v; want context.Canceled and no outcome", res, err)
			}
			if _, statErr := os.Stat(started); statErr != nil {
				t.Fatalf("%s never ran: %v", tc.command, statErr)
			}
			if (res.Stash != "") != tc.stashed {
				t.Fatalf("Stash = %q, want one: %v", res.Stash, tc.stashed)
			}
			if tc.stashed && !strings.Contains(gitT(t, clone, "stash", "list"), res.Stash) {
				t.Fatalf("no stash entry %q", res.Stash)
			}
			if named := strings.Contains(err.Error(), "nightgauge #42: set aside uncommitted work"); named != tc.names {
				t.Fatalf("the error names the stash entry: %v, want %v: %v", named, tc.names, err)
			}
		})
	}
}

// setAside lists the uncommitted work first; a context that has already ended
// there is a cancellation too.
func TestSetAside_CancelledBeforeListingWork(t *testing.T) {
	_, clone := baseRefreshRepos(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := setAside(ctx, &indexLock{workdir: clone}, clone, 42, BaseRefresh{Base: "main"}, "origin/main", time.Now())
	if !errors.Is(err, context.Canceled) || res.Outcome != "" {
		t.Fatalf("got %+v, %v; want context.Canceled and no outcome", res, err)
	}
}

// A fast-forward killed after it took the uncommitted edits leaves them only in
// MERGE_AUTOSTASH, so the cancellation says how to recover them (#4375).
func TestRefreshResumedBase_CancelledFastForwardNamesTheAutostash(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	writeFileT(t, filepath.Join(clone, "mine.txt"), "uncommitted\n")
	gitT(t, clone, "add", "mine.txt")
	advanceUpstream(t, upstream, "a.txt", "base\n")
	id := gitT(t, clone, "stash", "create")
	started := filepath.Join(t.TempDir(), "started")
	stubGit(t, "if [ \"$1 $2\" = 'merge --autostash' ]; then"+
		" git update-ref MERGE_AUTOSTASH "+id+"; git rm -q -f mine.txt; : > '"+started+"'; exec sleep 30; fi")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go cancelOnceExists(ctx, cancel, started)
	res, err := RefreshResumedBase(ctx, clone, 42)
	if !errors.Is(err, context.Canceled) || res.Outcome != "" {
		t.Fatalf("got %+v, %v; want context.Canceled and no outcome", res, err)
	}
	if !strings.Contains(err.Error(), "git stash apply "+id) || !strings.Contains(err.Error(), "git merge --quit") {
		t.Fatalf("the error does not say how to recover the edits: %v", err)
	}
}

// A fast-forward killed mid-checkout leaves the uncommitted edits in
// MERGE_AUTOSTASH and no MERGE_HEAD. The next refresh stops and says so instead
// of going on without them, and its advice restores a usable worktree (#4382).
func TestRefreshResumedBase_LeftoverAutostashFromAKilledFastForward(t *testing.T) {
	ctx := context.Background()
	upstream, clone := baseRefreshRepos(t)
	advanceUpstream(t, upstream, "blocker.txt", "landed\n")
	edited := filepath.Join(clone, "a.txt")
	writeFileT(t, edited, "uncommitted\n")
	gitT(t, clone, "fetch", "-q", "origin")

	// git runs the filter through a shell, so $PPID is the merge writing the file.
	attributes := filepath.Join(clone, ".git", "info", "attributes")
	writeFileT(t, attributes, "blocker.txt filter=die\n")
	gitT(t, clone, "config", "filter.die.smudge", "kill -9 $PPID; cat")
	if out, err := gitCombined(ctx, clone, "merge", "--autostash", "--ff-only", "origin/main"); err == nil {
		t.Fatalf("the merge was not killed: %s", out)
	}
	id := autostashID(ctx, clone)
	if id == "" || mergeInProgress(ctx, clone) {
		t.Fatalf("MERGE_AUTOSTASH = %q, MERGE_HEAD present: %v; want only the autostash", id, mergeInProgress(ctx, clone))
	}
	if body, err := os.ReadFile(edited); err != nil || string(body) != "a\n" {
		t.Fatalf("a.txt = %q, %v; want the edit gone from the worktree", body, err)
	}
	// Left in place, either would make the refresh fail for another reason. The
	// advice names the lock, which the killed merge left behind.
	if err := os.Remove(attributes); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(clone, ".git", "index.lock")); err != nil {
		t.Fatalf("the killed merge left no index.lock: %v", err)
	}

	head := gitT(t, clone, "rev-parse", "HEAD")
	res, err := RefreshResumedBase(ctx, clone, 42)
	if !errors.Is(err, ErrHalfUpdated) || res.Outcome != "" {
		t.Fatalf("got %+v, %v; want ErrHalfUpdated and no outcome", res, err)
	}
	stop := HalfUpdatedStopReason(err)
	if !strings.HasPrefix(stop, "[environment-halt] ") || !strings.Contains(stop, "MERGE_AUTOSTASH") ||
		!strings.Contains(stop, "`git stash apply "+id+"`") || !strings.Contains(stop, "`git merge --quit`") ||
		!strings.Contains(stop, "index.lock") {
		t.Fatalf("stop = %q, want a stop naming MERGE_AUTOSTASH, the lock and the recovery commands", stop)
	}
	if got := gitT(t, clone, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD moved from %s to %s", head, got)
	}

	gitT(t, clone, "stash", "apply", id)
	gitT(t, clone, "merge", "--quit")
	res, err = RefreshResumedBase(ctx, clone, 42)
	if err != nil || res.Outcome != gitpkg.BaseMergeMerged {
		t.Fatalf("got %+v, %v; want a merge once the advice was followed", res, err)
	}
	if body, err := os.ReadFile(edited); err != nil || string(body) != "uncommitted\n" {
		t.Fatalf("a.txt = %q, %v; want the recovered edit", body, err)
	}
}

// git moves HEAD before it reapplies the autostash, so a merge killed in between
// leaves the branch level with the base and the edits missing. That stops too,
// and is not reported as up to date (#4382).
func TestRefreshResumedBase_LeftoverAutostashOnAnUpToDateBranch(t *testing.T) {
	ctx := context.Background()
	upstream, clone := baseRefreshRepos(t)
	base := advanceUpstream(t, upstream, "blocker.txt", "landed\n")
	writeFileT(t, filepath.Join(clone, "a.txt"), "uncommitted\n")
	gitT(t, clone, "fetch", "-q", "origin")
	hook := filepath.Join(clone, ".git", "hooks", "post-merge")
	writeFileT(t, hook, "#!/bin/sh\nkill -9 $PPID\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := gitCombined(ctx, clone, "merge", "--autostash", "--ff-only", "origin/main"); err == nil {
		t.Fatalf("the merge was not killed: %s", out)
	}
	if head := gitT(t, clone, "rev-parse", "HEAD"); head != base || autostashID(ctx, clone) == "" {
		t.Fatalf("HEAD = %s, MERGE_AUTOSTASH = %q; want %s and an autostash", head, autostashID(ctx, clone), base)
	}
	res, err := RefreshResumedBase(ctx, clone, 42)
	if !errors.Is(err, ErrHalfUpdated) || res.Outcome != "" {
		t.Fatalf("got %+v, %v; want ErrHalfUpdated and no outcome", res, err)
	}
}

// A refused fast-forward reapplies the edits and clears MERGE_AUTOSTASH, so the
// next refresh does not take it for a killed one (#4382).
func TestRefreshResumedBase_RefusedFastForwardLeavesNoAutostash(t *testing.T) {
	ctx := context.Background()
	upstream, clone := baseRefreshRepos(t)
	advanceUpstream(t, upstream, "blocker.txt", "landed\n")
	edited, inTheWay := filepath.Join(clone, "a.txt"), filepath.Join(clone, "blocker.txt")
	writeFileT(t, edited, "uncommitted\n")
	writeFileT(t, inTheWay, "in the way\n")
	gitT(t, clone, "fetch", "-q", "origin")
	out, err := gitCombined(ctx, clone, "merge", "--autostash", "--ff-only", "origin/main")
	if err == nil || !strings.Contains(out, "Created autostash") {
		t.Fatalf("the merge was not refused after its autostash: %v: %s", err, out)
	}
	if err := os.Remove(inTheWay); err != nil {
		t.Fatal(err)
	}
	res, err := RefreshResumedBase(ctx, clone, 42)
	if err != nil || res.Outcome != gitpkg.BaseMergeMerged {
		t.Fatalf("got %+v, %v; want a merge after the refused one", res, err)
	}
	if body, err := os.ReadFile(edited); err != nil || string(body) != "uncommitted\n" {
		t.Fatalf("a.txt = %q, %v; want the edit kept", body, err)
	}
}

// A tag or branch called MERGE_AUTOSTASH is not an autostash: it must not stop
// the run or be offered as edits to recover (#4382).
func TestRefreshResumedBase_RefNamedLikeTheAutostash(t *testing.T) {
	for _, kind := range []string{"tag", "branch"} {
		t.Run(kind, func(t *testing.T) {
			_, clone := baseRefreshRepos(t)
			gitT(t, clone, kind, "MERGE_AUTOSTASH")
			res, err := RefreshResumedBase(context.Background(), clone, 42)
			if err != nil || res.Outcome != gitpkg.BaseMergeUpToDate {
				t.Fatalf("got %+v, %v; want up to date", res, err)
			}
			writeFileT(t, filepath.Join(clone, "a.txt"), "uncommitted\n")
			id := gitT(t, clone, "stash", "create")
			gitT(t, clone, "update-ref", "MERGE_AUTOSTASH", id)
			if got := autostashID(context.Background(), clone); got != id {
				t.Fatalf("autostashID = %q, want the real autostash %s", got, id)
			}
		})
	}
}
