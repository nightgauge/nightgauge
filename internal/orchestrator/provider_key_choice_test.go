package orchestrator

import (
	"context"
	"encoding/json"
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
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/intelligence/teams"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/platform"
	"github.com/nightgauge/nightgauge/internal/providerkey"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/internal/trust"
	"github.com/nightgauge/nightgauge/pkg/types"
)

// askFixture is a scheduler over one ledger directory whose scope asks. The
// clock, the plan readings and the scope are the test's to move; restart
// builds a second scheduler over the same machine and workspace state.
type askFixture struct {
	t      *testing.T
	dir    string
	store  *attention.Store
	sc     *config.ProviderAPIKeyScope
	now    time.Time
	limits []providerkey.PlanLimit
	paused []string
	s      *Scheduler
	// bare leaves the scheduler without an injected attention store, as every
	// command but the autonomous scheduler builds it. store is then a second
	// store over the same workspace, opened as `nightgauge attention` does.
	bare bool
}

func newAskFixture(t *testing.T, sc *config.ProviderAPIKeyScope) *askFixture {
	t.Helper()
	f := &askFixture{t: t, dir: t.TempDir(), store: newAttentionStore(layouttest.Repo(t)), sc: sc, now: gateTestNow}
	f.restart()
	return f
}

func planAskScope() *config.ProviderAPIKeyScope {
	sc := gateScope(10, config.OnExhaustedFallback, "acme/app", "acme/lib")
	sc.Prefer, sc.OnPlanExhausted = config.PreferSubscription, config.OnPlanExhaustedAsk
	return sc
}

func (f *askFixture) restart() {
	f.t.Helper()
	s := NewScheduler(nil, SchedulerConfig{WorkspaceRoot: f.t.TempDir()})
	f.install(s)
}

func (f *askFixture) install(s *Scheduler) {
	g := newTestGate(f.t, f.sc, f.dir, &gateFakeKeys{})
	g.resolver.Now = func() time.Time { return f.now }
	g.resolver.PlanLimits = func(string, time.Time) []providerkey.PlanLimit { return f.limits }
	s.providerKeyOnce.Do(func() {})
	s.providerKey = g
	if !f.bare {
		s.SetAttention(f.store)
	}
	s.OnProviderKeyHalt(func(repo, _ string, _ int, _ string) { f.paused = append(f.paused, repo) })
	f.s = s
}

func (f *askFixture) acquire(repo string) (providerkey.Grant, bool, string, *state.RuntimeState) {
	rt := &state.RuntimeState{}
	g, halt, reason := f.s.AcquireProviderKey(context.Background(),
		ProviderKeyStageRequest{Repo: repo, Issue: 1, Stage: "feature-dev", Adapter: "claude", EstimateUSD: 1}, rt)
	f.s.providerKey.Release(g)
	return g, halt, reason, rt
}

func (f *askFixture) cards() []attention.DecisionRequest {
	f.t.Helper()
	cards, err := openProviderKeyChoices(f.store)
	if err != nil {
		f.t.Fatal(err)
	}
	return cards
}

func (f *askFixture) oneCard() attention.DecisionRequest {
	f.t.Helper()
	cards := f.cards()
	if len(cards) != 1 {
		f.t.Fatalf("open cards = %d, want one: %+v", len(cards), cards)
	}
	return cards[0]
}

// choiceExecutor resolves a card through the scheduler, as the daemon does.
type choiceExecutor struct{ s *Scheduler }

func (e choiceExecutor) ExecuteVerb(_ context.Context, req *attention.DecisionRequest, opt attention.Option) error {
	return e.s.ChooseProviderKey(req, opt)
}

func (f *askFixture) answer(option string) {
	f.t.Helper()
	if _, err := f.store.Resolve(context.Background(), f.oneCard().ID, option, "tester", "", "", choiceExecutor{f.s}); err != nil {
		f.t.Fatalf("answer %s: %v", option, err)
	}
}

// TestProviderKeyChoice_PlanOneCardPerEpisode: the first in-scope stage raises
// the card, a second stage in another scoped repository raises none, both are
// held with nothing recorded, and an out-of-scope repository is untouched.
// Serial: redirects the standard logger.
func TestProviderKeyChoice_PlanOneCardPerEpisode(t *testing.T) {
	var buf strings.Builder
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })

	f := newAskFixture(t, planAskScope())
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	for _, repo := range []string{"acme/app", "acme/lib", "acme/app"} {
		g, halt, reason, rt := f.acquire(repo)
		if !halt || g.Granted() || !g.Holds() {
			t.Fatalf("%s: grant %+v halt=%v", repo, g, halt)
		}
		if !strings.HasPrefix(reason, "[blocked-dependency] provider-key decision pending") || !strings.Contains(reason, "five_hour") {
			t.Fatalf("%s: reason %q does not name the pending decision", repo, reason)
		}
		if ClassifyTerminalKind(reason) != TerminalKindBlockedDependency {
			t.Fatalf("reason %q does not classify as a deferral", reason)
		}
		if len(rt.StageProviderAuth) != 0 || len(rt.StageErrors) != 0 {
			t.Fatalf("%s: a held stage was recorded: %+v", repo, rt)
		}
		f.oneCard()
	}
	if len(f.paused) != 0 {
		t.Fatalf("a hold paused %v", f.paused)
	}
	if _, halt, _, _ := f.acquire("acme/other"); halt {
		t.Fatal("an out-of-scope repository was held")
	}
	if held, _ := f.s.ProviderKeyHeld("acme/other"); held {
		t.Fatal("ProviderKeyHeld holds an out-of-scope repository")
	}
	if held, why := f.s.ProviderKeyHeld("acme/lib"); !held || !strings.Contains(why, "pending") {
		t.Fatalf("ProviderKeyHeld(acme/lib) = %v %q", held, why)
	}

	card := f.oneCard()
	if at, err := time.Parse(time.RFC3339Nano, card.ExpiresAt); err != nil || !at.Equal(gatePlanLimit.ResetsAt) {
		t.Errorf("the card expires at %q, want the reset %v", card.ExpiresAt, gatePlanLimit.ResetsAt)
	}
	for _, want := range []string{"2026-12-10T14:00:00Z", "$10.00 left", "Stored API key", "Subscription", "acme/app, acme/lib"} {
		if !strings.Contains(card.Body, want) {
			t.Errorf("card body lacks %q:\n%s", want, card.Body)
		}
	}
	if len(card.Options) != 2 || card.Options[0].ID != providerkey.ChoiceUseKey || card.Options[1].ID != providerkey.ChoiceWait {
		t.Errorf("options = %+v", card.Options)
	}
	raw, _ := json.Marshal(card)
	stored, err := os.ReadFile(f.s.providerKey.ledger.Choices().Path())
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"card": string(raw), "log": buf.String(), "choices file": string(stored)} {
		if strings.Contains(text, gateTestKey) {
			t.Errorf("the %s carries the key", name)
		}
	}
}

