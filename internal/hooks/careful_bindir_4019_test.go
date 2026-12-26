package hooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPerlOptsLoop pins #4019's option parsing: -n and -p (and -a and -F,
// which imply -n) make a loop, and an option's value can neither hide nor
// forge a loop letter.
func TestPerlOptsLoop(t *testing.T) {
	vals := func(ws ...string) []shVal {
		out := make([]shVal, len(ws))
		for i, w := range ws {
			out[i] = shVal{val: w, ok: true}
		}
		return out
	}
	cases := []struct {
		args   []string
		loop   bool
		nul    bool
		inputs []string
	}{
		{[]string{"-ne", "system"}, true, false, nil},
		{[]string{"-pe", "system $_", "/tmp/a", "/tmp/b"}, true, false, []string{"/tmp/a", "/tmp/b"}},
		{[]string{"-lne", "exec $_"}, true, false, nil},
		{[]string{"-0777ne", "eval"}, true, true, nil},
		{[]string{"-n", "-e", "system"}, true, false, nil},
		{[]string{"-wnl", "-e", "system"}, true, false, nil},
		{[]string{"-l0n", "-e", "system"}, true, false, nil},
		{[]string{"-i.bakn", "-e", "system"}, false, false, nil},
		{[]string{"-e", "n", "-w"}, false, false, nil},
		{[]string{"-Mn", "-e", "system"}, false, false, nil},
		{[]string{"-M", "n", "-e", "system"}, false, false, nil},
		{[]string{"-F,", "-e", "system"}, true, false, nil},
		{[]string{"-e", "system", "--", "-n"}, false, false, []string{"-n"}},
		{[]string{"-e", "system", "-", "x"}, false, false, []string{"-", "x"}},
		{[]string{"-CSDn", "-e", "system"}, true, false, nil},
		{[]string{"-Can", "-e", "system"}, true, false, nil},
		{[]string{"-ane", "system"}, true, false, nil},
		{[]string{"-a", "-e", "system"}, true, false, nil},
		{[]string{"-0a", "-e", "system"}, true, true, nil},
		{[]string{"-0F,", "-e", "system"}, true, true, nil},
		{[]string{"-00n", "-e", "system"}, true, true, nil},
		{[]string{"-0x1F", "-ne", "system"}, true, true, nil},
		{[]string{"-0x1Fn", "-e", "system"}, false, true, nil}, // -0 -x1Fn
		{[]string{"-l00000n", "-e", "system"}, true, true, nil},
		{[]string{"-dne", "system"}, true, false, nil},
		{[]string{"-dtne", "system"}, true, false, nil},
		{[]string{"-d:Foon", "-e", "system"}, false, false, nil},
		{[]string{"-dt=n", "-e", "system"}, false, false, nil},
		{[]string{"-Dxn", "-e", "system"}, false, false, nil},
		{[]string{"-i.bak -n", "-e", "system"}, true, false, nil},
		{[]string{"-l0000n", "-e", "system"}, true, false, nil},
		{[]string{"-l1110n", "-e", "system"}, true, true, nil},
		{[]string{"-ne"}, true, false, nil},
		{[]string{"-Dt -n", "-e", "system"}, true, false, nil},
		{[]string{"-w fn", "s.pl"}, false, false, []string{"s.pl"}},
		{[]string{"-Dtn", "-e", "system"}, false, false, nil},
		{[]string{"-Vne", "system"}, true, false, nil},
		{[]string{"-V:n", "-e", "1"}, false, false, nil},
		{[]string{"-w n", "s.pl"}, false, false, []string{"s.pl"}},
		{[]string{"-w  -n", "s.pl"}, true, false, []string{"s.pl"}},
		{[]string{"-w I", "s.pl"}, false, false, []string{"s.pl"}},
		{[]string{"-w ", "s.pl"}, false, false, []string{"s.pl"}},
		{[]string{"-w \t-e", "-ne", "system", "f"}, true, false, []string{"f"}},
		{[]string{"-w \t-I", "-ne", "system", "f"}, true, false, []string{"f"}},
		{[]string{"-w\r-e", "-ne", "system", "f"}, true, false, []string{"f"}},
		{[]string{"-i.bak\r-e", "-ne", "system", "f"}, true, false, []string{"f"}},
		{[]string{"-C\n -ne", "system", "f"}, true, false, []string{"f"}},
		{[]string{"-C\n\n -ne", "system", "f"}, true, false, []string{"f"}},
		{[]string{"-CS\r\nD -ne", "system", "f"}, true, false, []string{"f"}},
		{[]string{"-C7\r-e", "-ne", "system", "f"}, true, false, []string{"f"}},
		{[]string{"-w-e", "s.pl", "f"}, false, false, []string{"s.pl", "f"}},
		{[]string{"-w-", "-n"}, false, false, []string{"-n"}},
		{[]string{"-w -- ", "-n"}, false, false, []string{"-n"}},
		{[]string{"-CI", "-ne", "system", "f"}, true, false, []string{"f"}},
		{[]string{"-0xaF", "-e", "system"}, false, true, nil},
		{[]string{"-w", "-e", "system"}, false, false, nil},
	}
	for _, c := range cases {
		o := perlOpts(vals(c.args...))
		loop, seps, inputs := o.loop, o.seps, o.inputs
		if loop != c.loop {
			t.Errorf("perlOpts(%q) loop=%v want %v", c.args, loop, c.loop)
		}
		if got := strings.Contains(seps, "\x00"); got != c.nul {
			t.Errorf("perlOpts(%q) NUL separator=%v want %v", c.args, got, c.nul)
		}
		var got []string
		for _, in := range inputs {
			got = append(got, in.val)
		}
		if strings.Join(got, " ") != strings.Join(c.inputs, " ") {
			t.Errorf("perlOpts(%q) inputs=%q want %q", c.args, got, c.inputs)
		}
	}
}

