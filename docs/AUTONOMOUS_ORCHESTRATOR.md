# Autonomous Cross-Repo Orchestrator

> Run everything. Walk away. The pipeline intelligently prioritizes,
> parallelizes, and sequences work across all repositories.

## Overview

The autonomous orchestrator enables a single command to execute ALL open issues
across ALL workspace repos — respecting dependencies, maximizing concurrency,
and maintaining safety rails. It builds a cross-repo dependency graph, computes
the critical path, fills pipeline slots with the highest-value items, and
cascades unblocks across repositories when items complete.

## Quick Start

### CLI

```bash
# Preview what would run (no execution)
nightgauge autonomous run --dry-run

# Start autonomous mode with defaults from config.yaml
nightgauge autonomous run

# Start with explicit options
nightgauge autonomous run --interval 30s --budget 500000 --max-concurrent 3

# Check status (human-readable)
nightgauge autonomous status

# Check status (machine-readable)
nightgauge autonomous status --json

# Clear a halt / pause and resume dispatching
nightgauge autonomous resume

# Stop the scheduler
nightgauge autonomous stop
```

### VSCode Extension

- **Command Palette**: `Nightgauge: Autonomous: Run`
- **Status bar** shows running/paused/complete state
- **Autonomous: Dry Run** previews the execution plan without starting pipelines
- **Autonomous: Pause / Resume** pauses scanning while keeping state
- **Autonomous: Stop** stops the scheduler and prints a summary. It does not
  abort the running pipelines — a window reload does; see
  [Rebuild the extension without losing work](#rebuild-the-extension-without-losing-work-1511)

## Getting Started: Hands-Free Issue Processing

1. **Enable autonomous mode** in `.nightgauge/config.yaml`:
   ```yaml
   autonomous:
     refinement_enabled: true
     auto_actionable: true # auto-promote refined issues to Ready
   ```
2. **Create an issue** using any template (or blank) — no specific format
   required
3. **Add the `auto-process` label** (or check "Immediately actionable" in the
   template and add the label manually)
4. **Watch it get refined, implemented, and deployed:**
   - The refinement scan picks it up, rewrites it with structured criteria
   - The dispatch scan picks up the refined issue and runs the full pipeline
   - Implementation, testing, and PR creation happen automatically
5. **(Optional)** Set `auto_actionable: true` for fully hands-off operation —
   refined issues skip Backlog and go straight to Ready

## How It Works

### 1. Dependency Graph

The orchestrator scans all configured repository project boards and builds a
unified Directed Acyclic Graph (DAG) of issues:

- Fetches all open issues from each repo's GitHub project board
- Reads native `blockedBy` relationships from the board data
- Parses issue bodies for declared dependencies, same-repo and cross-repo
  (see [Body Text](#body-text-same-repo-and-cross-repo))
- Computes topological execution waves via Kahn's algorithm
- Finds the critical path (longest weighted path through the DAG)

The graph is rebuilt on every scan cycle to reflect the latest state.

### Epic-Level Blocking

By default, a sub-issue is considered blocked if its parent epic has an open
`blockedBy` relationship — even if the sub-issue itself has no individual blocker.
This prevents accidental out-of-order execution when epics are wired with
`blockedBy` dependencies but their sub-issues are individually unblocked.

**Example**: If epic E3 has `blockedBy` E1, all sub-issues of E3 are gated until
E1 is closed or its board status reflects completed work ("In review", "Done").

**An epic's edges to its own sub-issues never cascade** (#1937). "Epic blocked
by its child" states containment, not a gate: cascading it parks the child on
itself or on a sibling that waits on the epic. The dispatcher and the
stuck-epic watchdog both drop such edges from the cascade (the dispatcher logs
them once per scan as a data defect). A self-edge is dropped when the graph is
built.

**A parent epic in another repository is found in that repository** (#2350).
Issue numbers are per repository, so the board read records the parent's
repository with its number, and the dispatcher, the stuck-epic watchdog and
`graph build` key the epic by both. Before #2350 a sub-issue of
`example-org/platform#20` living in `example-org/app` was cascaded through
`example-org/app#20`: the real epic's open blockers never held it, and an
unrelated `#20`'s did whenever that issue was open on a board. A hold through
a cross-repository epic names it in full, and so does each of its blockers
outside the sub-issue's repository, for example
`(via epic example-org/platform#20) blocked by example-org/platform#10 (open)`.

**Config** (opt-out): Set `autonomous.disable_epic_blockedby_cascade: true` in
`.nightgauge/config.yaml` to revert to individual-issue-only blocking.

**Dangling epic gates**: When cascade is disabled, the scheduler logs a warning
when an epic has an open `blockedBy` but one or more of its sub-issues is
individually schedulable. This appears in log output and `autonomous run
--dry-run` output as:

```
autonomous: WARNING dangling epic gate: epic owner/repo#20 has open blockedBy but sub-issues are schedulable: [owner/repo#21]
```

**`--repos` candidate restriction**: The `--repos` flag (and
`autonomous.enabled_repos` config key) restricts which nodes are _dispatched_,
not which repos are used to build the dependency graph. Cross-repo blocking edges
from out-of-scope repos still gate in-scope candidates — only candidates from
non-listed repos are filtered out.

### 2. Board Status Gating

Before priority sorting, the scheduler filters candidates by their **project
board Status** field. This prevents the race condition where an issue is
dispatched during the 30-second window between creation and dependency setup.

| Board Status  | Dispatched?                                                |
| ------------- | ---------------------------------------------------------- |
| **Ready**     | Always — primary dispatch pool                             |
| **Backlog**   | Only when `pickup_backlog: true` AND no Ready items remain |
| In progress   | Never — already being worked on                            |
| In review     | Never — pipeline already completed                         |
| Done          | Never — already completed                                  |
| _(no status)_ | Never — not yet triaged onto the board                     |

**Recommended workflow**: Create issues → set Status to "Backlog" → configure
all `blockedBy` relationships → promote to "Ready". The scheduler cannot
dispatch issues until they reach "Ready" status.

**After a failed run** the scheduler returns the issue to Ready so it is
dispatched again once its backoff expires, unless an open PR of its own backs
it (#1707). A run that failed in a stage after `pr-create` (a stall-kill, an
operator stop or an API outage during `pr-merge`) already has a PR, and Ready
would run the pipeline again on top of it, so that issue moves to In review
instead; the in-review reconcile re-runs `pr-merge` if its branch goes stale or
conflicts. The open PRs are read through the scheduler's own forge client,
every page. When they cannot be read, the status is left unchanged rather than
set to Ready, and the log says so.

Every move to In review behind an open PR, from this revert, from orphaned-run
recovery or from the pr-merge sideline, raises a `pr-merge-parked:<repo>#<issue>`
Action Center card naming the PR and the failure (#3345). The card clears when
a fresh graph shows the PR merged or closed, the issue closed or out of In
review, or when a later run succeeds. Missing evidence (the issue absent from
the graph, or a failed open-PR listing) keeps it.

### 3. Priority Ordering

Candidates passing the board status gate are sorted using a 6-factor priority:

0. **Board status** — Ready items always sort before Backlog items
1. **Critical path** — items on the critical path are always scheduled first,
   because they determine the minimum total execution time
2. **Focus alignment** — when a focus lens is active, issues whose labels or
   title match the lens keywords receive a boost of up to +20 points. See
   [Focus Mode Integration](#focus-mode-integration) below.
3. **Priority label** — P0 > P1 > P2 > P3. Higher priority means more urgent
4. **Size (smaller first)** — XS, S, M, L, XL. Smaller items complete faster,
   unblocking downstream work sooner
5. **Unblock count** — items that unblock the most downstream dependents are
   preferred, maximizing parallelism in subsequent cycles

Tie-breaker: lower issue number (older issues first).

### Focus Mode Integration

The autonomous scheduler reads the checkout's `focus.yaml`
(`nightgauge layout path checkout focus.yaml`) at the start of
each `prioritize()` cycle and applies keyword-based boosts to focus-aligned
issues.

**Alignment scoring:**

- **+2** per issue label that contains a lens keyword (case-insensitive)
- **+1** per lens keyword found in the issue title
- Score is **capped at 20** to prevent domination

**Key behaviors:**

- Critical-path items always sort above focus-aligned items regardless of boost
- `general` lens (default) produces zero boost — ordering falls back to pure
  priority/size
- Missing `focus.yaml` is treated as `general` (fully backward-compatible)

**Example:** with `quality` focus active (keywords: test, coverage, lint, ...),
a P1 issue labeled `coverage` and titled "Add test coverage" scores +3 boost
and may sort above a P0 issue with no focus alignment.

To set a focus lens:

```bash
nightgauge focus set security   # prioritize security-related issues
nightgauge focus clear          # return to balanced ordering
```

See [docs/FOCUS_MODE.md](FOCUS_MODE.md) for the full focus mode reference.

### 3. Slot Filling

The scheduler maintains N concurrent pipeline slots (default: 3). On each scan
cycle:

1. Count available slots (`max_concurrent - running_count`)
2. Take the top N candidates from any repo (cross-repo by design)
3. Safety-check each candidate before dispatch
4. Enqueue into the existing pipeline scheduler
5. Track in the running set

### 4. Unblock Cascade

When a pipeline completes (success or failure):

1. The completion handler records the outcome
2. A rescan signal is sent immediately (no waiting for the next tick)
3. The graph is rebuilt, reflecting the newly closed issue
4. Previously blocked items in ANY repo become candidates
5. The slot filler dispatches newly unblocked items

This means completing an issue in `acme-platform` can immediately
trigger work on a dependent issue in `acme-mobile`.

### 5. Refinement Scan

A parallel goroutine runs alongside the dispatch ticker to automatically refine
unrefined issues before they enter the pipeline. This ensures issues have proper
acceptance criteria, labels, and sizing before dispatch.

**How it works:**

0. Before listing anything, each repo is preflighted against the required-label
   registry (`github.RequiredLabels`). A repo missing any of them is **skipped**
   with an Action Center card, because refinement there cannot record its own
   completion and would re-select the same issues forever (#993). Fix with
   `nightgauge label ensure --owner O --repo R`.
1. On each refinement tick (default: 60s), the scanner queries all configured
   repos for open issues that lack the `pipeline:refined` label. **One listing
   per repo per cycle** — the ordering and skips below are decided from the
   board graph the dispatch scan already built, so they cost no extra GraphQL
   (#482).
2. Issues already running through refinement, on cooldown, or already in a
   pipeline slot are skipped
   2a. **Candidates are ordered by dispatch relevance, not by age** (#1514).
   Three tiers, highest first, and within a tier the dispatch scan's own
   priority ordering (P0 → P3, then oldest issue number):

   | Tier | What it is                                        | Refined by default                |
   | ---- | ------------------------------------------------- | --------------------------------- |
   | 1    | On a project board with Status `Ready`            | yes                               |
   | 2    | On the board in `Backlog` **with a Priority set** | yes                               |
   | 3    | Every other open issue, oldest first              | **no** — see `refinement_backlog` |

   The scan used to take whatever the listing returned first, which is
   GitHub's default order: the OLDEST open issues. On a workspace with 165
   unrefined issues that spends roughly 17 hours of Sonnet calls on the
   backlog — issues that may never dispatch — while the issues about to run
   stay unrefined and unsized.

2b. **Issues that can never dispatch are skipped**, because refining one spends
a model call on a body no pipeline will read. The classes are: an
`autonomous.exclude_labels` label (`owner-action`, `blocked`); a board
status of `In progress`, `In review` or `Done`; an open PR linked to the
issue (the work already shipped, and a rewrite edits text the PR was
written against); and an issue held for a human decision
(`architecture-approval`, operator-resume). One log line is written per
skip class per repo per cycle — never one per issue.

2c. **Tier cap.** The per-repo cap of five candidates per cycle is unchanged;
what changed is which five. On top of it, tier 3 is not refined at all
while a tier-1 or tier-2 issue **anywhere in the workspace** is still
unrefined, so the hourly rate rail is never spent on the backlog while
work that is about to run is unsized. Issues labelled `auto-process` are
exempt from both tier gates — that label is the operator asking for one
issue by name. 3. Qualifying issues run the `nightgauge-issue-refine` skill —
through the execution manager directly (CLI mode), or across the
`pipeline.runStage` / `pipeline.stageResult` bridge every pipeline stage
uses (extension/IPC mode, #1529). Either way the call is **synchronous**:
it returns when the refinement has finished, with the outcome. 4. On success: `pipeline:refined` label is added, `auto-process` label is
removed (if present), and the issue is moved to Ready status on the board 5. On failure — including a failure to ADD the `pipeline:refined` label, which
was previously logged and dropped — the run is recorded in
`state.RefinementFailed` with its reason, the per-issue consecutive-failure
counter is incremented, and the issue enters a cooldown (default: 5 minutes) 6. After **3 consecutive failures** the candidate loop stops re-selecting that
issue and raises an Action Center card. The cooldown bounds how OFTEN an
issue is retried; this bounds how MANY times. Without it a deterministic
failure retried at the rail's cap indefinitely (#993)

**Concurrency control:**

- A channel-based semaphore limits concurrent refinements (default: 1, max: 3).
  It is **workspace-global**: one channel shared by every configured repo, not
  a per-repo budget.
- Two gates enforce it (#488). At the **top of each repo's scan**, an exhausted
  semaphore ends the cycle's scanning entirely — later repos are not listed at
  all, so a saturated workspace spends no GitHub API quota refusing. Inside a
  repo, a **refused candidate acquisition** logs once and ends that repo's
  dispatching for the cycle.
- Consequence: a slot freed mid-cycle can still be won by a later repo, but only
  if the exhaustion check passed when that repo was scanned. When the semaphore
  is saturated at scan time, remaining repos wait for the next cycle (at most
  one `refinement_interval` of delay).
- The scan's starting repo rotates round-robin across cycles (#502): a fixed
  scan order let `repos[0]` win the single workspace-wide slot every cycle for
  as long as it had unrefined candidates, starving every later repo
  indefinitely. A stored offset advances **only past the repo that actually
  won a slot this cycle** — not once per tick — so the repo scanned first, and
  therefore first in line for the semaphore, circulates. Advancing
  unconditionally would alias with the busy/free alternation a refinement
  spanning more than one `refinement_interval` produces: a cycle that finds
  the semaphore still held from the previous one breaks before scanning
  anything, and with the default `refinement_max_concurrent` of 1 that no-op
  cycle and the free cycle before it would otherwise net back to the same
  starting repo with as few as two repos in play — reintroducing the exact
  starvation this rotation exists to remove. A cycle that dispatches nothing
  leaves the offset untouched, so the next cycle gets a fair retry from the
  same starting point instead. A debug line
  (`[refinement] cycle scan starting at repo offset %d/%d`) reports the
  chosen offset whenever there is more than one repo, so starvation is
  diagnosable from the offset sequence rather than indistinguishable from
  "nothing to refine". Both gates above are unchanged — only the scan order,
  and when the rotation offset advances, changed.
- The cap bounds **in-flight refinements**, in every mode (#503). The slot is
  released when the refine skill exits — not when the work was handed to
  someone else. In extension (IPC) mode that means it is held across the stage
  bridge until the extension delivers `pipeline.stageResult`, bounded by the
  refinement timeout so an extension host that goes away mid-stage cannot park
  a slot for the life of the daemon. There is no dispatch-rate-limiter variant
  of this cap.
- Refinement has its own rate limiter (default: 10/hour) separate from the
  dispatch rate limiter. A refused candidate is not counted against it — only an
  acquired slot records a refinement start.

**Configuration:**

```yaml
# .nightgauge/config.yaml
autonomous:
  refinement_enabled: true # Enable/disable refinement scan
  refinement_interval: 60s # How often to scan for unrefined issues
  refinement_max_concurrent: 1 # Concurrent refinement slots (1-3)
  refinement_backlog: false # Also refine the open backlog (tier 3). Cost opt-in.
```

**Pre-dispatch refinement (#1514).** The dispatch scan calls the refinement
hook immediately before it enqueues an item. If that issue is unrefined and a
refinement slot is free — bounded by the same workspace-wide semaphore and the
same hourly rate rail as the scan — it is refined first, synchronously, and
then dispatched. If no slot is free, the rail is spent, or refinement has no way
to execute, the issue is **dispatched anyway** and one line records that it went
unrefined:

```text
[refinement] pre-dispatch: refining acme/app#7 before dispatch
[refinement] pre-dispatch: dispatching acme/app#7 unrefined — no refinement slot free
```

**Execution paths and what they log.** Every refinement, from either source,
writes exactly one outcome line naming the tier it was selected from and which
of the two sources ran it:

```text
[refinement] refined acme/app#7 (tier=1, source=cycle)
[refinement] refined acme/app#7 (tier=1, source=pre-dispatch)
[refinement] failed acme/app#7 (tier=2, source=cycle): refinement stage exited with code 2
```

The "no execution path" line is now the exception it was meant to be — it
appears only when refinement is switched off, or when a scheduler has neither a
CLI adapter nor a registered refinement runner:

```text
[refinement] disabled: no refinement runner registered and no CLI adapter configured — skipping refinement cycles
[refinement] pre-dispatch: dispatching acme/app#7 unrefined — refinement is disabled (autonomous.refinement_enabled)
```

This makes refinement demand-driven for the issues that matter, so a cold
workspace does not need a backlog sweep before the pipeline is useful. The hook
fails closed exactly where the scan does: an issue whose label list the board
scan truncated, or whose author is untrusted (#270), is dispatched unrefined
rather than handed to the model.

**Safety:** Refinement failures do NOT increment the dispatch circuit breaker.
The refinement subsystem has its own independent failure tracking per issue and
its own rate limiter via `SafetyRails.CheckBeforeRefine()`.

#### Issue Refinement Workflow

The refinement scan and the dispatch scan work together to create a fully
automated pipeline from raw issue to merged PR:

```
Raw Issue (any format)
  │
  ▼
Refinement Scan detects missing `pipeline:refined` label
  │
  ▼
`nightgauge-issue-refine` skill rewrites the issue:
  - Adds structured Summary, Acceptance Criteria, Technical Notes
  - Assigns type/priority/size labels based on codebase analysis
  - Adds `pipeline:refined` label
  - Removes `auto-process` label (if present)
  │
  ▼
Issue moved to Ready (if `auto_actionable: true`) or Backlog (default)
  │
  ▼
Dispatch Scan picks up Ready issues → full pipeline execution
```

**Label semantics:**

| Label              | Meaning                                                       |
| ------------------ | ------------------------------------------------------------- |
| `auto-process`     | Opt-in signal: "refine this issue and process it immediately" |
| `pipeline:refined` | Completion marker: "this issue has been refined by the AI"    |

**Both labels must EXIST in the repository.** They are not created on demand —
run `nightgauge label ensure` (see
[docs/GO_BINARY.md](GO_BINARY.md#repository-label-operations)). The refinement
preflight refuses to run against a repo that is missing them.

The `auto-process` label is the **trigger** — add it to any issue to request
automatic refinement. The `pipeline:refined` label is the **result** — it
prevents the refinement scan from re-processing an already-refined issue.

**Opting in from issue templates:** All issue templates include a "Pipeline
Options" section with an "Immediately actionable" checkbox. When checked, add
the `auto-process` label manually (the checkbox is informational — the label is
the actual trigger).

**Configuration options:**

| Config Key                             | Default | Description                                                                 |
| -------------------------------------- | ------- | --------------------------------------------------------------------------- |
| `autonomous.refinement_enabled`        | `true`  | Master switch for the refinement scan                                       |
| `autonomous.refinement_interval`       | `60s`   | Time between refinement scans (min: 30s)                                    |
| `autonomous.refinement_max_concurrent` | `1`     | Max concurrent refinement operations (1–3)                                  |
| `autonomous.auto_actionable`           | `false` | Move refined issues directly to Ready (`true`) or hold in Backlog (`false`) |
| `autonomous.refinement_backlog`        | `false` | Also refine tier-3 issues (the open backlog). A cost opt-in (#1514)         |

See [CONFIGURATION.md](CONFIGURATION.md#autonomous-scheduler-configuration) for
full details on each option.

### Scan Cadence (Rate-Aware) — #172

The active scan cadence (default base: 30s) determines how often the
scheduler re-scans boards and rebuilds the dependency graph. A fixed cadence,
multiplied by per-cycle GraphQL cost, can exceed the GitHub GraphQL hourly
budget on a busy multi-repo workspace — measured at ~101 points/min (~6,065/hr
against a 5,000/hr budget) on a 6-repo workspace with one issue in flight.
When that happens, `hasDispatchHeadroom()` routinely defers dispatch with a
`"github-rate-limit-headroom"` rejection until the hourly window resets —
invisible in every place an operator would normally look (no failed run, no
error, board looks correct).

Rate-aware cadence closes this gap by deriving the effective scan interval
from three already-available, zero-extra-cost inputs, all sourced from the
shared GitHub rate-limit tracker (populated from `X-RateLimit-*` response
headers — no new GraphQL calls are introduced):

1. **Remaining quota and time-to-reset** — `gitHubQuotaSnapshot()`.
2. **Measured per-cycle GraphQL cost** — an EWMA (`AvgCycleGraphQLCost`,
   smoothing factor `graphQLCostEWMAAlpha = 0.3`) updated by diffing
   `remaining` immediately before and after each cycle
   (`runCycleWithCostTracking`). A window reset mid-cycle (remaining
   increases) is detected and discarded rather than corrupting the average.
3. **`dispatchHeadroomFloor()`** — the same margin the hard per-dispatch gate
   already protects, reused here as the floor input so pacing and the gate
   agree on what "safe" means.

`scanCadence()` calls the pure function `rateAwareCadence(base, remaining,
limit, resetAt, avgCost, floor, ceiling)`, which **fails open to `base`**
whenever the inputs are missing or stale (cold start, long idle gap, `avgCost
<= 0`, `remaining <= 0`, or `resetAt` not in the future) — a missing/stale
quota signal never makes cadence worse than the fixed-cadence behavior it
replaces. When headroom is projected to run out before the window resets, the
interval stretches, clamped to `MaxScanInterval` (default 10 minutes — an
independent ceiling from `IdleScanInterval`'s 5-minute default, since
rate-aware slowdown and idle backoff are different reasons to wait). Any
candidate appearance, dispatch, or rescan still snaps cadence back to base
immediately via the existing rescan-trigger path, so responsiveness is
unaffected whenever there is real work and real headroom. Rate-aware
stretching and idle-backoff stretching compose via "the longer interval
wins" — a workspace that is both idle and rate-pressured backs off to
whichever interval is larger.

**Config knobs**: `RateAwareCadence` (default `true`) and `MaxScanInterval`
(default `10m`) are `AutonomousConfig` fields with safe code-level defaults
(`DefaultAutonomousConfig()`); they are not yet exposed as `config.yaml` keys
— follow up as a separate issue if operator-level tuning is wanted.

#### Rate-Limit Pressure Signal (`RateLimitPressureActive`)

A `"github-rate-limit-headroom"` dispatch rejection is a scheduler-level
event — no pipeline run happens, so it has no natural anomaly surface (the
per-run `gates/anomaly.go` mechanism attaches to
`V2StageDetail.Anomalies` on individual runs, and there is no run here — see
ADR-002 in the issue's knowledge base). Instead, the scheduler tracks a
rolling window of the last `rateLimitPressureWindow` (20) cycles and sets
`RateLimitPressureActive = true` once rejections occur in at least
`rateLimitPressureThreshold` (25%) of them, clearing it once the window is
clean again. Only the true→false / false→true transition is logged (at
`WARN`), not every cycle, so it reads as an event rather than noise.

`RateLimitPressureActive` and `AvgCycleGraphQLCost` /
`LastCycleGraphQLCost` are surfaced alongside the existing
`LastRejectionReasons` wherever autonomous state is already exposed
(`nightgauge autonomous status --json`, the checkout's `autonomous/state.json`),
so an operator or a dashboard can treat sustained rate-limit pressure as an
anomaly rather than a routine, invisible occurrence.

### 6. Safety Rails

Five safety rails protect against runaway execution:

| Rail                  | Default                   | Trigger                                                 | Effect                                                                               |
| --------------------- | ------------------------- | ------------------------------------------------------- | ------------------------------------------------------------------------------------ |
| **Budget Ceiling**    | 500,000 tokens            | Total tokens spent exceeds ceiling                      | Scheduler stops with `budget_exhausted`                                              |
| **Circuit Breaker**   | 3 consecutive failures    | N consecutive pipeline failures                         | Scheduler stops with `safety_tripped`                                                |
| **Rate Limit**        | 20/hour                   | Pipeline starts exceed threshold in sliding hour window | New enqueues blocked until window resets                                             |
| **Epic Checkpoint**   | Enabled                   | All sub-issues of an epic complete                      | Scheduler pauses for human review                                                    |
| **Health Gate**       | Score >= 30               | Pipeline health score drops below threshold             | New enqueues blocked until score improves                                            |
| **Author Trust Gate** | OWNER/MEMBER/COLLABORATOR | Issue author is not in the trusted association set      | Skipped at refinement, promotion, and dispatch; `review_required` card raised (#270) |

All rails are checked before each enqueue. Check priority order: budget >
circuit breaker > rate limit > health gate > epic checkpoint > author trust.
See [Safety Rails Reference](#safety-rails-reference) for configuration
details.

### macOS hosts must not idle-sleep while the scheduler runs

A macOS host set to idle-sleep keeps dispatching in DarkWake, then the system
force-sleeps it mid-stage. A stage's wall-clock limit (a gate timeout, a stall
or stage cap) keeps running while the host sleeps, so the run used to be booked
as a defect of the issue: it halted the repository and charged a lifetime
attempt (#3136). Three things now cover it:

- **The daemon holds a sleep assertion while the scheduler runs.** On macOS,
  starting the scheduler spawns `caffeinate -i -s -w <daemon pid>`, which holds
  `PreventUserIdleSystemSleep` and, on AC power, `PreventSystemSleep`. Stopping
  the scheduler kills it; `-w` ends it if the daemon dies. On other platforms
  this does nothing and is logged once. `nightgauge autonomous status` prints
  `Sleep assertion: held (caffeinate pid N)`, and `--json` carries
  `sleepAssertion` (`held`, `pid`, `reason`).
- **A run that lost time to sleep is booked `host_slept`.** When a stage fails
  and its wall-clock span exceeds its monotonic (awake) span by more than 60 s,
  the scheduler books it `host_slept` before any retry, escalation or stall
  recovery. Like `stall_kill`, it backs off 30 minutes, returns the issue to
  Ready, charges no lifetime attempt, feeds no cascade breaker and halts no
  repository. The failure comment and an FYI Action Center card say how long the
  host slept and how to stop it.
- **`nightgauge doctor` warns** ([`NGD113`](DOCTOR.md#ngd113)) when
  `pmset -g custom` reports `sleep` other than `0` on AC power.

The assertion only covers the time the scheduler runs. To keep the host awake
regardless, run `sudo pmset -c sleep 0`.

### 6. State Persistence

The scheduler writes its full state to `autonomous/state.json` in the
checkout's git directory (`.git/nightgauge-worktree/autonomous/state.json` for
the main checkout; `nightgauge layout path checkout autonomous/state.json`
prints it) after every cycle. This enables:

- **Crash recovery**: restart picks up where it left off (running items are
  marked as stopped, completed/failed history is preserved)
- **External monitoring**: other tools can read the state file
- **Stop signal**: the `autonomous stop` command writes to the state file;
  the running scheduler picks it up on the next cycle

On restart, `running` and `paused` states are loaded as `stopped` (requiring
explicit `autonomous run` to restart). Two things survive that downgrade:
terminal states (`complete`, `budget_exhausted`, `safety_tripped`), which are
preserved as-is, and a **latched machine halt**, which is restored to the
status it belongs to. This reconcile is **persisted to disk immediately** when
it happens, not deferred to the next scan cycle — a process that crashes again
before completing its first cycle must not leave `state.json` claiming
`"status": "running"` indefinitely (Issue #274).

#### The machine-halt latch (Issue #405)

When the scheduler halts the fleet _on its own_ — a terminal stage failure
(`haltQueueOnSlotFailure`), a safety-rail trip, a cascading-failure trip — it
raises a blocking card and waits for a person. That fact is recorded as its own
persisted field, `machineHalt: { tag, status }`, **not** inferred from
`status`:

```json
"status": "paused",
"pauseTriggeredBy": "haltQueueOnSlotFailure",
"machineHalt": { "tag": "haltQueueOnSlotFailure", "status": "paused" }
```

It has to be a separate field because every exit path overwrites `status`:
`SIGTERM` (a VS Code reload, a `serve` shutdown) persists `cancelled`, `Stop()`
persists `stopped`. A status-keyed halt therefore evaporated on any ordinary
end of a session, and the standing card retracted on the next cycle with
nobody having triaged anything. On load, `machineHalt.status` is restored over
whatever the exit wrote; `Run()` does the same, so the loop comes up
alive-but-halted and dispatches nothing.

**Operator rule — Start is not Resume.** `autonomous run`, the Start button,
and the IPC `autonomous.start` method all bring the backend **up** and come
back **halted** when a latch is in force (the returned status says so, and the
CLI prints the halt reason). Only a resume clears it:

- the **Resume** action in VS Code,
- the **Retry** / **Retry with escalation** options on the card,
- `nightgauge autonomous resume` (IPC to a running daemon; otherwise it clears
  the latch in the state file and leaves `status: stopped`).

A halted fleet also skips the startup Backlog→Ready promotion scan — promotion
is a board write announcing dispatchable work, and a halted fleet dispatches
nothing.

**The lifecycle methods return an observed state, not an assumed one (#494).**
`autonomous.start`, `autonomous.resume`, `autonomous.resumeRepo` and
`autonomous.stop` all signal the scheduler and then have to answer with a
status. They used to sleep a flat 50ms first and sample whatever was there.
That is a guess, not synchronization: `Stop()` only signals `stopCh`, which the
dispatch loop drains **between cycles**, so a stop pressed while a cycle was in
flight returned `running` — the extension was told the fleet was still up at
the exact moment it had asked it to come down.

Each handler now blocks on `AutonomousScheduler.WaitForRunning(want, timeout)`,
which is woken by the `running` transition itself (every write to that flag
goes through a single writer that closes a broadcast channel). The wait is
bounded at two seconds so a wedged scheduler cannot hang an IPC request — and
when the deadline expires the handler still reports the state the scheduler is
**actually** in, and logs that it did. A timed-out wait never upgrades to the
state the caller asked for.

Two additional fields support detecting a stalled scheduler:

- **`pid`** — the OS process ID of the scheduler that last wrote the file
  while `status` was `"running"`. Set at the start of every `Run()`.
- **`restartedFromRunning`** — `true` when the load-time reconcile fired, i.e.
  the state file still said `running`/`paused` and so nobody called
  `Stop()`/`complete()`; `false` for a clean, deliberate stop. This is what
  makes "we recovered from an ungraceful exit" distinguishable from "an
  operator or the scheduler itself stopped it" — both look identical as bare
  `"status": "stopped"` otherwise. `Run()` clears it back to `false` on the
  next explicit start. It is independent of the halt latch: _how_ the process
  died and _why_ the fleet is halted are different facts, so a graceful
  shutdown of a halted fleet leaves this `false` and the halt still in force.

`nightgauge autonomous status` uses `pid` to detect a **stalled** scheduler:
if the on-disk status is `running` or `paused` but the recorded `pid` is
unset or no longer alive (checked via a liveness signal), the CLI reports
`Autonomous Mode: Stalled (pid <N> is not running)` instead of trusting the
stale on-disk status. This is the safety net for the window between an
ungraceful exit and any restart attempt, before a `loadState()` reconcile has
had a chance to run. The `--json` output carries the same check as a
`"stalled": true/false` field so scripting can detect it without a duplicate
PID check — the human and JSON output paths share one liveness-check helper.

#### A human decision point is held, not re-admitted (#1486)

Each `failed` entry carries a **`kind`** — the terminal failure kind of its
latest attempt, the vocabulary of
[FAILURE_TAXONOMY.md](FAILURE_TAXONOMY.md). It exists because `failed` stores
two categories of thing that need opposite treatment:

| `kind`                             | What it means                     | Re-admitted by the rescan?                                    |
| ---------------------------------- | --------------------------------- | ------------------------------------------------------------- |
| `architecture_approval_required`   | A human must approve a decision   | **No.** Only the approval label or the approval file          |
| `not_pipeline_actionable`          | The deliverable requires a human  | **No.** Only an explicit `autonomous resume` / clear-failures |
| anything else, including no `kind` | A fault; the next attempt differs | Yes — the pre-existing behaviour, unchanged                   |

`reconcileStateAgainstGraph` re-admits a still-OPEN `failed` entry so a crashed
run is recovered. Before #1486 it did that for **every** entry, and "still open"
is exactly what an issue waiting for a person looks like — so the reconcile
undid the two halts above within milliseconds of raising them. On the first
autonomous day an architecture-approval gate raised at `16:53:15.322` was
re-admitted at `16:53:15.343` and dispatched at `16:53:18.575`; the run then
spent 17.6 minutes and $4.25 changing an Android application id, an iOS
xcconfig, fastlane and three workflows that nobody had approved.

Held entries **stay in `failed`**, and that is what excludes them: the dispatch
candidate filter refuses any issue whose entry carries a held kind. That
exclusion is in force from the instant the halt is recorded and does **not**
depend on the sideline's board move to _In review_ / _In progress_ having
landed — the move is a detached board operation, and the cycle that raised the
halt used to reach dispatch before it completed.

Releasing a hold is the human action the halt's own message names, and nothing
else:

- **`architecture_approval_required`** — the approval label on the issue
  (`pipeline.architecture_approval.approval_label`, default
  `approved:architecture`), or `approval-<n>.json` in the pipeline state
  directory (`nightgauge layout path pipeline`) carrying `{"approved": true}`.
  These are precisely the two grants `nightgauge approval-gate` itself reads, so
  the reconcile and the gate cannot disagree about whether a human approved. An `autonomous resume` deliberately
  does **not** grant it: resume means "go again", not "I reviewed this
  architecture", and the gate would re-halt the run at the price of another
  planning lap.
- **`not_pipeline_actionable`** — `autonomous resume` (fleet or repo), or
  `ClearIssueFailures` for the issue. Nothing the pipeline can observe about
  the issue stands in for a person doing the thing.

The board status is deliberately **not** a release signal. The sideline's board
move is asynchronous, so at reconcile time the row can still read the status it
had before the halt — which makes "a human moved this" and "the move has not
landed yet" indistinguishable. That ambiguity is the same defect from the other
direction.

Kinds that are unrecoverable by retry but are not human decisions —
`branch_forked`, `commit_orphaned`, `abandoned_commit` — are **not** held: each
has an automatic reclamation path, and holding them would strand work waiting
for an operator act the taxonomy never asks for.

## Configuration

Configuration can be set via CLI flags or `config.yaml`:

```yaml
# .nightgauge/config.yaml
autonomous:
  scan_interval: 30s # How often to re-scan boards
  max_concurrent: 3 # Pipeline slots across all repos
  budget_ceiling: 500000 # Global token budget (0 = unlimited)
  dry_run: false # Preview mode
  enabled_repos: # Optional allowlist — scan only these repos.
    - acme-platform # Short names expand against the configured owner.
    - acme/mobile # Or use fully-qualified names.
  allow_self_repo: false # Self-repo dispatch guard override (#292) — see below.
  safety_rails:
    budget_ceiling: 500000 # Token limit (overrides top-level)
    circuit_breaker_max: 3 # Consecutive failures before trip
    rate_limit_per_hour: 20 # Max pipeline starts per hour
    epic_checkpoint: true # Pause between epics for review
    health_gate_min: 30 # Minimum health score (0-100)
```

### One config builder for both entry points (#1445)

Two entry points attach an autonomous scheduler: the `serve` daemon (behind the
workspace scheduler lease) and `nightgauge autonomous run`. Both get their
`AutonomousConfig` from a single builder, `buildAutonomousConfig` in
`cmd/nightgauge/autonomous_config.go`.

That is a correctness requirement, not tidiness. The two used to assemble the
struct by hand, independently, and drifted: `auto_actionable`, a since-removed
trust key, `disable_epic_blockedby_cascade` and the three
`refinement_*` keys were read only on the `run` path and silently ignored under
`serve` — the primary long-running daemon — while `serve` alone got the
documented adaptive-cadence and graph-cache defaults. Neither half warned; the
scheduler simply behaved as if the keys were absent.

Every `autonomous:` key is therefore read in exactly one place. The five values
`autonomous run` owns — `--interval`, `--max-concurrent`, `--budget`,
`--dry-run`, `--allow-self-repo` — are passed to the builder as explicit
overrides, because those flags have already fallen back to `config.yaml` where
the flag was absent; passing them as pointers keeps a deliberate `--budget 0`
from being re-filled from the file. `serve` has no such flags and passes none,
so the file decides everything.

A source-level guard test asserts that any function constructing an
`orchestrator.AutonomousScheduler` also calls the builder, so a third entry
point cannot quietly grow a fourth copy of the field list.

### Self-repo dispatch guard (allow_self_repo, #292)

Autonomous **refuses to dispatch an issue belonging to the repository that
built the running binary**. That is a fixed-point hazard: a stage editing the
execution machinery can be destroyed by the unfixed version of itself — #289
lost a completed implementation exactly this way (the running binary's
`ResetPipeline()` hard-reset the worktree of the stage implementing the guard
against hard resets), and a fix does not take effect until rebuild + reload,
so the pipeline would keep running the broken version while repeatedly trying
to fix it.

- **Identity** derives from the running binary's own origin: the executable's
  enclosing git repo's `origin` remote, falling back to the module path for
  binaries installed outside a checkout. It is _not_ the workspace's default
  repo — the extension may be launched from anywhere.
- **The refusal is visible, never a silent skip**: each refused issue raises
  exactly one standing `fyi` Action Center card (`self-repo-refusal`
  producer) saying the issue must be worked interactively; the card retracts
  itself when the issue closes or leaves the board. The scan cycle also
  counts refusals under the `self-repo-refused` rejection reason.
- **Escape hatch**: set `autonomous.allow_self_repo: true` (machine tier,
  `~/.nightgauge/config.yaml`) or pass `--allow-self-repo` to
  `nightgauge autonomous run` when the hazard is deliberately accepted.
- When self-identity cannot be resolved at all, the guard disables itself
  rather than refusing blindly.

### Scoping to specific repos (enabled_repos)

Each scan cycle queries every configured repo via GitHub GraphQL, then
follows up with per-issue `blockedBy`/`blocking` queries. In a workspace with
four repos the combined budget burn can exhaust the 5,000/hour GraphQL quota
in under an hour even when no pipelines are dispatching.

**`autonomous.enabled_repos`** restricts scanning to a subset:

- Empty/unset → scan all configured workspace repos (default).
- Non-empty → scan only the listed repos, cutting GraphQL usage
  proportionally.
- Values may be short names (`acme-platform`) or fully-qualified
  (`acme/platform`). Short names are expanded using the
  configured owner. Matching is case-insensitive.
- Takes effect at scheduler start (CLI: on `autonomous run`; VS Code: on
  Start/Resume). Changing the value on a running scheduler requires a stop
  and restart.

**VS Code UI:**

- **Inline checkbox on each repo** in the Repositories view — uncheck a
  repo to remove it from the autonomous scan set. The extension writes to
  `enabled_repos` and offers to restart autonomous mode if it's running.
  Unchecking all repos is treated as a reset to "scan all" rather than
  "scan nothing" (the scheduler silently going dark would rarely be
  intentional).
- **`Autonomous: Select Repos`** command — opens a multi-select QuickPick
  with the same effect. Useful when the sidebar isn't visible.
- **`Repositories: Pause Auto-Refresh`** toolbar button — pauses
  IPC-driven and per-repo-service refreshes of the Repositories view
  without pausing autonomous itself. Workspace/config changes and the
  explicit Refresh button still fire. Use this to conserve GitHub API
  quota during focused work sessions; click again (`Resume Auto-Refresh`)
  to re-enable live updates.

**Precedence with workspace filtering:** the VS Code extension intersects
`enabled_repos` with the set of workspace folders. When the intersection is
empty (user selected a repo that isn't open in the current workspace), the
explicit `enabled_repos` allowlist wins — their stated intent overrides
workspace membership so nothing silently scans everything.

CLI flags override config.yaml values. The `--budget`, `--interval`,
`--max-concurrent`, and `--dry-run` flags map directly to their config.yaml
equivalents.

## Cross-Repo Dependency Detection

The graph builder detects dependencies from three sources:

### GitHub Native (intra-repo)

Uses the `blockedBy` GraphQL field on issues. These are created via the GitHub
UI or the `addBlockedBy` GraphQL mutation. The list is read page by page to
its end, and a list that cannot be read whole fails the read (#1682): a
blocker past the first page is still a blocker.

```graphql
blockedBy(first: 5) {
  pageInfo { hasNextPage, endCursor }
  nodes { number, state, repository { nameWithOwner } }
}
```

### Body Text (same-repo and cross-repo)

Regex patterns in issue bodies, here in a workspace holding `acme/platform`,
`acme/mobile`, `acme/dashboard`, `acme/store` and `acme/acme-api`:

```
Blocked by platform #535
Blocked by acme/acme-api#100
Depends on: mobile #127, dashboard #152
Depends on acme/mobile#127
Depends on: #1187
Depends on #1187, #1190 and #1195
Blocked by #1187
`blockedBy` acme/platform#1253
**Depends on:** #3, #4
```

**Every spelling of the keyword is accepted, including the board field's own
name.** The two halves may be joined by a space, a `-`, an `_` or nothing at
all — `blocked by`, `blocked-by`, `blocked_by`, `blockedBy`, and likewise
`depends on` / `depends-on` / `depends_on` / `dependsOn` — matched
case-insensitively, and backticks or asterisks around the keyword are ignored,
so `` `blockedBy` `` and `**Depends on:**` both declare. The keyword must end
on a word boundary, so the identifier `blockedBySomething#5` declares nothing.
The halves stay paired: `blocked on` and `depends by` are not keywords.

Until #1505 only the two prose spellings matched, while authors habitually copy
the `blockedBy` / `dependsOn` field name out of the board — a dashboard issue
that said "This issue is `` `blockedBy` `` acme/platform#1253" produced no edge
and dispatched over an open blocker, and the planning stage then paid to
rediscover it. One keyword alternation is defined once in
`internal/depgraph/parser.go` and composed into every pattern, so no pattern
can drift out of step with the others again.

A keyword also claims **repo-qualified** references throughout its sentence,
not only the one immediately after it, which is how the second blocker in

```
`blockedBy` acme/platform#1253 and, per the Wave-1-first rule, acme/platform#1252
```

is honoured — the same claim the bare `#N` forms have always had.

A short repository name resolves against the **workspace's own
repositories**. Each repository the workspace knows answers to its bare name:
the checkout itself, every member of `.vscode/nightgauge-workspace.yaml` and
every sibling checkout, each counted only when its own
`.nightgauge/config.yaml` names its owner and repo, plus every repository in
the scheduler's repo set. So in a workspace holding
`example-org/widget-api`, `Blocked by widget-api #12`,
`Blocked by widget-api#12` and `Blocked by example-org/widget-api#12` all name
`example-org/widget-api#12`, and a name with a dot in it (`site.dev`,
`example-org/site.dev#12`) resolves the same way. The pickup gate, the
dispatcher's graph, `graph build` and `next` resolve through the same map
(#2349). Before #2349 they resolved short names through the example
repositories of this page (`acme/platform`, …): a sibling's name glued to its
`#` produced no edge, and one written with a space gated on the declaring
repository's own same-numbered issue. A reference with **no** repo token
resolves to the declaring issue's own repository.

**A name that resolves to no repository holds the issue.** A name is a
repository directly after the keyword (`Blocked by core #12`), as the first
word of a dependency-section entry (`- ❌ core #12`), and anywhere in a
declaration when it is glued to the `#` (`core#12`). When that name is not one
of the workspace's repositories, or is a bare name two of them share, the
dependency is unresolved: the dispatcher fails closed and names the line in
its hold reason, until the line names a repository. `owner/repo#N` always
does, inside the workspace or outside it. The pickup gate (`hook check-deps`)
skips an unresolved reference, as it skips any it cannot fetch. Words that
describe a reference rather than name its repository (`issue`, `PR`, `epic`,
`task`, …) and counts are not repository names, so `Blocked by issue #12` and
`Blocked by PR#12` are the declaring repository's `#12`. Elsewhere in the
sentence, a word followed by a space and a `#N` is read as prose, and the `#N`
as the declaring repository's own issue: in `Depends on: mobile #127, web #152`
in a workspace with no `web` repository, the second reference is the declaring
repository's `#152`. Spell such a list item `owner/repo#N`.

The same-repo forms were added in Issue #1492. Until then every pattern
required a repo token before the `#`, which made the scheduler _stricter about
a dependency in another repository than about one in its own_: "Depends on:
platform #535" held the issue and "Depends on: #1187" — the far more common
spelling — produced no edge at all, so an issue whose only prerequisite was in
its own repo dispatched, and feature-planning discovered the prerequisite by
reading prose the scheduler had ignored.

Two rules keep the bare form from over-matching:

- A bare `#N` counts only where a dependency is being **declared**: after a
  "Blocked by" / "Depends on" keyword on that line (text _before_ the keyword
  is excluded, so `Closes #99 — depends on #100` declares one dependency), or
  under a `## Dependencies` / `## Blocked by` / `## Depends on` /
  `## Cross-Repo Dependencies` header. A `#N` in narrative prose is a
  reference, not a blocker: promoting incidental mentions to hard edges
  silently stalls dispatch, which is why URL extraction was already scoped to
  these same contexts.
- A declaration **lives on one line**. A keyword ending one line does not
  reach a reference opening the next: prose hard-wrapped after "does not …
  depend on" used to declare the reference it denied.
- A keyword claims **its own sentence, not the rest of the line**. Each
  declaration runs from the keyword to the earliest of the next keyword on that
  line or a sentence terminator (`.`, `;`, `!`, `?` followed by whitespace or
  end of line, optionally through closing emphasis, brackets or quotes, so
  `**Depends on this epic.** … (#948)` ends at the `.`); a `.` inside a token — `v1.2` — is not a terminator, and a `;`
  followed immediately by another reference is a list separator, so
  `Blocked by #1187; #1190` remains one enumeration. Every keyword on the line
  is honoured with its own source label, so `Blocked by #5. Depends on #6`
  declares both. Before this, one keyword claimed every `#N` to end of line and
  a second sentence became a hard edge:

  ```
  Blocked by Epic #295. Reaches its full value with Epic #301 — …
  ```

  declares one dependency, `#295`; reading `#301` as well held two ready child
  issues indefinitely and, through the epic cascade, their siblings (#1502).

- Inside a dependency section, a `#N` **introduced by a parent/child or
  bookkeeping relation is not a dependency**: `Part of #N`, `Parent`, `Epic`,
  `Sub-issue of`, `Child of`, `Tracks`, `Tracked by`, `Related` / `Related to`,
  `See also`, `Closes`, `Fixes`, `Resolves`, and the `(Wave N)` planning
  parenthetical, with or without a repository in front of the `#N`
  (`Part of acme/platform#308`). The section rule reads a line's _position_ as
  the declaration,
  and authors put the epic membership line inside the section — so without this
  `Part of #308` became an edge to the parent epic, which never closes before
  its children, deadlocking the issue and every sibling reached through the
  epic cascade (#1497). The relation must sit immediately in front of the
  reference: `- #535 — needed for the epic rollout` is still a dependency.
- A declaration that **relates two other issues** with an arrow
  (`#479 ← #478`, `#5 -> #6`) describes their wiring, not a dependency of the
  issue whose body it is in. `blockedBy wiring: #479 ← #478, #480 ← #478` in
  an epic body declares nothing for the epic (#1937).
- **Fenced code blocks are not read.** A fence quotes pasted output, logs or an
  attention card; `blocked by #478` inside one is evidence, not a declaration
  (#1937).
- A `#N` already qualified by a repo token ("platform #535",
  `acme/platform#535`) is **not** also read as a same-repo reference, which
  would block on an unrelated issue that happens to share a number.

The non-gating markers below apply to these forms exactly as they do to the
qualified ones.

### Structured Section

A dedicated section in the issue body with status indicators:

```markdown
## Cross-Repo Dependencies

- ✅ platform #535 — API endpoint verified
- ❌ mobile #127 — not yet implemented
- ⚠️ dashboard #152 — partial implementation
- ⏸️ acme/store #209 — deferred, out of scope for this epic
```

Entries read the same way under `## Dependencies`, `## Blocked by` and
`## Depends on`: the word in front of an entry's `#N` is its repository, and
a repo-qualified reference anywhere on a section line is a dependency in that
repository. Before the #2349 review only `## Cross-Repo Dependencies` read an
entry's repository, so `- widget-api #12` under `## Dependencies` declared
nothing at all.

#### Which markers gate dispatch

**The status marker is not decoration — it changes whether the entry becomes a
scheduler edge.** Entries in this section are parsed into real dependency
edges, and an open blocker stops the issue (and, via the epic cascade below,
every sub-issue of an epic that carries it) from dispatching.

| Marker                         | Becomes an edge? | Meaning                                                                                                                                                                                                                                    |
| ------------------------------ | ---------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `✅`                           | **Yes**          | Verified as satisfied (sets `Verified`); still an edge until the issue closes.                                                                                                                                                             |
| `❌`                           | **Yes**          | Known-unsatisfied dependency.                                                                                                                                                                                                              |
| `⚠️`                           | **Yes**          | "Watch this" — a real dependency with caveats, deliberately still gating.                                                                                                                                                                  |
| `⏸️`                           | **No**           | Deferred / recorded for context. Documentation, not a dependency. Unconditional — see precedence below.                                                                                                                                    |
| `deferred` / `not-gating` text | **No\***         | Same as `⏸️`, for authors writing prose instead of a marker. **\*Except** on a line that also declares `Blocked by …` / `Depends on …` — see precedence below.                                                                             |
| _(no marker)_                  | **Yes**          | A plain, unmarked entry reads as a real blocker to a human author, so it gates by default ([#132](https://github.com/nightgauge/nightgauge/issues/132)). Not `Verified` (no `✅`). Use `⏸️` or a `deferred`/`not-gating` token to opt out. |

**Rollout note ([#132](https://github.com/nightgauge/nightgauge/issues/132)):**
existing unmarked entries begin gating on upgrade — no manual edit is needed to
opt in, since "no marker" now matches what the section header already implies.
Add `⏸️` or a `deferred`/`not-gating` token to any existing entry you want to
keep as documentation-only.

#### Precedence when signals conflict

Three things on one line can disagree: an author-placed marker, an explicit
dependency declaration, and a textual token. They resolve strongest-first:

1. **The `⏸️` marker beats everything.** Somebody typed it deliberately, so it
   wins even on a `Blocked by …` line — writing both means the marker.
   `- ⏸️ Blocked by acme/store#209 — deferred` is inert, by design.
2. **An explicit declaration beats a textual token.** `deferred`,
   `not-gating`, and `non-gating` are ordinary words that show up
   incidentally, so they never override an author who wrote `Blocked by …` or
   `Depends on …` outright on that same line.
   `- Blocked by acme/platform#491 — needed for the deferred rollout` **is** an
   edge: the declaration is the stated intent; "deferred" is describing the
   rollout, not the dependency.
3. **Otherwise the textual token suppresses.** With no declaration on the line,
   `deferred` / `not-gating` / `non-gating` mean what they say.

The asymmetry is deliberate. Dropping a real edge is a _permissive_ failure —
the scheduler dispatches work before its prerequisite, silently, with no
symptom an operator can see. That is worse than the loud failure this section
exists to prevent (a spurious edge halting a fleet), so an incidental adjective
never gets to delete a dependency somebody declared explicitly.

Use `⏸️` (or the word `deferred`) when you want to record a relationship the
work has been rescoped away from. Use `⚠️` only when the dependency really
should hold up dispatch. Writing `⚠️` on a dependency you have been rescoped
away from will stall the issue and, for an epic, its whole sub-tree — this is
the failure mode [#126](https://github.com/nightgauge/nightgauge/issues/126)
exists to prevent.

#### Telling a body-derived edge from a real relation

Body text re-creates its edges on every graph rebuild, so deleting a GraphQL
`blockedBy` relation does not clear an edge that came from prose. When the
scheduler blocks a dispatch it names the edge's provenance:

```
autonomous: blocked owner/repo#42 by epic dep owner/repo#209 (status="(via epic #40) OPEN", edge=structured_section from issue body line "- ⚠️ acme/store#209 — store distribution")
autonomous: blocked owner/repo#42 by open dep owner/repo#7 (status="Ready", edge=blockedBy)
```

`edge=blockedBy` is a real GitHub relation — fix it on the issue.
`edge=structured_section` / `body_text` / `depends_on` came from the quoted
line — fix the issue body. `graph build --json` reports the same provenance on
every edge (`source`, and `sourceLine` for body-derived edges).

### Spike Routing for Cross-Repo Epics

When a cross-repo epic decomposition contains a spike-shaped architectural
decision, the `nightgauge-issue-create` skill routes through one of
three paths defined in
[docs/SPIKE_CONTRACT.md](SPIKE_CONTRACT.md#choosing-between-path-a-b-and-c):
**Path A** (same-repo materialization), **Path C — Spike-with-implementation**
(the preferred default for cross-repo), or **Path B** (concurrent siblings,
opt-in).

For cross-repo epics the orchestrator expects **Path C** by default. Under
Path C there is no standalone `type:spike` issue; the first dependent
ticket commits an ADR (`docs/decisions/{NNN}-{slug}.md`) inside its own PR,
and subsequent dependents block on that first ticket via native `blockedBy`.
This eliminates the single-point-of-failure failure mode where a
human-only spike issue stalls every dependent in the epic — see the
[#328 worked example](SPIKE_CONTRACT.md#path-c-worked-example) for the
historical incident this default exists to prevent.

The orchestrator does not need to special-case Path C: it reads native
`blockedBy` relationships through the same GraphQL field used for any other
intra-repo or cross-repo dependency. The graph builder treats the
ADR-bearing first ticket as a normal blocker for the rest of the epic.

## CLI Reference

| Command                                    | Description                                   |
| ------------------------------------------ | --------------------------------------------- |
| `autonomous run`                           | Start the scheduler loop                      |
| `autonomous run --dry-run`                 | Preview without executing                     |
| `autonomous run --budget N`                | Set token budget ceiling                      |
| `autonomous run --interval 30s`            | Set scan interval                             |
| `autonomous run --max-concurrent N`        | Set pipeline slot count                       |
| `autonomous run --repos a,b,c`             | Specify repos (comma-separated)               |
| `autonomous run --owner ORG`               | Set GitHub org/owner                          |
| `autonomous run --project N`               | Set project board number                      |
| `autonomous run --json`                    | Output final status as JSON                   |
| `autonomous run --adapter NAME`            | Pin the CLI stage adapter (see below)         |
| `autonomous status`                        | Show current state (human-readable)           |
| `autonomous status --json`                 | Machine-readable output                       |
| `autonomous resume`                        | Clear a halt/pause and resume (#405)          |
| `autonomous resume --json`                 | Machine-readable resume result                |
| `autonomous clear-failures <owner/repo#N>` | Lift one issue's lifetime failure cap (#1487) |
| `autonomous clear-failures --all`          | Lift the cap for every issue                  |
| `autonomous clear-failures --json`         | Machine-readable clear result                 |
| `autonomous stop`                          | Signal the scheduler to stop                  |
| `autonomous stuck-epics`                   | List epics detected as stalled (#4073)        |
| `autonomous stuck-epics --json`            | Machine-readable stalled-epic list            |
| `graph build`                              | Build and display the dependency graph        |
| `graph build --json`                       | Machine-readable graph output                 |
| `graph build --repos a,b,c`                | Specify repos for graph                       |

### Which executor runs the stages (#1336)

The scheduler has three ways to execute a dispatched issue, chosen at start
and printed as `Stage executor: …` before the first scan:

| Entry point                        | Executor                                                                               | Needs                                                                                                             |
| ---------------------------------- | -------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------- |
| VS Code → `nightgauge serve`       | `ipc` — the extension's `IpcStageRunner` spawns the agent CLI and streams progress     | the extension attached over the daemon socket                                                                     |
| `nightgauge autonomous run`        | `cli:<adapter>` — the Go binary spawns the agent CLI itself (`ExecutionManagerRunner`) | a logged-in adapter on the host (`--adapter`, `NIGHTGAUGE_ADAPTER`, `ui.core.adapter`, default `claude-headless`) |
| either, `pipeline.executor: cloud` | `cloud` — `POST /v1/pipeline/dispatch` on the platform                                 | `platform_url` and `api_key`                                                                                      |

`autonomous run` used to build its scheduler with **no** adapter, so the CLI
path scanned, selected, moved an issue to In progress, and then failed its
first stage with `execution manager has no skill runner adapter configured`.
It now resolves the adapter exactly as `nightgauge run` does. `serve` still
deliberately carries no adapter: in IPC mode stages belong to the extension.

## VSCode Commands

| Command                         | Description                                             |
| ------------------------------- | ------------------------------------------------------- |
| `Autonomous: Run`               | Start with confirmation dialog                          |
| `Autonomous: Dry Run`           | Preview what would execute                              |
| `Autonomous: Pause`             | Pause scanning (state preserved)                        |
| `Autonomous: Resume`            | Resume from pause (and release every halted repository) |
| `Autonomous: Resume Repository` | Release ONE halted repository (#1148)                   |
| `Autonomous: Stop`              | Stop and show summary                                   |
| `Autonomous: Status`            | Show full status report                                 |

## Repo-Scoped Halt on a Terminal Failure — #1148

A terminal stage failure halts **the repository that produced it**, not the
fleet.

Before this, `ConcurrentPipelineManager.haltQueueOnSlotFailure` answered one
issue's validation failure by clearing the entire queue and calling
`autonomous.pause`. In a multi-repo workspace that stopped **every**
repository until a human clicked Resume: the blast radius was the workspace,
the evidence was one issue in one repo.

**The scope unit is the repository, not the project board.** A board is a view;
two repos can share one and still have entirely separate code, tests, worktrees
and CI. Everything else the scheduler decides at this granularity is already
keyed by repo — the per-repo concurrency cap, the `owner/repo#n` lifetime-failure
and quarantine keys, the repo allowlist — so a repo-keyed halt is the existing
grain rather than a new one.

**What a halt does and does not stop:**

|                                    | Behaviour                                                                                       |
| ---------------------------------- | ----------------------------------------------------------------------------------------------- |
| New dispatches in the halted repo  | Stopped, until an explicit Resume                                                               |
| New dispatches in every other repo | Unaffected                                                                                      |
| Runs already in flight, any repo   | Untouched — the halt only suppresses future dispatch, exactly as the fleet-wide halt always did |
| Local queue                        | Only the halted repo's pending items are drained; other repos' queued work stays                |
| Fleet `status`                     | Stays `running` — read `pausedRepos` alongside it                                               |

The halt is persisted in `AutonomousState.pausedRepos` (keyed `owner/repo`,
carrying the reason, trigger, issue and stage), survives a restart, and is
cleared **only** by an explicit human action:

- `autonomous.resumeRepo` — the `Autonomous: Resume Repository` command, and
  the Retry option on the repo's terminal-failure Action Center card.
- `autonomous.resume` — the fleet-wide Resume, which means "go again"
  everywhere and therefore releases every halted repo.

Nothing auto-clears it. Narrowing the blast radius does not remove the gate.

**Discoverability.** A halted repo whose status line still reads `running` is a
halted repo that gets forgotten, so the halt is surfaced in four places: the
standing terminal-failure card (titled with the repo), the
`Autonomous: Status` report's _Halted repositories_ section, the modal the
extension raises at halt time, and the **Repositories view's per-row warning
badge**.

The badge is the only one of the four that is passive — the first three are a
notification you can miss, dismiss, or arrive too late for. On the tree, a
halted repository renders with a ⚠ warning icon in place of its repo icon, an
`⚠ Autonomous halted` description, and a tooltip naming the issue and stage
that stopped it. It carries a `-halted` suffix on its `contextValue`, which
gates an inline ▶ Resume action (`nightgauge.autonomousResumeRepo`) on that
row; the action confirms, then releases that repo only.

Without it the sole symptom on the tree is an absence — a Ready issue that
never gets picked up — which is indistinguishable from the repo being
unchecked, from an empty board, and from the scheduler being busy elsewhere.

Because a repo halt deliberately does not move the fleet `status`,
`autonomous.statusChanged` never fires for one. The IPC server emits
`autonomous.repoHaltChanged` instead, from every path that raises or releases a
halt (`autonomous.pauseRepo`, `resumeRepoAndEnsureRunning`, and the fleet
`resumeAndEnsureRunning`, which clears them all). The payload carries only a
count: a client that cares re-reads `autonomous.status` for the records, so
halt data has one wire shape rather than two that can drift.

### Two things that deliberately do NOT halt

- **A `blocked` terminal with a durable out-of-scope finding** (#1142/#1147).
  That run already classified itself, wrote
  `blocked-findings/<issue>.json` in the pipeline state directory, posted the issue
  comment and raised its own card; pickup defers at zero cost on re-dispatch.
  There is nothing a human triages by also freezing the queue. Keyed on the
  typed `outOfScopeFinding` flag — the other producer of `blocked` (a
  pr-merge repo-config dead end) is a real fault and still halts.
  While the finding defers the issue, pickup keeps its card open, raising it
  again if it was resolved or expired, and clears the finding itself once every
  native `blockedBy` edge of the issue is closed (#3081). A Ready issue held
  only by a dependency closed without the validation marker, and a cycle of
  open `blockedBy` edges, each raise a card as well; see
  [ATTENTION_PRODUCERS.md](ATTENTION_PRODUCERS.md#scheduler-holds-that-used-to-be-silent-3081).
  A run that stops `issue_closed` is a skip: the issue leaves the candidate
  set (`closed-stop`, persisted as `closedStops`) until the graph shows the
  close.
- **Environmental, overload and network terminal kinds**:
  `stream_idle_timeout`, `rate_limit_quota_exhausted`, `network_unavailable`,
  `api_overloaded`, `api_connection_lost`, `github_network_outage`,
  `stall_kill`. Unchanged by #1148 and pinned by test — the Go scheduler
  auto-recovers all of them. This skip set predates #1148 and is
  deliberately untouched by it.
- **`host_slept`** (#3136). The host slept through the stage, so the limit
  that expired measured sleep, not the issue. Go books it like `stall_kill` and
  `PauseRepo` declines a slot-failure halt for an issue whose latest recorded
  failure is `host_slept`. See
  [macOS hosts must not idle-sleep](#macos-hosts-must-not-idle-sleep-while-the-scheduler-runs).
- **`adapter_auth_failed`** (#1169). The pipeline-start auth pre-flight refused
  to launch. Go already routes the kind as retryable infra and says so —
  "no lifetime-cap increment, no cascade feed, no pause" — so halting here
  overrode a decision that had already been made, exactly as the pre-#3835
  `api_overloaded` path did. An auth lapse is operator-local environment state,
  identical in kind to the quota and network entries above, and it costs zero
  tokens because nothing has run yet. In the incident that produced this fix
  the halt fired **five times, once per repo** — the repo-scoped halt working
  correctly on a cause that was global.

### Who tells the operator about an adapter auth lapse — #1168

The environmental skip above returns **silently**, and for `adapter_auth_failed`
that would leave a condition under which _nothing can run_ with no user-facing
surface at all. The observed report was "I restarted autonomous and everything
stopped."

**Exactly one layer tells, and it is `HeadlessOrchestrator`'s pre-flight gate**
(`packages/nightgauge/src/utils/adapterAuthNotice.ts`), not
`ConcurrentPipelineManager`. The gate has the structured failures — adapter name
and the SDK's per-adapter `suggestedFix` — where the halt path has only a
composed error string; it covers manual runs as well as queued ones; and it is
the only place that observes the later SUCCESS, which is what lets the surface
auto-resolve. Three properties are pinned by test:

- **Deduplicated per adapter, not per issue.** Five refused dispatches produce
  one warning, not five. The outstanding set is module-scoped, so every
  concurrent slot's orchestrator shares it.
- **No credential material.** The probe's `reason` carries an adapter auth-state
  blob; only the adapter name and the static remedy are surfaced. The blob stays
  in the output channel.
- **Retracted on success.** The pre-flight's pass path clears the notice, which
  also re-arms it so a later lapse is reported again.

An Action Center card would be the natural home for a standing, auto-resolving
condition, and it is not available here: `attention.raise` forbids a raiseable
producer from being `Standing`, and a sweep producer has no adapter state —
giving it one would mean a second auth probe in a second layer.

`tests/services/concurrentPipelineManager.goHaltParity.test.ts` reconciles the
two layers directly: every kind Go's own branch declares no-pause for is either
mirrored in the extension's skip policy or listed there with a reason, so the
next kind cannot slip through the same gap.

**Fallback.** A dispatch whose repo identity could not be determined cannot be
scoped, so it falls back to the fleet-wide halt. Guessing a scope for an
unattributable failure would let a real defect keep dispatching.

## Dogfood Supervisor — #3477

The daemon does the routine work a long-running supervisor session used to do.
Each duty is a machine-tier opt-in ([CONFIGURATION.md](CONFIGURATION.md#self_update-and-supervisor-issue-3477)).
Three of them call no model.

**Release channel (`self_update`).** `internal/selfupdate` polls the channel.
`stable` is the newest stable Release. `rc` is the newer of that and the newest
staging build. A release candidate has no Release
([GIT_WORKFLOW.md](GIT_WORKFLOW.md)), so a staging build is the
`rc-artifacts-<tag>` artifact of a run that meets all of these:

- `staging.yml`, event `push`, successful, from the source repository itself;
- on an exact `vX.Y.Z-rc.N` tag that still resolves to the run's commit;
- that commit is on the default branch;
- the artifact is that run's, unexpired, and has a `sha256` digest.

Main builds and dispatched scan runs never qualify, and a read error installs
nothing. An rc machine runs builds that have not had the VirusTotal scan, which
follows the soak ([RELEASE_CHECKLIST.md](RELEASE_CHECKLIST.md)).

Before it stops anything, the controller checks what it can: the build has this
platform's files (or, for an artifact, a credential that can download it) and
the CLI is not owned by a package manager (a Homebrew, Nix or Snap path is refused).
A build that fails this check, or whose install fails, raises the
`self-update-install-failed` card and is retried after six hours or as soon as a
newer build appears; the fleet is never drained for it again in between. A
channel GitHub refuses to show raises the same card, with no drain.

On a newer build that passes, the controller places the _drain hold_ and waits
until nothing is in flight. In flight is every run this daemon serves:

- autonomous and refinement runs;
- runs the Go scheduler executes (`pipeline.run`, `pipeline.runItem`, the
  queue, epic waves) and stages waiting on the IPC bridge;
- queue items this daemon handed out and the extension is running;
- extension-registered runs with a fresh lease or a live stage process (an
  orphan is neither, so it cannot wedge the drain);
- admitted starts that have not registered yet;
- tracked background work (board writes, a Dependabot merge, a judgment call).

None is killed; the drain log names them. When none remain, the controller
resolves the newest build again, so a build published during the drain is the
one installed and one no longer published is not. It writes
`self-update-pending.json` to the pipeline state directory (phase
`installing`), then installs:

1. A staging zip is checked against the API's digest. Every download is https
   to GitHub's API, web, asset and artifact-storage hosts only, and the token
   is never forwarded on a redirect.
2. The archive and the VSIX are checked against `checksums.txt`, and the staged
   CLI must report its version, before anything changes.
3. The files shipped beside the binary (`opencode-plugin/`,
   `git-hooks/pre-push`) and the CLI are swapped, then the extension is
   installed. A failure puts all of them back, restores the marker and
   releases the drain hold. A change that cannot be undone, or a CLI that
   already differed from the running build, places the standing hold and
   raises `self-update-mismatch`.

An install holds `.nightgauge-install.lock` beside the CLI, so the daemons of
several windows install one at a time, and each re-reads the installed version
under it: a newer one is never replaced and places the standing hold. Every
subprocess has a deadline (30 seconds to read a version, 5 minutes to install
the extension). An extension install killed at its deadline is undone and
places the standing hold, because the editor may have applied it.

Before the restart it waits again, seals admission, and quiesces the autonomous
loop: exec runs no deferred call, and this is what releases the sleep
assertion. It then re-execs the CLI with the same arguments; if exec fails, the
loop comes back held. The process id and the editor's stdio pipe survive the
re-exec, so the extension reads a second `ipc.ready` on a live connection as
a reconnect: it rejects what was in flight and sends again the state it had
pushed (executor, workspace, session token, telemetry consent).
`NIGHTGAUGE_BIN` and `NIGHTGAUGE_SKILLS_ROOT` values that pointed into
an earlier extension bundle are moved to the new one.

Admission has two holds. Each has one owner and its own release, and admission
is stopped while either is set:

| Hold     | Placed by                                                                                   | Lifted by                                             |
| -------- | ------------------------------------------------------------------------------------------- | ----------------------------------------------------- |
| drain    | one check that found a newer build                                                          | that check ending without an install, or the restart  |
| standing | a build that did not verify, could not be restarted into, or half installed (with its card) | verification only: at start, or the card's one option |

So a failed install of a later build never lifts an earlier mismatch's hold.
`autonomous.start`, `autonomous.resume` and other cards' resume options touch
neither hold. The standing hold survives a restart through the marker, which is
verified at start even when the channel is off.

Both holds stop new runs on every route: autonomous and refinement dispatch,
`pipeline.run`, `pipeline.runItem`, each queue pickup and dequeue, and the
extension's run, resume, retry and run-stage starts, which ask `pipeline.admit`.
An issue that is already admitted passes, and the next stage of a run and a
backtrack never ask, so a run admitted before a hold continues through all its
stages. A refused queue item keeps waiting; releasing the last hold wakes the
queue. An epic's held sub-issue is queued with its epic link, labels and
blockers, and later waves queue behind it. Status, backoffs, the breaker and operator holds are untouched.

The card's **Verify and use the installed build** accepts only a CLI, extension
bundle and skills that are one version. The running version must verify, and
then the hold clears. Another version (a rollback, a manual install) is written
to the marker and restarted into, and clears the hold when it verifies at
start. There is no option that admits work on an unverified build.

The new process verifies three things before it admits anything. Anything it
cannot check fails, and the failure names the part:

1. The installed CLI: this process's version and `<installed CLI> version`. The
   path is resolved on the machine as the installer resolves it, never read
   back from the marker, which agent stages could write. The files shipped
   beside it must match the digests the running binary pins.
2. The extension's bundled binary: `code` lists the extension at that version,
   and `<bundle>/dist/bin/nightgauge version` reports it. The bundle is the one
   VS Code records, with a verified signature, never another directory that
   happens to be on disk. With no `code` on `PATH` this part fails.
3. The installed skills: the bundle's `dist/build-info.json` carries that
   version, every stage's skill is under its `dist/skills`, and a set
   `NIGHTGAUGE_SKILLS_ROOT` points at that tree.

The outcome:

- A match clears the marker, both self-update cards and the hold, and starts
  the autonomous loop again when the fleet was dispatching before. The intent
  is sampled again just before the restart and carried through a mismatch. A
  Pause or Stop at any point since revokes it, so a paused, stopped or halted
  fleet comes back stopped. It calls only Start, never Resume, so the breaker
  and failure counters stay. The repository allowlist it was started with is
  in the marker and is applied first; it can only narrow what the new process
  serves, and with no repository in common the loop is not started.
- An `installing` marker also clears when the previous build is still
  consistently installed: the interrupted install changed nothing.
- A mismatch keeps the hold and raises `self-update-mismatch`. The marker stays,
  so every later start re-verifies.

Restarting in place is not available on Windows, so there it raises the card.
That process does not install the same build again. The operator restarts
the daemon.

**Dependabot PRs (`supervisor.dependabot`).** A PR counts as Dependabot's only
when `dependabot[bot]` opened it from a branch of the repository itself.
Labels are never enough, and a fork's branch never counts. Drafts are skipped.
The supervisor reads every page of each served repository's open PRs and uses
the latest run of each check:

| PR checks                                            | Action                                                                                 |
| ---------------------------------------------------- | -------------------------------------------------------------------------------------- |
| any pending, or none yet                             | wait                                                                                   |
| all green (success, neutral or skipped)              | merge at that head with `MergePRAtHead` (`nightgauge pr merge`'s path, queue included) |
| every failing check went green on main since the cut | one `@dependabot rebase` per head SHA, remembered in `state.json`                      |
| anything else                                        | one `dependabot-red` card naming the failing checks                                    |

"Went green since the cut" takes evidence, because a bump that breaks a check
itself looks the same at the tip. All three must hold: the head does not
contain the base tip; the check passed on the tip; and it really failed
(failure, error, timed out or startup failure, never cancelled or absent) on a
main commit from the merge base up to the tip. The newest 20 first-parent
commits and the merge base are read. No evidence means a card.

A failing check still running on the base means wait, not a card. A pass is
skipped while admission is held, and runs as tracked work a self-update drain
waits for. The rebase memo is saved before the comment is posted, so a restart
between them never comments twice. A post whose response was lost is looked for
in the PR's comments before another is sent. A read error means nothing is
merged, commented or retracted on its strength, and protects only that
repository's cards and memos. Each repository is read and written as its own
configured identity.

Before a merge or a rebase comment, every commit of the PR is checked, not only
its opener. Each needs `dependabot[bot]` as author, `dependabot[bot]` or
`web-flow` as committer, and a verified signature. An empty list, or one at
GitHub's 250-commit limit, is refused. Any of these raises the PR's
`dependabot-red` card naming the reason.

The merge is pinned to the head whose checks were read, and green is read once
more just before it. The direct merge and the enqueue both send
`expectedHeadOid`. A different head is refused, a queued entry whose head moved
is dequeued, and a pinned merge never rewords a commit.

A failed merge keeps the PR's card, naming the failure or the failing
merge-group checks. It is not retried until the head or base tip changes, and
at most three times per head. Transport, 5xx and rate-limit failures are
retried without counting.

A settled verdict, green or red, is reused with no check request while the PR's
head and its base branch's tip are unchanged. What can change without a SHA
change (pending or absent checks, and any verdict older than an hour, which a
manual re-run may have changed) is read with ETag-conditional requests, whose
304 reuses the stored reading. After a re-run on the same commit a card can
therefore take up to an hour to clear. The only deliberate fresh read is the
one immediately before a merge.

**Self-clearing fleet cards.** See
[ATTENTION_PRODUCERS.md](ATTENTION_PRODUCERS.md#the-dogfood-supervisors-producers-3477).

**Judgment (`supervisor.judgment`).** Three events start one model call each,
deduplicated by a per-event key that survives restarts:

- a run that failed with no terminal kind (once per issue, so a failing issue
  cannot loop model calls and releases);
- a third consecutive partial delivery of one issue (counted once per partial
  PR at re-admission, and reset by a re-admission with no pending remainder);
- a run parked at the review's round cap (once per issue; a later cap stays
  with the review-cap card).

A model call that fails (a timeout, an outage) is not a decision: it raises
an owner card and writes no record, so the event is judged when it recurs.

The context is built from the event, the run's records and the issue's title
and body, capped at 24 KiB, with each section truncated to its share. It never
includes a session history. The records are, by event:

- unclassified failure: the failed stage's status, error, gate results and
  output tail, from that run (its history record, or its runtime when this
  process ran it, since history is written after the completion hook);
- partial-delivery streak: the last three trusted partial-delivery comments;
- review cap: the findings standing in the cap's ledger record.

A record that cannot be read appears as `not read: <why>`. So does the issue
when the [eligibility gate](#eligibility-gate-270-2130) does not vouch for its
current text.

The model has no tools: no built-in, no MCP server and no allow rule, in
restricted mode, without the forge tokens. Its answer is its reply. An adapter
that cannot run such a turn leaves judgment off; there is no agentic fallback.
The answer must validate as one of `release_with_steer`, `file_defect`,
`fold_defect` or `leave_for_owner` before anything acts:

| Decision             | Acts through                                                                                                        |
| -------------------- | ------------------------------------------------------------------------------------------------------------------- |
| `release_with_steer` | an operator steer, then `ClearIssueFailures` for that issue and a rescan (a repository halt stays for the operator) |
| `file_defect`        | the follow-up materializer, for that one `producer:judgment` record (its gate, trust check and dedupe)              |
| `fold_defect`        | an inert comment on the named open issue                                                                            |
| `leave_for_owner`    | a `judgment-owner` card                                                                                             |

The decision record is written to `judgment/<key>.json` in the pipeline state
directory. Invalid answers and failed actions also become owner cards.
`file_defect` is `acted` only with the number of the issue it created or
folded into; a closed filing gate, a refusal or an error is an owner card.

Credential shapes are redacted on both sides of the model: in every record,
event detail and issue text before the prompt, and in every answer field before
it is stored, carded, steered or posted (the run's log too). Text posted to
GitHub is also fenced, with mentions, slash and bot commands and HTML comments
made inert.

**Supervisor log.** The daemon appends one UTC-dated line to
`~/.nightgauge/supervisor/supervisor.log` when it installs an update, verifies
one after the restart, merges a dependency PR, auto-resolves one of the
supervisor's cards or records a judgment decision. A line holds no model text.
Read it instead of a handoff to see what the loop did.

## Learning and Calibration: Where a Run's Size Comes From — #1515

Every terminal run writes two things the self-improvement loop reads: the V2
history record (`history/<date>.jsonl`) and the outcome corpus
(`history/outcomes.jsonl`), both in the clone's pipeline state directory
(`nightgauge layout path pipeline`). Both carry the run's
**size**, and size is not a display field — it is the join key the pre-flight
cost estimator matches historical runs on. A record written without it is
unusable as calibration input, and the projection silently collapses back to
the raw static estimate (#112).

It used to come from the issue's `size:*` label and nothing else. Most issues
carry no such label — on 2026-09-06, 12 of 14 completed runs had none — so most
records recorded no size, while **every one of those runs had already assessed
one**: the feature-planning skill writes `complexity_assessment.size_label` into
`planning-{N}.json` before it writes anything else. The information existed at
run time and was thrown away at record time.

### Three sources, one precedence

`orchestrator.ResolveRunSize` is the single place the order is written, and both
terminal writers call it — `Scheduler.recordOutcome`/`recordV2History` on the
autonomous path, and the `pipeline.notifyComplete` handler in `internal/ipc` on
the extension path.

| Order | Source               | Where it comes from                                       | `size_source` |
| ----- | -------------------- | --------------------------------------------------------- | ------------- |
| 1     | The issue's own term | Project board `Size` field, then a `size:*` label         | `label`       |
| 2     | The planner          | `complexity_assessment` in the run's `planning-{N}.json`  | `planner`     |
| 3     | The estimator        | `complexity.Estimator` over the issue's title/body/labels | `estimator`   |

The resolved bucket lands on the run record as `size`, with `size_source` beside
it. `planner_size` is recorded **whenever the planner assessed one, including
when a label won** — a label that disagrees with the planner is the most
informative row the corpus gets, and collapsing it to a single winner throws
away the only evidence that they disagreed.

The `#112` "this run cannot calibrate the estimate" warning now fires only when
**all three** sources come up empty. It used to fire on any run without a label,
i.e. on nearly every run, which is how an operator learns to scroll past it.

### What reaches the outcome corpus, and what does not

`learning.Outcome.predictedSize` accepts the first two sources only, and records
which one in `sizeSource`:

- **label** — the router actually scored this term, so the prediction is the
  run's complexity score bucketed (`small`/`medium`/`large`).
- **planner** — the router never saw the assessment, so bucketing the run's
  score would record the router's `M` default under a new name. The
  assessment's own base score is bucketed instead.
- **estimator** — never a prediction. It is a second reading of the same
  metadata the prediction would be scored against, and it is available for
  nearly every run, so admitting it would fill the accuracy denominator with
  rows that measure arithmetic rather than the router. It still fills the
  record's `size` join key, where nothing compares it to a measurement.

The estimator source is additionally gated on the estimator's **own**
confidence: a `low` confidence means it had fewer than two signals to work with,
and an unknown is spelled `""`, never a plausible-looking default.

### The size label is written back

When feature-planning completes and the issue carries **no** `size:*` label, the
orchestrator applies the planner's assessed size to the issue — one additive
REST call on the `core` bucket, no model spend, from
`orchestrator.BackfillPlannerSizeLabel` on both dispatch paths. The next run of
that backlog is then routed from a real size term instead of the router's
default.

**It never overwrites an existing label**, agreeing or not. The label is the
human's input to the router; an agent quietly replacing it is a worse failure
than the disagreement, and the disagreement is recorded on the run record
instead. A forge refusal is logged and never fails the stage: a run whose label
could not be written is exactly as well off as every run before this existed.

## Stuck-Epic Detection (No Silent Stalls) — #4073

An epic with open sub-issues, **zero eligible (unblocked) work**, and **no active
run** looks identical to a finished epic: the scheduler simply goes idle. Before
this watchdog, an epic whose merge silently failed could sit open and idle
forever — the runaway-defense conflated "no activity" with "done".

On every **idle cycle** (no candidates and no running pipelines) the scheduler
scans the dependency graph for epics in this state and surfaces them instead of
treating them as complete. An epic is flagged **stalled** when it is OPEN with at
least one open sub-issue and **none** of its open sub-issues is:

- **eligible** — Ready (or Backlog when `pickup_backlog` is on) _and_ unblocked
  (every `blockedBy` dependency closed), or
- **running** — currently in a pipeline run, or
- **actively recovering** — a pending retry/backoff is scheduled, an in-review
  recovery or conflict restart is in flight, or the most recent run (read from
  the history JSONL) was a `conflict-recovery-loop` / `branch-out-of-date`
  recovery within the last 30 minutes.

The alert names each blocking sub-issue and **why** it is stuck — an open blocker
(`blocked by #143`), a silently-failed run (`in progress with no active run — last
run: validation error`, read from history), or an un-promoted backlog item.

### Surfacing

- **Discord** — when `NIGHTGAUGE_STUCK_EPIC_WEBHOOK` (or the configured env
  var) is set, one embed is posted per newly-stalled epic, de-duplicated per the
  re-alert cooldown so a persistent stall is not re-spammed every idle cycle.
- **CLI** — `nightgauge autonomous stuck-epics [--json]` lists the epics
  flagged on the most recent idle scan (read from persisted state).
- **VSCode / IPC** — the `autonomous.stuckEpics` IPC method returns the live
  snapshot.

### Configuration

```yaml
# .nightgauge/config.yaml
autonomous:
  stuck_epic_detection:
    enabled: true # default: true
    discord_webhook_env: NIGHTGAUGE_STUCK_EPIC_WEBHOOK # env var holding the URL
    re_alert_after: 6h # cooldown before re-alerting the same epic
```

The webhook **URL is read from the environment**, never stored in `config.yaml`.
Detection still surfaces via state and the CLI when no webhook is configured.

## PR Recheck After a Transient Failure — #2607

A run can die on a transient failure (`api_connection_lost`, a network outage,
a stall) after pr-create opened its PR. The merge queue can then merge that PR
while the scheduler cannot reach the forge. The merge closes the issue, so the
issue leaves the board graph. Before this change, nothing read the PR again, and
the post-merge path never ran.

The scheduler records such runs in `pendingPrRechecks` in its state file:

- the run's PR, when a transient failure ends a run with a PR on record;
- any failed or orphaned issue whose revert could not list the repository's
  open PRs.

Each scan cycle starts a background sweep, one at a time, that reads every
entry whose issue is not running again. The next successful read is the
connectivity signal.

| PR state                   | Action                                                                                                                                                                                                                                             |
| -------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `MERGED`                   | Runs the post-merge path once, as a run that reached pr-merge would: issue close, main-check verdict, validation marker on green, and epic rollup. Records the issue completed and forces the rollup sweep so every configured board reaches Done. |
| `OPEN`                     | Reverts the issue as the failure path would. A transient kind goes to Ready and resumes at pr-merge on the same PR.                                                                                                                                |
| `CLOSED`, or no PR on file | Reverts the issue. The open-PR list decides the status.                                                                                                                                                                                            |
| unreadable                 | Keeps the entry for the next scan.                                                                                                                                                                                                                 |

A pending entry also keeps the issue's failure record when the issue leaves the
graph. No log line asks a human to move the issue by hand.

## Bounded Shutdown for Detached Board Work — #489

Board-status recovery does not run on the dispatch loop. When a pipeline fails,
the scheduler hands the board move (revert-to-Ready, move-to-Done,
promote-unblocked) to a **detached goroutine** whose deadline is
`boardRecoveryTimeout` — **80 minutes**, deliberately longer than GitHub's
rate-limit reset wait, so an exhausted API bucket makes the move _pause and
finish_ instead of dying at a short deadline and leaving the issue stuck
"In progress".

That long ceiling is what makes process exit dangerous. `nightgauge serve` can
be shut down at any point inside that window, and an exit there abandons a
board mutation with nothing to notice.

### Rebuild the extension without losing work (#1511)

**Stop does not kill running pipelines. A window reload does.**

`autonomous stop` is already the graceful exit: `AutonomousScheduler.Stop`
neither cancels nor joins in-flight work (see _Two different exits_ below), and
the extension's own Stop confirmation says so — "Running pipelines will
complete but no new issues will be dispatched." The manual queue has the same
affordance in **Nightgauge: Stop After Current Issue**
(`ConcurrentPipelineManager.pauseFilling`).

What discards running slots is the **window reload**: the extension's
`deactivate` calls `abortAll()`. `dev-install.sh` installs a new build and does
not reload; the build takes effect when the operator reloads, and that reload
during a busy fleet kills every in-flight run, each of which restarts from
scratch and re-spends its planning. The reload keeps the queue (#2396):
it drops only the items of the runs it ends, and every waiting issue,
platform-triggered runs and issues it had dequeued but not begun to start
included, is still queued when the window comes back.
Stop All, not a reload, is what clears the queue.

The gap this closes was never a missing verb — it was that nothing said **when
the last slot had landed**. `Autonomous Mode: Stopped` reads exactly like "safe
to reload" while two pipelines are still mid-`feature-dev`.

**The recipe:**

1. Stop admitting new work:
   - autonomous: `nightgauge autonomous stop` (or the Stop button), and
   - the manual queue: **Nightgauge: Stop After Current Issue**.
2. Wait for zero. Ask as often as you like — the answer covers both modes:

   ```bash
   nightgauge autonomous status
   # Autonomous Mode: Stopped — 2 pipeline(s) still running (#313 flutter, #1429 platform); reload is not safe yet
   # …later…
   # Autonomous Mode: Stopped — 0 running; safe to reload
   ```

   A repository halt appends to the status word, as in
   `Autonomous Mode: Running (1 repository halted) — …`, and status lists
   each halt and each issue awaiting architecture approval below it (#2748).

   The status bar says the same thing (`Autonomous: Stopped — 2 running` →
   `Autonomous: Stopped — safe to reload`), and updates itself as the slots
   land, so the drain can be watched without re-running anything.

3. Install if you are rebuilding (`dev-install.sh`, which asks first — see
   below), then reload the window yourself. Installing does not reload it.
4. Start again: `nightgauge autonomous run`, or the Start button.

**Where the count comes from.** `pipeline.runningSummary` reads the IPC **run
registry**, not the scheduler's `running` list. That distinction is the whole
point of step 2: the scheduler knows only about the runs it dispatched, while a
manually picked-up issue, a queue batch or a drag-to-Ready is invisible there —
and a reload kills all of them identically. `autonomous status --json` carries
the same data as `running_pipelines`, with `reload_safe`, and with a live daemon
these keys sit beside the scheduler's `running` list. `running_pipelines_known`
is false when no daemon or no summary answered, so a script never reads an empty
list as "nothing is running", and `reload_safe` is then false too.

A run that has not reported progress inside the liveness window is **reported
as stale, not dropped**. Hiding it would turn "possibly finished" into
"definitely safe to reload" over work that may still be running; showing it
costs one glance.

**`dev-install.sh` asks.** It runs `check-running-pipelines.sh` before
building; if anything is in flight it names the runs, prints the two stop
commands, and asks for confirmation. `--force` skips the question, a
non-interactive shell proceeds with a warning (CI has no window and no daemon),
and an unknown answer is never treated as an alarm. It does not refuse: killing
the in-flight runs is sometimes the right call — notably when the fix being
installed is what those runs keep failing on.

**Two different exits, two different answers:**

| Exit                              | Behavior                                                                                                                                                                                                    |
| --------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `autonomous.stop` (a **pause**)   | Neither cancels nor joins. The instance stays alive for `start`/`resume`, and cancelling here would abort an in-flight `MoveStatus` for no reason. The tail keeps running — and is **reported**, see below. |
| `serve` teardown (SIGTERM/SIGINT) | **Grace-then-cancel, then a bounded join.** Waits up to `BackgroundDrainGrace` (**30s**), cancels what is left, and joins it for at most `backgroundCancelJoinCeiling` (**5s**, capped by the grace).       |

The drain runs in the IPC server's teardown, which is also why the stdio loop
now ends on the run **context**: `serve`'s signal handler cancels that context
and nothing else, so a loop that only ended at stdin EOF never reached teardown
at all.

30 seconds is the trade between two unequal failure modes. An abandoned
`MoveStatus` leaves an issue "In progress", which the next start's orphan
recovery reverts to Ready; an unbounded wait would hang shutdown on the
80-minute ceiling, with no backstop at all. It is a fixed constant, not a
config knob.

**Both halves are bounded, and the second one is not decoration.** A cancel is
a request, not a guarantee: a tracked body that never reads its context never
returns, however long the join waits. Exactly one such body exists — the
status-change emit spawn, whose listener in `serve` blocks on a write to
stdout — and it is created _at_ teardown, because cancelling the run context
makes the scheduler `complete("cancelled")`, which fires a status change. A
`Shutdown` that cancelled and then joined without a bound would hang on that
body forever, which is the unbounded exit this mechanism exists to remove,
merely relocated past the cancel. So the join after the cancel gets its own
ceiling, and returning while a goroutine is still parked is a named outcome
rather than a bug: the process is leaving, and the parked body holds nothing
but a pipe.

Every outcome is logged:
`draining N background op(s) (M board recovery), up to 30s`, then one of
`drained`, `cancelled N still in flight after 30s — M of them mid board write`,
or `abandoned N op(s) still parked … after the cancel`.

### Seeing the tail

`AutonomousState.boardRecoveryInFlight` (returned by `autonomous.status`,
`autonomous.stop` and every other `autonomous.*` status response) counts the
detached **board** ops still running. It is live, never persisted to
`state.json`, and the VSCode status report prints it as
`Board recovery in flight: N op(s)` — because a status reading `STOPPED` while
board mutations are still landing is true and misleading at the same time.

It counts the `goTrackedBoardOp` population — revert-to-Ready, move-to-Done,
promote-unblocked, sideline-halt — and **not** every tracked goroutine. The
tracked population also holds the refinement loop, a queued pipeline run and
the status-change emit; with the default `refinement_enabled: true` the refinement
loop is tracked for the whole life of a run, so a count taken off the total
would report a pending board mutation the entire time autonomous is up, and
the line above would say so in words. The total still exists — it is what the
shutdown drain has to join, and what its log lines report — but no operator
surface reads it.

## Safety Rails Reference

### Budget Ceiling

- **Config**: `safety_rails.budget_ceiling` (default: 500,000)
- **Trigger**: `tokens_used + estimate > ceiling`
- **Effect**: Scheduler transitions to `budget_exhausted` status
- **Disable**: Set to `0` for unlimited
- **Note**: Budget counter is NOT reset by `Reset()` — it is a hard limit

### Circuit Breaker

- **Config**: `safety_rails.circuit_breaker_max` (default: 3)
- **Trigger**: N consecutive pipeline failures (success resets counter)
- **Effect**: Scheduler transitions to `safety_tripped` status
- **Disable**: Set to `0`
- **Recovery**: A single successful completion resets the consecutive failure
  counter

### Rate Limit

- **Config**: `safety_rails.rate_limit_per_hour` (default: 20)
- **Trigger**: Pipeline starts in the current sliding hour window exceed limit
- **Effect**: New enqueues blocked until window resets (1 hour from first start)
- **Disable**: Set to `0`

### Epic Checkpoint

- **Config**: `safety_rails.epic_checkpoint` (default: `true`; an omitted key
  preserves the default — see
  [CONFIGURATION.md](CONFIGURATION.md) § safety_rails)
- **Effect**: latches a machine-raised halt that stops dispatch across **every**
  repo, survives a restart, and raises a `blocking_fleet` Action Center card.
  Start refuses to resume it; resolve the card or Resume explicitly (#991)
- **Trigger**: All sub-issues of an epic complete
- **Effect**: Scheduler pauses (`pausedForCheckpoint`) until human resumes. The
  halt reason and the card name the epic in its own repository
  (`lastEpicRepo`, `lastEpicNumber`), for example
  `epic example-org/platform#20 complete` (#2377)
- **Resume**: Call `ResumeCheckpoint()` or restart the scheduler
- **Disable**: Set to `false`

### Health Gate

- **Config**: `safety_rails.health_gate_min` (default: 30)
- **Trigger**: Latest health score drops below threshold
- **Effect**: New enqueues blocked until score improves
- **Disable**: Set to `0`
- **Note**: If no health score has been recorded yet (score = 0), the gate does
  NOT block

### Per-Issue Lifetime Failure Cap (#3020, #127)

- **Config**: `MaxLifetimeFailuresPerIssue` (default: 2, not currently
  config-exposed)
- **Trigger**: A single issue's failure count in `LifetimeIssueFailures`
  (persisted across sessions, NOT reset by `Resume()`) reaches the cap
- **Effect**: The offending issue is added to `QuarantinedIssues` and skipped
  by the dispatch loop every cycle — every other issue and repo in the
  workspace keeps dispatching normally. Prior to #127, hitting this cap
  flipped the entire scheduler to `safety_tripped`, pausing dispatch for
  every repo in the workspace over one chronically-broken issue.
- **Visibility**: `nightgauge autonomous status` lists every issue that
  carries a counter as `n/2`, marks the ones at the cap `QUARANTINED`, and
  prints the command that lifts it. The cap is enforced at dispatch and
  logged once, at the moment the quarantine is applied, so before #1487 an
  operator asking hours later why an issue was not moving had nowhere to
  look — the fleet simply read as idle. The under-cap counters are shown too:
  `1/2` the cycle before a quarantine is the reading that lets an operator
  act while acting is still cheap.
- **Recovery**: `nightgauge autonomous clear-failures <owner/repo#N>`, or
  `--all` for every issue. With a co-located daemon it goes through the
  `autonomous.clearIssueFailures` IPC method so the **live** scheduler forgets
  the counter and its next scan dispatches; without one it rewrites
  `state.json` through the same `ClearIssueFailures` primitive, so "the
  failures are cleared" has one definition either way. It clears the counter,
  the quarantine entry, the session backoff and any operator-held failure
  together, and reports whether the separate fleet-wide circuit breaker is
  still tripped — that one is lifted by `nightgauge autonomous resume`, not by
  this verb (#150). Alternatively,
  `reconcileStateAgainstGraph` prunes a `LifetimeIssueFailures`/
  `QuarantinedIssues` entry automatically once the issue no longer exists on
  the live project board (closed, deleted, or transferred to another repo) —
  otherwise a transferred issue's key would be permanently unclearable since
  no key format tells you where it went.
- **Note**: Only failures classified as the issue's own fault increment the
  counter — transient/environmental terminal kinds (stall-kill, rate-limit
  quota exhaustion, API overload, stream-idle-timeout) are exempt so a
  provider outage never trips quarantine. `operator_stop` is exempt for the
  same reason from the other direction: a kill the **scheduler itself** issued
  is never the issue's fault. Two stages in flight when an operator pressed
  Stop exited 143 with no classifiable error text, were recorded as bare
  pipeline failures, took their issues to 1/2, and together with one unrelated
  failure tripped the cascading-failures breaker — halting the fleet the
  operator had only asked to pause. The kind is derived structurally, from
  `execution.Manager`'s own `Cancelled` flag and the scheduler's
  `stopRequested`, never from what the dying process happened to print.
- **Product faults are not the issue's fault either (#1487)**: when the
  cascading-failure breaker trips and **every** failure inside its window
  carries one terminal kind, that window is a single defect in the pipeline
  observed N times, not N broken issues. No issue is charged for it — the
  failure that tripped the breaker skips its increment, and the increments the
  earlier in-window failures already made are refunded (a key that drops back
  under the cap loses its quarantine record with it). The verdict is appended
  to the cascade trip reason, so it reaches `PauseReason` on `state.json`, the
  safety-rails `TripReason`, the log line, the Discord status change and the
  Action Center card rather than being a silent counter adjustment.

  The rule is deliberately narrow. It keys on the shared kind alone — no
  terminal kind is special-cased as "product-caused", because that list is a
  second taxonomy to keep in lockstep with the first and the wrong entry on it
  switches the cap off for a genuinely broken issue. A window holding one
  unclassified (empty) kind, or two different kinds, is not a shared cause and
  charges normally. The per-issue backoff still applies to a product fault:
  "the pipeline is broken" is a reason not to spend the issue's last life on
  it, not a reason to re-dispatch straight back into the same defect.

  The incident: three issues, in three different repositories, each reached
  2/2 on a stage-gate defect that had already been fixed and shipped. The fix
  could not reach them, and nothing short of hand-editing `state.json` could
  release them.

### Eligibility Gate (#270, #2130)

The pipeline works an issue only when a user with **write access or higher**
to its repository vouches for it. This is the model GitHub's Copilot coding
agent and `anthropics/claude-code-action` use.

- **Vouching**: the issue is eligible when either
  - its author has `admin`, `maintain` or `write` access, or
  - in a repository whose owner the pipeline serves as a GitHub App
    installation (`github_auth.app` with an installation for the owner), the
    most recent `labeled` event for `pipeline:approved` was made by a human
    with such access, the label is still on the issue, and nothing edited the
    body or the title at or after that event.
    `triage`, `read`, `none` and not-a-collaborator cannot vouch. Triage can
    apply labels but not push, so a triager's `pipeline:approved` does not count.
- **Why label approval needs an App**: the boundary is who applied the
  label. In App mode the stages act as the App, a bot, and no bot's label
  ever counts, so a label a stage applied, by any path (`nightgauge`, `gh`,
  raw GraphQL or REST), can never approve anything. On a personal token the
  stages act as the maintainer's own login, a label they applied cannot be
  told apart from the maintainer's, and label approval is unavailable: only
  writer authorship vouches. The scheduler logs which owners have label
  approval, and `nightgauge autonomous eligibility` says so for its repo.
- **Edits void approval**: any edit to the body or the title at or after the
  approval voids it, whoever made it, the pipeline's own App included: its
  stages are model sessions, and a model's rewrite is not what the
  maintainer approved. Re-applying the label approves the new text. (The
  pipeline has no deterministic, non-model body writer whose output could
  be recorded as approved.)
- **Bots**: a bot is trusted by authorship only when
  `autonomous.trusted_bots` names it (default: only the pipeline's own App,
  `nightgauge-pipeline[bot]`). `github-actions[bot]` is opt-in: any workflow
  can act as it, including one that files issues from a model's reading of
  untrusted text. Its comments are dropped unless it is listed. A bot is
  never asked for its permission and can never approve. A user account that
  shares a bot's name is not the bot.
- **A stage's identity never approves**: a label applied by any login a
  stage on this machine can authenticate as is refused: every account in the
  `gh` keyring (not only the active one), the account behind a personal
  token in `GH_TOKEN` / `GITHUB_TOKEN`, and `github_user` /
  `github_auth.users`. If that list cannot be read, no label approves. So a
  maintainer whose own login is on the machine that runs the stages cannot
  approve by label there; their own issues vouch by authorship, and another
  writer, working elsewhere, can approve an outsider's issue.
- **Source of truth**: the repository role from
  `GET /repos/{owner}/{repo}/collaborators/{login}/permission` (`role_name`;
  a custom role falls back to the base `permission`). `author_association` is
  not read: it calls a read-only outside collaborator `COLLABORATOR` and every
  org member `MEMBER`, whatever their repository role.
- **One decision, every entry point**: `internal/trust.Gate.Decide` runs at
  refinement candidate selection, the pre-dispatch refinement hook,
  Backlog→Ready promotion (`isTriagedAndUnblocked`), autonomous dispatch
  (`enqueueItem`, before the local or cloud dispatcher or the extension's
  `autonomous.dispatch` callback), the dispatch scan (`PickNext`), the queue
  (`RunQueue`, and `DequeueIndependentFor`, where every queued item claims a
  slot whichever route queued it: IPC or cloud `queue.add`, Action Center
  retries, epic sub-issues, `nightgauge queue add`), each wave sub-issue, IPC
  `pipeline.runItem`, `nightgauge run <issue>`, and before every stage of a
  run, on a fresh cache. A queued item the gate refuses is held with the
  pause reason `not_vouched_for` and released by the next dequeue once
  someone vouches for it.
- **Effect**: autonomous mode skips the issue and raises an Action Center
  card telling a maintainer to apply `pipeline:approved` to approve it. A
  manual dispatch fails with a message naming the author, their permission
  level and how to approve the issue.
- **Read-time re-check**: approval is checked again, after the issue is read
  and with nothing cached, when a stage reads its own issue
  (`nightgauge forge issue view` with `NIGHTGAUGE_ISSUE_NUMBER` set, or with
  `--vouched` or `--comments`). Together with the per-stage check, an edit
  that voids an approval while a run is in flight stops the run and is never
  read by a stage.
- **Defense in depth, not the boundary**: the shared GitHub label write
  (`IssueService.AddLabels`), `nightgauge forge label add` and the stage
  hook (which blocks `gh`, `glab`, `nightgauge`, `curl` or `wget` commands
  naming the label in every pipeline stage) all refuse to apply
  `pipeline:approved`. They can be evaded; the gate's rule above cannot.
- **Not covered**: an approval covers the issue's own text, not content it
  links to; a stage that follows a link reads whatever is there now. Stage
  models also hold `gh`, so the comment filter binds the pipeline's own
  reads, not every command a model could run. In App mode a stage that
  discards its App token and reaches a maintainer's own credential stored on
  the same machine could apply the label as that maintainer; keep
  maintainer credentials off machines that run stages unattended.
- **Comments**: `nightgauge forge issue view --json --comments`, the one
  place a stage reads comments, returns only comments by users who could
  vouch (or a trusted bot) and logs how many it removed, never their text.
- **Fail closed**: a permission or issue read that errors (network, 403, 404) leaves the actor untrusted. The gate never retries on its own; reads
  follow the forge client's retry and backoff.
- **API budget (#842)**: permission lookups are cached per (repository,
  login) for one scheduler cycle, so a board scan makes at most one call per
  distinct author. An issue's label history is read only for an issue by a
  non-writer that carries `pipeline:approved` in an App-mode repository.
- **Report**: `nightgauge autonomous eligibility --all-open --json` runs the
  gate over a repository's open issues without dispatching anything.
- **Recommended organisation setup**: base permission **Read**; helpers who
  triage on **Triage**; engineers whose issues the pipeline may work on
  **Write**. Only Write and above can approve, because approving hands an
  issue's text to a model that holds write credentials.

### Backlog → Ready Promotion (#288)

Two independent scans promote fully-triaged Backlog issues to Ready. Both
share the same triage predicate but run at different times and over
different candidate sets:

- **Startup scan** (`promoteUnblockedOnStartup`) runs **unconditionally**
  every time `recoverOrphanedRunning` executes — i.e. every `nightgauge
autonomous run` start and every `serve` daemon start
  (`cmd/nightgauge/main.go`'s startup goroutine). Recovery of orphaned
  "In progress" items from a crashed session is conditional (only runs when
  `state.Running` is non-empty); the promotion scan is not — a clean start
  is the overwhelmingly common case, and pre-#288 it was the case that
  silently skipped promotion entirely. It scans **every** Backlog node in
  the freshly-built graph.
- **Cascade scan** (`promoteUnblockedToReady`) runs after every pipeline
  completion. It considers the union of the completed issue's dependents
  (`revAdj[completedKey]`) **and** every other Backlog node already present
  in the graph it built for the completion event — pre-#288 it only walked
  dependents, so an issue with no `blockedBy` edges (the common case for a
  fully-independent triaged issue) had no entry in `revAdj` and was never
  considered, regardless of how many completions ran.

Both scans gate candidates through the same `isTriagedAndUnblocked`
predicate: `BoardStatus == "Backlog"`, `State == "OPEN"`, a non-empty
`Priority`, a trusted author (see Author Trust Gate above), a `type:*` label
that isn't `type:epic`, and no open `blockedBy` dependency. A blocker missing
from the dependency graph (off the board, or in a repository the graph did not
load) also holds the issue, even if it is closed: promotion cannot resolve its
state, so it fails closed like `evaluateDeps` at dispatch (#306). Move such an
issue to Ready by hand (#2744). Extending the
candidate set to cover independent Backlog nodes costs no extra GitHub
calls in either path — the graph is already built for other reasons.

**Diagnostics**: `AutonomousState.LastPromotionConsidered` /
`LastPromotionEligible` / `LastPromotionPromoted` /
`LastPromotionRejectionReasons` are overwritten by whichever scan ran most
recently (same overwrite-per-cycle semantics as `LastNodeCount` /
`LastCandidateCount` / `LastRejectionReasons`). Both scans also log a
one-line summary, e.g.:

```
autonomous: promoteUnblockedOnStartup: considered=25 eligible=6 promoted=6 top_rejections=[not-backlog:12 no-priority:5 open-blocker:2]
```

`open-blocker` means a blocker in the graph is still open. `unresolved-blocker`
means a blocker is missing from the graph, so its state is unknown: add it to
the board or move the dependent to Ready by hand (#2744).

**`nightgauge autonomous status`** uses `LastPromotionEligible` to
distinguish two conditions that otherwise look identical
(`Remaining == 0 && len(Running) == 0`):

- `LastPromotionEligible == 0` → `Idle: no work` (genuinely nothing to do)
- `LastPromotionEligible > 0` → `Idle: N Backlog issue(s) are gate-eligible
but not yet Ready — this is a fault, not idleness`

The same `LastPromotionEligible` count feeds the existing fleet-idle Action
Center card (`raiseWorkExhaustion`, ADR 015 §F) instead of the pre-#288
`sum(LastRejectionReasons)`, which tallied rejection _reasons_ rather than
an actual promotable count.

### Discipline Gate (#4100)

- **Config**: `autonomous.discipline_gate` — `enabled` (default `true`),
  `min_score` (default `30`), `mode` (`block` | `warn`, default `block`)
- **Trigger**: At `autonomous run` startup, the per-repo **verification-readiness
  score** (`nightgauge discipline-score`: real test suite, runnable test
  command, CI workflows, process docs, issue templates — 0–100) is below
  `min_score`
- **Effect**: `block` refuses the autonomous run (AI amplifies a weak engineering
  culture as readily as a strong one — an under-prepared repo is where the gates
  over-trust themselves); `warn` logs and proceeds
- **Why 30**: conservative — a repo with **either** a real test suite **or** CI
  clears it; only repos with neither are gated. Skipped on `--dry-run`.
- **Distinct from the Health Gate**: this is a _repo-readiness_ signal computed
  from the working tree, not the runtime pipeline health score.

## Troubleshooting

### Autonomous mode not starting

- **"--owner is required"**: Set `owner` in `.nightgauge/config.yaml` or
  pass `--owner`
- **"--project is required"**: Set `project_number` in config.yaml or pass
  `--project`
- **"no repos found"**: Pass `--repos` or ensure sibling directories have
  `.nightgauge/` config
- **"already running"**: Another instance is active. Run `autonomous stop`
  first

### Items not being picked up

- Issue may be blocked by an open dependency — check with `graph build`
- Issue may have `type:epic` label (epics are tracked, not dispatched)
- Issue may already be in the running or completed set — check
  `autonomous status`
- All pipeline slots may be full — wait for a completion or increase
  `--max-concurrent`
- The issue may be **held for a human decision** (#1486) — look for
  `autonomous: skipping <key> — held for a human decision, awaiting <hold>`.
  `architecture-approval` is released by the approval label or the approval
  file; `operator-resume` by `autonomous resume` or clearing the issue's
  failures. See
  [A human decision point is held, not re-admitted](#a-human-decision-point-is-held-not-re-admitted-1486)

### Cross-repo dependencies not detected

- Verify the short name is a repository the workspace knows: a checkout,
  whether a member of `.vscode/nightgauge-workspace.yaml` or a sibling, whose
  own `.nightgauge/config.yaml` names its owner and repo, or a repository in
  the scheduler's repo set. A name the workspace does not hold, or one two of
  its repositories share, does not resolve and holds the issue (the hold
  reason reads `unresolvable`); write `owner/repo#<number>`
- Check body text format: `Blocked by <repo> #<number>`,
  `Depends on <repo> #<number>`, or the same-repo `Depends on: #<number>` /
  `Blocked by #<number>`
- For structured sections, use the exact header `## Cross-Repo Dependencies`
- Check the status marker: `⏸️`, `deferred`, and `not-gating` entries are
  intentionally **not** edges (see
  [Which markers gate dispatch](#which-markers-gate-dispatch))
- Run `graph build --json` to see all detected edges and their sources

### An issue (or a whole epic sub-tree) never dispatches

- Read the `autonomous: blocked …` line and look at `edge=`. `edge=blockedBy`
  is a real GitHub relation; `edge=structured_section`/`body_text`/`depends_on`
  came from the issue body and quotes the exact line responsible
- Body-derived edges are re-created on every graph rebuild, so removing the
  GraphQL `blockedBy` relation will **not** clear one — edit the issue body
- An epic's blockers cascade to all of its sub-issues, so a single stray line
  in an epic body can idle the entire sub-tree

### Safety rail triggered unexpectedly

- Run `autonomous status --json` and inspect the `safety` field
- **Budget**: check `tokensUsed` vs `tokensCeiling`
- **Circuit breaker**: check `consecutiveFailures` — a single success resets it
- **Rate limit**: check `pipelineStartsThisHour` — resets after 1 hour
- **Health gate**: check `lastHealthScore` — run a health check to update
- **Checkpoint**: check `pausedForCheckpoint` — resume manually

### State file corrupted

- Delete `"$(nightgauge layout path checkout autonomous/state.json)"` and restart
- The scheduler initializes fresh state when no file exists
- Previously completed/failed history will be lost

## Architecture

```mermaid
graph TD
    A[Board Scanner] -->|fetch issues| B[Dependency Graph Builder]
    B -->|unified DAG| C[Topological Sort / Critical Path]
    C -->|waves + crit path| D[Prioritizer]
    D -->|sorted candidates| E[Slot Filler]
    E -->|safety check| F{Safety Rails}
    F -->|allowed| G[Pipeline Runner]
    F -->|denied| H[Stop / Pause]
    G -->|complete| I[Completion Handler]
    I -->|update state| J[State Persistence]
    I -->|rescan signal| A
    I -->|record outcome| F

    subgraph "Cross-Repo Graph"
        B1[Repo A: Board Items]
        B2[Repo B: Board Items]
        B3[Repo C: Board Items]
        B1 --> B
        B2 --> B
        B3 --> B
    end

    subgraph "Safety Rails"
        F1[Budget Ceiling]
        F2[Circuit Breaker]
        F3[Rate Limit]
        F4[Health Gate]
        F5[Epic Checkpoint]
    end
```

### Component Summary

| Component            | Source                                       | Responsibility                                          |
| -------------------- | -------------------------------------------- | ------------------------------------------------------- |
| Dependency Graph     | `internal/depgraph/`                         | Build cross-repo DAG, compute waves and critical path   |
| Body Parser          | `internal/depgraph/parser.go`                | Extract cross-repo references from issue bodies         |
| Topo Sort            | `internal/depgraph/topo.go`                  | Kahn's algorithm for waves, DP for critical path        |
| Autonomous Scheduler | `internal/orchestrator/autonomous.go`        | Main loop: scan, prioritize, fill, cascade              |
| Safety Rails         | `internal/orchestrator/safety_rails.go`      | Budget, circuit breaker, rate limit, health, checkpoint |
| Wave Orchestrator    | `internal/orchestrator/wave_orchestrator.go` | Epic-level parallel subagent execution                  |
| CLI Commands         | `cmd/nightgauge/main.go`                     | `autonomous run/status/stop`, `graph build`             |

For deep architectural details, see [ARCHITECTURE.md](ARCHITECTURE.md).
