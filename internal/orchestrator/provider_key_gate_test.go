package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/keychain"
	"github.com/nightgauge/nightgauge/internal/providerkey"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"
)

const gateTestKey = "sk-ant-gate-test-key-0123456789abcdef"

type gateFakeKeys struct{ calls int }

func (f *gateFakeKeys) ResolveProviderKey(keychain.Provider) (keychain.Result, error) {
	f.calls++
	return keychain.Result{Value: gateTestKey, Source: keychain.SourceKeychain}, nil
}

var gateTestNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func gateScope(cap float64, mode string, repos ...string) *config.ProviderAPIKeyScope {
	return &config.ProviderAPIKeyScope{
		Enabled:     true,
		UseFor:      config.ProviderKeyUseFor{Repos: repos},
		BudgetUSD:   &cap,
		Expires:     "2026-12-15",
		OnExhausted: mode,
	}
}

// newTestGate builds a gate over a temp ledger directory; reopening the same
// dir is a daemon restart.
func newTestGate(t *testing.T, sc *config.ProviderAPIKeyScope, dir string, keys *gateFakeKeys) *providerKeyGate {
	t.Helper()
	l, err := providerkey.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return &providerKeyGate{
		scope: func(string) *config.ProviderAPIKeyScope { return sc },
		resolver: &providerkey.Resolver{Keys: keys, Getenv: func(string) string { return "" },
			Now: func() time.Time { return gateTestNow }},
		ledger: l,
	}
}

func zero() float64 { return 0 }

// optIn sets the scope's use_for.adapters (#4225) and returns it.
func optIn(sc *config.ProviderAPIKeyScope, adapters ...string) *config.ProviderAPIKeyScope {
	sc.UseFor.Adapters = adapters
	return sc
}

func TestProviderKeyGate_InScopeGetsKeyAndRecordsCost(t *testing.T) {
	t.Parallel()
	keys := &gateFakeKeys{}
	// #4225 AC 3: an opted-in claude CLI stage is granted exactly as before.
	g := newTestGate(t, optIn(gateScope(10, "", "acme/app"), "claude"), t.TempDir(), keys)

	grant, _ := g.BeforeStage("claude", "acme/app", "feature-dev", zero)
	if grant.Env["ANTHROPIC_API_KEY"] != gateTestKey {
		t.Fatalf("in-scope opted-in claude stage not granted: %+v", grant)
	}
	g.RecordSpend(grant, "run-1", "acme/app", "feature-dev", 1.5)
	if got, _ := g.ledger.Spent(grant.Fingerprint); got != 1.5 {
		t.Fatalf("ledger spend = %v, want 1.5", got)
	}
}

func TestProviderKeyGate_OutOfScopeAndOtherAdaptersGetNothing(t *testing.T) {
	t.Parallel()
	keys := &gateFakeKeys{}
	g := newTestGate(t, gateScope(10, "", "acme/app"), t.TempDir(), keys)

	if grant, _ := g.BeforeStage("claude", "acme/other", "feature-dev", zero); grant.Env != nil || grant.Auth != providerkey.AuthNone ||
		grant.Decision.Reason == providerkey.ReasonAdapterNotOptedIn {
		t.Fatalf("out-of-scope run got %+v", grant)
	}
	if grant, _ := g.BeforeStage("opencode", "acme/app", "feature-dev", zero); grant.Env != nil {
		t.Fatalf("opencode stage got the Anthropic key: %+v", grant)
	}
	if keys.calls != 0 {
		t.Fatalf("keychain read %d times for stages the gate does not serve", keys.calls)
	}
	estimated := false
	_, _ = g.BeforeStage("claude", "acme/other", "feature-dev", func() float64 { estimated = true; return 0 })
	if estimated {
		t.Fatal("the stage estimate was computed for an out-of-scope run")
	}
}

func TestProviderKeyGate_CapCrossedMidQueueFallsBack(t *testing.T) {
	t.Parallel()
	keys := &gateFakeKeys{}
	g := newTestGate(t, gateScope(3, config.OnExhaustedFallback, "acme/app"), t.TempDir(), keys)
	s := &Scheduler{}
	item := types.BoardItem{Number: 7, Repo: "acme/app"}
	rt := &state.RuntimeState{}

	first, _ := g.BeforeStage("claude-sdk", "acme/app", "feature-dev", func() float64 { return 1 })
	if halt, _ := s.applyProviderKeyGrant(first, []string{"acme/app"}, item, rt, state.StageFeatureDev); halt || !first.Granted() {
		t.Fatalf("first stage: granted=%v halt=%v", first.Granted(), halt)
	}
	g.RecordSpend(first, "run", "acme/app", "feature-dev", 2.5)

	second, _ := g.BeforeStage("claude-sdk", "acme/app", "feature-dev", func() float64 { return 1 })
	halt, _ := s.applyProviderKeyGrant(second, []string{"acme/app"}, item, rt, state.StageFeatureValidate)
	if halt || second.Env != nil || second.Decision.Reason != providerkey.ReasonCapReached {
		t.Fatalf("second stage after the cap: halt=%v grant=%+v", halt, second)
	}
	got := rt.StageProviderAuth
	if got["feature-dev"].Auth != "stored_key" || got["feature-dev"].Fingerprint == "" {
		t.Errorf("granted stage record = %+v", got["feature-dev"])
	}
	if got["feature-validate"].Auth != "fallback_subscription" || got["feature-validate"].Reason != "cap_reached" {
		t.Errorf("fallback stage record = %+v", got["feature-validate"])
	}
}

func TestProviderKeyGate_Expiry(t *testing.T) {
	t.Parallel()
	g := newTestGate(t, gateScope(100, "", "acme/app"), t.TempDir(), &gateFakeKeys{})
	g.resolver.Now = func() time.Time { return time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC) }
	grant, _ := g.BeforeStage("claude-sdk", "acme/app", "feature-dev", zero)
	if grant.Env != nil || grant.Decision.Reason != providerkey.ReasonExpired || grant.Halts() {
		t.Fatalf("expired key: %+v", grant)
	}
}

