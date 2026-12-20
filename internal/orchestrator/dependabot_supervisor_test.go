package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/depgraph"
	gh "github.com/nightgauge/nightgauge/internal/github"
)

// fakeDependabotForge records every call. It is the supervisor's whole world:
// there is no provider anywhere in it, so a test that passes through it made
// no model call.
type fakeDependabotForge struct {
	mu       sync.Mutex
	prs      []gh.OpenPRDetail
	checks   map[string][]gh.CheckDetail // ref → checks
	listErr  error
	checkErr map[string]error // ref → error
	merged   []int
	comments []string // "#N:body@sha"
	// commentErr fails Comment; onComment runs inside it.
	commentErr error
	onComment  func()
	calls      []string
	// commits is a PR's commit list; absent means one Dependabot commit at
	// the listed head. tips is a branch's tip; absent means its name.
	commits    map[int][]gh.PRCommit
	commitsErr error
	tips       map[string]string
	tipErr     error
	// compares is "head...tip" → comparison; absent means the tip is one
	// commit past the merge base mainMergeBase.
	compares   map[string]gh.CommitComparison
	compareErr error
	// mergeErr fails Merge. posted and postedErr answer Commented.
	mergeErr  error
	posted    bool
	postedErr error
}

// mainMergeBase is the fake's merge base: a check red there and green on the
// tip has gone green on main since the PR was cut.
const mainMergeBase = "mergebase"

func (f *fakeDependabotForge) ChecksNow(_ context.Context, _, _, ref string) ([]gh.CheckDetail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "fresh:"+ref)
	if err := f.checkErr[ref]; err != nil {
		return nil, err
	}
	return f.checks[ref], nil
}

func (f *fakeDependabotForge) Compare(_ context.Context, _, _, head, tip string) (gh.CommitComparison, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "compare:"+head)
	if f.compareErr != nil {
		return gh.CommitComparison{}, f.compareErr
	}
	if c, ok := f.compares[head+"..."+tip]; ok {
		return c, nil
	}
	return gh.CommitComparison{MergeBase: mainMergeBase,
		Commits: []gh.ComparedCommit{{SHA: tip, FirstParent: mainMergeBase}}}, nil
}

func (f *fakeDependabotForge) Commented(context.Context, string, string, int, string, time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "commented")
	return f.posted, f.postedErr
}

func depCommit(sha string) gh.PRCommit {
	return gh.PRCommit{SHA: sha, Author: dependabotAuthor, Committer: webFlowCommitter, Verified: true}
}

func (f *fakeDependabotForge) Commits(_ context.Context, _, _ string, n int) ([]gh.PRCommit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("commits:%d", n))
	if f.commitsErr != nil {
		return nil, f.commitsErr
	}
	if cs, ok := f.commits[n]; ok {
		return cs, nil
	}
	for _, pr := range f.prs {
		if pr.Number == n {
			return []gh.PRCommit{depCommit(pr.HeadSHA)}, nil
		}
	}
	return nil, nil
}

func (f *fakeDependabotForge) BranchTip(_ context.Context, _, _, branch string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "tip:"+branch)
	if f.tipErr != nil {
		return "", f.tipErr
	}
	if sha, ok := f.tips[branch]; ok {
		return sha, nil
	}
	return branch, nil
}

func (f *fakeDependabotForge) ListOpenPRs(_ context.Context, _, _ string) ([]gh.OpenPRDetail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "list")
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]gh.OpenPRDetail(nil), f.prs...), nil
}

func (f *fakeDependabotForge) Checks(_ context.Context, _, _, ref string) ([]gh.CheckDetail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "checks:"+ref)
	if err := f.checkErr[ref]; err != nil {
		return nil, err
	}
	return f.checks[ref], nil
}

func (f *fakeDependabotForge) Merge(_ context.Context, _, _ string, pr gh.OpenPRDetail) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "merge")
	if f.mergeErr != nil {
		return f.mergeErr
	}
	f.merged = append(f.merged, pr.Number)
	return nil
}

func (f *fakeDependabotForge) Comment(_ context.Context, _, _ string, pr gh.OpenPRDetail, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "comment")
	if f.onComment != nil {
		f.onComment()
	}
	if f.commentErr != nil {
		return f.commentErr
	}
	f.comments = append(f.comments, body+"@"+pr.HeadSHA)
	return nil
}

func depOK(name string) gh.CheckDetail {
	return gh.CheckDetail{Name: name, Status: "COMPLETED", Conclusion: "SUCCESS"}
}

func depRed(name string) gh.CheckDetail {
	return gh.CheckDetail{Name: name, Status: "COMPLETED", Conclusion: "FAILURE"}
}

func depPR(n int, sha string) gh.OpenPRDetail {
	return gh.OpenPRDetail{Number: n, HeadRepo: "octocat/acme", NodeID: "PR_n", Author: "dependabot[bot]", HeadSHA: sha, BaseRef: "main",
		URL: "https://github.com/octocat/acme/pull/1"}
}

func newDependabotScheduler(t *testing.T, f *fakeDependabotForge) *AutonomousScheduler {
	t.Helper()
	as := newAttentionProducerScheduler(t)
	as.repos = []depgraph.RepoConfig{{Owner: "octocat", Name: "acme"}}
	as.SetDependabotForge(f)
	return as
}

