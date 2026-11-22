package orchestrator

// Dependabot supervisor (#3477 Part B).
//
// Dependency PRs were kept moving by a long-running model session: merge the
// green ones, ask Dependabot to rebase the ones red only because main has since
// been fixed, and tell the owner about the rest. None of that needs a model.
// This loop does it deterministically, on its own interval, for every
// repository the scheduler serves:
//
//   - every check on the PR's head is green (required or not) and none is
//     pending → merge through the existing merge path, PRService.
//     MergePRWithStrategy, the call `nightgauge pr merge` makes (it enqueues
//     on a merge-queue branch and waits);
//   - every failing check is green on the latest commit of the PR's base →
//     the base has been fixed since the PR was cut, so post one
//     `@dependabot rebase`, at most once per head SHA. The memo is persisted
//     in the scheduler state, so a restart does not post a second one;
//   - any other failure → one standing `dependabot-red` card per PR naming
//     the failing checks. It is retracted once a sweep that read every
//     repository no longer sees the PR red (green, pending, merged, closed).
//
// A check still running means wait. A read that fails means "I could not
// look": nothing is merged, commented or retracted on its strength.

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	gh "github.com/nightgauge/nightgauge/internal/github"
)

// producerDependabotRed is the red-Dependabot-PR card's producer id.
const producerDependabotRed = "dependabot-red"

// dependabotRebaseComment is the command Dependabot reads from a PR comment.
const dependabotRebaseComment = "@dependabot rebase"

// dependabotAuthor is the login the REST pulls list reports for the
// Dependabot app. It is the only identity the supervisor acts for.
const dependabotAuthor = "dependabot[bot]"

// keyDependabotRed is the per-PR sticky identity of a red Dependabot PR.
func keyDependabotRed(repo string, pr int) string {
	return fmt.Sprintf("%s:%s#%d", producerDependabotRed, repo, pr)
}

// DependabotForge is every forge read and write the supervisor makes. The
// production implementation is GitHubDependabotForge; tests use a fake.
type DependabotForge interface {
	ListOpenPRs(ctx context.Context, owner, repo string) ([]gh.OpenPRDetail, error)
	// Checks returns every check run and commit status on ref.
	Checks(ctx context.Context, owner, repo, ref string) ([]gh.CheckDetail, error)
	// Merge merges pr through the existing merge path.
	Merge(ctx context.Context, owner, repo string, pr gh.OpenPRDetail) error
	// Comment posts body on pr.
	Comment(ctx context.Context, pr gh.OpenPRDetail, body string) error
}

// GitHubDependabotForge is DependabotForge over the GitHub client.
type GitHubDependabotForge struct {
	Client *gh.Client
}

// ListOpenPRs implements DependabotForge.
func (f GitHubDependabotForge) ListOpenPRs(ctx context.Context, owner, repo string) ([]gh.OpenPRDetail, error) {
	return gh.NewPRService(f.Client).ListOpenPRDetails(ctx, owner, repo)
}

// Checks implements DependabotForge.
func (f GitHubDependabotForge) Checks(ctx context.Context, owner, repo, ref string) ([]gh.CheckDetail, error) {
	return gh.NewCIService(f.Client).GetCommitChecks(ctx, owner, repo, ref)
}

// Merge implements DependabotForge with the call `nightgauge pr merge` makes.
func (f GitHubDependabotForge) Merge(ctx context.Context, _, _ string, pr gh.OpenPRDetail) error {
	_, err := gh.NewPRService(f.Client).MergePRWithStrategy(ctx, pr.NodeID, "SQUASH")
	return err
}

// Comment implements DependabotForge.
func (f GitHubDependabotForge) Comment(ctx context.Context, pr gh.OpenPRDetail, body string) error {
	return gh.NewIssueService(f.Client).AddComment(ctx, pr.NodeID, body)
}

