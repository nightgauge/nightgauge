package ipc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/orchestrator/gates"
	"github.com/nightgauge/nightgauge/internal/state"
)

type decompositionCall struct {
	repo   string
	issue  int
	detail string
}

// failPlanningWithGate runs an extension run whose feature-planning stage fails
// on the given gate result, and returns the record and the seam's calls.
func failPlanningWithGate(t *testing.T, runID string, gate state.StageGateResult, errMsg string) (state.V2RunRecord, []decompositionCall) {
	t.Helper()
	dir := layouttest.Repo(t)
	s := NewServer(nil, WithWorkspaceRoot(dir))
	var mu sync.Mutex
	var calls []decompositionCall
	s.applyNeedsDecompositionOverride = func(_ context.Context, repo string, issue int, detail string) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, decompositionCall{repo, issue, detail})
		return nil
	}
	rec := driveGateFailure(t, s, dir, runID, gate, errMsg)
	if n := len(readHistoryRecords(t, dir)); n != 1 {
		t.Fatalf("want one run record, got %d", n)
	}
	mu.Lock()
	defer mu.Unlock()
	return rec, calls
}

// driveGateFailure drives the extension's notify sequence for a run whose
// feature-planning stage fails on gate, waits for the background forge
// action, and returns the newest run record.
func driveGateFailure(t *testing.T, s *Server, dir, runID string, gate state.StageGateResult, errMsg string) state.V2RunRecord {
	t.Helper()
	transition := s.methods["pipeline.notifyStageTransition"]
	if _, err := transition(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":3684,"stage":"feature-planning","status":"running","runId":"`+runID+`"}`)); err != nil {
		t.Fatalf("notifyStageTransition(running): %v", err)
	}
	raw, err := json.Marshal(PipelineRecordStageGateResultParams{
		Repo: "nightgauge/acmeapp", IssueNumber: 3684, Stage: "feature-planning", RunID: runID, Result: gate,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if _, err := s.methods["pipeline.recordStageGateResult"](t.Context(), raw); err != nil {
		t.Fatalf("recordStageGateResult: %v", err)
	}
	if _, err := transition(t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":3684,"stage":"feature-planning","status":"failed","error":`+strconvQuote(errMsg)+`,"runId":"`+runID+`"}`)); err != nil {
		t.Fatalf("notifyStageTransition(failed): %v", err)
	}
	if _, err := s.methods["pipeline.notifyComplete"](t.Context(), []byte(`{"repo":"nightgauge/acmeapp","issueNumber":3684,"success":false,"totalDurationMs":5,"failureDetail":`+strconvQuote(errMsg)+`,"runId":"`+runID+`"}`)); err != nil {
		t.Fatalf("notifyComplete: %v", err)
	}
	s.needsDecompositionWG.Wait()
	records := readHistoryRecords(t, dir)
	if len(records) == 0 {
		t.Fatal("no run record written")
	}
	return records[len(records)-1]
}

// An extension run stopped by the planning gate as needs_decomposition labels
// and comments through the forge action, with the gate's evidence as detail,
// even though the extension's own error text carries none of it (#3684).
func TestNotifyComplete_NeedsDecompositionLabelsAndComments(t *testing.T) {
	gate := state.StageGateResult{
		GateName:     "feature-planning",
		Passed:       false,
		Reason:       gates.NeedsDecompositionMarker + " plan lists 31 files, over max_planned_files=25",
		Evidence:     []string{"planned_files=31", "max_planned_files=25", "plan_size=XL", "issue_size=S"},
		Timestamp:    "2026-11-28T00:00:00Z",
		Kind:         string(gates.KindFail),
		TerminalKind: gates.TerminalKindNeedsDecomposition,
	}
	rec, calls := failPlanningWithGate(t, "019001c1-0000-7000-8000-000000003684", gate, "stage feature-planning failed")
	if rec.TerminalFailureKind != orchestrator.TerminalKindNeedsDecomposition {
		t.Fatalf("TerminalFailureKind = %q, want %q", rec.TerminalFailureKind, orchestrator.TerminalKindNeedsDecomposition)
	}
	if len(calls) != 1 {
		t.Fatalf("forge action called %d times, want 1", len(calls))
	}
	c := calls[0]
	if c.repo != "nightgauge/acmeapp" || c.issue != 3684 {
		t.Errorf("called for %s#%d, want nightgauge/acmeapp#3684", c.repo, c.issue)
	}
	for _, want := range []string{"planned_files=31", "max_planned_files=25", "plan_size=XL", "issue_size=S"} {
		if !strings.Contains(c.detail, want) {
			t.Errorf("detail %q lacks %q", c.detail, want)
		}
	}
}

// Any other failure does not label or comment.
func TestNotifyComplete_OtherFailureDoesNotLabelForDecomposition(t *testing.T) {
	gate := state.StageGateResult{
		GateName:  "feature-planning",
		Passed:    false,
		Reason:    "planning-3684.json missing",
		Timestamp: "2026-11-28T00:00:00Z",
		Kind:      string(gates.KindFail),
	}
	rec, calls := failPlanningWithGate(t, "019001c1-0001-7000-8000-000000003684", gate, "[stall-kill] idle 1800s")
	if rec.TerminalFailureKind == orchestrator.TerminalKindNeedsDecomposition {
		t.Fatalf("TerminalFailureKind = %q for a non-decomposition failure", rec.TerminalFailureKind)
	}
	if len(calls) != 0 {
		t.Errorf("forge action called %d times for a non-decomposition failure", len(calls))
	}
}

func TestNeedsDecompositionDetail(t *testing.T) {
	ev := []string{"planned_files=3", "plan_size=L"}
	cases := []struct {
		name    string
		results []state.StageGateResult
		want    string
	}{
		{"no gate result falls back to errMsg", nil, "boom"},
		{"reason and evidence joined", []state.StageGateResult{{Reason: "r", Evidence: ev}}, "r; planned_files=3; plan_size=L"},
		{"last result wins", []state.StageGateResult{{Reason: "old"}, {Reason: "new", Evidence: ev[:1]}}, "new; planned_files=3"},
		{"reason without evidence", []state.StageGateResult{{Reason: "r"}}, "r"},
		{"empty result falls back to errMsg", []state.StageGateResult{{}}, "boom"},
		{"evidence without reason", []state.StageGateResult{{Evidence: ev}}, "planned_files=3; plan_size=L"},
	}
	for _, tc := range cases {
		if got := needsDecompositionDetail(tc.results, "boom"); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A malformed repo or issue never reaches the forge.
func TestLabelForDecomposition_SkipsMalformedTarget(t *testing.T) {
	called := 0
	s := &Server{applyNeedsDecompositionOverride: func(context.Context, string, int, string) error {
		called++
		return nil
	}}
	s.labelForDecomposition("", 3684, "x")
	s.labelForDecomposition("acme/repo", 0, "x")
	s.needsDecompositionWG.Wait()
	if called != 0 {
		t.Errorf("forge action called %d times for a malformed target", called)
	}
}

// decompositionForge is an httptest GitHub for nightgauge/acmeapp#3684 that
// records the needs-decomposition label and comment writes (#3693).
type decompositionForge struct {
	mu        sync.Mutex
	labelAdds []map[string]interface{}
	comments  []string
	subjects  []string // addComment input.subjectId, in order
}

func (f *decompositionForge) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case r.Method == http.MethodGet && p == "/repos/nightgauge/acmeapp/labels/needs-decomposition":
			fmt.Fprint(w, `{"node_id":"LA_ND","name":"needs-decomposition","description":"d","color":"c"}`)
		case r.Method == http.MethodGet && p == "/repos/nightgauge/acmeapp/issues/3684/comments":
			out := make([]map[string]string, 0, len(f.comments))
			for _, b := range f.comments {
				out = append(out, map[string]string{"body": b})
			}
			_ = json.NewEncoder(w).Encode(out)
		case strings.HasPrefix(p, "/repos/"):
			t.Errorf("unexpected REST %s %s", r.Method, p)
			w.WriteHeader(http.StatusNotFound)
		default:
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				Query     string                 `json:"query"`
				Variables map[string]interface{} `json:"variables"`
			}
			_ = json.Unmarshal(raw, &req)
			switch {
			case strings.Contains(req.Query, "addLabelsToLabelable"):
				f.labelAdds = append(f.labelAdds, req.Variables)
				fmt.Fprint(w, `{"data":{"addLabelsToLabelable":{"labelable":{"__typename":"Issue"}}}}`)
			case strings.Contains(req.Query, "addComment"):
				in, _ := req.Variables["input"].(map[string]interface{})
				body, _ := in["body"].(string)
				subject, _ := in["subjectId"].(string)
				f.comments = append(f.comments, body)
				f.subjects = append(f.subjects, subject)
				fmt.Fprint(w, `{"data":{"addComment":{"commentEdge":{"node":{"id":"IC_1"}}}}}`)
			case strings.Contains(req.Query, "issue(number"):
				fmt.Fprint(w, `{"data":{"repository":{"issue":{"id":"I_3684","number":3684,"title":"t"}}}}`)
			default:
				t.Errorf("unexpected GraphQL request: %s", req.Query)
				fmt.Fprint(w, `{"data":{}}`)
			}
		}
	}
}

