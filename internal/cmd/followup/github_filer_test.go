package followup

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/cmd/discoveredwork"
	"github.com/nightgauge/nightgauge/internal/config"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/github/githubtest"
	"github.com/nightgauge/nightgauge/pkg/types"
)

// countingFiler is a GitHubFiler whose forge reads come from issues and count
// per number (#2872 Part E).
type countingFiler struct {
	*GitHubFiler
	issueReads     map[int]int
	placementReads map[int]int
	edits          map[int]int
	trustReads     map[int]int
	// search maps a query to its hits; untrusted names authors the trust gate
	// refuses.
	search    map[string][]types.Issue
	untrusted map[int]bool
	// placementErr and editErr, when set, fail those calls.
	placementErr, editErr error
}

func newCountingFiler(issues map[int]*types.Issue) *countingFiler {
	c := &countingFiler{
		GitHubFiler: &GitHubFiler{
			owner: "o", repo: "r",
			subs:       map[int]*parentSubsystem{},
			issues:     map[int]*types.Issue{},
			placements: map[int]gh.BoardPlacement{},
			trusted:    map[int]bool{},
		},
		issueReads: map[int]int{}, placementReads: map[int]int{}, edits: map[int]int{},
		trustReads: map[int]int{}, search: map[string][]types.Issue{}, untrusted: map[int]bool{},
	}
	c.searchIssues = func(_ context.Context, q string, _ int) ([]types.Issue, error) {
		return c.search[q], nil
	}
	c.candidateTrusted = func(_ context.Context, n int) bool {
		c.trustReads[n]++
		return !c.untrusted[n]
	}
	byNode := map[string]int{}
	for n, is := range issues {
		byNode[is.NodeID] = n
	}
	c.fetchIssue = func(_ context.Context, n int) (*types.Issue, error) {
		c.issueReads[n]++
		is, ok := issues[n]
		if !ok {
			return nil, errors.New("not found")
		}
		cp := *is
		return &cp, nil
	}
	c.fetchPlacement = func(_ context.Context, n int) (gh.BoardPlacement, error) {
		c.placementReads[n]++
		if c.placementErr != nil {
			return gh.BoardPlacement{}, c.placementErr
		}
		return gh.BoardPlacement{OnBoard: true, Status: "Ready", Priority: "P2"}, nil
	}
	c.editIssue = func(_ context.Context, nodeID, body string) error {
		n := byNode[nodeID]
		c.edits[n]++
		if c.editErr != nil {
			return c.editErr
		}
		issues[n].Body = body
		return nil
	}
	return c
}

func partRecord(id string, issue int) discoveredwork.Record {
	return discoveredwork.Record{
		ID: id, IssueNumber: issue, Summary: "cache the parent reads", Evidence: []string{"x.go:1"},
		SourceStage: "feature-dev", SuggestedType: "chore", SuggestedPriority: "low", SuggestedSize: "S",
	}
}

// TestGitHubFiler_ReadsTheSharedParentOnce: two records with one parent look
// up their markers and the parent's body, and the parent is read once.
func TestGitHubFiler_ReadsTheSharedParentOnce(t *testing.T) {
	recs := []discoveredwork.Record{partRecord("dw-a", 7), partRecord("dw-b", 7)}
	body := Marker(recs[0]) + "\n" + Marker(recs[1]) + "\n- [ ] one criterion\n"
	f := newCountingFiler(map[int]*types.Issue{7: {Number: 7, NodeID: "N7", State: issueOpen, Body: body}})
	ctx := context.Background()
	for _, rec := range recs {
		found, err := f.FindByMarker(ctx, Marker(rec))
		if err != nil {
			t.Fatal(err)
		}
		if found.Number != 7 {
			t.Fatalf("want %s found on #7, got %+v", rec.ID, found)
		}
		got, err := f.ParentBody(ctx, 7)
		if err != nil {
			t.Fatal(err)
		}
		if got != body {
			t.Fatalf("want the parent's body, got %q", got)
		}
	}
	if f.issueReads[7] != 1 {
		t.Fatalf("parent read %d times, want 1", f.issueReads[7])
	}
}

