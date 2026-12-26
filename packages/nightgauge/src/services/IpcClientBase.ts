/**
 * IpcClientBase — Abstract base class for the IPC client.
 *
 * Contains all lifecycle management (start/stop/restart), transport (call/on),
 * event emitters, and type definitions. The generated IpcClientGenerated class
 * extends this with typed API methods, and IpcClient extends that with the
 * singleton pattern and manual wrapper methods.
 *
 * @see IpcClient.generated.ts — Auto-generated typed API methods
 * @see IpcClient.ts — Final class with singleton and manual wrappers
 * @see internal/ipc/protocol.go — Go-side protocol definition
 */

import { ChildProcess, spawn } from "child_process";
import * as fs from "node:fs";
import * as path from "node:path";
import { createInterface, Interface as ReadlineInterface } from "readline";
import * as vscode from "vscode";
import { BinaryResolver } from "./BinaryResolver";
import { agentInstanceId, isValidAgentInstanceId } from "./agentInstance";
import { getActiveCallSource, setActiveCallSource } from "./callSource";
import { getGitHubAuthToken, getGitHubAuthTokens } from "../utils/nightgaugeConfig";
import { whenLicenseReconciled } from "./licenseKeychainBridge";
import {
  editorTelemetryConsent,
  editorTelemetryStreams,
  TELEMETRY_ENABLED_SETTING,
  TELEMETRY_STREAMS_SETTING,
} from "./TelemetryConsentService";
import { TokenStorage } from "../platform/TokenStorage";
import { PlatformCredentialBridge } from "../platform/PlatformCredentialBridge";
import { redactSecrets } from "../utils/redaction";
import type { SanitizationMode } from "../config/schema";
import { logDiagnosticMirror } from "../utils/logger";
import { getGlobalConfigPath } from "../utils/globalConfigResolver";
import { withoutLaunchingSessionEnv } from "../utils/launchingSessionEnv";
import { geminiApiKeyEnv } from "./geminiApiKey";
import {
  readPlatformUrlOverride,
  PLATFORM_URL_ENV_VAR,
  PLATFORM_URL_SETTING,
} from "../platform/platformUrlSetting";

// ---------------------------------------------------------------------------
// Types
// ---------------------------------------------------------------------------

/** JSON-RPC-style request sent to the Go binary. */
interface IpcRequest {
  id: number;
  method: string;
  params?: unknown;
}

/** JSON-RPC-style response from the Go binary. */
interface IpcResponse {
  id: number;
  result?: unknown;
  error?: { code: number; message: string };
}

/** Unsolicited event from the Go binary. */
interface IpcEvent {
  event: string;
  data?: unknown;
}

/** Pending request waiting for a response. */
interface PendingRequest {
  resolve: (value: unknown) => void;
  reject: (reason: Error) => void;
  timer: ReturnType<typeof setTimeout>;
}

/** Per-call options for {@link IpcClientBase.call} (#4135). */
export interface IpcCallOptions {
  /**
   * Aborting releases the request: its pending entry and timer are dropped and
   * the call rejects with an `AbortError`, and Go is sent a best-effort
   * `ipc.cancel` for the request (#4138), as it is when the call times out
   * (#4167). A handler still running has its
   * context cancelled and normally writes no response; a handler that ignores
   * its context runs to completion, and any late response is ignored.
   */
  signal?: AbortSignal;
}

/** Whether `err` is the rejection of an IPC call aborted by its signal (#4135). */
export function isIpcAbortError(err: unknown): boolean {
  return err instanceof Error && err.name === IPC_ABORT_ERROR_NAME;
}

const IPC_ABORT_ERROR_NAME = "AbortError";

function ipcAbortError(method: string): Error {
  const err = new Error(`IPC request ${method} aborted`);
  err.name = IPC_ABORT_ERROR_NAME;
  return err;
}

/** Event handler callback. */
export type EventHandler = (data: unknown) => void;

/**
 * The environment variable that hands the daemon this window's folders, a
 * JSON array of absolute paths in window order (#2335). The Go side reads it
 * as agentworkspace.WindowFoldersEnv; an older daemon ignores it.
 */
export const WINDOW_FOLDERS_ENV_VAR = "NIGHTGAUGE_WINDOW_FOLDERS";

/**
 * The environment variable that hands the daemon this activation's platform
 * agent instance id (#2418). The extension and the daemon it spawns register
 * on two agent rows, and each advertises the window's execution profile on
 * its own heartbeat; with one instance id on both rows the platform can tell
 * that both are the same window. The Go side reads it as
 * platform.AgentInstanceIDEnv and mints its own id when it is absent or
 * invalid.
 */
export const AGENT_INSTANCE_ID_ENV_VAR = "NIGHTGAUGE_AGENT_INSTANCE_ID";

/**
 * The environment variable that hands the daemon the editor's telemetry
 * consent at spawn, "on" or "off" (ipc.EditorTelemetryEnv on the Go side).
 * platform.setTelemetryConsent keeps it current afterwards. The daemon sends
 * run telemetry only while this consent holds, the cloud is enabled and
 * platform.telemetry.enabled is not false; see docs/TELEMETRY_PRIVACY.md.
 */
export const EDITOR_TELEMETRY_ENV_VAR = "NIGHTGAUGE_EDITOR_TELEMETRY";

/**
 * The environment variable that hands the daemon the telemetry streams the
 * editor allows at spawn, comma-separated, or "none"
 * (ipc.EditorTelemetryStreamsEnv on the Go side). With `pipeline-run` off the
 * daemon sends no completed-run record.
 */
export const EDITOR_TELEMETRY_STREAMS_ENV_VAR = "NIGHTGAUGE_EDITOR_TELEMETRY_STREAMS";

/** The streams the editor allows, as EDITOR_TELEMETRY_STREAMS_ENV_VAR carries them. */
function editorTelemetryStreamsEnvValue(): string {
  const streams = editorTelemetryStreams();
  return streams.length > 0 ? streams.join(",") : "none";
}

// ---------------------------------------------------------------------------
// Workspace types (matches Go internal/ipc/protocol.go Workspace* structs)
// ---------------------------------------------------------------------------

/** Result from workspace.setRoot. */
export interface WorkspaceSetRootResult {
  ok: boolean;
}

/** Result from workspace.registerRepo. */
export interface WorkspaceRegisterRepoResult {
  ok: boolean;
}

/**
 * One configured repositories[] entry, enriched by the daemon (#705).
 *
 * `projectNumber` is what the manifest declares; `resolvedProject` is what the
 * authoritative repo→project resolver answers. They are separate on purpose —
 * a disagreement is the drift `nightgauge doctor` fails on, and collapsing them
 * into one number would hide it.
 */
export interface WorkspaceRepoDescriptor {
  name: string;
  path: string;
  role: string;
  projectNumber: number;
  resolvedProject: number;
  projectTitle: string;
  /** False when the manifest lists the repo but its directory is gone. */
  exists: boolean;
  /** routing.* references naming this repo; removal warns when non-empty. */
  routingRefs: string[] | null;
}

/** A git checkout present in the workspace but absent from the manifest. */
export interface WorkspaceRepoCandidate {
  name: string;
  spec: string;
  path: string;
  suggestedProject: number;
  projectTitle: string;
  /**
   * The resolver's reason when no board could be resolved. The panel must
   * refuse to submit in this state rather than write project_number: 0.
   */
  boardUnavailable: string;
}

/** Result from workspace.repoList. */
export interface WorkspaceRepoListResult {
  manifestPath: string;
  configured: WorkspaceRepoDescriptor[] | null;
  candidates: WorkspaceRepoCandidate[] | null;
  /** No manifest exists — single-repo mode, nothing to list. */
  unmanaged: boolean;
}

/** Result from workspace.repoAdd. */
export interface WorkspaceRepoAddResult {
  ok: boolean;
  entry: WorkspaceRepoDescriptor;
  /** Reminder that board-sync automation needs re-provisioning. */
  boardSyncNote: string;
}

/** Result from workspace.repoRemove. */
export interface WorkspaceRepoRemoveResult {
  ok: boolean;
  keptComment: boolean;
  manifestPath: string;
}

/** Result from workspace.configureForgeInstance. */
export interface ConfigureForgeInstanceResult {
  ok: boolean;
  /** Echoes the resolved forge kind (currently "github" | "gitlab"). */
  kind: string;
}

/** Result from notifications.reloadTokens. */
export interface NotificationsReloadTokensResult {
  ok: boolean;
}

/** Result from notifications.checkAuthorization. */
export interface CheckAuthorizationResult {
  allowed: boolean;
  mappedIdentity?: string;
  reason: string;
}

// ---------------------------------------------------------------------------
// Config types (matches Go internal/ipc/protocol.go ConfigGet* structs)
// ---------------------------------------------------------------------------

/** Result from config.getProjectConfig. */
export interface ConfigGetProjectResult {
  owner: string;
  projectNumber: number;
  /**
   * Resolved `sanitization.mode` from Go `config.Load` — the same source the
   * sanitize hook enforces with, so the firewall badge cannot drift from the
   * gate (#986). Always present; the server resolves the default.
   */
  sanitizationMode: SanitizationMode;
  projects?: Array<{
    name: string;
    number: number;
    syncFilter?: string;
    default?: boolean;
  }>;
  defaultRepo?: string;
  ownerType?: string;
}

/** Result from config.getHealthThresholds. */
export interface ConfigGetHealthThresholdsResult {
  warningThreshold: number;
  criticalThreshold: number;
  emergencyThreshold: number;
  policiesEnabled: boolean;
  actionsEnabled: boolean;
  feedbackLoopEnabled: boolean;
}

/** One row in the per-key tier audit report (mirrors Go config.TierAuditEntry). */
export interface TierAuditEntry {
  key: string;
  effectiveTier: string; // "machine" | "project" | "local" | "default"
  effectiveSource: string; // absolute file path or "default"
  targetTier: string; // "team" | "machine" | "local" | "runtime" | "unknown"
  status: string; // "OK" | "DRIFT" | "UNCLASSIFIED"
}

/** Result from config.tierAudit. */
export interface ConfigTierAuditResult {
  entries: TierAuditEntry[];
  hasDrift: boolean;
}

// ---------------------------------------------------------------------------
// Board types (matches Go internal/github/board.go output)
// ---------------------------------------------------------------------------

export interface BoardItem {
  id: string;
  number: number;
  title: string;
  state: string;
  status: string;
  priority: string;
  size: string;
  labels: string[];
  assignees: string[];
  repo: string;
  url: string;
  createdAt?: string;
  updatedAt?: string;
  isPR?: boolean;
  isEpic: boolean;
  parentIssueNumber?: number;
  parentIssueTitle?: string;
  blockedBy?: Array<{
    number: number;
    title: string;
    state: string;
    repo?: string;
  }>;
  blocking?: Array<{
    number: number;
    title: string;
    state: string;
    repo?: string;
  }>;
  subIssues?: Array<{
    number: number;
    title: string;
    state: string;
    repo?: string;
  }>;
  /** The issue author's login; a bot's ends in "[bot]". The eligibility gate
   * (#2130) asks the repository for this login's permission. */
  authorLogin?: string;
  /**
   * Relationship COUNTS, set by the summary read (`board.listOpen`). On such an
   * item `blockedBy`, `blocking` and `subIssues` were not read: absent means
   * "not asked". `blockedByOpen` counts OPEN blockers only.
   */
  relationSummary?: {
    blockedByOpen: number;
    blockedByTotal: number;
    blockingOpen: number;
    blockingTotal: number;
    subIssuesTotal: number;
    subIssuesCompleted: number;
  };
}

/**
 * Per-status counts of the board's OPEN items from board.counts (matches Go
 * StatusCounts). Derived daemon-side from the cached `is:open` snapshot, so
 * there is no `done` bucket: Done items are closed and not in the snapshot.
 */
export interface StatusCounts {
  ready: number;
  inProgress: number;
  inReview: number;
  backlog: number;
}

/** GitHub API rate limit info (matches Go RateLimitInfo). */
export interface RateLimitInfo {
  remaining: number;
  limit: number;
  resetAt: number; // Unix timestamp
}

/** GitHub token scope validation result (matches Go GitHubAuthCheckResult). */
export interface GitHubAuthCheckResult {
  valid: boolean;
  login: string;
  scopes: string[];
  missingScopes: string[];
  orgMemberships: string[];
  resolution: string;
  error?: string;
}

/**
 * Raw GraphQL envelope returned by `github.graphqlRaw` (matches Go
 * GitHubGraphQLRawResult) — the same shape `gh api graphql` prints, so a
 * caller that switches transports reads its response unchanged.
 */
export interface GitHubGraphQLRawResult {
  data?: Record<string, unknown>;
  errors?: unknown[];
}

export interface IssueDetail {
  number: number;
  title: string;
  body: string;
  state: string;
  /** GitHub close reason: "COMPLETED" | "NOT_PLANNED" | "REOPENED" (empty for OPEN). */
  stateReason?: string;
  labels: string[];
  assignees: string[];
  url: string;
  id?: string;
  isEpic: boolean;
  parentIssueId?: string;
  parentIssueNumber?: number;
  /**
   * `owner/repo` of the parent, from the native sub-issue link (#1181).
   * Issue numbers are per-repository, so `parentIssueNumber` alone is
   * ambiguous in a multi-repo workspace — resolving it against the wrong
   * repo is what #1181 fixed on the Go side.
   */
  parentIssueRepo?: string;
  milestone?: string;
  subIssues?: Array<{ number: number; title: string; state: string }>;
  blockedBy?: Array<{
    number: number;
    title: string;
    state: string;
    repo?: string;
  }>;
  blocking?: Array<{
    number: number;
    title: string;
    state: string;
    repo?: string;
  }>;
}

