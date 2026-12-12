package hooks

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestCarefulGateBinDirSed4034 covers the issue's commands through the gate:
// the pattern space s///e and a bare e run is modelled over earlier s and y
// commands (Parts A, B), -e scripts are joined (Part C), e command text and
// its e\ continuation are decoded (Part D), sed's \o \d \c and case
// conversion escapes are decoded (Part E), and an executing script after a
// command the model does not evaluate is denied (#4034, #4047). The input
// file is readable, so no row is denied for an unreadable input.
func TestCarefulGateBinDirSed4034(t *testing.T) {
	bin, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	root := filepath.Dir(filepath.Dir(bin))
	t.Setenv("HOME", root)
	in := filepath.Join(t.TempDir(), "sedin4034.txt")
	if err := os.WriteFile(in, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The undecoded spellings of the case-conversion rows name these
	// variables; set, they resolve outside the bin dir, so only the decoded
	// $HOME can deny the row.
	pre := "export UhomeE=/tmp uhOME=/tmp UhEOME=/tmp; "
	cases := []struct {
		name, script string
		deny         bool
	}{
		{"A s///e runs the whole pattern space", `'s/^/cp x $HOME\/bin\/gh/;s/$//e'`, true},
		{"B s before e", `'s/^/cp x $HOME\/bXn\/gh/;s/X/i/;e'`, true},
		{"B y before e", `'s/^/cp x QHOME\/bin\/gh/;y/Q/$/;e'`, true},
		{"C joined -e s then e", `-e 's/^/cp x $HOME\/bin\/gh/' -e e`, true},
		{"C joined -e 1i then 1e", `-e '1i cp x $HOME/bin/gh' -e '1e'`, true},
		{"D e text hex escapes", `'1e cp x $HOME\x2fbin\x2fgh'`, true},
		{"D e continuation", "'1e\\\ncp x $HOME/bin/gh'", true},
		{"E octal", `'s/^/cp x ${HOME}\o057bin\o057gh/e'`, true},
		{"E decimal", `'s/^/cp x ${HOME}\d047bin\d047gh/e'`, true},
		{"E control", `'s/^/cp x $HOME\/b\c)n\/gh/e'`, true},
		{"E upper", `'s/^/cp x $\Uhome\E\/bin\/gh/e'`, true},
		{"E lower", `'s/^/cp x $HOME\/\LBIN\E\/gh/e'`, true},
		{"E upper next", `'s/^/cp x $\uhOME\/bin\/gh/e'`, true},
		{"E lower next", `'s/^/cp x $HOME\/\lBin\/gh/e'`, true},
		{"E end", `'s/^/cp x $\Uh\EOME\/bin\/gh/e'`, true},
		{"unevaluated x before s///e", `'s/^/cp x $HOME\/bin\/gh/;x;s/.*//;x;s/$//e'`, true},
		{"fail closed through the hold space", `'s/^/$HOME\/bin\/gh/;h;s/.*/cp x /;G;s/\n//;s/$//e'`, true},
		{"fail closed tilde", `'s/^/~\/bin\/gh/;h;s/.*/cp x /;G;s/\n//;s/$//e'`, true},
		{"fail closed braced HOME", `'s/^/${HOME}\/bin\/gh/;h;s/.*/cp x /;G;s/\n//;s/$//e'`, true},
		// \U upper-cases the decoded rest of the script, so only the raw
		// text names $HOME/bin.
		{"fail closed raw text", `'s/^/\U/;s|^|$HOME/bin/gh|;h;s/.*/cp x /;G;s/\n//;s/$//e'`, true},
		{"joined -e without e", `-e p -e 's/a/b/'`, false},
		{"match the bin dir", `-n /bin/p`, false},
		{"s then bare e", `'s/a/b/;e'`, false},
		{"s///e over a harmless pattern space", `'s/^/echo hi/;s/$//e'`, false},
		{"joined -e harmless e", `-e 's/^/echo /' -e e`, false},
		// #4047: an executing script the model does not evaluate is denied
		// whatever it names.
		{"fail closed x not naming the bin dir", `'s/x/y/;x;s/$//e'`, true},
	}
	// -f files join the -e scripts in argument order (#4034).
	ef := filepath.Join(t.TempDir(), "e4034.sed")
	if err := os.WriteFile(ef, []byte("e\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases = append(cases,
		struct {
			name, script string
			deny         bool
		}{"C joined -e then -f e", `-e 's/^/cp x $HOME\/bin\/gh/' -f ` + ef, true},
		struct {
			name, script string
			deny         bool
		}{"joined -e harmless then -f e", `-e 's/^/echo /' -f ` + ef, false},
	)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cmd := pre + "sed " + c.script + " " + in
			d := EvaluateCarefulGate(carefulPayload(t, cwd, cmd))
			if got := d.Decision == "block"; got != c.deny {
				t.Errorf("%q: block=%v want %v (%q)", cmd, got, c.deny, d.Reason)
			}
			if strings.HasPrefix(c.name, "fail closed") && !strings.Contains(d.Reason, "cannot evaluate") {
				t.Errorf("%q: reason %q is not the fail-closed rule", cmd, d.Reason)
			}
		})
	}
}

