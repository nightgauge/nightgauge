package preflight

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

func writeTreeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestParseACs_LongTextCappedByRune pins the parity cap (#2906): an
// over-long criterion is kept and truncated to maxACText runes, never
// dropped and never split mid-character. The SDK test asserts the same.
func TestParseACs_LongTextCappedByRune(t *testing.T) {
	long := strings.Repeat("é", maxACText+10)
	got := parseACs("## Verification\n\n- " + long + "\n- [ ] " + strings.Repeat("ü", maxACText+10) + "\n")
	if len(got) != 2 {
		t.Fatalf("want 2 criteria, got %d", len(got))
	}
	for _, c := range got {
		if n := utf8.RuneCountInString(c.text); n != maxACText || !utf8.ValidString(c.text) {
			t.Errorf("criterion %d: %d runes, valid=%v; want %d valid runes", c.index, n, utf8.ValidString(c.text), maxACText)
		}
	}
}

func TestParseACs(t *testing.T) {
	body := `## Acceptance Criteria

- [ ] New file ` + "`docs/FOO.md`" + ` exists
- [x] npm run lint passes
* [X] Symbol added
- [ ]
Some prose, not a checkbox.
`
	acs := parseACs(body)
	if len(acs) != 3 {
		t.Fatalf("parsed %d ACs, want 3: %+v", len(acs), acs)
	}
	if acs[0].state != "unchecked" || acs[1].state != "checked" || acs[2].state != "checked" {
		t.Errorf("checkbox states wrong: %+v", acs)
	}
	if acs[2].index != 2 {
		t.Errorf("indices must be sequential, got %+v", acs)
	}
}

func TestReconcileACs_FileExists(t *testing.T) {
	dir := t.TempDir()
	writeTreeFile(t, dir, "docs/FOO.md", "# Foo\n")

	res := ReconcileACs(dir, 42, "- [ ] New file `docs/FOO.md` exists\n- [ ] New file `docs/MISSING.md` created\n")
	if len(res.AcceptanceCriteria) != 2 {
		t.Fatalf("want 2 criteria, got %+v", res.AcceptanceCriteria)
	}
	first, second := res.AcceptanceCriteria[0], res.AcceptanceCriteria[1]
	if first.Classification != ACSatisfied || first.RuleApplied == nil || *first.RuleApplied != "file-exists" {
		t.Errorf("first = %+v, want satisfied via file-exists", first)
	}
	if len(first.Evidence) != 1 || first.Evidence[0] != "docs/FOO.md" {
		t.Errorf("first evidence = %v", first.Evidence)
	}
	if second.Classification != ACUnsatisfied {
		t.Errorf("second = %+v, want unsatisfied", second)
	}
	if res.AggregateStatus != AggPartial {
		t.Errorf("aggregate = %s, want partial", res.AggregateStatus)
	}
	if res.SuggestedRoute.Approach != "standard" || len(res.SuggestedRoute.FocusACs) != 1 || res.SuggestedRoute.FocusACs[0] != 1 {
		t.Errorf("route = %+v", res.SuggestedRoute)
	}
}

func TestReconcileACs_AllSatisfied_VerifyAndClose(t *testing.T) {
	dir := t.TempDir()
	writeTreeFile(t, dir, ".github/workflows/ci.yml", "name: CI\njobs:\n  build-and-test:\n    steps: []\n")
	writeTreeFile(t, dir, "package.json", `{"scripts":{"lint":"eslint ."}}`)

	body := "- [ ] Workflow .github/workflows/ci.yml has job `build-and-test`\n" +
		"- [ ] Script `lint` runs via npm run lint\n"
	res := ReconcileACs(dir, 7, body)
	if res.AggregateStatus != AggAllSatisfied {
		t.Fatalf("aggregate = %s, want all-satisfied: %+v", res.AggregateStatus, res.AcceptanceCriteria)
	}
	if res.SuggestedRoute.Approach != "verify-and-close" {
		t.Errorf("approach = %s, want verify-and-close", res.SuggestedRoute.Approach)
	}
}

func TestReconcileACs_MostlySatisfied_NarrowScope(t *testing.T) {
	dir := t.TempDir()
	// 4 satisfied file-exists + 1 undetectable (no rule matches) = 80%
	// satisfied, zero unsatisfied → mostly-satisfied / narrow-scope.
	for _, f := range []string{"a.md", "b.md", "c.md", "d.md"} {
		writeTreeFile(t, dir, f, "x\n")
	}
	body := "- [ ] File `a.md` exists\n" +
		"- [ ] File `b.md` exists\n" +
		"- [ ] File `c.md` exists\n" +
		"- [ ] File `d.md` exists\n" +
		"- [ ] The dashboard feels snappier\n"
	res := ReconcileACs(dir, 8, body)
	if res.AggregateStatus != AggMostlySatisfied {
		t.Fatalf("aggregate = %s, want mostly-satisfied: %+v", res.AggregateStatus, res.AcceptanceCriteria)
	}
	if res.SuggestedRoute.Approach != "narrow-scope" {
		t.Errorf("approach = %s, want narrow-scope", res.SuggestedRoute.Approach)
	}
	if len(res.SuggestedRoute.FocusACs) != 1 || res.SuggestedRoute.FocusACs[0] != 4 {
		t.Errorf("focus_acs = %v, want [4]", res.SuggestedRoute.FocusACs)
	}
}

func TestReconcileACs_NoACs(t *testing.T) {
	res := ReconcileACs(t.TempDir(), 9, "Just prose. No checkboxes here.")
	if res.AggregateStatus != AggNoACsDetected {
		t.Errorf("aggregate = %s, want no-acs-detected", res.AggregateStatus)
	}
	if res.SuggestedRoute.Approach != "standard" {
		t.Errorf("approach = %s, want standard", res.SuggestedRoute.Approach)
	}
}

func TestReconcileACs_GrepForSymbol(t *testing.T) {
	dir := t.TempDir()
	writeTreeFile(t, dir, "src/service.go", "package src\n\nfunc ResolveThing() {}\n")

	res := ReconcileACs(dir, 10, "- [ ] Added function `ResolveThing`\n- [ ] Added function `MissingThing`\n")
	first, second := res.AcceptanceCriteria[0], res.AcceptanceCriteria[1]
	if first.Classification != ACSatisfied || *first.RuleApplied != "grep-for-symbol" {
		t.Errorf("first = %+v, want satisfied via grep-for-symbol", first)
	}
	if second.Classification != ACUnsatisfied {
		t.Errorf("second = %+v, want unsatisfied", second)
	}
}

func TestReconcileACs_GrepForSymbol_ShellScriptValue(t *testing.T) {
	dir := t.TempDir()
	writeTreeFile(t, dir, "scripts/test-dev-stack-env.sh", "#!/bin/sh\nexport STRIPE_SECRET_KEY_TEST=rk_test_caller\n")

	res := ReconcileACs(dir, 12, "- [ ] `scripts/test-dev-stack-env.sh` exported `rk_test_caller` as `STRIPE_SECRET_KEY_TEST=rk_test_caller`\n")
	ac := res.AcceptanceCriteria[0]
	if ac.RuleApplied == nil || *ac.RuleApplied != "grep-for-symbol" {
		t.Fatalf("rule = %v, want grep-for-symbol", ac.RuleApplied)
	}
	if ac.Classification != ACSatisfied {
		t.Fatalf("classification = %s, want satisfied (%+v)", ac.Classification, ac)
	}
	if len(ac.Evidence) != 1 || ac.Evidence[0] != filepath.Join("scripts", "test-dev-stack-env.sh") {
		t.Errorf("evidence = %v, want scripts/test-dev-stack-env.sh", ac.Evidence)
	}
}

func TestReconcileACs_GrepForSymbol_MissVerdicts(t *testing.T) {
	dir := t.TempDir()
	writeTreeFile(t, dir, "db/schema.sql", "CREATE TABLE ledger_rows (id int);\n")
	writeTreeFile(t, dir, "deploy/app.yaml", "name: yaml_value_here\n")
	writeTreeFile(t, dir, "node_modules/pkg/hidden.sh", "hidden_value_here\n")

	body := "- [ ] Exported `bareMissing`\n" +
		"- [ ] Added function `missingThing`\n" +
		"- [ ] Added `ledger_rows`\n" +
		"- [ ] Added `yaml_value_here`\n" +
		"- [ ] Added `hidden_value_here`\n"
	res := ReconcileACs(dir, 13, body)
	want := []string{ACUndetectable, ACUnsatisfied, ACSatisfied, ACSatisfied, ACUndetectable}
	for i, w := range want {
		if got := res.AcceptanceCriteria[i].Classification; got != w {
			t.Errorf("ac[%d] = %s, want %s (%+v)", i, got, w, res.AcceptanceCriteria[i])
		}
	}
}

func TestReconcileACs_DocSection(t *testing.T) {
	dir := t.TempDir()
	writeTreeFile(t, dir, "docs/GUIDE.md", "# Guide\n\n## Setup\n\ntext\n")

	body := "- [ ] Documented in docs/GUIDE.md under section `Setup`\n" +
		"- [ ] Documented in docs/GUIDE.md under section `Missing Part`\n"
	res := ReconcileACs(dir, 11, body)
	first, second := res.AcceptanceCriteria[0], res.AcceptanceCriteria[1]
	if first.Classification != ACSatisfied || *first.RuleApplied != "doc-section-present" {
		t.Errorf("first = %+v, want satisfied via doc-section-present", first)
	}
	if second.Classification != ACUnsatisfied {
		t.Errorf("second = %+v", second)
	}
}

func TestReconcileACs_BranchProtection_Undetectable(t *testing.T) {
	res := ReconcileACs(t.TempDir(), 12, "- [ ] Branch protection on main requires required check `CI`\n")
	c := res.AcceptanceCriteria[0]
	if c.RuleApplied == nil || *c.RuleApplied != "branch-protection-rule-present" {
		t.Fatalf("rule = %v, want branch-protection-rule-present", c.RuleApplied)
	}
	// Offline deterministic gate: matched but not evaluated via forge API.
	if c.Classification != ACUndetectable {
		t.Errorf("classification = %s, want undetectable", c.Classification)
	}
}

// TestReconcileACs_AllUndetectable_FocusesEveryCriterion pins the polarity of
// the all-undetectable route (#1011).
//
// The body is #228's three real acceptance criteria — ordinary prose checkboxes
// naming no file, symbol, npm script, doc section, workflow job or branch
// protection, so no rule in the library matches and every one classifies
// undetectable. That is the honest verdict, and it is also the case the route
// got backwards: it handed the planner an EMPTY focus list, the same answer
// all-satisfied gives, on the run whose entire purpose was to demonstrate the
// pipeline does good work.
func TestReconcileACs_AllUndetectable_FocusesEveryCriterion(t *testing.T) {
	body := "- [ ] Bootstrap supports cursor/offset continuation so a client can fetch the full corpus\n" +
		"- [ ] A large org fully bootstraps across pages (integration test)\n" +
		"- [ ] OpenAPI updated; contract test covers the multi-page path\n"
	res := ReconcileACs(t.TempDir(), 228, body)

	// The premise, asserted so a future change to the rule library that makes
	// one of these evaluable fails HERE with a clear reason rather than making
	// the real assertion below silently vacuous.
	if len(res.AcceptanceCriteria) != 3 {
		t.Fatalf("parsed %d criteria, want 3 — the fixture no longer exercises the branch",
			len(res.AcceptanceCriteria))
	}
	if res.AggregateStatus != AggUndetectable {
		t.Fatalf("aggregate = %s, want %s — the fixture no longer exercises the branch",
			res.AggregateStatus, AggUndetectable)
	}

	want := []int{0, 1, 2}
	got := res.SuggestedRoute.FocusACs
	if len(got) != len(want) {
		t.Fatalf("focus_acs = %v, want %v — \"none could be evaluated\" is maximum uncertainty "+
			"and must focus every criterion, not none", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("focus_acs = %v, want %v", got, want)
		}
	}
}

// TestReconcileACs_AllSatisfiedStillFocusesNothing is the control. Without it,
// the fix above could be "always focus everything", which would destroy the one
// state that legitimately focuses nothing.
func TestReconcileACs_AllSatisfiedStillFocusesNothing(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x.md"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := ReconcileACs(dir, 14, "- [ ] File `x.md` exists\n")
	if res.AggregateStatus != AggAllSatisfied {
		t.Skipf("fixture did not reach all-satisfied (got %s); control not exercised", res.AggregateStatus)
	}
	if len(res.SuggestedRoute.FocusACs) != 0 {
		t.Errorf("focus_acs = %v, want empty — all-satisfied is the one state that focuses nothing",
			res.SuggestedRoute.FocusACs)
	}
}

func TestWriteACReconcile(t *testing.T) {
	dir := t.TempDir()
	res := ReconcileACs(dir, 13, "- [ ] File `x.md` exists\n")
	out := filepath.Join(layouttest.PipelineDir(t, dir), "ac-reconcile-13.json")
	if err := WriteACReconcile(res, out); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	// The consuming skill reads these exact jq paths.
	for _, key := range []string{`"aggregate_status"`, `"suggested_route"`, `"focus_acs"`, `"schema_version": "1.0"`} {
		if !strings.Contains(string(data), key) {
			t.Errorf("report missing %s: %s", key, data)
		}
	}
}

func TestParseACs_IgnoresDetailsAndDuplicates(t *testing.T) {
	live := "- [ ] One\n- [ ] Two\n- [x] Three\n- [ ] Four\n"
	archive := "\n<details><summary>Original Issue (before refinement)</summary>\n\n- [ ] One\n- [ ] Two\n- [ ] Only archived\n</DETAILS>\n"
	got := parseACs(live + archive + "- [ ] One\n")
	if len(got) != 4 {
		t.Fatalf("got %d criteria, want 4: %+v", len(got), got)
	}
	for i, c := range got {
		if c.index != i || c.text == "Only archived" {
			t.Errorf("criterion %d = %+v", i, c)
		}
	}
	if ACFingerprint(live) != ACFingerprint(live+archive) {
		t.Error("fingerprint must ignore the archived block")
	}
}

func TestParseACs_Forms(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []string
	}{
		{"numbered dot", "## Acceptance Criteria\n\n1. first\n2. second\n", []string{"first", "second"}},
		{"numbered paren", "## Acceptance Criteria\n1) first\n2) second\n", []string{"first", "second"}},
		{"bold prefixed", "## Acceptance criteria\n1. **AC1:** does x\n2. **AC2:** does y\n",
			[]string{"**AC1:** does x", "**AC2:** does y"}},
		{"mixed in order", "## Acceptance Criteria\n- [ ] box one\n1. num one\n* [x] box two\n",
			[]string{"box one", "num one", "box two"}},
		{"numbered outside section ignored", "## Reproduction steps\n1. run it\n2. see it\n", nil},
		{"section ends at next heading", "## Acceptance Criteria\n1. in\n## Notes\n1. out\n", []string{"in"}},
		{"sub-heading section", "## Spec\n### Acceptance Criteria (v2)\n1. in\n#### detail\n2. still in\n## Next\n3. out\n",
			[]string{"in", "still in"}},
		{"inline details mention", "## Acceptance Criteria\n- [ ] keeps the `<details>` exclusion\n- [ ] later\n" +
			"\n<details>\n<summary>old</summary>\n\n- [ ] archived\n</details>\n",
			[]string{"keeps the `<details>` exclusion", "later"}},
		{"details line inside backtick fence", "## Acceptance Criteria\n- [ ] first\n```html\n<details>\n```\n" +
			"- [ ] after fence\n</details>\n- [ ] last\n",
			[]string{"first", "after fence", "last"}},
		{"details line inside tilde fence", "~~~\n<details>\n~~~\n- [ ] kept\n</details>\n", []string{"kept"}},
		{"archive after fence still dropped", "```\nx\n```\n<details>\n- [ ] archived\n</details>\n- [ ] live\n",
			[]string{"live"}},
		{"longer backtick fence holds a shorter one (#2727)", "## Acceptance Criteria\n- [ ] one\n````md\n```\n- [ ] phantom\n````\n- [ ] two\n- [ ] three\n",
			[]string{"one", "two", "three"}},
		{"tilde fence holds a backtick line (#2727)", "## Acceptance Criteria\n- [ ] one\n~~~\n```\n- [ ] phantom\n~~~\n- [ ] two\n- [ ] three\n",
			[]string{"one", "two", "three"}},
		{"closer with trailing text does not close (#2727)", "## Acceptance Criteria\n```\n```x\n- [ ] phantom\n```\n- [ ] real\n",
			[]string{"real"}},
		{"longer closer closes (#2727)", "## Acceptance Criteria\n```\n- [ ] phantom\n````\n- [ ] real\n",
			[]string{"real"}},
		{"archive after nested-fence block still dropped (#2727)", "````\n```\n````\n<details>\n- [ ] archived\n</details>\n- [ ] live\n",
			[]string{"live"}},
		{"unterminated details kept", "<details>\n- [ ] kept\n", []string{"kept"}},
		{"text after closing tag kept", "<details>\n- [ ] archived\n</details>\n- [ ] live\n", []string{"live"}},
		{"checkbox sub-bullets 2 spaces join (#2972)", "## Acceptance Criteria\n- [ ] one\n- [ ] two\n" +
			"- [ ] `scripts/test-check-md-links.sh` covers both cases:\n  - case a\n  - case b\n- [ ] four\n",
			[]string{"one", "two", "`scripts/test-check-md-links.sh` covers both cases: case a case b", "four"}},
		{"checkbox sub-bullets 4 spaces join (#2972)", "## Acceptance Criteria\n- [ ] one\n- [ ] two\n" +
			"- [ ] `scripts/test-check-md-links.sh` covers both cases:\n    - case a\n    - case b\n- [ ] four\n",
			[]string{"one", "two", "`scripts/test-check-md-links.sh` covers both cases: case a case b", "four"}},
		{"checkbox numbered sub-line joins", "## Acceptance Criteria\n- [ ] parent\n  1. step\n2. next\n",
			[]string{"parent step", "next"}},
		{"checkbox sub-bullet after blank joins", "## Acceptance Criteria\n- [ ] parent\n\n  - more\n",
			[]string{"parent more"}},
		{"checkbox sub-bullet outside section joins", "## Notes\n- [ ] parent\n  - more\n- plain\n",
			[]string{"parent more"}},
		{"indented checkbox stays own criterion", "## Acceptance Criteria\n- [ ] parent\n  - [ ] child\n    - deep\n",
			[]string{"parent", "child deep"}},
		{"numbered with box", "## Acceptance Criteria\n1. [x] done\n2. [ ] todo\n", []string{"done", "todo"}},
		{"fenced comment does not close section", "## Acceptance Criteria\n1. first:\n   ```sh\n   # run it\n   1. output line\n   - [ ] example box\n   ```\n2. second\n",
			[]string{"first:", "second"}},
		{"tilde fence skipped", "## Acceptance Criteria\n~~~\n1. phantom\n~~~\n1. real\n", []string{"real"}},
		{"nested numbered sub-step not a criterion", "## Acceptance Criteria\n1. Do X:\n    1. sub-step\n2. Do Y\n",
			[]string{"Do X:", "Do Y"}},
		// The sub-step sits at the parent's content column (#2684).
		{"3-space sub-step at the content column", "## Acceptance Criteria\n1. Do X:\n   1. sub\n   2. sub two\n2. Do Y\n",
			[]string{"Do X:", "Do Y"}},
		{"sub-step after a blank line", "## Acceptance Criteria\n1. Do X:\n\n   1. sub\n", []string{"Do X:"}},
		{"whitespace-only item opens no column", "## Acceptance Criteria\n1.  \n   1. real\n", []string{"real"}},
		{"sibling items", "## Acceptance Criteria\n1. a\n2. b\n", []string{"a", "b"}},
		{"4-column content keeps a 3-space item a sibling", "## Acceptance Criteria\n10. x\n   1. y\n", []string{"x", "y"}},
		{"2-space item below the column is a sibling", "## Acceptance Criteria\n1. a\n  2. b\n", []string{"a", "b"}},
		{"first item at 3 spaces counts", "## Acceptance Criteria\n   1. lone\n", []string{"lone"}},
		{"unindented line ends the item", "## Acceptance Criteria\n1. a\nNotes\n   1. b\n", []string{"a", "b"}},
		{"heading ends the item", "## Acceptance Criteria\n1. a\n### More\n   1. b\n", []string{"a", "b"}},
		// #2906: wider section names, plain bullets, wrapped continuation lines.
		{"verification numbered", "## Verification\n\n1. one\n2. two\n", []string{"one", "two"}},
		{"done when bulleted", "## Done when\n- first\n* second\n+ third\n", []string{"first", "second", "third"}},
		{"acceptance colon numbered", "### Acceptance:\n1. x\n2) y\n", []string{"x", "y"}},
		{"definition of done", "## Definition of Done\n- shipped\n", []string{"shipped"}},
		{"bullets in acceptance criteria", "## Acceptance Criteria\n- a\n  - sub\n- b\n", []string{"a", "b"}},
		{"post-merge verification notes is not a section", "## Post-merge verification notes\n1. no\n- no\n", nil},
		{"bullets outside section ignored", "## Summary\n- not\n- criteria\n", nil},
		{"wrapped line joins", "## Verification\n1. starts here and\n   ends here.\n2. next\n",
			[]string{"starts here and ends here.", "next"}},
		{"paragraph after blank line does not join", "## Verification\n1. a\n\n   later para\n2. b\n",
			[]string{"a", "b"}},
		{"sub-step continuation does not join", "## Acceptance Criteria\n1. Do X:\n   1. sub that\n      wraps\n2. Do Y\n",
			[]string{"Do X:", "Do Y"}},
		{"deep marker does not join", "## Acceptance Criteria\n1. Do X:\n    1. sub\n2. Do Y\n",
			[]string{"Do X:", "Do Y"}},
		{"unindented line does not join", "## Verification\n1. a\nNotes here\n", []string{"a"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseACs(tc.body)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d criteria %+v, want %v", len(got), got, tc.want)
			}
			for i, ac := range got {
				if ac.text != tc.want[i] || ac.index != i {
					t.Errorf("ac[%d] = %+v, want text %q", i, ac, tc.want[i])
				}
			}
		})
	}
	if got := parseACs("## Acceptance Criteria\n1. [x] done\n2. plain\n"); got[0].state != "checked" || got[1].state != "unchecked" {
		t.Errorf("states = %+v", got)
	}
}

