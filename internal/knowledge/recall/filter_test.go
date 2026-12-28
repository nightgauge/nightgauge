package recall

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
)

// testNow is the clock of every filter test.
var testNow = time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

// entryText is an entry that matches "zebracorn", with the given frontmatter lines.
func entryText(frontmatter string) string {
	return "---\ntype: prd\n" + frontmatter + "---\n\nzebracorn\n"
}

func filteredIndex(t *testing.T, root string, locations []string, f Filter) *Index {
	t.Helper()
	idx, err := buildFilteredIndex(root, locations, &config.KnowledgeConfig{}, f, testNow)
	if err != nil {
		t.Fatal(err)
	}
	return idx
}

// indexedIDs returns the ids of the indexed entries, sorted.
func indexedIDs(idx *Index) []string {
	var ids []string
	for _, d := range idx.Docs {
		ids = append(ids, entryID(d.Path))
	}
	slices.Sort(ids)
	return ids
}

func assertIDs(t *testing.T, name string, idx *Index, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := indexedIDs(idx); !slices.Equal(got, want) {
		t.Errorf("%s: entries = %q, want %q", name, got, want)
	}
}

func asOf(t *testing.T, stamp string) *time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		t.Fatal(err)
	}
	return &at
}

func TestFilter_PlainQueryRules(t *testing.T) {
	const id = "features/1-a/PRD.md"
	for _, tc := range []struct {
		name, frontmatter string
		kept              bool
		before            string // text before the frontmatter
	}{
		{"no metadata", "", true, ""},
		{"lifecycle superseded", "status: deprecated\nng:\n  lifecycle: superseded\n", false, ""},
		{"lifecycle invalidated", "status: deprecated\nng:\n  lifecycle: invalidated\n", false, ""},
		{"lifecycle tombstoned", "status: deprecated\nng:\n  lifecycle: tombstoned\n", false, ""},
		{"lifecycle archived", "status: deprecated\nng:\n  lifecycle: archived\n", true, ""},
		{"deprecated alone", "status: deprecated\n", true, ""},
		{"valid_from in the future", "ng:\n  valid_from: 2026-07-01T00:00:01Z\n", false, ""},
		{"valid_from now", "ng:\n  valid_from: 2026-07-01T00:00:00Z\n", true, ""},
		{"valid_from in another zone", "ng:\n  valid_from: 2026-07-01T01:00:00+02:00\n", true, ""},
		{"valid_to passed", "ng:\n  valid_to: 2026-07-01T00:00:00Z\n", false, ""},
		{"valid_to in the future", "ng:\n  valid_to: 2026-07-01T00:00:01Z\n", true, ""},
		{"a bare date is an open bound", "ng:\n  valid_to: 2020-01-01\n", true, ""},
		{"names itself", "ng:\n  supersedes: [" + id + "]\n", true, ""},
		{"confidential", "ng:\n  classification: confidential\n", true, ""},
		{"restricted", "ng:\n  classification: restricted\n", false, ""},
		{"unknown classification", "ng:\n  classification: Restricted!\n", false, ""},
		{"broken frontmatter", "title: [broken\n", false, ""},
		{"restricted behind a byte order mark", "ng:\n  classification: restricted\n", false, "\ufeff"},
		{"restricted behind a line of spaces", "ng:\n  classification: restricted\n", false, " \n"},
		{"no frontmatter, only spaces first", "", true, "\n text\n"},
	} {
		root := t.TempDir()
		writeEntry(t, root, id, tc.before+entryText(tc.frontmatter))
		// The second build reads the cache.
		for _, pass := range []string{"cold", "warm"} {
			idx := filteredIndex(t, root, nil, Filter{})
			if got := len(idx.Docs) == 1; got != tc.kept {
				t.Errorf("%s (%s cache): kept = %t, want %t", tc.name, pass, got, tc.kept)
			}
		}
	}
}

func TestFilter_ClassificationMax(t *testing.T) {
	root := t.TempDir()
	order := []string{"public", "internal", "confidential", "restricted"}
	var ids []string
	for _, class := range order {
		id := "features/1-" + class + "/PRD.md"
		writeEntry(t, root, id, entryText("ng:\n  classification: "+class+"\n"))
		ids = append(ids, id)
	}
	for i, class := range order {
		assertIDs(t, class, filteredIndex(t, root, nil, Filter{ClassificationMax: class}), ids[:i+1]...)
	}
	assertIDs(t, "default", filteredIndex(t, root, nil, Filter{}), ids[:3]...)
	if _, err := BuildFilteredIndex(root, nil, nil, Filter{ClassificationMax: "secret"}); err == nil {
		t.Error("an unknown maximum was accepted")
	}
}

