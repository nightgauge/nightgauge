# Adaptive Pipeline (Runtime Integration Removed)

The adaptive policy / auto-tune **runtime integration was removed from the
extension** in the dashboard cleanup initiative. The system automatically
rewrote `config.yaml` after every pipeline run — adjusting model thresholds,
budgets, retry policies, timeouts, and routing overrides. This created opacity
and complexity that didn't justify its value.

The underlying SDK library classes are retained for analysis and platform use
(see "What Was Retained in the SDK" below).

## What Was Removed from the Extension

- Auto-tune threshold adjustments in PostPipelineAnalyzer
- Adaptive policy dashboard panel and health widget integration
- `SelfTuningLogger` — JSONL audit trail for auto-tune changes (fully removed)
- 8-component weighted health score (simplified to 4 components)
- All runtime invocations of `AdaptivePolicyEngine`, `AutoRollbackEngine`, and
  `ExperimentEvaluator` from the extension

## What Was Retained in the SDK

The following classes remain in `packages/nightgauge-sdk/src/` with full
test suites. They are exported for offline analysis, platform integration, and
future re-enablement — they are simply no longer called at runtime by the
extension:

- **AdaptivePolicyEngine** (`services/AdaptivePolicyEngine.ts`) — policy
  decision generation, budget rebalancing, recurring adjustment logic
- **AutoRollbackEngine** (`services/AutoRollbackEngine.ts`) — health degradation
  detection and rollback logic
- **ExperimentEvaluator** (`analysis/ExperimentEvaluator.ts`) — A/B experiment
  evaluation

## What IS Currently Active in the Extension

- **HealthActionService** — evaluates health dimensions and triggers
  health-gated tier actions
- **PipelinePolicyOverrides** — applies static policy overrides to pipeline
  configuration (no auto-tuning)
- **Health-gated tiers** — pipeline behavior adapts based on health score
  thresholds, but thresholds are fixed in configuration (not auto-adjusted)

## What Was Kept

- **Model routing display** (read-only) — shows which model was selected for
  each stage
- **Cost tracking** — per-issue and per-run cost aggregation
- **Failure pattern detection** — identifies recurring failure categories
- **Outcome recording** — records pipeline outcomes for complexity calibration
- **Complexity model + calibration** — predicts issue effort from history
- **Pipeline history** — execution history for analysis
- **Health score** — simplified to 4 components: Success Rate, Cost Trend,
  Reliability, Cache Hit Rate
- **Gate effectiveness** — tracks quality gate hit rates
- **Skill effectiveness** — tracks impact of SKILL.md changes

## Go-Path Performance Mode

The Go scheduler reads the checkout's `performance-mode.yaml`
(`nightgauge layout path checkout performance-mode.yaml`) on every routing
call via `resolvePerformanceMode()` in `internal/intelligence/routing/performance_mode.go`.
This ensures mode changes take effect on the next pickup without restarting the
binary.

### Precedence

1. `NIGHTGAUGE_PERFORMANCE_MODE` environment variable (highest)
2. `performance-mode.yaml` in the checkout's git directory
   (`.git/nightgauge-worktree/` for the main checkout)
3. `elevated` default (no model overrides applied)

### Mode Effects

| Mode         | Lightweight stages (`issue-pickup`, `pr-create`, `pr-merge`) | Development stages (`feature-planning`, `feature-dev`, `feature-validate`) |
| ------------ | ------------------------------------------------------------ | -------------------------------------------------------------------------- |
| `efficiency` | Haiku                                                        | Sonnet                                                                     |
| `elevated`   | No override (complexity-based selection)                     | No override (complexity-based selection)                                   |
| `maximum`    | Opus                                                         | Opus                                                                       |

When a non-elevated mode is active, the routing `Reasoning` field is annotated
with `(performance-mode: <mode>)` so it is visible in cost estimates and logs.

### File Ownership

The VSCode extension writes the checkout's `performance-mode.yaml` via the
performance mode UI. The Go binary only reads it — never writes it. The TypeScript
`skillRunner.ts` path reads the same file via `getPerformanceMode()` in
`monitoringResolver.ts`, so both execution paths now honor the same user
preference.

## Progress-Based Runaway Detection (Issue #3783)

Replaces the dollar-ceiling hard-kill with semantic forward-progress awareness.
A stage is killed only when no new progress signal arrives within a sliding
time window — so a genuinely active-but-expensive stage runs to completion while
a cheap infinite loop is stopped quickly.

