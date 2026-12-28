import { z } from "zod";

/**
 * KnowledgeTypeSchema — the entry types this codebase scaffolds and routes on.
 *
 * Values:
 * - prd: A product requirements document (PRD.md)
 * - decisions: The per-issue decision log (decisions.md)
 * - adr: A single formal architecture decision record
 * - architecture: A repo-wide architectural pattern or principle
 * - glossary: A domain term definition
 * - runbook: An operational procedure
 * - post-mortem: An incident write-up
 * - observation: An append-only record of something seen during a run
 * - conversation: A recorded design conversation
 * - reference: External reference or link
 * - note: Freeform technical note
 *
 * This enum is advisory: it names the types the pipeline itself produces and
 * knows how to file. The frontmatter contract in KnowledgeEntrySchema accepts
 * ANY non-empty `type` string, matching the Go parser, because an OKF consumer
 * tolerates a type it does not understand rather than rejecting the entry.
 *
 * A plain enum, deliberately not flexEnum: that helper normalizes hyphens to
 * underscores, which would rewrite `post-mortem` into a value the Go binary
 * never writes and split the vocabulary across the two layers.
 */
export const KnowledgeTypeSchema = z.enum([
  "prd",
  "decisions",
  "adr",
  "architecture",
  "glossary",
  "runbook",
  "post-mortem",
  "observation",
  "conversation",
  "reference",
  "note",
]);

export type KnowledgeType = z.infer<typeof KnowledgeTypeSchema>;

/**
 * ActorSchema — the actor convention shared by `generated.by` and
 * `verified[].by`.
 *
 * `<producer>/<version>` for agents (e.g. `feature-dev/claude-sonnet-5`),
 * `human:<id>` for a person, `process:<id>` for a deterministic writer.
 * Mirrors actorRe in internal/knowledge/okf/okf.go — every actor the binary
 * writes is built from stage and model identifiers, never from model prose.
 */
export const ActorSchema = z
  .string()
  .regex(/^([a-z0-9._-]+\/[A-Za-z0-9._-]+|human:\S+|process:\S+)$/, {
    message: "actor must be <producer>/<version>, human:<id> or process:<id>",
  });

/**
 * ProvenanceSchema — who produced or confirmed an entry, and when.
 *
 * The OKF v0.2 `generated` object, and each element of `verified`.
 */
export const ProvenanceSchema = z
  .object({
    /** Actor that produced or confirmed the entry */
    by: ActorSchema,
    /** ISO 8601 datetime of the event */
    at: z.string().datetime().optional(),
  })
  .passthrough();

export type Provenance = z.infer<typeof ProvenanceSchema>;

/**
 * SourceSchema — material an entry was derived from.
 */
export const SourceSchema = z
  .object({
    /** https:// URL, bundle-absolute path, or repository-relative path */
    resource: z.string().min(1),
    /** Optional human-readable label */
    title: z.string().optional(),
  })
  .passthrough();

export type Source = z.infer<typeof SourceSchema>;

/**
 * KnowledgeStatusSchema — lifecycle status of a knowledge entry.
 *
 * `superseded` was deleted in favour of `deprecated` alongside
 * `superseded_by`; it is rejected rather than aliased.
 */
export const KnowledgeStatusSchema = z.enum(["draft", "stable", "deprecated"]);

export type KnowledgeStatus = z.infer<typeof KnowledgeStatusSchema>;

/** Status an entry has when its frontmatter omits the field. */
export const DEFAULT_KNOWLEDGE_STATUS: KnowledgeStatus = "stable";

/** The kind of long-term memory an entry holds (`ng.memory_type`). */
export const MemoryTypeSchema = z.enum(["semantic", "episodic", "procedural", "decision"]);

export type MemoryType = z.infer<typeof MemoryTypeSchema>;

/** Memory type of an entry that stores none. */
export const DEFAULT_MEMORY_TYPE: MemoryType = "semantic";

/**
 * How sensitive an entry is (`ng.classification`), lowest first. Recall filters
 * on it, but it is not access control: `knowledge get` and export ignore it.
 */
