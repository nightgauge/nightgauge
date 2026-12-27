package hooks

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestPRCriteriaVerdicts(t *testing.T) {
	body := "## Acceptance criteria\n\n- ✅ met: a thing (with parens) (diff: x.go)\n- not a met line\n\n" +
		"## ⚠️ Unmet acceptance criteria\n\nThis PR leaves #1 open.\n\n" +
		"- measure later\n  _❔ not verifiable — needs: runs_\n- broken\n  _❌ unmet — test: red_\n" +
		"- unjudged\n  _❔ not verified_\n- bare\n\n## Other\n\n- ignored\n"
	got := prCriteriaVerdicts(body)
	want := []prVerdict{
		{"a thing (with parens) (diff: x.go)", verdictMet},
		{"measure later", verdictNotVerifiable},
		{"broken", verdictUnmet},
		{"unjudged", verdictNotVerified},
		{"bare", verdictUnmet},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func TestIssueCriteria(t *testing.T) {
	body := "Intro\n\n- plain outside section\n\n## Acceptance Criteria\n\n1. numbered one\n2) numbered two\n- plain\n* star\n- [x] boxed\n" +
		"```\n1. fenced\n```\n<details>\n1. hidden\n- [ ] hidden box\n</details>\n  1. nested ignored\n\n" +
		"## Notes\n\n1. not a criterion\n\n### Acceptance criteria (Part B)\n\n+ part b\n"
	var texts []string
	for _, c := range issueCriteria(body) {
		texts = append(texts, c.Text)
	}
	want := []string{"numbered one", "numbered two", "plain", "star", "boxed", "part b"}
	if !reflect.DeepEqual(texts, want) {
		t.Errorf("got %q, want %q", texts, want)
	}
}

// TestIssueCriteriaIgnoresArchivedCheckbox pins #4257: an unchecked copy of a
// criterion inside issue-refine's <details> archive is not a live criterion.
func TestIssueCriteriaIgnoresArchivedCheckbox(t *testing.T) {
	body := "## Acceptance criteria\n\n- [x] Resolved: part B\n- [ ] still open\n\n" +
		"<details><summary>Original Issue (before refinement)</summary>\n\n" +
		"- [ ] Resolved: part B\n\n</details>\n"
	want := []issueCriterion{
		{Text: "Resolved: part B", Checked: true, Box: true, Index: 1},
		{Text: "still open", Checked: false, Box: true, Index: 2},
	}
	if got := issueCriteria(body); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

// TestIssueCriteriaInlineDetailsMention pins the #4257 review: a criterion that
// names `<details>` in inline code is text, not an opening tag.
func TestIssueCriteriaInlineDetailsMention(t *testing.T) {
	body := "## Acceptance criteria\n\n- [ ] ignores boxes inside a `<details>` block\n- [ ] second\n" +
		"Prose naming `<details>` too.\n\n1. numbered after\n"
	var texts []string
	for _, c := range issueCriteria(body) {
		texts = append(texts, c.Text)
	}
	want := []string{"ignores boxes inside a `<details>` block", "second", "numbered after"}
	if !reflect.DeepEqual(texts, want) {
		t.Errorf("got %q, want %q", texts, want)
	}
}

// TestIssueCriteriaDetailsEdges pins the #4257 review: a closing tag that ends
// a text line still closes the block, and an unclosed block hides nothing.
func TestIssueCriteriaDetailsEdges(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want []string
	}{
		"inline close": {
			"<details><summary>x</summary>\n\n- [ ] old\nold text</details>\n\n- [ ] later live box\n",
			[]string{"later live box"},
		},
		"unclosed": {
			"<details><summary>x</summary>\n\n- [ ] kept box\n",
			[]string{"kept box"},
		},
	} {
		var texts []string
		for _, c := range issueCriteria(tc.body) {
			texts = append(texts, c.Text)
		}
		if !reflect.DeepEqual(texts, tc.want) {
			t.Errorf("%s: got %q, want %q", name, texts, tc.want)
		}
	}
}

// TestIssueCriteriaSkipsLeadInList pins #3947: a prose line such as "Closed
// file list:" inside an Acceptance criteria section introduces reference
// bullets, not criteria. Checkboxes still count, and a later heading reopens
// plain-item collection.
func TestIssueCriteriaSkipsLeadInList(t *testing.T) {
	body := "## Acceptance Criteria\n\n- [ ] first box\n- [ ] second box\n\nClosed file list:\n\n" +
		"- `cmd/a_test.go`\n- `internal/b_test.go`\n1. numbered after lead-in\n- [ ] box after lead-in\n\n" +
		"### Acceptance criteria (Part B)\n\n- part b plain\n"
	var texts []string
	for _, c := range issueCriteria(body) {
		texts = append(texts, c.Text)
	}
	want := []string{"first box", "second box", "box after lead-in", "part b plain"}
	if !reflect.DeepEqual(texts, want) {
		t.Errorf("got %q, want %q", texts, want)
	}
}

// TestIssueCriteriaLeadInEdges pins what does not count as a lead-in.
func TestIssueCriteriaLeadInEdges(t *testing.T) {
	cases := []struct {
		name, body string
		want       []string
	}{
		{"intro before first criterion", "## Acceptance criteria\n\nThe change must:\n\n1. alpha\n2. beta\n",
			[]string{"alpha", "beta"}},
		{"thematic break", "## Acceptance criteria\n\n- one\n\n---\n\n- two\n", []string{"one", "two"}},
		{"lazy continuation", "## Acceptance criteria\n\n- a criterion that wraps\nlazily onto the next line\n- second\n",
			[]string{"a criterion that wraps", "second"}},
		{"html comment", "## Acceptance criteria\n\n- one\n\n<!-- note -->\n\n- two\n", []string{"one", "two"}},
		{"table row", "## Acceptance criteria\n\n- one\n\n| a | b |\n\n- two\n", []string{"one", "two"}},
		{"lead-in after plain item", "## Acceptance criteria\n\n1. alpha\n\nFiles:\n\n- `x.go`\n", []string{"alpha"}},
	}
	for _, c := range cases {
		var texts []string
		for _, cr := range issueCriteria(c.body) {
			texts = append(texts, cr.Text)
		}
		if !reflect.DeepEqual(texts, c.want) {
			t.Errorf("%s: got %q, want %q", c.name, texts, c.want)
		}
	}
}

// TestIssueCriteriaEarlyLeadIn runs the case file preflight.parseACs and the
// SDK parser are tested with, so the post-merge remainder cannot list bullets
// that pr-create never judges (#4265).
func TestIssueCriteriaEarlyLeadIn(t *testing.T) {
	raw, err := os.ReadFile("../preflight/testdata/issue-4265-cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases struct {
		LeadIn []struct {
			Name string   `json:"name"`
			Body string   `json:"body"`
			Want []string `json:"want"`
		} `json:"lead_in"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases.LeadIn) == 0 {
		t.Fatal("issue-4265-cases.json holds no lead-in rows")
	}
	for _, c := range cases.LeadIn {
		t.Run(c.Name, func(t *testing.T) {
			if got := IssueCriterionTexts(c.Body); !reflect.DeepEqual(got, c.Want) {
				t.Errorf("got %q, want %q", got, c.Want)
			}
		})
	}
	remaining, _ := RemainingCriteria(cases.LeadIn[0].Body,
		"## Acceptance criteria\n\n- ✅ met: real criterion\n")
	if len(remaining) != 0 {
		t.Errorf("remaining = %q, want none", remaining)
	}
}

func TestCriterionMatches(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"second", "second", true},
		{"Use `foo` **now**.", "use foo now", true},
		{"short one", "short one plus more", false}, // under the guard
		{"a criterion long enough", "a criterion long enough (diff: x)", true},
		{"totally different text here", "another criterion text here", false},
	}
	for _, c := range cases {
		if got := criterionMatches(c.a, c.b); got != c.want {
			t.Errorf("criterionMatches(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestComputeRemainder(t *testing.T) {
	issue := "## Acceptance criteria\n\n1. delivered criterion text\n- [ ] delivered criterion text\n- [x] ticked but unmet criterion\n- [x] ticked untouched\n- [ ] open untouched\n"
	pr := "## Acceptance criteria\n\n- ✅ met: delivered criterion text (diff: a)\n\n" +
		"## ⚠️ Unmet acceptance criteria\n\n- ticked but unmet criterion\n  _❌ unmet — x_\n- never in the issue\n"
	got := computeRemainder(issue, pr, nil)
	if !reflect.DeepEqual(got.TickIndices, []int{1}) {
		t.Errorf("TickIndices = %v, want [1]", got.TickIndices)
	}
	want := []string{"ticked but unmet criterion", "open untouched", "never in the issue"}
	if !reflect.DeepEqual(got.Remaining, want) || got.NotVerifiableOnly || !got.Found {
		t.Errorf("got %+v, want Remaining %q", got, want)
	}
}

func TestComputeRemainderDeduplicatesAndNotVerifiableOnly(t *testing.T) {
	issue := "## Acceptance criteria\n\n1. measure the median after merge\n- [ ] measure the median after merge\n- [ ] **Owner** signs off\n"
	pr := "## ⚠️ Unmet acceptance criteria\n\n- measure the median after merge\n  _❔ not verifiable — needs: runs_\n"
	got := computeRemainder(issue, pr, nil)
	if !reflect.DeepEqual(got.Remaining, []string{"measure the median after merge", "**Owner** signs off"}) || !got.NotVerifiableOnly {
		t.Errorf("got %+v", got)
	}
	if computeRemainder("no criteria", "", nil).Found {
		t.Error("Found = true for a body with no criteria")
	}
}

func TestComputeRemainderTickNeedsWholeCriterion(t *testing.T) {
	issue := "- [ ] The API rejects requests without a valid token and logs it\n- [x] already ticked criterion text\n"
	pr := "## Acceptance criteria\n\n- ✅ met: The API rejects requests without (diff: a)\n- ✅ met: already ticked criterion text (diff: b)\n"
	got := computeRemainder(issue, pr, nil)
	if len(got.TickIndices) != 0 || len(got.Remaining) != 1 {
		t.Errorf("got %+v, want no ticks and the partial claim's criterion left", got)
	}
}

func TestComputeRemainderNotVerifiedIsActionable(t *testing.T) {
	pr := "## ⚠️ Unmet acceptance criteria\n\n- judge me later please\n  _❔ not verified_\n"
	if got := computeRemainder("", pr, nil); got.NotVerifiableOnly || len(got.Remaining) != 1 {
		t.Errorf("got %+v, want one actionable criterion", got)
	}
}

func TestComputeRemainderShortMetCriterionTicks(t *testing.T) {
	issue := "- [ ] Docs updated\n"
	pr := "## Acceptance criteria\n\n- ✅ met: Docs updated (diff: docs/X.md:3)\n"
	got := computeRemainder(issue, pr, nil)
	if len(got.TickIndices) != 1 || len(got.Remaining) != 0 {
		t.Errorf("got %+v, want the short criterion ticked and nothing left", got)
	}
}

func TestComputeRemainderPrefersWholeMatchOverPrefix(t *testing.T) {
	issue := "- [ ] The hook ticks the met criterion\n- [ ] The hook ticks the met criterion and logs the change\n"
	pr := "## ⚠️ Unmet acceptance criteria\n\n- The hook ticks the met criterion and logs the change\n  _❌ unmet_\n\n" +
		"## Acceptance criteria\n\n- ✅ met: The hook ticks the met criterion (diff: a.go:1)\n"
	got := computeRemainder(issue, pr, nil)
	if len(got.TickIndices) != 1 || len(got.Remaining) != 1 ||
		got.Remaining[0] != "The hook ticks the met criterion and logs the change" {
		t.Errorf("got %+v, want the short criterion ticked and only the long one left", got)
	}
}

func TestComputeRemainderPriorMet(t *testing.T) {
	issue := "## Acceptance criteria\n\n1. numbered met earlier\n2. numbered unmet now\n- [ ] boxed met now\n3. untouched\n"
	pr := "## Acceptance criteria\n\n- ✅ met: boxed met now (diff: a)\n- ✅ met: untouched (diff: b)\n\n" +
		"## ⚠️ Unmet acceptance criteria\n\n- numbered unmet now\n  _❌ unmet — x_\n"
	got := computeRemainder(issue, pr, []string{"numbered met earlier", "numbered unmet now"})
	if !reflect.DeepEqual(got.Remaining, []string{"numbered unmet now"}) {
		t.Errorf("Remaining = %q, want only the criterion this PR restates unmet", got.Remaining)
	}
	if !reflect.DeepEqual(got.Met, []string{"boxed met now", "untouched"}) {
		t.Errorf("Met = %q, want the boxed and numbered criteria this PR met", got.Met)
	}
	if without := computeRemainder(issue, pr, nil); len(without.Remaining) != 2 {
		t.Errorf("without priorMet Remaining = %q, want the earlier criterion kept", without.Remaining)
	}
}

// #3529 B3: pr-create renders a criterion with its closing keyword rewritten
// to `Refs`, so the remainder matched neither copy to the other and listed
// both. It lists the criterion once, in the issue body's exact text.
func TestComputeRemainderClosingKeywordListedOnce(t *testing.T) {
	const criterion = "B2: The description says `Closes #42`."
	issue := "## Acceptance criteria\n\n- [x] A1: the widget holds\n- [ ] " + criterion + "\n"
	pr := "## Acceptance criteria\n\n- ✅ met: A1: the widget holds (diff: a.go)\n\n" +
		"## ⚠️ Unmet acceptance criteria\n\nThis PR leaves #42 open.\n\n" +
		"- B2: The description says `Refs #42`.\n  _❔ not verifiable — feature-validate: no PR yet_\n\nRefs #42\n"
	got := computeRemainder(issue, pr, nil)
	if !reflect.DeepEqual(got.Remaining, []string{criterion}) {
		t.Fatalf("Remaining = %q, want exactly the issue's %q", got.Remaining, criterion)
	}
	comment := remainderComment(77, got.Remaining, got.NotVerifiable, got.Met, true, false, false, false)
	if strings.Contains(comment, "Refs #42`") {
		t.Errorf("comment carries the PR's rewritten copy:\n%s", comment)
	}
	if n := strings.Count(comment, "The description says"); n != 1 {
		t.Errorf("criterion listed %d times, want once:\n%s", n, comment)
	}
}

// #3529: the closing-keyword family folds to one form for matching only.
func TestNormaliseCriterionFoldsClosingKeywords(t *testing.T) {
	for _, s := range []string{"says `Closes #42`", "says Fixes #42", "says resolved #42", "says Refs #42",
		"says Closes: #42", "says closes:#42"} {
		if got := normaliseCriterion(s); got != "says refs #42" {
			t.Errorf("normaliseCriterion(%q) = %q, want %q", s, got, "says refs #42")
		}
	}
	if got := normaliseCriterion("says Closes acme/x#42"); got != "says refs acme/x#42" {
		t.Errorf("qualified ref: %q", got)
	}
	if got := normaliseCriterion("it closes the door"); got != "it closes the door" {
		t.Errorf("a keyword with no issue ref folded: %q", got)
	}
}

// A code span ending in a space or a period leaves it beside the sentence's
// period once the backticks go, before the evidence suffix too (#4487).
func TestTickMatchesFoldsPeriodBeforeEvidence(t *testing.T) {
	const span = "The stop text starts with `pr-merge failed: `"
	const spanned = span + "."
	for _, c := range []struct {
		criterion, met string
		want           bool
	}{
		{spanned, spanned + " (this PR — x)", true},
		{span, span + ". (this PR — x)", true},
		{spanned, spanned + ". (this PR — x)", true},
		{"Run `go vet .`", "Run `go vet .` (diff: a)", true},
		{"Run `go test ./...`", "Run `go test ./...` (diff: a)", true},
		{"Prints `Loading... `.", "Prints `Loading... `. (diff: a)", true},
		{"Docs updated.", "Docs updated. (diff: a)", true},
		{"Docs updated and linked", "Docs updated. (d)", false},
		{"Docs updated", "Docs updated. and linked (d)", false},
	} {
		if got := tickMatches(c.criterion, c.met); got != c.want {
			t.Errorf("tickMatches(%q, %q) = %v, want %v", c.criterion, c.met, got, c.want)
		}
	}
	const want = "the stop text starts with pr-merge failed:"
	if got := normaliseCriterion(spanned); got != want {
		t.Errorf("criterion = %q, want %q", got, want)
	}
	if got := normaliseCriterion(spanned + " (this PR — x)"); got != want+" (this pr — x)" {
		t.Errorf("met line = %q, want %q", got, want+" (this pr — x)")
	}
}

func TestComputeRemainderTicksSpanWithTrailingSpace(t *testing.T) {
	ac := "The stop text starts with `pr-merge failed: `."
	got := computeRemainder("## Acceptance criteria\n\n- [ ] "+ac+"\n",
		"## Acceptance criteria\n\n- ✅ met: "+ac+" (this PR — x)\n", nil)
	if len(got.TickIndices) != 1 || len(got.Remaining) != 0 {
		t.Errorf("got %+v, want the criterion ticked and nothing left", got)
	}
}

// Pins the remainder side of #4004 (the fix is in preflight): an unticked
// criterion the PR body marks met is not listed as unmet; one it marks unmet
// is listed with its text intact.
func TestComputeRemainderUntickedMetNotListed(t *testing.T) {
	ac := "no `execSync` call with an interpolated `gh` command string remains in that file."
	issue := "## Acceptance Criteria\n\n- [ ] " + ac + "\n"
	for _, c := range []struct {
		name, pr string
		listed   bool
	}{
		{"met", "## Acceptance criteria\n\n- ✅ met: " + ac + " (diff: a.ts:1)\n", false},
		{"unmet", "## ⚠️ Unmet acceptance criteria\n\n- " + ac + "\n  _❌ unmet — x_\n", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := computeRemainder(issue, c.pr, nil)
			comment := remainderComment(4002, got.Remaining, nil, nil, false, false, false, false)
			if listed := reflect.DeepEqual(got.Remaining, []string{ac}); listed != c.listed {
				t.Errorf("Remaining = %q, want listed=%v", got.Remaining, c.listed)
			}
			if c.listed != strings.Contains(comment, "- "+ac) {
				t.Errorf("comment lists criterion = %v, want %v:\n%s", !c.listed, c.listed, comment)
			}
		})
	}
}
