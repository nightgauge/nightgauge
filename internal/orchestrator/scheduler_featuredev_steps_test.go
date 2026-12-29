package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/execution"
	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/orchestrator/gates"
	"github.com/nightgauge/nightgauge/internal/platform"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"

	"github.com/nightgauge/nightgauge/internal/layout"
)

// steppedPipelineRunner plays every stage of a run whose feature-dev is split
// into sub-sessions: planning writes a three-task plan, each feature-dev
// session writes one file and checks its task, and feature-validate fails so
// the run ends with feature-dev's record in place.
type steppedPipelineRunner struct {
	mu       sync.Mutex
	root     string
	devCalls int
}

func (r *steppedPipelineRunner) HonoursPrompt() bool { return true }

func (r *steppedPipelineRunner) RunStage(_ context.Context, p StageRunParams) (*StageRunResult, error) {
	// Work where the stage runs: the run's worktree once it is provisioned
	// (#2170 provisions it before the first stage), else the root.
	root := r.root
	if p.Runtime != nil && p.Runtime.WorktreeDir != "" {
		root = p.Runtime.WorktreeDir
	}
	// feature-planning writes the plan into the clone's plans directory, as
	// `nightgauge layout write plans` does, and names it by absolute path.
	plans, err := layout.PlansDir(root)
	if err != nil {
		return nil, err
	}
	plan := filepath.Join(plans, fmt.Sprintf("%d-plan.md", p.IssueNumber))
	switch p.Stage {
	case state.StageFeatureDev:
		r.mu.Lock()
		r.devCalls++
		k := r.devCalls
		r.mu.Unlock()
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("step%d.go", k)), []byte("package x\n"), 0o644); err != nil {
			return nil, err
		}
		body, _ := os.ReadFile(plan)
		_ = os.WriteFile(plan, []byte(strings.Replace(string(body), "- [ ]", "- [x]", 1)), 0o644)
		return &StageRunResult{InputTokens: 1000 * k, OutputTokens: 100 * k, CacheReadTokens: 10 * k}, nil
	case state.StageFeatureValidate:
		return &StageRunResult{ExitCode: 1, ErrorText: "validation failed (fixture)"}, nil
	}
	payload := map[string]any{
		"schema_version": "1.0",
		"issue_number":   p.IssueNumber,
		"ok":             true,
	}
	if p.Stage == state.StageFeaturePlanning {
		_ = os.MkdirAll(plans, 0o755)
		_ = os.WriteFile(plan, []byte("# Plan\n- [ ] First\n- [ ] Second\n- [ ] Third\n"), 0o644)
		payload["plan_file"] = plan
	}
	if p.OutputFile != "" {
		_ = os.MkdirAll(filepath.Dir(p.OutputFile), 0o755)
		data, _ := json.Marshal(payload)
		_ = os.WriteFile(p.OutputFile, data, 0o644)
	}
	return &StageRunResult{}, nil
}

var subSessionPhaseRE = regexp.MustCompile(`^sub-session-(\d+) \(in=(\d+) out=(\d+) cache_read=(\d+)\)$`)

