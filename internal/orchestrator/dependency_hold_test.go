package orchestrator

import (
	"context"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/depgraph"
	"github.com/nightgauge/nightgauge/internal/forge"
)

// TestDependencyHold judges o/app#1 on each graph with the evaluator the CLI
// uses, and runs the dispatch scan on the same graph: the scan's rejection
// reason must be the evaluator's code (#4501).
func TestDependencyHold(t *testing.T) {
	t.Parallel()
	const repo = "o/app"
	id := func(n int) depgraph.NodeID { return depgraph.NodeID{Repo: repo, Number: n} }
	link := func(from, to int) depgraph.Edge {
		return depgraph.Edge{From: id(from), To: id(to), Type: "blockedBy", Source: depgraph.EdgeSourceGraphQL}
	}
	text := func(from, to int, line string) depgraph.Edge {
		return depgraph.Edge{From: id(from), To: id(to), Type: "bodyDeclared", Source: "depends_on", SourceLine: line}
	}
	issue := func() *depgraph.Node { return makeEpicTestNode(repo, 1, "OPEN", "Ready", nil, 0) }
	sub := func() *depgraph.Node { return makeEpicTestNode(repo, 1, "OPEN", "Ready", nil, 20) }
	epic := func(state string) *depgraph.Node {
		return makeEpicTestNode(repo, 20, state, "In progress", []string{"type:epic"}, 0)
	}
	blocker := func(state, status string, labels ...string) *depgraph.Node {
		return makeEpicTestNode(repo, 10, state, status, labels, 0)
	}

	for name, tc := range map[string]struct {
		nodes          []*depgraph.Node
		edges          []depgraph.Edge
		states         map[string]string
		validation     map[string]ValidationState
		disableCascade bool
		code           string // empty: not held
		detail         []string
		remedy         string
		notDetail      string
	}{
		"open link": {
			nodes: []*depgraph.Node{issue(), blocker("OPEN", "In progress")}, edges: []depgraph.Edge{link(1, 10)},
			code: SkipBlockedByOpenDep, detail: []string{"o/app#10", `board Status "In progress"`, "a blocked-by link"},
			remedy: "nightgauge issue remove-blocked-by 1 o/app#10 --repo o/app",
		},
		"the issue's own text": {
			nodes: []*depgraph.Node{issue(), blocker("OPEN", "")}, edges: []depgraph.Edge{text(1, 10, "Depends on: #10")},
			code: SkipBlockedByOpenDep, detail: []string{"o/app#10", "no board Status", "the issue's own text", `"Depends on: #10"`},
			remedy: "edit that line in o/app#1",
		},
		"the epic's text": {
			nodes: []*depgraph.Node{sub(), epic("OPEN"), blocker("OPEN", "Ready")}, edges: []depgraph.Edge{text(20, 10, "Depends on: #10")},
			code: SkipBlockedByEpicDep, detail: []string{"o/app#10", "its epic #20", `"Depends on: #10"`},
			remedy: "edit that line in o/app#20",
		},
		"the epic's link": {
			nodes: []*depgraph.Node{sub(), epic("OPEN"), blocker("OPEN", "Ready")}, edges: []depgraph.Edge{link(20, 10)},
			code: SkipBlockedByEpicDep, detail: []string{"its epic #20", "a blocked-by link"},
			remedy: "nightgauge issue remove-blocked-by 20 o/app#10 --repo o/app",
		},
		"the epic's off-board dependency": {
			nodes: []*depgraph.Node{sub(), epic("OPEN")}, edges: []depgraph.Edge{link(20, 10)},
			states: map[string]string{"o/app#10": "OPEN"},
			code:   SkipBlockedByOffboardEpicDep, detail: []string{"o/app#10", "its epic #20"}, notDetail: "board Status",
			remedy: "nightgauge issue remove-blocked-by 20 o/app#10 --repo o/app",
		},
		"off-board, state unresolved": {
			nodes: []*depgraph.Node{issue()}, edges: []depgraph.Edge{link(1, 10)},
			code: SkipBlockedByOffboardDep, detail: []string{"o/app#10", "failing closed"}, notDetail: "board Status",
			remedy: "run the command again",
		},
		"closed program blocker without its marker": {
			nodes: []*depgraph.Node{issue(), blocker("CLOSED", "Done", "program:x")}, edges: []depgraph.Edge{link(1, 10)},
			validation: map[string]ValidationState{"o/app#10": {Program: true}},
			code:       SkipBlockedByUnvalidatedDep, detail: []string{"o/app#10", "marker"}, notDetail: "board Status",
			remedy: "nightgauge hook post-merge --issue 10 --owner o --repo app",
		},
		"closed program blocker, marker unread": {
			nodes: []*depgraph.Node{issue(), blocker("CLOSED", "Done", "program:x")}, edges: []depgraph.Edge{link(1, 10)},
			code: SkipBlockedByUnvalidatedDep, detail: []string{"o/app#10", "could not be read"},
			remedy: "run the command again",
		},
		"closed program blocker with its marker": {
			nodes: []*depgraph.Node{issue(), blocker("CLOSED", "Done", "program:x")}, edges: []depgraph.Edge{link(1, 10)},
			validation: map[string]ValidationState{"o/app#10": {Program: true, Validated: true}},
		},
		"closed blocker": {
			nodes: []*depgraph.Node{issue(), blocker("CLOSED", "Done")}, edges: []depgraph.Edge{link(1, 10)},
		},
		"merged pull request": {
			nodes: []*depgraph.Node{issue()}, edges: []depgraph.Edge{text(1, 10, "Depends on: #10")},
			states: map[string]string{"o/app#10": forge.DepStatePRMerged},
		},
		"closed epic": {
			nodes: []*depgraph.Node{sub(), epic("CLOSED"), blocker("OPEN", "Ready")}, edges: []depgraph.Edge{link(20, 10)},
		},
		"cascade disabled": {
			nodes: []*depgraph.Node{sub(), epic("OPEN"), blocker("OPEN", "Ready")}, edges: []depgraph.Edge{link(20, 10)},
			disableCascade: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := buildTestGraph(tc.nodes, tc.edges)
			states := func(context.Context, []string) map[string]string { return tc.states }
			validation := func(context.Context, map[string][]string, []string) map[string]ValidationState { return tc.validation }

			hold, held := NewDependencyEvaluator(context.Background(), g, states, validation, tc.disableCascade).Hold("o/app#1")
			if held != (tc.code != "") || hold.Code != tc.code {
				t.Fatalf("hold = %+v (held %v), want code %q", hold, held, tc.code)
			}
			if held {
				reason := hold.SkipReason()
				for _, want := range tc.detail {
					if !strings.Contains(reason.Detail, want) {
						t.Errorf("detail %q does not contain %q", reason.Detail, want)
					}
				}
				if tc.notDetail != "" && strings.Contains(reason.Detail, tc.notDetail) {
					t.Errorf("detail %q contains %q", reason.Detail, tc.notDetail)
				}
				if tc.remedy == "" || !strings.Contains(reason.Remedy, tc.remedy) {
					t.Errorf("remedy %q does not contain %q", reason.Remedy, tc.remedy)
				}
			}

			as := &AutonomousScheduler{
				trustGateOverride:   allWritersGate(),
				config:              AutonomousConfig{MaxConcurrent: 5, DisableEpicBlockedByCascade: tc.disableCascade},
				repos:               []depgraph.RepoConfig{{Owner: "o", Name: "app", Project: 1}},
				state:               &AutonomousState{},
				resolveDepStatesFn:  states,
				resolveValidationFn: validation,
			}
			candidates := as.prioritize(context.Background(), g)
			if got := isCandidate(candidates, repo, 1); got == held {
				t.Errorf("scan candidate = %v but evaluator held = %v (rejections %v)", got, held, as.state.LastRejectionReasons)
			}
			if held && as.state.LastRejectionReasons[tc.code] != 1 {
				t.Errorf("scan rejections = %v, want %s once", as.state.LastRejectionReasons, tc.code)
			}
		})
	}
}

