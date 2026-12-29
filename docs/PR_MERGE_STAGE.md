# PR Merge Stage — Two-Path Architecture

> Status: shipped in PR #3264.
>
> Predecessors: #3001, #3259, #3260. Worktree fix: #589.

The `pr-merge` pipeline stage runs in one of two modes:

1. **Deterministic path** (default) — a Go-native stage runner that consults
   GitHub via `gh pr view`, decides whether the PR is safe to merge, and
   issues `gh pr merge --squash` directly. Zero LLM tokens, zero subagent
   processes, completes in seconds. Deliberately **not** `--delete-branch`
   (Issue #589): every pipeline run executes from a linked worktree checked
   out on the PR's own head branch, and `gh pr merge --delete-branch` shells
   `git checkout <base>` locally before it can delete that branch — which
   collides with the primary checkout's claim on `main`
   (`fatal: 'main' is already used by worktree at '<primary checkout>'`) and
   turned every worktree-mode merge into a punt to the LLM path even though
   the merge itself had already landed. Branch cleanup after a deterministic
   merge instead goes through the common-dir-aware git service
   (`git.Service.BranchDeleteRemote`, #540) — a push-based remote deletion
   that needs no checkout — while local branch/worktree removal is the
   post-merge worktree sweep's job (it runs once the worktree is no longer
   active, so it can check out `main` safely).
2. **LLM path** (fallback) — the existing `nightgauge-pr-merge` skill
   runs via the normal `StageRunner` → Claude pipeline. Reached only when the
   deterministic runner punts.

The post-stage checkpoint (`Scheduler.verifyPRMerged` on the Go-auto path,
`verifyPostMergeState` on the TS/IPC path) runs after either path and is the
**single fail-closed authority** on whether the merge landed: it requires
`state == MERGED`, or a landed merge-queue merge it verifies itself (#3253),
names the specific blocker when neither holds, and halts the pipeline on
failure (#4070). See
[Post-stage gate](#post-stage-gate) below.

## When the deterministic path runs

The runner pre-flights the PR with:

```text
gh pr view <N> --json state,statusCheckRollup,mergeable,mergeStateStatus,reviewDecision,headRefName,headRefOid,baseRefName,url
```

It then evaluates a pure decision function over the typed snapshot:

| `state`  | `mergeable`   | `mergeStateStatus`     | failed checks    | review        | Result                                                                   |
| -------- | ------------- | ---------------------- | ---------------- | ------------- | ------------------------------------------------------------------------ |
| `MERGED` | -             | -                      | -                | -             | merged                                                                   |
| `OPEN`   | `MERGEABLE`   | `CLEAN`                | none             | approved/none | merge → re-poll → merged                                                 |
| `OPEN`   | `MERGEABLE`   | `BLOCKED` / `UNSTABLE` | none, CI pending | approved/none | **wait for CI** → re-evaluate                                            |
| `OPEN`   | `MERGEABLE`   | `BLOCKED` / `UNSTABLE` | **no check yet** | approved/none | **wait (grace)** → re-evaluate; punt `no-checks-created` if none appears |
| `OPEN`   | `MERGEABLE`   | `BLOCKED` / `UNSTABLE` | all concluded    | approved/none | punt `dirty-merge-state`                                                 |
| `OPEN`   | `UNKNOWN`     | -                      | -                | -             | **wait for a verdict** → re-evaluate; punt `mergeability-unresolved`     |
| `OPEN`   | `CONFLICTING` | -                      | -                | -             | punt                                                                     |
| `OPEN`   | `MERGEABLE`   | `BEHIND`               | none             | approved/none | **update**, wait for CI → re-evaluate; or enqueue as is (below)          |
| `OPEN`   | `MERGEABLE`   | `BEHIND`               | any              | -             | punt `failed-ci-checks`; no update                                       |
| `OPEN`   | `MERGEABLE`   | `BEHIND`               | none             | blocking      | punt `review-not-approved`; no update                                    |
| `OPEN`   | `MERGEABLE`   | `DIRTY`                | -                | -             | punt                                                                     |
| `OPEN`   | `MERGEABLE`   | `CLEAN`                | any              | -             | punt                                                                     |
| `OPEN`   | `MERGEABLE`   | `CLEAN`                | none             | required      | punt                                                                     |
| `CLOSED` | -             | -                      | -                | -             | punt                                                                     |

### Generated-steering gate (issue 1675)

Before any verdict that could punt, and again immediately before the merge
call, the runner fetches the PR's head branch and checks every `AGENTS.md` at
its tip for the pipeline's managed Codex steering markers. That block is
generated per stage and must never reach the default branch. A head carrying
it is **refused** (`path: refused`, reason
`generated-steering-committed: …`), never merged and never punted, because a
punt hands the stage to the LLM skill, which could merge the same head. The
scheduler and the extension both fail the stage on a refusal.

- **A local worktree is on the head branch:** the runner removes the block in
  one `chore(agents): remove generated Nightgauge steering from AGENTS.md`
  commit (or reuses a repair already made there) and pushes it when the branch
  is the published head plus repair commits only. The reason says the repair
  was pushed and required checks must re-run; the next attempt merges the
  clean head.
- **No worktree, or the repair cannot be published:** the reason names
  `nightgauge preflight managed-steering --fix` to run on that branch.

When the extension's LLM pr-merge skill runs (after a punt, or when the Go
binary could not run), it first applies the same check to the branch's
upstream head. A head that cannot be inspected is logged and passed; the
pr-create push and the post-stage repair are the other layers of the guard.

### Time budget (#2730)

Every pr-merge limit derives from one value, the resolved
`pipeline.merge_queue.wait_timeout`. `nightgauge pr-stage budget --json` reports
them, and the extension asks the binary rather than holding a constant:

| Field               | Value                                                      |
| ------------------- | ---------------------------------------------------------- |
| `queue_wait_ms`     | The resolved queue wait                                    |
| `cli_timeout_ms`    | `config.ResolvePRMergeTimeout`, 407m18s by default (below) |
| `client_timeout_ms` | `cli_timeout_ms` plus 60 seconds                           |

One run may spend `github.MergeSettlePasses` (P = 3) CI waits and P + 1
mergeability waits (#3063). Each of its `github.MaxBranchUpdates` (U = 3) branch
updates adds one CI wait and three mergeability-sized waits (#4362), so the CLI
timeout is:

```text
(P + U) × ciWait + (P + 3U + 1) × mergeabilityWait + queueWait
  + MergeQueueInfraRetries × (retryDelay + queueWait) + 10m
default = 6×15m + 13×2m06s + 90m + 2×(5m + 90m) + 10m = 407m18s
```

So the CLI's own context always ends first and returns a structured result. The
extension logs `pr-stage <stage> spawned pid=<pid> issue=#<N>` at spawn, and a
signal death is reported as `pr-stage killed by signal <SIGNAL>`, so a kill can be
attributed. If the budget verb fails, the stage is a `runner-error`.

The stage's wall-clock budget (`pipeline.stage_budgets`) does not count the time
its PR waits in the merge queue (#2770). `nightgauge pr merge --issue N` and the
deterministic runner's queue wait record that time in `queue-wait-<N>.json`, from
the moment the PR reaches the queue to the moment the merge call returns, and both
wall-clock enforcers leave it out. Time before the enqueue, such as review fixes,
still counts. See
[GUARDRAILS_AND_BUDGETS.md](GUARDRAILS_AND_BUDGETS.md#per-stage-non-usd-budgets-1652).

### Bounded mergeability wait (Issue #1933)

GitHub computes `mergeable` **asynchronously** and answers `UNKNOWN` for the
first seconds after a PR is created or pushed to. pr-merge starts seconds after
pr-create, so the first snapshot of a pipeline-authored PR routinely carries no
verdict yet.

`UNKNOWN` is the **absence** of a verdict, not a negative one — but every
downstream test read it as negative. `Decide` tests `mergeable != MERGEABLE`
first, so a value GitHub was still computing outranked every other signal and
punted `not-mergeable: UNKNOWN`; `mergeBlockedByPendingCI` demands `MERGEABLE`
too, so the #297 CI wait below **never got its turn at all**. The LLM path then
babysat CI to green — the single largest line in the run — for work the
deterministic path does for free once the verdict lands.

The runner now polls for the verdict before `Decide` reaches one:
`DefaultMergeabilityPolls` × `DefaultMergeabilityPollInterval` = 10 × 2 s = 20 s.
Its own budget, deliberately short — mergeability resolves in seconds, unlike
CI, which takes minutes and gets the far larger budget below. The wait stops as
soon as the verdict lands or the PR leaves `OPEN`; a transient fetch error keeps
it alive (the budget bounds it, not the first bad response) while a rate limit
surfaces immediately, as elsewhere in this path.

Exhausting the budget punts **`mergeability-unresolved`**, deliberately distinct
from `not-mergeable: CONFLICTING`: a punt must never report a conflict the
runner did not observe. A real `CONFLICTING` verdict is never waited on — it is
a verdict, and waiting would only delay the LLM path that has to resolve it.

This is a race, so it is not observable on every run: a snapshot that happens to
arrive after GitHub finished computing takes the deterministic path and looks
correct. See `prmerge_mergeability_1933_test.go`, which pins the losing side.

The wait doubles from 2 s to a 16 s cap over 10 polls, about two minutes (#2730).
It also runs after the CI wait, because a PR read just after its base moved is
`UNKNOWN` again, and that read used to reach `Decide` and punt. The two waits
alternate, up to `github.MergeSettlePasses` (three) CI waits per run plus one per
[branch update](#branch-update-for-a-behind-pr-4362), so `Decide` never sees
`UNKNOWN`. A run whose CI is still pending once every CI wait is spent punts
`ci-wait-timeout` (#3063).

### Branch update for a BEHIND PR (#4362)

On a base that requires pull requests to be up to date, any other merge leaves a
waiting PR `BEHIND`. When that is the only blocker (`MERGEABLE`, no failed check,
review not blocking), the runner updates the PR itself, with no model session:

1. It calls the forge's update-branch endpoint, which merges the base into the
   PR branch. It never rebases or force-pushes. The request goes to the repository
   in the judged PR's `url` and sends the judged head as `expected_head_sha`, so the
   forge refuses it when someone pushed in between (#4367). The runner refuses it
   first, as `branch-update-failed`, when that repository or head is unknown, or when
   `pr_url` in `pr-{N}.json` or the run's repository names another one. A run
   repository without an owner is compared by name; an empty one is not compared.
2. It waits until the PR's head commit changes, within one mergeability budget,
   because GitHub accepts the request and merges later.
3. It waits for mergeability and CI on the new head, then decides again.

On a base with a merge queue, a `BEHIND` PR that the queue already accepts is
enqueued as it is, with no update (#4366): the queue tests it on top of its base,
so an update would only add a CI run. The runner re-reads the queue status and
applies `github.ClassifyEnqueueReadiness` to it, for the same head commit. The
update still happens when mergeability or checks are unresolved, the head differs
or the status cannot be read. A PR found already in the queue is never updated,
which would eject it; its wait is resumed. A base without a merge queue always
gets the update.

One stage run updates a PR at most `github.MaxBranchUpdates` (three) times,
counted across a [fix hand-back](#fix-hand-back-2504) and a recovery re-run. The
extension starts a new process for each pass, so it reads `branch_updates` from the
result and passes it back as `--branch-updates-used` to `merge` and `recover`.

| Outcome of the update                    | Punt reason                      |
| ---------------------------------------- | -------------------------------- |
| `BEHIND` again after three updates       | `base-kept-moving: …`            |
| The forge reports a merge conflict       | `not-mergeable: CONFLICTING`     |
| The forge is rate-limited                | `rate-limited` (the run defers)  |
| Any other error, or the head never moved | `branch-update-failed: <detail>` |

When a run that updated the branch ends unmerged, it first fast-forwards the
worktree to the new head, so the skill or a rewound feature-dev can push a fix on
top of it.

### Bounded CI wait (Issue #297)

The rollup holds check runs and commit statuses (such as `cla`). The runner
reads a commit status by its context and state, and treats `PENDING`/`EXPECTED`
as still running (`RollupRow.projected` in
`internal/orchestrator/stages/rollup_row.go`, #4272). So a failing status ends
the wait and punts, and a required status counts as present.

pr-merge starts **immediately** after pr-create, so on repos whose CI takes
minutes (the dogfood workspace ~10 min) the PR's first snapshot is `BLOCKED`/`UNSTABLE` with
still-running checks. Pre-#297 the runner punted `dirty-merge-state: BLOCKED` on
**every** such run and the LLM skill "won" pr-merge purely by babysitting CI for
~10 minutes, burning real per-run LLM spend for zero engineering work.

When the **only** thing blocking an otherwise mergeable, conflict-free,
review-clean PR is **in-flight CI** (`mergeBlockedByPendingCI`: `MERGEABLE`, no
`FAILURE`/`ERROR` check, review not blocking, `BLOCKED`/`UNSTABLE` with ≥1
pending check), the runner now **polls until the merge state clears** —
`DefaultCIPollMax` × `DefaultCIPollInterval` = 30 × 30 s = 15 min — instead of
punting. On each poll it re-evaluates: a check reporting `FAILURE`/`ERROR`, a
conflict, or a required review appearing mid-wait ends the wait and punts with
that reason; a `CLEAN` state issues the merge; exhausting the budget punts
`ci-wait-timeout`. A structural blocker (`DIRTY`, `DRAFT`, or
`BLOCKED`/`UNSTABLE` with every listed check concluded) never triggers a wait —
it punts immediately so the LLM path still gets its turn. The classifier and
wait are pure/bounded and unit-tested (`prmerge_test.go`,
`TestMergeBlockedByPendingCI`, `TestDeterministicRunner_CIPending_*`,
`TestDeterministicRunner_NoChecksYet_*`).

#### Zero check runs created yet (Issue #1027)

pr-merge starts **seconds** after pr-create — before GitHub has created a single
check run — so the first snapshot of nearly every run is `BLOCKED` with an
**empty** `statusCheckRollup`. That is neither "pending" (no check to be
pending) nor structural, and pre-#1027 both the Go runner and the extension's
`classifyMergeReadiness` classified it `dirty-merge-state: BLOCKED` and punted
on the single most common transient state, making the deterministic path
unreachable on most real merges (~$1.4/run of LLM babysitting).

`MergeBlockedByPendingCI` now treats `MERGEABLE` + `BLOCKED`/`UNSTABLE` +
review-clean + **zero checks** as "CI not started", i.e. pending. The runner
bounds that case with a **grace window** that is a prefix of the CI budget —
`DefaultCINoCheckGracePolls` × `DefaultCIPollInterval` = 4 × 30 s = 2 min. A
check run appearing inside the window promotes the wait to the full budget;
none appearing punts **`no-checks-created`** so the LLM spend is attributable
and `dirty-merge-state: BLOCKED` stays reserved for a block the deterministic
path actually diagnosed. The window is bounded so a repo with no CI at all
cannot hold the path for the full 15 min.

The predicate is exported and has three callers, which the zero-check change
keeps consistent by construction: `DeterministicRunner.Run` (enter the wait),
`waitForCleanMergeState` (keep waiting), and the Action Center's
`attention.raise` verb (`internal/ipc/attention_raise.go`), which answers "is
this block human-needed?" with **no** for the zero-check window instead of
carding CI-not-started as a branch-protection block.

After issuing the merge call, the runner re-polls (4 × 2 s) for `state == MERGED`
to absorb GitHub's eventual-consistency window. If polls exhaust without
observing `MERGED` — or the post-merge re-fetch errors — the runner **punts**
with `merge-ec-timeout` rather than self-reporting `merged` (#4070). It never
claims a merge it did not observe; the canonical `verifyPRMerged` checkpoint is
the sole MERGED authority.

### Squash commit subject (#2728)

A direct squash passes the subject and body explicitly: `<PR title> (#N)` and
the messages of the PR's non-WIP commits (`gh pr merge --subject --body`,
GraphQL `commitHeadline`/`commitBody`). A sole WIP-preservation commit therefore
never becomes the subject, and no `Nightgauge-WIP` trailer reaches the base.
`enqueuePullRequest` takes no headline, so the queue uses the repository's
squash defaults. Before an enqueue the runner reads them; it never changes
them. Unless they are `squash_merge_commit_title=PR_TITLE` and
`squash_merge_commit_message=PR_BODY`, a PR carrying a WIP-preservation
commit is collapsed to one commit before the enqueue (#2988, #3124): the runner
creates a commit with the head's tree on the fork point whose message is the PR
title plus the non-WIP commits' messages (the same body the direct squash
uses, with no `Nightgauge-WIP` trailer), moves the head ref to it by
compare-and-swap (`updateRefs` with `beforeOid`), waits for checks on the new
head, then enqueues. It lands as `<PR title> (#N)`. Only a complete,
same-repository history is collapsed. A history with one merge commit (for
example a merge from the base) collapses onto the merge base of the base branch
and the head, read from the REST compare endpoint's `merge_base_commit`, the
same base GitHub's squash diff uses (#4099). A fork head, more than one merge
commit, a commit with more than two parents, a merge base that cannot be read,
a commit list longer than the 250 read, a failed commit create or a lost swap
is refused with `squash_defaults`, the PR number and the cause; PRs without a
WIP commit enqueue. To cover those refused
shapes, a repository admin sets the defaults once:

```bash
gh api -X PATCH repos/{owner}/{repo} \
  -f squash_merge_commit_title=PR_TITLE -f squash_merge_commit_message=PR_BODY
```

### Merge-queue-protected base branches (#2214)

When the PR's base branch requires GitHub's merge queue, a direct merge is not
possible: GraphQL `mergePullRequest` is rejected, and `gh pr merge --squash`
enqueues only through auto-merge, which fails where auto-merge is disabled (as
on core, #2225). The runner therefore:

1. **Detects** the queue at the start of the run from `PullRequest.isMergeQueueEnabled`
   (read with `gh api graphql` from the run's worktree). A failed read keeps
   the direct path, so a repository without a queue behaves exactly as before.
   The status is read again before a `BEHIND` PR is
   [updated or enqueued](#branch-update-for-a-behind-pr-4362).
2. **Enqueues** with the GraphQL `enqueuePullRequest` mutation, after every
   pre-merge gate above has passed. A PR that an earlier attempt already
   enqueued is not re-enqueued; the runner resumes the wait.
3. **Waits** for the queue's outcome, polling `state`, `isInMergeQueue` and
   `mergeQueueEntry { state headCommit }` every 30 s for up to
   `pipeline.merge_queue.wait_timeout` (default `90m`) — a budget sized for a
   full CI run on the merge-group commit, not the eventual-consistency budget.
4. **Classifies** the outcome. `MERGED` → `Path: "merged"`, reason
   `merge-queue: merged`. Removal from the queue, an `UNMERGEABLE` entry on a
   `CONFLICTING` PR or a closed PR → `Path: "refused"`, reason `merge-queue-failed: …` naming the
   failing check runs and statuses on the merge-group commit. An expired
   budget → `merge-queue-timeout: …`.

   A removal without failed checks is first checked against the base branch
   (#3253): GitHub can report a merged PR as `OPEN` for minutes after its
   entry is gone. When the merge-group commit is the base head or one of its
   ancestors (`baseRef.compare(headRef: <oid>)` reads `IDENTICAL` or
   `BEHIND`), the wait keeps polling up to 5 minutes for `MERGED` and then
   books the merge (`merge-queue: merged`) with the merge-group commit. The
   stage's backstop re-runs the same compare after the wait. A removal with
   failed merge-group checks is never treated as landed, and a compare that
   cannot be read keeps `merge-queue-failed`. The stage records the
   merge-group commit, and `verifyPRMerged` re-checks it without trusting the
   stage: a PR reading `MERGED` passes; a PR still reading `OPEN` passes only
   when the scheduler's own `MergeGroupOnBase` compare finds that commit on the
   base; a `CLOSED` PR, a commit off the base or an unreadable compare fails
   closed. Once accepted, the post-merge hook's verifier
   (`landedQueuePRVerifier`) reads the PR as `MERGED`, so the issue close and
   board roll-up proceed. None of these fall through to the LLM
   skill: the scheduler fails the stage, and the failure reason carries the
   failing merge-group checks for CI-failure handling and retro. A rate limit
   still defers exactly as below.

   While the PR waits in the queue, each poll that sees it queued re-reads the
   pipeline review comment (#2834). The enqueue gate reads that comment once,
   before the enqueue, so a review posted or edited afterwards used to merge
   unread. A comment newer than the one the gate evaluated (any comment on the
   resume path) is decided by the same enqueue-gate rules: a hold dequeues the
   PR with `dequeuePullRequest` and the run stops with the gate's own path and
   reason, so a fix round punts to the review-fix loop as at enqueue; `file`
   findings are filed and the wait continues. A failed review read never holds.
   If the merge group lands before the dequeue, the merge stands.
   `nightgauge pr merge N` installs the same re-check (#3482) against the
   issue from `--issue` or the `type/N-slug` head branch (none: no re-check).
   It runs no enqueue gate, so the review already on the PR is evaluated on
   the first queued poll; a hold dequeues the PR, keeps the branch, prints
   `held`/`hold_reason` with `--json` and exits non-zero.

   Ahead of the review re-check, each queued poll also re-reads the issue
   state (#3253). `refuseClosedIssue` (#3151) runs only before a direct merge
   or an enqueue, so a PR resumed already in the queue, or one whose issue was
   closed during the wait, used to merge. When the issue reads `CLOSED` and the
   PR body still closes it, the PR is dequeued and refused with
   `issue-closed`; a `Refs #N` body keeps waiting. A failed read never holds.
   `nightgauge pr merge N` installs the same check (#3840), ahead of its review
   re-check and against the same issue, reading the `--owner`/`--repo`
   repository; a hold dequeues the PR, keeps the branch and reports
   `issue-closed`.

5. **Routes a queue-side conflict** (#2611). When the queue reports the PR
   unmergeable, the runner re-reads its mergeability, polling while GitHub
   answers `UNKNOWN`. A `CONFLICTING` PR is refused with
   `merge-queue-failed: merge conflict with <base>: PR #N is CONFLICTING …`,
   and conflict recovery merges the PR's base into it (no force-push): a real
   conflict captures
   `conflict-context-{N}.json` and rewinds to `feature-dev` on the same
   branch; a stale one pushes and re-enqueues. Failed merge-group checks and
   closed PRs keep their reasons and are not routed to conflict recovery.

   Both orchestration paths run the same recovery. The VS Code path reaches it
   through `nightgauge pr-stage recover`. A conflict confined to `CHANGELOG.md`
   files is unioned onto a merge of the base, without an LLM stage. A
   `CHANGELOG.md` deleted on one side and edited on the other is not unioned: it
   goes to conflict recovery like any other file (#4527). Rewinds to
   feature-dev stop at `max_dev_redispatch`, and an unresolved conflict halts as
   `merge_conflict`, naming the files on the card and in the retro (#2841).
   A merge-group code failure (`merge-queue-failed: merge-group code failure: …`)
   takes the same route on both paths: `pr-stage recover --run-id <run>` rewinds
   to feature-dev once per failed check per run with the job's log excerpt in a
   `MERGE_QUEUE_CODE_FAILURE` signal (#3198, #3339). The bound is the Go ledger
   `merge-queue-code-rewinds-{N}.json`, not `max_dev_redispatch`. A second
   removal for the same check, or a call without a run id, escalates and fails
   the run as a plain refusal. `conflict_recovery.enabled` gates conflicts only.
   Before that refusal, pr-merge looks at the last 24 hours of completed runs
   of the same workflow (#3979). When the same job and step also failed in a
   push to the base branch, or in a merge group that does not contain the PR,
   the removal is refused as `merge-queue-base-failure` instead (terminal kind
   `merge_queue_base_failed`): no rewind, and the parked card's **Retry merge**
   re-enqueues the PR once the base is green. A lookup error keeps the code
   verdict. See [AUTO_TRIAGE.md](AUTO_TRIAGE.md).
   When a failed pr-merge parks the issue in In review behind its open PR, the
   scheduler raises a `pr-merge-parked:<repo>#<issue>` Action Center card
   naming the PR and the refusal. Its lifecycle is in
   [AUTONOMOUS_ORCHESTRATOR.md](AUTONOMOUS_ORCHESTRATOR.md#2-board-status-gating).
   An `UNMERGEABLE` entry on a PR that still reads `MERGEABLE` or `UNKNOWN`
   is blocked behind an entry ahead, so the wait continues. If GitHub removes
   that entry while the PR reads `MERGEABLE`, the wait re-enqueues it; once
   the PR reads `CONFLICTING` it fails as above. The wait budget bounds this.

Enqueueing is done only by this Go code (and by `PRService.MergePRWithStrategy`,
which `nightgauge pr merge`, `forge pr merge`, the IPC `pr.merge` method and the
epic merge use — it detects, enqueues and waits the same way, ignoring the
requested strategy because the queue's merge method applies). Agents remain
barred from `gh pr merge --auto`.

Post-merge verification (#2055) needs no change: the commit a queue lands is
the merge-group commit, whose tree differs from the PR head's, so the
tree-mismatch rule applies and the verdict rests on the required checks the
`merge_group` run reported on that commit.

### Enqueue review gate (#2730)

The Nightgauge review arrives as an issue comment, `<!-- nightgauge:pr-review -->`,
from `github-actions[bot]`. It is not a pull request review, so `reviewDecision`
never reflects it. The gate reads the newest such comment immediately before
either merge path, and `pr-stage review-gate` runs the same code for the LLM stage.
A comment from anyone else is ignored, and a PR with no review comment proceeds.
The gate does not wait for a review that has not been posted.

| Class    | Findings                                                                                             | Effect                           |
| -------- | ---------------------------------------------------------------------------------------------------- | -------------------------------- |
| `hold`   | Every `blocker`; a `correctness` `major` anchored on `README*`, `docs/**`, `packages/*/package.json` | Stops the enqueue, earns a round |
| `file`   | Any other `major`                                                                                    | Filed as an issue, then merged   |
| `ignore` | `nitpick`                                                                                            | Nothing                          |

The `hold` rule is how a documented user path is detected. It is a path and
severity test on purpose, because a semantic judgement would need a model on the
zero-token path. It can miss a broken path described in a finding anchored
elsewhere, and it can hold on a harmless docs finding. The round cap bounds that.

| Verdict       | Meaning                             | Outcome                                                                                   |
| ------------- | ----------------------------------- | ----------------------------------------------------------------------------------------- |
| `enqueue`     | Nothing holds                       | Files `file` findings, then merges                                                        |
| `fix-round`   | A hold finding, with rounds left    | Punt `review-fix-needed` to the LLM                                                       |
| `hold-at-cap` | A hold finding after two rounds     | Refused `review-round-cap`                                                                |
| `wait-round`  | A fix round is open                 | Refused `review-fix-in-progress`                                                          |
| `unreadable`  | The review or ledger could not read | Punt `review-read-failed`, or refused `review-unparseable` when the comment did not parse |

`MaxReviewFixRounds` is 2, a constant. The LLM stage wraps its fix in
`pr-stage review-round begin|end`, and `begin` refuses past the cap. Rounds live
in `pr-merge-review-{N}.json`, in the pipeline state directory, so a re-dispatch
inherits the count. An open round older than 60 minutes no longer holds the
enqueue, so a killed stage cannot wedge the PR, but it still counts.

A hold finding in a comment older than the last round's end is one that round
answered, so the new head enqueues without waiting for the review to catch up.
A round whose fix was not pushed is therefore left open: ending it would merge
the PR with the finding unfixed.

Open `file` findings are filed before the merge call, through the same machinery
as `followup materialize` and under the same
[Rule 5](SELF_IMPROVEMENT_BOUNDARIES.md#rule-5-autonomous-issue-filing-is-governed)
controls. A finding the gate cannot track refuses the merge with
`review-filing-failed`, including one over `follow_up_filing.max_per_run`. Filed
findings are recorded in the ledger, so a retry does not file twice. In report
mode nothing is filed (the parent's body is read, best effort, so
tracked-by-parent applies): every finding, tracked or not, goes to
`discovered-work-{N}.json` and the merge proceeds, because that mode is the
operator's choice.

### Check-named criteria at merge (#3424)

After the CI wait, the review gate and the steering re-check, and before the
closed-issue gate and either merge path, the runner re-judges the criteria
the PR body left open under `## ⚠️ Unmet acceptance criteria`. A criterion
whose code span names a check in the status rollup (exact name, case and
surrounding space ignored) is judged by that check's conclusion. A named
check that concluded anything but `SUCCESS` makes it unmet. It is met only
when the checks are the whole claim: every code span names a check on the PR
(a ref after `against`, `on` or `branch` aside), the rest says no more than
that they pass (`` `lint` passes ``, ``the `unit` and `e2e` checks are green``),
and every named check concluded `SUCCESS`. Where rows share a name (re-runs,
matrix legs), the worst conclusion wins. A criterion is left as pr-create
wrote it, `❔ not verifiable`, with the PR keeping `Refs #<N>`, when it names
no check on the PR, when a named check is still running, or when it asks for
more than the checks. A criterion pr-create booked `❌ unmet` is never
re-judged.

A met criterion moves to `## Acceptance criteria` as
``- ✅ met: <text> (this PR — pr-merge: check `X` concluded SUCCESS on PR #P)``.
An unmet one gets its status line rewritten to `_❌ unmet — pr-merge: …_`.
The unmet section is dropped when nothing is left in it. The body is then
promoted to `Closes #<N>`, and `pr-{N}.json` records `closes_issue: true`,
only when all of these hold:

- the post-merge hook's own remainder rule (`hooks.RemainingCriteria`) leaves
  nothing;
- no unmet section remains;
- every unchecked issue criterion appears in `ac-reconcile-{N}.json`.

So post-merge closes the issue, ticks the boxes the PR reports met, and posts
no partial-delivery comment. The body is edited once, before the merge or the
enqueue.

Failures leave `Refs`. A PR that already closes the issue, a PR the AC
backstop demoted, a client that cannot read or edit bodies, or a failed PR-body
read or edit leaves the body as it was. A failed issue-body read still records
the re-judged verdicts but keeps `Refs`.

### Rate limits

A `429` / `rate limit exceeded` error from `gh pr view` or `gh pr merge` is
**not retried inside the deterministic path** (ADR-004) — the runner returns
`Path: "punt"` with `Reason: "rate-limited"`.

**The scheduler no longer falls through to the LLM path on a rate-limit punt
(ADR-006, Issue #3976).** The skill would only re-shell `gh pr merge` into the
same exhausted bucket — a near-certain re-failure that burns $5–$25 of tokens
and can leave the issue stuck "In review". Instead the scheduler fails the stage
with a `github-quota-low` marker, which `ClassifyTerminalKind` routes to
`TerminalKindGitHubQuotaLow` and the autonomous scheduler handles via the #3896
environmental-recovery path: a **GLOBAL** GitHub-quota cooldown until the bucket
resets, the issue reverted to **Ready**, **no** lifetime-failure-cap increment,
and **zero** LLM tokens. The post-condition reconcile gate (#3835) still runs
first, so a merge that actually landed (merge call succeeded, only the re-poll
was throttled) is reconciled to success rather than deferred.

pr-create gets the same treatment: its GitHub calls go through the in-process
client (already rate-limit-aware via #3976), but if a punt reason still carries a
rate-limit signal the scheduler defers it identically rather than spending the
LLM path.

### Failure modes

| Reason                                      | Cause                                                                                                                                                              | What happens                                          |
| ------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------ | ----------------------------------------------------- |
| `no-pr-context-file`                        | `pr-{N}.json` missing (pr-create did not write it)                                                                                                                 | Punt → LLM                                            |
| `pr-context-invalid-json`                   | Corrupted pr-{N}.json                                                                                                                                              | Punt → LLM                                            |
| `pr-context-missing-pr-number`              | pr-{N}.json present but `pr_number` is empty/zero                                                                                                                  | Punt → LLM                                            |
| `gh-unavailable`                            | `gh` CLI not on PATH                                                                                                                                               | Punt → LLM                                            |
| `rate-limited`                              | GitHub or `gh` rate limit                                                                                                                                          | Defer → cooldown (ADR-006)                            |
| `unexpected-error: …`                       | Anything else from `gh`                                                                                                                                            | Punt → LLM                                            |
| `merge-call-failed: …`                      | Pre-flight passed but `gh pr merge` returned non-zero                                                                                                              | Punt → LLM                                            |
| `not-mergeable`                             | `mergeable != MERGEABLE`                                                                                                                                           | Punt → LLM                                            |
| `dirty-merge-state`                         | `mergeStateStatus != CLEAN`; `BEHIND` only when no GitHub client can update it and no merge queue accepts it                                                       | Punt → LLM                                            |
| `base-kept-moving: …`                       | `BEHIND` again after three branch updates in one stage run, and no merge queue accepts it                                                                          | Punt → LLM                                            |
| `branch-update-failed: …`                   | The forge refused the branch update, the head never moved, or the PR's repository or head is unknown or not the one `pr_url` or the run names                      | Punt → LLM                                            |
| `failed-ci-checks: <name>`                  | At least one `FAILURE` or `ERROR` check                                                                                                                            | Punt → LLM                                            |
| `review-not-approved: …`                    | `REVIEW_REQUIRED` or `CHANGES_REQUESTED`                                                                                                                           | Punt → LLM                                            |
| `merge-ec-timeout: …`                       | Merge call succeeded but post-merge re-fetch errored or never observed `MERGED`                                                                                    | Punt → LLM (see #4070)                                |
| `merge-queue-failed: merge conflict with …` | Queued PR removed because it conflicts with its base                                                                                                               | Changelog union, else conflict recovery → feature-dev |
| `merge-queue-failed: …`                     | Queued PR removed from the merge queue (failed group, unmergeable, closed); a check-less removal whose merge-group commit is on the base is merged instead (#3253) | Stage fails, no LLM                                   |
| `issue-closed`                              | Issue closed before the merge or while queued, and the PR body closes it                                                                                           | Refused; a queued PR is dequeued first                |
| `merge-queue-timeout: …`                    | Queued PR not merged within `pipeline.merge_queue.wait_timeout`                                                                                                    | Stage fails, no LLM                                   |
| `review-fix-needed: …`                      | A hold finding, with fix rounds left                                                                                                                               | Punt → LLM, one fix round                             |
| `review-round-cap: …`                       | A hold finding after `MaxReviewFixRounds`                                                                                                                          | Stage fails, no LLM                                   |
| `review-fix-in-progress`                    | A fix round is open                                                                                                                                                | Stage fails, no LLM                                   |
| `review-unparseable: …`                     | A review comment did not parse                                                                                                                                     | Stage fails, no LLM                                   |
| `review-filing-failed: …`                   | An open finding could not become an issue                                                                                                                          | Stage fails, no LLM                                   |
| `review-read-failed: …`                     | The review or its ledger could not be read                                                                                                                         | Punt → LLM                                            |
| `merge-queue-enqueue-failed: …`             | `enqueuePullRequest` returned an error                                                                                                                             | Stage fails, no LLM                                   |

> **#4070 — no self-reported merge on post-verify failure.** The deterministic
> runner used to return `PathMerged` when the post-merge re-fetch _errored_
> (logging a "post-verify warn"). That was a phantom-success risk: a masked
> fetch failure could close the issue on an unconfirmed merge. The runner now
> **punts** (`merge-ec-timeout`) on any post-verify failure, deferring the
> MERGED verdict entirely to the canonical scheduler checkpoint below.

## When the LLM path runs

The skill at `skills/nightgauge-pr-merge/SKILL.md` runs unchanged when:

- The deterministic runner punts (any of the reasons above).
- The runner is explicitly disabled (no production code path disables it
  today, but `Scheduler.WithPRMergeRunner(nil)` will skip it for tests).

The skill is responsible for content-heavy work that the deterministic path
cannot author:

- Resolving real merge conflicts. Step 6.1.5 merges the base into the PR branch
  and pushes with `nightgauge git push-branch`, never a rebase or force-push
  (#2752). When the skill cannot land a merge conflict in-place, it no longer triggers a blind fresh-branch restart that
  discards the dev work. It captures `conflict-context-{N}.json` (conflicting
  files + both sides) and emits a `CONFLICT_RESOLUTION_NEEDED` feedback signal,
  **preserving the branch**; the `conflict-recovery-loop` recovery action then
  re-dispatches feature-dev on the same branch to resolve it (#4072). See
  [AUTO_TRIAGE.md](AUTO_TRIAGE.md#conflict-recovery-loop-4072) and
  [FEEDBACK_LOOPS.md](FEEDBACK_LOOPS.md#conflict-resolution_needed-4072).
- Future: opt-in release-note authoring (out of scope for #3264).

### Fix hand-back (#2504)

The skill fixes. It does not wait for CI and it does not merge after a fix.
When it pushes a CI fix, a transient re-run, or a freshness merge, it writes
`pr-merge-fix-{N}.json`
(`{"result":"fix-pushed","pr_number":P,"head_sha":"<sha>","attempt":k}`) and
exits 0. Both orchestrators consume it the same way: the Go scheduler
(`runPRMergeSkillWithFixHandback`) and the extension's `HeadlessOrchestrator`
(`runPrMergeSkillWithFixHandback`, #2833). Each deletes the marker and runs the
deterministic runner again. The runner waits for CI as described
in [Bounded CI wait](#bounded-ci-wait-issue-297), then merges or enqueues.

| Runner result after the fix         | Stage outcome                                 |
| ----------------------------------- | --------------------------------------------- |
| merged                              | success; `execution_path` stays `llm`         |
| `failed-ci-checks`, attempts remain | skill runs again with the new failure         |
| `failed-ci-checks`, budget spent    | fails with `auto-fix-exhausted: <reason>`     |
| still behind its base (below)       | fails with the reason alone                   |
| any other punt                      | fails with `auto-fix-exhausted: <reason>`     |
| rate-limited or refused             | same handling as the first deterministic pass |

A `BEHIND` PR is [updated](#branch-update-for-a-behind-pr-4362) after a hand-back
too. An update is not a fix attempt, so `base-kept-moving`, `branch-update-failed`
and `dirty-merge-state: BEHIND` are never reported as an exhausted auto-fix.

`pr.auto_fix_max_attempts` (default 2, env
`NIGHTGAUGE_PR_AUTO_FIX_MAX_ATTEMPTS`) caps how many skill sessions run.
`pr.ci_check_timeout` (seconds, env `NIGHTGAUGE_PR_CI_CHECK_TIMEOUT`) sets the
runner's CI wait. When it is unset, the built-in 15-minute budget applies.
Tokens and cost are summed across the sessions. Without a marker, the skill's
own result stands.

## Phase reporting on both routes (#1247, #1397)

A deterministic stage has no model in the loop, so it emits none of the
`<!-- phase:start … -->` markers the extension parses, and `phaseInference`
covers only `feature-dev` / `feature-planning`. Before #1247 that showed as a
`pr-merge` stuck at 0/14 for its whole run and then rendering all fourteen
phases `skipped` on success. The runners now report their waypoints directly
through `stages.PhaseReporter`.

There are **two routes to these runners**, and both must report:

| Route                                                             | Reporter                     | Sinks                                                 |
| ----------------------------------------------------------------- | ---------------------------- | ----------------------------------------------------- |
| Go scheduler (`runPipeline` → `s.prMergeRunner`)                  | `deterministicPhaseReporter` | `RuntimeState.PhaseHistory` + live IPC events         |
| VS Code (`HeadlessOrchestrator` → `nightgauge pr-stage … --json`) | `orchestrator.PhaseRecorder` | the CLI's stderr stream + the result's `phases` array |

#1247 instrumented only the first. The second runs the SAME runners in a
separate process, where there is neither a `RuntimeState` to write to nor a
live callback to fire, so it still showed 0/14 — the dual-path-drift class, on
the route an ordinary VS Code user takes.

`nightgauge pr-stage create|merge --json` now reports phases **two ways, and
both are load-bearing**:

- **A live stream on stderr.** Each transition is written the moment it is
  reported, as `@@nightgauge-phase@@{json}`. This is what makes a counter move:
  the runner waits out in-flight CI on a 30s × 30 budget, so a consumer that
  learned the phases only at process exit would sit at 0/14 for up to fifteen
  minutes and then jump to the end — the symptom, not a fix for it. stdout
  stays exactly one JSON object, which is why the live channel is stderr and is
  sentinel-prefixed.
- **A `phases` array in the result.** The ordered transitions with their
  terminal states. This is the durable authority, and the fallback when nothing
  streamed. The extension applies the array **only** when the stream was
  silent — they carry the same data, so applying both would record every phase
  twice.

The sentinel is a literal in two languages (`PhaseStreamPrefix` in
`internal/orchestrator/phase_recorder.go`, `PHASE_STREAM_PREFIX` in
`packages/nightgauge/src/services/prStagePhaseStream.ts`). Its failure
mode is **silent** — a changed prefix does not error, the reader just stops
recognising phase lines and the tree returns to 0/14 — so
`TestPhaseStreamPrefixParityWithTypeScript` reads the TS source and fails on
drift.

`TestPhaseRecorderMatchesTheSchedulerReporter` tees one real runner run into
both reporters and requires the resulting durable records to be **identical**,
rather than merely requiring that each route produces something.

**On a punt**, no skips are written and the phase the runner was inside is
recorded `failed`, so the skill's own markers continue without contradiction.
The `skipped` status is reserved for the explicitly off-path phases on a
deterministic **success** — a true statement that the stage decided not to run
them.

## Telemetry

Per-stage `execution_path` is recorded on `V2StageDetail` (Go) /
`HistoryStageDetail` (TS Zod). Values:

- `"deterministic"` — the deterministic path completed the stage.
- `"llm"` — the deterministic path punted; the skill ran.
- _absent_ — record predates PR #3264; readers MUST treat as
  `unknown` rather than defaulting.

`punt_reason` (Issue #297) sits alongside `execution_path` on both
`V2StageDetail.PuntReason` (Go) and `HistoryStageDetail.punt_reason` (TS Zod).
It carries the machine-readable reason the deterministic path declined —
`missing-dev-context`, `dirty-merge-state: BLOCKED`, `ci-wait-timeout`,
`no-checks-created`, … — and
is present **only** when `execution_path == "llm"` and a deterministic hook
actually ran and punted (absent on deterministic successes and on stages with no
deterministic hook). This closes the diagnosis gap that made #288 take forensic
session-log archaeology: the history JSONL now answers **why** the expensive path
ran. The Go runtime is the sole history producer: native Go paths call
`RuntimeState.RecordExecutionPath` / `RecordStagePuntReason`, while the TS
`HeadlessOrchestrator` sends its per-stage execution-path map through
`pipeline.notifyComplete`; both inputs converge on Go's `BuildV2Record`.

> **Root cause of #297 — which orchestrator actually runs.** The Go
> deterministic-first hooks (`tryDeterministicPRMerge`/`tryDeterministicPRCreate`,
> `scheduler.runPipeline`) fire on the `nightgauge run` CLI and IPC-`StageRunner`
> paths. The VSCode **autonomous / concurrent** dogfood runs execute through the
> legacy TS `HeadlessOrchestrator.runPipeline` (one per `ConcurrentPipelineManager`
> slot, in each issue's `.worktrees/issue-N`), which drives its own stage loop and
> **never round-trips the Go scheduler** — so the Go hooks (and #288's
> `stageWorkspace` fix) never applied to those runs. `HeadlessOrchestrator` has a
> deterministic short-circuit only for `issue-pickup`; its pr-create/pr-merge
> stages always ran the LLM skill, and its post-stage `tryDeterministicMergeFallback`
> requires an already-`CLEAN` merge state so it declined on pending CI. Migrating
> the HeadlessOrchestrator pr stages to a deterministic-first attempt (reusing the
> shared classifier `orchestrator/stages/prMergeReadiness.ts` and the Go runner's
> bounded CI wait) is the dogfood cost fix; #297 lands the observable decision,
> the CI-wait on the canonical Go runner, and the shared decision core.

> **Dogfood cost fix landed — Issue #300.** `HeadlessOrchestrator.runPipeline`
> now runs pr-create/pr-merge **deterministic-FIRST** via a new
> `nightgauge pr-stage <create|merge>` CLI seam
> (`cmd/nightgauge/pr_stage.go`). That verb constructs the **exact** runners the
> Go scheduler uses (`orchestrator.NewDefaultPRCreateRunner` /
> `stages.NewDeterministicRunner`) — including the rich-body render (create) and
> the bounded CI-wait (merge) — so there is no second, divergent decision matrix
> in TypeScript. `HeadlessOrchestrator.runDeterministicPrStage` invokes the verb
> with `--workdir <worktree>` (the #288 context-locality contract: pr-{N}.json
> and dev/validate context live only in the worktree on concurrent runs) and
> reacts to the small JSON contract exactly like the scheduler:
>
> - **created / merged** → record `execution_path="deterministic"`, complete the
>   stage, and SKIP the LLM skill (~$0), still flowing through the normal
>   post-success gates (`verifyPostCreateState` / `verifyPostMergeState`,
>   context validation, outcome recording).
> - **punt** → record `execution_path="llm"` + `punt_reason`, then fall through
>   to `executeSkill` exactly as before (no behavior regression).
> - **rate-limited** → **DEFER**: never run the LLM into an exhausted GitHub
>   bucket (#3976); trip the rate-limit breaker and fail the stage with a
>   `[github-quota-low]` marker that routes to the transient cooldown path.
> - **refused** (pr-merge) / **blocked** (pr-create, #3419) → fail the stage
>   with no LLM fallthrough; `blocked` means a recorded `security_scan` gate
>   stop still holds after the rescan (see PR_CREATE_STAGE.md).
>
> Fails **open**: any binary-resolution / parse / subprocess error returns the
> `llm` outcome so the pipeline degrades to the pre-#300 behavior. The CLI verb
> writes `reviewers: []` into pr-{N}.json (required non-null by the SDK
> `PRContextSchema` the TS path validates, which the Go-only scheduler path never
> ran).

`execution_path` is part of the local history record. Optional telemetry
integrations receive only fields present in their documented public schema; the
local value must not be assumed to upload automatically.

When the deterministic path lands a merge, the scheduler also emits a
`stage_deterministic` `pipeline_event` with metadata:

```json
{
  "path": "merged",
  "pr_number": 1234,
  "pr_state": "MERGED",
  "reason": "already-merged",
  "duration_ms": 1234
}
```

When the deterministic path **punts** to the LLM, the scheduler emits the
companion `stage_punt` `pipeline_event` (Issue #297) so the decision is
observable on **both** outcomes, not just success:

```json
{
  "execution_path": "llm",
  "reason": "dirty-merge-state: BLOCKED"
}
```

Dashboards group on `stage_name + execution_path` to surface the cost split.
A populated chart panel is a follow-up issue (see ADR-005); the data field
ships in #3264.

## Post-stage gate

### `verifyPRMerged` — the single fail-closed MERGED authority (#2843, #4070)

`Scheduler.verifyPRMerged` (Go) is the **sole** authority on whether pr-merge
actually landed. It runs through `verifyPRMergeForStage` after **every**
pr-merge attempt — deterministic or LLM, on the normal success tail and on the
budget-shipped fast-advance — "regardless of which path produced the result".
No other code path may report merge success. The deterministic runner returns
`PathMerged` after observing `MERGED` itself, with one exception: a landed
merge-queue merge (`merge-queue: merged`) booked while the PR still reads
`OPEN`, which this checkpoint re-verifies (step 3). A post-verify _failure_
punts (see #4070 note above), so this checkpoint is unavoidable.

Its fail-closed contract:

1. Parse the PR URL from runtime (`PullRequestURL`). Empty URL / nil client → trust the
   upstream result (test/mock seams; defense-in-depth, not the only gate).
2. `GetPR`. When `state == MERGED`, pass. It also reads the linked issue
   (`GetIssue`); a still-OPEN issue is only logged, because the post-merge
   path (`checkEpicCompletion` → `EvaluatePostMerge` → `CloseIssue`) owns the
   close and runs after this checkpoint.
3. When `state != MERGED` and the stage recorded a landed merge-queue merge
   for the PR (`acceptLandedQueueMerge`, #3253), pass only when the PR reads
   `OPEN` and the scheduler's own `MergeGroupOnBase` compare finds the recorded
   merge-group commit on the base. A `CLOSED` PR, a commit off the base or an
   unreadable compare drops the record and falls through to step 4. An
   accepted record is kept as verified, so `landedQueuePRVerifier` reads the PR
   as `MERGED` for the post-merge hook.
4. Otherwise classify and **name the precise blocker**, reusing
   the deterministic runner's reason vocabulary so telemetry buckets are
   identical across both paths:
   - `mergeable == CONFLICTING` → `not-mergeable: CONFLICTING`
   - `mergeStateStatus ∈ {DIRTY, BEHIND, BLOCKED, UNSTABLE}` →
     `dirty-merge-state: <status>`
   - `reviewStatus ∈ {REVIEW_REQUIRED, CHANGES_REQUESTED}` →
     `review-not-approved: <status>`
   - otherwise → `unflipped (state=<state>)`
5. Return `(false, "<blocker>")`. The scheduler routes that reason verbatim
   into `runtime.SetStageError` **and** the `stage_error` telemetry `Metadata`,
   then returns before `pipelineSuccess = true`. The deferred failure block
   records `outcome=failed` and reverts the sub-issue board status to **Ready**
   (never Done); the linked issue is **never closed** on a non-merge. The named
   blocker is the explicit handoff that sibling **#4073** consumes to surface
   the epic-level stall alert.

**Inconclusive-on-transient-error policy.** A `GetPR`/`GetIssue` error
(eventual consistency, transient API failure) must **not** flap the pipeline
into a hard failure — it is treated as inconclusive (log + trust the upstream
MERGED signal), matching the empty-URL / nil-client tolerance. Only an
_observed_ non-MERGED PR that is not a verified landed queue merge fails closed.
`MergeStateStatus` is fetched on the PR (added to the GraphQL selection in
#4070) precisely so this classifier can distinguish a clean-but-unflipped PR
from one blocked by a dirty/behind/blocked merge state.

### `HeadlessOrchestrator.verifyPostMergeState` (TS / IPC path)

`verifyPostMergeState` runs after either path on the VSCode-IPC route. It is a
thin shell over the Go `PrMergeGate` and shares the same MERGED semantics as
`verifyPRMerged`. Its contract:

1. Read `pr-{N}.json` for the PR number. Skip silently if absent.
2. Poll `gh pr view <N> --json state,statusCheckRollup` up to
   `EC_MAX_POLLS` × `EC_POLL_INTERVAL_MS` until `state == MERGED`.
3. Return an `Error` if the gate fails (state != MERGED at terminal attempt).
4. Log a warning when the merged PR has failing CI checks (the merge already
   landed; failing here would just leave the pipeline in a broken state).

The PR-#3260 inline merge fallback was removed in PR #3264 because the
deterministic path now performs the merge before this gate runs. This
function reverts to a pure post-state assertion.

## Post-merge state reconciliation (#3979 / #3980 / #3981)

Closing the issue is not the end of post-merge state. GitHub's native
auto-close keyword does not move the project board, does not walk the epic ↔
sub-issue tree, and only fires for the exact issues a PR enumerates. Three
production gaps followed from that:

- **#3981** — a just-closed issue lingers on the board as "In progress" / "Ready"
  because nothing syncs its Status to Done.
- **#3980** — an epic stays OPEN after its last sub-issue closes when the subs
  closed in separate, non-epic PRs (the cascade never fires).
- **#3979** — an epic-umbrella PR closes the epic but leaves its sub-issues OPEN,
  and the autonomous picker re-spawns them into conflicting PRs.

`hooks.EvaluatePostMerge` (the `nightgauge hook post-merge` deterministic
path and the in-process scheduler share it) now reconciles all three after the
issue closes:

1. **Sync to Done** — the merged issue's own board Status is set to Done
   (`BoardSyncer`, when a project is configured).
2. **Close orphaned subs** — if the merged issue is itself an epic, its open
   sub-issues are closed via `EpicService.CloseOrphanSubs`, **guarded by
   `stateReason`**: only an epic closed as `COMPLETED` has its subs closed; an
   epic closed as `NOT_PLANNED` (cancelled) leaves its subs untouched.
3. **Auto-close parent epic** — unchanged (`AutoCloseSingle`), now one step of
   the same fan-out.

The hot path self-heals the common case at merge time — but ONLY for merges the
pipeline itself performed, and manual `gh pr merge --squash` is the routine
path per `AGENTS.md`. `EpicService.ReconcileBoard` is the board-wide backstop:
it sweeps every board item and applies the same three rules idempotently.

It runs two ways, and both call the same implementation:

- **Automatically** (#656) — `AutonomousScheduler.reconcileEpicRollup` runs it
  once per board at the top of the autonomous cycle, paced to
  `epicRollupReconcileInterval` (30m) rather than the cycle cadence, and
  deliberately **above** the free-slot gate so a saturated fleet still
  converges. A repo whose project number does not resolve is skipped with a log
  line — never swept against a guessed board. Failures are logged and
  non-fatal.
- **On demand** — for an immediate sweep:

  ```bash
  nightgauge project reconcile --project <N>
  ```

Before #656 only the CLI verb existed, so epic rollup was a property of _who
merged_ rather than of the board: hand-merged work left its parent epic open
indefinitely. The author-side prevention for #3979 lives in the pr-create
skill: an epic-umbrella PR must enumerate `Closes #sub` for every shipped sub,
not just `Closes #epic`.

## Post-merge verification of the base branch (#1249)

**Since #2055 the PR run is the gate.** `main`'s ruleset sets
`strict_required_status_checks_policy`, so the squash commit's tree is the tree
the PR head's required checks passed on, and the full suites no longer re-run
on push to `main`; only CodeQL and the `cache-warm` job do. When the forge can
tie the merge commit to its merged PR (`internal/github.GetMergeProvenance`),
`VerifyMergeCommit` decides through `internal/github.EvaluateMergedCommit`:

1. the merge commit's tree must equal the PR head's tree;
2. every required check on the PR head must have passed;
3. every other check on the merge commit must be green. Still running keeps
   the poll going. `cache-warm` is informational
   (`internal/github.InformationalCheck`): it tests nothing, so it never fails
   the verdict or holds the wait. CodeQL's merge-commit runs
   (`internal/github.CodeQLCheck`: the `Analyze (…)` jobs and the `CodeQL`
   check) are informational too, because the PR's required CodeQL run
   analysed the same tree: they appear in the reasons, never fail the verdict
   and never hold the wait. On the tree-mismatch path below they count. An empty list is `pending` for
   `MergeCommitCheckGrace` (5 min) after the merge and passes after that,
   because a repository that runs nothing on push has nothing to wait for.
   When the workflows at the merge commit are read and none can run on a push
   to the base branch (`internal/github.NoPushWorkflows`, #2061), an empty list
   passes at once. A `paths` filter, a branch pattern the parser does not
   model, or any read or parse failure keeps the grace.

If the trees differ (a ruleset bypass), or the commit has no merged PR, the
merge commit must carry every required check itself, the rule described below.
Where the suites no longer run on push that reads `pending` inside the grace
and `red` after it, once no required check is running there: the landed tree
was never tested, and the card names the remedy (run the suites on `main` via
`workflow_dispatch`). The required set is the merged PR's base branch's; if it
cannot be read the verdict is never `green`. The hook result's `mainChecks` carries
`prNumber`, `prHeadSha` and `treesMatch`. The rest of this section describes
the merge-commit rule, which still applies in those two cases.

`AGENTS.md` stated the rule at #1249: _a green PR check is a prediction; `main`'s own run
is the observation._ Until #1249 only interactive sessions honoured it — the
pipeline verified the PR reached `MERGED`, captured the merge SHA, and stopped.
The three failure classes the PR gate structurally cannot see (nondeterministic
tests, merge skew, environment differences) were invisible to the pipeline, and
a red `main` was found by an operator reading the Actions tab.

`hooks.EvaluatePostMerge` now ends with `hooks.VerifyMergeCommit`: a bounded poll
of **every check context on the merge commit** — all check runs and all commit
statuses, every page of each — evaluated in the operator's three-number order —

1. `total > 0` — an **empty** check-runs list is _never_ green. GitHub creates
   check runs seconds after a push, so an empty list right after a merge means
   CI has not started, not that there is nothing to fail (the #1027 lesson,
   applied on the post-merge side). Bounded by a no-check grace (2 min).
2. `pending == 0` — a queued or running check has no conclusion; only once every
   run has concluded are conclusions read at all.
3. `bad == 0` — then a conclusion outside `success` / `skipped` / `neutral`
   (AGENTS.md's filter verbatim, so `cancelled` counts) makes the verdict `red`.

**A fourth assertion now runs before these three (#1540), not after them.**
`total`/`pending` are counted only from whatever check-runs the rollup
happened to return — so a required check **absent from the response
entirely** never contributes to either number, and step 2 can read
`pending == 0` on a tree that is not actually finished. This was observed
directly: `total_count=16` with zero pending while `lint` and `publication
boundary` were still `in_progress`, simply missing from the rollup.
`VerifyMergeCommit` now resolves the branch's required-check set once, up
front, and — once the three numbers above would otherwise call the verdict
final — asserts that every required name is **positively present** in the
rollup (`internal/github.MissingRequiredChecks`, the same primitive
`internal/github.EvaluateChecksComplete` uses for the PR gate). A required
check missing from the response holds the verdict at `pending`, exactly like
a check still `in_progress`, regardless of what the three numbers say about
whatever the rollup did return.

**The hook and `nightgauge ci checks-complete` are one implementation
(#1674, #1681).** Both read the commit through
`internal/github.CIService.GetCommitChecks` and decide through
`internal/github.EvaluateMergedCommit`, which applies
`internal/github.EvaluateCommitChecks` when the merge commit is its own
evidence. A required context can be published on
either GitHub status surface — a CLA status is a commit status, not a check
run — and a commit can carry more than one page of either. A reader of check
runs alone, or of the first page alone, found such a required context
permanently absent, so the hook waited out its whole budget on a commit
`checks-complete` called green. `checks-complete` additionally cross-checks
the per-SHA workflow runs; the hook does not, so a workflow waiting on a manual
approval cannot hold it.

The verdict vocabulary is closed — `green` | `red` | `pending` | `no_checks` |
`error` | `skipped` — and only `red` is a failure. `error` means the checks
could not be read (authentication, network, rate limit, 5xx, an unparseable
response): the hook reports that it could not verify the branch, never that
it is red — the same class `checks-complete` exits `2` for. Budget exhaustion with checks
still running is `pending`: still-pending checks are not evidence of breakage,
and a card raised on them would be noise that trains operators to wait cards
out. The hook stays non-blocking and exits 0 whatever the verdict.

| Where the verdict lands       | Field                                            |
| ----------------------------- | ------------------------------------------------ |
| Hook result (`--json`)        | `mainChecks.{verdict,total,pending,bad,failing}` |
| Run record (`runtime-*.json`) | `mainCheckVerdict`, `mainCheckFailing`           |
| Survival record               | `main_check_verdict`, `main_check_failing`       |
| Action Center                 | `merge-commit-checks` card, see below            |
| Issue comment (green only)    | validation marker, `validationMarker` (#2574)    |

**The card.** A `red` verdict raises a **standing** `merge-commit-checks` card
keyed per `(repo, branch)` — one card per red default branch — naming the merge
commit, the PR, the issue, and each failing check with its run link. Severity is
`blocking_fleet` when a required check failed and `fyi` when only non-required
checks did (#1250 semantics). Its fingerprint is the merge SHA plus the failing
set, so the same red merge re-observed refreshes silently, a _different_ merge
going red re-alerts, and a human who dismissed one red merge is not handed it
back. A later `green` verdict on the same branch **auto-resolves** the card
(`Store.AutoResolveKey`), which is how "the default branch went green" is
observed on this path: the pipeline's next merge is its instrument. The
`default-branch-health` sweep cards the branch's _current_ head independently;
this card is about _which merge_ turned it red.

**The wait.** The pipeline holds the run for the observation — up to
`hooks.DefaultMainCheckTimeout` (20 min, 30 s polls), the same shape as the
deterministic runner's pre-merge CI budget. Both writers pass it:
`Scheduler.checkEpicCompletion` via `mainCheckReaderFn`, and the extension via
`nightgauge hook post-merge`, whose spawn timeout is 25 min for exactly this
reason. Operators running the hook by hand can pass `--main-check-wait 0` for a
single immediate read (the verdict then honestly says `pending`).

## Rebase-before-merge / wave merge-train (#4071)

Within a single wave, multiple sub-issue PRs can be ready at once. They are
merged **one at a time per repo**: the scheduler acquires
`Scheduler.getMergeLock(item.Repo)` (a per-repo mutex) for the whole pr-merge
stage scope, so PR A merges before PR B's pr-merge stage even begins. After A
lands, B's branch is `BEHIND` (or `DIRTY` if they touched the same lines).

`Decide()` is the safety floor here: it never merges on a non-`CLEAN`
mergeStateStatus, so a `BEHIND`/`DIRTY` sibling is never merged blindly. The
runner [updates](#branch-update-for-a-behind-pr-4362) a sibling that is only
`BEHIND`, or enqueues it when its merge queue accepts it. When it can do neither,
or the sibling is `DIRTY`, it punts, and a stage that still ends unmerged gets a
`KindNoOp` with `dirty-merge-state: BEHIND` / `DIRTY` evidence, which triggers
recovery.

The recovery half closes the loop so the stale sibling is not abandoned. The
`branch-out-of-date` recovery action (see
[AUTO_TRIAGE.md](AUTO_TRIAGE.md#branch-out-of-date--wave-merge-train-4071))
merges B's base (the just-merged `main`, or its epic branch) into B and pushes
without force, **waits for CI to re-pass on the updated head**, then re-runs this
same deterministic runner. Because the runner routes through `Decide()`, B is only
merged directly once it is genuinely `CLEAN` with green checks — recovery is
claimed only on `PathMerged`. Net effect: both same-wave PRs land and **no PR is
ever merged directly while `BEHIND` its base**; a merge queue tests a `BEHIND` PR
on top of its base before it lands. When the merge hits a real conflict, the action captures
the conflict context **before** `git merge --abort` and defers to the
`conflict-recovery-loop`, which re-dispatches feature-dev on the **same
(preserved) branch** to resolve it (#4072) — the update path never resolves
conflicts itself, and the branch is never discarded for a fresh-branch restart.

## Decisions (ADRs)

The full ADR set lives in
`.nightgauge/knowledge/features/3264-deterministic-first-pr-merge-stage/decisions.md`.
Highlights:

- **ADR-001** Deterministic path is the default; LLM is the punt fallback.
  Cost per pr-merge run drops from $5–$25 to ~$0 for the clean-PR majority.
- **ADR-002** `execution_path` is per-stage, not per-run. Forward compatible
  for future stages (pr-create has been suggested in epic #3261).
- **ADR-003** The decision rule is a pure function over `PRViewSnapshot`,
  separately testable from the `gh` shell-out.
- **ADR-004** Rate-limit errors punt, not retry _inside the deterministic
  runner_. Mirrors today's TS behavior and avoids quota burn. (Amended by
  ADR-006: the scheduler no longer cascades a rate-limit punt into the LLM
  path.)
- **ADR-005** Dashboard panel scope is data-only in this PR. The chart
  follows once data accrues.
- **ADR-006** (Issue #3976) A deterministic rate-limit punt does **not** fall
  through to the LLM path. The scheduler fails the stage with a
  `github-quota-low` marker so it routes to the environmental-recovery path
  (#3896): global quota cooldown until reset, board→Ready, no lifetime-cap
  penalty, zero LLM tokens. Closes the residual cascade where the skill would
  re-shell `gh` into the same exhausted bucket. Applies to pr-create too.

## Migration notes

- Behavior is unchanged for already-merged or skill-only paths (the LLM path
  receives the same input it always did).
- For clean-PR runs that previously cost $5–$25, the same merge now lands in
  ~1 s with zero tokens.
- The PR-#3260 inline merge fallback in `HeadlessOrchestrator.ts` is removed.
  Any code that depended on that behavior should rely on the Go-side runner
  instead.
- `V2StageDetail.execution_path` is additive — older daily JSONLs parse
  unchanged; readers see absence as "unknown" rather than a value.
