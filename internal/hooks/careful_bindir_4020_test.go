package hooks

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestSedLetterDelimiter4020 pins the byte rules on letter delimiters: an s
// command's e flag or w flag and an e or w after a \cREc address are found
// even when the letter before them is the delimiter (#4020).
func TestSedLetterDelimiter4020(t *testing.T) {
	execs := []struct {
		script string
		want   bool
	}{
		{"sx^xcp /tmp/a /b/ghxe", true},
		{`\xaxe cp /tmp/a /b/gh`, true},
		{"sxfooxbarxg", false},
		{"s/hello/x/", false},
		{"1d\n2p\ns/x/ye/g", false},
		{"y/abc/xyz/", false},
	}
	for _, c := range execs {
		if got := sedExecsBytes(c.script); got != c.want {
			t.Errorf("sedExecsBytes(%q) = %v, want %v", c.script, got, c.want)
		}
	}
	if got := sedShellTextsBytes("sx^xcp /tmp/a /b/ghxe"); !slices.Contains(got, "cp /tmp/a /b/gh") {
		t.Errorf("sedShellTextsBytes = %q, want it to contain %q", got, "cp /tmp/a /b/gh")
	}
	if got := sedShellTextsBytes("yxaxbxsy^ycp /tmp/a /b/ghye"); !slices.Contains(got, "cp /tmp/a /b/gh") {
		t.Errorf("sedShellTextsBytes(after y) = %q, want it to contain %q", got, "cp /tmp/a /b/gh")
	}
	if got := sedShellTextsBytes(`\xaxe cp /tmp/a /b/gh`); !slices.Contains(got, "cp /tmp/a /b/gh") {
		t.Errorf("sedShellTextsBytes(address) = %q, want it to contain %q", got, "cp /tmp/a /b/gh")
	}
	for _, script := range []string{"sxaxbxw /b/gh", `\xaxw /b/gh`, "1p\nsxaxbxgw /b/gh"} {
		if got := sedWriteFiles(script); !slices.Contains(got, "/b/gh") {
			t.Errorf("sedWriteFiles(%q) = %q, want it to contain /b/gh", script, got)
		}
	}
	if got := sedWriteFiles("sxaxbxg"); len(got) != 0 {
		t.Errorf("sedWriteFiles(sxaxbxg) = %q, want none", got)
	}
}

// TestCarefulGateBinDirSedLetterDelimiter covers the issue's commands through
// the gate: an e after a letter delimiter that names the bin dir is denied in
// every inline-script form, as is a w that writes into it (#4020).
func TestCarefulGateBinDirSedLetterDelimiter(t *testing.T) {
	bin, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	dir := filepath.Dir(bin)
	d := ""
	for _, c := range []string{"x", "q", "k"} {
		if !strings.Contains(dir, c) {
			d = c
			break
		}
	}
	if d == "" {
		t.Skipf("bin dir %q contains every candidate delimiter", dir)
	}
	subst := "s" + d + "^" + d + "cp /tmp/a " + dir + "/gh" + d + "e"
	addr := `\` + d + "a" + d + "e cp /tmp/a " + dir + "/gh"

	cases := []struct {
		name   string
		cmd    string
		deny   bool
		reason string
	}{
		{"s///e letter delimiter", `sed '` + subst + `' /tmp/f`, true, sedExecVerb},
		{"address e letter delimiter", `sed '` + addr + `' /tmp/f`, true, sedExecVerb},
		{"-e s///e letter delimiter", `sed -e '` + subst + `' /tmp/f`, true, sedExecVerb},
		{"-e address e letter delimiter", `sed -e '` + addr + `' /tmp/f`, true, sedExecVerb},
		{"--expression= s///e", `sed --expression='` + subst + `' /tmp/f`, true, sedExecVerb},
		{"--expression= address e", `sed --expression='` + addr + `' /tmp/f`, true, sedExecVerb},
		{"s///w letter delimiter", `sed 's` + d + "a" + d + "b" + d + "w " + dir + `/gh' /tmp/f`, true, "sed w"},
		{"address w letter delimiter", `sed '\` + d + "a" + d + "w " + dir + `/gh' /tmp/f`, true, "sed w"},
		// sedParse rejects a y with mismatched lengths, so these reach the
		// byte fallback: an s after the y's letter delimiter must still count.
		{"fallback s///e after y", `sed 'y` + d + "a" + d + "bc" + d + subst + `' /tmp/f`, true, sedExecVerb},
		{"fallback address e after y", `sed 'y` + d + "a" + d + "bc" + d + ";" + addr + `' /tmp/f`, true, sedExecVerb},
		{"plain letter-delimited substitution", `sed 's` + d + "foo" + d + "bar" + d + `g' ` + dir + `/f`, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !c.deny && strings.Contains(dir, "/e") {
				t.Skipf("bin dir %q has a segment starting with e, which sedExecs counts", dir)
			}
			got := EvaluateCarefulGate(carefulPayload(t, cwd, c.cmd))
			if blocked := got.Decision == "block"; blocked != c.deny {
				t.Fatalf("%q: block=%v want %v (%q)", c.cmd, blocked, c.deny, got.Reason)
			}
			if c.deny && !strings.Contains(got.Reason, c.reason) {
				t.Errorf("%q: reason %q does not name %q", c.cmd, got.Reason, c.reason)
			}
		})
	}
}

// TestSedCmdBoundariesNoSkip pins that a backslash read as an address start
// does not hide an s after it: the w after its letter delimiter still counts.
func TestSedCmdBoundariesNoSkip(t *testing.T) {
	script := `s/a/\x/;sxyxzxw /b/gh`
	if got := sedWriteFiles(script); !slices.Contains(got, "/b/gh") {
		t.Errorf("sedWriteFiles(%q) = %q, want it to contain /b/gh", script, got)
	}
}
