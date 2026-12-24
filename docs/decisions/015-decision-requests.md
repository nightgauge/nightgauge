# DecisionRequests — Schema, Local-First Transport, and the Surface Contract

**Date:** 2026-07-19
**Author:** nightgauge
**Status:** Decided
**Issue:** #323 (Epic #322: Action Center)
**Builds on:** ADR 013 "Run Lifecycle Trace Schema" (#179) and ADR 014 "Live
Trace Transport" (#234) — both indexed in [README.md](README.md);
adaptive stall recovery (#3005,
[004-adaptive-stall-recovery.md](004-adaptive-stall-recovery.md)),
the JSONL append primitive (`internal/history.AppendJSONL`), the remote
command channel (`internal/platform/commands.go`, #3557/#3551), and the
one-way Discord notifier (`internal/notify`).

> **Amended by epic #88 — repo-scoped attention.** Decisions A–K below describe
> the run-scoped Action Center as shipped in E1. **Decisions L and M** (added
> 2026-07-25) extend the same contract to conditions that exist when nothing is
> running: the `attention sweep` evaluation loop, standing-condition semantics,
> and `auto_resolved` as a terminal state distinct from a human resolution.
> Where the two conflict, L and M are current — most notably the lifecycle in
> Decision A, which gained a fourth terminal state.

---

## Executive Summary

Every consequential dead-end in the fleet today is **one-way**. When an
`owner-action` issue burned $2.71 and failed, when the autonomous scheduler
stopped from work exhaustion, and when a stage went quiet for 19 minutes, the
operator's only signal was a bare Discord webhook embed — no reason, no
options, no way to answer from the surface that alerted them. There is no
primitive for _"the pipeline needs a human decision,"_ no inbox of pending
decisions, and no channel back into the run.

This ADR fixes the contract for a first-class **`DecisionRequest`**: a durable,
local-first record that any component raises when human input is needed, that
every surface can list, subscribe to, and resolve, and whose resolution routes
**only to deterministic verbs the system already trusts**. The design decisions:

1. **A schema** (Decision A) with a closed `kind` set, ADR-013 trace linkage,
   machine-actionable `options[]` bound to a **verb registry** (Decision B),
   free-text steer that becomes pinned next-stage context (Decision G), and a
   `open → acknowledged → resolved | expired` lifecycle with full audit
   (extended with `auto_resolved` by Decision M).
2. **Local-first transport** (Decision C): `.nightgauge/attention/` is the
   source of truth, with a **single authoritative writer** (the Go binary) —
   the hard lesson from the #316 write races. Platform sync is additive.
3. **A Surface contract** (Decision E): `list` / `subscribe` / `resolve`, such
   that the VSCode extension (IPC), the dashboard (platform API + SSE push),
   and a **future two-way Discord bot** (interactions endpoint) bind with zero
   pipeline refactor. Mattermost fits the same contract and is deprioritized.
4. **Resolution semantics** (Decision D): one queue, many mirrors — resolve on
   any surface and the card disappears everywhere; idempotent, deduped,
   expiring with declared defaults.
5. **A producer contract and the initial eight producers** (Decision F), each
   pinned to a real trigger point in the existing code.
6. **A dashboard alerting model and card anatomy** (Decision I) with mockups —
   beauty is a stated requirement.

Non-goals for E1 (Decision K): Discord/Mattermost implementations, Flutter,
and monitoring-agent auto-resolution are **designed-for, not built**.

## Context

- **The trace already knows _why_ a run is stuck.** ADR 013 gave every run an
  append-only decision trace at `.nightgauge/pipeline/trace/<run_id>.jsonl`
  keyed by `(run_id, producer, seq)`. A DecisionRequest is raised _from_ a
  trace node and links back to it — the trace explains the decision; the
  DecisionRequest asks a human to make one.
- **A dashboard→pipeline command channel already exists.** The platform pushes
  `PendingCommand`s that the local agent polls
  (`internal/platform/commands.go` — `CommandService`, `PendingCommand`,
  `AcknowledgeCommand`), executes, and acknowledges via the
  `agent.acknowledgeCommand` IPC method (`internal/ipc/agent_commands.go`,
  #3551); the platform-assigned `run_id` threads through as `RemoteRunID`
  (#3557). This is the "dashboard-trigger→remoteRunId ack path" the epic says
  to generalize — resolving a DecisionRequest from the dashboard is exactly a
  `PendingCommand`.
- **The verbs already exist (mostly).** The Go binary exposes deterministic
  operations over CLI (`cmd/nightgauge/main.go`) and IPC
  (`internal/ipc/server.go`, `s.methods["namespace.method"]`; the authoritative
  inventory is `internal/ipc/ipc_contract_test.go`). The Action Center adds no
  new _mutation surface_ — it fronts commands we already trust, plus two small,
  well-scoped verbs the fleet lacks (Decision B).
- **A feedback-context injection path already exists.** Adaptive stall recovery
  (ADR 004) writes `feedback-{N}.json` under `.nightgauge/pipeline/` and the
  scheduler consumes it (`FeedbackFile` →
  `RetryEngine.EvaluateBacktrack`) to steer the run's next stage. Operator
  steer text rides this same path (Decision G) — no new context channel.
- **The append primitive is settled.** `internal/history.AppendJSONL`
  serializes appends with an in-process mutex over POSIX `O_APPEND`, keeping
  every JSONL store byte-equivalent. The attention journal reuses it.
- **The notices are one-way.** The stuck-epic watchdog POSTs Discord embeds
  with no reply channel (`internal/orchestrator/autonomous_stuck_epic.go` —
  `alertStuckEpics` → `internal/notify.PostEmbeds`), and cascade pause fires
  only a one-way `autonomous.statusChanged` IPC status event
  (`internal/ipc/server.go` `OnStatusChange`). Neither can receive an answer.
  The DecisionRequest is the two-way replacement.

## Decision

### A — The `DecisionRequest` schema

One JSON object per request. The envelope mirrors ADR-013 conventions
(`schema_version`, additive payloads, `(producer, idempotency)` identity) so
readers tolerate unknown fields and new kinds without a version bump.

| Field             | Type   | Req | Semantics                                                                                 |
| ----------------- | ------ | --- | ----------------------------------------------------------------------------------------- |
| `schema_version`  | int    | yes | Envelope version, currently `1`. Payloads evolve additively.                              |
| `id`              | string | yes | `dr_<uuidv7>` — stable identity and the resolution idempotency key.                       |
| `idempotency_key` | string | yes | `<producer>:<scope>` — at most **one open** request per key (Decision D).                 |
| `kind`            | enum   | yes | `unblock \| approve \| choose \| provide_input \| handoff \| resume` (closed set).        |
| `severity`        | enum   | yes | `fyi \| blocking_run \| blocking_fleet` — drives alerting and SLA (Decision I).           |
| `title`           | string | yes | Human-facing _what_ (e.g. "Fleet idle — 4 Backlog items promotable").                     |
| `body`            | string | yes | Human-facing _why_: the precise blocker, and any checklist (handoff).                     |
| `context`         | object | yes | See below — repo/issue/run/stage/cost + the ADR-013 trace ref.                            |
| `producer`        | string | yes | Registered producer name (Decision F).                                                    |
| `options`         | array  | yes | Machine-actionable choices, each bound to a registry verb (Decision B).                   |
| `steer`           | object | no  | `{ enabled, hint }` — free-text steering (Decision G). Absent ⇒ no steer box.             |
| `created_at`      | string | yes | RFC3339Nano UTC.                                                                          |
| `onset_at`        | string | no  | When the condition began (RFC3339Nano UTC); dropped if unparseable or after `created_at`. |
| `expires_at`      | string | yes | RFC3339Nano UTC; the sweep resolves-as-expired past this (Decision D).                    |
| `default_action`  | string | yes | Option `id` applied on expiry, or `expire_noop` (a declared, safe default).               |
| `lifecycle`       | object | yes | State machine + audit (below).                                                            |

**`context`** carries everything a card needs without a join, plus the trace
back-reference:

```jsonc
{
  "repo": "owner/name",
  "issue": 323,
  "run_id": "<run uuid>", // absent for fleet-scoped requests (work exhaustion)
  "stage": "pr-merge", // absent for run-scoped/fleet-scoped requests
  "cost_so_far_usd": 2.71, // the operator's own run spend, for context
  "blocker": "required check `CI` is failing; branch protection blocks merge",
  "trace_ref": { "run_id": "<run uuid>", "producer": "go", "seq": 118 },
}
```

`trace_ref` points at the exact ADR-013 trace node that raised the request
(e.g. the `gate_result` or `outcome` event), so the card can deep-link into
the Lifecycle Explorer and the audit is bidirectional.

**`options[]`** — each option is a button, never prose:

```jsonc
{
  "id": "promote",
  "label": "Promote to Ready",
  "verb": "project.syncStatus", // MUST be in the verb registry (Decision B)
  "args": { "status": "ready", "then": "autonomous.rescan" },
  "style": "primary", // primary | default | danger — visual weight only
}
```

**`lifecycle`** — the state machine and its audit fields:

```jsonc
{
  "state": "open", // open → acknowledged → resolved | expired | auto_resolved (M)
  "acknowledged": { "actor": "octocat", "at": "…" }, // optional
  "resolved": {
    "actor": "octocat",
    "at": "…",
    "option_id": "promote",
    "steer_text": null, // present only when the operator typed steering
    "note": "promoting the two docs-only items",
  },
  "expired": { "at": "…", "applied": "default_action" }, // mutually exclusive with resolved
}
```

`acknowledged` is optional and non-blocking — a surface may mark a request seen
(clearing its badge) without resolving it. Terminal states are `resolved`,
`expired`, and — for standing conditions — `auto_resolved` (Decision M); both are audited into the trace and the run history record
(Decision H).

### B — Options are commands: the verb registry

Every `option.verb` MUST resolve to an entry in a **closed verb registry** — a
Go allowlist of deterministic operations. This is the security boundary
(Decision J): a resolution can trigger _only_ a registered verb, with args
bounded by the request. The Action Center invents no mutation it does not
already trust.

**Verbs that exist today** (wired directly):

| Registry verb                   | Backing primitive                                                        | Surface(s)         |
| ------------------------------- | ------------------------------------------------------------------------ | ------------------ |
| `queue.add`                     | `queue add` / IPC `queue.add` / `Scheduler.QueueAdd`                     | CLI, IPC, internal |
| `issue.removeBlockedBy`         | `issue remove-blocked-by` / `IssueService.RemoveBlockedByNumber`         | CLI, internal¹     |
| `autonomous.resume`             | IPC `autonomous.resume` / `AutonomousScheduler.Resume()`                 | IPC, internal      |
| `autonomous.rescan`             | IPC `autonomous.rescan`                                                  | IPC                |
| `autonomous.complete`           | IPC `autonomous.complete` → `NotifyComplete` → `promoteUnblockedToReady` | IPC, internal      |
| `autonomous.clearIssueFailures` | IPC `autonomous.clearIssueFailures`                                      | IPC                |
| `project.syncStatus`            | `project sync-status` / IPC `project.syncStatus` / `board.updateStatus`  | CLI, IPC, internal |
| `issue.close`                   | IPC `issue.close`                                                        | IPC                |
| `issue.closeRemainder`          | daemon `CloseRemainderByOperator` (#3487)                                | IPC                |
| `issue.rerunPostMerge`          | daemon `ResolveRerunTarget`, then the post-merge hook (#3081)            | IPC                |
| `providerKey.choose`            | `ExecuteProviderKeyChoice` over `providerkey.ChoiceStore` (#4245)        | CLI, IPC           |

¹ `issue.removeBlockedBy` exists as a CLI verb and internal method but has **no
IPC method today**; E1 adds the thin IPC wrapper (it is a pure re-export of the
existing internal call, not new mutation logic).

**Verbs E1 must add** — the fleet lacks a trusted operator-invokable form, so
each is a small new verb fronting an _existing enforcement path_ (never new
business logic):

| Registry verb             | Why it does not exist yet                                                                                                                  | E1 insertion point                                                                                                                                               |
| ------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `budget.raiseCeiling`     | The ceiling is a config value (`config.BudgetCeiling`) set once via `--budget`; enforcement is read-only and terminal.                     | A **runtime ceiling override** in run state, honored by `internal/orchestrator/safety_rails.go` before the `budget_ceiling_hit` terminal (`failure_handler.go`). |
| `run.retryWithEscalation` | Model escalation is automatic inside failure handling (`internal/intelligence/failure/taxonomy.go`, `Escalate`), never operator-invokable. | A re-dispatch that clears the failure cooldown (`autonomous.clearIssueFailures`) **and** forces the next model tier for the retry.                               |

This honesty is a design decision, not a gap: the epic's "adds no new mutation
surface" means _no mutation the operator could not already trigger through a
trusted deterministic path_. `budget.raiseCeiling` and `run.retryWithEscalation`
are themselves deterministic, audited, and registry-gated. A DecisionRequest
whose producer wants budget-raise or escalate-retry declares those verbs; a
resolution is rejected (Decision J) if the verb is not registered — so the two
verbs land in E1 alongside the producers that need them (Decision F: budget
ceiling, watchdog).

### C — Local-first transport and the single-writer rule

`.nightgauge/attention/` under the workspace root is the **source of truth**.
The store works with zero hosted platform; the extension is a complete surface
on top of it. Layout:

```
.nightgauge/attention/
  <id>.json          # materialized current state of one request (the read model)
  journal.jsonl      # append-only lifecycle audit (created/ack/resolved/expired)
```

- **Materialized files** are the read model — a surface lists by scanning
  `*.json`. Because a request is _mutable_ (unlike an append-only trace), the
  current state lives in one file, replaced atomically by **write-temp +
  rename** (the same pattern `internal/orchestrator/stall_recovery.go` uses for
  `feedback-{N}.json`), so a reader never observes a half-written record.
- **The journal** is append-only via `internal/history.AppendJSONL` — every
  lifecycle transition is one line, byte-equivalent with every other JSONL
  store, giving a durable audit even if a materialized file is later pruned.

> **Amended by #3842.** The journal is append-only between compactions, not forever.
> `PruneTerminal`, which removes terminal cards 30 days after they ended, also compacts
> the journal under the same section lock: it drops lines for a request whose card is
> gone and whose timestamp is past that 30-day cutoff, and rewrites the file in place by
> temp file + rename (the path never disappears). It keeps every line for a card still in
> the store (open, or a retained terminal card) and every line it cannot classify. Every
> appender holds the section lock, so the rename cannot drop a concurrent append. The
> scheduler runs the prune at most once an hour. Past 30 days the platform keeps the
> record; the local journal does not.

**Single authoritative writer (the #316 lesson).** Exactly one process — the Go
binary hosting the scheduler / IPC server — writes `.nightgauge/attention/`.
Surfaces **never** write these files directly. A surface's only mutation is
`resolve` (Decision E), which routes to the single writer (locally via IPC, or
from the platform via a `PendingCommand`); the writer applies the lifecycle
transition and persists. Concurrent goroutines inside that process serialize
through the same in-process mutex the append path already provides. This
eliminates by construction the multi-writer races #316 hit — there is no
"resolve on disk from two places" path to lose.

> **Amended by #1425.** "Exactly one process" was aspiration, not enforcement.
> `nightgauge attention raise` / `resolve` construct their own `Store` in an
> operator's shell, and the serve lease (#1349) guarantees one _scheduler_ per
> workspace, not one writer. The in-process mutex is therefore layered over an
> advisory `internal/flock` lock on `<dir>/nightgauge-attention.lock` that
> every nightgauge process takes for the same critical section (the #1163
> pattern), and each writer stages its write-temp at its own path rather than
> a shared `<id>.json.tmp`. The lock is fail-open by design, which the
> per-writer staging path is what makes safe.
>
> The section is also **bounded**, and that is part of the same mechanism: a
> bounded wait over an unbounded hold is not a lock. Because §D keeps the verb
> inside the section, the verb's duration is what every other producer — in
> every process — waits out, so it runs under its own ceiling (`verbTimeout`)
> strictly below the lock's wait (`flockTimeout`). Lock expiry therefore means
> a genuinely wedged holder, not a peer still working. The corollary for verb
> authors: a verb's context is **request-scoped**, so anything a verb spawns
> and leaves running must detach from it.

**Identity and idempotency.** `id` (`dr_<uuidv7>`) is the durable key.
`idempotency_key` enforces **at most one open request per condition**: a
producer that re-detects the same blocker (e.g. the fleet is still exhausted on
the next scan) **updates** the open request in place — it does not spawn a
duplicate. Resolution is a compare-and-set on `lifecycle.state`
(`open|acknowledged → resolved`); applying the same resolve twice is a no-op.

**Expiry sweep.** Each request declares `expires_at` and a `default_action`. A
sweep — piggybacking the scheduler's existing periodic scan (the same loop that
runs stuck-epic detection and the survival sweep) — transitions expired `open`
requests to `expired`, applying `default_action` (which may be `expire_noop`).
The sweep is idempotent and is itself the single writer, so expiry cannot race
a concurrent resolve (the CAS loses gracefully). No request lingers forever;
none silently mutates the fleet without a declared default. A non-noop
default's verb runs after the expiry transition is already committed (so a
slow or unreachable verb never holds the store's lock, unlike Resolve's
in-critical-section verb); if that verb fails, the failure is not discarded —
it is recorded as its own `expire_verb_failed` journal entry (id, applied
option, error text) and joined into the sweep's returned error, so a caller
that checks that error surfaces it (#1450).

### D — Resolution semantics: one queue, many mirrors

The single writer + `.nightgauge/attention/` **is** the queue. Every surface
renders a **mirror** and every resolve converges on the one writer:

- **Resolve anywhere, disappears everywhere.** A resolve carries
  `(id, option_id, actor, steer_text?)`. The writer validates and applies it
  once (CAS), executes the option's verb, and the state change propagates to
  every mirror — the IPC push updates the VSCode tree, the SSE push
  (Decision E) updates the dashboard, and a future Discord message edits to
  "resolved by @octocat." The card vanishes from all surfaces.
- **Idempotent + deduped.** Request creation dedupes on `idempotency_key`;
  resolution dedupes on `id` + terminal-state CAS. A replayed resolve (e.g. a
  `PendingCommand` redelivered after a reconnect) is a safe no-op, exactly as
  ADR-013/014 make trace application idempotent on `(run_id, producer, seq)`.
- **Expiring with declared defaults.** Unresolved requests expire per Decision
  C. Expiry is a first-class terminal state, audited like a resolution.

### E — The Surface contract

Every surface implements one interface; new surfaces plug in with **zero
pipeline refactor** because the pipeline knows only the contract, never a
surface:

```
Surface {
  list(filter)     -> DecisionRequest[]     // open (and optionally recent) requests
  subscribe(onEvent) -> Disposable          // push: created | updated | resolved | expired
                                            //       | refreshed | auto_resolved (M)
  resolve(id, option_id, actor, steer_text?) -> Result  // the LIFECYCLE mutation
  raise(producer, scope)                    -> Outcome  // OPTIONAL: report a condition (#305)
}
```

**TWO mutations, not one — amended by #305.** `resolve` is still the only way
to move a request through its lifecycle, and it still terminates at the single
Go writer (Decision C). What #305 adds is the ability for a surface to report
that a CONDITION happened, which creates a record. The original contract had
exactly one mutation because every producer lived in-process; a surface that
runs the pipeline itself (the extension operating mode) is also a producer, and
without `raise` a headless run could observe a budget-ceiling stop and produce
no card by construction.

The zero-refactor property survives because `raise` is deliberately **not** the
producer API: it takes a closed producer id plus typed scalars, never a
`DecisionRequest`, never options, never a verb. The daemon builds the card with
the same in-process builder the Go producer uses. A surface therefore still
cannot DESCRIBE a card — it can only say which of a fixed set of conditions it
saw. `raise` is optional: a surface that only displays and resolves (Discord,
the dashboard) implements the first three and is unaffected. See §N for the
security boundary this shape draws and what it does and does not guarantee.

Binding per surface:

- **VSCode extension (IPC).** New `//ipc:method` registrations on
  `internal/ipc/server.go` (structs in `internal/ipc/protocol.go`):
  `attention.list`, `attention.resolve`, `attention.acknowledge`, and — added
  by #305 — `attention.raise`, the surface's binding for the optional `raise`
  above (`attention.mute`/`attention.unmute`/`attention.sweep` are operator
  affordances over the same store, not part of the Surface contract); live
  updates ride the existing Go→TS event push (the newline-delimited
  `on("attention.event")` channel `IpcClientBase` already dispatches, the same
  channel that streams pipeline progress). They enter the typed client via the
  mandatory `make generate-ipc-client` step →
  `packages/nightgauge/src/services/IpcClient.generated.ts`. The UI is a
  new `nightgauge.attentionView` (contributed in `package.json`
  `contributes.views`, constructed with `createTreeView` in
  `packages/nightgauge/src/bootstrap/services.ts`) backed by a new
  `AttentionTreeProvider.ts` alongside the existing providers in
  `packages/nightgauge/src/views/` — the live-updating
  `WorkflowTreeProvider` is the closest model. A count badge via the
  `TreeView.badge` API, toasts via `NotificationService`, and actions via
  `showQuickPick` (options) + `showInputBox` (steer).
- **Standalone CLI (workspace-scoped Unix socket — #263).** A terminal
  `nightgauge` process has no access to the VSCode extension's private stdio
  pipe, so `nightgauge serve` additionally listens on a workspace-scoped Unix
  socket (`.nightgauge/daemon.sock`, mode `0600`) alongside its stdio loop
  (`internal/ipc/socket.go` `ListenSocket`), reusing the same
  `Request`/`Response` envelope and method table — it is the same single
  writer, a second entry point, not a second store. `attention resolve` (and
  `show`'s executability check) dials that socket with a short timeout via a
  minimal one-shot client (`internal/ipc/client.go` `DialClient`); when
  reachable, the call routes through the daemon's full `Server.ExecuteVerb`
  (every registered verb, matching the VSCode extension's path exactly). When
  unreachable, `resolve` falls back to the CLI's local `cliVerbExecutor`,
  which executes only the file-based subset (`noop`, `budget.raiseCeiling`,
  `run.retryWithEscalation`, `providerKey.choose` and the doctor verbs, see
  `internal/attention.IsCLIExecutableVerb`) and
  fails every other verb with a non-retryable, actionable error rather than
  the misleading "requires the daemon" message that previously fired
  unconditionally. No push/subscribe traffic rides this socket — it is
  request/response only, matching the CLI's one-shot invocation; live updates
  stay stdio/extension-only. Windows is unsupported (`net.Listen("unix", ...)`
  is POSIX-only) and falls back to the pre-#263 "no daemon reachable" path,
  which is not a regression.
- **Dashboard (platform API + SSE push).** Contract-level endpoints the hosted
  platform implements:

  | Endpoint                         | Purpose                                                        |
  | -------------------------------- | -------------------------------------------------------------- |
  | `GET /v1/attention`              | List open (and recently resolved) requests for the workspace.  |
  | `GET /v1/attention/:id`          | Fetch one request (card detail + history).                     |
  | `POST /v1/attention/:id/resolve` | Resolve: `{ option_id, steer_text? }`. Validated (Decision J). |

  Live push **reuses the ADR-014 SSE pattern**, but on an **account/workspace**
  stream rather than a run stream (a DecisionRequest can outlive or precede any
  single run — e.g. work exhaustion). A new event type `attention.event`
  carries `{ action, request }`. Resolution does **not** mutate the local
  pipeline directly: it rides the existing agent-command envelope. The platform
  publishes a resolve `PendingCommand` on the agent command stream
  (`GET /v1/agents/{agentId}/commands`, consumed by
  `AgentCommandStreamService` via a new `CommandHandler`); the single writer
  executes it and acknowledges via `agent.acknowledgeCommand`
  (`POST /v1/agents/{agentId}/commands/{id}/ack`). This is the same
  dashboard-trigger→`remoteRunId` ack path (#3557/#3551) the `TriggerCommandHandler`
  already proves, generalized from one command to the whole verb registry.
  The platform authenticates with the existing `pipelineAuth` (a JWT
  `NIGHTGAUGE_API_KEY` or the license key), scoped per account/workspace via
  the `agentId` (Decision J).

- **Future two-way Discord bot (interactions endpoint) — E2, designed here.**
  Discord button presses arrive at an interactions webhook; the bot maps a
  button `custom_id` → `(request_id, option_id)` and calls the **same**
  `POST /v1/attention/:id/resolve`. The one-way `internal/notify` `PostEmbeds`
  becomes the _notify_ half; the interactions endpoint is the _receive_ half.
  **Zero pipeline refactor**: the bot is just another `resolve` client. This
  drives the schema — options carry a short `label` and stable `id` precisely
  so a Discord button can render and round-trip them.
- **Mattermost (deprioritized).** The slash/outgoing bridge
  ([../MATTERMOST_INTEGRATION.md](../MATTERMOST_INTEGRATION.md)) satisfies the
  same `resolve` contract; it is not designed around here.

### F — The producer contract and the initial eight producers

A **producer** is any component that raises a DecisionRequest. The contract:
_at the trigger point, instead of (or in addition to) a one-way notify, call
the in-process `Store.Raise(request)` with a stable `idempotency_key`, a
declared `default_action`/`expires_at`, and options bound to registry verbs._
Producers never write `.nightgauge/attention/` directly — `Store.Raise` is the
single writer.

> **`Store.Raise` and the `attention.raise` IPC verb are different things, and
> the difference is the security boundary (#305).** The sentence above is the
> IN-PROCESS producer API: a Go component that already runs inside the single
> writer hands it a whole `DecisionRequest`, options and all, because it IS the
> pipeline. `attention.raise` is the **IPC verb a SURFACE calls** (§E), and it
> deliberately refuses that signature — a closed producer id plus typed
> scalars, no request, no options, no verbs, no monetary figures. A card's
> options are EXECUTED by the daemon on resolve, so a wire-level API shaped
> like the producer API would let any caller mint a legitimate-looking card
> offering an arbitrary registered operation. When you are implementing a NEW
> PRODUCER, the paragraph above applies. When you are implementing a NEW
> SURFACE, §E and §N apply. The two share a name and nothing else.

| #   | Producer                   | Trigger point (file · condition)                                                                                                                               | kind            | Options → verbs                                                                                | Default / expiry                    |
| --- | -------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------- | --------------- | ---------------------------------------------------------------------------------------------- | ----------------------------------- |
| 1   | Work exhaustion            | `autonomous.go` `runCycle` idle branch (`remaining==0 && runningCount==0`) + `prioritize` `bump(reason)` skip-tally · nothing dispatchable                     | `choose`        | promote (`project.syncStatus`→ready + `autonomous.rescan`) · leave                             | leave · 24h                         |
| 2   | Owner-action handoff       | `autonomous.go` `prioritize` `excludedLabelMatch` vs `DefaultExcludeLabels="owner-action"` (`config.go`, #317) · silent human-only skip                        | `handoff`       | mark-done & requeue-dependents (`issue.close` + `autonomous.complete`) · snooze                | none (needs a human) · 7d           |
| 3   | Cascade pause              | `autonomous.go` `onPipelineComplete` → `cascade_tracker.go` `RecordFailure` → `Status="safety_tripped"` · N failures in window                                 | `resume`        | resume (`autonomous.resume`) · keep-paused · open-triage                                       | keep-paused · none                  |
| 4   | Budget ceiling hit         | `budget_enforcer.go` `CheckPipelineBudget` → scheduler gate → `failure_handler.go` `TerminalKindBudgetExceeded` · over ceiling                                 | `approve`       | raise-to-$X (`budget.raiseCeiling`) · halt (terminal)                                          | halt · 1h                           |
| 5   | blockedBy deferral         | `autonomous.go` `prioritize` `bump("blocked-by-dep")` / `onPipelineComplete` `TerminalKindBlockedDependency` (#305/#310)                                       | `choose`        | remove-stale-edge (`issue.removeBlockedBy`) · reorder (`queue.add`) · leave                    | leave · 72h                         |
| 6   | Branch-protection block    | `stages/prmerge.go` `Decide`→`PathPunt`; taxonomy `CatRulesetBlocked` (`taxonomy.go`, `Escalate:true`); [PR merge](../PR_MERGE_STAGE.md)                       | `unblock`       | open-PR (link, human fixes) · retry-after-fix (`autonomous.clearIssueFailures` + `rescan`)     | none (needs a human) · 48h          |
| 7   | Definitive auth failure    | `identity_preflight.go` `CheckIdentity` (fail-closed) / taxonomy `CatPermission` (401/403); [doctor](../DOCTOR.md)                                             | `provide_input` | login-and-retry (guidance + `autonomous.clearIssueFailures`) · halt                            | halt · 12h                          |
| 8   | Watchdog / health findings | `autonomous_stuck_epic.go` `surfaceStuckEpics`; TS stall detector → `stall_recovery.go` `ClassifyStallSignal`; [health](../HEALTH_MONITORING.md) · stage quiet | `choose`        | wait · kill+retry (`pipeline.stop` + `queue.add`) · escalate-model (`run.retryWithEscalation`) | wait (bounded), then escalate · 30m |
| 11  | Unexercised deliverable    | `gates/feature_validate_gate.go` `markUnexercisedDeliverable` → `scheduler.go` post-gate · run introduced test files no executed tier could run (#152)         | `approve`       | acknowledged (noop) · will-verify (noop)                                                       | noop · 72h                          |
| 12  | Abandoned dispatch (Stop)  | `ConcurrentPipelineManager.forceClearStuckSlots` via `attention.raise` · a slot the abort deadline gave up on after an operator Stop (#305/#307)               | `approve`       | acknowledged (noop) · will-inspect (noop)                                                      | noop · 48h                          |

Each producer replaces a dead-end that is today silent or one-way. Producers
2 and 8 are the direct fixes for the motivating incidents (the invisible
owner-action skip; the 19-minute quiet stage). Producers 4 and 8 are the ones
that require the two E1 verbs from Decision B.

**Producer 12 is extension-only, `fyi`, and deliberately offers no remedy.**
There is no Go force-clear funnel — the scheduler's terminal defer runs in the
same goroutine as its stage loop, so nothing else can declare a run abandoned
while that defer is still owed. On the extension path,
`forceClearStuckSlots` is reached only from `abortAll`'s abort deadline, and
`abortAll` only from Stop / Abort / `deactivate()`, so **every** card it raises
follows an operator's own Stop. The card carries a closed `situation` enum —
`reservation-never-started` (no stage ran, no worktree work to rescue, nothing
stale), `slot-worktree-preserved` (the worktree may hold uncommitted work and
Go-side run state may be stale), or `claim-taken-then-wedged` (the one arm
where something is still held: the scheduler seat was never released) — and the
builder emits per-situation prose so each body states only what is true for its
arm. The enum selects prose only (key, kind, severity, options, and expiry are
identical across arms); an unknown value is rejected, never defaulted. A
`blocking_run` `unblock` with a "Retry" primary (its first cut) told the
operator to undo their own Stop and routed to alerting per Decision I while
nothing was blocked.

Producer numbers are global across this section and its
[repo-scoped companion](#producers-9-and-10): 9 and 10 are repo/sweep-scoped, 11
is unexercised deliverable, 12 is above. Reusing a number splits one identity
across two producers depending on which file a reader opens.

**The tables above are the whole registry of NUMBERS, not of producers.**
`internal/orchestrator/attention_wiring.go` implements several producers these
tables do not enumerate (the terminal-failure halt, the architecture-approval
gate, the branch-fork probe, the unverified-deliverable streak). Their section
headers are labelled `Producer (unnumbered): <name>` — a producer the registry
does not number carries no number rather than a plausible-looking one, because
a fabricated number is exactly the split-identity this invariant forbids.
`TestProducerLabelsMatchTheADRNumbering` (internal/orchestrator) reads this
file and fails on either violation: a number that is not in a table above, or
one used twice. Round 3 declared this invariant in prose and left four headers
breaking it, which is why it is now mechanical.

### G — Free-text steer becomes pinned next-stage context

Steer is the **only** open-ended input, and it becomes _context, never a
command_ (Decision J). It rides the existing feedback-context path (ADR 004),
so the Action Center adds no new context channel:

1. On resolve with `steer_text`, the single writer appends it to the target
   issue's `.nightgauge/pipeline/feedback-{N}.json` (read-merge-write, the same
   carrier stall recovery and `writePrMergeRetryFeedback` use), as a new
   `OPERATOR_STEER` signal: `severity: "warning"`, `backtrack_target_stage:
null`, the operator text in `rationale`, and an operator-origin marker (the
   analogue of `stallRecoveryRationalePrefix`) so audits distinguish operator
   steering from agent- and scheduler-synthesized signals.
2. Because it is `warning`, not `blocking`, `RetryEngine.EvaluateBacktrack`
   (`internal/orchestrator/retry_engine.go`, which acts only on `blocking`
   signals with a non-empty target) **ignores it** — the steer is pure context
   and never triggers a rewind. The next stage's skill feedback-intake reads it
   verbatim (`skills/nightgauge-feature-planning/_includes/feedback-and-context.md`,
   `skills/nightgauge-feature-dev/_includes/context-and-feedback-intake.md`),
   pinning it as background the stage must honor. This mirrors the existing
   `PR_MERGE_RETRY` precedent, which already carries free text into a stage
   retry as warning-severity context.
3. Schema: add `OPERATOR_STEER` to the closed `signal_type` enum in
   `packages/nightgauge-sdk/src/context/schemas/feedback.ts` and the mirrored
   Go `FeedbackSignal` in `internal/orchestrator/retry_engine.go`. The file is
   transient (cleaned up at `/pr-merge`), which is correct for a per-run steer.

See [../CONTEXT_ARCHITECTURE.md](../CONTEXT_ARCHITECTURE.md) and
[../FEEDBACK_LOOPS.md](../FEEDBACK_LOOPS.md) for the stage-to-stage handoff this
reuses.

### H — Audit integration (trace + run history)

Every terminal transition is recorded in **three** places, none duplicating the
others:

- **The ADR-013 decision trace** gains one additive kind,
  `decision_request` (payload: `id`, `kind`, `producer`, resolution
  `option_id`/`actor`/`note` or expiry, and the originating `trace_ref.seq`).
  Emitted to `.nightgauge/pipeline/trace/<run_id>.jsonl` for run-scoped
  requests, it closes the loop: the node that _raised_ the request and the node
  that _records its resolution_ are joined by `id`. New kind ⇒ no
  `schema_version` bump (ADR-013 forward-compat rule).
- **The run history record** (`internal/state`, the V3 RunRecord joined by
  `run_id`) carries the resolution so a completed run answers "who unblocked
  this, when, why" without reading the attention store.
- **The attention journal** (`journal.jsonl`, Decision C) is the store's own
  durable audit, independent of run retention, for 30 days after a card ends
  (compacted with the card, #3842).

Fleet-scoped requests (no `run_id`, e.g. work exhaustion) skip the run-trace
leg and are audited via the journal alone. Payload hygiene follows ADR-013: no
secrets, tokens, or raw logs — decision context only.

### I — Dashboard alerting model, card anatomy, and mockups

**Alerting a logged-in user.** The dashboard subscribes to the workspace
`attention.event` SSE stream (Decision E). On a new request:

- **`blocking_fleet`** → immediate toast + inbox badge increment + optional
  sound; the fleet is stopped, so it is interrupt-worthy.
- **`blocking_run`** → inbox badge + a subtle in-app toast; one run waits.
- **`fyi`** → badge only; no interruption.

The badge shows the unread count; `acknowledge` (Decision A) clears it without
resolving. **Web push** (browser notifications when the tab is closed) is a
later phase, not E1 — the live in-app path lands first. Time-to-decision (the
gap between `created_at` and the terminal state) is recorded per request for a
"decision latency" metric.

**Card anatomy** — what / why / cost / context / options / steer / history:

```
┌─ ⛔ Fleet stopped — cascade circuit breaker tripped ──────── 4m ago ─┐
│ WHY   6 pipeline failures in 10 min across octocat/acme-web,        │
│       octocat/acme-api → safety:circuit-breaker. Manual triage.     │
│ WHERE octocat/acme-web · run 0c1f… · cost so far $4.10  [trace ↗]   │
│                                                                     │
│  [ Resume fleet ]   [ Keep paused ]   [ Open triage ↗ ]             │
│                                                                     │
│  ▸ Steer (optional): ______________________________________        │
│    "skip acme-web this wave, it's a flaky test"                     │
│                                                                     │
│  history: raised by cascade-breaker · default: keep-paused in 0m    │
└─────────────────────────────────────────────────────────────────────┘
```

**Inbox layout** — a day-view worth living in; severity rail on the left,
most-severe-then-newest first, resolved items collapse to a thin audit strip:

```
  ATTENTION  (3)                                         ◍ live   ⟳ 2s ago
  ────────────────────────────────────────────────────────────────────────
  ┃⛔  Fleet stopped — cascade breaker tripped          octocat/acme-web  4m
  ┃⚠  Budget ceiling hit — $12.00 of $12.00            octocat/acme-api  9m
  ┃●  owner-action: Cloudflare DNS checklist           octocat/acme-web  1h
  ────────────────────────────────────────────────────────────────────────
  resolved today (7)  ·  median time-to-decision 3m12s          [ show ▾ ]
```

Empty state (the goal, most of the day):

```
                          ✓  All clear
             No decisions pending. The fleet is steering itself.
                    Last decision resolved 41m ago.
```

**VSCode tree section** — the same queue, mirrored into the sidebar; a badge on
the view container, quick-pick on click:

```
  NIGHTGAUGE: ATTENTION                                    3 ⬤
  ▾ Blocking the fleet (1)
      ⛔ Fleet stopped — cascade breaker tripped        acme-web
  ▾ Blocking a run (1)
      ⚠  Budget ceiling hit — $12.00                    acme-api
  ▾ FYI (1)
      ●  owner-action: Cloudflare DNS checklist         acme-web
  ─────────────────────────────────────────────────────────────
  ✓ all clear when empty
```

One band per severity, most urgent first, labelled by meaning (ADR-009
Decision 5, #1583); an empty band is hidden.

Beauty is a requirement, not decoration: the severity rail gives instant
triage, the empty state is the reward, and the same three primitives (badge,
card, steer box) render identically across dashboard and extension because they
read the same queue.

### J — Security

Following [../../standards/security.md](../../standards/security.md):

- **Options are commands — validate the option, not the prose.** A resolve
  names an `option_id`. The platform validates it against the request's declared
  `options[]` **server-side** and the surface validates **client-side**; the
  single Go writer **re-validates** against the persisted request _and_ against
  the verb registry before executing (defense in depth). A resolve naming an
  unknown option, or an option whose verb is not registered, is **rejected** —
  a surface can never conjure a verb or arg the producer did not declare.
- **Steer text is context, never shell.** It is written to a JSON
  feedback-context record and injected as prompt context (Decision G); it never
  reaches a shell, is never interpolated into a command string, and passes
  through the existing prompt-injection sanitization layer as untrusted input.
- **Auth scoping per account/workspace.** The platform API authenticates with
  the existing `pipelineAuth` license auth; a user may list/resolve only
  requests for workspaces they are authorized on, checked on **every** request
  (not just at list time). Authorization failures are logged; the actor is
  recorded on every resolution for audit.
- **No secrets in requests.** `context`, `body`, and payloads carry decision
  context only — no tokens, credentials, or raw logs (ADR-013 payload hygiene).
- **Error hygiene.** Resolution failures return a generic client error; details
  are logged internally, never surfaced to the card.

### K — Non-goals for E1 (designed-for, not built)

- **Discord / Mattermost implementations.** The interactions endpoint (E2) and
  the Mattermost bridge are designed to fit the Surface contract (Decision E)
  but are not built in E1.
- **Flutter push + action sheet (E3).** The same platform API serves it later.
- **Monitoring-agent auto-resolution (E4).** The health/monitoring layer filing
  DecisionRequests and, where confident, auto-resolving them is a producer
  role designed-for here (Decision F, producer 8) but not automated in E1.

E1 delivers exactly two surfaces — the VSCode Action Center tree and the
dashboard Attention inbox — over one local-first queue.

---

## Amendment: repo-scoped attention (epic #88, 2026-07-25)

Every producer in Decision F fires from inside a run. That was not noticed as a
limitation because each one describes a condition a run creates. But the
conditions that block the most work exist **when nothing is running at all**: a
red required check on the default branch blocks every open PR simultaneously,
and a green PR waiting on a reviewer is finished work that no run will ever
revisit.

On 2026-07-25 both went unobserved in this repository long enough to cost real
work. A red required check on `main` was rediscovered independently by two
actors who each authored the same fix; the duplicate surfaced only after both
were complete. Separately, a PR passed all thirteen checks and then sat on
`REVIEW_REQUIRED` with no signal on any surface. The store had been shipped for
months and `.nightgauge/attention/` did not exist in the repository — not empty,
absent. No DecisionRequest had ever been raised, because nothing had ever asked
the question outside a run.

The gap was never the schema. `context.repo` was already required and
`context.run_id` already optional, so a repo-scoped request was representable
from the day the store shipped. What was missing was an **evaluation loop**.

### L — The sweep: an evaluation loop with no run in flight

A **sweep** asks every registered repo-scoped producer "is this repo blocked
right now?" and reconciles the answers against the store. It is the second
writer path into `.nightgauge/attention/`, and it obeys the same single-writer
rule as Decision C — the sweeper runs _inside_ the authoritative writer
process, never alongside it.

**Reconcile, not append.** This is the whole of the design. A sweep is a diff
against the open requests for that repo:

- **newly true** → raise (`created`)
- **still true, materially unchanged** → refresh content in place
  (`refreshed`, non-alerting)
- **still true, materially changed** → update and re-alert (`updated`)
- **no longer true** → retract (`auto_resolved`)

Appending instead would produce one duplicate card per sweep; raising once and
never retracting would produce cards that outlive the problems they describe.
Both end identically — operators stop reading the inbox — so the reconciliation
is not an optimization, it is the reason the feature can exist at all.

**Not a daemon.** A sweep is cheap, idempotent, and safe to run redundantly, so
it is invoked rather than scheduled: on extension activation, on a repository or
Action Center refresh, on a conservative timer, and after any run terminates. A
long-lived process is a larger commitment than the problem warrants and
complicates the local-first story.

**Degradation is deliberately asymmetric.** A producer that returns an error is
dropped from the reconciliation input, so _its_ cards are left untouched rather
than retracted. But an auth, permission, rate-limit, or deadline failure skips
the **entire** sweep, because no producer can be trusted to have observed
anything and a partial view must never drive an auto-resolve. The distinction
is drawn by `errors.Is` against the `forge` sentinels, which is why adapters
must translate transport failures into them: an unclassified 401 reads as one
producer having a bad day, and every _other_ producer's empty result is then
trusted as evidence that its condition cleared.

This is the load-bearing invariant of the whole amendment. **An empty result
from a producer is a positive assertion that the condition is false.** A
producer that cannot look must return an error, never an empty slice.

**Forge-neutral.** Producers receive a `forge.ForgeClient`, never a GitHub
client, so the same producer runs unchanged against another forge.

### M — Standing-condition semantics

A run-scoped producer fires on a **transition**: the condition is observed once
and the run moves on. A repo-scoped condition is different in kind — a red
`main` is still red on the next sweep, and the one after that. Applying event
semantics to a standing condition is what produces either a duplicate per sweep
or a card that outlives its problem.

- **Sticky identity.** A condition maps to a stable
  `(producer, idempotency_key)` derived from _what the condition is_ — the check
  name, the PR number — never from when it was observed. Re-observation updates
  the existing request in place.

- **Fingerprint = material state.** `fingerprint` carries which required checks
  are failing, which merge blocker applies. Never a timestamp, elapsed duration,
  or counter that moves on its own. Two observations with equal fingerprints are
  the same condition: the card's content refreshes without re-alerting. A
  changed fingerprint is a genuine transition and does alert. A standing request
  without a fingerprint is rejected at the boundary rather than allowed to
  degrade into re-alerting every sweep.

- **`auto_resolved` is terminal and distinct from `resolved`.** A card the
  system withdrew because the problem fixed itself is a different fact from a
  card someone acted on, and the audit trail has to be able to tell them apart —
  otherwise a scorecard counting "decisions made" silently counts problems that
  resolved themselves. This adds a fourth terminal state to the Decision A
  lifecycle:

  ```
  open → acknowledged → resolved | expired | auto_resolved
  ```

- **Mute until changed.** A mute pins the fingerprint it was applied at, not a
  timer. It survives every re-observation of that condition and drops the moment
  the condition itself changes. An operator who knows `main` is red because they
  are fixing it is not told again — but _is_ told when a second check starts
  failing. Muting is not resolving: the card stays in the inbox at its severity.

- **A human resolution suppresses re-raise until the fingerprint moves.**
  Without this, dismissing a card for a condition that is still true hands it
  straight back on the next sweep. An `auto_resolved` predecessor never
  suppresses — a condition that cleared and came back is news.

- **Expiry is refreshed on every observation.** A standing request cannot age
  out from under a condition that is still true, so expiry only ever fires for a
  producer that stopped being evaluated at all — which is exactly the stale-card
  case expiry exists to catch.

- **An expired card is revived, never duplicated** (#108). Sticky identity holds
  across expiry, not only while a card is open: re-raising a key whose previous
  card expired reopens that record under its original id. Expiry is the one
  terminal state that records no decision — it fires because nobody looked — so
  a re-observation is the same card returning. Minting a fresh id per TTL window
  makes the card count track the number of windows instead of the number of
  problems, which is the same inbox-destroying outcome as appending per sweep. A
  `resolved` or `auto_resolved` predecessor is a closed chapter and does not
  revive.

- **Standing is a property of the trigger site, not of the file it lives in.**
  Decision F's producers 1, 2 and 8 (work exhaustion, owner-action handoff,
  stuck-epic watchdog) fire from the scheduler loop, but that loop re-evaluates
  their whole condition set on every cycle — so they are standing, and carry a
  fingerprint, the declared standing expiry, and an auto-resolve pass over the
  keys the cycle did not observe. The declared TTLs in the Decision F table
  applied to them as events; a standing card's lifetime is set by its condition,
  and expiry is only the safety net for a producer that stopped running.

**Acknowledge and mute are lifecycle operations, not registry verbs.** Resolving
is terminal (Decision D), so binding mute to an option would end a card whose
condition is still true. They ship as `attention ack|mute|unmute` and as
`attention.mute` / `attention.unmute` IPC methods, outside the verb registry.

### The producer extension point

Adding a repo-scoped producer requires no change to the sweep. A producer is
anything that can answer the question:

```go
type Producer interface {
    // Name is the stable producer id stamped on every request it raises. It is
    // half of the sticky (producer, idempotency_key) identity, so it must never
    // change once shipped.
    Name() string

    // Evaluate returns one DecisionRequest per condition that is CURRENTLY
    // true — each with a stable IdempotencyKey and a Fingerprint derived from
    // what the condition IS, never from when it was observed.
    Evaluate(ctx context.Context, in Input) ([]attention.DecisionRequest, error)
}
```

Register from an `init()` so a producer is one self-contained file. The full
authoring contract, including the invariants a producer must not violate, is
in [../ATTENTION_PRODUCERS.md](../ATTENTION_PRODUCERS.md).

### Producers 9 and 10

| #   | Producer                | Observes                                         | kind                | Severity         |
| --- | ----------------------- | ------------------------------------------------ | ------------------- | ---------------- |
| 9   | `default-branch-health` | A required check failing on the default branch   | `unblock`           | `blocking_fleet` |
| 10  | `human-gate`            | An open PR that is green and blocked on a person | `approve`/`unblock` | `blocking_run`   |

Producer 9 is `blocking_fleet` because nothing can land until it clears —
that is the definition, and the reason it is one card rather than one per
stalled run. Producer 10 is `blocking_run`: one unit of work is stalled while
the repo keeps shipping everything else.

**Neither ships a repair affordance, on purpose.** No verb in the registry can
fix a red `main` or approve a PR, and Decision B forbids inventing one. An
option implying otherwise is worse than no option — the operator clicks it,
nothing changes, and the next card they see is one they have already learned to
distrust. Each carries a single `noop` dismiss plus a `context.url` the surface
renders as a real affordance.

Producer 10 defers to producer 6 (`branch-protection`) via `context.pr`: the
same blocked PR seen from a run and from a repo scan is one fact, and the
operator gets one card. Above a configured cap, producer 10 collapses its
individual cards into one aggregate — thirty stale green PRs is a backlog
problem, not thirty decisions.

---

## Amendment: the `attention.raise` trust boundary (#305, 2026-08)

### N — What the raise verb guarantees, and inside what

`attention.raise` (§E) is the first IPC verb whose effect an operator can turn
into a **privileged write** with one click: the budget-ceiling card's primary
option persists a runtime ceiling override that
`orchestrator.PipelineBudgetCeilingUSD` folds in as `max(config, override)`.
That makes the boundary worth stating exactly, because two rounds of review
found it stated too broadly.

**What the daemon socket trusts (pre-existing, not introduced here).** The
workspace-scoped Unix socket (§E, #263) is a **trusted-operator channel**. Every
verb that was already on it — `pipeline.notifyStageTransition`, `queue.*`,
`autonomous.*`, `workspace.setRoot` — accepts caller data unauthenticated, and
several mutate real state. A hostile local process is out of scope for the
socket as a whole; putting an identity on it is the **#370 identity rework**,
tracked there rather than here. Reviews of the form "a socket caller can poison
a bookkeeping verb" describe that pre-existing surface.

> **Amended by [ADR 017](017-runtime-identity-keying.md) (#370).** #370 gives
> the socket a **run identity**, not **authentication**, and the two halves of
> this residual separate along exactly that line. See the amendment under
> "Residual exposure" below.
>
> **Further amended by #378 (ADR 017 R-2).** The socket is now authenticated by
> peer credential: a connection whose uid is not the daemon's own is refused
> before the request is read, so "a hostile local process is out of scope"
> narrows to **a hostile process running as the operator's own uid**. Every verb
> listed above is still unauthenticated _within_ that boundary — the check is at
> the transport, not per verb — so reviews of the form "a same-uid caller can
> poison a bookkeeping verb" still describe a real, accepted surface. A caller
> running as a different user no longer reaches those verbs at all.

**What `attention.raise` guarantees inside that model.** Three properties, none
of which depend on the socket being authenticated:

1. **A card's remedy VALUE arguments derive only from daemon-booked state.** No
   monetary field exists on `AttentionRaiseParams`. The enforced ceiling is read
   in-process (`PipelineBudgetCeilingUSD`, the same read the scheduler does) and
   the spend comes from the run's own recorded `RuntimeState`. A caller reports
   that a condition happened; it cannot say what the condition cost. Card
   IDENTITY fields (repo, issue, PR number) are caller-supplied addressing and
   DO flow into remedy arguments as the target key (e.g.
   `autonomous.clearIssueFailures` receives `repo#issue` from the raise): the
   repo is bounded by the workspace registry check, the issue/PR numbers are
   not corroborated against existence. That residual — a remedy addressed to an
   issue the daemon has never seen — is accepted within the trust model and
   listed under residual exposure below.
2. **The raise path cannot MINT or INFLATE the state it is corroborated
   against.** This is the property round 3 missed: deriving the number
   "daemon-side" is worthless if one call can create the daemon-side record.
   `pipeline.notifyStageTransition` creates a runtime entry when none exists, so
   a single `{status:"complete", costUsd:1e6}` minted a $1e6 run and the next
   raise built a $1.5M `budget.raiseCeiling` option from it. Corroboration now
   reads **only records produced by the normal run flow**: the record's repo
   must EQUAL the raise's repo (an empty one corroborates nothing — the same
   call #307 made when it refused to persist an unattributed runtime), and the
   figure is summed over completed stages the daemon watched BEGIN, identified
   by the `StartedAt` stamp only a `running` transition's `BeginStage` writes.
   A created-on-miss terminal transition books a stage with a zero `StartedAt`
   and corroborates nothing. When corroboration fails the card is still raised —
   silence would reintroduce the gap #305 closes — but WITHOUT the
   raise-and-retry option.
3. **A raise can never take a remedy off an open card.** One idempotency key
   carries both the corroborated and uncorroborated budget-ceiling shapes, and
   the Go scheduler and the IPC verb dedup onto the same record, so
   last-writer-wins let a weaker observation silently strip a working
   `budget.raiseCeiling` option off a card the scheduler had raised.
   `Store.Raise` now keeps the stronger record and reports `refreshed`.

Two supporting constraints: the producer id is a **closed allowlist**, so the
verb can never offer an operation its producers do not declare; and the repo
must resolve in the daemon's own repo registry, which bounds card injection to
repos this workspace runs.

**Residual exposure, stated rather than implied.** A caller willing to spend two
calls (`running`, then `complete`) can still book a stage and be corroborated
for its amount. That is the telemetry-forgery surface of
`notifyStageTransition` itself — present before #305 and unchanged by it, and
owned by #370, not by the raise verb.

> **Amended by [ADR 017](017-runtime-identity-keying.md) (#370).** The sentence
> above originally read "closed by giving the socket an identity (#370)". A run
> identity closes only **half** of this, and the halves are worth naming
> separately:
>
> - **Addressing — closed by #370.** Every `pipeline.*` call must now carry a
>   `runId` the caller minted itself, validated at the wire boundary, and the
>   snapshot filename carries it too. A caller can no longer address, mutate,
>   terminate or delete the state of a run it did not start — which is what made
>   `notifyStageTransition`'s create-on-miss usable against someone else's run.
>   The one new destructive-shaped verb, `pipeline.abandonRun`, corroborates
>   `runId` + `repo` + `issueNumber` against the run it resolves, never creates a
>   target, and closes a **dispatch** rather than a run, so at worst it emits an
>   early `pipeline_done` that the run's own completion supersedes.
> - **Forgery — NOT closed by #370.** A writer that can reach the socket can
>   still mint an id of its own and drive a wholly fabricated run with two calls
>   (`running`, then `complete`), then be corroborated for its amount. Nothing
>   in an identity scheme distinguishes a self-minted real run from a
>   self-minted fake one. The mitigations remain the ones stated here: exact
>   repo match, real progression, the closed producer allowlist, and the
>   workspace repo registry.
>
> Closing the forgery half requires **authenticating** the socket, which ADR 017
> declines explicitly (its residual risk R-2) and files as the named successor
> at merge. Until then this paragraph, not #370, is the accurate statement of
> the exposure.

The
offer's MAGNITUDE is likewise still unbounded: `ProposedCeilingUSD` returns
`max(enforced, spent) * 1.5` with no cap, so a large corroborated spend yields a
proportionally large proposal. Clamping the offer against the CONFIGURED
ceiling (never against `PipelineBudgetCeilingUSD`, which already folds the
override in and would therefore ratchet) is the next tightening and is not done
here. Issue numbers are validated as positive but not as existing, so the
per-`(producer, repo, issue)` dedup key is still unbounded in the issue
dimension.

## Amendment: the relay's addressing is under-specified (#1421, 2026-09-04)

Decision E specifies the relay — the platform validates an option server-side
and relays an `attention_resolve` command to "the originating agent" — but
never says what an agent _is_. It turns out to be a machine: registration
upserts on `machine_id`, so every workspace daemon on one host shares a single
agent row and a single command channel, while the store each daemon resolves
against is per workspace. A relayed resolve can therefore reach a daemon that
does not hold the card.

[ADR-019](019-relayed-resolve-routing.md) records what follows from that: the
non-owning daemon classifies and contains the misroute rather than resolving
across roots or declining the ack, and per-workspace agent identity is deferred
to a platform-side change. Decision E's "the originating agent" should be read
as "the originating **machine**" until that lands.

It landed on 2026-10-12 (ADR-019 § Amendment): a daemon registers under its
workspace's key, so the originating agent is the originating **workspace's**
daemon, and a relayed resolve reaches the daemon that raised the card.

## Alternatives considered

- **Reuse the ADR-013 trace as the store** (raise/resolve as trace events).
  Rejected: the trace is append-only and per-run; DecisionRequests are
  **mutable** (lifecycle transitions) and frequently **fleet-scoped** (no
  `run_id`). The trace is the wrong shape for a mutable, cross-run inbox — but
  it is the right place to _audit_ resolutions (Decision H).
- **Let each surface write `.nightgauge/attention/` directly.** Rejected — this
  is precisely the multi-writer race #316 hit. A single authoritative writer
  with `resolve`-only surfaces (Decision C) removes the race by construction.
- **A new platform WebSocket for attention.** Rejected for the same reason ADR
  014 rejected it for trace: the SSE stream already provides auth, keepalive,
  reconnection replay, and fan-out. Attention rides an account/workspace SSE
  channel, not a new socket.
- **Let options carry arbitrary commands / free-form action strings.**
  Rejected — this is an RCE surface. Options bind only to a closed verb registry
  (Decision B); the registry _is_ the security boundary (Decision J).
- **Platform-required (no local store).** Rejected — the epic's local-first
  principle: the extension must be a complete surface with zero hosted platform.
  Platform sync is additive.
- **Add all eight verbs as new commands.** Rejected — six of eight map to
  existing trusted verbs; inventing new mutation logic for them would duplicate
  and diverge from the paths the CLI/IPC already expose. Only the two genuinely
  missing verbs are added, each fronting an existing enforcement path.

## Consequences

- Any component that today hits a silent or one-way dead-end (Decision F) SHOULD
  raise a DecisionRequest instead. New producers are additive; new `kind`s and
  new option verbs are additive (the verb registry gates them).
- The Go binary gains a single-writer attention store and `attention.*` IPC
  methods; the IPC client regen (`make generate-ipc-client`) must run whenever
  they change (CI enforces the generated file is in sync).
- E1 adds exactly two new verbs (`budget.raiseCeiling`, `run.retryWithEscalation`)
  and one IPC wrapper (`issue.removeBlockedBy`); all other options wire to
  existing verbs.
- The hosted platform gains `GET/POST /v1/attention*` and an `attention.event`
  SSE channel; the dashboard renders the inbox and resolves via
  `PendingCommand`. Both are optional: the local store and the extension are a
  complete surface without them.
- Resolutions become first-class audit records in the trace, the run history
  record, and the attention journal — full accountability for every human
  intervention in the fleet.
- The future Discord bot (E2) and Flutter app (E3) are pure `resolve` clients:
  no pipeline change is needed to add a surface, only a new binding to the
  contract in Decision E.

## Implementation tracking

- **#323 (this ADR):** schema, verb registry, transport, resolution semantics,
  surface contract, producers, steer path, audit, alerting model, mockups.
- **#324 / #325:** core primitive (Go single-writer store, verb registry,
  `attention.*` IPC, the two new verbs) + VSCode Action Center tree; producer
  wiring for the initial eight.
- **Hosted platform and dashboard:** the `/v1/attention*` endpoints, the
  `attention.event` SSE channel, `PendingCommand` resolve delivery, and the
  inbox UI are tracked in the closed-source platform repositories. The contract
  they implement is Decision E above; nothing in the local pipeline depends on
  their delivery.
- **Epic #88:** repo-scoped attention — the sweep, standing-condition
  semantics, and the producers that observe a repository with no run in flight.
