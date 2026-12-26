// Deterministic acceptance-criteria reconciliation (#193 / Issue #3003).
//
// `preflight ac-reconcile` was spec'd, documented (docs/CONTEXT_ARCHITECTURE.md
// §ac-reconcile-{N}.json), phase-registered, and invoked by feature-planning —
// but never implemented in the binary, so every run silently lost the
// deterministic short-circuit ("unknown command" swallowed by `|| echo`).
//
// This is the Go port of the SDK reconciler
// (packages/nightgauge-sdk/src/preflight/): parse Markdown checkbox ACs from
// the issue body, classify each via a first-match rule library evaluated
// against the working tree, and aggregate into a suggested route
// (verify-and-close / narrow-scope / standard). Zero LLM tokens; pure within
// a given body + working tree.
package preflight

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// AC classification values (per-criterion).
const (
	ACSatisfied    = "satisfied"
	ACPartial      = "partial"
	ACUnsatisfied  = "unsatisfied"
	ACUndetectable = "undetectable"
)

// Aggregate status values.
const (
	AggAllSatisfied    = "all-satisfied"
	AggMostlySatisfied = "mostly-satisfied"
	AggPartial         = "partial"
	AggUnsatisfied     = "unsatisfied"
	AggUndetectable    = "undetectable"
	AggNoACsDetected   = "no-acs-detected"
)

// MostlySatisfiedThreshold mirrors the SDK reconciler: ≥80% satisfied with
// zero unsatisfied aggregates to mostly-satisfied / narrow-scope.
const MostlySatisfiedThreshold = 0.8

// ACReconcileResult is the ac-reconcile-{N}.json schema (v1.0), stable and
// consumed by feature-planning via fixed jq paths (.aggregate_status,
// .suggested_route.approach, .suggested_route.focus_acs).
type ACReconcileResult struct {
	SchemaVersion      string                `json:"schema_version"`
	IssueNumber        int                   `json:"issue_number"`
	MainSHA            string                `json:"main_sha"`
	EvaluatedAt        string                `json:"evaluated_at"`
	AcceptanceCriteria []ReconciledCriterion `json:"acceptance_criteria"`
	AggregateStatus    string                `json:"aggregate_status"`
	SuggestedRoute     SuggestedRoute        `json:"suggested_route"`
	// ACFingerprint identifies the criteria this report was built from
	// (#2623); pr-create copies it into pr-{N}.json so a resumed run can
	// tell whether the issue's criteria changed after the PR opened.
	ACFingerprint string `json:"ac_fingerprint,omitempty"`
}

// CheckboxChecked is ReconciledCriterion.CheckboxState for a ticked box.
const CheckboxChecked = "checked"

// ReconciledCriterion is one acceptance criterion with its deterministic verdict.
type ReconciledCriterion struct {
	Index          int      `json:"index"`
	Text           string   `json:"text"`
	CheckboxState  string   `json:"checkbox_state"` // "checked" | "unchecked"; a partial-delivery re-run never scopes a checked one (#3460)
	RuleApplied    *string  `json:"rule_applied"`
	Classification string   `json:"classification"`
	Reason         string   `json:"reason"`
	Evidence       []string `json:"evidence"`
}

// SuggestedRoute tells the planner how to proceed.
type SuggestedRoute struct {
	Approach  string `json:"approach"` // "verify-and-close" | "narrow-scope" | "standard"
	FocusACs  []int  `json:"focus_acs"`
	Rationale string `json:"rationale"`
}

// acCriterion is a parsed acceptance criterion (checkbox or numbered item)
// before rule evaluation.
type acCriterion struct {
	index int
	text  string
	state string
}

// checkboxRE mirrors the SDK parser: `-`/`*` bullets, any indentation,
// `[ ]` / `[x]` / `[X]` states. Both parsers capture unbounded text and cap
// it in code at maxACText characters (see capACText).
var checkboxRE = regexp.MustCompile(`^[ \t]*[-*][ \t]+\[([ xX])\][ \t]+(.+?)[ \t]*$`)

// numberedRE matches a numbered list item (`1.` or `1)`) indented at most
// three spaces. Group 1 is the marker prefix, whose length is the item's
// content column; group 2 is the text. Numbered items count as criteria only
// inside an acceptance-criteria section (#2672), and one at or past the
// previous item's content column is a nested sub-step, not a criterion
// (see parseACs, #2684).
var numberedRE = regexp.MustCompile(`^([ ]{0,3}\d{1,3}[.)][ \t]+)(.+?)[ \t]*$`)

// leadingBoxRE matches an optional `[ ]` / `[x]` at the start of a
// numbered item's text.
var leadingBoxRE = regexp.MustCompile(`^\[([ xX])\][ \t]+(.+)$`)

// acFenceRE matches a code-fence line: optional indent, then a run of three
// or more backticks or tildes, as acparse's fenceRe and
// internal/docs/checklinks.go do. Lines inside a fence are example text:
// a `#` comment there is not a heading and a `1.` line is not a criterion.
var acFenceRE = regexp.MustCompile("^[ \\t]*(`{3,}|~{3,})(.*)$")

// acFence is the open code fence's opener: its character and run length; a
// zero length means no fence is open. Per CommonMark, only a line holding a
// run of the same character at least as long as the opener, followed by
// whitespace alone, closes it; any other fence-like line inside is content
// (#2727). The SDK's FenceState mirrors this.
type acFence struct {
	char byte
	n    int
}

// step advances the fence state over line and reports whether line opens or
// closes a fence.
func (f *acFence) step(line string) bool {
	m := acFenceRE.FindStringSubmatch(strings.TrimRight(line, "\r"))
	if m == nil {
		return false
	}
	if f.n == 0 {
		f.char, f.n = m[1][0], len(m[1])
		return true
	}
	if m[1][0] == f.char && len(m[1]) >= f.n && strings.TrimSpace(m[2]) == "" {
		f.n = 0
		return true
	}
	return false
}

// headingRE matches an ATX Markdown heading and captures its level marks
// and text.
var headingRE = regexp.MustCompile(`^[ ]{0,3}(#{1,6})[ \t]+(.*?)[ \t#]*$`)

