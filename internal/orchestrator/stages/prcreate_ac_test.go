package stages

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/deliverable"
	"github.com/nightgauge/nightgauge/internal/hooks"
	"github.com/nightgauge/nightgauge/internal/preflight"
)

func TestResolveACVerdicts(t *testing.T) {
	criteria := []string{"first", "second", "third"}
	det := func(classes ...string) *preflight.ACReconcileResult {
		r := &preflight.ACReconcileResult{}
		for i, c := range classes {
			r.AcceptanceCriteria = append(r.AcceptanceCriteria, preflight.ReconciledCriterion{
				Index: i, Classification: c, Reason: "rule says " + c, Evidence: []string{},
			})
		}
		return r
	}
	cases := []struct {
		name     string
		criteria []string
		validate []ACVerdict
		det      *preflight.ACReconcileResult
		want     []string // status/source per criterion
	}{
		{
			name:     "an unmet from any source wins",
			criteria: criteria,
			validate: []ACVerdict{{Index: 0, Status: "met"}, {Index: 1, Status: "unmet"}, {Index: 2, Status: "met"}},
			det:      det(preflight.ACUnsatisfied, preflight.ACSatisfied, preflight.ACUndetectable),
			// Text-less verdicts match by index, so only their unmet counts (#2669).
			want: []string{"unmet/deterministic", "unmet/feature-validate", "not_verifiable/none"},
		},
		{
			name:     "validate only",
			criteria: criteria,
			validate: []ACVerdict{{Index: 0, Status: "met"}, {Index: 1, Status: "not_verifiable"}, {Index: 2, Status: "unmet"}},
			want:     []string{"not_verifiable/none", "not_verifiable/none", "unmet/feature-validate"},
		},
		{
			name:     "neither source",
			criteria: criteria,
			det:      det(preflight.ACUndetectable, preflight.ACPartial, preflight.ACUndetectable),
			want:     []string{"not_verifiable/none", "not_verifiable/none", "not_verifiable/none"},
		},
		{
			name:     "synonyms and unknown status",
			criteria: criteria,
			validate: []ACVerdict{{Index: 0, Status: "Satisfied"}, {Index: 1, Status: "unsatisfied"}, {Index: 2, Status: "maybe"}},
			want:     []string{"not_verifiable/none", "unmet/feature-validate", "not_verifiable/none"},
		},
		{
			name:     "zero criteria",
			validate: []ACVerdict{{Index: 0, Status: "met"}},
			want:     nil,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ResolveACVerdicts(c.criteria, c.validate, c.det, nil)
			var flat []string
			for i, v := range got {
				if v.Index != i || v.Text != c.criteria[i] {
					t.Errorf("verdict %d = index %d text %q", i, v.Index, v.Text)
				}
				flat = append(flat, v.Status+"/"+v.Source)
			}
			if !reflect.DeepEqual(flat, c.want) {
				t.Errorf("got %v, want %v", flat, c.want)
			}
		})
	}
}

// githubCloses is an oracle for GitHub's documented closing-keyword grammar:
// one of the nine keywords, an optional colon, then `#N`, `owner/repo#N` or an
// issue URL. It scans the text by hand instead of sharing forge's regular
// expression, so a form the matcher and the defanger both miss still fails
// the tests that assert against it. A Refs body it accepts would still close
// issue n at merge.
func githubCloses(body string, n int) bool {
	lower := strings.ToLower(body)
	num := strconv.Itoa(n)
	isWord := func(c byte) bool {
		return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z'
	}
	// endsRef reports whether rest begins with the issue number as a whole number.
	endsRef := func(rest string) bool {
		return strings.HasPrefix(rest, num) && (len(rest) == len(num) || !isWord(rest[len(num)]))
	}
	for _, kw := range []string{"close", "closes", "closed", "fix", "fixes", "fixed", "resolve", "resolves", "resolved"} {
		for i := 0; ; {
			j := strings.Index(lower[i:], kw)
			if j < 0 {
				break
			}
			start, end := i+j, i+j+len(kw)
			i = start + 1
			if (start > 0 && isWord(lower[start-1])) || (end < len(lower) && isWord(lower[end])) {
				continue
			}
			rest := strings.TrimLeft(lower[end:], " \t\r\n")
			rest = strings.TrimLeft(strings.TrimPrefix(rest, ":"), " \t\r\n")
			if strings.HasPrefix(rest, "http://") || strings.HasPrefix(rest, "https://") {
				// https://github.com/owner/repo/issues/N; GitHub acts on no other host.
				parts := strings.SplitN(rest[strings.Index(rest, "//")+2:], "/", 5)
				if len(parts) == 5 && parts[0] == "github.com" && parts[3] == "issues" && endsRef(parts[4]) {
					return true
				}
				continue
			}
			// #N, or owner/repo#N with no whitespace inside the reference.
			if hash := strings.IndexByte(rest, '#'); hash >= 0 &&
				!strings.ContainsAny(rest[:hash], " \t\n") &&
				(hash == 0 || strings.Count(rest[:hash], "/") == 1) && endsRef(rest[hash+1:]) {
				return true
			}
		}
	}
	return false
}

func TestGithubClosesOracle(t *testing.T) {
	for body, want := range map[string]bool{
		"Closes #42":    true,
		"fixes: o/r#42": true,
		"Resolved https://github.com/o/r/issues/42": true,
		"Refs #42":                              false,
		"Closes #420":                           false,
		"Closes https://github.com/o/r/pull/42": false,
		"disclosed #42":                         false,
	} {
		if got := githubCloses(body, 42); got != want {
			t.Errorf("githubCloses(%q) = %v, want %v", body, got, want)
		}
	}
}

