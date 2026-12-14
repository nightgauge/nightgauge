/**
 * signInRefusal — one classifier for "the platform refused the credential".
 *
 * A refused credential is not a network problem. It must never read as
 * "offline" or "check your connection": the user can fix it only by signing
 * in again or using another key. The Go daemon owns the platform HTTP calls
 * (#4049) and reports a refusal as text over IPC, so this module matches the
 * exact strings Go emits:
 *
 *   - `ErrSignInRefused` (internal/platform/auth.go):
 *     "could not sign in to your Nightgauge account: … (HTTP 401)"
 *   - the health handler (internal/ipc/server.go):
 *     "unexpected health response: 401"
 *
 * @see Issue #4114 - Platform client (extension): a credential on every call
 */

/** User-facing summary of a refused credential. */
export const SIGN_IN_REFUSED_MESSAGE = "Could not sign in to your Nightgauge account";

/** HTTP statuses that mean the credential was refused, not that the host is down. */
export function isRefusalStatus(status: number): boolean {
  return status === 401 || status === 403;
}

/** A 401/403 named in Go's error text. */
const REFUSAL_STATUS_PATTERNS: readonly RegExp[] = [
  /\bHTTP (401|403)\b/,
  /health response: (401|403)\b/i,
];

/**
 * Go's ErrSignInRefused sentence. Go also wraps a no-response exchange in it:
 * #4049 ADR-003 decided a failed sign-in is never an offline fallback.
 */
const SIGN_IN_REFUSED_PATTERN = /could not sign in to your Nightgauge account/i;

/** True when the text names an HTTP 401/403 from the platform. */
export function isRefusalText(text: string): boolean {
  return REFUSAL_STATUS_PATTERNS.some((re) => re.test(text));
}

/** True when `err` (an Error, string, or anything else) reports a refused credential. */
export function isSignInRefusal(err: unknown): boolean {
  const text = err instanceof Error ? err.message : typeof err === "string" ? err : "";
  if (!text) return false;
  return SIGN_IN_REFUSED_PATTERN.test(text) || isRefusalText(text);
}
