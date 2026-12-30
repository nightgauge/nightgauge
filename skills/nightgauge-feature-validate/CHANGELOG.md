# Changelog

All notable changes to the **nightgauge-feature-validate** skill will be
documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/), and this
project adheres to [Semantic Versioning](https://semver.org/).

## [Unreleased]

### Fixed

- **A missing mobile-mcp server is named (#4562).** A Claude stage starts with the
  servers its repository declares, so mobile-mcp must be in `.mcp.json`. Without
  it Phase 2.4 writes each spec's result as `error` with that reason.
- **Zero failure counts are written as their own item (#4414, #4455).** Command evidence
  uses `exit 0, 33 passed, 0 failed`; `pr-create` reports the parenthesised
  `exit 0 (33 passed, 0 failed)` unmet. A zero exit status beside the count
  may be written `exit 0`, `exit code: 0` or `exited with code 0`.
- **The stage commit leaves the issue's knowledge files uncommitted (#4276).** In a
  repository that tracks its knowledge base they are in the run's worktree, and
  `pr-create` commits them after its secret scan.
- **Runs inline instead of forking into `test-runner` (#2851).** The read-only
  agent could not run `nightgauge` or edit files, so a direct
  `/nightgauge:feature-validate` could not write `validate-{N}.json`.
- **The full local gate runs once per run, after the final independent-review
  round (#3207).** With the review on, Phase 2.5 runs only build, vet and the
  changed packages' tests, and a review `catch` re-runs those, never the full
  gate. The new Step 2.7.4 runs the one full gate on the tree the review passed,
  and puts `nightgauge ci gate-count` in the validate notes. `ci gate-run` exits
  75 (another gate holds this worktree) and 76 (superseded) are documented.
  Between rounds a repository that is not Go runs its build, lint and the
  changed workspaces' tests, never the full gate.

- **Each Step 2.7.3 review round re-prints the `ci-parity-check` phase marker
  (#3168).** The progress monitor counts it as productive, so a multi-round
  review with fixes is no longer killed as churn.

- **Step 6.0 records a `pr_note` for a criterion that asks for PR-description
  content (#3154).** pr-create renders it under `## Notes for acceptance
criteria`, so "the PR records the cause" can be met instead of always
  reading unmet.

- Phase 1.4 freshness check no longer aborts a merge that is already open, so a staged
  resolution survives (#2755).

### Changed

- Step 2.7.3 is now the Independent Review Gate: one review per tree, in a fresh context, through `nightgauge review`. The self-critique and its hand-recorded verdict are gone (#2839).
- Step 5.3 pushes with `nightgauge git push-branch`, which recovers a self-inflicted fork (a rebased PR branch) without force and exits 3 with `[branch-forked]` on a genuine fork (#2699).
- Step 5.3 handles `push-branch` exit 4 (`[push-auth-failed]`): it writes `validate-{N}.json` with the real verdict and `push_status: "auth_failed"` instead of withholding context, so a refused push is no longer reported as failed tests (#2742).
- Step 5.3's exit 3 now also covers a rejected push that could not be reconciled, and exit 1 means only a failure that was not a rejection (#2749).

### Fixed

- The full gate's log is kept as `gate-{N}.log` and named in `unit_tests.log`,
  and its Go result lines set the unit result, so a gate started in the
  background still reaches pr-create. A criterion asking for a command and its
  result in the PR body records both in its verdict's `evidence` (#2941).
- **A `catch` fails the run; it is not a log of findings (#2746).** A defect
  fixed in the fix loop gets `pass` and is described in the validate notes, and
  the gate judges the latest verdict per `gate_name`, so a retry's verdict
  supersedes an earlier one. Skill version 1.23.1.
- **Step 6.0 names the verdict shape pr-create reads (#2665).** Verdicts go in
  `acceptance_criteria_verdicts` as `{index, text, status, evidence}` with the
  0-based index and verbatim text from `ac-reconcile-{N}.json`; the step no
  longer says only `unmet` keeps the issue open. Skill version 1.23.0.

### Added

- **Out-of-scope findings are recorded (#479).** Pre-existing test failures and
  adversarial-review findings outside the acceptance criteria are recorded with
  `nightgauge discovered-work record` instead of being skipped silently or
  blocking validation.

- **Per-criterion verdicts (#2595).** `validate-{N}.json` records
  `acceptance_criteria_verdicts`, one `met`, `unmet` or `not_verifiable` per
  issue acceptance criterion with evidence. pr-create uses them to choose
  `Closes #N` or `Refs #N`.

### Removed

- **Batch mode removed (#366).** Nothing ever wrote `batch-{E}.json`, so the
  batch phase and the `_shared/BATCH_MODE.md` contract were dead weight in every
  run. They are gone; phase indices after it shift down by one. Grouping
  sub-issues into one PR is the epic-branch flow's job.

### Fixed

- **Every shell block derives the pipeline identifiers it reads (#1932).** Each
  `Bash` call is a fresh process, so a block that read `$ISSUE_NUMBER`,
  `$BRANCH` or `$REPO` from an earlier phase read an empty string, and
  `${VAR:-}` turned it into a valid blank. Each block now derives them itself:
  the issue number from `NIGHTGAUGE_ISSUE_NUMBER`, else the branch name; the
  repo from `NIGHTGAUGE_REPO`, else `nightgauge git repo-slug`; the branch from
  `git`. A missing value fails the block instead of writing a blank.
  `nightgauge preflight skill-shell-state` keeps it that way.

### Added

- **Compact render profile (#1663)** — `_profiles/compact.md`, selected by
  `nightgauge skill render --profile compact`, fits a 32768-token window while
  keeping every phase marker, gate and the `validate-{N}.json` contract.
- **Honesty and no-flaky-dismissal Gotchas (#1663)** — record every gate
  result as observed, never weakening a check to turn a catch into a pass; and
  never dismiss a failing test as flaky without root-causing it.

### Changed

- The clone's pipeline context files are read at `$(nightgauge layout path <class> <name>)`
  and written through `nightgauge layout write|append`, never by a
  `.nightgauge/...` path: they now live in the git directory (#2037, ADR-024
  § 7).
- The Exit Contract heading, its Gotcha and the Phase 8 comment drop a
  predecessor-tracker issue citation that cannot resolve in this repository.

- **Step 2.5 — Evidence of Execution Gate (#1261)** — Phase 2 now closes with
  `nightgauge gate check-test-execution`, which fails when the change adds test
  files the repo's own test command structurally cannot run (a Dart suite tagged
  for exclusion, or one outside every path the command names). Resolving it
  means running the suite and recording it with
  `nightgauge gate record-test-execution`, not deleting the tag or widening the
  test command. Silent and exit 0 in any repo that excludes nothing.

### Changed

- **Web UI Verification Gate (Phase 2.45) runtime** — the chained
  `nightgauge-verify-ui` skill now drives the browser with the Playwright CLI
  (`@playwright/cli` via Bash) instead of the Playwright MCP server; the gate's
  detect → start → drive → gate → teardown contract is unchanged.

## [1.18.0]

### Added

- **Adversarial Review Gate (Step 2.7.3, #4097)** — activates the dormant
  `nightgauge-adversarial-review` critics as a default validate gate. A
  four-lens fresh-eyes critique (correctness/security/reuse/tests) runs as a
  single-agent preflight; its verdict is recorded via
  `nightgauge gate record-metric --gate adversarial-review`, and a `catch`
  trips the deterministic `FeatureValidateGate` via gate-metrics — keeping the
  gate pure while gating quality-of-reasoning. Config: `pipeline.adversarial_review.enabled`
  (default `true`).

## [Earlier Unreleased]

### Added

- `orchestration:` frontmatter block (`mode: pipeline`) modelling validation as
  an ordered build → tests → CI-parity pipeline closed by an adversarial gate
  judge (`judge.gate: true`), consumed by the capability-routed `WorkflowEngine`
  and feeding the Go `FeatureValidateGate.Verify()` loop (epic #3899). Each
  stage's `promptRef` points at the same `_includes/*.md` the prose phases read,
  so the prose stays the portability floor. Skill version bumped to 1.17.0.

### Fixed

- Phase 6 project-board sync is now explicitly non-blocking
  - Uses canonical status label `status:in-progress` (not `in progress`)
  - Adds best-effort hook invocation guidance so sync failures do not fail
    `feature-validate` after context write
- Exit contract for `validate-{N}.json` write is now explicit (#3114)
  - Top-of-skill "Exit Contract — Read This First" calls out that the stage
    is incomplete until the context file exists, and that the orchestrator
    fallback is repo-blind so the skill must always write the file itself
  - Phase 8 now performs an explicit `test -s "$CONTEXT_FILE"` before
    declaring completion; missing file → exit 1 with a clear remediation

## [1.15.0] - 2026-04

### Added

- **Integration-test strict gate (#2909)**. Phase 2.1 now delegates detection,
  classification, and gate evaluation to the new `IntegrationTestGate` module
  in `@nightgauge/nightgauge-sdk`.
  - New config key `validation.integration_tests`: `"strict"` (default),
    `"best_effort"`, or `"off"`.
  - Env override: `NIGHTGAUGE_VALIDATION_INTEGRATION_TESTS`.
  - In `strict` mode, a repo that declares integration tests in CI but cannot
    run them locally (missing docker, postgres unreachable, etc.) fails the
    stage with `VALIDATION_STATUS=failed` instead of silently publishing a PR.
- Phase 4.9 and Phase 6 status computation now respect
  `INTEGRATION_GATE_STATUS`.

## [1.5.0] - 2026-02

### Added

- Step 1.6.4: Scope Dead Code Findings — cross-references dead code findings
  against changed files from `dev-{N}.json` to classify as current-issue
  (severity: error) or pre-existing (severity: warning)
- Step 1.6.5 (gating): Dead Code Gating Decision — configurable gate controlled
  by `validation.dead_code` config (default: `"gate"`)
  - `"gate"` — Fail validation if current-issue dead code found
  - `"warn"` — Log warnings only, do not block (backwards-compatible)
  - `"off"` — Skip dead code detection entirely
- Dead code gating integrated into Phase 5.1 status determination
- `build`, `dead_code_warnings`, and `unit_tests` fields added to SDK validate
  context schema (accepts versions 1.0-1.2)

### Changed

- Phase 1.6 upgraded from WARNING to CONFIGURABLE GATE
- Addresses issue #719 where dead code findings were not gating the pipeline

## [1.4.0] - 2026-02

### Added

- Ralph Wiggum Loop integration for self-healing build and test failures

## [1.3.0] - 2026-02

### Added

- Step 1.6.5: VSCode Command Argument Safety Check
  - Detects commands used in view/title and view/item/context menus
  - Checks if command handlers validate argument types before use
  - Warns when handlers lack Array.isArray, typeof, or instanceof checks
  - Addresses class of bugs where toolbar invocation passes unexpected types (PR
    #395)
- Enhanced VSCode extension manual checklist (Phase 3.1)
  - "Commands handle arguments correctly from all invocation contexts"
  - "Command handlers validate input types before processing"
  - "View/title toolbar commands handle non-array first arguments gracefully"

## [1.2.0] - 2026-02

### Added

- Phase 1.6: Dead Code Detection (warning phase)
  - Detects VSCode extension commands declared in package.json but never
    registered
  - Detects exported functions/classes that are never imported internally
  - Warns but does not block validation (addresses issue #125 root cause)
- `dead_code_warnings` field in validate-{N}.json output schema

### Changed

- Schema version bumped from 1.1 to 1.2 for validate-{N}.json

## [1.1.0] - 2026-02

### Added

- Phase 1.5: Build Verification (hard gate)
  - Detects build commands for Node.js, TypeScript, Python, Go, Rust projects
  - Build failure is a hard gate - cannot be bypassed by --auto-pass
  - Addresses issue #125 where build errors were merged

## [1.0.0] - 2026-02

### Added

- Initial release of nightgauge-feature-validate skill
- Reads dev context from /nightgauge-feature-dev
- Detects testing frameworks (Playwright, Cypress, Jest, Vitest, pytest)
- Detects project types (VSCode extension, CLI, API, UI, generic)
- Runs integration tests if configured
- Runs E2E tests if configured (Playwright, Cypress)
- Generates component-specific manual checklists
- Prompts user for manual verification
- Writes validate-{N}.json context for downstream /nightgauge-pr-create
- Supports --skip-manual flag for low-risk changes
- Supports --e2e-only flag for E2E-focused validation
- Supports --checklist-only flag for manual-only validation
- Supports --auto-pass flag for CI/automated pipelines
- Syncs project board status (idempotent)
