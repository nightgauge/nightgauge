package orchestrator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/depgraph"
	"github.com/nightgauge/nightgauge/internal/execution"
	"github.com/nightgauge/nightgauge/internal/keychain"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/providerkey"
	"github.com/nightgauge/nightgauge/internal/runstate"
	"github.com/nightgauge/nightgauge/internal/state"
)

func planScope(onPlan string, repos ...string) *config.ProviderAPIKeyScope {
	sc := gateScope(1000, config.OnExhaustedFallback, repos...)
	sc.Prefer, sc.OnPlanExhausted = config.PreferSubscription, onPlan
	return sc
}

// coverageFixture is an ask fixture with the plan out and every stage pinned to
// claude, so the host's adapter settings do not decide the result.
func coverageFixture(t *testing.T, sc *config.ProviderAPIKeyScope) *askFixture {
	t.Helper()
	f := newAskFixture(t, sc)
	f.limits = []providerkey.PlanLimit{gatePlanLimit}
	f.s.adapterExplicit = "claude"
	return f
}

func breakFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// uncover holds every way a covered repository stops being covered.
var uncover = map[string]func(*testing.T, *askFixture){
	"wait":                 func(_ *testing.T, f *askFixture) { f.sc.OnPlanExhausted = config.OnPlanExhaustedWait },
	"prefer key":           func(_ *testing.T, f *askFixture) { f.sc.Prefer = config.PreferKey },
	"out of scope":         func(_ *testing.T, f *askFixture) { f.sc.UseFor.Repos = []string{"acme/other"} },
	"toggle off":           func(_ *testing.T, f *askFixture) { f.sc.Enabled = false },
	"adapter not opted in": func(_ *testing.T, f *askFixture) { optIn(f.sc, "claude-sdk") },
	"no plan reading":      func(_ *testing.T, f *askFixture) { f.limits = nil },
	"expired": func(_ *testing.T, f *askFixture) {
		f.now = f.now.AddDate(0, 0, 30)
		f.limits[0].ResetsAt = f.now.Add(time.Hour)
	},
	"no stored key": func(_ *testing.T, f *askFixture) {
		f.s.providerKey.resolver.Keys = noKeys{}
	},
	"environment key": func(_ *testing.T, f *askFixture) {
		f.s.providerKey.resolver.Getenv = func(string) string { return "x" }
	},
	"exhausted": func(t *testing.T, f *askFixture) {
		if err := f.s.providerKey.ledger.MarkExhausted(keychain.Fingerprint(gateTestKey), "billing"); err != nil {
			t.Fatal(err)
		}
	},
	"cap reached": func(t *testing.T, f *askFixture) {
		if err := f.s.providerKey.ledger.Record(keychain.Fingerprint(gateTestKey), "run", "acme/web", "feature-dev", 1000); err != nil {
			t.Fatal(err)
		}
	},
	"less budget than one stage": func(t *testing.T, f *askFixture) {
		if err := f.s.providerKey.ledger.Record(keychain.Fingerprint(gateTestKey), "run", "acme/web", "feature-dev", 999.9999); err != nil {
			t.Fatal(err)
		}
	},
	"no workspace root": func(_ *testing.T, f *askFixture) {
		f.s.repoPathResolver = nil
		f.s.execMgr = execution.NewManager("", nil)
	},
	"cap reserved by running stages": func(_ *testing.T, f *askFixture) {
		f.s.providerKey.reserved = map[string]float64{"anthropic": 1000}
	},
	"unreadable ledger": func(t *testing.T, f *askFixture) { breakFile(t, filepath.Join(f.dir, "ledger.json")) },
	"no stage on the plan": func(_ *testing.T, f *askFixture) {
		f.s.adapterExplicit = "codex"
	},
}

type noKeys struct{}

func (noKeys) ResolveProviderKey(keychain.Provider) (keychain.Result, error) {
	return keychain.Result{Source: keychain.SourceNone}, nil
}

func TestPlanPauseCovered(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, breakIt := range uncover {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := coverageFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
			if !f.s.planPauseCovered(ctx, "acme/web") {
				t.Fatal("not covered under use_key")
			}
			if f.s.planPauseCovered(ctx, "acme/api") {
				t.Fatal("a repository outside the scope is covered")
			}
			breakIt(t, f)
			if f.s.planPauseCovered(ctx, "acme/web") {
				t.Fatal("still covered")
			}
		})
	}
}

func TestPreviewStage_ReturnsNoKey(t *testing.T) {
	t.Parallel()
	f := coverageFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
	if g := f.s.providerKey.previewStage("claude", "acme/web", 1); g.Auth != providerkey.AuthStoredKey || g.Env != nil {
		t.Fatalf("auth = %q, carries env = %v", g.Auth, g.Env != nil)
	}
}

// TestPlanPauseCovered_Ask: only a recorded "Use the stored key" covers. The
// check itself raises no card and records no funding decision.
func TestPlanPauseCovered_Ask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		choice string
		want   bool
	}{{"", false}, {providerkey.ChoiceWait, false}, {providerkey.ChoiceUseKey, true}} {
		f := coverageFixture(t, planScope(config.OnPlanExhaustedAsk, "acme/web"))
		if f.s.planPauseCovered(ctx, "acme/web") {
			t.Fatal("covered with no answer")
		}
		choices := f.s.providerKey.ledger.Choices()
		if recs, err := choices.Records(); err != nil || len(recs) != 0 || len(f.cards()) != 0 {
			t.Fatalf("the check opened a decision: %v %v", recs, err)
		}
		f.acquire("acme/web")
		if c.choice != "" {
			f.answer(c.choice)
		}
		if got := f.s.planPauseCovered(ctx, "acme/web"); got != c.want {
			t.Fatalf("choice %q: covered = %v, want %v", c.choice, got, c.want)
		}
		if n := len(f.s.providerKey.reserved); n != 0 {
			t.Fatalf("the check left %d reservations", n)
		}
		breakFile(t, choices.Path())
		if f.s.planPauseCovered(ctx, "acme/web") {
			t.Fatal("covered with an unreadable choices file")
		}
	}
}