// TestGitHubFiler_ReadsACandidatesPlacementOnce: one candidate (an open epic
// sibling) considered for two records has its board placement read once.
func TestGitHubFiler_ReadsACandidatesPlacementOnce(t *testing.T) {
	f := newCountingFiler(map[int]*types.Issue{
		7: {Number: 7, NodeID: "N7", State: issueOpen, ParentIssueNumber: 1},
		1: {Number: 1, NodeID: "N1", State: issueOpen, SubIssues: []types.SubIssueRef{
			{Number: 7, State: issueOpen}, {Number: 9, State: issueOpen},
		}},
		9: {Number: 9, NodeID: "N9", State: issueOpen, URL: "u9"},
	})
	ctx := context.Background()
	// The marker lookup reads the parent first; the subsystem lookup reuses it.
	if _, err := f.ParentBody(ctx, 7); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		n, _, err := f.FindOpenInSubsystem(ctx, 7, nil, "low")
		if err != nil {
			t.Fatal(err)
		}
		if n != 9 {
			t.Fatalf("want the epic sibling #9 picked, got #%d", n)
		}
	}
	if f.placementReads[9] != 1 {
		t.Fatalf("placement read %d times, want 1", f.placementReads[9])
	}
	for _, n := range []int{7, 1, 9} {
		if f.issueReads[n] != 1 {
			t.Fatalf("#%d read %d times, want 1", n, f.issueReads[n])
		}
	}
}

// TestGitHubFiler_AppendPartsRefreshesTheMemo: AppendParts edits a fresh body,
// not the memoized one, and a later FindByMarker on that issue sees the new
// marker without reading it again.
func TestGitHubFiler_AppendPartsRefreshesTheMemo(t *testing.T) {
	issues := map[int]*types.Issue{7: {Number: 7, NodeID: "N7", State: issueOpen, Body: "# Parent\n"}}
	f := newCountingFiler(issues)
	ctx := context.Background()
	if _, err := f.ParentBody(ctx, 7); err != nil { // memoizes the old body
		t.Fatal(err)
	}
	issues[7].Body = "# Parent\n\nedited by a human\n" // changes after the memo
	rec := partRecord("dw-new", 7)
	parts, err := f.AppendParts(ctx, 7, []discoveredwork.Record{rec})
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 || parts[0].Label == "" {
		t.Fatalf("want a part appended, got %+v", parts)
	}
	if !strings.Contains(issues[7].Body, "edited by a human") {
		t.Fatalf("AppendParts edited a stale body: %q", issues[7].Body)
	}
	found, err := f.FindByMarker(ctx, Marker(rec))
	if err != nil {
		t.Fatal(err)
	}
	if found.Number != 7 {
		t.Fatalf("want the appended marker found on #7, got %+v", found)
	}
	if f.issueReads[7] != 2 || f.edits[7] != 1 {
		t.Fatalf("reads %d edits %d, want 2 and 1", f.issueReads[7], f.edits[7])
	}
}

// TestGitHubFiler_FailedReadIsNotMemoized: an error is returned again by a
// fresh read, never replayed from the memo as an empty issue.
func TestGitHubFiler_FailedReadIsNotMemoized(t *testing.T) {
	f := newCountingFiler(map[int]*types.Issue{})
	for range 2 {
		if _, err := f.ParentBody(context.Background(), 5); err == nil {
			t.Fatal("want an error")
		}
	}
	if f.issueReads[5] != 2 {
		t.Fatalf("reads %d, want 2", f.issueReads[5])
	}
}

