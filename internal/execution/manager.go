// Package execution manages pipeline execution — worktrees, skill process
// spawning, process lifecycle, and output streaming.
package execution

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/execution/codexprovision"
	"github.com/nightgauge/nightgauge/internal/execution/opencodeplugin"
	"github.com/nightgauge/nightgauge/internal/execution/procgroup"
	"github.com/nightgauge/nightgauge/internal/intelligence/tokens"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/runstate"
	"github.com/nightgauge/nightgauge/internal/state"
)

// hostBinaryPath returns the path of the running nightgauge binary so it
// can be exported to skill subprocesses as $NIGHTGAUGE_BIN, or "" when the
// executable path cannot be resolved. The skill PREFLIGHT cascade honors
// $NIGHTGAUGE_BIN first, making binary discovery provider-neutral without
// any VSCode-extension-specific path (Issue #4029). `executable` is injectable
// (os.Executable in production) so the resolve-failure path is testable.
// Best-effort by design: "" simply falls through to the skill's
// PATH/repo/canonical/go-bin fallbacks.
// hostExecutable resolves THIS process's own binary for the NIGHTGAUGE_BIN
// export below. It is a package variable rather than a direct os.Executable
// reference because NIGHTGAUGE_BIN is not merely informational any more: the
// OpenCode plugin SPAWNS it, as `nightgauge hook stop-verify` on every
// session.execution.succeeded/.failed (#1641, #3302). Under `go test`, os.Executable is the Go TEST
// binary, so that spawn re-runs the whole test binary — measured on
// internal/execution's own suite at 104.5 s of forked git work, orphaned
// past the test that started it, and bounded only by the plugin's 5 s kill.
// That, not any production cost, is what pushed
// TestOpenCodeIntegrationInheritUserConfigOptIn from ~8-12 s towards its
// 20 s bound (#1810). An integration test that dispatches the real OpenCode
// CLI points this at a real nightgauge build instead
// (useRealNightgaugeBinary).
var hostExecutable = os.Executable

func hostBinaryPath(executable func() (string, error)) string {
	self, err := executable()
	if err != nil {
		return ""
	}
	return self
}

// upsertEnvVar sets key=value in a KEY=VALUE environment slice, replacing any
// existing entry for key so the new value is authoritative. A plain append
// would leave a duplicate key whose precedence is OS-dependent; upsert keeps the
// host-provided value unambiguous (#4029). Returns a new slice; the input is
// not mutated.
func upsertEnvVar(env []string, key, value string) []string {
	return append(removeEnvVar(env, key), key+"="+value)
}

// removeEnvVar drops every entry for key from env. Used where the correct
// export is NO export: a variable whose readers test presence cannot be
// neutralized by setting it empty, and an inherited value is not a default —
// see composeStageEnv's run-identity reconcile.
func removeEnvVar(env []string, key string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return out
}

// Manager orchestrates skill execution for pipeline stages.
type Manager struct {
	workspaceRoot string
	// repoPathResolver, when set, maps an "owner/repo" slug to that repo's
	// filesystem root so worktrees resolve into the run's target repo instead
	// of the single launch/workspace root (#229). nil (CLI/auto, single-repo)
	// falls back to workspaceRoot — additive, existing behavior unchanged.
	repoPathResolver func(repo string) string
	adapter          adapters.SkillRunner
	// claudePluginDir overrides the bundled plugin lookup in tests. nil reads
	// the directory beside this executable (resolveClaudePluginDir).
	claudePluginDir func() string
	// claudePluginStamp overrides the bundle stamp lookup in tests. nil reads
	// the stamp beside this executable (resolveClaudePluginStamp).
	claudePluginStamp func() bool
	mu                sync.Mutex
	running           map[string]*Execution // keyed by "repo#issue"
}

// Execution represents a single running pipeline execution.
type Execution struct {
	Repo        string
	IssueNumber int
	Runtime     *state.RuntimeState
	Process     *os.Process
	Cancel      context.CancelFunc
	Streamer    adapters.OutputStreamer

	// stopRequested is set the instant CancelWithGrace/StopExecution decide to
	// stop this execution — before SIGTERM is even sent — so RunStage can
	// later tell "the CLI trapped our SIGTERM and exited 0" apart from an
	// ordinary healthy exit (#564). It must be set before signalling, not
	// after the process exits: cmd.Wait() in RunStage races the goroutine
	// that observes the SIGTERM'd process exit, so a flag set only after that
	// race would sometimes lose it. atomic.Bool because CancelWithGrace reads
	// the map under m.mu but touches the Execution after releasing it.
	stopRequested atomic.Bool

	// done is closed by RunStage the instant its OWN cmd.Wait() returns (#564).
	// CancelWithGrace/StopExecution select on it instead of calling
	// Process.Wait() themselves.
	//
	// The reason: os.Process.Wait() calls syscall.Wait4 directly with no
	// dedup across callers (go.dev/issue/67642) — two concurrent Wait()s on
	// the SAME *os.Process both race the kernel reaper, and whichever loses
	// gets ECHILD ("wait: no child processes"), not the real exit status.
	// RunStage always calls cmd.Wait() (== Process.Wait() on this same
	// pointer) once the process exits; a second concurrent Wait() from
	// CancelWithGrace's own goroutine — the pre-#564 design — would win that
	// race often enough to matter (~40% locally): cmd.Wait() in RunStage then
	// returns the syscall error instead of a clean ExitCode 0, and this
	// feature's whole "ExitCode==0, Cancelled==true" shape never gets a
	// chance to form. done lets CancelWithGrace learn "the process exited"
	// from the ONE caller that actually reaps it, instead of reaping a
	// second time.
	//
	// nil for an Execution built outside RunStage (legacy direct-construction
	// tests, and any future caller with no reaper of its own): CancelWithGrace
	// falls back to reaping itself, unchanged from before this fix.
	done chan struct{}
}

// NewManager creates an execution manager.
func NewManager(workspaceRoot string, adapter adapters.SkillRunner) *Manager {
	return &Manager{
		workspaceRoot: workspaceRoot,
		adapter:       adapter,
		running:       make(map[string]*Execution),
	}
}

// WorkspaceRoot returns the workspace root directory.
func (m *Manager) WorkspaceRoot() string {
	return m.workspaceRoot
}

// SetRepoPathResolver installs a resolver mapping an "owner/repo" slug to that
// repo's filesystem root. In a multi-repo workspace the scheduler wires this
// from the IPC ClientResolver so worktrees land in the run's target repo, kept
// consistent with the run's on-disk state (trace, runtime-{issue}-{runId}.json). A nil
// resolver or an unregistered repo falls back to workspaceRoot, so single-repo
// / CLI / auto behavior is byte-identical (#229).
func (m *Manager) SetRepoPathResolver(fn func(repo string) string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.repoPathResolver = fn
}

// RepoRoot resolves the filesystem root for the given "owner/repo" slug: the
// resolver's path when a resolver is set and yields a non-empty root, else the
// workspace root (the additive single-repo default). Mutex-guarded like
// AdapterName/HasAdapter.
func (m *Manager) RepoRoot(repo string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.repoPathResolver != nil {
		if root := m.repoPathResolver(repo); root != "" {
			return root
		}
	}
	return m.workspaceRoot
}

// SetAdapter changes the active skill runner adapter.
func (m *Manager) SetAdapter(adapter adapters.SkillRunner) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.adapter = adapter
}

// AdapterName returns the active adapter's name, or "" when none is
// configured (IPC mode). Used by the scheduler's per-stage adapter
// resolution to avoid redundant SetAdapter churn (#54).
func (m *Manager) AdapterName() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.adapter == nil {
		return ""
	}
	return m.adapter.Name()
}

// HasAdapter reports whether a skill runner adapter is configured. Callers
// that invoke RunStage directly (e.g. autonomous refinement) should check
// this first: in VSCode IPC mode the adapter is intentionally nil and
// execution must be routed through the IPC stage runner instead.
func (m *Manager) HasAdapter() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.adapter != nil
}

