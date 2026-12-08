/**
 * FindingToIssueEngine - Convert Health Findings into GitHub Issues
 *
 * Deterministic engine that processes HealthAnalysisResult findings into
 * well-structured GitHub issues with proper labels, priority, sizing,
 * acceptance criteria, and implementation guidance.
 *
 * When 3+ related findings exist in a dimension, automatically groups
 * them into an epic with sub-issues.
 *
 * @see Issue #1102 - Finding-to-Issue Generation Engine
 */

import { execFileSync } from "node:child_process";
import { resolveNightgaugeBinary } from "../../utils/nightgaugeBinary.js";
import type {
  HealthAnalysisResult,
  Finding,
  HealthDimension,
  CrossReference,
  FindingToIssueConfig,
  GeneratedIssue,
  EpicGroup,
  FindingToIssueResult,
} from "./types.js";
import { DEFAULT_FINDING_TO_ISSUE_CONFIG } from "./types.js";
import { severityMeetsThreshold, findingToLabels } from "./severityMapping.js";
import {
  formatIssueTitle,
  formatIssueBody,
  formatEpicTitle,
  formatEpicBody,
} from "./issueTemplates.js";

// ── Helpers ──────────────────────────────────────────────────────

/** Extract all findings from a HealthAnalysisResult across all dimensions. */
function extractFindings(result: HealthAnalysisResult): Finding[] {
  const findings: Finding[] = [];
  for (const dimResult of Object.values(result.dimensions)) {
    if (dimResult) {
      findings.push(...dimResult.findings);
    }
  }
  return findings;
}

/** Group findings by their dimension. */
function groupByDimension(findings: Finding[]): Map<HealthDimension, Finding[]> {
  const groups = new Map<HealthDimension, Finding[]>();
  for (const finding of findings) {
    const existing = groups.get(finding.dimension) ?? [];
    existing.push(finding);
    groups.set(finding.dimension, existing);
  }
  return groups;
}

/**
 * Find cross-references that relate to a specific finding.
 * A cross-reference is relevant if it mentions the finding's ID
 * in its correlatedFindings array.
 */
function findRelatedCrossRefs(findingId: string, crossRefs: CrossReference[]): CrossReference[] {
  return crossRefs.filter((cr) => cr.correlatedFindings.includes(findingId));
}

/**
 * Parse an issue number from a GitHub issue URL.
 * E.g. "https://github.com/owner/repo/issues/123" → 123
 */
function parseIssueNumber(url: string): number | undefined {
  const match = url.match(/\/issues\/(\d+)$/);
  return match ? parseInt(match[1], 10) : undefined;
}

// ── Engine ───────────────────────────────────────────────────────

export class FindingToIssueEngine {
  private readonly config: FindingToIssueConfig;

  constructor(config?: Partial<FindingToIssueConfig>) {
    this.config = { ...DEFAULT_FINDING_TO_ISSUE_CONFIG, ...config };
  }

  /**
   * Convert health analysis findings into GitHub issues.
   *
   * @param analysisResult - Output from HealthAnalysisEngine.analyze()
   * @param healthReportRef - Optional reference to the report (e.g., filename)
   * @returns Result with created/previewed issues
   */
  async generate(
    analysisResult: HealthAnalysisResult,
    healthReportRef?: string
  ): Promise<FindingToIssueResult> {
    // Step 1: Extract all findings
    const allFindings = extractFindings(analysisResult);

    // Step 2: Filter by severity threshold
    const filtered = allFindings.filter((f) =>
      severityMeetsThreshold(f.severity, this.config.severityThreshold)
    );

    // Step 3: Group by dimension to detect epic candidates
    const dimensionGroups = groupByDimension(filtered);

    const result: FindingToIssueResult = {
      totalFindings: allFindings.length,
      filteredFindings: filtered.length,
      duplicatesSkipped: 0,
      issuesCreated: 0,
      epicsCreated: 0,
      generatedIssues: [],
      epicGroups: [],
      dryRun: this.config.dryRun,
      healthReportRef,
    };

    // Step 4: Process each dimension group
    for (const [dimension, findings] of dimensionGroups) {
      if (findings.length >= this.config.epicGroupingThreshold) {
        // Epic grouping: create epic + sub-issues
        const epicGroup = await this.processEpicGroup(
          dimension,
          findings,
          analysisResult.crossReferences,
          healthReportRef
        );
        result.epicGroups.push(epicGroup);
        result.epicsCreated += epicGroup.epicNumber !== undefined ? 1 : 0;
        result.generatedIssues.push(...epicGroup.subIssues);
        result.issuesCreated += epicGroup.subIssues.filter(
          (si) => si.issueNumber !== undefined && !si.skipped
        ).length;
        result.duplicatesSkipped += epicGroup.subIssues.filter((si) => si.skipped).length;
      } else {
        // Standalone issues
        for (const finding of findings) {
          const generated = await this.processStandaloneFinding(
            finding,
            analysisResult.crossReferences,
            healthReportRef
          );
          result.generatedIssues.push(generated);
          if (generated.skipped) {
            result.duplicatesSkipped++;
          } else if (generated.issueNumber !== undefined) {
            result.issuesCreated++;
          }
        }
      }
    }

    return result;
  }