func depTick(as *AutonomousScheduler) {
	as.superviseDependabot(context.Background())
	// Join, never cancel: a merge cut short by a cancel is not a merge failure.
	as.waitBackground()
}

// checkReads returns the check reads made since the last call.
func checkReads(f *fakeDependabotForge) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if ref, ok := strings.CutPrefix(c, "checks:"); ok {
			out = append(out, ref)
		}
	}
	f.calls = nil
	return out
}

func expireDependabotReadings(as *AutonomousScheduler) {
	as.mu.Lock()
	defer as.mu.Unlock()
	for k, r := range as.dependabotReadings {
		r.readAt = r.readAt.Add(-dependabotVerdictTTL)
		as.dependabotReadings[k] = r
	}
}

func dependabotCards(t *testing.T, as *AutonomousScheduler) []attention.DecisionRequest {
	t.Helper()
	var out []attention.DecisionRequest
	for _, r := range openRequests(t, as) {
		if r.Producer == producerDependabotRed && !r.Lifecycle.State.IsTerminal() {
			out = append(out, r)
		}
	}
	return out
}

func TestDependabotGreenPRMergesThroughTheMergePathWithNoOtherCall(t *testing.T) {
	t.Parallel()
	human := depPR(2, "h2")
	human.Author = "octocat"
	// Carries a Dependabot label but is not Dependabot's: never merged.
	human.Labels = []string{"dependencies"}
	fork := depPR(3, "f3")
	fork.HeadRepo = "mallory/acme"
	draft := depPR(4, "d4")
	draft.Draft = true
	f := &fakeDependabotForge{
		prs: []gh.OpenPRDetail{depPR(1, "s1"), human, fork, draft},
		checks: map[string][]gh.CheckDetail{"s1": {depOK("test"), depOK("lint")}, "h2": {depOK("test")},
			"f3": {depOK("test")}, "d4": {depOK("test")}},
	}
	as := newDependabotScheduler(t, f)
	depTick(as)

	if len(f.merged) != 1 || f.merged[0] != 1 {
		t.Fatalf("merged = %v, want [1]: a labelled human PR, a fork's branch and a draft are not the supervisor's", f.merged)
	}
	if want := "list tip:main checks:s1 commits:1 fresh:s1 merge"; strings.Join(f.calls, " ") != want {
		t.Errorf("forge calls = %q, want %q: a green PR needs only its checks, its commits' authors and a merge", strings.Join(f.calls, " "), want)
	}
	if len(dependabotCards(t, as)) != 0 || len(f.comments) != 0 {
		t.Error("a green PR must raise no card and post no comment")
	}
}

func TestDependabotPendingOrUncheckedPRWaits(t *testing.T) {
	t.Parallel()
	f := &fakeDependabotForge{
		prs: []gh.OpenPRDetail{depPR(1, "s1"), depPR(2, "s2")},
		checks: map[string][]gh.CheckDetail{
			"s1": {depOK("test"), {Name: "lint", Status: "IN_PROGRESS"}},
			// s2 has no checks yet: not observed, never green.
		},
	}
	as := newDependabotScheduler(t, f)
	depTick(as)
	if len(f.merged)+len(f.comments)+len(dependabotCards(t, as)) != 0 {
		t.Fatalf("merged %v, comments %v, cards %d — a PR still being checked must be left alone",
			f.merged, f.comments, len(dependabotCards(t, as)))
	}
}

func TestDependabotRedOnlyOnSinceGreenChecksGetsOneRebasePerHead(t *testing.T) {
	t.Parallel()
	f := &fakeDependabotForge{
		prs: []gh.OpenPRDetail{depPR(1, "s1")},
		checks: map[string][]gh.CheckDetail{
			"s1":          {depOK("lint"), depRed("test")},
			"main":        {depOK("lint"), depRed("test"), depOK("test")}, // test re-ran green on main
			mainMergeBase: {depOK("lint"), depRed("test")},
		},
	}
	// LatestCheckRuns keeps the latest run of a name by ID.
	f.checks["main"][1].ID, f.checks["main"][2].ID = 1, 2
	as := newDependabotScheduler(t, f)

	depTick(as)
	depTick(as)
	if len(f.comments) != 1 || f.comments[0] != dependabotRebaseComment+"@s1" {
		t.Fatalf("comments = %v, want exactly one rebase request for head s1", f.comments)
	}
	if len(dependabotCards(t, as)) != 0 || len(f.merged) != 0 {
		t.Error("a PR a rebase will fix gets no card and no merge")
	}
	as.mu.Lock()
	memo := as.state.DependabotRebaseHeads["octocat/acme#1"]
	as.mu.Unlock()
	if memo != "s1" {
		t.Errorf("persisted rebase memo = %q, want s1", memo)
	}

	// Dependabot rebased onto a new head that is still red the same way: one
	// more request, for the new head only.
	f.mu.Lock()
	f.prs = []gh.OpenPRDetail{depPR(1, "s2")}
	f.checks["s2"] = f.checks["s1"]
	f.mu.Unlock()
	depTick(as)
	depTick(as)
	if len(f.comments) != 2 || f.comments[1] != dependabotRebaseComment+"@s2" {
		t.Fatalf("comments = %v, want a second request for the new head s2 only", f.comments)
	}
}