// Regression fixture (#2595): an issue with three ACs and a diff that meets
// one must produce Refs, not Closes, and name the two that remain.
func TestRenderBody_PartialDeliveryRefsNotCloses(t *testing.T) {
	s := richSnap()
	s.NativeParent = 7
	s.ACVerdicts = ResolveACVerdicts(
		[]string{"Add the widget", "Document the widget", "Test the widget"},
		[]ACVerdict{
			{Index: 0, Text: "Add the widget", Status: "met", Evidence: "widget.go:12"},
			{Index: 1, Status: "unmet", Evidence: "no docs change"},
			{Index: 2, Status: "unmet"},
		}, nil, nil)
	body := RenderBody(s)

	if !strings.Contains(body, "Refs #42\n") {
		t.Errorf("partial delivery must say Refs #42:\n%s", body)
	}
	if githubCloses(body, 42) {
		t.Errorf("partial delivery body carries a closing keyword for #42:\n%s", body)
	}
	if !strings.Contains(body, "Part of #7\n") {
		t.Errorf("Part of the parent is unchanged:\n%s", body)
	}
	_, unmet, ok := strings.Cut(body, UnmetACHeading+"\n")
	if !ok {
		t.Fatalf("body has no unmet section:\n%s", body)
	}
	for _, want := range []string{"- Document the widget\n", "- Test the widget\n"} {
		if !strings.Contains(unmet, want) {
			t.Errorf("unmet section missing %q", want)
		}
	}
	if strings.Contains(unmet, "- Add the widget") {
		t.Error("the met criterion is listed as unmet")
	}
	if !strings.Contains(body, "- ✅ met: Add the widget (this PR — feature-validate: widget.go:12)\n") {
		t.Errorf("AC section missing the met line with evidence:\n%s", body)
	}
}

func TestRenderBody_AllMetCloses(t *testing.T) {
	s := richSnap()
	s.ACVerdicts = ResolveACVerdicts([]string{"a", "b"}, []ACVerdict{{Index: 0, Text: "a", Status: "met"}, {Index: 1, Text: "b", Status: "met"}}, nil, nil)
	body := RenderBody(s)
	if !strings.Contains(body, "Closes #42\n") || strings.Contains(body, UnmetACHeading) {
		t.Errorf("all-met body must close with no unmet section:\n%s", body)
	}
}

func TestIssueClosedBy(t *testing.T) {
	met := ACVerdict{Status: ACMet}
	nv := ACVerdict{Status: ACNotVerifiable}
	un := ACVerdict{Status: ACUnmet}
	for name, tc := range map[string]struct {
		in   []ACVerdict
		want bool
	}{
		"nil":                {nil, false},
		"all met":            {[]ACVerdict{met, met}, true},
		"all not verifiable": {[]ACVerdict{nv, nv}, false},
		"met and nv":         {[]ACVerdict{met, nv}, false},
		"any unmet":          {[]ACVerdict{met, un}, false},
	} {
		if got := IssueClosedBy(tc.in); got != tc.want {
			t.Errorf("%s: IssueClosedBy = %v, want %v", name, got, tc.want)
		}
	}
}

func TestNormalizeACStatus_NegativeSynonyms(t *testing.T) {
	for _, s := range []string{"not met", "Not-Met", "partial", "partially met", "partially_met", "partially-met", "missing"} {
		if got := NormalizeACStatus(s); got != ACUnmet {
			t.Errorf("NormalizeACStatus(%q) = %q, want unmet", s, got)
		}
	}
}

func TestResolveACVerdicts_NegativeEvidenceFolds(t *testing.T) {
	got := ResolveACVerdicts([]string{"a"}, []ACVerdict{{Index: 0, Status: "not_verifiable", Evidence: "criterion 1 is not met"}}, nil, nil)
	if got[0].Status != ACUnmet {
		t.Errorf("negative evidence must resolve unmet, got %q", got[0].Status)
	}
	// An explicit validate unmet still wins over a deterministic met (#2665).
	det := &preflight.ACReconcileResult{AcceptanceCriteria: []preflight.ReconciledCriterion{{Index: 0, Classification: preflight.ACSatisfied, Reason: "found"}}}
	got = ResolveACVerdicts([]string{"a"}, []ACVerdict{{Index: 0, Status: "unmet"}}, det, nil)
	if got[0].Status != ACUnmet || got[0].Source != ACSourceValidate {
		t.Errorf("explicit unmet must win over deterministic satisfied (#2665), got %+v", got[0])
	}
}

// openBullets mirrors hooks.UnmetCriteria: bullet lines under the heading.
func openBullets(body string) []string {
	i := strings.Index(body, UnmetACHeading)
	if i < 0 {
		return nil
	}
	sec := body[i+len(UnmetACHeading):]
	if j := strings.Index(sec, "\n## "); j >= 0 {
		sec = sec[:j]
	}
	var out []string
	for _, l := range strings.Split(sec, "\n") {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "- ") && !strings.HasPrefix(l, " ") {
			out = append(out, strings.TrimPrefix(t, "- "))
		}
	}
	return out
}

func TestRenderBody_NotVerifiableRefsAndListsOnce(t *testing.T) {
	s := richSnap()
	s.ACVerdicts = ResolveACVerdicts([]string{"alpha crit", "beta crit"}, nil, nil, nil)
	body := RenderBody(s)
	if !strings.Contains(body, "Refs #42\n") || BodyClosesIssue(body, "o/r", 42) {
		t.Errorf("all-not-verifiable must say Refs:\n%s", body)
	}
	if strings.Contains(body, "## Acceptance criteria") {
		t.Errorf("no met AC must render no met section:\n%s", body)
	}
	for _, c := range []string{"alpha crit", "beta crit"} {
		if n := strings.Count(body, c); n != 1 {
			t.Errorf("%q rendered %d times:\n%s", c, n, body)
		}
	}
	if got := openBullets(body); len(got) != 2 || got[0] != "alpha crit" || got[1] != "beta crit" {
		t.Errorf("open bullets = %q", got)
	}
}

func TestRenderBody_MixedRefsEachOnce(t *testing.T) {
	s := richSnap()
	s.ACVerdicts = ResolveACVerdicts([]string{"alpha crit", "beta crit"}, []ACVerdict{{Index: 0, Text: "alpha crit", Status: "met"}}, nil, nil)
	body := RenderBody(s)
	if !strings.Contains(body, "Refs #42\n") || !strings.Contains(body, "- ✅ met: alpha crit (this PR)\n") {
		t.Errorf("mixed body wrong:\n%s", body)
	}
	for _, c := range []string{"alpha crit", "beta crit"} {
		if n := strings.Count(body, c); n != 1 {
			t.Errorf("%q rendered %d times", c, n)
		}
	}
	if got := openBullets(body); len(got) != 1 || got[0] != "beta crit" {
		t.Errorf("open bullets = %q", got)
	}
}

