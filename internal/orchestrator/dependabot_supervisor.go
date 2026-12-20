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
//     waits), pinned to that head with PRService.MergePRAtHead. A merge that
//     fails for a reason of its own gets the PR's card and is not retried
//     until its head or base tip changes, at most maxDependabotMergeAttempts
//     times per head; a transport, 5xx or rate-limit failure is retried
//     without counting;
//   - every failing check went green on main since the PR was cut → post one
//     `@dependabot rebase`, at most once per head SHA. "Since" takes evidence
//     (ADR-015): the head does not contain the base tip, the check passed on
//     the tip, and it was really failing (failure, error, timed out, startup
//     failure; never cancelled or absent) on a main commit from the merge
//     base up to the tip. The memo is persisted in the scheduler state, so a
//     restart does not post a second one;
//   - any other failure, including one with no such evidence → one standing
//     `dependabot-red` card per PR naming the failing checks. It is retracted
//     once a sweep that read the PR's repository no longer sees the PR red
//     (green, pending, merged, closed).
//
// Before either a merge or a rebase comment, every commit of the PR must be
// Dependabot's (foreignCommit): the opener does not say what is being merged.
//
// A check still running means wait. A read that fails means "I could not
// look": nothing is merged, commented or retracted on its strength, and it
// protects only the cards and memos of the repository it was about.
//
// A settled verdict, green or red, is reused with no check request while the
// PR's head and its base branch's tip are unchanged. What can change without
// a SHA moving (pending checks, and a verdict older than dependabotVerdictTTL,
// which a manual re-run may have changed) is read with conditional requests,
// whose 304 reuses the stored reading. The one fresh read is the last, right
// before a merge.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"
	"sync"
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

// dependabotVerdictTTL is how long a settled verdict is reused with no check
// request. After it the checks are revalidated.
const dependabotVerdictTTL = time.Hour

const (
	// maxMainEvidenceCommits bounds the main commits searched, newest first,
	// for a failure that was since fixed. The merge base is read as well.
	maxMainEvidenceCommits = 20
	// maxDependabotMergeAttempts bounds failed merges of one head.
	maxDependabotMergeAttempts = 3
	// maxMergeFailureText bounds a failure's text on a card and in the state.
	maxMergeFailureText = 600
	// maxMainRedMemo bounds the per-commit memo of main's failures.
	maxMainRedMemo = 2000
	// commentClockSkew is allowed between this clock and GitHub's when a lost
	// comment is looked for.
	commentClockSkew = time.Minute
)

// keyDependabotRed is the per-PR sticky identity of a red Dependabot PR.
func keyDependabotRed(repo string, pr int) string {
	return fmt.Sprintf("%s:%s#%d", producerDependabotRed, repo, pr)
}

// DependabotForge is every forge read and write the supervisor makes. The
// production implementation is GitHubDependabotForge; tests use a fake.
type DependabotForge interface {
	ListOpenPRs(ctx context.Context, owner, repo string) ([]gh.OpenPRDetail, error)
	// Checks returns every check run and commit status on ref, revalidated
	// with conditional requests: an unchanged reading is reused.
	Checks(ctx context.Context, owner, repo, ref string) ([]gh.CheckDetail, error)
	// ChecksNow reads them fresh. It is only the read before a merge.
	ChecksNow(ctx context.Context, owner, repo, ref string) ([]gh.CheckDetail, error)
	// Commits returns every listed commit of a PR, oldest first.
	Commits(ctx context.Context, owner, repo string, number int) ([]gh.PRCommit, error)
	// BranchTip returns the commit branch points at now.
	BranchTip(ctx context.Context, owner, repo, branch string) (string, error)
	// Compare returns the merge base of head and tip and the commits tip has
	// that head does not.
	Compare(ctx context.Context, owner, repo, head, tip string) (gh.CommitComparison, error)
	// Merge merges pr through the existing merge path, at pr.HeadSHA and no
	// other commit.
	Merge(ctx context.Context, owner, repo string, pr gh.OpenPRDetail) error
	// Comment posts body on pr.
	Comment(ctx context.Context, owner, repo string, pr gh.OpenPRDetail, body string) error
	// Commented reports whether body is already a comment on the PR, posted
	// at or after since.
	Commented(ctx context.Context, owner, repo string, number int, body string, since time.Time) (bool, error)
}

