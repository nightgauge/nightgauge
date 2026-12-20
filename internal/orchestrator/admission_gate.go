package orchestrator

// The admission gate (#3477 Part A): the one predicate every run start in the
// daemon asks, and the count of what a restart would cut off.
//
// A start is refused while either self-update hold is set, unless that issue
// is already admitted: in the autonomous running set, processing in the queue,
// live in a run registry or holding a reservation. Without that exception a
// dispatch waiting in the extension's queue would wedge the drain that waits
// for it. Once the gate is sealed for a restart there is no exception.
//
// Only starts ask. The next stage of a run and a backtrack never do, so a run
// admitted before a hold continues through all its stages.
//
// gate.mu is a leaf lock: nothing is acquired under it, so it may be taken
// under as.mu and under the Scheduler's mu alike.

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nightgauge/nightgauge/internal/state"
)

// startReservationTTL bounds the reservation pipeline.admit makes for a start
// the extension performs: it ends when the run registers or after this long.
const startReservationTTL = 2 * time.Minute

// sealedReason is why a start is refused during the restart itself.
const sealedReason = "the daemon is restarting into an update"

// ErrAdmissionHeld is wrapped by every refusal of the admission gate.
var ErrAdmissionHeld = errors.New("new runs are held")

// RunRef names a run by its issue.
type RunRef struct {
	// Repo is owner/name, a bare name on the CLI queue path, or empty when the
	// caller could not resolve it.
	Repo  string
	Issue int
}

func (r RunRef) String() string { return fmt.Sprintf("%s#%d", r.Repo, r.Issue) }

// same reports whether two refs name one issue. A ref without an owner, or
// without a repository, matches what it could name.
func (r RunRef) same(o RunRef) bool {
	if r.Issue != o.Issue {
		return false
	}
	if r.Repo == "" || o.Repo == "" || strings.EqualFold(r.Repo, o.Repo) {
		return true
	}
	rOwner, rName := splitOwnerRepo(r.Repo)
	oOwner, oName := splitOwnerRepo(o.Repo)
	if rOwner == "" {
		rName = r.Repo
	}
	if oOwner == "" {
		oName = o.Repo
	}
	return (rOwner == "" || oOwner == "") && strings.EqualFold(rName, oName)
}

func containsRun(runs []RunRef, run RunRef) bool {
	return slices.ContainsFunc(runs, run.same)
}

type reservation struct {
	run RunRef
	// until is zero for a reservation its owner releases.
	until time.Time
}

// admissionGate holds the two holds, the seal and the reservations. The zero
// value is an open gate.
type admissionGate struct {
	mu       sync.Mutex
	standing string
	drain    string
	sealed   bool
	// grants counts admissions, so a count can tell that one happened while it
	// was reading the registries.
	grants   uint64
	nextID   uint64
	reserved map[uint64]reservation
}

func (g *admissionGate) reason() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reasonLocked()
}

func (g *admissionGate) reasonLocked() string {
	switch {
	case g.sealed:
		return sealedReason
	case g.standing != "":
		return g.standing
	}
	return g.drain
}

// admit decides and reserves in one critical section. known is the set of
// runs already admitted elsewhere; ttl zero means the caller releases.
func (g *admissionGate) admit(run RunRef, known []RunRef, ttl time.Duration) (func(), error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	g.pruneLocked(now)
	if g.sealed {
		return nil, fmt.Errorf("%w: %s", ErrAdmissionHeld, sealedReason)
	}
	if why := g.reasonLocked(); why != "" && !containsRun(known, run) && !containsRun(g.runsLocked(), run) {
		return nil, fmt.Errorf("%w: %s", ErrAdmissionHeld, why)
	}
	if g.reserved == nil {
		g.reserved = map[uint64]reservation{}
	}
	g.nextID++
	g.grants++
	id, r := g.nextID, reservation{run: run}
	if ttl > 0 {
		r.until = now.Add(ttl)
	}
	g.reserved[id] = r
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		delete(g.reserved, id)
	}, nil
}

func (g *admissionGate) pruneLocked(now time.Time) {
	for id, r := range g.reserved {
		if !r.until.IsZero() && !now.Before(r.until) {
			delete(g.reserved, id)
		}
	}
}

func (g *admissionGate) runsLocked() []RunRef {
	out := make([]RunRef, 0, len(g.reserved))
	for _, r := range g.reserved {
		out = append(out, r.run)
	}
	return out
}

func (g *admissionGate) reservations() (uint64, []RunRef) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pruneLocked(time.Now())
	return g.grants, g.runsLocked()
}

// registered ends the timed reservations of runs now seen in a registry: the
// registry counts them from here.
func (g *admissionGate) registered(live []RunRef) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, r := range g.reserved {
		if !r.until.IsZero() && containsRun(live, r.run) {
			delete(g.reserved, id)
		}
	}
}

// SetLiveRuns installs the daemon's view of the runs it serves that the
// scheduler does not execute itself: the extension's registered runs and the
// stages waiting on the IPC bridge. It is called with no scheduler lock held.
func (as *AutonomousScheduler) SetLiveRuns(live func() []RunRef) {
	as.liveRuns.Store(&live)
}

// runCensus is every run the daemon serves, read registry by registry. No two
// registry locks are held together.
type runCensus struct {
	pipelines   []RunRef
	refinements []RunRef
}