// RunStage executes a single pipeline stage for an issue.
func (m *Manager) RunStage(ctx context.Context, opts StageOptions) (stageResult *adapters.RunResult, stageErr error) {
	m.mu.Lock()
	adapter := m.adapter
	m.mu.Unlock()
	if adapter == nil {
		return nil, fmt.Errorf("execution manager has no skill runner adapter configured — RunStage requires a CLI adapter (IPC mode must use IpcStageRunner instead)")
	}

	// Agentic truth-gate (#57): pipeline stages require a real tool loop.
	// Chat-completion-only adapters would emit prose instead of commits —
	// reject BEFORE any spawn, with remediation. Eval/judge surfaces do not
	// dispatch through RunStage and keep chat-only adapters.
	if !adapter.Agentic() {
		return nil, fmt.Errorf(
			"adapter %q is chat-completion-only (no agentic tool loop): pipeline stages cannot edit files, run shell commands, or call gh through it; set an agentic adapter (%s) via --adapter or NIGHTGAUGE_ADAPTER",
			adapter.Name(), strings.Join(adapters.NewRegistry().AgenticNames(), ", "),
		)
	}

	execCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	// When the stage started, for the elapsed time a stage-timeout notice
	// names (#2171).
	stageStartedAt := time.Now()

	// Create or reuse worktree
	worktreeDir, err := m.ensureWorktree(opts.Repo, opts.IssueNumber)

	// Stamp the worktree on the runtime the moment it exists (#399), not at
	// process registration below. Everything between here and cmd.Start() can
	// fail — model validation, the three pipes, the spawn itself — and each of
	// those exits used to leave WorktreeDir empty on a run whose worktree is
	// already on disk, so stageWorkspace fell back to the workspace root and
	// the failure path inspected the wrong tree. SetWorktree writes that one
	// field and deliberately not PID: no child exists yet.
	//
	// The stamp sits ABOVE the error check on purpose: ensureWorktree's own
	// provisioning continues after `git worktree add` (the SDK-CLI build), so
	// it can fail with the worktree already created. Its error contract is
	// "path non-empty iff the worktree exists on disk", which makes the path —
	// not the error — the authority on whether there is a tree to name.
	if worktreeDir != "" && opts.Runtime != nil {
		opts.Runtime.SetWorktree(worktreeDir)
	}
	if err != nil {
		return nil, fmt.Errorf("worktree setup: %w", err)
	}

	// Provision Codex provider context on the Go-direct spawn path (#4041):
	// AGENTS.md baseline steering (#4028) and $CODEX_HOME/config.toml MCP servers
	// (#4025), at parity with the TypeScript StageExecutor. No-op for non-codex
	// adapters. Best-effort — a provisioning failure is logged but never blocks
	// the stage (mirrors the TS `.catch(() => {})`), since the CLI can still run
	// without the extra steering/MCP wiring.
	if res, perr := codexprovision.Provision(adapter.Name(), worktreeDir); perr != nil {
		fmt.Fprintf(os.Stderr, "[codex-provision] non-fatal: %v\n", perr)
	} else if len(res.SkippedCollisions) > 0 {
		fmt.Fprintf(os.Stderr, "[codex-provision] skipped user-defined MCP servers: %s\n", strings.Join(res.SkippedCollisions, ", "))
	}
	// The other half of the steering lifecycle (issue 1675). The managed block is
	// ephemeral, and this path used to write it and never remove it, so every
	// later commit in the worktree published it. The deferred call runs on
	// every exit from here — clean exit, failure, and the early returns before
	// spawn — removes the block from the working tree, and repairs HEAD when
	// the stage's own agent committed it while it was present. It runs for
	// every adapter: any stage can commit a block an interrupted Codex stage
	// left behind. context.Background: the stage context may already be done.
	defer func() {
		rep, aerr := codexprovision.AfterStage(context.Background(), adapter.Name(), worktreeDir)
		switch {
		case aerr != nil:
			fmt.Fprintf(os.Stderr, "[codex-provision] steering cleanup failed: %v\n", aerr)
		case rep.Repaired:
			fmt.Fprintf(os.Stderr, "[codex-provision] removed generated steering the stage committed (%s -> %s)\n", codexprovision.ShortSHA(rep.OldHead), codexprovision.ShortSHA(rep.NewHead))
			if rep.PushErr != nil {
				fmt.Fprintf(os.Stderr, "[codex-provision] repair not pushed; the next pipeline push carries it: %v\n", rep.PushErr)
			}
		case rep.Pushed:
			fmt.Fprintf(os.Stderr, "[codex-provision] published an earlier steering repair to the branch upstream\n")
		}
	}()

	// Build command from adapter
	runOpts := buildRunOptions(opts, worktreeDir)
	runOpts.KnowledgeDir = runKnowledgeDir(m.workspaceRoot, worktreeDir)

	// Stage budgets (#1652, ADR-023 Q8): the stage's turn, wall-clock and
	// token ceilings, enforced on the stream below. A model no USD cap can
	// bind gets bounded ceilings whatever the config says. The turn ceiling
	// is also the adapter's own cap where it has one (--max-turns, OpenCode's
	// steps), set here so every hook below sees it.
	stageLabel := fmt.Sprintf("%s#%d %s", opts.Repo, opts.IssueNumber, opts.Stage)
	budget, _ := ResolveDispatchStageBudget(opts.StageBudgets, opts.Stage, adapter.Name(), runOpts.Model, worktreeDir)
	for _, warning := range budget.Warnings {
		fmt.Fprintf(os.Stderr, "%s %s: %s\n", StageBudgetMarker, stageLabel, warning)
	}
	if budget.MaxTurns > 0 && (runOpts.MaxTurns <= 0 || budget.MaxTurns < runOpts.MaxTurns) {
		runOpts.MaxTurns = budget.MaxTurns
	}

	// Pre-dispatch gate (ADR-022): an adapter that can refuse a dispatch for a
	// reason other than its model or effort exposes the optional PreDispatch
	// hook — the opencode adapter's experimental enable gate is the first. It
	// runs after worktree setup, so a check that has to inspect the tree the
	// stage will run in can join it, and ahead of the model and effort checks
	// and BuildCommand, so a refusal states the real reason and spawns nothing.
	//
	// A stage whose context is done by now is not dispatched: the hook is not
	// called, so none of its probes starts, and nothing below runs. The hook
	// gets the stage's context, so a probe it starts is killed when the stage
	// is (#1627).
	if err := execCtx.Err(); err != nil {
		return nil, fmt.Errorf("stage not dispatched: %w", err)
	}
	if gate, ok := adapter.(interface {
		PreDispatch(context.Context, adapters.RunOptions) error
	}); ok {
		if err := gate.PreDispatch(execCtx, runOpts); err != nil {
			return nil, fmt.Errorf("dispatch refused for adapter %q: %w", adapter.Name(), err)
		}
	}

	// Model↔provider validation (#4021): adapters exposing the optional
	// ValidateModel hook (Codex, Gemini) fail fast on an invalid model BEFORE
	// the command is built and the CLI is spawned. Adapters without the hook
	// are unaffected.
	if validator, ok := adapter.(interface{ ValidateModel(string) error }); ok {
		if err := validator.ValidateModel(runOpts.Model); err != nil {
			return nil, fmt.Errorf("model validation failed for adapter %q: %w", adapter.Name(), err)
		}
	}
	// Effort preflight (#569 → #606): adapters whose dispatch consumes the
	// envelope's effort half expose the optional ValidateEffort hook and gate
	// the value that will ACTUALLY dispatch (their own env-override-else-
	// RunOptions resolution) — fail fast BEFORE spawn, like the model hook.
	if validator, ok := adapter.(interface {
		ValidateEffort(model, effort string) error
	}); ok {
		if err := validator.ValidateEffort(runOpts.Model, runOpts.Effort); err != nil {
			return nil, fmt.Errorf("effort validation failed for adapter %q: %w", adapter.Name(), err)
		}
	}

	// Per-run root (ADR-022 § 8, § 22): an adapter whose CLI keeps state of
	// its own exposes the optional PrepareRunRoot hook and gets a root private
	// to the run, shared by every stage of it. Only the opencode adapter has
	// one. It is prepared after every check above, so a refused dispatch
	// creates nothing, and before BuildCommand, which points the CLI at it.
	//
	// The root is named by the run identity, and the run's end deletes it
	// (Scheduler.runPipeline's terminal defer, CleanupOpenCodeRunRoot). A
	// dispatch with no identity gets an id minted for it alone, never exported
	// as NIGHTGAUGE_RUN_ID, and its root is deleted when this call returns.
	if preparer, ok := adapter.(interface {
		PrepareRunRoot(adapters.RunRootRequest) (*adapters.RunRoot, error)
	}); ok {
		id := runOpts.RunID
		if !runstate.IsIdentity(id) {
			minted, mintErr := runstate.NewRunID()
			if mintErr != nil {
				return nil, fmt.Errorf("per-run root for adapter %q: mint an id: %w", adapter.Name(), mintErr)
			}
			id = minted
			defer func() {
				// A failed stage keeps its session database and logs (#2171).
				if stageErr != nil || stageResult == nil || stageResult.ExitCode != 0 {
					m.PreserveOpenCodeFailureEvidence(id, fmt.Sprintf("%s#%d %s", opts.Repo, opts.IssueNumber, opts.Stage))
				}
				if err := m.CleanupOpenCodeRunRoot(id); err != nil {
					fmt.Fprintf(os.Stderr, "[opencode] could not delete the per-run root of a dispatch with no run identity: %v\n", err)
				}
			}()
		}
		machineDir, dirErr := config.MachineConfigDir()
		if dirErr != nil {
			return nil, fmt.Errorf("per-run root for adapter %q: resolve the machine-tier config directory: %w", adapter.Name(), dirErr)
		}
		root, prepErr := preparer.PrepareRunRoot(adapters.RunRootRequest{ID: id, MachineConfigDir: machineDir, Run: runOpts, WorkspaceRoot: m.workspaceRoot, Context: ctx})
		if prepErr != nil {
			return nil, fmt.Errorf("dispatch refused for adapter %q: %w", adapter.Name(), prepErr)
		}
		runOpts.RunRoot = root
	}

	// The stage's own copy of this binary (#3688, ADR-022 amendment
	// 2026-11-27). A root that names a StageBinDir gets a full copy there,
	// exported as the stage's NIGHTGAUGE_BIN, whose identity is checked once
	// the stage is reaped and before anything it produced is read. A copy
	// that cannot be made or recorded refuses the dispatch: an unverifiable
	// stage must not run. The copy is removed on every return.
	var stageBin *stageBinary
	if runOpts.RunRoot != nil && runOpts.RunRoot.StageBinDir != "" {
		sb, sbErr := prepareStageBinary(runOpts.RunRoot.StageBinDir)
		if sbErr != nil {
			fmt.Fprintf(os.Stderr, "[%s] dispatch refused: could not prepare the stage's binary copy: %v\n", adapter.Name(), sbErr)
			return nil, fmt.Errorf("dispatch refused for adapter %q: stage binary: %w", adapter.Name(), sbErr)
		}
		stageBin = sb
		defer func() {
			if err := sb.Remove(); err != nil {
				fmt.Fprintf(os.Stderr, "[%s] could not remove the stage's binary copy %s: %v\n", adapter.Name(), sb.Path(), err)
			}
		}()
		// The root itself is updated, never replaced: the adapter keys its
		// binary pin by this pointer.
		env := maps.Clone(runOpts.RunRoot.Env)
		if env == nil {
			env = map[string]string{}
		}
		env[nightgaugeBinEnv] = sb.Path()
		runOpts.RunRoot.Env = env
	}

	// Claude stages name their plugin and prove it loaded (#2723). Set here, the
	// one place both claude-spawning adapters reach, so no dispatch can skip it.
	var pluginGate *claudePluginGate
	if adapters.IsClaudeCLI(adapter.Name()) {
		runOpts.ClaudePluginDir = m.resolveClaudePluginDir()
		bundled := m.resolveClaudePluginStamp() || runOpts.ClaudePluginDir != ""
		pluginGate = newClaudePluginGate(bundled, runOpts.ClaudePluginDir)
	}

	cmdName, args, env := adapter.BuildCommand(runOpts)

	// Prepare OS command
	cmd := exec.CommandContext(execCtx, cmdName, args...)
	cmd.Dir = worktreeDir

	// Spawn the stage as its own PROCESS-GROUP LEADER (#1253) so every kill
	// path can reach its descendants.
	//
	// Without this the stage shares the daemon's process group and there is no
	// group to signal, so `Process.Signal`/`Process.Kill` reach exactly one
	// pid. A stage that boots an emulator, a dev server or a database then
	// leaves them running when it is cancelled: on SIGTERM a shell child MAY
	// propagate through its own trap, but on SIGKILL — the path
	// CancelWithGrace takes once the grace period expires — no trap runs at
	// all, so the harder the kill the more certain the leak. The orphans are
	// reparented to PID 1 with nothing tying them back to the run, which is
	// the shape AGENTS.md describes for the spin loops that ran for eleven
	// hours at load average 253.
	//
	// Setpgid also detaches the stage from the daemon's controlling terminal
	// group, which is what we want for a headless child: an operator's Ctrl-C
	// reaches the daemon, and the daemon decides how to tear the stage down.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// A cancelled or timed-out stage context kills the whole group, not only
	// the direct child (#1651). exec.CommandContext's default Cancel is
	// Process.Kill, which reaches one pid: a grandchild the stage backgrounded
	// survived the cancel, reparented to PID 1, and — because it inherited the
	// stdout/stderr pipes — held this function's readers open until it exited
	// on its own. feature-dev sub-sessions cancel the running session when the
	// stage is cancelled, so that leak would repeat once per step. The group
	// kill goes through signalProcessTree, the helper every other kill path
	// uses, and returns what the default does for an already-exited child
	// (os.ErrProcessDone), so cmd.Wait reports the same errors it did before.
	cmd.Cancel = func() error {
		if signalProcessTree(cmd.Process, syscall.SIGKILL) {
			return nil
		}
		return os.ErrProcessDone
	}

	// Merge environment. Every stage gets the host's toolchain variables and
	// only the credentials its harness declares (adapters.StageEnvWithhold,
	// ADR-023 Decision 7). An adapter whose CLI must not inherit more decides
	// which through the optional WithholdsEnv hook, one variable name at a
	// time (ADR-022 § 8: OpenCode inherits no OPENCODE_* variable and no
	// other model service's API key).
	withhold := adapters.StageEnvWithhold(adapter, runOpts)
	cmd.Env = composeStageEnv(os.Environ(), withhold, env, runOpts.ProviderEnv, opts.SkillPath, runOpts.RunID)

	// Output redaction (ADR-022 § 22): an adapter that hands its child secrets
	// through the environment names those variables through the optional
	// RedactedEnv hook; one with a secret that is never an environment
	// variable (an endpoint's base_url, #1678) names the value itself through
	// the optional RedactedLiterals hook. Either way, the value is removed
	// from every line the child prints before it is streamed or kept. Both
	// hooks' secrets are merged into one replacer so a single pass catches
	// both kinds together.
	var secrets []redactSecret
	if r, ok := adapter.(interface {
		RedactedEnv(adapters.RunOptions) []string
	}); ok {
		secrets = append(secrets, collectEnvSecrets(cmd.Env, r.RedactedEnv(runOpts))...)
	}
	if r, ok := adapter.(interface {
		RedactedLiterals(adapters.RunOptions) []string
	}); ok {
		secrets = append(secrets, collectLiteralSecrets(r.RedactedLiterals(runOpts))...)
	}
	// A granted provider key (#3852) is a credential the manager itself put in
	// the child's environment, whatever the adapter, so it is redacted here
	// rather than through an adapter hook.
	secrets = append(secrets, collectEnvSecrets(cmd.Env, providerEnvNames(runOpts.ProviderEnv))...)
	redact := buildValueRedactor(secrets)

	// Set up stdin pipe for adapters that receive prompt via stdin
	var stdinPipe io.WriteCloser
	if adapter.UsesStdin() && opts.Prompt != "" {
		stdinPipe, err = cmd.StdinPipe()
		if err != nil {
			return nil, fmt.Errorf("stdin pipe: %w", err)
		}
	}

	// Set up output streaming
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("stderr pipe: %w", err)
	}

	// Start process. procgroup.Start kills whatever the stage leaves in its
	// process group after every exit, not only a cancel, a timeout or a budget
	// stop (#3303). Every OpenCode 2.x run spawns a private `serve --stdio
	// --port 0` holding a loopback listener, and spike #3197 saw it still
	// alive just after its client exited. A process a stage leaves behind is a
	// leak under #1253 whatever the adapter, so this is not opencode's alone.
	// The group is killed the moment the leader exits, before it is reaped and
	// before the output readers finish: a survivor holding the stdout or
	// stderr pipe would otherwise keep wg.Wait() below blocked until the stage
	// timeout.
	group, err := procgroup.Start(cmd)
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", cmdName, err)
	}

	// Write prompt to stdin and close (signals EOF to start processing)
	if stdinPipe != nil {
		go func() {
			_, _ = io.WriteString(stdinPipe, opts.Prompt)
			_ = stdinPipe.Close()
		}()
	}

	// Register execution
	execKey := fmt.Sprintf("%s#%d", opts.Repo, opts.IssueNumber)
	execution := &Execution{
		Repo:        opts.Repo,
		IssueNumber: opts.IssueNumber,
		Runtime:     opts.Runtime,
		Process:     cmd.Process,
		Cancel:      cancel,
		Streamer:    opts.Streamer,
		// done is set HERE, not left nil, so CancelWithGrace/StopExecution's
		// waitForExit defers to this function's own cmd.Wait() below instead
		// of reaping the process a second time (#564 — see waitForExit).
		done: make(chan struct{}),
	}

	m.mu.Lock()
	m.running[execKey] = execution
	m.mu.Unlock()
	trackLiveStage(execution)

	// The wall clock runs from the spawn. It is the smaller of the stage
	// budget and opts.Timeout. Only pr-merge's recorded merge-queue wait is
	// left out of it (#2770); opts.Timeout still bounds the stage.
	stageBudget := newStageBudgetEnforcer(budget, StreamFormatForAdapter(adapter.Name()), opts.Timeout)
	stageBudget.excluded = stageBudgetExclusion(opts.Stage, opts.IssueNumber, worktreeDir)
	stageBudget.arm(cmd.Process, execution.done)

	// Idle-stream watchdog (#2176): a stage dispatched to a declared model
	// endpoint is stopped once neither its stream nor its session database
	// has moved for longer than the endpoint's header/chunk timeout while no
	// tool ran, whatever OpenCode's own timeouts did. Found through the
	// optional StreamIdleBound hook; independent of the stage timeout.
	var streamWatch *modelStreamWatchdog
	if h, ok := adapter.(interface {
		StreamIdleBound(adapters.RunOptions) (string, time.Duration, string, bool)
	}); ok {
		if endpoint, bound, sessionDB, armed := h.StreamIdleBound(runOpts); armed {
			streamWatch = newModelStreamWatchdog(endpoint, bound, sessionDB)
			streamWatch.arm(cmd.Process, execution.done)
		}
	}

	if opts.Runtime != nil {
		opts.Runtime.SetProcess(cmd.Process.Pid, worktreeDir)
		// PUBLISH THE LIVE CHILD (#555). SetProcess only writes memory, and the
		// scheduler then blocks in cmd.Wait() below until the stage exits — so
		// before this line the manager never regained control to persist, and the
		// only pid the run's snapshot ever carried on this path was the ZERO the
		// stage-start persist wrote (#534). The reconciler's liveness ladder reads
		// that file: arm 3 (processAlive(snap.PID)) was structurally false for
		// every scheduler-owned run, and once a single stage ran quietly past
		// runstate.LivenessWindow arm 4 went false too, so a HEALTHY run was
		// emitted as pipeline_done(success=false) and its snapshot deleted
		// mid-flight.
		//
		// One write, at the one instant the fact becomes true, is the whole fix:
		// a live pid is an OS-verified statement about the process actually doing
		// the run's work, and it stays true for exactly as long as the work does.
		// It is deliberately NOT a periodic heartbeat — a timer that keeps
		// stamping an mtime asserts "someone wrote recently", which is the same
		// class of evidence arm 4 already is, and it fails in both directions
		// (a wedged run whose ticker survives becomes immortal; a starved ticker
		// reaps a healthy run).
		m.publishStageChild(opts.Repo, opts.Runtime)
	}

	// Stream output concurrently, parsing NDJSON for token counts
	var wg sync.WaitGroup
	var stdoutBuf, stderrBuf []byte
	tokenAcc := &TokenAccumulator{}
	// Served-model attribution (#91): the claude CLI can silently swap to a
	// fallback model on a safety refusal (model_refusal_fallback) and still
	// exit 0. Track what the stream actually reports so cost/telemetry
	// attribute the serving model, not the requested one. Only touched by the
	// stdout goroutine and read after wg.Wait(), like stdoutBuf.
	modelTracker := &ServedModelTracker{}
	streamFmt := StreamFormatForAdapter(adapter.Name())

	// OpenCode (ADR-022): its own parser, whose run state also watches
	// stderr, before redaction, for permissions OpenCode rejected on its own,
	// and keeps no rejected call's input and no line after the first such
	// notice but the parser's own; every line is also redacted of credential
	// shapes, not only of the variables above, and a JSON event's strings
	// are redacted decoded as well as escaped; and a line over the scanner's
	// limit is dropped with a drift marker instead of ending the read, its
	// ends still read for a notice.
	//
	// Its cost watchdog (ADR-022 § 3) re-prices the stage from the model
	// registry on every step_finish and stops the stage once that passes
	// RunOptions.CostBudget, since OpenCode takes no cost cap of its own; the
	// subagent sessions the stream never carries are priced in once the stage
	// has ended. The model is the value BuildCommand passed as -m: the model
	// check before dispatch refused any model it would not pass.
	redactOut := func(b []byte) []byte { return redactLine(redact, b) }
	var openCode *openCodeRun
	var openCodeModel string
	var costCap *openCodeCostWatchdog
	// retryCap stops a stage whose provider requests only retry (#3305).
	var retryCap *openCodeRetryWatchdog
	if streamFmt == StreamFormatOpenCode {
		openCode = newOpenCodeRun(tokenAcc.OpenCode(), runOpts.AllowedTools)
		retryCap = newOpenCodeRetryWatchdog()
		redactOut = openCodeOutputRedactor(redact)
		openCodeModel, _ = adapters.OpenCodeModelArg(runOpts.Model)
		costCap = newOpenCodeCostWatchdog(openCodeModel, runOpts.CostBudget, os.Stderr,
			fmt.Sprintf("%s#%d %s", opts.Repo, opts.IssueNumber, opts.Stage))
	}
	// Nightgauge OpenCode plugin handshake (#1635, ADR-022): the manager is
	// the one reader of both the nonce and the sentinel path opencode.go's
	// InstallNightgaugePlugin minted into the run's own environment, so it
	// verifies without a second implementation of either. handshakeChecked
	// and firstToolUseAt are written only by the stdout goroutine below and
	// read only after wg.Wait() (or, for the immediate kill, from inside that
	// same goroutine) — the same single-writer-then-barrier discipline
	// costCap.fired already relies on.
	var pluginHandshake opencodeplugin.HandshakeConfig
	var pluginHandshakeOK bool
	var handshakeChecked bool
	var firstToolUseAt time.Time
	var handshakeFailure string
	var operatorInstallRisk string
	if openCode != nil && runOpts.RunRoot != nil {
		pluginHandshake, pluginHandshakeOK = opencodeplugin.HandshakeConfigFromEnv(runOpts.RunRoot.Env)
		operatorInstallRisk = runOpts.RunRoot.OperatorInstallRisk
	}
	// Operator install risk watchdog (#1635/A11 round 6, narrowed AC1,
	// ADR-022 amendment 2026-09-15; round 8 correction, same amendment date):
	// Nightgauge never seeds or merges into an operator-owned OpenCode config
	// directory (OPENCODE_CONFIG_DIR, or $HOME/.opencode when
	// opencode.inherit_user_config leaves HOME untouched — since #1787, a
	// non-inheriting run's own per-run HOME keeps $HOME/.opencode
	// structurally out of reach, so only the inherited case can still arm
	// this watchdog), so offline — or against an unreachable registry —
	// OpenCode's own install into one can block the CLI before it ever
	// prints a byte: no first stream event, so the plugin handshake above
	// never even runs, and nothing on stderr says why. Bounded independently of the
	// stage's own timeout (opts.Timeout can be minutes; this cannot be, or
	// "never a hang" is only true in the limit).
	//
	// operatorInstallRisk (adapters.operatorInstallRisk) is only ever
	// non-empty here for a directory opencodeplugin.OperatorInstallSatisfied
	// reported UNSATISFIED at spawn time — a directory already satisfied
	// never arms this watchdog at all (round 8: it gets OpenCode's own local,
	// instant fast path, same as a run's own XDG-resolved config directory,
	// so there is nothing to bound). Once armed, the watchdog stands down on
	// EITHER of two independent pieces of evidence that OpenCode's own
	// install is no longer in the way, whichever arrives first: the directory
	// BECOMING satisfied — polled, read-only, never written by this goroutine
	// — or ANY output arriving on stdout or stderr, proof the CLI is not
	// stuck before its first line. The poll exists because an operator with a
	// reachable registry has OpenCode's own install completing in the
	// background while the CLI itself stays silent until its first model
	// step; without polling for satisfaction, a slow first token (a local
	// model prefilling a large prompt) would otherwise still be capped by
	// this watchdog even though the install it exists to bound is long done —
	// the exact latency-capping regression round 8 exists to fix. Whatever
	// happens after stand-down is the existing handshake/parser logic's job,
	// not this watchdog's. killProcessTreeUntilGone, the same group-kill the
	// handshake failure path uses (its own doc comment explains why a single
	// SIGKILL can miss a grandchild forked in the same instant), not a bare
	// context timeout: the default exec.CommandContext cancellation signals
	// only the direct process, and a still-running npm child inheriting the
	// stdout/stderr pipes would otherwise keep wg.Wait() below blocked past
	// this bound regardless.
	//
	// Deliberately NOT one of wg's two members: wg.Wait() below gates on the
	// stdout/stderr readers alone, so this watchdog can be told to stop
	// (stopOperatorInstallWatchdog) once they finish on their own — a
	// process that exited quickly for an unrelated reason must not sit
	// misclassified as an install-risk timeout for the rest of the bound. A
	// member of wg here would deadlock: nothing could close that stop
	// channel before wg.Wait() itself returned.
	firstOutput := make(chan struct{})
	var firstOutputOnce sync.Once
	stopOperatorInstallWatchdog := make(chan struct{})
	operatorInstallWatchdogDone := make(chan struct{})
	var operatorInstallTimedOut atomic.Bool
	if operatorInstallRisk != "" {
		dl, hasDeadline := execCtx.Deadline()
		bound := operatorInstallWaitBound(
			openCodeOperatorInstallWaitBound,
			dl,
			hasDeadline,
			time.Now(),
		)
		riskDir := operatorInstallRisk
		go func() {
			defer close(operatorInstallWatchdogDone)
			var end operatorInstallWatchdogEnd
			if observe := operatorInstallWatchdogObserver; observe != nil {
				defer func() { observe(true, bound, end) }()
			}
			deadline := time.After(bound)
			ticker := time.NewTicker(openCodeOperatorInstallPollInterval)
			defer ticker.Stop()
			for {
				select {
				case <-firstOutput:
					end = operatorInstallWatchdogEndOutput
					return
				case <-stopOperatorInstallWatchdog:
					end = operatorInstallWatchdogEndStopped
					return
				case <-ticker.C:
					if opencodeplugin.OperatorInstallSatisfied(riskDir) {
						end = operatorInstallWatchdogEndSatisfied
						return
					}
				case <-deadline:
					end = operatorInstallWatchdogEndTimedOut
					operatorInstallTimedOut.Store(true)
					killProcessTreeUntilGone(cmd.Process, openCodeHandshakeKillWindow)
					return
				}
			}
		}()
	} else {
		if observe := operatorInstallWatchdogObserver; observe != nil && openCode != nil {
			observe(false, 0, operatorInstallWatchdogEndNone)
		}
		close(operatorInstallWatchdogDone)
	}
	eachLine := func(r io.Reader, name string, onLine func([]byte), onOversize func(head, tail []byte)) {
		// firstOutputOnce fires on the very first line either stream
		// produces, oversized lines included (onOversize below still routes
		// through onLine's own drift notice) — the operator-install-risk
		// watchdog above only cares that the CLI is not silently stuck, not
		// what it first said.
		onLine = func(wrapped func([]byte)) func([]byte) {
			return func(b []byte) {
				firstOutputOnce.Do(func() { close(firstOutput) })
				wrapped(b)
			}
		}(onLine)
		// Every adapter reads through forEachLine, which drops an oversized
		// line and keeps reading (#2016). bufio.Scanner stopped at the first
		// line over streamLineLimit, so one huge tool output ended all turn
		// and token counting and the stage escaped its budget.
		_ = forEachLine(r, streamLineLimit, onLine, func(head, tail []byte) {
			firstOutputOnce.Do(func() { close(firstOutput) })
			if openCode != nil {
				openCode.stream.Drift("dropped a %s line longer than the %d-byte line limit", name, streamLineLimit)
			}
			if onOversize != nil {
				onOversize(head, tail)
			}
		})
	}
	keepStderr := func(line []byte) {
		line = redactOut(line)
		stderrBuf = append(stderrBuf, line...)
		stderrBuf = append(stderrBuf, '\n')
		if opts.Streamer != nil {
			opts.Streamer.OnOutput("stderr", append(line, '\n'))
		}
	}

	wg.Add(2)
	go func() {
		defer wg.Done()
		// Deterministic phase inference (Issue #3760): some stages (notably the
		// edit-heavy feature-dev) don't reliably emit phase markers, so infer
		// progress from observed tool activity. No-op for self-reporting stages;
		// monotonic; real markers take precedence via ObserveRealMarker.
		inferer := NewPhaseInferer(opts.Stage)
		started := false
		eachLine(stdout, "stdout", func(raw []byte) {
			streamWatch.observe(raw)
			line := redactOut(raw)
			stdoutBuf = append(stdoutBuf, line...)
			stdoutBuf = append(stdoutBuf, '\n')
			lineStr := string(line)
			// A Claude stage's plugin gate (#2723) decides before anything books
			// the line (#2807). The kill comes first and the marker is appended
			// after wg.Wait(), as for the handshake below. Nothing after the stop
			// is processed, so cost, budgets and the served model all stay empty.
			if pluginGate.observeLine(streamFmt, lineStr) {
				killProcessTreeUntilGone(cmd.Process, openCodeHandshakeKillWindow)
			}
			if pluginGate.stopped() {
				return
			}
			// Parse NDJSON for token usage (adapter-specific format)
			event, stepAdded := tokenAcc.ParseLine(streamFmt, lineStr)
			if stepAdded && costCap.observe(tokenAcc) {
				fmt.Fprintf(os.Stderr, "%s#%d %s: %s\n", opts.Repo, opts.IssueNumber, opts.Stage, costCap.notice())
				costCap.stop(cmd.Process, execution.done)
			}
			if openCode != nil && retryCap.observe(openCode.stream, time.Now()) {
				fmt.Fprintf(os.Stderr, "%s#%d %s: %s\n", opts.Repo, opts.IssueNumber, opts.Stage, retryCap.notice())
				retryCap.stop(cmd.Process, execution.done)
			}
			// Stage budgets (#1652): turns and tokens are checked on every
			// event, as it arrives, never once the stage has ended.
			if stageBudget.observe(event, stepAdded, tokenAcc) {
				stageBudget.stop()
			}
			// Nightgauge OpenCode plugin handshake (#1635, #3306): the plugin's
			// setup writes its sentinel during opencode's bootstrap, before
			// any stream event, so checking at the FIRST parsed event of any
			// type proves the plugin loaded before any tool could run, and
			// never waits behind a first event that is not step_start. The
			// prompt cannot be held back until the sentinel appears instead:
			// measured on opencode v2.2.7, the CLI reads stdin to EOF before
			// it bootstraps the instance and runs setup (no sentinel in 20s
			// with stdin held open; one within 0.5s of EOF), so gating the
			// stdin write on the sentinel deadlocks. A failure here kills
			// the process group at once — the marker itself is appended to stderr only after wg.Wait()
			// (below), never from this goroutine, so it never races the
			// stderr goroutine's own append to the same buffer.
			if pluginHandshakeOK && event != nil {
				if !handshakeChecked {
					handshakeChecked = true
					if err := opencodeplugin.VerifyLoaded(pluginHandshake); err != nil {
						// Kill the process group FIRST: openCodePluginHandshakeMarker
						// runs `opencode --version` (bounded at 5s, but
						// observed to take real, non-zero time) to name the
						// binary in the failure marker. Computing that
						// marker before signalling used to leave the
						// stage's process group alive and ungated for the
						// probe's whole duration — exactly the window a
						// failed handshake must close first (ADR-022,
						// #1635 fix round finding 3).
						//
						// killProcessTreeUntilGone, not a single
						// signalProcessTree call: a single SIGKILL can miss
						// a grandchild the stage forks in the same instant
						// the signal is delivered — the fork completing
						// after the kernel already decided who receives a
						// pending group signal. Linux aborts a fork under a
						// pending group kill; XNU (macOS) does not, so the
						// new child joins the group, survives, keeps
						// stdout open, and the stage hangs until it exits
						// on its own (#1635 fix round finding 6, observed
						// with opencode's own child-spawn timing: the first
						// tool's child is typically forked within a few ms
						// of the first event, i.e. right when this fires).
						killProcessTreeUntilGone(cmd.Process, openCodeHandshakeKillWindow)
						handshakeFailure = openCodePluginHandshakeMarker(err, cmd.Path)
					}
				}
				if event.Type == "tool_use" && firstToolUseAt.IsZero() {
					// Prefer the tool's own start time (part.state.time.start,
					// epoch milliseconds, ParseOpenCodeStreamLine's
					// event.OpenCodeToolStartedAt) over this goroutine's
					// wall clock: 1.18.30 emits tool_use only once a call
					// has completed or errored, so "now" is always later
					// than when the tool actually started, and a
					// sentinel written in between would wrongly read as
					// on time (#1635 fix round finding 4).
					firstToolUseAt = time.Now()
					if event.OpenCodeToolStartedAt > 0 {
						firstToolUseAt = time.UnixMilli(event.OpenCodeToolStartedAt)
					}
				}
			}
			// Track the serving model; a refusal fallback gets one observable
			// log line the moment it fires (#91).
			if fb := modelTracker.Observe(event); fb != nil {
				fmt.Fprintf(os.Stderr,
					"[model-refusal-fallback] %s#%d %s: claude CLI swapped %s → %s (category %q) after a safety refusal; attributing the served model — see docs/FAILURE_TAXONOMY.md § Model Refusal Fallback (#91)\n",
					opts.Repo, opts.IssueNumber, opts.Stage,
					fb.OriginalModel, fb.FallbackModel, fb.RefusalCategory)
			}
			// Detect phase markers in skill output
			if opts.PhaseEventFn != nil {
				// Phases the run jumped over are reported before the phase that
				// revealed them, so the durable history stays in phase order
				// rather than in discovery order (#1924).
				emitPassed := func(passed []PhaseMarker) {
					if opts.PhasePassedFn == nil {
						return
					}
					for _, m := range passed {
						opts.PhasePassedFn(m.Stage, m.Name, m.Index, m.Total)
					}
				}
				// Emit the stage's first phase as soon as output starts so
				// non-self-reporting stages show a live phase immediately.
				if !started {
					started = true
					if m, ok := inferer.Start(); ok {
						opts.PhaseEventFn(m.Stage, m.Name, m.Index, m.Total)
					}
				}
				if marker, ok := ParsePhaseMarker(lineStr); ok {
					emitPassed(inferer.ObserveRealMarker(marker.Index)) // real marker wins
					opts.PhaseEventFn(marker.Stage, marker.Name, marker.Index, marker.Total)
				}
				// Infer phase advancement from assistant-message tool calls.
				for _, tu := range extractToolUses(lineStr) {
					if m, passed, ok := inferer.ObserveToolUse(tu.Name, tu.Input); ok {
						emitPassed(passed)
						opts.PhaseEventFn(m.Stage, m.Name, m.Index, m.Total)
					}
				}
			}
			if opts.Streamer != nil {
				opts.Streamer.OnOutput("stdout", append(line, '\n'))
			}
		}, nil)
	}()
	go func() {
		defer wg.Done()
		var onOversize func(head, tail []byte)
		if openCode != nil {
			onOversize = func(head, tail []byte) {
				if notice, kind := openCode.observeStderr(string(head), string(tail)); kind == stderrNotice {
					keepStderr([]byte(notice))
				}
			}
		}
		eachLine(stderr, "stderr", func(raw []byte) {
			if openCode != nil {
				// The notice is read on the line as printed: redaction can
				// rewrite the end it is recognized by.
				switch notice, kind := openCode.observeStderr(string(raw), string(raw)); kind {
				case stderrDropped:
					return
				case stderrNotice:
					raw = []byte(notice)
				}
			}
			keepStderr(raw)
		}, onOversize)
	}()

	// Wait for output to drain, then wait for process
	wg.Wait()
	// The two readers are done — the process exited (or was killed) on its
	// own, so the operator-install-risk watchdog above no longer needs to
	// wait out the rest of its bound: tell it to stop, and wait for it to
	// actually have (operatorInstallTimedOut below is a single-writer,
	// read-after-barrier fact exactly like handshakeChecked/firstToolUseAt).
	close(stopOperatorInstallWatchdog)
	<-operatorInstallWatchdogDone
	// A stage the cost watchdog stopped ends its stderr with the marker
	// failure classification reads, added once both readers are done.
	if costCap != nil && costCap.fired {
		keepStderr([]byte(costCap.notice()))
	}
	// So does a stage the retry watchdog stopped (#3305).
	retryStopped := retryCap != nil && retryCap.fired
	if retryStopped {
		keepStderr([]byte(retryCap.notice()))
	}
	// So does a stage the idle-stream watchdog stopped (#2176).
	streamStalled := streamWatch.hasFired()
	if streamStalled {
		keepStderr([]byte(streamWatch.notice()))
	}
	// Nightgauge OpenCode plugin handshake, exit check (#1635): re-stat the
	// sentinel now the run has ended. Its mtime must precede the first
	// tool_use this stream observed — a first-event check alone cannot see a
	// sentinel written AFTER a tool already ran (a race the first-event check
	// resolves in the plugin's favor, since nothing had happened yet to
	// gate). Skipped once the first-event check already failed: the marker is
	// already set, and re-deriving the same verdict would only risk masking
	// it with a different one.
	if pluginHandshakeOK && handshakeFailure == "" {
		if err := opencodeplugin.VerifyNotLate(pluginHandshake, firstToolUseAt); err != nil {
			handshakeFailure = openCodePluginHandshakeMarker(err, cmd.Path)
		}
	}
	// Operator install risk, classified (#1635/A11 round 6, narrowed AC1):
	// the watchdog above killed the stage because it produced no output at
	// all within the bound, while its config touched an operator-owned
	// OpenCode directory that did not already satisfy the pin — the known
	// shape of OpenCode's own install waiting on an unreachable registry. A
	// genuine handshake failure is more specific and wins (handshakeFailure
	// == "" guards it); an operator's own Stop is not this and must not be
	// misreported as one (execution.stopRequested guards it — CancelWithGrace
	// sets it before this goroutine barrier is ever reached).
	//
	// The watchdog is not the only way such a stall ends (#1954): its bound
	// is capped by execCtx's own deadline (operatorInstallWaitBound), so
	// when the stage timeout is the shorter of the two both fire at the same
	// instant, and exec.CommandContext's own kill can win — the readers
	// finish, stopOperatorInstallWatchdog closes, and the watchdog returns
	// without ever recording a timeout. The same silent stall is therefore
	// also recognised from the evidence itself, read after the barrier
	// above: no output at all, execCtx ended by its deadline, and the
	// directory still unsatisfied. operatorInstallStallClassified holds the
	// rule and every guard.
	sawOutput := false
	select {
	case <-firstOutput:
		sawOutput = true
	default:
	}
	riskDir := operatorInstallRisk
	if operatorInstallStallClassified(operatorInstallStallEvidence{
		armed:            operatorInstallRisk != "",
		handshakeFailed:  handshakeFailure != "",
		stopRequested:    execution.stopRequested.Load(),
		watchdogTimedOut: operatorInstallTimedOut.Load(),
		sawOutput:        sawOutput,
		execErr:          execCtx.Err(),
		satisfied:        func() bool { return opencodeplugin.OperatorInstallSatisfied(riskDir) },
	}) {
		handshakeFailure = openCodePluginHandshakeMarker(&opencodeplugin.IncompatibleError{
			Reason: fmt.Sprintf(
				"opencode produced no output at all: OpenCode's own @opencode-ai/plugin install into the operator-owned OpenCode config directory %s may be waiting on an unreachable registry. "+
					"Nightgauge never seeds or merges into an operator-owned OpenCode directory (ADR-022 amendment 2026-09-15) — "+
					"pre-warm it online, remove it, or turn off opencode.inherit_user_config. nightgauge/nightgauge#1787 gave a non-inheriting run its own per-run HOME, so this can only happen with opencode.inherit_user_config on",
				operatorInstallRisk,
			),
		}, cmd.Path)
	}
	if handshakeFailure != "" {
		keepStderr([]byte(handshakeFailure))
	}
	if notice := pluginGate.notice(); notice != "" {
		fmt.Fprintf(os.Stderr, "%s: %s\n", stageLabel, notice)
		keepStderr([]byte(notice))
	}
	// The group was killed when the leader exited (#3303, at procgroup.Start).
	err = group.Wait()
	// Signal waitForExit callers (CancelWithGrace/StopExecution) that the
	// process is reaped, THIS function is the one that reaped it — closing
	// immediately after group.Wait() returns, not after the map deletion below,
	// keeps the window a concurrent CancelWithGrace could still be blocked in
	// its own Process.Wait() as short as possible.
	close(execution.done)
	untrackLiveStage(execution)
	// The stage is reaped, so its wall clock stops here, not when its output
	// closed: a child that closes stdout and stderr and keeps running is
	// still bounded (#1652).
	stageBudget.disarm()
	// A stage stopped at a stage budget: check that its whole process group
	// is gone, now the leader is reaped, and end its stderr with the marker
	// the budget-enforcer terminal rule classifies.
	stageBudget.settle(cmd.Process.Pid)
	if notice := stageBudget.notice(); notice != "" {
		fmt.Fprintf(os.Stderr, "%s: %s\n", stageLabel, notice)
		keepStderr([]byte(notice))
	}
	// A stage its own stage timeout stopped ends its stderr with the marker
	// the stage_cap_kill terminal rule classifies (#2171, #2885). Without it
	// the deadline kill left stderr silent and the stage was recorded as
	// `exit -1: <nil>`, a subagent_crash.
	stageTimedOut := false
	if notice := stageTimeoutNotice(stageTimeoutEvidence{
		execErr:     execCtx.Err(),
		parentErr:   ctx.Err(),
		stopped:     execution.stopRequested.Load(),
		otherMarker: handshakeFailure != "" || pluginGate.stopped() || stageBudget.notice() != "" || (costCap != nil && costCap.fired) || retryStopped || streamStalled,
		timeout:     opts.Timeout,
		elapsed:     time.Since(stageStartedAt),
	}); notice != "" {
		stageTimedOut = true
		fmt.Fprintf(os.Stderr, "%s: %s\n", stageLabel, notice)
		keepStderr([]byte(notice))
	}

	// Unregister execution
	m.mu.Lock()
	delete(m.running, execKey)
	m.mu.Unlock()

	// RETRACT THE CHILD (#555), the symmetric half of the publish above and the
	// reason the fix cannot create a false negative.
	//
	// The child has exited. Leaving its pid on disk would hand arm 3 a dead pid
	// that the kernel is free to recycle into an unrelated process, which is the
	// PID-reuse window #534 exists to bound — and here it would span the whole
	// between-stages gap (gates, git, CI waits) instead of one stage. Zero is
	// what is true now, `runstate.ProcessAlive` refuses it before it makes a
	// syscall, and the run is carried through the gap by arm 4's timestamp lease
	// exactly as it was before this change.
	//
	// This runs on EVERY exit path after Wait — clean exit, non-zero exit, and
	// the wait-error return below — because the retraction is about the child
	// being gone, not about how it went. SetStageChild, not SetProcess: the
	// worktree must survive for the failure path that inspects it (#399).
	if opts.Runtime != nil {
		opts.Runtime.SetStageChild(0)
		m.publishStageChild(opts.Repo, opts.Runtime)
	}

	// The stage is reaped: check its binary copy before anything it produced
	// is read (#3688). This is the one point every exit path passes through —
	// a clean exit, a non-zero exit, a timeout and a stop. A copy that changed
	// fails the stage as bin_tamper whatever it exited with, and its output,
	// session database and output file are never read.
	if stageBin != nil {
		if verr := stageBin.Verify(); verr != nil {
			msg := fmt.Sprintf("%s %s: the stage's NIGHTGAUGE_BIN copy %s changed: %v", stageBinTamperMarker, stageBinTamperKind, stageBin.Path(), verr)
			fmt.Fprintf(os.Stderr, "%s: %s\n", stageLabel, msg)
			return nil, errors.New(msg)
		}
	}

	// OpenCode's usage fold reads its subagent sessions into tokenAcc before
	// the result is built from it; the rest of what it learned is applied on
	// top of the result. It runs under ctx rather than execCtx, so a stage
	// that timed out still has its usage read, from the run's root rather
	// than the worktree, and not at all once the operator stopped the stage.
	var openCodeDone *openCodeOutcome
	if openCode != nil {
		exit := openCodeExit{
			bin:        cmd.Path,
			env:        cmd.Env,
			runRoot:    os.TempDir(),
			exitCode:   -1,
			dispatched: openCodeModel,
			stopped:    execution.stopRequested.Load(),
		}
		if runOpts.RunRoot != nil && runOpts.RunRoot.Dir != "" {
			exit.runRoot = runOpts.RunRoot.Dir
			// The stage's tool call evidence goes into the run root, which a
			// failed run's preserve copies before the root is deleted (#3305).
			if err := adapters.AppendOpenCodeToolEvidence(runOpts.RunRoot.Dir,
				openCode.stream.ToolEvidence, openCode.stream.ToolEvidenceDropped); err != nil {
				fmt.Fprintf(os.Stderr, "[opencode] %s#%d %s: could not record its tool call evidence: %v\n",
					opts.Repo, opts.IssueNumber, opts.Stage, err)
			}
		}
		if runOpts.RunRoot != nil {
			exit.endpoints = runOpts.RunRoot.Endpoints
		}
		if cmd.ProcessState != nil {
			exit.exitCode = cmd.ProcessState.ExitCode()
		}
		done := openCode.finish(ctx, exit, tokenAcc)
		openCodeDone = &done
		// The fold added the subagent sessions' usage, which the stream never
		// carried: a stage they took past its cost budget fails too. So does a
		// stage that would otherwise succeed but whose subagent usage was only
		// partly read, since its budget cannot be verified; one the operator
		// stopped read none of it by design and is cancelled, not failed.
		unread := done.partial && !exit.stopped && exit.exitCode == 0 && done.marker == ""
		if costCap.settle(tokenAcc, unread) {
			fmt.Fprintf(os.Stderr, "%s#%d %s: %s\n", opts.Repo, opts.IssueNumber, opts.Stage, costCap.notice())
			keepStderr([]byte(costCap.notice()))
			// A cost-cap trip is its own failure, never a recovered one.
			openCodeDone.recoverableExit = false
		}
	}
	result := runResultFromAccumulator(string(stdoutBuf), string(stderrBuf), tokenAcc, modelTracker)
	result.PluginVersion = pluginGate.version()
	if openCodeDone != nil {
		openCodeDone.apply(result)
		openCodeDone.report(opts)
	}
	// #564: a graceful-stop CLI that traps SIGTERM and exits 0 is otherwise
	// indistinguishable from a healthy stage — ExitCode is 0 and cmd.Wait()
	// returns a nil error either way. execution.stopRequested is the ONLY
	// place that predicate is evaluated (per the issue's single-predicate
	// constraint); every other consumer reads RunResult.Cancelled instead of
	// re-deriving it from ctx.Err() or exit code.
	result.Cancelled = execution.stopRequested.Load()
	result.StageBudgetExceeded = stageBudget.result()
	// The stage-keyed runtime handoff: CompleteStage merges these cache pools
	// into the stage's record by max. The scheduler's runner projection
	// (cliRunResultToStageResult) now also carries CacheReadTokens and
	// CacheCreationTokens on the stage result (#1651), which is what sums
	// feature-dev's sub-sessions and what the exit record and the other
	// result consumers read.
	recordRunResultTokenCounts(opts.Runtime, opts.Stage, result)
	if fb := modelTracker.Fallback; fb != nil {
		result.RefusalFallbackFrom = fb.OriginalModel
		result.RefusalFallbackTo = fb.FallbackModel
		result.RefusalFallbackCategory = fb.RefusalCategory
	}

	if err != nil {
		var exitErr *exec.ExitError
		switch {
		case errors.As(err, &exitErr):
			result.ExitCode = exitErr.ExitCode()
		case stoppedStageExited(result.Cancelled, cmd.ProcessState, err):
			result.ExitCode = cmd.ProcessState.ExitCode()
		default:
			return result, fmt.Errorf("wait: %w", err)
		}
	}
	// A stage stopped at its cost budget failed, even when it exited 0 on the
	// SIGTERM, and so did one its subagents took past it or whose subagent
	// usage was only partly read.
	if costCap != nil && costCap.fired && result.ExitCode == 0 {
		result.ExitCode = 1
	}
	// So did a stage stopped on a provider retry storm (#3305).
	if retryStopped && result.ExitCode == 0 {
		result.ExitCode = 1
	}
	// So did a stage stopped at a stage budget (#1652).
	if result.StageBudgetExceeded != nil && result.ExitCode == 0 {
		result.ExitCode = 1
	}
	// A failed Nightgauge OpenCode plugin handshake (#1635) must fail the
	// stage even when the CLI itself exited 0: the first-event check kills the
	// process group, but a CLI that traps the signal and still exits 0 (or a
	// handshake that only failed at the exit-time late-sentinel recheck,
	// VerifyNotLate, after the process had already exited cleanly) must not
	// read as a successful stage. Before this, only handshakeFailure's marker
	// text reached stderr; ExitCode was never forced, so a run whose plugin
	// never loaded, or loaded late, could still report success (#1635 fix
	// round finding 4).
	if handshakeFailure != "" && result.ExitCode == 0 {
		result.ExitCode = 1
	}
	// As must a Claude stage its plugin gate stopped (#2723), whatever the CLI
	// exited with after the kill.
	if pluginGate.stopped() && result.ExitCode == 0 {
		result.ExitCode = 1
	}
	// So did a stage stopped at its stage timeout, even when it trapped the
	// signal and exited 0 (#2171).
	if stageTimedOut && result.ExitCode == 0 {
		result.ExitCode = 1
	}
	// And a stage the idle-stream watchdog stopped (#2176).
	if streamStalled && result.ExitCode == 0 {
		result.ExitCode = 1
	}

	if opts.Streamer != nil {
		opts.Streamer.OnComplete(*result)
	}

	return result, nil
}

