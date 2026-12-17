package stages

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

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
	blocker := advanceUpstream(t, upstream, "blocker.txt", "landed\n")

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != gitpkg.BaseMergeMerged || res.Behind != 1 || res.Ahead != 1 {
		t.Fatalf("got %+v, want a merge", res)
	}
	gitT(t, clone, "merge-base", "--is-ancestor", blocker, "HEAD")
	if parents := strings.Fields(gitT(t, clone, "log", "-1", "--format=%P")); len(parents) != 2 {
		t.Fatalf("HEAD has parents %v, want a merge commit", parents)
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

func TestRefreshResumedBase_RealConflictAbortsAndLeavesTheTreeAsFound(t *testing.T) {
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