// TestPerlRunsInputRE pins which program texts can run their input (#4019).
func TestPerlRunsInputRE(t *testing.T) {
	for prog, want := range map[string]bool{
		"system":              true,
		"system $_":           true,
		"`$_`":                true,
		"qx($_)":              true,
		"exec $_":             true,
		"eval":                true,
		"readpipe":            true,
		`open(F, $_)`:         true,
		"do $_":               true,
		"require $_":          true,
		`s/(.*)/$1/ee`:        true,
		`s/x/y/ee;`:           true,
		"print":               false,
		`s/a/b/e`:             false,
		`s/a/b/ge`:            false,
		`print "undo"`:        false,
		`print $systemd`:      false,
		`print "redone"`:      false,
		"say":                 false,
		`s/a/b/`:              false,
		`s/a/b/g`:             false,
		`tr/a-z/A-Z/`:         false,
		`print if /tree/`:     false,
		`print "free"`:        false,
		`$n++; END{print $n}`: false,
	} {
		if got := perlRunsInputRE.MatchString(prog); got != want {
			t.Errorf("perlRunsInputRE(%q) = %v, want %v", prog, got, want)
		}
	}
}

// TestCarefulGateBinDirPerlLoop pins #4019 at the gate: a -n/-p program that
// runs its input is denied in a command naming binDir or NIGHTGAUGE_BIN, when
// its stdin is redirected, and over an input file the guard denies; read-only
// loops and loops over a benign input file stay allowed. A piped loop that runs
// its input is denied whatever the pipe carries (#4161).
func TestCarefulGateBinDirPerlLoop(t *testing.T) {
	bin, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	dir := filepath.Dir(bin)
	root := filepath.Dir(dir)
	t.Setenv("HOME", root)
	write := func(name, body string) string {
		f := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return f
	}
	benign := write("benign4019.txt", "echo hi\ncp x /tmp/y\n")
	names := write("names4019.txt", "cp x "+dir+"/gh\n")
	namesEnv := write("namesenv4019.txt", "cp x $NIGHTGAUGE_BIN\n")
	home := write("home4019.txt", "echo ok\ncp x $HOME/bin/gh\n")
	nul := write("nul4019.txt", "echo ok\x00cp x $HOME/bin/gh\x00")
	inner := write("inner4019.txt", "echo ok\n")
	nestedPerl := write("nestedperl4019.txt", "perl -ne system "+inner+"\n")
	nestedSed := write("nestedsed4019.txt", "sed e "+inner+"\n")
	var mixed strings.Builder
	for i := 0; i < sedInputLineMax/2+1; i++ {
		mixed.WriteString("echo a\nb\x00")
	}
	many := write("many4019.txt", mixed.String())
	missing := filepath.Join(t.TempDir(), "missing4019.txt")

	cases := []struct {
		name, cmd, reason string
		deny              bool
	}{
		{"piped -ne system", `printf 'cp x ` + dir + `/gh' | perl -ne system`, "running its input", true},
		{"piped -pe system $_", `printf 'cp x ` + dir + `/gh' | perl -pe 'system $_'`, "running its input", true},
		{"piped backticks", `printf 'cp x ` + dir + `/gh' | perl -ne '` + "`$_`" + `'`, "running its input", true},
		{"piped qx", `printf 'cp x ` + dir + `/gh' | perl -ne 'qx($_)'`, "running its input", true},
		{"piped -lne exec", `printf 'cp x ` + dir + `/gh' | perl -lne 'exec $_'`, "running its input", true},
		{"piped -n -e system", `printf 'cp x ` + dir + `/gh' | perl -n -e system`, "running its input", true},
		{"piped -0777ne eval", `printf 'cp x ` + dir + `/gh' | perl -0777ne 'eval'`, "running its input", true},
		{"piped s///ee", `printf 'cp x ` + dir + `/gh' | perl -pe 's/(.*)/$1/ee'`, "running its input", true},
		{"piped NIGHTGAUGE_BIN", `printf 'cp x $NIGHTGAUGE_BIN' | perl -ne system`, "running its input", true},
		{"unresolved program", `printf 'cp x ` + dir + `/gh' | perl -ne "$P"`, "running its input", true},
		{"redirected stdin", `perl -ne system < /tmp/c4019`, inputRedirectReason, true},
		{"input names binDir", `perl -ne system ` + names, "naming " + dir, true},
		{"input names NIGHTGAUGE_BIN", `perl -ne system ` + namesEnv, "naming " + binDirEnvVar, true},
		{"input line the guard denies", `perl -ne system ` + home, "cp writes " + dir + "/gh", true},
		{"-0 input record the guard denies", `perl -0ne system ` + nul, "cp writes " + dir + "/gh", true},
		{"-0a hides no loop", `printf 'cp x ` + dir + `/gh' | perl -0a -e 'system $_'`, "running its input", true},
		{"stdin operand redirected", `perl -ne system - < /tmp/c4019`, inputRedirectReason, true},
		{"-0 input over the record cap", `perl -0ne system ` + many, "too many lines to inspect", true},
		{"unreadable input", `perl -ne system ` + missing, "cannot be read", true},
		{"perl input inside a sed input", `sed e ` + nestedPerl, "another sed input", true},
		{"sed input inside a perl input", `perl -ne system ` + nestedSed, "another perl input", true},

		{"piped benign", `printf 'cp x /tmp/y' | perl -ne system`, scriptTOCTOUReason, true},
		{"piped benign stdin operand", `printf 'cp x /tmp/y' | perl -ne system -`, scriptTOCTOUReason, true},
		{"print-only piped", `printf x | perl -ne print`, "", false},
		{"print-only over binDir", `perl -ne print ` + dir + `/gh`, "", false},
		{"s/// over a file", `perl -pe s/a/b/ /tmp/f4019`, "", false},
		{"benign input file", `perl -ne system ` + benign, "", false},
		{"print-only over named input", `perl -ne print ` + names, "", false},
		{"not a loop", `perl -e 'system "ls"'`, "", false},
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

func TestPerlShebangLoop(t *testing.T) {
	cases := []struct {
		body            string
		skip, loop, nul bool
	}{
		{"#!/usr/bin/perl -n\nsystem;\n", false, true, false},
		{"#!/usr/bin/env perl -wp\n", false, true, false},
		{"#!/usr/bin/perl -0777n\n", false, true, true},
		{"#!/usr/bin/perl -w\n", false, false, false},
		{"#!/bin/sh -n\n", false, false, false},
		{"system;\n", false, false, false},
		{"\xEF\xBB\xBF#!/usr/bin/perl -n\n", false, true, false},
		{"junk\n#!perl -n\n", false, false, false},
		{"junk\n#!perl -n\n", true, true, false},
		{"#!/usr/bin/perl -I /tmp -n\n", false, true, false},
		{"#!/usr/bin/perl -I /tmp -0n\n", false, true, true},
		{"#!/usr/bin/perl -I/tmp -n\n", false, true, false},
		{"#!/usr/bin/perl -dn\n", false, true, false},
		{"#!/usr/bin/perl foo -n\n", false, true, false},
		{"#!/usr/bin/perl -I a b -n\n", false, true, false},
		{"#!/usr/bin/perl -0\n", false, false, true},
		{"#!/usr/bin/perl -I x -0 -n\n", false, true, true},
	}
	for _, c := range cases {
		if loop, nul := perlShebangLoop([]byte(c.body), c.skip); loop != c.loop || nul != c.nul {
			t.Errorf("%q: loop=%v nul=%v want %v %v", c.body, loop, nul, c.loop, c.nul)
		}
	}
}

// TestCarefulGateBinDirPerlScriptLoop pins #4160: a -n/-p loop whose program
// is a script file is judged as an -e loop is.
func TestCarefulGateBinDirPerlScriptLoop(t *testing.T) {
	bin, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	dir := filepath.Dir(bin)
	t.Setenv("HOME", filepath.Dir(dir))
	tmp := t.TempDir()
	write := func(name, body string) string {
		f := filepath.Join(tmp, name)
		if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return f
	}
	run := write("run4160.pl", "system $_;\n")
	printer := write("print4160.pl", "print;\n")
	shebang := write("shebang4160.pl", "#!/usr/bin/perl -n\nsystem $_;\n")
	names := write("names4160.txt", "cp x "+dir+"/gh\n")
	home := write("home4160.txt", "echo ok\ncp x $HOME/bin/gh\n")
	benign := write("benign4160.txt", "echo hi\n")
	nulShebang := write("nul4160.pl", "#!/usr/bin/perl -0n\nsystem $_;\n")
	nulInput := write("nul4160.txt", "echo ok\x00cp x $HOME/bin/gh\x00")
	shebangPrint := write("shebangprint4160.pl", "#!/usr/bin/perl -n\nprint;\n")
	skipped := write("skip4160.txt", "junk\n#!perl -n\nsystem $_;\n")
	missing := filepath.Join(tmp, "missing4160.pl")

	cases := []struct {
		name, cmd, reason string
		deny              bool
	}{
		{"piped -n script", `printf 'cp x ` + dir + `/gh' | perl -n ` + run, "running its input", true},
		{"piped NIGHTGAUGE_BIN", `printf 'cp x $NIGHTGAUGE_BIN' | perl -n ` + run, "running its input", true},
		{"input names binDir", `perl -n ` + run + ` ` + names, "naming " + dir, true},
		{"input line the guard denies", `perl -n ` + run + ` ` + home, "cp writes " + dir + "/gh", true},
		{"-p redirected stdin", `perl -p ` + run + ` < /tmp/c4160`, inputRedirectReason, true},
		{"#! -n script piped", `printf 'cp x ` + dir + `/gh' | perl ` + shebang, "running its input", true},

		{"unresolved script over input", `perl -n "$S" ` + home, "cp writes " + dir + "/gh", true},
		{"missing script over input", `perl -n ` + missing + ` ` + home, "cp writes " + dir + "/gh", true},
		{"unresolved script redirected", `perl -p "$S" < /tmp/c4160`, inputRedirectReason, true},
		{"#! -0n script over NUL input", `perl ` + nulShebang + ` ` + nulInput, "cp writes " + dir + "/gh", true},
		{"#! -n script over input", `perl ` + shebang + ` ` + home, "cp writes " + dir + "/gh", true},
		{"-x skips to #! -n", `printf 'cp x ` + dir + `/gh' | perl -x ` + skipped, "running its input", true},

		{"no loop over input", `perl ` + run + ` ` + home, "", false},
		{"no loop redirected", `perl ` + run + ` < /tmp/c4160`, "", false},
		{"#! -n print-only", `perl ` + shebangPrint + ` ` + home, "", false},
		{"print-only script", `perl -n ` + printer + ` ` + benign, "", false},
		{"benign input", `perl -n ` + run + ` ` + benign, "", false},
		{"no loop", `perl ` + run, "", false},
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
