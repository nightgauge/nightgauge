package orchestrator

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/nightgauge/nightgauge/internal/depgraph"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

// issueNumberRe pulls the requested issue number out of a GraphQL body.
var issueNumberRe = regexp.MustCompile(`"number":\s*(\d+)`)

// liveRunRecoveryScheduler builds a scheduler over a fake forge whose issues
// are open with no PR and whose board writes fail; requests counts every call.
func liveRunRecoveryScheduler(t *testing.T) (*AutonomousScheduler, *atomic.Int32, *issueLog) {
	t.Helper()
	var requests atomic.Int32
	seen := &issueLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		for _, m := range issueNumberRe.FindAllStringSubmatch(body, -1) {
			seen.add(m[1])
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case isIssueRead(body):
			n := "1"
			if m := issueNumberRe.FindStringSubmatch(body); m != nil {
				n = m[1]
			}
			_, _ = io.WriteString(w, `{"data":{"repository":{"issue":{"id":"I_`+n+`","number":`+n+`,"title":"t","state":"OPEN"}}}}`)
		case strings.Contains(body, "pullRequests("):
			_, _ = io.WriteString(w, openPRPageJSON(nil, false, ""))
		default:
			_, _ = io.WriteString(w, `{"errors":[{"message":"forced failure"}]}`)
		}
	}))
	t.Cleanup(srv.Close)
	repos := []depgraph.RepoConfig{{Owner: "O", Name: "a", Project: 7}}
	as := NewAutonomousScheduler(nil, gh.NewClientWithURL("test-token", srv.URL), repos, nil,
		DefaultAutonomousConfig(), layouttest.Repo(t))
	as.trustGateOverride = allWritersGate()
	return as, &requests, seen
}

// issueLog records every issue number a forge request named.
type issueLog struct {
	mu   sync.Mutex
	nums map[string]bool
}

func (l *issueLog) add(n string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.nums == nil {
		l.nums = map[string]bool{}
	}
	l.nums[n] = true
}

func (l *issueLog) has(n string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.nums[n]
}

func (l *issueLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.nums = nil
}

func retryKeys(as *AutonomousScheduler) map[string]bool {
	as.mu.Lock()
	defer as.mu.Unlock()
	out := map[string]bool{}
	for k := range as.recoveryRetry {
		out[k] = true
	}
	return out
}

func runningNumbers(as *AutonomousScheduler) []int {
	as.mu.Lock()
	defer as.mu.Unlock()
	var out []int
	for _, r := range as.state.Running {
		out = append(out, r.Number)
	}
	return out
}

// A restart with one live and one orphaned Running item moves only the orphan
// to Ready; the live item keeps its board status and its Running entry, and
// is reclaimed on a later cycle once the registry no longer lists it (#3555).
//
// Serial: redirects the standard logger (via withCapturedLog).
func TestRecoverOrphanedRunningItems_KeepsLiveRun(t *testing.T) {
	buf := withCapturedLog(t)
	as, _, seen := liveRunRecoveryScheduler(t)
	live := []RunIssue{{Repo: "o/A", Number: 1, RunID: "run-live-1"}}
	as.OnLiveRunIssues(func() ([]RunIssue, bool) { return live, true })
	items := []RunningItem{{Repo: "O/a", Number: 1}, {Repo: "O/a", Number: 2}}
	as.state.Running = append([]RunningItem(nil), items...)

	as.recoverOrphanedRunningItems(context.Background(), items)

	got := buf.String()
	if !strings.Contains(got, "autonomous: recovery: keeping O/a#1 — its pipeline run-live-1 is live") {
		t.Errorf("log lacks the keep line: %q", got)
	}
	if strings.Contains(got, "O/a#1 back to Ready") || strings.Contains(got, "moved O/a#1 ") {
		t.Errorf("live item was moved: %q", got)
	}
	if !strings.Contains(got, "O/a#2 back to Ready") && !strings.Contains(got, "moved O/a#2 ") {
		t.Errorf("orphan was not moved to Ready: %q", got)
	}
	if n := runningNumbers(as); len(n) != 1 || n[0] != 1 {
		t.Fatalf("Running = %v, want only the live item [1]", n)
	}
	if seen.has("1") {
		t.Error("a forge request named the live issue #1; it must not be touched")
	}
	if !seen.has("2") {
		t.Error("no forge request named the orphan #2")
	}
	if k := retryKeys(as); !k[recoveryRetryKey("O/a", 1)] || k[recoveryRetryKey("O/a", 2)] {
		t.Errorf("retry set = %v, want only o/a#1", k)
	}
	seen.reset()

	// Next cycle: the live run is gone from the registry, so it is reclaimed.
	before := len(buf.String())
	live = nil
	as.retryHeldRecovery(context.Background())
	if got := buf.String()[before:]; !strings.Contains(got, "O/a#1 back to Ready") && !strings.Contains(got, "moved O/a#1 ") {
		t.Errorf("released item not reclaimed on retry: %q", got)
	}
	if n := runningNumbers(as); len(n) != 0 {
		t.Errorf("Running = %v, want empty", n)
	}
	if !seen.has("1") {
		t.Error("reclaim made no forge request for #1")
	}
}

