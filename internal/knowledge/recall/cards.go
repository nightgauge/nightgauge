package recall

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nightgauge/nightgauge/internal/knowledge/okf"
	"github.com/nightgauge/nightgauge/internal/skillrender"
)

// MinBudgetTokens is the smallest budget RenderCards accepts: room for the scope
// card and one cut entry card.
const MinBudgetTokens = 300

// unknownValue stands for an `ng:` value outside the contract. Showing the
// authored text instead would let one entry spend the whole budget.
const unknownValue = "unknown"

const (
	cutMark     = "…"
	textCutMark = "… [cut]"
)

// CheckBudget returns an error that names the minimum when tokens is below it.
func CheckBudget(tokens int) error {
	if tokens < MinBudgetTokens {
		return fmt.Errorf("--budget-tokens must be at least %d, got %d", MinBudgetTokens, tokens)
	}
	return nil
}

// CardOptions selects what RenderCards writes.
type CardOptions struct {
	BudgetTokens int
	Locations    []string // empty means all of them
	JSON         bool
	// ConfigFailed says the caller ranks with defaults because the config did not load.
	ConfigFailed bool
}

// CardResult is a rendered set of cards.
type CardResult struct {
	Output   []byte // the exact bytes to write, final newline included
	Matching int    // distinct matching entries
	Shown    int    // entry cards in Output
}

// scopeCard says what was searched and what is missing from the output.
type scopeCard struct {
	Locations []string `json:"locations"`
	Matching  int      `json:"matching"`
	Omitted   int      `json:"omitted"`
	Warnings  []string `json:"warnings"`
}

// entryCard describes one entry without quoting its body.
type entryCard struct {
	ID             string   `json:"id"`
	Title          string   `json:"title,omitempty"`
	Description    string   `json:"description,omitempty"`
	MemoryType     string   `json:"memory_type"`
	Lifecycle      string   `json:"lifecycle"`
	Stale          bool     `json:"stale"`
	TrustTier      string   `json:"trust_tier"`
	Classification string   `json:"classification"`
	Cut            []string `json:"cut,omitempty"` // names of the fields that were cut
}

// RenderCards ranks the entries that match query and renders a scope card and
// entry cards whose estimated size, by skillrender.Estimate over the exact
// output, never exceeds the budget.
//
// Whole cards are added in rank order until the next one does not fit. Only the
// first card is ever cut, its description before its title, and its id never: an
// id too long for the budget is an error that names the budget needed.
func RenderCards(idx *Index, query string, opts CardOptions) (CardResult, error) {
	if err := CheckBudget(opts.BudgetTokens); err != nil {
		return CardResult{}, err
	}
	cards, skipped, err := matchingCards(idx, query, opts.Locations)
	if err != nil {
		return CardResult{}, err
	}
	scope := scopeCard{
		Locations: searchedLocations(opts.Locations),
		Matching:  len(cards),
		Warnings:  scopeWarnings(idx.scan, opts, skipped),
	}
	out, shown, err := fitCards(scope, cards, opts.BudgetTokens, opts.JSON)
	if err != nil {
		return CardResult{}, err
	}
	return CardResult{Output: out, Matching: len(cards), Shown: shown}, nil
}

// matchingCards returns one card per matching entry, best first. An entry whose
// id would not lead `knowledge get` back to it is skipped and counted: it is a
// symlink out of the knowledge base, or its name cannot be printed on one line.
func matchingCards(idx *Index, query string, locations []string) (cards []entryCard, skipped int, err error) {
	resolver, err := newEntryResolver(idx.Root)
	if err != nil {
		return nil, 0, err
	}
	now := idx.now()
	ranked, _ := rankDocs(idx, TokenizeQuery(query), locations, now)
	seen := make(map[string]bool, len(ranked))
	for _, c := range ranked {
		doc := c.doc
		if seen[doc.Path] {
			continue
		}
		seen[doc.Path] = true

		id := entryID(doc.Path)
		entry, rerr := resolver.resolve(id)
		if rerr != nil || entry.Path != filepath.Join(resolver.workdir, doc.Path) || !printable(id) {
			skipped++
			continue
		}
		cards = append(cards, entryCard{
			ID:             id,
			Title:          oneLine(doc.Title),
			Description:    oneLine(doc.Description),
			MemoryType:     knownValue(doc.MemoryType, okf.MemoryTypes()),
			Lifecycle:      knownValue(doc.Lifecycle, okf.Lifecycles()),
			Stale:          okf.IsExpiredStamp(doc.StaleAfter, now),
			TrustTier:      doc.TrustTier,
			Classification: knownValue(doc.Classification, okf.Classifications()),
		})
	}
	return cards, skipped, nil
}

func knownValue(value string, known []string) string {
	if slices.Contains(known, value) {
		return value
	}
	return unknownValue
}

func printable(id string) bool {
	return utf8.ValidString(id) && !strings.ContainsFunc(id, func(r rune) bool {
		return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
	})
}

// oneLine collapses whitespace and drops control characters and invalid UTF-8,
// so authored text cannot add a line that reads as another card's.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(strings.ToValidUTF8(s, "")), " ")
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// searchedLocations lists the locations once each, in a fixed order.
func searchedLocations(locations []string) []string {
	all := Locations()
	if len(locations) == 0 {
		return all
	}
	return slices.DeleteFunc(all, func(l string) bool { return !slices.Contains(locations, l) })
}

