package stages

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// #4440: "only" after a hyphen, a quoted scope phrase, a kept verdict and an
// excluded section get no verdict, and the wordings beside them keep theirs.
func TestVerifyACAgainstDiff_Issue4440Undecidable(t *testing.T) {
	const doc = "# A\n\n## Setup\n\nrun git add -A\n\n## Usage\n\nrun git add -A\n"
	left := strings.Replace(doc, "## Usage\n\nrun git add -A", "## Usage\n\nrun git add b", 1)
	base := map[string]string{"a.go": "package a\n\nvar X = 1\n", "docs/a.md": doc, "CHANGELOG.md": "# C\n"}
	one := map[string]string{"a.go": "package a\n\nvar X = 2\n"}
	two := map[string]string{"a.go": one["a.go"], "CHANGELOG.md": "# C\n\n- more\n"}
	section := map[string]string{"docs/a.md": left}

	cases := []case4357{
		{"evidence: call-site-only", "A test in `internal/orchestrator/stages/` covers a call-site-only change", base,
			map[string]string{"CHANGELOG.md": "# C\n\n- more\n", "internal/orchestrator/stages/n_test.go": "package stages\n"}, "", ""},
		{"non-breaking hyphens", "A test in `a.go` covers a call\u2011site\u2011only change", base, two, "", ""},
		{"evidence: stays unmet", "A criterion such as \"`X` is unchanged\" stays unmet when the diff changes the definition of `X`", base, one, "", ""},
		{"verb in a code span", "Adds `stays unmet` to `docs/a.md`", base, map[string]string{"docs/a.md": doc + "stays unmet\n"}, ACMet, "docs/a.md"},
		{"other word after stays", "`X` stays metric", base, one, ACUnmet, "a.go"},
		{"section not excluded", "`docs/a.md` no longer uses `git add -A` under `## Setup`", base, section, ACUnmet, "docs/a.md:5"},
		{"excluded in the clause before", "`docs/a.md` exits 1 outside `## Setup`, and no longer uses `git add -A`", base, section, "", ""},
	}
	for _, crit := range []string{"only `a.go` changes", "only `a.go` is modified", "Only `a.go` changes"} {
		cases = append(cases,
			case4357{crit + ": met", crit, base, one, ACMet, "a.go"},
			case4357{crit + ": unmet", crit, base, two, ACUnmet, "CHANGELOG.md"})
	}
	for _, crit := range []string{
		"A clause that says \"only `a.go` changes\" or \"only `a.go` is modified\" still gets its verdict from `acScope`.",
		"A table test in `internal/orchestrator/stages` covers the three criteria in the Evidence table and the two controls above (\"only `a.go` changes\", and a directory that is itself said to be unchanged).",
		"The docs say \"only `a.go` changes\"",
		"The docs say “only `a.go` changes”",
		"The docs say \"no file other than `a.go` is modified\"",
		"The docs say \"only `a.go` changes; the rest stays\"",
		"The docs say \"only `a.go` changes, and the rest stays\"",
		"The docs say \"the rest stays; only `a.go` changes\"",
		"The docs say \"the rest stays, and only `a.go` changes\"",
		"The docs say “the rest stays; only `a.go` changes”",
	} {
		cases = append(cases,
			case4357{"quoted, one file: " + crit, crit, base, one, "", ""},
			case4357{"quoted, two files: " + crit, crit, base, two, "", ""})
	}
	for _, crit := range []string{
		"For the \"small\" fix only `a.go` changes",
		"For the 5\" fix only `a.go` changes",
		"No file other than `a.go` is modified for the \"other than\" fix",
		"\"No file\" other than `a.go` is modified",
		"As \"only `a.go` changes\" says, only `a.go` changes",
		"The `log` says \"done; ok\"; only `a.go` changes",
	} {
		cases = append(cases,
			case4357{"not quoted, one file: " + crit, crit, base, one, ACMet, "a.go"},
			case4357{"not quoted, two files: " + crit, crit, base, two, ACUnmet, "CHANGELOG.md"})
	}
	for _, verb := range []string{"stays", "remains", "still", "_stays_"} {
		for _, verdict := range []string{"met", "unmet", "`unmet`", "**met**", "\"unmet\""} {
			crit := "The criterion for `X` " + verb + " " + verdict
			cases = append(cases, case4357{crit, crit, base, one, "", ""})
		}
	}
	for _, word := range []string{"outside", "except in", "except under", "_outside_"} {
		crit := "`docs/a.md` no longer uses `git add -A` " + word + " `## Setup`"
		cases = append(cases, case4357{crit, crit, base, section, "", ""})
	}
	run4357(t, cases)
}

