// Package ipc implements JSON-over-stdio IPC for VSCode ↔ Go communication.
// The protocol follows the same pattern as LSP: newline-delimited JSON messages
// on stdin/stdout.
package ipc

import (
	"encoding/json"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/diagnostics"
	"github.com/nightgauge/nightgauge/internal/doctor"
	"github.com/nightgauge/nightgauge/internal/platform"
	"github.com/nightgauge/nightgauge/internal/state"
)

// Request is an incoming IPC request from VSCode.
type Request struct {
	ID     int             `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// IpcCancelParams names the in-flight request an ipc.cancel abandons (#4138).
type IpcCancelParams struct {
	ID int `json:"id"`
}

// Response is an outgoing IPC response to VSCode.
type Response struct {
	ID     int         `json:"id"`
	Result interface{} `json:"result,omitempty"`
	Error  *RPCError   `json:"error,omitempty"`
}

// Event is an unsolicited event from Go to VSCode (no ID).
type Event struct {
	Event string      `json:"event"`
	Data  interface{} `json:"data,omitempty"`
}

// RPCError represents an error in a response.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Error codes
const (
	ErrMethodNotFound = -32601
	ErrInvalidParams  = -32602
	ErrInternal       = -32603
	// ErrRunIdentity is the JSON-RPC code for every ADR-017 run-identity
	// refusal (run_id_required, run_id_invalid, run_closed, run_not_found,
	// run_wrong_owner). The machine-readable string code leads the message;
	// this numeric code lets a client separate "the server refused this run
	// message" from an ordinary internal error without parsing prose.
	ErrRunIdentity = -32010
	// ErrUnauthorized is returned when the daemon socket refuses a connection
	// before dispatching anything (ADR 017 R-2, #378). It is distinct from
	// ErrInternal so a client can tell "the daemon would not talk to me" from
	// "the daemon tried and failed", and distinct from ErrRunIdentity because
	// no run is involved: the refusal happens before the request is read.
	ErrUnauthorized = -32011
)

// ProtocolVersion is the current IPC protocol version.
// Bump when the IPC contract changes incompatibly.
// Must match IPC_PROTOCOL_VERSION in IpcClient.generated.ts.
//
// 2 (ADR-017 step 4, #370): the six pipeline.* run verbs now REQUIRE `runId`
// and the server keys its runtime registry on it. An older extension sends
// none, so every one of its run messages would be refused `run_id_required` —
// a live run with zero records, zero learning outcomes and zero telemetry
// behind a healthy-looking UI. The TypeScript client therefore HARD-FAILS on a
// version mismatch (disconnect + blocking modal) rather than warning and
// continuing; lockstep is the correct behaviour here, not a regrettable one.
const ProtocolVersion = 2

// Board method params

// --- Workspace methods ---

// WorkspaceSetRootParams are parameters for workspace.setRoot.
type WorkspaceSetRootParams struct {
	Root string `json:"root"`
}

// WorkspaceSetRootResult is the result for workspace.setRoot.
type WorkspaceSetRootResult struct {
	OK bool `json:"ok"`
}

// WorkspaceRegisterRepoParams are parameters for workspace.registerRepo.
// Called by the VSCode extension during workspace initialization to map
// (owner, repo) → local filesystem path for per-operation identity resolution.
type WorkspaceRegisterRepoParams struct {
	Owner string `json:"owner"`
	Repo  string `json:"repo"`
	Path  string `json:"path"` // absolute path to the repo root directory
}

// WorkspaceRegisterRepoResult is the result for workspace.registerRepo.
type WorkspaceRegisterRepoResult struct {
	OK bool `json:"ok"`
}

// ConfigureForgeInstanceParams are parameters for workspace.configureForgeInstance.
// Stores the forge kind + host for an (owner, repo) pair so subsequent
// per-repo operations can route to the correct adapter without re-discovering
// the forge each call.
//
// Kind must be "github" or "gitlab". Host is optional — empty defaults to the
// canonical SaaS endpoint for the kind (github.com / gitlab.com). Token is
// optional in this minimal v1 of the command; tokens are still resolved by the
// existing per-repo config layer. The full forge-switching UI (persistence to
// .nightgauge/config.yaml, workspace reload, multi-instance routing) is
// tracked in #3361 — this command exists today as the IPC contract surface
// the TypeScript side can pin tests against.
type ConfigureForgeInstanceParams struct {
	Owner string `json:"owner"`
	Repo  string `json:"repo"`
	Kind  string `json:"kind"`           // "github" | "gitlab"
	Host  string `json:"host,omitempty"` // optional — defaults to the kind's SaaS host
	Token string `json:"token,omitempty"`
}

// ConfigureForgeInstanceResult is the result for workspace.configureForgeInstance.
type ConfigureForgeInstanceResult struct {
	OK bool `json:"ok"`
	// Kind echoes the resolved forge kind for the (owner, repo). Useful for
	// the TS side to confirm the registry accepted the requested kind rather
	// than silently falling back.
	Kind string `json:"kind"`
}

// NotificationsReloadTokensResult is the result for
// notifications.reloadTokens. Returned by the inbound webhook receiver
// after re-reading config and atomically swapping the in-memory
// signing-token map.
type NotificationsReloadTokensResult struct {
	OK bool `json:"ok"`
}

// CheckAuthorizationParams are parameters for notifications.checkAuthorization.
// TypeScript calls this from its AuthorizeFn hook before dispatching a command.
type CheckAuthorizationParams struct {
	MattermostUserID string `json:"mattermostUserId"`
	CommandType      string `json:"commandType"`
	RepoSlug         string `json:"repoSlug,omitempty"`
	ChannelID        string `json:"channelId,omitempty"`
	Args             string `json:"args,omitempty"`
}

// CheckAuthorizationResult is the result for notifications.checkAuthorization.
type CheckAuthorizationResult struct {
	Allowed        bool   `json:"allowed"`
	MappedIdentity string `json:"mappedIdentity,omitempty"`
	Reason         string `json:"reason"`
}

// --- Config methods ---

// ConfigGetProjectParams are parameters for config.getProjectConfig.
// Root overrides the global workspace root so per-repo services can
// load config for a specific repository without swapping global state.
type ConfigGetProjectParams struct {
	Root string `json:"root,omitempty"`
}

// ConfigGetProjectResult is the result for config.getProjectConfig.
type ConfigGetProjectResult struct {
	Owner         string               `json:"owner"`
	ProjectNumber int                  `json:"projectNumber"`
	Projects      []ConfigProjectEntry `json:"projects,omitempty"`
	DefaultRepo   string               `json:"defaultRepo,omitempty"`
	OwnerType     string               `json:"ownerType,omitempty"` // "org" (default) or "user"
	// SanitizationMode is the resolved `sanitization.mode` ("warn", "block" or
	// "disabled") from the same config.Load the sanitize hook reads, so the
	// dashboard's firewall badge and the gate can never disagree (#986).
	SanitizationMode string `json:"sanitizationMode"`
}

type ConfigProjectEntry struct {
	Name       string `json:"name"`
	Number     int    `json:"number"`
	SyncFilter string `json:"syncFilter,omitempty"`
	Default    bool   `json:"default,omitempty"`
}

// ConfigGetHealthThresholdsParams are parameters for config.getHealthThresholds.
// (no fields — Go reads its own config)
type ConfigGetHealthThresholdsParams struct{}

// ConfigGetHealthThresholdsResult is the result for config.getHealthThresholds.
type ConfigGetHealthThresholdsResult struct {
	WarningThreshold    float64 `json:"warningThreshold"`
	CriticalThreshold   float64 `json:"criticalThreshold"`
	EmergencyThreshold  float64 `json:"emergencyThreshold"`
	PoliciesEnabled     bool    `json:"policiesEnabled"`
	ActionsEnabled      bool    `json:"actionsEnabled"`
	FeedbackLoopEnabled bool    `json:"feedbackLoopEnabled"`
}

// AgentExecutionProfileResult is the result for agent.executionProfile (#1567).
type AgentExecutionProfileResult struct {
	Profile platform.ExecutionProfile `json:"profile"`
	// Conversation reports whether the workspace may advertise the
	// `conversation` capability: its adapter passed the conversation spike's
	// viability bar (#1568) and the daemon can serve a turn on it. False for
	// every adapter until the turn runner (#1569) lands.
	Conversation bool `json:"conversation"`
}

// ConfigTierAuditParams optionally scopes the audit to a workspace root.
type ConfigTierAuditParams struct {
	Root string `json:"root,omitempty"`
}

// ConfigTierAuditResult is the IPC response for config.tierAudit.
type ConfigTierAuditResult struct {
	Entries  []config.TierAuditEntry `json:"entries"`
	HasDrift bool                    `json:"hasDrift"`
}

// Board method params

// BoardListParams are parameters for board.list.
type BoardListParams struct {
	Owner         string `json:"owner"`
	ProjectNumber int    `json:"projectNumber"`
	Status        string `json:"status,omitempty"`
	OwnerType     string `json:"ownerType,omitempty"`  // "org" (default) or "user"
	GitHubUser    string `json:"githubUser,omitempty"` // per-repo gh CLI user for multi-identity auth
}

// BoardListOpenParams are parameters for board.listOpen.
type BoardListOpenParams struct {
	Owner         string `json:"owner"`
	ProjectNumber int    `json:"projectNumber"`
	OwnerType     string `json:"ownerType,omitempty"`  // "org" (default) or "user"
	GitHubUser    string `json:"githubUser,omitempty"` // per-repo gh CLI user for multi-identity auth
}

// BoardCountsParams are parameters for board.counts.
type BoardCountsParams struct {
	Owner         string `json:"owner"`
	ProjectNumber int    `json:"projectNumber"`
	OwnerType     string `json:"ownerType,omitempty"`  // "org" (default) or "user"
	GitHubUser    string `json:"githubUser,omitempty"` // per-repo gh CLI user for multi-identity auth
}

// GitHubRateLimitParams are parameters for github.rateLimit.
type GitHubRateLimitParams struct {
	GitHubUser string `json:"githubUser,omitempty"` // per-repo gh CLI user for multi-identity auth
}

// GitHubGraphQLRawParams are parameters for github.graphqlRaw.
//
// It exists so the extension's project-board writers stop shelling out to
// `gh api graphql` (#1913): a subprocess spends from the same GraphQL budget
// as everything else while being invisible to the API ledger and unthrottled
// by the rate-limit gate. Routing the SAME query through the daemon's
// existing client costs no new privilege — the subprocess already ran with
// this token and these scopes — and makes the spend visible.
type GitHubGraphQLRawParams struct {
	Query      string                 `json:"query"`
	Variables  map[string]interface{} `json:"variables,omitempty"`
	GitHubUser string                 `json:"githubUser,omitempty"`
}

// GitHubGraphQLRawResult carries the GraphQL response envelope verbatim, so a
// caller reads `data` and `errors` exactly as `gh api graphql` printed them.
type GitHubGraphQLRawResult struct {
	Data   map[string]interface{} `json:"data,omitempty"`
	Errors []interface{}          `json:"errors,omitempty"`
}

// IssueViewParams are parameters for issue.view.
type IssueViewParams struct {
	Owner      string `json:"owner"`
	Repo       string `json:"repo"`
	Number     int    `json:"number"`
	GitHubUser string `json:"githubUser,omitempty"` // per-repo gh CLI user for multi-identity auth
}

// CancelActiveForNetworkOutageResult is the response from
// pipeline.cancelActiveForNetworkOutage. Issue #3296.
type CancelActiveForNetworkOutageResult struct {
	// CancelledIssues lists the issue numbers whose stages were signalled.
	// Empty when no stages were active at call time.
	CancelledIssues []int `json:"cancelledIssues"`
}

// CancelForOperatorStopParams are the parameters for
// pipeline.cancelForOperatorStop (#1848). Repo is "owner/name"; empty matches
// every repository. IssueNumber <= 0 stops every active run (Stop All).
type CancelForOperatorStopParams struct {
	Repo        string `json:"repo,omitempty"`
	IssueNumber int    `json:"issueNumber,omitempty"`
}

// CancelForOperatorStopResult is the response from
// pipeline.cancelForOperatorStop (#1848).
type CancelForOperatorStopResult struct {
	// CancelledIssues lists the issue numbers whose stages were signalled,
	// one entry per run. Empty when no matching stage was active.
	CancelledIssues []int `json:"cancelledIssues"`
}

// IssueViewManyParams are parameters for issue.viewMany — fetches multiple
// issues from one repo in a single batched GraphQL request, without their
// relationship lists (IssueSummary on the TypeScript side).
type IssueViewManyParams struct {
	Owner      string `json:"owner"`
	Repo       string `json:"repo"`
	Numbers    []int  `json:"numbers"`
	GitHubUser string `json:"githubUser,omitempty"` // per-repo gh CLI user for multi-identity auth
}

// IssueListParams are parameters for issue.list.
type IssueListParams struct {
	Owner      string   `json:"owner"`
	Repo       string   `json:"repo"`
	Epic       int      `json:"epic,omitempty"`
	Labels     []string `json:"labels,omitempty"`
	GitHubUser string   `json:"githubUser,omitempty"` // per-repo gh CLI user for multi-identity auth
}

// PRViewParams are parameters for pr.view.
type PRViewParams struct {
	Owner      string `json:"owner"`
	Repo       string `json:"repo"`
	Number     int    `json:"number"`
	GitHubUser string `json:"githubUser,omitempty"` // per-repo gh CLI user for multi-identity auth
}

// EpicProgressParams are parameters for epic.progress.
type EpicProgressParams struct {
	Owner      string `json:"owner"`
	Repo       string `json:"repo"`
	Number     int    `json:"number"`
	GitHubUser string `json:"githubUser,omitempty"` // per-repo gh CLI user for multi-identity auth
}

// PipelineStatusParams are parameters for pipeline.status.
type PipelineStatusParams struct {
	Owner         string `json:"owner"`
	ProjectNumber int    `json:"projectNumber"`
	ItemID        string `json:"itemId"`
	OwnerType     string `json:"ownerType,omitempty"`  // "org" (default) or "user"
	GitHubUser    string `json:"githubUser,omitempty"` // per-repo gh CLI user for multi-identity auth
}

// --- Intelligence methods ---

// ComplexityEstimateParams are parameters for intelligence.complexity.
type ComplexityEstimateParams struct {
	Title             string   `json:"title"`
	Body              string   `json:"body"`
	Labels            []string `json:"labels"`
	FileCountEstimate int      `json:"fileCountEstimate,omitempty"`
	SubIssueCount     int      `json:"subIssueCount,omitempty"`
}

// ModelRouteParams are parameters for intelligence.route.
type ModelRouteParams struct {
	Stage           string `json:"stage"`
	ComplexityScore int    `json:"complexityScore"`
}

// HealthAnalysisParams are parameters for intelligence.health.
type HealthAnalysisParams struct {
	WorkspaceRoot string `json:"workspaceRoot"`
}

// FailureClassifyParams are parameters for intelligence.classify.
type FailureClassifyParams struct {
	Stage    string `json:"stage"`
	ExitCode int    `json:"exitCode"`
	Stderr   string `json:"stderr"`
}

// --- Board mutation methods ---

// BoardUpdateStatusParams are parameters for board.updateStatus.
type BoardUpdateStatusParams struct {
	Owner         string `json:"owner"`
	ProjectNumber int    `json:"projectNumber"`
	ItemID        string `json:"itemId"`
	Status        string `json:"status"`
	OwnerType     string `json:"ownerType,omitempty"`
	GitHubUser    string `json:"githubUser,omitempty"` // per-repo gh CLI user for multi-identity auth
}

// --- Issue mutation methods ---

// IssueCreateSubIssueParams are parameters for issue.createSubIssue.
type IssueCreateSubIssueParams struct {
	Owner      string `json:"owner"`
	Repo       string `json:"repo"`
	EpicNumber int    `json:"epicNumber"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	GitHubUser string `json:"githubUser,omitempty"`
}