// stageTimeoutMarker is the token the stage_cap_kill terminal rule matches for
// a stage stopped by its own stage timeout (#2171, #2885).
const stageTimeoutMarker = "[stage-timeout]"

// stageTimeoutEvidence is what stageTimeoutNotice decides from, read after the
// stage is reaped.
type stageTimeoutEvidence struct {
	execErr     error // the stage context's own error
	parentErr   error // the caller's context error: its cancel is not the stage timeout
	stopped     bool  // the operator stopped the stage
	otherMarker bool  // a more specific stop (budget, cost cap, handshake) already explains it
	timeout     time.Duration
	elapsed     time.Duration
}

// stageTimeoutNotice returns the failure line for a stage its stage timeout
// stopped, or "" when the stage ended any other way (#2171). Only the stage
// context's own deadline counts: a cancelled parent, an operator stop, or a
// stop another enforcer already marked is not a stage timeout.
func stageTimeoutNotice(e stageTimeoutEvidence) string {
	if !errors.Is(e.execErr, context.DeadlineExceeded) || e.parentErr != nil || e.stopped || e.otherMarker {
		return ""
	}
	return fmt.Sprintf("%s stage stopped at its stage timeout of %s after %s elapsed",
		stageTimeoutMarker, e.timeout, e.elapsed.Round(time.Second))
}