// detailsOpenRE matches a line that opens a collapsed <details> block,
// where issue refinement archives the original body; its checkboxes are
// not live criteria (#2655). The tag must start a line, so a criterion that
// mentions `<details>` inline does not swallow the criteria after it (#2672).
var detailsOpenRE = regexp.MustCompile(`(?i)^[ \t]*<details\b`)

// detailsCloseRE matches the closing tag of a <details> block.
var detailsCloseRE = regexp.MustCompile(`(?i)</details>`)

// stripDetailsBlocks drops <details> blocks that open outside a fenced code
// block (``` or ~~~), from the opening line through the </details> that
// closes it, counting nested <details> so an archive holding an archive is
// dropped whole (#2655); text after the closing tag on that line is kept.
// A block with no closing tag is kept whole. A <details> line inside a fence is example text, not
// an archive (#2679). The SDK's stripDetailsBlocks mirrors this.
func stripDetailsBlocks(lines []string) []string {
	out := make([]string, 0, len(lines))
	var fence acFence
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if fence.step(line) || fence.n > 0 || !detailsOpenRE.MatchString(line) {
			out = append(out, line)
			continue
		}
		end, depth := -1, 0
		for j := i; j < len(lines) && end < 0; j++ {
			if j > i && detailsOpenRE.MatchString(lines[j]) {
				depth++
			} else if j == i {
				depth = 1
			}
			depth -= len(detailsCloseRE.FindAllStringIndex(lines[j], -1))
			if depth <= 0 {
				end = j
			}
		}
		if end < 0 {
			out = append(out, line)
			continue
		}
		closes := detailsCloseRE.FindAllStringIndex(lines[end], -1)
		if rest := lines[end][closes[len(closes)-1][1]:]; strings.TrimSpace(rest) != "" {
			out = append(out, rest)
		}
		i = end
	}
	return out
}

// bulletRE matches a plain bullet item (`-`, `*` or `+`) indented at most
// three spaces. Group 1 is the marker prefix (the item's content column),
// group 2 the text. Plain bullets count as criteria only inside a criteria
// section (#2906); checkbox bullets are matched by checkboxRE first.
var bulletRE = regexp.MustCompile(`^([ ]{0,3}[-*+][ \t]+)(.+?)[ \t]*$`)

// emptyBoxRE matches bullet text that is only a checkbox, which checkboxRE
// rejects for want of text; it is not a plain bullet item either.
var emptyBoxRE = regexp.MustCompile(`^\[[ xX]\][ \t]*$`)

// listMarkerRE matches any list-item line at any indentation. A line it
// matches is never a wrapped continuation of the item above.
var listMarkerRE = regexp.MustCompile(`^[ \t]*(\d{1,3}[.)]|[-*+])[ \t]+\S`)

// listPrefixRE matches a list line's indentation, marker and the whitespace
// after it: the text a sub-bullet loses when it joins its checkbox (#2972).
var listPrefixRE = regexp.MustCompile(`^[ \t]*(\d{1,3}[.)]|[-*+])[ \t]+`)

// acSectionNames are the headings, matched whole, that open a criteria
// section besides any heading containing "acceptance criteria" (#2906
// ADR-001). A whole-heading match keeps "Post-merge verification notes" from
// opening one.
var acSectionNames = map[string]bool{
	"acceptance":         true,
	"verification":       true,
	"done when":          true,
	"definition of done": true,
}

// isACSectionHeading reports whether a heading's text opens a criteria
// section: it contains "acceptance criteria", or, lowercased with a trailing
// `:` removed, equals one of acSectionNames. The SDK mirrors this.
func isACSectionHeading(text string) bool {
	t := strings.ToLower(strings.TrimSpace(text))
	if strings.Contains(t, "acceptance criteria") {
		return true
	}
	t = strings.TrimSpace(strings.TrimRight(t, ":# \t"))
	return acSectionNames[t]
}

// maxACText caps criterion text in runes. The SDK caps the same number of
// code points, so both parsers keep the same criteria and the same text.
const maxACText = 4096

// capACText truncates s to maxACText runes without splitting a character.
func capACText(s string) string {
	n := 0
	for i := range s {
		if n == maxACText {
			return s[:i]
		}
		n++
	}
	return s
}