// IssueLinkSubIssueParams are parameters for issue.linkSubIssue.
type IssueLinkSubIssueParams struct {
	Owner       string `json:"owner"`
	Repo        string `json:"repo"`
	EpicNumber  int    `json:"epicNumber"`
	IssueNumber int    `json:"issueNumber"`
	GitHubUser  string `json:"githubUser,omitempty"`
}

// --- Epic methods ---

// EpicCheckCompletionParams are parameters for epic.checkCompletion.
type EpicCheckCompletionParams struct {
	Owner      string `json:"owner"`
	Repo       string `json:"repo"`
	Number     int    `json:"number"`
	GitHubUser string `json:"githubUser,omitempty"`
}

// EpicTransitionStatusParams are parameters for epic.transitionStatus.
type EpicTransitionStatusParams struct {
	Owner         string `json:"owner"`
	Repo          string `json:"repo"`
	EpicNumber    int    `json:"epicNumber"`
	ProjectNumber int    `json:"projectNumber"`
	NewStatus     string `json:"newStatus"`
	GitHubUser    string `json:"githubUser,omitempty"`
}

// --- Pipeline execution methods ---

// PipelineRunParams are parameters for pipeline.run.
type PipelineRunParams struct {
	Owner        string `json:"owner"`
	Repo         string `json:"repo"`
	IssueNumber  int    `json:"issueNumber"`
	FromStage    string `json:"fromStage,omitempty"`
	TargetBranch string `json:"targetBranch,omitempty"`
	Model        string `json:"model,omitempty"`
	Adapter      string `json:"adapter,omitempty"`
	// Visibility is who reads the run on the hosted service (#2400): "team"
	// (the default when empty) or "private". Anything else is refused.
	Visibility string `json:"visibility,omitempty"`
}

// PipelineStopParams are parameters for pipeline.stop.
type PipelineStopParams struct {
	ExecutionID string `json:"executionId"`
}

// PipelinePauseParams are parameters for pipeline.pause.
type PipelinePauseParams struct {
	ExecutionID string `json:"executionId"`
}

// PipelineResumeParams are parameters for pipeline.resume.
type PipelineResumeParams struct {
	ExecutionID string `json:"executionId"`
}

// PipelineSetPausedParams are parameters for pipeline.setPaused.
type PipelineSetPausedParams struct {
	IssueNumber int  `json:"issueNumber"`
	Paused      bool `json:"paused"`
	// Repo scopes the pause to a single repo's run in a multi-repo workspace
	// (ADR-017 Decision 1). It is CORROBORATION, not addressing: the run
	// identity alone is globally unique, and a repo that disagrees with the
	// resolved entry's yields run_not_found and mutates nothing (Decision 3).
	// Empty means "not asserted" rather than "asserted empty". Appended after
	// IssueNumber/Paused (with omitempty) so the generated positional signature
	// keeps the existing 2-arg callers compiling — see
	// docs/decisions/017-runtime-identity-keying.md.
	Repo string `json:"repo,omitempty"`
	// RunID is the run identity the server keys on (ADR-017 step 4, Decision
	// 1). REQUIRED whenever issueNumber is non-zero: the server refuses an
	// absent value run_id_required and a non-canonical one run_id_invalid,
	// before the value is used for anything. This is the ADMINISTRATIVE class
	// (Decision 3), so it resolves and never invents — an id with neither a
	// live entry nor a snapshot on disk is run_not_found. The `omitempty` tag
	// survives only for the operator-wide arm below, where issueNumber is 0 and
	// the call names no run at all.
	RunID string `json:"runId,omitempty"`
}

// PipelineGetStateParams are parameters for pipeline.getState.
type PipelineGetStateParams struct {
	Owner       string `json:"owner"`
	Repo        string `json:"repo"`
	IssueNumber int    `json:"issueNumber"`
}

// --- Recovery transaction methods (#794) ---

// RecoveryRequest is the identity a state-changing recovery action must carry.
// It names the exact repository, issue, run, branch, worktree, stage and phase
// plus the SHA-256 of the snapshot the operator was looking at. Nothing in it
// is ever used to select a target until validateRecoveryRequest has passed.
type RecoveryRequest struct {
	Repo           string `json:"repo"`
	Issue          int    `json:"issue"`
	RunID          string `json:"runId"`
	Branch         string `json:"branch"`
	Worktree       string `json:"worktree,omitempty"`
	Stage          string `json:"stage"`
	Phase          string `json:"phase,omitempty"`
	SnapshotSHA256 string `json:"snapshotSha256"`
}

// RecoveryClaimParams are parameters for pipeline.recoveryClaim.
type RecoveryClaimParams struct {
	Request RecoveryRequest `json:"request"`
}

// RecoveryClaimResult is the lease a successful claim returns.
type RecoveryClaimResult struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expiresAt"`
}

// RecoveryReleaseParams are parameters for pipeline.recoveryRelease.
type RecoveryReleaseParams struct {
	RunID string `json:"runId"`
	Token string `json:"token"`
}

// ProviderKeyAcquireParams are parameters for providerKey.acquire (#4226):
// one extension-run stage asking the provider-key gate for the stored key.
// Adapter is the adapter the extension will spawn (empty predicts it);
// EstimateUSD is the stage's cost estimate (zero asks the router).
type ProviderKeyAcquireParams struct {
	RunID       string  `json:"runId"`
	Repo        string  `json:"repo"`
	IssueNumber int     `json:"issueNumber"`
	Stage       string  `json:"stage"`
	Adapter     string  `json:"adapter,omitempty"`
	EstimateUSD float64 `json:"estimateUsd,omitempty"`
}

// ProviderKeyAcquireResult is the gate's answer. A grant carries GrantID and
// ProviderEnvFile, the one-shot 0600 file holding the key; the key itself is
// never in this payload. Halt means the stage must not run. Reason is
// the gate's reason code, or prose when Halt is set: a Reason that contains
// orchestrator.BlockedDependencyMarker is a hold for the operator's funding
// decision (#4245), so the run is deferred; any other is on_exhausted: halt.
type ProviderKeyAcquireResult struct {
	GrantID         string `json:"grantId,omitempty"`
	ProviderEnvFile string `json:"providerEnvFile,omitempty"`
	Fingerprint     string `json:"fingerprint,omitempty"`
	Halt            bool   `json:"halt"`
	Reason          string `json:"reason,omitempty"`
}

// ProviderKeySettleParams are parameters for providerKey.settle: Applied says
// whether the attempt ran with the granted env, CostUSD is the cost of the one
// attempt that ran under this grant (a retry settles its own) and
// BillingRejected whether the provider refused it for billing.
type ProviderKeySettleParams struct {
	GrantID         string  `json:"grantId"`
	RunID           string  `json:"runId"`
	Applied         bool    `json:"applied"`
	CostUSD         float64 `json:"costUsd"`
	BillingRejected bool    `json:"billingRejected,omitempty"`
}

// RecoveryExecuteParams are parameters for pipeline.recoveryExecute.
type RecoveryExecuteParams struct {
	RunID  string `json:"runId"`
	Token  string `json:"token"`
	Action string `json:"action"`
}

// RecoveryExecuteResult reports which journal steps completed.
type RecoveryExecuteResult struct {
	Action         string   `json:"action"`
	CompletedSteps []string `json:"completedSteps"`
	SkippedSteps   []string `json:"skippedSteps"`
}

// --- Queue methods ---

