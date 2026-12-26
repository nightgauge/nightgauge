# Feedback Loops Architecture

> This document covers **in-pipeline feedback signals** (active, used for
> runtime recovery). The adaptive policy engine (formerly 'auto-tune') has been
> removed from the extension runtime — see
> [ADAPTIVE_PIPELINE.md](ADAPTIVE_PIPELINE.md).

This document is the canonical reference for the Nightgauge pipeline with
runtime feedback signals. Stage agents emit structured backward signals; the
orchestrator either backtracks to an upstream stage for replanning or escalates
to a more capable model. Two guards — a recursion limit and an oscillation
guard — prevent infinite revision loops.

## Signal Type Reference

| Signal Type                     | Emitted By                    | Typical Severity    | Orchestrator Action                                                                                                   | `backtrack_target_stage` |
| ------------------------------- | ----------------------------- | ------------------- | --------------------------------------------------------------------------------------------------------------------- | ------------------------ |
| `PLAN_REVISION_NEEDED`          | feature-dev                   | blocking            | Backtrack to feature-planning                                                                                         | feature-planning         |
| `SCOPE_DISCOVERED`              | feature-dev, feature-validate | blocking            | Backtrack to feature-planning (AC-blocking only; [record otherwise](#record-vs-backtrack-deferrable-discovered-work)) | feature-planning         |
| `COMPLEXITY_UNDERESTIMATED`     | feature-dev, feature-validate | warning or blocking | If blocking: backtrack; always: update complexity model via FeedbackLearningService                                   | feature-planning or null |
| `MODEL_ESCALATION_NEEDED`       | feature-dev, feature-validate | blocking            | Retry same stage with next model in escalation path                                                                   | null (same-stage retry)  |
| `ACCEPTANCE_CRITERIA_AMBIGUOUS` | feature-validate              | blocking            | Backtrack to feature-planning                                                                                         | feature-planning         |
| `CONFLICT_RESOLUTION_NEEDED`    | pr-merge                      | blocking            | Backtrack to **feature-dev** on the same branch to resolve a rebase conflict (#4072)                                  | feature-dev              |
| `MERGE_QUEUE_CODE_FAILURE`      | pr-merge                      | warning             | Rewind to **feature-dev** with the failed merge-group job's log, once per check per run (#3198, #3339)                | feature-dev              |

`MERGE_QUEUE_CODE_FAILURE` is written by the `merge-queue-code-failure`
recovery ([AUTO_TRIAGE.md](AUTO_TRIAGE.md) row 2a), which performs the rewind
itself, so it is a warning the post-stage evaluator does not act on again. Its
bound is the `merge-queue-code-rewinds-{N}.json` ledger, on both orchestration
paths.

### `CONFLICT_RESOLUTION_NEEDED` (#4072)

Unlike the other signals (emitted by the dev/validate stages targeting
feature-planning), `CONFLICT_RESOLUTION_NEEDED` is emitted by **pr-merge** and
targets **feature-dev**. When a rebase hits a non-trivial conflict that pr-merge
cannot land in-place, instead of discarding the branch via a fresh-branch
restart, it captures the conflict and rewinds to feature-dev to resolve it on
the same branch — then flows forward through feature-validate → pr-create →
pr-merge. The signal rides the same `feedback-{N}.json` rewind plumbing as the
other backward edges; the deterministic `conflict-recovery-loop` recovery action
(see [AUTO_TRIAGE.md](AUTO_TRIAGE.md#conflict-recovery-loop-4072)) is what emits
it on the pr-merge failure and bounds the re-dispatch via
`pipeline.recovery.conflict_recovery.max_dev_redispatch`.

The signal is paired with a `conflict-context-{N}.json` sidecar (see schema
below) carrying the conflicting files and both sides of each conflict.

## Backward Edge Flow

```
┌─────────────────────────────────────────────────────────────────────────────┐
│                       FEEDBACK-DRIVEN PIPELINE                               │
├─────────────────────────────────────────────────────────────────────────────┤
│                                                                              │
│  ┌──────────────┐     ┌──────────────────┐     ┌──────────────────────┐    │
│  │ issue-pickup │────▶│ feature-planning │────▶│    feature-dev       │    │
│  └──────────────┘     └──────────────────┘     └──────────────────────┘    │
│                               ▲                    │              │◀──┐     │
│                               │                    │              │   │     │
│                               │  PLAN_REVISION_    │              │   │     │
│                               │  NEEDED /          │              │   │     │
│                               │  SCOPE_DISCOVERED /│              │   │     │
│                               │  ACCEPTANCE_       │              │   │     │
│                               │  CRITERIA_AMBIGUOUS│              │   │ MODEL│
│                               └────────────────────┘              │   │ ESCA-│
│                                                                    ▼   │ LATION│
│                               ┌─────────────────────────────────────┐ │ NEEDED│
│                               │          feature-validate           │─┘     │
│                               └─────────────────────────────────────┘       │
│                                                                              │
└─────────────────────────────────────────────────────────────────────────────┘
```

Backward arrows labeled
`PLAN_REVISION_NEEDED / SCOPE_DISCOVERED / ACCEPTANCE_CRITERIA_AMBIGUOUS` rewind
to `feature-planning`. The self-loop on `feature-dev` and `feature-validate`
labeled `MODEL_ESCALATION_NEEDED` retries the same stage with a more capable
model.

## Not every blocking signal is a rewind request

A blocking signal that names work **outside this issue's scope** cannot be
answered by another lap of the pipeline: no new plan makes the missing work
exist. The post-validate gate forks on that before it considers a backtrack,
using the signal's structured fields only — its `signal_type`, and a declared
`evidence` marker (`blocked-on:` / `blocked-by:` / `external-blocker:` /
`out-of-scope:`, a prefix on a structured entry, never a search of the free-text
`rationale`). A marker overrides the type: a `PLAN_REVISION_NEEDED` that
declares an external blocker is blocked, not rewindable.

**The reader that feeds that fork accepts the marker too (#1504).**
`readFeedbackSignals` keeps a blocking signal when it names a
`backtrack_target_stage`, when its `signal_type` is terminal by construction
(`NOT_PIPELINE_ACTIONABLE`, #1241), **or when it carries an external-blocker
evidence marker** — regardless of type or target. The third clause is not a
convenience: the shape
[`skills/nightgauge-feature-planning/SKILL.md`](../skills/nightgauge-feature-planning/SKILL.md)
mandates for an open prerequisite is `PLAN_REVISION_NEEDED` with
`backtrack_target_stage: null`, a `blocked-on:` evidence entry and no plan file,
which is a rewindable type naming no target. The filter dropped it before the
fork above could see it, so the branch written for the marker was unreachable by
its one intended producer, and a correct refusal was booked
`premature_turn_end` — an agent-class failure that halted the whole repository
and reverted the issue to Ready to be convicted again. Both call sites test the
marker through one shared reader; a second copy of its shape would be exactly
the dual-path drift that caused the defect.

The terminal kind stamped on that run is `not_pipeline_actionable`, which is
matched ahead of `dev_produced_no_changes` and `premature_turn_end` in both
classifiers and carries no lifetime-failure increment, no cascade feed and no
halt (see [FAILURE_TAXONOMY.md](FAILURE_TAXONOMY.md)). Its permanent
consequence — the `owner-action` park — is gated on the signal **type**, not on
the kind, so an out-of-scope blocker gets the finding, comment and card without
being parked forever: it clears when the other work lands.

Such a run terminates as the first-class **`blocked`** outcome rather than a
stage failure, and leaves three things behind:

| Artifact                                             | Why                                                                                              |
| ---------------------------------------------------- | ------------------------------------------------------------------------------------------------ |
| `blocked-findings/<issue>.json` (pipeline state dir) | So the NEXT dispatch defers at `issue-pickup` for zero tokens instead of re-running three stages |
| An issue comment carrying the rationale and evidence | So a human sees why it stopped without reading a session log                                     |
| An `out-of-scope-blocker` Action Center card         | So the finding is in the operator's inbox with a one-click way to clear it                       |

The finding lives in a **subdirectory** of the clone's pipeline state directory
(`nightgauge layout path pipeline`) on purpose:
`runstate.ArchiveRun` moves every flat `*-<issue>.json` there into
`pipeline/history/<runId>/` at run end, and skips directories — a finding
written flat would be archived away by the run that produced it.

**No `blockedBy` edges are created automatically, and that is deliberate.** The
blocking work is named only in free text, `#N` in prose is ambiguous ("AC #3"),
and a wrong edge is durable, human-visible, and converts the zero-cost defer
into a permanent silent stall. Add the edges by hand
(`nightgauge issue add-blocked-by <blocked> <blocker>`, where a blocker in
another repository is `owner/repo#N`) after reading the comment. Resolving the card with **Blocker resolved** deletes the finding,
releases any scheduler operator hold on the issue and triggers a rescan, so the issue runs again —
the defer is a hold, not a verdict.

## Recursion Guards

Two independent guards prevent infinite revision loops:

**`max_backtracks` limit (default: 1, range 0–5):** The orchestrator tracks the
total number of backward stage transitions per pipeline run. When this limit is
exceeded, blocking signals that would trigger a backtrack are surfaced to the
user but no automatic backtrack occurs. The pipeline stalls and waits for human
intervention.

**Oscillation guard:** Independently of the `max_backtracks` quota, the same
`from→to` edge (e.g., `feature-dev → feature-planning`) cannot be traversed
twice in a single pipeline run. This prevents oscillation between two stages
even when backtrack quota remains. The guard is tracked in the orchestrator's
in-memory traversal history and is not configurable.

Together, these two guards ensure that even a misconfigured or adversarial plan
cannot produce an infinite loop.

## Backtrack Behavior and Commit Location (Issue #1608)

Since commit+push moved from feature-dev to feature-validate, backtracking is
simpler:

- **If feature-validate fails**: Code is on disk but NOT committed or pushed.
  Backtracking to feature-dev only needs to re-implement from the current disk
  state — there are no pushed commits to undo or revert.
- **If feature-dev emits a signal**: No commits exist on the remote branch for
  the current implementation attempt. Backtracking to feature-planning is clean
  — the orchestrator simply re-runs planning and dev stages on the same branch
  with no commit history to untangle.

This eliminates the previous scenario where backtracking required reverting or
amending already-pushed commits.

### Synthetic stall-kill signals (Issue #3005)

Feedback signals are normally emitted by stage agents (`feature-dev`,
`feature-validate`). On a stall-kill the subagent is dead and cannot emit, so
the Go scheduler synthesizes a signal on its behalf when
`pipeline.adaptive_stall_recovery: true`. Synthetic signals consume the same
`max_backtracks` quota and obey oscillation detection — the scheduler reuses
the existing `RetryEngine.EvaluateBacktrack` / `RecordBacktrack` path rather
than introducing a parallel counter.

Synthetic signals carry `rationale` prefixed with the substring
`"synthesized by scheduler on stall-kill"` so audits can distinguish them
from agent-emitted signals. The classification heuristic
(`COMPLEXITY_UNDERESTIMATED`, `SCOPE_DISCOVERED`, fallback
`PLAN_REVISION_NEEDED`) is documented in
[docs/decisions/004-adaptive-stall-recovery.md](decisions/004-adaptive-stall-recovery.md).
Cost-cap kills (#3002) are explicitly excluded from synthetic-signal
generation — they are never retried.

## Model Escalation Path

When `MODEL_ESCALATION_NEEDED` is emitted, the orchestrator retries the same
stage with the next model in the fixed escalation path:

```
┌─────────┐     ┌─────────┐     ┌─────────┐
│  haiku  │────▶│ sonnet  │────▶│  opus   │
└─────────┘     └─────────┘     └─────────┘
```

`max_escalations_per_stage` (default: 1) caps how many times escalation fires
per stage per pipeline run. Setting to `0` completely disables escalation.
Escalation does not consume backtrack quota — it is an independent counter.

## `feedback-{N}.json` Schema Reference

The orchestrator writes `feedback-{N}.json` when it needs to pass backtrack
signals across pipeline runs (e.g., from feature-validate back to
feature-planning). The schema is defined in
`packages/nightgauge-sdk/src/context/schemas/feedback.ts`.

**FeedbackContextSchema fields:**

| Field            | Type     | Description                               |
| ---------------- | -------- | ----------------------------------------- |
| `schema_version` | string   | Schema version (e.g., `"1.0"`)            |
| `issue_number`   | integer  | GitHub issue number                       |
| `signals`        | array    | Array of `PipelineFeedbackSignal` objects |
| `created_at`     | datetime | ISO 8601 timestamp (nullable)             |

**Example `feedback-{N}.json`:**

```json
{
  "schema_version": "1.0",
  "issue_number": 42,
  "signals": [
    {
      "signal_type": "PLAN_REVISION_NEEDED",
      "emitted_by_stage": "feature-dev",
      "backtrack_target_stage": "feature-planning",
      "rationale": "UserRepository class does not exist in codebase; plan assumed it was implemented in #1200 but it was not merged.",
      "evidence": [
        "grep -r 'UserRepository' src/ returned no results",
        "Plan referenced import from 'src/repositories/UserRepository.ts' which does not exist"
      ],
      "severity": "blocking",
      "timestamp": "2026-02-26T10:00:00Z"
    }
  ],
  "created_at": "2026-02-26T10:00:00Z"
}
```

Canonical source: `packages/nightgauge-sdk/src/context/schemas/feedback.ts`

## `conflict-context-{N}.json` Schema Reference (#4072)

Written by the pr-merge stage (`merge.md` Step 6.1.5), or by the
`branch-out-of-date` recovery action when its rebase discovers a conflict,
alongside a `CONFLICT_RESOLUTION_NEEDED` signal in `feedback-{N}.json`. It
captures the conflicting files and **both sides** of each conflict so the
re-dispatched feature-dev stage can resolve preserving both. The ours/theirs
blobs MUST be captured **before** `git rebase --abort` (the conflict index is
gone after the abort). Schema: `ConflictContextSchema` in
`packages/nightgauge-sdk/src/context/schemas/feedback.ts`.

### `ours` / `theirs` are the consumer's vocabulary, not git's (#301)

**`ours` is always the PR branch's own work; `theirs` is always the base it is
being landed onto.** Git's index stage names are relative to what is _checked
out_, and a rebase checks out the upstream and replays your commits onto it — so
under a rebase git calls the base "ours", the exact inverse of a merge. Every
writer translates; a writer that passes git's naming through hands feature-dev
the base branch under the field its intake calls "this PR's feature work", and
the resolution then inverts both sides and flows forward through
feature-validate → pr-create → pr-merge.

| operation | `ours` (PR branch work) | `theirs` (base) | detected from                      |
| --------- | ----------------------- | --------------- | ---------------------------------- |
| rebase    | index stage 3           | index stage 2   | `rebase-merge/` or `rebase-apply/` |
| merge     | index stage 2           | index stage 3   | `MERGE_HEAD`                       |

`conflict_operation` on the document records which mapping was applied.

### Write invariant — the file's existence IS the claim (#301)

A `conflict-context-{N}.json` is written **only** for a capture that found at
least one conflicting path, and the Go writer writes one only when EVERY such
path is representable and the `branch` resolved. `conflicting_files` is never
empty (`ConflictContextSchema` requires ≥ 1). A non-captured outcome also
REMOVES a document a previous attempt left behind — the pipeline state directory
outlives the run, and a stale context reads exactly like a fresh one.

**Every writer and reader resolves the same directory.** The pipeline state
directory is per clone (`<git-common-dir>/nightgauge/pipeline`,
[ADR-024 § 7](decisions/024-data-and-state-layout.md#7-per-clone-and-per-checkout-data)),
so the main checkout and every linked worktree share it: the Go writer resolves
it from the run's workspace, the skill writer hands the document to
`nightgauge layout write pipeline conflict-context-{N}.json`, and the recovery
loop, feature-dev's intake and pr-merge's context-bootstrap read it through the
same resolver. Before ADR-024 each checkout had its own in-tree
`.nightgauge/pipeline/`, and a capture written to the main worktree was
invisible to the stage worktree, so every conflict escalated
"conflict-context-{N}.json not found" (#301).

There are two writers and they fail differently, on purpose:

- **The Go writer** (`branch-out-of-date`) writes nothing at all on a failed or
  empty capture. Absence is the whole signal.
- **The skill writer** (`merge.md` `capture_conflict_and_signal`) is an
  LLM-driven shell function that has already emitted output by the time a blob
  read fails, so it marks the document `capture_failed: true` and names the
  reason in `capture_error`. `branch` may then be the `"unknown"` sentinel —
  never silently, always paired with the marker.

Readers reject both shapes. `"unknown"` is a hard stop in its own right:
feature-dev's conflict intake skips the branch checkout on that value, so a
context carrying it would silently discard the same-branch guarantee this whole
loop exists to provide.

"Representable" is checked **per path**, not in aggregate (#301). One readable
file must not license a capture whose siblings landed with both sides empty. A
path fails the check when its index blob is unreadable, cannot survive a JSON
round trip (every invalid byte becomes U+FFFD, so a binary conflict comes back
as something that is not the blob), exceeds the per-side size cap (1 MiB — a
truncated side is worse than none, because feature-dev resolves against what the
context says), or carries a path NAME that is not valid UTF-8. Any failing path
fails the whole capture.

Both writers enforce that rule with a check that **cannot be absent**, because a
guard gated on an optional tool is not a guard: the Go writer calls
`utf8.Valid`, and the skill writer encodes the blob to JSON, parses it back and
re-hashes the result with `git hash-object`, comparing against the index's own
object id. (It was gated on `command -v iconv` for one round, which silently
skipped itself on any host without iconv — alpine/musl images ship none — and
shipped a U+FFFD-corrupted capture as a success. The round trip needs only git
and jq, the two commands the capture is already built from, and it also catches
surrogate-encoded sequences that survive a byte-length comparison.)

**The path NAME gets the same treatment as the blob.** A path is bytes, not
text: `caf\351.txt` is a legal filename on ext4/xfs and a legal index entry
everywhere, and `jq --arg` — like `encoding/json` — rewrites every invalid byte
to U+FFFD at exit 0. So the skill writer hashes the raw name with
`git hash-object`, hashes what jq gives back, and compares; the Go writer calls
`utf8.ValidString` on the path before anything else. Without it the capture
reported success for a path nothing can open, and — because both invalid names
become the same U+FFFD string — a `group_by` on the path merged two distinct
conflicting files into ONE entry, dropping the second from the document
entirely. In the skill writer's document such entries are therefore grouped by
the raw name's own object id, so two unrepresentable names stay two entries;
each carries a per-entry `capture_error`, and the document-level `capture_error`
counts them (the per-entry `path` values are identical mojibake and cannot). The
recovery loop holds the other half of the invariant: it refuses a path
containing U+FFFD whatever writer produced it, marker or no marker.

**A submodule pointer is metadata, not bytes.** `git ls-files -u` reports a
conflicted gitlink with index mode `160000`, and its per-stage object ids are
COMMITs in the submodule's own object store — `git cat-file blob <that id>`
exits 128 in the superproject. Such a side is recorded as
`ours_mode`/`theirs_mode` `160000` plus `ours_commit`/`theirs_commit`, with
`ours`/`theirs` empty and **no object read anywhere**, in the context document
and in the evidence dump alike. Symlinks (`120000`) are ordinary blobs whose
content is the target path and keep being inlined normally; the rule keys on
"is this a blob", not on "is this mode unusual". Getting this wrong was not a
data-quality bug: the capture failed, the dump failed for the same reason, the
abort was therefore suppressed, and an ordinary pointer conflict left a detached
worktree with an unmerged index that nothing in the pipeline reclaims.

Delete/delete conflicts (index stage 1 only) are likewise captured, as an entry
with `ours_present` and `theirs_present` both `false`.

**Two empty sides can be the whole truth.** An empty placeholder (`.gitkeep`,
`__init__.py`, `py.typed`) added on both branches with different exec bits
stages as `100644 e69de29 2` / `100755 e69de29 3`: both sides present, both
genuinely empty, and the differing MODES are the conflict. That entry is a
faithful record, not a failed read, and readers must accept it — the
discriminator is that the two modes disagree, since content-identical sides
carrying the same mode are never an unmerged path in the first place.

The index is enumerated with `git ls-files -u -z`, never
`git diff --name-only --diff-filter=U`: the latter C-quotes non-ASCII paths (a
conflict in `café.txt` prints as the literal `"caf\303\251.txt"`), and `-z` also
removes newline ambiguity. `ls-files -u` additionally yields the per-stage blob
ids, so every blob is read by id and no path has to survive a round-trip through
a git argument.

The three ways **the Go writer's** capture can end are three distinct states.
This table describes `branch-out-of-date` only — the skill writer's failure
mode is different and is stated after it:

| Capture outcome     | Meaning                                                               | Artifacts                     | `rebase --abort`                      | Follow-up     |
| ------------------- | --------------------------------------------------------------------- | ----------------------------- | ------------------------------------- | ------------- |
| `captured`          | ≥ 1 conflicting path, all representable, branch resolved              | context file + signal         | yes — the context IS the durable copy | stage resumes |
| `no-conflict-state` | enumeration succeeded, zero unmerged paths (dirty index, unborn base) | none                          | yes — the rebase is this run's own    | human triage  |
| `failed`            | enumeration errored, branch unresolvable, or a path unrepresentable   | `conflict-evidence-{N}/` dump | yes, once the dump succeeded          | human triage  |

**A failed Go capture preserves the raw index and then aborts.** The `:2:`/`:3:`
stages are copied out verbatim to `conflict-evidence-{N}/` in the pipeline state
directory (content-addressed `blobs/<sha>` plus a `manifest.json` naming which
stage of which path each blob was) before `git rebase --abort` runs. Evidence carries
`evidence_preserved=true` and `evidence_dir=…`.

**The skill writer does not do this, and there is nothing to triage from after
it fails.** `capture_conflict_and_signal` writes no `conflict-evidence-{N}/`
dump — the string never appears in `merge.md` — and each of its call sites runs
`git rebase --abort` unconditionally on the next line, whatever the helper
returned. So on the pr-merge path a binary, oversize or unreadable-blob conflict
ends as a context marked `capture_failed: true` naming the reason in
`capture_error`, with both sides empty, and its only copy of the `:2:`/`:3:`
stages destroyed. Do not go looking for an evidence directory after one of
those: the reason on disk is the whole record, and the conflict itself must be
reproduced by re-running the rebase. (The alternative — skipping the abort —
does not preserve anything here either; see the paragraph below on what the
scheduler does to a live conflicted index.)

Leaving the rebase in progress instead does **not** preserve anything here: the
scheduler's terminal defer reads the conflicted `UU` paths as uncommitted work
and `git add -A`s the stages away seconds later, commits conflict markers onto
the detached HEAD, and books the run as `worktree_uncommitted` — a kind meaning
"recovered, not a failure". The detached worktree is then skipped by the sweep
forever and cannot be checked out or stashed. Copying the bytes out and aborting
keeps the evidence and leaves a worktree the rest of the system can handle.
(`RecoverUncommittedWork` now refuses an unmerged index outright as well.)

The one exception is the case where the capture failed AND the dump failed too:
aborting then would leave zero record, so the in-index stages are kept as the
last copy, with `evidence_preserved=false` and `rebase_left_in_progress=true`.
That state is genuinely unrecoverable by the pipeline — `RecoverUncommittedWork`
refuses an unmerged index, the reconcile sweep skips a detached HEAD, and worktree
reuse hands the same tree to the next run — so the escalation names the manual
remedy (copy each side out with `git show :2:`/`:3:`, or read the commit ids from
`git ls-files -u` for a submodule, then `git rebase --abort`). It requires a git
that cannot read back a blob it just listed, or an unwritable tree; a submodule
conflict is **not** one of these cases (see the gitlink rule above), which it
used to be.

The `captured` abort is the one whose exit status is checked: it is the only
outcome that returns a resumable stage, and an abort that failed would leave a
live rebase with an unmerged index for feature-dev to be dispatched into. A
failed abort downgrades to human triage with `abort_failed=true`. The other two
aborts already return human triage, so they stay best-effort.

Otherwise the follow-up is human triage, never a resumable stage — a dev stage
must not be dispatched against a conflict nobody could record.

**A rebase that was already in progress is never touched.** `branch-out-of-date`
probes for `rebase-merge`/`rebase-apply` before it mutates anything and escalates
with `preexisting_rebase=true` if one exists. It cannot tell an operator's paused
`git rebase -i` from its own, and aborting the former destroys work no artifact
records.

Readers enforce the same invariant, at the same granularity as the writers.
`conflict-recovery-loop` escalates on a missing context file, on a
`capture_failed: true` marker, on any ENTRY naming a `capture_error`, on one
naming zero files, on any ENTRY whose two sides are both empty with nothing
explaining why, and on one naming no resolvable branch. Rejecting only the
whole-document shapes was not enough: a two-file context with one silently-empty
entry passed every check and cost the full `max_dev_redispatch` budget. An entry
is legitimately empty on both sides only when a non-blob mode says its content
is a commit id, when the two modes disagree (a mode-only conflict), or when the
presence flags say the index carried no such side.

The reader is exactly as strict as that list and no stricter — a guard that
rejects a faithful record is the same defect wearing the other sign. The
mode-only clause was missing for one round, and because a captured conflict
aborts the rebase before any reader runs, that guard rejected a correct document
as "never recorded" with the index already gone.

Every field below is declared in `ConflictContextSchema` /
`ConflictFileSchema`. An undeclared field is not merely undocumented: zod
**strips** it, so a TypeScript consumer never sees it at all.

| Field                | Type     | Description                                                           |
| -------------------- | -------- | --------------------------------------------------------------------- |
| `schema_version`     | string   | Schema version (`"1.1"`)                                              |
| `issue_number`       | integer  | GitHub issue number                                                   |
| `pr_number`          | integer  | The open PR number                                                    |
| `branch`             | string   | The PR's head branch (checked out as-is by feature-dev)               |
| `base_ref`           | string   | The base branch the rebase targets (e.g. `main`)                      |
| `conflict_operation` | string   | `"rebase"` or `"merge"` — which stage→side mapping the writer applied |
| `capture_failed`     | boolean  | Writer's admission it could not record faithfully (skill writer only) |
| `capture_error`      | string   | Why, in one line. Present iff `capture_failed` (skill writer only)    |
| `conflicting_files`  | array    | See the per-entry fields below                                        |
| `created_at`         | datetime | ISO 8601 timestamp (nullable)                                         |

Per `conflicting_files[]` entry:

| Field                           | Type    | Description                                                                    |
| ------------------------------- | ------- | ------------------------------------------------------------------------------ |
| `path`                          | string  | Repo-relative path, raw bytes from `ls-files -z` (never C-quoted)¹             |
| `ours` / `theirs`               | string  | The PR branch's side / the base's side. Empty for a gitlink or an absent side  |
| `ours_present` / `…_present`    | boolean | Whether the index carried that stage at all (`false` = deleted on that side)   |
| `ours_mode` / `theirs_mode`     | string  | Index mode of that stage (`""` when absent). Non-blob ⇒ the entry is metadata  |
| `ours_commit` / `theirs_commit` | string  | Submodule commit id. Present only when the corresponding mode is `160000`      |
| `capture_error`                 | string  | Why THIS path was not recorded. Present ⇒ refuse the entry (skill writer only) |

¹ The one exception is a name JSON cannot hold at all: an entry whose
`capture_error` says the path name is not valid UTF-8 carries the encoder's
lossy rendering (U+FFFD per invalid byte), because there is no other way to put
those bytes in a JSON string. Such an entry is never actionable — the recovery
loop refuses it on the `capture_error`, and refuses any path containing U+FFFD
even without one.

```json
{
  "schema_version": "1.1",
  "issue_number": 143,
  "pr_number": 200,
  "branch": "feat/143-thing",
  "base_ref": "main",
  "conflict_operation": "rebase",
  "capture_failed": false,
  "conflicting_files": [
    {
      "path": "internal/foo.go",
      "ours": "<the PR branch's version>",
      "theirs": "<the base's version>",
      "ours_present": true,
      "theirs_present": true,
      "ours_mode": "100644",
      "theirs_mode": "100644"
    },
    {
      "path": "vendor/sub",
      "ours": "",
      "theirs": "",
      "ours_present": true,
      "theirs_present": true,
      "ours_mode": "160000",
      "theirs_mode": "160000",
      "ours_commit": "0f1e2d3c4b5a69788796a5b4c3d2e1f009182736",
      "theirs_commit": "9182736450f1e2d3c4b5a69788796a5b4c3d2e1f"
    }
  ],
  "created_at": "2026-06-25T00:00:00Z"
}
```

## Configuration Reference

| Config Key                                               | Type    | Default | Env Override                                    | Description                                                                       |
| -------------------------------------------------------- | ------- | ------- | ----------------------------------------------- | --------------------------------------------------------------------------------- |
| `pipeline.max_backtracks`                                | integer | `1`     | `NIGHTGAUGE_PIPELINE_MAX_BACKTRACKS`            | Max backward transitions per run                                                  |
| `model_routing.max_escalations_per_stage`                | integer | `1`     | `NIGHTGAUGE_PIPELINE_MAX_ESCALATIONS_PER_STAGE` | Max model escalations per stage per run                                           |
| `pipeline.recovery.conflict_recovery.enabled`            | boolean | `true`  | —                                               | Gate the conflict-recovery loop (#4072)                                           |
| `pipeline.recovery.conflict_recovery.max_dev_redispatch` | integer | `2`     | `NIGHTGAUGE_CONFLICT_MAX_REDISPATCH`            | Max feature-dev re-dispatches on a `CONFLICT_RESOLUTION_NEEDED` before escalating |

See [CONFIGURATION.md](CONFIGURATION.md) for full documentation of each option,
including YAML examples and environment override syntax.

## Record vs. Backtrack: Deferrable Discovered Work

feature-planning, feature-dev and feature-validate regularly find real work
outside the issue: an adjacent bug, a refactor, a test that also fails on
`main`, a review finding the issue never asked about. Widening the change to
absorb it, or dropping it, are both wrong. Each stage applies one rule:

> **Must this change land for THIS issue's acceptance criteria to hold?**
> Yes → emit `SCOPE_DISCOVERED` (backtrack to feature-planning).
> No → record it with `nightgauge discovered-work record` and continue.

The stages link here and do not restate the rule. Recorded work is not
implemented in the current change and does not count toward the
`SCOPE_DISCOVERED` file threshold. Record only real, actionable work: style
nits and pure boundary statements ("no UI changes") are not recorded.

```bash
nightgauge discovered-work record \
  --issue "$ISSUE_NUMBER" \
  --source-stage feature-dev \
  --summary "One line, at most 200 chars; becomes the issue title" \
  --evidence "path/to/file.go:42 — what was observed" \
  --suggested-type chore \
  --suggested-priority medium \
  --suggested-size S \
  --candidate-file path/to/file.go \
  || echo "discovered work not recorded (non-fatal)"
```

- `--source-stage`: `feature-planning`, `feature-dev` or `feature-validate`.
- `--evidence` repeats (1-10); `--candidate-file` repeats (at most 20).
- `--suggested-type`: `feature|bug|docs|chore|spike`; `--suggested-priority`:
  `critical|high|medium|low`; `--suggested-size`: `XS|S|M|L|XL`.
- The command prints the record id (`dw-…`), or `<id> already recorded` — the
  id hashes stage and summary, so a retry is idempotent.
- Recording is best-effort. A refused record names the bad field; log it and
  continue. Recording never fails a stage.

Records land in `discovered-work-{N}.json` in the clone's pipeline state
directory (ADR 027), outside the worktree. `nightgauge discovered-work list`
and doctor check NGD050 surface them until the materializer files them.

| Stage            | Trigger                                                         | Record, not backtrack, when              |
| ---------------- | --------------------------------------------------------------- | ---------------------------------------- |
| feature-planning | An actionable `## Out of Scope` entry (concrete follow-up work) | Always — out-of-scope work is deferrable |
| feature-dev      | An adjacent bug, refactor or cleanup noticed while implementing | The ACs hold without it                  |
| feature-validate | A test that also fails on `main` (pre-existing failure)         | Always — the failure predates the change |
| feature-validate | An independent-review `major` outside the `correctness` pass    | Routed by `nightgauge review record`     |

`nightgauge followup materialize` files the records that survive dedupe (a
marker already filed, open discovered work, an exact open title) and
subsystem folding. Three rules shape what it files (#3992, #4314):

- **Review findings go onto their parent.** A record from a review producer
  (source stage `producer:*`) whose parent issue is still open and carries no
  `type:epic`, `owner-action` or `blocked` label is appended to the parent as
  a new part, before any subsystem lookup: the parent runs again and picks it
  up. A closed or excluded parent falls back to folding or filing. A
  feature-planning out-of-scope entry is never appended to its own parent.
- **One edit per issue.** All the parts a run adds to one issue, parent or
  subsystem, are written in a single body edit. If that edit fails, none of
  those records is decided: they stay in the capture and the error
  names them all. A record that would push the body past GitHub's 65,536-character
  limit is left out of the edit and filed with the run's unmatched records.
- **A run's records are filed together.** Two or more unmatched records from
  one run become one issue, at most six records each; records past the sixth
  start another. A record with no run id is filed on its own. The most urgent
  record (first among equals) supplies the issue's title, summary, type,
  priority and size, and each other record is a part with its own marker and
  criteria,
  reported `folded` with the new issue's number. The filing cap counts a
  combined issue once, and a refused issue keeps all its records in the
  capture. Re-running files nothing new: each part's marker is in the issue.

## When NOT to Emit Feedback Signals

Feedback signals are reserved for **upstream structural problems** that require
discarding the current approach and starting over. They are not general-purpose
error reporting.

**Do NOT emit a signal when:**

- A test flakes or fails transiently — this is not a plan problem
- A file already exists with the right content — not `SCOPE_DISCOVERED`
- Uncertainty about one minor detail that can be resolved by reading an existing
  file in the repo
- A warning condition is already handled gracefully by the existing
  implementation
- The implementation required renaming a parameter or using an alternative
  method with the same purpose (reasonable adaptation, not a structural
  mismatch)
- 1–2 extra files were touched beyond what was planned (normal implementation
  variance)
- The discovery is real but this issue's acceptance criteria hold without it —
  record it instead; see
  [Record vs. Backtrack](#record-vs-backtrack-deferrable-discovered-work)

**Severity guidance:**

- Use `severity: "warning"` for `COMPLEXITY_UNDERESTIMATED` when the plan _can_
  still be executed but architectural complexity was higher than anticipated.
  Warning signals are logged by the orchestrator but trigger no automatic
  action.
- Use `severity: "blocking"` for `COMPLEXITY_UNDERESTIMATED` only when the plan
  _cannot_ be executed without revision.
- All other signal types should default to `blocking` when they accurately
  describe the situation.

**Decision threshold for `SCOPE_DISCOVERED`:** Only emit when 3 or more files
beyond the plan's scope were required by the acceptance criteria. Under this threshold, implementation
variance is expected and does not warrant replanning.

**Decision threshold for `PLAN_REVISION_NEEDED`:** Only emit when a core API,
class, or function the plan specified is entirely absent from the codebase and
no reasonable adaptation preserving functional intent is possible.

## Adaptive Policy Engine (Continuous Feedback)

The feedback mechanisms described above operate **within a single pipeline run**
— a signal is emitted, the orchestrator backtracks or escalates, and the run
continues. The Adaptive Policy Engine operates at a different timescale: it is a
**post-pipeline, macro-level feedback loop** that converts accumulated health
analysis into persistent configuration changes over days and weeks.

Where intra-run feedback signals address immediate plan or model failures, the
Adaptive Policy Engine addresses systemic trends:

| Aspect        | Intra-Run Signals                | Adaptive Policy Engine                 |
| ------------- | -------------------------------- | -------------------------------------- |
| Timing        | Within a single pipeline run     | After each pipeline completes          |
| Scope         | Single issue                     | All historical runs                    |
| Output        | Backtrack or model escalation    | Configuration changes in `config.yaml` |
| Lifecycle     | Cleared at run end               | Persisted to self-tuning log           |
| Reversibility | Automatic (orchestrator-managed) | Auto-rollback within 10 runs           |

The Adaptive Policy Engine forms a **closed control loop**: health analysis
outputs become policy decisions, policy decisions adjust configuration, adjusted
configuration changes pipeline behavior, changed behavior produces new health
data. This loop operates continuously without human intervention.

Five subsystems drive adaptive behavior:

1. **Auto-tune** — Adjusts model complexity thresholds based on routing
   performance data
2. **Health-Gated Policies** — Applies temporary per-run overrides (retry
   budget, model escalation) when health scores fall below thresholds
3. **Auto-Rollback** — Reverts auto-tune changes when post-change health
   degrades by ≥ 10 points
4. **Efficiency Adjustment** — Scales token budgets ±10% (capped at ±15%) based
   on efficiency trends
5. **Experiment Evaluation** — Concludes A/B model experiments when either group
   accumulates ≥ 10 runs and the treatment meets success criteria

See [docs/ADAPTIVE_PIPELINE.md](ADAPTIVE_PIPELINE.md) for the complete
reference: decision types, guardrail values, health tier thresholds, experiment
evaluation criteria, configuration options, and troubleshooting.

## Author

nightgauge