// TestPlanPauseCovered_StageAdapters: a stage on another provider is ignored, a
// Claude stage the scope does not opt in blocks, and so does unreadable config.
//
// Serial: clears the host's adapter override.
func TestPlanPauseCovered_StageAdapters(t *testing.T) {
	clearAdapterEnv(t)
	root := layouttest.Repo(t)
	path := filepath.Join(root, ".nightgauge", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f := coverageFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
	f.s.adapterExplicit = ""
	f.s.repoPathResolver = func(string) string { return root }
	optIn(f.sc, "claude")
	for _, c := range []struct {
		name, yaml string
		want       bool
	}{
		{"all claude", "ui:\n  core:\n    adapter: claude\n", true},
		{"a codex stage beside claude", "ui:\n  core:\n    adapter: claude\npipeline:\n  stage_adapters:\n    feature-dev: codex\n", true},
		{"a claude stage not opted in", "ui:\n  core:\n    adapter: claude\npipeline:\n  stage_adapters:\n    feature-dev: claude-sdk\n", false},
		{"unreadable config", "ui: [\n", false},
	} {
		if err := os.WriteFile(path, []byte("owner: acme\n"+c.yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := f.s.planPauseCovered(context.Background(), "acme/web"); got != c.want {
			t.Errorf("%s: covered = %v, want %v", c.name, got, c.want)
		}
	}

	// claude is refused first; claude-sdk still waits for the operator.
	f.sc.OnPlanExhausted = config.OnPlanExhaustedAsk
	optIn(f.sc, "claude-sdk")
	yaml := "owner: acme\nui:\n  core:\n    adapter: claude\npipeline:\n  stage_adapters:\n    feature-dev: claude-sdk\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	if covered, ask := f.s.planPauseCheck(context.Background(), "acme/web"); covered || ask == nil {
		t.Errorf("mixed adapters: covered = %v, ask = %+v", covered, ask)
	}
}

// clearAdapterEnv keeps the host's adapter settings out of a test.
func clearAdapterEnv(t *testing.T) {
	t.Helper()
	t.Setenv("NIGHTGAUGE_ADAPTER", "")
	for _, stage := range state.AllPipelineStages {
		t.Setenv("NIGHTGAUGE_PIPELINE_STAGE_ADAPTER_"+strings.ToUpper(strings.ReplaceAll(string(stage), "-", "_")), "")
	}
	t.Setenv("NIGHTGAUGE_CONFIG_HOME", t.TempDir())
}

// Every plan-bound stage of a covered repository gets the stored key when it
// is acquired with its own adapter (#4427). The global adapter gets nothing.
//
// Serial: clears the host's adapter override.
func TestPlanPauseCovered_EachPlanStageIsGranted(t *testing.T) {
	clearAdapterEnv(t)
	root := layouttest.Repo(t)
	path := filepath.Join(root, ".nightgauge", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	yaml := "owner: acme\nui:\n  core:\n    adapter: codex\npipeline:\n  stage_adapters:\n    feature-dev: claude\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	f := coverageFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
	f.s.adapterExplicit = ""
	f.s.repoPathResolver = func(string) string { return root }
	optIn(f.sc, "claude")
	if !f.s.planPauseCovered(context.Background(), "acme/web") {
		t.Fatal("the repository is not covered")
	}
	cfg, err := config.LoadMerged(root)
	if err != nil {
		t.Fatal(err)
	}
	acquire := func(stage, adapter string) (bool, string) {
		grant, halt, reason := f.s.AcquireProviderKey(context.Background(), ProviderKeyStageRequest{
			Repo: "acme/web", Issue: 1, Stage: stage, Adapter: adapter, EstimateUSD: 1, WorkspaceRoot: root,
		}, &state.RuntimeState{})
		defer f.s.providerKey.Release(grant)
		if halt {
			t.Errorf("%s on %s halted: %s", stage, adapter, reason)
		}
		return grant.Granted(), reason
	}
	var planBound []string
	for _, stage := range state.AllPipelineStages {
		adapter, _ := keyGateAdapter(nil, string(stage), "", cfg, os.Getenv)
		if p, ok := providerkey.ProviderForAdapter(adapter); !ok || p != planPauseProvider {
			continue
		}
		planBound = append(planBound, string(stage))
		if granted, reason := acquire(string(stage), adapter); !granted || reason != string(providerkey.ReasonPlanExhausted) {
			t.Errorf("%s on %s: granted = %v, reason %q", stage, adapter, granted, reason)
		}
	}
	if !slices.Equal(planBound, []string{"feature-dev"}) {
		t.Errorf("plan-bound stages = %v, want feature-dev only", planBound)
	}
	if granted, _ := acquire("feature-dev", "codex"); granted {
		t.Error("a request naming the global codex adapter was granted the Claude key")
	}
}

type pauseFixture struct {
	*askFixture
	as         *AutonomousScheduler
	dispatched *[]string
	builds     int
}

// newPauseFixture is a fleet with acme/web #10 and #11 and acme/api #20 ready,
// a plan rejection in force, and a key whose scope is sc.
func newPauseFixture(t *testing.T, sc *config.ProviderAPIKeyScope) *pauseFixture {
	t.Helper()
	stubReconcileGhUnreachable(t)
	as, dispatched := newRepoHaltScheduler(t)
	as.state.LifetimeIssueFailures = map[string]int{}
	as.config.PerRepoMax = 5 // the default of 1 would hide a second dispatch
	f := &pauseFixture{askFixture: coverageFixture(t, sc), as: as, dispatched: dispatched}
	as.scheduler = f.s
	graph := buildTestGraph([]*depgraph.Node{
		{Repo: "acme/web", Number: 10, Title: "a", State: "OPEN", BoardStatus: "Ready", Priority: "P0", Size: "M", Weight: 3},
		{Repo: "acme/web", Number: 11, Title: "b", State: "OPEN", BoardStatus: "Ready", Priority: "P1", Size: "M", Weight: 3},
		{Repo: "acme/api", Number: 20, Title: "c", State: "OPEN", BoardStatus: "Ready", Priority: "P1", Size: "M", Weight: 3},
	}, nil)
	as.buildGraphFn = func(context.Context) (*depgraph.Graph, error) { f.builds++; return graph, nil }
	f.planReject()
	return f
}

func (f *pauseFixture) planReject() {
	f.as.mu.Lock()
	defer f.as.mu.Unlock()
	f.as.applyQuotaCooldownLocked("rate-limit-quota-exhausted", "acme/api#1", "", true)
}

func (f *pauseFixture) cycle() []string {
	*f.dispatched = nil
	f.as.runCycle(context.Background())
	f.as.drainBackground()
	return *f.dispatched
}

// TestPlanPause_CoveredRepositoryKeepsDispatching: only the covered repository
// dispatches, status names it, and clearing the pause frees the other.
//
// Serial: swaps package var reconcileExecGh (via newPauseFixture).
func TestPlanPause_CoveredRepositoryKeepsDispatching(t *testing.T) {
	f := newPauseFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
	f.as.config.RefinementEnabled = true
	f.as.refinementRunner = func(context.Context, string, string, int) error {
		t.Error("refined on the exhausted plan")
		return nil
	}
	keys := f.s.providerKey.resolver.Keys.(*gateFakeKeys)
	if got := f.cycle(); !slices.Equal(got, []string{"acme/web#10", "acme/web#11"}) {
		t.Fatalf("dispatched %v, want acme/web's issues only", got)
	}
	if keys.calls != 3 {
		t.Errorf("keychain reads = %d, want one for the cycle and one per start", keys.calls)
	}
	st := f.as.Status()
	if !slices.Equal(st.QuotaCooldownCoveredRepos, []string{"acme/web"}) || st.QuotaCooldownUntil == "" {
		t.Fatalf("status: covered = %v, until = %q", st.QuotaCooldownCoveredRepos, st.QuotaCooldownUntil)
	}
	if st.LastRejectionReasons["quota-cooldown"] != 0 {
		t.Error("a cycle that dispatched is reported as suppressed")
	}
	st.QuotaCooldownCoveredRepos[0] = "changed"
	if f.as.state.QuotaCooldownCoveredRepos[0] != "acme/web" {
		t.Error("Status aliases the covered list")
	}

	// The covered repository has nothing left, so the pause is what stops the rest.
	if got := f.cycle(); len(got) != 0 || f.as.Status().LastRejectionReasons["quota-cooldown"] == 0 {
		t.Errorf("dispatched %v, reasons %v", got, f.as.Status().LastRejectionReasons)
	}

	if cleared, _ := f.as.ClearQuotaCooldown(); !cleared {
		t.Fatal("nothing cleared")
	}
	if s := f.as.state; s.QuotaCooldownUntil+s.QuotaCooldownReason+s.PlanPauseUntil+s.FirmCooldownUntil != "" || s.QuotaCooldownCoveredRepos != nil {
		t.Errorf("the clear left cooldown fields: %+v", s)
	}
	f.as.config.RefinementEnabled = false // outside the pause refinement is wanted
	if got := f.cycle(); !slices.Equal(got, []string{"acme/api#20"}) {
		t.Errorf("after the clear dispatched %v", got)
	}
}

// TestPlanPause_LostCoverageStopsTheNextDispatch: the key stops covering the
// repository right after its first issue started, inside one cycle.
//
// Serial: swaps package var reconcileExecGh (via newPauseFixture).
func TestPlanPause_LostCoverageStopsTheNextDispatch(t *testing.T) {
	for name, breakIt := range uncover {
		t.Run(name, func(t *testing.T) {
			f := newPauseFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
			dispatch := f.as.onDispatch
			f.as.onDispatch = func(owner, repo string, n int, title string, pr int) {
				dispatch(owner, repo, n, title, pr)
				breakIt(t, f.askFixture)
			}
			if got := f.cycle(); !slices.Equal(got, []string{"acme/web#10"}) {
				t.Fatalf("dispatched %v, want only the issue before the key was lost", got)
			}
			if c := f.as.Status().QuotaCooldownCoveredRepos; len(c) != 0 {
				t.Errorf("status still names %v", c)
			}
		})
	}
}

func (f *pauseFixture) assertPaused(t *testing.T) {
	t.Helper()
	if got := f.cycle(); len(got) != 0 || f.builds != 0 {
		t.Fatalf("dispatched %v after %d graph builds, want today's early return", got, f.builds)
	}
	if n := f.as.Status().LastRejectionReasons["quota-cooldown"]; n != 1 {
		t.Errorf("quota-cooldown reasons = %d, want 1", n)
	}
}

// TestPlanPause_UncoveredFleetWaits: with nothing covered the cycle returns
// before the graph build, as it does without a key.
//
// Serial: swaps package var reconcileExecGh (via newPauseFixture).
func TestPlanPause_UncoveredFleetWaits(t *testing.T) {
	for name, breakIt := range uncover {
		t.Run(name, func(t *testing.T) {
			f := newPauseFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
			breakIt(t, f.askFixture)
			f.assertPaused(t)
		})
	}
	for _, choice := range []string{"", providerkey.ChoiceWait, "unreadable"} {
		t.Run("ask "+choice, func(t *testing.T) {
			f := newPauseFixture(t, planScope(config.OnPlanExhaustedAsk, "acme/web"))
			f.acquire("acme/web")
			switch choice {
			case "unreadable":
				f.answer(providerkey.ChoiceUseKey)
				breakFile(t, f.s.providerKey.ledger.Choices().Path())
			case providerkey.ChoiceWait:
				f.answer(choice)
			}
			f.assertPaused(t)
		})
	}
	t.Run("ask use_key", func(t *testing.T) {
		f := newPauseFixture(t, planScope(config.OnPlanExhaustedAsk, "acme/web"))
		f.acquire("acme/web")
		f.answer(providerkey.ChoiceUseKey)
		if got := f.cycle(); !slices.Equal(got, []string{"acme/web#10", "acme/web#11"}) {
			t.Fatalf("dispatched %v", got)
		}
	})
}

// TestPlanPause_OtherCausesAreNotLifted: every cause but a plan rejection stops
// a repository the key covers, alone and on top of a plan pause.
//
// Serial: swaps package var reconcileExecGh (via newPauseFixture).
func TestPlanPause_OtherCausesAreNotLifted(t *testing.T) {
	soon := func() string { return time.Now().Add(time.Hour).UTC().Format(time.RFC3339) }
	fail := func(kind string, offPlan bool) func(*AutonomousScheduler) {
		return func(as *AutonomousScheduler) {
			as.completeRun("acme/api", 99, runCompletion{TerminalKind: kind, FailureDetail: "x", QuotaOffPlan: offPlan})
			as.drainBackground()
		}
	}
	for name, cause := range map[string]func(*AutonomousScheduler){
		"github quota":           fail(TerminalKindGitHubQuotaLow, false),
		"network outage":         fail(TerminalKindGitHubNetworkOutage, false),
		"stream idle":            fail(TerminalKindStreamIdleTimeout, false),
		"rejection off the plan": fail(TerminalKindRateLimitQuotaExhausted, true),
		"malformed firm field":   func(as *AutonomousScheduler) { as.state.FirmCooldownUntil = "?" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPauseFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
			cause(f.as)
			f.assertPaused(t)

			if name == "malformed firm field" {
				return // describes a cooldown, starts none
			}
			f = newPauseFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
			f.as.ClearQuotaCooldown()
			cause(f.as)
			f.assertPaused(t)
		})
	}
	t.Run("state of an older binary", func(t *testing.T) {
		f := newPauseFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
		f.as.ClearQuotaCooldown()
		f.as.state.QuotaCooldownUntil = soon()
		f.assertPaused(t)
		f.planReject() // does not turn the unexplained cooldown into a plan pause
		f.assertPaused(t)
	})
	t.Run("status forgets the covered repositories", func(t *testing.T) {
		f := newPauseFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
		f.cycle()
		fail(TerminalKindGitHubQuotaLow, false)(f.as)
		f.cycle()
		if c := f.as.Status().QuotaCooldownCoveredRepos; len(c) != 0 {
			t.Fatalf("status names %v while nothing dispatches", c)
		}
	})
	t.Run("an elapsed cause", func(t *testing.T) {
		f := newPauseFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
		f.as.state.FirmCooldownUntil = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
		if got := f.cycle(); len(got) != 2 {
			t.Fatalf("dispatched %v: an elapsed cooldown still holds the plan pause", got)
		}
	})
	t.Run("a cause that arrives mid-cycle", func(t *testing.T) {
		f := newPauseFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
		dispatch := f.as.onDispatch
		f.as.onDispatch = func(owner, repo string, n int, title string, pr int) {
			dispatch(owner, repo, n, title, pr)
			fail(TerminalKindGitHubQuotaLow, false)(f.as)
		}
		if got := f.cycle(); !slices.Equal(got, []string{"acme/web#10"}) {
			t.Fatalf("dispatched %v", got)
		}
	})
	t.Run("a plan rejection is lifted", func(t *testing.T) {
		f := newPauseFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
		f.as.ClearQuotaCooldown()
		fail(TerminalKindRateLimitQuotaExhausted, false)(f.as)
		if got := f.cycle(); len(got) != 2 {
			t.Fatalf("dispatched %v", got)
		}
	})
	t.Run("repository halt", func(t *testing.T) {
		f := newPauseFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
		f.as.PauseRepo("acme/web", "unusable key", haltTagProviderKey, 1, "feature-dev")
		if got := f.cycle(); len(got) != 0 {
			t.Fatalf("dispatched %v into a halted repository", got)
		}
	})
	t.Run("fleet pause", func(t *testing.T) {
		f := newPauseFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
		f.as.Pause("operator", "user")
		if got := f.cycle(); len(got) != 0 || f.as.Status().Status != "paused" {
			t.Fatalf("dispatched %v into a paused fleet", got)
		}
	})
}

// completeRejectedRun completes a run the plan rejected, which starts the pause, and
// waits for the work it spawned. No stage is in flight and no cycle runs.
func (f *pauseFixture) completeRejectedRun() {
	f.as.completeRun("acme/api", 99, runCompletion{TerminalKind: TerminalKindRateLimitQuotaExhausted})
	f.as.waitBackground()
}

// newPauseStartFixture is newPauseFixture before any plan rejection.
func newPauseStartFixture(t *testing.T, sc *config.ProviderAPIKeyScope) *pauseFixture {
	t.Helper()
	f := newPauseFixture(t, sc)
	f.as.ClearQuotaCooldown()
	return f
}

// TestPlanPauseStart_AsksWithNoStageInFlight: the rejection that starts the
// pause raises the card, and its answer lifts the pause where the key covers.
//
// Serial: swaps package var reconcileExecGh (via newPauseFixture).
func TestPlanPauseStart_AsksWithNoStageInFlight(t *testing.T) {
	f := newPauseStartFixture(t, planScope(config.OnPlanExhaustedAsk, "acme/web"))
	f.completeRejectedRun()
	card := f.oneCard()
	if len(*f.dispatched) != 0 {
		t.Fatalf("dispatched %v", *f.dispatched)
	}
	if want := "paused on the anthropic plan in: acme/api, acme/web."; !strings.Contains(card.Body, want) {
		t.Errorf("card body lacks %q:\n%s", want, card.Body)
	}
	if card.Context.Repo != "acme/web" {
		t.Errorf("card repo = %q, want the asking repository", card.Context.Repo)
	}
	asks := f.s.planPauseSurvey(context.Background(), []string{"acme/web"}).asks
	recs, err := f.s.providerKey.ledger.Choices().Records()
	if err != nil || len(recs) != 1 || len(asks) != 1 || recs[0].EstimateUSD <= 0 || recs[0].EstimateUSD != asks[0].estimateUSD {
		t.Errorf("records = %+v (%v), want one with the estimate of %+v", recs, err, asks)
	}
	if n := len(f.s.providerKey.reserved); n != 0 {
		t.Errorf("asking left %d reservations", n)
	}
	if _, halt, _, _ := f.acquire("acme/web"); !halt {
		t.Error("a stage is not held while the card is open")
	}
	f.answer(providerkey.ChoiceUseKey)
	if got := f.cycle(); !slices.Equal(got, []string{"acme/web#10", "acme/web#11"}) {
		t.Errorf("after the answer dispatched %v", got)
	}
}

// TestPlanPauseStart_AsksNobody: a repository the key covers, or that is not in
// ask mode for the plan, raises no card at the start or from the next cycle.
//
// Serial: swaps package var reconcileExecGh (via newPauseFixture).
func TestPlanPauseStart_AsksNobody(t *testing.T) {
	ask := func() *config.ProviderAPIKeyScope { return planScope(config.OnPlanExhaustedAsk, "acme/web") }
	spentKey := planScope(config.OnPlanExhaustedUseKey, "acme/web")
	spentKey.OnExhausted = config.OnExhaustedAsk
	for name, c := range map[string]struct {
		sc    *config.ProviderAPIKeyScope
		setup func(*testing.T, *askFixture)
	}{
		"wait":              {planScope(config.OnPlanExhaustedWait, "acme/web"), nil},
		"use_key, covered":  {planScope(config.OnPlanExhaustedUseKey, "acme/web"), nil},
		"prefer key":        {ask(), uncover["prefer key"]},
		"out of scope":      {ask(), uncover["out of scope"]},
		"toggle off":        {ask(), uncover["toggle off"]},
		"no stored key":     {ask(), uncover["no stored key"]},
		"a spent key's ask": {spentKey, uncover["exhausted"]},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPauseStartFixture(t, c.sc)
			if c.setup != nil {
				c.setup(t, f.askFixture)
			}
			f.completeRejectedRun()
			f.cycle()
			if cards := f.cards(); len(cards) != 0 {
				t.Fatalf("raised %+v", cards)
			}
		})
	}
}

