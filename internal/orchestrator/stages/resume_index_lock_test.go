package stages

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gitpkg "github.com/nightgauge/nightgauge/internal/git"
)

// lockRig drives the index lock from the refresh's own seams (#4345): the lock
// appears just before the first git command starting with plantBefore, and goes
// away on wait number releaseOn (0 keeps it). An empty plantBefore never plants
// it. Nothing depends on timing.
type lockRig struct {
	path        string
	plantBefore string
	releaseOn   int
	// oldGit drops the lines naming the lock, as older git releases do for an
	// autostash and a stash push.
	oldGit bool

	planted bool
	waits   int
	waited  time.Duration
	calls   []string
}

func rigIndexLock(t *testing.T, clone, plantBefore string, releaseOn int) *lockRig {
	t.Helper()
	r := &lockRig{plantBefore: plantBefore, releaseOn: releaseOn,
		path: gitT(t, clone, "rev-parse", "--path-format=absolute", "--git-path", "index.lock")}
	origGit, origSleep := indexLockGit, indexLockSleep
	t.Cleanup(func() { indexLockGit, indexLockSleep = origGit, origSleep })
	indexLockGit = func(ctx context.Context, dir string, args ...string) (string, error) {
		call := strings.Join(args, " ")
		r.calls = append(r.calls, call)
		if r.plantBefore != "" && !r.planted && strings.HasPrefix(call, r.plantBefore) {
			r.planted = true
			writeFileT(t, r.path, "held")
		}
		out, err := origGit(ctx, dir, args...)
		if r.oldGit && err != nil {
			var kept []string
			for _, line := range strings.Split(out, "\n") {
				if !strings.Contains(line, "index.lock") {
					kept = append(kept, line)
				}
			}
			out = strings.Join(kept, "\n")
		}
		return out, err
	}
	indexLockSleep = func(_ context.Context, d time.Duration) error {
		r.waits++
		r.waited += d
		if r.waits == r.releaseOn {
			if err := os.Remove(r.path); err != nil {
				t.Errorf("release the lock: %v", err)
			}
		}
		return nil
	}
	return r
}

func (r *lockRig) count(prefix string) int {
	n := 0
	for _, c := range r.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// assertHeld checks a refresh that gave up on the lock: an error naming the
// lock file, no outcome, the lock file untouched and the 10 s bound kept.
func (r *lockRig) assertHeld(t *testing.T, res BaseRefresh, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), r.path) {
		t.Fatalf("err = %v, want one naming %s", err, r.path)
	}
	if res.Outcome != "" || res.ConflictReason() != "" || len(res.ConflictFiles) != 0 {
		t.Fatalf("got %+v, want no outcome", res)
	}
	if b, readErr := os.ReadFile(r.path); readErr != nil || string(b) != "held" {
		t.Fatalf("lock file = %q (%v), want it untouched", b, readErr)
	}
	if r.waits == 0 || r.waited > 10*time.Second {
		t.Fatalf("waited %s in %d waits, want some and at most 10s", r.waited, r.waits)
	}
}

func (r *lockRig) assertReleased(t *testing.T, res BaseRefresh, err error, outcome string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != outcome {
		t.Fatalf("got %+v, want %s", res, outcome)
	}
	if r.waits != r.releaseOn {
		t.Fatalf("waited %d times, want %d", r.waits, r.releaseOn)
	}
}

const uncommittedEdit = "a\nedited, not committed\n"

