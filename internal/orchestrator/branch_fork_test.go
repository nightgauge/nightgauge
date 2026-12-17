package orchestrator

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/gittest"
)

// These tests drive REAL git against a local bare "origin". A fork is a
// property of two object graphs, and a mocked git would only prove the mock
// agrees with the assertion — the pre-#163 failure was precisely that nobody
// had compared the two graphs. The bare-repo remote keeps it hermetic (no
// network) while exercising the same `ls-remote` / `merge-base --is-ancestor`
// plumbing production uses.

// commitFile writes a file and commits it, returning the new HEAD SHA.
func commitFile(t *testing.T, dir, name, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	gittest.Run(t, dir, "add", "-A")
	gittest.Run(t, dir, "commit", "-m", msg)
	return gittest.Run(t, dir, "rev-parse", "HEAD")
}

// forkFixture is an origin bare repo with one `main` commit, plus a working
// clone. Call clone() for a second working copy standing in for the killed
// run that already pushed, or for an operator.
type forkFixture struct {
	root   string
	origin string
	work   string
	t      *testing.T
	n      int
}

func newForkFixture(t *testing.T) *forkFixture {
	t.Helper()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	gittest.Run(t, root, "init", "--bare", "-b", "main", origin)
	gittest.DisarmReceiveMaintenance(t, origin)

	work := filepath.Join(root, "work")
	gittest.Run(t, root, "clone", origin, work)
	gittest.Run(t, work, "config", "user.email", "test@example.com")
	gittest.Run(t, work, "config", "user.name", "Test")
	commitFile(t, work, "README.md", "base\n", "base")
	gittest.Run(t, work, "push", "origin", "main")

	return &forkFixture{root: root, origin: origin, work: work, t: t}
}

// clone returns a second working copy of origin, checked out on main.
func (f *forkFixture) clone() string {
	f.t.Helper()
	f.n++
	dir := filepath.Join(f.root, "other")
	if f.n > 1 {
		dir = filepath.Join(f.root, "other"+string(rune('0'+f.n)))
	}
	gittest.Run(f.t, f.root, "clone", f.origin, dir)
	gittest.Run(f.t, dir, "config", "user.email", "other@example.com")
	gittest.Run(f.t, dir, "config", "user.name", "Other")
	return dir
}

// -----------------------------------------------------------------------
// CheckBranchFork
// -----------------------------------------------------------------------

// TestCheckBranchFork_DetectsWorktreeBaseBehindRemoteHead is the #163 shape:
// a prior stage was killed mid-push having ALREADY pushed, so origin carries a
// commit the retry's worktree has never seen. The retry's branch sits at the
// base. Every push it makes is doomed — and the whole point is that this is
// established at the stage boundary, from the branch's base, WITHOUT the
// worktree having produced or pushed anything.
func TestCheckBranchFork_DetectsWorktreeBaseBehindRemoteHead(t *testing.T) {
	t.Parallel()

	f := newForkFixture(t)
	const branch = "fix/163-orphaned-push"

	// The killed run's orphan: a commit pushed to the branch that this
	// worktree never saw.
	other := f.clone()
	gittest.Run(t, other, "checkout", "-b", branch)
	orphan := commitFile(t, other, "impl.go", "// implementation A\n", "feat: implementation A")
	gittest.Run(t, other, "push", "origin", branch)

	// The retry: branch created from main, nothing done yet, remote never fetched.
	gittest.Run(t, f.work, "checkout", "-b", branch)
	base := gittest.Run(t, f.work, "rev-parse", "HEAD")

	fork := CheckBranchFork(context.Background(), f.work, branch)
	if !fork.Forked() {
		t.Fatalf("expected the branch to be detected as forked BEFORE any work; got state=%q detail=%q",
			fork.State, fork.Detail)
	}
	if fork.RemoteSHA != orphan {
		t.Errorf("RemoteSHA = %q, want the orphaned push %q", fork.RemoteSHA, orphan)
	}
	if fork.LocalSHA != base {
		t.Errorf("LocalSHA = %q, want the worktree base %q", fork.LocalSHA, base)
	}
	if !strings.Contains(fork.Detail, "non-fast-forward") {
		t.Errorf("Detail = %q, want it to name the rejection the run would otherwise hit at push time", fork.Detail)
	}
}

