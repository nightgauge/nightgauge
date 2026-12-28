package stages

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/nightgauge/nightgauge/internal/preflight"
)

// "Has no `X`" and "still reads `X`" (#4439): neither asks the diff to add X.
var (
	// acHasNoRE and acStillUsesRE match the words that govern the span after them.
	// Group 1 is the words.
	acHasNoRE     = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])((?:has|have)[\s*_]+no)(?:$|[^\pL\pN-])`)
	acStillUsesRE = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(still[\s*_]+(?:[a-z]+ly\s+)?(?:reads?|uses?|calls?))(?:$|[^\pL\pN-])`)
	// acGovernedJoinRE matches what joins two spans of one list, a noun after the
	// first included ("`X` key or `Y`"). acGovernedEndRE matches what follows a span
	// that has no predicate of its own ("and `Y` is logged" has one).
	acGovernedJoinRE = regexp.MustCompile(`(?i)^(?:\s+[\w-]+)?\s*(?:,|,?\s*\b(?:and|n?or)\b)\s*(?:(?:the|any|an?|no)\s+)?$`)
	acGovernedEndRE  = regexp.MustCompile(`(?i)^(?:\s+[\w-]+)?\s*(?:$|[.,;:)]|\b(?:and|n?or|in|from)\b)`)
	// acHasNoDirectRE matches "has no" with the span directly after it.
	acHasNoDirectRE = regexp.MustCompile(`(?i)^(?:has|have)[\s*_]+no[\s*_]+$`)
	// acHasNoWholeRE matches the end of a statement about the whole file. "In",
	// "outside" and other words after the span may narrow it.
	acHasNoWholeRE = regexp.MustCompile(`(?i)^(?:\s+[\w-]+)?\s*(?:$|[.;](?:\s|$)|,?\s*\b(?:and|n?or|but)\b)`)
	// acHasNoTailRE matches the last member of a list that ", and" splits off.
	acHasNoTailRE = regexp.MustCompile("(?i)^\\s*(?:no\\s+)?`[^`]+`(?:\\s+[\\w-]+)?[\\s.]*$")
	// acHasNoLeadRE matches the only words that may stand before the file in a plain
	// statement. Others make it a condition ("warns if"), a report ("the linter says
	// that") or a statement about something else ("`D` in `F`").
	acHasNoLeadRE = regexp.MustCompile(`(?i)^[\s*_]*(?:(?:ensure|make sure|confirm)\s+(?:that\s+)?)?(?:the\s+)?(?:(?:file|page|document|script)\s+)?[*_]*$`)
	// acNounEndRE matches the text after a span that ends the clause, with at most one
	// noun before the end ("`X` key").
	acNounEndRE = regexp.MustCompile(`^(?:\s+[\w-]+)?\s*$`)
)

// acGovernedSpans returns, for each match of re outside code spans and double
// quotation marks, the start of the match and the indexes in spans of the code
// spans it governs: the next one in the same phrase and those listed with it.
func acGovernedSpans(c acClause, spans [][4]int, re *regexp.Regexp) (starts []int, governed [][]int) {
	for _, m := range re.FindAllStringSubmatchIndex(c.Raw, -1) {
		if acInSpan(spans, m[2]) || acInRanges(c.RawQuoted, m[2]) {
			continue
		}
		first := slices.IndexFunc(spans, func(sp [4]int) bool { return sp[0] >= m[3] })
		if first < 0 {
			continue
		}
		gap := c.Raw[m[3]:spans[first][0]]
		if acUnchangedBreakRE.MatchString(gap) || acNoLongerBreakRE.MatchString(gap) {
			continue
		}
		// "has no prompt and runs `X`": the span has another verb.
		if j := acQualifierJoinRE.FindStringIndex(gap); j != nil &&
			(acJoinedVerbRE.MatchString(gap[j[1]:]) || preflight.ACAsksAddition(gap[j[1]:])) {
			continue
		}
		list := []int{first}
		for i := first + 1; i < len(spans); i++ {
			join := c.Raw[spans[i-1][1]:spans[i][0]]
			if !acGovernedJoinRE.MatchString(join) ||
				!acOrRE.MatchString(join) && !acGovernedEndRE.MatchString(c.Raw[spans[i][1]:]) {
				break
			}
			list = append(list, i)
		}
		starts, governed = append(starts, m[2]), append(governed, list)
	}
	return starts, governed
}