// isDependabotPR reports whether repo's pr was opened by the Dependabot app
// from a branch of repo itself. Labels are never enough: anyone who can label
// a PR (or a path labeler) could otherwise get it merged unreviewed, and a
// fork's branch is not Dependabot's (standards/security.md).
func isDependabotPR(repo string, pr gh.OpenPRDetail) bool {
	return pr.Author == dependabotAuthor && strings.EqualFold(pr.HeadRepo, repo)
}

// Dependabot verdicts.
const (
	dependabotWait   = "wait"
	dependabotMerge  = "merge"
	dependabotRebase = "rebase"
	dependabotCard   = "card"
)

// dependabotVerdict is what one PR's checks call for.
type dependabotVerdict struct {
	Action string
	// Failing names the PR's failing checks, sorted.
	Failing []string
	// BaseRed names the failing checks that are NOT green on the base: the
	// ones a rebase cannot fix. Empty unless Action is dependabotCard.
	BaseRed []string
}

func checkPassed(c gh.CheckDetail) bool {
	switch strings.ToUpper(c.Conclusion) {
	case "SUCCESS", "NEUTRAL", "SKIPPED":
		return true
	}
	return false
}

func checkPending(c gh.CheckDetail) bool {
	return !strings.EqualFold(c.Status, "COMPLETED") || c.Conclusion == ""
}

// classifyDependabotChecks decides a PR's verdict from its head's checks. base
// is the base branch's latest-commit checks; it is consulted only when the PR
// is red, and nil means it has not been read yet (the caller reads it and asks
// again).
func classifyDependabotChecks(head, base []gh.CheckDetail) dependabotVerdict {
	head = gh.LatestCheckRuns(head)
	if len(head) == 0 {
		// No checks yet is "not observed", never green (#1027).
		return dependabotVerdict{Action: dependabotWait}
	}
	var failing []string
	for _, c := range head {
		if checkPending(c) {
			return dependabotVerdict{Action: dependabotWait}
		}
		if !checkPassed(c) {
			failing = append(failing, c.Name)
		}
	}
	if len(failing) == 0 {
		return dependabotVerdict{Action: dependabotMerge}
	}
	sort.Strings(failing)
	v := dependabotVerdict{Action: dependabotCard, Failing: failing}
	if base == nil {
		return v
	}
	greenOnBase, pendingOnBase := map[string]bool{}, map[string]bool{}
	for _, c := range gh.LatestCheckRuns(base) {
		switch {
		case checkPending(c):
			pendingOnBase[c.Name] = true
		case checkPassed(c):
			greenOnBase[c.Name] = true
		}
	}
	for _, name := range failing {
		if pendingOnBase[name] {
			// Still running on the base (right after a merge, every check
			// is): whether a rebase fixes it is not known yet.
			return dependabotVerdict{Action: dependabotWait, Failing: failing}
		}
		if !greenOnBase[name] {
			v.BaseRed = append(v.BaseRed, name)
		}
	}
	if len(v.BaseRed) == 0 {
		v.Action = dependabotRebase
	}
	return v
}

// SetDependabotForge installs the supervisor's forge. nil disables it.
func (as *AutonomousScheduler) SetDependabotForge(f DependabotForge) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.dependabotForge = f
}

