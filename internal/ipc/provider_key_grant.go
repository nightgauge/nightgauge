package ipc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/nightgauge/nightgauge/internal/intelligence/routing"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/providerkey"
	"github.com/nightgauge/nightgauge/internal/state"
)

// featureProviderKeyGrant is advertised in ipc.ready when the daemon serves
// providerKey.acquire and providerKey.settle (#4226). An extension that does
// not see it never asks for a grant and runs its stages as before.
const featureProviderKeyGrant = "provider_key_grant"

// providerGrantExpiryMargin is added to a stage's largest possible timeout to
// give its grant's deadline: time for the spawn before the stage and the settle
// after it.
const providerGrantExpiryMargin = 15 * time.Minute

// providerGrantCheckInterval is how often the daemon looks for grants past
// their deadline.
const providerGrantCheckInterval = time.Minute

// pendingProviderGrant is one grant acquire handed out and settle has not
// ended. It holds the grant (and so the key) in memory only.
type pendingProviderGrant struct {
	grant providerkey.Grant
	runID string
	repo  string
	stage string
	rs    *state.RuntimeState
	// issue sets the fields below. deadline is never recomputed.
	envFile  string
	cleanup  func()
	deadline time.Time
}

// expiredProviderGrant is what a late settle needs of a grant this process
// expired. It never holds the key, the grant or the env file's path.
type expiredProviderGrant struct {
	fingerprint string
	runID       string
	repo        string
	stage       string
	bookedUSD   float64
}

// providerGrants is the server's table of grants, keyed by grant id.
//
// mu is held across the whole end of a grant: leaving the table, removing the
// env file, booking the ledger and, for an expiry, becoming an expired record.
// So a settle and an expiry of one grant cannot both win, a late settle never
// runs before the estimate it corrects is booked, and shutdown waits for a
// settle that is already booking. The work under it is short local file I/O, and
// none of it calls back into the table.
type providerGrants struct {
	mu   sync.Mutex
	open map[string]*pendingProviderGrant
	// expired is kept for the life of the process: a lost settle may arrive at
	// any time, and only lost settles leave a record.
	expired map[string]expiredProviderGrant
	// closed is set at shutdown; no grant is issued after it.
	closed bool
	// now is the clock, nil for time.Now. The monotonic reading is kept, so
	// deadlines pause with the machine as the stage timers do.
	now func() time.Time
	// checkEvery is the expiry check's interval, 0 for providerGrantCheckInterval.
	checkEvery time.Duration
}

func (g *providerGrants) interval() time.Duration {
	if g.checkEvery > 0 {
		return g.checkEvery
	}
	return providerGrantCheckInterval
}

func (g *providerGrants) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

// issue writes p's one-shot env file, fixes its deadline and adds it to the
// table. The file is written under the lock, so shutdown either sees the grant
// or refuses it before a file exists. No file remains after an error.
func (g *providerGrants) issue(p *pendingProviderGrant) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("grant id: %w", err)
	}
	id := hex.EncodeToString(b[:])
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return "", errors.New("the daemon is shutting down")
	}
	path, cleanup, err := writeProviderEnvFile(p.grant.Env)
	if err != nil {
		return "", err
	}
	p.envFile, p.cleanup = path, cleanup
	p.deadline = g.clock().Add(routing.MaxStageTimeout(p.stage) + providerGrantExpiryMargin)
	if g.open == nil {
		g.open = map[string]*pendingProviderGrant{}
	}
	g.open[id] = p
	return id, nil
}

// providerKeyAcquire runs the scheduler's provider-key gate for a stage the
// extension runs itself. A grant writes the key to a one-shot env file and
// returns its path; the key never travels in the response or a log line.
func (s *Server) providerKeyAcquire(ctx context.Context, p ProviderKeyAcquireParams) (*ProviderKeyAcquireResult, error) {
	if strings.TrimSpace(p.Repo) == "" || strings.TrimSpace(p.Stage) == "" {
		return nil, fmt.Errorf("providerKey.acquire: repo and stage are required")
	}
	res, err := s.resolveRun("providerKey.acquire", verbRunProgress, p.RunID, p.Repo, p.IssueNumber)
	if err != nil {
		return nil, err
	}
	if res.schedulerOwned {
		// The scheduler gates its own stages; a second grant would reserve twice.
		return &ProviderKeyAcquireResult{Reason: "scheduler_owned"}, nil
	}
	if s.scheduler == nil {
		return &ProviderKeyAcquireResult{Reason: string(providerkey.ReasonNoScope)}, nil
	}
	rt := res.rs
	grant, halt, reason := s.scheduler.AcquireProviderKey(ctx, orchestrator.ProviderKeyStageRequest{
		Repo: p.Repo, Issue: p.IssueNumber, Stage: p.Stage, Adapter: p.Adapter,
		EstimateUSD: p.EstimateUSD, WorkspaceRoot: s.workspaceRootPath(),
	}, rt)
	defer s.persistGrantRuntime(rt, p.Repo)
	if halt && grant.Holds() {
		// #4245: the stage waits for the operator. It did not start and did
		// not fail, so the run records neither.
		return &ProviderKeyAcquireResult{Halt: true, Reason: reason}, nil
	}
	if halt {
		rt.BeginStage(state.PipelineStage(p.Stage))
		rt.SetStageError(state.PipelineStage(p.Stage), reason)
		return &ProviderKeyAcquireResult{Halt: true, Reason: reason}, nil
	}
	if !grant.Granted() {
		return &ProviderKeyAcquireResult{Reason: reason}, nil
	}
	pg := &pendingProviderGrant{grant: grant, runID: p.RunID, repo: p.Repo, stage: p.Stage, rs: rt}
	id, err := s.providerGrants.issue(pg)
	if err != nil {
		// Never carries the value. The stage runs on its default login.
		log.Printf("providerKey.acquire: %s %s: %v — the stage runs on the adapter's default login", p.Repo, p.Stage, err)
		s.scheduler.SettleProviderKey(grant, rt, p.RunID, p.Repo, p.Stage, false, 0, false)
		return &ProviderKeyAcquireResult{Reason: string(providerkey.ReasonNotDelivered)}, nil
	}
	return &ProviderKeyAcquireResult{GrantID: id, ProviderEnvFile: pg.envFile, Fingerprint: grant.Fingerprint, Reason: reason}, nil
}