// The merge under a held lock: with and without commits (merge and
// fast-forward), clean and dirty, and with a git that does not name the lock.
func TestRefreshResumedBase_IndexLockDuringTheMerge(t *testing.T) {
	for _, commits := range []bool{false, true} {
		for _, dirty := range []bool{false, true} {
			for _, oldGit := range []bool{false, true} {
				name := fmt.Sprintf("commits=%v/dirty=%v/oldGit=%v", commits, dirty, oldGit)
				setup := func(t *testing.T, releaseOn int) (string, *lockRig) {
					upstream, clone := baseRefreshRepos(t)
					if commits {
						commitFile(t, clone, "work.txt", "work\n")
					}
					if dirty {
						writeFileT(t, filepath.Join(clone, "a.txt"), uncommittedEdit)
						writeFileT(t, filepath.Join(clone, "new.txt"), "untracked\n")
					}
					advanceUpstream(t, upstream, "blocker.txt", "landed\n")
					rig := rigIndexLock(t, clone, "merge --autostash", releaseOn)
					rig.oldGit = oldGit
					return clone, rig
				}
				assertEdits := func(t *testing.T, clone string) {
					t.Helper()
					want := ""
					if dirty {
						want = "M a.txt\n?? new.txt" // gitT trims the leading space
						if b, _ := os.ReadFile(filepath.Join(clone, "a.txt")); string(b) != uncommittedEdit {
							t.Fatalf("uncommitted edit = %q", b)
						}
					}
					if st := gitT(t, clone, "status", "--porcelain"); st != want {
						t.Fatalf("status = %q, want %q", st, want)
					}
					assertNoMergeInProgress(t, clone)
				}
				t.Run(name+"/released", func(t *testing.T) {
					clone, rig := setup(t, 2)
					res, err := RefreshResumedBase(context.Background(), clone, 42)
					rig.assertReleased(t, res, err, gitpkg.BaseMergeMerged)
					if _, err := os.Stat(filepath.Join(clone, "blocker.txt")); err != nil {
						t.Fatalf("base change not merged: %v", err)
					}
					assertEdits(t, clone)
				})
				t.Run(name+"/held", func(t *testing.T) {
					clone, rig := setup(t, 0)
					before := gitT(t, clone, "rev-parse", "HEAD")
					res, err := RefreshResumedBase(context.Background(), clone, 42)
					rig.assertHeld(t, res, err)
					if stop := HalfUpdatedStopReason(err); stop != "" {
						t.Fatalf("stop = %q, want none: the tree is as found", stop)
					}
					if after := gitT(t, clone, "rev-parse", "HEAD"); after != before {
						t.Fatalf("HEAD moved %s -> %s", before, after)
					}
					assertEdits(t, clone)
				})
			}
		}
	}
}

// The real sleep, shortened, against a lock in a linked worktree, whose lock
// file is not under the worktree's own .git.
func TestRefreshResumedBase_IndexLockInALinkedWorktree(t *testing.T) {
	origWait, origAbort, origPoll := indexLockWait, indexLockAbortWait, indexLockPoll
	t.Cleanup(func() { indexLockWait, indexLockAbortWait, indexLockPoll = origWait, origAbort, origPoll })
	if total := indexLockWait + indexLockAbortWait; total > 10*time.Second {
		t.Fatalf("total wait %s, want at most 10s", total)
	}
	indexLockWait, indexLockAbortWait, indexLockPoll = 20*time.Millisecond, 10*time.Millisecond, 5*time.Millisecond

	upstream, clone := baseRefreshRepos(t)
	linked := filepath.Join(t.TempDir(), "linked")
	gitT(t, clone, "checkout", "-q", "main")
	gitT(t, clone, "worktree", "add", "-q", linked, "feat/42-thing")
	advanceUpstream(t, upstream, "blocker.txt", "landed\n")
	path := gitT(t, linked, "rev-parse", "--path-format=absolute", "--git-path", "index.lock")
	writeFileT(t, path, "held")

	res, err := RefreshResumedBase(context.Background(), linked, 42)
	if err == nil || !strings.Contains(err.Error(), path) || res.Outcome != "" {
		t.Fatalf("got %+v, %v; want an error naming %s", res, err, path)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lock file removed: %v", err)
	}
}

// A real conflict is not retried, even when an unrelated failure text or the
// file name mentions a lock.
func TestRefreshResumedBase_RealConflictIsNotRetried(t *testing.T) {
	for _, path := range []string{"a.txt", "index.lock", "index.lock': File exists"} {
		t.Run(path, func(t *testing.T) {
			upstream, clone := baseRefreshRepos(t)
			commitFile(t, clone, path, "branch side\n")
			advanceUpstream(t, upstream, path, "base side\n")
			rig := rigIndexLock(t, clone, "", 0)

			res, err := RefreshResumedBase(context.Background(), clone, 42)
			if err != nil {
				t.Fatal(err)
			}
			want := "[merge-conflict] resumed worktree conflicts with origin/main in " + path + " — resolve the merge by hand"
			if got := res.ConflictReason(); got != want {
				t.Fatalf("reason = %q, want %q", got, want)
			}
			if n := rig.count("merge --autostash"); n != 1 || rig.waits != 0 {
				t.Fatalf("%d merge attempts and %d waits, want 1 and 0", n, rig.waits)
			}
			assertNoMergeInProgress(t, clone)
		})
	}
}