// TestProviderKeyChoice_PlanUseKey: the key is granted to every scoped stage
// until the reset, survives a restart, then the subscription is back with no
// further card.
func TestProviderKeyChoice_PlanUseKey(t *testing.T) {
	t.Parallel()
	f := newAskFixture(t, planAskScope())
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	f.acquire("acme/app")
	f.answer(providerkey.ChoiceUseKey)
	f.restart()
	for _, repo := range []string{"acme/app", "acme/lib"} {
		g, halt, _, rt := f.acquire(repo)
		if halt || !g.Granted() {
			t.Fatalf("%s after the answer: %+v halt=%v", repo, g, halt)
		}
		if rec := rt.StageProviderAuth["feature-dev"]; rec.Auth != "stored_key" || rec.Reason != "operator_choice" {
			t.Fatalf("%s run record = %+v", repo, rec)
		}
	}
	// The override keeps the key's own rules: another adapter gets nothing.
	optIn(f.sc, "claude-sdk")
	if g, halt, _, _ := f.acquire("acme/app"); halt || g.Granted() {
		t.Fatalf("an adapter not opted in: %+v halt=%v", g, halt)
	}
	optIn(f.sc, "claude")

	f.now = gatePlanLimit.ResetsAt.Add(time.Second)
	g, halt, _, rt := f.acquire("acme/app")
	if halt || g.Granted() || rt.StageProviderAuth["feature-dev"].Reason != "prefer_subscription" {
		t.Fatalf("after the reset: %+v halt=%v rec=%+v", g, halt, rt.StageProviderAuth)
	}
	if cards := f.cards(); len(cards) != 0 {
		t.Fatalf("cards after the reset: %+v", cards)
	}
}

func TestProviderKeyChoice_PlanWait(t *testing.T) {
	t.Parallel()
	f := newAskFixture(t, planAskScope())
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	f.acquire("acme/app")
	f.answer(providerkey.ChoiceWait)
	f.restart()
	if _, halt, reason, _ := f.acquire("acme/lib"); !halt || !strings.Contains(reason, "waiting for") {
		t.Fatalf("wait: halt=%v reason=%q", halt, reason)
	}
	if held, _ := f.s.ProviderKeyHeld("acme/app"); !held {
		t.Fatal("wait does not hold dispatch")
	}
	if cards := f.cards(); len(cards) != 0 {
		t.Fatalf("an answered decision has a card: %+v", cards)
	}
	f.now = gatePlanLimit.ResetsAt.Add(time.Second)
	if held, why := f.s.ProviderKeyHeld("acme/app"); held {
		t.Fatalf("still held after the reset: %s", why)
	}
	if _, halt, _, _ := f.acquire("acme/app"); halt {
		t.Fatal("still held at the gate after the reset")
	}
}

func TestProviderKeyChoice_KeySpent(t *testing.T) {
	t.Parallel()
	for _, choice := range []string{providerkey.ChoiceUseSubscription, providerkey.ChoiceHalt} {
		t.Run(choice, func(t *testing.T) {
			t.Parallel()
			f := newAskFixture(t, gateScope(10, config.OnExhaustedAsk, "acme/app", "acme/lib"))
			g, _, _, _ := f.acquire("acme/app")
			if !g.Granted() {
				t.Fatalf("a usable key under ask: %+v", g)
			}
			f.s.providerKey.MarkBillingRejected(g, "acme/app", "feature-dev")
			f.acquire("acme/app")
			f.acquire("acme/lib")
			card := f.oneCard()
			if len(card.Options) != 2 || card.Options[0].ID != providerkey.ChoiceUseSubscription || card.Options[1].ID != providerkey.ChoiceHalt {
				t.Fatalf("options = %+v", card.Options)
			}
			if !strings.Contains(card.Body, "rejected a stage for billing") || card.Context.Blocker != "provider key exhausted" {
				t.Fatalf("the card does not say why: %q\n%s", card.Context.Blocker, card.Body)
			}
			f.answer(choice)
			f.restart()
			_, halt, reason, rt := f.acquire("acme/app")
			if choice == providerkey.ChoiceHalt {
				if !halt || strings.Contains(reason, "[blocked-dependency]") || len(f.paused) != 2 {
					t.Fatalf("halt: halt=%v reason=%q paused=%v", halt, reason, f.paused)
				}
				return
			}
			if rec := rt.StageProviderAuth["feature-dev"]; halt || rec.Auth != "fallback_subscription" || rec.Reason != "operator_choice" {
				t.Fatalf("use_subscription: halt=%v rec=%+v", halt, rec)
			}
			if len(f.paused) != 0 {
				t.Fatalf("use_subscription paused %v", f.paused)
			}
		})
	}
}

// TestProviderKeyChoice_CardFollowsTheDecision: a lost card comes back while
// the decision is pending, and a decision the operator settled in config
// retracts it and wakes the queue.
func TestProviderKeyChoice_CardFollowsTheDecision(t *testing.T) {
	t.Parallel()
	sc := gateScope(0.5, config.OnExhaustedAsk, "acme/app")
	f := newAskFixture(t, sc)
	f.acquire("acme/app")
	if card := f.oneCard(); !strings.Contains(card.Body, "reaches the cap") || !strings.Contains(card.Body, "$0.50 cap") {
		t.Fatalf("the card does not name the cap:\n%s", card.Body)
	}
	if _, err := f.store.AutoResolveUnobserved(producerProviderKeyChoice, nil); err != nil {
		t.Fatal(err)
	}
	if held, _ := f.s.ProviderKeyHeld("acme/app"); !held {
		t.Fatal("not held")
	}
	f.oneCard()
	f.s.CheckProviderKeyHolds()
	f.oneCard() // still pending: not retracted

	wakes := make(chan struct{}, 8) // the callback runs on its own goroutine
	f.s.OnQueueChanged(func(QueueState) { wakes <- struct{}{} })
	raised := 50.0
	sc.BudgetUSD = &raised
	f.s.CheckProviderKeyHolds()
	if cards := f.cards(); len(cards) != 0 {
		t.Fatalf("the cap was raised and the card stayed: %+v", cards)
	}
	if recs, err := f.s.providerKey.ledger.Choices().Records(); err != nil || len(recs) != 0 {
		t.Fatalf("a decision nobody needs was kept: %+v, %v", recs, err)
	}
	<-wakes // no deadline: go test names a hang here
	if len(f.s.providerKeyHolds) != 0 {
		t.Fatalf("still remembered as held: %v", f.s.providerKeyHolds)
	}
}

