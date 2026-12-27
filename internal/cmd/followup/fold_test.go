package followup

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/cmd/discoveredwork"
)

// #3278: a follow-up whose subsystem has an open issue is appended to it as a
// new part, with its own criteria and a back-link, instead of being filed; a
// re-run finds the marker; and with no match it is filed.
func TestMaterialize_FoldsIntoOpenSubsystemIssue(t *testing.T) {
	f := newFake()
	f.bodies[60] = "## Summary\n\nWork on x.go\n"
	f.open = []SubsystemCandidate{{Number: 60, Body: "Work on x.go"}}
	res, err := Materialize(context.Background(), capture(t, "Fix the thing"), fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	it := res.Items[0]
	if len(f.created) != 0 || it.Outcome != OutcomeFolded || it.IssueNumber != 60 || it.Detail != "appended as Part B of #60" {
		t.Fatalf("created=%d item=%+v, want folded into #60 as Part B", len(f.created), it)
	}
	if !res.Consumed(it.ID) {
		t.Error("a folded record must leave the capture file")
	}
	body := f.bodies[60]
	for _, want := range []string{"## Part B: follow-up discovered in #42", "Discovered in #42 (run run-1, stage feature-dev)",
		"<!-- discovered-work: id=" + it.ID, "- [ ] Resolved: `Fix the thing`", "- [ ] No longer true: `seen at x.go:1`"} {
		if !strings.Contains(body, want) {
			t.Errorf("folded body missing %q:\n%s", want, body)
		}
	}

	again, err := Materialize(context.Background(), capture(t, "Fix the thing"), fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if got := again.Items[0]; got.Outcome != OutcomeAlreadyExists || got.IssueNumber != 60 {
		t.Fatalf("re-run item = %+v, want already-exists on #60", got)
	}
	if strings.Count(f.bodies[60], "## Part B") != 1 {
		t.Fatal("re-run appended the part twice")
	}
}

func TestMaterialize_FilesWhenNoSubsystemIssueMatches(t *testing.T) {
	f := newFake()
	f.open = []SubsystemCandidate{{Number: 60, Body: "unrelated"}}
	res, err := Materialize(context.Background(), capture(t, "Fix the thing"), fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if res.Items[0].Outcome != OutcomeFiled || len(f.created) != 1 {
		t.Fatalf("items=%+v created=%d, want filed", res.Items, len(f.created))
	}
}

// Folding creates no issue, so the per-run cap does not count it.
func TestMaterialize_FoldingIsNotCapped(t *testing.T) {
	f := newFake()
	f.open = []SubsystemCandidate{{Number: 60, Body: "x.go"}}
	gate := fileGate
	gate.Cap = 0
	res, err := Materialize(context.Background(), capture(t, "One", "Two"), gate, true, Tracking{}, f)
	if err != nil {
		t.Fatalf("folding hit the cap: %v", err)
	}
	if got := outcomes(res); strings.Join(got, ",") != "folded,folded" {
		t.Fatalf("outcomes = %v", got)
	}
	if strings.Count(f.bodies[60], "## Part ") != 2 || !strings.Contains(f.bodies[60], "## Part C") {
		t.Fatalf("want Parts B and C:\n%s", f.bodies[60])
	}
}

func TestPickSubsystemIssue(t *testing.T) {
	sub := Subsystem{Parent: 42, Files: []string{"internal/a/b.go"}, Components: []string{"component:cli", "component:sdk"}}
	cases := []struct {
		name  string
		cands []SubsystemCandidate
		want  int
	}{
		{"nothing matches", []SubsystemCandidate{{Number: 5, Body: "other"}}, 0},
		{"one shared label never qualifies", []SubsystemCandidate{{Number: 9, Labels: []string{"Component:CLI"}}}, 0},
		{"two shared labels qualify", []SubsystemCandidate{{Number: 9, Labels: []string{"Component:CLI", "component:sdk"}}}, 9},
		{"file match outranks label match", []SubsystemCandidate{
			{Number: 3, Labels: []string{"component:cli", "component:sdk"}}, {Number: 8, Body: "see internal/a/b.go"}}, 8},
		{"lowest number breaks ties", []SubsystemCandidate{
			{Number: 12, Body: "internal/a/b.go"}, {Number: 11, Body: "internal/a/b.go"}}, 11},
		{"parent only when nothing else", []SubsystemCandidate{
			{Number: 42, Body: "internal/a/b.go"}, {Number: 50, Labels: []string{"component:cli", "component:sdk"}}}, 50},
		{"parent alone", []SubsystemCandidate{{Number: 42, Body: "internal/a/b.go"}}, 42},
		{"epic excluded", []SubsystemCandidate{{Number: 7, Body: "internal/a/b.go", Labels: []string{"type:epic"}}}, 0},
		{"owner-action excluded", []SubsystemCandidate{{Number: 7, Body: "internal/a/b.go", Labels: []string{"owner-action"}}}, 0},
		{"in progress excluded", []SubsystemCandidate{{Number: 7, Body: "internal/a/b.go", BoardStatus: "In progress"}}, 0},
		{"in review excluded", []SubsystemCandidate{{Number: 7, Body: "internal/a/b.go", BoardStatus: "In review"}}, 0},
	}
	for _, tc := range cases {
		if got, _ := PickSubsystemIssue(sub, tc.cands); got != tc.want {
			t.Errorf("%s: picked #%d, want #%d", tc.name, got, tc.want)
		}
	}
}

func TestAppendPartToBody_LabelsAndIdempotency(t *testing.T) {
	run := "r"
	rec := discoveredwork.Record{ID: "dw-1", IssueNumber: 4, RunID: &run, SourceStage: "feature-dev",
		Summary: "s @someone `rm -rf`", Evidence: []string{"e"}}
	body, label, changed := AppendPartToBody("intro\n\n## Part C: earlier\n", rec)
	if !changed || label != "D" || !strings.Contains(body, "## Part D: follow-up discovered in #4") {
		t.Fatalf("label=%q changed=%v body=\n%s", label, changed, body)
	}
	// Record text stays inside the untrusted fence, backticks neutralized.
	if strings.Contains(body, "`rm -rf`") {
		t.Error("record text escaped its fence")
	}
	if _, _, again := AppendPartToBody(body, rec); again {
		t.Error("appending the same record twice changed the body")
	}
	if got := nextPartLabel("## Part Z: last"); got != "27" {
		t.Errorf("after Z = %q", got)
	}
}

// TestPickSubsystemIssue_Issue3300 pins #3300's real candidates (labels as on
// GitHub; the #3301-#3307 siblings under epic #3197 were open then, so their
// board Status is the open-time one): no record folds into the unrelated old
// #1734 or #1755, which share only component:go-binary and program:opencode
// and mention package-lock.json in prose (#2872).
func TestPickSubsystemIssue_Issue3300(t *testing.T) {
	feat := []string{"component:go-binary", "type:feature", "pipeline:refined", "size:M", "program:opencode"}
	cands := []SubsystemCandidate{
		{Number: 1734, Labels: []string{"component:go-binary", "type:chore", "size:M", "program:opencode"},
			BoardStatus: "Backlog", Body: "Follow-ups: the package-lock.json drift and the stream parser"},
		{Number: 1755, Labels: []string{"component:go-binary", "type:chore", "program:opencode"},
			BoardStatus: "Backlog", Body: "terminalkind follow-ups"},
	}
	for n := 3301; n <= 3306; n++ {
		cands = append(cands, SubsystemCandidate{Number: n, Labels: feat, Parent: 3197, BoardStatus: "Backlog"})
	}
	cands = append(cands, SubsystemCandidate{Number: 3307, Parent: 3197, BoardStatus: "Ready",
		Labels: []string{"component:docs", "type:docs", "pipeline:refined", "program:opencode", "size:S"}})
	sub := Subsystem{Parent: 3300, Epic: 3197, Components: []string{"component:go-binary"},
		Programs: []string{"program:opencode"}, Broad: map[string]bool{"component:go-binary": true}}
	for _, files := range [][]string{{"package-lock.json"}, {"internal/execution/opencode.go"}, nil} {
		sub.Files = files
		got, _ := PickSubsystemIssue(sub, cands)
		if got == 1734 || got == 1755 {
			t.Fatalf("files %v folded into unrelated #%d", files, got)
		}
		if got != 3307 {
			t.Errorf("files %v: picked #%d, want the Ready sibling #3307", files, got)
		}
	}
}

func TestPickSubsystemIssue_Qualification(t *testing.T) {
	broad := Subsystem{Parent: 42, Components: []string{"component:go-binary", "component:cli"},
		Broad: map[string]bool{"component:go-binary": true}}
	if got, _ := PickSubsystemIssue(broad, []SubsystemCandidate{
		{Number: 5, Labels: []string{"component:go-binary", "component:cli"}}}); got != 0 {
		t.Errorf("a broad label counted toward the two shared: #%d", got)
	}
	single := Subsystem{Parent: 42, Components: []string{"component:go-binary"}}
	if got, _ := PickSubsystemIssue(single, []SubsystemCandidate{
		{Number: 5, Labels: []string{"component:go-binary"}}}); got != 0 {
		t.Errorf("a single shared component:go-binary qualified #%d", got)
	}
	files := Subsystem{Parent: 42, Files: []string{"package-lock.json", "a/x.go"}}
	for _, body := range []string{"see b/a/x.go", "a/x.go.bak", "package-lock.json drifted", "wa/x.go"} {
		if got, _ := PickSubsystemIssue(files, []SubsystemCandidate{{Number: 5, Body: body}}); got != 0 {
			t.Errorf("body %q qualified", body)
		}
	}
	for _, body := range []string{"see a/x.go.", "`a/x.go:12`", "(a/x.go)", "a/x.go, b.go"} {
		if got, _ := PickSubsystemIssue(files, []SubsystemCandidate{{Number: 5, Body: body}}); got != 5 {
			t.Errorf("body %q did not qualify", body)
		}
	}
	ranked := Subsystem{Parent: 42, Files: []string{"a/x.go"}}
	if got, _ := PickSubsystemIssue(ranked, []SubsystemCandidate{
		{Number: 3, Body: "a/x.go", BoardStatus: "Backlog"}, {Number: 9, Body: "a/x.go", BoardStatus: "Ready"}}); got != 9 {
		t.Errorf("Ready must beat Backlog: #%d", got)
	}
	if got, _ := PickSubsystemIssue(ranked, []SubsystemCandidate{
		{Number: 9, Body: "a/x.go", BoardStatus: "Ready"}, {Number: 3, Body: "a/x.go", BoardStatus: "Ready"}}); got != 3 {
		t.Errorf("number decides among equals: #%d", got)
	}
}

func TestOutranks(t *testing.T) {
	for _, tc := range []struct {
		pri, board string
		want       bool
	}{{"high", "P2", true}, {"medium", "P2", false}, {"low", "P1", false}, {"critical", "", false}} {
		if got := Outranks(tc.pri, tc.board); got != tc.want {
			t.Errorf("Outranks(%q, %q) = %v", tc.pri, tc.board, got)
		}
	}
}

// A record more urgent than the target's board Priority is filed, not folded.
func TestMaterialize_PriorityGuardFiles(t *testing.T) {
	f := newFake()
	f.open = []SubsystemCandidate{{Number: 60, Body: "x.go", Priority: "P3"}}
	res, err := Materialize(context.Background(), capture(t, "Fix the thing"), fileGate, true, Tracking{}, f)
	if err != nil || res.Items[0].Outcome != OutcomeFiled {
		t.Fatalf("%+v, %v", res.Items, err)
	}
}

// A marker found only on a closed issue is already-exists: nothing is folded
// or filed (#2872).
func TestMaterialize_MarkerOnClosedIssue(t *testing.T) {
	c := capture(t, "Fix the thing")
	f := newFake()
	f.bodies[70] = "done\n" + Marker(c.Records[0])
	f.closed = map[int]bool{70: true}
	f.open = []SubsystemCandidate{{Number: 60, Body: "x.go"}}
	res, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	it := res.Items[0]
	if it.Outcome != OutcomeAlreadyExists || it.IssueNumber != 70 || it.Detail != "marker on closed #70" ||
		len(f.created) != 0 || strings.Contains(f.bodies[60], "## Part") {
		t.Fatalf("item=%+v created=%d", it, len(f.created))
	}
}

// One parent body holding a feature-dev record's and a review record's markers
// leaves both tracked-by-parent (#2872).
func TestMaterialize_MarkersInParentBodyAreTrackedByParent(t *testing.T) {
	dir := t.TempDir()
	run := "run-1"
	for i, stage := range []string{"feature-dev", reviewProducer} {
		file := []string{"x.go", "y.go"}[i]
		if _, _, err := discoveredwork.Append(dir, discoveredwork.Record{
			Summary: "gap from " + stage, Evidence: []string{file + ":1"}, SourceStage: stage, IssueNumber: 42,
			RunID: &run, SuggestedType: "bug", SuggestedPriority: "low", SuggestedSize: "S",
			CandidateTargetFiles: []string{file},
		}, time.Unix(0, 0)); err != nil {
			t.Fatal(err)
		}
	}
	c, err := discoveredwork.Load(dir, 42)
	if err != nil {
		t.Fatal(err)
	}
	f := newFake()
	f.bodies[42] = "parent\n" + Marker(c.Records[0]) + "\n" + Marker(c.Records[1])
	f.open = []SubsystemCandidate{{Number: 60, Body: "x.go"}}
	res, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(outcomes(res), ","); got != "tracked-by-parent,tracked-by-parent" {
		t.Fatalf("outcomes = %s", got)
	}
}

// Any producer's record restating a parent criterion is tracked-by-parent: an
// unchecked criterion in the parent's body, or an unmet one in pr-<N>.json
// (the #3323 shape, a feature-dev record).
func TestMaterialize_TrackedByParentForEveryProducer(t *testing.T) {
	crit := "The stream parser bounds provider errors to one line"
	for name, tc := range map[string]struct {
		stage    string
		track    Tracking
		criteria []string
	}{
		"review record, parent body": {reviewProducer, Tracking{}, []string{crit}},
		"feature-dev, unmet in pr":   {"feature-dev", Tracking{RunID: "run-1", Unmet: map[string]bool{NormalizeTitle(crit): true}}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			run := "run-1"
			if _, _, err := discoveredwork.Append(dir, discoveredwork.Record{
				Summary: "plan-compliance: " + crit + ".", Evidence: []string{"x.go:1"}, SourceStage: tc.stage,
				IssueNumber: 42, RunID: &run, SuggestedType: "bug", SuggestedPriority: "low", SuggestedSize: "S",
			}, time.Unix(0, 0)); err != nil {
				t.Fatal(err)
			}
			c, err := discoveredwork.Load(dir, 42)
			if err != nil {
				t.Fatal(err)
			}
			f := newFake()
			f.criteria = map[int][]string{42: tc.criteria}
			res, err := Materialize(context.Background(), c, fileGate, true, tc.track, f)
			if err != nil || res.Items[0].Outcome != OutcomeTrackedByParent || len(f.created) != 0 {
				t.Fatalf("%+v, %v", res.Items, err)
			}
		})
	}
}

func TestUncheckedCriteria(t *testing.T) {
	got := UncheckedCriteria("- [ ] one\n- [x] done\n  * [ ] two  \ntext")
	if strings.Join(got, "|") != "one|two" {
		t.Fatalf("%q", got)
	}
}

// reviewCapture is one record per summary from source stage stage, parent #42,
// run run-1.
func reviewCapture(t *testing.T, stage string, summaries ...string) *discoveredwork.Capture {
	t.Helper()
	return captureWith(t, func(_ int, rec *discoveredwork.Record) { rec.SourceStage = stage }, summaries...)
}

// #3992: a review producer's finding whose parent is open and not excluded is
// appended to the parent, before any subsystem lookup, and nothing is filed.
func TestMaterialize_ReviewRecordAppendsToOpenParent(t *testing.T) {
	f := newFake()
	f.bodies[42] = "## Summary\n\nThe parent\n"
	f.open = []SubsystemCandidate{{Number: 60, Body: "x.go"}}
	res, err := Materialize(context.Background(), reviewCapture(t, reviewProducer, "Waiter ignores the ceiling"), fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	it := res.Items[0]
	if len(f.created) != 0 || f.subCalls != 0 || it.Outcome != OutcomeFolded || it.IssueNumber != 42 ||
		it.Detail != "appended as Part B of parent #42" {
		t.Fatalf("created=%d subCalls=%d item=%+v, want appended to parent #42", len(f.created), f.subCalls, it)
	}
	if !strings.Contains(f.bodies[42], "<!-- discovered-work: id="+it.ID) || !res.Consumed(it.ID) {
		t.Fatalf("parent body lacks the part:\n%s", f.bodies[42])
	}
	again, err := Materialize(context.Background(), reviewCapture(t, reviewProducer, "Waiter ignores the ceiling"), fileGate, true, Tracking{}, f)
	if err != nil || again.Items[0].Outcome != OutcomeTrackedByParent || strings.Count(f.bodies[42], "## Part B") != 1 {
		t.Fatalf("re-run: err=%v item=%+v", err, again.Items[0])
	}
}

// #3992: a closed or excluded parent takes no parts; the review record is
// folded into its subsystem or filed, as before.
func TestMaterialize_ReviewRecordSkipsAClosedOrExcludedParent(t *testing.T) {
	for name, tc := range map[string]struct {
		closed    bool
		labels    []string
		subsystem bool
		want      string
	}{
		"closed, filed":                 {closed: true, want: OutcomeFiled},
		"closed, folded into subsystem": {closed: true, subsystem: true, want: OutcomeFolded},
		"blocked":                       {labels: []string{"blocked"}, want: OutcomeFiled},
		"owner-action":                  {labels: []string{"Owner-Action"}, want: OutcomeFiled},
		"epic":                          {labels: []string{"type:epic"}, want: OutcomeFiled},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			f.closed = map[int]bool{42: tc.closed}
			f.labels = map[int][]string{42: tc.labels}
			if tc.subsystem {
				f.open = []SubsystemCandidate{{Number: 60, Body: "x.go"}}
			}
			res, err := Materialize(context.Background(), reviewCapture(t, reviewProducer, "Waiter ignores the ceiling"), fileGate, true, Tracking{}, f)
			if err != nil {
				t.Fatal(err)
			}
			it := res.Items[0]
			if it.Outcome != tc.want || it.IssueNumber == 42 || f.subCalls != 1 {
				t.Fatalf("item=%+v subCalls=%d, want %s off the parent", it, f.subCalls, tc.want)
			}
		})
	}
}

// #3992: a feature-planning out-of-scope entry never goes onto its own parent,
// however open the parent is: the parent is not even asked.
func TestMaterialize_PlanningRecordNeverAppendsToParent(t *testing.T) {
	f := newFake()
	f.bodies[42] = "## Summary\n\nThe parent\n"
	res, err := Materialize(context.Background(), reviewCapture(t, "feature-planning", "Out of scope: rework the waiter"), fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if it := res.Items[0]; it.Outcome != OutcomeFiled || it.IssueNumber == 42 || f.parentCalls != 0 || len(f.created) != 1 {
		t.Fatalf("item=%+v parentCalls=%d created=%d, want filed on its own", it, f.parentCalls, len(f.created))
	}
	if strings.Contains(f.bodies[42], "## Part") {
		t.Fatalf("planning record appended to the parent:\n%s", f.bodies[42])
	}
}

// #3992: a failed append to the parent stops the run with the error, and the
// record is left undecided, so it stays in the capture.
func TestMaterialize_ParentAppendErrorStopsTheRun(t *testing.T) {
	f := newFake()
	f.appendErr = errors.New("edit refused")
	res, err := Materialize(context.Background(), reviewCapture(t, reviewProducer, "Waiter ignores the ceiling"), fileGate, true, Tracking{}, f)
	if err == nil || !strings.Contains(err.Error(), "to #42: edit refused") {
		t.Fatalf("err = %v, want the append error", err)
	}
	if len(res.Items) != 1 || res.Consumed(res.Items[0].ID) || res.Items[0].Detail != "edit refused" || len(f.created) != 0 {
		t.Fatalf("items=%+v created=%d, want one undecided item carrying the error", res.Items, len(f.created))
	}
}

// #4314: a run's findings for one parent are appended in one call, each as its
// own part; a near-duplicate among them adds a comment, not a part.
func TestMaterialize_AppendsAParentsFindingsTogether(t *testing.T) {
	f := newFake()
	f.bodies[42] = "## Summary\n\nThe parent\n"
	c := reviewCapture(t, reviewProducer, "Waiter ignores the ceiling", "Lock leaks on panic",
		"waiter ignores the ceiling", "Missing audit entry")
	res, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.appends[42], []int{3}) || len(f.created) != 0 || len(f.comments[42]) != 1 {
		t.Fatalf("appends=%v created=%d comments=%v, want one call with 3 records and one comment",
			f.appends, len(f.created), f.comments)
	}
	for i, want := range []struct{ outcome, detail string }{
		{OutcomeFolded, "appended as Part B of parent #42"},
		{OutcomeFolded, "appended as Part C of parent #42"},
		{OutcomeDeduped, "duplicates " + res.Items[0].ID + " in this batch"},
		{OutcomeFolded, "appended as Part D of parent #42"},
	} {
		it := res.Items[i]
		if it.ID != c.Records[i].ID || it.Outcome != want.outcome || it.Detail != want.detail ||
			it.IssueNumber != 42 || !res.Consumed(it.ID) {
			t.Errorf("item %d = %+v, want %+v", i, it, want)
		}
		if has := strings.Contains(f.bodies[42], Marker(c.Records[i])); has != (want.outcome == OutcomeFolded) {
			t.Errorf("item %d: marker in the parent's body = %v", i, has)
		}
	}
}

// #4314: when the one edit fails, every record of the batch, its near-duplicate
// included, stays undecided with the error, and nothing is commented or filed.
func TestMaterialize_FailedAppendDecidesNothingInTheBatch(t *testing.T) {
	f := newFake()
	f.appendErr = errors.New("edit refused")
	c := captureWith(t, func(i int, rec *discoveredwork.Record) {
		if i < 3 {
			rec.SourceStage = producerPrefix + "security-audit"
		}
	}, "Waiter ignores the ceiling", "Lock leaks on panic", "waiter ignores the ceiling", "Unrelated new work")
	res, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
	if err == nil || len(res.Items) != 4 {
		t.Fatalf("err=%v items=%+v", err, res.Items)
	}
	for i, it := range res.Items {
		if res.Consumed(it.ID) || it.Status != StatusSkipped {
			t.Errorf("item %d = %+v, want undecided", i, it)
		}
		if i < 3 && (it.Detail != "edit refused" || !strings.Contains(err.Error(), it.ID)) {
			t.Errorf("item %d = %+v, want the error in it and its id in %q", i, it, err)
		}
	}
	if len(f.comments) != 0 || len(f.created) != 0 {
		t.Fatalf("comments=%v created=%d, want neither", f.comments, len(f.created))
	}
}

// #4314: records folding into different issues are appended in one call each.
func TestMaterialize_AppendsOncePerTarget(t *testing.T) {
	f := newFake()
	f.bodies[60] = "## Summary\n\nWork on x.go\n"
	f.open = []SubsystemCandidate{{Number: 60, URL: "u60", Body: "Work on x.go"}}
	c := captureWith(t, func(i int, rec *discoveredwork.Record) {
		if i%2 == 0 {
			rec.SourceStage = producerPrefix + "security-audit"
		}
	}, "Waiter ignores the ceiling", "Lock leaks on panic", "Missing audit entry", "Rename the flag")
	res, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.appends[42], []int{2}) || !slices.Equal(f.appends[60], []int{2}) || len(f.created) != 0 {
		t.Fatalf("appends=%v created=%d, want one call of 2 for #42 and #60", f.appends, len(f.created))
	}
	for i, num := range []int{42, 60, 42, 60} {
		if it := res.Items[i]; it.Outcome != OutcomeFolded || it.IssueNumber != num {
			t.Errorf("item %d = %+v, want folded into #%d", i, it, num)
		} else if num == 60 && it.URL != "u60" {
			t.Errorf("item %d URL = %q, want the subsystem issue's", i, it.URL)
		}
	}
}

