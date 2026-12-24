import { access, readdir } from "node:fs/promises";
import path from "node:path";
import type { RuleEvaluator } from "../types.js";

const PATH_PATTERN = String.raw`[A-Za-z0-9_./-]+\.(?:md|ts|tsx|js|jsx|json|sh|ya?ml|toml|go|py|rs)`;

/** One file path in a matched pair of backticks (group 1) or bare (group 2). */
const FILE_PATH_PATTERN = "(?:`(" + PATH_PATTERN + ")`|(" + PATH_PATTERN + "))";

/**
 * The only two whole-criterion forms the rule accepts (#4265):
 * "[[new] file] P exists/[is] present/[is] created/[is] added" and
 * "[add/create] [a/the] new file P". The list is closed. Mirrors
 * acFileStatementREs in internal/preflight/ac_reconcile.go.
 */
const FILE_STATEMENT_RES = [
  new RegExp(
    String.raw`^(?:(?:new[ \t]+)?file[ \t]+)?` +
      FILE_PATH_PATTERN +
      String.raw`[ \t]+(?:exists|(?:is[ \t]+)?(?:present|created|added))\.?$`,
    "i"
  ),
  new RegExp(
    String.raw`^(?:(?:adds?|creates?)[ \t]+)?(?:(?:a|the)[ \t]+)?new[ \t]+file[ \t]+` +
      FILE_PATH_PATTERN +
      String.raw`\.?$`,
    "i"
  ),
];

const EXCLUDED_DIRS = new Set([
  "node_modules",
  "dist",
  "build",
  "out",
  ".git",
  "coverage",
  ".nightgauge",
  ".next",
  ".turbo",
]);

/**
 * The path of a criterion that is, as a whole, a plain statement that one file
 * exists or is created (see FILE_STATEMENT_RES); null for any other wording.
 */
function fileExistsPath(text: string): string | null {
  for (const re of FILE_STATEMENT_RES) {
    const m = re.exec(text);
    if (m) return m[1] ?? m[2];
  }
  return null;
}

/** Regular files named `base` under workdir, skipping EXCLUDED_DIRS, up to limit. */
async function findFilesByBasename(
  workdir: string,
  base: string,
  limit: number
): Promise<string[]> {
  const found: string[] = [];
  async function walk(dir: string): Promise<void> {
    let entries;
    try {
      entries = await readdir(dir, { withFileTypes: true });
    } catch {
      return;
    }
    for (const entry of entries) {
      if (found.length >= limit) return;
      if (entry.isDirectory()) {
        if (EXCLUDED_DIRS.has(entry.name)) continue;
        await walk(path.join(dir, entry.name));
      } else if (entry.isFile() && entry.name === base) {
        found.push(path.relative(workdir, path.join(dir, entry.name)).split(path.sep).join("/"));
      }
    }
  }
  await walk(workdir);
  return found;
}

/**
 * Checks a file when the whole criterion is a plain existence or creation
 * statement (see fileExistsPath); every other wording that names a path is left
 * to the model's diff check (#4265). Only an exact path with a directory
 * component that is absent is unsatisfied; a bare basename is resolved by
 * searching the tree, and none or several matches leave the criterion
 * undetectable for the model's diff check (#3269).
 */
const fileExistsRule: RuleEvaluator = {
  name: "file-exists",

  applies(text: string) {
    const p = fileExistsPath(text);
    return p ? { path: p } : null;
  },

  async evaluate(ctx) {
    const target = ctx.extracted.path;
    if (target.includes("/")) {
      try {
        await access(path.resolve(ctx.workdir, target));
        return {
          classification: "satisfied",
          reason: `File present: ${target}`,
          evidence: [target],
        };
      } catch {
        return {
          classification: "unsatisfied",
          reason: `File not found: ${target}`,
          evidence: [],
        };
      }
    }
    const found = await findFilesByBasename(ctx.workdir, target, 2);
    if (found.length === 1) {
      return {
        classification: "satisfied",
        reason: `File present: ${found[0]}`,
        evidence: found,
      };
    }
    return {
      classification: "undetectable",
      reason:
        found.length === 0
          ? `No file named ${target} in the working tree`
          : `Several files named ${target} in the working tree`,
      evidence: [],
    };
  },
};

export default fileExistsRule;
