package stages

import (
	"strings"
	"testing"
)

// #4439: the four criteria of #4325 that finished work was reported unmet for, and
// the control beside them.
func TestVerifyACAgainstDiff_Issue4439Evidence(t *testing.T) {
	const (
		resolver = "src/otherResolver.ts"
		page     = "docs/SETTINGS_AUDIT.md"
		audit    = "| `pr.ci_check_timeout` | getPrCICheckConfig() |\n| `pr.other` | getPrCICheckConfig() |\n"
	)
	base := map[string]string{
		resolver:                      "export const DEFAULT_PR_CI_CHECK_CONFIG = {\n  ciCheckTimeout: 1,\n  autoFixMaxAttempts: 3,\n};\n",
		"src/HeadlessOrchestrator.ts": "const { autoFixMaxAttempts } = getPrCICheckConfig();\n",
		"src/env.ts":                  "read('NIGHTGAUGE_PR_CI_CHECK_TIMEOUT');\n",
		"internal/config.go":          "package internal\n\nvar env = \"NIGHTGAUGE_PR_CI_CHECK_TIMEOUT\" // pr.ci_check_timeout\n",
		page:                          audit,
		"a.md":                        "X\n",
	}
	change := map[string]string{
		resolver:          "export const DEFAULT_PR_CI_CHECK_CONFIG = {\n  autoFixMaxAttempts: 3,\n};\n",
		"src/new.test.ts": "expect(getPrCICheckConfig().autoFixMaxAttempts).toBe(3);\n",
		"src/env.ts":      "read();\n",
		page:              strings.Replace(audit, "| getPrCICheckConfig() |", "| Go |", 1),
	}
	run4357(t, []case4357{
		{"has no key", "`DEFAULT_PR_CI_CHECK_CONFIG` in `otherResolver.ts` has no `ciCheckTimeout` key", base, change, "", ""},
		{"still reads", "`HeadlessOrchestrator` still reads `autoFixMaxAttempts` from `getPrCICheckConfig` with unchanged values", base, change, "", ""},
		{"configuration key", "The Go reader of `pr.ci_check_timeout` and `NIGHTGAUGE_PR_CI_CHECK_TIMEOUT` is unchanged", base, change, "", ""},
		{"named row", "The `pr.ci_check_timeout` row in `docs/SETTINGS_AUDIT.md` no longer lists `getPrCICheckConfig()`", base, change, "", ""},
		{"control: no row named", "`a.md` no longer contains `X`", base, change, ACUnmet, "a.md:1"},
	})
}

func TestVerifyACAgainstDiff_Issue4439HasNo(t *testing.T) {
	base := map[string]string{"a.ts": "k: 1\nretryTimeout: 2\nz\n", "b.ts": "b\n"}
	gone := map[string]string{"a.ts": "retryTimeout: 2\nz\n"}
	kept := map[string]string{"a.ts": "k: 1\nretryTimeout: 2\n"}
	run4357(t, []case4357{
		{"gone", "`a.ts` has no `k` key", base, gone, "", ""},
		{"still held", "`a.ts` has no `k` key", base, kept, ACUnmet, "a.ts:1"},
		{"emphasis", "`a.ts` has **no** `k` key", base, kept, ACUnmet, "a.ts:1"},
		{"part of a longer name", "`a.ts` has no `Timeout` key", base, gone, "", ""},
		{"list, second held", "`a.ts` has no `gone` or `k` key", base, kept, ACUnmet, "`k`"},
		{"list, none held", "`a.ts` has no `gone`, `k`, or `m` keys", base, gone, "", ""},
		{"list split at a comma", "`a.ts` has no `gone`, `k`, and `m` keys", base, gone, "", ""},
		{"symbol in a file", "`D` in `a.ts` has no `k` key", base, kept, "", ""},
		{"narrowed", "`a.ts` has no `k` key in `D`", base, kept, "", ""},
		{"covered by a test", "A test checks that `a.ts` has no `k` key", base, kept, "", ""},
		{"condition", "The command warns if `a.ts` has no `k`", base, kept, "", ""},
		{"condition before", "When `a.ts` has no `k` key and the flag is set, the command exits 1", base, kept, "", ""},
		{"condition split at a comma", "If the flag is set, and `a.ts` has no `k`, the command exits 1", base, kept, "", ""},
		{"reported", "The linter reports that `a.ts` has no `k`", base, kept, "", ""},
		{"no longer true", "No longer true: `a.ts` has no `k`", base, kept, "", ""},
		{"plain lead-in", "Ensure that the file `a.ts` has no `k` key", base, kept, ACUnmet, "a.ts:1"},
		{"beside a kept span", "`a.ts` has no `k` key and keeps `z`", base, map[string]string{"a.ts": "z\n"}, ACMet, "`z`"},
		{"beside a word that keeps", "`a.ts` has no `k` key and stays small", base, gone, "", ""},
		{"heading and an addition", "`a.ts` has no `## Old` section and adds `newKey`", base, map[string]string{"a.ts": "newKey\n"}, ACMet, "newKey"},
		{"glob and an addition", "`a.ts` has no `src/*.old` link and adds `newKey`", base, map[string]string{"a.ts": "newKey\n"}, ACMet, "newKey"},
		{"Go test", "`a.ts` has no `TestFoo` function", base, gone, "", ""},
		{"JS test", "`a.ts` has no `it('foo')` case", base, gone, "", ""},
		{"test run", "`a.ts` has no `go test -run TestFoo` line", base, gone, "", ""},
		{"Go test last in a split list", "`a.ts` has no `gone`, `k`, and `TestFoo` cases", base, gone, "", ""},
		{"Go test asked for beside it", "`a.ts` has no `k` key and `TestFoo` covers it", base, gone, ACUnmet, "TestFoo"},
		{"under a heading", "`a.ts` has no `k` under `## Setup`", base, kept, "", ""},
		{"file deleted", "`a.ts` has no `k` key", base, map[string]string{"a.ts": deleted4357}, "", ""},
		{"addition missing", "`a.ts` has no `k` key and adds `newKey`", base, gone, ACUnmet, "newKey"},
		{"addition there", "`a.ts` has no `k` key and adds `newKey`", base, map[string]string{"a.ts": "newKey\n"}, ACMet, "newKey"},
		{"span of another verb", "`a.ts` has no prompt and runs `newCall`", base, gone, ACUnmet, "newCall"},
		{"no-op", "`a.ts` has no-op `newCall`", base, gone, ACUnmet, "newCall"},
		{"quoted", "`a.ts` prints \"has no\" and `newCall`", base, gone, ACUnmet, "newCall"},
		{"next clause", "`a.ts` has no `k` key; `a.ts` has `newCall`", base, gone, ACUnmet, "newCall"},
	})
}

