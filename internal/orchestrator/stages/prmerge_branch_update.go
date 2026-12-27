package stages

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/forge"
	"github.com/nightgauge/nightgauge/internal/github"
)

// Reasons for a BEHIND pull request the runner could not bring up to date
// (#4362). Neither shares a prefix with the branch-protection reasons, so no
// branch-protection card is raised for them.
const (
	// ReasonBaseKeptMoving (PathPunt): the PR was updated
	// github.MaxBranchUpdates times in this stage run and is BEHIND again.
	ReasonBaseKeptMoving = "base-kept-moving"
	// ReasonBranchUpdateFailed (PathPunt): the forge refused the update for a
	// reason other than a conflict or a rate limit, or the head never moved. The
	// runner itself refuses when the judged head or repository is unknown, or
	// pr_url or the run names another repository (#4367).
	ReasonBranchUpdateFailed = "branch-update-failed"
)

// behindPuntReasons are the reason heads IsBehindPunt accepts. Each one needs a
// rule in internal/terminalkind/table.json, or the stop is recorded as a
// subagent crash (#4473).
var behindPuntReasons = []string{
	ReasonBaseKeptMoving,
	ReasonBranchUpdateFailed,
	ReasonDirtyState + ": BEHIND",
}

// IsBehindPunt reports whether a punt reason only says that the PR is behind
// its base. Such a punt is never a failed fix, so the fix hand-back does not
// report it as an exhausted auto-fix (#4362).
func IsBehindPunt(reason string) bool {
	for _, head := range behindPuntReasons {
		if strings.HasPrefix(reason, head) {
			return true
		}
	}
	return false
}

// branchUpdateBudget counts the branch updates of one stage run. It lives on
// the context because the scheduler shares one runner between concurrent runs
// and calls Run again after a fix hand-back.
type branchUpdateBudget struct{ used int }

type branchUpdateBudgetKey struct{}

// WithBranchUpdateBudget attaches the stage run's branch-update count, starting
// at used. A context that already carries one is returned unchanged, so every
// Run of a stage run draws on the same github.MaxBranchUpdates.
func WithBranchUpdateBudget(ctx context.Context, used int) context.Context {
	if branchUpdateBudgetFrom(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, branchUpdateBudgetKey{}, &branchUpdateBudget{used: used})
}

func branchUpdateBudgetFrom(ctx context.Context) *branchUpdateBudget {
	b, _ := ctx.Value(branchUpdateBudgetKey{}).(*branchUpdateBudget)
	return b
}

// SetBranchUpdater wires the forge call that merges the base into a BEHIND PR.
// Without one a BEHIND PR punts dirty-merge-state, unless its merge queue
// accepts it as it is (#4366).
func (r *DeterministicRunner) SetBranchUpdater(u attention.PullRequestBranchUpdater) {
	r.branchUpdater = u
}

// BranchUpdater returns the wired updater, nil when the runner cannot
// update a BEHIND PR.
func (r *DeterministicRunner) BranchUpdater() attention.PullRequestBranchUpdater {
	return r.branchUpdater
}

// settleAndUpdate settles the snapshot and, while the only blocker is that the
// PR is BEHIND, merges its base into it through the forge and settles again
// (#4362). It returns the snapshot for Decide or the punt that ended it. Each
// update grants one more CI wait; config.ResolvePRMergeTimeout budgets them.
//
// queueReady reports whether the base's merge queue accepts the BEHIND PR as it
// is (#4366). The queue tests the PR on top of its base, so an update would only
// add a CI run: the snapshot is returned with enqueueBehind set and no update
// is made. That needs neither an updater nor any of the update budget. The
// caller's queueReady keeps the status it accepted for the enqueue.
func (r *DeterministicRunner) settleAndUpdate(ctx context.Context, gh ghClient, workdir, repo string, issueNumber, prNumber int, snap PRViewSnapshot, queueReady func(PRViewSnapshot) bool) (_ PRViewSnapshot, enqueueBehind bool, _ *PRMergeResult) {
	budget := branchUpdateBudgetFrom(ctx)
	ciWaits := github.MergeSettlePasses
	for {
		settled, stop := r.settleMergeState(ctx, gh, prNumber, snap, &ciWaits)
		if stop != nil {
			return settled, false, stop
		}
		snap = settled
		if !Decide(snap).UpdateBranch {
			return snap, false, nil
		}
		if queueReady(snap) {
			return snap, true, nil
		}
		if r.branchUpdater == nil || budget == nil {
			return snap, false, nil
		}
		punt := func(reason string) (PRViewSnapshot, bool, *PRMergeResult) {
			logPuntSnapshot(prNumber, reason, snap)
			return snap, false, &PRMergeResult{Path: PathPunt, PRNumber: prNumber, PRState: snap.State, Reason: reason}
		}
		if budget.used >= github.MaxBranchUpdates {
			return punt(fmt.Sprintf("%s: still BEHIND after %d branch updates", ReasonBaseKeptMoving, budget.used))
		}
		owner, name, err := prOwnerRepo(snap.Repo, readPRContextRepo(workdir, issueNumber), repo)
		if err != nil {
			return punt(fmt.Sprintf("%s: %v", ReasonBranchUpdateFailed, err))
		}
		if snap.HeadOID == "" {
			return punt(ReasonBranchUpdateFailed + ": the judged head commit is unknown")
		}
		if err := r.branchUpdater.UpdatePRBranch(ctx, owner, name, prNumber, snap.HeadOID); err != nil {
			switch {
			case errors.Is(err, github.ErrUpdateBranchConflict):
				return punt(ReasonNotMergeable + ": CONFLICTING")
			case errors.Is(err, forge.ErrRateLimited), errors.Is(err, github.ErrRateLimitGated):
				return punt(ReasonRateLimited)
			}
			return punt(fmt.Sprintf("%s: %s", ReasonBranchUpdateFailed, truncateErr(err, 300)))
		}
		budget.used++
		ciWaits++
		log.Printf("pr-merge: PR #%d was BEHIND; asked the forge to merge its base (update %d/%d)",
			prNumber, budget.used, github.MaxBranchUpdates)

		before := snap.HeadOID
		moved, err := r.waitForNewHead(ctx, gh, prNumber, snap)
		if err != nil {
			return punt(classifyFetchError(err))
		}
		snap = moved
		if snap.State == "OPEN" && snap.HeadOID == before && snap.MergeStateStatus == "BEHIND" {
			return punt(ReasonBranchUpdateFailed + ": the head did not move after the forge accepted the update")
		}
	}
}