// #4314: a failed edit on one issue leaves the parts already written to another
// folded, and no later issue is touched.
func TestMaterialize_FailedAppendKeepsEarlierTargets(t *testing.T) {
	f := newFake()
	f.appendErrOn = map[int]error{43: errors.New("edit refused")}
	c := reviewCapture(t, producerPrefix+"security-audit", "Waiter ignores the ceiling", "Lock leaks on panic", "Missing audit entry")
	for i := range c.Records {
		c.Records[i].IssueNumber = 42 + i
	}
	res, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
	if err == nil || !strings.Contains(err.Error(), "to #43: edit refused") {
		t.Fatalf("err = %v, want #43's append error", err)
	}
	if len(f.appends[42]) != 1 || len(f.appends[43]) != 1 || len(f.appends[44]) != 0 {
		t.Fatalf("appends = %v, want #42 and #43 only", f.appends)
	}
	for i, consumed := range []bool{true, false, false} {
		if it := res.Items[i]; res.Consumed(it.ID) != consumed {
			t.Errorf("item %d = %+v, want consumed=%v", i, it, consumed)
		}
	}
}

// #4314: when the edit succeeds but a near-duplicate's comment fails, the
// written record is consumed and only the near-duplicate stays.
func TestMaterialize_FailedDuplicateCommentKeepsTheWrittenPart(t *testing.T) {
	f := newFake()
	f.commentErr = errors.New("comment refused")
	c := reviewCapture(t, reviewProducer, "Waiter ignores the ceiling", "waiter ignores the ceiling", "Waiter ignores the ceiling.")
	res, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
	if err == nil || !strings.Contains(err.Error(), "comment refused") {
		t.Fatalf("err = %v, want the comment error", err)
	}
	orig, dup := res.Items[0], res.Items[1]
	if orig.Outcome != OutcomeFolded || !res.Consumed(orig.ID) {
		t.Errorf("original = %+v, want folded and consumed", orig)
	}
	if res.Consumed(dup.ID) || !strings.Contains(dup.Detail, "comment refused") {
		t.Errorf("near-duplicate = %+v, want undecided with the error", dup)
	}
	if later := res.Items[2]; later.Outcome != "" || later.Detail != "" || res.Consumed(later.ID) {
		t.Errorf("later near-duplicate = %+v, want no outcome", later)
	}
}