func TestParseACs_Issue2665Body(t *testing.T) {
	body := "## Problem\n\nSomething.\n\n## Acceptance Criteria\n\n" +
		"1. **AC1:** pr-create verifies diff-checkable criteria against the branch diff.\n" +
		"2. **AC2:** a criterion naming a file the diff adds is verified.\n" +
		"3. **AC3:** a criterion naming a symbol the diff adds is verified.\n" +
		"4. **AC4:** runtime criteria stay not verifiable.\n" +
		"5. **AC5:** CHANGELOG entry under Unreleased.\n\n## Notes\n\n1. not a criterion\n"
	if got := parseACs(body); len(got) != 5 {
		t.Fatalf("got %d criteria, want 5: %+v", len(got), got)
	}
}

// TestParseACs_Issue2672Body is the #2679 regression: #2672's body, whose
// AC2 mentions `<details>` inline above an archived block, parses into six
// whole criteria.
func TestParseACs_Issue2672Body(t *testing.T) {
	raw, err := os.ReadFile("testdata/issue-2672-body.md")
	if err != nil {
		t.Fatal(err)
	}
	got := parseACs(string(raw))
	if len(got) != 6 {
		t.Fatalf("got %d criteria, want 6: %+v", len(got), got)
	}
	if want := "including the `<details>` exclusion and de-duplication."; !strings.HasSuffix(got[1].text, want) {
		t.Errorf("AC2 = %q, want suffix %q", got[1].text, want)
	}
}

