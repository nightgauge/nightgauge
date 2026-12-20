/**
 * Re-sync project.custom_fields when an issue's labels change (#4091).
 *
 * Label events reach the extension over the platform event stream
 * (ProjectEventSubscriber). Each one schedules
 * `nightgauge project sync-fields <N> --repo <owner/name> --json`, which writes
 * the same values `project add` would and never adds an issue that is not on
 * the board. A burst of label edits on one issue is debounced into one sync;
 * each issue runs independently, so one failure never blocks another.
 */

import { execFile } from "child_process";
import * as path from "node:path";
import { promisify } from "util";
import { BinaryResolver } from "../services/BinaryResolver";
import type { Logger } from "./logger";

const execFileAsync = promisify(execFile);

/** Quiet period per repo#issue: a sync runs this long after the last label event. */
export const LABEL_RESYNC_DEBOUNCE_MS = 3000;
/** Syncs running at once, so a bulk relabel does not spawn one process per issue. */
export const LABEL_RESYNC_MAX_CONCURRENT = 2;
const SYNC_FIELDS_TIMEOUT_MS = 60000;

/** `project sync-fields --json` result values (syncFields* in project_sync_fields.go). */
export type SyncFieldsResult = "synced" | "not-on-board" | "no-fields" | "other-board";

/**
 * Candidate folders whose .nightgauge/config.yaml may supply the field mapping,
 * in workspace order: every folder that has one, else the first folder (whose
 * binary run then reports no-fields). A run that answers other-board belongs to
 * a different folder's board, so the next candidate is tried.
 */
export function configFolders(folders: string[], exists: (p: string) => boolean): string[] {
  const withConfig = folders.filter((f) => exists(path.join(f, ".nightgauge", "config.yaml")));
  if (withConfig.length > 0) return withConfig;
  return folders.slice(0, 1);
}

export interface LabelFieldResyncDeps {
  resolveBinary: () => Promise<string | null>;
  exec: (binary: string, args: string[], cwd: string) => Promise<{ stdout: string }>;
  /** Candidate working directories whose .nightgauge/config.yaml carries a field mapping. */
  resolveCwds: () => string[];
}

export function defaultLabelFieldResyncDeps(resolveCwds: () => string[]): LabelFieldResyncDeps {
  return {
    resolveBinary: () => BinaryResolver.fromVSCode().resolve(),
    exec: async (binary, args, cwd) => {
      const { stdout } = await execFileAsync(binary, args, {
        cwd,
        timeout: SYNC_FIELDS_TIMEOUT_MS,
      });
      return { stdout: String(stdout) };
    },
    resolveCwds,
  };
}

/** Debounces label events per repo#issue and runs a bounded number of syncs at once. */
export class LabelFieldResyncer {
  private readonly timers = new Map<string, ReturnType<typeof setTimeout>>();
  private readonly queue: Array<() => Promise<void>> = [];
  private running = 0;

  constructor(
    private readonly logger: Logger,
    private readonly deps: LabelFieldResyncDeps,
    private readonly debounceMs: number = LABEL_RESYNC_DEBOUNCE_MS
  ) {}

  /** Schedule a debounced re-sync of repo#issueNumber's custom fields. */
  schedule(repo: string, issueNumber: number): void {
    const key = `${repo}#${issueNumber}`;
    const existing = this.timers.get(key);
    if (existing) clearTimeout(existing);
    this.timers.set(
      key,
      setTimeout(() => {
        this.timers.delete(key);
        this.enqueue(() => this.sync(repo, issueNumber));
      }, this.debounceMs)
    );
  }

  private enqueue(job: () => Promise<void>): void {
    this.queue.push(job);
    this.drain();
  }

  private drain(): void {
    while (this.running < LABEL_RESYNC_MAX_CONCURRENT && this.queue.length > 0) {
      const job = this.queue.shift()!;
      this.running++;
      void job().finally(() => {
        this.running--;
        this.drain();
      });
    }
  }

  /** Run one re-sync now. Never rejects: a failure is logged with issue and field. */
  async sync(repo: string, issueNumber: number): Promise<void> {
    try {
      await this.runSync(repo, issueNumber);
    } catch (err) {
      this.logger.warn("Custom-field re-sync failed", {
        repo,
        issueNumber,
        error: errorText(err),
      });
    }
  }

  private async runSync(repo: string, issueNumber: number): Promise<void> {
    const cwds = this.deps.resolveCwds();
    if (cwds.length === 0) {
      this.logger.warn("Custom-field re-sync skipped: no workspace folder", { repo, issueNumber });
      return;
    }
    const binary = await this.deps.resolveBinary();
    if (!binary) {
      this.logger.warn("Custom-field re-sync skipped: nightgauge binary not found", {
        repo,
        issueNumber,
      });
      return;
    }
    const args = ["project", "sync-fields", String(issueNumber), "--repo", repo, "--json"];
    let lastError: unknown;
    for (const cwd of cwds) {
      let stdout: string;
      try {
        ({ stdout } = await this.deps.exec(binary, args, cwd));
      } catch (err) {
        // One folder's failure must not stop a later folder that owns the board.
        lastError = err;
        continue;
      }
      let result: SyncFieldsResult | undefined;
      try {
        result = (JSON.parse(stdout) as { result?: SyncFieldsResult }).result;
      } catch {
        // handled below
      }
      if (result === "other-board") continue; // another folder's board: try the next
      if (result === "synced") {
        this.logger.info("Re-synced custom fields from labels", { repo, issueNumber });
      } else if (result === "not-on-board" || result === "no-fields") {
        this.logger.debug("Custom-field re-sync made no writes", { repo, issueNumber, result });
      } else {
        this.logger.warn("Custom-field re-sync exited 0 with unrecognised output", {
          repo,
          issueNumber,
          stdout: stdout.slice(0, 200),
        });
      }
      return;
    }
    if (lastError !== undefined) throw lastError;
    this.logger.warn("Custom-field re-sync skipped: no workspace folder's config owns this board", {
      repo,
      issueNumber,
    });
  }

  /** Cancel pending (debounced or queued) syncs; in-flight ones finish. */
  dispose(): void {
    this.queue.length = 0;
    for (const t of this.timers.values()) clearTimeout(t);
    this.timers.clear();
  }
}

function errorText(err: unknown): string {
  const stderr = (err as { stderr?: unknown } | null)?.stderr;
  return (
    (typeof stderr === "string" && stderr.trim()) ||
    (err instanceof Error ? err.message : String(err))
  );
}
