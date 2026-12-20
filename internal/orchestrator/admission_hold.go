package orchestrator

// Admission holds (#3477 Part A): the self-update's two.
//
// A hold stops new runs on every route the daemon serves (admission_gate.go)
// and nothing else. Runs already admitted finish; the fleet's Status, its
// backoffs, the breaker and every operator hold are untouched, which is why
// the drain does not reuse Pause, whose Resume resets all of them.
//
// There are two holds, each with one owner and its own release, and admission
// is stopped while either is set:
//
//   - the standing hold (HoldAdmission): a build that did not verify, could
//     not be restarted into or half installed. It belongs to the
//     self-update-mismatch card and only verification lifts it: at start, or
//     through that card's verify option.
//   - the drain (DrainAdmission): one self-update check waiting to install.
//     It ends with that check (ReleaseDrain) or with the restart.
//
// Resume touches neither: autonomous.start calls it too, and starting the loop
// says nothing about the build that is installed.
//
// The standing hold survives a restart through the pending-verify marker,
// which the starting process verifies before it admits anything.

import (
	"fmt"
	"log"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/supervisorlog"
)

// HoldAdmission places the standing hold: no new runs until ReleaseHold. A
// drain in progress is untouched.
func (as *AutonomousScheduler) HoldAdmission(reason string) {
	as.admission.mu.Lock()
	as.admission.standing = reason
	as.admission.mu.Unlock()
	log.Printf("autonomous: admission held — %s", reason)
}

// ReleaseHold lifts the standing hold. A drain in progress keeps admission
// stopped.
func (as *AutonomousScheduler) ReleaseHold() {
	as.admission.mu.Lock()
	was := as.admission.standing
	as.admission.standing = ""
	as.admission.mu.Unlock()
	if was == "" {
		return
	}
	log.Printf("autonomous: admission hold released")
	as.admissionChanged()
}

// DrainAdmission places a self-update drain's hold, so nothing new is admitted
// between the drain ending and the restart.
func (as *AutonomousScheduler) DrainAdmission(reason string) {
	as.admission.mu.Lock()
	as.admission.drain = reason
	as.admission.mu.Unlock()
	log.Printf("autonomous: admission held for a drain — %s", reason)
}

// ReleaseDrain lifts the drain's hold. A standing hold keeps admission
// stopped: a failed install of a later build says nothing about the build
// whose mismatch card is open.
func (as *AutonomousScheduler) ReleaseDrain() {
	as.admission.mu.Lock()
	was := as.admission.drain
	as.admission.drain = ""
	as.admission.mu.Unlock()
	if was == "" {
		return
	}
	log.Printf("autonomous: drain hold released")
	as.admissionChanged()
}

// admissionChanged wakes what waits on the gate once no hold is left: the
// autonomous scan and, through queue.changed, the extension's queue.
func (as *AutonomousScheduler) admissionChanged() {
	if as.admissionHoldReason() != "" {
		return
	}
	select {
	case as.rescanCh <- struct{}{}:
	default:
	}
	if as.scheduler != nil {
		as.scheduler.announceAdmission()
	}
}

// admissionHoldReason returns why admission is stopped, "" when it is not.
// The gate's lock is a leaf, so as.mu may be held.
func (as *AutonomousScheduler) admissionHoldReason() string {
	return as.admission.reason()
}

// producerSelfUpdateMismatch names the card for a self-update that did not
// verify or could not restart. Fleet-scoped: there is one daemon binary.
const (
	producerSelfUpdateMismatch = attention.ProducerSelfUpdateMismatch
	keySelfUpdateMismatch      = producerSelfUpdateMismatch + ":fleet"
)

// RaiseSelfUpdateMismatch surfaces a build that was installed but does not
// verify, or that the daemon could not restart into. Admission stays held
// until a build verifies: the card's one option verifies what is installed.
//
// The fingerprint carries the attempt. A resolution of an earlier attempt must
// not suppress this one's card: the hold would then have no card (#3081).
func (as *AutonomousScheduler) RaiseSelfUpdateMismatch(want, detail string) {
	if as == nil {
		return
	}
	as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: keySelfUpdateMismatch,
		Kind:           attention.KindResume,
		Severity:       attention.SeverityBlockingFleet,
		Title:          fmt.Sprintf("Self-update to %s did not verify — admission held", want),
		Body: detail + "\n\nNo new work is admitted until a build verifies; resuming or starting autonomous mode does not lift this hold. " +
			"Install the CLI and the editor extension of one version (this build, an earlier one to roll back, or a later one), " +
			"then choose Verify and use the installed build: the daemon restarts into it if it is not the running one. " +
			"A verified build admits work again, and the fleet resumes if it was running and has not been paused or stopped since. " +
			"While self_update.channel is set, a rollback is updated again at the next newer build the channel offers.",
		Producer:    producerSelfUpdateMismatch,
		Standing:    true,
		Fingerprint: fmt.Sprintf("want:%s;attempt:%d", want, time.Now().UnixNano()),
		Context:     attention.Context{Blocker: detail},
		Options: []attention.Option{{
			ID: "verify-installed", Label: "Verify and use the installed build",
			Verb: attention.VerbSelfUpdateVerifyInstalled, Style: attention.StyleDefault,
		}},
		DefaultAction: attention.ExpireNoop,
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
			"It retries this build later and any newer build at once; the card clears when an install succeeds or a build verifies.",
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
