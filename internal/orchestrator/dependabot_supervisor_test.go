package orchestrator

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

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
	f.merged = append(f.merged, pr.Number)
	return nil
}

func (f *fakeDependabotForge) Comment(_ context.Context, pr gh.OpenPRDetail, body string) error {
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
	as.drainBackground()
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
	if want := "list checks:s1 merge"; strings.Join(f.calls, " ") != want {
		t.Errorf("forge calls = %q, want %q: a green PR needs nothing but its checks and a merge", strings.Join(f.calls, " "), want)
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
			"s1":   {depOK("lint"), depRed("test")},
			"main": {depOK("lint"), depRed("test"), depOK("test")}, // test re-ran green on main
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
	as.ReleaseAdmission()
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
		checks: map[string][]gh.CheckDetail{"s1": {depRed("test")}, "main": {depOK("test")}},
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