func TestDependabotOtherRedRaisesOneCardNamingTheCheckAndRetractsWhenGreen(t *testing.T) {
	t.Parallel()
	f := &fakeDependabotForge{
		prs: []gh.OpenPRDetail{depPR(7, "s1")},
		checks: map[string][]gh.CheckDetail{
			"s1":   {depOK("lint"), depRed("e2e")},
			"main": {depOK("lint")}, // e2e is not green on main
		},
	}
	as := newDependabotScheduler(t, f)
	depTick(as)
	depTick(as)

	cards := dependabotCards(t, as)
	if len(cards) != 1 {
		t.Fatalf("cards = %d, want exactly one across two sweeps", len(cards))
	}
	if !strings.Contains(cards[0].Title, "e2e") || !cards[0].Standing {
		t.Errorf("card = %q standing=%v, want a standing card naming e2e", cards[0].Title, cards[0].Standing)
	}
	if len(f.comments) != 0 || len(f.merged) != 0 {
		t.Error("a PR red on a check that is red on main too must not be rebased or merged")
	}
	id := cards[0].ID

	// A sweep that could not read the repo, or the PR's checks, must not
	// retract it, and must not merge.
	f.mu.Lock()
	f.listErr = errors.New("502")
	f.mu.Unlock()
	depTick(as)
	if len(dependabotCards(t, as)) != 1 {
		t.Fatal("a failed list retracted the card: not looking is not evidence")
	}
	f.mu.Lock()
	f.listErr = nil
	f.checks["s1"] = []gh.CheckDetail{depOK("lint"), depOK("e2e")}
	f.checkErr = map[string]error{"s1": errors.New("502")}
	f.mu.Unlock()
	// A manual re-run moves no SHA: the remembered verdict expires instead.
	expireDependabotReadings(as)
	depTick(as)
	if len(dependabotCards(t, as)) != 1 || len(f.merged) != 0 {
		t.Fatal("a failed check read retracted the card or merged")
	}

	// Green now: merged, and the card retracted with evidence.
	f.mu.Lock()
	f.checkErr = nil
	f.mu.Unlock()
	depTick(as)
	got, _, err := as.Attention().Get(id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Lifecycle.State != attention.StateAutoResolved || got.Lifecycle.AutoResolved.Evidence == "" {
		t.Errorf("card state = %q record %+v, want auto_resolved with evidence", got.Lifecycle.State, got.Lifecycle.AutoResolved)
	}
	if len(f.merged) != 1 {
		t.Errorf("merged = %v, want the now-green PR merged", f.merged)
	}
}

func TestClassifyDependabotChecks(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		head, base []gh.CheckDetail
		want       string
	}{
		{"none", nil, nil, dependabotWait},
		{"green incl neutral and skipped", []gh.CheckDetail{depOK("a"),
			{Name: "b", Status: "COMPLETED", Conclusion: "NEUTRAL"},
			{Name: "c", Status: "COMPLETED", Conclusion: "SKIPPED"}}, nil, dependabotMerge},
		{"red, base unread", []gh.CheckDetail{depRed("a")}, nil, dependabotCard},
		{"red, green on base", []gh.CheckDetail{depRed("a")}, []gh.CheckDetail{depOK("a")}, dependabotRebase},
		{"red, absent on base", []gh.CheckDetail{depRed("a")}, []gh.CheckDetail{}, dependabotCard},
		{"red, pending on base", []gh.CheckDetail{depRed("a")}, []gh.CheckDetail{{Name: "a", Status: "QUEUED"}}, dependabotWait},
		{"cancelled is red", []gh.CheckDetail{{Name: "a", Status: "COMPLETED", Conclusion: "CANCELLED"}}, []gh.CheckDetail{}, dependabotCard},
	}
	for _, c := range cases {
		if got := classifyDependabotChecks(c.head, c.base).Action; got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
	// Mixed: one failure a rebase fixes, one it does not → a card naming both,
	// with only the base-red one as unfixable.
	v := classifyDependabotChecks([]gh.CheckDetail{depRed("z"), depRed("a")}, []gh.CheckDetail{depOK("a"), depRed("z")})
	if v.Action != dependabotCard || strings.Join(v.Failing, ",") != "a,z" || strings.Join(v.BaseRed, ",") != "z" {
		t.Errorf("mixed verdict = %+v, want card failing [a z] base-red [z]", v)
	}
}

func TestDependabotPassSkippedUnderAnAdmissionHold(t *testing.T) {
	t.Parallel()
	f := &fakeDependabotForge{prs: []gh.OpenPRDetail{depPR(1, "s1")},
		checks: map[string][]gh.CheckDetail{"s1": {depOK("lint")}}}
	as := newDependabotScheduler(t, f)
	as.DrainAdmission("self-update: draining")
	as.dependabotPass(context.Background())
	as.drainBackground()
	if len(f.calls) != 0 {
		t.Fatalf("forge calls %v during a drain: a pass could be cut off by the restart", f.calls)
	}
	as.ReleaseDrain()
	as.dependabotPass(context.Background())
	as.waitBackground()
	if len(f.merged) != 1 {
		t.Errorf("merged = %v after the hold lifted, want the green PR merged", f.merged)
	}
}

func TestDependabotRebaseMemoIsPersistedBeforeTheComment(t *testing.T) {
	t.Parallel()
	f := &fakeDependabotForge{
		prs:    []gh.OpenPRDetail{depPR(1, "s1")},
		checks: map[string][]gh.CheckDetail{"s1": {depRed("test")}, "main": {depOK("test")}, mainMergeBase: {depRed("test")}},
	}
	as := newDependabotScheduler(t, f)
	memo := func() string {
		as.mu.Lock()
		defer as.mu.Unlock()
		return as.state.DependabotRebaseHeads["octocat/acme#1"]
	}
	f.onComment = func() {
		if memo() != "s1" {
			t.Error("the memo was not persisted before the comment: a restart between them comments twice")
		}
	}
	f.commentErr = errors.New("HTTP 502")
	depTick(as)
	if memo() != "" {
		t.Error("a failed post must clear the memo so the next pass asks again")
	}
	f.commentErr = nil
	depTick(as)
	if len(f.comments) != 1 || memo() != "s1" {
		t.Errorf("comments = %v memo = %q, want one request on s1", f.comments, memo())
	}
}

// Every commit must be Dependabot's, wherever it sits in the list (#3477).
func TestDependabotForeignCommitIsNeverMergedOrRebased(t *testing.T) {
	t.Parallel()
	human := gh.PRCommit{SHA: "human00commit", Author: "octocat", Committer: "octocat", Verified: true}
	middle := []gh.PRCommit{depCommit("c1"), human, depCommit("s1")}
	var secondPage []gh.PRCommit
	for i := range 120 {
		secondPage = append(secondPage, depCommit(fmt.Sprintf("c%d", i)))
	}
	secondPage[110] = human
	secondPage[119] = depCommit("s1")
	var atCap []gh.PRCommit
	for range gh.MaxListedPRCommits {
		atCap = append(atCap, depCommit("s1"))
	}
	for _, c := range []struct {
		name    string
		commits []gh.PRCommit
		red     bool // red only on since-green checks, so a rebase is due
		names   string
	}{
		{"foreign first commit", []gh.PRCommit{human, depCommit("s1")}, false, "human0"},
		{"foreign middle commit", middle, false, "human0"},
		{"foreign commit on the second page", secondPage, false, "human0"},
		{"foreign head", []gh.PRCommit{depCommit("c1"), {SHA: "s1", Author: "octocat", Committer: "web-flow", Verified: true}}, false, "octocat"},
		{"unsigned spoof", []gh.PRCommit{{SHA: "s1", Author: dependabotAuthor, Committer: dependabotAuthor}}, false, "no verified signature"},
		{"human committer", []gh.PRCommit{{SHA: "s1", Author: dependabotAuthor, Committer: "octocat", Verified: true}}, false, "octocat"},
		{"unknown author", []gh.PRCommit{{SHA: "s1", Committer: "web-flow", Verified: true}}, false, "unknown account"},
		{"empty list", []gh.PRCommit{}, false, "empty"},
		{"list at the API's cap", atCap, false, "250"},
		{"foreign commit before a rebase", middle, true, "human0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeDependabotForge{
				prs:     []gh.OpenPRDetail{depPR(1, "s1")},
				checks:  map[string][]gh.CheckDetail{"s1": {depOK("test")}, "main": {depOK("test")}, mainMergeBase: {depRed("test")}},
				commits: map[int][]gh.PRCommit{1: c.commits},
			}
			if c.red {
				f.checks["s1"] = []gh.CheckDetail{depRed("test")}
			}
			as := newDependabotScheduler(t, f)
			depTick(as)
			depTick(as)
			if len(f.merged) != 0 || len(f.comments) != 0 {
				t.Fatalf("merged %v commented %v on a PR that is not only Dependabot's", f.merged, f.comments)
			}
			cards := dependabotCards(t, as)
			if len(cards) != 1 || !strings.Contains(cards[0].Title, c.names) {
				t.Fatalf("cards = %+v, want one naming %q", cards, c.names)
			}
		})
	}
}