// nearDups is one finding, then three near-duplicates of it.
var nearDups = []string{"Waiter ignores the ceiling", "waiter ignores the ceiling", "Waiter ignores the ceiling.", "WAITER ignores the ceiling"}

// #4468: a group's near-duplicates share one read of the issue's comments, and
// one whose marker is already in a comment gets no second.
func TestMaterialize_ReadsCommentsOncePerGroup(t *testing.T) {
	for name, tc := range map[string]struct {
		summaries       []string
		commented       int // index of a record already commented on, 0 for none
		reads, comments int
	}{
		"three near-duplicates": {summaries: nearDups, reads: 1, comments: 3},
		"one already commented": {summaries: nearDups, commented: 2, reads: 1, comments: 3},
		"no near-duplicate":     {summaries: []string{"Waiter ignores the ceiling", "Lock leaks on panic"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			c := reviewCapture(t, reviewProducer, tc.summaries...)
			if tc.commented > 0 {
				f.comments[42] = []string{CommentBody(c.Records[tc.commented])}
			}
			res, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
			if err != nil {
				t.Fatal(err)
			}
			if f.commentReads != tc.reads || len(f.comments[42]) != tc.comments {
				t.Errorf("reads=%d comments=%d, want %d and %d", f.commentReads, len(f.comments[42]), tc.reads, tc.comments)
			}
			if tc.reads == 0 {
				return
			}
			for i, it := range res.Items[1:] {
				if it.Outcome != OutcomeDeduped || it.IssueNumber != 42 || !res.Consumed(it.ID) {
					t.Errorf("near-duplicate %d = %+v, want deduped on #42", i+1, it)
				}
				if n := strings.Count(strings.Join(f.comments[42], "\n"), Marker(c.Records[i+1])); n != 1 {
					t.Errorf("near-duplicate %d has %d comments, want 1", i+1, n)
				}
			}
		})
	}
}