// QueueAddParams are parameters for queue.add.
type QueueAddParams struct {
	Owner       string   `json:"owner"`
	Repo        string   `json:"repo"`
	IssueNumber int      `json:"issueNumber"`
	Title       string   `json:"title,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	Priority    string   `json:"priority,omitempty"`
	// RemoteRunID carries the platform-assigned run_id from a dashboard trigger
	// ack, so the scheduler adopts it instead of minting a fresh one. Without
	// this the command's ack runId and the synced pipeline-run id diverge and a
	// dashboard "view run" deep-link 404s. The scheduler already prefers a
	// queue item's RemoteRunID (#3557); this just lets the enqueue populate it.
	// See #4120.
	RemoteRunID string `json:"remoteRunId,omitempty"`
	// RemoteRunAttached queues the item as the operator's own work that also
	// serves RemoteRunID (#2344): a dispatched item the run was attached to,
	// queued again. Cancelling the run then detaches it instead of removing
	// the item. Ignored without RemoteRunID.
	RemoteRunAttached bool `json:"remoteRunAttached,omitempty"`
	// Adapter and Model are a remote run request's pin (#1656, ADR-022 § 2):
	// the `trigger` payload's `adapter` and `model`, which the caller has
	// already put through queue.validatePin. queue.add validates them again in
	// full and queues a pinned item only if the issue is not already queued,
	// under one lock.
	Adapter string `json:"adapter,omitempty"`
	Model   string `json:"model,omitempty"`
	// Visibility is who reads the item's run on the hosted service (#2400):
	// "team" (the default when empty) or "private", chosen by the member who
	// queues it or carried by a remote trigger. Anything else is refused. A
	// private request for an issue already waiting raises that item.
	Visibility string `json:"visibility,omitempty"`
	// OpenPRNumber is the issue's open PR from an autonomous dispatch (#2541),
	// so the run resumes at pr-merge. Zero or negative is ignored.
	OpenPRNumber int `json:"openPrNumber,omitempty"`
}

// QueueValidatePinParams are parameters for queue.validatePin: a remote run
// request's `adapter` and `model`, exactly as the `trigger` payload carries
// them (#1656).
type QueueValidatePinParams struct {
	Adapter string `json:"adapter,omitempty"`
	Model   string `json:"model,omitempty"`
	// Owner, Repo and IssueNumber name the issue the trigger would queue, so
	// a pin for an issue that is already queued is refused before the ack
	// rather than dropped after it, and the performance ceiling is read from
	// that repository's workspace.
	Owner       string `json:"owner,omitempty"`
	Repo        string `json:"repo,omitempty"`
	IssueNumber int    `json:"issueNumber,omitempty"`
}

// QueueValidatePinResult is the result for queue.validatePin. Reason is the
// refusal's public detail for the command ack — a fixed category and at most
// an adapter id or variable names (orchestrator.RemotePinPublic); the full
// reason is logged locally only. Empty when OK is true.
type QueueValidatePinResult struct {
	OK     bool   `json:"ok"`
	Reason string `json:"reason,omitempty"`
}

// PlatformWorkspaceThrottleResult is the platform workspace throttle this
// daemon follows (#2352), for a process that registers no agent of its own:
// a headless scheduler asks the workspace's daemon over the socket. Known is
// true once the daemon has read the throttle; Throttle is then the throttle
// in force, or null for none. With Known false, Unread tells why: true while
// the daemon follows the throttle but has not read it yet (its agent is not
// registered yet, its first read is in flight, or every read so far failed),
// so a caller keeps the throttle it learned before; false when the daemon
// follows no throttle (it is not connected to the platform).
type PlatformWorkspaceThrottleResult struct {
	Known    bool                        `json:"known"`
	Unread   bool                        `json:"unread,omitempty"`
	Throttle *platform.WorkspaceThrottle `json:"throttle"`
}

// QueueRemoveParams are parameters for queue.remove. An issue number names an
// issue only within one repository, so Repo ("owner/name") scopes the removal
// to that repository's item (#2382). An empty Repo removes every item with the
// number: the form the CLI's `queue remove N` uses.
type QueueRemoveParams struct {
	IssueNumber int    `json:"issueNumber"`
	Repo        string `json:"repo,omitempty"`
}

// QueueRemoveRemoteRunParams are parameters for queue.removeRemoteRun
// (#2344): the platform run id of the trigger whose queued item is removed.
type QueueRemoveRemoteRunParams struct {
	RemoteRunID string `json:"remoteRunId"`
}

// QueueRemoveRemoteRunResult reports whether queue.removeRemoteRun took the
// run off the queue: its own item removed, or the operator's item it was
// attached to detached from it. False when no item carries the run id, or a
// dispatch already took the run's own item.
type QueueRemoveRemoteRunResult struct {
	Removed bool `json:"removed"`
}

// QueueDropProcessingParams are the parameters for queue.dropProcessing, what
// a window reload or close does to the queue (#2396).
type QueueDropProcessingParams struct {
	// HandBack names the dispatches the window had dequeued but not begun to
	// start. Their items go back to waiting, serving the platform run each
	// dispatch served, instead of being removed with the runs that end.
	HandBack []QueueHandBackRef `json:"handBack,omitempty"`
	// Unanswered lists the dispatch tokens of the window's dequeues whose
	// answer it had not read (queue.dequeueIndependent's dispatch). Their
	// items never reached a dispatch, so they go back to waiting too.
	Unanswered []string `json:"unanswered,omitempty"`
}

// QueueHandBackRef is one dispatch queue.dropProcessing puts back to waiting:
// its queue item, by repository and issue number, and the platform run it
// serves (an empty remoteRunId serves none).
type QueueHandBackRef struct {
	Repo              string `json:"repo"`
	IssueNumber       int    `json:"issueNumber"`
	RemoteRunID       string `json:"remoteRunId,omitempty"`
	RemoteRunAttached bool   `json:"remoteRunAttached,omitempty"`
	// Visibility "private" raises the item to private (#2400): a private
	// remote run the window attached to the dispatch. Any other value leaves
	// the item as it is.
	Visibility string `json:"visibility,omitempty"`
}

// QueueDropProcessingResult reports how many dispatched ("processing") items
// queue.dropProcessing removed and how many it put back to waiting (#2396).
type QueueDropProcessingResult struct {
	Dropped int `json:"dropped"`
	Kept    int `json:"kept"`
}

// QueueCompleteParams are parameters for queue.complete — the terminal
// counterpart to queue.dequeueIndependent.
//
// Repo is required and is not redundant with IssueNumber: completion must only
// clear the item this run actually dequeued. queue.remove matches on issue
// number alone, so in a multi-repo workspace it would happily delete a
// same-numbered item belonging to a different repository, and it would delete a
// *pending* re-queue of the same issue that arrived while the run was in
// flight. queue.complete matches repo + number + status=="processing".
type QueueCompleteParams struct {
	// Repo is the "owner/name" identity carried on the dequeued item.
	Repo        string `json:"repo"`
	IssueNumber int    `json:"issueNumber"`
	// Held is true when the run was held for a provider-key funding decision
	// (#4245): the item goes back to pending instead of leaving the queue.
	Held bool `json:"held,omitempty"`
}

// QueueRunningRef identifies an in-flight pipeline by repo + issue number so
// the scheduler can enforce per-repo concurrency caps when dequeuing.
type QueueRunningRef struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
}

// QueueDequeueIndependentParams are parameters for queue.dequeueIndependent.
type QueueDequeueIndependentParams struct {
	MaxSlots int `json:"maxSlots"`
	// RunningItems is the set of currently in-flight issues with their repos.
	// Repo is required for per-repo cap enforcement (the IPC dispatch path
	// tracks the running set, not the Go scheduler).
	RunningItems []QueueRunningRef `json:"runningItems"`
	// Dispatch is a token the caller mints for this dequeue (#2396). The items
	// it marks remember it, so a window that closes before reading the answer
	// can name it in queue.dropProcessing and get those items back.
	Dispatch string `json:"dispatch,omitempty"`
}

// QueueEnqueueEpicParams are parameters for queue.enqueueEpic.
type QueueEnqueueEpicParams struct {
	Owner      string   `json:"owner"`
	Repo       string   `json:"repo"`
	EpicNumber int      `json:"epicNumber"`
	Title      string   `json:"title,omitempty"`
	Labels     []string `json:"labels,omitempty"`
	// EligibleSubIssues is an optional whitelist of sub-issues the caller has
	// already filtered by project-board status / open-PR presence, each named
	// by repository and number: an epic's sub-issues can share a number across
	// repositories (#2382). When non-empty, EnqueueEpic only enqueues the
	// sub-issues it names. When nil or empty, the full set of open sub-issues
	// is enqueued (autonomous path).
	// @see Issue #2992 — epic drag filter
	EligibleSubIssues []QueueIssueRef `json:"eligibleSubIssues,omitempty"`
	// Visibility is "private" when the member queuing the epic chose private
	// (#2400): each sub-issue runs private. "team" or empty otherwise;
	// anything else is refused.
	Visibility string `json:"visibility,omitempty"`
}

// QueueIssueRef names one issue by repository ("owner/name") and number. An
// empty Repo means the epic's own repository.
type QueueIssueRef struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
}

// --- Git methods ---

// GitCurrentBranchParams are parameters for git.currentBranch.
type GitCurrentBranchParams struct {
	WorkDir string `json:"workDir,omitempty"`
}

// GitCheckoutParams are parameters for git.checkout.
type GitCheckoutParams struct {
	Branch  string `json:"branch"`
	WorkDir string `json:"workDir,omitempty"`
}

// GitComposeBranchNameParams are parameters for git.composeBranchName.
//
// Repo-independent by design (#889): composing a name reads nothing from a
// worktree, so there is no WorkDir and no way for the call to fail on a repo
// the caller has not opened yet. That matters because the extension composes
// BEFORE it creates the worktree it will use.
type GitComposeBranchNameParams struct {
	IssueNumber int      `json:"issueNumber"`
	Title       string   `json:"title"`
	Labels      []string `json:"labels,omitempty"`
}

// GitComposeBranchNameResult is the result for git.composeBranchName.
type GitComposeBranchNameResult struct {
	Name string `json:"name"`
}

// GitBranchCreateParams are parameters for git.branchCreate.
type GitBranchCreateParams struct {
	Name    string `json:"name"`
	WorkDir string `json:"workDir,omitempty"`
}

// GitBranchDeleteParams are parameters for git.branchDelete.
type GitBranchDeleteParams struct {
	Name    string `json:"name"`
	WorkDir string `json:"workDir,omitempty"`
}

// GitBranchCleanupParams are parameters for git.branchCleanup (local + remote).
type GitBranchCleanupParams struct {
	Name    string `json:"name"`
	WorkDir string `json:"workDir,omitempty"`
}

// GitCleanupMergedBranchesParams are parameters for git.cleanupMergedBranches.
type GitCleanupMergedBranchesParams struct {
	WorkDir string `json:"workDir,omitempty"`
}

// GitCleanupMergedBranchesResult is the result for git.cleanupMergedBranches.
type GitCleanupMergedBranchesResult struct {
	Deleted []string `json:"deleted"`
	Count   int      `json:"count"`
}

// GitListRemoteBranchesParams are parameters for git.listRemoteBranches.
type GitListRemoteBranchesParams struct {
	WorkDir string `json:"workDir,omitempty"`
}

// GitStatusParams are parameters for git.status.
type GitStatusParams struct {
	WorkDir string `json:"workDir,omitempty"`
}

// GitCommitParams are parameters for git.commit.
type GitCommitParams struct {
	Message string `json:"message"`
	WorkDir string `json:"workDir,omitempty"`
}

// GitLogParams are parameters for git.log.
type GitLogParams struct {
	Limit   int    `json:"limit,omitempty"`
	WorkDir string `json:"workDir,omitempty"`
}

// GitDiffParams are parameters for git.diff.
type GitDiffParams struct {
	WorkDir string `json:"workDir,omitempty"`
}

// GitFetchParams are parameters for git.fetch.
type GitFetchParams struct {
	Prune   bool   `json:"prune,omitempty"`
	WorkDir string `json:"workDir,omitempty"`
}

// GitPushParams are parameters for git.push.
type GitPushParams struct {
	WorkDir string `json:"workDir,omitempty"`
}

// GitAbortPipelineParams are parameters for git.abortPipeline.
//
// WorkDir is required, not optional: both this verb and git.resetPipeline
// destroy working-tree state, and an omitted workDir used to resolve to the
// workspace root (#298). Dropping `omitempty` makes the generated client
// demand it at compile time rather than leaving the server to reject it at
// runtime.
type GitAbortPipelineParams struct {
	FeatureBranch string `json:"featureBranch"`
	WorkDir       string `json:"workDir"`
}

// GitResetPipelineParams are parameters for git.resetPipeline. WorkDir is
// required — see GitAbortPipelineParams.
type GitResetPipelineParams struct {
	WorkDir string `json:"workDir"`
}

// --- Issue mutation methods (additional) ---

// IssueCreateParams are parameters for issue.create.
type IssueCreateParams struct {
	Owner      string   `json:"owner"`
	Repo       string   `json:"repo"`
	Title      string   `json:"title"`
	Body       string   `json:"body"`
	Labels     []string `json:"labels,omitempty"`
	GitHubUser string   `json:"githubUser,omitempty"`
}

// IssueCloseParams are parameters for issue.close.
type IssueCloseParams struct {
	Owner      string `json:"owner"`
	Repo       string `json:"repo"`
	Number     int    `json:"number"`
	GitHubUser string `json:"githubUser,omitempty"`
}

// IssueReopenParams are parameters for issue.reopen.
type IssueReopenParams struct {
	Owner      string `json:"owner"`
	Repo       string `json:"repo"`
	Number     int    `json:"number"`
	GitHubUser string `json:"githubUser,omitempty"`
}

// --- PR mutation methods ---

// PRListParams are parameters for pr.list.
type PRListParams struct {
	Owner      string `json:"owner"`
	Repo       string `json:"repo"`
	State      string `json:"state,omitempty"`
	HeadRef    string `json:"headRef,omitempty"`
	GitHubUser string `json:"githubUser,omitempty"`
}

// PRMergeParams are parameters for pr.merge.
type PRMergeParams struct {
	Owner      string `json:"owner"`
	Repo       string `json:"repo"`
	PRNodeID   string `json:"prNodeId"`
	Strategy   string `json:"strategy,omitempty"` // defaults to SQUASH
	GitHubUser string `json:"githubUser,omitempty"`
}

// PRCreateParams are parameters for pr.create.
type PRCreateParams struct {
	Owner      string `json:"owner"`
	Repo       string `json:"repo"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	HeadRef    string `json:"headRef"`
	BaseRef    string `json:"baseRef"`
	GitHubUser string `json:"githubUser,omitempty"`
}

// --- Project field methods ---

// ProjectSyncStatusParams are parameters for project.syncStatus.
type ProjectSyncStatusParams struct {
	Owner         string `json:"owner"`
	ProjectNumber int    `json:"projectNumber"`
	Repo          string `json:"repo"`
	IssueNumber   int    `json:"issueNumber"`
	Status        string `json:"status"`
	OwnerType     string `json:"ownerType,omitempty"`
	GitHubUser    string `json:"githubUser,omitempty"`
}

// ProjectSyncIterationParams are parameters for project.syncIteration.
type ProjectSyncIterationParams struct {
	Owner         string `json:"owner"`
	ProjectNumber int    `json:"projectNumber"`
	Repo          string `json:"repo"`
	IssueNumber   int    `json:"issueNumber"`
	Iteration     string `json:"iteration"`
	OwnerType     string `json:"ownerType,omitempty"`
	GitHubUser    string `json:"githubUser,omitempty"`
}

// ProjectSetHoursParams are parameters for project.setHours.
type ProjectSetHoursParams struct {
	Owner         string  `json:"owner"`
	ProjectNumber int     `json:"projectNumber"`
	Repo          string  `json:"repo"`
	IssueNumber   int     `json:"issueNumber"`
	Hours         float64 `json:"hours"`
	OwnerType     string  `json:"ownerType,omitempty"`
	GitHubUser    string  `json:"githubUser,omitempty"`
}

// ProjectAddItemParams are parameters for project.addItem.
type ProjectAddItemParams struct {
	Owner         string `json:"owner"`
	ProjectNumber int    `json:"projectNumber"`
	Repo          string `json:"repo"`
	IssueNumber   int    `json:"issueNumber"`
	OwnerType     string `json:"ownerType,omitempty"`
	GitHubUser    string `json:"githubUser,omitempty"`
}

// --- Platform methods ---

// PlatformStatusParams are parameters for platform.status.
type PlatformStatusParams struct{}

// LicenseValidateParams are parameters for platform.license.
type LicenseValidateParams struct{}

// PlatformResolveSkillParams are parameters for platform.resolveSkill.
type PlatformResolveSkillParams struct {
	SkillID         string `json:"skillId"`
	Model           string `json:"model,omitempty"`
	ComplexityScore int    `json:"complexityScore,omitempty"`
	IssueType       string `json:"issueType,omitempty"`
	SizeLabel       string `json:"sizeLabel,omitempty"`
}

// PlatformValidateLicenseParams are parameters for platform.validateLicense.
type PlatformValidateLicenseParams struct {
	LicenseKey string `json:"licenseKey"`
	MachineID  string `json:"machineId,omitempty"`
	Hostname   string `json:"hostname,omitempty"`
	Platform   string `json:"platform,omitempty"`
}

// PlatformStartTrialParams are parameters for platform.startTrial.
type PlatformStartTrialParams struct {
	// AccessToken is the device-flow JWT applied as a per-call bearer (the trial
	// endpoint is JWT-only — a license key is not accepted). Never logged.
	AccessToken string `json:"accessToken"`
}

// PlatformRequestDeviceKeyParams are parameters for platform.requestDeviceKey
// (#1883).
type PlatformRequestDeviceKeyParams struct {
	// AccessToken is the signed-in user's session JWT, applied as a per-call
	// bearer (the device-key endpoint is JWT-only). Never logged.
	AccessToken string `json:"accessToken"`
	// MachineID, Hostname and Platform are the same machine fields the editor
	// sends to platform.validateLicense; empty ones are filled from this host.
	MachineID string `json:"machineId,omitempty"`
	Hostname  string `json:"hostname,omitempty"`
	Platform  string `json:"platform,omitempty"`
}

// PlatformReloadLicenseResult is the result of platform.reloadLicense (#1883):
// what the running daemon holds after re-resolving the stored license key.
type PlatformReloadLicenseResult struct {
	// LicensePresent is true when the daemon's platform client holds a key.
	LicensePresent bool `json:"licensePresent"`
	// Adopted is true when this call installed a key the daemon lacked.
	Adopted bool `json:"adopted"`
	// Source names where the re-resolved key came from (keychain, config,
	// flag/env), or "absent".
	Source string `json:"source"`
	// BridgeAttached is true when the Action Center platform bridge is active.
	BridgeAttached bool `json:"bridgeAttached"`
}

// PlatformSubmitAnalyticsParams are parameters for platform.submitAnalytics.
type PlatformSubmitAnalyticsParams struct {
	EventType string                 `json:"eventType"`
	Payload   map[string]interface{} `json:"payload,omitempty"`
	Timestamp string                 `json:"timestamp,omitempty"` // ISO 8601
}

// PlatformGetUsageSummaryParams are parameters for platform.getUsageSummary.
type PlatformGetUsageSummaryParams struct{}

// PlatformSyncTelemetryParams are parameters for platform.syncTelemetry.
type PlatformSyncTelemetryParams struct {
	// Limit is the maximum number of recent run records to sync. Default 50.
	Limit int `json:"limit,omitempty"`
	// DaysBack is how many days of history files to scan. Default 7.
	DaysBack int `json:"daysBack,omitempty"`
	// Repo filters records to a specific repo ("owner/repo"). Empty = all.
	Repo string `json:"repo,omitempty"`
}

// PlatformSyncTelemetryResult is the result of platform.syncTelemetry.
type PlatformSyncTelemetryResult struct {
	Synced int      `json:"synced"`
	Failed int      `json:"failed"`
	Errors []string `json:"errors,omitempty"`
}

// PlatformCostAnalyticsParams are parameters for platform.getCostAnalytics.
type PlatformCostAnalyticsParams struct {
	// StartDate filters results to this start date (YYYY-MM-DD). Empty = no lower bound.
	StartDate string `json:"startDate,omitempty"`
	// EndDate filters results to this end date (YYYY-MM-DD). Empty = no upper bound.
	EndDate string `json:"endDate,omitempty"`
}

// PlatformInquiryScorecardParams are parameters for platform.getInquiryScorecard
// (#2911). An unset field is not sent, so the platform applies its default.
type PlatformInquiryScorecardParams struct {
	// Window is a day count such as "30d".
	Window string `json:"window,omitempty"`
	// Floor is the impact ratio under which a class is weak, 0..1.
	Floor *float64 `json:"floor,omitempty"`
	// MinSample is the fewest answers a class needs to be judged weak.
	MinSample *int `json:"minSample,omitempty"`
}