// AC6: the durable run record carries one phase entry per sub-session, with a
// duration and its tokens, attributed to feature-dev, and the tokens sum to
// the stage's own total. The feature-dev gate runs once, after the last step.
//
// Serial: swaps package var resolveFeatureDevStepPolicy.
func TestScheduler_FeatureDevSubSessions_RecordedAsPhases(t *testing.T) {
	stubReconcileGhUnreachable(t)
	orig := resolveFeatureDevStepPolicy
	resolveFeatureDevStepPolicy = func(int) featureDevStepPolicy {
		return featureDevStepPolicy{Enabled: true, HardCap: featureDevSubSessionHardCap}
	}
	t.Cleanup(func() { resolveFeatureDevStepPolicy = orig })

	root := gitWorkspace(t)
	for _, dir := range []string{
		"nightgauge-issue-pickup", "nightgauge-feature-planning", "nightgauge-feature-dev",
		"nightgauge-feature-validate", "nightgauge-pr-create", "nightgauge-pr-merge",
	} {
		writeSkillFile(t, root, dir)
	}
	gitIn(t, root, "add", ".")
	gitIn(t, root, "commit", "-m", "fixture")

	runner := &steppedPipelineRunner{root: root}
	s := &Scheduler{
		trustGate:      allWritersGate(),
		repoRunning:    make(map[string]int),
		mergeLocks:     make(map[string]*sync.Mutex),
		retryEngine:    NewRetryEngine(RetryConfig{MaxBacktracks: 0, MaxEscalationsPerStage: 0}),
		budgetEngine:   NewBudgetEnforcer(DefaultBudgetConfig()),
		ralphEngine:    NewRalphLoopController(DefaultRalphConfig()),
		issueSvc:       newMockIssueSvc(),
		execMgr:        execution.NewManager(root, nil),
		stageRunner:    runner,
		budgetRetries:  make(map[string]int),
		workspaceRoot:  root,
		prCreateRunner: alwaysPuntPRCreateRunner{},
	}
	s.WithStageGates(map[state.PipelineStage]gates.StageGate{
		state.StageFeatureDev: gates.FeatureDevGate{},
	})

	item := types.BoardItem{Number: 1651, Repo: "nightgauge/test", ID: "item-1651"}
	s.runPipeline(context.Background(), item)

	if runner.devCalls != 3 {
		t.Fatalf("feature-dev sessions = %d, want 3", runner.devCalls)
	}
	var rec *state.V2RunRecord
	records := readDailyJSONLRecords(t, root)
	for i := range records {
		if records[i].IssueNumber == item.Number {
			rec = &records[i]
		}
	}
	if rec == nil {
		t.Fatalf("no run record for #%d", item.Number)
	}
	detail, ok := rec.Stages[string(state.StageFeatureDev)]
	if !ok {
		t.Fatal("run record has no feature-dev stage")
	}
	if n := len(detail.GateResults); n != 1 {
		t.Errorf("feature-dev gate ran %d times, want once after the last step", n)
	}

	var in, out, cr int
	seen := map[int]bool{}
	for _, ph := range detail.Phases {
		m := subSessionPhaseRE.FindStringSubmatch(ph.Name)
		if m == nil {
			continue
		}
		k, _ := strconv.Atoi(m[1])
		seen[k] = true
		if ph.Status != "complete" {
			t.Errorf("%s status = %q, want complete", ph.Name, ph.Status)
		}
		if ph.StartedAt == "" || ph.CompletedAt == "" {
			t.Errorf("%s has no measured bounds", ph.Name)
		}
		a, _ := strconv.Atoi(m[2])
		b, _ := strconv.Atoi(m[3])
		c, _ := strconv.Atoi(m[4])
		in, out, cr = in+a, out+b, cr+c
	}
	if len(seen) != 3 || !seen[1] || !seen[2] || !seen[3] {
		t.Fatalf("sub-session phases = %v, want sub-session-1..3; phases: %+v", seen, detail.Phases)
	}
	tok := rec.Tokens.PerStage[string(state.StageFeatureDev)]
	if in != tok.Input || out != tok.Output || cr != tok.CacheRead {
		t.Errorf("sub-session tokens %d/%d/%d != stage total %d/%d/%d", in, out, cr, tok.Input, tok.Output, tok.CacheRead)
	}
	if tok.Input != 6000 {
		t.Errorf("stage input tokens = %d, want 6000 (1000+2000+3000)", tok.Input)
	}
}

// newLoadedLMStudioStub serves LM Studio's GET /api/v0/models with one model
// loaded at loadedContext, and 404s every other path — so discovery's v1
// request falls back to v0 exactly as it does against an LM Studio that
// has no v1 listing.
func newLoadedLMStudioStub(t *testing.T, model string, loadedContext int) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v0/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{
			"id": model, "state": "loaded", "loaded_context_length": loadedContext,
			"capabilities": []string{"tool_use"},
		}}})
	}))
	t.Cleanup(server.Close)
	return server
}

// withMachineOpenCodeConfig writes body as the machine-tier config file and
// points the real loader at it, so a test reads the opencode: block the way
// a dispatch does. The path is process-wide, so a caller must not be parallel:
// a test running beside it would load body as its own machine config.
func withMachineOpenCodeConfig(t *testing.T, body string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(config.SwapMachineConfigPathForTest(func() (string, error) { return path, nil }))
}

