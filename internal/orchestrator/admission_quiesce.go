package orchestrator

// The quiesced restart (#3477 Part A). exec replaces the process without
// running a deferred call, so the autonomous loop is stopped and joined first:
// that is what releases the sleep assertion, whose `caffeinate -w <pid>` child
// would otherwise survive every update, because exec keeps the pid.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

// ErrRestarting is returned by Run and Start while the daemon quiesces for a
// self-update restart.
var ErrRestarting = errors.New("the daemon is restarting into an update")

// quiescePoll is how often Quiesce re-counts the tail of the stopped loop.
const quiescePoll = 100 * time.Millisecond

// SelfUpdater is the self-update controller, as the scheduler and the
// mismatch card's verb use it.
type SelfUpdater interface {
	// VerifyInstalled verifies what is installed for the mismatch card. It
	// runs under the attention store's lock, so it must not write to it.
	VerifyInstalled(ctx context.Context) (restarting bool, err error)
	// RevokeResume records that the operator paused or stopped the fleet, so
	// a restart must not start it again.
	RevokeResume()
}

// SetSelfUpdate attaches the self-update controller.
func (as *AutonomousScheduler) SetSelfUpdate(u SelfUpdater) {
	as.selfUpdate.Store(&u)
}

// VerifyInstalledBuild is the mismatch card's verb.
func (as *AutonomousScheduler) VerifyInstalledBuild(ctx context.Context) (restarting bool, err error) {
	u := as.selfUpdate.Load()
	if u == nil || *u == nil {
		return false, errors.New("this daemon has no self-update controller")
	}
	return (*u).VerifyInstalled(ctx)
}

// revokeResume tells the self-update that the operator paused or stopped.
// Called with as.mu released: the controller writes its marker.
func (as *AutonomousScheduler) revokeResume() {
	if u := as.selfUpdate.Load(); u != nil && *u != nil {
		(*u).RevokeResume()
	}
}

// ResumeAfterRestart reports whether the fleet is dispatching: the loop is up
// (or stopped only by a Quiesce), no Stop was requested, and its Status is
// "running" with no machine halt. A paused, halted or stopped fleet is not
// restarted into "running" by a self-update.
func (as *AutonomousScheduler) ResumeAfterRestart() bool {
	as.mu.Lock()
	defer as.mu.Unlock()
	up := as.running || (as.quiescing && as.quiescedLoop)
	return up && !as.stopRequested && as.state != nil && as.state.Status == "running" && !machineHalted(as.state)
}

// Quiesce prepares the restart: it seals the gate, confirms nothing is in
// flight, then stops and joins the loop without revoking the resume intent.
// A nil restore with a nil error means work is still in flight and nothing
// was changed. restore undoes the quiesce when the restart did not happen.
func (as *AutonomousScheduler) Quiesce(ctx context.Context) (restore func(), err error) {
	as.setSealed(true)
	// Sealed first, counted second: nothing starts between the count and the
	// restart.
	if len(as.InFlight()) > 0 {
		as.setSealed(false)
		return nil, nil
	}

	as.mu.Lock()
	if as.quiescing {
		as.mu.Unlock()
		return nil, ErrRestarting
	}
	as.quiescing = true
	as.quiescedLoop = as.running
	var exited chan struct{}
	if as.running {
		close(as.quiesceCh)
		exited = as.loopExit
	}
	as.mu.Unlock()

	restore = func() {
		if exited != nil {
			<-exited
		}
		as.setSealed(false)
		as.relaunch()
	}
	if exited != nil {
		select {
		case <-exited:
		case <-ctx.Done():
			// The process is shutting down and the loop ends with it.
			as.setSealed(false)
			return nil, ctx.Err()
		}
	}
	// The loop's last cycle may have left a board write or a status emit.
	for len(as.InFlight()) > 0 {
		select {
		case <-ctx.Done():
			restore()
			return nil, fmt.Errorf("quiesce for restart: %w", ctx.Err())
		case <-time.After(quiescePoll):
		}
	}
	return restore, nil
}

func (as *AutonomousScheduler) setSealed(sealed bool) {
	as.admission.mu.Lock()
	as.admission.sealed = sealed
	as.admission.mu.Unlock()
	if !sealed {
		as.admissionChanged()
	}
}

// exitQuiesced ends the loop for a restart. Status keeps what the fleet was,
// for a restore; disk says stopped, because a process that exec'd away did not
// die ungracefully (#274) and must not read as "running".
func (as *AutonomousScheduler) exitQuiesced() {
	as.mu.Lock()
	defer as.mu.Unlock()
	was := as.state.Status
	as.state.Status = "stopped"
	as.persistStateLocked()
	as.writeExitEvent("self-update")
	as.state.Status = was
	as.setRunningLocked(false)
	log.Printf("autonomous: loop quiesced for a self-update restart")
}

// relaunch restores the loop a Quiesce stopped. It does not go through
// claimRunLocked: that starts clean, and a pause must survive a failed exec.
func (as *AutonomousScheduler) relaunch() {
	as.mu.Lock()
	defer as.mu.Unlock()
	wasUp := as.quiescedLoop
	as.quiescing, as.quiescedLoop = false, false
	if !wasUp || as.running {
		return
	}
	if as.stopRequested {
		as.state.Status = "stopped"
		as.persistStateLocked()
		as.fireStatusChangeLocked()
		return
	}
	as.setRunningLocked(true)
	as.quiesceCh, as.loopExit = make(chan struct{}), make(chan struct{})
	as.persistStateLocked()
	as.fireStatusChangeLocked()
	as.spawnLoopLocked(as.loopCtx, true)
}

// RepoScope returns the repositories an active allowlist left in service, for
// a restart to restore. Empty means no allowlist.
func (as *AutonomousScheduler) RepoScope() []string {
	as.mu.Lock()
	defer as.mu.Unlock()
	if len(as.enabledRepos) == 0 {
		return nil
	}
	names := make([]string, 0, len(as.repos))
	for _, r := range as.repos {
		names = append(names, r.FullName())
	}
	return names
}

// RestoreRepoScope re-applies a scope saved before a restart. saved comes from
// a file agent stages can write, so it only narrows what this process already
// serves (ADR-011); with nothing in common the fleet must not start, because
// FilterRepos keeps every repository when none matches.
func (as *AutonomousScheduler) RestoreRepoScope(saved []string) error {
	if len(saved) == 0 {
		return nil
	}
	var keep []string
	as.mu.Lock()
	for _, r := range as.repos {
		if slices.ContainsFunc(saved, func(s string) bool { return strings.EqualFold(s, r.FullName()) }) {
			keep = append(keep, r.FullName())
		}
	}
	as.mu.Unlock()
	if len(keep) == 0 {
		return fmt.Errorf("none of the %d repositories the fleet was started for is served now", len(saved))
	}
	as.FilterRepos(keep)
	return nil
}