// stoppedStageExited reports whether cmd.Wait's error is only the stop's own
// context cancellation, on a stage the operator stopped whose process has
// been reaped (#1627).
//
// A stop signals the stage's group, waits out its grace, and only then
// cancels the stage's context (StopExecution, CancelWithGrace). When the
// stage traps the SIGTERM and exits 0 while something it started still holds
// its output past the grace, the stage is an unreaped zombie when the context
// is cancelled: os/exec's context watcher signals it, the signal succeeds,
// and cmd.Wait then returns the context's error instead of the exit status it
// reaped. The stage did not fail to be waited for. It was stopped, which
// RunResult.Cancelled already says (#564). Reported as a wait error it was
// lost: the scheduler's runner drops the result on an error return, so the
// operator's stop was classified as the stage's own failure.
func stoppedStageExited(stopped bool, state *os.ProcessState, err error) bool {
	return stopped && state != nil &&
		(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}

// stageStateDir is the directory the run's runtime-{issue}-{runId}.json lives
// in, derived the same way every other writer derives it: the RUN'S TARGET REPO
// (#229/#215), never the launch root. RepoRoot and the scheduler's runRoot
// resolve through the same injected resolver — SetRepoPathResolver installs one
// into both — so the manager writes the file the scheduler already created
// rather than a second copy in another repo.
func (m *Manager) stageStateDir(repo string) (string, error) {
	return pipelineStateDir(m.RepoRoot(repo))
}

// publishStageChild flushes the runtime's CURRENT stage-child fact to the run's
// snapshot so the orphan reconciler's liveness ladder can read it (#555).
//
// PersistExisting, never Persist: the manager is not the snapshot's creator and
// must not become one. Creating a file here would manufacture a reconcilable
// orphan for a run whose owner never persisted anything (a direct RunStage
// caller), and — worse — could re-create a snapshot that a terminal claim had
// already sealed and removed between the spawn and this write, which is
// precisely the resurrection ADR-017 Decision 5 introduced PersistExisting to
// prevent.
//
// Best-effort, exactly like the scheduler's own persists. Three outcomes are
// NORMAL rather than faults and stay silent, or every identity-less/IPC-mode
// dispatch would log twice per stage:
//
//   - no file (os.ErrNotExist): this run has no snapshot to update. Nothing can
//     reap what does not exist, so there is nothing to fix.
//   - sealed (state.ErrRunSealed): the terminal claim already won; the run is
//     over and its file is deliberately gone.
//   - no identity (state.ErrNoRunIdentity): a runtime that cannot name a run has
//     no snapshot filename either.
func (m *Manager) publishStageChild(repo string, runtime *state.RuntimeState) {
	if runtime == nil {
		return
	}
	dir, err := m.stageStateDir(repo)
	if err == nil {
		err = runtime.PersistExisting(dir)
	}
	switch {
	case err == nil,
		errors.Is(err, os.ErrNotExist),
		errors.Is(err, state.ErrRunSealed),
		errors.Is(err, state.ErrNoRunIdentity):
		return
	}
	// Anything else is a real write failure. It is not fatal — the stage runs
	// regardless — but it silently re-opens the false-reap window, so it gets a
	// line that names the consequence rather than just the errno.
	log.Printf("execution: could not publish the stage-child pid for %s#%d (run %s): %v — "+
		"the orphan reconciler's liveness ladder will fall back to the timestamp lease for this stage",
		repo, runtime.IssueNumber, runtime.RunID, err)
}

func runResultFromAccumulator(stdout, stderr string, tokenAcc *TokenAccumulator, modelTracker *ServedModelTracker) *adapters.RunResult {
	cacheCreation5m, cacheCreation1h := tokenAcc.CacheCreationByTTL()
	return &adapters.RunResult{
		Stdout:                stdout,
		Stderr:                stderr,
		InputTokens:           tokenAcc.InputTokens,
		OutputTokens:          tokenAcc.OutputTokens,
		CacheReadTokens:       tokenAcc.CacheRead,
		CacheCreationTokens:   cacheCreation5m + cacheCreation1h,
		CacheCreation5mTokens: cacheCreation5m,
		CacheCreation1hTokens: cacheCreation1h,
		PremiumRequests:       tokenAcc.PremiumRequests,
		ServedModel:           modelTracker.ServedModel,
		PeakStepInputTokens:   tokenAcc.PeakStepInputTokens,
	}
}

func recordRunResultTokenCounts(runtime *state.RuntimeState, stage string, result *adapters.RunResult) {
	if runtime == nil || result == nil {
		return
	}
	runtime.RecordStageTokenCounts(state.PipelineStage(stage), tokens.TokenCounts{
		CacheRead:       result.CacheReadTokens,
		CacheCreation5m: result.CacheCreation5mTokens,
		CacheCreation1h: result.CacheCreation1hTokens,
	})
}

// StopExecution gracefully stops a running execution.
func (m *Manager) StopExecution(repo string, issueNumber int) error {
	execKey := fmt.Sprintf("%s#%d", repo, issueNumber)

	m.mu.Lock()
	execution, ok := m.running[execKey]
	m.mu.Unlock()

	if !ok {
		return fmt.Errorf("no running execution for %s", execKey)
	}

	execution.stopRequested.Store(true)

	// Send SIGTERM first for graceful shutdown
	if execution.Process != nil {
		signalProcessTree(execution.Process, syscall.SIGTERM)

		// Give 5 seconds for graceful shutdown
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()

		select {
		case <-waitForExit(execution):
			// Process exited gracefully
		case <-timer.C:
			// Force kill — the group, not the leader (#1253). SIGKILL runs no
			// trap, so anything the stage spawned outlives a per-pid kill.
			signalProcessTree(execution.Process, syscall.SIGKILL)
		}
	}

	execution.Cancel()
	return nil
}

// waitForExit reports when ex's process has exited, without itself reaping it
// when something else already will.
//
// ex.done, when set, is closed by RunStage's OWN cmd.Wait() (#564) — reuse
// that signal instead of calling ex.Process.Wait() a second time. Two
// concurrent Wait() calls on the same *os.Process both race the kernel
// reaper (os.Process.Wait calls syscall.Wait4 with no dedup across callers,
// go.dev/issue/67642): whichever loses gets ECHILD, not the real exit status.
// For an execution RunStage owns, that loser was reliably cmd.Wait() itself —
// observed locally as `wait: wait: no child processes` on ~40% of runs, which
// would have made this fix's own reported ExitCode/Cancelled shape as
// unreliable as the bug it exists to close.
//
// ex.done is nil for an Execution built outside RunStage (direct-construction
// tests, any future caller with no reaper of its own) — fall back to the
// pre-#564 self-reap so that shape is unaffected.
func waitForExit(ex *Execution) <-chan struct{} {
	if ex.done != nil {
		return ex.done
	}
	done := make(chan struct{})
	go func() {
		_, _ = ex.Process.Wait()
		close(done)
	}()
	return done
}

// ListRunning returns all currently running executions.
func (m *Manager) ListRunning() []ExecutionInfo {
	m.mu.Lock()
	defer m.mu.Unlock()

	var infos []ExecutionInfo
	for _, exec := range m.running {
		info := ExecutionInfo{
			Repo:        exec.Repo,
			IssueNumber: exec.IssueNumber,
		}
		if exec.Runtime != nil {
			info.Stage = string(exec.Runtime.Stage)
			info.Duration = exec.Runtime.TotalDuration()
		}
		if exec.Process != nil {
			info.PID = exec.Process.Pid
		}
		infos = append(infos, info)
	}
	return infos
}

// CancelWithGrace gracefully stops a running execution.
// It sends SIGTERM and waits up to timeout for the process to exit.
// If the process is still running after timeout, it sends SIGKILL (force kill).
// It always calls the execution's context cancel function.
// Returns true if the process exited within the grace period, false if force-killed
// or if no execution was found for key.
func (m *Manager) CancelWithGrace(key string, timeout time.Duration) (bool, error) {
	m.mu.Lock()
	ex, ok := m.running[key]
	m.mu.Unlock()
	if !ok {
		return false, nil
	}

	ex.stopRequested.Store(true)

	graceful := false
	if ex.Process != nil {
		signalProcessTree(ex.Process, syscall.SIGTERM)

		timer := time.NewTimer(timeout)
		defer timer.Stop()

		select {
		case <-waitForExit(ex):
			graceful = true
		case <-timer.C:
			// The grace period expired. SIGKILL cannot be trapped, so a
			// per-pid kill here is precisely when descendants leak (#1253):
			// no shell trap will run to take them down. Kill the group.
			signalProcessTree(ex.Process, syscall.SIGKILL)
		}
	}

	ex.Cancel()
	return graceful, nil
}

// openCodePluginHandshakeMarker renders a failed Nightgauge OpenCode plugin
// handshake check (#1635) as the stage's stderr marker. err is an
// *opencodeplugin.IncompatibleError; its own Error() already carries the bare
// word "adapter_incompatible" the terminalkind table keys on (see
// internal/orchestrator/failure_handler.go's TerminalKindAdapterIncompatible),
// so this only adds the observed `opencode --version`, best-effort, naming
// the binary the handshake failed against.
func openCodePluginHandshakeMarker(err error, ocBinary string) string {
	version := "(unknown)"
	if ocBinary != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if out, verr := exec.CommandContext(ctx, ocBinary, "--version").Output(); verr == nil {
			if v := strings.TrimSpace(string(out)); v != "" {
				version = v
			}
		}
	}
	return fmt.Sprintf("[nightgauge-opencode-plugin] %v (opencode --version: %s)", err, version)
}