// TestPlanPauseStart_NotLiftable: a rejection asks nobody when an answer could
// not lift the pause.
//
// Serial: swaps package var reconcileExecGh (via newPauseFixture).
func TestPlanPauseStart_NotLiftable(t *testing.T) {
	for name, setup := range map[string]func(*AutonomousScheduler){
		"firm cooldown": func(as *AutonomousScheduler) {
			as.mu.Lock()
			defer as.mu.Unlock()
			as.applyGitHubQuotaCooldownLocked(time.Now().Add(time.Hour), "test")
		},
		"cloud runs": func(as *AutonomousScheduler) {
			as.SetDispatcher(NewCloudDispatcher("http://127.0.0.1:0", "acct", ""))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPauseStartFixture(t, planScope(config.OnPlanExhaustedAsk, "acme/web"))
			setup(f.as)
			f.completeRejectedRun()
			if cards := f.cards(); len(cards) != 0 {
				t.Fatalf("raised %+v", cards)
			}
		})
	}
}

// TestPlanPauseStart_RemembersEveryHold: each asking repository is held until
// the answer releases it.
//
// Serial: swaps package var reconcileExecGh (via newPauseFixture).
func TestPlanPauseStart_RemembersEveryHold(t *testing.T) {
	f := newPauseStartFixture(t, planScope(config.OnPlanExhaustedAsk, "acme/web", "acme/api"))
	held := func(want bool) {
		t.Helper()
		for _, repo := range []string{"acme/web", "acme/api"} {
			if got := f.s.knownProviderKeyHold(QueueItem{Repo: repo}); got != want {
				t.Errorf("%s held = %v, want %v", repo, got, want)
			}
		}
	}
	f.completeRejectedRun()
	held(true)
	f.answer(providerkey.ChoiceUseKey)
	f.s.CheckProviderKeyHolds()
	held(false)
}