// TestCheckBranchFork_DetectsForkAfterFetch covers the same divergence when the
// remote head IS present locally (the worktree fetched at some point). This
// exercises the `merge-base --is-ancestor` leg rather than the missing-object
// leg, so a fork is caught whether or not the object was ever fetched.
func TestCheckBranchFork_DetectsForkAfterFetch(t *testing.T) {
	t.Parallel()

	f := newForkFixture(t)
	const branch = "fix/163-diverged"

	other := f.clone()
	gittest.Run(t, other, "checkout", "-b", branch)
	commitFile(t, other, "impl.go", "// implementation A\n", "feat: implementation A")
	gittest.Run(t, other, "push", "origin", branch)

	gittest.Run(t, f.work, "checkout", "-b", branch)
	commitFile(t, f.work, "impl.go", "// implementation B\n", "feat: implementation B")
	gittest.Run(t, f.work, "fetch", "origin", branch) // remote head now in the local object store

	fork := CheckBranchFork(context.Background(), f.work, branch)
	if !fork.Forked() {
		t.Fatalf("expected diverged-both-ways to be detected as forked; got state=%q detail=%q",
			fork.State, fork.Detail)
	}
}

// TestCheckBranchFork_CleanWhenRemoteHeadIsAncestor asserts the ordinary
// pipeline shape stays clean: the run pushed its own commit, so origin's head
// is reachable from the local tip and the next stage proceeds. A pre-flight
// that fires here would block every healthy run.
func TestCheckBranchFork_CleanWhenRemoteHeadIsAncestor(t *testing.T) {
	t.Parallel()

	f := newForkFixture(t)
	const branch = "feat/ordinary"

	gittest.Run(t, f.work, "checkout", "-b", branch)
	commitFile(t, f.work, "impl.go", "// work\n", "feat: work")
	gittest.Run(t, f.work, "push", "origin", branch)

	if fork := CheckBranchFork(context.Background(), f.work, branch); fork.Forked() {
		t.Fatalf("a branch the run itself pushed must be clean; got %q (%s)", fork.State, fork.Detail)
	}

	// Still clean once the worktree moves ahead of what it pushed.
	commitFile(t, f.work, "impl.go", "// more work\n", "feat: more work")
	if fork := CheckBranchFork(context.Background(), f.work, branch); fork.Forked() {
		t.Fatalf("a local tip AHEAD of origin must be clean; got %q (%s)", fork.State, fork.Detail)
	}
}

// TestCheckBranchFork_CleanWhenRemoteBranchAbsent covers the first push of a
// run: origin has no such branch, so there is nothing to fork from.
func TestCheckBranchFork_CleanWhenRemoteBranchAbsent(t *testing.T) {
	t.Parallel()

	f := newForkFixture(t)
	const branch = "feat/never-pushed"
	gittest.Run(t, f.work, "checkout", "-b", branch)

	fork := CheckBranchFork(context.Background(), f.work, branch)
	if fork.State != ForkStateClean {
		t.Fatalf("State = %q, want clean when origin has no such branch (detail: %s)", fork.State, fork.Detail)
	}
}

// TestCheckBranchFork_FailsOpen asserts every inability to ESTABLISH the
// comparison degrades to unknown, never to forked. The pre-flight blocks a run;
// an offline laptop or a missing branch must not be able to trigger that.
func TestCheckBranchFork_FailsOpen(t *testing.T) {
	t.Parallel()

	f := newForkFixture(t)

	cases := []struct {
		name   string
		dir    string
		branch string
	}{
		{"not a git repo", t.TempDir(), "feat/x"},
		{"no such local branch", f.work, "feat/does-not-exist"},
		{"empty branch", f.work, ""},
		{"empty dir", "", "feat/x"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fork := CheckBranchFork(context.Background(), tc.dir, tc.branch)
			if fork.State != ForkStateUnknown {
				t.Errorf("State = %q, want unknown (fail-open); detail=%q", fork.State, fork.Detail)
			}
			if fork.Forked() {
				t.Errorf("an unestablished comparison must never report forked")
			}
		})
	}
}

// -----------------------------------------------------------------------
// ReclaimOrphanedRemoteBranch
// -----------------------------------------------------------------------

// TestReclaimOrphanedRemoteBranch_DropsThePipelinesOwnPush is the kill-path
// cleanup: the run committed and pushed, then died. Its remote head is
// contained in its local history, which is the proof of ownership, so origin's
// copy is dropped and the next attempt starts from a clean base.
func TestReclaimOrphanedRemoteBranch_DropsThePipelinesOwnPush(t *testing.T) {
	t.Parallel()

	f := newForkFixture(t)
	const branch = "fix/163-killed-mid-push"

	gittest.Run(t, f.work, "checkout", "-b", branch)
	commitFile(t, f.work, "impl.go", "// half-done\n", "feat: partial")
	gittest.Run(t, f.work, "push", "origin", branch)

	res := ReclaimOrphanedRemoteBranch(context.Background(), f.work, branch)
	if !res.Deleted {
		t.Fatalf("expected the pipeline's own orphaned push to be reclaimed; reason=%s", res.Reason)
	}
	if out := gittest.Run(t, f.work, "ls-remote", "--heads", "origin", "refs/heads/"+branch); out != "" {
		t.Errorf("origin still has %s after reclamation: %s", branch, out)
	}

	// And the next attempt, starting from the base, now sees a clean branch —
	// this is the whole point of the reclamation.
	gittest.Run(t, f.work, "checkout", "main")
	gittest.Run(t, f.work, "branch", "-D", branch)
	gittest.Run(t, f.work, "checkout", "-b", branch)
	if fork := CheckBranchFork(context.Background(), f.work, branch); fork.Forked() {
		t.Errorf("after reclamation the retry must see a clean branch; got %q (%s)", fork.State, fork.Detail)
	}
}

