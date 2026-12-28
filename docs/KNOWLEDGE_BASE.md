# Knowledge Base

This document describes the `.nightgauge/knowledge/` directory system — its
structure, file schemas, naming conventions, configuration flags, and how it
integrates with the pipeline.

> **Implementation source**: All schemas, templates, and slug algorithms in this
> document are derived directly from
> `packages/nightgauge-sdk/src/services/KnowledgeService.ts`.
> The Go side derives the issue-tier `{slug}` in `internal/issueslug`, the same
> function that names the issue's feature branch, so `{N}-{slug}` matches the
> branch's `<prefix>/{N}-{slug}` except when the title opens with its own issue
> number, which the branch drops. Directories are located by their `{N}-`
> prefix, never by recomputing the slug.

---

## Access Policy

Knowledge base operations follow a three-layer access pattern. Each layer is
appropriate for a specific execution context:

| Context                              | Pattern                                      | Rationale                                               |
| ------------------------------------ | -------------------------------------------- | ------------------------------------------------------- |
| VSCode extension commands            | `KnowledgeService` TypeScript class          | Full Node.js environment; typed, Zod-validated          |
| Go binary (CLI / hooks / IPC)        | `nightgauge knowledge *` subcommands         | Deterministic layer; no Node.js dependency              |
| Pipeline skills (Claude Code agents) | `jq` / `cat` for reads; Go binary for writes | Skills run in isolated agent context without SDK access |

**When to use each layer:**

- Use `KnowledgeService` from TypeScript when you are inside the VSCode
  extension or SDK — it provides the richest API with validation.
- Use `nightgauge knowledge scaffold|prune|index` from Go hooks, CI
  scripts, or any context where Node.js is unavailable.
- Use `jq`/`cat` shell-outs **only for reads** inside pipeline skills. Prefer
  `nightgauge knowledge scaffold` for any write operations to keep
  template content consistent across layers.

This policy is intentional — skills run as isolated Claude Code agents without
access to the Node.js SDK. No migration of existing skills from `jq`/`cat` to
the Go binary is required unless a skill needs to write knowledge files.

---

## Overview

The knowledge base is an optional, per-repository directory that stores
persistent context for GitHub issues — specifically the product requirements and
key architectural decisions recorded during pipeline execution.

When enabled, the pipeline automatically scaffolds a directory for each issue as
it is picked up. AI agents and developers can then read and update these files
throughout the lifecycle of an issue.