// TestGitHubFiler_FailedPlacementIsNotMemoized: a failed placement read is
// returned again by a fresh read, never replayed as an empty placement.
func TestGitHubFiler_FailedPlacementIsNotMemoized(t *testing.T) {
	f := newCountingFiler(map[int]*types.Issue{})
	f.placementErr = errors.New("rate limited")
	for range 2 {
		if _, err := f.placement(context.Background(), 9); err == nil {
			t.Fatal("want the placement error")
		}
	}
	if f.placementReads[9] != 2 {
		t.Fatalf("placement reads %d, want 2", f.placementReads[9])
	}
}

// TestGitHubFiler_FailedEditKeepsTheFreshBody: when the edit fails, the memo
// holds the body AppendParts read, not the parts it failed to write.
func TestGitHubFiler_FailedEditKeepsTheFreshBody(t *testing.T) {
	issues := map[int]*types.Issue{7: {Number: 7, NodeID: "N7", State: issueOpen, Body: "# Parent\n"}}
	f := newCountingFiler(issues)
	f.editErr = errors.New("forbidden")
	recs := []discoveredwork.Record{partRecord("dw-new", 7), partRecord("dw-other", 7)}
	parts, err := f.AppendParts(context.Background(), 7, recs)
	if err == nil || !strings.Contains(err.Error(), "#7") || parts != nil {
		t.Fatalf("want an edit error naming #7 and no parts, got %v, %+v", err, parts)
	}
	for _, rec := range recs {
		if strings.Contains(f.issues[7].Body, Marker(rec)) {
			t.Fatal("the memo claims a part the edit never wrote")
		}
	}
}

// TestGitHubFiler_AppendPartsReadsAndEditsOnce: however many records are
// appended, the issue is read once and edited at most once, and a record the
// body already carries adds no part (#4314).
func TestGitHubFiler_AppendPartsReadsAndEditsOnce(t *testing.T) {
	a, b, c := partRecord("dw-a", 7), partRecord("dw-b", 7), partRecord("dw-c", 7)
	for name, tc := range map[string]struct {
		body  string
		parts []AppendedPart
		edits int
	}{
		"all new":     {"# Parent\n", []AppendedPart{{Label: "B"}, {Label: "C"}, {Label: "D"}}, 1},
		"one carried": {"# Parent\n\n" + Marker(b) + "\n", []AppendedPart{{Label: "B"}, {}, {Label: "C"}}, 1},
		"all carried": {Marker(a) + "\n" + Marker(b) + "\n" + Marker(c) + "\n", make([]AppendedPart, 3), 0},
	} {
		t.Run(name, func(t *testing.T) {
			issues := map[int]*types.Issue{7: {Number: 7, NodeID: "N7", State: issueOpen, Body: tc.body}}
			f := newCountingFiler(issues)
			// The body must be what appending one record at a time renders.
			want := tc.body
			for _, rec := range []discoveredwork.Record{a, b, c} {
				want, _, _ = AppendPartToBody(want, rec)
			}
			parts, err := f.AppendParts(context.Background(), 7, []discoveredwork.Record{a, b, c})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(parts, tc.parts) {
				t.Errorf("parts = %+v, want %+v", parts, tc.parts)
			}
			if f.issueReads[7] != 1 || f.edits[7] != tc.edits {
				t.Errorf("reads %d edits %d, want 1 and %d", f.issueReads[7], f.edits[7], tc.edits)
			}
			if issues[7].Body != want || f.issues[7].Body != want {
				t.Errorf("body:\n%s\nwant:\n%s", issues[7].Body, want)
			}
		})
	}
}

