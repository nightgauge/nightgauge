# Pipeline Execution Modes

This document describes the two execution modes for the Nightgauge
pipeline: **Manual Mode** (CLI) and **Automated Mode** (VSCode Extension).

## Scope

This document covers **where** you run the pipeline — CLI vs VSCode Extension.
It explains the differences between manual stage invocation and automated
orchestration, including context file inspection and stage resumption.

For **how** the VSCode extension handles process lifecycles, stdin/stdout
management, and interactive vs headless execution within the extension, see
[INTERACTIVE_MODE.md](./INTERACTIVE_MODE.md).

## Overview

The Nightgauge pipeline can be executed in two ways, depending on your
environment and preferences:

| Mode      | Environment      | Control Level | Best For                          |
| --------- | ---------------- | ------------- | --------------------------------- |
| Manual    | Any Claude Code  | Full control  | Learning, debugging, custom flows |
| Automated | VSCode Extension | Guided        | Production workflows, consistency |

Both modes use the same underlying skills and produce identical context files,
ensuring consistent behavior regardless of execution method.

---

## Manual Mode (CLI)

Run each pipeline stage individually via Claude Code CLI. This mode provides
full control over each stage with explicit approval gates.

### Execution Flow

```bash
# 1. Claim issue and create branch
/nightgauge:issue-pickup 42

# 2. Plan the implementation (approval gate: review PLAN.md)
/nightgauge:feature-planning

# 3. Implement the feature (no commit/push — code stays on disk)
/nightgauge:feature-dev

# 4. Validate, then commit+push only validated code
/nightgauge:feature-validate

# 5. Create pull request
/nightgauge:pr-create

# 6. Wait for reviews and merge
/nightgauge:pr-merge
```

### Manual Mode Benefits

- **Full control**: Run stages in any order, skip optional stages
- **Debugging**: Inspect context files between stages
- **Learning**: Understand how each stage works
- **Portability**: Works anywhere Claude Code runs (terminal, IDE, remote)

### Context File Inspection

Between stages, you can inspect the handoff files. They live in the clone's
pipeline state directory (`nightgauge layout path pipeline`), inside the git
directory, so ask the binary for the path:

```bash
# View issue context
jq . "$(nightgauge layout path pipeline issue-42.json)"

# View planning decisions
jq '.decisions' "$(nightgauge layout path pipeline planning-42.json)"

# View implementation summary (commit_sha is null — commit happens in validate)
jq '.files_changed' "$(nightgauge layout path pipeline dev-42.json)"

# View validation results and commit SHA
jq '.commit_sha' "$(nightgauge layout path pipeline validate-42.json)"
```

### Stage Resumption

If a stage fails or you need to restart:

```bash
# Re-run a specific stage (reads previous context, overwrites its output)
/nightgauge:feature-dev

# Or start from a specific point with explicit context
/nightgauge:pr-create  # Reads dev-42.json or validate-42.json
```

---

## Automated Mode (VSCode Extension)

Use the Nightgauge VSCode extension for end-to-end orchestration with
progress visualization, token tracking, and crash recovery.

### Prerequisites

1. Install the Nightgauge VSCode Extension
2. Ensure Claude CLI is installed and authenticated
3. Open a repository with `.nightgauge/config.yaml` configuration

### Execution Flow

1. Open Command Palette: `Cmd+Shift+P` (Mac) or `Ctrl+Shift+P` (Windows/Linux)
2. Run: `Nightgauge: Run Pipeline`
3. Enter issue number when prompted
4. Pipeline executes with approval gates at key stages

### Automated Mode Features

| Feature              | Description                                                   |
| -------------------- | ------------------------------------------------------------- |
| **Progress Sidebar** | Visual stage status with running/complete/failed indicators   |
| **Workflow Tree**    | Live `run → phase → agent → judge` node tree off the EventBus |
| **Token Dashboard**  | Real-time token usage, cost tracking, efficiency metrics      |
| **Crash Recovery**   | Resume interrupted pipelines (1-hour timeout)                 |
| **Session History**  | Track runs across sessions, compare efficiency over time      |
| **Approval Gates**   | Pause for user approval at planning and PR creation stages    |

### Live Workflow Tree (Issue #3919)

The **Workflow** sidebar view renders the canonical `schemaVersion-4`
`WorkflowEvent` node tree — `WorkflowRun → WorkflowPhase → SubAgentNode →
JudgeVerdict` — DIRECTLY off the SDK EventBus (the in-process
`WorkflowEventSink`), re-served over SSE by the platform. There is no local event
mirror: `EventStreamService` validates every emission with one
`parseWorkflowEvent` Zod call and forwards the node verbatim — `nodeId` /
`parentId` / `seq` / `ts` intact. `WorkflowTreeProvider` folds the append-only
stream by `(nodeId, last-write-wins seq)` into the live hierarchy.

Each row surfaces:

- **Status dots** per node (pending / running / succeeded / failed / skipped).
- **Per-agent token + cost** in the description, plus full usage in the tooltip.
- **Judge badges** — green pass / red fail / yellow uncertain — with the
  rationale in the tooltip.
- **Fan-out counter** on the run row (e.g. `7/7 agents, 2 rejected`).
- **Lanes-busy gauge** (e.g. `N of 16 lanes busy`).

**Honesty rules.** The gauge ceiling is the real per-backend lower bound — 16
lanes for the Claude `native-workflow` offload, 6 lanes for the portable
`sdk-fanout` floor. On `sdk-fanout` runs costs are labelled estimates and judges
are labelled "gate verification" (deterministic post-condition checks, not
adversarial judgements); `native-workflow` runs are labelled research-preview.
This reverses the flat `pipeline.*` event mirror from #3714.

### VSCode Commands

| Command                           | Description                         |
| --------------------------------- | ----------------------------------- |
| `Nightgauge: Run Pipeline`        | Start full pipeline for an issue    |
| `Nightgauge: Run Stage`           | Run a specific stage only           |
| `Nightgauge: View Dashboard`      | Open token/cost analytics dashboard |
| `Nightgauge: View Pipeline State` | Show current state.json             |
| `Nightgauge: Cancel Pipeline`     | Stop running pipeline               |

### HeadlessOrchestrator

The automated mode uses `HeadlessOrchestrator` which:

