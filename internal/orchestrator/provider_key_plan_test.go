package orchestrator

import (
	"context"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/providerkey"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"
)

// planGate is newTestGate over a prefer: subscription scope whose plan
// buckets are *limits.
func planGate(t *testing.T, onPlan string, keys *gateFakeKeys, limits *[]providerkey.PlanLimit) *providerKeyGate {
	t.Helper()
	sc := gateScope(10, config.OnExhaustedFallback, "acme/app")
	sc.Prefer, sc.OnPlanExhausted = config.PreferSubscription, onPlan
	g := newTestGate(t, sc, t.TempDir(), keys)
	g.resolver.PlanLimits = func(string, time.Time) []providerkey.PlanLimit { return *limits }
	return g
}

var gatePlanLimit = providerkey.PlanLimit{Bucket: "five_hour", ResetsAt: gateTestNow.Add(2 * time.Hour)}

// TestProviderKeyGate_PlanExhaustedGrantsAndRecords: through the scheduler's
// BeforeStage, a plan bucket at its limit under use_key grants the key and the
// run record says provider_auth: stored_key, provider_key_reason:
// plan_exhausted. After the reset the stage is back on the subscription.
// Serial: redirects the standard logger.
func TestProviderKeyGate_PlanExhaustedGrantsAndRecords(t *testing.T) {
	var buf strings.Builder
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })

	keys := &gateFakeKeys{}
	limits := []providerkey.PlanLimit{gatePlanLimit}
	g := planGate(t, config.OnPlanExhaustedUseKey, keys, &limits)
	rt := &state.RuntimeState{}
	grant, repos := g.BeforeStage("claude", "acme/app", "feature-dev", zero)
	if !grant.Granted() || grant.Decision.Reason != providerkey.ReasonPlanExhausted {
		t.Fatalf("plan out, use_key: %+v", grant)
	}
	if halt, _ := (&Scheduler{}).applyProviderKeyGrant(grant, repos, types.BoardItem{Number: 1, Repo: "acme/app"}, rt, state.StageFeatureDev); halt {
		t.Fatal("a plan-driven grant halted")
	}
	rec := rt.StageProviderAuth["feature-dev"]
	if rec.Auth != string(providerkey.AuthStoredKey) || rec.Reason != string(providerkey.ReasonPlanExhausted) {
		t.Fatalf("run record = %+v, want stored_key / plan_exhausted", rec)
	}
	logged := buf.String()
	if !strings.Contains(logged, "plan bucket five_hour is at its limit until 2026-12-10T14:00:00Z") {
		t.Fatalf("plan grant not logged with bucket and reset: %q", logged)
	}
	if strings.Contains(logged, gateTestKey) {
		t.Fatal("the log carries the key")
	}
	g.Release(grant)

	limits = nil // the bucket reset
	before := keys.calls
	rt = &state.RuntimeState{}
	grant, repos = g.BeforeStage("claude", "acme/app", "feature-dev", zero)
	if grant.Granted() || grant.Decision.Reason != providerkey.ReasonPreferSubscription || keys.calls != before {
		t.Fatalf("after the reset: %+v (keychain reads %d→%d)", grant, before, keys.calls)
	}
	(&Scheduler{}).applyProviderKeyGrant(grant, repos, types.BoardItem{Number: 1, Repo: "acme/app"}, rt, state.StageFeatureDev)
	if rec := rt.StageProviderAuth["feature-dev"]; rec.Auth != "" || rec.Reason != string(providerkey.ReasonPreferSubscription) {
		t.Fatalf("run record after the reset = %+v, want prefer_subscription and no auth", rec)
	}
}

