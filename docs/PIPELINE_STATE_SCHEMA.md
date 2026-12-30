# Pipeline State Schema

Catalog of every JSON schema in the clone's pipeline state directory
(`nightgauge layout path pipeline`), the durable write contract that produces
them, and the migration semantics for upgrades. Introduced by Issue #3238
(Gap 1 — graceful pipeline stop with durable, resumable per-stage context
state).

The pipeline state directory resolves to `<git-common-dir>/nightgauge/pipeline/`:
`.git/nightgauge/pipeline/` for a normal clone, and the main clone's directory
for every linked worktree, which shares it. It lives inside the git directory,
so it is never committed
([ADR-024 § 7](decisions/024-data-and-state-layout.md#7-per-clone-and-per-checkout-data)).
Obtain the path from the binary (`nightgauge layout` prints the whole layout as
JSON; see [GO_BINARY.md](GO_BINARY.md)) rather than hard-coding it. Agents and
scripts write here through `nightgauge layout write pipeline <name>` (or
`nightgauge layout append`), never by path.

`run-state.json` is the exception. It is one unkeyed file per checkout, so it
lives in the checkout's own git directory, `<git-dir>/nightgauge-worktree/`:
`.git/nightgauge-worktree/run-state.json` for the main checkout, and
`.git/worktrees/<name>/nightgauge-worktree/run-state.json` for a linked
worktree. Read it at `nightgauge layout path checkout run-state.json`; the
same directory holds the other run-control singletons (`current-run.json`,
`batch-state.json`, `queue-state.json`).

> **Single source of truth**: `run-state.json` is the canonical lifecycle
> record per checkout. Every file in the pipeline state directory is a
> per-stage context handoff (read-only after the producing stage's rename
> completes). The TypeScript SDK and the Go binary both write the same
> on-disk format using the same atomic+fsync contract.

## Table of contents

- [Atomic write contract](#atomic-write-contract)
- [Lifecycle state machine](#lifecycle-state-machine)
- [Schema catalog](#schema-catalog)
- [Schema versioning rules](#schema-versioning-rules)
- [First run after upgrade (pre-Gap-1 migration)](#first-run-after-upgrade-pre-gap-1-migration)
- [History archive layout](#history-archive-layout)
- [Recovery decision tree](#recovery-decision-tree)
- [References](#references)

## Atomic write contract

Every JSON file in the pipeline state directory, and `run-state.json` in the
checkout directory, is written via:

```
write-temp → fsync(file) → rename → fsync(parent dir)
```

A reader observes either the previous version or the new version — never
partial JSON, even on power loss between rename and the next disk flush.

| Runtime    | Helper                                              | File                                                    |
| ---------- | --------------------------------------------------- | ------------------------------------------------------- |
| TypeScript | `atomicWriteJSON(filePath, content)`                | `packages/nightgauge-sdk/src/context/ContextManager.ts` |
| Go         | `runstate.AtomicWriteFile(target, data, perm)`      | `internal/runstate/persist.go`                          |
| Go         | `state.AtomicWriteFile(target, data, perm)` (alias) | `internal/state/runtime_state.go`                       |

Directory fsync is best-effort: macOS treats it as a no-op and Windows /
some FUSE mounts disallow opening a directory as a file. EISDIR/EINVAL/
ENOTSUP/EPERM are swallowed; any other error fails the write.

See ADR-004 (`.nightgauge/knowledge/features/3238-graceful-pipeline-stop-with-durable/decisions.md`) for why this contract applies to every JSON write
under the directory rather than only to `run-state.json`.

## Lifecycle state machine

```
              ┌──────────┐
              │ (start)  │
              └────┬─────┘
                   ▼
              ┌──────────┐  stop      ┌──────────┐  resume
              │ running  │ ─────────▶ │  paused  │ ───────────────┐
              │          │ ◀───────── │          │                 │
              │          │            │          │ ─── discard ─┐  │
              │          │            └──────────┘              │  │
   pr-merge ──┼────▶ ┌──────────┐                               │  │
   succeeds   │      │completed │ (terminal)                    │  │
              │      └──────────┘                               │  │
              ▼                                                 ▼  │
         ┌─────────┐                                       ┌──────────┐
         │ aborted │ ─────────── discard ─────────────────▶│discarded │
         └─────────┘                                       │(terminal)│
                                                           └──────────┘
```

Allowed transitions:

| from        | to                                 |
| ----------- | ---------------------------------- |
| `running`   | `paused` · `completed` · `aborted` |
| `paused`    | `running` · `discarded`            |
| `aborted`   | `discarded`                        |
| `completed` | (terminal)                         |
| `discarded` | (terminal)                         |

**Stop NEVER deletes** branches, worktrees, or context files. Discard is
the only destructive transition.

## Schema catalog

| Filename                    | Schema (Zod)                   | Schema (Go)               | Owning stage / writer                     |
| --------------------------- | ------------------------------ | ------------------------- | ----------------------------------------- |
| `run-state.json` (checkout) | `RunStateSchema` (1.0)         | `runstate.RunState` (1.0) | `RunStateManager` (TS + Go)               |
| `issue-<N>.json`            | `IssueContextSchema`           | (read by Go scheduler)    | `/nightgauge-issue-pickup`                |
| `planning-<N>.json`         | `PlanningContextSchema`        | —                         | `/nightgauge-feature-planning`            |
| `dev-<N>.json`              | `DevContextSchema`             | —                         | `/nightgauge-feature-dev`                 |
| `validate-<N>.json`         | `ValidateContextSchema`        | —                         | `/nightgauge-feature-validate`            |
| `pr-<N>.json`               | `PRContextSchema`              | —                         | `/nightgauge-pr-create`                   |
| `feedback-<N>.json`         | `FeedbackContextSchema`        | —                         | `/nightgauge-feature-validate` (signals)  |
| `epic-context-<E>.json`     | `EpicContextSchema`            | —                         | wave orchestrator                         |
| `runtime-<N>-<runId>.json`  | (Go only) `state.RuntimeState` | `state.RuntimeState`      | Go scheduler                              |
| `workflow-<runId>.jsonl`    | `JournalRecord` (append-only)  | —                         | `WorkflowExecutor` (orchestration engine) |

### Workflow journal (`workflow-<runId>.jsonl`)

When a stage runs through the multi-agent orchestration engine (see
[docs/WORKFLOW_ORCHESTRATION.md](WORKFLOW_ORCHESTRATION.md)), the
`WorkflowExecutor` writes one append-only journal per run alongside the context
files. It is **not** a context handoff file — it is a durable replay log:

- One `JournalRecord` (`{ event }`) per `WorkflowEvent` emission, in emission
  order. `event` is the canonical `schemaVersion: 4` node (`WorkflowRun` /
  `WorkflowPhase` / `SubAgentNode` / `JudgeVerdict`) verbatim, and it is the
  record's **only** key — a test pins that exactly. The record also carried a
  `heartbeatMs` liveness stamp until #475, when it was removed along with its
  sole reader (`isRunLive`, zero callers); run liveness is answered from the
  scheduler's runtime registry (ADR 017), never from this file.
- `resume(runId)` replays the journal to rebuild the node tree, re-emits the
  historical events so a fresh consumer sees the whole run, then re-dispatches
  **only** the not-yet-terminal nodes; completed agents replay their (sanitized)
  `outputRef` instead of re-running. A torn final line from a crash is skipped,
  not fatal.
- The same node tree is mirrored server-side as `workflow_nodes` on the
  platform's `/v1/workflows` SSE stream.

### Run-state envelope (`run-state.json`)

| Field               | Type                                                             | Notes                                                                  |
| ------------------- | ---------------------------------------------------------------- | ---------------------------------------------------------------------- |
| `schema_version`    | `string` matching `^\d+\.\d+$`                                   | Currently `1.0`.                                                       |
| `issue_number`      | `number` ≥ 0                                                     |                                                                        |
| `state`             | `running` \| `paused` \| `completed` \| `discarded` \| `aborted` |                                                                        |
| `run_id`            | UUID v7                                                          | Time-ordered (sortable). Stable across pause/resume; new run = new id. |
| `attempt_number`    | `number` ≥ 1                                                     | Incremented on resume.                                                 |
| `completed_stages`  | `Stage[]`                                                        | Pure log of successful per-stage renames.                              |
| `resume_from_stage` | `Stage` \| `null`                                                | Stage the next attempt enters: the executing stage while `running`.    |
| `current_stage`     | `Stage` \| `null`                                                | Stage a `running` run is executing; cleared when it leaves `running`.  |
| `worktree_path`     | absolute `string` \| `null`                                      | Stop preserves; discard removes.                                       |
| `branch`            | `string`                                                         | Feature branch attached to the run.                                    |
| `created_at`        | RFC 3339                                                         |                                                                        |
| `updated_at`        | RFC 3339                                                         | Refreshed on every transition.                                         |
| `reason`            | `string` \| `null`                                               | Populated for paused/aborted/discarded.                                |
| `recoverable`       | `boolean` \| `null`                                              | Distinguishes recoverable failures from structural mismatches.         |
| `recovery_actions`  | `string[]` \| `null`                                             | Surface for the Gap 2 recovery UX.                                     |
| `attempts`          | `Attempt[]`                                                      | Per-attempt metadata (PID, host_id, last_stage).                       |

### Runtime snapshot (`runtime-<N>-<runId>.json`)

Written **only by the Go scheduler**. There is no TypeScript writer, so the
"both write the same on-disk format" note at the top of this document does not
apply to this one file — the extension has three readers and no writer. The same
bytes are also the `state` payload on the `pipeline.stateChanged` IPC event, so
this table describes the wire shape as well as the file.

`docs/decisions/017-runtime-identity-keying.md` § 8 documents the **filename**,
the discovery regex and the atomic-write contract. This section documents the
**field shape**, which nothing did before (#1012).

**Two things a reader assumes and gets wrong:**

1. **There is no `status` field.** Of the 56 top-level fields, none is named
   `status` — the lifecycle lives in `terminal` / `terminalAt` /
   `terminalOutcome` and `abandoned` / `abandonedAt` / `abandonedReason`.
   (`status` appears only _nested_, on `license` and on each `phaseHistory[]`
   entry.)
2. **On the happy path the file does not flip to a terminal value — it
   disappears.** `SealAndRemove` writes the terminal-stamped snapshot and
   `os.Remove`s that same path inside one critical section, so a watcher waiting
   to observe `terminal: true` on disk will usually observe a deletion instead.
   The durable record of a finished run is the **history record**
   (`history/<YYYY-MM-DD>.jsonl`, field `outcome`), not this file.

| Group          | Fields                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| -------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Identity       | `repo`, `issueNumber`, `itemId`, `title`, `body`, `branch`, `runId`, `requestedAdapter`, `requestedModel`, `remoteRunId`, `visibility`, `partialRerun`                                                                                                                                                                                                                                                                                                                      |
| Lifecycle      | `terminal`, `terminalAt`, `terminalOutcome`, `abandoned`, `abandonedAt`, `abandonedReason`, `paused`, `partialNoOp` (cleared when a stage begins)                                                                                                                                                                                                                                                                                                                           |
| Position       | `stage`, `startedAt`, `stageStart`                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| Process        | `pid`, `ownerPid`, `worktreeDir`                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| Totals         | `inputTokens`, `outputTokens`, `totalCostUsd`, `authoritativeChangeClass`, `actualLinesChanged`, `budgetEstimate`                                                                                                                                                                                                                                                                                                                                                           |
| Progress       | `completedStages`, `supersededStages`, `skippedStages`, `phaseHistory`, `supersededPhaseHistory`, `stageErrors`, `stageHostSlept`, `stageOperatorStopped`, `retryCount`, `escalationHistory`, `ralphIterations`, `backtracks`                                                                                                                                                                                                                                               |
| Per-stage maps | `stageModes`, `stageAdapters`, `stageModels`, `stageServedModels`, `stageOpenCodeSessions`, `stageModelIdentities`, `stageEndpointFailovers`, `stageContexts`, `stageEfforts`, `stageThinking`, `stageServedEfforts`, `stageServedThinking`, `stagePluginVersions`, `stageModelSelectionModes`, `stageExecutionPaths`, `stagePuntReasons`, `stageProviderAuth`, `stageGateResults`, `stageAnomalies`, `stageRecoveryAttempts`, `stageOutputTails`, `terminatingStageTokens` |
| Outcome        | `gateResults`, `prUrl`, `mergedPr`, `mergeNoOp`, `resumedAtMerge`, `readyWithheld`, `mergedCommitSha`, `mergedAt`, `partialDelivery`, `mainCheckVerdict`, `mainCheckFailing`, `license`, `licenseExpiredMidRun`, `toolCalls`, `modelRefusalFallbacks`                                                                                                                                                                                                                       |
| Lineage        | `lastLineage`, `stageLineages`, `handoffEvents`                                                                                                                                                                                                                                                                                                                                                                                                                             |

`lastLineage`, `stageLineages` and `handoffEvents` are the session lineage
(#55, `internal/state/lineage_state.go`). `lastLineage` is the previous
dispatch's lineage key and holds the salted account hash, so it stays in this
local snapshot. History receives only `stageLineages` (as
`model_selection.lineage_id`, `resume_attempted` and `resume_accepted`) and
`handoffEvents` (as `handoff_events`).

`backtracks` are the run's backward stage transitions (#3081), written by the
scheduler's backtrack engine or by `pipeline.recordBacktrack`. History receives
them as `backtracks`, beside `planned_files` from `planning-<N>.json`. Recording
one also moves every completed stage from the target up to and including the
origin to `supersededStages`, and the snapshot is saved at once (#2844). Entries
in `stageErrors` stay: a failed stage is failed until an attempt succeeds.

`requestedAdapter` / `requestedModel` are a remote run request's pin (#1656,
ADR-022 § 2): the adapter and model a dashboard or mobile trigger asked the run
to execute on. Set once when the run starts, absent on every other run, and
never rewritten: a cap-hop shows as `stageAdapters` / `stageModels` differing
from them.

`budgetEstimate` is the pre-flight cost estimate (`usd`, `source`, `provider`,
`ceiling_usd`) the scheduler dispatched the run against (#4144). Absent when no
estimate was made. History receives it as `budget_estimate`.

`remoteRunId` is the platform run id of the trigger the run serves (#2339),
set once, either from the first stage transition that carries it or at run
start from the queue item's served remote run (`QueueItem.RemoteRunID`, as a
headless `serve` sets it for a trigger it executes, #3586), and absent on every
run no trigger started. It is correlation, not the run's identity (ADR-017
Decision 2): when the queue item also carries a caller-minted `runId`, that id
is the run's id and takes precedence (#3605). A window that finds a paused
snapshot after a reload reads it to know which platform run it holds.

`visibility` is `private` when the member who started the run chose to keep it
private on the hosted service (#2400), and absent for a team run. It is raised
by the first transition, queue item or completion notice that says private and
never lowered, so a run rehydrated after a restart still uploads as private.
See [TELEMETRY_PRIVACY.md § Private runs](TELEMETRY_PRIVACY.md#private-runs).

`mainCheckVerdict` / `mainCheckFailing` are the post-merge observation of the
base branch (#1249): once the pipeline had merged, whether the merged PR head's
required checks passed on the merge commit's tree and the checks still running
on the merge commit went green (#2055) — `green` | `red` | `pending` (bounded wait ran out with
checks still running) | `no_checks` (none appeared within the grace) | `error` |
`skipped` — and the distinct failing check names when red. Only `green` means
main passed.

`mergeNoOp` is set when a run that resumed at pr-merge (`resumedAtMerge`) found the PR already
merged, so it did no work. `readyWithheld` is set when a partial delivery stays out of Ready
(#2878).

`mergedPr` is the run's PR number once the forge confirms it merged (#2730). The
run stays registered through its post-merge follow-up, still at stage `pr-merge`,
so this is what lets `autonomous status` read it as follow-up.

`terminalOutcome` has a closed vocabulary — `complete` | `cancelled` | `failed`
— shared deliberately with the extension path so the two cannot drift.

#### `stageHostSlept` — structured host-sleep verdict

`stageHostSlept` maps a stage to `true` when the scheduler measured the host
sleeping through that stage's most recent attempt and booked it `host_slept`
(#3158). It shares the current-attempt contract of `stageErrors`: only the
booking writes it, and a later plain stage error or a successful completion
clears it. Terminal-kind resolution reads this field; the `[host-slept]` text
in the stage error is display-only, so echoed output cannot forge the verdict.

#### `stageOperatorStopped` — structured operator-stop verdict

`stageOperatorStopped` maps a stage to `true` when its most recent attempt was
stopped by the operator (an extension Stop, a cancel that tore the run down, or
a pr-merge hand-back interrupted by an admission stop) and the scheduler booked
it `operator_stop` (#1848). It shares the current-attempt contract of
`stageHostSlept`. Terminal-kind resolution reads it ahead of the stage error,
which for a SIGTERM'd stage says nothing about why it exited.

#### `completedStages[]` vs `supersededStages[]` — `StageResult`

`completedStages` means **"stages whose most recent attempt completed"** — the
same current-attempt contract `stageErrors` carries. There are two clear sites:

- `RecordBacktrack` un-books every stage the rewind will repeat, so none of them
  reads _complete_ while it waits for its turn (#2844).
- `BeginStage` un-books the stage it starts, so a re-dispatched stage renders as
  _running_ for the whole of its second attempt, however it was re-dispatched.

The displaced entry is **moved**, never dropped: it goes to
`supersededStages`, which is the run's ledger of work that happened and was then
re-done, or is about to be. The distinction matters because two different questions used to share
one answer:

| Question                                 | Read                                       |
| ---------------------------------------- | ------------------------------------------ |
| What is this stage's state _now_?        | `completedStages`                          |
| What did this run _spend_?               | both — `RuntimeState.AllStageAttempts()`   |
| Has this run _ever_ completed stage _S_? | both — `RuntimeState.HasCompletedStage(S)` |

The durable history record derives `estimated_cost_usd` and
`tokens.per_stage` by summing per-attempt figures, so a spend reader that
consulted `completedStages` alone would under-report exactly the runs that
retried — biasing the calibration corpus low on the hardest issues while never
disagreeing with itself. `AllStageAttempts()` returns superseded attempts first,
then the standing ones, so chronological "last attempt wins" also holds for the
per-stage detail fields.

The reviewer processes that a stage starts are in none of these figures. The
history record lists them in `reviews`, one row each, and their cost is not part
of `tokens`: a forecast compares a run's stages with earlier runs' stages.

`supersededStages` is omitted from the JSON when empty, which is every run that
never backtracked.

#### `phaseHistory[]` — `PhaseRecord`

| Field         | Type               | Meaning                                                                  |
| ------------- | ------------------ | ------------------------------------------------------------------------ |
| `stage`       | `string`           | The pipeline stage this phase belongs to.                                |
| `name`        | `string`           | Kebab-case phase id, matching `PHASE_REGISTRY`.                          |
| `index`       | `int`              | The phase's position **in the registry**, not its arrival order (#1008). |
| `total`       | `int`              | The stage's registry phase count.                                        |
| `status`      | `string`           | See below.                                                               |
| `startedAt`   | RFC 3339           | When the phase began.                                                    |
| `completedAt` | RFC 3339 \| absent | Absent while running.                                                    |

`status` values and who writes each:

| Value        | Writer                                                               |
| ------------ | -------------------------------------------------------------------- |
| `running`    | `BeginPhase`                                                         |
| `complete`   | `CompletePhase`                                                      |
| `skipped`    | `SkipPhase` — a phase the stage chose not to run (#1026)             |
| `unreported` | `UnreportedPhase` — the stage ended having never reported it (#1246) |
| `failed`     | `FailPhase` — a phase that reported an error (#1026)                 |
| `abandoned`  | `CompleteStage` — still running when its stage ended (#1009)         |
| `superseded` | `SupersedePhase` — this ATTEMPT was displaced, not judged (#1850)    |
| `degraded`   | `CompleteStage` — did not succeed, on a stage that did (#1850)       |

`superseded` and `degraded` split what `failed` used to carry. `failed` is a
verdict on the WORK and belongs only to a phase that did not succeed and that
nothing re-attempts.

- **`superseded`** is a statement about one attempt: the deterministic runner
  stopped inside the phase and punted, and the LLM path is about to run the
  same phase for real. Recording that as `failed` is what produced #1850 —
  `pr-merge` punted, re-entered, merged the PR, exited 0, and still carried a
  `failed` `freshness-check` that no reader could tell from a genuine failure.
- **`degraded`** is the invariant's escape valve, written at `CompleteStage`
  when a `failed` phase survives onto a stage that exits 0 with an empty
  `stageErrors`. `pr-create`'s `write-context` is the real case: `pr-{N}.json`
  did not write, the PR exists, and the runner returns success-with-warning on
  purpose because `pr-merge` degrades to a punt when the file is missing. The
  record keeps its real start and duration and still says the phase did not
  succeed; what it drops is the claim that the run failed there.

Neither is a zero-width placeholder — both carry the attempt's real timestamps,
which is the whole distinction against `unreported`.

Until #1026 the first two were the only values any writer produced, even though
`skipped` was declared; and a phase that never completed stayed `running`
forever, which read as "the run is stuck here" long after the stage had moved
on. Both are now written, and the set above is pinned by a parity test — a value
added to the Go struct without being documented here fails the build.

### `phaseHistory[]` vs `supersededPhaseHistory[]`

`phaseHistory` carries the **current attempt** of every stage — the same
most-recent-attempt contract `completedStages` and `stageErrors` hold.
`BeginStage` is its only clear site. `RecordBacktrack` leaves it alone, so
between a rewind and the stage's next start the old rows stay here while the
stage is gone from `completedStages`. A reader must not take them for a running
stage.

It did not hold that contract until #1850. `BeginStage` un-booked a re-entered
stage's `StageResult` and left its phase records in place, so a second attempt
inherited the first one's verdicts: the stage header described attempt 2 while
the phase rows still described attempt 1, timestamps included. Worse, the rows
did not merely sit there — `SkipPhase` and `UnreportedPhase` are
first-writer-wins on stage+name, so a stale row **outranked** the new attempt
and silently discarded its honest record.

Displaced rows **move** to `supersededPhaseHistory` rather than being dropped,
for the same reason `supersededStages` exists: "what did the first attempt get
through before it punted?" is a real question, and the answer is only wrong
when it is presented as the current attempt's verdict.

Two invariants follow, both pinned by regression tests in
`internal/state/phase_stage_instance_test.go`:

- No `phaseHistory` entry's `startedAt` precedes its stage instance's
  `startedAt` (its `completedStages` entry).
- No stage with `exitCode: 0` and an empty `stageErrors` entry carries a phase
  with status `failed`.

## Schema versioning rules

`schema_version` is a `<major>.<minor>` string on every pipeline JSON file.

- Same major + file minor ≤ reader minor → **accept**.
- Same major + file minor > reader minor → readers tolerate extra optional
  fields via `.nullish()`. The `ContextManager` global gate is **major-only**;
  per-schema strict-minor enforcement lives on `run-state.json` via
  `RunStateManager`.
- Major mismatch → hard error: `SchemaVersionMismatch` (TypeScript) /
  `runstate.IsSchemaCompatible() == false` (Go). The error points the user
  at this document.
- Missing `schema_version` is treated as `1.0` for compatibility with
  pre-Gap-1 files.

The reader's expected version is kept in:

- TypeScript: `READER_SCHEMA_VERSION` in `ContextManager.ts`.
- Go: `runstate.SchemaVersion`.

## First run after upgrade (pre-Gap-1 migration)

When the new code runs against a checkout written by the old code (no
`run-state.json`, context files without `schema_version`), we **do not**
attempt implicit migration — see ADR-002.

Behavior:

1. `RunStateManager.detectResume()` returns `kind: "orphaned"` with
   `choices: ["restart", "manual-pickup"]`.
2. The orchestrator surfaces this via the IPC channel; the user (or the
   autonomous orchestrator's skip-and-log path) chooses how to proceed.
3. No on-disk content migration is performed — the user explicitly chooses
   `restart` (archive + new run) or `manual-pickup` (treat as a fresh
   pickup).

Rationale: the pre-Gap-1 state cannot reliably tell us which stage was last
completed (no atomic write guarantee), so any implicit migration is
guessing. A loud `orphaned` record is honest about the uncertainty and gives
the user agency.

## History archive layout

On terminal success (`pr-merge` finishes) or on `discarded`, every live
context file for the issue is moved into:

```
<git-common-dir>/nightgauge/pipeline/history/<run_id>/
├── issue-<N>.json
├── planning-<N>.json
├── dev-<N>.json
├── validate-<N>.json
├── pr-<N>.json
└── run-state.json   # final snapshot — terminal state
```

The `<run_id>` is the UUID v7 from `run-state.json` (sortable by start time).
The pipeline-history walker (`internal/cmd/batchfailures/extractor.go`)
reads both the daily JSONL files (`history/<YYYY-MM-DD>.jsonl`) and the per-run
directories. The daily files are **not** legacy: `state.WriteV2` documents itself
as the primary write path for the Go scheduler and writes exactly that filename
(#1012). Note the daily file is a LOCAL calendar day (`time.Now()`), while
`exit-records/` stamps a UTC day — the two directories do not line up.

## Recovery decision tree

When the orchestrator (Go scheduler or VSCode extension) starts, it runs
`detectResume(baseDir, branch, hasContextFiles)` and branches:

```
                       ┌─────────────────────────┐
                       │ run-state.json exists?  │
                       └─────────────┬───────────┘
                                     │
                  ┌──────────────────┼──────────────────┐
                  │ no               │                  │ yes
                  ▼                  │                  ▼
       ┌──────────────────┐          │          ┌─────────────────┐
       │ branch / context │          │          │ state == ?      │
       │ files present?   │          │          └────────┬────────┘
       └────────┬─────────┘          │                   │
                │                    │      ┌────────────┼────────────┐
       no       │       yes          │      │            │            │
       ▼        ▼        ▼           │      ▼            ▼            ▼
   ┌──────┐  ┌──────────────────┐   │  running       paused        aborted
   │fresh │  │orphaned          │   │      │            │            │
   └──────┘  │choices: restart, │   │      ▼            ▼            ▼
             │         manual-  │   │  refuse +     resume |    restart |
             │         pickup   │   │  PID check    restart |    discard
             └──────────────────┘   │               discard
                                    │
                                    ▼
                             completed/discarded
                                    │
                                    ▼
                                  fresh
```

## Concurrent-run detection

Detection uses an atomic CAS on `run-state.json` — no OS-level file
locking. See ADR-003.

1. Read `run-state.json`.
2. If `state == "running"` and the most recent attempt's PID is alive
   (signal 0 / `process.kill(pid, 0)`), refuse with `ConcurrentRunRefused`.
3. If the PID is dead, the existing record is treated as a stale writer and
   the new run takes over (`MarkRunning` with `force: false` succeeds).
4. The user-driven CLI may pass `--force-concurrent` to bypass step 2; the
   autonomous orchestrator never does.

## References

- ADR-001 / ADR-002 / ADR-003 / ADR-004 / ADR-005 — see
  `.nightgauge/knowledge/features/3238-graceful-pipeline-stop-with-durable/decisions.md`
- `docs/CONTEXT_ARCHITECTURE.md` — per-stage handoff schemas in detail
- `docs/PIPELINE_EXECUTION.md` — interactive vs headless execution
- `docs/GO_BINARY.md` — `nightgauge run state` subcommand reference
- Issue #3238 — this work
- Issue #3237 — the precipitating incident this fixes
