# Guardrails & Budgets

> Why Nightgauge constrains autonomous agents.

Nightgauge runs LLM-driven pipelines **unattended**. An autonomous agent
with no constraints is one hallucination away from burning budget, corrupting a
branch, or reporting success on work it never did. This doc explains the threat
model, inventories the guardrails and budgets that contain it, and documents a
real incident as a worked example.

> **Single source of truth.** This is the canonical, tool-agnostic record of
> the runaway threat model. It lives in `docs/` (not any one tool's private
> memory) so every agent — Claude, Codex, Copilot, Gemini, Cursor — reads the
> same lessons. Do not record product/process knowledge in a tool-specific
> memory store; put it here.

---

## 1. Threat Model: How an Autonomous Run Goes Wrong

An unconstrained agent loop can fail in ways a human-in-the-loop session never
would, because nobody is watching each step:

| Failure mode              | What it looks like                                                                                                     |
| ------------------------- | ---------------------------------------------------------------------------------------------------------------------- |
| **Hallucinated task**     | The agent acts on a premise it invented — wrong file, wrong issue, wrong goal.                                         |
| **Lost grounding**        | After garbled/delayed tool output or a long context, the agent builds on a false picture instead of re-reading source. |
| **Wasted-motion runaway** | The agent burns turns/tokens on no-op or filler work (retries, polling, "flush" commands) that make no progress.       |
| **Cost/turn runaway**     | A stuck stage spends without bound — the model keeps trying, nobody stops it.                                          |
| **Silent stall**          | The agent idles waiting on something that will never arrive.                                                           |
| **Masked failure**        | The stage exits "success" while the real work (PR, merge, build) never landed.                                         |
| **Cascading failure**     | A systemic break (bad credential, API outage, poisoned base) fails every queued issue the same way.                    |

Newer, more capable models do **not** eliminate these — they can make them
_more_ convincing. A fluent hallucination is harder to catch than a clumsy one.
Capability raises the ceiling on useful work and on plausible-but-wrong work
alike, which is precisely why deterministic guardrails (not "a smarter model")
are the durable defense.

---

## 2. The Guardrails (deterministic, model-independent)

Each guardrail is intentionally **deterministic** — it does not ask an LLM
whether to fire. That is what makes it a backstop against the LLM itself.

