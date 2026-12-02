/**
 * Issue Queue Types
 *
 * Types and interfaces for issue queue management.
 * Enables queuing issues for sequential processing when a pipeline is active.
 *
 * @see Issue #236 - Queue Issues When Pipeline Active
 * @see docs/ARCHITECTURE.md - Context-Isolated Pipeline Architecture
 */

import type { BlockingIssue } from "../services/ProjectBoardService";

/**
 * Status of a single issue in the queue.
 *
 * `paused` (Issue #3001): item was waiting behind a pipeline that hit a terminal
 * failure. The reason is in `QueueItem.pausedReason`. Resumes only via explicit
 * operator action — never auto-resumes when `pipeline.failure_mode = "halt"`.
 *
 * `dropped` (Issue #3278, #3291): the Go scheduler marked the item as never
 * dispatchable (e.g. its issue closed) instead of deleting it. Dispatch skips
 * it; the reason is in `QueueItem.dropReason`. `queue add` re-queues it.
 */
export type QueueItemStatus =
  "pending" | "ready" | "processing" | "completed" | "failed" | "paused" | "dropped";

/**
 * Why a queue item was paused. Discriminated `kind` so future paused reasons
 * (manual hold, license check, etc.) can be added without re-shaping callers.
 *
 * @see Issue #3001 — Preserve pipeline + queue state on terminal failure
 * @see Issue #3004 — Baseline-CI dependency gate (`baseline_ci_red` variant)
 * @see Issue #231 — Native blockedBy deferral (`blocked_dependency` variant)
 * @see Issue #1146 — Human-only label held at dequeue (`excluded_label` variant)
 */
export type QueueItemPausedReason =
  | {
      kind: "upstream_failure";
      /**
       * Identifier of the failed run that caused this item to pause. Composed as
       * `${issue_number}-${started_at}` in the Go scheduler so callers can
       * correlate with the failed RunRecord in the daily JSONL.
       */
      failed_run_id: string;
      /** Human-readable summary (e.g., "stage feature-dev: stall_kill"). Optional. */
      summary?: string;
    }
  | {
      /**
       * Issue acceptance criteria require a CI baseline that is currently red on
       * `main`. The baseline-CI gate (Issue #3004) emits this variant during
       * issue-pickup Phase 2.8. Nothing resumes the item automatically: an
       * operator runs `nightgauge baseline-gate promote`, which releases it when
       * the last `green_threshold` runs on `main` are all `success`.
       */
      kind: "baseline_ci_red";
      /** Human-readable summary surfaced in the dashboard's paused-items panel. */
      summary?: string;
      /** The workflow file the AC referenced (e.g. `ci.yml`). */
      workflow: string;
      /** Optional named job inside the workflow (e.g. `Integration & E2E Tests`). */
      job?: string;
      /** Number of failed runs in the lookback window at defer time. */
      failed_runs?: number;
      /** Lookback window size used by the gate at defer time. */
      lookback_runs?: number;
    }
  | {
      /**
       * Issue has an OPEN native `blockedBy` dependency (the blocker's PR is not
       * merged). The deps-gate (Issue #231) emits this variant during
       * issue-pickup Phase 2.9. `deps-gate promote` (and the autonomous cascade)
       * resumes the item once all `blockingIssues` have closed. A controlled
       * hold, not a failure.
       */
      kind: "blocked_dependency";
      /** Human-readable summary surfaced in the dashboard's paused-items panel. */
      summary?: string;
      /** The open blockers naming why dispatch is deferred. */
      blockingIssues: { number: number; title?: string; repo?: string }[];
    }
  | {
      /**
       * Item carries a human-only label (`autonomous.exclude_labels`, default
       * `["owner-action"]`) — work a person must do, which the pipeline can
       * only burn tokens on. The Go scheduler's `DequeueIndependent` holds it
       * at the dispatch chokepoint (Issue #1146) instead of claiming a slot.
       * Nothing resumes it automatically: an operator removes the label and
       * re-queues, or discards the item.
       */
      kind: "excluded_label";
      /** Human-readable summary surfaced in the dashboard's paused-items panel. */
      summary?: string;
      /**
       * The label that matched. Carried structurally so readers can name it
       * without parsing `summary`.
       */
      label?: string;
    };

/**
 * A single item in the issue queue
 */
