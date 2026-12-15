import { describe, expect, it, vi } from "vitest";
import { createIpcHealthChecker } from "../../src/platform/ipcHealthChecker";

function abortError(): Error {
  const err = new Error("IPC request platform.healthCheck aborted");
  err.name = "AbortError";
  return err;
}

function checkerWith(platformHealthCheck: ReturnType<typeof vi.fn>) {
  return createIpcHealthChecker(() => ({ platformHealthCheck }) as never);
}

describe("createIpcHealthChecker (#4135)", () => {
  it("forwards the signal to platformHealthCheck", async () => {
    const platformHealthCheck = vi.fn().mockResolvedValue({ status: "ok" });
    const controller = new AbortController();
    await expect(checkerWith(platformHealthCheck).checkHealth(controller.signal)).resolves.toEqual({
      reachable: true,
      degraded: false,
    });
    expect(platformHealthCheck).toHaveBeenCalledWith({ signal: controller.signal });
  });

  it("reports a non-ok status as degraded", async () => {
    const platformHealthCheck = vi.fn().mockResolvedValue({ status: "degraded" });
    await expect(checkerWith(platformHealthCheck).checkHealth()).resolves.toEqual({
      reachable: true,
      degraded: true,
    });
  });

  it("rethrows when the signal aborted instead of reporting unreachable", async () => {
    const controller = new AbortController();
    const platformHealthCheck = vi.fn().mockImplementation(async () => {
      controller.abort();
      throw abortError();
    });
    await expect(checkerWith(platformHealthCheck).checkHealth(controller.signal)).rejects.toThrow(
      "aborted"
    );
  });

  it("maps a 401 to signInRefused", async () => {
    const platformHealthCheck = vi
      .fn()
      .mockRejectedValue(new Error("could not sign in to your Nightgauge account: x (HTTP 401)"));
    await expect(
      checkerWith(platformHealthCheck).checkHealth(new AbortController().signal)
    ).resolves.toEqual({ reachable: false, signInRefused: true });
  });

  it("maps any other error to unreachable", async () => {
    const platformHealthCheck = vi.fn().mockRejectedValue(new Error("connection reset"));
    await expect(
      checkerWith(platformHealthCheck).checkHealth(new AbortController().signal)
    ).resolves.toEqual({ reachable: false });
  });
});
