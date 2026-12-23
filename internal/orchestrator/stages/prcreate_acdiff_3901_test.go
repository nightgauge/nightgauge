package stages

import (
	"strings"
	"testing"
)

// #3901: a command-and-flag span is present on a line that runs the command
// with that flag, whatever arguments sit in between.
func TestVerifyACAgainstDiff_Issue3901CommandFlagSpan(t *testing.T) {
	const path = "scripts/a.sh"
	const unzip = "unzip -o /tmp/a.zip -d dir\n"
	const crit = "`scripts/a.sh` runs `unzip -d`."
	for _, tc := range []struct {
		name, base, after, crit, status string
		evidence                        string // text the evidence must hold
	}{
		{"added line", "a\n", "a\n" + unzip, crit, ACMet, "adds `unzip -d` at `scripts/a.sh:2`"},
		{"already on the branch, second token added", unzip, unzip + "echo done\n",
			"`scripts/a.sh` runs `unzip -d` and `echo done`.", ACMet, "keeps `unzip -d` already at `scripts/a.sh:1`"},
		// Nothing the clause names is added: undecided, as for a literal span.
		{"already on the branch, no other token", unzip, unzip + "echo done\n", crit, "", ""},
		{"tar -C, literal in the archive name", "a\n", "a\ntar -xf a.tar -C dir\n", "`scripts/a.sh` runs `tar -C`.", ACMet, "scripts/a.sh:2"},
		// `a.tar -C` above holds the literal `tar -C`; this archive name does not.
		{"tar -C, no literal", "a\n", "a\ntar -xf a.tgz -C dir\n", "`scripts/a.sh` runs `tar -C`.", ACMet, "scripts/a.sh:2"},
		{"two flags", "a\n", "a\nunzip -q -o a.zip -d dir\n", "`scripts/a.sh` runs `unzip -o -d`.", ACMet, "scripts/a.sh:2"},
		{"two flags in another order", "a\n", "a\nunzip -d dir -o a.zip\n", "`scripts/a.sh` runs `unzip -o -d`.", ACMet, "scripts/a.sh:2"},
		{"one of two flags", "a\n", "a\nunzip a.zip -d dir\n", "`scripts/a.sh` runs `unzip -o -d`.", ACUnmet, ""},
		{"quoted arguments", "a\n", "a\nexec.Command(\"unzip\", \"-o\", p, \"-d\", dir)\n", crit, ACMet, "scripts/a.sh:2"},
		{"command by path", "a\n", "a\n/usr/bin/unzip a.zip -d dir\n", crit, ACMet, "scripts/a.sh:2"},
		{"long flag with a value", "a\n", "a\ngit x --depth=1\n", "`scripts/a.sh` runs `git --depth`.", ACMet, "scripts/a.sh:2"},
		{"neither word", "a\n", "a\nb\n", crit, ACUnmet, ""},
		{"no line holds the flag", "a\n", "a\nunzip a.zip\n", crit, ACUnmet, ""},
		{"different lines", "a\n", "a\nunzip a.zip\ntar -d x\n", crit, ACUnmet, ""},
		{"flag before the command", "a\n", "a\nfoo -d unzip a.zip\n", crit, ACUnmet, ""},
		{"longer flag", "a\n", "a\nunzip a.zip -dir\n", crit, ACUnmet, ""},
		{"double dash", "a\n", "a\nunzip a.zip --d\n", crit, ACUnmet, ""},
		{"flag inside a word", "a\n", "a\nunzip foo-d\n", crit, ACUnmet, ""},
		{"command inside a word", "a\n", "a\nfunzip a.zip -d dir\n", crit, ACUnmet, ""},
		{"command after a dash", "a\n", "a\nmy-unzip a.zip -d dir\n", crit, ACUnmet, ""},
		{"command with a suffix", "a\n", "a\nunzip.sh a.zip -d dir\n", crit, ACUnmet, ""},
		{"flag as a value", "a\n", "a\nunzip a.zip --opt=-d\n", crit, ACUnmet, ""},
		{"flag with a dashed tail", "a\n", "a\nunzip a.zip -d-x\n", crit, ACUnmet, ""},
		{"value in the span", "a\n", "a\ngit clone x --depth=1\n", "`scripts/a.sh` runs `git --depth=1`.", ACMet, "scripts/a.sh:2"},
		{"longer value", "a\n", "a\ngit clone x --depth=10\n", "`scripts/a.sh` runs `git --depth=1`.", ACUnmet, ""},
		// The flag must belong to the named command, not to the next one.
		{"flag after &&", "a\n", "a\nunzip a.zip && tar -d x\n", crit, ACUnmet, ""},
		{"flag after a pipe", "a\n", "a\nunzip a.zip | tar -d x\n", crit, ACUnmet, ""},
		{"flag after a semicolon", "a\n", "a\nunzip a.zip; tar -d x\n", crit, ACUnmet, ""},
		{"second command matches", "a\n", "a\nunzip -v && unzip a.zip -d x\n", crit, ACMet, "scripts/a.sh:2"},
		// A loose match would answer a negated clause inverted.
		{"no longer runs", "unzip -d x\n", "unzip -o a.zip -d x\n", "`scripts/a.sh` no longer runs `unzip -d`.", ACUnmet, ""},
		{"has no", "a\n", "a\n" + unzip, "`scripts/a.sh` has no `unzip -d` call.", ACUnmet, ""},
		{"stops running", "a\n", "a\n" + unzip, "`scripts/a.sh` stops running `unzip -d`.", ACUnmet, ""},
		{"instead of", "a\n", "a\nbsdtar x\n" + unzip, "`scripts/a.sh` runs `bsdtar` instead of `unzip -d`.", ACUnmet, ""},
		{"two command words", "a\n", "a\ngit grep -n -l x\n", "`scripts/a.sh` runs `git grep -l`.", ACUnmet, ""},
		// Judged as before: the literal match wins, and only flags are loose.
		{"literal already present", "unzip -d x\n", "unzip -d x\nunzip -o a.zip -d y\n", crit, "", ""},
		{"no flag token", "a\n", "a\nunzip -o dir\n", "`scripts/a.sh` runs `unzip dir`.", ACUnmet, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := repo3042(t, map[string]string{path: tc.base})
			writeFile(t, dir, path, tc.after)
			got, ok := VerifyACAgainstDiff(tc.crit, nil, collect(t, dir), ACTestState{})
			wantStatus(t, tc.name, got, ok, tc.status)
			if !strings.Contains(got.Evidence, tc.evidence) {
				t.Errorf("evidence %q does not hold %q", got.Evidence, tc.evidence)
			}
		})
	}
}

