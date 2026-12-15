package platform

import (
	"context"
	"sync"
	"testing"
	"time"
)

// fakeClock drives a phaseCoalescer deterministically: afterFunc records
// timers, advance fires those that are due.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []fakeTimer
}

type fakeTimer struct {
	at time.Time
	f  func()
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.timers = append(c.timers, fakeTimer{at: c.now.Add(d), f: f})
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []func()
	kept := c.timers[:0]
	for _, t := range c.timers {
		if !t.at.After(c.now) {
			due = append(due, t.f)
		} else {
			kept = append(kept, t)
		}
	}
	c.timers = kept
	c.mu.Unlock()
	for _, f := range due {
		f()
	}
}

func newTestCoalescer() (*phaseCoalescer, *fakeClock, *[]PipelineEvent) {
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	var mu sync.Mutex
	sent := &[]PipelineEvent{}
	c := newPhaseCoalescer(func(_ context.Context, e PipelineEvent) {
		mu.Lock()
		defer mu.Unlock()
		*sent = append(*sent, e)
	})
	c.now = clock.Now
	c.afterFunc = clock.AfterFunc
	return c, clock, sent
}

func phaseEvent(run, name string, idx int) PipelineEvent {
	return PipelineEvent{RunID: run, EventType: "stage_progress", Stage: "feature-dev",
		Phase: &PipelinePhase{Name: name, Index: idx, Total: 10, Status: "started"}}
}

func TestPhaseCoalescer_BurstSendsFirstAndLatest(t *testing.T) {
	c, clock, sent := newTestCoalescer()
	for i := 1; i <= 5; i++ {
		c.submit(context.Background(), phaseEvent("run-1", "p", i))
		clock.Advance(100 * time.Millisecond)
	}
	if len(*sent) != 1 || (*sent)[0].Phase.Index != 1 {
		t.Fatalf("within the window: sent %d events, want only the first", len(*sent))
	}
	clock.Advance(time.Second)
	if len(*sent) != 2 {
		t.Fatalf("after the window: sent %d events, want 2", len(*sent))
	}
	if got := (*sent)[1].Phase.Index; got != 5 {
		t.Errorf("trailing event carries index %d, want the latest (5)", got)
	}
}

func TestPhaseCoalescer_AtMostOnePerSecond(t *testing.T) {
	c, clock, sent := newTestCoalescer()
	var at []time.Time
	c.send = func(_ context.Context, e PipelineEvent) { *sent = append(*sent, e); at = append(at, clock.now) }
	for i := 1; i <= 40; i++ {
		c.submit(context.Background(), phaseEvent("run-1", "p", 1+i%10))
		clock.Advance(100 * time.Millisecond)
	}
	clock.Advance(2 * time.Second)
	for i := 1; i < len(at); i++ {
		if gap := at[i].Sub(at[i-1]); gap < time.Second {
			t.Fatalf("sends %d and %d are %v apart, want >= 1s", i-1, i, gap)
		}
	}
	if len(*sent) < 4 {
		t.Errorf("sent %d events over 4s of phases, want >= 4", len(*sent))
	}
}

func TestPhaseCoalescer_RunsAreIndependent(t *testing.T) {
	c, _, sent := newTestCoalescer()
	c.submit(context.Background(), phaseEvent("run-1", "p", 1))
	c.submit(context.Background(), phaseEvent("run-2", "p", 1))
	if len(*sent) != 2 {
		t.Fatalf("sent %d, want one per run (2)", len(*sent))
	}
}

func TestPhaseCoalescer_QuietRunSendsImmediately(t *testing.T) {
	c, clock, sent := newTestCoalescer()
	c.submit(context.Background(), phaseEvent("run-1", "p", 1))
	clock.Advance(1500 * time.Millisecond)
	c.submit(context.Background(), phaseEvent("run-1", "p", 2))
	if len(*sent) != 2 {
		t.Fatalf("sent %d, want 2 (window had elapsed)", len(*sent))
	}
}

func TestPhaseCoalescer_StateForgottenAfterFlush(t *testing.T) {
	c, clock, _ := newTestCoalescer()
	c.submit(context.Background(), phaseEvent("run-1", "p", 1))
	c.submit(context.Background(), phaseEvent("run-1", "p", 2))
	clock.Advance(time.Second) // trailing flush
	clock.Advance(time.Second) // cleanup after the flush's window
	clock.Advance(time.Second)
	if n := c.size(); n != 0 {
		t.Errorf("coalescer tracks %d runs after going quiet, want 0", n)
	}
}

// TestAnalyticsService_EmitPipelineEvent_RoutesOnlyPhaseEvents pins that only
// phase-bearing stage_progress events enter the coalescer.
func TestAnalyticsService_EmitPipelineEvent_RoutesOnlyPhaseEvents(t *testing.T) {
	s := NewAnalyticsService(&Client{})
	c, _, sent := newTestCoalescer()
	s.phases = c
	s.phasesOnce.Do(func() {})
	ph := phaseEvent("run-1", "p", 1)
	s.EmitPipelineEvent(context.Background(), ph)
	s.EmitPipelineEvent(context.Background(), ph)
	if len(*sent) != 1 {
		t.Fatalf("coalescer received %d sends, want 1 (second within window)", len(*sent))
	}
	if c.runs["run-1"].pending == nil {
		t.Error("second phase event was not parked as pending")
	}
}

