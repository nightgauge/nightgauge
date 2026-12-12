package attention

import (
	"net/url"
	"strings"
	"unicode"
)

// markdownSpecial is the set of CommonMark inline-structure characters that
// EscapeMarkdown backslash-escapes. CommonMark accepts a backslash escape
// before any ASCII punctuation, and `\&` defeats entity references.
const markdownSpecial = "\\`*_[]<>!~|&"

// wwwPrefix is the GFM extended-autolink host prefix whose following '.' is
// escaped.
const wwwPrefix = "www"

// EscapeMarkdown renders untrusted text as literal text inside a markdown
// DecisionRequest Body. Control and Unicode format characters (newlines, bidi
// overrides) become spaces so the value cannot leave its line, and inline
// markdown structure (links, images, emphasis, code, HTML, tables, entities)
// is backslash-escaped. GFM autolinks are defeated too: the ':' of "://",
// the '.' after a case-insensitive "www" and every '@' are escaped, so a bare
// URL, www. host or email address renders as text, not a link. A value can
// open a paragraph or list item, so its block structure is defeated too:
// leading indentation is dropped (no indented code block) and a leading '#',
// '-', '+' or '=' is escaped, as is the '.' or ')' of a leading ordered-list
// number. Those markers are left alone anywhere else, so paths stay readable.
func EscapeMarkdown(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	start := true // no non-blank rune written yet
	listDot := -1 // index of a leading ordered-list number's '.' or ')'
	for i, r := range s {
		blank := r == ' ' || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
		if start && blank {
			continue
		}
		if start {
			start = false
			if strings.ContainsRune("#-+=", r) {
				b.WriteByte('\\')
				b.WriteRune(r)
				continue
			}
			j := i
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			if j > i && j < len(s) && (s[j] == '.' || s[j] == ')') {
				listDot = j
			}
		}
		if i == listDot {
			b.WriteByte('\\')
			b.WriteRune(r)
			continue
		}
		switch {
		case blank:
			b.WriteByte(' ')
		case strings.ContainsRune(markdownSpecial, r),
			r == '@',
			r == ':' && strings.HasPrefix(s[i+1:], "//"),
			r == '.' && i >= len(wwwPrefix) && strings.EqualFold(s[i-len(wwwPrefix):i], wwwPrefix):
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// CodeSpan renders a literal value, such as a filesystem path, as a CommonMark
// code span so a reader sees and can copy it exactly. Backslash escapes are
// inert inside a code span, so the content is verbatim apart from control and
// Unicode format characters, which become spaces as in EscapeMarkdown. The
// delimiter is a backtick run one longer than the longest run in the content,
// and the content is padded with a space on each side when it starts or ends
// with a backtick or a space (CommonMark strips one space from each side when
// both are present). An empty value renders as "": an empty span is not valid.
func CodeSpan(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	longest, run := 0, 0
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			r = ' '
		}
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
		b.WriteRune(r)
	}
	content := b.String()
	fence := strings.Repeat("`", longest+1)
	first, last := content[0], content[len(content)-1]
	if first == '`' || first == ' ' || last == '`' || last == ' ' {
		content = " " + content + " "
	}
	return fence + content + fence
}

// LinkURL returns s unchanged when it is an absolute http or https URL with a
// host and no whitespace, control, Unicode format or Markdown/HTML-significant
// characters (<>[]()`*_\\), and "" otherwise. Forge-supplied URLs written into a card body pass through it so a
// javascript:, data: or relative value, or one that would leave its line or
// carry a bidi override, is dropped rather than rendered.
// linkURLReject holds the characters that could open Markdown or HTML structure
// around a URL written raw into a body.
const linkURLReject = "<>[]()`*_\\"

func LinkURL(s string) string {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) ||
			strings.ContainsRune(linkURLReject, r) {
			return ""
		}
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return ""
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return ""
	}
	return s
}