// TestGitHubFiler_AppendPartsBoundsTheBody: a record that would push the body
// past GitHub's limit is left out as Full, and the rest are still written in
// one edit (#4314).
func TestGitHubFiler_AppendPartsBoundsTheBody(t *testing.T) {
	big := func(id string) discoveredwork.Record {
		rec := partRecord(id, 7)
		rec.Evidence = []string{strings.Repeat("e", maxEvidenceRender)}
		return rec
	}
	small := partRecord("dw-small", 7)
	partSize := func(rec discoveredwork.Record) int {
		body, _, _ := AppendPartToBody("x", rec)
		return len(body) - 1
	}
	bigSize := partSize(big("dw-1"))
	if partSize(small) >= bigSize {
		t.Fatal("the small record must be smaller than a big one")
	}
	// fill is a body that leaves room bytes under the limit.
	fill := func(room int) string { return strings.Repeat("x", maxIssueBody-room) }
	full := AppendedPart{Full: true}

	for name, tc := range map[string]struct {
		body  string
		recs  []discoveredwork.Record
		parts []AppendedPart
		edits int
	}{
		"a part that just fits": {fill(bigSize), []discoveredwork.Record{big("dw-1")}, []AppendedPart{{Label: "B"}}, 1},
		"one byte short":        {fill(bigSize - 1), []discoveredwork.Record{big("dw-1")}, []AppendedPart{full}, 0},
		"a later smaller record fits": {fill(bigSize + partSize(small)),
			[]discoveredwork.Record{big("dw-1"), big("dw-2"), small},
			[]AppendedPart{{Label: "B"}, full, {Label: "C"}}, 1},
		"a carried record on an over-limit body": {fill(0) + Marker(small),
			[]discoveredwork.Record{small, big("dw-1")}, []AppendedPart{{}, full}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			issues := map[int]*types.Issue{7: {Number: 7, NodeID: "N7", State: issueOpen, Body: tc.body}}
			f := newCountingFiler(issues)
			parts, err := f.AppendParts(context.Background(), 7, tc.recs)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(parts, tc.parts) {
				t.Errorf("parts = %+v, want %+v", parts, tc.parts)
			}
			if f.issueReads[7] != 1 || f.edits[7] != tc.edits {
				t.Errorf("reads %d edits %d, want 1 and %d", f.issueReads[7], f.edits[7], tc.edits)
			}
			got := issues[7].Body
			if tc.edits == 0 && got != tc.body {
				t.Error("the body changed without an edit")
			}
			if tc.edits > 0 && len(got) > maxIssueBody {
				t.Errorf("body is %d bytes, over the %d limit", len(got), maxIssueBody)
			}
			for i, rec := range tc.recs {
				if strings.Contains(got, Marker(rec)) == tc.parts[i].Full {
					t.Errorf("record %s: Full=%v disagrees with its marker in the body", rec.ID, tc.parts[i].Full)
				}
			}
		})
	}
}

// TestGitHubFiler_AppendPartsReadError: an unreadable issue is never edited.
func TestGitHubFiler_AppendPartsReadError(t *testing.T) {
	f := newCountingFiler(map[int]*types.Issue{})
	parts, err := f.AppendParts(context.Background(), 5, []discoveredwork.Record{partRecord("dw-a", 5)})
	if err == nil || !strings.Contains(err.Error(), "read #5") || parts != nil || len(f.edits) != 0 {
		t.Fatalf("err=%v parts=%+v edits=%v, want a read error naming #5 and no edit", err, parts, f.edits)
	}
}

// TestNewGitHubFiler_WiresTheMemo: the constructor sets every seam and memo
// the methods use, so none is nil in production.
func TestNewGitHubFiler_WiresTheMemo(t *testing.T) {
	g := NewGitHubFiler(nil, "o", "r", 1, gh.OwnerTypeOrg)
	if g.issues == nil || g.placements == nil || g.subs == nil {
		t.Fatal("a memo map is nil")
	}
	if g.trusted == nil {
		t.Fatal("the trust memo is nil")
	}
	if g.fetchIssue == nil || g.fetchPlacement == nil || g.editIssue == nil ||
		g.searchIssues == nil || g.candidateTrusted == nil {
		t.Fatal("a forge seam is nil")
	}
}

