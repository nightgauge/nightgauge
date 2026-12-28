// Package depgraph constructs a unified cross-repo dependency DAG from GitHub
// issues, computes topological execution waves, and finds the critical path.
// The graph package is pure (no side effects) — the builder is the only part
// that calls GitHub.
package depgraph

import (
	"fmt"
	"log"
	"strings"
)

// NodeID uniquely identifies an issue across repositories.
type NodeID struct {
	Repo   string `json:"repo"`   // "nightgauge/nightgauge"
	Number int    `json:"number"` // 2370
}

// String returns the canonical "repo#number" key for this node.
func (id NodeID) String() string {
	return fmt.Sprintf("%s#%d", id.Repo, id.Number)
}

// Node represents an issue in the cross-repo dependency graph.
type Node struct {
	Repo        string   `json:"repo"`
	Number      int      `json:"number"`
	Title       string   `json:"title"`
	State       string   `json:"state"`       // OPEN, CLOSED
	BoardStatus string   `json:"boardStatus"` // Project board status: Ready, Backlog, In progress, etc.
	Size        string   `json:"size"`        // XS, S, M, L, XL
	Priority    string   `json:"priority"`    // P0, P1, P2, P3
	Labels      []string `json:"labels"`
	// LabelsTruncated carries the board scan's flag (#998): Labels is a
	// prefix of the real set and no label-derived exclusion can be trusted.
	LabelsTruncated bool `json:"labelsTruncated,omitempty"`
	EpicNumber      int  `json:"epicNumber,omitempty"` // parent epic if sub-issue
	// EpicRepo is the parent epic's repository when it is not this node's
	// own; read the parent through EpicID, never as {Repo, EpicNumber}.
	EpicRepo string `json:"epicRepo,omitempty"`
	Weight   int    `json:"weight"` // size weight for critical path
	// AuthorLogin is the issue author's login (types.BoardItem.AuthorLogin),
	// read by the eligibility gate (internal/trust, #2130).
	AuthorLogin string `json:"authorLogin,omitempty"`
}

// ID returns the NodeID for this node.
func (n *Node) ID() NodeID {
	return NodeID{Repo: n.Repo, Number: n.Number}
}

// EpicID returns the NodeID of this node's parent epic, in the epic's own
// repository, and false when the node has no parent.
//
// Issue numbers are per repository, so the parent is EpicNumber in EpicRepo;
// only an empty EpicRepo means this node's own repository. Keying the parent
// as {Repo, EpicNumber} is the lookup #2350 removed from the epic cascade: for
// a sub-issue whose epic lives elsewhere it read the same-numbered issue in the
// sub-issue's repository, so the real epic's open blockers never held the
// sub-issue, and an unrelated issue's did whenever it was open on a board.
func (n *Node) EpicID() (NodeID, bool) {
	if n == nil || n.EpicNumber == 0 {
		return NodeID{}, false
	}
	repo := n.EpicRepo
	if repo == "" {
		repo = n.Repo
	}
	return NodeID{Repo: repo, Number: n.EpicNumber}, true
}

// IsSubIssueOf reports whether epic is this node's parent, by the epic's
// repository and number together.
func (n *Node) IsSubIssueOf(epic *Node) bool {
	if epic == nil {
		return false
	}
	parent, ok := n.EpicID()
	return ok && strings.EqualFold(parent.Repo, epic.Repo) && parent.Number == epic.Number
}

// EdgeSourceGraphQL is Edge.Source for an edge read from the forge's own
// blockedBy relation (not parsed from issue-body prose): the edges
// issue.removeBlockedBy can remove.
const EdgeSourceGraphQL = "graphql"

// Edge represents a dependency between two issues.
type Edge struct {
	From       NodeID `json:"from"`       // blocked issue (depends on To)
	To         NodeID `json:"to"`         // blocking issue
	Type       string `json:"type"`       // "blockedBy", "crossRepo", "bodyDeclared"
	Source     string `json:"source"`     // "graphql", "body_text", "structured_section", "depends_on"
	Resolvable bool   `json:"resolvable"` // false if target repo not in workspace
	// SourceLine is the issue-body line this edge was parsed from, for
	// body-derived edges only (empty for "graphql" edges). A dependency edge
	// created by a line of prose is otherwise indistinguishable from a real
	// GitHub relation, which made a stalled fleet undiagnosable (#126).
	SourceLine string `json:"sourceLine,omitempty"`
}