func TestProviderKeyGate_HaltStopsAndPausesScopedRepos(t *testing.T) {
	t.Parallel()
	g := newTestGate(t, gateScope(0, config.OnExhaustedHalt, "acme/web", "acme/app"), t.TempDir(), &gateFakeKeys{})
	var paused []string
	s := &Scheduler{}
	s.OnProviderKeyHalt(func(repo, reason string, issue int, stage string) {
		paused = append(paused, repo)
		if !strings.Contains(reason, "cap_reached") || issue != 9 || stage != "feature-dev" {
			t.Errorf("halt callback: reason=%q issue=%d stage=%q", reason, issue, stage)
		}
	})
	grant, _ := g.BeforeStage("claude-sdk", "acme/app", "feature-dev", zero)
	halt, reason := s.applyProviderKeyGrant(grant, []string{"acme/web", "acme/app"},
		types.BoardItem{Number: 9, Repo: "acme/app"}, &state.RuntimeState{}, state.StageFeatureDev)
	if !halt || grant.Env != nil {
		t.Fatalf("halt mode dispatched: halt=%v grant=%+v", halt, grant)
	}
	if strings.Join(paused, ",") != "acme/app,acme/web" {
		t.Fatalf("paused repos = %v, want both scoped repos", paused)
	}
	if !strings.Contains(reason, grant.Fingerprint) || strings.Contains(reason, gateTestKey) {
		t.Fatalf("reason must name the fingerprint, never the key: %q", reason)
	}

	card := BuildProviderKeyExhausted(grant, []string{"acme/app", "acme/web"}, "acme/app", 9, "run-9", "feature-dev")
	for _, want := range []string{grant.Fingerprint, "$0.00", "acme/web", "budget_usd"} {
		if !strings.Contains(card.Title+card.Body, want) {
			t.Errorf("card does not name %q:\n%s\n%s", want, card.Title, card.Body)
		}
	}
	if strings.Contains(card.Title+card.Body, gateTestKey) {
		t.Fatal("card carries the key")
	}
}

func TestProviderKeyGate_BillingRejectionExhaustsAtOnce(t *testing.T) {
	t.Parallel()
	g := newTestGate(t, gateScope(100, config.OnExhaustedFallback, "acme/app"), t.TempDir(), &gateFakeKeys{})
	grant, _ := g.BeforeStage("claude-sdk", "acme/app", "feature-dev", zero)
	if !grant.Granted() {
		t.Fatalf("not granted: %+v", grant)
	}
	g.RecordSpend(grant, "run", "acme/app", "feature-dev", 0.1)
	g.MarkBillingRejected(grant, "acme/app", "feature-dev")

	// #4225 AC 4: the retry of the rejected stage is not handed the key and
	// runs on the adapter's default login.
	next, _ := g.BeforeStage("claude-sdk", "acme/app", "feature-dev", zero)
	if next.Env != nil || next.Decision.Reason != providerkey.ReasonExhausted ||
		next.Auth != providerkey.AuthFallbackSubscription || next.Halts() {
		t.Fatalf("stage after a billing rejection: %+v", next)
	}
}

func TestProviderKeyGate_RestartKeepsSpend(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sc := gateScope(2, "", "acme/app")
	g := newTestGate(t, sc, dir, &gateFakeKeys{})
	grant, _ := g.BeforeStage("claude-sdk", "acme/app", "feature-dev", zero)
	g.RecordSpend(grant, "run", "acme/app", "feature-dev", 2)

	restarted := newTestGate(t, sc, dir, &gateFakeKeys{})
	if next, _ := restarted.BeforeStage("claude-sdk", "acme/app", "feature-dev", zero); next.Env != nil || next.Decision.Reason != providerkey.ReasonCapReached {
		t.Fatalf("a restarted gate forgot the spend: %+v", next)
	}
}

// stubRunner is a StageRunner with no provider-specific behaviour, like the
// IPC runner as the scheduler sees it.
type stubRunner struct{}

func (stubRunner) RunStage(context.Context, StageRunParams) (*StageRunResult, error) {
	return &StageRunResult{}, nil
}

func TestProviderKeyGate_BuiltForAnyRunner(t *testing.T) {
	t.Parallel()
	s := &Scheduler{stageRunner: stubRunner{}}
	if s.providerKeyGateFor() == nil {
		t.Fatal("no gate for the IPC-shaped runner: a stored key would never reach extension-spawned stages (#3856)")
	}
	var nilGate *providerKeyGate
	if g, _ := nilGate.BeforeStage("claude", "acme/app", "feature-dev", zero); g.Env != nil {
		t.Fatal("a nil gate granted a key")
	}
	nilGate.RecordSpend(providerkey.Grant{}, "", "", "", 1)
	nilGate.MarkBillingRejected(providerkey.Grant{}, "", "")
}

func TestStageOptionsFromParams_ThreadsProviderEnv(t *testing.T) {
	t.Parallel()
	opts := stageOptionsFromParams(StageRunParams{ProviderEnv: map[string]string{"ANTHROPIC_API_KEY": "k"}})
	if opts.ProviderEnv["ANTHROPIC_API_KEY"] != "k" {
		t.Fatalf("ProviderEnv dropped: %#v", opts.ProviderEnv)
	}
}

func TestProviderKeyGate_LedgerOpenFailureFailsClosedAndRetries(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fail := true
	g := &providerKeyGate{
		scope: func(string) *config.ProviderAPIKeyScope { return gateScope(100, config.OnExhaustedHalt, "acme/app") },
		resolver: &providerkey.Resolver{Keys: &gateFakeKeys{}, Getenv: func(string) string { return "" },
			Now: func() time.Time { return gateTestNow }},
		openLedger: func() (*providerkey.Ledger, error) {
			if fail {
				return nil, errors.New("mkdir: permission denied")
			}
			return providerkey.Open(dir)
		},
	}
	grant, _ := g.BeforeStage("claude-sdk", "acme/app", "feature-dev", zero)
	if grant.Env != nil || grant.Decision.Reason != providerkey.ReasonLedgerUnreadable || !grant.Halts() || grant.Err == nil {
		t.Fatalf("an unopenable ledger must refuse the key and apply on_exhausted: %+v", grant)
	}
	fail = false
	if grant, _ := g.BeforeStage("claude-sdk", "acme/app", "feature-dev", zero); !grant.Granted() {
		t.Fatalf("a later stage did not retry the ledger open: %+v", grant)
	}
}