export interface QueueItem {
  /** Issue number */
  issueNumber: number;
  /** Issue title for display */
  title: string;
  /** Position in queue (1-indexed for display) */
  position: number;
  /** Current status of this queue item */
  status: QueueItemStatus;
  /** Why the scheduler dropped this item — set only when status === "dropped" (#3291). */
  dropReason?: string;
  /** Timestamp when added to queue */
  addedAt: string;
  /** Labels from the issue (for priority/context) */
  labels?: string[];
  /** Blocking dependencies (for blocked indicator display) */
  blockedBy?: BlockingIssue[];
  /** Position in epic body's sub-issue list (0-indexed) */
  epicOrder?: number;
  /** Parent epic issue number (set for sub-issues of an epic) */
  epicNumber?: number;
  /**
   * The repository (`owner/name`) of the epic `epicNumber` names. A sub-issue
   * of an epic in another repository has no epic branch in its own (#2377).
   */
  epicRepo?: string;
  /** Repository name (for cross-repo queue display, Issue #2188) */
  repoName?: string;
  /**
   * The platform run id of the trigger this item was queued for (#2344): the
   * run id a dashboard or mobile trigger's ack returned. The slot that opens
   * for the item adopts it, so the platform's verbs for the run reach that
   * slot, and a cancel before the slot opens drops the item. Absent on every
   * other item.
   */
  remoteRunId?: string;
  /**
   * The run id was attached to an item queued for the issue before its
   * trigger arrived (#2344): the item is the operator's work, and serves the
   * remote run too. A cancel of the run before its slot opens detaches the
   * run id and leaves the item to run as it was queued.
   */
  /**
   * The issue's open PR the autonomous scan saw (#2541). The run resumes at
   * pr-merge on it when the worktree holding pr-{N}.json is gone. Absent when
   * the dispatch carried none.
   */
  openPrNumber?: number;
  remoteRunAttached?: boolean;
  /**
   * A remote run request's pin (#1656, ADR-022 § 2): the adapter and model a
   * dashboard or mobile trigger asked for, already accepted by Go's
   * queue.validatePin. Every stage of the run dispatches on them. Absent on
   * every other item.
   */
  requestedAdapter?: string;
  requestedModel?: string;
  /**
   * "private" when the member who queued the item, or the remote trigger it
   * serves, chose a private run (#2400): the slot that opens for it sends
   * the visibility with the run, and the window marks the run private once
   * the hosted service confirms it. Absent on a team item.
   */
  visibility?: "private";
  /**
   * Reason this item is paused. Only present when `status === "paused"`.
   *
   * @see Issue #3001 — terminal failure preservation
   */
  pausedReason?: QueueItemPausedReason;
}

/**
 * Status of the overall queue
 */
export type QueueStatus =
  | "idle" // No items in queue
  | "waiting" // Items queued, waiting for pipeline to complete
  | "processing" // Auto-starting next item
  | "paused"; // Queue paused due to pipeline failure

/**
 * Queue configuration options
 */
export interface QueueConfig {
  /** Maximum number of issues that can be queued (default: 20) */
  maxQueueSize?: number;
  /** Whether to auto-start next issue when pipeline completes (default: true) */
  autoStart?: boolean;
  /** Delay between pipeline completion and next issue start in ms (default: 2000) */
  autoStartDelay?: number;
}

/**
 * Default queue configuration
 */
export const DEFAULT_QUEUE_CONFIG: Required<QueueConfig> = {
  maxQueueSize: 20,
  autoStart: true,
  autoStartDelay: 2000,
};

/**
 * Active pipeline slot information for concurrent execution
 *
 * @see Issue #1621 - Git worktree-based concurrent pipeline execution
 */
export interface ActiveSlot {
  /** Slot index (0-based) */
  slotIndex: number;
  /** Issue number being processed in this slot */
  issueNumber: number;
  /** Absolute path to the worktree directory */
  worktreePath: string;
  /** Git branch name */
  branch: string;
  /** Timestamp when this slot started */
  startedAt: string;
  /** Current pipeline stage */
  currentStage?: string;
  /** Parent epic number (if this is a sub-issue of an epic) */
  epicNumber?: number;
  /** The parent epic's repository, `owner/name` (#2382) */
  epicRepo?: string;
  /**
   * The issue's repository, `owner/name` (absent when unknown). Another
   * repository's issue with the same number can run in another slot (#2403).
   */
  repo?: string;
}

/**
 * Queue state — Go is the authoritative source (schema 2.0+).
 *
 * Kept separate from state.json and batch-state.json to allow
 * independent lifecycle and clean separation of concerns.
 *
 * @see Issue #1898 - Consolidate Queue into Go
 */
export interface QueueState {
  /** Schema version for future migrations */
  schema_version: string;
  /** Current queue status */
  status: QueueStatus;
  /** Queued items in order */
  items: QueueItem[];
  /** Configuration used for this queue (local — not persisted by Go) */
  config?: Required<QueueConfig>;
  /** Timestamp when queue was created/last modified */
  updated_at: string;
  /** Reason for pause (if status is 'paused') */
  pauseReason?: string;
  /**
   * Currently active pipeline slots for concurrent execution.
   * Empty when max_concurrent is 1 (sequential mode).
   *
   * @see Issue #1621 - Git worktree-based concurrent pipeline execution
   */
  activeSlots?: ActiveSlot[];
}