export const KnowledgeClassificationSchema = z.enum([
  "public",
  "internal",
  "confidential",
  "restricted",
]);

export type KnowledgeClassification = z.infer<typeof KnowledgeClassificationSchema>;

/** Classification of an entry that stores none. */
export const DEFAULT_KNOWLEDGE_CLASSIFICATION: KnowledgeClassification = "internal";

/**
 * Stored lifecycle of an entry (`ng.lifecycle`). Computed states such as
 * `stale` and `premise-suspect` are not values: they are derived, never authored.
 */
export const KnowledgeLifecycleSchema = z.enum([
  "draft",
  "current",
  "superseded",
  "invalidated",
  "archived",
  "tombstoned",
]);

export type KnowledgeLifecycle = z.infer<typeof KnowledgeLifecycleSchema>;

/** Slash path with no empty, `.` or `..` segment. An empty string names no area, as in Go. */
const NGScopeSchema = z
  .string()
  .refine(
    (s) => s === "" || s.split("/").every((seg) => seg !== "" && seg !== "." && seg !== ".."),
    {
      message: "scope must be segments joined by /, none of them empty, . or ..",
    }
  );

/** RFC 3339 time, with seconds and with `Z` or an offset. */
export const Rfc3339TimeSchema = z.string().datetime({ offset: true });

/**
 * KnowledgeNGSchema — the optional `ng:` mapping, memory metadata the Open
 * Knowledge Format has no field for.
 *
 * Mirrors NGBlock in internal/knowledge/okf/ng.go. Both sides are compared with
 * internal/knowledge/testdata/ng/contract.json, so a key added to one fails a
 * test until the other has it.
 *
 * A null key counts as absent. Parsing adds no defaults, because
 * KnowledgeService.update() writes a parsed entry back; read them through
 * {@link effectiveNG}. Each key is checked on its own: `lifecycle` against
 * `status`, an inverted validity window, authored `recorded_*` times and an
 * undefined `capability` are found by `nightgauge knowledge validate`.
 */
export const KnowledgeNGSchema = z
  .object({
    /** Kind of memory the entry holds */
    memory_type: MemoryTypeSchema.nullish(),
    /** Slash path of the area the entry applies to */
    scope: NGScopeSchema.nullish(),
    /** How sensitive the entry is */
    classification: KnowledgeClassificationSchema.nullish(),
    /** True for an entry kept as a record, not as current guidance */
    history_only: z.boolean().nullish(),
    /** Start of the time the entry's content holds true */
    valid_from: Rfc3339TimeSchema.nullish(),
    /** End of the time the entry's content holds true */
    valid_to: Rfc3339TimeSchema.nullish(),
    /** Entries this one replaces */
    supersedes: z.array(z.string()).nullish(),
    /** The capabilities.yaml id the entry is about */
    capability: z.string().nullish(),
    /** Stored state; must agree with the entry's `status` */
    lifecycle: KnowledgeLifecycleSchema.nullish(),
  })
  .passthrough();

export type KnowledgeNG = z.infer<typeof KnowledgeNGSchema>;

/** Open Knowledge Format revision whose field vocabulary this contract implements. */
export const OKF_VERSION = "0.2";

/**
 * KnowledgeEntrySchema — the single knowledge frontmatter contract.
 *
 * Every non-reserved `.md` under the knowledge root carries this block, with
 * `type` required. The field set mirrors FrontmatterBlock in
 * internal/knowledge/okf/frontmatter.go — the two layers had drifted into
 * disagreeing contracts, and this schema is the TypeScript half of the one that
 * replaced them. The optional `ng` mapping is KnowledgeNGSchema.
 *
 * Unknown keys pass through: an OKF consumer tolerates what it does not
 * understand. `created`, `updated` and `superseded` are deleted — `generated`
 * carries the write timestamp and `verified` carries the review history.
 *
 * Schema version: 2.0
 *
 * @see docs/KNOWLEDGE_BASE.md for the contract and the actor convention
 */
