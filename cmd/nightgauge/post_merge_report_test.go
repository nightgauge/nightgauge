package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/hooks"
	"github.com/nightgauge/nightgauge/internal/intelligence/survival"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/platform"
)

// TestRaisePostMergeFailureCard_IsAcceptedByTheStore is the guard that the card
// is well-formed (#1025).
//
// attention.Store.validateForRaise hard-requires ID, IdempotencyKey, Producer,
// a valid Kind, a valid Severity and a Title, and rejects a standing request
// with no fingerprint. raisePostMergeFailureCard is fail-open by design — the
// hook must never turn a successful merge into an error — so a malformed
// request would be rejected, logged to stderr, and produce exactly the silence
// this issue is about. Nothing else would ever notice.
func TestRaisePostMergeFailureCard_IsAcceptedByTheStore(t *testing.T) {
	layouttest.StateHome(t)
	root := layouttest.Repo(t)

	raisePostMergeFailureCard(root, "nightgauge", "nightgauge", 206, hooks.PostMergeResult{
		Reason:     "auto_close_error",
		EpicReason: "check_failed",
		Error:      "GraphQL: rate limit exceeded",
		EpicNumber: 206,
		Failed:     true,
	})

	open, err := attention.New(root).List(attention.ListFilter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(open) != 1 {
		t.Fatalf("got %d open card(s), want 1 — a request the store rejects fails open and "+
			"leaves exactly the silence this issue is about", len(open))
	}

	card := open[0]
	if card.Producer != "post-merge-hook" {
		t.Errorf("Producer = %q, want post-merge-hook", card.Producer)
	}
	if card.Context.Issue != 206 {
		t.Errorf("Context.Issue = %d, want 206", card.Context.Issue)
	}
	// The cause must reach the operator, not just the fact of failure.
	if !strings.Contains(card.Body, "check_failed") {
		t.Errorf("card body does not name the epic reason: %q", card.Body)
	}
	if !strings.Contains(card.Body, "rate limit exceeded") {
		t.Errorf("card body does not name the underlying error: %q", card.Body)
	}
	// Event-shaped, not standing: this verb runs once per merge and nothing
	// re-observes the condition, so a standing card could never auto-retract.
	if card.Standing {
		t.Error("card is Standing, but no sweep re-observes this condition — it would never retract")
	}
}

// TestRaisePostMergeFailureCard_IsIdempotentPerIssue stops a re-run of the hook
// from stacking duplicate cards on the same issue.
func TestRaisePostMergeFailureCard_IsIdempotentPerIssue(t *testing.T) {
	layouttest.StateHome(t)
	root := layouttest.Repo(t)
	res := hooks.PostMergeResult{Reason: "auto_close_error", EpicReason: "check_failed", Failed: true}

	raisePostMergeFailureCard(root, "nightgauge", "nightgauge", 206, res)
	raisePostMergeFailureCard(root, "nightgauge", "nightgauge", 206, res)

	open, err := attention.New(root).List(attention.ListFilter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(open) != 1 {
		t.Errorf("got %d open card(s) after two raises, want 1 — the idempotency key must be "+
			"per issue so a retried hook does not stack cards", len(open))
	}
}

func TestPostMergeReportSuffixes(t *testing.T) {
	if got := epicReasonSuffix(""); got != "" {
		t.Errorf("epicReasonSuffix(\"\") = %q, want empty", got)
	}
	if got := epicReasonSuffix("has_open"); got != " (has_open)" {
		t.Errorf("epicReasonSuffix = %q", got)
	}
	if got := errorSuffix(""); got != "" {
		t.Errorf("errorSuffix(\"\") = %q, want empty", got)
	}
	if got := errorSuffix("boom"); got != ": boom" {
		t.Errorf("errorSuffix = %q", got)
	}
}

// TestReportMainChecks_RedMergeReachesTheActionCenter pins the CLI half of
// #1249: the hook is the writer on the extension and hand-merge paths, so a
// red main observed here must land as a card in the store rooted at --workdir,
// and a later green merge must retract it.
func TestReportMainChecks_RedMergeReachesTheActionCenter(t *testing.T) {
	layouttest.StateHome(t)
	root := layouttest.Repo(t)
	red := hooks.PostMergeResult{
		BaseRef:         "main",
		MergedCommitSha: "feedface0000",
		MainChecks: &hooks.MainCheckResult{
			Verdict:        hooks.MainChecksRed,
			MergeCommitSha: "feedface0000",
			Total:          3, Bad: 1,
			Failing: []hooks.FailingCheck{{Name: "e2e", Conclusion: "failure", URL: "https://ci/e2e"}},
		},
	}

	reportMainChecks(root, "nightgauge", "nightgauge", 1249, 1360, red)

	open, err := attention.New(root).List(attention.ListFilter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(open) != 1 {
		t.Fatalf("got %d open card(s) after a red merge, want 1", len(open))
	}
	card := open[0]
	if card.Producer != hooks.ProducerMergeCommitChecks {
		t.Errorf("Producer = %q, want %s", card.Producer, hooks.ProducerMergeCommitChecks)
	}
	if card.Context.PR != 1360 || !strings.Contains(card.Body, "feedfac") || !strings.Contains(card.Body, "e2e") {
		t.Errorf("card does not name the merge: PR=%d body=%q", card.Context.PR, card.Body)
	}
	if !card.Standing {
		t.Error("card is not Standing — a green merge could never retract it")
	}

	green := hooks.PostMergeResult{
		BaseRef:         "main",
		MergedCommitSha: "0badf00d",
		MainChecks:      &hooks.MainCheckResult{Verdict: hooks.MainChecksGreen, MergeCommitSha: "0badf00d", Total: 3},
	}
	reportMainChecks(root, "nightgauge", "nightgauge", 1250, 1361, green)
	open, _ = attention.New(root).List(attention.ListFilter{})
	if len(open) != 0 {
		t.Errorf("%d open card(s) after the next merge went green, want 0", len(open))
	}

	// Nothing observed, nothing filed, no panic.
	reportMainChecks(root, "nightgauge", "nightgauge", 1, 2, hooks.PostMergeResult{})
	reportMainChecks("", "nightgauge", "nightgauge", 1, 2, red)
}

// TestPostMergeCardIsActionable is #1405's third half.
//
// This producer built its DecisionRequest with no Options at all, which
// persisted as `"options":null` and was rejected by the platform on arrival —
// 27 cards on one machine, all from here, invisible on every remote surface.
//
// Normalizing nil to `[]` at the store makes the card VALID; it does not make
// it USEFUL. An FYI with zero options cannot be cleared from any surface, so it
// sits until it expires. Every other producer supplies a button, and this
// asserts that this one does too.
func TestPostMergeCardIsActionable(t *testing.T) {
	layouttest.StateHome(t)
	dir := layouttest.Repo(t)
	raisePostMergeFailureCard(dir, "octocat", "acme", 4242, hooks.PostMergeResult{
		Reason: "the board sync failed",
	})

	entries, err := os.ReadDir(attention.New(dir).Dir())
	if err != nil {
		t.Fatalf("the producer raised no card at all: %v", err)
	}
	var raw []byte
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "dr_") && strings.HasSuffix(e.Name(), ".json") {
			raw, err = os.ReadFile(filepath.Join(attention.New(dir).Dir(), e.Name()))
			if err != nil {
				t.Fatalf("read card: %v", err)
			}
			break
		}
	}
	if raw == nil {
		t.Fatal("no decision-request file was written")
	}

	var card struct {
		Producer string `json:"producer"`
		Options  []struct {
			ID   string `json:"id"`
			Verb string `json:"verb"`
		} `json:"options"`
	}
	if err := json.Unmarshal(raw, &card); err != nil {
		t.Fatalf("card is not JSON: %v", err)
	}
	if card.Producer != "post-merge-hook" {
		t.Fatalf("producer = %q, want post-merge-hook", card.Producer)
	}
	if len(card.Options) == 0 {
		t.Fatalf("the post-merge card offers no option — it is valid but nobody can ever "+
			"clear it from a remote surface (#1405):\n%s", raw)
	}
	if !strings.Contains(string(raw), `"options": [`) {
		t.Errorf("options did not marshal as an array:\n%s", raw)
	}
}

// TestReportSurvivalSweep pins the finalize line's stream (#2878): under
// --json the extension parses stdout as one document, so a stray line there
// breaks the hook's only signal. Plain mode keeps it on stdout. Every record
// the sweep could not finalize is one stderr warning in both modes (#4470).
func TestReportSurvivalSweep(t *testing.T) {
	const (
		detailA       = "observe owner/repo#1 (aaa): boom"
		detailB       = "finalize owner/repo#2 (bbb): disk full"
		warnA         = "Warning: post-merge survival sweep: " + detailA + "\n"
		warnB         = "Warning: post-merge survival sweep: " + detailB + "\n"
		finalizedLine = "Post-merge: finalized 2 due survival record(s): map[survived:2]\n"
	)
	survived := map[survival.Verdict]int{survival.Verdict("survived"): 2}

	tests := []struct {
		name          string
		res           survival.SweepResult
		wantFinalized string // stdout, or stderr with --json
		wantWarnings  string // always stderr
	}{
		{
			name:          "finalized only",
			res:           survival.SweepResult{Finalized: 2, ByVerdict: survived},
			wantFinalized: finalizedLine,
		},
		{
			name:         "errors only",
			res:          survival.SweepResult{Errors: 1, ErrorDetails: []string{detailA}},
			wantWarnings: warnA,
		},
		{
			name: "finalized and errors",
			res: survival.SweepResult{
				Finalized: 2, ByVerdict: survived,
				Errors: 2, ErrorDetails: []string{detailA, detailB},
			},
			wantFinalized: finalizedLine,
			wantWarnings:  warnA + warnB,
		},
		{name: "nothing to report"},
	}
	for _, tt := range tests {
		for _, outputJSON := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/json=%v", tt.name, outputJSON), func(t *testing.T) {
				wantStdout, wantStderr := tt.wantFinalized, tt.wantWarnings
				if outputJSON {
					wantStdout, wantStderr = "", tt.wantFinalized+tt.wantWarnings
				}
				var stdout, stderr bytes.Buffer
				reportSurvivalSweep(&stdout, &stderr, outputJSON, tt.res)
				if got := stdout.String(); got != wantStdout {
					t.Errorf("stdout = %q, want %q", got, wantStdout)
				}
				if got := stderr.String(); got != wantStderr {
					t.Errorf("stderr = %q, want %q", got, wantStderr)
				}
			})
		}
	}
}