// parseACs extracts acceptance criteria from an issue body in document
// order: checkbox bullets anywhere, plus numbered and plain bulleted items
// inside a criteria section (see isACSectionHeading). It ignores <details>
// blocks (see stripDetailsBlocks), fenced code blocks and repeated criteria.
// State is informational — satisfaction is verified against the working
// tree, not the box; an item without a box is unchecked.
//
// A list line indented to the content column of the section item above it
// (`1. Do X:` then `   1. sub`) continues that item under CommonMark, so it
// is a sub-step and not a criterion. The column ends at a heading, or at a
// non-blank line indented less than it that is not a section item. A
// non-blank line that is not a list item, indented at or past the column
// and directly under the item's text (no blank line or sub-step between),
// is a wrapped continuation and joins the item's text (#2906).
//
// A checkbox line opens a checkbox column: the column of its `[`. A plain or
// numbered list line (not a checkbox) indented at or past that column, at any
// depth and across blank lines, is part of the checkbox criterion: its text,
// marker removed, joins the criterion with one space (#2972). The column ends
// at a heading, a fence, a new checkbox, or a non-blank line indented less.
//
// A non-blank, non-list line indented past the checkbox line's own indent and
// directly under it (no blank line between) is a wrapped continuation: its
// text joins the criterion with one space (#3297).
//
// A prose line ending in `:` (not HTML or a table row) is a lead-in (#4256)
// when it follows the open section's first criterion, or precedes it in a
// heading block that holds a checkbox (#4265): plain and numbered bullets
// after it are reference material, not criteria. Checkboxes still count, and
// only a heading ends the lead-in, not a blank line or later prose.
func parseACs(body string) []acCriterion {
	var out []acCriterion
	seen := map[string]bool{}
	sectionLevel := 0 // heading level of the open AC section; 0 = none
	var fence acFence
	itemCol := 0  // content column of the open section item; 0 = none
	joinIdx := -1 // index in out of the item a wrapped line joins; -1 = none
	boxCol := 0   // content column of the open checkbox criterion
	boxIdx := -1  // index in out of the checkbox a sub-bullet joins; -1 = none
	// proseIdx is the checkbox a wrapped prose line joins (#3297): set with
	// boxIdx, ended by a blank line, list item, heading or fence. boxIndent is
	// that checkbox line's own leading indent; a continuation is deeper.
	proseIdx, boxIndent := -1, 0
	// leadIn is set by a prose lead-in (`Closed file list:`) once the open
	// section has a criterion (sawCriterion) or when its heading block holds a
	// checkbox (blockHasBox); the plain and numbered bullets under it are
	// reference material, not criteria (#4256, #4265). A heading resets all.
	leadIn, sawCriterion, blockHasBox := false, false, false
	lines := stripDetailsBlocks(strings.Split(body, "\n"))
	for i, line := range lines {
		line = strings.TrimRight(line, "\r")
		if fence.step(line) {
			joinIdx, boxIdx, proseIdx = -1, -1, -1
			continue
		}
		if fence.n > 0 {
			continue
		}
		if h := headingRE.FindStringSubmatch(line); h != nil {
			level := len(h[1])
			if isACSectionHeading(h[2]) {
				sectionLevel = level
			} else if sectionLevel > 0 && level <= sectionLevel {
				sectionLevel = 0
			}
			itemCol, joinIdx, boxIdx, proseIdx = 0, -1, -1, -1
			leadIn, sawCriterion = false, false
			blockHasBox = sectionLevel > 0 && blockHasCheckbox(lines[i+1:])
			continue
		}
		checkbox := checkboxRE.FindStringSubmatch(line)
		lineIndent := len(line) - len(strings.TrimLeft(line, " \t"))
		if checkbox == nil && proseIdx >= 0 {
			if strings.TrimSpace(line) == "" || lineIndent <= boxIndent || listMarkerRE.MatchString(line) {
				proseIdx = -1
			} else {
				joined := capACText(out[proseIdx].text + " " + strings.TrimSpace(line))
				delete(seen, NormalizeACText(out[proseIdx].text))
				out[proseIdx].text = joined
				seen[NormalizeACText(joined)] = true
				continue
			}
		}
		if checkbox == nil && boxIdx >= 0 && strings.TrimSpace(line) != "" {
			if lineIndent < boxCol {
				boxIdx = -1
			} else if listMarkerRE.MatchString(line) {
				sub := strings.TrimSpace(listPrefixRE.ReplaceAllString(line, ""))
				if !emptyBoxRE.MatchString(sub) {
					joined := capACText(out[boxIdx].text + " " + sub)
					delete(seen, NormalizeACText(out[boxIdx].text))
					out[boxIdx].text = joined
					seen[NormalizeACText(joined)] = true
					continue
				}
			}
		}
		if checkbox != nil {
			boxCol = len(listPrefixRE.FindString(line))
			boxIdx, proseIdx, boxIndent = -1, -1, lineIndent
		}
		var item []string
		if sectionLevel > 0 && checkbox == nil {
			item = numberedRE.FindStringSubmatch(line)
			if item == nil {
				item = bulletRE.FindStringSubmatch(line)
				// An empty checkbox (`- [ ]`) is not a plain bullet.
				if item != nil && emptyBoxRE.MatchString(item[2]) {
					item = nil
				}
			}
			// A marker with only whitespace after it is not an item: the SDK
			// matches against the right-trimmed line and misses it (#2684).
			if item != nil && strings.TrimSpace(item[2]) == "" {
				item = nil
			}
			if leadIn {
				item = nil
			}
		}
		trimmed := strings.TrimSpace(line)
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		if item != nil {
			if itemCol > 0 && indent >= itemCol {
				joinIdx = -1
				continue // a sub-step of the criterion above
			}
			itemCol = len(item[1])
		} else if trimmed == "" {
			joinIdx = -1
		} else if indent < itemCol {
			itemCol, joinIdx = 0, -1
		} else if checkbox == nil && joinIdx >= 0 && itemCol > 0 && !listMarkerRE.MatchString(line) {
			joined := out[joinIdx].text + " " + trimmed
			joined = capACText(joined)
			delete(seen, NormalizeACText(out[joinIdx].text))
			out[joinIdx].text = joined
			seen[NormalizeACText(joined)] = true
			continue
		} else if listMarkerRE.MatchString(line) {
			joinIdx = -1
		}
		var text, box string
		if checkbox != nil {
			box, text = checkbox[1], checkbox[2]
		} else if item != nil {
			box, text = " ", item[2]
			if b := leadingBoxRE.FindStringSubmatch(text); b != nil {
				box, text = b[1], b[2]
			}
		} else {
			if sectionLevel > 0 && checkbox == nil && (sawCriterion || blockHasBox) && isACLeadIn(trimmed) {
				leadIn = true
			}
			continue
		}
		joinIdx = -1
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		text = capACText(text)
		key := NormalizeACText(text)
		if sectionLevel > 0 {
			sawCriterion = true
		}
		if seen[key] {
			if checkbox != nil {
				for i := range out {
					if NormalizeACText(out[i].text) == key {
						boxIdx, proseIdx = i, i
						break
					}
				}
			}
			continue
		}
		seen[key] = true
		state := "unchecked"
		if box != " " {
			state = CheckboxChecked
		}
		if item != nil {
			joinIdx = len(out)
		}
		if checkbox != nil {
			boxIdx, proseIdx = len(out), len(out)
		}
		out = append(out, acCriterion{index: len(out), text: text, state: state})
	}
	return out
}

// blockHasCheckbox reports whether lines, which start just after a heading,
// hold a checkbox with text before the next heading, outside code fences
// (#4265). The SDK's blockHasCheckbox mirrors this.
func blockHasCheckbox(lines []string) bool {
	var fence acFence
	for _, line := range lines {
		line = strings.TrimRight(line, "\r")
		if fence.step(line) || fence.n > 0 {
			continue
		}
		if headingRE.MatchString(line) {
			return false
		}
		// checkboxRE can match a box followed only by spaces; the SDK's cannot.
		if m := checkboxRE.FindStringSubmatch(line); m != nil && strings.TrimSpace(m[2]) != "" {
			return true
		}
	}
	return false
}

// isACLeadIn reports whether a trimmed prose line has the shape of one that
// introduces reference bullets (`Closed file list:`) rather than criteria
// (#4256, #3947): it ends in a colon and is not HTML or a table row. parseACs
// decides whether its position makes it a lead-in.
func isACLeadIn(trimmed string) bool {
	return strings.HasSuffix(trimmed, ":") &&
		!strings.HasPrefix(trimmed, "<") && !strings.HasPrefix(trimmed, "|")
}

