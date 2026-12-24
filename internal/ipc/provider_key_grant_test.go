package ipc

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/keychain"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/providerkey"
	"github.com/nightgauge/nightgauge/internal/state"
)

// grantTestKey is shaped like an Anthropic key so a leak is easy to grep for.
const grantTestKey = "sk-ant-api03-grantTESTkeyVALUEnotREAL0123456789abcdef"

type grantFakeKeys struct{}

func (grantFakeKeys) ResolveProviderKey(keychain.Provider) (keychain.Result, error) {
	return keychain.Result{Value: grantTestKey, Source: keychain.SourceKeychain}, nil
}

var grantTestNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func grantScope(mode string, budget float64, expires string) *config.ProviderAPIKeyScope {
	return &config.ProviderAPIKeyScope{
		Enabled:     true,
		UseFor:      config.ProviderKeyUseFor{Repos: []string{"acme/app", "acme/lib"}},
		BudgetUSD:   &budget,
		Expires:     expires,
		OnExhausted: mode,
	}
}

type grantFixture struct {
	s      *Server
	sched  *orchestrator.Scheduler
	ledger *providerkey.Ledger
	halted []string
	runID  string
}

func newGrantFixture(t *testing.T, sc *config.ProviderAPIKeyScope) *grantFixture {
	t.Helper()
	return newGrantFixtureAt(t, t.TempDir(), sc)
}

// newGrantFixtureAt is newGrantFixture over the workspace at root.
func newGrantFixtureAt(t *testing.T, root string, sc *config.ProviderAPIKeyScope) *grantFixture {
	t.Helper()
	dir := t.TempDir()
	sched := orchestrator.NewScheduler(nil, orchestrator.SchedulerConfig{WorkspaceRoot: root})
	if err := sched.UseProviderKeyGateForTest(sc, grantFakeKeys{}, dir, func() time.Time { return grantTestNow }); err != nil {
		t.Fatal(err)
	}
	l, err := providerkey.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	f := &grantFixture{sched: sched, ledger: l, runID: newTestRunID()}
	sched.OnProviderKeyHalt(func(repo, _ string, _ int, _ string) { f.halted = append(f.halted, repo) })
	s := NewServer(nil)
	s.SetScheduler(sched)
	f.s = s
	return f
}

func (f *grantFixture) call(t *testing.T, method string, params any) (any, error) {
	t.Helper()
	raw, _ := json.Marshal(params)
	return f.s.methods[method](context.Background(), raw)
}

func (f *grantFixture) acquire(t *testing.T, runID, adapter string) *ProviderKeyAcquireResult {
	t.Helper()
	out, err := f.call(t, "providerKey.acquire", ProviderKeyAcquireParams{
		RunID: runID, Repo: "acme/app", IssueNumber: 7, Stage: "feature-dev", Adapter: adapter, EstimateUSD: 1,
	})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	res := out.(*ProviderKeyAcquireResult)
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), grantTestKey) {
		t.Fatalf("the key value is in the acquire response: %s", raw)
	}
	return res
}

func (f *grantFixture) settle(t *testing.T, p ProviderKeySettleParams) error {
	t.Helper()
	_, err := f.call(t, "providerKey.settle", p)
	return err
}

func (f *grantFixture) runtime(t *testing.T, runID string) *state.RuntimeState {
	t.Helper()
	f.s.runtimesMu.Lock()
	defer f.s.runtimesMu.Unlock()
	e := f.s.activeRuntimes[runID]
	if e == nil {
		t.Fatalf("run %s is not in the IPC registry", runID)
	}
	return e.rs
}