// scopeWarnings returns what the reader must know about the search. The texts are
// fixed, with at most a count, so their size is bounded.
func scopeWarnings(scan scanReport, opts CardOptions, skipped int) []string {
	searched := searchedLocations(opts.Locations)
	crossRepo := slices.Contains(searched, LocationCrossRepo)
	warnings := []string{}
	if opts.ConfigFailed {
		warnings = append(warnings, "the config could not be loaded; default ranking was used")
	}
	if crossRepo && scan.crossRepoFailed {
		warnings = append(warnings, "the workspace config could not be read; cross-repo was not searched")
	}
	if crossRepo && scan.crossRepoCapped {
		warnings = append(warnings, fmt.Sprintf("a cross-repo knowledge base reached the scan limit of %d entries; there may be more matches", maxScanEntries))
	}
	if slices.Contains(searched, LocationWorkspace) && scan.workspaceCapped {
		warnings = append(warnings, fmt.Sprintf("workspace reached the scan limit of %d entries; there may be more matches", maxScanEntries))
	}
	if skipped > 0 {
		warnings = append(warnings, fmt.Sprintf("matching entries skipped: %d, outside the knowledge base, or without a usable id", skipped))
	}
	return warnings
}

// fitCards renders as many cards as fit budget and returns how many it used.
func fitCards(scope scopeCard, cards []entryCard, budget int, asJSON bool) ([]byte, int, error) {
	rendered := make([][]byte, len(cards))
	for i, c := range cards {
		rendered[i] = renderCard(c, asJSON)
	}

	// needed is the smallest budget that a form tried below would have met.
	needed := 0
	fits := func(out []byte) bool {
		size := skillrender.Estimate(string(out))
		if needed == 0 || size < needed {
			needed = size
		}
		return size <= budget
	}

	scopes := []scopeCard{scope}
	if n := len(scope.Warnings); n > 0 {
		short := scope
		short.Warnings = []string{fmt.Sprintf("warnings hidden: %d; raise the budget to see them", n)}
		scopes = append(scopes, short)
	}
	for _, s := range scopes {
		assemble := func(entries [][]byte) []byte {
			s.Omitted = s.Matching - len(entries)
			return renderOutput(s, entries, asJSON)
		}
		if len(cards) == 0 {
			if out := assemble(nil); fits(out) {
				return out, 0, nil
			}
			continue
		}
		if fits(assemble(rendered[:1])) {
			// A card adds more bytes than a smaller omitted count saves, so size
			// grows with every card and the first that does not fit ends the list.
			n := 1 + sort.Search(len(cards)-1, func(i int) bool { return !fits(assemble(rendered[:i+2])) })
			return assemble(rendered[:n]), n, nil
		}
		first, ok := cutCard(cards[0], func(c entryCard) bool {
			return fits(assemble([][]byte{renderCard(c, asJSON)}))
		})
		if ok {
			return assemble([][]byte{renderCard(first, asJSON)}), 1, nil
		}
	}
	return nil, 0, fmt.Errorf("the best match does not fit in %d tokens even without its title and description; it needs --budget-tokens %d", budget, needed)
}

// cutCard shortens the description, and then the title, to the longest prefix
// that fits. ok is false when the card does not fit with both cut to nothing.
func cutCard(card entryCard, fits func(entryCard) bool) (cut entryCard, ok bool) {
	for _, field := range []struct {
		name string
		text *string
	}{{"description", &card.Description}, {"title", &card.Title}} {
		if *field.text == "" {
			continue
		}
		runes := []rune(*field.text)
		card.Cut = append(card.Cut, field.name)
		keep := func(n int) entryCard {
			*field.text = strings.TrimRight(string(runes[:n]), " ") + cutMark
			return card
		}
		if n := sort.Search(len(runes), func(n int) bool { return !fits(keep(n)) }); n > 0 {
			return keep(n - 1), true
		}
		keep(0)
	}
	return card, false
}

func renderOutput(scope scopeCard, entries [][]byte, asJSON bool) []byte {
	var b bytes.Buffer
	if asJSON {
		b.WriteString(`{"scope":`)
		b.Write(compactJSON(scope))
		b.WriteString(`,"entries":[`)
		b.Write(bytes.Join(entries, []byte(",")))
		b.WriteString("]}\n")
		return b.Bytes()
	}
	fmt.Fprintf(&b, "scope: locations=%s matching=%d omitted=%d\n",
		strings.Join(scope.Locations, ","), scope.Matching, scope.Omitted)
	for _, w := range scope.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	for _, e := range entries {
		b.WriteByte('\n')
		b.Write(e)
	}
	return b.Bytes()
}

func renderCard(c entryCard, asJSON bool) []byte {
	if asJSON {
		return compactJSON(c)
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s\n", c.ID)
	for _, field := range []struct{ name, text string }{{"title", c.Title}, {"description", c.Description}} {
		if field.text == "" {
			continue
		}
		text := field.text
		if slices.Contains(c.Cut, field.name) {
			text = strings.TrimSuffix(text, cutMark) + textCutMark
		}
		fmt.Fprintf(&b, "  %s: %s\n", field.name, text)
	}
	fmt.Fprintf(&b, "  memory_type=%s lifecycle=%s stale=%t trust=%s classification=%s\n",
		c.MemoryType, c.Lifecycle, c.Stale, c.TrustTier, c.Classification)
	return b.Bytes()
}

// compactJSON encodes v without HTML escaping, which would spend budget on
// characters no HTML reader sees. Neither card type has a field that can fail.
func compactJSON(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}