/**
 * An issue without its relationship lists, as `issue.viewMany` returns it
 * (#1707). The batch read selects no sub-issue, blocked-by or blocking list,
 * so a long list on one issue can neither cost the request nor fail it, and
 * `isEpic`, which only the sub-issue list could establish, is absent too.
 * Read a single issue with `issueView` when its relationships are needed.
 */
export type IssueSummary = Omit<IssueDetail, "isEpic" | "subIssues" | "blockedBy" | "blocking">;

export interface EpicProgress {
  number: number;
  title: string;
  total: number;
  closed: number;
  open: number;
  percentComplete: number;
  subIssues: Array<{ number: number; title: string; state: string }>;
}

export interface PipelineStatus {
  stage: string;
}

export interface ExecutionInfo {
  id: string;
  issueNumber: number;
  stage: string;
  startedAt: string;
  worktreePath?: string;
}

export interface ComplexityResult {
  score: number;
  reasoning: string;
  confidence: number;
}

export interface ModelRouteResult {
  model: string;
  reasoning: string;
}

export interface FailureClassification {
  category: string;
  retryable: boolean;
  suggestedAction: string;
}

export interface CostEstimate {
  totalTokens: number;
  estimatedCost: number;
  breakdown: Record<string, number>;
}

export interface PlatformStatus {
  mode: string;
  tier?: string;
  message?: string;
  /**
   * The workspace writes the platform refused the daemon's latest agent
   * registration (#2372), because the operator's role on the workspace's
   * team is developer or viewer. Absent when none was refused. Every field
   * is bounded and printable; the platform's own message is not reported.
   */
  refusedWorkspaceWrites?: Array<{
    /** The named workspace's slug, or "default" for the team's Default workspace. */
    workspace: string;
    teamId: string;
    code: string;
    /** "workspace:create" or "workspace:update". */
    permission: string;
    /** The operator's line: the workspace not written and the permission it needs. */
    description: string;
  }>;
}

/**
 * Result of platform.license / platform.validateLicense (matches Go
 * platform.LicenseInfo). Field names are camelCase — the Go struct carries
 * explicit JSON tags (#4156; before that fix the struct had none, so the
 * wire format was PascalCase and these fields were silently `undefined`).
 */
export interface LicenseInfo {
  tier: string;
  valid: boolean;
  /** One of "active"/"expired"/"revoked"/"suspended", or absent when unknown. */
  status?: string;
  machineBound?: boolean;
  machineCount?: number;
  /** ISO 8601, or absent/null for no expiry (community tier). */
  expiresAt?: string | null;
  expiresSoon?: boolean;
}

/** Result of platform.startTrial (matches Go platform.TrialResult). */
export interface TrialResult {
  licenseKey: string;
  tier: string;
  trial: boolean;
  expiresAt: string;
  runAllowance: number;
}

/** Result of platform.requestDeviceKey (matches Go platform.DeviceKeyResult, #1883). */
export interface DeviceKeyResult {
  /** Returned once by the platform: store it before anything else. */
  licenseKey: string;
  deviceKeyId: string;
  tier: string;
  /** ISO 8601, or absent for no expiry. */
  expiresAt?: string;
}

/** Result of platform.reloadLicense (matches Go ipc.PlatformReloadLicenseResult, #1883). */
export interface PlatformReloadLicenseResult {
  /** The daemon's platform client holds a license key. */
  licensePresent: boolean;
  /** This call installed a key the daemon lacked. */
  adopted: boolean;
  /** Where the re-resolved key came from, or "absent". */
  source: string;
  /** The Action Center platform bridge is active. */
  bridgeAttached: boolean;
}

/** Resolved skill from platform.resolveSkill (matches Go platform.CachedSkill). */
export interface CachedSkill {
  stage: string;
  content: string;
  version: string;
  variant: string;
  cachedAt: string;
}

/** Generic status acknowledgment from fire-and-forget IPC methods. */
export interface StatusOK {
  status: string;
}

/** Usage analytics summary from platform.getUsageSummary (matches Go platform.UsageSummaryResult). */
export interface UsageSummaryResult {
  totalRuns: number;
  successRatePct: number;
  totalCostUsd: number;
  totalTokens: number;
  period: string;
}

/** Cost analytics result from platform.getCostAnalytics (matches Go platform.CostAnalyticsResult). */
export interface CostAnalyticsResult {
  totalInputTokens: number;
  totalOutputTokens: number;
  totalTokens: number;
  totalCostUsd: string;
  breakdown: {
    byModel: Array<{ modelId: string; costUsd: string; tokens: number }>;
    byProject: Array<{ projectId: string | null; costUsd: string }>;
    byDay: Array<{ date: string; costUsd: string }>;
  };
}

/** Platform analytics health dimension from GET /v1/analytics/health (#3318). */
export interface AnalyticsHealthDimension {
  name: string;
  score: number;
  label: string;
  findings: Array<{
    severity: "critical" | "high" | "warning" | "info";
    title: string;
    description: string;
    recommendation: string;
    issue_number?: number;
  }>;
}

/** Platform analytics health response from platform.getAnalyticsHealth (#3318). */
export interface AnalyticsHealthResult {
  overall_score: number;
  dimensions: AnalyticsHealthDimension[];
  generated_at: string;
  period_days: number;
  total_runs: number;
}

/** Per-stage detail entry for a pipeline run (#3319). */
export interface RunsStageEntry {
  name: string;
  model: string;
  duration_ms: number;
  input_tokens: number;
  output_tokens: number;
  cost_usd: string;
  retry_count: number;
  failure_category?: string;
}

/** A single run entry from GET /v1/analytics/runs (#3319). */
export interface RunsEntry {
  issue_number: number;
  title: string;
  branch: string;
  outcome: string;
  duration_ms: number;
  total_cost_usd: string;
  started_at: string;
  stages?: RunsStageEntry[];
}

/**
 * Paginated result from platform.getAnalyticsRuns.
 *
 * There is no total: GET /v1/analytics/runs paginates by keyset and signals
 * "another page exists" solely by emitting a cursor, so `has_more` is derived
 * from `next_cursor`. The `total_count` this interface used to declare was
 * never sent by the endpoint and was rendered as "0 runs" (#801).
 */
/**
 * Result from platform.getRunVisibility (#2400): whether the hosted service
 * holds the asked run yet, and the visibility it recorded for it ("team" or
 * "private"). The window marks a run private only on "private".
 */
export interface RunVisibilityResult {
  found: boolean;
  visibility?: string;
}

export interface AnalyticsRunsResult {
  entries: RunsEntry[];
  next_cursor?: string;
  has_more: boolean;
}

/**
 * A single time-bucketed trend data point from GET /v1/analytics/trends.
 *
 * One entry per timestamp, summed across every repo in that bucket.
 */
export interface TrendEntry {
  date: string;
  /** A PERCENTAGE (0-100), matching the endpoint's own success_rate metric. */
  successRate: number;
  totalRuns: number;
  totalTokens: number;
}

/**
 * Platform analytics trends result from GET /v1/analytics/trends.
 *
 * No `previous` series: the endpoint documents its comparison window as an
 * unimplemented follow-up and returns nothing for it, so a comparison field
 * could only ever have been empty (#801). The resolved window is reported
 * instead — the client asks for a period, and these say what it got.
 */
export interface AnalyticsTrendsResult {
  entries: TrendEntry[];
  granularity: string;
  dateFrom: string;
  dateTo: string;
  repos: string[];
  /** The success-rate target the platform plots against (percent). */
  targetSuccessRate: number;
}

/**
 * The status vocabulary `compliance_reports.status` actually uses. The client
 * previously declared "processing" and "ready", neither of which the platform
 * has ever written — so the download affordance gated on "ready" was
 * unreachable for every finished report (#803).
 */
export type ComplianceReportStatus = "pending" | "complete" | "failed";

/** Single compliance report entry in a list result (#3322). */
export interface ComplianceReportEntry {
  id: string;
  reportType: string;
  status: ComplianceReportStatus;
  startDate: string;
  endDate: string;
  format: string;
  /** ISO 8601; absent while the report is still being generated. */
  generatedAt?: string;
  /** Why generation failed. Present only on a `failed` row. */
  errorMessage?: string;
  createdAt: string;
}

/** Result of platform.auditGenerateReport (#3322). */
export interface ComplianceReportResult {
  id: string;
  status: string;
  reportType: string;
  startDate: string;
  endDate: string;
  format: string;
  createdAt: string;
}

/**
 * The account's compliance reports from platform.auditListReports (issue 3322).
 *
 * Unpaginated on purpose: GET /v1/audit/reports takes no cursor or limit and
 * returns the newest 50 rows. The `nextCursor`/`hasMore` this used to declare
 * were never sent by the server, so the tab's pagination controls were inert
 * (#803).
 */
export interface ComplianceReportsResult {
  reports: ComplianceReportEntry[];
}

/** Detail of a single compliance report from platform.auditGetReport (#3322). */
export interface ComplianceReportDetail {
  id: string;
  reportType: string;
  status: ComplianceReportStatus;
  startDate: string;
  endDate: string;
  format: string;
  generatedAt?: string;
  errorMessage?: string;
  /** When the stored artifact is purged by the retention policy. */
  expiresAt?: string;
  createdAt: string;
}

/**
 * A report artifact resolved from platform.auditDownloadReport (#803).
 *
 * Exactly one of these is meaningful per response: `url` for a signed
 * object-storage link, `data` for the JSON payload served inline (the fallback
 * whenever the report was generated in the default `json` format, which stores
 * no artifact), or `pending` while generation is still running.
 */
export interface ComplianceReportDownload {
  url?: string;
  expiresIn?: number;
  data?: unknown;
  pending: boolean;
}

/** Audit retention configuration from audit.getRetentionConfig (#3323). */
export interface RetentionConfig {
  retentionDays: number;
  updatedAt?: string;
}

/** One audit entry whose stored hash does not match the chain (#822). */
export interface IntegrityBrokenLink {
  entryId: string;
  position: number;
}

/**
 * Result from audit.verifyIntegrity — hash-chain verification result.
 *
 * These are the three fields POST /v1/audit/integrity returns, and only those.
 * `windowDays`, `message` and `checkedAt` were declared here for a year and
 * the route has never sent any of them (#822).
 */
export interface IntegrityResult {
  valid: boolean;
  checkedCount: number;
  brokenLinks: IntegrityBrokenLink[];
}

/** Result of platform.syncTelemetry (matches Go ipc.PlatformSyncTelemetryResult). */
export interface PlatformSyncTelemetryResult {
  synced: number;
  failed: number;
  errors?: string[];
}

/** Team member entry from platform.getTeamMembers (matches Go platform.TeamMemberResult). */
export interface TeamMemberResult {
  userId: string;
  email: string;
  name?: string;
  role: string;
  joinedAt: string;
}

/** Billing portal session from platform.createPortalSession (matches Go platform.PortalSessionResult). */
export interface PortalSessionResult {
  url: string;
}

/** Platform health response from platform.healthCheck (matches Go api.HealthResponse). */
export interface HealthResponse {
  status: string;
  version: string;
  uptime_seconds: number;
  dependencies: Record<string, { status: string; latency_ms?: number }>;
}

/** Token response from auth.exchangeGitHub / auth.refresh (matches Go api.AuthTokenResponse). */
export interface AuthTokenResponse {
  access_token: string;
  refresh_token: string;
  expires_in: number;
  token_type: string;
  status: string;
  email?: string;
}

/** Device code result from auth.deviceFlowStart (matches Go api.AuthDeviceCodeResult). */
export interface AuthDeviceCodeResult {
  device_code: string;
  user_code: string;
  verification_uri: string;
  verification_uri_complete?: string;
  expires_in: number;
  interval: number;
}

/** Poll result from auth.deviceFlowPoll — either authorized (with tokens) or pending. */
export interface AuthDeviceFlowPollResult {
  status: "authorized" | "authorization_pending" | "slow_down";
  access_token?: string;
  refresh_token?: string;
  expires_in?: number;
  token_type?: string;
}

/** IPC-layer queue item (matches Go orchestrator.QueueItem). */
export interface IpcQueueItem {
  repo: string;
  issueNumber: number;
  title: string;
  priority: number;
  status: string;
  labels?: string[];
  /** `repo` is the blocker's `owner/name`; absent means the item's own (#2377). */
  blockedBy?: Array<{ number: number; title: string; state: string; repo?: string }>;
  epicOrder?: number;
  isBatch?: boolean;
  epicNumber?: number;
  /** The repository (`owner/name`) of the epic `epicNumber` names (#2377). */
  epicRepo?: string;
  addedAt: string;
  position: number;
  /**
   * The platform run id of the trigger the item was queued for (#2344);
   * absent on every other item.
   */
  remoteRunId?: string;
  /**
   * The run id was attached to the operator's own item for the issue
   * (#2344); a cancel of the run detaches it instead of removing the item.
   */
  remoteRunAttached?: boolean;
  /** A remote run request's adapter pin (#1656); absent on every other item. */
  requestedAdapter?: string;
  /** A remote run request's model, the `-m` value (#1656). */
  requestedModel?: string;
  /** "private" when the item's run is private on the hosted service (#2400). */
  visibility?: string;
  /** The issue's open PR an autonomous dispatch carried (#2541). */
  openPrNumber?: number;
}