func TestProviderKeyGate_BuiltForTheGoDirectRunner(t *testing.T) {
	t.Parallel()
	s := &Scheduler{stageRunner: &ExecutionManagerRunner{}}
	if s.providerKeyGateFor() == nil {
		t.Fatal("no gate for the Go-direct runner: the stored key would never be used")
	}
}

func TestProviderKeyGate_HaltRaisesCardAndDefaultsToTheRunsRepo(t *testing.T) {
	t.Parallel()
	g := newTestGate(t, gateScope(0, config.OnExhaustedHalt, "acme/app"), t.TempDir(), &gateFakeKeys{})
	store := attention.NewAt(t.TempDir())
	var paused []string
	s := &Scheduler{attention: store}
	s.OnProviderKeyHalt(func(repo, _ string, _ int, _ string) { paused = append(paused, repo) })
	grant, _ := g.BeforeStage("claude-sdk", "acme/app", "feature-dev", zero)
	if halt, _ := s.applyProviderKeyGrant(grant, nil, types.BoardItem{Number: 4, Repo: "acme/app"},
		&state.RuntimeState{}, state.StageFeatureDev); !halt {
		t.Fatal("halt mode did not halt")
	}
	if len(paused) != 1 || paused[0] != "acme/app" {
		t.Fatalf("an empty scope list must halt the run's own repo, paused %v", paused)
	}
	cards, err := store.List(attention.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range cards {
		if c.Producer == producerProviderKeyExhausted && strings.Contains(c.Title, grant.Fingerprint) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no provider-key-exhausted card raised; cards: %+v", cards)
	}
}

func TestProviderKeyRecordReason(t *testing.T) {
	t.Parallel()
	if r := providerKeyRecordReason(providerkey.Grant{Auth: providerkey.AuthEnv}); r != "" {
		t.Errorf("env grant reason = %q", r)
	}
	if r := providerKeyRecordReason(providerkey.Grant{Auth: providerkey.AuthFallbackSubscription,
		Decision: providerkey.Decision{Reason: providerkey.ReasonExpired}}); r != "expired" {
		t.Errorf("fallback reason = %q", r)
	}
	ex := providerKeyNextStep(providerkey.Grant{Provider: "anthropic", Decision: providerkey.Decision{Reason: providerkey.ReasonExhausted}})
	if !strings.Contains(ex, "new fingerprint") {
		t.Errorf("exhausted remedy does not say a new key is needed: %q", ex)
	}
}

// keyedStageRunner accepts ProviderEnv and records what each dispatch
// received. It models both runners: an IpcStageRunner result reaches the
// scheduler in this same shape (CostUsd, ProviderEnvWithheld).
type keyedStageRunner struct {
	mu        sync.Mutex
	envs      []map[string]string
	errorText string
	// withhold reports the key as not applied, as an extension that spawned
	// a non-claude adapter, or predates the field, does (#3856).
	withhold bool
	// cost is reported as StageRunResult.CostUsd on every dispatch, as the
	// extension reports a stage's cost over IPC.
	cost float64
}

func (r *keyedStageRunner) RunStage(_ context.Context, p StageRunParams) (*StageRunResult, error) {
	r.mu.Lock()
	r.envs = append(r.envs, p.ProviderEnv)
	r.mu.Unlock()
	if r.errorText != "" {
		return &StageRunResult{ExitCode: 1, ErrorText: r.errorText, LastOutputLines: r.errorText,
			ProviderEnvWithheld: r.withhold && len(p.ProviderEnv) > 0}, nil
	}
	return &StageRunResult{ExitCode: 0, CostUsd: r.cost, ProviderEnvWithheld: r.withhold && len(p.ProviderEnv) > 0}, nil
}

func (r *keyedStageRunner) dispatched() []map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]map[string]string(nil), r.envs...)
}

