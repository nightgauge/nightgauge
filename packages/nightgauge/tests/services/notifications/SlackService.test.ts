/**
 * SlackService — live-updating pipeline status via the Slack Web API (#1071).
 */

import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { resetMissingCredentialWarnings } from "../../../src/services/notifications/credentials";
import { makeLogger, makeState } from "./_helpers";

vi.mock("vscode", () => ({
  window: {
    createOutputChannel: vi.fn(() => ({
      appendLine: vi.fn(),
      show: vi.fn(),
      clear: vi.fn(),
      dispose: vi.fn(),
    })),
  },
  workspace: { getConfiguration: vi.fn(() => ({ get: vi.fn() })) },
}));

let storedSecret: string | undefined;
vi.mock("../../../src/services/SecretStorageService", () => ({
  SecretStorageService: {
    getInstance: () => ({ getSecret: async () => storedSecret }),
  },
  SECRET_KEYS: { slackBotToken: "slackBotToken" },
}));

const { SlackService, isSlackBotToken, toSlackMrkdwn, SLACK_API_BASE } =
  await import("../../../src/services/notifications/SlackService");

/** Fake bot token. Assembled from parts so no literal looks like a credential. */
const TOKEN_TAIL = "zzTESTTOKENzz";
const BOT_TOKEN = "xoxb-" + TOKEN_TAIL;
const CHANNEL = "C0123456789";

function slackConfigBridge(
  overrides: { enabled?: boolean; channel?: string; bot_token_env?: string } = {}
) {
  // No bot_token_env unless a test deliberately supplies one: the key is gone
  // (#1107) and the CI fallback is the fixed SLACK_BOT_TOKEN. The old default
  // here was injected by the harness and never by production code, so the
  // documented setup — export the var, configure nothing — went untested.
  const slack: Record<string, unknown> = {
    enabled: overrides.enabled ?? true,
    channel: "channel" in overrides ? overrides.channel : CHANNEL,
  };
  if ("bot_token_env" in overrides) slack.bot_token_env = overrides.bot_token_env;
  return { getEffectiveConfig: vi.fn(() => ({ config: { notifications: { slack } } })) };
}

function makeStateService(state: unknown) {
  return {
    getState: vi.fn(async () => state),
    onStageStart: vi.fn(() => ({ dispose: vi.fn() })),
    onStageError: vi.fn(() => ({ dispose: vi.fn() })),
    onStateChanged: vi.fn(() => ({ dispose: vi.fn() })),
  };
}

/** A Slack API responder: 200 with a JSON body, the way Slack actually replies. */
function slackOk(body: Record<string, unknown> = { ok: true, ts: "1700000000.000100" }) {
  return vi.fn(async () => ({ ok: true, status: 200, json: async () => body }));
}

function newService(
  fetchMock: ReturnType<typeof vi.fn>,
  logger: ReturnType<typeof makeLogger>,
  bridge = slackConfigBridge(),
  state: unknown = makeState(42)
) {
  vi.stubGlobal("fetch", fetchMock);
  return new SlackService(makeStateService(state) as never, bridge as never, logger as never);
}

/** The method name from a recorded fetch call's URL. */
function methodOf(call: unknown[]): string {
  return String(call[0]).replace(`${SLACK_API_BASE}/`, "");
}

function bodyOf(call: unknown[]): Record<string, unknown> {
  return JSON.parse((call[1] as { body: string }).body);
}

/** The Authorization header from a recorded fetch call. */
function authOf(call: unknown[]): string {
  return (call[1] as { headers: Record<string, string> }).headers.Authorization;
}

