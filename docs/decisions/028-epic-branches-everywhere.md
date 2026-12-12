# Epic Branches Everywhere — core leaves the merge queue

**Date:** 2026-12-12
**Author:** nightgauge
**Status:** Decided
**Issue:** #4060
**Supersedes:** core's use of the merge queue adopted with #2214

---

## Executive Summary

The epic merge strategy applies in every repository, core included. Each story
squash-merges into its epic branch, and when every story is done the epic
merges into `main` with a merge commit, so `main` keeps one revertable,
bisectable commit per story. Core's merge queue landed every pull request with
one method, `SQUASH`, so the scheduler skipped epic branches here (#3358). A
merge queue cannot squash one pull request and merge-commit another, so core
leaves the queue.

| #   | Topic             | Decision                                                                 | Rejected                                      |
| --- | ----------------- | ------------------------------------------------------------------------ | --------------------------------------------- |
| 1   | Epic strategy     | Stories squash into `epic/<N>-*`; the epic merges to `main` with `MERGE` | Squashing the epic; no epic branches in core  |
| 2   | Merge queue       | Core has none                                                            | A `MERGE` queue; keeping the `SQUASH` queue   |
| 3   | Up-to-date policy | `main` requires a pull request to be up to date before it merges         | Merging stale branches                        |
| 4   | Slow suites       | Every pull request runs them                                             | Leaving them to a queue that no longer exists |

## 1. Epic strategy

The pipeline is built for it: `pr.merge_strategy: squash` merges each story,
`pr.epic_merge_strategy: merge` merges the epic, and
`pipeline.auto_create_epic_branch: true` creates `epic/<N>-<slug>` when the
first sub-issue is picked up. Squashing the epic would collapse its stories
into one commit and throw away the granularity the epic exists to keep
(`docs/GIT_WORKFLOW.md § Epic Merge Strategy`).

The scheduler checks three settings before it creates an epic branch: the
repository's `allow_merge_commit`, the default branch's `pull_request` rule
`allowed_merge_methods`, and any merge-queue `merge_method` (#3358). Every
workspace repository now passes all three.

## 2. Merge queue

A merge queue lands everything it holds with one method.

- **`MERGE` queue (rejected).** Epic branches would work, but every
  standalone pull request would also land as a merge commit carrying its
  branch's work-in-progress commits, so `main` would lose its one-commit-per-
  change history.
- **`SQUASH` queue (rejected, the old state).** No epic branches: stories
  landed on `main` one squash commit each, with no epic integration point.

So core merges directly: stories and standalone pull requests squash, epics
merge. `nightgauge pr merge` merges directly on a branch without a queue and
enqueues on one with a queue, so the pipeline needs no change.

## 3. Up-to-date policy

Without the queue, the `main` ruleset's required checks are strict: a pull
request must be up to date with `main` before it merges. That keeps the
guarantee the queue gave, namely that the tested tree is the tree that lands.
For a squash the commit's tree is the pull request head's; for an epic the
merge commit's tree is the up-to-date epic branch's.

**Cost:** merges serialize. When one pull request merges, the others must
update and re-run their checks. Fold related changes into one pull request
rather than many.

## 4. Slow suites

`ci.yml` reads the live ruleset on every pull request and runs its heavy
suites there when no `merge_queue` rule exists, so it needed no change.
`lint.yml`'s three slowest self-tests (mirror drift, ci-local concurrency,
agent-skill install targets) ran only in the queue (#2923); they now run on
every pull request. Both workflows keep their `merge_group` trigger, so
re-enabling a queue later needs only a ruleset change and a new ADR.