1. Spawns Claude CLI in headless mode (`--output-format stream-json`)
2. Parses token usage from stdout
3. Updates `PipelineStateService` with progress
4. Emits events for UI components to subscribe to

---

## Execution Architecture

```text
┌─────────────────────────────────────────────────────────────────────────────┐
│                         EXECUTION MODE COMPARISON                            │
├─────────────────────────────────────────────────────────────────────────────┤
│                                                                              │
│  MANUAL MODE                           AUTOMATED MODE                        │
│  ───────────                           ──────────────                        │
│                                                                              │
│  User → Claude Code CLI                User → VSCode UI                      │
│           │                                     │                            │
│           │ runs                                │ triggers                   │
│           ▼                                     ▼                            │
│  ┌─────────────────┐                  ┌─────────────────────┐               │
│  │ Pipeline Skill  │                  │ HeadlessOrchestrator │               │
│  │ (SKILL.md)      │                  │                     │               │
│  └────────┬────────┘                  └──────────┬──────────┘               │
│           │                                      │                           │
│           │ writes                               │ spawns                    │
│           ▼                                      ▼                           │
│  ┌─────────────────┐                  ┌─────────────────────┐               │
│  │ Context Files   │◄────────────────►│ Claude CLI          │               │
│  │ (.claude/       │                  │ (--output-format    │               │
│  │  context/*.json)│                  │  stream-json)       │               │
│  └────────┬────────┘                  └──────────┬──────────┘               │
│           │                                      │                           │
│           │                                      │ parses stdout             │
│           │                                      ▼                           │
│           │                           ┌─────────────────────┐               │
│           │                           │ PipelineStateService│               │
│           │                           │ (state.json)│              │
│           │                           └──────────┬──────────┘               │
│           │                                      │                           │
│           │                                      │ emits events              │
│           │                                      ▼                           │
│           │                           ┌─────────────────────┐               │
│           │                           │ UI Components       │               │
│           │                           │ • TreeProvider      │               │
│           │                           │ • Dashboard         │               │
│           │                           │ • OutputWindow      │               │
│           │                           └─────────────────────┘               │
│           │                                                                  │
│           ▼                                      ▼                           │
│  ┌─────────────────────────────────────────────────────────────────────┐   │
│  │                    SAME CONTEXT FILES                                │   │
│  │  (in <git-common-dir>/nightgauge/)                                   │   │
│  │  pipeline/issue-42.json                                              │   │
│  │  pipeline/planning-42.json                                           │   │
│  │  pipeline/dev-42.json      (commit_sha=null)                         │   │
│  │  pipeline/validate-42.json (commit_sha set after validation)         │   │
│  │  plans/42-feature-description.md                                     │   │
│  └─────────────────────────────────────────────────────────────────────┘   │
│                                                                              │
└─────────────────────────────────────────────────────────────────────────────┘
```

---

## Who Resolves the Model (Issue #340)

Model resolution has **exactly one owner per dispatch path**. Two independent
resolvers producing the same decision is the Dual-Path Drift class in
[FAILURE_TAXONOMY.md](FAILURE_TAXONOMY.md), and on the IPC path it was a live
defect: the escalated tier was computed, logged, and recorded in run history,
while the CLI kept spawning on the tier that had just failed.

