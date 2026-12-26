package orchestrator

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/intelligence/complexity"
	"github.com/nightgauge/nightgauge/internal/intelligence/routing"
	"github.com/nightgauge/nightgauge/internal/providerkey"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"
)

// ProviderKeyStageRequest names one extension-run stage asking the
// provider-key gate for the stored key (#4226). Adapter is the adapter the
// extension will spawn; empty predicts it as the scheduler's IPC path does.
// EstimateUSD is the stage's cost estimate; zero asks the router.
type ProviderKeyStageRequest struct {
	Repo          string
	Issue         int
	Stage         string
	Adapter       string
	EstimateUSD   float64
	WorkspaceRoot string
}

// AcquireProviderKey runs the scheduler's provider-key gate for a stage the
// extension runs itself (HeadlessOrchestrator, #4226). It is the same gate
// and the same grant handling as the scheduler's own stage loop: the outcome
// is recorded on runtime, and an unusable key under on_exhausted: halt halts
// the scope's repositories and raises the card. A stage that waits on a
// funding decision (#4245) is halted too, with a grant whose Holds reports true
// and nothing recorded on runtime. The returned grant carries
// the key in Env; the caller hands it to the stage only through the one-shot
// env file and must end it with SettleProviderKey or, when no settle arrives,
// ExpireProviderKey.
func (s *Scheduler) AcquireProviderKey(ctx context.Context, req ProviderKeyStageRequest, runtime *state.RuntimeState) (grant providerkey.Grant, halt bool, reason string) {
	gate := s.providerKeyGateFor()
	if gate == nil {
		return providerkey.Grant{}, false, ""
	}
	adapter := req.Adapter
	if adapter == "" {
		cfg, err := config.LoadMerged(req.WorkspaceRoot)
		if err != nil {
			log.Printf("provider key: config unreadable, predicting %s's adapter without it: %v", req.Stage, err)
			cfg = nil
		}
		adapter, _ = keyGateAdapter(runtime, req.Stage, "", cfg, os.Getenv)
	}
	grant, scope := gate.BeforeStage(adapter, req.Repo, req.Stage, func() float64 {
		if req.EstimateUSD > 0 {
			return req.EstimateUSD
		}
		return routing.NewRouter(nil, req.WorkspaceRoot).Route(ctx, req.Stage, complexity.Score{}).EstimatedCost
	})
	item := types.BoardItem{Repo: req.Repo, Number: req.Issue}
	halt, reason = s.applyProviderKeyGrant(grant, scope, item, runtime, state.PipelineStage(req.Stage))
	if halt {
		gate.Release(grant)
		return providerkey.Grant{Provider: grant.Provider, Decision: grant.Decision}, true, reason
	}
	if !grant.Granted() {
		return providerkey.Grant{Provider: grant.Provider, Decision: grant.Decision}, false, string(grant.Decision.Reason)
	}
	return grant, false, string(grant.Decision.Reason)
}

// UseProviderKeyGateForTest installs a provider-key gate over scope, keys and
// a ledger in ledgerDir, with now as the resolver's clock, so another
// package's tests can drive AcquireProviderKey and SettleProviderKey without
// the OS keychain or the machine ledger. Tests only.
func (s *Scheduler) UseProviderKeyGateForTest(scope *config.ProviderAPIKeyScope, keys providerkey.KeySource, ledgerDir string, now func() time.Time) error {
	l, err := providerkey.Open(ledgerDir)
	if err != nil {
		return err
	}
	g := &providerKeyGate{
		scope:    func(string) *config.ProviderAPIKeyScope { return scope },
		resolver: &providerkey.Resolver{Keys: keys, Getenv: func(string) string { return "" }, Now: now},
		ledger:   l,
	}
	s.providerKeyOnce.Do(func() {})
	s.providerKey = g
	return nil
}

// SettleProviderKey ends a grant AcquireProviderKey returned. A grant whose
// env the stage never applied releases its reservation, books no spend and
// records the stage as run on the default login, as the scheduler does for
// StageRunResult.ProviderEnvWithheld. An applied grant books costUSD to the
// key's ledger; billingRejected marks the key exhausted.
func (s *Scheduler) SettleProviderKey(grant providerkey.Grant, runtime *state.RuntimeState, runID, repo, stage string, applied bool, costUSD float64, billingRejected bool) {
	gate := s.providerKeyGateFor()
	if gate == nil || !grant.Granted() {
		return
	}
	if !applied {
		log.Printf("provider key %s: not applied to %s %s — no spend is booked to it", grant.Fingerprint, repo, stage)
		gate.Release(grant)
		if runtime != nil {
			runtime.RecordProviderAuth(state.PipelineStage(stage), string(providerkey.AuthFallbackSubscription), grant.Fingerprint, string(providerkey.ReasonNotDelivered), grant.Provider, nil)
		}
		return
	}
	gate.RecordSpend(grant, runID, repo, stage, costUSD)
	if billingRejected {
		gate.MarkBillingRejected(grant, repo, stage)
	}
}

// ExpireProviderKey ends a grant AcquireProviderKey returned and nobody settled
// (#4240): the estimate is booked to the key as unsettled and the reservation is
// released. It returns the amount booked, which SettleExpiredProviderKey needs.
func (s *Scheduler) ExpireProviderKey(grant providerkey.Grant, grantID, runID, repo, stage string) (bookedUSD float64) {
	return s.providerKeyGateFor().RecordUnsettled(grant, grantID, runID, repo, stage)
}

// SettleExpiredProviderKey applies a settle that arrived after
// ExpireProviderKey: the booked estimate becomes the reported cost, or zero when
// the stage never applied the key, and billingRejected marks the key exhausted.
// It takes the fingerprint because an expired grant's key is not kept.
func (s *Scheduler) SettleExpiredProviderKey(fp, grantID, repo, stage string, bookedUSD float64, applied bool, costUSD float64, billingRejected bool) {
	gate := s.providerKeyGateFor()
	if !applied {
		costUSD = 0
	}
	gate.CorrectUnsettled(fp, grantID, costUSD, bookedUSD)
	if applied && billingRejected {
		gate.MarkFingerprintBillingRejected(fp, repo+" "+stage)
	}
}