// #4440: a directory is judged by the diffed files under it, and only when the
// clause says the directory itself is unchanged.
func TestVerifyACAgainstDiff_Issue4440Directory(t *testing.T) {
	const evidenceRow = "Regression test in `internal/a/` covers a call-site change to a symbol whose definition is unchanged"
	base := map[string]string{"internal/a/x.go": "package a\n\nvar X = 1\n", "internal/ab/y.go": "package ab\n", "m.txt": "one\n"}
	edit := map[string]string{"internal/a/x.go": "package a\n\nvar X = 2\n"}
	outside := map[string]string{"internal/ab/y.go": "package ab\n\nvar Y = 1\n"}
	added := map[string]string{"internal/a/n_test.go": "package a\n"}

	cases := []case4357{
		{"evidence: file added there", evidenceRow, base, added, "", ""},
		{"evidence: nothing added there", evidenceRow, base, outside, "", ""},
		{"added", "`internal/a/` is unchanged", base, added, ACUnmet, "internal/a/n_test.go"},
		{"deleted", "`internal/a/` is unchanged", base, map[string]string{"internal/a/x.go": deleted4357}, ACUnmet, "internal/a/x.go"},
		{"renamed out", "`internal/a/` is unchanged", base,
			map[string]string{"internal/a/x.go": deleted4357, "internal/b/x.go": base["internal/a/x.go"]}, ACUnmet, "internal/a/x.go"},
		{"nothing under it", "`internal/a/` is unchanged", base, outside, ACMet, "not in the diff"},
		{"no slash, nothing under it", "`internal/a` is unchanged", base, outside, ACMet, "not in the diff"},
		{"listed with a changed file", "`m.txt` and `internal/b/` are unchanged", base, map[string]string{"m.txt": "two\n"}, ACUnmet, "m.txt"},
		{"a changed file beats an undecided directory", "In `internal/a/`, `m.txt` is unchanged", base,
			map[string]string{"m.txt": "two\n", "internal/a/x.go": edit["internal/a/x.go"]}, ACUnmet, "m.txt"},
	}
	for _, crit := range []string{
		"`internal/a/` is unchanged",
		"`internal/a` is unchanged",
		"The `internal/a/` directory itself is not modified",
		"The change leaves `internal/a/` untouched",
		"Both `m.txt` and `internal/a/` remain unchanged",
		"The `internal/a/` folder and `internal/b/` folder are unchanged",
		"`internal/a/`, `internal/b/` and `m.txt` are unchanged",
		"`internal/a/` is kept unchanged",
		"The `internal` directory is unchanged",
		"The `docs` and `internal` directories are unchanged",
	} {
		cases = append(cases, case4357{"itself: " + crit, crit, base, edit, ACUnmet, "internal/a/x.go"})
	}
	for _, crit := range []string{
		"The helper in `internal/a/` is unchanged",
		"The helper in the shared `internal/a/` directory is unchanged",
		"The helper in package `internal/a/` is unchanged",
		"The helper in directory `internal/a/` is unchanged",
		"The layout of existing `internal/a/` is unchanged",
		"The helper in our own shared package `internal/a/` is unchanged",
		"The helper in the `internal` directory is unchanged",
		"`internal` is unchanged",
		"The layout of `m.txt` and `internal/a/` is unchanged",
		"`internal/a/` tests are unchanged",
		"Everything outside `internal/a/` is unchanged",
		"`internal/a/` is unchanged except for its tests",
		"The run passes when `internal/a/` is unchanged",
	} {
		cases = append(cases, case4357{"not itself: " + crit, crit, base, edit, "", ""})
	}
	run4357(t, cases)
}

func TestVerifyACOnMerge_Issue4440(t *testing.T) {
	dir, merge := mergeRepo(t, func(dir string) { writeFile(t, dir, "internal/a/x.go", "package a\n") })
	for crit, want := range map[string]string{
		"The criterion for `matchLine` stays unmet":     "undecidable: the clause is about",
		"`matchLine` is removed outside `## Setup`":     "undecidable: the clause excludes",
		"`internal/a/` is unchanged":                    "`internal/a/x.go` under `internal/a/` changes",
		"The helper in `internal/a/` is unchanged":      "undecidable: the clause does not say",
		"`internal/a` is unchanged":                     "`internal/a/x.go` under `internal/a` changes",
		"The criterion for `matchLine` remains \"met\"": "undecidable: the clause is about",
		"The `internal` directory is unchanged":         "the diff changes `internal/a/x.go` under `internal`",
		"`internal` is unchanged":                       "undecidable: the clause names a directory",
		"`internal/b/` is unchanged":                    "undecidable: `internal/b/` is a directory",
	} {
		if met, ev := judgeOnMerge(t, dir, merge, crit); met || !strings.HasPrefix(ev, want) {
			t.Errorf("%s: met=%v (%s), want unmet with %q", crit, met, ev, want)
		}
	}
}

// A criterion listing many directories is read in one pass: a scan per directory
// took over five seconds at this size.
func TestACUnchangedDirs_LongList(t *testing.T) {
	const n = 5000
	start := time.Now()
	if got := len(acUnchangedDirs(longList4440(n) + " are unchanged")); got != n {
		t.Errorf("%d directories, want %d", got, n)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %s", took)
	}
}

func longList4440(n int) string {
	dirs := make([]string, n)
	for i := range dirs {
		dirs[i] = fmt.Sprintf("`d%d/`", i)
	}
	return strings.Join(dirs, ", ")
}

// #4440: the quotation is paired over the whole criterion, with code spans before
// the clause left out of its offsets.
func TestACClaimsScope_QuoteSpansClauses(t *testing.T) {
	for crit, want := range map[string]bool{
		"`a/long/span/name` says \"done; only `a.go` changes\" here":    false,
		"`a/long/span/name` says \"done\"; only `a.go` changes \"now\"": true,
	} {
		cs := parseACClauses(crit)
		if len(cs) != 2 || acClaimsScope(cs[1]) != want {
			t.Errorf("%s: %d clauses, want 2 and claims scope %v", crit, len(cs), want)
		}
	}
}