// git drops MERGE_AUTOSTASH before an abort takes the index lock, so an abort
// repeated after a blocked one would lose the uncommitted edits.
func TestRefreshResumedBase_BlockedAbortKeepsUncommittedWork(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	commitFile(t, clone, "c.txt", "branch side\n")
	writeFileT(t, filepath.Join(clone, "a.txt"), uncommittedEdit)
	advanceUpstream(t, upstream, "c.txt", "base side\n")
	rig := rigIndexLock(t, clone, "merge --abort", 2)

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	rig.assertReleased(t, res, err, gitpkg.BaseMergeConflict)
	if b, _ := os.ReadFile(filepath.Join(clone, "a.txt")); string(b) != uncommittedEdit {
		t.Fatalf("a.txt = %q, want the uncommitted edit kept", b)
	}
	assertNoMergeInProgress(t, clone)
}

// assertStops checks that an error which left the tree half updated stops the
// run with a reason naming the lock, and not as a conflict.
func assertStops(t *testing.T, r *lockRig, err error) {
	t.Helper()
	stop := HalfUpdatedStopReason(err)
	if !strings.HasPrefix(stop, "[environment-halt] ") || !strings.Contains(stop, r.path) ||
		strings.Contains(stop, "[merge-conflict]") {
		t.Fatalf("stop = %q, want an environment halt naming %s", stop, r.path)
	}
}

// A blocked merge whose abort is blocked for the whole wait stops the run too.
func TestRefreshResumedBase_BlockedMergeThatCannotBeAbortedStops(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	commitFile(t, clone, "work.txt", "work\n")
	advanceUpstream(t, upstream, "blocker.txt", "landed\n")
	rig := rigIndexLock(t, clone, "", 0)
	failFirst("merge --autostash", func(context.Context, string, []string) (string, error) {
		gitT(t, clone, "merge", "--no-commit", "--no-ff", "origin/main")
		writeFileT(t, rig.path, "held")
		return rig.lockText(), errors.New("exit status 128")
	})
	res, err := RefreshResumedBase(context.Background(), clone, 42)
	rig.assertHeld(t, res, err)
	assertStops(t, rig, err)
}

// lockText is git's output for a command the lock blocked.
func (r *lockRig) lockText() string {
	return "error: Unable to create '" + r.path + "': File exists."
}

// A failed merge whose autostash is not back in the tree must not be repeated:
// the repeat could succeed without the uncommitted edits.
func TestRefreshResumedBase_DoesNotRepeatAMergeThatMovedTheEdits(t *testing.T) {
	for _, tc := range []struct {
		name      string
		autostash bool
		extra     string
		want      func(id string) string
	}{
		{"in MERGE_AUTOSTASH", true, "", func(id string) string { return "git stash apply " + id }},
		{"nowhere known", false, "", func(string) string { return "not as they were before the merge" }},
		{"in a stash entry", false, "\nApplying autostash resulted in conflicts.",
			func(string) string { return "left in a stash entry" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream, clone := baseRefreshRepos(t)
			writeFileT(t, filepath.Join(clone, "a.txt"), uncommittedEdit)
			advanceUpstream(t, upstream, "blocker.txt", "landed\n")
			rig := rigIndexLock(t, clone, "", 0)
			attempts, id := 0, ""
			indexLockGit = func(context.Context, string, ...string) (string, error) {
				attempts++
				id = gitT(t, clone, "stash", "create")
				if tc.extra == "" {
					gitT(t, clone, "reset", "-q", "--hard") // clears MERGE_AUTOSTASH, so write it after
				}
				if tc.autostash {
					gitT(t, clone, "update-ref", "MERGE_AUTOSTASH", id)
				}
				return rig.lockText() + tc.extra, errors.New("exit status 128")
			}

			res, err := RefreshResumedBase(context.Background(), clone, 42)
			if err == nil || res.Outcome != "" || attempts != 1 || rig.waits != 0 {
				t.Fatalf("got %+v, %v after %d attempts and %d waits; want an error after one", res, err, attempts, rig.waits)
			}
			if !strings.Contains(err.Error(), rig.path) || !strings.Contains(err.Error(), tc.want(id)) {
				t.Fatalf("err = %v, want it to name the lock and say %q", err, tc.want(id))
			}
			assertStops(t, rig, err)
		})
	}
}