describe("isSlackBotToken", () => {
  it("accepts a bot token", () => {
    expect(isSlackBotToken(BOT_TOKEN)).toBe(true);
  });

  // These are the realistic paste-mistakes, and each would surface as an
  // opaque invalid_auth at the first pipeline run if not caught here.
  it("rejects a user token, an app-level token, and a webhook URL", () => {
    expect(isSlackBotToken("xoxp-" + TOKEN_TAIL)).toBe(false);
    expect(isSlackBotToken("xapp-" + TOKEN_TAIL)).toBe(false);
    expect(isSlackBotToken("https://hooks.slack.com/services/T0/B0/x")).toBe(false);
  });

  it("rejects junk", () => {
    expect(isSlackBotToken("")).toBe(false);
    expect(isSlackBotToken("xoxb-")).toBe(false);
  });
});

describe("toSlackMrkdwn", () => {
  // The shared renderer emits Discord/Mattermost Markdown. Slack accepts the
  // payload either way and returns ok:true, so an untranslated message is a
  // SILENT rendering defect — visible only by looking at the channel.
  it("converts Markdown links to Slack link syntax", () => {
    expect(toSlackMrkdwn("[the issue](https://example.test/42)")).toBe(
      "<https://example.test/42|the issue>"
    );
  });

  it("converts double-asterisk bold to Slack's single asterisk", () => {
    expect(toSlackMrkdwn("**Feature Dev**")).toBe("*Feature Dev*");
  });

  it("keeps two bold runs on one line separate", () => {
    expect(toSlackMrkdwn("**a** and **b**")).toBe("*a* and *b*");
  });

  it("unwraps a bold label inside a link", () => {
    expect(toSlackMrkdwn("[**Title**](https://u.test)")).toBe("<https://u.test|*Title*>");
  });

  it("converts strikethrough", () => {
    expect(toSlackMrkdwn("~~gone~~")).toBe("~gone~");
  });

  // A ** or a bracket inside a command or a stack trace is literal text.
  it("leaves inline code spans untouched", () => {
    expect(toSlackMrkdwn("run `npm **x**` now")).toBe("run `npm **x**` now");
  });

  it("leaves fenced blocks untouched", () => {
    const fenced = "```\nkeep **this** [as](is)\n```";
    expect(toSlackMrkdwn(fenced)).toBe(fenced);
  });

  it("passes through text with no markup", () => {
    expect(toSlackMrkdwn("plain text")).toBe("plain text");
  });
});

