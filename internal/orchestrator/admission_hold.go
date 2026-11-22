package orchestrator

// Admission holds (#3477 Part A): the self-update's two.
//
// A hold stops new pipeline and refinement dispatches and nothing else. Runs
// already in flight finish; the fleet's Status, its backoffs, the breaker and
// every operator hold are untouched — which is why the drain does not reuse
// Pause, whose Resume resets all of them.
//
// There are two holds, each with one owner and its own release, and admission
// is stopped while either is set:
//
//   - the standing hold (HoldAdmission): a build that did not verify, could
//     not be restarted into or half installed. It belongs to the
//     self-update-mismatch card: a verified build (ReleaseHold) or the card's
//     Resume lifts it.
//   - the drain (DrainAdmission): one self-update check waiting to install.
//     It ends with that check (ReleaseDrain) or with the restart. Resume does
//     not lift it.
//
// Both live in memory only: the process that set one either restarts (and the
// new process decides afresh from the pending-verify marker) or releases it.

import (
	"fmt"
	"log"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/supervisorlog"
)

// HoldAdmission places the standing hold: no new dispatches until ReleaseHold
// or Resume. A drain in progress is untouched.
func (as *AutonomousScheduler) HoldAdmission(reason string) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.admissionHold = reason
	log.Printf("autonomous: admission held — %s", reason)
}

// ReleaseHold lifts the standing hold. A drain in progress keeps admission
// stopped.
func (as *AutonomousScheduler) ReleaseHold() {
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.admissionHold == "" {
		return
	}
	as.admissionHold = ""
	log.Printf("autonomous: admission hold released")
	as.rescanIfAdmittingLocked()
}

// DrainAdmission places a self-update drain's hold. Resume does not lift it,
// so nothing is admitted between the drain ending and the restart.
func (as *AutonomousScheduler) DrainAdmission(reason string) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.admissionDrain = reason
	log.Printf("autonomous: admission held for a drain — %s", reason)
}

// ReleaseDrain lifts the drain's hold. A standing hold keeps admission
// stopped: a failed install of a later build says nothing about the build
// whose mismatch card is open.
func (as *AutonomousScheduler) ReleaseDrain() {
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.admissionDrain == "" {
		return
	}
	as.admissionDrain = ""
	log.Printf("autonomous: drain hold released")
	as.rescanIfAdmittingLocked()
}

// rescanIfAdmittingLocked rescans once no hold is left. Caller holds mu.
func (as *AutonomousScheduler) rescanIfAdmittingLocked() {
	if as.admissionHoldReasonLocked() != "" {
		return
	}
	select {
	case as.rescanCh <- struct{}{}:
	default:
	}
}

// admissionHoldReasonLocked returns why admission is stopped, "" when it is
// not. Caller holds mu.
func (as *AutonomousScheduler) admissionHoldReasonLocked() string {
	if as.admissionHold != "" {
		return as.admissionHold
	}
	return as.admissionDrain
}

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
		Body: detail + "\n\nNo new work is admitted. Install the CLI and the editor extension of that build " +
			"(or roll back), then restart the daemon: a build that verifies resumes on its own. " +
			"Resume admits work on whatever is installed now.",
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
	resolved, err := as.attention.AutoResolveKey(producerSelfUpdateMismatch, keySelfUpdateMismatch, evidence)
	if err != nil {
		log.Printf("attention: auto-resolve %q failed (fail-open): %v", keySelfUpdateMismatch, err)
	}
	if resolved {
		as.NoteSupervisor(supervisorlog.KindCard, producerSelfUpdateMismatch+" auto-resolved: "+evidence)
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
		Body: detail + "\n\nNothing changed: the daemon keeps running the installed build, and a self-update-mismatch " +
			"hold, if one is open, still stands. " +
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
	resolved, err := as.attention.AutoResolveKey(producerSelfUpdateInstallFailed, keySelfUpdateInstallFailed, evidence)
	if err != nil {
		log.Printf("attention: auto-resolve %q failed (fail-open): %v", keySelfUpdateInstallFailed, err)
	}
	if resolved {
		as.NoteSupervisor(supervisorlog.KindCard, producerSelfUpdateInstallFailed+" auto-resolved: "+evidence)
	}
}