// failFirst makes the first command starting with prefix run fake instead.
func failFirst(prefix string, fake func(ctx context.Context, dir string, args []string) (string, error)) {
	inner, done := indexLockGit, false
	indexLockGit = func(ctx context.Context, dir string, args ...string) (string, error) {
		if !done && strings.HasPrefix(strings.Join(args, " "), prefix) {
			done = true
			return fake(ctx, dir, args)
		}
		return inner(ctx, dir, args...)
	}
}

// A blocked attempt that got as far as MERGE_HEAD is aborted before the repeat.
func TestRefreshResumedBase_BlockedMergeLeftInProgressIsAborted(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	commitFile(t, clone, "work.txt", "work\n")
	advanceUpstream(t, upstream, "blocker.txt", "landed\n")
	rig := rigIndexLock(t, clone, "", 0)
	failFirst("merge --autostash", func(context.Context, string, []string) (string, error) {
		gitT(t, clone, "merge", "--no-commit", "--no-ff", "origin/main")
		return rig.lockText(), errors.New("exit status 128")
	})

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil || res.Outcome != gitpkg.BaseMergeMerged || rig.count("merge --abort") != 1 {
		t.Fatalf("got %+v, %v with calls %q; want merged after one abort", res, err, rig.calls)
	}
	assertNoMergeInProgress(t, clone)
}

// An older git's message with the lock already released is worth one more try.
func TestRefreshResumedBase_RetriesWhenTheLockIsAlreadyGone(t *testing.T) {
	for _, msg := range []string{"fatal: Cannot autostash", "error: could not write index"} {
		t.Run(msg, func(t *testing.T) {
			upstream, clone := baseRefreshRepos(t)
			advanceUpstream(t, upstream, "blocker.txt", "landed\n")
			rig := rigIndexLock(t, clone, "", 0)
			failFirst("merge --autostash", func(context.Context, string, []string) (string, error) {
				return msg, errors.New("exit status 128")
			})
			res, err := RefreshResumedBase(context.Background(), clone, 42)
			if err != nil || res.Outcome != gitpkg.BaseMergeMerged || rig.waits != 1 {
				t.Fatalf("got %+v, %v after %d waits; want merged after one", res, err, rig.waits)
			}
		})
	}
}

// Another process taking the lock right after a real conflict does not make the
// conflict look like a blocked merge. When it also blocks the abort for the
// whole wait, the conflict still stops the run and the edits stay recoverable.
func TestRefreshResumedBase_LockTakenAfterARealConflict(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	commitFile(t, clone, "c.txt", "branch side\n")
	writeFileT(t, filepath.Join(clone, "a.txt"), uncommittedEdit)
	advanceUpstream(t, upstream, "c.txt", "base side\n")
	rig := rigIndexLock(t, clone, "", 0)
	merges := 0
	failFirst("merge --autostash", func(ctx context.Context, dir string, args []string) (string, error) {
		merges++
		out, err := gitCombined(ctx, dir, args...)
		writeFileT(t, rig.path, "held")
		return out, err
	})

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil || res.Outcome != gitpkg.BaseMergeConflict || len(res.ConflictFiles) != 1 || res.Reason != "" {
		t.Fatalf("got %+v, %v; want the conflict on c.txt", res, err)
	}
	if merges += rig.count("merge --autostash"); merges != 1 {
		t.Fatalf("%d merge attempts, want 1", merges)
	}
	if err := os.Remove(rig.path); err != nil {
		t.Fatalf("lock file: %v", err)
	}
	gitT(t, clone, "merge", "--abort")
	if b, _ := os.ReadFile(filepath.Join(clone, "a.txt")); string(b) != uncommittedEdit {
		t.Fatalf("a.txt = %q, want the uncommitted edit kept", b)
	}
}

