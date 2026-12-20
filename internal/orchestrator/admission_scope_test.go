package orchestrator

import (
	"slices"
	"testing"

	"github.com/nightgauge/nightgauge/internal/depgraph"
	"github.com/nightgauge/nightgauge/internal/intelligence/teams"
	"github.com/nightgauge/nightgauge/pkg/types"
)

// BEHAVIOURAL RED-PROOF: start without restoring and the excluded repository
// is served; restore without intersecting and a forged marker widens it.
func TestRepoScopeSurvivesARestartAndOnlyNarrows(t *testing.T) {
	t.Parallel()
	all := []depgraph.RepoConfig{{Owner: "octocat", Name: "acme"}, {Owner: "octocat", Name: "web"}}
	fresh := func() *AutonomousScheduler {
		as := newAttentionProducerScheduler(t)
		as.allRepos, as.repos = all, slices.Clone(all)
		return as
	}

	before := fresh()
	before.FilterRepos([]string{"octocat/acme"})
	saved := before.RepoScope()
	after := fresh()
	if err := after.RestoreRepoScope(saved); err != nil {
		t.Fatal(err)
	}
	if got := after.RepoScope(); !slices.Equal(got, []string{"octocat/acme"}) {
		t.Fatalf("scope = %v", got)
	}

	if err := after.RestoreRepoScope([]string{"octocat/web"}); err == nil || len(after.repos) != 1 || after.repos[0].Name != "acme" {
		t.Fatalf("a saved scope widened the fleet: %v, %v", after.repos, err)
	}
}

// BEHAVIOURAL RED-PROOF: queue only repo, number and the epic's labels and the
// sub-issue runs from main, ahead of what it depends on.
func TestAHeldWaveKeepsItsEpicLabelsAndOrder(t *testing.T) {
	t.Parallel()
	s, as := newGatedFixture(t)
	wo := newWaveOrchestrator(s, 20, "Org/repo", 2, 0)
	first := teams.SubIssue{Number: 21, Title: "first", Repo: "Org/repo"}
	second := teams.SubIssue{Number: 22, Title: "second", Repo: "Org/repo"}
	wo.rememberQueueFacts(first, []string{"type:bug"}, []types.BlockingRef{{Number: 7, State: "OPEN"}})
	epic := types.BoardItem{Number: 20, Repo: "Org/repo", Labels: []string{"type:epic"}}

	as.HoldAdmission("draining")
	wo.runSubagent(t.Context(), first, epic, 0, 0)
	as.ReleaseHold()
	// The hold lifted, and the next wave still waits behind the held one.
	wo.runSubagent(t.Context(), second, epic, 1, 0)

	a, b := s.queueItemUnlocked("Org/repo", 21), s.queueItemUnlocked("Org/repo", 22)
	if a == nil || b == nil {
		t.Fatalf("queued %v %v, want both", a, b)
	}
	if a.EpicNumber == nil || *a.EpicNumber != 20 || a.EpicRepo != "Org/repo" || !slices.Equal(a.Labels, []string{"type:bug"}) {
		t.Errorf("first = %+v, want the epic link and its own labels", a)
	}
	if len(a.BlockedBy) != 1 || a.BlockedBy[0].Number != 7 {
		t.Errorf("first blockers = %+v", a.BlockedBy)
	}
	if len(b.BlockedBy) != 1 || b.BlockedBy[0].Number != 21 {
		t.Errorf("second blockers = %+v, want the held #21", b.BlockedBy)
	}
}
