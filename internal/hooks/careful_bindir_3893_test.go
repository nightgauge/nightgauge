package hooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeScript writes content to path, failing the test on error.
func writeScript(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestCarefulGateBinDir3893Sed covers sed -f/--file script files: their w
// commands and s///w flags are checked, and an unreadable one in a command
// naming the bin dir or NIGHTGAUGE_BIN fails closed (#3893).
func TestCarefulGateBinDir3893Sed(t *testing.T) {
	bin, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	dir := filepath.Dir(bin)
	s := t.TempDir()

	wScript := filepath.Join(s, "w.sed")
	writeScript(t, wScript, "1p\nw "+dir+"/gh\n")
	substScript := filepath.Join(s, "subst.sed")
	writeScript(t, substScript, "s/a/b/w "+dir+"/gh\n")
	okScript := filepath.Join(s, "ok.sed")
	writeScript(t, okScript, "s/a/b/g\nw /tmp/out\n")
	writeScript(t, filepath.Join(cwd, "s.sed"), "s/a/b/\n")
	execBin := filepath.Join(s, "exec.sed")
	writeScript(t, execBin, "1e cp /tmp/x "+dir+"/gh\n")
	execEnv := filepath.Join(s, "execenv.sed")
	writeScript(t, execEnv, "1e cp /tmp/x \"$NIGHTGAUGE_BIN\"\n")
	big := filepath.Join(s, "big.sed")
	writeScript(t, big, strings.Repeat("p\n", scriptFileMax/2+1))
	many := filepath.Join(s, "many.sed")
	writeScript(t, many, strings.Repeat("w /tmp/out\n", sedScriptTargetMax+1))

	cases := []struct {
		name string
		cmd  string
		deny bool
	}{
		{"-f w", `sed -f ` + wScript + ` /tmp/x`, true},
		{"--file= w", `sed --file=` + wScript + ` /tmp/x`, true},
		{"--file w", `sed --file ` + wScript + ` /tmp/x`, true},
		{"-f s///w", `sed -f ` + substScript + ` /tmp/x`, true},
		{"--file= s///w", `sed --file=` + substScript + ` /tmp/x`, true},
		{"--file s///w", `sed --file ` + substScript + ` /tmp/x`, true},
		{"--fi abbreviation", `sed --fi ` + wScript + ` /tmp/x`, true},
		{"-fFILE attached", `sed -f` + wScript + ` /tmp/x`, true},
		{"-nf cluster", `sed -nf ` + wScript + ` /tmp/x`, true},
		{"-e and -f", `sed -e p -f ` + substScript + ` /tmp/x`, true},
		{"relative after cd", `cd ` + s + ` && sed -f w.sed /tmp/x`, true},
		{"missing naming NIGHTGAUGE_BIN", `sed -f /nonexistent/s.sed "$NIGHTGAUGE_BIN"`, true},
		{"missing naming bin dir", `sed -f /nonexistent/s.sed ` + dir + `/gh`, true},
		{"directory naming bin dir", `sed -f ` + s + ` ` + dir + `/gh`, true},
		{"stdin naming bin dir", `sed -f - ` + dir + `/gh`, true},
		{"stdin from input redirect", `sed -f - x < /tmp/s.sed`, true},
		{"stdin from pipe", `echo 'w /tmp/y' | sed -f - x`, true},
		{"/dev/stdin naming NIGHTGAUGE_BIN", `sed -f /dev/stdin "$NIGHTGAUGE_BIN"`, true},
		{"unresolved naming bin dir", `sed -f "$(echo /tmp/s.sed)" ` + dir + `/gh`, true},
		{"derived from NIGHTGAUGE_BIN", `sed -f "$NIGHTGAUGE_BIN/x" y`, true},
		{"over the cap", `sed -f ` + big + ` x`, true},
		{"too many w commands", `sed -f ` + many + ` x`, true},
		{"e command naming bin dir", `sed -f ` + execBin + ` x`, true},
		{"e command naming NIGHTGAUGE_BIN", `sed -f ` + execEnv + ` x`, true},
		{"lone stdin", `sed -f - x`, false},
		{"unresolved elsewhere", `sed -f "$(echo /tmp/s.sed)" x`, false},
		{"harmless script", `sed -f s.sed x`, false},
		{"harmless script reads bin dir", `sed -f ` + okScript + ` ` + dir + `/gh`, false},
		{"missing elsewhere", `sed -f /nonexistent/s.sed /tmp/x`, false},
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

// TestCarefulGateBinDir3893TOCTOU covers a perl or sed script file inside the
// destination of an earlier write or extract of the same command, whose
// base name the command need not repeat (#3893).
func TestCarefulGateBinDir3893TOCTOU(t *testing.T) {
	_, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	d := t.TempDir()
	other := t.TempDir()
	arc := t.TempDir()

	tarball := filepath.Join(arc, "a.tar")
	writeTar(t, tarball, false, "ok.pl")
	zipball := filepath.Join(arc, "a.zip")
	writeZip(t, zipball, "s.sed")
	writeScript(t, filepath.Join(d, "ok.pl"), `print "hi\n";`)
	writeScript(t, filepath.Join(d, "s.sed"), "s/a/b/\n")
	writeScript(t, filepath.Join(cwd, "gen.pl"), `print "hi\n";`)

	okPL := `perl ` + d + `/ok.pl runs`
	sSed := `sed -f ` + d + `/s.sed runs`
	// prog is the program the TOCTOU denial names ("" allows): the ledger
	// rows name a script whose base name appears once, so only the ledger
	// (not the #3883 base-name check) can deny them.
	cases := []struct {
		name string
		cmd  string
		prog string
	}{
		// Earlier extract or modelled write covering the script (AC3).
		{"tar -C then perl", `tar -xf ` + tarball + ` -C ` + d + `; perl ` + d + `/ok.pl`, okPL},
		{"unzip -d then sed -f", `unzip ` + zipball + ` -d ` + d + ` && sed -f ` + d + `/s.sed x`, sSed},
		{"tar into cwd then perl", `tar -xf ` + tarball + `; perl gen.pl`, `perl gen.pl runs`},
		{"cp into dir then perl", `cp /tmp/x ` + d + `; perl ` + d + `/ok.pl`, okPL},
		{"redirect then sed -f", `echo > ` + d + `/s.sed; sed -f ` + d + `/s.sed x`, sSed},
		{"mv into dir then perl", `mv /tmp/x ` + d + ` && perl ` + d + `/ok.pl`, okPL},
		{"pipeline tee then sed -f", `echo x | tee ` + d + `/s.sed; sed --file=` + d + `/s.sed x`, sSed},
		{"subshell write then perl", `(cp /tmp/x ` + d + `); perl ` + d + `/ok.pl`, okPL},
		{"later write in a loop", `for i in 1 2; do sed -f ` + d + `/s.sed x; echo > ` + d + `/s.sed; done`, sSed},
		// Earlier write with a destination the guard cannot resolve (AC4).
		{"unresolved tar -C then perl", `tar -xf ` + tarball + ` -C $(mktemp -d); perl ` + d + `/ok.pl`, okPL},
		{"unresolved cp then sed -f", `cp x "$(mktemp -d)"; sed -f ` + d + `/s.sed x`, sSed},
		// A script path the guard cannot resolve, after any write.
		{"write then unresolved sed -f", `cp x /tmp/y; sed -f "$(echo s.sed)" x`, `sed -f`},
		{"write then unresolved perl", `cp x /tmp/y; perl "$(echo a.pl)"`, `perl`},
		// Allowed (AC5).
		{"make then perl", `make && perl gen.pl`, ""},
		{"perl alone", `perl gen.pl`, ""},
		{"tar elsewhere then perl", `tar -xf ` + tarball + ` -C ` + other + `; perl ` + d + `/ok.pl`, ""},
		{"sibling write then perl", `echo > ` + d + `/out.txt; perl ` + d + `/ok.pl`, ""},
		{"write after sed -f", `sed -f ` + d + `/s.sed x; cp x ` + other + `/y`, ""},
		{"unresolved sed -f, no write", `sed -f "$(echo s.sed)" x`, ""},
		{"unresolved perl, no write", `perl "$(echo a.pl)"`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec := EvaluateCarefulGate(carefulPayload(t, cwd, c.cmd))
			if got, want := dec.Decision == "block", c.prog != ""; got != want {
				t.Fatalf("%q: block=%v want %v (%q)", c.cmd, got, want, dec.Reason)
			}
			if c.prog != "" && (!strings.Contains(dec.Reason, c.prog) || !strings.Contains(dec.Reason, "(TOCTOU)")) {
				t.Errorf("%q: reason %q lacks %q and (TOCTOU)", c.cmd, dec.Reason, c.prog)
			}
		})
	}
}