func TestExecuteProviderKeyChoice_Refuses(t *testing.T) {
	t.Parallel()
	f := newAskFixture(t, planAskScope())
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	f.acquire("acme/app")
	card := f.oneCard()
	choices := f.s.providerKey.ledger.Choices()
	good := card.Options[0]
	for name, mutate := range map[string]func(*attention.DecisionRequest, *attention.Option){
		"arguments":      func(_ *attention.DecisionRequest, o *attention.Option) { o.Args = map[string]any{"episode": "x"} },
		"verb":           func(_ *attention.DecisionRequest, o *attention.Option) { o.Verb = attention.VerbNoop },
		"producer":       func(r *attention.DecisionRequest, _ *attention.Option) { r.Producer = "other" },
		"episode":        func(r *attention.DecisionRequest, _ *attention.Option) { r.Fingerprint = "key:anthropic:x@1" },
		"foreign choice": func(_ *attention.DecisionRequest, o *attention.Option) { o.ID = providerkey.ChoiceHalt },
	} {
		req, opt := card, good
		mutate(&req, &opt)
		if err := ExecuteProviderKeyChoice(choices, &req, opt, f.now); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if recs, _ := choices.Records(); recs[0].Choice != "" {
		t.Fatalf("a refused answer was stored: %+v", recs[0])
	}
}

// TestRunPipeline_ProviderKeyChoiceDefers drives the CLI scheduler's path: a
// held run dispatches nothing, is a deferral rather than a failure, and the
// answer lets the next run through with operator_choice recorded.
//
// Serial: swaps package var reconcileExecGh.
func TestRunPipeline_ProviderKeyChoiceDefers(t *testing.T) {
	stubReconcileGh(t, func(context.Context, ...string) ([]byte, error) { return []byte(`{"state":"OPEN"}`), nil })
	sc := optIn(planAskScope(), "claude")
	sc.UseFor.Repos = []string{"nightgauge/nightgauge"}
	f := newAskFixture(t, sc)
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	runner := &keyedStageRunner{}
	root := t.TempDir()
	seedRefusalRepo(t, root, allRefusalStageSkills)
	t.Cleanup(func() { dropSkillSnapshot(root, 4245) }) // a held run keeps it, read-only
	s := newRefusalSchedulerWithAdapter(root, runner, adapters.NewClaudeAdapter())
	f.install(s)
	var last *state.RuntimeState
	why := ""
	s.OnPipelineComplete(func(_ string, _ int, rt *state.RuntimeState, _ bool) {
		last = rt
		if v, ok := s.providerKeyDeferrals.Load(rt.RunID); ok {
			why = v.(string)
		}
	})
	var mu sync.Mutex
	var done []bool
	s.telemetryEnabled = true
	s.telemetrySvc = &hookTelemetry{onEvent: func(e platform.PipelineEvent) {
		if e.EventType == "pipeline_done" && e.Success != nil {
			mu.Lock()
			done = append(done, *e.Success)
			mu.Unlock()
		}
	}}

	ok, kind := s.runPipeline(context.Background(), types.BoardItem{Number: 4245, Repo: "nightgauge/nightgauge", ID: "item"})
	if ok || kind != TerminalKindBlockedDependency {
		t.Fatalf("held run: ok=%v kind=%q", ok, kind)
	}
	if n := len(runner.dispatched()); n != 0 {
		t.Fatalf("a held run dispatched %d stage(s)", n)
	}
	if last == nil || len(last.Snapshot().StageErrors) != 0 {
		t.Fatalf("a held run recorded a stage error: %+v", last)
	}
	if !strings.Contains(why, "pending") {
		t.Fatalf("the completion callback saw deferral %q", why)
	}
	if _, kept := s.providerKeyDeferrals.Load(last.RunID); kept {
		t.Fatal("the deferral outlived its run")
	}
	mu.Lock()
	if len(done) != 1 || !done[0] {
		t.Errorf("pipeline_done success = %v, want one non-failure", done)
	}
	mu.Unlock()
	if len(f.paused) != 0 {
		t.Fatalf("a held run paused %v", f.paused)
	}

	f.answer(providerkey.ChoiceUseKey)
	s.runPipeline(context.Background(), types.BoardItem{Number: 4246, Repo: "nightgauge/nightgauge", ID: "item2"})
	got := runner.dispatched()
	if len(got) == 0 || got[0]["ANTHROPIC_API_KEY"] != gateTestKey {
		t.Fatalf("after use_key the stage got %v", got)
	}
	recorded := false
	for _, a := range last.StageProviderAuth {
		recorded = recorded || a.Auth == "stored_key" && a.Reason == "operator_choice"
	}
	if !recorded {
		t.Fatalf("operator_choice not recorded: %+v", last.StageProviderAuth)
	}
}

// TestDequeueIndependent_HoldsForFundingDecision: a held repository's item
// stays pending while another repository's is taken, and goes once answered.
func TestDequeueIndependent_HoldsForFundingDecision(t *testing.T) {
	t.Parallel()
	f := newAskFixture(t, planAskScope())
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	f.acquire("acme/app")
	execMgr := f.s.execMgr
	s := newDequeueExcludeFixture(t, nil)
	s.execMgr = execMgr
	s.trustGate = trust.NewGate(&fakeTrustForge{levels: map[string]trust.Level{"maintainer": trust.LevelWrite},
		signals: map[string]trust.Signals{"acme/app#1": {Author: "maintainer"}, "acme/other#2": {Author: "maintainer"}}}, nil)
	f.install(s)
	s.QueueAddItem(QueueItem{Repo: "acme/app", IssueNumber: 1}, QueueItem{Repo: "acme/other", IssueNumber: 2})
	if got := s.DequeueIndependent(t.Context(), 5, nil); len(got) != 1 || got[0].IssueNumber != 2 {
		t.Fatalf("dequeued %+v, want only acme/other#2", got)
	}
	if pending := s.QueuePendingItems(); len(pending) != 1 || pending[0].IssueNumber != 1 {
		t.Fatalf("pending = %+v, want acme/app#1 still pending", pending)
	}
	f.answer(providerkey.ChoiceUseKey)
	if got := s.DequeueIndependent(t.Context(), 5, nil); len(got) != 1 || got[0].IssueNumber != 1 {
		t.Fatalf("after the answer dequeued %+v, want acme/app#1", got)
	}

	// A bare slug is qualified with the scheduler's owner.
	s.owner = "acme"
	f.limits = []providerkey.PlanLimit{{Bucket: "seven_day", ResetsAt: gateTestNow.Add(48 * time.Hour)}}
	f.acquire("acme/app")
	if held, _ := s.ProviderKeyHeld("app"); !held {
		t.Fatal("a bare repository slug escaped the hold")
	}
}

// TestAutonomous_FundingDecisionHoldsWithoutFailure: dispatch skips the held
// repository alone, a held completion is charged nothing and raises no
// blocked-by card, and the reservation is released.
func TestAutonomous_FundingDecisionHoldsWithoutFailure(t *testing.T) {
	t.Parallel()
	as := providerBillingScheduler(t)
	sc := planAskScope()
	sc.UseFor.Repos = []string{"acme/web"}
	f := newAskFixture(t, sc)
	f.store = as.attention
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	if as.scheduler == nil {
		as.scheduler = NewScheduler(nil, SchedulerConfig{WorkspaceRoot: t.TempDir()})
	}
	f.install(as.scheduler)
	f.acquire("acme/web")

	if got := as.dispatchStopFor(CandidateItem{Repo: "acme/web", Number: 10}, 1); got != dispatchStopRepo {
		t.Fatalf("held repository: dispatchStop = %v", got)
	}
	if got := as.dispatchStopFor(CandidateItem{Repo: "acme/api", Number: 20}, 1); got != dispatchClear {
		t.Fatalf("other repository: dispatchStop = %v", got)
	}
	items := []QueueItem{{Repo: "acme/web", IssueNumber: 10, AddedAt: time.Now()}, {Repo: "acme/api", IssueNumber: 20, AddedAt: time.Now()}}
	as.scheduler.QueueAddItem(items...)
	reserved := as.slotAvailability().reserved
	if reserved != 1 {
		t.Errorf("reserved = %d, want 1: a held item reserves no slot", reserved)
	}

	// The extension's completion carries generic deferral text; the Go path's
	// names the decision, which may be answered before the completion arrives.
	as.NotifyComplete("acme/web", 10, false, false, TerminalKindBlockedDependency, "")
	as.NotifyComplete("acme/api", 20, false, false, TerminalKindBlockedDependency, "[blocked-dependency] provider-key decision pending: x")
	as.drainBackground()
	as.mu.Lock()
	charged, status := as.state.LifetimeIssueFailures[repoIssueKey("acme/web", 10)], as.state.Status
	as.mu.Unlock()
	if charged != 0 || status != "running" {
		t.Errorf("lifetime failures = %d, status = %q", charged, status)
	}
	for _, r := range openRequests(t, as) {
		if r.Producer != producerProviderKeyChoice {
			t.Errorf("a held run raised %q", r.IdempotencyKey)
		}
	}

	as.NotifyComplete("acme/api", 21, false, false, TerminalKindBlockedDependency, "[blocked-dependency] blockedBy #3 open")
	as.drainBackground()
	blockedBy := 0
	for _, r := range openRequests(t, as) {
		if r.Producer == "blocked-by-deferral" {
			blockedBy++
		}
	}
	if blockedBy != 1 {
		t.Errorf("blocked-by cards = %d, want the ordinary deferral's one", blockedBy)
	}

	if _, ok := as.providerKeyScopeRecoverable("anthropic"); !ok {
		t.Error("fallback scope not recoverable")
	}
	sc.OnExhausted = config.OnExhaustedAsk
	if mode, ok := as.providerKeyScopeRecoverable("anthropic"); !ok || mode != config.OnExhaustedAsk {
		t.Errorf("a billing rejection under ask parks: %q %v", mode, ok)
	}
}

// TestAutonomous_HeldRunBooksNoFailure drives a held run through the callback
// Run installs: the run is a deferral, charged nothing, and pauses nothing.
//
// Serial: swaps package var reconcileExecGh.
func TestAutonomous_HeldRunBooksNoFailure(t *testing.T) {
	stubReconcileGh(t, func(context.Context, ...string) ([]byte, error) { return []byte(`{"state":"OPEN"}`), nil })
	const repo = "nightgauge/nightgauge"
	as := providerBillingScheduler(t)
	sc := planAskScope()
	sc.UseFor.Repos = []string{repo}
	f := newAskFixture(t, sc)
	f.store = as.attention
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	root := t.TempDir()
	seedRefusalRepo(t, root, allRefusalStageSkills)
	t.Cleanup(func() { dropSkillSnapshot(root, 4247) }) // a held run keeps it, read-only
	s := newRefusalSchedulerWithAdapter(root, &keyedStageRunner{}, adapters.NewClaudeAdapter())
	f.install(s)
	as.scheduler = s
	s.OnPipelineComplete(as.onRunPipelineComplete)

	// The attempts of earlier real failures stand; the hold adds none.
	key := repoIssueKey(repo, 4247)
	as.retryBackoff = map[string]retryPlan{key: {Attempts: 1}}
	s.runPipeline(context.Background(), types.BoardItem{Number: 4247, Repo: repo, ID: "item"})
	as.drainBackground()
	as.mu.Lock()
	defer as.mu.Unlock()
	if plan := as.retryBackoff[key]; plan.Attempts != 1 || plan.Kind != TerminalKindBlockedDependency || !plan.Until.After(time.Now()) {
		t.Fatalf("retry plan = %+v, want a backoff that used no attempt", plan)
	}
	if n := as.state.LifetimeIssueFailures[repoIssueKey(repo, 4247)]; n != 0 || as.state.Status != "running" || repoPaused(as.state, repo) {
		t.Fatalf("lifetime failures = %d, status = %q, paused = %v", n, as.state.Status, repoPaused(as.state, repo))
	}
	if len(as.state.Failed) != 1 || as.state.Failed[0].Kind != TerminalKindBlockedDependency || !strings.Contains(as.state.Failed[0].Reason, "pending") {
		t.Fatalf("booking = %+v, want one blocked_dependency deferral naming the decision", as.state.Failed)
	}
}

// TestRunPipeline_BillingRejectionUnderAskDefers: the key is spent in the middle
// of a run. The stage is not re-dispatched without a decision.
//
// Serial: swaps package var reconcileExecGh.
func TestRunPipeline_BillingRejectionUnderAskDefers(t *testing.T) {
	stubReconcileGh(t, func(context.Context, ...string) ([]byte, error) { return []byte(`{"state":"OPEN"}`), nil })
	f := newAskFixture(t, gateScope(100, config.OnExhaustedAsk, "nightgauge/nightgauge"))
	runner := &keyedStageRunner{errorText: "API Error: 400 {\"type\":\"error\",\"error\":{\"type\":\"billing_error\"," +
		"\"message\":\"Your credit balance is too low to access the Anthropic API.\"}}"}
	root := t.TempDir()
	seedRefusalRepo(t, root, allRefusalStageSkills)
	t.Cleanup(func() { dropSkillSnapshot(root, 4248) }) // a held run keeps it, read-only
	s := newRefusalSchedulerWithAdapter(root, runner, adapters.NewClaudeAdapter())
	f.install(s)
	_, kind := s.runPipeline(context.Background(), types.BoardItem{Number: 4248, Repo: "nightgauge/nightgauge", ID: "item"})
	if kind != TerminalKindBlockedDependency {
		t.Errorf("terminal kind = %q, want %q", kind, TerminalKindBlockedDependency)
	}
	if n := len(runner.dispatched()); n != 1 {
		t.Errorf("dispatches = %d, want the rejected one only", n)
	}
	if card := f.oneCard(); card.Options[0].ID != providerkey.ChoiceUseSubscription {
		t.Errorf("card = %+v, want the key decision", card)
	}
}

// TestRunPipeline_HeldMidRunResumesAtItsStage: a run held at feature-dev pauses
// there, its queue item goes back to pending without its run ids, and once the
// card is answered the item is dequeued and the next run enters at feature-dev.
//
// Serial: swaps package var reconcileExecGh.
func TestRunPipeline_HeldMidRunResumesAtItsStage(t *testing.T) {
	stubReconcileGh(t, func(context.Context, ...string) ([]byte, error) { return []byte(`{"state":"OPEN"}`), nil })
	const repo, issue = "nightgauge/nightgauge", 4249
	sc := optIn(planAskScope(), "claude")
	sc.UseFor.Repos = []string{repo}
	f := newAskFixture(t, sc)
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	root := t.TempDir()
	seedRefusalRepo(t, root, allRefusalStageSkills)
	t.Cleanup(func() { dropSkillSnapshot(root, 4249) }) // a held run keeps it, read-only
	runner := &keyedStageRunner{}
	s := newRefusalSchedulerWithAdapter(root, runner, adapters.NewClaudeAdapter())
	f.install(s)
	s.trustGate = trust.NewGate(&fakeTrustForge{levels: map[string]trust.Level{"maintainer": trust.LevelWrite},
		signals: map[string]trust.Signals{repo + "#4249": {Author: "maintainer"}}}, nil)

	lc, _ := beginRunLifecycle(root, issue, "feat/4249")
	lc.stage(state.StageFeatureDev, "feat/4249")
	stateDir, err := layout.PipelineStateDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "planning-4249.json"), []byte(`{"issue_number":4249}`), 0o644); err != nil {
		t.Fatal(err)
	}
	stopped, stop := context.WithCancel(context.Background())
	stop()
	lc.finish(stopped, false, "")

	s.queue = []QueueItem{{Repo: repo, IssueNumber: issue, Status: "processing", Position: 1,
		RunID: "ended", RemoteRunID: "remote", RequestedModel: "opus", Visibility: state.VisibilityPrivate, OpenPRNumber: 7}}
	_, kind := s.runPipeline(context.Background(), types.BoardItem{Number: issue, Repo: repo, ID: "item"})
	if kind != TerminalKindBlockedDependency || len(runner.dispatched()) != 0 {
		t.Fatalf("kind = %q, dispatches = %d, want a hold before any", kind, len(runner.dispatched()))
	}
	m := readRunStateFile(t, root)
	if m["state"] != "paused" || m["resume_from_stage"] != "feature-dev" {
		t.Fatalf("held run-state = %v, want paused at feature-dev", m)
	}
	pending := s.QueuePendingItems()
	if len(pending) != 1 || pending[0].RunID != "" || pending[0].RemoteRunID != "" ||
		pending[0].RequestedModel != "opus" || pending[0].Visibility != state.VisibilityPrivate || pending[0].OpenPRNumber != 7 {
		t.Fatalf("pending = %+v, want the item back with its options and no run id", pending)
	}
	if got := s.DequeueIndependent(t.Context(), 1, nil); len(got) != 0 {
		t.Fatalf("dequeued %+v while held", got)
	}

	f.answer(providerkey.ChoiceUseKey)
	if got := s.DequeueIndependent(t.Context(), 1, nil); len(got) != 1 || got[0].IssueNumber != issue {
		t.Fatalf("after the answer dequeued %+v, want #%d", got, issue)
	}
	if lc, from := beginRunLifecycle(root, issue, ""); !lc.resumed || string(from) != string(state.StageFeatureDev) {
		t.Fatalf("resumed = %v from %q, want feature-dev", lc.resumed, from)
	}
}