func TestParseACs_NestedDetails(t *testing.T) {
	live := "- [ ] One\n"
	nested := "<details>\n- [ ] Outer\n<details open>\n- [ ] Inner\n</details>\n- [ ] After inner\n</details>\n- [ ] Two\n"
	if got := parseACs(live + nested); len(got) != 2 || got[1].text != "Two" {
		t.Errorf("nested: got %+v, want One and Two", got)
	}
	if got := parseACs("</details>\n" + live); len(got) != 1 {
		t.Errorf("stray close: got %+v, want One", got)
	}
}

// TestParseACs_G1Fixture is the #2906 regression: the clean-install G1
// fixture states its criteria under `## Verification` as a numbered list
// whose first item wraps. Read from the repository file so fixture drift
// breaks this test.
func TestParseACs_G1Fixture(t *testing.T) {
	raw, err := os.ReadFile("../../tests/clean-install/issue.md")
	if err != nil {
		t.Fatal(err)
	}
	got := parseACs(string(raw))
	if len(got) != 3 {
		t.Fatalf("got %d criteria, want 3: %+v", len(got), got)
	}
	if want := "the `TypeError` and the `RangeError`."; !strings.HasSuffix(got[0].text, want) {
		t.Errorf("criterion 1 = %q, want suffix %q", got[0].text, want)
	}
	if !strings.HasPrefix(got[1].text, "`npm test` passes") || !strings.HasPrefix(got[2].text, "`README.md` lists") {
		t.Errorf("criteria 2-3 = %q, %q", got[1].text, got[2].text)
	}
}

