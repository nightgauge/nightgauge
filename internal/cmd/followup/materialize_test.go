package followup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/cmd/discoveredwork"
	"github.com/nightgauge/nightgauge/internal/filing"
)

type created struct{ title, body, typ, priority, size string }

type fakeFiler struct {
	bodies   map[int]string   // issue number -> body (marker search)
	titles   map[string]int   // normalized open title -> number
	comments map[int][]string // issue number -> comments
	created  []created
	calls    int
	next     int
	// open is the open issues FindOpenInSubsystem picks from; components
	// are the parent's component labels.
	open       []SubsystemCandidate
	components []string
	// sub, when set, is the Subsystem FindOpenInSubsystem picks with (its
	// Parent and Files are filled per call).
	sub *Subsystem
	// closed are issue numbers whose state is closed; criteria are unchecked
	// parent criteria by issue number.
	closed   map[int]bool
	criteria map[int][]string
	// bodyErr, when set, fails ParentBody.
	bodyErr error
	// dedup are extra open discovered-work issues; dedupCalls and since record
	// OpenDiscoveredWork's calls.
	dedup      []DedupCandidate
	dedupCalls int
	since      time.Time
	// openTitles are open issues by normalized title that FindOpenByTitle
	// matches, marked or not, any age; titleCalls counts its calls.
	openTitles map[string]int
	titleCalls int
	titleErr   error
	subCalls   int
	// untrusted are issue numbers CandidateTrusted rejects; trustCalls
	// counts its calls (#3712).
	untrusted  map[int]bool
	trustCalls int
}

func newFake() *fakeFiler {
	return &fakeFiler{bodies: map[int]string{}, titles: map[string]int{}, openTitles: map[string]int{}, comments: map[int][]string{}, untrusted: map[int]bool{}, next: 100}
}

func (f *fakeFiler) FindByMarker(_ context.Context, marker string) (Found, error) {
	f.calls++
	for n, b := range f.bodies {
		if strings.Contains(b, marker) {
			return Found{Number: n, Closed: f.closed[n]}, nil
		}
	}
	return Found{}, nil
}

// ParentBody is n's body, then its criteria as unchecked boxes.
func (f *fakeFiler) ParentBody(_ context.Context, n int) (string, error) {
	if f.bodyErr != nil {
		return "", f.bodyErr
	}
	body := f.bodies[n]
	for _, c := range f.criteria[n] {
		body += "\n- [ ] " + c
	}
	return body, nil
}

// OpenDiscoveredWork is every title in f.titles, naming capture's x.go, then
// f.dedup.
func (f *fakeFiler) OpenDiscoveredWork(_ context.Context, since time.Time) ([]DedupCandidate, error) {
	f.calls++
	f.dedupCalls++
	f.since = since
	var out []DedupCandidate
	for t, n := range f.titles {
		out = append(out, DedupCandidate{Number: n, Title: t, FirstPath: "x.go"})
	}
	return append(out, f.dedup...), nil
}

func (f *fakeFiler) CandidateTrusted(_ context.Context, n int) bool {
	f.trustCalls++
	return !f.untrusted[n]
}

func (f *fakeFiler) FindOpenByTitle(_ context.Context, title string) (int, string, error) {
	f.calls++
	f.titleCalls++
	if f.titleErr != nil {
		return 0, "", f.titleErr
	}
	n := f.openTitles[NormalizeTitle(title)]
	if n == 0 {
		return 0, "", nil
	}
	return n, fmt.Sprintf("u%d", n), nil
}

