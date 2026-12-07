/**
 * Locates the nightgauge binary for SDK code that shells out to a verb.
 */

import { isAbsolute } from "node:path";

/** Thrown when NIGHTGAUGE_BIN is set to something that cannot be the binary. */
export class NightgaugeBinaryError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "NightgaugeBinaryError";
  }
}

/**
 * The nightgauge binary: NIGHTGAUGE_BIN (the extension exports it), which
 * must be an absolute path, else `nightgauge` looked up on the environment's
 * PATH.
 */
export function resolveNightgaugeBinary(env: NodeJS.ProcessEnv): string {
  const bin = env.NIGHTGAUGE_BIN;
  if (bin === undefined || bin === "") return "nightgauge";
  if (!isAbsolute(bin)) {
    throw new NightgaugeBinaryError(
      `NIGHTGAUGE_BIN ${JSON.stringify(bin)} is not an absolute path; set it to the nightgauge ` +
        "binary's absolute path, or unset it to use the nightgauge on PATH"
    );
  }
  return bin;
}