// TestParseACs_ParityFixture shares its body with the SDK parser's parity
// test: a fence, nested <details>, a 4-space sub-step and a duplicate.
func TestParseACs_ParityFixture(t *testing.T) {
	got := parseACs("## Acceptance Criteria\n1. first\n   ```sh\n   # comment\n   1. output\n   ```\n    1. sub-step\n<details>\n- [ ] outer\n<details>\n- [ ] inner\n</details>\n- [ ] after inner\n</details>\n2. second\n- [ ]  first\n## Verification\n- third that\n  wraps\n## Acceptance Criteria\n- [ ] box covers both cases:\n  - case a\n  - case b\n- [ ] last\n- [ ] wrapped box\n  continues here\n")
	if len(got) != 6 || got[0].text != "first" || got[1].text != "second" || got[1].index != 1 ||
		got[2].text != "third that wraps" || got[3].text != "box covers both cases: case a case b" ||
		got[4].text != "last" || got[5].text != "wrapped box continues here" {
		t.Errorf("got %+v, want first, second, third that wraps, box covers both cases: case a case b, last, wrapped box continues here", got)
	}
}

// issue3114Criterion is the criterion from PR 3244 that the file-exists rule
// used to mis-select: "present" is about node_modules, a different clause
// from the script name (#3269 part A).
const issue3114Criterion = "When `node_modules` is missing at the repository root, " +
	"`clean-install-e2e.sh` runs `npm ci` as a named step before it packages. " +
	"When it is present, the script does not reinstall. If `npm ci` fails, " +
	"the script stops with a named error and npm's output."