func (f *fakeFiler) HasComment(_ context.Context, n int, marker string) (bool, error) {
	f.calls++
	for _, c := range f.comments[n] {
		if strings.Contains(c, marker) {
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeFiler) AddComment(_ context.Context, n int, body string) error {
	f.calls++
	f.comments[n] = append(f.comments[n], body)
	return nil
}

func (f *fakeFiler) CreateIssue(_ context.Context, title, body, typ, pri, size string) (int, string, error) {
	f.calls++
	f.next++
	f.bodies[f.next] = body
	f.titles[NormalizeTitle(title)] = f.next
	f.created = append(f.created, created{title, body, typ, pri, size})
	return f.next, "", nil
}

func (f *fakeFiler) FindOpenInSubsystem(_ context.Context, parent int, files []string, priority string) (int, string, error) {
	f.calls++
	f.subCalls++
	sub := Subsystem{Components: f.components}
	if f.sub != nil {
		sub = *f.sub
	}
	sub.Parent, sub.Files = parent, files
	n, url := PickSubsystemIssue(sub, f.open)
	for _, c := range f.open {
		if c.Number == n && Outranks(priority, c.Priority) {
			return 0, "", nil
		}
	}
	return n, url, nil
}

func (f *fakeFiler) AppendPart(_ context.Context, n int, rec discoveredwork.Record) (string, error) {
	f.calls++
	body, label, _ := AppendPartToBody(f.bodies[n], rec)
	f.bodies[n] = body
	return label, nil
}

var fileGate = filing.Gate{Mode: filing.ModeFile, Cap: 10}

func capture(t *testing.T, summaries ...string) *discoveredwork.Capture {
	t.Helper()
	dir := t.TempDir()
	run := "run-1"
	for _, s := range summaries {
		rec := discoveredwork.Record{
			Summary: s, Evidence: []string{"seen at x.go:1"}, SourceStage: "feature-dev",
			IssueNumber: 42, RunID: &run, SuggestedType: "bug", SuggestedPriority: "high",
			SuggestedSize: "S", CandidateTargetFiles: []string{"x.go"},
		}
		if _, _, err := discoveredwork.Append(dir, rec, time.Unix(0, 0)); err != nil {
			t.Fatal(err)
		}
	}
	c, err := discoveredwork.Load(dir, 42)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func outcomes(r *Result) []string {
	var out []string
	for _, it := range r.Items {
		out = append(out, it.Outcome)
	}
	return out
}

func TestMaterialize_FilesWithBoardFieldsAndProvenance(t *testing.T) {
	f := newFake()
	res, err := Materialize(context.Background(), capture(t, "Fix the thing"), fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.created) != 1 {
		t.Fatalf("created %d", len(f.created))
	}
	c := f.created[0]
	if c.typ != "bug" || c.priority != "high" || c.size != "S" {
		t.Fatalf("board fields = %+v", c)
	}
	if !strings.Contains(c.body, "Discovered in #42 (run run-1, stage feature-dev)") ||
		!strings.Contains(c.body, "<!-- discovered-work: id=dw-") {
		t.Fatalf("body missing provenance/marker:\n%s", c.body)
	}
	if !res.Consumed(res.Items[0].ID) || res.Items[0].Outcome != OutcomeFiled {
		t.Fatalf("items = %+v", res.Items)
	}
}

func TestMaterialize_DedupAgainstOpenBacklog_CommentsInsteadOfCreating(t *testing.T) {
	f := newFake()
	f.titles[NormalizeTitle("fix  the THING")] = 7
	res, err := Materialize(context.Background(), capture(t, "Fix the thing"), fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.created) != 0 || len(f.comments[7]) != 1 || res.Items[0].Outcome != OutcomeDeduped {
		t.Fatalf("created=%d comments=%v items=%+v", len(f.created), f.comments, res.Items)
	}
	// A second pass does not comment twice.
	if _, err := Materialize(context.Background(), capture(t, "Fix the thing"), fileGate, true, Tracking{}, f); err != nil {
		t.Fatal(err)
	}
	if len(f.comments[7]) != 1 {
		t.Fatalf("comments = %d, want 1", len(f.comments[7]))
	}
}

// An open issue with no discovered-work marker, or one older than the 14-day
// backlog window, is outside OpenDiscoveredWork (empty here); an exact title
// match on it is still a duplicate, and it wins over a same-subsystem fold
// (#3711).
func TestMaterialize_ExactTitleOnAnyOpenIssue_Dedups(t *testing.T) {
	f := newFake()
	f.openTitles[NormalizeTitle("Fix the  THING")] = 9
	res, err := Materialize(context.Background(), capture(t, "fix the thing"), fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	it := res.Items[0]
	if len(f.created) != 0 || len(f.comments[9]) != 1 || it.Outcome != OutcomeDeduped ||
		it.IssueNumber != 9 || it.URL != "u9" || it.Status != StatusDuplicateOf(9) ||
		f.subCalls != 0 {
		t.Fatalf("created=%d comments=%v item=%+v", len(f.created), f.comments, it)
	}
}

func TestMaterialize_TitleLookupError_Aborts(t *testing.T) {
	f := newFake()
	f.titleErr = errors.New("search down")
	_, err := Materialize(context.Background(), capture(t, "fix the thing"), fileGate, true, Tracking{}, f)
	if err == nil || !strings.Contains(err.Error(), "title dedup lookup") || len(f.created) != 0 {
		t.Fatalf("err=%v created=%d", err, len(f.created))
	}
}

// A backlog similarity hit is decided as before: the title lookup is not
// consulted (#3711 AC 4).
func TestMaterialize_BacklogHitSkipsTitleLookup(t *testing.T) {
	f := newFake()
	f.titles[NormalizeTitle("Fix the thing")] = 7
	f.openTitles[NormalizeTitle("Fix the thing")] = 9
	res, err := Materialize(context.Background(), capture(t, "Fix the thing"), fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if res.Items[0].IssueNumber != 7 || f.titleCalls != 0 {
		t.Fatalf("item=%+v titleCalls=%d", res.Items[0], f.titleCalls)
	}
}

func TestMaterialize_NoTitleHit_StillFiles(t *testing.T) {
	f := newFake()
	f.openTitles[NormalizeTitle("something else")] = 9
	res, err := Materialize(context.Background(), capture(t, "Fix the thing"), fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.created) != 1 || res.Items[0].Outcome != OutcomeFiled || f.titleCalls != 1 {
		t.Fatalf("created=%d item=%+v titleCalls=%d", len(f.created), res.Items[0], f.titleCalls)
	}
}

func TestMaterialize_PerRunCap_RefusesLoudly(t *testing.T) {
	f := newFake()
	gate := filing.Gate{Mode: filing.ModeFile, Cap: 2}
	res, err := Materialize(context.Background(), capture(t, "one", "two", "three"), gate, true, Tracking{}, f)
	var ce *filing.CapError
	if !errors.As(err, &ce) || !strings.Contains(err.Error(), "refused: 1 of 3") {
		t.Fatalf("err = %v", err)
	}
	if len(f.created) != 2 || res.Refused != 1 {
		t.Fatalf("created=%d refused=%d", len(f.created), res.Refused)
	}
	last := res.Items[2]
	if last.Outcome != OutcomeRefused || res.Consumed(last.ID) {
		t.Fatalf("refused record must stay in the capture: %+v", last)
	}
}

func TestMaterialize_KillSwitchOff_FilesNothing(t *testing.T) {
	dir := t.TempDir()
	if err := writeFile(dir, "follow_up_filing:\n  enabled: false\n  mode: file\n"); err != nil {
		t.Fatal(err)
	}
	f := newFake()
	res, err := Materialize(context.Background(), capture(t, "a", "b"), filing.ResolveGate(dir), true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if f.calls != 0 || !res.ReportOnly || !strings.Contains(res.Reason, "kill switch") {
		t.Fatalf("calls=%d res=%+v", f.calls, res)
	}
}

func TestMaterialize_MissingConfig_FailsClosed(t *testing.T) {
	f := newFake()
	res, err := Materialize(context.Background(), capture(t, "a"), filing.ResolveGate(t.TempDir()), true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if f.calls != 0 || !res.ReportOnly || !strings.Contains(res.Reason, "fail closed") {
		t.Fatalf("calls=%d res=%+v", f.calls, res)
	}
}

func TestMaterialize_ReportOnly_EmitsListNoMutations(t *testing.T) {
	f := newFake()
	gate := filing.Gate{Mode: filing.ModeReport, Cap: 10}
	res, err := Materialize(context.Background(), capture(t, "a", "b"), gate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if f.calls != 0 || strings.Join(outcomes(res), ",") != "would-file,would-file" {
		t.Fatalf("calls=%d outcomes=%v", f.calls, outcomes(res))
	}
	for _, it := range res.Items {
		if !res.Consumed(it.ID) {
			t.Fatalf("reported record %s not consumed", it.ID)
		}
	}
}

func TestMaterialize_UntrustedAuthor_ReportsOnly(t *testing.T) {
	f := newFake()
	res, err := Materialize(context.Background(), capture(t, "a"), fileGate, false, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if f.calls != 0 || !res.ReportOnly || !strings.Contains(res.Reason, "not trusted") {
		t.Fatalf("calls=%d res=%+v", f.calls, res)
	}
	allow := fileGate
	allow.AllowUntrusted = true
	if _, err := Materialize(context.Background(), capture(t, "a"), allow, false, Tracking{}, f); err != nil || len(f.created) != 1 {
		t.Fatalf("allow_untrusted_authors did not file: err=%v created=%d", err, len(f.created))
	}
}

func TestMaterialize_Idempotent_SecondRunCreatesNothing(t *testing.T) {
	f := newFake()
	c := capture(t, "alpha", "beta")
	if _, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f); err != nil {
		t.Fatal(err)
	}
	// Make the title dedup unable to help: only the marker can stop a duplicate.
	f.titles = map[string]int{}
	res, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.created) != 2 || strings.Join(outcomes(res), ",") != "already-exists,already-exists" {
		t.Fatalf("created=%d outcomes=%v", len(f.created), outcomes(res))
	}
}

func TestMaterialize_ZeroRecords_SilentNoOp(t *testing.T) {
	f := newFake()
	for _, c := range []*discoveredwork.Capture{nil, {SchemaVersion: "1.0", IssueNumber: 42, Records: []discoveredwork.Record{}}} {
		res, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
		if err != nil || len(res.Items) != 0 || f.calls != 0 {
			t.Fatalf("err=%v items=%d calls=%d", err, len(res.Items), f.calls)
		}
	}
}

func TestMaterialize_InvalidRecordKept(t *testing.T) {
	f := newFake()
	c := capture(t, "ok")
	bad := c.Records[0]
	bad.SuggestedType = "epic"
	bad.ID = "dw-000000000000"
	c.Records = append(c.Records, bad)
	res, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if res.Items[1].Outcome != OutcomeInvalid || res.Consumed(bad.ID) || len(f.created) != 1 {
		t.Fatalf("items=%+v created=%d", res.Items, len(f.created))
	}
}

func TestBody_UntrustedTextStaysFenced(t *testing.T) {
	c := capture(t, "x")
	rec := c.Records[0]
	rec.Evidence = []string{"```\n@everyone <img src=x>"}
	body := Body(rec)
	if strings.Contains(body, "```\n@everyone") {
		t.Fatalf("evidence escaped its fence:\n%s", body)
	}
}

func writeFile(dir, body string) error {
	if err := os.MkdirAll(filepath.Join(dir, ".nightgauge"), 0o755); err != nil {
		return err
	}
	return os.WriteFile(filing.ConfigPath(dir), []byte(body), 0o644)
}

func TestMaterialize_DedupAgainstOpenBacklog_SimilarTitle(t *testing.T) {
	for name, tc := range map[string]struct {
		cand  DedupCandidate
		dedup bool
	}{
		"near-identical, same path":  {DedupCandidate{Number: 9, Title: "Fix the `thing` in parser (#3629)", FirstPath: "x.go"}, true},
		"near-miss below threshold":  {DedupCandidate{Number: 9, Title: "Fix the other parser thing now", FirstPath: "x.go"}, false},
		"same title, different path": {DedupCandidate{Number: 9, Title: "Fix the thing in parser", FirstPath: "y.go"}, false},
		"same title, no path":        {DedupCandidate{Number: 9, Title: "Fix the thing in parser"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			f.dedup = []DedupCandidate{tc.cand}
			res, err := Materialize(context.Background(), capture(t, "Fix the thing in parser."), fileGate, true, Tracking{}, f)
			if err != nil {
				t.Fatal(err)
			}
			it := res.Items[0]
			if tc.dedup {
				if it.Outcome != OutcomeDeduped || it.Status != "duplicate-of #9" || len(f.comments[9]) != 1 || len(f.created) != 0 {
					t.Fatalf("want dedup: items=%+v comments=%v created=%d", res.Items, f.comments, len(f.created))
				}
				return
			}
			if it.Outcome != OutcomeFiled || it.Status != "filed" || len(f.comments[9]) != 0 {
				t.Fatalf("want filed: items=%+v comments=%v", res.Items, f.comments)
			}
		})
	}
}

func TestMaterialize_CollapsesDuplicatesInBatch(t *testing.T) {
	f := newFake()
	res, err := Materialize(context.Background(), capture(t, "Fix the thing in parser", "fix the thing in the parser", "Unrelated work"), fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.created) != 2 {
		t.Fatalf("created = %d, want 2", len(f.created))
	}
	orig, dup := res.Items[0], res.Items[1]
	if orig.Status != "filed" || dup.Outcome != OutcomeDeduped || dup.IssueNumber != orig.IssueNumber ||
		dup.Status != fmt.Sprintf("duplicate-of #%d", orig.IssueNumber) || len(f.comments[orig.IssueNumber]) != 1 {
		t.Fatalf("items=%+v comments=%v", res.Items, f.comments)
	}
	if !res.Consumed(dup.ID) {
		t.Fatal("batch duplicate not consumed")
	}
	b, _ := json.Marshal(res)
	if !strings.Contains(string(b), `"status":"duplicate-of #`) || !strings.Contains(string(b), `"status":"filed"`) {
		t.Fatalf("json = %s", b)
	}
}

func TestMaterialize_CapRefusedOriginalRefusesBatchDuplicate(t *testing.T) {
	f := newFake()
	gate := fileGate
	gate.Cap = 1
	res, err := Materialize(context.Background(), capture(t, "Unrelated work", "Fix the thing in parser", "fix the thing in the parser"), gate, true, Tracking{}, f)
	if !IsCapRefusal(err) {
		t.Fatalf("err = %v, want cap refusal", err)
	}
	if res.Items[1].Outcome != OutcomeRefused || res.Items[2].Outcome != OutcomeRefused || res.Refused != 1 ||
		res.Items[2].Status != "skipped" || res.Consumed(res.Items[2].ID) {
		t.Fatalf("items=%+v refused=%d", res.Items, res.Refused)
	}
}

func TestDedupTokensAndSimilarity(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want float64
	}{
		{"Fix `foo` (#12)", "fix foo", 1},
		{"Fix foo in o/r#3 https://github.com/o/r/pull/4", "fix: foo, in!", 1},
		{"a b c d", "a b c e", 0.6},
		{"#1", "#2", 0},
	} {
		if got := TitleSimilarity(tc.a, tc.b); got != tc.want {
			t.Errorf("TitleSimilarity(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestCandidateFilesFirstPath(t *testing.T) {
	rec := discoveredwork.Record{ID: "a", Summary: "s", CandidateTargetFiles: []string{" internal/x.go ", "y.go"}}
	if got := CandidateFilesFirstPath(Body(rec)); got != "internal/x.go" {
		t.Fatalf("got %q", got)
	}
	rec.CandidateTargetFiles = nil
	if got := CandidateFilesFirstPath(Body(rec)); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestMaterialize_DedupWindowAndSingleLoad(t *testing.T) {
	at := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	old := now
	now = func() time.Time { return at }
	t.Cleanup(func() { now = old })
	f := newFake()
	if _, err := Materialize(context.Background(), capture(t, "One thing", "Another job", "Third item"), fileGate, true, Tracking{}, f); err != nil {
		t.Fatal(err)
	}
	if f.dedupCalls != 1 || !f.since.Equal(at.Add(-14*24*time.Hour)) {
		t.Fatalf("calls=%d since=%v", f.dedupCalls, f.since)
	}
}

func TestMaterialize_BestDuplicateAndNoPath(t *testing.T) {
	f := newFake()
	f.dedup = []DedupCandidate{
		{Number: 30, Title: "a b c d e f g x y", FirstPath: "x.go"}, // 0.7
		{Number: 20, Title: "a b c d e f g k x", FirstPath: "x.go"}, // 0.89
		{Number: 10, Title: "a b c d e f g k x", FirstPath: "x.go"}, // 0.89, lower number
	}
	res, err := Materialize(context.Background(), capture(t, "a b c d e f g k"), fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if res.Items[0].IssueNumber != 10 {
		t.Fatalf("items = %+v", res.Items)
	}
	// Exactly at the threshold still deduplicates, and two records naming no
	// path match each other.
	f = newFake()
	f.dedup = []DedupCandidate{{Number: 30, Title: "a b c d e f g x y"}}
	c := capture(t, "a b c d e f g k")
	c.Records[0].CandidateTargetFiles = []string{}
	if res, err = Materialize(context.Background(), c, fileGate, true, Tracking{}, f); err != nil {
		t.Fatal(err)
	}
	if res.Items[0].Status != StatusDuplicateOf(30) {
		t.Fatalf("items = %+v", res.Items)
	}
}

// A backlog with nothing similar costs no trust lookup (#3712).
func TestMaterialize_NoSimilarBacklog_NoTrustCalls(t *testing.T) {
	f := newFake()
	for i := 0; i < 100; i++ {
		f.dedup = append(f.dedup, DedupCandidate{Number: 1000 + i, Title: fmt.Sprintf("unrelated %d", i), FirstPath: "x.go"})
	}
	res, err := Materialize(context.Background(), capture(t, "a b c d e f g k"), fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if f.trustCalls != 0 || res.Items[0].Outcome != OutcomeFiled {
		t.Fatalf("trustCalls=%d items=%+v", f.trustCalls, res.Items)
	}
}

// An untrusted best duplicate falls through to the next trusted one (#2872).
func TestMaterialize_UntrustedBestDuplicate_FallsThrough(t *testing.T) {
	f := newFake()
	f.dedup = []DedupCandidate{
		{Number: 10, Title: "a b c d e f g k x", FirstPath: "x.go"}, // best
		{Number: 30, Title: "a b c d e f g x y", FirstPath: "x.go"}, // next
		{Number: 40, Title: "a b c d e f g y z", FirstPath: "x.go"}, // ranked behind #30
	}
	f.untrusted[10] = true
	res, err := Materialize(context.Background(), capture(t, "a b c d e f g k"), fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if res.Items[0].Status != StatusDuplicateOf(30) || len(f.comments[10]) != 0 || f.trustCalls != 2 {
		t.Fatalf("trustCalls=%d items=%+v", f.trustCalls, res.Items)
	}
}

// With every similar candidate untrusted the record is filed.
func TestMaterialize_AllSimilarUntrusted_Files(t *testing.T) {
	f := newFake()
	f.dedup = []DedupCandidate{{Number: 10, Title: "a b c d e f g k x", FirstPath: "x.go"}}
	f.untrusted[10] = true
	res, err := Materialize(context.Background(), capture(t, "a b c d e f g k"), fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if res.Items[0].Outcome != OutcomeFiled || len(f.comments[10]) != 0 || f.titleCalls != 1 {
		t.Fatalf("titleCalls=%d items=%+v", f.titleCalls, res.Items)
	}
}

func TestCandidateFilesFirstPath_RawBodies(t *testing.T) {
	for body, want := range map[string]string{
		"x\n## Candidate files\n\n```text\n\n a/b.go \n```\n":                                                 "a/b.go",
		"x\n## Candidate files\n\n```text\n```\n":                                                             "",
		"x\n## Candidate files\n\n## Next\nfoo.go\n":                                                          "",
		"x\r\n## Candidate files\r\n\r\n```text\r\na/b.go\r\n```\r\n":                                         "a/b.go",
		"## Evidence\n\nquoted\n## Candidate files\nevil.go\n":                                                "",
		"## Evidence\n\nquoted\n## Candidate files\nevil.go\n\n## Candidate files\n\n```text\nreal.go\n```\n": "real.go",
		"no section": "",
	} {
		if got := CandidateFilesFirstPath(body); got != want {
			t.Errorf("CandidateFilesFirstPath(%q) = %q, want %q", body, got, want)
		}
	}
}

// #3713: two near-duplicate records folding into the same subsystem issue
// append one part; the second is reported deduped against the first.
func TestMaterialize_CollapsesNearDuplicateFolds(t *testing.T) {
	f := newFake()
	f.bodies[60] = "## Summary\n\nWork on x.go\n"
	f.open = []SubsystemCandidate{{Number: 60, Body: "Work on x.go"}}
	c := capture(t, "Fix the thing in parser", "fix the thing in the parser")
	res, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(f.bodies[60], "## Part ") != 1 || len(f.created) != 0 {
		t.Fatalf("want one part and no issue, created=%d:\n%s", len(f.created), f.bodies[60])
	}
	first, dup := res.Items[0], res.Items[1]
	if first.Outcome != OutcomeFolded || dup.Outcome != OutcomeDeduped || dup.IssueNumber != 60 ||
		dup.Detail != "duplicates "+first.ID+" in this batch" {
		t.Fatalf("items = %+v", res.Items)
	}
	if len(f.comments[60]) != 1 || !res.Consumed(first.ID) || !res.Consumed(dup.ID) {
		t.Fatalf("comments=%d, both records must be consumed", len(f.comments[60]))
	}
	again, err := Materialize(context.Background(), c, fileGate, true, Tracking{}, f)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(f.bodies[60], "## Part ") != 1 || len(f.created) != 0 || len(f.comments[60]) != 1 {
		t.Fatalf("re-run added work: items=%+v", again.Items)
	}
	if a, d := again.Items[0], again.Items[1]; a.Outcome != OutcomeAlreadyExists || d.Outcome != OutcomeDeduped ||
		d.IssueNumber != 60 || d.Detail != "duplicates "+a.ID+" in this batch" {
		t.Fatalf("re-run items = %+v", again.Items)
	}
}
