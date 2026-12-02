package orchestrator

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/forge/boardcache"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/hooks"
	"github.com/nightgauge/nightgauge/internal/trust"
	"github.com/nightgauge/nightgauge/pkg/types"
)

// checkEpicCompletion explicitly closes the merged sub-issue and, if its
// parent epic now has all sub-issues closed, auto-closes the epic with a
// comment and a project board move to Done. The epic service integrates the
// epic branch into main before it closes the epic (#2560).
//
// Delegates to hooks.EvaluatePostMerge so the deterministic CLI path
// (`nightgauge hook post-merge`) and the in-process scheduler path
// share one implementation. EvaluatePostMerge closes the sub-issue
// explicitly — important because GitHub's auto-close keyword may not have
// propagated by the time this runs, in which case GetEpicProgress would
// still see the sub-issue as OPEN and the epic check would no-op.
//
// prNumber is the GitHub PR number associated with the merge (0 = unknown,
// which skips the PR-state guard in EvaluatePostMerge).
func (s *Scheduler) checkEpicCompletion(ctx context.Context, item types.BoardItem, prNumber int, alreadyMerged bool) hooks.PostMergeResult {
	ownerPart, repoPart := splitOwnerRepo(item.Repo)
	epicSvc := gh.NewEpicService(s.client)
	epicSvc.SetCheckoutResolver(s.EpicCheckout)
	var prVerifier hooks.PRVerifier
	var boardSvc hooks.BoardSyncer
	if s.client != nil {
		prVerifier = landedQueuePRVerifier{PRService: gh.NewPRService(s.client), sched: s}
		if s.projectNumber > 0 {
			// Through boardcache.WrapProject, so moving the issue to Done drops
			// the daemon's open snapshot for this board (no-op without a cache).
			boardSvc = boardcache.WrapProject(s.boardCache, gh.NewProjectService(s.client, ownerPart, s.projectNumber), ownerPart, s.projectNumber)
		}
	}

	evaluate := s.evaluatePostMergeFn
	if evaluate == nil {
		evaluate = hooks.EvaluatePostMerge
	}
	input := hooks.PostMergeInput{
		IssueNumber:     item.Number,
		RepositoryOwner: ownerPart,
		RepositoryName:  repoPart,
		ProjectNumber:   s.projectNumber,
		PRNumber:        prNumber,
		AlreadyMerged:   alreadyMerged,
		ExcludeLabels:   s.ExcludeLabels(),
	}
	// (#1249) Wire the check reader so the hook observes main after the merge.
	// Through the seam, not gh.NewCIService directly: the CI service speaks REST
	// to api.github.com regardless of the client's GraphQL URL, so a test that
	// builds a Scheduler by hand must not be able to reach the network by
	// omission. NewScheduler installs the real reader.
	if s.client != nil && s.mainCheckReaderFn != nil {
		input.MainChecks = s.mainCheckReaderFn(s.client)
		input.MainCheckWait = hooks.DefaultMainCheckWait()
		// (#2574) Comment the validation marker on a green merge, read
		// through the eligibility gate's trusted-comment filter, so the
		// issue's program dependents are released.
		if s.trustGate != nil {
			marks := validationMarks{Gate: s.trustGate, issues: gh.NewIssueService(s.client)}
			input.ValidationMarks = marks
			input.Remainder = marks                         // the partial-delivery comment, once per PR (#2878)
			input.BodyEditor = gh.NewIssueService(s.client) // tick met criteria (#3318)
		}
	}
	result := evaluate(ctx, s.issueSvc, s.issueSvc, epicSvc, prVerifier, boardSvc, input)

	if result.AutoClosed {
		// Epic fully closed (all sub-issues merged) — bridge "closed" → "ready to
		// ship" with a Discord notification carrying the deploy dispatch command.
		// Notify-only; never auto-submits to stores (#4076). Fire-and-forget on a
		// DETACHED, bounded context: this runs on the pr-merge finalization path,
		// so a hung webhook must not block the pipeline (the pipeline ctx may also
		// be cancelled once the run returns) (#4076 review).
		// The alert and the checkpoint both name the closed
		// epic in its own repository, the one the hook resolved it in (EpicRepo);
		// item.Repo can hold a different issue with that number (#2350, #2377).
		repo, epic := result.EpicRepo, result.EpicNumber
		if repo == "" {
			repo = item.Repo
		}
		// lifecycle: process-lifetime, 35s-bounded — deliberately detached, not
		// routed through goTracked (#491 pin allowlist cites this line).
		go func() {
			nctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 35*time.Second)
			defer cancel()
			s.emitReadyToShipAlert(nctx, repo, epic)
		}()
		if s.epicCheckpoint != nil {
			s.epicCheckpoint(repo, epic)
		}
		s.resolveEpicIntegration(repo, epic)
	} else if result.Integration != nil && result.EpicNumber > 0 {
		// The epic's sub-issues are done but its branch is not on main: it
		// stays open, and a blocked integration needs an operator (#2560).
		repo := result.EpicRepo
		if repo == "" {
			repo = item.Repo
		}
		s.raiseEpicIntegration(repo, result.EpicNumber, *result.Integration)
	}

	// boardSync is logged because the hook is non-blocking: a board that failed
	// to reach Done is otherwise invisible on this path too (#691).
	log.Printf("#%d: post-merge hook: issueClosed=%v autoClosed=%v epic=#%d reason=%s boardSync=%s mainChecks=%s validationMarker=%s",
		item.Number, result.IssueClosed, result.AutoClosed, result.EpicNumber, result.Reason, result.IssueDoneSync, mainCheckWord(result), result.ValidationMarker)
	return result
}

