package ipc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/providerkey"
	"github.com/nightgauge/nightgauge/internal/state"
)

// featureProviderKeyGrant is advertised in ipc.ready when the daemon serves
// providerKey.acquire and providerKey.settle (#4226). An extension that does
// not see it never asks for a grant and runs its stages as before.
const featureProviderKeyGrant = "provider_key_grant"

// pendingProviderGrant is one grant acquire handed out and settle has not
// ended. It holds the grant (and so the key) in memory only.
type pendingProviderGrant struct {
	grant   providerkey.Grant
	runID   string
	repo    string
	stage   string
	rs      *state.RuntimeState
	cleanup func()
}

// providerGrants is the server's table of open grants, keyed by grant id.
type providerGrants struct {
	mu   sync.Mutex
	open map[string]*pendingProviderGrant
}

func (g *providerGrants) put(p *pendingProviderGrant) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("grant id: %w", err)
	}
	id := hex.EncodeToString(b[:])
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.open == nil {
		g.open = map[string]*pendingProviderGrant{}
	}
	g.open[id] = p
	return id, nil
}

// take removes and returns the grant id names, refusing an unknown or
// already-settled id and one issued to another run; a refused id stays as it
// was.
func (g *providerGrants) take(id, runID string) (*pendingProviderGrant, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.open[id]
	if p == nil {
		return nil, fmt.Errorf("providerKey.settle: unknown or already settled grant")
	}
	if p.runID != runID {
		return nil, fmt.Errorf("providerKey.settle: grant belongs to another run")
	}
	delete(g.open, id)
	return p, nil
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
	if halt {
		rt.BeginStage(state.PipelineStage(p.Stage))
		rt.SetStageError(state.PipelineStage(p.Stage), reason)
		return &ProviderKeyAcquireResult{Halt: true, Reason: reason}, nil
	}
	if !grant.Granted() {
		return &ProviderKeyAcquireResult{Reason: reason}, nil
	}
	path, cleanup, err := writeProviderEnvFile(grant.Env)
	if err != nil {
		// Never carries the value. The stage runs on its default login.
		log.Printf("providerKey.acquire: %s %s: %v — the stage runs on the adapter's default login", p.Repo, p.Stage, err)
		s.scheduler.SettleProviderKey(grant, rt, p.RunID, p.Repo, p.Stage, false, 0, false)
		return &ProviderKeyAcquireResult{Reason: string(providerkey.ReasonNotDelivered)}, nil
	}
	id, err := s.providerGrants.put(&pendingProviderGrant{
		grant: grant, runID: p.RunID, repo: p.Repo, stage: p.Stage, rs: rt, cleanup: cleanup,
	})
	if err != nil {
		cleanup()
		s.scheduler.SettleProviderKey(grant, rt, p.RunID, p.Repo, p.Stage, false, 0, false)
		return nil, err
	}
	return &ProviderKeyAcquireResult{GrantID: id, ProviderEnvFile: path, Fingerprint: grant.Fingerprint, Reason: reason}, nil
}

// providerKeySettle ends a grant: not applied releases it and books nothing,
// applied books the cost, and a billing rejection marks the key exhausted.
func (s *Server) providerKeySettle(p ProviderKeySettleParams) error {
	pg, err := s.providerGrants.take(p.GrantID, p.RunID)
	if err != nil {
		return err
	}
	pg.cleanup()
	if s.scheduler != nil {
		s.scheduler.SettleProviderKey(pg.grant, pg.rs, pg.runID, pg.repo, pg.stage, p.Applied, p.CostUSD, p.BillingRejected)
	}
	s.persistGrantRuntime(pg.rs, pg.repo)
	return nil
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
