package orchestrator

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/depgraph"
	"github.com/nightgauge/nightgauge/internal/forge"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

// #3081: a hold the scheduler places at pickup is never silent. A deferral
// with no open card raises one; a finding whose native blockedBy edges have
// all closed no longer defers; a Ready issue held only by a dependency closed
// without the validation marker raises a card naming it.

func openCardsByKey(t *testing.T, store *attention.Store, key string) []attention.DecisionRequest {
	t.Helper()
	reqs, err := store.List(attention.ListFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var out []attention.DecisionRequest
	for _, r := range reqs {
		if r.IdempotencyKey == key && !r.Lifecycle.State.IsTerminal() {
			out = append(out, r)
		}
	}
	return out
}

func nativeEdge(fromRepo string, from int, toRepo string, to int) depgraph.Edge {
	return depgraph.Edge{
		From: depgraph.NodeID{Repo: fromRepo, Number: from},
		To:   depgraph.NodeID{Repo: toRepo, Number: to},
		Type: "blockedBy", Source: "graphql", Resolvable: true,
	}
}

func TestBlockedFindingDeferral_RaisesCardWhenNoneIsOpen(t *testing.T) {
	t.Parallel()

	root := layouttest.Repo(t)
	store := newAttentionStore(root)
	as := &AutonomousScheduler{config: AutonomousConfig{}, state: &AutonomousState{},
		workspaceRoot: root, attention: store}
	writeBlockedFindingFile(t, root, 1255, validFinding1255)
	g := blockedFindingGraph()
	key := blockedFindingCardKey("O/app", 1255)

	as.prioritize(context.Background(), g)
	cards := openCardsByKey(t, store, key)
	if len(cards) != 1 {
		t.Fatalf("deferral raised %d open cards; want 1", len(cards))
	}
	if cards[0].FindOption("cleared") == nil || cards[0].FindOption("cleared").Verb != attention.VerbBlockedFindingClear {
		t.Fatalf("card does not offer Blocker resolved: %+v", cards[0].Options)
	}

	// Another deferral with the card open adds nothing.
	as.prioritize(context.Background(), g)
	if n := len(openCardsByKey(t, store, key)); n != 1 {
		t.Fatalf("second deferral left %d open cards; want 1", n)
	}

	// The operator dismisses it while the finding still holds: the next
	// deferral raises a card again instead of deferring silently.
	if _, err := store.Resolve(context.Background(), cards[0].ID, "leave", "test", "", "", nil); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if n := len(openCardsByKey(t, store, key)); n != 0 {
		t.Fatalf("precondition: %d open cards after resolve", n)
	}
	as.prioritize(context.Background(), g)
	if n := len(openCardsByKey(t, store, key)); n != 1 {
		t.Fatalf("deferral after the card was resolved left %d open cards; want 1", n)
	}
}

func TestBlockedFinding_ClearedWhenEveryNativeBlockerIsClosed(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		blockers    map[int]string // blocker number -> state
		wantCleared bool
	}{
		{"all closed", map[int]string{10: "CLOSED", 11: "CLOSED"}, true},
		{"one still open", map[int]string{10: "CLOSED", 11: "OPEN"}, false},
		{"no native edge", map[int]string{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := layouttest.Repo(t)
			store := newAttentionStore(root)
			as := &AutonomousScheduler{config: AutonomousConfig{}, workspaceRoot: root, attention: store,
				state: &AutonomousState{Failed: []FailedItem{{
					Repo: "O/app", Number: 1255, Kind: TerminalKindNotPipelineActionable, AttemptCount: 1,
				}}}}
			g := blockedFindingGraph()
			for n, st := range tc.blockers {
				g.Nodes[depgraph.NodeID{Repo: "O/app", Number: n}.String()] =
					&depgraph.Node{Repo: "O/app", Number: n, State: st, BoardStatus: "Done"}
				g.Edges = append(g.Edges, nativeEdge("O/app", 1255, "O/app", n))
			}
			path := writeBlockedFindingFile(t, root, 1255, validFinding1255)
			as.raiseBlockedFindingCard("O/app", 1255, blockedFindingRecord{}, nil)

			got := isCandidate(as.prioritize(context.Background(), g), "O/app", 1255)
			_, statErr := os.Stat(path)
			cleared := os.IsNotExist(statErr)
			if cleared != tc.wantCleared || got != tc.wantCleared {
				t.Fatalf("finding cleared=%v candidate=%v; want both %v", cleared, got, tc.wantCleared)
			}
			open := len(openCardsByKey(t, store, blockedFindingCardKey("O/app", 1255)))
			if tc.wantCleared && open != 0 {
				t.Fatalf("auto-clear left the Blocker resolved card open")
			}
			if !tc.wantCleared && open != 1 {
				t.Fatalf("a finding still deferring has %d open cards; want 1", open)
			}
		})
	}
}

