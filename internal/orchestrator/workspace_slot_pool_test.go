package orchestrator

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/platform"
)

type stubSlotHolder struct {
	mu     sync.Mutex
	byRepo map[string]int
}

func (h *stubSlotHolder) SlotsHeld() (int, map[string]int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	total, out := 0, map[string]int{}
	for r, n := range h.byRepo {
		total += n
		out[r] = n
	}
	return total, out
}

func acquireWithin(p *WorkspaceSlotPool, repo string, d time.Duration) (func(), error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return p.Acquire(ctx, repo, nil)
}

// Serial: asserts on wall-clock waits, which load stretches (#2950).
func TestWorkspaceSlotPool_HolderAtCeilingBlocksUntilWake(t *testing.T) {
	h := &stubSlotHolder{byRepo: map[string]int{"o/a": 2}}
	p := NewWorkspaceSlotPool(poolLimits(2, 0), nil)
	p.SetHolder(h)
	if _, err := acquireWithin(p, "o/b", 30*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want a wait while the holder fills the ceiling", err)
	}
	got := make(chan error, 1)
	go func() { _, err := p.Acquire(context.Background(), "o/b", nil); got <- err }()
	time.Sleep(20 * time.Millisecond)
	h.mu.Lock()
	h.byRepo["o/a"] = 1
	h.mu.Unlock()
	p.Wake()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Wake did not let the waiter take the freed slot")
	}
}

// Serial: asserts on wall-clock waits, which load stretches (#2950).
func TestWorkspaceSlotPool_PerRepoCap(t *testing.T) {
	h := &stubSlotHolder{byRepo: map[string]int{"o/a": 1}}
	p := NewWorkspaceSlotPool(poolLimits(5, 1), nil)
	p.SetHolder(h)
	if _, err := acquireWithin(p, "o/a", 30*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want o/a held at its cap by the holder", err)
	}
	release, err := acquireWithin(p, "o/b", time.Second)
	if err != nil {
		t.Fatalf("o/b: %v, want a slot", err)
	}
	if _, err := acquireWithin(p, "o/b", 30*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second o/b: err = %v, want a wait at the cap", err)
	}
	release()
}

// Serial: asserts on wall-clock waits, which load stretches (#2950).
func TestWorkspaceSlotPool_ReleaseIsIdempotent(t *testing.T) {
	p := NewWorkspaceSlotPool(poolLimits(1, 0), nil)
	fired := 0
	p.SetReleaseHook(func() { fired++ })
	release, err := acquireWithin(p, "o/a", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if held, by := p.Held(); held != 1 || by["o/a"] != 1 {
		t.Fatalf("held %d %v, want 1 in o/a", held, by)
	}
	release()
	release()
	if held, by := p.Held(); held != 0 || len(by) != 0 {
		t.Fatalf("held %d %v after release, want 0", held, by)
	}
	if fired != 1 {
		t.Fatalf("release hook fired %d times, want 1", fired)
	}
}

// Serial: asserts on wall-clock waits, which load stretches (#2950).
func TestWorkspaceSlotPool_ThrottleChangeWakesWaiters(t *testing.T) {
	throttle := NewDispatchThrottle()
	throttle.Set(&platform.WorkspaceThrottle{MaxConcurrent: 0}, true)
	p := NewWorkspaceSlotPool(poolLimits(2, 0), throttle)
	got := make(chan error, 1)
	go func() { _, err := p.Acquire(context.Background(), "o/a", nil); got <- err }()
	time.Sleep(30 * time.Millisecond)
	select {
	case <-got:
		t.Fatal("acquired under a throttle of 0")
	default:
	}
	throttle.Set(nil, true)
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("lifting the throttle did not wake the waiter")
	}
}

// Serial: asserts on wall-clock waits, which load stretches (#2950).
func TestWorkspaceSlotPool_CancelLeaksNothing(t *testing.T) {
	p := NewWorkspaceSlotPool(poolLimits(1, 0), nil)
	release, err := acquireWithin(p, "o/a", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acquireWithin(p, "o/a", 20*time.Millisecond); err == nil {
		t.Fatal("want a context error")
	}
	release()
	if held, _ := p.Held(); held != 0 {
		t.Fatalf("held = %d, want 0", held)
	}
}