func TestDependabotUnreadableOrStaleCommitListWaits(t *testing.T) {
	t.Parallel()
	f := &fakeDependabotForge{
		prs:     []gh.OpenPRDetail{depPR(1, "s1")},
		checks:  map[string][]gh.CheckDetail{"s1": {depOK("test")}},
		commits: map[int][]gh.PRCommit{1: {depCommit("s1"), depCommit("s2")}}, // a push landed after the list
	}
	as := newDependabotScheduler(t, f)
	depTick(as)
	if len(f.merged) != 0 {
		t.Fatal("merged on a commit list that does not end at the head")
	}
	f.commits = nil
	f.commitsErr = errors.New("502")
	depTick(as)
	if len(f.merged) != 0 || len(dependabotCards(t, as)) != 0 {
		t.Fatal("acted on a commit list that could not be read")
	}
	f.commitsErr = nil
	depTick(as)
	if len(f.merged) != 1 {
		t.Fatalf("merged = %v once the list read clean, want the PR", f.merged)
	}
}

func TestDependabotUnchangedRedReadsNoChecksAndKeepsItsCard(t *testing.T) {
	t.Parallel()
	f := &fakeDependabotForge{
		prs: []gh.OpenPRDetail{depPR(7, "s1")},
		checks: map[string][]gh.CheckDetail{
			"s1": {depRed("e2e")}, "s2": {depRed("e2e")}, "tip1": {depOK("lint")}, "tip2": {depOK("lint")},
		},
		tips: map[string]string{"main": "tip1"},
	}
	as := newDependabotScheduler(t, f)
	depTick(as)
	if got := checkReads(f); !slices.Equal(got, []string{"s1", "tip1"}) {
		t.Fatalf("first sweep read %v, want the head and the base tip", got)
	}
	depTick(as)
	if got := checkReads(f); len(got) != 0 {
		t.Fatalf("second sweep read %v with head and base unchanged, want no check read", got)
	}
	if len(dependabotCards(t, as)) != 1 {
		t.Fatal("a reused verdict did not count as observed: the card was retracted")
	}

	// An unreadable tip is not "unchanged": nothing is retracted on it.
	f.tipErr = errors.New("502")
	depTick(as)
	if got := checkReads(f); len(got) != 0 || len(dependabotCards(t, as)) != 1 {
		t.Fatalf("unreadable tip: read %v, cards %d", got, len(dependabotCards(t, as)))
	}
	f.tipErr = nil

	f.tips["main"] = "tip2"
	depTick(as)
	if got := checkReads(f); !slices.Equal(got, []string{"s1", "tip2"}) {
		t.Fatalf("moved base read %v, want a re-read", got)
	}
	f.prs = []gh.OpenPRDetail{depPR(7, "s2")}
	depTick(as)
	if got := checkReads(f); !slices.Equal(got, []string{"s2", "tip2"}) {
		t.Fatalf("moved head read %v, want a re-read", got)
	}
	expireDependabotReadings(as)
	depTick(as)
	if got := checkReads(f); !slices.Equal(got, []string{"s2", "tip2"}) {
		t.Fatalf("expired verdict read %v, want a re-read", got)
	}
}

