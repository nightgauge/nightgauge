package extract

import (
	"errors"
	"io/fs"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/nightgauge/nightgauge/internal/graph"
	"github.com/nightgauge/nightgauge/internal/knowledge"
	"github.com/nightgauge/nightgauge/internal/knowledge/okf"
)

// Knowledge extracts one knowledge node per entry under .nightgauge/knowledge, a
// derived-from edge for each of its sources and a supersedes edge for each entry
// it replaces. A node's ref is the entry id: its slash path relative to the
// knowledge root.
//
// The knowledge base is usually gitignored, so it is walked on disk rather than
// listed through git. Only root is read: a worktree without a knowledge base is
// skipped, not redirected to the main checkout.
//
// A file source resolves against the nodes Files takes from git, so one naming an
// untracked or ignored file is dangling although the file is on disk.
//
// An https:// source is outside the graph's universe, so it is counted in the
// external_sources attribute instead of becoming an edge. A source the contract
// does not accept becomes an edge to a file node that cannot exist, which makes
// the bad value a dangling finding.
//
// An entry whose frontmatter cannot be read or parsed gets a node with a
// frontmatter_error attribute, no external_sources and no edges.
func Knowledge(root string) Result {
	res := Result{Extractor: "knowledge", Graph: graph.New()}

	var addErr error
	err := knowledge.WalkEntries(okf.KnowledgeRoot(root), func(id, abs string, block *knowledge.FrontmatterBlock, parseErr error) {
		if addErr == nil {
			addErr = addEntry(res, id, abs, block, parseErr)
		}
	}, nil)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		res.Skipped = "no " + okf.KnowledgeDir + " in " + root
	case err != nil:
		res.Skipped = err.Error()
	case addErr != nil:
		res.Skipped = addErr.Error()
	}
	return res
}

// addEntry adds one entry's node and edges to res.
func addEntry(res Result, id, abs string, block *knowledge.FrontmatterBlock, parseErr error) error {
	prov := graph.Provenance{Extractor: res.Extractor, Source: okf.KnowledgeDir + "/" + id}
	attrs := graph.Attrs{"path": prov.Source}

	if parseErr != nil {
		// The message names the absolute path, which differs between machines.
		msg := strings.TrimPrefix(parseErr.Error(), abs+": ")
		msg = strings.ReplaceAll(msg, abs, prov.Source)
		attrs["frontmatter_error"] = strings.Join(strings.Fields(msg), " ")
		_, err := addNode(res.Graph, graph.NodeKnowledge, id, prov, "", attrs)
		return err
	}
	if block == nil {
		block = &knowledge.FrontmatterBlock{}
	}

	external := 0
	targets := make([]okf.SourceTarget, len(block.Sources))
	for i, s := range block.Sources {
		targets[i] = okf.ResolveSource(s.Resource)
		if targets[i].Kind == okf.SourceExternal {
			external++
		}
	}
	attrs["external_sources"] = strconv.Itoa(external)

	from, err := addNode(res.Graph, graph.NodeKnowledge, id, prov, block.Title, attrs)
	if err != nil {
		return err
	}

	var supersedes []string
	if block.NG != nil {
		supersedes = block.NG.Supersedes
	}
	if external == len(targets) && len(supersedes) == 0 {
		return nil
	}

	lines := readEntryLines(abs)
	for i, target := range targets {
		kind := graph.NodeFile
		switch target.Kind {
		case okf.SourceExternal:
			continue
		case okf.SourceEntry:
			kind = graph.NodeKnowledge
		}
		prov.SourceLine = lineAt(lines.sources, i)
		if err := addEdge(res.Graph, graph.EdgeDerivedFrom, from, graph.MakeNodeID(kind, target.Ref), prov, nil); err != nil {
			return err
		}
	}
	for i, target := range supersedes {
		prov.SourceLine = lineAt(lines.supersedes, i)
		to := graph.MakeNodeID(graph.NodeKnowledge, strings.TrimSpace(target))
		if err := addEdge(res.Graph, graph.EdgeSupersedes, from, to, prov, nil); err != nil {
			return err
		}
	}
	return nil
}

// entryLines holds the 1-based file line of each item in an entry's sources and
// ng.supersedes lists.
type entryLines struct {
	sources    []int
	supersedes []int
}

// readEntryLines finds the lines the parsed frontmatter no longer carries. It
// returns no lines when it cannot find them; lineAt then reports 0.
func readEntryLines(abs string) entryLines {
	data, err := os.ReadFile(abs)
	if err != nil {
		return entryLines{}
	}
	content := string(data)
	yamlText, _ := okf.SplitFrontmatter(content)
	var doc yaml.Node
	if yamlText == "" || yaml.Unmarshal([]byte(yamlText), &doc) != nil || len(doc.Content) == 0 {
		return entryLines{}
	}
	// Blank lines may precede and follow the opening `---`.
	before := strings.Count(content[:strings.Index(content, yamlText)], "\n")

	top := doc.Content[0]
	return entryLines{
		sources:    itemLines(mapValue(top, "sources"), before),
		supersedes: itemLines(mapValue(mapValue(top, "ng"), "supersedes"), before),
	}
}

// itemLines returns the file line of each item in a sequence. A mapping item is
// placed at its `resource` value, the line that carries the fact.
func itemLines(seq *yaml.Node, before int) []int {
	seq = followAlias(seq)
	if seq == nil || seq.Kind != yaml.SequenceNode {
		return nil
	}
	lines := make([]int, len(seq.Content))
	for i, item := range seq.Content {
		if item.Kind == yaml.MappingNode {
			if v := mapValue(item, "resource"); v != nil {
				item = v
			}
		}
		lines[i] = before + item.Line
	}
	return lines
}

// mapValue returns the value of key in a mapping, or nil. A value that only a
// merge key supplies is not found.
func mapValue(m *yaml.Node, key string) *yaml.Node {
	m = followAlias(m)
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if followAlias(m.Content[i]).Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func followAlias(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

// lineAt returns lines[i], or 0, "no line", when it is not known.
func lineAt(lines []int, i int) int {
	if i >= len(lines) {
		return 0
	}
	return lines[i]
}