// fileMatchFiler is a parent #7 with no labels or epic, and two open issues
// that qualify by naming the record's file: #20 by an untrusted author (the
// lower number, which PickSubsystemIssue prefers among equals) and #30.
func fileMatchFiler(withTrusted bool) *countingFiler {
	issues := map[int]*types.Issue{7: {Number: 7, NodeID: "N7", State: issueOpen}}
	f := newCountingFiler(issues)
	hits := []types.Issue{{Number: 20, URL: "u20", State: issueOpen, Body: "Breaks in internal/x/store.go"}}
	if withTrusted {
		hits = append(hits, types.Issue{Number: 30, URL: "u30", State: issueOpen, Body: "Tidy internal/x/store.go"})
	}
	f.search[`"internal/x/store.go" in:body`] = hits
	f.untrusted[20] = true
	return f
}

// TestGitHubFiler_SubsystemSkipsUntrustedCandidate: a candidate that
// qualifies by file match but whose author fails the trust gate is never
// returned; the next qualifying trusted candidate is (#2872).
func TestGitHubFiler_SubsystemSkipsUntrustedCandidate(t *testing.T) {
	f := fileMatchFiler(true)
	n, url, err := f.FindOpenInSubsystem(context.Background(), 7, []string{"internal/x/store.go"}, "low")
	if err != nil {
		t.Fatal(err)
	}
	if n != 30 || url != "u30" {
		t.Fatalf("picked #%d (%s), want the trusted #30", n, url)
	}
	if f.trustReads[20] != 1 || f.trustReads[30] != 1 {
		t.Fatalf("trust reads = %v, want #20 and #30 once each", f.trustReads)
	}
}

// TestGitHubFiler_SubsystemUntrustedOnlyFilesAlone: when the only qualifying
// candidate is untrusted, nothing is returned, so the record is filed on its
// own.
func TestGitHubFiler_SubsystemUntrustedOnlyFilesAlone(t *testing.T) {
	f := fileMatchFiler(false)
	n, _, err := f.FindOpenInSubsystem(context.Background(), 7, []string{"internal/x/store.go"}, "low")
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("picked the untrusted #%d, want 0", n)
	}
}

// TestGitHubFiler_SubsystemTrustDecidedOncePerRun: two records considering
// the same candidates ask the trust gate about each once.
func TestGitHubFiler_SubsystemTrustDecidedOncePerRun(t *testing.T) {
	f := fileMatchFiler(true)
	for range 2 {
		if n, _, err := f.FindOpenInSubsystem(context.Background(), 7, []string{"internal/x/store.go"}, "low"); err != nil || n != 30 {
			t.Fatalf("n=%d err=%v", n, err)
		}
	}
	if f.trustReads[20] != 1 || f.trustReads[30] != 1 {
		t.Fatalf("trust reads = %v, want one each", f.trustReads)
	}
}

// TestGitHubFiler_SubsystemTrustedPickStillMeetsThePriorityGuard: after the
// untrusted pick is dropped, the trusted one is still refused when the record
// outranks its board Priority, so the record is filed on its own.
func TestGitHubFiler_SubsystemTrustedPickStillMeetsThePriorityGuard(t *testing.T) {
	f := fileMatchFiler(true)
	n, _, err := f.FindOpenInSubsystem(context.Background(), 7, []string{"internal/x/store.go"}, "critical")
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("picked #%d, want 0: a critical record outranks P2", n)
	}
}

// TestGitHubFiler_SubsystemSkipsArchivedCandidate: an issue whose board item is
// archived is never dispatched, so it is never folded into: the next qualifying
// candidate is picked, or the record is filed on its own (#4532).
func TestGitHubFiler_SubsystemSkipsArchivedCandidate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		archived map[int]bool
		want     int
	}{
		{"next candidate picked", map[int]bool{20: true}, 30},
		{"only archived candidates", map[int]bool{20: true, 30: true}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fileMatchFiler(true)
			f.untrusted = map[int]bool{}
			f.fetchPlacement = func(_ context.Context, n int) (gh.BoardPlacement, error) {
				if tc.archived[n] {
					return gh.BoardPlacement{Archived: true}, nil
				}
				return gh.BoardPlacement{OnBoard: true, Status: "Ready", Priority: "P2"}, nil
			}
			n, _, err := f.FindOpenInSubsystem(context.Background(), 7, []string{"internal/x/store.go"}, "low")
			if err != nil {
				t.Fatal(err)
			}
			if n != tc.want {
				t.Fatalf("picked #%d, want #%d", n, tc.want)
			}
		})
	}
}

