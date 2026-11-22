package orchestrator

// Admission hold (#3477 Part A): the self-update drain.
//
// A hold stops new pipeline and refinement dispatches and nothing else. Runs
// already in flight finish; the fleet's Status, its backoffs, the breaker and
// every operator hold are untouched — which is why the drain does not reuse
// Pause, whose Resume resets all of them. The hold lives in memory only: the
// process that set it either restarts (and the new process decides afresh
// from the pending-verify marker) or releases it.
//
// Resume releases a hold too. It is the operator's explicit "go again", and
// it is the option the self-update-mismatch card binds. It does not release a
// drain's hold (DrainAdmission): that one ends in a restart or a release.

import (
	"fmt"
	"log"

	"github.com/nightgauge/nightgauge/internal/attention"
)

// HoldAdmission stops new dispatches until ReleaseAdmission or Resume.
func (as *AutonomousScheduler) HoldAdmission(reason string) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.admissionHold = reason
	as.admissionHoldPinned = false
	log.Printf("autonomous: admission held — %s", reason)
}

// DrainAdmission stops new dispatches for a self-update drain. Unlike
// HoldAdmission, Resume does not lift it: only ReleaseAdmission (the install
// failed) or HoldAdmission (the restart failed, and the operator now decides)
// does, so nothing is admitted between the drain ending and the restart.
func (as *AutonomousScheduler) DrainAdmission(reason string) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.admissionHold = reason
	as.admissionHoldPinned = true
	log.Printf("autonomous: admission held for a drain — %s", reason)
}

// ReleaseAdmission lifts either hold and rescans.
func (as *AutonomousScheduler) ReleaseAdmission() {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.admissionHoldPinned = false
	if as.admissionHold == "" {
		return
	}
	as.admissionHold = ""
	log.Printf("autonomous: admission hold released")
	select {
	case as.rescanCh <- struct{}{}:
	default:
	}
}

// admissionHoldReasonLocked returns the hold reason, "" when none. Caller holds mu.
func (as *AutonomousScheduler) admissionHoldReasonLocked() string { return as.admissionHold }

// InFlight counts what a restart would cut off: pipeline and refinement runs
// that have not finished, and tracked background work (board writes, a
// Dependabot merge, a judgment call). The scheduler-lifetime refinement loop
// is not counted: it never ends on its own.
func (as *AutonomousScheduler) InFlight() int {
	bg := int(as.bgInFlight.Load() - as.bgResident.Load())
	if bg < 0 {
		bg = 0
	}
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.state == nil {
		return bg
	}
	return len(as.state.Running) + len(as.state.RefinementRunning) + bg
}

// ResumeAfterRestart reports whether the fleet is dispatching: the loop is up
// and its Status is "running" with no machine halt. A paused, halted or
// stopped fleet is not restarted into "running" by a self-update.
func (as *AutonomousScheduler) ResumeAfterRestart() bool {
	if !as.IsRunning() {
		return false
	}
	as.mu.Lock()
	defer as.mu.Unlock()
	return as.state != nil && as.state.Status == "running" && !machineHalted(as.state)
}

// producerSelfUpdateMismatch names the card for a self-update that did not
// verify or could not restart. Fleet-scoped: there is one daemon binary.
const (
	producerSelfUpdateMismatch = "self-update-mismatch"
	keySelfUpdateMismatch      = producerSelfUpdateMismatch + ":fleet"
)

// RaiseSelfUpdateMismatch surfaces a build that was installed but does not
// verify, or that the daemon could not restart into. Admission stays held:
// the card's Resume is the operator's decision to run on what is installed.
func (as *AutonomousScheduler) RaiseSelfUpdateMismatch(want, detail string) {
	if as == nil {
		return
	}
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keySelfUpdateMismatch,
		Kind:           attention.KindResume,
		Severity:       attention.SeverityBlockingFleet,
		Title:          fmt.Sprintf("Self-update to %s did not verify — admission held", want),
		Body: detail + "\n\nNo new work is admitted. Reinstall the build (or roll back), then restart the daemon: " +
			"a build that verifies resumes on its own. Resume admits work on whatever is installed now.",
		Producer:      producerSelfUpdateMismatch,
		Standing:      true,
		Fingerprint:   "want:" + want,
		Context:       attention.Context{Blocker: detail},
		Options:       []attention.Option{{ID: "resume", Label: "Resume on the installed build", Verb: attention.VerbAutonomousResume, Style: attention.StyleDefault}, noopOption("keep-held", "Keep held")},
		DefaultAction: "keep-held",
		ExpiresAt:     standingExpiry(),
	})
}

// ResolveSelfUpdateMismatch retracts the card once a build verifies.
func (as *AutonomousScheduler) ResolveSelfUpdateMismatch(evidence string) {
	if as == nil || as.attention == nil {
		return
	}
	if _, err := as.attention.AutoResolveKey(producerSelfUpdateMismatch, keySelfUpdateMismatch, evidence); err != nil {
		log.Printf("attention: auto-resolve %q failed (fail-open): %v", keySelfUpdateMismatch, err)
	}
}

// producerSelfUpdateInstallFailed names the card for a published build this
// machine could not install. Admission is not held: the running build keeps
// working, and the controller backs off instead of draining every poll.
const (
	producerSelfUpdateInstallFailed = "self-update-install-failed"
	keySelfUpdateInstallFailed      = producerSelfUpdateInstallFailed + ":fleet"
)

// RaiseSelfUpdateInstallFailed surfaces a build that cannot be installed here.
func (as *AutonomousScheduler) RaiseSelfUpdateInstallFailed(tag, detail string) {
	if as == nil {
		return
	}
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keySelfUpdateInstallFailed,
		Kind:           attention.KindHandoff,
		Severity:       attention.SeverityFYI,
		Title:          fmt.Sprintf("Self-update to %s could not be installed", tag),
		Body: detail + "\n\nNothing changed: the daemon keeps running the installed build and admits work as before. " +
			"It retries this build later and any newer build at once; the card clears when an install succeeds.",
		Producer:      producerSelfUpdateInstallFailed,
		Standing:      true,
		Fingerprint:   "tag:" + tag,
		Context:       attention.Context{Blocker: detail},
		Options:       []attention.Option{noopOption("ack", "Acknowledge")},
		DefaultAction: "ack",
		ExpiresAt:     standingExpiry(),
	})
}

// ResolveSelfUpdateInstallFailed retracts that card once an install succeeds.
func (as *AutonomousScheduler) ResolveSelfUpdateInstallFailed(evidence string) {
	if as == nil || as.attention == nil {
		return
	}
	if _, err := as.attention.AutoResolveKey(producerSelfUpdateInstallFailed, keySelfUpdateInstallFailed, evidence); err != nil {
		log.Printf("attention: auto-resolve %q failed (fail-open): %v", keySelfUpdateInstallFailed, err)
	}
}