// #4468: near-duplicates whose original has no room are the caller's to settle,
// so the group reads no comments for them.
func TestSettle_FullOriginalReadsNoComments(t *testing.T) {
	f := newFake()
	c := reviewCapture(t, reviewProducer, nearDups[:2]...)
	f.full = map[string]bool{c.Records[0].ID: true}
	res := &Result{Items: []Item{{ID: c.Records[0].ID}, {ID: c.Records[1].ID}}}
	g := &foldGroup{num: 42, what: "#42", idxs: []int{0}, dups: []foldDup{{idx: 1, orig: 0}}}
	full, err := g.settle(context.Background(), f, res, map[int]discoveredwork.Record{0: c.Records[0], 1: c.Records[1]})
	if err != nil || !slices.Equal(full, []int{0}) {
		t.Fatalf("full=%v err=%v, want item 0", full, err)
	}
	if f.commentReads != 0 || len(f.comments[42]) != 0 || res.Items[1].Outcome != "" {
		t.Errorf("reads=%d comments=%d item=%+v, want nothing done", f.commentReads, len(f.comments[42]), res.Items[1])
	}
}

// #4468: the shared list includes the comments the group posts, so one marker
// is commented once.
func TestSettle_SameMarkerIsCommentedOnce(t *testing.T) {
	f := newFake()
	c := reviewCapture(t, reviewProducer, nearDups[:2]...)
	orig, dup := c.Records[0], c.Records[1]
	res := &Result{Items: []Item{{ID: orig.ID}, {ID: dup.ID}, {ID: dup.ID}}}
	g := &foldGroup{num: 42, what: "#42", idxs: []int{0}, dups: []foldDup{{idx: 1, orig: 0}, {idx: 2, orig: 0}}}
	if _, err := g.settle(context.Background(), f, res, map[int]discoveredwork.Record{0: orig, 1: dup, 2: dup}); err != nil {
		t.Fatal(err)
	}
	if f.commentReads != 1 || len(f.comments[42]) != 1 {
		t.Errorf("reads=%d comments=%d, want 1 and 1", f.commentReads, len(f.comments[42]))
	}
	for _, it := range res.Items[1:] {
		if it.Outcome != OutcomeDeduped {
			t.Errorf("item = %+v, want deduped", it)
		}
	}
}