// TestReviewFiling_UsesResolvedClient (#2837): the parent read goes through
// the client the resolver returns for the capture's repository, not the
// startup client; an empty repo resolves cfg.Owner/cfg.DefaultRepo first.
func TestReviewFiling_UsesResolvedClient(t *testing.T) {
	startup := githubtest.New(t, map[int]githubtest.Issue{42: {}})
	startup.Unreadable = []int{42}
	repoB := githubtest.New(t, map[int]githubtest.Issue{
		42: {Body: "- [ ] Waiter honours the configured ceiling on retry\n"},
	})
	cfg := &config.Config{Owner: githubtest.Owner, DefaultRepo: githubtest.Repo}
	for _, repo := range []string{githubtest.Owner + "/" + githubtest.Repo, ""} {
		var gotOwner, gotRepo string
		resolve := func(_ context.Context, owner, name string) (*gh.Client, error) {
			gotOwner, gotRepo = owner, name
			return repoB.Client(), nil
		}
		res, err := ReviewFiling(startup.Client(), cfg, resolve)(context.Background(), t.TempDir(), repo,
			capture(t, "Waiter honours the configured ceiling on retry"))
		if err != nil {
			t.Fatal(err)
		}
		if gotOwner != githubtest.Owner || gotRepo != githubtest.Repo {
			t.Fatalf("repo %q: resolver called with %s/%s", repo, gotOwner, gotRepo)
		}
		if got := outcomes(res); got[0] != OutcomeTrackedByParent {
			t.Fatalf("repo %q: outcomes = %v, want the resolved client's parent read", repo, got)
		}
	}
}

// TestReviewFiling_NoResolvedClientKeepsStartup: a nil resolver and a
// (nil, nil) one both keep the startup client.
func TestReviewFiling_NoResolvedClientKeepsStartup(t *testing.T) {
	startup := githubtest.New(t, map[int]githubtest.Issue{
		42: {Body: "- [ ] Waiter honours the configured ceiling on retry\n"},
	})
	cfg := &config.Config{Owner: githubtest.Owner, DefaultRepo: githubtest.Repo}
	none := func(context.Context, string, string) (*gh.Client, error) { return nil, nil }
	for name, resolve := range map[string]ClientResolver{"nil": nil, "nil-nil": none} {
		res, err := ReviewFiling(startup.Client(), cfg, resolve)(context.Background(), t.TempDir(), "",
			capture(t, "Waiter honours the configured ceiling on retry"))
		if err != nil {
			t.Fatal(err)
		}
		if got := outcomes(res); got[0] != OutcomeTrackedByParent {
			t.Fatalf("%s: outcomes = %v", name, got)
		}
	}
}

