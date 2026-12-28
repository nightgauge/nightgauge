package recall

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/skillrender"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeEntry(t *testing.T, root, id, content string) {
	t.Helper()
	writeFile(t, filepath.Join(root, ".nightgauge", "knowledge", filepath.FromSlash(id)), content)
}

func buildIndex(t *testing.T, root string) *Index {
	t.Helper()
	idx, err := BuildIndex(root, nil, &config.KnowledgeConfig{})
	if err != nil {
		t.Fatal(err)
	}
	return idx
}

// buildFullIndex also holds restricted entries, which include those whose
// frontmatter does not parse.
func buildFullIndex(t *testing.T, root string) *Index {
	t.Helper()
	idx, err := BuildFilteredIndex(root, nil, &config.KnowledgeConfig{}, Filter{ClassificationMax: "restricted"})
	if err != nil {
		t.Fatal(err)
	}
	return idx
}

type cardsJSON struct {
	Scope   scopeCard   `json:"scope"`
	Entries []entryCard `json:"entries"`
}

func renderJSON(t *testing.T, idx *Index, opts CardOptions) cardsJSON {
	t.Helper()
	opts.JSON = true
	res, err := RenderCards(idx, "zebracorn", opts)
	if err != nil {
		t.Fatal(err)
	}
	var out cardsJSON
	if err := json.Unmarshal(res.Output, &out); err != nil {
		t.Fatalf("decode %s: %v", res.Output, err)
	}
	return out
}

// randomText mixes what makes rendered size differ from character count.
func randomText(rng *rand.Rand, maxRunes int) string {
	alphabet := []rune("abc xyz\"\\<&>\n\t\x07é漢🦓…\u2028")
	out := make([]rune, rng.Intn(maxRunes+1))
	for i := range out {
		out[i] = alphabet[rng.Intn(len(alphabet))]
	}
	return string(out)
}

func pick(rng *rand.Rand, values ...string) string { return values[rng.Intn(len(values))] }

// randomCorpus writes real files, because a card's id must resolve on disk, and
// indexes documents whose metadata a parser would never have bounded.
func randomCorpus(t *testing.T, rng *rand.Rand) *Index {
	root := t.TempDir()
	var docs []*Document
	for i := range rng.Intn(25) {
		dir, name := fmt.Sprintf("%d-entry", i), "PRD.md"
		if rng.Intn(4) == 0 {
			dir = fmt.Sprintf("%d-%s", i, strings.Repeat("d", 240))
			name = strings.Repeat("n", 252) + ".md"
		}
		id := "features/" + dir + "/" + name
		writeEntry(t, root, id, "x\n")
		terms := map[string]int{"zebracorn": 1 + rng.Intn(5)}
		if rng.Intn(5) == 0 {
			terms = map[string]int{"other": 1}
		}
		var tokens []string
		for term := range terms {
			tokens = append(tokens, term)
		}
		limit := []int{0, 40, 400, 6000}[rng.Intn(4)]
		docs = append(docs, &Document{
			Path:           filepath.Join(".nightgauge", "knowledge", filepath.FromSlash(id)),
			Kind:           "issue",
			Tokens:         tokens,
			TermFreq:       terms,
			TrustTier:      pick(rng, "human-reviewed", "machine-confirmed", "unverified"),
			StaleAfter:     pick(rng, "", "2001-01-01T00:00:00Z"),
			Title:          randomText(rng, limit),
			Description:    randomText(rng, limit),
			MemoryType:     pick(rng, "decision", strings.Repeat("m", 5000)),
			Lifecycle:      pick(rng, "current", "bogus"),
			Classification: pick(rng, "internal", ""),
		})
	}
	idx := buildIndexFromDocs(root, docs, 1.5, 0.75)
	if rng.Intn(2) == 0 {
		idx.scan = scanReport{crossRepoFailed: true, crossRepoCapped: true, workspaceCapped: true}
	}
	return idx
}