// The messages platform.getInquiryScorecard refuses with. They cross the
// socket as text, so the CLI tells the cases apart by them.
const (
	ErrMsgPlatformNotConfigured = "platform client not configured"
	ErrMsgPlatformNotSignedIn   = "not signed in to the platform"
)

// PlatformAnalyticsRunsParams are parameters for platform.getAnalyticsRuns.
//
// Cursor and Limit are the only parameters GET /v1/analytics/runs declares.
// The date/outcome/branch filters that used to live here were accepted by this
// method, forwarded to the endpoint, and dropped by its query schema — the
// Runs tab labelled an unfiltered page as filtered. They are removed rather
// than emulated client-side, which would only filter the current page.
// PlatformGetRunVisibilityParams are parameters for
// platform.getRunVisibility (#2400): the run whose visibility the hosted
// service recorded, by its issue number and the run id its events carry.
type PlatformGetRunVisibilityParams struct {
	IssueNumber int    `json:"issueNumber"`
	RunID       string `json:"runId"`
}

type PlatformAnalyticsRunsParams struct {
	// Cursor is the pagination cursor from the previous page response.
	Cursor string `json:"cursor,omitempty"`
	// Limit is the maximum number of entries to return per page.
	Limit int `json:"limit,omitempty"`
}

// PlatformGetAnalyticsTrendsParams are parameters for platform.getAnalyticsTrends.
type PlatformGetAnalyticsTrendsParams struct {
	// Period is the date range the Trends tab offers: "30d" | "90d" | "180d",
	// defaulting to "30d". It is a UI-level selector, NOT a wire parameter —
	// GET /v1/analytics/trends has no `period`; the service translates this
	// into the dateFrom/dateTo bounds the endpoint does declare.
	Period string `json:"period,omitempty"`
}

// PlatformAuditGenerateReportParams are parameters for platform.auditGenerateReport (#3322).
type PlatformAuditGenerateReportParams struct {
	// ReportType is the compliance standard: "soc2" | "iso27001".
	ReportType string `json:"reportType"`
	// StartDate is the period start in YYYY-MM-DD format.
	StartDate string `json:"startDate"`
	// EndDate is the period end in YYYY-MM-DD format.
	EndDate string `json:"endDate"`
	// Format is the output format: "pdf".
	Format string `json:"format"`
}

// PlatformAuditListReportsParams are parameters for platform.auditListReports (#3322).
//
// Deliberately empty: GET /v1/audit/reports takes no parameters. It returns the
// account's newest 50 reports, and the cursor and limit this carried were
// dropped on the floor by the route while the tab rendered pagination controls
// from a has-more flag the response never contained (#803).
type PlatformAuditListReportsParams struct{}

// PlatformAuditGetReportParams are parameters for platform.auditGetReport (#3322).
type PlatformAuditGetReportParams struct {
	// ReportID is the ID of the report to fetch.
	ReportID string `json:"reportId"`
}

// PlatformAuditDownloadReportParams are parameters for platform.auditDownloadReport (#803).
type PlatformAuditDownloadReportParams struct {
	// ReportID is the ID of the report whose artifact is requested.
	ReportID string `json:"reportId"`
}

// AuditGetRetentionConfigParams are parameters for audit.getRetentionConfig (#3323).
type AuditGetRetentionConfigParams struct{}

// AuditUpdateRetentionConfigParams are parameters for audit.updateRetentionConfig (#3323).
type AuditUpdateRetentionConfigParams struct {
	// RetentionDays is the new retention period in days (1–3650).
	RetentionDays int `json:"retentionDays"`
}

// AuditVerifyIntegrityParams are parameters for audit.verifyIntegrity (#3323).
type AuditVerifyIntegrityParams struct {
	// WindowDays is the verification window: 30, 90, or 365.
	WindowDays int `json:"windowDays"`
}

// PlatformGetTeamMembersParams are parameters for platform.getTeamMembers.
type PlatformGetTeamMembersParams struct{}

// PlatformCreatePortalSessionParams are parameters for platform.createPortalSession.
type PlatformCreatePortalSessionParams struct{}

// PlatformHealthCheckParams are parameters for platform.healthCheck.
type PlatformHealthCheckParams struct{}

// PlatformAuthDeviceCodeParams are parameters for platform.authDeviceCode.
// No params needed — device code request has no body.
type PlatformAuthDeviceCodeParams struct{}

// PlatformAuthDeviceTokenParams are parameters for platform.authDeviceToken.
type PlatformAuthDeviceTokenParams struct {
	DeviceCode string `json:"deviceCode"`
}

// PlatformAuthGithubParams are parameters for platform.authGithub.
type PlatformAuthGithubParams struct {
	GithubAccessToken string `json:"githubAccessToken"`
}

// PlatformAuthRefreshParams are parameters for platform.authRefresh.
type PlatformAuthRefreshParams struct {
	RefreshToken string `json:"refreshToken"`
}

// PlatformAuthSignoutParams are parameters for platform.authSignout.
type PlatformAuthSignoutParams struct {
	RefreshToken string `json:"refreshToken"`
}

// PlatformSetTelemetryConsentParams are parameters for
// platform.setTelemetryConsent: the editor's telemetry consent.
type PlatformSetTelemetryConsentParams struct {
	Enabled bool `json:"enabled"`
	// Streams are the telemetry streams the editor allows
	// (nightgauge.telemetry.streams). Absent leaves them as they were; an
	// empty list allows none.
	Streams []string `json:"streams,omitempty"`
}

// PlatformSetSessionTokenParams are parameters for platform.setSessionToken.
// An empty Token clears the credential (sign-out), leaving the client on its
// API-key/license-key fallback.
type PlatformSetSessionTokenParams struct {
	Token string `json:"token"`
}

// --- Auth methods ---

// AuthExchangeGitHubParams are parameters for auth.exchangeGitHub.
type AuthExchangeGitHubParams struct {
	GithubToken string `json:"github_token"`
}

// AuthDeviceFlowStartParams are parameters for auth.deviceFlowStart.
type AuthDeviceFlowStartParams struct{}

// AuthDeviceFlowPollParams are parameters for auth.deviceFlowPoll.
type AuthDeviceFlowPollParams struct {
	DeviceCode string `json:"device_code"`
}

// AuthRefreshParams are parameters for auth.refresh.
type AuthRefreshParams struct {
	RefreshToken string `json:"refresh_token"`
}

// --- Pipeline state notification methods (HeadlessOrchestrator path) ---

// PipelineNotifyStageTransitionParams are parameters for pipeline.notifyStageTransition.
type PipelineNotifyStageTransitionParams struct {
	Repo        string `json:"repo"`
	IssueNumber int    `json:"issueNumber"`
	Stage       string `json:"stage"`
	Status      string `json:"status"` // "initialized" | "running" | "model-resolved" | "complete" | "failed" | "skipped" | "deferred"
	Title       string `json:"title,omitempty"`
	Branch      string `json:"branch,omitempty"`
	BaseBranch  string `json:"baseBranch,omitempty"`
	Error       string `json:"error,omitempty"`
	// Per-stage usage for "complete" transitions, populated by the extension
	// from its accumulated stage usage (PipelineStateService.tokens.per_stage).
	// Previously the notify path completed stages with hardcoded zeros (#227),
	// so runtime-{issue}-{runId}.json and platform telemetry reported 0 in / 0 out / $0.
	// InputTokens excludes cache reads (CacheReadTokens is a separate field);
	// CompleteStageWithCost combines them, matching the scheduler path.
	InputTokens     int `json:"inputTokens,omitempty"`
	OutputTokens    int `json:"outputTokens,omitempty"`
	CacheReadTokens int `json:"cacheReadTokens,omitempty"`
	// CacheCreationTokens is the combined cache-write count. The TTL fields
	// preserve Anthropic's billing split; an omitted split is attributed to 5m.
	CacheCreationTokens   int     `json:"cacheCreationTokens,omitempty"`
	CacheCreation5mTokens int     `json:"cacheCreation5mTokens,omitempty"`
	CacheCreation1hTokens int     `json:"cacheCreation1hTokens,omitempty"`
	CostUsd               float64 `json:"costUsd,omitempty"`
	// Model is the model that ACTUALLY served the stage per the CLI stream
	// (skillRunner servedModel / modelDecision, #91). Threaded here (#268) so
	// the notify handler records it as the runtime's per-stage StageModel and
	// BuildV2Record attributes each stage's ModelSelection — otherwise the V2
	// history record carries a null per-stage model on the VSCode-orchestrated
	// path and the platform's by-model cost breakdown (cost_events.model_id)
	// buckets every stage as 'unknown'.
	Model string `json:"model,omitempty"`
	// Adapter is the adapter/runtime that executed the stage (claude | codex |
	// gemini | gemini-sdk | copilot | grok | opencode). Threaded here (#268)
	// so the notify handler records it as the runtime's per-stage StageAdapter;
	// BuildV2Record projects it onto V2StageTokens.Adapter, which the platform
	// mapper emits as StageMetric.provider (V5) — the wire field the platform
	// persists to cost_events.provider and backfills onto pipeline_events.adapter
	// (the source of the dashboard's Adapter Mix donut). Empty maps to
	// adapter-unknown, never defaulted to claude.
	Adapter string `json:"adapter,omitempty"`
	// ServedModel / ServedEffort / ServedThinking are the executor's RAW
	// first-party report (#888), threaded verbatim and possibly empty.
	//
	// They are NOT the same thing as Model above. Model is
	// `result.servedModel ?? modelDecision.model` — the served value when the
	// stream reported one, otherwise the REQUESTED model — which is right for
	// per-stage attribution and wrong for the served_* fields, whose whole
	// contract (#580) is "observed, or honestly absent". Recording Model into
	// StageServedModels would manufacture an observation that never happened,
	// so the extension sends the unfallen-back values on their own fields and
	// the handler records them exactly as the scheduler records
	// result.ServedModel: verbatim, empty included.
	ServedModel    string `json:"servedModel,omitempty"`
	ServedEffort   string `json:"servedEffort,omitempty"`
	ServedThinking string `json:"servedThinking,omitempty"`
	// PluginVersion is the Nightgauge Claude plugin version the stage's
	// system/init reported (#2723), verbatim. Empty means it reported none.
	PluginVersion string `json:"pluginVersion,omitempty"`
	// StagePid is the advisory OS pid of the process executing the stage (ADR-017
	// §7.2). Advisory, not an identity — omitempty is fine.
	//
	// Produced by the extension since step 3 (PipelineStateService.startStage,
	// fed by skillRunner's onStageChildSpawned) and consumed since step 5:
	// notifyStageTransition records it with rt.SetStageChild, which is the
	// liveness ladder's arm 3 for the extension population. A stage-terminal
	// transition sends 0; `model-resolved`, `skipped` and `deferred` omit the
	// field, which is the same zero and means the same thing — no child is
	// executing this run right now.
	StagePid int `json:"stagePid,omitempty"`
	// RunID is the run identity the server keys on (ADR-017 step 4, Decision
	// 1). REQUIRED: an absent value is refused run_id_required and a
	// non-canonical one run_id_invalid, checked before the value becomes a map
	// key or a filename component. RUN-PROGRESS class (Decision 3) — a caller
	// describing its OWN run, so an unknown id adopts
	// runtime-{issue}-{runId}.json when one exists. `omitempty` is a wire
	// economy, not an optionality: the server refuses the empty string.
	RunID string `json:"runId,omitempty"`
	// RemoteRunID is the platform run id of the trigger this run serves, when
	// it serves one (the ack runId the slot adopted as its remoteRunId). It is
	// correlation, not identity (ADR-017 Decision 2): the server uses it only
	// to find the queue item queued for that trigger and record its remote
	// run request pin on this run (#1656). A run without it never inherits a
	// pin, even for the same issue.
	RemoteRunID string `json:"remoteRunId,omitempty"`
	// Visibility "private" marks the run private on the hosted service
	// (#2400); the slot sends it on every transition of a run its member
	// started private. It raises the run's visibility and never lowers it, so
	// a transition without it changes nothing. Read on the first transition,
	// before the run's first platform event is built.
	Visibility string `json:"visibility,omitempty"`
	// PeakStepInputTokens, ContextWindowTokens and CompactionCount are an
	// editor-launched stage's context-window telemetry (#1668), sent on
	// "complete" only: the largest prompt one model step sent (input plus
	// cache read plus cache write, the max over steps, never a sum), the
	// context window the stage ran with, and the compaction events counted in
	// the run dir's events file. The handler records them with
	// RecordStageContext, as the scheduler path does (#1653), only when both
	// the peak and the window are present, and drops a notify whose values
	// are negative or whose peak exceeds 10x its window. CompactionCount is a
	// pointer so a counted 0 differs from "not counted".
	PeakStepInputTokens int  `json:"peakStepInputTokens,omitempty"`
	ContextWindowTokens int  `json:"contextWindowTokens,omitempty"`
	CompactionCount     *int `json:"compactionCount,omitempty"`
	// EstimatedCostUsd and EstimateBasis are the run's pre-flight estimate
	// (#3455), computed by the extension's runPreFlightBudgetCheck and sent on
	// the run's FIRST "running" transition only. The handler copies them onto
	// that stage_started platform event; any other transition omits them.
	EstimatedCostUsd *float64 `json:"estimatedCostUsd,omitempty"`
	EstimateBasis    string   `json:"estimateBasis,omitempty"`
}

// PipelineResolveStageBudgetsParams are parameters for
// pipeline.resolveStageBudgets (#1668): the stage an editor-launched dispatch
// runs, on which adapter and model. Repo ("owner/name") selects the
// repository whose .nightgauge config holds pipeline.stage_budgets; an
// unknown or empty repo falls back to the server's workspace root.
type PipelineResolveStageBudgetsParams struct {
	Repo    string `json:"repo"`
	Stage   string `json:"stage"`
	Adapter string `json:"adapter"`
	Model   string `json:"model,omitempty"`
}

// PipelineResolveStageBudgetsResult is the non-USD stage budget (#1652) the
// Go executor would enforce for the same dispatch. A positive ceiling binds;
// -1 means unlimited, which is only ever returned for a priced stage.
// ZeroCost reports a stage no USD cap can bind at $0 (a local or $0-priced
// model). ContextWindowTokens is the window the dispatch runs with, 0 when
// unknown (ADR-023 Q10). Warnings are the lines the executor logs for the
// dispatch, such as a refused -1.
type PipelineResolveStageBudgetsResult struct {
	MaxTurns            int      `json:"maxTurns"`
	MaxWallClockMs      int64    `json:"maxWallClockMs"`
	MaxTokens           int      `json:"maxTokens"`
	ZeroCost            bool     `json:"zeroCost"`
	ContextWindowTokens int      `json:"contextWindowTokens,omitempty"`
	Warnings            []string `json:"warnings,omitempty"`
}