/**
 * Queue schema version — Go is the authoritative owner.
 *
 * 2.0 → 2.1 (Issue #3001): added per-item `paused` status and structured
 * `pausedReason`. Additive; readers default missing `pausedReason` to undefined
 * and treat unknown statuses as `pending`.
 *
 * 2.1 → 2.2 (Issue #3004): added `baseline_ci_red` discriminated variant to
 * `QueueItemPausedReason`. Additive — 2.1 readers ignore the unknown `kind`
 * value (it parses as a generic paused item) and 2.2 readers gain the
 * baseline-CI fields. `baseline-gate promote` — an operator-invoked sweep —
 * resumes 2.2 items when the baseline goes green.
 *
 * 2.2 → 2.3 (Issue #231): added `blocked_dependency` discriminated variant to
 * `QueueItemPausedReason` (with `blockingIssues`). Additive — 2.2 readers ignore
 * the unknown `kind` (it parses as a generic paused item) and 2.3 readers gain
 * the blocker list. `deps-gate promote` resumes 2.3 items when their blockers
 * all close.
 *
 * 2.3 → 2.4 (Issue #1146): added `excluded_label` discriminated variant to
 * `QueueItemPausedReason` (with the matched `label`). Additive — 2.3 readers
 * ignore the unknown `kind` (it parses as a generic paused item) and 2.4
 * readers name the label that held the item. Nothing promotes these: an
 * operator removes the label and re-queues, or discards the item.
 *
 * @see Issue #1898 - Consolidate Queue into Go
 * @see Issue #3001 — Preserve pipeline + queue state on terminal failure
 * @see Issue #3004 — Baseline-CI dependency gate
 * @see Issue #231 — Native blockedBy dependency deferral
 * @see Issue #1146 — exclude_labels enforced at the dequeue chokepoint
 */
export const QUEUE_SCHEMA_VERSION = "2.4";

/**
 * Callbacks for queue events
 */
export interface QueueCallbacks {
  /** Called when an item is added to the queue */
  onItemAdded?: (item: QueueItem) => void;
  /** Called when an item is removed from the queue */
  onItemRemoved?: (issueNumber: number) => void;
  /** Called when the queue is cleared */
  onQueueCleared?: () => void;
  /** Called when next item auto-starts */
  onAutoStart?: (item: QueueItem) => void;
  /** Called when queue is paused due to failure */
  onQueuePaused?: (reason: string) => void;
  /** Called when queue status changes */
  onStatusChanged?: (status: QueueStatus) => void;
  /**
   * Called when pipeline fails with queued items remaining
   * Should return true to continue with next item, false to stop queue
   */
  onPipelineFailure?: (failedIssueNumber: number, queueLength: number) => Promise<boolean>;
  /**
   * Called when a blocked issue is being queued; returns true to add anyway, false to cancel
   *
   * @see Issue #820 - Warn Before Queuing Blocked Issues
   */
  onBlockedWarning?: (
    issueNumber: number,
    issueTitle: string,
    blockerTitles: string[]
  ) => Promise<boolean>;
}

/**
 * Create an initial queue state
 */
export function createInitialQueueState(config: Required<QueueConfig>): QueueState {
  return {
    schema_version: "1.1",
    status: "idle",
    items: [],
    config,
    updated_at: new Date().toISOString(),
  };
}

/**
 * Create a queue item from issue info
 */
export function createQueueItem(
  issueNumber: number,
  title: string,
  position: number,
  labels?: string[],
  blockedBy?: BlockingIssue[],
  epicOrder?: number
): QueueItem {
  return {
    issueNumber,
    title,
    position,
    status: "pending",
    addedAt: new Date().toISOString(),
    labels,
    blockedBy: blockedBy && blockedBy.length > 0 ? blockedBy : undefined,
    epicOrder,
  };
}

/**
 * Recalculate positions after queue modification
 */
export function recalculatePositions(items: QueueItem[]): QueueItem[] {
  return items.map((item, index) => ({
    ...item,
    position: index + 1,
  }));
}

/** The enqueue options that put a dequeued item back as the run it is. */
export interface QueueRequeueOptions {
  repoOverride?: { owner: string; repo: string };
  remoteRunId?: string;
  remoteRunAttached?: boolean;
  requestedAdapter?: string;
  requestedModel?: string;
  visibility?: "private";
  openPrNumber?: number;
}

/**
 * The enqueue options that put a dequeued item back as the run it is
 * (#2337, #2344): under its repository, platform run id and requested adapter
 * and model, so whatever later starts it still serves the same remote run.
 */
export function requeueOptionsFor(item: QueueItem): QueueRequeueOptions {
  const [owner, repo] = item.repoName?.split("/") ?? [];
  return {
    ...(owner && repo ? { repoOverride: { owner, repo } } : {}),
    ...(item.remoteRunId ? { remoteRunId: item.remoteRunId } : {}),
    ...(item.remoteRunId && item.remoteRunAttached ? { remoteRunAttached: true } : {}),
    ...(item.requestedAdapter
      ? { requestedAdapter: item.requestedAdapter, requestedModel: item.requestedModel }
      : {}),
    // A private run goes back private (#2400).
    ...(item.visibility === "private" ? { visibility: "private" as const } : {}),
    ...(item.openPrNumber ? { openPrNumber: item.openPrNumber } : {}),
  };
}