// acRule is one entry in the first-match rule library. applies returns
// extracted params (nil = rule does not apply); evaluate classifies against
// the working tree.
type acRule struct {
	name     string
	applies  func(text string) map[string]string
	evaluate func(workdir string, extracted map[string]string) (classification, reason string, evidence []string)
}

// acRules mirrors the SDK registry order — first applicable rule wins,
// most-specific first.
func acRules() []acRule {
	return []acRule{
		workflowJobNamedRule(),
		branchProtectionRule(),
		npmScriptDefinedRule(),
		docSectionPresentRule(),
		grepForSymbolRule(),
		fileExistsRule(),
	}
}

// ReconcileACs runs the deterministic reconciliation and returns the report.
func ReconcileACs(workdir string, issueNumber int, issueBody string) *ACReconcileResult {
	acs := parseACs(issueBody)
	rules := acRules()

	criteria := make([]ReconciledCriterion, 0, len(acs))
	for _, ac := range acs {
		rc := ReconciledCriterion{
			Index:          ac.index,
			Text:           ac.text,
			CheckboxState:  ac.state,
			Classification: ACUndetectable,
			Reason:         "No rule matched the acceptance-criterion text",
			Evidence:       []string{},
		}
		for _, rule := range rules {
			extracted := rule.applies(ac.text)
			if extracted == nil {
				continue
			}
			name := rule.name
			rc.RuleApplied = &name
			rc.Classification, rc.Reason, rc.Evidence = rule.evaluate(workdir, extracted)
			if rc.Evidence == nil {
				rc.Evidence = []string{}
			}
			break
		}
		criteria = append(criteria, rc)
	}

	status, route := deriveAggregate(criteria)

	return &ACReconcileResult{
		SchemaVersion:      "1.0",
		IssueNumber:        issueNumber,
		MainSHA:            resolveMainSHA(workdir),
		EvaluatedAt:        time.Now().UTC().Format(time.RFC3339),
		AcceptanceCriteria: criteria,
		AggregateStatus:    status,
		SuggestedRoute:     route,
		ACFingerprint:      ACFingerprint(issueBody),
	}
}

// WriteACReconcile serializes the report to outPath (creating parent dirs).
func WriteACReconcile(result *ACReconcileResult, outPath string) error {
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal ac-reconcile report: %w", err)
	}
	if dir := filepath.Dir(outPath); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create output dir: %w", err)
		}
	}
	if err := os.WriteFile(outPath, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write ac-reconcile report: %w", err)
	}
	return nil
}

// deriveAggregate maps per-AC classifications to the aggregate status and
// suggested route. Mirrors the SDK's deriveAggregate exactly.
func deriveAggregate(criteria []ReconciledCriterion) (string, SuggestedRoute) {
	if len(criteria) == 0 {
		return AggNoACsDetected, SuggestedRoute{
			Approach:  "standard",
			FocusACs:  []int{},
			Rationale: "No acceptance criteria detected in issue body",
		}
	}

	counts := map[string]int{}
	for _, c := range criteria {
		counts[c.Classification]++
	}
	total := len(criteria)

	if counts[ACSatisfied] == total {
		return AggAllSatisfied, SuggestedRoute{
			Approach:  "verify-and-close",
			FocusACs:  []int{},
			Rationale: "All acceptance criteria satisfied — verify and close without further work",
		}
	}
	if counts[ACUnsatisfied] == total {
		focus := make([]int, 0, total)
		for _, c := range criteria {
			focus = append(focus, c.Index)
		}
		return AggUnsatisfied, SuggestedRoute{
			Approach:  "standard",
			FocusACs:  focus,
			Rationale: "No acceptance criteria satisfied — implement the full plan",
		}
	}
	if counts[ACUndetectable] == total {
		// Focus EVERY criterion, exactly as the all-unsatisfied branch above
		// does (#1011). This branch used to hand back an empty list, which made
		// all-undetectable the only aggregate with criteria present that told
		// the planner to focus on nothing.
		//
		// The polarity was backwards. "None of these could be evaluated" is the
		// MAXIMUM-uncertainty case: there is no evidence any of them is done, so
		// every one is in scope. Emptying the list reads to the planner as "no
		// criteria need attention" — indistinguishable from all-satisfied, which
		// is the one state that legitimately focuses nothing.
		focus := make([]int, 0, total)
		for _, c := range criteria {
			focus = append(focus, c.Index)
		}
		return AggUndetectable, SuggestedRoute{
			Approach:  "standard",
			FocusACs:  focus,
			Rationale: fmt.Sprintf("%d criterion/criteria found, none deterministically evaluable — plan against all %d", total, total),
		}
	}

	focus := make([]int, 0, total)
	for _, c := range criteria {
		if c.Classification != ACSatisfied {
			focus = append(focus, c.Index)
		}
	}
	ratio := float64(counts[ACSatisfied]) / float64(total)
	if ratio >= MostlySatisfiedThreshold && counts[ACUnsatisfied] == 0 {
		return AggMostlySatisfied, SuggestedRoute{
			Approach:  "narrow-scope",
			FocusACs:  focus,
			Rationale: fmt.Sprintf("%d/%d criteria satisfied — narrow plan scope to the remaining %d", counts[ACSatisfied], total, len(focus)),
		}
	}
	return AggPartial, SuggestedRoute{
		Approach:  "standard",
		FocusACs:  focus,
		Rationale: fmt.Sprintf("%d/%d criteria satisfied; remaining work warrants standard plan", counts[ACSatisfied], total),
	}
}

// resolveMainSHA returns `git rev-parse main` (falling back to origin/main,
// then HEAD) in workdir, or "unknown" — worktrees may lack a local main ref.
func resolveMainSHA(workdir string) string {
	for _, ref := range []string{"main", "origin/main", "HEAD"} {
		cmd := exec.Command("git", "rev-parse", "--short=10", ref)
		cmd.Dir = workdir
		out, err := cmd.Output()
		if err == nil {
			if sha := strings.TrimSpace(string(out)); sha != "" {
				return sha
			}
		}
	}
	return "unknown"
}

// ---------------------------------------------------------------------------
// Rule library (Go port of packages/nightgauge-sdk/src/preflight/ac-rules/).
// ---------------------------------------------------------------------------