describe("SlackService — delivery", () => {
  let logger: ReturnType<typeof makeLogger>;

  beforeEach(() => {
    resetMissingCredentialWarnings();
    storedSecret = BOT_TOKEN;
    logger = makeLogger();
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    delete process.env.SLACK_BOT_TOKEN;
  });

  // #2914: a run that defers at issue-pickup must post nothing.
  it("makes no request when a pickup-only run finalizes deferred", async () => {
    const fetchMock = slackOk();
    const svc = newService(fetchMock, logger, undefined, makeState(42, "deferred"));
    svc.onPipelineStart({ issueNumber: 42, stage: "issue-pickup" });
    svc.onPipelineUpdate({ issueNumber: 42, state: makeState(42, "deferred") });
    svc.onPipelineFinal({ issueNumber: 42, state: makeState(42, "deferred") });
    await new Promise((r) => setTimeout(r, 50));
    expect(fetchMock).not.toHaveBeenCalled();
    svc.dispose();
  });

  it("still posts once when pickup itself fails", async () => {
    const fetchMock = slackOk();
    const svc = newService(fetchMock, logger, undefined, makeState(42, "failed"));
    svc.onPipelineStart({ issueNumber: 42, stage: "issue-pickup" });
    svc.onPipelineFinal({ issueNumber: 42, state: makeState(42, "failed") });
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled());
    await new Promise((r) => setTimeout(r, 20));
    const posts = fetchMock.mock.calls.filter((c: unknown[]) => methodOf(c) === "chat.postMessage");
    expect(posts).toHaveLength(1);
    svc.dispose();
  });

  it("posts via chat.postMessage with the bot token when a run starts", async () => {
    const fetchMock = slackOk();
    const svc = newService(fetchMock, logger);
    svc.onPipelineStart({ issueNumber: 42, stage: "issue-pickup" });
    svc.onPipelineStart({ issueNumber: 42, stage: "feature-planning" });
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled());

    const call = fetchMock.mock.calls[0];
    expect(methodOf(call)).toBe("chat.postMessage");
    expect(authOf(call)).toBe(`Bearer ${BOT_TOKEN}`);
    const body = bodyOf(call);
    expect(body.channel).toBe(CHANNEL);
    expect((body.attachments as Array<{ title: string }>)[0].title).toContain("#42");

    // The posted attachment must carry Slack mrkdwn, not the renderer's
    // Markdown, and must declare mrkdwn_in or Slack renders it as plain text.
    const att = (body.attachments as Array<{ text: string; mrkdwn_in: string[] }>)[0];
    expect(att.mrkdwn_in).toEqual(["text", "fields"]);
    expect(att.text).not.toMatch(/\*\*/);
    expect(att.text).not.toMatch(/\]\(/);
    svc.dispose();
  });

  // The client headers are for the platform API only (#4330).
  it("sends no client version or kind to Slack", async () => {
    const fetchMock = slackOk();
    const svc = newService(fetchMock, logger);
    svc.onPipelineStart({ issueNumber: 42, stage: "feature-planning" });
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled());

    const call: unknown[] = fetchMock.mock.calls[0];
    expect(methodOf(call)).toBe("chat.postMessage");
    const sent = new Headers((call[1] as { headers: Record<string, string> }).headers);
    expect(sent.has("Authorization")).toBe(true);
    expect(sent.has("X-Nightgauge-Client-Version")).toBe(false);
    expect(sent.has("X-Nightgauge-Client-Kind")).toBe(false);
    svc.dispose();
  });

  // The whole reason for a bot token: the terminal summary must EDIT the
  // original message, not append a second one.
  it("reports the successful post, so silence never means success (#1126)", async () => {
    // Discord logged "pipeline embed created"; Slack logged nothing on
    // success. A working notifier and one that never started produced
    // identical logs, so the only way to confirm a run had posted was to open
    // the channel. Every inert reason already reports itself (#1106) — the
    // working case has to as well, or the absence of a warning proves nothing.
    const fetchMock = slackOk();
    const svc = newService(fetchMock, logger);
    svc.onPipelineStart({ issueNumber: 42, stage: "issue-pickup" });
    svc.onPipelineStart({ issueNumber: 42, stage: "feature-planning" });
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled());

    const posted = logger.info.mock.calls.find((c: unknown[]) =>
      String(c[0]).includes("pipeline message posted")
    );
    expect(posted, "a successful post must be logged").toBeDefined();
    expect(posted?.[1]).toMatchObject({ issueNumber: 42, channel: CHANNEL });

    svc.dispose();
  });

  it("edits the original message in place at terminal state", async () => {
    const fetchMock = slackOk();
    const svc = newService(fetchMock, logger);
    svc.onPipelineStart({ issueNumber: 42, stage: "issue-pickup" });
    svc.onPipelineStart({ issueNumber: 42, stage: "feature-planning" });
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));

    svc.onPipelineUpdate({ issueNumber: 42, state: makeState(42, "productive") });
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));

    const second = fetchMock.mock.calls[1];
    expect(methodOf(second)).toBe("chat.update");
    const body = bodyOf(second);
    expect(body.ts).toBe("1700000000.000100");
    expect(body.channel).toBe(CHANNEL);
    svc.dispose();
  });

  // Slack reports failures in a 200 body. Trusting res.ok would call this a
  // success and then try to edit a message that was never posted.
  it("treats {ok:false} in a 200 body as a failure", async () => {
    const fetchMock = slackOk({ ok: false, error: "channel_not_found" });
    const svc = newService(fetchMock, logger);
    svc.onPipelineStart({ issueNumber: 42, stage: "issue-pickup" });
    svc.onPipelineStart({ issueNumber: 42, stage: "feature-planning" });
    await vi.waitFor(() => expect(logger.warn).toHaveBeenCalled());

    const warned = JSON.stringify(logger.warn.mock.calls);
    expect(warned).toContain("channel_not_found");

    // The run must not be retained: a later terminal event has nothing to edit.
    svc.onPipelineUpdate({ issueNumber: 42, state: makeState(42, "productive") });
    await new Promise((r) => setTimeout(r, 20));
    expect(fetchMock).toHaveBeenCalledTimes(1);
    svc.dispose();
  });

  // A permanent error should carry the action that fixes it, not just a code.
  it("logs an actionable hint for a permanent Slack error", async () => {
    const fetchMock = slackOk({ ok: false, error: "missing_scope" });
    const svc = newService(fetchMock, logger);
    svc.onPipelineStart({ issueNumber: 42, stage: "issue-pickup" });
    svc.onPipelineStart({ issueNumber: 42, stage: "feature-planning" });
    await vi.waitFor(() => expect(logger.warn).toHaveBeenCalled());

    const warned = JSON.stringify(logger.warn.mock.calls);
    expect(warned).toContain("chat:write");
    svc.dispose();
  });

  // No ts means nothing to edit; appending per stage would flood the channel.
  it("degrades to post-only when chat.postMessage returns no ts", async () => {
    const fetchMock = slackOk({ ok: true });
    const svc = newService(fetchMock, logger);
    svc.onPipelineStart({ issueNumber: 42, stage: "issue-pickup" });
    svc.onPipelineStart({ issueNumber: 42, stage: "feature-planning" });
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));

    // An intermediate update must not post in post-only mode.
    svc.onPipelineUpdate({ issueNumber: 42, state: makeState(42) });
    await new Promise((r) => setTimeout(r, 50));
    expect(fetchMock).toHaveBeenCalledTimes(1);

    // The terminal state posts once, as a fresh message.
    svc.onPipelineUpdate({ issueNumber: 42, state: makeState(42, "productive") });
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    expect(methodOf(fetchMock.mock.calls[1])).toBe("chat.postMessage");
    svc.dispose();
  });

  it("does not post when disabled, when no token is configured, or with no channel", async () => {
    for (const [label, bridge, secret] of [
      ["disabled", slackConfigBridge({ enabled: false }), BOT_TOKEN],
      ["no channel", slackConfigBridge({ channel: undefined }), BOT_TOKEN],
      ["no token", slackConfigBridge(), undefined],
    ] as const) {
      storedSecret = secret;
      const fetchMock = slackOk();
      const svc = newService(fetchMock, logger, bridge);
      svc.onPipelineStart({ issueNumber: 42, stage: "issue-pickup" });
      svc.onPipelineStart({ issueNumber: 42, stage: "feature-planning" });
      await new Promise((r) => setTimeout(r, 20));
      expect(fetchMock, label).not.toHaveBeenCalled();
      svc.dispose();
      vi.unstubAllGlobals();
    }
  });

  it("resolves SLACK_BOT_TOKEN with no notifications config beyond enabled+channel (#1107)", async () => {
    // The documented headless setup: export the variable, configure nothing.
    // Before #1107 the code guarded on `if (config.bot_token_env)` with no
    // default, so this resolved nothing — silently.
    storedSecret = undefined;
    process.env.SLACK_BOT_TOKEN = BOT_TOKEN;
    const fetchMock = slackOk();
    const svc = newService(fetchMock, logger, slackConfigBridge());
    svc.onPipelineStart({ issueNumber: 42, stage: "issue-pickup" });
    svc.onPipelineStart({ issueNumber: 42, stage: "feature-planning" });
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled());
    expect(authOf(fetchMock.mock.calls[0])).toBe(`Bearer ${BOT_TOKEN}`);
    svc.dispose();
  });

  it("refuses a token pasted into bot_token_env and says to rotate it (#1106)", async () => {
    // The observed failure: a live token in the env-var-NAME field made the
    // lookup process.env["xoxb-…"] -> undefined, and nothing was ever logged.
    storedSecret = undefined;
    delete process.env.SLACK_BOT_TOKEN;
    const fetchMock = slackOk();
    const svc = newService(
      fetchMock,
      logger,
      slackConfigBridge({ bot_token_env: "xoxb-" + TOKEN_TAIL })
    );
    svc.onPipelineStart({ issueNumber: 42, stage: "issue-pickup" });
    svc.onPipelineStart({ issueNumber: 42, stage: "feature-planning" });
    await new Promise((r) => setTimeout(r, 20));

    expect(fetchMock).not.toHaveBeenCalled();
    const warned = logger.warn.mock.calls.map((c: unknown[]) => String(c[0])).join("\n");
    expect(warned).toContain("Rotate");
    expect(warned).not.toContain(TOKEN_TAIL);
    svc.dispose();
  });

  it("explains every inert reason instead of failing silently (#1106)", async () => {
    // Silence was the whole defect: Slack logged "subscribed to worktree slot"
    // and then said nothing at all for a 13-minute run.
    for (const [label, bridge, secret] of [
      ["no channel", slackConfigBridge({ channel: undefined }), BOT_TOKEN],
      ["no token", slackConfigBridge(), undefined],
    ] as const) {
      storedSecret = secret;
      delete process.env.SLACK_BOT_TOKEN;
      logger.warn.mockClear();
      const fetchMock = slackOk();
      const svc = newService(fetchMock, logger, bridge);
      svc.onPipelineStart({ issueNumber: 42, stage: "issue-pickup" });
      svc.onPipelineStart({ issueNumber: 42, stage: "feature-planning" });
      await new Promise((r) => setTimeout(r, 20));

      expect(fetchMock, label).not.toHaveBeenCalled();
      expect(logger.warn, `${label} must be explained, not silent`).toHaveBeenCalled();
      svc.dispose();
      vi.unstubAllGlobals();
    }
  });

  it("falls back to the fixed env var when SecretStorage has nothing", async () => {
    storedSecret = undefined;
    process.env.SLACK_BOT_TOKEN = BOT_TOKEN;
    const fetchMock = slackOk();
    const svc = newService(fetchMock, logger);
    svc.onPipelineStart({ issueNumber: 42, stage: "issue-pickup" });
    svc.onPipelineStart({ issueNumber: 42, stage: "feature-planning" });
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled());
    expect(authOf(fetchMock.mock.calls[0])).toBe(`Bearer ${BOT_TOKEN}`);
    svc.dispose();
  });

  it("refuses a credential that is not a bot token", async () => {
    storedSecret = "https://hooks.slack.com/services/T0/B0/x";
    const fetchMock = slackOk();
    const svc = newService(fetchMock, logger);
    svc.onPipelineStart({ issueNumber: 42, stage: "issue-pickup" });
    svc.onPipelineStart({ issueNumber: 42, stage: "feature-planning" });
    await new Promise((r) => setTimeout(r, 20));
    expect(fetchMock).not.toHaveBeenCalled();
    expect(logger.warn).toHaveBeenCalled();
    svc.dispose();
  });

  it("a transport failure is logged and never thrown into the pipeline", async () => {
    const fetchMock = vi.fn(async () => {
      throw new Error("ECONNREFUSED");
    });
    const svc = newService(fetchMock, logger);
    await expect(
      (async () => {
        svc.onPipelineStart({ issueNumber: 42, stage: "issue-pickup" });
        svc.onPipelineStart({ issueNumber: 42, stage: "feature-planning" });
        await new Promise((r) => setTimeout(r, 1500));
      })()
    ).resolves.toBeUndefined();
    expect(logger.warn).toHaveBeenCalled();
    svc.dispose();
  }, 10000);

  // The bot token IS the credential — no log line may carry it.
  it("never logs the bot token", async () => {
    const fetchMock = vi.fn(async () => {
      throw new Error(`request failed with Bearer ${BOT_TOKEN}`);
    });
    const svc = newService(fetchMock, logger);
    svc.onPipelineStart({ issueNumber: 42, stage: "issue-pickup" });
    svc.onPipelineStart({ issueNumber: 42, stage: "feature-planning" });
    await new Promise((r) => setTimeout(r, 1500));

    const logged = JSON.stringify([
      ...logger.warn.mock.calls,
      ...logger.info.mock.calls,
      ...logger.error.mock.calls,
    ]);
    expect(logged).not.toContain(TOKEN_TAIL);
    svc.dispose();
  }, 10000);
});