// The interactive path, with no forge seam, puts the needs-decomposition label
// and one marker comment carrying the gate's evidence on the issue; a second
// run finds the marker and posts no second comment (#3693).
func TestNotifyComplete_NeedsDecompositionLabelsAndCommentsOnForge(t *testing.T) {
	f := &decompositionForge{}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	dir := layouttest.Repo(t)
	s := NewServer(gh.NewClientWithURL("test-token", srv.URL), WithWorkspaceRoot(dir))
	gate := state.StageGateResult{
		GateName:     "feature-planning",
		Passed:       false,
		Reason:       gates.NeedsDecompositionMarker + " plan lists 31 files, over max_planned_files=25",
		Evidence:     []string{"planned_files=31", "max_planned_files=25", "plan_size=XL", "issue_size=S"},
		Timestamp:    "2026-11-28T00:00:00Z",
		Kind:         string(gates.KindFail),
		TerminalKind: gates.TerminalKindNeedsDecomposition,
	}
	rec := driveGateFailure(t, s, dir, "019001c1-0002-7000-8000-000000003684", gate, "stage feature-planning failed")
	if rec.TerminalFailureKind != orchestrator.TerminalKindNeedsDecomposition {
		t.Fatalf("TerminalFailureKind = %q, want %q", rec.TerminalFailureKind, orchestrator.TerminalKindNeedsDecomposition)
	}

	f.mu.Lock()
	if len(f.labelAdds) != 1 {
		t.Fatalf("addLabelsToLabelable called %d times, want 1", len(f.labelAdds))
	}
	vars, _ := json.Marshal(f.labelAdds[0])
	for _, want := range []string{`"LA_ND"`, `"I_3684"`} {
		if !strings.Contains(string(vars), want) {
			t.Errorf("label write %s lacks %s", vars, want)
		}
	}
	if len(f.comments) != 1 {
		t.Fatalf("addComment called %d times, want 1", len(f.comments))
	}
	if f.subjects[0] != "I_3684" {
		t.Errorf("comment posted on %q, want the issue node I_3684", f.subjects[0])
	}
	for _, want := range []string{
		"<!-- nightgauge:needs-decomposition -->",
		"- Planned files: 31 (`pipeline.size_gate.thresholds.max_planned_files`: 25)",
		"- Plan size: XL",
		"- Issue size label: S",
	} {
		if !strings.Contains(f.comments[0], want) {
			t.Errorf("comment lacks %q:\n%s", want, f.comments[0])
		}
	}
	f.mu.Unlock()

	driveGateFailure(t, s, dir, "019001c1-0003-7000-8000-000000003684", gate, "stage feature-planning failed")
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.comments) != 1 {
		t.Errorf("second run posted %d comments in total, want 1 (marker dedupe)", len(f.comments))
	}
	if len(f.labelAdds) != 2 {
		t.Errorf("second run label writes = %d in total, want 2", len(f.labelAdds))
	}
}
