package hooks

import (
	"math"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
)

// sedCmd is one command sedParse reads, for sedModel (#4034). cond is set
// when the command runs only on some lines: it has an address or !, or sits
// in a block that does. For s, pat and repl are the regex and replacement
// with only the delimiter's backslash removed; for y they are the decoded
// source and destination; for a, i, c and e, text is the command's text.
type sedCmd struct {
	name             byte
	cond             bool
	pat, repl, flags string
	text             string
}

// sedModelMaxCands and sedModelMaxLen bound sedModel's candidate pattern
// spaces, sedModelMaxTexts the texts it returns, and sedModelBudget the
// candidate bytes it reads and writes over a whole script, or over a whole
// sed command when sedInputs models each input line (#4037), so the guard's
// hook stays within its timeout: past any of them the script counts as not
// evaluated, past the budget modelling stops, and sedInputs denies.
const (
	sedModelMaxCands = 64
	sedModelMaxLen   = 4096
	sedModelMaxTexts = 64
	sedModelBudget   = 4 << 20
)

// sedCtrlMask is XORed with an upper-cased letter to give \cX's control byte.
const sedCtrlMask = 0x40

// sedModel models sed's pattern space over cmds (#4034) and returns the
// shell texts a bare e and each s///e run from it. The pattern space starts
// as start: the empty string when the input is unknown, or an input line
// sedInputs reads (#4037). It is kept as a set of
// candidates, and a conditional command keeps both the applied and the
// unapplied one. s (a regex in the subset sedRE translates), y, z and a, i, c
// text (added as a candidate, as sedShellTexts' bare-e rule does) are
// applied. A command that changes the pattern or hold space or the control
// flow some other way (n N D g G h H x b t T, an s that sedModelSubst cannot
// model, a y of unequal sides) is not evaluated, nor is the output an earlier e or s///e
// left; evaluated is false when such a command precedes a bare e or s///e,
// or a cap is passed. budget is the caller's, so one sed command shares one
// bound across its input lines; past it the result is not evaluated. The
// texts can only add checks: callers keep their own.
func sedModel(start string, cmds []sedCmd, budget *int) (texts []string, evaluated bool) {
	cands := []string{start}
	evaluated = true
	pending := false
	emit := func(ts []string) {
		if pending {
			evaluated = false
		}
		for _, t := range ts {
			if len(texts) >= sedModelMaxTexts {
				evaluated = false
				return
			}
			texts = sedAddText(texts, t)
		}
	}
	set := func(next []string, keep bool) {
		if keep {
			next = append(append([]string(nil), cands...), next...)
		}
		var out []string
		for _, c := range next {
			if len(c) > sedModelMaxLen {
				evaluated = false
				c = c[:sedModelMaxLen]
			}
			if !slices.Contains(out, c) {
				out = append(out, c)
			}
		}
		if len(out) > sedModelMaxCands {
			evaluated = false
			out = out[:sedModelMaxCands]
		}
		cands = out
	}
	for _, c := range cmds {
		for _, s := range cands {
			*budget -= len(s)
		}
		if *budget < 0 {
			return texts, false
		}
		switch c.name {
		case 's':
			exec := strings.ContainsRune(c.flags, 'e')
			outs, changed, ok := sedModelSubst(c, cands, budget)
			if *budget < 0 {
				return texts, false
			}
			if !ok {
				pending = true
				if exec {
					emit(nil)
				}
				continue
			}
			if exec {
				emit(changed)
			}
			set(outs, c.cond)
			if exec {
				// The command's output replaces the pattern space.
				pending = true
			}
		case 'y':
			if len(c.pat) != len(c.repl) {
				pending = true
				continue
			}
			var outs []string
			for _, s := range cands {
				b := []byte(s)
				for k := range b {
					if j := strings.IndexByte(c.pat, b[k]); j >= 0 {
						b[k] = c.repl[j]
					}
				}
				outs = append(outs, string(b))
			}
			set(outs, c.cond)
		case 'a', 'i', 'c':
			set([]string{c.text}, true)
		case 'z':
			set([]string{""}, c.cond)
		case 'e':
			// An e command with text runs that text, which sedParse
			// records; a bare e runs the pattern space and leaves its
			// output there.
			if c.text == "" {
				emit(cands)
				pending = true
			}
		case '=', 'd', 'p', 'P', 'l', 'L', 'q', 'Q', 'F', 'v', ':':
		default:
			pending = true
		}
	}
	return texts, evaluated
}