/** IPC-layer queue state (matches Go orchestrator.QueueState). */
export interface IpcQueueState {
  schema_version: string;
  status: string;
  items: IpcQueueItem[];
  updated_at: string;
}

export interface RunPipelineResult {
  executionId: string;
  issueNumber: number;
  status: string;
  totalInputTokens?: number;
  totalOutputTokens?: number;
  totalCostUSD?: number;
  perStage?: Array<{
    stage: string;
    inputTokens: number;
    outputTokens: number;
  }>;
}

/**
 * Mattermost slash-command IPC event payload from the Go inbound
 * receiver (`internal/notifications/inbound/dispatcher.go`). Mirrors
 * MattermostSlashEvent on the Go side — the raw webhook fields are
 * preserved and `parsed_command` is the typed PipelineCommand.
 */
export interface MattermostSlashEvent {
  team_id?: string;
  channel_id?: string;
  channel_name?: string;
  user_id?: string;
  user_name?: string;
  command?: string;
  text?: string;
  trigger_word?: string;
  trigger_id?: string;
  response_url?: string;
  parsed_command: MattermostParsedCommand;
}

/** Discriminant tags for MattermostParsedCommand.type. */
export type MattermostCommandType =
  | "status"
  | "run"
  | "pause"
  | "resume"
  | "stop"
  | "queue.add"
  | "queue.remove"
  | "queue.list"
  | "health"
  | "help"
  | "unknown";

export interface MattermostParsedCommand {
  type: MattermostCommandType;
  issue_number?: number;
  repo?: string;
  raw_text: string;
}

/** Matches the Go pipeline.complete event payload from internal/ipc/server.go */
export interface PipelineCompleteEvent {
  executionId: string;
  issueNumber: number;
  success: boolean;
  totalInputTokens: number;
  totalOutputTokens: number;
  /** Always 0 until cost computation is added to the Go layer. */
  totalCostUSD: number;
  perStage: Array<{
    stage: string;
    inputTokens: number;
    outputTokens: number;
  }>;
}

export interface HealthAnalysis {
  overallScore: number;
  dimensions: Record<string, { score: number; findings: string[] }>;
  recommendations: string[];
}

// ---------------------------------------------------------------------------
// Git types (matches Go internal/git/service.go output)
// ---------------------------------------------------------------------------

export interface GitStatusResult {
  isClean: boolean;
  stagedFiles?: Array<{ path: string; status: string }>;
  unstagedFiles?: Array<{ path: string; status: string }>;
  untrackedFiles?: string[];
}

export interface GitLogEntry {
  hash: string;
  message: string;
  author: string;
  date: string;
}

export interface GitCleanupMergedBranchesResult {
  deleted: string[];
  count: number;
}

/**
 * Result of `git.composeBranchName` — THE branch name for an issue (#889).
 *
 * Mirrors `internal/ipc.GitComposeBranchNameResult`. The extension must use
 * this verbatim; composing a name locally is the defect this verb exists to
 * remove, and `internal/git`'s TestNoSecondBranchNameComposerInTypeScript
 * fails the build if one reappears here.
 */
export interface GitComposeBranchNameResult {
  name: string;
}

// ---------------------------------------------------------------------------
// PR list type (matches Go pkg/types PullRequest)
// ---------------------------------------------------------------------------

export interface PullRequestDetail {
  nodeId: string;
  number: number;
  title: string;
  body?: string;
  state: string;
  headRef: string;
  baseRef: string;
  repo: string;
  url: string;
  mergeable?: string;
  reviewStatus?: string;
  checkStatus?: string;
  labels?: string[];
  isDraft: boolean;
  createdAt?: string;
}

/**
 * Result from agent.acknowledgeCommand — runId assigned by the platform. Empty
 * for a `rejected` ack, which starts no run (#1656).
 */
export interface AgentAcknowledgeCommandResult {
  runId: string;
}

/**
 * Result from agent.queueAdd (#2440): the daemon took a `queue_add` command
 * the extension received on its own agent's stream, and answers it itself.
 */
export interface AgentQueueAddResult {
  accepted: boolean;
}

/**
 * Result from agent.attachExecutor (#1894): the daemon now hands a run a
 * conversation dispatches to this extension, which executes the triggers the
 * daemon relays.
 */
export interface AgentAttachExecutorResult {
  attached: boolean;
}

/**
 * Result from agent.executionProfile (#1567): the profile the agent
 * advertises, and whether its adapter can host a conversational turn (false
 * for every adapter until the daemon's turn runner, #1569, serves one that
 * the conversation spike #1568 adopted).
 */
export interface AgentExecutionProfileResult {
  profile: import("./executionProfile").ExecutionProfile;
  conversation: boolean;
}

/**
 * Result from queue.validatePin (#1656): whether this machine can serve a
 * remote run request's adapter and model, and, when it cannot, the reason the
 * rejected ack carries as its `detail`.
 */
/**
 * Result of queue.removeRemoteRun (#2344): whether the queued item of the
 * remote run was removed. False when no item carries the run id, or when a
 * dispatch already took it (the dispatch then drops the cancelled run).
 */
export interface QueueRemoveRemoteRunResult {
  removed: boolean;
}

/**
 * Result of queue.dropProcessing (#2396): how many dispatched ("processing")
 * items a window reload or close removed with the runs that end, and how many
 * it put back to waiting. Every waiting item stays.
 */
export interface QueueDropProcessingResult {
  dropped: number;
  kept: number;
}

/**
 * A dispatch queue.dropProcessing puts back to waiting (#2396): one the
 * window dequeued and had not begun to start, by repository (the dequeued
 * item's `repo`, "" when it named none) and issue number, with the platform
 * run it serves. No `remoteRunId` serves none.
 */
export interface QueueHandBackRef {
  repo: string;
  issueNumber: number;
  remoteRunId?: string;
  remoteRunAttached?: boolean;
  /** "private" raises the item to private: a private remote run (#2400). */
  visibility?: "private";
}

export interface QueueValidatePinResult {
  ok: boolean;
  reason?: string;
}

/**
 * One repository's autonomous halt (#1148) — the per-repo analogue of
 * pauseReason/pauseTriggeredBy/pausedAt, plus the issue and stage that caused
 * it so a halted repo can always say WHY it stopped.
 */
export interface AutonomousRepoPause {
  repo: string;
  reason?: string;
  triggeredBy?: string;
  pausedAt?: string;
  issue?: number;
  stage?: string;
}

/**
 * One pipeline run still in flight in this window, in either mode (#1511).
 */
export interface RunningPipelineInfo {
  runId: string;
  repo: string;
  issueNumber: number;
  title?: string;
  stage?: string;
  startedAt?: string;
  /** Last time this run reported anything. Absent for an administrative entry. */
  lastProgressAt?: string;
  /**
   * Nothing heard from this run inside the liveness window. Reported rather
   * than filtered: dropping a stale row turns "possibly finished" into
   * "definitely safe to reload", over work that may still be running.
   */
  stale: boolean;
  /** "autonomous" when the scheduler dispatched it, "manual" otherwise. */
  source: string;
  /** The PR this run merged; set means post-merge follow-up, whatever stage says (#2730). */
  mergedPr?: number;
}

/**
 * Result from pipeline.runningSummary — "is any pipeline running in this
 * window?", the question that decides whether a reload is safe (#1511).
 *
 * `autonomous stop` does NOT kill in-flight slots; a window reload does
 * (`deactivate` → `abortAll`). So reload safety is a fact about RUNS, not
 * about the scheduler's status, and it must include manual runs — they die
 * identically and the scheduler has never heard of them.
 */
export interface RunningPipelinesResult {
  count: number;
  runs: RunningPipelineInfo[];
  /** count === 0, computed server-side so every caller agrees on the predicate. */
  reloadSafe: boolean;
  /** The scheduler's own status; absent when no scheduler is attached. */
  autonomousStatus?: string;
}

/** Result from pipeline.recoveryClaim — the lease a recovery transaction runs under (#794). */
export interface RecoveryClaimResult {
  token: string;
  expiresAt: string;
}

/** Result from pipeline.recoveryExecute — which journal steps ran or were skipped (#794). */
export interface RecoveryExecuteResult {
  action: string;
  completedSteps: string[];
  skippedSteps: string[];
}

/**
 * Result from providerKey.acquire (#4226). A grant carries grantId and
 * providerEnvFile, the one-shot 0600 file holding the key; the key itself is
 * never in this payload. halt means the stage must not run: with a reason that
 * contains BLOCKED_DEPENDENCY_MARKER it waits for the operator's funding decision
 * (#4245) and the run defers; any other halt is `on_exhausted: halt`.
 */
export interface ProviderKeyAcquireResult {
  grantId?: string;
  providerEnvFile?: string;
  fingerprint?: string;
  halt: boolean;
  reason?: string;
}

/** Result from autonomous.* methods — autonomous scheduler state snapshot. */
export interface AutonomousStatusResult {
  status: string;
  /** Why the scheduler is currently paused/safety-tripped (Issue #3251). */
  pauseReason?: string;
  /** Structured tag identifying who/what paused the scheduler (Issue #3251). */
  pauseTriggeredBy?: string;
  /** ISO-8601 timestamp the pause/safety-trip transition was recorded. */
  pausedAt?: string;
  /**
   * The machine-halt latch (Issue #405): present iff the SCHEDULER halted the
   * fleet and is waiting for a human. Unlike `status` — which every exit path
   * overwrites on the way out — this is the durable fact, so `machineHalt`
   * rather than `status === "paused"` is what distinguishes "halted, awaiting
   * triage" from an operator's own pause. `status` here is the status the
   * latch restores ("paused" or "safety_tripped").
   */
  machineHalt?: { tag: string; status: string };
  /**
   * Repositories whose autonomous dispatch is halted, keyed "owner/repo"
   * (#1148).
   *
   * A terminal stage failure halts ONE repository now, not the fleet, so
   * `status` stays "running" while these entries hold: the fleet is dispatching
   * and some subset of it is not. Reading only `status` therefore under-reports
   * — every surface that answers "is anything waiting on me?" must consider
   * both. Cleared per-repo by `autonomousResumeRepo`, or wholesale by the
   * fleet-wide `autonomousResume`.
   */
  pausedRepos?: Record<string, AutonomousRepoPause>;
  startedAt: string;
  lastScanAt: string;
  running: { repo: string; number: number; title: string; startedAt: string }[];
  completed: {
    repo: string;
    number: number;
    title: string;
    completedAt: string;
  }[];
  failed: {
    repo: string;
    number: number;
    title: string;
    failedAt: string;
    reason?: string;
    /** Number of times this issue has failed — set by the Go scheduler's
     * dedup-on-write path. Legacy rows written before that existed omit
     * this field; readers should treat its absence as 1. */
    attemptCount?: number;
    /** Timestamp of the first failure for this issue. Legacy rows omit. */
    firstFailedAt?: string;
    /**
     * Terminal failure kind of the latest attempt (`architecture_approval_required`,
     * `not_pipeline_actionable`, `subagent_crash`, …) — the vocabulary of
     * docs/FAILURE_TAXONOMY.md.
     *
     * It is what distinguishes "sidelined pending a human" from "crashed,
     * retry later" in a list that stores both (#1486). An entry whose kind is a
     * human decision point is HELD: the rescan will not re-admit it, and only
     * the action its message names — the approval label / approval file, or an
     * explicit resume — releases it. Absent on rows written before the field
     * existed, which read as retryable.
     */
    kind?: string;
    /**
     * Set when the entry was recorded at its kind's consecutive retry cap
     * (`permission_denied`, #1756). Such an entry is HELD for an operator like
     * a held kind: the rescan does not re-admit it, and only an explicit
     * resume or clear-failures releases it.
     */
    retryCapped?: boolean;
  }[];
  remaining: number;
  tokensSpent: number;
  tokensCeiling: number;
  cyclesRun: number;
  /**
   * Detached board-recovery goroutines still running in the Go scheduler
   * (revert-to-Ready, move-to-Done, promote-unblocked, sideline-halt) — #489.
   *
   * `autonomousStop` is a PAUSE: it neither cancels nor joins this work, on
   * purpose, because cancelling would abort an in-flight MoveStatus and leave
   * an issue stuck "In progress". So a stop can return with a tail of board
   * mutations still in flight, and this count is the only surface that says
   * so. Always present (0 when settled) — never treat absence as zero.
   *
   * It is board writes ONLY, not the scheduler's whole background population:
   * the refinement loop is a tracked goroutine for the life of a run, so a
   * count of everything would read >= 1 whenever autonomous is up.
   */
  boardRecoveryInFlight: number;
  /**
   * Whether the scheduler holds its macOS `caffeinate` sleep assertion (#3136,
   * #3156). Absent means the daemon did not report it, not an error.
   */
  sleepAssertion?: { held: boolean; pid?: number; reason?: string };
  safety?: {
    tripReason?: string;
    consecutiveFailures: number;
    tokensUsed: number;
  };
  /**
   * Issue #3431 — global Anthropic-quota cooldown deadline. ISO-8601 wall-clock
   * time after which the scheduler resumes dispatching. Set when an upstream
   * 5-hour rate-limit bucket is known-exhausted; auto-clears on expiry.
   *
   * Surfaced here (Issue #3446) so the status bar + autonomousRun prompt can
   * render "Autonomous: cooldown until …" instead of the misleading "running".
   */
  quotaCooldownUntil?: string;
  /** Human-readable reason for the active cooldown (Issue #3431/#3446). */
  quotaCooldownReason?: string;
  /**
   * Repositories that keep dispatching on the stored provider key while a plan
   * pause holds the others (#4387). Absent when none does.
   */
  quotaCooldownCoveredRepos?: string[];
  /**
   * Issue #3446 — per-cycle rejection reasons. When a runCycle is suppressed
   * by an active cooldown the scheduler records `{ "quota-cooldown": 1 }` so
   * the TS output channel can log a "[cooldown] Dispatch suppressed …" line
   * on each blocked scan. Other entries (e.g. "blocked-by-open-dep") are
   * informational diagnostics.
   */
  lastRejectionReasons?: Record<string, number>;
  /**
   * Issue #3640 — config-coherence warnings produced at Run() startup.
   * Each entry: `{ severity: "warn"|"info", kind: string, message: string }`.
   * Absent when no warnings exist (omitempty on the Go side).
   */
  configWarnings?: { severity: string; kind: string; message: string }[];
  /**
   * Issue #195 — issues that failed and are waiting out a backoff before
   * re-dispatch, soonest deadline first. Absent when nothing is waiting.
   *
   * Render these. A run in backoff is otherwise INVISIBLE: it leaves `running`,
   * its board item flips back to Ready, and a new run appears minutes later
   * with nothing in between. That is indistinguishable from an idle queue, so
   * an operator watching a fleet recover from a provider outage sees a stalled
   * one and starts intervening in a system that was already healing.
   */
  pendingRetries?: {
    repo: string;
    number: number;
    title?: string;
    /** RFC3339. Derive the countdown from this, not from a server-computed
     * "seconds remaining" — the latter freezes between state pushes. */
    retryAfter: string;
    /** Terminal failure kind, e.g. `api_overloaded`. Lets the UI show a
     * provider blip differently from a defect in our own work. */
    kind?: string;
    reason?: string;
    /** Consecutive retry count for this issue. */
    attempts: number;
  }[];
}