func TestProviderKeyAcquire_GrantWritesOneShotEnvFile(t *testing.T) {
	var logs strings.Builder
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	f := newGrantFixture(t, grantScope(config.OnExhaustedFallback, 50, "2026-12-15"))
	t.Cleanup(func() {
		if strings.Contains(logs.String(), grantTestKey) {
			t.Errorf("the key value reached a log line")
		}
	})
	res := f.acquire(t, f.runID, "claude-sdk")
	if res.GrantID == "" || res.ProviderEnvFile == "" || res.Halt {
		t.Fatalf("want a grant with an env file, got %+v", res)
	}
	info, err := os.Stat(res.ProviderEnvFile)
	if err != nil {
		t.Fatalf("env file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("env file mode = %v, want 0600", info.Mode().Perm())
	}
	body, _ := os.ReadFile(res.ProviderEnvFile)
	if !strings.Contains(string(body), grantTestKey) {
		t.Fatalf("the env file does not carry the key")
	}
	auth, ok := f.runtime(t, f.runID).ProviderAuthFor(state.PipelineStage("feature-dev"))
	if !ok || auth.Auth != string(providerkey.AuthStoredKey) || auth.Fingerprint == "" || auth.Fingerprint != res.Fingerprint {
		t.Fatalf("runtime provider auth = %+v (ok=%v), want stored_key with the fingerprint %q", auth, ok, res.Fingerprint)
	}
	if err := f.settle(t, ProviderKeySettleParams{GrantID: res.GrantID, RunID: f.runID, Applied: true, CostUSD: 0.5}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(res.ProviderEnvFile); !os.IsNotExist(err) {
		t.Fatalf("settle must remove the one-shot env file, stat err = %v", err)
	}
}

func TestProviderKeyAcquire_OutOfScopeGetsNoFile(t *testing.T) {
	sc := grantScope(config.OnExhaustedFallback, 50, "2026-12-15")
	// #4232: the default adapters include claude, so the withheld-adapter
	// refusal (#4225) needs a scope whose explicit list leaves claude out.
	sc.UseFor.Adapters = []string{"claude-sdk"}
	f := newGrantFixture(t, sc)
	res := f.acquire(t, f.runID, "claude")
	if res.GrantID != "" || res.ProviderEnvFile != "" || res.Halt {
		t.Fatalf("an adapter not opted in must get no grant: %+v", res)
	}
	if res.Reason != string(providerkey.ReasonAdapterNotOptedIn) {
		t.Fatalf("reason = %q, want %q", res.Reason, providerkey.ReasonAdapterNotOptedIn)
	}
	out, err := f.call(t, "providerKey.acquire", ProviderKeyAcquireParams{
		RunID: f.runID, Repo: "other/repo", IssueNumber: 7, Stage: "feature-dev", Adapter: "claude-sdk",
	})
	if err != nil {
		t.Fatal(err)
	}
	if r := out.(*ProviderKeyAcquireResult); r.GrantID != "" || r.ProviderEnvFile != "" || r.Halt {
		t.Fatalf("a repository outside the scope must get no grant: %+v", r)
	}
}

// #4232: with the enabled toggle off no stage gets the key whatever the
// scope says, and the refusal names the toggle.
func TestProviderKeyAcquire_DisabledToggleGetsNoFile(t *testing.T) {
	sc := grantScope(config.OnExhaustedFallback, 50, "2026-12-15")
	sc.Enabled = false
	f := newGrantFixture(t, sc)
	res := f.acquire(t, f.runID, "claude-sdk")
	if res.GrantID != "" || res.ProviderEnvFile != "" || res.Halt {
		t.Fatalf("a disabled toggle must get no grant: %+v", res)
	}
	if res.Reason != string(providerkey.ReasonDisabled) {
		t.Fatalf("reason = %q, want %q", res.Reason, providerkey.ReasonDisabled)
	}
}

func TestProviderKeyAcquire_HaltOnExhaustedKey(t *testing.T) {
	// Expired before grantTestNow: unusable, and on_exhausted: halt.
	f := newGrantFixture(t, grantScope(config.OnExhaustedHalt, 50, "2026-12-01"))
	res := f.acquire(t, f.runID, "claude-sdk")
	if !res.Halt || res.GrantID != "" || res.ProviderEnvFile != "" {
		t.Fatalf("want halt with no grant, got %+v", res)
	}
	if strings.Join(f.halted, ",") != "acme/app,acme/lib" {
		t.Fatalf("halted = %v, want every repository in the scope", f.halted)
	}
	if !strings.Contains(f.runtime(t, f.runID).StageErrors["feature-dev"], "unusable") {
		t.Fatalf("the halted stage must carry the refusal as its error")
	}
}

func TestProviderKeySettle_NotAppliedReleasesAndBooksNothing(t *testing.T) {
	// A $2 cap with $1 estimates: two grants fit only if the first is released.
	f := newGrantFixture(t, grantScope(config.OnExhaustedFallback, 2.5, "2026-12-15"))
	first := f.acquire(t, f.runID, "claude-sdk")
	if err := f.settle(t, ProviderKeySettleParams{GrantID: first.GrantID, RunID: f.runID, Applied: false, CostUSD: 9}); err != nil {
		t.Fatal(err)
	}
	if spent, _ := f.ledger.Spent(first.Fingerprint); spent != 0 {
		t.Fatalf("a not-applied grant booked $%.2f", spent)
	}
	auth, _ := f.runtime(t, f.runID).ProviderAuthFor(state.PipelineStage("feature-dev"))
	if auth.Auth != string(providerkey.AuthFallbackSubscription) || auth.Reason != string(providerkey.ReasonNotDelivered) {
		t.Fatalf("not applied must record the default login, got %+v", auth)
	}
	second := f.acquire(t, f.runID, "claude-sdk")
	third := f.acquire(t, f.runID, "claude-sdk")
	if second.GrantID == "" || third.GrantID == "" {
		t.Fatalf("the released reservation must free the cap: second %+v third %+v", second, third)
	}
}

func TestProviderKeySettle_AppliedBooksCost(t *testing.T) {
	f := newGrantFixture(t, grantScope(config.OnExhaustedFallback, 50, "2026-12-15"))
	res := f.acquire(t, f.runID, "claude-sdk")
	if err := f.settle(t, ProviderKeySettleParams{GrantID: res.GrantID, RunID: f.runID, Applied: true, CostUSD: 1.25}); err != nil {
		t.Fatal(err)
	}
	spent, err := f.ledger.Spent(res.Fingerprint)
	if err != nil || spent != 1.25 {
		t.Fatalf("spent = %v (err %v), want 1.25", spent, err)
	}
	if ex, _ := f.ledger.IsExhausted(res.Fingerprint); ex {
		t.Fatalf("an applied stage without a billing rejection must not mark the key exhausted")
	}
}

func TestProviderKeySettle_BillingRejectionMarksExhausted(t *testing.T) {
	f := newGrantFixture(t, grantScope(config.OnExhaustedFallback, 50, "2026-12-15"))
	res := f.acquire(t, f.runID, "claude-sdk")
	if err := f.settle(t, ProviderKeySettleParams{GrantID: res.GrantID, RunID: f.runID, Applied: true, BillingRejected: true}); err != nil {
		t.Fatal(err)
	}
	if ex, _ := f.ledger.IsExhausted(res.Fingerprint); !ex {
		t.Fatalf("a billing rejection must mark the key exhausted")
	}
	next := f.acquire(t, f.runID, "claude-sdk")
	if next.GrantID != "" || next.Reason != string(providerkey.ReasonExhausted) {
		t.Fatalf("an exhausted key must not be granted again: %+v", next)
	}
}

func TestProviderKeySettle_RefusesUnknownSettledAndForeignGrants(t *testing.T) {
	f := newGrantFixture(t, grantScope(config.OnExhaustedFallback, 50, "2026-12-15"))
	res := f.acquire(t, f.runID, "claude-sdk")

	if err := f.settle(t, ProviderKeySettleParams{GrantID: "nope", RunID: f.runID, Applied: true, CostUSD: 1}); err == nil {
		t.Fatalf("an unknown grant id must be refused")
	}
	if err := f.settle(t, ProviderKeySettleParams{GrantID: res.GrantID, RunID: newTestRunID(), Applied: true, CostUSD: 1}); err == nil {
		t.Fatalf("a grant id settled by another run must be refused")
	}
	if spent, _ := f.ledger.Spent(res.Fingerprint); spent != 0 {
		t.Fatalf("a refused settle booked $%.2f", spent)
	}
	if _, err := os.Stat(res.ProviderEnvFile); err != nil {
		t.Fatalf("a refused settle must leave the grant as it was: %v", err)
	}
	if err := f.settle(t, ProviderKeySettleParams{GrantID: res.GrantID, RunID: f.runID, Applied: true, CostUSD: 1}); err != nil {
		t.Fatalf("the owner's settle after the refusals: %v", err)
	}
	if err := f.settle(t, ProviderKeySettleParams{GrantID: res.GrantID, RunID: f.runID, Applied: true, CostUSD: 1}); err == nil {
		t.Fatalf("an already-settled grant id must be refused")
	}
	if spent, _ := f.ledger.Spent(res.Fingerprint); spent != 1 {
		t.Fatalf("spent = %v, want exactly one booking of 1", spent)
	}
}

func TestProviderKeyGrant_FeatureAdvertised(t *testing.T) {
	if featureProviderKeyGrant != "provider_key_grant" {
		t.Fatalf("feature name = %q", featureProviderKeyGrant)
	}
}

// TestProviderKeyAcquire_HoldsForFundingDecision: on the extension's path an
// unanswered decision is no grant and halt: true with a reason naming it, and
// the run records neither a started stage nor an error (#4245). Answering the
// card through the daemon's executor lets the next acquire through.
func TestProviderKeyAcquire_HoldsForFundingDecision(t *testing.T) {
	f := newGrantFixture(t, grantScope(config.OnExhaustedAsk, 0, "2026-12-31"))
	store := attention.New(layouttest.Repo(t))
	f.sched.SetAttention(store)

	res := f.acquire(t, f.runID, "claude")
	if !res.Halt || res.GrantID != "" || res.ProviderEnvFile != "" || !strings.Contains(res.Reason, "provider-key decision pending") {
		t.Fatalf("acquire while pending = %+v", res)
	}
	snap := f.runtime(t, f.runID).Snapshot()
	if len(snap.StageErrors) != 0 || snap.Stage == state.StageFeatureDev || len(f.halted) != 0 {
		t.Fatalf("a held stage was recorded: stage=%q errors=%v halted=%v", snap.Stage, snap.StageErrors, f.halted)
	}
	cards, err := store.List(attention.ListFilter{})
	if err != nil || len(cards) != 1 {
		t.Fatalf("cards = %+v, %v; want one", cards, err)
	}
	if raw, _ := json.Marshal(cards[0]); strings.Contains(string(raw), grantTestKey) {
		t.Fatal("the card carries the key")
	}
	wakes := make(chan struct{}, 8)
	f.sched.OnQueueChanged(func(orchestrator.QueueState) { wakes <- struct{}{} })
	if _, err := store.Resolve(context.Background(), cards[0].ID, providerkey.ChoiceUseSubscription, "tester", "", "", f.s); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wakes:
	case <-time.After(10 * time.Second):
		t.Fatal("the answer did not wake the queue")
	}
	res = f.acquire(t, f.runID, "claude")
	if res.Halt || res.GrantID != "" {
		t.Fatalf("acquire after use_subscription = %+v", res)
	}
	if rec := f.runtime(t, f.runID).StageProviderAuth["feature-dev"]; rec.Reason != "operator_choice" {
		t.Fatalf("run record = %+v, want operator_choice", rec)
	}
}

// TestProviderKeyAcquire_CardWithoutAutonomousScheduler: a daemon that does not
// hold the scheduler lease still raises, lists and answers the funding card,
// which is what `nightgauge attention` reaches first (#4245).
func TestProviderKeyAcquire_CardWithoutAutonomousScheduler(t *testing.T) {
	f := newGrantFixtureAt(t, layouttest.Repo(t), grantScope(config.OnExhaustedAsk, 0, "2026-12-31"))
	if f.s.attentionStore() != nil {
		t.Fatal("the fixture has an autonomous scheduler's store")
	}
	for range 2 {
		if res := f.acquire(t, f.runID, "claude"); !res.Halt || !strings.Contains(res.Reason, "provider-key decision pending") {
			t.Fatalf("acquire while pending = %+v", res)
		}
	}
	out, err := f.call(t, "attention.list", AttentionListParams{})
	if err != nil {
		t.Fatal(err)
	}
	cards := out.(AttentionListResult).Requests
	if len(cards) != 1 || cards[0].Producer != "provider-key-choice" {
		t.Fatalf("attention.list = %+v, want the one funding card", cards)
	}
	if _, err := f.call(t, "attention.acknowledge", AttentionAcknowledgeParams{ID: cards[0].ID}); err != nil {
		t.Fatal(err)
	}
	out, err = f.call(t, "attention.resolve", AttentionResolveParams{ID: cards[0].ID, OptionID: providerkey.ChoiceUseSubscription})
	if err != nil || !out.(AttentionResolveResult).Ok {
		t.Fatalf("attention.resolve = %+v, %v", out, err)
	}
	if res := f.acquire(t, f.runID, "claude"); res.Halt {
		t.Fatalf("acquire after the answer = %+v", res)
	}
	if rec := f.runtime(t, f.runID).StageProviderAuth["feature-dev"]; rec.Reason != "operator_choice" {
		t.Fatalf("run record = %+v, want operator_choice", rec)
	}
}