// sedModelSubst applies the s command c to every candidate, under each sed
// regex dialect (BRE, and ERE for sed -E), matching leftmost-longest as sed
// does: the resulting candidates, those a substitution changed, and false
// when either dialect does not translate or compile, when the replacement
// reads a group whose POSIX submatch RE2 may choose differently
// (sedAmbiguousGroups), or when a result passes sedModelMaxLen. Each result's
// length is taken from budget.
func sedModelSubst(c sedCmd, cands []string, budget *int) (outs, changed []string, ok bool) {
	nth, global, prefix := 1, false, "(?s)"
	num := ""
	for k := 0; k < len(c.flags); k++ {
		switch f := c.flags[k]; {
		case f >= '0' && f <= '9':
			num += string(f)
		case f == 'g':
			global = true
		case f == 'i' || f == 'I':
			prefix += "(?i)"
		case f == 'm' || f == 'M':
			prefix += "(?m)"
		}
	}
	if num != "" {
		nth = 0
		for k := 0; k < len(num); k++ {
			nth = nth*10 + int(num[k]-'0')
			if nth > sedModelMaxLen {
				return nil, nil, false
			}
		}
		if nth == 0 {
			return nil, nil, false
		}
	}
	var res []*regexp.Regexp
	seen := map[string]bool{}
	for _, ere := range []bool{false, true} {
		// A dialect that cannot be modelled leaves sed's result unknown, so
		// the command is not evaluated (#4040).
		src, good := sedRE(c.pat, ere)
		if !good {
			return nil, nil, false
		}
		if seen[src] {
			continue
		}
		seen[src] = true
		re, err := regexp.Compile(prefix + src)
		if err != nil {
			return nil, nil, false
		}
		// sed matches POSIX leftmost-longest; RE2 is leftmost-first (#4040).
		re.Longest()
		if sedReplGroups(c.repl) && sedAmbiguousGroups(prefix+src) {
			return nil, nil, false
		}
		res = append(res, re)
	}
	for _, re := range res {
		for _, s := range cands {
			out, done, over := sedApply(re, s, c.repl, nth, global)
			if over {
				return nil, nil, false
			}
			if *budget -= len(out); *budget < 0 {
				return nil, nil, false
			}
			outs = append(outs, out)
			if done {
				changed = append(changed, out)
			}
		}
	}
	return outs, changed, true
}

// sedReplGroups reports whether a sed replacement reads a group \1-\9;
// \\ is a literal backslash and \0 and & are the whole match.
func sedReplGroups(repl string) bool {
	for i := 0; i+1 < len(repl); i++ {
		if repl[i] != '\\' {
			continue
		}
		i++
		if repl[i] >= '1' && repl[i] <= '9' {
			return true
		}
	}
	return false
}

