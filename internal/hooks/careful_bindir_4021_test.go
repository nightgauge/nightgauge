package hooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCarefulGateBinDir4021UnresolvedCwd covers an unresolved sed script or
// perl -e program run from a cwd inside the bin dir (#4021): the guard cannot
// tell whether it executes, so it is denied.
func TestCarefulGateBinDir4021UnresolvedCwd(t *testing.T) {
	bin, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	dir := filepath.Dir(bin)
	in := filepath.Join(t.TempDir(), "sedin4021.txt")
	if err := os.WriteFile(in, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, cwd, cmd string
		deny           bool
	}{
		{"sed cat script", cwd, `cd ` + dir + ` && sed "$(cat /tmp/s.sed)" ` + in, true},
		{"sed -e variable", cwd, `cd ` + dir + ` && sed -e "$x" ` + in, true},
		{"sed payload cwd inside", dir, `sed -e "$(cat /tmp/s.sed)" ` + in, true},
		{"perl unresolved program", cwd, `cd ` + dir + ` && perl -e "$(cat /tmp/p)"`, true},
		{"sed unresolved elsewhere", cwd, `sed -e "$(cat /tmp/s.sed)" ` + in, false},
		{"perl unresolved elsewhere", cwd, `perl -e "$(cat /tmp/p)"`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := EvaluateCarefulGate(carefulPayload(t, c.cwd, c.cmd))
			if got := d.Decision == "block"; got != c.deny {
				t.Errorf("%q: block=%v want %v (%q)", c.cmd, got, c.deny, d.Reason)
			}
		})
	}
}

// TestCarefulGateBinDir4021Inputs covers the input of an executing sed script
// (#4021): a bare e and s///e run lines sed reads from its input operands or
// stdin, so those are read and checked, never run.
func TestCarefulGateBinDir4021Inputs(t *testing.T) {
	bin, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	dir := filepath.Dir(bin)
	t.Setenv("HOME", filepath.Dir(dir))
	tmp := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(tmp, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cmds := write("cmds", "cp /tmp/x "+dir+"/gh\n")
	home := write("home", "cp /tmp/x $HOME/bin/gh\n")
	list := write("list", dir+"/gh\n")
	ok := write("ok", "echo hi\n")
	envIn := write("envin", "cp x \"$NIGHTGAUGE_BIN\"\n")
	self := filepath.Join(tmp, "self")
	var nested strings.Builder
	for i := 0; i < 20; i++ {
		nested.WriteString("sed e " + self + "\n")
	}
	write("self", nested.String())
	big := write("big", strings.Repeat("echo hi\n", sedInputLineMax))
	cases := []struct {
		name, cmd string
		deny      bool
	}{
		{"bare e input naming bin dir", `sed e ` + cmds, true},
		{"bare e input via $HOME", `sed e ` + home, true},
		{"s///e input naming bin dir", `sed 's/^/cp x /e' ` + list, true},
		{"-l value then input", `sed -l 5 e ` + cmds, true},
		{"after --", `sed -e e -- ` + cmds, true},
		{"missing input", `sed e /tmp/does-not-exist-4021`, true},
		{"stdin in command naming bin dir", `cat ` + dir + `/list | sed e`, true},
		{"input redirect", `sed e < ` + ok, true},
		{"piped printf naming bin dir", `printf 'cp x %s/gh' ` + dir + ` | sed e`, true},
		{"input naming NIGHTGAUGE_BIN", `sed e ` + envIn, true},
		{"unresolved input", `sed e "$f"`, true},
		{"self-referencing nested input", `sed e ` + self, true},
		{"input over the line cap", `sed e ` + big, true},
		{"unresolved script missing input", `sed -e "$x" /tmp/does-not-exist-4021`, true},
		{"harmless input", `sed e ` + ok, false},
		{"non-executing missing input", `sed 's/a/b/' /tmp/does-not-exist-4021`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !c.deny && strings.Contains(dir, "/e") {
				t.Skipf("bin dir %q has a segment starting with e", dir)
			}
			d := EvaluateCarefulGate(carefulPayload(t, cwd, c.cmd))
			if got := d.Decision == "block"; got != c.deny {
				t.Errorf("%q: block=%v want %v (%q)", c.cmd, got, c.deny, d.Reason)
			}
		})
	}
}
