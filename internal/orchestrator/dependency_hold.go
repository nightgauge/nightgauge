package orchestrator

import (
	"context"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"

	"github.com/nightgauge/nightgauge/internal/depgraph"
	"github.com/nightgauge/nightgauge/internal/forge"
	"github.com/nightgauge/nightgauge/internal/workorder"
)

// Dependency holds (#4501).
//
// The dispatch scan decides whether an open dependency holds an issue, its own
// or its parent epic's. `nightgauge autonomous eligibility` answers the same
// question for an operator, so both ask one DependencyEvaluator and cannot
// disagree about a rule.

// Dependency hold codes: the scheduler's rejection reasons, reported by the
// CLI as skip codes.
const (
	SkipBlockedByOpenDep         = "blocked-by-open-dep"
	SkipBlockedByOffboardDep     = "blocked-by-offboard-dep"
	SkipBlockedByUnvalidatedDep  = "blocked-by-unvalidated-dep"
	SkipBlockedByEpicDep         = "blocked-by-epic-dep"
	SkipBlockedByOffboardEpicDep = "blocked-by-offboard-epic-dep"
)

// edgeBlockedByLink is describeEdgeSource's label for a GitHub blockedBy
// relation; every other label is a line of issue text.
const edgeBlockedByLink = "blockedBy"

// DependencyHold is the first dependency holding an issue back.
type DependencyHold struct {
	Code string
	// Holder is the node key of the issue that declares the dependency: the
	// held issue itself, or its parent epic.
	Holder string
	// Blocker is the node key of the dependency.
	Blocker string
	// Status is an on-board open blocker's board status, or a description of
	// why any other blocker holds.
	Status string
	// Edge is describeEdgeSource's provenance label, which quotes the line of
	// text for a dependency read from text.
	Edge string
	// EpicRef names the parent epic; empty for a direct hold.
	EpicRef string
	// OffBoard and Unvalidated qualify the blocker (see depBlockResult).
	OffBoard    bool
	Unvalidated bool
	// Unread is true when the blocker holds only because its state or its
	// validation standing could not be read (depUnread).
	Unread bool
}

// DependencyStateResolver resolves the state of dependencies on no board read,
// as ResolveIssueStatesByKey does.
type DependencyStateResolver func(ctx context.Context, keys []string) map[string]string

// DependencyValidationResolver resolves the validation standing of closed
// dependencies, as ResolveValidationByKey does.
type DependencyValidationResolver func(ctx context.Context, known map[string][]string, unknown []string) map[string]ValidationState

// DependencyEvaluator holds one pass's view of the graph's dependencies: the
// raw edges, and the state and validation standing of every dependency the
// graph alone cannot decide, each resolved once. It is not safe for concurrent
// use.
type DependencyEvaluator struct {
	graph          *depgraph.Graph
	adj            map[string][]string
	resolved       map[string]string
	validation     map[string]ValidationState
	disableCascade bool
	ownSubsLogged  map[string]bool
}

// NewDependencyEvaluator resolves what the graph cannot decide and returns the
// evaluator. A nil resolver, or a key a resolver leaves out, fails closed.
// disableEpicCascade is autonomous.disable_epic_blockedby_cascade.
//
// scope limits the lookups to the dependencies of the named node keys and of
// their gating epics; empty means the whole graph. Hold on a node outside it
// fails closed on any dependency that needed a lookup.
func NewDependencyEvaluator(ctx context.Context, g *depgraph.Graph, states DependencyStateResolver, validation DependencyValidationResolver, disableEpicCascade bool, scope ...string) *DependencyEvaluator {
	// Raw (i.e. NOT g.Adjacency()) so dangling dependency edges — pointing at
	// an issue with no node in the graph, because the graph only creates nodes
	// from project-board items — are still visible here instead of silently
	// vanishing. g.Adjacency() drops those edges entirely, which is correct
	// for topology (an absent node can't be topologically ordered) but was
	// exactly how an off-board blocker went unnoticed and let a blocked issue
	// dispatch (#306).
	e := &DependencyEvaluator{
		graph:          g,
		adj:            rawAdjacency(g),
		disableCascade: disableEpicCascade,
		ownSubsLogged:  map[string]bool{},
	}
	lookups := e.adj
	if len(scope) > 0 {
		lookups = map[string][]string{}
		for _, key := range scope {
			for _, k := range e.declaringKeys(key) {
				lookups[k] = e.adj[k]
			}
		}
	}
	e.resolved = resolveOffBoardDeps(ctx, g, lookups, states)
	e.validation = resolveClosedDepValidation(ctx, g, lookups, e.resolved, validation)
	return e
}