// acFilePathPattern matches one file path, bare or in a matched pair of backticks:
// group 1 is the backticked path, group 2 the bare one.
const acFilePathPattern = "(?:`(" + acPathPattern + ")`|(" + acPathPattern + "))"

const acPathPattern = `[A-Za-z0-9_./-]+\.(?:md|ts|tsx|js|jsx|json|sh|ya?ml|toml|go|py|rs)`

// acFileStatementREs are the only two whole-criterion forms the file rule
// accepts (#4265): "[[new] file] P exists/[is] present/[is] created/[is] added" and
// "[add/create] [a/the] new file P". The list is closed. The SDK's
// FILE_STATEMENT_RES mirrors it.
var acFileStatementREs = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^(?:(?:new[ \t]+)?file[ \t]+)?` + acFilePathPattern +
		`[ \t]+(?:exists|(?:is[ \t]+)?(?:present|created|added))\.?$`),
	regexp.MustCompile(`(?i)^(?:(?:adds?|creates?)[ \t]+)?(?:(?:a|the)[ \t]+)?new[ \t]+file[ \t]+` +
		acFilePathPattern + `\.?$`),
}

// fileExistsPath returns the path of a criterion that is, as a whole, a plain
// statement that one file exists or is created (see acFileStatementREs), or
// "" for any other wording.
func fileExistsPath(text string) string {
	for _, re := range acFileStatementREs {
		if m := re.FindStringSubmatch(text); m != nil {
			return m[1] + m[2] // only one alternative captures
		}
	}
	return ""
}

// findFilesByBasename walks workdir (skipping acExcludedDirs) for regular
// files named base, stopping once limit matches are found.
func findFilesByBasename(workdir, base string, limit int) []string {
	var found []string
	_ = filepath.WalkDir(workdir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != workdir && acExcludedDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != base {
			return nil
		}
		rel, relErr := filepath.Rel(workdir, path)
		if relErr != nil {
			rel = path
		}
		found = append(found, filepath.ToSlash(rel))
		if len(found) >= limit {
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// fileExistsRule checks a file when the whole criterion is a plain existence
// or creation statement (see fileExistsPath); every other wording that names
// a path is left to the model's diff check (#4265). Only an exact path
// with a directory component that is absent is unsatisfied; a bare basename
// is resolved by searching the tree, and none or several matches leave the
// criterion undetectable for the model's diff check (#3269).
func fileExistsRule() acRule {
	return acRule{
		name: "file-exists",
		applies: func(text string) map[string]string {
			path := fileExistsPath(text)
			if path == "" {
				return nil
			}
			return map[string]string{"path": path}
		},
		evaluate: func(workdir string, x map[string]string) (string, string, []string) {
			target := x["path"]
			if strings.Contains(target, "/") {
				if _, err := os.Stat(filepath.Join(workdir, target)); err == nil {
					return ACSatisfied, "File present: " + target, []string{target}
				}
				return ACUnsatisfied, "File not found: " + target, nil
			}
			found := findFilesByBasename(workdir, target, 2)
			switch len(found) {
			case 1:
				return ACSatisfied, "File present: " + found[0], found
			case 0:
				return ACUndetectable, "No file named " + target + " in the working tree", nil
			default:
				return ACUndetectable, "Several files named " + target + " in the working tree", nil
			}
		},
	}
}

var (
	acDeclRE       = regexp.MustCompile(`(?i)\b(?:function|class|const|interface|type|method)\s+` + "`?" + `([A-Za-z_][A-Za-z0-9_]*)`)
	acBacktickRE   = regexp.MustCompile("`([A-Za-z_][A-Za-z0-9_]{2,})`")
	acSymbolVerbRE = regexp.MustCompile(`(?i)\b(added|implemented|exported|defined|introduced)\b`)

	acExcludedDirs = map[string]bool{
		"node_modules": true, "dist": true, "build": true, "out": true,
		".git": true, "coverage": true, ".nightgauge": true,
		".next": true, ".turbo": true,
	}
	acSourceExts = map[string]bool{
		".ts": true, ".tsx": true, ".js": true, ".jsx": true,
		".mjs": true, ".cjs": true, ".go": true, ".py": true, ".rs": true,
		// Values named in a criterion often live in scripts and config (#3312).
		".sh": true, ".bash": true, ".zsh": true, ".yml": true, ".yaml": true,
		".json": true, ".toml": true, ".sql": true,
	}
)

// acRemovalRE matches a criterion whose removal verb governs a named code span
// (#3385): "`X` is removed", "the `X` tests are removed", "`X` removed",
// "`X` no longer exists", "Delete `X`". A removal word elsewhere in the prose
// ("function `RemoveStale` is added", "a helper that drops expired rows is
// defined") does not make the criterion a removal request. acRemovalCoverRE
// marks prose where a test covers the removal ("`TestX` covers the deleted
// case"); it is matched with code spans stripped, so a span cannot veto it.
var (
	acRemovalRE = regexp.MustCompile("(?i)`[^`]+`\\s+(?:(?:tests?|functions?|methods?|helpers?|types?|symbols?|files?|cases?)\\s+)?(?:(?:(?:is|are|was|were|gets?|has been|have been|is being)\\s+)?(?:fully\\s+|also\\s+)?(?:removed|deleted|dropped|gone)|(?:(?:is|are|was|were|has been|have been)\\s+)?no longer (?:exists?|defined|present))\\b" +
		"|(?:^|[.;:]\\s*|\\band\\s+)(?:remove|delete|drop)s?\\s+(?:the\\s+)?(?:\\w+\\s+)?`")
	acRemovalCoverRE = regexp.MustCompile(`(?i)\b(?:covers?|pass(?:es)?|asserts?|verif(?:y|ies)|exercises?)\b`)
	acCodeSpanRE     = regexp.MustCompile("`[^`]*`")
)

// ACAsksRemoval reports whether a criterion asks for a named code span to be
// removed, by a removal verb ("`X` is removed") or a negated subject ("no `X`
// call remains", #4004). An imperative "Verify that" does not veto it. Such a criterion is met by the span's absence, so a presence check
// would answer it inverted. pr-create's diff judge shares this predicate.
func ACAsksRemoval(text string) bool {
	return (acRemovalRE.MatchString(text) || len(acNegatedRemovals(text)) > 0) && !acCoverVetoes(text)
}

