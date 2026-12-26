package ipc

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/workspacetest"
)

// TestQueueDropProcessing covers queue.dropProcessing, and runs both dequeue
// cases again from inside a multi-repository workspace (#3275).
//
// Serial: InsideAWorkspace changes the working directory (t.Chdir).
func TestQueueDropProcessing(t *testing.T) {
	plain := func() *orchestrator.Scheduler {
		return orchestrator.NewScheduler(nil, orchestrator.SchedulerConfig{})
	}
	t.Run("Handler", func(t *testing.T) { dropProcessingHandler(t, plain) })
	t.Run("HandlerWithoutAScheduler", dropProcessingWithoutAScheduler)
	t.Run("HandlerHandsBack", func(t *testing.T) { dropProcessingHandsBack(t, plain) })

	t.Run("InsideAWorkspace", func(t *testing.T) {
		_, repoA := workspacetest.TwoRepos(t)
		t.Chdir(repoA)
		// "rooted" reads both repositories and holds only through the no-client
		// guard in affinityBody. The empty-root guard behind "no root" is pinned
		// by TestRepoAffinity_NoRootReadsNoWorkingDirectoryPaths.
		schedulers := map[string]orchestrator.SchedulerConfig{
			"no root": {},
			"rooted":  {WorkspaceRoot: repoA},
		}
		for name, cfg := range schedulers {
			newSched := func() *orchestrator.Scheduler { return orchestrator.NewScheduler(nil, cfg) }
			t.Run(name, func(t *testing.T) {
				t.Run("Handler", func(t *testing.T) { dropProcessingHandler(t, newSched) })
				t.Run("HandlerHandsBack", func(t *testing.T) { dropProcessingHandsBack(t, newSched) })
			})
		}
	})
}

// queue.dropProcessing (#2396) is what a window reload or close does to the
// queue: the item a dispatch took goes with its run, every waiting item stays,
// and the answer is {"dropped": n}.
func dropProcessingHandler(t *testing.T, newSched func() *orchestrator.Scheduler) {
	t.Helper()
	sched := newSched()
	sched.SetTrustGate(permissiveGate())
	s := NewServer(nil, WithScheduler(sched))
	s.writer = &bytes.Buffer{}

	sched.QueueAddItem(
		orchestrator.QueueItem{Repo: "o/a", IssueNumber: 1, Title: "dispatched"},
		orchestrator.QueueItem{Repo: "o/a", IssueNumber: 2, Title: "triggered", RemoteRunID: "run-2"},
	)
	if taken := sched.DequeueIndependent(context.Background(), 1, nil); len(taken) != 1 || taken[0].IssueNumber != 1 {
		t.Fatalf("dequeue = %+v, want #1", taken)
	}

	out, err := s.methods["queue.dropProcessing"](context.Background(), nil)
	if err != nil {
		t.Fatalf("queue.dropProcessing: %v", err)
	}
	if encoded, _ := json.Marshal(out); string(encoded) != `{"dropped":1,"kept":0}` {
		t.Errorf("result = %s, want {\"dropped\":1,\"kept\":0}", encoded)
	}
	items := sched.GetState().Items
	if len(items) != 1 || items[0].IssueNumber != 2 || items[0].RemoteRunID != "run-2" || items[0].Status != "pending" {
		t.Errorf("queue = %+v, want only the waiting #2 with its platform run", items)
	}
}

func dropProcessingWithoutAScheduler(t *testing.T) {
	s := NewServer(nil)
	s.writer = &bytes.Buffer{}
	if _, err := s.methods["queue.dropProcessing"](context.Background(), nil); err == nil || !strings.Contains(err.Error(), errSchedulerNotConfigured) {
		t.Errorf("err = %v, want %q", err, errSchedulerNotConfigured)
	}
}

