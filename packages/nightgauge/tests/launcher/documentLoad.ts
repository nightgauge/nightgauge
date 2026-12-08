/**
 * Whether a webview document reported in after the panel's last `html`
 * assignment, and the failure line when none did (#3975). Kept free of
 * `vscode` so it is unit-tested here; `tests/vscode-host/` forbids `*.test.ts`.
 * The demo host smoke waits on {@link documentLoadedAfterLastHtml} and its
 * verdict asserts the same predicate.
 */

/** The fields of a captured panel this module reads. */
export interface DocumentLoadTimings {
  /** `Date.now()` of each `webview.html` assignment. */
  htmlSetAt: readonly number[];
  /** `Date.now()` of each message the webview sent. */
  receivedAt: readonly number[];
  /** False when assignments could not be recorded at all. */
  htmlCaptured: boolean;
}

/** A webview message at or after the last html assignment. */
export function documentLoadedAfterLastHtml(p: DocumentLoadTimings): boolean {
  const lastHtml = p.htmlSetAt.at(-1);
  const lastMessage = p.receivedAt.at(-1);
  return lastHtml !== undefined && lastMessage !== undefined && lastMessage >= lastHtml;
}

/**
 * The failure line for a missing load report, or undefined when a document
 * loaded. Names the last assignment as an ISO timestamp and relative to
 * `caseStart`, plus the assignment count.
 */
export function missingLoadReport(p: DocumentLoadTimings, caseStart: number): string | undefined {
  if (!p.htmlCaptured) return "missing document load report: html assignments were not captured";
  const lastHtml = p.htmlSetAt.at(-1);
  if (lastHtml === undefined) {
    return "missing document load report: no html assignment was recorded";
  }
  if (documentLoadedAfterLastHtml(p)) return undefined;
  return (
    "missing document load report: no webview message after the last html assignment " +
    `(${new Date(lastHtml).toISOString()}, +${lastHtml - caseStart}ms after the case start; ` +
    `${p.htmlSetAt.length} html assignments)`
  );
}

/**
 * How many html assignments the panel made before its first document
 * reported in, or undefined while none has (#3984). The dashboard defers
 * every render while a document loads, so a healthy panel answers 1: a
 * higher count is the reassignment churn that kept #3975's panel from ever
 * loading.
 */
export function assignmentsBeforeFirstLoad(p: DocumentLoadTimings): number | undefined {
  const firstHtml = p.htmlSetAt[0];
  if (firstHtml === undefined) return undefined;
  const loadedAt = p.receivedAt.find((at) => at >= firstHtml);
  if (loadedAt === undefined) return undefined;
  return p.htmlSetAt.filter((at) => at <= loadedAt).length;
}