// #4468: a failed comment read posts nothing and decides no near-duplicate; the
// part already written stays.
func TestMaterialize_FailedCommentReadKeepsTheNearDuplicates(t *testing.T) {
	f := newFake()
	f.commentReadErr = errors.New("comments unreadable")
	res, err := Materialize(context.Background(), reviewCapture(t, reviewProducer, nearDups...), fileGate, true, Tracking{}, f)
	if !errors.Is(err, f.commentReadErr) {
		t.Fatalf("err = %v, want the read error", err)
	}
	if len(f.comments[42]) != 0 || res.Items[0].Outcome != OutcomeFolded {
		t.Errorf("comments=%d original=%+v, want none and folded", len(f.comments[42]), res.Items[0])
	}
	for i, it := range res.Items[1:] {
		if it.Outcome != "" || res.Consumed(it.ID) || strings.Contains(it.Detail, "comments unreadable") != (i == 0) {
			t.Errorf("near-duplicate %d = %+v, want undecided, the error on the first only", i+1, it)
		}
	}
}

// #4475: near-duplicates of the records filed as one new issue share one read
// of its comments, and each issue filed gets its own. newFake numbers the
// issues it creates from #101.
func TestMaterialize_ReadsCommentsOncePerFiledIssue(t *testing.T) {
	two := []string{"Waiter ignores the ceiling", "Lock leaks on panic", "waiter ignores the ceiling", "lock leaks on panic"}
	for name, tc := range map[string]struct {
		capture   func(*testing.T, ...string) *discoveredwork.Capture
		summaries []string
		commented int         // index of a record already commented on, 0 for none
		dups      map[int]int // near-duplicate -> its original
		reads     int
		comments  map[int]int // issue -> comments on it afterwards
	}{
		"three near-duplicates": {capture: capture, summaries: nearDups,
			dups: map[int]int{1: 0, 2: 0, 3: 0}, reads: 1, comments: map[int]int{101: 3}},
		"one already commented": {capture: capture, summaries: nearDups, commented: 2,
			dups: map[int]int{1: 0, 2: 0, 3: 0}, reads: 1, comments: map[int]int{101: 3}},
		"originals combined into one issue": {capture: capture, summaries: two,
			dups: map[int]int{2: 0, 3: 1}, reads: 1, comments: map[int]int{101: 2}},
		"originals in separate issues": {capture: captureRuns, summaries: two,
			dups: map[int]int{2: 0, 3: 1}, reads: 2, comments: map[int]int{101: 1, 102: 1}},
		"no near-duplicate": {capture: capture, summaries: two[:2], comments: map[int]int{101: 0}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			c := tc.capture(t, tc.summaries...)
			if tc.commented > 0 {
				f.comments[101] = []string{CommentBody(c.Records[tc.commented])}
			}
			res, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
			if err != nil {
				t.Fatal(err)
			}
			if f.commentReads != tc.reads || len(f.created) != len(tc.comments) {
				t.Errorf("reads=%d created=%d, want %d and %d", f.commentReads, len(f.created), tc.reads, len(tc.comments))
			}
			for num, want := range tc.comments {
				if len(f.comments[num]) != want {
					t.Errorf("#%d has %d comments, want %d", num, len(f.comments[num]), want)
				}
			}
			for i, o := range tc.dups {
				it, orig := res.Items[i], res.Items[o]
				if it.Outcome != OutcomeDeduped || it.IssueNumber != orig.IssueNumber ||
					it.Detail != batchDupDetail(orig.ID) || !res.Consumed(it.ID) {
					t.Errorf("near-duplicate %d = %+v, want deduped onto %+v", i, it, orig)
				}
				if n := strings.Count(strings.Join(f.comments[orig.IssueNumber], "\n"), Marker(c.Records[i])); n != 1 {
					t.Errorf("near-duplicate %d has %d comments, want 1", i, n)
				}
			}
		})
	}
}

