/**
 * Classifiers for pr-merge's merge-queue refusal reasons, mirroring
 * internal/orchestrator/recovery (#3198, #4288). Both sides assert the shared
 * corpus internal/orchestrator/recovery/testdata/queue-refusal-corpus.json.
 */

/** pmstages.ReasonMergeQueueFailed (internal/orchestrator/stages/prmerge.go). */
export const REASON_MERGE_QUEUE_FAILED = "merge-queue-failed";
/** pmstages.MergeQueueCodeFailureMarker (stages/prmerge_queue_failure.go). */
export const MERGE_QUEUE_CODE_FAILURE_MARKER = "merge-group code failure";

/** The conflict marker recovery.isQueueConflict looks for. */
export const MERGE_QUEUE_CONFLICT_MARKER = "merge conflict with";

/**
 * Mirrors pmstages.ReasonHead: the lowercased text before the first double
 * quote. pr-merge %q-quotes every PR-authored job and step name, so a token in
 * the head was written by pr-merge, not forged by a job name (#4288).
 */
export function reasonHead(text: string): string {
  const i = text.indexOf('"');
  return (i >= 0 ? text.slice(0, i) : text).toLowerCase();
}

/**
 * Mirrors isQueueConflictText in internal/orchestrator/recovery: both tokens
 * must sit in the reason head, so a quoted PR-authored check, job or step name
 * mentioning a merge conflict cannot route a refusal to conflict recovery
 * (#4297, #4296).
 */
export function isQueueConflictRefusal(reason: string): boolean {
  const head = reasonHead(reason);
  return head.includes(REASON_MERGE_QUEUE_FAILED) && head.includes(MERGE_QUEUE_CONFLICT_MARKER);
}

/** Mirrors recovery.IsQueueCodeFailureText (#3198, #4288). */
export function isQueueCodeFailureRefusal(reason: string): boolean {
  const head = reasonHead(reason);
  return head.includes(REASON_MERGE_QUEUE_FAILED) && head.includes(MERGE_QUEUE_CODE_FAILURE_MARKER);
}

/** A merge-queue refusal the Go registry can recover (#2841, #3339). */
export function isRecoverableQueueRefusal(reason: string): boolean {
  return isQueueConflictRefusal(reason) || isQueueCodeFailureRefusal(reason);
}
