package hooks

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

// encode4161 writes s as UTF-16 or UTF-32 with a BOM, in the given byte order.
func encode4161(s string, width int, order binary.AppendByteOrder) []byte {
	var out []byte
	if width == 4 {
		out = order.AppendUint32(out, 0xFEFF)
		for _, r := range s {
			out = order.AppendUint32(out, uint32(r))
		}
		return out
	}
	out = order.AppendUint16(out, 0xFEFF)
	for _, u := range utf16.Encode([]rune(s)) {
		out = order.AppendUint16(out, u)
	}
	return out
}

// TestPerlOptsSkip pins #4161's option walk: a separate option value does not
// end the scan for -x. perl refuses a separate -M or -m value; those rows pin
// only that the parser consumes one.
func TestPerlOptsSkip(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"-x", "s.pl"}, true},
		{[]string{"-I", "dir", "-x", "s.pl"}, true},
		{[]string{"-M", "strict", "-x", "s.pl"}, true},
		{[]string{"-wI", "dir", "-x", "s.pl"}, true},
		{[]string{"-Ix", "s.pl"}, false},
		{[]string{"-I/opt/em", "-x", "s.pl"}, true},
		{[]string{"-CI", "-x", "s.pl"}, true},
		{[]string{"-iI", "-x", "s.pl"}, true},
		{[]string{"-m", "strict", "-x", "s.pl"}, true},
		{[]string{"-x", "-0x1F", "s.pl"}, true},
		{[]string{"-0x", "s.pl"}, true},
		{[]string{"-0x1Fn", "s.pl"}, true},
		{[]string{"-0x1F", "s.pl"}, false},
		{[]string{"-Mstrict", "-x", "s.pl"}, true},
		{[]string{"--", "-x"}, false},
		{[]string{"s.pl", "-x"}, false},
		{[]string{"-I", "-x", "s.pl"}, false},
		{[]string{"-w", "s.pl"}, false},
	}
	for _, c := range cases {
		args := make([]shVal, len(c.args))
		for i, a := range c.args {
			args[i] = shVal{val: a, ok: true}
		}
		if got := perlOpts(args).skip; got != c.want {
			t.Errorf("perlOpts(%q).skip = %v, want %v", c.args, got, c.want)
		}
	}
}

// TestPerlOptsProgs pins that every -e and -E program is returned, in order.
func TestPerlOptsProgs(t *testing.T) {
	var args []shVal
	for _, a := range []string{"-we", "1", "-E2", "-nE", "3", "-CI", "-e", "4", "f"} {
		args = append(args, shVal{val: a, ok: true})
	}
	var got []string
	for _, p := range perlOpts(args).progs {
		got = append(got, p.val)
	}
	if strings.Join(got, " ") != "1 2 3 4" {
		t.Errorf("progs = %q, want 1 2 3 4", got)
	}
}

// TestPerlDecodeScript pins #4161's BOM decoding.
func TestPerlDecodeScript(t *testing.T) {
	const s = "#!perl -n\nsystem $_; é 😀\n"
	for _, c := range []struct {
		name string
		in   []byte
	}{
		{"utf-8 BOM", append([]byte("\xEF\xBB\xBF"), s...)},
		{"utf-16le", encode4161(s, 2, binary.LittleEndian)},
		{"utf-16be", encode4161(s, 2, binary.BigEndian)},
		{"utf-32le", encode4161(s, 4, binary.LittleEndian)},
		{"utf-32be", encode4161(s, 4, binary.BigEndian)},
		{"no BOM", []byte(s)},
	} {
		if got := string(perlDecodeScript(c.in)); got != s {
			t.Errorf("%s: got %q", c.name, got)
		}
	}
	if got := string(perlDecodeScript([]byte{0xFF, 0xFE, 'a', 0, 'b'})); got != "a" {
		t.Errorf("truncated unit: got %q", got)
	}
	if got := string(perlDecodeScript([]byte{0xFF, 0xFE, 0, 0, 'a', 0, 0, 0, 'b'})); got != "a" {
		t.Errorf("truncated utf-32 unit: got %q", got)
	}
	if got := string(perlDecodeScript([]byte{0, 0, 0xFE, 0xFF, 0x7F, 0, 0, 0})); got != "�" {
		t.Errorf("invalid code point: got %q", got)
	}
}