// PipelineNotifyStageProgressParams are parameters for pipeline.notifyStageProgress.
// Emitted throttled (>=1 per 5s) by the TypeScript executor DURING a stage from
// a LIVE in-stage token/cost estimate (#233). Unlike notifyStageTransition's
// "complete" usage — which is authoritative, sourced from the terminal CLI
// `result` envelope — these are a growing-context snapshot: InputTokens and
// CacheReadTokens are latest-wins (the full context re-reported each turn),
// OutputTokens is summed per-turn, and CostUsd is pricing-table-computed.
// Best-effort and in-flight only: the handler never mutates CompletedStages, and
// the terminal "complete" transition reconciles the authoritative total. Model
// is attribution-only (optional).
type PipelineNotifyStageProgressParams struct {
	Repo            string  `json:"repo"`
	IssueNumber     int     `json:"issueNumber"`
	Stage           string  `json:"stage"`
	InputTokens     int     `json:"inputTokens,omitempty"`
	OutputTokens    int     `json:"outputTokens,omitempty"`
	CacheReadTokens int     `json:"cacheReadTokens,omitempty"`
	CostUsd         float64 `json:"costUsd,omitempty"`
	Model           string  `json:"model,omitempty"`
	// MergedPR marks this message as "the run's PR is forge-confirmed MERGED"
	// (#2730) rather than a token estimate.
	MergedPR int `json:"mergedPr,omitempty"`
	// Activity is the stage's latest tool step, as "<Tool> <basename>" or
	// just "<Tool>" (#3455). Callers must send only a tool name and a file or
	// directory basename, never a command or a pattern: it leaves the machine
	// on the run's activity line. The server only cuts it to one line of at
	// most 120 runes. Optional; absent keeps the phase label as the message.
	Activity string `json:"activity,omitempty"`
	// RunID is the run identity the server keys on (ADR-017 step 4, Decision
	// 1). REQUIRED: absent is run_id_required, non-canonical is
	// run_id_invalid. RUN-PROGRESS class (Decision 3), and the one Decision 4
	// names as the ordinary concurrent adopter — at >= 1 call per 5s it arrives
	// alongside the next transition for the same unknown id after a server
	// restart, and the per-id singleflight is what keeps the two from building
	// two runtimes.
	RunID string `json:"runId,omitempty"`
}

// PipelineNotifyStageAliveParams are parameters for pipeline.notifyStageAlive
// (#431). A liveness re-assertion for a stage with no child process in the
// extension host (the Codex interactive TUI): it refreshes the run's lease and
// re-persists its snapshot, and records nothing else.
type PipelineNotifyStageAliveParams struct {
	Repo        string `json:"repo"`
	IssueNumber int    `json:"issueNumber"`
	Stage       string `json:"stage"`
	// RunID is REQUIRED (ADR-017 Decision 1): absent is run_id_required,
	// non-canonical is run_id_invalid. RUN-PROGRESS class (Decision 3).
	RunID string `json:"runId,omitempty"`
}

// PipelineRecordBacktrackParams are parameters for pipeline.recordBacktrack
// (#3081). One backward stage transition the extension's orchestrator took.
// Go appends it to the run's RuntimeState, and the run record carries it as
// `backtracks`, so it outlives the extension's rebuilt PipelineState. It also
// moves every completed stage from toStage up to and including fromStage to
// supersededStages, because the rewind repeats them (#2844).
type PipelineRecordBacktrackParams struct {
	Repo        string `json:"repo"`
	IssueNumber int    `json:"issueNumber"`
	FromStage   string `json:"fromStage"`
	ToStage     string `json:"toStage"`
	SignalType  string `json:"signalType,omitempty"`
	Reason      string `json:"reason,omitempty"`
	// RunID is REQUIRED (ADR-017 Decision 1). RUN-PROGRESS class.
	RunID string `json:"runId,omitempty"`
}

// PipelineRecordStageGateResultParams are parameters for
// pipeline.recordStageGateResult (#377, ADR-017 R-1).
//
// THIS VERB EXISTS TO REMOVE A WRITER, NOT TO ADD A FEATURE. `nightgauge gate
// verify --record` is the one writer of a run's snapshot that lives in a
// DIFFERENT OS PROCESS from the IPC server, so the server's in-memory terminal
// latch cannot cover it. ADR-017 Decision 5 narrowed that exposure to a rename
// race — load-or-skip, terminal-refusal, and PersistExisting — and named the
// residual R-1. This verb closes the residual by routing the gate's result
// through the server whenever one is reachable, mirroring #316's discipline:
// the IPC server becomes the SINGLE AUTHORITATIVE WRITER of the runtime
// snapshot whenever it is alive, and the direct file write is reserved for the
// no-server path.
//
// RUN-PROGRESS CLASS (Decision 3): the gate CLI is spawned BY the run whose
// verdict it is recording, so it is a caller describing its OWN run — the same
// class as the transition and progress verbs, and adoption is safe for the same
// reason.
type PipelineRecordStageGateResultParams struct {
	Repo        string `json:"repo,omitempty"`
	IssueNumber int    `json:"issueNumber"`
	Stage       string `json:"stage"`
	// RunID is the run identity the server keys on (ADR-017 Decision 1).
	// REQUIRED, like every other pipeline.* run message: absent is
	// run_id_required and non-canonical is run_id_invalid.
	//
	// The gate CLI gets it from NIGHTGAUGE_RUN_ID, which every adapter exports
	// into the stage environment, or from an explicit --run-id. This is the
	// EXACT ADDRESSING ADR-017 Decision 5 says the direct-write path still
	// lacks: AppendStageGateResultToDisk resolves by issue number and picks the
	// newest non-terminal snapshot, which mis-attributes under two truly
	// concurrent dispatches of one issue. A run id resolves that case exactly.
	RunID string `json:"runId"`
	// Result is the gate verdict, in the same shape the run record stores.
	Result state.StageGateResult `json:"result"`
}

// PipelineNotifyCompleteParams are parameters for pipeline.notifyComplete.
// Emitted once by the TypeScript HeadlessOrchestrator when a full pipeline run
// terminates (success, failure, or cancellation). Drives the platform's
// `pipeline_done` event so the live Pipelines view transitions the run's status
// from 'running' to 'complete'/'failed'. The Go-scheduler path emits its own
// pipeline_done; this covers the extension/HeadlessOrchestrator path only.
type PipelineNotifyCompleteParams struct {
	Repo            string   `json:"repo"`
	IssueNumber     int      `json:"issueNumber"`
	Success         bool     `json:"success"`
	TotalDurationMs int      `json:"totalDurationMs"`
	StagesRun       []string `json:"stagesRun,omitempty"`
	// Visibility "private" raises the run to private before its completion
	// record and terminal event are built (#2400), so a run whose runtime was
	// rebuilt without it (a daemon restart) still uploads as private. Any
	// other value changes nothing.
	Visibility string `json:"visibility,omitempty"`
	// PrMerged is the forge-confirmed merge ground truth for the run's PR
	// (#266). When true, the recording boundary must NOT book the run as a
	// failure just because a late per-stage kill (progress-runaway / stall /
	// budget) reported the pr-merge stage failed AFTER the merge already landed.
	// The merge is the valuable outcome; recording it as a phantom stall_kill
	// corrupts failure stats and schedules 30m stall-kill backoff for a run that
	// is actually done. Only honored when the terminal stage is pr-merge.
	PrMerged bool `json:"prMerged,omitempty"`
	// Deferred marks this completion as a NON-FAILURE blocked-dependency
	// deferral (#305): the run was dispatched for an issue whose blockedBy
	// dependencies were still open, so the pipeline deferred before doing work,
	// or a stage waits on a provider-key funding decision (#4245).
	// The TS layer calls notifyComplete with success=false, deferred=true. When
	// true the recording boundary books the run as outcome="cancelled" (the
	// closest non-failure enum value), terminal_failure_kind="", and
	// outcome_type="deferred" — NOT a failure — and the live-view telemetry
	// emits as a non-failure terminal event, never "failed".
	Deferred bool `json:"deferred,omitempty"`
	// BudgetEstimateUSD is the pre-flight projection this run was dispatched
	// against, and BudgetEstimateSource / BudgetEstimateProvider say where the
	// number came from and which rate card priced it (#1213).
	//
	// They travel here because the estimate is produced by the TypeScript
	// pre-flight gate and lived only in the pipeline STATE's pipeline_meta —
	// per-run ephemeral state that is gone once the run ends. Persisting them on
	// the durable run record is what makes "is the estimate getting better?"
	// answerable from the corpus (`nightgauge cost accuracy`) instead of from
	// Slack messages.
	//
	// Absent means NOT ESTIMATED, never "estimated at zero": a source of
	// "unpriced" carries no USD because the provider serves a band the registry
	// cannot price.
	BudgetEstimateUSD      float64 `json:"budgetEstimateUsd,omitempty"`
	BudgetEstimateSource   string  `json:"budgetEstimateSource,omitempty"`
	BudgetEstimateProvider string  `json:"budgetEstimateProvider,omitempty"`
	BudgetCeilingUSD       float64 `json:"budgetCeilingUsd,omitempty"`
	// StageExecutionPaths records, per stage name, whether the stage ran via the
	// deterministic Go path or the LLM skill path ("deterministic" | "llm") on
	// the TypeScript dogfood path (Issue #297/#309). It is the wire form of the
	// HeadlessOrchestrator's in-memory stageExecutionPaths map — the Go runtime
	// never observed the extension-side deterministic-first pr-create/pr-merge
	// (and issue-pickup) decisions, so BuildV2Record wrote history stage records
	// with no execution_path. The notifyComplete handler replays these onto the
	// run's RuntimeState (RecordExecutionPath) BEFORE it snapshots for
	// BuildV2Record, so execution_path lands on the authoritative record. Absent
	// for runs with no deterministic-first stages.
	StageExecutionPaths map[string]string `json:"stageExecutionPaths,omitempty"`
	// StagePuntReasons records, per stage name, the machine-readable reason a
	// deterministic-first hook declined and the stage fell through to the LLM
	// path (Issue #297/#309). Only present alongside
	// StageExecutionPaths[stage]=="llm" when a deterministic hook actually ran
	// and punted (e.g. "missing-dev-context", "binary-unresolved"). Replayed onto
	// the RuntimeState (RecordStagePuntReason) so punt_reason lands on the
	// authoritative history stage record, letting operators read WHY the
	// expensive LLM path ran from history alone.
	StagePuntReasons map[string]string `json:"stagePuntReasons,omitempty"`
	// PartialNoOp marks this completion as a partial-delivery re-run booked a
	// no-op (#3487). On an unsuccessful, undeferred run the
	// recording boundary books not_pipeline_actionable ahead of the gate's kind
	// and the text, with outcome="cancelled", outcome_type="no_op", a
	// success-shaped pipeline_done and no learning-corpus row. It also calls
	// Scheduler.HoldNoOpSuccessors, so the queued issues this one blocks stay
	// queued while it is open; the no-op card's close, a blocker refresh that
	// reads it closed, or its own re-dispatch releases them. Absent on every
	// other ending, including other not_pipeline_actionable ones. The extension
	// does not send it yet (#3487 steps 3 and 4).
	PartialNoOp bool `json:"partialNoOp,omitempty"`
	// FailureDetail is the raw failure text the orchestrator observed when
	// Success is false (#1329) — `PipelineRunResult.error.message`. It is the
	// ONLY reason available for a run that latched terminal before any stage
	// started (no stage error, no exit record): the handler persists it as the
	// record's terminal_failure_detail and writes a `pre-dispatch` exit record
	// from it. When a stage did fail, the stage's own error wins and this is
	// only the classification fallback. Optional; empty on success.
	FailureDetail string `json:"failureDetail,omitempty"`
	// StartRefusal is the run result's typed pipeline-start refusal
	// (`PipelineRunResult.startRefusal`), carried structurally so the
	// terminal kind does not depend on a marker in the error text (#3269).
	// "issue-closed" books the run issue_closed, a non-failure. Empty for a
	// run that started.
	StartRefusal string `json:"startRefusal,omitempty"`
	// RunID is the run identity the server keys on (ADR-017 step 4, Decision
	// 1). REQUIRED: absent is run_id_required, non-canonical is
	// run_id_invalid. TERMINAL class (Decision 3) — this is THE CLAIM, so a
	// run whose claim already ran is refused run_closed and a
	// scheduler-owned run is refused run_wrong_owner rather than being booked
	// a second time.
	RunID string `json:"runId,omitempty"`
}

// PipelineNotifyPhaseTransitionParams are parameters for pipeline.notifyPhaseTransition.
type PipelineNotifyPhaseTransitionParams struct {
	Repo        string `json:"repo"`
	IssueNumber int    `json:"issueNumber"`
	Stage       string `json:"stage"`
	Name        string `json:"name"`
	Index       int    `json:"index"`
	Total       int    `json:"total"`
	// EventType is the phase's lifecycle transition. "skip" and "fail" were
	// added by #1026: PhaseRecord.Status had advertised "skipped" since it was
	// written and no writer produced one, and a failing phase was recorded as
	// still running. The server now REFUSES an unrecognised value rather than
	// answering ok having done nothing.
	//
	// "unreported" (#1246) separates the end-of-stage back-fill from a real
	// skip. "skip" now means the stage decided not to run the phase;
	// "unreported" means the stage ended without ever saying. Both are
	// terminal, and the distinction has to exist on the wire or the durable
	// record cannot carry it either.
	// "passed" (#1924) is the ordering-derived arm: phases the run demonstrably
	// moved beyond without ever announcing them, settled live rather than at the
	// end-of-stage back-fill.
	// "observed" (#1887) is the post-exit evidence arm: an outcome
	// `nightgauge phase reconcile` proved from the stage's artifacts. It
	// upgrades only an `unreported` record and carries its outcome in Status.
	EventType string `json:"eventType"` // "start" | "complete" | "passed" | "skip" | "unreported" | "observed" | "fail"
	// Status is the proven outcome for EventType "observed": "complete" or
	// "skipped". Ignored by every other event type.
	Status string `json:"status,omitempty"`
	// RunID is the run identity the server keys on (ADR-017 step 4, Decision
	// 1). REQUIRED: absent is run_id_required, non-canonical is
	// run_id_invalid. RUN-PROGRESS class (Decision 3). A scheduler-owned run is
	// served READ-THROUGH onto the scheduler's own runtime behind an identity
	// gate, so a foreign run can never write into its PhaseHistory.
	RunID string `json:"runId,omitempty"`
}