// Graph is the unified cross-repo dependency DAG.
type Graph struct {
	Nodes        map[string]*Node `json:"nodes"` // key = "repo#number"
	Edges        []Edge           `json:"edges"`
	Waves        [][]NodeID       `json:"waves"`            // topological waves
	CriticalPath []NodeID         `json:"criticalPath"`     // longest weighted path
	Cycles       [][]NodeID       `json:"cycles,omitempty"` // detected cycles
	Stats        GraphStats       `json:"stats"`
	// UnreadBodies lists, sorted, the node keys whose issue body could not be
	// read. A dependency declared in such a body has no edge, so the absence
	// of an edge from one of these nodes proves nothing (#4501).
	UnreadBodies []string `json:"unreadBodies,omitempty"`
}

// GraphStats summarizes graph properties.
type GraphStats struct {
	TotalNodes        int `json:"totalNodes"`
	TotalEdges        int `json:"totalEdges"`
	Repos             int `json:"repos"`
	MaxDepth          int `json:"maxDepth"`          // number of waves
	CriticalLength    int `json:"criticalLength"`    // sum of weights on critical path
	DroppedItemsCount int `json:"droppedItemsCount"` // raw board nodes not added as graph nodes
}

// NewGraph creates an empty dependency graph.
func NewGraph() *Graph {
	return &Graph{
		Nodes: make(map[string]*Node),
	}
}

// NodeKey returns the canonical map key for a NodeID.
func (g *Graph) NodeKey(id NodeID) string {
	return id.String()
}

// AddNode adds an issue node to the graph. If a node with the same key
// already exists it is overwritten.
func (g *Graph) AddNode(node *Node) {
	if node == nil {
		return
	}
	key := g.NodeKey(node.ID())
	g.Nodes[key] = node
}

// AddEdge appends a dependency edge. Duplicates are NOT checked here;
// dedup is the caller's responsibility.
//
// A self-edge is a data defect, never a dependency: an issue cannot wait on
// itself, and one kept here renders as "#478 blocked by #478" (#1937). It is
// dropped and logged so the source can be corrected.
func (g *Graph) AddEdge(edge Edge) {
	if edge.From == edge.To {
		log.Printf("depgraph: dropped self-edge %s -> %s (type=%s source=%s): an issue cannot block itself",
			edge.From, edge.To, edge.Type, edge.Source)
		return
	}
	g.Edges = append(g.Edges, edge)
}

// SizeWeight maps a size label string to a Fibonacci-ish weight.
func SizeWeight(size string) int {
	switch strings.ToUpper(strings.TrimSpace(size)) {
	case "XS":
		return 1
	case "S":
		return 2
	case "M":
		return 3
	case "L":
		return 5
	case "XL":
		return 8
	default:
		return 3 // default to medium
	}
}

// Adjacency returns the outgoing adjacency list (from → []to) built from
// g.Edges. Only edges whose From and To are present in g.Nodes are included.
func (g *Graph) Adjacency() map[string][]string {
	adj := make(map[string][]string)
	for _, e := range g.Edges {
		fromKey := g.NodeKey(e.From)
		toKey := g.NodeKey(e.To)
		if _, ok := g.Nodes[fromKey]; !ok {
			continue
		}
		if _, ok := g.Nodes[toKey]; !ok {
			continue
		}
		adj[fromKey] = append(adj[fromKey], toKey)
	}
	return adj
}

// ReverseAdjacency returns the reverse adjacency list (to → []from).
// Only edges whose endpoints are present in g.Nodes are included.
func (g *Graph) ReverseAdjacency() map[string][]string {
	rev := make(map[string][]string)
	for _, e := range g.Edges {
		fromKey := g.NodeKey(e.From)
		toKey := g.NodeKey(e.To)
		if _, ok := g.Nodes[fromKey]; !ok {
			continue
		}
		if _, ok := g.Nodes[toKey]; !ok {
			continue
		}
		rev[toKey] = append(rev[toKey], fromKey)
	}
	return rev
}

// ComputeStats updates g.Stats from the current Nodes, Edges, Waves, and
// CriticalPath.
func (g *Graph) ComputeStats() {
	repoSet := make(map[string]bool)
	for _, n := range g.Nodes {
		repoSet[n.Repo] = true
	}

	critLen := 0
	for _, id := range g.CriticalPath {
		key := g.NodeKey(id)
		if n, ok := g.Nodes[key]; ok {
			critLen += n.Weight
		}
	}

	g.Stats = GraphStats{
		TotalNodes:        len(g.Nodes),
		TotalEdges:        len(g.Edges),
		Repos:             len(repoSet),
		MaxDepth:          len(g.Waves),
		CriticalLength:    critLen,
		DroppedItemsCount: g.Stats.DroppedItemsCount, // preserve — set by BuildGraph before ComputeStats
	}
}