// An abort that fails for another reason must not forget the edits either.
func TestRefreshResumedBase_FailedAbortKeepsTheAutostash(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	commitFile(t, clone, "c.txt", "branch side\n")
	writeFileT(t, filepath.Join(clone, "a.txt"), uncommittedEdit)
	advanceUpstream(t, upstream, "c.txt", "base side\n")
	rigIndexLock(t, clone, "", 0)
	failFirst("merge --abort", func(context.Context, string, []string) (string, error) {
		gitT(t, clone, "update-ref", "-d", "MERGE_AUTOSTASH")
		return "fatal: something else", errors.New("exit status 128")
	})
	if res, err := RefreshResumedBase(context.Background(), clone, 42); err != nil || res.Outcome != gitpkg.BaseMergeConflict {
		t.Fatalf("got %+v, %v; want the conflict", res, err)
	}
	gitT(t, clone, "merge", "--abort")
	if b, _ := os.ReadFile(filepath.Join(clone, "a.txt")); string(b) != uncommittedEdit {
		t.Fatalf("a.txt = %q, want the uncommitted edit kept", b)
	}
}

func TestRefreshResumedBase_IndexLockDuringTheMergedHeadReset(t *testing.T) {
	setup := func(t *testing.T, releaseOn int) (string, *lockRig) {
		_, clone, merged := squashMergedRepos(t)
		stubmergedPRHeads(t, []mergedPRHead{{Number: 7, HeadRefOid: merged}}, nil)
		return clone, rigIndexLock(t, clone, "reset --hard", releaseOn)
	}
	t.Run("released", func(t *testing.T) {
		clone, rig := setup(t, 1)
		res, err := RefreshResumedBase(context.Background(), clone, 42)
		rig.assertReleased(t, res, err, gitpkg.BaseMergeResetToBase)
	})
	t.Run("held", func(t *testing.T) {
		clone, rig := setup(t, 0)
		res, err := RefreshResumedBase(context.Background(), clone, 42)
		rig.assertHeld(t, res, err)
		if n := rig.count("merge"); n != 0 {
			t.Fatalf("%d merges after a blocked reset, want none", n)
		}
	})
}

