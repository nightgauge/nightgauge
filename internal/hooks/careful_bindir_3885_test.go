package hooks

import (
	"path/filepath"
	"testing"
)

// TestCarefulGateBinDir3885: the Tcl interpreters (tclsh, wish, versioned
// names, expect) fail closed when their command names binDir or derives from
// NIGHTGAUGE_BIN, including a program read from stdin; one naming neither
// passes (#3885).
func TestCarefulGateBinDir3885(t *testing.T) {
	bin, cwd := binDirFixture(t)
	dir := filepath.Dir(bin)
	cases := []struct {
		name, cmd string
		deny      bool
	}{
		{"tclsh naming binDir", "tclsh x.tcl " + dir + "/gh", true},
		{"tclsh8.6 naming binDir", "tclsh8.6 x.tcl " + dir + "/gh", true},
		{"wish naming binDir", "wish x.tcl " + dir + "/gh", true},
		{"wish8.6 naming binDir", "wish8.6 x.tcl " + dir + "/gh", true},
		{"expect naming binDir", "expect x.exp " + dir + "/gh", true},
		{"tclsh from NIGHTGAUGE_BIN", `tclsh x.tcl "$(dirname "$NIGHTGAUGE_BIN")/gh"`, true},
		{"tclsh heredoc program", "tclsh <<'EOF'\nopen " + dir + "/gh w\nEOF", true},
		{"tclsh piped program", "echo 'open " + dir + "/gh w' | tclsh", true},
		{"expect piped program", "echo 'open " + dir + "/gh w' | expect -", true},
		{"wish from NIGHTGAUGE_BIN", `wish x.tcl "$NIGHTGAUGE_BIN"`, true},
		{"tclsh script outside", "tclsh script.tcl", false},
		{"expect writing elsewhere", "expect x.exp /tmp/out", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := EvaluateCarefulGate(carefulPayload(t, cwd, c.cmd))
			if got := d.Decision == "block"; got != c.deny {
				t.Errorf("%q: block=%v, want %v (%+v)", c.cmd, got, c.deny, d)
			}
		})
	}
	for _, w := range []string{"expectations", "wishlist", "tclshx", "unexpect"} {
		if interpreterVerbRE.MatchString(w) {
			t.Errorf("interpreterVerbRE matches non-interpreter %q", w)
		}
	}
}