// TestRunPipeline_ProviderKeyGate drives the scheduler's call sites: the grant
// reaches the runner, the stage is booked to the ledger, a billing rejection
// exhausts the key, and halt stops before any dispatch.
//
// Serial: swaps package var reconcileExecGh.
func TestRunPipeline_ProviderKeyGate(t *testing.T) {
	stubReconcileGh(t, func(context.Context, ...string) ([]byte, error) { return []byte(`{"state":"OPEN"}`), nil })
	run := func(t *testing.T, sc *config.ProviderAPIKeyScope, runner *keyedStageRunner, issue int) (*providerKeyGate, *Scheduler) {
		t.Helper()
		root := t.TempDir()
		seedRefusalRepo(t, root, allRefusalStageSkills)
		s := newRefusalSchedulerWithAdapter(root, runner, adapters.NewClaudeAdapter())
		// The runner is the claude CLI adapter, so opt it in (#4225).
		g := newTestGate(t, optIn(sc, "claude"), t.TempDir(), &gateFakeKeys{})
		s.providerKey = g
		s.providerKeyOnce.Do(func() {})
		s.runPipeline(context.Background(), types.BoardItem{Number: issue, Repo: "nightgauge/nightgauge", ID: "item"})
		return g, s
	}
	fp := keychain.Fingerprint(gateTestKey)

	t.Run("granted stage receives the key and is booked", func(t *testing.T) {
		runner := &keyedStageRunner{}
		g, _ := run(t, gateScope(100, config.OnExhaustedFallback, "nightgauge/nightgauge"), runner, 3852)
		got := runner.dispatched()
		if len(got) == 0 {
			t.Fatal("the runner was never dispatched")
		}
		if got[0]["ANTHROPIC_API_KEY"] != gateTestKey {
			t.Fatalf("the dispatched stage did not receive the granted key: %v", got[0])
		}
		rec, ok, err := g.ledger.Snapshot(fp)
		if err != nil || !ok || len(rec.Recent) == 0 {
			t.Fatalf("the keyed stage was not booked to the ledger: ok=%v err=%v rec=%+v", ok, err, rec)
		}
	})
	t.Run("out-of-scope run gets no key", func(t *testing.T) {
		runner := &keyedStageRunner{}
		g, _ := run(t, gateScope(100, config.OnExhaustedFallback, "acme/other"), runner, 3853)
		for _, env := range runner.dispatched() {
			if env != nil {
				t.Fatalf("out-of-scope dispatch received %v", env)
			}
		}
		if _, ok, _ := g.ledger.Snapshot(fp); ok {
			t.Fatal("an out-of-scope run was booked to the key")
		}
	})
	t.Run("billing rejection exhausts the key", func(t *testing.T) {
		runner := &keyedStageRunner{errorText: "API Error: 400 {\"type\":\"error\",\"error\":{\"type\":\"billing_error\"," +
			"\"message\":\"Your credit balance is too low to access the Anthropic API.\"}}"}
		g, _ := run(t, gateScope(100, config.OnExhaustedFallback, "nightgauge/nightgauge"), runner, 3854)
		if ex, err := g.ledger.IsExhausted(fp); err != nil || !ex {
			t.Fatalf("a billing rejection on a keyed stage did not exhaust the key (err=%v)", err)
		}
	})
	t.Run("withheld key books nothing and releases its reservation", func(t *testing.T) {
		runner := &keyedStageRunner{withhold: true, errorText: "API Error: 400 {\"type\":\"error\",\"error\":{\"type\":\"billing_error\"," +
			"\"message\":\"Your credit balance is too low to access the Anthropic API.\"}}"}
		g, _ := run(t, gateScope(100, config.OnExhaustedFallback, "nightgauge/nightgauge"), runner, 3856)
		if len(runner.dispatched()) == 0 || runner.dispatched()[0]["ANTHROPIC_API_KEY"] != gateTestKey {
			t.Fatal("the stage was not granted the key")
		}
		if g.ledger == nil {
			t.Fatal("the gate opened no ledger, so the no-spend checks would assert nothing")
		}
		if rec, ok, _ := g.ledger.Snapshot(fp); ok && len(rec.Recent) > 0 {
			t.Fatalf("a withheld key was booked spend: %+v", rec)
		}
		if ex, _ := g.ledger.IsExhausted(fp); ex {
			t.Fatal("a billing rejection on a stage without the key exhausted it")
		}
		g.reserveMu.Lock()
		left := g.reserved["anthropic"]
		g.reserveMu.Unlock()
		if left != 0 {
			t.Fatalf("withheld grants left $%.4f reserved", left)
		}
	})
	t.Run("IPC-reported cost is booked to the key", func(t *testing.T) {
		runner := &keyedStageRunner{cost: 0.5}
		g, _ := run(t, gateScope(100, config.OnExhaustedFallback, "nightgauge/nightgauge"), runner, 3858)
		keyed := 0
		for _, env := range runner.dispatched() {
			if env["ANTHROPIC_API_KEY"] == gateTestKey {
				keyed++
			}
		}
		rec, ok, err := g.ledger.Snapshot(fp)
		if err != nil || !ok || keyed == 0 {
			t.Fatalf("no keyed booking: keyed=%d ok=%v err=%v", keyed, ok, err)
		}
		if want := 0.5 * float64(keyed); rec.SpentUSD < want-1e-9 || rec.SpentUSD > want+1e-9 {
			t.Fatalf("ledger spend = %v, want %v (0.5 x %d keyed stages)", rec.SpentUSD, want, keyed)
		}
	})
	t.Run("cap crossed mid-queue falls back to no key", func(t *testing.T) {
		// Two queued items share one gate. The first item's stage reports
		// $5 against a $4 cap, so the next queued item runs without the key
		// and is not halted (on_exhausted: fallback).
		runner := &keyedStageRunner{cost: 5}
		root := t.TempDir()
		seedRefusalRepo(t, root, allRefusalStageSkills)
		s := newRefusalSchedulerWithAdapter(root, runner, adapters.NewClaudeAdapter())
		g := newTestGate(t, optIn(gateScope(4, config.OnExhaustedFallback, "nightgauge/nightgauge"), "claude"), t.TempDir(), &gateFakeKeys{})
		s.providerKey = g
		s.providerKeyOnce.Do(func() {})
		halted := false
		s.OnProviderKeyHalt(func(string, string, int, string) { halted = true })
		s.runPipeline(context.Background(), types.BoardItem{Number: 3859, Repo: "nightgauge/nightgauge", ID: "item"})
		first := len(runner.dispatched())
		s.runPipeline(context.Background(), types.BoardItem{Number: 3860, Repo: "nightgauge/nightgauge", ID: "item2"})
		got := runner.dispatched()
		if first == 0 || len(got) <= first {
			t.Fatalf("dispatches: first item %d, total %d; fallback must keep dispatching", first, len(got))
		}
		if got[0]["ANTHROPIC_API_KEY"] != gateTestKey {
			t.Fatalf("first stage not granted: %v", got[0])
		}
		for i, env := range got[first:] {
			if env != nil {
				t.Fatalf("dispatch %d after the cap received %v", first+i, env)
			}
		}
		if halted {
			t.Fatal("fallback mode halted")
		}
		if rec, _, _ := g.ledger.Snapshot(fp); rec.SpentUSD != 5*float64(first) {
			t.Fatalf("ledger spend = %v, want %v (first item only)", rec.SpentUSD, 5*float64(first))
		}
	})
	t.Run("halt stops before dispatch", func(t *testing.T) {
		runner := &keyedStageRunner{}
		var paused []string
		root := t.TempDir()
		seedRefusalRepo(t, root, allRefusalStageSkills)
		s := newRefusalSchedulerWithAdapter(root, runner, adapters.NewClaudeAdapter())
		s.providerKey = newTestGate(t, optIn(gateScope(0, config.OnExhaustedHalt, "nightgauge/nightgauge"), "claude"), t.TempDir(), &gateFakeKeys{})
		s.providerKeyOnce.Do(func() {})
		s.OnProviderKeyHalt(func(repo, _ string, _ int, _ string) { paused = append(paused, repo) })
		_, kind := s.runPipeline(context.Background(), types.BoardItem{Number: 3855, Repo: "nightgauge/nightgauge", ID: "item"})
		if n := len(runner.dispatched()); n != 0 {
			t.Fatalf("halt mode dispatched %d stage(s)", n)
		}
		if kind != TerminalKindBudgetExceeded {
			t.Errorf("terminal kind = %q, want %q", kind, TerminalKindBudgetExceeded)
		}
		if len(paused) != 1 || paused[0] != "nightgauge/nightgauge" {
			t.Errorf("paused = %v", paused)
		}
	})
}

