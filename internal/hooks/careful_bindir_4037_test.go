package hooks

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestSedModelSeededFromInput pins #4037: seeded with an input line, the
// model emits the command the line completes, by s///e and by a bare e, and
// charges the caller's budget.
func TestSedModelSeededFromInput(t *testing.T) {
	for _, script := range []string{`s/^/cp x $HO/e`, `s/^/cp x $HO/;e`} {
		p, ok := sedParse(script)
		if !ok {
			t.Fatalf("sedParse(%q) failed", script)
		}
		budget := sedModelBudget
		texts, evaluated := sedModel("ME/bin/gh", p.cmds, &budget)
		if !evaluated {
			t.Errorf("sedModel(%q) from ME/bin/gh not evaluated", script)
		}
		if !slices.Contains(texts, "cp x $HOME/bin/gh") {
			t.Errorf("sedModel(%q) from ME/bin/gh = %q, want cp x $HOME/bin/gh", script, texts)
		}
		if budget >= sedModelBudget {
			t.Errorf("sedModel(%q) did not charge the budget", script)
		}
	}
}

// TestCarefulGateBinDirSedInputCompletes pins #4037 at the gate: the text an
// input line completes is judged, from a -f script, and within one budget per
// command; through an unevaluated command or across joined lines the command
// is denied by the fail-closed rule (#4047).
func TestCarefulGateBinDirSedInputCompletes(t *testing.T) {
	bin, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	root := filepath.Dir(filepath.Dir(bin))
	t.Setenv("HOME", root)
	write := func(name, body string) string {
		f := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return f
	}
	slashed := strings.ReplaceAll(root, "/", `\/`)
	tail := write("tail4037.txt", "in/gh\n")
	head := write("head4037.txt", "cp x "+root+"/b\n")
	two := write("two4037.txt", "cp x "+root+"/b\nin/gh\n")
	other := write("other4037.txt", "oot/gh\n")
	script := write("comp4037.sed", "s/^/cp x "+slashed+`\/b/e`+"\n")
	big := write("big4037.txt", strings.Repeat(strings.Repeat("a", 4000)+"\n", 64))
	many := strings.Repeat("s/a/a/;", 40) + "e"

	cases := []struct {
		name, cmd, reason string
		deny              bool
	}{
		{"-f script completed by input", `sed -f ` + script + ` ` + tail, "completing a command", true},
		{"-f script elsewhere", `sed -f ` + script + ` ` + other, "", false},
		{"unevaluated x, prefix replacement", `sed 's/^/cp x ` + slashed + `\/b/;x;x;e' ` + tail, "cannot evaluate", true},
		{"untranslatable regex, prefix replacement", `sed 's/\(a*\)\1/cp x ` + slashed + `\/b/e' ` + tail, "cannot evaluate", true},
		{"unevaluated h, suffix replacement", `sed 's/$/in\/gh/;h;e' ` + head, "cannot evaluate", true},
		{"N joins lines", `sed 'N;s/\n//;e' ` + two, "cannot evaluate", true},
		{"budget shared across lines", `sed '` + many + `' ` + big, "too large to model", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := EvaluateCarefulGate(carefulPayload(t, cwd, c.cmd))
			if got := d.Decision == "block"; got != c.deny {
				t.Errorf("%q: block=%v want %v (%q)", c.cmd, got, c.deny, d.Reason)
			}
			if c.deny && !strings.Contains(d.Reason, c.reason) {
				t.Errorf("%q: reason %q does not contain %q", c.cmd, d.Reason, c.reason)
			}
		})
	}
}