// TestRaisePlanPauseChoice_StaleSurvey: a decision that was answered, or became
// unreadable, after the survey raises no card.
func TestRaisePlanPauseChoice_StaleSurvey(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*testing.T, *askFixture){
		"answered":   func(_ *testing.T, f *askFixture) { f.acquire("acme/web"); f.answer(providerkey.ChoiceWait) },
		"unreadable": func(t *testing.T, f *askFixture) { breakFile(t, f.s.providerKey.ledger.Choices().Path()) },
	} {
		f := coverageFixture(t, planScope(config.OnPlanExhaustedAsk, "acme/web", "acme/api"))
		view := f.s.planPauseSurvey(context.Background(), []string{"acme/web", "acme/api"})
		if len(view.asks) != 2 {
			t.Fatalf("%s: asks = %+v", name, view.asks)
		}
		change(t, f)
		f.s.raisePlanPauseChoice(view)
		if cards := f.cards(); len(cards) != 0 || f.s.knownProviderKeyHold(QueueItem{Repo: "acme/api"}) {
			t.Errorf("%s: a stale survey raised %+v or a hold", name, cards)
		}
	}
}

// TestPlanPauseStart_OneCardPerEpisode: neither a second rejection, a cycle nor
// a stage adds a card, whichever path opened it, and an answer ends the asking.
//
// Serial: swaps package var reconcileExecGh (via newPauseFixture).
func TestPlanPauseStart_OneCardPerEpisode(t *testing.T) {
	paths := []struct {
		name string
		ask  func(*pauseFixture)
	}{
		{"rejection", (*pauseFixture).completeRejectedRun},
		{"cycle", func(f *pauseFixture) { f.cycle() }},
		{"stage", func(f *pauseFixture) { f.acquire("acme/web") }},
	}
	for _, first := range paths {
		t.Run(first.name+" first", func(t *testing.T) {
			// The pause is already in force, so a cycle can ask first.
			f := newPauseFixture(t, planScope(config.OnPlanExhaustedAsk, "acme/web", "acme/api"))
			first.ask(f)
			id := f.oneCard().ID
			for _, again := range paths {
				again.ask(f)
				if got := f.oneCard().ID; got != id {
					t.Fatalf("%s replaced the card", again.name)
				}
			}
			f.answer(providerkey.ChoiceWait)
			for _, again := range paths {
				again.ask(f)
				if cards := f.cards(); len(cards) != 0 {
					t.Fatalf("%s asked again after the answer: %+v", again.name, cards)
				}
			}
		})
	}
}