/** One open sub-issue holding a stalled epic back, and why (#4073). */
export interface StuckBlocker {
  number: number;
  title: string;
  reason: string;
}

/**
 * One epic flagged as stalled by the no-silent-stall watchdog (#4073): open
 * with open sub-issues but zero eligible work, no running pipeline, and no
 * sub-issue actively recovering.
 */
export interface StuckEpic {
  repo: string;
  number: number;
  title: string;
  detectedAt: string;
  blockers: StuckBlocker[];
}

/** Result from autonomous.stuckEpics — the most recent idle-scan snapshot. */
export interface StuckEpicsResult {
  stuckEpics: StuckEpic[];
}

/**
 * Result from pipeline.resolveStageBudgets (#1668): the non-USD stage budget
 * (#1652) the Go executor enforces for the same dispatch. A positive ceiling
 * binds; -1 is unlimited and only ever returned for a priced stage.
 * Mirrors `PipelineResolveStageBudgetsResult` (internal/ipc/protocol.go).
 */
export interface PipelineResolveStageBudgetsResult {
  maxTurns: number;
  maxWallClockMs: number;
  maxTokens: number;
  /** A stage no USD cap binds: a local or $0-priced model. */
  zeroCost: boolean;
  /** The context window the dispatch runs with; absent when unknown. */
  contextWindowTokens?: number;
  /** The lines the executor logs for this dispatch, such as a refused -1. */
  warnings?: string[];
}

/** Result from pipeline.setMaxConcurrent / pipeline.getMaxConcurrent. */
export interface PipelineMaxConcurrentResult {
  maxConcurrent: number;
  persisted: boolean;
}

/**
 * Result from autonomous.clearIssueFailures — number of per-issue lifetime
 * failure counters cleared (#3020), and whether the fleet-wide circuit
 * breaker (a separate breaker from the per-issue lifetime cap) is still
 * tripped (#150).
 */
export interface AutonomousClearIssueFailuresResult {
  cleared: number;
  circuitBreakerTripped: boolean;
}

/**
 * Result from autonomous.clearQuotaCooldown — Issue #3446.
 *
 * `cleared` is false when no cooldown was active at call time (no-op clear).
 * `previousUntil` is the ISO-8601 deadline that was in effect immediately
 * before the clear — empty when no cooldown was active.
 */
export interface AutonomousClearQuotaCooldownResult {
  cleared: boolean;
  previousUntil?: string;
}

// ============================================================================
// Action Center — DecisionRequest store (ADR 015)
// ============================================================================

/** One machine-actionable choice on a DecisionRequest card. `verb` MUST be in
 * the closed verb registry; `args` are bounded by the request. */
export interface AttentionOption {
  id: string;
  label: string;
  verb: string;
  args?: Record<string, unknown>;
  style?: "primary" | "default" | "danger";
}

/** ADR-013 trace back-reference pinning the node that raised the request. */
export interface AttentionTraceRef {
  run_id: string;
  producer: string;
  seq: number;
}

/** Card context: repo/issue/pr/run/stage/cost + the trace back-reference.
 *
 * `repo` is the only guaranteed field. A repo-scoped card (issue #93) carries
 * neither `issue` nor `run_id` by design — it describes a condition of the
 * repository, not of a run — so anything keyed on those must tolerate their
 * absence rather than treat it as malformed. */
export interface AttentionContext {
  repo: string;
  issue?: number;
  /** The PR the card is about. Repo-scoped producers name a PR with no issue. */
  pr?: number;
  run_id?: string;
  stage?: string;
  cost_so_far_usd?: number;
  blocker?: string;
  /** Deep link to the forge object that explains the card — the failing check
   * run, the blocked PR. For a card whose only honest affordance is "go look at
   * this", opening this link IS the primary action. */
  url?: string;
  trace_ref?: AttentionTraceRef;
}

/** Lifecycle state machine + audit for one DecisionRequest. */
export interface AttentionLifecycle {
  state: "open" | "acknowledged" | "resolved" | "expired" | "auto_resolved";
  acknowledged?: { actor: string; at: string };
  /** Present while alerting is suppressed. Muting is NOT resolving: the card
   * stays in the inbox at its severity, and the mute drops the moment the
   * request's fingerprint moves (issue #92). */
  muted?: { actor: string; at: string; fingerprint?: string };
  resolved?: {
    actor: string;
    at: string;
    option_id: string;
    steer_text?: string;
    note?: string;
  };
  expired?: { at: string; applied: string };
  /** A sweep retracted the card because the condition cleared — deliberately
   * distinct from `resolved`, which always names a human. */
  auto_resolved?: { at: string; producer?: string; reason: string };
}

/** A DecisionRequest — the materialized card the Action Center renders. */
export interface AttentionRequestView {
  schema_version: number;
  id: string;
  idempotency_key: string;
  kind: "unblock" | "approve" | "choose" | "provide_input" | "handoff" | "resume";
  severity: "fyi" | "blocking_run" | "blocking_fleet";
  title: string;
  body: string;
  context: AttentionContext;
  producer: string;
  options: AttentionOption[];
  steer?: { enabled: boolean; hint?: string };
  created_at: string;
  /** When the condition itself began, as opposed to `created_at` (when a sweep
   * first stored the card). Absent when the producer cannot know it (#1582). */
  onset_at?: string;
  expires_at: string;
  default_action: string;
  lifecycle: AttentionLifecycle;
  /** Raised from a STANDING condition — one that persists across observations
   * and is reconciled by a sweep, rather than an event a run loop saw once.
   * Only standing requests auto-resolve when their condition clears. */
  standing?: boolean;
  /** The MATERIAL state of a standing condition (which checks are failing,
   * which merge blocker applies) — never a timestamp or counter. Equal
   * fingerprints mean the same condition; a changed one re-alerts and drops
   * any mute. */
  fingerprint?: string;
}

/** Result from attention.list — open (and optionally terminal) requests,
 * ordered most-severe-then-newest. */
export interface AttentionListResult {
  requests: AttentionRequestView[];
}

/** Result from attention.resolve. `ok` is false when the verb side-effect
 * failed (the resolution itself still applied, once). */
export interface AttentionResolveResult {
  ok: boolean;
  alreadyResolved: boolean;
}

/** Result from attention.acknowledge. */
export interface AttentionAcknowledgeResult {
  ok: boolean;
}

/** Result from attention.mute / attention.unmute. `muted` is the RESULTING
 * state, which is not always what was asked for — muting an already-terminal
 * request is a no-op the caller should see rather than a silent success. */
export interface AttentionMuteResult {
  ok: boolean;
  muted: boolean;
}

/** Result from attention.raise — the run-scoped producer entry point for the
 * extension operating mode (#305).
 *
 * FOUR reachable answers, four values. `created` means a card is now in front
 * of the operator; `updated` means an open card for the same condition absorbed
 * this observation and its payload moved; `refreshed` means an open card
 * absorbed the observation and was deliberately KEPT AS IT WAS; `not_applicable`
 * means the daemon evaluated the producer's own precondition and it does not
 * hold (the commonest case: the pr-merge block turned out to be in-flight CI).
 * A failure is a rejected promise, never an outcome.
 *
 * `refreshed` is what a raise gets when replacing the open card would have
 * STRIPPED A REMEDY off it. One idempotency key can carry two structurally
 * different offers — `budget-ceiling:<repo>#<n>` is raised with the
 * `budget.raiseCeiling` option when the daemon corroborated the run's spend and
 * without it when it could not — and last-writer-wins let the weaker
 * observation silently rewrite the operator's one-click fix into two noops,
 * including on a card the Go scheduler raised. The store keeps the stronger
 * record; the raiser learns its observation landed and changed nothing visible.
 *
 * The store's `suppressed` is still deliberately absent: it is a STANDING-only
 * branch, and no raiseable producer may be standing (a one-shot raise from a
 * surface has no scan to auto-resolve against, so it cannot satisfy standing's
 * retraction contract — pinned by
 * TestNoRaiseableProducerIsStandingWithoutRetraction). The daemon treats that
 * value as a contract violation and errors rather than returning it. */
export interface AttentionRaiseResult {
  outcome: "created" | "updated" | "refreshed" | "not_applicable";
  /** The live request id. Empty for `not_applicable`. */
  id: string;
}

/** Which force-clear situation an `abandoned-dispatch` raise describes.
 *
 * REQUIRED by that producer and validated against this closed set daemon-side —
 * the mirror of `orchestrator.AbandonedDispatchSituations()`. One producer
 * covers three populations whose operator-facing facts differ, so the daemon
 * builds a different body for each and refuses an unrecognised value rather
 * than defaulting to a confident wrong one.
 *
 * - `reservation-never-started` — wedged inside `startSlotInner`'s worktree
 *   setup. No stage ran, nothing was written, nothing was recorded.
 * - `slot-worktree-preserved` — a real slot; the force-clear booked its
 *   terminal outcome and left the worktree on disk.
 * - `claim-taken-then-wedged` — the dispatch had claimed its own terminal
 *   outcome and then wedged before its callback fired, so NOBODY booked it and
 *   the Go scheduler's seat is still held. */
export type AbandonedDispatchSituation =
  "reservation-never-started" | "slot-worktree-preserved" | "claim-taken-then-wedged";

/** One statusCheckRollup row sent to attention.raise for the branch-protection
 * producer. The daemon classifies; the extension never sends prose.
 *
 * The generated client types `checks` as `unknown[]` (the codegen imports
 * result types only), so THIS declaration is where the shape is enforced —
 * `HeadlessOrchestrator.MergeBlockerSnapshot.checks` and
 * `RunScopedAttentionRaise.checks` both use it, which is the whole call path.
 * `conclusion` is "" for a check that has not concluded; substituting a
 * placeholder makes the payload unable to express in-flight CI and the daemon
 * cards a still-running required check as a branch-protection block. */
export interface AttentionRaiseCheck {
  name: string;
  conclusion: string;
}

/** One repo's outcome from attention.sweep. Every failure mode is a field, not
 * a thrown error: a sweep fires on activation and on a timer, and must never be
 * able to surface a modal because a token expired. */
export interface AttentionSweepRepoResult {
  repo: string;
  /** The sweep declined to reconcile at all (auth / rate-limit). Nothing was
   * created, updated, or retracted. */
  skipped?: boolean;
  skipReason?: string;
  /** The repo could not be swept — unresolvable forge client or bad spec. */
  error?: string;
  /** Producers that observed this repo successfully. */
  evaluated?: string[];
  /** Producer name → the error that stopped it. Its cards were left untouched. */
  failed?: Record<string, string>;
  created: number;
  updated: number;
  refreshed: number;
  suppressed: number;
  autoResolved: number;
}