// unvalidatedHold is a scheduler whose graph has the Ready issue o/app#20 held
// only by the closed dependency o/app#21, with a settable clock and marker.
type unvalidatedHold struct {
	as        *AutonomousScheduler
	store     *attention.Store
	graph     *depgraph.Graph
	now       time.Time
	validated bool
	// unreadable makes the marker read fail: the resolver omits every key.
	unreadable bool
}

func newUnvalidatedHold(t *testing.T) *unvalidatedHold {
	t.Helper()
	root := layouttest.Repo(t)
	h := &unvalidatedHold{
		store: newAttentionStore(root),
		now:   time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC),
		graph: &depgraph.Graph{
			Nodes: map[string]*depgraph.Node{
				"o/app#20": {Repo: "o/app", Number: 20, State: "OPEN", BoardStatus: "Ready"},
				"o/app#21": {Repo: "o/app", Number: 21, State: "CLOSED", BoardStatus: "Done",
					Labels: []string{"program:alpha"}},
			},
			Edges: []depgraph.Edge{nativeEdge("o/app", 20, "o/app", 21)},
		},
	}
	h.as = h.newScheduler(root)
	return h
}

// newScheduler returns a scheduler with no memory of earlier passes, on the
// same store: what a daemon restart leaves.
func (h *unvalidatedHold) newScheduler(root string) *AutonomousScheduler {
	return &AutonomousScheduler{config: AutonomousConfig{}, state: &AutonomousState{},
		workspaceRoot: root, attention: h.store,
		attentionNow: func() time.Time { return h.now },
		resolveValidationFn: func(_ context.Context, known map[string][]string, _ []string) map[string]ValidationState {
			out := map[string]ValidationState{}
			if h.unreadable {
				return out
			}
			for k := range known {
				out[k] = ValidationState{Program: true, Validated: h.validated}
			}
			return out
		}}
}

// pass runs one scheduler pass and checks whether o/app#20 is a dispatch
// candidate and how many cards are open for o/app#21.
func (h *unvalidatedHold) pass(t *testing.T, step string, wantCandidate bool, wantCards int) []attention.DecisionRequest {
	t.Helper()
	if got := isCandidate(h.as.prioritize(context.Background(), h.graph), "o/app", 20); got != wantCandidate {
		t.Fatalf("%s: candidate=%v; want %v", step, got, wantCandidate)
	}
	cards := openCardsByKey(t, h.store, keyUnvalidatedDependency("o/app#21"))
	if len(cards) != wantCards {
		t.Fatalf("%s: %d open cards; want %d", step, len(cards), wantCards)
	}
	return cards
}

func TestUnvalidatedDependency_RaisesCardNamingTheDependency(t *testing.T) {
	t.Parallel()

	h := newUnvalidatedHold(t)
	h.pass(t, "first pass", false, 0)
	h.now = h.now.Add(PostMergeRerunBudget - time.Second)
	h.pass(t, "just under the budget", false, 0)
	h.now = h.now.Add(time.Second)
	c := h.pass(t, "at the budget", false, 1)[0]
	if c.Context.Repo != "o/app" || c.Context.Issue != 21 {
		t.Fatalf("card does not name the dependency: %+v", c.Context)
	}
	if opt := c.FindOption("rerun-post-merge"); opt == nil || opt.Verb != attention.VerbIssueRerunPostMerge {
		t.Fatalf("card does not offer the post-merge hook: %+v", c.Options)
	}

	// Once the marker exists the hold clears and the card retracts.
	h.validated = true
	h.pass(t, "marker written", true, 0)
}

func TestUnvalidatedDependency_NoCardWhenTheMarkerArrivesInTime(t *testing.T) {
	t.Parallel()

	h := newUnvalidatedHold(t)
	h.pass(t, "first pass", false, 0)
	h.now = h.now.Add(PostMergeRerunBudget / 2)
	h.pass(t, "hook still waiting", false, 0)
	h.validated = true
	h.now = h.now.Add(PostMergeRerunBudget)
	h.pass(t, "marker written", true, 0)
	// IncludeTerminal also finds a card that was raised and then retracted.
	all, err := h.store.List(attention.ListFilter{IncludeTerminal: true})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, r := range all {
		if r.Producer == ProducerUnvalidatedDependency {
			t.Fatalf("a card was raised for a marker that arrived in time: %+v", r)
		}
	}
}