### How It Works

`ProgressMonitor` (in `packages/nightgauge/src/utils/progressMonitor.ts`)
tracks five signal types:

| Signal type     | When recorded                                          |
| --------------- | ------------------------------------------------------ |
| `phase_marker`  | `<!-- phase:start ... -->` detected in output          |
| `file_change`   | Bash command matching write/commit patterns            |
| `ci_progress`   | `CI_PROGRESS:` JSON line detected in stderr            |
| `distinct_tool` | New unique tool signature (toolName + first 200 chars) |
| `commit`        | `git commit` command observed                          |

`distinct_tool` uses deduplication: repeated identical tool signatures (same tool
name + input prefix) are ignored and do NOT reset the no-progress window. This
catches the "reads the same file in a loop" runaway pattern.

### Kill Logic

`progressMonitor.check(costUsd)` is called on the 30-second stall ticker. It
returns `shouldKill: true` when:

1. `enabled: true` (master toggle)
2. `costUsd >= minCostToActivateUsd` (default $0.50 — prevents false kills on
   short/cheap stages)
3. `Date.now() - lastProgressMs > noProgressWindowMs` (default 2 min)
4. `Date.now() - lastActivityMs > noProgressWindowMs` — the **activity gate**
   (Issue #128), see below
5. `observeOnly: false` (maximum performance mode forces this to true — warns but
   never kills)

### Activity Gate (Issue #128)

Productive signals are _artifact_ signals, but the terminal phase of every stage
— final verification, scope-tidying, the self-assessment epilogue — produces no
artifacts by definition. Under a productive-signals-only rule that phase is
indistinguishable from a wedged process, so the monitor was most likely to fire
exactly when a stage was closest to succeeding. A `feature-dev` stage was killed
153s into precisely that phase, after 3 productive signals and a complete
implementation.

The monitor therefore keeps a second clock, `lastActivityMs`, advanced by every
**novel** tool invocation (and by every productive signal). The plain
no-progress kill requires both clocks to be cold. "Novel" is load-bearing:
repeated identical tool signatures are deduplicated before they reach the
activity clock, so a spin loop is still killed, and a wedged process — which
issues no tool calls at all — is killed on exactly the schedule it was before.

The gate defers the no-progress kill; it cannot disable it. The churn detector
(below), the stage hard-cap, and the catastrophic cost backstop all still fire
against a busy-but-unproductive stage. When the gate defers a kill, skillRunner
logs `[runaway-progress-activity-gate]` once so the deferral is visible in a
retro.

### Nx Stall-Multiple Escalation (#3851, gated in #161)

The escalating stall warnings (2×, 3×, … the warn threshold) used to be a pure
no-op. #3851 turned the Nth into a kill: at `NX_RUNAWAY_KILL_MULTIPLE` (8×) with
no productive progress over the window, skillRunner escalates to the runaway
kill machinery. This is a **derived** wall-clock ceiling —
`stall warn threshold × 8`, so 40 min for `feature-validate` (300s default) and
80 min for `feature-dev` (600s default) — that exists in no config file.

As shipped it called the kill in force mode, which bypassed
`ProgressMonitor.check` entirely: not just the progress window, but the cost
activation floor and the #128 activity gate with it. #161 recorded the result —
two `feature-validate` stages killed at exactly 2400s with `idle_ms_at_exit` of
376ms and 621ms, one of them having already built, validated, committed, and
reached its final `git push`. The kill even reported the monitor's _non-kill_
sentence ("cost $0.0000 below activation threshold $0.5") as its termination
reason.

The Nx path is now activity-gated on the same clock as the plain no-progress
kill: a stage that issued a novel tool call inside the window is working, not
looping, and is not killed. Deferrals log `[runaway-nx-activity-gate]` once. A
kill that does fire names its ceiling (`nx-stall-multiple`) and value in the
stage-exit record — see
[STAGE_EXIT_DIAGNOSTIC.md § Kill Ceilings](STAGE_EXIT_DIAGNOSTIC.md#kill-ceilings-161).
Churn is still bounded by the churn detector below, which counts distinct tool
signatures rather than clocks and is deliberately not gated.

### Churn Detector

A non-converging stage spins through many distinct tool signatures while making
no productive progress. The churn detector kills when cost is past the
activation floor, distinct-tool signatures have climbed by
`churn_tool_threshold` (default 40) since the last productive signal, and the
productive window has elapsed. It is deliberately **not** activity-gated —
killing a stage that is busy but not converging is its entire purpose (#3811:
530 tool calls, 0 commits, $112).

### External Progress (#1488)

Every clock above reads the agent's own message stream, so all of them go cold
in the one case where the stage is behaving perfectly: it started a long
external process and is waiting for it. Two `feature-validate` runs in a
downstream workspace repository proved it: one issue was killed twice inside 90
minutes with a Playwright suite mid-run — once by the churn detector (40
`tail`/`ps` polls), once by the no-progress window — and another was killed at
810s with its own `git commit` still running, because the commit registered as
productive the moment the call was issued and the window then expired underneath
the very command that proved the stage productive.

The monitor therefore consults three sources that do not depend on the model
emitting anything:

- a **declared child pid** that is still alive (`kill(pid, 0)`),
- **byte growth** of a **declared progress log**,
- a **tool call currently in flight**, derived from tool_use ids with no
  matching tool_result — which every adapter produces, unlike the optional
  `tool_progress` heartbeat of #1083 that neither of those runs emitted.

A stage declares the first two by echoing one line at spawn:

```bash
echo "NIGHTGAUGE_PROGRESS: {\"pid\": $SUITE_PID, \"log\": \"$SUITE_LOG\", \"label\": \"playwright e2e\"}"
```

See `skills/_shared/LONG_RUNNING_PROCESSES.md` for the stage-side contract.

External progress is **activity, never productive**: it defers a kill and
suppresses the churn detector (a poll loop around a live child is
indistinguishable from churn by tool count alone — the live child is the
discriminator), but it can never satisfy a kill, and the stage hard-cap and
catastrophic-cost backstop are untouched. A dead pid stops deferring
immediately, a log that stops growing stops deferring at the next poll, and the
whole mechanism is bounded by `external_progress_ceiling_ms` (20 minutes,
matching `WEDGED_TOOL_CALL_CEILING_S`) so a wedged child cannot make a stage
immortal. Claude Code background tasks (a `run_in_background` gate, a Monitor)
are the exception: each is bounded by its own age against
`background_task_ceiling_ms` (90 minutes), measured from when the oldest live
task started rather than from the last productive signal, so a full gate begun
after minutes of rebasing is not killed mid-run (#2554). Past that ceiling a
running task keeps deferring only while a declared log grows, up to
`background_task_hard_ceiling_ms` (120 minutes), so a loaded gate survives and a
silent wedged one does not (#2694). A kill after a deferral expired names that
ceiling and the task's age, and a connectivity resume takes the outage off the
productive clock and task ages and restarts the activity clock. A stage that loops on
`ls`/`cat` with nothing declared is killed on exactly the old schedule.

### Dollar-Ceiling Demotion

The former `runwayCeilingUsd` kill path (`max($75, effectiveCap × 3.0)`) is
demoted to **warn-only** (`checkRunawayCeilingWarn`). It still fires a toast but
no longer terminates the stage. The `stage_cost_caps` per-stage hard USD ceilings
remain unchanged as the catastrophic backstop.

### Configuration

```yaml
pipeline:
  progress_runaway:
    enabled: true # master toggle (default: true)
    no_progress_window_ms: 120000 # 2 min window (minimum: 30s)
    min_cost_to_activate_usd: 0.50 # don't fire on cheap stages
    catastrophic_limit_usd: 200 # warn-only backstop if monitor itself fails
    external_progress_ceiling_ms: 1200000 # 20 min cap on external-progress deferral (0 disables)
    background_task_ceiling_ms: 5400000 # 90 min cap per background task, by its own age (0 = use the external cap)
    background_task_hard_ceiling_ms: 7200000 # 120 min bound while a declared log grows (at or below the soft ceiling disables)
```

All fields support env var overrides:

- `NIGHTGAUGE_PIPELINE_PROGRESS_RUNAWAY_ENABLED`
- `NIGHTGAUGE_PIPELINE_PROGRESS_RUNAWAY_WINDOW_MS`
- `NIGHTGAUGE_PIPELINE_PROGRESS_RUNAWAY_MIN_COST_USD`
- `NIGHTGAUGE_PIPELINE_PROGRESS_RUNAWAY_CATASTROPHIC_LIMIT_USD`
- `NIGHTGAUGE_PIPELINE_PROGRESS_RUNAWAY_EXTERNAL_CEILING_MS`
- `NIGHTGAUGE_PIPELINE_PROGRESS_RUNAWAY_BACKGROUND_TASK_CEILING_MS`

### Interaction with Performance Modes

| Mode         | Effect on progress monitor                                       |
| ------------ | ---------------------------------------------------------------- |
| `efficiency` | Normal kill behavior                                             |
| `elevated`   | Normal kill behavior                                             |
| `maximum`    | `observeOnly: true` — warns but never kills (maximum throughput) |

### Terminal Kind

When the progress monitor fires, `exitSignalSource = "runaway-progress"` is set
and the kill marker `[runaway-progress-exceeded]` is emitted. The Go
`failure_handler.go` maps this to `TerminalKindRunawayProgress` — same recovery
path as stall-kill (30m backoff, board→Ready, no lifetime-failure-cap increment).

The extension does not halt the repository queue on a runaway kill (#2770): the
monitor can be wrong, and one false kill paused every other ready issue. Because
the kind also skips the lifetime cap, the skip is bounded: the halt is skipped for
the first two consecutive runaway kills of an issue and applies on the third
(`RUNAWAY_CONSECUTIVE_RETRY_CAP = 3`). Any other outcome of that issue resets the
count. The count is held in memory, so a window reload resets it.

### Work-in-Progress Preservation (Issue #128)

`feature-dev` never commits — the commit lives in `feature-validate` Phase 5
(#1608). So between a stage's first edit and that commit, the entire deliverable
exists only as uncommitted changes in the worktree, and **every** guard kill
lands on work nothing downstream can see.

`preserveWorkInProgress` (`packages/nightgauge/src/utils/`) closes that
hole. Every kill path — progress-runaway, idle-stall, hard-cap, quota fast-fail,
autonomous abort — funnels through skillRunner's single process-close handler,
which calls it whenever the stage was killed by a guard (`shouldPreserveWorkOnExit`)
and the worktree is dirty. It:

- commits the worktree to the stage branch with `--no-verify` and
  `commit.gpgsign=false`, so no hook or pinentry prompt can block a kill path;
- leaves the issue's knowledge files uncommitted in the worktree, because
  [`pr-create`](PR_CREATE_STAGE.md) commits them after a secret scan. They are
  in neither the commit nor the anchor ref, so they last only as long as the
  worktree. The budget-stop WIP commit and the Go recovery commit, which are
  also pushed, do the same. A tree with only knowledge changes gets no commit;
- refuses on `main` / `master` and on a detached HEAD, leaving the work in place
  rather than committing it somewhere dangerous or unreachable;
- writes a durable anchor ref under `refs/nightgauge/wip/`. Re-dispatch
  force-removes the worktree and runs `git branch -D <branch>` before
  re-creating the branch from `origin/<base>` (`WorktreeManager.create`), which
  would orphan a branch-only commit; the anchor survives both, so the work is
  always a `git log refs/nightgauge/wip/` away;
- never throws — every failure mode is reported and logged
  (`[wip-preserved]` / `[wip-preserve-skipped]`), never propagated into the kill
  path.

Stages that fail on their own are left alone: a non-zero exit is the stage's own
verdict and `feature-validate` explicitly leaves a failed tree in place for
triage. Only work the pipeline destroyed is work the pipeline preserves.

This is the safety net that makes the whole class of guard kill non-destructive
regardless of how the guards are tuned — a mis-tuned kill costs a retry, never
the work, apart from the knowledge files above.

### Resumed Worktree Base Refresh (Issue #2897)

A re-dispatch in the Go scheduler reuses the surviving run worktree. Before the
first stage runs, the scheduler fetches `origin/<base>`, logs how many commits
the branch is behind, and merges the base. The merge commit is computed outside
the worktree with `git merge-tree --write-tree`, then the worktree fast-forwards
onto it with `--autostash`, so uncommitted work is kept and no merge is ever left
in progress. This needs git 2.38 or later; with an older git the refresh of a
branch with commits is skipped with a logged error. Commit hooks such as
`pre-merge-commit` do not run for this merge; `post-merge` does. A branch with no
commits of its own fast-forwards to the base itself, so the next preserved-resume
decision does not count a merge commit as dev work. The refresh never rebases or
pushes the branch. Conflicts only in `CHANGELOG.md` files are resolved as a
union when both sides still have the file. Any other conflict, including a
`CHANGELOG.md` deleted on one side and edited on the other, or (on a branch with
commits of its own) an uncommitted file the base also changed, ends the run
`merge_conflict`, naming the files, with the worktree untouched. A failed
fetch is logged and the run continues. A pr-merge resume is skipped, because that
stage brings an open PR up to date itself.

A partial delivery's re-run is the exception (#4080). When the worktree is
clean, the forge reports a merged PR whose head is exactly `HEAD`, and
`origin/<branch>` is absent or at that head, the refresh resets the branch to
`origin/<base>` instead of merging, because the base already holds that work as
a squash commit. It first deletes `origin/<branch>` if the ref is still at the
merged head, as delete-on-merge would, so the next push is not rejected as a
fork. That deletion is the only push the refresh makes. The outcome is
`reset_to_base` with `merged_pr`. A failed forge read or deletion, a later
commit, uncommitted work, or a remote branch that moved keeps the merge path.

A branch with no commits of its own whose uncommitted work overlaps the base,
typically left by a run stopped at the review cap, is set aside instead
(#3669). The refresh stashes every uncommitted and untracked path with
`git stash push -u` under the message `nightgauge #<N>: set aside uncommitted
work before refreshing onto origin/<base> (<YYYY-MM-DD> UTC)`, fast-forwards,
logs the stash message and the paths, and continues. The outcome is
`set_aside` with `stash` and `set_aside`. The entry is never popped: find it
with `git stash list` and recover it with `git stash apply`. A failed stash
leaves the tree as found and stops; a fast-forward that fails after the stash
stops with a reason naming the entry.

A refresh whose run is cancelled is not a conflict (#4375). It returns the
cancellation with no outcome, and the error names the stash entry that holds, or
may hold, work being set aside. If the killed fast-forward had already taken the
uncommitted edits, the error names `MERGE_AUTOSTASH` and the recovery steps:

1. Once no git process is using the worktree, remove a leftover `index.lock`. A
   killed git leaves one, and it makes the next step fail.
2. Recover the edits with the `git stash apply` command the error gives.
3. Only after that succeeds, run `git merge --quit`. It clears the ref and keeps a
   copy of the edits in `git stash list`.

A git command that fails because another git process holds `index.lock` runs
again until the lock is released (#4345). The wait totals at most 10 seconds per
refresh. It covers the fast-forward onto the merge, the reset, and the stash and
its fast-forward. A lock that outlasts the wait is not a conflict: the refresh is
skipped with an error naming the lock file, and the run continues on the base it
had. The error also names the stash entry if work was already set aside. The
refresh never deletes the lock file, and a real conflict is never retried.

A lock can stop `git stash push -u` after it stored the entry and deleted the
untracked files, but before it reset the tracked edits. The refresh then finishes
the job with `git reset --hard`, within the same wait and only when the entry was
made on `HEAD` and holds those edits.

No stage may run on a half-updated tree, so the run stops as `environment_halt`,
with a reason that says where the edits are when that is known, when:

- the lock outlasts the wait before that reset, or the entry does not match;
- a blocked merge moved the uncommitted edits, for example into `MERGE_AUTOSTASH`,
  which `git stash list` does not show (the reason gives the recovery
  steps above);
- the lock was taken before the edits were reapplied, which leaves them in a stash
  entry;
- a merge from an earlier run is still open with unmerged paths or edits in
  `MERGE_AUTOSTASH`;
- a fast-forward killed in an earlier run left the edits in `MERGE_AUTOSTASH` with
  no merge open (#4382). Follow the recovery steps above; while the ref exists,
  every refresh stops.

The VS Code extension's `HeadlessOrchestrator` runs the same refresh through
`nightgauge pr-stage refresh-base` (#2962), after its preserved-resume and
open-PR checks and only on a worktree run. A conflict stops the run before any
stage with the shared `[merge-conflict]` reason; a missing binary, a timeout or
a `skipped` refresh is logged and the run continues.

When a stage declares the issue blocked and names an issue or PR the forge now
reads closed, the scheduler refreshes the base once. If the base advanced, the
stage runs again on it. If not, the verdict stands, with a note that the
re-check ran. This happens at most once per run. The extension's
`HeadlessOrchestrator` runs the same re-check through
`nightgauge pr-stage recheck-blocker` (#3618) at both places it books a
stage-declared blocked verdict, before recording any finding, and only on a
worktree run. A conflict ends
the run `merge_conflict`; a missing binary or a failed call books the verdict
unchanged.
