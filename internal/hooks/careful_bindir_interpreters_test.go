package hooks

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestBinDirInterpreterGlobsCoverVerbs: every alternative of
// interpreterVerbRE carries a BinDirFlagWriters verb (python) or one of
// BinDirInterpreterGlobs, so an
// interpreter added to the runtime gate cannot be missed by the OpenCode
// denies (#3890).
func TestBinDirInterpreterGlobsCoverVerbs(t *testing.T) {
	src := interpreterVerbRE.String()
	if !strings.HasPrefix(src, "^(") || !strings.HasSuffix(src, ")$") {
		t.Fatalf("interpreterVerbRE %q is not ^(alt|alt…)$; update this test", src)
	}
	var alts []string
	depth, from := 0, 0
	body := src[2 : len(src)-2]
	for i, r := range body {
		switch r {
		case '(', '[':
			depth++
		case ')', ']':
			depth--
		case '|':
			if depth == 0 {
				alts = append(alts, body[from:i])
				from = i + 1
			}
		}
	}
	alts = append(alts, body[from:])
	if len(alts) < 2 {
		t.Fatalf("parsed %d alternatives from %q", len(alts), src)
	}
	for _, alt := range alts {
		covered := false
		for _, w := range BinDirFlagWriters {
			covered = covered || strings.Contains(alt, w.Verb)
		}
		for _, g := range BinDirInterpreterGlobs {
			covered = covered || strings.Contains(alt, g)
		}
		if !covered {
			t.Errorf("interpreterVerbRE alternative %q has no BinDirInterpreterGlobs entry", alt)
		}
	}
	for _, g := range BinDirInterpreterGlobs {
		found := false
		for _, alt := range alts {
			found = found || strings.Contains(alt, g)
		}
		if !found {
			t.Errorf("BinDirInterpreterGlobs entry %q matches no interpreterVerbRE alternative", g)
		}
	}
}

// TestCarefulGateBinDir4164: jimsh, tclkit and pwsh (versioned and preview
// names) fail closed when their command names binDir, and pass when it does
// not (#4164).
func TestCarefulGateBinDir4164(t *testing.T) {
	bin, cwd := binDirFixture(t)
	dir := filepath.Dir(bin)
	for _, interp := range []string{
		"jimsh", "jimsh0.82", "tclkit", "tclkit8.6", "pwsh", "pwsh7", "pwsh-preview",
	} {
		for _, c := range []struct {
			cmd  string
			deny bool
		}{
			{interp + " x.script " + dir + "/gh", true},
			{interp + " x.script /tmp/out", false},
		} {
			t.Run(c.cmd, func(t *testing.T) {
				d := EvaluateCarefulGate(carefulPayload(t, cwd, c.cmd))
				if got := d.Decision == "block"; got != c.deny {
					t.Errorf("%q: block=%v, want %v (%+v)", c.cmd, got, c.deny, d)
				}
			})
		}
	}
	for _, w := range []string{"jimshx", "tclkits", "pwshell"} {
		if interpreterVerbRE.MatchString(w) {
			t.Errorf("interpreterVerbRE matches non-interpreter %q", w)
		}
	}
}
