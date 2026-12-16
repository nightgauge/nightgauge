/**
 * IpcClientBase.test.ts — Unit tests for IpcClientBase abstract class.
 *
 * Tests the base class directly via a minimal concrete TestableIpcClient,
 * independent of the IpcClient singleton wrapper used in
 * IpcClient.protocol.test.ts. This covers:
 *
 *  - isConnected getter (false before start, true after, false after dispose/exit)
 *  - onPipelineComplete VSCode event fires when pipeline.complete IPC event received
 *  - start() idempotency: concurrent calls do not spawn multiple processes
 *  - call() auto-start: client starts backend on first call when not connected
 *  - Platform env forwarding: reads .nightgauge/config.yaml for NIGHTGAUGE_*
 *  - dispose() sets disposed flag, preventing auto-restart after process exit
 *  - Multiple independent instances do not share process state
 *
 * @see IpcClient.protocol.test.ts — Protocol-level tests (singleton path)
 * @see src/services/IpcClientBase.ts — Implementation under test
 * @see internal/ipc/protocol.go — Go-side protocol definition
 * @see docs/GO_BINARY.md — IPC architecture
 */

import { describe, it, expect, vi, beforeEach, afterEach, type MockInstance } from "vitest";
import { EventEmitter } from "events";

// ─── Mock setup ──────────────────────────────────────────────────────────────
//
// vi.mock() factories are hoisted to the top of the file before any
// module-level declarations run. Variables referenced inside those factories
// must be created via vi.hoisted() so they are initialised before the
// hoisted vi.mock() calls execute.

const { execFileMock, mockRl, readFileSyncSpy, existsSyncSpy } = vi.hoisted(() => {
  // eslint-disable-next-line @typescript-eslint/no-require-imports
  const { EventEmitter } = require("events") as typeof import("events");

  // Shared mock readline interface: emit('line', json) simulates Go binary output.
  const rl = new EventEmitter() as any;
  rl.setMaxListeners(50);
  rl.close = vi.fn();

  // execFileMock with util.promisify.custom so promisify(execFile) returns
  // { stdout, stderr } instead of just the first argument.
  const mock = vi.fn();
  const kCustomPromisify = Symbol.for("nodejs.util.promisify.custom");
  (mock as any)[kCustomPromisify] = (file: string, args: string[], opts: object) =>
    new Promise<{ stdout: string; stderr: string }>((resolve, reject) => {
      mock(file, args, opts, (err: Error | null, stdout: string, stderr: string) => {
        if (err) reject(err);
        else resolve({ stdout, stderr });
      });
    });

  // Spy on the real (CJS-cached) fs module so that dynamic require("fs") calls
  // inside IpcClientBase.ts method bodies are intercepted. vi.mock("fs") only
  // intercepts static ESM imports; spying on the real module covers require().
  // eslint-disable-next-line @typescript-eslint/no-require-imports
  const realFs = require("fs") as typeof import("fs");
  const readFileSyncSpy = vi.spyOn(realFs, "readFileSync");
  const existsSyncSpy = vi.spyOn(realFs, "existsSync");

  return {
    execFileMock: mock,
    mockRl: rl,
    readFileSyncSpy,
    existsSyncSpy,
  };
});

let mockProc: ReturnType<typeof makeMockProcess>;
let capturedStdinWrites: string[];

function makeMockProcess() {
  capturedStdinWrites = [];
  const proc = new EventEmitter() as any;
  proc.stdin = {
    writable: true,
    write: vi.fn((data: string, cb?: (err?: Error | null) => void) => {
      capturedStdinWrites.push(data);
      cb?.();
      return true;
    }),
  };
  proc.stdout = new EventEmitter();
  proc.stderr = new EventEmitter();
  proc.killed = false;
  proc.pid = 5678;
  proc.kill = vi.fn((signal?: string) => {
    proc.killed = true;
    setImmediate(() => proc.emit("exit", signal === "SIGTERM" ? 0 : 1));
  });
  return proc;
}

vi.mock("child_process", () => ({
  spawn: vi.fn(() => {
    mockProc = makeMockProcess();
    return mockProc;
  }),
  exec: vi.fn(
    (
      _cmd: string,
      _opts: object,
      cb?: (err: Error | null, stdout: string, stderr: string) => void
    ) => {
      cb?.(null, "ghp_test_fallback_token\n", "");
    }
  ),
  execFile: execFileMock,
}));

vi.mock("readline", () => ({
  createInterface: vi.fn(() => mockRl),
}));

vi.mock("fs", () => ({
  existsSync: vi.fn(() => true),
  readFileSync: vi.fn(() => ""),
}));

// Mock nightgaugeConfig so tests can control what getGitHubAuthToken returns without
// relying on the real file system (nightgaugeConfig uses "node:fs" which is a
// separate module specifier from "fs" and is not covered by the vi.mock("fs") above).
vi.mock("../../src/utils/nightgaugeConfig", () => ({
  getGitHubAuthToken: vi.fn(() => null),
  getGitHubAuthTokens: vi.fn(() => ({})),
  // Other functions used by nightgaugeConfig are not needed by IpcClientBase
}));

// ─── Import under test ───────────────────────────────────────────────────────

import * as vscode from "vscode";
import { IpcClientBase, isIpcAbortError } from "../../src/services/IpcClientBase";
import { getGitHubAuthToken, getGitHubAuthTokens } from "../../src/utils/nightgaugeConfig";
import { TokenStorage, type TokenChangeEvent } from "../../src/platform/TokenStorage";

// ─── Concrete test subclass ───────────────────────────────────────────────────