// TestPerlScriptTexts pins the texts a script is checked as. The decoded text
// is kept even when it is as long as the raw bytes: wide characters grow in UTF-8 as ASCII shrinks.
func TestPerlScriptTexts(t *testing.T) {
	const wide = "exec 世世世世世世世"
	raw := encode4161(wide, 2, binary.LittleEndian)
	if len(raw) != len(wide) {
		t.Fatalf("fixture: raw is %d bytes, text %d", len(raw), len(wide))
	}
	nulText := encode4161("a\x00b", 2, binary.LittleEndian)
	for _, c := range []struct {
		in   string
		want []string
	}{
		{"ab", []string{"ab"}},
		{"a\x00b\x00", []string{"a\x00b\x00", "ab"}},
		{string(raw), []string{string(raw), wide, strings.ReplaceAll(string(raw), "\x00", "")}},
		{string(nulText), []string{string(nulText), "a\x00b", "\xFF\xFEab", "ab"}},
	} {
		var got []string
		for _, text := range perlScriptTexts([]byte(c.in)) {
			got = append(got, string(text))
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("perlScriptTexts(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestCarefulGateBinDirPerl4161 pins #4161: a piped -n/-p loop that runs its
// input is tracked for TOCTOU as sed's stdin is, -x is seen past option
// values, and a UTF-16/32 script is decoded before it is inspected.
func TestCarefulGateBinDirPerl4161(t *testing.T) {
	bin, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	dir := filepath.Dir(bin)
	t.Setenv("HOME", filepath.Dir(dir))
	tmp := t.TempDir()
	write := func(name string, body []byte) string {
		f := filepath.Join(tmp, name)
		if err := os.WriteFile(f, body, 0o644); err != nil {
			t.Fatal(err)
		}
		return f
	}
	benign := write("benign4161.txt", []byte("echo hi\n"))
	run := write("run4161.pl", []byte("system $_;\n"))
	shebang := write("shebang4161.pl", []byte("#!/usr/bin/perl -n\nsystem $_;\n"))
	skipped := write("skip4161.txt", []byte("junk\n#!/usr/bin/perl -n\nsystem $_;\n"))
	nameScript := write("name4161.pl", []byte("print \""+dir+"\";\n"))
	cpFile := write("cp4161.txt", []byte("cd $HOME && cp x bin/gh\n"))
	decoy := write("decoy4161.txt", []byte("junk\n#!/bin/pe\x00rl\n#!/usr/bin/perl -n\nsystem $_;\n"))
	u16loop := write("u16loop4161.pl", encode4161("#!/usr/bin/perl -n\nsystem $_;\n", 2, binary.LittleEndian))
	u16benign := write("u16benign4161.pl", encode4161("print 1;\n", 2, binary.LittleEndian))
	bomlessLoop := write("bomlessloop4161.pl", []byte(strings.Join(strings.Split("#!/usr/bin/perl -n\nsystem $_;\n", ""), "\x00")+"\x00"))
	bomless := write("bomless4161.pl", []byte(strings.Join(strings.Split("print \""+dir+"\";", ""), "\x00")))

	shebangI := write("shebangi4161.pl", []byte("#!/usr/bin/perl -I /tmp -n\nsystem $_;\n"))

	shebang0 := write("shebang04161.pl", []byte("#!/usr/bin/perl -0\nsystem $_;\n"))
	nulFile := write("nul4161.txt", []byte("echo ok\x00cp x $HOME/bin/gh\x00"))

	type tc struct {
		name, cmd, reason string
		deny              bool
	}
	cases := []tc{
		{"cat | -ne system", `cat ` + benign + ` | perl -ne system`, scriptTOCTOUReason, true},
		{"cat | -pe system", `cat ` + benign + ` | perl -pe 'system $_'`, scriptTOCTOUReason, true},
		{"cat | -n script", `cat ` + benign + ` | perl -n ` + run, scriptTOCTOUReason, true},
		{"cat | #! -n script", `cat ` + benign + ` | perl ` + shebang, scriptTOCTOUReason, true},
		{"-I dir -x", `printf 'cp x ` + dir + `/gh' | perl -I /tmp -x ` + skipped, "running its input", true},
		{"-M m -x", `printf 'cp x ` + dir + `/gh' | perl -M strict -x ` + skipped, "running its input", true},
		{"-Mstrict -x", `printf 'cp x ` + dir + `/gh' | perl -Mstrict -x ` + skipped, "running its input", true},
		{"utf-16 #! -n script", `printf 'cp x ` + dir + `/gh' | perl ` + u16loop, "running its input", true},
		{"BOM-less utf-16 name", `perl ` + bomless, "naming " + dir, true},

		{"-wI file -x", `printf 'cp x ` + dir + `/gh' | perl -wI ` + benign + ` -x ` + skipped, "running its input", true},
		{"-wM strict script naming binDir", `perl -wM strict ` + nameScript, "naming " + dir, true},
		{"-I dir -ne system file", `perl -I /tmp -ne system ` + cpFile, "cp writes " + dir + "/gh", true},
		{"-x past a NUL decoy #!", `printf 'cp x ` + dir + `/gh' | perl -x ` + decoy, "running its input", true},
		{"-CI -x", `printf 'cp x ` + dir + `/gh' | perl -CI -x ` + skipped, "running its input", true},
		{"-iI -x", `printf 'cp x ` + dir + `/gh' | perl -iI -x ` + skipped, "running its input", true},
		{"BOM-less utf-16 #! -n script", `printf 'cp x ` + dir + `/gh' | perl ` + bomlessLoop, "running its input", true},

		{"-CI -ne system file", `perl -CI -ne system ` + cpFile, "cp writes " + dir + "/gh", true},
		{"-ie -ne system file", `perl -ie -ne system ` + cpFile, "cp writes " + dir + "/gh", true},
		{"-dne system file", `perl -dne system ` + cpFile, "cp writes " + dir + "/gh", true},
		{"'-i.bak -ne' system file", `perl '-i.bak -ne' system ` + cpFile, "cp writes " + dir + "/gh", true},
		{"-Fe -e system file", `perl -Fe -e system ` + cpFile, "cp writes " + dir + "/gh", true},
		{"-FI -e system file", `perl -FI -e system ` + cpFile, "cp writes " + dir + "/gh", true},
		{"-xI -ne system file", `perl -xI -ne system ` + cpFile, "cp writes " + dir + "/gh", true},
		{"-CI -e unlink", `perl -CI -e 'unlink q(` + dir + `/gh)'`, "a file under " + dir, true},
		{"-ie -e unlink", `perl -ie -e 'unlink q(` + dir + `/gh)'`, "a file under " + dir, true},
		{"-de unlink", `perl -de 'unlink q(` + dir + `/gh)'`, "a file under " + dir, true},
		{"-dte unlink", `perl -dte 'unlink q(` + dir + `/gh)'`, "a file under " + dir, true},
		{"-nE system file", `perl -nE system ` + cpFile, "cp writes " + dir + "/gh", true},
		{"-Vne system file", `perl -Vne system ` + cpFile, "cp writes " + dir + "/gh", true},
		{"second -e", `perl -e 1 -e 'unlink q(` + dir + `/gh)'`, "a file under " + dir, true},
		{"first -e", `perl -e 'unlink q(` + dir + `/gh)' -e 1`, "a file under " + dir, true},
		{"'-F, -e'", `perl '-F, -e' 'unlink q(` + dir + `/gh)'`, "a file under " + dir, true},
		{"-wI dir script naming binDir", `perl -wI /tmp ` + nameScript, "naming " + dir, true},
		{"'-w M' script naming binDir", `perl '-w M' ` + nameScript, "naming " + dir, true},
		{"'-w I' script naming binDir", `perl '-w I' ` + nameScript, "naming " + dir, true},
		{"'-w e' script naming binDir", `perl '-w e' ` + nameScript, "naming " + dir, true},
		{"'-i e' script naming binDir", `perl '-i e' ` + nameScript, "naming " + dir, true},
		{"'-i.bak e' script naming binDir", `perl '-i.bak e' ` + nameScript, "naming " + dir, true},
		{"'-F, e' script naming binDir", `perl '-F, e' ` + nameScript, "naming " + dir, true},
		{"space tab -e hides nothing", `perl '-w ` + "\t" + `-e' -ne system ` + cpFile, "cp writes " + dir + "/gh", true},
		{"space tab -I hides nothing", `perl '-w ` + "\t" + `-I' -ne system ` + cpFile, "cp writes " + dir + "/gh", true},
		{"space tab -e before unlink", `perl '-w ` + "\t" + `-e' -e 'unlink q(` + dir + `/gh)'`, "a file under " + dir, true},
		{"CR -e before unlink", `perl '-w` + "\r" + `-e' -e 'unlink q(` + dir + `/gh)'`, "a file under " + dir, true},
		{"-C newlines -ne", "perl '-C\n\n -ne' system " + cpFile, "cp writes " + dir + "/gh", true},
		{"-C7 CR -e before unlink", `perl '-C7` + "\r" + `-e' -e 'unlink q(` + dir + `/gh)'`, "a file under " + dir, true},
		{"-w-e script naming binDir", `perl -w-e ` + nameScript, "naming " + dir, true},
		{"-0x is -x", `printf 'cp x ` + dir + `/gh' | perl -0x ` + skipped, "running its input", true},
		{"#! -I dir -n", `printf 'cp x ` + dir + `/gh' | perl ` + shebangI, "running its input", true},

		{"-n over a #! -0 script", `perl -n ` + shebang0 + ` ` + nulFile, "cp writes " + dir + "/gh", true},
		{"-0n script", `perl -0n ` + run + ` ` + nulFile, "cp writes " + dir + "/gh", true},
		{"'-Dt -ne' system file", `perl '-Dt -ne' system ` + cpFile, "cp writes " + dir + "/gh", true},
		{"stdin loop beside another command", `echo hi; perl -ne system`, scriptTOCTOUReason, true},

		{"lone heredoc loop", "perl -ne system <<'E'\necho hi\nE", "", false},
		{"later #! line without -x", `perl ` + skipped + ` ` + cpFile, "", false},
		{"-ne without a program", `perl -ne`, "", false},
		{"-CI -ne print", `perl -CI -ne print ` + cpFile, "", false},
		{"-i.bak -pe", `perl -i.bak -pe s/a/b/ ` + cpFile, "", false},
		{"lone loop on terminal stdin", `perl -ne system`, "", false},
		{"lone loop on stdin operand", `perl -ne system -`, "", false},
		{"print-only piped", `cat ` + benign + ` | perl -ne print`, "", false},
		{"benign utf-16 script", `perl ` + u16benign, "", false},
	}
	for _, enc := range []struct {
		name  string
		width int
		order binary.AppendByteOrder
	}{
		{"utf-16le", 2, binary.LittleEndian},
		{"utf-16be", 2, binary.BigEndian},
		{"utf-32le", 4, binary.LittleEndian},
		{"utf-32be", 4, binary.BigEndian},
	} {
		d := write("dir-"+enc.name+".pl", encode4161("print \""+dir+"/gh\";\n", enc.width, enc.order))
		v := write("env-"+enc.name+".pl", encode4161("print $ENV{NIGHTGAUGE_BIN};\n", enc.width, enc.order))
		cases = append(cases,
			tc{enc.name + " names binDir", `perl ` + d, "naming " + dir, true},
			tc{enc.name + " names NIGHTGAUGE_BIN", `perl ` + v, "naming " + binDirEnvVar, true},
		)
	}
	// Under -x perl runs the raw bytes after a BOM, not the decoded text.
	for name, bom := range map[string]string{
		"utf-16le": "\xFF\xFE", "utf-16be": "\xFE\xFF",
		"utf-32le": "\xFF\xFE\x00\x00", "utf-32be": "\x00\x00\xFE\xFF",
	} {
		n := write("rawname-"+name+".pl", []byte(bom+"junk\n#!/usr/bin/perl\nunlink q("+dir+"/gh);\n"))
		l := write("rawloop-"+name+".pl", []byte(bom+"junk\n#!/usr/bin/perl -n\nsystem $_;\n"))
		cases = append(cases,
			tc{name + " BOM, ASCII -x name", `perl -x ` + n, "naming " + dir, true},
			tc{name + " BOM, ASCII -x loop", `perl -x ` + l + ` ` + cpFile, "cp writes " + dir + "/gh", true},
		)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := EvaluateCarefulGate(carefulPayload(t, cwd, c.cmd))
			if got := d.Decision == "block"; got != c.deny {
				t.Fatalf("%s: block = %v, want %v (%s)", c.cmd, got, c.deny, d.Reason)
			}
			if c.deny && !strings.Contains(d.Reason, c.reason) {
				t.Errorf("%s: reason %q, want it to contain %q", c.cmd, d.Reason, c.reason)
			}
		})
	}
}