// TestWaveSubagent_FundingHoldIsDeferred: an epic's sub-issue held for a
// funding decision counts as deferred, never as failed.
//
// Serial: swaps package var reconcileExecGh.
func TestWaveSubagent_FundingHoldIsDeferred(t *testing.T) {
	stubReconcileGh(t, func(context.Context, ...string) ([]byte, error) { return []byte(`{"state":"OPEN"}`), nil })
	const repo, issue = "nightgauge/nightgauge", 4251
	sc := optIn(planAskScope(), "claude")
	sc.UseFor.Repos = []string{repo}
	f := newAskFixture(t, sc)
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	root := t.TempDir()
	seedRefusalRepo(t, root, allRefusalStageSkills)
	t.Cleanup(func() { dropSkillSnapshot(root, issue) }) // a held run keeps it, read-only
	runner := &keyedStageRunner{}
	s := newRefusalSchedulerWithAdapter(root, runner, adapters.NewClaudeAdapter())
	f.install(s)
	s.trustGate = allWritersGate()

	si := teams.SubIssue{Number: issue, Repo: repo, Title: "held"}
	wo := newWaveOrchestrator(s, 4250, repo, 1, 0)
	wo.waves = []teams.WaveAssignment{{Issues: []teams.SubIssue{si}}}
	result := wo.runSubagent(context.Background(), si, types.BoardItem{Number: 4250, Repo: repo}, 0, 0)
	wo.recordResult(result)
	if !result.Deferred || result.Success || result.Error != "" || len(runner.dispatched()) != 0 {
		t.Fatalf("result = %+v, want a deferral that dispatched nothing", result)
	}
	summary := wo.buildSummary(time.Second)
	if summary.Deferred != 1 || summary.Failed != 0 {
		t.Fatalf("summary = %+v, want one deferred and none failed", summary)
	}
	wo.persistWaveStatus(summary)
	dir, err := layout.PipelineStateDir(root)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "wave-status-4250.json"))
	if err != nil {
		t.Fatal(err)
	}
	var status WaveStatus
	if err := json.Unmarshal(data, &status); err != nil {
		t.Fatal(err)
	}
	if len(status.Waves) != 1 || status.Waves[0].Status != "deferred" {
		t.Fatalf("waves = %+v, want deferred", status.Waves)
	}
}