func TestRefreshResumedBase_IndexLockWhileSettingWorkAside(t *testing.T) {
	setup := func(t *testing.T, plantBefore string, releaseOn int) (string, *lockRig) {
		upstream, clone := baseRefreshRepos(t)
		writeFileT(t, filepath.Join(clone, "a.txt"), "uncommitted side\n")
		advanceUpstream(t, upstream, "a.txt", "base side\n")
		return clone, rigIndexLock(t, clone, plantBefore, releaseOn)
	}
	stashes := func(t *testing.T, clone string) int {
		return len(strings.Fields(gitT(t, clone, "stash", "list", "--format=%H")))
	}
	for _, cmd := range []string{"stash push", "merge --ff-only"} {
		for _, oldGit := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/oldGit=%v/released", cmd, oldGit), func(t *testing.T) {
				clone, rig := setup(t, cmd, 1)
				rig.oldGit = oldGit
				res, err := RefreshResumedBase(context.Background(), clone, 42)
				rig.assertReleased(t, res, err, gitpkg.BaseMergeSetAside)
				if n := stashes(t, clone); n != 1 {
					t.Fatalf("%d stash entries, want 1", n)
				}
			})
			t.Run(fmt.Sprintf("%s/oldGit=%v/held", cmd, oldGit), func(t *testing.T) {
				clone, rig := setup(t, cmd, 0)
				rig.oldGit = oldGit
				before := gitT(t, clone, "rev-parse", "HEAD")
				res, err := RefreshResumedBase(context.Background(), clone, 42)
				rig.assertHeld(t, res, err)
				if after := gitT(t, clone, "rev-parse", "HEAD"); after != before {
					t.Fatalf("HEAD moved %s -> %s", before, after)
				}
				if cmd == "stash push" {
					b, _ := os.ReadFile(filepath.Join(clone, "a.txt"))
					if n := stashes(t, clone); n != 0 || string(b) != "uncommitted side\n" {
						t.Fatalf("%d stash entries, a.txt = %q; want the tree as found", n, b)
					}
					return
				}
				if n := stashes(t, clone); n != 1 || res.Stash == "" || !strings.Contains(err.Error(), res.Stash) {
					t.Fatalf("%d stash entries, stash %q, err %v; want the error to name the entry", n, res.Stash, err)
				}
			})
		}
	}
	// A stash push can fail after it stored its entry; an older entry with the
	// same message must not be mistaken for it.
	t.Run("entry already made", func(t *testing.T) {
		clone, rig := setup(t, "", 0)
		inner := indexLockGit
		indexLockGit = func(ctx context.Context, dir string, args ...string) (string, error) {
			if args[0] != "stash" {
				return inner(ctx, dir, args...)
			}
			rig.calls = append(rig.calls, "stash push")
			if out, err := gitCombined(ctx, dir, args...); err != nil {
				t.Fatalf("stash: %v: %s", err, out)
			}
			return rig.lockText(), errors.New("exit status 1")
		}
		res, err := RefreshResumedBase(context.Background(), clone, 42)
		if err == nil || res.Outcome != "" || res.Stash == "" || !strings.Contains(err.Error(), res.Stash) {
			t.Fatalf("got %+v, %v; want an error naming the entry", res, err)
		}
		if n := stashes(t, clone); n != 1 || rig.count("stash push") != 1 {
			t.Fatalf("%d entries after %d pushes, want 1 and 1", n, rig.count("stash push"))
		}
	})
	// Every worktree shares the stash list: another one's entry is not ours.
	t.Run("another worktree stashes meanwhile", func(t *testing.T) {
		clone, rig := setup(t, "", 0)
		failFirst("stash push", func(context.Context, string, []string) (string, error) {
			id := gitT(t, clone, "stash", "create")
			gitT(t, clone, "stash", "store", "-m", "On other: unrelated", id)
			return rig.lockText(), errors.New("exit status 1")
		})
		res, err := RefreshResumedBase(context.Background(), clone, 42)
		if err != nil || res.Outcome != gitpkg.BaseMergeSetAside || stashes(t, clone) != 2 {
			t.Fatalf("got %+v, %v; want set_aside beside the other entry", res, err)
		}
	})
	t.Run("same message from an earlier run", func(t *testing.T) {
		clone, _ := setup(t, "", 0)
		if res, err := RefreshResumedBase(context.Background(), clone, 42); err != nil || res.Outcome != gitpkg.BaseMergeSetAside {
			t.Fatalf("first refresh: %+v, %v", res, err)
		}
		gitT(t, clone, "reset", "-q", "--hard", "HEAD~1")
		writeFileT(t, filepath.Join(clone, "a.txt"), "second run\n")
		rig := rigIndexLock(t, clone, "stash push", 1)
		res, err := RefreshResumedBase(context.Background(), clone, 42)
		rig.assertReleased(t, res, err, gitpkg.BaseMergeSetAside)
		if n := stashes(t, clone); n != 2 {
			t.Fatalf("%d stash entries, want 2", n)
		}
	})
}