/**
 * Minimal concrete subclass for testing IpcClientBase in isolation.
 * Exposes protected members as public getters for assertion without
 * altering production behaviour.
 */
class TestableIpcClient extends IpcClientBase {
  constructor() {
    super();
  }

  getRestartAttempts(): number {
    return this.restartAttempts;
  }

  isStartingFlag(): boolean {
    return this.starting;
  }

  isDisposedFlag(): boolean {
    return this.disposed;
  }

  getProcess() {
    return this.process;
  }
}

// ─── Test helpers ─────────────────────────────────────────────────────────────

/**
 * Emit a JSON line synchronously from the mock readline interface.
 * Triggers IpcClientBase.handleLine() inline — no timers needed.
 */
function simulateResponse(response: object): void {
  mockRl.emit("line", JSON.stringify(response));
}

/**
 * Flush the microtask queue (Promise callbacks) without advancing fake timers.
 */
async function flushPromises(depth = 6): Promise<void> {
  for (let i = 0; i < depth; i++) {
    await Promise.resolve();
  }
}

/**
 * Start a TestableIpcClient with a fake binary path.
 */
async function startTestClient(client: TestableIpcClient): Promise<void> {
  process.env.NIGHTGAUGE_GO_BINARY_PATH = "/fake/nightgauge";
  await client.start();
}

// ─── Tests ───────────────────────────────────────────────────────────────────