// GitHubDependabotForge is DependabotForge over the per-repository client
// resolver: each repository is read and written as its configured identity.
type GitHubDependabotForge struct {
	Resolve func(ctx context.Context, owner, repo string) (*gh.Client, error)
}

func (f GitHubDependabotForge) client(ctx context.Context, owner, repo string) (*gh.Client, error) {
	if f.Resolve == nil {
		return nil, errors.New("no GitHub client resolver")
	}
	c, err := f.Resolve(ctx, owner, repo)
	if err != nil {
		return nil, fmt.Errorf("resolve the client for %s/%s: %w", owner, repo, err)
	}
	if c == nil {
		return nil, fmt.Errorf("no client for %s/%s", owner, repo)
	}
	return c, nil
}

// ListOpenPRs implements DependabotForge.
func (f GitHubDependabotForge) ListOpenPRs(ctx context.Context, owner, repo string) ([]gh.OpenPRDetail, error) {
	c, err := f.client(ctx, owner, repo)
	if err != nil {
		return nil, err
	}
	return gh.NewPRService(c).ListOpenPRDetails(ctx, owner, repo)
}

// Checks implements DependabotForge.
func (f GitHubDependabotForge) Checks(ctx context.Context, owner, repo, ref string) ([]gh.CheckDetail, error) {
	c, err := f.client(ctx, owner, repo)
	if err != nil {
		return nil, err
	}
	return gh.NewCIService(c).RevalidateCommitChecks(ctx, owner, repo, ref)
}

// ChecksNow implements DependabotForge.
func (f GitHubDependabotForge) ChecksNow(ctx context.Context, owner, repo, ref string) ([]gh.CheckDetail, error) {
	c, err := f.client(ctx, owner, repo)
	if err != nil {
		return nil, err
	}
	return gh.NewCIService(c).GetCommitChecks(ctx, owner, repo, ref)
}

// Commits implements DependabotForge.
func (f GitHubDependabotForge) Commits(ctx context.Context, owner, repo string, number int) ([]gh.PRCommit, error) {
	c, err := f.client(ctx, owner, repo)
	if err != nil {
		return nil, err
	}
	return gh.NewPRService(c).ListPRCommits(ctx, owner, repo, number)
}

// BranchTip implements DependabotForge.
func (f GitHubDependabotForge) BranchTip(ctx context.Context, owner, repo, branch string) (string, error) {
	c, err := f.client(ctx, owner, repo)
	if err != nil {
		return "", err
	}
	return gh.NewPRService(c).BranchTip(ctx, owner, repo, branch)
}

// Compare implements DependabotForge.
func (f GitHubDependabotForge) Compare(ctx context.Context, owner, repo, head, tip string) (gh.CommitComparison, error) {
	c, err := f.client(ctx, owner, repo)
	if err != nil {
		return gh.CommitComparison{}, err
	}
	return gh.NewCIService(c).CompareToTip(ctx, owner, repo, head, tip)
}

// Merge implements DependabotForge with the `nightgauge pr merge` path,
// pinned to the head whose checks were read.
func (f GitHubDependabotForge) Merge(ctx context.Context, owner, repo string, pr gh.OpenPRDetail) error {
	c, err := f.client(ctx, owner, repo)
	if err != nil {
		return unresolvedClientError{err}
	}
	svc := gh.NewPRService(c)
	svc.DirectMergeLock = func(base string) func() {
		return lockDirectMerge(strings.ToLower(owner+"/"+repo) + "@" + base)
	}
	_, err = svc.MergePRAtHead(ctx, pr.NodeID, "SQUASH", pr.HeadSHA)
	return err
}

