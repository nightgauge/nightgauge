/**
 * signInRefusal.test.ts — the refusal classifier matches the exact strings the
 * Go daemon emits, and nothing that is a plain network failure (#4114).
 */
import { describe, it, expect } from "vitest";
import {
  isRefusalStatus,
  isRefusalText,
  isSignInRefusal,
  SIGN_IN_REFUSED_MESSAGE,
} from "../../src/platform/signInRefusal";

describe("isSignInRefusal", () => {
  it.each([
    // internal/platform/auth.go ErrSignInRefused wrappers
    "could not sign in to your Nightgauge account: the platform refused the GitHub credential (HTTP 401)",
    "could not sign in to your Nightgauge account: the platform refused the GitHub credential (HTTP 403)",
    // Go wraps a no-response exchange in ErrSignInRefused too: #4049 ADR-003
    // decided a failed sign-in never falls back to offline.
    "could not sign in to your Nightgauge account: no response from the platform: dial tcp",
    // internal/ipc/server.go health handler
    "unexpected health response: 401",
    "unexpected health response: 403",
  ])("classifies %j as a refusal", (msg) => {
    expect(isSignInRefusal(new Error(msg))).toBe(true);
    expect(isSignInRefusal(msg)).toBe(true);
  });

  it.each([
    "unexpected health response: 500",
    "health check failed: dial tcp: connection refused",
    "exchange github token: unexpected response 502",
    "fetch failed",
    "",
  ])("does not classify %j as a refusal", (msg) => {
    expect(isSignInRefusal(new Error(msg))).toBe(false);
  });

  it("returns false for non-error values", () => {
    expect(isSignInRefusal(undefined)).toBe(false);
    expect(isSignInRefusal(401)).toBe(false);
  });
});

describe("isRefusalText", () => {
  it("names only a 401/403, not Go's no-response wrapper", () => {
    expect(isRefusalText("refused the GitHub credential (HTTP 401)")).toBe(true);
    expect(
      isRefusalText("could not sign in to your Nightgauge account: no response from the platform")
    ).toBe(false);
  });
});

describe("isRefusalStatus", () => {
  it("is true only for 401 and 403", () => {
    expect(isRefusalStatus(401)).toBe(true);
    expect(isRefusalStatus(403)).toBe(true);
    expect(isRefusalStatus(500)).toBe(false);
    expect(isRefusalStatus(404)).toBe(false);
  });

  it("exposes a user-facing message", () => {
    expect(SIGN_IN_REFUSED_MESSAGE).toMatch(/could not sign in/i);
  });
});