/** Result from attention.sweep — the repo-scoped evaluation loop (issues
 * #89 / #93). Reconcile, not append: it raises what is newly true, leaves
 * untouched what is still true, and auto-resolves what is no longer true. */
export interface AttentionSweepResult {
  repos: AttentionSweepRepoResult[];
  created: number;
  updated: number;
  autoResolved: number;
  /** Nothing was evaluated: no attention store or no forge factory attached.
   * A legitimate local-first state, not a failure. */
  unavailable?: boolean;
  /** Another sweep was already in flight and this call was declined. */
  busy?: boolean;
  /** A sweep completed within the daemon's SweepMinGap and this call was
   * declined without issuing any forge traffic (#848). Distinct from `busy`:
   * nothing is running, so there is no completion to wait for. */
  throttled?: boolean;
  /** Milliseconds until a sweep would be accepted again. */
  throttledForMs?: number;
  /** Echo of the trigger label the caller sent. */
  reason?: string;
}

/** One repo's outcome from board.changed. */
export interface BoardChangedRepoResult {
  repo: string;
  /** This repo's board moved after `since`. */
  changed: boolean;
  /** The board's last-change time as the probe reported it (RFC 3339). */
  updatedAt?: string;
  /** No forge client resolves for the repo — the sweep would skip it at zero
   * cost too, so it does not vote on the answer. */
  skipped?: boolean;
  skipReason?: string;
  /** The repo resolved but its board could not be probed (no probe
   * capability, or the probe errored). Counts as changed. */
  unprobeable?: boolean;
  reason?: string;
}

/** Result from board.changed — the one-point question the event-driven sweep
 * triggers ask before spending a full attention.sweep. Fails open: every path
 * that is not a confident "nothing moved" answers `changed: true`. */
export interface BoardChangedResult {
  changed: boolean;
  /** The instant the boards were compared against (RFC 3339). Empty when
   * there was nothing to compare against, which reads as changed. */
  since?: string;
  repos: BoardChangedRepoResult[];
  /** The daemon has no forge factory; `changed` is true alongside it. */
  unavailable?: boolean;
  probed: number;
  unprobeable: number;
}

/** Payload of the `attention.event` push (created|updated|acknowledged|
 * resolved|expired). */
export interface AttentionEvent {
  action: string;
  request: AttentionRequestView;
}

// ---------------------------------------------------------------------------
// Doctor (ADR-025). Mirrors internal/doctor/finding.go, remedy.go, progress.go
// and the doctor.* result structs in internal/ipc/protocol.go.
// ---------------------------------------------------------------------------

/** A finding's severity: blocker (exit 2), warning (exit 1), housekeeping and
 * info (never change the exit code). */
export type DoctorSeverity = "blocker" | "warning" | "housekeeping" | "info";

/** auto: applied without a prompt; confirm: needs consent (`confirm: true`);
 * manual: only the operator can act, so it carries steps and links. */
export type DoctorRemedyKind = "auto" | "confirm" | "manual";

/** A verified outcome. Empty for a dry run that only previewed the remedy. */
export type DoctorOutcome =
  "fixed" | "still-present" | "skipped" | "blocked" | "conflict" | "stale" | "";

/** What the engine did with the remedy. */
export type DoctorFixAction = "applied" | "previewed" | "awaiting-consent" | "manual" | "no-remedy";

/** One registered fix for a finding. `verb` is a closed Go registry name. */
export interface DoctorRemedy {
  id: string;
  kind: DoctorRemedyKind;
  summary: string;
  preview: string;
  verb: string;
  reversible: boolean;
  verify: string;
  steps?: string[];
  links?: string[];
}

/** One coded finding. No finding for a check means the check passed. */
export interface DoctorFinding {
  /** "NGD014"; stable, never reused. */
  code: string;
  /** Registry ID of the owning check, e.g. "worktree_leaks". */
  check: string;
  severity: DoctorSeverity;
  title: string;
  cause: string;
  /** Structured, redacted by the daemon before it leaves the process. */
  evidence: Record<string, string> | null;
  /** "docs/DOCTOR.md#ngd014". */
  docs: string;
  /** 16 lowercase hex characters, stable across runs. */
  fingerprint: string;
  /** May be empty; the first is preferred. */
  remedies: DoctorRemedy[] | null;
}

export interface DoctorSummary {
  blocker: number;
  warning: number;
  housekeeping: number;
  info: number;
}

/** One adapter's health row (`adapters` in JSON v2, only when requested). */
export interface DoctorAdapterHealth {
  adapter: string;
  kind: string;
  binary?: string;
  installed: boolean;
  path?: string;
  version?: string;
  version_ok: boolean;
  min_version?: string;
  model?: string;
  model_ok?: boolean;
  ok: boolean;
  remediation?: string;
  code?: string;
  warnings?: string[];
  notes?: string[];
}

/** Result of doctor.run: `nightgauge doctor --json` v2. */
export interface DoctorRunResult {
  v: number;
  findings: DoctorFinding[] | null;
  summary: DoctorSummary;
  healthy: boolean;
  exit_code: number;
  failed_checks: string[] | null;
  errors: string[] | null;
  warnings: string[] | null;
  install_instructions: string;
  adapters?: DoctorAdapterHealth[];
}

/** Result of doctor.applyRemedy. */
export interface DoctorApplyRemedyResult {
  outcome: DoctorOutcome;
  action: DoctorFixAction;
  preview: string;
  detail?: string;
  /** The re-scanned finding; absent when stale. */
  finding?: DoctorFinding;
  remedy?: DoctorRemedy;
  /** The owning check's new evidence when the finding is still present. */
  evidence?: Record<string, string>;
}

/** Result of doctor.recheck: one check's fresh result. */
export interface DoctorRecheckResult {
  check: string;
  title: string;
  status: "passed" | "failed" | "skipped" | "timeout";
  detail?: string;
  findings: DoctorFinding[] | null;
}

export interface DoctorFixLogEntry {
  time: string;
  code: string;
  check: string;
  fingerprint: string;
  remedy: string;
  verb: string;
  outcome: DoctorOutcome;
  detail?: string;
}

/** Result of doctor.history: the local fix log, oldest first. */
export interface DoctorHistoryResult {
  entries: DoctorFixLogEntry[];
  malformed: number;
}

/** Payload of the `doctor.progress` event doctor.run streams, in check order. */
export interface DoctorProgressEvent {
  index: number;
  total: number;
  check: string;
  title: string;
  phase: "started" | "finished" | "skipped" | "timeout";
  status?: "passed" | "failed" | "skipped" | "timeout";
  findings: number;
}

/**
 * Bridged quota/cooldown snapshot from workflow.quotaState — Issue #3909.
 *
 * Single-sources the Go-side ratelimit/cooldown signals (the GitHub
 * REST/GraphQL bucket from the shared tracker + the global dispatch cooldown
 * from the autonomous scheduler, which covers both the Anthropic 5-hour bucket
 * and the GitHub-quota suspension) so the WorkflowExecutor (#3908) can gate a
 * large fan-out without duplicating any quota arithmetic in TypeScript.
 *
 * `exhausted` is the single derived gate signal: true when a dispatch cooldown
 * is active OR the GitHub bucket is depleted to zero. The executor proceeds
 * when false (a status=allowed stall) and defers until `resetsAt`/
 * `cooldownUntil` when true (genuine exhaustion). `remaining`/`limit` are -1
 * and `resetsAt` is 0 when no tracker reading is available.
 */
export interface WorkflowQuotaStateResult {
  remaining: number;
  limit: number;
  resetsAt: number;
  cooldownUntil?: string;
  cooldownReason?: string;
  bucket?: string;
  exhausted: boolean;
}

/**
 * Result from pipeline.cancelActiveForNetworkOutage — Issue #3296.
 *
 * Returned by the Go scheduler after walking the active-stage map and
 * cancelling each context with cause ErrNetworkUnavailable. Empty array
 * when no stages were running at call time.
 */
export interface CancelActiveForNetworkOutageResult {
  cancelledIssues: number[];
}

/**
 * Result from pipeline.cancelForOperatorStop (#1848).
 *
 * The issue numbers whose stage contexts the Go scheduler cancelled with the
 * operator-stop cause, one entry per run. Empty when no matching stage ran.
 */
export interface CancelForOperatorStopResult {
  cancelledIssues: number[];
}

/** Result from focus.show, focus.set, focus.clear — current focus state. */
export interface FocusShowResult {
  activeLens: string;
  description: string;
  setAt: string;
  setBy: string;
  boosts: Record<string, number> | null;
  keywords: string[] | null;
}

/** One entry in the forge.list result. */
export interface ForgeListEntry {
  id: string;
  kind: string;
  base_url: string;
  auth_method: string;
  ca_bundle?: string;
}

/** Result from forge.list. */
export interface ForgeListResult {
  forges: ForgeListEntry[];
}

/** Result from forge.connectionTest. */
export interface ForgeConnectionTestResult {
  ok: boolean;
  latency_ms: number;
  version?: string;
  scopes?: string[];
  error?: string;
}

/** Result from focus.list — all available lenses. */
export interface FocusListResult {
  activeLens: string;
  lenses: {
    name: string;
    description: string;
    boosts: Record<string, number> | null;
    keywords: string[] | null;
    builtin: boolean;
    active: boolean;
  }[];
}

// ---------------------------------------------------------------------------
// Knowledge metrics types (matches internal/knowledge/metrics.Result) — #3600
// ---------------------------------------------------------------------------

/** Aggregated knowledge totals for the window. */
export interface KnowledgeMetricsTotals {
  writes: number;
  reads: number;
  recalls: number;
  recall_hits: number;
  graduations: number;
  scaffolds: number;
  prunes: number;
  indexes: number;
  validates: number;
  stats: number;
  events_in_range: number;
}

/** Per-stage row in the bar chart. */
export interface KnowledgeMetricsPerStage {
  stage: string;
  reads: number;
  writes: number;
  recalls: number;
  recall_hits: number;
}

export interface KnowledgeMetricsTopRecalled {
  path: string;
  hits: number;
}

/**
 * One row in the untouched-entries table.
 *
 * "Untouched" is a READ-side proxy: nobody has looked at the entry lately,
 * which is not the same claim as the entry being out of date. The content's
 * own claim lives in `expired_entries` and `deprecated_entries`.
 */
export interface KnowledgeMetricsUntouchedEntry {
  path: string;
  last_touched_at?: string;
  days_since_touch: number;
}

/** One row in the expired- or deprecated-entries table. */
export interface KnowledgeMetricsLifecycleEntry {
  path: string;
  status: string;
  stale_after?: string;
  superseded_by?: string;
}

export interface KnowledgeMetricsGraduationEntry {
  timestamp: string;
  issue_number?: number;
  path?: string;
  mode: string;
}

/**
 * One ranked recall hit returned by knowledge.search and
 * knowledge.relatedToIssue (#2964). Mirrors `recall.RecallHit` in Go.
 */
export interface KnowledgeRecallHit {
  rank: number;
  score: number;
  path: string;
  kind: string;
  issue_number?: number;
  tags?: string[];
  snippet: string;
  graduated?: boolean;
  /** human-reviewed | machine-confirmed | unverified, derived from `verified`. */
  trust_tier?: string;
  /** draft | stable | deprecated. */
  status?: string;
  /** True when the entry's `stale_after` has passed, evaluated at query time. */
  stale: boolean;
  /** The lifecycle factor applied to the BM25 score, so ranking is explainable. */
  lifecycle_multiplier: number;
}

/** Result from knowledge.search (#2964). */
export interface KnowledgeSearchResult {
  hits: KnowledgeRecallHit[];
  total_hits: number;
}

/** Result from knowledge.backlinks (#2964). */
export interface KnowledgeBacklinksResult {
  backlinks: string[];
}

/** Result from knowledge.relatedToIssue (#2964). */
export interface KnowledgeRelatedToIssueResult {
  hits: KnowledgeRecallHit[];
}

/** Result from knowledge.metrics — full aggregator payload. */
export interface KnowledgeMetricsResult {
  window_days: number;
  stale_days: number;
  status: "enabled" | "empty" | "disabled";
  generated_at: string;
  hit_rate?: number;
  totals: KnowledgeMetricsTotals;
  per_stage: KnowledgeMetricsPerStage[];
  top_recalled: KnowledgeMetricsTopRecalled[];
  untouched_entries: KnowledgeMetricsUntouchedEntry[];
  graduation_history: KnowledgeMetricsGraduationEntry[];
  /** Entry count per trust tier; always carries all three keys. */
  trust_distribution: Record<string, number>;
  /** Entries whose `stale_after` has passed. */
  expired_entries: KnowledgeMetricsLifecycleEntry[];
  /** Entries marked `status: deprecated`. */
  deprecated_entries: KnowledgeMetricsLifecycleEntry[];
}

/**
 * Result payload for `diagnostics.recordStageExit` (#3619).
 *
 * Mirrors `internal/ipc.RecordStageExitResult`. `recorded` is true when the
 * Go-side `WriteStageExitRecord` appended a JSONL line to today's
 * `pipelineStateDir(root)/exit-records/<UTC-day>.jsonl` file. False
 * results are reserved for forward-compat — current implementation either
 * returns `true` or surfaces an error via the IPC envelope.
 */
export interface RecordStageExitResult {
  recorded: boolean;
}