// An unknown registry moves nothing and keeps every item in Running for the
// next cycle (#3555). Also covers the no-provider case.
//
// Serial: redirects the standard logger (via withCapturedLog).
func TestRecoverOrphanedRunningItems_UnknownRegistryHolds(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider LiveRunIssuesFunc
	}{
		{"provider unknown", func() ([]RunIssue, bool) { return nil, false }},
		{"no provider", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := withCapturedLog(t)
			as, requests, _ := liveRunRecoveryScheduler(t)
			if tc.provider != nil {
				as.OnLiveRunIssues(tc.provider)
			}
			items := []RunningItem{{Repo: "O/a", Number: 1}, {Repo: "O/a", Number: 2}}
			as.state.Running = append([]RunningItem(nil), items...)

			as.recoverOrphanedRunningItems(context.Background(), items)

			if !strings.Contains(buf.String(), "holding 2 orphaned item(s) — the running-pipeline registry is unknown") {
				t.Errorf("log lacks the hold line: %q", buf.String())
			}
			if n := requests.Load(); n != 0 {
				t.Errorf("forge calls = %d, want 0", n)
			}
			if n := runningNumbers(as); len(n) != 2 {
				t.Errorf("Running = %v, want both items kept", n)
			}
			if k := retryKeys(as); len(k) != 2 || !k[recoveryRetryKey("O/a", 1)] || !k[recoveryRetryKey("O/a", 2)] {
				t.Errorf("retry set = %v, want o/a#1 and o/a#2", k)
			}
			if strings.Contains(buf.String(), "startup recovery — found") {
				t.Errorf("recovery ran despite the hold: %q", buf.String())
			}
		})
	}
}

// noLiveRuns is a known-empty run registry: nothing is running.
func noLiveRuns() ([]RunIssue, bool) { return nil, true }

// A held item is retried by runCycle itself once the registry answers, and an
// item that left Running meanwhile drops out of the retry set untouched. A
// paused scheduler retries nothing (#3555).
//
// Serial: redirects the standard logger (via withCapturedLog).
func TestRunCycle_RetriesHeldRecovery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  string
		reclaim bool
	}{
		{"running scheduler retries", "running", true},
		{"paused scheduler does not", "paused", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := withCapturedLog(t)
			as, _, seen := liveRunRecoveryScheduler(t)
			as.buildGraphFn = func(context.Context) (*depgraph.Graph, error) {
				return nil, errors.New("graph unavailable in test")
			}
			known := false
			as.OnLiveRunIssues(func() ([]RunIssue, bool) { return nil, known })
			items := []RunningItem{{Repo: "O/a", Number: 1}, {Repo: "O/a", Number: 2}}
			as.state.Running = append([]RunningItem(nil), items...)
			as.recoverOrphanedRunningItems(context.Background(), items)

			// #1 completed meanwhile; the registry is readable again.
			as.mu.Lock()
			as.state.Running = as.state.Running[1:]
			as.state.Status = tc.status
			as.mu.Unlock()
			known = true

			as.runCycle(context.Background())

			if seen.has("1") {
				t.Error("a forge request named #1, which had already left Running")
			}
			reclaimed := !containsInt(runningNumbers(as), 2)
			if reclaimed != tc.reclaim {
				t.Errorf("#2 reclaimed = %v, want %v; Running=%v log=%q", reclaimed, tc.reclaim, runningNumbers(as), buf.String())
			}
			if tc.reclaim && !seen.has("2") {
				t.Error("reclaim made no forge request for #2")
			}
			if tc.reclaim && len(retryKeys(as)) != 0 {
				t.Errorf("retry set = %v, want empty", retryKeys(as))
			}
		})
	}
}
