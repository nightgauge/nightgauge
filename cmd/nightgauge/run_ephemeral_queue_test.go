package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
)

// #3937: `run <N>` without --auto must not load, run or rewrite the checkout's
// persisted queue, which the daemon owns.
func TestRunSchedulerConfig_NonAutoIgnoresPersistedQueue(t *testing.T) {
	root := layouttest.Repo(t)
	data, err := json.Marshal(orchestrator.QueueState{
		SchemaVersion: "2.4", Status: "idle", UpdatedAt: time.Now().UTC(),
		Items: []orchestrator.QueueItem{{Repo: "acme/platform", IssueNumber: 900, Status: "pending", Position: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := layout.WriteCheckoutFile(root, layout.CheckoutQueueState, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	queuePath := layouttest.CheckoutPath(t, root, layout.CheckoutQueueState)
	before, err := os.ReadFile(queuePath)
	if err != nil || len(before) == 0 {
		t.Fatalf("read seeded queue: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{}}`))
	}))
	t.Cleanup(srv.Close)
	newSched := func(auto bool) *orchestrator.Scheduler {
		return orchestrator.NewScheduler(gh.NewClientWithURL("t", srv.URL),
			runSchedulerConfig(auto, orchestrator.SchedulerConfig{Owner: "acme", ProjectNumber: 1, WorkspaceRoot: root}))
	}

	s := newSched(false)
	if got := s.QueueList(); len(got) != 0 {
		t.Fatalf("non-auto run loaded %d item(s) from the daemon's queue: %+v", len(got), got)
	}
	s.QueueAdd(orchestrator.QueueEntry{Repo: "acme/platform", IssueNumber: 3937})
	if got := s.QueueList(); len(got) != 1 || got[0].IssueNumber != 3937 {
		t.Fatalf("non-auto queue = %+v, want only #3937", got)
	}
	after, err := os.ReadFile(queuePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("non-auto run rewrote the persisted queue:\nbefore %s\nafter  %s", before, after)
	}

	if got := newSched(true).QueueList(); len(got) != 1 || got[0].IssueNumber != 900 {
		t.Errorf("--auto must keep the persisted queue; got %+v", got)
	}
}

// repoRoots maps "owner/name" to a checkout, standing in for the scheduler.
type repoRoots map[string]string

func (r repoRoots) RepoRoot(repo string) (string, error) {
	if root, ok := r[repo]; ok {
		return root, nil
	}
	return "", fmt.Errorf("no checkout for %s", repo)
}

func TestRefuseHeldIssue(t *testing.T) {
	target, launch := layouttest.Repo(t), layouttest.Repo(t)
	roots := repoRoots{"acme/target": target, "acme/launch": launch}
	if err := refuseHeldIssue(roots, "acme/target", 3937); err != nil {
		t.Fatalf("no holder, got refusal: %v", err)
	}

	// A live child stands in for the daemon or a second terminal.
	child := startSleeper(t)
	body := fmt.Sprintf(`{"issue_number":3937,"run_id":"r","pid":%d}`, child)
	if err := os.WriteFile(layouttest.CheckoutPath(t, target, layout.CheckoutCurrentRun), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	err := refuseHeldIssue(roots, "acme/target", 3937)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("pid %d", child)) {
		t.Fatalf("refusal = %v, want one naming pid %d", err, child)
	}
	if err := refuseHeldIssue(roots, "acme/target", 42); err != nil {
		t.Errorf("a holder of #3937 refused #42: %v", err)
	}
	// The scan follows the run's target repo: the same number held in another
	// repo's clone is a different issue.
	if err := refuseHeldIssue(roots, "acme/launch", 3937); err != nil {
		t.Errorf("a holder of acme/target#3937 refused acme/launch#3937: %v", err)
	}
	if err := refuseHeldIssue(roots, "acme/unknown", 3937); err != nil {
		t.Errorf("an unresolvable target must be left to RunQueue: %v", err)
	}
}

// startSleeper spawns a live child process and returns its PID; the child is
// killed and reaped when the test ends.
func startSleeper(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleeper: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd.Process.Pid
}
