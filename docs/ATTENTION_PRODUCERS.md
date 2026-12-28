# Writing an Attention Producer

A **producer** is anything that raises a `DecisionRequest` — the record the
pipeline creates when it needs a human decision at a dead end that is otherwise
silent or one-way. This document is the authoring contract for both kinds.

The design rationale lives in
[ADR 015](decisions/015-decision-requests.md); this is the how-to. Read the
[Invariants](#invariants) section even if you skim everything else — three of
them are load-bearing in ways that are not obvious from the type signature, and
violating one degrades the inbox for every other producer.

## Which kind are you writing?

|                  | **Run-scoped**                              | **Repo-scoped**                                    | **Workspace-scoped**                     |
| ---------------- | ------------------------------------------- | -------------------------------------------------- | ---------------------------------------- |
| Fires on         | A transition inside a run                   | A condition observed by a sweep                    | A condition about the repo LIST itself   |
| Lives in         | `internal/orchestrator/attention_wiring.go` | `internal/attention/sweep/<name>.go`               | `internal/attention/sweep/<name>.go`     |
| Raised by        | The scheduler calling `raiseAttention`      | Returning an observation from `Evaluate`           | Same, from `WorkspaceProducer.Evaluate`  |
| Evaluated        | Per transition                              | Once per repo, per sweep                           | Once per sweep, with the whole repo list |
| Ends when        | A human resolves it, or it expires          | ...also when the condition stops being observed    | ...same                                  |
| `context.run_id` | Set                                         | Absent                                             | Absent                                   |
| Needs            | A stable `idempotency_key`                  | A stable `idempotency_key` **and** a `fingerprint` | Same as repo-scoped                      |

The question that decides run-scoped vs the rest: **if nobody is running
anything, can this condition still be true?** A budget ceiling cannot — it only
exists because a run spent money. A red default branch can, and does, most of
the time nobody is looking.

The question that decides repo-scoped vs workspace-scoped: **can a producer
that is handed one repo at a time observe this?** If the condition is about a
repo, it is repo-scoped. If it is about the repo _list_ — its coverage, its
consistency, what is missing from it — no repo-scoped producer can see it,
because it is never invoked for a repo nobody configured.

That blind spot is not hypothetical; it is why `WorkspaceProducer` exists
(#260). A sibling repo sat outside the configured list for six weeks with every
open PR blocked by a broken required check, and the Action Center stayed quiet
throughout — "not in scope" and "nothing wrong" render identically when the
only thing that can speak is scoped to what is already in scope.

Getting this wrong is not a style error. A standing condition raised as an event
produces one duplicate card per observation; an event raised as a standing
condition auto-resolves itself the moment the run ends.

**Where it lives and whether it is standing are two different questions.** Three
run-scoped producers — `work-exhaustion`, `owner-action-handoff`, and
`watchdog-stuck-epic` — fire from the scheduler's own loop, but the loop
re-evaluates their whole condition set on every cycle. That makes them standing:
they set `Standing: true` with a fingerprint, and their trigger sites call
`AutoResolveUnobserved` with the complete set they just saw. The test is not
which file the producer lives in, it is whether the trigger site observes a
transition once or re-answers the same question forever.

## Workspace-scoped: the interface

```go
type WorkspaceProducer interface {
    Name() string
    Evaluate(ctx context.Context, in WorkspaceInput) ([]attention.DecisionRequest, error)
}
```

Register from an `init()` with `Default.RegisterWorkspace(&MyProducer{})`. The
`Evaluate` contract is identical to the repo-scoped one, Invariant 1 included.

`WorkspaceInput` carries `ConfiguredRepos` (every repo this sweep covers),
`WorkspaceRoot`, a `forge.ForgeClient` for board-level discovery, and
`Existing`. Use `in.Covers(repo)` rather than comparing strings — it matches a
bare name against an `owner/name` spec in either direction, so a manifest entry
written either way counts as coverage.

**Cards are still per-repo.** Only the evaluation is workspace-wide: set
`Context.Repo` to the repo the card is about, and the sweeper groups
observations by repo before reconciling.

### Reconciliation is two-step, and both steps are load-bearing

`SweepWorkspace` reconciles per repo via `ReconcileStanding`, then calls
`AutoResolveUnobserved` once for the producer. Neither alone is sufficient:

- **`ReconcileStanding` per repo** supplies ID stamping, expiry refresh, and
  the create/update/refresh/suppress decision that distinguishes a changed
  condition from a re-observation. Calling `Store.Raise` directly skips all of
  it and re-alerts on every sweep.
- **`AutoResolveUnobserved` for the producer** is what retracts a card whose
  repo stopped being uncovered. That repo produces no observation at all, so
  the per-repo pass never visits it and nothing there would ever close it.

This is safe here for the reason the [Run-scoped
producers](#run-scoped-producers) section describes: a workspace producer
re-answers its **entire** condition set on every sweep, which is exactly
`AutoResolveUnobserved`'s documented precondition. A producer that only ever
observed part of its set would need `AutoResolveKey` instead.

### Discovery must fail loudly

A workspace producer usually answers by comparing config against the world, and
"the world" can fail to enumerate. `coverage-gap` reads two independent sources
(local git checkouts, board-linked repos); either may fail alone, but if
**both** fail it returns an error rather than an empty slice. An empty slice
there would assert "no coverage gaps" on the strength of having looked nowhere
— Invariant 1's exact failure mode, and doubly wrong in a producer whose entire
purpose is that not-looking should be visible.

## Repo-scoped: the interface

```go
type Producer interface {
    Name() string
    Evaluate(ctx context.Context, in Input) ([]attention.DecisionRequest, error)
}
```

`Input` carries the repo in both forms (`Repo`, `Owner`, `Name`), a
`forge.ForgeClient`, and `Existing` — every non-terminal request already open
for this repo, from every producer, so you can decline to raise something
another producer is already carding.

Register from an `init()` so a producer is one self-contained file:

```go
func init() { Default.Register(&MyProducer{}) }
```

Nothing else changes. The sweep, the CLI, the IPC method, and the extension
surface all pick it up.

### A minimal producer

```go
const ProducerStaleRelease = "stale-release"

type StaleRelease struct{}

func init() { Default.Register(&StaleRelease{}) }

func (p *StaleRelease) Name() string { return ProducerStaleRelease }

func (p *StaleRelease) Evaluate(ctx context.Context, in Input) ([]attention.DecisionRequest, error) {
    tags, err := in.Forge.Repo().SomeLookup(ctx, in.Owner, in.Name)
    if err != nil {
        // "I could not look" — NEVER return an empty slice here.
        return nil, fmt.Errorf("read tags for %s: %w", in.Repo, err)
    }
    if !isStale(tags) {
        return nil, nil // a positive assertion: the condition is false
    }
    return []attention.DecisionRequest{{
        IdempotencyKey: fmt.Sprintf("%s:%s", ProducerStaleRelease, in.Repo),
        Kind:           attention.KindUnblock,
        Severity:       attention.SeverityBlockingRun,
        Title:          fmt.Sprintf("%s has unreleased commits", in.Repo),
        Body:           "...",
        Fingerprint:    "behind:" + tags.Latest,
        Context:        attention.Context{Repo: in.Repo, URL: tags.CompareURL},
        Options: []attention.Option{
            {ID: "dismiss", Label: "Dismiss — I've seen it", Verb: attention.VerbNoop},
        },
        DefaultAction: attention.ExpireNoop,
    }}, nil
}
```

The sweep stamps `Producer` and `Standing` for you, defaults `ExpiresAt`, and
generates the `ID`. You supply the identity, the fingerprint, and the prose.

### A shipped example: `dependabot-alerts`

`internal/attention/sweep/dependabotalerts.go` (issue #343) is a repo-scoped
producer worth reading end to end once the minimal example above makes sense,
because its constraints are less obvious than a boolean condition:

- **Scope**: repo-scoped — evaluated once per repo, per sweep, against
  `forge.SecurityService.ListOpenAlerts`.
- **`fyi` at every advisory severity**, including `critical` — the cleanest
  worked example of the table above being about _blocking_, not importance. A
  vulnerability blocks no merge and stalls no run, so any blocking claim would
  be false. The advisory's own severity rides in the card's title text and
  never in the severity field, which means the inbox ordering (severity band,
  then newest-first) conveys nothing about how bad these advisories are — a
  deliberate trade the operator runbook states outright rather than leaving
  the reader to infer a severity-ranked queue that does not exist.
- **Fingerprint**: `sev:<severity>;fix:<remediation-state>[#<pr-number>];patch:<first-patched-version>`
  — material state only (how bad the advisory is, and whether something
  already fixes it), deliberately excluding the alert's `updated_at` and any
  elapsed-time value, so a re-observation of an unchanged advisory refreshes
  quietly instead of re-alerting.
- **One card per open alert**, `IdempotencyKey` keyed on the forge's own alert
  number so a dismissed-then-re-raised alert becomes a genuinely new card
  rather than a resurrection.
- **No repair verb** — the same call Invariant 3 below makes for
  `default-branch-health`, and for three of `human-gate`'s four gate codes:
  nothing in the closed verb registry can patch a vulnerability, so the only
  option is an honest dismiss and the real next action rides on `Context.URL`.
- **Deliberately skips cross-producer dedupe** that a structurally similar
  producer (`human-gate`) performs — an open advisory and a PR that cannot
  merge are two different conditions observed from two vantage points, not one
  fact seen twice, so suppressing the security card when another producer
  already cards the same PR would make the reconciler auto-resolve a live
  vulnerability. See the file's header comment for the full reasoning.

The full producer contract, the card semantics per remediation state, and the
operator runbook live in
[docs/SECURITY_ALERTS.md](SECURITY_ALERTS.md) — this entry only orients a
producer author to the file.

A workspace-scoped companion — a repository that is configured but cannot
report alerts at all (scanning off, or the token unreadable) is a distinct
condition from "no alerts open", and belongs to a workspace producer for the
same reason `coverage-gap` does (see [above](#which-kind-are-you-writing)) —
is tracked separately (issue #344) and is not part of the shipped surface this
document describes yet.

## Invariants

### 1. An empty result means the condition is FALSE

`Evaluate` returning `(nil, nil)` is a positive assertion that nothing is wrong,
and it **auto-resolves every open card this producer previously raised**. It is
not a way to say "skip me this time."

If you cannot observe the repo — a network failure, a missing permission, an
endpoint that 500s — return an error. The sweep drops you from the
reconciliation input and leaves your existing cards exactly where they were.

This is the invariant most likely to be violated by accident, usually by a
`return nil, nil` in an error branch that seemed harmless. The consequence is
that a transient API failure silently retracts a real blocker, and the operator
never learns the branch is still red.

### 2. The fingerprint is material state, never time

```go
Fingerprint: "checks:build,lint"          // correct — what is failing
Fingerprint: fmt.Sprintf("failing_for:%s", elapsed)  // wrong — moves on its own
Fingerprint: "sha:" + headSHA             // wrong — moves on every push
```

The fingerprint decides whether a re-observation is _the same condition_ (refresh
quietly) or _a change_ (alert). A fingerprint containing anything that moves on
its own re-alerts on every sweep, which is precisely the spam-folder failure
mode that makes an inbox worthless. A fingerprint that is too coarse never
re-alerts when a second, different thing breaks.

Elapsed durations belong in the `Body`, where they are prose. Sort any list you
join into a fingerprint, so ordering from the forge cannot fake a transition.

### 3. Do not declare an option you cannot perform

Every `option.verb` must resolve in the closed verb registry
(`internal/attention/verbs.go`), and the store rejects a request that binds an
unregistered one. But the stricter rule is editorial: **if no registered verb
can actually fix the condition, ship no repair option.**

Nothing in the registry can fix a red `main`, approve a PR, resolve a merge
conflict, or patch a vulnerability — `default-branch-health`, `dependabot-alerts`
and three of `human-gate`'s four gate codes all land on the same conclusion for
their own condition. A card that offers to anyway is worse than a card that
offers nothing — the operator clicks it,
nothing changes, and the next card they see is one they have already learned to
distrust. Use `VerbNoop` for an honest dismiss and put the real next action in
`Context.URL`, which surfaces render as a first-class affordance.

**The rule is about the registry's contents, not about the card — so it can
expire.** `coverage-gap` shipped dismiss-only and said so in a code comment:
"no registered verb can edit the workspace manifest or config." That stopped
being true when #703 gave the manifest a deterministic writer, and #706 added
`workspace.addRepo` to the registry and a repair option to the card. If you are
writing a producer whose condition is unrepairable today, record **why** in the
comment the way `coverage-gap` did, naming the missing capability rather than
just its absence — that is what makes the reasoning re-checkable when the
capability lands.

A repair verb added this way must be **bounded the same way the producer is**.
`workspace.addRepo` takes no arguments at all: its target is read from the
persisted request's `Context.Repo`, so the resolving surface cannot redirect the
write at another repository. And its coverage check is the _inverse_ of every
other verb's — it acts only on a repo that is NOT configured — which makes the
producer's matcher and the executor's matcher the same question asked twice.
They therefore share one implementation (`sweep.ConfiguredRepos`); if they
diverged, the producer would raise a card whose button the executor refuses on
click, which is precisely the dead affordance this invariant exists to prevent.

**The inverse case: when a card's condition is a hold your own pipeline
placed, a repair verb is not optional.** `out-of-scope-blocker` (#1147) reports
that a stage found the issue depends on work outside its scope, and the run
recorded that finding to disk so every later dispatch of the issue defers at
pickup for zero tokens. That durability is the feature — and it means the card
is the ONLY thing in front of an operator that can end the hold. Shipping it
dismiss-only would not be the cautious choice the paragraphs above describe; it
would leave an issue that never runs again with no affordance to say otherwise.
`blocked.clearFinding` is bounded like the verbs above, and a notch tighter:
its target has TWO coordinates, and BOTH the repository and the issue come from
the persisted request's `Context`, because a caller-supplied issue number would
let any local process lift the hold on an issue nobody clicked on.
After a successful delete the daemon also releases the scheduler's
operator-resume hold on that same issue and rescans (#3170), so a run whose
`Failed` entry was held for a human is unblocked by the same click.

**The rule expiring is the normal case, not the exception — so state the
capability, not the verdict.** `human-gate` (#1575) is the second producer to
have its dismiss-only comment go stale, and its comment is the cautionary
version: it said "no verb in the registry can approve a PR or rebase a branch",
which is true, reads as a principle, and is an argument for **adding the verb**.
Three of its four gate codes are still genuinely dismiss-only — `review_required`
needs a human's approving review, which is authority the fleet does not have;
`branch_protection` names a rule the operator configured deliberately, and a verb
that relaxed it would be the card resolving itself by removing the check that
raised it; `conflict` needs judgement over content. The fourth, `behind`, is one
deterministic forge call with no parameters, and the operator clicking dismiss on
it was performing the same "yes, update it" every time. `pr.updateBranch` is
bounded exactly like `blocked.clearFinding`: an empty argument surface, and both
coordinates of its target — the repository and the PR number — read from the
persisted request's `Context`.

The test to apply is the one the epic behind #1575 states: **a card is warranted
when a human has information or authority the pipeline does not** — a decision, a
credential, a contract, a judgement call. It is not warranted merely because no
verb happens to exist yet. When the answer is "no verb exists", the missing verb
is the bug.

## Choosing a severity

| Severity         | Means                            | Use when                                            |
| ---------------- | -------------------------------- | --------------------------------------------------- |
| `blocking_fleet` | Nothing can land                 | The condition blocks every unit of work in the repo |
| `blocking_run`   | One unit of work is stalled      | The repo keeps shipping everything else             |
| `fyi`            | Worth knowing, interrupts nobody | Badge only                                          |

`blocking_fleet` is a strong claim and the surface treats it as interrupt-worthy
— it is named in the view header so it survives a collapsed tree. Make the claim
only when it is literally true. A failing check that is not _required_ blocks no
merge, so it is not `blocking_fleet` no matter how red it looks — but "blocks
nothing" is not "worth nothing". `default-branch-health` cards that case at
`fyi` (#1250): silence there was the one configuration in which a red default
branch was never reported by anything.

## Say only what you observed

A card's body is an instruction. State what was **observed**, never what the
state usually implies — and when nothing was observed, say that instead of
picking the likelier story.

`watchdog-stuck-epic` shipped the counter-example (#265). It rendered
sub-issues as _"in review (PR open, awaiting merge)"_ from the board status
alone, having never queried a PR. But `In review` is overloaded: the PR-review
phase parks an issue there, and so does the architecture-approval gate
(`TerminalKindArchitectureApprovalRequired` moves the board there on purpose).
The two states need **opposite** operator actions — merge a PR, versus approve
a gate so work can _start_ — so the card did not merely round off a detail; it
named the wrong action confidently and sent the operator to an empty PR list. A
specific, confident, wrong diagnostic is worse than none.

The fix generalizes. Any lookup that can fail has **three** answers, not two:

| Verdict      | Means                              | Render as             |
| ------------ | ---------------------------------- | --------------------- |
| present      | queried, and it is there           | the concrete claim    |
| absent       | queried, and it is not there       | the explicit negative |
| _unverified_ | the query failed, or nobody ran it | name the uncertainty  |

Collapsing `unverified` into either neighbour reintroduces the same defect with
the sign flipped — an unreachable forge becomes "no PR exists". Note that a
**gating** caller may legitimately fold `unverified` into the fail-closed
branch (`inReviewPRBacked` does, so an unverifiable dep never satisfies a
`blockedBy` edge); a **reporting** caller must not, because its output is read
by a human as a statement of fact. When one map serves both, keep the
success-of-the-query signal alongside it (`prQueryOKRepos`) rather than making
reporters re-derive it.

This is the Silent No-Op class from
[docs/FAILURE_TAXONOMY.md](FAILURE_TAXONOMY.md) pointed at output instead of
control flow, and it is checked at review.

## Every card is linkable, and its body is the evidence (#1509)

Two entries in the card's quick pick are supplied by the surface, not by the
producer, and a producer should count on both rather than reimplement them.

**The link.** `Open in browser` leads the list whenever the card has a forge
URL. It no longer requires `Context.URL`: when the producer left it empty and
the context names `repo` plus `issue` (or `pr`), the extension derives
`https://github.com/<repo>/issues/<n>` in one place —
`packages/nightgauge/src/views/attention/attentionLinks.ts` — which the
quick pick, the tree item's `.link` context value and the tooltip all read. Set
`Context.URL` only when you have a **better** link than the issue: the exact
failing check run, the blocked PR, a comment permalink. An explicit URL always
wins over the derived one.

This is why the derivation lives on the surface rather than in `raiseAttention`:
it covers every producer family at once — the two Go schedulers, the repo-scoped
sweep, and the extension's own `attention.raise` — and it covers cards already
persisted with an empty `url`, which a fill at raise time cannot, because a
standing card is not re-raised while its condition holds.

**The evidence.** `View details` follows the link whenever the card's `Body` is
non-empty. It opens the title, the body, the scope, the link and every option's
consequence as a markdown document, and for an `architecture-approval` card it
appends the run's `planning-{N}.json` from disk — so the operator reads the plan
they are approving without leaving the editor. Selecting it resolves nothing.

The consequence for a producer is direct: **the body is the only place a card's
reason is rendered in full**, so write it as the evidence for the decision the
options ask for, not as a restatement of the title.

## Deduplicating against another producer

Two producers can observe the same fact from different vantage points. The
run-scoped `branch-protection` producer raises when a run punts at its merge
stage; the repo-scoped `human-gate` producer raises when a scan finds the same
PR blocked. That is one fact and deserves one card.

```go
if _, dup := in.OpenRequestForPR(producerBranchProtection, pr.Number); dup {
    continue
}
```

`Existing` is read once per sweep, before any producer runs, so the outcome does
not depend on registration order. Treat it as read-only advisory context.

Some conditions are facts about a **branch**, not about a pull request, and
have no PR number to key on. `OpenRequestForBranch` is the branch-scoped twin:
the sweep's `default-branch-health` producer uses it to defer to
`merge-commit-checks`, which the post-merge hook raises when the pipeline's own
merge turned the branch red.

```go
if _, dup := in.OpenRequestForBranch(producerMergeCommitChecks, in.Repo, branch); dup {
    return nil, nil
}
```

Two rules make this safe, and both generalise:

- **The more SPECIFIC producer wins.** "main is red" is a strictly weaker
  sentence than "main is red because PR #123's merge commit failed these
  checks". An operator handed both learns to read neither.
- **Defer by returning nothing, not by suppressing the write.** `nil` is the
  positive assertion that this producer has nothing to say, so an older card of
  its own retracts and exactly one card survives. That is the intended outcome
  — see [Invariant 1](#1-an-empty-result-means-the-condition-is-false).

The lookup keys on `Context.Branch`, so a producer that wants to be deferred TO
has to populate it — recognition is not automatic and is not one-directional.
The producer id it defers to is duplicated as a local constant rather than
imported, for the same reason `producerBranchProtection` is: importing the
owning package from a sweep producer inverts the dependency.

## Bounding cost

A sweep runs on a timer, and on demand from several event-driven triggers. Your
producer's forge traffic is therefore recurring, not one-off:

- Cap how many entities you inspect, and say so in a constant with a comment.
- Prefer one list call carrying the fields you need over a list call plus a
  fetch per item.
- When a backlog is large, consider collapsing into one aggregate card above a
  cap. Thirty cards is not thirty decisions, and it buries every other producer.

### When a sweep actually runs

Most of a sweep's reads are conditional REST requests that GitHub does not
count when nothing changed (board summary, repository and default branch,
Dependabot alert list, open-PR list, CI reads). What a sweep still pays in
GraphQL is one point per repository with open PRs (`human-gate`'s review
decision, merge state and check rollup) and one per repository with open
Dependabot alerts, and the latter is reused while the alert and PR lists are
unchanged (`internal/ipc/github_cost_test.go` pins the budgets). The
extension's `AttentionSweepService` still gates every trigger except the
operator's own command behind the daemon's board change probe
(`board.changed`, over `ProjectUpdatedAt` from the board cache): one
conditional request for all of an owner's boards, free when none moved.

| Trigger                                                            | Sweeps when                                                                   |
| ------------------------------------------------------------------ | ----------------------------------------------------------------------------- |
| `nightgauge.attentionSweep` (the operator's command)               | Always — a "nothing changed" answer reads as a broken button.                 |
| Timer (`sweepIntervalMinutes`, default 15, floor 5, window active) | The interval has elapsed, within 10% (at most a minute); else as refresh.     |
| Activation                                                         | Never swept in this workspace, or as below against the remembered last sweep. |
| Repository / Action Center refresh                                 | A bound board moved since the last sweep, OR a full interval has elapsed.     |
| Run terminated (`pipeline.complete` / `pipeline.error`)            | Same as refresh.                                                              |
| Window focus regained (#484)                                       | Same as refresh.                                                              |

The timer's tolerance exists because the baseline is stamped when a sweep
starts, so the next tick can land slightly short of a full interval; held to
the exact interval, that tick would ask the probe, and on idle boards the
conditions the probe cannot see would refresh at twice the interval.

The start time of the last COMPLETED sweep is kept in the workspace memento,
so a window reload (which restarts the daemon) asks the probe instead of
re-sweeping. A sweep that outlives the extension's IPC deadline counts as the
last sweep for the rest of that window only: the daemon finishes it and its
cards arrive through the `attention.event` push, but a reload does not trust a
sweep nobody saw finish.

When the probe answers "nothing moved", the trigger re-renders the cards the
store already holds and issues no forge traffic beyond the probe. The probe
fails open: a daemon without the verb, a probe error, an adapter with no probe
(GitLab), and `unavailable` all sweep. A repo whose forge client does not
resolve is skipped at zero cost — the sweep would skip it too — and does not
vote.

Producers whose condition does not move a ProjectV2 object — default-branch
CI, dependabot alerts, branch protection — are therefore refreshed by the timer
and the manual command only, never by an alt-tab. That is the intended trade:
those conditions stand for hours, and the timer's period bounds how stale the
answer can be.

## Testing

Producers are tested against a **faked** `forge.ForgeClient` — no live API calls
in CI, and the fake proves the producer is forge-neutral. See
`internal/attention/sweep/defaultbranch_test.go` for the shape.

Test the reconciliation properties through the sweeper and store, not just the
return value of `Evaluate` — "raises exactly one card" and "auto-resolves when
the condition clears" are properties of the diff, not of your function.
`producers_integration_test.go` covers raise → refresh → auto-resolve.

Assert on bands and properties rather than pinned literals wherever the value is
derived. A test that pins a concrete model id or a formatted duration documents
today's output as the contract.

## Run-scoped producers

Add an exported `Build*` function in
`internal/orchestrator/attention_wiring.go` that returns the
`attention.DecisionRequest`, plus a thin `raise*` method that hands it to
`raiseAttention`, and call the `raise*` method at the trigger point. The same
identity rules apply — a stable `idempotency_key`, options bound to registered
verbs.

**Then answer the second question: which execution path observes this
condition?** (#305) A producer whose only call site is the Go scheduler is
silent in the extension operating mode, which is where the overwhelming majority
of runs happen. That is not a theoretical gap — it is how the run-scoped half of
ADR 015 produced literally nothing for its first 1,800 headless runs.

If the extension detects the condition too, wire it: declare the producer in the
`attention.raise` allowlist (`internal/ipc/attention_raise.go`), give it typed
scalar params, and have the handler call your `Build*` function. The builder is
shared precisely so the two paths cannot render two different cards for one
condition — pin BOTH halves, as
`TestRunScopedProducersDelegateToSharedBuilders` (Go call site → builder) and
`TestAttentionRaiseProducesTheGoPathCard` (IPC handler → same builder) do.

Six rules on that wiring:

- **The params never carry an option, a verb, or an args map.** Card options are
  executed by the daemon on resolve, so a surface that could describe them could
  mint a plausible card offering an arbitrary operation on an arbitrary issue.
  The surface reports a CONDITION; the daemon decides what the card offers.
- **Send structured inputs, classify daemon-side.** If Go decides the condition
  from a machine value (`stages.Decide`'s reason codes, a gate verdict), send
  that value, not the extension's own prose rendering of it. Two renderers put
  two different sentences on the same condition with nothing failing. Send the
  value **un-coerced**: an in-flight check's `conclusion` is `null` on the wire
  and `""` in the projection, and substituting a friendly placeholder for it
  makes the payload unable to express the very state the classifier keys on.
- **Share the whole precondition, not just the classifier.** A pure decision
  function is rarely the entire Go rule — `stages.Decide` says
  `dirty-merge-state: BLOCKED` for a PR whose only blocker is a queued required
  check — or one GitHub has not created yet (#1027) — and the Go runner never
  acts on that punt because
  `stages.MergeBlockedByPendingCI` intercepts first and waits out CI. A surface
  that reuses `Decide` and not that predicate reproduces the classifier and
  loses the guard, which is the same dual-path drift (#257) with the sign
  flipped. Export the predicate and call it; never re-implement it — a third
  copy of a matrix is a third thing to keep in sync.
- **Never accept a number a card option will act on.** The allowlist bounds
  _which_ operation a card offers; it says nothing about that operation's
  magnitude. `budget-ceiling`'s primary option persists a per-repo ceiling
  override, so while the enforced ceiling and the run's spend were params, any
  caller on the workspace socket could choose the number one operator click
  would write. Derive such values daemon-side from state the daemon itself
  recorded (config, the run's own `RuntimeState`), and when they cannot be
  corroborated, raise the card **without** the option rather than guessing — the
  operator still learns the condition happened, and nothing executable rides on
  an uncorroborated report.
- **"Daemon-side" is not the property; UNMINTABLE is.** Deriving a number from
  daemon state buys nothing if a caller can create that state. `budget-ceiling`
  read the run's spend out of the runtime registry — which
  `pipeline.notifyStageTransition` fills, booking `costUsd` verbatim AND
  creating the entry when none exists, so one call minted a run and the next
  raise built a remedy worth $1.5M out of it. Ask what the SHORTEST call
  sequence is that manufactures the state you are about to trust, then require
  evidence only the normal flow produces: an exact repo match (not "empty or
  matching"), and progression markers the terminal call alone cannot write. See
  [ADR-015 §N](decisions/015-decision-requests.md) for the boundary this sits
  inside.
- **A raise may never take a remedy off an open card.** Two structurally
  different offers can share one `idempotency_key` — the corroborated and
  uncorroborated `budget-ceiling` shapes do — and the open-record merge is
  last-writer-wins over the whole payload. `Store.Raise` now keeps the record
  that offers a real verb and reports `refreshed`; if your producer has a
  degraded variant, that is the direction the asymmetry must point. Never the
  other way: an observation that knows LESS must not overwrite one that knew
  more.

If the extension does NOT observe it, say so in the `run-scoped-attention` row
of `internal/orchestrator/testdata/terminal_behaviors.json` with a reason. A
Go-only producer is a legitimate choice; an undeclared one is a silent gap.

**A producer raised over `attention.raise` is an EVENT, and the allowlist
enforces it** (`TestNoRaiseableProducerIsStandingWithoutRetraction`). `Standing`
is not a severity dial; it is a contract with two obligations (below), and a
one-shot report from a surface that observed a transition can satisfy neither —
there is no scan to reconcile against. Declaring it anyway inherits ADR-015 §M's
"a human already resolved this exact condition, do not hand it back" rule with
nothing that can ever lapse it, and the producer goes permanently silent for
that key on the operator's first dismissal. Event shape gives what a
re-observation actually needs anyway: `Raise` updates the open record for the
key in place (one card per condition), while a recurrence _after_ a resolution —
a new fact — gets a new card.

**Shape the card around the population that will actually reach it, not the
condition's name.** `abandoned-dispatch` reads like a stuck run, so its first
cut shipped `unblock`/`blocking_run` with a primary "Retry". Tracing the call
graph showed every card it could ever raise follows an operator pressing Stop —
`forceClearStuckSlots` is reached only from the abort deadline, and `abortAll`
only from Stop / Abort / `deactivate()`. The card was therefore telling
operators to undo their own decision, three times over for three stopped
pipelines, at a severity §I routes to alerting while nothing was blocked. Ask
who sees this card and what they just did; if the honest answer is "nothing is
blocked, but there is something worth knowing", that is an `fyi` with noop
options, not an `unblock` with a remedy.

**And if one producer covers several populations, give the body a parameter —
do not average them.** The same card then shipped ONE body for three
force-clear situations, and it was false for two: it promised a preserved
worktree that "may hold uncommitted work" to a dispatch that wedged before any
worktree existed, and "NOTHING IS BLOCKED and no action is required" to one
still holding the Go scheduler's seat. A body that is true of the union of your
populations is usually true of none of them. Pass the distinguishing facts the
call site already holds (`abandoned-dispatch`'s `situation` enum), let them
select PROSE only — never options, verbs or severity, or the parameter becomes
a way for a caller to choose what the card can do — and reject an unrecognised
value instead of defaulting, because a default prints a confident wrong body.

A genuine event needs no fingerprint: it is observed once rather than
reconciled. If instead your trigger site re-answers the same question on every
cycle, the producer is standing and needs the full treatment:

- `Standing: true` and a fingerprint, or `Raise` rejects it.
- `ExpiresAt` set to the declared standing window
  (`attention.StandingExpiry`), because expiry is now only the safety net for a
  producer that stopped being evaluated. A short TTL on a producer that runs
  every few minutes fires while the producer is perfectly healthy, and the
  condition returns under a card the operator has already dismissed once.
- A call to `autoResolveAttention(producer, observed)` at the end of the scan,
  passing the **complete** set of keys the scan just saw. Invariant 1 applies
  unchanged: only call it when the scan actually completed.

`Raise` enforces one record per `idempotency_key` across expiry, so a condition
that outlives its own TTL revives its card rather than minting a new one (#108).

Set `Context.PR` when the request is about a pull request, so repo-scoped
producers can dedupe against it.

### Retracting when the trigger site only observes ONE key per invocation

`autoResolveAttention` / `Store.AutoResolveUnobserved` assume the caller just
evaluated the producer's **entire** condition set and passes the complete
observed set as evidence of what still holds — correct for `work-exhaustion`,
`owner-action-handoff`, and `watchdog-stuck-epic`, each of which re-scans
every card the producer could have raised on every cycle.

Some run-loop-scoped standing producers do not fit that shape: they only ever
observe a single `(repo, ...)` slice per invocation, never the producer's
whole condition set across every repo it has open cards for. Calling
`AutoResolveUnobserved` from such a site would retract every OTHER open card
of the same producer, mistaking "I did not look at it this time" for "I
looked and it is fine now" — exactly what Invariant 1 exists to prevent.

`unverified-deliverable-streak` (#177, per `(repo, tier)`) is this shape: one
issue's validate run only ever resets the tiers it observed executing, never
every repo's streaks. Use `Store.AutoResolveKey(producer, idempotencyKey)`
instead — it retracts exactly the one targeted key, leaving every other open
card from the same producer untouched.

## See also

- [ADR 015 — DecisionRequests](decisions/015-decision-requests.md) — the contract
  and its rationale, including the repo-scope amendment (Decisions L and M)
- [docs/GO_BINARY.md](GO_BINARY.md#attention-operations) — the `attention` CLI
- [docs/HEALTH_MONITORING.md](HEALTH_MONITORING.md) — how attention relates to
  health analysis

## `missing-credentials` (#2513)

Raised by the extension on activation through `attention.raise`. It is the only
issue-less raiseable producer. The extension sends credential ids from a closed
enum (`slack-bot-token`, `discord-webhook`, `mattermost-webhook`,
`platform-license`) plus a boolean that selects the legacy-identifier wording.
The daemon writes every word on the card (`BuildMissingCredentials`). The card
is event-shaped, not standing: the daemon cannot read VS Code SecretStorage, so
no sweep could retract it, and a human resolving it is its retraction.

## `forge-credential` (#2578)

Raised by the daemon's `attention.sweep`, after the per-repo pass, not by a
registered producer. A repository whose sweep is skipped because the forge
rejected the credential (`forge.ErrUnauthorized`, an HTTP `401`)
reconciles nothing, so on its own that skip leaves no signal. The sweep groups
those repositories by owner and raises one standing card per owner
(`sweep.ReconcileCredentialCards`). The key is `forge-credential:<owner>` and
the fingerprint is the owner alone, so each repeated 401 sweep refreshes the
card silently. The card retracts on the first pass where every swept
repository of that owner was evaluated. A pass that skipped one of them for
another reason, such as a rate limit, leaves the card alone.

## `stranded-follow-up-prs` (#2684)

A repo-scoped sweep producer. It is the one producer that writes: a card
alone would leave the PR with no dispatchable owner. It lists open PRs and
reads the issue number each head branch encodes (`<prefix>/<N>-…`; a branch
without one, Dependabot's included, is skipped). A PR is stranded when issue
`N` is closed and the PR body names no open issue with a closing keyword: the
scheduler dispatches only open issues, so nothing would land it. For each
stranded PR it files one tracking issue, `fix: land stranded follow-up PR #X
(for #N)`, labelled `bug` and `pipeline-gap` where those labels exist and
added to the board. The issue is filed once: a later sweep reads the
tracking number back from its own open card, by number and in any state, or
else finds the open issue with that exact title. Every sweep that sees an
open tracking issue adds it to the board again, so a failed board sync is
repaired on the next pass. The card's key is `pr-X`, its context names the
PR and the tracking issue, and its fingerprint is the parent and tracking
issue numbers. The card retracts once the PR merges or closes.

## Scheduler holds that used to be silent (#3081)

Three autonomous-scheduler producers make a pickup hold visible. Each reads the
whole dependency graph in the prioritize pass, not only the nodes the candidate
loop reached, so its observed set is complete.

- **`out-of-scope-blocker`, re-raised at pickup.** While a recorded blocked
  finding defers an issue, pickup raises the card whenever none is open for the
  issue, so a card that was resolved or expired comes back instead of the issue
  deferring silently. The card stays event-shaped on purpose: a standing card a
  human resolved is suppressed until its fingerprint moves, which is the silence
  this prevents. When every native `blockedBy` edge of the issue is closed, the
  scheduler deletes the finding itself, releases the operator hold, and resolves
  the card with its `leave` option. A finding with no native edge is never
  cleared automatically.
- **`unvalidated-dependency`.** A closed dependency without the post-merge
  validation marker that is the only thing holding at least one open Ready
  issue. Standing, keyed `unvalidated-dependency:<owner/repo>#<N>` by the
  dependency, so its dependents share one card. It is raised only once the
  scheduler has seen the hold for 25 minutes (`PostMergeRerunBudget`: the
  hook's 20-minute limit for `main` plus 5), because until then the post-merge
  hook may still write the marker itself. The dependent stays held meanwhile,
  and a card that is already open stays open. The wait is in memory: a daemon
  restart, or the end of the hold, starts it again; a pass that cannot read
  the state or marker of one of the dependent's dependencies does not.
  **Run post-merge hook** binds
  `issue.rerunPostMerge`: empty arguments, the repository and the issue from the
  card's `Context`. The daemon finds the dependency's latest merged closing PR
  and runs the post-merge path a merged run runs. If that path leaves no marker
  (main still red, say), the verb fails and the card stays.
- **`not-pipeline-actionable`.** A run parked `not_pipeline_actionable`, keyed
  `not-pipeline-actionable:<owner/repo>#<N>`. Its default is `ack`, a no-op,
  and an issue with a blocked finding gets that finding's card instead. A
  partial-delivery no-op gets more (#3487), and gets it even beside an earlier
  run's finding, when all three hold:
  - the run was booked a partial-delivery no-op, as a structured field
    (`RuntimeState.PartialNoOp` on the Go path, or a `not_pipeline_actionable`
    kind on `autonomous.complete`, which the extension does not send yet). The
    detail's text never selects it, so a completion without the field gets the
    ack-only card;
  - `partial-delivery-{N}.json` names a pull request and at least one criterion;
  - that record carries a `criteria_fingerprint`, which it has only when its
    criteria were reconciled from a body with criteria and the partial PR,
    both read.

  The producer then re-judges the remainder, lists each open criterion with the
  judge's evidence (shortened to the mirror's 8000-byte body limit; the option's
  arguments keep the full text) and adds **close**, bound to
  `issue.closeRemainder`. An evidence line never carries the checkout's path.
  Any other ending, and any missing or unreadable file, gives the ack-only
  card. A later raise without a remainder withdraws an earlier close.

  The repository and the issue come from the card's `Context`; the only
  arguments are `pr`, `criteria` and `remainder_fingerprint`, a digest of the
  whole record the card was raised over. Nothing retracts
  the card when a later run starts, so resolving **close** on an open issue is
  refused, with the card left open, in three cases:
  - the issue's criteria no longer match the record's `criteria_fingerprint`
    (one added, removed or reworded; a tick does not count);
  - a criterion the record lists as `ticked` is no longer ticked;
  - the current `partial-delivery-{N}.json` is no longer the record the card
    was raised over.

  Otherwise the daemon comments, closes the issue as completed, moves it to
  Done on that repository's board and clears the issue's operator hold. The
  comment lists the criteria as plain text and says an operator decided, naming
  the forge account the close is written through unless that is a GitHub App or
  unknown. It does not say that account decided: a relayed resolve can be a
  teammate's. The resolve actor stays in the attention journal. An issue
  already closed gets no comment or close, only the board move and the released
  hold. A failed comment or close leaves the card and the hold, and a retry does
  not repeat an identical comment by the same account; a failed board move is
  logged.

- **`dependency-cycle`.** A cycle of open native `blockedBy` edges, detected by
  `detectDependencyCycles` (Tarjan's strongly connected components). Standing,
  keyed by the cycle's sorted issues, with a fingerprint over its edges. It
  offers one `issue.removeBlockedBy` option per edge, each carrying
  `blockedRepo`, `blockedNumber`, `blockerRepo` and `blockerNumber`. A repository
  named there must be in the configured set. The pass that no longer sees the
  cycle retracts the card. The scheduler also records the cycles for doctor
  ([NGD114](DOCTOR.md#ngd114)).

## `provider-key-choice` (#4245)

The scheduler raises this card when a provider-key scope says `ask` and a funding
source ran out: a subscription plan bucket at its limit, or a stored key that is
spent. While it is unanswered the scope's stages are held.
Answering it is the direct way to release them.

Two events open the decision and raise it:

- A stage meets the key gate.
- A plan rejection pauses autonomous dispatch while a repository in the scope
  waits for the plan decision (#4425). No stage has to start.
  `askPlanPauseFunding` asks when the pause starts, and each autonomous cycle
  during the pause asks again if the question is still open and has no card. The
  body of a card raised here also names the repositories the pause holds. A spent
  key's question is opened only by a stage.

While the decision is pending, the hold check puts a missing card back, without
the pause's repositories.

Every command that can hold a stage raises the card, with or without the
autonomous scheduler: `nightgauge run`, `nightgauge run --auto`,
`nightgauge queue run`, a headless trigger, and the daemon's
`providerKey.acquire`. `Scheduler.DecisionStore` opens the workspace's store for
this producer when none was injected; the other run-scoped producers stay off
there, because nothing in a CLI run retracts their cards. If the store cannot be
opened, the stages are still held and the log names the decision that has no
card.

- **One card per episode.** The key is `provider-key-choice:<episode>`: the
  bucket and its reset time, or the key's fingerprint. The card's fingerprint
  adds when the episode was first recorded, so a decision whose record was lost
  is asked again instead of being suppressed as already resolved.
- **The options bind `providerKey.choose`** with empty arguments. The episode is
  the persisted card's fingerprint and the choice is the option's id, so a
  surface can name neither. `ExecuteProviderKeyChoice` refuses a choice that
  does not fit the episode. The verb works without a daemon, and through a daemon
  that has no autonomous scheduler.
- **The stored key is chosen locally only (#4388).** The platform relay cannot
  tell the operator from a teammate, so `Server.ApplyRelayedResolve` refuses an
  option for which `providerkey.ChoiceSpendsKey` is true. The card stays open
  with the refusal as its blocker, and no choice is recorded. Relayed `wait`,
  `use_subscription` and `halt` are applied. A choice that function does not
  know counts as spending the key.
- **It is standing.** `Scheduler.CheckProviderKeyHolds` retracts the card once no
  scoped repository needs the decision (the bucket reset, the cap was raised, a
  new key was stored, another workspace answered) and wakes the queue. An
  unreadable choice store retracts nothing. The daemon's minute tick, each
  autonomous cycle and each `run --auto` poll make that check. A single `run`,
  `queue run` or headless trigger exits and leaves its card open; the next
  process that checks retracts it. A plan card expires at the reset.
- The card names the key by fingerprint only. The modes and what each choice does
  are in [CONFIGURATION.md](CONFIGURATION.md#scope-spend-cap-and-expiry-for-a-stored-provider-key).