// ---------------------------------------------------------------------------
// IpcClientBase
// ---------------------------------------------------------------------------

/** A transport-level IPC failure, as last observed for a given method (#749). */
export interface TransportErrorSnapshot {
  status?: number;
  message: string;
  timestamp: string;
}

export abstract class IpcClientBase implements vscode.Disposable {
  /**
   * Last transport failure per IPC method — read by `Nightgauge: Show
   * Diagnostics` to report "last error per platform surface" without the
   * diagnostics command needing a live instance. Shared across every
   * IpcClientBase (there is only ever one live instance in practice), and
   * intentionally not cleared on success: a stale-but-real last error is
   * more useful for diagnosis than silently forgetting it once traffic
   * flows again.
   *
   * @see logDiagnosticMirror in ../utils/logger.ts — same failure, mirrored
   * into the main channel with endpoint + status.
   */
  private static readonly lastTransportErrors = new Map<string, TransportErrorSnapshot>();

  /**
   * `ExtensionContext.logUri.fsPath`, set once at activation (#2030). The
   * transport log (`ipc-client.log`) is extension-only — no Go reader
   * consumes it — so per ADR-024 § 2 it lives here instead of under the
   * workspace's `cloneLogsDir(root)`. Null (the pre-activation / test
   * default) disables persistent transport logging; the output channel still
   * captures the same content.
   */
  private static extensionLogDir: string | null = null;

  /** Set the extension-only log directory. Call once during activation. */
  static setExtensionLogDir(logDirPath: string): void {
    IpcClientBase.extensionLogDir = logDirPath;
  }

  /** Read-only snapshot of the last transport error observed per IPC method. */
  static getLastTransportErrors(): ReadonlyMap<string, TransportErrorSnapshot> {
    return IpcClientBase.lastTransportErrors;
  }

  private static recordTransportError(method: string, err: unknown): void {
    const message = err instanceof Error ? err.message : String(err);
    const statusMatch = message.match(/\b([1-5]\d{2})\b/);
    const status = statusMatch ? Number(statusMatch[1]) : undefined;
    IpcClientBase.lastTransportErrors.set(method, {
      status,
      message,
      timestamp: new Date().toISOString(),
    });
    logDiagnosticMirror(method, status, message);
  }

  protected process: ChildProcess | null = null;
  private readline: ReadlineInterface | null = null;
  private pending = new Map<number, PendingRequest>();
  private eventHandlers = new Map<string, Set<EventHandler>>();
  private nextId = 1;
  private binaryPath: string | null = null;
  private workspaceRoot: string | null = null;
  private resolvedGitHubToken: string | null = null;
  private resolvedTokenSource: string | null = null;
  /** Keeps the daemon's platform credential equal to the current session (#742). */
  private credentialBridge: PlatformCredentialBridge | null = null;
  /** Re-sends the editor's telemetry consent whenever it changes. */
  private telemetryConsentWatch: vscode.Disposable | null = null;
  private readonly tokenCache = new Map<string, string>();
  private outputChannel: vscode.OutputChannel | null = null;
  private logFileStream: fs.WriteStream | null = null;
  protected starting = false;
  /**
   * The in-flight `start()`, so a concurrent caller can AWAIT the restart
   * instead of being told "already starting" and racing ahead of it (#430).
   * Null whenever `starting` is false; the two are set and cleared together.
   */
  private startPromise: Promise<void> | null = null;
  protected disposed = false;
  private restartTimer: ReturnType<typeof setTimeout> | null = null;
  protected restartAttempts = 0;
  protected readonly maxRestartAttempts = 5;
  private readonly restartBackoffMs = 2000;

  protected readonly _onDidChangeStatus = new vscode.EventEmitter<boolean>();
  readonly onDidChangeStatus = this._onDidChangeStatus.event;

  protected readonly _onPipelineComplete = new vscode.EventEmitter<PipelineCompleteEvent>();
  /** Fires when the Go backend emits a pipeline.complete event. */
  readonly onPipelineComplete = this._onPipelineComplete.event;

  protected readonly _onMattermostCommand = new vscode.EventEmitter<MattermostSlashEvent>();
  /** Fires when the Go backend emits a mattermost.command event. */
  readonly onMattermostCommand = this._onMattermostCommand.event;

  protected constructor() {
    // Output channel is lazy-initialized in log() to avoid calling
    // vscode.window.createOutputChannel during test imports.
    this.on("pipeline.complete", (data) => {
      this._onPipelineComplete.fire(data as PipelineCompleteEvent);
    });
  }

  // -------------------------------------------------------------------------
  // Lifecycle
  // -------------------------------------------------------------------------

  /**
   * Start the Go binary in serve mode. Resolves when ready.
   *
   * **A concurrent caller awaits the in-flight start rather than returning
   * early (#430).** Returning early is what made this a bug: `callInternal`
   * does `if (!this.isConnected) await this.start()` and then immediately
   * requires `this.process.stdin.writable`. During the backend auto-restart
   * window two calls race the same restart — the first completes it, and the
   * second used to be handed a resolved promise while the process was still
   * spawning, so its very next line threw "Go backend not connected".
   *
   * The throw is invisible where it matters: `markStageRunning` is `void`-
   * called and latches `runningTransitionSent`, so the dropped call is the
   * pid-carrying `running` transition and it is never retried. The run's
   * snapshot then keeps PID 0 for the whole stage, which darkens the
   * liveness ladder's stagePid arm exactly during a long-silent stage.
   */
  async start(): Promise<void> {
    if (this.process) {
      return;
    }
    if (this.startPromise) {
      // Await the SAME start, and surface its failure rather than swallowing
      // it: a caller that cannot get a connection must learn that here, not
      // one line later as an opaque "not connected".
      await this.startPromise;
      return;
    }
    this.starting = true;
    this.startPromise = this.runStart();
    try {
      await this.startPromise;
    } finally {
      this.starting = false;
      this.startPromise = null;
    }
  }

  /**
   * The body of `start()`. Separated so `startPromise` can hold exactly it.
   * Cleanup of `starting` / `startPromise` belongs to `start()`'s finally —
   * doing it here as well would clear the handle a concurrent caller is
   * still awaiting.
   */
  private async runStart(): Promise<void> {
    const path = await this.resolveBinaryPath();
    if (!path) {
      throw new Error("Go binary not found. Install via: brew install nightgauge");
    }
    this.binaryPath = path;
    await this.resolveGitHubToken();
    // The daemon reads a stored license key from the CLI's store, which the
    // startup reconciliation may be writing or replacing (#2027); let it
    // settle so the daemon does not start against a key about to change.
    await whenLicenseReconciled();
    this.spawnProcess();
    // A freshly spawned daemon knows only the license key it was handed in
    // its environment. Hand it the signed-in user's JWT as well, and keep
    // doing so for every later rotation (#742).
    this.syncPlatformSessionToken();
    // Keep the daemon's copy of the editor's telemetry consent current.
    this.watchTelemetryConsent();
    this._onDidChangeStatus.fire(true);
  }

  /** Whether the IPC connection is active. */
  get isConnected(): boolean {
    return this.process !== null && !this.process.killed;
  }

  private spawnProcess(): void {
    if (!this.binaryPath) return;

    const args = ["serve"];
    if (this.workspaceRoot) {
      args.push("--workspace", this.workspaceRoot);
    }
    this.log("Starting Go backend: " + this.binaryPath + " " + args.join(" "));

    // The daemon starts clean of the launching session's residue (#2848),
    // so every stage it spawns does too.
    const env = withoutLaunchingSessionEnv();
    // Always use the resolved token — config-based tokens take priority over
    // the GITHUB_TOKEN env var (which is step 3 in the priority chain).
    // When the token was resolved from the env var itself, this is a no-op.
    if (this.resolvedGitHubToken) {
      env.GITHUB_TOKEN = this.resolvedGitHubToken;
    }
    // The stored Gemini key, for the daemon's Gemini stages only: the daemon
    // gives a stage only the credentials its adapter declares.
    Object.assign(env, geminiApiKeyEnv());

    // Only the platform URL setting is forwarded (#1474). Stored and
    // config-file platform values are the daemon's to read (#2398).
    this.forwardPlatformEnv(env);

    // The editor's telemetry consent, so the daemon never sends run telemetry
    // the user turned off here, not even before the first consent sync.
    env[EDITOR_TELEMETRY_ENV_VAR] = editorTelemetryConsent() ? "on" : "off";
    env[EDITOR_TELEMETRY_STREAMS_ENV_VAR] = editorTelemetryStreamsEnvValue();

    // The window's folders, in order, so the daemon's platform agent declares
    // the workspace this extension's agent declares (#2335). The extension
    // resolves it from the first folder (its git root) and, for a multi-root
    // window with no manifest, from every folder; `--workspace` above is
    // instead the first folder that has a project config, which can differ.
    const windowFolders = (vscode.workspace.workspaceFolders ?? []).map((f) => f.uri.fsPath);
    if (windowFolders.length > 0) {
      env[WINDOW_FOLDERS_ENV_VAR] = JSON.stringify(windowFolders);
    } else {
      delete env[WINDOW_FOLDERS_ENV_VAR];
    }

    // This activation's instance id, so the daemon's agent row speaks for the
    // same window as the extension's (#2418). Never an inherited value: a
    // daemon spawned without a valid id mints its own.
    const instanceId = agentInstanceId();
    if (isValidAgentInstanceId(instanceId)) {
      env[AGENT_INSTANCE_ID_ENV_VAR] = instanceId;
    } else {
      delete env[AGENT_INSTANCE_ID_ENV_VAR];
    }

    // Start the daemon IN the workspace it was told to serve (#1913).
    // `--workspace` is a string the Go side threads through config and the
    // scheduler; it never changes the process's working directory. Anything
    // inside the daemon that resolves a relative path against the cwd —
    // the API ledger did, and wrote nothing as a result — inherited the
    // extension host's directory instead. Unset workspaceRoot keeps today's
    // behaviour (inherit), since there is no better answer to hand it.
    const proc = spawn(this.binaryPath, args, {
      stdio: ["pipe", "pipe", "pipe"],
      env,
      ...(this.workspaceRoot ? { cwd: this.workspaceRoot } : {}),
    });

    this.process = proc;

    // Read newline-delimited JSON from stdout
    this.readline = createInterface({ input: proc.stdout! });
    this.readline.on("line", (line) => this.handleLine(line));

    // Log stderr for diagnostics
    proc.stderr?.on("data", (chunk: Buffer) => {
      this.log(`[stderr] ${chunk.toString().trimEnd()}`);
    });

    proc.on("error", (err) => {
      this.log(`Process error: ${err.message}`);
      this.handleProcessExit(-1);
    });

    proc.on("exit", (code) => {
      this.log(`Process exited with code ${code}`);
      this.handleProcessExit(code ?? 1);
    });
  }

  private handleLine(line: string): void {
    if (!line.trim()) return;

    let parsed: IpcResponse | IpcEvent;
    try {
      parsed = JSON.parse(line);
    } catch {
      this.log(`Invalid JSON from Go binary: ${line.substring(0, 200)}`);
      return;
    }

    // Unsolicited event (no id)
    if ("event" in parsed && typeof (parsed as IpcEvent).event === "string") {
      const evt = parsed as IpcEvent;
      const handlers = this.eventHandlers.get(evt.event);
      if (handlers) {
        for (const handler of handlers) {
          try {
            handler(evt.data);
          } catch (err) {
            this.log(`Event handler error for ${evt.event}: ${err}`);
          }
        }
      }
      return;
    }

    // Response to a pending request
    const resp = parsed as IpcResponse;
    if (resp.id === undefined) return;

    // Got a valid response — process is healthy, reset restart counter
    this.restartAttempts = 0;

    const pending = this.pending.get(resp.id);
    if (!pending) {
      this.log(`No pending request for id ${resp.id}`);
      return;
    }

    this.pending.delete(resp.id);
    clearTimeout(pending.timer);

    if (resp.error) {
      pending.reject(new Error(`IPC error ${resp.error.code}: ${resp.error.message}`));
    } else {
      pending.resolve(resp.result);
    }
  }

  private handleProcessExit(code: number): void {
    const pendingCount = this.pending.size;
    this.log(
      `Go backend process died (code=${code}, pending_requests=${pendingCount}, ` +
        `restart_attempt=${this.restartAttempts}/${this.maxRestartAttempts})`
    );
    this.cleanup();
    this._onDidChangeStatus.fire(false);

    // Reject all pending requests
    for (const [id, pending] of this.pending) {
      clearTimeout(pending.timer);
      pending.reject(new Error(`Go backend exited with code ${code}`));
      this.pending.delete(id);
    }

    // Auto-restart with backoff (capped at maxRestartAttempts)
    if (!this.disposed && this.restartAttempts < this.maxRestartAttempts) {
      this.restartAttempts++;
      const delay = this.restartBackoffMs * Math.pow(2, this.restartAttempts - 1);
      this.log(
        `Restarting Go backend in ${delay}ms (attempt ${this.restartAttempts}/${this.maxRestartAttempts})`
      );
      this.restartTimer = setTimeout(() => {
        this.start().catch((err) => {
          this.log(`Restart failed: ${err}`);
        });
      }, delay);
    } else if (!this.disposed) {
      this.log(
        "Go backend failed to start after maximum restart attempts. " +
          "Check that GITHUB_TOKEN is available (gh auth login)."
      );
      vscode.window
        .showErrorMessage(
          "Nightgauge: Go backend failed to start after " +
            this.maxRestartAttempts +
            " attempts. Ensure GitHub CLI is authenticated (gh auth login).",
          "Retry",
          "Open Terminal"
        )
        .then((choice) => {
          if (choice === "Retry") {
            this.restartAttempts = 0;
            this.start().catch((err) => this.log(`Manual retry failed: ${err}`));
          } else if (choice === "Open Terminal") {
            const terminal = vscode.window.createTerminal("GitHub Auth");
            terminal.show();
            terminal.sendText("gh auth login");
          }
        });
    }
  }

