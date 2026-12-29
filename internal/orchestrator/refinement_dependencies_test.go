package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/nightgauge/nightgauge/internal/depgraph"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

// refinedIssue is an issue body behind the scheduler's body seams.
type refinedIssue struct {
	body     string
	writes   int
	reads    int
	readErrs map[int]error // by read: 1 before the refinement, 2 after it
	writeErr error
}

// stubIssueBody answers the body read before a refinement for a test whose fake
// GitHub server serves only issue listings.
func stubIssueBody(as *AutonomousScheduler) {
	as.readIssueBodyFn = func(context.Context, string, string, int) (string, string, error) {
		return "node", "", nil
	}
}

func newBodyTestScheduler(t *testing.T, issue *refinedIssue, refined string, runErr error) *AutonomousScheduler {
	t.Helper()
	as := newRefinementTestScheduler(t)
	as.markRefinedFn = func(context.Context, string, string, int) error { return nil }
	as.readIssueBodyFn = func(context.Context, string, string, int) (string, string, error) {
		issue.reads++
		return "node", issue.body, issue.readErrs[issue.reads]
	}
	as.writeIssueBodyFn = func(ctx context.Context, nodeID, body string) error {
		if nodeID != "node" {
			t.Errorf("write to node %q, want %q", nodeID, "node")
		}
		if issue.writeErr != nil {
			return issue.writeErr
		}
		issue.body = body
		issue.writes++
		return ctx.Err()
	}
	as.refinementRunner = func(context.Context, string, string, int) error {
		issue.body = refined
		return runErr
	}
	return as
}

const refinedWithExample = "## Reproduction steps\n\n1. Write Blocked by #12\n\n## Related Issues\n\n- Depends on #8"

func gatingNumbers(body string) []int {
	var got []int
	for _, ref := range depgraph.ParseDependencyRefs(body, "O/R", nil) {
		got = append(got, ref.Number)
	}
	slices.Sort(got)
	return got
}

// Serial: redirects the standard logger (via captureLog).
func TestRefineIssue_DiscardsAccidentalDependency(t *testing.T) {
	issue := &refinedIssue{body: "Depends on #7"}
	as := newBodyTestScheduler(t, issue, refinedWithExample, nil)

	out := captureLog(t, func() { refineOnce(t, as, 42) })

	if got := gatingNumbers(issue.body); !slices.Equal(got, []int{7, 8}) {
		t.Errorf("gating = %v, want [7 8]\nbody:\n%s", got, issue.body)
	}
	want := `[refinement] O/R#42: discarded dependency O/R#12 that refinement added, from line "1. Write Blocked by #12"`
	if !strings.Contains(out, want) {
		t.Errorf("log does not contain %q:\n%s", want, out)
	}
	if want := `restored dependency O/R#7 under Related Issues, was line "Depends on #7"`; !strings.Contains(out, want) {
		t.Errorf("log does not contain %q:\n%s", want, out)
	}
	if got := len(as.state.RefinementCompleted); got != 1 {
		t.Errorf("RefinementCompleted has %d record(s), want 1", got)
	}
}

// Serial: redirects the standard logger (via captureLog).
func TestRefineIssue_ResolvesRepositoriesThroughTheAliasMap(t *testing.T) {
	issue := &refinedIssue{body: "Text"}
	as := newBodyTestScheduler(t, issue, "Blocked by platform #9", nil)
	as.repoAliases = depgraph.WorkspaceRepoAliases([]string{"O/R", "O/platform"})

	out := captureLog(t, func() { refineOnce(t, as, 42) })

	if want := "discarded dependency O/platform#9 "; !strings.Contains(out, want) {
		t.Errorf("log does not contain %q:\n%s", want, out)
	}
}

// Serial: redirects the standard logger (via captureLog).
func TestRefineIssue_FailedRereadLeavesTheBodyAlone(t *testing.T) {
	issue := &refinedIssue{body: "Depends on #7", readErrs: map[int]error{2: errors.New("boom")}}
	as := newBodyTestScheduler(t, issue, refinedWithExample, nil)

	out := captureLog(t, func() { refineOnce(t, as, 42) })

	if issue.writes != 0 || issue.body != refinedWithExample {
		t.Errorf("body was written %d time(s) without having been read", issue.writes)
	}
	if want := "dependencies not reconciled: read refined body: boom"; !strings.Contains(out, want) {
		t.Errorf("log does not contain %q:\n%s", want, out)
	}
}

