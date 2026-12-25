import { execFileSync } from "child_process";
import * as fs from "fs";
import * as path from "path";
import { vi } from "vitest";

/**
 * Put a `git` in `dir` first on PATH that fails `git reset` and passes every
 * other command through. Undo it with `vi.unstubAllEnvs()`.
 */
export function failGitReset(dir: string): void {
  const realGit = execFileSync("/bin/sh", ["-c", "command -v git"], { encoding: "utf-8" }).trim();
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(
    path.join(dir, "git"),
    `#!/bin/sh\nif [ "$1" = reset ]; then exit 1; fi\nexec "${realGit}" "$@"\n`,
    { mode: 0o755 }
  );
  vi.stubEnv("PATH", `${dir}${path.delimiter}${process.env.PATH ?? ""}`);
}