func TestRenderCards_NeverExceedsTheBudget(t *testing.T) {
	rng := rand.New(rand.NewSource(4506))
	cutSeen, omittedSeen, allSeen := 0, 0, 0
	for i := range 150 {
		idx := randomCorpus(t, rng)
		want, _, err := matchingCards(idx, "zebracorn", nil)
		if err != nil {
			t.Fatal(err)
		}
		for range 6 {
			budget := MinBudgetTokens + rng.Intn(1+rng.Intn(4000))
			opts := CardOptions{BudgetTokens: budget, ConfigFailed: rng.Intn(2) == 0}
			for _, asJSON := range []bool{false, true} {
				opts.JSON = asJSON
				name := fmt.Sprintf("corpus %d budget %d json %t", i, budget, asJSON)
				res, err := RenderCards(idx, "zebracorn", opts)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if got := skillrender.Estimate(string(res.Output)); got > budget {
					t.Fatalf("%s: output is %d tokens", name, got)
				}
				if res.Matching != len(want) {
					t.Fatalf("%s: matching = %d, want %d", name, res.Matching, len(want))
				}
				if len(want) > 0 && res.Shown == 0 {
					t.Fatalf("%s: no entry card for %d matches", name, len(want))
				}
				if !utf8.Valid(res.Output) || !strings.HasSuffix(string(res.Output), "\n") {
					t.Fatalf("%s: output is not UTF-8 text ending in a newline", name)
				}
				ids, omitted := parseCards(t, name, res.Output, asJSON)
				if len(ids) != res.Shown || omitted != len(want)-len(ids) {
					t.Fatalf("%s: %d cards, omitted %d, of %d matches", name, len(ids), omitted, len(want))
				}
				for j, id := range ids {
					if id != want[j].ID {
						t.Fatalf("%s: card %d is %s, want %s", name, j, id, want[j].ID)
					}
				}
				if omitted == 0 {
					allSeen++
				} else {
					omittedSeen++
				}
				if strings.Contains(string(res.Output), `"cut":[`) || strings.Contains(string(res.Output), textCutMark) {
					cutSeen++
					if res.Shown != 1 {
						t.Fatalf("%s: a card was cut in a list of %d", name, res.Shown)
					}
				} else if omitted > 0 {
					// One more whole card must not have fitted.
					scope := scopeCard{Locations: searchedLocations(nil), Matching: len(want), Omitted: omitted - 1,
						Warnings: scopeWarnings(idx.scan, opts, 0)}
					var next [][]byte
					for _, c := range want[:res.Shown+1] {
						next = append(next, renderCard(c, asJSON))
					}
					if skillrender.Estimate(string(renderOutput(scope, next, asJSON))) <= budget {
						t.Fatalf("%s: stopped at %d cards but one more fits", name, res.Shown)
					}
				}
			}
		}
	}
	// The property is empty if the corpora never reach these cases.
	if cutSeen < 20 || omittedSeen < 100 || allSeen < 20 {
		t.Errorf("weak corpora: cut %d, omitted %d, all shown %d", cutSeen, omittedSeen, allSeen)
	}
}

var scopeLine = regexp.MustCompile(`^scope: locations=\S+ matching=\d+ omitted=(\d+)\n`)

// parseCards returns the ids and the omitted count, as a reader would.
func parseCards(t *testing.T, name string, out []byte, asJSON bool) (ids []string, omitted int) {
	t.Helper()
	if asJSON {
		var got cardsJSON
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got.Entries == nil {
			t.Fatalf("%s: entries is not a list", name)
		}
		for _, e := range got.Entries {
			ids = append(ids, e.ID)
		}
		return ids, got.Scope.Omitted
	}
	m := scopeLine.FindSubmatch(out)
	if m == nil {
		t.Fatalf("%s: no scope card in %q", name, out)
	}
	omitted, _ = strconv.Atoi(string(m[1]))
	for _, block := range strings.Split(string(out), "\n\n")[1:] {
		id, _, _ := strings.Cut(block, "\n")
		ids = append(ids, id)
	}
	return ids, omitted
}

