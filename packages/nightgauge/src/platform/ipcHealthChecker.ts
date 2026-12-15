/**
 * IPC-backed platform health checker (#2090, #4135).
 *
 * Asks the Go binary for `platform.healthCheck`. OfflineManager passes the
 * signal it aborts when a newer check supersedes this one; the IPC transport
 * then drops the pending request and its timer instead of holding them until
 * Go answers or the timeout fires.
 */

import type { IpcClient } from "../services/IpcClient";
import { isSignInRefusal } from "./signInRefusal";
import type { IHealthChecker } from "./types";

export function createIpcHealthChecker(
  getClient: () => Pick<IpcClient, "platformHealthCheck">
): IHealthChecker {
  return {
    async checkHealth(signal?: AbortSignal) {
      try {
        const resp = await getClient().platformHealthCheck({ signal });
        return { reachable: true, degraded: resp.status !== "ok" };
      } catch (err) {
        // A superseded check has no answer: never report it as unreachable.
        if (signal?.aborted) throw err;
        // A 401/403 is a refused credential, not an unreachable host (#4114).
        return isSignInRefusal(err)
          ? { reachable: false, signInRefused: true }
          : { reachable: false };
      }
    },
  };
}
