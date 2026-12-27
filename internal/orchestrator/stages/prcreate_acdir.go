package stages

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// How the criterion verifier judges a directory a clause names (#4440).

// acUnderDir returns the paths under directory dir that the diff touches, and the
// diffed files they belong to. A file renamed out of dir is listed by its old path.
func acUnderDir(dir string, d *ACDiff) (under, files []string) {
	dir = path.Clean(dir)
	for _, p := range d.sortedPaths() {
		for _, q := range []string{p, d.Files[p].OldPath} {
			// q == dir is a submodule, or a file that took the directory's place.
			if q != "" && (dir == "." || q == dir || strings.HasPrefix(q, dir+"/")) {
				under, files = append(under, q), append(files, p)
				break
			}
		}
	}
	return under, files
}

var (
	// acDirLinkRE matches the only text allowed between a directory and the
	// unchanged word about it, with the other listed paths removed.
	acDirLinkRE = regexp.MustCompile(`(?i)^(?:[\s,*_]|\b(?:is|are|was|were|be|been|has|have|stays?|remains?|left|kept|must|should|shall|will|` +
		`still|completely|entirely|both|all|and|or|itself|themselves|director(?:y|ies)|folders?|trees?|packages?)\b)*$`)
	acDirListRE = regexp.MustCompile(`(?i)^(?:[\s,*_]|\b(?:and|or|both|director(?:y|ies)|folders?|trees?|packages?)\b)*$`)
	// acDirPlaceRE matches text that makes the next path a place or an exclusion:
	// "the helper in `dir/`", "everything outside `dir/`". Any words may come between
	// ("in our shared package `dir/`"), but no punctuation.
	acDirPlaceRE = regexp.MustCompile(`(?i)\b(?:in|under|within|inside|from|at|of|on|to|into|for|by|outside|beyond|except|besides|but|than)\b[^.,;:]*$`)
	// acDirQualifiedRE matches a condition or an exception, which leaves more to
	// the statement than the directory being unchanged.
	acDirQualifiedRE = regexp.MustCompile(`(?i)\b(?:when|whenever|if|unless|while|except|besides|apart from|aside from|other than|outside)\b`)
	acDirNounRE      = regexp.MustCompile(`(?i)\b(?:director(?:y|ies)|folders?)\b`)
)

// acBareNameRE matches a name with no slash, which may be a directory at the root.
var acBareNameRE = regexp.MustCompile(`^[\w.-]+$`)

// acBareDir judges "the `internal` directory is unchanged". A name with no slash is
// read as text, so the preservation rule would look for the word. It is unmet when
// the diff holds a file under it. Without the word "directory" or "folder" the name
// may be a symbol, so there is no verdict, as when the directory is only a place. It
// reports false when no such name is a directory the diff changes.
func acBareDir(c acClause, d *ACDiff) (acResult, bool) {
	if !acUnchangedRE.MatchString(c.Prose) {
		return acResult{}, false
	}
	noun := acDirNounRE.MatchString(acStripCodeSpans(c.Raw))
	var dirs map[string]bool
	for _, tok := range c.Tokens {
		if !acBareNameRE.MatchString(tok) {
			continue
		}
		under, files := acUnderDir(tok, d)
		if len(under) == 0 {
			continue
		}
		if dirs == nil {
			dirs = acUnchangedDirs(c.Raw)
		}
		if !noun && !dirs[tok] {
			continue
		}
		if noun && dirs[tok] {
			return acAnswer(ACUnmet, fmt.Sprintf("the diff changes %s under `%s`", acList(under, 3), tok), files...), true
		}
		return acResult{}, true
	}
	return acResult{}, false
}

// acUnchangedDirs returns the paths raw says are themselves unchanged, alone or in
// a list ("`a/` and `b/` are unchanged"), and not those that only hold what is. It
// reads the gap between neighbouring spans once, so a long list stays cheap.
func acUnchangedDirs(raw string) map[string]bool {
	dirs := map[string]bool{}
	if acDirQualifiedRE.MatchString(acStripCodeSpans(raw)) {
		return dirs
	}
	spans := acCodeSpans(raw)
	quoted := acQuotedRanges(raw, spans)
	for _, w := range acUnchangedRE.FindAllStringIndex(raw, -1) {
		if acInSpan(spans, w[0]) || acInRanges(quoted, w[0]) {
			continue
		}
		last := len(spans) - 1
		for last >= 0 && spans[last][1] > w[0] {
			last--
		}
		// Walk back to the start of the list that ends at the word.
		var list []string
		start, link := w[0], acDirLinkRE
		for i := last; i >= 0 && link.MatchString(raw[spans[i][1]:start]); i-- {
			tok := strings.TrimSpace(acSpanContent(raw[spans[i][2]:spans[i][3]]))
			if !acIsPath(tok) && !acIsGlobSpan(tok) && !acBareNameRE.MatchString(tok) {
				break
			}
			list, start, link = append(list, tok), spans[i][0], acDirListRE
		}
		if len(list) == 0 || acDirPlaceRE.MatchString(acStripCodeSpans(raw[:start])) {
			continue
		}
		for _, p := range list {
			dirs[p] = true
		}
	}
	return dirs
}