// TestReleaseHeldQueueItem_YieldsToARequeue: an item queued again during the run
// takes the held one's place, so the issue is queued once.
func TestReleaseHeldQueueItem_YieldsToARequeue(t *testing.T) {
	t.Parallel()
	s := newDequeueExcludeFixture(t, nil)
	s.queue = []QueueItem{{Repo: "o/r", IssueNumber: 1, Status: "processing"}, {Repo: "o/r", IssueNumber: 1, Status: "pending", Title: "again"}}
	s.ReleaseHeldQueueItem("o/r", 1)
	if len(s.queue) != 1 || s.queue[0].Title != "again" {
		t.Fatalf("queue = %+v, want only the requeued item", s.queue)
	}
	s.ReleaseHeldQueueItem("o/r", 2)
	if len(s.queue) != 1 {
		t.Fatalf("an unknown issue changed the queue: %+v", s.queue)
	}
}

// TestSchedulerPickup_HoldsForFundingDecision covers the CLI's two pickup
// paths: PickNext passes over a held repository and RunQueue records its entry
// as blocked, not failed.
func TestSchedulerPickup_HoldsForFundingDecision(t *testing.T) {
	t.Parallel()
	srv := readyItemsServer(t)
	defer srv.Close()
	sc := planAskScope()
	sc.UseFor.Repos = []string{"o/r"}
	f := newAskFixture(t, sc)
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	client := gh.NewClientWithURL("test-token", srv.URL)
	s := &Scheduler{client: client, boardSvc: gh.NewBoardService(client, "o", 1), owner: "o",
		repoRunning: map[string]int{}, trustGate: allWritersGate(), execMgr: f.s.execMgr}
	f.install(s)
	f.acquire("o/r")

	if item, err := s.PickNext(context.Background()); err != nil || item != nil {
		t.Fatalf("PickNext while held = %+v, %v", item, err)
	}
	s.queue = []QueueItem{{Repo: "o/r", IssueNumber: 2, Status: "pending", Position: 1}}
	summary, err := s.RunQueue(context.Background())
	if err != nil || len(summary.Outcomes) != 1 || summary.Outcomes[0].Kind != QueueOutcomeBlocked ||
		!strings.Contains(summary.Outcomes[0].Detail, providerKeyHoldMarker) {
		t.Fatalf("RunQueue while held = %+v, %v", summary, err)
	}
	// An autonomous dispatch refused here frees its slot; one that ran is
	// booked by its completion callback.
	as := providerBillingScheduler(t)
	as.state.Running = []RunningItem{{Repo: "o/r", Number: 2}, {Repo: "o/r", Number: 3}}
	summary.Outcomes[0].Repo = "r"
	summary.Outcomes = append(summary.Outcomes, QueueOutcome{Repo: "r", IssueNumber: 3, Kind: QueueOutcomeBlocked, Ran: true})
	as.releaseUnstarted(summary)
	if len(as.state.Running) != 1 || as.state.Running[0].Number != 3 {
		t.Fatalf("running = %+v, want only the run that started", as.state.Running)
	}
	f.answer(providerkey.ChoiceUseKey)
	if item, err := s.PickNext(context.Background()); err != nil || item == nil {
		t.Fatalf("PickNext after the answer = %+v, %v", item, err)
	}
}