// acImperativeRE matches an imperative "verify (that)" at a clause start: it
// addresses the reader, so it does not mark the criterion as describing a test
// (#4004: "Verify that no `X` call remains" is a removal).
var acImperativeRE = regexp.MustCompile(`(?i)(?:^|[.;:]\s*)` + acImperativeVerbs + `\s+(?:that\s+)?`)

// acImperativeVerbs is the reader-addressed lead shared by acImperativeRE and
// acNegatedRemovalRE ("Ensure no `X` remains").
const acImperativeVerbs = `(?:ensure|verify|confirm|check)`

// acCoverVetoes reports whether the prose says a test covers the removal
// ("`TestX` verifies `Y` is removed"), which is not itself a removal.
func acCoverVetoes(text string) bool {
	prose := acImperativeRE.ReplaceAllString(acCodeSpanRE.ReplaceAllString(text, ""), " ")
	return acRemovalCoverRE.MatchString(prose)
}

// ACRemovalSpans returns the code spans a removal criterion asks to remove:
// the span the removal verb governs plus the spans listed with it (#4264), in
// text order. "Add `TestNew` and remove `TestOld`" names only `TestOld`;
// "`A` and `B` are removed" names both. The list joins through ",", ", and" or
// " and" directly before a span, and stops at the first other word, so
// "`A` stays and `B` is deleted" names only `B`. A negated removal ("no `X`
// remains") names its first span. It returns nil when no removal matches.
func ACRemovalSpans(text string) []string {
	if !ACAsksRemoval(text) {
		return nil
	}
	loc := acRemovalRE.FindStringIndex(text)
	negated := loc == nil
	if negated {
		nl := acNegatedRemovals(text)
		if len(nl) == 0 {
			return nil
		}
		loc = nl[0]
	}
	m := text[loc[0]:loc[1]]
	if strings.HasSuffix(m, "`") {
		rest := text[loc[1]:]
		end := strings.IndexByte(rest, '`')
		if end < 0 {
			return nil
		}
		spans := []string{rest[:end]}
		rest = rest[end+1:]
		for !negated {
			sm := acSpanListNextRE.FindStringSubmatch(rest)
			if sm == nil {
				break
			}
			spans = appendUniqueSpan(spans, sm[1])
			rest = rest[len(sm[0]):]
		}
		return spans
	}
	start := strings.IndexByte(m, '`')
	end := strings.IndexByte(m[start+1:], '`')
	spans := []string{m[start+1 : start+1+end]}
	before := text[:loc[0]+start]
	for !negated {
		sm := acSpanListPrevRE.FindStringSubmatchIndex(before)
		if sm == nil {
			break
		}
		name := before[sm[2]:sm[3]]
		if !containsSpan(spans, name) {
			spans = append([]string{name}, spans...)
		}
		before = before[:sm[0]]
	}
	return spans
}

// acSpanListNextRE and acSpanListPrevRE step through a list of code spans
// joined only by separators, forwards and backwards.
var (
	acSpanListNextRE = regexp.MustCompile("^(?:\\s*,\\s*(?:and\\s+)?|\\s+and\\s+)`([^`]+)`")
	acSpanListPrevRE = regexp.MustCompile("`([^`]+)`(?:\\s*,\\s*(?:and\\s+)?|\\s+and\\s+)$")
)

func containsSpan(spans []string, s string) bool {
	for _, x := range spans {
		if x == s {
			return true
		}
	}
	return false
}

func appendUniqueSpan(spans []string, s string) []string {
	if containsSpan(spans, s) {
		return spans
	}
	return append(spans, s)
}

// ACAsksAddition reports whether a criterion, code spans aside, also asks for
// something to be added, so a removal check alone cannot decide it.
func ACAsksAddition(text string) bool {
	return acAdditionRE.MatchString(acCodeSpanRE.ReplaceAllString(text, ""))
}

var acAdditionRE = regexp.MustCompile(`(?i)\b(?:adds?|added|introduces?|introduced|creates?|created|defines?|defined|implements?|implemented)\b`)

// acPreservationRE matches a verb asking for something to stay as it is
// (#3423): "`X` keeps its value", "`X` remains", "the test still passes
// unchanged", "`X` is not modified", "does not change `X`". It is matched with
// code spans stripped, so a span cannot supply the verb.
var acPreservationRE = regexp.MustCompile(`(?i)\b(?:keeps?|kept|remains?|stays?|still pass(?:es)?|unchanged|untouched|(?:is|are) not (?:modified|changed|touched|edited)|do(?:es)? not change)\b`)

// acAbsenceRE marks prose asking for a span's absence ("remains absent", "no
// longer contains"): a preservation verb there keeps an absence, which the
// negative-content rules decide.
var acAbsenceRE = regexp.MustCompile(`(?i)\bno longer\b|\babsent\b|\bnot present\b|\bdoes(?: not|n't) (?:contain|include|mention|reference|exist)\b|\bcontains no\b|\breturns? no\b`)

// acNegatedRemovalRE matches a clause asking that no instance of a named span
// remain (#4004): "no `execSync` remains", "No `execSync` or `exec` call
// remains in `a.ts`", "no `execSync` call with an interpolated `gh` string
// remains". The gap is words and code spans only, so a comma, colon or dash
// ends the clause ("No change to `Y`: `X` remains" stays a preservation).
// An imperative ("Ensure no", "Verify that no") or "so that" may lead it.
// Group 1 is the gap, which acNegatedRemovals rejects when it starts a new
// clause ("no flag is added and `X` stays").
var acNegatedRemovalRE = regexp.MustCompile("(?i)(?:(?:^|[.;:,]\\s*)(?:" + acImperativeVerbs + "\\s+(?:that\\s+)?)?|\\b(?:and|but|so)\\s+(?:that\\s+)?)(?:no|nothing|none of)\\s+(?:\\w[\\w-]*\\s+){0,3}?`[^`]+`((?:\\s*(?:,|\\bor\\b|\\band\\b)\\s*`[^`]+`)*(?:\\s+(?:\\w[\\w-]*|`[^`]+`)){0,10}?)\\s+(?:remains?|stays?)\\b")