// TestReclaimOrphanedRemoteBranch_LeavesACommitTheRunNeverAuthored is the
// safety property that makes the reclamation legitimate. The second observed
// #163 cause is an operator pushing to a pipeline-owned branch; deleting that
// would destroy work the pipeline cannot recreate. Containment is what tells
// the two apart, and a commit that is not contained is left standing for the
// fork pre-flight to report.
func TestReclaimOrphanedRemoteBranch_LeavesACommitTheRunNeverAuthored(t *testing.T) {
	t.Parallel()

	f := newForkFixture(t)
	const branch = "fix/163-operator-push"

	other := f.clone()
	gittest.Run(t, other, "checkout", "-b", branch)
	foreign := commitFile(t, other, "operator.md", "operator work\n", "docs: operator edit")
	gittest.Run(t, other, "push", "origin", branch)

	// The run's local branch sits at the base and has fetched the remote head,
	// so the object is present — the decision must rest on ancestry, not on
	// whether the object happens to be local.
	gittest.Run(t, f.work, "checkout", "-b", branch)
	gittest.Run(t, f.work, "fetch", "origin", branch)

	res := ReclaimOrphanedRemoteBranch(context.Background(), f.work, branch)
	if res.Deleted {
		t.Fatalf("reclamation must NOT delete a commit this run never authored")
	}
	if !strings.Contains(res.Reason, "never authored") {
		t.Errorf("Reason = %q, want it to say why the deletion was declined", res.Reason)
	}
	if out := gittest.Run(t, f.work, "ls-remote", "--heads", "origin", "refs/heads/"+branch); !strings.Contains(out, foreign) {
		t.Fatalf("the operator's commit %s must survive; ls-remote = %q", foreign, out)
	}
	// The declined case is exactly the one the pre-flight must report.
	if fork := CheckBranchFork(context.Background(), f.work, branch); !fork.Forked() {
		t.Errorf("a foreign remote head must still be reported as a fork; got %q", fork.State)
	}
}

// TestReclaimOrphanedRemoteBranch_RefusesProtectedBranches covers the branches
// no failed run may ever delete. Epic branches are included: they are the
// shared base for every sub-issue in the epic, so one sub-issue's failure must
// not remove the ground its siblings stand on.
func TestReclaimOrphanedRemoteBranch_RefusesProtectedBranches(t *testing.T) {
	t.Parallel()

	f := newForkFixture(t)
	for _, branch := range []string{"main", "master", "develop", "HEAD", "epic/142-wave-one"} {
		res := ReclaimOrphanedRemoteBranch(context.Background(), f.work, branch)
		if res.Deleted {
			t.Errorf("reclaimed protected branch %q — must never happen", branch)
		}
		if !strings.Contains(res.Reason, "protected") {
			t.Errorf("branch %q: Reason = %q, want it to name the protection", branch, res.Reason)
		}
	}
	// main must still be on origin.
	if out := gittest.Run(t, f.work, "ls-remote", "--heads", "origin", "refs/heads/main"); out == "" {
		t.Fatal("origin/main was deleted")
	}
}

// TestReclaimOrphanedRemoteBranch_NoopWhenNothingWasPushed covers the common
// failed run: it never got as far as pushing, so there is no orphan.
func TestReclaimOrphanedRemoteBranch_NoopWhenNothingWasPushed(t *testing.T) {
	t.Parallel()

	f := newForkFixture(t)
	const branch = "feat/never-pushed"
	gittest.Run(t, f.work, "checkout", "-b", branch)
	commitFile(t, f.work, "impl.go", "// local only\n", "feat: local only")

	res := ReclaimOrphanedRemoteBranch(context.Background(), f.work, branch)
	if res.Deleted {
		t.Fatalf("nothing was pushed — there is nothing to reclaim")
	}
	if !strings.Contains(res.Reason, "nothing orphaned") {
		t.Errorf("Reason = %q, want it to say origin has no such branch", res.Reason)
	}
}