// An unread epic text matters only while the epic gates its sub-issues.
func TestDependencyEvaluator_UnreadBody(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		epicState      string
		disableCascade bool
		want           bool
	}{
		"open epic":        {"OPEN", false, true},
		"closed epic":      {"CLOSED", false, false},
		"cascade disabled": {"OPEN", true, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := buildTestGraph([]*depgraph.Node{
				makeEpicTestNode("o/app", 1, "OPEN", "Ready", nil, 20),
				makeEpicTestNode("o/app", 20, tc.epicState, "Ready", []string{"type:epic"}, 0),
			}, nil)
			g.UnreadBodies = []string{"o/app#20"}
			key, got := NewDependencyEvaluator(context.Background(), g, nil, nil, tc.disableCascade).UnreadBody("o/app#1")
			if got != tc.want || (got && key != "o/app#20") {
				t.Errorf("UnreadBody = %q, %v; want %v", key, got, tc.want)
			}
		})
	}
}

// A dependency once seen validated is not read again, so a later failed read
// does not hold its dependents.
func TestPrioritize_ValidatedDependencyIsCached(t *testing.T) {
	t.Parallel()
	const repo = "o/app"
	edge := func(from, to int) depgraph.Edge {
		return depgraph.Edge{From: depgraph.NodeID{Repo: repo, Number: from}, To: depgraph.NodeID{Repo: repo, Number: to}, Type: "blockedBy"}
	}
	// 10 is on the board; 11 is not.
	g := buildTestGraph([]*depgraph.Node{
		makeEpicTestNode(repo, 1, "OPEN", "Ready", nil, 0),
		makeEpicTestNode(repo, 2, "OPEN", "Ready", nil, 0),
		makeEpicTestNode(repo, 10, "CLOSED", "Done", []string{"program:x"}, 0),
	}, []depgraph.Edge{edge(1, 10), edge(2, 11)})
	reads := 0
	as := &AutonomousScheduler{
		trustGateOverride:  allWritersGate(),
		config:             AutonomousConfig{MaxConcurrent: 5},
		repos:              []depgraph.RepoConfig{{Owner: "o", Name: "app", Project: 1}},
		state:              &AutonomousState{},
		resolveDepStatesFn: func(context.Context, []string) map[string]string { return map[string]string{"o/app#11": "CLOSED"} },
		resolveValidationFn: func(context.Context, map[string][]string, []string) map[string]ValidationState {
			reads++
			if reads > 1 {
				return nil
			}
			ok := ValidationState{Program: true, Validated: true}
			return map[string]ValidationState{"o/app#10": ok, "o/app#11": ok}
		},
	}
	for pass := 1; pass <= 2; pass++ {
		c := as.prioritize(context.Background(), g)
		if !isCandidate(c, repo, 1) || !isCandidate(c, repo, 2) {
			t.Errorf("pass %d: candidates = %+v, want #1 and #2", pass, c)
		}
	}
	if reads != 1 {
		t.Errorf("validation reads = %d, want 1", reads)
	}
}