// signalProcessTree delivers sig to the stage's whole PROCESS GROUP, falling
// back to the single process otherwise (#1253).
//
// Stages are spawned with Setpgid (see startProcess), which makes the child a
// group leader whose pgid equals its pid, so `kill(-pid, sig)` reaches the
// stage AND everything it spawned. Signalling the bare pid reached only the
// direct child, and every grandchild survived, reparented to PID 1.
//
// The group signal is sent only while proc is unreaped and leads a group other
// than the caller's (leadsForeignGroup, #3443). A reaped leader's pid number
// can be reused under fork load, and kill(-pid) would then reach an unrelated
// group or the caller's own. A reaped leader's surviving group members are
// still group-signalled (orphanedForeignGroup): the kernel never hands out a
// pid that is still in use as a process group ID, so while survivors keep
// the group alive no process can hold that number. Otherwise the bare pid is
// signalled, a no-op once reaped.
//
// Returns whether anything was signalled, so a caller can tell "reaped" from
// "there was nothing to reap".
func signalProcessTree(proc *os.Process, sig syscall.Signal) bool {
	if proc == nil {
		return false
	}
	// Negative pid == "the process group led by pid". Only meaningful because
	// startProcess made the child a group leader, and only while it still is
	// (#3443): once the leader is reaped its pid number can be reused under
	// fork load, and kill(-pid) would then hit whatever group that number now
	// leads. So group-signal only a live process that leads a group other than
	// ours; otherwise signal the pid alone, a no-op once reaped. Refusing our
	// own group is defensive: a live group ID is never reused, so no known path
	// aliases it, and the exit-241 sender is unidentified (#3446).
	if leadsForeignGroup(proc) || orphanedForeignGroup(proc) {
		if err := syscall.Kill(-proc.Pid, sig); err == nil {
			return true
		}
	}
	return proc.Signal(sig) == nil
}