export const KnowledgeEntrySchema = z
  .object({
    /** Entry kind. Required; unknown values are accepted for forward compatibility. */
    type: z.string().min(1),
    /** Human-readable title of the knowledge entry */
    title: z.string().min(1).optional(),
    /** One-line summary used in generated index pages */
    description: z.string().optional(),
    /** Optional topic tags for discovery */
    tags: z.array(z.string()).optional(),
    /** Related issue/PR references, e.g. ['#2090', '#2091'] */
    related: z.array(z.string()).optional(),
    /** Repository slugs this entry is scoped to; empty means workspace-wide */
    repos: z.array(z.string()).optional(),
    /** Lifecycle status; absent means DEFAULT_KNOWLEDGE_STATUS */
    status: KnowledgeStatusSchema.optional(),
    /** Reference to the entry that replaces this one (with status=deprecated) */
    superseded_by: z.string().optional(),
    /** Actor that produced this entry, and when */
    generated: ProvenanceSchema.optional(),
    /** Confirmation events on this entry, oldest first */
    verified: z.array(ProvenanceSchema).optional(),
    /** Material this entry was derived from */
    sources: z.array(SourceSchema).optional(),
    /** ISO 8601 datetime past which the entry is no longer current guidance */
    stale_after: z.string().datetime().optional(),
    /** Memory metadata; read it with defaults through effectiveNG */
    ng: KnowledgeNGSchema.nullish(),
  })
  .passthrough();

export type KnowledgeEntry = z.infer<typeof KnowledgeEntrySchema>;

/** An entry's memory metadata with every default applied. */
export interface EffectiveNG {
  memory_type: MemoryType;
  /** Empty when the entry names no area */
  scope: string;
  classification: KnowledgeClassification;
  history_only: boolean;
  valid_from: string | null;
  valid_to: string | null;
  supersedes: string[];
  /** Empty when the entry names no capability */
  capability: string;
  lifecycle: KnowledgeLifecycle;
  /** Unknown keys, as authored */
  [key: string]: unknown;
}

/**
 * Return an entry's memory metadata with every default applied, the counterpart
 * of FrontmatterBlock.EffectiveNG in internal/knowledge/okf/ng.go. Safe on a
 * missing entry and on one without an `ng` block; the entry is not changed.
 */
export function effectiveNG(
  entry: Pick<KnowledgeEntry, "ng" | "status"> | null | undefined
): EffectiveNG {
  const ng = entry?.ng;
  return {
    ...ng,
    memory_type: ng?.memory_type ?? DEFAULT_MEMORY_TYPE,
    scope: ng?.scope ?? "",
    classification: ng?.classification ?? DEFAULT_KNOWLEDGE_CLASSIFICATION,
    history_only: ng?.history_only ?? false,
    valid_from: ng?.valid_from ?? null,
    valid_to: ng?.valid_to ?? null,
    supersedes: [...(ng?.supersedes ?? [])],
    capability: ng?.capability ?? "",
    lifecycle: ng?.lifecycle ?? lifecycleForStatus(entry?.status ?? DEFAULT_KNOWLEDGE_STATUS),
  };
}

/** Lifecycle of an entry that stores none. */
function lifecycleForStatus(status: KnowledgeStatus): KnowledgeLifecycle {
  switch (status) {
    case "draft":
      return "draft";
    case "deprecated":
      return "archived";
    default:
      return "current";
  }
}

/**
 * KnowledgeIndexSchema — validates the auto-generated README index structure.
 *
 * The index groups knowledge entries by category (epics, features) and
 * provides a directory listing for the knowledge base. The categories field
 * uses z.record for forward compatibility with future categories beyond
 * epics/ and features/ (e.g., glossary/, architecture/).
 *
 * Schema version: 1.0
 *
 * @see docs/KNOWLEDGE_BASE.md for knowledge directory structure
 */
export const KnowledgeIndexSchema = z
  .object({
    /** Total number of knowledge entries in the index */
    total_entries: z.number().int().min(0),
    /** ISO 8601 datetime when the index was last generated */
    generated_at: z.string().datetime(),
    /** Entries grouped by category directory */
    categories: z.record(
      z.string(),
      z.array(
        z
          .object({
            /** Issue number for this knowledge entry */
            issue_number: z.number().int().positive(),
            /** Slug portion of the directory name */
            slug: z.string().min(1),
            /** Full directory path relative to workspace root */
            path: z.string().min(1),
            /** Files present in this knowledge directory */
            files: z.array(z.string()),
            /** Optional entry metadata (present when index includes full metadata) */
            entry: KnowledgeEntrySchema.optional(),
          })
          .passthrough()
      )
    ),
  })
  .passthrough();