  /**
   * Process a group of findings as an epic with sub-issues.
   */
  private async processEpicGroup(
    dimension: HealthDimension,
    findings: Finding[],
    crossRefs: CrossReference[],
    healthReportRef?: string
  ): Promise<EpicGroup> {
    const epicTitle = formatEpicTitle(dimension, findings.length);
    const epicBody = formatEpicBody(dimension, findings, healthReportRef);
    const epicLabels = ["type:epic", `component:health-${dimension}`];

    const epicGroup: EpicGroup = {
      dimension,
      findings,
      epicTitle,
      epicBody,
      epicLabels,
      subIssues: [],
    };

    if (this.config.dryRun) {
      // Dry-run: populate structure without creating
      for (const finding of findings) {
        const relatedCrossRefs = findRelatedCrossRefs(finding.id, crossRefs);
        epicGroup.subIssues.push({
          findingId: finding.id,
          title: formatIssueTitle(finding),
          body: formatIssueBody(finding, healthReportRef, relatedCrossRefs),
          labels: findingToLabels(finding),
          severity: finding.severity,
          dimension: finding.dimension,
        });
      }
      return epicGroup;
    }

    // Create the epic issue first
    const epic = await this.createIssue(epicTitle, epicBody, epicLabels);
    const epicNumber = epic.issueNumber;
    epicGroup.epicNumber = epicNumber;
    if (epic.error) epicGroup.epicError = epic.error;
    if (epicNumber !== undefined) {
      const projectAddError = this.addToProject(epicNumber);
      if (projectAddError) epicGroup.projectAddError = projectAddError;
    }

    // Create sub-issues linked to the epic
    for (const finding of findings) {
      const relatedCrossRefs = findRelatedCrossRefs(finding.id, crossRefs);
      const title = formatIssueTitle(finding);
      const body = formatIssueBody(finding, healthReportRef, relatedCrossRefs);
      const labels = findingToLabels(finding);

      // Check for duplicates
      const isDuplicate = await this.checkDuplicate(title);
      if (isDuplicate) {
        epicGroup.subIssues.push({
          findingId: finding.id,
          title,
          body,
          labels,
          severity: finding.severity,
          dimension: finding.dimension,
          epicNumber,
          skipped: true,
          skipReason: "Duplicate issue detected",
        });
        continue;
      }

      // Create sub-issue via `nightgauge issue create-sub`
      const subIssueResult = epicNumber
        ? await this.createSubIssue(epicNumber, title, body, labels)
        : await this.createIssueWithProject(title, body, labels);

      epicGroup.subIssues.push({
        findingId: finding.id,
        title,
        body,
        labels,
        severity: finding.severity,
        dimension: finding.dimension,
        issueNumber: subIssueResult.issueNumber,
        issueUrl: subIssueResult.issueUrl,
        epicNumber,
        ...creationErrors(subIssueResult),
      });
    }

    return epicGroup;
  }

  /**
   * Process a standalone finding as an individual issue.
   */
  private async processStandaloneFinding(
    finding: Finding,
    crossRefs: CrossReference[],
    healthReportRef?: string
  ): Promise<GeneratedIssue> {
    const relatedCrossRefs = findRelatedCrossRefs(finding.id, crossRefs);
    const title = formatIssueTitle(finding);
    const body = formatIssueBody(finding, healthReportRef, relatedCrossRefs);
    const labels = findingToLabels(finding);

    if (this.config.dryRun) {
      return {
        findingId: finding.id,
        title,
        body,
        labels,
        severity: finding.severity,
        dimension: finding.dimension,
      };
    }

    // Check for duplicates
    const isDuplicate = await this.checkDuplicate(title);
    if (isDuplicate) {
      return {
        findingId: finding.id,
        title,
        body,
        labels,
        severity: finding.severity,
        dimension: finding.dimension,
        skipped: true,
        skipReason: "Duplicate issue detected",
      };
    }

    // Create standalone issue via gh + `nightgauge project add`
    const result = await this.createIssueWithProject(title, body, labels);
    return {
      findingId: finding.id,
      title,
      body,
      labels,
      severity: finding.severity,
      dimension: finding.dimension,
      issueNumber: result.issueNumber,
      issueUrl: result.issueUrl,
      ...creationErrors(result),
    };
  }