// leadsForeignGroup reports whether proc is unreaped and leads a process
// group that is not the caller's own (#3443).
func leadsForeignGroup(proc *os.Process) bool {
	// pid <= 1 would make kill(-pid) broadcast or hit init's group.
	if proc.Pid <= 1 {
		return false
	}
	if errors.Is(proc.Signal(syscall.Signal(0)), os.ErrProcessDone) {
		return false
	}
	pgid, err := syscall.Getpgid(proc.Pid)
	if err != nil || pgid != proc.Pid {
		return false
	}
	return pgid != syscall.Getpgrp()
}

// orphanedForeignGroup reports whether proc has been reaped but the group it
// led still has members, and that group is not the caller's own (#3443).
// POSIX forbids reusing a pid while a process group with that ID exists, so a
// live process holding proc.Pid means the old group is gone and the number
// was reused: that case is rejected.
func orphanedForeignGroup(proc *os.Process) bool {
	if proc.Pid <= 1 || proc.Pid == syscall.Getpgrp() {
		return false
	}
	if !errors.Is(proc.Signal(syscall.Signal(0)), os.ErrProcessDone) {
		return false
	}
	if syscall.Kill(proc.Pid, 0) == nil {
		return false // the pid number belongs to another process now
	}
	return syscall.Kill(-proc.Pid, 0) == nil
}

// openCodeHandshakeKillWindow bounds killProcessTreeUntilGone's re-signal
// loop. The race it closes resolves within single-digit milliseconds in
// practice (the escaping child is one already mid-fork when the first
// SIGKILL lands, observed 3-8ms after the group's leader emits the
// first stream event this handshake reacts to), so this only needs to be long
// enough that a slow CI host is never mistaken for an unkillable process.
// killProcessTreeUntilGone cannot detect the race resolving and return
// early (see its own doc comment), so every call runs the full window: this
// is a fixed per-failure cost, not a ceiling on the common case.
const openCodeHandshakeKillWindow = 1 * time.Second

// openCodeOperatorInstallWaitBound bounds the operator-install-risk
// watchdog: the longest a dispatch waits — with neither the target directory
// becoming satisfied nor any output at all arriving — before killing the
// stage and classifying it, once its config touches an operator-owned
// OpenCode directory opencodeplugin.OperatorInstallSatisfied reported
// UNSATISFIED at spawn time (#1635/A11 round 6, ADR-022 amendment
// 2026-09-15, narrowed AC1; round 8 correction, same amendment date: a
// directory already satisfied at spawn time never arms this watchdog at
// all — see operatorInstallRisk's own doc comment). A variable, not a
// constant, so a test can shorten it (the same pattern openCodeProbeTimeout
// uses) — and further capped at dispatch time by whatever remains of the
// stage's own context deadline, so this is never the LONGER of the two.
//
// 100s: an UNSATISFIED $HOME/.opencode or OPENCODE_CONFIG_DIR needs OpenCode
// to actually run its own real @opencode-ai/plugin install over the
// network — a genuine registry round trip, not merely a local check — so
// even with a reachable registry this can legitimately take tens of
// seconds. 100s leaves headroom above that intrinsic, legitimate delay so
// narrowed AC1's online case — an operator with a reachable registry,
// exactly as their own OpenCode runs — is not cut short by this bound
// (the watchdog also stands down the moment the directory becomes satisfied,
// well before this bound in that case), while still catching the truly
// unbounded case (ADR-022's amendment records 71s-146.88s waits against an
// UNREACHABLE registry, and an unresolvable one waits far longer than
// that). nightgauge/nightgauge#1787 gave a non-inheriting run its own
// per-run HOME, so $HOME/.opencode is no longer a config directory at all
// for one; this bound now only matters under
// opencode.inherit_user_config, or for OPENCODE_CONFIG_DIR, which that
// setting still leaves pointed at the operator's own.
var openCodeOperatorInstallWaitBound = 100 * time.Second

func operatorInstallWaitBound(
	configured time.Duration,
	deadline time.Time,
	hasDeadline bool,
	now time.Time,
) time.Duration {
	if !hasDeadline {
		return configured
	}
	return min(configured, max(deadline.Sub(now), 0))
}