func TestDependabotPendingIsReadAgainAndThenMerges(t *testing.T) {
	t.Parallel()
	f := &fakeDependabotForge{prs: []gh.OpenPRDetail{depPR(1, "s1")},
		checks: map[string][]gh.CheckDetail{"s1": {{Name: "test", Status: "IN_PROGRESS"}}}}
	as := newDependabotScheduler(t, f)
	depTick(as)
	f.checks["s1"] = []gh.CheckDetail{depOK("test")}
	depTick(as)
	if len(f.merged) != 1 {
		t.Fatalf("merged = %v, want the PR once its checks finished on the same SHA", f.merged)
	}
}

// A card for a check missing from a base still being checked is not settled:
// the check may appear green there on the same SHA.
func TestDependabotCardOnAnUnsettledBaseIsReadAgain(t *testing.T) {
	t.Parallel()
	f := &fakeDependabotForge{prs: []gh.OpenPRDetail{depPR(1, "s1")},
		checks: map[string][]gh.CheckDetail{"s1": {depRed("e2e")}, mainMergeBase: {depRed("e2e")},
			"main": {{Name: "lint", Status: "IN_PROGRESS"}}}}
	as := newDependabotScheduler(t, f)
	depTick(as)
	f.checks["main"] = []gh.CheckDetail{depOK("lint"), depOK("e2e")}
	depTick(as)
	if len(f.comments) != 1 {
		t.Fatalf("comments = %v, want the rebase once the base's check went green", f.comments)
	}
}

// greenThenRed turns the head red after the pass's first check read.
type greenThenRed struct {
	*fakeDependabotForge
	reads int
}

func (g *greenThenRed) Checks(context.Context, string, string, string) ([]gh.CheckDetail, error) {
	g.reads++
	if g.reads == 1 {
		return []gh.CheckDetail{depOK("test")}, nil
	}
	return []gh.CheckDetail{depRed("test")}, nil
}

func (g *greenThenRed) ChecksNow(ctx context.Context, owner, repo, ref string) ([]gh.CheckDetail, error) {
	return g.Checks(ctx, owner, repo, ref)
}

func TestDependabotGreenIsReadAgainBeforeTheMerge(t *testing.T) {
	t.Parallel()
	f := &fakeDependabotForge{prs: []gh.OpenPRDetail{depPR(1, "s1")}}
	as := newDependabotScheduler(t, f)
	as.SetDependabotForge(&greenThenRed{fakeDependabotForge: f})
	depTick(as)
	if len(f.merged) != 0 {
		t.Fatal("merged a head that went red after the first read")
	}
}

// pushThenMerge reads like the fake and merges through the production forge.
type pushThenMerge struct {
	*fakeDependabotForge
	real GitHubDependabotForge
	errs []error
}

func (p *pushThenMerge) Merge(ctx context.Context, owner, repo string, pr gh.OpenPRDetail) error {
	err := p.real.Merge(ctx, owner, repo, pr)
	p.errs = append(p.errs, err)
	return err
}

type roundTripFunc3477 func(*http.Request) (*http.Response, error)