// #4475: a failed read of a filed issue's comments posts nothing and decides no
// near-duplicate; the issue stays filed.
func TestMaterialize_FailedCommentReadOnFiledIssueKeepsTheNearDuplicates(t *testing.T) {
	f := newFake()
	f.commentReadErr = errors.New("comments unreadable")
	res, err := Materialize(context.Background(), capture(t, nearDups...), fileGate, true, Tracking{}, f)
	if !errors.Is(err, f.commentReadErr) {
		t.Fatalf("err = %v, want the read error", err)
	}
	if orig := res.Items[0]; len(f.comments[101]) != 0 || orig.Outcome != OutcomeFiled || !res.Consumed(orig.ID) {
		t.Errorf("comments=%d original=%+v, want none and filed", len(f.comments[101]), orig)
	}
	for i, it := range res.Items[1:] {
		if it.Outcome != "" || res.Consumed(it.ID) || strings.Contains(it.Detail, "comments unreadable") != (i == 0) {
			t.Errorf("near-duplicate %d = %+v, want undecided, the error on the first only", i+1, it)
		}
	}
}

// #4314: a record the issue already carries is reported as already a part,
// beside the parts the same edit adds. The parent's body is unreadable at
// first, so the marker is only seen by the append.
func TestMaterialize_CarriedRecordAmongNewParts(t *testing.T) {
	c := reviewCapture(t, reviewProducer, "Waiter ignores the ceiling", "Lock leaks on panic", "Missing audit entry")
	f := &lateMarkerFiler{fakeFiler: newFake()}
	f.bodies[42] = "The parent\n\n" + Marker(c.Records[1]) + "\n"
	f.bodyErr = errors.New("unreadable")
	res, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"appended as Part B of parent #42", "already a part of parent #42", "appended as Part C of parent #42"} {
		if it := res.Items[i]; it.Outcome != OutcomeFolded || it.Detail != want {
			t.Errorf("item %d = %+v, want folded, %q", i, it, want)
		}
	}
}