func TestRefreshResumedBase_IndexLockDuringTheChangelogResolution(t *testing.T) {
	const branchSide = "# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- base entry\n- branch entry\n"
	setup := func(t *testing.T, plantBefore string, releaseOn int) (string, *lockRig) {
		upstream, clone := baseRefreshRepos(t)
		commitFile(t, clone, "CHANGELOG.md", branchSide)
		writeFileT(t, filepath.Join(clone, "a.txt"), uncommittedEdit)
		advanceUpstream(t, upstream, "CHANGELOG.md",
			"# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- base entry\n- blocker entry\n")
		return clone, rigIndexLock(t, clone, plantBefore, releaseOn)
	}
	assertEdit := func(t *testing.T, clone string) {
		t.Helper()
		if b, _ := os.ReadFile(filepath.Join(clone, "a.txt")); string(b) != uncommittedEdit {
			t.Fatalf("a.txt = %q, want the uncommitted edit kept", b)
		}
	}
	commandWaits := int(indexLockWait / indexLockPoll)
	for _, cmd := range []string{"add", "commit"} {
		t.Run(cmd+"/released", func(t *testing.T) {
			clone, rig := setup(t, cmd, 1)
			res, err := RefreshResumedBase(context.Background(), clone, 42)
			rig.assertReleased(t, res, err, gitpkg.BaseMergeChangelogResolved)
			assertEdit(t, clone)
			assertNoMergeInProgress(t, clone)
		})
		// The lock outlasts the commands' wait but not the abort's reserve.
		t.Run(cmd+"/released for the abort", func(t *testing.T) {
			clone, rig := setup(t, cmd, commandWaits+2)
			before := gitT(t, clone, "rev-parse", "HEAD")
			res, err := RefreshResumedBase(context.Background(), clone, 42)
			if err == nil || !strings.Contains(err.Error(), rig.path) || res.Outcome != "" {
				t.Fatalf("got %+v, %v; want an error naming the lock", res, err)
			}
			if strings.Contains(err.Error(), "still in progress") {
				t.Fatalf("err = %v, want no claim of a merge in progress", err)
			}
			if stop := HalfUpdatedStopReason(err); stop != "" {
				t.Fatalf("stop = %q, want none: the tree is as found", stop)
			}
			if after := gitT(t, clone, "rev-parse", "HEAD"); after != before {
				t.Fatalf("HEAD moved %s -> %s", before, after)
			}
			if b, _ := os.ReadFile(filepath.Join(clone, "CHANGELOG.md")); string(b) != branchSide {
				t.Fatalf("CHANGELOG.md = %q, want the branch side restored", b)
			}
			assertEdit(t, clone)
			assertNoMergeInProgress(t, clone)
		})
		t.Run(cmd+"/held", func(t *testing.T) {
			clone, rig := setup(t, cmd, 0)
			res, err := RefreshResumedBase(context.Background(), clone, 42)
			rig.assertHeld(t, res, err)
			if !strings.Contains(err.Error(), "the base merge is still in progress") {
				t.Fatalf("err = %v, want it to say the merge is still in progress", err)
			}
			assertStops(t, rig, err)
			// The edits survive for whoever finishes or aborts the merge.
			if err := os.Remove(rig.path); err != nil {
				t.Fatal(err)
			}
			// The next dispatch must not run on that tree either.
			res, err = RefreshResumedBase(context.Background(), clone, 42)
			if stop := HalfUpdatedStopReason(err); res.Outcome != "" || !strings.HasPrefix(stop, "[environment-halt] ") ||
				!strings.Contains(stop, "MERGE_AUTOSTASH") {
				t.Fatalf("got %+v, stop %q; want an environment halt naming MERGE_AUTOSTASH", res, stop)
			}
			gitT(t, clone, "merge", "--abort")
			assertEdit(t, clone)
		})
	}
}

// Cancelling during the wait stops the refresh with a lock error that keeps the
// cancellation, and still aborts the merge.
func TestRefreshResumedBase_CancelledDuringTheWait(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	commitFile(t, clone, "CHANGELOG.md", "# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- base entry\n- branch entry\n")
	advanceUpstream(t, upstream, "CHANGELOG.md",
		"# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- base entry\n- blocker entry\n")
	rig := rigIndexLock(t, clone, "add", 1)
	release := indexLockSleep
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	indexLockSleep = func(c context.Context, d time.Duration) error {
		_ = release(c, d)
		cancel()
		return c.Err()
	}
	res, err := RefreshResumedBase(ctx, clone, 42)
	if !isLockError(err) || !errors.Is(err, context.Canceled) || res.Outcome != "" {
		t.Fatalf("got %+v, %v; want a cancelled lock error", res, err)
	}
	if rig.waits != 1 {
		t.Fatalf("%d waits, want 1", rig.waits)
	}
	assertNoMergeInProgress(t, clone)
}

// A cancelled refresh stops waiting at once.
func TestIndexLockSleep_StopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := indexLockSleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// An index failure that is not a held lock keeps today's stop.
func TestRefreshResumedBase_OtherIndexFailureStillStops(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	advanceUpstream(t, upstream, "blocker.txt", "landed\n")
	rigIndexLock(t, clone, "", 0)
	indexLockGit = func(context.Context, string, ...string) (string, error) {
		return "error: could not write index", errors.New("exit status 128")
	}
	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil || res.Outcome != gitpkg.BaseMergeConflict || res.Reason != "error: could not write index" {
		t.Fatalf("got %+v, %v; want today's stop", res, err)
	}
}

