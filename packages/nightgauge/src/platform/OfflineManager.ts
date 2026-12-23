/**
 * OfflineManager — Periodic health check and connection state machine.
 *
 * Monitors platform API reachability via `GET /v1/health` (or an injected
 * `IHealthChecker`). Maintains a three-state connection model:
 *
 *   online → degraded → offline
 *
 * Hysteresis: 1 failure to enter degraded, `failureThreshold` consecutive
 * failures to enter offline, and 1 success to recover to online.
 *
 * Two states sit outside the hysteresis (#4114). With no stored credential the
 * manager reports `signed_out` and makes no request. A 401/403 reports
 * `sign_in_refused` at once: a refused credential is not a network failure, so
 * it never reads as `offline` (which pauses running pipelines).
 *
 * Consumers register fallback strategies for named operations (e.g.
 * 'skillResolve') and subscribe to `onStateChanged` events to adapt their
 * behavior when the platform is unreachable.
 *
 * @see Issue #1459 - Offline detection and degraded mode fallback framework
 * @see Issue #1452 - Epic: Platform API integration
 */

import * as vscode from "vscode";
import type {
  ConnectionState,
  ConnectionStateEvent,
  FallbackStrategy,
  IHealthChecker,
  OfflineManagerConfig,
} from "./types";
import { clientHeaders } from "./clientHeaders";
import { isRefusalStatus, isSignInRefusal } from "./signInRefusal";

/** Outcome of one health check. */
type CheckOutcome = "ok" | "refused" | "unreachable";

const DEFAULTS: Required<
  Pick<OfflineManagerConfig, "intervalMs" | "timeoutMs" | "failureThreshold">
> = {
  intervalMs: 60_000,
  timeoutMs: 10_000,
  failureThreshold: 3,
};

export class OfflineManager implements vscode.Disposable {
  // State
  private _state: ConnectionState = "offline";
  private _consecutiveFailures = 0;
  private _timer: ReturnType<typeof setInterval> | null = null;
  private _inFlight: Promise<void> | null = null;
  /** Sequence of the most recently started check. */
  private _startedSeq = 0;
  /** Aborts the in-flight check's request when a newer check supersedes it. */
  private _inFlightAbort: AbortController | null = null;
  /** Sequence of the check whose result was last applied to the state. */
  private _appliedSeq = 0;

  // Config
  private readonly _config: Required<Omit<OfflineManagerConfig, "getCredential">>;
  private readonly _getCredential: OfflineManagerConfig["getCredential"];

  // EventEmitter for state change notifications
  private readonly _onStateChanged = new vscode.EventEmitter<ConnectionStateEvent>();
  readonly onStateChanged = this._onStateChanged.event;

  // Fallback registry
  private readonly _registry = new Map<string, FallbackStrategy>();

  // Optional injected health checker (for PlatformApiClient integration later)
  private readonly _checker: IHealthChecker | null;

  constructor(
    config: Partial<OfflineManagerConfig> & { getBaseUrl: () => string },
    checker?: IHealthChecker,
    private readonly _logger?: {
      debug: (m: string) => void;
      warn: (m: string) => void;
    }
  ) {
    this._config = {
      getBaseUrl: config.getBaseUrl,
      intervalMs: config.intervalMs ?? DEFAULTS.intervalMs,
      timeoutMs: config.timeoutMs ?? DEFAULTS.timeoutMs,
      failureThreshold: config.failureThreshold ?? DEFAULTS.failureThreshold,
    };
    this._getCredential = config.getCredential;
    this._checker = checker ?? null;
  }

  // --- Public API ---

  get state(): ConnectionState {
    return this._state;
  }

  /**
   * Register a fallback strategy for a named operation.
   * Called by consumers: offlineManager.register('skillResolve', localSkillLoader)
   */
  register<T>(operationName: string, strategy: FallbackStrategy<T>): void {
    this._registry.set(operationName, strategy as FallbackStrategy);
  }

  /** Retrieve a registered fallback or undefined if not found. */
  getStrategy<T>(operationName: string): FallbackStrategy<T> | undefined {
    return this._registry.get(operationName) as FallbackStrategy<T> | undefined;
  }

  /**
   * Start the periodic health check timer.
   * Safe to call multiple times — no-op if already running.
   */
  start(): void {
    if (this._timer !== null) return;
    // Run immediately, then on interval
    void this._tick();
    this._timer = setInterval(() => void this._tick(), this._config.intervalMs);
  }

  /**
   * Stop the periodic health check timer.
   * Does NOT clear state — the current connection state is preserved.
   */
  stop(): void {
    if (this._timer !== null) {
      clearInterval(this._timer);
      this._timer = null;
    }
  }

  /**
   * Run one health check now, outside the timer — e.g. right after a sign-in
   * or sign-out, so the state does not wait a full interval to catch up.
   *
   * Always starts a fresh check, even when one is in flight: a check that began
   * before the request read the old credential, so joining it would resolve
   * with a stale answer (#4131). The returned promise settles after this
   * request's own check.
   */
  checkNow(): Promise<void> {
    return this._startCheck();
  }

  dispose(): void {
    this.stop();
    this._inFlightAbort?.abort();
    this._onStateChanged.dispose();
    this._registry.clear();
  }

  // --- State machine (private) ---

  /**
   * Periodic trigger: joins a check already in flight instead of piling slow
   * checks up on the interval. `checkNow()` starts a fresh check instead.
   */
  private _tick(): Promise<void> {
    return this._inFlight ?? this._startCheck();
  }