**Where the scaffold lands, and who creates it.** The **Go pickup path**
(`internal/orchestrator`) creates the scaffold immediately after the issue-pickup
stage completes. Where depends on whether the run's worktree commits its knowledge
base (`nightgauge knowledge tracked`; see
[Git tracking](#adopting-the-knowledge-base-in-an-existing-repository), step 5):

| Repository                  | Knowledge base of a run                         |
| --------------------------- | ----------------------------------------------- |
| Default (knowledge ignored) | The main checkout's `.nightgauge/knowledge/`    |
| Opted in (`!/knowledge/`)   | The run worktree's own `.nightgauge/knowledge/` |

In a default repository git ignores the files, so a copy in the worktree would be
deleted with it (#1205). In an opted-in one `pr-create` commits them to the
issue's branch, and the main checkout stays clean (#4276). The worktree's own
ignore rules decide, not the main checkout's: a worktree whose branch does not
have the opt-in is a default repository.

`knowledge_path` is then stamped into the run's issue context file as an
**absolute** path, because the file is read from more than one working directory.
In an opted-in repository that path is valid only while the worktree exists; after
the merge, the files are in the repository.

**A draft written before pickup (#4393).** `issue-create --with-knowledge` leaves
an untracked draft in the main checkout. A default repository uses it there. In an
opted-in repository pickup moves it into the run's worktree before the scaffold,
unless `knowledge.auto_scaffold` is `false`:

- The draft is the issue's untracked files under `features/{N}-*/` and
  `epics/{N}-*/`, found by issue number. Tracked files and other issues' files are
  not touched, and a file the worktree already has is kept.
- All of them go into the issue's one directory in the worktree. A new one is
  created under `features/`, also for a draft from `epics/`, because `pr-create`
  commits only `features/`.
- A copy is saved first, in
  `<git-common-dir>/nightgauge/pipeline/knowledge-drafts/{N}/`, one numbered
  directory per draft. A retry in a new worktree gets the draft from there. Copies
  are not removed automatically.
- The original is deleted only after the copy is saved and the worktree has the
  files. When a step fails, pickup logs it and continues.

**One knowledge base per run (#2194).** Every `nightgauge knowledge` verb (recall,
scaffold, record-outcome, stamp, render, validate, …) resolves its root by the
same rule, so a verb run from a pipeline worktree reads and writes the tree that
pickup scaffolded. `knowledge tracked` alone judges the checkout it is given.
`knowledge scaffold --json` reports `knowledge_path`, `prd_path` and
`decisions_path` as absolute paths. A stage is handed the directory as
`NIGHTGAUGE_KNOWLEDGE_DIR`; the OpenCode adapter allow-lists it for read and write
and the Claude adapters add it with `--add-dir`.

Sibling repositories, the workspace root, configuration and knowledge telemetry
always resolve from the main checkout, so `knowledge index --cross-repo
--workspace` lists the same entries from both checkouts. `knowledge graduate
--auto` checks out the base branch, which git refuses in a worktree while the main
checkout has it: in an opted-in repository, run it from the main checkout.

**Benefits:**

- Preserves intent and context across pipeline sessions (no conversation history
  required)
- Provides a human-readable audit trail of decisions made during implementation
- Enables future AI agents to load issue-specific context without querying
  GitHub

**Activation:** The knowledge base is **on by default** — product default
`knowledge.enabled: true`, and a repo with no `knowledge:` section at all gets
it. A feature that adds value to a workspace defaults ON; an opt-out exists for
footprint and cost, never to hide value
([ADR-020](decisions/020-value-adding-features-default-on.md)).

Set `knowledge.enabled: false` in your project config to **opt out**. There are
exactly two legitimate reasons to:

- **Repo footprint** — the knowledge base writes files under
  `.nightgauge/knowledge/`. They are ignored by default; a team that commits
  them (step 5 of
  [Adopting the knowledge base](#adopting-the-knowledge-base-in-an-existing-repository))
  grows the tree and its history.
- **Per-run token cost** — recall and enrichment add tokens to every pipeline
  run.

See [Configuration](#configuration).

> **Not the same as epic context.** The per-epic `epic-context-{E}.json`
> accumulator and its forward-injection into sibling sub-issue prompts (#4096,
> see [CONTEXT_ARCHITECTURE.md](CONTEXT_ARCHITECTURE.md#epic-context-e-json)) are
> **independent of this flag** — they are always active for epic sub-issues. The
> `knowledge.enabled` switch gates only the durable PRD/decisions/ADR knowledge
> tree described here.

---

## Information Architecture

This section is the **source of truth** for where a given piece of recorded
context belongs. Read it before deciding whether a new decision goes in `docs/`,
in `.nightgauge/knowledge/`, or in both. A small one-line pointer to this
section lives in the repo-root `AGENTS.md` so AI agents read it first.

### Scope rule (the one rule)

| Tree                     | Stable? | Reader-facing? | Authored by   | Lifetime                   |
| ------------------------ | ------- | -------------- | ------------- | -------------------------- |
| `docs/`                  | Yes     | Yes            | Humans        | Long-lived; survives epics |
| `.nightgauge/knowledge/` | No      | No (agents)    | Pipeline / AI | Per-issue; accretive log   |

- **`docs/`** is **stable, reader-facing, hand-authored** prose that an outside
  contributor can pick up and learn from. Anything in `docs/` should still be
  true a year from now without further edits.
- **`.nightgauge/knowledge/`** is **pipeline-scoped, accretive,
  agent-authored** raw context. Decisions accumulate here as the pipeline
  runs and are only meant to be consumed by the next agent in the chain.

If both rules fire — the decision is reusable AND it was discovered during a
specific issue — the decision is born in `knowledge/` and **graduates** to
`docs/` via the [Graduation Workflow](#graduation-workflow).

### The three KB tiers

The knowledge base has three nested tiers. Pick the smallest tier that still
captures the audience.

| Tier            | Path                                                                                | Holds                                                             |
| --------------- | ----------------------------------------------------------------------------------- | ----------------------------------------------------------------- |
| Issue tier      | `.nightgauge/knowledge/features/{N}-{slug}/`                                        | Per-issue PRD, ADRs, outcomes (this lifecycle only)               |
| Repo-topic tier | `.nightgauge/knowledge/{architecture,glossary,runbooks,post-mortems,observations}/` | Repo-wide reference material the agent built up, and observations |
| Workspace tier  | `.nightgauge/knowledge/{product,cross-repo,architecture}/`                          | Cross-repo material at the workspace root                         |

> `epics/`, `features/`, `architecture/`, `glossary/`, `runbooks/`, and
> `post-mortems/` are all implemented. See
> [Roadmap / Planned Features](#roadmap--planned-features) for what remains.

### Specificity heuristic

Use this checklist to pick a tier. **Anything that would still be true after
the issue is closed and forgotten belongs higher up.**

1. Is the decision tied to a single issue's implementation? → **Issue tier.**
2. Is it a repo-wide pattern other agents will rediscover? → **Repo-topic tier**
   (or graduate to `docs/`).
3. Does it apply across multiple repos in the workspace? → **Workspace tier**
   (or graduate to a cross-cutting `docs/` page).
4. Is it stable, reader-facing, hand-curated? → **`docs/`** via graduation.

#### Worked examples

- **Decision to use SSE over WebSockets for pipeline events** → graduates to
  `docs/ARCHITECTURE.md` (cross-cutting transport choice that any future agent
  needs to know). It is reader-facing and the trade-off is stable.
- **Decision to set `KnowledgePath=null` when the issue body is empty in
  issue-pickup for #2957** → stays in
  `.nightgauge/knowledge/features/2957-*/decisions.md`. The decision is
  scoped to one issue's bug fix and the rationale is best read in context.
- **Convention: all Go CLI subcommands use `--json` for structured output** →
  graduates to `docs/CODE_STANDARDS.md`. It is a reusable pattern that future
  contributors will look up by topic, not by the issue that introduced it.
- **Decision: `nightgauge knowledge graduate` is semi-manual (no
  auto-distillation)** → starts in this issue's `decisions.md`, graduates to
  this `## Graduation Workflow` section once the workflow is exercised on a
  second epic.

---

## Directory Structure

All knowledge files live under `.nightgauge/knowledge/` relative to the
repository root:

```text
{git_root}/.nightgauge/knowledge/
├── index.md                 ← bundle index (generated)
├── log.md                   ← change history (generated)
├── epics/
│   └── {N}-{slug}/
│       ├── PRD.md
│       └── decisions.md
├── features/
│   └── {N}-{slug}/
│       ├── PRD.md
│       └── decisions.md
├── observations/
│   └── {YYYY-MM-DD}[-{N}]-{slug}.md
├── architecture/
│   ├── index.md
│   ├── _template.md
│   └── {slug}.md
├── glossary/
│   ├── index.md
│   ├── _template.md
│   └── {slug}.md
├── runbooks/
│   ├── index.md
│   ├── _template.md
│   └── {slug}.md
└── post-mortems/
    ├── index.md
    ├── _template.md
    └── {slug}.md
```

**Category directories:**

| Directory       | Tier       | Used for                                                        |
| --------------- | ---------- | --------------------------------------------------------------- |
| `epics/`        | Issue      | Issues with the `type:epic` label                               |
| `features/`     | Issue      | All other issues (features, bugs, docs, chores)                 |
| `observations/` | Repo-topic | Append-only records of what was seen during a run               |
| `architecture/` | Repo-topic | Cross-issue architectural principles and patterns (agent notes) |
| `glossary/`     | Repo-topic | One-file-per-term domain vocabulary definitions                 |
| `runbooks/`     | Repo-topic | Operational procedures for recurring maintenance tasks          |
| `post-mortems/` | Repo-topic | Incident write-ups and retrospective analyses                   |

**Issue-tier** entries use `{N}-{slug}/` subdirectories. **Repo-topic** entries
use flat `{slug}.md` files directly inside the category directory. When a new
repo-topic category is first created, `index.md` and `_template.md` are
auto-scaffolded alongside the first entry. **Observations** are flat files too; see
[Recording an observation](#recording-an-observation-knowledge-observe).

### Directory Naming

Each issue gets a single subdirectory named `{issueNumber}-{slug}`:

```text
1673-knowledge-base-schema-doc/
```

The `{slug}` is derived from the issue title using the algorithm described in
[Naming Conventions](#naming-conventions). The number identifies the directory:
pickup, `nightgauge knowledge scaffold` and `KnowledgeService.scaffoldForIssue()`
reuse the one an issue has after it is retitled.

---

## File Schema

Each knowledge directory scaffolds two files on issue pickup:

| File           | Lifecycle                  | Purpose                                       |
| -------------- | -------------------------- | --------------------------------------------- |
| `PRD.md`       | Scaffolded on issue pickup | Product requirements document for the issue   |
| `decisions.md` | Scaffolded on issue pickup | Architectural decision log for implementation |

Both file names are fixed — the directory name provides the issue identity.

The retro stage appends its `## Outcome` block to `decisions.md`. There is no
third file: a former `outcomes.md` fallback split the retro learning loop
across two filenames while `decisions.md` was the only one anything read back.
A missing `decisions.md` is created carrying the frontmatter contract rather
than reported as an error — the outcome is the one durable artifact of a run,
and losing it over a file the binary can create correctly would defeat the
point of recording it.

### PRD.md

The PRD is the **single source of truth** for an issue's requirements. It carries
the product requirements **and** the technical requirements (the embedded "TRD",
in `## Technical Approach`) **and** the quality / non-functional requirements
(the embedded "QRD", in `## Quality & Non-Functional Requirements`). These are
sections, not separate files — splitting them out would create parallel sources
of truth with the same lifetime, audience, and trigger as the PRD. See
[Information Architecture](#information-architecture) for the scope rule that
justifies keeping them inline.

**Template** (produced by `KnowledgeService.renderPrdBody()`, shared by
`generatePRD()` and `regenerateForIssue()`; the Go binary's `generatePRD` emits
the identical section structure):

```markdown
# PRD: #{issueNumber} — {issueTitle}

## Summary

{extracted from issue body ## Summary section, or placeholder comment}

## User Story

{extracted from issue body ## User Story section, or placeholder comment}

## Acceptance Criteria

{extracted from issue body ## Acceptance Criteria section, or placeholder
comment}

## Technical Approach

{embedded TRD — extracted from issue body ## Technical Approach (or legacy

## Technical Notes), or placeholder comment}

## Quality & Non-Functional Requirements

{embedded QRD — extracted from issue body, or placeholder comment}

## Out of Scope

{extracted from issue body ## Out of Scope section, or placeholder comment}

## Status

- [ ] Draft
- [ ] Reviewed
- [ ] Approved
```

**Section extraction:** When scaffolding, `KnowledgeService` extracts content
from standard issue body sections (`## Summary`, `## User Story`,
`## Acceptance Criteria`, `## Technical Approach`, `## Quality & Non-Functional
Requirements`, `## Out of Scope`). For backward compatibility, `## Technical
Approach` also accepts a legacy `## Technical Notes` heading in the issue body so
older issue templates lose no content. If a section is absent, a guided
`<!-- TODO -->` placeholder comment is inserted instead. The Go CLI scaffold path
(`nightgauge knowledge scaffold`) seeds the same section skeleton but fills
only Acceptance Criteria; feature-planning then enriches Technical Approach,
Quality & Non-Functional Requirements, and Out of Scope **in place**.

**Full example** (after feature-planning enrichment):

```markdown
# PRD: #1673 — Define knowledge directory schema and write docs/KNOWLEDGE_BASE.md

## Summary

The knowledge base scaffolding system is fully implemented but has no
documentation. This issue delivers the authoritative schema reference.

## User Story

As a pipeline maintainer, I want an authoritative schema reference so that I can
extend the knowledge base without reverse-engineering the implementation.

## Acceptance Criteria

- [ ] Schema, naming, and config flags documented
- [ ] Template matches `KnowledgeService.renderPrdBody()` output

## Technical Approach

Derive every schema and template in the doc directly from
`KnowledgeService.ts`. No code changes — documentation only. Key files:
`docs/KNOWLEDGE_BASE.md`.

## Quality & Non-Functional Requirements

None beyond the acceptance criteria — documentation-only change. Verified by
markdown lint and a link check.

## Out of Scope

Auto-distillation of decisions and any change to the scaffolding code.

## Status

- [x] Draft
- [ ] Reviewed
- [ ] Approved
```

### decisions.md

The decisions log records architectural choices made during implementation —
what options were considered, what was selected, and why.

**Template** (produced by `KnowledgeService.generateDecisionsTemplate()`):

```markdown
# Decisions: #{issueNumber} — {issueTitle}

## Architecture Decisions

<!-- Record key architectural decisions made during implementation.
     Add one ADR block per decision. -->

## ADR-001: [Decision Title]

**Status**: Proposed
**Context**: [Background and constraints that led to this decision]
**Decision**: [What was decided and why]
**Consequences**: [Expected impact, trade-offs, and follow-up actions]
```

> **Canonical format**: ADR blocks (Status / Context / Decision / Consequences)
> are the canonical `decisions.md` schema. Each architectural decision gets its
> own numbered block (ADR-001, ADR-002, …). An optional summary table at the top
> as a TOC is allowed but not required.

**Full example with a completed entry:**

```markdown
# Decisions: #1673 — Define knowledge directory schema and write docs/KNOWLEDGE_BASE.md

## Architecture Decisions

<!-- Record key architectural decisions made during implementation.
     Add one ADR block per decision. -->

## ADR-001: Doc format

**Status**: Accepted
**Context**: Knowledge files need a structured format for recording decisions. Options were YAML frontmatter or pure Markdown sections.
**Decision**: Use pure Markdown sections — matches existing docs/ formatting and requires no parser.
**Consequences**: No parser required; human and agent readable; structure is enforced by convention only.
```

### The retro outcome block

The retro stage appends this block to `decisions.md` when `knowledge_path` is
set for the issue and outcome recording is enabled (`--record-outcome`, or
auto-enabled because `knowledge_path` was found in the issue context).

**Template:**

```markdown
## Outcome

**Issue**: #{issueNumber}
**Date**: {YYYY-MM-DD}
**Status**: {complete|partial|failed}
**Pipeline Duration**: {optional}
**Token Usage**: {optional}

### What Went Well

{narrative or bullets}

### What Didn't Go Well

{narrative or bullets}

### Lessons Learned

{narrative or bullets}

---
```

**Example:**

```markdown
## Outcome

**Issue**: #890
**Date**: 2026-04-21
**Status**: complete

### What Went Well

- Documentation drift was resolved against the skill files that currently
  drive the pipeline.
- The change remained docs-only and did not require code or schema changes.

### What Didn't Go Well

None — all stages completed successfully.

### Lessons Learned

- Keep `docs/KNOWLEDGE_BASE.md` aligned with skill behavior whenever the
  knowledge pipeline changes.

---
```

Recording an outcome also stamps the entry: a `verified` event from
`process:retro`, and the merged PR as a `sources` entry when `--pr-url` is
given. See [Recording provenance](#recording-provenance-knowledge-stamp).

---

## Frontmatter

Every non-reserved `.md` under the knowledge root carries a YAML frontmatter
block delimited by `---` sentinels. There is **one** contract, shared by the Go
binary (`internal/knowledge/okf`) and the TypeScript SDK
(`KnowledgeEntrySchema`); the two layers had drifted into disagreeing
contracts — repo-topic entries carried `type`/`created`/`tags`/`status`,
issue-tier `PRD.md` and `decisions.md` carried nothing at all, and the SDK
schema's comment claimed knowledge files did not use frontmatter — and this
replaced both.

The field vocabulary is that of the [Open Knowledge Format
v0.2](https://github.com/GoogleCloudPlatform/open-knowledge-format) (Google
Cloud, Apache-2.0). **We adopt the vocabulary, not the reference tooling**: the
spec is v0.2 from a single vendor and already broke compatibility once, three
months after publication. Fields are cheap to carry; tooling is not something to
build around.

### The contract

```yaml
---
type: decisions # required
title: "Decisions: #2090 — Migrate auth"
description: One-line summary used in generated index pages
tags:
  - auth
  - pipeline
related:
  - "#2090"
repos: # workspace-level scope; empty means all repos
  - nightgauge
status: stable # draft | stable | deprecated  (default: stable)
superseded_by: "#2100" # set alongside status: deprecated
generated:
  by: feature-dev/claude-sonnet-5
  at: "2026-09-03T10:00:00Z"
verified:
  - by: process:retro
    at: "2026-09-04T10:00:00Z"
  - by: human:octocat
    at: "2026-09-05T10:00:00Z"
sources:
  - resource: https://github.com/nightgauge/nightgauge/issues/2090
    title: The issue
  - resource: /architecture/go-ts-parity.md
stale_after: "2027-01-01T00:00:00Z"
ng: # optional memory metadata, see below
  memory_type: decision
  scope: nightgauge/auth
---
```

| Field           | Type         | Description                                                                  |
| --------------- | ------------ | ---------------------------------------------------------------------------- |
| `type`          | string       | **Required.** Entry kind. Unknown values are accepted (see tolerance below). |
| `title`         | string       | Human-readable title; falls back to the H1 when absent                       |
| `description`   | string       | One-line summary used in generated `index.md` pages                          |
| `tags`          | string[]     | Topic tags for discovery                                                     |
| `related`       | string[]     | Related issue/PR references (display format, e.g. `"#2090"`)                 |
| `repos`         | string[]     | Repository scope for workspace entries; empty means workspace-wide           |
| `status`        | enum         | `draft`, `stable` or `deprecated`. Absent means `stable`.                    |
| `superseded_by` | string       | Reference to the entry that replaces this one; use with `status: deprecated` |
| `generated`     | provenance   | Actor that produced the entry, and when                                      |
| `verified`      | provenance[] | Confirmation events, oldest first                                            |
| `sources`       | source[]     | Material the entry was derived from: `{resource, title?}`                    |
| `stale_after`   | RFC3339      | Instant past which the entry stops being current guidance                    |
| `ng`            | mapping      | Memory metadata OKF has no field for; see [The `ng:` block](#the-ng-block)   |

`type` is the only required field. Everything else is optional, and unknown
keys are preserved (in `Raw` on the Go side, via `.passthrough()` on the
TypeScript side).

**Consumer tolerance.** Unknown frontmatter keys, unknown `type` values and
missing optional fields never fail parsing. An OKF consumer tolerates what it
does not understand rather than rejecting the entry — and the two layers must
agree on that, or an entry a future producer writes parses in one and fails in
the other.

**`created` and `updated` are deleted, not aliased.** `generated.at` is the
write timestamp — one stamp, not two that drift apart. The lifecycle status
that `deprecated` replaced is likewise rejected outright, with an error naming
the file, so an unmigrated entry surfaces instead of silently ranking as an
unknown status; migrate those to `status: deprecated` alongside
`superseded_by`.

### The `ng:` block

`ng:` is one optional mapping for the memory metadata that OKF has no field for.
Every key in it is optional. Recall [filters](#which-entries-recall-returns) on
`scope`, `classification`, `valid_from`, `valid_to`, `supersedes` and `lifecycle`; nothing
acts on `history_only`, `memory_type` or `capability` yet. `knowledge get` and
`knowledge export` do not filter, so do not use `classification` as access control.

| Key                      | Value                                                                       | Default when absent |
| ------------------------ | --------------------------------------------------------------------------- | ------------------- |
| `memory_type`            | `semantic`, `episodic`, `procedural` or `decision`                          | `semantic`          |
| `scope`                  | Slash path: segments joined by `/`, none of them empty, `.` or `..`         | empty               |
| `classification`         | `public`, `internal`, `confidential` or `restricted`                        | `internal`          |
| `history_only`           | boolean                                                                     | `false`             |
| `valid_from`, `valid_to` | RFC 3339 time, or null                                                      | none                |
| `supersedes`             | List of entry ids                                                           | empty               |
| `capability`             | An id in the workspace's `capabilities.yaml`                                | empty               |
| `lifecycle`              | `draft`, `current`, `superseded`, `invalidated`, `archived` or `tombstoned` | from `status`       |

```yaml
status: deprecated
ng:
  memory_type: decision
  scope: nightgauge/auth
  valid_from: 2027-01-01T00:00:00Z
  valid_to: 2027-06-01T00:00:00Z
  lifecycle: superseded
```

A stored `lifecycle` must agree with the entry's `status` (which is `stable` when
absent). An entry that stores no `lifecycle` gets one from its `status`:

| Stored `lifecycle`                                    | Requires `status` |
| ----------------------------------------------------- | ----------------- |
| `draft`                                               | `draft`           |
| `current`                                             | `stable`          |
| `superseded`, `invalidated`, `archived`, `tombstoned` | `deprecated`      |

| `status`     | Default `lifecycle` |
| ------------ | ------------------- |
| `draft`      | `draft`             |
| `stable`     | `current`           |
| `deprecated` | `archived`          |

An entry with any other `status` defaults to `current`, and storing a `lifecycle` on
it is a mismatch.

`scope` names the area an entry applies to, `history_only` marks one kept as a
record rather than as guidance, `valid_from` and `valid_to` bound when its content
holds true, and `supersedes` lists the entries it replaces, the reverse of
`superseded_by`.

An entry id is the entry's slash path relative to `.nightgauge/knowledge`, for
example `features/42-title/decisions.md`. It has no leading slash and is not an issue
reference. The conformance check looks at neither the form of an id in `supersedes`
nor whether a source exists.

In the workspace knowledge graph each entry is a node, joined to its sources and to
the entries it replaces. An id or a source path that does not resolve is a dangling
edge there, and so is a path to a file git does not track. An `https://` source is
only counted, never checked. No command builds that graph yet.

`stale` and `premise-suspect` are computed states, so they are not valid values.
Recorded times are derived too: never write `recorded_from` or `recorded_to`,
inside the block or at the top level.

A key with the wrong YAML type fails parsing with an error that names it. Unknown
keys in the block are accepted. `knowledge stamp` keeps the order, the values and
the comments inside the block; it writes an alias out as a copy of what it points to.

The Go side reads the block through `FrontmatterBlock.NG`, or `EffectiveNG` for values
with the defaults applied. In TypeScript it is `ng` on `KnowledgeEntrySchema`, and
`effectiveNG(entry)` applies the defaults; parsing adds none, so an update never writes
a value nobody authored. The schema rejects a value outside the first table, and
`KnowledgeService` then reads the entry as having no metadata and refuses to update
it. Four checks belong to `knowledge validate --conformance` alone: `lifecycle`
against `status`, a `valid_to` before `valid_from`, an authored `recorded_*` time and
an undefined `capability`.

`internal/knowledge/testdata/ng/contract.json` lists the keys, the values and the
expected defaults. A Go and a TypeScript test both read it, so change it together with
both sides.

### The actor convention

`generated.by` and every `verified[].by` is an actor string in one of three
forms:

| Form                   | Meaning                      | Example                            |
| ---------------------- | ---------------------------- | ---------------------------------- |
| `<producer>/<version>` | An agent stage and its model | `feature-planning/claude-sonnet-5` |
| `human:<id>`           | A person                     | `human:octocat`                    |
| `process:<id>`         | A deterministic writer       | `process:retro`                    |

Validated against `^([a-z0-9._-]+/[A-Za-z0-9._-]+|human:\S+|process:\S+)$` in
both layers (`okf.ValidActor` / `ActorSchema`).

**Actor strings are constructed, never quoted.** The binary builds them from
the stage name and served model it reads out of the pipeline context file
(`okf.StageActor`), or from a fixed process name (`okf.ProcessActor`). A value
is never taken from model output or issue text — otherwise an entry could claim
any provenance it liked, and the trust tier built on top of it would be
worthless.

### Which stage stamps what

| Stage                | Writes                                   | Field       | Actor                                                                     |
| -------------------- | ---------------------------------------- | ----------- | ------------------------------------------------------------------------- |
| `knowledge scaffold` | `PRD.md`, `decisions.md`                 | `generated` | `process:knowledge-scaffold`                                              |
| `feature-planning`   | both, after enrichment                   | `generated` | `<stage>/<dispatched-model>`                                              |
| `feature-dev`        | `decisions.md`, **only when it changed** | `generated` | `<stage>/<dispatched-model>`                                              |
| `retro`              | `decisions.md`                           | `verified`  | `process:retro`                                                           |
| `knowledge graduate` | the source entry                         | `verified`  | `process:knowledge-graduate`                                              |
| `knowledge observe`  | a new `observations/` entry              | `generated` | `<stage>/<dispatched-model>` in a stage, else `process:knowledge-observe` |

A stage records its own provenance with `knowledge stamp --stage
"$NIGHTGAUGE_STAGE"`. The binary reads `NIGHTGAUGE_DISPATCH_MODEL` — which the
adapters export alongside `NIGHTGAUGE_STAGE` — and builds the actor itself, so
no model-authored string can become a provenance claim. Without that variable
the stamp **fails** rather than guessing: a provenance nobody can check is
worse than none.

That variable is the model the stage was **dispatched** to run on. The _served_
model is only observable after the stage exits, so it cannot be an input to a
stamp the stage itself makes.

**feature-dev's stamp is conditional.** That stage reads the knowledge base far
more often than it writes to it — its knowledge phase has no write site at all
— so it stamps only when a checksum taken before implementation differs
afterwards. `generated.by` names the actor that _produced_ the entry; stamping
unconditionally would attribute planning's work to feature-dev and reset a
provenance chain nobody asked to change.

`.index.json` carries `trust_tier`, `generated`, `status` and `stale_after` per
entry (schema 2), and the VS Code knowledge tree shows the tier on each row
with a distinct icon for `unverified` plus an "unverified only" filter. The
tree derives the tier from the file's frontmatter rather than from
`.index.json`, because that index is only rebuilt by a manual `knowledge
reindex` and would show a tier that stopped being true the moment a stage
stamped the entry.

### Lifecycle and trust tier

The base exists to make each run better than the last. Feeding a planning stage
a deprecated decision or an expired runbook makes the next run _worse_, and
silently. The lifecycle fields turn provenance from a label into behaviour.

**Trust tier is derived, never declared.** An entry cannot assert its own tier;
it is read off the `verified` log:

| Tier                | Derived when                                        |
| ------------------- | --------------------------------------------------- |
| `human-reviewed`    | Any `verified[].by` starts with `human:`            |
| `machine-confirmed` | At least one `verified` event, none of them human   |
| `unverified`        | `verified` is empty — a draft nothing has confirmed |

The highest tier present wins. Matching is on the `human:` **prefix**, not a
substring: an actor like `feature-dev/human-review-model` is a stage, not a
person, and a substring match would silently promote it to the top tier.

**Recall ranks on it.** The final score is BM25 × a lifecycle multiplier
composed from the tier, `status` and `stale_after` — see
[GO_BINARY.md § knowledge recall](GO_BINARY.md#knowledge-recall) for the
factors and the config keys. Every hit carries `trust_tier`, `status`, `stale`
and `lifecycle_multiplier` in `--json`, so the ranking explains itself instead
of being magic.

#### Which entries recall returns

`knowledge recall` first leaves out the entries that the query may not see, and then ranks
the rest. An entry that is left out has no effect on the hits, their scores or any count.

- **Without `--as-of`** recall returns what holds now. It leaves out an entry whose
  `ng.lifecycle` is `superseded`, `invalidated` or `tombstoned`, an entry that another entry
  names in `ng.supersedes`, and an entry whose `valid_from` is in the future or whose
  `valid_to` has passed. `status: deprecated` alone does not remove an entry; it only lowers
  its score.
- **`--as-of T`** returns what was known at T: an entry recorded at or before T and valid at
  T, unless an entry recorded at or before T names it in `ng.supersedes`. An absent
  `valid_from` or `valid_to` is an open bound. An entry is valid at exactly `valid_from` and
  no longer at exactly `valid_to`. The stored lifecycle is not used, except that
  a `tombstoned` entry is never returned. The text searched is always the present text.
- **`--namespace P`** returns entries whose `ng.scope` is P or starts with P and a `/`. An
  entry without a scope is in no namespace.
- **`--classification-max C`** returns entries at or below C, in the order `public`,
  `internal`, `confidential`, `restricted`. The default is `confidential`, so a `restricted`
  entry is returned only when asked for by name. An unknown classification, or frontmatter
  that does not parse, counts as `restricted`. An entry above C does not supersede anything
  in that query, because that would show that it exists.

**Recorded time** is never authored. It is the committer date of the commit that added the
entry's file, when git tracks it, and `generated.at` otherwise. An entry with neither counts
as always recorded. Rebasing a commit or renaming a file moves the date.

An id in `ng.supersedes` names an entry of the same knowledge base, so an entry cannot
supersede one in another repository. A time that is not RFC 3339 counts as absent.

Knowledge search and Related Decisions in VS Code use these rules without any flags. The limit of 200 files for a
sibling repository or the workspace categories counts files before the filters apply, so at
that limit an entry that is left out can still take the place of another.

#### Token budgets and metrics

**Recall can fit a token budget.** `nightgauge knowledge recall "<query>" --budget-tokens 800`
prints short cards for the best entries and never more than the budget. A card has the
entry's id, title, description and state, and no body text. When a card is not enough,
`nightgauge knowledge get <id>` prints that one entry. See
[GO_BINARY.md § Cards within a token budget](GO_BINARY.md#cards-within-a-token-budget).

**Metrics report it.** `nightgauge knowledge metrics` emits
`trust_distribution` (how much of the base anything has confirmed),
`expired_entries` and `deprecated_entries`.

Those are distinct from `untouched_entries`, which carried the word "stale" in
its name until both existed. "Untouched" is a **read-side proxy** — nobody has
looked at the entry lately — while expired and deprecated are claims the
**content makes about itself**. An entry can be heavily read and years out of
date, or freshly written and never opened; conflating the two was exactly what
the old name invited, so the two are now named apart.

### The bundle index: `index.md` and `log.md`

`nightgauge knowledge index` writes the two files every Open Knowledge Format
consumer reads first. Without them a bundle is a folder of loose files.

`index.md` sits at the knowledge root and in each category directory:

```markdown
---
type: index
title: Knowledge Base
description: 12 entries across 3 categories
status: stable
generated:
  by: process:knowledge-index
  at: "2026-09-03T10:00:00Z"
okf_version: "0.2"
---

# Features

- [PRD: #42 — Add photo upload](/features/42-add-photo-upload/PRD.md) - Users can attach images to a report.
```

Titles and descriptions come from the entry's frontmatter, falling back to its
first H1 and first prose paragraph. That is what makes the index a
progressive-disclosure entry point — the cheapest page first — which a table of
issue numbers and filenames could not support.

The output is deterministic. The previous implementation iterated a Go map, so
the same tree produced a different section order on every run and every
regeneration read as a diff.

`log.md` is the change history, derived from the telemetry event stream:
newest-date-first `## YYYY-MM-DD` headings with one bullet per scaffold, write,
graduate and prune event. Reads and recalls are excluded — a log dominated by
"someone searched" says nothing about how the knowledge got there. It is
written best-effort: it renders data that is already queryable through
`knowledge telemetry` and `knowledge metrics`, so a missing event stream must
never fail the index the pipeline depends on.

**`README.md` is gone from the knowledge root.** It is not a filename an OKF
bundle root can also use, and it had no single owner — the index verb wrote one
and the category scaffolder wrote another. Giving the file one owner also
closes the untracked-index worktree-reclamation footgun recorded in
[docs/TROUBLESHOOTING.md](TROUBLESHOOTING.md).

#### Reserved names

`index.md`, `log.md`, `README.md` and `_template.md` carry no entry
frontmatter. Every walker skips them: the metadata index, the recall corpus,
the conformance check, the PR-body renderer, and the cross-repo and workspace
scans.

There is exactly one definition of that set. Five separate `!= "README.md"`
filters used to disagree about it, which is why `_template.md` leaked into
three scan results as though it were an entry. `README.md` stays reserved so a
base written by an older binary does not suddenly index its old table of
contents.

### Conformance: enforcing the contract

A contract that is not enforced drifts back into two contracts within a month.
`nightgauge knowledge validate --conformance` is the single place that keeps
every writer honest, including model-driven stages. It starts from the criterion
an external Open Knowledge Format consumer would apply: **every
non-reserved `.md` under the knowledge root must carry a parseable frontmatter
block with a non-empty `type`.**

Reserved names are skipped — `index.md`, `log.md`, `README.md` and
`_template.md` are navigation and template files, read structurally rather than
as knowledge. Directories beginning with `.` hold derived state, not entries.

On top of that criterion, the check holds [the `ng:` block](#the-ng-block) to its
listed values. The reason codes:

| Reason                         | Meaning                                                                      |
| ------------------------------ | ---------------------------------------------------------------------------- |
| `no_frontmatter`               | The file opens with no `---` block at all                                    |
| `unparseable_frontmatter`      | Malformed YAML, a missing closing sentinel, a wrong type or a deleted status |
| `missing_type`                 | A parseable block whose `type` is absent or empty                            |
| `ng_recorded_time`             | `recorded_from` or `recorded_to` is authored, in `ng:` or at the top level   |
| `ng_unknown_value`             | `memory_type`, `classification` or `lifecycle` is not a listed value         |
| `ng_invalid_scope`             | `scope` is not a slash path                                                  |
| `ng_invalid_time`              | `valid_from` or `valid_to` is not RFC 3339; a bare date is not               |
| `ng_inverted_validity`         | `valid_to` is before `valid_from`                                            |
| `ng_lifecycle_status_mismatch` | The stored `lifecycle` requires another `status` than the entry has          |
| `ng_unknown_capability`        | `capabilities.yaml` does not define `capability`, or does not load           |

Each `ng_*` violation names the key, in `key` under `--json` and in the detail
otherwise, and one entry can have several. `capability` is checked against the
`capabilities.yaml` at the root of the checkout that holds the knowledge base, and
not at all when that file does not exist.

**Tolerance is deliberate.** Unknown keys, unknown `type` values and missing
optional fields are never violations — the check and the parser have to agree
about what the contract is, or an entry a future producer writes fails in one
and passes in the other. An authored recorded time is the one key the check
rejects by name, because only a derivation may produce it.

```bash
# Sweep the whole base
nightgauge knowledge validate --conformance
nightgauge knowledge validate --conformance --json

# Migrate a base written before the contract existed
nightgauge knowledge validate --conformance --fix

# Per-issue: decisions population AND conformance for that issue's directory
nightgauge knowledge validate 42
```

`--fix` stamps a `type` inferred from the entry's path and
`generated.by: process:knowledge-migrate` onto every entry reported as
`no_frontmatter` or `missing_type`, leaving the body and any existing frontmatter
untouched. An entry whose block cannot be **parsed** is reported rather than
rewritten: repairing malformed YAML is not something to guess at, and a leftover
deleted status value needs a human decision about what replaced it. The same goes
for an entry that only has `ng_*` violations. An entry that cannot be stamped is
named on stderr as `Not migrated`, and the rest are still migrated.

#### Where it is enforced

The check runs **before every merge**, on the issue's own knowledge directory:

- the deterministic pr-merge runner (`internal/orchestrator/stages/prmerge.go`)
  punts with `knowledge-non-conformant` instead of merging;
- the pr-merge skill's Phase 6 include applies the same gate on the fallback
  path.

Both are needed. The deterministic runner is the **default** path — the skill
is reached only when that runner punts — so a gate living only in the skill
would be unenforced on every normal run.

**The gate is scoped to one issue's directory on purpose.** The knowledge base
is local, gitignored, per-machine state, so a stale entry belonging to an
unrelated issue must never block someone's merge. The whole-base sweep is the
standalone audit form.

### Recording provenance: `knowledge stamp`

`nightgauge knowledge stamp <path>` is the **only** way to change the provenance
fields of an existing entry. Skills and stages call it instead of editing frontmatter with `sed` or
a heredoc, so every value that lands in the base has been through the same
validation — an entry can never claim a provenance the binary did not
construct.

```bash
nightgauge knowledge stamp features/42-photo-upload/PRD.md \
  --generated-by feature-planning/claude-sonnet-5 \
  --source https://github.com/nightgauge/nightgauge/issues/42
```

| Flag             | Effect                                               |
| ---------------- | ---------------------------------------------------- |
| `--generated-by` | Replaces `generated` with this actor, stamped at now |
| `--verified-by`  | Appends a `verified` event                           |
| `--source`       | Appends to `sources`; repeatable                     |
| `--status`       | Sets `status` (`draft`, `stable`, `deprecated`)      |
| `--stale-after`  | Sets `stale_after` (RFC3339)                         |
| `--json`         | Prints the merged block and whether anything changed |

**The body is never touched.** The file is split, only the block is rebuilt,
and the two are re-joined.

**Merge rules**, which are what make the verb idempotent:

- `generated` is **replaced**. It names the last producer; it is not a log.
- `verified` appends only when no existing event has the same actor.
  De-duplication is on the actor **alone** — `at` differs on every run, so a
  `by`+`at` key would append forever and make retro non-idempotent.
- `sources` appends only when no existing entry has the same resource.
- Setting `status` leaves a stored `ng.lifecycle` as it is. Edit the two together,
  or the entry fails with `ng_lifecycle_status_mismatch`.
- `status` and `stale_after` are set only when the flag is passed. An omitted
  flag leaves the value alone; nothing is ever cleared.

**Input containment.** `<path>` must resolve inside `.nightgauge/knowledge/`.
Every other knowledge verb derives its path internally from an issue number or
a slug, so this is the first that could be pointed at an arbitrary file;
without the check, `knowledge stamp ../../../.zshrc --status stable` would
prepend a YAML block to a shell config. A `--source` is an `https://` URL
without a user name or password, a bundle-absolute path beginning with `/`, or a repository-relative path that
resolves inside the repository after cleaning and symlink evaluation — a
symlink pointing out of the tree is rejected. A rejected stamp writes nothing.

### Recording an observation: `knowledge observe`

`nightgauge knowledge observe` writes one new entry to `observations/` with the body
from standard input:

```bash
echo "The suite needs Docker running." | nightgauge knowledge observe \
  --title "Integration tests need Docker" --issue 42
```

An observation is an episodic memory: a record of what was seen at one time, not
guidance. Put a decision in the issue's `decisions.md`, and lasting reference material
in a repo-topic entry.

- **Append-only.** The command never changes an existing entry, and a second write to
  the same path fails.
- **Provenance is not an input.** The binary builds `generated.by`: the stage's actor
  inside a pipeline stage, and `process:knowledge-observe` elsewhere. No flag sets an
  actor, a verification or a classification, and frontmatter in the title or body is
  stored as text.
- **It has no `status`.** The record is finished, so it is not a draft. Its trust tier is
  `unverified`, which lowers its recall score.
- **Recall finds it** under the location `local`, with the kind `observation`. The issue
  number is in `related`, not in the hit.

In a repository that commits its knowledge base, `pr-create` commits only the issue's own
directory under `features/`. Commit an observation yourself before the worktree is
removed.

See [GO_BINARY.md](GO_BINARY.md) for the flags and exit codes.

### The two automatic verification points

Two moments in the lifecycle append a `verified` event without anyone asking:

| Moment                             | Actor                        | What it means                                                            |
| ---------------------------------- | ---------------------------- | ------------------------------------------------------------------------ |
| `knowledge record-outcome` (retro) | `process:retro`              | Retro runs after the PR merged, so these decisions survived a real merge |
| `knowledge graduate`               | `process:knowledge-graduate` | The decision was distilled into `docs/` and opened as a graduation PR    |

Graduation deliberately does **not** stamp `human:<login>`. The graduation PR
opens with an unchecked reviewer checklist — the review is what the PR is
_for_, so at that moment no person has reviewed anything. Stamping a human
actor there would be a vacuous assertion in the one field whose entire value is
that a person really looked. An operator who did review the ADR records that
deliberately:

```bash
nightgauge knowledge graduate 42 --section docs/ARCHITECTURE.md#sse \
  --adr ADR-001 --verified-by human:octocat
```

### What the scaffold stamps

Every scaffold path — issue-tier `PRD.md` and `decisions.md`, repo-topic
templates, and the workspace scaffolder — writes the block through one
renderer (`okf.ScaffoldFrontmatter` / `scaffoldFrontmatter`), stamping:

```yaml
---
type: prd
title: "PRD: #2090 — Migrate auth"
status: draft
generated:
  by: process:knowledge-scaffold
  at: "2026-09-03T10:00:00Z"
---
```

Scaffolded content is a template nobody has reviewed, so it starts as a
`draft`. A stage or a person promotes it later.

Frontmatter is metadata, never substance: the boilerplate check behind
`knowledge prune` strips the block before measuring content, so a scaffolded
but untouched directory stays prunable.

### Title line convention

Both file types use a consistent H1 title format:

| File           | Title format                                 |
| -------------- | -------------------------------------------- |
| `PRD.md`       | `# PRD: #{issueNumber} — {issueTitle}`       |
| `decisions.md` | `# Decisions: #{issueNumber} — {issueTitle}` |

The em dash (`—`) separator is part of the template — use it verbatim.

### Expected top-level sections (H2)

**PRD.md** sections (in order):

1. `## Summary`
2. `## User Story`
3. `## Acceptance Criteria`
4. `## Technical Approach` (embedded TRD)
5. `## Quality & Non-Functional Requirements` (embedded QRD)
6. `## Out of Scope`
7. `## Status`

**decisions.md** sections:

1. `## Architecture Decisions` (required header)
2. `## ADR-001: [Title]`, `## ADR-002: [Title]`, … (one block per decision)

---

## Exporting a portable bundle

Wiki-links stay the **authoring** syntax: they are terse, and they survive a
file move. They are also readable by no consumer we did not write, so an Open
Knowledge Format reader sees nodes and no edges.

`nightgauge knowledge export --okf <dir>` closes that gap without changing how
anyone writes:

```bash
nightgauge knowledge export --okf /tmp/okf-out
```

Every `[[wiki-link]]` in an entry **body** becomes a bundle-absolute markdown
link — `[#1234](/features/1234-widget/decisions.md#adr-001)` — so the bundle
can be handed to a customer, another agent framework, or a graph viewer with no
translation layer and no Nightgauge dependency.

| Authoring form          | Exported as                                   |
| ----------------------- | --------------------------------------------- |
| `[[#1234]]`             | `[#1234](/features/1234-widget/decisions.md)` |
| `[[#1234#adr-001]]`     | `[#1234 § adr-001](/…/decisions.md#adr-001)`  |
| `[[topic:ring-buffer]]` | `[ring-buffer](/glossary/ring-buffer.md)`     |
| `[[architecture:slug]]` | `[slug](/architecture/slug.md)`               |
| `[[PRD]]` (sibling)     | `[PRD](/features/1234-widget/PRD.md)`         |

**An issue-ref resolves to a file, not a directory.** `[[#1234]]` names an
issue, and an issue is a directory — but a directory renders no edge in any
consumer, so the export picks the entry a reader following that link actually
wants: `decisions.md`, then `PRD.md`, then the first entry alphabetically.

**Frontmatter is not rewritten.** It is a machine contract; the export resolves
the body and re-attaches the original block byte for byte.

**Reserved files are copied verbatim.** `index.md` and `log.md` are navigation,
and their links are already bundle-absolute.

**Code spans are left alone.** An entry that documents the wiki-link syntax
keeps its examples — rewriting them would turn documentation into a lie.

### Degradation and containment

A link the exporter cannot resolve degrades to its **display text** with a
warning on stderr. It is never dropped silently, and the exported bundle
carries no `[[` outside a code example.

That is deliberately different from `knowledge render`, which keeps an
unresolvable link as literal `[[...]]`. Brackets are a visible "fix me" for a
human reading the base in place; in an exported bundle they are noise a
consumer cannot act on. The two renderers coexist rather than one becoming a
flag on the other.

A resolution whose cleaned path leaves the bundle root is **rejected**, and so
is one that gets there through a symlink. The authoring resolver joins link
text onto a directory with no such check, so `[[../../../../secrets]]` renders
a working link whenever that file exists — in a bundle whose entire purpose is
to be handed to someone else, that is a way to smuggle a pointer, or file
content, out of the tree.

`[[repo:path]]` names a file in a sibling repository. It is outside the bundle
by definition, so it degrades rather than being rewritten into a link that
cannot resolve.

The export directory must not be inside the knowledge root — exporting a bundle
into itself would make the walk consume its own output — and the result is
checked with `knowledge validate --conformance` before the command exits, so a
bundle that would fail an external consumer's own check fails here first. So does
an entry with an `ng_*` violation.

## Wiki-Link Format

Knowledge files may reference other issues or documents using wiki-link syntax.
The runtime resolver (`wikiLinkResolver.ts` / `internal/knowledge/wikilinks.go`)
rewrites these to standard Markdown links when rendering.

### Supported syntaxes

```text
[[relative/path]]         — File relative to the knowledge directory or the containing file
[[#NNNN]]                 — Issue-number reference: scans knowledge/features/ and knowledge/epics/
[[#NNNN#anchor]]          — Same as above with a section anchor (e.g. [[#2090#decisions]])
[[topic:glossary-term]]   — Glossary lookup: resolves to knowledge/glossary/{term}.md
[[product:slug]]          — Workspace product entry: resolves to knowledge/product/{slug}.md
[[cross-repo:slug]]       — Workspace cross-repo entry: resolves to knowledge/cross-repo/{slug}.md
[[architecture:slug]]     — Workspace architecture entry: resolves to knowledge/architecture/{slug}.md
[[repo-name:path]]        — Cross-repo link (TypeScript layer only; requires workspaceConfig)
```

### Resolution order

The resolver dispatches in this order (important: `topic:` is checked before
cross-repo to avoid misrouting):

1. `[[#NNNN]]` / `[[#NNNN#anchor]]` — issue-number scan
2. `[[topic:term]]` — glossary lookup
3. `[[product:slug]]`, `[[cross-repo:slug]]`, `[[architecture:slug]]` — workspace namespaces
4. `[[repo-name:path]]` — cross-repo (TypeScript only)
5. `[[relative/path]]` — local file resolution

### Broken link behavior

Unresolvable links are kept as-is (`[[...]]`) in the rendered output. A warning
is emitted to the pipeline log (not an error — broken links are non-blocking).

### Rendering via CLI

Use `nightgauge knowledge render <path>` to render a knowledge file with
wiki-links resolved to standard Markdown:

```bash
nightgauge knowledge render .nightgauge/knowledge/features/2959-kb-v2/decisions.md
```

Rendered output goes to stdout; warnings go to stderr.

### Display text rules

| Syntax                  | Display text           |
| ----------------------- | ---------------------- |
| `[[#NNNN]]`             | `#NNNN`                |
| `[[#NNNN#anchor]]`      | `#NNNN § anchor`       |
| `[[topic:term]]`        | `term`                 |
| `[[product:slug]]`      | `slug`                 |
| `[[cross-repo:slug]]`   | `slug`                 |
| `[[architecture:slug]]` | `slug`                 |
| `[[repo:path]]`         | `repo:basename`        |
| `[[relative/path]]`     | basename without `.md` |

---

## Roadmap / Planned Features

The items below are intentionally consolidated here so readers can distinguish
implemented behavior from planned behavior.

- **IMPLEMENTED** (#2960): Repo-topic categories `architecture/`, `glossary/`,
  `runbooks/`, and `post-mortems/` — scaffolded via `nightgauge knowledge new <type> <slug>`
  or `KnowledgeService.createRepoTopicEntry(type, slug)`. Each category uses flat
  `{slug}.md` files (no issue-number prefix). First entry auto-creates `README.md`
  and `_template.md` for the category.
- **NOT YET IMPLEMENTED**: `conversations/` subdirectory in the per-issue knowledge tree.
- **IMPLEMENTED** (#2963): Workspace-level KB auto-scaffold — three-category
  tree (`product/`, `cross-repo/`, `architecture/`) seeded via
  `nightgauge knowledge workspace-init`, auto-run at issue-pickup when
  `knowledge.workspace_scoped=true` (default) and git does not track the
  knowledge base at the workspace root. Wiki-link namespaces
  `[[product:x]]`, `[[cross-repo:x]]`, `[[architecture:x]]` resolve to the
  seeded entries.
- **NOT YET IMPLEMENTED**: Auto-frontmatter injection in `scaffoldForIssue`
  templates — frontmatter is opt-in/additive.
- **NOT YET IMPLEMENTED**: VSCode extension tree view for repo-topic categories
  (`architecture/`, `glossary/`, `runbooks/`, `post-mortems/`).

---

## Naming Conventions

### File names

Both file names are fixed — do not rename them:

| File         | Name (exact, case-sensitive) |
| ------------ | ---------------------------- |
| PRD          | `PRD.md`                     |
| Decision log | `decisions.md`               |

### Directory name

Each issue directory is named `{issueNumber}-{slug}` where:

- `{issueNumber}` is the GitHub issue number (integer)
- `{slug}` is derived from the issue title using the slug algorithm below

### Slug algorithm

The slug is generated by `KnowledgeService.generateSlug(title)`:

```text
1. Lowercase the full title string
2. Replace every run of non-alphanumeric characters ([^a-z0-9]+) with a hyphen
3. Strip any leading or trailing hyphens
4. Truncate to 50 characters
5. Strip any trailing hyphen left by the truncation
```

**Examples:**

| Issue title                                              | Generated slug                               |
| -------------------------------------------------------- | -------------------------------------------- |
| `Define knowledge directory schema`                      | `define-knowledge-directory-schema`          |
| `Fix: broken link in README!`                            | `fix-broken-link-in-readme`                  |
| `[Epic] Q3 Refactor — Multi-repo workspace improvements` | `epic-q3-refactor-multi-repo-workspace-impr` |

### Slug truncation

The slug algorithm truncates output to **50 characters**. This practical limit
ensures directory names remain manageable across different filesystems and tools.

When an issue title's slug exceeds 50 characters, it is silently truncated to
the first 50 characters. Two issues with titles that differ only after character
50 will generate identical slugs.

**The issue number prefix (`{issueNumber}-`) prevents collisions:**

| Issue # | Title                                                    | Slug (50-char limit)             |
| ------- | -------------------------------------------------------- | -------------------------------- |
| 1001    | `Define knowledge base directory schema and write docs`  | `define-knowledge-base-director` |
| 2500    | `Define knowledge base directory structure for features` | `define-knowledge-base-director` |

Despite identical slugs after truncation, the full directory names remain unique:

```text
1001-define-knowledge-base-director/
2500-define-knowledge-base-director/
```

**Implementation source**: `KnowledgeService.generateSlug()` in
`packages/nightgauge-sdk/src/services/KnowledgeService.ts`

### Category directories

| Condition                   | Category directory |
| --------------------------- | ------------------ |
| Issue has `type:epic` label | `epics/`           |
| All other issues            | `features/`        |

---

## Graduation Workflow

Graduation is the manual ritual for moving a distilled, cross-cutting decision
out of a per-issue `decisions.md` and into `docs/`. It is **retro-triggered and
human-judged** — the pipeline never auto-distills. See
[Information Architecture](#information-architecture) for the scope rule.

### When to graduate (identifying candidates)

During the `retro` stage, the reviewer reads `decisions.md` and flags any ADR
block that passes **all three** of these tests:

1. **Cross-cutting** — the decision applies beyond this single issue.
2. **Stable** — the rationale will still hold a year from now.
3. **Reader-facing** — an outside contributor would benefit from finding it
   under `docs/` by topic, not by the issue number that introduced it.

ADR blocks that fail any test stay in `decisions.md` and rely on
`nightgauge knowledge index` for discoverability.

### Where to land it

Pick the destination by category of the decision:

| Decision category                           | Destination                                              |
| ------------------------------------------- | -------------------------------------------------------- |
| System architecture / transport / data flow | `docs/ARCHITECTURE.md`                                   |
| Coding convention / style / pattern         | `docs/CODE_STANDARDS.md`                                 |
| Cross-repo integration pattern              | `docs/INTEGRATION_PATTERNS.md` or the topic-specific doc |
| Operational runbook / incident response     | `docs/HEALTH_MONITORING.md` or the relevant runbook page |
| Security posture                            | `standards/security.md`                                  |
| Process / workflow                          | `docs/GIT_WORKFLOW.md` or the relevant workflow doc      |

If no existing `docs/` page fits, create a new topic file under `docs/` rather
than stretching an unrelated one.

### Bidirectional backlink format

Graduation always writes **two** HTML comments — invisible in rendered Markdown,
greppable in source. They are idempotent markers that anchor the source to the
destination and back.

**In `decisions.md` (written by the CLI, under the source ADR heading):**

```markdown
## ADR-002: Use SSE over WebSockets

<!-- graduated-to: docs/ARCHITECTURE.md#sse-pipeline-events -->

**Status**: Accepted
...
```

**In the `docs/` destination (pasted by the human during distillation):**

```markdown
## SSE pipeline events

<!-- graduated-from: .nightgauge/knowledge/features/1234-foo/decisions.md#adr-002 -->

Distilled prose explaining SSE over WebSockets, with the rationale rewritten for
a long-lived audience ...
```

Comments are the link — the CLI will not overwrite rendered content. This keeps
graduation reversible and lets `grep -r "graduated-from"` audit coverage.

### CLI ritual

Graduation is delivered as two modes of the `nightgauge knowledge graduate`
command:

- **Auto-mode** (`--auto`, the default ritual) — selects a candidate from the
  ranked list produced by `knowledge graduate-candidates`, creates a branch,
  appends the verbatim Decision block to the destination doc, writes both
  marker comments, commits, pushes, opens a PR, applies the three default
  labels, and adds the PR to the project board with `Status=Ready`. The
  reviewer's job becomes "polish the prose in the PR" rather than "perform
  the ritual by hand."
- **Manual override** (no `--auto`) — the legacy ad-hoc path; prints the
  source ADR, writes the source-side backlink, and opens `$EDITOR` on the
  target doc so a human pastes the graduated-from marker and writes
  distilled prose.

#### Auto-mode (recommended)

```bash
# Graduate the top-scoring candidate
nightgauge knowledge graduate 1234 --auto

# Pick a specific candidate by index
nightgauge knowledge graduate 1234 --auto --adr-index 2

# Preview without making changes
nightgauge knowledge graduate 1234 --auto --dry-run --json

# Open one PR per qualifying candidate
nightgauge knowledge graduate 1234 --auto --all-candidates
```

Auto-mode is **idempotent**: re-running on an ADR whose `<!-- graduated-to: -->`
marker is already present returns `status: already_graduated` with the
existing open PR URL (or no PR when the prior PR was merged) without
creating any new artifacts.

When two or more candidates share the top score and no `--adr-index` is
provided, the command exits non-zero with `status: tie_unresolved` and
prints the tied indexes so the reviewer can pick one explicitly.

The verbatim Decision block is copied as-is into the destination doc — the
deterministic Go path never invokes an LLM. Reviewer polish happens in the
PR.

#### Manual override

```bash
nightgauge knowledge graduate 1234 \
  --section docs/ARCHITECTURE.md#sse-pipeline-events \
  --adr ADR-002
```

The command:

1. Prints the source ADR block to stdout so the human can copy distilled prose
   from it.
2. Writes the `<!-- graduated-to: ... -->` backlink under the ADR heading in
   `decisions.md` (idempotent — safe to re-run).
3. Opens `$EDITOR` on the target `docs/` file (or prints the path if `$EDITOR`
   is unset) so the human pastes the `<!-- graduated-from: ... -->` comment and
   writes the distilled prose.

Pass `--json` for a machine-readable output (skips the editor launch) — useful
when scripting bulk graduation reviews.

---

## Configuration

The knowledge base is controlled by flags in `.nightgauge/config.yaml`:

| Key                             | Type    | Default | Description                                                                                                          |
| ------------------------------- | ------- | ------- | -------------------------------------------------------------------------------------------------------------------- |
| `knowledge.enabled`             | boolean | `true`  | Master switch. **Absent means on.** Set `false` to opt out — see below.                                              |
| `knowledge.auto_scaffold`       | boolean | `true`  | When `true`, scaffold automatically on issue pickup. Requires `enabled: true`.                                       |
| `knowledge.auto_index`          | boolean | `true`  | When `true`, the pr-merge skill refreshes `index.md` and `log.md` in the primary checkout after a merge. No commits. |
| `knowledge.auto_prune_on_merge` | boolean | `true`  | When `true`, prune boilerplate-only knowledge directories after a successful merge.                                  |

`auto_index` and `auto_prune_on_merge` have no effect when git
[tracks the knowledge base](#adopting-the-knowledge-base-in-an-existing-repository).

**Behavior matrix:**

| `enabled` | `auto_scaffold` | Effect                                                                       |
| --------- | --------------- | ---------------------------------------------------------------------------- |
| unset     | unset           | Scaffold automatically on issue pickup — both default to `true`.             |
| `false`   | any             | No scaffolding. `knowledge_path` = `null`.                                   |
| `true`    | unset           | Scaffold automatically on issue pickup — `auto_scaffold` defaults to `true`. |
| `true`    | `true`          | Scaffold automatically on issue pickup.                                      |
| `true`    | `false`         | Enabled but not automatic. Run `nightgauge knowledge scaffold` by hand.      |

Both flags are resolved by `config.KnowledgeConfig.IsAutoScaffold()`. Until
#1205 nothing in Go read `auto_scaffold` at all, so the flag had no effect in
either direction.

**Example `.nightgauge/config.yaml`** — this is the default and does not need
writing; it is shown so the resolved values are visible:

```yaml
knowledge:
  enabled: true
  auto_scaffold: true
```

**Opting out.** One key, and only two reasons to use it — **repo footprint**
(the KB writes files under `.nightgauge/knowledge/` that show up as new files
to commit) and **per-run
token cost** (recall and enrichment add tokens to every run):

```yaml
knowledge:
  enabled: false
```

> **Config placement:** Set `knowledge.enabled` in the project config
> (`.nightgauge/config.yaml`, tier 3) so it is shared with the team. See
> [CONFIGURATION.md](CONFIGURATION.md) for the full 6-tier precedence system.

**Environment variable overrides:**

```bash
export NIGHTGAUGE_KNOWLEDGE_ENABLED=true
export NIGHTGAUGE_KNOWLEDGE_AUTO_SCAFFOLD=false
```

---

## Pipeline Integration

The `knowledge_path` field flows through every pipeline context file. Each stage
receives the path and may enrich the knowledge directory.

### Context field reference

| Context file        | Schema version added | Fields                                                          |
| ------------------- | -------------------- | --------------------------------------------------------------- |
| `issue-{N}.json`    | v1.5                 | `knowledge_path: string \| null`                                |
| `planning-{N}.json` | v1.3                 | `knowledge_path: string \| null`, `knowledge_entries: string[]` |
| `dev-{N}.json`      | v1.5                 | `knowledge_path: string \| null`                                |
| `pr-{N}.json`       | v1.1                 | `knowledge_path: string \| null`                                |

`knowledge_path` is the absolute path of the issue's knowledge directory, as the
Go pickup path stamps it. A reader must also accept a relative path (e.g.,
`.nightgauge/knowledge/features/1673-knowledge-base-schema-doc`) and resolve it
against its working directory.

`knowledge_entries` (planning context only) is a list of **basenames only** of
markdown files in the knowledge directory when planning ran. For example:
`["PRD.md", "decisions.md"]`. These are **not** relative or absolute paths —
just filenames. The directory path is provided separately in the `knowledge_path`
field.

### Stage integration table

| Stage              | Reads                                                                                                      | Writes / Enriches                                                                                                                                          | Notes                                                                     |
| ------------------ | ---------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------- |
| `issue-pickup`     | Config flags and issue body                                                                                | Scaffolds directory, writes `PRD.md` and `decisions.md`, sets `knowledge_path` in `issue-{N}.json`                                                         | First scaffold; idempotent                                                |
| `feature-planning` | `knowledge_path` from issue context; scaffolded `PRD.md`                                                   | Enriches `PRD.md`, populates `decisions.md`, and records `knowledge_path` plus `knowledge_entries` in `planning-{N}.json`                                  | Also scaffolds the directory itself when issue-pickup deferred it         |
| `feature-dev`      | `knowledge_path` from planning or issue context; `PRD.md`; `decisions.md`; optional sibling-repo knowledge | Reads knowledge files before implementation and passes `knowledge_path` through in `dev-{N}.json`                                                          | No writes to the issue knowledge directory in this stage                  |
| `feature-validate` | `knowledge_path` from dev context                                                                          | Passes through                                                                                                                                             | No writes to knowledge directory                                          |
| `pr-create`        | `knowledge_path` and `knowledge_entries` from planning/dev context                                         | Builds a `## Knowledge` section in the PR body linking knowledge files and writes `knowledge_path` into `pr-{N}.json`                                      | Knowledge links are omitted entirely when there are no entries            |
| `pr-merge`         | `knowledge_path` from PR context                                                                           | No writes                                                                                                                                                  | Context files cleaned up after merge                                      |
| `retro`            | `knowledge_path` from issue context; prior pipeline history                                                | Auto-enables outcome recording when `knowledge_path` is present, appends `## Outcome` to `decisions.md` and stamps a `verified` event from `process:retro` | Creates the knowledge directory and a conformant `decisions.md` if absent |

### SDK Method Reference

This table cross-references SDK methods with their documented behaviors and
section locations:

| SDK Method                                    | Behavior                                                                    | Documentation                                                      |
| --------------------------------------------- | --------------------------------------------------------------------------- | ------------------------------------------------------------------ |
| `KnowledgeService.generateSlug(title)`        | Converts issue title to URL-safe slug; truncates to 50 characters           | [Slug truncation](#slug-truncation)                                |
| `KnowledgeService.contentIsSubstantive(text)` | Returns true if content has ≥30 chars of non-boilerplate text               | [Substantiveness Threshold](#substantiveness-threshold)            |
| `KnowledgeService.scaffoldForIssue()`         | Creates knowledge directory with `PRD.md` and `decisions.md`                | [Directory Naming](#directory-naming), [File Schema](#file-schema) |
| Planning context `knowledge_entries` field    | List of basenames of markdown files in knowledge directory at planning time | [Context field reference](#context-field-reference)                |

### Idempotency

Scaffolding is idempotent. If the issue already has a `{issueNumber}-*` directory
under `features/` or `epics/` when `scaffoldForIssue()` is called, the method returns
that path, whatever the current title, without error and without overwriting any
files. A missing `PRD.md` or `decisions.md` is added.

---

## Example Knowledge Entries

### Example PRD.md

For a realistic feature issue (#42 — "Add photo upload to profile page"):

```markdown
# PRD: #42 — Add photo upload to profile page

## Summary

Users currently cannot upload a profile photo. This issue adds a file input,
client-side validation, and S3 upload via the existing `AssetService`.

## User Story

As a registered user, I want to upload a profile photo so that my account feels
personalized and recognizable to teammates.

## Acceptance Criteria

- [ ] User can select a JPEG or PNG up to 5 MB
- [ ] Invalid file types show an inline error
- [ ] Uploaded photo appears in the profile header within 2 seconds
- [ ] Upload failures show a user-friendly error message

## Technical Approach

- Use `AssetService.saveAsset(file, type)` — type: `'profile-photo'`
- Max file size enforced client-side and server-side
- Resize to 256×256 px on upload using `sharp`
- Store path in `users.profile_photo_url` column

## Quality & Non-Functional Requirements

- Unit tests for client + server validation; integration test for the S3 upload
  path against a mock
- p95 upload-to-render latency < 2 s on a 5 MB image
- No EXIF/location metadata persisted from uploaded images (privacy)

## Out of Scope

- Cropping/rotation UI (separate issue)
- Animated formats (GIF/WebP) — JPEG/PNG only for now

## Status

- [x] Draft
- [ ] Reviewed
- [ ] Approved
```

### Example decisions.md

```markdown
# Decisions: #42 — Add photo upload to profile page

## Architecture Decisions

<!-- Record key technical decisions made during implementation -->

| Decision            | Options Considered                                | Selected              | Rationale                                                       |
| ------------------- | ------------------------------------------------- | --------------------- | --------------------------------------------------------------- |
| Storage backend     | S3, local disk, Cloudinary                        | S3 via AssetService   | Existing AssetService already handles S3; avoids new dependency |
| Resize timing       | Client-side, server-side on upload, lazy on serve | Server-side on upload | Consistent stored dimensions; lower serve latency               |
| Validation location | Client only, server only, both                    | Both                  | Client provides UX feedback; server enforces security boundary  |
```

---

## Migration Guide

### Adopting the knowledge base in an existing repository

1. **Enable in config**: Add the following to `.nightgauge/config.yaml`:

   ```yaml
   knowledge:
     enabled: true
     auto_scaffold: true
   ```

2. **Commit the config**: The config file is committed to the repository so the
   setting is shared with the team.

3. **New issues scaffold automatically**: Once enabled, the next time
   `/nightgauge-issue-pickup` runs, it will create
   `.nightgauge/knowledge/` and scaffold a directory for the picked-up
   issue.

4. **Existing issues**: Existing issues do not get knowledge directories
   automatically. To create one for an in-progress issue, re-run issue pickup
   for that issue, or create the directory structure manually following the
   [naming conventions](#naming-conventions) and [file schemas](#file-schema)
   above.

5. **Git tracking (your choice)**: The managed `.nightgauge/.gitignore` is
   deny-by-default (ADR-024 § 13): it ignores everything under `.nightgauge/`
   except team config and a short committed allowlist, so the knowledge tree
   stays out of git by default. To commit it, add this line below the file's
   `Local additions (kept on upgrade)` marker, which template upgrades keep:

   ```gitignore
   !/knowledge/
   ```

   Committed knowledge files provide a durable record of decisions even after
   issues are closed. The recall index lives in the cache directory, not under
   `knowledge/`, so the opt-in commits only authored files.

   `nightgauge knowledge tracked` prints whether a checkout has opted in. When
   the run's worktree has, the run writes its knowledge there and `pr-create`
   commits the issue's files to its PR, after a secret scan, or unscanned when
   gitleaks is not installed
   ([PR_CREATE_STAGE.md](PR_CREATE_STAGE.md#the-knowledge-commit)). The opt-in
   must be on the remote base branch, which run worktrees are created from.

   Some files need you:
   - An outcome recorded after the merge (`/nightgauge:retro`,
     `nightgauge knowledge record-outcome`) is not in the PR. Commit it by hand.
   - Files that earlier runs left in the main checkout stay there, untracked, until
     their issue is picked up again: then they move like a
     [draft](#overview). Commit the ones worth keeping and delete the rest.
   - A run stopped before `pr-create` commits its knowledge loses it with its
     worktree. Work-in-progress commits leave it out.

   In an opted-in repository, unattended steps do not rewrite the index, seed the
   workspace tree or prune after a merge, because those changes can block a
   `git pull` in the main checkout. Do two things by hand, then commit the result:
   - refresh the index: `nightgauge knowledge index`
   - seed the workspace tree: `nightgauge knowledge workspace-init`

   To remove boilerplate-only directories, run `nightgauge knowledge prune`.

---

## Workspace-Level Knowledge Directory

Workspace-level knowledge lives at the **workspace root** — the directory
containing `.vscode/nightgauge-workspace.yaml`. It is distinct from
per-repository knowledge which lives in each repo's
`.nightgauge/knowledge/`.

Use workspace knowledge for content that spans multiple repositories:

- Product roadmaps and personas (shared across all repos)
- Cross-cutting architecture decisions (affecting two or more repos)

### Directory Structure

```text
<workspace-root>/.nightgauge/knowledge/
├── product/
│   └── {slug}/
│       ├── PRD.md
│       └── decisions.md
└── cross-repo/
    └── {slug}/
        ├── PRD.md
        └── decisions.md
```

**Category directories:**

| Directory     | Purpose                                                            |
| ------------- | ------------------------------------------------------------------ |
| `product/`    | Product roadmaps, personas, and product-wide decisions             |
| `cross-repo/` | Architecture decisions and features spanning multiple repositories |

### Frontmatter: the `repos` field

Workspace knowledge files carry the same single contract as every other entry
(see [Frontmatter](#frontmatter)). The field that matters at this tier is
`repos`, which declares which repositories the entry applies to:

```yaml
---
type: prd
title: "PRD: unified-auth"
status: draft
generated:
  by: process:knowledge-scaffold
  at: "2026-09-03T10:00:00Z"
repos:
  - nightgauge
  - acme-platform
---
```

When `repos` is omitted, the entry is considered workspace-wide (applies to all
repositories). When `repos` is present, it is a list of repository names
matching `repositories[].name` in `nightgauge-workspace.yaml`.

The frontmatter block must appear at the very top of the file (before the H1
title) and must be valid YAML.

> **Note:** `repos` is the only field whose meaning is tier-specific — it is
> machine-readable scope metadata that cannot be expressed as a Markdown
> section, and repo-level entries leave it empty. Workspace and repo tiers
> otherwise share one contract; they used to diverge, and that divergence is
> what the contract removed.

### Parsing

Frontmatter is parsed by `internal/knowledge/okf` (Go deterministic layer),
re-exported from `internal/knowledge` and mirrored by `KnowledgeEntrySchema` in
the SDK.

**`ParseFrontmatter(content string) (*FrontmatterBlock, error)`**

- Returns `nil, nil` when no `---` sentinel is found at the start of the file.
- Returns a `*FrontmatterBlock` with `Repos: nil` when frontmatter is present but the `repos` field is absent (workspace-wide entry).
- Returns an error when the YAML is malformed, the closing `---` sentinel is missing, or a field has the wrong YAML type.

**`ValidateRepos(repoNames []string, config *WorkspaceConfig) error`**

- Validates each repo name against `WorkspaceConfig.Repositories[].Name`.
- Returns a `*ValidationError` listing unknown names: `unknown repository names in frontmatter repos field: foo, bar`.
- Returns `nil` when `repoNames` is empty (workspace-wide entries bypass validation).

**Error messages:**

| Condition                | Error message                                                  |
| ------------------------ | -------------------------------------------------------------- |
| Malformed YAML           | `frontmatter: malformed YAML: <yaml error>`                    |
| Missing closing sentinel | `frontmatter: missing closing '---' sentinel`                  |
| `repos` not a list       | `frontmatter: repos must be a list of strings, got <type>`     |
| `ng` not a mapping       | `frontmatter: ng must be a mapping, got <type>`                |
| Wrong type inside `ng`   | `frontmatter: ng.<key> must be a <type>, got <type>`           |
| Unknown repo names       | `unknown repository names in frontmatter repos field: <names>` |

### File Schema

Workspace knowledge files use the same file names as repo-level files (`PRD.md`,
`decisions.md`) and the same H1 title format, with an optional frontmatter
prefix.

**PRD.md:**

```markdown
---
repos:
  - repo1
  - repo2
---

# PRD: {title}

## Summary

...
```

**decisions.md:**

```markdown
---
type: decisions
title: "Decisions: {title}"
status: draft
generated:
  by: process:knowledge-scaffold
  at: "{timestamp}"
repos:
  - repo1
---

# Decisions: {title}

## Architecture Decisions

...
```

### Naming Conventions

**Directory slug**: Use the same slug algorithm as repo-level entries (see
[Naming Conventions](#naming-conventions)). Slug source can be a topic name (not
necessarily a GitHub issue number) since workspace content may not map 1:1 to a
single issue.

**Conflict prevention**: Workspace categories (`product/`, `cross-repo/`) are
distinct from repo categories (`epics/`, `features/`). Do not create directories
named `epics/` or `features/` under the workspace knowledge root, and do not
create directories named `product/` or `cross-repo/` under a repo knowledge
root.

**Optional issue prefix**: When workspace content is created for a specific
GitHub epic or cross-repo issue, prefix the slug with the issue number for
traceability: `{issueNumber}-{slug}` (e.g., `1695-workspace-knowledge-schema`).

### Schema Comparison: Workspace vs. Repo-Level

| Property             | Repo-Level                                                      | Workspace-Level                                                                                             |
| -------------------- | --------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------- |
| Location             | `{repo}/.nightgauge/knowledge/`                                 | `<workspace-root>/.nightgauge/knowledge/`                                                                   |
| Categories           | `epics/`, `features/`                                           | `product/`, `cross-repo/`, `architecture/`                                                                  |
| Frontmatter          | One contract (`type` required; see [Frontmatter](#frontmatter)) | Same contract; `repos` declares the repository scope                                                        |
| Scope                | Single repository                                               | Multiple repositories                                                                                       |
| Pipeline scaffolding | Automatic (when enabled)                                        | Automatic via `nightgauge knowledge workspace-init` (auto-run at issue-pickup when `workspace_scoped=true`) |
| Slug source          | GitHub issue title                                              | Topic name or issue title                                                                                   |

### Anchor Repo

The **anchor repo** is the repository that holds the
`.vscode/nightgauge-workspace.yaml` marker. Workspace-level knowledge
(`.nightgauge/knowledge/{product,cross-repo,architecture}/`) is
physically stored inside the anchor repo and shared with sibling repos via
the anchor repo's git history.

For the current Nightgauge ecosystem, the marker lives inside the
`nightgauge/` repo itself, so `nightgauge/.nightgauge/knowledge/`
IS the workspace KB — tracked normally, no parent-directory git machinery
needed.

If the workspace marker sits in a parent directory that is not itself a repo
(e.g., `/Users/x/workspace/`), `nightgauge knowledge workspace-init`
still writes the tree at the workspace root but it will be untracked. Users
with this layout should either (a) move the marker into a dedicated anchor
repo, or (b) create a lightweight workspace-meta repo at the workspace root
to track the tree.

### Configuration

```yaml
# .nightgauge/config.yaml
knowledge:
  enabled: true # master switch for KB features
  workspace_scoped: true # auto-run workspace-init at issue-pickup (default: true)
```

- `workspace_scoped` defaults to `true` but is **gated** by `enabled`. Setting
  `enabled: false` disables the workspace auto-scaffold regardless of
  `workspace_scoped`.
- The manual CLI (`nightgauge knowledge workspace-init`) always works,
  regardless of config — anyone can bootstrap the tree on demand.
- Issue pickup does not seed the tree when git tracks the knowledge base at the
  workspace root. Seed it by hand: see step 5 of
  [Adopting the knowledge base](#adopting-the-knowledge-base-in-an-existing-repository).

### Git Tracking

Workspace knowledge follows the same rule as repo-level knowledge: when the
workspace root is an initialized repository, its generated
`.nightgauge/.gitignore` ignores the workspace knowledge tree by default. To
commit it, add the `!/knowledge/` Local-additions line from step 5 of
[Adopting the knowledge base](#adopting-the-knowledge-base-in-an-existing-repository).
Workspace knowledge is separate from each repo's knowledge directories — each
has its own git tracking decision.

## Boilerplate Pruning

Over time, knowledge directories accumulate that were scaffolded during
issue-pickup but never enriched — they contain only the template TODOs, empty
tables, and status checkboxes generated automatically. These boilerplate-only
directories dilute the knowledge base signal without adding value.

### Substantiveness Threshold

A knowledge file is considered **substantive** when it contains **≥ 30
characters of non-boilerplate content** after stripping:

- HTML comments (`<!-- ... -->`)
- Markdown headings (lines beginning with `#`)
- Empty table rows (lines containing only `|`, `-`, and spaces)
- Status checkboxes (`- [ ] ...` and `- [x] ...`)
- Whitespace

This mirrors the `contentIsSubstantive()` method in `KnowledgeService` (TypeScript SDK)
and `knowledgeContentIsSubstantive()` in the Go binary.

A knowledge directory is **boilerplate-only** when **no** `.md` file in the
directory meets the 30-character threshold. Such directories are candidates for
automatic pruning.

### Auto-Prune on Merge

When `knowledge.auto_prune_on_merge: true` (the default), the pr-merge skill
automatically removes boilerplate-only knowledge directories after a PR is
successfully merged and its issue is closed. This keeps the knowledge base tidy
without manual intervention.

To disable auto-pruning (for teams that want to retain full history):

```yaml
# .nightgauge/config.yaml
knowledge:
  auto_prune_on_merge: false
```

The prune step is **non-blocking** — if pruning fails, a warning is logged but
the merge is not affected. It is skipped when git
[tracks the knowledge base](#adopting-the-knowledge-base-in-an-existing-repository).

### Auto-Index on Merge

When `knowledge.auto_index: true` (the default), the post-merge phase of the
pr-merge skill runs `nightgauge knowledge index`, whatever the merge changed. It
refreshes `index.md` and `log.md` under `.nightgauge/knowledge/` in the primary
checkout, also when the run used a worktree, and commits nothing. It does
nothing when that directory does not exist or `knowledge.enabled` is `false`.
[The bundle index](#the-bundle-index-indexmd-and-logmd) describes both files.

A merge that the [deterministic runner](PR_MERGE_STAGE.md) completes skips the
skill, so it does not refresh the index. Run `nightgauge knowledge index` by hand
to refresh it then.

To disable auto-indexing:

```yaml
# .nightgauge/config.yaml
knowledge:
  auto_index: false
```

The auto-index step is **non-blocking**: if the command fails, the step prints a
warning with its error output and the merge flow continues. It is skipped when git
[tracks the knowledge base](#adopting-the-knowledge-base-in-an-existing-repository):
refresh the index by hand there.

### CLI: Manual Pruning

You can trigger pruning manually via the Go binary:

```bash
# Prune boilerplate-only directories for a specific issue
nightgauge knowledge prune-empty --issue 2892 --json

# Prune all boilerplate-only directories across the repo
nightgauge knowledge prune-empty --json
```

**Output** (JSON mode):

```json
{ "pruned": [".nightgauge/knowledge/features/2892-my-feature"] }
```

When no boilerplate-only directories are found, `pruned` is an empty array.

---

## Regeneration

When an issue evolves during implementation (requirements change, acceptance criteria are clarified), the PRD.md in the knowledge directory can become stale. The regeneration command refreshes it from the latest GitHub issue body without touching `decisions.md` or any existing frontmatter metadata.

### What Regeneration Does

- **Rewrites** `PRD.md` — re-renders the full PRD structure (Summary, User Story, Acceptance Criteria, Technical Approach, Quality & Non-Functional Requirements, Out of Scope, Status) from the current issue body via the shared `renderPrdBody()`, so regeneration can never drift from the scaffold. Legacy `## Technical Notes` in the issue body is mapped into `## Technical Approach`.
- **Preserves** existing YAML frontmatter (created date, tags, related_issues)
- **Bumps** the `updated` timestamp
- **Never touches** `decisions.md` — manually curated decisions are yours to own

> **Caution:** Regeneration rewrites the **entire** PRD body from the issue. Any
> in-place enrichment feature-planning wrote into `## Technical Approach`,
> `## Quality & Non-Functional Requirements`, or `## Out of Scope` is replaced
> with whatever those sections contain in the current issue body (a placeholder
> if absent). Use `--dry-run` first, and prefer regeneration when the issue body
> is the more current source. Hand-curated planning detail you want to keep
> belongs in `decisions.md`, which regeneration never touches.

### CLI: Manual Regeneration

```bash
# Regenerate from the latest issue body (auto-detects knowledge path)
nightgauge knowledge regenerate 2893

# Specify the knowledge path explicitly
nightgauge knowledge regenerate 2893 --knowledge-path .nightgauge/knowledge/features/2893-my-feature

# Preview changes without writing files
nightgauge knowledge regenerate 2893 --dry-run

# Output result as JSON
nightgauge knowledge regenerate 2893 --json
```

**Output** (JSON mode):

```json
{
  "regenerated": true,
  "files_updated": [".nightgauge/knowledge/features/2893-my-feature/PRD.md"],
  "prd_updated": true,
  "decisions_preserved": true,
  "timestamp": "2026-04-21T05:00:00Z"
}
```

### SDK API

```typescript
import { KnowledgeService } from "@nightgauge/sdk";

const svc = new KnowledgeService(workspaceRoot);
const result = await svc.regenerateForIssue(
  issueNumber,
  issueTitle,
  issueBody, // fresh issue body from GitHub
  knowledgePath // relative path to knowledge directory
);
// result.regenerated, result.filesUpdated, result.prdUpdated, result.decisionsPreserved
```

### When to Regenerate

Regeneration is **manual** by default. Run it when:

- Requirements changed significantly after the initial knowledge scaffold
- New acceptance criteria were added to the issue during review
- The PRD.md still shows TODO placeholders that the issue body now addresses

Automatic regeneration (triggered during `feature-planning` or `feature-dev`) is a future enhancement tracked separately.