// --- Tree update events ---

// TreeUpdateEvent is emitted when board items change status.
// Event names: "tree.ready.update", "tree.in-progress.update",
//
//	"tree.in-review.update", "tree.backlog.update"
type TreeUpdateEvent struct {
	Owner         string `json:"owner"`
	ProjectNumber int    `json:"projectNumber,omitempty"`
	ChangedItemID string `json:"changedItemId,omitempty"`
	NewStatus     string `json:"newStatus,omitempty"`
}

// --- Agent command methods ---

// AgentAcknowledgeCommandParams are parameters for agent.acknowledgeCommand.
type AgentAcknowledgeCommandParams struct {
	AgentID   string `json:"agentId"`
	CommandID string `json:"commandId"`
	// Outcome is empty for an ordinary ack, "rejected" to refuse the command
	// with Detail as the reason the requester sees (#1656), "applied" for a
	// command the agent carried out (#2334), or "already_resolved" for a verb
	// whose run was already in the state it asks for (#2341). Any other value
	// is an error.
	Outcome string `json:"outcome,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// AgentAcknowledgeCommandResult is the result for agent.acknowledgeCommand.
type AgentAcknowledgeCommandResult struct {
	RunID string `json:"runId"`
}

// AgentQueueAddParams are parameters for agent.queueAdd (#2440): a
// `queue_add` command the extension received on its own agent's command
// stream, handed to this daemon, which adds the issue to its local queue and
// acknowledges the command under AgentID. Payload is the command's payload as
// the hosted service sent it.
type AgentQueueAddParams struct {
	AgentID   string          `json:"agentId"`
	CommandID string          `json:"commandId"`
	Payload   json.RawMessage `json:"payload"`
}

// AgentQueueAddResult is the result for agent.queueAdd. Accepted is true when
// the daemon took the command; it answers the command itself.
type AgentQueueAddResult struct {
	Accepted bool `json:"accepted"`
}

// AgentAttachExecutorResult is the result for agent.attachExecutor (#1894):
// the daemon now hands a run a conversation dispatches to the extension that
// called it.
type AgentAttachExecutorResult struct {
	Attached bool `json:"attached"`
}

// EventAgentCommand is the event carrying an AgentCommandEvent.
const EventAgentCommand = "agent.command"

// EventWorkspaceWritesRefused is the event carrying a
// WorkspaceWritesRefusedEvent.
const EventWorkspaceWritesRefused = "platform.workspaceWritesRefused"

// WorkspaceWritesRefusedEvent tells the extension that the daemon's agent
// registration was refused workspace writes (#2372), so it can show the
// operator, who otherwise learns of it only from the daemon's log: the
// declared repositories stay unlinked from the workspace, and every remote
// trigger for them is refused. Sent once per registration that was refused
// any; every field is bounded and printable.
type WorkspaceWritesRefusedEvent struct {
	Refusals []platform.RefusedWorkspaceWriteReport `json:"refusals"`
}

// AgentCommandEvent hands the extension a platform command that reached the
// daemon's own agent but that the daemon does not execute (#2335): a trigger
// or a pipeline verb, which the extension runs. AgentID is the agent the
// platform addressed, so it is the one the extension's ack must name. Frame
// is the command exactly as the platform sent it on the command stream.
type AgentCommandEvent struct {
	AgentID string          `json:"agentId"`
	Frame   json.RawMessage `json:"frame"`
}

// PipelineSetMaxConcurrentParams are parameters for pipeline.setMaxConcurrent.
type PipelineSetMaxConcurrentParams struct {
	MaxConcurrent int  `json:"maxConcurrent"`
	Persist       bool `json:"persist"`
}

// PipelineGetMaxConcurrentParams are parameters for pipeline.getMaxConcurrent (no fields).
type PipelineGetMaxConcurrentParams struct{}

// FocusSetParams are parameters for focus.set.
type FocusSetParams struct {
	Lens string `json:"lens"`
}

// FocusShowParams are parameters for focus.show (no fields).
type FocusShowParams struct{}

// FocusClearParams are parameters for focus.clear (no fields).
type FocusClearParams struct{}

// FocusListParams are parameters for focus.list (no fields).
type FocusListParams struct{}

// AutonomousStartParams are parameters for autonomous.start.
// WorkspaceRepos limits the scheduler to only scan repos currently open in the
// VS Code workspace. When empty, the scheduler uses all repos detected at
// server startup (legacy behavior). Format: ["owner/repo", ...].
type AutonomousStartParams struct {
	WorkspaceRepos []string `json:"workspaceRepos,omitempty"`
}

// AutonomousResumeParams optionally restricts the scheduler to workspace repos
// on resume, preventing it from scanning sibling repos outside the workspace.
type AutonomousResumeParams struct {
	WorkspaceRepos []string `json:"workspaceRepos,omitempty"`
}

// RunningPipelineInfo describes one pipeline run that is still in flight in
// this window, in either mode (#1511).
type RunningPipelineInfo struct {
	RunID       string `json:"runId"`
	Repo        string `json:"repo"`
	IssueNumber int    `json:"issueNumber"`
	Title       string `json:"title,omitempty"`
	Stage       string `json:"stage,omitempty"`
	StartedAt   string `json:"startedAt,omitempty"`
	// LastProgressAt is the server-observed lease stamp — the last time this
	// run reported anything. Empty for an entry installed administratively,
	// which never counts as evidence of life.
	LastProgressAt string `json:"lastProgressAt,omitempty"`
	// Stale means nothing has been heard from this run inside the liveness
	// window. It is reported rather than filtered: dropping a stale row would
	// turn "possibly finished" into "definitely safe to reload", over work
	// that may well still be running.
	Stale bool `json:"stale"`
	// Source is "autonomous" when the scheduler dispatched this run, "manual"
	// otherwise — a picked-up issue, a queue batch, a drag to Ready.
	Source string `json:"source"`
	// MergedPR is set once the run's PR merged (#2730): the run is doing
	// post-merge follow-up, whatever Stage still says.
	MergedPR int `json:"mergedPr,omitempty"`
}

// RunningPipelinesResult answers "is any pipeline running in this window?"
// (#1511) — the question that decides whether a VS Code reload is safe.
//
// `autonomous stop` does NOT kill in-flight slots; a window reload does
// (`deactivate` → `abortAll`). So the reload-safety answer is about RUNS, not
// about the scheduler's status, and it must include manual runs.
type RunningPipelinesResult struct {
	Count int                   `json:"count"`
	Runs  []RunningPipelineInfo `json:"runs"`
	// ReloadSafe is simply Count == 0, computed server-side so every caller
	// (CLI, extension, dev-install.sh) agrees on the predicate.
	ReloadSafe bool `json:"reloadSafe"`
	// AutonomousStatus is the scheduler's own status, for callers that want to
	// render both facts in one line. Empty when no scheduler is attached.
	AutonomousStatus string `json:"autonomousStatus,omitempty"`
}

// AutonomousUpdateAllowlistParams updates the running scheduler's repo
// allowlist without restarting it. Used by the VS Code extension's
// Repositories tree checkbox so toggling a repo applies live (no
// blocking "Restart Autonomous?" modal). Same shape as
// AutonomousStartParams for symmetry — WorkspaceRepos is intersected
// with the user's autonomous.enabled_repos config (if any) inside
// the server. Issue #3429.
type AutonomousUpdateAllowlistParams struct {
	WorkspaceRepos []string `json:"workspaceRepos,omitempty"`
}

// AutonomousPauseParams carries the reason and source identifier so paused
// state on disk records *why* and *who* paused — eliminating the log archeology
// needed to diagnose stale-badge incidents (Issue #3251). Both fields are
// optional; legacy callers passing no params get "unknown" / "no reason
// provided" persisted instead of empty strings.
type AutonomousPauseParams struct {
	// Reason is a short human-readable explanation, e.g. "user requested via
	// UI", "haltQueueOnSlotFailure: issue #3239 failed at pr-merge".
	Reason string `json:"reason,omitempty"`
	// TriggeredBy is a structured tag identifying the caller, e.g. "user",
	// "haltQueueOnSlotFailure", "safety:rate-limit".
	TriggeredBy string `json:"triggeredBy,omitempty"`

	// The fields below are additive (#148): populated only by the
	// haltQueueOnSlotFailure call site so the pause can raise a proper
	// terminal-failure Action Center card instead of leaving the operator to
	// learn about the halt from a misleading "Fleet idle" card one scan cycle
	// later. Every other caller keeps passing {reason, triggeredBy} only.

	// Repo is "owner/name" for the issue that failed terminally.
	Repo string `json:"repo,omitempty"`
	// IssueNumber is the issue whose terminal failure triggered the halt.
	IssueNumber int `json:"issueNumber,omitempty"`
	// Stage is the pipeline stage that failed (e.g. "feature-dev").
	Stage string `json:"stage,omitempty"`
	// TerminalKind is the classified terminal failure kind.
	TerminalKind string `json:"terminalKind,omitempty"`
	// CostUsd is the run's estimated spend so far, including the failing
	// stage (#293 — the "failed" stage transition books its cost into
	// TotalCostUSD, which the extension mirrors into estimated_cost_usd).
	// Omitted/zero degrades gracefully.
	CostUsd float64 `json:"costUsd,omitempty"`
}

// AutonomousPauseRepoParams halts autonomous dispatch for ONE repository
// (#1148) — the repo-scoped replacement for the fleet-wide pause the
// extension's haltQueueOnSlotFailure used to issue on a terminal stage
// failure.
//
// Repo is required and carries no default: a dispatch whose repo identity is
// unknown cannot be scoped, and quietly widening that back to a fleet halt is
// the behaviour this exists to remove. The remaining fields are the same
// structured evidence AutonomousPauseParams carries for the terminal-failure
// Action Center card.
type AutonomousPauseRepoParams struct {
	// Repo is "owner/name" — the repository whose dispatch is halted.
	Repo string `json:"repo"`
	// Reason is a short human-readable explanation.
	Reason string `json:"reason,omitempty"`
	// TriggeredBy is a structured tag identifying the caller, e.g.
	// "haltQueueOnSlotFailure".
	TriggeredBy string `json:"triggeredBy,omitempty"`
	// IssueNumber is the issue whose terminal failure raised the halt.
	IssueNumber int `json:"issueNumber,omitempty"`
	// Stage is the pipeline stage that failed.
	Stage string `json:"stage,omitempty"`
	// TerminalKind is the classified terminal failure kind.
	TerminalKind string `json:"terminalKind,omitempty"`
	// CostUsd is the run's estimated spend so far. Zero degrades gracefully.
	CostUsd float64 `json:"costUsd,omitempty"`
}

// AutonomousResumeRepoParams releases one repository's halt (#1148).
type AutonomousResumeRepoParams struct {
	// Repo is "owner/name" — the repository to resume.
	Repo string `json:"repo"`
}

// AutonomousCompleteParams notifies the autonomous scheduler that a dispatched
// pipeline run has completed (success or failure).
type AutonomousCompleteParams struct {
	Owner       string `json:"owner"`
	Repo        string `json:"repo"`
	IssueNumber int    `json:"issueNumber"`
	Success     bool   `json:"success"`
	// ConflictRestart indicates the failure was due to unresolvable merge
	// conflicts (pr-merge stage exited after exhausting rebase attempts).
	// When true, the scheduler skips the circuit-breaker increment so that
	// concurrent-branch collisions don't trip the safety rail — they are
	// infrastructure-level failures, not code-quality failures.
	ConflictRestart bool `json:"conflictRestart,omitempty"`
	// TerminalFailureKind names the terminal failure category when Success
	// is false (see internal/orchestrator/failure_handler.go for the canonical
	// list). Environmental kinds — currently `stream_idle_timeout` (#3398) —
	// route through dedicated retry policies that don't penalize the issue's
	// lifetime failure count for an upstream-API problem and use a longer
	// backoff that clears the rate-limit window. Empty when unknown.
	TerminalFailureKind string `json:"terminalFailureKind,omitempty"`
	// FailureDetail is the raw failure text observed by the TS layer (e.g.
	// the kill marker emitted by skillRunner). Currently used by the
	// autonomous scheduler to extract `resetsAt=<unix>` from
	// `[rate-limit-quota-exhausted]` markers so the global Anthropic-quota
	// cooldown can run until the actual bucket reset rather than a fixed
	// 1-hour floor (#3431). Optional — empty falls back to the floor.
	FailureDetail string `json:"failureDetail,omitempty"`
}

// AutonomousClearIssueFailuresParams clears the per-issue lifetime failure
// counter. Empty Key clears all counters. #3020.
type AutonomousClearIssueFailuresParams struct {
	Key string `json:"key,omitempty"`
}

// AutonomousClearIssueFailuresResult reports how many issue counters were
// cleared, and whether the fleet-wide circuit breaker (a separate breaker
// from the per-issue lifetime cap) is still tripped. #150.
type AutonomousClearIssueFailuresResult struct {
	Cleared               int  `json:"cleared"`
	CircuitBreakerTripped bool `json:"circuitBreakerTripped"`
}

// AutonomousClearQuotaCooldownParams has no fields — the clear is unconditional.
// Kept as an explicit struct for forward-compatibility (e.g. a future "reason"
// audit field) and to match the params:result codegen convention.
type AutonomousClearQuotaCooldownParams struct{}

// AutonomousClearQuotaCooldownResult reports whether a cooldown was active
// (and therefore cleared) at the time of the IPC call. False means the
// cooldown was already absent — a no-op clear is still a successful response.
// Issue #3446.
type AutonomousClearQuotaCooldownResult struct {
	Cleared bool `json:"cleared"`
	// PreviousUntil is the ISO-8601 cooldown deadline that was in effect
	// immediately before the clear. Empty when no cooldown was active.
	PreviousUntil string `json:"previousUntil,omitempty"`
}

// WorkflowQuotaStateParams are parameters for workflow.quotaState.
//
// GitHubUser selects the per-identity GitHub rate-limit tracker entry the
// caller wants reflected (empty collapses to the shared "default" key). The
// snapshot is served from the persisted shared tracker (no live GraphQL probe)
// so the read is deterministic and sub-millisecond — the workflow executor can
// call it before every large fan-out without burning quota. Issue #3909.
type WorkflowQuotaStateParams struct {
	GitHubUser string `json:"githubUser,omitempty"`
}

// WorkflowQuotaStateResult is the bridged quota/cooldown snapshot the TS
// WorkflowExecutor (#3908) consults before fanning out a large agent batch.
// It single-sources the Go-side signals — the GitHub REST/GraphQL rate-limit
// bucket (from the shared tracker) and the global dispatch cooldown (from the
// autonomous scheduler, which covers both the Anthropic 5-hour bucket and the
// GitHub-quota suspension) — so NO quota arithmetic is duplicated in TypeScript.
//
// The executor distinguishes a genuine exhaustion (Exhausted=true → defer the
// fan-out until ResetsAt/CooldownUntil) from a transient status=allowed stall
// (Exhausted=false → proceed). Issue #3909.
type WorkflowQuotaStateResult struct {
	// Remaining is the GitHub API requests left in the current bucket, from the
	// shared rate-limit tracker. -1 when no tracker reading is available.
	Remaining int `json:"remaining"`
	// Limit is the GitHub API bucket size from the shared tracker. -1 when no
	// reading is available.
	Limit int `json:"limit"`
	// ResetsAt is the Unix-seconds timestamp at which the GitHub bucket refills.
	// 0 when no tracker reading is available.
	ResetsAt int64 `json:"resetsAt"`
	// CooldownUntil is the ISO-8601 wall-clock deadline until which the global
	// dispatch cooldown suspends new runs (Anthropic 5-hour bucket OR GitHub
	// quota). Empty when no cooldown is recorded.
	CooldownUntil string `json:"cooldownUntil,omitempty"`
	// CooldownReason is the human-readable reason carried alongside the cooldown
	// deadline. Empty when no cooldown is recorded.
	CooldownReason string `json:"cooldownReason,omitempty"`
	// Bucket names the binding constraint when Exhausted is true:
	// "anthropic-five-hour" / "github-quota" (from the active dispatch cooldown)
	// or "github-rest" (from a depleted tracker bucket). Empty when not
	// exhausted.
	Bucket string `json:"bucket,omitempty"`
	// Exhausted is the single derived signal the executor gates on: true when a
	// dispatch cooldown is currently active OR the GitHub tracker bucket is
	// depleted to zero. The decision is made in Go so the gate is single-sourced.
	Exhausted bool `json:"exhausted"`
}

// GitHubAuthCheckParams are parameters for github.authCheck.
type GitHubAuthCheckParams struct {
	GitHubUser string `json:"githubUser,omitempty"`
}

// GitHubAuthCheckResult is the result of a github.authCheck call.
type GitHubAuthCheckResult struct {
	Valid          bool     `json:"valid"`
	Login          string   `json:"login"`
	Scopes         []string `json:"scopes"`
	MissingScopes  []string `json:"missingScopes"`
	OrgMemberships []string `json:"orgMemberships"`
	Resolution     string   `json:"resolution"`
	Error          string   `json:"error,omitempty"`
}

// ForgeListResult is the result of forge.list.
type ForgeListResult struct {
	Forges []ForgeListEntry `json:"forges"`
}

// ForgeListEntry describes a single forge instance returned by forge.list.
type ForgeListEntry struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	BaseURL    string `json:"base_url"`
	AuthMethod string `json:"auth_method"`
	CABundle   string `json:"ca_bundle,omitempty"`
}

// ForgeConnectionTestParams are parameters for forge.connectionTest.
type ForgeConnectionTestParams struct {
	InstanceID string `json:"instance_id"`
	// Token is the credential to use for the test when not yet saved to config.
	Token string `json:"token,omitempty"`
	// Kind and BaseURL test an endpoint the operator has typed but not yet
	// saved. When either is set the config entry is not read: only Token is
	// sent, and BaseURL must pass config.ValidateForgeEndpointURL.
	Kind    string `json:"kind,omitempty"`
	BaseURL string `json:"base_url,omitempty"`
}

// ForgeConnectionTestResult is the result of forge.connectionTest.
type ForgeConnectionTestResult struct {
	OK        bool     `json:"ok"`
	LatencyMs int64    `json:"latency_ms"`
	Version   string   `json:"version,omitempty"`
	Scopes    []string `json:"scopes,omitempty"`
	Error     string   `json:"error,omitempty"`
}

// KnowledgeMetricsParams are parameters for knowledge.metrics (#3600).
// WindowDays defaults to 7 when <= 0; StaleDays defaults to 30 when < 0.
type KnowledgeMetricsParams struct {
	WindowDays int `json:"windowDays,omitempty"`
	StaleDays  int `json:"staleDays,omitempty"`
}

// KnowledgeRecallHit mirrors recall.RecallHit for IPC transport (#2964).
// Kept in protocol.go so the codegen captures the field shape verbatim.
type KnowledgeRecallHit struct {
	Rank        int      `json:"rank"`
	Score       float64  `json:"score"`
	Path        string   `json:"path"`
	Kind        string   `json:"kind"`
	IssueNumber int      `json:"issue_number,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Snippet     string   `json:"snippet"`
	Graduated   bool     `json:"graduated,omitempty"`

	// Lifecycle fields, mirroring recall.RecallHit exactly. Stale and
	// LifecycleMultiplier carry no omitempty on purpose: a false or 1.0 that
	// vanishes is indistinguishable from an old binary that never had the
	// field.
	TrustTier           string  `json:"trust_tier,omitempty"`
	Status              string  `json:"status,omitempty"`
	Stale               bool    `json:"stale"`
	LifecycleMultiplier float64 `json:"lifecycle_multiplier"`
}