  private cleanup(): void {
    this.readline?.close();
    this.readline = null;
    this.process = null;
  }

  /**
   * Close the transport for good WITHOUT disposing the client object: kill the
   * Go process, latch `disposed` so the restart ladder never fires again, and
   * reject everything in flight with `reason`.
   *
   * Distinct from {@link dispose} on purpose. `dispose()` frees the singleton,
   * so the next `getInstance()` hands out a fresh, un-latched client that
   * happily respawns the binary. ADR-017's protocol hard-fail needs the
   * opposite: one client that stays in place and refuses every call for the
   * rest of the activation. Emitters stay alive so the status listeners still
   * see the disconnect.
   */
  protected shutdownTransport(reason: string): void {
    this.disposed = true;
    if (this.restartTimer) {
      clearTimeout(this.restartTimer);
      this.restartTimer = null;
    }
    for (const [id, pending] of this.pending) {
      clearTimeout(pending.timer);
      pending.reject(new Error(reason));
      this.pending.delete(id);
    }
    if (this.process && !this.process.killed) {
      this.process.kill("SIGTERM");
    }
    this.cleanup();
    this._onDidChangeStatus.fire(false);
  }

  dispose(): void {
    this.disposed = true;
    this.credentialBridge?.dispose();
    this.credentialBridge = null;
    this.telemetryConsentWatch?.dispose();
    this.telemetryConsentWatch = null;
    if (this.restartTimer) {
      clearTimeout(this.restartTimer);
    }
    for (const [, pending] of this.pending) {
      clearTimeout(pending.timer);
      pending.reject(new Error("IPC client disposed"));
    }
    this.pending.clear();
    if (this.process && !this.process.killed) {
      this.process.kill("SIGTERM");
    }
    this.cleanup();
    this.outputChannel?.dispose();
    this.logFileStream?.end();
    this.logFileStream = null;
    this._onDidChangeStatus.dispose();
    this._onPipelineComplete.dispose();
    this._onMattermostCommand.dispose();
  }

  // -------------------------------------------------------------------------
  // IPC transport
  // -------------------------------------------------------------------------

  /**
   * GitHub API methods that hit GitHub's REST or GraphQL endpoints (via the
   * Go binary). Every call to one of these is logged with timestamp and key
   * params so rate-limit incidents can be traced to their source.
   * #3509 — add visibility before optimizing call frequency.
   */
  private static readonly GITHUB_API_METHODS = new Set([
    "board.list",
    "board.counts",
    "board.updateStatus",
    "issue.view",
    "issue.viewMany",
    "issue.create",
    "issue.createSubIssue",
    "issue.linkSubIssue",
    "issue.close",
    "issue.reopen",
    "pr.view",
    "pr.create",
    "epic.progress",
    "epic.checkCompletion",
    "epic.transitionStatus",
    "github.rateLimit",
  ]);

  /**
   * Caller label for the next GitHub-API call(s), e.g. "stall-watchdog" (#360).
   * Backed by the standalone callSource module so call sites can tag fetches
   * (via `withCallSource`) without importing this heavily-mocked module. Kept as
   * a delegating accessor so existing setters (`IpcClientBase.activeCallSource =
   * "user-refresh"`) keep working.
   */
  static get activeCallSource(): string | undefined {
    return getActiveCallSource();
  }
  static set activeCallSource(source: string | undefined) {
    setActiveCallSource(source);
  }

  /**
   * Methods whose daemon-side work is bounded by timeouts longer than the
   * default request timeout. doctor.run runs every check (the adapters check
   * alone may take 90 s) and doctor.applyRemedy and doctor.recheck re-run the
   * owning check, so the configured `timeoutSeconds` is raised to this floor
   * for them rather than failing a scan that is still making progress.
   */
  private static readonly METHOD_MIN_TIMEOUT_MS: Readonly<Record<string, number>> = {
    "doctor.run": 150_000,
    "doctor.applyRemedy": 150_000,
    "doctor.recheck": 150_000,
  };

  /**
   * Send a request and await a typed response.
   *
   * Any rejection — timeout, disconnected backend, a Go-side error — is
   * mirrored into the main diagnostics channel with the failing method and
   * (when parseable) HTTP status before rethrowing unchanged, so a caller
   * whose fetch fails silently still leaves a trace where an operator will
   * actually look (#749). The raw transport log on `this.log()` is
   * unaffected — this only adds a second, filtered destination for the
   * failures that matter.
   *
   * `options.signal` cancels the request (#4135): it rejects with an
   * `AbortError` (see {@link isIpcAbortError}), which is the caller's choice
   * and so is not recorded as a transport error.
   */
  async call<T>(method: string, params?: unknown, options?: IpcCallOptions): Promise<T> {
    try {
      return await this.callInternal<T>(method, params, options?.signal);
    } catch (err) {
      // An abort is the caller's decision, not a transport failure (#4135).
      if (!isIpcAbortError(err)) IpcClientBase.recordTransportError(method, err);
      throw err;
    }
  }

  private async callInternal<T>(
    method: string,
    params?: unknown,
    signal?: AbortSignal
  ): Promise<T> {
    if (signal?.aborted) throw ipcAbortError(method);
    if (IpcClientBase.GITHUB_API_METHODS.has(method)) {
      const source = getActiveCallSource() ?? "unknown";
      const ts = new Date().toISOString();
      const keyParams = this.summariseGithubCallParams(method, params);
      this.log(`[GITHUB-API] ${ts} ${method}${keyParams} src=${source}`);
    }

    if (!this.isConnected) {
      await this.start();
    }

    if (!this.process?.stdin?.writable) {
      throw new Error("Go backend not connected");
    }

    const id = this.nextId++;
    const request: IpcRequest = { id, method };
    if (params !== undefined) {
      request.params = params;
    }

    if (signal?.aborted) throw ipcAbortError(method);

    return new Promise<T>((outerResolve, outerReject) => {
      const onAbort = (): void => {
        const entry = this.pending.get(id);
        if (!entry) return;
        this.pending.delete(id);
        clearTimeout(entry.timer);
        reject(ipcAbortError(method));
        this.sendCancel(id);
      };
      const release = (): void => signal?.removeEventListener("abort", onAbort);
      // Every settle path (response, timeout, write error, shutdown) drops the
      // abort listener so a long-lived signal does not accumulate them.
      const resolve = (value: T): void => {
        release();
        outerResolve(value);
      };
      const reject = (reason: Error): void => {
        release();
        outerReject(reason);
      };
      const timeoutMs = Math.max(
        this.getTimeoutMs(),
        IpcClientBase.METHOD_MIN_TIMEOUT_MS[method] ?? 0
      );
      const timer = setTimeout(() => {
        this.pending.delete(id);
        reject(new Error(`IPC request ${method} timed out after ${timeoutMs}ms`));
        // The caller has given up; stop Go's handler too (#4167).
        this.sendCancel(id);
      }, timeoutMs);

      this.pending.set(id, {
        resolve: resolve as (value: unknown) => void,
        reject,
        timer,
      });
      signal?.addEventListener("abort", onAbort, { once: true });

      const json = JSON.stringify(request) + "\n";
      this.process!.stdin!.write(json, (err) => {
        if (err) {
          this.pending.delete(id);
          clearTimeout(timer);
          reject(new Error(`Failed to write to Go backend: ${err.message}`));
        }
      });
    });
  }

  /**
   * Tell Go to cancel the in-flight request `id`, sent when the call is
   * aborted (#4138) or times out (#4167). Fire-and-forget: it
   * is written straight to stdin with no pending entry or timer, so nothing
   * waits on it. Go answers with a `null` result (or `method not found` on an
   * older binary) under an id that has no pending entry, which is ignored.
   */
  private sendCancel(id: number): void {
    const stdin = this.process?.stdin;
    if (!stdin?.writable) return;
    const request: IpcRequest = { id: this.nextId++, method: "ipc.cancel", params: { id } };
    try {
      stdin.write(JSON.stringify(request) + "\n", () => {});
    } catch {
      // Best effort: a failed cancel leaves Go to finish the handler, whose
      // late response is ignored.
    }
  }

  // -------------------------------------------------------------------------
  // Event subscription
  // -------------------------------------------------------------------------

  /** Extract key identifiers from GitHub API call params for concise log lines. */
  private summariseGithubCallParams(method: string, params: unknown): string {
    if (!params || typeof params !== "object") return "";
    const p = params as Record<string, unknown>;
    const parts: string[] = [];
    if (p.owner) parts.push(`owner=${p.owner}`);
    if (p.repo) parts.push(`repo=${p.repo}`);
    if (p.projectNumber) parts.push(`proj=${p.projectNumber}`);
    if (p.status) parts.push(`status=${p.status}`);
    if (p.number !== undefined) parts.push(`#${p.number}`);
    if (p.numbers && Array.isArray(p.numbers)) parts.push(`numbers=[${p.numbers.join(",")}]`);
    if (method === "board.updateStatus" && p.itemId) parts.push(`item=${p.itemId}`);
    return parts.length > 0 ? ` (${parts.join(" ")})` : "";
  }

  /** Subscribe to unsolicited events from the Go binary. */
  on(event: string, handler: EventHandler): { dispose: () => void } {
    let handlers = this.eventHandlers.get(event);
    if (!handlers) {
      handlers = new Set();
      this.eventHandlers.set(event, handlers);
    }
    handlers.add(handler);
    return { dispose: () => handlers!.delete(handler) };
  }

  // -------------------------------------------------------------------------
  // Helpers
  // -------------------------------------------------------------------------

  /**
   * Resolve a GitHub token for a specific gh CLI user.
   * Uses an in-memory cache to avoid repeated subprocess calls.
   */
  protected async resolveGitHubTokenForUser(user: string): Promise<string | null> {
    if (this.tokenCache.has(user)) {
      return this.tokenCache.get(user)!;
    }
    try {
      const { execFile } = await import("child_process");
      const { promisify } = await import("util");
      const execFileAsync = promisify(execFile);
      const { stdout } = await execFileAsync("gh", ["auth", "token", "--user", user], {
        timeout: 5000,
      });
      const token = stdout.trim();
      if (token) {
        this.tokenCache.set(user, token);
        return token;
      }
    } catch {
      this.log(`WARNING: gh auth token --user ${user} failed. Check: gh auth status`);
    }
    return null;
  }

  /**
   * Resolve the GitHub user for the current workspace from config files.
   * Reads github_user (per-repo) and github_auth.users (global fallback)
   * using a simple YAML line scan.
   * Priority: per-repo github_user > github_auth.users[owner] > null
   */
  private resolveGitHubUserFromConfig(): string | null {
    const fs = require("fs") as typeof import("fs");
    const path = require("path") as typeof import("path");

    const configPaths: string[] = [];
    if (this.workspaceRoot) {
      configPaths.push(path.join(this.workspaceRoot, ".nightgauge", "config.yaml"));
    }
    configPaths.push(getGlobalConfigPath());

    let githubUser: string | null = null;
    let owner: string | null = null;
    const authUsers: Record<string, string> = {};

    for (const configPath of configPaths) {
      if (!fs.existsSync(configPath)) continue;
      try {
        const content = fs.readFileSync(configPath, "utf-8");
        const lines = content.split("\n");
        let inGithubAuth = false;
        let inUsers = false;

        for (const line of lines) {
          const trimmed = line.trim();

          // github_user: only from workspace config (first path)
          if (
            trimmed.startsWith("github_user:") &&
            this.workspaceRoot &&
            configPath.startsWith(this.workspaceRoot)
          ) {
            const val = trimmed.replace("github_user:", "").trim();
            if (val) githubUser = val;
          }

          if (trimmed.startsWith("owner:") && !owner) {
            const val = trimmed.replace("owner:", "").trim();
            if (val) owner = val;
          }

          if (trimmed === "github_auth:") {
            inGithubAuth = true;
            continue;
          }
          if (inGithubAuth && trimmed === "users:") {
            inUsers = true;
            continue;
          }
          if (inUsers) {
            if (trimmed === "" || /^\S/.test(line)) {
              inUsers = false;
              inGithubAuth = false;
              continue;
            }
            const match = trimmed.match(/^(\S+):\s*(.+)$/);
            if (match) {
              authUsers[match[1]] = match[2].trim();
            }
          }
        }
      } catch {
        // Config read failure is non-fatal
      }
    }

    if (githubUser) return githubUser;
    if (owner && authUsers[owner]) return authUsers[owner];
    return null;
  }