// TestReclaimOrphanedRemoteBranch_DeclinesWhenLocalBranchIsGone asserts the
// reclamation cannot fall back to "delete it anyway" once ownership is
// unprovable — without the local branch there is no ancestry to check, and a
// remote head of unknown provenance is exactly what must be preserved.
func TestReclaimOrphanedRemoteBranch_DeclinesWhenLocalBranchIsGone(t *testing.T) {
	t.Parallel()

	f := newForkFixture(t)
	const branch = "fix/163-local-gone"

	gittest.Run(t, f.work, "checkout", "-b", branch)
	commitFile(t, f.work, "impl.go", "// work\n", "feat: work")
	gittest.Run(t, f.work, "push", "origin", branch)
	gittest.Run(t, f.work, "checkout", "main")
	gittest.Run(t, f.work, "branch", "-D", branch)

	res := ReclaimOrphanedRemoteBranch(context.Background(), f.work, branch)
	if res.Deleted {
		t.Fatalf("ownership is unprovable without the local branch — must decline")
	}
	if !strings.Contains(res.Reason, "cannot prove") {
		t.Errorf("Reason = %q, want it to name the missing proof", res.Reason)
	}
}

// -----------------------------------------------------------------------
// ReconcileSelfFork / PreserveStrandedTip (#2699)
// -----------------------------------------------------------------------

// selfForkFixture builds the #2669 shape: origin's PR branch holds C1 on the
// old main; main then advances; the run rebases C1 onto the new main (C1')
// and adds C2. Origin's tip carries C1's content but is not an ancestor.
const changelogBase = "# Changelog\n\n## [Unreleased]\n\n- old a\n- old b\n"

func selfForkFixture(t *testing.T, branch string) (*forkFixture, string) {
	t.Helper()
	f := newForkFixture(t)
	// The #2669 shape: C1 and the base advance both add an entry under the
	// same CHANGELOG heading, a few lines apart, so the rebase rewrites the
	// context of C1's hunk and its patch-id changes.
	commitFile(t, f.work, "CHANGELOG.md", changelogBase, "chore: changelog")
	gittest.Run(t, f.work, "push", "origin", "main")
	gittest.Run(t, f.work, "checkout", "-b", branch)
	commitFile(t, f.work, "CHANGELOG.md",
		strings.Replace(changelogBase, "- old a\n", "- old a\n- C1 entry\n", 1), "feat: C1")
	commitFile(t, f.work, "impl.go", "// impl\n", "feat: C1 impl")
	gittest.Run(t, f.work, "push", "origin", branch)
	remote := gittest.Run(t, f.work, "rev-parse", "HEAD")

	other := f.clone()
	commitFile(t, other, "CHANGELOG.md",
		strings.Replace(changelogBase, "## [Unreleased]\n\n", "## [Unreleased]\n\n- main entry\n", 1),
		"chore: main advances")
	gittest.Run(t, other, "push", "origin", "main")

	gittest.Run(t, f.work, "fetch", "origin", "main")
	gittest.Run(t, f.work, "rebase", "origin/main")
	commitFile(t, f.work, "impl2.go", "// more\n", "feat: C2")
	return f, remote
}

func TestReconcileSelfFork_RecoversRebasedPRBranch(t *testing.T) {
	t.Parallel()

	const branch = "fix/2669-rebased"
	f, remote := selfForkFixture(t, branch)
	ctx := context.Background()
	localTree := gittest.Run(t, f.work, "rev-parse", "HEAD^{tree}")

	if !CheckBranchFork(ctx, f.work, branch).Forked() {
		t.Fatal("precondition: the rebased branch must look forked")
	}
	// Precondition for the #2669 shape: the rebase changed C1's patch-id.
	if pre, post := patchIDOf(t, f.work, remote+"~1"), patchIDOf(t, f.work, "HEAD~2"); pre == post {
		t.Fatal("precondition: rebased C1 must have a different patch-id than origin's copy")
	}
	res := ReconcileSelfFork(ctx, f.work, branch)
	if res.Outcome != SelfForkRecovered {
		t.Fatalf("outcome = %q, want recovered; detail=%q", res.Outcome, res.Detail)
	}
	if got := gittest.Run(t, f.work, "rev-parse", "HEAD"); got != res.NewSHA {
		t.Errorf("HEAD = %s, want recovery commit %s", got, res.NewSHA)
	}
	if got := gittest.Run(t, f.work, "rev-parse", "HEAD^{tree}"); got != localTree {
		t.Errorf("recovery tree %s != verified local tree %s", got, localTree)
	}
	gittest.Run(t, f.work, "merge-base", "--is-ancestor", remote, "HEAD")
	gittest.Run(t, f.work, "push", "origin", "HEAD:refs/heads/"+branch) // no force
	if CheckBranchFork(ctx, f.work, branch).Forked() {
		t.Error("branch still forked after recovery push")
	}
}