func TestVerifyACAgainstDiff_Issue4439StillUnchanged(t *testing.T) {
	const crit = "`conf_key` is unchanged"
	base := map[string]string{
		"a.ts": "read('conf_key')\n", "b.ts": "conf_key\n", "m.ts": "other 1\n",
		"p.go": "package p\n\nvar Sym = 1\n\nfunc f() int { return Sym }\n",
	}
	edit := map[string]string{"a.ts": "read('conf_key', 1)\n"}
	drop := map[string]string{"a.ts": "read()\n"}
	all := map[string]string{"a.ts": "read()\n", "b.ts": "b\n"}
	logged := map[string]string{"a.ts": "read()\n", "b.ts": "b\n", "CHANGELOG.md": "- `conf_key` is gone.\n"}
	sym := map[string]string{"p.go": "package p\n\nvar Sym = 2\n\nfunc f() int { return Sym }\n"}
	run4357(t, []case4357{
		{"still uses", "`a.ts` still uses `conf_key`", base, edit, "", ""},
		{"still calls a list", "`a.ts` still calls `read` and `conf_key`", base, edit, "", ""},
		{"still reads, addition missing", "`a.ts` still reads `conf_key` and adds `newKey`", base, edit, ACUnmet, "newKey"},
		{"line edited", crit, base, edit, "", ""},
		{"not modified", "`conf_key` is not modified", base, edit, "", ""},
		{"does not change", "The fix does not change `conf_key`", base, edit, "", ""},
		{"kept and unchanged", "Keep `conf_key` unchanged", base, edit, "", ""},
		{"another line left", crit, base, drop, "", ""},
		{"no line touched", crit, base, map[string]string{"m.ts": "other 2\n"}, ACMet, "conf_key"},
		{"only kept", "`a.ts` keeps `conf_key`", base, edit, ACUnmet, "a.ts"},
		{"gone from the branch", crit, base, all, ACUnmet, "conf_key"},
		{"gone but for a changelog line", crit, base, logged, ACUnmet, "last line"},
		{"gone from the named file", "In `a.ts`, `conf_key` is unchanged", base, drop, ACUnmet, "a.ts"},
		{"beside a kept span that changed", "`conf_key` is unchanged and `a.ts` keeps `read`", base, edit, ACUnmet, "`read`"},
		{"its tests", "`conf_key` is unchanged for the tests", base, edit, ACUnmet, "a.ts"},
		{"tests only pass", "`conf_key` is unchanged and the test suite passes", base, edit, "", ""},
		{"covered by a test", "`conf_key` is unchanged and covered by a test", base, edit, "", ""},
		{"stays the same", "The value of `conf_key` stays the same", base, edit, "", ""},
		{"stays as it is", "`conf_key` stays as it is", base, edit, "", ""},
		{"stays", "`conf_key` stays", base, edit, ACUnmet, "a.ts"},
		{"still reads beside a kept span", "`a.ts` still reads `conf_key` and keeps `other 1`", base, edit, "", ""},
		{"spec field", "The `conf_key` spec field is unchanged", base, edit, "", ""},
		{"Go symbol edited", "`Sym` is unchanged", base, sym, ACUnmet, "p.go:3"},
		{"Go symbol, other wording", "The behaviour of `Sym` is unchanged", base,
			map[string]string{"p.go": strings.Replace(base["p.go"], "return Sym", "return Sym + 1", 1)}, ACUnmet, "p.go"},
		{"Go file that does not parse", "`local` is unchanged", map[string]string{"q.go": "package q\n\nfunc f() { local\n"},
			map[string]string{"a.ts": "local\n"}, ACUnmet, "a.ts"},
	})
}