func (as *AutonomousScheduler) census() runCensus {
	var c runCensus
	as.mu.Lock()
	if as.state != nil {
		for _, r := range as.state.Running {
			c.pipelines = append(c.pipelines, RunRef{r.Repo, r.Number})
		}
		for _, r := range as.state.RefinementRunning {
			c.refinements = append(c.refinements, RunRef{r.Repo, r.Number})
		}
	}
	as.mu.Unlock()

	var registered []RunRef
	if as.scheduler != nil {
		c.pipelines = append(c.pipelines, as.scheduler.processingRuns()...)
		registered = as.scheduler.executingRuns()
	}
	if live := as.liveRuns.Load(); live != nil && *live != nil {
		registered = append(registered, (*live)()...)
	}
	as.admission.registered(registered)
	c.pipelines = append(c.pipelines, registered...)
	return c
}

// AdmitRun admits and reserves one run start, or returns an error wrapping
// ErrAdmissionHeld. The caller releases when the start has finished, which for
// a start that runs the pipeline itself is when the pipeline returns.
func (as *AutonomousScheduler) AdmitRun(repo string, issue int) (release func(), err error) {
	return as.admitRun(RunRef{repo, issue}, 0)
}

// ReserveRun admits a start the extension performs itself (pipeline.admit).
// The reservation ends when the run registers or after startReservationTTL.
func (as *AutonomousScheduler) ReserveRun(repo string, issue int) error {
	_, err := as.admitRun(RunRef{repo, issue}, startReservationTTL)
	return err
}

func (as *AutonomousScheduler) admitRun(run RunRef, ttl time.Duration) (func(), error) {
	release, err := as.admission.admit(run, nil, ttl)
	if err == nil {
		return release, nil
	}
	// Held: only now is it worth reading who is already admitted.
	return as.admission.admit(run, as.census().pipelines, ttl)
}

// InFlight names what a restart would cut off: every run this daemon serves
// (autonomous, refinement, manual, queue and extension-run), every admitted
// start, and tracked background work (board writes, a Dependabot merge, a
// judgment call). The scheduler-lifetime refinement loop is not counted: it
// never ends on its own.
func (as *AutonomousScheduler) InFlight() []string {
	// Reservations are read on both sides of the registries: a start moving
	// from its reservation into a registry is seen by one of the reads.
	before, reservedBefore := as.admission.reservations()
	c := as.census()
	after, reservedAfter := as.admission.reservations()

	var runs []RunRef
	add := func(refs ...RunRef) {
		for _, r := range refs {
			if !containsRun(runs, r) {
				runs = append(runs, r)
			}
		}
	}
	add(c.pipelines...)
	add(reservedBefore...)
	add(reservedAfter...)

	out := make([]string, 0, len(runs)+len(c.refinements)+1)
	for _, r := range runs {
		out = append(out, r.String())
	}
	for _, r := range c.refinements {
		out = append(out, "refinement of "+r.String())
	}
	sort.Strings(out)
	if bg := as.bgInFlight.Load() - as.bgResident.Load(); bg > 0 {
		out = append(out, fmt.Sprintf("%d background task(s)", bg))
	}
	if len(out) == 0 && before != after {
		out = append(out, "a run being admitted")
	}
	return out
}

// admit asks the gate for a start this scheduler makes. A scheduler with no
// autonomous scheduler attached has no holds.
func (s *Scheduler) admit(repo string, issue int) (func(), error) {
	if as := s.admitter.Load(); as != nil {
		return as.AdmitRun(repo, issue)
	}
	return func() {}, nil
}

// dequeueAdmission returns the gate check for one dequeue pass. It reads who
// is already admitted now, because the pass itself holds s.mu. A granted item
// is released once the pass has marked it processing.
func (s *Scheduler) dequeueAdmission() func(repo string, issue int) (func(), error) {
	as := s.admitter.Load()
	if as == nil {
		return func(string, int) (func(), error) { return func() {}, nil }
	}
	known := as.census().pipelines
	return func(repo string, issue int) (func(), error) {
		return as.admission.admit(RunRef{repo, issue}, known, 0)
	}
}

// processingRuns lists the queue items this process handed out and that are
// still processing. An item left processing on disk by a process that is gone
// is not a run this daemon serves and must not wedge a drain.
func (s *Scheduler) processingRuns() []RunRef {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []RunRef
	for _, item := range s.queue {
		if item.Status == "processing" && s.handedOut[repoIssueKey(item.Repo, item.IssueNumber)] {
			out = append(out, RunRef{item.Repo, item.IssueNumber})
		}
	}
	return out
}

// executingRuns lists the runs this scheduler is executing.
func (s *Scheduler) executingRuns() []RunRef {
	s.activeRuntimesMu.Lock()
	runtimes := make([]*state.RuntimeState, 0, len(s.activeRuntimes))
	for _, rt := range s.activeRuntimes {
		runtimes = append(runtimes, rt)
	}
	s.activeRuntimesMu.Unlock()
	out := make([]RunRef, 0, len(runtimes))
	for _, rt := range runtimes {
		// The issue is set at construction; the repository can be seeded later.
		out = append(out, RunRef{rt.TargetRepo(), rt.IssueNumber})
	}
	return out
}

// requeueHeld puts an item RunQueue took off the list back as waiting: the
// gate refused it, so this pass did not consume it.
func (s *Scheduler) requeueHeld(item QueueItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.queueItemUnlocked(item.Repo, item.IssueNumber) != nil {
		return
	}
	s.queue = append(s.queue, item)
	s.recalculatePositions()
	s.persistQueue()
	s.emitQueueChangedUnlocked()
}

// announceAdmission tells the extension to look at the queue again: items the
// gate left waiting can start now.
func (s *Scheduler) announceAdmission() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.emitQueueChangedUnlocked()
}