func (f roundTripFunc3477) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A head pushed between the check read and the merge is refused by the
// production merge, on both paths (#3477).
func TestDependabotMergeIsPinnedToTheHeadWhoseChecksWereRead(t *testing.T) {
	t.Parallel()
	for name, queue := range map[string]bool{"direct": false, "queue": true} {
		t.Run(name, func(t *testing.T) {
			var writes int
			client := gh.NewClientWithHTTPClient(&http.Client{Transport: roundTripFunc3477(func(r *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				body := fmt.Sprintf(`{"data":{"node":{"id":"PR_n","number":1,"state":"OPEN","baseRefName":"main",`+
					`"isMergeQueueEnabled":%t,"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","headRefOid":"pushed"}}}`, queue)
				if strings.Contains(string(raw), "mutation") {
					writes++
					body = `{"data":{}}`
				}
				return &http.Response{StatusCode: 200, Request: r,
					Header: http.Header{"Content-Type": []string{"application/json"}},
					Body:   io.NopCloser(strings.NewReader(body))}, nil
			})})
			f := &fakeDependabotForge{prs: []gh.OpenPRDetail{depPR(1, "s1")},
				checks: map[string][]gh.CheckDetail{"s1": {depOK("test")}}}
			as := newDependabotScheduler(t, f)
			forge := &pushThenMerge{fakeDependabotForge: f, real: GitHubDependabotForge{
				Resolve: func(context.Context, string, string) (*gh.Client, error) { return client, nil },
			}}
			as.SetDependabotForge(forge)
			as.superviseDependabot(context.Background())
			as.waitBackground()
			if len(forge.errs) != 1 || !errors.Is(forge.errs[0], gh.ErrHeadMoved) || writes != 0 {
				t.Fatalf("merge errors = %v, writes = %d: the pushed head must be refused unwritten", forge.errs, writes)
			}
		})
	}
}

func depRedPR(checks map[string][]gh.CheckDetail) *fakeDependabotForge {
	all := map[string][]gh.CheckDetail{"s1": {depRed("test")}, "main": {depOK("test")}}
	for k, v := range checks {
		all[k] = v
	}
	return &fakeDependabotForge{prs: []gh.OpenPRDetail{depPR(1, "s1")}, checks: all}
}

// "Since gone green on main" needs evidence (ADR-015): green on the tip alone
// looks the same for a bump that breaks the check itself.
//
// BEHAVIOURAL RED-PROOF: return the candidate from read without
// confirmFixedSince and every card case is asked to rebase instead.
func TestDependabotRebaseNeedsEvidenceThatMainWasFixed(t *testing.T) {
	t.Parallel()
	cancelled := gh.CheckDetail{Name: "test", Status: "COMPLETED", Conclusion: "CANCELLED"}
	commit := func(sha, parent string) gh.ComparedCommit { return gh.ComparedCommit{SHA: sha, FirstParent: parent} }
	var long []gh.ComparedCommit
	parent := mainMergeBase
	for i := range 30 {
		sha := fmt.Sprintf("m%d", i)
		long = append(long, commit(sha, parent))
		parent = sha
	}
	long = append(long, commit("main", parent))

	for _, c := range []struct {
		name   string
		checks map[string][]gh.CheckDetail
		cmp    *gh.CommitComparison
		rebase bool
	}{
		{"always green on main, so the bump breaks it",
			map[string][]gh.CheckDetail{mainMergeBase: {depOK("test")}}, nil, false},
		{"rebased onto the tip and still red",
			map[string][]gh.CheckDetail{mainMergeBase: {depRed("test")}}, &gh.CommitComparison{MergeBase: "main"}, false},
		{"cancelled on main is not evidence",
			map[string][]gh.CheckDetail{mainMergeBase: {cancelled}}, nil, false},
		{"absent on main is not evidence",
			map[string][]gh.CheckDetail{mainMergeBase: {depOK("lint")}}, nil, false},
		{"another check's failure is not evidence",
			map[string][]gh.CheckDetail{mainMergeBase: {depRed("lint"), depOK("test")}}, nil, false},
		{"red at the merge base, fixed since",
			map[string][]gh.CheckDetail{mainMergeBase: {depRed("test")}}, nil, true},
		{"red between the merge base and the tip",
			map[string][]gh.CheckDetail{"m1": {depRed("test")}, mainMergeBase: {depOK("test")}},
			&gh.CommitComparison{MergeBase: mainMergeBase,
				Commits: []gh.ComparedCommit{commit("m1", mainMergeBase), commit("main", "m1")}}, true},
		{"red only on a merged branch's commit",
			map[string][]gh.CheckDetail{"side": {depRed("test")}, mainMergeBase: {depOK("test")}},
			&gh.CommitComparison{MergeBase: mainMergeBase,
				Commits: []gh.ComparedCommit{commit("side", mainMergeBase), commit("main", mainMergeBase)}}, false},
		{"red further back than is read",
			map[string][]gh.CheckDetail{"m2": {depRed("test")}, mainMergeBase: {depOK("test")}},
			&gh.CommitComparison{MergeBase: mainMergeBase, Commits: long}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := depRedPR(c.checks)
			if c.cmp != nil {
				f.compares = map[string]gh.CommitComparison{"s1...main": *c.cmp}
			}
			as := newDependabotScheduler(t, f)
			depTick(as)
			depTick(as)
			cards := dependabotCards(t, as)
			if c.rebase {
				if len(f.comments) != 1 || len(cards) != 0 {
					t.Fatalf("comments %v cards %d, want one rebase", f.comments, len(cards))
				}
				return
			}
			if len(f.comments) != 0 || len(cards) != 1 || !strings.Contains(cards[0].Title, "test") {
				t.Fatalf("comments %v cards %+v, want a card naming the check", f.comments, cards)
			}
		})
	}
}