func TestVerifyACAgainstDiff_Issue4439Row(t *testing.T) {
	base := map[string]string{"a.md": "| k | X |\n| m | X |\n", "b.md": "b\n"}
	held := map[string]string{"a.md": "| k | |\n| m | X |\n"}
	none := map[string]string{"a.md": "| k | |\n| m | |\n"}
	run4357(t, []case4357{
		{"row", "The `k` row of `a.md` no longer contains `X`", base, held, "", ""},
		{"line", "In `a.md`, the `k` line no longer lists `X`", base, held, "", ""},
		{"entry", "The `k` entry in `a.md` no longer lists `X`", base, held, "", ""},
		{"names", "The `k` row in `a.md` no longer names `X`", base, held, "", ""},
		{"rows", "The `k` and `m` rows in `a.md` no longer list `X`", base, held, "", ""},
		{"row is still the subject", "The `k` row in `a.md` is short and no longer lists `X`", base, held, "", ""},
		{"row with a verb and a pronoun", "In `a.md` the `k` row has one reader and it no longer lists `X`", base, held, "", ""},
		{"row with a relative clause", "The `k` row in `a.md`, which lists defaults and limits, no longer contains `X`", base, held, "", ""},
		{"gone from the file", "The `k` row in `a.md` no longer lists `X`", base, none, ACMet, "absent"},
		{"noun not after the span", "The first row of `a.md` no longer lists `X`", base, held, ACUnmet, "a.md:2"},
		{"row of another statement", "The `k` row is short and `a.md` no longer lists `X`", base, held, ACUnmet, "a.md:2"},
		{"row after the phrase", "`a.md` no longer lists the `X` row", base, held, ACUnmet, "a.md:2"},
	})
}

// #4439: quoted text is paired over the whole criterion, and a path that stands only
// in a quoted scope phrase is not one the clause allows to change.
func TestVerifyACAgainstDiff_Issue4439Quoted(t *testing.T) {
	base := map[string]string{"a.go": "package a\n", "CHANGELOG.md": "# C\n"}
	one := map[string]string{"a.go": "package a\n\nvar X = 1\n"}
	two := map[string]string{"a.go": one["a.go"], "CHANGELOG.md": "# C\n\n- more\n"}
	var cases []case4357
	for _, crit := range []string{
		"Unlike \"only `CHANGELOG.md` changes\", only `a.go` changes",
		"Unlike “only `CHANGELOG.md` changes”, only `a.go` changes",
		"Unlike \"only `CHANGELOG.md` and b.md changes\", only `a.go` changes",
	} {
		cases = append(cases,
			case4357{"one file: " + crit, crit, base, one, ACMet, "a.go"},
			case4357{"two files: " + crit, crit, base, two, ACUnmet, "CHANGELOG.md"})
	}
	for _, crit := range []string{
		"The docs say “the `rest` stays; only `a.go` changes”",
		"The docs say \"the `rest` stays; only `a.go` changes\"",
		"The docs say \"only `a.go` changes; the `rest` is unchanged\"",
		"The docs say \"done; `a.go` is unchanged\"",
	} {
		cases = append(cases, case4357{crit, crit, base, one, "", ""})
	}
	run4357(t, append(cases,
		case4357{"quoted path alone", "No file other than \"`a.go`\" is modified", base, one, ACMet, "a.go"},
		case4357{"no allowed path left", "Unlike \"only `a.go` changes\", only the docs change", base, one, "", ""},
		case4357{"closed before the clause", "The docs say \"done\"; `rest` stays", base, one, ACUnmet, "rest"},
	))
}

// #4439: the merged-diff judge keeps the strict line check, and reads a split
// quotation as quoted.
func TestVerifyACOnMerge_Issue4439(t *testing.T) {
	dir, merge := mergeRepo(t, func(dir string) { writeFile(t, dir, "a.ts", "conf_key\n") })
	for crit, want := range map[string]string{
		"`conf_key` is unchanged":                             "a.ts",
		"The docs say \"done; the `README.md` is unchanged\"": "undecidable: neither",
	} {
		if met, ev := judgeOnMerge(t, dir, merge, crit); met || !strings.Contains(ev, want) {
			t.Errorf("%s: met=%v (%s), want unmet with %q", crit, met, ev, want)
		}
	}
}