// Two stages in flight on one key near the cap: the second is refused because
// the first's estimate is reserved until its cost is booked, and once booked
// below the estimate the reservation is returned (#3852 review).
func TestProviderKeyGate_InFlightStagesReserveAgainstTheCap(t *testing.T) {
	t.Parallel()
	g := newTestGate(t, gateScope(3, config.OnExhaustedFallback, "acme/app"), t.TempDir(), &gateFakeKeys{})
	est := func() float64 { return 2 }

	first, _ := g.BeforeStage("claude-sdk", "acme/app", "feature-dev", est)
	if !first.Granted() || first.ReservedUSD != 2 {
		t.Fatalf("first stage: granted=%v reserved=%v", first.Granted(), first.ReservedUSD)
	}
	second, _ := g.BeforeStage("claude-sdk", "acme/app", "feature-dev", est)
	if second.Granted() || second.Decision.Reason != providerkey.ReasonCapReached {
		t.Fatalf("second concurrent stage must be refused: %+v", second)
	}
	g.RecordSpend(first, "run", "acme/app", "feature-dev", 0.5)
	third, _ := g.BeforeStage("claude-sdk", "acme/app", "feature-dev", est)
	if !third.Granted() {
		t.Fatalf("after the first booked $0.50 the reservation is released: %+v", third.Decision)
	}
	g.Release(third)
	g.reserveMu.Lock()
	left := len(g.reserved)
	g.reserveMu.Unlock()
	if left != 0 {
		t.Errorf("reservations left after release: %v", g.reserved)
	}
}