// TestReviewFiling_ResolverErrorFailsFileModeOnly: file mode refuses to file
// under the startup identity; report mode falls back to it.
func TestReviewFiling_ResolverErrorFailsFileModeOnly(t *testing.T) {
	startup := githubtest.New(t, map[int]githubtest.Issue{
		42: {Body: "- [ ] Waiter honours the configured ceiling on retry\n"},
	})
	cfg := &config.Config{Owner: githubtest.Owner, DefaultRepo: githubtest.Repo, ProjectNumber: 1}
	failing := func(context.Context, string, string) (*gh.Client, error) { return nil, errors.New("no token") }
	file := ReviewFiling(startup.Client(), cfg, failing)
	capt := capture(t, "Waiter honours the configured ceiling on retry")

	res, err := file(context.Background(), t.TempDir(), "", capt)
	if err != nil {
		t.Fatalf("report mode: %v", err)
	}
	if got := outcomes(res); got[0] != OutcomeTrackedByParent {
		t.Fatalf("report mode outcomes = %v", got)
	}

	workdir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workdir, ".nightgauge"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, ".nightgauge", "config.yaml"),
		[]byte("follow_up_filing:\n  mode: file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = file(context.Background(), workdir, "", capt)
	if err == nil || !strings.Contains(err.Error(), "no token") || res != nil {
		t.Fatalf("file mode: res = %+v, err = %v, want a resolver refusal", res, err)
	}
	if m := startup.Mutations(); len(m) != 0 {
		t.Fatalf("file mode mutated under the startup client: %v", m)
	}
}

// TestReviewFiling_SecondaryRepoResolvesItsOwnClient (#2837): a capture for a
// repository other than the startup one asks the resolver for that owner/name.
func TestReviewFiling_SecondaryRepoResolvesItsOwnClient(t *testing.T) {
	startup := githubtest.New(t, map[int]githubtest.Issue{42: {}})
	startup.Unreadable = []int{42}
	repoB := githubtest.New(t, map[int]githubtest.Issue{
		42: {Body: "- [ ] Waiter honours the configured ceiling on retry\n"},
	})
	cfg := &config.Config{Owner: githubtest.Owner, DefaultRepo: githubtest.Repo}
	var gotOwner, gotRepo string
	resolve := func(_ context.Context, owner, name string) (*gh.Client, error) {
		gotOwner, gotRepo = owner, name
		return repoB.Client(), nil
	}
	res, err := ReviewFiling(startup.Client(), cfg, resolve)(context.Background(), t.TempDir(),
		"other-owner/B", capture(t, "Waiter honours the configured ceiling on retry"))
	if err != nil {
		t.Fatal(err)
	}
	if gotOwner != "other-owner" || gotRepo != "B" {
		t.Fatalf("resolver called with %s/%s, want other-owner/B", gotOwner, gotRepo)
	}
	if got := outcomes(res); got[0] != OutcomeTrackedByParent {
		t.Fatalf("outcomes = %v, want the resolved client's parent read", got)
	}
}

func TestGitHubFiler_OpenDiscoveredWork(t *testing.T) {
	c := newCountingFiler(nil)
	since := time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC)
	marked := "<!-- discovered-work: id=a issue=#1 -->\n\n## Candidate files\n\n```text\ninternal/x.go\n```\n"
	c.search[`"discovered-work" in:body created:>=2026-11-14`] = []types.Issue{
		{Number: 1, Title: "open marked", State: "OPEN", Body: marked},
		{Number: 2, Title: "closed marked", State: "CLOSED", Body: marked},
		{Number: 3, Title: "open unmarked", State: "OPEN", Body: "mentions discovered-work"},
		{Number: 4, Title: "untrusted author", State: "OPEN", Body: marked},
	}
	c.untrusted[4] = true
	got, err := c.OpenDiscoveredWork(context.Background(), since)
	if err != nil {
		t.Fatal(err)
	}
	// No trust lookup here: Materialize asks only of the pick (#3712).
	if len(got) != 2 || got[0].Number != 1 || got[0].FirstPath != "internal/x.go" ||
		got[1].Number != 4 || len(c.trustReads) != 0 {
		t.Fatalf("got %+v trustReads=%v", got, c.trustReads)
	}
}

func TestGitHubFiler_CandidateTrusted_Memoized(t *testing.T) {
	c := newCountingFiler(nil)
	c.untrusted[4] = true
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if !c.CandidateTrusted(ctx, 1) {
			t.Fatalf("call %d: #1 untrusted, want trusted", i)
		}
		if c.CandidateTrusted(ctx, 4) {
			t.Fatalf("call %d: #4 trusted, want untrusted", i)
		}
	}
	if c.trustReads[1] != 1 || c.trustReads[4] != 1 {
		t.Fatalf("trustReads = %v, want one each", c.trustReads)
	}
}