// TestPlanPause_CycleAsksWhatTheStartMissed: a plan reading that arrives after
// the rejection is asked about by the next cycle, but not while another cause
// also holds dispatch: no answer would lift that.
//
// Serial: swaps package var reconcileExecGh (via newPauseFixture).
func TestPlanPause_CycleAsksWhatTheStartMissed(t *testing.T) {
	f := newPauseStartFixture(t, planScope(config.OnPlanExhaustedAsk, "acme/web"))
	limits := f.limits
	f.limits = nil
	f.completeRejectedRun()
	f.cycle()
	if cards := f.cards(); len(cards) != 0 {
		t.Fatalf("asked with no plan reading: %+v", cards)
	}
	f.limits = limits
	f.as.mu.Lock()
	f.as.applyGitHubQuotaCooldownLocked(time.Now().Add(time.Hour), "test")
	f.as.mu.Unlock()
	f.cycle()
	if cards := f.cards(); len(cards) != 0 {
		t.Fatalf("asked under a firm cooldown: %+v", cards)
	}
	f.as.mu.Lock()
	f.as.state.FirmCooldownUntil = ""
	f.as.mu.Unlock()
	f.cycle()
	f.oneCard()
}

// blockedKeys is a keychain that does not answer until released.
type blockedKeys struct {
	gateFakeKeys
	reading, release chan struct{}
}

