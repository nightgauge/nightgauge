package stages

import (
	"strings"
	"testing"
)

// #4213's AC 2 and AC 5, verbatim. PRs #4216 and #4217 added passing test
// arms naming `source` and `requests_by_class` to scripts/test-vt-scan.sh, and
// pr-create listed both unmet from the changed test lines (#4219).
const (
	ac4219Source = "`source` stays `reanalysed` or `reanalysed-after-ml`; `lookup_analysis_date` and " +
		"`first_sight` are unchanged. A report is judged only when its `last_analysis_date` is strictly " +
		"later than the lookup's and inside today's `reanalysis_window`."
	ac4219Keys = "Each upload is counted as `upload` counts today, against `VT_MAX_REQUESTS`; " +
		"`requests_by_class` keeps its keys; the quota estimate still bounds the run."
)

const src4219 = `#!/bin/sh
# vt scan
source="reanalysed"
[ "$x" ] && source="reanalysed-after-ml"
lookup_analysis_date="$d"
first_sight="$f"
last_analysis_date="$l"
reanalysis_window=7
requests_by_class='{"upload":0}'
VT_MAX_REQUESTS=500
upload() { :; }
`

const test4219Base = "#!/bin/sh\n# arms\nassert_eq ok ok\n"

// repo4219 commits src/vt.sh and scripts/test-vt-scan.sh on main, then applies
// edit on the branch.
func repo4219(t *testing.T, edit func(dir string)) *ACDiff {
	t.Helper()
	dir := changelogRepo(t)
	writeFile(t, dir, "src/vt.sh", src4219)
	writeFile(t, dir, "scripts/test-vt-scan.sh", test4219Base)
	gitOut(t, dir, "add", "-A")
	gitOut(t, dir, "commit", "-qm", "fixture")
	gitOut(t, dir, "branch", "-f", "main", "HEAD")
	edit(dir)
	return collect(t, dir)
}

// addTestArms adds test lines naming both kept spans, as #4216/#4217 did.
func addTestArms(t *testing.T) func(string) {
	return func(dir string) {
		writeFile(t, dir, "scripts/test-vt-scan.sh", test4219Base+
			"assert_eq \"$(jq -r .source out)\" reanalysed\n"+
			"assert_eq \"$(jq -r '.requests_by_class|keys' out)\" '[\"upload\"]'\n")
	}
}

var passed4219 = ACTestState{Passed: true, Source: "feature-validate unit tests"}

func TestAC4219TestFileAdditionsMeetPreservation(t *testing.T) {
	d := repo4219(t, addTestArms(t))
	check := d.Checker(passed4219)
	for _, ac := range []string{ac4219Source, ac4219Keys} {
		got, ok := check(ac, nil)
		if !ok || got.Status != ACMet || !strings.Contains(got.Evidence, "test-file lines changed under passing tests") {
			t.Errorf("diff checker on %q = %+v (ok=%v), want met naming the test-file exemption", ac[:20], got, ok)
		}
	}
	criteria := []string{ac4219Source, ac4219Keys}
	validate := []ACVerdict{
		{Index: 0, Text: ac4219Source, Status: ACMet, Source: ACSourceValidate},
		{Index: 1, Text: ac4219Keys, Status: ACMet, Source: ACSourceValidate},
	}
	got := ResolveACVerdicts(criteria, validate, nil, check)
	for _, v := range got {
		if v.Status != ACMet {
			t.Fatalf("resolved = %+v, want every criterion met", got)
		}
	}
	snap := PRCreateSnapshot{IssueNumber: 4213, ACVerdicts: got}
	if kw := closingKeyword(snap); kw != "Closes" {
		t.Fatalf("closingKeyword = %q, want Closes", kw)
	}
	// The merged-diff judge has no test state and stays strict.
	if met, why := acJudgeOnMerge(parseACClause("`source` stays `reanalysed`"), d); met {
		t.Errorf("acJudgeOnMerge judged the test-file diff met: %s", why)
	}
}

// seedArms commits lines on main before the branch edit.
func seedArms(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for p, body := range files {
		writeFile(t, dir, p, body)
	}
	gitOut(t, dir, "add", "-A")
	gitOut(t, dir, "commit", "-qm", "arm")
	gitOut(t, dir, "branch", "-f", "main", "HEAD")
}

const arm4219 = "assert_eq \"$(jq -r .source out)\" reanalysed\n"

func TestAC4219StrictArms(t *testing.T) {
	cases := []struct {
		name  string
		tests ACTestState
		edit  func(t *testing.T) func(string)
		want  string
		ev    string
	}{
		{"test additions without passing tests stay unmet", ACTestState{}, addTestArms, ACUnmet, "test-vt-scan.sh"},
		{"a non-test line naming the span is unmet", passed4219, func(t *testing.T) func(string) {
			return func(dir string) {
				writeFile(t, dir, "src/vt.sh", strings.Replace(src4219, `source="reanalysed"`, `source="fresh"`, 1))
			}
		}, ACUnmet, "src/vt.sh"},
		{"a dropped test line naming the span is unmet", passed4219, func(t *testing.T) func(string) {
			return func(dir string) {
				seedArms(t, dir, map[string]string{"scripts/test-vt-scan.sh": test4219Base + arm4219})
				writeFile(t, dir, "scripts/test-vt-scan.sh", test4219Base)
			}
		}, ACUnmet, "removes a line containing `source`"},
		{"dropping two test lines and re-adding one is unmet", passed4219, func(t *testing.T) func(string) {
			return func(dir string) {
				seedArms(t, dir, map[string]string{"scripts/test-vt-scan.sh": test4219Base + arm4219 + "check .source x\n"})
				writeFile(t, dir, "scripts/test-vt-scan.sh", test4219Base+"check .source y\n")
			}
		}, ACUnmet, "removes a line containing `source`"},
		{"a test line moved to another test file is unmet", passed4219, func(t *testing.T) func(string) {
			return func(dir string) {
				seedArms(t, dir, map[string]string{"scripts/test-vt-scan.sh": test4219Base + arm4219})
				writeFile(t, dir, "scripts/test-vt-scan.sh", test4219Base)
				writeFile(t, dir, "scripts/test-vt-more.sh", arm4219)
			}
		}, ACUnmet, "removes a line containing `source` from `scripts/test-vt-scan.sh`"},
		{"a rewritten test line naming the span is met", passed4219, func(t *testing.T) func(string) {
			return func(dir string) {
				seedArms(t, dir, map[string]string{"scripts/test-vt-scan.sh": test4219Base + arm4219})
				writeFile(t, dir, "scripts/test-vt-scan.sh", test4219Base+"assert_eq \"$(jq -r .source out2)\" reanalysed\n")
			}
		}, ACMet, "test-file lines changed under passing tests"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := repo4219(t, c.edit(t))
			r := acPreserved(parseACClause("`source` stays `reanalysed`"), d, c.tests)
			if !r.ok || r.status != c.want || !strings.Contains(r.evidence, c.ev) {
				t.Fatalf("acPreserved = %+v, want %s naming %q", r, c.want, c.ev)
			}
		})
	}
}

func TestAC4219TestFilePrefix(t *testing.T) {
	for p, want := range map[string]bool{
		"scripts/test-vt-scan.sh": true,
		"scripts/test_vt.py":      true,
		"scripts/attest.sh":       false,
		"scripts/testing.sh":      false,
		"docs/test-plan.md":       false,
	} {
		if got := acIsTestFile(p); got != want {
			t.Errorf("acIsTestFile(%q) = %v, want %v", p, got, want)
		}
	}
}