func TestFileExistsRule_ClauseScoped(t *testing.T) {
	rule := fileExistsRule()
	if got := rule.applies(issue3114Criterion); got != nil {
		t.Errorf("quoted #3114 criterion selected file-exists: %v", got)
	}
	for text, want := range map[string]string{
		"`scripts/x.sh` exists":          "scripts/x.sh",
		"adds a new file `docs/y.md`":    "docs/y.md",
		"New file `docs/FOO.md` exists.": "docs/FOO.md",
	} {
		got := rule.applies(text)
		if got == nil || got["path"] != want {
			t.Errorf("applies(%q) = %v, want path %q", text, got, want)
		}
	}
}

func TestFileExistsRule_BareBasenameFoundUnderScripts(t *testing.T) {
	dir := t.TempDir()
	writeTreeFile(t, dir, "scripts/clean-install-e2e.sh", "#!/bin/sh\n")
	writeTreeFile(t, dir, "node_modules/x/clean-install-e2e.sh", "excluded\n")
	cls, _, ev := fileExistsRule().evaluate(dir, map[string]string{"path": "clean-install-e2e.sh"})
	if cls != ACSatisfied || len(ev) != 1 || ev[0] != "scripts/clean-install-e2e.sh" {
		t.Errorf("got %s %v, want satisfied [scripts/clean-install-e2e.sh]", cls, ev)
	}
}