// A held phase must never trail its stage's terminal event (#3455 review):
// discarding it leaves the armed timer nothing to send.
func TestPhaseCoalescer_DiscardDropsHeldPhase(t *testing.T) {
	c, clock, sent := newTestCoalescer()
	c.submit(context.Background(), phaseEvent("run-1", "p", 1))
	c.submit(context.Background(), phaseEvent("run-1", "p", 2))
	c.submit(context.Background(), phaseEvent("run-2", "p", 1))
	c.submit(context.Background(), phaseEvent("run-2", "p", 2))
	c.discard("run-1")
	clock.Advance(2 * time.Second)
	var run1, run2 int
	for _, e := range *sent {
		if e.RunID == "run-1" {
			run1++
		} else {
			run2++
		}
	}
	if run1 != 1 || run2 != 2 {
		t.Fatalf("sent run-1=%d run-2=%d, want 1 and 2: discard must drop only run-1's held phase", run1, run2)
	}
}

// Only a stage boundary drops the held phase (#3455 review round 2): a
// token-only stage_progress event must leave the latest phase pending.
func TestAnalyticsService_EmitPipelineEvent_DiscardsOnlyOnStageBoundary(t *testing.T) {
	s := NewAnalyticsService(&Client{})
	c, _, _ := newTestCoalescer()
	s.phases = c
	s.phasesOnce.Do(func() {})
	ctx := context.Background()
	s.EmitPipelineEvent(ctx, phaseEvent("run-1", "p", 1))
	s.EmitPipelineEvent(ctx, phaseEvent("run-1", "p", 2))
	s.EmitPipelineEvent(ctx, PipelineEvent{RunID: "run-1", EventType: "stage_progress", Stage: "feature-dev"})
	if c.runs["run-1"].pending == nil {
		t.Fatal("token-only stage_progress dropped the held phase; the latest phase must still win")
	}
	s.EmitPipelineEvent(ctx, PipelineEvent{RunID: "run-1", EventType: "stage_completed", Stage: "feature-dev"})
	if c.runs["run-1"].pending != nil {
		t.Fatal("stage_completed left the held phase pending; it would trail the terminal event")
	}
}

// TestPhaseCoalescer_SendBeforeCleanup pins the ordering inside submit (#3496):
// the immediate send runs outside the lock and scheduleCleanup runs after it,
// so a submit can land while that send is still in flight. That submit must
// be parked and flushed exactly once, and the in-flight send's cleanup must
// not forget the run while its pending event is waiting.
func TestPhaseCoalescer_SendBeforeCleanup(t *testing.T) {
	c, clock, _ := newTestCoalescer()
	entered := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var sent []int
	first := true
	c.send = func(_ context.Context, e PipelineEvent) {
		mu.Lock()
		block := first
		first = false
		sent = append(sent, e.Phase.Index)
		mu.Unlock()
		if block {
			close(entered)
			<-release
		}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		c.submit(context.Background(), phaseEvent("run-1", "p", 1))
	}()
	wait := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	wait(entered, "the first send")
	// The first send is in flight and its cleanup is not scheduled yet. A
	// submit that held the lock across send would block here, so it runs in a
	// goroutine with a bounded wait.
	second := make(chan struct{})
	go func() {
		defer close(second)
		c.submit(context.Background(), phaseEvent("run-1", "p", 2))
	}()
	wait(second, "a submit while a send is in flight (lock held across send?)")
	close(release)
	wait(done, "the first submit to return")

	if n := c.size(); n != 1 {
		t.Fatalf("tracking %d runs while a phase is pending, want 1", n)
	}
	// One window: the trailing flush and the first send's cleanup are both due.
	clock.Advance(time.Second)
	if n := c.size(); n != 1 {
		t.Fatalf("first send's cleanup forgot the run after the flush re-sent; size = %d", n)
	}
	clock.Advance(time.Second) // the flush's own cleanup
	mu.Lock()
	got := append([]int(nil), sent...)
	mu.Unlock()
	if len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("sends = %v, want [1 2]: the in-flight submit lost or double-sent", got)
	}
	if n := c.size(); n != 0 {
		t.Errorf("tracking %d runs after going quiet, want 0", n)
	}
}

// TestPhaseCoalescer_ConcurrentSubmit hammers submit from many goroutines
// across several runs (#3496); run it under -race. With the clock frozen
// inside one window each run sends exactly once immediately, then exactly
// once more on the trailing flush, carrying the latest submitted phase.
func TestPhaseCoalescer_ConcurrentSubmit(t *testing.T) {
	const goroutines, runs, perGoroutine = 16, 4, 50
	c, clock, _ := newTestCoalescer()
	var mu sync.Mutex
	sends := map[string][]int{}
	c.send = func(_ context.Context, e PipelineEvent) {
		mu.Lock()
		defer mu.Unlock()
		sends[e.RunID] = append(sends[e.RunID], e.Phase.Index)
	}
	runID := func(r int) string { return "run-" + string(rune('a'+r)) }

	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				r := (g + i) % runs
				c.submit(context.Background(), phaseEvent(runID(r), "p", 1+(g+i)%8))
			}
		}(g)
	}
	wg.Wait()
	// The latest phase of every run, submitted after the burst, still inside
	// the window: the trailing flush must carry it.
	const latest = 9
	for r := 0; r < runs; r++ {
		c.submit(context.Background(), phaseEvent(runID(r), "p", latest))
	}

	mu.Lock()
	for r := 0; r < runs; r++ {
		if n := len(sends[runID(r)]); n != 1 {
			t.Errorf("%s: %d sends inside one window, want 1", runID(r), n)
		}
	}
	mu.Unlock()

	clock.Advance(time.Second) // trailing flushes
	mu.Lock()
	for r := 0; r < runs; r++ {
		got := sends[runID(r)]
		if len(got) != 2 || got[1] != latest {
			t.Errorf("%s: sends = %v, want two with the latest (%d) last", runID(r), got, latest)
		}
	}
	mu.Unlock()

	clock.Advance(time.Second) // cleanups after the flushes
	if n := c.size(); n != 0 {
		t.Errorf("tracking %d runs after every window closed, want 0", n)
	}
}