// directMerges holds one lock per repository and base branch.
var directMerges sync.Map

// lockDirectMerge serializes merges into one base that has no merge queue:
// made together, all but one lose to "Base branch was modified".
func lockDirectMerge(key string) (unlock func()) {
	v, _ := directMerges.LoadOrStore(key, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// Comment implements DependabotForge.
func (f GitHubDependabotForge) Comment(ctx context.Context, owner, repo string, pr gh.OpenPRDetail, body string) error {
	c, err := f.client(ctx, owner, repo)
	if err != nil {
		return unresolvedClientError{err}
	}
	return gh.NewIssueService(c).AddComment(ctx, pr.NodeID, body)
}

// Commented implements DependabotForge.
func (f GitHubDependabotForge) Commented(ctx context.Context, owner, repo string, number int, body string, since time.Time) (bool, error) {
	c, err := f.client(ctx, owner, repo)
	if err != nil {
		return false, err
	}
	return gh.NewIssueService(c).HasCommentSince(ctx, owner, repo, number, body, since)
}

// unresolvedClientError marks a write that was never sent.
type unresolvedClientError struct{ err error }

func (e unresolvedClientError) Error() string { return e.err.Error() }
func (e unresolvedClientError) Unwrap() error { return e.err }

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
	// NoFix says why failures that are green on the base still get a card:
	// there is no evidence that main was fixed since the PR was cut.
	NoFix string
	// Settled is true for a verdict that only a new head or base tip, or a
	// manual re-run, can change: nothing it was read from is still running.
	Settled bool
}

// dependabotReading is a settled verdict and what it was read from.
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

// checkReallyFailed is the evidence that a check was broken: a cancelled,
// absent, stale or action-required check proves nothing about the code.
func checkReallyFailed(c gh.CheckDetail) bool {
	switch strings.ToUpper(c.Conclusion) {
	case "FAILURE", "ERROR", "TIMED_OUT", "STARTUP_FAILURE":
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
// again). A rebase here is only a candidate: green on the tip does not show
// that main was fixed since (confirmFixedSince).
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
		return dependabotVerdict{Action: dependabotMerge, Settled: true}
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
	hold := as.admissionHoldReason()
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
	var red []string
	open := map[string]string{} // PR → head
	read := map[string]bool{}   // repositories read whole in this pass
	var merges []func()
	repos := as.dependabotRepoSlugs()
	for _, repo := range repos {
		owner, name := splitRepo(repo)
		prs, err := forge.ListOpenPRs(ctx, owner, name)
		if err != nil {
			log.Printf("dependabot: %s: list open PRs: %v", repo, err)
			continue
		}
		read[strings.ToLower(repo)] = true
		sweep := &dependabotSweep{as: as, forge: forge, repo: repo, owner: owner, name: name,
			tips: map[string]string{}, checks: map[string][]gh.CheckDetail{}}
		for _, pr := range prs {
			if !isDependabotPR(repo, pr) || pr.Draft {
				continue
			}
			open[fmt.Sprintf("%s#%d", repo, pr.Number)] = pr.HeadSHA
			keepCard, err := sweep.evaluate(ctx, pr)
			if err != nil {
				log.Printf("dependabot: %s#%d: %v", repo, pr.Number, err)
				delete(read, strings.ToLower(repo))
				continue
			}
			if keepCard {
				red = append(red, keyDependabotRed(repo, pr.Number))
			}
		}
		merges = append(merges, sweep.merges...)
	}
	as.pruneDependabotMemos(open, read)
	as.retractDependabotCards(red, open, read, len(repos))
	// Started after the retraction, so a merge that fails at once cannot have
	// the card it raises retracted on this pass's older reading.
	for _, start := range merges {
		start()
	}
}

// retractDependabotCards retracts the cards this pass showed untrue. A
// repository that was not read whole, or is no longer served, keeps all of
// its own cards, and only those; so does a merge in progress or failed since the pass began.
func (as *AutonomousScheduler) retractDependabotCards(red []string, open map[string]string, read map[string]bool, repos int) {
	if as.attention == nil {
		return
	}
	keep := append([]string(nil), red...)
	cards, err := as.attention.List(attention.ListFilter{})
	if err != nil {
		log.Printf("dependabot: cards unreadable, none retracted: %v", err)
		return
	}
	for _, card := range cards {
		if card.Producer == producerDependabotRed && !read[strings.ToLower(card.Context.Repo)] {
			keep = append(keep, card.IdempotencyKey)
		}
	}
	as.mu.Lock()
	for key, head := range open {
		failed := as.state != nil && as.state.DependabotMergeFailures[key].Head == head
		if failed || as.dependabotMerging[key] {
			keep = append(keep, producerDependabotRed+":"+key)
		}
	}
	as.mu.Unlock()

	n, err := as.attention.AutoResolveUnobserved(producerDependabotRed, keep,
		fmt.Sprintf("the Dependabot supervisor read every open PR in %d of %d repositories and found %d red", len(read), repos, len(red)))
	if err != nil {
		log.Printf("attention: auto-resolve %q failed (fail-open): %v", producerDependabotRed, err)
	} else if n > 0 {
		log.Printf("dependabot: retracted %d red-PR card(s) — no longer red", n)
		as.NoteSupervisor(supervisorlog.KindCard, fmt.Sprintf("%d %s card(s) auto-resolved: no longer red", n, producerDependabotRed))
	}
}

// dependabotSweep is one repository's part of one pass. A branch's tip and
// each commit's checks are read at most once in it.
type dependabotSweep struct {
	as          *AutonomousScheduler
	forge       DependabotForge
	repo        string
	owner, name string
	tips        map[string]string
	checks      map[string][]gh.CheckDetail
	// merges are started when the pass is over.
	merges []func()
}

// evaluate decides and acts on one PR. keepCard reports whether the PR's card
// still holds; an error means it could not be read, and nothing was done.
func (s *dependabotSweep) evaluate(ctx context.Context, pr gh.OpenPRDetail) (keepCard bool, err error) {
	key := fmt.Sprintf("%s#%d", s.repo, pr.Number)
	s.as.mu.Lock()
	merging := s.as.dependabotMerging[key]
	s.as.mu.Unlock()
	if merging {
		// A queue wait lasts a CI run: nothing to read or decide meanwhile.
		return false, nil
	}
	tip, err := s.tip(ctx, pr.BaseRef)
	if err != nil {
		return false, err
	}
	v, err := s.verdict(ctx, pr, tip)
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
	if v.Action == dependabotRebase {
		s.as.requestDependabotRebase(ctx, s.forge, s.repo, pr, v.Failing)
		return false, nil
	}

	s.as.mu.Lock()
	var failure DependabotMergeFailure
	if s.as.state != nil {
		failure = s.as.state.DependabotMergeFailures[key]
	}
	s.as.mu.Unlock()
	failed := failure.Head == pr.HeadSHA
	if failed {
		s.as.raiseDependabotMergeFailed(s.repo, pr, failure)
		if failure.BaseTip == tip || failure.Attempts >= maxDependabotMergeAttempts {
			return true, nil
		}
	}
	s.merges = append(s.merges, func() { s.as.mergeDependabotPR(s.forge, s.repo, pr, tip) })
	return failed, nil
}

// verdict returns the PR's verdict: the remembered one while it applies, else
// one read now.
func (s *dependabotSweep) verdict(ctx context.Context, pr gh.OpenPRDetail, tip string) (dependabotVerdict, error) {
	key := fmt.Sprintf("%s#%d", s.repo, pr.Number)
	s.as.mu.Lock()
	last, known := s.as.dependabotReadings[key]
	s.as.mu.Unlock()
	if known {
		if last.head == pr.HeadSHA && last.baseRef == pr.BaseRef && last.baseTip == tip &&
			time.Since(last.readAt) < dependabotVerdictTTL {
			return last.verdict, nil
		}
		s.as.forgetDependabotReading(key)
	}

	v, err := s.read(ctx, pr, tip)
	if err != nil {
		return dependabotVerdict{}, err
	}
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

// read derives the verdict from revalidated checks.
func (s *dependabotSweep) read(ctx context.Context, pr gh.OpenPRDetail, tip string) (dependabotVerdict, error) {
	head, err := s.checksAt(ctx, pr.HeadSHA)
	if err != nil {
		return dependabotVerdict{}, err
	}
	v := classifyDependabotChecks(head, nil)
	if v.Action != dependabotCard {
		return v, nil
	}
	base, err := s.checksAt(ctx, tip)
	if err != nil {
		return dependabotVerdict{}, err
	}
	v = classifyDependabotChecks(head, base)
	if v.Action != dependabotRebase {
		return v, nil
	}
	return s.confirmFixedSince(ctx, pr, tip, v)
}

// confirmFixedSince turns a rebase candidate into a rebase only on evidence
// that main was fixed since the PR was cut (ADR-015); without it, a card: a
// bump that breaks a check on a green main looks the same at the tip.
func (s *dependabotSweep) confirmFixedSince(ctx context.Context, pr gh.OpenPRDetail, tip string, v dependabotVerdict) (dependabotVerdict, error) {
	cmp, err := s.forge.Compare(ctx, s.owner, s.name, pr.HeadSHA, tip)
	if err != nil {
		return dependabotVerdict{}, fmt.Errorf("compare with %s: %w", pr.BaseRef, err)
	}
	noFix := func(why string, settled bool) (dependabotVerdict, error) {
		v.Action, v.NoFix, v.Settled = dependabotCard, why, settled
		return v, nil
	}
	if cmp.MergeBase == tip {
		return noFix(fmt.Sprintf("it already contains the tip of %s, where that passes, so the PR itself causes it", pr.BaseRef), true)
	}

	parent := map[string]string{}
	for _, c := range cmp.Commits {
		parent[c.SHA] = c.FirstParent
	}
	// main's own commits, newest first: first parents only, so a commit a
	// merge brought in is never read as main having been broken.
	var candidates []string
	at, known := parent[tip]
	for known && at != cmp.MergeBase && len(candidates) < maxMainEvidenceCommits {
		var next string
		if next, known = parent[at]; !known {
			break
		}
		candidates = append(candidates, at)
		at = next
	}
	if cmp.MergeBase != "" {
		candidates = append(candidates, cmp.MergeBase)
	}

	missing := map[string]bool{}
	for _, name := range v.Failing {
		missing[name] = true
	}
	settled := true
	for _, sha := range candidates {
		reds, done, err := s.mainFailures(ctx, sha)
		if err != nil {
			return dependabotVerdict{}, err
		}
		settled = settled && done
		for name := range reds {
			delete(missing, name)
		}
		if len(missing) == 0 {
			v.Settled = true
			return v, nil
		}
	}
	names := make([]string, 0, len(missing))
	for name := range missing {
		names = append(names, name)
	}
	sort.Strings(names)
	return noFix(fmt.Sprintf("%s passes on %s and was not seen failing there since the PR was cut (newest %d commits and the merge base read), so the PR itself may cause it",
		strings.Join(names, ", "), pr.BaseRef, maxMainEvidenceCommits), settled)
}

// mainFailures names the checks that really failed on one main commit. A
// finished commit's answer is kept by SHA.
func (s *dependabotSweep) mainFailures(ctx context.Context, sha string) (reds map[string]bool, done bool, err error) {
	key := s.repo + "@" + sha
	s.as.mu.Lock()
	cached, ok := s.as.dependabotMainReds[key]
	s.as.mu.Unlock()
	if ok {
		return cached, true, nil
	}
	checks, err := s.checksAt(ctx, sha)
	if err != nil {
		return nil, false, err
	}
	latest := gh.LatestCheckRuns(checks)
	reds, done = map[string]bool{}, true
	for _, c := range latest {
		switch {
		case checkPending(c):
			done = false
		case checkReallyFailed(c):
			reds[c.Name] = true
		}
	}
	// No checks at all may be checks not created yet: not evidence, not kept.
	if done && len(latest) > 0 {
		s.as.mu.Lock()
		if s.as.dependabotMainReds == nil || len(s.as.dependabotMainReds) >= maxMainRedMemo {
			s.as.dependabotMainReds = map[string]map[string]bool{}
		}
		s.as.dependabotMainReds[key] = reds
		s.as.mu.Unlock()
	}
	return reds, done, nil
}

// checksAt reads a commit's checks once per sweep.
func (s *dependabotSweep) checksAt(ctx context.Context, sha string) ([]gh.CheckDetail, error) {
	if checks, ok := s.checks[sha]; ok {
		return checks, nil
	}
	checks, err := s.forge.Checks(ctx, s.owner, s.name, sha)
	if err != nil {
		return nil, fmt.Errorf("read checks of %s: %w", shortSHA(sha), err)
	}
	if checks == nil {
		checks = []gh.CheckDetail{}
	}
	s.checks[sha] = checks
	return checks, nil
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

func (as *AutonomousScheduler) forgetDependabotReading(key string) {
	as.mu.Lock()
	defer as.mu.Unlock()
	delete(as.dependabotReadings, key)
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
func (as *AutonomousScheduler) mergeDependabotPR(forge DependabotForge, repo string, pr gh.OpenPRDetail, tip string) {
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
		checks, err := forge.ChecksNow(ctx, owner, name, pr.HeadSHA)
		if err != nil {
			log.Printf("dependabot: %s: not merged, checks unreadable before the merge: %v", key, err)
			return
		}
		if classifyDependabotChecks(checks, nil).Action != dependabotMerge {
			// The remembered green is wrong now.
			as.forgetDependabotReading(key)
			log.Printf("dependabot: %s: not merged, no longer green at %s", key, pr.HeadSHA)
			return
		}
		if err := forge.Merge(ctx, owner, name, pr); err != nil {
			as.noteDependabotMergeFailure(ctx, repo, pr, tip, err)
			return
		}
		as.setDependabotMergeFailure(key, nil)
		log.Printf("dependabot: %s merged — every check green at %s", key, pr.HeadSHA)
		as.NoteSupervisor(supervisorlog.KindDependency, fmt.Sprintf("merged %s at %s", key, shortSHA(pr.HeadSHA)))
	})
}

// DependabotMergeFailure is a merge that failed for a reason of the PR's own.
type DependabotMergeFailure struct {
	Head    string `json:"head"`
	BaseTip string `json:"baseTip"`
	// Attempts counts this head's failures.
	Attempts int    `json:"attempts"`
	Reason   string `json:"reason"`
	// FailedChecks names the failing merge-group checks, when they were read.
	FailedChecks []string `json:"failedChecks,omitempty"`
}

// noteDependabotMergeFailure records a deterministic merge failure and raises
// the PR's card. A moved head, and a failure of the transport, the forge or
// the rate limit, say nothing about the merge and are not recorded.
func (as *AutonomousScheduler) noteDependabotMergeFailure(ctx context.Context, repo string, pr gh.OpenPRDetail, tip string, err error) {
	key := fmt.Sprintf("%s#%d", repo, pr.Number)
	var unsent unresolvedClientError
	if ctx.Err() != nil || errors.As(err, &unsent) || errors.Is(err, gh.ErrHeadMoved) || gh.IsBaseMovedError(err) || gh.IsTransientError(err) {
		log.Printf("dependabot: %s: merge not done, retried next pass: %v", key, err)
		return
	}
	failure := DependabotMergeFailure{Head: pr.HeadSHA, BaseTip: tip, Attempts: 1, Reason: err.Error()}
	if len(failure.Reason) > maxMergeFailureText {
		failure.Reason = strings.ToValidUTF8(failure.Reason[:maxMergeFailureText], "") + "…"
	}
	var mqe *gh.MergeQueueError
	if errors.As(err, &mqe) {
		failure.FailedChecks = slices.Clone(mqe.FailedChecks)
	}
	as.mu.Lock()
	if as.state != nil {
		if prev := as.state.DependabotMergeFailures[key]; prev.Head == pr.HeadSHA {
			failure.Attempts = prev.Attempts + 1
		}
	}
	as.mu.Unlock()
	as.setDependabotMergeFailure(key, &failure)
	log.Printf("dependabot: %s: merge failed (attempt %d of %d at this head): %v", key, failure.Attempts, maxDependabotMergeAttempts, err)
	as.raiseDependabotMergeFailed(repo, pr, failure)
}

// setDependabotMergeFailure records (or, with nil, forgets) a PR's merge
// failure and persists it.
func (as *AutonomousScheduler) setDependabotMergeFailure(key string, f *DependabotMergeFailure) {
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.state == nil {
		return
	}
	if f == nil {
		if _, ok := as.state.DependabotMergeFailures[key]; !ok {
			return
		}
		delete(as.state.DependabotMergeFailures, key)
	} else {
		if as.state.DependabotMergeFailures == nil {
			as.state.DependabotMergeFailures = map[string]DependabotMergeFailure{}
		}
		as.state.DependabotMergeFailures[key] = *f
	}
	as.persistStateLocked()
}

// requestDependabotRebase posts one rebase request per head SHA.
func (as *AutonomousScheduler) requestDependabotRebase(ctx context.Context, forge DependabotForge, repo string, pr gh.OpenPRDetail, failing []string) {
	key := fmt.Sprintf("%s#%d", repo, pr.Number)
	owner, name := splitRepo(repo)
	var asked bool
	var lost string
	as.mu.Lock()
	if as.state != nil {
		asked = as.state.DependabotRebaseHeads[key] == pr.HeadSHA
		lost = as.state.DependabotRebaseUnconfirmed[key]
	}
	as.mu.Unlock()
	if asked {
		if lost == "" {
			return
		}
		// An earlier post's answer was lost: read before posting again.
		since, err := time.Parse(time.RFC3339, lost)
		if err != nil {
			as.setDependabotRebaseUnconfirmed(key, time.Time{})
			return
		}
		posted, err := forge.Commented(ctx, owner, name, pr.Number, dependabotRebaseComment, since)
		if err != nil {
			log.Printf("dependabot: %s: rebase request still unconfirmed: %v", key, err)
			return
		}
		as.setDependabotRebaseUnconfirmed(key, time.Time{})
		if posted {
			return
		}
	}
	// The memo is persisted BEFORE the comment, so a process that dies between
	// the two (a self-update restart, a crash) never comments twice on one
	// head; a post that certainly did not land clears it so the next pass
	// asks again.
	as.setDependabotRebaseHead(key, pr.HeadSHA)
	as.setDependabotRebaseUnconfirmed(key, time.Time{})
	since := time.Now().Add(-commentClockSkew)
	if err := forge.Comment(ctx, owner, name, pr, dependabotRebaseComment); err != nil {
		log.Printf("dependabot: %s: rebase request failed: %v", key, err)
		if gh.IsTransientError(err) {
			// It may have landed behind the lost response.
			posted, rerr := forge.Commented(ctx, owner, name, pr.Number, dependabotRebaseComment, since)
			if rerr != nil {
				log.Printf("dependabot: %s: cannot tell whether it was posted, read again next pass: %v", key, rerr)
				as.setDependabotRebaseUnconfirmed(key, since)
				return
			}
			if posted {
				return
			}
		}
		as.setDependabotRebaseHead(key, "")
		return
	}
	log.Printf("dependabot: %s asked to rebase at %s — red only on %s, fixed on %s since",
		key, pr.HeadSHA, strings.Join(failing, ", "), pr.BaseRef)
}

// setDependabotRebaseUnconfirmed records (or, with the zero time, forgets) a
// rebase comment whose response was lost, and persists it.
func (as *AutonomousScheduler) setDependabotRebaseUnconfirmed(key string, since time.Time) {
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.state == nil {
		return
	}
	if since.IsZero() {
		if _, ok := as.state.DependabotRebaseUnconfirmed[key]; !ok {
			return
		}
		delete(as.state.DependabotRebaseUnconfirmed, key)
	} else {
		if as.state.DependabotRebaseUnconfirmed == nil {
			as.state.DependabotRebaseUnconfirmed = map[string]string{}
		}
		as.state.DependabotRebaseUnconfirmed[key] = since.UTC().Format(time.RFC3339)
	}
	as.persistStateLocked()
}

// pruneDependabotMemos drops every memo entry of a PR no longer open. A
// repository that was not read whole, or is no longer served, keeps its own.
func (as *AutonomousScheduler) pruneDependabotMemos(open map[string]string, read map[string]bool) {
	gone := func(key string) bool {
		if _, ok := open[key]; ok {
			return false
		}
		repo, _, _ := strings.Cut(key, "#")
		return read[strings.ToLower(repo)]
	}
	as.mu.Lock()
	defer as.mu.Unlock()
	pruneMemo(as.dependabotReadings, gone)
	pruneMemo(as.dependabotVetted, gone)
	if as.state == nil {
		return
	}
	heads := pruneMemo(as.state.DependabotRebaseHeads, gone)
	lost := pruneMemo(as.state.DependabotRebaseUnconfirmed, gone)
	failed := pruneMemo(as.state.DependabotMergeFailures, gone)
	if heads || lost || failed {
		as.persistStateLocked()
	}
}

func pruneMemo[V any](memo map[string]V, gone func(key string) bool) (changed bool) {
	for k := range memo {
		if gone(k) {
			delete(memo, k)
			changed = true
		}
	}
	return changed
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
	if v.NoFix != "" {
		fmt.Fprintf(&b, " No rebase was requested: %s.", v.NoFix)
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

// raiseDependabotMergeFailed raises the PR's card for a green PR whose merge
// failed, naming the failure and any failing merge-group check.
func (as *AutonomousScheduler) raiseDependabotMergeFailed(repo string, pr gh.OpenPRDetail, f DependabotMergeFailure) {
	what := "the merge failed"
	if len(f.FailedChecks) > 0 {
		what = "merge-group check failed: " + strings.Join(f.FailedChecks, ", ")
	}
	next := "It is tried again when its head or the base moves."
	if f.Attempts >= maxDependabotMergeAttempts {
		next = "It is not tried again until its head changes."
	}
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keyDependabotRed(repo, pr.Number),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("Dependabot PR %s#%d not merged: %s", repo, pr.Number, what),
		Body: fmt.Sprintf("Dependabot PR #%d is green at %s and could not be merged (attempt %d of %d): %s\n\n%s "+
			"The card clears when the PR merges, closes or gets a new head.",
			pr.Number, shortSHA(f.Head), f.Attempts, maxDependabotMergeAttempts, f.Reason, next),
		Producer:      producerDependabotRed,
		Standing:      true,
		Fingerprint:   fmt.Sprintf("merge:%s:%d:%s", f.Head, f.Attempts, what),
		Context:       attention.Context{Repo: repo, URL: pr.URL, Blocker: f.Reason},
		Options:       []attention.Option{noopOption("ack", "Acknowledge")},
		DefaultAction: attention.ExpireNoop,
		ExpiresAt:     standingExpiry(),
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