func TestReconcileSelfFork_GenuineForkIsLeftAlone(t *testing.T) {
	t.Parallel()

	const branch = "fix/2699-genuine"
	f, _ := selfForkFixture(t, branch)
	ctx := context.Background()

	op := f.clone()
	gittest.Run(t, op, "checkout", branch)
	opSHA := commitFile(t, op, "operator.go", "// operator\n", "fix: operator work")
	gittest.Run(t, op, "push", "origin", branch)
	local := gittest.Run(t, f.work, "rev-parse", "HEAD")

	res := ReconcileSelfFork(ctx, f.work, branch)
	if res.Outcome != SelfForkForked {
		t.Fatalf("outcome = %q, want forked; detail=%q", res.Outcome, res.Detail)
	}
	if len(res.Unmatched) != 1 || res.Unmatched[0] != opSHA {
		t.Errorf("Unmatched = %v, want [%s]", res.Unmatched, opSHA)
	}
	if got := gittest.Run(t, f.work, "rev-parse", "HEAD"); got != local {
		t.Errorf("local branch moved on a genuine fork: %s -> %s", local, got)
	}
	if got, _ := remoteBranchHead(ctx, f.work, branch); got != opSHA {
		t.Errorf("origin moved: %s, want %s", got, opSHA)
	}
}

// A merge of the base into origin's copy adds nothing the rebased local tree
// lacks, so it is a self-fork: the shape the freshness check itself produces.
func TestReconcileSelfFork_OriginBaseMergeIsRecovered(t *testing.T) {
	t.Parallel()

	const branch = "fix/2699-merge"
	f, _ := selfForkFixture(t, branch)
	op := f.clone()
	gittest.Run(t, op, "checkout", branch)
	gittest.Run(t, op, "merge", "--no-ff", "-m", "merge main", "origin/main")
	gittest.Run(t, op, "push", "origin", branch)

	res := ReconcileSelfFork(context.Background(), f.work, branch)
	if res.Outcome != SelfForkRecovered {
		t.Fatalf("outcome = %q, want recovered for a base merge; detail=%q", res.Outcome, res.Detail)
	}
}

// A merge that brings content the local tree lacks stays a genuine fork.
func TestReconcileSelfFork_OriginMergeWithForeignContentIsForked(t *testing.T) {
	t.Parallel()

	const branch = "fix/2699-merge-foreign"
	f, _ := selfForkFixture(t, branch)
	op := f.clone()
	gittest.Run(t, op, "checkout", branch)
	gittest.Run(t, op, "checkout", "-b", "foreign", "origin/main")
	commitFile(t, op, "foreign.txt", "operator work\n", "operator work")
	gittest.Run(t, op, "checkout", branch)
	gittest.Run(t, op, "merge", "--no-ff", "-m", "merge foreign", "foreign")
	gittest.Run(t, op, "push", "origin", branch)
	local := gittest.Run(t, f.work, "rev-parse", "HEAD")

	res := ReconcileSelfFork(context.Background(), f.work, branch)
	if res.Outcome != SelfForkForked {
		t.Fatalf("outcome = %q, want forked; detail=%q", res.Outcome, res.Detail)
	}
	if got := gittest.Run(t, f.work, "rev-parse", "HEAD"); got != local {
		t.Errorf("local branch moved on a genuine fork: %s -> %s", local, got)
	}
}

// A criss-cross has two merge bases; comparing against the one that matches
// origin would call this a self-fork and bury origin's work. Run both ways round
// because which base `git merge-base` names depends on the history.
func TestReconcileSelfFork_CrissCrossIsForked(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, localFile, originFile string }{
		{"local-first", "x.txt", "y.txt"},
		{"origin-first", "y.txt", "x.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newForkFixture(t)
			const branch = "fix/2699-crisscross"
			gittest.Run(t, f.work, "checkout", "-b", "side-x", "origin/main")
			x := commitFile(t, f.work, "x.txt", "x\n", "x")
			gittest.Run(t, f.work, "checkout", "-b", "side-y", "origin/main")
			y := commitFile(t, f.work, "y.txt", "y\n", "y")
			tips := map[string]string{"x.txt": x, "y.txt": y}

			gittest.Run(t, f.work, "checkout", "-b", "theirs", tips[tc.originFile])
			gittest.Run(t, f.work, "merge", "-s", "ours", "--no-ff", "-m", "origin", tips[tc.localFile])
			gittest.Run(t, f.work, "push", "origin", "theirs:refs/heads/"+branch)
			gittest.Run(t, f.work, "checkout", "-b", branch, tips[tc.localFile])
			gittest.Run(t, f.work, "merge", "-s", "ours", "--no-ff", "-m", "local", tips[tc.originFile])

			res := ReconcileSelfFork(context.Background(), f.work, branch)
			if res.Outcome != SelfForkForked {
				t.Fatalf("outcome = %q, want forked; detail=%q", res.Outcome, res.Detail)
			}
		})
	}
}

