package stages

import (
	"strings"
	"testing"
)

// #4346: Markdown prose that mentions a preserved span is not a change to it.
func TestVerifyACAgainstDiff_Issue4346MarkdownMention(t *testing.T) {
	const (
		field   = "The behaviour of the existing `minClientVersion` field is unchanged"
		src     = "src/a.go"
		srcBase = "package a\n\nvar minClientVersion = \"1\"\n"
		srcNew  = "package a\n\nvar minClientVersion = \"2\"\n"
		log     = "CHANGELOG.md"
		logBase = "# Changelog\n"
		logNew  = "# Changelog\n\n- `minClientVersion` is documented.\n"
		page    = "docs/page.md"
		pageOld = "# Page\n\nThe `--flag` flag.\n"
		quoted  = "`docs/page.md` records the flag and corrects the sentence \"The build settings are unchanged\""
	)
	base := map[string]string{src: srcBase, log: logBase, page: pageOld}
	passed := ACTestState{Passed: true, Source: "unit tests"}
	for _, tc := range []struct {
		name, crit   string
		base, change map[string]string
		tests        ACTestState
		status       string
		evidence     string
	}{
		{"changelog only", field, base, map[string]string{log: logNew}, ACTestState{}, ACMet, "do not count; kept: `minClientVersion` at `src/a.go:3`"},
		{"Markdown without a mention", field, base, map[string]string{log: logBase + "text\n"}, ACTestState{}, ACMet,
			"containing `minClientVersion`; kept"},
		{"span and its tests kept", "The `minClientVersion` tests and behavior remain unchanged", base, map[string]string{log: logNew},
			ACTestState{}, ACMet, "src/a.go:3"},
		{"span and its tests kept, source line", "The `minClientVersion` tests and behavior remain unchanged", base,
			map[string]string{log: logNew, src: srcNew}, ACTestState{}, ACUnmet, "src/a.go:3"},
		{"changelog only, passing tests", field, base, map[string]string{log: logNew}, passed, ACMet, "do not count"},
		{"docs page only", field, base, map[string]string{page: pageOld + "`minClientVersion` too.\n"}, ACTestState{}, ACMet, "src/a.go"},
		{"source line", field, base, map[string]string{src: srcNew}, ACTestState{}, ACUnmet, "src/a.go:3"},
		{"doc and source line", field, base, map[string]string{log: logNew, src: srcNew}, ACTestState{}, ACUnmet, "src/a.go:3"},
		{"doc and source line, passing tests", field, base, map[string]string{log: logNew, src: srcNew}, passed, ACUnmet, "src/a.go:3"},
		{"last source line deleted", field, base, map[string]string{log: logNew, src: "package a\n"}, ACTestState{}, ACUnmet, "from `src/a.go`"},
		{"second span's source line before the first's doc line",
			"`other` is unchanged and `minClientVersion` is unchanged", map[string]string{src: srcBase, log: logBase},
			map[string]string{log: logNew + "`other`\n", src: srcNew}, ACTestState{}, ACUnmet, "src/a.go:3"},
		{"span only in Markdown", field, map[string]string{log: logBase, page: "`minClientVersion` a\n"},
			map[string]string{page: "`minClientVersion` b\n"}, ACTestState{}, "", ""}, // no Go definition (#4439)
		{"clause about the docs", "`minClientVersion` remains as documented", base, map[string]string{log: logNew}, ACTestState{}, ACUnmet, log},
		{"glob over Markdown", "`minClientVersion` is unchanged in `docs/**`", base,
			map[string]string{page: pageOld + "`minClientVersion`\n"}, ACTestState{}, ACUnmet, "docs/page.md:4"},
		{"mdx is not exempt", field, base, map[string]string{"docs/x.mdx": "`minClientVersion`\n"}, ACTestState{}, ACUnmet, "docs/x.mdx"},
		{"span removed from the named page", "In `docs/page.md` the `--flag` text is unchanged",
			map[string]string{page: pageOld, src: "package a\n\nvar f = \"--flag\"\n"},
			map[string]string{page: "# Page\n\nNothing.\n"}, ACTestState{}, ACUnmet, page},
		{"page named in another clause", "`docs/page.md` is listed; `minClientVersion` is unchanged", base,
			map[string]string{log: logNew}, ACTestState{}, ACUnmet, log},
		{"quoted unchanged", quoted, base, map[string]string{page: "# Page\n\nRewritten.\n"}, ACTestState{}, "", ""},
		{"curly quoted unchanged", "`docs/page.md` corrects “The settings are unchanged”", base,
			map[string]string{page: "# Page\n\nRewritten.\n"}, ACTestState{}, "", ""},
		{"unquoted unchanged", "`docs/page.md` is unchanged", base, map[string]string{page: "# Page\n\nRewritten.\n"}, ACTestState{}, ACUnmet, page},
		{"unpaired quote", "The 5\" `docs/page.md` is unchanged", base, map[string]string{page: "# Page\n\nRewritten.\n"}, ACTestState{}, ACUnmet, page},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := repo3042(t, tc.base)
			for p, body := range tc.change {
				writeFile(t, dir, p, body)
			}
			got, ok := VerifyACAgainstDiff(tc.crit, nil, collect(t, dir), tc.tests)
			wantStatus(t, tc.name, got, ok, tc.status)
			if !strings.Contains(got.Evidence, tc.evidence) {
				t.Errorf("evidence %q does not hold %q", got.Evidence, tc.evidence)
			}
		})
	}
}

