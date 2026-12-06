import { describe, it, expect, vi } from "vitest";
import {
  closeSync,
  fstatSync,
  mkdtempSync,
  openSync,
  readFileSync,
  readdirSync,
  rmSync,
  statSync,
  utimesSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import {
  detectDuplicateCommandIds,
  detectDuplicateViewIds,
  collectAllWhenClauses,
  extractSetContextKeysFromContent,
  extractWhenClauseTokens,
  detectOrphanedWhenClauses,
  isDirectInvocation,
  writeIfChanged,
  writeFileAtomic,
} from "../../scripts/generate-package-contributions.js";
import type { ManifestContributes } from "../../src/manifest/types.js";

// Regression guard (CI flake misdiagnosed as runner contention): importing this
// module must NEVER execute main() — the unguarded top-level call rewrote the
// real package.json on import, truncating it just as parallel vitest workers
// read it ("File is empty" JSON crash in OutputWindow.completionBadge.test.ts).
// The mere fact this test file imports the module above and the suite collects
// without corrupting package.json proves main() did not fire; these tests pin
// the guard decision so the bare `main()` can't silently return.
describe("isDirectInvocation — main() runs only when invoked directly (not on import)", () => {
  const self = fileURLToPath(import.meta.url); // a real, resolvable file

  it("returns false when there is no entry argument", () => {
    expect(isDirectInvocation(undefined, self)).toBe(false);
  });

  it("returns true when the entry path resolves to this module", () => {
    expect(isDirectInvocation(self, self)).toBe(true);
  });

  it("returns false when the entry path is a different module", () => {
    const other = fileURLToPath(new URL("../../package.json", import.meta.url));
    expect(isDirectInvocation(other, self)).toBe(false);
  });

  it("returns false (fail-safe to NOT writing) when a path cannot be resolved", () => {
    expect(isDirectInvocation("/nonexistent/entry.ts", self)).toBe(false);
  });
});

function makeMinimalManifest(overrides: Partial<ManifestContributes> = {}): ManifestContributes {
  return {
    viewsContainers: { activitybar: [] },
    views: {},
    viewsWelcome: [],
    commands: [],
    menus: {},
    keybindings: [],
    ...overrides,
  };
}

describe("detectDuplicateCommandIds", () => {
  it("returns empty array when all IDs are unique", () => {
    const commands = [
      { command: "ext.foo", title: "Foo" },
      { command: "ext.bar", title: "Bar" },
      { command: "ext.baz", title: "Baz" },
    ];
    expect(detectDuplicateCommandIds(commands)).toEqual([]);
  });

  it("detects duplicate command IDs", () => {
    const commands = [
      { command: "ext.foo", title: "Foo" },
      { command: "ext.bar", title: "Bar" },
      { command: "ext.foo", title: "Foo Again" },
    ];
    expect(detectDuplicateCommandIds(commands)).toEqual(["ext.foo"]);
  });

  it("reports each duplicate only once even with 3+ occurrences", () => {
    const commands = [
      { command: "ext.dup", title: "A" },
      { command: "ext.dup", title: "B" },
      { command: "ext.dup", title: "C" },
    ];
    expect(detectDuplicateCommandIds(commands)).toEqual(["ext.dup"]);
  });

  it("handles empty commands array", () => {
    expect(detectDuplicateCommandIds([])).toEqual([]);
  });
});

describe("detectDuplicateViewIds", () => {
  it("returns empty array when all view IDs are unique", () => {
    const views = {
      container: [
        { id: "view.a", name: "A" },
        { id: "view.b", name: "B" },
      ],
    };
    expect(detectDuplicateViewIds(views)).toEqual([]);
  });

  it("detects duplicates within the same container", () => {
    const views = {
      container: [
        { id: "view.a", name: "A" },
        { id: "view.a", name: "A dup" },
      ],
    };
    expect(detectDuplicateViewIds(views)).toEqual(["view.a"]);
  });

  it("detects duplicates across containers", () => {
    const views = {
      container1: [{ id: "view.shared", name: "A" }],
      container2: [{ id: "view.shared", name: "B" }],
    };
    expect(detectDuplicateViewIds(views)).toEqual(["view.shared"]);
  });

  it("handles empty views", () => {
    expect(detectDuplicateViewIds({})).toEqual([]);
  });
});

describe("collectAllWhenClauses", () => {
  it("collects when clauses from views, viewsWelcome, menus, and keybindings", () => {
    const manifest = makeMinimalManifest({
      views: {
        panel: [{ id: "v1", name: "V1", when: "ctx.viewWhen" }],
      },
      viewsWelcome: [{ view: "v1", contents: "Welcome", when: "ctx.welcomeWhen" }],
      menus: {
        "view/title": [{ command: "cmd.a", when: "ctx.menuWhen" }],
      },
      keybindings: [{ command: "cmd.b", key: "ctrl+k", when: "ctx.kbWhen" }],
    });

    const clauses = collectAllWhenClauses(manifest);
    expect(clauses).toEqual(["ctx.viewWhen", "ctx.welcomeWhen", "ctx.menuWhen", "ctx.kbWhen"]);
  });

  it("skips entries without when clauses", () => {
    const manifest = makeMinimalManifest({
      views: {
        panel: [{ id: "v1", name: "V1" }],
      },
      commands: [{ command: "cmd.a", title: "A" }],
    });
    expect(collectAllWhenClauses(manifest)).toEqual([]);
  });
});

describe("extractSetContextKeysFromContent", () => {
  it("extracts keys from single-quote setContext calls", () => {
    const input = `
      vscode.commands.executeCommand('setContext', 'nightgauge.pipelineRunning', true);
      vscode.commands.executeCommand('setContext', 'nightgauge.pipelineActive', false);
    `;
    const keys = extractSetContextKeysFromContent(input);
    expect(keys).toContain("nightgauge.pipelineRunning");
    expect(keys).toContain("nightgauge.pipelineActive");
  });

  it("extracts keys from double-quote setContext calls", () => {
    const input = `
      vscode.commands.executeCommand("setContext", "nightgauge.hasFocus", true);
    `;
    const keys = extractSetContextKeysFromContent(input);
    expect(keys).toContain("nightgauge.hasFocus");
  });

  it("extracts keys from multi-line setContext calls", () => {
    const input = `
      vscode.commands.executeCommand(
        'setContext',
        'nightgauge.pipelinePaused',
        true
      );
    `;
    const keys = extractSetContextKeysFromContent(input);
    expect(keys).toContain("nightgauge.pipelinePaused");
  });

  it("returns empty array for no matches", () => {
    expect(extractSetContextKeysFromContent("no context keys here")).toEqual([]);
  });
});

describe("extractWhenClauseTokens", () => {
  it("extracts nightgauge.* tokens from when clauses", () => {
    const clauses = ["nightgauge.pipelineRunning && !nightgauge.pipelinePaused"];
    const tokens = extractWhenClauseTokens(clauses);
    expect(tokens).toContain("nightgauge.pipelineRunning");
    expect(tokens).toContain("nightgauge.pipelinePaused");
    expect(tokens).toHaveLength(2);
  });

  it("does not extract tokens from escaped regex patterns in when clauses", () => {
    // view =~ /^nightgauge\\.pipeline/ uses escaped dots — not a context key
    const clauses = ["view =~ /^nightgauge\\\\.pipeline/"];
    const tokens = extractWhenClauseTokens(clauses);
    expect(tokens).toEqual([]);
  });

  it("handles dotted context keys like concurrentSlotActive.0", () => {
    const clauses = ["nightgauge.concurrentSlotActive.0"];
    const tokens = extractWhenClauseTokens(clauses);
    expect(tokens).toContain("nightgauge.concurrentSlotActive.0");
  });
});

describe("detectOrphanedWhenClauses", () => {
  it("returns empty when all tokens match known keys or view IDs", () => {
    const manifest = makeMinimalManifest({
      views: {
        panel: [
          {
            id: "nightgauge.myView",
            name: "My",
            when: "nightgauge.isReady",
          },
        ],
      },
      menus: {
        "view/title": [{ command: "cmd.a", when: "view == nightgauge.myView" }],
      },
    });
    const knownKeys = ["nightgauge.isReady"];
    expect(detectOrphanedWhenClauses(manifest, knownKeys)).toEqual([]);
  });

  it("detects orphaned context keys not in known set", () => {
    const manifest = makeMinimalManifest({
      views: {
        panel: [{ id: "v1", name: "V1", when: "nightgauge.unknownKey" }],
      },
    });
    const orphaned = detectOrphanedWhenClauses(manifest, []);
    expect(orphaned).toContain("nightgauge.unknownKey");
  });

  it("does not flag view IDs as orphaned", () => {
    const manifest = makeMinimalManifest({
      views: {
        panel: [{ id: "nightgauge.pipelineView", name: "Pipeline" }],
      },
      menus: {
        "view/title": [
          {
            command: "cmd.a",
            when: "view == nightgauge.pipelineView",
          },
        ],
      },
    });
    expect(detectOrphanedWhenClauses(manifest, [])).toEqual([]);
  });
});

describe("real manifest validation", () => {
  it("real manifest has no duplicate command IDs", async () => {
    const { MANIFEST_CONTRIBUTES } = await import("../../src/manifest/index.js");
    const dups = detectDuplicateCommandIds(MANIFEST_CONTRIBUTES.commands);
    expect(dups).toEqual([]);
  });

  it("real manifest has no duplicate view IDs", async () => {
    const { MANIFEST_CONTRIBUTES } = await import("../../src/manifest/index.js");
    const dups = detectDuplicateViewIds(MANIFEST_CONTRIBUTES.views);
    expect(dups).toEqual([]);
  });

  it("real manifest has expected number of commands", async () => {
    const { MANIFEST_CONTRIBUTES } = await import("../../src/manifest/index.js");
    expect(MANIFEST_CONTRIBUTES.commands.length).toBeGreaterThanOrEqual(70);
  });
});

describe("writeIfChanged — package.json is rewritten only when contributions change (#3150)", () => {
  it("does not write when the output equals the current text", () => {
    const write = vi.fn();
    expect(writeIfChanged("/x/package.json", "{}\n", "{}\n", write)).toBe(false);
    expect(write).not.toHaveBeenCalled();
  });

  it("writes once when the output differs", () => {
    const write = vi.fn();
    expect(writeIfChanged("/x/package.json", "{}\n", '{"a":1}\n', write)).toBe(true);
    expect(write).toHaveBeenCalledTimes(1);
    expect(write).toHaveBeenCalledWith("/x/package.json", '{"a":1}\n', "utf8");
  });

  it("leaves an in-sync file's mtime alone and rewrites a drifted one", () => {
    const dir = mkdtempSync(join(tmpdir(), "gen-contrib-"));
    try {
      const file = join(dir, "package.json");
      writeFileSync(file, "{}\n", "utf8");
      const past = new Date(Date.now() - 60_000);
      utimesSync(file, past, past);
      // Stat and read through one descriptor, so the check and the read are
      // the same file (CodeQL js/file-system-race).
      const snapshot = (): { mtimeMs: number; text: string } => {
        const fd = openSync(file, "r");
        try {
          return { mtimeMs: fstatSync(fd).mtimeMs, text: readFileSync(fd, "utf8") };
        } finally {
          closeSync(fd);
        }
      };
      const before = snapshot().mtimeMs;

      expect(writeIfChanged(file, "{}\n", "{}\n")).toBe(false);
      expect(snapshot()).toEqual({ mtimeMs: before, text: "{}\n" });

      expect(writeIfChanged(file, "{}\n", '{"a":1}\n')).toBe(true);
      expect(snapshot().text).toBe('{"a":1}\n');
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });
});

describe("writeFileAtomic (#3748)", () => {
  it("writes a same-directory temp file, then renames it over the target", () => {
    const calls: string[] = [];
    const ops = {
      writeFileSync: vi.fn((p: string) => void calls.push(`write:${p}`)),
      renameSync: vi.fn((a: string, b: string) => void calls.push(`rename:${a}->${b}`)),
      rmSync: vi.fn(),
    };
    const target = "/some/dir/package.json";
    writeFileAtomic(target, "x", "utf8", ops);
    const tmp = ops.writeFileSync.mock.calls[0][0];
    expect(tmp).not.toBe(target);
    expect(dirname(tmp)).toBe(dirname(target));
    expect(calls).toEqual([`write:${tmp}`, `rename:${tmp}->${target}`]);
    expect(ops.rmSync).not.toHaveBeenCalled();
  });

  it("replaces a real file by rename (new inode) and leaves no temp file", () => {
    const dir = mkdtempSync(join(tmpdir(), "ng-atomic-"));
    try {
      const target = join(dir, "package.json");
      // Take the inode from the descriptor that wrote the file, not from a
      // path stat, so no path check precedes the write under test.
      const fd = openSync(target, "w");
      let before: number;
      try {
        writeFileSync(fd, "old");
        before = fstatSync(fd).ino;
      } finally {
        closeSync(fd);
      }
      writeFileAtomic(target, "new");
      expect(readFileSync(target, "utf8")).toBe("new");
      expect(statSync(target).ino).not.toBe(before);
      expect(readdirSync(dir)).toEqual(["package.json"]);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("removes the temp file and rethrows when the rename fails", () => {
    const dir = mkdtempSync(join(tmpdir(), "ng-atomic-"));
    try {
      const target = join(dir, "package.json");
      writeFileSync(target, "old");
      const ops = {
        writeFileSync,
        renameSync: () => {
          throw new Error("rename failed");
        },
        rmSync,
      };
      expect(() => writeFileAtomic(target, "new", "utf8", ops)).toThrow("rename failed");
      expect(readFileSync(target, "utf8")).toBe("old");
      expect(readdirSync(dir)).toEqual(["package.json"]);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });
});