  /**
   * Check if an issue with a similar title already exists.
   * Uses `gh issue list --search` for fuzzy title matching.
   */
  private async checkDuplicate(title: string): Promise<boolean> {
    const searchTerm = title.replace(/^\[HEALTH\]\s*/, "");
    try {
      const stdout = this.runGh(
        [
          "issue",
          "list",
          "--search",
          searchTerm,
          "--state",
          "open",
          "--json",
          "number,title",
          "--limit",
          String(DUPLICATE_SEARCH_LIMIT),
          ...this.repoArgs(),
        ],
        GH_ISSUE_LIST_TIMEOUT_MS
      ).trim();

      const issues = JSON.parse(stdout || "[]") as Array<{
        number: number;
        title: string;
      }>;

      // Check for fuzzy match: existing title contains our search term
      // or our search term contains the existing title
      const normalizedSearch = searchTerm.toLowerCase();
      return issues.some((issue) => {
        const normalizedTitle = issue.title.replace(/^\[HEALTH\]\s*/i, "").toLowerCase();
        return (
          normalizedTitle.includes(normalizedSearch) || normalizedSearch.includes(normalizedTitle)
        );
      });
    } catch {
      // If dedup check fails, proceed without dedup
      return false;
    }
  }

  /**
   * Create a GitHub issue via `gh issue create`.
   * Returns the created issue number, or why it could not be created.
   */
  private async createIssue(
    title: string,
    body: string,
    labels: string[]
  ): Promise<{ issueNumber?: number; error?: string }> {
    try {
      const stdout = this.runGh(
        [
          "issue",
          "create",
          "--title",
          title,
          "--body",
          body,
          ...labels.flatMap((l) => ["--label", l]),
          ...this.repoArgs(),
        ],
        GH_ISSUE_CREATE_TIMEOUT_MS
      ).trim();

      const issueNumber = parseIssueNumber(stdout);
      if (issueNumber === undefined) {
        return { error: `gh issue create printed no issue URL: ${excerpt(stdout)}` };
      }
      return { issueNumber };
    } catch (err) {
      return { error: `gh issue create failed: ${verbError(err)}` };
    }
  }

  /**
   * Create an issue and add it to the project board via `nightgauge project add`.
   */
  private async createIssueWithProject(
    title: string,
    body: string,
    labels: string[]
  ): Promise<IssueCreation> {
    const created = await this.createIssue(title, body, labels);
    const issueNumber = created.issueNumber;
    if (issueNumber === undefined) {
      return { error: created.error };
    }

    const projectAddError = this.addToProject(issueNumber);

    const repoUrl = this.config.repository
      ? `https://github.com/${this.config.repository}`
      : this.getRepoUrl();

    return {
      issueNumber,
      issueUrl: repoUrl ? `${repoUrl}/issues/${issueNumber}` : undefined,
      ...(projectAddError ? { projectAddError } : {}),
    };
  }

  /**
   * Create a sub-issue linked to a parent epic via `nightgauge issue create-sub`,
   * then add it to the project board via `nightgauge project add`.
   */
  private async createSubIssue(
    parentIssueNumber: number,
    title: string,
    body: string,
    labels: string[]
  ): Promise<IssueCreation> {
    let stdout: string;
    try {
      stdout = this.runNightgauge([
        "issue",
        "create-sub",
        String(parentIssueNumber),
        "--title",
        title,
        "--body",
        body,
        ...labels.flatMap((l) => ["--labels", l]),
        ...this.repoArgs(),
        "--json",
      ]).trim();
    } catch (err) {
      return {
        error: `nightgauge issue create-sub ${parentIssueNumber} failed: ${verbError(err)}`,
      };
    }

    let parsed: { number?: unknown; url?: unknown };
    try {
      parsed = JSON.parse(stdout) as { number?: unknown; url?: unknown };
    } catch {
      return {
        error: `nightgauge issue create-sub printed non-JSON output: ${excerpt(stdout)}`,
      };
    }
    if (typeof parsed.number !== "number") {
      return {
        error: `nightgauge issue create-sub output has no numeric "number": ${excerpt(stdout)}`,
      };
    }
    const projectAddError = this.addToProject(parsed.number);
    return {
      issueNumber: parsed.number,
      issueUrl: typeof parsed.url === "string" ? parsed.url : undefined,
      ...(projectAddError ? { projectAddError } : {}),
    };
  }