func TestGitHubFiler_FindOpenByTitle(t *testing.T) {
	c := newCountingFiler(nil)
	c.search[`"Fix the thing" in:title`] = []types.Issue{
		{Number: 1, Title: `fix the "thing"`, State: "CLOSED"},
		{Number: 2, Title: `Fix the "thing" better`, State: "OPEN"},
		{Number: 3, Title: `fix the "thing"`, State: "OPEN"},
		{Number: 4, Title: `FIX  the "thing"`, State: "OPEN", URL: "u4"},
	}
	c.untrusted[3] = true
	n, url, err := c.FindOpenByTitle(context.Background(), `Fix the "thing"`)
	if err != nil {
		t.Fatal(err)
	}
	if n != 4 || url != "u4" {
		t.Fatalf("got #%d %q, want #4", n, url)
	}
	n, _, err = c.FindOpenByTitle(context.Background(), "nothing matches")
	if err != nil || n != 0 {
		t.Fatalf("got #%d err=%v, want 0", n, err)
	}
}

// #3992: only an open parent with no fold-excluded label takes parts, and an
// unreadable one takes none.
func TestGitHubFiler_ParentAcceptsParts(t *testing.T) {
	f := newCountingFiler(map[int]*types.Issue{
		1: {Number: 1, State: issueOpen, Labels: []string{"type:feature"}},
		2: {Number: 2, State: "CLOSED"},
		3: {Number: 3, State: issueOpen, Labels: []string{"Blocked"}},
		4: {Number: 4, State: issueOpen, Labels: []string{"owner-action"}},
	})
	ctx := context.Background()
	for n, want := range map[int]bool{1: true, 2: false, 3: false, 4: false, 5: false} {
		if got := f.ParentAcceptsParts(ctx, n); got != want {
			t.Errorf("#%d: got %v, want %v", n, got, want)
		}
	}
	f.ParentAcceptsParts(ctx, 1)
	if f.issueReads[1] != 1 {
		t.Errorf("parent read %d times, want once (memo)", f.issueReads[1])
	}
}

// #4468: CommentBodies returns the issue's comment bodies in order and
// HasComment looks for the marker in them; a failed read is an error in both.
func TestGitHubFiler_CommentBodies(t *testing.T) {
	status := http.StatusOK
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = w.Write([]byte(`[{"body":"first"},{"body":"has <!-- m1 --> inside"}]`))
			return
		}
		_, _ = w.Write([]byte(`{"message":"Not Found"}`))
	}))
	t.Cleanup(srv.Close)
	g := &GitHubFiler{owner: "o", repo: "r", trustF: gh.NewTrustForge(gh.NewClientWithURL("ghp_test", srv.URL+"/graphql"))}
	ctx := context.Background()

	bodies, err := g.CommentBodies(ctx, 7)
	if err != nil || !slices.Equal(bodies, []string{"first", "has <!-- m1 --> inside"}) {
		t.Fatalf("bodies=%q err=%v", bodies, err)
	}
	if path != "/repos/o/r/issues/7/comments" {
		t.Errorf("path = %q", path)
	}
	for marker, want := range map[string]bool{"<!-- m1 -->": true, "<!-- m2 -->": false} {
		if got, err := g.HasComment(ctx, 7, marker); err != nil || got != want {
			t.Errorf("HasComment(%q) = %v, %v, want %v", marker, got, err, want)
		}
	}

	status = http.StatusNotFound
	if _, err := g.CommentBodies(ctx, 7); err == nil {
		t.Error("CommentBodies: want the read error")
	}
	if _, err := g.HasComment(ctx, 7, "<!-- m1 -->"); err == nil {
		t.Error("HasComment: want the read error")
	}
}