// validationMarks is the in-process post-merge hook's ValidationMarkWriter
// (#2574): comments read through the trust gate, written by node id.
type validationMarks struct {
	*trust.Gate
	issues *gh.IssueService
}

func (m validationMarks) AddComment(ctx context.Context, subjectID, body string) error {
	return m.issues.AddComment(ctx, subjectID, body)
}

// GetEpicSubIssuesByRepo groups an epic's sub-issues by repository for cross-repo dispatch.
func (s *Scheduler) GetEpicSubIssuesByRepo(ctx context.Context, epicOwner, epicRepo string, epicNumber int) (map[string][]types.SubIssueRef, error) {
	epic, err := s.issueSvc.GetEpicProgressByNumber(ctx, epicOwner, epicRepo, epicNumber)
	if err != nil {
		return nil, err
	}

	byRepo := make(map[string][]types.SubIssueRef)
	for _, si := range epic.SubIssues {
		byRepo[si.Repo] = append(byRepo[si.Repo], si)
	}
	return byRepo, nil
}

// FindReadySubIssues returns sub-issues of an epic that are ready and unblocked.
func (s *Scheduler) FindReadySubIssues(ctx context.Context, epicOwner, epicRepo string, epicNumber int) ([]types.SubIssueRef, error) {
	epic, err := s.issueSvc.GetEpicProgressByNumber(ctx, epicOwner, epicRepo, epicNumber)
	if err != nil {
		return nil, err
	}

	var ready []types.SubIssueRef
	for _, si := range epic.SubIssues {
		if !strings.EqualFold(si.State, "OPEN") {
			continue
		}

		// Check if this sub-issue is blocked. Only its blocker list is read,
		// whole; one that cannot be read whole skips the sub-issue.
		siOwner, siRepo := splitOwnerRepo(si.Repo)
		siIssue, err := s.issueSvc.GetIssueWithRelations(ctx, siOwner, siRepo, si.Number, gh.RelationBlockedBy)
		if err != nil {
			log.Printf("warn: failed to check sub-issue #%d: %v", si.Number, err)
			continue
		}

		blocked := false
		for _, blocker := range siIssue.BlockedBy {
			if strings.EqualFold(blocker.State, "OPEN") {
				blocked = true
				break
			}
		}

		if !blocked {
			ready = append(ready, si)
		}
	}

	return ready, nil
}

// mainCheckWord is the log rendering of the #1249 verdict; "-" when the hook
// never reached the observation.
func mainCheckWord(result hooks.PostMergeResult) string {
	if result.MainChecks == nil {
		return "-"
	}
	return string(result.MainChecks.Verdict)
}
