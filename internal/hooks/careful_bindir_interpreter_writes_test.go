package hooks

import (
	"path/filepath"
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
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := EvaluateCarefulGate(carefulPayload(t, cwd, c.cmd))
			if got := d.Decision == "block"; got != c.deny {
				t.Errorf("%q: block=%v want %v (%q)", c.cmd, got, c.deny, d.Reason)
			}
		})
	}
}