// Plain merges give both tips both files, so the content test alone would call
// this a self-fork. The history is still a criss-cross and stays a fork.
func TestReconcileSelfFork_CrissCrossWithEqualTreesIsForked(t *testing.T) {
	t.Parallel()

	f := newForkFixture(t)
	const branch = "fix/2749-crisscross"
	gittest.Run(t, f.work, "checkout", "-b", "side-x", "origin/main")
	x := commitFile(t, f.work, "x.txt", "x\n", "x")
	gittest.Run(t, f.work, "checkout", "-b", "side-y", "origin/main")
	y := commitFile(t, f.work, "y.txt", "y\n", "y")

	gittest.Run(t, f.work, "checkout", "-b", "theirs", y)
	gittest.Run(t, f.work, "merge", "--no-ff", "-m", "origin", x)
	gittest.Run(t, f.work, "push", "origin", "theirs:refs/heads/"+branch)
	gittest.Run(t, f.work, "checkout", "-b", branch, x)
	gittest.Run(t, f.work, "merge", "--no-ff", "-m", "local", y)
	if a, b := gittest.Run(t, f.work, "rev-parse", "HEAD^{tree}"), gittest.Run(t, f.work, "rev-parse", "theirs^{tree}"); a != b {
		t.Fatalf("fixture trees differ: %s %s", a, b)
	}

	res := ReconcileSelfFork(context.Background(), f.work, branch)
	if res.Outcome != SelfForkForked {
		t.Fatalf("outcome = %q, want forked; detail=%q", res.Outcome, res.Detail)
	}
	if !strings.Contains(res.Detail, "criss-cross") {
		t.Errorf("detail = %q, want it to name the criss-cross", res.Detail)
	}
}

func TestReconcileSelfFork_CleanWhenFastForward(t *testing.T) {
	t.Parallel()

	f := newForkFixture(t)
	const branch = "fix/2699-clean"
	gittest.Run(t, f.work, "checkout", "-b", branch)
	commitFile(t, f.work, "a.go", "a\n", "a")
	gittest.Run(t, f.work, "push", "origin", branch)
	commitFile(t, f.work, "b.go", "b\n", "b")
	if res := ReconcileSelfFork(context.Background(), f.work, branch); res.Outcome != SelfForkClean {
		t.Fatalf("outcome = %q, want clean", res.Outcome)
	}
}

func TestPreserveStrandedTip_SurvivesBranchDeletion(t *testing.T) {
	t.Parallel()

	f := newForkFixture(t)
	const branch = "fix/2699-stranded"
	gittest.Run(t, f.work, "checkout", "-b", branch)
	tip := commitFile(t, f.work, "w.go", "w\n", "work")
	gittest.Run(t, f.work, "checkout", "main")

	ref, sha, err := PreserveStrandedTip(context.Background(), f.work, 2699, branch)
	if err != nil {
		t.Fatal(err)
	}
	if ref != "refs/nightgauge/stranded/2699" || sha != tip {
		t.Fatalf("got %s=%s, want refs/nightgauge/stranded/2699=%s", ref, sha, tip)
	}
	gittest.Run(t, f.work, "branch", "-D", branch)
	if got := gittest.Run(t, f.work, "rev-parse", ref); got != tip {
		t.Errorf("stranded ref = %s after branch delete, want %s", got, tip)
	}
}

func patchIDOf(t *testing.T, dir, rev string) string {
	t.Helper()
	ids, err := patchIDs(context.Background(), dir, rev+"~1.."+rev)
	if err != nil || len(ids) != 1 {
		t.Fatalf("patch-id of %s: %v %v", rev, ids, err)
	}
	return ids[0].id
}

func TestReconcileSelfFork_RefusesProtectedBranch(t *testing.T) {
	t.Parallel()

	f := newForkFixture(t)
	for _, b := range []string{"main", "epic/42-x", "develop"} {
		if res := ReconcileSelfFork(context.Background(), f.work, b); res.Outcome != SelfForkUnknown ||
			!strings.Contains(res.Detail, "protected") {
			t.Errorf("%s: outcome=%q detail=%q, want a protected-branch refusal", b, res.Outcome, res.Detail)
		}
	}
}

