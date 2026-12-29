/**
 * Test stub for `nightgauge skill render` — the ONE composer (#78, ADR 016 §4).
 *
 * Since #79 the extension no longer reads or composes SKILL.md itself: it asks
 * `skill roots` for the search list, passes it as `--skills-root` to the binary
 * and consumes the JSON envelope. Tests
 * that drive a stage dispatch therefore need the render call answered, and a
 * shared stub keeps 9 test files from each inventing a different envelope
 * shape (which is how a mock drifts away from the contract it stands in for).
 *
 * Composition behavior itself is NOT tested here — it is tested against the
 * real implementation in internal/skillrender/render_test.go. What these tests
 * cover is the migration contract: the right arguments go out, and the
 * envelope that comes back is what reaches the prompt and the tool allowlist.
 */

/** Stage extracted from a `skill render` argv, or "" when absent. */
export function stageFromRenderArgs(args: readonly string[]): string {
  const i = args.indexOf("--stage");
  return i >= 0 ? (args[i + 1] ?? "") : "";
}

/** Model extracted from a `skill render` argv, or undefined when absent. */
export function modelFromRenderArgs(args: readonly string[]): string | undefined {
  const i = args.indexOf("--model");
  return i >= 0 ? args[i + 1] : undefined;
}

/** Every `--skills-root` value, in the order the host supplied them. */
export function rootsFromRenderArgs(args: readonly string[]): string[] {
  const roots: string[] = [];
  for (let i = 0; i < args.length; i++) {
    if (args[i] === "--skills-root" && args[i + 1]) roots.push(args[i + 1]);
  }
  return roots;
}

/** True when this argv is a `nightgauge skill render` invocation. */
export function isRenderInvocation(args: readonly string[] | undefined): boolean {
  return !!args && args[0] === "skill" && args[1] === "render";
}

/** True when this argv is a `nightgauge skill roots` invocation. */
export function isRootsInvocation(args: readonly string[] | undefined): boolean {
  return !!args && args[0] === "skill" && args[1] === "roots";
}

/** True when this argv is a `nightgauge knowledge tracked` invocation. */
export function isKnowledgeTrackedInvocation(args: readonly string[] | undefined): boolean {
  return !!args && args[0] === "knowledge" && args[1] === "tracked";
}

/**
 * True for every verb a dispatch spawns, the argv `skillRenderStdout` answers.
 *
 * `knowledge tracked` is one of them (#4552). A suite that keeps the real
 * `execFileSync` otherwise ran whichever `nightgauge` was first on PATH, and a
 * current one moves the fixture's `.worktrees/` checkout to the v2 layout while
 * the test is still using it.
 */
export function isSkillRenderCall(args: readonly string[] | undefined): boolean {
  return isRenderInvocation(args) || isRootsInvocation(args) || isKnowledgeTrackedInvocation(args);
}

function flagValue(args: readonly string[], flag: string): string | undefined {
  const i = args.indexOf(flag);
  return i >= 0 ? args[i + 1] : undefined;
}

/**
 * Build the stdout of `skill roots --json` from the facts in its argv, so a
 * dispatch test sees the list the host would. The order is pinned against the
 * real implementation in internal/skillrender/default_roots_test.go.
 */
export function skillRootsStdout(args: readonly string[]): string {
  const workspace = flagValue(args, "--workspace");
  const workspaceSkills = workspace ? [`${workspace}/skills`] : [];
  const bundle = flagValue(args, "--bundle");
  const bundleRoots = bundle ? [bundle] : [];
  const roots = args.includes("--workspace-first")
    ? [...workspaceSkills, ...bundleRoots]
    : [...bundleRoots, ...workspaceSkills];
  return JSON.stringify({ v: 1, roots });
}

export interface SkillRenderStubOptions {
  content?: string;
  allowedTools?: string[];
  mcpTools?: string[];
  programmaticTools?: string[];
  resolvedKeys?: string[];
  /** Root the fake SKILL.md sits under. Defaults to the mocked workspace. */
  skillsRoot?: string;
}

/**
 * Build the stdout of `skill render --json --include-content` for an argv.
 *
 * The skill path is derived from the argv's stage so a test dispatching two
 * stages gets two distinct skill directories — the value the runner exports as
 * NIGHTGAUGE_SKILL_DIR and prints in the prompt's "Skill directory" line.
 */
export function skillRenderStdout(
  args: readonly string[],
  options: SkillRenderStubOptions = {}
): string {
  if (isRootsInvocation(args)) return skillRootsStdout(args);
  if (isKnowledgeTrackedInvocation(args)) {
    return JSON.stringify({ workdir: flagValue(args, "--workdir") ?? "", tracked: false });
  }
  const stage = stageFromRenderArgs(args) || "feature-dev";
  const root = options.skillsRoot ?? rootsFromRenderArgs(args)[0] ?? "/test/workspace/skills";
  const skillPath = `${root}/nightgauge-${stage}/SKILL.md`;

  return JSON.stringify({
    v: 1,
    stage,
    skill_path: skillPath,
    skill_name: `nightgauge-${stage}`,
    content: options.content ?? `# ${stage}\n\nStub skill body.\n`,
    allowed_tools: options.allowedTools ?? [
      "Read",
      "Write",
      "Edit",
      "Glob",
      "Grep",
      "Bash",
      "Task",
    ],
    ...(options.mcpTools ? { mcp_tools: options.mcpTools } : {}),
    ...(options.programmaticTools ? { programmatic_tools: options.programmaticTools } : {}),
    resolved_keys: options.resolvedKeys ?? [],
    fragments: [],
    injection_site: "none",
    warnings: [],
  });
}