func TestFilter_NamespaceMatchesWholeSegments(t *testing.T) {
	root := t.TempDir()
	for dir, scope := range map[string]string{"1-parent": "a", "2-same": "a/b", "3-child": "a/b/c", "4-prefix": "a/bc"} {
		writeEntry(t, root, "features/"+dir+"/PRD.md", entryText("ng:\n  scope: "+scope+"\n"))
	}
	writeEntry(t, root, "features/5-none/PRD.md", entryText(""))
	assertIDs(t, "a/b", filteredIndex(t, root, nil, Filter{Namespace: "a/b"}),
		"features/2-same/PRD.md", "features/3-child/PRD.md")
}

func TestFilter_SupersededEntries(t *testing.T) {
	workspace := t.TempDir()
	root, sibling := filepath.Join(workspace, "main"), filepath.Join(workspace, "sibling")
	writeFile(t, filepath.Join(root, ".vscode", "nightgauge-workspace.yaml"),
		"repositories:\n  - name: main\n    path: .\n  - name: sibling\n    path: ../sibling\n")
	writeEntry(t, root, "features/1-old/PRD.md", entryText(""))
	writeEntry(t, root, "features/2-both/PRD.md", entryText(""))
	writeEntry(t, root, "product/new.md", entryText("ng:\n  scope: x\n  supersedes: [' features/1-old/PRD.md ']\n"))
	// The same id in another repository is another entry.
	writeEntry(t, sibling, "features/2-both/PRD.md", entryText(""))
	writeEntry(t, sibling, "features/3-new/PRD.md", entryText("ng:\n  supersedes: [features/2-both/PRD.md]\n"))

	// The entry that replaces 1-old is neither in the location nor in a namespace.
	assertIDs(t, "local", filteredIndex(t, root, []string{LocationLocal}, Filter{}), "features/2-both/PRD.md")

	var siblings []string
	for _, id := range indexedIDs(filteredIndex(t, root, []string{LocationCrossRepo}, Filter{})) {
		if filepath.IsAbs(id) || id[:2] == ".." {
			siblings = append(siblings, id)
		}
	}
	if want := []string{"../sibling/.nightgauge/knowledge/features/3-new/PRD.md"}; !slices.Equal(siblings, want) {
		t.Errorf("sibling entries = %q, want %q", siblings, want)
	}
}

// An entry above the maximum must be undetectable, also when it matches the query
// better than any other and supersedes a visible entry.
func TestFilter_HiddenEntryChangesNothing(t *testing.T) {
	root := t.TempDir()
	writeEntry(t, root, "features/1-a/PRD.md", "---\ntype: prd\ntitle: A\n---\n\nzebracorn notes on a longer line\n")
	writeEntry(t, root, "features/2-b/PRD.md", entryText("ng:\n  scope: x/y\n"))
	writeEntry(t, root, "features/3-c/PRD.md", "other text\n")

	for _, f := range []Filter{{}, {ClassificationMax: "internal"}, {AsOf: asOf(t, "2026-06-01T00:00:00Z")}, {Namespace: "x"}} {
		render := func() string {
			idx := filteredIndex(t, root, nil, f)
			idx.Now = func() time.Time { return testNow }
			res, err := Query(idx, "zebracorn", 10, nil)
			if err != nil || res.TotalHits == 0 {
				t.Fatalf("Query = %+v, %v", res, err)
			}
			out, err := json.Marshal(res)
			if err != nil {
				t.Fatal(err)
			}
			for _, asJSON := range []bool{false, true} {
				cards, err := RenderCards(idx, "zebracorn", CardOptions{BudgetTokens: 1000, JSON: asJSON})
				if err != nil {
					t.Fatal(err)
				}
				out = append(out, cards.Output...)
			}
			return string(out)
		}
		hidden := "features/4-hidden/PRD.md"
		writeEntry(t, root, hidden, "nothing yet\n")
		removeEntry(t, root, hidden)
		before := render()
		writeEntry(t, root, hidden, "---\ntype: prd\nng:\n  scope: x\n  classification: restricted\n"+
			"  supersedes: [features/1-a/PRD.md, features/2-b/PRD.md]\n---\n\nzebracorn zebracorn\n")
		if after := render(); after != before {
			t.Errorf("filter %+v: a restricted entry changed the output\nbefore %s\nafter  %s", f, before, after)
		}
		removeEntry(t, root, hidden)
	}
}
