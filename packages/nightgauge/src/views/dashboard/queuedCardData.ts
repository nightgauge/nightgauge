/**
 * Map a queue item to the data backing its dashboard "Up next" card.
 *
 * @see Issue #3291 - Show dropped queue items and their dropReason
 */

import type { QueueItem } from "../../types/queue";
import type { QueuedCardData } from "./SlotCardTypes";

/**
 * `completed` maps to `ready`; only OPEN blockers count; `dropReason` is
 * carried only when the item is `dropped`.
 */
export function toQueuedCardData(item: QueueItem): QueuedCardData {
  const labels = item.labels ?? [];
  const priorityLabel = labels.find((l) => /^P[012]$/.test(l)) as "P0" | "P1" | "P2" | undefined;
  const blockers = (item.blockedBy ?? []).filter((b) => b.state === "OPEN");
  return {
    issueNumber: item.issueNumber,
    title: item.title,
    position: item.position,
    status: item.status === "completed" ? "ready" : item.status,
    isBlocked: blockers.length > 0,
    blockerCount: blockers.length,
    blockerNumbers: blockers.map((b) => b.number),
    labels,
    priority: priorityLabel,
    repoName: item.repoName,
    epicNumber: item.epicNumber,
    addedAt: item.addedAt,
    // Issue #3001 — surface paused-reason so the slot card can render
    // the paused-clock indicator and tooltip.
    pausedReason: item.pausedReason,
    // Issue #3291 — why the scheduler dropped the item.
    dropReason: item.status === "dropped" ? item.dropReason : undefined,
  };
}
