package hooks

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTar(t *testing.T, path string, gz bool, names ...string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var w io.Writer = f
	if gz {
		g := gzip.NewWriter(f)
		defer g.Close()
		w = g
	}
	tw := tar.NewWriter(w)
	for _, n := range names {
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: 1, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
}

func writeZip(t *testing.T, path string, names ...string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for _, n := range names {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("x"))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestCarefulGateBinDir3877 covers sed w, perl -e open, tar -P and unzip -:
// (#3877).
func TestCarefulGateBinDir3877(t *testing.T) {
	bin, cwd := binDirFixture(t)
	dir := filepath.Dir(bin)
	arc := t.TempDir()
	evil := filepath.Join(arc, "evil.tar")
	writeTar(t, evil, false, dir+"/gh")
	evilGz := filepath.Join(arc, "evil.tgz")
	writeTar(t, evilGz, true, "ok.txt", dir+"/gh")
	extractBase := filepath.Join(arc, "x")
	dotdot := filepath.Join(arc, "dotdot.tar")
	rel, err := filepath.Rel(extractBase, filepath.Join(dir, "gh"))
	if err != nil {
		t.Fatal(err)
	}
	writeTar(t, dotdot, false, rel)
	safe := filepath.Join(arc, "safe.tar")
	writeTar(t, safe, false, filepath.Join(arc, "out", "f"), "rel/f")
	zbase := filepath.Join(arc, "z", "y")
	zrel, err := filepath.Rel(zbase, filepath.Join(dir, "gh"))
	if err != nil {
		t.Fatal(err)
	}
	evilZip := filepath.Join(arc, "evil.zip")
	writeZip(t, evilZip, zrel)
	safeZip := filepath.Join(arc, "safe.zip")
	writeZip(t, safeZip, "a/b", "/abs/c")
	safeGz := filepath.Join(arc, "safe.tgz")
	writeTar(t, safeGz, true, filepath.Join(arc, "out", "g"))
	linkTar := filepath.Join(arc, "link.tar")
	{
		f, err := os.Create(linkTar)
		if err != nil {
			t.Fatal(err)
		}
		tw := tar.NewWriter(f)
		_ = tw.WriteHeader(&tar.Header{Name: "l", Linkname: dir, Typeflag: tar.TypeSymlink})
		_ = tw.Close()
		_ = f.Close()
	}
	garbage := filepath.Join(arc, "garbage.tar")
	if err := os.WriteFile(garbage, []byte(strings.Repeat("\xfd7zXZ", 200)), 0o644); err != nil {
		t.Fatal(err)
	}

	// A real, harmless script: a missing -f file in a command naming the
	// bin dir is denied since #3893.
	sedScript := filepath.Join(arc, "s.sed")
	if err := os.WriteFile(sedScript, []byte("p\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		cmd  string
		deny bool
	}{
		{"sed w", `sed -n 'w ` + dir + `/gh' /tmp/in`, true},
		{"sed s///w", `sed 's/a/b/w ` + dir + `/gh' /tmp/x`, true},
		{"sed -e W", `sed -e 'W ` + dir + `/gh' /tmp/x`, true},
		{"sed w via var", `sed -n "w $(dirname "$NIGHTGAUGE_BIN")/gh" /tmp/x`, true},
		{"sed w glued", `sed -n 'w` + dir + `/gh' /tmp/x`, true},
		{"sed p allowed", `sed -n p ` + dir + `/gh`, false},
		{"sed s/w/ allowed", `sed 's/w/x/' ` + dir + `/gh`, false},
		{"sed w elsewhere", `sed -n 'w /tmp/out' /tmp/in`, false},
		{"perl open literal", `perl -e 'open(F,">","` + dir + `/gh")'`, true},
		{"perl -le open var", `perl -le "open(F,'>','$(dirname "$NIGHTGAUGE_BIN")/gh')"`, true},
		{"perl open after cd", `cd ` + dir + ` && perl -e 'open(F,">gh")'`, true},
		{"perl -ne print allowed", `perl -ne print ` + dir + `/gh`, false},
		{"perl open elsewhere", `perl -e 'open(F,">","/tmp/gh")'`, false},
		{"tar -xPf absolute member", `tar -xPf ` + evil, true},
		{"tar --absolute-names", `tar --absolute-names -xf ` + evil, true},
		{"tar -xzPf gz", `tar -xzPf ` + evilGz, true},
		{"tar -P dotdot member", `tar -xPf ` + dotdot + ` -C ` + extractBase, true},
		{"tar -P member operand", `tar -xPf ` + safe + ` ` + dir + `/gh`, true},
		{"tar -P stdin", `tar -xPf -`, true},
		{"tar -P missing archive", `tar -xPf /nonexistent/a.tar`, true},
		{"tar -P unknown compression", `tar -xPf ` + garbage, true},
		{"tar -P safe gzip archive", `tar -xzPf ` + safeGz + ` -C /tmp`, false},
		{"tar -P link member", `tar -xPf ` + linkTar + ` -C /tmp`, true},
		{"tar -P ignore-zeros", `tar -xiPf ` + safe + ` -C /tmp`, true},
		{"tar -P transform", `tar -xPf ` + safe + ` --transform s,^,` + dir + `/, -C /tmp`, true},
		{"tar -P xform=", `tar -xPf ` + safe + ` --xform=s,^,x, -C /tmp`, true},
		{"tar old-style xfP", `tar xfP ` + evil, true},
		{"tar old-style xfP safe", `tar xfP ` + safe, false},
		{"tar transform no -P", `tar -xf ` + safe + ` --transform s,^,x, -C /tmp`, false},
		{"tar -fP names archive P", `tar -xfP -C /tmp`, false},
		{"sed s///gw", `sed 's/a/b/gw ` + dir + `/gh' /tmp/x`, true},
		{"sed --expression=", `sed --expression='w ` + dir + `/gh' /tmp/x`, true},
		{"sed -f ignores operand", `sed -f ` + sedScript + ` 'w ` + dir + `/gh'`, false},
		{"perl -M skip", `perl -Mopen=:std -ne print ` + dir + `/gh`, false},
		{"perl +< after cd", `cd ` + dir + ` && perl -e 'open(F,"+<gh")'`, true},
		{"unzip -l: read-only", `unzip -l: ` + evilZip, false},
		{"tar -P safe archive", `tar -xPf ` + safe + ` -C /tmp`, false},
		{"tar without -P ignores members", `tar -xf ` + evil + ` -C /tmp`, false},
		{"tar -tf binDir", `tar -tf ` + dir + `/a.tar`, false},
		{"unzip -: dotdot", `unzip -: ` + evilZip + ` -d ` + zbase, true},
		{"unzip -: missing", `unzip -: /nonexistent/a.zip -d /tmp/out`, true},
		{"unzip -: safe", `unzip -: ` + safeZip + ` -d /tmp/out`, false},
		{"unzip without -: ignores members", `unzip ` + evilZip + ` -d ` + zbase, false},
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