func (k *blockedKeys) ResolveProviderKey(p keychain.Provider) (keychain.Result, error) {
	select {
	case k.reading <- struct{}{}:
	default:
	}
	<-k.release
	return k.gateFakeKeys.ResolveProviderKey(p)
}

// TestPlanPauseStart_DoesNotHoldTheLock: a keychain that blocks does not block
// the completion or a status read.
//
// Serial: swaps package var reconcileExecGh (via newPauseFixture).
func TestPlanPauseStart_DoesNotHoldTheLock(t *testing.T) {
	f := newPauseStartFixture(t, planScope(config.OnPlanExhaustedAsk, "acme/web"))
	keys := &blockedKeys{reading: make(chan struct{}, 1), release: make(chan struct{})}
	f.s.providerKey.resolver.Keys = keys
	defer func() {
		close(keys.release)
		f.as.waitBackground()
		f.oneCard()
	}()
	within := func(what string, fn func()) {
		t.Helper()
		done := make(chan struct{})
		go func() { defer close(done); fn() }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s did not happen", what)
		}
	}
	within("the completion", func() {
		f.as.completeRun("acme/api", 99, runCompletion{TerminalKind: TerminalKindRateLimitQuotaExhausted})
	})
	within("the keychain read", func() { <-keys.reading })
	within("a status read during the keychain read", func() { f.as.Status() })
}

