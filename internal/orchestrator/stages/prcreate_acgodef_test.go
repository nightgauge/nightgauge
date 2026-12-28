package stages

import (
	"slices"
	"strings"
	"testing"
)

// #4416: "`X` is unchanged" is judged on the Go definition of X, not on the
// lines that use it. #4413 changed only a call site of acFailureEvidenceRE.
func TestVerifyACAgainstDiff_Issue4416GoDefinition(t *testing.T) {
	const (
		def  = "pkg/def.go"
		use  = "pkg/use.go"
		one  = "`acFailureEvidenceRE` is unchanged"
		both = "`acResultEvidenceRE` and `acFailureEvidenceRE` are unchanged. Evidence with no ignored form keeps the verdict it has today. " +
			"Evidence with one gets the verdict the same text gets today without it, so \"33 passed, 0 failed, 2 errors\" " +
			"is met because \"33 passed, 2 errors\" is met today."
		defs = "package pkg\n\nimport \"regexp\"\n\n" +
			"var acResultEvidenceRE = regexp.MustCompile(`ok`)\n\n" +
			"// acFailureEvidenceRE matches a failure.\nvar acFailureEvidenceRE = regexp.MustCompile(`FAIL`)\n"
		uses = "package pkg\n\nfunc failed(evidence, checked string) bool {\n" +
			"\treturn acFailureEvidenceRE.MatchString(evidence)\n}\n"
		usesNew = "package pkg\n\nfunc failed(evidence, checked string) bool {\n" +
			"\treturn acFailureEvidenceRE.MatchString(checked)\n}\n"
		multi    = "package pkg\n\nvar limits = []int{\n\t1,\n\t2,\n}\n\nfunc size() int {\n\treturn len(limits)\n}\n"
		group    = "package pkg\n\nconst (\n\tfirst = iota\n\tsecond\n\tthird\n)\n"
		embed    = "package pkg\n\nimport _ \"embed\"\n\n//go:embed a.txt\nvar page string\n\nfunc show() string { return page }\n"
		apart    = "package pkg\n\nimport _ \"embed\"\n\n//go:embed a.txt\n\n// page is shown.\nvar page string\n\nfunc show() string { return page }\n"
		mixed    = "package pkg\n\nconst (\n\talpha = iota\n\tbeta\n\tgamma = 7\n\tdelta\n)\n\nvar last = delta\n"
		twice    = "package pkg\n\ntype a int\n\nfunc (a) size() int {\n\treturn 1\n}\n\ntype b int\n\nfunc (b) size() int {\n\treturn 2\n}\n"
		script   = "scripts/a.sh"
		scripted = "echo acFailureEvidenceRE\n"
	)
	base := map[string]string{def: defs, use: uses}
	sub := func(s, from, to string) string {
		t.Helper()
		if !strings.Contains(s, from) {
			t.Fatalf("fixture does not hold %q", from)
		}
		return strings.Replace(s, from, to, 1)
	}
	oneFile := defs + strings.TrimPrefix(uses, "package pkg\n")
	passed := ACTestState{Passed: true, Source: "unit tests"}
	for _, tc := range []struct {
		name, crit   string
		base, change map[string]string // an empty change body deletes the file
		tests        ACTestState
		status       string
		evidence     string
	}{
		{"#4413 call site changed", one, map[string]string{def: oneFile},
			map[string]string{def: sub(oneFile, "MatchString(evidence)", "MatchString(checked)")}, ACTestState{}, ACMet, "`pkg/def.go:8`"},
		{"definition in an undiffed file", one, base, map[string]string{use: usesNew}, ACTestState{}, ACMet, "`pkg/def.go:8`"},
		{"passing tests", one, base, map[string]string{use: usesNew}, passed, ACMet, "only refer to"},
		{"#4408 list, call site changed", both, base, map[string]string{use: usesNew}, ACTestState{}, ACMet, "`acResultEvidenceRE` at"},
		{"list, first pattern changed", both, base, map[string]string{def: sub(defs, "`ok`", "`okay`")}, ACTestState{}, ACUnmet,
			"definition of `acResultEvidenceRE`"},
		{"kind noun and path", "The `acFailureEvidenceRE` pattern is not modified in `pkg/def.go`", base, map[string]string{use: usesNew},
			ACTestState{}, ACMet, def},
		{"path without the definition", "`acFailureEvidenceRE` is unchanged in `pkg/use.go`", base, map[string]string{use: usesNew},
			ACTestState{}, ACUnmet, use},
		{"reference added", one, base, map[string]string{use: uses + "\nvar _ = acFailureEvidenceRE\n"}, ACTestState{}, ACMet, ""},
		{"reference removed", one, base, map[string]string{use: ""}, ACTestState{}, ACMet, ""},
		{"call and Markdown mention", one, base, map[string]string{use: usesNew, "CHANGELOG.md": "- `acFailureEvidenceRE` noted.\n"},
			ACTestState{}, ACMet, "Markdown"},
		{"moved within the package", one, base, map[string]string{def: sub(defs, "var acFailureEvidenceRE = regexp.MustCompile(`FAIL`)\n", ""),
			"pkg/new.go": "package pkg\n\nimport \"regexp\"\n\nvar acFailureEvidenceRE = regexp.MustCompile(`FAIL`)\n"}, ACTestState{}, ACMet, "pkg/new.go:5"},

		{"pattern changed", one, base, map[string]string{def: sub(defs, "`FAIL`", "`FAILED`")}, ACTestState{}, ACUnmet, def},
		{"pattern and call site changed", one, base, map[string]string{def: sub(defs, "`FAIL`", "`FAILED`"), use: usesNew},
			ACTestState{}, ACUnmet, def},
		{"multi-line value changed", "`limits` is unchanged", map[string]string{def: multi},
			map[string]string{def: sub(multi, "\t2,", "\t3,")}, ACTestState{}, ACUnmet, "pkg/def.go:3"},
		{"function body changed", "`size()` is unchanged", map[string]string{def: multi},
			map[string]string{def: sub(multi, "return len(limits)", "return 2")}, ACTestState{}, ACUnmet, "definition of `size`"},
		{"function comment changed", "`size()` is unchanged", map[string]string{def: multi},
			map[string]string{def: sub(multi, "\treturn len", "\t// Why.\n\treturn len")}, ACTestState{}, ACMet, ""},
		{"signature changed", "`size` is unchanged", map[string]string{def: multi},
			map[string]string{def: sub(multi, "size() int", "size() (n int)")}, ACTestState{}, ACUnmet, ""},
		{"definition deleted", one, base, map[string]string{def: sub(defs, "var acFailureEvidenceRE = regexp.MustCompile(`FAIL`)\n", "")},
			ACTestState{}, ACUnmet, ""},
		{"iota group reordered", "`third` is unchanged", map[string]string{def: group},
			map[string]string{def: sub(group, "\tsecond\n", "\tsecond\n\tbetween\n")}, ACTestState{}, ACUnmet, "definition of `third`"},
		{"iota group appended to", "`third` is unchanged", map[string]string{def: group},
			map[string]string{def: sub(group, "\tthird\n", "\tthird\n\tfourth\n")}, ACTestState{}, ACMet, ""},
		{"iota group appended to, use changed", "`third` is unchanged", map[string]string{def: group + "\nvar last = third\n"},
			map[string]string{def: sub(group, "\tthird\n", "\tthird\n\tfourth\n") + "\nvar last = third + 1\n"}, ACTestState{}, ACMet, "pkg/def.go:6"},
		{"embed directive and use changed", "`page` is unchanged", map[string]string{def: embed},
			map[string]string{def: sub(sub(embed, "a.txt", "b.txt"), "return page", "return page + page")}, ACTestState{}, ACUnmet,
			def},
		{"embed directive changed", "`page` is unchanged", map[string]string{def: embed},
			map[string]string{def: sub(embed, "a.txt", "b.txt")}, ACTestState{}, ACUnmet, "definition of `page`"},
		{"detached embed directive changed", "`page` is unchanged", map[string]string{def: apart},
			map[string]string{def: sub(sub(apart, "a.txt", "b.txt"), "return page", "return page + page")}, ACTestState{}, ACUnmet,
			def},
		{"detached embed directive changed alone", "`page` is unchanged", map[string]string{def: apart},
			map[string]string{def: sub(apart, "a.txt", "b.txt")}, ACTestState{}, ACUnmet, "definition of `page`"},
		{"embedded variable used", "`page` is unchanged", map[string]string{def: embed},
			map[string]string{def: sub(embed, "return page", "return page + page")}, ACTestState{}, ACMet, "pkg/def.go:6"},
		{"linkname and use changed", "`mode` is unchanged",
			map[string]string{def: "package pkg\n\nvar mode = 1\n\nvar _ = mode\n\n//go:linkname mode a.mode\n"},
			map[string]string{def: "package pkg\n\nvar mode = 1\n\nvar _ = mode + 1\n\n//go:linkname mode b.mode\n"}, ACTestState{}, ACUnmet, ""},
		{"earlier iota constant renamed", "`third` is unchanged", map[string]string{def: group},
			map[string]string{def: sub(group, "\tsecond\n", "\tother\n")}, ACTestState{}, ACMet, ""},
		{"inserted before a repeated literal", "`delta` is unchanged", map[string]string{def: mixed},
			map[string]string{def: sub(sub(mixed, "\tbeta\n", "\tnext\n\tbeta\n"), "last = delta", "last = delta + 1")}, ACTestState{}, ACMet, "pkg/def.go:8"},
		{"repeated literal changed", "`delta` is unchanged", map[string]string{def: mixed},
			map[string]string{def: sub(mixed, "gamma = 7", "gamma = 8")}, ACTestState{}, ACUnmet, "definition of `delta`"},
		{"iota expression changed", "`third` is unchanged", map[string]string{def: group},
			map[string]string{def: sub(group, "= iota", "= iota + 1")}, ACTestState{}, ACUnmet, "definition of `third`"},
		{"map literal index", "`third` is unchanged", map[string]string{def: group},
			map[string]string{use: "package pkg\n\nvar names = map[int]string{third: \"c\"}\n"}, ACTestState{}, ACMet, "pkg/def.go:6"},
		{"array literal index", "`third` is unchanged", map[string]string{def: group},
			map[string]string{use: "package pkg\n\nvar names = [...]string{third: \"c\"}\n"}, ACTestState{}, ACMet, "pkg/def.go:6"},
		{"struct literal field", "`third` is unchanged", map[string]string{def: group},
			map[string]string{use: "package pkg\n\nvar v = T{third: 1}\n"}, ACTestState{}, ACUnmet, use},
		{"every definition changed", "`size` is unchanged", map[string]string{def: twice},
			map[string]string{def: sub(sub(twice, "return 1", "return 3"), "return 2", "return 4")}, ACTestState{}, ACUnmet, "definition of `size`"},
		{"definition of", "The definition of `acFailureEvidenceRE` is unchanged", base, map[string]string{use: usesNew}, ACTestState{}, ACMet, ""},
		{"split-off callers", "`acFailureEvidenceRE` is unchanged, and its callers are untouched", base, map[string]string{use: usesNew},
			ACTestState{}, ACUnmet, use},
		{"split-off callers after a semicolon", "`acFailureEvidenceRE` is unchanged; its callers are unchanged", base,
			map[string]string{use: usesNew}, ACTestState{}, ACUnmet, use},
		{"split-off calls", "`acFailureEvidenceRE` is unchanged, and calls to it are unchanged", base, map[string]string{use: usesNew},
			ACTestState{}, ACUnmet, use},
		{"no call site", "`acFailureEvidenceRE` is unchanged. No call site changes", base, map[string]string{use: usesNew},
			ACTestState{}, ACUnmet, use},
		{"identical call sites", "`acFailureEvidenceRE` is unchanged. Every call site is identical", base, map[string]string{use: usesNew},
			ACTestState{}, ACUnmet, use},
		{"var became const", "`mode` is unchanged", map[string]string{def: "package pkg\n\nvar mode = 1\n"},
			map[string]string{def: "package pkg\n\nconst mode = 1\n"}, ACTestState{}, ACUnmet, ""},

		{"assigned", one, base, map[string]string{use: uses + "\nfunc init() { acFailureEvidenceRE = nil }\n"}, ACTestState{}, ACUnmet, use},
		{"address taken", one, base, map[string]string{use: uses + "\nvar p = &acFailureEvidenceRE\n"}, ACTestState{}, ACUnmet, use},
		{"element set", "`limits` is unchanged", map[string]string{def: multi},
			map[string]string{use: "package pkg\n\nfunc init() { limits[0] = 9 }\n"}, ACTestState{}, ACUnmet, use},
		{"shadowed", one, base, map[string]string{use: sub(uses, "\treturn", "\tacFailureEvidenceRE := acResultEvidenceRE\n\treturn")},
			ACTestState{}, ACUnmet, use},
		{"second definition", one, base, map[string]string{"other/a.go": "package other\n\nvar acFailureEvidenceRE = 1\n"},
			ACTestState{}, ACUnmet, "other/a.go"},
		{"other language", one, map[string]string{def: defs, use: uses, script: scripted},
			map[string]string{use: usesNew, script: scripted + scripted}, ACTestState{}, ACUnmet, script},
		{"branch file does not parse", one, base, map[string]string{use: usesNew + "}\n"}, ACTestState{}, ACUnmet, use},
		{"no Go definition", "`evidence` is unchanged", base, map[string]string{use: sub(uses, "(evidence)", "(evidence + checked)")},
			ACTestState{}, "", ""}, // a changed line may only refer to it (#4439)
		{"keeps", "`failed` keeps `acFailureEvidenceRE`", base, map[string]string{use: usesNew}, ACTestState{}, ACUnmet, ""},
		{"calls to it", "Calls to `acFailureEvidenceRE` are unchanged", base, map[string]string{use: usesNew}, ACTestState{}, ACUnmet, use},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := repo3042(t, tc.base)
			for p, body := range tc.change {
				if body == "" {
					gitOut(t, dir, "rm", "-q", p)
					continue
				}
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

// #4416: a package renamed without an edit changes no definition.
func TestVerifyACAgainstDiff_Issue4416PureRename(t *testing.T) {
	dir := repo3042(t, map[string]string{"old/a.go": "package pkg\n\nvar kept = 1\n"})
	writeFile(t, dir, "new/a.go", "package pkg\n\nvar kept = 1\n")
	gitOut(t, dir, "rm", "-q", "old/a.go")
	commitAll(t, dir)
	got, ok := VerifyACAgainstDiff("`kept` is unchanged", nil, collect(t, dir), ACTestState{})
	wantStatus(t, "pure rename", got, ok, ACMet)
}

// #4416: the merged-diff judge keeps the strict line check.
func TestVerifyACOnMerge_Issue4416StaysStrict(t *testing.T) {
	dir, merge := mergeRepo(t, func(dir string) {
		writeFile(t, dir, "internal/scan/use.go", "package scan\n\nvar _ = DiffSecretsExcludePattern\n")
	})
	if met, ev := judgeOnMerge(t, dir, merge, "`DiffSecretsExcludePattern` is unchanged"); met || !strings.Contains(ev, "use.go") {
		t.Errorf("reference on a merged diff: met=%v (%s), want unmet naming use.go", met, ev)
	}
}

// #4416: a name repeated in one const group must not multiply the repeated text
// without bound; past the limit there is no answer.
func TestAcGoNamedBounded(t *testing.T) {
	src := "package a\n\nconst (\n\tX = iota" + strings.Repeat(" + 1", 1000) + "\n" + strings.Repeat("\tX\n", 10000) + ")\n"
	if _, _, ok := acGoNamed("X", "a.go", src); ok {
		t.Error("a file over the collection limit got an answer")
	}
	if defs, _, ok := acGoNamed("X", "a.go", "package a\n\nconst (\n\tX = iota\n\tY\n)\n"); !ok || len(defs) != 1 {
		t.Errorf("small group: %d definitions, ok=%v", len(defs), ok)
	}
}

// #4416: only a closed wording is about the definition.
func TestAcGoUnchangedNames(t *testing.T) {
	for _, tc := range []struct {
		clause   string
		afterAnd bool
		want     []string
	}{
		{"`X` is unchanged", false, []string{"X"}},
		{"The existing `X()` function remains untouched.", false, []string{"X"}},
		{"In `a/b.go`, the constants `A`, `B`, and `C` are not changed", false, []string{"A", "B", "C"}},
		{"`X` stays intact in `a/b.go`; nothing else", false, []string{"X"}},
		{"`X` is unchanged", true, []string{"X"}},
		{"`X` are unchanged", true, nil},
		{"The behaviour of `X` is unchanged", false, nil},
		{"Calls to `X` are unchanged", false, nil},
		{"Keep `X` unchanged", false, nil},
		{"`X` is unchanged for callers", false, nil},
		{"`X` is unchanged. Its callers remain as they are", false, nil},
		{"`X` is unchanged. Code that reads `X` stays as it is", false, nil},
		{"`X` is unchanged. Evidence keeps the verdict it has today.", false, []string{"X"}},
		{"`X` tests are unchanged", false, nil},
		{"`pkg.X` is unchanged", false, nil},
		{"`_` is unchanged", false, nil},
	} {
		c := parseACClause(tc.clause)
		c.AfterAnd = tc.afterAnd
		if got := acGoUnchangedNames(c); !slices.Equal(got, tc.want) {
			t.Errorf("%q (after and: %v) = %q, want %q", tc.clause, tc.afterAnd, got, tc.want)
		}
	}
}