func TestRenderBody_ZeroACsRefs(t *testing.T) {
	body := RenderBody(richSnap())
	if !strings.Contains(body, "Refs #42\n") || !strings.Contains(body, "no acceptance criteria were found") {
		t.Errorf("zero-AC body must say Refs:\n%s", body)
	}
}

func TestRenderBody_NoACsKeepsBytes(t *testing.T) {
	body := RenderBody(richSnap())
	if strings.Contains(body, "## Acceptance criteria") {
		t.Errorf("no ACs must render no AC section:\n%s", body)
	}
}

// AC 3 (#2595): "not run" and a pass count never appear together.
func TestUnitTestsLabel_NeverPairsNotRunWithCounts(t *testing.T) {
	cases := []struct {
		validatePassed bool
		passed, failed int
		want           string
	}{
		{false, 0, 0, "not run"},
		{true, 0, 0, "passed"},
		{true, 829, 0, "passed (829 passed, 0 failed)"},
		{false, 829, 0, "feature-dev reported 829 passed, 0 failed; not confirmed by feature-validate"},
		{true, 10, 2, "failed (10 passed, 2 failed)"},
		{false, 0, 3, "failed (0 passed, 3 failed)"},
	}
	for _, c := range cases {
		s := PRCreateSnapshot{UnitTestsPassed: c.validatePassed, TestsPassed: c.passed, TestsFailed: c.failed}
		got := unitTestsLabel(s)
		if got != c.want {
			t.Errorf("unitTestsLabel(%v,%d,%d) = %q, want %q", c.validatePassed, c.passed, c.failed, got, c.want)
		}
		if strings.Contains(got, "not run") && regexp.MustCompile(`\d`).MatchString(got) {
			t.Errorf("label pairs not run with a count: %q", got)
		}
	}
}