func TestUnvalidatedDependency_OpenCardSurvivesARestart(t *testing.T) {
	t.Parallel()

	h := newUnvalidatedHold(t)
	h.pass(t, "first pass", false, 0)
	h.now = h.now.Add(PostMergeRerunBudget)
	before := h.pass(t, "at the budget", false, 1)[0]

	h.as = h.newScheduler(h.as.workspaceRoot)
	after := h.pass(t, "first pass after a restart", false, 1)[0]
	if after.ID != before.ID {
		t.Fatalf("the open card was replaced: %s, then %s", before.ID, after.ID)
	}
	h.validated = true
	h.pass(t, "marker written during the new wait", true, 0)
}

func TestUnvalidatedDependency_WaitIsForgottenWhenTheHoldEnds(t *testing.T) {
	t.Parallel()

	h := newUnvalidatedHold(t)
	h.pass(t, "first pass", false, 0)

	dependent := h.graph.Nodes["o/app#20"]
	dependent.BoardStatus = "Backlog"
	h.now = h.now.Add(PostMergeRerunBudget - time.Minute)
	h.pass(t, "dependent left Ready", false, 0)

	dependent.BoardStatus = "Ready"
	h.now = h.now.Add(time.Minute)
	h.pass(t, "dependent back in Ready", false, 0)
	h.now = h.now.Add(PostMergeRerunBudget - time.Second)
	h.pass(t, "just under a full budget after its return", false, 0)
	h.now = h.now.Add(time.Second)
	h.pass(t, "a full budget after its return", false, 1)
}

func TestUnvalidatedDependency_FailedMarkerReadKeepsTheWaitAndTheCard(t *testing.T) {
	t.Parallel()

	h := newUnvalidatedHold(t)
	h.pass(t, "first pass", false, 0)
	h.unreadable = true
	h.now = h.now.Add(PostMergeRerunBudget)
	h.pass(t, "unreadable at the budget", false, 0)
	h.unreadable = false
	h.pass(t, "readable again", false, 1)
	h.unreadable = true
	h.pass(t, "unreadable with the card open", false, 1)
	h.unreadable, h.validated = false, true
	h.pass(t, "marker written", true, 0)
}

func TestUnvalidatedDependency_OpenCardSurvivesARestartWithAFailedMarkerRead(t *testing.T) {
	t.Parallel()

	h := newUnvalidatedHold(t)
	h.pass(t, "first pass", false, 0)
	h.now = h.now.Add(PostMergeRerunBudget)
	h.pass(t, "at the budget", false, 1)

	h.as = h.newScheduler(h.as.workspaceRoot)
	h.unreadable = true
	h.pass(t, "unreadable first pass after a restart", false, 1)
	h.unreadable, h.validated = false, true
	h.pass(t, "marker written", true, 0)
}

func TestUnvalidatedDependency_FailedStateReadOfAnOffBoardDependency(t *testing.T) {
	t.Parallel()

	h := newUnvalidatedHold(t)
	delete(h.graph.Nodes, "o/app#21")
	state := "CLOSED"
	h.as.resolveDepStatesFn = func(_ context.Context, keys []string) map[string]string {
		out := map[string]string{}
		for _, k := range keys {
			if state != "" {
				out[k] = state
			}
		}
		return out
	}
	h.as.resolveValidationFn = func(_ context.Context, _ map[string][]string, unknown []string) map[string]ValidationState {
		out := map[string]ValidationState{}
		for _, k := range unknown {
			out[k] = ValidationState{Program: true, Validated: h.validated}
		}
		return out
	}
	h.pass(t, "first pass", false, 0)
	state = ""
	h.now = h.now.Add(PostMergeRerunBudget)
	h.pass(t, "state unreadable at the budget", false, 0)
	state = "CLOSED"
	h.pass(t, "readable again", false, 1)
	state = ""
	h.pass(t, "state unreadable with the card open", false, 1)
	state = "OPEN"
	h.pass(t, "dependency reopened", false, 0)
	state, h.validated = "CLOSED", true
	h.pass(t, "marker written", true, 0)
}