| Dispatch path                                   | Resolver                                 | What it applies                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| ----------------------------------------------- | ---------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| **Go scheduler → IPC → extension** (autonomous) | `scheduler.resolveDispatchModel` (Go)    | performance-mode pin **and envelope**, `pipeline.stage_models` + `NIGHTGAUGE_PIPELINE_STAGE_MODEL_*`, `model_routing.mode`, built-in stage defaults, the run's routed tier, `ui.core.default_model` + `NIGHTGAUGE_UI_CORE_DEFAULT_MODEL` (Step 3), post-failure escalation, sticky model-unavailable downgrades (#42), `model_routing.minimum_model` (#366), the feature-dev implementation band and the high-risk Opus floor ([CONFIGURATION.md § Routing by cost per closed issue](CONFIGURATION.md#routing-by-cost-per-closed-issue)), pr-create large-diff, feature-validate haiku gate, pr-merge haiku floor (#197), issue-label `model:pin-*` / `model:max-*` (#8) |
| **Go scheduler → ExecutionManager** (auto/CLI)  | `scheduler.resolveDispatchModel` (Go)    | same — this is why both paths agree                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| **HeadlessOrchestrator** (extension-driven)     | `resolveModel` in `utils/skillRunner.ts` | performance-mode pins **and envelope**, `pipeline.stage_models` + env, `model_routing.mode`, built-in stage defaults, `model_routing.minimum_model`, `ui.core.default_model` (Step 3), pr-create large-diff, issue-label `model:pin-*` / `model:max-*` (#8) — plus three the Go resolver has no counterpart for: the adaptive policy override (Step 1.6), A/B experiment assignment (Step 1.7) and `AutoModelSelector` (Step 2). Escalation and sticky downgrades belong to whichever orchestrator drives this path.                                                                                                                                                     |

Both resolvers apply the issue-label rule from one implementation per language
(`routing.ParseModelLabels` and its `skillRunner.ts` mirror), driven by one
shared fixture. The precedence is in
[CONFIGURATION.md § Issue-label model overrides](CONFIGURATION.md#issue-label-model-overrides).

The effort follows the model. On both scheduler paths `resolveWireEffort` resolves
it. The extension passes the wire value on, and for a stage Go starts on Claude
itself `resolveClaudeEffort` adds the extension's own rules: no `--effort` for a
model without effort levels, and at least `high` on Fable (#4569).

On the IPC path the extension **executes** the wire model verbatim: it passes
`RunStageParams.model` to `runStageSkillHeadless` as the authoritative
`modelOverride`, which skips the local chain entirely. A `pipeline.runStage`
event with no model fails the stage with an `[ipc-contract]` error rather than
resolving a second answer.

Everything in the third row that the Go resolver needed in order to be a
complete router lives in
[`internal/orchestrator/dispatch_routing.go`](../internal/orchestrator/dispatch_routing.go),
applied by `stageBaseModel` before escalation and the floors. Its tables are
deliberate duplicates of named TypeScript counterparts
(`getStageModel`, `DEFAULT_STAGE_MODELS`, `DEFAULT_STAGE_EFFORTS`,
`getDefaultModel`), each annotated with its pair — threading TS config over the
wire would put the extension back in the routing business, which is the drift
#340 removed.

The performance mode is the exception: it is not duplicated in that file. Both
Go callers — the router's recommendation at pickup and this per-stage
resolution — read one table, `routing.modeProfiles`
([`internal/intelligence/routing/performance_mode.go`](../internal/intelligence/routing/performance_mode.go)),
which mirrors `MODE_PROFILES`
(`packages/nightgauge/src/utils/modeProfiles.ts`) including the part that
is easy to get wrong: **only `maximum` pins.** Since #19, `efficiency` and
`frontier` carry empty `stages` maps and express themselves as `[floor,
ceiling]` envelopes instead.

**The mode envelope on the Go path**, stated because three of its rules are
decisions rather than translations:

- The **ceiling binds everything the pipeline chose** — the routed tier, the
  built-in stage defaults, `ui.core.default_model`, post-failure escalation, the
  `minimum_model` floor and the `run.retryWithEscalation` forced tier. A
  cost-capping mode that any later mechanism can raise out of caps nothing.
  `resolveModel` applies the same rule to its own `enforceMinimumModel` result.
  The clamp is applied to **what the raising mechanisms produced**, never
  skipped on the provenance of the base they raised. Gating it on "the base was
  explicit" made it a no-op under `model_routing.mode: manual` when the
  built-in table still counted as explicit there.
- An **explicit per-stage model is not clamped** (`pipeline.stage_models`,
  `NIGHTGAUGE_PIPELINE_STAGE_MODEL_*`): that is the
  operator overriding the mode for one stage, and `resolveModel` Step 1 returns
  it unclamped too. The env override is read ahead of the Maximum pin, on both
  resolvers, so it wins in every mode. The exemption covers the operator's own
  value and only it: a floor still binds that value, the ceiling still binds the
  raise, and the result is never **below** what the operator named — forcing a
  tier must not downgrade.
- The **envelope floor is never re-applied after the sticky #42 downgrade**, or
  a Maximum-mode run whose API rejection lowered the tier would be forced
  straight back onto the rejected one.
- The band a pipeline-chosen tier is clamped into is the stage's **routed-tier
  envelope** (`routing.RoutedTierEnvelope` / `getRoutedTierEnvelope`), not the
  raw mode band: a `fable` ceiling is offered only to the heavy reasoning stages
  (`feature-planning`, `feature-dev`), mirroring `AutoModelSelector`'s own
  frontier-reasoning rule. Every other stage — `feature-validate` included,
  which `MODE_PROFILES.frontier` documents as capped at Opus — tops out at Opus,
  **including** when a `minimum_model` floor or a forced tier is what named
  Fable. Both resolvers narrow, for different reasons: Go applies ONE routed
  tier (the feature-dev recommendation from `issue-{N}.json`) to every stage, and
  TypeScript's floor arrives after the per-stage selector has already made its
  own pick.

Stated consequence, so it is not silent: three things have **no** Go
counterpart, and are therefore not consulted on an autonomous run — the
adaptive-policy override (Step 1.6), the A/B experiment assignment (Step 1.7),
and `AutoModelSelector` (Step 2 — Go routes from the issue's complexity score at
pickup instead; its frontier-reasoning escalation is mirrored in `routeLocal`).
Step 3, the global `ui.core.default_model` / `NIGHTGAUGE_UI_CORE_DEFAULT_MODEL`
fallback, is **not** on that list: it is mirrored by `workspaceDefaultModel`
(`dispatch_routing.go`). It had to be, because pre-#340 it was the _effective_
model for every reasoning stage on the IPC path — `services/SkillRunner.ts`
passed no issue metadata, so Step 2 never fired and Step 3 always won.

And the reverse, stated for the same reason: two **post-base** mechanisms exist
only in `resolveDispatchModel`, so the two resolvers deliberately disagree
where they fire — the `feature-validate` haiku gate (#3041: haiku shortcuts
real build/test commands, so the stage escalates to sonnet unless the dev
stage's build verification passed) and the `pr-merge` haiku floor (#197). Both
raise a haiku result to sonnet on the Go path only. Post-failure escalation and
the sticky model-unavailable downgrade (#42) are likewise Go's, and belong to
whichever orchestrator drives the run.

The `pr-create` large-diff escalation is **not** a third one — it is shared, and
it fires under the same condition on both resolvers: **only over a base the
pipeline chose.** In `resolveModel` that is structural (it lives inside the Step
1.5 stage-default branch, which Step 1 returns before ever reaching); in
`resolveDispatchModel` it is an explicit guard on `stageBaseModel`'s `explicit`
flag. Without the guard it also fired over an explicit `pipeline.stage_models`
entry and a `NIGHTGAUGE_PIPELINE_STAGE_MODEL_*` override, so one workspace and
one 900-line diff ran `pr-create` on sonnet autonomously and haiku from the
extension. Since #2512 the built-in haiku default is a pipeline choice in every
routing mode, `manual` included, so the escalation applies over it everywhere. Explicit operator configuration wins; the escalation exists
to stop the pipeline's own cheap default from stalling, not to overrule a
choice.

The mode × knob matrix both resolvers must agree on is asserted twice, once per
resolver: `TestDispatchModelModeKnobMatrix`
(`internal/orchestrator/dispatch_routing_mode_test.go`) and
`resolveModel.modeKnobAgreement.test.ts`.

**Built-in stage defaults (#2512).** Every routing mode a new install gets, the default `automatic` included,
starts each stage from one table, held in Go (`stageDefaultModels`,
`defaultStageEfforts`) and TypeScript (`DEFAULT_STAGE_MODELS`,
`DEFAULT_STAGE_EFFORTS`). The config that `nightgauge init` writes needs no
routing block to get it.

| Stage              | Model   | Effort                                            |
| ------------------ | ------- | ------------------------------------------------- |
| `issue-refine`     | `haiku` | model default (omitted)                           |
| `issue-pickup`     | `haiku` | model default (omitted)                           |
| `feature-planning` | `opus`  | `medium`                                          |
| `feature-dev`      | `opus`  | `low`, raised by complexity (M→medium, L/XL→high) |
| `feature-validate` | `opus`  | `low`                                             |
| `pr-create`        | `haiku` | model default (omitted)                           |
| `pr-merge`         | `opus`  | `medium`                                          |

Prices per MTok (input/output): Opus 5.6 $4/$20, Sonnet 5.6 $2/$10, Haiku 5.5
$0.10/$0.50.

- **Opus stages** take the higher of the default and the run's routed tier
  from `issue-{N}.json`, so the router and `frontier`'s Fable can raise a
  reasoning stage but never lower it. Effort is always sent explicitly. Go
  raises feature-dev's effort from the run's routing complexity score; TS
  raises it from the issue metadata through `deriveEffort`. Both use the same
  buckets, and `model_routing.effort_auto: false` keeps `low`.
- **Haiku stages** ignore the routed tier. The pr-create large-diff
  escalation, the `minimum_model` floor and post-failure escalation still
  raise them. `pr-merge` is Opus (#197): its LLM path runs only when the
  deterministic runner punted, which means only the hardest merges.
- **Overrides still win**, in this order: `NIGHTGAUGE_PIPELINE_STAGE_MODEL_*`,
  the `maximum` pin, `pipeline.stage_models` (manual/hybrid), then the table.
  For effort: `NIGHTGAUGE_PIPELINE_STAGE_EFFORT_*`,
  `model_routing.stage_efforts`, `default_effort`, then the table. The mode
  envelope is applied last, so `efficiency` caps Opus at Sonnet and effort at
  `medium`, and `maximum` pins Opus at `high`.

Two things the extension still owns on the IPC path, because Go resolves
neither:

- **Adapter model translation.** Go speaks one vocabulary: the registry tier
  band its ladders are built on (`haiku|sonnet|opus|fable`), guaranteed by
  `normalizeDispatchTier` as `resolveDispatchModel`'s last step. (A
  user-configured local model the registry does not know has no band and passes
  through as itself.) Non-Claude CLIs need a provider-specific id, and only the
  extension knows which adapter it selected, so the translation happens at the
  last mile. The model the adapter process was actually spawned with is reported
  back as `servedModel`, so run history attributes — and prices — the model that
  ran rather than the tier that was asked for.

  On both extension dispatch paths, `codex`, `gemini`, `gemini-sdk` and
  `copilot` translate every recognized dispatched band in every performance
  mode. Codex uses `resolveCodexPipelineModel`; the other adapters use the
  registry-backed `getAdapterModelForBand`, which is the same mapping primitive
  that `getModeStageAdapterModel` uses for Maximum-mode pins. This is a
  last-mile translation, not a second routing decision: escalation, floors and
  sticky downgrades have already selected the band.

  If an adapter has no registry mapping for a recognized band, the extension
  launches its configured adapter model and records the source as `config`
  rather than passing an unsupported alias. Local model catalogs have no
  registry tier hierarchy (#3214), so a local model takes that fallback for
  every band. The agentic-adapter gate bars the chat-only `gemini-sdk` and
  `openai-compatible` from pipeline-stage execution (#57); their
  mapping/fallback rules still govern extension surfaces where those adapters
  are eligible.
  The Go executor's adapters (`internal/execution/adapters`, the
  `nightgauge run` path) use the same remote-provider mappings; local adapters
  likewise do not invent a tier hierarchy.

  `servedModel` therefore carries a CONCRETE id, deliberately, and the two
  questions asked about it live in one space each. "Did the process run what the
  adapter was asked to launch?" is answered in concrete-id space, in the
  extension. "Did the run serve the band the router predicted?" is answered in
  band space, in Go, by `OutcomeActualBand`
  ([`internal/orchestrator/outcome_semantics.go`](../internal/orchestrator/outcome_semantics.go)),
  which inverts the adapter mapping instead of collapsing a multi-band id onto
  its strongest band — `gpt-5.6-sol` serves both `opus` and `fable`, so the
  collapse booked every correctly-served codex run as a routing miss. See
  [OUTCOME_RECORDING.md](OUTCOME_RECORDING.md).

- **Effort.** The wire carries it since #581 (spike #568 §4.1: the dispatch
  envelope is `(model, effort, thinking)`). On the IPC path the Go scheduler
  resolves the stage's effort with `resolveWireEffort`
  ([`internal/orchestrator/dispatch_envelope.go`](../internal/orchestrator/dispatch_envelope.go)),
  a step-for-step mirror of the TS `resolveStageEffort` chain (the mode's
  effort pin and `[effortFloor, effortCeiling]` envelope,
  `model_routing.stage_efforts` + env overrides, `default_effort`, the
  built-in per-stage table), puts it on `RunStageParams.effort`, and the extension
  executes it verbatim — precedence moved to the wire without changing any
  outcome, and the twin matrix (Go `TestResolveWireEffort` ⇄ TS
  `resolveModel.modeKnobAgreement.test.ts`) pins the mirror. An absent wire
  effort means "no explicit effort resolved anywhere": the extension omits
  `--effort` and the model's declared default rules, exactly as before. On the
  HeadlessOrchestrator path `resolveStageEffort` still resolves locally —
  each resolver owns one path, as with the model. Whether the model accepts
  `--effort` at all is a question about its tier band, so the extension
  normalizes the value with `modelTierBand` before asking — a concrete id
  would otherwise drop the flag with no error and no log line. The grok
  adapters execute the dispatch envelope too since #606: the TS path feeds the
  wire effort into the `NIGHTGAUGE_GROK_EFFORT` env contract the SDK
  GrokAdapter reads, the Go-direct path threads it through
  `RunOptions.Effort`, and the provider-global env var is demoted to operator
  override — it wins when set, exactly like the
  `NIGHTGAUGE_PIPELINE_STAGE_MODEL_*` overrides. The #569 preflights gate the
  value that will actually dispatch (override else envelope) on both paths.
  This is what makes the xai same-model effort descent real: on a
  fully-collapsed provider (every ladder rung one model id — xai today), a
  model-unavailable rejection descends one declared effort rung within the
  model (`grok-4.6@xhigh → high → …`) instead of exhausting, sticky for the
  run via the RetryEngine's effort substitution (`StickyEffort`), which is
  applied after the mode's effort clamps for the same #42 reason a floor
  never re-raises a sticky model downgrade. Partially-collapsed providers
  keep the same-model skip (pinned decision — see the PROVENANCE note in
  `internal/intelligence/routing/selection.go`).

- **Thinking.** Also on the wire since #581, as attribution rather than
  execution (no CLI flag exists): `resolveWireThinking` answers with the
  selection query's declared rung for the dispatched band
  (`routing.ResolveBandEnvelope`) under the anthropic band contract the
  `model` field already speaks, `off` when the `CLAUDE_CODE_DISABLE_THINKING`
  interlock is set, and absent when undeclared. The mode envelopes carry a
  thinking-policy axis (`ModeEnvelope.ThinkingPolicy` ⇄
  `modeProfiles.ts thinkingPolicy`, spike §4.1.3) that overrides the rung's
  declared default when a mode declares one — no mode does today, so the axis
  is dormant by construction; the interlock outranks a policy either way.
  Since #606 the served envelope is reported back exactly like `servedModel`
  (#91): `StageResultParams.servedEffort`/`servedThinking` carry what the
  last-mile translation actually dispatched (codex reasoning vocabulary and
  vendor-native sub-`low` rungs normalize one-way into EFFORT_LEVELS;
  adapters with no effort axis report nothing), Go records the raw report on
  `model_selection.served_effort`/`served_thinking` and re-records the
  requested fields onto the served value only when the two diverge —
  requested vs served stay epistemically distinct end to end.

- **Eval-advice policy is CONVERGED across resolvers (#606), and only active
  when `model_routing.use_eval_recommendations` is ON.** Both resolvers
  consume advice only for issues whose `type:` label directly names an eval
  job class (docs/bug/refactor): the TS resolver via `jobClassForIssue` →
  `pickAdvice`, the Go dispatch path via `routing.JobClassForLabels`
  (attributed once at issue pickup, where labels are already read) →
  `routing.AdviseBand`, which mirrors `pickAdvice` step for step — exact
  job-class entries, exact-over-model backoff preference, the stamped quality
  floor for the cost-driven modes, the same per-mode ordering — then applies
  the band/envelope gate the wire vocabulary needs. No job class ⇒ no advice
  on either path; the `(model, *, *)` cross-class pooling Go used to run was
  the dual-path family #340 removed and is retired. One residual asymmetry,
  stated so it is not silent: the TS resolver also dispatches the advised
  entry's _effort_ on its own path, while the Go wire effort stays the #581
  chain — the advised band converges, the advised effort remains TS-local.

Attribution follows the same ownership. Go records the dispatch model up front
(`runtime.RecordStageModel` at stage start) and re-records on the served model
the extension reports at completion. The `pipeline.notifyStageTransition`
up-front attribution (#367) is deliberately **not** wired on the IPC path: that
handler keys `activeRuntimes` by issue number for HeadlessOrchestrator-initiated
runs and would mint a second, competing runtime for a Go-scheduled one.

### Cache affinity and session lineage (Issue #55)

A stage that switches model or provider re-reads its prompt prefix into a cold
cache. `resolveDispatchModelWithAffinity` prices that: after the `model:max-*`
label cap and before `floorAndCeil`, `ApplyCacheAffinity` keeps the previous
stage's model when the cold-start penalty (warm prefix × the candidate's
5-minute cache-write rate minus its cache-read rate) exceeds what the cheaper
candidate saves on the same prefix. It applies only when all of these hold:

- the base is the pipeline's own choice: no env or `pipeline.stage_models`
  override, manual-mode table, performance-mode pin, `model:pin-*` label,
  retry escalation or remote-request pin;
- the provider is unchanged and the adapter's manifest declares
  `cache.implicit_prefix_cache`, with the previous stage within
  `cache.expiry_seconds`;
- the stage is not `issue-pickup`, `pr-create` or `pr-merge`;
- the kept model survives the label cap and `floorAndCeil` unchanged, so it
  never exceeds the mode ceiling. The stage safety floors still run after it.

Affinity never moves the adapter. `PlannedStageModel` does not include it,
because it depends on runtime state, like retry escalation. The TS
`applyCacheAffinity` mirrors the decision, and both run
`internal/orchestrator/testdata/cache_affinity_cases.json`.

Each dispatch also gets a **lineage id** (`lineage.go`). It stays the same
while account, repository, issue, provider, model family (or a transition the
manifest declares `same_family`) and effort class (`light`: low, medium;
`deep`: high, xhigh, max) are unchanged and the cache has not expired. The
first field that changes, in that order, is the handoff reason:
`account_change`, `repo_change`, `issue_change`, `provider_change`,
`model_family_change`, `effort_class_change` or `expired`. A handoff is logged
and appended to the run record's `handoff_events` with its
`estimated_cold_start_usd`. Each stage's `model_selection` carries
`lineage_id`, `resume_attempted` and `resume_accepted`. A same-stage session
resume additionally requires `ResumeAllowed`, which fails closed on any
account, repository, issue, run or provider change.

The account is a salted HMAC of the adapter, auth mode and credential-home
path, never of a credential. The 32-byte salt lives in the clone's local state
directory with mode 0600. Neither the hash nor a session id reaches history,
telemetry or the IPC message, which carries only `lineageId`. Cross-stage
session reuse is out of scope. `nightgauge cost realized` reports the result.

---

## Spawn Environment Inheritance (Issue #91)

Every stage spawn builds its environment on top of the **parent process's own
environment, less the launching session's residue**. The Go path
(`composeStageEnv` in `internal/execution/manager.go`) starts from
`os.Environ()`; the TypeScript path (`skillRunner.ts` stage, resume and
interactive spawns, the daemon spawn in `IpcClientBase.ts`, and the
`HeadlessOrchestrator` side-effect execs) starts from
`withoutLaunchingSessionEnv()` in `src/utils/launchingSessionEnv.ts`. The two
apply the same rule and are changed together.

**Launching-session residue (#2848).** An editor started with `code .` from a
Claude Code terminal inherits that session's `CLAUDECODE` and `CLAUDE_*`
variables (`CLAUDE_EFFORT`, `CLAUDE_CODE_SESSION_ID`, ...). A run must not
depend on how its host was started, so every spawn removes `CLAUDECODE` and
every `CLAUDE_*` name by rule, except the names a stage needs on purpose:

| Kept name                       | Why                                                    |
| ------------------------------- | ------------------------------------------------------ |
| `CLAUDE_CODE_OAUTH_TOKEN`       | The stage's auth                                       |
| `CLAUDE_PLUGIN_ROOT`            | The plugin root; the TS path also sets it explicitly   |
| `CLAUDE_CODE_DISABLE_THINKING`  | The operator escape hatch described below              |
| `CLAUDE_CONFIG_DIR`             | The operator's account home, which selects the account |
| `CLAUDE_CODE_USE_BEDROCK`       | The operator's provider selection (Amazon Bedrock)     |
| `CLAUDE_CODE_USE_VERTEX`        | The operator's provider selection (Google Vertex AI)   |
| `CLAUDE_CODE_SKIP_BEDROCK_AUTH` | The operator's Bedrock auth setting                    |
| `CLAUDE_CODE_SKIP_VERTEX_AUTH`  | The operator's Vertex auth setting                     |

The rule reads names only. Nightgauge's own exports are applied after it, so
they arrive whatever their name. Another deliberate `CLAUDE_*` setting must be
added to both twins with its reason. Variables outside the `CLAUDE` namespace
(`ANTHROPIC_*`, `PATH`, ...) are inherited unchanged.

**Credentials: an allowlist per adapter (ADR-023 Decision 7).** A stage reads
issue text and repository files, so whatever its environment holds is
reachable by a prompt it did not write. The Go path (`StageEnvWithhold` in
`internal/execution/adapters/stage_env.go`, used by every stage spawn and by
`nightgauge review`) keeps the host's toolchain variables (`PATH`, `HOME`,
`GOPATH`, `JAVA_HOME`, `SSH_AUTH_SOCK`, proxy and TLS trust variables such as
`HTTPS_PROXY`, `NO_PROXY`, `SSL_CERT_FILE` and `NODE_EXTRA_CA_CERTS`) and
withholds every variable whose **name** marks it as a credential (a final
`_TOKEN`, `_KEY`, `_SECRET`, `_PASSWORD`, `_PAT` or `_DSN`, or a `SECRET`,
`PASSWORD` or `WEBHOOK` segment) unless it is in one of these sets:

| Set                    | Names                                                                                                                                                             |
| ---------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Every stage            | `GH_TOKEN`, `GITHUB_TOKEN`, `GH_ENTERPRISE_TOKEN`, `GITHUB_ENTERPRISE_TOKEN`, `GITLAB_TOKEN`, the cloud platform families OpenCode keeps (AWS, Google Cloud, ...) |
| `claude`, `claude-sdk` | `ANTHROPIC_*`, `CLAUDE_CODE_OAUTH_TOKEN`, `AWS_BEARER_TOKEN_BEDROCK`                                                                                              |
| `codex`                | `OPENAI_*`, `CODEX_*`                                                                                                                                             |
| `gemini`, `gemini-sdk` | `GEMINI_*`, `GOOGLE_API_KEY`, `GOOGLE_GENERATIVE_AI_API_KEY`                                                                                                      |
| `copilot`              | `COPILOT_*`                                                                                                                                                       |
| `grok`                 | `XAI_*`, `GROK_*`                                                                                                                                                 |
| `opencode`             | its own per-dispatch rule (ADR-022 § 8) decides every model-service key; every name the operator's part of its run config references as `{env:NAME}` (#3416)      |

Every model service's key in the OpenCode catalog is also withheld from a
harness that does not declare it, whatever its name looks like. So a Claude
stage holds no OpenAI key, and no stage holds `NIGHTGAUGE_LICENSE_KEY`, a Slack
token or a notification webhook. A stage tool that needs another credential
(a private registry's `NPM_TOKEN`, say) is named by the operator in
`NIGHTGAUGE_STAGE_ENV_ALLOW`, a comma-separated list read from the daemon's own
environment; a repository cannot set it. The extension no longer copies the
Gemini key from SecretStorage into its own environment: it hands the key to
the daemon and to a Gemini stage it spawns itself.

An adapter can declare credentials for one dispatch through the optional
`DeclaredCredentialEnv` hook. OpenCode declares every `{env:NAME}` the
operator's part of its run config references, such as a declared endpoint's
`NIGHTGAUGE_LM_STUDIO_API_KEY`, and the rule keeps them. The config's `mcp`
block comes from the repository, so a reference there declares nothing: an MCP
server's `SENTRY_AUTH_TOKEN` stays withheld until the operator lists it in
`NIGHTGAUGE_STAGE_ENV_ALLOW`. Every other credential stays withheld too.

The extension applies the same rule to the stages it spawns itself (headless,
resume, interactive, and the Codex terminal), reading
`NIGHTGAUGE_STAGE_ENV_ALLOW` from the editor's environment. Its data,
`packages/nightgauge/src/utils/stageCredentialEnv.generated.ts`, is generated
from `internal/execution/adapters/stage_env.go`, and
`internal/execution/adapters/testdata/stage_env_decisions.json` records the Go
rule's decision for every adapter over a corpus of names, which the extension's
rule must match. An `opencode` stage is the exception: the extension spawns
the SDK stage CLI before the run config exists, so it leaves the credentials
in place, and `nightgauge opencode config` lists in `env_withhold.names` every
credential the rule withholds with the operator's references declared. The SDK
removes those from the `opencode` child. Change the Go rule, then regenerate both with
`NIGHTGAUGE_UPDATE_GOLDEN=1 go test ./internal/execution/adapters/ -run 'TestStageEnv(GeneratedTSCurrent|DecisionsGolden)'`.

Both dispatch paths export the stage's identity on top of that inheritance:
`NIGHTGAUGE_STAGE` and `NIGHTGAUGE_DISPATCH_MODEL`, the concrete model the
stage launched with, for every adapter. `nightgauge knowledge stamp --stage`
builds its provenance actor from `NIGHTGAUGE_DISPATCH_MODEL`. When the extension
launches no model, it removes an inherited value rather than pass an outer
run's model to the child, as it does for `NIGHTGAUGE_RUN_ID`.

Inheritance is why thinking is **not** force-disabled on any Claude spawn
today. A `CLAUDE_CODE_DISABLE_THINKING=1` workaround was unconditionally set by
all three spawn sites for a period and has since been removed; none of them
sets the variable any more. See
[TROUBLESHOOTING.md § Opus 4.8 fatal 400 "thinking blocks cannot be
modified"](TROUBLESHOOTING.md#opus-48-fatal-400-thinking-blocks-cannot-be-modified)
for the historical bug, the affected CLI versions, and the retirement evidence.

**Because the spawn env is inherited rather than fixed, restoring the workaround
never requires a rebuild.** An operator who hits the replay bug again on an
older CLI can set `export CLAUDE_CODE_DISABLE_THINKING=1` in their own shell (or
in whatever process launches Nightgauge) and every subsequent Claude spawn picks
it up automatically, because each adapter's explicit map is layered on top of —
never in place of — the environment it inherited, and the launching-session
rule keeps this name as an explicit exception. This is a deliberate
consequence of the inheritance model, not a fallback path Nightgauge implements
or tests for.

---

## Claude Plugin Loading (Issue #2723)

Every Claude spawn passes `--plugin-dir` with the plugin the running build
shipped, so a stage's gates do not depend on the operator's user-level install.
The Go binary reads `<prefix>/claude-plugins/nightgauge` beside
`<prefix>/bin/nightgauge`. A packaged extension reads
`dist/claude-plugins/nightgauge`, then a workspace copy. A development host keeps
the workspace first. A directory counts only when it holds `hooks/hooks.json`.

The CLI replaces a same-named user-level install with the `--plugin-dir` copy and
reports one `nightgauge` entry, with source `nightgauge@inline`, so each gate fires
once. Claude Code 2.1.223 (the manifest floor) and 2.1.316 both report `plugins` on
`system/init`, and so does a `--resume` run. `claude_init_plugin_floor.jsonl` and
`claude_init_plugin_user_install.jsonl` in `internal/execution/testdata` are those
captures, each with a user-level install enabled, and a test ties the first to the
manifest's `min_version`.

The stage runner reads that event on Go `RunStage` (the `claude` and `claude-sdk`
adapters) and on the extension's headless and resume paths. See
[Gate plugin missing](FAILURE_TAXONOMY.md#gate-plugin-missing-2723) for what it does
with the reading. Each stage records the version it loaded as
`model_selection.plugin_version` in the run record. Interactive stages pass the flag
but have no stream to read.

The reviewers that `nightgauge review run` and `nightgauge review quality` start get
the same `--plugin-dir` as the stages of that build (#4571). With the user's own
install instead, a plugin newer than the `nightgauge` it calls blocks a reviewer's
one write, and its findings are lost.

## A Claude Process Starts With the Run's Own Tools

By default `claude` also starts the MCP servers of the user's settings, plugins
and claude.ai account, and has built-in tools that act on that account.
`--allowedTools` changes none of it: it approves tools in advance and removes
none. So every `claude` process the pipeline starts gets:

- `--strict-mcp-config`, with `--mcp-config <file>` when the repository declares
  servers ([how a stage gets them](MCP_INTEGRATION.md#how-a-claude-stage-gets-its-servers)).
- `CLAUDE_CODE_DISABLE_ARTIFACT=1` and `ENABLE_CLAUDEAI_MCP_SERVERS=false`, for
  what no flag turns off.
- Deny rules for `ListAgents`, `PushNotification`, `RemoteTrigger`, `SavePlugin`
  and `SendMessage`, and for `mcp__*` in a process that has no server.

A reviewer also gets `--tools`, so the `Read`, `Glob`, `Grep` and `Write` it is
given are the only built-in tools it has.

The rule is `internal/execution/adapters/claude_own_tools.go` for the Go adapters
and `packages/nightgauge-sdk/src/cli/adapters/claudeOwnTools.ts` for the SDK and
the extension. `testdata/claude-own-tools.json` beside the first holds both to
the same answers. The Agent SDK adapter loads project settings only and needs
none of this.

## Per-Stage Executor Dispatch (single-agent vs. fan-out)

Independent of the manual/automated **mode** above, each stage is dispatched to
one of two **executors** at `PipelineOrchestrator.selectExecutor(stage,
issueNumber)` — the single point both `runStage` and `runStageStreaming` route
through:

- **Single-agent (`StageExecutor`)** — the default and only path when
  orchestration is disabled (the default), for the deterministic `pr-create` /
  `pr-merge` stages, when the stage SKILL declares no usable `orchestration:`
  frontmatter, or when no orchestration-capable adapter is wired.
- **Multi-agent fan-out (`WorkflowExecutor`)** — when an enabled stage's SKILL
  declares an `orchestration:` block. The block compiles into a `WorkflowSpec`
  and the executor resolves a backend: a Claude **native-workflow** offload when
  the adapter declares it, exposes `runWorkflow`, `prefer_native_offload` is on
  for the stage, and the version preflight (≥ v2.1.154) passes — otherwise the
  portable **`sdk-fanout`** floor (Codex / Gemini / Copilot /
  OpenAI-compatible). The chain `native-workflow → sdk-fanout → single-agent` degrades
  gracefully, so a workflow-eligible stage never hard-fails for lack of a
  backend.

Both executors emit the same canonical `WorkflowEvent` node tree, so the live
sidebar tree, token tracking, and the durable journal are backend-agnostic. See
[docs/WORKFLOW_ORCHESTRATION.md](WORKFLOW_ORCHESTRATION.md) for the full design.

---

## Token Tracking by Mode

| Aspect            | Manual Mode                | Automated Mode                    |
| ----------------- | -------------------------- | --------------------------------- |
| **Real-time**     | Claude Code shows usage    | Dashboard + sidebar display       |
| **Per-stage**     | Not tracked persistently   | Stored in state.json              |
| **Historical**    | Not available              | Last 50 runs in workspace storage |
| **Cost analysis** | Per-session in Claude Code | ROI metrics, efficiency trends    |

---

## Choosing an Execution Mode

### Use Manual Mode When

- Learning how the pipeline works
- Debugging a specific stage
- Running on a machine without VSCode
- Need custom stage ordering or conditional execution
- Working remotely via SSH/terminal

### Use Automated Mode When

- Running production workflows consistently
- Need token tracking and cost analysis
- Want crash recovery for long-running pipelines
- Prefer visual progress indicators
- Building team dashboards for pipeline metrics

---

## Mixing Modes

The modes are interoperable. You can:

1. **Start in automated mode, continue manually**:
   - Run `Nightgauge: Run Pipeline` through feature-planning
   - Cancel the automated run
   - Continue with `/nightgauge:feature-dev` in terminal

2. **Start manually, switch to automated**:
   - Run `/nightgauge:issue-pickup 42` and
     `/nightgauge:feature-planning`
   - Open VSCode, run `Nightgauge: Run Stage` → `feature-dev`
   - Automated mode picks up from existing context files

3. **Monitor manual runs in VSCode**:
   - Run stages in terminal
   - VSCode's ContextWatcherService detects running files
   - TreeProvider shows status in sidebar

---

## Integration-Test Strict Gate (Issue #2909)

The `feature-validate` stage enforces a **strict integration-test gate** by
default. The pipeline's core contract is "validate → publish green" — a
validate stage that silently passes when integration tests can't be run
violates that contract and produces queues of unmergeable PRs.

**Rule**: if CI declares integration tests (via a `test:integration` npm
script, a CI workflow step whose name or command contains "integration", or a
`tests/integration/` directory), `feature-validate` must actually execute them
locally. Environmental failures (docker daemon unavailable, postgres
unreachable, missing env vars, etc.) are treated as **stage failures**, not
environmental passes.

**Modes** (`validation.integration_tests`):

| Mode          | Behavior                                                                                                                                                        |
| ------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `strict`      | Default. A required integration suite that did not run fails the stage with `validation_status: "failed"`. No PR is created.                                    |
| `best_effort` | Legacy pre-#2909 behavior. Attempts to run, records a warning if services are unavailable, allows PR creation to proceed. Use only when you explicitly want it. |
| `off`         | Skip the integration-test gate entirely. For repos that intentionally do not run integration tests locally.                                                     |

**Classification**: the gate distinguishes _environmental_ failures (docker
daemon, postgres, redis, DNS, missing env vars) from real test failures by
matching the command's stdout/stderr against a conservative pattern list in
`IntegrationTestGate.ts`. A genuine assertion failure is always treated as
`validation_status: "failed"`, regardless of mode.

**Extending**: add new environmental patterns to
`ENVIRONMENTAL_FAILURE_SIGNALS` in
[`packages/nightgauge-sdk/src/tools/integration-test-gate/IntegrationTestGate.ts`](../packages/nightgauge-sdk/src/tools/integration-test-gate/IntegrationTestGate.ts)
when a real CI vs. local divergence surfaces a pattern we're missing. The list
is intentionally conservative — false positives let broken tests masquerade
as environment problems.

## Per-Issue Docker Compose Stacks

When a pipeline stage spins up a Docker Compose stack for adapter or E2E
tests, the compose project name is **always** `issue-<number>` (no repo
prefix). This contract is enforced by both the worktree teardown path and
the `nightgauge cleanup` operator command.

### Naming contract

| Resource             | Name shape                 | Example                   |
| -------------------- | -------------------------- | ------------------------- |
| Compose project      | `issue-<number>`           | `issue-836`               |
| Containers           | `issue-<number>-<svc>-<n>` | `issue-836-api-1`         |
| Named volumes        | `issue-<number>_<vol>`     | `issue-836_postgres_data` |
| Networks             | `issue-<number>_<net>`     | `issue-836_default`       |
| Locally-built images | `issue-<number>-<svc>`     | `issue-836-api`           |

Producers (the pipeline adapter / E2E flow that runs
`docker compose -p issue-<number> up`) MUST use this exact project name. A
single host running pipelines for multiple repos cannot have two
`issue-<N>` worktrees with the same number concurrently — the pipeline
serializes per issue, and concurrent runs across repos with the same issue
number are vanishingly rare.

### Teardown lifecycle

Three layers protect against leaked compose state:

1. **Per-teardown** — `CleanupWorktree` (Go) and `WorktreeManager.cleanup`
   (TS) run `docker compose -p issue-<N> down -v --remove-orphans` and
   remove project-tagged images BEFORE removing the worktree directory.
   Soft-fail: docker missing or daemon down logs a warning and proceeds.
2. **Reconcile pass** — the autonomous scheduler
   (`sweepOrphanedComposeProjects`) calls `dockercompose.ListIssueProjects` on
   its reconcile cycle, under the same graph-TTL pacing gate as the other
   sweeps, and tears down projects with **no run in flight**. The in-flight
   set is a union — `state.Running`, the active-worktree scan, and the
   per-root runtime-snapshot scan — and an **undetermined** read of any of
   them vetoes the whole pass rather than shrinking the protected set. It does
   **not** run at scheduler construction: `queue list` used to tear down
   containers as a side effect of building a Scheduler (#403/#410). See
   [docs/GO_BINARY.md](GO_BINARY.md#compose-orphan-reconciliation-issue-3050).
   Catches leaks from a crashed orchestrator that never reached
   `CleanupWorktree`.
3. **Operator escape hatch** — `nightgauge cleanup` lists or tears
   down leaked projects manually:

   ```bash
   nightgauge cleanup                # tear down orphans only (default)
   nightgauge cleanup --dry-run      # preview without acting
   nightgauge cleanup --all          # tear down every issue-* project
   nightgauge cleanup --json         # machine-readable output
   ```

   `nightgauge doctor` also reports orphans as warnings so they
   surface during routine environment checks.

CI runs an additional pre-E2E cleanup step on the self-hosted runner that
combines `nightgauge cleanup --all` with raw `docker rm -f` /
`docker volume rm` / `docker network rm` / `docker rmi -f` filtered to
`name=issue-` for defense-in-depth.

## Related Documentation

- [ISSUE_TO_PR_WORKFLOW.md](ISSUE_TO_PR_WORKFLOW.md) - Complete pipeline
  workflow
- [CONTEXT_ARCHITECTURE.md](CONTEXT_ARCHITECTURE.md) - Context file schemas
- [ARCHITECTURE_DIAGRAMS.md](ARCHITECTURE_DIAGRAMS.md) - Visual architecture
  diagrams

## Author

nightgauge