func TestDependabotUnreadableComparisonDoesNothing(t *testing.T) {
	t.Parallel()
	f := depRedPR(nil)
	f.compareErr = errors.New("HTTP 502")
	as := newDependabotScheduler(t, f)
	depTick(as)
	if len(f.comments)+len(dependabotCards(t, as)) != 0 {
		t.Fatal("acted on a comparison that was not read")
	}
}

// A settled verdict, green or red, costs no check request (criterion 16).
//
// BEHAVIOURAL RED-PROOF: remember only red verdicts and the green PR is read
// on every sweep.
func TestDependabotUnchangedGreenMakesNoCheckRequest(t *testing.T) {
	t.Parallel()
	f := &fakeDependabotForge{prs: []gh.OpenPRDetail{depPR(1, "s1")},
		checks:   map[string][]gh.CheckDetail{"s1": {depOK("test")}},
		mergeErr: errors.New("merge PR (SQUASH): Pull Request is not mergeable")}
	as := newDependabotScheduler(t, f)
	depTick(as)
	checkReads(f)
	depTick(as)
	for _, call := range f.calls {
		if strings.HasPrefix(call, "checks:") || strings.HasPrefix(call, "fresh:") {
			t.Fatalf("second sweep made %v for an unchanged green PR", f.calls)
		}
	}
}

// BEHAVIOURAL RED-PROOF: only log a merge failure and it is enqueued again
// every pass, with no card.
func TestDependabotFailedMergeIsNotRetriedAndHasACard(t *testing.T) {
	t.Parallel()
	f := &fakeDependabotForge{prs: []gh.OpenPRDetail{depPR(503, "s1")},
		tips:   map[string]string{"main": "tip1"},
		checks: map[string][]gh.CheckDetail{"s1": {depOK("test")}, "s2": {depOK("test")}},
		mergeErr: fmt.Errorf("merge PR #503 via merge queue: %w",
			&gh.MergeQueueError{PRNumber: 503, Kind: gh.MergeQueueDequeued, FailedChecks: []string{"integration"}})}
	as := newDependabotScheduler(t, f)
	attempts := func() (n int) {
		for _, c := range f.calls {
			if c == "merge" {
				n++
			}
		}
		return n
	}
	depTick(as)
	depTick(as)
	depTick(as)
	cards := dependabotCards(t, as)
	if attempts() != 1 || len(cards) != 1 || !strings.Contains(cards[0].Title, "integration") {
		t.Fatalf("attempts = %d cards = %+v, want one attempt and a card naming the failed check", attempts(), cards)
	}

	for _, tip := range []string{"tip2", "tip3", "tip4"} {
		f.tips["main"] = tip
		depTick(as)
		depTick(as)
	}
	if attempts() != maxDependabotMergeAttempts {
		t.Fatalf("attempts = %d, want %d per head", attempts(), maxDependabotMergeAttempts)
	}
	if len(dependabotCards(t, as)) != 1 {
		t.Fatal("the exhausted head lost its card")
	}

	f.prs = []gh.OpenPRDetail{depPR(503, "s2")}
	f.mergeErr = nil
	depTick(as)
	depTick(as)
	if len(f.merged) == 0 || len(dependabotCards(t, as)) != 0 {
		t.Fatalf("merged %v cards %d on a new head", f.merged, len(dependabotCards(t, as)))
	}
}

func TestDependabotTransientMergeFailureRetriesWithoutCounting(t *testing.T) {
	t.Parallel()
	for _, err := range []error{
		errors.New("non-200 OK status code: 502 Bad Gateway"),
		errors.New("API rate limit exceeded"),
		errors.New("merge PR (SQUASH): Base branch was modified. Review and try the merge again."),
		io.ErrUnexpectedEOF,
	} {
		f := &fakeDependabotForge{prs: []gh.OpenPRDetail{depPR(1, "s1")},
			checks: map[string][]gh.CheckDetail{"s1": {depOK("test")}}, mergeErr: err}
		as := newDependabotScheduler(t, f)
		for range maxDependabotMergeAttempts + 1 {
			depTick(as)
		}
		f.mergeErr = nil
		depTick(as)
		if len(f.merged) != 1 || len(dependabotCards(t, as)) != 0 {
			t.Errorf("%v: merged %v cards %d", err, f.merged, len(dependabotCards(t, as)))
		}
	}
}

// BEHAVIOURAL RED-PROOF: clear the memo on every comment error and a post
// that landed behind a timeout is posted twice.
func TestDependabotTimeoutAfterAcceptPostsOnce(t *testing.T) {
	t.Parallel()
	for name, readFails := range map[string]bool{"read back at once": false, "read back on a later pass": true} {
		t.Run(name, func(t *testing.T) {
			f := depRedPR(map[string][]gh.CheckDetail{mainMergeBase: {depRed("test")}})
			f.commentErr = context.DeadlineExceeded
			f.posted = true
			if readFails {
				f.postedErr = errors.New("HTTP 502")
			}
			as := newDependabotScheduler(t, f)
			depTick(as)
			f.commentErr, f.postedErr = nil, nil
			depTick(as)
			depTick(as)
			var posts int
			for _, c := range f.calls {
				if c == "comment" {
					posts++
				}
			}
			if posts != 1 {
				t.Fatalf("posted %d times: %v", posts, f.calls)
			}
		})
	}
}