// KnowledgeSearchParams is the payload for knowledge.search (#2964).
type KnowledgeSearchParams struct {
	Query string `json:"query"`
	// Locations selects where to look: "local", "cross-repo", "workspace".
	// Empty means all of them.
	Locations []string `json:"locations,omitempty"`
	Tags      []string `json:"tags,omitempty"`
	Limit     int      `json:"limit,omitempty"` // defaults to 10
}

// KnowledgeSearchResult is the response for knowledge.search.
type KnowledgeSearchResult struct {
	Hits      []KnowledgeRecallHit `json:"hits"`
	TotalHits int                  `json:"total_hits"`
}

// KnowledgeBacklinksParams is the payload for knowledge.backlinks (#2964).
type KnowledgeBacklinksParams struct {
	Path string `json:"path"` // workspace-relative path
}

// KnowledgeBacklinksResult is the response for knowledge.backlinks.
type KnowledgeBacklinksResult struct {
	Backlinks []string `json:"backlinks"` // paths that wiki-link to Path
}

// KnowledgeRelatedToIssueParams is the payload for knowledge.relatedToIssue (#2964).
type KnowledgeRelatedToIssueParams struct {
	IssueNumber int `json:"issueNumber"`
	Limit       int `json:"limit,omitempty"` // defaults to 10
}

// KnowledgeRelatedToIssueResult is the response for knowledge.relatedToIssue.
type KnowledgeRelatedToIssueResult struct {
	Hits []KnowledgeRecallHit `json:"hits"`
}

// RecordStageExitParams is the payload for the "diagnostics.recordStageExit"
// request (TS→Go) added in #3619 retro of #3340.
//
// Background: the original stage-exit diagnostic record wiring (#3605/PR
// #3608) attached `WriteStageExitRecord` only to `scheduler.runPipeline()`
// at internal/orchestrator/scheduler.go:2487. That path runs in CLI/auto
// mode and in VSCode runs that go through `IpcStageRunner`. The user's
// autonomous workflow uses the legacy TS-side
// `headlessOrchestrator.runPipeline()` (services.ts:1060) which never
// round-trips Go's scheduler, so no record was written for IPC-mode
// failures — every failure went into a black box. This IPC method is the
// parallel write path: TS calls it after each stage exit so the JSONL at
// `.git/nightgauge/pipeline/exit-records/<UTC-day>.jsonl` carries records
// from BOTH dispatch paths.
//
// Field semantics overlap with StageResultParams + StageExitRecord — TS
// callers should populate them identically. Optional fields use `omitempty`
// so a healthy-run record stays terse.
type RecordStageExitParams struct {
	// Required identity
	Repo        string `json:"repo"`
	IssueNumber int    `json:"issueNumber"`
	Stage       string `json:"stage"`

	// Required outcome
	Success bool `json:"success"`

	// Optional execution context
	RunID          string `json:"runId,omitempty"`
	StageStartedAt string `json:"stageStartedAt,omitempty"`
	Model          string `json:"model,omitempty"`

	// Outcome details
	ExitCode     *int   `json:"exitCode,omitempty"`     // pointer so null distinguishes from 0
	TerminalKind string `json:"terminalKind,omitempty"` // pre-classified by TS, empty defers to Go classifier
	ErrorText    string `json:"errorText,omitempty"`
	ElapsedMs    int64  `json:"elapsedMs,omitempty"`
	IdleMsAtExit int64  `json:"idleMsAtExit,omitempty"`

	// Token / cost
	InputTokens         int     `json:"inputTokens,omitempty"`
	OutputTokens        int     `json:"outputTokens,omitempty"`
	CacheReadTokens     int     `json:"cacheReadTokens,omitempty"`
	CacheCreationTokens int     `json:"cacheCreationTokens,omitempty"`
	CostUsd             float64 `json:"costUsd,omitempty"`

	// Signal / kill source (when applicable)
	Signal       string `json:"signal,omitempty"`
	SignalSource string `json:"signalSource,omitempty"`

	// Forensic anchors
	SessionID       string `json:"sessionId,omitempty"`
	LastBashCommand string `json:"lastBashCommand,omitempty"`
	LastBashExit    *int   `json:"lastBashExit,omitempty"`
	// RecentBash carries the last 10 Bash commands with their own exit codes
	// (#156). Additive: LastBashCommand/LastBashExit keep their meaning and
	// remain the fields existing readers use.
	RecentBash      []diagnostics.RecentBashEntry `json:"recentBash,omitempty"`
	StopHookErrored bool                          `json:"stopHookErrored,omitempty"`
	StderrTail      string                        `json:"stderrTail,omitempty"`

	// Post-condition gate outcome (#125). The Go-scheduler write path already
	// stamps StageExitRecord.GateKind/GateReason from
	// runtime.StageGateResults; the TS dispatch path had no channel for them,
	// so a stage the gate failed after a clean exit-0 was recorded as
	// `success=true` with no trace of WHY. TS now sends the gate's verdict
	// alongside the post-gate `Success` so both write paths produce the same
	// forensic shape. Values mirror gates.Kind ("ok" | "no_op" | "fail").
	GateKind   string `json:"gateKind,omitempty"`
	GateReason string `json:"gateReason,omitempty"`

	// KillCeiling names the specific limit that terminated the stage and
	// KillCeilingValue carries its resolved value plus derivation (#161).
	// SignalSource names only the closure that delivered the signal, and
	// several distinct limits share each label — "runaway-progress" alone
	// cannot distinguish the no-progress window from the churn detector from
	// the derived Nx stall multiple, so identifying the ceiling meant
	// re-reading the resolver chain (which does not resolve a derived value).
	//
	// Appended at the END of the struct on purpose: the IPC codegen emits
	// positional TypeScript parameters in field order, so inserting mid-struct
	// silently renumbers every argument after it.
	KillCeiling      string `json:"killCeiling,omitempty"`
	KillCeilingValue string `json:"killCeilingValue,omitempty"`
}

// RecordStageExitResult is the response payload — `Recorded` is true on
// success. Included for forward compatibility if we add async/queued
// semantics later.
type RecordStageExitResult struct {
	Recorded bool `json:"recorded"`
}

// --- Action Center (DecisionRequest store, ADR 015 §E) ---

// AttentionListParams filters the DecisionRequest list. Both fields optional;
// the default is open-ish requests across all repos.
type AttentionListParams struct {
	// IncludeTerminal includes resolved/expired requests (default: open only).
	IncludeTerminal bool `json:"includeTerminal,omitempty"`
	// Repo restricts to a single "owner/name" when set.
	Repo string `json:"repo,omitempty"`
}

// AttentionResolveParams is the sole mutation: resolve a request by option id,
// with optional free-text steer that becomes pinned next-stage context (§G).
type AttentionResolveParams struct {
	ID        string `json:"id"`
	OptionID  string `json:"optionId"`
	Actor     string `json:"actor,omitempty"`
	SteerText string `json:"steerText,omitempty"`
	Note      string `json:"note,omitempty"`
}

// AttentionAcknowledgeParams marks a request seen (clears the badge) without
// resolving it.
type AttentionAcknowledgeParams struct {
	ID    string `json:"id"`
	Actor string `json:"actor,omitempty"`
}

// AttentionMuteParams silences alerting on a request until its CONDITION
// changes (issue #92). Non-terminal: the card stays in the inbox at its
// severity, so muting is not a covert resolve.
type AttentionMuteParams struct {
	ID    string `json:"id"`
	Actor string `json:"actor,omitempty"`
}

// AttentionUnmuteParams restores alerting on a muted request.
type AttentionUnmuteParams struct {
	ID    string `json:"id"`
	Actor string `json:"actor,omitempty"`
}

// AttentionSweepParams scopes one repo-scoped sweep (issues #89 / #93).
//
// Repos is supplied by the caller rather than discovered here because the
// extension already owns workspace membership — the same reason
// AutonomousStartParams carries workspaceRepos. A sweep with no repos is a
// no-op, never an error: a window with no resolvable repo identity is a
// legitimate state, not a failure to report.
type AttentionSweepParams struct {
	// Repos are "owner/name" specs to evaluate.
	Repos []string `json:"repos,omitempty"`
	// Reason is a short trigger label ("activation", "view-refresh", "timer",
	// "run-terminated") recorded in the daemon log so a surprising sweep can be
	// traced back to what asked for it.
	Reason string `json:"reason,omitempty"`
}

// BoardChangedParams asks whether any of the given repos' boards moved after
// an instant — the one-point probe the extension's event-driven sweep triggers
// consult before spending a full attention.sweep (see board_changed.go).
type BoardChangedParams struct {
	// Repos are "owner/name" specs whose boards to probe — the same list a
	// sweep would take.
	Repos []string `json:"repos,omitempty"`
	// Since is the RFC 3339 instant to compare each board's last change
	// against. Omitted, the daemon uses its own last sweep; with neither, the
	// answer is "changed" because there are no last-sweep cards to serve.
	Since string `json:"since,omitempty"`
}

