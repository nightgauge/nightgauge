package hooks

import (
	"os"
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
	// An executing script's input is read (#4021): allowed cases need one.
	in := filepath.Join(t.TempDir(), "sedin4021.txt")
	if err := os.WriteFile(in, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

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
		{"s///e escaped bin dir", `sed 's/^/touch ` + strings.ReplaceAll(dir, "/", `\/`) + `\/gh/e' /tmp/f`, true},
		{"no exec escaped bin dir", `sed 's/` + strings.ReplaceAll(dir, "/", `\/`) + `\/gh/X/' /tmp/f`, false},
		{"cwd inside bin dir", `cd ` + dir + ` && sed '1e touch gh' /tmp/f`, true},
		{"unresolved elsewhere", `sed -e "$(cat /tmp/s.sed)" ` + in, false},
		{"plain substitution", `sed -e 's/a/b/g' /tmp/f`, false},
		{"reads bin dir without exec", `sed -e 's/a/b/' ` + dir + `/gh`, false},
		{"replaces bin dir path", `sed 's|` + dir + `|X|' /tmp/f`, false},
		{"matches bin dir path", `sed -n '\|` + dir + `/gh|p' /tmp/f`, false},
		{"e inside a word", `sed 's/hello ` + dir + `/x/' /tmp/f`, false},
		{"exec naming neither", `sed '1e echo hi' ` + in, false},
		{"no exec from cwd inside bin dir", `cd ` + dir + ` && sed 's/a/b/' /tmp/f`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !c.deny && strings.Contains(dir, "/e") {
				t.Skipf("bin dir %q has a segment starting with e, which sedExecs counts", dir)
			}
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

// TestCarefulGateBinDirSedExecScriptFile covers sed -f script files whose e
// command or s///e flag runs a shell naming the bin dir or NIGHTGAUGE_BIN:
// they are denied, and a script file that does not execute is allowed (#3885).
func TestCarefulGateBinDirSedExecScriptFile(t *testing.T) {
	bin, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	dir := filepath.Dir(bin)
	s := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		p := filepath.Join(s, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	execCmd := write("exec.sed", "1e cp /tmp/x "+dir+"/gh\n")
	execFlag := write("flag.sed", "s/^/touch "+strings.ReplaceAll(dir, "/", `\/`)+`\/gh/e`+"\n")
	execFlagEnv := write("flagenv.sed", "s/^/cp x $NIGHTGAUGE_BIN/e\n")
	plain := write("plain.sed", "s/a/b/g\n")

	// A file naming a form raw is denied by sedScriptFile as sed -f; an
	// escaped form is decoded by the joined check, as sed e (#4047).
	cases := []struct {
		name, cmd, verb string
		deny            bool
	}{
		{"-f e command", `sed -f ` + execCmd + ` /tmp/f`, sedVerb, true},
		{"-f s///e flag", `sed -f ` + execFlag + ` /tmp/f`, sedExecVerb, true},
		{"--file= s///e flag", `sed --file=` + execFlag + ` /tmp/f`, sedExecVerb, true},
		{"-f s///e naming NIGHTGAUGE_BIN", `sed -f ` + execFlagEnv + ` /tmp/f`, sedVerb, true},
		{"-f without exec", `sed -f ` + plain + ` /tmp/f`, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !c.deny && (strings.Contains(dir, "/e") || strings.Contains(s, "/e")) {
				t.Skipf("fixture dir has a segment starting with e, which sedExecs counts")
			}
			d := EvaluateCarefulGate(carefulPayload(t, cwd, c.cmd))
			if got := d.Decision == "block"; got != c.deny {
				t.Errorf("%q: block=%v want %v (%q)", c.cmd, got, c.deny, d.Reason)
			}
			if c.deny && !strings.Contains(d.Reason, "blocked: "+c.verb+" ") {
				t.Errorf("%q: reason %q does not name %q", c.cmd, d.Reason, c.verb)
			}
		})
	}
}

// TestCarefulGateBinDirSedExecShell runs an executing sed script's shell text
// through the guard's shell evaluation, as sh -c's script is: spellings a
// substring match misses ($HOME, ~, quote splicing, \xHH escapes) are denied
// in a command that names neither the bin dir nor NIGHTGAUGE_BIN (#3885).
func TestCarefulGateBinDirSedExecShell(t *testing.T) {
	bin, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	dir := filepath.Dir(bin)
	root := filepath.Dir(dir)
	t.Setenv("HOME", root)
	hex := strings.ReplaceAll(dir, "/", `\x2f`)
	script := filepath.Join(t.TempDir(), "home.sed")
	if err := os.WriteFile(script, []byte("s/^/cp x $HOME\\/bin\\/gh/e\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(t.TempDir(), "sedin4021.txt")
	if err := os.WriteFile(in, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// #4037: an input line that completes the command a script starts.
	tail := filepath.Join(t.TempDir(), "sedin4037.txt")
	if err := os.WriteFile(tail, []byte("ME/bin/gh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	slashed := strings.ReplaceAll(root, "/", `\/`)
	inTail := filepath.Join(t.TempDir(), "sedin4037in.txt")
	if err := os.WriteFile(inTail, []byte("in/gh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	inOther := filepath.Join(t.TempDir(), "sedin4037out.txt")
	if err := os.WriteFile(inOther, []byte("oot/gh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	binTail := filepath.Join(t.TempDir(), "sedin4037bin.txt")
	if err := os.WriteFile(binTail, []byte("BIN\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name, cwd, cmd, reason string
		deny                   bool
	}{
		{"e command $HOME", cwd, `sed '1e cp /tmp/x $HOME/bin/gh' /tmp/f`, "cp", true},
		{"e command tilde", cwd, `sed '1e cp /tmp/x ~/bin/gh' /tmp/f`, "cp", true},
		{"e command quote splice", cwd, `sed '1e cp /tmp/x ` + root + `/bi""n/gh' /tmp/f`, "cp", true},
		{"s///e $HOME", cwd, `sed 's/^/cp x $HOME\/bin\/gh/e' /tmp/f`, "cp", true},
		{"s///e hex escapes", cwd, `sed 's/^/touch ` + hex + `\x2fgh/e' /tmp/f`, sedExecVerb, true},
		{"s///e hex NIGHTGAUGE_BIN", cwd, `sed 's/^/cp x $NIGHTGAUGE\x5fBIN/e' /tmp/f`, sedExecVerb, true},
		{"-f s///e $HOME", cwd, `sed -f ` + script + ` /tmp/f`, "cp", true},
		{"cwd payload inside bin dir", dir, `sed '1e touch gh' /tmp/f`, "run from the cwd", true},
		{"e command after address with s", cwd, `sed '/ s/p;1e cp /tmp/x $HOME/bin/gh' /tmp/f`, "cp", true},
		{"s///e after address with s", cwd, `sed '/x s/p;s/^/cp x $HOME\/bin\/gh/e' /tmp/f`, "cp", true},
		{"bare e after s", cwd, `sed 's/^/cp x $HOME\/bin\/gh/;e' /tmp/f`, "cp", true},
		{"bare e after split s", cwd, `sed 's/^/cp x $HO/;s/$/ME\/bin\/gh/;e' /tmp/f`, "cp", true},
		{"e after branch label", cwd, `sed 'b end e cp x $HOME/bin/gh' /tmp/f`, "cp", true},
		{"e after comment backslash", cwd, "sed '# c \\\n1e cp /tmp/x $HOME/bin/gh' /tmp/f", "cp", true},
		{"e command elsewhere", cwd, `sed '1e cp /tmp/x $HOME/other/gh' ` + in, "", false},
		{"s///e elsewhere", cwd, `sed 's/^/cp x \/tmp\/y/e' ` + in, "", false},
		{"s///e completed by input", cwd, `sed 's/^/cp x $HO/e' ` + tail, "completing a command", true},
		{"bare e completed by input", cwd, `sed 's/^/cp x $HO/;e' ` + tail, "completing a command", true},
		{"-e e completed by input", cwd, `sed -e 's/^/cp x $HO/' -e e ` + tail, "completing a command", true},
		{"s///e input completes NIGHTGAUGE_BIN", cwd, `sed 's/^/cat $NIGHTGAUGE_/e' ` + binTail, "sed e", true},
		{"s///e input completes literal path", cwd, `sed 's/^/cp x ` + slashed + `\/b/e' ` + inTail, "completing a command", true},
		{"bare e input completes literal path", cwd, `sed 's/^/cp x ` + slashed + `\/b/;e' ` + inTail, "completing a command", true},
		{"s///e input completes elsewhere", cwd, `sed 's/^/cp x ` + slashed + `\/b/e' ` + inOther, "", false},
		{"s without e over input", cwd, `sed 's/^/cp x $HO/' ` + tail, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := EvaluateCarefulGate(carefulPayload(t, c.cwd, c.cmd))
			if got := d.Decision == "block"; got != c.deny {
				t.Errorf("%q: block=%v want %v (%q)", c.cmd, got, c.deny, d.Reason)
			}
			if c.deny && !strings.Contains(d.Reason, c.reason) {
				t.Errorf("%q: reason %q does not contain %q", c.cmd, d.Reason, c.reason)
			}
		})
	}
}

// TestSedExecs pins sedExecs: an e command or an s///e counts, read from
// sedParse's structural parse (#3885).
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
		// Parsed structurally: a letter delimiter and a \cREc address keep e,
		// and a path whose letters spell me or ge is not a flag (#3885).
		"szxzcp /tmp/x /b/ghze":        true,
		"\\zxze cp /tmp/x /b/gh":       true,
		"/ s/p;1e cp x y":              true,
		"s|/home/u/.nightgauge/bin|X|": false,
		"/\\/home\\/u\\/.nightgauge/p": false,
	}
	for script, want := range cases {
		if got := sedExecs(script); got != want {
			t.Errorf("sedExecs(%q) = %v, want %v", script, got, want)
		}
	}
}

// TestCarefulGateBinDirSed4047 pins #4047: a -f script is judged joined with
// the other -e scripts and -f files, in argument order, like the same inline
// script (Parts A, B); an executing script the model does not evaluate, such
// as one assembling its command in the hold space, is denied (Part C); and
// under -z/--null-data input is split on NUL, so a record whose lines s/\n//
// joins is judged whole (Part D). verb is the denial's verb: sed e for a
// denial the guard makes itself, the completed command's own verb when that
// command's evaluation denies it, as the same inline script's does.
func TestCarefulGateBinDirSed4047(t *testing.T) {
	bin, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	dir := filepath.Dir(bin)
	root := filepath.Dir(dir)
	t.Setenv("HOME", root)
	s := t.TempDir()
	write := func(name, body string) string {
		t.Helper()
		p := filepath.Join(s, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	tail := write("tail4047.txt", "ME/bin/gh\n")
	hello := write("hello4047.txt", "hello\n")
	seed := write("seed4047.txt", "OM\n")
	blank := write("blank4047.txt", "\n")
	aSed := write("a4047.sed", "s/^/cp x $HO/e\n")
	touch := write("touch4047.sed", "1e touch gh\n")
	echo := write("echo4047.sed", "1e echo hi\n")
	aFront := write("afront4047.sed", "s/^/cp x $HO/\n")
	front := write("front4047.sed", "s/.*/cp x $HO/\n")
	back := write("back4047.sed", "s/$/ME\\/bin\\/gh/;e\n")
	split := write("split4047.txt", "cp x $HOME/b\nin/gh")
	whole := write("whole4047.txt", "cp x $HOME/bin/\ngh")
	other := write("other4047.txt", "cp x $HOME/b\noot/gh")
	records := write("records4047.txt", strings.Repeat("a\x00", sedInputLineMax))

	const sedE, cp = sedExecVerb, "cp"
	cases := []struct {
		name, cwd, cmd, verb, reason string
		deny                         bool
	}{
		// A: one -f file completed by an input line, as its inline twin.
		{"A -f completed by input", cwd, `sed -f ` + aSed + ` ` + tail, sedE, "completing a command", true},
		{"A inline twin", cwd, `sed 's/^/cp x $HO/e' ` + tail, sedE, "completing a command", true},
		// A: a -f script gets the inline script's command and cwd rules.
		{"A -f from a cwd inside the bin dir", dir, `sed -f ` + touch + ` ` + hello, sedE, "run from the cwd", true},
		{"A -f in a command naming NIGHTGAUGE_BIN", cwd, `sed -f ` + echo + ` ` + hello + `; echo "$NIGHTGAUGE_BIN"`, sedE, "naming binDir", true},
		{"A -f naming neither", cwd, `sed -f ` + echo + ` ` + hello, "", "", false},
		// B: the executing command is completed only across two -f files.
		// A blank input line is not modelled, so only the joined script
		// sees the command the two files build from an empty pattern space.
		{"B joined -f files over a blank line", cwd, `sed -f ` + aFront + ` -f ` + back + ` ` + blank, cp, "writes", true},
		{"B joined -f files, -e between", cwd, `sed -f ` + front + ` -e p -f ` + back + ` ` + hello, cp, "writes", true},
		{"B joined -f files over input", cwd, `sed -f ` + front + ` -f ` + back + ` ` + hello, cp, "writes", true},
		// C: hold-space assembly, no bin-dir form in the script.
		{"C hold-space assembly", cwd, `sed 'x;s/.*/cp x $H/;G;s/\n//;s/$/E\/bin\/gh/;e' ` + seed, sedE, "cannot evaluate", true},
		{"C h", cwd, `sed 's/^/echo /;h;e' ` + hello, sedE, "cannot evaluate", true},
		{"C H", cwd, `sed 'H;s/$//e' ` + hello, sedE, "cannot evaluate", true},
		{"C g", cwd, `sed 'g;e' ` + hello, sedE, "cannot evaluate", true},
		{"C G", cwd, `sed 'G;s/^//e' ` + hello, sedE, "cannot evaluate", true},
		{"C x", cwd, `sed 'x;e' ` + hello, sedE, "cannot evaluate", true},
		{"C -f hold space", cwd, `sed -f ` + write("x4047.sed", "x;e\n") + ` ` + hello, sedE, "cannot evaluate", true},
		{"C hold space without exec", cwd, `sed 'h;x;G;s/a/b/' ` + hello, "", "", false},
		// D: -z splits input on NUL.
		{"D -z joins lines", cwd, `sed -z 's/\n//;e' ` + split, sedE, "completing a command", true},
		{"D --null-data", cwd, `sed --null-data 's/\n//;e' ` + split, sedE, "completing a command", true},
		{"D --null", cwd, `sed --null 's/\n//;e' ` + split, sedE, "completing a command", true},
		{"D --zero-terminated", cwd, `sed --zero-terminated 's/\n//;e' ` + split, sedE, "completing a command", true},
		{"D -nz cluster", cwd, `sed -nz 's/\n//;e' ` + split, sedE, "completing a command", true},
		{"D -zE cluster", cwd, `sed -zE 's/\n//;e' ` + split, sedE, "completing a command", true},
		{"D -ze attached", cwd, `sed -ze 's/\n//;e' ` + split, sedE, "completing a command", true},
		{"D -z counts records", cwd, `sed -z 's/^//;e' ` + records, sedE, "too many lines to inspect", true},
		// The issue's own form: its first line writes the bin dir alone.
		{"D -z issue form", cwd, `sed -z 's/\n//;e' ` + whole, cp, "writes", true},
		{"D -z elsewhere", cwd, `sed -z 's/\n//;e' ` + other, "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !c.deny && (strings.Contains(root, "/e") || strings.Contains(s, "/e")) {
				t.Skipf("fixture dir has a segment starting with e, which sedExecs counts")
			}
			d := EvaluateCarefulGate(carefulPayload(t, c.cwd, c.cmd))
			if got := d.Decision == "block"; got != c.deny {
				t.Fatalf("%q: block=%v want %v (%q)", c.cmd, got, c.deny, d.Reason)
			}
			if !c.deny {
				return
			}
			if !strings.Contains(d.Reason, "blocked: "+c.verb+" ") {
				t.Errorf("%q: reason %q does not name %q", c.cmd, d.Reason, c.verb)
			}
			if !strings.Contains(d.Reason, c.reason) {
				t.Errorf("%q: reason %q does not contain %q", c.cmd, d.Reason, c.reason)
			}
		})
	}
}