// TestProviderKeyHeld_NeedsAStageOnAKeyAdapter: a scoped repository whose
// stages all use other adapters needs no decision.
func TestProviderKeyHeld_NeedsAStageOnAKeyAdapter(t *testing.T) {
	t.Parallel()
	f := newAskFixture(t, planAskScope())
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	f.acquire("acme/app")
	optIn(f.sc, "claude-sdk") // every stage is predicted to run on claude
	if held, why := f.s.ProviderKeyHeld("acme/app"); held {
		t.Fatalf("held: %s", why)
	}

	// An item whose own run met the gate (a pinned adapter) stays held, or it
	// would be dispatched and held in a loop; its neighbour does not.
	s := f.s
	s.queue = []QueueItem{{Repo: "acme/app", IssueNumber: 1, Status: "processing"}, {Repo: "acme/app", IssueNumber: 2, Status: "pending"}}
	s.ReleaseHeldQueueItem("acme/app", 1)
	key := repoIssueKey("acme/app", 1)
	if held := s.providerKeyHeldItems(s.QueuePendingItems()); len(held) != 1 || held[key] == "" {
		t.Fatalf("held items = %v, want only #1", held)
	}
	if !s.knownProviderKeyHold(s.queue[0]) || s.knownProviderKeyHold(s.queue[1]) {
		t.Fatalf("known holds = %v", s.providerKeyHolds)
	}
	s.CheckProviderKeyHolds()
	if len(s.providerKeyHolds) != 1 {
		t.Fatal("the hold was forgotten, so the answer would not wake the queue")
	}
	f.answer(providerkey.ChoiceUseKey)
	s.CheckProviderKeyHolds()
	if held := s.providerKeyHeldItems(s.QueuePendingItems()); len(held) != 0 || len(s.providerKeyHolds) != 0 {
		t.Fatalf("after the answer: held = %v, known = %v", held, s.providerKeyHolds)
	}
}

// TestProviderKeyHeld_FollowsTheAdapterThatRuns: --adapter and a queue item's
// pin decide whether work needs the key, whatever config predicts.
func TestProviderKeyHeld_FollowsTheAdapterThatRuns(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, allowed, explicit, pin string
		held                         bool
	}{
		{"config default uses the key", "claude", "", "", true},
		{"--adapter leaves the key adapter", "claude", "codex", "", false},
		{"--adapter selects the key adapter", "claude-sdk", "claude-sdk", "", true},
		{"pin leaves the key adapter", "claude", "", "codex", false},
		{"pin selects the key adapter", "claude-sdk", "", "claude-sdk", true},
		{"pin outranks --adapter", "claude", "claude", "codex", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newAskFixture(t, planAskScope())
			f.limits = []providerkey.PlanLimit{gatePlanLimit}
			f.acquire("acme/app")
			s := f.s
			s.providerKeyHolds = nil // only this check's own answer is remembered
			f.sc.UseFor.Adapters = []string{c.allowed}
			s.adapterExplicit = c.explicit
			if c.pin == "" {
				if held, _ := s.ProviderKeyHeld("acme/app"); held != c.held {
					t.Fatalf("ProviderKeyHeld = %v, want %v", held, c.held)
				}
			}
			it := QueueItem{Repo: "acme/app", IssueNumber: 1, Status: "pending", RequestedAdapter: c.pin}
			if got := s.providerKeyHeldItems([]QueueItem{it})[repoIssueKey("acme/app", 1)] != ""; got != c.held {
				t.Fatalf("held item = %v, want %v", got, c.held)
			}
			if got := s.knownProviderKeyHold(it); got != c.held {
				t.Fatalf("known hold = %v, want %v", got, c.held)
			}
			it.RequestedAdapter = "gemini"
			if s.knownProviderKeyHold(it) {
				t.Fatal("the hold spread to an item pinned to another adapter")
			}
		})
	}
}