// AttentionRaiseParams raises a RUN-SCOPED DecisionRequest from the extension
// operating mode (#305).
//
// CLOSED PRODUCER, TYPED SCALARS — never a DecisionRequest, never an options
// array, never a verb or an args map. This is a security boundary, not a style
// choice: a card's options are EXECUTED by the daemon on resolve
// (Store.Resolve → Server.ExecuteVerb). ValidateOption re-checks that a verb is
// REGISTERED, but nothing checks that a producer was ENTITLED to offer it
// against a particular target — so a raise that accepted caller-supplied
// options would let any process with socket access mint a legitimate-looking
// card offering `issue.close` or `budget.raiseCeiling` on an arbitrary issue
// and wait for the operator to click it. Naming a producer instead means the
// daemon builds the whole card from the same builder the Go scheduler uses, and
// the blast radius stays at "this issue, this producer's declared options".
//
// NO MONEY CROSSES THIS WIRE, and that is the second half of the same boundary
// (added in review). The allowlist bounds WHICH operation a card may offer; it
// says nothing about that operation's MAGNITUDE. The first cut took `costUsd`
// and `ceilingUsd` as params and fed both into orchestrator.ProposedCeilingUSD,
// whose result became the `budget.raiseCeiling` option's `ceilingUsd` arg
// verbatim — so `{producer:"budget-ceiling", repo:"victim/repo", issue:1,
// costUsd:0.01, ceilingUsd:1000000}` minted a genuine card offering a $1.5M
// workspace ceiling, and one resolve persisted it to budget-override.json.
// Both inputs are now derived DAEMON-SIDE: the enforced ceiling from
// orchestrator.PipelineBudgetCeilingUSD (the same in-process read the scheduler
// does) and the spend from the run's own recorded RuntimeState. A caller
// reports that a CONDITION happened; it cannot say what the condition cost.
//
// Field validation is per-producer: an unknown Producer and a producer missing
// its required fields are each a distinct ERROR, never a silent no-op. The repo
// must additionally be one this daemon has configured — an unbounded
// (repo, issue) pair is an unbounded card-injection primitive into
// the attention store, since dedup is per (producer, repo, issue).
type AttentionRaiseParams struct {
	// Producer is the closed enum — see ipc.RaiseableProducers.
	Producer string `json:"producer"`
	// Repo is "owner/name", and must resolve to a repo this daemon has
	// configured. Required by every producer.
	Repo string `json:"repo"`
	// Issue is the issue number. Required by every producer except
	// missing-credentials, which is repo-scoped and must send none.
	Issue int `json:"issue"`

	// RunID is supplied by the CALLER, deliberately: resolving it daemon-side
	// from the runtime registry would add a reader of the bare-issue-number
	// keying #370 must re-key, and would mis-stamp the card when a re-dispatch
	// is already in flight under the same issue number. Empty is a handled
	// case (the card simply carries no trace back-reference). It is an audit
	// back-reference only — nothing is authorized by it.
	RunID string `json:"runId,omitempty"`

	// --- budget-ceiling ---
	//
	// NO FIELDS. The condition is "this run hit the ceiling"; every number on
	// the resulting card comes from daemon-side state. See the type doc.

	// --- branch-protection ---
	// PR is the blocked pull request number.
	PR int `json:"pr,omitempty"`
	// PRState / Mergeable / MergeStateStatus / ReviewDecision / Checks are the
	// raw `gh pr view` projection. The daemon runs stages.Decide over them and
	// uses ITS reason string — the extension never classifies. Sending prose
	// here would produce two visibly different cards for the same block while
	// every test still passed.
	PRState          string                `json:"prState,omitempty"`
	Mergeable        string                `json:"mergeable,omitempty"`
	MergeStateStatus string                `json:"mergeStateStatus,omitempty"`
	ReviewDecision   string                `json:"reviewDecision,omitempty"`
	Checks           []AttentionRaiseCheck `json:"checks,omitempty"`

	// --- out-of-scope-blocker ---
	//
	// NO FIELDS OF ITS OWN (#1147). It reuses `Stage` below for the stage whose
	// deliverable carried the signal, and nothing else. The signal's rationale
	// and its verbatim evidence are deliberately NOT on the wire: they are
	// operator-facing prose, they are already posted as a comment on the issue
	// and recorded in the finding on disk, and accepting them here would let any
	// local process choose the words on a blocking_run card. Same stance the
	// branch-protection arm takes when it sends a projection and lets the daemon
	// classify.

	// --- abandoned-dispatch ---
	// Stage is the last stage the force-cleared dispatch was seen in.
	Stage string `json:"stage,omitempty"`
	// Situation is REQUIRED by abandoned-dispatch and names which of the three
	// force-clear situations happened — see
	// orchestrator.AbandonedDispatchSituations. A closed enum that selects
	// PROSE, never options and never a number: the card's option set is
	// identical in all three. The caller must send it because only the caller
	// knows, synchronously, which funnel arm it is in and whether the
	// dispatch's own terminal callback had claimed the outcome; the daemon
	// cannot infer either after the fact. An unrecognised value is an ERROR
	// rather than a default, because a default prints a confident wrong body.
	Situation string `json:"situation,omitempty"`

	// --- missing-credentials ---
	// Credentials are ids from the CLOSED enum orchestrator.MissingCredentialIDs
	// (#2513). Ids only, never prose: the daemon maps each to a fixed label and
	// re-entry command. An unknown id is an ERROR.
	Credentials []string `json:"credentials,omitempty"`
	// LegacyIDDetected selects between two fixed wordings: whether the retired
	// `nightgauge.nightgauge-vscode` extension left data on this machine. It
	// selects prose only, never an option.
	LegacyIDDetected bool `json:"legacyIdDetected,omitempty"`
}

// AttentionRaiseCheck is one statusCheckRollup row, mirroring
// stages.PRStatusCheckRow.
type AttentionRaiseCheck struct {
	Name string `json:"name"`
	// Conclusion is SUCCESS | FAILURE | ERROR | NEUTRAL | SKIPPED, or the EMPTY
	// STRING for a check that has not concluded. Empty is the load-bearing
	// value, not a missing one: GitHub returns a null conclusion for an
	// in-flight check, and stages.MergeBlockedByPendingCI keys on ""/"PENDING"
	// to tell "CI is still running, this will clear itself" from "a human must
	// fix something". A caller that coerces null to a placeholder like
	// "UNKNOWN" makes the wire payload unable to express in-flight CI, and the
	// daemon then cards a still-running required check as a branch-protection
	// block.
	Conclusion string `json:"conclusion"`
}

// AttentionRaiseResult reports what the raise actually DID. FOUR reachable
// answers, four values: `created` (a card is now in front of the operator),
// `updated` (an open card for the same condition absorbed this observation and
// its payload moved), `refreshed` (an open card absorbed the observation and
// was deliberately KEPT AS IT WAS), and `not_applicable` (the daemon evaluated
// the producer's own precondition and it does not hold — e.g. the pr-merge
// block turned out to be in-flight CI). A failure is an error, never an
// outcome.
//
// `refreshed` is here because Store.Raise refuses to let a raise strip a remedy
// off an open card (fixed in review). One idempotency key can carry two
// structurally different offers — `budget-ceiling:<repo>#<n>` is raised with the
// `budget.raiseCeiling` option when the daemon corroborated the run's spend and
// without it when it could not — and last-writer-wins let the second, weaker
// observation silently rewrite the operator's one-click fix into two noops,
// including on a card the Go scheduler raised. The store keeps the stronger
// record and reports `refreshed`; the caller learns its observation landed and
// changed nothing visible.
//
// Store.Raise's fifth value, `suppressed`, is still deliberately NOT advertised:
// it is a STANDING-only branch and
// TestNoRaiseableProducerIsStandingWithoutRetraction structurally forbids a
// standing card on this verb (a one-shot raise from a surface has no scan to
// auto-resolve against, so it cannot satisfy standing's retraction contract).
// The handler treats it as a contract violation and errors, naming the value.
type AttentionRaiseResult struct {
	// Outcome is one of created | updated | refreshed | not_applicable.
	Outcome string `json:"outcome"`
	// ID is the live request id; empty for not_applicable.
	ID string `json:"id"`
}

// IssueRemoveBlockedByParams is the thin IPC wrapper the Action Center adds for
// the existing internal RemoveBlockedByNumber call (ADR 015 §B). Optional fields
// last so the generated TS signature keeps required params ahead of optional.
type IssueRemoveBlockedByParams struct {
	Owner         string `json:"owner"`
	Repo          string `json:"repo"`
	BlockedNumber int    `json:"blockedNumber"`
	BlockerNumber int    `json:"blockerNumber"`
	GitHubUser    string `json:"githubUser,omitempty"`
}

// --- Workspace repository management (#705) ---------------------------------

// WorkspaceRepoDescriptor is one configured repositories[] entry, enriched with
// the board the repo→project resolver actually returns for it.
//
// ProjectNumber is what the manifest declares; ResolvedProject is what the
// authoritative resolver answers. They are reported separately on purpose — a
// disagreement is the drift `nightgauge doctor` fails on, and hiding it behind
// one number would make the panel the place that number goes to die.
type WorkspaceRepoDescriptor struct {
	Name            string   `json:"name"`
	Path            string   `json:"path"`
	Role            string   `json:"role"`
	ProjectNumber   int      `json:"projectNumber"`
	ResolvedProject int      `json:"resolvedProject"`
	ProjectTitle    string   `json:"projectTitle"`
	Exists          bool     `json:"exists"`
	RoutingRefs     []string `json:"routingRefs"`
}

// WorkspaceRepoCandidate is a git checkout present in the workspace but absent
// from the manifest — the "add this folder" rows.
type WorkspaceRepoCandidate struct {
	Name             string `json:"name"`
	Spec             string `json:"spec"`
	Path             string `json:"path"`
	SuggestedProject int    `json:"suggestedProject"`
	ProjectTitle     string `json:"projectTitle"`
	// BoardUnavailable carries the resolver's own reason when no board could be
	// resolved. The panel must refuse to submit in that state rather than write
	// project_number: 0, so it needs the reason to say WHY.
	BoardUnavailable string `json:"boardUnavailable"`
}

// WorkspaceRepoListParams are parameters for workspace.repoList.
type WorkspaceRepoListParams struct {
	// Folders are absolute paths the caller knows about — the VSCode
	// workspace's own folder list.
	//
	// The daemon's sibling scan finds checkouts beside the workspace root,
	// which covers the common layout but NOT a workspace folder added from
	// somewhere else on disk. Such a folder is exactly as unwatched as any
	// other uncovered repo, so the caller supplies what it can see and the
	// daemon resolves both sets identically.
	Folders []string `json:"folders"`
}

// WorkspaceRepoListResult is the result for workspace.repoList.
type WorkspaceRepoListResult struct {
	ManifestPath string                    `json:"manifestPath"`
	Configured   []WorkspaceRepoDescriptor `json:"configured"`
	Candidates   []WorkspaceRepoCandidate  `json:"candidates"`
	// Unmanaged reports that no manifest exists, so the workspace is in
	// single-repo mode and there is nothing to list yet.
	Unmanaged bool `json:"unmanaged"`
}

// WorkspaceRepoAddParams are parameters for workspace.repoAdd.
type WorkspaceRepoAddParams struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Role    string `json:"role"`
	Project int    `json:"project"`
}

// WorkspaceRepoAddResult is the result for workspace.repoAdd.
type WorkspaceRepoAddResult struct {
	OK    bool                    `json:"ok"`
	Entry WorkspaceRepoDescriptor `json:"entry"`
	// BoardSyncNote tells the operator that board-sync automation may need
	// re-provisioning; the write succeeded regardless.
	BoardSyncNote string `json:"boardSyncNote"`
}

// WorkspaceRepoRemoveParams are parameters for workspace.repoRemove.
type WorkspaceRepoRemoveParams struct {
	Name string `json:"name"`
	// Force removes the entry even when routing still references it. Without
	// it, such a removal is refused and the references are named.
	Force bool `json:"force"`
}

// WorkspaceRepoRemoveResult is the result for workspace.repoRemove.
type WorkspaceRepoRemoveResult struct {
	OK           bool   `json:"ok"`
	KeptComment  bool   `json:"keptComment"`
	ManifestPath string `json:"manifestPath"`
}

// --- Doctor (ADR-025) ---
//
// The doctor.* methods drive the same remedy engine as `nightgauge doctor
// --fix` (internal/doctor/remedy.go). doctor.run streams one `doctor.progress`
// event (a doctor.CheckProgress) per check start and outcome, in check
// registration order. See internal/ipc/doctor.go.

// DoctorRunParams are parameters for doctor.run.
type DoctorRunParams struct {
	// Only restricts the returned findings to these codes (NGD017) or check
	// IDs (worktree_leaks). Every check still runs.
	Only []string `json:"only,omitempty"`
	// Severity restricts the returned findings to these severities.
	Severity []string `json:"severity,omitempty"`
	// Adapters are the execution adapters to health-check; "all" checks
	// every adapter the doctor knows.
	Adapters []string `json:"adapters,omitempty"`
}

// DoctorApplyRemedyParams are parameters for doctor.applyRemedy. The pair
// (fingerprint, remedyId) must come from the current scan; no parameter
// carries a verb name, a command or a path (ADR-025 section 8).
type DoctorApplyRemedyParams struct {
	Fingerprint string `json:"fingerprint"`
	RemedyID    string `json:"remedyId"`
	// Confirm is the caller's consent; a confirm-kind remedy is refused
	// without it.
	Confirm bool `json:"confirm,omitempty"`
	// DryRun previews the remedy and changes nothing.
	DryRun bool `json:"dryRun,omitempty"`
}

// DoctorApplyRemedyResult is the result of doctor.applyRemedy.
type DoctorApplyRemedyResult struct {
	// Outcome is fixed, still-present, skipped, blocked, conflict or stale;
	// empty for a dry run that previewed the remedy.
	Outcome doctor.Outcome `json:"outcome"`
	// Action is what the engine did: applied, previewed, awaiting-consent or
	// manual.
	Action  doctor.FixAction `json:"action"`
	Preview string           `json:"preview"`
	Detail  string           `json:"detail,omitempty"`
	// Finding is the re-scanned finding (redacted); absent when stale.
	Finding *doctor.Finding `json:"finding,omitempty"`
	Remedy  *doctor.Remedy  `json:"remedy,omitempty"`
	// Evidence is the owning check's new evidence when the finding is still
	// present after apply.
	Evidence map[string]string `json:"evidence,omitempty"`
}

// DoctorRecheckParams are parameters for doctor.recheck: exactly one of Code
// or Check.
type DoctorRecheckParams struct {
	Code  string `json:"code,omitempty"`
	Check string `json:"check,omitempty"`
}

// DoctorRecheckResult is one check's fresh result.
type DoctorRecheckResult struct {
	Check    string             `json:"check"`
	Title    string             `json:"title"`
	Status   doctor.CheckStatus `json:"status"`
	Detail   string             `json:"detail,omitempty"`
	Findings []doctor.Finding   `json:"findings"`
}

// DoctorHistoryParams are parameters for doctor.history.
type DoctorHistoryParams struct {
	// Limit keeps only the newest entries; 0 returns the whole log.
	Limit int `json:"limit,omitempty"`
}

// DoctorHistoryResult is the local fix log, oldest first.
type DoctorHistoryResult struct {
	Entries []doctor.FixLogEntry `json:"entries"`
	// Malformed counts log lines that did not parse and were skipped.
	Malformed int `json:"malformed"`
}