// Two repositories' issues with the same number run concurrently in two slots.
// Per-run state keyed by issue number alone made the second subscribe tear down
// the first and both runs share one message (#2408).
describe("SlackService — same issue number in two repositories (#2408)", () => {
  let logger: ReturnType<typeof makeLogger>;

  beforeEach(() => {
    resetMissingCredentialWarnings();
    storedSecret = BOT_TOKEN;
    logger = makeLogger();
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    delete process.env.SLACK_BOT_TOKEN;
  });

  /** A slot state service that records handlers and per-subscription disposers. */
  function slotService(state: unknown) {
    const disposers: Array<ReturnType<typeof vi.fn>> = [];
    const stageStart: Array<(e: { stage: string; issueNumber: number }) => void> = [];
    const sub = () => {
      const d = vi.fn();
      disposers.push(d);
      return { dispose: d };
    };
    return {
      disposers,
      stageStart,
      svc: {
        getState: vi.fn(async () => state),
        onStageStart: vi.fn((h: (e: { stage: string; issueNumber: number }) => void) => {
          stageStart.push(h);
          return sub();
        }),
        onStageError: vi.fn(() => sub()),
        onStateChanged: vi.fn(() => sub()),
        onRunFinalized: vi.fn(() => sub()),
      },
    };
  }

  it("keeps separate subscriptions and separate messages per repository", async () => {
    let n = 0;
    const fetchMock = vi.fn(async () => ({
      ok: true,
      status: 200,
      json: async () => ({ ok: true, ts: `1700000000.00010${n++}` }),
    }));
    const svc = newService(fetchMock, logger);
    const a = slotService(makeState(21));
    const b = slotService(makeState(21));

    svc.subscribeToSlot(21, a.svc as never, "example-org/platform");
    svc.subscribeToSlot(21, b.svc as never, "example-org/app");

    // Subscribing the second slot did not dispose the first slot's handlers.
    expect(a.disposers).toHaveLength(4);
    for (const d of a.disposers) expect(d).not.toHaveBeenCalled();

    a.stageStart[0]({ stage: "issue-pickup", issueNumber: 21 });
    a.stageStart[0]({ stage: "feature-planning", issueNumber: 21 });
    b.stageStart[0]({ stage: "issue-pickup", issueNumber: 21 });
    b.stageStart[0]({ stage: "feature-planning", issueNumber: 21 });
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    expect(fetchMock.mock.calls.map(methodOf)).toEqual(["chat.postMessage", "chat.postMessage"]);

    // Unsubscribing one slot leaves the other's subscriptions alive.
    svc.unsubscribeFromSlot(21, "example-org/platform");
    for (const d of a.disposers) expect(d).toHaveBeenCalledTimes(1);
    for (const d of b.disposers) expect(d).not.toHaveBeenCalled();
    svc.dispose();
  });

  it("still works in the single-repository case (no repo, key #N)", async () => {
    const fetchMock = slackOk();
    const svc = newService(fetchMock, logger);
    const a = slotService(makeState(21));

    svc.subscribeToSlot(21, a.svc as never);
    a.stageStart[0]({ stage: "issue-pickup", issueNumber: 21 });
    a.stageStart[0]({ stage: "feature-planning", issueNumber: 21 });
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));

    svc.unsubscribeFromSlot(21);
    for (const d of a.disposers) expect(d).toHaveBeenCalledTimes(1);
    svc.dispose();
  });
});
