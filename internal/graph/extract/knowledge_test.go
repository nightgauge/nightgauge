package extract

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
	"github.com/nightgauge/nightgauge/internal/graph"
	"github.com/nightgauge/nightgauge/internal/knowledge/okf"
)

const kbDir = ".nightgauge/knowledge/"

// fixtureKnowledge holds twelve references that resolve and ten that do not.
var fixtureKnowledge = map[string]string{
	"docs/A.md":  "# A\n",
	"docs/B.md":  "# B\n",
	"src/a.go":   "package src\n",
	"Makefile":   "all:\n",
	"assets.png": "png\n",

	kbDir + "index.md":                  "# Index\n",
	kbDir + "architecture/_template.md": "# Template\n",
	kbDir + "architecture/README.md":    "# Old index\n",
	kbDir + "architecture/diagram.png":  "png\n",
	kbDir + "architecture/plain.md":     "# No frontmatter\n",

	kbDir + "architecture/new.md": `---
type: architecture
title: New design
sources:
  - resource: docs/A.md
  - title: The second document
    resource: ./docs/../docs/B.md
  - resource: https://example.com/spec
  - resource: https://example.com/other
  - resource: /architecture/old.md
  - resource: .nightgauge/knowledge/architecture/plain.md
  - resource: .nightgauge/knowledge/architecture/diagram.png
  - resource: docs/GONE.md
  - resource: docs/UNTRACKED.md
  - resource: /architecture/gone.md
  - resource: .nightgauge/knowledge/architecture/gone-too.md
ng:
  supersedes:
    - architecture/old.md
    - architecture/never.md
---

# New
`,
	kbDir + "architecture/old.md": `---
type: architecture
status: deprecated
sources: [{resource: src/a.go}, {resource: Makefile}, {resource: src/gone.go}]
---

# Old
`,
	kbDir + "features/1-a/decisions.md": `---
type: decisions
title: Decisions of 1
sources:
  - resource: /features/1-a/PRD.md
  - resource: assets.png
  - resource: http://example.com/insecure
  - resource: ../outside.md
ng:
  supersedes: [" architecture/plain.md ", /architecture/old.md, "#12"]
---
`,
	kbDir + "features/1-a/PRD.md": `---
type: prd
sources:
  - resource: .nightgauge/knowledge/index.md
---
`,
}

func mergeWithFiles(t *testing.T, dir string, res Result) *graph.Graph {
	t.Helper()
	files := Files(dir)
	if files.Skipped != "" {
		t.Fatalf("files: %s", files.Skipped)
	}
	if err := files.Graph.Merge(res.Graph); err != nil {
		t.Fatal(err)
	}
	return files.Graph
}

func danglingStrings(g *graph.Graph) []string {
	var out []string
	for _, d := range g.Dangling() {
		out = append(out, string(d.Edge.Kind)+" "+string(d.Edge.From)+" -> "+string(d.Edge.To))
	}
	slices.Sort(out)
	return out
}