describe("IpcClientBase", () => {
  let client: TestableIpcClient;

  beforeEach(async () => {
    vi.clearAllMocks();
    mockRl.removeAllListeners();

    // Restore existsSync / readFileSync defaults after clearAllMocks resets call
    // history. The vi.mock("fs") factory intercepts static ESM imports (used by
    // BinaryResolver.ts). The spies cover dynamic require("fs") in IpcClientBase.
    const fs = await import("fs");
    vi.mocked(fs.existsSync).mockReturnValue(true);
    vi.mocked(fs.readFileSync).mockReturnValue("");
    // Default: no config files found via require("fs") — prevents the real
    // ~/.nightgauge/config.yaml from bleeding into tests.
    existsSyncSpy.mockReturnValue(false);
    readFileSyncSpy.mockReturnValue("");

    // Restore execFileMock default (returns a per-user token successfully).
    execFileMock.mockImplementation(
      (
        _file: string,
        _args: string[],
        _opts: object,
        cb?: (err: Error | null, stdout: string, stderr: string) => void
      ) => {
        cb?.(null, "ghp_per_user_token\n", "");
        return {};
      }
    );

    (vscode.workspace.getConfiguration as unknown as MockInstance).mockReturnValue({
      get: vi.fn(<T>(key: string, defaultValue?: T): T | undefined => {
        if (key === "binaryPath") return "" as unknown as T;
        if (key === "timeoutSeconds") return 30 as unknown as T;
        return defaultValue;
      }),
    });

    (vscode.window.showErrorMessage as unknown as MockInstance).mockResolvedValue(undefined);
    (vscode.window.showWarningMessage as unknown as MockInstance).mockResolvedValue(undefined);

    process.env.GITHUB_TOKEN = "test_token";
    // Clean up platform env vars that may bleed between tests.
    delete process.env.NIGHTGAUGE_PLATFORM_URL;
    delete process.env.NIGHTGAUGE_LICENSE_KEY;
    delete process.env.NIGHTGAUGE_API_KEY;

    // Default: no config-based token (returns null)
    vi.mocked(getGitHubAuthToken).mockReturnValue(null);
    vi.mocked(getGitHubAuthTokens).mockReturnValue({});

    // Replace the non-functional vscode.EventEmitter stub (from setup.ts) with a
    // working implementation so that client.onPipelineComplete() actually
    // registers listeners and fire() calls them. Must happen BEFORE creating
    // TestableIpcClient, because EventEmitters are created as class properties.
    (vscode as any).EventEmitter = class WorkingEventEmitter<T = unknown> {
      private _listeners: ((e: T) => void)[] = [];
      event = (listener: (e: T) => void) => {
        this._listeners.push(listener);
        return {
          dispose: () => {
            this._listeners = this._listeners.filter((l) => l !== listener);
          },
        };
      };
      fire = (data: T) => {
        for (const l of this._listeners) l(data);
      };
      dispose = () => {
        this._listeners = [];
      };
    };

    vi.useFakeTimers();
    client = new TestableIpcClient();
  });

  afterEach(() => {
    client.dispose();
    delete process.env.NIGHTGAUGE_GO_BINARY_PATH;
    delete process.env.GITHUB_TOKEN;
    delete process.env.NIGHTGAUGE_PLATFORM_URL;
    vi.useRealTimers();
  });

  // ── isConnected ────────────────────────────────────────────────────────────

  describe("isConnected", () => {
    it("returns false before start()", () => {
      expect(client.isConnected).toBe(false);
    });

    it("returns true after a successful start()", async () => {
      await startTestClient(client);
      expect(client.isConnected).toBe(true);
    });

    it("returns false after dispose()", async () => {
      await startTestClient(client);
      client.dispose();
      await flushPromises();
      expect(client.isConnected).toBe(false);
    });

    it("returns false after the child process exits unexpectedly", async () => {
      await startTestClient(client);
      expect(client.isConnected).toBe(true);

      mockProc.emit("exit", 1);
      await flushPromises();

      expect(client.isConnected).toBe(false);
    });
  });

  // ── onPipelineComplete ─────────────────────────────────────────────────────

  describe("onPipelineComplete", () => {
    it("fires when pipeline.complete IPC event is received", async () => {
      await startTestClient(client);

      const handler = vi.fn();
      client.onPipelineComplete(handler);

      const payload = {
        executionId: "exec-abc-123",
        issueNumber: 42,
        success: true,
        totalInputTokens: 1200,
        totalOutputTokens: 600,
        totalCostUSD: 0,
        perStage: [{ stage: "feature-dev", inputTokens: 800, outputTokens: 400 }],
      };

      simulateResponse({ event: "pipeline.complete", data: payload });
      await flushPromises();

      expect(handler).toHaveBeenCalledOnce();
      expect(handler).toHaveBeenCalledWith(payload);
    });

    it("does not fire for other event types", async () => {
      await startTestClient(client);

      const handler = vi.fn();
      client.onPipelineComplete(handler);

      simulateResponse({
        event: "stage.complete",
        data: { stage: "feature-dev" },
      });
      simulateResponse({ event: "queue.changed", data: {} });
      simulateResponse({ event: "ipc.ready", data: { protocolVersion: 1 } });
      await flushPromises();

      expect(handler).not.toHaveBeenCalled();
    });

    it("fires multiple times for consecutive pipeline.complete events", async () => {
      await startTestClient(client);

      const handler = vi.fn();
      client.onPipelineComplete(handler);

      const basePayload = {
        executionId: "exec-1",
        issueNumber: 1,
        success: true,
        totalInputTokens: 100,
        totalOutputTokens: 50,
        totalCostUSD: 0,
        perStage: [],
      };

      simulateResponse({
        event: "pipeline.complete",
        data: { ...basePayload, executionId: "exec-1" },
      });
      simulateResponse({
        event: "pipeline.complete",
        data: { ...basePayload, executionId: "exec-2" },
      });
      await flushPromises();

      expect(handler).toHaveBeenCalledTimes(2);
    });
  });

  // ── start() idempotency ────────────────────────────────────────────────────

  describe("start() idempotency", () => {
    it("does not spawn multiple processes when called concurrently", async () => {
      const { spawn } = await import("child_process");
      process.env.NIGHTGAUGE_GO_BINARY_PATH = "/fake/nightgauge";

      // Fire two concurrent start() calls — the starting guard must prevent
      // a second spawn while the first is still resolving binary path.
      await Promise.all([client.start(), client.start()]);

      expect(vi.mocked(spawn)).toHaveBeenCalledTimes(1);
    });

    it("does not spawn again when already connected", async () => {
      const { spawn } = await import("child_process");
      await startTestClient(client);

      const spawnCountBefore = vi.mocked(spawn).mock.calls.length;
      await client.start();

      expect(vi.mocked(spawn).mock.calls.length).toBe(spawnCountBefore);
    });
  });

  // ── The restart race (#430) ───────────────────────────────────────────────
  //
  // start() used to return IMMEDIATELY when another start was in flight. The
  // second caller then fell through to call()'s `if
  // (!this.process?.stdin?.writable) throw` while the process was still
  // spawning. Because markStageRunning is void-called and latches
  // runningTransitionSent, the dropped call is the pid-carrying `running`
  // transition and it is never retried — the snapshot keeps PID 0 for the
  // whole stage.

  describe("concurrent start (#430)", () => {
    it("a second call() racing an in-flight start awaits it instead of throwing", async () => {
      const { spawn } = await import("child_process");
      process.env.NIGHTGAUGE_GO_BINARY_PATH = "/fake/nightgauge";
      expect(client.isConnected).toBe(false);

      // Both issued before either start resolves — the restart window.
      const first = client.call<string>("stage.markRunning");
      const second = client.call<string>("stage.markRunning");

      await flushPromises(10);
      simulateResponse({ id: 1, result: "first" });
      simulateResponse({ id: 2, result: "second" });
      await flushPromises();

      // The assertion is that NEITHER rejects. Asserting only on the first
      // would pass against the bug, since the first caller always won.
      await expect(first).resolves.toBe("first");
      await expect(second).resolves.toBe("second");
      expect(vi.mocked(spawn)).toHaveBeenCalledTimes(1);
    });

    it("a second start() resolves only once the process actually exists", async () => {
      process.env.NIGHTGAUGE_GO_BINARY_PATH = "/fake/nightgauge";

      const first = client.start();
      const second = client.start();
      // Observed after the awaited start, not before: the contract is that a
      // caller which awaited start() may rely on the connection.
      await Promise.all([first, second]);

      expect(client.getProcess()).not.toBeNull();
      expect(client.isStartingFlag()).toBe(false);
    });

    it("a failing start rejects BOTH racers rather than silently resolving one", async () => {
      // No binary path: runStart throws. A concurrent caller must see that
      // failure here, not one line later as an opaque "not connected".
      delete process.env.NIGHTGAUGE_GO_BINARY_PATH;
      existsSyncSpy.mockReturnValue(false);

      const first = client.start();
      const second = client.start();

      await expect(first).rejects.toThrow();
      await expect(second).rejects.toThrow();
    });
  });

  // ── call() auto-start ─────────────────────────────────────────────────────

  describe("call() auto-start", () => {
    it("starts the backend automatically on the first call() when not connected", async () => {
      const { spawn } = await import("child_process");
      process.env.NIGHTGAUGE_GO_BINARY_PATH = "/fake/nightgauge";

      expect(client.isConnected).toBe(false);

      const callPromise = client.call<string>("test.method");

      // Allow start() + request write to complete across multiple microtask ticks.
      await flushPromises(8);

      // Respond now that the request is in flight.
      simulateResponse({ id: 1, result: "auto-started" });
      await flushPromises();

      const result = await callPromise;
      expect(result).toBe("auto-started");
      expect(vi.mocked(spawn)).toHaveBeenCalledTimes(1);
    });
  });

  // ── call() cancellation (#4135) ─────────────────────────────────────────

  describe("call() cancellation (#4135)", () => {
    const pendingSize = (c: TestableIpcClient): number =>
      (c as unknown as { pending: Map<number, unknown> }).pending.size;

    it("aborting mid-flight rejects with AbortError and releases the request", async () => {
      await startTestClient(client);
      const controller = new AbortController();
      const p = client.call<string>("abort.method", undefined, { signal: controller.signal });
      const settled = p.catch((e: unknown) => e);
      await flushPromises();
      expect(pendingSize(client)).toBe(1);

      controller.abort();
      const err = (await settled) as Error;
      expect(err.name).toBe("AbortError");
      expect(isIpcAbortError(err)).toBe(true);
      expect(pendingSize(client)).toBe(0);
      expect(vi.getTimerCount()).toBe(0);

      // A late response for the aborted id is ignored: no throw, no re-settle.
      expect(() => simulateResponse({ id: 1, result: "late" })).not.toThrow();
      await expect(p).rejects.toMatchObject({ name: "AbortError" });
    });

    it("aborting mid-flight sends ipc.cancel naming the request id (#4138)", async () => {
      await startTestClient(client);
      const controller = new AbortController();
      const p = client
        .call("cancel.me", undefined, { signal: controller.signal })
        .catch(() => undefined);
      await flushPromises();
      capturedStdinWrites.length = 0;

      controller.abort();
      await p;
      const sent = capturedStdinWrites.map((w) => JSON.parse(w));
      expect(sent).toHaveLength(1);
      expect(sent[0]).toMatchObject({ method: "ipc.cancel", params: { id: 1 } });
      expect(sent[0].id).toBe(2);
      // Fire-and-forget: no pending entry and no timer for the cancel itself,
      // and Go's null answer to it is ignored.
      expect(pendingSize(client)).toBe(0);
      expect(vi.getTimerCount()).toBe(0);
      expect(() => simulateResponse({ id: sent[0].id, result: null })).not.toThrow();
    });

    it("a timed-out call sends ipc.cancel naming the request id (#4167)", async () => {
      await startTestClient(client);
      const settled = client.call("timeout.method").catch((e: unknown) => e);
      await flushPromises();
      capturedStdinWrites.length = 0;

      await vi.advanceTimersByTimeAsync(31_000);
      const err = (await settled) as Error;
      expect(err.message).toContain("IPC request timeout.method timed out after");
      const sent = capturedStdinWrites.map((w) => JSON.parse(w));
      expect(sent).toHaveLength(1);
      expect(sent[0]).toMatchObject({ method: "ipc.cancel", params: { id: 1 } });
      expect(sent[0].id).toBe(2);
      expect(pendingSize(client)).toBe(0);
      expect(vi.getTimerCount()).toBe(0);
      // A late response for the timed-out id is ignored.
      expect(() => simulateResponse({ id: 1, result: "late" })).not.toThrow();
    });

    it("a call that settles normally sends no ipc.cancel (#4138)", async () => {
      await startTestClient(client);
      const controller = new AbortController();
      const p = client.call<string>("no.cancel", undefined, { signal: controller.signal });
      await flushPromises();
      simulateResponse({ id: 1, result: "ok" });
      await expect(p).resolves.toBe("ok");
      controller.abort();
      const methods = capturedStdinWrites.map((w) => JSON.parse(w).method);
      expect(methods).not.toContain("ipc.cancel");
    });

    it("a timed-out call drops its abort listener and a later abort is a no-op", async () => {
      await startTestClient(client);
      const controller = new AbortController();
      const remove = vi.spyOn(controller.signal, "removeEventListener");
      const p = client.call("slow.method", undefined, { signal: controller.signal });
      const settled = p.catch((e: unknown) => e);
      await flushPromises();
      await vi.advanceTimersByTimeAsync(31_000);
      const err = (await settled) as Error;
      expect(err.message).toContain("timed out");
      expect(remove).toHaveBeenCalledWith("abort", expect.any(Function));
      controller.abort();
      expect(pendingSize(client)).toBe(0);
      // The timeout sent the only cancel; the later abort sends none (#4167).
      const cancels = capturedStdinWrites.filter((w) => JSON.parse(w).method === "ipc.cancel");
      expect(cancels).toHaveLength(1);
    });

    it("a generated method forwards callOptions to call()", async () => {
      const { IpcClientGenerated } = await import("../../src/services/IpcClient.generated");
      const spy = vi
        .spyOn(IpcClientBase.prototype, "call")
        .mockResolvedValue({ status: "ok" } as never);
      try {
        const signal = new AbortController().signal;
        await (IpcClientGenerated.prototype as any).platformHealthCheck.call(client, { signal });
        expect(spy).toHaveBeenCalledWith("platform.healthCheck", undefined, { signal });
      } finally {
        spy.mockRestore();
      }
    });

    it("a pre-aborted signal writes nothing to stdin", async () => {
      await startTestClient(client);
      const controller = new AbortController();
      controller.abort();
      await expect(
        client.call("pre.aborted", undefined, { signal: controller.signal })
      ).rejects.toMatchObject({ name: "AbortError" });
      expect(capturedStdinWrites).toHaveLength(0);
      expect(pendingSize(client)).toBe(0);
    });

    it("an aborted call is not recorded as a transport error", async () => {
      await startTestClient(client);
      const controller = new AbortController();
      const p = client
        .call("abort.notrecorded", undefined, { signal: controller.signal })
        .catch(() => undefined);
      await flushPromises();
      controller.abort();
      await p;
      expect(IpcClientBase.getLastTransportErrors().has("abort.notrecorded")).toBe(false);
    });

    it("a call that settles normally drops its abort listener", async () => {
      await startTestClient(client);
      const controller = new AbortController();
      const remove = vi.spyOn(controller.signal, "removeEventListener");
      const p = client.call<string>("settle.method", undefined, { signal: controller.signal });
      await flushPromises();
      simulateResponse({ id: 1, result: "ok" });
      await expect(p).resolves.toBe("ok");
      expect(remove).toHaveBeenCalledWith("abort", expect.any(Function));
    });
  });

  // ── Config-based token resolution (Issue #2670) ───────────────────────────

  describe("config-based token resolution", () => {
    it("uses config token from github_auth.token when present, before checking env", async () => {
      const { spawn } = await import("child_process");

      // Config returns a direct token; no GITHUB_TOKEN env var
      delete process.env.GITHUB_TOKEN;
      vi.mocked(getGitHubAuthToken).mockReturnValue("ghp_config_direct");

      await startTestClient(client);

      const spawnEnv = vi.mocked(spawn).mock.calls[0]?.[2]?.env as
        Record<string, string> | undefined;
      expect(spawnEnv?.GITHUB_TOKEN).toBe("ghp_config_direct");
    });

    it("falls back to GITHUB_TOKEN env var when no config token is present", async () => {
      const { spawn } = await import("child_process");

      // getGitHubAuthToken and getGitHubAuthTokens both return null/empty (default from beforeEach)
      process.env.GITHUB_TOKEN = "ghp_env_fallback";

      await startTestClient(client);

      const spawnEnv = vi.mocked(spawn).mock.calls[0]?.[2]?.env as
        Record<string, string> | undefined;
      expect(spawnEnv?.GITHUB_TOKEN).toBe("ghp_env_fallback");
    });

    it("config token takes priority over GITHUB_TOKEN env var", async () => {
      const { spawn } = await import("child_process");

      // Both config token and env GITHUB_TOKEN are present; config should win
      process.env.GITHUB_TOKEN = "ghp_env_token";
      vi.mocked(getGitHubAuthToken).mockReturnValue("ghp_config_wins");

      await startTestClient(client);

      const spawnEnv = vi.mocked(spawn).mock.calls[0]?.[2]?.env as
        Record<string, string> | undefined;
      expect(spawnEnv?.GITHUB_TOKEN).toBe("ghp_config_wins");
    });

    it("uses per-org token from github_auth.tokens when direct token absent", async () => {
      const { spawn } = await import("child_process");

      delete process.env.GITHUB_TOKEN;
      // No direct token; per-org map has a token for "myorg"
      vi.mocked(getGitHubAuthToken).mockReturnValue(null);
      vi.mocked(getGitHubAuthTokens).mockReturnValue({ myorg: "ghp_org_token" });

      await startTestClient(client);

      const spawnEnv = vi.mocked(spawn).mock.calls[0]?.[2]?.env as
        Record<string, string> | undefined;
      expect(spawnEnv?.GITHUB_TOKEN).toBe("ghp_org_token");
    });

    it("tokenSource getter returns config-source string after config token resolution", async () => {
      delete process.env.GITHUB_TOKEN;
      vi.mocked(getGitHubAuthToken).mockReturnValue("ghp_source_test");

      await startTestClient(client);

      expect(client.tokenSource).toBeTruthy();
      expect(String(client.tokenSource)).toContain("config");
    });

    it("tokenSource getter returns null when no token has been resolved yet", () => {
      // Client not started — tokenSource should be null
      expect(client.tokenSource).toBeNull();
    });
  });

  // ── Platform env forwarding ────────────────────────────────────────────────

  describe("platform env forwarding", () => {
    // #2398: the daemon reads NIGHTGAUGE_LICENSE_KEY / NIGHTGAUGE_API_KEY /
    // NIGHTGAUGE_PLATFORM_URL as an explicit opt-in, whatever platform.enabled
    // says. Stored and config-file values are the daemon's to read, and it uses
    // them only when platform.enabled is true — so the extension forwards none
    // of them, with the switch off or on.
    for (const enabled of [false, true]) {
      it(`never forwards the SecretStorage license key (platform.enabled: ${enabled})`, async () => {
        const { spawn } = await import("child_process");
        const { SecretStorageService, SECRET_KEYS } =
          await import("../../src/services/SecretStorageService");

        const mockSecrets = {
          get: vi.fn(async (k: string) =>
            k === SECRET_KEYS.platformLicenseKey ? "live_from_keychain" : undefined
          ),
          store: vi.fn(),
          delete: vi.fn(),
          onDidChange: vi.fn(),
        } as unknown as import("vscode").SecretStorage;
        SecretStorageService.resetInstance();
        SecretStorageService.initialize(mockSecrets);
        existsSyncSpy.mockReturnValue(true);
        readFileSyncSpy.mockReturnValue(`platform:\n  enabled: ${enabled}\n`);

        await startTestClient(client);

        const spawnEnv = vi.mocked(spawn).mock.calls[0]?.[2]?.env as
          Record<string, string> | undefined;
        expect(spawnEnv?.NIGHTGAUGE_LICENSE_KEY).toBeUndefined();

        SecretStorageService.resetInstance();
      });

      it(`never forwards platform values read from the config files (platform.enabled: ${enabled})`, async () => {
        const { spawn } = await import("child_process");

        existsSyncSpy.mockReturnValue(true);
        readFileSyncSpy.mockReturnValue(
          `platform:\n  enabled: ${enabled}\n  api_url: https://from-config.example.com\n` +
            "  api_key: key_from_config\n  license_key: lic_from_config\n"
        );

        await startTestClient(client);

        const spawnEnv = vi.mocked(spawn).mock.calls[0]?.[2]?.env as
          Record<string, string> | undefined;
        expect(spawnEnv?.NIGHTGAUGE_PLATFORM_URL).toBeUndefined();
        expect(spawnEnv?.NIGHTGAUGE_API_KEY).toBeUndefined();
        expect(spawnEnv?.NIGHTGAUGE_LICENSE_KEY).toBeUndefined();
      });
    }

    it("does not override NIGHTGAUGE_PLATFORM_URL already set in process.env", async () => {
      const { spawn } = await import("child_process");

      process.env.NIGHTGAUGE_PLATFORM_URL = "https://already-set.example.com";
      existsSyncSpy.mockReturnValue(true);
      readFileSyncSpy.mockReturnValue("platform:\n  api_url: https://from-config.example.com\n");

      await startTestClient(client);

      const spawnEnv = vi.mocked(spawn).mock.calls[0]?.[2]?.env as
        Record<string, string> | undefined;
      // Pre-existing env var must not be overwritten.
      expect(spawnEnv?.NIGHTGAUGE_PLATFORM_URL).toBe("https://already-set.example.com");
    });

    // #1474: the setting sits between the process environment and config.yaml.
    function withPlatformUrlSetting(url: string): void {
      (vscode.workspace.getConfiguration as unknown as MockInstance).mockImplementation(
        (section?: string) => ({
          get: vi.fn(<T>(key: string, defaultValue?: T): T | undefined => {
            if (section === "nightgauge.platform" && key === "url") return url as unknown as T;
            if (key === "binaryPath") return "" as unknown as T;
            if (key === "timeoutSeconds") return 30 as unknown as T;
            return defaultValue;
          }),
        })
      );
    }

    it("forwards nightgauge.platform.url over platform.api_url in config.yaml", async () => {
      const { spawn } = await import("child_process");

      withPlatformUrlSetting("https://from-setting.example.com");
      existsSyncSpy.mockReturnValue(true);
      readFileSyncSpy.mockReturnValue("platform:\n  api_url: https://from-config.example.com\n");

      await startTestClient(client);

      const spawnEnv = vi.mocked(spawn).mock.calls[0]?.[2]?.env as
        Record<string, string> | undefined;
      expect(spawnEnv?.NIGHTGAUGE_PLATFORM_URL).toBe("https://from-setting.example.com");
    });

    it("lets NIGHTGAUGE_PLATFORM_URL in process.env win over the setting", async () => {
      const { spawn } = await import("child_process");

      withPlatformUrlSetting("https://from-setting.example.com");
      process.env.NIGHTGAUGE_PLATFORM_URL = "https://already-set.example.com";

      await startTestClient(client);

      const spawnEnv = vi.mocked(spawn).mock.calls[0]?.[2]?.env as
        Record<string, string> | undefined;
      expect(spawnEnv?.NIGHTGAUGE_PLATFORM_URL).toBe("https://already-set.example.com");
    });
  });

  // ── Editor telemetry consent ──────────────────────────────────────────────

  describe("editor telemetry consent", () => {
    function withTelemetrySetting(enabled: boolean | undefined, streams?: string[]): void {
      (vscode.workspace.getConfiguration as unknown as MockInstance).mockImplementation(
        (section?: string) => ({
          get: vi.fn(<T>(key: string, defaultValue?: T): T | undefined => {
            if (section === "nightgauge" && key === "telemetry.enabled")
              return enabled as unknown as T;
            if (section === "nightgauge" && key === "telemetry.streams")
              return streams as unknown as T;
            if (key === "binaryPath") return "" as unknown as T;
            if (key === "timeoutSeconds") return 30 as unknown as T;
            return defaultValue;
          }),
        })
      );
    }

    async function spawnEnv(): Promise<Record<string, string> | undefined> {
      const { spawn } = await import("child_process");
      await startTestClient(client);
      return vi.mocked(spawn).mock.calls[0]?.[2]?.env as Record<string, string> | undefined;
    }

    afterEach(() => {
      (vscode.env as { isTelemetryEnabled: boolean }).isTelemetryEnabled = true;
    });

    it("hands the daemon the consent at spawn: on by default", async () => {
      expect((await spawnEnv())?.NIGHTGAUGE_EDITOR_TELEMETRY).toBe("on");
    });

    it("hands the daemon 'off' when nightgauge.telemetry.enabled is false", async () => {
      withTelemetrySetting(false);
      expect((await spawnEnv())?.NIGHTGAUGE_EDITOR_TELEMETRY).toBe("off");
    });

    it("hands the daemon the streams the editor allows: all by default", async () => {
      expect((await spawnEnv())?.NIGHTGAUGE_EDITOR_TELEMETRY_STREAMS).toBe(
        "pipeline-run,health,recommendation,trace"
      );
    });

    it("hands the daemon only the streams the setting lists, or 'none'", async () => {
      withTelemetrySetting(true, ["trace", "health", "bogus"]);
      expect((await spawnEnv())?.NIGHTGAUGE_EDITOR_TELEMETRY_STREAMS).toBe("trace,health");
    });

    it("hands the daemon 'none' when the setting lists no stream", async () => {
      withTelemetrySetting(true, []);
      expect((await spawnEnv())?.NIGHTGAUGE_EDITOR_TELEMETRY_STREAMS).toBe("none");
    });

    it("hands the daemon 'off' when VS Code's telemetry is off, whatever the setting", async () => {
      withTelemetrySetting(true);
      (vscode.env as { isTelemetryEnabled: boolean }).isTelemetryEnabled = false;
      expect((await spawnEnv())?.NIGHTGAUGE_EDITOR_TELEMETRY).toBe("off");
    });

    it("sends the new consent when the setting changes, and nothing at start", async () => {
      let onChange: ((e: { affectsConfiguration: (s: string) => boolean }) => void) | null = null;
      (vscode.workspace.onDidChangeConfiguration as unknown as MockInstance).mockImplementation(
        (listener: typeof onChange) => {
          onChange = listener;
          return { dispose: vi.fn() };
        }
      );
      await startTestClient(client);
      const consentWrites = () =>
        capturedStdinWrites
          .map((w) => JSON.parse(w.trimEnd()))
          .filter((r) => r.method === "platform.setTelemetryConsent");
      expect(consentWrites()).toEqual([]);

      withTelemetrySetting(false);
      onChange!({ affectsConfiguration: (k) => k === "nightgauge.telemetry.enabled" });
      await flushPromises();
      expect(consentWrites().map((r) => r.params)).toEqual([
        { enabled: false, streams: ["pipeline-run", "health", "recommendation", "trace"] },
      ]);

      // Turning a stream off is a consent change too (#1796).
      withTelemetrySetting(true, ["health"]);
      onChange!({ affectsConfiguration: (k) => k === "nightgauge.telemetry.streams" });
      await flushPromises();
      expect(consentWrites().map((r) => r.params)[1]).toEqual({
        enabled: true,
        streams: ["health"],
      });

      // A setting that is not the consent sends nothing.
      onChange!({ affectsConfiguration: (k) => k === "nightgauge.backend.timeoutSeconds" });
      await flushPromises();
      expect(consentWrites()).toHaveLength(2);
    });
  });

  // ── dispose() ─────────────────────────────────────────────────────────────

  describe("dispose()", () => {
    it("sets the disposed flag to true", async () => {
      await startTestClient(client);
      expect(client.isDisposedFlag()).toBe(false);

      client.dispose();
      expect(client.isDisposedFlag()).toBe(true);
    });

    it("prevents auto-restart after the process exits post-dispose", async () => {
      const { spawn } = await import("child_process");
      await startTestClient(client);

      client.dispose();

      // Explicitly fire the exit event so handleProcessExit() is invoked —
      // this is where the !this.disposed guard lives. Without emitting exit,
      // the guard is never exercised and the test passes vacuously.
      mockProc.emit("exit", 0);
      await flushPromises();

      const spawnCountAfterDispose = vi.mocked(spawn).mock.calls.length;

      // Advance well past all restart backoff timers — no restart should fire.
      vi.advanceTimersByTime(128_000);
      await flushPromises();

      expect(vi.mocked(spawn).mock.calls.length).toBe(spawnCountAfterDispose);
    });

    it('rejects all pending requests with "IPC client disposed"', async () => {
      await startTestClient(client);

      const p1 = client.call("test.alpha");
      const p2 = client.call("test.beta");

      client.dispose();
      await flushPromises();

      await expect(p1).rejects.toThrow("IPC client disposed");
      await expect(p2).rejects.toThrow("IPC client disposed");
    });

    it("mirrors a rejected call's endpoint into the last-transport-error snapshot (#749)", async () => {
      await startTestClient(client);

      const rejected = client.call("test.gamma");
      client.dispose();
      await expect(rejected).rejects.toThrow("IPC client disposed");

      const errors = IpcClientBase.getLastTransportErrors();
      const entry = errors.get("test.gamma");
      expect(entry).toBeDefined();
      expect(entry?.message).toContain("IPC client disposed");
      expect(entry?.timestamp).toBeTruthy();
    });
  });

  // ── Multiple independent instances ────────────────────────────────────────

  describe("multiple instances", () => {
    it("two instances spawn independent processes — state is not shared", async () => {
      const { spawn } = await import("child_process");
      const client2 = new TestableIpcClient();

      try {
        process.env.NIGHTGAUGE_GO_BINARY_PATH = "/fake/nightgauge";
        await client.start();
        await client2.start();

        // Each instance spawned its own child process.
        expect(vi.mocked(spawn)).toHaveBeenCalledTimes(2);
        expect(client.isConnected).toBe(true);
        expect(client2.isConnected).toBe(true);
      } finally {
        client2.dispose();
      }
    });

    it("disposing one instance does not affect the other", async () => {
      const client2 = new TestableIpcClient();

      try {
        process.env.NIGHTGAUGE_GO_BINARY_PATH = "/fake/nightgauge";
        await client.start();
        await client2.start();

        client.dispose();
        await flushPromises();

        expect(client.isConnected).toBe(false);
        expect(client2.isConnected).toBe(true);
      } finally {
        client2.dispose();
      }
    });

    it("each instance maintains its own request ID counter", async () => {
      const client2 = new TestableIpcClient();

      try {
        process.env.NIGHTGAUGE_GO_BINARY_PATH = "/fake/nightgauge";
        await client.start();
        await client2.start();

        // Both clients make their first call — each should send id=1.
        const p1 = client.call("test.first");
        const p2 = client2.call("test.first");

        await flushPromises();

        // Extract writes from each client's process stdin.
        // capturedStdinWrites tracks the LAST spawned process — check both.
        // Because both use the same mock, we parse what was captured.
        const allWrites = capturedStdinWrites;
        const ids = allWrites.map((w) => JSON.parse(w.trimEnd()).id);
        // Each instance starts its own ID counter at 1.
        expect(ids.filter((id) => id === 1)).toHaveLength(2);

        simulateResponse({ id: 1, result: "ok-1" });
        simulateResponse({ id: 1, result: "ok-2" });
        await flushPromises();

        await Promise.all([expect(p1).resolves.toBeDefined(), expect(p2).resolves.toBeDefined()]);
      } finally {
        client2.dispose();
      }
    });
  });

  // ─── Platform session token forwarding (#742) ──────────────────────────────
  //
  // The daemon is spawned with a license key in its environment, which
  // identifies an account. The hosted analytics and audit routes authorise a
  // *user*, so a signed-in user's JWT has to reach the Go process — at spawn,
  // and again on every rotation, because a credential frozen at spawn expires
  // with the first access token.

  describe("platform session token forwarding", () => {
    let tokenChangeListener: ((evt: TokenChangeEvent) => void) | null;
    let storedAccessToken: string | null;

    beforeEach(() => {
      tokenChangeListener = null;
      storedAccessToken = "jwt.signed.in";
      const fakeStorage = {
        store: vi.fn(async () => {}),
        retrieve: vi.fn(async (key: string) => (key === "accessToken" ? storedAccessToken : null)),
        delete: vi.fn(async () => {}),
        clear: vi.fn(async () => {}),
        onTokenChanged: (listener: (evt: TokenChangeEvent) => void) => {
          tokenChangeListener = listener;
          return { dispose: () => (tokenChangeListener = null) };
        },
        dispose: vi.fn(),
      };
      vi.spyOn(TokenStorage, "getInstance").mockReturnValue(fakeStorage as never);
    });

    afterEach(() => {
      vi.mocked(TokenStorage.getInstance).mockRestore();
    });

    /** Every platform.setSessionToken token written to the daemon, in order. */
    function pushedTokens(): string[] {
      return capturedStdinWrites
        .map((w) => JSON.parse(w.trimEnd()))
        .filter((r) => r.method === "platform.setSessionToken")
        .map((r) => r.params.token as string);
    }

    /**
     * Answer every outstanding setSessionToken request. The bridge keeps at most
     * one push in flight, so the next one is only issued once this one lands.
     */
    const answered = new Set<number>();
    async function settlePushes(): Promise<void> {
      await flushPromises();
      for (const write of [...capturedStdinWrites]) {
        const req = JSON.parse(write.trimEnd());
        if (req.method !== "platform.setSessionToken" || answered.has(req.id)) continue;
        answered.add(req.id);
        simulateResponse({ id: req.id, result: { ok: true } });
      }
      await flushPromises();
    }

    beforeEach(() => answered.clear());

    it("pushes the stored session token to the daemon on start", async () => {
      await startTestClient(client);
      await settlePushes();

      expect(pushedTokens()).toEqual(["jwt.signed.in"]);
    });

    it("pushes the rotated token when the refresh manager stores a new one", async () => {
      await startTestClient(client);
      await settlePushes();
      expect(pushedTokens()).toEqual(["jwt.signed.in"]);

      // TokenRefreshManager stores the rotated access token.
      storedAccessToken = "jwt.rotated";
      tokenChangeListener?.({ key: "accessToken", action: "stored" });
      await settlePushes();

      expect(pushedTokens()).toEqual(["jwt.signed.in", "jwt.rotated"]);
    });

    it("clears the daemon credential on sign-out", async () => {
      await startTestClient(client);
      await settlePushes();

      // TokenStorage.clear() fires a bulk 'cleared' event.
      storedAccessToken = null;
      tokenChangeListener?.({ key: "all", action: "cleared" });
      await settlePushes();

      expect(pushedTokens()).toEqual(["jwt.signed.in", ""]);
    });

    it("clears the daemon credential when the access token alone is deleted", async () => {
      await startTestClient(client);
      await settlePushes();

      storedAccessToken = null;
      tokenChangeListener?.({ key: "accessToken", action: "deleted" });
      await settlePushes();

      expect(pushedTokens()).toEqual(["jwt.signed.in", ""]);
    });

    it("ignores token changes that are not the access token", async () => {
      await startTestClient(client);
      await settlePushes();

      tokenChangeListener?.({ key: "userEmail", action: "stored" });
      tokenChangeListener?.({ key: "refreshToken", action: "stored" });
      await settlePushes();

      expect(pushedTokens()).toEqual(["jwt.signed.in"]);
    });

    it("pushes an empty token when no session exists, so a stale credential cannot linger", async () => {
      storedAccessToken = null;

      await startTestClient(client);
      await settlePushes();

      expect(pushedTokens()).toEqual([""]);
    });

    it("still forwards the license key at spawn — headless runs keep working", async () => {
      process.env.NIGHTGAUGE_LICENSE_KEY = "lic-123";
      const { spawn } = await import("child_process");

      await startTestClient(client);
      await settlePushes();

      const env = vi.mocked(spawn).mock.calls[0]?.[2]?.env as Record<string, string>;
      expect(env.NIGHTGAUGE_LICENSE_KEY).toBe("lic-123");
      expect(pushedTokens()).toEqual(["jwt.signed.in"]);
    });

    it("re-pushes after a restart — a new process has forgotten the credential", async () => {
      await startTestClient(client);
      await settlePushes();
      expect(pushedTokens()).toEqual(["jwt.signed.in"]);

      // Process dies; the auto-restart backoff fires and start() runs again.
      // capturedStdinWrites is reset by the new mock process, so anything seen
      // afterwards was written to the replacement daemon.
      mockProc.emit("exit", 1);
      await flushPromises();
      await vi.advanceTimersByTimeAsync(2000);
      await settlePushes();

      expect(pushedTokens()).toEqual(["jwt.signed.in"]);
    });

    it("does not create a bridge when TokenStorage is not initialised", async () => {
      vi.mocked(TokenStorage.getInstance).mockReturnValue(null);

      await startTestClient(client);
      await flushPromises();

      expect(pushedTokens()).toEqual([]);
    });
  });
});