// sedAmbiguousGroups reports whether RE2's submatches for the source src
// can differ from POSIX's: src has an alternation, or a repetition around a
// group. Regexp.Longest fixes only the overall match; RE2 then picks
// submatches by backtracking priority, where POSIX picks each leftmost
// group's longest (#4040). Without alternation or a repeated group, RE2's
// greedy choice already gives each group, left to right, its longest. A
// source that does not parse counts as ambiguous.
func sedAmbiguousGroups(src string) bool {
	tree, err := syntax.Parse(src, syntax.Perl)
	if err != nil {
		return true
	}
	var walk func(r *syntax.Regexp, repeated bool) bool
	walk = func(r *syntax.Regexp, repeated bool) bool {
		switch r.Op {
		case syntax.OpAlternate:
			return true
		case syntax.OpCapture:
			if repeated {
				return true
			}
		case syntax.OpStar, syntax.OpPlus, syntax.OpQuest, syntax.OpRepeat:
			repeated = true
		}
		for _, sub := range r.Sub {
			if walk(sub, repeated) {
				return true
			}
		}
		return false
	}
	return walk(tree, false)
}

// sedApply replaces the nth match of re in s, and every later one when
// global, with repl expanded as sed does (sedExpand); done reports whether a
// match was replaced. It stops, reporting over, as soon as the result would
// pass sedModelMaxLen, so no result is built past the cap.
func sedApply(re *regexp.Regexp, s, repl string, nth int, global bool) (
	out string, done, over bool,
) {
	var b strings.Builder
	last := 0
	for k, m := range re.FindAllStringSubmatchIndex(s, -1) {
		if k+1 < nth {
			continue
		}
		if k+1 > nth && !global {
			break
		}
		groups := make([]string, len(m)/2)
		for g := range groups {
			if m[2*g] >= 0 {
				groups[g] = s[m[2*g]:m[2*g+1]]
			}
		}
		b.WriteString(s[last:m[0]])
		exp, eover := sedExpandMax(repl, groups, sedModelMaxLen-b.Len())
		if eover {
			return "", false, true
		}
		b.WriteString(exp)
		last = m[1]
		done = true
	}
	if b.Len()+len(s)-last > sedModelMaxLen {
		return "", false, true
	}
	b.WriteString(s[last:])
	return b.String(), done, false
}

// sedExpand decodes a sed replacement as GNU sed does (#4034): \xHH, \oNNN
// and \dNNN are the byte, \cX is control-X, \n and \t are newline and tab, \U
// and \L convert case until \E (or the other), \u and \l convert the next
// character, and any other escaped byte is itself. With groups, & and \0 are
// the whole match and \1-\9 the groups; with none, & stays & and \N is N.
func sedExpand(s string, groups []string) string {
	out, _ := sedExpandMax(s, groups, -1)
	return out
}

// sedExpandMax is sedExpand that stops, reporting over, once the result
// would pass limit bytes; a negative limit is none.
func sedExpandMax(s string, groups []string, limit int) (out string, over bool) {
	var b strings.Builder
	var mode, one byte
	put := func(c byte) {
		if limit >= 0 && b.Len() >= limit {
			over = true
			return
		}
		switch {
		case one == 'u':
			c = sedUpper(c)
		case one == 'l':
			c = sedLower(c)
		case mode == 'U':
			c = sedUpper(c)
		case mode == 'L':
			c = sedLower(c)
		}
		one = 0
		b.WriteByte(c)
	}
	putS := func(t string) {
		for k := 0; k < len(t); k++ {
			put(t[k])
		}
	}
	for i := 0; i < len(s) && !over; i++ {
		c := s[i]
		if c == '&' && groups != nil {
			putS(groups[0])
			continue
		}
		if c != '\\' || i+1 >= len(s) {
			put(c)
			continue
		}
		i++
		d := s[i]
		switch d {
		case 'n':
			put('\n')
		case 't':
			put('\t')
		case 'x', 'o', 'd', 'c':
			if v, next, ok := sedNumEscape(s, i); ok {
				put(v)
				i = next - 1
				continue
			}
			put(d)
		case 'U', 'L':
			mode = d
		case 'E':
			mode, one = 0, 0
		case 'u', 'l':
			one = d
		default:
			if groups != nil && d >= '0' && d <= '9' {
				if g := int(d - '0'); g < len(groups) {
					putS(groups[g])
				}
				continue
			}
			put(d)
		}
	}
	if over {
		return "", true
	}
	return b.String(), false
}