// With a scope, only the named issue's and its epic's dependencies are looked
// up, and the verdict is the unscoped one.
func TestDependencyEvaluator_ScopeLimitsLookups(t *testing.T) {
	t.Parallel()
	edge := func(from, to int) depgraph.Edge {
		return depgraph.Edge{From: depgraph.NodeID{Repo: "o/app", Number: from}, To: depgraph.NodeID{Repo: "o/app", Number: to}, Type: "blockedBy"}
	}
	g := buildTestGraph([]*depgraph.Node{
		makeEpicTestNode("o/app", 1, "OPEN", "Ready", nil, 20),
		makeEpicTestNode("o/app", 2, "OPEN", "Ready", nil, 0),
		makeEpicTestNode("o/app", 20, "OPEN", "Ready", []string{"type:epic"}, 0),
	}, []depgraph.Edge{edge(1, 10), edge(20, 11), edge(2, 12)})
	var asked, validated []string
	e := NewDependencyEvaluator(context.Background(), g,
		func(_ context.Context, keys []string) map[string]string {
			asked = keys
			return map[string]string{"o/app#10": "CLOSED", "o/app#11": "OPEN"}
		},
		func(_ context.Context, _ map[string][]string, unknown []string) map[string]ValidationState {
			validated = unknown
			return map[string]ValidationState{"o/app#10": {}}
		}, false, "o/app#1")
	if got := strings.Join(asked, " "); got != "o/app#10 o/app#11" {
		t.Errorf("states asked = %q, want o/app#10 o/app#11", got)
	}
	if got := strings.Join(validated, " "); got != "o/app#10" {
		t.Errorf("validation asked = %q, want o/app#10", got)
	}
	if h, held := e.Hold("o/app#1"); !held || h.Code != SkipBlockedByOffboardEpicDep || h.Blocker != "o/app#11" {
		t.Errorf("hold = %+v, %v; want o/app#11 through the epic", h, held)
	}
	if _, held := e.Hold("o/app#2"); !held {
		t.Error("an issue outside the scope must fail closed")
	}
}
