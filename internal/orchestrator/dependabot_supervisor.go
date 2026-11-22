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
//     pending → merge through the existing merge path, the one
//     `nightgauge pr merge` uses (it enqueues on a merge-queue branch and
//     waits), pinned to that head with PRService.MergePRAtHead;
//   - every failing check is green on the latest commit of the PR's base →
//     the base has been fixed since the PR was cut, so post one
//     `@dependabot rebase`, at most once per head SHA. The memo is persisted
//     in the scheduler state, so a restart does not post a second one;
//   - any other failure → one standing `dependabot-red` card per PR naming
//     the failing checks. It is retracted once a sweep that read every
//     repository no longer sees the PR red (green, pending, merged, closed).
//
// Before either a merge or a rebase comment, every commit of the PR must be
// Dependabot's (foreignCommit): the opener does not say what is being merged.
//
// A check still running means wait. A read that fails means "I could not
// look": nothing is merged, commented or retracted on its strength.
//
// A settled red verdict is reused, with no check read, while the PR's head and
// its base branch's tip are unchanged, for at most dependabotVerdictTTL: a
// manual re-run changes checks without moving a SHA, and expiry is how its
// card clears. Pending, absent and green checks are never reused.

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/supervisorlog"
)

// producerDependabotRed is the red-Dependabot-PR card's producer id.
const producerDependabotRed = "dependabot-red"

// dependabotRebaseComment is the command Dependabot reads from a PR comment.
const dependabotRebaseComment = "@dependabot rebase"

// dependabotAuthor is the login the REST pulls list reports for the
// Dependabot app. It is the only identity the supervisor acts for.
const dependabotAuthor = "dependabot[bot]"

// webFlowCommitter is the account GitHub itself commits as when it creates and
// signs a commit on an app's behalf.
const webFlowCommitter = "web-flow"

// dependabotVerdictTTL is how long a settled red verdict is reused.
const dependabotVerdictTTL = time.Hour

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
	// Commits returns every listed commit of a PR, oldest first.
	Commits(ctx context.Context, owner, repo string, number int) ([]gh.PRCommit, error)
	// BranchTip returns the commit branch points at now.
	BranchTip(ctx context.Context, owner, repo, branch string) (string, error)
	// Merge merges pr through the existing merge path, at pr.HeadSHA and no
	// other commit.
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

// Commits implements DependabotForge.
func (f GitHubDependabotForge) Commits(ctx context.Context, owner, repo string, number int) ([]gh.PRCommit, error) {
	return gh.NewPRService(f.Client).ListPRCommits(ctx, owner, repo, number)
}

// BranchTip implements DependabotForge.
func (f GitHubDependabotForge) BranchTip(ctx context.Context, owner, repo, branch string) (string, error) {
	return gh.NewPRService(f.Client).BranchTip(ctx, owner, repo, branch)
}