| Guardrail                            | Contains                              | Reference                                                                                                                                                                        |
| ------------------------------------ | ------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Per-stage cost caps**              | Cost runaway on a single stage        | [CONFIGURATION → `pipeline.stage_cost_caps`](CONFIGURATION.md#pipelinestage_cost_caps) — hard, deterministic USD ceiling per stage                                               |
| **BudgetEnforcer**                   | Run-level cost runaway                | [CONFIGURATION → `pipeline.stage_cost_caps`](CONFIGURATION.md#pipelinestage_cost_caps) — `pipeline.budget_mode` / `budget_grace_percent`, estimate-vs-actual with a grace buffer |
| **Adaptive forward-progress budget** | Spend-without-progress                | [ADAPTIVE_PIPELINE.md](ADAPTIVE_PIPELINE.md) — semantic forward-progress awareness replaces the dollar-ceiling hard-kill                                                         |
| **Per-stage non-USD budgets**        | Turn/time/token runaway at $0         | [Per-stage non-USD budgets](#per-stage-non-usd-budgets-1652) — `pipeline.stage_budgets`: turns, wall clock and tokens, enforced on the stream; bind $0 local models              |
| **Stage timeouts + stall detection** | Silent stall / stuck stage            | idle-vs-elapsed split (#3160); [STAGE_EXIT_DIAGNOSTIC.md](STAGE_EXIT_DIAGNOSTIC.md) for the forensics                                                                            |
| **Stage gates**                      | Masked failure ("skill said success") | [STAGE_GATES.md](STAGE_GATES.md) — deterministic post-condition checks, independent of LLM claims                                                                                |
| **Cascade circuit breaker**          | Cross-pipeline cascading failure      | [CASCADE_CIRCUIT_BREAKER.md](CASCADE_CIRCUIT_BREAKER.md) — sliding-window auto-pause, operator-cleared                                                                           |
| **Failure taxonomy + auto-triage**   | Misclassified / unrecovered failures  | [FAILURE_TAXONOMY.md](FAILURE_TAXONOMY.md), [AUTO_TRIAGE.md](AUTO_TRIAGE.md)                                                                                                     |
| **Health monitoring**                | Drift / reliability erosion over time | [HEALTH_MONITORING.md](HEALTH_MONITORING.md)                                                                                                                                     |
| **Autonomous safety**                | Unsafe cross-repo / wave execution    | [AUTONOMOUS_ORCHESTRATOR.md](AUTONOMOUS_ORCHESTRATOR.md)                                                                                                                         |

The budgets are the **ceiling**; the gates are the **truth check**; the cascade
breaker is the **blast-radius limiter**. Defense in depth — no single mechanism
is trusted to catch everything.

---

### Per-stage non-USD budgets (#1652)

Every guardrail above that stops a stage is denominated in USD, and a local
model is priced at $0, so none of them binds it. `pipeline.stage_budgets` adds
three ceilings that bind every stage the Go executor runs (Go-direct and
daemon), whether or not a USD cap is set:

```yaml
pipeline:
  stage_budgets:
    default: # every stage inherits these
      max_turns: 300
    feature-dev: # a stage's own entry wins
      max_wall_clock: 90m
      max_tokens: 10000000
```

| Key              | Built-in default              | Counted as                                                           |
| ---------------- | ----------------------------- | -------------------------------------------------------------------- |
| `max_turns`      | 400; 200 on a zero-cost stage | model turns on the stream (below), and passed as the native turn cap |
| `max_wall_clock` | 4h                            | time since spawn; the deadline is min(stage timeout, this)           |
| `max_tokens`     | 25,000,000                    | input + output + cache-write tokens; cache reads do not count        |

- **Inheritance.** For each key, 0 or absent inherits: a stage entry from
  `default`, `default` from the built-in value. A refused or invalid value is
  warned about and falls through the same way, so a stage entry's refused
  `-1` still gets the `default` entry's limit. The defaults sit above what a
  normal hosted stage uses (the largest recorded claude stage took 287 turns;
  4h is the largest stage timeout routing assigns), so they only stop
  runaways.
- **Native turn cap rises from 200 to 400.** Before stage budgets, claude,
  claude-sdk and grok dispatches (and the since-removed lm-studio and ollama
  adapters) passed `--max-turns 200`
  and OpenCode stages ran with 200 steps. A hosted stage now gets the turn
  budget, 400 by default, as that cap; a zero-cost stage keeps 200.
- **Unlimited is explicit.** Only `-1` lifts a ceiling, and every dispatch
  that runs with one lifted logs a `[stage-budget]` warning. A lifted
  `max_turns` stops the stream count and passes no budget to the adapter, so
  the adapter's own default still applies: `--max-turns 200` for the
  claude-CLI adapters and grok, 200 OpenCode steps, none for codex, gemini and
  copilot.
- **Zero-cost rule.** A stage on a zero-cost provider has no USD cap that can
  stop it, so it always runs under non-zero ceilings: a `-1` there is refused,
  with a warning. Zero-cost means a model on a local OpenCode endpoint (one
  the machine-tier `opencode:` block declares as an `lm-studio` or `ollama`
  endpoint, or whose base URL is `localhost`, loopback or private) or a model
  the registry prices at $0. Its turn default stays at the 200 steps OpenCode stages already had.
  A hosted model the registry cannot price is not zero-cost and keeps the
  hosted defaults, but no USD cap binds it either, so its `-1` is refused
  too.
- **Turns.** The ceiling is passed as the adapter's own cap (`--max-turns` for
  claude, grok and the claude-CLI adapters; the agents' `steps` for OpenCode)
  and is also counted on the stream for every adapter that has a turn
  boundary: a main-thread assistant message (claude; each message without an
  id counts on its own), a `step_finish` (OpenCode), a `usage` event (grok),
  every completed codex item that is not the agent's message or reasoning
  (commands, file changes, tool calls), and every gemini `tool_use` event.
  For codex and gemini that counts tool calls, not model requests, so a
  stage that runs several tools per request reaches the limit sooner. The
  stage is stopped when its last allowed turn asks for another. For OpenCode the stream count is the enforcement: its
  `steps` cap is not a hard stop (ADR-022, #1811). Copilot prints no turn
  boundary; its wall clock and stage timeout bound it.
- **Tokens mid-run.** The token count is checked after every usage event:
  claude and OpenCode report usage per turn or step, and grok's per-turn
  snapshots are summed. Codex reports usage only on `turn.completed` and
  gemini only on its final `result`, so their token limit cannot stop them
  mid-run; for them only the turn count and the wall clock do.
- **Wall clock.** It runs from spawn until the stage is reaped, so a child
  that closes its output and keeps running is still stopped.
- **pr-merge's merge-queue wait is not counted (#2770).** Once pr-merge's PR
  reaches the merge queue, the wait is the queue's CI run on the merge-group
  commit, not the stage's work. `nightgauge pr merge --issue N` records it in
  `queue-wait-<N>.json` under the pipeline state directory: an interval opens
  when the PR is enqueued (or first seen queued) and closes when the merge call
  returns. When the wall clock fires, the executor subtracts the recorded wait
  since spawn and re-arms for the rest; the editor's enforcer asks
  `nightgauge pr-stage queue-wait <N> --since-ms <spawn>` for the same number.
  Review-fix time before the enqueue still counts. Each interval carries its
  writer's pid and process start time; an interval left open by a writer that
  died, or whose pid now belongs to another process, adds nothing, and the
  excluded time never exceeds elapsed time. A record that cannot be read
  excludes nothing. The stage timeout is not extended.
- **On a breach** the manager sends SIGTERM to the stage's process group,
  SIGKILL after 10s, checks once the stage is reaped that no member of the
  group is left, and ends the stage's stderr with
  `stage_budget_exceeded:<turns|wall_clock|tokens> observed=… limit=…`. The
  same values are on `RunResult.StageBudgetExceeded`. The run is classified
  `budget_exceeded` and is not retried: a stronger model under the same budget
  would spend it again.
- **Stages the editor launches (#1668).** A stage the VS Code extension runs
  in its own runner (`skillRunner`) asks the Go binary for its budget over
  `pipeline.resolveStageBudgets`, which calls the same resolver, so the
  defaults and the zero-cost rule are never re-implemented in the extension.
  The budget is fetched before the stage's process is spawned (a 5s timeout),
  so the turn budget is passed as the native cap (`--max-turns` for claude
  and grok, OpenCode's `steps` via `NIGHTGAUGE_STAGE_MAX_TURNS`). When it
  cannot be fetched, a stage on a local model is refused before spawn; any
  other stage runs under its USD caps with one warning. On the stream it
  counts the same turns as the executor (a main-thread claude assistant
  message; an OpenCode `step_finish`, a codex completed non-message item, a
  gemini `tool_use` and a grok `usage`, which the SDK stage CLI forwards as
  activity lines; copilot has none, see ADAPTER_MATRIX), checks tokens after
  every usage event, and runs the wall clock from spawn. On a breach it sends
  SIGTERM to the stage's whole process tree, SIGKILL after 10s, verifies no
  member survives, and fails the stage with
  `stage_budget_exceeded:<dimension> observed=… ceiling=…`, which classifies
  as `budget_exceeded`.

### Pre-flight cost estimate (#1213)

The `BudgetEnforcer` row above compares an actual against an _estimate_. This is
where that estimate comes from, and what it is and is not.

**There is exactly one estimator**: `AutoModelSelector.estimatePipelineCost()`
in the SDK, used by the pre-flight gate, the dashboard cost widget and the
health widget. Go's `EstimateCost` and the `intelligence.cost` IPC method were
deleted in #1213 — Go's per-stage baselines were ~700x below the measured ones
(`feature-dev` at 8k input tokens against a measured 5.65M), it had no cache
model, no effort ladder and no calibration, and its only TypeScript wrapper had
zero call sites. Two estimators disagreeing is worse than one being wrong in a
known direction.

**Scheduler-driven runs (#3496)** do not run that estimator: they mirror one
statistic of it, the `historical-p75` whole-run cohort
(`internal/orchestrator/preflight_estimate.go`), and send it on the run's first
`stage_started`. The scheduler has no planned routing before the run, so it
sends the size cohort's figure only when no routing could narrow it to a
same-routing cohort (5 runs sharing one routing). With too little history, or
when narrowing is possible, it sends no estimate rather than a different one.
`internal/orchestrator/testdata/whole_run_calibration.json` is asserted by both
implementations so they cannot drift. The scheduler computes that figure once
at dispatch, whether or not telemetry is on, keeps it on the run's runtime
state, and writes it to the run's history record as `budget_estimate`
(`source: historical-p75`, with provider and ceiling), so
`nightgauge cost accuracy` pairs scheduler runs too (#4144). A run with no
estimate records no block.

**Inputs**, all pinned once at pipeline start into `EstimatorInputSnapshot`
(#198) so a mid-run config change cannot move the number:

| Input                        | Source                                         | Why it is pinned                                                                                   |
| ---------------------------- | ---------------------------------------------- | -------------------------------------------------------------------------------------------------- |
| size / labels / title        | the issue at pickup                            | size labels applied mid-run shift complexity → tier → baselines                                    |
| provider                     | `providerForAdapter(resolveStageAdapter(...))` | pricing a grok run at Claude rates biases the estimate by the ratio between two rate cards         |
| per-stage effort             | the resolved mode envelope and stage pins      | effort re-derived from the size label makes two differently-dispatched runs cost the same on paper |
| `(stage, model)` calibration | `stage-model-calibration.json` as of run start | any run finishing in between rewrites a bucket                                                     |
| history p75                  | `ExecutionHistoryReader.getCompletedRunCosts`  | same                                                                                               |

**Provider pricing is never substituted.** `ratesForProviderTier(provider,
band)` returns `undefined` when a provider serves no model in a band, and the
stage is reported **unpriced** — the TypeScript analogue of Go's
`Stamped=false`. The total then excludes it and is a **floor**, not an estimate,
and the notification renders "unpriced" rather than a number. A local model
(on a local OpenCode endpoint) has no registry entries by design: "free" and "unknown" are
different answers and only one of them is safe to add into a total. `copilot`,
which _is_ in the registry at $0, prices as a real 0.

**`budget_estimate_source`** records which input produced the published number,
so a reader can tell a calibrated estimate from an uncalibrated one:

| Source           | Condition                                                           | Threshold                      |
| ---------------- | ------------------------------------------------------------------- | ------------------------------ |
| `unpriced`       | any non-skipped stage has no registry rate                          | —                              |
| `historical-p75` | completed whole runs of the same size exist (above or below static) | **3** same-size completed runs |
| `stage-model`    | no whole-run cohort, and a `(stage, model)` cell qualified          | **5** samples in the cell      |
| `historical-p75` | per-issue fallback cohort, and its p75 exceeds the static figure    | **3** comparable issues        |
| `static`         | nothing else qualified                                              | —                              |

The whole-run cohort (#3364) is the p75 of the **30** most recent completed
runs of the issue's size, narrowed to runs on the same model routing once **5**
such runs exist; the summary names it `Historical p75 (S)` or
`Historical p75 (S, same routing)`. It comes before `stage-model` because that
source is a sum of per-stage p75s, and p75s do not add: each stage's tail is a
different run, so the sum came out about 4x the actual and the same for every
size. A whole-run cohort is published below the static figure too, since runs
of the same size are comparable by construction. The per-issue fallback
(`getCostByIssue`, which sums every attempt on an issue) keeps its "only above
static" rule.

The published `estimatedCost` and the ceiling ratio are now the **same number**.
Before #1213 they were not: the ratio used the p75 while the published estimate
used the static table, so the gate warned on one figure and the notification
rendered another — and the published number never improved with history, which
is how a median 3.9x under-estimate (#112) survived unnoticed.
`staticEstimatedCost` is always retained beside it for comparison.

**Back-testing it**: `npx tsx scripts/backtest-cost-estimate.ts [--since
<ISO date>] [--history <dir>] [--json]` replays each completed run in the
clone's pipeline history against its prior runs only, and exits 1 unless at
least 60% of estimates land within 2x of the actual with a median
estimate/actual in 0.8–1.5.

**Measuring it**: `nightgauge cost accuracy [--days N] [--json]` reports median
and p90 of actual/estimate over the run corpus, grouped by size, by provider and
by source. It reads `budget_estimate` on the durable run record — the estimate
used to live only in the pipeline state's `pipeline_meta`, which is discarded
when the run ends, so "is it getting better?" was a question nothing on disk
could answer. Ratios above 1.0 are under-estimates; the `on estimate` verdict
uses the same 0.8–1.25 band the completion notification already renders.

---

## 3. Worked Example: the #3863 session (2026-05-31)

A human-attended session on issue #3863 (the deterministic-Node-resolution fix)
exhibited several of the §1 failure modes in sequence. It is recorded here
because it is a clean, real demonstration of _why the guardrails exist_ — and of
what an **unattended** run would have needed to survive it.

**What happened**

1. **Hallucinated task.** A window of delayed/garbled tool output led the agent
   to invent an unrelated task (forge-abstraction docs) and begin editing `main`
   before catching the error. It reset cleanly — no repo trace — but the
   wrong-premise action was real.
2. **Wasted-motion runaway.** To "flush" the delayed output, the agent fired
   dozens of `echo ping` no-op commands. Pure token/turn burn, zero progress.
3. **Sequencing miss.** The actual `gh pr merge` was caught in an
   interrupted/rejected batch, so a PR with **all CI checks green** sat unmerged
   until the human asked why.
4. **Recurrence during the writeup.** While authoring _this very doc_, garbled
   output struck again — piped `grep` returned `0` for config keys that
   demonstrably existed, and editor views duplicated lines. The fix was to stop
   trusting the piped/streamed output and re-read the source file directly. The
   lesson is self-demonstrating.

**What contained it here:** a human. The human spotted the hallucination, the
filler-command burn, and the un-merged green PR.

**What an unattended run would have relied on instead** — and the gaps this
exposes:

| §1 failure mode (observed)               | Deterministic guardrail that should catch it                                                               | Gap to close                                                                     |
| ---------------------------------------- | ---------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------- |
| Hallucinated task → edits on `main`      | Branch-discipline / never-push-main hooks; scope-drift gate ([STAGE_GATES.md](STAGE_GATES.md))             | **Closed (#4099)**: pre-feature-dev grounding gate (`nightgauge ground`)         |
| Wasted-motion runaway (filler commands)  | Run-level BudgetEnforcer + adaptive forward-progress budget ([ADAPTIVE_PIPELINE.md](ADAPTIVE_PIPELINE.md)) | A budget caps total spend; a _no-progress_ detector is the sharper tool          |
| Sequencing miss (green PR left unmerged) | pr-merge stage gate + reconcile ([PR_MERGE_STAGE.md](PR_MERGE_STAGE.md))                                   | The terminal step needs an explicit "work landed?" confirmation, not best-effort |

**Lessons (apply to every agent, not just this one):**

- **Re-ground before acting on a shaky premise.** If tool output looks garbled,
  delayed, or surprising, STOP and re-read the source of truth (the issue, `git
status`, the file itself) before building on it. A hallucinated premise
  compounds.
- **Never advance with no-op/filler work.** "Flushing" output, speculative
  polling, and retry-for-its-own-sake are runaway in miniature. Issue the next
  _real_ command and read its result.
- **A green PR is not a merged PR.** Terminal actions (merge, close, deploy)
  must be confirmed, not assumed from an earlier success signal.

---

## 4. Design Principle

> Capability is not a safety mechanism. Budgets, gates, timeouts, and the
> cascade breaker are — because they are deterministic and fire regardless of
> what the model believes. As models get more capable, the guardrails get
> _more_ important, not less: more capable models produce more convincing wrong
> answers, and only a model-independent backstop reliably stops them.

When adding a new autonomous capability, ask: _what is its budget, what is its
post-condition gate, and what stops it if it runs away?_ If any answer is "the
model will know better," that is the gap.

---

## Related Documentation

- [CONFIGURATION → `pipeline.stage_cost_caps`](CONFIGURATION.md#pipelinestage_cost_caps) — cost caps + BudgetEnforcer
- [ADAPTIVE_PIPELINE.md](ADAPTIVE_PIPELINE.md) — forward-progress budgets
- [STAGE_GATES.md](STAGE_GATES.md) — post-condition verification
- [CASCADE_CIRCUIT_BREAKER.md](CASCADE_CIRCUIT_BREAKER.md) — cascading-failure safety
- [FAILURE_TAXONOMY.md](FAILURE_TAXONOMY.md) — weighted failure outcomes
- [AUTO_TRIAGE.md](AUTO_TRIAGE.md) — self-heal / recovery registry
- [STAGE_EXIT_DIAGNOSTIC.md](STAGE_EXIT_DIAGNOSTIC.md) — post-mortem forensics
- [HEALTH_MONITORING.md](HEALTH_MONITORING.md) — reliability over time
- [AUTONOMOUS_ORCHESTRATOR.md](AUTONOMOUS_ORCHESTRATOR.md) — cross-repo safety
- [PR_MERGE_STAGE.md](PR_MERGE_STAGE.md) — terminal-stage two-path execution

---

## Author

nightgauge