// sedNumEscape decodes the escape whose letter is s[i]: \xHH (one or two hex
// digits), \oNNN (octal) and \dNNN (decimal), up to three digits whose
// value fits a byte, and \cX, control-X (X upper-cased, XOR 0x40). next is the
// index after it.
func sedNumEscape(s string, i int) (v byte, next int, ok bool) {
	if s[i] == 'c' {
		if i+1 >= len(s) {
			return 0, 0, false
		}
		return sedUpper(s[i+1]) ^ sedCtrlMask, i + 2, true
	}
	base, width := 16, 2
	switch s[i] {
	case 'o':
		base, width = 8, 3
	case 'd':
		base, width = 10, 3
	}
	val, j := 0, i+1
	for ; j < len(s) && j <= i+width; j++ {
		dv := sedDigit(s[j])
		if dv < 0 || dv >= base || val*base+dv > math.MaxUint8 {
			break
		}
		val = val*base + dv
	}
	if j == i+1 {
		return 0, 0, false
	}
	return byte(val), j, true
}

func sedDigit(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

func sedUpper(c byte) byte {
	if c >= 'a' && c <= 'z' {
		return c - 'a' + 'A'
	}
	return c
}

func sedLower(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c - 'A' + 'a'
	}
	return c
}

// sedYSide decodes one side of a y command: a backslash before the
// delimiter is removed, then sed's escapes are decoded.
func sedYSide(s string, delim byte) string {
	return sedUnescape(strings.ReplaceAll(s, `\`+string(delim), string(delim)))
}

// sedRE translates a sed regex to RE2 for a safe subset (#4034): literals,
// ., *, ^ and $ anchors, bracket expressions with [:class:], groups,
// alternation, + and ? and intervals (escaped in a BRE, plain in an ERE),
// \n \t \w \W \s \S \b \B \< \> \` \', and the \x \o \d \c byte escapes. ok is
// false for anything else (a back-reference, an empty regex, [. or [=, a
// quantifier following a quantifier), and sedModel then does not evaluate
// the command.
func sedRE(pat string, ere bool) (re string, ok bool) {
	if pat == "" {
		return "", false
	}
	var b strings.Builder
	start := true
	// quant is set while the last token emitted is a quantifier. A
	// quantifier after one (a*?, a+?, a{2}?, a**) is refused (#4040): GNU
	// nests the repetition, where RE2 reads a trailing ? as lazy and
	// rejects other stacked quantifiers.
	quant := false
	for i := 0; i < len(pat); i++ {
		c := pat[i]
		atStart := start
		start = false
		prevQuant := quant
		quant = false
		acceptQuant := func() bool {
			quant = true
			return !prevQuant
		}
		switch {
		case c == '\\':
			if i+1 >= len(pat) {
				return "", false
			}
			i++
			d := pat[i]
			switch d {
			case '(', ')', '{', '}', '+', '?', '|':
				if ere {
					b.WriteString(regexp.QuoteMeta(string(d)))
					continue
				}
				if (d == '{' || d == '+' || d == '?') && !acceptQuant() {
					return "", false
				}
				if d == '{' {
					end := strings.Index(pat[i+1:], `\}`)
					if end < 0 || !sedInterval(pat[i+1:i+1+end]) {
						return "", false
					}
					b.WriteString("{" + pat[i+1:i+1+end] + "}")
					i += end + 2
					continue
				}
				if d == '}' {
					return "", false
				}
				b.WriteByte(d)
				start = d == '(' || d == '|'
			case 'n':
				b.WriteString(`\n`)
			case 't':
				b.WriteString(`\t`)
			case 'w', 'W', 's', 'S', 'b', 'B':
				b.WriteString(`\` + string(d))
			case '<', '>':
				b.WriteString(`\b`)
			case '`':
				b.WriteString(`\A`)
			case '\'':
				b.WriteString(`\z`)
			case 'x', 'o', 'd', 'c':
				v, next, good := sedNumEscape(pat, i)
				if !good {
					return "", false
				}
				b.WriteString(regexp.QuoteMeta(string([]byte{v})))
				i = next - 1
			default:
				if d >= 'a' && d <= 'z' || d >= 'A' && d <= 'Z' || d >= '0' && d <= '9' {
					return "", false
				}
				b.WriteString(regexp.QuoteMeta(string(d)))
			}
		case c == '[':
			end, class, good := sedBracket(pat, i)
			if !good {
				return "", false
			}
			b.WriteString(class)
			i = end
		case c == '*':
			if atStart {
				b.WriteString(`\*`)
			} else {
				if !acceptQuant() {
					return "", false
				}
				b.WriteByte('*')
			}
		case c == '^':
			if atStart || ere {
				b.WriteByte('^')
				start = true
			} else {
				b.WriteString(`\^`)
			}
		case c == '$':
			rest := pat[i+1:]
			if ere || rest == "" || strings.HasPrefix(rest, `\)`) || strings.HasPrefix(rest, `\|`) {
				b.WriteByte('$')
			} else {
				b.WriteString(`\$`)
			}
		case c == '.':
			b.WriteByte('.')
		case ere && strings.IndexByte("(){}+?|", c) >= 0:
			switch c {
			case '(', '|':
				b.WriteByte(c)
				start = true
			case ')':
				b.WriteByte(c)
			case '+', '?':
				if atStart {
					b.WriteString(`\` + string(c))
				} else {
					if !acceptQuant() {
						return "", false
					}
					b.WriteByte(c)
				}
			case '{':
				if !acceptQuant() {
					return "", false
				}
				end := strings.IndexByte(pat[i+1:], '}')
				if end < 0 || !sedInterval(pat[i+1:i+1+end]) {
					return "", false
				}
				b.WriteString(pat[i : i+end+2])
				i += end + 1
			case '}':
				b.WriteString(`\}`)
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	return b.String(), true
}

// sedInterval reports an interval body: m, m, or m,n with digits.
func sedInterval(s string) bool {
	if s == "" || s[0] < '0' || s[0] > '9' {
		return false
	}
	for k := 0; k < len(s); k++ {
		if (s[k] < '0' || s[k] > '9') && s[k] != ',' {
			return false
		}
	}
	return strings.Count(s, ",") <= 1
}

// sedBracket translates the bracket expression at pat[i] to an RE2 class
// and returns the index of its closing ]. A backslash inside it is literal,
// as in POSIX, except \n and \t, which GNU sed decodes; [:class:] passes
// through, and [. and [= are not translated.
func sedBracket(pat string, i int) (end int, class string, ok bool) {
	var b strings.Builder
	b.WriteByte('[')
	j := i + 1
	if j < len(pat) && pat[j] == '^' {
		b.WriteByte('^')
		j++
	}
	first := true
	for ; j < len(pat); j++ {
		c := pat[j]
		switch {
		case c == ']' && !first:
			b.WriteByte(']')
			return j, b.String(), true
		case c == '[' && j+1 < len(pat) && pat[j+1] == ':':
			k := strings.Index(pat[j+2:], ":]")
			if k < 0 {
				return 0, "", false
			}
			b.WriteString(pat[j : j+2+k+2])
			j += 2 + k + 1
		case c == '[' && j+1 < len(pat) && (pat[j+1] == '.' || pat[j+1] == '='):
			return 0, "", false
		case c == '\\' && j+1 < len(pat) && (pat[j+1] == 'n' || pat[j+1] == 't'):
			b.WriteString(`\` + string(pat[j+1]))
			j++
		case c == '\\' || c == '[' || c == ']' || c == '^':
			b.WriteString(`\` + string(c))
		default:
			b.WriteByte(c)
		}
		first = false
	}
	return 0, "", false
}