// TestProviderKeyGate_PlanWaitNeverReadsTheKeychain: under wait the stage
// runs on the subscription with the plan out, and nothing is read.
func TestProviderKeyGate_PlanWaitNeverReadsTheKeychain(t *testing.T) {
	t.Parallel()
	keys := &gateFakeKeys{}
	limits := []providerkey.PlanLimit{gatePlanLimit}
	g := planGate(t, config.OnPlanExhaustedWait, keys, &limits)
	grant, _ := g.BeforeStage("claude", "acme/app", "feature-dev", zero)
	if grant.Granted() || grant.Decision.Reason != providerkey.ReasonPreferSubscription || grant.Unusable() || keys.calls != 0 {
		t.Fatalf("wait: %+v (keychain reads %d)", grant, keys.calls)
	}
}

// TestProviderKeyGate_PlanAdapterRuleStillApplies: a stage whose adapter is
// not in use_for.adapters gets no key even while the plan is out.
func TestProviderKeyGate_PlanAdapterRuleStillApplies(t *testing.T) {
	t.Parallel()
	keys := &gateFakeKeys{}
	limits := []providerkey.PlanLimit{gatePlanLimit}
	g := planGate(t, config.OnPlanExhaustedUseKey, keys, &limits)
	optIn(g.scope("anthropic"), "claude-sdk")
	grant, _ := g.BeforeStage("claude", "acme/app", "feature-dev", zero)
	if grant.Granted() || grant.Decision.Reason != providerkey.ReasonAdapterNotOptedIn || keys.calls != 0 {
		t.Fatalf("adapter not opted in: %+v (keychain reads %d)", grant, keys.calls)
	}
}

// TestAcquireProviderKey_PlanExhausted: the IPC path (a stage the extension
// runs) reaches the same decision and records the same reason.
func TestAcquireProviderKey_PlanExhausted(t *testing.T) {
	t.Parallel()
	keys := &gateFakeKeys{}
	limits := []providerkey.PlanLimit{gatePlanLimit}
	s := &Scheduler{}
	s.providerKey = planGate(t, config.OnPlanExhaustedUseKey, keys, &limits)
	s.providerKeyOnce.Do(func() {})
	req := ProviderKeyStageRequest{Repo: "acme/app", Issue: 1, Stage: "feature-dev", Adapter: "claude", EstimateUSD: 1}
	rt := &state.RuntimeState{}
	grant, halt, reason := s.AcquireProviderKey(context.Background(), req, rt)
	if halt || !grant.Granted() || reason != string(providerkey.ReasonPlanExhausted) {
		t.Fatalf("IPC plan grant: %+v halt=%v reason=%q", grant, halt, reason)
	}
	if rec := rt.StageProviderAuth["feature-dev"]; rec.Auth != string(providerkey.AuthStoredKey) || rec.Reason != string(providerkey.ReasonPlanExhausted) {
		t.Fatalf("IPC run record = %+v", rec)
	}
	s.providerKey.Release(grant)

	limits = nil
	rt = &state.RuntimeState{}
	before := keys.calls
	grant, halt, reason = s.AcquireProviderKey(context.Background(), req, rt)
	if halt || grant.Granted() || reason != string(providerkey.ReasonPreferSubscription) || keys.calls != before {
		t.Fatalf("IPC after the reset: %+v halt=%v reason=%q (keychain reads %d→%d)", grant, halt, reason, before, keys.calls)
	}
	if rec := rt.StageProviderAuth["feature-dev"]; rec.Auth != "" || rec.Reason != string(providerkey.ReasonPreferSubscription) {
		t.Fatalf("IPC run record after the reset = %+v", rec)
	}
}

func TestProviderKeyRecordReason_PlanExhausted(t *testing.T) {
	t.Parallel()
	g := providerkey.Grant{Auth: providerkey.AuthStoredKey, Env: map[string]string{"ANTHROPIC_API_KEY": "x"},
		Decision: providerkey.Decision{Allowed: true, Reason: providerkey.ReasonPlanExhausted}}
	if r := providerKeyRecordReason(g); r != "plan_exhausted" {
		t.Errorf("plan grant reason = %q", r)
	}
	g.Decision.Reason = providerkey.ReasonGranted
	if r := providerKeyRecordReason(g); r != "" {
		t.Errorf("ordinary grant reason = %q", r)
	}
}