// waitForNewHead polls until the PR's head commit changes, the PR leaves OPEN,
// or the same head reads CLEAN (it was up to date after all). GitHub accepts an
// update and merges later, so until then the old head still reads BEHIND and
// would be updated again for the same base move. It uses the mergeability
// budget; when no poll could read the PR, the last read error is returned.
func (r *DeterministicRunner) waitForNewHead(ctx context.Context, gh ghClient, prNumber int, before PRViewSnapshot) (PRViewSnapshot, error) {
	last := before
	var readErr error
	read := false
	for poll := 0; poll < r.mergeabilityPollMax; poll++ {
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(r.mergeabilityDelay(poll)):
		}
		snap, err := gh.View(ctx, prNumber)
		if err != nil {
			if isRateLimitErr(err) {
				return last, err
			}
			readErr = err
			continue
		}
		last, read = snap, true
		if snap.State != "OPEN" || snap.HeadOID != before.HeadOID || Decide(snap).ShouldMerge {
			return snap, nil
		}
	}
	if !read {
		return last, readErr
	}
	return last, nil
}

// prOwnerRepo names the repository the update writes to: judged, the one the
// forge returned the judged PR from. prURLRepo (pr_url in pr-{N}.json) and
// runRepo (owner/name, a bare name or "") only cross-check it: when either
// names another repository the update is refused, because the same PR number
// there is a different PR (#4367).
func prOwnerRepo(judged, prURLRepo, runRepo string) (owner, name string, err error) {
	owner, name, found := strings.Cut(judged, "/")
	if !found || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", "", errors.New("the pull request's repository is unknown")
	}
	if prURLRepo != "" && !strings.EqualFold(prURLRepo, judged) {
		return "", "", fmt.Errorf("pr_url names %s but the judged pull request is in %s", prURLRepo, judged)
	}
	want := judged
	if !strings.Contains(runRepo, "/") {
		want = name
	}
	if runRepo != "" && !strings.EqualFold(runRepo, want) {
		return "", "", fmt.Errorf("the run is for %s but the judged pull request is in %s", runRepo, judged)
	}
	return owner, name, nil
}

// fastForwardWorktree brings the worktree's branch up to origin's head after
// the forge moved it, so a fix the skill commits there can be pushed. It only
// fast-forwards, and only when headRef is the branch checked out.
func fastForwardWorktree(ctx context.Context, workdir, headRef string) error {
	if headRef == "" {
		return errors.New("the PR's head branch is unknown")
	}
	current, err := gitCombined(ctx, workdir, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return fmt.Errorf("read the checked-out branch: %w: %s", err, current)
	}
	if current != headRef {
		return fmt.Errorf("worktree is on %q, not the PR branch %q", current, headRef)
	}
	if out, err := gitCombined(ctx, workdir, "fetch", "origin", "refs/heads/"+headRef); err != nil {
		return fmt.Errorf("fetch %s: %w: %s", headRef, err, out)
	}
	if out, err := gitCombined(ctx, workdir, "merge", "--ff-only", "FETCH_HEAD"); err != nil {
		return fmt.Errorf("fast-forward %s: %w: %s", headRef, err, out)
	}
	return nil
}
