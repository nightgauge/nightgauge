/**
 * One-shot delivery of a keychain-stored provider key to an IPC-dispatched
 * stage (#3856).
 *
 * The Go scheduler grants the key per stage and writes it to a 0600 file whose
 * path, never the key, travels in `pipeline.runStage`. This module reads that
 * file, deletes it at once, and returns the variables to put in the stage's
 * spawn env — only for an adapter that authenticates with them (claude,
 * claude-sdk; ADR-006's claude-only rule) and only for names the grant can
 * carry, so the file cannot become a general env injector. It never logs or
 * throws a value.
 */
import * as fs from "fs";
import * as os from "os";
import * as path from "path";

/** Adapters a stored Anthropic key may reach. */
const PROVIDER_ENV_ADAPTERS: ReadonlySet<string> = new Set(["claude", "claude-sdk"]);

/** Names a provider-key grant may carry. */
const PROVIDER_ENV_NAMES: ReadonlySet<string> = new Set(["ANTHROPIC_API_KEY"]);

/** The file name Go's writeProviderEnvFile creates (os.CreateTemp pattern). */
const PROVIDER_ENV_FILE_NAME = /^nightgauge-provider-env-\d+\.json$/;

/**
 * Whether `filePath` is a file Go's writer could have made: directly in the
 * temp directory, under its name pattern. Anything else is refused untouched,
 * so a malformed payload can never make the extension read or delete an
 * arbitrary file.
 */
function isProviderEnvFilePath(filePath: string): boolean {
  if (!path.isAbsolute(filePath)) return false;
  const dir = path.dirname(filePath);
  let tmp: string;
  try {
    tmp = fs.realpathSync(os.tmpdir());
  } catch {
    tmp = os.tmpdir();
  }
  let realDir: string;
  try {
    realDir = fs.realpathSync(dir);
  } catch {
    return false;
  }
  return realDir === tmp && PROVIDER_ENV_FILE_NAME.test(path.basename(filePath));
}

/**
 * A stage's provider-key delivery: the file Go wrote, and whether its
 * variables were applied to the spawn env. The spawner sets `applied`; the
 * stage result reports it back as `providerEnvApplied`.
 */
export interface ProviderEnvDelivery {
  file: string;
  applied: boolean;
}

/**
 * Read and delete the provider env file at `filePath`, and return the
 * variables to apply for `adapter`. Returns `{}` when the adapter may not
 * receive the key, the file is missing or malformed, or it names a variable a
 * grant cannot carry. A path that is not one Go's writer makes is refused
 * untouched; otherwise the file is deleted in every case.
 */
export function consumeProviderEnvFile(filePath: string, adapter: string): Record<string, string> {
  if (!isProviderEnvFilePath(filePath)) return {};
  let raw: string;
  try {
    raw = fs.readFileSync(filePath, "utf8");
  } catch {
    return {};
  } finally {
    try {
      fs.unlinkSync(filePath);
    } catch {
      // Already gone; Go removes it when the stage returns as well.
    }
  }
  if (!PROVIDER_ENV_ADAPTERS.has(adapter)) return {};
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return {};
  }
  if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) return {};
  const out: Record<string, string> = {};
  for (const [name, value] of Object.entries(parsed as Record<string, unknown>)) {
    if (!PROVIDER_ENV_NAMES.has(name) || typeof value !== "string" || value === "") return {};
    out[name] = value;
  }
  return out;
}