// acGapClauseRE finds what starts a new clause in a negated removal's gap:
// a clause conjunction, or a finite verb ("no flag is added and `X` stays").
var acGapClauseRE = regexp.MustCompile(`(?i)\b(?:but|so|while|is|are|was|were|be|been|has|have|had|gets?)\b`)

// acGapNounConjRE finds "and"/"or", which may join plain nouns in the subject
// ("no `X` call or wrapper remains") but not a new code-span subject.
var acGapNounConjRE = regexp.MustCompile(`(?i)\b(?:and|or)\b`)

// acGapLeadRE matches the code spans a negated subject lists ("`a` or `b`").
var acGapLeadRE = regexp.MustCompile("^(?:\\s*(?:,|\\bor\\b|\\band\\b)\\s*`[^`]+`)*")

// acNegatedRemovals returns the [start, end) offsets of each negated-removal
// clause in text; end is the end of its "remains"/"stays" verb.
func acNegatedRemovals(text string) [][]int {
	var out [][]int
	for _, m := range acNegatedRemovalRE.FindAllStringSubmatchIndex(text, -1) {
		gap := text[m[2]:m[3]]
		// Conjunctions joining the leading code spans are part of the subject.
		lead := acGapLeadRE.FindString(gap)
		raw := gap[len(lead):]
		rest := acCodeSpanRE.ReplaceAllStringFunc(raw, func(span string) string { return strings.Repeat(" ", len(span)) })
		if acGapClauseRE.MatchString(rest) {
			continue
		}
		if c := acGapNounConjRE.FindStringIndex(rest); c != nil && strings.Contains(raw[c[1]:], "`") {
			continue
		}
		out = append(out, m[:2])
	}
	return out
}

// ACAsksPreservation reports whether a criterion asks for a named code span to
// stay as it is (#3423). Such a criterion is met by the span being present and
// untouched, so a check for added content would answer it inverted. A
// removal-verb or absence criterion is never a preservation; a negated "no `X`
// remains" clause is excluded per clause (ACPreservationVerbs), so another
// clause keeps its preservation reading. pr-create's diff judge shares this
// predicate.
func ACAsksPreservation(text string) bool {
	if !strings.Contains(text, "`") || acAsksVerbRemoval(text) {
		return false
	}
	prose := acCodeSpanRE.ReplaceAllString(text, " ")
	return len(ACPreservationVerbs(text)) > 0 && !acAbsenceRE.MatchString(prose)
}

// acAsksVerbRemoval is ACAsksRemoval without the negated-subject form, which
// ACPreservationVerbs handles clause by clause.
func acAsksVerbRemoval(text string) bool {
	return acRemovalRE.MatchString(text) && !acCoverVetoes(text)
}

// ACPreservationVerbs returns the [start, end) byte offsets in text of each
// preservation verb outside a code span, so a caller can tell which span each
// one governs. A verb in a negated clause ("no `X` remains") asks for
// absence and is left out, so the other clauses keep their preservation.
func ACPreservationVerbs(text string) [][]int {
	masked := acCodeSpanRE.ReplaceAllStringFunc(text, func(m string) string { return strings.Repeat(" ", len(m)) })
	negated := map[int]bool{}
	for _, m := range acNegatedRemovals(text) {
		negated[m[1]] = true
	}
	var out [][]int
	for _, v := range acPreservationRE.FindAllStringIndex(masked, -1) {
		if !negated[v[1]] {
			out = append(out, v)
		}
	}
	return out
}

// grepForSymbolRule looks for a symbol the criterion says was added. A miss on a
// declared symbol ("function X") is unmet; a miss on a bare backticked span is
// undecided, because the span may be a value rather than a code symbol (#3312).
func grepForSymbolRule() acRule {
	return acRule{
		name: "grep-for-symbol",
		applies: func(text string) map[string]string {
			if !acSymbolVerbRE.MatchString(text) {
				return nil
			}
			// A removal criterion is met by the symbol's absence, so a
			// presence grep would answer it inverted (#3385).
			if ACAsksRemoval(text) {
				return nil
			}
			if m := acDeclRE.FindStringSubmatch(text); m != nil {
				return map[string]string{"symbol": m[1], "declared": "true"}
			}
			if m := acBacktickRE.FindStringSubmatch(text); m != nil {
				return map[string]string{"symbol": m[1]}
			}
			return nil
		},
		evaluate: func(workdir string, x map[string]string) (string, string, []string) {
			refs := findSymbolReferences(workdir, x["symbol"], 5)
			if len(refs) == 0 {
				if x["declared"] == "true" {
					return ACUnsatisfied, fmt.Sprintf("Symbol `%s` not found in workspace", x["symbol"]), nil
				}
				return ACUndetectable, fmt.Sprintf(
					"Symbol `%s` not found in the working tree; the span may be a value, not a code symbol",
					x["symbol"]), nil
			}
			return ACSatisfied, fmt.Sprintf("Symbol `%s` found in %d file(s)", x["symbol"], len(refs)), refs
		},
	}
}