  /**
   * Resolve a GitHub token from config.yaml (github_auth.token or github_auth.tokens[owner]).
   *
   * Priority:
   *   1. github_auth.token (project-level PAT, supports env:VAR_NAME)
   *   2. github_auth.tokens[owner] (per-org mapping, supports env:VAR_NAME)
   *
   * Returns { token, source } or null if no config token is found.
   *
   * @see Issue #2670 - Config-based token resolution
   */
  private resolveTokenFromConfig(): { token: string; source: string } | null {
    // 1. Project-level token from github_auth.token
    const directToken = getGitHubAuthToken(this.workspaceRoot ?? undefined);
    if (directToken) {
      return { token: directToken, source: "config (github_auth.token)" };
    }

    // 2. Per-org token from github_auth.tokens[owner]
    const tokensMap = getGitHubAuthTokens(this.workspaceRoot ?? undefined);
    const owner = this.resolveOwnerFromConfig();
    if (owner && tokensMap[owner]) {
      return { token: tokensMap[owner], source: `config (github_auth.tokens.${owner})` };
    }

    // Check all available org tokens if no specific owner found
    const entries = Object.entries(tokensMap);
    if (entries.length > 0) {
      const [firstOwner, firstToken] = entries[0];
      return { token: firstToken, source: `config (github_auth.tokens.${firstOwner})` };
    }

    return null;
  }

  /**
   * Resolve the project owner from config.yaml (the `owner:` field).
   */
  private resolveOwnerFromConfig(): string | null {
    const fsModule = require("fs") as typeof import("fs");
    const pathModule = require("path") as typeof import("path");

    const configPaths: string[] = [];
    if (this.workspaceRoot) {
      configPaths.push(pathModule.join(this.workspaceRoot, ".nightgauge", "config.yaml"));
    }
    configPaths.push(getGlobalConfigPath());

    for (const configPath of configPaths) {
      if (!fsModule.existsSync(configPath)) continue;
      try {
        const content = fsModule.readFileSync(configPath, "utf-8");
        for (const line of content.split("\n")) {
          const trimmed = line.trim();
          if (trimmed.startsWith("owner:")) {
            const val = trimmed.replace("owner:", "").trim();
            if (val) return val;
          }
        }
      } catch {
        // non-fatal
      }
    }
    return null;
  }

  /**
   * Resolve GITHUB_TOKEN from config, environment, or `gh auth token`.
   * VSCode's extension host often lacks shell profile env vars.
   *
   * Priority chain (first non-null wins):
   *   1. github_auth.token in config.yaml (supports env:VAR_NAME)
   *   2. github_auth.tokens[owner] in config.yaml (supports env:VAR_NAME)
   *   3. GITHUB_TOKEN environment variable
   *   4. Per-repo github_user → gh auth token --user X
   *   5. gh auth token (default user)
   *
   * @see Issue #2670 - Config-based token resolution
   */
  private async resolveGitHubToken(): Promise<void> {
    // 1 & 2: Check config.yaml for github_auth.token / github_auth.tokens
    const configResult = this.resolveTokenFromConfig();
    if (configResult) {
      this.resolvedGitHubToken = configResult.token;
      this.resolvedTokenSource = configResult.source;
      this.log(`[IpcClientBase] Resolved GITHUB_TOKEN from ${configResult.source}`);
      return;
    }

    // 3: Already in environment
    if (process.env.GITHUB_TOKEN) {
      this.resolvedGitHubToken = process.env.GITHUB_TOKEN;
      this.resolvedTokenSource = "env (GITHUB_TOKEN)";
      this.log("[IpcClientBase] Resolved GITHUB_TOKEN from environment");
      return;
    }

    // 4: Check per-repo config for github_user mapping
    const githubUser = this.resolveGitHubUserFromConfig();
    if (githubUser) {
      const token = await this.resolveGitHubTokenForUser(githubUser);
      if (token) {
        this.resolvedGitHubToken = token;
        this.resolvedTokenSource = `gh (--user ${githubUser})`;
        this.log(`[IpcClientBase] Obtained GITHUB_TOKEN via gh auth token --user ${githubUser}`);
        return;
      }
      // Warn but continue to fallback
      vscode.window.showWarningMessage(
        `Nightgauge: Failed to resolve token for GitHub user "${githubUser}". ` +
          `Run: gh auth login --user ${githubUser}`
      );
    }

    // 5: Try gh CLI (default active user)
    try {
      const { exec } = await import("child_process");
      const { promisify } = await import("util");
      const execAsync = promisify(exec);
      const { stdout } = await execAsync("gh auth token", { timeout: 5000 });
      const token = stdout.trim();
      if (token) {
        this.resolvedGitHubToken = token;
        this.resolvedTokenSource = "gh (default user)";
        this.log("[IpcClientBase] Obtained GITHUB_TOKEN via gh auth token");
        return;
      }
    } catch {
      // gh not installed or not authenticated
    }

    this.log(
      "WARNING: GITHUB_TOKEN not found in config, environment, or gh auth token. " +
        "The Go backend will fail to start. Run: gh auth login"
    );

    // Show user-facing notification with action button
    vscode.window
      .showWarningMessage(
        "Nightgauge: GitHub authentication required. " +
          'Run "gh auth login" in your terminal to authenticate.',
        "Open Terminal"
      )
      .then((choice) => {
        if (choice === "Open Terminal") {
          const terminal = vscode.window.createTerminal("GitHub Auth");
          terminal.show();
          terminal.sendText("gh auth login");
        }
      });
  }

  /**
   * Get the resolved token source for debugging/display purposes.
   * Returns null if token resolution hasn't been performed yet.
   */
  get tokenSource(): string | null {
    return this.resolvedTokenSource;
  }

  /**
   * Give the daemon the signed-in user's session token, and keep giving it one
   * for as long as the extension lives.
   *
   * The license key forwarded at spawn authenticates an *account*; the hosted
   * API's analytics and audit routes authorise a *user* and 401 anything else,
   * which is why Health, Trends, Cost and Compliance were dead for signed-in
   * users (#742). The bridge is created once and then follows TokenStorage —
   * sign-in, every refresh-manager rotation, and sign-out — because a
   * credential handed over only at spawn expires with the first access token
   * and regresses silently. Each start() re-syncs, since a restarted daemon has
   * forgotten what it was told.
   */
  /**
   * Resolve once the daemon holds the extension's current session token, so a
   * check that Go bears runs with the new credential, not the one it replaced
   * (#4114). Resolves at once when no bridge exists (platform disabled).
   */
  async platformCredentialSynced(): Promise<void> {
    await this.credentialBridge?.sync();
  }

  private syncPlatformSessionToken(): void {
    const tokenStorage = TokenStorage.getInstance();
    if (!tokenStorage) return; // Platform disabled, or tests without bootstrap.
    if (!this.credentialBridge) {
      this.credentialBridge = new PlatformCredentialBridge(
        {
          setSessionToken: async (token: string) => {
            await this.call<{ ok: boolean }>("platform.setSessionToken", { token });
          },
        },
        tokenStorage,
        (message) => this.log(message)
      );
    }
    void this.credentialBridge.sync();
  }

  /**
   * Tell the daemon the editor's telemetry consent whenever VS Code's
   * telemetry level, `nightgauge.telemetry.enabled` or
   * `nightgauge.telemetry.streams` changes, so turning telemetry (or the
   * pipeline-run stream) off in the editor stops the daemon's sending at once
   * (buffered items included). The daemon learns the consent at spawn from its
   * environment (EDITOR_TELEMETRY_ENV_VAR, EDITOR_TELEMETRY_STREAMS_ENV_VAR),
   * so a start sends nothing; the watch is created once and survives restarts.
   */
  private watchTelemetryConsent(): void {
    if (this.telemetryConsentWatch) return;
    const send = (): void => {
      if (!this.isConnected) return; // the next spawn reads it from its env
      this.call<{ ok: boolean }>("platform.setTelemetryConsent", {
        enabled: editorTelemetryConsent(),
        streams: editorTelemetryStreams(),
      }).catch((err: unknown) => {
        this.log(`[IpcClientBase] telemetry consent sync failed: ${String(err)}`);
      });
    };
    const watches: vscode.Disposable[] = [];
    const onSetting = vscode.workspace.onDidChangeConfiguration?.((e) => {
      if (
        e.affectsConfiguration(TELEMETRY_ENABLED_SETTING) ||
        e.affectsConfiguration(TELEMETRY_STREAMS_SETTING)
      ) {
        send();
      }
    });
    if (onSetting) watches.push(onSetting);
    const onLevel = vscode.env?.onDidChangeTelemetryEnabled?.(() => send());
    if (onLevel) watches.push(onLevel);
    this.telemetryConsentWatch = { dispose: () => watches.forEach((w) => w.dispose()) };
  }

  private async resolveBinaryPath(): Promise<string | null> {
    // Resolve workspace root (for --workspace flag, not for binary location)
    this.workspaceRoot = this.resolveWorkspaceRoot();

    return BinaryResolver.fromVSCode().resolve();
  }

  /**
   * Resolve the workspace root containing .nightgauge/config.yaml.
   * This is passed to the Go binary via --workspace flag.
   */
  private resolveWorkspaceRoot(): string | null {
    const { existsSync } = require("fs");
    const { join } = require("path");
    for (const folder of vscode.workspace.workspaceFolders ?? []) {
      const configPath = join(folder.uri.fsPath, ".nightgauge", "config.yaml");
      if (existsSync(configPath)) {
        return folder.uri.fsPath;
      }
    }
    // Fall back to first workspace folder
    return vscode.workspace.workspaceFolders?.[0]?.uri.fsPath ?? null;
  }

  /**
   * Forward the `nightgauge.platform.url` setting to the daemon as
   * NIGHTGAUGE_PLATFORM_URL (#1474), so the daemon resolves the endpoint the
   * extension shows. A URL says where requests go, not whether any are sent.
   *
   * Nothing stored is forwarded (#2398). The daemon reads NIGHTGAUGE_LICENSE_KEY
   * and NIGHTGAUGE_API_KEY from its environment as an explicit opt-in to the
   * platform, whatever `platform.enabled` says, so handing it the key from
   * SecretStorage (or values read from the config files) there registered the
   * machine with `platform.enabled: false`. The daemon reads the stored key
   * itself — the keychain entry the extension writes through `nightgauge auth
   * license set`, or the machine-tier file — and its config, and uses them only
   * when `platform.enabled` is true. A key in the environment that started VS
   * Code is inherited untouched and stays an explicit opt-in.
   */
  private forwardPlatformEnv(env: Record<string, string | undefined>): void {
    const urlOverride = readPlatformUrlOverride(env);
    if (urlOverride?.source === PLATFORM_URL_SETTING) {
      env[PLATFORM_URL_ENV_VAR] = urlOverride.url;
      this.log(`Platform config: ${PLATFORM_URL_ENV_VAR} set from ${PLATFORM_URL_SETTING}`);
    }
  }

  private getTimeoutMs(): number {
    const config = vscode.workspace.getConfiguration("nightgauge.backend");
    // `config.get` is contractually typed to fall back to the provided
    // default, but VS Code's real API (and lightweight test mocks that stub
    // `get` without an implementation) can still hand back `undefined` for an
    // unset key. A non-finite value here becomes a ~1ms timer per Node's
    // setTimeout(NaN) semantics, firing the reject callback almost
    // immediately (#173) — validate before it reaches setTimeout.
    const timeoutSeconds = config.get<number>("timeoutSeconds", 30);
    return Number.isFinite(timeoutSeconds) ? (timeoutSeconds as number) * 1000 : 30_000;
  }

  protected log(message: string): void {
    const line = `[${new Date().toISOString()}] ${redactSecrets(message)}`;
    if (!this.outputChannel) {
      try {
        this.outputChannel = vscode.window.createOutputChannel("Nightgauge Go Backend");
      } catch {
        // Not in a VS Code host (e.g. tests)
        console.log(line);
        return;
      }
    }
    this.outputChannel.appendLine(line);

    // Also write to persistent log file so diagnostics survive extension reloads
    this.writeToLogFile(line);
  }

  /**
   * Write a log line to the persistent IPC log file.
   *
   * Extension-only (#2030): no Go reader consumes this raw transport log, so
   * per ADR-024 § 2 it is created lazily at `<extensionLogDir>/ipc-client.log`
   * — `ExtensionContext.logUri`, set once via {@link setExtensionLogDir} —
   * and never under the workspace. It survives extension reloads / output
   * channel disposal for the lifetime of that directory.
   */
  private writeToLogFile(line: string): void {
    if (!this.logFileStream && IpcClientBase.extensionLogDir) {
      try {
        const logDir = IpcClientBase.extensionLogDir;
        fs.mkdirSync(logDir, { recursive: true });
        const logPath = path.join(logDir, "ipc-client.log");

        // Rotate: if over 5 MB, truncate to last 1 MB
        try {
          const stat = fs.statSync(logPath);
          if (stat.size > 5 * 1024 * 1024) {
            const data = fs.readFileSync(logPath);
            const keep = data.subarray(data.length - 1024 * 1024);
            fs.writeFileSync(logPath, keep);
          }
        } catch {
          // File doesn't exist yet — fine
        }

        this.logFileStream = fs.createWriteStream(logPath, { flags: "a" });
      } catch {
        // Can't create log file — skip silently
        return;
      }
    }
    this.logFileStream?.write(line + "\n");
  }
}