// TestFinalizeDueSurvivalWarnsWhenNothingFinalized runs the hook's real sweep
// over a record that fails, so an errors-only sweep cannot go silent again
// (#4470). The malformed repo is rejected before any GitHub call.
func TestFinalizeDueSurvivalWarnsWhenNothingFinalized(t *testing.T) {
	layouttest.StateHome(t)
	dir := layouttest.Repo(t)
	if _, err := survival.NewStore(dir).Append(
		survival.NewPending("norepo", 1, 2, "sha-bad-repo", "2026-01-01T12:00:00Z", "main")); err != nil {
		t.Fatal(err)
	}
	for _, outputJSON := range []bool{false, true} {
		var stdout, stderr bytes.Buffer
		finalizeDueSurvival(context.Background(), &stdout, &stderr, dir, outputJSON)
		if stdout.Len() != 0 {
			t.Errorf("json=%v: stdout = %q, want empty", outputJSON, stdout.String())
		}
		got := stderr.String()
		if strings.Count(got, "Warning: post-merge survival sweep: ") != 1 || !strings.Contains(got, "sha-bad-repo") {
			t.Errorf("json=%v: stderr = %q, want one warning naming sha-bad-repo", outputJSON, got)
		}
	}
}

// TestPostMergeCardFromAnotherCheckoutReachesThePlatform is #3453 AC 1 on the
// CLI path: `nightgauge hook post-merge` run in a sibling repository of the
// workspace raises its card, and the bridge of a daemon serving the workspace's
// manifest root uploads it.
// Before #3453 each checkout had its own store and the daemon synced only its
// own, so this card never left the second checkout.
func TestPostMergeCardFromAnotherCheckoutReachesThePlatform(t *testing.T) {
	layouttest.StateHome(t)
	repos := layouttest.WorkspaceRepos(t, 2)
	daemonCheckout, otherCheckout := repos[0], repos[1]

	var mu sync.Mutex
	uploaded := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/health":
			fmt.Fprint(w, `{"status":"ok"}`)
		case "/v1/attention/sync":
			var body struct {
				Requests []attention.DecisionRequest `json:"requests"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			for _, req := range body.Requests {
				uploaded[req.ID] = true
			}
			mu.Unlock()
			// Echo every card in items: items is the acknowledgement set.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"synced": len(body.Requests), "items": body.Requests, "rejected": []any{},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	raisePostMergeFailureCard(otherCheckout, "nightgauge", "nightgauge", 3453, hooks.PostMergeResult{
		Reason: "auto_close_error",
		Error:  "GraphQL: rate limit exceeded",
		Failed: true,
	})
	open, err := attention.New(otherCheckout).List(attention.ListFilter{})
	if err != nil || len(open) != 1 {
		t.Fatalf("precondition: the hook raised %d card(s) (err %v), want 1", len(open), err)
	}

	pc, err := platform.NewClient(platform.Config{
		BaseURL:      srv.URL,
		APIKey:       "test-key",
		PollInterval: time.Hour,
		AgentID:      "00000000-0000-4000-8000-000000000001",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if !pc.ProbeHealth(context.Background()) {
		t.Fatal("precondition: the client must read online")
	}
	svc := platform.NewAttentionSyncService(pc)
	if err := svc.SyncAll(context.Background(), attention.New(daemonCheckout)); err != nil {
		t.Fatalf("SyncAll: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !uploaded[open[0].ID] {
		t.Fatalf("the daemon's bridge did not upload %s, raised by the hook in another checkout (uploaded %v)",
			open[0].ID, uploaded)
	}
}
