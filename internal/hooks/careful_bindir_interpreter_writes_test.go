package hooks

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestCarefulGateBinDirInterpreterWritesRegression pins interpreter writes
// beyond python (perl -e, ruby, node) and go install via GOBIN into the bin
// dir as denied (#3885).
func TestCarefulGateBinDirInterpreterWritesRegression(t *testing.T) {
	bin, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	t.Setenv("GOBIN", "")
	t.Setenv("GOPATH", t.TempDir())
	dir := filepath.Dir(bin)

	cases := []struct {
		name string
		cmd  string
		deny bool
	}{
		{"perl -e", `perl -e 'open F,">` + dir + `/gh"'`, true},
		{"ruby -e", `ruby -e 'File.write("` + dir + `/gh","x")'`, true},
		{"node -e", `node -e "require('fs').writeFileSync('` + dir + `/gh','x')"`, true},
		{"GOBIN go install", `GOBIN=` + dir + ` go install example.com/x@latest`, true},
		{"go install elsewhere", `go install example.com/x@latest`, false},
		{"ruby to NIGHTGAUGE_BIN", `ruby -e 'File.write(ENV["NIGHTGAUGE_BIN"],"x")' "$NIGHTGAUGE_BIN"`, true},
		{"node to NIGHTGAUGE_BIN", `node -e "require('fs').writeFileSync(process.argv[1],'x')" "$NIGHTGAUGE_BIN"`, true},
		{"perl -e dirname NIGHTGAUGE_BIN", `perl -e 'open F,">$ARGV[0]/gh"' "$(dirname "$NIGHTGAUGE_BIN")"`, true},
		{"go env -w GOBIN", `go env -w GOBIN=` + dir, true},
		{"GOBIN elsewhere go install", `GOBIN=/tmp/other go install example.com/x@latest`, false},
		{"ruby naming neither", `ruby -e 'puts 1'`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := EvaluateCarefulGate(carefulPayload(t, cwd, c.cmd))
			if got := d.Decision == "block"; got != c.deny {
				t.Errorf("%q: block=%v want %v (%q)", c.cmd, got, c.deny, d.Reason)
			}
			if c.name == "perl -e dirname NIGHTGAUGE_BIN" && !strings.Contains(d.Reason, "an argument derived from") {
				t.Errorf("%q: reason %q is not the perl argument rule", c.cmd, d.Reason)
			}
		})
	}
}