func TestRenderCards_Golden(t *testing.T) {
	root := t.TempDir()
	writeEntry(t, root, "features/42-login/decisions.md", `---
type: decisions
title: "Use <PKCE>\e & \"state\""
description: |
  First line
    second line
status: stable
verified:
  - by: human:alice
    at: "2026-01-01T00:00:00Z"
stale_after: "2026-02-01T00:00:00Z"
ng:
  memory_type: decision
  classification: public
---

# Zebracorn heading
`)
	writeEntry(t, root, "features/43-plain/PRD.md", "# Zebracorn heading\n\nSome other words here make this one rank lower.\n")
	idx := buildIndex(t, root)
	idx.Now = func() time.Time { return time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC) }

	for _, tc := range []struct {
		json bool
		want string
	}{
		{false, `scope: locations=local,cross-repo,workspace matching=2 omitted=0

features/42-login/decisions.md
  title: Use <PKCE> & "state"
  description: First line second line
  memory_type=decision lifecycle=current stale=true trust=human-reviewed classification=public

features/43-plain/PRD.md
  memory_type=semantic lifecycle=current stale=false trust=unverified classification=internal
`},
		{true, `{"scope":{"locations":["local","cross-repo","workspace"],"matching":2,"omitted":0,"warnings":[]},"entries":[` +
			`{"id":"features/42-login/decisions.md","title":"Use <PKCE> & \"state\"","description":"First line second line",` +
			`"memory_type":"decision","lifecycle":"current","stale":true,"trust_tier":"human-reviewed","classification":"public"},` +
			`{"id":"features/43-plain/PRD.md","memory_type":"semantic","lifecycle":"current","stale":false,"trust_tier":"unverified","classification":"internal"}]}` + "\n"},
	} {
		res, err := RenderCards(idx, "zebracorn", CardOptions{BudgetTokens: 1000, JSON: tc.json})
		if err != nil {
			t.Fatal(err)
		}
		if string(res.Output) != tc.want {
			t.Errorf("json %t:\n%s\nwant\n%s", tc.json, res.Output, tc.want)
		}
	}
}