// operatorInstallStallEvidence is what RunStage knows, once its readers and
// the operator-install-risk watchdog have both finished, about whether a
// stage stalled silently on OpenCode's own install into an operator-owned
// config directory (#1635/A11 round 6; #1954).
type operatorInstallStallEvidence struct {
	// armed: the stage ran with an operator install risk at all.
	armed bool
	// handshakeFailed: a plugin handshake failure was already classified;
	// it is more specific and wins.
	handshakeFailed bool
	// stopRequested: an operator Stop ended the stage; never misreported.
	stopRequested bool
	// watchdogTimedOut: the watchdog's own bound fired and killed the stage.
	watchdogTimedOut bool
	// sawOutput: stdout or stderr produced at least one line.
	sawOutput bool
	// execErr: the stage context's error after the readers finished.
	execErr error
	// satisfied re-checks the operator directory; called only when the
	// cheaper evidence already points at a stall.
	satisfied func() bool
}

// operatorInstallStallClassified decides whether a stage is classified as
// an operator-install stall. The watchdog's own timeout is sufficient. So
// is the race it can lose (#1954): its bound is capped by the stage
// deadline, so when the stage timeout is the shorter bound, the deadline's
// own kill can end the child first and the watchdog stands down without
// recording anything. The deadline path requires the same facts the
// watchdog would have acted on: no output at all, the stage context ended
// by its deadline (not by a caller's cancel), and the directory still
// unsatisfied.
func operatorInstallStallClassified(e operatorInstallStallEvidence) bool {
	if !e.armed || e.handshakeFailed || e.stopRequested {
		return false
	}
	if e.watchdogTimedOut {
		return true
	}
	if e.sawOutput || !errors.Is(e.execErr, context.DeadlineExceeded) {
		return false
	}
	return e.satisfied == nil || !e.satisfied()
}

// openCodeOperatorInstallPollInterval is how often the operator-install-risk
// watchdog re-checks, read-only, whether its target directory has become
// satisfied while it waits (#1635/A11 round 8, ADR-022 amendment
// 2026-09-15). Short enough that a legitimate install completing in the
// background is noticed promptly — an armed watchdog must never cap model
// latency once OpenCode's own install is done — and cheap enough (a handful
// of os.Stat calls) that polling it costs nothing next to the seconds this
// watchdog waits. A variable, not a constant, so a test can shorten it the
// same way openCodeOperatorInstallWaitBound already is.
var openCodeOperatorInstallPollInterval = 1500 * time.Millisecond

// operatorInstallWatchdogEnd names what ended an armed operator-install-risk
// watchdog.
type operatorInstallWatchdogEnd int

const (
	// operatorInstallWatchdogEndNone: the watchdog never armed.
	operatorInstallWatchdogEndNone operatorInstallWatchdogEnd = iota
	// operatorInstallWatchdogEndOutput: the child's first line arrived.
	operatorInstallWatchdogEndOutput
	// operatorInstallWatchdogEndStopped: the readers finished (the child
	// exited or was killed by something else) and RunStage stopped it.
	operatorInstallWatchdogEndStopped
	// operatorInstallWatchdogEndSatisfied: the directory became satisfied.
	operatorInstallWatchdogEndSatisfied
	// operatorInstallWatchdogEndTimedOut: the bound fired and the watchdog
	// killed the stage.
	operatorInstallWatchdogEndTimedOut
)

func (e operatorInstallWatchdogEnd) String() string {
	switch e {
	case operatorInstallWatchdogEndOutput:
		return "output"
	case operatorInstallWatchdogEndStopped:
		return "stopped"
	case operatorInstallWatchdogEndSatisfied:
		return "satisfied"
	case operatorInstallWatchdogEndTimedOut:
		return "timed out"
	}
	return "never armed"
}

// operatorInstallWatchdogObserver is a test seam, nil in production. When
// set, every OpenCode RunStage reports once whether the operator-install-risk
// watchdog armed, the bound it armed with (after the stage-deadline cap), and
// what ended it (#2269). An armed watchdog reports from its own goroutine,
// before RunStage stops waiting for it. Tests assert the mechanism through it
// instead of a wall-clock ceiling over the whole RunStage, which a loaded
// machine can exceed with no watchdog involved at all.
var operatorInstallWatchdogObserver func(armed bool, bound time.Duration, end operatorInstallWatchdogEnd)

// killProcessTreeUntilGone repeatedly signals proc's whole process group
// with SIGKILL, spaced a short interval apart, for the full window — it
// cannot detect the group being gone and return early (see below), so it
// always runs to completion.
//
// A single SIGKILL is not enough for the #1635 plugin-handshake failure path
// on darwin/XNU: opencode's shell leader was observed to fork its first
// tool's child within a few milliseconds of the first stream event this
// handshake check reacts to — i.e. right when the SIGKILL is sent. Linux
// aborts a fork that lands under a pending group-kill signal; XNU does not,
// so the new grandchild can complete its fork AFTER the kernel already
// decided the pending signal had no takers, join the group, and keep
// running — inheriting the stage's stdout, so the manager's stream-reading
// goroutine (and so RunStage) blocks until that process exits on its own
// (#1635 fix round finding 6; reproduced on this darwin development machine
// in roughly one run in three of
// TestOpenCodePluginHandshakeFailureKillsTheStage before this fix — CI runs
// on Linux, where a fork aborts under a pending group signal, so it was
// likely green throughout).
//
// The exit check cannot be "kill(-pgid, 0) returns ESRCH": the stage's own
// process is not reaped until the manager's later cmd.Wait(), so it stays a
// zombie — still a live member of its own process group as far as the
// kernel's signal-delivery bookkeeping is concerned — for the entire time
// this function can run, which means kill(-pgid, 0) never reports ESRCH here
// (observed returning EPERM on darwin instead, well before any deadline).
// So instead this sends a bounded, closely-spaced burst of SIGKILLs: cheap
// and more than enough to catch a fork landing within a few milliseconds of
// the first one, without blocking a non-racing kill on a signal that will
// never arrive.
func killProcessTreeUntilGone(proc *os.Process, window time.Duration) {
	if proc == nil {
		return
	}
	const interval = 15 * time.Millisecond
	deadline := time.Now().Add(window)
	for {
		signalProcessTree(proc, syscall.SIGKILL)
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(interval)
	}
}

// Stop stops a running execution by key (format: "owner/repo#number").
func (m *Manager) Stop(key string) {
	m.mu.Lock()
	ex, ok := m.running[key]
	m.mu.Unlock()
	if !ok {
		return
	}
	if ex.Process != nil {
		signalProcessTree(ex.Process, syscall.SIGTERM)
	}
	ex.Cancel()
}

// Pause sends SIGSTOP to a running execution.
func (m *Manager) Pause(key string) {
	m.mu.Lock()
	ex, ok := m.running[key]
	m.mu.Unlock()
	if !ok {
		return
	}
	if ex.Process != nil {
		signalProcessTree(ex.Process, syscall.SIGSTOP)
	}
}

// Resume sends SIGCONT to a paused execution.
func (m *Manager) Resume(key string) {
	m.mu.Lock()
	ex, ok := m.running[key]
	m.mu.Unlock()
	if !ok {
		return
	}
	if ex.Process != nil {
		signalProcessTree(ex.Process, syscall.SIGCONT)
	}
}

// GetState returns runtime state for an execution, or nil if not found.
func (m *Manager) GetState(key string) interface{} {
	m.mu.Lock()
	ex, ok := m.running[key]
	m.mu.Unlock()
	if !ok {
		return nil
	}
	if ex.Runtime == nil {
		return nil
	}
	return ex.Runtime.Snapshot()
}

// StageOptions holds all parameters for running a pipeline stage.
type StageOptions struct {
	Repo        string
	IssueNumber int
	Stage       string
	SkillPath   string
	ContextFile string
	OutputFile  string
	Model       string
	// Effort is the dispatch envelope's effort half (#581/#606) — see
	// adapters.RunOptions.Effort for the consumption contract.
	Effort       string
	MaxTokens    int
	Timeout      time.Duration
	Runtime      *state.RuntimeState
	Streamer     adapters.OutputStreamer
	AllowedTools []string // Tools allowed for this skill (from SKILL.md frontmatter)
	Prompt       string   // Built prompt to pass via stdin (for Claude adapter)
	MaxTurns     int      // Max conversation turns
	CostBudget   float64  // Max cost in USD
	TargetRepo   string   // Expected repo for skill verification (owner/repo)

	// ProviderEnv threads to adapters.RunOptions.ProviderEnv (#3852): a
	// provider API key the scheduler's provider-key gate granted this stage.
	ProviderEnv map[string]string

	// StageBudgets is pipeline.stage_budgets (#1652): the manager resolves
	// the stage's turn, wall-clock and token ceilings from it and enforces
	// them on the stream. nil means the built-in defaults.
	StageBudgets map[string]config.StageBudget

	// ResumeSessionID threads to adapters.RunOptions.ResumeSessionID — see
	// its doc comment (#1643). Only the opencode adapter consumes it.
	ResumeSessionID string

	// PhaseEventFn is called when a phase:start marker is detected in skill stdout.
	// Arguments: stage name, phase name, index, total.
	PhaseEventFn func(stage, name string, index, total int)
	// PhasePassedFn is called for each phase the run advanced beyond without
	// ever reporting it (#1924). Separate from PhaseEventFn because it is a
	// weaker claim — ordering, not observation — and its records are terminal
	// on arrival rather than a running phase awaiting a close. See
	// state.RuntimeState.PassPhase.
	PhasePassedFn func(stage, name string, index, total int)
}

// buildRunOptions maps the orchestrator-layer StageOptions onto the
// adapter-layer RunOptions for a stage about to be spawned in worktreeDir.
//
// This is the ONE place the two layers meet, extracted from RunStage so the
// mapping is assertable without spawning a process. Anything StageOptions
// carries and this function drops is, by construction, invisible to every
// adapter — which is how the run identity went missing before #370.
func buildRunOptions(opts StageOptions, worktreeDir string) adapters.RunOptions {
	// The run identity is read straight off the runtime StageOptions already
	// carries (ADR-017 step 0) — there is deliberately no parallel
	// StageOptions.RunID scalar to drift from it. A nil Runtime is a real
	// configuration, not an error: the autonomous issue-refine dispatch has no
	// run identity, and its stages must export no NIGHTGAUGE_RUN_ID at all.
	runID := ""
	if opts.Runtime != nil {
		runID = opts.Runtime.RunID
	}

	return adapters.RunOptions{
		SkillPath:       opts.SkillPath,
		WorktreeDir:     worktreeDir,
		ContextFile:     opts.ContextFile,
		OutputFile:      opts.OutputFile,
		IssueNumber:     opts.IssueNumber,
		Repo:            opts.Repo,
		Stage:           opts.Stage,
		Model:           opts.Model,
		Effort:          opts.Effort,
		MaxTokens:       opts.MaxTokens,
		AllowedTools:    opts.AllowedTools,
		Prompt:          opts.Prompt,
		MaxTurns:        opts.MaxTurns,
		CostBudget:      opts.CostBudget,
		TargetRepo:      opts.TargetRepo,
		RunID:           runID,
		ResumeSessionID: opts.ResumeSessionID,
		ProviderEnv:     opts.ProviderEnv,
	}
}

// runKnowledgeDir is the run's canonical knowledge base (#2194): the main
// checkout of the manager's workspace root, which is where the Go pickup path
// scaffolds and stamps knowledge_path (scaffoldKnowledgeAtPickup), resolved
// through git's common dir so a worktree-rooted manager lands there too. With
// no workspace root it is resolved from the stage's worktree instead.
func runKnowledgeDir(workspaceRoot, worktreeDir string) string {
	if workspaceRoot != "" {
		return config.KnowledgeBaseDir(workspaceRoot)
	}
	return config.KnowledgeBaseDir(worktreeDir)
}

// keptSessionEnv are the CLAUDE_* names a stage needs on purpose, so the
// launching-session rule leaves them inherited: the stage's auth, its plugin
// root, the documented thinking escape hatch, the operator's account home and
// the operator's Bedrock or Vertex provider selection.
// The TypeScript twin is KEPT_SESSION_ENV in
// packages/nightgauge/src/utils/launchingSessionEnv.ts; change both together.
var keptSessionEnv = map[string]bool{
	"CLAUDE_CODE_OAUTH_TOKEN":       true,
	"CLAUDE_PLUGIN_ROOT":            true,
	"CLAUDE_CODE_DISABLE_THINKING":  true,
	"CLAUDE_CONFIG_DIR":             true,
	"CLAUDE_CODE_USE_BEDROCK":       true,
	"CLAUDE_CODE_USE_VERTEX":        true,
	"CLAUDE_CODE_SKIP_BEDROCK_AUTH": true,
	"CLAUDE_CODE_SKIP_VERTEX_AUTH":  true,
}

