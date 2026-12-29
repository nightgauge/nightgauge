import type { OpenDependencyRef } from "../orchestrator/context/ContextAssembler";
import type { PipelineRunResult } from "../services/HeadlessOrchestrator";
import { BLOCKED_DEPENDENCY_MARKER } from "./failureComment";

const MAX_SOURCE_LINE_CHARS = 200;

/**
 * The daemon clips the card's blocker text at attentionBlockerMaxBytes
 * (attention_wiring.go). Past this much of it, a blocker is named by its
 * reference alone, so that the clip does not cut references off.
 */
const FULL_DETAIL_BYTES = 2500;

/**
 * Name each open blocker, with the issue body line it was read from when the
 * dependency was declared in text (#4525). Titles and lines are untrusted and
 * always quoted: the daemon looks for its own markers only before the first
 * quote.
 */
export function describeBlockers(blockedBy: OpenDependencyRef[]): string {
  let list = "";
  for (const dep of blockedBy) {
    const ref = `${dep.repo ? `${dep.repo}#` : "#"}${dep.number}`;
    const title = dep.title ? ` "${dep.title}"` : "";
    const line = dep.sourceLine ? ` — from issue body line "${shorten(dep.sourceLine)}"` : "";
    const full = `${ref}${title}${line}`;
    const fits = Buffer.byteLength(list) + Buffer.byteLength(full) <= FULL_DETAIL_BYTES;
    list += `${list ? ", " : ""}${fits ? full : ref}`;
  }
  return list;
}

function shorten(line: string): string {
  const chars = [...line.replace(/\s+/g, " ").trim()];
  return chars.length > MAX_SOURCE_LINE_CHARS
    ? `${chars.slice(0, MAX_SOURCE_LINE_CHARS).join("")}…`
    : chars.join("");
}

/** The reason a deferred run reports to the Go scheduler, which puts it on the card. */
export function deferralDetail(
  result: Pick<PipelineRunResult, "fundingHold" | "deferredReason" | "error">,
  issueNumber: number
): string {
  return (
    result.fundingHold ??
    result.deferredReason ??
    result.error?.message ??
    `${BLOCKED_DEPENDENCY_MARKER} issue #${issueNumber} deferred — blocked by open dependencies`
  );
}