// A merge an earlier run left open stops the run while paths are unmerged. With
// every path staged it does not: feature-validate concludes it (#2755).
func TestRefreshResumedBase_OpenMergeFromAnEarlierRun(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	commitFile(t, clone, "a.txt", "branch side\n")
	advanceUpstream(t, upstream, "a.txt", "base side\n")
	gitT(t, clone, "fetch", "-q", "origin")
	if out, err := gitCombined(context.Background(), clone, "merge", "origin/main"); err == nil {
		t.Fatalf("merge did not conflict: %s", out)
	}
	_, err := RefreshResumedBase(context.Background(), clone, 42)
	if !strings.HasPrefix(HalfUpdatedStopReason(err), "[environment-halt] ") {
		t.Fatalf("err = %v, want a stop on the unmerged path", err)
	}
	writeFileT(t, filepath.Join(clone, "a.txt"), "resolved\n")
	gitT(t, clone, "add", "a.txt")
	if _, err = RefreshResumedBase(context.Background(), clone, 42); err == nil || HalfUpdatedStopReason(err) != "" {
		t.Fatalf("err = %v, want a skip once every path is staged", err)
	}
}

// git succeeds without naming the lock when it was taken between the merge and
// the autostash reapply. Nothing conflicts, so that is not a conflict.
func TestRefreshResumedBase_LockTakenBeforeTheAutostashReapply(t *testing.T) {
	const changelog = "# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- base entry\n"
	for _, tc := range []struct{ name, hook string }{
		{"merge", "post-merge"},
		{"changelog commit", "post-commit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream, clone := baseRefreshRepos(t)
			if tc.hook == "post-commit" {
				commitFile(t, clone, "CHANGELOG.md", changelog+"- branch entry\n")
				advanceUpstream(t, upstream, "CHANGELOG.md", changelog+"- blocker entry\n")
			} else {
				commitFile(t, clone, "work.txt", "work\n")
				advanceUpstream(t, upstream, "blocker.txt", "landed\n")
			}
			writeFileT(t, filepath.Join(clone, "a.txt"), uncommittedEdit)
			lock := gitT(t, clone, "rev-parse", "--path-format=absolute", "--git-path", "index.lock")
			hook := filepath.Join(clone, ".git", "hooks", tc.hook)
			writeFileT(t, hook, "#!/bin/sh\necho held > '"+lock+"'\n")
			if err := os.Chmod(hook, 0o755); err != nil {
				t.Fatal(err)
			}

			res, err := RefreshResumedBase(context.Background(), clone, 42)
			if res.Outcome != "" || len(res.ConflictFiles) != 0 {
				t.Fatalf("got %+v, %v; want no outcome", res, err)
			}
			assertStops(t, &lockRig{path: lock}, err)
			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			if got := gitT(t, clone, "stash", "show", "-p", "stash@{0}"); !strings.Contains(got, "edited, not committed") {
				t.Fatalf("stash = %q, want the uncommitted edit", got)
			}
		})
	}
}

// git words a kept autostash differently by release, and missing the wording
// reports a merge that lost the uncommitted edits as clean. The outputs are
// those of git 2.53 and 2.56.1.
func TestAutostashLeftover_KnowsEachGitWording(t *testing.T) {
	const merged = "Created autostash: 5d70f1b\nMerge made by the 'ort' strategy.\n"
	for name, tc := range map[string]struct {
		out  string
		left bool
	}{
		"2.53":               {merged + "Applying autostash resulted in conflicts.\nYour changes are safe in the stash.\n", true},
		"2.56 could not run": {merged + "error: could not apply autostash; your changes are safe in the stash\n", true},
		"2.56 conflict":      {merged + "Your local changes are stashed, however applying them\nresulted in conflicts.\n", true},
		"reapplied":          {merged + "Applied autostash.\n", false},
	} {
		if got := autostashLeftover(tc.out) != ""; got != tc.left {
			t.Errorf("%s: left = %v, want %v", name, got, tc.left)
		}
	}
}
