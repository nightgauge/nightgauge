package attention

import "testing"

func TestEscapeMarkdown(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"[x](http://e)", `\[x\](http\://e)`},
		{"see http://evil.example/x", `see http\://evil.example/x`},
		{"https://evil.example", `https\://evil.example`},
		{"www.evil.example", `www\.evil.example`},
		{"WWW.x", `WWW\.x`},
		{"ops@evil.example", `ops\@evil.example`},
		{"a.go:12", "a.go:12"},
		{"/tmp/wt-2865", "/tmp/wt-2865"},
		{"end:", "end:"},
		{"a:/b", "a:/b"},
		{"ww.x", "ww.x"},
		{".x", ".x"},
		{"éwww.x", `éwww\.x`},
		{"![x](y)", `\!\[x\](y)`},
		{"<b>", `\<b\>`},
		{"&amp;", `\&amp;`},
		{"*x* _y_", `\*x\* \_y\_`},
		{"`code`", "\\`code\\`"},
		{"a|b", `a\|b`},
		{`a\b`, `a\\b`},
		{"~~s~~", `\~\~s\~\~`},
		{"a\nb\r\tc", "a b  c"},
		{"a‮b", "a b"},
		{"a.go:12", "a.go:12"},
		{"/tmp/wt-2865", "/tmp/wt-2865"},
		{"nil deref on empty slice", "nil deref on empty slice"},
		{"", ""},
		{"# x", `\# x`},
		{"  - x", `\- x`},
		{"---", `\---`},
		{"+ x", `\+ x`},
		{"===", `\===`},
		{"1. x", `1\. x`},
		{"12) x", `12\) x`},
		{"    code", "code"},
		{"v1.2 a-b #3", "v1.2 a-b #3"},
		{"1.5", `1\.5`},
	} {
		if got := EscapeMarkdown(tc.in); got != tc.want {
			t.Errorf("EscapeMarkdown(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCodeSpan(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"plain path", "/tmp/wt-2865", "`/tmp/wt-2865`"},
		{"markdown punctuation stays verbatim", `/var/cd_ef/*x*\[y]`, "`/var/cd_ef/*x*\\[y]`"},
		{"inner backtick", "a`b", "``a`b``"},
		{"inner double run", "a``b`c", "```a``b`c```"},
		{"leading backtick", "`a", "`` `a ``"},
		{"trailing backtick", "a`", "`` a` ``"},
		{"leading space", " a", "`  a `"},
		{"newline and bidi become spaces", "a\nb\u202ec", "`a b c`"},
		{"empty", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := CodeSpan(c.in); got != c.want {
				t.Errorf("CodeSpan(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestLinkURL(t *testing.T) {
	for _, ok := range []string{
		"https://forge/x", "http://h/p?q=1#f", "HTTPS://H/x",
		"https://github.com/acme/my_repo/pull/412", "https://h/a_b?x_y=1",
	} {
		if got := LinkURL(ok); got != ok {
			t.Errorf("LinkURL(%q) = %q, want it unchanged", ok, got)
		}
	}
	for _, bad := range []string{
		"", "javascript:alert(1)", "data:text/html,<b>x</b>", "/relative/path",
		"forge/pull/1", "//host/x", "ftp://h/x", "https://", "https://h/a b",
		"https://h/x\n- injected", "https://h/a\u202eb",
		"https://h/<img/src=x/onerror=alert(1)>", "https://h/x)[a](javascript:alert(1))",
		"https://h/`x`", "https://h/*x*",
	} {
		if got := LinkURL(bad); got != "" {
			t.Errorf("LinkURL(%q) = %q, want \"\"", bad, got)
		}
	}
}