export type KnowledgeIndex = z.infer<typeof KnowledgeIndexSchema>;

/**
 * RepoTopicTypeSchema — enum of repo-topic knowledge category types.
 *
 * These correspond to flat-file categories under .nightgauge/knowledge/
 * that hold repo-wide reference material (not per-issue entries).
 *
 * - architecture: Cross-issue architectural principles and patterns
 * - glossary: One-file-per-term domain vocabulary definitions
 * - runbook: Operational procedures for recurring tasks
 * - post-mortem: Incident write-ups and retrospective analyses
 */
export const RepoTopicTypeSchema = z.enum(["architecture", "glossary", "runbook", "post-mortem"]);

export type RepoTopicType = z.infer<typeof RepoTopicTypeSchema>;

/**
 * Trust tiers rank an entry by who has confirmed it.
 *
 * The tier is DERIVED from the `verified` log, never declared — an entry
 * cannot assert its own trust. Mirrors the constants and the derivation in
 * internal/knowledge/okf/lifecycle.go.
 */
export const TRUST_HUMAN_REVIEWED = "human-reviewed";
export const TRUST_MACHINE_CONFIRMED = "machine-confirmed";
export const TRUST_UNVERIFIED = "unverified";

export type TrustTier =
  typeof TRUST_HUMAN_REVIEWED | typeof TRUST_MACHINE_CONFIRMED | typeof TRUST_UNVERIFIED;

/**
 * Derive an entry's trust tier from its verification log. The highest tier
 * present wins: one human event outranks any number of machine ones.
 *
 * Actor matching is on the `human:` PREFIX, not a substring. An actor like
 * `feature-dev/human-review-model` is a stage, not a person, and a substring
 * match would silently promote it to the top tier — which would make the
 * "unverified backlog" a maintainer reviews quietly wrong.
 */
export function trustTierOf(entry: Pick<KnowledgeEntry, "verified"> | null | undefined): TrustTier {
  const verified = entry?.verified;
  if (!verified || verified.length === 0) return TRUST_UNVERIFIED;
  for (const event of verified) {
    if (typeof event?.by === "string" && event.by.startsWith("human:") && event.by.length > 6) {
      return TRUST_HUMAN_REVIEWED;
    }
  }
  return TRUST_MACHINE_CONFIRMED;
}

/**
 * Read the trust tier straight out of a markdown file's frontmatter.
 *
 * Deliberately tolerant: a file with no block, an unparseable block, or a
 * block the schema rejects reads as `unverified` rather than throwing. It
 * exists in the base and nothing has confirmed it, which is exactly what that
 * tier means.
 */
export function trustTierOfContent(content: string): TrustTier {
  if (!content.startsWith("---\n") && !content.startsWith("---\r\n")) {
    return TRUST_UNVERIFIED;
  }
  const endIndex = content.indexOf("\n---", 3);
  if (endIndex === -1) return TRUST_UNVERIFIED;

  try {
    // Only the `verified` list matters here, and it is a list of {by, at}
    // mappings — a targeted scan avoids pulling a YAML parser into the
    // extension's synchronous tree-rendering path.
    const block = content.slice(4, endIndex);
    const actors = block.match(/^\s*-\s*by:\s*(\S+)/gm) ?? [];
    if (actors.length === 0) return TRUST_UNVERIFIED;
    for (const line of actors) {
      const by = line.replace(/^\s*-\s*by:\s*/, "").replace(/^["']|["']$/g, "");
      if (by.startsWith("human:") && by.length > 6) return TRUST_HUMAN_REVIEWED;
    }
    return TRUST_MACHINE_CONFIRMED;
  } catch {
    return TRUST_UNVERIFIED;
  }
}