// perRepoList fails one repository's list.
type perRepoList struct {
	*fakeDependabotForge
	down   string
	byRepo map[string][]gh.OpenPRDetail
}

func (p *perRepoList) ListOpenPRs(_ context.Context, owner, repo string) ([]gh.OpenPRDetail, error) {
	if repo == p.down {
		return nil, errors.New("HTTP 502")
	}
	return p.byRepo[repo], nil
}

// BEHAVIOURAL RED-PROOF: skip all retraction on any read error and acme's
// card stays.
func TestDependabotAnUnreadRepositoryProtectsOnlyItsOwnCards(t *testing.T) {
	t.Parallel()
	a, b := depPR(1, "a1"), depPR(2, "b2")
	b.HeadRepo = "octocat/web"
	f := &fakeDependabotForge{checks: map[string][]gh.CheckDetail{"a1": {depRed("test")}, "b2": {depRed("test")}}}
	as := newDependabotScheduler(t, f)
	as.repos = append(as.repos, depgraph.RepoConfig{Owner: "octocat", Name: "web"})
	forge := &perRepoList{fakeDependabotForge: f, byRepo: map[string][]gh.OpenPRDetail{"acme": {a}, "web": {b}}}
	as.SetDependabotForge(forge)
	depTick(as)
	if n := len(dependabotCards(t, as)); n != 2 {
		t.Fatalf("setup: %d cards", n)
	}
	forge.byRepo["acme"], forge.down = nil, "web"
	depTick(as)
	cards := dependabotCards(t, as)
	if len(cards) != 1 || cards[0].Context.Repo != "octocat/web" {
		t.Fatalf("cards = %+v, want only the unread repository's", cards)
	}
}

// BEHAVIOURAL RED-PROOF: treat every repository outside this pass as read and
// a narrowed allowlist retracts a true card and forgets its rebase.
func TestDependabotARepositoryNoLongerServedKeepsItsCardsAndMemos(t *testing.T) {
	t.Parallel()
	f := &fakeDependabotForge{prs: []gh.OpenPRDetail{depPR(1, "a1")},
		checks: map[string][]gh.CheckDetail{"a1": {depRed("test")}}}
	as := newDependabotScheduler(t, f)
	depTick(as)
	as.setDependabotRebaseHead("octocat/acme#1", "a1")
	for _, repos := range [][]depgraph.RepoConfig{{{Owner: "octocat", Name: "web"}}, nil} {
		as.repos = repos
		f.prs = nil
		depTick(as)
		if n := len(dependabotCards(t, as)); n != 1 || as.state.DependabotRebaseHeads["octocat/acme#1"] != "a1" {
			t.Fatalf("serving %v: cards %d memos %v", repos, n, as.state.DependabotRebaseHeads)
		}
	}
}

func TestLockDirectMergeSerializesOneBaseOnly(t *testing.T) {
	t.Parallel()
	unlock := lockDirectMerge("octocat/serial@main")
	lockDirectMerge("octocat/serial@next")() // another base does not wait
	got := make(chan struct{})
	go func() {
		defer close(got)
		lockDirectMerge("octocat/serial@main")()
	}()
	select {
	case <-got:
		t.Fatal("two merges into one base ran at once")
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	<-got
}

// Two repositories are read as two identities.
//
// BEHAVIOURAL RED-PROOF: build the forge over one client and both requests
// carry the same credential.
func TestGitHubDependabotForgeUsesEachRepositorysClient(t *testing.T) {
	t.Parallel()
	used := map[string]string{}
	client := func(identity string) *gh.Client {
		return gh.NewClientWithHTTPClient(&http.Client{Transport: roundTripFunc3477(func(r *http.Request) (*http.Response, error) {
			used[r.URL.Path] = identity
			return &http.Response{StatusCode: 200, Request: r,
				Header: http.Header{"Content-Type": []string{"application/json"}},
				Body:   io.NopCloser(strings.NewReader(`[]`))}, nil
		})})
	}
	clients := map[string]*gh.Client{"octocat/acme": client("acme-bot"), "example/web": client("web-bot")}
	forge := GitHubDependabotForge{Resolve: func(_ context.Context, owner, repo string) (*gh.Client, error) {
		return clients[owner+"/"+repo], nil
	}}
	for _, r := range [][2]string{{"octocat", "acme"}, {"example", "web"}} {
		if _, err := forge.ListOpenPRs(context.Background(), r[0], r[1]); err != nil {
			t.Fatal(err)
		}
	}
	if used["/repos/octocat/acme/pulls"] != "acme-bot" || used["/repos/example/web/pulls"] != "web-bot" {
		t.Fatalf("identities used = %v", used)
	}
}

func TestDependabotMemosAreSafeToReadInAStatus(t *testing.T) {
	t.Parallel()
	as := newDependabotScheduler(t, &fakeDependabotForge{})
	as.setDependabotMergeFailure("octocat/acme#1", &DependabotMergeFailure{Head: "s1"})
	snap := as.Status()
	as.setDependabotMergeFailure("octocat/acme#1", nil)
	if snap.DependabotMergeFailures["octocat/acme#1"].Head != "s1" {
		t.Fatal("Status shares the live memo")
	}
}
