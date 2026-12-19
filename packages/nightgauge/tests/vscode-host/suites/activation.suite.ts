/**
 * Does the extension come up at all?
 *
 * Nothing in this repository asked that question before this tier existed.
 * `activate()` re-throws on two paths (`initializeServices` and
 * `registerAllCommands`), and every unit test mocks the `vscode` module out
 * from under them, so a startup failure was structurally unobservable.
 */

import * as assert from "node:assert/strict";
import * as fs from "node:fs";
import * as path from "node:path";
import * as vscode from "vscode";
import { suite, test } from "../harness.js";
import { notificationsSince, outputChannelErrorsSince, processFaults } from "../observe.js";
import { delay, waitFor, workspaceRoot } from "../fixture.js";
import { unexpectedFaults } from "../known-issues.js";

export const EXTENSION_ID = "nightgauge.nightgauge";

/**
 * Startup work `activate()` defers with `setTimeout` runs at 2s, 3s, 3.5s,
 * 4s and 5s. Waiting past the last of them is the difference between
 * "activate() returned" and "startup finished" — the deferred timers are
 * where the auto-resume prompt, two config migrations, the attention sweep
 * and the merged-branch cleanup live, and a rejection thrown from any of
 * them is exactly the class this tier exists to catch.
 */
const DEFERRED_STARTUP_SETTLE_MS = 6_500;

let activationStartedAt = 0;

export function extension(): vscode.Extension<unknown> {
  const found = vscode.extensions.getExtension(EXTENSION_ID);
  if (!found) {
    throw new Error(
      `Extension ${EXTENSION_ID} is not present in this window. ` +
        `--extensionDevelopmentPath must point at packages/nightgauge and ` +
        `dist/extension.cjs must be built.`
    );
  }
  return found;
}