// The reader resolves verdicts from ac-reconcile + validate context and
// re-runs the deterministic rules on the branch tree.
func TestReadCreateContext_ResolvesACVerdicts(t *testing.T) {
	dir := initRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "present.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	write := func(name string, v any) {
		t.Helper()
		p := pipelineContextPath(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(v)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The fingerprint of the body the report was built from: the issue has
	// not changed since, so pr-create keeps the report's scope (#3228).
	fp := preflight.ACFingerprint(acCheckboxBody([]string{"File present.md exists", "File docs/missing.md exists", "The widget behaves"}))
	write("ac-reconcile-42.json", map[string]any{"acceptance_criteria": []map[string]any{
		{"index": 0, "text": "File present.md exists"},
		{"index": 1, "text": "File docs/missing.md exists"},
		{"index": 2, "text": "The widget behaves"},
	}, "ac_fingerprint": fp})
	write("validate-42.json", map[string]any{
		"validation_status": "passed",
		"acceptance_criteria_verdicts": []map[string]any{
			{"index": 0, "status": "unmet"},
			{"index": 1, "status": "met"},
			{"index": 2, "text": "The widget behaves", "status": "met", "evidence": "widget_test.go"},
		},
	})

	snap, err := defaultReadCreateContext(context.Background(), dir, 42)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, v := range snap.ACVerdicts {
		got = append(got, v.Status+"/"+v.Source)
	}
	want := []string{"unmet/feature-validate", "unmet/deterministic", "met/feature-validate"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("verdicts = %v, want %v", got, want)
	}
	if snap.ACFingerprint != fp {
		t.Errorf("ACFingerprint = %q, want the ac-reconcile value (#2623)", snap.ACFingerprint)
	}
}

// pr-{N}.json carries the fingerprint when one was recorded and omits the
// key otherwise, so the resume gate reads "absent" rather than "".
func TestWritePRContext_ACFingerprint(t *testing.T) {
	for _, fp := range []string{"sha256:abc", ""} {
		dir := initRepo(t)
		if err := defaultWritePRContext(dir, prContextPayload{IssueNumber: 5, PRNumber: 6, ACFingerprint: fp}); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(pipelineContextPath(dir, "pr-5.json"))
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		_ = json.Unmarshal(data, &doc)
		got, ok := doc["ac_fingerprint"]
		if fp == "" && ok {
			t.Errorf("empty fingerprint must be omitted, got %v", got)
		}
		if fp != "" && got != fp {
			t.Errorf("ac_fingerprint = %v, want %s", got, fp)
		}
	}
}

func TestResolveACVerdicts_DiffAndTextMatching(t *testing.T) {
	criteria := []string{"first crit", "second crit", "third crit"}
	diff := func(results map[string]ACCheck) ACDiffChecker {
		return func(text string, _ []string) (ACCheck, bool) {
			r, ok := results[text]
			return r, ok
		}
	}
	// A 1-based validate list that carries text lands on the right criterion.
	got := ResolveACVerdicts(criteria, []ACVerdict{
		{Index: 1, Text: "first  crit", Status: "unmet"},
		{Index: 2, Text: "second crit", Status: "met"},
		{Index: 3, Text: "third crit", Status: "met"},
	}, nil, nil)
	if got[0].Status != ACUnmet || got[1].Status != ACMet || got[2].Status != ACMet {
		t.Errorf("text matching: %+v", got)
	}

	got = ResolveACVerdicts(criteria,
		[]ACVerdict{{Index: 0, Status: "met"}, {Index: 1, Status: "not_verifiable"}},
		nil,
		diff(map[string]ACCheck{
			"first crit":  {Status: ACUnmet, Evidence: "`a.md` adds no line under ## X"},
			"second crit": {Status: ACMet, Evidence: "`a.md:3` adds 1 line(s)"},
			"third crit":  {Status: ACNotVerifiable, Step: "a physical device"},
		}))
	want := []string{"unmet/diff", "met/diff", "not_verifiable/diff"}
	for i, v := range got {
		if v.Status+"/"+v.Source != want[i] {
			t.Errorf("criterion %d = %s/%s, want %s", i, v.Status, v.Source, want[i])
		}
	}
	if got[2].Step != "a physical device" {
		t.Errorf("runtime step lost: %+v", got[2])
	}

	s := richSnap()
	s.ACVerdicts = got
	body := RenderBody(s)
	if !strings.Contains(body, "_❔ not verifiable — needs: a physical device_") {
		t.Errorf("not-verifiable row must name its step:\n%s", body)
	}
}

// End to end (#2665): the #2661 artifacts as they were written — a stored
// criteria list doubled by a pre-#2655 parser — still give five met rows,
// each once, and Closes #2661. The drifted validate verdicts that run wrote
// are now rejected (#2671); see TestReadCreateContext_RejectsMisplacedACVerdicts.
func TestReadCreateContext_Issue2661ClosesFromDiff(t *testing.T) {
	dir := changelogRepo(t)
	addBullet2656(t, dir)
	gitOut(t, dir, "commit", "-qam", "docs(#2661): add the #2656 fix")
	write := func(name string, v any) {
		t.Helper()
		p := pipelineContextPath(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(v)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var stored []map[string]any
	for i, ac := range append(append([]string{}, issue2661ACs...), issue2661ACs...) {
		stored = append(stored, map[string]any{"index": i, "text": ac})
	}
	write("ac-reconcile-2661.json", map[string]any{"acceptance_criteria": stored})
	write("issue-2661.json", map[string]any{"issue_number": 2661, "branch": "docs/2661-changelog", "base_branch": "main"})
	write("validate-2661.json", map[string]any{
		"validation_status": "passed",
	})

	snap, err := defaultReadCreateContext(context.Background(), dir, 2661)
	if err != nil {
		t.Fatal(err)
	}
	snap.IssueNumber = 2661
	if len(snap.ACVerdicts) != 5 {
		t.Fatalf("got %d verdicts, want 5: %+v", len(snap.ACVerdicts), snap.ACVerdicts)
	}
	for i, v := range snap.ACVerdicts {
		if v.Status != ACMet {
			t.Errorf("AC%d = %+v, want met", i+1, v)
		}
	}
	body := RenderBody(snap)
	if !strings.Contains(body, "Closes #2661\n") || strings.Contains(body, UnmetACHeading) {
		t.Errorf("all five met must close the issue:\n%s", body)
	}
	if n := strings.Count(body, "- ✅ met: "); n != 5 {
		t.Errorf("%d met rows, want 5:\n%s", n, body)
	}
	for _, ac := range issue2661ACs {
		if n := strings.Count(body, ac); n != 1 {
			t.Errorf("criterion rendered %d times: %q", n, ac)
		}
	}
}

// #2671: verdicts under the wrong key fail pr-create upstream instead of
// rendering every criterion not_verifiable; the correct shape still reads.
func TestReadCreateContext_RejectsMisplacedACVerdicts(t *testing.T) {
	cases := []struct {
		name    string
		body    map[string]any
		wantErr string
	}{
		{"wrong key", map[string]any{"acceptance_criteria": []map[string]any{
			{"index": 1, "verdict": "met"}, {"index": 2, "verdict": "met"}, {"index": 3, "verdict": "met"},
			{"index": 4, "verdict": "met"}, {"index": 5, "verdict": "met"},
		}}, "acceptance_criteria_verdicts"},
		{"verdict field", map[string]any{"acceptance_criteria_verdicts": []map[string]any{
			{"index": 0, "text": "x", "verdict": "met"},
		}}, "the field is status"},
		{"correct shape", map[string]any{"acceptance_criteria_verdicts": []map[string]any{
			{"index": 0, "text": "x", "status": "met", "evidence": "diff"},
		}}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := changelogRepo(t)
			p := pipelineContextPath(dir, "validate-7.json")
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			c.body["validation_status"] = "passed"
			data, _ := json.Marshal(c.body)
			if err := os.WriteFile(p, data, 0o644); err != nil {
				t.Fatal(err)
			}
			snap, err := defaultReadCreateContext(context.Background(), dir, 7)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("correct shape must read: %v", err)
				}
				if !snap.HasValidate {
					t.Fatal("validate context not read")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err = %v, want it to name %q", err, c.wantErr)
			}
		})
	}
}

// TestResolveACVerdicts_Issue2672Verdicts is the #2679 regression: #2678's
// six met verdicts close #2672 whether its criteria were stored whole or with
// AC2 truncated at the inline `<details>`. Verdict indices are 1-based so
// only text matching can place them.
func TestResolveACVerdicts_Issue2672Verdicts(t *testing.T) {
	whole := []string{
		"An issue body whose acceptance criteria are numbered items (`1. ...`, `1) ...`, `1. **AC1:** ...`) yields one criterion per item in `parseACs`.",
		"Checkbox bullets (`- [ ]`, `* [x]`) keep parsing exactly as before, including the `<details>` exclusion and de-duplication.",
		"A body with no checkboxes and no numbered items still yields zero criteria and `no-acs-detected`.",
		"Re-running `nightgauge preflight ac-reconcile` on the #2665 body reports detected criteria instead of `no-acs-detected`.",
		"Go unit tests cover numbered, parenthesised, bold-prefixed, and mixed-list bodies.",
		"The SDK mirror of the parser (`packages/nightgauge-sdk/src/preflight/`) accepts the same forms, or its divergence from the Go port is documented.",
	}
	var validate []ACVerdict
	for i, text := range whole {
		validate = append(validate, ACVerdict{Index: i + 1, Text: text, Status: "met", Evidence: "verified"})
	}
	// A re-formatted verdict text: no backticks, no trailing period.
	validate[2].Text = "A body with no checkboxes and no numbered items still yields zero criteria and no-acs-detected"
	truncated := append([]string(nil), whole...)
	truncated[1] = "Checkbox bullets (`- [ ]`, `* [x]`) keep parsing exactly as before, including the `"
	for name, criteria := range map[string][]string{"whole": whole, "truncated": truncated} {
		t.Run(name, func(t *testing.T) {
			s := richSnap()
			s.ACVerdicts = ResolveACVerdicts(criteria, validate, nil, nil)
			if open := OpenACs(s.ACVerdicts); open != nil {
				t.Fatalf("open criteria = %+v", open)
			}
			if !IssueClosedBy(s.ACVerdicts) {
				t.Fatal("IssueClosedBy = false")
			}
			if body := RenderBody(s); !strings.Contains(body, "Closes #42\n") || strings.Contains(body, UnmetACHeading) {
				t.Errorf("body must close with no unmet section:\n%s", body)
			}
		})
	}
}

// TestResolveACVerdicts_TextBeatsIndex guards the #2679 fallbacks: verdicts
// listed in swapped order still land on their own criteria.
func TestResolveACVerdicts_TextBeatsIndex(t *testing.T) {
	got := ResolveACVerdicts([]string{"alpha works", "beta works"}, []ACVerdict{
		{Index: 0, Text: "Beta works.", Status: "unmet"},
		{Index: 1, Text: "`alpha` works", Status: "met"},
	}, nil, nil)
	if got[0].Status != ACMet || got[1].Status != ACUnmet {
		t.Errorf("verdicts = %+v", got)
	}
}

func TestAcMatchKey(t *testing.T) {
	if a, b := acMatchKey("Uses **`Foo`**  _now_."), acMatchKey("uses foo now"); a != b {
		t.Errorf("%q != %q", a, b)
	}
}

// TestACTestState_UnconfirmedRunNeverPasses: feature-dev's own counts stand
// in for a test run only when feature-validate never ran and no built suite
// went unexecuted, so an unconfirmed run cannot close an issue (#2665).
func TestACTestState_UnconfirmedRunNeverPasses(t *testing.T) {
	idle := deliverable.Finding{Artifacts: []deliverable.TestArtifact{{}}}
	cases := []struct {
		name string
		snap PRCreateSnapshot
		want bool
	}{
		{"validate passed", PRCreateSnapshot{HasValidate: true, UnitTestsPassed: true, TestsPassed: 3}, true},
		{"dev counts, no validate", PRCreateSnapshot{TestsPassed: 3}, true},
		{"dev counts, validate did not confirm", PRCreateSnapshot{HasValidate: true, TestsPassed: 3}, false},
		{"dev counts, suite never executed", PRCreateSnapshot{TestsPassed: 3, UnverifiedDeliverable: idle}, false},
		{"dev failures", PRCreateSnapshot{TestsPassed: 3, TestsFailed: 1}, false},
		{"nothing recorded", PRCreateSnapshot{}, false},
	}
	for _, tc := range cases {
		if got := acTestState(tc.snap).Passed; got != tc.want {
			t.Errorf("%s: Passed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// #2669: an index-matched verdict may only hold a criterion open.
func TestResolveACVerdicts_IndexFallbackOnlyUnmet(t *testing.T) {
	criteria := []string{"first crit", "second crit"}
	got := ResolveACVerdicts(criteria, []ACVerdict{
		{Index: 0, Text: "first, reworded", Status: "unmet"},
		{Index: 1, Text: "second, reworded", Status: "met"},
	}, nil, nil)
	if got[0].Status != ACUnmet {
		t.Errorf("reworded unmet at index: %+v", got[0])
	}
	if got[1].Status != ACNotVerifiable {
		t.Errorf("reworded met at index: %+v, want not_verifiable", got[1])
	}
	got = ResolveACVerdicts(criteria, []ACVerdict{{Index: 0, Status: "met"}, {Index: 1, Status: "met"}}, nil, nil)
	if IssueClosedBy(got) {
		t.Errorf("index-only met closed the issue: %+v", got)
	}
}

// #2669: negative evidence is scoped to its criterion and never overturns a
// deterministic met.
func TestResolveACVerdicts_ScopedNegativeEvidence(t *testing.T) {
	criteria := []string{"first crit", "second crit", "third crit"}
	got := ResolveACVerdicts(criteria, []ACVerdict{
		{Text: "first crit", Status: "unknown", Evidence: "Done. AC3 is not met."},
		{Text: "second crit", Status: "unknown", Evidence: "This is not met yet."},
	}, nil, nil)
	if got[0].Status != ACNotVerifiable {
		t.Errorf("AC1 flipped by AC3's evidence: %+v", got[0])
	}
	if got[1].Status != ACUnmet {
		t.Errorf("AC2 own negative evidence: %+v", got[1])
	}
	got = ResolveACVerdicts(criteria, []ACVerdict{
		{Text: "first crit", Status: "unknown", Evidence: "AC1 and AC3 are not met."},
	}, nil, nil)
	if got[0].Status != ACUnmet {
		t.Errorf("AC1 named alongside AC3 must fold to unmet: %+v", got[0])
	}
	det := &preflight.ACReconcileResult{AcceptanceCriteria: []preflight.ReconciledCriterion{
		{Index: 1, Classification: preflight.ACSatisfied, Evidence: []string{"x.go"}},
	}}
	got = ResolveACVerdicts(criteria, []ACVerdict{{Text: "second crit", Status: "unknown", Evidence: "not met"}}, det, nil)
	if got[1].Status != ACMet {
		t.Errorf("deterministic met overturned: %+v", got[1])
	}
}

// #2670: a passed_unverified validate run still reports unit_tests.passed, so
// checking that flag first made the never-executed suite case unreachable and
// let it satisfy a test-named criterion. The snapshot is read from a validate
// context written the way the gate writes it.
func TestACTestState_UnverifiedSuiteOutranksValidatePass(t *testing.T) {
	dir := initRepo(t)
	doc := map[string]any{"validation_status": "passed", "unit_tests": map[string]any{"passed": true}}
	f := deliverable.Finding{
		Artifacts: []deliverable.TestArtifact{{Path: "e2e/widget.spec.ts", Tiers: []deliverable.Tier{deliverable.TierE2E}}},
		Tiers:     []deliverable.Tier{deliverable.TierE2E},
	}
	if !deliverable.Apply(doc, f) {
		t.Fatal("setup: Apply did not supersede the passed verdict")
	}
	// The branch really adds the suite: a finding naming a file the diff does
	// not add is dropped as stale (#2941).
	if err := os.MkdirAll(filepath.Join(dir, "e2e"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "e2e", "widget.spec.ts"), []byte("test('w', () => {})\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := pipelineContextPath(dir, "validate-42.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(doc)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}

	snap, err := defaultReadCreateContext(context.Background(), dir, 42)
	if err != nil {
		t.Fatal(err)
	}
	if !snap.UnitTestsPassed || !snap.UnverifiedDeliverable.Detected() {
		t.Fatalf("setup: want both flags set, got passed=%v unverified=%v", snap.UnitTestsPassed, snap.UnverifiedDeliverable.Detected())
	}
	got := acTestState(snap)
	if got.Passed {
		t.Errorf("a suite that never executed satisfied a test-named criterion: %+v", got)
	}
	if got.Source != "tests added but never executed" {
		t.Errorf("Source = %q, want the unexecuted-suite reason", got.Source)
	}
}

// #2662: criterion text and evidence are untrusted. A newline in either must
// not open a bullet or a heading inside the section post-merge parses, and
// must not split a closing keyword away from its rewrite.
func TestRenderBody_UntrustedACTextRendersOnOneLine(t *testing.T) {
	s := richSnap()
	s.ACVerdicts = ResolveACVerdicts(
		[]string{"Ship the widget\n- injected criterion", "Document it", "Done"},
		[]ACVerdict{
			{Index: 0, Status: "unmet", Evidence: "x\n- injected\n## Heading"},
			{Index: 1, Status: "unmet", Evidence: "see notes\r\n  - also injected"},
			// Text-matched: an index-only met is dropped (#2669).
			{Index: 2, Text: "Done", Status: "met", Evidence: "fixes\n#9 and closes\n\n#10"},
		}, nil, nil)
	body := RenderBody(s)

	want := []string{"Ship the widget - injected criterion", "Document it"}
	if got := hooks.UnmetCriteria(body); !reflect.DeepEqual(got, want) {
		t.Errorf("hooks.UnmetCriteria = %q, want %q\n%s", got, want, body)
	}
	if strings.Contains(body, "\n## Heading") {
		t.Errorf("evidence opened a heading:\n%s", body)
	}
	if !strings.Contains(body, "_❌ unmet — feature-validate: x - injected ## Heading_\n") {
		t.Errorf("evidence not collapsed onto its status line:\n%s", body)
	}
	if !strings.Contains(body, "(this PR — feature-validate: Refs #9 and Refs #10)") || BodyClosesIssue(body, "o/r", 9) || BodyClosesIssue(body, "o/r", 10) {
		t.Errorf("a closing keyword split by a newline survived:\n%s", body)
	}
}

func TestAppendUnmetACs_UntrustedTextRendersOnOneLine(t *testing.T) {
	body := AppendUnmetACs("Body\n", 42, []string{"real\n## Heading\n- fake", "Closes\n#7"})
	want := []string{"real ## Heading - fake", "Refs #7"}
	if got := hooks.UnmetCriteria(body); !reflect.DeepEqual(got, want) {
		t.Errorf("hooks.UnmetCriteria = %q, want %q\n%s", got, want, body)
	}
}

// #2669 merge with #2941: the PR-body rule may upgrade a verdict to met, but
// an index-matched verdict still only holds a criterion open.
func TestResolveACVerdicts_IndexMatchedPRBodyVerdictNeverMet(t *testing.T) {
	criteria := []string{"The command and its result are recorded in the PR body"}
	got := ResolveACVerdicts(criteria, []ACVerdict{
		{Index: 0, Text: "reworded beyond recognition", Status: "not_verifiable", Evidence: "go test ./x exited 0"},
	}, nil, nil)
	if got[0].Status == ACMet || IssueClosedBy(got) {
		t.Errorf("index-matched PR-body verdict closed the criterion: %+v", got[0])
	}
	got = ResolveACVerdicts(criteria, []ACVerdict{
		{Index: 0, Text: criteria[0], Status: "not_verifiable", Evidence: "go test ./x exited 0"},
	}, nil, nil)
	if got[0].Status != ACMet {
		t.Errorf("text-matched PR-body verdict: %+v, want met", got[0])
	}
}

// #3154: a criterion asking for PR-description content is met by a pr_note
// feature-validate wrote for it, and unmet, with the reason named, without one.
func TestResolveACVerdicts_PRNote(t *testing.T) {
	const ac = "The PR records the cause of the false negative."
	noted := ACVerdict{Index: 0, Text: ac, Status: "not_verifiable",
		PRNote: "acSpanMatcher compared `{sessionJwt}` literally"}
	got := ResolveACVerdicts([]string{ac}, []ACVerdict{noted}, nil, nil)
	if got[0].Status != ACMet || got[0].Source != ACSourceValidate || got[0].PRNote != noted.PRNote {
		t.Errorf("with a pr_note: got %+v, want met carrying the note", got[0])
	}
	if !IssueClosedBy(got) {
		t.Error("a criterion met by its pr_note must let the PR close the issue")
	}

	bare := ACVerdict{Index: 0, Text: ac, Status: "not_verifiable", Evidence: "PR body is written by pr-create"}
	got = ResolveACVerdicts([]string{ac}, []ACVerdict{bare}, nil, nil)
	if got[0].Status != ACUnmet || got[0].Evidence != ACNoPRNote {
		t.Errorf("without a pr_note: got %+v, want unmet with %q", got[0], ACNoPRNote)
	}
	body := RenderBody(PRCreateSnapshot{IssueNumber: 3154, ACVerdicts: got})
	if !strings.Contains(body, UnmetACHeading) || !strings.Contains(body, "- "+ac) {
		t.Errorf("the unmet criterion must be named:\n%s", body)
	}

	unmet := ACVerdict{Index: 0, Text: ac, Status: "unmet", PRNote: "a note"}
	if got = ResolveACVerdicts([]string{ac}, []ACVerdict{unmet}, nil, nil); got[0].Status != ACUnmet {
		t.Errorf("a note must not overturn an unmet verdict: got %+v", got[0])
	}

	// An index-matched verdict may still only add unmet (#2669).
	byIndex := ACVerdict{Index: 0, Text: "a different criterion", Status: "not_verifiable", PRNote: "a note"}
	if got = ResolveACVerdicts([]string{ac}, []ACVerdict{byIndex}, nil, nil); got[0].Status == ACMet {
		t.Errorf("an index-matched note must not close the issue: got %+v", got[0])
	}
}

// #4408: a zero failure count that is a whole item of the evidence is not a
// failure. Every other wording keeps the verdict it had.
func TestACPRBodyVerdict_ZeroFailureCount(t *testing.T) {
	met := []string{
		"exit 0, 33 passed, 8 skipped, 0 failed",
		"33 passed, 0 failed, 2 errors",
		"33 passed, 2 errors",
		"exit 0, 5 passed, 0 tests failed",
		"exit 0, 5 passed, failed: 0",
		"33 passed; 0 failed; 8 ignored",
		"33 passed\n0 failed\nexit 0",
		"exit 0, 33 passed, 0 failed.",
		"5 passed, 0 failed, 0 failed, failed: 0",
		"0 FAILED\r\n5 passed",
		"5 passed, 0 failed. Done",
		"5 passed, 0 failed , exit 0",
		"Exit 0, 5 passed, 0 failed",
		// Every zero exit spelling is allowed beside the count (#4455).
		"exit code: 0, 5 passed, 0 failed",
		"exit code 0, 5 passed, 0 failed",
		"exited with code 0, 5 passed, 0 failed",
		"exit_code=0, 5 passed, 0 failed",
	}
	unmet := []string{
		"exit 0, 5 passed, 10 failed",
		"exit 0, 5 passed, failed: 3",
		"exit 0, 5 passed, 0 failed, 1 failed",
		"exit 0, 5 passed, skipped: 0 failed: 3",
		"5 passed, exit 0 failed",
		"exit 0, 5 passed, shard 0 failed",
		"4 passed, assertion failed: 0 != 1",
		"exit 0, 5 passed, 0 failed, FAIL",
		"exit 0, 5 passed, 0 failed, did not pass",
		"exit 0, 5 passed, 0 failed, exit 1",
		"33 passed, 0 failed, exited with code 1",
		"33 passed, 0 failed, exit code: 1",
		// Decorated summaries are not whole items, on purpose.
		"=== Results: 33 passed, 0 failed ===",
		"33 passed, 0 failed (3.2s)",
		"exit 0 (33 passed, 0 failed)",
		// Item boundaries.
		"5 passed. 0 failed",
		"5 passed, 0 failed.5",
		"5 passed, 0 failed.,",
		"5 passed, 0 failed, exit_code=1",
		"33 passed, 0 failed, Exit code: 1",
		"ok a/b;exited with code 1, 0 failed",
		"5 passed, skipped: 0\nFAILED tests/a.py::t",
		"0 failed",
		// A non-zero status beside a zero count (#4455).
		"exit code is 1, 5 passed, 0 failed",
		"exit -1, 5 passed, 0 failed",
		"exit code: 0, 5 passed, 0 failed, exit_code=1",
	}
	check := func(evidence, wantStatus, wantEvidence string) {
		t.Helper()
		for _, status := range []string{ACMet, ACNotVerifiable} {
			got, ok := acPRBodyVerdict(ACVerdict{Status: status, Evidence: evidence}, true)
			if !ok || got.Status != wantStatus || got.Evidence != wantEvidence {
				t.Errorf("%s with %q: got %q with %q, want %q with %q",
					status, evidence, got.Status, got.Evidence, wantStatus, wantEvidence)
			}
		}
	}
	for _, evidence := range met {
		check(evidence, ACMet, evidence)
	}
	for _, evidence := range unmet {
		check(evidence, ACUnmet, ACNoPRNote)
	}
}

// #4411, #4455: evidence that records a non-zero exit status in one of these spellings
// is refused. A zero status keeps its verdict.
func TestACPRBodyVerdict_ExitStatus(t *testing.T) {
	for _, tc := range []struct{ evidence, want string }{
		{"5 passed, exited with code 1", ACUnmet},
		{"5 passed, exited with code 137", ACUnmet},
		{"5 passed, exited with 1", ACUnmet},
		{"5 passed, exit code: 1", ACUnmet},
		{"5 passed, exit status: 2", ACUnmet},
		{"5 passed, exit: 1", ACUnmet},
		{"5 passed, exit code was 1", ACUnmet},
		{"5 passed, exit 1", ACUnmet},
		{"5 passed, exit status 1", ACUnmet},
		{"5 passed, exit code 1", ACUnmet},
		{"5 passed, exit=1", ACUnmet},
		{"5 passed, exit_code=1", ACUnmet},
		{"5 passed, exit code is 1", ACUnmet},
		{"5 passed, exit status code 1", ACUnmet},
		{"5 passed, exit -1", ACUnmet},
		{"5 passed, exit code: -1", ACUnmet},
		{"5 passed, exit 0", ACMet},
		{"5 passed, exited with code 0", ACMet},
		{"5 passed, exit code: 0", ACMet},
		{"exit 0, 5 passed", ACMet},
		{"exit code: 0", ACMet},
		{"exited with code 0", ACMet},
	} {
		wantEvidence := tc.evidence
		if tc.want == ACUnmet {
			wantEvidence = ACNoPRNote
		}
		for _, status := range []string{ACMet, ACNotVerifiable} {
			got, ok := acPRBodyVerdict(ACVerdict{Status: status, Evidence: tc.evidence}, true)
			if !ok || got.Status != tc.want || got.Evidence != wantEvidence {
				t.Errorf("%s with %q: got %q with %q, want %q with %q",
					status, tc.evidence, got.Status, got.Evidence, tc.want, wantEvidence)
			}
		}
	}
}

// #3154: the broadened PR-body phrasing.
func TestACAsksForPRBody(t *testing.T) {
	for _, s := range []string{
		"the command and its result are in the PR body",
		"The PR description explains the boundary.",
		"The pull request body lists both cases.",
		"The PR records the cause.",
		"the PR lists the affected files",
		"The PR names the follow-up issue.",
		"The command and its result are recorded in the PR body",
		"The PR records the cause of the false negative.",
		"The PR description must list the boundary.",
		"The PR body should include the command output.",
		"The PR body and the changelog name the flag.",
		"The PR body has a Verification section.",
		"The output is pasted into this PR description.",
		"A table goes under the PR body.",
		"Add the steps to the pull request description.",
		"Fix the parser, and the PR records why.",
		"This PR links the follow-up issue.",
		"If the gate fails, the PR body records the cause.",
		"Ensure the PR body includes the output.",
		"Verify that the PR description lists the boundary.",
	} {
		if !acAsksForPRBody(s) {
			t.Errorf("%q: not read as a PR-body criterion", s)
		}
	}
	for _, s := range []string{
		"The parser records the cause in `log.txt`.",
		"`acSpanMatcher` names the identifier.",
		"A PR is created for the branch.",
		"`the PR records` appears only in a code span.",
		issue3318AC1, issue3318AC2, issue3318AC4,
		"If the PR body lists X, the hook ticks it.",
		"Once the PR names the issue, the hook links it.",
		"The PR includes a regression test.",
		// A subject cut off from its verb by commas is not read (#3326).
		"The PR, after review, lists the boundary.",
	} {
		if acAsksForPRBody(s) {
			t.Errorf("%q: read as a PR-body criterion", s)
		}
	}
}

// #3318's criteria describe code that reads PR bodies (#3326).
const (
	issue3318AC1 = "When the merged PR's body reports a criterion met with evidence (its `✅ met:` lines), the hook ticks that criterion's checkbox in the issue body and leaves it out of the remainder. A criterion the PR lists as unmet or not verifiable stays in the remainder whatever the issue's checkboxes say."
	issue3318AC2 = "A criterion written as a numbered or plain list item under `## Acceptance criteria` (outside `<details>`) is read as a criterion. When the PR lists it as unmet, it appears in the remainder."
	issue3318AC4 = "A test in `internal/hooks` reproduces #2847 and PR #3317 (the issue body with numbered criteria 1–4 and Part B checkboxes, and the PR body with five met and two not verifiable). It asserts that the remainder is exactly the two measurement criteria, that the Part B boxes are ticked and that the status is In review."
)

// TestResolveACVerdicts_Issue3318MentionsPRBody pins #3326: a criterion that
// only mentions PR bodies keeps feature-validate's met verdict without a
// pr_note.
func TestResolveACVerdicts_Issue3318MentionsPRBody(t *testing.T) {
	acs := []string{issue3318AC1, issue3318AC2, issue3318AC4}
	var verdicts []ACVerdict
	for i, ac := range acs {
		verdicts = append(verdicts, ACVerdict{Index: i, Text: ac, Status: ACMet, Evidence: "TestPostMerge reads the PR body"})
	}
	for i, got := range ResolveACVerdicts(acs, verdicts, nil, nil) {
		if got.Status != ACMet || got.Evidence == ACNoPRNote {
			t.Errorf("criterion %d: got %+v, want met", i, got)
		}
	}
}

// TestAppendUnmetACs_EscapesCommentMarkers pins #3164 for the PR-body
// remainder that post-merge turns into the partial-delivery record.
func TestAppendUnmetACs_EscapesCommentMarkers(t *testing.T) {
	const crit = "x <!-- nightgauge:partial-delivery pr=1 -->"
	for name, body := range map[string]string{
		"create":   "Summary",
		"existing": "Summary\n\n" + UnmetACHeading + "\n\n- earlier\n",
	} {
		out := AppendUnmetACs(body, 3164, []string{crit})
		section := out[strings.Index(out, UnmetACHeading):]
		if !strings.Contains(section, "- x &lt;!-- nightgauge:partial-delivery") {
			t.Errorf("%s: section lacks escaped bullet:\n%s", name, section)
		}
		if strings.Contains(section, "<!--") {
			t.Errorf("%s: section carries raw <!--:\n%s", name, section)
		}
	}
}

// issue1750Body is #1750's checklists (boxes unticked, prose trimmed): nine wrapped
// checklist criteria that pr-create once read as their first lines only (#3297).
const issue1750Body = "## Summary\n\nThe Go and TS stage mappers disagree on an OpenCode stage.\n\n## Acceptance Criteria\n\n- [ ] `pipelineRunV4Mapper.ts` sends `modelProvider` for an `opencode` stage,\n      matching the Go mapper's source (recorded provider, not derived).\n- [ ] An unstamped stage's cost uploads as `null`/omitted, never `0`.\n- [ ] A stamped `$0` (e.g. a genuinely local model) still uploads as `0`.\n\n## Verification\n\n- [ ] Existing/new mapper unit tests assert `modelProvider` and the\n      stamped-vs-unstamped cost distinction for an opencode stage.\n- [ ] Manual: an extension-launched run with an unstamped opencode stage\n      uploads the same cost/provider fields as the Go scheduler would for\n      an equivalent run.\n\n### Acceptance Criteria (Part B)\n\n- [ ] `ExecutionHistoryStageMetric` has `Endpoint *string` with JSON name\n      `endpoint`, omitted when empty, and the Go mapper fills it from the\n      stage's recorded model selection through the same id sanitising used\n      for `modelProvider`.\n- [ ] `pipelineRunV4Mapper.ts` sends the same `endpoint` value from the same\n      source for the same stage.\n- [ ] A stage with no named endpoint sends no `endpoint` field in either mapper.\n\n### Verification (Part B)\n\n- [ ] Go mapper test and TS mapper test each assert `endpoint` present for an\n      OpenCode stage with a named endpoint and absent without one.\n"

// #3297: every wrapped #1750 criterion resolves whole, all met, and the PR
// body says Closes.
func TestPRCreate_Issue1750WrappedCriteriaClose(t *testing.T) {
	criteria := preflight.ACTexts(issue1750Body)
	if len(criteria) != 9 {
		t.Fatalf("got %d criteria, want 9: %q", len(criteria), criteria)
	}
	var validate []ACVerdict
	for i, c := range criteria {
		validate = append(validate, ACVerdict{Index: i, Text: c, Status: "met"})
	}
	verdicts := ResolveACVerdicts(criteria, validate, nil, nil)
	for _, v := range verdicts {
		if v.Status != ACMet {
			t.Errorf("criterion %d not met: %+v", v.Index, v)
		}
	}
	if !strings.Contains(criteria[0], "matching the Go mapper's source") {
		t.Errorf("criterion 1 cut at its first line: %q", criteria[0])
	}
	if !IssueClosedBy(verdicts) {
		t.Fatal("IssueClosedBy = false, want true")
	}
	s := richSnap()
	s.ACVerdicts = verdicts
	if body := RenderBody(s); !strings.Contains(body, "Closes #42\n") {
		t.Errorf("all-met #1750 body must say Closes:\n%s", body)
	}
}
