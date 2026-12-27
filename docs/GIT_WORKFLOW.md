# Git Workflow

This document outlines the Git workflow for contributing to the nightgauge
repository.

## Branch Strategy

### Main Branch

- `main` - Production-ready configurations and plugins
- All changes go through pull requests — never push directly to `main`
- Server-enforced branch protection (required PR approval + status checks) is
  not live yet; it lands with the governance epic's flip-day ruleset
  ([#137](https://github.com/nightgauge/nightgauge/issues/137)). Until then this
  is a project convention, not a rule GitHub enforces.

### Feature Branches

Create feature branches for all changes:

```bash
# Format: type/description
git checkout -b feat/add-cursor-config
git checkout -b fix/smart-setup-path
git checkout -b docs/update-getting-started
```

### Branch Naming Conventions

| Type        | Usage                   | Example                              |
| ----------- | ----------------------- | ------------------------------------ |
| `feat/`     | New features or plugins | `feat/add-kiro-support`              |
| `fix/`      | Bug fixes               | `fix/json-validation-error`          |
| `docs/`     | Documentation changes   | `docs/update-readme`                 |
| `refactor/` | Code restructuring      | `refactor/simplify-plugin-structure` |
| `chore/`    | Maintenance tasks       | `chore/update-dependencies`          |

## Commit Messages

### Format

```text
type(scope): brief description

Longer description if needed.

Refs: #issue-number (optional)
```

### Types

| Type       | Description                |
| ---------- | -------------------------- |
| `feat`     | New feature                |
| `fix`      | Bug fix                    |
| `docs`     | Documentation              |
| `style`    | Formatting, no code change |
| `refactor` | Code restructuring         |
| `test`     | Adding tests               |
| `chore`    | Maintenance                |

### Examples

```bash
# Good commit messages
git commit -m "feat(smart-setup): add --audit-only flag"
git commit -m "fix(plugin): correct JSON schema reference"
git commit -m "docs: add installation guide for Cursor"

# Bad commit messages
git commit -m "fixed stuff"
git commit -m "updates"
git commit -m "WIP"
```

## Auto-Merge and Pipeline Control

### Why Auto-Merge Must Be Disabled

The Nightgauge pipeline requires **exclusive control over PR merging** via
the `pr-merge` stage. If GitHub's repository-level `allow_auto_merge` setting is
enabled:

- PRs merge automatically once CI passes, without pipeline intervention
- The pipeline's watch/resolve loop cannot respond to CI failures
- Self-healing logic (failure detection, corrections) is bypassed
- UI state becomes stale and out-of-sync with actual PR status

**Result:** Failed builds go unnoticed, recovery mechanisms don't trigger, and
users see incorrect pipeline status in the extension.

### Disabling Auto-Merge

Via the Go CLI:

```bash
nightgauge repo disable-auto-merge --owner <org> --repo <repo>
```

Via VSCode extension: run the command palette entry
**"Nightgauge: Disable Repository Auto-Merge"**, or click the warning
notification that appears on workspace load when auto-merge is detected.

### Verification

After disabling, confirm:

```bash
gh api repos/<owner>/<repo> --jq '.allow_auto_merge'
# Should print: false

# Or via the Go binary:
nightgauge repo settings --owner <org> --repo <repo>
```

### PR Creation Guard

The `pr-create` pipeline stage includes a guard (Phase 0.5) that checks
`allow_auto_merge` before creating a PR. If auto-merge is detected, PR creation
fails with an actionable error message rather than creating a PR that bypasses
pipeline control.

No pipeline-created PR ever uses the `--auto` flag — the `pr-merge` stage owns
the entire merge lifecycle.

### Single-Maintainer Merge Policy

The sanctioned merge is:

```bash
gh pr merge <n> --squash --delete-branch
```

**No `--admin`.** The `main` ruleset requires **zero** approving reviews while
the project has one maintainer, so a plain squash merge succeeds on its own —
and GitHub enforces the required status checks itself. The gate is machine
-enforced: a merge is _impossible_ while a check is red or pending.

This replaces an earlier policy that used `--admin` to satisfy a
one-approving-review requirement nobody could meet. That worked, but it solved a
review problem with a tool that disables everything:

- **`--admin` bypasses the ENTIRE ruleset.** Rulesets have no per-rule bypass
  granularity, so `--admin` waives required status checks, linear history and
  the rest in a single move. Under the old policy the "all checks green" rule
  was prose enforced by whoever typed the command — an honour system wearing a
  gate's clothing.
- The `OrganizationAdmin` bypass actor is **deliberately retained** as an
  emergency escape hatch. Needing it during ordinary work means something is
  misconfigured; fix the configuration rather than reaching for the hatch.
- **`--auto` remains forbidden.** Auto-merge surrenders the merge moment to
  GitHub, which is what the rest of this document exists to prevent.

Restore `required_approving_review_count: 1` the moment a second maintainer can
review — the requirement is worth keeping once it is satisfiable, and it no
longer costs you the check gate to do so.

**Green checks are the go signal, not a prompt to ask for one.** An agent that
finishes the work, watches CI go green and then stops to ask permission to merge
has not finished the work — completing work includes landing it. The approval it
waits for adds nothing: the ruleset already makes a merge impossible while a
required check is red or pending, so the gate is enforced by the forge, not by
the operator being awake to answer. Merge, then run the post-merge verification
below. A real failure is still surfaced rather than merged around — this removes
a redundant confirmation, not the judgement.

**"Green" means every check on the PR, required or not.** The ruleset blocks
only on required checks, so a red optional one merges silently. Read the whole
rollup (`gh pr view N --json statusCheckRollup`), not `gh pr checks --required`,
and treat any failure there as a failing change. A platform PR once merged with
its `npm audit` step red: the advisories were real and already on `main`, and
nothing reported them because that workflow never runs on `main`.

**Dependabot PRs follow the same rule.** A green dependency bump is merged with
`gh pr merge --squash` like any other pull request, without waiting for a human
review: the checks are the review. A red one is a failing change: fix
the code or the pin in that pull request (or a follow-up that supersedes it),
never leave it open for someone to look at.

**Never dismiss a failing test as "flaky" without root-causing it.** Re-running
until a check turns green converts a real signal into noise: a nondeterministic
test is a defect in the test or in the code it covers, and the rerun that
passes proves only that the defect is intermittent. Reproduce it, name the
cause, and fix it or file it with the evidence. When the cause really is the
environment, say which part and how you know.

### Verify `main` After Every Merge

**The PR run is the gate (#2055).** `main`'s ruleset sets
`strict_required_status_checks_policy`, so a pull request merges only when it
is up to date with `main`, and the squash commit's tree is the tree the PR's
required checks already passed on. Run every test before the merge and merge
with confidence: the full suites do not re-run on push to `main`. What still
runs there is CodeQL (code scanning needs a default-branch baseline) and one
cheap `cache-warm` job that saves the Go, npm and Playwright caches PR runs
restore, plus `main-build.yml`, the RC build-and-verify under a synthetic
version that publishes nothing (#2952). After the merge, verify what is
actually meaningful:

```bash
scripts/post-merge-check.sh <merge-sha>   # repo defaults to this checkout's origin
```

It exits `0` GREEN / `1` RED / `2` NOT-YET, and only `0` is evidence:

| Exit | Verdict | What to do                                                                                                            |
| ---- | ------- | --------------------------------------------------------------------------------------------------------------------- |
| `0`  | GREEN   | Continue with the post-merge hook and cleanup.                                                                        |
| `1`  | RED     | `main` is red and it is the merger's to fix now. Never re-run hoping for a better answer.                             |
| `2`  | NOT-YET | Nothing exists yet, something is still running, or the required-check set or the API was unreadable. Wait and re-run. |

For the merge commit of a merged pull request it verifies three things:

1. **Same tree.** The merge commit's tree equals the tree of the merged PR's
   head commit, so the PR run tested exactly what landed.
2. **The gate passed.** Every required check on the PR head (resolved from the
   base branch's rulesets and branch protection) concluded successfully;
   skipped and neutral count as passing. A failed required check is `1`, and an
   absent one is `2`. If the required-check set cannot be read, this cannot be
   verified, and the answer is `2`, never `0`.
3. **What else still runs on `main` is green.** Every other check run and
   commit status on the merge commit itself concluded successfully; a failure
   is `1`, a running one is `2`. An empty list is `2` for five minutes after
   the merge, while the push workflows may not exist yet. `cache-warm` never
   counts: it tests nothing, and a network blip failing it is not a red
   `main`. CodeQL's merge-commit runs (the `Analyze (…)` jobs and the `CodeQL`
   code-scanning check) are informational here: they are the default-branch
   baseline for the Security tab and for pull requests' "new alerts"
   comparison, but they analyse the same tree with the same queries as the
   PR's own CodeQL run, which is required and already passed. A running or
   failed CodeQL on the merge commit is reported, never `1` or `2`. A failed
   `main-build.yml` run is `1` like any other check. Its concurrency group
   cancels an older run when the next merge lands; that cancel is reported as
   `INFO` and names the newer commit to judge, but only when the same workflow
   has a later push run on the base branch at a descendant commit. Otherwise,
   or when that cannot be read, a cancel stays `1`. The compiled
   `nightgauge ci checks-complete` applies the same rule.

If the trees differ, which the strict policy prevents (so it means a ruleset
bypass such as `--admin`), the PR run is not evidence about the landed tree.
The merge commit must then carry every required check itself, the rule before
#2055, and CodeQL there counts like any other check. In this repository the suites no longer run on push, so the required
checks are absent: that is `2` for five minutes after the merge, and then `1`
once no required check is running there, because the landed tree was never
tested and waiting will not change that. The remedy is to run the suites on
`main` via `workflow_dispatch` (`ci.yml`, `lint.yml`, `publication-boundary.yml`,
`agent-guidance.yml`, `credential-scan.yml`, `changelog.yml` and
`adapter-canary.yml` accept it)
while the merge commit is still `main`'s head. `cla` cannot be dispatched: it
only runs for a pull request, so confirm it on the PR by hand. A commit with no
merged pull request is judged the same way, against the default branch's
required set. Every page of both status surfaces is read
(#1681).

Read the exit code **without a pipe** — a pipeline's status is the last
command's, so `post-merge-check.sh <sha> | tail` always reports 0. The
repository defaults to the checkout's `origin` remote; pass `--repo
<owner/repo>` to check another. The script contains nothing specific to this
repository, so every workspace repository carries a byte-identical copy.

#### Merge queue readiness

**Core has no merge queue (ADR-028).** A queue lands every pull request with
one method, and the epic merge strategy needs two: stories squash, epics merge
with a merge commit. So `main` requires a pull request to be up to date before
it merges, and every required check, the heavy suites included, runs on the
pull request. The workflows below keep their `merge_group` trigger so a queue
can be re-enabled without editing them; the rest of this section describes
how they behave when one is.

Every workflow that produces a required check on `main` also runs on
`merge_group` (`types: [checks_requested]`), so `main` can require GitHub's
merge queue instead of the strict up-to-date policy. In the queue the required
checks run on the temporary `gh-readonly-queue/main/*` commit, which is the
commit that then lands on `main`:

- `ci.yml`'s heavy suites run here and not on the pull request. Its jobs still
  run and report on a pull request, with their expensive steps skipped, because
  the local gate has already run them. The queue runs them once, on the commit
  that lands, and `lint.yml` does the same with its slowest self-tests.
- `ci.yml`'s change-class gate classifies `merge_group.base_sha..head_sha`, the
  group's cumulative diff against `main`.
- `adapter-canary.yml` treats `merge_group` like `pull_request`: pinned CLI
  versions, the manifest diff against `merge_group.base_sha`, and never the
  drift-issue `report` job.
- `cla` is decided on the pull request (a PR cannot enter the queue without a
  passing `cla`), so `cla-merge-queue.yml` only reports the `cla` context on the
  group commit. It is a separate, `merge_group`-only workflow with no
  permissions, no secrets and no checkout. It must not live in `cla.yml`: a
  skipped job named `cla` on a pull request would count as a passing `cla`.
- Concurrency groups key non-PR runs on `github.run_id`, so queue runs never
  cancel each other.

Post-merge verification needs no change for a queued merge. The landed commit
is the group commit, so when its tree differs from the PR head's (another PR
landed first), the fallback rule above applies and finds every required check
on the merge commit itself, from its `merge_group` run.

The pipeline's own merge path (`pr-merge` stage: `gh pr merge --squash`, and
the GraphQL `mergePullRequest` callers) predates the queue. A direct merge is
rejected on a queue-protected branch, and an enqueued PR is not `MERGED` until
the group's checks pass, so enabling the queue requires the pipeline to enqueue
and wait. See [PR_MERGE_STAGE.md](PR_MERGE_STAGE.md) and #2214
before switching the ruleset.

#### Why this is a script (#1038)

The idiom here used to be a one-liner that counted non-green check-runs and
called a zero count green. It counted bad things **without first establishing
that it had looked at anything**, and that fails in both directions:

- Immediately after a merge, the workflows for the merge commit **have not been
  created yet**. `.check_runs` is an empty array, the count is zero, and zero
  was the documented signal for green. The check that exists to catch a red
  `main` reported green precisely when run promptly — which is exactly when an
  agent runs it. Two sessions in two repositories found this independently; the
  second acted on a false green before re-querying.
- A check still `in_progress` carries `conclusion: null`, which is not
  success/skipped/neutral, so a healthy merge briefly read **red**. Less
  dangerous on its own, but it teaches an operator to re-run the command until
  the answer is nicer, which is how the false green above gets believed.

`NOT-YET` exists as its own exit code because "I cannot tell yet" is a third
answer, and folding it into either verdict is the entire defect. The general
principle, the same shape as the "a green check on a job that skipped is not
evidence" rule: **an absence of failures is not the presence of successes.**

The Go implementation shared the empty-list/still-running guards above from
day one, but **not** a third one: until #1540 it derived "every required check
is done" by counting required names it found _among the checks the rollup
returned_ — so a required check absent from the response entirely never
contributed to that count, and the guard passed vacuously on a genuinely
unfinished tree. GitHub's rollup was observed doing exactly that:
`total_count=16` with zero pending while `lint` and `publication boundary`
were still `in_progress`, simply missing from the response. The fix is a
shared primitive — `internal/github.MissingRequiredChecks` — that asserts the
**positive presence** of every required check name instead of the absence of
bad conclusions among whatever showed up. `nightgauge hook post-merge` and
`nightgauge ci checks-complete <sha>` evaluate a commit through one function,
`internal/github.EvaluateMergedCommit` (which applies
`internal/github.EvaluateCommitChecks` when the merge commit is its own
evidence), over one reader of both GitHub status surfaces (#1674), so
`scripts/post-merge-check.sh` delegates to the same logic the hook runs
instead of carrying its own third bash transcription of the rule.

`scripts/test-post-merge-check.sh` pins all three verdicts against stubbed
check-run payloads, because the two states that motivated this — an empty list
and a still-running check — cannot be produced on demand against live CI.

The pipeline runs this check itself (#1249): `nightgauge hook post-merge` —
which both the extension and the Go scheduler call after every pipeline merge,
and which `AGENTS.md` mandates after every hand merge — applies the same three
checks, polling while anything on the merge commit is still running, within a
bounded budget. It records the verdict on the run and survival records, raising
a `merge-commit-checks` Action Center card when `main` goes red. See
[PR_MERGE_STAGE.md § Post-merge verification](PR_MERGE_STAGE.md#post-merge-verification-of-the-base-branch-1249).

#### Why the push run was dropped (#2055)

Until #2055 every suite re-ran on the merge commit, on the argument that three
failure classes are visible only there. With the strict policy none of them
needs that run:

| Class                      | Why re-running on `main` adds nothing                                                                                                                                                                                                                                    |
| -------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| **Nondeterministic test**  | The push run tests the _identical tree_ again, so it only re-rolls the dice. On 2026-09-23 it turned `main` red at `437421f` for a race (#1954) that had already failed pre-merge and been re-run to green. The fix is the rule above: never dismiss a failure as flaky. |
| **Merge skew**             | The strict policy blocks a merge until the PR is up to date with `main`, and moving `main` makes it out of date again, so two PRs cannot land untested together.                                                                                                         |
| **Environment difference** | The suites that stopped running on push hold `contents: read` and use no secrets. What does need `main`'s environment (release, staging) runs on tags, unchanged.                                                                                                        |

### Where CI's time actually goes (#1218)

"CI is slow" is answerable, and the answer changes as the tree does, so it is a
script rather than a remembered `gh api` incantation:

```bash
scripts/ci-critical-path.sh <run-id>        # one workflow run
scripts/ci-critical-path.sh --pr <number>   # every workflow run on that PR's head commit
scripts/ci-critical-path.sh --sha <sha>     # every workflow run on that commit
```

It prints the jobs longest-first, then the steps longest-first with each step's
share of the **critical path** — the longest job. Shortening anything else
changes nothing, which is the whole reason to rank before optimising.

Two things about it are deliberate:

- **`--pr` / `--sha` aggregate across workflow runs.** The PR gate is not one
  workflow: `ci.yml`, `lint.yml`, CodeQL, the boundary guard and the rest are
  separate runs on the same commit. A single run id ranks one workflow's jobs
  and structurally cannot see the job that holds the critical path.
- **REST only, never GraphQL.** `/actions/runs/<id>/jobs` already embeds each
  job's `steps[]`, so a full ranking costs a handful of 1-point REST calls and
  nothing on the GraphQL budget the API ledger tracks.

It was written for #1218, where it showed the `lint` job holding a 7m40s
critical path with 41% of it inside one gate's own self-test.

### Working one repository from two sessions at once

Running two interactive sessions against the same checkout is a supported way to
get more done, and it has exactly one rule that matters:

**Split by disjoint FILE SETS, not by issue count.** `AGENTS.md` already
requires concurrent issues to be conflict-free by construction; with two
sessions in one repository the check is mechanical — list the files each side
will plausibly touch and confirm the intersection is empty (`comm -12` over two
sorted lists) _before_ either one pushes. Separate worktrees isolate the
checkout, not the merge: both sides see a clean tree and green CI, and the
collision only appears when the second one rebases.

**Parallel sessions do not multiply throughput the way they look like they
should**, so pick the split deliberately rather than opportunistically:

- **Merging is serial.** Every merge puts every other open PR `BEHIND` and costs
  it a fresh CI run.
- **One machine runs several `ci-local.sh` gates at once, on one budget.**
  Concurrent gates are supported (#855) and the gate's heavy steps draw on a
  machine-wide budget of `CI_LOCAL_JOBS` slots shared by every worktree of the
  repository (#1983), so N branches cost less than N sequential gates but more
  than one — they interleave rather than stack.

Two sessions on disjoint files is a real gain. Two sessions on the same area is
strictly worse than one.

**Concurrent issues must be conflict-free by construction.** If the file sets
overlap, work the issues sequentially, or declare a `blockedBy` edge and honor
it — declaring the edge and starting both anyway is the same failure with extra
steps. Prefer sequencing whenever the overlap is uncertain.

**Broad mechanical sweeps land alone.** Renames, redactions and codemods touch
everything by definition, so they collide with every concurrent change. Land
them by themselves, over settled code, never alongside logic changes to the same
files.

**Before starting, check whether you are alone**, because the tree does not
say so:

```bash
git worktree list                                     # someone else's .wt/*
gh pr list --repo <owner>/<repo> --state open         # someone else's branch
```

An unexpected `.wt/<n>` with uncommitted work is not an anomaly to clean up —
it is somebody's in-flight work. Leave it alone.

**One shared-state hazard is worth naming**, because it presents as a flaky
test rather than as a conflict: the publication-boundary regression suite builds
each case in a throwaway git worktree and calls `git worktree prune`, which is
**repo-global**. A second session creating a worktree during that run can strand
a sandbox mid-case, and every case then fails with
`FileNotFoundError: '.github/publication-boundary.yaml'`. Re-run it in isolation
before hunting a bug in your own diff — and note this is a hazard of two
sessions sharing one checkout, not a defect in the suite. CI never shares a
checkout.

### Identity Preflight

Before dispatching **any** stage for a target repo, the scheduler asserts the
resolved GitHub identity can actually mutate that repo (#4068, epic #4067). It
resolves the `github_user` configured for the repo's owner (e.g.
`Acme-Community → acmebot`), confirms the **effective** login
matches it, and confirms that identity has **push** access — failing fast with a
surfaced, specific reason (recorded as a `pipeline-start` stage error) rather
than producing an un-mergeable PR as a read-only or wrong user.

- The check is **skippable**: repos that configure no `github_user` (and CLI
  mode) are unaffected.
- Run it manually with `nightgauge forge auth assert --repo <owner>/<repo>`
  (`--admin` to also require admin / ruleset-bypass). Exit 0 = ready; non-zero
  prints the blocker and a one-line remediation.
- The configured per-repo identity is **authoritative over the ambient
  `GH_TOKEN`/`GITHUB_TOKEN`** — see
  [CONFIGURATION.md § Token Resolution Priority](CONFIGURATION.md#token-resolution-priority).
  Git `push` for these repos already uses the SSH host alias; this preflight
  closes the `gh` API / HTTPS gap.

---

## Pull Request Process

### Creating a PR

1. **Create feature branch:**

   ```bash
   git checkout main
   git pull origin main
   git checkout -b feat/my-feature
   ```

2. **Make changes and commit:**

   ```bash
   git add .
   git commit -m "feat(scope): description"
   ```

3. **Push and create PR:**

   ```bash
   git push -u origin feat/my-feature
   ```

4. **Open PR on GitHub** with:
   - Clear title describing the change, at most 72 characters including
     `<type>(#N): `. Pipeline PRs take the text from the `pr_summary` feature-dev
     records in `dev-{N}.json`; without one they fall back to the issue title,
     cut at a word boundary, and the stage log says so
   - Description of what changed and why
   - Testing steps
   - Screenshots (if applicable)

### The PR body closes issues too, and it cannot read a negation

GitHub scans **both** the commit messages and the **PR body** for closing
keywords when a PR merges. A correct commit message does not protect you from a
PR body that happens to contain one.

The parser matches a keyword next to an issue reference. It has no notion of
"not", so every one of these closes the issue:

```text
why this does not close #849          ← closed it
this PR should not fix #123           ← closed it
do not resolve #456 in this pass      ← closed it
```

This is not theoretical. #930 was deliberately scoped `Part of #849`, said so in
its commit message, and deliberately skipped the post-merge hook — and merging
it closed #849 anyway, from a heading that read _"why this does not close
#849"_. The board followed: the project's built-in **closed → Done** workflow
moved the row to Done, so a partially-complete issue was both closed and marked
finished, by prose explaining that it was neither.

**When a PR only partly addresses an issue, never put a closing keyword next to
its number anywhere in the body.** Write around it:

```text
✓ Part of #NNN — the remaining work is <…>
✓ #NNN stays open; see its worklist
✗ this does not clos<span>e</span> #NNN
```

Writing _about_ the keyword is indistinguishable from using it, so quoting the
pattern in prose needs the adjacency broken — an HTML entity or a hyphen.

The failure is silent and asymmetric: nothing warns you, the merge output says
nothing, and you only find it by re-measuring the backlog afterwards — which is
the argument for re-measuring open-issue counts after a merge instead of
assuming your intent carried.

**Scan both channels before merging**, because a clean commit message does not
imply a clean body and vice versa:

```bash
gh pr view <n> --json body --jq .body | grep -inE "(clos(e|es|ed)|fix(es|ed)?|resolv(e|es|ed))[[:space:]]*#[0-9]+"
git log origin/main..HEAD --format='%B'  | grep -inE "(clos(e|es|ed)|fix(es|ed)?|resolv(e|es|ed))[[:space:]]*#[0-9]+"
```

Note that a fix to a **pushed** commit message needs an amend, and force-push is
blocked in this environment — so the repair is a new branch and a new PR. Scan
before you push, not after.

#### The link is sticky, which is the part that actually bites

Editing the offending text afterwards does **not** unlink the issue, and neither
does reopening it. The association GitHub created from the original body
persists and can close the issue again on a **later, unrelated merge**.

Measured on #849, which was closed twice:

```bash
gh api graphql -f query='{ repository(owner:"…", name:"…") {
  issue(number: NNN) { closedByPullRequestsReferences(first:10, includeClosedPrs:true) {
    nodes { number state } } } } }'
```

That returned #930, #931 **and** #932 — including #931, whose body had been
cleaned and which was **never merged**. The second close fired on #932's merge,
whose body and every commit message scanned clean.

**So reopening is not a repair; it is a reprieve.** Check the linked-PR list
above before deciding what to do:

```bash
gh issue reopen <n> --repo <owner>/<repo> --comment "<why it closed by accident>"
nightgauge project sync-status <n> --repo <owner>/<repo> --project <p> <status>   # undo closed→Done
gh issue view <parent-epic> --json state    # confirm no rollup fired on the way through
```

If the issue carries sticky links it cannot shed, the durable fix is to stop
relying on that number: **re-file the remaining work as a fresh issue** and let
the old one stay closed. Re-read its acceptance criteria first — an issue that
keeps getting closed by accident is sometimes an issue whose criteria are
actually met, with follow-on work that deserves its own number anyway. That was
the outcome on #849: all three criteria were satisfied and the remainder became
#933.

### PR Template

```markdown
## Summary

Brief description of what this PR does.

## Changes

- Change 1
- Change 2
- Change 3

## Testing

Steps to test:

1. Step 1
2. Step 2
3. Expected result

## Checklist

- [ ] JSON files validated
- [ ] Markdown linting passes
- [ ] Tested with Claude Code
- [ ] Documentation updated
```

### Review Process

1. At least one approval required
2. All CI checks must pass
3. Address review comments
4. Squash merge to main

### Epic Merge Strategy

Epics use a two-tier merge strategy to preserve sub-issue granularity on main:

1. **Sub-issue PRs → epic branch**: Squash merge (configured via
   `pr.merge_strategy`, default: `squash`). Each sub-issue becomes one clean
   commit on the epic branch.
2. **Epic branch → main**: Always a merge commit (`MERGE`). This preserves all
   individual sub-issue commits on main, keeping them independently revertable
   and bisectable.

Every Nightgauge workspace repository, core included, allows both, so every
epic gets a branch (ADR-028).

**A default branch that refuses merge commits gets no epic branch.** Before
creating `epic/<N>-*`, the scheduler reads the repository setting
`allow_merge_commit`, the default branch's `pull_request` rule
`allowed_merge_methods`, its merge-queue `merge_method`, and whether it
requires linear history (`required_linear_history`, as a ruleset rule or in
classic branch protection, which refuses every merge commit). If any of them
refuses `MERGE`, no epic branch is created, stage evidence names the refusing
setting, and each story lands on the default branch as its own squash commit.

The epic merge re-checks the same policy. An epic whose merge is refused stays
open with outcome `integration_merge_refused` and is never squashed; the
operator changes the setting or merges the epic by hand. The scheduler caches
each repository's policy for the life of its process, so restart it after
re-enabling merge commits for new epics to get an epic branch again.

**Why not squash the epic?** Squashing the epic→main merge would collapse all
sub-issue work into a single commit, losing the ability to revert or bisect
individual sub-issues. The whole point of breaking work into sub-issues is
granularity — squashing the epic throws that away.

### After Merge

**Step 0 — run the post-merge hook.** Before cleanup, before anything else:

```bash
nightgauge hook post-merge --issue <N> --owner nightgauge --repo nightgauge \
  --pr <PR> --project <PROJECT>
```

This is the step a hand merger has no way to discover, and skipping it is
invisible until an epic has been sitting open for weeks.

**Why it is not automatic.** Parent-epic auto-close lives in one implementation,
`hooks.EvaluatePostMerge`, deliberately shared so the deterministic CLI route and
the scheduler cannot drift. But it has only two callers:

| Caller                                        | Fires when                     |
| --------------------------------------------- | ------------------------------ |
| `runPipeline`'s post-merge verification block | **the pipeline merged the PR** |
| `nightgauge hook post-merge` (this verb)      | you run it                     |

There is no third. The merge policy in this document mandates **manual** squash
merges as the routine path — so on the routine path the rollup is reached only if
a human invokes it. The machinery is not missing; the invocation is.

Epic #342 is the worked example: 27 PRs hand-merged in a single session, every
sub-issue closed, `checkEpicCompletion` never called once, epic still open on the
board. Read as "we should have used the pipeline", it looks like a discipline
problem. It is not — the pipeline was never supposed to be the merger here.

**Read the output; do not trust the exit code.** The hook is intentionally
non-blocking and always exits `0`, so a failed rollup and a successful one are
indistinguishable by exit status alone. Expected lines:

| Output                                       | Meaning                                                                         |
| -------------------------------------------- | ------------------------------------------------------------------------------- |
| `Issue #N has no parent epic — skipping…`    | normal for a standalone issue                                                   |
| `Epic #N auto-closed (all sub-issues …)`     | the rollup fired                                                                |
| `Epic #N skipped: has_open`                  | siblings still open — nothing to do yet                                         |
| `Epic #N skipped: unfinished_decomposition`  | unticked epic-body items listed below it                                        |
| `Warning: post-merge FAILED for issue #N: …` | **it did not run**; re-run once resolved                                        |
| `Warning: post-merge survival sweep: …`      | an older survival record failed and is retried next sweep; not a rollup failure |

**`--json` reports failures too, since #1025.** It did not before: the reporting
switch sat _below_ the `--json` early return, so the machine-readable mode — the
one the extension uses — printed nothing at all on failure while the human mode
printed a warning. The JSON now carries a `failed` boolean and an `epicReason`
discriminator, and the warning goes to stderr in **both** modes, leaving stdout
pure JSON.

Two shapes of the same bug were fixed together, and both were silent:

- The result's `reason` was set from the epic service's raw status word
  `"error"`, which was **not in the vocabulary any caller branched on** — so a
  failed rollup fell through a `default:` case that printed nothing, while the
  one reason value callers _did_ recognise (`auto_close_error`) was unreachable,
  because `AutoCloseSingle` swallows every error and returns `nil`.
- `Epic #N skipped: %s` re-printed `reason` — the word "skipped" itself — so the
  line read `Epic #206 skipped: skipped`. The discriminator that says _why_
  (`has_open`, `check_failed`) was computed on every call and never copied out.

A failure now also raises an Action Center card, because the operator who most
needs this signal is the one who ran a hand merge and moved on. Epic #206 is the
worked example: it did not roll up, and nothing said so.

The board half of the hook reports itself separately, because exit `0` says
nothing about it either (#691):

| Output                                               | Meaning                                                                 |
| ---------------------------------------------------- | ----------------------------------------------------------------------- |
| `synced issue #N board status to Done`               | the row existed and is now Done                                         |
| `was not on project board … — added it and set …`    | the row was **missing** and was repaired; the issue was filed off-board |
| `Warning: issue #N is closed but its board status …` | the board is out of date and needs a look — this is the one to act on   |

**Both optional flags change what actually happens:**

- **`--project`** — omit it and `boardSyncer` is never wired, so the board-Done
  sync silently no-ops. Passing it also enables the missing-row repair (#691):
  an issue filed ad-hoc with `gh issue create` has no board row at all, and the
  hook now adds one rather than warning and exiting 0. The epic closes on the
  issue tracker while its board row
  stays in Ready, which is the confusing half-state this step exists to prevent.
  Resolve the number with `nightgauge project resolve --repo <owner/repo> --json`
  rather than reading it out of the workspace YAML.
- **`--pr`** — makes the hook verify the PR is genuinely `MERGED` before closing
  the issue. Omitting it skips the verification (`0` means "don't check").

**`--issue` is the authority — the PR body does not control closure.** The hook
closes the issue it is **told** to close. It never reads the PR body, so
GitHub's `Closes #N` keyword and `--issue N` are two independent mechanisms, and
on the hand-merge train this document mandates, the hook is the one that decides:
a body with no `Closes` keyword leaves GitHub with nothing to do, and the hook
then closes whatever number it was handed.

This bites on partial fixes. A PR that resolves 2 of an issue's 5 acceptance
criteria, whose body was deliberately edited to read _"Partially addresses #N"_
with no `Closes` keyword, still closed #N — because the merge was finished with
`nightgauge hook post-merge --issue N --pr <PR> --project <PROJECT>`. The
remaining three criteria left the board silently.

To land a partial fix, do one of:

- pass `--issue` a **different** number — a follow-up issue that this PR really
  does complete; or
- **skip the hook for that PR** and sync the board by hand
  (`nightgauge project …`), accepting that no epic rollup is evaluated.

Either way, re-check afterwards that the partially-fixed issue is still open:

```bash
nightgauge forge issue view <N> --repo <owner/repo> --json state,title
```

`nightgauge project reconcile` is the board-wide backstop sweep for this hook, not
a substitute for it: it repairs drift after the fact across every board item,
where the hook resolves one merge at the moment it happens.

---

**Cleanup is part of the merge, not an optional follow-up.** A merge that leaves
its branch and worktree behind is not finished. This applies to every forge —
GitHub, GitLab, or anything the `forge` abstraction grows next — and to both
sides: the remote ref AND the local one.

```bash
# 1. remote branch — or rely on the forge's delete-on-merge setting
#    (GitHub: "Automatically delete head branches"; GitLab: "Delete source
#    branch" checked by default on the MR)

# 2. local branch
git checkout main
git pull origin main
git branch -d feat/my-feature      # -D if the PR was squash-merged, since
                                   # the squash commit is not the branch tip

# 3. the worktree, if the work used one
git worktree remove .worktrees/my-feature
git worktree prune                 # drops registrations whose dirs are gone
```

**Squash merges need `-D`, not `-d`.** A squash creates a new commit, so the
branch tip is never an ancestor of `main` and `git branch -d` refuses it. Verify
the content landed rather than trusting the ancestry check — with the script,
not by hand:

```bash
scripts/branch-merged-check.sh feat/my-feature   # 0 SAFE-DELETE, 1 KEEP, 2 UNKNOWN
scripts/branch-merged-check.sh --all             # sweep every local branch
NO_PR=1 scripts/branch-merged-check.sh --all     # offline: content only, no open-PR check
```

Only exit `0` authorizes a delete. `2` means undecidable, not safe, and is
also the answer when a check that guards deletion could not run: with no `gh`,
or a `gh pr list` that fails, no open PR can be ruled out. Every
`SAFE-DELETE` cites its evidence — either identical content or the merged PR
number — so the verdict is auditable rather than trusted.

**Content alone cannot decide this retrospectively.** Comparing base-tip to
branch-tip is exact _at merge time_, when base has not moved. Later it is not: a
branch that was merged reads "differs" once base evolves those files. A branch
merged via squash PR read `6 files changed, 6 insertions(+), 292 deletions(-)`
sixteen days on. Large deletion counts mean base is ahead and the branch is
stale, not that the branch holds work. The script therefore also accepts a
merged PR whose head commit **contains the branch tip** — either the head SHA
equals the tip, or the tip is one of that commit's own parents — proof the
branch is precisely what merged, however far base has moved since. The parent
case matters for a branch that was also `gh pr update-branch`'d: update-branch
creates a merge commit on the PR's REMOTE head whose parents are exactly the
branch's previous tip and base at merge time, and that commit is typically
never fetched into the local branch ref — so a branch that fully landed can
still read as content-differs against a base that evolved the same files after
the branch was cut (#593).

**Do not substitute a hand-written `git diff`.** Both obvious forms report
"nothing unmerged" on branches that carry real work:

- `git diff --stat origin/main..feat/x` (two-dot) also reports every change
  `main` gained after the branch, so it is noisy for old branches — and its
  three-dot cousin restricted to no paths is empty for the wrong reason.
- Restricting to the branch's own files is correct, but
  `files=$(git diff --name-only ...)` then `-- $files` **does not word-split in
  zsh** — an unquoted parameter expansion stays a single word there, unlike an
  unquoted command substitution. The list becomes one pathspec, matches nothing,
  and every branch reads merged.
- A branch whose file list is empty produces the same false "merged".

All three fail toward deleting unmerged work, and all three look like a clean
pass. That is why the check is a script with an explicit `UNKNOWN` verdict.

**The cleanup itself is one script, and it is not per-repository.**
`nightgauge-internal/scripts/branch-cleanup.sh`, run with no arguments, sweeps
every workspace repository and deletes a branch only when one of two independent
tests proves it holds no unique work — `ahead=0` against `origin/main`, or a
merged PR at that exact head. Everything else is reported and kept; stashes and
worktrees are never touched, and a branch held by a worktree is reported with the
worktree path. `branch-merged-check.sh` is the single-branch verdict tool; the
sweep is the routine. Do not write a per-repository cleanup script and do not
hand-write `git branch -D`; list the existing scripts before building
workspace-level tooling. The workflow gate blocks a direct `git branch -D`
unless the operator sets
[`hooks.allow_branch_force_delete: true`](CONFIGURATION.md#hooksallow_branch_force_delete)
in their machine-tier config; that switch removes the block, not the need for
`branch-merged-check.sh` to say the branch is safe.

**"Blocked" is three different diagnoses.** A harness may refuse `git branch -D`
as a direct tool invocation while permitting a script that calls it internally.
Sessions have recorded this chore as "blocked, needs a human with a shell" on
that basis and been wrong — the existing script then completed it with no prompt
at all. "The tool is missing", "the tool is blocked" and "this _invocation form_
is blocked" share one symptom, a chore that never gets done, and have different
fixes. Try the existing tool before concluding anything about why a chore is
undone, and record which of the three you actually observed.

**Why this is a standing rule.** Skipping it is invisible for one merge and
compounding across a hundred. Accumulated local branches and worktrees make
`git branch` unreadable, leave `node_modules` trees and per-issue docker stacks
squatting disk and host ports, and — the failure that actually cost time —
produce stale checkouts that look like a valid working tree while being months
out of date. Cleanup is cheap at merge time and expensive to reconstruct later,
because after the fact you cannot cheaply tell a squash-merged branch from one
that was never pushed.

> **Pipeline note.** When Nightgauge itself creates the branch and worktree, the
> pipeline is what must clean them up — the operator should never be the garbage
> collector for machine-created state. Inline cleanup alone cannot honor that: a
> run swept mid-flight never reaches its cleanup step. A reconcile sweep
> (`nightgauge worktree sweep`, also folded into the autonomous reconcile cycle)
> reclaims the leftovers using the same content check shown above. See
> [GO_BINARY.md § Worktree Reclamation](GO_BINARY.md#worktree-reclamation-issue-110).

## Versioning

### Unified Version — One Product, One Version

All packages (VSCode extension, SDK, Go binary) share a **single version**
derived from git tags at release time. The version is encoded in the tag itself.

**Why unified versioning?** The SDK is bundled into the VSCode extension at
build time (esbuild `--bundle`). It is never published independently. The Go
binary is also packaged into the `.vsix`. All three ship as one artifact — so
they share one version.

| Component | Build version source            | Example |
| --------- | ------------------------------- | ------- |
| Extension | Tag → `npm version`             | `0.2.0` |
| SDK       | `package.json`, never stamped   | `0.1.0` |
| Go binary | Tag → `make build-cli VERSION=` | `0.2.0` |

### Version Rules

- **NEVER set different versions** across `nightgauge` and
  `nightgauge-sdk` — they must match
- Version is always derived from the git tag — never hardcode release versions
  in package.json (the base version `0.1.0` is a placeholder)

### Extension Registry Channels

The Marketplace and Open VSX require different numeric versions for release
and pre-release uploads; a version already published as pre-release cannot be
republished as release. **Nightgauge runs no preview channel: every
version publishes on the release channel** (#2305). Until v0.5.0 odd minor
lines (`0.5.x`) were published as opt-in previews, which sent v0.5.0 to Open
VSX as a pre-release while normal users kept receiving 0.4.8; 0.5.0 stays a
preview there and 0.5.1 supersedes it. `scripts/marketplace-channel.sh` is the
single resolver consumed by staging, GitHub Release packaging, Marketplace
publishing, and Open VSX publishing.

## Deployment Strategy — Tags & Environments

### Environment Tiers

| Tier           | Purpose                        | Trigger                        | GitHub Environment |
| -------------- | ------------------------------ | ------------------------------ | ------------------ |
| **dev**        | Local development, feature PRs | `git push` / PR                | —                  |
| **staging**    | Integration testing, QA, demo  | Tag: `v*.*.*-rc.*`             | —                  |
| **production** | Live release                   | Tag: `v*.*.*` (no pre-release) | `production`       |

### Git Tag Format

All repositories use the same tag conventions:

| Tag Pattern             | Example         | Triggers      | Publishes? |
| ----------------------- | --------------- | ------------- | ---------- |
| `v<M>.<m>.<p>-rc.<N>`   | `v0.2.0-rc.1`   | `staging.yml` | No         |
| `v<M>.<m>.<p>-beta.<N>` | `v0.2.0-beta.1` | —             | No         |
| `v<M>.<m>.<p>`          | `v0.2.0`        | `release.yml` | Yes        |

### Tag Rules

- Tags are **only** created from the `main` branch
- Pushing a tag runs the publication pre-push hook (§ Mandatory Local CI
  Validation). A tag on `main` publishes no new commit, so the hook passes it
  without a scan, after one `git ls-remote` to ask the remote what it has.
- Tags are **annotated** (`git tag -a`) with a changelog summary
- Tags are **never deleted or moved** — immutable release history
- RC tags can be created freely; production tags should follow a validated RC

### Promotion Flow

```
main ──●──●──●──●──●──
                │     │
          v0.2.0-rc.1  v0.2.0
          (staging)    (production)
```

1. Merge feature PRs to `main` as usual (CI validates on PR)
2. When ready to validate a release: `git tag -a v0.2.0-rc.1 -m "RC1 for 0.2.0"`
3. Push the tag: `git push origin v0.2.0-rc.1`
4. `staging.yml` runs → builds artifacts and uploads them as a run artifact —
   but does NOT publish or create a GitHub Release
5. Validate the RC artifacts (install VSIX, test Docker image, etc.)
6. When satisfied: `git tag -a v0.2.0 -m "Release 0.2.0"` on the same commit
   (`release.yml` pins GoReleaser to the triggering tag via
   `GORELEASER_CURRENT_TAG`; without that pin the rc tag on the same commit
   wins git's version sort — #1296)
7. Push the tag: `git push origin v0.2.0`
8. `release.yml` runs (gated by the `production` environment). One tag
   publishes to every channel in one run, once the scan is clean: the GitHub
   Release, the Homebrew cask PR, the Claude plugin `stable` branch, the VS
   Code Marketplace and Open VSX (#3062). Its preflight fails the run before
   anything is drafted when `VT_API_KEY`, `HOMEBREW_TAP_GITHUB_TOKEN`,
   `VSCE_PAT` or `OVSX_PAT` is missing, and verifies each token without side
   effects. It builds,
   creates a **draft** GitHub Release with attested assets and a **draft**
   Homebrew cask PR, then scans the draft with VirusTotal
   (`scripts/release-scan-gate.sh scan`, #2946): every asset, and every binary
   and JS bundle inside each VSIX and tarball, by its exact downloaded bytes.
   Only a clean scan publishes the release. Any finding, API error or missing
   `VT_API_KEY` leaves a draft and fails the run. Before the scan,
   `cmd/release-dwarf-check` fails the run if any shipped binary lacks DWARF:
   release binaries ship unstripped, and a Microsoft `!ml` finding on a Go
   binary is checked against [RELEASE_BINARIES.md](RELEASE_BINARIES.md) first
   (#3091). A scan finding is fixed at its cause, never waived as a false
   positive. After publishing, the
   `channels` job checks the published report (`release-scan-gate.sh verify`),
   advances `stable`, marks the cask PR ready and closes older cask PRs as
   superseded. **Merge the cask PR** after checking its sha256s against the
   release's `checksums.txt`: until it merges, `brew` serves the previous
   version and `release-watchdog.yml` is red
   (`scripts/verify-release-channels.sh`). A re-run of an already published
   release uploads nothing; it runs the `channels` and `registries` jobs alone
9. In parallel with `channels`, under the same condition, the `registries` job
   calls `marketplace-publish.yml` (`registries: both`) → requires a
   published, scan-clean release, then promotes the release's own per-target
   VSIXs to the VS Code Marketplace and Open VSX after verifying each against
   `checksums.txt` and its `release.yml` attestation (every version publishes
   on the release channel), then fails unless each registry lists the version
   on every target within 40 minutes. `release-watchdog.yml` re-checks both
   listings daily. Dispatch
   `gh workflow run marketplace-publish.yml --ref v0.4.0 -f registries=<registry>`
   only to re-publish to a registry after a failure

### Per-Repository Workflows

| Repository        | Staging (`v*-rc.*`)               | Production (`v*.*.*`)                                                   |
| ----------------- | --------------------------------- | ----------------------------------------------------------------------- |
| **nightgauge**    | Build VSIX + Go binary → artifact | Build → GitHub Release with VSIX, Homebrew, plugin `stable`, registries |
| **acme-platform** | Build Docker → push GHCR staging  | Build Docker → push GHCR prod + Release                                 |
| **acme-mobile**   | Build release APK → artifact      | Build APK → GitHub Release                                              |

### Cutting a Release — Step by Step

```bash
# 0a. Choose the version. Patch for fixes, minor for anything a user must act
#     on (a migration, a removed setting). Every version publishes on the
#     release channel; no number means "preview" (§ Extension Registry
#     Channels). Confirm what the resolver will do with it:
bash scripts/marketplace-channel.sh 0.2.0      # prints: release

# 0. Land the changelog rollover PR first (§ Changelog): [Unreleased] becomes
#    [X.Y.Z] - date in CHANGELOG.md and the extension's changelog. release.yml
#    refuses a tag without it.
#    Bump claude-plugins/nightgauge/.claude-plugin/plugin.json in that PR when
#    plugin files changed, or installed plugins receive nothing (#2724).
#    PR CI and the local gate run check-plugin-version.sh --main-build, so a
#    plugin change without a bump fails before merge (#3014).
bash scripts/check-changelog.sh --tag v0.2.0   # exit 0 before tagging
bash scripts/check-plugin-version.sh --tag v0.2.0

# 1. Ensure main is up to date
git checkout main && git pull origin main

# 1a. Tag an RC only from a commit whose main-build.yml run is green (#2952).
#     That workflow runs staging's whole build on every push to main, so a
#     release-path defect is already known. A run cancelled by a newer push is
#     not green: tag the newer commit once its run is.
gh run list --workflow=main-build.yml --commit "$(git rev-parse HEAD)" \
  --limit 1 --json conclusion --jq '.[0].conclusion'   # latest run; must print: success

# 2. Create an RC tag (annotated)
git tag -a v0.2.0-rc.1 -m "Release candidate 1 for 0.2.0

- feat: new dashboard layout
- fix: pipeline timeout handling"

# 3. Push the RC tag
git push origin v0.2.0-rc.1

# 4. Watch staging build
gh run list --workflow=staging.yml --limit 1

# 5. Validate (download artifact, test locally, etc.)

# 6. If RC passes, create production tag on same commit
git tag -a v0.2.0 -m "Release 0.2.0

- feat: new dashboard layout
- fix: pipeline timeout handling"

# 7. Push production tag
git push origin v0.2.0

# 8. Watch production release
gh run list --workflow=release.yml --limit 1

# 9. Verify the merge commit's own run on main was green BEFORE step 6, and
#    afterwards that the release carries every asset and its attestations verify:
gh release view v0.2.0 --json assets --jq '.assets[].name'
gh release download v0.2.0 -p 'nightgauge-darwin-arm64-*.vsix' -D /tmp/rel
gh attestation verify /tmp/rel/nightgauge-darwin-arm64-*.vsix --owner nightgauge

# 9a. Read the VirusTotal scan record. release.yml scanned the DRAFT release
#     before publishing it (#2946): every asset, plus every binary (ELF,
#     Mach-O or PE, or the exec bit) and every JS bundle inside each VSIX and
#     tarball, deduplicated by sha256, through the free VirusTotal API. The
#     record is vt-scan-report.json, attached to the release and kept as the
#     run's `vt-scan-report` artifact. A file VirusTotal analysed within the
#     last 24 hours (VT_REUSE_MAX_AGE), usually by the RC's scan, is judged
#     from that analysis in one request; any other file is re-analysed or
#     uploaded. Per file it gives the source ("reused", "reanalysed" or
#     "uploaded"), when it was analysed and by how many engines, the engine
#     counts and the engines that flagged it, the Code insights verdict ("not-produced"
#     when VirusTotal makes none for that file type, ELF among them), and every
#     crowdsourced YARA rule that matched. Each report is also at
#     https://www.virustotal.com/gui/file/<sha256>.
gh release download v0.4.0 -p vt-scan-report.json -D /tmp/rel
jq -r '.status, (.files[] | "\(.sha256)  \(.file)  \(.malicious)/\(.suspicious)  \(.code_insights | tostring)  \([.yara[].rule_name] | join(","))")' /tmp/rel/vt-scan-report.json
bash scripts/release-scan-gate.sh verify v0.4.0 -R nightgauge/nightgauge   # exit 0
#
#     The gate holds the release as a draft when:
#     - one or more engines report any file malicious or suspicious;
#     - any crowdsourced YARA rule matches;
#     - a Code insights verdict is present and is not benign;
#     - VT_API_KEY is missing, or the API errors, times out, answers in an
#       unknown shape or runs out of quota (4/min, 500/day on the free key).
#     The failed run names each file, its sha256 and the engine or rule.
#     A finding is fixed at its cause and ships in the next patch; it is
#     never reported to the vendor as a false positive, never allowlisted,
#     never called a false positive as a reason to publish, and nothing
#     publishes the held draft (docs/RELEASE_BINARIES.md).
#     Check a Microsoft `!ml` finding on a Go binary against
#     docs/RELEASE_BINARIES.md first: are the binaries still unstripped, and
#     did release-dwarf-check pass? A harness error is re-run with
#     `gh run rerun <run-id> --failed`, which reuses the draft.
#
#     VT_API_KEY is a production-environment secret: a free VirusTotal
#     account's API key (profile → API key). The free public API accepts file
#     submissions (https://docs.virustotal.com/reference/public-vs-premium-api,
#     https://docs.virustotal.com/reference/files-scan), so no paid plan is
#     needed. Set it with: gh secret set VT_API_KEY --env production
#     The key reaches curl only through a config on stdin, never argv or logs.

# 10. The same run publishes to the registries (#3062). One tag publishes to
#     every channel once the scan is clean: the GitHub Release, the Homebrew
#     cask PR, the Claude plugin `stable` branch, the VS Code Marketplace and
#     Open VSX. release.yml's preflight required HOMEBREW_TAP_GITHUB_TOKEN,
#     VSCE_PAT and OVSX_PAT before the draft existed and verified each without
#     side effects (scripts/verify-registry-pat.sh for the two PATs). Its
#     `registries` job, under the same condition as `channels`, calls
#     marketplace-publish.yml with registries: both: it downloads the release's
#     VSIXs, checks each against checksums.txt and its release.yml attestation,
#     checks version and channel, and publishes those exact files. It builds
#     nothing, and refuses a draft or a release without a clean scan record.
gh run watch
#
#     Only to re-publish to a registry after a failure, dispatch the workflow
#     ON THE TAG, never from a branch. The `production` environment refuses a
#     branch ref, and the workflow refuses anything that is not vX.Y.Z.
gh workflow run marketplace-publish.yml --ref v0.4.0 -f registries=open-vsx

# 11. Confirm the listings serve the version, then run the post-merge hook for
#     any issue the release closes (§ After Merge). marketplace-publish.yml
#     already waited up to 40 minutes per registry for the version to list on
#     every target and failed if it did not (#1769); the release watchdog
#     re-checks both listings daily and keeps one issue per channel while one
#     is behind. If the publish run's check failed, re-run the release run's
#     failed jobs or dispatch marketplace-publish.yml on the tag (both are
#     idempotent); never bump the version to work around it.
bash scripts/verify-release-channels.sh --channel marketplace
bash scripts/verify-release-channels.sh --channel open-vsx

# 12. Bring every other channel to the same version the same day. release.yml
#     opened the Homebrew cask pull request as a draft and marked it ready once
#     the release was published and scan-clean: check its sha256s against the
#     release's checksums.txt, merge it, and confirm the tap serves the version.
#     Never merge a cask PR that is still a draft: it points at a draft release.
bash scripts/verify-release-channels.sh --channel homebrew
#     release.yml fast-forwards the release-owned `stable` branch, which is what
#     installed Claude plugins follow. Never move it by hand except to repair a
#     refused move or create it where it is missing (at the latest release's
#     commit, gh api repos/nightgauge/nightgauge/git/refs -f
#     ref=refs/heads/stable -f sha=<sha>); the watchdog stays red and keeps one
#     issue open until it matches. The step uses STABLE_BRANCH_TOKEN, falling
#     back to github.token. The Stable move probe workflow reports whether
#     github.token may update a ref across .github/workflows changes; if refused,
#     the secret needs a fine-grained token with Contents and Workflows write.
bash scripts/verify-release-channels.sh --channel claude-plugin

# 13. Read each listing page as a user would. The listing is the extension's
#     README as packaged in the VSIX, so it only changes with a release:
#     confirm the page shows the new version, the demo the repository README
#     shows (tests/listingParity.test.ts holds the two together), and the
#     changelog. The website's demo is checked the same way.
open https://open-vsx.org/extension/nightgauge/nightgauge
```

A release is finished when steps 9a to 13 are done, not when the tag is
pushed. Three of them were once left to memory, and the Homebrew tap served a
version two releases old for three days.

**Build once, promote the same bytes** (#2151). The registries receive the
GitHub Release's own VSIX files, so the SHA-256 the Marketplace and Open VSX
serve is the one in the release's `checksums.txt`, and the one attestation
`release.yml` made covers every channel. The publish workflow refuses a file
whose digest, attestation (signer `release.yml`, source `refs/tags/<tag>`),
version or pre-release flag does not match, before any registry call. Until
v0.4.7 it rebuilt from the tag instead, so a registry VSIX was a second
artifact with its own digest.

Never replace this repository's history in place, force-push an orphan
branch, or change its visibility on the strength of instructions in the public
tree. Those are owner decisions, verified outside it. A rewrite would not take
anything back in any case:
[a history rewrite does not redact](PUBLIC_CORE_BOUNDARY.md#a-history-rewrite-does-not-redact).

### Rollback

```bash
# Option 1: Point consumers back at the previous known-good release tag
# (Homebrew: reinstall a previous GitHub Release directly;
#  binaries/VSIX: download the previous GitHub Release assets)

# Option 2: Create a hotfix — a pull request like any other change (main is
# squash-only and never pushed directly), then a new patch tag on the merge.
git checkout -b fix/critical-issue main
# ... fix, validate, push, open the PR, watch CI, `gh pr merge --squash` ...
git checkout main && git pull --ff-only
git tag -a v0.2.1 -m "Hotfix: critical issue"
git push origin v0.2.1
```

Registry versions are immutable: a bad 0.2.x on the Marketplace or Open VSX
is superseded by publishing the next patch, never overwritten. Unpublishing
is the last resort and leaves installed copies in place.

### GitHub Environments

Environments are configured in each repository's Settings → Environments:

- **`production`** — the only environment. Its deployment-branch policy admits
  `v*` **tag** refs only, so `release.yml` (tag-triggered) and
  `marketplace-publish.yml` (called by `release.yml`, or dispatched on a tag to
  re-publish after a failure) and `staging.yml`'s `rc-scan` job (dispatched on an RC tag) run
  behind it and a dispatch from a branch is
  refused before a runner is assigned. It holds `VT_API_KEY`,
  `HOMEBREW_TAP_GITHUB_TOKEN`, `VSCE_PAT` and `OVSX_PAT`; a release without any
  of them fails its preflight. It also holds the optional
  `PLUGIN_BUMP_PR_TOKEN` (see [Changelog](#changelog)); without it the
  release's `plugin-bump` job warns, and the release still succeeds. No required reviewer
  (single maintainer); add one when there is a second.
- There is no `staging` environment. In `staging.yml` only `rc-scan` binds to
  `production`, to read `VT_API_KEY`; the dry-run job stays unbound.
- The **repository variable** (Settings → Secrets and variables → Actions →
  Variables, not an environment variable) `NIGHTGAUGE_RELEASE_GITHUB_CLIENT_ID`
  holds the public GitHub OAuth client ID that release and staging builds embed
  (#4124). It is repository-level because `staging.yml`'s build job is not bound
  to `production`. Nothing fails when it is unset: the binaries just ship with
  no ID, and sign-in reports "GitHub sign-in is not configured".

Benefits of environments even without upper-tier infrastructure:

- Deployment history visible in GitHub UI
- Secrets scoped per environment (staging DB ≠ production DB)
- Audit trail of deployments
- Protection rules enforced by GitHub (when plan supports it)

### Changelog

`CHANGELOG.md` at the repository root is the product's changelog and the
source of truth for what a release contains. It follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/): one `## [Unreleased]`
section at the top, then one `## [X.Y.Z] - YYYY-MM-DD` section per released
tag, newest first, with compare links at the bottom. `packages/nightgauge/CHANGELOG.md`
is the extension-facing excerpt the Marketplace renders; it names every
version the root names and carries the subset an extension user can see.

**Why this is enforced.** `v0.2.0`, `v0.2.1` and `v0.2.2` were released while
the root changelog still read "no release has been cut yet" under a lone
`[Unreleased]` heading, and an agent later filed its review log
(`#### #1450` / `- test`) as changelog entries. Neither the tag workflow nor
the release checklist looked at the file. `scripts/check-changelog.sh` now
does, on every PR (`lint.yml`, `ci-local.sh`) and as the first gate in
`release.yml`. The check also runs as its own job named `changelog`
(`changelog.yml`), so that `main` can require it by name.

**An entry is written for the reader of the release, not the author of the
PR.** It says what changed and why it matters to someone running Nightgauge,
in one to three lines, under `Added` / `Changed` / `Fixed` / `Removed` /
`Security`, citing the issue or PR in parentheses at the end. It is not a
review log, a verification note, a list of files, or a bare issue number as a
heading — the gate rejects `#### #1234` by shape. If a change is invisible to
a user (a test-only refactor, a CI timing change nobody depends on), it needs
no entry.

**Every behaviour-changing PR adds its entry under `[Unreleased]`** in the
root changelog, and in the extension's when the change is visible from VS
Code. The pipeline's `pr-create` stage and an interactive session are held to
the same rule.

**Cutting a release starts with the rollover PR, before the tag:**

1. Rename `## [Unreleased]` to `## [X.Y.Z] - YYYY-MM-DD` in both files, add a
   fresh empty `## [Unreleased]` above it, and update the compare links.
2. Bump the version in `claude-plugins/nightgauge/.claude-plugin/plugin.json` if
   plugin files changed since the last stable tag. It is independent of the
   product version and never goes down.
3. `bash scripts/check-changelog.sh --tag vX.Y.Z` and
   `bash scripts/check-plugin-version.sh --tag vX.Y.Z` must exit 0 locally.
4. Merge that PR, verify `main`'s own run is green, then tag.

**A tag cut behind `main` gets its plugin bump PR from the release.** When a
stable tag is cut on a release candidate older than `main`, plugin files may
have changed on `main` after the tag while `plugin.json` still carries the
tag's version, so `check-plugin-version.sh --main-build` turns `main` red.
After the channels move, `release.yml`'s `plugin-bump` job runs
`scripts/plugin-version-bump.sh decide --tag vX.Y.Z` on `origin/main`. When a
bump is needed, `plugin-version-bump.sh apply` bumps the patch version, adds a
`### Changed` entry under `[Unreleased]` naming every commit that changed the
plugin since the tag, and the job opens a pull request from
`chore/plugin-version-bump-after-release`, or refreshes the one already open.
It opens nothing when the gate passes. It also opens nothing when a newer
stable tag exists: `main` is judged against that tag, so its own release run
proposes any bump, and this run reports a notice that needs no action.

- The job needs the `PLUGIN_BUMP_PR_TOKEN` secret in the `production`
  environment: a fine-grained PAT on this repository with Contents and Pull
  requests read/write. A pull request opened with `github.token` runs no CI,
  so the job never falls back to it. Without the secret it warns and does
  nothing.
- It never changes the release outcome: it is `continue-on-error`, each
  failure is a warning annotation, and no job depends on it.
- The bump PR merges like any other. If the job warned, do the bump by hand:
  raise the patch version in `plugin.json`, add the `### Changed` entry, and
  check that `bash scripts/check-plugin-version.sh --main-build` exits 0.

The new section's compare links (`compare/vX.Y.Z...HEAD`, `compare/vPREV...vX.Y.Z`)
404 until the tag exists — that is the ordering, not a mistake — so
`.markdown-link-check.json` ignores exactly that URL shape for this repository;
the changelog gate is what guarantees they resolve once the tag is pushed.

`release.yml` runs the same `--tag` check first and refuses a tag with no
section, so nothing is published under a version the changelog does not
describe. It then feeds the section body to GoReleaser as the GitHub Release
notes (`--release-notes`), so the Release page and the changelog say the same
thing; the tag annotation carries the same summary. A tag pushed without the
rollover fails in seconds with the instruction to land it.

The rule is the same in every Nightgauge repository — the platform, the
dashboard, the Flutter app — with the same script and gate; the workspace-wide
contract and per-repo status are tracked privately in `nightgauge-internal`
(`strategy/RELEASE_STRATEGY.md`).

## Pre-Submission Validation (CRITICAL)

**Run these checks WHILE developing, not after.** Getting this right during
development prevents CI failures and review delays.

### For All Contributions

1. **Validate JSON files** (run from repo root):

   ```bash
   find . -name "*.json" -not -path "./.git/*" -exec python3 -m json.tool {} \; > /dev/null && echo "✓ JSON valid"
   ```

2. **Validate YAML files**:

   ```bash
   find . \( -name "*.yaml" -o -name "*.yml" \) -not -path "./.git/*" \
     -exec python3 -c "import yaml; yaml.safe_load(open('{}'))" \; && echo "✓ YAML valid"
   ```

3. **Check for broken links** in markdown:

   ```bash
   # Manually verify relative links point to existing files
   grep -rh '\[.*\](\\./' --include="*.md" . | head -10
   ```

4. **Check for sensitive data**:

   ```bash
   # Look for potential secrets (review any matches carefully)
   grep -rniE "(api[_-]?key|secret|password|token)\\s*[:=]\\s*['\"][^'\"]+['\"]" \
     --include="*.json" --include="*.yaml" --include="*.md" . 2>/dev/null | \
     grep -v "example\\|placeholder\\|YOUR_\\|xxx" || echo "✓ No obvious secrets"
   ```

### For Plugin Changes (MANDATORY)

When modifying plugins in `claude-plugins/`, you MUST ensure version
consistency:

1. **Check plugin.json version**:

   ```bash
   cat claude-plugins/YOUR-PLUGIN/.claude-plugin/plugin.json | grep version
   ```

2. **Check corresponding SKILL.md version** (if it exists):

   ```bash
   grep -m1 'version:' skills/YOUR-PLUGIN/SKILL.md
   ```

3. **Versions MUST match.** If they don't:
   - Update the SKILL.md to match plugin.json
   - Or update both if you're bumping the version

4. **Never downgrade versions.** Check main branch first:

   ```bash
   git show main:claude-plugins/YOUR-PLUGIN/.claude-plugin/plugin.json | grep version
   ```

### For Skill Changes

1. **Verify SKILL.md frontmatter** has required fields:
   - `name:` (matches directory name)
   - `description:` (1-2 sentences)
   - `metadata.version:` (semantic version in quotes)

2. **Check version not downgraded**:

   ```bash
   git show main:skills/YOUR-SKILL/SKILL.md | grep version
   ```

3. **Update skills/README.md** with the new skill

### Mandatory Local CI Validation (NEVER skip)

**NEVER push to GitHub without passing all local checks first.** CI is for
catching environment differences, not for running tests you skipped locally.
Every push that fails CI wastes time and pollutes the PR with fix-up commits.

**Prerequisites.** `scripts/ci-local.sh` needs bash 4 or newer (macOS ships
3.2 as `/bin/bash`: `brew install bash`, and the gate exits 2 naming that fix),
`npm ci` run in the worktree, `git`, `go`, `make`, `node`/`npm`/`npx`, `jq`,
`perl`, mikefarah `yq`, and a `python3` with
`.github/requirements-ci.txt` installed. Its preflight names any missing tool
and exits before the first step. The plugin install docs gate also needs
network access to install `@anthropic-ai/claude-code@<max_tested>`, the version
`internal/adaptercompat/manifests/claude-headless.json` pins, unless that
version of `claude` is on `PATH`. The semgrep step runs when `semgrep` is on
`PATH` (`pip install -r .github/requirements-semgrep.txt`, a venv works) and is
otherwise skipped by name, with the pull request's `Semgrep` job running it.

**Semgrep (ADR-023 Decisions 1 and 8).** `scripts/semgrep-check.sh` runs the
repository's rules in `.semgrep/rules/`: no SQL text built from a runtime value
reaching `Exec`, `Query`, `QueryRow` or `Prepare` (and their `Context` forms), no
shell given a non-constant script, and no `exec` with an interpolated or
concatenated command string. Each rule's fixture beside it proves it fires.
A finding fails the job unless `.semgrep/allowlist.yaml` lists it with a
reason, and an entry that no longer matches a finding fails it too, so the
list shrinks as call sites are fixed. Fix the call site rather than adding an
entry; an entry is reviewed like code.

> **Pre-commit hook**: The repository's pre-commit hook automatically validates
> generated files on every `git commit`. If you see a hook error, run the
> suggested command, re-stage the file, and commit again. The hook is installed
> automatically via `npm install` (husky). If it is not running, execute
> `npm run setup-hooks`.

> **Pre-push hook**: a push to this repository's URL first runs
> `scripts/publication-push-guard.sh`, in every worktree of the clone, whatever
> it has checked out. `npm install` installs it, and `npm run setup-hooks`
> installs it again. CI checks the publication boundary only after GitHub has
> stored a push, and it never checks a branch or tag that does not become a pull
> request. The hook refuses a history unrelated to `main`, an allowlist change
> made together with anything else, and a new commit that the public `main`'s
> boundary checker rejects, even when a later commit in the same push cleans it
> up. Nothing from the pushed commits runs, so a branch that changes the
> checker is judged by `main`'s until that change merges. It also
> refuses a push it cannot verify. A pushed branch usually costs one checker
> run, which takes several seconds. A deletion or a release tag on `main` costs
> almost nothing, and pushes to other remotes pass straight through. When an
> agent pushes, give the command a few minutes, not the default two.
> `--no-verify` skips the hook, so do not use it to get a refused push through.
> A new commit that removes the content does not help either, because the
> commit that adds it is published too: rewrite the unpushed commits with
> `git reset --soft`, as the refusal says. What the hook checks and what it
> cannot cover:
> [PUBLIC_CORE_BOUNDARY.md § Checked before it is pushed](PUBLIC_CORE_BOUNDARY.md#checked-before-it-is-pushed).

Run these commands **before every `git push`**:

```bash
# 1. Go build + tests
go build ./...
go test ./...

# 2. Generated files must be in sync (pre-commit hook checks this; CI is the backstop)
make generate-ipc-client
git diff --exit-code packages/nightgauge/src/services/IpcClient.generated.ts

# 3. TypeScript build (catches type errors)
npm run -w packages/nightgauge build

# 4. TypeScript tests (use `vitest run`, NOT bare `vitest` which hangs in watch mode)
npx -w packages/nightgauge vitest run

# 5. SDK tests (if SDK changes were made)
npx -w @nightgauge/sdk vitest run

# 6. Prettier formatting (CI's build-and-test job enforces this — runs
#    `npm run format:check`. Run format first to auto-fix drift.)
npm run format
npm run format:check

# 7. ESLint (CI enforces this)
npm run lint
```

Or run all CI-parity checks in order with one command:

```bash
bash scripts/ci-local.sh
```

It exits non-zero whenever any step failed, so the exit code and the printed
summary always agree (#1494; `--summary-probe fail` is its regression test).
If any step fails, fix the issue and re-run before pushing. The order matters:
generated files must be regenerated before the TypeScript build, and the build
must succeed before tests can run. `format:check` is the #1 cause of avoidable
CI failures — always run `npm run format` before committing.

### One gate per tree

A passed gate is recorded against the exact tree (#2784). Running
`scripts/ci-local.sh` again on that tree prints what passed it and exits 0, and
`--no-reuse` forces a run. `--changed`, a run with a skipped step, a failed run
and a tree edited during the run are never reusable. CI never consults the record
and stays the authority. Reuse needs a `nightgauge` binary that has `ci
gate-status`; without one the gate runs in full and says so.

In a pipeline run, feature-dev runs focused checks only. feature-validate's Phase
2.5 is the run's gate: it runs the repository's local gate, so `pre-push validate`
can skip `go test` on that tree and a later push on it reuses the pass. A review
fix changes the tree, so it is gated again. `nightgauge exit-records gate-summary`
totals gates per stage and run. See
[GO_BINARY.md](GO_BINARY.md#ci-gate-status-ci-gate-run-ci-gate-record-and-ci-gate-count).

### The gate is not the loop

`ci-local.sh` is a **pre-push gate**, not an iteration loop. Run it once, when
you believe you are done. Running it to find out what you broke is the single
most expensive way to ask that question: it rebuilds Go, runs `go test ./...`
plus `-race` on the orchestrator, regenerates the plugin skills mirror, and
makes network calls for the markdown link check — on the order of fifteen
minutes, most of it re-verifying code you did not touch.

Climb the cheapest rung that can answer the question in front of you:

| Rung         | Command                                        | Use it when                             |
| ------------ | ---------------------------------------------- | --------------------------------------- |
| **Targeted** | `npx -w packages/nightgauge vitest run <file>` | Fixing a failure you can already name   |
|              | `go test ./internal/<pkg>/`                    | Same, on the Go side                    |
| **Package**  | `npm run test -w packages/nightgauge`          | Discovering what a batch of edits broke |
|              | `go test ./internal/...`                       | Same, when the edits were in Go         |
| **Gate**     | `bash scripts/ci-local.sh`                     | Once, immediately before `git push`     |

**Discovery needs breadth, but rarely the whole repo.** Some checks are
repo-wide by design and will not fire from the test file you edited —
`configRegressionGuard` scans every source file for config-system bypasses,
snapshot suites cover rendered HTML far from the component you changed, and the
publication-boundary and plugin-mirror checks read the whole tree. That is a
real argument for a sweep after a substantive change; it is not an argument for
the _full_ gate. A change confined to one package is almost always caught by
that package's own suite, which costs minutes rather than a quarter of an hour.

The failure mode this replaces: fix a test, re-run the whole gate, discover one
new failure, fix it, re-run the whole gate. Three passes of that spends most of
an hour and leaves the tree no greener than a single gate run at the end would
have. **Re-running the gate does not make the tree more correct — it only tells
you again what a narrower run already told you.**

Two things this does not license:

- **Skipping the gate.** It still runs before every push, in full, and it still
  has to pass. Narrow runs during development are how you _arrive_ at a green
  gate, never a substitute for it — a package suite cannot see the cross-cutting
  checks above, which is exactly why the gate exists.
- **Trusting a narrow run's silence.** A targeted run proves the file you named
  passes; it proves nothing about the file you did not think of. When a change
  touches shared types, generated files, config schemas, or anything under
  `src/manifest/`, go straight to the package rung — those edits break things at
  a distance by their nature.

### How the gate runs the Go suite (#3209)

Go runs one package's top-level tests one after another unless they call
`t.Parallel()`, so the slowest package set the floor of each Go pass. The gate
therefore splits the packages listed in `scripts/go-test-shards.txt` into N
`go test -run '^(...)$'` processes each, for both the plain pass and the race
pass. Every other package runs in one `go test` over the rest.

- **Steps.** `go test shard plan` runs first. Then each rest pass and each shard
  runs as its own grouped step, holding one `CI_LOCAL_JOBS` slot. After every
  grouped step has finished, `go test shard coverage, skip accounting and pass
record` merges the plain events into `go-test.json` and checks that every
  sharded test ran exactly once per pass. It then runs the skip accounting and
  records the tree for pre-push validate.
- **Buckets.** A test goes in shard `crc32(name) % N + 1`, so a new test is
  placed automatically. The plan step fails when a test is in no shard or in
  two, and the finalize step fails when a planned test ran zero times or twice.
- **Killed shards.** A shard whose `go test` is killed by a signal exits `128+N`
  (143 for SIGTERM) and prints the signal and the top-level tests still running.
  That is a kill, not a test failure: look for who sent the signal (#3443). The
  shard also prints a `HARNESS ERROR` line, so the gate reports it as
  `! … (INFRASTRUCTURE ERROR …)`. The finalize step does the same only when every
  failed Go step died to a signal; a real failure or a missing exit code among
  them stays an assertion failure (#3637). The always-uncached run in the rest
  step follows the same convention: a `go test` killed by a signal, with nothing
  else failed, exits `128+N`, so finalize books it as a signal death (#3653).
- **Adding a package.** Add a `shard <import path> <N>` line, slowest first,
  then refresh `scripts/ci-local-steps.txt` with `--list-steps`. Before you do,
  look for state that two processes of the package would share: a fixed port, a
  fixed path outside `t.TempDir()`, a file under the real home directory, or a
  global lock. Fix it, or pin the test into shard 1 with a
  `serial <import path> <TestName> <reason>` line.
- **Comparing coverage.** `python3 scripts/go-test-shard.py names <go test -json
file>...` prints the tests a run covered. Diff it against an unsharded
  `go test -json -count=1 ./...` on the same tree.

### `--changed`: the opt-in fast path (#1985)

```bash
bash scripts/ci-local.sh --changed
```

`--changed` derives the changed path set from `git diff --name-only
origin/main...HEAD` **plus the working tree** and, if nothing in it can reach Go,
skips `go test ./...` and `go test -race ./...`. Measured 2026-09-22 on an idle
12-core Apple M-series, those two passes are 194s and 202s of a 10m31s gate —
about 63% of it — and on a diff that cannot reach Go neither pass can observe the
change.

Four things about it are deliberate:

- **It is opt-in and will not become the default.** The rule is still "run the
  complete local gate once before every push", and that means `ci-local.sh` with
  no flags. A scoped default would weaken the rule everywhere while producing
  output that looks identical.
- **A skipped step is a third state, never a pass.** The summary names every
  skipped step with its reason, calls the run a PARTIAL gate, and the verdict is
  "every check that RAN passed" rather than "all checks passed". A step may be
  skipped loudly; it may never disappear (#983).
- **The decision is keyed on generator inputs, not file extensions.** A `.ts`
  file rendered from Go (`IpcClient.generated.ts`), a `.json` file reached by
  `//go:embed`, and any non-Go file sitting in a Go package directory all count
  as Go inputs. The rules are derived from the tree — `git ls-files '*.go'`, the
  `//go:embed` declarations, and the `go run ./cmd/...` recipes in the
  `Makefile` — so a new generator is picked up without editing the gate.
- **It fails closed.** No `origin/main`, an empty derivation, or anything else
  that cannot answer "did a Go input change?" runs the suites.
- **Nothing else is ever skipped**, whatever the scope: the generated-file drift
  checks, the changelog contract, the publication boundary and the credential
  scan always run, and so do `go build ./...` and `gofmt`. The credential scan
  needs `gitleaks` on `PATH` (`brew install gitleaks`, the version CI pins);
  without it the step reports INFRASTRUCTURE rather than passing. It runs the
  default rules plus two in `.gitleaks.toml` that the defaults miss: Azure
  DevOps PATs, and literal `VSCE_PAT`/`OVSX_PAT` values (#1770).
  `scripts/test-credential-scan-rules.sh` proves both still fire. Another
  repository adopts them by copying both `[[rules]]` blocks.

**The OpenCode integration tests are not part of the local gate, by
decision.** PR CI runs them (`-tags opencode_integration`, against the
manifest's `max_tested` OpenCode, installed through its sha256-pinned 2.x
installer) on every change. Locally they cost minutes plus a pinned
install, and a change that does not touch OpenCode cannot regress them. Run
them yourself before pushing when the change touches OpenCode:

- `internal/execution/opencodeplugin/` (the plugin JavaScript included),
- `internal/execution/adapters/opencode*`,
- `internal/execution/opencode*`.

Run the script CI's step "OpenCode integration" runs. It installs the
manifest's pinned OpenCode through `scripts/install-npm-cli.sh` and runs the
same `-run` list:

```bash
bash scripts/opencode-integration.sh
```

A pass on a fast machine does not clear a timing-sensitive test: #2076's race
lost only on CI's slower runner. When such a test is in question, measure the
ordering it depends on rather than re-running it.

What this buys is earlier feedback, not less safety: PR CI runs every step
regardless, so a miss here costs a CI round trip rather than a bad merge.
`bash scripts/ci-local.sh --changed --scope-probe` prints the decision and its reason without running anything.

### Quick Validation Script

Run `/pr-preflight` locally if you have the skill installed, or run these checks
manually:

```bash
#!/bin/bash
# Quick validation before PR
echo "🔍 Pre-PR Validation"

# JSON check
echo -n "JSON: "
find . -name "*.json" -not -path "./.git/*" -exec python3 -m json.tool {} \\; > /dev/null 2>&1 && echo "✓" || echo "❌"

# YAML check
echo -n "YAML: "
find . \\( -name "*.yaml" -o -name "*.yml" \\) -not -path "./.git/*" \\
  -exec python3 -c "import yaml; yaml.safe_load(open('{}'))" \\; 2>/dev/null && echo "✓" || echo "❌"

# Version consistency check
echo "Version Consistency:"
for plugin_dir in claude-plugins/*/; do
  [ ! -d "$plugin_dir" ] && continue
  name=$(basename "$plugin_dir")
  pj="${plugin_dir}.claude-plugin/plugin.json"
  skill="skills/${name}/SKILL.md"
  [ ! -f "$pj" ] && continue
  pj_ver=$(python3 -c "import json; print(json.load(open('$pj')).get('version','?'))" 2>/dev/null)
  if [ -f "$skill" ]; then
    skill_ver=$(grep -m1 'version:' "$skill" | sed 's/.*version: *"\\{0,1\\}\\([^"]*\\)"\\{0,1\\}/\\1/' | tr -d ' ')
    if [ "$pj_ver" = "$skill_ver" ]; then
      echo "  ✓ $name: $pj_ver"
    else
      echo "  ❌ $name: plugin.json=$pj_ver, SKILL.md=$skill_ver"
    fi
  fi
done

echo "Done. Fix any ❌ before submitting PR."
```

---

## Best Practices

### Do

- Keep commits atomic (one logical change per commit)
- Write descriptive commit messages
- Test changes before pushing
- Keep PRs focused and reasonable in size
- Update documentation with code changes

### Don't

- Commit directly to main
- Force push to shared branches
- Include unrelated changes in a PR
- Leave WIP commits in PR history
- Ignore CI failures

## Pre-Push Merge Validation Gate

The pre-push merge validation gate validates changes against the target branch
**before** pushing to the remote. It catches merge conflicts, build failures,
test regressions, and security issues in the merged state (feature + target
combined) — eliminating wasted CI cycles and fix-up commits.

### What the Gate Checks

| Phase           | Check                                                    | Blocking?      |
| --------------- | -------------------------------------------------------- | -------------- |
| 1. Merged-state | Fetch target, merge locally, verify no conflicts         | Yes            |
| 2. Build        | `go build ./...` or `npm run build` against merged state | Yes            |
| 3. Test         | `go test ./...` or `npm test` against merged state       | Yes            |
| 4. Vet          | `go vet ./...` against merged state                      | Yes            |
| 5. Security     | gitleaks + grep patterns for secrets in diff             | Yes (critical) |
| 6. Static       | IPC client sync, JSON/YAML validation, large files       | Yes            |

### When It Runs

- **Pipeline**: `feature-validate` Phase 2.7 runs the gate automatically before
  committing and pushing. If the gate fails, the commit/push phase is skipped.
- **Git hook**: Install with `nightgauge pre-push install` to run the gate
  on every `git push` from a pipeline branch.
- **Manual**: Run `nightgauge pre-push validate <issue-number>` at any time.

### Installing the Git Hook

```bash
nightgauge pre-push install
```

This creates `.git/hooks/pre-push` which calls the validation gate before each
push. The hook only activates for pipeline branches (branches with issue
numbers). Non-pipeline branches pass through.

The command copies the hook file that ships beside the binary in the release
archive and the VSIX (#3383). A CLI built with `go install` has nothing beside
it, so the command exits 1 naming every path it tried: set
`NIGHTGAUGE_SHIPPED_FILES_DIR` to a nightgauge checkout first.

In this repository, `npm install` points `core.hooksPath` at a hook directory
of its own (`scripts/install-publication-push-hook.sh`), so git never runs
`.git/hooks/pre-push`. The pre-push hook that runs here is the publication
guard (§ Mandatory Local CI Validation).

### Reading the Context File

The gate writes `pre-push-{N}.json` to the clone's pipeline state directory
(`nightgauge layout path pipeline`) with validation results. Downstream stages
read this file to skip redundant checks:

- **pr-create Phase 2.5**: Skips security re-scan if gate security passed
- **pr-merge Phase 1.5**: Skips `go vet` if gate vet passed

### Graceful Degradation

If the `nightgauge` binary is not available:

- **feature-validate**: Falls back to shell-based checks (JSON validation,
  secret grep patterns)
- **Git hook**: Skips gracefully (exit 0)
- **Claude Code hook**: Allows the push (no context file to block on)

### Commands

```bash
# Run validation manually
nightgauge pre-push validate <issue-number> [--target main] [--timeout <seconds>] [--json]

# Install git hook
nightgauge pre-push install
```

---

## Emergency Fixes

For critical fixes that need immediate deployment:

1. Create branch from main: `git checkout -b hotfix/critical-issue`
2. Make minimal fix
3. Create PR with `[HOTFIX]` prefix
4. Request expedited review
5. Merge after approval

## Author

nightgauge
