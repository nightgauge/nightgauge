package orchestrator

import (
	"context"
	"sync"
)

// SlotHolder is a scheduler whose own running runs share a WorkspaceSlotPool's
// ceiling (#3708). The AutonomousScheduler implements it.
type SlotHolder interface {
	// SlotsHeld returns the runs the holder counts as running, in total and
	// per "owner/repo". The pool calls it without its own lock held.
	SlotsHeld() (total int, byRepo map[string]int)
}

// WorkspaceSlotPool is one workspace's run slots, shared by the daemon's
// headless trigger runs and serve's autonomous scheduler (#3708). A trigger
// takes a slot with Acquire; the autonomous scheduler registers itself as the
// pool's SlotHolder and subtracts Held from its own dispatch headroom, so the
// two together never run more than the workspace ceiling, nor more than a
// repository's per-repo cap.
//
// The limits are read once at every acquire and wake, so a config edit or a
// throttle change reaches runs already waiting. Each side bounds its
// own dispatch against the combined count: the autonomous scheduler uses its
// runtime MaxConcurrent, the pool the configured ceiling.
//
// Lock order: the pool never calls its holder, nor fires its release hook,
// while holding its own lock, so the holder may call Held, HeldTotal, HeldFor
// and Wake under its own lock.
type WorkspaceSlotPool struct {
	limits   func(repo string) (ceiling, repoCap int)
	throttle *DispatchThrottle

	// admit serialises admissions: Acquire's check-and-take and the holder's
	// own check-and-append (#3708 review). Taken before the holder's lock and
	// before mu, never while either is held.
	admit sync.Mutex

	mu        sync.Mutex
	held      int
	heldBy    map[string]int
	freed     chan struct{} // closed and replaced at every release and Wake
	holder    SlotHolder
	onRelease func()
}

// NewWorkspaceSlotPool builds a pool. limits returns the workspace
// max-concurrent (values below 1 read as 1, then held to throttle) and repo's
// per-repo cap (a value below 1 caps nothing); a nil limits is a ceiling of 1.
func NewWorkspaceSlotPool(limits func(repo string) (ceiling, repoCap int), throttle *DispatchThrottle) *WorkspaceSlotPool {
	return &WorkspaceSlotPool{
		limits:   limits,
		throttle: throttle,
		heldBy:   map[string]int{},
		freed:    make(chan struct{}),
	}
}

// SetHolder registers the scheduler whose running runs count against the pool.
func (p *WorkspaceSlotPool) SetHolder(h SlotHolder) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.holder = h
}

// SetReleaseHook sets a hook fired, without the pool lock held, each time a
// pool-held slot is released.
func (p *WorkspaceSlotPool) SetReleaseHook(fn func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.onRelease = fn
}

// Limit is the configured ceiling (at least 1) held to the throttle in force;
// a throttle of 0 holds every run.
func (p *WorkspaceSlotPool) Limit() int {
	limit, _ := p.limitsFor("")
	return limit
}

// limitsFor reads the limits once: the throttle-held ceiling and repo's cap.
func (p *WorkspaceSlotPool) limitsFor(repo string) (limit, repoCap int) {
	configured := 1
	if p.limits != nil {
		configured, repoCap = p.limits(repo)
	}
	if configured < 1 {
		configured = 1
	}
	return p.throttle.Ceiling(configured), repoCap
}

// HeldTotal returns the slots the pool's acquirers hold.
func (p *WorkspaceSlotPool) HeldTotal() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held
}

// Held returns the slots the pool's acquirers hold, in total and per repo.
func (p *WorkspaceSlotPool) Held() (total int, byRepo map[string]int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	byRepo = make(map[string]int, len(p.heldBy))
	for r, n := range p.heldBy {
		byRepo[r] = n
	}
	return p.held, byRepo
}

// HeldFor returns the slots the pool's acquirers hold in repo.
func (p *WorkspaceSlotPool) HeldFor(repo string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.heldBy[repo]
}

// Wake makes every waiting Acquire re-check. The holder calls it whenever its
// running set shrinks.
func (p *WorkspaceSlotPool) Wake() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.wakeLocked()
}

func (p *WorkspaceSlotPool) wakeLocked() {
	close(p.freed)
	p.freed = make(chan struct{})
}

// Admit runs fn while no Acquire can check or take a slot, so a holder's
// capacity check and its own increment are one step against trigger runs.
// fn may call Held, HeldTotal, HeldFor and Wake, never Acquire or Admit. Call
// it without the holder's lock held: Acquire reads the holder under admit.
func (p *WorkspaceSlotPool) Admit(fn func()) {
	p.admit.Lock()
	defer p.admit.Unlock()
	fn()
}

// Acquire waits for a slot in repo, or for ctx. waiting is called once, with
// the combined running count and the limit, when the run has to wait. The
// returned release is idempotent.
func (p *WorkspaceSlotPool) Acquire(ctx context.Context, repo string, waiting func(running, limit int)) (func(), error) {
	notified := false
	for {
		var changed <-chan struct{}
		if p.throttle != nil {
			changed = p.throttle.Changed()
		}
		limit, repoLimit := p.limitsFor(repo)
		p.admit.Lock()
		p.mu.Lock()
		holder, freed := p.holder, p.freed
		p.mu.Unlock()
		holderTotal, holderBy := 0, map[string]int(nil)
		if holder != nil {
			holderTotal, holderBy = holder.SlotsHeld()
		}
		p.mu.Lock()
		if p.freed != freed {
			// A release or Wake landed while the holder was read: re-read.
			p.mu.Unlock()
			p.admit.Unlock()
			continue
		}
		running := p.held + holderTotal
		if running < limit && (repoLimit < 1 || p.heldBy[repo]+holderBy[repo] < repoLimit) {
			p.held++
			p.heldBy[repo]++
			p.mu.Unlock()
			p.admit.Unlock()
			var once sync.Once
			return func() { once.Do(func() { p.release(repo) }) }, nil
		}
		p.mu.Unlock()
		p.admit.Unlock()
		if !notified && waiting != nil {
			waiting(running, limit)
			notified = true
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-freed:
		case <-changed:
		}
	}
}

func (p *WorkspaceSlotPool) release(repo string) {
	p.mu.Lock()
	p.held--
	if p.heldBy[repo]--; p.heldBy[repo] <= 0 {
		delete(p.heldBy, repo)
	}
	p.wakeLocked()
	hook := p.onRelease
	p.mu.Unlock()
	if hook != nil {
		hook()
	}
}