// findSymbolReferences walks workdir source files for word-boundary matches.
func findSymbolReferences(workdir, symbol string, limit int) []string {
	symbolRE, err := regexp.Compile(`\b` + regexp.QuoteMeta(symbol) + `\b`)
	if err != nil {
		return nil
	}
	var results []string
	_ = filepath.WalkDir(workdir, func(path string, d os.DirEntry, err error) error {
		if err != nil || len(results) >= limit {
			if len(results) >= limit {
				return filepath.SkipAll
			}
			return nil
		}
		if d.IsDir() {
			if acExcludedDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !acSourceExts[filepath.Ext(d.Name())] {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil || info.Size() > 1024*1024 {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		if symbolRE.Match(data) {
			rel, relErr := filepath.Rel(workdir, path)
			if relErr != nil {
				rel = path
			}
			results = append(results, rel)
		}
		return nil
	})
	return results
}

var (
	acDocRE     = regexp.MustCompile(`(docs/[A-Za-z0-9_./-]+\.md|[A-Za-z0-9_/-]+\.md)`)
	acSectionRE = regexp.MustCompile("(?:section|heading|chapter)\\s+`([^`]+)`|##+\\s+([A-Za-z0-9 _-]{2,})")
	acDocVerbRE = regexp.MustCompile(`(?i)\b(documented|documentation)\b`)
)

func docSectionPresentRule() acRule {
	return acRule{
		name: "doc-section-present",
		applies: func(text string) map[string]string {
			if !acDocVerbRE.MatchString(text) {
				return nil
			}
			doc := acDocRE.FindStringSubmatch(text)
			if doc == nil {
				return nil
			}
			sec := acSectionRE.FindStringSubmatch(text)
			if sec == nil {
				return nil
			}
			section := strings.TrimSpace(sec[1])
			if section == "" {
				section = strings.TrimSpace(sec[2])
			}
			if section == "" {
				return nil
			}
			return map[string]string{"doc": doc[1], "section": section}
		},
		evaluate: func(workdir string, x map[string]string) (string, string, []string) {
			data, err := os.ReadFile(filepath.Join(workdir, x["doc"]))
			if err != nil {
				return ACUnsatisfied, "Doc file not found: " + x["doc"], nil
			}
			sectionRE, reErr := regexp.Compile(`(?im)^#+\s+` + regexp.QuoteMeta(x["section"]) + `\s*$`)
			if reErr != nil {
				return ACUndetectable, "Could not compile section pattern", nil
			}
			if sectionRE.Match(data) {
				return ACSatisfied, fmt.Sprintf("Section `%s` present in %s", x["section"], x["doc"]), []string{x["doc"]}
			}
			return ACUnsatisfied, fmt.Sprintf("Section `%s` not found in %s", x["section"], x["doc"]), nil
		},
	}
}

var acNpmRunRE = regexp.MustCompile("(?:`npm\\s+run\\s+([A-Za-z0-9:_-]+)`|\\bnpm\\s+run\\s+([A-Za-z0-9:_-]+)\\b|script\\s+`([A-Za-z0-9:_-]+)`)")

func npmScriptDefinedRule() acRule {
	return acRule{
		name: "npm-script-defined",
		applies: func(text string) map[string]string {
			m := acNpmRunRE.FindStringSubmatch(text)
			if m == nil {
				return nil
			}
			name := m[1]
			if name == "" {
				name = m[2]
			}
			if name == "" {
				name = m[3]
			}
			if name == "" {
				return nil
			}
			return map[string]string{"script": name}
		},
		evaluate: func(workdir string, x map[string]string) (string, string, []string) {
			matches := findPackageJSONScripts(workdir, x["script"])
			if len(matches) == 0 {
				return ACUnsatisfied, fmt.Sprintf("npm script `%s` not defined in any package.json", x["script"]), nil
			}
			return ACSatisfied, fmt.Sprintf("npm script `%s` defined in %d package.json file(s)", x["script"], len(matches)), matches
		},
	}
}

func findPackageJSONScripts(workdir, scriptName string) []string {
	var evidence []string
	_ = filepath.WalkDir(workdir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if acExcludedDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "package.json" {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil || info.Size() > 5*1024*1024 {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		var pkg struct {
			Scripts map[string]string `json:"scripts"`
		}
		if json.Unmarshal(data, &pkg) != nil {
			return nil
		}
		if _, ok := pkg.Scripts[scriptName]; ok {
			rel, relErr := filepath.Rel(workdir, path)
			if relErr != nil {
				rel = path
			}
			evidence = append(evidence, rel)
		}
		return nil
	})
	return evidence
}

var (
	acWorkflowRE = regexp.MustCompile(`\.github/workflows/([A-Za-z0-9_.-]+\.ya?ml)`)
	acJobRE      = regexp.MustCompile("\\bjob(?:\\s+named)?\\s+`([A-Za-z0-9_-]+)`|\\bjob:?\\s+`([A-Za-z0-9_-]+)`")
)

func workflowJobNamedRule() acRule {
	return acRule{
		name: "workflow-job-named",
		applies: func(text string) map[string]string {
			wf := acWorkflowRE.FindStringSubmatch(text)
			if wf == nil {
				return nil
			}
			job := acJobRE.FindStringSubmatch(text)
			if job == nil {
				return nil
			}
			jobName := job[1]
			if jobName == "" {
				jobName = job[2]
			}
			if jobName == "" {
				return nil
			}
			return map[string]string{"workflow": wf[1], "job": jobName}
		},
		evaluate: func(workdir string, x map[string]string) (string, string, []string) {
			wfPath := filepath.Join(workdir, ".github", "workflows", x["workflow"])
			data, err := os.ReadFile(wfPath)
			if err != nil {
				return ACUnsatisfied, "Workflow file not found: .github/workflows/" + x["workflow"], nil
			}
			jobKeyRE, reErr := regexp.Compile(`(?m)^\s+` + regexp.QuoteMeta(x["job"]) + `:`)
			if reErr != nil {
				return ACUndetectable, "Could not compile job pattern", nil
			}
			if strings.Contains(string(data), "\njobs:") || strings.HasPrefix(string(data), "jobs:") {
				if jobKeyRE.Match(data) {
					return ACSatisfied,
						fmt.Sprintf("Workflow .github/workflows/%s defines job `%s`", x["workflow"], x["job"]),
						[]string{".github/workflows/" + x["workflow"]}
				}
			}
			return ACUnsatisfied,
				fmt.Sprintf("Workflow .github/workflows/%s does not define job `%s`", x["workflow"], x["job"]),
				nil
		},
	}
}

var (
	acProtectionRE    = regexp.MustCompile(`(?i)\bbranch\s+protection\b.*?\bmain\b`)
	acRequiredCheckRE = regexp.MustCompile("(?i)required\\s+(?:check|status\\s+check)\\s+`([^`]+)`")
)

// branchProtectionRule matches branch-protection ACs so they are not
// misrouted to a later rule, but classifies them undetectable: verifying
// branch protection requires a forge API call, which this offline
// deterministic gate does not make (the SDK rule shells out to `gh`).
func branchProtectionRule() acRule {
	return acRule{
		name: "branch-protection-rule-present",
		applies: func(text string) map[string]string {
			if !acProtectionRE.MatchString(text) {
				return nil
			}
			x := map[string]string{}
			if m := acRequiredCheckRE.FindStringSubmatch(text); m != nil {
				x["check"] = m[1]
			}
			return x
		},
		evaluate: func(_ string, _ map[string]string) (string, string, []string) {
			return ACUndetectable,
				"Branch-protection state requires a forge API call — not evaluated by the offline deterministic gate",
				nil
		},
	}
}