// #1651 AC7 finding: a local model's window came only from the model
// registry, which lists no local model, so the window was 0 and the policy
// never engaged in production. The window a dispatch of a local model runs
// with is the limit.context its OpenCode config is built with; read from a
// real machine-tier config file, it engages the policy. A hosted model on
// the same machine still resolves no window here.
//
// Serial: swaps config's process-wide machine config path (withMachineOpenCodeConfig).
func TestOpenCodeDispatchWindow_LocalModelEngagesSubSessions(t *testing.T) {
	server := newLoadedLMStudioStub(t, "qwen/qwen3.8-27b", 131072)
	withMachineOpenCodeConfig(t, fmt.Sprintf("opencode:\n  provider: lm-studio\n  base_url: %s\n  limit:\n    context: 131072\n", server.URL))

	window := openCodeDispatchWindow(context.Background(), t.TempDir(), openCodeReadinessModel)
	if window != 131072 {
		t.Fatalf("window = %d, want the declared limit.context 131072", window)
	}
	if !resolveFeatureDevStepPolicy(window).Enabled {
		t.Errorf("policy for window %d is off, want sub-sessions on", window)
	}
	if got := openCodeDispatchWindow(context.Background(), t.TempDir(), "anthropic/claude-sonnet-5"); got != 0 {
		t.Errorf("hosted model window = %d, want 0 (the registry describes it)", got)
	}
}

// The same finding end to end: a run whose feature-dev dispatches the local
// model through the OpenCode adapter runs one session per plan task, with the
// real window resolution and the real policy — nothing forces it on.
//
// Serial: swaps package var reconcileExecGh (via stubReconcileGhUnreachable).
func TestScheduler_FeatureDevSubSessions_EngageForLocalOpenCodeModel(t *testing.T) {
	stubReconcileGhUnreachable(t)
	server := newLoadedLMStudioStub(t, "qwen/qwen3.8-27b", 131072)
	withMachineOpenCodeConfig(t, fmt.Sprintf("opencode:\n  provider: lm-studio\n  base_url: %s\n  limit:\n    context: 131072\n", server.URL))

	root := gitWorkspace(t)
	for _, dir := range []string{
		"nightgauge-issue-pickup", "nightgauge-feature-planning", "nightgauge-feature-dev",
		"nightgauge-feature-validate", "nightgauge-pr-create", "nightgauge-pr-merge",
	} {
		writeSkillFile(t, root, dir)
	}
	gitIn(t, root, "add", ".")
	gitIn(t, root, "commit", "-m", "fixture")

	runner := &steppedPipelineRunner{root: root}
	s := &Scheduler{
		trustGate:      allWritersGate(),
		repoRunning:    make(map[string]int),
		mergeLocks:     make(map[string]*sync.Mutex),
		retryEngine:    NewRetryEngine(RetryConfig{MaxBacktracks: 0, MaxEscalationsPerStage: 0}),
		budgetEngine:   NewBudgetEnforcer(DefaultBudgetConfig()),
		ralphEngine:    NewRalphLoopController(DefaultRalphConfig()),
		issueSvc:       newMockIssueSvc(),
		execMgr:        execution.NewManager(root, adapters.NewOpenCodeAdapter()),
		stageRunner:    runner,
		budgetRetries:  make(map[string]int),
		workspaceRoot:  root,
		prCreateRunner: alwaysPuntPRCreateRunner{},
	}
	// RecordEscalation is the unfiltered model-override seam (see
	// TestOpenCodeReadinessRefusal_NeverDispatches); it is set after
	// runPipeline's own retry-engine reset.
	s.telemetrySvc = &hookTelemetry{onEvent: func(e platform.PipelineEvent) {
		if e.EventType == "stage_completed" && e.Stage == string(state.StageIssuePickup) {
			s.retryEngine.RecordEscalation(string(state.StageFeatureDev), openCodeReadinessModel)
		}
	}}
	s.telemetryEnabled = true

	s.runPipeline(context.Background(), types.BoardItem{Number: 1651, Repo: "nightgauge/test", ID: "item-1651"})

	if runner.devCalls != 3 {
		t.Fatalf("feature-dev sessions = %d, want 3 (one per plan task)", runner.devCalls)
	}
}
