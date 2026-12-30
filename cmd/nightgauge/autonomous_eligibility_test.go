package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/depgraph"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/trust"
)

type eligForge struct {
	levels    map[string]trust.Level
	open      []gh.OpenIssue
	permCalls int
}

func (f *eligForge) RepoPermission(_ context.Context, _, _, login string) (trust.Level, error) {
	f.permCalls++
	if l, ok := f.levels[login]; ok {
		return l, nil
	}
	return "", errors.New("REST 404")
}

func (f *eligForge) IssueSignals(context.Context, string, string, int) (trust.Signals, error) {
	return trust.Signals{}, errors.New("not read")
}

func (f *eligForge) OpenIssues(context.Context, string, string) ([]gh.OpenIssue, error) {
	return f.open, nil
}

// The report decides each open issue: a writer's and the pipeline App's are
// eligible; github-actions[bot]'s are not unless trusted_bots lists it; and
// the report costs one permission call per distinct human author (#2130).
func TestEligibilityReport_TodaysAuthorsStayEligible(t *testing.T) {
	f := &eligForge{levels: map[string]trust.Level{"maintainer": trust.LevelAdmin, "outsider": trust.LevelRead}}
	for i := 1; i <= 40; i++ {
		f.open = append(f.open, gh.OpenIssue{Number: i, Author: "maintainer"})
	}
	f.open = append(f.open,
		gh.OpenIssue{Number: 41, Author: "nightgauge-pipeline[bot]"},
		gh.OpenIssue{Number: 42, Author: "github-actions[bot]"},
		gh.OpenIssue{Number: 43, Author: "outsider", Labels: []string{"type:bug"}})
	rep, err := buildEligibilityReport(context.Background(), trust.NewGate(f, nil), f, readyBoard(nil), noHolds{}, "nightgauge", "nightgauge", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	// github-actions[bot] is no longer trusted by default (#2130).
	if rep.Total != 43 || rep.Eligible != 41 || rep.Ineligible != 2 {
		t.Fatalf("report = %d total, %d eligible, %d not; want 43/41/2", rep.Total, rep.Eligible, rep.Ineligible)
	}
	if last := rep.Issues[42]; last.Eligible || last.AuthorLevel != "read" {
		t.Errorf("outsider row = %+v", last)
	}
	if f.permCalls != 2 {
		t.Errorf("permission calls = %d, want 2 (one per distinct human author)", f.permCalls)
	}
}

// fakePlacements serves board placements by issue number; an unknown number is
// off the board.
type fakePlacements struct {
	byNumber map[int]gh.BoardPlacement
	calls    int
}

func (f *fakePlacements) Placement(_ context.Context, _, _ string, number, _ int) (gh.BoardPlacement, error) {
	f.calls++
	if p, ok := f.byNumber[number]; ok {
		return p, nil
	}
	if f.byNumber == nil {
		return gh.BoardPlacement{OnBoard: true, Status: "Ready", Labels: []string{gh.LabelRefined}}, nil
	}
	return gh.BoardPlacement{}, nil
}

// readyBoard returns a checker on board 1; nil placements put every issue in
// Ready, refined.
func readyBoard(byNumber map[int]gh.BoardPlacement) readinessChecker {
	return newReadinessChecker(nil, &fakePlacements{byNumber: byNumber}, 1)
}

// A trusted issue the scheduler would skip is NOT eligible and names the skip
// reason; a trusted Ready issue stays eligible (#3278).
func TestEligibilityReport_BoardReadiness(t *testing.T) {
	f := &eligForge{levels: map[string]trust.Level{"maintainer": trust.LevelAdmin}}
	f.open = []gh.OpenIssue{
		{Number: 1, Author: "maintainer"},
		{Number: 2, Author: "maintainer"},
		{Number: 3, Author: "maintainer"},
	}
	board := readyBoard(map[int]gh.BoardPlacement{
		1: {OnBoard: true, Status: "Ready"},
		// 2 is off the board.
		3: {OnBoard: true, Status: "Ready", Labels: []string{"owner-action"}},
	})
	rep, err := buildEligibilityReport(context.Background(), trust.NewGate(f, nil), f, board, noHolds{}, "acme", "app", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Eligible != 1 || rep.Ineligible != 2 {
		t.Fatalf("eligible/ineligible = %d/%d, want 1/2: %+v", rep.Eligible, rep.Ineligible, rep.Issues)
	}
	if r := rep.Issues[0]; !r.Eligible || !r.OnBoard || r.BoardStatus != "Ready" || len(r.SkipReasons) != 0 {
		t.Errorf("Ready row = %+v", r)
	}
	off := rep.Issues[1]
	if off.Eligible || !off.Trusted || off.OnBoard || len(off.SkipReasons) == 0 || off.SkipReasons[0].Code != "not-on-board" {
		t.Errorf("off-board row = %+v, want NOT eligible naming not-on-board", off)
	}
	if ex := rep.Issues[2]; ex.Eligible || len(ex.SkipReasons) != 1 || ex.SkipReasons[0].Code != "excluded-label" {
		t.Errorf("excluded row = %+v", ex)
	}
}

// With no board resolved for the repo, nothing is read and every issue is
// reported off the board — the scheduler dispatches only board items.
func TestEligibilityReport_NoBoard(t *testing.T) {
	f := &eligForge{levels: map[string]trust.Level{"maintainer": trust.LevelAdmin}}
	f.open = []gh.OpenIssue{{Number: 1, Author: "maintainer"}}
	reader := &fakePlacements{}
	rep, err := buildEligibilityReport(context.Background(), trust.NewGate(f, nil), f, newReadinessChecker(nil, reader, 0), noHolds{}, "acme", "app", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if reader.calls != 0 || rep.Eligible != 0 || rep.Issues[0].SkipReasons[0].Code != "not-on-board" {
		t.Fatalf("calls=%d report=%+v", reader.calls, rep)
	}
}

// noHolds is a dependencyChecker for reports whose issues have no dependency.
type noHolds struct{}

func (noHolds) hold(context.Context, string, string, int) (*orchestrator.SkipReason, error) {
	return nil, nil
}

// graphChecker is the production checker over an injected graph; builds counts
// graph builds.
func graphChecker(g *depgraph.Graph, buildErr error, states map[string]string) (c *graphDependencyChecker, builds *int) {
	builds = new(int)
	return &graphDependencyChecker{build: func(ctx context.Context) (*orchestrator.DependencyEvaluator, *depgraph.Graph, error) {
		*builds++
		if buildErr != nil {
			return nil, nil, buildErr
		}
		return orchestrator.NewDependencyEvaluator(ctx, g,
			func(context.Context, []string) map[string]string { return states },
			func(_ context.Context, _ map[string][]string, unknown []string) map[string]orchestrator.ValidationState {
				out := map[string]orchestrator.ValidationState{}
				for _, k := range unknown {
					out[k] = orchestrator.ValidationState{}
				}
				return out
			}, false), g, nil
	}}, builds
}

// dependencyGraph holds these open Ready issues of acme/app:
//
//	1: a blocked-by link to the open 10
//	2: a sub-issue of epic 20, whose text depends on the open 10
//	3: a blocked-by link to 11, which is closed and so on no board read
//	4: no dependency
func dependencyGraph() *depgraph.Graph {
	const repo = "acme/app"
	id := func(n int) depgraph.NodeID { return depgraph.NodeID{Repo: repo, Number: n} }
	g := depgraph.NewGraph()
	for _, n := range []int{1, 2, 3, 4, 10, 20} {
		node := &depgraph.Node{Repo: repo, Number: n, State: "OPEN", BoardStatus: "Ready"}
		switch n {
		case 2:
			node.EpicNumber = 20
		case 20:
			node.Labels = []string{gh.LabelEpic}
		}
		g.AddNode(node)
	}
	g.AddEdge(depgraph.Edge{From: id(1), To: id(10), Type: "blockedBy", Source: depgraph.EdgeSourceGraphQL})
	g.AddEdge(depgraph.Edge{From: id(20), To: id(10), Type: "bodyDeclared", Source: "depends_on", SourceLine: "Depends on: #10"})
	g.AddEdge(depgraph.Edge{From: id(3), To: id(11), Type: "blockedBy", Source: depgraph.EdgeSourceGraphQL})
	return g
}

func dependencyReport(t *testing.T, deps dependencyChecker, numbers ...int) (eligibilityReport, error) {
	t.Helper()
	f := &eligForge{levels: map[string]trust.Level{"maintainer": trust.LevelAdmin}}
	for _, n := range numbers {
		f.open = append(f.open, gh.OpenIssue{Number: n, Author: "maintainer"})
	}
	// The repository's spelling differs from the graph's on purpose.
	return buildEligibilityReport(context.Background(), trust.NewGate(f, nil), f, readyBoard(nil), deps, "Acme", "App", nil, true)
}

// An issue the scheduler holds for an open dependency is NOT eligible and the
// reason names the blocker and the source; a closed blocker holds nothing; and
// the whole report costs one graph build (#4501).
func TestEligibilityReport_DependencyHolds(t *testing.T) {
	deps, builds := graphChecker(dependencyGraph(), nil, map[string]string{"acme/app#11": "CLOSED"})
	rep, err := dependencyReport(t, deps, 1, 2, 3, 4)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Eligible != 2 || rep.Ineligible != 2 {
		t.Fatalf("eligible/ineligible = %d/%d, want 2/2: %+v", rep.Eligible, rep.Ineligible, rep.Issues)
	}
	for i, want := range []struct {
		code  string
		parts []string
	}{
		{"blocked-by-open-dep", []string{"acme/app#10", "a blocked-by link"}},
		{"blocked-by-epic-dep", []string{"acme/app#10", "its epic #20", "Depends on: #10"}},
	} {
		row := rep.Issues[i]
		if row.Eligible || !row.Trusted || len(row.SkipReasons) != 1 || row.SkipReasons[0].Code != want.code {
			t.Errorf("#%d = %+v, want NOT eligible with %s", row.Number, row, want.code)
			continue
		}
		for _, p := range want.parts {
			if !strings.Contains(row.SkipReasons[0].Detail, p) {
				t.Errorf("#%d detail %q does not name %q", row.Number, row.SkipReasons[0].Detail, p)
			}
		}
	}
	for _, row := range rep.Issues[2:] {
		if !row.Eligible || len(row.SkipReasons) != 0 {
			t.Errorf("#%d = %+v, want eligible", row.Number, row)
		}
	}
	if *builds != 1 {
		t.Errorf("graph builds = %d, want 1", *builds)
	}
}

// A dependency read that fails is an error, never "eligible" (#4501).
func TestEligibilityReport_UnreadDependenciesFail(t *testing.T) {
	unread := func(key string) *depgraph.Graph {
		g := dependencyGraph()
		g.UnreadBodies = []string{key}
		return g
	}
	for name, tc := range map[string]struct {
		graph    *depgraph.Graph
		buildErr error
		number   int
		want     string
	}{
		"graph build fails":   {nil, errors.New("HTTP 502"), 4, "HTTP 502"},
		"issue's text unread": {unread("acme/app#4"), nil, 4, "the text of acme/app#4"},
		"epic's text unread":  {unread("acme/app#20"), nil, 2, "the text of acme/app#20"},
	} {
		t.Run(name, func(t *testing.T) {
			deps, _ := graphChecker(tc.graph, tc.buildErr, nil)
			_, err := dependencyReport(t, deps, tc.number)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming %q", err, tc.want)
			}
		})
	}

	// Another issue's unread text says nothing about this one.
	deps, _ := graphChecker(unread("acme/app#10"), nil, nil)
	if rep, err := dependencyReport(t, deps, 4); err != nil || rep.Eligible != 1 {
		t.Errorf("report = %+v, err = %v; want #4 eligible", rep, err)
	}
}

// An issue the placement read finds but the scan does not (a closed one) is NOT
// eligible, and does not fail the other issues' report.
func TestEligibilityReport_IssueTheScanDoesNotSee(t *testing.T) {
	deps, _ := graphChecker(dependencyGraph(), nil, nil)
	rep, err := dependencyReport(t, deps, 99, 4)
	if err != nil {
		t.Fatal(err)
	}
	if r := rep.Issues[0]; r.Eligible || len(r.SkipReasons) != 1 || r.SkipReasons[0].Code != "not-on-board" {
		t.Errorf("#99 = %+v, want NOT eligible with not-on-board", r)
	} else if d := r.SkipReasons[0].Detail; !strings.Contains(d, "closed") || strings.Contains(d, "archived") {
		t.Errorf("#99 detail = %q, want one naming a closed issue only", d)
	}
	if !rep.Issues[1].Eligible {
		t.Errorf("#4 = %+v, want eligible", rep.Issues[1])
	}
}

// An issue whose only board item is archived is off the board: NOT eligible,
// with one reason that names the archived item (#4532).
func TestEligibilityReport_ArchivedItem(t *testing.T) {
	f := &eligForge{levels: map[string]trust.Level{"maintainer": trust.LevelAdmin}}
	f.open = []gh.OpenIssue{{Number: 99, Author: "maintainer"}}
	board := readyBoard(map[int]gh.BoardPlacement{99: {Archived: true, Labels: []string{gh.LabelRefined}}})
	deps, _ := graphChecker(dependencyGraph(), nil, nil)
	rep, err := buildEligibilityReport(context.Background(), trust.NewGate(f, nil), f, board, deps, "acme", "app", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	r := rep.Issues[0]
	if r.Eligible || r.OnBoard || len(r.SkipReasons) != 1 || r.SkipReasons[0].Code != "not-on-board" {
		t.Fatalf("#99 = %+v, want NOT eligible, off the board, with one not-on-board reason", r)
	}
	if !strings.Contains(r.SkipReasons[0].Detail, "archived") {
		t.Errorf("detail %q does not name the archived item", r.SkipReasons[0].Detail)
	}
}

// A hold is reported beside the board reasons, and an off-board issue is not
// looked up in the graph, where it is absent (#4501).
func TestEligibilityReport_HoldsBesideBoardReasons(t *testing.T) {
	f := &eligForge{levels: map[string]trust.Level{"maintainer": trust.LevelAdmin}}
	f.open = []gh.OpenIssue{{Number: 1, Author: "maintainer"}, {Number: 99, Author: "maintainer"}}
	board := readyBoard(map[int]gh.BoardPlacement{
		1: {OnBoard: true, Status: "Ready", Labels: []string{"owner-action"}},
	})
	deps, _ := graphChecker(dependencyGraph(), nil, nil)
	rep, err := buildEligibilityReport(context.Background(), trust.NewGate(f, nil), f, board, deps, "acme", "app", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if r := rep.Issues[0].SkipReasons; len(r) != 2 || r[0].Code != "excluded-label" || r[1].Code != "blocked-by-open-dep" {
		t.Errorf("#1 reasons = %+v, want excluded-label then blocked-by-open-dep", r)
	}
	if r := rep.Issues[1].SkipReasons; len(r) == 0 || r[0].Code != "not-on-board" {
		t.Errorf("#99 reasons = %+v, want not-on-board", r)
	}
}

// A blocker whose state GitHub would not give holds the issue (fail closed).
func TestEligibilityReport_UnresolvedBlockerHolds(t *testing.T) {
	deps, _ := graphChecker(dependencyGraph(), nil, nil)
	rep, err := dependencyReport(t, deps, 3)
	if err != nil {
		t.Fatal(err)
	}
	if row := rep.Issues[0]; row.Eligible || len(row.SkipReasons) != 1 || row.SkipReasons[0].Code != "blocked-by-offboard-dep" {
		t.Errorf("row = %+v, want NOT eligible with blocked-by-offboard-dep", row)
	}
}

// The graph covers the scanned repositories with a board, and the reported one.
func TestWithTargetRepo(t *testing.T) {
	app := depgraph.RepoConfig{Owner: "acme", Name: "app", Project: 1}
	web := depgraph.RepoConfig{Owner: "acme", Name: "web", Project: 2}
	noBoard := depgraph.RepoConfig{Owner: "acme", Name: "docs"}
	if got := withTargetRepo([]depgraph.RepoConfig{app, noBoard}, web); len(got) != 2 || got[0] != app || got[1] != web {
		t.Errorf("missing target: %+v, want app and web", got)
	}
	if got := withTargetRepo([]depgraph.RepoConfig{noBoard}, noBoard); len(got) != 0 {
		t.Errorf("target without a board: %+v, want none", got)
	}
	docs := depgraph.RepoConfig{Owner: "acme", Name: "docs", Project: 3}
	if got := withTargetRepo([]depgraph.RepoConfig{noBoard}, docs); len(got) != 1 || got[0] != docs {
		t.Errorf("target detected without its board: %+v, want docs on board 3", got)
	}
	upper := depgraph.RepoConfig{Owner: "Acme", Name: "App", Project: 1}
	if got := withTargetRepo([]depgraph.RepoConfig{app}, upper); len(got) != 1 || got[0] != app {
		t.Errorf("present target: %+v, want app once", got)
	}
}