// #4346: the merged-diff judge has the same exemption, searched at the merge.
func TestVerifyACOnMerge_Issue4346MarkdownMention(t *testing.T) {
	crit := "`DiffSecretsExcludePattern` is unchanged"
	mention := func(dir string) { writeFile(t, dir, "CHANGELOG.md", "- `DiffSecretsExcludePattern` noted.\n") }
	dir, merge := mergeRepo(t, mention)
	if met, ev := judgeOnMerge(t, dir, merge, crit); !met {
		t.Errorf("changelog mention: unmet (%s), want met", ev)
	}
	dir, merge = mergeRepo(t, func(dir string) {
		mention(dir)
		writeFile(t, dir, "internal/scan/diffscan.go", diffscanBase+"\nvar _ = DiffSecretsExcludePattern\n")
	})
	if met, ev := judgeOnMerge(t, dir, merge, crit); met || !strings.Contains(ev, "diffscan.go") {
		t.Errorf("source change: met=%v (%s), want unmet naming diffscan.go", met, ev)
	}
	dir, merge = mergeRepo(t, func(dir string) { writeFile(t, dir, "CHANGELOG.md", "- `OnlyInDocs` noted.\n") })
	if met, ev := judgeOnMerge(t, dir, merge, "`OnlyInDocs` is unchanged"); met || !strings.Contains(ev, "CHANGELOG.md") {
		t.Errorf("span only in Markdown: met=%v (%s), want unmet naming CHANGELOG.md", met, ev)
	}
}

