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
	origWait, origPoll := indexLockWait, indexLockPoll
	t.Cleanup(func() { indexLockWait, indexLockPoll = origWait, origPoll })
	if indexLockWait > 10*time.Second {
		t.Fatalf("total wait %s, want at most 10s", indexLockWait)
	}
	indexLockWait, indexLockPoll = 20*time.Millisecond, 5*time.Millisecond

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

// A real conflict is reported without touching the worktree or waiting,
// whatever the file is called.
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
			if len(rig.calls) != 0 || rig.waits != 0 {
				t.Fatalf("calls %q and %d waits, want the worktree left alone", rig.calls, rig.waits)
			}
			assertNoMergeInProgress(t, clone)
		})
	}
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
			if tc.autostash && !strings.Contains(err.Error(), "git merge --quit") {
				t.Fatalf("err = %v, want it to say how to clear MERGE_AUTOSTASH", err)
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

// Command output can carry file names, and a file can be called anything: only
// git's own line names the lock. Unmerged paths are not a blocked command.
func TestIndexLockBlocked(t *testing.T) {
	_, clone := baseRefreshRepos(t)
	ctx := context.Background()
	lock, err := newIndexLock(ctx, clone)
	if err != nil {
		t.Fatal(err)
	}
	rig := &lockRig{path: lock.path}
	check := func(name, out string, blocked, certain bool) {
		t.Helper()
		if b, c := lock.blocked(ctx, out); b != blocked || c != certain {
			t.Errorf("%s: blocked = %v, %v; want %v, %v", name, b, c, blocked, certain)
		}
	}
	check("git names the lock", "Updating a..b\n"+rig.lockText(), true, true)
	check("a file named like the message", "CONFLICT (content): Merge conflict in index.lock': File exists\n"+
		"\terror: Unable to create 'x/index.lock': File exists", false, false)

	writeFileT(t, rig.path, "held")
	check("the lock exists", "error: something", true, true)
	if err := os.Remove(rig.path); err != nil {
		t.Fatal(err)
	}
	commitFile(t, clone, "a.txt", "one\n")
	gitT(t, clone, "checkout", "-q", "-b", "other", "HEAD~1")
	commitFile(t, clone, "a.txt", "two\n")
	if out, err := gitCombined(ctx, clone, "merge", "feat/42-thing"); err == nil {
		t.Fatalf("merge did not conflict: %s", out)
	}
	writeFileT(t, rig.path, "held")
	check("unmerged paths", "error: something", false, false)
}

// A real conflict under a lock held for the whole refresh is still that
// conflict, found without the lock and with no merge left in progress.
func TestRefreshResumedBase_RealConflictUnderAHeldLock(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	commitFile(t, clone, "c.txt", "branch side\n")
	writeFileT(t, filepath.Join(clone, "a.txt"), uncommittedEdit)
	advanceUpstream(t, upstream, "c.txt", "base side\n")
	rig := rigIndexLock(t, clone, "", 0)
	writeFileT(t, rig.path, "held")

	res, err := RefreshResumedBase(context.Background(), clone, 42)
	if err != nil || rig.waits != 0 {
		t.Fatalf("got %+v, %v after %d waits; want the conflict at once", res, err, rig.waits)
	}
	const want = "[merge-conflict] resumed worktree conflicts with origin/main in c.txt — resolve the merge by hand"
	if got := res.ConflictReason(); got != want {
		t.Fatalf("reason = %q, want %q", got, want)
	}
	if b, _ := os.ReadFile(filepath.Join(clone, "a.txt")); string(b) != uncommittedEdit {
		t.Fatalf("a.txt = %q, want the uncommitted edit kept", b)
	}
	assertNoMergeInProgress(t, clone)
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
	// git stores the entry and deletes the untracked files, then its own
	// `reset --hard` hits the lock: the tracked edits are still in the tree.
	halfStash := func(t *testing.T, releaseOn int) (string, *lockRig) {
		clone, rig := setup(t, "", releaseOn)
		writeFileT(t, filepath.Join(clone, "new.txt"), "untracked\n")
		inner := indexLockGit
		indexLockGit = func(ctx context.Context, dir string, args ...string) (string, error) {
			out, err := inner(ctx, dir, args...)
			if args[0] != "stash" {
				return out, err
			}
			if err != nil {
				t.Fatalf("stash: %v: %s", err, out)
			}
			writeFileT(t, filepath.Join(clone, "a.txt"), "uncommitted side\n")
			writeFileT(t, rig.path, "held")
			return rig.lockText(), errors.New("exit status 1")
		}
		return clone, rig
	}
	assertRecoverable := func(t *testing.T, clone string, rig *lockRig) {
		t.Helper()
		if n := stashes(t, clone); n != 1 || rig.count("stash push") != 1 {
			t.Fatalf("%d entries after %d pushes, want 1 and 1", n, rig.count("stash push"))
		}
		if a, u := gitT(t, clone, "show", "stash@{0}:a.txt"), gitT(t, clone, "show", "stash@{0}^3:new.txt"); a != "uncommitted side" || u != "untracked" {
			t.Fatalf("stashed a.txt = %q, new.txt = %q", a, u)
		}
	}
	t.Run("interrupted after storing the entry/released", func(t *testing.T) {
		clone, rig := halfStash(t, 2)
		res, err := RefreshResumedBase(context.Background(), clone, 42)
		rig.assertReleased(t, res, err, gitpkg.BaseMergeSetAside)
		if head, base := gitT(t, clone, "rev-parse", "HEAD"), gitT(t, clone, "rev-parse", "origin/main"); head != base {
			t.Fatalf("HEAD = %s, want the base %s", head, base)
		}
		if st := gitT(t, clone, "status", "--porcelain"); st != "" {
			t.Fatalf("status = %q, want clean", st)
		}
		assertRecoverable(t, clone, rig)
	})
	t.Run("interrupted after storing the entry/held", func(t *testing.T) {
		clone, rig := halfStash(t, 0)
		res, err := RefreshResumedBase(context.Background(), clone, 42)
		rig.assertHeld(t, res, err)
		assertStops(t, rig, err)
		id := gitT(t, clone, "rev-parse", "stash@{0}")
		if res.Stash == "" || !strings.Contains(err.Error(), res.Stash) || !strings.Contains(err.Error(), "git stash apply "+id) {
			t.Fatalf("stash %q, err %v; want the error to name the entry and %s", res.Stash, err, id)
		}
		assertRecoverable(t, clone, rig)
	})
	t.Run("interrupted after storing the entry/already reset", func(t *testing.T) {
		clone, rig := setup(t, "", 0)
		failFirst("stash push", func(ctx context.Context, dir string, args []string) (string, error) {
			if out, err := gitCombined(ctx, dir, args...); err != nil {
				t.Fatalf("stash: %v: %s", err, out)
			}
			return rig.lockText(), errors.New("exit status 1")
		})
		res, err := RefreshResumedBase(context.Background(), clone, 42)
		rig.assertReleased(t, res, err, gitpkg.BaseMergeSetAside)
	})
	t.Run("interrupted after storing the entry/beside another worktree's", func(t *testing.T) {
		clone, rig := halfStash(t, 1)
		inner := indexLockGit
		indexLockGit = func(ctx context.Context, dir string, args ...string) (string, error) {
			out, err := inner(ctx, dir, args...)
			if args[0] == "stash" { // listed first, as the newest
				if e := os.Remove(rig.path); e != nil {
					t.Fatal(e)
				}
				writeFileT(t, filepath.Join(clone, "a.txt"), "someone else's edit\n")
				other := gitT(t, clone, "stash", "create")
				gitT(t, clone, "stash", "store", "-m", "On feat/42-thing: "+args[len(args)-1], other)
				writeFileT(t, filepath.Join(clone, "a.txt"), "uncommitted side\n")
				writeFileT(t, rig.path, "held")
			}
			return out, err
		}
		res, err := RefreshResumedBase(context.Background(), clone, 42)
		rig.assertReleased(t, res, err, gitpkg.BaseMergeSetAside)
		if b := gitT(t, clone, "show", "stash@{1}:a.txt"); stashes(t, clone) != 2 || b != "uncommitted side" {
			t.Fatalf("own entry holds %q, want this worktree's edit", b)
		}
	})
	t.Run("interrupted after storing the entry/reset fails otherwise", func(t *testing.T) {
		clone, _ := halfStash(t, 1)
		failFirst("reset --hard", func(context.Context, string, []string) (string, error) {
			return "fatal: disk full", errors.New("exit status 128")
		})
		// The lock is gone, so nothing may blame it for the failure.
		inner := indexLockGit
		indexLockGit = func(ctx context.Context, dir string, args ...string) (string, error) {
			if args[0] == "reset" {
				_ = os.Remove(filepath.Join(clone, ".git", "index.lock"))
			}
			return inner(ctx, dir, args...)
		}
		_, err := RefreshResumedBase(context.Background(), clone, 42)
		stop := HalfUpdatedStopReason(err)
		if !strings.Contains(stop, "disk full") || !strings.Contains(stop, "git stash apply ") || strings.Contains(stop, "another git process") {
			t.Fatalf("stop = %q, want git's own error and the recovery command", stop)
		}
	})
	t.Run("interrupted after storing the entry/cancelled", func(t *testing.T) {
		clone, _ := halfStash(t, 0)
		indexLockSleep = func(context.Context, time.Duration) error { return context.Canceled }
		_, err := RefreshResumedBase(context.Background(), clone, 42)
		if !errors.Is(err, context.Canceled) || HalfUpdatedStopReason(err) == "" {
			t.Fatalf("err = %v, want a stop that keeps the cancellation", err)
		}
	})
	t.Run("unreadable stash list after a blocked push", func(t *testing.T) {
		clone, rig := setup(t, "", 0)
		failFirst("stash push", func(context.Context, string, []string) (string, error) {
			stubGit(t, "if [ \"$1 $2\" = 'stash list' ]; then exit 128; fi")
			return rig.lockText(), errors.New("exit status 1")
		})
		_, err := RefreshResumedBase(context.Background(), clone, 42)
		assertStops(t, rig, err)
	})
	// Another worktree of the issue can add an entry with the same message. It
	// does not hold these edits, so resetting would lose them.
	for _, tc := range []struct {
		name  string
		store func(t *testing.T, clone string) string
	}{
		{"made on another commit", func(t *testing.T, clone string) string {
			gitT(t, clone, "stash", "push", "-q")
			gitT(t, clone, "checkout", "-q", "--detach")
			gitT(t, clone, "commit", "-q", "--allow-empty", "-m", "same tree")
			writeFileT(t, filepath.Join(clone, "a.txt"), "uncommitted side\n")
			id := gitT(t, clone, "stash", "create")
			gitT(t, clone, "checkout", "-q", "-f", "feat/42-thing")
			gitT(t, clone, "stash", "pop", "-q")
			return id
		}},
		{"with other edits", func(t *testing.T, clone string) string {
			writeFileT(t, filepath.Join(clone, "a.txt"), "someone else's edit\n")
			id := gitT(t, clone, "stash", "create")
			writeFileT(t, filepath.Join(clone, "a.txt"), "uncommitted side\n")
			return id
		}},
	} {
		t.Run("same message from another worktree "+tc.name, func(t *testing.T) {
			clone, rig := setup(t, "", 0)
			failFirst("stash push", func(_ context.Context, _ string, args []string) (string, error) {
				id := tc.store(t, clone)
				gitT(t, clone, "stash", "store", "-m", "On feat/42-thing: "+args[len(args)-1], id)
				return rig.lockText(), errors.New("exit status 1")
			})
			res, err := RefreshResumedBase(context.Background(), clone, 42)
			if res.Outcome != "" {
				t.Fatalf("got %+v, %v; want no outcome", res, err)
			}
			assertStops(t, rig, err)
			if b, _ := os.ReadFile(filepath.Join(clone, "a.txt")); rig.count("reset") != 0 || string(b) != "uncommitted side\n" {
				t.Fatalf("calls %q, a.txt = %q; want no reset and the edit kept", rig.calls, b)
			}
		})
	}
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
	t.Run("released", func(t *testing.T) {
		clone, rig := setup(t, "merge --autostash", 1)
		res, err := RefreshResumedBase(context.Background(), clone, 42)
		rig.assertReleased(t, res, err, gitpkg.BaseMergeChangelogResolved)
		assertEdit(t, clone)
		assertNoMergeInProgress(t, clone)
	})
	t.Run("held", func(t *testing.T) {
		clone, rig := setup(t, "merge --autostash", 0)
		before := gitT(t, clone, "rev-parse", "HEAD")
		res, err := RefreshResumedBase(context.Background(), clone, 42)
		rig.assertHeld(t, res, err)
		if stop := HalfUpdatedStopReason(err); stop != "" {
			t.Fatalf("stop = %q, want none: the tree is as found", stop)
		}
		if after := gitT(t, clone, "rev-parse", "HEAD"); after != before {
			t.Fatalf("HEAD moved %s -> %s", before, after)
		}
		if b, _ := os.ReadFile(filepath.Join(clone, "CHANGELOG.md")); string(b) != branchSide {
			t.Fatalf("CHANGELOG.md = %q, want the branch side", b)
		}
		assertEdit(t, clone)
		assertNoMergeInProgress(t, clone)
	})
}

// Cancelling during the wait stops the refresh with a lock error that keeps the
// cancellation, and leaves no merge in progress.
func TestRefreshResumedBase_CancelledDuringTheWait(t *testing.T) {
	upstream, clone := baseRefreshRepos(t)
	commitFile(t, clone, "CHANGELOG.md", "# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- base entry\n- branch entry\n")
	advanceUpstream(t, upstream, "CHANGELOG.md",
		"# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- base entry\n- blocker entry\n")
	rig := rigIndexLock(t, clone, "merge --autostash", 1)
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

// A run cancelled while the tree is checked after a blocked command is a
// cancellation, not a half-updated worktree (#4375).
func TestRefreshResumedBase_CancelledDuringTheCheckAfterABlockedCommand(t *testing.T) {
	for _, tc := range []struct{ command, dirtyFile string }{
		{"merge --autostash", "mine.txt"},
		{"stash push", "a.txt"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			upstream, clone := baseRefreshRepos(t)
			advanceUpstream(t, upstream, "a.txt", "base\n")
			edited := filepath.Join(clone, tc.dirtyFile)
			writeFileT(t, edited, "uncommitted\n")
			rigIndexLock(t, clone, "", 0)
			lockPath := gitT(t, clone, "rev-parse", "--path-format=absolute", "--git-path", "index.lock")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			indexLockGit = func(_ context.Context, _ string, args ...string) (string, error) {
				if !strings.HasPrefix(strings.Join(args, " "), tc.command) {
					t.Errorf("ran git %v, want only %s", args, tc.command)
				}
				cancel() // the check that follows starts with an ended context
				return "fatal: Unable to create '" + lockPath + "': File exists.", errors.New("exit status 128")
			}
			indexLockSleep = func(c context.Context, _ time.Duration) error { return c.Err() }
			res, err := RefreshResumedBase(ctx, clone, 42)
			if !errors.Is(err, context.Canceled) || res.Outcome != "" {
				t.Fatalf("got %+v, %v; want context.Canceled and no outcome", res, err)
			}
			if stop := HalfUpdatedStopReason(err); stop != "" {
				t.Fatalf("stop = %q, want none: nothing in the tree changed", stop)
			}
			if b, readErr := os.ReadFile(edited); readErr != nil || string(b) != "uncommitted\n" {
				t.Fatalf("%s = %q (%v), want the edit in place", tc.dirtyFile, b, readErr)
			}
		})
	}
}

// Edits left in a stash entry by a merge are reported as such even when the run
// is cancelled before the check, not booked as a conflict (#4375).
func TestCheckReapplied_CancelledStillNamesTheStash(t *testing.T) {
	_, clone := baseRefreshRepos(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := "Applying autostash resulted in conflicts.\nYour changes are safe in the stash."
	if autostashLeftover(out) == "" {
		t.Fatal("the output does not read as a leftover autostash")
	}
	if err := (&indexLock{workdir: clone}).checkReapplied(ctx, out); !errors.Is(err, ErrHalfUpdated) {
		t.Fatalf("err = %v, want ErrHalfUpdated", err)
	}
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
	writeFileT(t, filepath.Join(clone, "CHANGELOG.md"), "uncommitted\n")
	gitT(t, clone, "fetch", "-q", "origin")
	if out, err := gitCombined(context.Background(), clone, "merge", "--autostash", "origin/main"); err == nil {
		t.Fatalf("merge did not conflict: %s", out)
	}
	_, err := RefreshResumedBase(context.Background(), clone, 42)
	stop := HalfUpdatedStopReason(err)
	if !strings.HasPrefix(stop, "[environment-halt] ") || !strings.Contains(stop, "MERGE_AUTOSTASH") {
		t.Fatalf("stop = %q, want a stop on the unmerged path naming MERGE_AUTOSTASH", stop)
	}
	writeFileT(t, filepath.Join(clone, "a.txt"), "resolved\n")
	gitT(t, clone, "add", "a.txt")
	_, err = RefreshResumedBase(context.Background(), clone, 42)
	if stop := HalfUpdatedStopReason(err); !strings.Contains(stop, "MERGE_AUTOSTASH") {
		t.Fatalf("stop = %q, want a stop while MERGE_AUTOSTASH holds edits", stop)
	}
	gitT(t, clone, "update-ref", "-d", "MERGE_AUTOSTASH")
	if _, err = RefreshResumedBase(context.Background(), clone, 42); err == nil || HalfUpdatedStopReason(err) != "" {
		t.Fatalf("err = %v, want a skip once every path is staged", err)
	}
}

// git succeeds without naming the lock when it was taken between the merge and
// the autostash reapply. Nothing conflicts, so that is not a conflict.
func TestRefreshResumedBase_LockTakenBeforeTheAutostashReapply(t *testing.T) {
	const changelog = "# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- base entry\n"
	for _, name := range []string{"merge", "changelog resolution"} {
		t.Run(name, func(t *testing.T) {
			upstream, clone := baseRefreshRepos(t)
			if name == "changelog resolution" {
				commitFile(t, clone, "CHANGELOG.md", changelog+"- branch entry\n")
				advanceUpstream(t, upstream, "CHANGELOG.md", changelog+"- blocker entry\n")
			} else {
				commitFile(t, clone, "work.txt", "work\n")
				advanceUpstream(t, upstream, "blocker.txt", "landed\n")
			}
			writeFileT(t, filepath.Join(clone, "a.txt"), uncommittedEdit)
			lock := gitT(t, clone, "rev-parse", "--path-format=absolute", "--git-path", "index.lock")
			hook := filepath.Join(clone, ".git", "hooks", "post-merge")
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
