package depgraph

import (
	"regexp"
	"strconv"
	"strings"
)

// discardedDependencyMarker is appended to a body line whose dependency a
// refinement added by accident. The ⏸️ in it makes the line inert for every
// reader of the body (see isNonGatingLine); the words say why it is there.
const discardedDependencyMarker = " (" + nonGatingMarker + "\ufe0f not a dependency)"

const relatedIssuesHeading = "## Related Issues"

var (
	reRelatedIssuesHeader = regexp.MustCompile(`(?i)^#{1,3}\s+related\s+issues\s*:?\s*#*\s*$`)
	reSectionHeader       = regexp.MustCompile(`^#{1,3}\s+\S`)
	reDetailsOpen         = regexp.MustCompile(`(?i)^\s*<details\b`)
	reDetailsClose        = regexp.MustCompile(`(?i)</details\s*>`)
)

// RefinedBody is the outcome of ReconcileRefinedBody.
type RefinedBody struct {
	// Body is the refined body, unchanged when nothing had to be corrected.
	Body string
	// Discarded are the dependencies the refinement added by accident, one
	// entry per reference and line. SourceLine is the line before it was marked.
	Discarded []CrossRepoRef
	// Restored are the allowed dependencies that Body declares again, because
	// the refinement dropped them or they shared a marked line.
	Restored []CrossRepoRef
}

// ReconcileRefinedBody limits newBody, the body an automatic refinement wrote
// over oldBody, to the dependencies it is allowed to declare: those oldBody
// declared, plus those the refined "Related Issues" section declares. Any other
// is an accident of wording, typically an example in the reproduction steps
// that reads like a declaration (#4525).
//
// A line that declares an accidental dependency is marked ⏸️, which silences it
// for both readers of the live body, the scheduler graph and the pickup gate.
// An allowed dependency the result no longer declares is declared again under
// "Related Issues".
//
// selfRepo and number identify the issue, whose references to itself are
// ignored; repoAliases is the workspace's alias map (WorkspaceRepoAliases).
func ReconcileRefinedBody(
	oldBody, newBody, selfRepo string, number int, repoAliases map[string]string,
) RefinedBody {
	self := refKey(CrossRepoRef{Repo: selfRepo, Number: number})
	parse := func(text string) []CrossRepoRef {
		var refs []CrossRepoRef
		for _, ref := range ParseDependencyRefs(text, selfRepo, repoAliases) {
			if refKey(ref) != self {
				refs = append(refs, ref)
			}
		}
		return refs
	}

	allowed := append(parse(oldBody), parse(relatedIssuesText(newBody))...)
	out := RefinedBody{Body: newBody}
	out.Body, out.Discarded = markDisallowed(newBody, refKeySet(allowed), parse)

	// A new section heading can end a dependency section that ran on below it,
	// so check once more after the first restore.
	for range 2 {
		declared := refKeySet(parse(out.Body))
		var missing []CrossRepoRef
		for _, ref := range allowed {
			if key := refKey(ref); !declared[key] {
				declared[key] = true
				missing = append(missing, ref)
			}
		}
		if len(missing) == 0 {
			break
		}
		out.Body = declareRelated(out.Body, missing)
		out.Restored = append(out.Restored, missing...)
	}
	return out
}

// markDisallowed appends the marker to every line that declares a reference not
// in allowed, outside fenced code and the "Related Issues" section. A
// declaration lives on one line, so each line is parsed on its own, under a
// dependency heading when it sits below one. Parsing the whole body instead
// reports only the first line of each reference, and repeating that until none
// is left is quadratic in a body that repeats one.
func markDisallowed(
	body string, allowed map[string]bool, parse func(string) []CrossRepoRef,
) (string, []CrossRepoRef) {
	lines := strings.Split(body, "\n")
	maskedBody := maskFencedCode(body)
	masked := strings.Split(maskedBody, "\n")
	inSection := dependencySectionLines(maskedBody)
	for _, s := range relatedIssuesSections(masked) {
		for i := s.start; i < s.end; i++ {
			masked[i] = ""
		}
	}

	var discarded []CrossRepoRef
	recorded := make(map[string]bool)
	for i, line := range masked {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if inSection[i] {
			line = "## Dependencies\n" + line
		}
		mark := false
		for _, ref := range parse(line) {
			if allowed[refKey(ref)] {
				continue
			}
			mark = true
			if key := refKey(ref) + "\n" + ref.SourceLine; !recorded[key] {
				recorded[key] = true
				discarded = append(discarded, ref)
			}
		}
		if mark {
			content := strings.TrimRight(lines[i], " \t\r")
			lines[i] = content + discardedDependencyMarker + lines[i][len(content):]
		}
	}
	return strings.Join(lines, "\n"), discarded
}

// dependencySectionLines returns the indexes of the lines below a
// dependency-section heading, bounded as depDeclarationFragments bounds them.
func dependencySectionLines(masked string) map[int]bool {
	in := make(map[int]bool)
	for _, loc := range reDepSectionHeader.FindAllStringIndex(masked, -1) {
		nl := strings.IndexByte(masked[loc[1]:], '\n')
		if nl < 0 {
			continue
		}
		start := loc[1] + nl + 1
		end := len(masked)
		if next := reAnyHeader.FindStringIndex(masked[start:]); next != nil {
			end = start + next[0]
		}
		first := strings.Count(masked[:start], "\n")
		for i := range strings.Count(masked[start:end], "\n") + 1 {
			in[first+i] = true
		}
		// The section stops in front of the next heading, not on it.
		if end < len(masked) {
			delete(in, strings.Count(masked[:end], "\n"))
		}
	}
	return in
}