// launchingSessionEnv reports whether a host variable is residue of the Claude
// Code session that launched the editor or the binary (#2848): CLAUDECODE, or
// any CLAUDE_* name outside keptSessionEnv. A stage must not depend on how its
// host was started, so these are never inherited. The rule reads only the name.
// Its TypeScript twin is isLaunchingSessionEnv; change both together.
func launchingSessionEnv(key string) bool {
	if key == "CLAUDECODE" {
		return true
	}
	return strings.HasPrefix(key, "CLAUDE_") && !keptSessionEnv[key]
}

// composeStageEnv builds the environment a stage subprocess actually receives:
// the host environment less the launching session's residue and the variables
// the adapter withholds, plus the adapter's own exports, plus the run-scoped
// exports the manager owns.
//
// Extracted from RunStage for the same reason buildRunOptions was. This env IS
// the interface between this process and the child; inline in a function whose
// next statement spawns a process, it was assertable only by spawning one.
func composeStageEnv(base []string, withhold func(key string) bool, adapterEnv, providerEnv map[string]string, skillPath, runID string) []string {
	// Deterministic Node for the stage subprocess (#3863): a non-interactive
	// spawn does not inherit the login shell's nvm PATH, so resolve Node from
	// the host's nvm `default` alias and prepend it. No-op when node is already
	// on PATH (hosted runners) or unresolvable.
	env, _ := applyNodeResolution(base)
	// Withheld means not inherited: the host's value is removed before the
	// adapter's exports are added, and the decision reads only the name, so no
	// value is read or logged. Removal, not an empty value, because a reader
	// may test presence. The adapter's exports come after, so an export whose
	// name the adapter withholds from the host still arrives.
	// The launching session's residue (#2848) is withheld by the same rule for
	// every adapter, in the same pass.
	kept := env[:0:0]
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		if launchingSessionEnv(key) || (withhold != nil && withhold(key)) {
			continue
		}
		kept = append(kept, kv)
	}
	env = kept
	// Upserted, not appended: an export replaces the host's value of the same
	// name rather than landing beside it with precedence left to the reader.
	// The opencode adapter re-points XDG_CONFIG_HOME, GH_CONFIG_DIR and
	// NIGHTGAUGE_CONFIG_HOME, and a stale inherited copy must not survive.
	for k, v := range adapterEnv {
		env = upsertEnvVar(env, k, v)
	}
	// A provider key the scheduler granted (#3852) comes after the adapter's
	// exports and after the withhold pass: the claude harness withholds the
	// host's ANTHROPIC_* (ADR-023 Decision 7), and the grant must survive it.
	for k, v := range providerEnv {
		env = upsertEnvVar(env, k, v)
	}

	// Export the running binary so skill subprocesses discover it under any
	// adapter via $NIGHTGAUGE_BIN — the skill's PREFLIGHT cascade honors
	// this first, then prepends its dir to PATH for bare `nightgauge …`
	// calls. This removes the need for any VSCode-extension-specific binary
	// path in skills (Issue #4029). Upserted (not appended) so the host value is
	// authoritative — no duplicate NIGHTGAUGE_BIN with OS-dependent
	// precedence if one was inherited. Best-effort: a failure to resolve self
	// never blocks the spawn (the cascade has PATH/repo fallbacks).
	// An adapter that exports its own NIGHTGAUGE_BIN keeps it: the opencode
	// stage's is the manager's per-stage copy of this binary (#3688), and the
	// host path would hand the stage the operator's file instead.
	if _, own := adapterEnv[nightgaugeBinEnv]; !own {
		if self := hostBinaryPath(hostExecutable); self != "" {
			env = upsertEnvVar(env, nightgaugeBinEnv, self)
		}
	}

	// Export the absolute skill directory so agents resolve _includes/_shared
	// supporting files without CWD assumptions or whole-filesystem scans in
	// cross-repo worktrees (#196 — agents previously ran `find / -maxdepth 6`
	// and read stale copies from ~/.codex/skills).
	if skillPath != "" {
		env = upsertEnvVar(env, "NIGHTGAUGE_SKILL_DIR", filepath.Dir(skillPath))
	}

	// Run identity, reconciled against the INHERITED environment rather than
	// merely added to it (ADR-017). nightgauge dispatches nightgauge: a stage
	// subprocess runs under NIGHTGAUGE_RUN_ID=A, and anything it launches — the
	// recursive-dogfood case, a manual per-stage invocation, the autonomous
	// issue-refine CLI dispatch — inherits A. If that inner dispatch has no run
	// identity of its own, leaving A in place books its records under a run it
	// has nothing to do with: identity laundering, the exact class this ADR
	// exists to close. So strip when this dispatch has no identity, and upsert
	// (never bare-append) when it does, so the value that survives is this
	// dispatch's and not the host's.
	if runID != "" {
		env = upsertEnvVar(env, adapters.RunIDEnvVar, runID)
	} else {
		env = removeEnvVar(env, adapters.RunIDEnvVar)
	}

	return env
}

// providerEnvNames returns the variable names of a granted provider
// credential, sorted so the redactor is built in a stable order.
func providerEnvNames(providerEnv map[string]string) []string {
	names := make([]string, 0, len(providerEnv))
	for k := range providerEnv {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// redactedSecretMinLen is the shortest environment value envValueRedactor
// treats as a secret. Every secret it exists for is far longer (the opencode
// server password is 26 characters, a GitHub token 40 or more), and a short
// value, such as a variable set to "1", would redact every occurrence of an
// ordinary string.
const redactedSecretMinLen = 8

// redactSecret is one secret value to remove from captured output, and the
// label its redaction is filed under ("[REDACTED:<label>]").
type redactSecret struct{ value, label string }

// collectEnvSecrets is the secrets envValueRedactor builds a replacer from:
// the value of each variable in names, as env holds it, skipping one too
// short to be a secret (redactedSecretMinLen) or whose name says it holds a
// setting rather than a credential (isProviderSetting).
func collectEnvSecrets(env, names []string) []redactSecret {
	var secrets []redactSecret
	for _, name := range names {
		value, ok := lookupEnvList(env, name)
		if !ok || len(value) < redactedSecretMinLen || isProviderSetting(name) {
			continue
		}
		secrets = append(secrets, redactSecret{value, name})
	}
	return secrets
}

// collectLiteralSecrets is literalValueRedactor's secrets: each value in
// values directly, not looked up from an environment (an adapter's
// RedactedLiterals hook, for a secret that is never an environment variable,
// such as an endpoint's base_url, #1678), labeled generically since the
// value alone carries no name to file it under.
func collectLiteralSecrets(values []string) []redactSecret {
	var secrets []redactSecret
	for _, v := range values {
		if len(v) < redactedSecretMinLen {
			continue
		}
		secrets = append(secrets, redactSecret{v, "endpoint-url"})
	}
	return secrets
}

// buildValueRedactor returns a replacer that swaps each secret's value for
// "[REDACTED:<label>]", or nil when secrets holds nothing worth redacting.
// Each value is matched both as it is and as the content of a JSON string
// (jsonEscaped), because a --format json event escapes a tool's output: a
// value holding a quote or a backslash, such as a JSON service key or a
// query string, is otherwise never found there. Longer forms are matched
// first, so a secret that contains another is replaced whole.
func buildValueRedactor(secrets []redactSecret) *strings.Replacer {
	type form struct{ text, label string }
	var forms []form
	for _, s := range secrets {
		forms = append(forms, form{s.value, s.label})
		if escaped := jsonEscaped(s.value); escaped != s.value {
			forms = append(forms, form{escaped, s.label})
		}
	}
	if len(forms) == 0 {
		return nil
	}
	sort.SliceStable(forms, func(i, j int) bool { return len(forms[i].text) > len(forms[j].text) })
	pairs := make([]string, 0, 2*len(forms))
	for _, f := range forms {
		pairs = append(pairs, f.text, "[REDACTED:"+f.label+"]")
	}
	return strings.NewReplacer(pairs...)
}

// envValueRedactor returns a replacer that swaps the value of each variable
// in names, as env holds it, for "[REDACTED:<name>]", or nil when none of
// them holds a value worth redacting. A variable whose name says it holds a
// setting rather than a credential (isProviderSetting) is not redacted. Each
// value is matched both as it is and as the content of a JSON string
// (jsonEscaped), because a --format json event escapes a tool's output: a
// value holding a quote or a backslash, such as a JSON service key, is
// otherwise never found there. Longer forms are matched first, so a secret
// that contains another is replaced whole.
func envValueRedactor(env, names []string) *strings.Replacer {
	return buildValueRedactor(collectEnvSecrets(env, names))
}

// literalValueRedactor mirrors envValueRedactor for secrets supplied
// directly, not looked up from an environment: an adapter's RedactedLiterals
// hook, for a secret (an endpoint's base_url, ADR-022 § 22, #1678) that is
// never an environment variable.
func literalValueRedactor(values []string) *strings.Replacer {
	return buildValueRedactor(collectLiteralSecrets(values))
}

// isProviderSetting reports whether the variable name holds a provider setting
// rather than a credential: OpenCode's catalog binds a provider's region,
// project, account, host and endpoint to it beside its key (AWS_REGION,
// GOOGLE_VERTEX_PROJECT, DATABRICKS_HOST), and redacting their values would
// strip every "us-east-1", or an organization's name, from a stage's output.
// A name with a credential segment (KEY, APIKEY, TOKEN, SECRET, PASSWORD,
// PASSWD, PAT) is never a setting, so AWS_ACCESS_KEY_ID stays redacted; nor is
// a name of any shape not listed here, so a variable a later catalog adds is
// redacted until it is recognized. GOOGLE_APPLICATION_CREDENTIALS holds the
// path of a credential file, not the credential.
func isProviderSetting(name string) bool {
	segments := strings.Split(name, "_")
	for _, s := range segments {
		switch s {
		case "KEY", "APIKEY", "TOKEN", "SECRET", "PASSWORD", "PASSWD", "PAT":
			return false
		}
	}
	if name == "GOOGLE_APPLICATION_CREDENTIALS" {
		return true
	}
	switch segments[len(segments)-1] {
	case "REGION", "LOCATION", "PROJECT", "ACCOUNT", "HOST", "ENDPOINT", "URL", "NAME", "ID":
		return true
	}
	return false
}

// lookupEnvList returns the value env, a KEY=VALUE list, holds for key: the
// last entry wins, as it does for exec.Cmd.
func lookupEnvList(env []string, key string) (string, bool) {
	prefix := key + "="
	value, found := "", false
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			value, found = strings.TrimPrefix(kv, prefix), true
		}
	}
	return value, found
}

// redactLine applies redact to one line of child output. With no redactor the
// scanner's bytes are returned as they are.
func redactLine(redact *strings.Replacer, line []byte) []byte {
	if redact == nil {
		return line
	}
	return []byte(redact.Replace(string(line)))
}

// CleanupOpenCodeRunRoot deletes the OpenCode per-run root of the run runID
// (ADR-022 § 22), and with it the run's session database, transcripts and
// logs. Every terminal outcome of a run calls it, whatever adapter its stages
// used, because any of them may have run on opencode. A run with no identity
// has no root to delete, and a missing root is not an error.
// adapters.RemoveOpenCodeRunRoot refuses anything that is not a root.
func (m *Manager) CleanupOpenCodeRunRoot(runID string) error {
	if runID == "" {
		return nil
	}
	state, err := layout.StateHome()
	if err != nil {
		return fmt.Errorf("opencode run root: %w", err)
	}
	return adapters.RemoveOpenCodeRunRoot(state, runID)
}

// PreserveOpenCodeRunEvidence keeps a failed run's OpenCode session database
// and logs before its per-run root is deleted (#2171), and returns where they
// went, or "" when there was nothing to keep. A run with no identity has no
// root.
func (m *Manager) PreserveOpenCodeRunEvidence(runID string) (string, error) {
	if runID == "" {
		return "", nil
	}
	state, err := layout.StateHome()
	if err != nil {
		return "", fmt.Errorf("opencode run evidence: %w", err)
	}
	return adapters.PreserveOpenCodeRunEvidence(state, runID, time.Now())
}

// PreserveOpenCodeFailureEvidence is PreserveOpenCodeRunEvidence with its outcome
// logged, naming the path, for a failure that is about to lose its root.
func (m *Manager) PreserveOpenCodeFailureEvidence(runID, label string) {
	dir, err := m.PreserveOpenCodeRunEvidence(runID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[opencode] %s failed; could not preserve its session database and logs: %v\n", label, err)
	}
	if dir != "" {
		fmt.Fprintf(os.Stderr, "[opencode] %s failed; session database and logs preserved at %s\n", label, dir)
	}
}

// ExecutionInfo is a summary of a running execution (safe for serialization).
type ExecutionInfo struct {
	Repo        string        `json:"repo"`
	IssueNumber int           `json:"issueNumber"`
	Stage       string        `json:"stage"`
	PID         int           `json:"pid"`
	Duration    time.Duration `json:"duration"`
}
