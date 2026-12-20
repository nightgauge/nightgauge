package orchestrator

// Self-clearing fleet-halt cards (#3477 Part C).
//
// The cascade breaker raises a blocking_fleet card when it trips. Resume is the
// only thing that clears the breaker, and until this file the
// card outlived it: the fleet was running again, the breaker window was empty,
// and the Action Center still said the fleet was stopped until an operator
// dismissed a card describing a condition that no longer held.
//
// The card is now STANDING, and each scheduler cycle re-observes its condition.
// It is retracted through the store's single retraction path
// (AutoResolveKeyIf) only when all three hold, read in one critical section,
// and no trip has happened since they were read:
//
//   - the scheduler status is "running";
//   - no machine halt is latched (#405) — a latched halt is a human gate;
//   - the cascade breaker is not tripped.
//
// Each of those is a POSITIVE observation, never "I could not look", so an
// unreadable state can only leave the card in place (docs/ATTENTION_PRODUCERS.md
// invariant 1). Nothing here clears the breaker or resumes the fleet: that is
// still the operator's Resume. This only notices that it happened.
//
// Quota halts raise no card. The Anthropic and GitHub quota cooldowns
// (applyQuotaCooldownLocked / applyGitHubQuotaCooldownLocked) suspend dispatch
// and clear themselves at the bucket's reset, so there is no quota card to
// retract; a quota pause that DID raise one would be retracted here by the same
// rule.

import (
	"fmt"
	"log"
	"time"

	"github.com/nightgauge/nightgauge/internal/supervisorlog"
)

// producerCascadeBreaker and keyCascadePause are the cascade card's sticky
// identity. Both shipped before the card was standing; an idempotency_key is
// durable identity, so they keep their values.
const (
	producerCascadeBreaker = "cascade-breaker"
	keyCascadePause        = "cascade-pause:fleet"
)

// cascadeHaltObservation is one read of everything the cascade card's
// condition depends on.
type cascadeHaltObservation struct {
	Status        string
	MachineHalted bool
	Tripped       bool
	InWindow      int
	Threshold     int
	Window        time.Duration
}

// cascadeHaltCleared reports whether obs shows the cascade halt over, and the
// evidence to record when it does. A cleared verdict needs the fleet running,
// no machine halt latched and the breaker untripped.
func cascadeHaltCleared(obs cascadeHaltObservation) (bool, string) {
	if obs.Status != "running" || obs.MachineHalted || obs.Tripped {
		return false, ""
	}
	return true, fmt.Sprintf(
		"scheduler status=running, no machine halt latched, cascade breaker not tripped (%d/%d failures in the last %s)",
		obs.InWindow, obs.Threshold, obs.Window)
}

// observeCascadeHalt reads the cascade card's condition in one critical
// section, so the status and the breaker cannot be read from two different
// moments.
func (as *AutonomousScheduler) observeCascadeHalt(now time.Time) cascadeHaltObservation {
	as.mu.Lock()
	defer as.mu.Unlock()
	obs := cascadeHaltObservation{}
	if as.state != nil {
		obs.Status = as.state.Status
		obs.MachineHalted = machineHalted(as.state)
	}
	if as.cascadeTracker != nil {
		obs.Tripped = as.cascadeTracker.IsTripped()
		obs.InWindow = as.cascadeTracker.CountInWindow(now)
		obs.Threshold = as.cascadeTracker.Threshold()
		obs.Window = as.cascadeTracker.Window()
	}
	return obs
}

// autoResolveFleetCards retracts the cascade card once its condition no longer
// holds. Runs at the top of each cycle, without as.mu held (the store lock is
// taken after as.mu is released; lock order #2528).
//
// cascadeTrips is the trip generation: it moves when the breaker trips,
// before that trip's card is raised. The retraction checks, inside the store's
// critical section and without as.mu (lock order #2528), that it is still the
// generation it observed, so a trip between the observation and the resolve
// keeps its card.
//
// cascadeSettled is one more than the generation last confirmed to have no
// open card, so the store is not scanned again until the next trip. It starts
// unsettled, so the first cycle after a restart looks once. Fail-open: a store
// error leaves it unsettled, so the next cycle tries again.
func (as *AutonomousScheduler) autoResolveFleetCards() {
	if as == nil || as.attention == nil {
		return
	}
	generation, settled := as.cascadeTrips.Load(), as.cascadeSettled.Load()
	if settled == generation+1 {
		return
	}
	cleared, evidence := cascadeHaltCleared(as.observeCascadeHalt(time.Now()))
	if !cleared {
		return
	}
	as.retractCascadeCard(generation, settled, evidence)
}

// retractCascadeCard retracts the card on evidence observed at generation.
func (as *AutonomousScheduler) retractCascadeCard(generation, settled uint64, evidence string) {
	resolved, current, err := as.attention.AutoResolveKeyIf(producerCascadeBreaker, keyCascadePause, evidence,
		func() bool { return as.cascadeTrips.Load() == generation })
	if err != nil {
		log.Printf("attention: auto-resolve %q failed (fail-open): %v", keyCascadePause, err)
		return
	}
	if !current {
		return
	}
	as.cascadeSettled.CompareAndSwap(settled, generation+1)
	if resolved {
		log.Printf("attention: retracted the cascade-breaker card — %s", evidence)
		as.NoteSupervisor(supervisorlog.KindCard, producerCascadeBreaker+" auto-resolved: "+evidence)
	}
}
