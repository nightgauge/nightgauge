/**
 * scaffoldForIssue reuses the directory an issue already has. On a real
 * directory, because KnowledgeService.test.ts mocks node:fs/promises.
 */
import * as fs from "node:fs/promises";
import * as os from "node:os";
import * as path from "node:path";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { KnowledgeService } from "../../services/KnowledgeService.js";

const BODY = "## Summary\n\nReuse the directory of an issue after its title changed.\n";

describe("KnowledgeService.scaffoldForIssue directory reuse", () => {
  let root: string;
  let kb: string;

  beforeEach(async () => {
    root = await fs.mkdtemp(path.join(os.tmpdir(), "kb-scaffold-reuse-"));
    kb = path.join(root, ".nightgauge", "knowledge");
  });

  afterEach(async () => {
    await fs.rm(root, { recursive: true, force: true });
  });

  function scaffold(issue: number, title: string, isEpic = false) {
    return new KnowledgeService(root).scaffoldForIssue(issue, title, BODY, isEpic, {});
  }

  async function writeFile(rel: string, content: string, mtime: Date): Promise<void> {
    const file = path.join(kb, rel);
    await fs.mkdir(path.dirname(file), { recursive: true });
    await fs.writeFile(file, content);
    await fs.utimes(file, mtime, mtime);
  }

  function writePrd(dir: string, frontmatter: string, mtime = new Date(0)): Promise<void> {
    return writeFile(`${dir}/PRD.md`, `---\ntype: prd\n${frontmatter}---\n\n# PRD\n`, mtime);
  }

  const stamp = (at: string) => `generated:\n  by: process:knowledge-scaffold\n  at: "${at}"\n`;

  it("reuses the directory of a retitled issue and leaves its files alone", async () => {
    const first = await scaffold(12, "Old title");
    const files = ["PRD.md", "decisions.md"].map((f) => path.join(root, first.knowledge_path, f));
    const before = await Promise.all(files.map((f) => fs.readFile(f, "utf-8")));

    const second = await scaffold(12, "A new title");

    expect(second.knowledge_path).toBe(first.knowledge_path);
    expect(second.files_created).toEqual([]);
    expect(await fs.readdir(path.join(kb, "features"))).toEqual(["12-old-title"]);
    expect(await Promise.all(files.map((f) => fs.readFile(f, "utf-8")))).toEqual(before);
  });

  it("adds a missing file to the reused directory", async () => {
    await writePrd("features/12-old-title", "");
    const result = await scaffold(12, "A new title");
    expect(result.knowledge_path).toBe(path.join(".nightgauge/knowledge/features/12-old-title"));
    expect(result.files_created).toEqual(["decisions.md"]);
  });

  it("does not match an issue whose number only starts the same", async () => {
    await writePrd("features/123-other", "");
    const result = await scaffold(12, "Mine");
    expect(path.basename(result.knowledge_path)).toBe("12-mine");
  });

  it("ignores a file named like an issue directory", async () => {
    await fs.mkdir(path.join(kb, "features"), { recursive: true });
    await fs.writeFile(path.join(kb, "features", "12-notes.md"), "x");
    const result = await scaffold(12, "Mine");
    expect(path.basename(result.knowledge_path)).toBe("12-mine");
  });

  it.each([
    ["epics/12-old", false],
    ["features/12-old", true],
  ])("reuses %s when isEpic is %s", async (dir, isEpic) => {
    await writePrd(dir, "");
    const result = await scaffold(12, "New", isEpic);
    expect(path.join(root, result.knowledge_path)).toBe(path.join(kb, dir));
  });

  it("prefers the newest stamp, compared as a time, over name and mtime", async () => {
    // 01:00+02:00 is 23:00Z the day before: later as text, earlier as a time.
    await writePrd("features/12-z", stamp("2027-01-02T01:00:00+02:00"), new Date(2_000_000));
    await writePrd("features/12-a", stamp("2027-01-01T23:30:00Z"), new Date(1_000_000));
    expect(path.basename((await scaffold(12, "New")).knowledge_path)).toBe("12-a");
  });

  it("counts the stamp of an entry the schema rejects", async () => {
    await writePrd("features/12-a", stamp("2027-01-02T00:00:00Z") + "ng:\n  lifecycle: stale\n");
    await writePrd("features/12-z", stamp("2027-01-01T00:00:00Z"));
    expect(path.basename((await scaffold(12, "New")).knowledge_path)).toBe("12-a");
  });

  it.each([
    ["no frontmatter", "# PRD\n"],
    ["no stamp", "---\ntype: prd\n---\n"],
    ["a date only", `---\n${stamp("2028-01-01")}---\n`],
    ["month 13", `---\n${stamp("2028-13-01T00:00:00Z")}---\n`],
    ["malformed YAML", `---\n${stamp("2028-01-01T00:00:00Z")}x: [\n---\n`],
  ])("ranks a directory with %s below a stamped one", async (_name, content) => {
    await writeFile("features/12-z/PRD.md", content, new Date(2_000_000));
    await writePrd("features/12-a", stamp("2027-01-01T00:00:00Z"), new Date(1_000_000));
    expect(path.basename((await scaffold(12, "New")).knowledge_path)).toBe("12-a");
  });

  it.each([
    ["decisions.md", "2027-01-01T00:00:00Z", "2027-01-03T00:00:00Z"],
    ["PRD.md", "2027-01-03T00:00:00Z", "2027-01-01T00:00:00Z"],
  ])("uses the newest stamp of a directory when %s has it", async (_file, prd, decisions) => {
    await writePrd("features/12-a", stamp(prd));
    await writeFile("features/12-a/decisions.md", `---\n${stamp(decisions)}---\n`, new Date(0));
    await writePrd("features/12-z", stamp("2027-01-02T00:00:00Z"));
    expect(path.basename((await scaffold(12, "New")).knowledge_path)).toBe("12-a");
  });

  it("looks under features/ before epics/, whichever is newer", async () => {
    await writePrd("features/12-x", stamp("2027-01-01T00:00:00Z"));
    await writePrd("epics/12-y", stamp("2027-01-02T00:00:00Z"));
    expect(path.basename((await scaffold(12, "New", true)).knowledge_path)).toBe("12-x");
  });

  it("falls back to the modification time and then to the name", async () => {
    await writePrd("features/12-a", "", new Date(2_000_000));
    await writePrd("features/12-z", "", new Date(1_000_000));
    expect(path.basename((await scaffold(12, "New")).knowledge_path)).toBe("12-a");

    await writePrd("features/13-a", "");
    await writePrd("features/13-z", "");
    expect(path.basename((await scaffold(13, "New")).knowledge_path)).toBe("13-z");
  });

  it("fails when a category cannot be listed", async () => {
    await fs.mkdir(kb, { recursive: true });
    await fs.writeFile(path.join(kb, "features"), "not a directory");
    await expect(scaffold(12, "New", true)).rejects.toThrow(/ENOTDIR/);
  });
});