func TestKeyGateAdapter_Precedence(t *testing.T) {
	t.Parallel()
	none := func(string) string { return "" }
	rt := &state.RuntimeState{}
	rt.RecordStageAdapter(state.PipelineStage("feature-dev"), "codex")
	cfg := &config.Config{Pipeline: &config.PipelineConfig{StageAdapters: map[string]string{"feature-dev": "gemini"}}}
	cases := []struct {
		name, pin string
		rt        *state.RuntimeState
		cfg       *config.Config
		want      string
	}{
		{"pin wins", "claude-headless", rt, cfg, "claude"},
		{"runtime-reported", "", rt, cfg, "codex"},
		{"config chain", "", nil, cfg, "gemini"},
		{"extension default", "", nil, nil, "claude"},
	}
	for _, c := range cases {
		if got, _ := keyGateAdapter(c.rt, "feature-dev", c.pin, c.cfg, none); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

// TestKeyGateAdapter_ExtensionParity reads the cases the extension's
// adapterResolver.keyGateParity.test.ts reads, so the adapter the extension
// names when it acquires the key is the one the coverage check judged (#4427).
// The cases cover the stage env variable and the config keys. Only Go reads
// NIGHTGAUGE_ADAPTER and only the extension reads NIGHTGAUGE_UI_CORE_ADAPTER.
//
// Serial: isolates the machine config tier.
func TestKeyGateAdapter_ExtensionParity(t *testing.T) {
	t.Setenv("NIGHTGAUGE_CONFIG_HOME", t.TempDir())
	data, err := os.ReadFile(filepath.Join("testdata", "stage_adapter_parity_cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name string            `json:"name"`
		YAML string            `json:"yaml"`
		Env  map[string]string `json:"env"`
		Want map[string]string `json:"want"`
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("the parity fixture holds no cases")
	}
	for _, c := range cases {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, ".nightgauge"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".nightgauge", "config.yaml"), []byte(c.YAML), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.LoadMerged(root)
		if err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		if len(c.Want) != len(state.AllPipelineStages) {
			t.Errorf("%s: want names %d stages, the pipeline has %d", c.Name, len(c.Want), len(state.AllPipelineStages))
		}
		for _, stage := range state.AllPipelineStages {
			got, _ := keyGateAdapter(nil, string(stage), "", cfg, func(k string) string { return c.Env[k] })
			if want := c.Want[string(stage)]; got != want {
				t.Errorf("%s: %s = %q, want %q", c.Name, stage, got, want)
			}
		}
	}
}

// TestRunPipeline_IPCStageGetsStoredKey: with no Go-side adapter (the IPC
// path) the gate must still see "claude" and grant the key (#4174) when
// use_for.adapters opts claude in (#4225).
// Serial: sets the environment.
func TestRunPipeline_IPCStageGetsStoredKey(t *testing.T) {
	t.Setenv("NIGHTGAUGE_ADAPTER", "")
	t.Setenv("NIGHTGAUGE_PIPELINE_STAGE_ADAPTER_FEATURE_DEV", "")
	stubReconcileGh(t, func(context.Context, ...string) ([]byte, error) { return []byte(`{"state":"OPEN"}`), nil })
	root := t.TempDir()
	seedRefusalRepo(t, root, allRefusalStageSkills)
	runner := &keyedStageRunner{cost: 0.5}
	s := newRefusalScheduler(root, runner)
	g := newTestGate(t, optIn(gateScope(100, config.OnExhaustedFallback, "nightgauge/nightgauge"), "claude"), t.TempDir(), &gateFakeKeys{})
	var mu sync.Mutex
	var seen []string
	g.onDecide = func(a, _, _ string) { mu.Lock(); seen = append(seen, a); mu.Unlock() }
	s.providerKey = g
	s.providerKeyOnce.Do(func() {})
	s.runPipeline(context.Background(), types.BoardItem{Number: 4174, Repo: "nightgauge/nightgauge", ID: "item"})
	if len(seen) == 0 || seen[0] != "claude" {
		t.Fatalf("gate adapters = %v, want claude first", seen)
	}
	got := runner.dispatched()
	if len(got) == 0 || got[0]["ANTHROPIC_API_KEY"] != gateTestKey {
		t.Fatalf("IPC stage did not receive the stored key: %v", got)
	}
	snap, _, err := g.ledger.Snapshot(keychain.Fingerprint(gateTestKey))
	if err != nil || snap.SpentUSD <= 0 {
		t.Fatalf("spend not booked: %+v %v", snap, err)
	}
}

// TestRunPipeline_IPCStageDefaultListGrantsKey: under the default
// use_for.adapters — which include claude since #4232 — an IPC stage
// predicted as claude is dispatched with the key and books its spend.
// Serial: sets the environment.
func TestRunPipeline_IPCStageDefaultListGrantsKey(t *testing.T) {
	t.Setenv("NIGHTGAUGE_ADAPTER", "")
	t.Setenv("NIGHTGAUGE_PIPELINE_STAGE_ADAPTER_FEATURE_DEV", "")
	stubReconcileGh(t, func(context.Context, ...string) ([]byte, error) { return []byte(`{"state":"OPEN"}`), nil })
	root := t.TempDir()
	seedRefusalRepo(t, root, allRefusalStageSkills)
	runner := &keyedStageRunner{cost: 0.5}
	s := newRefusalScheduler(root, runner)
	keys := &gateFakeKeys{}
	g := newTestGate(t, gateScope(100, config.OnExhaustedFallback, "nightgauge/nightgauge"), t.TempDir(), keys)
	s.providerKey = g
	s.providerKeyOnce.Do(func() {})
	s.runPipeline(context.Background(), types.BoardItem{Number: 4232, Repo: "nightgauge/nightgauge", ID: "item"})
	got := runner.dispatched()
	if len(got) == 0 {
		t.Fatal("the runner was never dispatched")
	}
	if got[0]["ANTHROPIC_API_KEY"] != gateTestKey {
		t.Fatalf("dispatch 0 did not receive the stored key under the default list: %v", got[0])
	}
	snap, _, err := g.ledger.Snapshot(keychain.Fingerprint(gateTestKey))
	if err != nil || snap.SpentUSD <= 0 {
		t.Fatalf("spend not booked: %+v %v", snap, err)
	}
}

// TestRunPipeline_IPCStageWithheldListDispatchesWithoutKey: a scope whose
// explicit use_for.adapters leaves claude out dispatches the IPC stage
// without the key, books nothing and records adapter_not_opted_in (#4225's
// withheld path survives #4232's new defaults).
// Serial: sets the environment.
func TestRunPipeline_IPCStageWithheldListDispatchesWithoutKey(t *testing.T) {
	t.Setenv("NIGHTGAUGE_ADAPTER", "")
	t.Setenv("NIGHTGAUGE_PIPELINE_STAGE_ADAPTER_FEATURE_DEV", "")
	stubReconcileGh(t, func(context.Context, ...string) ([]byte, error) { return []byte(`{"state":"OPEN"}`), nil })
	root := t.TempDir()
	seedRefusalRepo(t, root, allRefusalStageSkills)
	runner := &keyedStageRunner{cost: 0.5}
	s := newRefusalScheduler(root, runner)
	keys := &gateFakeKeys{}
	g := newTestGate(t, optIn(gateScope(100, config.OnExhaustedHalt, "nightgauge/nightgauge"), "claude-sdk"), t.TempDir(), keys)
	s.providerKey = g
	s.providerKeyOnce.Do(func() {})
	s.runPipeline(context.Background(), types.BoardItem{Number: 4225, Repo: "nightgauge/nightgauge", ID: "item"})
	got := runner.dispatched()
	if len(got) == 0 {
		t.Fatal("the runner was never dispatched")
	}
	for i, env := range got {
		if env["ANTHROPIC_API_KEY"] != "" {
			t.Fatalf("dispatch %d received the stored key", i)
		}
	}
	if keys.calls != 0 {
		t.Fatalf("keychain read %d times", keys.calls)
	}
	if _, ok, _ := g.ledger.Snapshot(keychain.Fingerprint(gateTestKey)); ok {
		t.Fatal("a withheld stage was booked to the key")
	}
}

// Serial: redirects the standard logger.
func TestProviderKeyGate_UnresolvedAdapterLogsOnlyWithScope(t *testing.T) {
	var buf strings.Builder
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	g := newTestGate(t, gateScope(100, config.OnExhaustedFallback, "acme/app"), t.TempDir(), &gateFakeKeys{})
	g.BeforeStage("", "acme/app", "feature-dev", zero)
	if !strings.Contains(buf.String(), "no stored key considered for feature-dev in acme/app") {
		t.Fatalf("no log line: %q", buf.String())
	}
	buf.Reset()
	g.BeforeStage("codex", "acme/app", "feature-dev", zero)
	if !strings.Contains(buf.String(), `adapter "codex" maps to no key provider`) {
		t.Fatalf("no unmapped-adapter line: %q", buf.String())
	}
	buf.Reset()
	g2 := newTestGate(t, nil, t.TempDir(), &gateFakeKeys{})
	g2.BeforeStage("", "acme/app", "feature-dev", zero)
	if buf.Len() != 0 {
		t.Fatalf("logged with no scope: %q", buf.String())
	}
}

// TestProviderKeyGate_MachineScopeIndependentOfRoot runs the real loader
// (#4187): the gate takes no workspace root, and an IPC stage with no Go-side adapter runs
// in a worktree. Before the fix the scope came from LoadMerged(firstRoot),
// which failed for that root, so the stage got no_scope and no key.
//
// Serial: redirects the standard logger and swaps config's process-wide
// machine config path (SwapMachineConfigPathForTest).
func TestProviderKeyGate_MachineScopeIndependentOfRoot(t *testing.T) {
	machine := filepath.Join(t.TempDir(), "machine", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(machine), 0o700); err != nil {
		t.Fatal(err)
	}
	machineYAML := "provider:\n  anthropic:\n    api_key:\n" +
		"      enabled: true\n" +
		"      use_for:\n        repos: [nightgauge/nightgauge]\n        adapters: [claude]\n      budget_usd: 180\n" +
		"      expires: 2099-01-01\n      on_exhausted: fallback\n"
	if err := os.WriteFile(machine, []byte(machineYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(config.SwapMachineConfigPathForTest(func() (string, error) { return machine, nil }))
	worktree := t.TempDir()
	if err := os.MkdirAll(filepath.Join(worktree, ".nightgauge"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, ".nightgauge", "config.yaml"),
		[]byte("project:\n  owner: nightgauge\n  repo: nightgauge\n  number: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := &Scheduler{stageRunner: stubRunner{}}
	g := s.providerKeyGateFor()
	g.resolver = &providerkey.Resolver{Keys: &gateFakeKeys{}, Getenv: func(string) string { return "" }, Now: time.Now}
	l, err := providerkey.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	g.ledger = l
	cfg, err := config.LoadMerged(worktree)
	if err != nil {
		t.Fatal(err)
	}
	adapter, _ := keyGateAdapter(nil, "feature-dev", "", cfg, func(string) string { return "" })

	grant, scope := g.BeforeStage(adapter, "nightgauge/nightgauge", "feature-dev", zero)
	if grant.Auth != providerkey.AuthStoredKey || len(grant.Env) == 0 {
		t.Fatalf("in-scope IPC stage got auth=%q reason=%q, want stored_key with env", grant.Auth, grant.Decision.Reason)
	}
	rt := &state.RuntimeState{}
	s.applyProviderKeyGrant(grant, scope, types.BoardItem{Number: 1, Repo: "nightgauge/nightgauge"}, rt, state.StageFeatureDev)
	if got := rt.StageProviderAuth["feature-dev"].Auth; got != "stored_key" {
		t.Fatalf("stageProviderAuth[feature-dev].auth = %q, want stored_key", got)
	}

	// Out of scope: no key, no provider_auth, one log line naming the stage.
	var buf strings.Builder
	prevOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prevOut) })
	out, oscope := g.BeforeStage(adapter, "acme/other", "feature-dev", zero)
	if out.Env != nil || out.Granted() {
		t.Fatal("an out-of-scope repository received the stored key")
	}
	rt2 := &state.RuntimeState{}
	s.applyProviderKeyGrant(out, oscope, types.BoardItem{Number: 2, Repo: "acme/other"}, rt2, state.StageFeatureDev)
	if got := rt2.StageProviderAuth["feature-dev"].Auth; got != "" {
		t.Fatalf("out-of-scope stage recorded provider_auth %q", got)
	}
	want := `provider key: no stored key for feature-dev in acme/other: adapter "claude" anthropic out_of_scope`
	if strings.Count(buf.String(), want) != 1 {
		t.Fatalf("log = %q, want line %q exactly once", buf.String(), want)
	}
}

// #4232: by default both claude adapters are handed the key — the toggle is
// the gate, not the adapter list.
func TestProviderKeyGate_DefaultAdaptersGrantBoth(t *testing.T) {
	t.Parallel()
	keys := &gateFakeKeys{}
	g := newTestGate(t, gateScope(10, config.OnExhaustedHalt, "acme/app"), t.TempDir(), keys)

	for _, a := range []string{"claude", "claude-sdk"} {
		grant, repos := g.BeforeStage(a, "acme/app", "feature-dev", zero)
		if !grant.Granted() || grant.Env["ANTHROPIC_API_KEY"] != gateTestKey {
			t.Fatalf("%s stage not granted under the default list: %+v", a, grant)
		}
		if len(repos) != 1 || repos[0] != "acme/app" {
			t.Fatalf("scope repos = %v", repos)
		}
		g.RecordSpend(grant, "run", "acme/app", "feature-dev", 1)
	}
	if got, _ := g.ledger.Spent(keychain.Fingerprint(gateTestKey)); got != 2 {
		t.Fatalf("ledger spend = %v, want 2", got)
	}
}

// #4232: with the toggle off every in-scope stage is refused the key
// whatever the adapter list says — refused before the keychain or the ledger
// is read, the reason names the toggle, and on_exhausted never applies.
func TestProviderKeyGate_DisabledToggleRefusesEveryStage(t *testing.T) {
	t.Parallel()
	keys := &gateFakeKeys{}
	sc := gateScope(10, config.OnExhaustedFallback, "acme/app")
	sc.Enabled = false
	g := newTestGate(t, sc, t.TempDir(), keys)

	for _, a := range []string{"claude", "claude-sdk"} {
		grant, repos := g.BeforeStage(a, "acme/app", "feature-dev", func() float64 {
			t.Error("estimate computed with the toggle off")
			return 0
		})
		if grant.Granted() || grant.Auth != providerkey.AuthNone || grant.Decision.Reason != providerkey.ReasonDisabled {
			t.Fatalf("%s stage with the toggle off: %+v", a, grant)
		}
		if grant.Unusable() || grant.Halts() {
			t.Fatalf("disabled must never apply on_exhausted: %+v", grant)
		}
		if len(repos) != 1 || repos[0] != "acme/app" {
			t.Fatalf("scope repos = %v", repos)
		}
	}
	if keys.calls != 0 {
		t.Fatalf("keychain read %d times with the toggle off", keys.calls)
	}
	// The run record carries the refusal reason and no auth.
	rt := &state.RuntimeState{}
	grant, repos := g.BeforeStage("claude", "acme/app", "feature-dev", zero)
	if halt, _ := (&Scheduler{}).applyProviderKeyGrant(grant, repos, types.BoardItem{Number: 1, Repo: "acme/app"}, rt, state.StageFeatureDev); halt {
		t.Fatal("a disabled toggle halted")
	}
	if rec := rt.StageProviderAuth["feature-dev"]; rec.Auth != "" || rec.Reason != string(providerkey.ReasonDisabled) {
		t.Fatalf("run record = %+v, want reason disabled and no auth", rec)
	}
	// A repository outside the scope still refuses as out_of_scope, not
	// disabled: the toggle only speaks for repositories in scope.
	if out, _ := g.BeforeStage("claude", "acme/other", "feature-dev", zero); out.Decision.Reason != providerkey.ReasonOutOfScope {
		t.Fatalf("out-of-scope reason = %q, want out_of_scope", out.Decision.Reason)
	}
}

// #4225's withheld path survives #4232: a scope whose explicit
// use_for.adapters leaves an adapter out refuses it before the keychain is
// read, books nothing and runs on its login.
func TestProviderKeyGate_WithheldAdapterRefusedBeforeKeychain(t *testing.T) {
	t.Parallel()
	keys := &gateFakeKeys{}
	g := newTestGate(t, optIn(gateScope(10, config.OnExhaustedHalt, "acme/app"), "claude-sdk"), t.TempDir(), keys)

	cli, repos := g.BeforeStage("claude", "acme/app", "feature-dev", func() float64 {
		t.Error("estimate computed for a non-opted-in adapter")
		return 0
	})
	if cli.Env != nil || cli.Auth != providerkey.AuthNone || cli.Decision.Reason != providerkey.ReasonAdapterNotOptedIn {
		t.Fatalf("claude stage under an explicit claude-sdk-only list: %+v", cli)
	}
	if cli.Unusable() || cli.Halts() {
		t.Fatalf("adapter_not_opted_in must never apply on_exhausted: %+v", cli)
	}
	if keys.calls != 0 {
		t.Fatalf("keychain read %d times for a non-opted-in adapter", keys.calls)
	}
	if len(repos) != 1 || repos[0] != "acme/app" {
		t.Fatalf("scope repos = %v", repos)
	}
	rt := &state.RuntimeState{}
	if halt, _ := (&Scheduler{}).applyProviderKeyGrant(cli, repos, types.BoardItem{Number: 1, Repo: "acme/app"}, rt, state.StageFeatureDev); halt {
		t.Fatal("a non-opted-in adapter halted")
	}
	if rec := rt.StageProviderAuth["feature-dev"]; rec.Auth != "" || rec.Reason != string(providerkey.ReasonAdapterNotOptedIn) {
		t.Fatalf("run record = %+v, want reason adapter_not_opted_in and no auth", rec)
	}

	sdk, _ := g.BeforeStage("claude-sdk", "acme/app", "feature-dev", zero)
	if !sdk.Granted() || sdk.Env["ANTHROPIC_API_KEY"] != gateTestKey {
		t.Fatalf("claude-sdk stage not granted under the explicit list: %+v", sdk)
	}
}

func TestProviderKeyGate_OptedInClaudeGetsKey(t *testing.T) {
	t.Parallel()
	g := newTestGate(t, optIn(gateScope(10, "", "acme/app"), "claude-sdk", "claude"), t.TempDir(), &gateFakeKeys{})
	for _, a := range []string{"claude", "claude-sdk"} {
		grant, _ := g.BeforeStage(a, "acme/app", "feature-dev", zero)
		if !grant.Granted() {
			t.Fatalf("%s not granted when opted in: %+v", a, grant)
		}
		g.RecordSpend(grant, "run", "acme/app", "feature-dev", 1)
	}
	if got, _ := g.ledger.Spent(keychain.Fingerprint(gateTestKey)); got != 2 {
		t.Fatalf("ledger spend = %v, want 2", got)
	}
	// Listing only claude refuses claude-sdk.
	g2 := newTestGate(t, optIn(gateScope(10, "", "acme/app"), "claude"), t.TempDir(), &gateFakeKeys{})
	if grant, _ := g2.BeforeStage("claude-sdk", "acme/app", "feature-dev", zero); grant.Env != nil ||
		grant.Decision.Reason != providerkey.ReasonAdapterNotOptedIn {
		t.Fatalf("claude-sdk granted while only claude is listed: %+v", grant)
	}
}

// Serial: redirects the standard logger.
func TestProviderKeyGate_RefusedAdapterLogsWithoutKey(t *testing.T) {
	var buf strings.Builder
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	// #4232: claude is in the default adapters, so the refusal needs a scope
	// whose explicit list leaves it out.
	g := newTestGate(t, optIn(gateScope(10, "", "acme/app"), "claude-sdk"), t.TempDir(), &gateFakeKeys{})
	g.BeforeStage("claude", "acme/app", "feature-dev", zero)
	out := buf.String()
	want := `provider key: no stored anthropic key for feature-dev in acme/app: adapter "claude" is not in ` +
		`provider.anthropic.api_key.use_for.adapters (claude-sdk); it runs on the adapter's default login`
	if strings.Count(out, want) != 1 {
		t.Fatalf("log = %q, want line %q exactly once", out, want)
	}
	if strings.Contains(out, gateTestKey) {
		t.Fatal("log carries the key")
	}
}

// The provider's environment variable still wins for a non-opted-in adapter.
func TestProviderKeyGate_EnvVarWinsForNonOptedInAdapter(t *testing.T) {
	t.Parallel()
	keys := &gateFakeKeys{}
	g := newTestGate(t, gateScope(10, "", "acme/app"), t.TempDir(), keys)
	g.resolver.Getenv = func(k string) string {
		if k == "ANTHROPIC_API_KEY" {
			return "from-env"
		}
		return ""
	}
	grant, _ := g.BeforeStage("claude", "acme/app", "feature-dev", zero)
	if grant.Auth != providerkey.AuthEnv || grant.Env != nil {
		t.Fatalf("env-var stage: %+v", grant)
	}
	if keys.calls != 0 {
		t.Fatal("keychain read although the env var is set")
	}
}

// #4240: an unsettled grant's estimate moves from the reservation to the
// recorded spend, and a late correction touches no reservation.
func TestProviderKeyGate_UnsettledBooksEstimateThenCorrects(t *testing.T) {
	t.Parallel()
	g := newTestGate(t, gateScope(10, "", "acme/app"), t.TempDir(), &gateFakeKeys{})
	two := func() float64 { return 2 }
	lost, _ := g.BeforeStage("claude", "acme/app", "feature-dev", two)
	live, _ := g.BeforeStage("claude", "acme/app", "feature-dev", two)
	if !live.Granted() || g.reserved["anthropic"] != 4 {
		t.Fatalf("reserved = %v, want 4 for two grants", g.reserved)
	}
	booked := g.RecordUnsettled(lost, "g1", "run-1", "acme/app", "feature-dev")
	spent, _ := g.ledger.Spent(lost.Fingerprint)
	if booked != 2 || spent != 2 || g.reserved["anthropic"] != 2 {
		t.Fatalf("booked %v, spent %v, reserved %v; want 2, 2 and 2", booked, spent, g.reserved)
	}
	g.CorrectUnsettled(lost.Fingerprint, "g1", 0.5, booked)
	rec, _, _ := g.ledger.Snapshot(lost.Fingerprint)
	if rec.SpentUSD != 0.5 || len(rec.Recent) != 1 || g.reserved["anthropic"] != 2 {
		t.Fatalf("after the correction: %+v, reserved %v; want $0.5 in one entry and the live $2", rec, g.reserved)
	}
}

func TestProviderKeyGate_UnsettledFailedWriteBooksNothingAndReleases(t *testing.T) {
	t.Parallel()
	g := newTestGate(t, gateScope(10, "", "acme/app"), t.TempDir(), &gateFakeKeys{})
	grant, _ := g.BeforeStage("claude", "acme/app", "feature-dev", func() float64 { return 2 })
	if err := os.WriteFile(g.ledger.Path(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if booked := g.RecordUnsettled(grant, "g1", "run-1", "acme/app", "feature-dev"); booked != 0 {
		t.Fatalf("booked %v on a failed write, want 0", booked)
	}
	if len(g.reserved) != 0 {
		t.Fatalf("reserved = %v, want none", g.reserved)
	}
}