// TestBuildProviderKeyChoice_NamesPausedRepos: only a pause adds the sentence.
func TestBuildProviderKeyChoice_NamesPausedRepos(t *testing.T) {
	t.Parallel()
	g := providerkey.Grant{Decision: providerkey.Decision{Episode: &providerkey.Episode{
		Kind: providerkey.EpisodePlan, Provider: "anthropic", Bucket: "five_hour", ResetsAt: gatePlanLimit.ResetsAt}}}
	build := func(paused []string) string {
		return BuildProviderKeyChoice(g, []string{"acme/web"}, paused, attention.Context{Repo: "acme/web"}).Body
	}
	if body := build([]string{"acme/api"}); !strings.Contains(body, "paused on the anthropic plan in: acme/api.") {
		t.Errorf("body = %s", body)
	}
	if body := build(nil); strings.Contains(body, "paused") {
		t.Errorf("a stage's card mentions a pause: %s", body)
	}
}

// TestPlanPause_CoveredRepositoryIsHaltedByItsOwnFailure: a slot-failure halt is
// declined during a cooldown only where dispatch is stopped anyway.
//
// Serial: swaps package var reconcileExecGh (via newPauseFixture).
func TestPlanPause_CoveredRepositoryIsHaltedByItsOwnFailure(t *testing.T) {
	f := newPauseFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
	halt := func(repo string, issue int, kind string) bool {
		f.as.mu.Lock()
		f.as.recordFailureLocked(repo, issue, "t", time.Now().UTC().Format(time.RFC3339), "x", kind)
		f.as.mu.Unlock()
		return f.as.PauseRepo(repo, "failed", haltTagSlotFailure, issue, "feature-dev")
	}
	f.cycle()
	if halt("acme/api", 1, TerminalKindStallKill) {
		t.Error("an uncovered repository was halted during the pause")
	}
	if halt("acme/web", 2, TerminalKindRateLimitQuotaExhausted) || halt("acme/web", 3, TerminalKindStreamIdleTimeout) {
		t.Error("an upstream limit halted the covered repository")
	}
	if !halt("acme/web", 4, TerminalKindStallKill) {
		t.Error("a genuine failure did not halt the covered repository")
	}
	f.as.ResumeRepo("acme/web")
	f.as.mu.Lock()
	f.as.applyGitHubQuotaCooldownLocked(time.Now().Add(time.Hour), "test")
	f.as.mu.Unlock()
	if halt("acme/web", 5, TerminalKindStallKill) {
		t.Error("halted although another cause already stops its dispatch")
	}
}

// TestPlanPause_EveryCoveredRepositoryDispatches: status lists them in order.
//
// Serial: swaps package var reconcileExecGh (via newPauseFixture).
func TestPlanPause_EveryCoveredRepositoryDispatches(t *testing.T) {
	f := newPauseFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web", "acme/api"))
	if got := f.cycle(); len(got) != 3 {
		t.Fatalf("dispatched %v, want all three issues", got)
	}
	if c := f.as.Status().QuotaCooldownCoveredRepos; !slices.Equal(c, []string{"acme/api", "acme/web"}) {
		t.Errorf("covered = %v", c)
	}
}

// TestPlanPause_CloudRunsAreNotCovered: cloud runs never get this machine's
// stored key, so it lifts the pause only for local ones.
//
// Serial: swaps package var reconcileExecGh (via newPauseFixture).
func TestPlanPause_CloudRunsAreNotCovered(t *testing.T) {
	f := newPauseFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
	f.as.SetDispatcher(NewLocalDispatcher(f.as.onDispatch, nil))
	if got := f.cycle(); !slices.Equal(got, []string{"acme/web#10", "acme/web#11"}) {
		t.Fatalf("local dispatcher dispatched %v", got)
	}

	f = newPauseFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
	f.as.SetDispatcher(NewCloudDispatcher("http://127.0.0.1:0", "acct", ""))
	f.assertPaused(t)
	if c := f.as.Status().QuotaCooldownCoveredRepos; len(c) != 0 {
		t.Errorf("status names %v", c)
	}
}

// TestPlanPause_RaisedDuringRefinementStopsThatDispatch: the plan is rejected
// while a candidate is refined, in a cycle that began with no pause.
//
// Serial: swaps package var reconcileExecGh (via newPauseFixture).
func TestPlanPause_RaisedDuringRefinementStopsThatDispatch(t *testing.T) {
	f := newPauseFixture(t, planScope(config.OnPlanExhaustedUseKey, "acme/web"))
	f.as.ClearQuotaCooldown()
	f.as.config.RefinementEnabled = true
	f.as.markRefinedFn = func(context.Context, string, string, int) error { return nil }
	f.as.refinementRunner = func(context.Context, string, string, int) error { f.planReject(); return nil }
	if got := f.cycle(); len(got) != 0 || f.as.Status().QuotaCooldownUntil == "" {
		t.Fatalf("dispatched %v into a pause raised during refinement", got)
	}
}