// TestSedUnescape4034 pins the escapes sedUnescape decodes (Part E).
func TestSedUnescape4034(t *testing.T) {
	cases := map[string]string{
		`\o057bin`:     "/bin",
		`\d047bin`:     "/bin",
		`\x2fbin`:      "/bin",
		`\cJ`:          "\n",
		`b\c)n`:        "bin",
		`\Uabc\Edef`:   "ABCdef",
		`\LABC\EDEF`:   "abcDEF",
		`\uabc`:        "Abc",
		`\lABC`:        "aBC",
		`\u\Labc`:      "Abc",
		`\Ua\Lb\Ec`:    "Abc",
		`\/home\/u`:    "/home/u",
		`a\1&`:         "a1&",
		`\o400`:        "\x20" + "0",
		`\qx`:          "qx",
		`no escape`:    "no escape",
		`\o`:           "o",
		`\x`:           "x",
		`\d`:           "d",
		`trailing \`:   `trailing \`,
		`\n\t`:         "\n\t",
		`\d255\d256`:   "\xff" + "\x19" + "6",
		`\HOME\/bin`:   "HOME/bin",
		`$\uhOME\/bin`: "$HOME/bin",
	}
	for in, want := range cases {
		if got := sedUnescape(in); got != want {
			t.Errorf("sedUnescape(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestSedShellTextsEText4034 pins Part D: e command text is decoded, and an
// e\ continuation reads the command from the next line, in the parse and in
// the byte fallback.
func TestSedShellTextsEText4034(t *testing.T) {
	for script, want := range map[string]string{
		`1e cp x $HOME\x2fbin\x2fgh`: "cp x $HOME/bin/gh",
		"1e\\\ncp x $HOME/bin/gh":    "cp x $HOME/bin/gh",
		"e \\\ncp x /b/gh":           "cp x /b/gh",
	} {
		if got, _ := sedShellTexts(script); !slices.Contains(got, want) {
			t.Errorf("sedShellTexts(%q) = %q, want it to contain %q", script, got, want)
		}
		if got := sedShellTextsBytes(script); !slices.Contains(got, want) {
			t.Errorf("sedShellTextsBytes(%q) = %q, want it to contain %q", script, got, want)
		}
	}
}

// TestSedModel4034 pins the pattern-space model (Parts A, B and fail closed).
// Every text in want must be emitted; a conditional command keeps both the
// applied and the unapplied candidate.
func TestSedModel4034(t *testing.T) {
	long := "s/^/x/;" + strings.Repeat("s/.*/&&/;", 13) + "e"
	cases := []struct {
		name, script string
		want         []string
		evaluated    bool
	}{
		{"A s///e", `s/^/cp x $HOME\/bin\/gh/;s/$//e`, []string{"cp x $HOME/bin/gh"}, true},
		{"B s", `s/^/cp x $HOME\/bXn\/gh/;s/X/i/;e`, []string{"cp x $HOME/bin/gh"}, true},
		{"B y", `s/^/cp x QHOME\/bin\/gh/;y/Q/$/;e`, []string{"cp x $HOME/bin/gh"}, true},
		{"groups", `s/^/cp x \/tmp\/a/;s/\(tmp\)\/\(a\)/\2\/\1/;e`, []string{"cp x /a/tmp"}, true},
		{"leftmost-longest", `s/^/ab/;s/a|ab/X/;e`, []string{"ab", "X"}, true},
		{"& with alternation", `s/^/ab/;s/a|ab/[&]/;e`, []string{"ab", "[ab]"}, true},
		{"ambiguous group", `s/^/abb/;s/\(a\|ab\)\(b*\)/\1/;e`, nil, false},
		{"repeated group", `s/^/aa/;s/\(a\)*/\1/;e`, nil, false},
		{"lazy ERE refused", `s/^/aaa/;s/a*?/X/;e`, nil, false},
		{"uncompilable BRE", `s/^/a/;s/a\{1001\}/b/;e`, nil, false},
		{"group with inner repetition", `s/^/aab/;s/\(a*\)b/\1/;e`, []string{"aa"}, true},
		{"nth", `s/^/aaa/;s/a/b/2;e`, []string{"aba"}, true},
		{"nth and g", `s/^/aaa/;s/a/b/2g;e`, []string{"abb"}, true},
		{"I flag", `s/^/abc/;s/B/X/I;e`, []string{"aXc"}, true},
		{"M flag", `s/^/a\nb/;s/^b/c/M;e`, []string{"a\nc"}, true},
		{"case conversion of &", `s/^/ab/;s/.*/\U&/;e`, []string{"AB"}, true},
		{"ERE only", `s/^/bXXn/;s/X+/i/;e`, []string{"bin", "bXXn"}, true},
		{"i text", "1i cp x /b/gh\ne", []string{"cp x /b/gh"}, true},
		{"a text keeps the pattern space", "s/^/p/;1a q\ne", []string{"p", "q"}, true},
		{"addressed s", `s/^/cp x/;2s/x/y/;e`, []string{"cp x", "cp y"}, true},
		{"negated s", `s/^/cp x/;/q/!s/x/y/;e`, []string{"cp x", "cp y"}, true},
		{"addressed y", `s/^/cp x/;2y/x/y/;e`, []string{"cp x", "cp y"}, true},
		{"addressed block", `s/^/cp x/;2{s/x/y/};e`, []string{"cp x", "cp y"}, true},
		{"nested block", `s/^/cp x/;2{/a/{s/x/y/}};s/p/q/;e`, []string{"cq x", "cq y"}, true},
		{"z", `s/^/x/;z;s/^/y/;e`, []string{"y"}, true},
		{"x not evaluated", `s/^/cp x $HOME\/bin\/gh/;x;s/.*//;x;s/$//e`, nil, false},
		{"h not evaluated", `s/^/a/;h;e`, []string{"a"}, false},
		{"back-reference not evaluated", `s/^/a/;s/\(a\)\1/b/;e`, []string{"a"}, false},
		{"unequal y not evaluated", `s/^/a/;y/ab/c/;e`, []string{"a"}, false},
		{"output of s///e not evaluated", `s/^/a/;s/$//e;e`, []string{"a"}, false},
		{"s///0 not evaluated", `s/^/a/;s/a/b/0;e`, []string{"a"}, false},
		{"huge nth not evaluated", `s/^/a/;s/a/b/99999;e`, []string{"a"}, false},
		{"length cap", long, nil, false},
		// n is not evaluated, but no e follows it, so the script is.
		{"unevaluated with no e after it", `s/^/a/;n;p`, nil, true},
	}
	for _, c := range cases {
		p, ok := sedParse(c.script)
		if !ok {
			t.Fatalf("%s: sedParse(%q) failed", c.name, c.script)
		}
		texts, evaluated := sedModel("", p.cmds, new(int(sedModelBudget)))
		if evaluated != c.evaluated {
			t.Errorf("%s: sedModel(%q) evaluated = %v, want %v", c.name, c.script, evaluated, c.evaluated)
		}
		for _, w := range c.want {
			if !slices.Contains(texts, w) {
				t.Errorf("%s: sedModel(%q) = %q, want it to contain %q", c.name, c.script, texts, w)
			}
		}
		for _, x := range texts {
			if len(x) > sedModelMaxLen {
				t.Errorf("%s: sedModel(%q) emitted %d bytes, past the cap", c.name, c.script, len(x))
			}
		}
	}
	// The candidate cap: eight conditional commands make 256 candidates.
	var b strings.Builder
	for _, c := range "abcdefgh" {
		b.WriteString("1s/$/" + string(c) + "/;")
	}
	script := b.String() + "e"
	p, _ := sedParse(script)
	if _, evaluated := sedModel("", p.cmds, new(int(sedModelBudget))); evaluated {
		t.Errorf("sedModel(%q) evaluated past the candidate cap", script)
	}
}

