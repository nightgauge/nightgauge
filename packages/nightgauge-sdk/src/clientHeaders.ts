/**
 * The headers that tell the platform which client sent a request (#4324).
 *
 * `X-Nightgauge-Client-Version` is this package's own version and nothing
 * else; `X-Nightgauge-Client-Kind` is always `sdk`. Spread them after a
 * request's other headers, so nothing replaces them.
 */

/**
 * This package's version. A constant because the SDK runs from source, as
 * CommonJS and inside the extension bundle, and no one way of reading
 * `package.json` works in all three. A test holds the two equal.
 */
export const SDK_VERSION = "0.1.0";

/** Sent when the version is unusable, as the Go client does. */
const FALLBACK_CLIENT_VERSION = "dev";

/**
 * What may be sent as a version: the semver character set, so a line break can
 * never make `fetch` throw, in at most 64 characters. The Go client
 * (`internal/platform/request.go`) applies the same rule.
 */
const CLIENT_VERSION_PATTERN = /^[0-9A-Za-z.+-]{1,64}$/;

/** The client version and kind headers for one platform request. */
export function sdkClientHeaders(version: string = SDK_VERSION): Record<string, string> {
  return {
    "X-Nightgauge-Client-Version": CLIENT_VERSION_PATTERN.test(version)
      ? version
      : FALLBACK_CLIENT_VERSION,
    "X-Nightgauge-Client-Kind": "sdk",
  };
}