// The window names the dispatches it had not begun to start, and the dequeues
// whose answer it never read, by the dispatch token it passed to
// queue.dequeueIndependent: their items go back to waiting (#2396).
func dropProcessingHandsBack(t *testing.T, newSched func() *orchestrator.Scheduler) {
	t.Helper()
	sched := newSched()
	sched.SetTrustGate(permissiveGate())
	s := NewServer(nil, WithScheduler(sched))
	s.writer = &bytes.Buffer{}

	sched.QueueAddItem(
		orchestrator.QueueItem{Repo: "o/a", IssueNumber: 1, Title: "waits its turn"},
		orchestrator.QueueItem{Repo: "o/b", IssueNumber: 2, Title: "answer unread"},
	)
	dequeue := func(params string) {
		t.Helper()
		out, err := s.methods["queue.dequeueIndependent"](context.Background(), json.RawMessage(params))
		if err != nil {
			t.Fatalf("queue.dequeueIndependent: %v", err)
		}
		if items, _ := out.([]orchestrator.QueueItem); len(items) != 1 {
			t.Fatalf("dequeue %s = %+v, want one item", params, out)
		}
	}
	dequeue(`{"maxSlots":1,"runningItems":[],"dispatch":"fill-1"}`)
	dequeue(`{"maxSlots":1,"runningItems":[{"repo":"o/a","number":1}],"dispatch":"fill-2"}`)

	out, err := s.methods["queue.dropProcessing"](context.Background(), json.RawMessage(
		`{"handBack":[{"repo":"o/a","issueNumber":1,"remoteRunId":"run-1","remoteRunAttached":true}],"unanswered":["fill-2"]}`))
	if err != nil {
		t.Fatalf("queue.dropProcessing: %v", err)
	}
	if encoded, _ := json.Marshal(out); string(encoded) != `{"dropped":0,"kept":2}` {
		t.Errorf("result = %s, want {\"dropped\":0,\"kept\":2}", encoded)
	}
	items := sched.GetState().Items
	if len(items) != 2 || items[0].Status != "pending" || items[0].RemoteRunID != "run-1" || !items[0].RemoteRunAttached ||
		items[1].Status != "pending" || items[1].Repo != "o/b" {
		t.Errorf("queue = %+v, want both items waiting again, #1 serving run-1", items)
	}

	// The window is gone: the daemon dispatches nothing more.
	out, err = s.methods["queue.dequeueIndependent"](context.Background(), json.RawMessage(`{"maxSlots":2,"runningItems":[]}`))
	if err != nil {
		t.Fatalf("queue.dequeueIndependent after the drop: %v", err)
	}
	if items, _ := out.([]orchestrator.QueueItem); len(items) != 0 {
		t.Errorf("dequeue after the drop = %+v, want nothing", out)
	}

	if _, err := s.methods["queue.dropProcessing"](context.Background(), json.RawMessage(`{"handBack":"x"}`)); err == nil {
		t.Error("malformed params were accepted")
	}
}

// TestQueueComplete_HeldGoesBackToPending: held returns the item a run was
// deferred on for a funding decision (#4245); without it the item is removed.
func TestQueueComplete_HeldGoesBackToPending(t *testing.T) {
	t.Parallel()
	sched := orchestrator.NewScheduler(nil, orchestrator.SchedulerConfig{})
	sched.SetTrustGate(permissiveGate())
	s := NewServer(nil, WithScheduler(sched))
	s.writer = &bytes.Buffer{}
	sched.QueueAddItem(orchestrator.QueueItem{Repo: "o/a", IssueNumber: 1, Title: "held"})
	for _, params := range []string{`{"repo":"o/a","issueNumber":1,"held":true}`, `{"repo":"o/a","issueNumber":1}`} {
		if taken := sched.DequeueIndependent(context.Background(), 1, nil); len(taken) != 1 {
			t.Fatalf("before %s: dequeue = %+v, want #1", params, taken)
		}
		if _, err := s.methods["queue.complete"](context.Background(), json.RawMessage(params)); err != nil {
			t.Fatal(err)
		}
		items := sched.GetState().Items
		if strings.Contains(params, "held") {
			if len(items) != 1 || items[0].Status != "pending" || !items[0].FundingHeld {
				t.Fatalf("held: queue = %+v, want #1 pending", items)
			}
		} else if len(items) != 0 {
			t.Fatalf("completed: queue = %+v, want it empty", items)
		}
	}
}