// TestCooldownCausesNeverShorten: a sooner deadline of the same cause leaves the
// recorded one alone.
func TestCooldownCausesNeverShorten(t *testing.T) {
	t.Parallel()
	as := &AutonomousScheduler{state: &AutonomousState{}}
	now := time.Now()
	for _, plan := range []bool{true, false} {
		as.extendCooldownLocked(now.Add(3*time.Hour), plan)
		as.extendCooldownLocked(now.Add(time.Hour), plan)
	}
	want := now.Add(3 * time.Hour).UTC().Format(time.RFC3339)
	if as.state.PlanPauseUntil != want || as.state.FirmCooldownUntil != want {
		t.Errorf("plan = %s, firm = %s, want %s", as.state.PlanPauseUntil, as.state.FirmCooldownUntil, want)
	}
}

func TestQuotaOffPlan(t *testing.T) {
	t.Parallel()
	run := func(adapter string, auth providerkey.Auth) *state.RuntimeState {
		rs := state.NewRuntimeState("acme/web", 10, "", "")
		rs.BeginStage(state.StageFeatureDev)
		if adapter != "" {
			rs.RecordStageAdapter(state.StageFeatureDev, adapter)
		}
		if auth != "" {
			rs.RecordProviderAuth(state.StageFeatureDev, string(auth), "fp", "", "anthropic", nil)
		}
		return rs
	}
	for name, c := range map[string]struct {
		rs   *state.RuntimeState
		want bool
	}{
		"no run record":  {nil, true},
		"no adapter":     {run("", ""), true},
		"default login":  {run("claude", ""), false},
		"claude login":   {run("claude", providerkey.AuthFallbackSubscription), false},
		"stored key":     {run("claude", providerkey.AuthStoredKey), true},
		"environment":    {run("claude", providerkey.AuthEnv), true},
		"another vendor": {run("codex", ""), true},
	} {
		if got := quotaOffPlan(c.rs); got != c.want {
			t.Errorf("%s: off plan = %v, want %v", name, got, c.want)
		}
	}
}

// TestCompletion_QuotaCauseReadsTheRunRecord: both completion paths tell a plan
// rejection from the stored key's own. The extension's names no funding source,
// so it is read from the persisted run.
func TestCompletion_QuotaCauseReadsTheRunRecord(t *testing.T) {
	t.Parallel()
	for auth, wantPlan := range map[providerkey.Auth]bool{"": true, providerkey.AuthStoredKey: false} {
		as := providerBillingScheduler(t)
		as.workspaceRoot = layouttest.Repo(t)
		dir, err := layout.PipelineStateDir(as.workspaceRoot)
		if err != nil {
			t.Fatal(err)
		}
		runID, err := runstate.NewRunID()
		if err != nil {
			t.Fatal(err)
		}
		rs := state.NewRuntimeState("acme/web", 10, "", runID)
		rs.BeginStage(state.StageFeatureDev)
		rs.RecordStageAdapter(state.StageFeatureDev, "claude")
		if auth != "" {
			rs.RecordProviderAuth(state.StageFeatureDev, string(auth), "fp", "", "anthropic", nil)
		}
		if err := errors.Join(os.MkdirAll(dir, 0o755), rs.Persist(dir)); err != nil {
			t.Fatal(err)
		}
		as.scheduler = NewScheduler(nil, SchedulerConfig{WorkspaceRoot: as.workspaceRoot})
		rs.SetStageError(state.StageFeatureDev, "[rate-limit-quota-exhausted] five_hour rejected")
		for entry, complete := range map[string]func(){
			"extension": func() { as.NotifyComplete("acme/web", 10, false, false, TerminalKindRateLimitQuotaExhausted, "x") },
			"scheduler": func() { as.onRunPipelineComplete("acme/web", 10, rs, false) },
		} {
			as.ClearQuotaCooldown()
			complete()
			as.drainBackground()
			as.mu.Lock()
			plan, firm := as.state.PlanPauseUntil != "", as.state.FirmCooldownUntil != ""
			as.mu.Unlock()
			if plan != wantPlan || firm == wantPlan {
				t.Errorf("%s, auth %q: plan = %v, firm = %v", entry, auth, plan, firm)
			}
		}
	}
}

// alwaysCapped rejects every attempt of its cap stage, so no tier descent saves
// the run.
type alwaysCapped struct{ *pinRecordingRunner }

func (r alwaysCapped) RunStage(ctx context.Context, p StageRunParams) (*StageRunResult, error) {
	r.mu.Lock()
	r.capped = false
	r.mu.Unlock()
	return r.pinRecordingRunner.RunStage(ctx, p)
}

// TestSchedulerRun_QuotaRejectionNamesItsPlan: a run the scheduler executes books
// a rejection by the adapter the stage ran on, which no provider hop recorded.
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGhUnreachable).
func TestSchedulerRun_QuotaRejectionNamesItsPlan(t *testing.T) {
	for adapter, wantOff := range map[string]bool{"codex": true, "claude": false} {
		t.Run(adapter, func(t *testing.T) {
			stubReconcileGhUnreachable(t)
			runner := &pinRecordingRunner{capStage: state.StageFeaturePlanning}
			s, item := newPinScheduler(t, gitWorkspace(t), alwaysCapped{runner}, adapter, "")
			s.SetCapAdapterUsable(neverUsable)
			s.runPipeline(context.Background(), item)
			rt := runner.runtime
			if rt == nil || rt.Snapshot().Stage != state.StageFeaturePlanning {
				t.Fatal("the run did not end at the capped stage")
			}
			if a := rt.StageAdapter(state.StageFeaturePlanning); a != "" {
				t.Fatalf("adapter %q was recorded, so the test proves nothing", a)
			}
			if got := quotaOffPlan(rt); got != wantOff {
				t.Errorf("off plan = %v, want %v", got, wantOff)
			}
		})
	}
}