// #3901: the same rule applies to the lines added under a named heading, and to
// a changed file the clause does not name.
func TestVerifyACAgainstDiff_Issue3901OtherScopes(t *testing.T) {
	for _, tc := range []struct{ name, line, status string }{
		{"flag on the line", "Run unzip -o a.zip -d dir.", ACMet},
		{"flag missing", "Run unzip -o a.zip.", ACUnmet},
	} {
		t.Run("heading: "+tc.name, func(t *testing.T) {
			dir := repo3042(t, map[string]string{"docs/a.md": "# A\n\n## Setup\n\nText.\n"})
			writeFile(t, dir, "docs/a.md", "# A\n\n## Setup\n\nText.\n"+tc.line+"\n")
			got, ok := VerifyACAgainstDiff("`docs/a.md` mentions `unzip -d` under `## Setup`.", nil, collect(t, dir), ACTestState{})
			wantStatus(t, tc.name, got, ok, tc.status)
			if !strings.Contains(got.Evidence, "under ## Setup") {
				t.Errorf("evidence %q is not from the section rule", got.Evidence)
			}
		})
		t.Run("other file: "+tc.name, func(t *testing.T) {
			dir := repo3042(t, map[string]string{"scripts/a.sh": "a\n", "scripts/b.sh": "b\n"})
			writeFile(t, dir, "scripts/a.sh", "a\nc\n")
			writeFile(t, dir, "scripts/b.sh", "b\n"+tc.line+"\n")
			got, ok := VerifyACAgainstDiff("`scripts/a.sh` runs `unzip -d`.", nil, collect(t, dir), ACTestState{})
			wantStatus(t, tc.name, got, ok, tc.status)
			if tc.status == ACMet && !strings.Contains(got.Evidence, "scripts/b.sh:2") {
				t.Errorf("evidence %q does not cite scripts/b.sh:2", got.Evidence)
			}
		})
	}
}

// #3901: the named file's own content is searched before other changed files,
// so a loose match it already held leaves the clause undecided.
func TestVerifyACAgainstDiff_Issue3901NamedFileFirst(t *testing.T) {
	const run = "unzip -o a.zip -d dir\n"
	dir := repo3042(t, map[string]string{"scripts/a.sh": run, "scripts/b.sh": "b\n"})
	writeFile(t, dir, "scripts/a.sh", run+"c\n")
	writeFile(t, dir, "scripts/b.sh", "b\n"+run)
	got, ok := VerifyACAgainstDiff("`scripts/a.sh` runs `unzip -d`.", nil, collect(t, dir), ACTestState{})
	wantStatus(t, "named file first", got, ok, "")
}

// #3901: a negated clause under a heading is not answered by a loose match.
func TestVerifyACAgainstDiff_Issue3901NegatedHeading(t *testing.T) {
	const base = "# A\n\n## Setup\n\nText.\n"
	dir := repo3042(t, map[string]string{"docs/a.md": base})
	writeFile(t, dir, "docs/a.md", base+"Run unzip -o a.zip -d dir.\n")
	got, ok := VerifyACAgainstDiff("`docs/a.md` no longer runs `unzip -d` under `## Setup`.", nil, collect(t, dir), ACTestState{})
	if ok && got.Status == ACMet {
		t.Errorf("got %+v, want not met", got)
	}
}