// lateMarkerFiler finds no marker before the append reads the body.
type lateMarkerFiler struct{ *fakeFiler }

func (*lateMarkerFiler) FindByMarker(context.Context, string) (Found, error) { return Found{}, nil }

// #4314: findings the parent has no room for are filed together as one issue
// and consumed, beside the one that fit.
func TestMaterialize_FilesWhatTheParentHasNoRoomFor(t *testing.T) {
	f := newFake()
	c := reviewCapture(t, reviewProducer, "Waiter ignores the ceiling", "Lock leaks on panic", "Missing audit entry")
	f.full = map[string]bool{c.Records[1].ID: true, c.Records[2].ID: true}
	res, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.created) != 1 || !slices.Equal(f.appends[42], []int{3}) {
		t.Fatalf("created=%d appends=%v, want one issue and one append call", len(f.created), f.appends)
	}
	for i, want := range []string{OutcomeFolded, OutcomeFiled, OutcomeFolded} {
		it := res.Items[i]
		if it.Outcome != want || (it.IssueNumber == 42) != (i == 0) || !res.Consumed(it.ID) {
			t.Errorf("item %d = %+v, want %s and consumed, on #42 only for item 0", i, it, want)
		}
	}
	if a, b := res.Items[1].IssueNumber, res.Items[2].IssueNumber; a != b {
		t.Errorf("full records filed as #%d and #%d, want one issue", a, b)
	}
}