suite("activation", () => {
  test("the extension is discovered by the host", () => {
    const ext = extension();
    assert.equal(ext.id, EXTENSION_ID);
  });

  test("the fixture workspace does not auto-activate the extension", () => {
    // `activationEvents` is workspaceContains:.nightgauge/config.yaml.
    // The empty fixture does not match, which is what lets the next case
    // observe activation from the outside instead of racing it.
    assert.equal(
      extension().isActive,
      false,
      "Extension was already active before the smoke tier activated it — the fixture " +
        "workspace must not contain .nightgauge/config.yaml, or " +
        "activation-time faults are unobservable."
    );
  });

  test("activate() resolves against the fixture workspace", async () => {
    activationStartedAt = Date.now();
    await extension().activate();
    assert.equal(extension().isActive, true, "activate() resolved but isActive is false");
  });

  test("deferred startup work settles without a new unhandled rejection", async () => {
    await delay(DEFERRED_STARTUP_SETTLE_MS);
    const unexpected = unexpectedFaults(processFaults());
    assert.deepEqual(
      unexpected.map((fault) => `${fault.kind}: ${fault.detail}`),
      [],
      "Unhandled rejection(s) escaped during extension startup that are not recorded in " +
        "tests/vscode-host/known-issues.ts. The right response is a fix, not a new entry."
    );
  });

  test("activation's skill re-sync stays off the real agent homes (#2935)", async () => {
    // launch.ts seeds the same Nightgauge install twice: under the fake HOME
    // (standing in for the developer's real ~/.codex, ~/.grok, ~/.config and
    // ~/.claude) and under the agent-home overrides. A fresh user-data dir has
    // no install stamp, so activation re-syncs whatever it resolves.
    const fakeHome = requiredEnv("NIGHTGAUGE_HOST_FAKE_HOME");
    const agentHomes = requiredEnv("NIGHTGAUGE_HOST_AGENT_HOMES");
    const sentinel = requiredEnv("NIGHTGAUGE_HOST_AGENT_SENTINEL");
    const skills = ["nightgauge-issue-pickup", "nightgauge-issue-create"];
    const overrideRoots: Record<string, string> = {
      Codex: path.join(agentHomes, "codex", "skills"),
      Grok: path.join(agentHomes, "grok", "skills"),
      OpenCode: path.join(agentHomes, "config", "opencode", "skills"),
    };
    const isResynced = (root: string): boolean =>
      skills.some((skill) => {
        const file = path.join(root, skill, "SKILL.md");
        return fs.existsSync(file) && fs.readFileSync(file, "utf8") !== sentinel;
      });

    // The re-syncs are async copies of hundreds of files with no relation to
    // the deferred-startup delay above, so wait for each agent's own
    // completion notification before reading either side. A failure
    // notification also settles an agent; the resynced assertion below then
    // fails with its text.
    const settled = (agent: string): boolean => {
      const notes = notificationsSince(activationStartedAt);
      if (notes.some((n) => new RegExp(`^Failed to \\w+ ${agent} skills`).test(n.message))) {
        return true;
      }
      return (
        notes.some((n) => n.message.startsWith(`Nightgauge updated its ${agent} skills`)) &&
        isResynced(overrideRoots[agent])
      );
    };
    await waitFor(
      () => Object.keys(overrideRoots).every(settled),
      20_000,
      "the Codex, Grok and OpenCode skill re-syncs to finish",
      () =>
        JSON.stringify(
          Object.entries(overrideRoots).map(([agent, root]) => {
            const notes = notificationsSince(activationStartedAt).map((n) => n.message);
            return {
              agent,
              notified: notes.some((m) => m.startsWith(`Nightgauge updated its ${agent} skills`)),
              failed: notes.filter((m) => new RegExp(`^Failed to \\w+ ${agent} skills`).test(m)),
              filesResynced: isResynced(root),
            };
          })
        )
    );

    const realRoots = [
      path.join(fakeHome, ".codex", "skills"),
      path.join(fakeHome, ".grok", "skills"),
      path.join(fakeHome, ".config", "opencode"),
      path.join(fakeHome, ".claude", "plugins"),
    ];
    const expected = new Set([
      ...[realRoots[0], realRoots[1], path.join(realRoots[2], "skills")].flatMap((root) =>
        skills.flatMap((skill) =>
          ["SKILL.md", ".nightgauge-installed"].map((file) => path.join(root, skill, file))
        )
      ),
      path.join(realRoots[3], "installed_plugins.json"),
    ]);
    const touched: string[] = [];
    for (const file of realRoots.flatMap(filesUnder)) {
      if (!expected.has(file)) {
        touched.push(`added: ${file}`);
      } else if (fs.readFileSync(file, "utf8") !== sentinel) {
        touched.push(`changed: ${file}`);
      }
    }
    for (const file of expected) {
      if (!fs.existsSync(file)) touched.push(`removed: ${file}`);
    }
    // A re-sync writes hundreds of files; the reporter drops an oversized
    // message entirely, so name the first few and count the rest.
    const shown = 10;
    assert.equal(
      touched.length,
      0,
      "Activation wrote to the agent homes under HOME instead of the CODEX_HOME / GROK_HOME / " +
        "XDG_CONFIG_HOME overrides: on a developer machine that is their real install.\n  " +
        touched.slice(0, shown).join("\n  ") +
        (touched.length > shown ? `\n  ...and ${touched.length - shown} more` : "")
    );

    // Not vacuous: the re-sync did run, against the overrides. Codex, Grok and
    // OpenCode re-sync without their CLI on PATH.
    const resynced = Object.values(overrideRoots).filter(isResynced);
    assert.equal(
      resynced.length,
      3,
      `Expected activation to re-sync the seeded installs under ${agentHomes}; only ` +
        `${JSON.stringify(resynced)} were. Without that, the check above proves nothing.` +
        ` Failure notifications: ${JSON.stringify(
          notificationsSince(activationStartedAt)
            .filter((n) => n.message.startsWith("Failed to "))
            .map((n) => n.message)
        )}`
    );
  });

  test("no output channel recorded an error during startup", () => {
    const errors = outputChannelErrorsSince(activationStartedAt);
    assert.deepEqual(
      errors.map((entry) => `${entry.channel}: ${entry.line}`),
      [],
      "Startup wrote ERROR-level line(s) to an output channel"
    );
  });

  test("the workspace root is a real, writable directory", () => {
    // Guards the fixture plumbing itself: several providers are only
    // constructed when a workspace root exists, so a folderless window would
    // quietly test a much smaller extension than the one users run.
    const root = workspaceRoot();
    assert.ok(root.length > 0);
  });
});

function requiredEnv(name: string): string {
  const value = process.env[name];
  if (!value) {
    throw new Error(`${name} is not set: run the tier through tests/vscode-host/launch.ts`);
  }
  return value;
}

/** Every regular file under `root`, recursively; none when it is absent. */
function filesUnder(root: string): string[] {
  if (!fs.existsSync(root)) return [];
  return fs
    .readdirSync(root, { recursive: true, withFileTypes: true })
    .filter((entry) => entry.isFile())
    .map((entry) => path.join(entry.parentPath, entry.name));
}
