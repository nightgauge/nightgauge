package hooks

import (
	"encoding/binary"
	"os"
	"path/filepath"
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

// TestPerlSkipsText pins #4161's option walk: a separate option value does
// not end the scan for -x.
func TestPerlSkipsText(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"-x", "s.pl"}, true},
		{[]string{"-I", "dir", "-x", "s.pl"}, true},
		{[]string{"-M", "strict", "-x", "s.pl"}, true},
		{[]string{"-wI", "dir", "-x", "s.pl"}, true},
		{[]string{"-Ix", "s.pl"}, true},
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
		if got := perlSkipsText(args); got != c.want {
			t.Errorf("perlSkipsText(%q) = %v, want %v", c.args, got, c.want)
		}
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
	if got := string(perlDecodeScript([]byte{0, 0, 0xFE, 0xFF, 0x7F, 0, 0, 0})); got != "�" {
		t.Errorf("invalid code point: got %q", got)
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
		{"-I dir -ne system file", `perl -I /tmp -ne system ` + cpFile, "", true},
		{"-x past a NUL decoy #!", `printf 'cp x ` + dir + `/gh' | perl -x ` + decoy, "running its input", true},
		{"-CI -x", `printf 'cp x ` + dir + `/gh' | perl -CI -x ` + skipped, "running its input", true},
		{"-iI -x", `printf 'cp x ` + dir + `/gh' | perl -iI -x ` + skipped, "running its input", true},
		{"BOM-less utf-16 #! -n script", `printf 'cp x ` + dir + `/gh' | perl ` + bomlessLoop, "running its input", true},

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