// declaringKeys returns the issues whose dependencies can hold the node at
// key: the node itself and its gating epic.
func (e *DependencyEvaluator) declaringKeys(key string) []string {
	keys := []string{key}
	if node, ok := e.graph.Nodes[key]; ok {
		if epicID, gated := e.gatingEpic(node); gated {
			keys = append(keys, e.graph.NodeKey(epicID))
		}
	}
	return keys
}

// resolveOffBoardDeps batch-resolves the GitHub state of every dangling
// dependency key in adj, ONCE per pass: N candidates that share one off-board
// blocker cost a single lookup. The result is never held across passes, since
// blocker state can change between scans.
func resolveOffBoardDeps(ctx context.Context, g *depgraph.Graph, adj map[string][]string, resolve DependencyStateResolver) map[string]string {
	dangling := map[string]bool{}
	for _, targets := range adj {
		for _, t := range targets {
			if _, ok := g.Nodes[t]; !ok {
				dangling[t] = true
			}
		}
	}
	resolved := map[string]string{}
	if len(dangling) == 0 {
		return resolved
	}
	keys := make([]string, 0, len(dangling))
	for k := range dangling {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if resolve == nil {
		log.Printf("autonomous: WARNING no issue-state resolver wired — %d off-board dependency key(s) will fail closed (treated as blocked): %v",
			len(keys), keys)
		return resolved
	}
	if r := resolve(ctx, keys); r != nil {
		resolved = r
	}
	log.Printf("autonomous: resolved %d/%d off-board dependency key(s) not on any project board: %v",
		countConfirmedDeps(resolved), len(keys), keys)
	return resolved
}

// resolveClosedDepValidation resolves the post-merge validation standing
// (#2574) of every dependency in adj that is CLOSED and could be a program
// member: an on-board node with a `program:` label, or an off-board dep
// resolved CLOSED, whose labels are unknown.
func resolveClosedDepValidation(ctx context.Context, g *depgraph.Graph, adj map[string][]string, resolved map[string]string, resolve DependencyValidationResolver) map[string]ValidationState {
	known := map[string][]string{}
	var unknown []string
	seen := map[string]bool{}
	for _, targets := range adj {
		for _, t := range targets {
			if seen[t] {
				continue
			}
			seen[t] = true
			if node, ok := g.Nodes[t]; ok {
				if !strings.EqualFold(node.State, forge.DepStateOpen) && workorder.IsProgramMember(node.Labels) {
					known[t] = node.Labels
				}
				continue
			}
			if strings.EqualFold(resolved[t], forge.DepStateClosed) {
				unknown = append(unknown, t)
			}
		}
	}
	if resolve == nil || len(known)+len(unknown) == 0 {
		return map[string]ValidationState{}
	}
	sort.Strings(unknown)
	return resolve(ctx, known, unknown)
}

// gatingEpic returns the parent epic whose dependencies cascade to node: an
// OPEN epic in the graph, keyed in its own repository (Node.EpicID), never by
// number in the sub-issue's (#2350). ok is false with the cascade disabled.
func (e *DependencyEvaluator) gatingEpic(node *depgraph.Node) (depgraph.NodeID, bool) {
	epicID, isSub := node.EpicID()
	if e.disableCascade || !isSub {
		return depgraph.NodeID{}, false
	}
	epic, ok := e.graph.Nodes[e.graph.NodeKey(epicID)]
	return epicID, ok && strings.EqualFold(epic.State, forge.DepStateOpen)
}

// Hold returns the dependency holding the node at key back, or false when none
// does. The node's own dependencies are judged first (evaluateDeps), then its
// open parent epic's: that cascade prevents out-of-order execution when epics
// are wired with blockedBy dependencies but their sub-issues have none.
func (e *DependencyEvaluator) Hold(key string) (DependencyHold, bool) {
	node, ok := e.graph.Nodes[key]
	if !ok {
		return DependencyHold{}, false
	}
	if res := evaluateDeps(e.adj[key], e.graph, e.resolved, e.validation); res.blocked {
		code := SkipBlockedByOpenDep
		if res.unvalidated {
			code = SkipBlockedByUnvalidatedDep
		} else if res.offBoard {
			code = SkipBlockedByOffboardDep
		}
		return e.newHold(code, key, "", res), true
	}

	epicID, gated := e.gatingEpic(node)
	if !gated {
		return DependencyHold{}, false
	}
	epicKey := e.graph.NodeKey(epicID)
	gating, ownSubs := epicCascadeDeps(e.graph, e.adj, epicKey)
	if len(ownSubs) > 0 && !e.ownSubsLogged[epicKey] {
		e.ownSubsLogged[epicKey] = true
		log.Printf("autonomous: ignoring epic %s's edges to its own sub-issues %v in the cascade — an epic blocked by its child is a data defect, not a gate (#1937)",
			epicKey, ownSubs)
	}
	res := evaluateDeps(gating, e.graph, e.resolved, e.validation)
	if !res.blocked {
		return DependencyHold{}, false
	}
	code := SkipBlockedByEpicDep
	if res.offBoard {
		code = SkipBlockedByOffboardEpicDep
	}
	return e.newHold(code, epicKey, epicRefFor(node, epicID), res), true
}

func (e *DependencyEvaluator) newHold(code, holder, epicRef string, res depBlockResult) DependencyHold {
	return DependencyHold{
		Code:        code,
		Holder:      holder,
		Blocker:     res.blocker,
		Status:      res.status,
		Edge:        describeEdgeSource(e.graph, holder, res.blocker),
		EpicRef:     epicRef,
		OffBoard:    res.offBoard,
		Unvalidated: res.unvalidated,
		Unread:      depUnread(res.blocker, e.graph, e.resolved, e.validation),
	}
}

// UnreadBody returns the issue whose text decides the node's dependencies but
// was not read — the node itself or its gating epic — so a caller can refuse
// to call the node unheld.
func (e *DependencyEvaluator) UnreadBody(key string) (string, bool) {
	for _, k := range e.declaringKeys(key) {
		if slices.Contains(e.graph.UnreadBodies, k) {
			return k, true
		}
	}
	return "", false
}

// logHold writes the scan's log line for the hold on key.
func (h DependencyHold) logHold(key string) {
	switch h.Code {
	case SkipBlockedByUnvalidatedDep:
		log.Printf("autonomous: blocked %s by dep %s (%s, edge=%s)", key, h.Blocker, h.Status, h.Edge)
	case SkipBlockedByOffboardDep:
		log.Printf("autonomous: blocked %s by off-board dep %s (%s, edge=%s) — this blocker is not on any project board; fix board hygiene (add it to a board, or correct/remove the blockedBy edge)",
			key, h.Blocker, h.Status, h.Edge)
	case SkipBlockedByEpicDep, SkipBlockedByOffboardEpicDep:
		via := "(via epic " + h.EpicRef + ") "
		if h.OffBoard {
			via = "(via epic " + h.EpicRef + ", off-board) "
		}
		log.Printf("autonomous: blocked %s by epic dep %s (status=%q, edge=%s)", key, h.Blocker, via+h.Status, h.Edge)
	default:
		log.Printf("autonomous: blocked %s by open dep %s (status=%q, edge=%s)", key, h.Blocker, h.Status, h.Edge)
	}
}

// SkipReason renders the hold for a CLI: the blocker, where the dependency is
// declared, and what clears it.
func (h DependencyHold) SkipReason() SkipReason {
	status := h.Status
	if !h.OffBoard && !h.Unvalidated {
		// evaluateDeps reports a plain open blocker as its bare board status.
		status = "open, with no board Status"
		if h.Status != "" {
			status = fmt.Sprintf("open, board Status %q", h.Status)
		}
	}

	link := h.Edge == edgeBlockedByLink
	var source string
	switch {
	case h.EpicRef != "" && link:
		source = fmt.Sprintf("its epic %s, through a blocked-by link", h.EpicRef)
	case h.EpicRef != "":
		source = fmt.Sprintf("its epic %s, in the epic's text (%s)", h.EpicRef, h.Edge)
	case link:
		source = "a blocked-by link"
	default:
		source = fmt.Sprintf("the issue's own text (%s)", h.Edge)
	}
	return SkipReason{
		Code:   h.Code,
		Detail: fmt.Sprintf("held by %s (%s); the dependency comes from %s", h.Blocker, status, source),
		Remedy: h.remedy(link),
	}
}

func (h DependencyHold) remedy(link bool) string {
	if h.Unread {
		return fmt.Sprintf("run the command again; GitHub did not return what it needs about %s", h.Blocker)
	}
	if h.Unvalidated {
		if repo, number, ok := splitNodeKey(h.Blocker); ok {
			owner, name := splitOwnerRepo(repo)
			return fmt.Sprintf("once %s is merged and main is green: "+
				"nightgauge hook post-merge --issue %d --owner %s --repo %s --pr <merged PR>", h.Blocker, number, owner, name)
		}
	}
	if link {
		if repo, number, ok := splitNodeKey(h.Holder); ok {
			return fmt.Sprintf("close %s, or remove the link: nightgauge issue remove-blocked-by %d %s --repo %s",
				h.Blocker, number, h.Blocker, repo)
		}
	}
	return fmt.Sprintf("close or merge %s, or edit that line in %s", h.Blocker, h.Holder)
}