// refKey identifies a reference's issue. GitHub repository names are
// case-insensitive.
func refKey(ref CrossRepoRef) string {
	return strings.ToLower(ref.Repo) + "#" + strconv.Itoa(ref.Number)
}

func refKeySet(refs []CrossRepoRef) map[string]bool {
	keys := make(map[string]bool, len(refs))
	for _, ref := range refs {
		keys[refKey(ref)] = true
	}
	return keys
}

// lineSpan is the half-open line range [start, end).
type lineSpan struct{ start, end int }

// relatedIssuesSections returns the "Related Issues" sections of a refined
// body, headings included, given its lines with fenced code masked. A section
// ends at the next heading of its own level or above, so its subsections belong
// to it, or at a <details> block: the refinement ends the body with the original
// text in one, under no heading of its own. A section inside a <details> block
// is that original's, not the refinement's.
func relatedIssuesSections(masked []string) []lineSpan {
	var (
		sections []lineSpan
		open     = -1
		level    = 0 // of the open section's heading
		depth    = 0
	)
	closeAt := func(i int) {
		if open >= 0 {
			sections = append(sections, lineSpan{open, i})
			open = -1
		}
	}
	for i, line := range masked {
		if reDetailsOpen.MatchString(line) {
			closeAt(i)
			depth++
		}
		if depth == 0 && reSectionHeader.MatchString(line) {
			if headingLevel(line) <= level {
				closeAt(i)
			}
			if open < 0 && reRelatedIssuesHeader.MatchString(line) {
				open, level = i, headingLevel(line)
			}
		}
		if depth > 0 && reDetailsClose.MatchString(line) {
			depth--
		}
	}
	closeAt(len(masked))
	return sections
}

// headingLevel is the number of # that open a heading line.
func headingLevel(line string) int {
	return len(line) - len(strings.TrimLeft(line, "#"))
}

func relatedIssuesText(body string) string {
	masked := strings.Split(maskFencedCode(body), "\n")
	var parts []string
	for _, s := range relatedIssuesSections(masked) {
		parts = append(parts, masked[s.start:s.end]...)
	}
	return strings.Join(parts, "\n")
}

// declareRelated adds one "Depends on" entry per reference to the "Related
// Issues" section, creating the section above the preserved original when the
// body has none.
func declareRelated(body string, refs []CrossRepoRef) string {
	eol := ""
	if strings.Contains(body, "\r\n") {
		eol = "\r"
	}
	entries := make([]string, 0, len(refs))
	for _, ref := range refs {
		target := ref.Repo + "#" + strconv.Itoa(ref.Number)
		if ref.SourceURL != "" {
			target = ref.SourceURL
		}
		entries = append(entries, "- Depends on "+target+eol)
	}

	lines := strings.Split(body, "\n")
	masked := strings.Split(maskFencedCode(body), "\n")
	if sections := relatedIssuesSections(masked); len(sections) > 0 {
		// Above the first subsection, whose heading is about other entries.
		at := sections[0].start + 1
		for at < sections[0].end && !reSectionHeader.MatchString(masked[at]) {
			at++
		}
		for at > sections[0].start+1 && strings.TrimSpace(lines[at-1]) == "" {
			at--
		}
		if fenceLeftOpen(strings.Join(lines[:at], "\n")) {
			// The section runs into a fence that nothing closes.
			return declareRelatedAbove(lines, entries, eol)
		}
		if at == len(lines) && eol != "" && !strings.HasSuffix(lines[at-1], eol) {
			lines[at-1] += eol
		}
		return spliceLines(lines, at, entries)
	}

	if fenceLeftOpen(body) {
		// Everything below the open fence is quoted, so go above it.
		return declareRelatedAbove(lines, entries, eol)
	}
	section := append([]string{relatedIssuesHeading + eol, eol}, entries...)
	if at := preservedOriginalLine(masked); at >= 0 {
		return spliceLines(lines, at, append(section, eol))
	}
	return strings.TrimRight(body, " \t\r\n") + eol + "\n" + eol + "\n" + strings.Join(section, "\n")
}

// declareRelatedAbove puts a new "Related Issues" section first in the body.
func declareRelatedAbove(lines, entries []string, eol string) string {
	section := append([]string{relatedIssuesHeading + eol, eol}, entries...)
	return spliceLines(lines, 0, append(section, eol))
}

// preservedOriginalLine returns the line that opens the last top-level
// <details> block, where the refinement keeps the original body, or -1.
func preservedOriginalLine(masked []string) int {
	at, depth := -1, 0
	for i, line := range masked {
		if reDetailsOpen.MatchString(line) {
			if depth == 0 {
				at = i
			}
			depth++
		}
		if depth > 0 && reDetailsClose.MatchString(line) {
			depth--
		}
	}
	return at
}

// fenceLeftOpen reports whether text appended to body would be fenced code.
func fenceLeftOpen(body string) bool {
	return !strings.HasSuffix(maskFencedCode(body+"\nx"), "x")
}

func spliceLines(lines []string, at int, insert []string) string {
	out := make([]string, 0, len(lines)+len(insert))
	out = append(out, lines[:at]...)
	out = append(out, insert...)
	out = append(out, lines[at:]...)
	return strings.Join(out, "\n")
}
