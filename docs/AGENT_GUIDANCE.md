# Agent Guidance and Documentation Routing

This document is the tool-neutral source for how Nightgauge repositories
organize agent instructions and route tasks to durable documentation.

## Instruction architecture

Use four layers, each with one responsibility:

1. Root `AGENTS.md` is the small operating contract. It holds every rule a
   session launched at the repository root must obey, and tells agents which
   documentation to read.
2. Nested `AGENTS.md` files add rules for one subtree. They never hold a rule
   that a root-launched session needs, because several tools never load them
   (see [How tools load instruction files](#how-tools-load-instruction-files)).
3. `CLAUDE.md` is an adapter. Its line 1 is exactly `@AGENTS.md`; anything
   below the import is Claude Code behavior only.
4. `docs/`, `standards/`, and task-specific skills own explanations,
   procedures, architecture, and reference material.

Instruction files are regular files. Do not symlink them, and do not import
across repositories: every repository must remain valid as an independent
clone, on every supported operating system, and on either side of the
public/private publication boundary. If several repositories need the same
short rule, distribute a bounded, hash-verified copy (see
[Adopting the structure in sibling repositories](#adopting-the-structure-in-sibling-repositories)).

Instructions guide model behavior. Requirements that must execute every time
belong in deterministic scripts, hooks, CI, schemas, or forge rulesets.

## How tools load instruction files

The [AGENTS.md specification](https://agents.md/) intends the closest file to
take precedence. Tools do not all implement that, so never rely on it:

| Tool                                                                                       | Root `AGENTS.md`                                                                                                            | Nested `AGENTS.md`                                                                                                                       | `CLAUDE.md`                                                                                                |
| ------------------------------------------------------------------------------------------ | --------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------- |
| [Claude Code](https://code.claude.com/docs/en/memory)                                      | Only through an `@AGENTS.md` import in `CLAUDE.md`                                                                          | Not read                                                                                                                                 | Ancestors load at launch; nested files load when Claude reads files in that subtree; root survives compact |
| [Codex](https://developers.openai.com/codex/guides/agents-md)                              | Yes                                                                                                                         | One file per directory from the project root down to the working directory, concatenated root first; nothing below the working directory | Not read                                                                                                   |
| [GitHub Copilot](https://docs.github.com/en/copilot/reference/custom-instructions-support) | Cloud agent, CLI, code review and VS Code chat; not github.com chat, Visual Studio, JetBrains, Eclipse, Xcode or IDE review | Cloud agent uses the nearest file; VS Code needs the experimental `chat.useNestedAgentsMdFiles` (off by default)                         | CLI and cloud agent; VS Code chat through `chat.useClaudeMdFile` (on by default)                           |
| [Cursor](https://cursor.com/docs/context/rules)                                            | Yes, always applied                                                                                                         | Yes                                                                                                                                      | Yes, the same way as `AGENTS.md`                                                                           |
| [Kiro](https://kiro.dev/docs/steering/)                                                    | Yes, always included                                                                                                        | Yes                                                                                                                                      | Not documented                                                                                             |

Consequences:

- A session started at the root in Claude Code or Codex sees only the root
  contract, so the root must be complete on its own.
- Codex stops reading at `project_doc_max_bytes` (32 KiB by default), so the
  root-to-deepest chain of `AGENTS.md` files must stay under that budget.
- Copilot surfaces that do not read `AGENTS.md` need a short
  `.github/copilot-instructions.md` pointer.
- Because Cursor, Copilot and VS Code also load `CLAUDE.md`, it must not carry
  commands, portable rules or documentation routing. Put Claude-only content
  below the import under a heading that names Claude Code.

## Nested instruction files

Add a nested `AGENTS.md` only when a subtree needs rules that do not apply to
the rest of the repository. When you do:

- keep it additive: never restate, weaken or override a root rule;
- list its path in the root `AGENTS.md`;
- add a sibling regular-file `CLAUDE.md` whose line 1 is `@AGENTS.md`, so
  Claude Code loads it when working in that subtree;
- keep the chain from the root `AGENTS.md` down to it under the byte budget.

A file that is a template for users, rather than guidance for this
repository, must not be named `AGENTS.md` or `CLAUDE.md`; several tools would
load it as instructions for its directory.

## Deterministic check

`scripts/check-agent-guidance.sh` enforces this architecture. It is portable
(bash 3.2 or later and POSIX tools), read-only, treats every file as data, and
prints every failure before exiting `1`; usage errors exit `2`.

| Flag                                                  | Default                  | Checks                                                                                             |
| ----------------------------------------------------- | ------------------------ | -------------------------------------------------------------------------------------------------- |
| `--root <dir>`                                        | git top level            | Repository to check                                                                                |
| `--routing <path>`                                    | `docs/AGENT_GUIDANCE.md` | Exists, has a documentation routing heading, and every path in its routing table resolves          |
| `--docs-index <path>`                                 | `docs/README.md`         | Links the routing file; `none` when the routing file is itself the index                           |
| `--agents-max-lines <n>`                              | `200`                    | Root `AGENTS.md` size                                                                              |
| `--claude-max-lines <n>`                              | `100`                    | Root `CLAUDE.md` size                                                                              |
| `--copilot-max-lines <n>`                             | `30`                     | `.github/copilot-instructions.md` size; it must reference `AGENTS.md`                              |
| `--chain-max-bytes <n>`                               | `32768`                  | Bytes of the root-to-deepest `AGENTS.md` chain                                                     |
| `--workspace-block required \| forbidden \| optional` | `optional`               | Marker-delimited workspace block and its recorded SHA-256                                          |
| `--require-claude yes \| no \| auto`                  | `auto`                   | `yes` requires root `CLAUDE.md`; `auto` checks it when present; `no` skips the root adapter checks |
| `--print-block-hash`                                  |                          | Print the computed workspace-block hash and exit                                                   |

Every flag has an environment fallback named `AGENT_GUIDANCE_<FLAG>` in upper
case with underscores, for example `AGENT_GUIDANCE_WORKSPACE_BLOCK`.

It also fails when root `AGENTS.md` is missing or a symlink, when its first
heading names a tool, or when it defers to `CLAUDE.md` (an `@CLAUDE.md` import,
or "read/see/follow/consult `CLAUDE.md` first/instead"); when `CLAUDE.md` does
not start with `@AGENTS.md`, owns a routing heading or routing table, or
contains a fenced shell block; when a nested `AGENTS.md` is unlisted or lacks
its sibling `CLAUDE.md`; when any tracked instruction file (`AGENTS.md`,
`CLAUDE.md`, `.github/copilot-instructions.md`, `.github/instructions/`,
`.claude/rules/`, `.cursor/rules/`) is a symlink; and when an `@` import in any
`CLAUDE.md` resolves outside the root. `scripts/test-agent-guidance-check.sh`
proves each failure with a mutation.

The routing file must also route the two places an agent consults before a
decision:

- **Decisions.** It contains a `decisions/` path or link, naming where this
  repository records its decisions.
- **Knowledge base.** When `.nightgauge/config.yaml` has a top-level
  `knowledge:` block whose own `enabled:` is `true`, it mentions
  `.nightgauge/knowledge/`. A missing file or block, or `enabled: false`, makes
  the rule inapplicable. The YAML is read as text and never evaluated.

CI runs both in `.github/workflows/agent-guidance.yml` as a job named exactly
`agent guidance`, with no path filter, so every workspace repository reports
the same check name and it can be required everywhere.

## Adopting the structure in sibling repositories

This repository owns the reference architecture, the canonical workspace block,
and the check. It does not rewrite independently cloned sibling repositories
as part of the same change. Adopt the structure in each sibling in a separate
session, branch, and pull request so that repository's own rules,
documentation, publication boundary, and validation gate remain authoritative.

For each sibling repository:

1. Start the session in the sibling repository and read its current
   `AGENTS.md`, `CLAUDE.md`, documentation index, and contribution workflow.
2. Make root `AGENTS.md` the concise, tool-neutral operating contract. Preserve
   repository-specific safety, validation, release, and merge rules outside
   the workspace block, including the command for its complete local gate.
3. Copy the block from `<!-- nightgauge-workspace-rules:begin v1 -->` through
   the matching end marker byte-for-byte from this repository's `AGENTS.md`.
   Never edit it in place; change it here first, then propagate.
4. Move durable explanations and documentation routing into
   `docs/AGENT_GUIDANCE.md` and link it from the repository's documentation
   index.
5. Make `CLAUDE.md` a regular file whose line 1 is `@AGENTS.md`, with only
   Claude Code-specific content below it.
6. Retain other tool adapters only where a supported surface does not load
   `AGENTS.md`; keep each adapter a short pointer instead of a second ruleset.
7. Copy `scripts/check-agent-guidance.sh`,
   `scripts/test-agent-guidance-check.sh` and `scripts/post-merge-check.sh`
   byte-for-byte. Wire the check into the local gate and into a CI job named
   `agent guidance` with `--workspace-block required` and any flags the
   repository needs, run the complete local gate, and land the change through
   its normal pull-request workflow.

Do not copy this repository's product-specific rules blindly. The workspace
block and the check are portable; each repository's operating contract is
local.

### Projects that use Nightgauge

Repositories that use Nightgauge, rather than build it, adopt the same
architecture through Smart Setup (`skills/smart-setup/`), without the workspace
block:

- It classifies the repository first. Files already in this architecture get
  an additive gap fill. A repository in the older layout — rules, commands or
  routing in `CLAUDE.md`, an `AGENTS.md` that defers to `CLAUDE.md` or is named
  after a tool, symlinked instruction files, over-budget files, or a committed
  managed steering block — gets a migration plan that lists every moved rule
  with its old and new location, plus a proposed diff for review. No rule is
  deleted and none is copied from another repository.
- It installs a byte-identical copy of `scripts/check-agent-guidance.sh`, which
  ships with the skill, and a CI job named `agent guidance` that runs it with
  `--workspace-block forbidden`, then asks the user to make that job a
  required status check. `lint.yml` and `scripts/ci-local.sh` keep the bundled
  copy byte-identical to this repository's script.
- `/smart-setup verify` reports conformance against the same checklist
  without changing anything.

## Durable knowledge

- Agent behavior and routing live in `AGENTS.md` and this document.
- Stable technical knowledge lives in the appropriate existing file under
  `docs/`; use the routing table below rather than creating a parallel
  document.
- Per-issue requirements and decisions live under `.nightgauge/knowledge/` and
  graduate according to [KNOWLEDGE_BASE.md](KNOWLEDGE_BASE.md).
- Private execution handoffs live in `nightgauge-internal/runbooks/handoffs/`.
  Verify their state against the repository before relying on it.
- This checkout's `session-handoff.md` (inside the git directory,
  `nightgauge layout path checkout session-handoff.md`) and the gitignored
  `.nightgauge/backlog-orchestrator-prompt.md` are per-machine runtime state,
  not handoffs; their state blocks are routinely stale.

## Session discipline

- Start a session in the repository that owns the issue. Cross-repository work
  uses one session and validation gate per changed repository.
- Keep the main context focused. Delegate bounded searches where supported and
  return conclusions rather than file dumps.
- Capture every spawned background process PID, terminate that PID explicitly,
  and verify it exited. Do not rely on a later shell's job table.
- Before concurrent issue work, compare likely file sets. Sequence work whose
  file sets overlap or are uncertain.

## Compatibility basis

- The [AGENTS.md specification](https://agents.md/) defines root and nested
  `AGENTS.md` files and intends the closest to win; the table above records
  where tools differ.
- [Claude Code memory guidance](https://code.claude.com/docs/en/memory)
  documents that Claude Code reads `CLAUDE.md`, not `AGENTS.md`, and recommends
  a `CLAUDE.md` that imports `@AGENTS.md`. It resolves imports relative to the
  importing file, skips imports inside code spans and fenced blocks, and
  suggests under 200 lines per file. A symlink is offered only when no
  Claude-specific content is needed and not on Windows; Nightgauge forbids it
  because other tools also read `CLAUDE.md`.
- [Claude Code best practices](https://code.claude.com/docs/en/best-practices)
  recommend keeping always-loaded instructions short and moving detailed or
  occasional workflows elsewhere.
- [Codex AGENTS.md guidance](https://developers.openai.com/codex/guides/agents-md)
  documents the root-to-working-directory walk and the 32 KiB default budget.
- [GitHub Copilot's support matrix](https://docs.github.com/en/copilot/reference/custom-instructions-support)
  shows that `AGENTS.md` support varies by surface, so its
  `.github/copilot-instructions.md` adapter remains a concise pointer.
- [Cursor rules](https://cursor.com/docs/context/rules) and
  [Kiro steering](https://kiro.dev/docs/steering/) include root and nested
  `AGENTS.md`; Cursor applies `CLAUDE.md` the same way.

## Documentation routing

Match the task to the table below, then read only the documents needed for the
work. The pipeline and every supported coding agent use this same map; it is not
owned by any tool-specific adapter.

| Topic                    | Primary Docs                                                                        | Keywords                                                                                                                                                                                                                                                                                                               |
| ------------------------ | ----------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Architecture             | docs/ARCHITECTURE.md                                                                | architecture, design, components, layers, structure                                                                                                                                                                                                                                                                    |
| Ecosystem                | docs/ECOSYSTEM.md                                                                   | ecosystem, platform, flutter, angular, mobile, web, cross-repo, integration, api                                                                                                                                                                                                                                       |
| Product Overview         | docs/PRODUCT_OVERVIEW.md                                                            | product, features, overview, capabilities, self-learning, intelligence, what-it-does                                                                                                                                                                                                                                   |
| Pipeline                 | docs/CONTEXT_ARCHITECTURE.md                                                        | pipeline, context, handoff, stage, workflow, state                                                                                                                                                                                                                                                                     |
| Pipeline Exec            | docs/PIPELINE_EXECUTION.md                                                          | execution, mode, interactive, headless, run, invoke                                                                                                                                                                                                                                                                    |
| Conversation Turns       | docs/CONVERSATION_TURNS.md                                                          | conversation, conversation_turn, turn-host, lease, X-Nightgauge-Turn-Lease, frames, turn.delta, turn.end, redaction, egress, credshape, cancel, process-group, viable-adapter, capability                                                                                                                              |
| Model Authority          | docs/PIPELINE_EXECUTION.md#who-resolves-the-model-issue-340                         | model-authority, dispatch-model, resolveDispatchModel, modelOverride, dual-path-drift, ipc-model, served-model, escalation, sticky-downgrade, minimum_model, adapter-translation, effort, go-scheduler, mode-envelope, MODE_PROFILES, performance-mode, stage-pin, ceiling, clamp, stage_models                        |
| Git                      | docs/GIT_WORKFLOW.md                                                                | git, branch, commit, merge, pull, request, pr                                                                                                                                                                                                                                                                          |
| Worktree Reclamation     | docs/GO_BINARY.md#worktree-reclamation-issue-110                                    | worktree, worktree-sweep, reclaim, reconcile-sweep, leaked, stale-worktree, squash-merge, content-diff, ancestry, post-merge-cleanup, prune                                                                                                                                                                            |
| Active-Worktree Scanning | docs/GO_BINARY.md#active-worktree-scanning--single-scanner-contract-issue-323       | active-worktree, determined, undetermined, unverifiable, compose-orphans, orphaned, cleanup, single-scanner, issue-number-parser, cross-repo-worktree, repo-scan-roots                                                                                                                                                 |
| Pipeline Exhaust         | docs/GO_BINARY.md#pipeline-exhaust-vs-blocking-changes-issue-332                    | exhaust, blocking, tracked, untracked, uncommitted-changes, deadlock, knowledge-scaffold, bookkeeping-deliverable, reclaim, ClassifyStatus, machine-state, default-branch-worktree                                                                                                                                     |
| Stranded Branches        | docs/GO_BINARY.md#stranded-merged-branches-issue-912                                | stranded-branch, stranded_branches, merged-branch, branch-leak, no-worktree, branch-merged-check, report-only, content-diff, squash-merge, ScanStrandedBranches, doctor-arm, provenance-marker                                                                                                                         |
| Worktree Mutation Lock   | docs/GO_BINARY.md#serialised-worktree-mutation-issue-1163                           | worktree-lock, serialise, gitworktree, prune-race, locked-file, half-built, mkdir-window, flock, cross-process, common-dir, chokepoint, mergeLocks                                                                                                                                                                     |
| Scheduler Lease          | docs/GO_BINARY.md#the-scheduler-lease--one-scheduler-per-workspace-issue-1349       | serve-lease, scheduler-lease, one-scheduler, two-schedulers, AcquireServeLease, InspectServeLease, ServeLeaseStaleAfter, wedged, --attach, flock, internal/flock, serve-sidecar, autonomous-run, activeRuntimes, PerRepoMax                                                                                            |
| Serve Registry           | docs/GO_BINARY.md#the-serve-registry-issue-1426                                     | serve-registry, PruneServeRegistry, EachServeRegistryFile, ServeRegistryWorkspaceRoot, dead-record, orphaned-lock, reversible-key, prune-on-start, hometest, real-home, test-pollution, one-enumeration, registry-guard, lockServeRegistry, unlink-under-lock, unreadable-record, ReadErr                              |
| Stash Reclamation        | docs/GO_BINARY.md#stash-reclamation-issue-330                                       | stash, stash-sweep, baseline-stash, leaked-stash, unowned, nightgauge-marker, StashName, reclaim, pop, drop, dirty-tree, unreclaimed_stashes                                                                                                                                                                           |
| Orphaned Processes       | docs/GO_BINARY.md#orphaned-processes-issue-341                                      | orphaned-process, process-leak, leaked-process, ps-scan, pid-sidecar, report-only, staleProcessAge, serve-sidecar, serve-claim, host-attachment, reparent, last_heartbeat_at, workspace_root, etime, orphaned_processes, ProcessAlive                                                                                  |
| Preserved WIP            | docs/GO_BINARY.md#preserved-wip-reclamation-issue-1105                              | wip, wip-ref, preserved-wip, refs/nightgauge/wip, preserve-work-in-progress, salvage, guard-kill, anchor, wip-list, wip-prune, landed, discard, one-writer-zero-readers                                                                                                                                                |
| History Record Identity  | docs/GO_BINARY.md#pipeline-repair-history                                           | history, run-record, duplicate, dedup, repair-history, run_id, identity-guard, authoritative-writer, launch-root, cross-contamination, idempotency-key, started_at, skeleton, telemetry-corruption                                                                                                                     |
| Run Identity Keying      | docs/GO_BINARY.md#run-identity-keying-issue-370--adr-017                            | run-identity, run-id, activeRuntimes, runtime-registry, re-keying, zombie-run, adoption, rehydrate, terminal-latch, compare-and-delete, abandonRun, dispatch-generation, issue-index, lease, last-seen, snapshot-filename                                                                                              |
| Security                 | standards/security.md                                                               | security, validation, secrets, auth, sanitize, input                                                                                                                                                                                                                                                                   |
| Security Alerts          | docs/SECURITY_ALERTS.md                                                             | dependabot, alert, advisory, vulnerability, cve, ghsa, severity, security-update, remediation-pr, alert-coverage, dependabot-alerts, dependabot-coverage                                                                                                                                                               |
| Dogfood Supervisor       | docs/AUTONOMOUS_ORCHESTRATOR.md#dogfood-supervisor--3477                            | self-update, release-channel, drain, admission-hold, dogfood-supervisor, dependabot-merge, judgment, supervisor-log                                                                                                                                                                                                    |
| Testing                  | docs/TESTING.md                                                                     | test, coverage, unit, integration, e2e, vitest                                                                                                                                                                                                                                                                         |
| Standards                | docs/CODE_STANDARDS.md                                                              | naming, style, format, convention, standard, markdown                                                                                                                                                                                                                                                                  |
| Config                   | docs/CONFIGURATION.md                                                               | config, yaml, settings, options, nightgauge, data location, state dir, cache dir, license key, keychain, layout migration                                                                                                                                                                                              |
| Skills                   | skills/README.md                                                                    | skill, command, plugin, slash, invoke                                                                                                                                                                                                                                                                                  |
| VSCode                   | packages/nightgauge/README.md                                                       | vscode, extension, dashboard, sidebar, tree                                                                                                                                                                                                                                                                            |
| SDK                      | packages/nightgauge-sdk/README.md                                                   | sdk, programmatic, orchestration, api                                                                                                                                                                                                                                                                                  |
| Go Binary                | docs/GO_BINARY.md                                                                   | go, binary, cli, compiled, hook, gate, ipc, deterministic                                                                                                                                                                                                                                                              |
| Hook Output Contract     | docs/GO_BINARY.md#pretooluse-output-contract-354                                    | pretooluse, posttooluse, permissionDecision, hookSpecificOutput, hook-validation, schema-drift, silent-guard, stdin-payload, required-flag, format-on-save, sanitize-prompt, notify, deny, defer                                                                                                                       |
| Binary Resolution        | docs/GO_BINARY.md#hook-diagnostics-never-touch-stdout-356                           | binary-resolution, guard.sh, cascade, fallback-chain, vscode-bundle, extensions.json, install-record, recorded-bundle, stale-binary, divergence, side-channel-log, resolve-order                                                                                                                                       |
| Skill Composition        | docs/GO_BINARY.md#skill-composition-issue-78--adr-016                               | skill-render, composer, overlay, overlays, _overlays, model-adaptation, injection-site, cascade, skills-root, include-expansion, whole-file-override, fail-open, path-rewrite                                                                                                                                          |
| Model Adaptation         | docs/MODEL_ADAPTATION.md                                                            | overlay, overlays, model-adaptation, skill-render, behavior-block, propensity, model-watch, effort-ladder, overlay-anchor, base-only, additive-fragment, whole-file-override, overlay-exempt                                                                                                                           |
| AC Completion Gate       | docs/GO_BINARY.md#issue-ac-mark--the-write-half-of-the-ac-gate-1233                 | ac-check, ac-mark, acceptance-criteria, checkbox, ac_completion_check, substantiate, type:docs, phase-0.6, rubber-stamp, deadlock, unchecked, evidence                                                                                                                                                                 |
| Dead Includes            | docs/GO_BINARY.md#preflight-operations                                              | dead-include, skill-includes, include-directive, unresolved-target, malformed-directive, BATCH_MODE, batch-mode, batch-context, plugin-mirror, IncludePattern, fail-open, silent-comment                                                                                                                               |
| Multi-Repo               | docs/MULTI_REPO_WORKSPACE.md                                                        | multi, repo, workspace, monorepo, routing, switch, board-sync, provision, sweep, shared-project, lifecycle-sweep, workspace-repo, repo-add, repo-remove, manifest-writer, comment-preservation, splice, project-number-zero                                                                                            |
| Cross-Repo Epic Rollup   | docs/MULTI_REPO_WORKSPACE.md#cross-repo-epic-rollup-1181                            | epic-rollup, epic-auto-close, EpicRef, ParentIssueRepo, cross-repo-epic, no_subs, wrong_epic, epic_repo_missing, identity-guard, per-repo-issue-number, silent-success, post-merge-hook, epic-sweep                                                                                                                    |
| Write Containment        | docs/MULTI_REPO_WORKSPACE.md#write-containment-issue-129                            | containment, worktree-containment, out-of-worktree, sibling-repo, escaped-write, cross-repo-write, attribution, operator-work, baseline, capture-never-mutate, containment-ambiguous, misfiled-issue                                                                                                                   |
| Adaptive Pipeline        | docs/ADAPTIVE_PIPELINE.md                                                           | adaptive, policy, auto-tune (removed — see doc for what was kept)                                                                                                                                                                                                                                                      |
| Fast-Track               | docs/GATE_RELAXATION.md                                                             | fast-track, change_rules, change-class, classifier, skip-stages, ci-gate, changes-gate, run_heavy, gate-relaxation, relax_on_change_class, drift-revoke, docs-only, config-only, trivial-change, cost                                                                                                                  |
| Adaptive                 | docs/ADAPTIVE_DOCUMENTATION_READING.md                                              | adaptive, complexity, scope, minimal, targeted, extended                                                                                                                                                                                                                                                               |
| Discovery                | docs/CONTEXT_AWARE_DOC_DISCOVERY.md                                                 | discovery, keywords, documentation, map, routing                                                                                                                                                                                                                                                                       |
| Execution                | docs/INTERACTIVE_MODE.md                                                            | interactive, headless, mode, execution, token                                                                                                                                                                                                                                                                          |
| Health                   | docs/HEALTH_MONITORING.md                                                           | health, monitor, analysis, dimension, score, finding, recommendation, stall, detect, reliability                                                                                                                                                                                                                       |
| Action Center            | docs/decisions/015-decision-requests.md, docs/ATTENTION_PRODUCERS.md                | attention, decision-request, action-center, sweep, repo-scoped, standing-condition, auto-resolve, fingerprint, mute-until-changed, verb-registry, producer, default-branch-health, human-gate, review-required, unblock, badge                                                                                         |
| Pipeline Audit           | skills/nightgauge-pipeline-audit/                                                   | audit, snapshot, efficiency, token-usage, cost, stage-performance, quick-check                                                                                                                                                                                                                                         |
| Pipeline Health          | skills/nightgauge-pipeline-health/                                                  | health-analysis, comprehensive, cross-reference, recommendation-tracking, baseline, dimensions                                                                                                                                                                                                                         |
| Epic Assessment          | skills/nightgauge-assess-epic/                                                      | epic, assess, batch, sequential, strategy, sub-issue, parallel, wave                                                                                                                                                                                                                                                   |
| Epic Validation          | skills/nightgauge-epic-validate/                                                    | validate, epic, verify, board, blockedBy, linking, structure, post-creation (DEPRECATED — use Issue Audit)                                                                                                                                                                                                             |
| Issue Audit              | docs/ISSUE_AUDIT.md                                                                 | audit, post-creation, manifest, repair, finding, severity, ready, needs-fixes, board, blockedBy, knowledge                                                                                                                                                                                                             |
| Backlog Groom            | skills/nightgauge-backlog-groom/                                                    | backlog, groom, grooming, reassess, re-assessment, prioritize, validity, worth, rank, verification-completeness, security-constraints, epic-fit, move-to-epic, stale-status, closure, next-epic, workspace-wide                                                                                                        |
| Integration Audit        | skills/nightgauge-integration-audit/                                                | integration, cross-repo, api, endpoint, auth, mismatch, gap, drift, alignment                                                                                                                                                                                                                                          |
| Queue Management         | skills/nightgauge-queue/                                                            | queue, add, remove, clear, label, enqueue, dequeue, pipeline-queue                                                                                                                                                                                                                                                     |
| Outcome Recording        | docs/OUTCOME_RECORDING.md                                                           | outcome, recording, complexity, model, feedback, learning, calibration, actual-model, predicted-model, band, corpus-vocabulary, adapter-translation, routing-hit, routing-miss                                                                                                                                         |
| Post-Merge Survival      | docs/GO_BINARY.md#survival-operations-4151                                          | survival, post-merge, ground-truth, revert, broke, reverted, unobserved, window, reconcile-sweep, merge-commit-sha, capture, detection, survival-records                                                                                                                                                               |
| Learning System          | docs/SELF_IMPROVEMENT_LOOP.md                                                       | learning, tuning, calibration, optimizer, outcome, pipeline-learning                                                                                                                                                                                                                                                   |
| Model Evaluation         | docs/MODEL_EVALUATION.md, docs/decisions/011-model-eval-system.md                   | model-eval, benchmark, cost-vs-quality, model-registry, pricing, matrix-runner, judge, reliability-guard, attempts-to-green, routing-advisor, new-model-decision, sonnet-5, evaluate-models                                                                                                                            |
| Boundaries               | docs/SELF_IMPROVEMENT_BOUNDARIES.md                                                 | boundary, internal, external, dogfood, product-improvement, pipeline-optimization                                                                                                                                                                                                                                      |
| Phase Tracking           | docs/ARCHITECTURE.md                                                                | phase, tracker, marker, registry, progress, phaseRegistry                                                                                                                                                                                                                                                              |
| Deliverable Policy       | docs/CONTEXT_ARCHITECTURE.md#the-deliverable-schema-policy-1182-1176-1177           | deliverable-policy, schema-mismatch, repairable, quarantined, untrustworthy, files_changed, gate_metrics, skipped_phases, quality_checks, closed-rule-table, check-deliverable, schema_version-stamp, warn-and-continue                                                                                                |
| Test Execution Evidence  | docs/STAGE_GATES.md#evidence-of-execution-1261                                      | test-execution, check-test-execution, record-test-execution, excluded-tag, exclude-tags, app-e2e, unexecuted-suite, execution-record, tag-filter, outside-target-paths, testexec, detector, pluggable-detector, flutter-test                                                                                           |
| Stage Gates              | docs/STAGE_GATES.md                                                                 | gate, post-condition, verify, stage-gate, StageGate, framework, skill-said-success                                                                                                                                                                                                                                     |
| Derived Handoff          | docs/CONTEXT_ARCHITECTURE.md#the-derived-handoff-1076                               | handoff_source, handoff_derivation, derived, authored, dev_handoff_missing, dev-handoff-missing, write-dev-context, unverified, narrative_preserved, probe_mode, deterministic-handoff, phase-14, idle-exit                                                                                                            |
| Unverified Deliverable   | docs/CONTEXT_ARCHITECTURE.md                                                        | passed_unverified, unverified-deliverable, unexercised, test-never-ran, self-granted-exemption, out-of-scope, tier-ran, integration_test, e2e-suite, superseded-status, silent-pass, deliverable                                                                                                                       |
| Failure Outcomes         | docs/FAILURE_TAXONOMY.md                                                            | failure, outcome, taxonomy, weighted, retry, classify, error, branch-forked, non-fast-forward, push-rejected, orphaned-push, fork-preflight, ls-remote, reclaim-remote-branch                                                                                                                                          |
| Unobserved Mechanism     | skills/_shared/UNOBSERVED_MECHANISM.md, docs/GO_BINARY.md#preflight-operations      | unobserved-mechanism, mitigation, retry, fallback, widened-timeout, added-tolerance, redelivery-retry, misreporting-probe, unvalidated-diagnostic, known-good, known-bad, NIGHTGAUGE-MITIGATION, mitigation-rule, marker_untracked, rule_missing                                                                       |
| Defect Classes           | docs/FAILURE_TAXONOMY.md#defect-classes-cross-cutting-engineering-patterns          | defect-class, vacuous-assertion, cannot-go-red, decoration, revert-proof, mutation, regression-test, green-suite, pass-count, premise-check, silent-no-op, dual-path-drift, host-capability, nil-resolver, path-parity, unpinned-wiring, construction-site, read-through-cache, write-interception, cache-invalidation |
| Check Triage             | skills/nightgauge-check-triage/, docs/GO_BINARY.md#ad-hoc-failure-triage-issue-1262 | check-triage, red-check, failing-check, unowned-check, reproduce, observe, falsified, hypothesis, triage-record, ever-passed, never-green, nightly-sweep, spike-and-stop, unvalidated-probe, ci-history                                                                                                                |
| Auto-Triage              | docs/AUTO_TRIAGE.md                                                                 | recovery, registry, self-heal, auto-triage, failure-recovery, RecoveryAction, RecoveryAttempts                                                                                                                                                                                                                         |
| Stage-Exit Diagnostic    | docs/STAGE_EXIT_DIAGNOSTIC.md                                                       | exit-record, diagnostic, forensic, retro, post-mortem, stall, signal, last-bash, stderr-tail, rate-limit                                                                                                                                                                                                               |
| Tool-Call Shapes         | docs/TROUBLESHOOTING.md#tool-call-shape-blindness                                   | tool-call, tool_use, toolUses, toolName, content_block_start, assistant-message, delivery-shape, shape-blind, collectToolCalls, observeToolCall, dedupe, promptDetected, AskUserQuestion, silent-no-op, dead-branch                                                                                                    |
| Lifecycle Trace          | docs/GO_BINARY.md#trace-operations-issue-179--adr-013                               | trace, decision-trace, lifecycle, replay, rationale, alternatives, ghost-path, trace-show, trace-export, run-trace, decision-graph, seq, producer, idempotency                                                                                                                                                         |
| Cascade Breaker          | docs/CASCADE_CIRCUIT_BREAKER.md                                                     | cascade, cascading-failures, circuit-breaker, sliding-window, safety, pause, manual-triage, discord, notifier                                                                                                                                                                                                          |
| CI Integration           | docs/CI_INTEGRATION.md                                                              | ci, continuous, integration, automation, github, actions                                                                                                                                                                                                                                                               |
| Automations              | docs/AUTOMATIONS.md                                                                 | automation, workflow, trigger, scheduled, webhook, routine                                                                                                                                                                                                                                                             |
| RALPH Loop               | docs/RALPH_LOOP.md                                                                  | ralph, loop, self-healing, build, test, correction, retry                                                                                                                                                                                                                                                              |
| Feedback Loops           | docs/FEEDBACK_LOOPS.md                                                              | feedback, signal, backtrack, escalation, feedback-driven, revision, oscillation                                                                                                                                                                                                                                        |
| MCP Integration          | docs/MCP_INTEGRATION.md                                                             | mcp, model context protocol, server, allowed-tools, recipe, filesystem, playwright, browser                                                                                                                                                                                                                            |
| Knowledge Base           | docs/KNOWLEDGE_BASE.md                                                              | knowledge, prd, decision, adr, wiki, reference, scaffold                                                                                                                                                                                                                                                               |
| Knowledge Provenance     | docs/KNOWLEDGE_BASE.md#recording-provenance-knowledge-stamp                         | stamp, provenance, generated, verified, sources, stale-after, actor, trust-tier, okf, open-knowledge-format, frontmatter-contract, machine-confirmed, human-reviewed, unverified, conformance, knowledge-migrate                                                                                                       |
| Knowledge Export         | docs/KNOWLEDGE_BASE.md#exporting-a-portable-bundle                                  | export, okf, bundle, portable, wiki-link, resolve, bundle-absolute, visualizer, containment, index.md, log.md, reserved-names                                                                                                                                                                                          |
| Knowledge Lifecycle      | docs/KNOWLEDGE_BASE.md#lifecycle-and-trust-tier                                     | lifecycle, lifecycle_multiplier, trust_distribution, expired_entries, deprecated_entries, untouched_entries, recall-weights, stale, deprecated, draft, recall-ranking                                                                                                                                                  |
| Deprecations             | docs/DEPRECATIONS.md                                                                | deprecation, deprecated, legacy, migration, removal, timeline                                                                                                                                                                                                                                                          |
| Publication Boundary     | docs/DOCUMENTATION_IA.md, .github/publication-boundary.yaml                         | publication, boundary, public, private, docs-ia, allowlist, fail-closed, strategy, nightgauge-internal, classification, manifest, go-public, visibility                                                                                                                                                                |
| History Rewrites         | docs/PUBLIC_CORE_BOUNDARY.md#a-history-rewrite-does-not-redact                      | history-rewrite, force-push, redact, redaction, unreachable-object, orphaned-commit, served-by-sha, rotate, disclosed, leaked-secret, purge, garbage-collect, github-support, effect-not-execution, verify-effect, fork-network, sensitive-data                                                                        |
| Skill Assessment         | docs/SKILL_SELF_ASSESSMENT.md                                                       | self-assessment, epilogue, friction, drift, improvement, amendment, skill-drift                                                                                                                                                                                                                                        |
| Progressive Disclosure   | docs/SKILL_PROGRESSIVE_DISCLOSURE.md, docs/decisions/010-progressive-disclosure.md  | progressive-disclosure, \_includes, supporting-files, read-directive, skill-size, skeleton, on-demand, option-a                                                                                                                                                                                                        |
| GitHub GraphQL           | docs/GITHUB_GRAPHQL_SCHEMA.md                                                       | graphql, mutation, query, input, schema, project, board, issue, pr, api, github                                                                                                                                                                                                                                        |
| GitHub API Deps          | docs/GITHUB_API_DEPENDENCIES.md                                                     | api, dependency, deprecation, risk, breaking, availability                                                                                                                                                                                                                                                             |
| Dogfood Readiness        | skills/nightgauge-dogfood-readiness/                                                | dogfood, readiness, self-hosting, gate, go-no-go, survival-verdict, instrumentation, provisioning, autonomous-readiness, take-over, pipeline-builds-product                                                                                                                                                            |
| Continuous Impr.         | skills/nightgauge-continuous-improvement/                                           | continuous-improvement, review, dogfood, customer, loop, effectiveness, proposal, self-improvement                                                                                                                                                                                                                     |
| Autonomous               | docs/AUTONOMOUS_ORCHESTRATOR.md                                                     | autonomous, cross-repo, scheduler, orchestrator, safety, graph, dependency, wave, cascade                                                                                                                                                                                                                              |
| Repo-Scoped Halt         | docs/AUTONOMOUS_ORCHESTRATOR.md#repo-scoped-halt-on-a-terminal-failure--1148        | repo-halt, repo-scoped-halt, pausedRepos, PauseRepo, ResumeRepo, resumeRepo, haltQueueOnSlotFailure, blast-radius, blocked-terminal, out-of-scope-finding, environmental-skip, machine-halt, per-repo-resume                                                                                                           |
| Bounded Shutdown         | docs/AUTONOMOUS_ORCHESTRATOR.md#bounded-shutdown-for-detached-board-work--489       | bounded-shutdown, shutdown-drain, BackgroundDrainGrace, backgroundCancelJoinCeiling, boardRecoveryInFlight, boardRecoveryTimeout, board-recovery, goTracked, goTrackedBoardOp, waitBackground, cancelBackground, grace-then-cancel, bounded-join, abandoned-op, serve-teardown, sigterm                                |
| Focus Mode               | docs/FOCUS_MODE.md                                                                  | focus, lens, quality, security, performance, reliability, documentation, ux, features, steering, bias, prioritize                                                                                                                                                                                                      |
| PR Merge Stage           | docs/PR_MERGE_STAGE.md                                                              | pr-merge, deterministic, llm, two-path, execution_path, fallback, gate, gh-pr-merge                                                                                                                                                                                                                                    |
| PR Create Stage          | docs/PR_CREATE_STAGE.md                                                             | pr-create, deterministic, llm, two-path, execution_path, fallback, gate, gh-pr-create                                                                                                                                                                                                                                  |
| Forge ADR                | docs/decisions/008-skill-forge-cli.md                                               | adr, forge, gh, glab, gitlab, skill-migration, deprecation, allowlist, parity                                                                                                                                                                                                                                          |
| Forge Abstraction        | docs/FORGE_ABSTRACTION.md                                                           | forge, abstraction, adapter, interface, lifecycle, router, dispatch, sentinel, gitlab, github, forge-client                                                                                                                                                                                                            |
| Self-Hosted GitLab Setup | docs/SELF_HOSTED_GITLAB_SETUP.md                                                    | gitlab, self-hosted, ce, ee, operator, setup, runbook, oauth, pat, deploy-token, webhook, ca-cert, tls, omnibus                                                                                                                                                                                                        |
| Self-Hosted GitLab       | docs/FORGE_ABSTRACTION.md#7-ce-vs-ee-feature-matrix-gitlab                          | gitlab, self-hosted, ce, ee, premium, ultimate, edition, tier, license, scoped-label, iteration, push-rules                                                                                                                                                                                                            |
| Workspace Schema         | docs/decisions/009-workspace-schema-migration.md                                    | adr, schema, schema_version, migration, v1, v2, in-memory, idempotent, workspace, config-migrate                                                                                                                                                                                                                       |
| Mattermost Integration   | docs/MATTERMOST_INTEGRATION.md                                                      | mattermost, integration, bot, webhook, incoming, outgoing, slash, operator, setup, runbook, tunnel                                                                                                                                                                                                                     |
| Slack Integration        | docs/SLACK_INTEGRATION.md                                                           | slack, integration, bot-token, chat-write, chat.postMessage, chat.update, channel-id, mrkdwn, xoxb, operator, setup, runbook, notifier                                                                                                                                                                                 |
| Skill Evaluation         | docs/SKILL_EVALUATION.md                                                            | eval, evaluation, harness, cross-model, scenario, assertion, regression, haiku, sonnet, opus, matrix, mock, live                                                                                                                                                                                                       |
| Skill Portability        | docs/SKILL_PORTABILITY.md                                                           | portability, portable, cross-adapter, codex, gemini, binary-discovery, NIGHTGAUGE_BIN, vscode-extension-path, preflight, skill-portability, model-tier-advisory, phase-marker, guard.sh, provider-neutral                                                                                                              |
| Workflow Orchestration   | docs/WORKFLOW_ORCHESTRATION.md                                                      | workflow, orchestration, judge, fan-out, sdk-fanout, dynamic-workflows, native-workflow, subagent-tree, WorkflowEvent, selectExecutor, WorkflowExecutor, orchestration-capability, workflow-journal, quota-gate, gate-metrics                                                                                          |
| PR Review Passes         | docs/PR_REVIEW_PASSES.md                                                            | pr-review, review-pass, severity, nitpick-cap, external-pr, fork, advisory-review, pipeline-authors                                                                                                                                                                                                                    |
| Fan-Out Security         | docs/security/WORKFLOW_FANOUT_SECURITY.md                                           | security-review, fan-out, ceiling, absolute-ceiling, outputRef, replay, prompt-injection, secret-exfil, budget-dos, spawn                                                                                                                                                                                              |
| Doctor                   | docs/DOCTOR.md                                                                      | doctor, NGD, finding codes, doctor --fix, remedies, exit codes, doctor panel, preflight, adapter-health, codex login, version, model-validity, binary, auth, doctor --adapters                                                                                                                                         |
| Adapter Usage & Quota    | docs/decisions/018-adapter-usage-quota-model.md                                     | usage-meter, usage-provider, quota, UsageSnapshot, UsageWindow, subscription-window, pay-per-token, rate_limit_event, utilization, rolling, weekly, percent, measured, estimated, observedAt, monthly_budget_usd, status-bar-meter                                                                                     |
| API Call Ledger          | docs/GO_BINARY.md#api-usage--the-github-request-ledger-issue-843-always-on-in-1347  | api-usage, ledger, always-on, api_ledger, rolling-file, rotation, github_api_budget, points-per-hour, top-caller, graphql-points, rate-limit, budget, board-read, cost-by-caller, NIGHTGAUGE_GITHUB_API_LOG, etag, conditional-request, x-ratelimit-resource                                                           |
| Sweep Board Binding      | docs/GO_BINARY.md#the-sweeps-board-binding-issue-844                                | sweep-board, project-0, BuildRouterAt, cachedSweepForgeClient, ResolveRepoProject, per-board-router, unmapped-repo, zero-cost-skip, daemon-cwd, stranded-ready-items                                                                                                                                                   |
| Board Snapshot Cache     | docs/GO_BINARY.md#the-board-snapshot-cache-issue-845                                | boardcache, board-cache, snapshot, ttl, invalidation, read-through, ListOpenItems, projectv2-points, shared-board, stale, Peek, FetchedAt, boardServicesFor, boardStateFor, unpinned-wiring, write-interception, unbound-board                                                                                         |
| Board Change Probe       | docs/GO_BINARY.md#the-board-change-probe-issue-847                                  | change-probe, board-probe, ProjectUpdatedAt, updatedAt, ChangeProbe, MaxRenewedAge, VerifiedAt, renewal, conditional-read, cheap-detector, totalCount-stale, fail-open, optional-interface                                                                                                                             |
| Claude Usage Feed        | docs/GO_BINARY.md#claude-statusline--the-claude-max-usage-feed-issue-730            | claude-statusline, statusLine, statusline-feed, five_hour, seven_day, max-plan, at-rest, delegate, account-scoped, usage-feed                                                                                                                                                                                          |
