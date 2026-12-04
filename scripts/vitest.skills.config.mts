/**
 * Vitest config for the skill specs under `skills/<skill>/tests/` and
 * `skills/<skill>/__tests__/` (#3866).
 *
 * No workspace's include reaches `skills/`, so the root `test` script runs
 * these specs through this config after the workspace suites (#3590).
 * It lives under `scripts/` so it is not copied into the shipped skill tree,
 * and exports a plain object: vitest is installed per workspace, not at the
 * root, so `vitest/config` does not resolve from here.
 */
import { fileURLToPath } from "node:url";

export default {
  root: fileURLToPath(new URL("..", import.meta.url)),
  test: {
    include: ["skills/*/tests/**/*.test.ts", "skills/*/__tests__/**/*.test.ts"],
    exclude: ["**/node_modules/**", "**/dist/**"],
    environment: "node",
    globals: false,
  },
};