// acEndsInHasNo reports whether c ends in the list that "has no" governs.
func acEndsInHasNo(c acClause) bool {
	spans := acCodeSpans(c.Raw)
	_, governed := acGovernedSpans(c, spans, acHasNoRE)
	return slices.ContainsFunc(governed, func(list []int) bool {
		return acNounEndRE.MatchString(c.Raw[spans[list[len(list)-1]][1]:])
	})
}

// acWithoutHasNo returns c without the spans "has no" governs, for the rules that look
// for a named test: "`p.go` has no `TestFoo`" does not ask for one.
func acWithoutHasNo(c acClause) acClause {
	if c.AfterHasNo {
		return parseACClause("")
	}
	spans := acCodeSpans(c.Raw)
	_, governed := acGovernedSpans(c, spans, acHasNoRE)
	if len(governed) == 0 {
		return c
	}
	return acBlankSpans(c.Raw, spans, governed)
}

// acBlankSpans parses raw with the code spans of lists, indexes in spans, left blank.
func acBlankSpans(raw string, spans [][4]int, lists [][]int) acClause {
	masked := []byte(raw)
	for _, i := range slices.Concat(lists...) {
		copy(masked[spans[i][0]:], strings.Repeat(" ", spans[i][1]-spans[i][0]))
	}
	return parseACClause(string(masked))
}

// acWithoutGoverned keeps the spans "has no" and "still reads" govern from the
// presence rules, which would ask the diff to add them (#4439). ok reports that r
// is the clause's result: unmet when a file is directly said to have no `X` and
// holds it, else no verdict. A clause that also asks for an addition is returned
// without those spans instead, so a missing addition is still unmet.
func acWithoutGoverned(c acClause, d *ACDiff) (rest acClause, r acResult, ok bool) {
	if c.AfterHasNo {
		return c, acResult{}, true
	}
	spans := acCodeSpans(c.Raw)
	starts, hasNo := acGovernedSpans(c, spans, acHasNoRE)
	for i, list := range hasNo {
		if held := acHasNoHeld(c, spans, starts[i], list, d); held.ok {
			return c, held, true
		}
	}
	_, still := acGovernedSpans(c, spans, acStillUsesRE)
	governed := append(hasNo, still...)
	if len(governed) == 0 {
		return c, acResult{}, false
	}
	if !preflight.ACAsksAddition(c.Raw) {
		return c, acResult{}, true
	}
	p := acBlankSpans(c.Raw, spans, governed)
	c.Tokens, c.Paths, c.Headings, c.Bounds, c.Globs = p.Tokens, p.Paths, p.Headings, p.Bounds, p.Globs
	return c, acResult{}, len(c.Tokens)+len(c.Headings)+len(c.Bounds)+len(c.Globs) == 0
}

// acHasNoHeld is unmet when "`F` has no `X`" is a plain statement about the file F
// and F holds a listed span. A symbol as the subject, a heading, a test that covers
// the statement, other words before the file and words that narrow it get no answer. Nor
// does a clause split off at ", and", which may continue a condition.
func acHasNoHeld(c acClause, spans [][4]int, at int, list []int, d *ACDiff) acResult {
	subject := list[0] - 1
	if subject < 0 || strings.TrimSpace(c.Raw[spans[subject][1]:at]) != "" ||
		c.AfterAnd || !acHasNoLeadRE.MatchString(c.Raw[:spans[subject][0]]) ||
		len(c.Headings) > 0 || acNegCoverRE.MatchString(c.Prose) ||
		!acHasNoWholeRE.MatchString(c.Raw[spans[list[len(list)-1]][1]:]) {
		return acResult{}
	}
	text := func(i int) string { return strings.TrimSpace(acSpanContent(c.Raw[spans[i][2]:spans[i][3]])) }
	p := text(subject)
	if f := d.Files[p]; !acIsPath(p) || f != nil && f.Status == "deleted" {
		return acResult{}
	}
	if !acHasNoDirectRE.MatchString(c.Raw[at:spans[list[0]][0]]) {
		return acResult{}
	}
	lines, ok := d.lines(p)
	if !ok {
		return acResult{}
	}
	for _, i := range list {
		tok := text(i)
		if tok == "" {
			continue
		}
		holds := acHoldsSpan(tok)
		if acNameSpanRE.MatchString(tok) {
			holds = acHoldsLiteral(tok) // `timeout` is not in "retryTimeout"
		}
		if n := slices.IndexFunc(lines, holds); n >= 0 {
			return acAnswer(ACUnmet, fmt.Sprintf("`%s` still present at `%s:%d`", tok, p, n+1), p)
		}
	}
	return acResult{}
}