// TestProviderKeyChoice_UnreadableStoreHolds: with the answers unknown the
// repository stays held and the card stays open.
func TestProviderKeyChoice_UnreadableStoreHolds(t *testing.T) {
	t.Parallel()
	f := newAskFixture(t, planAskScope())
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	f.acquire("acme/app")
	if err := os.WriteFile(f.s.providerKey.ledger.Choices().Path(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if held, why := f.s.ProviderKeyHeld("acme/app"); !held || !strings.Contains(why, "could not be read") {
		t.Fatalf("held=%v why=%q", held, why)
	}
	if g, halt, _, _ := f.acquire("acme/app"); !halt || g.Granted() {
		t.Fatalf("the gate let the stage through: %+v", g)
	}
	f.s.CheckProviderKeyHolds()
	f.oneCard()
}

// TestProviderKeyChoice_UnansweredPlanCardEndsAtTheReset: nobody answered; the
// reset releases the hold, wakes the queue and retracts the card.
func TestProviderKeyChoice_UnansweredPlanCardEndsAtTheReset(t *testing.T) {
	t.Parallel()
	f := newAskFixture(t, planAskScope())
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	f.acquire("acme/app")
	f.oneCard()
	wakes := make(chan struct{}, 8)
	f.s.OnQueueChanged(func(QueueState) { wakes <- struct{}{} })
	f.now = gatePlanLimit.ResetsAt.Add(time.Second)
	f.s.CheckProviderKeyHolds()
	if cards := f.cards(); len(cards) != 0 {
		t.Fatalf("cards after the reset: %+v", cards)
	}
	<-wakes // no deadline: go test names a hang here
}

// TestAutonomous_AnsweredRepositoryDispatchesNextCycle: the hold remembered for
// one cycle ends with it.
func TestAutonomous_AnsweredRepositoryDispatchesNextCycle(t *testing.T) {
	t.Parallel()
	as := providerBillingScheduler(t)
	sc := planAskScope()
	sc.UseFor.Repos = []string{"acme/web"}
	f := newAskFixture(t, sc)
	f.store = as.attention
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	as.scheduler = NewScheduler(nil, SchedulerConfig{WorkspaceRoot: t.TempDir()})
	f.install(as.scheduler)
	f.acquire("acme/web")
	item := CandidateItem{Repo: "acme/web", Number: 10}
	if got := as.dispatchStopFor(item, 1); got != dispatchStopRepo {
		t.Fatalf("held repository: dispatchStop = %v", got)
	}
	f.answer(providerkey.ChoiceUseKey)
	as.checkKeyHoldsForCycle()
	if got := as.dispatchStopFor(item, 1); got != dispatchClear {
		t.Fatalf("answered repository: dispatchStop = %v", got)
	}
}

// TestProviderKeyChoice_CardEndsWithoutAnAnswerHere: the scope stops asking, or
// another workspace on the machine answers; the card closes either way.
func TestProviderKeyChoice_CardEndsWithoutAnAnswerHere(t *testing.T) {
	t.Parallel()
	for name, settle := range map[string]func(*askFixture){
		"the scope stops asking": func(f *askFixture) { f.sc.OnPlanExhausted = config.OnPlanExhaustedWait },
		"answered elsewhere": func(f *askFixture) {
			choices := f.s.providerKey.ledger.Choices()
			recs, err := choices.Records()
			if err != nil || len(recs) != 1 {
				f.t.Fatalf("records = %+v, %v", recs, err)
			}
			if err := choices.Answer(recs[0].Key(), providerkey.ChoiceUseKey, f.now); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newAskFixture(t, planAskScope())
			f.limits = []providerkey.PlanLimit{gatePlanLimit}
			f.acquire("acme/app")
			f.oneCard()
			settle(f)
			f.s.CheckProviderKeyHolds()
			if cards := f.cards(); len(cards) != 0 {
				t.Errorf("cards = %+v", cards)
			}
			if held, why := f.s.ProviderKeyHeld("acme/app"); held {
				t.Errorf("still held: %s", why)
			}
		})
	}
}

// newBareAskFixture is the scheduler of `nightgauge run`, `run --auto`,
// `queue run` and a headless trigger: no attention store is injected, and the
// board serves o/r#1 and o/r#2.
func newBareAskFixture(t *testing.T, sc *config.ProviderAPIKeyScope) (*askFixture, *keyedStageRunner) {
	t.Helper()
	srv := readyItemsServer(t)
	t.Cleanup(srv.Close)
	sc.UseFor.Repos = []string{"o/r"}
	root := t.TempDir()
	seedRefusalRepo(t, root, allRefusalStageSkills)
	for _, issue := range []int{1, 2} {
		t.Cleanup(func() { dropSkillSnapshot(root, issue) }) // a held run keeps it, read-only
	}
	runner := &keyedStageRunner{}
	s := newRefusalSchedulerWithAdapter(root, runner, adapters.NewClaudeAdapter())
	s.client = gh.NewClientWithURL("test-token", srv.URL)
	s.boardSvc, s.owner = gh.NewBoardService(s.client, "o", 1), "o"
	f := &askFixture{t: t, dir: t.TempDir(), store: newAttentionStore(root), sc: sc, now: gateTestNow, bare: true}
	f.install(s)
	if s.attention != nil {
		t.Fatal("the fixture injected a store")
	}
	return f, runner
}

// TestRunQueue_HoldRaisesOneAnswerableCardWithoutAutonomous: the run that meets
// the gate and the entry behind it are both held, on one card. The answer given
// through another process's store lets the next run have the key.
//
// Serial: swaps package var reconcileExecGh and redirects the standard logger.
func TestRunQueue_HoldRaisesOneAnswerableCardWithoutAutonomous(t *testing.T) {
	stubReconcileGh(t, func(context.Context, ...string) ([]byte, error) { return []byte(`{"state":"OPEN"}`), nil })
	logs := withCapturedLog(t)
	f, runner := newBareAskFixture(t, optIn(planAskScope(), "claude"))
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	f.s.queue = []QueueItem{{Repo: "o/r", IssueNumber: 1, Status: "pending", Position: 1},
		{Repo: "o/r", IssueNumber: 2, Status: "pending", Position: 2}}

	summary, err := f.s.RunQueue(context.Background())
	if err != nil || len(summary.Outcomes) != 2 {
		t.Fatalf("summary = %+v, %v; want two outcomes", summary, err)
	}
	for i, o := range summary.Outcomes {
		if o.Kind != QueueOutcomeBlocked || !strings.Contains(o.Detail, providerKeyHoldMarker) || o.Ran != (i == 0) {
			t.Errorf("outcome %d = %+v, want a hold met by the first run and by the second entry's check", i, o)
		}
	}
	if n := len(runner.dispatched()); n != 0 {
		t.Fatalf("a held run dispatched %d stage(s)", n)
	}
	card := f.oneCard()
	if want := "nightgauge attention resolve " + card.ID + " --option <use_key|wait>"; !strings.Contains(logs.String(), want) {
		t.Errorf("the log does not say how to answer (%q):\n%s", want, logs.String())
	}
	if strings.Contains(logs.String(), gateTestKey) {
		t.Error("the log carries the key")
	}
	// No other run-scoped producer was switched on.
	f.s.raiseAuthFailure("o/r", 1, "run", "expired token")
	f.s.raiseBudgetCeilingHit("o/r", 1, "run", 5, 10)
	if all, err := f.store.List(attention.ListFilter{IncludeTerminal: true}); err != nil || len(all) != 1 {
		t.Fatalf("cards = %+v, %v; want the funding card alone", all, err)
	}

	f.answer(providerkey.ChoiceUseKey)
	var last *state.RuntimeState
	f.s.OnPipelineComplete(func(_ string, _ int, rt *state.RuntimeState, _ bool) { last = rt })
	f.s.queue = []QueueItem{{Repo: "o/r", IssueNumber: 2, Status: "pending", Position: 1}}
	if _, err := f.s.RunQueue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := runner.dispatched(); len(got) == 0 || got[0]["ANTHROPIC_API_KEY"] != gateTestKey {
		t.Fatalf("after use_key the stage got %v", got)
	}
	recorded := false
	for _, a := range last.StageProviderAuth {
		recorded = recorded || a.Auth == "stored_key" && a.Reason == "operator_choice"
	}
	if !recorded {
		t.Fatalf("operator_choice not recorded: %+v", last.StageProviderAuth)
	}
}

// TestProviderKeyChoice_SpentKeyWithoutAutonomous: the spent-key card is raised
// and answered the same way.
func TestProviderKeyChoice_SpentKeyWithoutAutonomous(t *testing.T) {
	t.Parallel()
	f, _ := newBareAskFixture(t, gateScope(0.5, config.OnExhaustedAsk))
	for range 2 {
		if _, halt, _, _ := f.acquire("o/r"); !halt {
			t.Fatal("a spent key under ask did not hold")
		}
		f.oneCard()
	}
	// Answered through the scheduler's own store, as a daemon without the
	// autonomous scheduler does; the steer reaches the run's root.
	res, err := f.s.DecisionStore().Resolve(context.Background(), f.oneCard().ID, providerkey.ChoiceUseSubscription,
		"tester", "keep the change small", "", choiceExecutor{f.s})
	if err != nil || res.SteerErr != nil {
		t.Fatalf("resolve = %+v, %v", res, err)
	}
	steer, err := os.ReadFile(filepath.Join(layouttest.PipelineDir(t, f.s.workspaceRoot), "feedback-1.json"))
	if err != nil || !strings.Contains(string(steer), "keep the change small") {
		t.Fatalf("steer = %s, %v", steer, err)
	}
	if _, halt, _, rt := f.acquire("o/r"); halt || rt.StageProviderAuth["feature-dev"].Reason != "operator_choice" {
		t.Fatalf("after use_subscription: halt=%v rec=%+v", halt, rt.StageProviderAuth)
	}
}

// TestAutoPoll_SettlesTheCard: `run --auto` puts a missing card back while the
// repository is held, and retracts it after the reset even while the workspace
// throttle holds dispatch.
func TestAutoPoll_SettlesTheCard(t *testing.T) {
	t.Parallel()
	f, runner := newBareAskFixture(t, planAskScope())
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	f.acquire("o/r")
	f.oneCard()
	if _, err := f.store.AutoResolveUnobserved(producerProviderKeyChoice, nil); err != nil {
		t.Fatal(err)
	}
	if item, err := f.s.PickNext(context.Background()); err != nil || item != nil {
		t.Fatalf("PickNext while held = %+v, %v", item, err)
	}
	f.oneCard()

	throttle := NewDispatchThrottle()
	throttle.Set(&platform.WorkspaceThrottle{MaxConcurrent: 0}, true)
	f.s.SetDispatchThrottle(throttle)
	f.s.autoPoll(context.Background())
	f.oneCard() // still pending: not retracted
	f.now = gatePlanLimit.ResetsAt.Add(time.Second)
	f.s.autoPoll(context.Background())
	if cards := f.cards(); len(cards) != 0 {
		t.Fatalf("cards after the reset: %+v", cards)
	}
	if n := len(runner.dispatched()); n != 0 {
		t.Fatalf("a throttled poll dispatched %d stage(s)", n)
	}
}

// TestDecisionStore_InjectedStoreWins: the autonomous path keeps its one writer.
func TestDecisionStore_InjectedStoreWins(t *testing.T) {
	t.Parallel()
	f, _ := newBareAskFixture(t, planAskScope())
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	injected, workspace := newAttentionStore(layouttest.Repo(t)), f.store
	f.s.SetAttention(injected)
	f.acquire("o/r")
	if f.s.DecisionStore() != injected {
		t.Fatal("DecisionStore ignored the injected store")
	}
	if cards := f.cards(); len(cards) != 0 {
		t.Fatalf("a card went to %s: %+v", workspace.Dir(), cards)
	}
	f.store = injected
	f.oneCard()
	if (*Scheduler)(nil).DecisionStore() != nil || (&Scheduler{}).DecisionStore() != nil {
		t.Fatal("a scheduler without a workspace has a store")
	}
}

// TestProviderKeyChoice_NoStoreIsLogged: outside a git checkout no card can be
// raised. The stage is held all the same, and the log names the decision. A
// machine that asks nothing logs nothing.
//
// Serial: redirects the standard logger.
func TestProviderKeyChoice_NoStoreIsLogged(t *testing.T) {
	logs := withCapturedLog(t)
	f := &askFixture{t: t, dir: t.TempDir(), sc: planAskScope(), now: gateTestNow, bare: true,
		limits: []providerkey.PlanLimit{gatePlanLimit}}
	f.restart() // its workspace root is not a checkout
	if _, halt, _, _ := f.acquire("acme/app"); !halt {
		t.Fatal("not held")
	}
	recs, err := f.s.providerKey.ledger.Choices().Records()
	if err != nil || len(recs) != 1 {
		t.Fatalf("records = %+v, %v", recs, err)
	}
	if want := "the pending decision " + recs[0].Key() + " has no card"; !strings.Contains(logs.String(), want) {
		t.Fatalf("log lacks %q:\n%s", want, logs.String())
	}
	before := logs.String()
	f.sc.OnPlanExhausted = config.OnPlanExhaustedWait
	f.s.reconcileProviderKeyChoices()
	if after := logs.String(); after != before {
		t.Fatalf("a scope that asks nothing logged: %s", strings.TrimPrefix(after, before))
	}
}