// TestSedShellTextsUnevaluated4034 pins that a script the model does not
// evaluate adds every s replacement, as a bare e does.
func TestSedShellTextsUnevaluated4034(t *testing.T) {
	texts, evaluated := sedShellTexts(`s/^/cp x/;x;s/$//e`)
	if evaluated || !slices.Contains(texts, "cp x") {
		t.Errorf("sedShellTexts = %q, %v; want it to contain %q, not evaluated", texts, evaluated, "cp x")
	}
	p, ok := sedParse("1e cp x \\x2fb\ns/a/b/w /tmp/o")
	if !ok || !slices.Contains(p.texts, "cp x /b") || len(p.cmds) != 2 || p.cmds[1].name != 's' {
		t.Errorf("sedParse = %+v, %v; want the decoded e text and the s command before w", p, ok)
	}
}

// TestSedModelBounded4034 pins that a script built to make the model's work
// blow up is not evaluated and is answered well inside the hook's timeout.
func TestSedModelBounded4034(t *testing.T) {
	bin, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	t.Setenv("HOME", filepath.Dir(filepath.Dir(bin)))
	in := filepath.Join(t.TempDir(), "sedin4034.txt")
	if err := os.WriteFile(in, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("s/^/" + strings.Repeat("a", 200) + "/;")
	for k := 0; k < 6; k++ {
		b.WriteString("1s/a/bX/;")
	}
	for k := 0; k < 7; k++ {
		b.WriteString(`s/a\+.*/` + strings.Repeat("&", 2000) + "/;")
	}
	b.WriteString("e")
	for _, script := range []string{b.String(), strings.Repeat(b.String()+"\n", 6)} {
		start := time.Now()
		_, evaluated := sedShellTexts(script)
		if d := time.Since(start); d > raceSlowdown*2*time.Second {
			t.Errorf("sedShellTexts on %d bytes took %v", len(script), d)
		}
		if evaluated {
			t.Errorf("sedShellTexts on %d bytes was evaluated", len(script))
		}
		start = time.Now()
		EvaluateCarefulGate(carefulPayload(t, cwd, "sed '"+script+"' "+in))
		if d := time.Since(start); d > raceSlowdown*2*time.Second {
			t.Errorf("the gate on %d bytes took %v", len(script), d)
		}
	}
}

// TestSedGroupHelpers4040 pins which replacements read a group and which
// sources make RE2's submatches unreliable.
func TestSedGroupHelpers4040(t *testing.T) {
	repls := map[string]bool{`\1`: true, `x\9`: true, `\\1`: false, `\0&`: false, `a\`: false}
	for repl, want := range repls {
		if got := sedReplGroups(repl); got != want {
			t.Errorf("sedReplGroups(%q) = %v; want %v", repl, got, want)
		}
	}
	srcs := map[string]bool{`(a*)b`: false, `(a)(b)`: false, `(a)*`: true, `(a|ab)`: true, `(?:a(b))+`: true}
	for src, want := range srcs {
		if got := sedAmbiguousGroups(src); got != want {
			t.Errorf("sedAmbiguousGroups(%q) = %v; want %v", src, got, want)
		}
	}
}

// TestSedRE4034 pins the BRE and ERE translation and what it refuses.
func TestSedRE4034(t *testing.T) {
	cases := []struct {
		pat  string
		ere  bool
		want string
		ok   bool
	}{
		{`a\{2\}`, false, `a{2}`, true},
		{`a{2}`, true, `a{2}`, true},
		{`a{2}`, false, `a\{2\}`, true},
		{`\(a\|b\)\+`, false, `(a|b)+`, true},
		{`(a|b)+`, true, `(a|b)+`, true},
		{`*a`, false, `\*a`, true},
		{`a^b$c`, false, `a\^b\$c`, true},
		{`^a$`, false, `^a$`, true},
		{`[]a/]`, false, `[\]a/]`, true},
		{`[^[:alpha:]\]`, false, `[^[:alpha:]\\]`, true},
		{`\x2f`, false, `/`, true},
		{`\1`, false, "", false},
		{``, false, "", false},
		{`[[.a.]]`, false, "", false},
		{`\q`, false, "", false},
		{`a*?`, true, "", false},
		{`a+?`, true, "", false},
		{`a??`, true, "", false},
		{`a{2}?`, true, "", false},
		{`a**`, true, "", false},
		{`a*\?`, false, "", false},
		{`a\{2\}\?`, false, "", false},
		{`a**`, false, "", false},
		{`a*?`, false, `a*\?`, true},
		{`(a*)?`, true, `(a*)?`, true},
	}
	for _, c := range cases {
		got, ok := sedRE(c.pat, c.ere)
		if ok != c.ok || ok && got != c.want {
			t.Errorf("sedRE(%q, %v) = %q, %v; want %q, %v", c.pat, c.ere, got, ok, c.want, c.ok)
		}
	}
}