// #4314: a near-duplicate of a full record is commented on the issue that
// files the record, not on the full one, also when the full record itself
// repeats a record already queued for filing.
func TestMaterialize_FullRecordsDuplicatesFollowIt(t *testing.T) {
	for name, tc := range map[string]struct {
		producer func(i int) bool // records that go to the parent
		want     string
		orig     int // the item that is filed
	}{
		"filed itself":             {func(int) bool { return true }, "filed,deduped,deduped", 0},
		"repeats a queued record":  {func(i int) bool { return i > 0 }, "filed,deduped,deduped", 0},
		"queued record comes last": {func(i int) bool { return i < 2 }, "deduped,deduped,filed", 2},
	} {
		t.Run(name, func(t *testing.T) {
			c := captureWith(t, func(i int, rec *discoveredwork.Record) {
				if tc.producer(i) {
					rec.SourceStage = producerPrefix + "security-audit"
				}
			}, "Waiter ignores the ceiling", "waiter ignores the ceiling", "Waiter ignores the ceiling!")
			f := newFake()
			f.full = map[string]bool{}
			for _, rec := range c.Records {
				f.full[rec.ID] = true
			}
			res, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(outcomes(res), ","); got != tc.want {
				t.Fatalf("outcomes = %s, want %s", got, tc.want)
			}
			num := res.Items[tc.orig].IssueNumber
			if len(f.created) != 1 || len(f.comments[num]) != 2 || len(f.comments[42]) != 0 {
				t.Fatalf("created=%d comments=%v, want both comments on #%d", len(f.created), f.comments, num)
			}
			for i, it := range res.Items {
				if it.IssueNumber != num || !res.Consumed(it.ID) {
					t.Errorf("item %d = %+v, want #%d and consumed", i, it, num)
				}
				if i != tc.orig && it.Detail != batchDupDetail(res.Items[tc.orig].ID) {
					t.Errorf("item %d detail = %q, want the filed record named", i, it.Detail)
				}
			}
		})
	}
}

// #4314: full records count against the cap in capture order; one past it is
// refused and stays in the capture.
func TestMaterialize_FullRecordPastTheCapIsRefused(t *testing.T) {
	c := captureWith(t, func(i int, rec *discoveredwork.Record) {
		run := []string{"run-1", "run-2", "run-2"}[i]
		rec.RunID = &run
		if i != 1 {
			rec.SourceStage = producerPrefix + "security-audit"
		}
	}, "Waiter ignores the ceiling", "Rename the flag", "Lock leaks on panic")
	f := newFake()
	f.full = map[string]bool{c.Records[0].ID: true, c.Records[2].ID: true}
	gate := fileGate
	gate.Cap = 1
	res, err := Materialize(context.Background(), c, gate, true, Tracking{}, f)
	if !IsCapRefusal(err) {
		t.Fatalf("err = %v, want a cap refusal", err)
	}
	if got := strings.Join(outcomes(res), ","); got != "filed,refused,refused" {
		t.Fatalf("outcomes = %s, want the first record filed and the rest refused", got)
	}
	if len(f.created) != 1 || res.Consumed(res.Items[2].ID) {
		t.Fatalf("created=%d item=%+v, want the refused record kept", len(f.created), res.Items[2])
	}
}

// #4314: in one batch, a written record's near-duplicate is commented on the
// parent and a full record's on the issue that files it.
func TestMaterialize_MixedBatchSplitsItsDuplicates(t *testing.T) {
	c := reviewCapture(t, reviewProducer, "Waiter ignores the ceiling", "Lock leaks on panic",
		"waiter ignores the ceiling", "lock leaks on panic")
	f := newFake()
	f.full = map[string]bool{c.Records[1].ID: true}
	res, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(outcomes(res), ","); got != "folded,filed,deduped,deduped" {
		t.Fatalf("outcomes = %s", got)
	}
	filed := res.Items[1].IssueNumber
	if res.Items[2].IssueNumber != 42 || res.Items[3].IssueNumber != filed ||
		len(f.comments[42]) != 1 || len(f.comments[filed]) != 1 {
		t.Fatalf("items=%+v comments=%v, want one comment on #42 and one on #%d", res.Items, f.comments, filed)
	}
}

// #4314: a near-duplicate whose comment on the newly filed issue fails stays
// in the capture; the record that was filed leaves it.
func TestMaterialize_FailedCommentOnFiledIssueKeepsTheDuplicate(t *testing.T) {
	f := newFake()
	f.commentErr = errors.New("comment refused")
	res, err := Materialize(context.Background(), capture(t, "Waiter ignores the ceiling", "waiter ignores the ceiling"),
		fileGate, true, Tracking{}, f)
	if err == nil || !strings.Contains(err.Error(), "comment refused") {
		t.Fatalf("err = %v, want the comment error", err)
	}
	if !res.Consumed(res.Items[0].ID) || res.Consumed(res.Items[1].ID) {
		t.Fatalf("items = %+v, want only the filed record consumed", res.Items)
	}
}

// titleErrOnFiler fails the title lookup of one title only.
type titleErrOnFiler struct {
	*fakeFiler
	title string
}

func (f *titleErrOnFiler) FindOpenByTitle(ctx context.Context, title string) (int, string, error) {
	if title == f.title {
		return 0, "", errors.New("search down")
	}
	return f.fakeFiler.FindOpenByTitle(ctx, title)
}

// #4314: a later record's lookup error leaves the queued parts unwritten and
// their records undecided.
func TestMaterialize_LookupErrorLeavesQueuedPartsUnwritten(t *testing.T) {
	f := &titleErrOnFiler{newFake(), "Lock leaks on panic"}
	res, err := Materialize(context.Background(), reviewCapture(t, reviewProducer, "Waiter ignores the ceiling", "Lock leaks on panic"),
		fileGate, true, Tracking{}, f)
	if err == nil || !strings.Contains(err.Error(), "search down") {
		t.Fatalf("err = %v, want the lookup error", err)
	}
	if len(f.appends) != 0 || len(res.Items) != 1 || res.Consumed(res.Items[0].ID) {
		t.Fatalf("appends=%v items=%+v, want nothing written or consumed", f.appends, res.Items)
	}
}