// #4346: a negative word disables the loose command match only for the span it
// may govern, and a separator inside a quoted argument does not end a command.
func TestVerifyACAgainstDiff_Issue4346CommandFlagSpan(t *testing.T) {
	const run = "unzip -o a.zip -d dir"
	const crit = "`scripts/a.sh` runs `unzip -d`"
	for _, tc := range []struct{ name, line, crit, status string }{
		{"without prompting", run, crit + " without prompting", ACMet},
		{"and does not prompt", run, crit + " and does not prompt", ACMet},
		{"instead of another", run, crit + " instead of `bsdtar`", ACMet},
		{"not another", run, crit + ", not `bsdtar`", ACMet},
		{"with no prompt", run, crit + " with no prompt", ACMet},
		{"negative before but", run, "`scripts/a.sh` does not prompt but runs `unzip -d`", ACMet},
		{"next sentence", run, crit + ". Nothing prompts and no input is read.", ACMet},
		{"negative in a closed aside", run, "`scripts/a.sh` (not the installer) runs `unzip -d`", ACMet},
		{"negative in the sentence before", run, "`scripts/a.sh` does not prompt. It runs `unzip -d`", ACMet},
		{"negative before yet", run, "`scripts/a.sh` does not prompt, yet runs `unzip -d`", ACMet},
		{"second action refers back", run, "`scripts/a.sh` has `unzip -d` and does not require it", ACUnmet},
		{"with no longer", run, "`scripts/a.sh` has `unzip -d` with no longer any caller", ACUnmet},
		{"without the span", run, "`scripts/a.sh` works without `unzip -d`", ACUnmet},
		{"is not used", run, "In `scripts/a.sh` `unzip -d` is not used", ACUnmet},
		{"negated list", run + "\ntar -C d -xf a.tgz\nzip -r a.zip x", "`scripts/a.sh` never runs `tar -C`, `unzip -d` or `zip -r`", ACUnmet},
		{"ambiguous and", run, "`scripts/a.sh` does not prompt and runs `unzip -d`", ACUnmet},
		{"relative clause", run, "`scripts/a.sh` had `unzip -d`, which it no longer uses", ACUnmet},
		{"negated list after a colon", run, "`scripts/a.sh` never runs any of: `unzip -d`", ACUnmet},
		{"negated aside", run, "`scripts/a.sh` never extracts (`unzip -d`)", ACUnmet},
		{"negative in the aside after", run, "`scripts/a.sh` has `unzip -d` (not used)", ACUnmet},
		{"no callers", run, "In `scripts/a.sh` `unzip -d` has no callers", ACUnmet},
		{"span is the subject", run, "In `scripts/a.sh` `unzip -d` is deprecated and does not run", ACUnmet},
		{"next sentence refers back", run, "`scripts/a.sh` had `unzip -d`. It is not used now", ACUnmet},
		{"abbreviation", run, "`scripts/a.sh` never runs extractors, e.g. `unzip -d`", ACUnmet},

		{"single-quoted pipe", "grep -E 'a|b' -l x", "`scripts/a.sh` runs `grep -l`", ACMet},
		{"substitution in quotes", `unzip "$(ls | head -1)" -d dir`, crit, ACMet},
		{"command in quotes", `sh -c "cd x && unzip a.zip -d y"`, crit, ACMet},
		{"escaped quote", `unzip "a\"|b" -d dir`, crit, ACMet},
		{"flag of the next command", `unzip "a|b" | tar -d x`, crit, ACUnmet},
		{"flag inside the quotes", "unzip 'a|b -d c'", crit, ACUnmet},
		{"apostrophe", "unzip Bob's.zip; tar 'x' -d y", crit, ACUnmet},
		{"escaped apostrophes", `unzip \'a | tar\' -d x`, crit, ACUnmet},
		{"unterminated quote", `unzip "a | tar -d x`, crit, ACUnmet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := repo3042(t, map[string]string{"scripts/a.sh": "bsdtar x\n"})
			kept := "bsdtar x\n"
			if strings.Contains(tc.crit, "`bsdtar`") {
				kept = "" // the criterion replaces it, so a finished change drops it (#4357)
			}
			writeFile(t, dir, "scripts/a.sh", kept+tc.line+"\n")
			got, ok := VerifyACAgainstDiff(tc.crit, nil, collect(t, dir), ACTestState{})
			wantStatus(t, tc.name, got, ok, tc.status)
		})
	}
	t.Run("under a heading", func(t *testing.T) {
		const base = "# A\n\n## Setup\n\nText.\n"
		dir := repo3042(t, map[string]string{"docs/a.md": base})
		writeFile(t, dir, "docs/a.md", base+"Run "+run+".\n")
		got, ok := VerifyACAgainstDiff("`docs/a.md` runs `unzip -d` without prompting under `## Setup`.", nil, collect(t, dir), ACTestState{})
		wantStatus(t, "under a heading", got, ok, ACMet)
	})
}
