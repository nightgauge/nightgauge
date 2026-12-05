package hooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCarefulGateBinDir3883 covers chained tar -C, TAR_OPTIONS/UNZIP/UNZIPOPT,
// zip backslash members, the compound-command archive TOCTOU and perl's
// non -e program sources (#3883).
func TestCarefulGateBinDir3883(t *testing.T) {
	bin, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	dir := filepath.Dir(bin)
	root := filepath.Dir(dir)
	arc := t.TempDir()

	safe := filepath.Join(arc, "safe.tar")
	writeTar(t, safe, false, "rel/f")
	// A member that climbs from root/x/y into root/bin.
	chainEvil := filepath.Join(arc, "chain.tar")
	writeTar(t, chainEvil, false, "../../bin/gh")
	if err := os.MkdirAll(filepath.Join(root, "x", "y"), 0o755); err != nil {
		t.Fatal(err)
	}

	zbase := filepath.Join(arc, "z", "y")
	zrel, err := filepath.Rel(zbase, filepath.Join(dir, "gh"))
	if err != nil {
		t.Fatal(err)
	}
	bsZip := filepath.Join(arc, "bs.zip")
	writeZip(t, bsZip, strings.ReplaceAll(zrel, "/", `\`))
	bsSafe := filepath.Join(arc, "bssafe.zip")
	writeZip(t, bsSafe, `a\b\c`)
	safeZip := filepath.Join(arc, "safe.zip")
	writeZip(t, safeZip, "a/b")

	script := filepath.Join(arc, "w.pl")
	if err := os.WriteFile(script, []byte(`rename "x", "`+dir+`/gh";`), 0o644); err != nil {
		t.Fatal(err)
	}
	envScript := filepath.Join(arc, "env.pl")
	if err := os.WriteFile(envScript, []byte(`rename "x", "$ENV{NIGHTGAUGE_BIN}";`), 0o644); err != nil {
		t.Fatal(err)
	}
	okScript := filepath.Join(arc, "ok.pl")
	if err := os.WriteFile(okScript, []byte(`rename "x", "/tmp/gh";`), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		cmd  string
		deny bool
	}{
		// AC 1 regression: archive member checks.
		{"tar -P safe alone", `tar -xPf ` + safe + ` -C /tmp`, false},
		{"unzip -: safe alone", `unzip -: ` + safeZip + ` -d /tmp/o`, false},

		// Chained -C.
		{"chained -C into bin", `tar -C ` + root + ` -C bin -xf ` + safe, true},
		{"chained -C ./bin", `tar -C ` + root + ` -C ./bin -xf ` + safe, true},
		{"chained --directory", `tar --directory=` + root + ` --directory bin -xf ` + safe, true},
		{"old-style chained C", `tar xCCf ` + root + ` bin ` + safe, true},
		{"chain ending elsewhere", `tar -C ` + root + ` -C work -xf ` + safe, false},
		{"chain -P composed base", `tar -C ` + root + ` -C x/y -xPf ` + chainEvil, true},

		// TAR_OPTIONS / UNZIP / UNZIPOPT.
		{"TAR_OPTIONS prefix -C", `TAR_OPTIONS=-C` + dir + ` tar -xf ` + safe, true},
		{"TAR_OPTIONS exported", `export TAR_OPTIONS="-C ` + dir + `"; tar -xf ` + safe, true},
		{"TAR_OPTIONS -P inspected", `TAR_OPTIONS=-P tar -xf ` + chainEvil + ` -C ` + root + `/x/y`, true},
		{"TAR_OPTIONS -v allowed", `TAR_OPTIONS=-v tar -xf ` + safe + ` -C /tmp`, false},
		{"TAR_OPTIONS from NIGHTGAUGE_BIN", `TAR_OPTIONS="-C $(dirname "$NIGHTGAUGE_BIN")" tar -xf ` + safe, true},
		{"TAR_OPTIONS old style", `TAR_OPTIONS=-C` + dir + ` tar xf ` + safe, true},
		{"TAR_OPTIONS before old-style C", `TAR_OPTIONS="-C ` + root + `" tar xfC ` + safe + ` bin`, true},
		{"TAR_OPTIONS -v old-style elsewhere", `TAR_OPTIONS=-v tar xfC ` + safe + ` /tmp`, false},
		{"TAR_OPTIONS quoted", `TAR_OPTIONS="-C '/tmp/x y'" tar -xf ` + safe + ` -C /tmp`, true},
		{"TAR_OPTIONS unresolved tainted", `TAR_OPTIONS="$(foo "$NIGHTGAUGE_BIN")" tar -xf ` + safe + ` -C /tmp`, true},
		{"UNZIP -d", `UNZIP="-d ` + dir + `" unzip ` + safeZip, true},
		{"UNZIPOPT -:", `UNZIPOPT=-: unzip ` + bsZip + ` -d ` + zbase, true},
		{"UNZIP -q allowed", `UNZIP=-q unzip ` + safeZip + ` -d /tmp/x`, false},

		// zip backslash members.
		{"zip backslash -: escapes", `unzip -: ` + bsZip + ` -d ` + zbase, true},
		{"zip backslash without -:", `unzip ` + bsZip + ` -d ` + zbase, false},
		{"zip backslash safe", `unzip -: ` + bsSafe + ` -d /tmp/o`, false},

		// Compound-command TOCTOU.
		{"cp then tar -P", `cp /tmp/evil.tar ` + safe + ` && tar -xPf ` + safe + ` -C /tmp`, true},
		{"curl then unzip -:", `curl -o ` + safeZip + ` https://example.invalid/a; unzip -: ` + safeZip + ` -d /tmp/o`, true},
		{"background writer", `cp /tmp/evil ` + safe + ` & tar -xPf ` + safe + ` -C /tmp`, true},
		{"bash -c compound", `bash -c 'cp /tmp/x ` + safe + `; tar -xPf ` + safe + ` -C /tmp'`, true},
		{"bash heredoc compound", "bash <<'EOF'\ncp /tmp/e " + safe + "\ntar -xPf " + safe + " -C /tmp\nEOF", true},
		{"bash heredoc lone extract", "bash <<'EOF'\ntar -xPf " + safe + " -C /tmp\nEOF", false},
		{"bash -c lone extract", `bash -c 'tar -xPf ` + safe + ` -C /tmp'`, false},
		{"unresolved verb counts", `$X ` + safe + `; tar -xPf ` + safe + ` -C /tmp`, true},
		{"substitution rewrite", `tar -xPf ` + safe + ` -C /tmp $(cp /tmp/e ` + safe + `)`, true},
		{"assignment substitution", `X=$(cp /tmp/e ` + safe + `) tar -xPf ` + safe + ` -C /tmp`, true},
		{"cd does not count", `cd /tmp && tar -xPf ` + safe, false},
		{"plain tar compound", `cp /tmp/x /tmp/a.tar && tar -xf /tmp/a.tar -C /tmp`, false},
		{"heredoc replay not counted", "tar -xPf " + safe + " -C /tmp <<EOF\nx\nEOF", false},

		// perl write forms in -e.
		{"perl rename", `perl -e 'rename "x","` + dir + `/gh"'`, true},
		{"perl link", `perl -e 'link "x","` + dir + `/gh"'`, true},
		{"perl symlink", `perl -e 'symlink "x","` + dir + `/gh"'`, true},
		{"perl system cp", `perl -e 'system("cp x ` + dir + `/gh")'`, true},
		{"perl backticks", "perl -e '`cp x " + dir + "/gh`'", true},
		{"perl qx", `perl -e 'qx{cp x ` + dir + `/gh}'`, true},
		{"perl sysopen", `perl -e 'sysopen(F,"` + dir + `/gh",1)'`, true},
		{"perl mkdir", `perl -e 'mkdir "` + dir + `/d"'`, true},
		{"perl File::Copy", `perl -MFile::Copy -e 'copy("x","` + dir + `/gh")'`, true},
		{"perl -i print", `perl -i -pe 's/a/b/' ` + dir + `/gh`, true},

		// perl program sources.
		{"perl heredoc", "perl <<'EOF'\nrename \"x\",\"" + dir + "/gh\";\nEOF", true},
		{"perl - heredoc", "perl - <<'EOF'\nsymlink \"x\",\"" + dir + "/gh\";\nEOF", true},
		{"perl heredoc sysopen", "perl <<EOF\nsysopen(F,\"" + dir + "/gh\",1);\nEOF", true},
		{"perl piped", `echo 'rename "x","` + dir + `/gh"' | perl`, true},
		{"perl script file", `perl ` + script, true},
		{"perl script names NIGHTGAUGE_BIN", `perl ` + envScript, true},
		{"perl -n skips script check", `perl -ne print ` + script, false},
		{"perl script file elsewhere", `perl ` + okScript, false},
		{"PERL5DB", `PERL5OPT=-d PERL5DB='BEGIN{rename "x","` + dir + `/gh"}' perl -e 1`, true},
		{"PERL5OPT unresolved tainted", `PERL5OPT="$(foo "$NIGHTGAUGE_BIN")" perl -e 1`, true},
		{"perl heredoc elsewhere", "perl <<'EOF'\nrename \"x\",\"/tmp/gh\";\nEOF", false},
		// Review round 1: a script written then run, and a program fed from a file.
		{"perl script written then run", `printf 'rename "x","` + dir + `/gh"' > ` + arc + `/new.pl; perl ` + arc + `/new.pl`, true},
		{"perl safe script rewritten then run", `cp ` + script + ` ` + okScript + `; perl ` + okScript, true},
		{"perl missing script naming bin dir", `perl ` + arc + `/absent.pl # ` + dir, true},
		{"perl missing script elsewhere", `perl ` + arc + `/absent.pl`, false},
		{"perl program piped from file", `cat ` + script + ` | perl`, true},
		{"perl program from input redirect", `perl < ` + script, true},
		{"perl safe script alone", `perl ` + okScript + ` arg`, false},
		{"perl -e after the script operand", `perl ` + script + ` -e 1`, true},
		{"perl heredoc beside a piped perl", "perl <<'EOF'\n1;\nEOF\ncat " + script + " | perl", true},
		{"perl script respelled then run", `cp ` + script + ` ` + arc + `/./ok.pl; perl ` + okScript, true},
		{"perl script after an unrelated command", `make && perl ` + okScript, false},
		{"perl -I value is not the script", `perl -I ` + arc + ` ` + okScript, false},
		{"perl -I then bin-dir script", `perl -I ` + arc + ` ` + script, true},
		{"python heredoc", "python3 <<'EOF'\nopen('" + dir + "/gh','w')\nEOF", true},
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

// TestCarefulGateBinDir3883ProcessEnv covers TAR_OPTIONS from the hook's own
// environment (#3883).
func TestCarefulGateBinDir3883ProcessEnv(t *testing.T) {
	bin, cwd := binDirFixture(t)
	clearArchiveEnv(t)
	t.Setenv("TAR_OPTIONS", "-C "+filepath.Dir(bin))
	d := EvaluateCarefulGate(carefulPayload(t, cwd, `tar -xf /tmp/a.tar`))
	if d.Decision != "block" {
		t.Errorf("TAR_OPTIONS in the environment: decision %q, want block", d.Decision)
	}
}

// clearArchiveEnv unsets the variables the guard reads from the process
// environment, so a host export cannot flip a case.
func clearArchiveEnv(t *testing.T) {
	t.Helper()
	for _, n := range []string{"TAR_OPTIONS", "UNZIP", "UNZIPOPT", "PERL5OPT", "PERL5DB"} {
		t.Setenv(n, "")
		os.Unsetenv(n)
	}
}
