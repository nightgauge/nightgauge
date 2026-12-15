package orchestrator

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/depgraph"
)

func sharedPoolScheduler(maxConcurrent int, repos []depgraph.RepoConfig, perRepo int) *AutonomousScheduler {
	return &AutonomousScheduler{
		trustGateOverride: allWritersGate(),
		config:            AutonomousConfig{MaxConcurrent: maxConcurrent, PerRepoMax: perRepo},
		state:             &AutonomousState{},
		rescanCh:          make(chan struct{}, 1),
		scheduler:         &Scheduler{},
		repos:             repos,
	}
}

// With MaxConcurrent=N and one trigger holding a pool slot, the fill pass
// sizes itself to N-1 (#3708).
// Serial: asserts on wall-clock waits, which load stretches (#2950).
func TestSharedSlotPool_TriggerSlotLowersAutonomousHeadroom(t *testing.T) {
	as := sharedPoolScheduler(3, nil, 0)
	pool := NewWorkspaceSlotPool(poolLimits(3, 0), nil)
	as.SetSlotPool(pool)
	if got := as.slotAvailability().available; got != 3 {
		t.Fatalf("available with an empty pool = %d, want 3", got)
	}
	release, err := pool.Acquire(context.Background(), "o/a", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := as.slotAvailability().available; got != 2 {
		t.Fatalf("available with one trigger slot held = %d, want 2", got)
	}
	release()
	select {
	case <-as.rescanCh:
	default:
		t.Error("a released trigger slot did not wake the dispatch loop")
	}
	if got := as.slotAvailability().available; got != 3 {
		t.Fatalf("available after release = %d, want 3", got)
	}
}

// A trigger slot in repo R counts against R's per-repo cap (#3708).
// Serial: asserts on wall-clock waits, which load stretches (#2950).
func TestSharedSlotPool_TriggerSlotCountsAgainstRepoCap(t *testing.T) {
	repos := []depgraph.RepoConfig{{Owner: "o", Name: "a"}, {Owner: "o", Name: "b"}}
	as := sharedPoolScheduler(4, repos, 1)
	pool := NewWorkspaceSlotPool(poolLimits(4, 0), nil)
	as.SetSlotPool(pool)
	release, err := pool.Acquire(context.Background(), "o/a", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if got := as.runningCountFrom("o/a"); got != 1 {
		t.Fatalf("running in o/a = %d, want the trigger's slot counted", got)
	}
	if got := as.slotAvailability().available; got != 1 {
		t.Fatalf("available = %d, want 1: only o/b has room under per_repo_max 1", got)
	}
}

// poolLimits is a pool ceiling of n and a per-repo cap of perRepo.
func poolLimits(n, perRepo int) func(string) (int, int) {
	return func(string) (int, int) { return n, perRepo }
}

// waitForAcquire starts an Acquire in repo and returns its result channel,
// after checking it is still waiting.
func waitForAcquire(t *testing.T, pool *WorkspaceSlotPool, repo string) <-chan error {
	t.Helper()
	got := make(chan error, 1)
	go func() {
		release, err := pool.Acquire(context.Background(), repo, nil)
		if err == nil {
			release()
		}
		got <- err
	}()
	select {
	case <-got:
		t.Fatal("trigger acquired a slot autonomous already holds")
	case <-time.After(50 * time.Millisecond):
	}
	return got
}

func requireAcquired(t *testing.T, got <-chan error, why string) {
	t.Helper()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("trigger still waiting after %s", why)
	}
}

// A trigger waits while autonomous runs hold the ceiling, and a completed
// autonomous run wakes it through completeRun (#3708).
//
// Serial: swaps package var reconcileExecGh (via heldTestScheduler).
func TestSharedSlotPool_AutonomousCompletionWakesATrigger(t *testing.T) {
	as := heldTestScheduler(t)
	addRunning(as, "o/a", 1, "running")
	pool := NewWorkspaceSlotPool(poolLimits(1, 0), nil)
	as.SetSlotPool(pool)
	got := waitForAcquire(t, pool, "o/b")
	as.completeRun("o/a", 1, runCompletion{Success: true})
	as.drainBackground()
	requireAcquired(t, got, "completeRun")
}

// Pruning a running entry wakes a waiting trigger (#3708).
//
// Serial: asserts on wall-clock waits, which load stretches (#2950).
func TestSharedSlotPool_PruneWakesATrigger(t *testing.T) {
	as := sharedPoolScheduler(1, nil, 0)
	as.state.Running = []RunningItem{{Repo: "o/a", Number: 1}}
	pool := NewWorkspaceSlotPool(poolLimits(1, 0), nil)
	as.SetSlotPool(pool)
	got := waitForAcquire(t, pool, "o/b")
	as.pruneStateToRepos(map[string]bool{"o/b": true})
	requireAcquired(t, got, "pruneStateToRepos")
}

// A pending queue item is dequeued without consulting the pool, so a trigger
// counts it as taken and waits rather than overshooting the ceiling (#3708).
// Serial: asserts on wall-clock waits, which load stretches (#2950).
func TestSharedSlotPool_PendingItemCountsForTriggers(t *testing.T) {
	as := sharedPoolScheduler(1, nil, 0)
	as.state.Running = []RunningItem{{Repo: "o/a", Number: 1}}
	as.scheduler = &Scheduler{queue: []QueueItem{{Repo: "o/a", IssueNumber: 1, Status: "pending", AddedAt: time.Now()}}}
	if total, byRepo := as.SlotsHeld(); total != 1 || byRepo["o/a"] != 1 {
		t.Fatalf("SlotsHeld = %d %v, want the pending item counted", total, byRepo)
	}
	pool := NewWorkspaceSlotPool(poolLimits(1, 0), nil)
	as.SetSlotPool(pool)
	if _, err := acquireWithin(pool, "o/b", 100*time.Millisecond); err == nil {
		t.Fatal("acquire succeeded while a pending item held the only slot")
	}
}

// A trigger that takes the last slot after the fill pass counted it, but
// before the item joins the running set, defers the item (#3708 review).
func TestSharedSlotPool_AdmissionRecheckDefersItem(t *testing.T) {
	t.Parallel()
	as := sharedPoolScheduler(1, nil, 0)
	pool := NewWorkspaceSlotPool(poolLimits(1, 0), nil)
	as.SetSlotPool(pool)
	if got := as.slotAvailability().available; got != 1 {
		t.Fatalf("available = %d, want 1", got)
	}
	release, err := pool.Acquire(context.Background(), "o/a", nil)
	if err != nil {
		t.Fatal(err)
	}
	if as.admitToRunning(CandidateItem{Repo: "o/a", Number: 7}) {
		t.Fatal("admitted an item while the trigger held the only slot")
	}
	if as.enqueueItem(context.Background(), CandidateItem{Repo: "o/a", Number: 7}) {
		t.Fatal("enqueueItem reported a start for a deferred item, so the fill pass would count it")
	}
	if n := len(as.state.Running); n != 0 {
		t.Fatalf("running = %d, want 0", n)
	}
	release()
	if !as.admitToRunning(CandidateItem{Repo: "o/a", Number: 7}) {
		t.Fatal("item not admitted after the trigger released its slot")
	}
}

// Startup recovery clears the orphaned running set and wakes a waiting
// trigger (#3708).
//
// Serial: asserts on wall-clock waits, which load stretches (#2950).
func TestSharedSlotPool_RecoveryWakesATrigger(t *testing.T) {
	as := sharedPoolScheduler(1, nil, 0)
	as.state.Running = []RunningItem{{Repo: "o/a", Number: 1}}
	pool := NewWorkspaceSlotPool(poolLimits(1, 0), nil)
	as.SetSlotPool(pool)
	got := waitForAcquire(t, pool, "o/b")
	as.recoverOrphanedRunningItems(context.Background(), as.state.Running)
	requireAcquired(t, got, "recoverOrphanedRunningItems")
}

// Raising MaxConcurrent at runtime wakes a trigger waiting on the old
// ceiling, so it re-reads the limits rather than waiting for an unrelated
// release (#3708).
//
// Serial: asserts on wall-clock waits, which load stretches (#2950).
func TestSharedSlotPool_RaisingMaxConcurrentWakesATrigger(t *testing.T) {
	as := sharedPoolScheduler(1, nil, 0)
	as.state.Running = []RunningItem{{Repo: "o/a", Number: 1}}
	var ceiling atomic.Int32
	ceiling.Store(1)
	pool := NewWorkspaceSlotPool(func(string) (int, int) { return int(ceiling.Load()), 0 }, nil)
	as.SetSlotPool(pool)
	got := waitForAcquire(t, pool, "o/b")
	ceiling.Store(2)
	if prev, now := as.SetMaxConcurrent(2); prev != 1 || now != 2 {
		t.Fatalf("SetMaxConcurrent = (%d, %d), want (1, 2)", prev, now)
	}
	requireAcquired(t, got, "SetMaxConcurrent")
}

// A trigger holding a repository's last per-repo slot defers an autonomous
// item in that repository, but not in another (#3708 review).
func TestSharedSlotPool_AdmissionRecheckHonoursRepoCap(t *testing.T) {
	t.Parallel()
	as := sharedPoolScheduler(4, nil, 1)
	pool := NewWorkspaceSlotPool(poolLimits(4, 1), nil)
	as.SetSlotPool(pool)
	release, err := pool.Acquire(context.Background(), "o/a", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if as.admitToRunning(CandidateItem{Repo: "o/a", Number: 7}) {
		t.Fatal("admitted an o/a item while a trigger held o/a's only per-repo slot")
	}
	if !as.admitToRunning(CandidateItem{Repo: "o/b", Number: 8}) {
		t.Fatal("refused an o/b item although o/b has room")
	}
}
