import type { Mock } from "vitest";

/**
 * Resolves on the next call of `mock`, which keeps its current implementation
 * and return value. A test awaits this instead of polling with `vi.waitFor`,
 * whose 1 s default expires on a loaded host (#4542).
 *
 * Arm it BEFORE the action that makes the call: a call already made is not
 * seen. Do not arm it while a `mock…Once` implementation is queued: vitest
 * reports that one as current, so it would become permanent.
 */
export function nextCall(mock: Mock): Promise<void> {
  const original = mock.getMockImplementation();
  return new Promise<void>((resolve) => {
    mock.mockImplementation(function (this: unknown, ...args: unknown[]) {
      resolve();
      return original?.apply(this, args);
    });
  });
}
