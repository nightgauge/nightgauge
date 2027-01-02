package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"path/filepath"

	forgecmd "github.com/nightgauge/nightgauge/cmd/nightgauge/forge"
	workspacecmd "github.com/nightgauge/nightgauge/cmd/nightgauge/workspace"
	"github.com/nightgauge/nightgauge/internal/agentworkspace"
	apipkg "github.com/nightgauge/nightgauge/internal/audit"
	cipkg "github.com/nightgauge/nightgauge/internal/ci"
	"github.com/nightgauge/nightgauge/internal/cloudqueue"
	"github.com/nightgauge/nightgauge/internal/cmd/aggregatefindings"
	"github.com/nightgauge/nightgauge/internal/cmd/batchfailures"
	healthpkg "github.com/nightgauge/nightgauge/internal/cmd/health"
	runstatecmd "github.com/nightgauge/nightgauge/internal/cmd/runstate"
	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/conversation"
	"github.com/nightgauge/nightgauge/internal/conversation/tools"
	"github.com/nightgauge/nightgauge/internal/customfields"
	"github.com/nightgauge/nightgauge/internal/depgraph"
	docspkg "github.com/nightgauge/nightgauge/internal/docs"
	"github.com/nightgauge/nightgauge/internal/doctor"
	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/execution/opencodeplugin"
	"github.com/nightgauge/nightgauge/internal/executionprofile"
	"github.com/nightgauge/nightgauge/internal/focus"
	"github.com/nightgauge/nightgauge/internal/forge"
	"github.com/nightgauge/nightgauge/internal/forge/boardcache"
	forgetypes "github.com/nightgauge/nightgauge/internal/forge/types"
	gitpkg "github.com/nightgauge/nightgauge/internal/git"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/hooks"
	"github.com/nightgauge/nightgauge/internal/intelligence/acparse"
	"github.com/nightgauge/nightgauge/internal/intelligence/batch"
	"github.com/nightgauge/nightgauge/internal/intelligence/changeClassifier"
	"github.com/nightgauge/nightgauge/internal/intelligence/disciplineScore"
	"github.com/nightgauge/nightgauge/internal/intelligence/failure"
	"github.com/nightgauge/nightgauge/internal/intelligence/learning"
	"github.com/nightgauge/nightgauge/internal/intelligence/loopverdicts"
	"github.com/nightgauge/nightgauge/internal/intelligence/routing"
	"github.com/nightgauge/nightgauge/internal/intelligence/suggestions"
	"github.com/nightgauge/nightgauge/internal/intelligence/survival"
	"github.com/nightgauge/nightgauge/internal/intelligence/teams"
	"github.com/nightgauge/nightgauge/internal/intelligence/typeinfer"
	"github.com/nightgauge/nightgauge/internal/ipc"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/logretention"
	"github.com/nightgauge/nightgauge/internal/notifications/inbound"
	"github.com/nightgauge/nightgauge/internal/notifications/inbound/auth"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
	"github.com/nightgauge/nightgauge/internal/pipeline"
	"github.com/nightgauge/nightgauge/internal/platform"
	ibqueue "github.com/nightgauge/nightgauge/internal/queue"
	"github.com/nightgauge/nightgauge/internal/queuewait"
	"github.com/nightgauge/nightgauge/internal/runstate"
	"github.com/nightgauge/nightgauge/internal/scaffold"
	"github.com/nightgauge/nightgauge/internal/scan"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/internal/telemetrynotice"
	"github.com/nightgauge/nightgauge/internal/validation"
	"github.com/nightgauge/nightgauge/pkg/types"
	"github.com/spf13/cobra"
	yaml "gopkg.in/yaml.v3"
)

// version is set at build time via ldflags.
var version = "dev"

// vendor identifies the publishing entity and is embedded in every binary,
// on every platform, whether or not that platform supports code signing.
//
// Avast's clean software guidelines ask that "every executable file should
// contain a vendor identifier". On macOS that is carried by the Developer ID
// code signature, but the linux build is unsigned and so carried no vendor
// attribution at all beyond the Go module path. A linker-injected string
// covers every target uniformly: it is package-level data, present in every
// build of the binary.
//
// Overridable via -X so a downstream rebuild is not forced to claim our name.
var vendor = "Edibu, LLC"

// effectiveVersion preserves the linker-injected release version and falls
// back to Go module build metadata for `go install ...@version` builds.
func effectiveVersion() string {
	if version != "" && version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		return devVersionFromVCS(info.Settings)
	}
	return "dev"
}

// devVersionFromVCS labels a plain `go build` binary (#2201) with the VCS
// revision Go stamps into it, as "dev+<rev12>[-dirty]", so two unstamped
// builds can be told apart. It keeps the "dev" prefix: the build still has no
// release version and doctor must not order it against one.
func devVersionFromVCS(settings []debug.BuildSetting) string {
	var rev string
	dirty := false
	for _, s := range settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		return "dev"
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if dirty {
		rev += "-dirty"
	}
	return "dev+" + rev
}

// Action Center agent-registration bridge cadences (#341). The platform agent
// TTL is 90s; heartbeat well inside it (matching the VSCode extension's 30s
// AgentHeartbeatService). Registration retries every minute so an offline start
// eventually self-heals without hammering the platform.
const (
	attentionRegisterRetryInterval = 60 * time.Second
	attentionHeartbeatInterval     = 30 * time.Second
)

// runAttentionAgentRegistration registers this daemon as a platform agent, then
// wires the Action Center command SSE stream + heartbeat to the platform-assigned
// agent id (NOT the machine id, which is not a registered agent — #341). Until
// registration succeeds the attention sync stays mirror-only (agent_id omitted).
// Both the heartbeat 404 (TTL eviction) and the command stream 404 (agent gone)
// funnel into a single re-register path that swaps the id and restarts the
// stream against the new id. onRegistered sees every successful registration's
// reply, the first and each re-registration; onHeartbeat, when set, runs on
// each heartbeat tick. turns, when set, takes the conversation turn commands
// (#1569), and queueAdds the `queue_add` commands (#2440). Returns when ctx is
// cancelled.
func runAttentionAgentRegistration(
	ctx context.Context,
	reg *platform.AgentRegistrationService,
	attnSync *platform.AttentionSyncService,
	platformClient *platform.Client,
	resolver platform.AttentionResolver,
	relay platform.AgentCommandRelay,
	turns platform.AgentCommandHandler,
	queueAdds platform.AgentCommandHandler,
	onRegistered func(platform.AgentRegistration),
	onConnected func(),
	onHeartbeat func(),
) {
	agentID := registerAttentionAgentWithRetry(ctx, reg, onRegistered)
	if agentID == "" {
		return // ctx cancelled before registration succeeded
	}

	// agentGone funnels a command-stream 404 back to this loop so it shares the
	// heartbeat-404 re-register path. Buffered(1) + a non-blocking send so the
	// stream goroutine never blocks and stale signals coalesce to one.
	agentGone := make(chan struct{}, 1)
	signalGone := func() {
		select {
		case agentGone <- struct{}{}:
		default:
		}
	}

	var pollCancel context.CancelFunc
	startStream := func(id string) {
		var streamCtx context.Context
		streamCtx, pollCancel = context.WithCancel(ctx)
		startAttentionCommandStream(streamCtx, platformClient, resolver, relay, turns, queueAdds, id, signalGone, onConnected)
	}

	// Late-bind the real agent id: subsequent sync pushes carry it, and the
	// watermark clear inside SetAgentID forces one full re-push so the platform
	// backfills agent_id on rows mirrored in mirror-only mode.
	attnSync.SetAgentID(agentID)
	startStream(agentID)
	log.Printf("[nightgauge] Action Center agent registered (agent=%s) — attention sync now carries agent_id; command stream + heartbeat started", agentID)

	// reRegister tears down the current stream, obtains a fresh agent id, rebinds
	// the sync + stream, and drains any stale gone-signal. Returns false only if
	// ctx was cancelled mid-registration (caller should return).
	reRegister := func(reason string) bool {
		log.Printf("[nightgauge] attention agent %s: %s — re-registering", agentID, reason)
		pollCancel()
		newID := registerAttentionAgentWithRetry(ctx, reg, onRegistered)
		if newID == "" {
			return false // ctx cancelled during re-registration
		}
		agentID = newID
		attnSync.SetAgentID(agentID)
		// Drop a stale gone-signal left by the torn-down stream before restarting.
		select {
		case <-agentGone:
		default:
		}
		startStream(agentID)
		log.Printf("[nightgauge] Action Center agent re-registered (agent=%s)", agentID)
		return true
	}

	ticker := time.NewTicker(attentionHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			pollCancel()
			return
		case <-agentGone:
			if !reRegister("command stream reported agent gone (404)") {
				return
			}
		case <-ticker.C:
			if onHeartbeat != nil {
				onHeartbeat()
			}
			err := reg.Heartbeat(ctx, agentID)
			if err == nil {
				continue
			}
			if !errors.Is(err, platform.ErrAgentNotFound) {
				log.Printf("[nightgauge] attention agent heartbeat failed (will retry): %v", err)
				continue
			}
			if !reRegister("heartbeat 404 (TTL eviction)") {
				return
			}
		}
	}
}

// registerAttentionAgentWithRetry attempts registration immediately, then every
// attentionRegisterRetryInterval until it succeeds or ctx is cancelled. Returns
// the platform-assigned agent id, or "" if ctx was cancelled first. The reply
// of the registration that succeeded goes to onRegistered, once.
func registerAttentionAgentWithRetry(ctx context.Context, reg *platform.AgentRegistrationService, onRegistered func(platform.AgentRegistration)) string {
	for {
		info, err := reg.RegisterAgent(ctx)
		if err == nil && info.AgentID != "" {
			if onRegistered != nil {
				onRegistered(info)
			}
			return info.AgentID
		}
		if err != nil {
			log.Printf("[nightgauge] attention agent registration failed (mirror-only; retrying in %s): %v", attentionRegisterRetryInterval, err)
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(attentionRegisterRetryInterval):
		}
	}
}

// startAttentionCommandStream builds a fresh command consumer bound to agentID
// (used for the ack path) and opens the agent-command SSE stream against it. A
// new consumer is built on every (re-)registration so the ack carries the
// current id. onAgentGone is invoked if the stream sees a 404 (agent evicted).
// The two conversation turn types go to turns (#1569) and `queue_add` to
// queueAdds (#2440), and neither is ever relayed; every other command type but
// attention_resolve goes to relay (#2335). onConnected, when set, runs each
// time the stream opens (#2352).
func startAttentionCommandStream(ctx context.Context, platformClient *platform.Client, resolver platform.AttentionResolver, relay platform.AgentCommandRelay, turns, queueAdds platform.AgentCommandHandler, agentID string, onAgentGone func(), onConnected func()) {
	consumer := platform.NewAttentionCommandConsumer(
		resolver, // *ipc.Server implements platform.AttentionResolver
		platform.NewCommandService(platformClient).AcknowledgeAgentCommand,
		agentID,
	).WithRelay(relay).WithTurnHandler(turns).WithQueueAddHandler(queueAdds).WithOnConnected(onConnected)
	platform.StartAttentionCommandStream(ctx, platformClient, consumer, agentID, onAgentGone)
}

// daemonTurnHosts are the conversation turn hosts this daemon started
// (#1569). serve waits for them when it shuts down, so no turn's process
// group outlives the daemon unkilled and unreported.
var daemonTurnHosts struct {
	mu    sync.Mutex
	hosts []*conversation.Host
}

func newDaemonTurnHost(ctx context.Context, cfg conversation.Config) *conversation.Host {
	h := conversation.NewHost(ctx, cfg)
	daemonTurnHosts.mu.Lock()
	daemonTurnHosts.hosts = append(daemonTurnHosts.hosts, h)
	daemonTurnHosts.mu.Unlock()
	return h
}

// waitForDaemonTurnHosts waits, at most d in all, for every turn host's turns
// to stop, which their context ending started.
func waitForDaemonTurnHosts(d time.Duration) {
	daemonTurnHosts.mu.Lock()
	hosts := append([]*conversation.Host(nil), daemonTurnHosts.hosts...)
	daemonTurnHosts.mu.Unlock()
	deadline := time.Now().Add(d)
	for _, h := range hosts {
		if !h.WaitFor(time.Until(deadline)) {
			log.Printf("[nightgauge] conversation turns still stopping at shutdown after %s", d)
			return
		}
	}
}

// relayAgentCommandToExtension hands a command the daemon's agent received,
// and the daemon does not execute, to the extension attached over IPC (#2335).
// The extension runs this workspace's pipelines, so it carries out the
// trigger or verb and acknowledges it under the agent id the platform
// addressed. A daemon with no extension attached executes a `trigger` itself
// (#3586, headlessTriggerRelay), so a trigger never reaches this relay then.
// Every other relayed type still has nobody to hand it to, and expires on the
// platform as it did before.
func relayAgentCommandToExtension(ext eventEmitter) platform.AgentCommandRelay {
	return func(agentID string, cmd platform.PendingCommand) {
		if len(cmd.Frame) == 0 {
			return
		}
		log.Printf("[nightgauge] agent command %s (%s) for agent %s relayed to the extension", cmd.ID, cmd.Type, agentID)
		ext.Emit(ipc.EventAgentCommand, ipc.AgentCommandEvent{AgentID: agentID, Frame: cmd.Frame})
	}
}

// eventEmitter sends an unsolicited event to the extension: *ipc.Server.
type eventEmitter interface {
	Emit(event string, data interface{})
}

// daemonAgentIPC is what the daemon's platform agent needs from the IPC
// server: the single writer that applies an attention_resolve, the event
// channel that relays every other command to the extension, and the status
// that reports what the latest registration was refused (#2372).
// *ipc.Server is all three.
type daemonAgentIPC interface {
	platform.AttentionResolver
	eventEmitter
	SetRefusedWorkspaceWrites([]platform.RefusedWorkspaceWrite)
	// OnSessionToken learns that the extension installed or cleared the
	// signed-in session, which tells the workspace throttle read the served
	// workspace's team (#2352).
	OnSessionToken(fn func())
	// ExecutorAttached and RaiseConversationRunProposal bound a run a
	// conversation turn dispatches (#1894): the extension that executes
	// relayed triggers, and the card a teammate's request becomes.
	ExecutorAttached() bool
	RaiseConversationRunProposal(p ipc.ConversationRunProposal) (string, error)
}

// conversationRunProposals raises a teammate's request for a run as a card
// in this daemon's attention store, for its operator alone to approve
// (#1894).
type conversationRunProposals struct{ ext daemonAgentIPC }

func (p conversationRunProposals) ProposeRun(_ context.Context, r tools.RunProposal) (string, error) {
	return p.ext.RaiseConversationRunProposal(ipc.ConversationRunProposal{
		Owner: r.Owner, Repo: r.Repo, IssueNumber: r.IssueNumber,
		PosterAccountID: r.PosterAccountID, PosterLogin: r.PosterLogin,
		ConversationID: r.ConversationID, TurnID: r.TurnID,
	})
}

// reportRefusedWorkspaceWrites surfaces the workspace writes a registration
// was refused (#2372), once per registration: one log line each, naming the
// workspace and the permission the write needs; the daemon's status
// (platform.status), which each registration replaces; and an event the
// extension shows the operator. The agent registers all the same, so
// without this a developer's repositories silently stay unlinked from the
// team's workspace and every remote trigger for them is refused.
func reportRefusedWorkspaceWrites(status daemonAgentIPC, info platform.AgentRegistration) {
	reports := make([]platform.RefusedWorkspaceWriteReport, 0, len(info.RefusedWorkspaceWrites))
	for _, refused := range info.RefusedWorkspaceWrites {
		log.Printf("[nightgauge] agent registration: %s", refused.Describe())
		reports = append(reports, refused.Report())
	}
	status.SetRefusedWorkspaceWrites(info.RefusedWorkspaceWrites)
	if len(reports) > 0 {
		status.Emit(ipc.EventWorkspaceWritesRefused, ipc.WorkspaceWritesRefusedEvent{Refusals: reports})
	}
}

// runDaemonPlatformAgent is serve's platform agent (#330, #2335): it
// registers the daemon, declaring the workspace it serves and its execution
// profile, then runs the command stream and heartbeat until ctx ends
// (runAttentionAgentRegistration). window is the folders of the VS Code
// window that started the daemon, from agentworkspace.WindowFoldersEnv, or
// nil; the declaration is the extension's for that window when it is set,
// and the one for workspaceRoot otherwise. The daemon answers the
// conversation turns addressed to its workspace itself (#1569), and the
// `queue_add` commands through queueAdds (#2440); every other command it does
// not execute is relayed to the extension over ext.
//
// throttle, when set, follows the platform throttle of the workspace the
// daemon serves (#2352), read from the platform's agent throttle endpoint
// with the daemon's license key and matched by slug and team: after every
// registration, on every `throttle` command (which is still relayed), each
// time the command stream opens, and when the session changes; a read that
// failed is retried on the heartbeat.
func runDaemonPlatformAgent(
	ctx context.Context,
	platformClient *platform.Client,
	attnSync *platform.AttentionSyncService,
	ext daemonAgentIPC,
	version, workspaceRoot string,
	window []string,
	throttle *orchestrator.DispatchThrottle,
	queueAdds platform.AgentCommandHandler,
) {
	served := func() (platform.WorkspaceDeclaration, error) {
		return agentworkspace.ResolveServed(window, workspaceRoot)
	}
	reg := platform.NewAgentRegistrationService(platformClient, version).
		WithExecutionProfile(executionprofile.Advertised(workspaceRoot)).
		// Declare the workspace this daemon serves, the same repos and
		// workspace block the extension declares for it, so workspace
		// presence counts the daemon (#2335).
		WithWorkspace(served).
		// Register as this workspace's own agent, not the machine's: the
		// key derives from workspaceRoot, whose attention store this daemon
		// resolves relayed cards against, so a resolve for a card raised
		// here reaches this daemon and no other on the machine (#1421).
		WithWorkspaceRoot(workspaceRoot)
	relay := relayAgentCommandToExtension(ext)
	// With no extension attached the daemon executes a trigger itself
	// (#3586); an ext that cannot decide one keeps the relay as it is.
	if host, ok := ext.(headlessTriggerHost); ok {
		triggers := newHeadlessTriggers(ctx, platformClient, host, workspaceRoot, served, throttle)
		daemonHeadlessTriggers.add(triggers)
		relay = headlessTriggerRelay(host, triggers.HandleCommand, relay)
	}
	turns := newDaemonTurnHost(ctx, conversation.Config{
		WorkspaceRoot: workspaceRoot,
		Platform:      conversation.NewPlatform(platformClient),
		Executor:      ext,
		Proposals:     conversationRunProposals{ext: ext},
		Owner: conversation.ServedWorkspaceOwner(platformClient.ReadAgentWorkspaceThrottles, func() (string, error) {
			decl, err := served()
			if err != nil || decl.Workspace == nil {
				return "", err
			}
			return decl.Workspace.Slug, nil
		}),
	})
	refreshThrottle := func() {}
	retryThrottle := func() {}
	var agentID atomic.Value // string: the agent the latest registration returned
	agentID.Store("")
	if throttle != nil {
		follower := platform.NewWorkspaceThrottleFollower(
			platformClient.ReadAgentWorkspaceThrottles,
			func() string { return agentID.Load().(string) },
			func() (string, bool, error) {
				decl, err := served()
				if err != nil {
					return "", false, err
				}
				if decl.Workspace == nil {
					return "", false, nil
				}
				return decl.Workspace.Slug, true, nil
			},
			throttle,
		).WithTeam(func(ctx context.Context) (string, bool, error) {
			// The registration names no team, so the platform writes the
			// workspace to the account's default team; only a signed-in
			// session can read which team that is.
			if !platformClient.HasSessionToken() {
				return "", false, nil
			}
			return platformClient.ReadDefaultTeam(ctx)
		})
		refreshThrottle = func() { follower.Refresh(ctx) }
		retryThrottle = func() { follower.RetryIfStale(ctx) }
		ext.OnSessionToken(func() {
			follower.ForgetTeam()
			refreshThrottle()
		})
		relay = refreshThrottleOnCommand(relay, refreshThrottle)
	}
	runAttentionAgentRegistration(ctx, reg, attnSync, platformClient, ext, relay, turns.HandleCommand, queueAdds,
		func(info platform.AgentRegistration) {
			reportRefusedWorkspaceWrites(ext, info)
			agentID.Store(info.AgentID)
			go refreshThrottle()
		},
		refreshThrottle,
		func() { go retryThrottle() })
}

func main() {
	cmd, err := rootCmd().ExecuteC()
	os.Exit(exitCodeFor(os.Stderr, cmd, err))
}

// verdictExit carries a verdict command's exit code out through cobra. The
// command has already written its own output; main only exits with the code.
type verdictExit struct{ code int }

func (e verdictExit) Error() string { return fmt.Sprintf("exit status %d", e.code) }

// couldNotRunAnnotation marks a command whose exit codes are a verdict
// contract in which 1 means "the thing measured failed" (#1691). For such a
// command an error is never a verdict: it means the measurement did not
// happen, so it exits 2 ("could not run") instead of cobra's default 1. That
// covers errors cobra raises before RunE runs (arguments, flags) as well as
// the ones RunE returns. Set it with markCouldNotRunExit.
const couldNotRunAnnotation = "nightgauge.io/could-not-run-exit"

// exitCouldNotRun is the exit code of a verdict command that could not
// measure: the same "not observable yet, wait and re-run" code as NOT-YET.
const exitCouldNotRun = 2

// markCouldNotRunExit opts cmd into the could-not-run exit contract. It also
// silences cobra's own "Error:" line, which exitCodeFor replaces with a
// "could not run:" line.
func markCouldNotRunExit(cmd *cobra.Command) {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[couldNotRunAnnotation] = "true"
	cmd.SilenceErrors = true
}

// oneLine collapses every run of whitespace, newlines included, to one space
// so an error that embeds a pretty-printed API response body still reads as
// the single "could not run:" line the contract promises.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// exitCodeFor maps the command cobra executed and the error it returned to the
// process exit code.
func exitCodeFor(stderr io.Writer, cmd *cobra.Command, err error) int {
	if err == nil {
		return 0
	}
	var ve verdictExit
	if errors.As(err, &ve) {
		return ve.code
	}
	if cmd != nil && cmd.Annotations[couldNotRunAnnotation] == "true" {
		fmt.Fprintf(stderr, "could not run: %s\n", oneLine(err.Error()))
		return exitCouldNotRun
	}
	return 1
}

// getOwnerType reads the --owner-type persistent flag from the root command.
func getOwnerType(cmd *cobra.Command) gh.OwnerType {
	if f := cmd.Root().PersistentFlags().Lookup("owner-type"); f != nil {
		return gh.ParseOwnerType(f.Value.String())
	}
	return gh.OwnerTypeOrg
}

// explicitWorkspaceRoot returns the workspace this invocation was explicitly
// pointed at via --workspace or --workdir, or "" when it was given neither
// (in which case the process cwd is already the right answer).
func explicitWorkspaceRoot(cmd *cobra.Command) string {
	for _, name := range []string{"workspace", "workdir"} {
		f := cmd.Flags().Lookup(name)
		if f == nil || !cmd.Flags().Changed(name) {
			continue
		}
		if v := strings.TrimSpace(f.Value.String()); v != "" {
			return v
		}
	}
	return ""
}

// backfillFlagDefault sets a flag's value from config without marking it
// Changed, so Changed("name") still means the user typed it (#3166). A command
// that does not register the flag is left alone.
func backfillFlagDefault(cmd *cobra.Command, name, value string) {
	f := cmd.Flags().Lookup(name)
	if f == nil {
		return
	}
	_ = f.Value.Set(value) // a config value that fails to parse leaves the default
}

// boardResolvedHook is a test seam: it receives the board a command resolved
// before any GitHub call. A non-nil error aborts the command (#3166).
var boardResolvedHook = func(command string, board int) error { return nil }

// clientFromConfig creates a GitHub client using the full resolution chain.
// There is no argv tier: the root --token flag was removed because a token on
// the command line is visible through `ps` (ADR-024 § 5, #2031).
//  1. On a CI host: GITHUB_TOKEN, then GH_TOKEN, ahead of everything else
//  2. Per-project or per-org token from config (github_auth.token / github_auth.tokens)
//  3. gh auth token --user <user> (from config github_user / github_auth.users) —
//     scoped to the configured identity, never the ambient active account (#3700)
//  4. With no github_user configured: GITHUB_TOKEN env var, then
//     gh auth token (default gh user)
func clientFromConfig() (*gh.Client, error) {
	return clientFromConfigForOwner("")
}

// newClientFromConfigFn is swapped in tests to serve the client from a fake
// forge while the config load in front of it runs for real.
var newClientFromConfigFn = gh.NewClientFromConfig

// clientFromConfigForOwner is clientFromConfig for a command that names its
// target owner: the token resolves for owner, an explicit --owner or the
// owner half of an owner/name --repo, instead of the working directory's
// config owner, which is empty outside a checkout (#2423). An empty owner
// falls back to the config's.
func clientFromConfigForOwner(owner string) (*gh.Client, error) {
	workdir, err := os.Getwd()
	if err != nil {
		return newClientFromConfigFn(nil, owner, "")
	}
	cfg, err := config.Load(workdir)
	if err != nil {
		// Fail closed. A config that exists and was refused — a plaintext
		// credential in a repository tier (#2023), or any other load error —
		// must not quietly become the machine's default gh identity.
		return nil, fmt.Errorf("load config: %w", err)
	}
	if cfg == nil {
		return newClientFromConfigFn(nil, owner, "")
	}
	if owner == "" {
		owner = cfg.Owner
	}
	return newClientFromConfigFn(cfg, owner, "")
}

// exportConfiguredGitHubToken resolves the pipeline's GitHub token via the same
// chain the in-process client uses (config github_auth.token → GITHUB_TOKEN env
// → `gh auth token --user <github_user>`) and exports it as GH_TOKEN and
// GITHUB_TOKEN so deterministic `gh` SUBPROCESSES — post-condition gates,
// recovery/reconcile, board-status updates, and skills that shell out to `gh` —
// authenticate as the configured identity instead of the machine's ambient
// active gh account.
//
// Without this, on a multi-account machine whose active gh account lacks access
// to the target org, every bare `gh` call fails with "Could not resolve to a
// Repository" — producing false-negative post-condition gates and board-status
// failures — even though the in-process client (and PR creation) succeed,
// because they resolve the token via config (#3887).
//
// Returns the exported token, or "" when none resolved (env left untouched, so
// behaviour is unchanged). Single-org note: this exports ONE token (the
// workspace owner's), which is correct for single-org workspaces. Cross-org
// workspaces using per-owner github_auth.tokens still resolve correctly
// in-process via the per-repo client resolver; only their bare-`gh` subprocess
// calls would need a per-owner override, which is out of scope here.
func exportConfiguredGitHubToken(resolver gh.TokenResolver, owner string) string {
	tok, err := gh.ResolveTokenChain(resolver, owner)
	if err != nil || tok == "" {
		return ""
	}
	_ = os.Setenv("GH_TOKEN", tok)
	_ = os.Setenv("GITHUB_TOKEN", tok)
	exportGitHubAppIdentity(resolver, owner, tok)
	return tok
}

// appTokenRefresher starts at most one env refresher per process.
var appTokenRefresher sync.Once

// exportGitHubAppIdentity finishes the export when tok is owner's GitHub App
// installation token (#1955):
//
//   - git subprocesses commit as the App's bot user, when its slug and bot
//     user id are configured and the operator has not set GIT_AUTHOR_* /
//     GIT_COMMITTER_* themselves;
//   - the exported token is re-minted before it expires. An installation token
//     lasts one hour, and the serve daemon's `gh` subprocesses read GH_TOKEN
//     for as long as it runs.
func exportGitHubAppIdentity(resolver gh.TokenResolver, owner, tok string) {
	creds, err := gh.ResolveApp(resolver, owner)
	if err != nil || creds == nil || !strings.HasPrefix(tok, "ghs_") {
		return
	}
	if name, email, ok := creds.CommitIdentity(); ok {
		for k, v := range map[string]string{
			"GIT_AUTHOR_NAME": name, "GIT_AUTHOR_EMAIL": email,
			"GIT_COMMITTER_NAME": name, "GIT_COMMITTER_EMAIL": email,
		} {
			if os.Getenv(k) == "" {
				_ = os.Setenv(k, v)
			}
		}
	}
	appTokenRefresher.Do(func() {
		go func() {
			for {
				wait := time.Minute
				if at, ok := gh.AppTokenExpiry(resolver, owner); ok {
					if d := time.Until(at); d > wait {
						wait = d
					}
				}
				time.Sleep(wait)
				fresh, err := gh.ResolveTokenChain(resolver, owner)
				if err != nil || fresh == "" {
					continue
				}
				_ = os.Setenv("GH_TOKEN", fresh)
				_ = os.Setenv("GITHUB_TOKEN", fresh)
			}
		}()
	})
}

// ownerGitHubUserResolver is the optional interface a resolver implements to
// expose the configured github_user for a SPECIFIC owner (config implements it
// via ResolveGitHubUserForOwner). When present and non-empty, the repo declares
// a deterministic per-repo identity that is authoritative over the ambient env
// token — so maybeExportGitHubToken re-resolves and OVERRIDES a shadowing
// ambient GH_TOKEN/GITHUB_TOKEN rather than deferring to it (#4068).
type ownerGitHubUserResolver interface {
	ResolveGitHubUserForOwner(owner string) string
}

// configuredGitHubUserFor returns the github_user the resolver configures for
// owner, or "" when the resolver doesn't expose one (single-identity repos).
func configuredGitHubUserFor(resolver gh.TokenResolver, owner string) string {
	if ur, ok := resolver.(ownerGitHubUserResolver); ok {
		return ur.ResolveGitHubUserForOwner(owner)
	}
	return ""
}

// maybeExportGitHubToken exports the configured per-repo token (see
// exportConfiguredGitHubToken) for the `gh` subprocesses every subcommand
// spawns. Called from the root PersistentPreRunE so the binary never depends on
// its caller having set GH_TOKEN: it works the same whether launched by the
// VSCode extension, a hook, a skill, or a bare terminal.
//
// Authority rule (#4068):
//   - When the repo configures a specific github_user, that identity is
//     AUTHORITATIVE over the ambient env. We re-resolve (the chain runs
//     `gh auth token --user` with ambient GH_TOKEN/GITHUB_TOKEN stripped) and
//     OVERRIDE a shadowing ambient token — otherwise a wrong-user ambient
//     token silently wins (the Acme-Community → octocat bug).
//   - When NO github_user is configured, the previous behavior holds: an
//     upstream GH_TOKEN (extension/terminal env, skillRunner, guard.sh) wins
//     and we skip the extra resolution on the hot path.
//
// Returns the token it exported, or "" (skipped, or none resolved).
func maybeExportGitHubToken(resolver gh.TokenResolver, owner string) string {
	configuredUser := configuredGitHubUserFor(resolver, owner)
	if configuredUser == "" {
		// Single-identity repo: keep the caller-set token if present.
		if os.Getenv("GH_TOKEN") != "" {
			return ""
		}
		return exportConfiguredGitHubToken(resolver, owner)
	}
	// Configured per-repo identity: override the ambient token. The resolver's
	// github_user-scoped path wins over ambient env (env-stripped resolution),
	// so re-resolving here guarantees `gh` subprocesses act as configuredUser.
	return exportConfiguredGitHubToken(resolver, owner)
}

// wireIdentityChecker loads the workspace config at cwd and, when present,
// attaches the per-repo identity preflight gate to the scheduler (#4068). A
// missing/invalid config or a config with no configured github_user yields a nil
// checker, leaving the gate disabled so single-identity workspaces are
// unaffected. Errors are intentionally swallowed — identity assertion is a
// safety gate, not a hard dependency for scheduler construction.
func wireIdentityChecker(sched *orchestrator.Scheduler, cwd string) {
	cfg, err := config.Load(cwd)
	if err != nil || cfg == nil {
		return
	}
	if ic := orchestrator.NewConfigIdentityChecker(cfg); ic != nil {
		sched.WithIdentityChecker(ic)
	}
}

// enrichError annotates a GitHub API error with retry guidance or auth instructions
// based on the failure classifier. Returns the original error unchanged when no
// enrichment applies (deterministic or unknown errors).
func enrichError(err error) error {
	if err == nil {
		return nil
	}
	clf := failure.NewClassifier()
	class := clf.Classify("cmd", 1, err.Error())
	switch class.Category {
	case failure.CatTransient, failure.CatInfra:
		return fmt.Errorf("%w (transient — wait and retry)", err)
	case failure.CatPermission:
		return fmt.Errorf("%w (auth error — run: gh auth login, or set GITHUB_TOKEN)", err)
	}
	return err
}

// subtractStrings returns a new slice containing the elements of `a` that are
// not present in `b`. Order is preserved; duplicates in `a` are preserved.
func subtractStrings(a, b []string) []string {
	if len(b) == 0 {
		out := make([]string, len(a))
		copy(out, a)
		return out
	}
	exclude := make(map[string]struct{}, len(b))
	for _, s := range b {
		exclude[s] = struct{}{}
	}
	out := make([]string, 0, len(a))
	for _, s := range a {
		if _, skip := exclude[s]; !skip {
			out = append(out, s)
		}
	}
	return out
}

// repoBackfillAnnotation marks a command's --repo flag as eligible for the
// config.yaml DefaultRepo back-fill in PersistentPreRunE. Only commands whose
// --repo flag means "GitHub repository name" (normalized against --owner
// downstream) should opt in via repoNameFlag; commands where --repo is a
// literal owner/name store/API key (attention list/sweep, pr-stage
// create/merge, pipeline backfill) must keep using a bare
// cmd.Flags().StringVar so the config back-fill never touches them (#222).
const repoBackfillAnnotation = "nightgauge/repo-backfill"

// repoNameFlag registers a --repo flag and opts it into the config.yaml
// DefaultRepo back-fill performed by PersistentPreRunE. Use this instead of
// a bare cmd.Flags().StringVar(&repo, "repo", ...) for every subcommand
// where --repo means a bare GitHub repository name.
func repoNameFlag(cmd *cobra.Command, p *string, def, desc string) {
	cmd.Flags().StringVar(p, "repo", def, desc)
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[repoBackfillAnnotation] = "true"
}

// ownerRequiredAnnotation / repoRequiredAnnotation mark a command whose
// --owner (ownerFlag) or --repo (requiredRepoNameFlag) must resolve to a
// concrete value before it runs. Resolution order: explicit flag >
// .nightgauge/config.yaml > the cwd's git origin remote > a clear error.
// There is deliberately no hardcoded default: a "nightgauge" default made
// onboarding verbs run before config.yaml existed silently target the core
// repo (#2198).
const (
	ownerRequiredAnnotation = "nightgauge/owner-required"
	repoRequiredAnnotation  = "nightgauge/repo-required"
)

// ownerFlag registers a --owner flag with no default that PersistentPreRunE
// resolves from config.yaml, then the git origin remote, else errors.
func ownerFlag(cmd *cobra.Command, p *string, desc string) {
	cmd.Flags().StringVar(p, "owner", "", desc+" (default: config.yaml owner, else the git origin remote)")
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[ownerRequiredAnnotation] = "true"
}

// requiredRepoNameFlag is repoNameFlag with no default and a required
// resolution: config.yaml default_repo, then the git origin remote, else an
// error naming the missing flag.
func requiredRepoNameFlag(cmd *cobra.Command, p *string, desc string) {
	repoNameFlag(cmd, p, "", desc+" (default: config.yaml default_repo, else the git origin remote)")
	cmd.Annotations[repoRequiredAnnotation] = "true"
}

// originSlugFn is swapped in tests.
var originSlugFn = gh.OriginSlug

func flagValue(cmd *cobra.Command, name string) (string, bool) {
	f := cmd.Flags().Lookup(name)
	if f == nil {
		return "", false
	}
	return f.Value.String(), true
}

// resolveTargetFlags applies the flag > config > git origin > error chain
// for the --owner/--repo flags of cmd. cfg may be nil (no config.yaml).
func resolveTargetFlags(cmd *cobra.Command, cfg *config.Config, workdir string) error {
	flags := cmd.Flags()
	if cfg != nil {
		// `config init --detect` takes its identity from the remote and refuses
		// --owner, so a configured owner must not read as one the user passed.
		detect := flags.Lookup("detect")
		detecting := detect != nil && detect.Changed
		if !flags.Changed("owner") && cfg.Owner != "" && !detecting {
			_ = flags.Set("owner", cfg.Owner) // cobra flag.Set never errors for known flags
		}
		if !flags.Changed("repo") && cfg.DefaultRepo != "" && cmd.Annotations[repoBackfillAnnotation] == "true" {
			_ = flags.Set("repo", cfg.DefaultRepo)
		}
	}

	missing := func() []string {
		var m []string
		if v, ok := flagValue(cmd, "owner"); ok && v == "" && cmd.Annotations[ownerRequiredAnnotation] == "true" {
			m = append(m, "--owner")
		}
		if v, ok := flagValue(cmd, "repo"); ok && v == "" && cmd.Annotations[repoRequiredAnnotation] == "true" {
			m = append(m, "--repo")
		}
		return m
	}
	if len(missing()) == 0 {
		return nil
	}
	if workdir != "" {
		if o, r, ok := originSlugFn(workdir); ok {
			owner, _ := flagValue(cmd, "owner")
			if owner == "" && cmd.Annotations[ownerRequiredAnnotation] == "true" {
				_ = flags.Set("owner", o)
				owner = o
			}
			// Borrow the origin's repo name only when the owner matches the
			// origin's: pairing another owner with this checkout's name
			// would invent a repository.
			if v, has := flagValue(cmd, "repo"); has && v == "" && cmd.Annotations[repoRequiredAnnotation] == "true" &&
				(owner == "" || strings.EqualFold(owner, o)) {
				_ = flags.Set("repo", r)
			}
		}
	}
	if m := missing(); len(m) > 0 {
		return fmt.Errorf("%s required: not given, not set in .nightgauge/config.yaml, and no GitHub origin remote to infer it from", strings.Join(m, " and "))
	}
	return nil
}

func rootCmd() *cobra.Command {
	// Every platform client this process builds reports this version (#4318).
	platform.SetClientVersion(effectiveVersion())

	root := &cobra.Command{
		Use:   "nightgauge",
		Short: "Nightgauge CLI — AI-powered SDLC pipeline",
		Long:  "Command-line interface for the Nightgauge pipeline. Provides GitHub project board operations, issue management, and IPC server for VSCode integration.",
		// Setting Version makes cobra register the --version flag, so the form
		// nearly every CLI accepts stops erroring with "unknown flag" (#899).
		// The template makes it print exactly what `nightgauge version` prints;
		// cobra's default would say "nightgauge version <v>" instead.
		Version: effectiveVersion(),
	}
	root.SetVersionTemplate("nightgauge {{.Version}}\n")

	// PersistentPreRunE runs before every subcommand and applies config.yaml defaults
	// for --owner, --repo, and --project flags when not explicitly set on the CLI.
	// Errors are silently ignored so missing/invalid config never blocks CLI usage.
	// Note: if a future subcommand adds its own PersistentPreRunE, it must chain
	// this call manually (cobra does not chain PersistentPreRunE automatically).
	root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		// A command told which workspace to act on must bill its GitHub calls
		// to THAT workspace's ledger (#1913). The ledger resolves its relative
		// default path independently, and nothing in this binary ever calls
		// os.Chdir — so without this, `nightgauge serve --workspace X` (and
		// every `--workdir X` invocation) wrote its records against whatever
		// directory the caller happened to be in, or nowhere at all.
		gh.SetAPILedgerWorkspaceRoot(explicitWorkspaceRoot(cmd))

		// The one-time per-clone layout migration (ADR-024 § 15, #2040),
		// before anything reads or writes per-clone data. With the
		// layout-version marker in place it is one file read.
		if layoutAutoMigrateApplies(cmd) {
			autoMigrateLayoutAtCLIStart(cmd)
		}

		// Log retention at CLI start (ADR-024 § 11, #2029): two stats when
		// the last prune is under a day old, a prune otherwise. `serve` runs
		// its own at start and daily, so it is skipped here, as is
		// `logs prune`, whose --dry-run must see the unpruned directory.
		if cmd.Name() != "serve" && cmd.CommandPath() != "nightgauge logs prune" {
			pruneLogsAtCLIStart(cmd)
		}

		workdir, err := os.Getwd()
		if err != nil {
			workdir = ""
		}
		var cfg *config.Config
		if workdir != "" {
			if c, lerr := config.Load(workdir); lerr == nil {
				cfg = c
			}
		}
		// flag > config.yaml > git origin > error (#2198).
		if err := resolveTargetFlags(cmd, cfg, workdir); err != nil {
			return err
		}
		if cfg == nil {
			return nil
		}
		// Backfill through Value.Set, not FlagSet.Set: FlagSet.Set marks the
		// flag Changed, and a backfilled board then reads as a user-typed
		// --project, so `--repo <sibling>` resolved to the local board (#3166).
		// Changed must keep meaning "the user supplied it".
		if !cmd.Flags().Changed("project") && cfg.ProjectNumber != 0 {
			backfillFlagDefault(cmd, "project", fmt.Sprintf("%d", cfg.ProjectNumber))
		}
		if !cmd.Flags().Changed("owner-type") && cfg.OwnerType != "" {
			backfillFlagDefault(cmd, "owner-type", cfg.OwnerType)
		}
		// Per-repo GitHub identity: export the configured (github_user-scoped)
		// token as GH_TOKEN/GITHUB_TOKEN so every `gh` subprocess this command
		// spawns authenticates as the repo's configured user, never the machine's
		// ambient active gh account. Guarded so a caller-set GH_TOKEN wins. This is
		// what makes a one-off subcommand (forge/project/hook) self-sufficient
		// without relying on a hook or skill to export the token first.
		maybeExportGitHubToken(cfg, cfg.Owner)
		return nil
	}

	// Global --owner-type flag inherited by all subcommands.
	// Defaults to "org"; set to "user" for user-owned GitHub project boards.
	root.PersistentFlags().String("owner-type", "org", "GitHub owner type: org or user")

	// No --token flag: a credential on argv is visible through `ps`
	// (ADR-024 § 5, #2031). The token comes from the resolution chain in
	// clientFromConfig; for a one-shot override, set GITHUB_TOKEN or GH_TOKEN.

	root.AddCommand(
		adapterCmd(),
		opencodeCmd(),
		backlogCmd(),
		capabilitiesCmd(),
		boardCmd(),
		issueCmd(),
		epicCmd(),
		labelCmd(),
		projectCmd(),
		prCmd(),
		prePushCmd(),
		ciCmd(),
		gitCmd(),
		runCmd(),
		evalCmd(),
		queueCmd(),
		statusCmd(),
		versionCmd(),
		serveCmd(),
		setupCmd(),
		healthCmd(),
		costCmd(),
		hookCmd(),
		skillsCmd(),
		carefulCmd(),
		learnCmd(),
		suggestCmd(),
		failureCmd(),
		teamsCmd(),
		validateCmd(),
		auditCmd(),
		depgraphCmd(),
		autonomousCmd(),
		focusCmd(),
		intelligenceCmd(),
		outcomeCmd(),
		authCmd(),
		repoCmd(),
		survivalCmd(),
		forgecmd.Cmd(),
		workspacecmd.Cmd(),
		doctorCmd(),
		sizeCmd(),
		sizeGateCmd(),
		baselineGateCmd(),
		depsGateCmd(),
		scopeDriftGateCmd(),
		versionDowngradeCmd(),
		knowledgeCmd(),
		spikeCmd(),
		followupCmd(),
		discoveredWorkCmd(),
		findingCmd(),
		cleanupCmd(),
		worktreeCmd(),
		stashCmd(),
		wipCmd(),
		handoffCmd(),
		nextCmd(),
		programCmd(),
		configCmd(),
		scanCmd(),
		preflightCmd(),
		skillCmd(),
		pipelineCmd(),
		logsCmd(),
		layoutCmd(),
		exitRecordsCmd(),
		traceCmd(),
		attentionCmd(),
		inquiryCmd(),
		budgetStatsCmd(),
		apiUsageCmd(),
		docsCmd(),
		buildCmd(),
		e2eCmd(),
		formatCmd(),
		gateCmd(),
		reviewCmd(),
		triageCmd(),
		prStageCmd(),
		phaseCmd(),
		groundCmd(),
		approvalGateCmd(),
		disciplineScoreCmd(),
		integrationCmd(),
		releaseCmd(),
		blogWatchCmd(),
		modelWatchCmd(),
		testCmd(),
		modernizeCmd(),
	)

	return root
}

// --- board command ---

func boardCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "board",
		Short: "Project board operations",
	}
	cmd.AddCommand(boardListCmd())
	return cmd
}

func boardListCmd() *cobra.Command {
	var (
		owner         string
		projectNumber int
		status        string
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List project board items",
		Example: `  nightgauge board list --status Ready
  nightgauge board list --status "In Progress" --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			svc := gh.NewBoardService(client, owner, projectNumber, getOwnerType(cmd))
			items, err := svc.ListItems(cmd.Context(), status)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(items)
			}

			if len(items) == 0 {
				fmt.Println("No items found.")
				return nil
			}

			for _, item := range items {
				icon := "·"
				if item.IsPR {
					icon = "PR"
				}
				fmt.Printf("[%s] #%-5d %-12s %-4s %s (%s)\n",
					icon, item.Number, item.Status, item.Priority, item.Title, item.Repo)
			}
			fmt.Printf("\nTotal: %d items\n", len(items))
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().StringVar(&status, "status", "", "Filter by status (e.g. Ready, 'In Progress')")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")

	return cmd
}

// --- issue command ---

func issueCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "issue",
		Short: "Issue operations",
	}
	cmd.AddCommand(
		issueViewCmd(),
		issueListCmd(),
		issueCreateCmd(),
		issueCloseCmd(),
		issueEditCmd(),
		issueSyncLabelsCmd(),
		issueCreateSubCmd(),
		issueLinkSubCmd(),
		issueAddBlockedByCmd(),
		issueRemoveBlockedByCmd(),
		issueRouteCmd(),
		issueInferTypeCmd(),
		issueAcCheckCmd(),
		issueAcMarkCmd(),
		issueListUnrefinedCmd(),
		issueMarkRefinedCmd(),
		issueHasLabelCmd(),
		issueExtractTargetsCmd(),
		issueCheckOwnershipCmd(),
		issuePartialDeliveryCmd(),
		issueOperatorRevisionCmd(),
		issuePartialNoOpCmd(),
	)
	return cmd
}

func issueExtractTargetsCmd() *cobra.Command {
	var (
		bodyFile   string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "extract-targets",
		Short: "Extract predicted change-target files from an issue body (stdin or --body-file)",
		Long: `Deterministically extract the CHANGE-TARGET files an issue body declares or
implies — the single shared implementation behind the epic wave planner and
the issue-create/issue-audit oversized-scope gates (#79).

Resolution order:
  1. An explicit file_ownership list in the nightgauge:dependency-metadata
     comment block wins outright ("declared") — citations cannot re-widen a
     declared scope.
  2. Otherwise targets are inferred from prose ("inferred") with markdown
     links stripped first: a linked file is a citation (evidence, a spike
     doc), not a declaration of intent to edit.`,
		Args: cobra.NoArgs,
		Example: `  printf '%s' "$ISSUE_BODY" | nightgauge issue extract-targets --json
  nightgauge issue extract-targets --body-file /tmp/body.md`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var (
				data []byte
				err  error
			)
			if bodyFile != "" && bodyFile != "-" {
				data, err = os.ReadFile(bodyFile)
			} else {
				data, err = io.ReadAll(cmd.InOrStdin())
			}
			if err != nil {
				return fmt.Errorf("read issue body: %w", err)
			}

			files, source := teams.ExtractTargetFilesDetailed(string(data))
			if files == nil {
				files = []string{}
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"targets": files,
					"count":   len(files),
					"source":  source,
				})
			}
			for _, f := range files {
				fmt.Println(f)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&bodyFile, "body-file", "", "Read the issue body from a file instead of stdin (- = stdin)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON {targets, count, source}")
	return cmd
}

// issueCheckOwnershipCmd verifies an issue's declared file_ownership set
// against its acceptance criteria (#561). Findings never change the exit
// code — the caller (issue-audit WARNING, issue-create promotion gate)
// decides severity, matching extract-targets.
func issueCheckOwnershipCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		bodyFile   string
		workdir    string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "check-ownership [number]",
		Short: "Check an issue's declared file_ownership against its acceptance criteria",
		Long: `Deterministically verify the file_ownership set in an issue's
nightgauge:dependency-metadata block against its acceptance criteria (#561).
Each finding is FILE_OWNERSHIP_UNSUBSTANTIATED with one rule:

  test-missing      an AC requires a test; no declared path is or has a test
  generated-mirror  a declared path is generated; the finding names the canonical
  path-missing      a declared path does not exist and no AC says to create it

A body without a declared set is a no-op. With a number the body is fetched
from the forge; otherwise it is read from stdin or --body-file. Paths are
resolved against --workdir. Findings never change the exit code.`,
		Args: cobra.MaximumNArgs(1),
		Example: `  nightgauge issue check-ownership 536 --json
  printf '%s' "$ISSUE_BODY" | nightgauge issue check-ownership --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			var (
				body   string
				number int
			)
			if len(args) == 1 {
				if _, err := fmt.Sscanf(args[0], "%d", &number); err != nil {
					return fmt.Errorf("invalid issue number: %s", args[0])
				}
				client, err := clientFromConfig()
				if err != nil {
					return err
				}
				ownerPart, repoPart := splitRepo(owner, repo)
				issue, err := gh.NewIssueService(client).GetIssue(cmd.Context(), ownerPart, repoPart, number)
				if err != nil {
					return fmt.Errorf("get issue #%d in %s/%s: %w", number, ownerPart, repoPart, enrichError(err))
				}
				body = issue.Body
			} else {
				var (
					data []byte
					err  error
				)
				if bodyFile != "" && bodyFile != "-" {
					data, err = os.ReadFile(bodyFile)
				} else {
					data, err = io.ReadAll(cmd.InOrStdin())
				}
				if err != nil {
					return fmt.Errorf("read issue body: %w", err)
				}
				body = string(data)
			}

			exists := func(p string) bool {
				// Paths come from an untrusted issue body: never stat outside the repo.
				if !filepath.IsLocal(filepath.FromSlash(p)) {
					return false
				}
				_, err := os.Stat(filepath.Join(workdir, filepath.FromSlash(p)))
				return err == nil
			}
			declared, source := teams.ExtractTargetFilesDetailed(body)
			if source != "declared" {
				declared = []string{}
			}
			findings := teams.CheckFileOwnership(body, exists)
			if findings == nil {
				findings = []teams.OwnershipFinding{}
			}

			if outputJSON {
				out := map[string]interface{}{
					"source":   source,
					"declared": declared,
					"findings": findings,
					"count":    len(findings),
				}
				if number > 0 {
					out["issue"] = number
				}
				return printJSON(out)
			}
			for _, f := range findings {
				target := f.Path
				if target == "" {
					target = "(set)"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s %s %s: %s\n", f.Type, f.Rule, target, f.Reason)
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	repoNameFlag(cmd, &repo, "", "Repository name (when fetching by number)")
	cmd.Flags().StringVar(&bodyFile, "body-file", "", "Read the issue body from a file instead of stdin (- = stdin)")
	cmd.Flags().StringVar(&workdir, "workdir", ".", "Repository root that declared paths resolve against")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON {issue, source, declared, findings, count}")
	return cmd
}

func issueViewCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "view [number]",
		Short: "View an issue with sub-issues and blocking relationships",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			number := 0
			if _, err := fmt.Sscanf(args[0], "%d", &number); err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewIssueService(client)
			issue, err := svc.GetIssue(cmd.Context(), ownerPart, repoPart, number)
			if err != nil {
				return fmt.Errorf("get issue #%d in %s/%s: %w", number, ownerPart, repoPart, enrichError(err))
			}

			if outputJSON {
				return printJSON(issue)
			}

			fmt.Printf("#%d %s [%s]\n", issue.Number, issue.Title, issue.State)
			if len(issue.Labels) > 0 {
				fmt.Printf("Labels: %s\n", strings.Join(issue.Labels, ", "))
			}
			if len(issue.Assignees) > 0 {
				fmt.Printf("Assignees: %s\n", strings.Join(issue.Assignees, ", "))
			}
			if issue.ParentIssueID != "" {
				fmt.Printf("Parent: %s\n", issue.ParentIssueID)
			}

			if len(issue.SubIssues) > 0 {
				fmt.Printf("\nSub-issues (%d):\n", len(issue.SubIssues))
				for _, si := range issue.SubIssues {
					state := "[ ]"
					if strings.EqualFold(si.State, "CLOSED") {
						state = "[x]"
					}
					fmt.Printf("  %s #%d %s (%s)\n", state, si.Number, si.Title, si.Repo)
				}
			}

			if len(issue.BlockedBy) > 0 {
				fmt.Printf("\nBlocked by:\n")
				for _, b := range issue.BlockedBy {
					fmt.Printf("  #%d %s [%s] (%s)\n", b.Number, b.Title, b.State, b.Repo)
				}
			}
			if len(issue.Blocking) > 0 {
				fmt.Printf("\nBlocking:\n")
				for _, b := range issue.Blocking {
					fmt.Printf("  #%d %s [%s] (%s)\n", b.Number, b.Title, b.State, b.Repo)
				}
			}

			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository name")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func issueListCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		epic       int
		search     string
		limit      int
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List issues, optionally filtered by epic or search query",
		Example: `  nightgauge issue list --epic 1503
  nightgauge issue list --repo acme-platform
  nightgauge issue list --search "migrate gh cli" --limit 5`,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewIssueService(client)

			if epic > 0 {
				progress, err := svc.GetEpicProgressByNumber(cmd.Context(), ownerPart, repoPart, epic)
				if err != nil {
					return err
				}
				if outputJSON {
					return printJSON(progress)
				}
				fmt.Printf("Epic #%d: %s (%.0f%% complete — %d/%d)\n",
					progress.Number, progress.Title, progress.PercentComplete, progress.Closed, progress.Total)
				for _, si := range progress.SubIssues {
					state := "[ ]"
					if strings.EqualFold(si.State, "CLOSED") {
						state = "[x]"
					}
					fmt.Printf("  %s #%d %s (%s)\n", state, si.Number, si.Title, si.Repo)
				}
				return nil
			}

			if search != "" {
				issues, err := svc.SearchIssues(cmd.Context(), ownerPart, repoPart, search, limit)
				if err != nil {
					return err
				}
				if outputJSON {
					return printJSON(issues)
				}
				for _, issue := range issues {
					labels := ""
					if len(issue.Labels) > 0 {
						labels = " [" + strings.Join(issue.Labels, ", ") + "]"
					}
					fmt.Printf("#%-5d %s%s\n", issue.Number, issue.Title, labels)
				}
				fmt.Printf("\nFound: %d issues\n", len(issues))
				return nil
			}

			issues, err := svc.ListIssues(cmd.Context(), ownerPart, repoPart, nil)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(issues)
			}

			for _, issue := range issues {
				fmt.Printf("#%-5d %s\n", issue.Number, issue.Title)
			}
			fmt.Printf("\nTotal: %d issues\n", len(issues))
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository name")
	cmd.Flags().IntVar(&epic, "epic", 0, "Filter by epic issue number")
	cmd.Flags().StringVar(&search, "search", "", "Search issues by keyword")
	cmd.Flags().IntVar(&limit, "limit", 10, "Max results for search (default 10)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// resolveLabelNames turns the label NAMES a caller wrote into the node IDs the
// create mutations take, returning the canonical labels so the caller can
// report exactly what it applied.
//
// Names are the only form a human, a skill or an issue template ever produces
// (`--labels "type:bug,component:sdk"`). Before #1214 both create verbs
// documented and consumed node IDs, so every documented invocation — including
// the issue-create skill's own worked examples — failed with `Could not resolve
// to a node with the global id of 'type:bug'`, and agents fell back to
// `gh issue create`, bypassing the deterministic path the skill mandates.
//
// The lookup runs BEFORE the create mutation, so an unknown name creates
// nothing: a half-labelled issue that reports success is worse than a refusal,
// because the missing label is what the board syncs on.
func resolveLabelNames(ctx context.Context, client *gh.Client, owner, repo string, names []string) ([]*gh.Label, []string, error) {
	labels, err := gh.NewLabelService(client, owner, repo).ResolveNames(ctx, names)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]string, len(labels))
	for i, l := range labels {
		ids[i] = l.ID
	}
	return labels, ids, nil
}

func issueCloseCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		prNumber   int
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "close [number]",
		Short: "Close an issue",
		Long: `Close an issue.

With --pr, read the merged PR's body first: a PR that references the issue
without a closing keyword (Refs #N) delivered only part of it, so the issue is
left open for the post-merge hook to return to Ready (#2674).`,
		Args: cobra.ExactArgs(1),
		Example: `  nightgauge issue close 42
  nightgauge issue close 42 --pr 77
  nightgauge issue close 42 --repo nightgauge/other-repo`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)

			if prNumber > 0 {
				merge, err := gh.NewPRService(client).GetPRMergeInfo(cmd.Context(), ownerPart, repoPart, prNumber)
				if err != nil {
					return fmt.Errorf("read PR #%d before closing #%d: %w", prNumber, number, err)
				}
				if skip, reason := issueCloseSkipReason(merge.Body, ownerPart+"/"+repoPart, number); skip {
					if outputJSON {
						return printJSON(map[string]interface{}{
							"issueNumber": number,
							"result":      "skipped",
							"reason":      reason,
							"pr":          prNumber,
						})
					}
					fmt.Printf("Skipped closing #%d: PR #%d references it with Refs, not a closing keyword; "+
						"the post-merge hook keeps it open and returns it to Ready\n", number, prNumber)
					return nil
				}
			}

			svc := gh.NewIssueService(client)

			issue, err := svc.GetIssueWithRelations(cmd.Context(), ownerPart, repoPart, number, gh.NoRelations)
			if err != nil {
				return err
			}

			if err := svc.CloseIssue(cmd.Context(), issue.NodeID); err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"issueNumber": number,
					"result":      "closed",
				})
			}

			fmt.Printf("Closed #%d\n", number)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&prNumber, "pr", 0, "Merged PR number; skip the close when its body only references the issue")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// issueCloseSkipReason decides whether `issue close --pr` leaves the issue
// open: a PR body that names it without a closing keyword is a partial
// delivery (#2595, #2674). The predicate is the post-merge hook's own.
func issueCloseSkipReason(body, repo string, number int) (bool, string) {
	if hooks.IsPartialDelivery(body, repo, number) {
		return true, "partial_delivery"
	}
	return false, ""
}

func issueEditCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		body       string
		appendBody string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "edit [number]",
		Short: "Edit an issue (update body)",
		Args:  cobra.ExactArgs(1),
		Example: `  nightgauge issue edit 42 --body "new full body"
  nightgauge issue edit 42 --append-body "\n\n> Knowledge: path/to/knowledge"`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}

			if body == "" && appendBody == "" {
				return fmt.Errorf("--body or --append-body is required")
			}
			if body != "" && appendBody != "" {
				return fmt.Errorf("--body and --append-body are mutually exclusive")
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewIssueService(client)

			// Fetch the issue to get node ID (and existing body for append)
			issue, err := svc.GetIssueWithRelations(cmd.Context(), ownerPart, repoPart, number, gh.NoRelations)
			if err != nil {
				return err
			}

			newBody := body
			if appendBody != "" {
				newBody = issue.Body + appendBody
			}

			updated, err := svc.EditIssue(cmd.Context(), issue.NodeID, newBody)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(updated)
			}

			fmt.Printf("Updated #%d: %s\n", updated.Number, updated.Title)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().StringVar(&body, "body", "", "Replace issue body with this content")
	cmd.Flags().StringVar(&appendBody, "append-body", "", "Append to existing issue body")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func issueSyncLabelsCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "sync-labels [number] [status-label]",
		Short: "Atomic status label swap (removes old status:* labels, adds new one)",
		Args:  cobra.ExactArgs(2),
		Example: `  nightgauge issue sync-labels 103 in-progress
  nightgauge issue sync-labels 103 done`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}
			statusLabel := args[1]

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewIssueService(client)
			if err := svc.SyncStatusLabel(cmd.Context(), ownerPart, repoPart, number, statusLabel); err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"issueNumber": number,
					"status":      statusLabel,
					"result":      "synced",
				})
			}

			fmt.Printf("Synced #%d labels → status:%s\n", number, statusLabel)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func issueCreateSubCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		title         string
		body          string
		labels        []string
		projectNumber int
		blockedBy     string
		dependsOn     string
		wave          int
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "create-sub [parent-number]",
		Short: "Create and link a sub-issue under a parent (adds to project board)",
		Args:  cobra.ExactArgs(1),
		Example: `  nightgauge issue create-sub 1543 --title "New sub-issue" --body "Details"
  nightgauge issue create-sub 295 --title "Sub-task" --labels type:feature --project 3
  nightgauge issue create-sub 295 --title "Sub-task" --blocked-by 280,290
  nightgauge issue create-sub 295 --title "Sub-task" --wave 2 --depends-on 280,290`,
		RunE: func(cmd *cobra.Command, args []string) error {
			parentNumber, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid parent issue number: %s", args[0])
			}
			if title == "" {
				return fmt.Errorf("--title is required")
			}

			// Embed wave annotation in body when --wave is provided
			if wave > 0 {
				waveAnnotation := fmt.Sprintf("(Wave %d)", wave)
				if body != "" {
					body = body + "\n\n" + waveAnnotation
				} else {
					body = waveAnnotation
				}
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)

			// Resolve names to IDs first — before the create, the sub-issue
			// link and the board sync, none of which are undone on failure.
			resolved, labelIDs, err := resolveLabelNames(cmd.Context(), client, ownerPart, repoPart, labels)
			if err != nil {
				return err
			}

			svc := gh.NewIssueService(client)

			var projectSvc *gh.ProjectService
			if projectNumber > 0 {
				projectSvc = gh.NewProjectService(client, ownerPart, projectNumber)
			}

			issue, err := svc.CreateSubIssue(cmd.Context(), ownerPart, repoPart, parentNumber, title, body, labelIDs, projectSvc)
			if err != nil {
				return err
			}
			for _, l := range resolved {
				issue.Labels = append(issue.Labels, l.Name)
			}

			// Merge --blocked-by and --depends-on into a single blocker list.
			// Both flags create addBlockedBy relationships; --depends-on expresses
			// ordering intent while --blocked-by is the existing mechanical flag.
			var allBlockers []string
			if blockedBy != "" {
				allBlockers = append(allBlockers, strings.Split(blockedBy, ",")...)
			}
			if dependsOn != "" {
				allBlockers = append(allBlockers, strings.Split(dependsOn, ",")...)
			}

			if len(allBlockers) > 0 {
				var blockerErrors []string
				for _, raw := range allBlockers {
					raw = strings.TrimSpace(raw)
					if raw == "" {
						continue
					}
					blockerNumber, parseErr := strconv.Atoi(raw)
					if parseErr != nil {
						blockerErrors = append(blockerErrors, fmt.Sprintf("%s (invalid number)", raw))
						continue
					}
					// No GetIssue here: the endpoint takes the blocked
					// issue's number and resolves the blocker's database id
					// itself, so an absent blocker surfaces from the write
					// rather than from a read made to anticipate it.
					if addErr := svc.AddBlockedBy(cmd.Context(),
						forge.IssueRef{Owner: ownerPart, Repo: repoPart, Number: issue.Number},
						forge.IssueRef{Owner: ownerPart, Repo: repoPart, Number: blockerNumber},
					); addErr != nil {
						blockerErrors = append(blockerErrors, fmt.Sprintf("#%d (%v)", blockerNumber, addErr))
					}
				}
				if len(blockerErrors) > 0 {
					return fmt.Errorf("issue #%d created and linked, but failed to add some blockers: %s",
						issue.Number, strings.Join(blockerErrors, "; "))
				}
			}

			if outputJSON {
				return printJSON(issue)
			}

			fmt.Printf("Created #%d as sub-issue of #%d: %s\n", issue.Number, parentNumber, issue.Title)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().StringVar(&title, "title", "", "Sub-issue title (required)")
	cmd.Flags().StringVar(&body, "body", "", "Sub-issue body")
	cmd.Flags().StringSliceVar(&labels, "labels", nil, "Label names to apply, comma-separated (e.g. type:bug,component:sdk). Unknown names fail before anything is created.")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number (skips board sync when 0)")
	cmd.Flags().StringVar(&blockedBy, "blocked-by", "", "Comma-separated blocker issue numbers (e.g. 280,290); creates native blockedBy relationships. A 'Blocked by #N' line in the body also gates pickup and dispatch.")
	cmd.Flags().StringVar(&dependsOn, "depends-on", "", "Comma-separated blocker issue numbers (semantic alias for --blocked-by; creates addBlockedBy relationships)")
	cmd.Flags().IntVar(&wave, "wave", 0, "Wave number for this sub-issue — embeds '(Wave N)' annotation in issue body")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func issueLinkSubCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "link-sub [parent-number] [child-number]",
		Short: "Link an existing issue as a sub-issue of a parent",
		Args:  cobra.ExactArgs(2),
		Example: `  nightgauge issue link-sub 1543 1550
  nightgauge issue link-sub 295 300`,
		RunE: func(cmd *cobra.Command, args []string) error {
			parentNumber, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid parent issue number: %s", args[0])
			}
			childNumber, err := strconv.Atoi(args[1])
			if err != nil {
				return fmt.Errorf("invalid child issue number: %s", args[1])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewIssueService(client)
			if err := svc.LinkSubIssue(cmd.Context(), ownerPart, repoPart, parentNumber, childNumber); err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"parent": parentNumber,
					"child":  childNumber,
					"result": "linked",
				})
			}

			fmt.Printf("Linked #%d as sub-issue of #%d\n", childNumber, parentNumber)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func issueAddBlockedByCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "add-blocked-by [blocked-number] [blocker]",
		Short: "Add a blocking relationship (blocker blocks blocked)",
		Long: `Set a native GitHub blocking relationship between two issues.
The first argument is the issue that becomes blocked, by number in --repo.
The second is the blocker: a number in --repo, owner/repo#N, repo#N (a
workspace repository's short name, else repo under --owner), or an issue URL.
Node ID resolution is handled internally.`,
		Args: cobra.ExactArgs(2),
		Example: `  nightgauge issue add-blocked-by 171 170   # 171 is blocked by 170
  nightgauge issue add-blocked-by 42 41 --repo nightgauge/acmeweb
  nightgauge issue add-blocked-by 692 acme/api#1253 --repo web`,
		RunE: func(cmd *cobra.Command, args []string) error {
			blockedNumber, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid blocked issue number: %s", args[0])
			}
			ownerPart, repoPart := splitRepo(owner, repo)
			blocked := forge.IssueRef{Owner: ownerPart, Repo: repoPart, Number: blockedNumber}
			blocker, err := parseBlockerRef(args[1], ownerPart, repoPart,
				launchRepoAliases(ownerPart+"/"+repoPart))
			if err != nil {
				return err
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			svc := gh.NewProjectService(client, ownerPart, projectNumber)
			if err := svc.AddBlockedByNumber(cmd.Context(), blocked, blocker); err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"blocked":      blockedNumber,
					"blocker":      blocker.Number,
					"blocker_repo": blocker.Owner + "/" + blocker.Repo,
					"result":       "blocked",
				})
			}

			fmt.Printf("Set %s blocked by %s\n", blocked, blocker)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func issueRemoveBlockedByCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "remove-blocked-by [blocked-number] [blocker]",
		Short: "Remove a blocking relationship",
		Long: `Remove a native GitHub blocking relationship. The blocker accepts the
same forms as add-blocked-by: a number in --repo, owner/repo#N, repo#N or an
issue URL.`,
		Args: cobra.ExactArgs(2),
		Example: `  nightgauge issue remove-blocked-by 171 170
  nightgauge issue remove-blocked-by 42 41 --repo nightgauge/acmeweb`,
		RunE: func(cmd *cobra.Command, args []string) error {
			blockedNumber, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid blocked issue number: %s", args[0])
			}
			ownerPart, repoPart := splitRepo(owner, repo)
			blocked := forge.IssueRef{Owner: ownerPart, Repo: repoPart, Number: blockedNumber}
			blocker, err := parseBlockerRef(args[1], ownerPart, repoPart,
				launchRepoAliases(ownerPart+"/"+repoPart))
			if err != nil {
				return err
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			svc := gh.NewProjectService(client, ownerPart, projectNumber)
			if err := svc.RemoveBlockedByNumber(cmd.Context(), blocked, blocker); err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"blocked":      blockedNumber,
					"blocker":      blocker.Number,
					"blocker_repo": blocker.Owner + "/" + blocker.Repo,
					"result":       "unblocked",
				})
			}

			fmt.Printf("Removed %s blocked by %s\n", blocked, blocker)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func issueListUnrefinedCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		limit      int
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "list-unrefined",
		Short: "List open issues without the pipeline:refined label",
		Example: `  nightgauge issue list-unrefined --json
  nightgauge issue list-unrefined --limit 5`,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewIssueService(client)
			excludeLabels := []string{gh.LabelRefined, gh.LabelEpic}
			issues, err := svc.ListIssuesExcludingLabels(cmd.Context(), ownerPart, repoPart, excludeLabels, limit)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"issues": issues,
					"count":  len(issues),
				})
			}

			for _, issue := range issues {
				fmt.Printf("#%-5d %s\n", issue.Number, issue.Title)
			}
			fmt.Printf("\nTotal: %d unrefined issues\n", len(issues))
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository name")
	cmd.Flags().IntVar(&limit, "limit", 10, "Maximum number of issues to return (0 = no limit)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func issueMarkRefinedCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "mark-refined [number]",
		Short: "Add the pipeline:refined label to an issue",
		Args:  cobra.ExactArgs(1),
		Example: `  nightgauge issue mark-refined 42
  nightgauge issue mark-refined 42 --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewIssueService(client)
			if err := svc.MarkRefined(cmd.Context(), ownerPart, repoPart, number); err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"number": number,
					"label":  gh.LabelRefined,
					"status": "labeled",
				})
			}

			fmt.Printf("Marked #%d as refined (%s)\n", number, gh.LabelRefined)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository name")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func issueHasLabelCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "has-label [number] [label]",
		Short: "Check if an issue has a specific label",
		Args:  cobra.ExactArgs(2),
		Example: `  nightgauge issue has-label 42 pipeline:refined
  nightgauge issue has-label 42 type:epic --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}
			label := args[1]

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewIssueService(client)
			hasLabel, err := svc.HasLabel(cmd.Context(), ownerPart, repoPart, number, label)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"number":    number,
					"label":     label,
					"has_label": hasLabel,
				})
			}

			if hasLabel {
				fmt.Printf("Issue #%d has label: %s\n", number, label)
			} else {
				fmt.Printf("Issue #%d does not have label: %s\n", number, label)
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository name")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// issueRouteCmd derives pipeline routing decisions for an issue (label/board
// fields → change_type, task_type, complexity_score, suggested_route,
// skip_stages, foundation_task, documentation_scope). Wraps the pure
// `routing.Derive` function with a thin online lookup. When `--size`,
// `--priority`, and `--type` are all provided and the issue number is 0,
// runs entirely offline — useful for plumbing tests and CI.
//
// Audit reference: docs/SKILL_DETERMINISM_AUDIT.md row B4.
func issueRouteCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		outputJSON    bool
		sizeFlag      string
		priorityFlag  string
		typeFlag      string
		labelsFlag    string
	)

	cmd := &cobra.Command{
		Use:   "route [number]",
		Short: "Derive pipeline routing decision (change_type, complexity, route, skip_stages)",
		Long: `Derives the pipeline routing Decision for an issue from its labels and
project-board fields. Mirrors the canonical algorithm previously duplicated
in shell across issue-pickup Step 3.2.5 and feature-planning Phase 2.

Online mode (default): fetches the issue via GitHub and the matching board
item for size/priority. Offline mode: pass --size, --priority, --type with
issue number 0 — useful for tests.`,
		Args: cobra.ExactArgs(1),
		Example: `  nightgauge issue route 3062 --json
  nightgauge issue route 0 --size M --priority P1 --type feature --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}

			input := routing.DeriveInput{}

			if number > 0 {
				client, err := clientFromConfig()
				if err != nil {
					return err
				}
				ownerPart, repoPart := splitRepo(owner, repo)

				issue, err := gh.NewIssueService(client).GetIssueWithRelations(cmd.Context(), ownerPart, repoPart, number, gh.NoRelations)
				if err != nil {
					return fmt.Errorf("get issue #%d: %w", number, enrichError(err))
				}
				input.Title = issue.Title
				input.Body = issue.Body
				input.Labels = issue.Labels

				// Look up this issue's board Size and Priority with the
				// server-side-filtered single-item read (#908's treatment,
				// applied here — see scheduler.go's RunQueue for the original).
				//
				// This used to call ListItemsWithRelations(ctx, "", NoRelations),
				// which pages EVERY status of the whole board at first:100 and
				// then discards all but one row. Two things were wrong with it:
				//
				//  1. It cost 17 GraphQL points per page, measured as the mode
				//     over 189 of 190 priced samples in one day's API ledger —
				//     3,230 points a day for two fields. NoRelations does not
				//     make that read cheap: the relation flags filter the
				//     RESULT, they do not shape the query document, so the
				//     sub-issue and blocking selections are sent and billed
				//     either way. The old comment claiming otherwise is gone.
				//  2. It matched on item.Number alone. On a board shared by
				//     several repositories, two issues at the same number
				//     collide and whichever page arrives first wins. GetItem
				//     takes owner and repo and checks both.
				//
				// A miss is still silent: an issue that is not on the board
				// routes from its labels alone, as before. Size and Priority
				// are the item's own fields, so none of its relationship lists
				// is read (#1707).
				if sizeFlag == "" || priorityFlag == "" {
					boardSvc := gh.NewBoardService(client, ownerPart, projectNumber, getOwnerType(cmd))
					if item, ferr := boardSvc.GetItemWithoutRelations(cmd.Context(), ownerPart, repoPart, number); ferr == nil && item != nil {
						if input.BoardSize == "" {
							input.BoardSize = string(item.Size)
						}
						if input.BoardPriority == "" {
							input.BoardPriority = string(item.Priority)
						}
					}
				}
			} else if sizeFlag == "" || priorityFlag == "" || typeFlag == "" {
				return fmt.Errorf("offline mode (issue number 0) requires --size, --priority, and --type")
			}

			// CLI overrides win over board fetches.
			if sizeFlag != "" {
				input.BoardSize = sizeFlag
			}
			if priorityFlag != "" {
				input.BoardPriority = priorityFlag
			}
			if typeFlag != "" {
				input.Labels = upsertTypeLabel(input.Labels, typeFlag)
			}
			// --labels augments the label set (e.g. component:security) so the
			// risk classifier (#4093) is exercisable offline and online.
			for _, l := range strings.Split(labelsFlag, ",") {
				if t := strings.TrimSpace(l); t != "" {
					input.Labels = append(input.Labels, t)
				}
			}

			// Layer routing config (force_full_pipeline + change_rules) so the CLI
			// honors the same fast-track customization the scheduler will (#4125).
			// Best-effort: a missing/unreadable config leaves the built-in
			// DefaultChangeRules() in force.
			if workdir, werr := os.Getwd(); werr == nil {
				if cfg, cerr := config.Load(workdir); cerr == nil && cfg != nil && cfg.Routing != nil {
					input.ForceFullPipeline = cfg.Routing.ForceFullPipeline
					input.ChangeRules = cfg.Routing.ChangeRules
				}
			}

			decision := routing.Derive(input)

			if outputJSON {
				return printJSON(decision)
			}

			fmt.Printf("→ %s path, complexity %d, task %s, change %s, skip: %s\n",
				decision.SuggestedRoute,
				decision.ComplexityScore,
				decision.TaskType,
				decision.ChangeType,
				skipStagesLabel(decision.SkipStages),
			)
			if decision.RiskHigh {
				fmt.Printf("  ⚠ high-risk (forced full pipeline + extensive): %s\n",
					strings.Join(decision.RiskReasons, ", "))
			}
			if decision.MatchedChangeRule != "" {
				fmt.Printf("  ↳ change_rule: %s (fast-tracked)\n", decision.MatchedChangeRule)
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	cmd.Flags().StringVar(&sizeFlag, "size", "", "Override size (XS|S|M|L|XL)")
	cmd.Flags().StringVar(&priorityFlag, "priority", "", "Override priority (P0|P1|P2|P3)")
	cmd.Flags().StringVar(&typeFlag, "type", "", "Override type (feature|bug|docs|refactor|chore|verification|spike)")
	cmd.Flags().StringVar(&labelsFlag, "labels", "", "Comma-separated extra labels for risk classification (e.g. component:security,migration)")
	return cmd
}

// issueInferTypeCmd derives a `type:*` label classification for an issue
// using the canonical keyword rules consolidated in `typeinfer.Infer`.
// Mirrors the routing/has-label online-by-default + offline-overrides
// pattern: when issue number > 0 the issue is fetched via GitHub; when 0
// the caller passes --title/--body/--labels for offline plumbing tests.
//
// `--apply` adds the inferred label to the issue. When source == "default"
// the apply step is skipped unless `--apply-default` is also set, mirroring
// the "Confirm before applying" guidance already in the consumer SKILL.md.
//
// Audit reference: docs/SKILL_DETERMINISM_AUDIT.md row B12.
func issueInferTypeCmd() *cobra.Command {
	var (
		owner        string
		repo         string
		outputJSON   bool
		apply        bool
		applyDefault bool
		titleFlag    string
		bodyFlag     string
		labelsFlag   []string
	)

	cmd := &cobra.Command{
		Use:   "infer-type [number]",
		Short: "Infer type:* label from issue title/body/labels (consolidates shell keyword rules)",
		Long: `Classifies an issue as type:bug | type:feature | type:docs | type:refactor |
type:chore using the canonical keyword rules consolidated in
internal/intelligence/typeinfer/. Source priority: existing type:* label >
body keywords > title keywords > default (type:feature).

Online mode (default): fetches the issue via GitHub.
Offline mode (number 0): pass --title, --body, --labels for tests.

--apply adds the inferred label to the issue. When source == "default" the
apply step is skipped unless --apply-default is also passed.`,
		Args: cobra.ExactArgs(1),
		Example: `  nightgauge issue infer-type 3070 --json
  nightgauge issue infer-type 42 --apply --json
  nightgauge issue infer-type 0 --title "fix crash" --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}

			input := typeinfer.InferInput{
				Title:  titleFlag,
				Body:   bodyFlag,
				Labels: labelsFlag,
			}

			var issueNodeID string
			ownerPart, repoPart := splitRepo(owner, repo)
			var svc *gh.IssueService

			if number > 0 {
				client, err := clientFromConfig()
				if err != nil {
					return err
				}
				svc = gh.NewIssueService(client)
				issue, err := svc.GetIssueWithRelations(cmd.Context(), ownerPart, repoPart, number, gh.NoRelations)
				if err != nil {
					return fmt.Errorf("get issue #%d: %w", number, enrichError(err))
				}
				if input.Title == "" {
					input.Title = issue.Title
				}
				if input.Body == "" {
					input.Body = issue.Body
				}
				if len(input.Labels) == 0 {
					input.Labels = issue.Labels
				}
				issueNodeID = issue.NodeID
			} else if input.Title == "" && input.Body == "" && len(input.Labels) == 0 {
				return fmt.Errorf("offline mode (issue number 0) requires at least one of --title, --body, --labels")
			}

			result := typeinfer.Infer(input)

			applied := false
			var applyErr error
			if apply {
				switch {
				case result.Source == typeinfer.SourceLabel:
					// Already labeled — nothing to do, idempotent success.
					applied = true
				case result.Source == typeinfer.SourceDefault && !applyDefault:
					// Skip silently — caller did not opt in to defaults.
					applied = false
				case number <= 0:
					applyErr = fmt.Errorf("--apply requires a real issue number (got %d)", number)
				default:
					if svc == nil {
						client, err := clientFromConfig()
						if err != nil {
							applyErr = err
							break
						}
						svc = gh.NewIssueService(client)
					}
					repoLabels, err := svc.GetRepoLabels(cmd.Context(), ownerPart, repoPart)
					if err != nil {
						applyErr = fmt.Errorf("fetch repo labels: %w", err)
						break
					}
					labelID, ok := repoLabels[result.Type]
					if !ok {
						applyErr = fmt.Errorf("label %q not found in repo %s/%s", result.Type, ownerPart, repoPart)
						break
					}
					if err := svc.AddLabels(cmd.Context(), issueNodeID, []string{labelID}); err != nil {
						applyErr = fmt.Errorf("add label %q: %w", result.Type, err)
						break
					}
					applied = true
				}
			}

			if outputJSON {
				out := map[string]interface{}{
					"number":  number,
					"type":    result.Type,
					"source":  result.Source,
					"applied": applied,
				}
				if applyErr != nil {
					out["apply_error"] = applyErr.Error()
				}
				if err := printJSON(out); err != nil {
					return err
				}
				return applyErr
			}

			if applyErr != nil {
				return applyErr
			}

			fmt.Printf("→ %s (source: %s, applied: %v)\n", result.Type, result.Source, applied)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&apply, "apply", false, "Add the inferred label to the issue")
	cmd.Flags().BoolVar(&applyDefault, "apply-default", false, "When --apply is set, also apply when source == default (otherwise skipped)")
	cmd.Flags().StringVar(&titleFlag, "title", "", "Override issue title (offline mode)")
	cmd.Flags().StringVar(&bodyFlag, "body", "", "Override issue body (offline mode)")
	cmd.Flags().StringSliceVar(&labelsFlag, "labels", nil, "Override issue labels (comma-separated, offline mode)")
	return cmd
}

// issueAcCheckCmd parses Markdown checkboxes from an issue body and emits a
// stable JSON verdict suitable for gating feature-validate Phase 0.6.
// Mirrors the issueInferTypeCmd shape: online-by-default + offline-via-flags
// using issue number 0 as the offline sentinel.
//
// Audit reference: docs/SKILL_DETERMINISM_AUDIT.md row B14.
func issueAcCheckCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
		bodyFlag   string
	)

	cmd := &cobra.Command{
		Use:   "ac-check [number]",
		Short: "Parse Markdown acceptance-criteria checkboxes from an issue body",
		Long: `Counts top-level Markdown task-list items (- [ ] / - [x]) in an issue
body and returns a deterministic verdict suitable for gating
feature-validate Phase 0.6 type:docs completion.

Status enum: passed | failed | not_applicable. The verb itself never exits
non-zero on a successful parse — gating is the caller's job (parity with
issue infer-type).

Online mode (default): fetches the issue body via GitHub.
Offline mode (number 0): pass --body for tests and CI plumbing checks.

Lines inside fenced code blocks (` + "```" + ` or ~~~) are ignored, matching the
fence-toggle approach in internal/docs/checklinks.go.`,
		Args: cobra.ExactArgs(1),
		Example: `  nightgauge issue ac-check 3072 --json
  nightgauge issue ac-check 0 --body "- [x] done\n- [ ] todo" --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}

			body := bodyFlag

			if number > 0 {
				client, err := clientFromConfig()
				if err != nil {
					return err
				}
				svc := gh.NewIssueService(client)
				ownerPart, repoPart := splitRepo(owner, repo)
				issue, err := svc.GetIssueWithRelations(cmd.Context(), ownerPart, repoPart, number, gh.NoRelations)
				if err != nil {
					return fmt.Errorf("get issue #%d: %w", number, enrichError(err))
				}
				if body == "" {
					body = issue.Body
				}
			} else if body == "" {
				return fmt.Errorf("offline mode (issue number 0) requires --body")
			}

			result := acparse.Parse(body)

			if outputJSON {
				return printJSON(map[string]interface{}{
					"v":               result.V,
					"number":          number,
					"status":          result.Status,
					"checked_count":   result.Checked,
					"unchecked_count": result.Unchecked,
					"total":           result.Total,
				})
			}

			fmt.Printf("status=%s checked=%d unchecked=%d total=%d\n",
				result.Status, result.Checked, result.Unchecked, result.Total)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	cmd.Flags().StringVar(&bodyFlag, "body", "", "Override issue body (offline mode, or skip GitHub fetch online)")
	return cmd
}

// issueAcMarkCmd ticks named acceptance-criteria checkboxes in an issue body.
//
// The WRITE half of the Phase 0.6 gate (#1233). `ac-check` counts and returns a
// verdict, and nothing in the pipeline could ever satisfy that verdict: no skill
// wrote `- [x]`, no stage edited an issue body, and the gate's own failure
// message instructed a human who is not there. A `type:docs` issue whose author
// did not pre-tick its criteria therefore deadlocked, and retry re-ran the same
// stage into the same wall at full cost.
//
// The verb is deliberately dumb. It ticks EXACTLY the indices it is given and
// reports which changed, which were already checked, and which do not exist. The
// judgement of whether a criterion is actually satisfied belongs to the caller
// and must be recorded as evidence there — a verb that decided for itself would
// be the rubber stamp the gate exists to prevent.
//
// `--list` is the read side of that contract: a caller enumerates the criteria,
// forms a per-criterion verdict, and passes back only the indices it can
// substantiate. Indices are the same 1-based positions `ac-check` counts.
func issueAcMarkCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
		bodyFlag   string
		listOnly   bool
		checkIdx   []int
		dryRun     bool
	)

	cmd := &cobra.Command{
		Use:   "ac-mark [number]",
		Short: "Tick named acceptance-criteria checkboxes in an issue body",
		Long: `Marks the acceptance-criteria checkboxes at the given 1-based indices,
using the same start-of-line anchoring and fenced-code-block skipping as
` + "`issue ac-check`" + `, so an index means the same criterion to both verbs.

Only the box character changes: bullet, indentation, criterion text and line
terminator are preserved byte-for-byte. Marking an already-checked index is a
no-op success; an index that does not exist is reported and changes nothing.

--list enumerates the criteria (index, text, checked) without writing, so a
caller can form a per-criterion verdict before deciding what to mark.

Online mode (default): fetches the body via GitHub and writes the result back.
Offline mode (number 0): pass --body; the rewritten body is printed, never sent.`,
		Args: cobra.ExactArgs(1),
		Example: `  nightgauge issue ac-mark 355 --list --json
  nightgauge issue ac-mark 355 --check 1 --check 3 --json
  nightgauge issue ac-mark 0 --body "- [ ] a" --check 1 --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}

			body := bodyFlag
			var nodeID string

			if number > 0 {
				client, cErr := clientFromConfig()
				if cErr != nil {
					return cErr
				}
				svc := gh.NewIssueService(client)
				ownerPart, repoPart := splitRepo(owner, repo)
				issue, gErr := svc.GetIssueWithRelations(cmd.Context(), ownerPart, repoPart, number, gh.NoRelations)
				if gErr != nil {
					return fmt.Errorf("get issue #%d: %w", number, enrichError(gErr))
				}
				if body == "" {
					body = issue.Body
				}
				nodeID = issue.NodeID

				if !listOnly && !dryRun {
					newBody, res := acparse.Mark(body, checkIdx)
					if len(res.NotFound) > 0 {
						// Loud, not silent. An index nobody can satisfy means the
						// caller miscounted, and marking the rest anyway would
						// leave the gate believing a partial verdict.
						return fmt.Errorf("no such acceptance criteria: %v (issue #%d has %d)",
							res.NotFound, number, len(acparse.List(body)))
					}
					if len(res.Changed) > 0 {
						if _, eErr := svc.EditIssue(cmd.Context(), nodeID, newBody); eErr != nil {
							return fmt.Errorf("update issue #%d body: %w", number, enrichError(eErr))
						}
					}
					return emitAcMark(number, newBody, res, outputJSON, false)
				}
			} else if body == "" {
				return fmt.Errorf("offline mode (issue number 0) requires --body")
			}

			if listOnly {
				items := acparse.List(body)
				if outputJSON {
					return printJSON(map[string]interface{}{
						"v": 1, "number": number, "total": len(items), "items": items,
					})
				}
				for _, it := range items {
					box := " "
					if it.Checked {
						box = "x"
					}
					fmt.Printf("%d [%s] %s\n", it.Index, box, it.Text)
				}
				return nil
			}

			newBody, res := acparse.Mark(body, checkIdx)
			if len(res.NotFound) > 0 {
				return fmt.Errorf("no such acceptance criteria: %v (body has %d)",
					res.NotFound, len(acparse.List(body)))
			}
			return emitAcMark(number, newBody, res, outputJSON, true)
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	cmd.Flags().StringVar(&bodyFlag, "body", "", "Override issue body (offline mode, or skip GitHub fetch online)")
	cmd.Flags().BoolVar(&listOnly, "list", false, "List criteria (index, text, checked) without writing")
	cmd.Flags().IntSliceVar(&checkIdx, "check", nil, "1-based criterion index to tick (repeatable)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Compute the rewrite and report it without sending the edit")
	return cmd
}

// emitAcMark renders an ac-mark result. `printBody` is set only offline/dry-run,
// where the rewritten body is the deliverable rather than something already sent.
func emitAcMark(number int, newBody string, res acparse.MarkResult, outputJSON, printBody bool) error {
	after := acparse.Parse(newBody)
	if outputJSON {
		out := map[string]interface{}{
			"v":               res.V,
			"number":          number,
			"changed":         res.Changed,
			"already_checked": res.AlreadyChecked,
			"status":          after.Status,
			"checked_count":   after.Checked,
			"unchecked_count": after.Unchecked,
			"total":           after.Total,
		}
		if printBody {
			out["body"] = newBody
		}
		return printJSON(out)
	}
	fmt.Printf("changed=%v already_checked=%v status=%s checked=%d unchecked=%d\n",
		res.Changed, res.AlreadyChecked, after.Status, after.Checked, after.Unchecked)
	if printBody {
		fmt.Print(newBody)
	}
	return nil
}

// upsertTypeLabel replaces (or appends) the type:* label so a CLI --type flag
// overrides any pre-existing type label fetched from GitHub.
func upsertTypeLabel(labels []string, typeValue string) []string {
	out := make([]string, 0, len(labels)+1)
	for _, l := range labels {
		if !strings.HasPrefix(strings.ToLower(l), "type:") {
			out = append(out, l)
		}
	}
	return append(out, "type:"+typeValue)
}

// skipStagesLabel renders the skip stages slice for the human one-liner.
func skipStagesLabel(stages []string) string {
	if len(stages) == 0 {
		return "none"
	}
	return strings.Join(stages, ",")
}

// --- epic command ---

// sweepRateLimitMin is the minimum GraphQL rate-limit headroom required to
// start an epic-sweep cycle. A sweep can make 10+ calls per open epic (list
// sub-issues, fetch labels, read board status), so skipping below this
// threshold leaves room for the rest of the session's inline pipeline calls.
const sweepRateLimitMin = 20

func epicCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "epic",
		Short: "Epic operations (completion, summary, sync)",
	}
	cmd.AddCommand(
		epicCheckCompletionCmd(),
		epicCheckLifecycleCmd(),
		epicCompleteCmd(),
		epicSyncClosedToDoneCmd(),
		epicTransitionStatusCmd(),
		epicSummaryCmd(),
		epicSummaryTierCmd(),
		epicAutoCloseCmd(),
		epicCreateBranchCmd(),
		epicValidateCmd(),
		epicAssessCmd(),
		epicPlanWavesCmd(),
	)
	return cmd
}

func epicValidateCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:          "validate [epic-number]",
		Short:        "Validate epic structure: circular blockers and stale blockers",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		Example: `  nightgauge epic validate 3053
  nightgauge epic validate 3053 --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid epic number: %s", args[0])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			epicSvc := gh.NewEpicService(client)

			result, err := epicSvc.Validate(cmd.Context(), ownerPart, repoPart, number)
			if err != nil {
				return err
			}
			return writeEpicValidation(cmd.OutOrStdout(), result, outputJSON)
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// writeEpicValidation writes an `epic validate` result to w, as JSON or as
// text, and returns an error when any sub-issue could not be checked, so the
// command exits non-zero. Gaps alone are findings, not an error. A sub-issue
// that was never read can hide a gap, so the text says how many were checked
// and does not call an epic valid unless every one was.
func writeEpicValidation(w io.Writer, result *gh.EpicValidationResult, asJSON bool) error {
	if asJSON {
		data, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(w, string(data))
	} else {
		switch {
		case result.Valid:
			fmt.Fprintf(w, "Epic #%d: valid — no structural gaps found (%d sub-issues checked)\n",
				result.EpicNumber, result.CheckedSubIssues)
		case result.FailedSubIssues == 0:
			fmt.Fprintf(w, "Epic #%d: %d gap(s) found (%d sub-issues checked)\n",
				result.EpicNumber, len(result.Gaps), result.CheckedSubIssues)
		default:
			fmt.Fprintf(w, "Epic #%d: not validated — %d of %d sub-issues could not be checked; %d gap(s) found in the %d checked\n",
				result.EpicNumber, result.FailedSubIssues, result.TotalSubIssues, len(result.Gaps), result.CheckedSubIssues)
		}
		for _, g := range result.Gaps {
			fmt.Fprintf(w, "  [%s] #%d %s — %s\n", g.GapType, g.SubIssueNumber, g.SubIssueTitle, g.Detail)
		}
		for _, f := range result.Failures {
			fmt.Fprintf(w, "  [unchecked] %s#%d %s — %s\n", f.SubIssueRepo, f.SubIssueNumber, f.SubIssueTitle, f.Error)
		}
	}
	if result.FailedSubIssues > 0 {
		return fmt.Errorf("epic #%d: %d of %d sub-issues could not be checked",
			result.EpicNumber, result.FailedSubIssues, result.TotalSubIssues)
	}
	return nil
}

func epicAssessCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:          "assess [epic-number]",
		Short:        "Assess epic sub-issues for batch vs sequential strategy",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		Example: `  nightgauge epic assess 3053
  nightgauge epic assess 3053 --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			epicNumber, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid epic number: %s", args[0])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			issueSvc := gh.NewIssueService(client)

			inputs, err := epicAssessInputs(cmd.Context(), issueSvc, ownerPart, repoPart, epicNumber)
			if err != nil {
				return err
			}

			result := batch.NewAssessor().Assess(inputs)

			if outputJSON {
				return printJSON(result)
			}

			fmt.Printf("Epic #%d Assessment\n", epicNumber)
			fmt.Printf("Strategy:  %s\n", result.Strategy)
			fmt.Printf("Reasoning: %s\n", result.Reasoning)
			fmt.Printf("Est. Cost: $%.2f\n", result.EstimatedCostUSD)
			fmt.Printf("Est. Time: %.0f min\n", result.EstimatedMinutes)
			fmt.Printf("Issues:    %d open\n", len(inputs))
			for _, ie := range result.IssueAssessments {
				dep := ""
				if ie.HasDependencies {
					dep = " [blocked]"
				}
				fmt.Printf("  #%d complexity=%d model=%s%s\n",
					ie.IssueNumber, ie.ComplexityScore, ie.RecommendedModel, dep)
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// issueReader is the single-issue read of a command that names the
// relationship lists it uses, such as `epic assess` and `size-gate check`.
type issueReader interface {
	GetIssueWithRelations(ctx context.Context, owner, repo string, number int, rels gh.IssueRelations) (*types.Issue, error)
}

// epicAssessInputs reads the open sub-issues of an epic as assessor inputs.
// The strategy is computed from the epic's sub-issue list and each sub-issue's
// blockers, so those two lists are read whole and no others are. Each
// sub-issue is read in its own repository.
//
// A sub-issue that cannot be read, or whose blocker list cannot be read to its
// end, is an error. Skipping it would compute the strategy without it and
// without the blockers that order it, and the assess-epic skill discards
// stderr, where a warning would go.
func epicAssessInputs(ctx context.Context, issues issueReader, owner, repo string, epicNumber int) ([]batch.IssueInput, error) {
	epic, err := issues.GetIssueWithRelations(ctx, owner, repo, epicNumber, gh.RelationSubIssues)
	if err != nil {
		return nil, fmt.Errorf("fetch epic #%d: %w", epicNumber, err)
	}

	inputs := make([]batch.IssueInput, 0, len(epic.SubIssues))
	for _, ref := range epic.SubIssues {
		if ref.State != "OPEN" {
			continue
		}
		siOwner, siRepo := owner, repo
		if o, r, ok := strings.Cut(ref.Repo, "/"); ok && o != "" && r != "" {
			siOwner, siRepo = o, r
		}
		si, err := issues.GetIssueWithRelations(ctx, siOwner, siRepo, ref.Number, gh.RelationBlockedBy)
		if err != nil {
			return nil, fmt.Errorf("fetch sub-issue %s/%s#%d of epic #%d: %w", siOwner, siRepo, ref.Number, epicNumber, err)
		}
		blockedBy := make([]int, 0, len(si.BlockedBy))
		for _, b := range si.BlockedBy {
			blockedBy = append(blockedBy, b.Number)
		}
		inputs = append(inputs, batch.IssueInput{
			Number:    si.Number,
			Title:     si.Title,
			Body:      si.Body,
			Labels:    si.Labels,
			BlockedBy: blockedBy,
		})
	}
	return inputs, nil
}

func epicCheckCompletionCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		sweep      bool
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "check-completion [epic-number]",
		Short: "Check if all sub-issues of an epic are closed",
		Args:  cobra.MaximumNArgs(1),
		// Rate-limit errors and other runtime failures are not usage errors,
		// so suppress cobra's help dump on RunE returns. See issue #2839.
		SilenceUsage: true,
		Example: `  nightgauge epic check-completion 1543
  nightgauge epic check-completion --sweep`,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			epicSvc := gh.NewEpicService(client)

			if sweep {
				// Precheck rate limit before a multi-call sweep. The rateLimit
				// GraphQL query is free (doesn't consume quota), so we can safely
				// call it even when the primary limit is exhausted. Skipping
				// here prints a clean info line and exits 0 — the sweep is a
				// safety-net; the per-issue completion check already runs inline.
				if info, rlErr := client.GetRateLimit(cmd.Context()); rlErr == nil {
					if info.Remaining < sweepRateLimitMin {
						resetAt := time.Unix(info.ResetAt, 0).UTC().Format(time.RFC3339)
						if outputJSON {
							return printJSON(map[string]interface{}{
								"skipped":       true,
								"reason":        "rate_limit_low",
								"remaining":     info.Remaining,
								"resetAt":       resetAt,
								"epics_checked": 0,
							})
						}
						fmt.Fprintf(os.Stderr,
							"epic sweep skipped: GitHub rate limit low (%d remaining, resets %s)\n",
							info.Remaining, resetAt,
						)
						return nil
					}
				}

				results, err := epicSvc.SweepEpics(cmd.Context(), ownerPart, repoPart)
				if err != nil {
					return err
				}

				if outputJSON {
					return printJSON(results)
				}

				for _, r := range results {
					status := "incomplete"
					if r.Complete {
						status = "COMPLETE"
					}
					fmt.Printf("#%-5d %-50s %d/%d [%s]\n", r.EpicNumber, r.Title, r.Closed, r.Total, status)
				}
				fmt.Printf("\nTotal: %d epics\n", len(results))
				return nil
			}

			if len(args) == 0 {
				return fmt.Errorf("provide an epic number or use --sweep")
			}

			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid epic number: %s", args[0])
			}

			result, err := epicSvc.CheckCompletion(cmd.Context(), ownerPart, repoPart, number)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(result)
			}

			if result.Complete {
				fmt.Printf("Epic #%d is COMPLETE — all %d sub-issues closed.\n", result.EpicNumber, result.Total)
			} else {
				fmt.Printf("Epic #%d: %d/%d complete (%d remaining)\n", result.EpicNumber, result.Closed, result.Total, result.Open)
				for _, oi := range result.OpenIssues {
					fmt.Printf("  [ ] #%d %s\n", oi.Number, oi.Title)
				}
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().BoolVar(&sweep, "sweep", false, "Check all open epics")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func epicPlanWavesCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		subIssues  string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:          "plan-waves",
		Short:        "Group sub-issues into parallel execution waves based on blockedBy relationships",
		SilenceUsage: true,
		Example: `  nightgauge epic plan-waves --sub-issues 3082,3083,3084 --json
  nightgauge epic plan-waves --sub-issues 3082,3083,3084`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if subIssues == "" {
				return fmt.Errorf("--sub-issues is required (comma-separated issue numbers)")
			}

			var issueNumbers []int
			for _, raw := range strings.Split(subIssues, ",") {
				raw = strings.TrimSpace(raw)
				if raw == "" {
					continue
				}
				n, err := strconv.Atoi(raw)
				if err != nil {
					return fmt.Errorf("invalid issue number %q in --sub-issues", raw)
				}
				issueNumbers = append(issueNumbers, n)
			}
			if len(issueNumbers) == 0 {
				return fmt.Errorf("--sub-issues must contain at least one issue number")
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			result, err := gh.NewEpicService(client).PlanWaves(cmd.Context(), ownerPart, repoPart, issueNumbers)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(result)
			}

			if len(result.Waves) == 0 {
				fmt.Printf("No waves computed for %d sub-issues.\n", result.SubIssueCount)
				return nil
			}
			for _, w := range result.Waves {
				parallel := "run in parallel"
				if len(w.Issues) == 1 {
					parallel = "no dependencies"
				}
				fmt.Printf("Wave %d (%d issue(s) — %s):\n", w.WaveIndex, len(w.Issues), parallel)
				for _, issue := range w.Issues {
					source := issue.TargetSource
					if source == "" {
						source = "inferred"
					}
					fmt.Printf("  #%d %s [targets: %s]\n", issue.Number, issue.Title, source)
				}
			}
			// Surface deterministic file-overlap serializations so the
			// author applies the injected blockedBy edges (Phase 3.5). Each
			// error conflict pairs (earlier, later) by issue number; the
			// later issue was serialized after the earlier one.
			for _, c := range result.Conflicts {
				if c.Severity != "error" || len(c.Issues) < 2 {
					continue
				}
				earlier, later := c.Issues[0], c.Issues[1]
				fmt.Printf("Serialized #%d after #%d — shared target file %s\n", later, earlier, c.Path)
			}
			// Blockers outside the planned set create no wave edge, so an
			// issue in any wave stays undispatchable until they close.
			for _, b := range result.ExternalBlockers {
				state := b.State
				if state == "" {
					state = "state unknown"
				}
				fmt.Printf("External blocker: %s is blocked by %s (%s)\n", b.Issue, b.Blocker, state)
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().StringVar(&subIssues, "sub-issues", "", "Comma-separated issue numbers to plan waves for (required)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func epicCheckLifecycleCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		sweep         bool
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:          "check-lifecycle [epic-number]",
		Short:        "Detect stale epics, board drift, orphaned issues, and stale blockers",
		Args:         cobra.MaximumNArgs(1),
		SilenceUsage: true,
		Example: `  nightgauge epic check-lifecycle 1650
  nightgauge epic check-lifecycle 1650 --json
  nightgauge epic check-lifecycle --sweep --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewLifecycleAuditService(client, ownerPart, projectNumber)

			if !sweep && len(args) == 0 {
				return fmt.Errorf("provide an epic number or use --sweep")
			}

			result, err := svc.RunAudit(cmd.Context(), ownerPart, repoPart, false)
			if err != nil {
				return err
			}

			if !sweep {
				epicNumber, err := strconv.Atoi(args[0])
				if err != nil {
					return fmt.Errorf("invalid epic number: %s", args[0])
				}
				result = result.FilterByEpicNumber(epicNumber)
			}

			if outputJSON {
				return printJSON(result)
			}

			fmt.Printf("Lifecycle Check: %s — %d findings\n", result.Repo, result.Summary.Total)
			for _, f := range result.Findings {
				fmt.Printf("  [%s] #%d %s: %s\n", f.Category, f.IssueNumber, f.IssueTitle, f.Detail)
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&projectNumber, "project", 5, "Project board number")
	cmd.Flags().BoolVar(&sweep, "sweep", false, "Check all open epics and issues")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func epicCompleteCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "complete <epic-number>",
		Short: "Complete an epic: check, close, create PR, merge, cleanup",
		Long: `Run the full epic completion flow:
1. Check if all sub-issues are closed
2. Merge main into the epic branch (CHANGELOG-only conflicts resolved by union when
   both sides still have the file; any other conflict stops here)
3. Create or reuse the epic→main PR and merge it (via the merge queue when required)
4. Cleanup epic branch (local + remote)
5. Close the epic issue — only once its branch is on main

If sub-issues remain open, reports progress and exits without action. If the
epic branch cannot be integrated (conflict, red CI), the epic stays open and
the action is integration_<outcome>.

Run it in a checkout of --repo: the epic branch is found, merged and deleted in
the current checkout, so a checkout whose origin is another repository is
refused before anything changes.`,
		Args:    cobra.ExactArgs(1),
		Example: "  nightgauge epic complete 1650 --json",
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid epic number: %s", args[0])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			epicSvc := gh.NewEpicService(client)

			// Determine repo path for git operations
			repoPath, _ := os.Getwd()

			result, err := epicSvc.CompleteEpic(cmd.Context(), ownerPart, repoPart, number, repoPath)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(result)
			}

			switch result.Action {
			case "not_complete":
				fmt.Printf("Epic #%d: %d/%d complete (%d remaining)\n", result.EpicNumber, result.Closed, result.Total, result.Open)
				for _, oi := range result.OpenIssues {
					fmt.Printf("  [ ] #%d %s\n", oi.Number, oi.Title)
				}
			case "closed_and_merged":
				fmt.Printf("Epic #%d completed — PR %s merged, branches cleaned up.\n", result.EpicNumber, result.PRURL)
			case "closed_pr_created":
				fmt.Printf("Epic #%d closed — PR %s created (manual merge required).\n", result.EpicNumber, result.PRURL)
				if result.Error != "" {
					fmt.Printf("  Warning: %s\n", result.Error)
				}
			case "already_merged":
				fmt.Printf("Epic #%d already merged — %s\n", result.EpicNumber, result.PRURL)
			case "no_epic_branch":
				fmt.Printf("Epic #%d closed but no epic branch found.\n", result.EpicNumber)
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func epicSyncClosedToDoneCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:     "sync-closed-to-done [epic-number]",
		Short:   "Move closed sub-issues to Done on the project board",
		Args:    cobra.ExactArgs(1),
		Example: `  nightgauge epic sync-closed-to-done 1543 --project 5`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid epic number: %s", args[0])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			epicSvc := gh.NewEpicService(client)
			synced, err := epicSvc.SyncClosedToDone(cmd.Context(), ownerPart, repoPart, number, projectNumber)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"epicNumber": number,
					"synced":     synced,
				})
			}

			fmt.Printf("Synced %d closed sub-issues of epic #%d to Done\n", synced, number)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func epicTransitionStatusCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "transition-status [epic-number] [new-status]",
		Short: "Move an epic and all sub-issues to a new status on the project board",
		Args:  cobra.ExactArgs(2),
		Example: `  nightgauge epic transition-status 1452 Ready --project 1
  nightgauge epic transition-status 1452 Backlog --project 1 --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid epic number: %s", args[0])
			}
			newStatus := args[1]

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			epicSvc := gh.NewEpicService(client)
			result, err := epicSvc.TransitionStatus(cmd.Context(), ownerPart, repoPart, number, projectNumber, newStatus)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(result)
			}

			fmt.Printf("Epic #%d → %s\n", result.EpicNumber, result.NewStatus)
			fmt.Printf("  Epic synced: %v\n", result.EpicSynced)
			fmt.Printf("  Sub-issues moved: %d/%d\n", result.SubIssueMoved, result.SubIssueTotal)
			if len(result.Failures) > 0 {
				fmt.Printf("  Failures:\n")
				for _, f := range result.Failures {
					fmt.Printf("    #%d: %s\n", f.Number, f.Error)
				}
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func epicSummaryCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "summary [epic-number]",
		Short: "Generate epic completion summary",
		Args:  cobra.ExactArgs(1),
		Example: `  nightgauge epic summary 1543
  nightgauge epic summary 1543 --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid epic number: %s", args[0])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			epicSvc := gh.NewEpicService(client)
			summary, err := epicSvc.GenerateSummary(cmd.Context(), ownerPart, repoPart, number)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(summary)
			}

			fmt.Println(summary.Summary)
			fmt.Printf("Tier: %s\n", summary.Tier)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func epicSummaryTierCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:     "summary-tier [epic-number]",
		Short:   "Classify summary verbosity tier for an epic",
		Args:    cobra.ExactArgs(1),
		Example: `  nightgauge epic summary-tier 1543`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid epic number: %s", args[0])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			epicSvc := gh.NewEpicService(client)
			summary, err := epicSvc.GenerateSummary(cmd.Context(), ownerPart, repoPart, number)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"epicNumber": number,
					"tier":       summary.Tier,
					"total":      summary.Total,
					"progress":   summary.Progress,
				})
			}

			fmt.Printf("Epic #%d tier: %s (total: %d, progress: %.0f%%)\n",
				number, summary.Tier, summary.Total, summary.Progress*100)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// installEpicCheckout lets the epic service integrate an epic branch in the
// current directory's checkout before closing the epic (#2560). The checkout
// serves only an epic of its own origin repository (#2388); for any other an
// epic with an unintegrated branch stays open.
func installEpicCheckout(epicSvc *gh.EpicService) {
	if wd, err := os.Getwd(); err == nil {
		epicSvc.SetCheckoutResolver(gh.CheckoutResolverForPath(wd))
	}
}

func epicAutoCloseCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "auto-close",
		Short: "Automatically close completed epics and move to Done",
		Long: `Check all open epics in a repo. For each epic:
- If ALL sub-issues are closed: integrate its epic branch into main, then close
  the epic with automated comment and move to Done. An epic whose branch cannot
  be integrated (or inspected from this checkout) stays open.
- If some sub-issues are open: skip
- If no sub-issues: skip

Returns a summary with checked, closed, and skipped counts.`,
		Example: `  nightgauge epic auto-close --project 5
  nightgauge epic auto-close --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			epicSvc := gh.NewEpicService(client)
			installEpicCheckout(epicSvc)

			result, err := epicSvc.AutoClose(cmd.Context(), ownerPart, repoPart, projectNumber)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(result)
			}

			fmt.Printf("Epic Auto-Close Results\n")
			fmt.Printf("Checked: %d | Closed: %d | Skipped: %d\n",
				result.Checked, result.Closed, result.Skipped)

			if len(result.Summary) > 0 {
				fmt.Println("\nSummary:")
				for _, item := range result.Summary {
					icon := "✓"
					if item.Status == "skipped" {
						icon = "⊘"
					} else if item.Status == "error" {
						icon = "✗"
					}

					fmt.Printf("%s #%-5d %-40s %s", icon, item.EpicNumber, item.Title, item.Status)
					if item.Reason != "" {
						fmt.Printf(" (%s)", item.Reason)
					}
					if item.Error != "" {
						fmt.Printf(" [%s]", item.Error)
					}
					fmt.Println()
				}
			}

			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")

	return cmd
}

func epicCreateBranchCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "create-branch <epic-number>",
		Short: "Create epic branch from main if it does not already exist",
		Long: `Create the epic/<number>-<slug> branch on the remote if it does not yet exist.
The branch is created from the repository default branch (main/master).
This is idempotent: if the epic branch already exists, the command exits successfully.

Run it in a checkout of --repo: the branch is created and pushed in the current
checkout, so a checkout whose origin is another repository is refused.`,
		Example: `  nightgauge epic create-branch 2650
  nightgauge epic create-branch 2650 --json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			epicNumber, err := strconv.Atoi(args[0])
			if err != nil || epicNumber <= 0 {
				return fmt.Errorf("epic-number must be a positive integer, got %q", args[0])
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			// The branch is created and pushed in this checkout, and names
			// #N of the repository it is pushed to (#2388).
			gitSvc, err := openGitService()
			if err != nil {
				return fmt.Errorf("open git service: %w", err)
			}
			if err := gitSvc.RequireOriginRepo(ownerPart + "/" + repoPart); err != nil {
				return fmt.Errorf("epic create-branch %s/%s#%d: %w", ownerPart, repoPart, epicNumber, err)
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}
			issueSvc := gh.NewIssueService(client)
			// Only the title names the branch, so no list is read.
			epicIssue, err := issueSvc.GetIssueWithRelations(cmd.Context(), ownerPart, repoPart, epicNumber, gh.NoRelations)
			if err != nil {
				return fmt.Errorf("fetch epic #%d: %w", epicNumber, err)
			}

			branchName, created, err := gitSvc.EnsureEpicBranch(epicNumber, epicIssue.Title)
			if err != nil {
				return fmt.Errorf("ensure epic branch: %w", err)
			}

			type result struct {
				Branch  string `json:"branch"`
				Created bool   `json:"created"`
			}
			res := result{Branch: branchName, Created: created}

			if outputJSON {
				return printJSON(res)
			}

			if created {
				fmt.Printf("Created epic branch: %s\n", branchName)
			} else {
				fmt.Printf("Epic branch already exists: %s\n", branchName)
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// --- project command ---

func projectCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "project",
		Short: "Project board operations (add, sync-status, sync-iteration, set-hours, set-estimate, set-field, drift-check, reconcile, view-list, view-create, ensure-fields)",
	}
	cmd.AddCommand(
		projectAddCmd(),
		projectSyncStatusCmd(),
		projectSyncIterationCmd(),
		projectSetHoursCmd(),
		projectSetEstimateCmd(),
		projectSetFieldCmd(),
		projectUpdateEstimatesCmd(),
		projectMoveStatusCmd(),
		projectDriftCheckCmd(),
		projectReconcileCmd(),
		projectViewListCmd(),
		projectViewCreateCmd(),
		projectResolveCmd(),
		projectEnsureFieldsCmd(),
	)
	return cmd
}

// validateStatusFlag normalizes lowercase status aliases to canonical board
// names and validates against the canonical Status enum. Returns the resolved
// canonical name, or an error listing valid values.
//
// The canonical enum mirrors the Status field options on the project board:
// Backlog, Ready, In progress, In review, Done. Lowercase aliases (ready,
// in-progress, in-review, done, backlog) are accepted and normalized.
//
// An empty input returns ("", nil) — callers treat that as "flag omitted".
// boardStatusTokens is the enum the `project sync-status` / `project
// move-status` POSITIONAL status argument accepts, in the spelling
// `github.mapStatusLabel` consumes. Order is the order the error message lists.
var boardStatusTokens = []string{
	"backlog", "ready", "in-progress", "in-review", "done", "blocked", "needs-info",
}

// normalizeBoardStatusArg validates the positional status argument for the
// board verbs and returns the canonical token (#1180).
//
// It accepts the BOARD'S OWN casing as well as the token: "In progress" is
// exactly how the status reads on the project board, so it is the natural
// thing for an operator to type, and rejecting it while accepting
// "in-progress" makes the verb a trap whose valid input differs cosmetically
// from the value it displays. `project add --status` already accepted board
// casing via validateStatusFlag; the positional verbs accepted NOTHING —
// no validation at all — and passed the raw string to GraphQL, where a bad
// value is either a no-op or a confusing field error long after the fact.
//
// Normalization is deliberately narrow: case-fold, trim, and treat a space
// like the hyphen. It does not guess at typos.
func normalizeBoardStatusArg(value string) (string, error) {
	folded := statusTokenFold(value)
	for _, token := range boardStatusTokens {
		if folded == token {
			return token, nil
		}
	}
	if strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("status argument is empty (valid: %s)", strings.Join(boardStatusTokens, ", "))
	}
	return "", fmt.Errorf(
		"invalid status %q (valid: %s; the board's own casing such as %q is accepted too)",
		value, strings.Join(boardStatusTokens, ", "), "In progress",
	)
}

// exactStatusArgs is the Args validator for the two-positional board verbs.
//
// cobra.ExactArgs renders "accepts 2 arg(s), received 1", which names neither
// argument nor the verb and — before SilenceUsage was set on these commands —
// was buried under a full usage dump that reads as help rather than refusal
// (#1180). This says what is missing and shows the working invocation.
func exactStatusArgs(verb string) cobra.PositionalArgs {
	return func(_ *cobra.Command, args []string) error {
		if len(args) == 2 {
			return nil
		}
		return fmt.Errorf(
			"%s needs two arguments: <issue-number> <status> (got %d: %v)\n"+
				"  valid statuses: %s\n"+
				"  example: nightgauge project %s 210 in-progress",
			verb, len(args), args, strings.Join(boardStatusTokens, ", "), verb,
		)
	}
}

// statusFlagErrorFunc turns cobra's bare "unknown flag: --status" into a
// message that names the positional form (#1180).
//
// `--status "In progress"` is the invocation that was actually typed, and it
// is a reasonable guess: `project add` really does take a --status FLAG. On
// these two verbs the status is positional, so the operator needs to be told
// the shape, not merely that a flag is unknown.
func statusFlagErrorFunc(verb string) func(*cobra.Command, error) error {
	return func(_ *cobra.Command, err error) error {
		if err != nil && strings.Contains(err.Error(), "--status") {
			return fmt.Errorf(
				"%w — %s takes the status as a POSITIONAL argument\n"+
					"  valid statuses: %s\n"+
					"  example: nightgauge project %s 210 in-progress",
				err, verb, strings.Join(boardStatusTokens, ", "), verb)
		}
		return err
	}
}

func validateStatusFlag(value string) (string, error) {
	if value == "" {
		return "", nil
	}

	aliases := map[string]string{
		"backlog":     "Backlog",
		"ready":       "Ready",
		"in-progress": "In progress",
		"in-review":   "In review",
		"done":        "Done",
	}
	canonical := map[string]bool{
		"Backlog":     true,
		"Ready":       true,
		"In progress": true,
		"In review":   true,
		"Done":        true,
	}

	resolved := value
	if mapped, ok := aliases[value]; ok {
		resolved = mapped
	}
	if !canonical[resolved] {
		return "", fmt.Errorf("invalid --status %q (valid: Backlog, Ready, In progress, In review, Done)", value)
	}
	return resolved, nil
}

func projectAddCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		status        string
		outputJSON    bool
		bulk          bool
		milestone     string
		labels        []string
	)

	cmd := &cobra.Command{
		Use:   "add [issue-number]",
		Short: "Add issue to project board with field mappings",
		Long: `Add an issue to the project board and set fields from its labels.

priority:*, size:* and status:* labels set the standard fields.
project.custom_fields in .nightgauge/config.yaml maps further label prefixes
to custom board fields (see docs/CUSTOM_FIELDS.md); the config is validated
before any network call, and a failed field write exits non-zero. --json
reports the custom fields set as "customFields". In --bulk
mode an issue whose field write fails counts as failed, and --json reports
each issue's fields under "items[].customFields". Re-running project add on an
issue already on the board re-syncs its fields from its current labels: a
mapped field with no matching label is cleared and reported with
"cleared": true.`,
		Args: cobra.MaximumNArgs(1),
		Example: `  nightgauge project add 42
  nightgauge project add 42 --status Ready
  nightgauge project add 42 --repo acme/platform
  nightgauge project add --bulk --label type:feature --json
  nightgauge project add --bulk --milestone "Sprint 1" --label type:bug`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Validate flags before any network calls so tests can run offline.
			if bulk && len(args) > 0 {
				return fmt.Errorf("--bulk and a positional issue number are mutually exclusive")
			}
			if !bulk {
				if _, err := validateStatusFlag(status); err != nil {
					return err
				}
			}

			// Resolve the board before any network call. A missing cross-repo
			// mapping is a config error and must be reportable without
			// credentials — otherwise an unmapped repo surfaces as "no GitHub
			// token available", naming the wrong problem.
			ownerPart, repoPart := splitRepo(owner, repo)
			var customFields []config.CustomFieldConfig
			if workdir, wdErr := os.Getwd(); wdErr == nil {
				if cfg, cfgErr := config.Load(workdir); cfgErr == nil && cfg != nil {
					resolved, resolveErr := resolveProjectNumber(cfg, cmd.Flags().Changed("project"), projectNumber, ownerPart, repoPart, workdir)
					if resolveErr != nil {
						return resolveErr
					}
					projectNumber = resolved
					customFields = cfg.CustomFields
				}
			}
			// A bad project.custom_fields is a config error, reported before
			// any network call (#3965).
			if err := customfields.Validate(customFields); err != nil {
				return err
			}
			if err := boardResolvedHook("project add", projectNumber); err != nil {
				return err
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}
			svc := gh.NewProjectService(client, ownerPart, projectNumber)

			if bulk {
				issueSvc := gh.NewIssueService(client)
				issues, err := issueSvc.ListIssues(cmd.Context(), ownerPart, repoPart, labels)
				if err != nil {
					return fmt.Errorf("list issues: %w", err)
				}

				// Client-side milestone filter (ListIssues doesn't support milestone server-side)
				if milestone != "" {
					filtered := issues[:0]
					for _, iss := range issues {
						if iss.Milestone == milestone {
							filtered = append(filtered, iss)
						}
					}
					issues = filtered
				}

				afterAdd := func(ctx context.Context, issue forgetypes.Issue, itemID string, issueLabels []string) ([]forgetypes.AppliedField, error) {
					return applyCustomFields(ctx, svc, customFields, itemID, issue.Number, issueLabels, cmd.ErrOrStderr())
				}
				result := svc.BulkAddIssues(cmd.Context(), ownerPart, repoPart, issues, afterAdd)

				if outputJSON {
					if err := printJSON(result); err != nil {
						return err
					}
					if result.Failed > 0 {
						return fmt.Errorf("%d issue(s) failed", result.Failed)
					}
					return nil
				}

				for _, item := range result.Items {
					for _, f := range item.CustomFields {
						printAppliedField(cmd.ErrOrStderr(), f, item.IssueNumber)
					}
				}

				fmt.Printf("Bulk add: %d total, %d added, %d skipped, %d failed\n",
					result.Total, result.Added, result.Skipped, result.Failed)
				for _, e := range result.Errors {
					fmt.Printf("  error: %s\n", e)
				}
				if result.Failed > 0 {
					return fmt.Errorf("%d issue(s) failed", result.Failed)
				}
				return nil
			}

			// Single-issue mode
			if len(args) == 0 {
				return fmt.Errorf("either provide an issue number or use --bulk")
			}
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}

			// Status already validated above (before client init).
			resolvedStatus, _ := validateStatusFlag(status)

			itemID, issueLabels, err := svc.AddIssueByNumberWithLabels(cmd.Context(), ownerPart, repoPart, number)
			if err != nil {
				return err
			}

			if resolvedStatus != "" {
				if err := svc.SetFields(cmd.Context(), ownerPart, repoPart, number, map[string]string{"Status": resolvedStatus}); err != nil {
					return fmt.Errorf("set status %s on #%d: %w", resolvedStatus, number, err)
				}
			}

			// Label → custom-field sync (#3965). Like --status, a failed field
			// write fails the verb.
			appliedFields, err := applyCustomFields(cmd.Context(), svc, customFields, itemID, number, issueLabels, cmd.ErrOrStderr())
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"itemId":        itemID,
					"issueNumber":   number,
					"repo":          ownerPart + "/" + repoPart,
					"result":        "added",
					"status":        resolvedStatus,
					"projectNumber": projectNumber,
					"customFields":  appliedFields,
				})
			}

			for _, a := range appliedFields {
				printAppliedField(cmd.ErrOrStderr(), a, number)
			}
			if resolvedStatus != "" {
				fmt.Printf("Added #%d to project board %s/%d (item: %s, status: %s)\n", number, ownerPart, projectNumber, itemID, resolvedStatus)
			} else {
				fmt.Printf("Added #%d to project board %s/%d (item: %s)\n", number, ownerPart, projectNumber, itemID)
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().StringVar(&status, "status", "", "Set Status field after add (Backlog, Ready, In progress, In review, Done). Atomic: non-zero exit if status assignment fails.")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&bulk, "bulk", false, "Add all open issues matching filters (mutually exclusive with positional issue-number)")
	cmd.Flags().StringVar(&milestone, "milestone", "", "Filter issues by milestone title (bulk mode only)")
	cmd.Flags().StringArrayVar(&labels, "label", nil, "Filter issues by label (repeatable, bulk mode only)")
	return cmd
}

// applyCustomFields writes the project.custom_fields values the issue's labels
// map to (#3965, #4079). Resolve warnings go to stderr; the first failed write
// stops and is returned. Single and bulk project add share it.
func applyCustomFields(ctx context.Context, w customfields.Writer, fields []config.CustomFieldConfig,
	itemID string, number int, labels []string, stderr io.Writer) ([]forgetypes.AppliedField, error) {
	assignments, warnings := customfields.Resolve(fields, labels)
	for _, warn := range warnings {
		fmt.Fprintf(stderr, "warning: #%d: %s\n", number, warn)
	}
	applied := []forgetypes.AppliedField{}
	for _, a := range assignments {
		if err := customfields.Apply(ctx, w, itemID, a); err != nil {
			return applied, fmt.Errorf("set custom field %s from label %q on #%d: %w", a.Field, a.Label, number, err)
		}
		applied = append(applied, forgetypes.AppliedField{Field: a.Field, Value: a.Value})
	}
	// Labels are the source of truth for mapped fields: a field no label maps
	// to is cleared, so a re-sync after removing its label drops the stale
	// value (#4079).
	for _, f := range customfields.Unlabeled(fields, labels) {
		if err := w.ClearField(ctx, itemID, f.Name); err != nil {
			return applied, fmt.Errorf("clear custom field %s on #%d: %w", f.Name, number, err)
		}
		applied = append(applied, forgetypes.AppliedField{Field: f.Name, Cleared: true})
	}
	return applied, nil
}

// printAppliedField reports one custom-field write or clear on stderr.
func printAppliedField(w io.Writer, f forgetypes.AppliedField, number int) {
	if f.Cleared {
		fmt.Fprintf(w, "Cleared %s on #%d\n", f.Field, number)
		return
	}
	fmt.Fprintf(w, "Set %s = %s on #%d\n", f.Field, f.Value, number)
}

func projectSyncStatusCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		onlyFrom      string
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "sync-status [issue-number] [status]",
		Short: "Update Status field via GraphQL",
		Long: `Update the Status field for an issue on the project board.

Status is a POSITIONAL argument, not a --status flag.

Valid statuses: backlog, ready, in-progress, in-review, done, blocked, needs-info
The board's own casing ("In progress", "In review") is accepted and normalized.
in-review is refused unless an open PR whose head branch names the issue exists.
--only-from writes only when the issue currently holds that status; otherwise it
writes nothing and exits non-zero with a "yielding <status>" error.

After the write, the verb runs scripts/automation-trigger.sh from the tree of
origin/<default-branch> of the git repository holding the working directory
(never the checkout's copy), when it exists there and that repository is the
target, with <issue> <new-status> <previous-status>. Its output goes to
stderr. A trigger failure is a warning: the status change is kept and the verb
exits 0. --json reports "automation": ok, failed or skipped.`,
		Args: exactStatusArgs("sync-status"),
		Example: `  nightgauge project sync-status 103 in-progress
  nightgauge project sync-status 103 "In progress"
  nightgauge project sync-status 103 done --repo nightgauge/other-repo
  nightgauge project sync-status 103 in-review --only-from "In progress"`,
		// #1180 — without this a rejected invocation dumps flags and global
		// flags below the error, which reads as help output; the operator who
		// filed this saw only the trailing block and took the run for a no-op.
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}
			// Validate BEFORE any board resolution or network call: a bad value
			// must cost nothing and must fail on the value, not downstream on a
			// GraphQL field error (or silently, which is what it did).
			status, err := normalizeBoardStatusArg(args[1])
			if err != nil {
				return err
			}
			if onlyFrom != "" {
				if onlyFrom, err = normalizeBoardStatusArg(onlyFrom); err != nil {
					return fmt.Errorf("--only-from: %w", err)
				}
			}

			res, err := writeStatusWithAutomation(cmd, statusWriteRequest{
				verb: "sync-status", owner: owner, repo: repo, project: projectNumber,
				issue: number, status: status, onlyFrom: onlyFrom,
			})
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"issueNumber":   number,
					"status":        status,
					"result":        "synced",
					"projectNumber": res.project,
					"automation":    res.automation,
				})
			}

			fmt.Printf("Synced #%d status → %s (board %s/%d)\n", number, status, res.owner, res.project)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().StringVar(&onlyFrom, "only-from", "", "Write only when the issue currently holds this status")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	cmd.SetFlagErrorFunc(statusFlagErrorFunc("sync-status"))
	return cmd
}

// statusWriteRequest is one Status change requested by `project sync-status`
// or `project move-status`.
type statusWriteRequest struct {
	verb, owner, repo string
	project, issue    int
	status, onlyFrom  string
}

// statusWriteResult reports where the status was written and what the
// automation trigger did.
type statusWriteResult struct {
	owner, repo string
	project     int
	automation  string
}

// writeStatusWithAutomation is the one status-write path shared by
// `project sync-status` and `project move-status` (#3965), so the two verbs
// cannot drift: board resolution from config, the --only-from and in-review
// guards, the Status write, then the status-change automation trigger
// (#3959). The trigger's failure is a warning; the written status stands.
func writeStatusWithAutomation(cmd *cobra.Command, req statusWriteRequest) (statusWriteResult, error) {
	ctx := cmd.Context()
	projectNumber := req.project
	// Resolve the board before any network call — see projectAddCmd.
	ownerPart, repoPart := splitRepo(req.owner, req.repo)
	if workdir, wdErr := os.Getwd(); wdErr == nil {
		if cfg, cfgErr := config.Load(workdir); cfgErr == nil && cfg != nil {
			resolved, resolveErr := resolveProjectNumber(cfg, cmd.Flags().Changed("project"), projectNumber, ownerPart, repoPart, workdir)
			if resolveErr != nil {
				return statusWriteResult{}, resolveErr
			}
			projectNumber = resolved
		}
	}
	if err := boardResolvedHook("project "+req.verb, projectNumber); err != nil {
		return statusWriteResult{}, err
	}

	client, err := clientFromConfig()
	if err != nil {
		return statusWriteResult{}, err
	}
	if err := requireCurrentStatus(ctx, gh.NewBoardService(client, ownerPart, projectNumber), ownerPart, repoPart, req.issue, req.status, req.onlyFrom); err != nil {
		return statusWriteResult{}, err
	}
	if err := requireOpenPRForInReview(ctx, client, ownerPart, repoPart, req.issue, req.status); err != nil {
		return statusWriteResult{}, err
	}
	// Read the previous status only when the default branch has the trigger
	// script. --only-from has already proved it.
	trigger := automationTriggerScript(ctx, cmd.ErrOrStderr(), ownerPart, repoPart)
	defer trigger.Close()
	previous, err := syncStatusWrite(ctx, client, ownerPart, repoPart, projectNumber, req.issue, req.status)
	if err != nil {
		return statusWriteResult{}, fmt.Errorf("%s #%d in %s/%s: %w", req.verb, req.issue, ownerPart, repoPart, enrichError(err))
	}
	// The write's own item lookup returns the status it replaced, so the board
	// item is read once (#3670). --only-from has already proved the previous
	// status and wins.
	prevStatus := req.onlyFrom
	if trigger != nil && prevStatus == "" {
		prevStatus = statusTokenFold(previous)
	}
	automation := runAutomationTrigger(ctx, cmd.ErrOrStderr(), trigger, req.issue, req.status, prevStatus)
	return statusWriteResult{owner: ownerPart, repo: repoPart, project: projectNumber, automation: automation}, nil
}

// syncStatusWrite writes the issue's Status on the board and returns the
// Status it replaced. A package var so the sync-status verb test can observe
// the write's order against the automation trigger without serving the
// project mutation.
var syncStatusWrite = func(
	ctx context.Context, client *gh.Client, owner, repo string, project, issue int, status string,
) (string, error) {
	return gh.NewProjectService(client, owner, project).SyncStatusReturningPrevious(ctx, owner, repo, issue, status)
}

// projectReconcileCmd is the board-wide backstop sweep that repairs post-merge
// state drift across the epic ↔ sub-issue ↔ board-Status triad (#3979/#3980/#3981).
func projectReconcileCmd() *cobra.Command {
	var (
		owner         string
		projectNumber int
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "reconcile",
		Short: "Reconcile post-merge state drift across the board (epic↔sub↔Status)",
		Long: `Sweep every item on the project board and repair post-merge state drift:

  - closed issues whose board Status is stale are synced to Done (#3981);
  - open epics whose sub-issues are all closed are auto-closed (#3980);
  - epics closed as completed that left sub-issues open have those orphaned
    subs closed so the autonomous picker does not re-spawn conflicting work (#3979).

Every action is idempotent — safe to run repeatedly and on a schedule. This is
the board-wide backstop for the post-merge hook, which already handles the
common case at merge time.`,
		Example: `  nightgauge project reconcile --project 6
  nightgauge project reconcile --project 6 --owner nightgauge --json`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			epicSvc := gh.NewEpicService(client)
			installEpicCheckout(epicSvc)
			res, err := epicSvc.ReconcileBoard(cmd.Context(), owner, projectNumber, getOwnerType(cmd))
			if err != nil {
				return fmt.Errorf("reconcile board %s/%d: %w", owner, projectNumber, enrichError(err))
			}

			if outputJSON {
				return printJSON(res)
			}

			fmt.Printf("Reconciled %d board items: %d synced to Done, %d epic(s) auto-closed, %d orphan sub(s) closed, %d flagged.\n",
				res.Checked, res.IssuesSyncedToDone, res.EpicsClosed, res.OrphanSubsClosed, res.OrphanSubsFlagged)
			for _, a := range res.Actions {
				switch a.Kind {
				case "issue_done":
					fmt.Printf("  Status→Done   #%-5d %-28s (was %q)\n", a.Number, a.Repo, a.Detail)
				case "epic_closed":
					fmt.Printf("  epic closed   #%-5d %s\n", a.Number, a.Repo)
				case "orphan_sub_closed":
					fmt.Printf("  orphan closed #%-5d %-28s (epic #%d)\n", a.Number, a.Repo, a.Epic)
				case "orphan_sub_flagged":
					if a.Epic != 0 {
						fmt.Printf("  FLAGGED sub   #%-5d %-28s (epic #%d) %s\n", a.Number, a.Repo, a.Epic, a.Detail)
					} else {
						fmt.Printf("  FLAGGED epic  #%-5d %-28s %s\n", a.Number, a.Repo, a.Detail)
					}
				}
			}
			for _, w := range res.Warnings {
				fmt.Fprintf(os.Stderr, "  warning: %s\n", w)
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization (project owner)")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	_ = cmd.MarkFlagRequired("project") // cobra MarkFlagRequired never errors for known flags
	return cmd
}

func projectSyncIterationCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "sync-iteration [issue-number] [iteration]",
		Short: "Update Iteration field",
		Args:  cobra.ExactArgs(2),
		Example: `  nightgauge project sync-iteration 103 "Sprint 5"
  nightgauge project sync-iteration 103 "2026-Q1"`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}
			iteration := args[1]

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewProjectService(client, ownerPart, projectNumber)
			if err := svc.SyncIteration(cmd.Context(), ownerPart, repoPart, number, iteration); err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"issueNumber": number,
					"iteration":   iteration,
					"result":      "synced",
				})
			}

			fmt.Printf("Synced #%d iteration → %s\n", number, iteration)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func projectSetHoursCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "set-hours [issue-number] [hours]",
		Short: "Set Hours estimate field",
		Args:  cobra.ExactArgs(2),
		Example: `  nightgauge project set-hours 295 24.5
  nightgauge project set-hours 295 12`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}
			hours, err := strconv.ParseFloat(args[1], 64)
			if err != nil {
				return fmt.Errorf("invalid hours value: %s", args[1])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewProjectService(client, ownerPart, projectNumber)
			if err := svc.SetHours(cmd.Context(), ownerPart, repoPart, number, hours); err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"issueNumber": number,
					"hours":       hours,
					"result":      "set",
				})
			}

			fmt.Printf("Set #%d hours → %.1f\n", number, hours)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func projectSetEstimateCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "set-estimate [issue-number]",
		Short: "Set Estimate field from Size label (skips if already set)",
		Long: `Derives the story-point Estimate from the issue's Size label and sets it on
the project board. The field is only written when it is currently empty — manual
estimates are never overwritten.

Default mapping: XS=1, S=2, M=3, L=5, XL=8.
Override via project.size_to_estimate in .nightgauge/config.yaml.`,
		Args: cobra.ExactArgs(1),
		Example: `  nightgauge project set-estimate 2659
  nightgauge project set-estimate 2659 --repo nightgauge/nightgauge`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			// Load mapping from config (falls back to default if not set)
			mapping := gh.DefaultSizeToEstimate()
			if workdir, wdErr := os.Getwd(); wdErr == nil {
				if cfg, cfgErr := config.Load(workdir); cfgErr == nil && len(cfg.SizeToEstimate) > 0 {
					mapping = cfg.SizeToEstimate
				}
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewProjectService(client, ownerPart, projectNumber)

			// Fetch issue labels, then set estimate
			issueSvc := gh.NewIssueService(client)
			issue, err := issueSvc.GetIssueWithRelations(cmd.Context(), ownerPart, repoPart, number, gh.NoRelations)
			if err != nil {
				return fmt.Errorf("fetch issue #%d: %w", number, err)
			}

			if err := svc.SetEstimateFromLabels(cmd.Context(), ownerPart, repoPart, number, issue.Labels, mapping); err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"issueNumber": number,
					"result":      "set",
				})
			}

			fmt.Printf("Set estimate on #%d from Size label\n", number)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// validateSetFieldDates validates the --start-date and --target-date flags for
// "project set-field" before any API call is made. Both are optional; an empty
// string skips validation for that flag.
func validateSetFieldDates(startDate, targetDate string) error {
	if startDate != "" && !isValidDate(startDate) {
		return fmt.Errorf("--start-date %q is not a valid YYYY-MM-DD date", startDate)
	}
	if targetDate != "" && !isValidDate(targetDate) {
		return fmt.Errorf("--target-date %q is not a valid YYYY-MM-DD date", targetDate)
	}
	return nil
}

func projectSetFieldCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		priority      string
		size          string
		status        string
		startDate     string
		targetDate    string
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "set-field [issue-number]",
		Short: "Set Priority, Size, Status, and/or date fields on a project board item",
		Long: `Set one or more fields on a project board item by issue number.
This is the fallback for when 'project add' does not set fields automatically
(e.g., when the binary is unavailable and raw GraphQL was used to add the item).`,
		Args: cobra.ExactArgs(1),
		Example: `  nightgauge project set-field 170 --priority P0 --size M --status Ready
  nightgauge project set-field 42 --status "In progress"
  nightgauge project set-field 300 --priority P1
  nightgauge project set-field 42 --start-date 2026-05-01 --target-date 2026-05-15`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}

			fields := make(map[string]string)
			if priority != "" {
				fields["Priority"] = priority
			}
			if size != "" {
				fields["Size"] = size
			}
			if status != "" {
				fields["Status"] = status
			}

			// Validate date flags before making any API calls
			if err := validateSetFieldDates(startDate, targetDate); err != nil {
				return err
			}

			if len(fields) == 0 && startDate == "" && targetDate == "" {
				return fmt.Errorf("at least one of --priority, --size, --status, --start-date, or --target-date is required")
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewProjectService(client, ownerPart, projectNumber)

			if len(fields) > 0 {
				if err := svc.SetFields(cmd.Context(), ownerPart, repoPart, number, fields); err != nil {
					return err
				}
			}

			if startDate != "" {
				if err := svc.SetDateFieldByNumber(cmd.Context(), ownerPart, repoPart, number, "Start date", startDate); err != nil {
					return fmt.Errorf("set Start date=%s on #%d: %w", startDate, number, err)
				}
			}
			if targetDate != "" {
				if err := svc.SetDateFieldByNumber(cmd.Context(), ownerPart, repoPart, number, "Target date", targetDate); err != nil {
					return fmt.Errorf("set Target date=%s on #%d: %w", targetDate, number, err)
				}
			}

			if outputJSON {
				result := map[string]interface{}{
					"issueNumber": number,
					"fields":      fields,
					"result":      "set",
				}
				if startDate != "" {
					result["startDate"] = startDate
				}
				if targetDate != "" {
					result["targetDate"] = targetDate
				}
				return printJSON(result)
			}

			fmt.Printf("Set fields on #%d:", number)
			for k, v := range fields {
				fmt.Printf(" %s=%s", k, v)
			}
			if startDate != "" {
				fmt.Printf(" start-date=%s", startDate)
			}
			if targetDate != "" {
				fmt.Printf(" target-date=%s", targetDate)
			}
			fmt.Println()
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().StringVar(&priority, "priority", "", "Priority value (P0, P1, P2, P3)")
	cmd.Flags().StringVar(&size, "size", "", "Size value (XS, S, M, L, XL)")
	cmd.Flags().StringVar(&status, "status", "", "Status value (Backlog, Ready, In progress, In review, Done)")
	cmd.Flags().StringVar(&startDate, "start-date", "", "Start date in YYYY-MM-DD format")
	cmd.Flags().StringVar(&targetDate, "target-date", "", "Target date in YYYY-MM-DD format")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func projectUpdateEstimatesCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "update-estimates [epic-number]",
		Short: "Roll up sub-issue estimates for an epic",
		Args:  cobra.ExactArgs(1),
		Example: `  nightgauge project update-estimates 295
  nightgauge project update-estimates 1543`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid epic number: %s", args[0])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewProjectService(client, ownerPart, projectNumber)
			totalHours, err := svc.UpdateEpicEstimates(cmd.Context(), ownerPart, repoPart, number)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"epicNumber": number,
					"totalHours": totalHours,
					"result":     "updated",
				})
			}

			fmt.Printf("Updated epic #%d estimates → %.1f hours (%.1f days)\n", number, totalHours, totalHours/8)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func projectMoveStatusCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "move-status [issue-number] [status]",
		Short: "Move issue/epic through statuses",
		Long: `Transition an issue or epic status.

Status is a POSITIONAL argument, not a --status flag.

Valid statuses: backlog, ready, in-progress, in-review, done, blocked, needs-info
The board's own casing ("In progress", "In review") is accepted and normalized.
in-review is refused unless an open PR whose head branch names the issue exists.

move-status and sync-status share one status-write path (#3965): the board is
resolved from config the same way, and after the write the verb runs the
status-change automation trigger exactly as sync-status does (see
"nightgauge project sync-status --help"). A trigger failure is a warning: the
status change is kept and the verb exits 0. --json reports "automation": ok,
failed or skipped.`,
		Args: exactStatusArgs("move-status"),
		Example: `  nightgauge project move-status 295 in-review
  nightgauge project move-status 295 done`,
		// #1180 — move-status shares sync-status's shape exactly (same enum in
		// its Long text, same unvalidated positional, same usage-as-refusal),
		// so it gets the same treatment rather than being left as the next
		// report of this bug.
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}
			status, err := normalizeBoardStatusArg(args[1])
			if err != nil {
				return err
			}

			res, err := writeStatusWithAutomation(cmd, statusWriteRequest{
				verb: "move-status", owner: owner, repo: repo, project: projectNumber,
				issue: number, status: status,
			})
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"issueNumber":   number,
					"status":        status,
					"result":        "moved",
					"projectNumber": res.project,
					"automation":    res.automation,
				})
			}

			fmt.Printf("Moved #%d → %s\n", number, status)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	cmd.SetFlagErrorFunc(statusFlagErrorFunc("move-status"))
	return cmd
}

func projectDriftCheckCmd() *cobra.Command {
	var (
		owner         string
		projectNumber int
		fix           bool
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "drift-check",
		Short: "Audit field drift across project items",
		Long:  "Compare issue labels against project board field values and report mismatches.",
		Example: `  nightgauge project drift-check
  nightgauge project drift-check --fix
  nightgauge project drift-check --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			svc := gh.NewProjectService(client, owner, projectNumber)

			if fix {
				fixed, err := svc.DriftFix(cmd.Context())
				if err != nil {
					return err
				}

				if outputJSON {
					return printJSON(map[string]interface{}{
						"fixed": fixed,
						"count": len(fixed),
					})
				}

				if len(fixed) == 0 {
					fmt.Println("No drift detected — all fields match labels.")
					return nil
				}

				fmt.Printf("Fixed %d field drifts:\n", len(fixed))
				for _, d := range fixed {
					fmt.Printf("  #%-5d %-10s %s → %s (%s)\n", d.IssueNumber, d.FieldName, d.Actual, d.Expected, d.Repo)
				}
				return nil
			}

			drifts, err := svc.DriftCheck(cmd.Context())
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"drifts": drifts,
					"count":  len(drifts),
				})
			}

			if len(drifts) == 0 {
				fmt.Println("No drift detected — all fields match labels.")
				return nil
			}

			fmt.Printf("Field Drift Report (%d mismatches):\n", len(drifts))
			fmt.Println(strings.Repeat("=", 60))
			for _, d := range drifts {
				fmt.Printf("  #%-5d %-12s %-10s expected: %-4s actual: %-4s (%s)\n",
					d.IssueNumber, d.Title, d.FieldName, d.Expected, d.Actual, d.Repo)
			}
			fmt.Printf("\nRun with --fix to correct these drifts.\n")
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().BoolVar(&fix, "fix", false, "Fix detected drift (update board fields to match labels)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func projectEnsureFieldsCmd() *cobra.Command {
	var (
		owner         string
		projectNumber int
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "ensure-fields",
		Short: "Create or update required project board fields (Status, Priority, Size, Start date, Target date, Estimate)",
		Long: `Idempotently create the standard 6 project board fields for Nightgauge:
  - Status (SINGLE_SELECT): Backlog, Ready, In progress, In review, Done
  - Priority (SINGLE_SELECT): P0, P1, P2, P3
  - Size (SINGLE_SELECT): XS, S, M, L, XL
  - Start date (DATE)
  - Target date (DATE)
  - Estimate (NUMBER)

Existing fields with all required options are left untouched. Missing options are added
to existing SINGLE_SELECT fields (full option set is replaced). Field IDs are included
in JSON output so skills can consume them without a separate fields query.

Safe to run multiple times — idempotent.`,
		Example: `  nightgauge project ensure-fields --number 5
  nightgauge project ensure-fields --number 5 --owner nightgauge --json
  nightgauge project ensure-fields --number 5 --owner-type user --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if projectNumber == 0 {
				return fmt.Errorf("--number is required")
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerType := getOwnerType(cmd)
			svc := gh.NewProjectService(client, owner, projectNumber, ownerType)
			result, err := svc.EnsureFields(cmd.Context(), gh.DefaultFieldSchema())
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(result)
			}

			if len(result.Created) > 0 {
				fmt.Printf("Created: %s\n", strings.Join(result.Created, ", "))
			}
			if len(result.Updated) > 0 {
				fmt.Printf("Updated: %s\n", strings.Join(result.Updated, ", "))
			}
			if len(result.Already) > 0 {
				fmt.Printf("Already: %s\n", strings.Join(result.Already, ", "))
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization or user")
	cmd.Flags().IntVar(&projectNumber, "number", 0, "Project board number (required)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// --- run command ---

// resolveStageAdapter picks the CLI stage adapter for a scheduler that THIS
// process executes itself (`run`, `queue run`, `autonomous run`), and returns
// the raw explicit override alongside it so per-stage adapter config
// (pipeline.stage_adapters.<stage>) can still apply when nothing was pinned.
// Precedence: --adapter flag > NIGHTGAUGE_ADAPTER > ui.core.adapter >
// claude-headless. `serve` deliberately does NOT call this — in IPC mode the
// adapter is nil and stages run through the extension's IpcStageRunner.
func resolveStageAdapter(flagValue, configDefault string) (adapters.SkillRunner, string, error) {
	adapter, err := adapters.NewRegistry().Resolve(flagValue, configDefault)
	if err != nil {
		return nil, "", fmt.Errorf("adapter: %w", err)
	}
	explicit := flagValue
	if explicit == "" {
		explicit = os.Getenv("NIGHTGAUGE_ADAPTER")
	}
	return adapter, explicit, nil
}

// resolveRunAdapter is the adapter `run` executes its stages on: the
// ui.core.adapter default of runCfg, when it loaded (cfgErr nil), passed to
// resolveStageAdapter with adapterName as the flag. A headless `serve`
// executing a platform trigger resolves its adapter here too (#3586).
func resolveRunAdapter(adapterName string, runCfg *config.Config, cfgErr error) (adapters.SkillRunner, string, error) {
	globalAdapterDefault := ""
	if cfgErr == nil && runCfg != nil && runCfg.UI != nil && runCfg.UI.Core != nil {
		globalAdapterDefault = runCfg.UI.Core.Adapter
	}
	return resolveStageAdapter(adapterName, globalAdapterDefault)
}

func runCmd() *cobra.Command {
	var (
		owner         string
		projectNumber int
		auto          bool
		pollSeconds   int
		maxPerRepo    int
		issueNumber   int
		adapterName   string
		repoName      string
		private       bool
	)

	cmd := &cobra.Command{
		Use:   "run [issue number]",
		Short: "Run pipeline for next ready issue or continuously with --auto",
		Example: `  nightgauge run 1311                    # Run pipeline for specific issue in this checkout's repo
  nightgauge run 1311 --repo acme/other-repo  # Run it in another repo
  nightgauge run 1311 --adapter codex    # Run with Codex adapter
  nightgauge run 1311 --private          # Keep the run private on the hosted service
  nightgauge run --project 5              # Pick next ready issue and run
  nightgauge run --auto --project 5       # Run continuously`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// SIGINT/SIGTERM cancel the run and stop every stage's process
			// group before the command returns (#2171).
			sigCtx, shutdown := withStageShutdown(cmd.Context())
			defer shutdown()
			cmd.SetContext(sigCtx)

			// Accept issue number as positional arg or flag
			if len(args) > 0 && issueNumber == 0 {
				num, err := strconv.Atoi(args[0])
				if err != nil {
					return fmt.Errorf("invalid issue number: %s", args[0])
				}
				issueNumber = num
			}

			// Runs the autonomous loop starts are team-visible (#2400): private
			// is a choice a member makes for one run they start.
			if private && auto {
				return errors.New("--private applies to a run you start; runs --auto starts are team-visible")
			}
			visibility := ""
			if private {
				visibility = state.VisibilityPrivate
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			// Resolve adapter through the canonical chain (#54):
			// --adapter flag > NIGHTGAUGE_ADAPTER env > ui.core.adapter config
			// > claude-headless. Per-stage overrides
			// (pipeline.stage_adapters.<stage>) apply inside the scheduler's
			// stage loop unless the flag/env pinned the adapter explicitly.
			cwd, _ := os.Getwd()
			onFailureStatus := "ready"
			runCfg, cfgLoadErr := config.Load(cwd)
			if cfgLoadErr == nil && runCfg != nil {
				if runCfg.Autonomous != nil {
					onFailureStatus = runCfg.Autonomous.ResolvedOnFailureStatus()
				}
			}
			adapter, adapterExplicit, err := resolveRunAdapter(adapterName, runCfg, cfgLoadErr)
			if err != nil {
				return err
			}
			fmt.Printf("Using adapter: %s\n", adapter.Name())
			excludeLabels := config.DefaultExcludeLabels
			if cfgLoadErr == nil && runCfg != nil && runCfg.Autonomous != nil {
				excludeLabels = runCfg.Autonomous.ResolvedExcludeLabels()
			}
			sched := orchestrator.NewScheduler(client, runSchedulerConfig(auto, orchestrator.SchedulerConfig{
				Owner:           owner,
				OwnerType:       getOwnerType(cmd),
				ProjectNumber:   projectNumber,
				MaxPerRepo:      maxPerRepo,
				WorkspaceRoot:   cwd,
				Adapter:         adapter,
				AdapterExplicit: adapterExplicit,
				OnFailureStatus: onFailureStatus,
				ExcludeLabels:   excludeLabels,
				RuntimeConfig:   runCfg,
			}))

			// Root a cross-repo run at its TARGET repo, and refuse the run when
			// that repo cannot be resolved (#882).
			sched.WithWorkspaceRepoRegistry(cwd)

			// Identity preflight gate (#4068): assert the resolved per-repo
			// identity has push before dispatch. Skips when no github_user is
			// configured (nil checker = gate disabled).
			wireIdentityChecker(sched, cwd)

			// Stage progress to stdout, phase progress to stderr, and both,
			// with the scheduler's own log lines, to the run's session log
			// (#1903) so a terminal-started run's output outlives the terminal.
			progress, restoreLog := wireRunProgress(sched, cwd, os.Stdout, os.Stderr)
			defer restoreLog()

			if auto {
				interval := time.Duration(pollSeconds) * time.Second
				// Hold new dispatch to the platform's workspace throttle,
				// followed through the workspace's daemon (#2352), read once
				// before the first poll.
				throttle := orchestrator.NewDispatchThrottle()
				sched.SetDispatchThrottle(throttle)
				startFollowingDaemonWorkspaceThrottle(cmd.Context(), throttle, daemonThrottleInterval,
					func(ctx context.Context) (ipc.PlatformWorkspaceThrottleResult, error) {
						return readDaemonWorkspaceThrottle(ctx, cwd)
					})
				return sched.RunAuto(cmd.Context(), interval)
			}

			// Run specific issue if provided
			if issueNumber > 0 {
				repo, repoErr := resolveRunTargetRepo(cmd, runCfg, owner, repoName)
				if repoErr != nil {
					return repoErr
				}
				if err := manualDispatchGate(cmd.Context(), sched, repo, issueNumber); err != nil {
					return err
				}
				if err := refuseHeldIssue(sched, repo, issueNumber); err != nil {
					return err
				}
				fmt.Printf("Running #%d in %s\n", issueNumber, repo)
				progress.Track(repo, issueNumber)
				sched.QueueAdd(orchestrator.QueueEntry{
					Repo:        repo,
					IssueNumber: issueNumber,
					Visibility:  visibility,
				})
				summary, runErr := sched.RunQueue(cmd.Context())
				return finishQueueRun(cmd, summary, runErr)
			}

			// Single run: pick next ready issue and execute
			item, err := sched.PickNext(cmd.Context())
			if err != nil {
				return err
			}
			if item == nil {
				fmt.Println("No ready items to process.")
				return nil
			}

			if err := refuseHeldIssue(sched, item.Repo, item.Number); err != nil {
				return err
			}
			fmt.Printf("Running #%d: %s (%s, %s)\n", item.Number, item.Title, item.Priority, item.Repo)
			progress.Track(item.Repo, item.Number)
			sched.QueueAdd(orchestrator.QueueEntry{
				Repo:        item.Repo,
				IssueNumber: item.Number,
				Visibility:  visibility,
			})
			summary, runErr := sched.RunQueue(cmd.Context())
			return finishQueueRun(cmd, summary, runErr)
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().BoolVar(&auto, "auto", false, "Run continuously, polling for ready items")
	cmd.Flags().IntVar(&pollSeconds, "poll", 30, "Poll interval in seconds (with --auto)")
	cmd.Flags().IntVar(&maxPerRepo, "max-per-repo", 1, "Max concurrent pipelines per repo")
	cmd.Flags().IntVar(&issueNumber, "issue", 0, "Specific issue number to run")
	cmd.Flags().StringVar(&repoName, "repo", "", "Target repository for an explicit issue number (owner/repo, or a bare name resolved against --owner). Defaults to this checkout's configured repo.")
	cmd.Flags().StringVar(&adapterName, "adapter", "", adapterFlagUsage("AI adapter", ""))
	cmd.Flags().BoolVar(&private, "private", false, "Keep this run private on the hosted service: only you can read it there; "+
		"owners and admins still see that it exists and what it cost. Work on GitHub (branches, pull requests, "+
		"comments) follows the repository's permissions. Not with --auto")

	// `nightgauge run state {get,set,resume,discard,detect}` —
	// durable run-state.json (Issue #3238).
	cmd.AddCommand(runstatecmd.Cmd())

	return cmd
}

// runSchedulerConfig finishes `run`'s scheduler config. A non-auto run
// executes only the issue it was given: its queue is memory-only, so it never
// loads, runs, records or rewrites the checkout's persisted queue, which a
// daemon may own (#3937). --auto is the checkout's own executor and keeps it.
func runSchedulerConfig(auto bool, cfg orchestrator.SchedulerConfig) orchestrator.SchedulerConfig {
	cfg.EphemeralQueue = !auto
	return cfg
}

// heldIssueRootResolver resolves the checkout a run of repo is rooted at.
type heldIssueRootResolver interface {
	RepoRoot(repo string) (string, error)
}

// refuseHeldIssue refuses `run <N>` when another live process — the daemon
// or a second terminal — is already running issue N in the TARGET repo's
// clone (#3937): a cross-repo run is scanned where it will run, never in the
// launch clone, where the same number may be an unrelated issue. Returning
// before RunQueue means no stage starts and no history record is written. A
// target or scan that cannot be resolved is logged, not fatal: RunQueue then
// refuses an unresolvable target itself (#882).
func refuseHeldIssue(roots heldIssueRootResolver, repo string, issue int) error {
	root, err := roots.RepoRoot(repo)
	if err != nil {
		log.Printf("run: could not resolve %s to check whether #%d is already running: %v", repo, issue, err)
		return nil
	}
	holder, held, err := state.LiveIssueHolder(root, issue)
	if err != nil {
		log.Printf("run: could not check whether #%d is already running: %v", issue, err)
		return nil
	}
	if !held {
		return nil
	}
	return fmt.Errorf("issue #%d is already being run by %s; stop it or wait for it to finish",
		issue, holder.Describe())
}

// resolveRunTargetRepo decides which repository `nightgauge run <issue>` acts
// on.
//
// This used to be a string literal — fmt.Sprintf("%s/nightgauge", owner) — so
// the explicit-issue path could not target anything but the core repo,
// whatever checkout it ran from and whatever --project said (#1553). Issue
// numbers collide across repositories, which makes that more than a "not
// found on board" annoyance: `nightgauge run 812` from a sibling repo's checkout
// would, if core#812 happened to be Ready on board 3, plan, edit and open a
// pull request against a repository the operator never named.
//
// Precedence is --repo, then the checkout's own configured repo. There is
// deliberately no default: guessing the repo is the bug, and refusing matches
// how a cross-repo run root already behaves when it cannot be resolved (#882).
func resolveRunTargetRepo(cmd *cobra.Command, cfg *config.Config, ownerFlag, repoFlag string) (string, error) {
	owner := strings.TrimSpace(ownerFlag)
	// --owner carries a non-empty default, so an unchanged flag must not beat
	// the checkout's configured owner.
	if cfg != nil && !cmd.Flags().Changed("owner") && strings.TrimSpace(cfg.Owner) != "" {
		owner = strings.TrimSpace(cfg.Owner)
	}

	repo := strings.TrimSpace(repoFlag)
	fromFlag := repo != ""
	if repo == "" && cfg != nil {
		repo = strings.TrimSpace(cfg.DefaultRepo)
	}
	if repo == "" {
		return "", errors.New("cannot tell which repository this issue belongs to: " +
			"no --repo was given and this checkout's .nightgauge/config.yaml sets no `repo:`. " +
			"Pass --repo <owner/repo>, or run from the checkout that owns the issue")
	}

	// An owner-qualified value wins outright — it is the most explicit thing
	// either source can say.
	if strings.Contains(repo, "/") {
		parts := strings.SplitN(repo, "/", 2)
		qualifiedOwner := strings.TrimSpace(parts[0])
		qualifiedRepo := strings.TrimSpace(parts[1])
		if qualifiedOwner == "" || qualifiedRepo == "" || strings.Contains(qualifiedRepo, "/") {
			if fromFlag {
				return "", fmt.Errorf("invalid --repo %q: want owner/repo", repoFlag)
			}
			return "", fmt.Errorf("invalid `repo:` %q in this checkout's config: want owner/repo or a bare repository name", repo)
		}
		return qualifiedOwner + "/" + qualifiedRepo, nil
	}

	if owner == "" {
		return "", fmt.Errorf("cannot tell which owner repository %q belongs to: pass --repo <owner/repo>", repo)
	}
	return owner + "/" + repo, nil
}

// --- queue command ---

func queueCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "queue",
		Short: "Manage the issue execution queue",
	}
	cmd.AddCommand(queueAddCmd(), queueListCmd(), queueRunCmd(), queueClearCmd(), queueRemoveCmd())
	return cmd
}

// queueScheduler is a package-level scheduler for queue operations.
// Lazily initialized on first queue command that needs it.
var queueScheduler *orchestrator.Scheduler

func getQueueScheduler(owner string, projectNumber int) (*orchestrator.Scheduler, error) {
	if queueScheduler != nil {
		return queueScheduler, nil
	}
	client, err := clientFromConfig()
	if err != nil {
		return nil, err
	}
	cwd, _ := os.Getwd()
	// Resolve owner type, failure status, and concurrency policy from config.
	var ot gh.OwnerType
	onFailureStatus := "ready"
	rc := config.ResolveConcurrency(nil) // defaults (workspace 3, per_repo 1)
	var repoOverrides map[string]int
	excludeLabels := config.DefaultExcludeLabels
	var runtimeCfg *config.Config
	if cfg, err := config.Load(cwd); err == nil {
		runtimeCfg = cfg
		ot = gh.ParseOwnerType(cfg.OwnerType)
		if cfg.Autonomous != nil {
			onFailureStatus = cfg.Autonomous.ResolvedOnFailureStatus()
			excludeLabels = cfg.Autonomous.ResolvedExcludeLabels()
		}
		rc = config.ResolveConcurrency(cfg)
		if cfg.Concurrency != nil {
			repoOverrides = cfg.Concurrency.RepositoryOverrides
		}
	}
	queueScheduler = orchestrator.NewScheduler(client, orchestrator.SchedulerConfig{
		Owner:                    owner,
		OwnerType:                ot,
		ProjectNumber:            projectNumber,
		MaxPerRepo:               rc.PerRepoMax,
		RepoConcurrencyOverrides: repoOverrides,
		WorkspaceRoot:            cwd,
		Adapter:                  adapters.NewClaudeAdapter(),
		OnFailureStatus:          onFailureStatus,
		ExcludeLabels:            excludeLabels,
		RuntimeConfig:            runtimeCfg,
	})
	// Root a cross-repo run at its TARGET repo, and refuse the run when that
	// repo cannot be resolved (#882). `queue add --repo <other/repo>` is the
	// documented way to queue cross-repo work, so this is the path that needs
	// it most.
	queueScheduler.WithWorkspaceRepoRegistry(cwd)
	// Identity preflight gate (#4068): skips when no github_user is configured.
	wireIdentityChecker(queueScheduler, cwd)
	return queueScheduler, nil
}

func queueAddCmd() *cobra.Command {
	var (
		repo          string
		owner         string
		projectNumber int
	)

	cmd := &cobra.Command{
		Use:   "add [issue numbers...]",
		Short: "Add issues to the execution queue",
		Long: `Add issues to the execution queue. An epic is expanded into its sub-issues.

An issue the queue could not run is refused here, with the reason and the
command that clears it, instead of being dropped at run time: a repository
this workspace has no checkout of, an issue not on the queue's board, or a
human-only label (autonomous.exclude_labels). Exit status is 1 when any
issue was refused.`,
		Args:    cobra.MinimumNArgs(1),
		Example: `  nightgauge queue add 1311 1319 1320`,
		RunE: func(cmd *cobra.Command, args []string) error {
			sched, err := getQueueScheduler(owner, projectNumber)
			if err != nil {
				return err
			}

			if !strings.Contains(repo, "/") {
				repo = owner + "/" + repo
			}
			// Parse owner/repo from the --repo flag ("owner/repo" format).
			parts := strings.SplitN(repo, "/", 2)
			if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
				return fmt.Errorf("--repo must be in owner/repo format, got: %s", repo)
			}
			repoOwner, repoName := parts[0], parts[1]

			client, err := clientFromConfig()
			if err != nil {
				return err
			}
			issueSvc := gh.NewIssueService(client)
			ctx := context.Background()
			var cfg *config.Config
			if wd, wdErr := os.Getwd(); wdErr == nil {
				if c, cfgErr := config.Load(wd); cfgErr == nil {
					cfg = c
				}
			}
			ready := newReadinessChecker(cfg, ghPlacementReader{client: client}, projectNumber)
			ready.excludeLabels = sched.ExcludeLabels()
			refused := 0

			for _, arg := range args {
				num, err := strconv.Atoi(arg)
				if err != nil {
					return fmt.Errorf("invalid issue number: %s", arg)
				}

				// Labels and title decide how to queue it; EnqueueEpic reads
				// an epic's lists itself.
				issue, err := issueSvc.GetIssueWithRelations(ctx, repoOwner, repoName, num, gh.NoRelations)
				if err != nil {
					return fmt.Errorf("fetch issue #%d: %w", num, err)
				}

				if ibqueue.IsEpic(issue.Labels) {
					fmt.Printf("Epic detected: #%d — %s. Expanding sub-issues...\n", num, issue.Title)
					if err := sched.EnqueueEpic(ctx, repoOwner, repoName, num, issue.Title, issue.Labels, nil, ""); err != nil {
						return fmt.Errorf("enqueue epic #%d: %w", num, err)
					}
					queued := sched.QueueList()
					fmt.Printf("Enqueued sub-issues of epic #%d (%d items in queue)\n", num, len(queued))
				} else {
					// Refuse what the queue could not run (#3278), including a
					// human-only issue (#317), rather than dropping it later.
					reasons, err := queueAddRefusals(ctx, sched, ready, repoOwner, repoName, num)
					if err != nil {
						return fmt.Errorf("check #%d: %w", num, err)
					}
					if len(reasons) > 0 {
						refused++
						for _, r := range reasons {
							fmt.Printf("Refused #%d (%s): %s\n", num, repo, formatSkipReason(r))
						}
						continue
					}
					sched.QueueAdd(orchestrator.QueueEntry{
						Repo:        repo,
						IssueNumber: num,
					})
					fmt.Printf("Queued #%d (%s)\n", num, repo)
				}
			}
			if refused > 0 {
				cmd.SilenceUsage = true
				return fmt.Errorf("refused %d of %d issue(s)", refused, len(args))
			}
			return nil
		},
	}

	requiredRepoNameFlag(cmd, &repo, "Repository for queued issues (owner/name or name)")
	ownerFlag(cmd, &owner, "GitHub organization")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	return cmd
}

func queueListCmd() *cobra.Command {
	var (
		owner         string
		projectNumber int
	)

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List queued issues",
		RunE: func(cmd *cobra.Command, args []string) error {
			sched, err := getQueueScheduler(owner, projectNumber)
			if err != nil {
				return err
			}

			entries := sched.QueueList()
			if len(entries) == 0 {
				fmt.Println("Queue is empty.")
				return nil
			}

			for i, e := range entries {
				fmt.Println(formatQueueListEntry(i+1, e))
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	return cmd
}

// formatQueueListEntry renders one `queue list` line; a dropped item names
// why the queue did not run it (#3278).
func formatQueueListEntry(pos int, e orchestrator.QueueEntry) string {
	line := fmt.Sprintf("%d. #%d (%s)", pos, e.IssueNumber, e.Repo)
	if e.Status == orchestrator.QueueStatusDropped {
		line += " — dropped: " + e.DropReason
	}
	return line
}

func queueRunCmd() *cobra.Command {
	var (
		owner         string
		projectNumber int
	)

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Process all queued issues sequentially",
		RunE: func(cmd *cobra.Command, args []string) error {
			sched, err := getQueueScheduler(owner, projectNumber)
			if err != nil {
				return err
			}

			runnable := 0
			for _, e := range sched.QueueList() {
				if e.Status != orchestrator.QueueStatusDropped {
					runnable++
				}
			}
			if runnable == 0 {
				fmt.Println("Nothing to run. Use 'queue add' first; 'queue list' shows dropped items and why.")
				return nil
			}

			fmt.Printf("Processing %d queued issues...\n", runnable)
			summary, runErr := sched.RunQueue(cmd.Context())
			return finishQueueRun(cmd, summary, runErr)
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	return cmd
}

func queueRemoveCmd() *cobra.Command {
	var (
		owner         string
		projectNumber int
	)

	cmd := &cobra.Command{
		Use:     "remove [issue number]",
		Short:   "Remove an issue from the queue",
		Args:    cobra.ExactArgs(1),
		Example: `  nightgauge queue remove 1311`,
		RunE: func(cmd *cobra.Command, args []string) error {
			num, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}

			sched, err := getQueueScheduler(owner, projectNumber)
			if err != nil {
				return err
			}

			sched.QueueRemove("", num)
			fmt.Printf("Removed #%d from queue.\n", num)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	return cmd
}

func queueClearCmd() *cobra.Command {
	var (
		owner         string
		projectNumber int
	)

	cmd := &cobra.Command{
		Use:   "clear",
		Short: "Clear the execution queue",
		RunE: func(cmd *cobra.Command, args []string) error {
			sched, err := getQueueScheduler(owner, projectNumber)
			if err != nil {
				return err
			}

			sched.QueueClear()
			fmt.Println("Queue cleared.")
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	return cmd
}

// --- status command ---

func statusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show pipeline status summary",
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Println("Nightgauge CLI")
			fmt.Printf("Version: %s\n", effectiveVersion())
			fmt.Println("Status: operational")

			// Check GitHub token
			if os.Getenv("GITHUB_TOKEN") != "" {
				fmt.Println("GitHub: authenticated")
			} else {
				fmt.Println("GitHub: not authenticated (set GITHUB_TOKEN)")
			}
			return nil
		},
	}
}

// --- version command ---

func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Run: func(cmd *cobra.Command, args []string) {
			// Version stays on the first line, alone, so anything parsing
			// `nightgauge version` keeps working.
			fmt.Printf("nightgauge %s\n", effectiveVersion())
			fmt.Printf("vendor: %s\n", vendor)
		},
	}
}

// --- serve command (IPC server) ---

// setupServeLogging configures the Go log package to write to both stderr and
// a persistent log file, go-backend.log in the checkout's per-checkout
// directory (layout.CheckoutBackendLog, ADR-024 § 7): one daemon per checkout,
// so each checkout's daemon has its own log. A workspace root outside a git
// checkout has no such directory and logs to stderr only. The file is opened
// in append mode and rotated (truncated) when it exceeds 5 MB. Returns a
// closer that should be deferred.
func setupServeLogging(workspaceRoot string) func() {
	logPath, err := cloneDir(func(root string) (string, error) {
		return layout.CheckoutPath(root, layout.CheckoutBackendLog)
	}, workspaceRoot)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: cannot resolve the daemon log file: %v\n", err)
		return func() {}
	}

	// Rotate: if the file exceeds 5 MB, truncate it (keep last 1 MB).
	if info, err := os.Stat(logPath); err == nil && info.Size() > 5*1024*1024 {
		if data, err := os.ReadFile(logPath); err == nil {
			keep := data
			if len(data) > 1024*1024 {
				keep = data[len(data)-1024*1024:]
			}
			_ = os.WriteFile(logPath, keep, 0644) // log rotation is best-effort; failure is non-fatal
		}
	}

	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: cannot open log file %s: %v\n", logPath, err)
		return func() {}
	}

	// Tee: all log.Printf calls go to both stderr (captured by TypeScript) and the file
	multi := io.MultiWriter(os.Stderr, f)
	log.SetOutput(multi)
	log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds)

	log.Printf("=== Go backend started (pid=%d) ===", os.Getpid())

	return func() {
		log.Printf("=== Go backend shutting down (pid=%d) ===", os.Getpid())
		f.Close()
	}
}

func serveCmd() *cobra.Command {
	var (
		platformURL      string
		apiKey           string
		licenseKey       string
		workspaceDir     string
		githubGraphQLURL string
	)

	cmd := &cobra.Command{
		Use:    "serve",
		Short:  "Start JSON-over-stdio IPC server for VSCode",
		Hidden: true,
		// A positional argument ("serve status") would otherwise start a second
		// daemon that takes over the running one's sidecar (#3670).
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Workspace root: prefer explicit --workspace flag, fall back to CWD
			workspaceRoot := workspaceDir
			if workspaceRoot == "" {
				workspaceRoot, _ = os.Getwd() // os.Getwd failure falls back to empty string; Load() handles missing workdir
			}
			// Before the first GitHub client exists, so the daemon's very first
			// request lands in the ledger of the workspace it serves (#1913).
			gh.SetAPILedgerWorkspaceRoot(workspaceRoot)

			// The persistent conditional-request store, installed before the
			// first client exists so every client this daemon builds shares it:
			// an unchanged board, repository or alert list answers 304 — free —
			// and keeps doing so after a window reload restarts this process.
			// Without a user cache directory the clients keep per-process
			// memory stores, which are correct, just cold after a restart.
			// Mock mode (an injected GraphQL URL) never touches the real store.
			if githubGraphQLURL == "" {
				if dir, derr := gh.ConditionalStoreDir(); derr != nil {
					fmt.Fprintf(os.Stderr, "warning: no user cache directory (%v); GitHub conditional requests are remembered in memory only\n", derr)
				} else {
					store := gh.NewConditionalStore(dir)
					// Pruned now and daily, off the startup path, for the life
					// of this daemon: entries unwritten for 14 days go, and the
					// oldest go first past 256 MiB.
					maintCtx := cmd.Context()
					if maintCtx == nil {
						maintCtx = context.Background()
					}
					go store.RunMaintenance(maintCtx, 14*24*time.Hour, 256<<20, 24*time.Hour)
					gh.SetProcessConditionalStore(store)
				}
			}

			var client *gh.Client
			if githubGraphQLURL != "" {
				token := os.Getenv("GITHUB_TOKEN")
				client = gh.NewClientWithURL(token, githubGraphQLURL)
			} else {
				var err error
				client, err = clientFromConfig()
				if err != nil {
					return err
				}
			}

			var opts []ipc.ServerOption

			// Set up persistent file-based logging (tees to stderr + file)
			closeLog := setupServeLogging(workspaceRoot)
			defer closeLog()

			// Log retention (ADR-024 § 11, #2029): pruned now and daily for
			// the life of this daemon, off the startup path. go-backend.log,
			// opened just above, is in the per-checkout directory, not in a
			// pruned log directory, and only its own 5 MB rotation trims it.
			retentionCtx := cmd.Context()
			if retentionCtx == nil {
				retentionCtx = context.Background()
			}
			go logretention.RunDaemon(retentionCtx, absPathOrEmpty(workspaceRoot), logretention.Interval, log.Printf)

			// The .nightgauge/ ignore rules (#2026). The extension ensures them
			// on activation, but a CLI-only or CI clone never runs it, and
			// there `git add -A` commits logs and pipeline state. Non-fatal:
			// the IPC server is worth more than an ignore file.
			// Logged only when a file changed, so a committed older copy
			// (deferred, block already current) is silent on every restart.
			if res, ierr := scaffold.EnsureIgnoreRules(workspaceRoot); ierr != nil {
				log.Printf("serve: ensure .nightgauge/ ignore rules: %v", ierr)
			} else if res.Changed {
				log.Printf("serve: %s", describeIgnoreResult(res))
			}

			// Claim this workspace's serve record in the machine-global claim
			// directory and heartbeat it (#388). Without this marker `doctor`
			// cannot tell a live daemon from one that outlived its extension
			// host, and had to except every serve process by argv — which
			// excepted the leaked ones too. Deferred beside closeLog so every
			// exit below unwinds it, not just the signal path; a SIGKILL leaves
			// the claim to expire on its own. The heartbeat stops the moment
			// this process loses the parent that started it, which is what
			// makes the claim a progress test rather than a pulse.
			// Take the workspace's scheduler lease (#1349).
			//
			// The lease gates the SCHEDULER, not this command. `serve` is also
			// the IPC server the extension talks to over stdio, one per
			// extension host — two VS Code windows on one workspace folder
			// legitimately run two of them, and failing the second would take
			// that window's entire Nightgauge integration down to prevent a
			// duplicate scheduler. So a held lease means this process serves
			// IPC without attaching a scheduler, and says so; see the
			// attachment site below.
			//
			// The sidecar's own collision rule stays last-writer-wins, on
			// purpose: it is bookkeeping for doctor's orphan attribution
			// (#388), and refusing to write a bookkeeping file would be a
			// worse trade than an inaccurate one. The lease is the opposite
			// contract, which is why it is a separate mechanism.
			serveLease, leaseErr := runstate.AcquireServeLease(workspaceRoot)
			switch {
			case leaseErr == nil:
				defer serveLease.Release()
			case errors.Is(leaseErr, runstate.ErrServeLeaseHeld):
				log.Printf("serve: %s — this process will serve IPC WITHOUT a scheduler. %s",
					leaseErr, schedulerLeaseHolderLine(workspaceRoot))
			default:
				// A malfunction of the locking itself. A lease that fails open
				// is not a lease, and what it fails open into is the
				// two-scheduler state this exists to prevent.
				return leaseErr
			}
			weHoldSchedulerLease := leaseErr == nil

			stopServeSidecar := runstate.StartServeSidecar(workspaceRoot, log.Printf)
			defer stopServeSidecar()

			opts = append(opts, ipc.WithWorkspaceRoot(workspaceRoot))

			// Load config from .nightgauge/config.yaml
			cfg, cfgErr := config.Load(workspaceRoot)
			if cfgErr != nil {
				// Non-fatal: scheduler won't be available but other IPC methods still work
				fmt.Fprintf(os.Stderr, "warning: config load failed, scheduler disabled: %v\n", cfgErr)
			}
			if cfg != nil && cfg.SuppressGHWarning() {
				opts = append(opts, ipc.WithSuppressGHWarning(true))
			}

			// Forge resolution for attention.sweep (#93). A router is built
			// once per board and reused: constructing one re-reads config and
			// re-runs the token chain (which can shell out to `gh`), and the
			// sweep is invoked on a timer across every workspace repo. Both the
			// root and the loaded config are passed in because the daemon's
			// working directory is not a checkout — resolving from it bound
			// project 0 and failed (billably) on every board read (#844).
			//
			// The board snapshot cache is built here, once, and shared by the
			// sweep's forge clients, the IPC board verbs and the autonomous
			// scheduler's graph builds (#845): six repos on one board are one
			// read, whichever subsystem asked first.
			boards := boardcache.New(0)
			opts = append(opts, ipc.WithForgeClientFactory(cachedSweepForgeClientWith(workspaceRoot, cfg, boards)))
			opts = append(opts, ipc.WithBoardCache(boards))

			// Export the configured GitHub token so deterministic `gh`
			// subprocesses (gates, recovery, board status, skill shell-outs)
			// authenticate as the pipeline identity rather than the machine's
			// active gh account (#3887). Skipped in mock mode, where an
			// injected client (githubGraphQLURL) drives GitHub access.
			if githubGraphQLURL == "" && cfg != nil {
				if tok := exportConfiguredGitHubToken(cfg, cfg.Owner); tok != "" {
					log.Printf("serve: exported configured GitHub token to GH_TOKEN/GITHUB_TOKEN for gh subprocesses (owner=%q)", cfg.Owner)
				} else {
					log.Printf("serve: no configured GitHub token resolved; gh subprocesses will use ambient auth (owner=%q)", cfg.Owner)
				}
			}

			// The platform API key and license key are read from the
			// environment only (ADR-024 § 5): the --api-key and --license-key
			// flags they once also took put them on argv, where every local
			// user sees them through `ps`.
			apiKey = os.Getenv("NIGHTGAUGE_API_KEY")
			licenseKey = os.Getenv("NIGHTGAUGE_LICENSE_KEY")

			// Resolve platform credentials with flag/env > config
			// precedence (#333). serveCmd registers --platform-url with an
			// os.Getenv(...) default, so the URL variable above already
			// encodes "flag or env, flag wins" by the time cobra hands
			// control to RunE; the keys come from the environment — the only
			// remaining fallback is the stored license key (OS keychain,
			// then machine-tier file) and the merged config's URL, which an
			// extension-spawned daemon (no flags, no env) otherwise never
			// consults. Without this, cfg.PlatformURL /
			// cfg.LicenseKey are silently ignored and both the remote-command
			// poller (below) and the #330 Action Center bridge stay dormant
			// in the product's primary deployment mode.
			// The flag/env values before resolution, for platform.reloadLicense
			// to re-resolve with the same precedence (#1883).
			flagPlatformURL, flagAPIKey, flagLicenseKey := platformURL, apiKey, licenseKey
			resolvedPlatform := resolvePlatformConfig(platformURL, apiKey, licenseKey, cfg, newLicenseStore().ResolveLicenseKey)
			// The user's own account actions (sign-in, license activation, a
			// trial) build a client on demand when there is none, and go to
			// the URL they configured whatever platform.enabled says (#2398).
			opts = append(opts, ipc.WithPlatformEndpoint(onDemandPlatformEndpoint(platformURL, cfg)))
			// Run telemetry needs the cloud opt-in and telemetry on, in config
			// and in the editor that started this daemon; a signed-in session
			// alone sends nothing (docs/TELEMETRY_PRIVACY.md).
			opts = append(opts, serveTelemetryOptions(resolvedPlatform, cfg,
				os.Getenv(ipc.EditorTelemetryEnv), os.Getenv(ipc.EditorTelemetryStreamsEnv))...)
			platformURL, apiKey, licenseKey = resolvedPlatform.URL, resolvedPlatform.APIKey, resolvedPlatform.LicenseKey
			if resolvedPlatform.Configured() {
				apiURLForLog := platformURL
				if apiURLForLog == "" {
					apiURLForLog = "default"
				}
				licenseState := "absent"
				if licenseKey != "" {
					licenseState = "present"
				}
				log.Printf("serve: platform configured (api=%s, license=%s, source=%s)", apiURLForLog, licenseState, resolvedPlatform.Source)
			} else {
				log.Printf("serve: no platform configured — platform bridge disabled")
			}

			// Set up platform client if configured
			var platformClient *platform.Client
			if platformURL != "" || apiKey != "" || licenseKey != "" {
				pcfg := platform.DefaultConfig()
				if platformURL != "" {
					pcfg.BaseURL = platformURL
				}
				pcfg.APIKey = apiKey
				pcfg.LicenseKey = licenseKey
				// Stable per-machine id so the platform scopes this machine's
				// queue snapshot (delete-by-machine) and tags runs by origin.
				pcfg.AgentID = platform.ResolveMachineID()
				// Without the cloud opt-in this client has only a URL (the
				// nightgauge.platform.url setting, say), and it polls
				// nothing: it checks the platform only for a request the user
				// made (docs/TELEMETRY_PRIVACY.md).
				pcfg.OnDemandHealth = !resolvedPlatform.OptedIn

				pc, err := platform.NewClient(pcfg)
				if err != nil {
					return fmt.Errorf("platform client: %w", err)
				}

				ctx := context.Background()
				pc.StartHealthPolling(ctx)
				platformClient = pc
				opts = append(opts, ipc.WithPlatformClient(pc))

				authSvc := platform.NewAuthService(pc)
				opts = append(opts, ipc.WithAuthService(authSvc))
			}

			// A device key the editor obtains after this daemon started reaches
			// it through platform.reloadLicense (#1883): re-resolve the stored
			// key, adopt it when the client holds none, and attach the Action
			// Center bridge. The bridge's attach step is bound below, once the
			// scheduler and the server exist.
			acBridge := &actionCenterBridge{}
			opts = append(opts, ipc.WithLicenseReloader(newLicenseReloader(func() resolvedPlatformConfig {
				return resolvePlatformConfig(flagPlatformURL, flagAPIKey, flagLicenseKey,
					reloadServeConfig(workspaceRoot, cfg), newLicenseStore().ResolveLicenseKey)
			}, acBridge)))

			// Wire the inbound webhook receiver's reloader option BEFORE
			// constructing the IPC server, so notifications.reloadTokens
			// has a target to invoke. The actual *Server is built after
			// NewServer returns (it needs server.Emit for dispatch).
			var inboundStore *inbound.TokenStore
			if cfg != nil && cfg.Notifications != nil &&
				cfg.Notifications.Inbound != nil && cfg.Notifications.Inbound.Enabled {
				// Apply the documented default port when the operator did
				// not set one. The receiver itself treats Port=0 as
				// "OS-pick" (used by tests), so the default is applied
				// here at the wiring layer.
				if cfg.Notifications.Inbound.Port == 0 {
					cfg.Notifications.Inbound.Port = config.DefaultInboundPort
				}
				inboundStore = inbound.NewTokenStore()
				if err := inboundStore.Reload(cfg); err != nil {
					log.Printf("inbound webhook: initial token load failed: %v", err)
				}
				opts = append(opts, ipc.WithNotificationReloader(inboundStore.Reload))
			}

			// Wire user-mapping authorization for inbound Mattermost commands (#3377).
			// Mirrors the inboundStore pattern: build the store + authorizer before
			// NewServer so the closure is available at handler registration time.
			// The store is always created so it can be hot-reloaded via config watch
			// even when cfg.Users is initially empty.
			{
				mappingStore := auth.NewUserMappingStore()
				if cfg != nil {
					mappingStore.Reload(cfg)
				}
				permCache := auth.NewPermissionCache()
				// The audit log is the checkout's (ADR-024 § 7).
				auditWriter := auth.NewCheckoutAuditWriter(absPathOrEmpty(workspaceRoot))
				ghChecker := auth.RepoPermissionCheckerFunc(func(ctx context.Context, login, owner, repo string) (bool, error) {
					return client.HasRepoWriteAccess(ctx, login, owner, repo)
				})
				authorizer := auth.NewAuthorizer(mappingStore, permCache, auditWriter, ghChecker)
				opts = append(opts, ipc.WithCommandAuthorizer(
					func(ctx context.Context, mattermostUserID, channelID, commandType, repoSlug string) (bool, string, string) {
						result := authorizer.Authorize(ctx, mattermostUserID, channelID, commandType, repoSlug)
						return result.Allowed, result.MappedIdentity, result.Reason
					},
				))
			}

			server := ipc.NewServer(client, opts...)

			// Register every workspace repo with the per-repo client resolver so
			// cross-repo operations resolve the target repo's configured identity
			// (github_user / token) instead of the default startup client. The
			// default client carries the primary repo's identity and cannot see
			// private sibling repos (#3700).
			registerWorkspaceReposInResolver(server, workspaceRoot, cfg)

			// Construct the inbound receiver now that server.Emit is
			// available. Start(ctx) is launched later, once the lifecycle
			// context exists (mirrors the pattern used for autonomous).
			var inboundRecv *inbound.Server
			if inboundStore != nil {
				disp := inbound.NewIPCDispatcher(server.Emit)
				inboundRecv = inbound.New(cfg.Notifications.Inbound, inboundStore, disp)
			}

			// Tracked so startup orphan recovery can run against it once the
			// IPC server context is available (below).
			var autoSched *orchestrator.AutonomousScheduler
			// The platform workspace throttle the daemon follows (#2352): its
			// platform agent keeps it current, the scheduler's own dispatch is
			// held to it, and platform.workspaceThrottle reports it to a
			// headless scheduler on the socket.
			dispatchThrottle := orchestrator.NewDispatchThrottle()
			server.SetDispatchThrottle(dispatchThrottle)

			// Resolve the scheduler identity once. For a manifest-based multi-repo
			// root with no root config.yaml, config.Load returned DefaultConfig
			// (ProjectNumber==0), so the old inline gate (cfg.ProjectNumber>0)
			// never attached the scheduler and every scheduler-backed IPC call was
			// rejected "scheduler not configured". resolveSchedulerIdentity derives
			// the identity from the manifest in that case; single-repo roots return
			// their root config unchanged. See nightgauge#3860.
			schedIdent := resolveSchedulerIdentity(workspaceRoot, cfg)

			// Create scheduler and wire IPC stage runner (Go ↔ TypeScript bridge)
			if cfgErr == nil && schedIdent.Resolvable() {
				ipcOnFailure := "ready"
				ipcExcludeLabels := config.DefaultExcludeLabels
				if cfg.Autonomous != nil {
					ipcOnFailure = cfg.Autonomous.ResolvedOnFailureStatus()
					ipcExcludeLabels = cfg.Autonomous.ResolvedExcludeLabels()
				}
				fmt.Fprintf(os.Stderr, "[nightgauge] scheduler identity: %s/%d (source=%s)\n", schedIdent.Owner, schedIdent.ProjectNumber, schedIdent.Source)
				sched := orchestrator.NewScheduler(client, orchestrator.SchedulerConfig{
					Owner:           schedIdent.Owner,
					OwnerType:       gh.ParseOwnerType(schedIdent.OwnerType),
					ProjectNumber:   schedIdent.ProjectNumber,
					MaxPerRepo:      3,
					WorkspaceRoot:   workspaceRoot,
					Adapter:         nil, // IPC mode uses IpcStageRunner, not CLI adapter
					OnFailureStatus: ipcOnFailure,
					ExcludeLabels:   ipcExcludeLabels,
					RuntimeConfig:   cfg,
				})

				// Wire per-repo client resolution so cross-repo epics use the
				// target repo's configured identity (github_user / token) rather
				// than this server's primary-repo startup client (#3700).
				sched.WithClientResolver(server.ResolveGitHubClient)

				// Identity preflight gate (#4068): assert the resolved per-repo
				// identity has push before dispatch. Skips when no github_user is
				// configured (nil checker = gate disabled).
				if ic := orchestrator.NewConfigIdentityChecker(cfg); ic != nil {
					sched.WithIdentityChecker(ic)
				}

				// Wire platform skill resolution for paid tiers — a cloud
				// feature, so only with the cloud opt-in: a client built from a
				// URL alone must not resolve skills over the network for the
				// scheduler's own runs.
				if platformClient != nil && resolvedPlatform.OptedIn {
					sched.WithSkillService(platform.NewSkillService(platformClient))
				}

				// Wire platform telemetry (push completed run records).
				// Telemetry is opt-out (#738), so the first run that is on
				// purely because nobody has said otherwise owes the operator a
				// disclosure — the CLI has no consent dialog to carry it.
				if platformClient != nil && cfg != nil {
					telemetryEnabled := cfg.Telemetry.IsEnabled()
					// The notice discloses what is sent, so it is owed only when
					// something will be: the cloud is opted in.
					if notifier, nerr := telemetrynotice.ForAccount(); nerr == nil {
						if _, werr := notifier.MaybePrint(
							os.Stderr, telemetryEnabled && resolvedPlatform.OptedIn, cfg.Telemetry.IsExplicitlySet(),
						); werr != nil {
							// The notice was delivered; only the marker failed,
							// so the sole consequence is showing it again.
							fmt.Fprintf(os.Stderr, "warning: could not record telemetry notice: %v\n", werr)
						}
					}
					telemetrySvc := schedulerTelemetryService(platformClient, server.TelemetryAllowed, server.RunRecordsAllowed)
					sched.WithTelemetryService(telemetrySvc, telemetryEnabled)
					telemetrySvc.StartAutoFlush(context.Background())
				}

				server.SetScheduler(sched)

				// Wire autonomous scheduler for IPC start/stop. Always created
				// so customers can use autonomous mode from any repo — the
				// `autonomous:` config section is optional (sensible defaults).
				{
					// `serve` has no autonomous flags, so every value comes
					// from config.yaml via the one shared builder both entry
					// points use (#1445).
					autoCfg := buildAutonomousConfig(cfg, autonomousConfigOverrides{})

					// Resolve the autonomous repo set. The workspace manifest
					// (.vscode/nightgauge-workspace.yaml) is authoritative when
					// present: it lists exactly the repos this workspace owns, so the
					// scheduler is constructed with that set (and FilterRepos can scope
					// within it). This is required for the N:1 topology (many repos →
					// one project) and for layouts where member repos are CHILD dirs of
					// the workspace root rather than siblings. Without it the scheduler
					// was built from sibling detection + the folder base name, which
					// (a) missed child repos and (b) derived a bogus slug from the
					// directory name (e.g. dir "acmeapp" → "owner/acmeapp", the
					// wrong repo), leaving every issue rejected as repo-not-in-filter.
					// See nightgauge#3769. Falls back to the legacy
					// sibling-detection behavior when no manifest is present.
					// Use the resolved scheduler identity (not raw cfg) so the
					// autonomous repo set is consistent with the attached scheduler
					// — critical for manifest-only roots where cfg.ProjectNumber==0
					// but schedIdent carries the manifest-derived owner/project.
					repoConfigs := reposFromWorkspaceManifest(cfg, workspaceRoot, schedIdent.Owner, schedIdent.ProjectNumber)

					if len(repoConfigs) == 0 {
						// No workspace manifest — legacy behavior. Detect sibling repos
						// from workspaceRoot (not CWD — the IPC server's CWD is
						// unpredictable when started by VSCode).
						repoConfigs = detectSiblingRepos(cfg, workspaceRoot, schedIdent.Owner, schedIdent.ProjectNumber)

						// Always include the current workspace as a repo so standalone
						// repos (customers with a single project) can use autonomous
						// mode without needing sibling directories.
						currentRepoName := filepath.Base(workspaceRoot)
						alreadyIncluded := false
						for _, rc := range repoConfigs {
							if rc.Name == currentRepoName {
								alreadyIncluded = true
								break
							}
						}
						if !alreadyIncluded && schedIdent.Owner != "" && schedIdent.ProjectNumber > 0 {
							repoConfigs = append(repoConfigs, schedulerRepoConfig(cfg, gh.ParseOwnerType(schedIdent.OwnerType), config.RepoProjectQuery{
								Owner:       schedIdent.Owner,
								Repo:        currentRepoName,
								SharedBoard: schedIdent.ProjectNumber,
								MemberRoot:  workspaceRoot,
							}))
						}
					}

					if len(repoConfigs) > 0 && !weHoldSchedulerLease {
						// Another process holds the lease (#1349). IPC keeps
						// serving above; the scheduler does not attach, because
						// two of them against one workspace read the same board
						// and dispatch the same issues — neither per-process
						// slot ceiling can see the other's.
						log.Printf("serve: autonomous scheduler NOT attached — another process holds this workspace's scheduler lease. %s",
							schedulerLeaseHolderLine(workspaceRoot))
					}
					if len(repoConfigs) > 0 && weHoldSchedulerLease {
						// Short repo names in issue bodies resolve against this
						// workspace's repositories, not the docs' examples (#2349).
						autoSched = orchestrator.NewAutonomousScheduler(
							sched, client, repoConfigs,
							workspaceRepoAliases(workspaceRoot, repoConfigs),
							autoCfg, workspaceRoot,
						)
						// Refinement runs through the same stage bridge every
						// pipeline stage crosses in extension (IPC) mode —
						// pipeline.runStage / pipeline.stageResult, executed by
						// the extension's SkillRunner (#1529). Without this the
						// scheduler has no CLI adapter and no runner, so
						// refinementIsViable() is false and every cycle returns
						// before selecting anything: refinement was a CLI-only
						// feature while the product default is on.
						//
						// Registered here, after server.SetScheduler above has
						// attached the IpcStageRunner, so the runner it reaches
						// for is already in place.
						autoSched.WithIPCRefinement()

						// Graph builds read boards through the daemon's shared
						// snapshot cache rather than the scheduler's private
						// one, so a sweep's board read serves them too (#845,
						// #847, #1914).
						autoSched.SetBoardCache(server.BoardCache())
						// (#4151) Resolve the post-merge survival observation window
						// from pipeline.survival.window_days (safe on a nil Pipeline).
						autoSched.SetSurvivalWindowDays(cfg.Pipeline.ResolveSurvivalWindowDays())

						// Apply autonomous.enabled_repos filter from config.yaml
						// when set. This lets users scope autonomous scanning to
						// a subset of their workspace repos (e.g. ["platform"]
						// only), cutting GraphQL usage proportionally.
						if cfg.Autonomous != nil {
							if enabled := cfg.Autonomous.ResolvedEnabledRepos(cfg.Owner); len(enabled) > 0 {
								autoSched.FilterRepos(enabled)
								fmt.Fprintf(os.Stderr, "[nightgauge] autonomous.enabled_repos applied: %v\n", enabled)
							}
						}

						// Wire dispatcher based on pipeline.executor config.
						// Cloud dispatcher requires platformURL and apiKey.
						if cfg.PipelineExecutor != nil && cfg.PipelineExecutor.ExecutorType() == "cloud" {
							if cfg.PlatformURL != "" && cfg.APIKey != "" {
								cloudDisp := orchestrator.NewCloudDispatcher(cfg.PlatformURL, schedIdent.Owner, cfg.APIKey)
								autoSched.SetDispatcher(cloudDisp)
								fmt.Fprintf(os.Stderr, "[nightgauge] executor=cloud (platform=%s)\n", cfg.PlatformURL)
							} else {
								fmt.Fprintf(os.Stderr, "[nightgauge] WARNING: pipeline.executor=cloud requires platform_url and api_key; falling back to local\n")
							}
						}

						server.SetAutonomousScheduler(autoSched)
						autoSched.SetDispatchThrottle(dispatchThrottle)
						// Headless trigger runs share this pool, so the two
						// together hold the workspace ceiling (#3708).
						autoSched.SetSlotPool(daemonWorkspaceSlots.forWorkspace(workspaceRoot, dispatchThrottle))
						fmt.Fprintf(os.Stderr, "[nightgauge] autonomous scheduler ready (%d repos)\n", len(repoConfigs))
					}
				}
			} else if cfgErr == nil {
				// Scheduler could not be attached. Name what was missing and how to
				// fix it so the operator is not left guessing why epic enqueue
				// returns "scheduler not configured" over IPC (#3860 AC #2).
				detail := schedIdent.Detail
				if detail == "" {
					detail = "no usable owner + project.number"
				}
				log.Printf("serve: pipeline scheduler NOT attached — %s. Add .nightgauge/config.yaml (owner + project.number) at the workspace root, or run `nightgauge workspace-init` to scaffold the manifest. Scheduler-backed actions (epic enqueue) will be rejected until configured.", detail)
			}

			// Set up signal handling for graceful shutdown
			ctx, cancel := context.WithCancel(context.Background())

			// Additive workspace-scoped Unix socket transport (#263): lets a
			// standalone terminal `nightgauge` CLI process (which has no
			// access to the private stdio pipe below) reach this same
			// daemon for one-shot request/response calls like
			// `attention resolve`. A listen failure is logged, never
			// fatal — the existing stdio daemon must keep working even if
			// the socket cannot bind (e.g. a read-only .nightgauge mount).
			//
			// The socket lives in the per-user runtime directory, never the
			// working tree (ADR-024 § 10, #2039). Its path is exported to every
			// child so a stage in a pipeline worktree reaches THIS daemon.
			socketPath, socketErr := ipc.DaemonSocketPath(workspaceRoot)
			if socketErr == nil {
				_ = os.Setenv(ipc.EnvDaemonSocket, socketPath)
			}
			go func() {
				if socketErr != nil {
					log.Printf("ipc: socket listener not started: %v", socketErr)
					return
				}
				switch err := server.ListenSocket(ctx, socketPath); {
				case err == nil:
				case errors.Is(err, ipc.ErrSocketInUse):
					// Expected whenever a second VS Code window opens the same
					// workspace. This daemon keeps its own stdio pipe — the
					// extension host that spawned it is unaffected — and the
					// terminal CLI keeps reaching the daemon that got there
					// first. Logged as a fact, not a failure: the alternative
					// (taking the socket) silently made the FIRST daemon
					// unreachable.
					log.Printf("ipc: %v — this daemon serves stdio only; terminal CLI calls reach the daemon that bound it first", err)
				default:
					log.Printf("ipc: socket listener exited: %v", err)
				}
			}()
			defer cancel()

			// Startup orphan recovery: reset any board items left stuck "In
			// progress" from a previous crashed session. Runs once at backend
			// startup so users are not required to click "Start Autonomous"
			// for recovery to occur. Idempotent and no-op when nothing stuck.
			// Runs in a goroutine so GitHub calls do not block IPC startup.
			if autoSched != nil {
				go autoSched.RecoverOrphanedRunning(ctx)
				// Hot-reload watcher: re-apply autonomous.enabled_repos when
				// ~/.nightgauge/config.yaml changes. Without this, direct
				// edits to the YAML silently no-op until the user restarts
				// autonomous or toggles a repo checkbox in the extension UI
				// (which fires autonomous.updateAllowlist over IPC).
				// Also watch .vscode/nightgauge-workspace.yaml (#704). The
				// extension hot-reloads it; without the daemon doing the same,
				// the Repositories tree would list a repo the scheduler is not
				// processing. The resolver is injected because it lives here —
				// internal/orchestrator cannot import package main — and it
				// reuses the exact same call the startup path used, so a
				// hot-reloaded repo set is resolved identically to a cold one.
				resolveManifestRepos := func() []depgraph.RepoConfig {
					c, cerr := config.Load(workspaceRoot)
					if cerr != nil || c == nil {
						return nil
					}
					ident := resolveSchedulerIdentity(workspaceRoot, c)
					return reposFromWorkspaceManifest(c, workspaceRoot, ident.Owner, ident.ProjectNumber)
				}
				go orchestrator.WatchAutonomousConfigWithManifest(
					ctx, autoSched, workspaceRoot, resolveManifestRepos,
				)
			}

			// Action Center platform bridge (ADR 015 §C/§E, #330). The local
			// attention store (the workspace's STATE/attention/<workspace-key>,
			// #3453) is the single authoritative writer;
			// this is the additive client↔platform sync #330 identified as missing.
			// Gated on a configured platform + license key and offline-safe (each
			// service no-ops while the client is offline), so a fully local
			// pipeline sees zero behavior change:
			//   1. Uploader: mirror open + resolved DecisionRequests to
			//      PUT /v1/attention/sync (idempotent by id) — per-transition push
			//      plus a periodic reconciliation sweep.
			//   2. Consumer: consume dashboard-relayed `attention_resolve` commands
			//      off the agent-command bus, apply through the store's single
			//      writer (CAS: a local resolve wins; the late command is acked as
			//      already-resolved), execute the bound verb, and ack via
			//      POST /v1/agents/:agentId/commands/:commandId/ack. The resolved
			//      state syncs back via the uploader's transition subscription, and
			//      the store's existing attention.event push updates every surface
			//      live — no second event emitter.
			// Queue items added in the cloud (#2440, ADR-018). The hosted
			// service carries one to an agent covering its repository as a
			// `queue_add` command: on the daemon's own command stream, or on the
			// extension's, which hands it over through agent.queueAdd. One
			// handler serves both, so a command is acted on once; it adds the
			// issue to this daemon's queue and acknowledges the command.
			newQueueAdds := func(pc *platform.Client) platform.AgentCommandHandler {
				window := agentworkspace.WindowFolders(os.Getenv)
				h := cloudqueue.New(ctx, cloudqueue.Config{
					Queue: server,
					Acks:  platform.NewCommandService(pc),
					Served: func() ([]platform.AgentRepo, error) {
						decl, err := agentworkspace.ResolveServed(window, workspaceRoot)
						return decl.Repos, err
					},
				})
				server.SetQueueAddHandler(h.HandleCommand)
				return h.HandleCommand
			}
			var queueAdds platform.AgentCommandHandler
			if platformClient != nil {
				queueAdds = newQueueAdds(platformClient)
			}

			// The Action Center bridge attaches at most once per daemon: here
			// when a key resolved at startup, or from platform.reloadLicense
			// when the editor obtains a device key later (#1883).
			acBridge.Bind(func(pc *platform.Client) bool {
				if autoSched == nil {
					return false
				}
				store := autoSched.Attention()
				if store == nil {
					return false
				}
				if queueAdds == nil {
					queueAdds = newQueueAdds(pc)
				}
				// Attach the sync uploader immediately in MIRROR-ONLY mode: the
				// body omits `agent_id` until the daemon registers as a platform
				// agent. The machine id is NOT a registered agent, and sending it
				// as `agent_id` violates the platform's decision_requests → agents
				// FK and 500s every sweep (#341). Mirroring (machine-id scoped)
				// works and never 500s in this mode.
				attnSync := platform.NewAttentionSyncService(pc)
				attnSync.Attach(ctx, store)
				log.Printf("[nightgauge] Action Center platform bridge active (attention sync attached; mirror-only until agent registration succeeds)")

				// Register in the background with retry/backoff, then late-bind
				// the platform-assigned agent id onto the sync + command poller +
				// heartbeat. Runs in a goroutine so an offline start self-heals
				// without blocking IPC startup.
				//
				// The agent follows the workspace throttle, which is unread,
				// not unknown, from before the socket serves until a read
				// under the registered agent succeeds (#2352).
				dispatchThrottle.MarkUnread()
				go runDaemonPlatformAgent(ctx, pc, attnSync, server, version, workspaceRoot,
					agentworkspace.WindowFolders(os.Getenv), dispatchThrottle, queueAdds)
				return true
			})
			if platformClient != nil && licenseKey != "" {
				acBridge.Attach(platformClient)
			}

			// Start the inbound webhook receiver alongside the IPC server.
			// Start(ctx) blocks on ctx.Done() and gracefully drains, so the
			// existing signal handler (cancel) terminates it without an
			// extra teardown branch.
			if inboundRecv != nil {
				go func() {
					if err := inboundRecv.Start(ctx); err != nil {
						log.Printf("inbound webhook server exited: %v", err)
					}
				}()
			}

			sigCh := make(chan os.Signal, 1)
			signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
			go func() {
				sig := <-sigCh
				log.Printf("Received signal %v — initiating graceful shutdown", sig)
				cancel()
			}()

			err := server.Run(ctx)
			if err != nil {
				log.Printf("IPC server exited with error: %v", err)
			} else {
				log.Printf("IPC server exited cleanly")
			}
			waitForDaemonTurnHosts(conversation.ShutdownWait)
			daemonHeadlessTriggers.waitFor(conversation.ShutdownWait)
			return err
		},
	}

	cmd.Flags().StringVar(&workspaceDir, "workspace", "", "Workspace root directory (default: CWD)")
	cmd.Flags().StringVar(&platformURL, "platform-url", os.Getenv("NIGHTGAUGE_PLATFORM_URL"), "Platform API base URL")
	cmd.Flags().StringVar(&githubGraphQLURL, "github-graphql-url", "", "Override GitHub GraphQL URL (for tests only)")
	cmd.Flags().MarkHidden("github-graphql-url") //nolint:errcheck

	return cmd
}

// --- health command ---

func healthCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "health",
		Short: "Pipeline health analysis",
	}
	cmd.AddCommand(healthTrendsCmd(), healthGateMetricsCmd())
	return cmd
}

func healthTrendsCmd() *cobra.Command {
	var limit int
	var outputJSON bool

	cmd := &cobra.Command{
		Use:     "trends",
		Short:   "Read the last N health trend entries",
		Example: "  nightgauge health trends --limit 10 --json",
		RunE: func(cmd *cobra.Command, args []string) error {
			workdir, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("get working directory: %w", err)
			}
			entries, err := healthpkg.ReadTrends(workdir, limit)
			if err != nil {
				return fmt.Errorf("read trends: %w", err)
			}
			if outputJSON {
				return printJSON(entries)
			}
			if len(entries) == 0 {
				// Say where we looked: the series is one file, appended once
				// per pipeline run (#1898), and "nothing" must name it.
				where, _ := healthpkg.TrendsPath(workdir)
				fmt.Printf("No health trend data found in %s (one entry is appended per pipeline run).\n", where)
				return nil
			}
			for _, e := range entries {
				fmt.Println(formatHealthTrendLine(e))
			}
			fmt.Printf("\nTotal: %d entries\n", len(entries))
			return nil
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 50, "Last N entries (0 = all)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// formatHealthTrendLine renders one series entry. A null score is "N/A", never
// 0 (#1197), and a score always says how many dimensions it is made of, so a
// six-dimension score never reads as an eight-dimension one (#1900).
func formatHealthTrendLine(e healthpkg.HealthTrendEntry) string {
	contributing := len(e.Dimensions)
	of := contributing + len(e.ExcludedDimensions)
	score := "N/A (no dimension had data)"
	if e.OverallScore != nil {
		score = fmt.Sprintf("%.0f %s (%d/%d dimensions)", *e.OverallScore, e.Status, contributing, of)
	}
	return fmt.Sprintf("%s | Issue #%d | Score: %s | Findings: %d",
		e.Timestamp, e.IssueNumber, score, len(e.Findings))
}

func healthGateMetricsCmd() *cobra.Command {
	var outputJSON bool

	cmd := &cobra.Command{
		Use:     "gate-metrics",
		Short:   "Aggregate gate metrics with hit rates",
		Example: "  nightgauge health gate-metrics --json",
		RunE: func(cmd *cobra.Command, args []string) error {
			workdir, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("get working directory: %w", err)
			}
			entries, err := healthpkg.ReadGateMetrics(workdir)
			if err != nil {
				return fmt.Errorf("read gate metrics: %w", err)
			}
			aggs := healthpkg.AggregateGateMetrics(entries)
			if outputJSON {
				return printJSON(aggs)
			}
			if len(aggs) == 0 {
				fmt.Println("No gate metrics found.")
				return nil
			}
			fmt.Printf("%-20s %12s %10s %10s %14s\n", "Gate", "Invocations", "Catches", "Hit Rate", "Avg Duration")
			fmt.Println(strings.Repeat("-", 72))
			for _, a := range aggs {
				fmt.Printf("%-20s %12d %10d %9.1f%% %12.0fms\n",
					a.GateName, a.Invocations, a.Catches, a.HitRate*100, a.AverageDuration)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// --- cost command ---

// costCmd groups the cost verbs.
//
// It used to BE a forecast (`nightgauge cost --complexity N`), served by Go's
// own EstimateCost. That estimator is gone (#1213): its per-stage baselines
// were ~700x below the measured ones (feature-dev at 8k input tokens against a
// measured 5.65M), it had no cache model, no effort ladder and no calibration,
// and it was a second answer to a question the SDK's estimatePipelineCost —
// which the pre-flight gate, the dashboard and the health widget all use —
// already answers. Two estimators disagreeing is worse than one being wrong in
// a known direction.
//
// What replaces it is the question nothing could answer: `cost accuracy`,
// which reports actual-vs-estimate over the recorded corpus.
func costCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cost",
		Short: "Pipeline cost reporting (accuracy, by-class)",
	}
	cmd.AddCommand(costAccuracyCmd(), costByClassCmd(), costRealizedCmd())
	return cmd
}

// accuracyRow is one grouping of the accuracy report.
type accuracyRow struct {
	Group   string  `json:"group"`
	Key     string  `json:"key"`
	Runs    int     `json:"runs"`
	Median  float64 `json:"median_ratio"`
	P90     float64 `json:"p90_ratio"`
	Verdict string  `json:"verdict"`
}

// costAccuracyCmd implements `nightgauge cost accuracy [--days N] [--json]`.
//
// "Is the estimate getting better?" was previously answerable only by reading
// Slack messages: the pre-flight projection lived in the pipeline STATE's
// pipeline_meta, which is discarded when the run ends. #1213 persists it on the
// durable run record, and this reports over that corpus.
//
// Ratios are actual/estimate, so >1 is an UNDER-estimate — the direction every
// observed miss has taken. Grouped three ways because the three known biases
// are independent: size (the baselines are per-size), provider (an
// Anthropic-priced estimate of a grok run is wrong by the ratio between two
// rate cards, #696), and source (a calibrated estimate should beat a static one
// or the calibration is not working).
func costAccuracyCmd() *cobra.Command {
	var (
		days       int
		outputJSON bool
	)
	cmd := &cobra.Command{
		Use:   "accuracy",
		Short: "Report actual-vs-estimate cost accuracy over the run history",
		Example: `  nightgauge cost accuracy
  nightgauge cost accuracy --days 90 --json`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			workdir, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("get working directory: %w", err)
			}
			records, err := pipeline.LoadHistory(workdir, "", "", days)
			if err != nil {
				return fmt.Errorf("load run history: %w", err)
			}

			bySize := map[string][]float64{}
			byProvider := map[string][]float64{}
			bySource := map[string][]float64{}
			paired := 0
			unpriced := 0

			for _, r := range records {
				est := r.BudgetEstimate
				if est == nil {
					continue
				}
				if est.Source == "unpriced" {
					// No number was published, so there is no ratio. Counted
					// separately rather than dropped — a corpus that is mostly
					// unpriceable is itself the finding.
					unpriced++
					continue
				}
				actual := r.Tokens.EstimatedCostUSD
				if est.USD <= 0 || actual <= 0 {
					continue
				}
				ratio := actual / est.USD
				paired++
				size := "unknown"
				if r.Size != nil && *r.Size != "" {
					size = *r.Size
				}
				bySize[size] = append(bySize[size], ratio)
				provider := est.Provider
				if provider == "" {
					provider = "unknown"
				}
				byProvider[provider] = append(byProvider[provider], ratio)
				bySource[est.Source] = append(bySource[est.Source], ratio)
			}

			rows := []accuracyRow{}
			rows = append(rows, accuracyRows("size", bySize)...)
			rows = append(rows, accuracyRows("provider", byProvider)...)
			rows = append(rows, accuracyRows("source", bySource)...)

			if outputJSON {
				return printJSON(map[string]any{
					"runs_analyzed": len(records),
					"runs_paired":   paired,
					"runs_unpriced": unpriced,
					"rows":          rows,
				})
			}

			fmt.Printf("Cost estimate accuracy — %d run(s) in history, %d with a comparable estimate",
				len(records), paired)
			if unpriced > 0 {
				fmt.Printf(", %d unpriced", unpriced)
			}
			fmt.Printf("\n\n")
			if paired == 0 {
				fmt.Println("No run carries both an estimate and an actual cost yet.")
				fmt.Println("The estimate is recorded from the pre-flight gate (#1213); runs that")
				fmt.Println("predate it have no estimate to compare against.")
				return nil
			}
			fmt.Println("Ratio is actual/estimate — above 1.00 is an UNDER-estimate.")
			fmt.Printf("\n%-10s %-16s %6s %10s %10s  %s\n",
				"Group", "Key", "Runs", "Median", "p90", "Verdict")
			fmt.Println(strings.Repeat("-", 72))
			for _, row := range rows {
				fmt.Printf("%-10s %-16s %6d %9.2fx %9.2fx  %s\n",
					row.Group, row.Key, row.Runs, row.Median, row.P90, row.Verdict)
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&days, "days", 90, "Look back N days of run history")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func accuracyRows(group string, buckets map[string][]float64) []accuracyRow {
	keys := make([]string, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
	}
	// Sorted: this is a report a human compares against a previous run of
	// itself, and map order would reshuffle identical data.
	sort.Strings(keys)

	rows := make([]accuracyRow, 0, len(keys))
	for _, k := range keys {
		v := append([]float64(nil), buckets[k]...)
		sort.Float64s(v)
		rows = append(rows, accuracyRow{
			Group:   group,
			Key:     k,
			Runs:    len(v),
			Median:  percentileOf(v, 50),
			P90:     percentileOf(v, 90),
			Verdict: accuracyVerdict(percentileOf(v, 50)),
		})
	}
	return rows
}

// accuracyVerdict labels a median ratio using the SAME 0.8–1.25 band the
// completion notification already renders as "≈ on estimate", so the report and
// the notification cannot disagree about what "accurate" means.
func accuracyVerdict(median float64) string {
	switch {
	case median >= 0.8 && median <= 1.25:
		return "on estimate"
	case median > 1.25:
		return "under-estimating"
	default:
		return "over-estimating"
	}
}

// percentileOf returns the p-th percentile of a SORTED slice, by linear
// interpolation. Mirrors the TypeScript calibration percentile so the two
// halves of the loop report the same number for the same data.
func percentileOf(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	rank := (p / 100) * float64(len(sorted)-1)
	lo := int(rank)
	hi := lo + 1
	if hi >= len(sorted) {
		return sorted[len(sorted)-1]
	}
	frac := rank - float64(lo)
	return sorted[lo] + frac*(sorted[hi]-sorted[lo])
}

// costRealizedCmd implements `nightgauge cost realized [--days N] [--json]`
// (#55): list-price routing cost against realized cost per successful run,
// with the cold-start cost of every session-lineage handoff.
func costRealizedCmd() *cobra.Command {
	var (
		outputJSON bool
		workdir    string
		days       int
		since      string
		until      string
	)
	cmd := &cobra.Command{
		Use:          "realized",
		Short:        "Compare list-price routing cost with realized cost per successful run",
		SilenceUsage: true,
		Example: `  nightgauge cost realized
  nightgauge cost realized --days 90 --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if workdir == "" {
				wd, err := os.Getwd()
				if err != nil {
					return fmt.Errorf("get working directory: %w", err)
				}
				workdir = wd
			}
			records, err := pipeline.LoadHistory(workdir, since, until, days)
			if err != nil {
				return fmt.Errorf("load run history: %w", err)
			}
			res := pipeline.AggregateRealizedCost(records)
			if outputJSON {
				return printJSON(res)
			}
			if res.RunsAnalyzed == 0 {
				fmt.Println("No pipeline run history found. Run a pipeline (or widen --days) and retry.")
				return nil
			}
			fmt.Printf("Realized cost — %d run(s), %d successful\n", res.RunsAnalyzed, res.SuccessfulRuns)
			fmt.Printf("%-22s %12s %14s\n", "", "total", "per success")
			fmt.Printf("%-22s %11.4f$ %13.4f$\n", "list price (routing)", res.ListPriceUSD, res.ListPerSuccessUSD)
			fmt.Printf("%-22s %11.4f$ %13.4f$\n", "realized", res.RealizedUSD, res.RealizedPerSuccessUSD)
			fmt.Printf("\nlineage handoffs: %d, estimated cold start %.4f$\n", res.HandoffEvents, res.HandoffColdStartUSD)
			for _, r := range res.HandoffReasons {
				fmt.Printf("  %-22s %d\n", r.Reason, r.Count)
			}
			if res.UnpricedStages > 0 {
				fmt.Printf("\n%d stage(s) could not be list-priced; the list total is a floor.\n", res.UnpricedStages)
			}
			fmt.Printf("\nreviewers: %.4f$, not in the totals above\n", res.ReviewUSD)
			if res.UnpricedReviews > 0 {
				fmt.Printf("%d reviewer(s) have no known cost; their total is a floor.\n", res.UnpricedReviews)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output result as JSON")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Working directory (default: cwd)")
	cmd.Flags().IntVar(&days, "days", 30, "Look back this many days of run history")
	cmd.Flags().StringVar(&since, "since", "", "Start date (YYYY-MM-DD); overrides --days when set")
	cmd.Flags().StringVar(&until, "until", "", "End date (YYYY-MM-DD)")
	return cmd
}

// costByClassCmd implements `nightgauge cost by-class [--days N] [--json]`.
// It reads the recorded pipeline run history and reports cost (p50/p95/mean) and
// duration (p50/p95) grouped by the authoritative change_class (#4129) — the
// measurement loop that proves trivial changes (docs/config) cost less than
// source changes. Records without a recorded change_class (pre-#4129 runs)
// bucket under "unknown".
func costByClassCmd() *cobra.Command {
	var (
		outputJSON bool
		workdir    string
		days       int
		since      string
		until      string
	)

	cmd := &cobra.Command{
		Use:          "by-class",
		Short:        "Report recorded pipeline cost/duration grouped by change_class",
		SilenceUsage: true,
		Example: `  nightgauge cost by-class
  nightgauge cost by-class --days 90 --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if workdir == "" {
				wd, err := os.Getwd()
				if err != nil {
					return fmt.Errorf("get working directory: %w", err)
				}
				workdir = wd
			}
			records, err := pipeline.LoadHistory(workdir, since, until, days)
			if err != nil {
				return fmt.Errorf("load run history: %w", err)
			}
			res := pipeline.AggregateCostByClass(records)

			if outputJSON {
				return printJSON(res)
			}

			if res.RunsAnalyzed == 0 {
				fmt.Println("No pipeline run history found. Run a pipeline (or widen --days) and retry.")
				return nil
			}
			fmt.Printf("Cost by change_class — %d run(s) analyzed\n", res.RunsAnalyzed)
			fmt.Printf("%-12s %5s %12s %12s %12s %10s %10s %8s\n",
				"class", "runs", "cost_p50", "cost_p95", "cost_mean", "dur_p50", "dur_p95", "unstmp")
			fmt.Println(strings.Repeat("-", 88))
			anyUnstamped := false
			for _, c := range res.Classes {
				fmt.Printf("%-12s %5d %11.4f$ %11.4f$ %11.4f$ %9.1fm %9.1fm %8d\n",
					c.ChangeClass, c.Runs, c.CostP50USD, c.CostP95USD, c.CostMeanUSD,
					float64(c.DurationP50Ms)/60000.0, float64(c.DurationP95Ms)/60000.0, c.UnstampedRuns)
				if c.UnstampedRuns > 0 {
					anyUnstamped = true
				}
			}
			if anyUnstamped {
				fmt.Println("\nunstmp > 0: cost figures for that class include at least one run priced")
				fmt.Println("against an unresolvable (provider, model) pair — a floor, not a full total.")
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output result as JSON")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Working directory (default: cwd)")
	cmd.Flags().IntVar(&days, "days", 30, "Look back this many days of run history")
	cmd.Flags().StringVar(&since, "since", "", "Start date (YYYY-MM-DD); overrides --days when set")
	cmd.Flags().StringVar(&until, "until", "", "End date (YYYY-MM-DD)")
	return cmd
}

// --- hook command ---

func hookCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hook",
		Short: "Claude Code hook implementations",
	}
	cmd.AddCommand(
		hookPreToolUseCmd(),
		hookWorkflowGateCmd(),
		hookStopVerifyCmd(),
		hookFormatCmd(),
		hookInjectContextCmd(),
		hookNotifyCmd(),
		hookCheckDepsCmd(),
		hookCheckVersionCmd(),
		hookTestQualityCmd(),
		hookSanitizePromptCmd(),
		hookPostMergeCmd(),
		hookSkillUsageCmd(),
		hookCarefulGateCmd(),
		hookStageGateCmd(),
		hookClaudeStatusLineCmd(),
		hookExternalDirectoryGateCmd(),
	)
	return cmd
}

func hookClaudeStatusLineCmd() *cobra.Command {
	var delegate string

	cmd := &cobra.Command{
		Use:   "claude-statusline",
		Short: "Claude Code statusLine command that feeds the VS Code usage meter (reads JSON from stdin)",
		Long: `Render a Claude Code status line, recording the session's subscription
rate-limit utilization on the way past.

Claude Code hands its configured statusLine command a JSON payload that, for
Claude subscribers, carries the account-wide five-hour and seven-day allowance:

  "rate_limits": {
    "five_hour": { "used_percentage": number, "resets_at": number },
    "seven_day": { "used_percentage": number, "resets_at": number }
  }

That is the only channel which reports the figure at rest — the ` + "`" + `rate_limit_event` + "`" + `
envelope nightgauge already parses is observable only while a pipeline stage is
streaming (Issue #709). Wiring this verb in as the statusLine command keeps
usage/claude-rate-limits.json in the machine-state directory current (see
'nightgauge layout', "state"), which is what lets the VS
Code footer show "session (5h) 44% · 56% left · resets 2h 14m" instead of a
locally-derived dollar total (Issue #730).

Use --delegate to keep an existing status line: the given command receives the
same stdin payload and its stdout is printed instead of nightgauge's own line.

This verb never fails a render. A malformed payload, an absent rate_limits
block (the normal state for a non-subscriber), an unwritable store, or a
failing delegate all log to stderr and still exit 0.

  claude-statusline                              # nightgauge's own line
  claude-statusline --delegate "~/.claude/sl.sh" # keep yours, still record`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			line, err := hooks.ClaudeStatusLine(readHookInput(cmd), hooks.ClaudeStatusLineOptions{
				Delegate: delegate,
			}, time.Now())
			if err != nil {
				// Unreachable in practice (see ClaudeStatusLine's contract), but
				// a status line must not surface a stack trace to the operator.
				fmt.Fprintf(os.Stderr, "warn: claude-statusline: %v\n", err)
				return nil
			}
			fmt.Fprintln(cmd.OutOrStdout(), line)
			return nil
		},
	}
	cmd.Flags().StringVar(&delegate, "delegate", "",
		"Existing statusLine command to run with the same payload; its output is printed instead")
	return cmd
}

// gatePreRun replaces the root PersistentPreRunE for the PreToolUse gates
// (cobra runs only the nearest one). The root's exports a GitHub token, prunes
// logs and back-fills --owner/--repo flags. No gate calls GitHub or takes those
// flags, and resolving a token can mint one over the network, which a check
// that runs before every tool call must not wait for. The layout migration
// stays, because the gates read and write per-clone files.
func gatePreRun(cmd *cobra.Command, _ []string) error {
	autoMigrateLayoutAtCLIStart(cmd)
	return nil
}

func hookPreToolUseCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "pre-tool-use",
		Short: "Run every PreToolUse:Bash|Edit|Write check in one process (reads JSON from stdin)",
		Long: `Run every check Claude Code makes before a Bash, Edit or Write call: the
workflow gate and, for Bash, the careful gate, the stage gate and the check on
how the full local gate is started. The first denial wins; no output means no
decision.`,
		SilenceUsage:      true,
		PersistentPreRunE: gatePreRun,
		RunE: func(cmd *cobra.Command, args []string) error {
			return printPreToolUse(hooks.EvaluatePreToolUse(readHookInput(cmd), gateSettings()))
		},
	}
}

func hookWorkflowGateCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "workflow-gate",
		Short:             "Evaluate PreToolUse workflow gate (reads JSON from stdin)",
		SilenceUsage:      true,
		PersistentPreRunE: gatePreRun,
		RunE: func(cmd *cobra.Command, args []string) error {
			return printPreToolUse(hooks.EvaluateGateWithSettings(readHookInput(cmd), gateSettings()))
		},
	}
}

func hookSkillUsageCmd() *cobra.Command {
	return &cobra.Command{
		Use:          "skill-usage",
		Short:        "Log a Skill-tool invocation for catalog telemetry (PreToolUse:Skill, reads JSON from stdin)",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return printPreToolUse(hooks.LogSkillUsage(readHookInput(cmd)))
		},
	}
}

func hookCarefulGateCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "careful-gate",
		Short:             "Block prod-destructive Bash commands while careful mode is on (PreToolUse:Bash, reads JSON from stdin)",
		SilenceUsage:      true,
		PersistentPreRunE: gatePreRun,
		RunE: func(cmd *cobra.Command, args []string) error {
			return printPreToolUse(hooks.EvaluateCarefulGate(readHookInput(cmd)))
		},
	}
}

func hookStageGateCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "stage-gate",
		Short:             "Fence analysis pipeline stages from mutating git/forge state (PreToolUse:Bash, reads JSON from stdin)",
		SilenceUsage:      true,
		PersistentPreRunE: gatePreRun,
		RunE: func(cmd *cobra.Command, args []string) error {
			return printPreToolUse(hooks.EvaluateStageGate(readHookInput(cmd)))
		},
	}
}

func hookExternalDirectoryGateCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "external-directory-gate",
		Short:             "Resolve symlinks and refuse a Read outside the OpenCode external_directory allow-list (reads JSON from stdin)",
		SilenceUsage:      true,
		PersistentPreRunE: gatePreRun,
		RunE: func(cmd *cobra.Command, args []string) error {
			return printPreToolUse(hooks.EvaluateExternalDirectoryGate(readHookInput(cmd)))
		},
	}
}

// stopHookActive reports the Stop payload's `stop_hook_active` flag. A
// missing, empty or malformed payload reads as false.
func stopHookActive(payload []byte) bool {
	var input struct {
		StopHookActive bool `json:"stop_hook_active"`
	}
	if len(payload) == 0 || json.Unmarshal(payload, &input) != nil {
		return false
	}
	return input.StopHookActive
}

// stopVerifyEmitBound bounds the --emit-event path's own evaluation. That
// path runs detached, inside a process the OpenCode plugin spawned and then
// let go of (#1810): nothing upstream is still holding a timer that could
// kill it, so the bound has to live here. On expiry the verdict recorded is
// "timeout" and the process returns, so a wedged evaluation can neither hang
// forever as an orphan nor lose the verdict. The plain (Claude Code Stop
// hook) path is left unbounded and byte-identical, because there the caller
// is waiting on this process and applies its own bound.
const stopVerifyEmitBound = 5 * time.Second

func hookStopVerifyCmd() *cobra.Command {
	var workdir string
	var emitEvent bool
	var sessionID string
	var childSession bool

	cmd := &cobra.Command{
		Use:   "stop-verify",
		Short: "Evaluate Stop hook (check PLAN.md completion)",
		Long: `Evaluate the Stop hook against PLAN.md completion status.

Output format conforms to Claude Code's canonical Stop hook contract:
  - All tasks complete  → silent (no stdout, exit 0) — Claude Code accepts the stop
  - Tasks incomplete    → {"decision":"block","reason":"..."} (exit 0) — Claude Code keeps the agent working

Scope (#2765): the hook acts only in a repository that opted in with
.nightgauge/config.yaml, and emits no block when the stdin payload carries
"stop_hook_active": true, so a Stop hook can never keep a session looping.

The legacy ` + "`" + `{"ok":...,"reason":...}` + "`" + ` shape was non-conformant and caused
Claude Code to fire a spurious "stop-hook-error" notification on every stage
exit (see #3605 retro). The sentinel file at
` + layout.PipelineStateDisplay() + `/stop-hook-status-<N>.json is still written on the
not-OK path for the Go scheduler's uncommitted-work recovery — that path is
internal and unaffected by this output-format change.`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if workdir == "" {
				workdir, _ = os.Getwd() // os.Getwd failure falls back to empty string; Load() handles missing workdir
			}
			if emitEvent {
				return emitStopVerifyEvent(workdir, sessionID, childSession)
			}
			out, err := hooks.EvaluateClaudeStopHook(workdir, stopHookActive(readHookInput(cmd)))
			if err != nil {
				return err
			}
			if len(out) > 0 {
				if _, werr := os.Stdout.Write(out); werr != nil {
					return werr
				}
				// Final newline so log capture is line-oriented.
				if _, werr := os.Stdout.Write([]byte("\n")); werr != nil {
					return werr
				}
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&workdir, "workdir", "", "Working directory (default: cwd)")
	cmd.Flags().BoolVar(&emitEvent, "emit-event", false,
		"Record the verdict as a stop_verify line in this run's OpenCode events file instead of printing it (used by the OpenCode plugin when a session's execution ends)")
	cmd.Flags().StringVar(&sessionID, "session-id", "", "OpenCode session id to tag the emitted event with (--emit-event only)")
	cmd.Flags().BoolVar(&childSession, "child", false, "Tag the emitted event as coming from a child session (--emit-event only)")
	return cmd
}

// emitStopVerifyEvent is the --emit-event path: it evaluates the Stop hook
// and appends ONE stop_verify line to this run's OpenCode events file,
// rather than printing the verdict for a caller to read.
//
// It exists because a one-shot `opencode run` shuts down right after its
// last session ends: 1.18.30 exited within ~10 ms of session.idle (#1810),
// and on 2.2.7 the plugin's event stream closed ~200 ms after
// session.execution.succeeded (#3302). The plugin therefore cannot rely on
// observing this verb's result, so the verdict is written by the process that
// computes it, which is detached and outlives opencode.
//
// Only the verdict CODE is ever recorded, never EvaluateStopHookOutput's
// Reason, which can hold plan-derived text the events file's retention
// contract forbids. The session id is recorded only when it is an opaque
// identifier.
func emitStopVerifyEvent(workdir, sessionID string, childSession bool) error {
	type stopVerdict struct {
		out []byte
		err error
	}
	done := make(chan stopVerdict, 1)
	go func() {
		out, err := hooks.EvaluateStopHookOutput(workdir)
		done <- stopVerdict{out: out, err: err}
	}()

	verdict := ""
	select {
	case r := <-done:
		switch {
		case r.err != nil:
			verdict = "error"
		case len(r.out) == 0:
			verdict = "complete"
		default:
			verdict = "blocked"
		}
	case <-time.After(stopVerifyEmitBound):
		verdict = "timeout"
	}

	path, ok := opencodeplugin.RunEventsPathFromEnv()
	if !ok {
		// Not inside a Nightgauge run, or the run's output file is not a path
		// the events file may live beside: there is nothing to record, and
		// that is not a failure.
		return nil
	}
	return opencodeplugin.AppendRunEvent(path, opencodeplugin.Event{
		Kind:      "stop_verify",
		SessionID: opencodeplugin.SanitizeEventID(sessionID),
		Child:     childSession,
		Detail:    map[string]any{"verdict": verdict},
	})
}

func hookFormatCmd() *cobra.Command {
	var filePath string

	cmd := &cobra.Command{
		Use:   "format",
		Short: "Run formatter on a saved file (PostToolUse for Write/Edit, reads JSON from stdin)",
		Long: `Run the configured formatter for a saved file.

As a PostToolUse hook for Write/Edit the payload arrives on stdin with no argv,
so --file is optional: it is an operator override for manual invocation, and
stdin is the path the hook itself uses.`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if filePath != "" {
				return printJSON(hooks.EvaluateFormat(filePath))
			}
			return printJSON(hooks.EvaluateFormatFromHook(readHookInput(cmd)))
		},
	}

	cmd.Flags().StringVar(&filePath, "file", "", "File path to format (default: read the hook payload from stdin)")
	return cmd
}

func hookInjectContextCmd() *cobra.Command {
	var workdir string

	cmd := &cobra.Command{
		Use:          "inject-context",
		Short:        "Re-inject branch, issue, and plan context into session",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if workdir == "" {
				workdir, _ = os.Getwd() // os.Getwd failure falls back to empty string; Load() handles missing workdir
			}
			return printJSON(hooks.EvaluateContext(workdir))
		},
	}

	cmd.Flags().StringVar(&workdir, "workdir", "", "Working directory (default: cwd)")
	return cmd
}

func hookNotifyCmd() *cobra.Command {
	var (
		event   string
		message string
	)

	cmd := &cobra.Command{
		Use:   "notify",
		Short: "Send desktop notification (Notification hook, reads JSON from stdin)",
		Long: `Send a desktop notification.

As a Notification hook the payload arrives on stdin with no argv, so --message
is optional: it is an operator override for manual invocation, and stdin is the
path the hook itself uses. With neither, there is nothing to announce and no
notification is sent.`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// A manual --message never reads stdin; the hook path takes both the
			// message and, unless --event is given, the event from the payload.
			if message == "" {
				payloadEvent, payloadMessage := hooks.NotifyFromHook(readHookInput(cmd))
				message = payloadMessage
				if event == "" {
					event = string(payloadEvent)
				}
			}
			if message == "" {
				return printJSON(hooks.NotifyResult{Sent: false, Error: "no notification message"})
			}
			return printJSON(hooks.EvaluateNotify(hooks.NotifyEvent(event), message))
		},
	}

	cmd.Flags().StringVar(&event, "event", "", "Notification event type (default: the payload's notification_type)")
	cmd.Flags().StringVar(&message, "message", "", "Notification message (default: read the hook payload from stdin)")
	return cmd
}

func hookCheckDepsCmd() *cobra.Command {
	var (
		checkOnly bool
		owner     string
		repo      string
	)

	cmd := &cobra.Command{
		Use:   "check-deps [issue-number]",
		Short: "Check an issue's open dependencies: native blockedBy and body declarations",
		Long: "Reports the open dependencies of the given issue: GitHub's native blockedBy relationships " +
			"and the dependencies its body declares (\"Depends on: #N\", \"Blocked by <repo> #N\", entries " +
			"under a ## Dependencies section), resolved against the workspace's repositories. " +
			"Without an issue number, falls back to checking local tool dependencies.",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// No issue number provided — fall back to legacy tool-availability check
			if len(args) == 0 {
				return printJSON(hooks.EvaluateDeps())
			}

			issueNumber, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}
			issueSvc := gh.NewIssueService(client)

			result, err := hooks.EvaluateIssueDeps(cmd.Context(), issueSvc, owner, repo, issueNumber,
				launchRepoAliases(owner+"/"+repo))
			if err != nil {
				return err
			}

			if checkOnly && result.HasOpenDependencies {
				// Print the result, then exit non-zero so callers can filter
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
				os.Exit(1)
			}

			return printJSON(result)
		},
	}

	cmd.Flags().BoolVar(&checkOnly, "check-only", false, "Exit non-zero if issue has open blockers")
	ownerFlag(cmd, &owner, "Repository owner")
	requiredRepoNameFlag(cmd, &repo, "Repository name")

	return cmd
}

func hookCheckVersionCmd() *cobra.Command {
	var (
		pluginVersion string
		skillVersion  string
	)

	cmd := &cobra.Command{
		Use:          "check-version",
		Short:        "Check version consistency between plugin.json and SKILL.md",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return printJSON(hooks.EvaluateVersionCheck(pluginVersion, skillVersion))
		},
	}

	cmd.Flags().StringVar(&pluginVersion, "plugin-version", "", "Version from plugin.json")
	cmd.Flags().StringVar(&skillVersion, "skill-version", "", "Version from SKILL.md")
	return cmd
}

func hookTestQualityCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "test-quality",
		Short: "Warn on zero-value test patterns in *.test.ts/*.spec.ts (PostToolUse for Write/Edit, reads JSON from stdin)",
		Long: `Go port of claude-plugins/nightgauge/hooks/test-quality.sh (#1642): the
same three zero-value-test checks (a tautological assertion, an empty test
body, a console.log with no expect()/assert() call), the same
NIGHTGAUGE_SKIP_TEST_QUALITY=1 opt-out, and the same *.test.ts/*.spec.ts
filter — the shell script itself is unchanged and still runs for Claude Code;
this verb exists because the OpenCode plugin path
(internal/execution/opencodeplugin/plugin/nightgauge/edit.js) has no shell
script it can spawn.

As a PostToolUse hook for Write/Edit the payload arrives on stdin with no
argv. Warnings print to stderr; this command always exits 0 and never blocks
the tool call.`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result := hooks.EvaluateTestQuality(readHookInput(cmd))
			if out := hooks.FormatWarnings(result); out != "" {
				fmt.Fprint(cmd.ErrOrStderr(), out)
			}
			return nil
		},
	}
}

func hookSanitizePromptCmd() *cobra.Command {
	var input string

	cmd := &cobra.Command{
		Use:   "sanitize-prompt",
		Short: "Screen a delegated prompt for injection attempts (PreToolUse:Task, reads JSON from stdin)",
		Long: `Screen a prompt for injection patterns before it is delegated.

As a PreToolUse hook for Task the payload arrives on stdin with no argv, so
--input is optional: it is an operator override for screening raw text, and
stdin is the path the hook itself uses.`,
		SilenceUsage:      true,
		PersistentPreRunE: gatePreRun,
		RunE: func(cmd *cobra.Command, args []string) error {
			mode := resolveSanitizationMode()
			if input != "" {
				return printPreToolUse(hooks.EvaluateSanitizeText(input, mode))
			}
			return printPreToolUse(hooks.EvaluateSanitizePrompt(readHookInput(cmd), mode))
		},
	}

	cmd.Flags().StringVar(&input, "input", "", "Text to screen (default: read the hook payload from stdin)")
	return cmd
}

func hookPostMergeCmd() *cobra.Command {
	var (
		issueNumber   int
		owner         string
		repo          string
		projectNumber int
		prNumber      int
		workdir       string
		mainCheckWait time.Duration
		alreadyMerged bool
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "post-merge",
		Short: "Run post-merge epic completion check",
		Long: `After a PR merges and its linked issue closes, check whether the parent
epic is now fully complete. If all sub-issues are closed, the epic is
auto-closed and moved to Done on the project board.

This check is non-blocking: failures are logged to stderr but do not
cause the command to exit non-zero.`,
		Example: `  nightgauge hook post-merge --issue 2358 --owner nightgauge --repo nightgauge
  nightgauge hook post-merge --issue 2358 --owner nightgauge --repo nightgauge --project 5 --json`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			// The survival journal's root, resolved ONCE so the seeder and the
			// finalizer below cannot disagree about which store they touch
			// (#1019). Deliberately separate from the process cwd: the extension
			// spawns this hook with cwd set to the run's git WORKTREE, which is
			// removed moments later by post-merge cleanup — a record written
			// there is written and then deleted, and is never seen by the
			// launch-rooted sweep that reads it back. clientFromConfig() above
			// keeps reading cwd on purpose; token and forge resolution are a
			// different question from journal placement.
			if workdir == "" {
				if wd, wdErr := os.Getwd(); wdErr == nil {
					workdir = wd
				}
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			issueSvc := gh.NewIssueService(client)
			epicSvc := gh.NewEpicService(client)
			installEpicCheckout(epicSvc)
			prSvc := gh.NewPRService(client)

			// The extension passes no --project, so resolve the board the way
			// sync-status does: the hook owns Ready on a `Refs` merge and the
			// stage sync no longer writes over it (#2706).
			cfg, cfgErr := config.Load(workdir)
			projectNumber = hookBoardProject(os.Stderr, cmd.Flags().Changed("project"), projectNumber, cfg, cfgErr, ownerPart, repoPart, workdir)
			if err := boardResolvedHook("hook post-merge", projectNumber); err != nil {
				return err
			}

			// Board syncer is only wired when a project is configured; the hook
			// no-ops the board-Done sync (#3981) when it is nil.
			var boardSvc hooks.BoardSyncer
			if projectNumber > 0 {
				boardSvc = gh.NewProjectService(client, ownerPart, projectNumber)
			}

			// (#1249, #2055) The check reader is what lets the hook verify the
			// merge: the merge commit's tree against the merged PR head's, the
			// head's required checks, and what still runs on the merge commit
			// (github.EvaluateMergedCommit). --main-check-wait bounds it; 0 is a
			// single read for an operator who will not wait out CI.
			wait := hooks.DefaultMainCheckWait()
			wait.Timeout = mainCheckWait
			result := hooks.EvaluatePostMerge(cmd.Context(), issueSvc, issueSvc, epicSvc, prSvc, boardSvc, hooks.PostMergeInput{
				IssueNumber:     issueNumber,
				RepositoryOwner: ownerPart,
				RepositoryName:  repoPart,
				ProjectNumber:   projectNumber,
				PRNumber:        prNumber,
				MainChecks:      gh.NewCIService(client),
				MainCheckWait:   wait,
				// (#2574) Comment the validation marker on a green merge so
				// the issue's program dependents are released.
				ValidationMarks: hookValidationMarks{Gate: markerTrustGate(client, workdir), issues: issueSvc},
				// (#2595) Name the remainder on an issue whose PR said Refs,
				// once per PR (#2878).
				Remainder: hookValidationMarks{Gate: markerTrustGate(client, workdir), issues: issueSvc},
				// (#3318) Tick the criteria the merged PR met.
				BodyEditor:    issueSvc,
				AlreadyMerged: alreadyMerged,
				ExcludeLabels: hookExcludeLabels(cfg),
			})
			reportMainChecks(workdir, ownerPart, repoPart, issueNumber, prNumber, result)

			// (#4151) Seed a pending survival record for an eligible single-issue
			// merge, mirroring the in-process scheduler path so the deterministic
			// plugin route also captures the breadcrumb. Best-effort/non-blocking,
			// rooted at the current working directory.
			if result.SurvivalEligible && workdir != "" {
				store := survival.NewStore(workdir)
				rec := survival.NewPending(ownerPart+"/"+repoPart, issueNumber, prNumber, result.MergedCommitSha, result.MergedAt, result.BaseRef)
				rec.MergedBy = result.MergedBy
				if result.MainChecks != nil {
					rec.MainCheckVerdict = string(result.MainChecks.Verdict)
					rec.MainCheckFailing = result.MainChecks.FailingNames()
				}
				if _, appErr := store.Append(rec); appErr != nil {
					fmt.Fprintf(os.Stderr, "Warning: post-merge survival capture failed: %v\n", appErr)
				}
			}

			// (#992) Finalize any records that are now DUE, on the same pass.
			//
			// This hook was the seeder and never the reaper: the writer ran on
			// every merge while the only automatic finalizer lived inside the
			// autonomous scheduler, triple-gated on the loop being `running`, on
			// free dispatch slots, and on graph freshness. With the loop stopped
			// this workspace reached 51 due records, the oldest a month past its
			// window — and a record aging past 2 x window folds to `unobserved`,
			// which is worthless as evidence. Lateness destroys verdicts rather
			// than delaying them.
			//
			// AGENTS.md mandates a hand squash-merge plus this hook as the
			// ROUTINE path, so this is the one caller guaranteed to run on a
			// repo that has never enabled autonomous mode. Zero GitHub calls
			// when nothing is due. Best-effort like the rest of the hook.
			if workdir != "" {
				finalizeDueSurvival(cmd.Context(), os.Stdout, os.Stderr, workdir, outputJSON)
			}

			// (#1025) Report a failure in BOTH output modes, and BEFORE the
			// --json early return.
			//
			// The hook is non-blocking and always exits 0, so its stdout is the
			// only signal there is — and every consumer read it wrong. The
			// extension logs the JSON blob at INFO under the word "completed"
			// and drops stderr; this verb's own reporting switch sat below the
			// --json return, so the path AGENTS.md tells operators to use
			// printed nothing at all on failure. stdout stays pure JSON; the
			// warning goes to stderr, where a failed rollup now names itself.
			if result.Failed {
				fmt.Fprintf(os.Stderr,
					"Warning: post-merge FAILED for issue #%d: %s%s%s\n",
					issueNumber, result.Reason,
					epicReasonSuffix(result.EpicReason),
					errorSuffix(result.Error))
				raisePostMergeFailureCard(workdir, ownerPart, repoPart, issueNumber, result)
			}

			if outputJSON {
				return printJSON(result)
			}

			// (#691) Say what happened to the board. The hook is deliberately
			// non-blocking, so exit 0 carries no information about the board
			// half — which is exactly how a closed issue with no board row went
			// unnoticed three times. "not attempted" is reported only when a
			// project WAS configured, so the common no-project invocation stays
			// quiet.
			switch result.IssueDoneSync {
			case hooks.BoardSyncRepaired:
				fmt.Printf("Issue #%d was not on project board %s/%d — added it and set it to Done.\n",
					issueNumber, ownerPart, projectNumber)
			case hooks.BoardSyncFailed:
				fmt.Fprintf(os.Stderr,
					"Warning: issue #%d is closed but its board status is NOT Done — the board is out of date.\n",
					issueNumber)
			case hooks.BoardSyncNotAttempted:
				if projectNumber > 0 && !result.PartialDelivery {
					fmt.Fprintf(os.Stderr,
						"Note: no board sync was attempted for #%d (the issue is not closed).\n", issueNumber)
				}
			}

			switch result.Reason {
			case "no_parent":
				fmt.Printf("Issue #%d has no parent epic — skipping auto-close check.\n", issueNumber)
			case "closed":
				fmt.Printf("Epic #%d auto-closed (all sub-issues complete).\n", result.EpicNumber)
			case "skipped":
				// result.EpicReason, not result.Reason — the latter is the word
				// "skipped" itself, so this line used to read "Epic #N skipped:
				// skipped" and told the operator nothing (#1025).
				fmt.Printf("Epic #%d skipped: %s\n", result.EpicNumber, result.EpicReason)
				// Name the body items holding the epic open (#1581).
				for _, task := range result.EpicPendingTasks {
					fmt.Printf("  - %s\n", task)
				}
			case "partial_delivery":
				fmt.Printf("PR #%d does not close issue #%d (Refs, not Closes) — left open; %d unmet criteria named.\n",
					prNumber, issueNumber, len(result.UnmetCriteria))
				if result.OwnerOnlyRemainder {
					fmt.Printf("Every criterion left on #%d is for the supervisor or owner — kept In review, not re-queued.\n", issueNumber)
				}
			case "pr_verify_error", "pr_not_merged", "issue_fetch_error", "auto_close_error":
				// Already reported to stderr above, in both output modes.
			default:
				fmt.Printf("Epic #%d: %s\n", result.EpicNumber, result.Reason)
			}

			return nil
		},
	}

	cmd.Flags().IntVar(&issueNumber, "issue", 0, "Issue number closed by the merge")
	cmd.Flags().StringVar(&owner, "owner", "", "Repository owner (or owner/repo)")
	repoNameFlag(cmd, &repo, "", "Repository name")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "GitHub Project number for board sync (optional)")
	cmd.Flags().IntVar(&prNumber, "pr", 0, "PR number to verify is MERGED before closing issue (optional; 0 skips verification, and skips the survival capture that needs its merge SHA)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Root of the survival journal (default: current directory). Set this when the process cwd is a transient worktree.")
	cmd.Flags().BoolVar(&alreadyMerged, "already-merged", false, "The caller's run found the PR merged and merged nothing itself: a partial delivery stays out of Ready (#2878)")
	cmd.Flags().DurationVar(&mainCheckWait, "main-check-wait", hooks.DefaultMainCheckTimeout, "How long to wait for the merge commit's check runs on the base branch to conclude before recording the verdict (0 = one immediate read, no wait). Requires --pr.")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output result as JSON")
	_ = cmd.MarkFlagRequired("issue") // cobra MarkFlagRequired never errors for known flags
	_ = cmd.MarkFlagRequired("owner") // cobra MarkFlagRequired never errors for known flags
	return cmd
}

// --- learn command ---

func learnCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "learn",
		Short: "Self-improvement loop operations",
	}
	cmd.AddCommand(learnTuneCmd(), learnAuditCmd())
	return cmd
}

func learnTuneCmd() *cobra.Command {
	var workdir string

	cmd := &cobra.Command{
		Use:          "tune",
		Short:        "Run tuning optimizer on recorded outcomes",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if workdir == "" {
				workdir, _ = os.Getwd() // os.Getwd failure falls back to empty string; Load() handles missing workdir
			}
			recorder := learning.NewRecorder(workdir)
			report, err := recorder.Calibrate()
			if err != nil {
				return err
			}

			output := map[string]interface{}{"calibration": report}

			// Tune only a MEASURED target. report.SizeAccuracy is nil when no
			// row in the corpus carried both a predicted and an actual size, and
			// substituting 0.0 there made the optimizer chase the gap between
			// "we cannot measure this" and its 0.8 goal — i.e. it adjusted the
			// parameter in proportion to how many issues lacked a size label
			// (#304). Say so instead, and leave the parameter alone.
			//
			// Current writers capture actualSize at pr-create exit. A corpus can
			// still contain no measurable size pair (older rows, runs that failed
			// before pr-create, or rows without a size prediction); say that the
			// DATA is absent without claiming the target has no writer.
			if report.SizeAccuracy == nil {
				output["tuning"] = map[string]interface{}{
					"param":           "size_accuracy",
					"measurableToday": true,
					"skipped": "this corpus has no row with both predictedSize and measured actualSize; " +
						"current writers capture actualSize from the pre-merge diff at pr-create exit, " +
						"while older rows and runs that never reached pr-create remain absent. " +
						"See docs/SELF_IMPROVEMENT_LOOP.md § Outcome Recording.",
					"measuredAlternate": modelAccuracyAlternate(report.ModelAccuracy),
				}
				return printJSON(output)
			}

			tuner := learning.NewTuner(workdir, learning.DefaultTunerConfig())
			param := learning.TuningParam{
				Name: "size_accuracy", Current: *report.SizeAccuracy,
				Target: 0.8, MinValue: 0.0, MaxValue: 1.0,
			}
			output["tuning"] = tuner.Tune(param, *report.SizeAccuracy, nil)
			return printJSON(output)
		},
	}

	cmd.Flags().StringVar(&workdir, "workdir", "", "Workspace root (default: cwd)")
	return cmd
}

func learnAuditCmd() *cobra.Command {
	var workdir string

	cmd := &cobra.Command{
		Use:          "audit",
		Short:        "Show tuning audit trail",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if workdir == "" {
				workdir, _ = os.Getwd() // os.Getwd failure falls back to empty string; Load() handles missing workdir
			}
			tuner := learning.NewTuner(workdir, learning.DefaultTunerConfig())
			entries, err := tuner.LoadAudit()
			if err != nil {
				return err
			}
			if len(entries) == 0 {
				fmt.Println("No tuning audit entries found.")
				return nil
			}
			return printJSON(entries)
		},
	}

	cmd.Flags().StringVar(&workdir, "workdir", "", "Workspace root (default: cwd)")
	return cmd
}

// --- suggest command ---

func suggestCmd() *cobra.Command {
	return &cobra.Command{
		Use:          "suggest",
		Short:        "Get suggestions for current pipeline state",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Read findings from stdin as JSON array
			input, err := os.ReadFile("/dev/stdin")
			if err != nil || len(input) == 0 {
				fmt.Println("[]")
				return nil
			}
			var findings []suggestions.Finding
			if err := json.Unmarshal(input, &findings); err != nil {
				return fmt.Errorf("parse findings: %w", err)
			}

			engine := suggestions.NewEngine()
			result := engine.Generate(findings)
			return printJSON(result)
		},
	}
}

// --- failure command ---

func failureCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "failure",
		Short: "Failure classification and analysis",
	}
	cmd.AddCommand(failureClassifyCmd())
	return cmd
}

func failureClassifyCmd() *cobra.Command {
	var (
		stage    string
		exitCode int
		stderr   string
	)

	cmd := &cobra.Command{
		Use:          "classify",
		Short:        "Classify a pipeline failure",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			classifier := failure.NewClassifier()
			result := classifier.Classify(stage, exitCode, stderr)
			return printJSON(result)
		},
	}

	cmd.Flags().StringVar(&stage, "stage", "", "Pipeline stage where failure occurred")
	cmd.Flags().IntVar(&exitCode, "exit-code", 1, "Process exit code")
	cmd.Flags().StringVar(&stderr, "stderr", "", "Error output text")
	return cmd
}

// --- teams command ---

func teamsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "teams",
		Short: "Agent team infrastructure",
	}
	cmd.AddCommand(teamsWavesCmd(), teamsDepsCmd(), teamsBudgetCmd(), teamsConflictsCmd())
	return cmd
}

func teamsWavesCmd() *cobra.Command {
	return &cobra.Command{
		Use:          "calculate-waves",
		Short:        "Compute execution waves from issues JSON (stdin)",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			input, err := os.ReadFile("/dev/stdin")
			if err != nil || len(input) == 0 {
				return fmt.Errorf("read issues from stdin")
			}

			var data struct {
				Issues []teams.SubIssue `json:"issues"`
				Deps   map[int][]int    `json:"deps"`
			}
			if err := json.Unmarshal(input, &data); err != nil {
				return fmt.Errorf("parse input: %w", err)
			}

			waves, err := teams.CalculateWaves(data.Issues, data.Deps)
			if err != nil {
				return err
			}
			return printJSON(waves)
		},
	}
}

func teamsDepsCmd() *cobra.Command {
	return &cobra.Command{
		Use:          "detect-deps",
		Short:        "Detect inter-issue dependencies (stdin JSON)",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			input, err := os.ReadFile("/dev/stdin")
			if err != nil || len(input) == 0 {
				return fmt.Errorf("read issues from stdin")
			}

			var data struct {
				Issues  []teams.SubIssue `json:"issues"`
				Sources []string         `json:"sources"`
			}
			if err := json.Unmarshal(input, &data); err != nil {
				return fmt.Errorf("parse input: %w", err)
			}

			deps := teams.DetectDependencies(data.Issues, data.Sources, teams.DefaultDependencyConfig())
			return printJSON(deps)
		},
	}
}

func teamsBudgetCmd() *cobra.Command {
	var (
		totalBudget int
		strategy    string
	)

	cmd := &cobra.Command{
		Use:          "split-budget",
		Short:        "Allocate token budget across issues (stdin JSON)",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			input, err := os.ReadFile("/dev/stdin")
			if err != nil || len(input) == 0 {
				return fmt.Errorf("read issues from stdin")
			}

			var issues []teams.SubIssue
			if err := json.Unmarshal(input, &issues); err != nil {
				return fmt.Errorf("parse issues: %w", err)
			}

			result := teams.SplitBudget(issues, totalBudget, teams.BudgetStrategy(strategy))
			return printJSON(result)
		},
	}

	cmd.Flags().IntVar(&totalBudget, "budget", 100000, "Total token budget")
	cmd.Flags().StringVar(&strategy, "strategy", "proportional", "Allocation strategy: proportional or equal")
	return cmd
}

func teamsConflictsCmd() *cobra.Command {
	return &cobra.Command{
		Use:          "detect-conflicts",
		Short:        "Detect file conflicts between parallel agents (stdin JSON)",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			input, err := os.ReadFile("/dev/stdin")
			if err != nil || len(input) == 0 {
				return fmt.Errorf("read issues from stdin")
			}

			var issues []teams.SubIssue
			if err := json.Unmarshal(input, &issues); err != nil {
				return fmt.Errorf("parse issues: %w", err)
			}

			conflicts := teams.DetectFileConflicts(issues)
			return printJSON(conflicts)
		},
	}
}

// --- validate command ---

func validateCmd() *cobra.Command {
	var (
		category   string
		reportJSON bool
	)

	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Run parallel validation comparing shell scripts and Go binary",
		Example: `  nightgauge validate
  nightgauge validate --category hooks
  nightgauge validate --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cwd, _ := os.Getwd()
			goBinary, _ := os.Executable()
			shellDir := cwd + "/claude-plugins/nightgauge/hooks"

			runner := validation.NewRunner(goBinary, shellDir)

			// Run all registered validations
			runner.RunAll(category)

			report := runner.Report()

			if reportJSON {
				return printJSON(report)
			}

			fmt.Print(validation.FormatReport(report))

			if report.Failed > 0 {
				return fmt.Errorf("%d validation(s) failed", report.Failed)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&category, "category", "", "Filter by category (hooks, git, issue, project, pr, pipeline, intelligence)")
	cmd.Flags().BoolVar(&reportJSON, "json", false, "Output report as JSON")

	return cmd
}

// --- pr command ---

func prCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pr",
		Short: "Pull request operations",
	}
	cmd.AddCommand(prCreateCmd(), prViewCmd(), prMergeCmd(), prCIWaitCmd(), prRulesetPrecheckCmd())
	return cmd
}

func prCreateCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		title      string
		body       string
		head       string
		base       string
		issue      int
		runID      string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a pull request",
		Example: `  nightgauge pr create --title "Fix bug" --head fix/123 --base main
  nightgauge pr create --title "Feature" --body "Description" --head feat/456`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if title == "" {
				return fmt.Errorf("--title is required")
			}
			if head == "" {
				return fmt.Errorf("--head is required")
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			repoID, err := client.GetRepositoryID(cmd.Context(), ownerPart, repoPart)
			if err != nil {
				return err
			}

			svc := gh.NewPRService(client)
			pr, err := svc.CreatePR(cmd.Context(), repoID, title, prCreateBody(body, issue, runID), head, base)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(pr)
			}

			fmt.Printf("Created PR #%d: %s\n", pr.Number, pr.Title)
			fmt.Printf("URL: %s\n", pr.URL)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().StringVar(&title, "title", "", "PR title (required)")
	cmd.Flags().StringVar(&body, "body", "", "PR body")
	cmd.Flags().StringVar(&head, "head", "", "Head branch (required)")
	cmd.Flags().StringVar(&base, "base", "main", "Base branch")
	cmd.Flags().IntVar(&issue, "issue", 0,
		"Issue the PR resolves; when set, the body is stamped with the pipeline marker")
	cmd.Flags().StringVar(&runID, "run-id", os.Getenv("NIGHTGAUGE_RUN_ID"),
		"Pipeline run id for the marker (default $NIGHTGAUGE_RUN_ID)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// prCreateBody appends forge.PipelineMarker to body when issue is set, so a
// PR opened through `pr create` by the pipeline is stamped like the Go
// pr-create stage's (#2506). Without an issue the body is returned unchanged.
func prCreateBody(body string, issue int, runID string) string {
	if issue <= 0 || forge.HasPipelineMarker(body) {
		return body
	}
	marker := forge.PipelineMarker("pr-create", issue, runID)
	if strings.TrimSpace(body) == "" {
		return marker
	}
	return strings.TrimRight(body, "\n") + "\n\n" + marker
}

func prViewCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "view [number]",
		Short: "View a pull request with review and check status",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid PR number: %s", args[0])
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			client, err := clientFromConfigForOwner(ownerPart)
			if err != nil {
				return err
			}

			svc := gh.NewPRService(client)
			pr, err := svc.GetPR(cmd.Context(), ownerPart, repoPart, number)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(pr)
			}

			fmt.Printf("PR #%d %s [%s]\n", pr.Number, pr.Title, pr.State)
			fmt.Printf("  %s → %s\n", pr.HeadRef, pr.BaseRef)
			fmt.Printf("  Review: %s  Checks: %s  Mergeable: %s\n",
				pr.ReviewStatus, pr.CheckStatus, pr.Mergeable)
			if pr.IsDraft {
				fmt.Println("  (Draft)")
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// prMergeResult holds the JSON output for pr merge.
type prMergeResult struct {
	Merged        bool   `json:"merged"`
	SHA           string `json:"sha"`
	Strategy      string `json:"strategy"`
	BranchDeleted bool   `json:"branch_deleted"`
	// Held reports that a pipeline review posted while the PR waited in the
	// merge queue held the merge and the PR was dequeued (#3482).
	Held       bool   `json:"held,omitempty"`
	HoldReason string `json:"hold_reason,omitempty"`
}

// prMergeReviewRecheck builds the merge-queue poll hook that re-reads the
// pipeline review while the PR is queued (#3482). It is the orchestrator's
// own re-check (DeterministicRunner.QueueReviewRecheck), with reads bound to
// ownerRepo. seenAt is zero: this verb ran no enqueue gate, so the current
// review is evaluated on the first queued poll and later polls evaluate only
// newer comments. The runner is built on the first queued poll (#3670): a
// merge that never queues loads no config and builds no client. A seam so
// tests can supply a runner with a fake reader.
var prMergeReviewRecheck = func(workdir, ownerRepo string, issue, pr int) func(context.Context, gh.MergeQueueStatus) error {
	var once sync.Once
	var hook func(context.Context, gh.MergeQueueStatus) error
	return func(ctx context.Context, st gh.MergeQueueStatus) error {
		once.Do(func() {
			runner := prMergeRecheckRunner(workdir, ownerRepo)
			hook = runner.QueueReviewRecheck(pmstages.NewRepoReviewReader(workdir, ownerRepo), workdir, issue, pr, time.Time{})
		})
		if hook == nil {
			return nil
		}
		return hook(ctx, st)
	}
}

// prMergeRecheckRunner builds the review re-check's runner bound to ownerRepo
// (#3670): the token exported for the runner's `gh` subprocesses and the
// review-filing client are ownerRepo's owner's, findings are filed in
// ownerRepo, and when ownerRepo is not the checkout's repository the review
// ledger is kept in memory instead of the checkout's file for the same issue
// number. A seam so tests can observe when it is built.
var prMergeRecheckRunner = func(workdir, ownerRepo string) *pmstages.DeterministicRunner {
	owner, _, _ := strings.Cut(ownerRepo, "/")
	cfg, err := config.Load(workdir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "WARNING: queue-wait review re-check: config unreadable, review findings cannot be filed: %v\n", err)
		cfg = nil
	} else if cfg != nil {
		exportConfiguredGitHubToken(cfg, owner)
	}
	runner := newPrStageMergeRunnerFor(cfg, owner)
	runner.SetReviewRepo(ownerRepo, !checkoutIsRepo(workdir, ownerRepo))
	return runner
}

// checkoutIsRepo reports whether workdir's origin is ownerRepo. An unreadable
// origin reports false, so the caller treats the repository as foreign.
func checkoutIsRepo(workdir, ownerRepo string) bool {
	svc, err := gitpkg.NewService(workdir)
	if err != nil {
		return false
	}
	return svc.RequireOriginRepo(ownerRepo) == nil
}

// prMergeClosedIssueRecheck builds the merge-queue poll hook that holds a
// queued PR whose issue was closed during the wait while its body still
// closes it (#3840). It is the orchestrator's own check
// (DeterministicRunner.QueueClosedIssueRecheck), with reads bound to
// ownerRepo, and fails open on any read error. A seam for tests.
var prMergeClosedIssueRecheck = func(workdir, ownerRepo string, issue, pr int) func(context.Context, gh.MergeQueueStatus) error {
	return pmstages.NewDeterministicRunner().QueueClosedIssueRecheck(pmstages.NewRepoClosedIssueReader(workdir, ownerRepo), workdir, issue, pr)
}

// prMergeHoldReason reports whether err is a queue-wait hold raised by one of
// the poll hooks `nightgauge pr merge` installs, with its reason.
func prMergeHoldReason(err error) (string, bool) {
	if reason, held := pmstages.QueueClosedIssueHoldOutcome(err); held {
		return reason, true
	}
	if out, held := pmstages.QueueReviewHoldOutcome(err); held {
		return out.Reason, true
	}
	return "", false
}

func buildBlockedMergeError(issueNumber int, blocker hooks.OpenDependency) string {
	url := fmt.Sprintf("https://github.com/%s/issues/%d", blocker.Repo, blocker.Number)
	return fmt.Sprintf(
		"Cannot merge: #%d is blocked by #%d (%s) — resolve %s first",
		issueNumber,
		blocker.Number,
		strings.ToUpper(blocker.State),
		url,
	)
}

func checkPRMergeBlockers(
	ctx context.Context,
	fetcher hooks.IssueFetcher,
	owner string,
	repo string,
	issueNumber int,
	force bool,
	repoAliases map[string]string,
) error {
	if issueNumber <= 0 || force {
		return nil
	}

	result, err := hooks.EvaluateIssueDeps(ctx, fetcher, owner, repo, issueNumber, repoAliases)
	if err != nil {
		return fmt.Errorf("check blockedBy for issue #%d: %w", issueNumber, err)
	}
	if !result.HasOpenDependencies || len(result.OpenDependencies) == 0 {
		return nil
	}

	return fmt.Errorf("%s", buildBlockedMergeError(issueNumber, result.OpenDependencies[0]))
}

func prMergeCmd() *cobra.Command {
	var (
		owner        string
		repo         string
		strategy     string
		deleteBranch bool
		issueNumber  int
		force        bool
		outputJSON   bool
	)

	cmd := &cobra.Command{
		Use:   "merge [pr-number]",
		Short: "Merge a pull request with configurable strategy",
		Args:  cobra.ExactArgs(1),
		Example: `  nightgauge pr merge 42
  nightgauge pr merge 42 --strategy squash --delete-branch --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid PR number: %s", args[0])
			}

			strategy = strings.ToUpper(strategy)
			switch strategy {
			case "SQUASH", "MERGE", "REBASE":
				// valid
			default:
				return fmt.Errorf("invalid strategy %q: must be squash, merge, or rebase", strings.ToLower(strategy))
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			client, err := clientFromConfigForOwner(ownerPart)
			if err != nil {
				return err
			}

			svc := gh.NewPRService(client)
			issueSvc := gh.NewIssueService(client)

			pr, err := svc.GetPR(cmd.Context(), ownerPart, repoPart, number)
			if err != nil {
				return fmt.Errorf("get PR #%d in %s/%s: %w", number, ownerPart, repoPart, enrichError(err))
			}

			if pr.State == "MERGED" {
				if outputJSON {
					return printJSON(&prMergeResult{Merged: true, SHA: "", Strategy: strings.ToLower(strategy), BranchDeleted: false})
				}
				fmt.Printf("PR #%d is already merged\n", number)
				return nil
			}

			if pr.State != "OPEN" {
				return fmt.Errorf("PR #%d is %s and cannot be merged", number, strings.ToLower(pr.State))
			}

			if force && issueNumber > 0 && !outputJSON {
				fmt.Fprintf(os.Stderr, "WARNING: bypassing blockedBy merge guard for issue #%d via --force\n", issueNumber)
			}
			if err := checkPRMergeBlockers(cmd.Context(), issueSvc, ownerPart, repoPart, issueNumber, force,
				launchRepoAliases(ownerPart+"/"+repoPart)); err != nil {
				return err
			}

			if issueNumber > 0 {
				// The queue wait a budgeted pr-merge stage spends after its PR
				// is enqueued is not the stage's work (#2770): record it so the
				// stage's wall-clock budget leaves it out.
				defer recordPRMergeQueueWait(&svc.QueueWait, issueNumber)()
			}
			// The queued-poll hooks are per issue: with no --issue and no issue
			// in the head branch there is no ledger and no issue to re-check,
			// so neither the closed-issue check (#3840) nor the review
			// re-check (#3482) is installed.
			if queueIssue := prMergeReviewIssue(issueNumber, pr.HeadRef); queueIssue > 0 {
				if workdir, wdErr := os.Getwd(); wdErr != nil {
					fmt.Fprintf(os.Stderr, "WARNING: queue-wait poll hooks (closed-issue, review) not installed: %v\n", wdErr)
				} else {
					// The closed-issue check runs ahead of the review re-check,
					// as in the orchestrator's queue wait (#3840).
					ownerRepo := ownerPart + "/" + repoPart
					if hook := pmstages.ComposeQueuePollHooks(
						prMergeClosedIssueRecheck(workdir, ownerRepo, queueIssue, number),
						prMergeReviewRecheck(workdir, ownerRepo, queueIssue, number),
					); hook != nil {
						svc.QueueWait.OnPoll = hook
					}
				}
			}
			sha, err := svc.MergePRWithStrategy(cmd.Context(), pr.NodeID, strategy)
			if reason, held := prMergeHoldReason(err); held {
				// Not merged: the PR left the queue and its branch stays.
				if outputJSON {
					if perr := printJSON(&prMergeResult{Merged: false, Strategy: strings.ToLower(strategy), Held: true, HoldReason: reason}); perr != nil {
						return errors.Join(perr, fmt.Errorf("PR #%d not merged: %w", number, err))
					}
				} else {
					fmt.Printf("PR #%d held in the merge queue and dequeued: %s\n", number, reason)
				}
				return fmt.Errorf("PR #%d not merged: %w", number, err)
			}
			if err != nil {
				return fmt.Errorf("merge PR #%d in %s/%s: %w", number, ownerPart, repoPart, enrichError(err))
			}

			branchDeleted := false
			if deleteBranch && pr.HeadRef != "" {
				if delErr := svc.DeleteBranch(cmd.Context(), ownerPart, repoPart, pr.HeadRef); delErr != nil {
					// Non-fatal: branch may have been auto-deleted
					_ = delErr
				} else {
					branchDeleted = true
				}
			}

			result := &prMergeResult{
				Merged:        true,
				SHA:           sha,
				Strategy:      strings.ToLower(strategy),
				BranchDeleted: branchDeleted,
			}

			if outputJSON {
				return printJSON(result)
			}

			fmt.Printf("Merged PR #%d using %s strategy\n", number, strings.ToLower(strategy))
			if branchDeleted {
				fmt.Printf("Deleted branch: %s\n", pr.HeadRef)
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().StringVar(&strategy, "strategy", "squash", "Merge strategy: squash, merge, or rebase")
	cmd.Flags().BoolVar(&deleteBranch, "delete-branch", true, "Delete head branch after merge (pass --delete-branch=false to preserve)")
	cmd.Flags().IntVar(&issueNumber, "issue", 0, "Issue number for the blockedBy pre-merge guard and the merge-queue review re-check (default: N from a type/N-slug head branch)")
	cmd.Flags().BoolVar(&force, "force", false, "Bypass the blockedBy pre-merge guard")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// prMergeReviewIssue is the issue whose review ledger the queue-wait re-check
// reads: --issue when given, else N from a `type/N-slug` head branch.
func prMergeReviewIssue(flagIssue int, headRef string) int {
	if flagIssue > 0 {
		return flagIssue
	}
	return issueFromBranch(headRef)
}

// recordPRMergeQueueWait sets opts.OnQueued to open this process's
// queue-wait interval for issue and returns the func that closes it, to run
// when the merge call returns (#2770).
func recordPRMergeQueueWait(opts *gh.MergeQueueWaitOptions, issue int) func() {
	root, err := os.Getwd()
	if err != nil {
		return func() {}
	}
	begin, end := queuewait.Track(root, issue, func(err error) {
		fmt.Fprintf(os.Stderr, "WARNING: %v\n", err)
	})
	opts.OnQueued = func(gh.MergeQueueStatus) { begin() }
	return end
}

func prCIWaitCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		timeoutSec int
		pollSecs   int
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "ci-wait [pr-number]",
		Short: "Poll CI checks for a PR until pass/fail/timeout",
		Args:  cobra.ExactArgs(1),
		Example: `  nightgauge pr ci-wait 42
  nightgauge pr ci-wait 42 --timeout 600 --poll 15 --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid PR number: %s", args[0])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewCIService(client)

			cfg := gh.WaitConfig{
				Timeout:      time.Duration(timeoutSec) * time.Second,
				PollInterval: time.Duration(pollSecs) * time.Second,
			}

			if !outputJSON {
				cfg.OnProgress = func(status *gh.CheckStatus) {
					fmt.Printf("[%ds] CI checks: %s\n", status.ElapsedSecs, status.State)
				}
			}

			result, err := svc.WaitForChecks(cmd.Context(), ownerPart, repoPart, number, cfg)
			if err != nil && result == nil {
				return err
			}

			if outputJSON {
				return printJSON(result)
			}

			if result != nil {
				switch result.State {
				case "SUCCESS":
					fmt.Printf("CI checks passed for PR #%d (%ds)\n", number, result.ElapsedSecs)
				case "FAILURE", "ERROR":
					fmt.Printf("CI checks failed for PR #%d: %s (%ds)\n", number, result.State, result.ElapsedSecs)
				case "TIMEOUT":
					fmt.Printf("CI checks timed out for PR #%d after %ds\n", number, result.ElapsedSecs)
				}
			}

			return err
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&timeoutSec, "timeout", 600, "Timeout in seconds")
	cmd.Flags().IntVar(&pollSecs, "poll", 30, "Poll interval in seconds")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// --- pr ruleset-precheck command ---

func prRulesetPrecheckCmd() *cobra.Command {
	var (
		owner       string
		repo        string
		autoSatisfy bool
		outputJSON  bool
	)

	cmd := &cobra.Command{
		Use:   "ruleset-precheck <pr-number>",
		Short: "Detect and auto-satisfy branch rulesets blocking merge",
		Long:  "Detects GitHub branch rulesets that would block a PR merge. Advisory rules such as copilot_code_review are reported under advisory_rules and never block.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			prNumber, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid PR number: %s", args[0])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewRulesetService(client)

			result, err := svc.CheckRulesets(cmd.Context(), ownerPart, repoPart, prNumber)
			if err != nil {
				return err
			}

			if autoSatisfy && len(result.Blockers) > 0 {
				resolved, err := svc.SatisfyRulesets(cmd.Context(), ownerPart, repoPart, prNumber, result.Blockers)
				if err != nil {
					return fmt.Errorf("auto-satisfy failed: %w", err)
				}
				result.ResolvedBlockers = resolved
				result.Blockers = subtractStrings(result.Blockers, resolved)
				result.AllowedToMerge = len(result.Blockers) == 0
				if result.AllowedToMerge {
					result.Message = "All detected ruleset blockers were auto-satisfied — safe to merge."
				} else {
					result.Message = fmt.Sprintf("Unresolved ruleset blockers on %q after auto-satisfy: %s",
						result.BaseRef, strings.Join(result.Blockers, ", "))
				}
			}

			// Config-mismatch probe (#184): a required check produced by a
			// continue-on-error job reports its real conclusion to branch
			// rules, so it can never turn green while the underlying command
			// fails — a non-retryable config blocker, not transient CI.
			ciSvc := gh.NewCIService(client)
			requiredChecks := result.RequiredChecks
			if union, unionErr := ciSvc.GetRequiredCheckNames(cmd.Context(), ownerPart, repoPart, result.BaseRef); unionErr == nil && len(union) > 0 {
				requiredChecks = union
			}
			var mismatches []cipkg.RequiredCheckConfigMismatch
			var silentSkipRisks []cipkg.SilentSkipRisk
			if workdir, wdErr := os.Getwd(); wdErr == nil {
				mismatches = cipkg.DetectRequiredCheckConfigMismatches(workdir, requiredChecks)
				// Forward-looking net (#1817): flags the same bare-`if:`-after-a-
				// conditional-step anti-pattern across every job in every workflow,
				// not just the one this issue's evidence came from. Never a merge
				// blocker — a warning surfaces the latent risk without holding this
				// PR's own merge hostage to auditing jobs it did not touch.
				silentSkipRisks = cipkg.DetectSilentSkipRisk(workdir)
			}
			if len(mismatches) > 0 {
				prSvc := gh.NewPRService(client)
				if pr, prErr := prSvc.GetPR(cmd.Context(), ownerPart, repoPart, prNumber); prErr == nil {
					if checks, chErr := ciSvc.GetIndividualCheckRuns(cmd.Context(), ownerPart, repoPart, pr.HeadRef); chErr == nil {
						for i := range mismatches {
							mismatches[i].Failing = checkRunFailing(checks, mismatches[i].Check)
						}
					}
				}
				for _, m := range mismatches {
					if !m.Failing {
						continue
					}
					result.Blockers = append(result.Blockers, "required-check-config-mismatch:"+m.Check)
					result.AllowedToMerge = false
					result.Message = "CONFIG BLOCKER (non-retryable): " + m.Remediation +
						" Do not retry the merge — escalate to a human."
				}
			}

			if outputJSON {
				return printJSON(struct {
					*gh.RulesetCheckResult
					ConfigMismatches []cipkg.RequiredCheckConfigMismatch `json:"config_mismatches,omitempty"`
					SilentSkipRisks  []cipkg.SilentSkipRisk              `json:"silent_skip_risks,omitempty"`
				}{result, mismatches, silentSkipRisks})
			}

			fmt.Printf("Branch ruleset pre-check for PR #%d (base: %s)\n", prNumber, result.BaseRef)
			if len(requiredChecks) > 0 {
				fmt.Printf("Required status checks (classic + ruleset): %s\n", strings.Join(requiredChecks, ", "))
			}
			for _, m := range mismatches {
				if m.Failing {
					fmt.Printf("CONFIG BLOCKER (non-retryable): %s\n", m.Remediation)
				} else {
					fmt.Printf("Config hazard: %s\n", m.Remediation)
				}
			}
			for _, r := range silentSkipRisks {
				fmt.Printf("Config hazard: %s (%s, job %q, step %q)\n", r.Remediation, r.WorkflowPath, r.JobKey, r.StepName)
			}
			if len(result.DetectedRules) == 0 {
				fmt.Println("No blocking rulesets detected — safe to merge.")
			} else {
				fmt.Printf("Detected rules: %s\n", strings.Join(result.DetectedRules, ", "))
				if autoSatisfy {
					if len(result.ResolvedBlockers) > 0 {
						fmt.Printf("Auto-satisfied: %s\n", strings.Join(result.ResolvedBlockers, ", "))
					}
					if len(result.Blockers) == 0 {
						fmt.Println("All blockers resolved — safe to merge.")
					} else {
						fmt.Printf("Unresolved blockers: %s\n", strings.Join(result.Blockers, ", "))
					}
				} else {
					fmt.Printf("Blocking rulesets: %s\n", strings.Join(result.Blockers, ", "))
				}
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().BoolVar(&autoSatisfy, "auto-satisfy", false, "Attempt to auto-satisfy detected blockers")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// checkRunFailing reports whether the named check run has a terminal
// non-passing conclusion. Names are compared case-insensitively — a ruleset
// context must equal the check-run name for GitHub to count it satisfied.
func checkRunFailing(checks []gh.CheckDetail, name string) bool {
	for _, c := range checks {
		if !strings.EqualFold(c.Name, name) {
			continue
		}
		switch c.Conclusion {
		case "FAILURE", "ERROR", "TIMED_OUT", "CANCELLED", "ACTION_REQUIRED":
			return true
		}
	}
	return false
}

// --- ci command ---

func ciCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ci",
		Short: "CI check operations (wait, logs, history, discover-commands, gate-status, gate-run, gate-record)",
		// A group with no Run prints help and exits 0 for any unknown verb, so a
		// removed verb such as parity-check would look like it succeeded (#2816).
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error { return c.Help() },
	}
	cmd.AddCommand(ciWaitCmd(), ciLogsCmd(), ciHistoryCmd(), ciDiscoverCommandsCmd(), ciClassifyCmd(), ciClassifyUISurfaceCmd(), ciChecksCompleteCmd(), ciGateStatusCmd(), ciGateRunCmd(), ciGateRecordCmd(), ciGateCountCmd())
	return cmd
}

// checksCompleteCapability is the line `ci checks-complete --help` prints so
// scripts/post-merge-check.sh can tell this binary applies the #2055
// merged-PR rule. An older binary demands the required checks on the merge
// commit, which no longer run on push, so it would say NOT-YET forever; the
// script falls back to its own rule instead of handing off to it.
const checksCompleteCapability = "capability: merged-pr-gate"

// checksCompleteResult is the JSON shape of `nightgauge ci checks-complete`.
type checksCompleteResult struct {
	Verdict       gh.ChecksCompleteVerdict `json:"verdict"`
	Reasons       []string                 `json:"reasons,omitempty"`
	Sha           string                   `json:"sha"`
	Branch        string                   `json:"branch,omitempty"`
	RequiredNames []string                 `json:"requiredNames,omitempty"`
	Polls         int                      `json:"polls"`
	CrossChecked  bool                     `json:"crossChecked"`
	// PRNumber, PRHeadSha and TreesMatch describe the merged pull request
	// behind sha (#2055); all empty when sha has none. TreesMatch true means
	// the PR head's required checks were the gate for this merge.
	PRNumber   int    `json:"prNumber,omitempty"`
	PRHeadSha  string `json:"prHeadSha,omitempty"`
	TreesMatch *bool  `json:"treesMatch,omitempty"`
	// CouldNotRun is why the commit was not measured at all (#1691). Set only
	// with verdict not-yet and exit 2: a failure to measure is never red.
	CouldNotRun string `json:"couldNotRun,omitempty"`
}

// Exit codes of `nightgauge ci checks-complete`, shared with
// scripts/post-merge-check.sh.
const (
	exitChecksGreen = 0
	// exitChecksRed: at least one completed check run or commit status failed.
	// The only code that says main is red.
	exitChecksRed = 1
	// exitChecksNotObservable: still running, a required context has not
	// appeared, or the commit could not be measured. Wait and re-run.
	exitChecksNotObservable = exitCouldNotRun
)

// checksCompleteReader is what pollChecksComplete needs from the forge.
// *github.CIService satisfies it; tests substitute a fake. GetCommitChecks is
// the same reader the post-merge hook's main verification polls
// (hooks.MainCheckReader), so the two cannot disagree about which contexts a
// commit carries (#1674).
type checksCompleteReader interface {
	GetCommitChecks(ctx context.Context, owner, repo, ref string) ([]gh.CheckDetail, error)
	GetWorkflowRunsForRef(ctx context.Context, owner, repo, sha string) ([]gh.WorkflowRunSummary, error)
}

// checksCompleteNow is the clock EvaluateMergedCommit's merge-commit grace
// reads; tests pin it.
var checksCompleteNow = time.Now

// requiredCheckReader resolves a branch's required checks; *github.CIService
// satisfies it, so pollChecksComplete can re-resolve against a merged PR's
// base branch.
type requiredCheckReader interface {
	GetRequiredCheckNames(ctx context.Context, owner, repo, branch string) ([]string, error)
}

// pollChecksComplete is ciChecksCompleteCmd's polling loop, extracted for
// testability. It confirms a terminal-looking verdict (green/red) across two
// consecutive polls before trusting it (#1540 §3) — a verdict that changes
// between polls resets the confirmation, and NOT-YET never needs one. The
// single-read case (maxPolls==1) cannot confirm across two reads by
// definition and returns its one read as final, matching the existing
// `--main-check-wait 0` / `Timeout: 0` semantics elsewhere in this codebase.
//
// sleep is nil in production (real timer); tests inject a no-op.
func pollChecksComplete(ctx context.Context, reader checksCompleteReader, owner, repo, sha, branch string, requiredNames []string, requiredKnown bool, maxPolls int, interval time.Duration, skipCrossCheck bool, sleep func(context.Context, time.Duration) error, progress func(poll, maxPolls int, verdict gh.ChecksCompleteVerdict)) (checksCompleteResult, error) {
	if sleep == nil {
		sleep = func(ctx context.Context, d time.Duration) error {
			select {
			case <-time.After(d):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}

	res := checksCompleteResult{Sha: sha, Branch: branch, RequiredNames: requiredNames, CrossChecked: !skipCrossCheck}
	var lastVerdict gh.ChecksCompleteVerdict

	// #2055: when sha is a merged PR's merge commit, the PR head's required
	// checks are the gate (gh.EvaluateMergedCommit). Re-asked each poll until
	// found (the commit-to-PR association can trail a merge by a moment), then
	// fixed: a merged PR's head and trees do not change. A reader without the
	// capability, or a sha with no merged PR, keeps the merge-commit-only rule.
	provReader, canProve := reader.(gh.MergeProvenanceReader)
	var prov *gh.MergeProvenance
	noPush := false

	for poll := 1; ; poll++ {
		res.Polls = poll
		if canProve && prov == nil {
			p, err := provReader.GetMergeProvenance(ctx, owner, repo, sha)
			if err != nil {
				return res, err
			}
			if prov = p; prov != nil {
				match := prov.TreesMatch()
				res.PRNumber, res.PRHeadSha, res.TreesMatch = prov.PRNumber, prov.HeadSHA, &match
				// The required set is the merged PR's base branch's, as in
				// the bash fallback and the hook, not the default branch's.
				if rr, ok := reader.(requiredCheckReader); ok && prov.BaseRef != "" && prov.BaseRef != branch {
					names, err := rr.GetRequiredCheckNames(ctx, owner, repo, prov.BaseRef)
					requiredNames, requiredKnown = names, err == nil
					branch = prov.BaseRef
					res.Branch, res.RequiredNames = branch, requiredNames
				}
				noPush = gh.NoPushWorkflows(ctx, reader, owner, repo, prov)
			}
		}
		checks, err := reader.GetCommitChecks(ctx, owner, repo, sha)
		if err != nil {
			return res, err
		}

		var runs []gh.WorkflowRunSummary
		if !skipCrossCheck {
			// Best-effort (plan §2): a caller without actions/runs access
			// (rate limit, scope) still gets the required-name guarantee —
			// nil runs skip the cross-check layer.
			runs, _ = reader.GetWorkflowRunsForRef(ctx, owner, repo, sha)
		}

		ev := gh.MergeEvidence{Provenance: prov, MergeChecks: checks, RequiredNames: requiredNames, RequiredKnown: requiredKnown, Runs: runs, Now: checksCompleteNow(), NoPushWorkflows: noPush}
		if prov != nil {
			// #2430: check identity for a cancelled duplicate, read only
			// when one exists; post-merge observation only.
			ev.MergeSuites = gh.SuiteWorkflowsFor(ctx, reader, owner, repo, sha, checks)
			// #2952: a run a newer push on the base branch cancelled.
			ev.NewerPushCancels = gh.NewerPushCancelsFor(ctx, reader, owner, repo, sha, prov, checks, runs)
		}
		if ev.PRHeadIsEvidence() {
			if ev.HeadChecks, err = reader.GetCommitChecks(ctx, owner, repo, prov.HeadSHA); err != nil {
				return res, err
			}
			ev.HeadSuites = gh.SuiteWorkflowsFor(ctx, reader, owner, repo, prov.HeadSHA, ev.HeadChecks)
		}
		verdict, reasons := gh.EvaluateMergedCommit(ev)
		res.Verdict, res.Reasons = verdict, reasons

		confirmed := false
		if verdict == gh.ChecksNotYet {
			lastVerdict = ""
		} else if lastVerdict == verdict || poll >= maxPolls {
			confirmed = true
		} else {
			lastVerdict = verdict
		}

		if confirmed || poll >= maxPolls {
			return res, nil
		}
		if progress != nil {
			progress(poll, maxPolls, verdict)
		}
		if err := sleep(ctx, interval); err != nil {
			return res, err
		}
	}
}

// ciChecksCompleteCmd implements `nightgauge ci checks-complete <sha> [--repo
// owner/repo] [--branch <branch>] [--json]` — the #1540 shared completeness
// verb: pr-merge and scripts/post-merge-check.sh both delegate to it (via the
// binary-discovery cascade) instead of each hand-rolling the raw check-runs
// idiom, so there is exactly one implementation of "did this SHA's CI go
// green?" (github.EvaluateCommitChecks, cross-checked) behind both callers —
// the same evaluation the post-merge hook applies to a merge commit (#1674).
//
// When the SHA is a merged pull request's merge commit (#2055), the PR run is
// the gate: the merge commit's tree must equal the PR head's tree, the PR
// head's required checks must all have passed, and whatever else still runs
// on the merge commit must be green, still running being NOT-YET. cache-warm
// never counts; CodeQL's merge-commit runs are informational (reported, never
// deciding), because the PR's required CodeQL run analysed the same tree.
// If the trees differ (a ruleset bypass), or the SHA has no merged PR, the
// rule is the SHA's own checks: every check run and commit status counts, a
// failed optional check is RED, a still-running one is NOT-YET, and required
// contexts resolved from branch protection and rulesets must be present.
//
// Exit codes match post-merge-check.sh's contract so the script's delegation
// is a drop-in: 0 GREEN, 1 RED, 2 NOT-YET. Exit 1 is reserved for a completed
// check that failed; anything that prevents measuring — token resolution, an
// auth failure, a network error, a rate limit, a 5xx, an unparseable response,
// even a bad argument — exits 2 with a "could not run:" line (#1691), because
// reporting it as red sends the operator to "fix" a main that may be green.
func ciChecksCompleteCmd() *cobra.Command {
	var (
		opts        checksCompleteOptions
		timeoutMins int
		pollSecs    int
	)

	cmd := &cobra.Command{
		Use:   "checks-complete <sha>",
		Short: "Answer \"did this SHA's CI go green?\" — for a merge commit, the merged PR head's required checks on the same tree plus the merge commit's own runs",
		Long: "Answer \"did this SHA's CI go green?\" with the post-merge rule of #2055: for a merged PR's\n" +
			"merge commit, the merge commit's tree must equal the PR head's, the head's required checks\n" +
			"must have passed, and the checks still running on the merge commit (not cache-warm; CodeQL is\n" +
			"reported but informational, since the PR's own CodeQL run analysed the same tree) must be\n" +
			"green. Exit 0 green, 1 red, 2 not yet observable.\n\n" +
			// scripts/post-merge-check.sh greps --help for this exact line
			// before handing off; a binary without it gets the script's own
			// rule. Never remove or reword it.
			checksCompleteCapability,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		Example: `  nightgauge ci checks-complete abc1234 --repo nightgauge/nightgauge
  nightgauge ci checks-complete abc1234 --repo nightgauge/nightgauge --branch main --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.interval = time.Duration(pollSecs) * time.Second
			opts.timeout = time.Duration(timeoutMins) * time.Minute
			code := runChecksComplete(cmd.Context(), args[0], opts, clientFromConfig, nil, os.Stdout, os.Stderr)
			if code != exitChecksGreen {
				return verdictExit{code: code}
			}
			return nil
		},
	}
	markCouldNotRunExit(cmd)

	ownerFlag(cmd, &opts.owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &opts.repo, "Repository (owner/name or name)")
	cmd.Flags().StringVar(&opts.branch, "branch", "", "Branch to resolve required checks against (default: repo's default branch)")
	cmd.Flags().BoolVar(&opts.outputJSON, "json", false, "Output result as JSON")
	cmd.Flags().IntVar(&timeoutMins, "timeout", 0, "Wall-clock budget in minutes (0 = a single read, matching --main-check-wait 0)")
	cmd.Flags().IntVar(&pollSecs, "poll", int(hooks.DefaultMainCheckPollInterval/time.Second), "Poll interval in seconds")
	cmd.Flags().BoolVar(&opts.skipCrossCheck, "no-cross-check", false, "Skip the actions/runs per-run cross-check (rate limit, scope)")
	return cmd
}

// checksCompleteOptions are the flags of `nightgauge ci checks-complete`.
type checksCompleteOptions struct {
	owner, repo, branch string
	outputJSON          bool
	// timeout is the wall-clock budget; zero is a single read.
	timeout time.Duration
	// interval is the gap between reads; zero or less takes the default.
	interval       time.Duration
	skipCrossCheck bool
}

// runChecksComplete measures sha, writes the verdict, and returns the exit
// code. It is the whole verb minus cobra, so every path to an exit code is
// testable (#1691).
//
// Only a verdict returns exitChecksRed. Every error on the way to one returns
// exitChecksNotObservable with a "could not run:" line: an error is the
// absence of a measurement, and the contract's answer to "I could not look" is
// "wait and re-run", never "main is red".
//
// newClient resolves the GitHub client (clientFromConfig in production); sleep
// is nil in production.
func runChecksComplete(ctx context.Context, sha string, opts checksCompleteOptions, newClient func() (*gh.Client, error), sleep func(context.Context, time.Duration) error, stdout, stderr io.Writer) int {
	ownerPart, repoPart := splitRepo(opts.owner, opts.repo)
	branch := opts.branch

	couldNotRun := func(err error) int {
		reason := oneLine(err.Error())
		if opts.outputJSON {
			res := checksCompleteResult{Verdict: gh.ChecksNotYet, Sha: sha, Branch: branch, CouldNotRun: reason}
			if data, mErr := json.MarshalIndent(res, "", "  "); mErr == nil {
				fmt.Fprintln(stdout, string(data))
			}
			fmt.Fprintf(stderr, "could not run: %s\n", reason)
		} else {
			fmt.Fprintln(stdout, "NOT-YET")
			fmt.Fprintf(stdout, "  could not run: %s\n", reason)
		}
		fmt.Fprintf(stderr, "%s@%s was not measured; this is not a verdict on it. Fix the cause and re-run.\n", repoPart, sha)
		return exitChecksNotObservable
	}

	client, err := newClient()
	if err != nil {
		return couldNotRun(fmt.Errorf("resolve GitHub client: %w", err))
	}
	svc := gh.NewCIService(client)

	if branch == "" {
		meta, metaErr := gh.NewRepoService(client).RepoMetadata(ctx, ownerPart, repoPart)
		if metaErr == nil && meta != nil && meta.DefaultBranch != "" {
			branch = meta.DefaultBranch
		}
	}

	// A failed lookup leaves the set unknown, and an unknown set is never
	// green (#2055): the gate cannot be verified without it, so the verdict
	// is NOT-YET rather than the all-checks idiom's possible false green.
	requiredNames, reqErr := svc.GetRequiredCheckNames(ctx, ownerPart, repoPart, branch)
	requiredKnown := reqErr == nil
	if !requiredKnown {
		requiredNames = nil
	}

	interval := opts.interval
	if interval <= 0 {
		interval = hooks.DefaultMainCheckPollInterval
	}
	maxPolls := 1 + int(opts.timeout/interval)

	var progress func(poll, maxPolls int, verdict gh.ChecksCompleteVerdict)
	if !opts.outputJSON {
		progress = func(poll, maxPolls int, verdict gh.ChecksCompleteVerdict) {
			fmt.Fprintf(stderr, "[%d/%d] %s@%s — %s\n", poll, maxPolls, repoPart, sha, verdict)
		}
	}

	res, err := pollChecksComplete(ctx, svc, ownerPart, repoPart, sha, branch, requiredNames, requiredKnown, maxPolls, interval, opts.skipCrossCheck, sleep, progress)
	if err != nil {
		return couldNotRun(err)
	}

	if opts.outputJSON {
		data, err := json.MarshalIndent(res, "", "  ")
		if err != nil {
			return couldNotRun(fmt.Errorf("encode result: %w", err))
		}
		fmt.Fprintln(stdout, string(data))
	} else {
		switch res.Verdict {
		case gh.ChecksComplete:
			fmt.Fprintln(stdout, "GREEN")
		case gh.ChecksIncomplete:
			fmt.Fprintln(stdout, "RED")
		default:
			fmt.Fprintln(stdout, "NOT-YET")
		}
		for _, r := range res.Reasons {
			fmt.Fprintln(stdout, "  "+r)
		}
	}

	switch res.Verdict {
	case gh.ChecksComplete:
		return exitChecksGreen
	case gh.ChecksIncomplete:
		return exitChecksRed
	default:
		return exitChecksNotObservable
	}
}

// ciClassifyUISurfaceCmd implements
// `nightgauge ci classify-ui-surface --base <ref> --head <ref> [--repo <name>] [--json]`.
// It decides whether a diff touches frontend code in a UI-bearing repo — the
// deterministic trigger for feature-validate's verify-ui gate (#4193). Built on
// the same shared changeClassifier.Classify primitive as ciClassifyCmd
// (CI fast-track) and gate relaxation, following the established one-primitive
// multiple-consumers pattern rather than overloading ClassifyForCI's CI-specific
// semantics.
func ciClassifyUISurfaceCmd() *cobra.Command {
	var (
		outputJSON bool
		base       string
		head       string
		repo       string
		workdir    string
	)

	cmd := &cobra.Command{
		Use:          "classify-ui-surface",
		Short:        "Decide whether a diff (base...head) touches UI-bearing frontend surface",
		SilenceUsage: true,
		Example: `  nightgauge ci classify-ui-surface --base origin/main --head HEAD --json
  nightgauge ci classify-ui-surface --base "$BASE_SHA" --repo acme-dashboard --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if base == "" {
				return fmt.Errorf("--base is required")
			}
			if workdir == "" {
				workdir, _ = os.Getwd()
			}
			repoName := repo
			if repoName == "" {
				repoName = filepath.Base(workdir)
			}
			files, err := cipkg.ChangedFilesFromGit(workdir, base, head)
			if err != nil {
				// Fail-closed here (opposite of CI's fail-open): an unclassifiable
				// diff must NOT silently skip the web gate — record it as touching
				// the surface so the gate runs (or explicitly skips with a reason
				// if no flow exists), never a silent pass.
				res := uiSurfaceResult{TouchesUISurface: true, Reason: fmt.Sprintf("git diff failed (treating as UI-relevant): %v", err), Repo: repoName}
				if outputJSON {
					return printJSON(res)
				}
				fmt.Println(res.Reason)
				return nil
			}
			touches, reason := changeClassifier.TouchesUISurface(files, repoName, changeClassifier.DefaultUIBearingRepos())
			res := uiSurfaceResult{TouchesUISurface: touches, Reason: reason, Repo: repoName}
			if outputJSON {
				return printJSON(res)
			}
			fmt.Printf("touches_ui_surface=%v repo=%s — %s\n", res.TouchesUISurface, res.Repo, res.Reason)
			return nil
		},
	}

	cmd.Flags().StringVar(&base, "base", "", "Base ref/SHA (required)")
	cmd.Flags().StringVar(&head, "head", "HEAD", "Head ref/SHA")
	repoNameFlag(cmd, &repo, "", "Repo identifier (default: workdir basename)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output result as JSON")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Working directory (default: cwd)")
	return cmd
}

// uiSurfaceResult is the JSON shape read by feature-validate's verify-ui gate
// (skills/nightgauge-feature-validate/_includes/verify-ui-gate.md).
type uiSurfaceResult struct {
	TouchesUISurface bool   `json:"touches_ui_surface"`
	Repo             string `json:"repo"`
	Reason           string `json:"reason"`
}

// ciClassifyCmd implements `nightgauge ci classify --base <ref> --head <ref> [--json]`.
// It classifies the diff between base and head into a CI fast-track decision so
// the always-running `changes` gate job can skip the heavy jobs' expensive steps
// on documentation-only changes without ever skipping a required job (which
// would deadlock branch protection). See docs §4127 and internal/ci/classify.go.
func ciClassifyCmd() *cobra.Command {
	var (
		outputJSON bool
		base       string
		head       string
		workdir    string
	)

	cmd := &cobra.Command{
		Use:          "classify",
		Short:        "Classify the diff (base...head) into CI fast-track job decisions",
		SilenceUsage: true,
		Example: `  nightgauge ci classify --base origin/main --head HEAD --json
  nightgauge ci classify --base "$BASE_SHA" --head "$HEAD_SHA" --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if base == "" {
				return fmt.Errorf("--base is required")
			}
			if workdir == "" {
				workdir, _ = os.Getwd()
			}
			files, err := cipkg.ChangedFilesFromGit(workdir, base, head)
			if err != nil {
				// Fail-open: an unclassifiable diff runs the full suite so CI never
				// under-tests a change it could not classify.
				res := cipkg.FailOpenResult(fmt.Sprintf("git diff failed (running full CI): %v", err))
				if outputJSON {
					return printJSON(res)
				}
				fmt.Println(res.Reason)
				return nil
			}
			res := cipkg.ClassifyForCI(files)
			if outputJSON {
				return printJSON(res)
			}
			fmt.Printf("change_class=%s run_heavy=%v — %s\n", res.ChangeClass, res.RunHeavy, res.Reason)
			return nil
		},
	}

	cmd.Flags().StringVar(&base, "base", "", "Base ref/SHA (required)")
	cmd.Flags().StringVar(&head, "head", "HEAD", "Head ref/SHA")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output result as JSON")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Working directory (default: cwd)")
	return cmd
}

// ciDiscoverCommandsCmd implements `nightgauge ci discover-commands [--workflow <path>] [--json]`.
func ciDiscoverCommandsCmd() *cobra.Command {
	var (
		outputJSON   bool
		workdir      string
		workflowPath string
	)

	cmd := &cobra.Command{
		Use:          "discover-commands",
		Short:        "Parse CI workflow and return run-step commands as JSON",
		SilenceUsage: true,
		Example: `  nightgauge ci discover-commands
  nightgauge ci discover-commands --workflow .github/workflows/ci.yml --json
  nightgauge ci discover-commands --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if workdir == "" {
				wd, err := os.Getwd()
				if err != nil {
					return fmt.Errorf("get working directory: %w", err)
				}
				workdir = wd
			}

			// commands.* overrides come from the merged config tiers; a
			// config that fails to load fails discovery, as it fails
			// `build run` (#3493).
			overrides, err := config.LoadCommandOverrides(workdir)
			if err != nil {
				return fmt.Errorf("load config for command overrides: %w", err)
			}
			result, err := cipkg.DiscoverCommands(cmd.Context(), workdir, workflowPath, overrides)
			if err != nil {
				return fmt.Errorf("discover CI commands: %w", err)
			}

			if outputJSON {
				return printJSON(result)
			}

			if result.WorkflowPath != "" {
				fmt.Printf("Workflow: %s\n", result.WorkflowPath)
			}
			fmt.Printf("Framework: %s\n", result.Framework)
			fmt.Printf("Commands (%d):\n", len(result.Commands))
			for _, c := range result.Commands {
				fmt.Printf("  %s\n", c)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output result as JSON")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Working directory (default: cwd)")
	cmd.Flags().StringVar(&workflowPath, "workflow", "", "Path to GitHub Actions workflow YAML (default: auto-discover)")
	return cmd
}

func ciWaitCmd() *cobra.Command {
	var (
		owner        string
		repo         string
		timeoutMins  int
		timeoutSecs  int
		pollSecs     int
		outputJSON   bool
		requiredOnly bool
	)

	cmd := &cobra.Command{
		Use:   "wait [pr-number]",
		Short: "Poll CI check status until pass/fail/timeout",
		Args:  cobra.ExactArgs(1),
		Example: `  nightgauge ci wait 42
  nightgauge ci wait 42 --timeout 60 --poll 15
  nightgauge ci wait 42 --required-only
  nightgauge ci wait 42 --timeout-secs 90 --json   # bounded chunk for tool-budget-constrained callers (#187)`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid PR number: %s", args[0])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewCIService(client)

			cfg := gh.WaitConfig{
				Timeout:      time.Duration(timeoutMins) * time.Minute,
				PollInterval: time.Duration(pollSecs) * time.Second,
			}
			// --timeout-secs overrides --timeout: bounded-chunk mode for
			// callers running inside an agent tool budget (#187).
			if timeoutSecs > 0 {
				cfg.Timeout = time.Duration(timeoutSecs) * time.Second
				if cfg.PollInterval > cfg.Timeout {
					cfg.PollInterval = 10 * time.Second
				}
			}

			if requiredOnly {
				// Get the PR to determine base branch for required check lookup
				prSvc := gh.NewPRService(client)
				pr, err := prSvc.GetPR(cmd.Context(), ownerPart, repoPart, number)
				if err != nil {
					return fmt.Errorf("get PR for required-only mode: %w", err)
				}

				requiredNames, err := svc.GetRequiredCheckNames(cmd.Context(), ownerPart, repoPart, pr.BaseRef)
				if err != nil {
					return fmt.Errorf("get required check names: %w", err)
				}

				if len(requiredNames) > 0 {
					cfg.RequiredCheckNames = requiredNames
					if !outputJSON {
						fmt.Printf("[required-only] Required checks: %s\n", strings.Join(requiredNames, ", "))
						fmt.Println("Waiting for required checks to pass (non-required checks will be ignored)...")
					}
				} else {
					if !outputJSON {
						fmt.Println("No required checks configured — waiting for all checks")
					}
				}
			}

			if !outputJSON {
				cfg.OnProgress = func(status *gh.CheckStatus) {
					fmt.Printf("[%ds] CI checks: %s\n", status.ElapsedSecs, status.State)
				}
			}

			result, err := svc.WaitForChecks(cmd.Context(), ownerPart, repoPart, number, cfg)
			if err != nil && result == nil {
				return err
			}

			// Timeout is a distinct, meaningful outcome for chunked callers
			// (#187): exit 2 = "budget expired, checks still pending" so the
			// skill layer can distinguish it from pass (0) and failure (1)
			// and decide whether cumulative budget remains for another chunk.
			timedOut := result != nil && result.State == "TIMEOUT"

			if outputJSON {
				if jsonErr := printJSON(result); jsonErr != nil {
					return jsonErr
				}
				if timedOut {
					os.Exit(2)
				}
				return nil
			}

			if result != nil {
				switch result.State {
				case "SUCCESS":
					fmt.Printf("CI checks passed for PR #%d (%ds)\n", number, result.ElapsedSecs)
				case "FAILURE", "ERROR":
					fmt.Printf("CI checks failed for PR #%d: %s (%ds)\n", number, result.State, result.ElapsedSecs)
				case "TIMEOUT":
					fmt.Printf("CI checks timed out for PR #%d after %ds\n", number, result.ElapsedSecs)
				}
			}

			if timedOut {
				os.Exit(2)
			}
			if err != nil {
				return err
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&timeoutMins, "timeout", 30, "Timeout in minutes")
	cmd.Flags().IntVar(&timeoutSecs, "timeout-secs", 0, "Timeout in seconds — overrides --timeout when > 0. Fits one bounded chunk inside a ~2-minute agent tool budget (#187)")
	cmd.Flags().IntVar(&pollSecs, "poll", 30, "Poll interval in seconds")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&requiredOnly, "required-only", false, "Wait only for branch-protection-required checks")
	return cmd
}

func ciLogsCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "logs [run-id]",
		Short: "Download CI failure logs for a workflow run",
		Args:  cobra.ExactArgs(1),
		Example: `  nightgauge ci logs 12345678
  nightgauge ci logs 12345678 --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			runID, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return fmt.Errorf("invalid run ID: %s", args[0])
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewCIService(client)
			result, err := svc.GetRunLogs(cmd.Context(), ownerPart, repoPart, runID)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(result)
			}

			fmt.Printf("Run %d [%s]\n", result.RunID, result.Status)
			fmt.Printf("URL: %s\n", result.URL)
			if result.Content != "" {
				fmt.Println("\n--- Logs ---")
				fmt.Println(result.Content)
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// --- git command ---

func gitCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "git",
		Short: "Git operations via go-git (no system git required)",
	}
	cmd.AddCommand(
		gitCurrentBranchCmd(),
		gitRepoSlugCmd(),
		gitBranchCreateCmd(),
		gitCheckoutCmd(),
		gitStatusGitCmd(),
		gitCommitCmd(),
		gitLogCmd(),
		gitDiffCmd(),
		gitFetchCmd(),
		gitPushCmd(),
		gitPushBranchCmd(),
		gitAbortPipelineCmd(),
		gitResetPipelineCmd(),
		gitBranchCleanupCmd(),
	)
	return cmd
}

func openGitService() (*gitpkg.Service, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("get cwd: %w", err)
	}
	return gitpkg.NewService(cwd)
}

func gitCurrentBranchCmd() *cobra.Command {
	var outputJSON bool

	cmd := &cobra.Command{
		Use:   "current-branch",
		Short: "Output current branch name",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openGitService()
			if err != nil {
				return err
			}
			branch, err := svc.CurrentBranch()
			if err != nil {
				return err
			}
			if outputJSON {
				return printJSON(map[string]string{"branch": branch})
			}
			fmt.Println(branch)
			return nil
		},
	}

	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// gitRepoSlugCmd prints the owner/name of the origin remote. Skills use it as
// the fallback when NIGHTGAUGE_REPO is not in the environment, so every shell
// block can derive its repo without inheriting one from an earlier block
// (#1932).
func gitRepoSlugCmd() *cobra.Command {
	var outputJSON bool

	cmd := &cobra.Command{
		Use:   "repo-slug",
		Short: "Output the origin remote as owner/name",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openGitService()
			if err != nil {
				return err
			}
			slug, err := svc.RemoteRepoSlug()
			if err != nil {
				return err
			}
			if outputJSON {
				return printJSON(map[string]string{"repo": slug})
			}
			fmt.Println(slug)
			return nil
		},
	}

	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func gitBranchCreateCmd() *cobra.Command {
	var (
		outputJSON bool
		owner      string
		repo       string
		issueFlag  int
	)

	cmd := &cobra.Command{
		Use:   "branch-create [name]",
		Short: "Create and checkout a new branch from HEAD",
		Args: func(cmd *cobra.Command, args []string) error {
			issueVal, _ := cmd.Flags().GetInt("issue")
			if issueVal > 0 {
				if len(args) > 0 {
					return fmt.Errorf("--issue cannot be combined with a positional branch name")
				}
				return nil
			}
			return cobra.ExactArgs(1)(cmd, args)
		},
		Example: `  nightgauge git branch-create feat/123-my-feature
  nightgauge git branch-create --issue 123 --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openGitService()
			if err != nil {
				return err
			}

			var (
				branchName      string
				prefetchedIssue *types.Issue
				issueNumber     int
			)

			if issueFlag > 0 {
				if owner == "" || repo == "" {
					remoteSlug, slugErr := svc.RemoteRepoSlug()
					if slugErr != nil {
						return slugErr
					}
					owner, repo = splitRepo("", remoteSlug)
				}

				client, err := clientFromConfig()
				if err != nil {
					return err
				}
				issueSvc := gh.NewIssueService(client)
				fetched, name, err := branchNameForIssue(cmd.Context(), issueSvc, owner, repo, issueFlag)
				if err != nil {
					return err
				}
				branchName = name
				prefetchedIssue = fetched
				issueNumber = issueFlag
			} else {
				branchName = args[0]
				if n, ok := gitpkg.ParseIssueNumberFromBranch(branchName); ok {
					issueNumber = n
				}
			}

			var issueSvc issueFetcher
			issues := func() (issueFetcher, error) {
				if issueSvc == nil {
					client, err := clientFromConfig()
					if err != nil {
						return nil, err
					}
					issueSvc = gh.NewIssueService(client)
				}
				return issueSvc, nil
			}

			var issue *types.Issue
			if issueNumber != 0 {
				if owner == "" || repo == "" {
					remoteSlug, slugErr := svc.RemoteRepoSlug()
					if slugErr != nil {
						return slugErr
					}
					owner, repo = splitRepo("", remoteSlug)
				}

				issue = prefetchedIssue
				if issue == nil {
					fetcher, err := issues()
					if err != nil {
						return err
					}
					issue, err = fetcher.GetIssueWithRelations(cmd.Context(), owner, repo, issueNumber, gh.NoRelations)
					if err != nil {
						return err
					}
				}
			}

			res, err := ensureBranchForIssue(cmd.Context(), svc, issues, owner, repo, issue, branchName)
			if err != nil {
				return err
			}
			if outputJSON {
				return printJSON(branchCreatePayload(res))
			}
			// A re-dispatch may continue on the issue's existing branch
			// under an earlier name (#1901); report the branch actually used.
			fmt.Printf("Created and checked out branch: %s\n", res.Branch)
			return nil
		},
	}

	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	cmd.Flags().StringVar(&owner, "owner", "", "GitHub organization (defaults to origin remote)")
	repoNameFlag(cmd, &repo, "", "Repository (owner/name or name; defaults to origin remote)")
	cmd.Flags().IntVar(&issueFlag, "issue", 0, "Derive prefix and slug from the issue's labels and title (mutually exclusive with positional name)")
	return cmd
}

func gitCheckoutCmd() *cobra.Command {
	var outputJSON bool

	cmd := &cobra.Command{
		Use:   "checkout [branch]",
		Short: "Switch branches",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openGitService()
			if err != nil {
				return err
			}
			if err := svc.Checkout(args[0]); err != nil {
				return err
			}
			if outputJSON {
				return printJSON(map[string]string{"branch": args[0], "result": "checked out"})
			}
			fmt.Printf("Switched to branch: %s\n", args[0])
			return nil
		},
	}

	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func gitStatusGitCmd() *cobra.Command {
	var outputJSON bool

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Working tree status (clean/dirty, staged files)",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openGitService()
			if err != nil {
				return err
			}
			status, err := svc.Status()
			if err != nil {
				return err
			}
			if outputJSON {
				return printJSON(status)
			}
			if status.IsClean {
				fmt.Println("Working tree clean.")
				return nil
			}
			if len(status.StagedFiles) > 0 {
				fmt.Println("Staged:")
				for _, f := range status.StagedFiles {
					fmt.Printf("  %s  %s\n", f.Status, f.Path)
				}
			}
			if len(status.UnstagedFiles) > 0 {
				fmt.Println("Unstaged:")
				for _, f := range status.UnstagedFiles {
					fmt.Printf("  %s  %s\n", f.Status, f.Path)
				}
			}
			if len(status.UntrackedFiles) > 0 {
				fmt.Println("Untracked:")
				for _, f := range status.UntrackedFiles {
					fmt.Printf("  %s\n", f)
				}
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func gitCommitCmd() *cobra.Command {
	var (
		message    string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:     "commit",
		Short:   "Stage all changes and commit",
		Example: `  nightgauge git commit --message "feat: add feature"`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if message == "" {
				return fmt.Errorf("--message is required")
			}
			svc, err := openGitService()
			if err != nil {
				return err
			}
			hash, err := svc.Commit(message)
			if err != nil {
				return err
			}
			if outputJSON {
				return printJSON(map[string]string{"hash": hash, "result": "committed"})
			}
			fmt.Printf("Committed: %s\n", hash[:8])
			return nil
		},
	}

	cmd.Flags().StringVarP(&message, "message", "m", "", "Commit message (required)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func gitLogCmd() *cobra.Command {
	var (
		limit      int
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "log",
		Short: "Recent commit log",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openGitService()
			if err != nil {
				return err
			}
			entries, err := svc.Log(limit)
			if err != nil {
				return err
			}
			if outputJSON {
				return printJSON(entries)
			}
			for _, e := range entries {
				fmt.Printf("%s %s (%s, %s)\n", e.Hash, e.Message, e.Author, e.Date)
			}
			return nil
		},
	}

	cmd.Flags().IntVar(&limit, "limit", 10, "Number of commits to show")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func gitDiffCmd() *cobra.Command {
	var outputJSON bool

	cmd := &cobra.Command{
		Use:   "diff",
		Short: "Show unstaged changes",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openGitService()
			if err != nil {
				return err
			}
			diff, err := svc.Diff()
			if err != nil {
				return err
			}
			if outputJSON {
				return printJSON(map[string]string{"diff": diff})
			}
			fmt.Println(diff)
			return nil
		},
	}

	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func gitFetchCmd() *cobra.Command {
	var (
		prune      bool
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "fetch",
		Short: "Fetch from remote",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openGitService()
			if err != nil {
				return err
			}
			if err := svc.Fetch(prune); err != nil {
				return err
			}
			if outputJSON {
				return printJSON(map[string]string{"result": "fetched"})
			}
			fmt.Println("Fetched from origin.")
			return nil
		},
	}

	cmd.Flags().BoolVar(&prune, "prune", false, "Prune remote-tracking branches")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func gitPushCmd() *cobra.Command {
	var outputJSON bool

	cmd := &cobra.Command{
		Use:   "push",
		Short: "Push current branch to origin",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openGitService()
			if err != nil {
				return err
			}
			if err := svc.Push(); err != nil {
				return err
			}
			if outputJSON {
				return printJSON(map[string]string{"result": "pushed"})
			}
			fmt.Println("Pushed to origin.")
			return nil
		},
	}

	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func gitAbortPipelineCmd() *cobra.Command {
	var outputJSON bool

	cmd := &cobra.Command{
		Use:     "abort-pipeline [branch]",
		Short:   "Clean up pipeline branch (checkout main, delete feature branch)",
		Args:    cobra.ExactArgs(1),
		Example: `  nightgauge git abort-pipeline feat/123-my-feature`,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openGitService()
			if err != nil {
				return err
			}
			if err := svc.AbortPipeline(args[0]); err != nil {
				return err
			}
			if outputJSON {
				return printJSON(map[string]string{"branch": args[0], "result": "aborted"})
			}
			fmt.Printf("Aborted pipeline: deleted branch %s, switched to main\n", args[0])
			return nil
		},
	}

	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func gitResetPipelineCmd() *cobra.Command {
	var outputJSON bool

	cmd := &cobra.Command{
		Use:   "reset-pipeline",
		Short: "Reset working tree to clean state (hard reset + clean)",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openGitService()
			if err != nil {
				return err
			}
			if err := svc.ResetPipeline(); err != nil {
				return err
			}
			if outputJSON {
				return printJSON(map[string]string{"result": "reset"})
			}
			fmt.Println("Pipeline reset: working tree clean.")
			return nil
		},
	}

	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func gitBranchCleanupCmd() *cobra.Command {
	var outputJSON bool
	var dryRun bool
	var owner string
	var repo string

	cmd := &cobra.Command{
		Use:   "branch-cleanup",
		Short: "Delete local and remote pipeline branches whose content is proven merged",
		Long: `Scans local and remote-only issue-numbered pipeline branches
(feat/, fix/, docs/, chore/, refactor/, test/, epic/) and deletes a branch,
locally and on origin, only when its content is proven merged into the
default branch — the same proof as scripts/branch-merged-check.sh: the tip
is an ancestor of the default branch, the branch's own files are identical
there, or a merged PR's head is (or has as a parent) the branch tip.
Issue state never authorizes a deletion. Branches that fail the proof, are
checked out in a worktree, back an open PR, or are epic branches of an open
issue are kept and reported with the reason. Protected branches (main,
master) and the current branch are never deleted. Operator prefixes such as
wip/ are never candidates.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openGitService()
			if err != nil {
				return err
			}

			client, err := clientFromConfig()
			if err != nil {
				return fmt.Errorf("create GitHub client: %w", err)
			}
			issueSvc := gh.NewIssueService(client)
			prSvc := gh.NewPRService(client)
			o, r := splitRepo(owner, repo)
			ctx := context.Background()

			// Refresh tracking refs so an origin-only branch is judged at its
			// live tip; the proof itself re-checks with ls-remote.
			_ = svc.Fetch(false)

			defaultBranch, err := svc.DefaultBranch()
			if err != nil {
				return err
			}

			// Repo-wide, deliberately (#541c). Occupancy is still re-checked at
			// the point of deletion by gitpkg.BranchCleanupPinned.
			branches, err := svc.ListLocalBranches()
			if err != nil {
				return fmt.Errorf("list local branches: %w", err)
			}
			remoteBranches, err := svc.ListRemoteBranches()
			if err != nil {
				return fmt.Errorf("list remote branches: %w", err)
			}
			localSet := make(map[string]bool)
			for _, b := range branches {
				localSet[b] = true
			}
			for _, b := range remoteBranches {
				if !localSet[b] {
					branches = append(branches, b)
				}
			}
			currentBranch, _ := svc.CurrentBranch()

			// Open PRs mark a branch in use as head OR base. Without that list
			// the proof cannot rule out closing or breaking a PR, so a failure
			// aborts instead of degrading.
			openPRs, err := prSvc.ListPRs(ctx, o, r, "OPEN", "")
			if err != nil {
				return fmt.Errorf("list open PRs: %w", err)
			}
			in := gitpkg.MergedProofInputs{
				Base:        "origin/" + defaultBranch,
				OpenPRHeads: map[string]int{},
				OpenPRBases: map[string]int{},
				EpicIssueState: func(n int) (string, error) {
					issue, err := issueSvc.GetIssueWithRelations(ctx, o, r, n, gh.NoRelations)
					if err != nil {
						return "", err
					}
					return issue.State, nil
				},
				MergedPR: gh.NewMergedPRLookup(ctx, prSvc, o, r),
			}
			for _, pr := range openPRs {
				in.OpenPRHeads[pr.HeadRef] = pr.Number
				in.OpenPRBases[pr.BaseRef] = pr.Number
			}

			results := runBranchCleanup(svc, branches, currentBranch, defaultBranch, in, dryRun)
			deleted := 0
			for _, res := range results {
				if res.Action == "deleted" {
					deleted++
				}
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"deleted":  deleted,
					"total":    len(results),
					"dryRun":   dryRun,
					"branches": results,
				})
			}
			for _, res := range results {
				switch res.Action {
				case "error":
					fmt.Printf("  error: %s — %s\n", res.Branch, res.Error)
				case "deleted":
					fmt.Printf("  deleted: %s (%s)\n", res.Branch, res.Reason)
				case "would_delete":
					fmt.Printf("  would delete: %s (%s)\n", res.Branch, res.Reason)
				default:
					fmt.Printf("  kept: %s (%s)\n", res.Branch, res.Reason)
				}
			}
			if deleted == 0 && !dryRun {
				fmt.Println("No merged branches found.")
			} else if !dryRun {
				fmt.Printf("Cleaned up %d merged branch(es).\n", deleted)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Show what would be deleted without deleting")
	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	return cmd
}

// branchCleanupResult is one branch's outcome in `git branch-cleanup`.
type branchCleanupResult struct {
	Branch      string `json:"branch"`
	IssueNumber int    `json:"issueNumber"`
	// Verdict is the merged-content proof: SAFE-DELETE, KEEP or UNKNOWN.
	Verdict string `json:"verdict"`
	// Action is "deleted", "would_delete", "kept" or "error".
	Action string `json:"action"`
	// Reason explains the verdict, or why a SAFE-DELETE was still kept.
	Reason     string `json:"reason"`
	RemoteOnly bool   `json:"remoteOnly,omitempty"`
	Error      string `json:"error,omitempty"`
}

// runBranchCleanup judges every candidate with gitpkg.ProveBranchMerged and
// deletes only SAFE-DELETE verdicts (#2259). Issue state is not consulted:
// a closed issue can leave unmerged work on its branch, and a merged branch
// can belong to an open issue.
func runBranchCleanup(svc *gitpkg.Service, branches []string, currentBranch, defaultBranch string,
	in gitpkg.MergedProofInputs, dryRun bool) []branchCleanupResult {
	var results []branchCleanupResult
	for _, branch := range branches {
		if branch == "main" || branch == "master" || branch == defaultBranch || branch == currentBranch {
			continue
		}
		if !gitpkg.IsCleanupCandidate(branch) {
			continue // not a pipeline issue-numbered branch
		}
		issueNum, ok := gitpkg.ParseIssueNumberFromBranch(branch)
		if !ok || issueNum == 0 {
			continue
		}

		proof := svc.ProveBranchMerged(branch, in)
		res := branchCleanupResult{
			Branch: branch, IssueNumber: issueNum, Verdict: string(proof.Verdict),
			Reason: proof.Reason, RemoteOnly: proof.RemoteOnly,
		}
		switch {
		case proof.Verdict != gitpkg.VerdictSafeDelete:
			res.Action = "kept"
		case dryRun:
			res.Action = "would_delete"
		default:
			action, reason, err := cleanupMergedBranch(svc, branch, proof)
			res.Action = action
			if reason != "" {
				res.Reason = reason
			}
			if err != nil {
				res.Error = err.Error()
			}
		}
		results = append(results, res)
	}
	return results
}

// cleanupMergedBranch deletes branch's local and remote refs by calling
// gitpkg.BranchCleanupPinned (pinned to the judged SHAs, #2259), and maps its outcomes onto the sweep's
// action vocabulary. It sequences nothing itself, and that is the point (#541
// AC5).
//
// It used to be a second, private implementation of "what a sweep may delete,
// and in what order", living beside the one in internal/git. The two drifted,
// in exactly the direction #541 was filed for. BranchCleanup was fixed to gate
// the remote delete on the local delete having ACTUALLY succeeded; this copy
// kept the original order — delete origin's ref first, then ask git to drop the
// local one — and relied on an occupancy pre-check to keep that order safe.
//
// The pre-check cannot carry that weight, and not only under a race.
// `git worktree list --porcelain` reports `detached` for a worktree that is
// mid-rebase, so execution.BranchHeldByWorktree answered "not held" for a
// branch `git branch -D` then refused with "used by worktree at …" — an
// interrupted rebase, a state a run leaves behind whenever it stops on a
// conflict. By then origin's ref was gone, and the refusal was mapped to
// "skipped" with a nil error: a live run lost the branch its PR is opened from
// and the branch a re-run's ResetLocalBranchToRemote fetches to recover state,
// while the sweep reported it had touched nothing.
//
// So the fix is to delete the duplicate rather than teach it the ordering rule
// a third time. Everything this function used to do by hand is a documented
// part of BranchCleanup's contract: protected-name refusal, validateRefArg,
// occupancy classified as *BranchHeldByWorktreeError with BOTH refs intact,
// the local-gated remote half, the #593 "already absent is success" re-read
// through `git ls-remote`, and the best-effort prune. One definition, at the
// point of deletion, where a worktree that appears after any candidate list
// was built still cannot get past it.
//
// action is one of "deleted", "kept" (reason is set, err is nil), or
// "error" (reason is empty, err carries the detail).
func cleanupMergedBranch(svc *gitpkg.Service, branch string, proof gitpkg.MergedProof) (action, reason string, err error) {
	cleanupErr := svc.BranchCleanupPinned(branch, proof.LocalTip, proof.OriginTip)
	if cleanupErr == nil {
		return "deleted", "", nil
	}

	// A push or commit landed after the proof: the judged content is no longer
	// the whole branch, so keep it (#2259).
	var moved *gitpkg.BranchMovedError
	if errors.As(cleanupErr, &moved) {
		return "kept", moved.Error(), nil
	}

	// Occupancy is not a failure: the branch is in active use, not stale, so
	// the sweep reports it and comes back later.
	var held *gitpkg.BranchHeldByWorktreeError
	if errors.As(cleanupErr, &held) {
		if held.Worktree != "" {
			return "kept", fmt.Sprintf("held by worktree %s", held.Worktree), nil
		}
		// git refused but the worktree listing could not name the holder —
		// the mid-rebase `detached` case above.
		return "kept", "held by a worktree", nil
	}

	return "error", "", cleanupErr
}

// --- label command ---

func labelCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "label",
		Short: "Repository label operations (list, create, ensure, rename, delete)",
	}
	cmd.AddCommand(
		labelListCmd(),
		labelCreateCmd(),
		labelEnsureCmd(),
		labelRenameCmd(),
		labelDeleteCmd(),
	)
	return cmd
}

func labelListCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List all labels for a repository",
		Example: `  nightgauge label list --owner nightgauge --repo nightgauge
  nightgauge label list --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewLabelService(client, ownerPart, repoPart)
			labels, err := svc.List(cmd.Context())
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(labels)
			}

			if len(labels) == 0 {
				fmt.Println("No labels found.")
				return nil
			}
			for _, l := range labels {
				fmt.Printf("#%s  %-30s  %s\n", l.Color, l.Name, l.Description)
			}
			fmt.Printf("\nTotal: %d labels\n", len(labels))
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization or user")
	requiredRepoNameFlag(cmd, &repo, "Repository name (owner/name or name)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func labelCreateCmd() *cobra.Command {
	var (
		owner       string
		repo        string
		name        string
		description string
		color       string
		outputJSON  bool
	)

	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a label in a repository (idempotent)",
		Example: `  nightgauge label create --name "priority:critical" --color ff0000
  nightgauge label create --name "type:bug" --description "Bug report" --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if name == "" {
				return fmt.Errorf("--name is required")
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewLabelService(client, ownerPart, repoPart)
			label, err := svc.Create(cmd.Context(), name, description, color)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(label)
			}

			fmt.Printf("Label: %s (color: #%s)\n", label.Name, label.Color)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization or user")
	requiredRepoNameFlag(cmd, &repo, "Repository name (owner/name or name)")
	cmd.Flags().StringVar(&name, "name", "", "Label name (required)")
	cmd.Flags().StringVar(&description, "description", "", "Label description")
	cmd.Flags().StringVar(&color, "color", "", "Hex color without # (default: cccccc)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// requiredLabelHelp renders the required-label registry for --help. Derived
// rather than restated: a hand-written list in help text goes stale the first
// time the registry grows, and the operator reading it has no way to tell.
func requiredLabelHelp() string {
	var b strings.Builder
	width := 0
	for _, l := range gh.RequiredLabels {
		if len(l.Name) > width {
			width = len(l.Name)
		}
	}
	for _, l := range gh.RequiredLabels {
		fmt.Fprintf(&b, "  %-*s  %s\n", width, l.Name, l.Description)
	}
	return b.String()
}

func labelEnsureCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "ensure",
		Short: "Create the labels the pipeline itself requires (idempotent)",
		Long: `Create any of the pipeline's required labels that the repository is missing.

These are the labels the Go layer READS to make control-flow decisions, not the
wider taxonomy the repo-init skill provisions for humans:

` + requiredLabelHelp() + `
A repository missing pipeline:refined does not degrade gracefully. MarkRefined
hard-errors without it, and the refinement candidate query excludes issues that
CARRY the label — so a label absent from the repo makes the exclusion inert and
every open issue stays a permanent candidate, its body rewritten on every cycle
(#993).

Idempotent: labels that already exist are left untouched and no mutation is
issued for them, so this is safe to re-run and safe to call from provisioning
scripts.`,
		Example: `  nightgauge label ensure --owner nightgauge --repo nightgauge
  nightgauge label ensure --owner nightgauge --repo nightgauge --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewLabelService(client, ownerPart, repoPart)
			created, err := gh.EnsureRequiredLabels(cmd.Context(), svc)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]any{
					"owner":    ownerPart,
					"repo":     repoPart,
					"required": gh.RequiredLabelNames(),
					"created":  created,
				})
			}

			if len(created) == 0 {
				fmt.Printf("%s/%s: all %d required labels already present.\n",
					ownerPart, repoPart, len(gh.RequiredLabelNames()))
				return nil
			}
			fmt.Printf("%s/%s: created %d label(s): %s\n",
				ownerPart, repoPart, len(created), strings.Join(created, ", "))
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization or user")
	requiredRepoNameFlag(cmd, &repo, "Repository name (owner/name or name)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func labelRenameCmd() *cobra.Command {
	var (
		owner       string
		repo        string
		name        string
		newName     string
		description string
		color       string
		outputJSON  bool
	)

	cmd := &cobra.Command{
		Use:   "rename",
		Short: "Rename a label, preserving its issue associations (idempotent)",
		Long: `Rename a label in place via GitHub's updateLabel mutation.

The label keeps its node ID, so every issue and pull request that carries it
stays labelled. This is the only non-destructive way to change a label's name:
delete-then-create yields a same-named label with a NEW node ID and silently
strips the label from every issue it was on.

Idempotent — re-running a rename that already applied succeeds without
mutating, so a partially-applied batch is safe to repeat. --color and
--description are optional and leave the current values untouched when
omitted.`,
		Example: `  nightgauge label rename --name "area:vscode" --new-name "component:vscode"
  nightgauge label rename --name "area:ci" --new-name "component:ci" --color cfd3d7 --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if name == "" {
				return fmt.Errorf("--name is required")
			}
			if newName == "" {
				return fmt.Errorf("--new-name is required")
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewLabelService(client, ownerPart, repoPart)
			label, err := svc.Rename(cmd.Context(), name, newName, description, color)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(label)
			}

			fmt.Printf("Label: %s -> %s (color: #%s)\n", name, label.Name, label.Color)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization or user")
	requiredRepoNameFlag(cmd, &repo, "Repository name (owner/name or name)")
	cmd.Flags().StringVar(&name, "name", "", "Current label name (required)")
	cmd.Flags().StringVar(&newName, "new-name", "", "New label name (required)")
	cmd.Flags().StringVar(&description, "description", "", "New description (unchanged when omitted)")
	cmd.Flags().StringVar(&color, "color", "", "New hex color without # (unchanged when omitted)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func labelDeleteCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		labelID    string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "delete",
		Short: "Delete a label by node ID",
		Example: `  nightgauge label delete --label-id MDU6TGFiZWwxMjM=
  nightgauge label delete --label-id MDU6TGFiZWwxMjM= --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if labelID == "" {
				return fmt.Errorf("--label-id is required")
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			ownerPart, repoPart := splitRepo(owner, repo)
			svc := gh.NewLabelService(client, ownerPart, repoPart)
			if err := svc.Delete(cmd.Context(), labelID); err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{"deleted": labelID, "status": "ok"})
			}

			fmt.Printf("Deleted label: %s\n", labelID)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization or user")
	requiredRepoNameFlag(cmd, &repo, "Repository name (owner/name or name)")
	cmd.Flags().StringVar(&labelID, "label-id", "", "Label node ID (required)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// --- project view commands ---

func projectViewListCmd() *cobra.Command {
	var (
		owner         string
		projectNumber int
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "view-list",
		Short: "List all views for a project board",
		Example: `  nightgauge project view-list --project 1
  nightgauge project view-list --project 1 --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if projectNumber == 0 {
				return fmt.Errorf("--project is required")
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			svc := gh.NewViewService(client, owner, projectNumber, getOwnerType(cmd))
			views, err := svc.List(cmd.Context())
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(views)
			}

			if len(views) == 0 {
				fmt.Println("No views found.")
				return nil
			}
			for _, v := range views {
				fmt.Printf("%-8s  %-30s  %s\n", v.Layout, v.Name, v.ID)
			}
			fmt.Printf("\nTotal: %d views\n", len(views))
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization or user")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number (required)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func projectViewCreateCmd() *cobra.Command {
	var (
		owner         string
		projectNumber int
		name          string
		layout        string
		filter        string
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "view-create",
		Short: "Create a project board view (idempotent)",
		Example: `  nightgauge project view-create --name "Ready Items" --layout board --filter "status:Ready" --project 1
  nightgauge project view-create --name "Backlog" --layout table --project 1 --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if name == "" {
				return fmt.Errorf("--name is required")
			}
			if layout == "" {
				return fmt.Errorf("--layout is required (board, table, or roadmap)")
			}
			if projectNumber == 0 {
				return fmt.Errorf("--project is required")
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			svc := gh.NewViewService(client, owner, projectNumber, getOwnerType(cmd))

			var filterPtr *string
			if filter != "" {
				filterPtr = &filter
			}

			view, err := svc.Create(cmd.Context(), name, layout, filterPtr)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(map[string]interface{}{
					"id":     view.ID,
					"name":   view.Name,
					"layout": view.Layout,
					"status": "created",
				})
			}

			fmt.Printf("View: %s (layout: %s, id: %s)\n", view.Name, view.Layout, view.ID)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization or user")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number (required)")
	cmd.Flags().StringVar(&name, "name", "", "View name (required)")
	cmd.Flags().StringVar(&layout, "layout", "", "View layout: board, table, or roadmap (required)")
	cmd.Flags().StringVar(&filter, "filter", "", "Server-side filter string (e.g., status:Ready)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func projectResolveCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:   "resolve --number N | --repo owner/name",
		Short: "Resolve a project by number or by repo, trying org then user ownership",
		Long: `Resolve a GitHub project either by number, or by the repository that owns it.

--number resolves a project by number against both org and user ownership.
Org is tried first (preferred — personal projects cannot be linked to org repos).
Falls back to user ownership when the org lookup finds no matching project.

--repo resolves the project *number* mapped to that repository via the same
authoritative lookup used by "nightgauge project add" and "nightgauge doctor"
(autonomous.repositories.<repo>.project_number, falling back to the local
default-repo project when --repo names the local repo), then feeds that
number through the same ownership resolution as --number — so the output
shape is identical for both modes.

--number and --repo are mutually exclusive.

Outputs: number, owner, owner_type, id, title, url`,
		Example: `  nightgauge project resolve --number 5
  nightgauge project resolve --number 5 --owner myorg --json
  nightgauge project resolve --repo nightgauge/nightgauge --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			numberFlag := cmd.Flags().Lookup("number")
			repoFlag := cmd.Flags().Lookup("repo")
			numberChanged := numberFlag != nil && numberFlag.Changed
			repoChanged := repoFlag != nil && repoFlag.Changed

			if numberChanged && repoChanged {
				return fmt.Errorf("--number and --repo are mutually exclusive")
			}
			if !numberChanged && !repoChanged {
				return fmt.Errorf("either --number or --repo is required")
			}

			var projectNumber int
			if numberChanged {
				n, err := strconv.Atoi(numberFlag.Value.String())
				if err != nil || n <= 0 {
					return fmt.Errorf("--number must be a positive integer")
				}
				projectNumber = n
			} else {
				ownerPart, repoPart := splitRepo(owner, repo)
				workdir, wdErr := os.Getwd()
				if wdErr != nil {
					return wdErr
				}
				cfg, cfgErr := config.Load(workdir)
				if cfgErr != nil || cfg == nil {
					return fmt.Errorf("no config loaded for --repo resolution: %w", cfgErr)
				}
				n, err := config.ResolveRepoProjectNumber(cfg, config.RepoProjectQuery{
					Owner:    ownerPart,
					Repo:     repoPart,
					StartDir: workdir,
				})
				if err != nil {
					return err
				}
				projectNumber = n
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}

			result, err := gh.ResolveProject(cmd.Context(), client, owner, projectNumber)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(result)
			}

			fmt.Printf("Project #%d: %s\n", result.Number, result.Title)
			fmt.Printf("  owner:      %s\n", result.Owner)
			fmt.Printf("  owner_type: %s\n", result.OwnerType)
			fmt.Printf("  id:         %s\n", result.ID)
			fmt.Printf("  url:        %s\n", result.URL)
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization or user login")
	cmd.Flags().Int("number", 0, "Project board number")
	cmd.Flags().StringVar(&repo, "repo", "", "Repository (owner/name or name) to resolve the project board for")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// --- helpers ---

func splitRepo(owner, repo string) (string, string) {
	if strings.Contains(repo, "/") {
		parts := strings.SplitN(repo, "/", 2)
		return parts[0], parts[1]
	}
	return owner, repo
}

// resolveProjectNumber decides which project board number to write to.
// Precedence: explicit --project always wins. Otherwise the board must be one
// some config DECLARED for the target repo — its own .nightgauge/config.yaml or
// an autonomous.repositories.<repo>.project_number mapping. A target nothing
// declares fails loudly rather than silently falling back to the local board
// (#262, #3232). Same-repo (or no --repo) behavior is unchanged:
// cfg.ProjectNumber via existing PersistentPreRunE backfill.
//
// startDir lets the resolver find a named sibling's own config through the
// workspace manifest; pass "" when the caller has no working directory.
func resolveProjectNumber(cfg *config.Config, explicitProject bool, projectNumber int, ownerPart, repoPart, startDir string) (int, error) {
	if explicitProject {
		return projectNumber, nil
	}
	if cfg == nil {
		return projectNumber, nil
	}
	return config.ResolveRepoProjectNumber(cfg, config.RepoProjectQuery{
		Owner:       ownerPart,
		Repo:        repoPart,
		SharedBoard: projectNumber,
		StartDir:    startDir,
	})
}

// hookExcludeLabels resolves autonomous.exclude_labels for the post-merge hook.
// A config that failed to load leaves cfg nil and resolves to the defaults.
func hookExcludeLabels(cfg *config.Config) []string {
	if cfg == nil {
		return config.DefaultExcludeLabels
	}
	return cfg.Autonomous.ResolvedExcludeLabels()
}

// hookBoardProject picks the board `hook post-merge` syncs. An explicit
// --project wins; otherwise the board comes from resolveProjectNumber. The hook
// is non-blocking, so a failure keeps projectNumber and skips the sync, but it
// warns on w: the stage sync no longer writes Done over the hook, so a skipped
// sync leaves a partial delivery in its old column with nothing else to say why
// (#2706).
func hookBoardProject(w io.Writer, explicitProject bool, projectNumber int, cfg *config.Config, cfgErr error, ownerPart, repoPart, workdir string) int {
	if explicitProject {
		return projectNumber
	}
	if cfgErr != nil {
		fmt.Fprintf(w, "Warning: post-merge board sync skipped: load config: %v\n", cfgErr)
		return projectNumber
	}
	resolved, err := resolveProjectNumber(cfg, false, projectNumber, ownerPart, repoPart, workdir)
	if err != nil {
		fmt.Fprintf(w, "Warning: post-merge board sync skipped: %v\n", err)
		return projectNumber
	}
	return resolved
}

func printJSON(v interface{}) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(data))
	return nil
}

// isValidDate reports whether s is a valid ISO 8601 date (YYYY-MM-DD).
func isValidDate(s string) bool {
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

// --- adapter command ---

func adapterCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "adapter",
		Short: "Manage AI adapter integrations",
	}
	cmd.AddCommand(adapterListCmd(), adapterTestCmd())
	return cmd
}

func adapterListCmd() *cobra.Command {
	var outputJSON bool

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List available adapters and their status",
		Example: `  nightgauge adapter list
  nightgauge adapter list --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			registry := adapters.NewRegistry()
			infos := registry.List()

			if outputJSON {
				return printJSON(infos)
			}

			// Human-readable table
			fmt.Printf("%-18s %-18s %-8s %s\n", "NAME", "DISPLAY", "BINARY", "STATUS")
			fmt.Printf("%-18s %-18s %-8s %s\n", "----", "-------", "------", "------")
			for _, info := range infos {
				status := "not found"
				if info.Available {
					status = "available"
				}
				fmt.Printf("%-18s %-18s %-8s %s\n", info.Name, info.DisplayName, info.Binary, status)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func adapterTestCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "test <name>",
		Short: "Verify an adapter binary exists and responds",
		Args:  cobra.ExactArgs(1),
		Example: `  nightgauge adapter test claude-headless
  nightgauge adapter test codex`,
		RunE: func(cmd *cobra.Command, args []string) error {
			registry := adapters.NewRegistry()
			name := args[0]

			if err := registry.TestAdapter(name); err != nil {
				return fmt.Errorf("adapter %s: %w", name, err)
			}

			fmt.Printf("Adapter %s: OK\n", name)
			return nil
		},
	}

	return cmd
}

// --- audit command ---

func auditCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Audit epic lifecycle and board status health",
	}
	cmd.AddCommand(auditLifecycleCmd())
	cmd.AddCommand(auditApiAlignmentCmd())
	cmd.AddCommand(auditSynthesizeCmd())
	cmd.AddCommand(auditTrendCmd())
	cmd.AddCommand(auditCreateIssuesCmd())
	return cmd
}

func auditSynthesizeCmd() *cobra.Command {
	var (
		inputDir   string
		outputDir  string
		configFile string
		outputJSON bool
		ciMode     bool
		threshold  float64
	)

	cmd := &cobra.Command{
		Use:     "synthesize",
		Short:   "Merge dimension JSON files into a unified product audit report",
		Example: "  nightgauge audit synthesize --input-dir .nightgauge/audit --output-dir .nightgauge/audit --json",
		RunE: func(cmd *cobra.Command, args []string) error {
			// configWeights can be extended in the future via config.yaml parsing.
			// For now, dimension files carry their own weights.
			configWeights := map[string]float64{}
			_ = configFile // reserved for future config-driven weight overrides

			dimensions, warnings, err := apipkg.LoadDimensionFiles(inputDir)
			if err != nil {
				return fmt.Errorf("load dimension files: %w", err)
			}

			report, err := apipkg.SynthesizeReport(dimensions, configWeights)
			if err != nil {
				return fmt.Errorf("synthesize report: %w", err)
			}

			markdownReport := apipkg.GenerateMarkdownReport(report, warnings)

			jsonPath, mdPath, err := apipkg.WriteSynthesisOutputs(report, markdownReport, outputDir)
			if err != nil {
				return fmt.Errorf("write outputs: %w", err)
			}

			if ciMode {
				ciCfg := apipkg.CIConfig{Enabled: true, Threshold: threshold}
				ciResult := apipkg.BuildCIResult(report, ciCfg)
				fmt.Print(apipkg.FormatCIOutput(ciResult))
				if outputJSON {
					if err := printJSON(ciResult); err != nil {
						return err
					}
				}
				os.Exit(ciResult.ExitCode)
				return nil
			}

			if outputJSON {
				return printJSON(report)
			}

			fmt.Printf("Synthesis complete\n")
			fmt.Printf("  Overall score: %.1f\n", report.OverallScore)
			fmt.Printf("  Total findings: %d\n", report.TotalFindings)
			fmt.Printf("  JSON: %s\n", jsonPath)
			fmt.Printf("  Markdown: %s\n", mdPath)
			for _, w := range warnings {
				fmt.Printf("  WARNING: %s\n", w)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&inputDir, "input-dir", ".nightgauge/audit", "Directory containing dimension-*.json files")
	cmd.Flags().StringVar(&outputDir, "output-dir", ".nightgauge/audit", "Directory to write report outputs")
	cmd.Flags().StringVar(&configFile, "config", ".nightgauge/config.yaml", "Config file path")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&ciMode, "ci", false, "CI mode: print summary and exit with code based on threshold")
	cmd.Flags().Float64Var(&threshold, "threshold", 75.0, "Minimum acceptable score for CI pass (used with --ci)")
	return cmd
}

func auditTrendCmd() *cobra.Command {
	var (
		currentFile  string
		previousFile string
		outputDir    string
		outputJSON   bool
	)

	cmd := &cobra.Command{
		Use:     "trend",
		Short:   "Compare current audit against previous to detect trends",
		Example: "  nightgauge audit trend --current .nightgauge/audit/product-audit-2026-03-23.json",
		RunE: func(cmd *cobra.Command, args []string) error {
			// Load current report
			currentData, err := os.ReadFile(currentFile)
			if err != nil {
				return fmt.Errorf("read current report %q: %w", currentFile, err)
			}
			var current apipkg.SynthesisReport
			if err := json.Unmarshal(currentData, &current); err != nil {
				return fmt.Errorf("parse current report: %w", err)
			}

			// Load previous report (optional)
			var previous *apipkg.SynthesisReport
			if previousFile != "" {
				prevData, err := os.ReadFile(previousFile)
				if err != nil {
					fmt.Fprintf(os.Stderr, "WARNING: could not read previous report %q: %v\n", previousFile, err)
				} else {
					var prev apipkg.SynthesisReport
					if err := json.Unmarshal(prevData, &prev); err != nil {
						fmt.Fprintf(os.Stderr, "WARNING: could not parse previous report: %v\n", err)
					} else {
						previous = &prev
					}
				}
			} else {
				// Auto-detect: look for most recent file in history dir
				historyDir := filepath.Join(filepath.Dir(currentFile), "history")
				if entries, err := os.ReadDir(historyDir); err == nil {
					var histFiles []string
					for _, e := range entries {
						if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
							histFiles = append(histFiles, filepath.Join(historyDir, e.Name()))
						}
					}
					if len(histFiles) > 0 {
						// Sort: last entry is most recent
						prevData, err := os.ReadFile(histFiles[len(histFiles)-1])
						if err == nil {
							var prev apipkg.SynthesisReport
							if json.Unmarshal(prevData, &prev) == nil {
								previous = &prev
							}
						}
					}
				}
			}

			trend, err := apipkg.CompareTwoAudits(&current, previous, 2.0)
			if err != nil {
				return fmt.Errorf("compare audits: %w", err)
			}

			// Write trend output
			if outputDir != "" {
				trendData, err := json.MarshalIndent(trend, "", "  ")
				if err != nil {
					return fmt.Errorf("marshal trend: %w", err)
				}
				// Derive date from current file name or timestamp
				date := strings.TrimPrefix(filepath.Base(currentFile), "product-audit-")
				date = strings.TrimSuffix(date, ".json")
				trendPath := filepath.Join(outputDir, fmt.Sprintf("product-audit-%s-trend.json", date))
				if err := os.WriteFile(trendPath, trendData, 0644); err != nil {
					return fmt.Errorf("write trend file: %w", err)
				}
				fmt.Printf("Trend report: %s\n", trendPath)
			}

			if outputJSON {
				return printJSON(trend)
			}

			fmt.Printf("Trend Analysis\n")
			fmt.Printf("  Overall score: %.1f → %.1f (delta: %+.1f)\n", trend.PreviousScore, trend.CurrentScore, trend.ScoreDelta)
			fmt.Printf("  Trend: %s\n", trend.Trend)
			fmt.Printf("  New findings: %d\n", trend.NewFindings)
			fmt.Printf("  Resolved findings: %d\n", trend.ResolvedFindings)
			fmt.Printf("  Persistent findings: %d\n", trend.PersistentFindings)
			return nil
		},
	}

	cmd.Flags().StringVar(&currentFile, "current", "", "Path to current synthesis report JSON (required)")
	cmd.Flags().StringVar(&previousFile, "previous", "", "Path to previous synthesis report JSON (auto-detected from history/ if omitted)")
	cmd.Flags().StringVar(&outputDir, "output-dir", ".nightgauge/audit", "Directory to write trend output")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	_ = cmd.MarkFlagRequired("current") // cobra MarkFlagRequired never errors for known flags
	return cmd
}

func auditCreateIssuesCmd() *cobra.Command {
	var (
		inputFile     string
		configFile    string
		owner         string
		repo          string
		projectNumber int
		dryRun        bool
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:     "create-issues",
		Short:   "Create GitHub epics and sub-issues from a synthesis report",
		Example: "  nightgauge audit create-issues --input-file .nightgauge/audit/product-audit-2026-03-23.json --dry-run",
		RunE: func(cmd *cobra.Command, args []string) error {
			data, err := os.ReadFile(inputFile)
			if err != nil {
				return fmt.Errorf("read report %q: %w", inputFile, err)
			}
			var report apipkg.SynthesisReport
			if err := json.Unmarshal(data, &report); err != nil {
				return fmt.Errorf("parse report: %w", err)
			}

			cfg := apipkg.IssueCreatorConfig{
				Owner:         owner,
				Repo:          repo,
				ProjectNumber: projectNumber,
				EpicLabel:     "type:epic",
				SeverityToPriority: map[string]string{
					"critical": "priority:critical",
					"high":     "priority:high",
					"medium":   "priority:medium",
					"low":      "priority:low",
				},
				DryRun: dryRun,
			}

			if dryRun {
				fmt.Println("DRY RUN — no GitHub changes will be made")
				result, err := apipkg.RunIssueCreation(cmd.Context(), &report, cfg, nil)
				if err != nil {
					return err
				}
				if outputJSON {
					return printJSON(result)
				}
				fmt.Printf("Would create %d epics and %d issues\n", result.EpicsCreated, result.IssuesCreated)
				return nil
			}

			ghClient, err := clientFromConfig()
			if err != nil {
				return err
			}

			creator := &githubIssueCreatorAdapter{
				issueService:   gh.NewIssueService(ghClient),
				projectService: gh.NewProjectService(ghClient, owner, projectNumber),
				client:         ghClient,
			}

			result, err := apipkg.RunIssueCreation(cmd.Context(), &report, cfg, creator)
			if err != nil {
				return err
			}

			if outputJSON {
				return printJSON(result)
			}

			fmt.Printf("Issue creation complete\n")
			fmt.Printf("  Epics created: %d\n", result.EpicsCreated)
			fmt.Printf("  Issues created: %d\n", result.IssuesCreated)
			fmt.Printf("  Issues skipped (duplicates): %d\n", result.IssuesSkipped)
			fmt.Printf("  BlockedBy relationships added: %d\n", result.BlockedByAdded)
			for _, e := range result.Errors {
				fmt.Fprintf(os.Stderr, "  ERROR: %s\n", e)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&inputFile, "input-file", "", "Path to synthesis report JSON (required)")
	cmd.Flags().StringVar(&configFile, "config", ".nightgauge/config.yaml", "Config file path")
	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Default repository for issue creation")
	cmd.Flags().IntVar(&projectNumber, "project", 5, "Project board number")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Show what would be created without making changes")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output result as JSON")
	_ = cmd.MarkFlagRequired("input-file") // cobra MarkFlagRequired never errors for known flags
	return cmd
}

// githubIssueCreatorAdapter adapts the GitHub services to the IssueCreator interface.
type githubIssueCreatorAdapter struct {
	issueService   *gh.IssueService
	projectService *gh.ProjectService
	client         *gh.Client
}

func (a *githubIssueCreatorAdapter) GetRepositoryID(ctx context.Context, owner, repo string) (string, error) {
	return a.client.GetRepositoryID(ctx, owner, repo)
}

func (a *githubIssueCreatorAdapter) CreateIssueWithID(ctx context.Context, owner, repo, title, body string, labels []string) (string, int, error) {
	repoID, err := a.client.GetRepositoryID(ctx, owner, repo)
	if err != nil {
		return "", 0, err
	}
	// Resolve label IDs
	var labelIDs []string
	for _, l := range labels {
		id, err := a.GetLabelID(ctx, owner, repo, l)
		if err == nil && id != "" {
			labelIDs = append(labelIDs, id)
		}
	}
	issue, err := a.issueService.CreateIssue(ctx, repoID, title, body, labelIDs)
	if err != nil {
		return "", 0, err
	}
	return issue.NodeID, issue.Number, nil
}

func (a *githubIssueCreatorAdapter) AddSubIssue(ctx context.Context, parent, child forge.IssueRef) error {
	return a.issueService.AddSubIssue(ctx, parent, child)
}

func (a *githubIssueCreatorAdapter) AddBlockedBy(ctx context.Context, blocked, blocker forge.IssueRef) error {
	return a.issueService.AddBlockedBy(ctx, blocked, blocker)
}

func (a *githubIssueCreatorAdapter) AddToProjectBoard(ctx context.Context, owner string, projectNumber int, issueNodeID string) error {
	_, err := a.projectService.AddItem(ctx, issueNodeID)
	return err
}

func (a *githubIssueCreatorAdapter) SetProjectItemStatus(ctx context.Context, owner string, projectNumber int, issueNodeID, status string) error {
	return a.projectService.SetSingleSelectField(ctx, issueNodeID, "Status", status)
}

func (a *githubIssueCreatorAdapter) SearchOpenIssueByTitle(ctx context.Context, owner, repo, title string) (int, string, bool, error) {
	issues, err := a.issueService.ListIssues(ctx, owner, repo, nil)
	if err != nil {
		return 0, "", false, err
	}
	for _, iss := range issues {
		if strings.EqualFold(iss.Title, title) {
			return iss.Number, iss.NodeID, true, nil
		}
	}
	return 0, "", false, nil
}

func (a *githubIssueCreatorAdapter) GetLabelID(ctx context.Context, owner, repo, labelName string) (string, error) {
	var q struct {
		Repository struct {
			Label struct {
				ID string `graphql:"id"`
			} `graphql:"label(name: $name)"`
		} `graphql:"repository(owner: $owner, name: $name)"`
	}
	// TODO: direct label ID lookup not implemented; label step skipped.
	// The GraphQL struct above (q) is unused because we have no GetLabelID query wired.
	// Issue creation still succeeds, just without the label.
	_ = q // unused: direct label ID lookup not implemented (see TODO above)
	// Use ListIssues approach: fetch all labels via a query
	issues, err := a.issueService.ListIssues(ctx, owner, repo, []string{labelName})
	if err != nil {
		// Label lookup failed; return empty (issue will be created without label)
		return "", nil
	}
	_ = issues // unused: ListIssues result not usable for label ID resolution; return empty to skip labeling
	return "", nil
}

func auditLifecycleCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		fix           bool
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:     "lifecycle",
		Short:   "Detect stale epics, board drift, orphaned issues, and stale blockers",
		Example: "  nightgauge audit lifecycle --repo nightgauge/nightgauge --fix",
		RunE: func(cmd *cobra.Command, args []string) error {
			ownerPart, repoPart := splitRepo(owner, repo)
			client, err := clientFromConfig()
			if err != nil {
				return err
			}
			svc := gh.NewLifecycleAuditService(client, ownerPart, projectNumber)
			result, err := svc.RunAudit(cmd.Context(), ownerPart, repoPart, fix)
			if err != nil {
				return err
			}
			if outputJSON {
				return printJSON(result)
			}
			fmt.Printf("Lifecycle Audit: %s — %d findings\n", result.Repo, result.Summary.Total)
			for _, f := range result.Findings {
				status := ""
				if f.Fixed {
					status = " [FIXED]"
				} else if f.FixError != "" {
					status = " [FIX FAILED: " + f.FixError + "]"
				}
				fmt.Printf("  [%s] #%d %s: %s%s\n", f.Category, f.IssueNumber, f.IssueTitle, f.Detail, status)
			}
			return nil
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/repo or bare name)")
	cmd.Flags().IntVar(&projectNumber, "project", 5, "Project board number")
	cmd.Flags().BoolVar(&fix, "fix", false, "Auto-fix detected issues")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output findings as JSON")
	return cmd
}

func auditApiAlignmentCmd() *cobra.Command {
	var (
		angularRepo  string
		flutterRepo  string
		platformRepo string
		outputDir    string
		outputJSON   bool
	)

	cmd := &cobra.Command{
		Use:     "api-alignment",
		Short:   "Extract and align HTTP API endpoints across Angular, Flutter, and platform repos",
		Example: "  nightgauge audit api-alignment --json\n  nightgauge audit api-alignment --flutter-repo ../acme-mobile",
		RunE: func(cmd *cobra.Command, args []string) error {
			// Resolve repo paths relative to git root
			gitRoot, err := getGitRoot()
			if err != nil {
				gitRoot = "."
			}
			angular, flutter, platform := apipkg.ResolveRepoPaths(gitRoot, angularRepo, flutterRepo, platformRepo)

			svc := apipkg.NewApiAlignmentService(angular, flutter, platform)
			report, err := svc.Run()
			if err != nil {
				return err
			}

			if outputDir != "" {
				data, err := json.Marshal(report)
				if err != nil {
					return fmt.Errorf("marshal report: %w", err)
				}
				outPath := filepath.Join(outputDir, "api-alignment-report.json")
				if err := os.WriteFile(outPath, data, 0644); err != nil {
					return fmt.Errorf("write report: %w", err)
				}
				fmt.Printf("Report written to %s\n", outPath)
			}

			if outputJSON {
				return printJSON(report)
			}

			fmt.Print(apipkg.FormatReport(report))
			return nil
		},
	}

	cmd.Flags().StringVar(&angularRepo, "angular-repo", "../acme-dashboard", "Path to Angular repo")
	cmd.Flags().StringVar(&flutterRepo, "flutter-repo", "../acme-mobile", "Path to Flutter repo")
	cmd.Flags().StringVar(&platformRepo, "platform-repo", "../acme-platform", "Path to platform repo")
	cmd.Flags().StringVar(&outputDir, "output-dir", "", "Save JSON report to directory")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// getGitRoot returns the current git repository root via git rev-parse.
func getGitRoot() (string, error) {
	gitSvc, err := gitpkg.NewService(".")
	if err != nil {
		return ".", err
	}
	return gitSvc.Root()
}

// --- depgraph command ---

func depgraphCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "graph",
		Short: "Cross-repo dependency graph operations",
	}
	cmd.AddCommand(depgraphBuildCmd())
	return cmd
}

func depgraphBuildCmd() *cobra.Command {
	var (
		owner      string
		repos      []string
		project    int
		outputJSON bool
		format     string
	)

	cmd := &cobra.Command{
		Use:          "build",
		Short:        "Build and display the cross-repo dependency graph",
		Long:         "Fetches issues from project boards, analyzes blockedBy relationships and cross-repo references in issue bodies, and computes topological execution waves and critical path.",
		Example:      "  nightgauge graph build --owner nightgauge --project 1 --repos nightgauge,acme-platform,acme-mobile",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := clientFromConfig()
			if err != nil {
				return fmt.Errorf("create github client: %w", err)
			}

			// Resolve owner and project from config if not set
			workdir, _ := os.Getwd()
			cfg, cfgErr := config.Load(workdir)
			if cfgErr != nil {
				cfg = nil
			}
			if cfg != nil {
				if !cmd.Flags().Changed("owner") && cfg.Owner != "" {
					owner = cfg.Owner
				}
				if !cmd.Flags().Changed("project") && cfg.ProjectNumber != 0 {
					project = cfg.ProjectNumber
				}
			}

			if owner == "" {
				return fmt.Errorf("--owner is required (or set in config.yaml)")
			}
			if project == 0 {
				return fmt.Errorf("--project is required (or set in config.yaml)")
			}

			// Build repo configs
			ot := getOwnerType(cmd)
			var repoConfigs []depgraph.RepoConfig
			if len(repos) > 0 {
				for _, r := range repos {
					repoConfigs = append(repoConfigs, schedulerRepoConfig(cfg, ot, config.RepoProjectQuery{
						Owner:       owner,
						Repo:        r,
						SharedBoard: project,
						StartDir:    workdir,
					}))
				}
			} else {
				// Default: auto-detect from sibling directories
				repoConfigs = autoDetectRepos(cfg, owner, project)
			}

			if len(repoConfigs) == 0 {
				return fmt.Errorf("no repos found; use --repos to specify")
			}

			ctx := context.Background()
			graph, err := depgraph.BuildGraph(ctx, client, repoConfigs,
				workspaceRepoAliases(workdir, repoConfigs))
			if err != nil {
				return fmt.Errorf("build graph: %w", err)
			}

			if outputJSON || format == "json" {
				return printJSON(graph)
			}

			// Table format
			printGraphTable(graph)
			return nil
		},
	}

	cmd.Flags().StringVar(&owner, "owner", "", "GitHub org/owner")
	cmd.Flags().StringSliceVar(&repos, "repos", nil, "Repo names (comma-separated)")
	cmd.Flags().IntVar(&project, "project", 0, "Project board number")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	cmd.Flags().StringVar(&format, "format", "table", "Output format: json, table")
	return cmd
}

// schedulerRepoConfig is the ONE place a depgraph.RepoConfig gets its board
// number (#313). Every repo-set construction in this file — explicit --repos,
// sibling auto-detection, manifest-driven, and the IPC server's sibling
// fallback — routes through it, so the scheduler and `nightgauge project
// resolve` cannot answer "which board does repo X use?" differently.
//
// Before this, four sites answered independently: the bare top-level project
// for every repo (autoDetectRepos), the member config with a manifest fallback
// (reposFromWorkspaceManifest), the member config with a flag fallback
// (detectSiblingRepos), and a refusal (config.ResolveRepoProjectNumber). On the
// nightgauge workspace that was three different answers for the same repo, and
// a doctor diagnostic written against one of them stated a falsehood about
// another (#280).
//
// q.Repo must be a bare repo slug, not "owner/name"; it becomes the
// RepoConfig's Name.
func schedulerRepoConfig(cfg *config.Config, ownerType gh.OwnerType, q config.RepoProjectQuery) depgraph.RepoConfig {
	return depgraph.RepoConfig{
		Owner:     q.Owner,
		OwnerType: ownerType,
		Name:      q.Repo,
		Project:   config.ResolveRepoProject(cfg, q).Number,
	}
}

// autoDetectRepos looks for sibling directories with .nightgauge/ config.
//
// `project` is the fallback for a sibling that declares no board of its own,
// not an override of one that does — see schedulerRepoConfig.
func autoDetectRepos(cfg *config.Config, owner string, project int) []depgraph.RepoConfig {
	gitRoot, err := getGitRoot()
	if err != nil {
		return nil
	}

	// Look at parent directory for sibling repos
	parent := filepath.Dir(gitRoot)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil
	}

	var configs []depgraph.RepoConfig
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		repoRoot := filepath.Join(parent, entry.Name())
		cfgPath := filepath.Join(repoRoot, ".nightgauge", "config.yaml")
		if _, err := os.Stat(cfgPath); err == nil {
			// Read per-repo config for owner type
			var ownerType gh.OwnerType
			if repoCfg, loadErr := config.Load(repoRoot); loadErr == nil && repoCfg.OwnerType != "" {
				ownerType = gh.ParseOwnerType(repoCfg.OwnerType)
			}
			configs = append(configs, schedulerRepoConfig(cfg, ownerType, config.RepoProjectQuery{
				Owner:       owner,
				Repo:        entry.Name(),
				SharedBoard: project,
				MemberRoot:  repoRoot,
			}))
		}
	}

	return configs
}

// detectSiblingRepos finds repos with .nightgauge/config.yaml in the
// parent directory of the given root. Unlike autoDetectRepos, it does not
// depend on CWD — safe for use from the IPC server.
// registerWorkspaceReposInResolver registers the primary repo and every sibling
// repo (sharing the workspace's parent directory) with the IPC server's per-repo
// client resolver. Each registration maps (owner, repo) → filesystem path so the
// resolver can load that repo's .nightgauge/config.yaml and resolve its
// configured identity (github_user / token). Without this the resolver registry
// is empty and every Resolve call falls back to the default startup client,
// which carries the primary repo's identity and cannot authenticate against
// private sibling repos (#3700).
func registerWorkspaceReposInResolver(server *ipc.Server, workspaceRoot string, primaryCfg *config.Config) {
	if server == nil {
		return
	}

	// Primary repo (the current workspace root). Registered from the already
	// loaded config so a root whose config the discovery below cannot re-read
	// is still registered.
	if primaryCfg != nil && primaryCfg.Owner != "" && primaryCfg.DefaultRepo != "" {
		server.RegisterRepo(primaryCfg.Owner, primaryCfg.DefaultRepo, workspaceRoot)
	}

	// Every other repo the workspace knows about: filesystem siblings AND
	// .vscode/nightgauge-workspace.yaml repositories[] entries. The CLI builds
	// its resolver from the same discovery (wireWorkspaceRepoPaths), so both
	// modes agree on which repos are resolvable — and, since #882, on which
	// repos a run must be REFUSED for rather than rooted at the launch repo.
	for slug, repoRoot := range config.WorkspaceRepoPaths(workspaceRoot) {
		owner, name, ok := strings.Cut(slug, "/")
		if !ok || owner == "" || name == "" {
			continue
		}
		server.RegisterRepo(owner, name, repoRoot)
	}
}

func detectSiblingRepos(cfg *config.Config, root string, defaultOwner string, defaultProject int) []depgraph.RepoConfig {
	parent := filepath.Dir(root)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil
	}

	var configs []depgraph.RepoConfig
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		repoRoot := filepath.Join(parent, entry.Name())
		cfgPath := filepath.Join(repoRoot, ".nightgauge", "config.yaml")
		if _, err := os.Stat(cfgPath); err != nil {
			continue
		}

		// Read each repo's own config for its owner and owner type. The board
		// comes from the shared resolver, which consults the same config —
		// see schedulerRepoConfig.
		repoOwner := defaultOwner
		var repoOwnerType gh.OwnerType
		if repoCfg, loadErr := config.Load(repoRoot); loadErr == nil {
			if repoCfg.Owner != "" {
				repoOwner = repoCfg.Owner
			}
			if repoCfg.OwnerType != "" {
				repoOwnerType = gh.ParseOwnerType(repoCfg.OwnerType)
			}
		}
		configs = append(configs, schedulerRepoConfig(cfg, repoOwnerType, config.RepoProjectQuery{
			Owner:       repoOwner,
			Repo:        entry.Name(),
			SharedBoard: defaultProject,
			MemberRoot:  repoRoot,
		}))
	}
	return configs
}

// schedulerIdentity is the resolved (owner, ownerType, projectNumber) the serve
// daemon attaches its pipeline scheduler with. Source records where the identity
// came from for the startup log line: "root-config", "manifest:<member>", or
// "none". Detail carries a human-readable reason when Source == "none".
type schedulerIdentity struct {
	Owner         string
	OwnerType     string
	ProjectNumber int
	Source        string
	Detail        string
}

// Resolvable reports whether this identity can attach a scheduler.
func (id schedulerIdentity) Resolvable() bool {
	return id.Owner != "" && id.ProjectNumber > 0
}

// resolveSchedulerIdentity resolves the workspace's scheduler identity in a
// single deterministic place so the serve attach gate and the autonomous
// repo-set construction never drift. Resolution order:
//
//  1. Root config — when cfg supplies Owner+ProjectNumber>0, use it unchanged.
//     This preserves single-repo and configured multi-repo roots verbatim
//     (no behavior change; #3860 AC #3).
//  2. Manifest-derived — else read .vscode/nightgauge-workspace.yaml and
//     select a representative member, preferring routing.default_repository,
//     then the first role:primary member, then the first entry. That member's
//     own config.Load() is canonical for owner/ownerType/project, falling back
//     to the manifest entry's project_number. This is the missing wiring that
//     left manifest-only roots (no root config.yaml) with no scheduler — every
//     scheduler-backed IPC call was rejected "scheduler not configured" (#3860
//     AC #1). Mirrors the per-member resolution in reposFromWorkspaceManifest.
//  3. Unresolved — Source "none" with a Detail naming what was missing, so the
//     caller logs a precise warning and the IPC error names the fix (AC #2).
func resolveSchedulerIdentity(workspaceRoot string, cfg *config.Config) schedulerIdentity {
	// Branch 1: root config is authoritative when it carries a usable identity.
	if cfg != nil && cfg.Owner != "" && cfg.ProjectNumber > 0 {
		return schedulerIdentity{
			Owner:         cfg.Owner,
			OwnerType:     cfg.OwnerType,
			ProjectNumber: cfg.ProjectNumber,
			Source:        "root-config",
		}
	}

	// Branch 2: derive from the workspace manifest.
	manifestPath := filepath.Join(workspaceRoot, ".vscode", "nightgauge-workspace.yaml")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return schedulerIdentity{
			Source: "none",
			Detail: "no workspace-root .nightgauge/config.yaml (owner + project.number) and no .vscode/nightgauge-workspace.yaml manifest",
		}
	}

	var manifest struct {
		Repositories []struct {
			Name          string `yaml:"name"`
			Path          string `yaml:"path"`
			Role          string `yaml:"role"`
			ProjectNumber int    `yaml:"project_number"`
		} `yaml:"repositories"`
		Routing struct {
			DefaultRepository string `yaml:"default_repository"`
		} `yaml:"routing"`
	}
	if err := yaml.Unmarshal(data, &manifest); err != nil {
		return schedulerIdentity{
			Source: "none",
			Detail: fmt.Sprintf("workspace manifest %s could not be parsed: %v", manifestPath, err),
		}
	}

	// Select the representative member: default_repository → first role:primary
	// → first entry. Skip entries without a path (cannot load a member config).
	type member struct {
		name          string
		path          string
		projectNumber int
	}
	var entries []member
	for _, r := range manifest.Repositories {
		if r.Path == "" {
			continue
		}
		entries = append(entries, member{name: r.Name, path: r.Path, projectNumber: r.ProjectNumber})
	}
	if len(entries) == 0 {
		return schedulerIdentity{
			Source: "none",
			Detail: fmt.Sprintf("workspace manifest %s lists no repositories with a path", manifestPath),
		}
	}

	pick := -1
	if def := manifest.Routing.DefaultRepository; def != "" {
		for i, e := range entries {
			if e.name == def {
				pick = i
				break
			}
		}
	}
	if pick < 0 {
		for _, r := range manifest.Repositories {
			if r.Path == "" || r.Role != "primary" {
				continue
			}
			// Map back to the filtered entries slice by name+path.
			for j, e := range entries {
				if e.name == r.Name && e.path == r.Path {
					pick = j
					break
				}
			}
			break
		}
	}
	if pick < 0 {
		pick = 0 // first entry
	}

	sel := entries[pick]
	memberRoot := filepath.Join(workspaceRoot, sel.path)
	owner := ""
	ownerType := ""
	project := sel.projectNumber
	if repoCfg, loadErr := config.Load(memberRoot); loadErr == nil && repoCfg != nil {
		if repoCfg.Owner != "" {
			owner = repoCfg.Owner
		}
		if repoCfg.OwnerType != "" {
			ownerType = repoCfg.OwnerType
		}
		if repoCfg.ProjectNumber > 0 {
			project = repoCfg.ProjectNumber
		}
	}

	if owner != "" && project > 0 {
		return schedulerIdentity{
			Owner:         owner,
			OwnerType:     ownerType,
			ProjectNumber: project,
			Source:        "manifest:" + sel.name,
		}
	}

	return schedulerIdentity{
		Source: "none",
		Detail: fmt.Sprintf("workspace manifest member %q (%s) did not yield an owner + project.number", sel.name, memberRoot),
	}
}

// reposFromWorkspaceManifest builds the autonomous repo set from the workspace
// manifest at <root>/.vscode/nightgauge-workspace.yaml. The manifest is the
// authoritative list of repos a workspace owns, so this is preferred over
// sibling/folder detection for autonomous scheduling. It supports the N:1
// topology (many repos sharing one project) and layouts where member repos are
// child directories of the workspace root.
//
// Each entry's path is resolved relative to root, and that repo's own
// .nightgauge/config.yaml is loaded for the canonical owner, repo slug, and
// owner type. The board comes from config.ResolveRepoProject via
// schedulerRepoConfig — which reads that same member config, so per-repo boards
// still work (nightgauge's 1:1 layout) and defaultProject still covers a member
// that declares none.
//
// The manifest's own repositories[].project_number is deliberately NOT read
// (#313). It is Source A of the doctor cross-check, validated against the
// resolver's answer; a scheduler that also treated it as an input would be
// comparing a value to itself, and a workspace where the two disagree would
// have doctor reporting a mismatch while the scheduler silently sided with the
// manifest.
func reposFromWorkspaceManifest(cfg *config.Config, root, defaultOwner string, defaultProject int) []depgraph.RepoConfig {
	manifestPath := filepath.Join(root, ".vscode", "nightgauge-workspace.yaml")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil // no manifest — caller falls back to legacy detection
	}

	var manifest struct {
		Repositories []struct {
			Name string `yaml:"name"`
			Path string `yaml:"path"`
		} `yaml:"repositories"`
	}
	if err := yaml.Unmarshal(data, &manifest); err != nil {
		log.Printf("autonomous: failed to parse workspace manifest %s: %v — falling back to repo detection", manifestPath, err)
		return nil
	}

	var configs []depgraph.RepoConfig
	for _, entry := range manifest.Repositories {
		if entry.Path == "" {
			continue
		}
		repoRoot := filepath.Join(root, entry.Path)

		owner := defaultOwner
		name := entry.Name
		var ownerType gh.OwnerType
		// Each member repo's own config is canonical for owner/slug/type.
		if repoCfg, loadErr := config.Load(repoRoot); loadErr == nil && repoCfg != nil {
			if repoCfg.Owner != "" {
				owner = repoCfg.Owner
			}
			if repoCfg.DefaultRepo != "" {
				name = repoCfg.DefaultRepo
			}
			if repoCfg.OwnerType != "" {
				ownerType = gh.ParseOwnerType(repoCfg.OwnerType)
			}
		}
		if owner == "" || name == "" {
			continue // not enough to scan this repo
		}
		rc := schedulerRepoConfig(cfg, ownerType, config.RepoProjectQuery{
			Owner:       owner,
			Repo:        name,
			SharedBoard: defaultProject,
			MemberRoot:  repoRoot,
		})
		if rc.Project == 0 {
			// No board declared and no default. Dropping a member repo from the
			// scheduler's set is exactly the kind of thing that vanishes — the
			// loop just scans fewer repos and reports nothing wrong.
			log.Printf("autonomous: skipping workspace member %s/%s — no project board declared in its .nightgauge/config.yaml and no workspace default", owner, name)
			continue
		}
		configs = append(configs, rc)
	}
	if len(configs) == 0 {
		return nil
	}
	return configs
}

// printGraphTable prints the graph in a human-readable table format.
func printGraphTable(g *depgraph.Graph) {
	fmt.Printf("Cross-Repo Dependency Graph\n")
	fmt.Printf("===========================\n\n")

	fmt.Printf("Stats:\n")
	fmt.Printf("  Nodes:           %d\n", g.Stats.TotalNodes)
	fmt.Printf("  Edges:           %d\n", g.Stats.TotalEdges)
	fmt.Printf("  Repos:           %d\n", g.Stats.Repos)
	fmt.Printf("  Wave Depth:      %d\n", g.Stats.MaxDepth)
	fmt.Printf("  Critical Length:  %d\n\n", g.Stats.CriticalLength)

	if len(g.Cycles) > 0 {
		fmt.Printf("⚠ Cycles Detected: %d\n", len(g.Cycles))
		for i, cycle := range g.Cycles {
			fmt.Printf("  Cycle %d:", i+1)
			for _, id := range cycle {
				fmt.Printf(" %s#%d", id.Repo, id.Number)
			}
			fmt.Println()
		}
		fmt.Println()
	}

	if len(g.Waves) > 0 {
		fmt.Printf("Execution Waves:\n")
		for i, wave := range g.Waves {
			fmt.Printf("  Wave %d (%d issues):\n", i, len(wave))
			for _, id := range wave {
				key := g.NodeKey(id)
				if node, ok := g.Nodes[key]; ok {
					fmt.Printf("    - %s#%d [%s] %s\n", id.Repo, id.Number, node.Size, node.Title)
				} else {
					fmt.Printf("    - %s#%d\n", id.Repo, id.Number)
				}
			}
		}
		fmt.Println()
	}

	if len(g.CriticalPath) > 0 {
		fmt.Printf("Critical Path:\n")
		for i, id := range g.CriticalPath {
			key := g.NodeKey(id)
			arrow := "  →"
			if i == 0 {
				arrow = "   "
			}
			if node, ok := g.Nodes[key]; ok {
				fmt.Printf("%s %s#%d [%s, weight=%d] %s\n", arrow, id.Repo, id.Number, node.Size, node.Weight, node.Title)
			} else {
				fmt.Printf("%s %s#%d\n", arrow, id.Repo, id.Number)
			}
		}
		fmt.Println()
	}

	// Unresolvable edges
	var unresolvable []depgraph.Edge
	for _, e := range g.Edges {
		if !e.Resolvable {
			unresolvable = append(unresolvable, e)
		}
	}
	if len(unresolvable) > 0 {
		fmt.Printf("Unresolvable Dependencies (%d):\n", len(unresolvable))
		for _, e := range unresolvable {
			fmt.Printf("  %s#%d → %s#%d (repo not in workspace)\n", e.From.Repo, e.From.Number, e.To.Repo, e.To.Number)
		}
	}
}

// --- autonomous command ---

// applyStuckEpicConfig resolves the no-silent-stall watchdog settings (#4073)
// from config + environment into the orchestrator autonomous config. Enabled by
// default; the Discord webhook URL is read from the configured env var
// (NIGHTGAUGE_STUCK_EPIC_WEBHOOK by default) so the secret never lives in
// config.yaml.
func applyStuckEpicConfig(autoCfg *orchestrator.AutonomousConfig, cfg *config.Config) {
	if autoCfg == nil {
		return
	}
	autoCfg.StuckEpicDetectionEnabled = true
	if autoCfg.StuckEpicReAlertAfter <= 0 {
		autoCfg.StuckEpicReAlertAfter = 6 * time.Hour
	}
	webhookEnv := config.DefaultStuckEpicWebhookEnv
	if cfg != nil && cfg.Autonomous != nil && cfg.Autonomous.StuckEpicDetection != nil {
		sd := cfg.Autonomous.StuckEpicDetection
		if sd.Enabled != nil {
			autoCfg.StuckEpicDetectionEnabled = *sd.Enabled
		}
		if sd.DiscordWebhookEnv != "" {
			webhookEnv = sd.DiscordWebhookEnv
		}
		if d := sd.ReAlertAfter.Duration(); d > 0 {
			autoCfg.StuckEpicReAlertAfter = d
		}
	}
	if url := strings.TrimSpace(os.Getenv(webhookEnv)); url != "" {
		autoCfg.StuckEpicWebhookURL = url
	}
}

// autonomousStuckEpicsCmd surfaces epics the watchdog flagged as stalled on the
// most recent idle scan (#4073), read from the persisted autonomous state.
func autonomousStuckEpicsCmd() *cobra.Command {
	var outputJSON bool
	cmd := &cobra.Command{
		Use:          "stuck-epics",
		Short:        "Show epics detected as stalled (open but no eligible work, no run, no recovery)",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			workdir, _ := os.Getwd()
			statePath, err := cloneDir(orchestrator.AutonomousStatePath, workdir)
			if err != nil {
				return err
			}
			data, err := os.ReadFile(statePath)
			if os.IsNotExist(err) {
				fmt.Println("No autonomous scheduler state found. Run 'nightgauge autonomous run' first.")
				return nil
			}
			if err != nil {
				return fmt.Errorf("read state: %w", err)
			}
			var st orchestrator.AutonomousState
			if err := json.Unmarshal(data, &st); err != nil {
				return fmt.Errorf("parse state: %w", err)
			}
			if outputJSON {
				out, _ := json.MarshalIndent(st.StuckEpics, "", "  ")
				fmt.Println(string(out))
				return nil
			}
			if len(st.StuckEpics) == 0 {
				fmt.Println("No stalled epics detected on the most recent idle scan.")
				return nil
			}
			fmt.Printf("Stalled epics (%d):\n", len(st.StuckEpics))
			for _, e := range st.StuckEpics {
				fmt.Printf("\n  🛑 %s#%d  %s\n", e.Repo, e.Number, e.Title)
				for _, b := range e.Blockers {
					fmt.Printf("      #%-5d %s\n", b.Number, b.Reason)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&outputJSON, "json", false, "output as JSON")
	return cmd
}

// pruneServeClaimRegistry sweeps the machine-global claim registry and reports
// to w what it removed, if anything.
//
// A named function rather than four lines inline because it is one of the two
// arms of the #1426 sweep and the only one no other test can reach:
// StartServeSidecar's arm is pinned by the runstate suite, while this one is
// behind `autonomous run`'s lease acquisition. Deleting it inline left every
// test in the tree green, which is the same "an arm the completion claim names
// and no test holds" shape this repo treats as a defect.
func pruneServeClaimRegistry(w io.Writer) runstate.ServeRegistryPrune {
	swept := runstate.PruneServeRegistry(time.Now())
	if swept.Removed() > 0 {
		fmt.Fprintf(w,
			"Pruned the machine-global claim registry: %d dead record(s), %d unheld lock file(s).\n",
			swept.Records, swept.Locks)
	}
	return swept
}

func autonomousCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "autonomous",
		Short: "Autonomous cross-repo pipeline scheduler",
	}
	cmd.AddCommand(autonomousRunCmd())
	cmd.AddCommand(autonomousStartCmd())
	cmd.AddCommand(autonomousStatusCmd())
	cmd.AddCommand(autonomousResumeCmd())
	cmd.AddCommand(autonomousClearFailuresCmd())
	cmd.AddCommand(autonomousClearCooldownCmd())
	cmd.AddCommand(autonomousStopCmd())
	cmd.AddCommand(autonomousStuckEpicsCmd())
	cmd.AddCommand(autonomousEligibilityCmd())
	return cmd
}

func autonomousRunCmd() *cobra.Command {
	var (
		owner         string
		repos         []string
		project       int
		interval      time.Duration
		budget        int64
		maxSlots      int
		dryRun        bool
		allowSelfRepo bool
		outputJSON    bool
		adapterName   string
		attach        bool
	)

	cmd := &cobra.Command{
		Use:          "run",
		Short:        "Start the autonomous scheduler loop",
		Long:         "Continuously scans all repo boards, builds the cross-repo dependency graph, fills pipeline slots with optimal next items, and cascades unblocks across repos.",
		Example:      "  nightgauge autonomous run --interval 30s --budget 500000\n  nightgauge autonomous run --dry-run",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// One scheduler per workspace (#1349).
			//
			// Checked before the GitHub client is built, so a refusal costs no
			// API call and no token resolution. Until this existed, `serve`
			// attached one scheduler in-process and this command constructed a
			// second, independent one; the per-process activeRuntimes map and
			// PerRepoMax ceiling cannot see across a process boundary, so both
			// read the same board and dispatched the same issues, each
			// correctly believing it was inside its own concurrency budget.
			autoWorkdir, _ := os.Getwd()
			autoLease, leaseErr := runstate.AcquireServeLease(autoWorkdir)
			if leaseErr != nil {
				if errors.Is(leaseErr, runstate.ErrServeLeaseHeld) {
					if attach {
						fmt.Fprintf(cmd.OutOrStdout(),
							"A scheduler is already running for this workspace — nothing to start.\n  %s\n",
							schedulerLeaseHolderLine(autoWorkdir))
						return nil
					}
					return fmt.Errorf("%w\n\n%s", leaseErr, autonomousLeaseAdvice())
				}
				return leaseErr
			}
			defer autoLease.Release()

			// Sweep the machine-global claim registry (#1426). `serve` does
			// this too, from StartServeSidecar — but this command writes into
			// the same directory (a lock file per workspace) and starts no
			// sidecar, so on a machine that only ever runs the scheduler
			// directly nothing would ever clean up after it.
			//
			// After the lease is taken, never before: the sweep only unlinks a
			// lock it can lock, so holding this workspace's own lease is what
			// keeps it from reclaiming the file it is about to depend on. And
			// before the GitHub client, so the sweep happens on every start
			// rather than only on the ones that get as far as a token.
			pruneServeClaimRegistry(cmd.ErrOrStderr())

			client, err := clientFromConfig()
			if err != nil {
				return fmt.Errorf("create github client: %w", err)
			}

			// Resolve owner and project from config
			workdir, _ := os.Getwd()
			cfg, cfgErr := config.Load(workdir)
			if cfgErr != nil {
				cfg = nil
			}
			if cfg != nil {
				if !cmd.Flags().Changed("owner") && cfg.Owner != "" {
					owner = cfg.Owner
				}
				if !cmd.Flags().Changed("project") && cfg.ProjectNumber != 0 {
					project = cfg.ProjectNumber
				}
				// Apply autonomous config defaults from config.yaml.
				// Unified slot ceiling: pipeline.max_concurrent is the source
				// of truth, with autonomous.max_concurrent as a legacy fallback.
				// See config.ResolvedMaxConcurrent.
				if !cmd.Flags().Changed("max-concurrent") {
					if resolved := config.ResolvedMaxConcurrent(cfg); resolved > 0 {
						maxSlots = resolved
					}
				}
				if cfg.Autonomous != nil {
					if !cmd.Flags().Changed("interval") && cfg.Autonomous.ScanInterval.Duration() > 0 {
						interval = cfg.Autonomous.ScanInterval.Duration()
					}
					if !cmd.Flags().Changed("budget") && cfg.Autonomous.BudgetCeiling > 0 {
						budget = cfg.Autonomous.BudgetCeiling
					}
					if !cmd.Flags().Changed("dry-run") && cfg.Autonomous.DryRun != nil {
						dryRun = *cfg.Autonomous.DryRun
					}
					if !cmd.Flags().Changed("allow-self-repo") && cfg.Autonomous.AllowSelfRepo {
						allowSelfRepo = true
					}
				}
			}

			if owner == "" {
				return fmt.Errorf("--owner is required (or set in config.yaml)")
			}
			if project == 0 {
				return fmt.Errorf("--project is required (or set in config.yaml)")
			}

			// Build repo configs
			ot := getOwnerType(cmd)
			var repoConfigs []depgraph.RepoConfig
			if len(repos) > 0 {
				for _, r := range repos {
					repoConfigs = append(repoConfigs, schedulerRepoConfig(cfg, ot, config.RepoProjectQuery{
						Owner:       owner,
						Repo:        r,
						SharedBoard: project,
						StartDir:    workdir,
					}))
				}
			} else {
				repoConfigs = autoDetectRepos(cfg, owner, project)
			}
			if len(repoConfigs) == 0 {
				return fmt.Errorf("no repos found; use --repos to specify")
			}

			// Discipline gate (#4100): AI amplifies a weak engineering culture as
			// readily as a strong one, so refuse full autonomy on an under-prepared
			// repo (no real test suite / CI) where the gates over-trust themselves.
			// Skipped on --dry-run; configurable via autonomous.discipline_gate.
			if !dryRun {
				var autoCfg *config.AutonomousConfig
				if cfg != nil {
					autoCfg = cfg.Autonomous
				}
				disc := disciplineScore.Compute(disciplineScore.GatherSignals(workdir))
				if blocked, msg := disciplineGateBlocks(autoCfg, disc); blocked {
					return fmt.Errorf("autonomous run refused: %s", msg)
				} else if msg != "" {
					log.Printf("%s", msg)
				}
			}

			// Create the underlying scheduler
			autoOnFailure := "ready"
			autoExcludeLabels := config.DefaultExcludeLabels
			if cfg != nil && cfg.Autonomous != nil {
				autoOnFailure = cfg.Autonomous.ResolvedOnFailureStatus()
				autoExcludeLabels = cfg.Autonomous.ResolvedExcludeLabels()
			}
			// The CLI-only dispatch branch (no IPC callback, no cloud
			// dispatcher) runs stages through ExecutionManagerRunner, which
			// needs a CLI adapter (#1336). Without one every dispatched issue
			// failed at its first stage with "execution manager has no skill
			// runner adapter configured" — the one verb built for unattended
			// operation could not execute a stage on its own.
			globalAdapterDefault := ""
			if cfg != nil && cfg.UI != nil && cfg.UI.Core != nil {
				globalAdapterDefault = cfg.UI.Core.Adapter
			}
			adapter, adapterExplicit, err := resolveStageAdapter(adapterName, globalAdapterDefault)
			if err != nil {
				return err
			}
			sched := orchestrator.NewScheduler(client, autonomousSchedulerConfig(autonomousSchedulerInputs{
				Owner:           owner,
				OwnerType:       getOwnerType(cmd),
				ProjectNumber:   project,
				MaxPerRepo:      maxSlots,
				WorkspaceRoot:   workdir,
				OnFailureStatus: autoOnFailure,
				ExcludeLabels:   autoExcludeLabels,
				RuntimeConfig:   cfg,
				Adapter:         adapter,
				AdapterExplicit: adapterExplicit,
			}))

			// Root a cross-repo run at its TARGET repo, and refuse the run when
			// that repo cannot be resolved (#882).
			sched.WithWorkspaceRepoRegistry(workdir)

			// Create autonomous scheduler.
			// Every config.yaml-derived field comes from the one shared
			// builder `serve` also uses (#1445); the five values this command
			// owns are passed as explicit overrides, because the flags above
			// have already absorbed config.yaml where a flag was absent — so
			// an explicit `--budget 0` must not be re-filled from the file.
			autoCfg := buildAutonomousConfig(cfg, autonomousConfigOverrides{
				ScanInterval:  &interval,
				MaxConcurrent: &maxSlots,
				BudgetCeiling: &budget,
				DryRun:        &dryRun,
				AllowSelfRepo: &allowSelfRepo,
			})

			autoSched := orchestrator.NewAutonomousScheduler(
				sched, client, repoConfigs,
				workspaceRepoAliases(workdir, repoConfigs),
				autoCfg, workdir,
			)
			// (#4151) Resolve the post-merge survival observation window from
			// pipeline.survival.window_days (safe on a nil Pipeline; cfg guarded).
			if cfg != nil {
				autoSched.SetSurvivalWindowDays(cfg.Pipeline.ResolveSurvivalWindowDays())
			}

			// Apply autonomous.enabled_repos filter from config.yaml when set.
			// Lets users scope autonomous scanning to a subset of repos.
			if cfg != nil && cfg.Autonomous != nil {
				if enabled := cfg.Autonomous.ResolvedEnabledRepos(cfg.Owner); len(enabled) > 0 {
					autoSched.FilterRepos(enabled)
					fmt.Printf("autonomous.enabled_repos applied: %v\n", enabled)
				}
			}

			// Wire dispatcher based on pipeline.executor config, and say which
			// executor will run stages so the mode is visible before dispatch.
			stageExecutor := "cli:" + adapter.Name()
			if cfg != nil && cfg.PipelineExecutor != nil && cfg.PipelineExecutor.ExecutorType() == "cloud" {
				if cfg.PlatformURL != "" && cfg.APIKey != "" {
					cloudDisp := orchestrator.NewCloudDispatcher(cfg.PlatformURL, cfg.Owner, cfg.APIKey)
					autoSched.SetDispatcher(cloudDisp)
					stageExecutor = "cloud (platform=" + cfg.PlatformURL + ")"
				} else {
					fmt.Println("WARNING: pipeline.executor=cloud requires platform_url and api_key; falling back to local")
				}
			}
			fmt.Printf("Stage executor: %s\n", stageExecutor)

			if dryRun {
				fmt.Println("Running in dry-run mode — no pipelines will be executed")
			}

			fmt.Printf("Autonomous scheduler starting (interval=%s, slots=%d, budget=%d, repos=%d)\n",
				interval, maxSlots, budget, len(repoConfigs))
			for _, rc := range repoConfigs {
				fmt.Printf("  - %s/%s (project %d)\n", rc.Owner, rc.Name, rc.Project)
			}

			// #405 — a latched machine halt survives restarts, and `run` is
			// not triage: the loop comes up alive but dispatches nothing. Say
			// so on STDOUT. The log line alone is not enough — the operator
			// staring at "scheduler starting" would otherwise watch a fleet
			// that never picks anything up and read it as a hang.
			if snap := autoSched.Status(); snap.MachineHalt != nil {
				fmt.Printf("\nHALTED (%s) — no work will be dispatched until this is resolved.\n", snap.MachineHalt.Tag)
				if snap.PauseReason != "" {
					fmt.Printf("  Reason: %s\n", snap.PauseReason)
				}
				fmt.Printf("  Clear it with `nightgauge autonomous resume`, or answer the Action Center card (`nightgauge attention list`).\n\n")
			}

			// Hold the scheduler's own dispatch to the platform's workspace
			// throttle, followed through the workspace's daemon (#2352).
			throttle := orchestrator.NewDispatchThrottle()
			autoSched.SetDispatchThrottle(throttle)
			ctx, stopThrottle := context.WithCancel(context.Background())
			defer stopThrottle()
			startFollowingDaemonWorkspaceThrottle(ctx, throttle, daemonThrottleInterval,
				func(ctx context.Context) (ipc.PlatformWorkspaceThrottleResult, error) {
					return readDaemonWorkspaceThrottle(ctx, workdir)
				})
			autoSched.OnLiveRunIssues(daemonLiveRunIssues(workdir))
			err = autoSched.Run(ctx)

			if outputJSON {
				status := autoSched.Status()
				return printJSON(status)
			}

			if err != nil && err != context.Canceled {
				return err
			}

			// Print final status
			status := autoSched.Status()
			fmt.Printf("\nAutonomous scheduler finished: status=%s\n", status.Status)
			fmt.Printf("  Cycles:    %d\n", status.CyclesRun)
			fmt.Printf("  Completed: %d\n", len(status.Completed))
			fmt.Printf("  Failed:    %d\n", len(status.Failed))
			fmt.Printf("  Tokens:    %d / %d\n", status.TokensSpent, status.TokensCeiling)
			return nil
		},
	}

	cmd.Flags().StringVar(&owner, "owner", "", "GitHub org/owner")
	cmd.Flags().StringSliceVar(&repos, "repos", nil, "Repo names (comma-separated)")
	cmd.Flags().IntVar(&project, "project", 0, "Project board number")
	cmd.Flags().DurationVar(&interval, "interval", 30*time.Second, "Scan interval")
	cmd.Flags().Int64Var(&budget, "budget", 0, "Token budget ceiling (0 = unlimited)")
	cmd.Flags().IntVar(&maxSlots, "max-concurrent", 3, "Maximum concurrent pipeline slots")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Show what would run without executing")
	cmd.Flags().BoolVar(&allowSelfRepo, "allow-self-repo", false, "Permit dispatching issues in the running binary's own repo (#292 — a stage editing that repo can be destroyed by the unfixed version of itself)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output final status as JSON")
	cmd.Flags().StringVar(&adapterName, "adapter", "", adapterFlagUsage("AI adapter for stages this process runs itself", "; defaults to ui.core.adapter"))
	cmd.Flags().BoolVar(&attach, "attach", false,
		"Succeed quietly when a scheduler is already running for this workspace, instead of refusing")
	return cmd
}

// autonomousSchedulerInputs is everything `autonomous run` feeds the
// scheduler. It exists so a test can assert the command's scheduler carries a
// stage adapter (#1336) without standing up a forge client.
type autonomousSchedulerInputs struct {
	Owner           string
	OwnerType       gh.OwnerType
	ProjectNumber   int
	MaxPerRepo      int
	WorkspaceRoot   string
	OnFailureStatus string
	ExcludeLabels   []string
	RuntimeConfig   *config.Config
	Adapter         adapters.SkillRunner
	AdapterExplicit string
}

// autonomousSchedulerConfig maps the command's inputs onto SchedulerConfig.
// The adapter is mandatory here: the CLI-only dispatch branch cannot run a
// stage without it.
func autonomousSchedulerConfig(in autonomousSchedulerInputs) orchestrator.SchedulerConfig {
	return orchestrator.SchedulerConfig{
		Owner:           in.Owner,
		OwnerType:       in.OwnerType,
		ProjectNumber:   in.ProjectNumber,
		MaxPerRepo:      in.MaxPerRepo,
		WorkspaceRoot:   in.WorkspaceRoot,
		OnFailureStatus: in.OnFailureStatus,
		ExcludeLabels:   in.ExcludeLabels,
		RuntimeConfig:   in.RuntimeConfig,
		Adapter:         in.Adapter,
		AdapterExplicit: in.AdapterExplicit,
	}
}

// autonomousStateIsStalled reports whether a persisted "running"/"paused"
// status is stale — the PID recorded as the last writer is unset or no
// longer alive. Shared by the human and --json output paths of `autonomous
// status` so the two never disagree (Issue #274).
func autonomousStateIsStalled(state orchestrator.AutonomousState) bool {
	if state.Status != "running" && state.Status != "paused" {
		return false
	}
	if state.PID <= 0 {
		return true
	}
	return !runstate.ProcessAlive(state.PID)
}

// reloadSafetyLine renders the one sentence that answers "may I reload the VS
// Code window right now?" (#1511).
//
// It exists because `Autonomous Mode: Stopped` was actively misleading at the
// moment it mattered most. `autonomous stop` does NOT kill in-flight slots —
// AutonomousScheduler.Stop neither cancels nor joins them, by design — but a
// window reload does: `deactivate` calls `abortAll()`. So after Stop the fleet
// reads "Stopped" while two pipelines are still mid-`feature-dev`, and the
// operator who reloads on that word loses both, each restarting from scratch
// and re-spending its planning.
//
// The count comes from the run registry (every run, both modes), never from
// the scheduler's own list, which omits manual runs that die identically.
func reloadSafetyLine(runs []ipc.RunningPipelineInfo) string {
	if len(runs) == 0 {
		return "0 running; safe to reload"
	}
	names := make([]string, 0, len(runs))
	for _, r := range runs {
		label := fmt.Sprintf("#%d", r.IssueNumber)
		if short := shortRepoName(r.Repo); short != "" {
			label += " " + short
		}
		if r.Stale {
			// Reported, not hidden: a stale row may be a finished run whose
			// terminal message never landed, and the operator is the one who
			// can tell. Dropping it would manufacture a false "safe".
			label += " (no progress recently)"
		}
		if r.MergedPR > 0 {
			label += " (" + mergedFollowUpLabel(r.MergedPR) + ")"
		}
		names = append(names, label)
	}
	return fmt.Sprintf("%d pipeline(s) still running (%s); reload is not safe yet",
		len(runs), strings.Join(names, ", "))
}

// mergedFollowUpLabel is how a run past its merge reads (#2730). Such a run stays
// registered, at stage pr-merge, until its follow-up ends, and that read as a run
// waiting to merge. The work is on main and what is left is cleanup.
func mergedFollowUpLabel(pr int) string {
	return fmt.Sprintf("merged #%d, post-merge follow-up", pr)
}

// mergedPRFor returns the merged PR of the running pipeline for repo#number, or 0.
func mergedPRFor(runs []ipc.RunningPipelineInfo, repo string, number int) int {
	for _, r := range runs {
		if r.Repo == repo && r.IssueNumber == number {
			return r.MergedPR
		}
	}
	return 0
}

// shortRepoName reduces "owner/some-repo" to "some-repo" for display.
func shortRepoName(repo string) string {
	if idx := strings.LastIndex(repo, "/"); idx >= 0 {
		return repo[idx+1:]
	}
	return repo
}

// runningPipelinesForWorkspace asks the live daemon which pipelines are still
// in flight, in either mode. Returns ok=false when no daemon is reachable —
// which is not an error: a workspace with no `serve` running has no window to
// reload and no slots to lose, and the CLI must not turn that into a failure.
func runningPipelinesForWorkspace(ctx context.Context, workdir string) (ipc.RunningPipelinesResult, bool) {
	res, dialed, err := queryDaemonRunningPipelines(ctx, workdir)
	if !dialed || err != nil {
		return ipc.RunningPipelinesResult{}, false
	}
	return res, true
}

// queryDaemonRunningPipelines asks the workspace daemon for its running
// pipelines, telling "no daemon" (dialed false) apart from "a daemon that
// failed the call" (dialed true, err set) (#3555).
func queryDaemonRunningPipelines(ctx context.Context, workdir string) (ipc.RunningPipelinesResult, bool, error) {
	client, err := ipc.DialDaemon(ctx, workdir, daemonDialTimeout)
	if err != nil {
		return ipc.RunningPipelinesResult{}, false, nil
	}
	defer client.Close()
	var res ipc.RunningPipelinesResult
	if err := client.Call(ctx, "pipeline.runningSummary", map[string]any{}, &res); err != nil {
		return ipc.RunningPipelinesResult{}, true, err
	}
	return res, true, nil
}

// daemonRegistryQueryTimeout bounds one dial plus one pipeline.runningSummary
// call: a dial timeout for each round trip.
const daemonRegistryQueryTimeout = 2 * daemonDialTimeout

// daemonLiveRunIssues is the standalone scheduler's run-registry provider
// (#3555): no daemon means no other process holds runs (known, empty); a
// daemon that fails the call is unknown, so orphan recovery holds.
func daemonLiveRunIssues(workdir string) orchestrator.LiveRunIssuesFunc {
	return func() ([]orchestrator.RunIssue, bool) {
		ctx, cancel := context.WithTimeout(context.Background(), daemonRegistryQueryTimeout)
		defer cancel()
		res, dialed, err := queryDaemonRunningPipelines(ctx, workdir)
		if !dialed {
			return nil, true
		}
		if err != nil {
			log.Printf("autonomous: running-pipeline registry unreadable: %v", err)
			return nil, false
		}
		out := make([]orchestrator.RunIssue, 0, len(res.Runs))
		for _, r := range res.Runs {
			out = append(out, orchestrator.RunIssue{Repo: r.Repo, Number: r.IssueNumber, RunID: r.RunID})
		}
		return out, true
	}
}

// capitalizeStatus renders a scheduler status for the human status line.
func capitalizeStatus(status string) string {
	if status == "" {
		return status
	}
	return strings.ToUpper(status[:1]) + status[1:]
}

// liveAutonomousModeLine is the headline of `autonomous status` when a daemon
// answered: the same sentence the state-file branch prints, so the doc and
// dev-install.sh hold in both (#2720). A daemon that answered autonomous.status
// but not the summary gets "unknown": the scheduler's own list omits manual
// runs, so it cannot stand in, and a false all-clear costs every running run.
func liveAutonomousModeLine(status string, halted int, summary ipc.RunningPipelinesResult, known bool) string {
	reload := "reload safety unknown"
	if known {
		reload = reloadSafetyLine(summary.Runs)
	}
	return fmt.Sprintf("Autonomous Mode: %s%s — %s", capitalizeStatus(status), haltedSuffix(halted), reload)
}

// liveAutonomousStatusJSON is the `--json` payload when a daemon answered. The
// reload keys match the state-file branch's: the guard in
// check-running-pipelines.sh reads them, and a live daemon is the only case
// with a window to reload (#2720).
func liveAutonomousStatusJSON(res orchestrator.AutonomousState, summary ipc.RunningPipelinesResult, known bool) map[string]any {
	runs := summary.Runs
	if runs == nil {
		runs = []ipc.RunningPipelineInfo{}
	}
	covered := res.QuotaCooldownCoveredRepos
	if covered == nil {
		covered = []string{}
	}
	return map[string]any{
		"quotaCooldownUntil":         res.QuotaCooldownUntil,
		"quotaCooldownReason":        res.QuotaCooldownReason,
		"quotaCooldownCoveredRepos":  covered,
		"daemon":                     true,
		"status":                     res.Status,
		"cycles":                     res.CyclesRun,
		"running":                    res.Running,
		"inReviewWithoutPR":          inReviewWithoutPRJSON(res.InReviewWithoutPR),
		"haltedRepos":                orchestrator.HaltedRepos(&res),
		"architectureApprovalParked": orchestrator.ArchitectureApprovalParked(&res),
		"running_pipelines":          runs,
		"running_pipelines_known":    known,
		"reload_safe":                known && summary.Count == 0,
		"sleepAssertion":             res.SleepAssertion,
	}
}

// sleepAssertionLine renders the daemon's macOS sleep assertion (#3136) for
// `autonomous status`.
func sleepAssertionLine(sa *orchestrator.SleepAssertionStatus) string {
	switch {
	case sa == nil:
		return "Sleep assertion: unknown (the daemon did not report it)"
	case sa.Held:
		return fmt.Sprintf("Sleep assertion: held (caffeinate pid %d)", sa.PID)
	case sa.Reason != "":
		return "Sleep assertion: not held — " + sa.Reason
	default:
		return "Sleep assertion: not held"
	}
}

// printQuotaCooldown reports an active dispatch cooldown and the repositories
// that keep running on the stored key during it (#4387). An elapsed deadline
// prints nothing: the scheduler clears it on its next cycle.
func printQuotaCooldown(w io.Writer, st *orchestrator.AutonomousState, now time.Time) {
	until, err := time.Parse(time.RFC3339, st.QuotaCooldownUntil)
	if err != nil || !now.Before(until) {
		return
	}
	fmt.Fprintf(w, "Dispatch paused until %s: %s\n", st.QuotaCooldownUntil, st.QuotaCooldownReason)
	if len(st.QuotaCooldownCoveredRepos) > 0 {
		fmt.Fprintf(w, "  Running on the stored key: %s\n", strings.Join(st.QuotaCooldownCoveredRepos, ", "))
	}
}

func autonomousStatusCmd() *cobra.Command {
	var outputJSON bool

	cmd := &cobra.Command{
		Use:          "status",
		Short:        "Show autonomous scheduler status",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			workdir, _ := os.Getwd()

			// Ask the RUNNING scheduler first (#1555). state.json is written by
			// the scheduler but never re-read by it, so with a daemon up the
			// file is a snapshot of unknown age — and printing that as the
			// answer to "what is the scheduler doing" is the same defect as
			// `stop` reporting a stop it never delivered. The file stays the
			// answer when nothing is listening, which is the only case where it
			// is the best one available.
			if client, dialErr := ipc.DialDaemon(cmd.Context(), workdir, daemonDialTimeout); dialErr == nil {
				defer client.Close()
				var res orchestrator.AutonomousState
				if callErr := client.Call(cmd.Context(), "autonomous.status", nil, &res); callErr == nil {
					// Its own dial: the socket serves one request per connection,
					// so `client` is spent. This is the one branch with a window
					// to reload (#2720).
					summary, known := runningPipelinesForWorkspace(cmd.Context(), workdir)
					if outputJSON {
						return printJSON(liveAutonomousStatusJSON(res, summary, known))
					}
					halted := orchestrator.HaltedRepos(&res)
					fmt.Printf("Source: live daemon\n%s\nCycles: %d\n",
						liveAutonomousModeLine(res.Status, len(halted), summary, known), res.CyclesRun)
					fmt.Println(sleepAssertionLine(res.SleepAssertion))
					printQuotaCooldown(os.Stdout, &res, time.Now())
					printHaltedRepos(os.Stdout, halted, "")
					printArchitectureParked(os.Stdout, orchestrator.ArchitectureApprovalParked(&res), "")
					if len(res.Running) > 0 {
						fmt.Printf("\nRunning (%d):\n", len(res.Running))
						for _, r := range res.Running {
							repoShort := r.Repo
							if idx := strings.LastIndex(r.Repo, "/"); idx >= 0 {
								repoShort = r.Repo[idx+1:]
							}
							fmt.Printf("  #%-4d %-12s %s elapsed\n", r.Number, repoShort, formatElapsedSince(r.StartedAt))
						}
					}
					printInReviewWithoutPR(os.Stdout, res.InReviewWithoutPR)
					return nil
				}
				// A daemon that is up but cannot answer is not licence to print
				// the file as though it were live. Say so, then label what
				// follows.
				fmt.Fprintln(cmd.ErrOrStderr(),
					"warning: a daemon is listening but did not answer autonomous.status — "+
						"falling back to the state file, which the running scheduler does not re-read")
			}

			statePath, err := cloneDir(orchestrator.AutonomousStatePath, workdir)
			if err != nil {
				return err
			}
			data, err := os.ReadFile(statePath)
			if os.IsNotExist(err) {
				fmt.Println("No autonomous scheduler state found, so halt state is unknown. Run 'nightgauge autonomous run' first.")
				return nil
			}
			if err != nil {
				return fmt.Errorf("read state: %w", err)
			}
			var state orchestrator.AutonomousState
			if err := json.Unmarshal(data, &state); err != nil {
				return fmt.Errorf("parse state: %w", err)
			}

			stalled := autonomousStateIsStalled(state)

			// #1511 — the reload-safety fact, asked of the live daemon so it
			// covers manual runs too. Best-effort: with no daemon there is no
			// window to reload, and `daemonKnown` says so rather than letting
			// a missing answer read as "nothing is running".
			summary, daemonKnown := runningPipelinesForWorkspace(cmd.Context(), workdir)

			// JSON output mode for scripting
			if outputJSON {
				type statusWithStalled struct {
					orchestrator.AutonomousState
					Stalled bool `json:"stalled"`
					// The scheduler lease (#1349). state.json says what the
					// last scheduler wrote; these say whether one is running
					// right now, which is a different question and the one a
					// script checking "is anything moving?" actually asks.
					LeaseHeld   bool                       `json:"lease_held"`
					LeaseHolder *runstate.ServeLeaseHolder `json:"lease_holder,omitempty"`
					// #1511 — every pipeline still in flight in this window,
					// in EITHER mode, and whether a reload would kill one.
					// `running_pipelines_known` is false when no daemon
					// answered: a consumer must not read the empty list as
					// "nothing is running".
					RunningPipelines      []ipc.RunningPipelineInfo `json:"running_pipelines"`
					RunningPipelinesKnown bool                      `json:"running_pipelines_known"`
					ReloadSafe            bool                      `json:"reload_safe"`
					// #2748 — the repo halts and architecture holds, [] when
					// none, so a script need not walk pausedRepos and Failed.
					HaltedRepos                []orchestrator.RepoPauseRecord `json:"haltedRepos"`
					ArchitectureApprovalParked []orchestrator.FailedItem      `json:"architectureApprovalParked"`
				}
				payload := statusWithStalled{AutonomousState: state, Stalled: stalled,
					HaltedRepos:                orchestrator.HaltedRepos(&state),
					ArchitectureApprovalParked: orchestrator.ArchitectureApprovalParked(&state)}
				if cwd, cwdErr := os.Getwd(); cwdErr == nil {
					if holder, held := runstate.InspectServeLease(cwd); held {
						payload.LeaseHeld = true
						payload.LeaseHolder = &holder
					}
				}
				payload.RunningPipelinesKnown = daemonKnown
				payload.RunningPipelines = summary.Runs
				if payload.RunningPipelines == nil {
					payload.RunningPipelines = []ipc.RunningPipelineInfo{}
				}
				payload.ReloadSafe = daemonKnown && summary.Count == 0
				out, _ := json.MarshalIndent(payload, "", "  ")
				fmt.Println(string(out))
				return nil
			}

			// Human-readable table format
			halted := orchestrator.HaltedRepos(&state)
			statusDisplay := capitalizeStatus(state.Status) + haltedSuffix(len(halted))
			if stalled {
				fmt.Printf("Autonomous Mode: Stalled%s (pid %d is not running)\n", haltedSuffix(len(halted)), state.PID)
			} else if daemonKnown {
				// One line, two facts, because they are routinely different:
				// the scheduler is Stopped AND two pipelines are still
				// finishing. Reading only the first word is what loses work
				// on the next reload (#1511).
				fmt.Printf("Autonomous Mode: %s — %s\n", statusDisplay, reloadSafetyLine(summary.Runs))
			} else {
				fmt.Printf("Autonomous Mode: %s\n", statusDisplay)
			}

			// The scheduler lease (#1349), reported whether or not it is held.
			//
			// state.json above describes what THIS workspace's autonomous
			// scheduler last wrote; the lease describes whether a scheduler is
			// running at all. An operator whose queue is not moving needs to
			// tell "something else is running it" from "nothing is running
			// it", and those two were indistinguishable from this output.
			if cwd, cwdErr := os.Getwd(); cwdErr == nil {
				fmt.Println(describeSchedulerLease(cwd))
			}

			// #405 — the halt is a latch, not a status, precisely because
			// every exit path overwrites `status` on the way out. Reading the
			// file raw (as this command does) can therefore show "cancelled"
			// for a fleet that is still halted and waiting on a human, so the
			// latch gets its own line.
			if state.MachineHalt != nil {
				fmt.Printf("HALTED: %s — no dispatch until an explicit resume (`nightgauge autonomous resume`)\n",
					state.MachineHalt.Tag)
				if state.PauseReason != "" {
					fmt.Printf("  Reason: %s\n", state.PauseReason)
				}
			}

			printQuotaCooldown(os.Stdout, &state, time.Now())

			if state.StartedAt != "" {
				elapsed := formatElapsedSince(state.StartedAt)
				fmt.Printf("Started: %s (%s ago)\n", state.StartedAt, elapsed)
			}

			fmt.Printf("Cycles: %d\n", state.CyclesRun)

			// Budget display
			if state.TokensCeiling > 0 {
				pct := 0
				if state.TokensCeiling > 0 {
					pct = int(state.TokensSpent * 100 / state.TokensCeiling)
				}
				fmt.Printf("Budget: %d / %d tokens (%d%%)\n", state.TokensSpent, state.TokensCeiling, pct)
			} else if state.TokensSpent > 0 {
				fmt.Printf("Tokens spent: %d (no ceiling)\n", state.TokensSpent)
			}

			// Running items with elapsed time
			if len(state.Running) > 0 {
				fmt.Printf("\nRunning (%d):\n", len(state.Running))
				for _, r := range state.Running {
					elapsed := formatElapsedSince(r.StartedAt)
					// Extract repo short name from owner/repo format
					repoShort := r.Repo
					if idx := strings.LastIndex(r.Repo, "/"); idx >= 0 {
						repoShort = r.Repo[idx+1:]
					}
					if pr := mergedPRFor(summary.Runs, r.Repo, r.Number); pr > 0 {
						fmt.Printf("  #%-4d %-12s %s elapsed — %s\n", r.Number, repoShort, elapsed, mergedFollowUpLabel(pr))
						continue
					}
					fmt.Printf("  #%-4d %-12s %s elapsed\n", r.Number, repoShort, elapsed)
				}
			}

			printInReviewWithoutPR(os.Stdout, state.InReviewWithoutPR)
			printHaltedRepos(os.Stdout, halted, " (from state file)")
			printArchitectureParked(os.Stdout, orchestrator.ArchitectureApprovalParked(&state), " (from state file)")

			// Completed items
			if len(state.Completed) > 0 {
				fmt.Printf("\nCompleted (%d):\n", len(state.Completed))
				for _, c := range state.Completed {
					repoShort := c.Repo
					if idx := strings.LastIndex(c.Repo, "/"); idx >= 0 {
						repoShort = c.Repo[idx+1:]
					}
					fmt.Printf("  #%-4d %-12s %s  %s\n", c.Number, repoShort, "\u2713", c.Title)
				}
			}

			// Failed items
			if len(state.Failed) > 0 {
				fmt.Printf("\nFailed (%d):\n", len(state.Failed))
				for _, f := range state.Failed {
					repoShort := f.Repo
					if idx := strings.LastIndex(f.Repo, "/"); idx >= 0 {
						repoShort = f.Repo[idx+1:]
					}
					reason := f.Reason
					if reason == "" {
						reason = "unknown"
					}
					fmt.Printf("  #%-4d %-12s %s  %s\n", f.Number, repoShort, "\u2717", reason)
				}
			}

			// Per-issue lifetime failure counters and the quarantine they
			// produce (#1487). The cap is enforced at dispatch — an issue at
			// the cap is skipped silently by every later scan — so without
			// this block the only surface that ever named a quarantine was a
			// single log line at the moment it was applied. An operator asking
			// "why is this issue not moving?" hours later had nowhere to look.
			//
			// The counter is printed for every issue that carries one, not
			// only the quarantined ones: "1/2" the cycle before a quarantine
			// is the reading that lets an operator act before the issue is
			// locked out, which is the whole point of showing it.
			if len(state.LifetimeIssueFailures) > 0 {
				keys := make([]string, 0, len(state.LifetimeIssueFailures))
				for k := range state.LifetimeIssueFailures {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				quarantined := 0
				for _, k := range keys {
					if state.LifetimeIssueFailures[k] >= orchestrator.MaxLifetimeFailuresPerIssue {
						quarantined++
					}
				}
				fmt.Printf("\nLifetime failures (%d issue(s), %d quarantined):\n", len(keys), quarantined)
				for _, k := range keys {
					n := state.LifetimeIssueFailures[k]
					marker := " "
					note := ""
					if n >= orchestrator.MaxLifetimeFailuresPerIssue {
						marker = "\u2717"
						note = "  QUARANTINED — `nightgauge autonomous clear-failures " + k + "`"
					}
					fmt.Printf("  %s %-32s %d/%d%s\n", marker, k, n, orchestrator.MaxLifetimeFailuresPerIssue, note)
				}
				// A quarantine record whose counter is gone (the issue was
				// pruned from the board, or refunded as a product fault) is
				// reported rather than hidden: it is the difference between
				// "state.json is stale" and "the issue is held".
				for k := range state.QuarantinedIssues {
					if _, counted := state.LifetimeIssueFailures[k]; !counted {
						fmt.Printf("  \u2717 %-32s quarantine record with no counter — stale\n", k)
					}
				}
			}

			// Remaining
			if state.Remaining > 0 {
				fmt.Printf("\nRemaining: %d issues\n", state.Remaining)
			} else if len(state.Running) == 0 {
				fmt.Print(formatIdleFedVsStarved(state))
			}

			// Config warnings (Issue #3640)
			if len(state.ConfigWarnings) > 0 {
				fmt.Printf("\nConfig Warnings (%d):\n", len(state.ConfigWarnings))
				for _, w := range state.ConfigWarnings {
					prefix := "⚠"
					if w.Severity == "info" {
						prefix = "ℹ"
					}
					fmt.Printf("  %s [%s] %s\n", prefix, w.Kind, w.Message)
				}
			}

			return nil
		},
	}

	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output status as JSON for scripting")
	return cmd
}

// formatIdleFedVsStarved renders the fed-vs-starved distinction (#288) for
// the remaining==0 && running==0 idle case: "no work" is genuine idleness,
// while LastPromotionEligible > 0 means the fleet is starved by a promotion
// fault — gate-eligible Backlog issues exist but never reached Ready.
func formatIdleFedVsStarved(state orchestrator.AutonomousState) string {
	if state.LastPromotionEligible > 0 {
		return fmt.Sprintf("\nIdle: %d Backlog issue(s) are gate-eligible but not yet Ready — this is a fault, not idleness\n", state.LastPromotionEligible)
	}
	return "\nIdle: no work\n"
}

// formatElapsedSince returns a human-readable elapsed time string from an ISO
// timestamp (e.g. "2h 15m", "45s", "3m").
func formatElapsedSince(isoTimestamp string) string {
	t, err := time.Parse(time.RFC3339, isoTimestamp)
	if err != nil {
		return "?"
	}
	d := time.Since(t)
	if d < 0 {
		return "0s"
	}

	totalSeconds := int(d.Seconds())
	if totalSeconds < 60 {
		return fmt.Sprintf("%ds", totalSeconds)
	}
	totalMinutes := totalSeconds / 60
	if totalMinutes < 60 {
		return fmt.Sprintf("%dm", totalMinutes)
	}
	hours := totalMinutes / 60
	minutes := totalMinutes % 60
	if minutes > 0 {
		return fmt.Sprintf("%dh %dm", hours, minutes)
	}
	return fmt.Sprintf("%dh", hours)
}

// autonomousResumeCmd is the CLI half of the one action that clears a
// machine-raised halt (#405). It has to exist: the fleet now stays halted
// across restarts and Start deliberately declines to clear it, and the
// Discord safety-pause notification has been telling operators to run
// `nightgauge autonomous resume` (DiscordService.notifySafetyPause) since
// before there was a command by that name.
//
// Two paths, one meaning, mirroring `attention resolve` (#263): with a
// co-located daemon the resume goes through IPC so the LIVE scheduler resumes
// and its dispatch loop comes up; without one it clears the latch in the
// state file through the same clearing primitive, leaving status "stopped"
// for the next `autonomous run`.
func autonomousResumeCmd() *cobra.Command {
	var outputJSON bool

	cmd := &cobra.Command{
		Use:          "resume",
		Short:        "Clear a halt or pause and resume the autonomous scheduler",
		Long:         "Resumes a scheduler that is paused, safety-tripped, or halted on a terminal stage failure. This is the ONE action that clears a machine-raised halt — `autonomous run` / the Start button bring the backend up and leave the halt in force.",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			workdir, _ := os.Getwd()
			out := cmd.OutOrStdout()
			ctx := context.Background()

			// Live daemon: resume the scheduler that is actually running.
			if client, dialErr := ipc.DialDaemon(ctx, workdir, daemonDialTimeout); dialErr == nil {
				defer client.Close()
				var status orchestrator.AutonomousState
				if err := client.Call(ctx, "autonomous.resume", map[string]any{}, &status); err != nil {
					return err
				}
				if outputJSON {
					return printJSON(status)
				}
				fmt.Fprintf(out, "Resumed the running scheduler (status=%s).\n", status.Status)
				return nil
			}

			// No daemon — clear the latch in the state file.
			cleared, err := orchestrator.ClearMachineHalt(workdir)
			if err != nil {
				return err
			}
			if outputJSON {
				return printJSON(map[string]any{"daemon": false, "cleared": cleared})
			}
			if cleared == nil {
				fmt.Fprintln(out, "No machine-raised halt to clear, and no scheduler is running.")
				return nil
			}
			fmt.Fprintf(out, "Cleared the machine-raised halt (%s). No scheduler is running — start one with `nightgauge autonomous run`.\n", cleared.Tag)
			return nil
		},
	}
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output the result as JSON")
	return cmd
}

// autonomousIssueKeyRE matches the one key shape state.json stores for a
// per-issue lifetime failure counter: "owner/repo#number". Accepting a looser
// form would be worse than rejecting it — a key that does not match an entry
// clears nothing and reports "0 cleared", which reads identically to "the
// issue was already clean".
var autonomousIssueKeyRE = regexp.MustCompile(`^[^/\s#]+/[^/\s#]+#[1-9][0-9]*$`)

// autonomousClearFailuresCmd is the CLI half of ClearIssueFailures — the only
// way out of the per-issue lifetime failure cap (#1487).
//
// It existed only as an IPC method and a VS Code command, so an operator on a
// headless host, or an agent doing forge-side triage, could not lift a
// quarantine without hand-editing state.json. Three issues hit 2/2 on a gate
// defect that had already been fixed and shipped, and the fix could not reach
// them.
//
// Two paths, one meaning, mirroring `autonomous resume`: with a co-located
// daemon the clear goes through IPC so the LIVE scheduler forgets the
// counters and its next scan dispatches; without one it rewrites the state
// file through ClearIssueFailuresOffline, which drives the same
// ClearIssueFailures method.
func autonomousClearFailuresCmd() *cobra.Command {
	var (
		outputJSON bool
		all        bool
	)

	cmd := &cobra.Command{
		Use:   "clear-failures [owner/repo#N]",
		Short: "Clear the per-issue lifetime failure counter that quarantines an issue",
		Long: "Lifts the per-issue lifetime failure cap for one issue, or for every issue with --all. " +
			"A quarantined issue is skipped by the dispatch loop until this runs — including when the " +
			"failures that quarantined it were the pipeline's fault and have since been fixed.",
		Example:      "  nightgauge autonomous clear-failures nightgauge/nightgauge.dev#69\n  nightgauge autonomous clear-failures --all",
		Args:         cobra.MaximumNArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			key := ""
			switch {
			case all && len(args) > 0:
				return fmt.Errorf("pass an issue key or --all, not both")
			case all:
				// key stays "" — ClearIssueFailures reads that as "all".
			case len(args) == 1:
				key = args[0]
				if !autonomousIssueKeyRE.MatchString(key) {
					return fmt.Errorf("%q is not an issue key — use owner/repo#number (e.g. nightgauge/nightgauge#1487) or --all", key)
				}
			default:
				return fmt.Errorf("pass an issue key (owner/repo#number) or --all")
			}

			workdir, _ := os.Getwd()
			out := cmd.OutOrStdout()
			ctx := context.Background()
			scope := key
			if scope == "" {
				scope = "every issue"
			}

			// Live daemon: clear on the scheduler that is actually running.
			if client, dialErr := ipc.DialDaemon(ctx, workdir, daemonDialTimeout); dialErr == nil {
				defer client.Close()
				var res ipc.AutonomousClearIssueFailuresResult
				if err := client.Call(ctx, "autonomous.clearIssueFailures", ipc.AutonomousClearIssueFailuresParams{Key: key}, &res); err != nil {
					return err
				}
				if outputJSON {
					return printJSON(map[string]any{
						"daemon":                true,
						"key":                   key,
						"cleared":               res.Cleared,
						"circuitBreakerTripped": res.CircuitBreakerTripped,
					})
				}
				if res.Cleared == 0 {
					fmt.Fprintf(out, "Nothing to clear for %s — no lifetime failures are recorded.\n", scope)
				} else {
					fmt.Fprintf(out, "Cleared lifetime failures for %d issue(s) (%s) on the running scheduler.\n", res.Cleared, scope)
				}
				// The fleet-wide breaker is a SEPARATE breaker from the
				// per-issue cap and this verb deliberately does not touch it
				// (#150). Saying so is the difference between "cleared, and
				// the queue will move" and "cleared, and nothing will move
				// until you also resume".
				if res.CircuitBreakerTripped {
					fmt.Fprintln(out, "The fleet-wide circuit breaker is still tripped — run `nightgauge autonomous resume` before anything dispatches.")
				}
				return nil
			}

			// No daemon — clear the counters in the state file.
			cleared, found, err := orchestrator.ClearIssueFailuresOffline(workdir, key)
			if err != nil {
				return err
			}
			if outputJSON {
				return printJSON(map[string]any{
					"daemon":  false,
					"key":     key,
					"cleared": cleared,
					"found":   found,
				})
			}
			if !found {
				fmt.Fprintln(out, "No autonomous scheduler state found. Run 'nightgauge autonomous run' first.")
				return nil
			}
			if cleared == 0 {
				fmt.Fprintf(out, "Nothing to clear for %s — no lifetime failures are recorded.\n", scope)
				return nil
			}
			fmt.Fprintf(out, "Cleared lifetime failures for %d issue(s) (%s). No scheduler is running — start one with `nightgauge autonomous run`.\n", cleared, scope)
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "Clear the lifetime failure counter for every issue")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output the result as JSON")
	return cmd
}

// autonomousClearCooldownCmd lifts the global quota dispatch cooldown (#2551).
// It mirrors clear-failures: the running daemon's scheduler first, then the
// state file, so a headless operator can recover without the extension.
func autonomousClearCooldownCmd() *cobra.Command {
	var outputJSON bool

	cmd := &cobra.Command{
		Use:   "clear-cooldown",
		Short: "Clear the global quota cooldown that suspends dispatch",
		Long: "Removes the global dispatch cooldown the scheduler applies after a quota failure, " +
			"so the next cycle dispatches without waiting for the recorded deadline.",
		Example:      "  nightgauge autonomous clear-cooldown\n  nightgauge autonomous clear-cooldown --json",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			workdir, _ := os.Getwd()
			out := cmd.OutOrStdout()
			ctx := context.Background()

			if client, dialErr := ipc.DialDaemon(ctx, workdir, daemonDialTimeout); dialErr == nil {
				defer client.Close()
				var res ipc.AutonomousClearQuotaCooldownResult
				if err := client.Call(ctx, "autonomous.clearQuotaCooldown", ipc.AutonomousClearQuotaCooldownParams{}, &res); err != nil {
					return err
				}
				if outputJSON {
					return printJSON(map[string]any{
						"daemon":        true,
						"cleared":       res.Cleared,
						"previousUntil": res.PreviousUntil,
					})
				}
				if !res.Cleared {
					fmt.Fprintln(out, "No quota cooldown is active — nothing to clear.")
					return nil
				}
				fmt.Fprintf(out, "Cleared the quota cooldown (was until %s) on the running scheduler.\n", res.PreviousUntil)
				return nil
			}

			cleared, previousUntil, found, err := orchestrator.ClearQuotaCooldownOffline(workdir)
			if err != nil {
				return err
			}
			if outputJSON {
				return printJSON(map[string]any{
					"daemon":        false,
					"cleared":       cleared,
					"previousUntil": previousUntil,
					"found":         found,
				})
			}
			if !found {
				fmt.Fprintln(out, "No autonomous scheduler state found. Run 'nightgauge autonomous run' first.")
				return nil
			}
			if !cleared {
				fmt.Fprintln(out, "No quota cooldown is active — nothing to clear.")
				return nil
			}
			fmt.Fprintf(out, "Cleared the quota cooldown (was until %s) in the state file.\n", previousUntil)
			return nil
		},
	}
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output the result as JSON")
	return cmd
}

// autonomousStartCmd starts the RUNNING daemon's scheduler (#1555).
//
// The daemon has exposed autonomous.start since it had a scheduler; only the
// CLI never wired it, so starting the fleet required pressing Start in the
// extension. That made a headless caller — a script, a cron entry, a CI job, an
// agent verifying its own fix — able to observe the pipeline but not operate
// it, and it made the verification of a scheduler fix the least automated step
// in the process.
//
// Deliberately daemon-only, with no state-file fallback. There is nothing a
// file write could start: `autonomous run` is the in-process scheduler and is
// still the way to run one without a daemon. Saying that is more useful than a
// write that looks like it worked.
func autonomousStartCmd() *cobra.Command {
	var outputJSON bool

	cmd := &cobra.Command{
		Use:   "start",
		Short: "Start the running daemon's autonomous scheduler",
		Long: "Starts the autonomous scheduler inside a running daemon over IPC. Requires a daemon " +
			"(`nightgauge serve`, or the VS Code extension). To run a scheduler in this process " +
			"instead, use `nightgauge autonomous run`.",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			workdir, _ := os.Getwd()

			status, err := ipc.StartDaemonScheduler(cmd.Context(), workdir)
			var noDaemon *ipc.NoDaemonError
			if errors.As(err, &noDaemon) {
				return fmt.Errorf("no daemon is listening in %s, so there is no scheduler to start: %w\n"+
					"Start a daemon (`nightgauge serve`, or open the VS Code extension), "+
					"or run one in this process with `nightgauge autonomous run`", workdir, noDaemon.Err)
			}
			if err != nil {
				return err
			}
			if outputJSON {
				return printJSON(status)
			}
			fmt.Printf("Started the daemon's scheduler (status=%s).\n", status.Status)
			if len(status.Running) > 0 {
				fmt.Printf("Running (%d):\n", len(status.Running))
				for _, r := range status.Running {
					fmt.Printf("  #%-4d %s\n", r.Number, r.Repo)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

func autonomousStopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop the autonomous scheduler",
		Long: "Stops the running scheduler over IPC when a daemon is listening, and otherwise writes " +
			"a stop signal to the autonomous state file for the next process that reads it.",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			workdir, _ := os.Getwd()

			// Live daemon first (#1536, #1555). The scheduler keeps its state
			// in memory and never re-reads state.json, so the file write below
			// reaches a RUNNING scheduler not at all — it printed "Stop signal
			// written" while the fleet kept dispatching for another ninety
			// minutes. The file path stays for the no-daemon case, where it is
			// the only thing that can carry the signal.
			if client, dialErr := ipc.DialDaemon(cmd.Context(), workdir, daemonDialTimeout); dialErr == nil {
				defer client.Close()
				var res orchestrator.AutonomousState
				if err := client.Call(cmd.Context(), "autonomous.stop", nil, &res); err != nil {
					return err
				}
				fmt.Printf("Scheduler stopped (daemon). status=%s running=%d\n", res.Status, len(res.Running))
				return nil
			}

			statePath, err := cloneDir(orchestrator.AutonomousStatePath, workdir)
			if err != nil {
				return err
			}
			data, err := os.ReadFile(statePath)
			if os.IsNotExist(err) {
				fmt.Println("No autonomous scheduler state found.")
				return nil
			}
			if err != nil {
				return fmt.Errorf("read state: %w", err)
			}
			var state orchestrator.AutonomousState
			if err := json.Unmarshal(data, &state); err != nil {
				return fmt.Errorf("parse state: %w", err)
			}
			if state.Status != "running" && state.Status != "paused" {
				fmt.Printf("Scheduler is not running (status=%s)\n", state.Status)
				return nil
			}
			state.Status = "stopped"
			out, err := json.MarshalIndent(state, "", "  ")
			if err != nil {
				return fmt.Errorf("marshal state: %w", err)
			}
			// The state file is the checkout's (ADR-024 § 7); written
			// confined to its per-checkout directory, as the scheduler does.
			if _, err := cloneDir(func(root string) (string, error) {
				return layout.WriteCheckoutFile(root, orchestrator.AutonomousStateName, bytes.NewReader(out))
			}, workdir); err != nil {
				return fmt.Errorf("write state: %w", err)
			}
			// Say which surface answered. A state-file write is NOT a stop —
			// no scheduler is listening, so this only marks the file for
			// whatever reads it next (#1555).
			fmt.Println("No daemon is listening. Stop signal written to the state file; " +
				"it will be observed by the next process that reads it, not by a scheduler running now.")
			return nil
		},
	}
}

// --- focus command ---

func focusCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "focus",
		Short: "Manage the self-improvement focus lens",
		Long:  "Configure a focus lens that steers autonomous improvement, release-watch scoring, and continuous-improvement proposals toward a specific quality dimension.",
	}

	cmd.AddCommand(focusSetCmd(), focusShowCmd(), focusClearCmd(), focusListCmd(), focusRankCmd())
	return cmd
}

func focusSetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "set <lens>",
		Short: "Set the active focus lens",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			workdir, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("get working directory: %w", err)
			}
			m := focus.NewManager(workdir)
			s, err := m.Set(args[0], "cli")
			if err != nil {
				return err
			}
			_, lens, _ := m.Show()
			fmt.Printf("Focus set to: %s\n", s.ActiveLens)
			if lens != nil {
				fmt.Printf("Description: %s\n", lens.Description)
			}
			return nil
		},
	}
}

func focusShowCmd() *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "show",
		Short: "Display the current focus lens",
		RunE: func(cmd *cobra.Command, args []string) error {
			workdir, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("get working directory: %w", err)
			}
			m := focus.NewManager(workdir)
			s, lens, err := m.Show()
			if err != nil {
				return err
			}
			if jsonOutput {
				data, _ := json.MarshalIndent(map[string]interface{}{
					"activeLens":  s.ActiveLens,
					"description": lens.Description,
					"setAt":       s.SetAt,
					"setBy":       s.SetBy,
					"boosts":      lens.ScoringBoosts,
					"keywords":    lens.Keywords,
				}, "", "  ")
				fmt.Println(string(data))
				return nil
			}
			fmt.Printf("Active focus: %s\n", s.ActiveLens)
			fmt.Printf("Description: %s\n", lens.Description)
			if !s.SetAt.IsZero() {
				fmt.Printf("Set at: %s\n", s.SetAt.Format(time.RFC3339))
				fmt.Printf("Set by: %s\n", s.SetBy)
			}
			if len(lens.ScoringBoosts) > 0 {
				fmt.Println("Scoring boosts:")
				for dim, boost := range lens.ScoringBoosts {
					fmt.Printf("  %s: +%d\n", dim, boost)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	return cmd
}

func focusClearCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "clear",
		Short: "Reset focus to general (no bias)",
		RunE: func(cmd *cobra.Command, args []string) error {
			workdir, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("get working directory: %w", err)
			}
			m := focus.NewManager(workdir)
			if _, err := m.Clear("cli"); err != nil {
				return err
			}
			fmt.Println("Focus cleared — reverted to general (no bias)")
			return nil
		},
	}
}

func focusListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List all available focus lenses",
		RunE: func(cmd *cobra.Command, args []string) error {
			workdir, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("get working directory: %w", err)
			}
			m := focus.NewManager(workdir)
			s, _ := m.Load()
			for _, l := range m.AllLenses() {
				marker := "  "
				if l.Name == s.ActiveLens {
					marker = "▸ "
				}
				src := ""
				if l.Builtin {
					src = " (built-in)"
				} else {
					src = " (custom)"
				}
				fmt.Printf("%s%-15s %s%s\n", marker, l.Name, l.Description, src)
			}
			return nil
		},
	}
}

func focusRankCmd() *cobra.Command {
	var proposalsFile string
	var lensName string
	cmd := &cobra.Command{
		Use:          "rank",
		Short:        "Rank improvement proposals by focus lens alignment",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			data, err := os.ReadFile(proposalsFile)
			if err != nil {
				return fmt.Errorf("read proposals file: %w", err)
			}
			var proposals []focus.Proposal
			if err := json.Unmarshal(data, &proposals); err != nil {
				return fmt.Errorf("parse proposals: %w", err)
			}
			workdir, _ := os.Getwd()
			m := focus.NewManager(workdir)
			s, _ := m.Load()
			if lensName == "" {
				lensName = s.ActiveLens
			}
			lens := m.ResolveLens(lensName, s)
			result := focus.Rank(proposals, lens)
			return printJSON(result)
		},
	}
	cmd.Flags().StringVar(&proposalsFile, "proposals", "", "Path to proposals JSON file (required)")
	cmd.Flags().StringVar(&lensName, "lens", "", "Lens name (default: active lens from focus.yaml)")
	_ = cmd.MarkFlagRequired("proposals")
	return cmd
}

// --- intelligence command ---

func intelligenceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "intelligence",
		Short: "Pipeline intelligence analysis operations",
	}
	cmd.AddCommand(intelligenceLoopVerdictsCmd())
	return cmd
}

func intelligenceLoopVerdictsCmd() *cobra.Command {
	var workdir string
	var period int
	cmd := &cobra.Command{
		Use:          "loop-verdicts",
		Short:        "Analyze self-improvement loop effectiveness",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if workdir == "" {
				workdir, _ = os.Getwd()
			}
			if period <= 0 {
				period = 30
			}
			report, err := loopverdicts.Analyze(loopverdicts.AnalyzeInput{
				WorkspaceRoot: workdir,
				Period:        period,
			})
			if err != nil {
				return err
			}
			return printJSON(report)
		},
	}
	cmd.Flags().StringVar(&workdir, "workdir", "", "Workspace root (default: cwd)")
	cmd.Flags().IntVar(&period, "period", 30, "Analysis period in days")
	return cmd
}

// --- auth command ---

func authCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "auth",
		Short: "Authentication operations",
	}
	cmd.AddCommand(authCheckCmd(), authLicenseCmd(), authProviderCmd())
	return cmd
}

func containsString(values []string, expected string) bool {
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}

func authCheckCmd() *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "check",
		Short: "Validate GitHub token scopes for pipeline operations",
		Long: `Validates the configured GitHub token has the required OAuth scopes
for pipeline operations (repo, project) and reports the authenticated user and
their organisation memberships. read:org is recommended for complete private
organisation membership discovery, but is not a pipeline-blocking requirement.

Resolution methods checked in order:
  1. GITHUB_TOKEN environment variable
  2. gh CLI (gh auth token)`,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := clientFromConfig()
			if err != nil {
				if jsonOutput {
					out, _ := json.Marshal(map[string]interface{}{
						"valid": false,
						"error": err.Error(),
					})
					fmt.Println(string(out))
					return nil
				}
				return fmt.Errorf("resolve token: %w", err)
			}

			ctx := cmd.Context()
			info, err := client.CheckTokenScopes(ctx)
			if err != nil {
				if jsonOutput {
					out, _ := json.Marshal(map[string]interface{}{
						"valid": false,
						"error": err.Error(),
					})
					fmt.Println(string(out))
					return nil
				}
				return fmt.Errorf("check token scopes: %w", err)
			}

			if jsonOutput {
				out, err := json.Marshal(info)
				if err != nil {
					return fmt.Errorf("marshal result: %w", err)
				}
				fmt.Println(string(out))
				return nil
			}

			// Human-readable output
			fmt.Printf("Authenticated user : %s\n", info.Login)
			fmt.Printf("Token resolution   : %s\n", info.Resolution)
			if info.ScopesAdvertised {
				fmt.Printf("Scopes             : %s\n", strings.Join(info.Scopes, ", "))
			} else {
				fmt.Println("Scopes             : not advertised (fine-grained or App token; permissions are per repository)")
			}
			if len(info.OrgMemberships) > 0 {
				fmt.Printf("Org memberships    : %s\n", strings.Join(info.OrgMemberships, ", "))
			}
			if info.Valid {
				fmt.Println("Status             : OK — all required scopes present")
				if !containsString(info.Scopes, "read:org") {
					fmt.Println("Advisory           : read:org is absent; private organisation membership discovery may be incomplete")
				}
			} else {
				fmt.Printf("Status             : INSUFFICIENT — missing scopes: %s\n", strings.Join(info.MissingScopes, ", "))
				fmt.Println("Tip: generate a new token at https://github.com/settings/tokens with the required scopes.")
				return fmt.Errorf("token is missing required scopes: %s", strings.Join(info.MissingScopes, ", "))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (for IPC consumption)")
	return cmd
}

// modelAccuracyAlternate describes what the operator can look at INSTEAD of a
// size-accuracy tuning run.
//
// It used to name modelAccuracy unconditionally, "reported above" — but on a
// corpus where the size pair is unmeasurable the MODEL pair usually is too, and
// this repo's real corpus had zero of both. So the one line offered when the
// tool cannot tune pointed the operator at a second null (#994). Say which it
// is.
func modelAccuracyAlternate(modelAccuracy *float64) string {
	if modelAccuracy == nil {
		return "none — modelAccuracy is also unmeasurable on this corpus (no row carries " +
			"both predictedModel and actualModel). Run `nightgauge doctor` for the " +
			"corpus_calibration check."
	}
	return "modelAccuracy (reported above; not a tuning target)"
}

// --- doctor command ---

// renderDoctorHuman writes the registry-driven, severity-grouped report.
func renderDoctorHuman(w io.Writer, result doctor.DoctorResult, color bool) {
	doctor.RenderHuman(w, result, doctor.RenderOptions{Color: color, Adapters: writeAdapterRows})
}

func doctorCmd() *cobra.Command {
	var jsonOutput bool
	var adaptersFlag string
	var fixFlags doctorFixFlags
	var noInteractive bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Verify the full environment is healthy for pipeline operations",
		Long: `Checks all prerequisites for pipeline operations:
  - nightgauge binary self-check (PATH)
  - gh CLI availability
  - GitHub authentication and token validity
  - Required OAuth scopes (repo, project, read:org)
  - GitHub API rate limit
  - .nightgauge/config.yaml validity
  - Project number and owner configuration
  - Complexity model presence (nightgauge outcome init repairs it)
  - At least one usable AI coding agent (Issue #862)
  - No GitHub token or license key in tracked files under .nightgauge/

The AI-agent row answers one question: can this machine run a stage at all?
Zero usable adapters is a warning (degraded), never a hard failure — see
below.

Pass --adapters to also report PER-ADAPTER health (Issue #4031):
  - CLI binary presence + version (with the min-known-version floor)
  - SDK adapter API-key configuration / local-server model env
  - Codex MCP managed-block presence in $CODEX_HOME/config.toml
An unhealthy adapter is reported as a warning (degraded), never a hard failure.

  nightgauge doctor --adapters codex,claude --json

Findings are grouped by severity (ADR-025): blocker, warning,
housekeeping, info. Each carries a stable NGD code documented in
docs/DOCTOR.md. Output honours NO_COLOR and is plain text when not a TTY.

Exit codes:
  0  healthy — no blocker or warning (housekeeping and info never count)
  1  degraded — warnings only
  2  broken — at least one blocker; skills will halt at Phase 0

Use --json for machine-readable JSON v2 output (skills parse this format).

--fix applies remedies (ADR-025): every auto remedy, confirm remedies only
with --yes, and prints manual remedies' steps. Each applied remedy is
verified by re-running its check: FIXED only when the finding is gone.
--dry-run prints every preview and changes nothing. --only and --severity
narrow the pass. Without --fix, --only NGD036 (a code or a check ID) re-runs
just the checks that own it, plus their dependencies: the "check again" a
manual remedy names. --history prints the local fix log. Under --fix the exit
code is the state after verification, except 3 (conflict: nothing was
overwritten) and 4 (blocked: a precondition failed at apply time).

On a terminal, plain doctor is a guided repair session: live check
progress, a severity summary, then each finding with a remedy offered as
[f]ix [s]kip [d]etails [o]pen [a]ll safe [q]uit, and a before/after
report. --fix on a terminal asks before each confirm remedy. With
--json, --no-interactive, or no terminal, doctor never prompts and never
reads stdin; --fix without --yes then applies only auto remedies.`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			fixOpts, err := fixFlags.options()
			if err != nil {
				return err
			}
			if fixFlags.history {
				path, err := doctor.DefaultFixLogPath()
				if err != nil {
					return err
				}
				return runDoctorHistory(cmd.OutOrStdout(), path, jsonOutput)
			}
			workdir, _ := os.Getwd()
			cfg, cfgErr := config.Load(workdir)

			client, clientErr := clientFromConfig()
			if clientErr != nil {
				client = nil
			}

			adapters := parseAdaptersFlag(adaptersFlag)
			if len(fixOpts.Only) > 0 {
				if _, err := doctor.DefaultRegistry().Select(fixOpts.Only); err != nil {
					return err
				}
			}
			deps := doctorDeps{
				// --only re-runs just the named checks: a manual remedy's
				// "check again". Validated above, so the error cannot recur.
				scan: func(ctx context.Context) doctor.DoctorResult {
					result, _ := doctor.RunDoctorOnly(ctx, cfg, cfgErr, client, adapters, fixOpts.Only)
					return result
				},
				newFixer: func() *doctor.Fixer {
					fx, logErr := doctor.NewFixer(cfg, cfgErr, client, adapters)
					if logErr != nil {
						fmt.Fprintf(os.Stderr, "warning: the fix log is unavailable, applied remedies will not be recorded: %v\n", logErr)
					}
					return fx
				},
			}
			inv := doctorInvocation{fix: fixFlags, opts: fixOpts, json: jsonOutput, noInteractive: noInteractive}
			if code := runDoctorCommand(cmd.Context(), stdioDoctorTerm(), inv, deps); code != 0 {
				os.Exit(code)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().BoolVar(&noInteractive, "no-interactive", false, "Print the list report and never prompt, even on a terminal")
	cmd.Flags().StringVar(&adaptersFlag, "adapters", "", "Comma-separated adapters to health-check (e.g. codex,claude); 'all' checks every adapter")
	addDoctorFixFlags(cmd, &fixFlags)
	cmd.AddCommand(doctorAutomationCmd(), doctorResolveCmd())
	return cmd
}

// parseAdaptersFlag splits the --adapters value into a deduped, trimmed list.
// The sentinel "all" expands to every adapter the doctor knows how to check.
func parseAdaptersFlag(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if strings.EqualFold(raw, "all") {
		return doctor.AllAdapterNames()
	}
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

// writeAdapterSection prints the "Adapters:" header and rows, or nothing when
// --adapters was not given (#3860).
func writeAdapterSection(w io.Writer, adapters []doctor.AdapterHealth) {
	if len(adapters) == 0 {
		return
	}
	fmt.Fprintln(w, "\nAdapters:")
	writeAdapterRows(w, adapters)
}

// writeAdapterRows prints one row per adapter. The mark is ✗ for an adapter
// that is not usable and ⚠ for one that is usable but below its version floor
// (claude, which stays usable below its floor); either prints the remediation
// beneath it. Every row prints its warnings (⚠) and notes (·) beneath it.
func writeAdapterRows(w io.Writer, adapters []doctor.AdapterHealth) {
	for _, a := range adapters {
		status := "✓"
		switch {
		case !a.OK:
			status = "✗"
		case !a.VersionOK:
			status = "⚠"
		}
		fmt.Fprintf(w, "  %s  %-14s  %s\n", status, a.Adapter, renderAdapterDetail(a))
		if a.Mcp != nil {
			mcpState := "config.toml missing"
			if a.Mcp.ConfigPresent {
				mcpState = "config.toml present"
				if a.Mcp.ManagedBlock {
					mcpState += ", MCP managed block present"
				} else {
					mcpState += ", no MCP managed block"
				}
			}
			fmt.Fprintf(w, "        mcp: %s (%s)\n", mcpState, a.Mcp.ConfigPath)
		}
		if a.OpenCode != nil {
			for _, ep := range a.OpenCode.Endpoints {
				fmt.Fprintf(w, "        endpoint %s\n", renderOpenCodeEndpointRow(ep))
			}
		}
		writeAdapterAuth(w, a.Auth)
		if status != "✓" && a.Remediation != "" {
			fmt.Fprintf(w, "        → %s\n", a.Remediation)
		}
		for _, warning := range a.Warnings {
			fmt.Fprintf(w, "        ⚠ %s\n", warning)
		}
		for _, note := range a.Notes {
			fmt.Fprintf(w, "        · %s\n", note)
		}
	}
}

// renderOpenCodeEndpointRow is one endpoint's readiness line (#1678, AC6): id,
// kind, reachable, whether the model is loaded, its declared slots, and the
// slots a running scheduler holds on it (#1679). It
// never prints the endpoint's base_url, which the row never receives in the
// first place — OpenCodeEndpointReadiness carries none.
func renderOpenCodeEndpointRow(ep adapters.OpenCodeEndpointReadiness) string {
	loaded := "unknown"
	if ep.Loaded != nil {
		loaded = "no"
		if *ep.Loaded {
			loaded = "yes"
		}
	}
	slots := "not declared"
	if ep.Slots > 0 {
		slots = strconv.Itoa(ep.Slots)
	}
	line := fmt.Sprintf("%s (%s): reachable=%v model_loaded=%s slots=%s", ep.Endpoint, ep.Kind, ep.Reachable, loaded, slots)
	if ep.SlotsInUse != nil {
		line += fmt.Sprintf(" in_use=%d", *ep.SlotsInUse)
	}
	if ep.Problem != "" {
		line += "\n          ✗ " + ep.Problem
	}
	if ep.Warning != "" {
		line += "\n          ⚠ " + ep.Warning
	}
	return line
}

// renderAdapterDetail builds the one-line human summary for an adapter row.
func renderAdapterDetail(a doctor.AdapterHealth) string {
	switch a.Kind {
	case "cli":
		if a.OpenCode != nil && !a.OpenCode.Enabled {
			return "experimental adapter, not enabled"
		}
		if !a.Installed {
			// The row's own cause: a refused pin or machine config is not a
			// binary missing from PATH (#1741).
			return a.Problem()
		}
		v := a.Version
		if v == "" {
			v = "unknown version"
		}
		if a.MinVersion != "" && !a.VersionOK {
			return fmt.Sprintf("%s %s (below min %s)", a.Binary, v, a.MinVersion)
		}
		return fmt.Sprintf("%s %s", a.Binary, v)
	case "sdk":
		if a.Installed {
			return "API key configured"
		}
		return "API key not set"
	default:
		if a.OK {
			return "ready"
		}
		return "not ready"
	}
}

// --- knowledge helpers (migrated to internal/knowledge; kept here only while
//     referenced by legacy tests) ---

func knowledgePruneEmptyCmd() *cobra.Command {
	var (
		issueNumber int
		jsonOutput  bool
	)

	cmd := &cobra.Command{
		Use:   "prune-empty",
		Short: "Remove knowledge directories that contain only boilerplate content",
		Long: `Walks .nightgauge/knowledge and removes issue-scoped directories
whose .md files contain no substantive content (fewer than 30 non-boilerplate characters).

Boilerplate is defined as: HTML comments, empty table rows, headings-only,
status checkboxes, and whitespace. Content is substantive when ≥30 characters
remain after stripping these patterns.

Use --issue to target a single issue's directory. Omit for a global prune.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			repoRoot, err := gitRepoRoot()
			if err != nil {
				return fmt.Errorf("not in a git repository: %w", err)
			}

			knowledgeRoot := filepath.Join(repoRoot, ".nightgauge", "knowledge")
			pruned, err := pruneEmptyKnowledge(knowledgeRoot, issueNumber)
			if err != nil {
				return fmt.Errorf("prune-empty: %w", err)
			}

			if jsonOutput {
				return printJSON(map[string]interface{}{
					"pruned": pruned,
				})
			}

			if len(pruned) == 0 {
				fmt.Println("No empty knowledge directories found.")
			} else {
				fmt.Printf("Pruned %d director(ies):\n", len(pruned))
				for _, p := range pruned {
					fmt.Printf("  - %s\n", p)
				}
			}
			return nil
		},
	}

	cmd.Flags().IntVar(&issueNumber, "issue", 0, "Prune only directories for this issue number (0 = prune all)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON")
	return cmd
}

// pruneEmptyKnowledge removes issue-scoped knowledge directories whose .md
// files are all boilerplate. When issueNumber > 0 only that issue's directory
// is considered. Returns relative paths of removed directories.
func pruneEmptyKnowledge(knowledgeRoot string, issueNumber int) ([]string, error) {
	pruned := []string{}

	categoryEntries, err := os.ReadDir(knowledgeRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return pruned, nil
		}
		return nil, err
	}

	issuePrefix := ""
	if issueNumber > 0 {
		issuePrefix = fmt.Sprintf("%d-", issueNumber)
	}

	for _, categoryEntry := range categoryEntries {
		if !categoryEntry.IsDir() {
			continue
		}
		categoryPath := filepath.Join(knowledgeRoot, categoryEntry.Name())
		issueDirEntries, err := os.ReadDir(categoryPath)
		if err != nil {
			continue
		}

		for _, issueDirEntry := range issueDirEntries {
			if !issueDirEntry.IsDir() {
				continue
			}
			dirName := issueDirEntry.Name()
			// When filtering by issue, skip directories that don't match the prefix.
			if issuePrefix != "" && !strings.HasPrefix(dirName, issuePrefix) {
				continue
			}

			issueDirPath := filepath.Join(categoryPath, dirName)
			substantive, err := dirHasSubstantiveContent(issueDirPath)
			if err != nil {
				continue
			}
			if !substantive {
				rel, err := filepath.Rel(filepath.Dir(filepath.Dir(knowledgeRoot)), issueDirPath)
				if err != nil {
					rel = issueDirPath
				}
				if removeErr := os.RemoveAll(issueDirPath); removeErr == nil {
					pruned = append(pruned, rel)
				}
			}
		}
	}
	return pruned, nil
}

// dirHasSubstantiveContent returns true if any .md file in the directory has
// substantive content (≥30 characters after stripping boilerplate).
func dirHasSubstantiveContent(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		if knowledgeContentIsSubstantive(string(data)) {
			return true, nil
		}
	}
	return false, nil
}

// knowledgeContentIsSubstantive mirrors KnowledgeService.contentIsSubstantive()
// from the TypeScript SDK. Content is substantive when ≥30 non-boilerplate
// characters remain after stripping HTML comments, headings, empty table rows,
// status checkboxes, and collapsing whitespace.
func knowledgeContentIsSubstantive(content string) bool {
	// Strip HTML comments
	htmlCommentRe := regexp.MustCompile(`(?s)<!--.*?-->`)
	stripped := htmlCommentRe.ReplaceAllString(content, "")

	// Strip headings
	headingRe := regexp.MustCompile(`(?m)^#+\s.*$`)
	stripped = headingRe.ReplaceAllString(stripped, "")

	// Strip empty table rows (lines containing only pipes, dashes, spaces)
	tableRowRe := regexp.MustCompile(`(?m)^\|[\s\|\-]*\|$`)
	stripped = tableRowRe.ReplaceAllString(stripped, "")

	// Strip status checkboxes
	checkboxRe := regexp.MustCompile(`(?m)^- \[.\].*$`)
	stripped = checkboxRe.ReplaceAllString(stripped, "")

	// Collapse whitespace
	wsRe := regexp.MustCompile(`\s+`)
	stripped = strings.TrimSpace(wsRe.ReplaceAllString(stripped, " "))

	return len(stripped) >= 30
}

// gitRepoRoot returns the root of the git repository containing the cwd.
func gitRepoRoot() (string, error) {
	// Walk up from cwd to find .git
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, statErr := os.Stat(filepath.Join(dir, ".git")); statErr == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", fmt.Errorf("no .git directory found")
}

// --- scan command ---

func scanCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Codebase scanners (dependencies, etc.)",
		Long:  `Deterministic codebase scanners. Replaces ad-hoc bash + jq audit chains in skills with a single binary call that emits a stable JSON schema.`,
	}
	cmd.AddCommand(scanDepsCmd())
	cmd.AddCommand(scanEcosystemCmd())
	cmd.AddCommand(scanTestCmdCmd())
	cmd.AddCommand(scanSecretsCmd())
	cmd.AddCommand(scanDiffSecretsCmd())
	cmd.AddCommand(scanDebtCmd())
	cmd.AddCommand(scanTestsCmd())
	cmd.AddCommand(scanToolingCmd())
	return cmd
}

func scanDepsCmd() *cobra.Command {
	var (
		jsonOutput   bool
		workdir      string
		ecosystems   []string
		includeVulns bool
	)
	cmd := &cobra.Command{
		Use:   "deps",
		Short: "Scan project dependencies for vulnerabilities and outdated versions",
		Long: `Run per-ecosystem audit and outdated checks across nodejs, python, go, and rust.

Auto-detects ecosystems present in --workdir (package.json, requirements.txt /
pyproject.toml, go.mod, Cargo.toml). Tools that are not on PATH are recorded as
unavailable rather than causing a failure — the verb is non-fatal by design so
skills can rely on a populated JSON shape.

Schema version 1 — field names (ecosystems, vulnerabilities, outdated, totals,
warnings) are stable. Skills parse output via jq paths; any breaking change
requires bumping v.

Exit codes:
  0  scan completed (vulnerabilities may be present — counts, not gates)
  1  every requested ecosystem reported unavailable tooling (warning)
  2  hard error (invalid --ecosystems value, internal failure)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := scan.RunDepScan(cmd.Context(), scan.Options{
				Workdir:      workdir,
				Ecosystems:   ecosystems,
				IncludeVulns: includeVulns,
			})
			if err != nil {
				return err
			}

			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printScanDepsHuman(result)
			}

			anyDetected := false
			anyAvailable := false
			for _, e := range result.Ecosystems {
				if e.Detected {
					anyDetected = true
				}
				if e.Available {
					anyAvailable = true
				}
			}
			if anyDetected && !anyAvailable {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Directory to scan (default: current working directory)")
	cmd.Flags().StringSliceVar(&ecosystems, "ecosystems", nil, "Comma-separated subset (default: auto-detect all). Supported: nodejs,python,go,rust")
	cmd.Flags().BoolVar(&includeVulns, "include-vulns", true, "Run vulnerability audit step (set false to skip; outdated still runs)")
	return cmd
}

// printScanDepsHuman renders the scan result in a compact human-readable form.
func printScanDepsHuman(r *scan.DepScanResult) {
	fmt.Printf("nightgauge scan deps — schema v%d\n", r.V)
	fmt.Printf("workdir: %s\n\n", r.Workdir)
	for _, name := range []string{"nodejs", "python", "go", "rust"} {
		e := r.Ecosystems[name]
		status := "—"
		switch {
		case !e.Detected:
			status = "not detected"
		case !e.Available:
			status = "tool unavailable"
		default:
			status = "scanned"
		}
		fmt.Printf("  %-7s  %s\n", name, status)
		if e.Vulnerabilities != nil {
			fmt.Printf("           vulns: critical=%d high=%d moderate=%d low=%d\n",
				e.Vulnerabilities.Critical, e.Vulnerabilities.High,
				e.Vulnerabilities.Moderate, e.Vulnerabilities.Low)
		}
		if e.Detected {
			fmt.Printf("           outdated: %d\n", e.Outdated)
		}
		for _, errMsg := range e.Errors {
			fmt.Printf("           ! %s\n", errMsg)
		}
	}
	fmt.Printf("\ntotals: critical=%d high=%d moderate=%d low=%d outdated=%d\n",
		r.Totals.Critical, r.Totals.High, r.Totals.Moderate, r.Totals.Low, r.Totals.Outdated)
}

func scanEcosystemCmd() *cobra.Command {
	var (
		jsonOutput bool
		workdir    string
	)
	cmd := &cobra.Command{
		Use:   "ecosystem",
		Short: "Detect language ecosystems and monorepo structure in a workdir",
		Long: `Detect which language ecosystems (nodejs, python, go, rust, java) are present
in --workdir and whether the project is a monorepo (npm/yarn/pnpm workspaces,
Cargo workspace, go.work). Replaces the bash + jq Phase 0.2/0.3 file-existence
chain duplicated across health-check, security-audit, refactor-rewrite, and
dep-modernize (audit row B1).

Schema version 1 — field names (v, ecosystems, is_monorepo, monorepo_kind,
packages, lockfile, lockfiles, warnings) are stable. Skills parse output via
jq paths; any breaking change requires bumping v.

The verb is non-fatal by design — malformed manifests and unparseable
workspace declarations are recorded in warnings[] rather than causing the scan
to fail.

Exit codes:
  0  scan completed
  2  hard error (e.g. unresolvable workdir, internal failure)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := scan.RunEcosystemScan(cmd.Context(), scan.EcosystemOptions{
				Workdir: workdir,
			})
			if err != nil {
				return err
			}

			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printScanEcosystemHuman(result)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Directory to scan (default: current working directory)")
	return cmd
}

// printScanEcosystemHuman renders the ecosystem-scan result in a compact
// human-readable form mirroring the scan deps layout.
func printScanEcosystemHuman(r *scan.EcosystemScanResult) {
	fmt.Printf("nightgauge scan ecosystem — schema v%d\n", r.V)
	fmt.Printf("workdir: %s\n\n", r.Workdir)
	if len(r.Ecosystems) == 0 {
		fmt.Println("  ecosystems: (none detected)")
	} else {
		fmt.Printf("  ecosystems: %s\n", strings.Join(r.Ecosystems, ", "))
	}
	if r.IsMonorepo {
		fmt.Printf("  monorepo:   %s\n", r.MonorepoKind)
		if len(r.Packages) > 0 {
			fmt.Printf("  packages:   %s\n", strings.Join(r.Packages, ", "))
		}
	} else {
		fmt.Println("  monorepo:   no")
	}
	hasLockfile := false
	for _, lf := range r.Lockfiles {
		if lf != "" {
			hasLockfile = true
			break
		}
	}
	if hasLockfile {
		fmt.Println("  lockfiles:")
		for _, name := range []string{"nodejs", "python", "go", "rust", "java"} {
			if lf := r.Lockfiles[name]; lf != "" {
				fmt.Printf("    %-7s %s\n", name, lf)
			}
		}
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
}

func scanTestCmdCmd() *cobra.Command {
	var (
		jsonOutput bool
		workdir    string
	)
	cmd := &cobra.Command{
		Use:   "testcmd",
		Short: "Select a repo's declared test command, preferring it over an inferred framework binary",
		Long: `Determine the test command --workdir declares, in this precedence order:

  1. nodejs:  package.json "scripts.test" (command: "<pm> test", pm chosen
              from the detected lockfile — npm/yarn/pnpm/bun)
  2. python:  pyproject.toml "[tool.poetry.scripts]" test entry
              ("poetry run test"), then a configured tox environment ("tox")
  3. Makefile "test:" target ("make test"), any ecosystem
  4. go:      "go test ./..." when go.mod is present
  5. framework fallback: the framework detected from dependencies (nodejs
     playwright/cypress/vitest/jest/mocha, or python pytest), invoked
     directly (e.g. "npx vitest")

Framework detection (field "framework") is retained for output parsing and
targeted reruns only — it is never used to choose the entrypoint when a
declared command (source != "framework_fallback") exists (Issue #221).

Schema version 1 — field names (v, workdir, command, source, package_manager,
framework, warnings) are stable. Skills parse output via jq paths; any
breaking change requires bumping v.

The verb is non-fatal by design — unreadable/malformed manifests are recorded
in warnings[] rather than causing the scan to fail.

Exit codes:
  0  scan completed
  2  hard error (e.g. unresolvable workdir, internal failure)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := scan.SelectTestCommand(cmd.Context(), scan.TestCommandOptions{
				Workdir: workdir,
			})
			if err != nil {
				return err
			}

			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printScanTestCmdHuman(result)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Directory to scan (default: current working directory)")
	return cmd
}

// printScanTestCmdHuman renders the test-command-selection result in a
// compact human-readable form mirroring the scan ecosystem layout.
func printScanTestCmdHuman(r *scan.TestCommandResult) {
	fmt.Printf("nightgauge scan testcmd — schema v%d\n", r.V)
	fmt.Printf("workdir: %s\n\n", r.Workdir)
	if r.Command == "" {
		fmt.Println("  command: (none determined)")
	} else {
		fmt.Printf("  command: %s\n", r.Command)
		fmt.Printf("  source:  %s\n", r.Source)
	}
	if r.PackageManager != "" {
		fmt.Printf("  package_manager: %s\n", r.PackageManager)
	}
	if r.Framework != "" {
		fmt.Printf("  framework: %s\n", r.Framework)
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
}

func scanDiffSecretsCmd() *cobra.Command {
	var (
		jsonOutput bool
		workdir    string
		base       string
	)
	cmd := &cobra.Command{
		Use:   "diff-secrets",
		Short: "Scan the files changed since --base for secret patterns (gating)",
		Long: `Scan the files in 'git diff --name-only <base>...HEAD' for the four
critical and five warning secret patterns of pr-create Step 2.5.3, which
calls this verb. The orchestrator can re-run the same check after a fix.

Paths under .nightgauge/ or dist/, or inside any node_modules/ directory, are
skipped, as are deleted files and binaries. Contents are read from the HEAD
commit, never the working tree. Patterns are case-insensitive. A
hit is dropped when its 'path:line:content' matches the false-positive filter,
so a file whose path contains test, mock, example or sample is effectively
unscanned. A changed file that cannot be read is a hard error. Counts are matching
lines per pattern. Output is deterministic and never contains file content.

Schema version 1: v, base, head_sha, files_scanned, critical, warnings,
files[] {path, critical, warnings, findings[] {severity, pattern, count, lines}}.

Exit codes:
  0  no critical finding (warnings may be present)
  1  one or more critical findings (JSON still printed)
  2  hard error (not a git repository, base ref does not resolve)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := scan.RunDiffSecretsScan(cmd.Context(), scan.DiffSecretsOptions{
				Workdir: workdir,
				Base:    base,
			})
			if err != nil {
				return err
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					return fmt.Errorf("encode JSON: %w", err)
				}
			} else {
				fmt.Printf("diff-secrets: %d file(s) vs %s — critical=%d warnings=%d\n",
					result.FilesScanned, result.Base, result.Critical, result.Warnings)
				for _, f := range result.Files {
					for _, fd := range f.Findings {
						fmt.Printf("  %s %s lines=%v: %s\n", strings.ToUpper(fd.Severity), f.Path, fd.Lines, fd.Pattern)
					}
				}
			}
			if result.Critical > 0 {
				return verdictExit{code: 1}
			}
			return nil
		},
	}
	markCouldNotRunExit(cmd)
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Repository to scan (default: current working directory)")
	cmd.Flags().StringVar(&base, "base", "", "Base ref; the scanned set is <base>...HEAD (required)")
	return cmd
}

func scanSecretsCmd() *cobra.Command {
	var (
		jsonOutput bool
		workdir    string
	)
	cmd := &cobra.Command{
		Use:   "secrets",
		Short: "Scan a workdir for hard-coded secret patterns",
		Long: `Scan --workdir for the six fixed secret patterns codified in the
security-audit skill (audit row B41): generic key/value secrets, PEM private
key headers, AWS access keys, JWT/bearer tokens, embedded connection strings,
and committed .env files. Replaces the inline grep+wc -l chains in
security-audit Phase 2.2 with a single binary call emitting a stable JSON
schema.

Schema version 1 — field names (v, workdir, patterns, total, warnings) and
the six pattern keys (generic_kv, pem_private_key, aws_access_key,
jwt_bearer, connection_string, dotenv_files) are stable. Skills parse output
via fixed jq paths; any breaking change requires bumping v.

Counts are line-based (each pattern increments at most once per matching
line, mirroring 'grep -rn ... | wc -l' behavior) so scoring rubrics
calibrated against the prior implementation remain valid.

The verb is non-fatal by design — unreadable files and oversize-skips are
recorded in warnings[] rather than causing the scan to fail. Detection is
pure regex over file content; no subprocess, no network.

Excluded directories (pruned at walk time): .git, node_modules, vendor,
dist, build, coverage. Files larger than 5 MiB are skipped with a warning.

Exit codes:
  0  scan completed (matches may be present — counts, not gates)
  2  hard error (e.g. unresolvable workdir, internal failure)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := scan.RunSecretsScan(cmd.Context(), scan.SecretsOptions{
				Workdir: workdir,
			})
			if err != nil {
				return err
			}

			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printScanSecretsHuman(result)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Directory to scan (default: current working directory)")
	return cmd
}

// printScanSecretsHuman renders the secret-scan result in a compact
// human-readable form mirroring the scan ecosystem layout.
func printScanSecretsHuman(r *scan.SecretsScanResult) {
	fmt.Printf("nightgauge scan secrets — schema v%d\n", r.V)
	fmt.Printf("workdir: %s\n\n", r.Workdir)
	patternLabels := []struct{ key, label string }{
		{"generic_kv", "generic key/value"},
		{"pem_private_key", "PEM private key"},
		{"aws_access_key", "AWS access key"},
		{"jwt_bearer", "JWT / bearer token"},
		{"connection_string", "connection string"},
		{"dotenv_files", "committed .env files"},
	}
	for _, p := range patternLabels {
		fmt.Printf("  %-20s %d\n", p.label, r.Patterns[p.key])
	}
	fmt.Printf("\ntotal: %d\n", r.Total)
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
}

func scanDebtCmd() *cobra.Command {
	var (
		jsonOutput bool
		workdir    string
	)
	cmd := &cobra.Command{
		Use:   "debt",
		Short: "Count TODO/FIXME/HACK/XXX debt markers in source files",
		Long: `Walk --workdir counting TODO/FIXME/HACK/XXX comment markers in files
matching the source-extension allowlist (.ts, .tsx, .js, .jsx, .py, .go,
.rs, .java, .kt). Replaces the inline grep + awk chain in health-check
Phase 3.1 and the equivalent pass in refactor-rewrite Phase 2.2 (audit
row B5).

Counts are line-based — each marker increments at most once per matching
line, mirroring 'grep -cE TODO|FIXME|HACK|XXX file | awk' behavior. Word
boundaries are enforced (\bTODO\b) so 'TODOIST' does not match TODO; the
underlying rubric tolerances (e.g. <5 markers → 90-100, >100 → 0-29) are
wide enough that this slight tightening keeps scoring calibrated.

Schema version 1 — field names (v, workdir, markers, files, warnings) and
marker keys (todo, fixme, hack, xxx, total) are stable. Skills parse output
via fixed jq paths; any breaking change requires bumping v.

Excluded directories (pruned at walk time): .git, node_modules, vendor,
dist, build, coverage. Files larger than 5 MiB are skipped with a warning.

Exit codes:
  0  scan completed
  2  hard error (e.g. unresolvable workdir, internal failure)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := scan.RunDebtScan(cmd.Context(), scan.DebtOptions{
				Workdir: workdir,
			})
			if err != nil {
				return err
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printScanDebtHuman(result)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Directory to scan (default: current working directory)")
	return cmd
}

func printScanDebtHuman(r *scan.DebtScanResult) {
	fmt.Printf("nightgauge scan debt — schema v%d\n", r.V)
	fmt.Printf("workdir: %s\n\n", r.Workdir)
	fmt.Printf("  todo:   %d\n", r.Markers.TODO)
	fmt.Printf("  fixme:  %d\n", r.Markers.FIXME)
	fmt.Printf("  hack:   %d\n", r.Markers.HACK)
	fmt.Printf("  xxx:    %d\n", r.Markers.XXX)
	fmt.Printf("\ntotal: %d (across %d source files)\n", r.Markers.Total, r.Files)
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
}

func scanTestsCmd() *cobra.Command {
	var (
		jsonOutput bool
		workdir    string
	)
	cmd := &cobra.Command{
		Use:   "tests",
		Short: "Count test files vs source files and report the test-to-source ratio",
		Long: `Walk --workdir counting test files (matching *.test.*, *.spec.*,
*_test.*, test_*) versus source files (same extension allowlist, minus
test files). Pure path classification — no file-content reads.

Replaces the parallel-Glob test/source counting in health-check Phase 2.2
and the equivalent inline pass in refactor-rewrite Phase 2.1 (audit
row B5).

Schema version 1 — field names (v, workdir, source_files, test_files,
test_to_source_ratio, warnings) are stable. Skills parse output via fixed
jq paths; any breaking change requires bumping v.

The ratio is float64 — 0 when source_files=0 (explicit zero-source guard,
not NaN). A test file is NEVER also counted as a source file.

Excluded directories (pruned at walk time): .git, node_modules, vendor,
dist, build, coverage.

Exit codes:
  0  scan completed
  2  hard error (e.g. unresolvable workdir, internal failure)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := scan.RunTestsScan(cmd.Context(), scan.TestsOptions{
				Workdir: workdir,
			})
			if err != nil {
				return err
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printScanTestsHuman(result)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Directory to scan (default: current working directory)")
	return cmd
}

func printScanTestsHuman(r *scan.TestsScanResult) {
	fmt.Printf("nightgauge scan tests — schema v%d\n", r.V)
	fmt.Printf("workdir: %s\n\n", r.Workdir)
	fmt.Printf("  source files: %d\n", r.SourceFiles)
	fmt.Printf("  test files:   %d\n", r.TestFiles)
	fmt.Printf("  ratio:        %.3f\n", r.TestToSourceRatio)
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
}

func scanToolingCmd() *cobra.Command {
	var (
		jsonOutput bool
		workdir    string
	)
	cmd := &cobra.Command{
		Use:   "tooling",
		Short: "Probe for linter and formatter config files at the workdir root",
		Long: `Stat-probe --workdir for the canonical linter config files
(.eslintrc*, ruff.toml, .golangci.yml, clippy.toml, .flake8, .pylintrc,
checkstyle.xml) and formatter config files (.prettierrc*, .editorconfig).
Additionally, read pyproject.toml when present and detect the
[tool.ruff] / [tool.black] / [tool.ruff.format] sections — mirroring the
health-check Phase 3.2 and refactor-rewrite Phase 2.2 grep chains
(audit row B5).

Schema version 1 — field names (v, workdir, linters, formatters,
linter_present, formatter_present, warnings) and the linter/formatter
keys are stable. All map keys are pre-populated even when false so
consumer jq paths never resolve to null.

Linter keys: eslint, ruff, golangci, clippy, flake8, pylint, checkstyle.
Formatter keys: prettier, editorconfig, black, ruff_format.

Probes are O(linterCount + formatterCount) stat calls plus one bounded
pyproject.toml read (capped at 1 MiB). No directory walk.

Exit codes:
  0  scan completed
  2  hard error (e.g. unresolvable workdir, internal failure)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := scan.RunToolingScan(cmd.Context(), scan.ToolingOptions{
				Workdir: workdir,
			})
			if err != nil {
				return err
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printScanToolingHuman(result)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Directory to probe (default: current working directory)")
	return cmd
}

func printScanToolingHuman(r *scan.ToolingScanResult) {
	fmt.Printf("nightgauge scan tooling — schema v%d\n", r.V)
	fmt.Printf("workdir: %s\n\n", r.Workdir)
	fmt.Println("  linters:")
	for _, k := range []string{"eslint", "ruff", "golangci", "clippy", "flake8", "pylint", "checkstyle"} {
		fmt.Printf("    %-12s %v\n", k, r.Linters[k])
	}
	fmt.Println("  formatters:")
	for _, k := range []string{"prettier", "editorconfig", "black", "ruff_format"} {
		fmt.Printf("    %-12s %v\n", k, r.Formatters[k])
	}
	fmt.Printf("\nlinter_present:    %v\n", r.LinterPresent)
	fmt.Printf("formatter_present: %v\n", r.FormatterPresent)
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
}

// --- pipeline command ---

func pipelineCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pipeline",
		Short: "Pipeline history operations (aggregate)",
		Long: `Deterministic readers over ` + layout.PipelineStateDisplay() + `/history. Replaces the
inline-Python aggregators duplicated across the pipeline-audit, pipeline-health,
retro, and continuous-improvement skills with a single Go verb that emits a
stable JSON schema (audit row B2).`,
	}
	cmd.AddCommand(pipelineAggregateCmd())
	cmd.AddCommand(pipelineBatchFailuresCmd())
	cmd.AddCommand(pipelineBackfillCmd())
	cmd.AddCommand(pipelineRepairHistoryCmd())
	return cmd
}

// pipelineBatchFailuresCmd extracts pipeline failure rows from
// batch-state.json AND history JSONL files, plus a context-files fallback.
// Replaces the inline-Python parsers in retro Phases 2.1, 2.2, and 2.4
// (audit row B29).
//
// Exit codes:
//
//	0 — extract completed (zero rows is not an error)
//	2 — hard error (invalid flag value, internal failure)
func pipelineBatchFailuresCmd() *cobra.Command {
	var (
		issue       int
		since       string
		allFailures bool
		workdir     string
		jsonOutput  bool
	)
	cmd := &cobra.Command{
		Use:   "batch-failures",
		Short: "Extract pipeline failure rows from batch-state and history JSONL",
		Long: `Reads ` + layout.CheckoutDisplay(layout.CheckoutBatchState) + ` AND
` + layout.PipelineStateDisplay() + `/history/*.jsonl, emitting a stable JSON output that
unifies failure rows from both sources plus a context-files fallback. Replaces
~150 lines of inline Python in retro Phases 2.1, 2.2, and 2.4 (audit row B29).

Output schema is stable v1 — field names locked after first merge; additive
fields allowed. Missing input files are NOT errors (zero-row inputs).

Exit codes:
  0  extract completed
  2  hard error (invalid flag value, internal failure)`,
		Example: `  nightgauge pipeline batch-failures --json
  nightgauge pipeline batch-failures --since 2026-04-01 --json
  nightgauge pipeline batch-failures --issue 3087 --json
  nightgauge pipeline batch-failures --all-failures --json`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if since != "" && !isYYYYMMDD(since) {
				return fmt.Errorf("--since must be YYYY-MM-DD (got %q)", since)
			}
			result, err := batchfailures.Extract(batchfailures.Options{
				Workdir:     workdir,
				Issue:       issue,
				Since:       since,
				AllFailures: allFailures,
			})
			if err != nil {
				return err
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
				return nil
			}
			printPipelineBatchFailuresHuman(&result)
			return nil
		},
	}
	cmd.Flags().IntVar(&issue, "issue", 0, "Filter to a single issue number (0 = all)")
	cmd.Flags().StringVar(&since, "since", "", "Lower bound YYYY-MM-DD (history filename pre-filter)")
	cmd.Flags().BoolVar(&allFailures, "all-failures", false, "Disable --since filter for history (collect all failures regardless of date)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Project root (default: current working directory)")
	return cmd
}

func printPipelineBatchFailuresHuman(r *batchfailures.Result) {
	fmt.Printf("nightgauge pipeline batch-failures — schema v%d\n", r.V)
	if r.Batch != nil {
		fmt.Printf("batch: status=%s issues=%d\n", r.Batch.BatchStatus, r.Batch.TotalIssues)
	} else {
		fmt.Println("batch: (no batch-state.json)")
	}
	fmt.Printf("batch_failures=%d  history_failures=%d  context_failures=%d  skipped_records=%d\n",
		len(r.BatchFailures), len(r.HistoryFailures), len(r.ContextFailures), r.SkippedRecords)
	for _, f := range r.BatchFailures {
		fmt.Printf("  [batch]   #%d %s — %s (%d failed stages)\n",
			f.IssueNumber, f.Title, f.Status, len(f.FailedStages))
	}
	for _, f := range r.HistoryFailures {
		fmt.Printf("  [history] #%d %s — %s ($%.4f)\n",
			f.IssueNumber, f.Title, f.Outcome, f.EstimatedCostUSD)
	}
	for _, f := range r.ContextFailures {
		fmt.Printf("  [context] #%d has_dev=%v — %s\n",
			f.IssueNumber, f.HasDevContext, f.InferredFailure)
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
}

func pipelineAggregateCmd() *cobra.Command {
	var (
		runs       int
		since      string
		until      string
		issue      int
		adapter    string
		include    string
		jsonOutput bool
		workdir    string
	)
	cmd := &cobra.Command{
		Use:   "aggregate",
		Short: "Aggregate per-stage and per-run metrics from JSONL history",
		Long: `Aggregate per-stage durations, token counts, model usage, and per-run cost
metrics from ` + layout.PipelineStateDisplay() + `/history/YYYY-MM-DD.jsonl. Replaces the
~300 lines of inline-Python aggregation in skills/nightgauge-pipeline-audit
(audit row B2). Output schema is stable v1 — field names locked after first
merge; additive fields allowed.

The --include flag accepts a comma-separated list of optional analysis blocks.
Currently only "analysis" is recognized (size-accuracy + weekly-trend block,
matching the audit skill's Issue #1591 logic). Unknown values produce a warning
in the output rather than an error — forward-compatible for future blocks like
"signals" or "gates".

The --adapter flag scopes each stage's adapter_usage breakdown to a single
adapter name (empty = all); it does not exclude whole runs since one run can
span multiple adapters across its stages.

Exit codes:
  0  aggregate completed (zero records is not an error)
  1  history directory missing AND --workdir was explicit
  2  hard error (invalid flag value, internal failure)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			includeAnalysis := false
			extraWarnings := []string{}
			if include != "" {
				for _, tok := range strings.Split(include, ",") {
					tok = strings.TrimSpace(tok)
					switch tok {
					case "":
						continue
					case "analysis":
						includeAnalysis = true
					default:
						extraWarnings = append(extraWarnings,
							fmt.Sprintf("unknown --include value %q (ignored)", tok))
					}
				}
			}

			records, err := pipeline.LoadHistory(workdir, since, until, 0)
			if err != nil {
				return err
			}

			result, warnings := pipeline.Aggregate(records, pipeline.Options{
				Runs:            runs,
				Since:           since,
				Until:           until,
				Issue:           issue,
				Adapter:         adapter,
				IncludeAnalysis: includeAnalysis,
			})
			if len(extraWarnings) > 0 {
				result.Warnings = append(result.Warnings, extraWarnings...)
			}
			if len(warnings) > 0 {
				result.Warnings = append(result.Warnings, warnings...)
			}

			// Layer the additive knowledge roll-up (Issue #3592, ADR-006).
			// A missing knowledge-events.jsonl leaves the zero-valued aggregate
			// in place; only hard errors are surfaced as warnings.
			kwRoot := workdir
			if kwRoot == "" {
				if cwd, err := os.Getwd(); err == nil {
					kwRoot = cwd
				}
			}
			if kAgg, kErr := pipeline.AggregateKnowledge(kwRoot); kErr != nil {
				result.Warnings = append(result.Warnings, fmt.Sprintf("knowledge aggregate: %v", kErr))
			} else {
				result.Knowledge = kAgg
			}

			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printPipelineAggregateHuman(&result)
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&runs, "runs", 0, "Limit to last N runs (0 = unbounded)")
	cmd.Flags().StringVar(&since, "since", "", "Lower bound YYYY-MM-DD (filename pre-filter)")
	cmd.Flags().StringVar(&until, "until", "", "Upper bound YYYY-MM-DD (forward-compat)")
	cmd.Flags().IntVar(&issue, "issue", 0, "Filter to a single issue number (0 = all)")
	cmd.Flags().StringVar(&adapter, "adapter", "", "Filter the per-stage adapter_usage breakdown to a single adapter (empty = all)")
	cmd.Flags().StringVar(&include, "include", "", "Optional analysis blocks (comma-separated). Currently: analysis")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "History root (default: current working directory)")
	return cmd
}

func printPipelineAggregateHuman(r *pipeline.Result) {
	fmt.Printf("nightgauge pipeline aggregate — schema v%d\n", r.V)
	fmt.Printf("runs analyzed: %d", r.RunsAnalyzed)
	if r.DateFrom != "" {
		fmt.Printf(" (%s..%s)", r.DateFrom, r.DateTo)
	}
	fmt.Println()
	if r.Filters.Runs > 0 || r.Filters.Since != "" || r.Filters.Until != "" || r.Filters.Issue > 0 || r.Filters.Adapter != "" {
		fmt.Printf("filters: runs=%d since=%q until=%q issue=%d adapter=%q\n",
			r.Filters.Runs, r.Filters.Since, r.Filters.Until, r.Filters.Issue, r.Filters.Adapter)
	}
	fmt.Println()
	fmt.Printf("  %-20s %6s %12s %12s %10s\n", "stage", "count", "median ms", "p90 ms", "failures")
	for _, stage := range pipeline.StageNames {
		agg := r.StageMetrics[stage]
		failures := agg.Status["failed"] + agg.Status["error"]
		fmt.Printf("  %-20s %6d %12.0f %12.0f %10d\n",
			stage, agg.DurationStats.Count, agg.DurationStats.Median,
			agg.DurationStats.P90, failures)
		adapterKeys := make([]string, 0, len(agg.AdapterUsage))
		for k := range agg.AdapterUsage {
			adapterKeys = append(adapterKeys, k)
		}
		sort.Strings(adapterKeys)
		for _, k := range adapterKeys {
			au := agg.AdapterUsage[k]
			unstampedNote := ""
			if au.CostUnstamped > 0 {
				unstampedNote = fmt.Sprintf(" (cost_unstamped=%d)", au.CostUnstamped)
			}
			fmt.Printf("      %-16s stages=%-4d cost=$%.4f%s\n",
				k, au.StageCount, au.CostUSD, unstampedNote)
		}
	}
	if r.Analysis != nil {
		fmt.Println()
		fmt.Printf("size baselines (with-size=%d, without-size=%d):\n",
			r.Analysis.RunsWithSize, r.Analysis.RunsWithoutSize)
		for _, size := range []string{"XS", "S", "M", "L", "XL"} {
			bl, ok := r.Analysis.SizeBaselines[size]
			if !ok {
				continue
			}
			ar := r.Analysis.SizeAccuracyRates[size]
			fmt.Printf("  %-3s n=%-3d median=$%.4f avg=$%.4f accuracy=%.1f%%\n",
				size, bl.Count, bl.MedianCost, bl.AvgCost, ar.AccuracyPct)
		}
		if len(r.Analysis.Oversized) > 0 || len(r.Analysis.Undersized) > 0 {
			fmt.Printf("oversized=%d undersized=%d\n",
				len(r.Analysis.Oversized), len(r.Analysis.Undersized))
		}
	}
	// Recovery summary (Issue #3239). Emit only when we observed any
	// recovery_events so quiet runs stay quiet.
	if r.Recovery.TotalEvents > 0 {
		fmt.Println()
		actionParts := make([]string, 0, len(r.Recovery.ByAction))
		for action, count := range r.Recovery.ByAction {
			actionParts = append(actionParts, fmt.Sprintf("%s=%d", action, count))
		}
		sort.Strings(actionParts)
		fmt.Printf("recovery: %.1f%% (runs_with_events=%d, total_events=%d; %s)\n",
			r.Recovery.RecoveryRate*100,
			r.Recovery.RunsWithEvents,
			r.Recovery.TotalEvents,
			strings.Join(actionParts, " "))
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
}

// --- docs command ---

func docsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "docs",
		Short: "Documentation operations (markdown link validation, etc.)",
		Long: `Deterministic documentation operations. Replaces ad-hoc bash + grep markdown
chains in skills with a single binary call that emits a stable JSON schema
(audit row B6).`,
	}
	cmd.AddCommand(docsCheckLinksCmd())
	cmd.AddCommand(docsSnapshotDiffCmd())
	cmd.AddCommand(docsDetectPatternsCmd())
	cmd.AddCommand(docsVersionConsistencyCmd())
	cmd.AddCommand(docsCheckFreshnessCmd())
	return cmd
}

func docsSnapshotDiffCmd() *cobra.Command {
	var (
		snapshotFile string
		urlsFile     string
		jsonOutput   bool
	)
	cmd := &cobra.Command{
		Use:   "snapshot-diff",
		Short: "Detect new, changed, and removed pages by comparing URL hashes against a snapshot",
		Long: `Fetch each URL in --urls, compute its sha256 hash, and compare against the
hashes recorded in --snapshot. Emits a stable JSON object with three arrays:

  new[]     — URLs present in --urls but absent from the snapshot
  changed[] — URLs whose content hash differs from the snapshot
  removed[] — URLs in the snapshot but absent from --urls

This replaces the bash + curl + sha256sum chain in docs-watch Phase 4
(audit row B34). Fetch failures for individual URLs are recorded as warnings
and skipped — they do not cause a non-zero exit.

Schema version 1 — field names (v, new, changed, removed, warnings) are
stable. Skills parse output via fixed jq paths; any breaking change requires
bumping v.

Exit codes:
  0  completed, no errors
  2  hard error (e.g. snapshot file not found, malformed JSON)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := docspkg.SnapshotDiff(docspkg.SnapshotDiffOptions{
				SnapshotFile: snapshotFile,
				URLsFile:     urlsFile,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "docs snapshot-diff: %v\n", err)
				os.Exit(2)
			}

			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printDocsSnapshotDiffHuman(result)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&snapshotFile, "snapshot", "", "Path to existing snapshot JSON file (required)")
	cmd.Flags().StringVar(&urlsFile, "urls", "", "Path to file with current URLs, one per line (required)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	_ = cmd.MarkFlagRequired("snapshot")
	_ = cmd.MarkFlagRequired("urls")
	return cmd
}

// printDocsSnapshotDiffHuman renders the snapshot-diff result in a compact
// human-readable form.
func printDocsSnapshotDiffHuman(r *docspkg.SnapshotDiffResult) {
	fmt.Printf("nightgauge docs snapshot-diff — schema v%d\n", r.V)
	fmt.Printf("new: %d  changed: %d  removed: %d\n\n", len(r.New), len(r.Changed), len(r.Removed))
	for _, e := range r.New {
		fmt.Printf("  + %s  (%s)\n", e.URL, e.Hash)
	}
	for _, e := range r.Changed {
		fmt.Printf("  ~ %s  %s → %s\n", e.URL, e.OldHash, e.Hash)
	}
	for _, e := range r.Removed {
		fmt.Printf("  - %s\n", e.URL)
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
}

func docsCheckLinksCmd() *cobra.Command {
	var (
		jsonOutput       bool
		root             string
		target           string
		section          string
		excludeTemplates bool
	)
	cmd := &cobra.Command{
		Use:   "check-links",
		Short: "Validate relative markdown links resolve to real files",
		Long: `Walk --root for *.md files and verify that every relative link in each file
resolves to an existing path. External links (http://, https://, mailto:, etc.)
and in-page anchors (#section) are ignored by design — skills excluded the
same set from their grep patterns. Code-fence content (` + "```" + ` and ~~~) is
skipped so example links inside code blocks are not flagged.

Replaces the bash + dirname + grep link-validation chain duplicated across
docs-write Phase 7 and update-docs Phase 4.5 (audit row B6).

Schema version 1 — field names (v, root, files_scanned, links_total,
links_broken, findings, warnings) are stable. Skills parse output via fixed jq
paths; any breaking change requires bumping v. ` + "`reason`" + ` is a closed enum:
file_not_found, outside_root, unreadable.

The verb is non-fatal by design — missing files populate findings[]; unreadable
files become warnings[]. Hard input errors (unresolvable root, target outside
root) exit 2.

Exit codes:
  0  scan completed, no broken links
  1  scan completed, one or more broken links found
  2  hard error (e.g. unresolvable root, target outside root)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := docspkg.Run(cmd.Context(), docspkg.CheckLinksOptions{
				Root:             root,
				Target:           target,
				Section:          section,
				ExcludeTemplates: excludeTemplates,
			})
			if err != nil {
				// Hard error path — surface as exit code 2 to match scan verbs.
				fmt.Fprintf(os.Stderr, "docs check-links: %v\n", err)
				os.Exit(2)
			}

			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printDocsCheckLinksHuman(result)
			}

			if result.LinksBroken > 0 {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&root, "root", "", "Directory tree to scan (default: current working directory)")
	cmd.Flags().StringVar(&target, "target", "", "Restrict validation to a single markdown file (relative to --root, or absolute)")
	cmd.Flags().StringVar(&section, "section", "", "Restrict validation to links inside the named heading subtree (case-insensitive)")
	cmd.Flags().BoolVar(&excludeTemplates, "exclude-templates", false, "Skip skill (*/skills/*/SKILL.md) and command (*/claude-plugins/*/commands/*) files")
	return cmd
}

func docsDetectPatternsCmd() *cobra.Command {
	var (
		filesGlob  string
		jsonOutput bool
	)
	cmd := &cobra.Command{
		Use:   "detect-patterns",
		Short: "Detect codebase architectural patterns from a file glob",
		Long: `Expand --files glob and search each matched file for keywords belonging to
a closed set of 7 architectural pattern slugs:

  event-system      EventEmitter, .emit(), _onDid, vscode.EventEmitter
  auth-security     authenticate, authorize, middleware, guard, validateToken
  service-pattern   class.*Service / Manager / Provider
  repo-storage      class.*Repository / Store, db.query, prisma.
  config-system     config, settings, schema, zod, Config
  pipeline-workflow stage, orchestrat, pipeline, PipelineOrchestrator
  ipc-transport     stdio, ipc, socket, exec, spawn

Each slug is included in the output only when at least one file matches.
Unreadable files produce non-fatal warnings — the command exits 0.

Replaces the inline bash grep loop in docs-write Phase 1.5 Step 1.5.1
(audit row B35).

Schema version 1 — field names (v, patterns, warnings) are stable. Skills
parse output via fixed jq paths; any breaking change requires bumping v.

Exit codes:
  0  completed (including when no patterns matched or files were unreadable)
  2  hard error (e.g. malformed glob syntax, --files not provided)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := docspkg.DetectPatterns(docspkg.PatternDetectOptions{
				FilesGlob: filesGlob,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "docs detect-patterns: %v\n", err)
				os.Exit(2)
			}

			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				fmt.Print(docspkg.PrintDetectPatternsHuman(result))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&filesGlob, "files", "", "Glob pattern to match source files (required)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	_ = cmd.MarkFlagRequired("files")
	return cmd
}

func docsVersionConsistencyCmd() *cobra.Command {
	var (
		root       string
		jsonOutput bool
	)
	cmd := &cobra.Command{
		Use:   "version-consistency",
		Short: "Detect version number mismatches across project files",
		Long: `Detect project type from root directory markers (package.json, pyproject.toml,
Cargo.toml, go.mod, VERSION, skills/, *.csproj) and validate that version
references in markdown files match the authoritative source-of-truth version.

Replaces the bash project-type detection and version extraction prose in
update-docs Phase 4.6 (audit row B36).

Schema version 1 — field names (v, root, project_type, source_file,
source_version, mismatches, mismatches_count, warnings) are stable. Skills
parse output via fixed jq paths; any breaking change requires bumping v.

Exit codes:
  0  no mismatches found
  1  one or more mismatches found
  2  hard error (e.g. unresolvable root)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := docspkg.VersionConsistency(cmd.Context(), docspkg.VersionConsistencyOptions{
				Root: root,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "docs version-consistency: %v\n", err)
				os.Exit(2)
			}

			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printDocsVersionConsistencyHuman(result)
			}

			if result.MismatchesCount > 0 {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&root, "root", "", "Directory tree to scan (default: current working directory)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	return cmd
}

func printDocsVersionConsistencyHuman(r *docspkg.VersionConsistencyResult) {
	fmt.Printf("nightgauge docs version-consistency — schema v%d\n", r.V)
	fmt.Printf("root: %s\n", r.Root)
	fmt.Printf("project_type: %s\n", r.ProjectType)
	if r.SourceFile != "" {
		fmt.Printf("source: %s @ %s\n", r.SourceFile, r.SourceVersion)
	} else {
		fmt.Println("source: (no authoritative version found)")
	}
	fmt.Printf("mismatches: %d\n\n", r.MismatchesCount)
	if len(r.Mismatches) == 0 {
		fmt.Println("  (no mismatches)")
	} else {
		for _, m := range r.Mismatches {
			fmt.Printf("  %s:%d  found=%s  expected=%s\n", m.File, m.Line, m.FoundVersion, m.ExpectedVersion)
		}
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
}

func docsCheckFreshnessCmd() *cobra.Command {
	var (
		root       string
		jsonOutput bool
	)
	cmd := &cobra.Command{
		Use:   "check-freshness",
		Short: "Detect markdown files with stale 'Updated: YYYY-MM-DD' metadata",
		Long: `Walk --root for *.md files, extract "Updated: YYYY-MM-DD" metadata lines, and
compare each documented date against the most recent git commit date for that
file. Files whose git date is newer than their documented date are flagged as
stale.

Replaces the bash + git log prose in update-docs Phase 4.8 (audit row B36).

Patterns matched (case-insensitive):
  Updated: 2026-01-22
  **Updated**: 2026-01-22
  | Updated | 2026-01-22 |

Content inside code fences (` + "```" + ` or ~~~) is skipped. Files not tracked by
git are skipped with a warning.

Schema version 1 — field names (v, root, files_scanned,
files_with_updated_metadata, stale_findings, stale_count, warnings) are
stable. Skills parse output via fixed jq paths; any breaking change requires
bumping v.

Exit codes:
  0  no stale dates found
  1  one or more stale dates found
  2  hard error (e.g. unresolvable root)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := docspkg.CheckFreshness(cmd.Context(), docspkg.CheckFreshnessOptions{
				Root: root,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "docs check-freshness: %v\n", err)
				os.Exit(2)
			}

			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printDocsCheckFreshnessHuman(result)
			}

			if result.StaleCount > 0 {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&root, "root", "", "Directory tree to scan (default: current working directory)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	return cmd
}

func printDocsCheckFreshnessHuman(r *docspkg.FreshnessResult) {
	fmt.Printf("nightgauge docs check-freshness — schema v%d\n", r.V)
	fmt.Printf("root: %s\n", r.Root)
	fmt.Printf("files scanned: %d  with Updated metadata: %d\n", r.FilesScanned, r.FilesWithUpdatedMetadata)
	fmt.Printf("stale: %d\n\n", r.StaleCount)
	if len(r.StaleFindings) == 0 {
		fmt.Println("  (no stale files)")
	} else {
		for _, f := range r.StaleFindings {
			fmt.Printf("  %s:%d  documented=%s  git=%s  (%d days stale)\n",
				f.File, f.Line, f.DocumentedDate, f.GitDate, f.DaysStale)
		}
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
}

// printDocsCheckLinksHuman renders the check-links result in a compact
// human-readable form mirroring the scan deps layout.
func printDocsCheckLinksHuman(r *docspkg.CheckLinksResult) {
	fmt.Printf("nightgauge docs check-links — schema v%d\n", r.V)
	fmt.Printf("root: %s\n", r.Root)
	fmt.Printf("files scanned: %d\n", r.FilesScanned)
	fmt.Printf("links: total=%d broken=%d\n\n", r.LinksTotal, r.LinksBroken)
	if len(r.Findings) == 0 {
		fmt.Println("  (no broken links)")
	} else {
		for _, f := range r.Findings {
			fmt.Printf("  %s:%d  %s  → %s  [%s]\n", f.File, f.Line, f.Link, f.Resolved, f.Reason)
		}
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
}

// --- modernize command ---

func modernizeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "modernize",
		Short: "Modernization and assessment utilities",
		Long: `Deterministic utilities that consume .nightgauge/ assessment outputs
(health-check, security-audit, test-scaffold) and emit stable JSON schemas.
Replaces shell+jq extraction previously inlined in modernize-plan SKILL.md
Phase 2.1–2.4 (audit row B31).`,
	}
	cmd.AddCommand(modernizeAggregateFindingsCmd())
	return cmd
}

func modernizeAggregateFindingsCmd() *cobra.Command {
	var (
		workdir    string
		out        string
		jsonOutput bool
	)

	cmd := &cobra.Command{
		Use:   "aggregate-findings",
		Short: "Aggregate health, security, and test-scaffold findings into a single JSON output",
		Long: `Reads the checkout's three assessment reports in ` + layout.CheckoutDisplay(layout.CheckoutReports) + `/
(health-report.json, security-audit.json, test-scaffold-report.json), applies
severity normalization, deduplicates overlapping findings, and outputs a single
stable JSON structure.

At least one input file must be present; missing files are reported in
sources_missing and do not cause an error. All absent means exit 2.

Severity normalization (health-check only):
  critical → critical  |  poor → high  |  fair → medium
  good     → low       |  excellent → info  |  unknown → info

Deduplication key: source_dimension + "::" + lowercase(title). When two
findings share the key, the one with the longer recommendation wins.

Schema version 1 — field names locked; additive fields allowed.

Exit codes:
  0  success
  2  hard error (no inputs found, I/O failure, malformed JSON)`,
		Example: `  nightgauge modernize aggregate-findings --json
  nightgauge modernize aggregate-findings --workdir /path/to/project --json
  nightgauge modernize aggregate-findings --out /tmp/findings.json`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if workdir == "" {
				var err error
				workdir, err = os.Getwd()
				if err != nil {
					fmt.Fprintf(os.Stderr, "ERROR: cannot determine working directory: %v\n", err)
					os.Exit(2)
				}
			}

			result, err := aggregatefindings.Aggregate(workdir)
			if err != nil {
				fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
				os.Exit(2)
			}

			b, err := json.MarshalIndent(result, "", "  ")
			if err != nil {
				fmt.Fprintf(os.Stderr, "ERROR: marshal JSON: %v\n", err)
				os.Exit(2)
			}
			b = append(b, '\n')

			if out != "" {
				if err := os.WriteFile(out, b, 0o644); err != nil {
					fmt.Fprintf(os.Stderr, "ERROR: write output: %v\n", err)
					os.Exit(2)
				}
				fmt.Printf("aggregate-findings written to: %s\n", out)
				return nil
			}

			if jsonOutput {
				_, err = os.Stdout.Write(b)
				return err
			}

			// Human-readable summary
			printModernizeAggregateFindingsHuman(result)
			return nil
		},
	}

	cmd.Flags().StringVar(&workdir, "workdir", "", "Project root containing .nightgauge/ (default: cwd)")
	cmd.Flags().StringVar(&out, "out", "", "Write JSON output to file instead of stdout")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	return cmd
}

func printModernizeAggregateFindingsHuman(r *aggregatefindings.Result) {
	fmt.Printf("nightgauge modernize aggregate-findings — schema v%d\n", r.V)
	fmt.Printf("sources read: %s\n", strings.Join(r.SourcesRead, ", "))
	if len(r.SourcesMissing) > 0 {
		fmt.Printf("sources missing: %s\n", strings.Join(r.SourcesMissing, ", "))
	}
	fmt.Printf("findings: total=%d  after_dedup=%d  dedup_rate=%.1f%%\n",
		r.Summary.TotalFindings, r.Summary.AfterDedup, r.Summary.DeduplicationRate*100)
	fmt.Printf("by_severity: critical=%d  high=%d  medium=%d  low=%d  info=%d\n",
		r.Summary.BySeverity["critical"],
		r.Summary.BySeverity["high"],
		r.Summary.BySeverity["medium"],
		r.Summary.BySeverity["low"],
		r.Summary.BySeverity["info"],
	)
	if len(r.Findings) > 0 {
		fmt.Println()
		for _, f := range r.Findings {
			merged := ""
			if len(f.MergedFrom) > 0 {
				merged = fmt.Sprintf(" [merged %d]", len(f.MergedFrom))
			}
			fmt.Printf("  [%s] %s (%s::%s)%s\n", f.Severity, f.Title, f.Source, f.SourceDimension, merged)
		}
	}
}

// finishQueueRun renders a queue pass's end-of-run summary to stdout and turns
// a pass in which anything failed into a non-zero exit (#875).
//
// The summary goes to stdout and the one-line error to stderr (cobra prints it):
// the exit code is no longer the only signal, and it is no longer wrong. Usage
// is silenced because a failed pipeline is not a usage error — printing the
// whole help text after a failure summary buries it.
func finishQueueRun(cmd *cobra.Command, summary orchestrator.QueueRunSummary, err error) error {
	if out := summary.Format(); out != "" {
		fmt.Print(out)
	}
	if err != nil {
		return err
	}
	if summary.HasFailures() {
		cmd.SilenceUsage = true
		return &orchestrator.QueueRunFailedError{Summary: summary}
	}
	return nil
}

// adapterFlagUsage builds an --adapter flag's help from the adapter registry
// (#1670), so the list a user reads can never drift from the adapters that
// actually exist.
func adapterFlagUsage(prefix, suffix string) string {
	return fmt.Sprintf("%s (%s)%s", prefix, strings.Join(adapters.NewRegistry().Names(), ", "), suffix)
}

// writeAdapterAuth prints a row's auth and stored-key budget lines (#3853).
// It prints names and fingerprints only; an AdapterAuth holds no key.
func writeAdapterAuth(w io.Writer, a *doctor.AdapterAuth) {
	if a == nil {
		return
	}
	line := a.Source
	switch {
	case a.Fingerprint != "":
		line += " · fingerprint " + a.Fingerprint
	case a.EnvVar != "" && a.Source == doctor.AuthSourceEnv:
		line += " (" + a.EnvVar + ")"
	}
	if a.Reason != "" {
		line += " · stored key " + a.Reason
	}
	fmt.Fprintf(w, "        auth: %s\n", line)
	if a.Prefer != "" {
		fmt.Fprintf(w, "        funding: prefer %s · on_plan_exhausted %s\n", a.Prefer, a.OnPlanExhausted)
	}
	if b := a.Budget; b != nil {
		expires := b.Expires
		if expires == "" {
			expires = "never"
		}
		scope := strings.Join(b.ScopeRepos, ", ")
		if scope == "" {
			scope = "none"
		}
		fmt.Fprintf(w, "        budget: $%.2f of $%.2f spent, $%.2f left · expires %s · scope %s · on_exhausted %s\n",
			b.SpentUSD, b.CapUSD, b.RemainingUSD, expires, scope, b.OnExhausted)
		if e := b.PlanEpisode; e != nil {
			fmt.Fprintf(w, "        plan: bucket %s at its limit until %s; the key has $%.2f of $%.2f left\n",
				e.Bucket, e.ResetsAt, e.RemainingUSD, b.CapUSD)
		}
	}
}