// providerKeySettle ends a grant: not applied releases it and books nothing,
// applied books the cost, and a billing rejection marks the key exhausted. A
// settle for a grant this process already expired corrects the booked estimate
// instead, and leaves the run's record alone: the run may have retired, and
// persisting it would bring its snapshot back.
func (s *Server) providerKeySettle(p ProviderKeySettleParams) error {
	pg, err := s.endProviderGrant(p)
	if err != nil {
		return err
	}
	if pg != nil {
		s.persistGrantRuntime(pg.rs, pg.repo)
	}
	return nil
}

// endProviderGrant applies a settle under the table's lock. It returns the
// grant it ended, nil for a late settle. An unknown or already-settled id and
// one issued to another run are refused and stay as they were.
func (s *Server) endProviderGrant(p ProviderKeySettleParams) (*pendingProviderGrant, error) {
	g := &s.providerGrants
	g.mu.Lock()
	defer g.mu.Unlock()
	pg := g.open[p.GrantID]
	late, isLate := g.expired[p.GrantID]
	switch {
	case pg == nil && !isLate:
		return nil, fmt.Errorf("providerKey.settle: unknown or already settled grant")
	case pg != nil && pg.runID != p.RunID, isLate && late.runID != p.RunID:
		return nil, fmt.Errorf("providerKey.settle: grant belongs to another run")
	case isLate:
		delete(g.expired, p.GrantID)
		if s.scheduler != nil {
			s.scheduler.SettleExpiredProviderKey(late.fingerprint, p.GrantID, late.repo, late.stage, late.bookedUSD, p.Applied, p.CostUSD, p.BillingRejected)
		}
		return nil, nil
	}
	delete(g.open, p.GrantID)
	pg.cleanup()
	if s.scheduler != nil {
		s.scheduler.SettleProviderKey(pg.grant, pg.rs, pg.runID, pg.repo, pg.stage, p.Applied, p.CostUSD, p.BillingRejected)
	}
	return pg, nil
}

// expireProviderGrants ends every open grant past its deadline (#4240): its env
// file is removed, its estimate is booked as unsettled and its reservation is
// released. all is the shutdown form: it ends every open grant and closes the
// table to new ones.
func (s *Server) expireProviderGrants(all bool) {
	g := &s.providerGrants
	g.mu.Lock()
	defer g.mu.Unlock()
	why := "no settle arrived before its deadline"
	if all {
		g.closed = true
		why = "the daemon is shutting down"
	}
	now := g.clock()
	for id, pg := range g.open {
		if !all && !now.After(pg.deadline) {
			continue
		}
		delete(g.open, id)
		pg.cleanup()
		rec := expiredProviderGrant{fingerprint: pg.grant.Fingerprint, runID: pg.runID, repo: pg.repo, stage: pg.stage}
		if s.scheduler != nil {
			rec.bookedUSD = s.scheduler.ExpireProviderKey(pg.grant, id, pg.runID, pg.repo, pg.stage)
		}
		if g.expired == nil {
			g.expired = map[string]expiredProviderGrant{}
		}
		g.expired[id] = rec
		log.Printf("provider key %s: grant for %s %s ended unsettled (%s) — $%.4f recorded of its $%.4f estimate", rec.fingerprint, rec.repo, rec.stage, why, rec.bookedUSD, pg.grant.ReservedUSD)
	}
}

// runProviderGrantChecks removes the key files an earlier daemon left behind,
// then expires overdue grants and re-checks the funding holds (#4245) on every
// tick until ctx ends.
func (s *Server) runProviderGrantChecks(ctx context.Context, ticks <-chan time.Time) {
	guardProviderGrantPass("startup key-file sweep", func() {
		sweepProviderEnvFiles(os.TempDir(), s.providerGrants.clock(), routing.LargestStageTimeout()+providerGrantExpiryMargin)
	})
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			guardProviderGrantPass("grant expiry check", func() { s.expireProviderGrants(false) })
			guardProviderGrantPass("funding-hold check", func() { s.scheduler.CheckProviderKeyHolds() })
		}
	}
}

// guardProviderGrantPass runs one pass and logs a panic instead of letting it
// take the daemon, and every in-flight run's IPC peer, down.
func guardProviderGrantPass(name string, pass func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("WARNING: PANIC in the provider-key %s: %v", name, r)
			log.Printf("Stack trace:\n%s", debug.Stack())
		}
	}()
	pass()
}

// persistGrantRuntime writes the run's snapshot after the gate recorded on
// it, best-effort, as notifyStageTransition does.
func (s *Server) persistGrantRuntime(rt *state.RuntimeState, repo string) {
	if rt == nil || repo == "" {
		return
	}
	if dir := s.pipelineStateDir(repo); dir != "" {
		if err := rt.Persist(dir); err != nil {
			log.Printf("providerKey: persist runtime snapshot failed (non-fatal): %v", err)
		}
	}
}