// A satisfied off-board sibling whose state or marker cannot be read for a pass
// leaves #21's wait and card alone, and does not start a wait.
func TestUnvalidatedDependency_FailedReadOfASiblingDependency(t *testing.T) {
	t.Parallel()

	for _, unread := range []string{"state", "marker"} {
		t.Run(unread, func(t *testing.T) {
			t.Parallel()
			h := newUnvalidatedHold(t)
			h.graph.Edges = append(h.graph.Edges, nativeEdge("o/app", 20, "o/app", 50))
			failing, siblingState := true, "CLOSED"
			h.as.resolveDepStatesFn = func(context.Context, []string) map[string]string {
				if failing && unread == "state" {
					return nil
				}
				return map[string]string{"o/app#50": siblingState}
			}
			h.as.resolveValidationFn = func(context.Context, map[string][]string, []string) map[string]ValidationState {
				out := map[string]ValidationState{"o/app#21": {Program: true, Validated: h.validated}}
				if !failing {
					out["o/app#50"] = ValidationState{}
				}
				return out
			}
			h.pass(t, "sibling unread before any wait", false, 0)
			failing = false
			h.now = h.now.Add(PostMergeRerunBudget)
			h.pass(t, "first conclusive pass", false, 0)
			failing = true
			h.now = h.now.Add(PostMergeRerunBudget)
			h.pass(t, "sibling unread at the budget", false, 0)
			failing = false
			h.pass(t, "sibling readable again", false, 1)
			failing = true
			h.pass(t, "sibling unread with the card open", false, 1)
			// A state that was read as blocking is not a failed read: #21 is no
			// longer the only hold.
			failing, siblingState = false, forge.DepStatePROpen
			h.pass(t, "sibling is an open pull request", false, 0)
			siblingState = "CLOSED"
			failing, h.validated = false, true
			h.pass(t, "marker written", true, 0)
		})
	}
}

func TestUnvalidatedDependency_EachDependencyWaitsOnItsOwn(t *testing.T) {
	t.Parallel()

	h := newUnvalidatedHold(t)
	h.pass(t, "first pass", false, 0)

	// Halfway through, a second dependent joins #21's hold, and #31 starts to
	// hold #30.
	h.now = h.now.Add(PostMergeRerunBudget / 2)
	h.graph.Nodes["o/app#22"] = &depgraph.Node{Repo: "o/app", Number: 22, State: "OPEN", BoardStatus: "Ready"}
	h.graph.Nodes["o/app#30"] = &depgraph.Node{Repo: "o/app", Number: 30, State: "OPEN", BoardStatus: "Ready"}
	h.graph.Nodes["o/app#31"] = &depgraph.Node{Repo: "o/app", Number: 31, State: "CLOSED", BoardStatus: "Done",
		Labels: []string{"program:alpha"}}
	h.graph.Edges = append(h.graph.Edges,
		nativeEdge("o/app", 22, "o/app", 21), nativeEdge("o/app", 30, "o/app", 31))
	h.pass(t, "halfway", false, 0)

	other := keyUnvalidatedDependency("o/app#31")
	h.now = h.now.Add(PostMergeRerunBudget - PostMergeRerunBudget/2)
	h.pass(t, "#21 at its budget", false, 1)
	if n := len(openCardsByKey(t, h.store, other)); n != 0 {
		t.Fatalf("#31 raised %d cards halfway through its own wait; want 0", n)
	}
	h.now = h.now.Add(PostMergeRerunBudget / 2)
	h.pass(t, "#31 at its budget", false, 1)
	if n := len(openCardsByKey(t, h.store, other)); n != 1 {
		t.Fatalf("#31 has %d open cards after its own wait; want 1", n)
	}
}

func TestUnvalidatedDependency_NoCardWhenAnotherDependencyAlsoHolds(t *testing.T) {
	t.Parallel()

	deps := []string{"o/app#21", "o/app#22"}
	g := &depgraph.Graph{Nodes: map[string]*depgraph.Node{
		"o/app#21": {Repo: "o/app", Number: 21, State: "CLOSED", Labels: []string{"program:alpha"}},
		"o/app#22": {Repo: "o/app", Number: 22, State: "OPEN", BoardStatus: "In progress"},
	}}
	validation := map[string]ValidationState{"o/app#21": {Program: true}}
	if held, _ := unvalidatedOnlyHolds(deps, g, nil, validation, nil); held != nil {
		t.Fatalf("an issue also held by an open dependency got unvalidated-only holds %v", held)
	}
	if held, _ := unvalidatedOnlyHolds(deps[:1], g, nil, validation, nil); len(held) != 1 {
		t.Fatalf("held only by the unvalidated dependency: got %v", held)
	}
}