  /**
   * Add an issue to the configured project board. The issue exists either
   * way, so a failure is returned for the caller to report, not thrown.
   */
  private addToProject(issueNumber: number): string | undefined {
    try {
      this.runNightgauge(["project", "add", String(issueNumber), ...this.repoArgs()]);
      return undefined;
    } catch (err) {
      return `nightgauge project add ${issueNumber} failed: ${verbError(err)}`;
    }
  }

  /** `--repo owner/name` when a repository is configured. */
  private repoArgs(): string[] {
    return this.config.repository ? ["--repo", this.config.repository] : [];
  }

  /**
   * Run the nightgauge binary with an argv array (no shell). Resolution
   * happens per call so a misconfigured NIGHTGAUGE_BIN throws inside the
   * caller's try/catch and degrades like any other failed call.
   */
  private runNightgauge(args: string[]): string {
    return execFileSync(resolveNightgaugeBinary(process.env), args, {
      encoding: "utf-8",
      timeout: NIGHTGAUGE_TIMEOUT_MS,
      stdio: ["ignore", "pipe", "pipe"],
    });
  }

  /** Get the current repository URL. */
  private getRepoUrl(): string | undefined {
    try {
      return this.runGh(
        ["repo", "view", "--json", "url", "-q", ".url"],
        GH_REPO_VIEW_TIMEOUT_MS
      ).trim();
    } catch {
      return undefined;
    }
  }

  /**
   * Run `gh` with an argv array. No shell parses the arguments, so titles,
   * bodies, labels and search terms reach `gh` verbatim (#3949).
   */
  private runGh(args: string[], timeout: number): string {
    return execFileSync("gh", args, {
      encoding: "utf-8",
      timeout,
      stdio: ["ignore", "pipe", "pipe"],
    });
  }
}

/** How much of a verb's stdout an error quotes. */
const MAX_OUTPUT_EXCERPT_CHARS = 200;
/** How much of a failed verb's stderr an error quotes. */
const MAX_STDERR_CHARS = 500;
/** Timeout for the duplicate-search `gh issue list`. */
const GH_ISSUE_LIST_TIMEOUT_MS = 15_000;
/** Timeout for `gh issue create`. */
const GH_ISSUE_CREATE_TIMEOUT_MS = 30_000;
/** Timeout for `gh repo view` when no repository is configured. */
const GH_REPO_VIEW_TIMEOUT_MS = 10_000;
/** Timeout for a nightgauge verb. */
const NIGHTGAUGE_TIMEOUT_MS = 30_000;
/** How many open issues the duplicate search inspects. */
const DUPLICATE_SEARCH_LIMIT = 5;

function excerpt(text: string): string {
  return text.slice(0, MAX_OUTPUT_EXCERPT_CHARS);
}

/** Outcome of creating one issue: its identity, or why it is missing. */
interface IssueCreation {
  issueNumber?: number;
  issueUrl?: string;
  /** Why the issue was not created. */
  error?: string;
  /** Why the created issue was not added to the project board. */
  projectAddError?: string;
}

function creationErrors(
  creation: IssueCreation
): Pick<GeneratedIssue, "error" | "projectAddError"> {
  return {
    ...(creation.error ? { error: creation.error } : {}),
    ...(creation.projectAddError ? { projectAddError: creation.projectAddError } : {}),
  };
}

/** A failed verb's stderr when it wrote any, else the error message. */
function verbError(err: unknown): string {
  const stderr = (err as { stderr?: unknown })?.stderr;
  const text =
    typeof stderr === "string" ? stderr : Buffer.isBuffer(stderr) ? stderr.toString("utf-8") : "";
  const trimmed = text.trim();
  if (trimmed) return trimmed.slice(0, MAX_STDERR_CHARS);
  return err instanceof Error ? err.message : String(err);
}