// RunDependabotSupervisor evaluates open Dependabot PRs every interval
// (config.SupervisorConfig.DependabotInterval) until ctx ends. The first
// evaluation runs immediately.
func (as *AutonomousScheduler) RunDependabotSupervisor(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		log.Printf("dependabot: supervisor not started — interval %v is not positive", interval)
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		as.dependabotPass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// dependabotPass runs one evaluation as tracked background work, so a
// self-update drain waits for it, and skips it while admission is held: a
// pass that starts during a drain could merge or comment and then be cut off
// by the restart.
func (as *AutonomousScheduler) dependabotPass(ctx context.Context) {
	as.mu.Lock()
	hold := as.admissionHoldReasonLocked()
	as.mu.Unlock()
	if hold != "" {
		log.Printf("dependabot: pass skipped — %s", hold)
		return
	}
	done := make(chan struct{})
	as.goTracked(func(context.Context) {
		defer close(done)
		as.superviseDependabot(ctx)
	})
	<-done
}

// dependabotRepoSlugs returns the repositories the scheduler serves.
func (as *AutonomousScheduler) dependabotRepoSlugs() []string {
	as.mu.Lock()
	defer as.mu.Unlock()
	out := make([]string, 0, len(as.repos))
	for _, r := range as.repos {
		out = append(out, r.FullName())
	}
	return out
}

// superviseDependabot is one evaluation of every open Dependabot PR. It must
// run without as.mu held: it reads the forge and writes attention cards.
func (as *AutonomousScheduler) superviseDependabot(ctx context.Context) {
	as.mu.Lock()
	forge := as.dependabotForge
	as.mu.Unlock()
	if forge == nil {
		return
	}
	complete := true
	var red []string
	open := map[string]bool{}
	for _, repo := range as.dependabotRepoSlugs() {
		owner, name := splitRepo(repo)
		prs, err := forge.ListOpenPRs(ctx, owner, name)
		if err != nil {
			log.Printf("dependabot: %s: list open PRs: %v", repo, err)
			complete = false
			continue
		}
		baseChecks := map[string][]gh.CheckDetail{}
		for _, pr := range prs {
			if !isDependabotPR(repo, pr) || pr.Draft {
				continue
			}
			key := fmt.Sprintf("%s#%d", repo, pr.Number)
			open[key] = true
			head, err := forge.Checks(ctx, owner, name, pr.HeadSHA)
			if err != nil {
				log.Printf("dependabot: %s: read checks: %v", key, err)
				complete = false
				continue
			}
			v := classifyDependabotChecks(head, nil)
			if v.Action == dependabotCard {
				base, ok := baseChecks[pr.BaseRef]
				if !ok {
					base, err = forge.Checks(ctx, owner, name, pr.BaseRef)
					if err != nil {
						log.Printf("dependabot: %s: read %s checks: %v", key, pr.BaseRef, err)
						complete = false
						continue
					}
					if base == nil {
						base = []gh.CheckDetail{}
					}
					baseChecks[pr.BaseRef] = base
				}
				v = classifyDependabotChecks(head, base)
			}
			switch v.Action {
			case dependabotMerge:
				as.mergeDependabotPR(forge, repo, pr)
			case dependabotRebase:
				as.requestDependabotRebase(ctx, forge, repo, pr, v.Failing)
			case dependabotCard:
				as.raiseDependabotRed(repo, pr, v)
				red = append(red, keyDependabotRed(repo, pr.Number))
			}
		}
	}
	if !complete {
		// Some PR or repository was not read: its card may still be true, and
		// its memo entry may still be needed. Retract and prune nothing.
		return
	}
	as.pruneDependabotRebaseMemo(open)
	if as.attention == nil {
		return
	}
	n, err := as.attention.AutoResolveUnobserved(producerDependabotRed, red,
		fmt.Sprintf("the Dependabot supervisor read every open PR in %d repositories and found %d red", len(as.dependabotRepoSlugs()), len(red)))
	if err != nil {
		log.Printf("attention: auto-resolve %q failed (fail-open): %v", producerDependabotRed, err)
	} else if n > 0 {
		log.Printf("dependabot: retracted %d red-PR card(s) — no longer red", n)
	}
}

// mergeDependabotPR merges pr on a tracked goroutine: a merge-queue merge
// waits for the queue, and green PRs in one pass should queue together rather
// than one after another. A PR already being merged is skipped.
func (as *AutonomousScheduler) mergeDependabotPR(forge DependabotForge, repo string, pr gh.OpenPRDetail) {
	key := fmt.Sprintf("%s#%d", repo, pr.Number)
	as.mu.Lock()
	if as.dependabotMerging == nil {
		as.dependabotMerging = map[string]bool{}
	}
	if as.dependabotMerging[key] {
		as.mu.Unlock()
		return
	}
	as.dependabotMerging[key] = true
	as.mu.Unlock()
	owner, name := splitRepo(repo)
	as.goTracked(func(ctx context.Context) {
		defer func() {
			as.mu.Lock()
			delete(as.dependabotMerging, key)
			as.mu.Unlock()
		}()
		if err := forge.Merge(ctx, owner, name, pr); err != nil {
			log.Printf("dependabot: %s: merge failed: %v", key, err)
			return
		}
		log.Printf("dependabot: %s merged — every check green at %s", key, pr.HeadSHA)
	})
}

// requestDependabotRebase posts one rebase request per head SHA.
func (as *AutonomousScheduler) requestDependabotRebase(ctx context.Context, forge DependabotForge, repo string, pr gh.OpenPRDetail, failing []string) {
	key := fmt.Sprintf("%s#%d", repo, pr.Number)
	as.mu.Lock()
	asked := as.state != nil && as.state.DependabotRebaseHeads[key] == pr.HeadSHA
	as.mu.Unlock()
	if asked {
		return
	}
	// The memo is persisted BEFORE the comment, so a process that dies between
	// the two (a self-update restart, a crash) never comments twice on one
	// head; a failed post clears it so the next pass asks again.
	as.setDependabotRebaseHead(key, pr.HeadSHA)
	if err := forge.Comment(ctx, pr, dependabotRebaseComment); err != nil {
		log.Printf("dependabot: %s: rebase request failed: %v", key, err)
		as.setDependabotRebaseHead(key, "")
		return
	}
	log.Printf("dependabot: %s asked to rebase at %s — red only on %s, green on %s",
		key, pr.HeadSHA, strings.Join(failing, ", "), pr.BaseRef)
}

// pruneDependabotRebaseMemo drops memo entries for PRs no longer open.
func (as *AutonomousScheduler) pruneDependabotRebaseMemo(open map[string]bool) {
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.state == nil || len(as.state.DependabotRebaseHeads) == 0 {
		return
	}
	changed := false
	for k := range as.state.DependabotRebaseHeads {
		if !open[k] {
			delete(as.state.DependabotRebaseHeads, k)
			changed = true
		}
	}
	if changed {
		as.persistStateLocked()
	}
}

// raiseDependabotRed raises (or refreshes) the PR's red card. The
// fingerprint is the failing check set, so a new failure re-alerts and a
// re-run that fails the same way does not.
func (as *AutonomousScheduler) raiseDependabotRed(repo string, pr gh.OpenPRDetail, v dependabotVerdict) {
	names := strings.Join(v.Failing, ", ")
	var b strings.Builder
	fmt.Fprintf(&b, "Dependabot PR #%d is red on %s.", pr.Number, names)
	if len(v.BaseRed) > 0 {
		fmt.Fprintf(&b, " %s is also not green on %s, so a rebase will not fix it.", strings.Join(v.BaseRed, ", "), pr.BaseRef)
	}
	b.WriteString(" Fix the failure or close the PR; the card clears when the PR is green or gone.")
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keyDependabotRed(repo, pr.Number),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("Dependabot PR %s#%d red: %s", repo, pr.Number, names),
		Body:           b.String(),
		Producer:       producerDependabotRed,
		Standing:       true,
		Fingerprint:    "failing:" + names,
		Context:        attention.Context{Repo: repo, URL: pr.URL, Blocker: names},
		Options:        []attention.Option{noopOption("ack", "Acknowledge")},
		DefaultAction:  attention.ExpireNoop,
		ExpiresAt:      standingExpiry(),
	})
}

// setDependabotRebaseHead records (or, with sha "", forgets) the head a rebase
// was requested on, and persists it.
func (as *AutonomousScheduler) setDependabotRebaseHead(key, sha string) {
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.state == nil {
		return
	}
	if sha == "" {
		delete(as.state.DependabotRebaseHeads, key)
	} else {
		if as.state.DependabotRebaseHeads == nil {
			as.state.DependabotRebaseHeads = map[string]string{}
		}
		as.state.DependabotRebaseHeads[key] = sha
	}
	as.persistStateLocked()
}
