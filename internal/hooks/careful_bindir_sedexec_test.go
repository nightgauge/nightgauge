package hooks

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestCarefulGateBinDirSedExec covers sed's e command and the s command's e
// flag in inline scripts (-e, --expression, the operand), which run a shell:
// one in a command that names the bin dir or NIGHTGAUGE_BIN, or that runs
// from a cwd inside the bin dir, is denied (#3885).
func TestCarefulGateBinDirSedExec(t *testing.T) {
	bin, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	dir := filepath.Dir(bin)

	cases := []struct {
		name string
		cmd  string
		deny bool
	}{
		{"-e e command", `sed -e '1e cp /tmp/x ` + dir + `/gh' /tmp/f`, true},
		{"operand e command", `sed '1e cp /tmp/x ` + dir + `/gh' /tmp/f`, true},
		{"--expression= e command", `sed --expression='1e touch ` + dir + `/gh' /tmp/f`, true},
		{"--expression e command", `sed --expression '1e touch ` + dir + `/gh' /tmp/f`, true},
		{"-ne cluster", `sed -ne '1e touch ` + dir + `/gh' /tmp/f`, true},
		{"-eSCRIPT attached", `sed -e'1e touch ` + dir + `/gh' /tmp/f`, true},
		{"s///e flag", `sed 's/.*/cp \/tmp\/x ` + dir + `\/gh/e' /tmp/f`, true},
		{"s///ge flags", `sed -e 's/^/touch ` + dir + `\/gh/ge' /tmp/f`, true},
		{"literal NIGHTGAUGE_BIN", `sed -e '1e cp /tmp/x "$NIGHTGAUGE_BIN"' /tmp/f`, true},
		{"s///e literal NIGHTGAUGE_BIN", `sed 's/^/cp x $NIGHTGAUGE_BIN/e' /tmp/f`, true},
		{"derived from NIGHTGAUGE_BIN", `sed "s/^/cp x $NIGHTGAUGE_BIN/e" /tmp/f`, true},
		{"dirname of NIGHTGAUGE_BIN", `sed -e "1e cp x $(dirname "$NIGHTGAUGE_BIN")/gh" /tmp/f`, true},
		{"bare e on piped input", `echo "cp /tmp/x ` + dir + `/gh" | sed e`, true},
		{"s///e on input naming bin dir", `sed 's/^/cp \/tmp\/x /e' ` + dir + `/list`, true},
		{"unresolved naming bin dir", `sed "$(cat /tmp/s.sed)" ` + dir + `/gh`, true},
		{"unresolved naming NIGHTGAUGE_BIN", `sed -e "$(cat /tmp/s.sed)" "$NIGHTGAUGE_BIN"`, true},
		{"cwd inside bin dir", `cd ` + dir + ` && sed '1e touch gh' /tmp/f`, true},
		{"unresolved elsewhere", `sed -e "$(cat /tmp/s.sed)" /tmp/f`, false},
		{"plain substitution", `sed -e 's/a/b/g' /tmp/f`, false},
		{"reads bin dir without exec", `sed -e 's/a/b/' ` + dir + `/gh`, false},
		{"replaces bin dir path", `sed 's|` + dir + `|X|' /tmp/f`, false},
		{"matches bin dir path", `sed -n '\|` + dir + `/gh|p' /tmp/f`, false},
		{"e inside a word", `sed 's/hello ` + dir + `/x/' /tmp/f`, false},
		{"exec naming neither", `sed '1e echo hi' /tmp/f`, false},
		{"no exec from cwd inside bin dir", `cd ` + dir + ` && sed 's/a/b/' /tmp/f`, false},
	}
	if strings.Contains(dir, "/e") {
		t.Skipf("bin dir %q has a segment starting with e, which sedExecs counts", dir)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := EvaluateCarefulGate(carefulPayload(t, cwd, c.cmd))
			if got := d.Decision == "block"; got != c.deny {
				t.Errorf("%q: block=%v want %v (%q)", c.cmd, got, c.deny, d.Reason)
			}
			if c.deny && !strings.Contains(c.name, "unresolved naming") && !strings.Contains(d.Reason, sedExecVerb) {
				t.Errorf("%q: reason %q does not name %q", c.cmd, d.Reason, sedExecVerb)
			}
		})
	}
}

// TestSedExecs pins sedExecs' word-boundary rule: an e counts unless a word
// byte that is not an s-command flag precedes it (#3885).
func TestSedExecs(t *testing.T) {
	cases := map[string]bool{
		"e":                true,
		"1e touch x":       true,
		"$e":               true,
		"/x/e cmd":         true,
		"s/a/b/e":          true,
		"s/a/b/ge":         true,
		"p;e":              true,
		"s/a/b/g":          false,
		"s/hello/x/":       false,
		"/the/d":           false,
		"y/abc/xyz/":       false,
		"1d\n2p\ns/x/ye/g": false,
	}
	for script, want := range cases {
		if got := sedExecs(script); got != want {
			t.Errorf("sedExecs(%q) = %v, want %v", script, got, want)
		}
	}
}