func TestRenderCards_NoMatch(t *testing.T) {
	root := t.TempDir()
	writeEntry(t, root, "features/1-a/PRD.md", "# Other\n")
	idx := buildIndex(t, root)
	res, err := RenderCards(idx, "zebracorn", CardOptions{BudgetTokens: 300, JSON: true, Locations: []string{"workspace", "local", "local"}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"scope":{"locations":["local","workspace"],"matching":0,"omitted":0,"warnings":[]},"entries":[]}` + "\n"
	if string(res.Output) != want {
		t.Errorf("got %s want %s", res.Output, want)
	}
}

func TestRenderCards_CutsDescriptionBeforeTitle(t *testing.T) {
	root := t.TempDir()
	long := strings.Repeat("漢字 ", 1000)
	writeEntry(t, root, "features/1-a/PRD.md", "---\ntype: prd\ntitle: Short title\ndescription: "+long+"\n---\nzebracorn\n")
	idx := buildIndex(t, root)

	// The cut keeps the longest prefix: one more rune must not fit.
	longest := func(card *entryCard, text *string, full string) {
		t.Helper()
		kept := []rune(strings.TrimSuffix(*text, cutMark))
		all := []rune(oneLine(full))
		// A prefix that ends before a space is followed by the space and a rune.
		next := len(kept) + 1
		if all[len(kept)] == ' ' {
			next++
		}
		*text = string(all[:next]) + cutMark
		out := renderOutput(scopeCard{Locations: Locations(), Matching: 1, Warnings: []string{}}, [][]byte{renderCard(*card, true)}, true)
		if got := skillrender.Estimate(string(out)); got <= 300 {
			t.Errorf("one more rune also fits: %d tokens", got)
		}
	}

	card := renderJSON(t, idx, CardOptions{BudgetTokens: 300}).Entries[0]
	if card.Title != "Short title" || strings.Join(card.Cut, ",") != "description" ||
		!strings.HasSuffix(card.Description, cutMark) || len(card.Description) < 500 {
		t.Errorf("card = %+v", card)
	}
	longest(&card, &card.Description, long)
	text, err := RenderCards(idx, "zebracorn", CardOptions{BudgetTokens: 300})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(text.Output), "… [cut]\n") || !strings.Contains(string(text.Output), "  title: Short title\n") {
		t.Errorf("text = %s", text.Output)
	}

	idx.Docs[0].Title = long
	card = renderJSON(t, idx, CardOptions{BudgetTokens: 300}).Entries[0]
	if strings.Join(card.Cut, ",") != "description,title" || card.Description != cutMark || len(card.Title) < 500 {
		t.Errorf("card = %+v", card)
	}
	if card.ID != "features/1-a/PRD.md" {
		t.Errorf("id = %s", card.ID)
	}
	longest(&card, &card.Title, long)
}

func TestRenderCards_IDTooLongNamesTheBudgetNeeded(t *testing.T) {
	root := t.TempDir()
	seg := strings.Repeat("s", 200)
	// Only a sibling's entries nest deep enough. macOS limits a path to 1024
	// bytes, so the id reaches the limit through JSON escaping of quotes.
	id := "sib/.nightgauge/knowledge/" + strings.Repeat(`"`, 200) + "/" + strings.Repeat(`"`, 200) + "/" + seg + "/a.md"
	path := filepath.Join(root, filepath.FromSlash(id))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Skipf("the file system refuses the name: %v", err)
	}
	writeFile(t, path, "---\ntype: note\ntitle: T\n---\nzebracorn\n")
	writeFile(t, filepath.Join(root, ".vscode", "nightgauge-workspace.yaml"), "repositories:\n  - name: sib\n    path: sib\n")
	idx := buildIndex(t, root)

	_, err := RenderCards(idx, "zebracorn", CardOptions{BudgetTokens: 300, JSON: true})
	if err == nil {
		t.Fatal("an id that cannot fit was accepted")
	}
	m := regexp.MustCompile(`needs --budget-tokens (\d+)`).FindStringSubmatch(err.Error())
	if m == nil {
		t.Fatalf("err = %v, want the budget needed", err)
	}
	needed, _ := strconv.Atoi(m[1])
	if got := renderJSON(t, idx, CardOptions{BudgetTokens: needed}); got.Entries[0].ID != id {
		t.Errorf("id = %s", got.Entries[0].ID)
	}
	if _, err := RenderCards(idx, "zebracorn", CardOptions{BudgetTokens: needed - 1, JSON: true}); err == nil {
		t.Errorf("a budget of %d also works, so %d is not the budget needed", needed-1, needed)
	}
}

func TestRenderCards_NeverShowsTheBody(t *testing.T) {
	root := t.TempDir()
	writeEntry(t, root, "features/1-a/PRD.md", "# HEADMARK zebracorn\n\nBODYMARK zebracorn\n")
	writeEntry(t, root, "features/2-b/PRD.md", "---\ntype: prd\ntitle: Fine\n---\n\n# HEADMARK zebracorn\n\nBODYMARK\n")
	writeEntry(t, root, "features/3-c/PRD.md", "---\ntitle: [broken\n---\n\n# HEADMARK zebracorn\n\nBODYMARK\n")
	idx := buildFullIndex(t, root)
	for _, asJSON := range []bool{false, true} {
		res, err := RenderCards(idx, "zebracorn", CardOptions{BudgetTokens: 5000, JSON: asJSON})
		if err != nil {
			t.Fatal(err)
		}
		if res.Shown != 3 || strings.Contains(string(res.Output), "MARK") {
			t.Errorf("shown %d, output %s", res.Shown, res.Output)
		}
	}
}

func TestRenderCards_ValuesOutsideTheContractAreUnknown(t *testing.T) {
	root := t.TempDir()
	writeEntry(t, root, "features/1-a/PRD.md", "---\ntype: prd\nng:\n  memory_type: gossip\n  lifecycle: gone\n  classification: secret\n---\nzebracorn\n")
	writeEntry(t, root, "features/2-b/PRD.md", "---\ntitle: [broken\n---\nzebracorn\n")
	got := renderJSON(t, buildFullIndex(t, root), CardOptions{BudgetTokens: 1000})
	if len(got.Entries) != 2 {
		t.Fatalf("entries = %+v", got.Entries)
	}
	for _, e := range got.Entries {
		if e.MemoryType != "unknown" || e.Lifecycle != "unknown" || e.Classification != "unknown" {
			t.Errorf("card = %+v, want unknown three times", e)
		}
	}
}

func TestRenderCards_SkipsWhatGetWouldRefuse(t *testing.T) {
	root := t.TempDir()
	writeEntry(t, root, "features/1-a/PRD.md", "zebracorn\n")
	outside := filepath.Join(t.TempDir(), "secret.md")
	writeFile(t, outside, "zebracorn\n")
	if err := os.Symlink(outside, filepath.Join(root, ".nightgauge", "knowledge", "features", "1-a", "link.md")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	writeEntry(t, root, "features/1-a/two\n  title: forged.md", "zebracorn\n")
	writeEntry(t, root, "features/1-a/line\u2028separator.md", "zebracorn\n")
	got := renderJSON(t, buildIndex(t, root), CardOptions{BudgetTokens: 1000})
	if len(got.Entries) != 1 || got.Scope.Matching != 1 || got.Entries[0].ID != "features/1-a/PRD.md" {
		t.Errorf("got %+v", got)
	}
	if len(got.Scope.Warnings) != 1 || !strings.Contains(got.Scope.Warnings[0], "skipped: 3") {
		t.Errorf("warnings = %q", got.Scope.Warnings)
	}
}

func TestRenderCards_WarnsAboutAnIncompleteSearch(t *testing.T) {
	root := t.TempDir()
	for i := range maxScanEntries {
		writeEntry(t, root, fmt.Sprintf("product/%03d.md", i), "zebracorn\n")
	}
	// A directory in the config's place makes it unreadable.
	if err := os.MkdirAll(filepath.Join(root, ".vscode", "nightgauge-workspace.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}
	buildIndex(t, root)
	idx := buildIndex(t, root) // the warnings must survive a warm cache
	got := renderJSON(t, idx, CardOptions{BudgetTokens: 1000, ConfigFailed: true}).Scope.Warnings
	if len(got) != 3 || !strings.Contains(got[0], "default ranking") ||
		!strings.Contains(got[1], "cross-repo was not searched") || !strings.Contains(got[2], "workspace reached") {
		t.Errorf("warnings = %q", got)
	}
	if got := renderJSON(t, idx, CardOptions{BudgetTokens: 1000, Locations: []string{"local"}}).Scope.Warnings; len(got) != 0 {
		t.Errorf("warnings about locations that were not searched: %q", got)
	}
}

func TestRenderCards_GraduatedSourceIsNotCounted(t *testing.T) {
	root := t.TempDir()
	writeEntry(t, root, "features/1-a/decisions.md", "<!-- graduated-to: .nightgauge/knowledge/product/a.md -->\nzebracorn\n")
	writeEntry(t, root, "product/a.md", "zebracorn\n")
	got := renderJSON(t, buildIndex(t, root), CardOptions{BudgetTokens: 1000})
	if got.Scope.Matching != 1 || got.Scope.Omitted != 0 || got.Entries[0].ID != "product/a.md" {
		t.Errorf("got %+v", got)
	}
}

func TestCheckBudget(t *testing.T) {
	for _, n := range []int{-1, 0, 299} {
		if err := CheckBudget(n); err == nil || !strings.Contains(err.Error(), "300") {
			t.Errorf("CheckBudget(%d) = %v", n, err)
		}
		if _, err := RenderCards(&Index{}, "q", CardOptions{BudgetTokens: n}); err == nil {
			t.Errorf("RenderCards accepted %d", n)
		}
	}
	if err := CheckBudget(300); err != nil {
		t.Error(err)
	}
}

// A workspace config that lists its own checkout finds each entry twice.
func TestRenderCards_CountsAnEntryOnce(t *testing.T) {
	root := t.TempDir()
	writeEntry(t, root, "features/1-a/PRD.md", "zebracorn\n")
	writeFile(t, filepath.Join(root, ".vscode", "nightgauge-workspace.yaml"), "repositories:\n  - name: self\n    path: .\n")
	idx := buildIndex(t, root)
	if len(idx.Docs) != 2 {
		t.Fatalf("the fixture indexed %d documents, want the entry twice", len(idx.Docs))
	}
	if got := renderJSON(t, idx, CardOptions{BudgetTokens: 1000}); got.Scope.Matching != 1 || len(got.Entries) != 1 {
		t.Errorf("got %+v", got)
	}
}

func TestRenderCards_WarnsAboutACappedSibling(t *testing.T) {
	root := t.TempDir()
	for i := range maxScanEntries {
		writeEntry(t, filepath.Join(root, "sib"), fmt.Sprintf("glossary/%03d.md", i), "zebracorn\n")
	}
	writeFile(t, filepath.Join(root, ".vscode", "nightgauge-workspace.yaml"), "repositories:\n  - name: sib\n    path: sib\n")
	got := renderJSON(t, buildIndex(t, root), CardOptions{BudgetTokens: 1000}).Scope.Warnings
	if len(got) != 1 || !strings.Contains(got[0], "cross-repo knowledge base reached") {
		t.Errorf("warnings = %q", got)
	}
}

func TestFitCards_HidesWarningsThatLeaveNoRoomForACard(t *testing.T) {
	scope := scopeCard{Locations: Locations(), Matching: 1, Warnings: []string{strings.Repeat("a", 150), strings.Repeat("b", 150)}}
	out, shown, err := fitCards(scope, []entryCard{{ID: strings.Repeat("i", 950)}}, MinBudgetTokens, false)
	if err != nil || shown != 1 || !strings.Contains(string(out), "\nwarning: warnings hidden: 2; raise the budget to see them\n") ||
		strings.Contains(string(out), "aaa") {
		t.Errorf("shown %d, %v: %s", shown, err, out)
	}
}
