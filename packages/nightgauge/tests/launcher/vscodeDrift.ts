/**
 * Pin-drift check for the host smoke tier (#3912).
 *
 * `VSCODE_VERSION` in `./acquireVSCode.ts` is an exact pin (#3705) bumped by
 * hand. This module only *signals* when that pin falls behind VS Code's latest
 * stable release; it never moves the pin. It runs from the scheduled
 * `.github/workflows/vscode-pin-drift.yml` and by hand
 * (`npm run check:vscode-drift`), never on the PR gate.
 *
 * Exit codes: 0 when the pin is current (or ahead), 1 when it is behind, and 1
 * when the lookup or its response cannot be trusted — a failed lookup must
 * never read as "up to date". To bump, follow the procedure in
 * `docs/TESTING.md` (edit the constant, run `npm run test:host`, add a
 * CHANGELOG entry).
 */
import { realpathSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { VSCODE_VERSION } from "./acquireVSCode";

/** The update service's stable-release list: a JSON array of versions, newest first. */
export const STABLE_RELEASES_URL = "https://update.code.visualstudio.com/api/releases/stable";

/** How long the real lookup may take before it is reported as a failure. */
export const LOOKUP_TIMEOUT_MS = 30_000;

const VERSION_RE = /^(\d+)\.(\d+)\.(\d+)$/;

function parseVersion(version: string): [number, number, number] {
  const match = VERSION_RE.exec(version);
  if (!match) {
    throw new Error(`not a MAJOR.MINOR.PATCH version: ${JSON.stringify(version)}`);
  }
  return [Number(match[1]), Number(match[2]), Number(match[3])];
}

/** Numeric MAJOR.MINOR.PATCH comparison: negative when a < b, 0 when equal, positive when a > b. */
export function compareVersions(a: string, b: string): number {
  const pa = parseVersion(a);
  const pb = parseVersion(b);
  for (let i = 0; i < 3; i++) {
    if (pa[i] !== pb[i]) return pa[i] - pb[i];
  }
  return 0;
}

/** Extracts the newest stable version from the update service response, or throws. */
export function parseLatestStable(body: unknown): string {
  if (!Array.isArray(body)) {
    throw new Error(`expected a JSON array of versions, got ${typeof body}`);
  }
  if (body.length === 0) {
    throw new Error("expected a non-empty array of versions, got []");
  }
  const first: unknown = body[0];
  if (typeof first !== "string" || !VERSION_RE.test(first)) {
    throw new Error(`first entry is not a MAJOR.MINOR.PATCH version: ${JSON.stringify(first)}`);
  }
  return first;
}

/** Where the pin stands relative to the latest stable release. */
export type DriftStatus = "behind" | "current" | "ahead";

/** Classifies the pin against the latest stable version, with the operator-facing message. */
export function checkDrift(
  pinned: string,
  latest: string
): { status: DriftStatus; message: string } {
  const cmp = compareVersions(pinned, latest);
  if (cmp < 0) {
    return {
      status: "behind",
      message:
        `VS Code pin is behind: pinned ${pinned}, latest stable ${latest}. ` +
        "Bump VSCODE_VERSION in tests/launcher/acquireVSCode.ts per docs/TESTING.md.",
    };
  }
  if (cmp === 0) {
    return { status: "current", message: `VS Code pin ${pinned} is the latest stable release.` };
  }
  return {
    status: "ahead",
    message: `VS Code pin ${pinned} is ahead of the latest stable release ${latest}.`,
  };
}

export interface DriftDeps {
  /** Returns the parsed JSON body of STABLE_RELEASES_URL; rejects on any transport failure. */
  fetchLatest(): Promise<unknown>;
  log(message: string): void;
  error(message: string): void;
  /** Defaults to VSCODE_VERSION. */
  pinned?: string;
}

/** Runs the check and returns the process exit code. */
export async function runDriftCheck(deps: DriftDeps): Promise<number> {
  const pinned = deps.pinned ?? VSCODE_VERSION;
  let latest: string;
  try {
    latest = parseLatestStable(await deps.fetchLatest());
  } catch (err) {
    const cause = err instanceof Error ? err.message : String(err);
    deps.error(`drift check could not run: ${STABLE_RELEASES_URL}: ${cause} (pinned ${pinned})`);
    return 1;
  }
  const result = checkDrift(pinned, latest);
  if (result.status === "behind") {
    deps.error(result.message);
    return 1;
  }
  deps.log(result.message);
  return 0;
}

/** Fetches the stable-release list with `fetchImpl`; throws on a non-2xx status or a non-JSON body. */
export async function fetchStableReleases(fetchImpl: typeof fetch = fetch): Promise<unknown> {
  const res = await fetchImpl(STABLE_RELEASES_URL, {
    signal: AbortSignal.timeout(LOOKUP_TIMEOUT_MS),
  });
  if (!res.ok) {
    throw new Error(`HTTP ${res.status} ${res.statusText}`);
  }
  return res.json();
}

function isEntryPoint(): boolean {
  const argv1 = process.argv[1];
  if (!argv1) return false;
  try {
    return realpathSync(fileURLToPath(import.meta.url)) === realpathSync(argv1);
  } catch {
    return false;
  }
}

if (isEntryPoint()) {
  runDriftCheck({
    fetchLatest: () => fetchStableReleases(),
    log: (m) => console.log(m),
    error: (m) => console.error(m),
  })
    .then((code) => process.exit(code))
    .catch((err: unknown) => {
      console.error(
        `drift check could not run: ${err instanceof Error ? err.message : String(err)}`
      );
      process.exit(1);
    });
}