func TestFileExistsRule_BareBasenameAmbiguousOrMissing(t *testing.T) {
	dir := t.TempDir()
	writeTreeFile(t, dir, "scripts/run.sh", "a\n")
	writeTreeFile(t, dir, "tools/run.sh", "b\n")
	if cls, _, _ := fileExistsRule().evaluate(dir, map[string]string{"path": "run.sh"}); cls != ACUndetectable {
		t.Errorf("two matches: got %s, want undetectable", cls)
	}
	if cls, _, _ := fileExistsRule().evaluate(dir, map[string]string{"path": "absent.sh"}); cls != ACUndetectable {
		t.Errorf("no match: got %s, want undetectable", cls)
	}
}

func TestFileExistsRule_ExactMissingPathUnsatisfied(t *testing.T) {
	dir := t.TempDir()
	writeTreeFile(t, dir, "other/x.sh", "a\n")
	if cls, _, _ := fileExistsRule().evaluate(dir, map[string]string{"path": "dir/x.sh"}); cls != ACUnsatisfied {
		t.Errorf("got %s, want unsatisfied", cls)
	}
}

// #3297: a wrapped checkbox's prose continuation joins the criterion, so the
// criteria pr-create resolves (ACTexts) are whole; a blank line, an
// unindented line or a list item ends it.
func TestParseACs_WrappedCheckboxProse(t *testing.T) {
	body := "## Acceptance Criteria\n- [ ] first line\n  second line\n  third line.\n- [ ] two\n\n  not joined\n- [ ] three\nnot indented\n"
	got := ACTexts(body)
	want := []string{"first line second line third line.", "two", "three"}
	if len(got) != len(want) {
		t.Fatalf("ACTexts = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("ACTexts[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if ACFingerprint(body) == ACFingerprint("## Acceptance Criteria\n- [ ] first line\n- [ ] two\n- [ ] three\n") {
		t.Error("fingerprint ignores the wrapped continuation")
	}
}

// Regression (#3385): a removal criterion is met by absence, so the presence
// grep must not classify it unsatisfied.
func TestReconcileACs_GrepForSymbol_RemovalNotInverted(t *testing.T) {
	dir := t.TempDir()
	writeTreeFile(t, dir, "main.go", "package main\n\nfunc Bar() {}\n")
	body := "- [ ] `function Foo` is removed and no longer defined\n" +
		"- [ ] `function Bar` is removed and no longer defined\n"
	res := ReconcileACs(dir, 14, body)
	for i, ac := range res.AcceptanceCriteria {
		if ac.Classification == ACUnsatisfied || ac.Classification == ACSatisfied {
			t.Errorf("removal criterion %d = %s, want neither satisfied nor unsatisfied (%+v)", i, ac.Classification, ac)
		}
	}
}

// Regression (#3385 Part 3): additive criteria naming a removal-ish symbol keep
// the presence grep; a removal criterion over a still-present symbol is never
// satisfied by it.
func TestReconcileACs_GrepForSymbol_RemovalScope(t *testing.T) {
	dir := t.TempDir()
	writeTreeFile(t, dir, "main.go", "package main\n\nfunc Foo() {}\n")
	body := "- [ ] function `RemoveStale` is added\n" +
		"- [ ] function `dropExpired` that drops expired rows is defined\n" +
		"- [ ] `function Foo` is removed and no longer defined\n"
	res := ReconcileACs(dir, 14, body)
	if len(res.AcceptanceCriteria) != 3 {
		t.Fatalf("got %d criteria", len(res.AcceptanceCriteria))
	}
	for i := 0; i < 2; i++ {
		if got := res.AcceptanceCriteria[i].Classification; got != ACUnsatisfied {
			t.Errorf("additive criterion %d = %s, want unsatisfied", i, got)
		}
	}
	if got := res.AcceptanceCriteria[2].Classification; got == ACSatisfied {
		t.Errorf("removal of a present symbol classified satisfied")
	}
}

func TestACAsksRemoval(t *testing.T) {
	for text, want := range map[string]bool{
		"`TestCheckParity_*` is removed.":                true,
		"The `TestCheckParity_*` tests are removed.":     true,
		"Delete `TestFoo`.":                              true,
		"`Bar` removed":                                  true,
		"`Bar` no longer exists":                         true,
		"`function Foo` is added and `Bar` removed":      true,
		"function `RemoveStale` is added":                false,
		"a helper that drops expired rows is defined":    false,
		"`TestSkip` checks deleted rows are skipped":     false,
		"`TestX` covers the case where `Y` is removed":   false,
		"`TestPasses` is removed":                        true,
		"no `execSync` call remains in `a.go`":           true,
		"`A` runs; no `execSync` call remains":           true,
		"no `X` was added":                               false,
		"no `execSync` remains in that file":             true,
		"No `execSync` or `exec` call remains in `a.ts`": true,
		"No change to `Y`: `X` remains exported":         false,
		"no `X` changes, `Y` remains exported":           false,
		"no `--force` flag is added, so `X` stays":       false,
		"no `--force` flag is added and `X` stays":       false,
		"Ensure no `X` remains":                          true,
		"Verify that no `X` call remains":                true,
		"`A` runs so that no `X` remains":                true,
		"no `X` call or wrapper remains in `a.ts`":       true,
		"`TestX` verifies `Y` is removed":                false,
		"no `X` call or `Y` remains":                     false,
	} {
		if got := ACAsksRemoval(text); got != want {
			t.Errorf("ACAsksRemoval(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestACRemovalSpans(t *testing.T) {
	for text, want := range map[string][]string{
		"Add `TestNew` and remove `TestOld`":                                {"TestOld"},
		"Add `newFn` and remove `oldOne`":                                   {"oldOne"},
		"`TestOld` is removed":                                              {"TestOld"},
		"`TestNew` stays and `TestOld` is deleted":                          {"TestOld"},
		"function `RemoveStale` is added":                                   nil,
		"`A` runs; no `execSync` call with a `gh` string remains in `a.go`": {"execSync"},
		"Ensure no `X` remains":                                             {"X"},
		"Verify that no `X` call remains":                                   {"X"},
		"`A` runs so that no `X` remains":                                   {"X"},
		"no `X` call or wrapper remains in `a.ts`":                          {"X"},
		// #4264: every span in the removal verb's list.
		"`A` and `B` are removed":       {"A", "B"},
		"Remove `B` and `A`":            {"B", "A"},
		"`A`, `B` and `C` are deleted":  {"A", "B", "C"},
		"`A`, `B`, and `C` are deleted": {"A", "B", "C"},
		"Remove `B` and add `A`":        {"B"},
		"`X` is removed from `a.go`":    {"X"},
		"Remove `X` from `a.go`":        {"X"},
	} {
		if got := ACRemovalSpans(text); !slices.Equal(got, want) {
			t.Errorf("ACRemovalSpans(%q) = %q, want %q", text, got, want)
		}
	}
	if !ACAsksAddition("Add `TestNew` and remove `TestOld`") || ACAsksAddition("Remove `TestOld`") {
		t.Error("ACAsksAddition misjudged a mixed or a pure removal clause")
	}
}

// #4264: a copula before "no longer" still marks a removal.
func TestACAsksRemoval_NoLongerCopula(t *testing.T) {
	for _, text := range []string{
		"`X` no longer exists",
		"`X` is no longer defined",
		"`X` are no longer present",
		"`X` was no longer present",
		"`X` were no longer defined",
		"`X` has been no longer present",
		"`X` have been no longer defined",
	} {
		if !ACAsksRemoval(text) || !slices.Equal(ACRemovalSpans(text), []string{"X"}) {
			t.Errorf("%q: ACAsksRemoval=%v spans=%q, want true [X]", text, ACAsksRemoval(text), ACRemovalSpans(text))
		}
	}
	if ACAsksRemoval("`TestX` verifies `Y` is no longer defined") {
		t.Error("a test covering the removal was read as a removal")
	}
}

func TestACAsksPreservation(t *testing.T) {
	for text, want := range map[string]bool{
		"`DiffSecretsExcludePattern` keeps its current value, so the pinned test in `internal/scan/diffscan_test.go` still passes unchanged": true,
		"Keep `X` and add `Y`":                     true,
		"`X` remains exported":                     true,
		"`X` stays at its default":                 true,
		"`TestPinned` still passes":                true,
		"`docs/A.md` is unchanged":                 true,
		"`X` is not modified":                      true,
		"The change does not change `X`":           true,
		"`X` is removed":                           false,
		"`F` no longer contains `X`":               false,
		"`X` remains absent from `a.go`":           false,
		"Add `X` to `a.go`":                        false,
		"function `KeepAlive` is added":            false,
		"the value stays the same":                 false,
		"`TestNew` stays and `TestOld` is deleted": false,
		// #4004: a negated subject asks for absence, not preservation.
		"no `execSync` call with an interpolated `gh` command string remains in that file":                                                                                         false,
		"`RecommendationTracker.ts` runs `gh issue view` with `execFileSync` and an argv array; no `execSync` call with an interpolated `gh` command string remains in that file.": false,
		"nothing named `X` stays in `a.go`":                   false,
		"none of the `X` callers remain":                      false,
		"`X` remains unchanged":                               true,
		"`X` remains, and no test changes":                    true,
		"the no-op path `X` stays":                            true,
		"no new flags are added and `X` stays at its default": true,
		"with no edits `X` remains exported":                  true,
		"No change to `Y`: `X` remains exported":              true,
		"No change to `Y` - `X` remains exported":             true,
		"`A` remains exported and no `B` call remains":        true,
		"no `execSync` remains in that file":                  false,
		"No `execSync` or `exec` call remains in `a.ts`":      false,
		"Ensure no `X` remains":                               false,
		"Verify that no `X` call remains":                     false,
		"`A` runs so that no `X` remains":                     false,
		"no `X` call or wrapper remains in `a.ts`":            false,
	} {
		if got := ACAsksPreservation(text); got != want {
			t.Errorf("ACAsksPreservation(%q) = %v, want %v", text, got, want)
		}
	}
}

// A preservation criterion is never routed to the removal reading (#3423):
// its span is kept, so absence would answer it inverted.
func TestACPreservationNotRemoval(t *testing.T) {
	text := "`DiffSecretsExcludePattern` keeps its current value"
	if ACAsksRemoval(text) || ACRemovalSpans(text) != nil {
		t.Fatalf("preservation criterion %q read as a removal", text)
	}
	if got := ACPreservationVerbs("Keep `X` and add `Y`, so `Z` still passes"); len(got) != 2 || got[0][0] != 0 {
		t.Errorf("ACPreservationVerbs = %v, want two verbs, the first at 0", got)
	}
}

// #4004: only the negated clause's verb is dropped; the other clause's stays.
func TestACPreservationVerbsDropsNegatedClause(t *testing.T) {
	text := "`A` remains exported and no `B` call remains"
	got := ACPreservationVerbs(text)
	if len(got) != 1 || got[0][0] != strings.Index(text, "remains") {
		t.Errorf("ACPreservationVerbs(%q) = %v, want only the first remains", text, got)
	}
}

// TestParseACs_Issue4256LeadIn: plain and numbered bullets after a prose
// lead-in ending in `:` are reference material, not criteria (#4256, #3947).
// The SDK test reads a byte-identical fixture and expects the same texts.
func TestParseACs_Issue4256LeadIn(t *testing.T) {
	raw, err := os.ReadFile("testdata/issue-4256-body.md")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"First checkbox criterion", "Second checkbox criterion", "Plain bullet criterion",
		"Box after lead-in", "Part B plain bullet",
	}
	assertACTexts(t, parseACs(string(raw)), want)
}

func TestParseACs_LeadInCases(t *testing.T) {
	cases := []struct {
		name, body string
		want       []string
	}{
		{"intro before first criterion", "## Acceptance Criteria\n\nThe change must:\n\n1. alpha\n2. beta\n",
			[]string{"alpha", "beta"}},
		{"lead-in without blank line", "## Acceptance Criteria\n\n- [ ] A\nFiles:\n- `a.go`\n",
			[]string{"A"}},
		{"bullets under heading", "## Acceptance Criteria\n- alpha\n- beta\n",
			[]string{"alpha", "beta"}},
		{"non-colon prose", "## Acceptance Criteria\n\n- alpha\n\nSome prose.\n\n- beta\n",
			[]string{"alpha", "beta"}},
		{"html line", "## Acceptance Criteria\n\n- alpha\n\n<b>Files:\n\n- beta\n",
			[]string{"alpha", "beta"}},
		{"table row", "## Acceptance Criteria\n\n- alpha\n\n| key | value:\n\n- beta\n",
			[]string{"alpha", "beta"}},
		{"numbered sub-item under lead-in", "## Acceptance Criteria\n1. a\nNotes:\n   1. b\n",
			[]string{"a"}},
		{"heading reset", "## Acceptance Criteria\n\n- alpha\n\nFiles:\n\n- `x`\n\n## Acceptance Criteria 2\n\n- beta\n",
			[]string{"alpha", "beta"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { assertACTexts(t, parseACs(c.body), c.want) })
	}
}

func assertACTexts(t *testing.T, got []acCriterion, want []string) {
	t.Helper()
	texts := make([]string, len(got))
	for i, c := range got {
		texts[i] = c.text
	}
	if strings.Join(texts, "\n") != strings.Join(want, "\n") {
		t.Errorf("got %q, want %q", texts, want)
	}
}

// issue4265Cases is testdata/issue-4265-cases.json, which the SDK tests read
// too, so both languages assert the same rows.
type issue4265Cases struct {
	FileRule []struct {
		Text string  `json:"text"`
		Path *string `json:"path"` // nil = the file rule does not apply
	} `json:"file_rule"`
	LeadIn []struct {
		Name string   `json:"name"`
		Body string   `json:"body"`
		Want []string `json:"want"`
	} `json:"lead_in"`
}

func loadIssue4265Cases(t *testing.T) issue4265Cases {
	t.Helper()
	raw, err := os.ReadFile("testdata/issue-4265-cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases issue4265Cases
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases.FileRule) == 0 || len(cases.LeadIn) == 0 {
		t.Fatal("issue-4265-cases.json holds no rows")
	}
	return cases
}

// TestReconcileACs_Issue4265FileRule runs each row through the whole rule
// registry with the named files present, then absent.
func TestReconcileACs_Issue4265FileRule(t *testing.T) {
	present, absent := t.TempDir(), t.TempDir()
	writeTreeFile(t, present, "scripts/p.sh", "x")
	writeTreeFile(t, present, "docs/q.md", "x")
	for _, c := range loadIssue4265Cases(t).FileRule {
		t.Run(c.Text, func(t *testing.T) {
			for dir, want := range map[string]string{present: ACSatisfied, absent: ACUnsatisfied} {
				res := ReconcileACs(dir, 4265, "- [ ] "+c.Text+"\n")
				if len(res.AcceptanceCriteria) != 1 {
					t.Fatalf("got %d criteria, want 1", len(res.AcceptanceCriteria))
				}
				got := res.AcceptanceCriteria[0]
				if c.Path == nil {
					if got.RuleApplied != nil || got.Classification != ACUndetectable {
						t.Errorf("got %+v, want no rule applied", got)
					}
					continue
				}
				if got.RuleApplied == nil || *got.RuleApplied != "file-exists" ||
					got.Classification != want || !strings.HasSuffix(got.Reason, ": "+*c.Path) {
					t.Errorf("got %+v, want %s by file-exists for %s", got, want, *c.Path)
				}
			}
		})
	}
}

func TestParseACs_Issue4265LeadIn(t *testing.T) {
	for _, c := range loadIssue4265Cases(t).LeadIn {
		t.Run(c.Name, func(t *testing.T) {
			got := parseACs(c.Body)
			assertACTexts(t, got, c.Want)
			for i, ac := range got {
				if ac.index != i {
					t.Errorf("criterion %d has index %d", i, ac.index)
				}
			}
		})
	}
}