// TestRefineIssue_ReconcilesThroughTheGitHubClient covers the seams
// NewAutonomousScheduler wires: the body is read from and written to GitHub.
func TestRefineIssue_ReconcilesThroughTheGitHubClient(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	body, written := "Text", ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string `json:"query"`
			Variables struct {
				Input struct {
					ID   string `json:"id"`
					Body string `json:"body"`
				} `json:"input"`
			} `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		node := map[string]any{"id": "I_42", "number": 42, "title": "T", "state": "OPEN", "body": body}
		data := map[string]any{"repository": map[string]any{"i42": node}}
		if strings.Contains(req.Query, "updateIssue") {
			if req.Variables.Input.ID != "I_42" {
				t.Errorf("updated issue %q, want I_42", req.Variables.Input.ID)
			}
			written = req.Variables.Input.Body
			data = map[string]any{"updateIssue": map[string]any{"issue": node}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()

	as := NewAutonomousScheduler(nil, gh.NewClientWithURL("test-token", srv.URL), nil, nil,
		DefaultAutonomousConfig(), layouttest.Repo(t))
	as.trustGateOverride = allWritersGate()
	as.markRefinedFn = func(context.Context, string, string, int) error { return nil }
	as.refinementRunner = func(context.Context, string, string, int) error {
		mu.Lock()
		defer mu.Unlock()
		body = "Blocked by #12"
		return nil
	}

	refineOnce(t, as, 42)

	mu.Lock()
	defer mu.Unlock()
	if want := "Blocked by #12 (⏸️ not a dependency)"; written != want {
		t.Errorf("body written to GitHub = %q, want %q", written, want)
	}
}

// The detail quotes issue text, which must not pass for a funding hold and so
// suppress the deferral card.
func TestIsProviderKeyHoldDetail(t *testing.T) {
	t.Parallel()

	for detail, want := range map[string]bool{
		"[blocked-dependency] provider-key decision pending: x":                                                                true,
		"[blocked-dependency] issue #7 deferred — blocked by open dependencies: O/R#1 \"The provider-key decision\"":           false,
		"[blocked-dependency] issue #7 deferred — O/R#1 — from issue body line \"[blocked-dependency] provider-key decision\"": false,
	} {
		if got := isProviderKeyHoldDetail(detail); got != want {
			t.Errorf("isProviderKeyHoldDetail(%q) = %v, want %v", detail, got, want)
		}
	}
}

// A refinement can write the body and then fail or be cancelled.
func TestRefineIssue_ReconcilesAfterRunnerError(t *testing.T) {
	t.Parallel()

	issue := &refinedIssue{body: "Depends on #7"}
	as := newBodyTestScheduler(t, issue, refinedWithExample, errors.New("timed out"))

	refineOnce(t, as, 42)

	if got := gatingNumbers(issue.body); !slices.Equal(got, []int{7, 8}) {
		t.Errorf("gating = %v, want [7 8]", got)
	}
	if got := len(as.state.RefinementFailed); got != 1 {
		t.Errorf("RefinementFailed has %d record(s), want 1", got)
	}
}

func TestReconcileRefinedDependencies_SurvivesCancelledContext(t *testing.T) {
	t.Parallel()

	issue := &refinedIssue{body: "Blocked by #12"}
	as := newBodyTestScheduler(t, issue, "", nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	as.writeIssueBodyFn = func(ctx context.Context, _, body string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		issue.body = body
		return nil
	}

	as.reconcileRefinedDependencies(ctx, "O", "R", 42, "Text")

	if got := gatingNumbers(issue.body); len(got) != 0 {
		t.Errorf("gating = %v, want none", got)
	}
}

func TestRefineIssue_UnreadableBodyIsNotRefined(t *testing.T) {
	t.Parallel()

	issue := &refinedIssue{body: "Text", readErrs: map[int]error{1: errors.New("boom")}}
	as := newBodyTestScheduler(t, issue, refinedWithExample, nil)

	refineOnce(t, as, 42)

	if issue.body != "Text" {
		t.Error("the refinement ran without a baseline to compare with")
	}
	if got := as.state.RefinementFailed; len(got) != 1 ||
		!strings.Contains(got[0].Reason, "read body before refinement: boom") {
		t.Errorf("RefinementFailed = %+v, want one record naming the read", got)
	}
}

func TestRefineIssue_NoWriteWhenNothingWasAdded(t *testing.T) {
	t.Parallel()

	for _, refined := range []string{"Depends on #7", "## Summary\n\nDepends on #7"} {
		issue := &refinedIssue{body: "Depends on #7"}
		refineOnce(t, newBodyTestScheduler(t, issue, refined, nil), 42)
		if issue.writes != 0 {
			t.Errorf("refined body %q was written %d time(s), want 0", refined, issue.writes)
		}
	}
}

// Serial: redirects the standard logger (via captureLog).
func TestRefineIssue_FailedWriteIsLoggedNotFatal(t *testing.T) {
	issue := &refinedIssue{body: "Depends on #7", writeErr: errors.New("boom")}
	as := newBodyTestScheduler(t, issue, refinedWithExample, nil)

	out := captureLog(t, func() { refineOnce(t, as, 42) })

	if strings.Contains(out, "discarded dependency") {
		t.Errorf("log claims a discard that was not written:\n%s", out)
	}
	for _, want := range []string{
		"dependencies not reconciled: write body: boom",
		`O/R#12 that refinement added still gates, from line "1. Write Blocked by #12"`,
		`O/R#7 that refinement removed no longer gates, was line "Depends on #7"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log does not contain %q:\n%s", want, out)
		}
	}
	if got := len(as.state.RefinementCompleted); got != 1 {
		t.Errorf("RefinementCompleted has %d record(s), want 1", got)
	}
}