// Merge implements DependabotForge with the `nightgauge pr merge` path,
// pinned to the head whose checks were read.
func (f GitHubDependabotForge) Merge(ctx context.Context, _, _ string, pr gh.OpenPRDetail) error {
	_, err := gh.NewPRService(f.Client).MergePRAtHead(ctx, pr.NodeID, "SQUASH", pr.HeadSHA)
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

// foreignCommit names the reason a PR's commit list is not all Dependabot's,
// or returns "". The PR's opener is not enough: anyone who can push to the
// branch can add a commit to Dependabot's PR. An author email is forgeable, so
// each commit needs GitHub's own attribution of author and committer and a
// verified signature. A list that is empty or at GitHub's cap was not read
// whole, and is refused.
func foreignCommit(commits []gh.PRCommit) string {
	if len(commits) == 0 {
		return "its commit list is empty"
	}
	if len(commits) >= gh.MaxListedPRCommits {
		return fmt.Sprintf("it lists %d commits, GitHub's limit, so not every commit can be checked", len(commits))
	}
	for _, c := range commits {
		switch {
		case c.Author != dependabotAuthor:
			return fmt.Sprintf("commit %s was authored by %s", shortSHA(c.SHA), accountName(c.Author))
		case c.Committer != dependabotAuthor && c.Committer != webFlowCommitter:
			return fmt.Sprintf("commit %s was committed by %s", shortSHA(c.SHA), accountName(c.Committer))
		case !c.Verified:
			return fmt.Sprintf("commit %s has no verified signature", shortSHA(c.SHA))
		}
	}
	return ""
}

func accountName(login string) string {
	if login == "" {
		return "an unknown account"
	}
	return login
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
	// Settled is true for a red verdict that only a new head or base tip, or
	// a manual re-run, can change: nothing on either commit is still running.
	Settled bool
}

// dependabotReading is a settled red verdict and what it was read from.
type dependabotReading struct {
	head    string
	baseRef string
	baseTip string
	readAt  time.Time
	verdict dependabotVerdict
}

// dependabotVetting is foreignCommit's answer for one head.
type dependabotVetting struct {
	head    string
	foreign string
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
	latest := gh.LatestCheckRuns(base)
	for _, c := range latest {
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
	// A failing check absent from a base still being checked may yet appear
	// green there, so that card is not settled. A rebase verdict is: each
	// failure already has its green.
	v.Settled = v.Action == dependabotRebase || (len(latest) > 0 && len(pendingOnBase) == 0)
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
		sweep := &dependabotSweep{as: as, forge: forge, repo: repo, owner: owner, name: name,
			tips: map[string]string{}, baseChecks: map[string][]gh.CheckDetail{}}
		for _, pr := range prs {
			if !isDependabotPR(repo, pr) || pr.Draft {
				continue
			}
			open[fmt.Sprintf("%s#%d", repo, pr.Number)] = true
			keepCard, err := sweep.evaluate(ctx, pr)
			if err != nil {
				log.Printf("dependabot: %s#%d: %v", repo, pr.Number, err)
				complete = false
				continue
			}
			if keepCard {
				red = append(red, keyDependabotRed(repo, pr.Number))
			}
		}
	}
	if !complete {
		// Some PR or repository was not read: its card may still be true, and
		// its memo entry may still be needed. Retract and prune nothing.
		return
	}
	as.pruneDependabotMemos(open)
	if as.attention == nil {
		return
	}
	n, err := as.attention.AutoResolveUnobserved(producerDependabotRed, red,
		fmt.Sprintf("the Dependabot supervisor read every open PR in %d repositories and found %d red", len(as.dependabotRepoSlugs()), len(red)))
	if err != nil {
		log.Printf("attention: auto-resolve %q failed (fail-open): %v", producerDependabotRed, err)
	} else if n > 0 {
		log.Printf("dependabot: retracted %d red-PR card(s) — no longer red", n)
		as.NoteSupervisor(supervisorlog.KindCard, fmt.Sprintf("%d %s card(s) auto-resolved: no longer red", n, producerDependabotRed))
	}
}

// dependabotSweep is one repository's part of one pass. A base branch's tip
// and that tip's checks are read at most once in it.
type dependabotSweep struct {
	as          *AutonomousScheduler
	forge       DependabotForge
	repo        string
	owner, name string
	tips        map[string]string
	baseChecks  map[string][]gh.CheckDetail
}

// evaluate decides and acts on one PR. keepCard reports whether the PR's card
// still holds; an error means it could not be read, and nothing was done.
func (s *dependabotSweep) evaluate(ctx context.Context, pr gh.OpenPRDetail) (keepCard bool, err error) {
	s.as.mu.Lock()
	merging := s.as.dependabotMerging[fmt.Sprintf("%s#%d", s.repo, pr.Number)]
	s.as.mu.Unlock()
	if merging {
		// A queue wait lasts a CI run: nothing to read or decide meanwhile.
		return false, nil
	}
	v, err := s.verdict(ctx, pr)
	if err != nil {
		return false, err
	}
	switch v.Action {
	case dependabotCard:
		s.as.raiseDependabotRed(s.repo, pr, v)
		return true, nil
	case dependabotMerge, dependabotRebase:
	default:
		return false, nil
	}
	foreign, current, err := s.vetCommits(ctx, pr)
	switch {
	case err != nil:
		return false, err
	case foreign != "":
		s.as.raiseDependabotForeign(s.repo, pr, foreign)
		return true, nil
	case !current:
		log.Printf("dependabot: %s#%d: the commit list does not end at %s — waiting", s.repo, pr.Number, pr.HeadSHA)
		return true, nil
	}
	if v.Action == dependabotMerge {
		s.as.mergeDependabotPR(s.forge, s.repo, pr)
	} else {
		s.as.requestDependabotRebase(ctx, s.forge, s.repo, pr, v.Failing)
	}
	return false, nil
}

// verdict returns the PR's verdict: the remembered one while it applies, else
// one read now.
func (s *dependabotSweep) verdict(ctx context.Context, pr gh.OpenPRDetail) (dependabotVerdict, error) {
	key := fmt.Sprintf("%s#%d", s.repo, pr.Number)
	s.as.mu.Lock()
	last, known := s.as.dependabotReadings[key]
	s.as.mu.Unlock()
	if known && last.head == pr.HeadSHA && last.baseRef == pr.BaseRef && time.Since(last.readAt) < dependabotVerdictTTL {
		tip, err := s.tip(ctx, pr.BaseRef)
		if err != nil {
			return dependabotVerdict{}, err
		}
		if tip == last.baseTip {
			return last.verdict, nil
		}
	}
	if known {
		s.as.mu.Lock()
		delete(s.as.dependabotReadings, key)
		s.as.mu.Unlock()
	}
	head, err := s.forge.Checks(ctx, s.owner, s.name, pr.HeadSHA)
	if err != nil {
		return dependabotVerdict{}, fmt.Errorf("read checks: %w", err)
	}
	v := classifyDependabotChecks(head, nil)
	if v.Action != dependabotCard {
		return v, nil
	}
	tip, err := s.tip(ctx, pr.BaseRef)
	if err != nil {
		return dependabotVerdict{}, err
	}
	base, ok := s.baseChecks[tip]
	if !ok {
		if base, err = s.forge.Checks(ctx, s.owner, s.name, tip); err != nil {
			return dependabotVerdict{}, fmt.Errorf("read %s checks: %w", pr.BaseRef, err)
		}
		if base == nil {
			base = []gh.CheckDetail{}
		}
		s.baseChecks[tip] = base
	}
	v = classifyDependabotChecks(head, base)
	if v.Settled {
		s.as.mu.Lock()
		if s.as.dependabotReadings == nil {
			s.as.dependabotReadings = map[string]dependabotReading{}
		}
		s.as.dependabotReadings[key] = dependabotReading{
			head: pr.HeadSHA, baseRef: pr.BaseRef, baseTip: tip, readAt: time.Now(), verdict: v,
		}
		s.as.mu.Unlock()
	}
	return v, nil
}

// tip reads branch's tip once per sweep.
func (s *dependabotSweep) tip(ctx context.Context, branch string) (string, error) {
	if sha, ok := s.tips[branch]; ok {
		return sha, nil
	}
	sha, err := s.forge.BranchTip(ctx, s.owner, s.name, branch)
	if err != nil {
		return "", fmt.Errorf("read the tip of %s: %w", branch, err)
	}
	s.tips[branch] = sha
	return sha, nil
}

// vetCommits checks every commit of the PR, once per head. current is false
// when the list does not end at the head (a push landed between the two
// reads): that proves nothing either way and is not remembered.
func (s *dependabotSweep) vetCommits(ctx context.Context, pr gh.OpenPRDetail) (foreign string, current bool, err error) {
	key := fmt.Sprintf("%s#%d", s.repo, pr.Number)
	s.as.mu.Lock()
	last, known := s.as.dependabotVetted[key]
	s.as.mu.Unlock()
	if known && last.head == pr.HeadSHA {
		return last.foreign, true, nil
	}
	commits, err := s.forge.Commits(ctx, s.owner, s.name, pr.Number)
	if err != nil {
		return "", false, fmt.Errorf("read commits: %w", err)
	}
	foreign = foreignCommit(commits)
	if len(commits) == 0 || commits[len(commits)-1].SHA != pr.HeadSHA {
		return foreign, false, nil
	}
	s.as.mu.Lock()
	if s.as.dependabotVetted == nil {
		s.as.dependabotVetted = map[string]dependabotVetting{}
	}
	s.as.dependabotVetted[key] = dependabotVetting{head: pr.HeadSHA, foreign: foreign}
	s.as.mu.Unlock()
	return foreign, true, nil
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
		// Green can turn red without a SHA change, so it is read again at
		// the last moment; the merge itself is pinned to the same commit.
		checks, err := forge.Checks(ctx, owner, name, pr.HeadSHA)
		if err != nil {
			log.Printf("dependabot: %s: not merged, checks unreadable before the merge: %v", key, err)
			return
		}
		if classifyDependabotChecks(checks, nil).Action != dependabotMerge {
			log.Printf("dependabot: %s: not merged, no longer green at %s", key, pr.HeadSHA)
			return
		}
		if err := forge.Merge(ctx, owner, name, pr); err != nil {
			log.Printf("dependabot: %s: merge failed: %v", key, err)
			return
		}
		log.Printf("dependabot: %s merged — every check green at %s", key, pr.HeadSHA)
		as.NoteSupervisor(supervisorlog.KindDependency, fmt.Sprintf("merged %s at %s", key, shortSHA(pr.HeadSHA)))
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

// pruneDependabotMemos drops every memo entry of a PR no longer open.
func (as *AutonomousScheduler) pruneDependabotMemos(open map[string]bool) {
	as.mu.Lock()
	defer as.mu.Unlock()
	for k := range as.dependabotReadings {
		if !open[k] {
			delete(as.dependabotReadings, k)
		}
	}
	for k := range as.dependabotVetted {
		if !open[k] {
			delete(as.dependabotVetted, k)
		}
	}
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

// raiseDependabotForeign raises the PR's card for a commit that is not
// Dependabot's. It shares the red card's key, so a PR has one card.
func (as *AutonomousScheduler) raiseDependabotForeign(repo string, pr gh.OpenPRDetail, reason string) {
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keyDependabotRed(repo, pr.Number),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("Dependabot PR %s#%d not merged: %s", repo, pr.Number, reason),
		Body: fmt.Sprintf("Dependabot PR #%d is not only Dependabot's: %s. The supervisor neither merges it nor asks "+
			"for a rebase. Review and merge it yourself, or close it; the card clears when the PR is gone or holds "+
			"only Dependabot's commits.", pr.Number, reason),
		Producer:      producerDependabotRed,
		Standing:      true,
		Fingerprint:   "foreign:" + reason,
		Context:       attention.Context{Repo: repo, URL: pr.URL, Blocker: reason},
		Options:       []attention.Option{noopOption("ack", "Acknowledge")},
		DefaultAction: attention.ExpireNoop,
		ExpiresAt:     standingExpiry(),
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