  /** Start a new check; it becomes the in-flight one until it settles. */
  private _startCheck(): Promise<void> {
    const seq = ++this._startedSeq;
    // A superseded check's result would be discarded anyway; stop its request.
    this._inFlightAbort?.abort();
    const abort = new AbortController();
    this._inFlightAbort = abort;
    const run: Promise<void> = this._runCheck(seq, abort.signal).finally(() => {
      // A newer check may have replaced this one; leave that one in place.
      if (this._inFlight === run) this._inFlight = null;
      if (this._inFlightAbort === abort) this._inFlightAbort = null;
    });
    this._inFlight = run;
    return run;
  }

  /**
   * Apply a check's result only when no newer check has applied one, so an
   * older check that resolves late never overwrites a newer answer (#4131).
   */
  private _applyIfCurrent(seq: number, apply: () => void): void {
    if (seq <= this._appliedSeq) {
      this._logger?.debug(`[OfflineManager] discarding stale result of check ${seq}`);
      return;
    }
    this._appliedSeq = seq;
    apply();
  }

  private async _runCheck(seq: number, superseded: AbortSignal): Promise<void> {
    let credential: string | null = null;
    if (this._getCredential) {
      try {
        credential = (await this._getCredential()) || null;
      } catch (err) {
        // A storage fault reads as signed out; log it so it can be told apart.
        this._logger?.warn(
          `[OfflineManager] could not read the stored credential: ${
            err instanceof Error ? err.message : String(err)
          }`
        );
        credential = null;
      }
      if (!credential) {
        if (superseded.aborted) return;
        // No credential: say so, and send nothing (#4114).
        this._applyIfCurrent(seq, () => {
          this._consecutiveFailures = 0;
          this._transition("signed_out", "no stored credential — no check made");
        });
        return;
      }
    }
    // Superseded while reading the credential: send nothing (#4131).
    if (superseded.aborted) return;
    const outcome = await this._performCheck(credential, superseded);
    // A superseded check read an older credential: its answer is stale, even
    // when it settles before the newer check (#4131).
    if (outcome === null || superseded.aborted) return;
    this._applyIfCurrent(seq, () => this._handleResult(outcome));
  }

  private async _performCheck(
    credential: string | null,
    superseded: AbortSignal
  ): Promise<CheckOutcome | null> {
    if (this._checker) {
      try {
        // Pass the supersede signal so the checker releases its request (#4135).
        const result = await this._checker.checkHealth(superseded);
        if (superseded.aborted) return null;
        if (result.signInRefused) return "refused";
        return result.reachable ? "ok" : "unreachable";
      } catch (err) {
        if (superseded.aborted) return null;
        return isSignInRefusal(err) ? "refused" : "unreachable";
      }
    }
    return this._fetchHealth(credential, superseded);
  }

  private async _fetchHealth(
    credential: string | null,
    superseded: AbortSignal
  ): Promise<CheckOutcome | null> {
    const url = `${this._config.getBaseUrl()}/v1/health`;
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), this._config.timeoutMs);
    const onSuperseded = (): void => controller.abort();
    superseded.addEventListener("abort", onSuperseded, { once: true });
    try {
      const headers = clientHeaders();
      if (credential) {
        headers.Authorization = `Bearer ${credential}`;
      }
      const res = await fetch(url, { headers, signal: controller.signal });
      if (res.ok) return "ok";
      return isRefusalStatus(res.status) ? "refused" : "unreachable";
    } catch {
      return superseded.aborted ? null : "unreachable";
    } finally {
      clearTimeout(timeout);
      superseded.removeEventListener("abort", onSuperseded);
    }
  }

  /**
   * State machine transitions.
   *
   * Online → Degraded: 1st failure (starts counting)
   * Degraded → Offline: failureThreshold consecutive failures
   * Degraded → Online: 1 success (recovers immediately)
   * Offline → Online: 1 success (via degraded intermediate)
   *
   * Hysteresis: failureThreshold failures to go offline, 1 success to come back.
   *
   * Refused (401/403) → sign_in_refused at once, from any state.
   * signed_out / sign_in_refused → online: 1 success.
   * signed_out / sign_in_refused → degraded: 1 failure.
   */
  private _handleResult(outcome: CheckOutcome): void {
    if (outcome === "refused") {
      this._consecutiveFailures = 0;
      this._transition("sign_in_refused", "the platform refused the credential (401/403)");
      return;
    }
    if (outcome === "ok") {
      this._consecutiveFailures = 0;
      if (this._state !== "online") {
        if (this._state === "offline") {
          this._transition("degraded", "1 success from offline — beginning recovery");
        }
        this._transition("online", "1 success — connection restored");
      }
      return;
    }

    // Not reachable
    this._consecutiveFailures++;
    if (
      this._state === "online" ||
      this._state === "signed_out" ||
      this._state === "sign_in_refused"
    ) {
      this._transition("degraded", `1 failure from ${this._state}`);
    } else if (
      this._state === "degraded" &&
      this._consecutiveFailures >= this._config.failureThreshold
    ) {
      this._transition("offline", `${this._consecutiveFailures} consecutive failures`);
    }
    // If already offline, stay offline (no state change)
  }

  private _transition(next: ConnectionState, reason: string): void {
    const prev = this._state;
    if (prev === next) return;
    this._state = next;
    this._logger?.debug(`[OfflineManager] ${prev} → ${next}: ${reason}`);
    this._onStateChanged.fire({
      previous: prev,
      current: next,
      at: new Date().toISOString(),
      reason,
    });
  }
}