func TestRollbackSelfFork_RestoresLocalTip(t *testing.T) {
	t.Parallel()

	const branch = "fix/2699-rollback"
	f, _ := selfForkFixture(t, branch)
	local := gittest.Run(t, f.work, "rev-parse", "HEAD")
	res := ReconcileSelfFork(context.Background(), f.work, branch)
	if res.Outcome != SelfForkRecovered {
		t.Fatalf("outcome = %q; detail=%q", res.Outcome, res.Detail)
	}
	if err := RollbackSelfFork(context.Background(), f.work, res); err != nil {
		t.Fatal(err)
	}
	if got := gittest.Run(t, f.work, "rev-parse", "HEAD"); got != local {
		t.Errorf("HEAD = %s after rollback, want %s", got, local)
	}
}

type patchID struct{ id, commit string }

// patchIDs returns (test helper) `git patch-id --stable` for every non-merge commit in rng.
// Commits with an empty diff produce no patch-id and are omitted.
func patchIDs(ctx context.Context, dir, rng string) ([]patchID, error) {
	cctx, cancel := context.WithTimeout(ctx, branchForkGitTimeout)
	defer cancel()
	logCmd := exec.CommandContext(cctx, "git", "log", "-p", "--no-merges", "--no-color", rng)
	logCmd.Dir = dir
	patches, err := logCmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git log -p %s: %w", rng, err)
	}
	pidCmd := exec.CommandContext(cctx, "git", "patch-id", "--stable")
	pidCmd.Dir = dir
	pidCmd.Stdin = strings.NewReader(string(patches))
	out, err := pidCmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git patch-id: %w", err)
	}
	var ids []patchID
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 {
			ids = append(ids, patchID{id: f[0], commit: f[1]})
		}
	}
	return ids, nil
}

// rewordFixture pushes a branch whose sole commit W carries the WIP trailer,
// then moves origin's ref to R = W's tree and parent with the trailer dropped:
// the merge queue's API-side reword (#2988). With foreign, R instead carries a
// different tree. With wip false, W is an ordinary commit.
func rewordFixture(t *testing.T, branch string, wip, foreign bool) (f *forkFixture, w, r string) {
	t.Helper()
	f = newForkFixture(t)
	gittest.Run(t, f.work, "checkout", "-b", branch)
	msg := "chore: preserve work"
	if wip {
		msg += "\n\n" + gh.WIPCommitTrailer + ": true"
	}
	w = commitFile(t, f.work, "impl.go", "// impl\n", msg)
	gittest.Run(t, f.work, "push", "origin", branch)

	op := f.clone()
	gittest.Run(t, op, "checkout", branch)
	tree := w + "^{tree}"
	if foreign {
		commitFile(t, op, "foreign.go", "// foreign\n", "tmp")
		tree = "HEAD^{tree}"
	}
	r = gittest.Run(t, op, "commit-tree", tree, "-p", w+"^", "-m", "feat: the PR title")
	gittest.Run(t, op, "push", "--force", "origin", r+":refs/heads/"+branch) // fixture-only API move
	return f, w, r
}

func TestReconcileSelfFork_ResyncsRewordedSoleWIP(t *testing.T) {
	t.Parallel()
	const branch = "fix/3125-resync"
	f, _, r := rewordFixture(t, branch, true, false)
	ctx := context.Background()

	res := ReconcileSelfFork(ctx, f.work, branch)
	if res.Outcome != SelfForkRecovered || !res.Resynced {
		t.Fatalf("outcome = %q resynced=%v, want recovered+resynced; detail=%q", res.Outcome, res.Resynced, res.Detail)
	}
	if got := gittest.Run(t, f.work, "rev-parse", "HEAD"); got != r || res.NewSHA != r {
		t.Errorf("HEAD = %s NewSHA = %s, want reword %s", got, res.NewSHA, r)
	}
	if CheckBranchFork(ctx, f.work, branch).Forked() {
		t.Error("branch still forked after resync")
	}
	if got := gittest.Run(t, f.work, "status", "--porcelain"); got != "" {
		t.Errorf("work tree dirty after resync: %q", got)
	}
	if err := RollbackSelfFork(ctx, f.work, res); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got := gittest.Run(t, f.work, "rev-parse", "HEAD"); got != res.LocalSHA {
		t.Errorf("rollback HEAD = %s, want %s", got, res.LocalSHA)
	}
}

