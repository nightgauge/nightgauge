/**
 * The headers that tell the platform which client sent a request (#4329).
 *
 * `X-Nightgauge-Client-Version` is this extension's own version and nothing
 * else; `X-Nightgauge-Client-Kind` is always `vscode`. Only requests to the
 * platform API carry them, including the audit events sent to
 * `audit.platform_url`.
 */

/** Sent when the extension's own version cannot be read. */
export const FALLBACK_CLIENT_VERSION = "0.1.0";

/**
 * What may be sent as a version: the semver character set, so a line break can
 * never make `fetch` throw, in at most 64 characters to keep the header short.
 */
const CLIENT_VERSION_PATTERN = /^[0-9A-Za-z.+-]{1,64}$/;

let clientVersion = FALLBACK_CLIENT_VERSION;

/**
 * Record the running extension's version. Called once at the top of
 * `activate()`. An absent or unsendable version becomes the fallback.
 */
export function setClientVersion(version: string | undefined): void {
  clientVersion =
    version !== undefined && CLIENT_VERSION_PATTERN.test(version)
      ? version
      : FALLBACK_CLIENT_VERSION;
}

/** The client version and kind headers for one platform request. */
export function clientHeaders(): Record<string, string> {
  return {
    "X-Nightgauge-Client-Version": clientVersion,
    "X-Nightgauge-Client-Kind": "vscode",
  };
}