func TestKnowledgeGolden(t *testing.T) {
	dir := fixtureRepo(t, fixtureKnowledge)
	if err := os.WriteFile(filepath.Join(dir, "docs", "UNTRACKED.md"), []byte("# U\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := Knowledge(dir)
	if res.Skipped != "" {
		t.Fatalf("unexpected skip: %s", res.Skipped)
	}
	checkGolden(t, "knowledge", golden(res.Graph))

	for _, n := range res.Graph.Nodes() {
		wantProv(t, n.Prov, strings.TrimPrefix(string(n.ID), "knowledge:"))
	}
	for _, e := range res.Graph.Edges() {
		wantProv(t, e.Prov, strings.TrimPrefix(string(e.From), "knowledge:"))
	}

	want := []string{
		"derived-from knowledge:architecture/new.md -> file:docs/GONE.md",
		"derived-from knowledge:architecture/new.md -> file:docs/UNTRACKED.md",
		"derived-from knowledge:architecture/new.md -> knowledge:architecture/gone-too.md",
		"derived-from knowledge:architecture/new.md -> knowledge:architecture/gone.md",
		"derived-from knowledge:architecture/old.md -> file:src/gone.go",
		"derived-from knowledge:features/1-a/decisions.md -> file:../outside.md",
		"derived-from knowledge:features/1-a/decisions.md -> file:http://example.com/insecure",
		"supersedes knowledge:architecture/new.md -> knowledge:architecture/never.md",
		"supersedes knowledge:features/1-a/decisions.md -> knowledge:#12",
		"supersedes knowledge:features/1-a/decisions.md -> knowledge:/architecture/old.md",
	}
	g := mergeWithFiles(t, dir, res)
	if got := danglingStrings(g); !slices.Equal(got, want) {
		t.Errorf("dangling edges:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if resolved := res.Graph.EdgeCount() - len(want); resolved < 10 {
		t.Errorf("fixture has %d references that resolve, want at least 10", resolved)
	}
}

func wantProv(t *testing.T, p graph.Provenance, id string) {
	t.Helper()
	if p.Extractor != "knowledge" || p.Source != kbDir+id {
		t.Errorf("provenance %s, want knowledge@%s", p, kbDir+id)
	}
}

func TestKnowledgeDanglingSurvivesSaveAndLoad(t *testing.T) {
	dir := fixtureRepo(t, map[string]string{
		"docs/A.md": "# A\n",
		kbDir + "architecture/a.md": "---\ntype: architecture\nsources:\n  - resource: docs/A.md\n" +
			"  - resource: docs/GONE.md\nng:\n  supersedes: [architecture/gone.md]\n---\n",
	})
	meta, err := graph.Save(dir, mergeWithFiles(t, dir, Knowledge(dir)))
	if err != nil {
		t.Fatal(err)
	}
	if meta.Dangling != 2 {
		t.Errorf("saved meta counts %d dangling edges, want 2", meta.Dangling)
	}
	g, loaded, err := graph.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if g == nil {
		t.Fatal("the saved graph was not loaded")
	}
	if loaded.Dangling != 2 {
		t.Errorf("meta.json counts %d dangling edges, want 2", loaded.Dangling)
	}
	want := []string{
		"derived-from knowledge:architecture/a.md -> file:docs/GONE.md",
		"supersedes knowledge:architecture/a.md -> knowledge:architecture/gone.md",
	}
	if got := danglingStrings(g); !slices.Equal(got, want) {
		t.Errorf("dangling after load = %v, want %v", got, want)
	}
}

func TestKnowledgeUnparsedFrontmatterStillGetsANode(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, dir, map[string]string{
		kbDir + "a/bad.md":    "---\ntype: [unclosed\nsources: x\n---\n",
		kbDir + "a/nested.md": "---\nrepos: [1]\nsources:\n  - resource: docs/A.md\n---\n",
		kbDir + "a/good.md":   "---\ntype: note\n---\n",
	})
	if err := os.Symlink("nowhere", filepath.Join(dir, kbDir, "a", "unreadable.md")); err != nil {
		t.Fatal(err)
	}
	res := Knowledge(dir)
	if res.Skipped != "" {
		t.Fatalf("a bad entry must not fail the extractor: %s", res.Skipped)
	}
	if res.Graph.NodeCount() != 4 || res.Graph.EdgeCount() != 0 {
		t.Errorf("got %d nodes and %d edges, want 4 and 0", res.Graph.NodeCount(), res.Graph.EdgeCount())
	}
	for id, bad := range map[string]bool{"a/bad.md": true, "a/nested.md": true, "a/unreadable.md": true, "a/good.md": false} {
		n, ok := res.Graph.Node(graph.MakeNodeID(graph.NodeKnowledge, id))
		if !ok {
			t.Errorf("no node for %s", id)
			continue
		}
		msg, hasErr := n.Attrs["frontmatter_error"]
		_, counted := n.Attrs["external_sources"]
		if hasErr != bad || counted == bad {
			t.Errorf("%s: attributes %v, want frontmatter_error=%v and external_sources=%v", id, n.Attrs, bad, !bad)
		}
		if bad && (msg == "" || strings.Contains(msg, dir) || strings.Contains(msg, "\n")) {
			t.Errorf("%s: frontmatter_error = %q, want one line without the absolute path", id, msg)
		}
	}
}

// Every edge must point at the line that carries the reference, whatever the
// layout of the frontmatter.
func TestKnowledgeEdgeLines(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		want          map[string]int // edge target -> line
	}{
		{"plain", "---\ntype: note\nsources:\n  - resource: a\n  - title: B\n    resource: b\nng:\n  supersedes:\n    - c.md\n    - d.md\n---\n",
			map[string]int{"file:a": 4, "file:b": 6, "knowledge:c.md": 9, "knowledge:d.md": 10}},
		{"blank lines around the sentinel", "\n\n---\n\nsources:\n  - resource: a\nng: {supersedes: [c.md]}\n---\n",
			map[string]int{"file:a": 6, "knowledge:c.md": 7}},
		{"crlf", "---\r\n\r\ntype: note\r\nsources:\r\n  - resource: a\r\nng:\r\n  supersedes:\r\n    - c.md\r\n---\r\n",
			map[string]int{"file:a": 5, "knowledge:c.md": 8}},
		{"aliased lists", "---\nx:\n  s: &s\n    - resource: a\n  n: &n\n    - c.md\nsources: *s\nng:\n  supersedes: *n\n---\n",
			map[string]int{"file:a": 4, "knowledge:c.md": 6}},
		{"source without a resource", "---\nsources:\n  - title: T\n---\n",
			map[string]int{"file:": 3}},
		{"merged in, so the line is unknown", "---\nx: &x\n  supersedes: [c.md]\nng:\n  <<: *x\n---\n",
			map[string]int{"knowledge:c.md": 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFixture(t, dir, map[string]string{kbDir + "n.md": tc.content})
			res := Knowledge(dir)
			if res.Skipped != "" {
				t.Fatalf("unexpected skip: %s", res.Skipped)
			}
			edges := res.Graph.Edges()
			if len(edges) != len(tc.want) {
				t.Fatalf("got %d edges, want %d: %v", len(edges), len(tc.want), edges)
			}
			for _, e := range edges {
				want, ok := tc.want[string(e.To)]
				if !ok {
					t.Errorf("unexpected edge to %s", e.To)
				} else if e.Prov.SourceLine != want {
					t.Errorf("edge to %s is at line %d, want %d", e.To, e.Prov.SourceLine, want)
				}
			}
		})
	}
}

func TestKnowledgeSkipsWithoutAKnowledgeBase(t *testing.T) {
	dir := t.TempDir()
	res := Knowledge(dir)
	if want := "no .nightgauge/knowledge in " + dir; res.Skipped != want {
		t.Errorf("Skipped = %q, want %q", res.Skipped, want)
	}

	writeFixture(t, dir, map[string]string{".nightgauge/knowledge": "a file\n"})
	if res := Knowledge(dir); res.Skipped == "" {
		t.Error("a knowledge root that is not a directory must be reported")
	}
}

// The knowledge base is usually gitignored and lives in the main checkout only.
func TestKnowledgeReadsAnUntrackedBaseOfTheGivenRootOnly(t *testing.T) {
	dir := fixtureRepo(t, map[string]string{".gitignore": ".nightgauge/\n"})
	writeFixture(t, dir, map[string]string{kbDir + "a.md": "---\ntype: note\n---\n"})
	if _, ok := Knowledge(dir).Graph.Node(graph.MakeNodeID(graph.NodeKnowledge, "a.md")); !ok {
		t.Error("an ignored entry has no node")
	}

	linked := filepath.Join(t.TempDir(), "linked")
	gittest.Run(t, dir, "worktree", "add", "-q", "--detach", linked)
	if res := Knowledge(linked); res.Skipped == "" || res.Graph.NodeCount() != 0 {
		t.Errorf("worktree without a knowledge base: Skipped = %q with %d nodes, want a skip and none",
			res.Skipped, res.Graph.NodeCount())
	}
}

// okf.ResolveSource decides lexically what counts as an entry; the walker decides
// it on disk. If they disagree, edges point at nodes that are never created.
func TestResolveSourceAgreesWithTheWalker(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{}
	for _, id := range []string{
		"a.md", "x/B.MD", "x/.hidden.md", "x/image.png", "index.md", "x/README.md", "x/readme.md2",
		"x/log.md", "x/_template.md", ".cache/a.md", "x/.cache/a.md", "x.y/a.md",
	} {
		files[kbDir+id] = "text\n"
	}
	writeFixture(t, dir, files)
	g := Knowledge(dir).Graph
	for p := range files {
		id := strings.TrimPrefix(p, kbDir)
		_, walked := g.Node(graph.MakeNodeID(graph.NodeKnowledge, id))
		if resolved := okf.ResolveSource(p).Kind == okf.SourceEntry; resolved != walked {
			t.Errorf("%s: ResolveSource says entry=%v, the walker says %v", id, resolved, walked)
		}
	}
}