func TestReconcileSelfFork_RewordThenRewindDoesNotReintroduceWIP(t *testing.T) {
	t.Parallel()
	const branch = "fix/3125-rewind"
	f, _, r := rewordFixture(t, branch, true, false)
	ctx := context.Background()
	commitFile(t, f.work, "more.go", "// more\n", "feat: C1")
	commitFile(t, f.work, "more2.go", "// more2\n", "feat: C2")
	localTree := gittest.Run(t, f.work, "rev-parse", "HEAD^{tree}")
	const idFmt = "--format=%s|%B|%an|%ae|%aD|%cn|%ce|%cD|%T"
	before := gittest.Run(t, f.work, "log", idFmt, "HEAD~2..HEAD")

	res := ReconcileSelfFork(ctx, f.work, branch)
	if res.Outcome != SelfForkRecovered || !res.Resynced {
		t.Fatalf("outcome = %q resynced=%v, want recovered+resynced; detail=%q", res.Outcome, res.Resynced, res.Detail)
	}
	gittest.Run(t, f.work, "merge-base", "--is-ancestor", r, "HEAD")
	if got := gittest.Run(t, f.work, "rev-list", "--count", r+"..HEAD"); got != "2" {
		t.Errorf("commits past reword = %s, want 2 (C1, C2 replayed)", got)
	}
	if got := gittest.Run(t, f.work, "log", "--format=%B", "origin/main..HEAD"); strings.Contains(got, gh.WIPCommitTrailer+":") {
		t.Errorf("WIP commit reachable from the PR branch after resync:\n%s", got)
	}
	if got := gittest.Run(t, f.work, "rev-parse", "HEAD^{tree}"); got != localTree {
		t.Errorf("tree %s != pre-call local tree %s", got, localTree)
	}
	if got := gittest.Run(t, f.work, "log", idFmt, r+"..HEAD"); got != before {
		t.Errorf("replayed commits differ in message/identity/tree:\n got %q\nwant %q", got, before)
	}
	if got := gittest.Run(t, f.work, "log", "-1", "--format=%s", "HEAD"); got != "feat: C2" {
		t.Errorf("tip subject = %q, want feat: C2", got)
	}
	gittest.Run(t, f.work, "push", "origin", "HEAD:refs/heads/"+branch) // no force
}

func TestReconcileSelfFork_RewordWithForeignContentIsForked(t *testing.T) {
	t.Parallel()
	const branch = "fix/3125-foreign"
	f, w, _ := rewordFixture(t, branch, true, true)

	res := ReconcileSelfFork(context.Background(), f.work, branch)
	if res.Outcome != SelfForkForked {
		t.Fatalf("outcome = %q, want forked; detail=%q", res.Outcome, res.Detail)
	}
	if got := gittest.Run(t, f.work, "rev-parse", "HEAD"); got != w {
		t.Errorf("local moved on a genuine fork: %s -> %s", w, got)
	}
}

func TestReconcileSelfFork_NonWIPRewordTakesRecoveryCommit(t *testing.T) {
	t.Parallel()
	const branch = "fix/3125-nonwip"
	f, w, r := rewordFixture(t, branch, false, false)

	res := ReconcileSelfFork(context.Background(), f.work, branch)
	if res.Outcome != SelfForkRecovered || res.Resynced {
		t.Fatalf("outcome = %q resynced=%v, want recovered without resync; detail=%q", res.Outcome, res.Resynced, res.Detail)
	}
	if got := gittest.Run(t, f.work, "rev-parse", "HEAD^@"); got != r+"\n"+w {
		t.Errorf("parents = %q, want two-parent recovery (%s, %s)", got, r, w)
	}
}

// Origin's replacement still carries the WIP trailer: not the merge queue's
// reword, so the ordinary two-parent recovery applies.
func TestReconcileSelfFork_WIPTrailerOnOriginIsNotResynced(t *testing.T) {
	t.Parallel()
	const branch = "fix/3125-wiporigin"
	f := newForkFixture(t)
	gittest.Run(t, f.work, "checkout", "-b", branch)
	w := commitFile(t, f.work, "impl.go", "// impl\n", "chore: wip\n\n"+gh.WIPCommitTrailer+": true")
	gittest.Run(t, f.work, "push", "origin", branch)
	op := f.clone()
	gittest.Run(t, op, "fetch", "origin", branch)
	r := gittest.Run(t, op, "commit-tree", w+"^{tree}", "-p", w+"^", "-m", "chore: wip again\n\n"+gh.WIPCommitTrailer+": true")
	gittest.Run(t, op, "push", "--force", "origin", r+":refs/heads/"+branch)

	res := ReconcileSelfFork(context.Background(), f.work, branch)
	if res.Outcome != SelfForkRecovered || res.Resynced {
		t.Fatalf("outcome = %q resynced=%v, want recovered without resync; detail=%q", res.Outcome, res.Resynced, res.Detail)
	}
}
