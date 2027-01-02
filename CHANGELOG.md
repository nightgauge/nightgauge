# Changelog

All notable changes to Nightgauge — the Go binary, the VS Code extension, the
SDK and the skills, which ship together under one version — are recorded here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to
[Semantic Versioning](https://semver.org/spec/v2.0.0.html). The version is the
git tag (`vX.Y.Z`); see
[docs/GIT_WORKFLOW.md § Changelog](docs/GIT_WORKFLOW.md#changelog) for how an
entry is written and how a section is cut. `scripts/check-changelog.sh`
enforces that every released tag has a section here and in the extension's
changelog, and the release workflow refuses a tag that does not.

## [Unreleased]

### Added

- **A run records what its reviewers cost.** Every reviewer that `nightgauge review run` and
  `nightgauge review quality` start adds a row to the run's history record, under `reviews`,
  with its model, tokens and cost. The run summary and `nightgauge cost realized`
  (`review_usd`) show the total on a line of its own. It is not part of the run's own cost,
  so forecasts do not move. A reviewer with no known cost is counted as unknown (#4563).
- **Knowledge recall filters by time, namespace and classification.**
  `nightgauge knowledge recall` accepts `--as-of <RFC 3339>` for what was recorded and valid
  at an earlier time, `--namespace <path>` for entries whose `ng.scope` is that path or below
  it, and `--classification-max <class>`. An entry that is left out no longer affects the
  scores or counts of the others. `--as-of` fails in a shallow clone (#4507).
- **Knowledge recall can fit a token budget.**
  `nightgauge knowledge recall <query> --budget-tokens N` prints a scope card and then
  one short card per entry, best first, and never more than N estimated tokens. The
  scope card says how many matching entries were left out. A card has no body text;
  `nightgauge knowledge get <id>` prints one entry's body, and its sources with
  `--sources`. Without the flag, recall prints what it did before (#4506).
- **Agents can record what they saw without choosing their own provenance.**
  `nightgauge knowledge observe --title <text>` reads a body from standard input and
  writes one append-only entry to `.nightgauge/knowledge/observations/`. The binary
  builds the entry's actor, and no flag sets it. An existing entry is never changed,
  and `knowledge recall` finds observations under the location `local`. The SDK's
  `KnowledgeTypeSchema` accepts the new type `observation` (#4503).
- **Knowledge entries are part of the workspace knowledge graph.** The graph package
  gives each entry a `knowledge` node, joined by `derived-from` edges to the
  files and entries in its `sources` and by `supersedes` edges to the entries it
  replaces. A source or replaced entry that does not exist is reported as a dangling
  edge. No command builds this graph yet (#4502).
- **Knowledge entries can carry checked memory metadata.** An optional `ng:` block
  in an entry's frontmatter holds its memory type, scope, classification, validity
  window, superseded entries, capability and lifecycle.
  `nightgauge knowledge validate --conformance` checks it and names the file and
  the key for a value outside the contract, a lifecycle that disagrees with
  `status`, or a capability `capabilities.yaml` does not define. The same
  check runs in `knowledge validate <issue>`, `knowledge export --okf` and before
  a pipeline merge. `--fix` does not repair these violations. Entries without the
  block are checked as before, except that a hand-written top-level
  `recorded_from` or `recorded_to` is now a violation (#4500).
- **The SDK reads the `ng:` memory metadata of a knowledge entry.**
  `KnowledgeEntrySchema` declares the block, and the new `effectiveNG(entry)`
  returns it with every default applied. A value outside the contract now fails
  the schema, so `KnowledgeService` reads such an entry as having no
  metadata (#1996).
- **Nightgauge can ask which funding source to use when one runs out.** Set
  `on_plan_exhausted: ask` (with `prefer: subscription`) or `on_exhausted: ask`
  in a stored provider key's scope. When the subscription plan reaches its
  limit, or the key is spent, the scope's stages are held and one Action Center
  card asks. For a plan limit it offers the stored key or waiting for the reset;
  for a spent key, the subscription or a halt. `nightgauge run`, `run --auto`,
  `queue run` and headless triggers raise the card too, and
  `nightgauge attention resolve` answers it from a terminal. A held issue is not
  recorded as failed. The choice survives a daemon restart, a plan choice ends at
  the bucket's reset, and stages that follow it record
  `provider_key_reason: operator_choice` (#4245).
- **Only the machine that holds a stored provider key can choose to spend it.**
  A dashboard answer to a funding card that picks "Use the stored key" is
  refused: the card stays open and says to run `nightgauge attention resolve` on
  that machine. The dashboard can still answer wait, use the subscription or
  halt, and the extension and the command line can give every answer (#4388).
- **A stored provider key keeps autonomous mode working through a plan limit.**
  After an account-wide plan rejection, autonomous mode still pauses new dispatch
  until the plan resets, but no longer in repositories whose Claude stages would
  all run on the stored key: with `on_plan_exhausted: use_key`, or after you
  answer the card with "Use the stored key". The key is checked again before each
  dispatch, so a spent or expired key ends it. Pauses with any other cause are
  unchanged. `nightgauge autonomous status` now shows the pause and names the
  repositories that keep running (#4387).
- The model registry can declare a second rate card for long prompts, and
  Claude Haiku 5.5 declares one: a request over 100,000 prompt tokens is priced
  at $0.50 input and $2.50 output per million tokens. The SDK gains
  `computeRequestsCostUsd`, which prices each request on the card its prompt
  selects, and `isAggregateCostFloor`, which says when a cost computed from
  totals may be low. Stage costs do not use the second card yet (#4403).
- The Go binary names itself on every request its platform client sends:
  `X-Nightgauge-Client-Version` carries the version `nightgauge --version`
  prints and `X-Nightgauge-Client-Kind` is `cli` (#4318).
- The VS Code extension names itself on every platform request it sends
  directly: `X-Nightgauge-Client-Version` carries the extension's version and
  `X-Nightgauge-Client-Kind` is `vscode`. Calls that go through the Go binary,
  normally including the online check, carry the binary's own (#4329, #4330).
- `nightgauge integration probe-platform` and the SDK's `emitEvalRun` name
  themselves on their platform requests too. The probe sends the binary's
  version and `cli`; `emitEvalRun` sends the SDK's package version and `sdk`
  (#4324).
- The SDK's `AuditEventClient` takes an `extraHeaders` option: headers to send
  with each batch. They cannot replace `Authorization` or `Content-Type`
  (#4330).

### Changed

- **A Claude stage starts the repository's MCP servers and no others.** They come from the
  repository's `.mcp.json` and `.claude/settings.json`. Servers in your own Claude Code
  settings, plugins and claude.ai account no longer start in a stage, and the built-in tools
  that act on your account or on other sessions are off. If a stage needs one of your
  servers, declare it in the repository's `.mcp.json`. An entry with a `url` needs a `type`:
  without one it does not start, and a warning says so (#4562).
- **A Claude reviewer has only the tools it is given:** `Read`, `Glob`, `Grep` and `Write`.
  It no longer has a shell or any MCP server (#4562).
- **A plain knowledge recall returns fewer entries.** It no longer returns entries whose
  `ng.lifecycle` is `superseded`, `invalidated` or `tombstoned`; entries that another entry
  names in `ng.supersedes`; entries whose `valid_from` is in the future or whose `valid_to`
  has passed; and `restricted` entries, which include those with an unknown classification
  or frontmatter that does not parse. `--classification-max restricted` returns that last
  group, and `--as-of` can return the others, except tombstoned ones. Knowledge search and
  Related Decisions in VS Code follow the same rules (#4507).
- The VS Code host smoke tier now runs VS Code 1.151.1, up from 1.151.0, the
  latest stable release the weekly pin-drift check reported.
- The Linux amd64 release CLI compiles Nightgauge's own packages without inlining,
  which makes it about 2.4 MB smaller stripped. It had been less than 20 KB under
  its 30 MiB limit, so an ordinary Go change could fail CI on size alone (#4369).
- `nightgauge followup materialize` appends all of a run's findings for one
  issue in a single read and body edit instead of one of each per finding. If
  that edit fails, all of them stay in the capture and the error names them. Findings
  that would push the issue past GitHub's 65,536-character body limit are filed
  as a new issue instead of failing the edit on every retry (#4314).
- `nightgauge followup materialize` reads an issue's comments once when it
  comments there for several near-duplicates of the findings it appends (#4468)
  or files as a new issue (#4475), instead of once for each.
- `nightgauge knowledge recall --scopes` is now `--locations`, with the same values
  and the same default. The old name has no alias, so a script that passes
  `--scopes` fails with an unknown flag error and must change (#4505).
- The `knowledge.search` IPC method takes `locations` instead of `scope` to choose
  where it searches. The old name has no alias and is ignored (#1996).

### Fixed

- **A run started with `nightgauge run` passes the configured effort to Claude.** Each Claude
  stage now gets the `--effort` that VS Code would give it, from `model_routing.stage_efforts`,
  `model_routing.default_effort`, the performance mode or the built-in defaults. Before, every
  stage ran at the effort in the user's own Claude Code settings, and the run record left it
  empty (#4569).
- **A run started with `nightgauge run` keeps what its stages did.** Its session log now holds
  each stage's own output, as a run from VS Code does: tool calls, answers and cost, redacted
  and tagged with the stage. `pipeline.logs.retain: false` keeps it out, and
  `pipeline.logs.max_entry_chars` bounds one entry (#4570).
- **Reviewers load the plugin of the running build.** `nightgauge review quality` and
  `nightgauge review run` started Claude reviewers with the plugin the user had installed. When
  it was newer than the `nightgauge` it calls, it blocked the one file a reviewer writes, and
  the review ended as `skipped` after its full cost (#4571).
- **A safety check that fails or times out now blocks the command.** The Claude Code
  plugin's checks before a Bash, Edit or Write call had limits of 5 and 10 seconds. On an
  overloaded machine they ran past them, and Claude Code then ran the command unchecked. A
  check that cannot finish in 60 seconds now blocks the call and says why, and Claude can
  try it again. Prompt screening for subagents does the same. Needs Claude Code 2.1.295 or
  later; older versions still run the call after a timeout (#4567).
- **The checks before a Bash call cost about a sixth of the CPU.** Four hooks, each of which
  also looked up a GitHub token that no check uses, are now one hook that runs one process
  (#4567).
- **A plugin newer than the binary says so.** An older `nightgauge` binary does not know the
  new check, so in a repository with `.nightgauge/config.yaml` the plugin denies the call and
  asks you to update the binary, and every session starts with a warning (#4567).
- **`ws` is updated to 8.23.4**, clearing four high-severity denial-of-service advisories in
  a dependency of the Google adapter (#4567).
- **An archived board item no longer counts as on the board.**
  `nightgauge autonomous eligibility` and `nightgauge queue add` report an issue whose only
  board item is archived as `not-on-board`, and say to restore the item. `nightgauge doctor`
  no longer names a board that holds only an archived item for the issue, and
  `nightgauge followup materialize` never folds a record into an issue whose board item is
  archived (#4532).
- **A reviewer on OpenCode 2.7.0 can save its findings.** 2.7.0 offers a model its `write`
  tool only when the `edit` permission is allowed, and a reviewer is granted Write without
  Edit, so every reviewer ended with no findings file. A Write grant now opens `edit` too,
  with the same denied paths (#4552).
- **A stage on OpenCode 2.7.0 can no longer edit its own skill files.** 2.7.0 checks a file
  outside the worktree by its absolute path, and the rules that keep the skill files, the
  include cache, a binary built into the worktree and the worktree's `opencode.json`
  read-only named only the relative one. They now name both (#4552).
- **Running this repository's gate inside a pipeline stage no longer fails the stage.** The
  gate now drops the stage's own identity, home and OpenCode variables, as it already did for
  three others. With them set, 31 Go tests and 2 extension tests failed on clean `main`, and
  the OpenCode plugin's tests rewrote the running stage's load marker. The plugin now writes
  that marker once per run (#4552).
- **The adapter canary can install grok and copilot again.** The grok installer pin moves to
  the reviewed `https://x.ai/cli/install.sh` (sha256 `ccec6470…d304`). The npm CLI installer
  now accepts a full stop after the version when a space or the line end follows it, as in
  `GitHub Copilot CLI 1.0.129.`, and still refuses a longer version (#4544).
- **A pipeline reset no longer commits a secret.** Before its hard reset, the reset commits
  unlanded work, including tracked knowledge files. It now scans the staged changes with
  gitleaks first. On a finding, or when the scan cannot run, it makes no commit and refuses
  the reset, and the work stays in the tree. Without gitleaks installed, it commits and logs
  that the changes were not scanned (#4434).
- **A branch can no longer clear a secret stop by editing a config that `.gitleaks.toml`
  extends.** The `pr-create` retry refused a clean rescan only when `.gitleaks.toml` or
  `.gitleaksignore` had changed. It now also checks the files reached through a relative `path`
  under `[extend]`, two levels deep as gitleaks loads them, and keeps the stop when one was
  changed, is missing or cannot be parsed (#4407).
- **A branch can no longer clear a secret stop by adding a `.gitleaks.json`.** gitleaks uses
  that file instead of `.gitleaks.toml` when both exist, but the `pr-create` retry did not
  check it, so an allowlist there could hide the branch's own token. The retry now keeps the
  stop when any `.gitleaks.<ext>` config gitleaks looks up has changed, and also checks the files
  `.gitleaks.json` extends (#4547).
- **A branch can no longer clear a secret stop by turning a directory into a symbolic link.**
  For a config that extends `conf/../a.toml`, gitleaks follows a linked `conf` and opens the
  file beside the link's target, but the `pr-create` retry compared `a.toml`. The retry now
  resolves the path as gitleaks does, and keeps the stop when a symbolic link on the way
  changed or a directory there is not one at the merge base or at HEAD. The knowledge commit
  is held back too when a link makes an extended path open another file (#4548).
- **A pull request no longer lists two kinds of met criterion as unmet.** The criterion
  check asked the diff to add a span the change replaces when a place phrase stood before
  it ("instead of in the unsharded `--rest` pass"), and it searched for `i/N` literally.
  The replaced span is no longer required, and `shard i/N` now matches `shard 1/5` (#4539).
- **On macOS, stopping a stage no longer leaves a process it was just starting alive.**
  A child being forked when the stage's process group was killed missed the signal and kept
  running, and the stage then waited for it, up to its timeout and beyond. The kill now
  repeats until the group has no live process. The later grace, timeout and cancel kills
  also reach the group when its leader has already exited (#4529).
- **Reviewers on OpenCode use the endpoint and permissions of their stage.**
  `nightgauge review quality` and `nightgauge review run` started OpenCode without the
  per-run config. The first sent the diff to OpenCode's own hosted model and had a shell;
  the second could not start on a declared endpoint, so a run on local models never passed
  feature-validate. Each reviewer now gets its own per-run root and an explicit model, and
  `review quality` runs at most the endpoint's `max_concurrency` reviewers at once. On
  OpenCode, `review.model` now also sets the model of the `review quality` reviewers and
  must be `<provider>/<model>`. A reviewer that cannot get a root or a model is not
  started, and the result says why (#4537).
- **The local gate no longer times out in `internal/orchestrator/stages` on a busy
  machine.** `scripts/ci-local.sh` ran that package's tests in one process, which could
  reach the 20-minute `go test` limit. It now runs them as five processes in both the
  plain and the race pass (#4528).
- **Automatic refinement no longer adds a dependency by accident.** An example in the refined
  text, such as `Blocked by #12` in the reproduction steps, was read as a real dependency and
  the issue was deferred. A dependency that refinement adds now counts only under
  "Related Issues". Anywhere else its line is marked `⏸️` and the log names the issue, the
  reference and the line. Dependencies of the original text are kept. An issue whose text
  cannot be read first is not refined (#4525).
- **The deferral card names what blocks the issue.** It lists each blocking issue and, for a
  dependency read from the issue's text, the line it was read from. When an unresolved
  finding blocks the issue, the card names the finding instead (#4525).
- **`nightgauge autonomous eligibility` reports issues held by a dependency.** It called an
  issue eligible while the scheduler was holding it for an open dependency. The issue is now
  not eligible, and the reason names the blocking issue and where the dependency comes from:
  a blocked-by link, the issue's own text, or its epic. The command fails when it cannot
  read an issue's dependencies. Its help says which scheduler checks it does not
  make. A closed issue, or one whose board item is archived, is reported as `not-on-board`.
  A skip reason's remedy now follows `fix:` instead of `run:`, also in `queue add`.
  `nightgauge graph build --json` lists issues whose text it could not read as
  `unreadBodies` (#4501).
- **A resumed run no longer brings back a deleted `CHANGELOG.md`.** When one side deleted the
  file and the other edited it, the base refresh reported the conflict as resolved and
  restored the file. The run now stops with `merge_conflict` and names the side that deleted
  it (#4374).
- **Closing an epic no longer brings back a deleted `CHANGELOG.md`.** When one side deleted
  the file and the other edited it, merging `main` into the epic branch restored the file and
  pushed it. The merge now stops as a conflict and pushes nothing, and the epic stays open
  with a comment naming the file. Conflict recovery for a pull request no longer restores
  the file either, and sends the conflict back to feature-dev (#4527).
- **The "closed without its validation marker" card waits for the post-merge hook.** It was
  raised while the hook was still waiting for `main`, and asked for a second hook run. It
  now appears only after the scheduler has seen the hold for 25 minutes. The dependent
  issue stays held meanwhile (#4517).
- **`knowledge recall --locations` rejects a location it does not know.** A typo used to
  print "No results" and exit 0. The error now names the value and the valid ones (#4503).
- **`knowledge validate <issue>` no longer crashes when the issue has no plan file.** It
  reports the missing plan and exits non-zero, also with `--json` (#4503).
- **`knowledge stamp --source` rejects a URL with a user name or password.** It used to
  store the credential in the entry (#4503).
- **The SDK no longer makes a second knowledge directory for a retitled issue.**
  `KnowledgeService.scaffoldForIssue()` now finds an issue's directory by number under
  `features/` or `epics/`, as the CLI does (#1996).
- `KnowledgeService.update()` fails when a file's frontmatter is invalid. It used to
  replace the whole block, which lost every field in it (#1996).
- **pr-create no longer reports finished work unmet for wordings the diff cannot decide.**
  "`F` has no `X`" is not judged by whether the diff adds `X`. "Still reads `X`", and
  "`X` is unchanged" for a span with no Go definition, are not unmet because a changed line
  mentions `X`. "The `K` row no longer lists `X`" is not unmet because another row
  holds it. The feature-validate verdict stands instead, unless the diff proves the
  criterion unmet: the named file `F` still holds `X`, or the unchanged `X` is gone. A quotation split
  at a semicolon is read as quoted, and a path inside a quoted "only … changes" no longer
  counts as allowed to change (#4439).
- **A criterion the pull request met is ticked when it ends in a code span with
  a trailing space or dots.** After a merge, a criterion ending in text such as
  `` `pr-merge failed: `. `` or `` `go test ./...` `` stayed unticked and was
  listed as remaining, although the pull request reported it met (#4487).
- **The doctor panel shows an error a fix reported even when its check passes.** A card said
  only "Fixed" or "Still present" when the fix had partly failed, and the error appeared only
  in terminal `doctor` output. The card text now ends with that error (#4479).
- **Partial-delivery and pr-merge stops are no longer recorded as `subagent_crash`.**
  That kind counts against the issue's attempt limit and halts its repository, though
  nothing had crashed. A `[partial-delivery]` stop is now `not_pipeline_actionable`;
  `auto-fix-exhausted` with `ci-wait-timeout` or `dirty-merge-state` is
  `pr_merge_unmerged`; a pr-merge refused because the issue is closed is `issue_closed`;
  and `[pre-merge-conflict]` is `merge_conflict`. Check and file names quoted in the text
  do not change the kind (#4471).
- **A PR that could not be brought up to date with its base is no longer recorded as
  `subagent_crash`.** A pr-merge stop with `dirty-merge-state: BEHIND`,
  `base-kept-moving` or `branch-update-failed` is now `pr_merge_unmerged`:
  autonomous mode does not count it against the issue's attempts, and the issue waits in
  In review with a card instead of being retried. The forge's error text after
  `branch-update-failed` does not change the kind (#4473).
- **`nightgauge survival sweep` says which record failed and why.** It printed only an
  `errors` count. The output now has an `errorDetails` list with the step, repository, PR,
  merge commit and error text of each failed record, and the autonomous sweep logs the same
  entries. (#4323)
- **The `post-merge` hook and the `survival.sweep` doctor remedy report records they could
  not sweep.** Both looked clean even when every record failed. The hook now prints one
  warning per failed record to stderr, with its exit code and `--json` output unchanged, and
  the remedy returns an error that names each failed record (#4470).
- **The pr-merge skill refreshes the knowledge index after a merge.** It called a
  command that does not exist, and only when the merge had changed knowledge
  files, so it never worked. It now runs `nightgauge knowledge index` whatever
  the merge changed, writes `index.md` and `log.md` in the primary checkout and
  commits nothing. `knowledge.auto_index: false` now turns it off. A merge that
  the deterministic runner completes skips the skill, so it does not refresh the
  index (#4396).
- `nightgauge-sdk --version` prints the version in the SDK's `package.json`, which
  releases do not stamp, instead of a fixed `0.2.0` (#4447).
- Setting only `NIGHTGAUGE_PR_CI_CHECK_TIMEOUT` or only `NIGHTGAUGE_PR_AUTO_FIX_CI` no
  longer makes the extension ignore `pr.auto_fix_max_attempts` from the config file
  (#4325).
- **A "no longer uses `git add -A`" criterion is no longer judged by whether the diff
  adds the text.** `pr-create` reported a complete removal as unmet, and reported the
  criterion met when another file added the text. It is now unmet, with the file and
  line, while a file the criterion names still holds the text. Otherwise the
  feature-validate verdict stands. This holds for more wordings ("uses or calls",
  "is no longer using", "uses a blanket"), for a criterion that also asks for
  something else, and for one that names a heading or a glob beside the file. A clause
  with a code span after the words "no longer" is not passed to the rules that look for
  that text in the change: when no earlier rule decides the clause, the
  feature-validate verdict stands (#4431).
- **Five criterion wordings no longer get a wrong verdict from `pr-create`.** "A
  call-site-only change" is not read as "only these files change", and a
  criterion that only quotes such a phrase (the docs say "only `a.go` changes") keeps the
  feature-validate verdict. A criterion that
  "stays", "remains" or is "still" met or unmet, and one that excludes a section
  ("outside", "except in" or "except under" before a heading), keep the feature-validate
  verdict. A directory said to be unchanged is unmet when the change touches a file under
  it, and a directory named only as a place no longer makes a criterion met. The check of
  remaining criteria against already merged work also leaves a kept verdict or an excluded
  section undecided, so that issue stays open (#4440).
- **A stage with its own adapter gets the stored provider key it was promised.** With
  `ui.core.adapter: codex` and a `claude` entry in `pipeline.stage_adapters`, a plan
  limit left the repository dispatching on the stored key, but the extension asked for
  the key as `codex`, got none and ran the Claude stage on the exhausted plan. It now
  asks with the adapter the stage runs on (#4427).
- **The `on_plan_exhausted: ask` card appears when the plan pause starts.** A
  plan rejection pauses autonomous dispatch, but only a stage start raised the
  card, so with nothing running nobody was asked and the fleet waited for the
  reset. The pause now raises the card itself and names the repositories it
  holds. There is still one card per plan limit (#4425).
- **A criterion that a Go symbol is unchanged is no longer unmet because a call to it
  changed.** `pr-create` read any changed line holding the name as a change to the symbol.
  For "`X` is unchanged" it now compares the Go definition of `X` before and after the
  change: lines that only use `X` do not count, and an edited definition is unmet even when
  the edited line does not hold the name. When several definitions share the name, that
  needs all of them edited. Other wording, other languages and already merged
  changes keep the line check (#4416).
- **A stopped stage's work-in-progress commit no longer publishes unscanned knowledge
  files.** In a repository that tracks its knowledge base, the commit made at a budget
  stop included the issue's knowledge files and pushed them before `pr-create` had
  scanned them for secrets. That commit, the local one made when a guard kills a stage,
  and the pushed recovery commit (`nightgauge worktree recover`) now leave them
  uncommitted for `pr-create` (#4423).
- **An auto-fix commit no longer publishes knowledge files the secret scan refused.**
  In a repository that tracks its knowledge base, `pr-create` leaves knowledge files
  uncommitted when gitleaks flags them, but the `pr-merge` auto-fix loop then staged the
  whole tree and pushed them. It now leaves out everything under `.nightgauge/knowledge`,
  and stops as an empty fix when nothing else changed (#4419).
- **The `pr-merge` review-fix commit no longer picks up knowledge files.** Step 5.4 told the
  agent to stage and commit without saying what, so staging the whole tree could push
  knowledge files `pr-create` had left out after its secret scan. It now stages everything
  except `.nightgauge/knowledge`, and stops without merging when staging fails (#4430).
- **A knowledge draft written before pickup now reaches the issue's PR.** In a repository
  that tracks its knowledge base, the draft from `issue-create --with-knowledge` stayed
  untracked in the main checkout: the run started from a blank scaffold, and `git pull`
  later refused to overwrite the draft. Pickup now moves it into the run's worktree and
  keeps a copy in the clone's pipeline state directory for retries. In every repository,
  a retitled issue now keeps its knowledge directory instead of getting a second one
  (#4393).
- **In a repository that tracks its knowledge base, a run now writes its knowledge in
  its own worktree.** Pickup, the `nightgauge knowledge` commands and the directory
  handed to each stage used the main checkout, where the files stayed untracked and
  never reached the issue's PR. With `!/knowledge/` in `.nightgauge/.gitignore` they
  now use the worktree, and `pr-create` commits the files. Files that earlier runs left
  in the main checkout need a one-time cleanup by hand. Other repositories behave as
  before (#4276).
- **A clean test summary no longer makes a met PR-body criterion unmet.** `pr-create`
  read "0 failed", "0 tests failed" and "failed: 0" in the evidence as failures, so the
  PR said `Refs` and the issue stayed open. Each is now ignored when it is an item of
  its own, unless the evidence also mentions an exit in any form but a zero status
  such as "exit 0", "exit code: 0" or "exited with code 0" (#4408, #4455).
- **The Claude usage meter no longer drops to 0% when nothing was reset.** A
  `rate_limit_event` without a percentage was stored as 0% over the known one. It now
  leaves the stored percentage alone, and rate-limit messages omit a percentage that
  the event did not carry (#4398).
- **Unattended steps no longer rewrite the index, seed the workspace tree or prune
  in a knowledge base the repository tracks.** With
  `!/knowledge/` in `.nightgauge/.gitignore`, issue pickup does not seed the
  workspace tree, planning lists entries without rewriting the index, and the prune
  and index steps after a merge are skipped with a message. Such changes could block
  `git pull --ff-only` in the main checkout. Refresh the index and seed the tree by
  hand there. `nightgauge knowledge index` has a new `--skip-if-tracked` flag; other
  repositories behave as before (#4401).
- **pr-create commits an issue's knowledge files found in the run's worktree when
  the repository tracks its knowledge base.** With `!/knowledge/` in
  `.nightgauge/.gitignore`, the uncommitted files under
  `.nightgauge/knowledge/features/<N>-*/` get their own commit, which is pushed
  also when the PR is already open. A gitleaks finding, or a scan that fails,
  leaves all of them uncommitted and the log says why; without gitleaks installed
  they are committed unscanned. Files in the main checkout are not picked up. The new
  `nightgauge knowledge tracked` prints whether a checkout tracks its knowledge base
  (#4400).
- **The architecture-approval gate now reads the issue's `decisions.md`.** It looked
  for the file under the working directory even when `knowledge_path` was absolute,
  which is how the scheduler writes it, so the decision text was always empty.
  Trade-off signals in that file now count toward the gate's threshold of two, so
  more issues can be held for approval (#4390).
- **A run deferred on an open blocker is no longer handled as a failure by the
  queue.** `nightgauge queue run` reports it as blocked, so it does not make the
  exit status non-zero, and `failure_mode: halt` does not pause the queue for it.
  A headless trigger held this way reports `cancelled` to the platform, not a failure.
  Autonomous mode also frees the slot of an issue the queue refused before its
  run started; it was held until a restart (#4245).
- **The acceptance-criteria check no longer reports "File not found" for a file a
  criterion only mentions.** It judges a file path by existence only when the whole
  criterion says that one file exists or is created, such as "`docs/x.md` exists" or
  "adds a new file `docs/x.md`"; every other wording is left to the diff check. A
  list under a lead-in such as `Files:` above a section's first checkbox is no
  longer read as criteria, there or in the post-merge remainder (#4265).
- A resumed run now stops when an earlier base refresh was killed mid-update and
  left uncommitted edits in `MERGE_AUTOSTASH`, instead of going on without them.
  The stop reason names the ref and the commands that recover the edits and clear
  it (#4382).
- A run cancelled while its resumed worktree is fast-forwarded onto the base, or
  while its uncommitted work is set aside first, is no longer reported as a merge
  conflict to resolve by hand. The base refresh returns the cancellation, naming
  the stash entry, or `MERGE_AUTOSTASH`, that holds uncommitted work (#4375).
- **A "no longer runs `unzip -d`" criterion is no longer met while
  `unzip -o a.zip -d dir` is still in the file.** `pr-create` now looks for a
  command and its flags with arguments in between when a criterion asks for them
  to be removed or kept, and names the line it found. A complete removal is met,
  and removing the last such line makes a "keeps" criterion unmet. Four other
  wrong verdicts are gone: "runs `X` instead of `Y`" no longer needs `Y` in the
  diff, a quoted sentence that says "unchanged" is not a request to keep its text,
  "as the spec requires" and "documented behaviour" do not make a criterion about
  documentation, and `foo()` is not found in `foobar` (#4357).
- **Generated files no longer count against `max_planned_files`.** A plan of a
  few hand-written files and one large generator run was stopped as
  `needs_decomposition`, although it cannot be split. A planned file whose
  `linguist-generated` git attribute is set or `true` is now left out of the
  count. If `git check-attr` fails, every file counts and the failure is logged.
  The stop reason names the counted files and how many generated ones were left
  out (#4348).
- **A changelog or doc line that names a code span no longer makes an "is
  unchanged" criterion unmet.** `pr-create` then wrote `Refs` instead of
  `Closes`, and the finished issue ran again. A `.md` line now counts only when
  the criterion names a `.md` file or is about documentation, or when the span
  is nowhere else on the branch. An "unchanged" inside double quotation marks is
  read as quoted text. A command such as `unzip -d` is also found when the
  criterion adds "without prompting", and when a quoted argument on the line
  holds a `|`, `;` or `&&` (#4346).
- **A briefly held git index lock no longer halts the repository as a merge
  conflict.** When another git process holds `index.lock` while a resumed
  worktree is brought up to date, the refresh waits up to 10 seconds in total
  and tries again. If the lock is still held, the refresh is skipped with an
  error naming the lock file and the run continues. The base merge is now
  computed outside the worktree, so a lock can no longer leave a merge in
  progress; this needs git 2.38 or later, and commit hooks do not run for it. A
  stash that the lock interrupted halfway is completed, and the issue is parked
  as `environment_halt` only when uncommitted edits could not be fully set aside
  or put back, or an earlier run left a merge open with unmerged paths or
  autostashed edits. With git 2.56, whose
  message changed, a refresh that left uncommitted edits in a stash entry is no
  longer reported as a clean merge (#4345).
- **A green pull request that fell behind its base no longer needs a model
  session or fails the run.** `pr-merge` merges the base into it through GitHub,
  waits for CI on the new head and merges, up to three times per stage run. If
  the base keeps moving, the stage says so instead of reporting
  `auto-fix-exhausted`. The default `pr-stage merge` timeout grows from 343m24s
  to 407m18s to cover the extra waits. The extension no longer rebases such a
  pull request onto `main` and force-pushes it (#4362).
- **A green pull request that is only behind a merge-queue base is enqueued at
  once.** `pr-merge` used to merge the base into it and wait for another CI run
  first, although the queue tests it on top of the base anyway. It still updates
  the branch when mergeability or checks are unresolved, and always on a base
  without a merge queue (#4366).
- **`pr-merge` updates only the pull request it judged.** A branch update now goes
  to the repository GitHub returned the pull request from, not to the one `pr_url`
  names, and stops with `branch-update-failed` when `pr_url` or the run's
  repository names another. It also sends the judged head commit, so GitHub
  refuses the update if someone pushed in between. `pr-stage recover` gains
  `--repo owner/name`, and the extension passes it (#4367).
- **The Action Center's update-branch action no longer reports success on a
  merge conflict.** GitHub answers a conflict and an up-to-date branch with the
  same status code; the two are now told apart (#4362).
- **A backtrack no longer leaves the stages it will repeat marked complete.**
  When a run goes back to an earlier stage, every stage from there up to the one
  it came from stops being complete in the saved run state at once, instead of
  one by one as each starts again. Their cost still counts, and a failed stage
  stays failed (#2844).
- **A failed ClamAV download no longer fails a build on the first error.**
  `scripts/install-clamav-macos.sh` retries every download error up to five
  times. One HTTP 504 from GitHub had stopped the artifact build on `main`,
  because curl did not count it as transient.
- **Skills are told to keep scratch files out of `~/.nightgauge`.** The shared
  gotchas now say to create them with `mktemp` under `${TMPDIR:-/tmp}` and
  remove them after use. Scratch written there failed the local gate of other
  runs on the same machine (#4328).
- **A stalled npm registry no longer hangs the plugin install docs gate.**
  Getting Claude Code is limited to 180 seconds per step
  (`PLUGIN_PROVISION_TIMEOUT_SECS`), then exits 2 with `HARNESS ERROR` (#3822).
- **The bin-dir guard closes several perl gaps.** A perl `-n`/`-p` loop
  that runs its input and reads a pipe (`cat f | perl -ne system`) is now
  refused, as a piped sed script is; a print-only loop
  (`printf x | perl -ne print`) still passes. A piped loop whose text holds
  `do`, `eval`, `open` or `require` is refused too, even when harmless,
  accepted as fail-safe, and so is one fed by a heredoc beside another
  command. `perl -I dir -x script` now honours `-x` past an
  option's separate value, and `perl -wI dir script` inspects the script, not
  `dir`. A perl script with a UTF-16 or UTF-32
  BOM is decoded before the guard checks it for binDir, `NIGHTGAUGE_BIN` or a
  `#!` loop; a BOM-less one has its NUL bytes dropped first. Perl option
  clusters are parsed option by option, so a letter inside a value no longer
  hides the program: `perl -CI -ne system f`, `perl -ie -ne system f` and
  `perl -dne system f` are refused when `f` would write to binDir (#4161).
- The OpenCode installer pin matches what `https://opencode.ai/v2/install`
  serves again. Upstream changed the script twice on 2026-12-22 (musl detection
  and the fish config path, no new download source), so the "OpenCode
  integration" step of "Go build & test" failed on every pull request (#4342).
- A stage that the extension retries after an API error no longer counts the
  retry's cost twice against a stored provider key's budget. Each attempt now
  books only its own cost (#4239).
- pr-create recognises a criterion that names a nested YAML key by its dotted
  path (`pr.ci_check_timeout: 3600`), so a finished issue is closed instead of
  returned to Ready (#4340).
- pr-create recognises a criterion that names a command and a flag
  (`unzip -d`) when the command line has other arguments in between
  (`unzip -o /tmp/a.zip -d dir`), so a finished issue is closed instead of
  left open (#3901).
- The local gate's `machine state untouched by the run` check no longer fails
  when the pipeline began removing a worktree up to 300 seconds before the
  gate started (#4327).
- The repo-affinity check no longer refuses an issue for naming a file it adds
  to its own repository when a sibling repository already has a file at that
  path. Such a path is ignored when the issue's repository has its parent
  directory (#4339).
- pr-create no longer reports a criterion about the pull request body as met
  when its evidence records a non-zero exit status in a spelling such as
  "exited with code 1", "exit code: 1", "exit_code=1", "exit code is 1",
  "exit status code 1" or "exit -1", so the pull request does not close an
  unfinished issue (#4411, #4455). A zero status in the same spellings, such as
  "exit code: 0" or "exited with code 0", now counts as a command result on its
  own, as "exit 0" already did (#4455).
- feature-validate is now told to write a zero failure count as its own item in
  command evidence, as in `exit 0, 33 passed, 0 failed`. pr-create reports a
  parenthesised count such as `exit 0 (33 passed, 0 failed)` unmet, so a passing
  result written that way lost its criterion. A zero exit status beside the count
  may be written `exit 0`, `exit code: 0` or `exited with code 0` (#4414, #4455).

## [0.8.14] - 2026-12-21

### Added

- `hooks.allow_branch_force_delete: true` in your machine-tier config
  (`~/.nightgauge/config.yaml` on macOS) lets `git branch -D` and
  `git branch --delete --force` past the PreToolUse workflow gate in every
  repository. It is off by default, a repository's own config cannot turn it on,
  and `reset --hard`, `clean -f`, `checkout .`, `worktree remove --force` and
  `update-ref -d` stay blocked with it on (#4284).
- A stored provider key can stand in for the subscription instead of replacing
  it (#4244). With `provider.<name>.api_key.prefer: subscription`, stages run on
  the adapter's login; with `on_plan_exhausted: use_key` they get the stored
  key while a subscription plan bucket is at its usage limit, under the key's
  usual scope, toggle, expiry and budget, and return to the subscription when
  the bucket resets. The run record says `provider_key_reason: plan_exhausted`
  for those stages, and `nightgauge doctor --adapters` shows `prefer`,
  `on_plan_exhausted` and the current plan episode. Both default to today's
  behaviour (`prefer: key`, `on_plan_exhausted: wait`). A plan reading whose
  reset time is further out than its bucket's window is ignored, so a malformed
  reading cannot keep stages on the paid key. Autonomous mode still pauses new
  dispatch after an account-wide plan rejection; the key then serves only runs
  already in flight and runs started by hand. The limit is read from the
  account's rate-limit store, which the Claude statusline hook and stages the
  scheduler runs through the VS Code extension write.
- **The four Claude bands are priced and adapted for the current models.**
  The Claude CLI already runs its newest model for `opus`, `sonnet`, `haiku`
  and `fable`; the registry now matches it with Claude Opus 5.6 ($4/$20 per
  MTok), Sonnet 5.6 ($2/$10), Haiku 5.5 ($0.10/$0.50) and Fable 5.2 ($8/$40).
  The models they replace stay registered, so past runs keep their prices.
  - Opus 5.6 and Sonnet 5.6 declare the vendor's effort default, `medium`. The
    built-in stage efforts are unchanged.
  - Haiku now has an effort axis, so an effort you configure reaches its
    stages. A Haiku 5.5 request over 100,000 prompt tokens bills 5x; a cost
    derived from tokens does not show that, a CLI-reported one does.
  - The skill overlays moved to the new ids, and the live judge defaults to
    `claude-sonnet-5-6`.
  - Through the OpenCode adapter, `opus` and `sonnet` dispatch the 5.5 models
    until its pinned catalog lists 5.6 (#4315).

### Changed

- Resolving a workspace root no longer runs `git config` again for a directory
  it has already checked: each directory's origin owner is looked up once per
  process, so repeated workspace-store lookups under a sibling manifest spawn
  no git.
- The Claude plugin's version is now 1.29.9, because skill files changed after
  0.8.13 (#4281), so installed plugins receive the corrected table.

- The linux/amd64 release CLI no longer links `github.com/Masterminds/semver/v3`:
  the version-downgrade gate parses versions with a package-local parser
  fuzz-tested against the library, cutting 40,964 stripped bytes (#4278).
- pr-merge in this repository now waits up to 30 minutes for CI instead of
  10, so a slow but passing `Go build & test` job no longer parks the pull
  request In review with `ci-wait-timeout` (#4275).

- **The stored provider key's default `use_for.adapters` now include the `claude`
  CLI adapter** (`[claude, claude-sdk]`), superseding the `[claude-sdk]`-only
  default the #4225 entry above describes before any release shipped it. The new
  `enabled` toggle is what keeps a stored key out of runs; a scope that lists
  adapters explicitly still withholds the key from an adapter left out (#4232).
- **Fewer git processes per stage and per test fixture.** The post-stage size measurement
  reuses its merge-base while HEAD and the base ref are unchanged, and test fixtures write
  repository config without spawning `git config`. The orchestrator suite starts 20908 git
  processes instead of 23191.

- **OpenCode stage configs drop 13 redundant line-continuation denies.** A
  continued-line deny for a verb prefix such as `*trunc\` is no longer emitted
  when a shorter suffix (`*c\`) already denies every line it would. This frees
  about 0.7 KiB of the `OPENCODE_CONFIG_CONTENT` budget; the set of refused
  commands is unchanged (#4171).
- **An aborted IPC call now stops its Go handler.** When an extension call is
  aborted, the extension sends the backend a new `ipc.cancel` request naming
  it. The backend cancels that handler's context and writes no response for it,
  so an abandoned `platform.healthCheck` stops its HTTP request instead of
  running to completion. An unknown or finished id is a no-op (#4138).
- `model_routing.excluded_models` also excludes the models that replace a
  listed one, so `[claude-fable-5-1]` still keeps Fable out now that Fable 5.2
  leads the band (#4315).
- `nightgauge followup materialize` files a run's unmatched follow-ups as one
  issue, up to six records each, with every further record as its own part;
  the filing cap counts that issue once. A review finding whose parent issue
  is still open, and not an epic, blocked or owner-action, is appended to the
  parent instead of filed. Feature-planning now names candidate files for its
  out-of-scope follow-ups (#3992).

### Fixed

- A merge-queue code failure whose job or step is named after a conflict
  (`job "resolve conflict"`) no longer reroutes to conflict recovery and
  re-dispatches feature-dev against a conflict that does not exist. Conflict
  recovery now reads each field's reason head, before any quoted PR-authored
  name, and a non-conflict merge-queue refusal or a `failed-ci-checks` punt
  (whose check name arrives unquoted) never matches it (#4297).

- `internal/state` tests now run with an isolated HOME and machine-state root, so
  the `LiveIssueHolder` tests no longer leave serve lease locks in the
  operator's `<STATE>/serve` (#4302).
- `TestResolveLocalFailuresAreReasons` in `internal/models` opens and closes its
  closed-port listener only after its own test servers are listening, so the
  "refused" case can no longer reach one of them on a reused port (#4300).
- The integration-audit skill's hand-curated endpoint list no longer names the
  retired `/v1/auth/web/github` and `/v1/auth/web/callback` routes; it names
  `GET /v1/auth/whoami` and `POST /v1/auth/access-key` instead.
- A merge-queue job or step named after a refusal token, such as
  `merge-queue-base-failure`, no longer changes how pr-merge's refusal is
  routed. Recovery, the parked-PR card, the terminal-kind table and the
  extension now look for the token only before the first quoted job or step
  name (#4288).

- "Retry after fix" on a parked card now re-dispatches an issue left in "In review":
  the next scan moves it back to Ready once and the run resumes at pr-merge, whatever
  its PR's merge state. A new failure or the issue leaving "In review" drops the retry.

- The release CLI no longer links `archive/tar` or `archive/zip`, which cuts
  147,455 bytes from the stripped linux/amd64 binary. The bin-dir guard's
  `tar -P` and `unzip -:` checks read member names with package-local listers
  ported from the Go 1.27.5 readers and fuzz-tested against them. They report
  the same members and links, honour the `GODEBUG` insecure-path settings, and
  fail closed on the one construct where they differ (#4279).
- The platform smoke canary can now pass on the user-scoped routes (analytics
  health, trends and cost; audit reports, retention and integrity). Those
  routes authorise a signed-in user and refuse any account key, so
  `scripts/platform-smoke.sh` now signs in with a new optional secret,
  `PLATFORM_SMOKE_ACCESS_KEY`, and sends the session token on them; the API key
  stays on the account-scoped routes. Without the access key those eight rows
  report `SKIP` with a notice instead of failing (#4290).
- pr-merge no longer charges a merge-group failure to the PR when the same job
  and step also failed in the last 24 hours on the base branch or in another
  PR's merge group. It refuses with `merge-queue-base-failure` (terminal kind
  `merge_queue_base_failed`): nothing rewinds to feature-dev, and the PR parks
  In review with a **Retry merge** card that re-enqueues it once the base is
  green. Without that evidence, or when the lookup fails, the failure is still
  the PR's (#3979).
- The acceptance-criteria judges now read "`X` is no longer defined" (and
  `are`, `was`, `were`, `has been`, `have been` before "no longer") as a
  removal. A removal that names several code spans ("`A` and `B` are
  removed", "Remove `B` and `A`", "`A`, `B`, and `C` are deleted") is met
  only when every span is gone, on both the pr-create and the merge judge
  (#4264).
- The skill configuration table now documents `pr.ci_check_timeout` in seconds,
  unset by default, matching the code; it said minutes with a default of 10 (#4281).

- pr-merge now reads commit statuses (such as `cla`) by their context and
  state. Before, it saw them as unnamed checks still running, so a failing
  status was waited on and a required status looked absent. The merge stage
  and recovery now share one classifier for check runs and commit statuses
  (#4272).
- The post-merge partial-delivery comment no longer reports a criterion as
  unmet because of an unchecked copy inside a `<details>` block, such as
  issue-refine's "Original Issue (before refinement)" archive. Checkboxes in
  `<details>` are now ignored like numbered and plain items there (#4257).
- Acceptance-criteria reconciliation no longer counts reference bullets as
  criteria. Inside an Acceptance Criteria section, plain and numbered bullets
  that follow a prose lead-in ending in `:` (such as `Closed file list:`) after
  the first criterion are skipped, in both the Go reconciler and the SDK
  parser. Checkboxes still count, and a heading ends the lead-in (#4256).
- The remaining bare-origin test fixtures outside `internal/orchestrator/`
  (`cmd/nightgauge`, `internal/git`, `internal/execution`, `internal/hooks`,
  `internal/config`, `internal/contractrollout`) now call
  `gittest.DisarmReceiveMaintenance` right after `git init --bare` or
  `git clone --bare`, so a push into them can no longer start `gc --auto` on
  the receiving side (#3947). The post-merge partial-delivery comment also
  stops listing the bullets after a prose lead-in such as "Closed file list:"
  inside an Acceptance criteria section as unmet criteria; checkboxes there
  still count.
- `nightgauge doctor --adapters` keeps reporting a stored provider key's
  `fingerprint` and `budget` (spent, cap, remaining) while
  `provider.<name>.api_key.enabled` is off, with `reason: disabled` (#4251).
  Before, switching the key off hid its spend, so a status display could not
  show what was left. Stages still never read the keychain for a switched-off
  key, and doctor raises no budget or expiry warning for one.
- Pull-request CI now builds the release-flagged Linux amd64 CLI and fails when
  it exceeds the 30 MiB stripped-size limit, instead of the release path going
  red after merge (#3674). The checker's pass line prints the limit.
- The OpenCode integration gate step no longer runs its catalog probes four at a time on a
  large host (#4092). The bound now scales with the CPU count (at least 4, at most 16), and
  each probe's subtest reports its own time instead of its wait in the queue: one probe
  takes about 1 s, not the ~12 s the old timings suggested. The catalog check fell from 61 s
  to 27 s on a 30-core host, and every catalog variable is still probed alone. Probes now
  also set `OPENCODE_DISABLE_FILEWATCHER=1`: a probe lists models and exits, and concurrent
  probes serialized on the watchers' macOS fs-events subscriptions (15 probes: 31 s with
  the watcher, 2.1 s without).
- The Linux amd64 release CLI is back under the 30 MiB stripped-size limit, so `main`'s
  build passes again (#4193). The #4005 change to pr-create's criterion checker (#4242) took
  the binary to 31,473,957 bytes stripped, over the 31,457,280-byte limit, and is reverted;
  the build now measures 31,449,385 bytes. #4005 is reopened and lands again once #4193
  frees room.

- The VSCode host smoke tier no longer reads two cases' state before it settles (#3995). The
  demo-mode board-count case waited out "Initializing..." with a loop that stopped early on an
  empty tree and fell through silently after its budget; it now waits for a populated,
  initialized Repositories tree and fails naming what it showed. The activation #2935 case
  relied on an unrelated 6.5s delay for the Codex, Grok and OpenCode skill re-syncs; it now
  waits for each agent's completion notification and names any root left un-synced.

- **The extension's headless pipeline now runs its stages on the stored
  provider key.** When the daemon advertises `provider_key_grant`, each LLM
  stage asks for a grant before it spawns and is handed a one-shot env file's
  path — never the key itself — which the spawner consumes into the stage's
  environment. The grant settles exactly once when the stage ends, on every
  exit path (clean exit, kill, budget ceiling, stall, auto-retry), booking the
  stage's cost against the key; a `[provider-billing]` rejection settles with
  the exhausted signal so the daemon stops handing out the key. A gate halt
  stops the stage before the spawn, and an older daemon, an acquire error, or
  no grant leaves the stage running on the adapter's default login exactly as
  before (#4227).

- **The OpenCode installer pin is re-pinned to what `https://opencode.ai/v2/install`
  serves.** Upstream updated the installer script (its version metadata now
  reports 2.6.4; CI still installs the manifest's `max_tested`, 2.3.2, with
  it), so the "OpenCode integration" step inside "Go build & test" failed on
  every pull request — and the strict required-status-checks policy made that
  unmergeable workspace-wide. The new pin was reviewed before re-pinning: the
  script resolves `@opencode/cli` from opencode.ai's version metadata and
  downloads it from the configured npm registry (default registry.npmjs.org),
  with no other sources and no eval of remote content. Precedent: #3977
  (#4236).

- **The daemon can now grant the stored provider key to a stage the extension
  runs.** Two IPC methods, `providerKey.acquire` and `providerKey.settle`, run
  the same provider-key gate the scheduler uses: a grant writes the key to a
  one-shot env file (never into the response or a log), settling books the
  stage's cost, releases an unused grant, or marks the key exhausted after a
  billing rejection. The daemon advertises `provider_key_grant`. Anthropic API
  keys are now recognised as credential-shaped, so a config error never echoes
  one.
- **A stored Anthropic key now reaches only `claude-sdk` stages unless you opt the
  CLI adapter in.** Plan-included API credits cover the Agent SDK but not Claude
  Code, so `claude -p` stages handed such a key failed with `Credit balance is too
low`. The new machine-tier `provider.anthropic.api_key.use_for.adapters` list
  (default `[claude-sdk]`) names the adapters that get the key; add `claude` for a
  key with purchased credits. Other stages run on the adapter's default login and
  record `adapter_not_opted_in`, and `nightgauge doctor` (NGD053) names the
  stages it withholds the key from (#4225).

- **pr-create no longer marks a "stays"/"keeps" criterion unmet because a passing test
  names the kept value.** With the stage's tests passed, lines a test file adds
  about a preserved span, or rewrites with it, no longer count as changing it, so the PR
  can say `Closes` instead of `Refs`. A dropped test line or a change outside tests still
  answers unmet, and `test-` prefixed scripts such as `scripts/test-vt-scan.sh` are now
  recognised as test files (#4219).

- **The VirusTotal scan refreshes a known file by re-uploading it** (#4213). On the v0.8.13
  scan VirusTotal accepted `POST /files/{sha256}/analyse` for five unchanged VSIX text files
  and never ran it, so those files could not be judged. A stale known file and a first-sight
  `!ml` re-check are now uploaded again, as an unknown file is. Judging, sources, exit codes
  and the report schema are unchanged; `requests_by_class.reanalysis` reads 0. Refreshing a
  file over 32 MB costs one more request (`upload_url`), and the quota estimate counts it.
- **The VirusTotal scan test records which rc.3 submission missed 2 seconds under load**
  (#3994). Three concurrent copies of the as-filed suite at load average 309-382 all failed the
  rc.3 replay on `format-on-save.sh`, the first replayed file that needs more than one poll. The
  replay now runs on a 120-second deadline and the comment names that observed file.
- **Pipeline triage recognises the Claude Code auto-mode permission-check outage.** A run
  stamped `[harness-permission-check-unavailable]` is now classed TRANSIENT with its recovery
  action instead of falling through to `UNKNOWN`.
- **The Linux amd64 release CLI is back under its 30 MiB stripped-size limit.** It no longer
  links `log/slog` or `testing/fstest`, which saves about 120 KB. Behaviour is unchanged: the
  Copilot denied-tools warning prints the same line, and the OpenCode plugin tree is served the
  same way.
- **A Claude Code permission-check outage no longer halts the repository.** When Claude Code's
  auto-mode permission check is briefly unavailable, the harness refuses tool calls and ends with
  `[auto_mode_unchecked]` in its result envelope's `errors` array. Both the extension and the Go
  CLI path now classify that as the new transient `harness_permission_check_unavailable` kind:
  a short per-issue backoff, no lifetime attempt charged, the board row back to Ready and no queue
  halt. It was previously booked `subagent_crash` from the agent's closing text (#3941).
- **The orchestrator stops re-running the same git checks after every stage.**
  The default-base `git diff --name-only`, the protected-path `git status` and
  `git ls-files -v`, and the exit record's `git stash list` are now cached on a
  fingerprint of the repository state (HEAD, index, refs, the protected files
  and the stash reflog), read from files after one cached git-dir lookup. Any change to that state
  re-runs them; a repository the fingerprint cannot describe runs them every
  time, as before (#4192).
- **`nightgauge serve status` no longer starts a second daemon.** `serve` and
  `forge webhook serve` take no positional arguments, so a stray word such as
  `status` now fails with a usage error before anything starts. Previously it
  started a second daemon that took over the running one's state file and
  deleted it on exit. The VS Code extension's flag-only launch is unchanged
  (#3670).
- **`nightgauge pr merge --repo` re-checks the review as that repository.**
  The merge-queue review re-check is built only once the PR is queued,
  authenticates as `--owner`, and files findings into `--owner`/`--repo`. For a
  repository other than the checkout's, it no longer reads or writes the
  checkout's review record for an issue with the same number (#3670).
- **`project sync-status` reads the board item once.** The status it replaces
  comes from the same lookup as the write, which saves one GitHub query per
  call. A failed lookup now fails the write instead of passing the automation
  trigger an empty previous status (#3670).
- **A resumed run no longer fails on work an earlier run left uncommitted.**
  When a run stopped at the review cap left uncommitted edits to files the base
  has since changed, and its branch had no commits of its own, the restart
  failed at pipeline-start with a merge conflict. The refresh now stashes that
  work under a message naming the issue and the date (find it with
  `git stash list`), fast-forwards to the base, logs what it set aside, and
  continues. A run also locates the plugin skills tree once instead of once
  per stage, and reuses a trust verdict on the bundled or plugin tree for up to
  30 seconds (#3669).

- **Extension-run stages now receive the stored provider key.** The key gate
  read its machine-tier scope through the first workspace root it saw, and the
  autonomous scheduler's root has no project config, so every stage got no
  scope. The gate now reads the scope from the machine-tier config alone. When
  a scope is configured, a stage that gets no stored key logs one line naming
  the stage, repository, predicted adapter and reason (#4187).
- **Restarting the autonomous scheduler no longer reclaims issues whose
  pipeline is still running.** Orphan recovery now checks the run registry
  first. An item with a live run stays In progress and in the running set, and
  the log names its run. When the registry cannot be read, recovery moves
  nothing and retries on the next scan cycle (#3555).
- **feature-dev no longer books success when it changed nothing.** The gate
  now compares the stage workspace with its state at dispatch. When the tree
  is unchanged and the plan lists files to change, the stage fails as
  `dev_worktree_unchanged`, even if an earlier attempt left an uncommitted
  diff behind (#3533).
- **Orchestrator tests no longer leave git maintenance running on their bare
  origins.** Every bare origin that an `internal/orchestrator` fixture
  creates by hand now disarms receive-side auto-maintenance, so a push cannot fork
  a detached `git maintenance` that writes the origin after the test returns
  and fails its temporary-directory cleanup (#3946).

- **`nightgauge run <N>` runs only issue N.** Without `--auto` it no longer
  loads, runs or rewrites the checkout's persisted queue, so a run started
  beside the daemon cannot run the daemon's queued issue or record a false
  crash for it. It also refuses an issue that the daemon or another live
  process is already running, naming that process, before any stage starts.
  (#3937)
- **`npm audit` is clean again (#4182).** The lockfile now resolves `vite`
  8.4.4, outside the range of critical advisory 1253290 (a network-exposed
  Vite dev server could run remote code); it reached the tree only through
  `vitest`. The two audit waivers due to expire on 2026-12-17 are removed:
  the picomatch advisory is no longer reported, and the minimatch one is a
  moderate advisory in dev tooling, below the dev tier's threshold.
- **The bin-dir guard denies more ways to write the nightgauge binary.** An
  OpenCode stage now refuses a `sed` script that runs a command (the `e`
  command or the `s///e` flag) against the bin dir, which only the runtime
  gate caught before. Any `sed -e` (or a word ending in `e`) before a bin-dir
  path is now refused there too, accepted as fail-safe. The `jimsh`, `tclkit` and `pwsh` interpreters, versioned
  and preview names included, are now denied when their command names the bin
  dir, at runtime and in OpenCode configs (#4164).

- **Stages run by the VS Code extension now receive the stored provider key.**
  The provider-key gate saw no adapter for extension-run stages, so a scoped,
  stored Anthropic key was never granted and nothing said so. The gate now
  predicts the stage's adapter (dispatch pin, the adapter the extension last
  reported, the config chain, then `claude`), logs a line when an adapter maps
  to no key provider while a scope is configured, and a new doctor warning,
  `provider_key_delivery` (NGD053), reports a scoped key that never reached a
  stage (#4174).
- Two tests no longer fail on wall-clock time or runner load (#3888): the orchestrator's
  exit-record test helper also reads the previous UTC day's file, so a record written just
  before UTC midnight is not missed, and the `FindingToIssueEngine` SDK tests get an explicit
  30 s timeout for their stub-process spawns.
- **OpenCode stages keep room in their config for new bin-dir denies.** Each
  bin-dir path in the shell deny list is now named by its last three path
  components. That frees about 16 KiB of the 120 KiB `OPENCODE_CONFIG_CONTENT`
  budget for the worst-case bin dir, and a test now fails when it, or a
  100-byte bin dir, comes within 8 KiB of the budget. A write into another
  directory ending in the same components is denied too. A path component that
  starts with a write verb (a home such as `/home/rmiller`) is kept, so that
  running the binary stays allowed; such a bin dir saves little (#4163).
- An IPC call that times out now sends Go a best-effort `ipc.cancel`, as an aborted call
  already did, so the timed-out handler stops instead of running on (#4167).
- **The bin-dir guard judges a perl `-n`/`-p` loop whose program is a script
  file.** `printf 'cp x DIR/gh' | perl -n run.pl` and `perl -p run.pl < f` no
  longer pass when the script can run its input: the loop, set on the command
  line or by the script's `#!` line, is judged as an `-e` loop is (#4160).
- A stored provider key's use now ends without a report from the extension. When the VS Code extension
  crashed or reloaded mid-stage, the daemon held the stage's share of
  `budget_usd` until it stopped, never recorded the spend, and could leave the
  key in a file in the temp directory. The daemon now ends such a stage after
  its longest possible timeout plus 15 minutes, or on shutdown: it removes the
  file and records the estimate, marked `unsettled` in the spend ledger. A cost
  reported later to the same daemon replaces the estimate. On start the daemon
  also removes key files left in the temp directory by one that was killed, once
  they are older than any stage can run, except on Windows (#4240).
- An OpenCode stage keeps the credentials the operator's part of its run config
  references as `{env:NAME}`, such as a declared endpoint's
  `NIGHTGAUGE_LM_STUDIO_API_KEY`, so it can authenticate. A reference in a
  repository's MCP server keeps nothing: list that name in
  `NIGHTGAUGE_STAGE_ENV_ALLOW` to pass it. `nightgauge opencode config` now
  lists the withheld credentials in `env_withhold.names` (#3416, #4270).
- `parse5` is updated past a high-severity denial-of-service advisory
  (GHSA-wp8c-jm64-5g84).
- Cached reads on Claude Sonnet 5.5 are priced at the published $0.10 per MTok,
  not $0.20, so Sonnet 5.5 stage costs no longer count them twice over.
- A sibling workspace manifest can no longer claim a checkout through a
  look-alike owner. The same-owner test rejects `.`, `..` (also
  percent-encoded) and empty path segments in `origin` URLs, reads an origin
  only from a directory that is the top level of its own git repository, and
  parses the owner per forge: the organisation on Azure DevOps, the project
  key (with its context path) on Bitbucket Server, and the full namespace on
  other hosts. A refused claim's log line now says why, with any credentials
  removed from the URL it quotes (#3525).
- The VS Code extension no longer sends a merge-queue removal into conflict
  recovery when only a quoted check, job or step name mentions a merge
  conflict. It now reads the refusal head, as the Go classifier does (#4296).
- `nightgauge survival sweep` no longer fails forever on a record whose merge
  commit is unreachable, such as a PR merged into a since-deleted epic branch.
  It finalizes the record as `unobserved`, with `evidence_detail` naming the
  commit, or observes the commit on the default branch if it landed there.
  Network and rate-limit failures still leave the record pending (#4065).

### Security

- An OpenCode stage no longer keeps a `NIGHTGAUGE_*` variable because a
  repository's MCP server config references it as `{env:NAME}`. Only the
  operator's part of the per-run config, such as an endpoint's API key, can
  keep one; a repository MCP server that relied on such a reference now sees
  it unset (#4261).

## [0.8.13] - 2026-12-16

### Added

- **The stored Anthropic API key gained an on/off toggle.**
  `provider.anthropic.api_key.enabled` (default false) gates every stage grant:
  while it is off no stage gets the stored key whatever the scope says, and
  `nightgauge doctor` reports the toggle off instead of NGD053.
  `nightgauge auth provider enable|disable anthropic` flips it in the
  machine-tier config without touching the rest of the scope block, and
  `auth provider status` prints it (#4232).
- **A billing rejection on a stored key under `on_exhausted: fallback` now
  retries once instead of parking.** The key is marked exhausted at once, the
  rejected stage re-runs on the adapter's default login — the Go-direct funnel
  re-dispatches the same stage, autonomous mode re-queues the issue after a
  two-minute backoff with no operator hold — and later stages skip the key
  while the mark stands (#4232, #4222).
- **Scheduler-driven runs now record their pre-flight cost estimate in run
  history** (#4144). The `historical-p75` figure the scheduler dispatched
  against is written as the record's `budget_estimate`, so
  `nightgauge cost accuracy` pairs scheduler runs as well as extension runs.
  Runs whose history is too thin for an estimate record none.

- **Scheduler-driven runs now report a pre-flight cost estimate on the hosted
  run view (#3496).** When the repository's history holds enough completed runs
  of the issue's size, the run's first stage reports their whole-run p75 cost
  as a `historical-p75` estimate, the figure extension runs already send. The
  estimate is omitted, never sent as zero, when there is too little history or
  when the extension's routing-specific cohort could give a different figure.

- **`project add` sets custom board fields from labels (#3965).**
  `project.custom_fields` label-prefix mappings, documented in
  `docs/CUSTOM_FIELDS.md`, are now applied by single-issue
  `nightgauge project add`. The config is validated before any API call
  (duplicate or reserved prefixes, unknown types), a failed field write exits
  non-zero, and `--json` reports `customFields`.

### Changed

- **A #1608 commit-contract halt now has its own terminal kind.** When feature-validate
  passes but its work was lost or the backstop commit fails, the run records
  `commit_contract_halt` instead of `subagent_crash`, so triage no longer chases a crashed
  agent. Routing is unchanged (#3873).
- **The workspace slot pool no longer re-parses the config on every wake.** Triggers and
  autonomous runs waiting for a slot reuse the last concurrency limits until a config
  tier file changes, so an edit still takes effect at the next wake (#4152).
- **The VS Code host smoke tier now runs VS Code 1.151.0**, up from 1.149.0, the
  latest stable release the weekly pin-drift check reported (#4159).

- **Fewer `git` processes to find a checkout's git directories (#4107).**
  One cached `git rev-parse` now answers both the git dir and the common dir
  for every caller that needs them (checkout paths, clone keys, worktree locks,
  the recovery-commit check). A directory with no repository above it is
  refused without starting git. A failed lookup is never cached, so a path
  that later becomes a repository resolves. In one `internal/orchestrator`
  test run these lookups fell from 3,796 to 1,205 processes. The new
  `scripts/git-spawn-count.sh [pkg]` counts the `git` processes a package's
  tests start, grouped by argv shape.
- **The release gate checks the notifier icon off macOS too (#4110).**
  `verify-archive-binaries.sh` now fails a darwin archive whose
  `nightgauge-notifier.app` lacks the `Contents/Resources` file its
  `Info.plist` names as `CFBundleIconFile`, on every OS. Before, only
  macOS caught a dropped icon (through `codesign --deep`), so a Linux run
  passed the archive.
- **The extension tells "not signed in" and "could not sign in" apart from
  "offline" (#4114).** The online check reads the stored credential (the
  platform access token, else the license key): with none it reports
  "Platform: Not signed in" and sends no request, and with one the direct
  check sends it as `Authorization: Bearer`. A 401 or 403 now reads as
  "Platform: Could not sign in" instead of "Offline", so it no longer pauses
  running pipelines, and token refresh keeps running so an expired session can
  recover. A refused GitHub sign-in says "Could not sign in" instead of suggesting
  you check your connection.

- **Release binaries embed Nightgauge's public GitHub OAuth client ID
  (#4124).** The release and staging builds read it from the
  `NIGHTGAUGE_RELEASE_GITHUB_CLIENT_ID` Actions variable, so sign-in works
  without exporting `NIGHTGAUGE_GITHUB_CLIENT_ID`, which still overrides it. A
  build without the variable embeds no ID and fails sign-in as before.

- **Sign-in runs GitHub's device flow directly, and sign-in and license
  activation send a credential (#4049).** The daemon no longer calls the
  platform's `/v1/auth/device-code` and `/v1/auth/device-token`: it asks GitHub
  for the device code and token itself, with a public OAuth client ID and no
  secret, then exchanges the GitHub token at `POST /v1/auth/github` with that
  token as the `Authorization: Bearer` credential. Release builds embed no
  client ID yet: set `NIGHTGAUGE_GITHUB_CLIENT_ID` for the daemon to sign in.
  A refused exchange (no response, 401 or 403) now reports that your account
  could not be signed in, never that the platform is offline. Activating a
  license sends the key being activated as the bearer. The sign-in IPC methods
  keep their names and result shapes.

- **Platform smoke and the integration probe send a credential on every
  request (#4115).** The platform API answers only credentialed requests.
  `scripts/platform-smoke.sh` now has one tier keyed on the
  `PLATFORM_SMOKE_API_KEY` secret, which replaces `PLATFORM_SMOKE_SESSION_TOKEN`:
  `GET /v1/health` is probed with the key, the anonymous and expected-401
  probes are gone, and an unset key skips the run with a notice and exit 0.
  The endpoint manifests no longer mark the HEALTH entries `auth_mode: none`,
  and a test fails any unauthenticated entry that is not a webhook receiver.

- **`commands.test`, `lint`, `typecheck`, `format` and `build` now take effect
  (#3493).** They were documented but never read. Each replaces the detected
  command for its slot in `nightgauge ci discover-commands` when no workflow
  check is found, and `commands.build` replaces what `nightgauge build run`
  runs. Every `commands.*` key, including `analyze`, is now read through the
  merged machine, project and local tiers, so a `config.local.yaml` override
  reaches discovery as well as the build check. A config that fails to load
  now fails discovery and the build check for every framework.

- **macOS banners show the Nightgauge icon (#4104).** `nightgauge-notifier.app`
  now ships `Contents/Resources/nightgauge.icns`, built from the extension icon,
  and names it in `CFBundleIconFile`, so Notification Center no longer shows a
  generic app icon. A Mac that already registered the iconless helper may keep
  the old icon until LaunchServices re-registers it.

- **The release gate checks the whole signed notifier app (#4103).**
  `verify-archive-binaries.sh` used to compare only the notifier's executable,
  so a darwin archive that lost the bundle's `Info.plist` or signature seal
  still passed. It now fails such an archive and, on macOS, one whose bundle
  fails `codesign --verify --deep --strict` or is signed by a different team
  than the archived `nightgauge`. A config test pins the notifier to the
  darwin archives and the Homebrew cask's quarantine hook.

- **macOS notifications come from Nightgauge, not Script Editor (#3249).**
  The Notification hook posted banners with `osascript`, so macOS credited
  them to Script Editor and a click opened `Untitled.scpt`. Banners now post
  through `nightgauge-notifier.app` (bundle id `com.nightgauge.notifier`), a
  Developer ID signed, notarized and stapled helper that ships in both darwin
  VSIXs, the darwin release archives and the Homebrew cask. A click opens
  nothing. The first banner asks for notification permission. A `go install`
  build has no helper and reports `notifier not found` instead of posting;
  build it with `make darwin-notifier` and point
  `NIGHTGAUGE_SHIPPED_FILES_DIR` at the checkout to restore banners.

- **The merge queue collapses a WIP-carrying PR that merged its base once
  (#4099).** Under non-`PR_TITLE` squash defaults, such a PR was refused with
  `squash_defaults`. It now collapses onto the merge base read from the REST
  compare endpoint. Several merge commits or an unreadable merge base are still
  refused, with the cause named.
- **Hooks no longer fall back to VS Code extension bundles (#2929).** The
  Claude plugin's `guard.sh` and `nightgauge doctor` stop scanning
  `~/.vscode/extensions` and reading `extensions.json`; the signed per-user
  shim `~/.nightgauge/bin/nightgauge` is the machine-local path. If hooks
  report the binary missing, open a workspace with the extension so it links
  the shim, or put `nightgauge` on PATH. `doctor` now compares the resolved
  binary against the shim's target and no longer reports a bundle inventory.
- **`project add --bulk` applies `project.custom_fields` label mappings
  (#4079).** Each added issue gets the same label-to-field writes as
  single-issue mode. An issue whose write fails counts as failed and the verb
  exits non-zero, also under `--json`. `--json` adds `items[]` with each
  issue's result and `customFields`. To re-sync fields after relabelling,
  re-run `project add` (single or `--bulk`). Every add now clears each mapped
  field with no matching label, reported with `"cleared": true`, so a removed
  label no longer leaves a stale value. This overwrites manual board edits to
  mapped fields and costs one clear mutation per unlabeled mapped field.

- **The Claude Code plugin's skills tree must pass the bundle trust rule
  (#4008).** The marketplace clone under
  `~/.claude/plugins/marketplaces/nightgauge-plugins/skills` is now judged like
  the bundled tree: symlinks hop by hop, owner, shared-write on the tree, its
  container, its ancestors and its entries. A refused tree is not searched; `nightgauge skill
roots` and `skill render` print `plugin refused: <reason>`, the scheduler
  logs a warning, and `nightgauge doctor` names the refused path, the rule and
  a `chmod go-w` or `chown` fix.
- **The dashboard stops recomputing analytics on every pipeline event (#4001).**
  Token-usage and tool-call updates reuse the per-mode cost rollup, the
  budget-vs-actual stats and the cost-cap rows until the run history or the
  config changes, so the config file is no longer re-read once per stage on
  each event. Widgets whose data is unchanged are not re-rendered.

- The Claude plugin's version is now 1.29.8, because skill files changed after
  0.8.12 (the `add-to-project.sh` citation sweep, #3944). Without the bump,
  `check-plugin-version.sh` fails `main-build.yml` and pull-request CI, and
  installed plugins would not receive the change.

- **Core's epics get branches again: core leaves the merge queue (ADR-028,
  #4060).** A merge queue lands every pull request with one method, and the
  epic merge strategy needs two: each story squashes into `epic/<N>-*`, and
  the finished epic merges into `main` with a merge commit, keeping one
  commit per story. With core's `SQUASH` queue the scheduler skipped epic
  branches. `main` now requires pull requests to be up to date instead, and
  `lint.yml`'s three slowest self-tests run on every pull request, since no
  queue runs them before the merge.

### Fixed

- **The bin-dir guard denies a perl `-n`/`-p` loop that runs its input.** A program such as
  `perl -ne system`, backticks, `qx`, `exec` or `eval` executes each input line, so
  `printf 'cp x DIR/gh' | perl -ne system` wrote into the bin dir while its `-e` text named
  nothing. Such a loop is now denied in a command naming the bin dir or `NIGHTGAUGE_BIN`, or with
  redirected stdin, and its input files are read and judged as sed's executing inputs are.
  Read-only loops stay allowed (#4019).
- **A terminal CI failure now names a failing commit status.** When a required
  commit status such as `cla` failed, `ci wait` and `forge pr checks` reported
  FAILURE with no failing check, so pr-create had nothing to classify. The
  failure snapshot now reads check runs and commit statuses together (#4150).
- **`ci wait --required-only` now sees required commit statuses** (#3872). It
  read only check runs, so a required context published as a commit status,
  such as `cla`, was reported missing on every poll and the wait ran until its
  timeout. It now reads check runs and commit statuses together, as
  `ci checks-complete` does.
- **Headless trigger runs and serve's autonomous scheduler now share one slot
  pool (#3708).** Before, each side counted only its own runs, so together
  they could run up to twice the workspace's `max_concurrent`. Now a trigger
  waits while autonomous runs fill the workspace or its repository's cap, and
  the scheduler counts slots that triggers hold against its global and
  per-repo limits.

- **Pipeline telemetry events reach the platform again instead of being
  refused and retried forever.** The daemon posted analytics events to
  `POST /v1/analytics/events` as a `{run_id, issue_number, events: [...]}`
  batch, but the route takes one `{eventType, metadata}` event per request,
  so every post was refused with 422. Each refused batch went back into the
  buffer and was re-sent every 30 seconds, so the request rate grew for as
  long as the daemon ran. Events are now sent one per request in the route's
  shape, with the event time in `metadata.occurredAt`; 201 and 202 count as
  delivered, and a 4xx other than 429 drops the event with one log line
  instead of replaying it. A 429, 5xx or network error ends the flush, so a
  platform that is down or rate-limiting gets one request per tick, not one
  per buffered event.

- **A superseded platform health check no longer holds its IPC request open
  (#4135).** When a newer check replaces one still in flight, the extension
  now releases the older request and its timer at once instead of waiting for
  the backend to answer or the timeout to fire, and the abandoned check is
  never counted as a failure.

- **Activating a license while offline no longer says the key was refused
  (#4130).** When the platform cannot be reached or answers with a server
  error, Activate License now asks you to check your connection instead of
  calling the key invalid. "Not accepted" is shown only when the platform
  refuses the key.

- **A recheck after a credential change no longer returns a stale answer
  (#4131).** `OfflineManager.checkNow()` used to join a health check already
  in flight, which had read the old credential. It now starts a fresh check,
  and a superseded check's answer is never applied, even when it settles
  first. When
  the check falls back to a direct `/v1/health` request, the superseded
  request is now aborted instead of running to its 10-second timeout.

- **The merge queue enqueues a PR that mixes a WIP-preservation commit with
  real commits (#3124).** Under squash defaults other than PR_TITLE/PR_BODY,
  such a PR used to be refused; it is now collapsed to one commit titled with
  the PR title and carrying the real commits' messages, so it lands as
  `<title> (#N)` with no `Nightgauge-WIP` trailer. Forks, merge commits and
  histories over 250 commits are still refused, with the cause named.

- **Dashboard cost analytics load their calculators statically (#4087).** The
  per-mode cost rollup, the budget-vs-actual stats and the cost history import
  `CostSummaryCalculator` and `budgetEnforcer` at the top of the module instead
  of with a lazy `require()` inside `try/catch`. Under vitest the lazy form
  came back empty, and the `catch` hid it, so both cards could be blank in
  tests with no error.

- **A partial delivery's re-run starts from the base instead of conflicting
  (#4080).** When a run's branch still sits on the head of its merged PR, the
  pre-dispatch base refresh now resets it to `origin/<base>` and deletes the
  merged remote branch. Before, it merged the base into that head and stopped
  with a `[merge-conflict]`. A branch with later commits, uncommitted changes,
  an open PR or no PR is refreshed by merge as before. The scheduler and
  `nightgauge pr-stage refresh-base` share the rule.

- **Pipeline status changes fire board automations (#3965).**
  `nightgauge project move-status`, which pipeline stages use, now shares one
  status-write path with `sync-status`: it resolves the board from config and
  runs the status-change automation trigger after the write. `--json` adds
  `automation` and `projectNumber`.
- **Automation config and `run_script` targets come from the default branch
  (#3965).** The status verbs read `.nightgauge/config.yaml` from the same
  pinned `origin/<default-branch>` commit as the trigger scripts, and the
  `run_script` handler runs its target from that commit, refusing one that
  exists only on a branch. A branch can no longer run its own code with the
  operator's credentials. An automation edit takes effect once merged, a
  default branch without `.nightgauge/config.yaml` has no automations, and the
  legacy `.nightgauge/nightgauge.yaml` config fallback is gone. A `run_script`
  target runs as a temporary copy, with the checkout as its working directory.
- **The doc script-reference gate now checks every path-like `*.sh` citation
  (#3944).** `scripts/check-doc-script-refs.sh` used to check only `scripts/`
  and `docker/` paths, so citations such as `hooks/lib/add-to-project.sh`
  outlived their scripts. It now resolves any `dir/name.sh` token by the
  citing file's ancestors or a tracked-path suffix, skips Markdown fixtures
  under `testdata/` (a testdata README.md stays checked), and the stale hook-script citations it found are gone.
- **A billing rejection on a stored provider key pauses only that key's repositories (#3925).**
  When the failed stage ran on a key stored with `nightgauge auth provider set`, autonomous
  mode marks the key exhausted and pauses the repositories in its scope. Repositories on the
  default login or another key keep dispatching. A rejection on the default login still
  pauses the whole fleet.
- **Dependabot card action links follow the same web-URL rule as card bodies (#4072).**
  A `javascript:`, `data:`, relative or whitespace-bearing link is skipped in favour
  of the next valid one (PR, then alert, then advisory), or the card carries no link.
- **Dependabot cards write forge-supplied links only when they are web URLs (#3921).**
  An advisory or remediation-PR URL reaches an Action Center card body only when it
  is an absolute `http` or `https` URL on one line; a `javascript:`, `data:` or
  relative value is dropped and the rest of the card is unchanged.
  A URL whose path or query contains `_`, such as a repository named `my_repo`,
  is kept.
- **An epic no longer gets a branch its final merge cannot land (#4061).** The
  epic merge check now reads the default branch's `required_linear_history`,
  from a ruleset rule or classic branch protection. Such a branch refuses
  every merge commit, so the epic's stories land on it as squash commits
  instead of failing with `integration_merge_refused` after all the work.

- **A slow VirusTotal analysis no longer throws away the whole RC scan
  (#4064).** A file whose first analysis missed `VT_ANALYSIS_TIMEOUT` stopped
  `vt-scan.sh` at once, and the only recourse was a full re-scan. Now each
  file's deadline counts from its own submission, the other files are still
  judged, and the run ends exit 2 with status `analysis-pending`, listing each
  such file under `analysis_pending`. Re-judge it by lookup with
  `-f rejudge-run=<run id>`: a file whose report has landed is judged by every
  rule, and one still pending is carried forward with nothing resubmitted. No
  finding is waived and nothing pending counts as clean.

- **The OpenCode installer pin follows upstream's reviewed change (#4057).**
  `https://opencode.ai/v2/install` now serves upstream commit `f2a31d5`
  ("explain unsupported CPUs instead of a bare Illegal instruction"), which
  only adds a CPU-feature check that prints a message and exits. It adds no
  network, download or write. The pin moves from `64b7f16c` to `d29b6c2d`;
  until then the checksum guard failed every gate and merge-queue run.
- **Attention sync splits its upload by size, not only by count.** The
  platform refuses a body over 1 MiB, and a sweep of up to 500 cards could
  exceed it: a store of 732 cards (the largest 113 KB) failed every 30-second
  sweep with 413, so no card reached the dashboard mirror. Each body now stays
  under 768 KiB, and a card too large for any body is left out and logged
  instead of failing the rest.
- The extension README, the VS Code guide and `docs/PLATFORM_SMOKE.md` no
  longer say that signing in, the reachability check and license activation
  work against the hosted service, or that the smoke test's anonymous tier
  passes. Hosted accounts are by invitation, and the hosted API answers only
  requests that carry a Nightgauge credential; the clients catch up in #4049.

- The publication-boundary self-test plants a seven-digit issue number as its
  never-issued reference. The old number, 4072, had fallen inside the guard's ceiling (the
  high-water mark plus the slack window), so two self-tests stopped testing
  anything and the merge queue rejected every pull request (#4053).
- The bin-dir guard's sed model now matches POSIX leftmost-longest, as sed
  does, instead of Go's leftmost-first. It no longer evaluates a sed command
  whose regex stacks quantifiers (`a*?`, `a+?`, `a{2}?`, `a**`), whose BRE or
  ERE reading cannot be modelled, or whose replacement reads a group that sed
  and Go could split differently; an executing script that relies on one is
  denied (#4040, #4047).
- The bin-dir guard now judges an executing `sed` script on the command each input line
  completes: `sed 's/^/cp x $HO/e' f`, with `f` holding `ME/bin/gh`, is denied as `sed e`,
  as is the same split run by a bare `e` or a `-f` script. It models the pattern space from
  every input line; a command whose inputs pass one shared bound is denied as too large to
  model (#4037).
- The bin-dir guard now checks what an executing inline `sed` script actually runs: it models
  the pattern space through earlier `s`, `y`, `z` and `a`/`i`/`c` commands for a bare `e` and
  an `s///e`, joins `-e` scripts and `-f` files in argument order as sed does, decodes `e` command text and reads its `e\`
  continuation, and decodes `\o`, `\d`, `\c` and `\U`/`\L`/`\u`/`\l`/`\E` escapes. An
  executing script after a command the model cannot evaluate is denied (#4034, #4047).

### Security

- **`@vscode/vsce` now resolves a patched `minimatch` (#3808).** vsce 4.1.1 pins
  `minimatch` `^10.2.6`, inside GHSA-c859-jr93-m5j4 (`>=7.4.0 <=11.0.7`), so the
  root `package.json` carries a scoped override, `"@vscode/vsce": { "minimatch": "^11.0.10" }`.
  The floor is 11.0.10 rather than 11.0.8 because GHSA-3924-r96c-gp9w also covers
  11.0.6 through 11.0.9. Every copy of `minimatch` in the tree is now 11.0.13, and the
  packaged VSIX file list is unchanged. `npm ls` marks the overridden copy `invalid`
  against vsce's declared range. That is how npm reports an override, not a broken
  tree. Remove the override once a `@vscode/vsce` release accepts `minimatch` `>=11.0.10`.
- **The bin-dir guard now denies every executing sed script it cannot
  evaluate (#4047).** A `sed -f` script the guard can read, alone or joined
  with other `-f` files and `-e` scripts in argument order, is judged as the
  same inline script is, including the command and cwd rules. An `e` or `s///e` that
  follows a command the model does not evaluate (`h`, `H`, `g`, `G`, `x`,
  `n`, `N`, `b` and the like) is denied whatever the script names, since the
  hold space can assemble a bin-dir path from fragments. Under `-z`,
  `--null-data` or `--zero-terminated`, input files are split on NUL, so a
  record that `s/\n//` joins is judged whole.
- Build with Go 1.27.5, which fixes GO-2026-7052 (excessive CPU use in
  `net/http/httputil`'s `ReverseProxy` when forwarding many trailers, reached
  through the standard library's HTTP/2 code). `go.mod`'s `go` directive and
  the README's Go minimum are now 1.27.5; a source build needs Go 1.27.5 or
  later (#4051).
- Upgrade `protobufjs` (via `@google/genai`) to 7.6.6, fixing two moderate advisories:
  unbounded recursion in `Any.fromObject` and decoding across message boundaries.

## [0.8.12] - 2026-12-09

### Added

- A weekly `VS Code pin drift` workflow (also manually dispatchable, never on pull requests)
  fails when the host smoke tier's pinned VS Code version is behind the latest stable
  release, naming both versions, and fails visibly when the lookup cannot run. Run it locally
  with `npm run -w packages/nightgauge check:vscode-drift` (#3912).

### Changed

- Docs now cite only scripts that exist: `CONTRIBUTING.md`, `docs/TESTING.md`,
  `docs/RELEASE_CHECKLIST.md`, `docs/CONFIGURATION.md` (log cleanup is
  `nightgauge logs prune`), `docs/SUB_ISSUES.md` and the repo-init skill
  (`nightgauge issue link-sub`) were corrected. `scripts/check-doc-script-refs.sh` now
  fails the local gate and CI when a Markdown file cites a missing `scripts/` or `docker/`
  path.
- Install and first-run steps now live only in the README Quick Start, which gained the
  `AGENTS.md` template, the Cursor rules and a `/nightgauge:smart-setup` first check;
  `docs/GETTING_STARTED.md` links to them instead of repeating them, and a docs check keeps
  install commands out of it.
- The Claude plugin's version is now 1.29.7, because the repo-init skill's
  summary-and-migration include changed after 0.8.11 (#3780). Without the bump,
  `check-plugin-version.sh` fails `main-build.yml`, pull-request CI and every
  0.8.12 release candidate, and installed plugins would not receive the change.

### Fixed

- The bin-dir guard now denies an unresolved `sed` script or `perl -e` program run from a
  cwd inside the bin dir, and reads the input of an executing `sed` script (`e`, `s///e`):
  an input file naming the bin dir or `NIGHTGAUGE_BIN`, one with a line the guard denies, one
  over 4096 lines, or one that cannot be read or resolved is denied, and stdin follows the
  rule for a program read from stdin (#4021).
- The bin-dir guard no longer misses sed commands after a letter delimiter: an
  `s///w` flag or a `w` after a `\cREc` address (`sed 'sxaxbxw DIR/gh'`) is
  checked against the bin dir, and the fallback sed rules catch an `e` command
  or `s///e` flag after a letter delimiter (#4020).
- The `internal/execution` race test run no longer bzip2-decodes the 9 MB OpenCode models
  catalog on every OpenCode stage it dispatches, and its `MergedPRLookup` wiring guard walks
  the tree once, parsing only files that name a watched type: about 297s down to 180s
  locally, without raising `-timeout` (#4023).
- A criterion asking that "no `X` ... remains" (with or without a file path) is now judged
  as a removal, not a preservation, including the "Ensure no", "Verify that no" and "so that
  no" forms and a noun list such as "no `X` call or wrapper remains", so a changed line
  containing `X` cannot mark it unmet and overrule feature-validate's `met` in the PR body and the partial-delivery remainder.
  Other clauses in the same criterion keep their preservation check (#4004).
- The OpenCode bin-dir guard now fails closed on the Tcl interpreters `tclsh` and `wish`
  (versioned names such as `tclsh8.6` included) and `expect`, at runtime and in the OpenCode
  permission map. A Tcl one-liner whose command names the bin dir or derives from
  `NIGHTGAUGE_BIN`, or reads its program from stdin there, is denied, as python and node
  already were (#3885).
- The OpenCode bin-dir guard now denies sed's `e` command and the `s///e` flag in inline
  scripts (`-e`, `--expression`, or the script operand) when the command names the bin dir
  or `NIGHTGAUGE_BIN`, or runs from a directory inside the bin dir. Before, only `sed -f`
  script files were checked, so `sed '1e cp x <bin dir>/gh' f` and
  `echo "cp x <bin dir>/gh" | sed e` ran (#3885).
- The bin-dir guard now checks the shell text an executing sed script runs, inline or from
  `sed -f`: the `e` command's text and the `s///e` replacement, with sed's escapes (`\/`,
  `\xHH`) decoded, go through the same shell evaluation as `sh -c`, so a bin-dir path spelled
  with escapes, `$HOME`, `~` or split quotes is denied. `perl -e` now also denies a program argument derived from
  `NIGHTGAUGE_BIN`, so `perl -e '…$ARGV[0]…' "$(dirname "$NIGHTGAUGE_BIN")"` is denied, as
  ruby and node already were (#3885).
- The Action Center's `journal.jsonl` no longer grows forever. The 30-day terminal-card prune
  now also drops journal lines for requests whose card is gone and that are older than the
  30-day retention window; lines for open or retained requests are kept. The prune itself now
  runs at most once an hour instead of on every ~30-second scheduler scan.
- `nightgauge pr merge` now holds a queued PR whose issue is closed during the merge-queue
  wait while the PR body still closes it, as the pipeline's pr-merge stage does. The merge
  exits non-zero with `held: true` and `hold_reason: "issue-closed"`, the PR is dequeued and
  its branch kept. A failed issue or PR read never holds the merge. The check reads the
  repository named by `--repo`, not the one the working directory points at (#3840).
- The acceptance-criteria diff verifier now caps `git diff --text` output at 1 MiB and
  reports an oversize diff as unreadable instead of buffering it whole, so a committed
  large binary can no longer exhaust memory (#3813).
- `nightgauge doctor` and `nightgauge skill roots` now say why a skills tree beside the binary
  was refused: the rule, the exact path it judged, and a `chmod go-w` or `chown` fix, instead
  of a generic "cannot locate SKILL.md". The trust check now also judges every symlink hop,
  the directory holding the tree, its ancestors (a sticky directory such as `/tmp` is allowed)
  and every entry inside the tree that is not a symlink (#3790).
- Health analysis no longer runs `gh issue view` through a shell: issue numbers from the
  recommendation history reach `gh` only as a positive integer argument, and a failed lookup
  is captured instead of printing `gh`'s error to the terminal (#3968).
- The dashboard loads while a pipeline run is active. Phase and slot events used to re-render
  the whole page each time, faster than a busy window could load it, so the page never
  finished loading (#3975 saw 53 reloads). Run events now update the page in place, the
  project board included, and so does the data the dashboard loads in the background when it
  opens (health, model routing, cost, platform quota, discovery): opening it renders the page
  once. The Analytics section no longer shows a second Analytics header after an update, and
  the discovery refresh button works. No render replaces a page that has not reported in yet, except
  one forced render if the page stays silent for 5 seconds. The #3975 panel replacement is
  removed. The VS Code host smoke checks on every run that the dashboard
  loads after a single render, and the demo host smoke names a missing load report with the
  time of the last render. (#3984)
- The `opencode-integration` CI job runs again: the OpenCode installer pin now matches the
  reviewed `https://opencode.ai/v2/install` (sha256 `64b7f16c…e255`) after upstream
  `anomalyco/opencode` `da234d3560`, which makes the installer honour `NPM_CONFIG_REGISTRY` and
  adds curl connect timeouts. The grok installer pin moves to the reviewed
  `https://x.ai/cli/install.sh` (sha256 `1ae5b99d…8619`), which still downloads only from
  `x.ai/cli` and its Google Cloud Storage fallback. The checksum gate still refuses any unpinned
  installer. (#3976)
- `nightgauge project sync-status` runs the automation trigger, dispatch and handler scripts
  from `origin/<default-branch>`'s tree instead of the checked-out branch, so a branch can no
  longer change those scripts (`.nightgauge/config.yaml` and `run_script` targets are still
  read from the checkout); without that ref the trigger is skipped with a
  warning. The trigger now calls the running binary through `NIGHTGAUGE_BIN`, so automations
  dispatch when the extension's bundled binary is not on `PATH` (#3966).
- An automation trigger skipped by `nightgauge project sync-status` now warns with git's own
  reason instead of silently reading a git failure as "no automations". Handler paths with spaces
  or newlines work, and a symlinked or submodule script skips the trigger with a warning. (#3966)
- `scripts/automation-trigger.sh` expands template placeholders inside the action's string
  values instead of its JSON text, so an issue title, label or assignee containing quotes can no
  longer rewrite the action (its `type` or other keys) handed to `automation-dispatch.sh`. A
  failed expansion now exits 3. (#3967)
- Status-change automations fire again: `nightgauge project sync-status` runs
  `scripts/automation-trigger.sh` after writing the Status, reports a trigger failure as a
  warning without undoing the write, and adds `automation` to `--json`. The trigger script
  now exits 0 when no trigger matches, and the audit log is written one JSON object per
  line. The trigger runs only when the checkout's `origin` is the target repository's forge
  remote; a local-path or `file://` origin skips it (#3959).
- Health-finding epics are now added to the project board with `nightgauge project add`, like
  their sub-issues; an epic that was created but not added carries `projectAddError` on its
  `EpicGroup` (#3950).
- Health issue creation passes titles, bodies, labels and duplicate-search terms to `gh` as
  argv arrays instead of shell strings, so finding text can no longer be parsed by a shell and
  multi-line issue bodies keep their newlines (#3949).
- Health-finding issue creation now says why an issue is missing instead of silently
  returning no issue number: each generated issue carries `error` (not created, with the
  failing command's stderr) or `projectAddError` (created but not on the board), and an epic
  that could not be created carries `epicError`. A relative `NIGHTGAUGE_BIN` is reported the
  same way (#3939).
- Health findings now create sub-issues with `nightgauge issue create-sub` and add issues to
  the project board with `nightgauge project add`. Both steps previously failed silently
  against deleted hook scripts, so no sub-issue was created and no issue reached the board.
  `FindingToIssueConfig.hooksDir` is removed.

- The doc script-reference check now resolves `scripts/` and `docker/` citations against
  the files git tracks, not the working tree, so a citation of an untracked or gitignored
  file fails locally as it does in CI's clean checkout (#3936).
- The README Linux install recipe no longer says the release archive carries `skills/`, and
  the install-docs check now fails when the README's Claude Code, Go or Node.js minimum drifts
  from the Claude Code manifest, `go.mod` or `.nvmrc`, or when the recipe's archive glob stops
  matching the name `.goreleaser.yml` renders (#3778).
- The first stage a model provider rejects for billing now pauses dispatch across the whole
  fleet, naming the provider and the issue, instead of starting and parking every other issue
  on the same account in turn. Runs already in flight finish. Resume dispatch from the Action
  Center card or with `nightgauge autonomous resume` (#3769).
- `nightgauge doctor` now records, from captured CLI evidence, why gemini, copilot, grok and
  opencode get no login check: none has a status command whose exit code tracks login state.
  The gemini and copilot evidence comes from the real CLIs (gemini 0.72.0, Copilot CLI 1.0.121).
  A test fails if a CLI adapter has neither a login check nor a recorded reason (#3767).
- Dependabot alert and stale-remediation card bodies now escape forge-supplied
  package names, advisory IDs, CVE IDs and version ranges, so a hostile value can no longer
  render as a link, emphasis or HTML (#3744).
- Dependabot alert and stale-remediation card bodies now also escape the
  forge-supplied severity, which reached the body raw (#3918).

## [0.8.11] - 2026-12-06

### Added

- The learning-effectiveness health dimension now reports five-bucket size
  accuracy (`size5Accuracy`, `size5Pairs`) from the `predictedSize5`/`actualSize5`
  outcome pair beside the three-bucket one. It is reported, not scored, so the
  dimension score is unchanged, and it is absent when there is no complete
  successful pair (#3715).
- A keychain-stored provider API key now reaches stages the VS Code extension
  runs, not just Go-direct runs, under the same scope, spend cap and expiry. The key
  is handed over through a one-shot private file. It never appears in an IPC
  message or a log. A stage that does not receive it books no spend to the key.
- `nightgauge doctor --adapters` reports which credential each adapter's runs use — the
  provider variable, the keychain-stored key (by fingerprint) or the subscription login — and,
  for a stored key, its scope, spend against `budget_usd`, expiry and `on_exhausted` mode. It
  warns when the key passes 80% of its budget, expires within three days, or is already
  expired or exhausted. Plain `doctor` still never reads the keychain.
- A keychain-stored provider API key is now used by runs, bounded by a machine-tier scope at
  `provider.anthropic.api_key`: `use_for.repos`, a `budget_usd` cap, an `expires` date and
  `on_exhausted: fallback|halt`. Each keyed stage's cost is recorded per key fingerprint in a
  ledger that survives restarts; a capped, expired or billing-rejected key falls back to the
  subscription login (recorded as `provider_auth` on the run) or halts the scoped repositories
  with an attention card. A key in `ANTHROPIC_API_KEY` behaves as before (#3852).
- `nightgauge auth provider set|status|clear anthropic` stores a model-provider API
  key in the OS keychain (account `provider.anthropic.api_key`), read from stdin, with
  `ANTHROPIC_API_KEY` taking precedence; `status` shows only the source and a fingerprint,
  `set` refuses on a CI host, and there is no file fallback. A repository config file may no
  longer carry `provider.*.api_key` in plaintext. Storing a key does not yet change how runs
  authenticate (#3851).
- `nightgauge pr merge` now re-checks the pipeline review while the PR waits
  in a merge queue, with the orchestrator's own re-check: a hold finding (including
  one already on the PR) dequeues the PR, keeps its branch, prints `held` and `hold_reason`
  in `--json`, and exits non-zero instead of merging it unread (#3482).
- A red scheduled or manually dispatched `claude-skills-live` canary run now files,
  or comments on, a `canary: claude-skills-live <version> drift` issue, keyed on
  the pinned Claude Code version (or `unknown` when the pin cannot be read),
  instead of failing silently in the Actions tab (#3442).
- `nightgauge doctor` now reports a stranded fork ref (NGD052) whose issue is
  still open once its pinned commit is 30 days old, with manual remedies only;
  younger open refs are still only counted, and none is ever pruned (#3438).

### Changed

- The extension's host smoke tier now runs a pinned VS Code build (1.149.0)
  and logs the version at startup, so a new VS Code release can no longer turn
  `main` red on its own. Bump it deliberately; see `docs/TESTING.md`.
- The read-only `pipeline-researcher` agent now gets only read `gh` verbs (`issue view`,
  `issue list`, `pr view`, `pr list`, `pr diff`) instead of `Bash(gh *)`, so it can no longer
  edit, comment on, close or merge issues and PRs, or POST through `gh api`; a test fails if
  any read-only agent's grant admits a `gh` write verb (#3588).
- `scripts/validate-skill-metadata.sh` rule 7 now also rejects a `context: fork` into an
  agent whose `tools:` allowlist omits Edit or Write while the skill's `allowed-tools`
  lists that tool; an unparseable `tools:` list is an error (#3571).
- The extension's queue now fills a freed slot after every failure it does not
  halt on (a parked or not-pipeline-actionable issue, an environmental, overload,
  network, stall or host-sleep failure, an approval pause, a phantom failure), not
  only after a partial-delivery no-op, so a queue at concurrency 1 keeps moving.
  While queued items wait on the same open blockers, the blocker poll backs off from
  30 seconds to at most 5 minutes, and returns to 30 seconds when the blocker set
  changes or a slot frees; a blocker closed meanwhile is still noticed within one
  poll at the current delay (#3518).
- The daemon prunes attention cards 30 days after they were resolved, expired or
  auto-resolved, keeping the newest resolved and expired card per condition;
  `attention list --all` no longer shows older history (#3494).
- A failing legacy attention-store migration is retried on a backoff (1 minute
  to 1 hour), not on every open (#3494).
- The Claude plugin's version is now 1.29.6, because the pr-create skill's
  security-and-scope include changed after 0.8.10 (#3828). Without the bump,
  `check-plugin-version.sh` fails `main-build.yml`, pull-request CI and every
  0.8.11 release candidate, and installed plugins would not receive the change.

### Fixed

- Attention card bodies render failure details and reasons as literal text.
  Stage errors, branch-fork details, trust refusals, halt reasons and other
  pipeline-built detail strings quote git and forge output, so a newline, link
  or bare URL in them no longer renders as Markdown structure (#3743).
- A concurrent slot whose start failed is re-enqueued under its own
  repository, requested adapter and model, and open pull request; before, the
  retry ran the same issue number in the default repository. The
  worktree-failure log now records git's exit code, signal and last stderr
  lines instead of checkout progress (#3907).
- The local gate's `machine state untouched by the run` check no longer fails
  when a live `nightgauge serve` prunes terminal attention cards during the run.
  `PruneTerminal` records each card it removes in the store's `.pruned-cards`
  ledger, and the check excuses only a card named there at or after the gate's
  start; it no longer judges by file age, which a card rewritten after it ended
  defeated. Any other removal still fails (#3891, #3903).

- The CLA gate posts the required `cla` status again on same-repository pull requests. GitHub
  now blocks `pull_request_target` in public repositories, so `cla.yml` runs on `pull_request`;
  fork pull requests get `cla` when someone comments on the pull request (#3899).
- An OpenCode stage whose bin dir sits under a path holding `python` (for
  example `/home/pythondev/...`) can run its own binary again. The python
  bin-dir deny now needs a space before the bin-dir path, as the other
  interpreters' denies do since #3890 (#3613).
- The OpenCode bin-dir guard now reads `sed -f`/`--file` script files and
  refuses one whose `w`/`W` command or `s///w` flag writes into the bin
  directory, or that names the bin directory or `NIGHTGAUGE_BIN`. It also
  refuses a missing, unreadable or unresolvable script file when the command
  names the bin directory. A perl or sed script file that an earlier command in the
  same shell command writes or extracts into is refused as a TOCTOU risk, and so
  is any such script that follows a write whose destination the guard cannot
  resolve (#3893).
- The OpenCode cost and retry watchdog tests time a stage from the SIGTERM it
  receives to `RunStage` returning, instead of timing the whole call, so a
  loaded CI runner's setup time no longer fails them while a stage that ignores
  the SIGTERM still does (#3844).
- OpenCode now denies, before the command runs, an interpreter command that names
  the bin directory: `ruby`, `node` (including `nodejs` and versioned names such as
  `node22`), `php`, `bun`, `deno`, `lua`/`luajit`, `awk` and its variants, and
  `osascript`, alongside python, within the config's size budget. Accepted as
  fail-safe: a command where a word merely containing one of those names precedes
  the bin directory (`ls node_modules <bin-dir>`) is refused too, as is a write
  verb plus one character alone on a line (`cpp`) (#3890).
- The OpenCode bin-dir guard closes more bypasses: chained `tar -C`
  directories are composed as tar resolves them; `TAR_OPTIONS`, `UNZIP` and
  `UNZIPOPT` are read as options; zip members with backslashes are checked as
  unzip extracts them; a `tar -P` or `unzip -:` extract in a compound command
  is refused, since another command could rewrite the archive after the
  check; perl programs from stdin, a script file, `PERL5OPT` or `PERL5DB` are
  checked like `-e` text; and any interpreter reading its program from stdin
  is refused when the command names the bin directory (#3883).

- The OpenCode bin-dir guard now models persisted go settings: `go env -w`
  and `-u` writing the GOENV file, `go env -w GOENV=`/`GOFLAGS=-o=`, a GOENV
  pointing into the bin directory, and GOBIN, GOPATH or GOFLAGS read from the
  GOENV file by a later `go install` or `go build`. A go command fails closed
  when the same script writes its GOENV file, by any write or by `go env -w`
  or `-u`. Versioned `node22` and
  `nodejs20`, `bun`, `deno`, `lua`, `awk` and `osascript` now fail closed like
  the other interpreters. OpenCode's static shell denies now refuse any
  `GO*=` assignment in a command that names the bin directory after it.

- The OpenCode bin-dir guard now refuses more writes into the stage binary's
  directory: an in-place `i` deep in a perl or sed cluster (`perl -0777pi`,
  `sed -nrsuEi`), abbreviated long options (`sed --in`, `tar --ab`,
  `tar --ext`, `tar --ge`), `go install` with `GOBIN`, `GOPATH` or the
  default `$HOME/go/bin`, `go env -w GOBIN=…`/`GOPATH=…`, `-o` in
  `GOFLAGS`, `go -C DIR build`, and any `perl -e`, `ruby -e`, `node -e` or
  `php -r` program naming that directory. Prefix assignments
  (`GOBIN=DIR go install`, `env GOBIN=DIR …`) now reach the command they
  prefix. To keep the OpenCode config under its size limit, the OpenCode
  permission globs add only the long perl/sed clusters, `sed --in`,
  `tar --ab`, `go -C` and `GOBIN=`, and drop the glob for a sed or perl `i`
  glued to a suffix past the third cluster letter (`sed -nrEi.bak`); every
  other form above is refused by the runtime gate. (#3878, #3879)
- The OpenCode bin-dir guard now refuses four more ways to write a file next to
  the stage's `nightgauge` binary: sed's `w` command and `s///w` flag, a `perl -e`
  program that calls `open`, a `tar -P` / `--absolute-names` extract and an `unzip -:`
  extract. The runtime gate reads the archive's member names and refuses an archive
  it cannot read (stdin, xz or zstd, a link member, `--ignore-zeros`, over 10,000
  members or 256 MiB). (#3877)
- OpenCode stages now refuse `sed -i`, `perl -pi`, `tar -C`, `unzip -d`, `go build -o` and
  any python command that names `NIGHTGAUGE_BIN`'s directory. Read-only uses such as
  `sed -n p` and `tar -tf`, and writes elsewhere, stay allowed (#3613).
- **A commit-contract halt after feature-validate no longer reads
  `unclassified`** (#3593). When validate passed but the branch had no commit
  ahead of base and the implementation was gone, or the orchestrator's backstop
  commit failed, the halt set no terminal kind. It now records
  `subagent_crash`, the kind Go's classifier gives the same message.

- `npm test`, `npm run test:skills` and CI now run skill specs kept in
  `skills/<skill>/__tests__/`, so the product-audit specs are no longer skipped.
- Stopping autonomous mode while it is still starting up now takes effect at once, instead of
  waiting for orphan recovery and the initial board scan to finish (#3864).
- Skill specs under `skills/<skill>/tests/` now run in `npm test` and CI (`npm run test:skills`,
  config `scripts/vitest.skills.config.mts`). Two pattern-mining assertions that had drifted
  from the permissive pattern schema were corrected.
- The machine-tier `provider.<name>.api_key` scope is now visible: `nightgauge config show`
  prints it (with `on_exhausted` defaulted) instead of omitting or redacting it, `--key
provider.anthropic.api_key` resolves, `--tier-audit` classifies it as machine-tier, and the
  plain-text `doctor --adapters` report on a terminal (and under `--fix`) prints each adapter's
  `auth:` and stored-key `budget:` lines. A pasted key at that path stays redacted.

- The adapter canary accepts the grok CLI installer again: the manifest pins the
  installer's current reviewed sha256 (#3833).

- A secret-scan stop no longer clears when the working tree edits scanner
  config: an uncommitted, untracked, gitignored, index-hidden or differently
  cased `.gitleaks.toml` or `.gitleaksignore` now keeps the stop, as a
  committed change already did (#3431).
- The gitleaks scan in the pre-push gate and the pr-create secret-stop rescan
  can no longer be blinded by the branch's own repository: a `-diff` or
  `binary` attribute, a textconv driver or forced diff colour no longer hides
  added lines. The scan, and the pre-push grep fallback, now pass
  `--no-color --text --no-textconv --no-ext-diff` to git, so binary files are
  scanned as text too (#3828).

## [0.8.10] - 2026-12-01

### Added

- The queue tree and the dashboard's Up next list now show items the scheduler
  dropped (#3291): a circle-slash icon, the drop reason in the description and
  tooltip, a dimmed card with a "Dropped" chip, and a separate dropped count in
  the Pipeline Slots header. Previously a dropped item looked pending.
- A stable release cut behind `main` no longer leaves `main` red on the
  plugin version: after publishing, the release opens (or refreshes) a pull
  request that bumps the Claude plugin's patch version and records the plugin
  changes merged since the tag. It needs the `PLUGIN_BUMP_PR_TOKEN` secret,
  and it never fails a release (#3738).
- The autonomous status panel now shows whether the scheduler holds its macOS sleep assertion
  (caffeinate pid), or why not (#3156).

### Changed

- A failed VS Code host smoke job in CI now uploads its whole kept scratch
  directory, not only transcripts and demo events, as
  `vscode-host-scratch-attempt-<n>` (kept 7 days), so a merge-group failure
  can be diagnosed from the run's artifacts. A passing run uploads nothing (#3281).
- **Concurrent-dispatch slot worktrees now install dependencies.** A slot
  worktree used to start without `node_modules`, so format, lint, tests and the
  gate failed or the agent spent turns installing. The install uses `npm ci`
  when a `package-lock.json` exists, so it never rewrites the lockfile. A failed
  install stays non-fatal, and its warning names the command to run and the
  worktree path (#3804).

- `npm run build` no longer rewrites `packages/nightgauge/package.json` when its generated contributions are already in sync with the manifest; `generate:contributions` writes the file only when they differ (#3150).
- The Claude plugin's version is now 1.29.5, because the feature-validate skill changed after 0.8.9: it now judges jest and pytest named tests from the gate log, not only Go test lines (#2963). Without the bump, `check-plugin-version.sh` fails `main-build.yml`, pull-request CI and every 0.8.10 release candidate, and installed plugins would not receive the change.
- **`nightgauge doctor` no longer blocks a repository with no board linked**
  (#3760). NGD011 is now a warning when `project.number` is unset, so doctor
  exits 1 and skill preflights continue, matching the README: single issues
  run without a board, and only the autonomous scheduler needs one. A project
  number with no owner is still a blocker. `docs/PROJECT_SETUP.md` now opens
  with "Set up a board for your repository": `gh project create` and
  `gh project link`, then `nightgauge project ensure-fields`,
  `nightgauge label ensure` and `nightgauge config init --project`, for user-
  and organization-owned repositories. The setup docs no longer link scripts
  that do not exist (`init-nightgauge-config.sh`,
  `validate-project-config.sh`, `add-to-project.sh`).

- The README now carries the one terminal quick start, for macOS and Linux:
  a single prerequisites table with minimum versions and install commands, a
  Linux release-tarball install, the `repo` and `project` token scopes with
  `gh auth refresh -h github.com -s project`, the rule for which issues are
  picked up, and a link to the issue format. `docs/NIGHTGAUGE_SDLC.md` and
  `docs/ISSUE_TO_PR_WORKFLOW.md` link to it instead of repeating it (#3759).

### Fixed

- **The pr-create criteria check reads `-diff` files as text** (#3811). A path
  marked `-diff` or `binary` in `.gitattributes`, such as `package-lock.json`,
  or a file git detects as binary, used to reach the check with no lines, so
  every criterion about its contents was booked unmet. Both diff collectors
  now pass `--text`.

- **A merge-queue wait no longer books a landed merge as failed, and it stops
  for a closed issue** (#3253). When the PR leaves the queue without failed
  checks but its merge-group commit is already on the base branch, pr-merge
  books the merge, even while GitHub still reports the PR as open. It waits up
  to five minutes for the PR to read merged first. The run then takes the
  normal merged path, closing the issue or recording partial delivery and
  rolling up the board: the scheduler accepts a PR that still reads open only
  after its own check finds the merge-group commit on the base branch. A PR
  whose issue is closed while it is queued, including one resumed mid-queue,
  is dequeued and refused as `issue-closed` when its body still closes the
  issue.

- **An RC whose first-sight `!ml` re-check did not finish is re-judged by
  lookup instead of failing forever** (#3803). `vt-scan.sh` now ends such a
  scan with status `ml-recheck-pending` and records each outstanding file.
  `gh workflow run staging.yml --ref vX.Y.Z-rc.N -f rejudge-run=<run id>`
  scans that run's artifacts again without rebuilding, in at most 60 minutes:
  it checks the file set before any VirusTotal request, sends no new
  reanalysis for the recorded files, and judges their current reports. A file
  whose re-check has not landed 24 hours after its first submission
  (`VT_ML_RECHECK_DEADLINE`) fails as `ml-recheck-expired`. Only a clean re-judge records the RC as releasable.

- **The main build starts again** (#3803). The lookup re-judge gave
  `staging.yml`'s scan job `actions: read`, which `main-build.yml` did not
  grant when calling it, so every main build failed at startup with no jobs.
  The caller now grants it, and `test-release-channel-wiring.sh` checks that
  `main-build.yml` grants every permission a `staging.yml` job asks for.

- **`nightgauge format run` names a missing formatter** (#3214). In a worktree
  without `node_modules`, it now reports `formatter "prettier" is not installed`
  and the `npm ci` remedy instead of a bare `exit status 127`; a formatter that
  ran and failed reports `npm run format failed` with its output.

- **A merge-queue removal in an unnamed workflow step is recognised as the
  repository's own check** (#3205). The step is matched by its job and its
  position in the job, so a command GitHub renders differently from the YAML
  (an evaluated `${{ }}` expression) no longer falls through as unrecognised.
- **OpenCode session hooks get the same 15-second spawn bound as the gates**
  (#3169). Under heavy load, compaction context re-injection and skill-usage
  telemetry could time out at 5 seconds and silently drop.
- **Release archives no longer carry `skills/`** (#3798). VirusTotal's script
  analysis flagged the rc.11 tarballs that did, so the tarballs and Homebrew
  cask go back to resolving stage skills from the Claude Code plugin, as
  through 0.8.9. The release now fails if any archive ships a `skills/` path.

- A terminal install (release tarball, `go install`, Claude Code plugin) no
  longer leaves `nightgauge doctor` blocked on NGD002 with no way forward. The
  binary now also searches the Claude Code plugin's marketplace clone,
  `~/.claude/plugins/marketplaces/nightgauge-plugins/skills` (under
  `$CLAUDE_CONFIG_DIR` when set), after every other skills root. The NGD002 fix
  and the missing-skill error now name the `claude plugin` install commands and
  `export NIGHTGAUGE_SKILLS_ROOT=<dir>`. A pipeline run freezes the plugin's
  skills at its first stage, so a `#stable` update mid-run cannot change what
  later stages of that run execute.
- A transient GitHub 5xx or network error while installing syft no longer
  fails a release or RC build: the download is retried with backoff and
  verified against a pinned sha256, and a persistent failure still fails the
  job with the download error in the log (#3668).
- A stage the model provider rejects for billing (Anthropic's `Credit balance
is too low` / `billing_error`) is now recorded as `provider_billing` instead
  of a crash with "no terminal result envelope". The issue parks without a
  retry or a lifetime-failure charge, and an Action Center card carries the
  provider's message and the fix: add credit or switch authentication (#3761).
- A plain `nightgauge doctor` now warns (NGD106) when the default agent CLI is
  installed but not logged in, instead of reporting the agent ready. It asks
  the CLI's own free login check (`claude auth status`, `codex login status`)
  and spends no model request.
- `nightgauge config init --detect` now looks up whether the repository owner is
  a user or an organization and writes the matching `owner_type`, instead of
  always writing `org`. When the type cannot be determined (no token, offline,
  `--no-fetch`) it fails, writes nothing, and asks for `--owner-type user` or
  `--owner-type org` (#3757).
- `nightgauge doctor` no longer tells you to run `nightgauge repo-init`, a
  command that does not exist. NGD010 and NGD011 now give manual steps naming
  `nightgauge config init --detect` and
  `nightgauge config init --owner <owner> --project N --force`, and
  `doctor --fix` no longer reports them `blocked`. NGD027 and NGD028 no longer
  name the missing `nightgauge learn report` (#3756).

- The release's registry listing checks now wait up to 40 minutes instead of 10,
  so a slow VS Code Marketplace index no longer fails a good release as it did
  on v0.8.6 (run 44222972808) and v0.8.7 (run 45287662192). The Open VSX check
  now runs even when the Marketplace check fails (#3548).
- A stage that slept past the host-sleep threshold and then wrote no output is
  now booked `host_slept` before model escalation, instead of first spending an
  escalated retry on a failure that sleep already explains (#3157).
- `scripts/ci-local.sh` now names a heavy-step slot-wait timeout as INFRASTRUCTURE in its
  summary: the over-budget step is listed, the pass verdict is qualified instead of "All
  CI-parity checks passed.", and a failure of that step is classified as an infrastructure
  error (#3155).
- A workspace throttle read that fails, for example while the platform restarts, is now retried
  with capped backoff (2 s, 5 s, 15 s, then every 60 s) instead of waiting for the next token
  refresh, so a throttle set or cleared in that window is no longer missed (#3149).
- A rewind after the merge queue reworded a sole WIP commit no longer puts the WIP commit back into the PR branch. Self-fork reconciliation, shared by the scheduler's branch-fork pre-flight and `nightgauge git push-branch`, now recognises origin's tip as the reword of the local WIP commit (same parent and tree, trailer dropped) and moves the local branch onto it, replaying any later local commits with their trees unchanged, instead of writing a two-parent recovery commit that kept the WIP commit reachable (#3125).

- Action Center card bodies no longer render forge-supplied text as Markdown. Issue and PR titles, labels, check names, advisory summaries, remediation reasons and acceptance-criterion text are escaped, including a leading heading or list marker, branches and paths render as code spans, and bare URLs, `www.` hosts and email addresses no longer autolink. The resume no-op card, which the store refused for lack of a fingerprint, now raises, and a later no-op after a release raises a new card (#3076).

- `nightgauge pr-stage merge` no longer cancels a merge that is still inside its own
  bounds: the default `--timeout` now covers every CI wait (three) and mergeability wait
  (four) one run may spend, rising from 307m06s to 343m24s. A run whose CI is still
  pending after its last CI wait now hands off as `ci-wait-timeout` instead of a
  generic blocked reason (#3063).
- Grok setup in the VS Code extension now removes a `nightgauge` marketplace whose local
  directory an extension upgrade deleted, as the shell installer does, and reinstalls the
  plugin from the stable copy. A live marketplace is never removed (#3050).
- The per-base `.removed-worktrees` ledger no longer grows without bound: the Go and
  extension writers compact it in place once an append would pass 64 KiB, dropping lines
  older than 7 days and then the oldest lines until it fits 32 KiB, so the newest lines
  survive; they never delete or rename it (#2979).
- pr-create now judges an acceptance criterion naming a jest or pytest test by that
  test's own result in the gate log, not the whole run's verdict, and quotes the
  recorded line as evidence. Recognised lines: jest `✓`/`✕` and `● Suite › title`,
  pytest `-v` `path::test_x PASSED|FAILED|ERROR` and `-rA` `FAILED path::test_x`
  (#2963).
- Ensuring a label reads that one label by name instead of listing every label, and a
  needs-decomposition park no longer re-reads the label it applies (#3697).
- A local gate whose rest step lost its always-uncached `go test` to a signal, with nothing
  else failing, is now reported as an infrastructure error instead of an assertion failure:
  the runner exits `128+N` like a killed shard (#3653).
- The release VirusTotal gate now re-checks a first-sight Microsoft `!ml` label once, at the
  file's VirusTotal `first_submission_date` plus three hours (the longest measured clearing gap,
  up from one hour), and decides that from VirusTotal's dates, so a re-run treats a known file
  like the first run did instead of failing it at once. A label still standing on that one
  re-check fails the gate; the scan timeouts grow by two hours to match (#3541).
- **Test fixtures no longer leave git maintenance writing a pushed-to origin**
  (#3782). A push over the local transport runs `git receive-pack` with
  `GIT_CONFIG_COUNT` unset, so the environment disarm never reached it and it
  forked `git maintenance run --auto --detach` in `gittest.ClonedRepo`'s bare
  origin, failing `t.TempDir` cleanup under load. Every bare repository
  `gittest.InitRepo` creates now carries the
  disarm in its own config, and every `ClonedRepo` directory reports any
  writer that outlives the test.

### Security

- **Overlapping slot installs of one clone no longer turn the publication push
  guard off.** Each install reads the clone's `core.hooksPath`, lets husky
  rewrite it, and puts the absolute guard path back; two concurrent installs
  could interleave so the guard path was never restored. Installs of one clone
  now run one at a time; installs of different clones still overlap (#3809).

- **The bundled skills tree beside the binary is read from the directory that
  was trust-checked** (#3793). A `skills` symlink now resolves to its judged
  target, and a link in a group- or other-writable directory, or not owned by
  you or root, is refused so nobody else can retarget it.
- **`ws` is updated to 8.23.1** (#3792), clearing high-severity advisory
  1251030 that `npm audit` reports for `ws` 8.0.0 to 8.22.2.

- Updated the transitive `cross-spawn` dependency from 7.0.6 to 7.1.2 to
  fix GHSA-ghv9-86vm-4v8m (command injection on Windows when spawning batch
  files).

## [0.8.9] - 2026-11-29

### Added

- The VS Code host tier's failure artifact now carries each window's `chromium.log`, with the
  renderer's and webviews' console output, so a webview that never loads can be told apart as
  a hidden panel or a refused document (#3701).
- Outcome rows now say why a run ended (`terminalKind`), never leave `failedStage` empty on a
  failure (`pre-dispatch` when no stage started), carry five-bucket `predictedSize5` and
  `actualSize5` beside the three-bucket sizes, and size failed runs whose branch has a diff.

- `followup materialize` no longer files near-duplicate discovered work: a record whose title
  is at least 70% similar (references, backticks and punctuation ignored) to an open
  discovered-work issue from the last 14 days, with the same first candidate file, becomes a
  provenance comment on it; duplicates within one batch file one issue. `--json` reports each
  record's `status`: `filed` (filed or folded), `duplicate-of #N`, or `skipped` for every
  other outcome. Only issues by a trusted author absorb a record (#3686).
- An oversized plan now stops after feature-planning, before feature-dev and
  its review rounds are paid for. The run stops when the plan lists more files
  than `pipeline.size_gate.thresholds.max_planned_files` (default 25, `0`
  disables) or sizes itself `L`/`XL` for an `XS`/`S`/`M` issue. It records
  terminal kind `needs_decomposition` and parks the issue. Every run stopped
  this way, autonomous, extension-started or manual, labels the issue
  `needs-decomposition` and posts one comment naming the counts and sizes; an
  autonomous run also moves it to Backlog.
  `pipeline.size_gate.enabled: false` turns the check off.
  `pipeline.size_gate` is now in the config schema and reference.
- The independent review's round cap is now `review.max_rounds` (default 3,
  1–6), and the cap summary and Action Center card name the cap the run
  reached. In the last allowed round, a `correctness` major outside the lines
  changed since the previous round's tree becomes discovered work instead of
  another fix nobody can review; blockers stay must-fix. `review.model` pins
  the reviewer's model (default: `feature-validate`'s), and each review row in
  `gate-metrics.jsonl` records the model it ran on.
- A `nightgauge serve` daemon with no VS Code extension attached now runs a
  dashboard `trigger` itself instead of letting it expire. It refuses, with a
  reason the dashboard shows, a trigger that is missing its repo or issue, names
  a repo outside the workspace, comes from a conversation not posted by this
  host's operator, asks for an adapter or model this machine cannot serve, or
  targets an issue already running or queued here. Otherwise it acknowledges the
  trigger, runs the pipeline on the configured adapter under a fresh run id, and
  reports the platform run's end once as success, failure or cancelled. With an
  extension attached, triggers still go to it, and other command types are
  unchanged (#3586).

### Changed

- The Claude plugin's version is now 1.29.4, because the stage skills changed after 0.8.8: the skill preflight cascades gained a signature-gated per-user shim rung (#2928), and the stages now pass the issue's base branch to `format run --base` (#3602). Without the bump, `check-plugin-version.sh` fails every 0.8.9 release candidate, `main-build.yml` and pull-request CI, and installed plugins would not receive the change.
- OpenCode is now tested up to 2.3.2 (the floor stays 2.2.7). The pinned models catalog is re-captured from 2.3.2, which bundles 327 providers to 2.2.7's 233, so credential withholding and output redaction now cover the new providers' variables. 2.3.2 no longer lists deprecated models, so `anthropic/claude-sonnet-4-5` and its dated id are now refused like any model OpenCode does not know. The OpenCode integration suite passes on 2.3.2, and CI installs 2.3.2 for it (#3608).

### Fixed

- `nightgauge issue partial-delivery` and the daemon's partial-delivery card now
  reconcile the remainder with the issue body before reporting it pending: when
  every listed criterion was ticked or removed, a verify-and-close proceeds, no
  remainder context file is written, and no close-refused card is raised (#3719).

- The health report's size accuracy now excludes failed runs. The extension's `outcomes.jsonl`
  reader dropped `terminalKind`, so every row scored as a success and failed-run partial diffs
  counted toward size accuracy (#3716).
- Two near-duplicate follow-ups that fold into the same open subsystem issue now append one
  part; the second is reported `deduped` against the first instead of adding a second part (#3713).

- Follow-up dedup now checks the author's trust only for the backlog issue it would absorb a
  record into, trying the next-most-similar one if that author is untrusted. A run with nothing
  similar in its backlog no longer pays up to 100 trust lookups (#3712).
- Follow-up materialize again dedups a record whose title exactly matches any open issue, even
  one without the discovered-work marker or older than 14 days, instead of filing a copy (#3711).

- The last-round review scope now attributes changed lines to the right file: an
  added line starting with `++ b/` no longer reads as a file header, and a file
  whose path git quotes (a quote, backslash or non-ASCII byte) keeps its hunks.
- A run that ends without success (review cap, failed validation, halt, timeout
  or cancellation) now materializes its discovered follow-up work at run end,
  on both the scheduler and the extension path, under `follow_up_filing`: file
  mode files the records, report mode logs them. `nightgauge doctor` no longer
  reports NGD050 for that work. Records an error or the per-run cap left
  undecided stay in the capture and are logged with the issue number.

- A `serve` daemon with no extension attached now runs at most the workspace
  `max-concurrent` headless trigger runs at once, held to the workspace
  throttle. Further triggers are acknowledged and wait for a slot; one whose
  issue started running meanwhile is not run (#3673).
- A headless `nightgauge serve` trigger now creates its platform run with a start
  event (`stage_started` naming the repo and issue) before running, so the run
  appears and shows its terminal status instead of being dropped as "Pipeline
  run not found" (#3699).

- The Linux amd64 release CLI no longer links `go/types`, which put it over the
  30 MiB stripped limit (30.07 MiB, now 28.97 MiB). A test fails if it returns
  (#3675).

- The OpenCode bin-dir guard in `nightgauge hook careful-gate` no longer lets
  a write into `NIGHTGAUGE_BIN`'s directory through a prefix wrapper. It now
  skips each wrapper option's value (`env -u X`, `sudo -u root`,
  `nice -n 5`, `timeout -k 1 5`), and still skips timeout's duration and
  chrt's priority after `--` (`timeout -- 5 cp x "$d/gh"`). It applies
  `env -C` and `sudo -D` as a change of directory and evaluates the
  `env -S` string as the command. It checks `time -o` as a write target. It
  treats the stdin item that `xargs` appends, or the operands that hold its
  `-I` replace string, as an unknown operand, so
  `echo "$d/gh" | xargs cp x` is refused. Long options resolve by unique
  prefix as getopt_long does (`sudo --us root`, `nice --adj 5`). An ambiguous
  or unknown long option (`env --bogus cp …`) leaves the command unresolved,
  as does an `env -S` string that uses env's own `\_` escapes, so both are
  refused when the command derives from `NIGHTGAUGE_BIN`. A here-document
  run by a shell behind `env -C` or `env -S` is evaluated in that directory.
  `rsync -t` is read as `--times`, not as a target directory (#3650).
- `nightgauge hook careful-gate` now evaluates here-document bodies that a shell
  reads as its script (`bash <<EOF`, `cat <<EOF | bash`, `bash -s`, `env bash`,
  `source /dev/stdin`), so a write into `NIGHTGAUGE_BIN`'s directory inside such
  a body is denied. Bodies fed to other commands are still ignored (#3651).
- `nightgauge hook careful-gate` now parses bundled curl and wget short options
  (`curl -sSLo`, `curl -sO`, `wget -qO`, `wget -qP`), so an option cluster no longer
  hides a write into the directory the pipeline runs `nightgauge` from (#3649).
- The local gate's always-uncached Go test run (`scripts/go-test-uncached.py`) now reports a `go test` killed by a signal as infrastructure: it names the signal and the tests still running, prints a `HARNESS ERROR` line and exits 2, instead of listing the package as failed and its unrun entries as stale, so the Go test rest step classifies as infrastructure. A kill beside a real failure or a stale entry still fails the step (#3646).
- An OpenCode stage can no longer write into the directory the pipeline runs `nightgauge` from through a path its permission globs cannot see: a variable (`d="$(dirname "$NIGHTGAUGE_BIN")"; cp x "$d/gh"`), a quote-split target, a relative write after `cd`, a redirection or `sh -c`. `nightgauge hook careful-gate` now resolves the target of each file-writing command (`cp`, `mv`, `tee`, `sed -i`, redirections and the rest) at runtime and refuses one inside that directory, whether or not `/careful` is on, and refuses an unresolvable target derived from `NIGHTGAUGE_BIN`. Claude Code sessions are unaffected (#3622).
- A `go test` shard killed by a signal (SIGTERM from outside the gate) now reports as `! … (INFRASTRUCTURE ERROR …)` instead of a failed check, and so does the shard-coverage step when every failed Go step was signal-killed. Real test failures are unchanged (#3637).
- An OpenCode stage whose per-run config would outgrow the `OPENCODE_CONFIG_CONTENT` environment variable now fails before spawn with an error naming the variable, its size and a 120 KiB budget, instead of an unexplained `E2BIG` from the 128 KiB Linux limit. (#3628).
- An OpenCode stage can no longer write into the directory the pipeline runs `nightgauge` from with a continued command whose write verb follows a path, a tab or a backtick (`/bin/cp src \`, `x=1 /bin/cp src \`, then the target on the next line), or by splitting the target path across the continuation. A continued line that names a write verb after `/`, a tab or a backtick (`ls /usr/bin/install \`) is refused too, and a test now holds the whole worst-case OpenCode config under the 128 KiB Linux limit (#3638).
- An OpenCode stage can no longer write into the directory the pipeline runs `nightgauge` from by escaping, quoting, splitting or brace-expanding the write verb (`\cp`, `"cp"`, `c''p`, `{cp,src,dst}`), or by continuing the command with a trailing backslash, including inside the verb (`c\` then `p src dst`) or inside the target path of a redirect. A command that holds a write verb or a redirect and continues onto the next line is now refused wherever it points, so a multi-line `curl … \` or `npm install … \` is denied in OpenCode stages. A command that names that directory after a word starting with a write verb (`mvn`, `cpp`) is refused too, and the deny list stays under the 128 KiB Linux allows the one environment variable that carries OpenCode's config (#3627).
- An OpenCode stage can no longer write into the directory the pipeline runs `nightgauge` from by splitting the command across lines or tabs, or by calling the write verb by path (`/bin/cp`, `/usr/bin/install`). OpenCode checks each line of a command on its own, so the shell guard now refuses any write verb that stands alone on a line (`cp` with its arguments on the next line), wherever the write would land (#3623).
- The VS Code extension now re-checks a stage's blocked verdict that names a closed issue or PR, as the Go scheduler does: it refreshes the base once and re-runs the stage when the base advanced, ends the run `merge_conflict` on a conflict, and otherwise books the verdict with a note that the re-check ran. New verb: `nightgauge pr-stage recheck-blocker` (#3618).
- An OpenCode stage can no longer write into the directory the pipeline runs `nightgauge` from by wrapping the write in `sh -c`, chaining it after another command, redirecting output into it (`>`, `>>`, `2>`), or naming it by a worktree-relative `../` path. The shell deny now also covers `dd`, `curl`, `wget`, `rm`, `unlink`, `truncate` and `chmod`; running a binary from that directory stays allowed (#3615).
- The Linux amd64 binary is back under its 30 MiB stripped size limit, which turned `main`'s build red after the OpenCode 2.3.2 catalog landed. The embedded OpenCode models catalog is now stored as bzip2 (277 KB) instead of gzip (496 KB); OpenCode reads the same JSON, and `internal/execution/adapters/testdata/opencode-cli/pack-catalog.sh` regenerates the file (#3616).
- The VS Code extension now merges origin/<base> into a resumed worktree before any stage runs, as the Go scheduler does, so a blocker that merged since the worktree was made no longer re-blocks the run. A conflict stops the run before dispatch with a `[merge-conflict]` reason; a refresh that cannot be attempted is logged and the run continues. New verb: `nightgauge pr-stage refresh-base` (#2962).
- On OpenCode 2.3.2 a stage's shell could copy a file into Nightgauge's binary directory: 2.3.2 checks a shell command's paths against `external_directory` only for `cd`-like commands. The shell permission now denies `cp`, `mv`, `ln`, `install`, `tee` and `rsync` into that directory. Running the binary from it is still allowed, and CI's OpenCode integration run now checks the refusal against the real binary (#3608).
- The adapter canary accepts the grok CLI installer again: the manifest now pins the
  installer's current reviewed sha256, so the flag-contract check can install grok (#3611).
- Skills now find the per-user binary shim `~/.nightgauge/bin/nightgauge` when no
  host exports `NIGHTGAUGE_BIN` and it is not on `PATH`, with the same Darwin
  signature check the Claude hook applies. `nightgauge preflight skill-portability`
  now also fails a discovery cascade whose rungs are out of order (#2928).
- The PR review no longer discards a review with more than 30 findings. It keeps the first 30 by severity (blockers, then majors, then nitpicks) and the comment says how many were dropped and of which severities. A review that reaches its turn limit still posts nothing, even when it had written findings (#2902).
- feature-dev now passes the issue's base branch to `nightgauge format run --base`, so an epic sub-issue on a Dart project formats only the `.dart` files it changed, not every file its epic branch changed. With no base recorded it diffs against the default branch as before (#3602).
- A run started from the queue (`nightgauge queue run`, `nightgauge run`, the extension's run command and autonomous dispatch) keeps its remote run id, its requested adapter and model, and private visibility. They were dropped because the queue removed the item before the run read them. The scheduler also gains internal groundwork for the headless trigger (#3586): a pre-minted run id on a queue item, and an in-memory queue that leaves the checkout's queue file alone (#3605).

### Security

- An OpenCode stage now runs its gates and hooks through its own copy of the
  `nightgauge` binary, at `<run root>/bin/nightgauge`, exported as
  `NIGHTGAUGE_BIN`. The parent records the copy's hash, size, mode, device,
  inode and ctime, and its directory's entries, before the stage starts. It
  re-checks them, without running the copy, once the stage ends and before any
  output is read. A stage that changed the copy fails with the new parked
  terminal kind `bin_tamper`, and its output is discarded. A copy that cannot
  be made refuses the dispatch. The shell-command bin-dir guards stay, as an
  advisory first filter (ADR-022 amendment 2026-11-27).

## [0.8.8] - 2026-11-25

### Changed

- pr-create's check of a "`X` tests are untouched" criterion now lists the base revision once per diff and reads every candidate test file in one `git cat-file --batch`, so its git calls no longer grow with the number of test files. An uncertain read still gives the strict verdict (#3504).
- The Claude plugin's version is now 1.29.3, because the `followup-materialize` skill changed after 0.8.7. Without the bump, `check-plugin-version.sh` failed every 0.8.8 release candidate, `main-build.yml` and pull-request CI, and installed plugins would not have received the change.

### Fixed

- `nightgauge format run` on a Dart project now runs `dart fix` and `dart format` only on the branch's changed `.dart` files, skipping paths in `analysis_options.yaml` `analyzer.exclude`, so generated files and unparseable fixtures are left alone. `--base` names the branch to diff against (#3585).
- `autonomous status --json` no longer reports a dead run as running forever: when the scheduler finds a run not in flight, or the issue of any counted run (autonomous or manual) closed on the forge, the run registry retires that run unless its lease or recorded child still shows it alive, so `reload_safe` can become `true`. Later progress from the run counts it again (#3567).
- Backlog promotion no longer moves an issue labelled `blocked`, `owner-action` or another `autonomous.exclude_labels` entry to Ready; both promotion sweeps hold it and tally it as `excluded-label` (#3579).
- A stage stopped at its own stage timeout (`[stage-timeout]`) is now recorded as `stage_cap_kill`, not `stall_kill`, so a deadline stop reads apart from an idle kill. Recovery is unchanged (#2885).
- On a bundled build the Claude plugin gate now names the supported Claude CLI floor and the detected version when a stage stops below it, stops a `nightgauge` plugin that loaded from anywhere but the bundled directory (naming its source and path), and stops instead of warning when a stamped bundle's plugin lost `hooks/hooks.json`. Builds with no bundle still warn and continue (#2883).
- A feature-validate halt now carries its terminal kind (`validation_failed`, `validation_inconclusive`, `review_cap_reached` or `git_transport_auth_failed`) onto the halt card, which used to read `unclassified` (#2874).
- `deps-gate check` now defers an issue whose body declares a dependency on an open pull request (`Depends on: #N`). The issue read cannot see a pull request, so the reference used to be skipped; a merged or closed pull request still allows (#2867).
- pr-create now pushes the branch with `nightgauge git push-branch` instead of a bare `git push -u`, so a self-inflicted fork is recovered and a genuine one is reported as `[branch-forked]` rather than swallowed. A regression suite, `skills/nightgauge-pr-create/tests/push-branch.test.sh`, runs in the local gate and CI (#2856).
- The read-only `code-reviewer`, `pipeline-optimizer` and `pipeline-researcher` agents can no longer run state-writing `nightgauge` commands: the first two grant no `nightgauge` verb, and `pipeline-researcher` grants only `nightgauge layout path` and `nightgauge forge issue view`. issue-pickup, feature-planning, backlog-preflight and health-check now run inline instead of forking into `pipeline-researcher` (#3581).
- The pr-create criterion checker no longer books "`F` no longer grants `X`" unmet when the diff removed `X`: "no longer grants/allows/admits/permits/carries/lists/declares/defines" and "does not grant/allow/admit/permit" are read as absence checks, and a code span before the phrase (such as `tools:`) is the subject, not a token that must be absent (#3582).
- The `test-runner` agent can no longer run `nightgauge` write verbs such as `layout write`: its allowlist grants only `nightgauge layout path` and `nightgauge forge issue view`, and a Go test fails when a `test-runner` grant admits a write verb (#3578).
- The PreToolUse Bash write gate no longer blocks `echo`/`printf` writes to committed env templates: a redirect target whose final suffix is `.example`, `.sample`, `.template` or `.md` is allowed, the same rule the sensitive-file gate applies. Every redirect target in the command is checked, so `> .env`, `> .env.example.local` and `> server.example.pem` stay blocked (#3558).
- The PreToolUse Bash read gate no longer blocks `cat`/`less`/`more`/`head`/`tail` of committed env templates: an argument whose final suffix is `.example`, `.sample`, `.template` or `.md` is allowed. Each argument is checked, so `cat .env`, `cat .env.example.local`, `cat server.example.pem` and `cat .env.example .env` stay blocked (#3575).
- A card retry no longer hands the earlier attempt's work to the new one. A run that starts at or before feature-planning archives the prior `dev`, `validate`, `quality-review` and `feedback` handoffs as `*.prior.json`, keeping only the operator's steer in `feedback-N.json`, so planning and feature-dev act on this attempt alone (#3565).
- `scripts/validate-skill-metadata.sh` now rejects a skill that sets `context: fork` into an agent whose `disallowedTools` names `Edit` or `Write` while its `allowed-tools` lists that tool. The six skills that did (`test-scaffold`, `security-audit`, `continuous-improvement`, `pipeline-audit`, `pipeline-health`, `retro`) now run inline, so their file writes no longer fail in the read-only fork (#3562).
- The OpenCode catalog integration tests now run their `opencode models` probes four at a time instead of one by one, so `scripts/opencode-integration.sh` is back to a 10-minute `go test` timeout (#3563).
- Skills that fork into a Claude Code agent (`pipeline-researcher`, `pipeline-optimizer`, `test-runner`, `code-reviewer`) can now run `nightgauge` when invoked manually; each agent's allowlist gains `Bash(nightgauge *)` and keeps its read-only limits. A Go test fails when a forking skill's agent cannot run `nightgauge` (#3561).
- `scripts/ci-local.sh` now frees a heavy-step slot whose holder is a zombie. A grouped child killed by the kernel stayed unreaped while the gate waited for a slot, and `kill -0` counted it alive, so the next step waited out `CI_LOCAL_SLOT_WAIT` and the step failed. The slot is now reclaimed instead of waited out (#3559).
- `/nightgauge:feature-validate` invoked from Claude Code now runs inline with its own tools instead of forking into the read-only `test-runner` agent, which could not run `nightgauge` or apply Ralph Loop fixes, so the stage can write `validate-{N}.json` outside the pipeline (#2851).
- The PreToolUse sensitive-file gate no longer blocks committed env templates and documentation: a file whose final suffix is `.example`, `.sample`, `.template` or `.md` is now allowed, while names such as `server.example.pem` or `secrets.example.yaml` stay blocked (#3551).
- Autonomous mode no longer leaves a batch of dispatched issues queued and untaken. A dequeue now decides items queued while its gates ran in the same call and wakes a later pass if any remain; the slot count no longer treats a pending queue item listed in `running` as in flight, so the `no effective slots available` log reports true `running`; and releasing an expired pending reservation now wakes a dequeue instead of waiting for a window reload (#3553).
- A resumed extension pipeline run now keeps its pr-merge conflict re-dispatch budget (`max_dev_redispatch`) and its backtrack count instead of starting from zero: both are now derived from the run's backtrack history in the Go snapshot, and conflict and merge-queue code rewinds no longer count as oscillation edges after a resume. Conflicting file names in `[pre-merge-conflict]` and `[merge-conflict]` errors now show control characters as escapes (`\n`, `\x1b`), so a file name cannot forge log lines or send terminal escapes (#2845).
- Review findings the pr-merge gate files for a secondary repository in a multi-owner workspace are now filed and trust-checked under that repository's own GitHub client, resolved per repository, instead of the primary repository's startup identity; when that client cannot be resolved, file mode refuses rather than filing under the wrong identity (#2837).
- A scheduler with no forge client now fails the issue reads and writes it scopes to a repository (affinity, dependency, epic-progress and close lookups) with `no forge client`, and logs it, instead of dereferencing the nil client; the missing client is detected in one place, `issueServiceFor`, rather than in each caller (#3514).
- An issue whose Delivery order says `refs` is no longer closed by the pipeline once every criterion is met. The met-remainder close (including `nightgauge issue partial-noop --apply-close`, which now reports `close.held`), the no-diff settle and the operator no-op close now leave it open, and now also leave an issue open when its body cannot be read; the operator close returns an error saying to close the issue by hand or edit the Delivery order. A `Refs` merge that leaves nothing unmet now keeps the issue In review instead of returning it to Ready (#3510).
- `nightgauge followup materialize` no longer folds a follow-up into an open issue whose author fails the trust gate; it picks the next qualifying trusted issue or files the follow-up on its own. A record whose `discovered-work` marker is already in its parent issue's body is now reported `tracked-by-parent` in file mode and in report mode and `--dry-run`, instead of `already-exists` or `would-file` (#2872).
- pr-create no longer judges a criterion unmet, and so writes `Refs` instead of `Closes`, for two kinds of clause the diff cannot decide. A `{name}` placeholder inside a span, such as `POST /files/{sha}/analyse`, now matches the code's spelling of that segment (`$sha`, `${sha}`), not only the literal braces. A clause about the pull request's own description, body or title gets no diff verdict, and one asking for `Closes #N` or `Refs #N` on its own issue is judged against the keyword pr-create writes, so it cannot hold its own issue open; a Delivery order that says `refs` still wins. The partial-delivery comment now lists a criterion that names `Closes #N` once, in the issue's wording, instead of a second copy saying `Refs #N` (#3529).

## [0.8.7] - 2026-11-22

### Added

- The platform's live run view now follows a run inside each stage. Every phase start, completion, skip and failure is sent as a `stage_progress` event carrying the phase name and its 1-based position, coalesced to at most one event per second per run with the latest state winning; each live progress update names the stage's latest phase and its latest tool step as its message, for example `implementation (8/17) running · Edit analytics.go` (capped at 200 characters; the tool step is only a tool name and a file or directory name, never a command or a search pattern). Once pr-create opens or reuses a pull request, every run event carries its number and URL, `pipeline_done` included, and the first `stage_started` of an extension-run pipeline carries the pre-flight cost estimate and its basis. Out-of-contract values are omitted rather than sent (#3455).
- Signing in to the platform now links the machine without a pasted key. After any sign-in (device flow or GitHub) and on session restore, when no explicit key resolves (`NIGHTGAUGE_LICENSE_KEY`, a key stored with `nightgauge auth license set`, `platform.license_key` in the machine config, or one already in SecretStorage), the extension requests a per-device key from `POST /v1/license/device-key`, stores it in SecretStorage and the shared OS-keychain entry, and the running daemon adopts it over the new `platform.reloadLicense` IPC method, logging `license=present` and attaching the Action Center bridge without a reload. An explicit key is never replaced. No-license, expired, revoked and machine-limit answers each show their own message; a key the platform later reports revoked, suspended or expired is re-requested once. A signed-in machine the daemon still cannot link gets a one-time notice with the new **Nightgauge: Link This Machine to Your Account** command. Activate License stays the fallback (#1883).
- Installing Codex or Grok skills from the VS Code extension now adopts a skill directory that has no install marker when every file in it matches the running build: the old copy moves to `<skills>.nightgauge-adopted/<UTC-stamp>/<name>` and the skill is reinstalled, and the summary reports `adopted N`. A directory with local edits is still skipped, with a warning naming it. `nightgauge doctor` (NGD112) now tells extension users to reinstall from the extension and offers `install-agent-skills.sh --adopt` only for a checkout (#2831).
- The adapter-canary workflow now runs `TestClaudeSkillsTreeLive` daily and on `workflow_dispatch` against the reviewed Claude Code pin, so the stage skills tree is proven readable and write-refused under the real CLI without someone remembering to run it. A skipped test fails the job; it is not a required check (#2824).
- `nightgauge doctor` now reports stranded fork refs (`refs/nightgauge/stranded/<issue>`, NGD052), which a branch_forked run leaves behind and nothing else reclaimed. `doctor --fix` deletes one once its issue is closed; a ref whose issue is open is kept, and one whose issue state cannot be read is reported as unverifiable and never deleted (#2753).

### Changed

- pr-create's changed-file secret scan now runs as `nightgauge scan diff-secrets --base <ref>`, a deterministic verb that reads the HEAD commit and has JSON output and a gating exit code (2 when it cannot run), so the same check can be re-run after a fix without rendering the skill. Its counts are matching lines per pattern, not one per pattern as before (#2702).
- After pr-create stops on a `security_scan` gate, the retry now re-runs `nightgauge scan diff-secrets` at the current HEAD in the deterministic pr-create runner instead of re-rendering the skill: a clean scan clears the stop and opens the PR, and a scan that still finds critical secrets (or cannot run) ends the stage `blocked` with the record refreshed at the scanned HEAD. The rescan judges history, not only HEAD: the stop holds while the recorded commit is still in the branch history (rewrite it out, then retry), and once it is not, gitleaks over `<base>..HEAD` and the diff scan must both be clean to clear it, so a stop gitleaks raised no longer blocks every retry until the record is deleted by hand. A missing or failing gitleaks, or a record naming no commit, keeps the stop. The orchestrator now keeps that record and no longer opens a fallback PR around it when HEAD has moved (#3419).
- A cleared secret-scan stop no longer opens its PR from origin's copy of the branch when the push is rejected, and a branch that edits `.gitleaks.toml` or `.gitleaksignore` cannot clear its own stop (#3419).
- The plugin manifest now names its icon through the `icon` field (`./.claude-plugin/icon.png`), so tools that read the manifest find it without relying on auto-detection (#2863).
- The tested Claude Code version is now 2.1.316, the version the install-docs gate was proven on: the `claude-headless` `max_tested` pin, its flag-contract `--help` capture, the install-docs gate and the clean-install image all use it (#3047).

### Fixed

- pr-create no longer closes a multi-step issue whose `## Delivery order` section says each PR refs it. With every criterion met it now writes `Refs #N` and says why, and pr-merge's check-criteria promotion no longer turns that back into `Closes` (#3510).
- The release VirusTotal scan no longer reports a reanalysis whose report moved to a date newer than the lookup's, but outside the file's reanalysis window, as a report that "stayed" at the old date after three file reads. Such a report is now polled to the analysis deadline, as its log line says; a report that really has not moved still stops after three reads. Which of the two exit-2 messages a scan printed used to depend on machine load (#3519).

- The release VirusTotal scan now requests every first-sight Microsoft `!ml` reanalysis before it polls any of them, and gives the batch one deadline: `VT_ML_RECHECK_TIMEOUT` (default 3600 seconds) after the last request. Every report that arrives by then is judged by the full rules: a persisting finding fails the scan, otherwise each re-check that missed the deadline is named in one HARNESS ERROR (exit 2). Before, the re-checks ran one at a time and the first slow one ended the run, after which a re-run judged the remaining files' `!ml` labels at once and could never pass. No finding is waived. The rc-scan and release scan timeouts grow by 60 minutes to cover the deadline, and the quota estimate now counts seven requests per re-check (#3519).
- Runs started from the VS Code extension now book a partial-delivery re-run with nothing left to build the same way. The extension no longer charges it as a failure or halts its queue, even when the open criteria quote another failure's words. It fills the freed slot and starts the issues the no-op blocked once it closes, from the card's close or a close by hand. The run is audited as completed with outcome `no_op`, its exit record carries gate kind `partial_no_op`, and it runs no auto-retro and stays off the Failed issues list. It posts an issue comment of its own instead of the Pipeline Failure Report: it says nothing was left to build, lists each open criterion with the judge's reason, and names the two ways forward (close the issue from its card's close, or revise the criteria and move it to Ready). Criterion text in that comment is quoted so it cannot inject markup, local paths are removed from it, and the comment is posted without a shell. The slot card and the tree item show the run as a no-op, the Output Window tab no longer shows an error, and notifications label it no-op (#3487).
- `nightgauge doctor`'s orphaned-process report now takes the PID it excludes as itself from its caller instead of reading it internally, so a doctor test whose fixture PID matched the test binary's own PID no longer silently loses a finding; `TestForeignCwdHolder_StaleWorktree` failed in merge-group CI this way (#3490).
- The pre-dispatch repo-affinity check no longer crashes when the scheduler has no forge client: it logs why and dispatches. A scheduler with no workspace root no longer takes its repositories from the workspace around the working directory, so the check, and the test suite's verdict on it, no longer depends on where the checkout lives (#3275).
- On the autonomous daemon, a partial-delivery re-run with nothing left to build is reported as a no-op instead of a failure. Its run record is `cancelled` (`no_op`) and its platform status a success-shaped `pipeline_done`; it is left out of failure totals, exit-record failure counts and the learning corpus; it is not retried, charged to the issue or allowed to pause the queue; and its card offers close. The issues it blocks stay queued until it closes: the card's close releases them for the next dispatch at once, and a close by hand on the next poll that reads it. The decision is the run's structured booking, never its text, and other not-pipeline-actionable endings are unchanged. Runs started from the VS Code extension are not reported this way yet (#3487).
- A partial-delivery marker counts only at the start of a comment, where the pipeline writes it, so criterion text quoted into a comment can no longer forge a partial-delivery record (#3487).
- The Action Center card for a partial-delivery re-run that found nothing left to build can now close the issue. It lists each open criterion with the judge's evidence and offers **close** beside **ack**: resolving with close comments with the criteria that were open and the forge account the close was made through (or just "An operator"), closes the issue as completed, moves it to Done on its board and releases its hold. A close is refused, and the card stays open, when the issue's criteria or the recorded remainder changed, or a ticked criterion was unticked, after the card was raised. An issue already closed resolves without error. How such a run is reported is unchanged (#3487).
- pr-create's criteria judge no longer fails a criterion that keeps only a thing's tests, such as "the existing `slugify` tests untouched" or "`slugify` tests still pass", because a README or source line names that thing, so a correct change closes its issue. It fails one when an existing test file containing the name is edited, emptied, deleted or renamed. A criterion that may keep more, whose test files cannot be found or read, or whose change touches a test-like file of another layout containing the name (such as `Tests/SlugifyTests.swift`), keeps the old changed-line check (#3501).
- The criteria judge now reads the same diff whatever `diff.noprefix` or `diff.mnemonicPrefix` is set to in your git config. Either setting could empty the diff pr-create checks, and `diff.noprefix` also emptied the merged diff of a partial-delivery re-run, which could then close the issue on a change that broke a kept criterion. A changed tracked file whose name git quotes, such as one holding a quote, backslash or tab, is no longer dropped from either diff, and one whose name contains ` b/` no longer hides another file's change. A merged diff with no files is now undecidable, so it leaves the issue open (#3505).
- A reused or capped pipeline review now restores the discovered work its own
  round recorded, so reviewing trees A, B, then A again no longer leaves B's
  follow-ups under A's verdict (#2872).
- `followup materialize` folds a follow-up into an existing issue only on real
  evidence: a file named as a path (never a lockfile or changelog mentioned in
  prose), an open sibling under the same epic, a shared `program:*` label, or
  two shared component labels that are not carried by most open issues. Ready
  issues win over Backlog ones, a more urgent follow-up is filed on its own,
  a folded part's criteria restate the follow-up instead of "resolved, or
  recorded as not needed", a marker on a closed issue or in the parent's own
  body counts as already filed, and any stage's follow-up that restates one
  of the parent's open criteria is reported as tracked by the parent (#2872).
- `followup materialize` no longer drops a specific follow-up because a short,
  generic line in the parent's body (such as "Unit tests cover the new code
  paths") appears inside its summary. A parent-body criterion now counts as
  restated only when it matches the summary or covers most of it, including
  the `Resolved:` lines of folded parts. The command also reads each issue and
  board placement once per run instead of once per follow-up (#2872).
- `followup materialize --dry-run` and report-only runs, including the
  pr-merge gate's, now read the parent issue's body, so a follow-up that
  restates one of its open criteria is reported as tracked by the parent
  there too. They still write nothing to GitHub (#2872).
- A pull request that edits a workflow (such as a Dependabot action bump) now
  runs the Go tests that read the workflows before it reaches the merge queue,
  and those tests follow the workflows' pinned action refs instead of
  hard-coding them, so a `setup-go` bump no longer fails only in the queue
  (#3483).
- pr-merge now re-checks the pipeline review while a PR waits in the merge
  queue. A review posted after the enqueue with findings that hold the merge
  dequeues the PR and stops the run as the enqueue gate would, instead of
  merging past them (#2834).
- A partial-delivery re-run now honours a remainder the supervisor revised:
  when the issue body was edited after the partial PR merged, its unticked
  criteria are the remainder, and a ticked criterion is never in the re-run's
  scope or its no-op verdict (#3460).
- An extension run with no worktree no longer reads the pull request of whatever
  checkout the process runs in: an empty workspace root is now an error when
  resolving a stage context path, and the PR lookup goes straight to the
  repository root (#3473).
- Live run progress events sent to the platform always carry an activity line.
  Before a stage reports its first phase, or when a skill reports none, the line
  reads `<stage> in progress` instead of being empty (#3455).
- The dashboard no longer loses a tab selection made while it re-renders. The
  extension holds an `activateTab` until the new webview document reports in,
  and on load the webview shows the tab the extension rendered instead of an
  older one from its saved state. The demo-mode host smoke now reports how many
  times the dashboard re-rendered and whether a document loaded after the last
  one (#3025).
- A stage the Anthropic API refuses for an exhausted usage bucket (the CLI
  streams `rate_limit_event` `status: rejected` and exits 0) is now booked as
  `rate_limit_quota_exhausted` with a cooldown to the reset time, instead of a
  stage failure reported as the CLI's `permissions.allow` trust warning (#3465).
- The OpenCode integration check pins the vendor's current `opencode.ai/v2/install`
  script; the upstream installer changed and its old sha256 failed every run.
- Action Center cards raised in any checkout now reach the phone and dashboard.
  Each checkout used to keep its own card store, and the daemon uploaded only its
  own, so a card raised from a sibling repository or a linked worktree never
  synced. Every checkout of a workspace (the repositories its workspace manifest
  lists and their worktrees) now shares one store under the machine state
  directory, and another workspace on the same machine keeps its own, so its
  daemon never uploads or resolves your cards. `nightgauge attention list` shows
  the same cards from every checkout of the workspace, cards an older build
  left in a checkout are moved into it on first use, and the daemon uploads
  waiting cards as soon as its platform bridge starts instead of after its
  first 30-second sweep. `nightgauge attention path` prints the workspace's
  store directory (#3453).
- Stopping a run is no longer booked as a pipeline failure. A Stop from the extension (one slot, Stop All, or a platform cancel) now tells the Go scheduler first, over the new `pipeline.cancelForOperatorStop` IPC method, so the stage ends `operator_stop` instead of a bare `pipeline failure`. It does not count toward the issue's lifetime failure cap. The run record books it `cancelled` / `operator_stopped`, and the stage exit record carries `terminal_kind: operator_stop` and `signal_source: operator`, so a stop no longer looks like a zero-output hang. A pr-merge hand-back interrupted by an admission stop ends the same way and resumes into pr-merge for its open PR. A run still booked `failed` now always names its `failure_stage` and a `terminal_failure_detail` (#1848).
- The Flutter build check now runs the repository's analyze entry point: `commands.analyze`,
  then `bash scripts/flutter-analyze.sh`, then `flutter analyze`; ci discovery lists the same command.
- `scripts/install-agent-skills.sh` now installs Codex and Grok skills into
  `$CODEX_HOME/skills` and `$GROK_HOME/skills` when those variables are set, the
  homes `nightgauge doctor` NGD112 and the VS Code extension check, instead of
  always `~/.codex` and `~/.grok` (#2832).
- A sharded Go test step killed by a signal now says so: `scripts/go-test-shard.py` names the signal and the tests still running and exits `128+N` (143 for SIGTERM) instead of the opaque `241`. The `internal/ipc` end-to-end tests start `nightgauge serve` in its own process group and kill that group on cleanup, and the daemon stops group-signalling a stage process that has been reaped or no longer leads its own group. Both are defence in depth: what sent the SIGTERM behind the `241` is still unidentified, and no daemon path that reaches the test's group was found (#3443, #3446).
- Backlog promotion no longer moves an issue to Ready when one of its blockers is missing from the dependency graph (off the board, or in a repository the graph did not load). Such a blocker's state is unknown, so the issue stays in Backlog and the promotion tally records `unresolved-blocker`, matching the dispatch-time dependency check. An issue whose only blocker is off-board and already closed now needs a manual move to Ready (#2744).
- A raw GraphQL document that holds a query and a mutation (`query A { ... } mutation B { ... }`) now drops the cached board snapshots: the board cache classifies every operation in the document instead of only the first, so a write selected by `operationName` can no longer leave a stale board. A fragment beside a query is now a read (#2732).
- The publication push guard and its regression suite now clear every repository-local git variable (`git rev-parse --local-env-vars`) and the checker's CI base-steering variables before checking, so the verdict no longer depends on the environment of whatever ran the push, and a suite case whose checker cannot resolve a diff base reports a harness error instead of a pass or ordinary failure (#3430).
- pr-merge judges a criterion naming a CI check (`` `integration-tests` passes ``) by that check's conclusion on the PR after the CI wait: a failed named check is unmet, and the criterion is met only when it says nothing but that its named checks pass and all concluded `SUCCESS`. A check still running, a criterion asking for more than the checks, and one pr-create booked unmet are left as written. When nothing else is left open, the PR body's `Refs #N` becomes `Closes #N` before the merge, so the issue closes instead of staying open with a partial-delivery comment. Post-merge now ticks the boxes a closing PR reports met, not only on a partial delivery. A criterion naming no check on the PR keeps today's `Refs` (#3424).
- pr-create judges a Go `name: value` span as a composite-literal field, keyed or positional (the position taken from the struct's field order), so a table row setting `wantRecord` positionally to `true` is met and one setting it to `false` is unmet. A positional literal whose struct type is declared in another file, a Go file that cannot be read or parsed, or a span answered only by files with no field order (Markdown, JSON, TypeScript) that lack its text, is `not verifiable`, never `unmet`. Only `name: value` with whitespace after the colon is a field span, so a missing URL or `host:port` stays `unmet` (#3424).
- pr-create judges a preservation criterion ("`X` keeps its current value, so the test in `p` still passes unchanged", "`X` remains", "`X` is not modified") as met when `X` is on the branch and no non-comment line the diff changes contains it, instead of booking it unmet because a named file changed or `X` was not added. "Keep `X` and add `Y`" is judged on `Y`. In Markdown, a bullet or heading is content, not a comment (#3423).
- A partial-delivery re-run whose feature-dev writes nothing now re-judges the remainder against the earlier PR's merged diff (merge commit against its first parent). If every remaining criterion is met (a preservation left untouched, or a removal that the merge made), the issue is closed as completed with an evidence comment, ticked boxes and board Done, and the run ends `issue_closed`, not as a failure. Otherwise the issue waits in Backlog with the unmet list. Anything that cannot be decided counts as unmet. `partial-delivery-{N}.json` records the merge commit as `merge_sha`, and `nightgauge issue partial-noop` gains a `close` action and `--apply-close` (#3423).
- pr-create now stops, recording a `security_scan` gate stop, when its secret scan cannot run, instead of letting the orchestrator open a fallback PR with no secret scan (#3421).
- pr-create's changed-file secret scan no longer drops every hit in a file whose path contains an exclude word (`test`, `mock`, `example`, `fake`, …): the false-positive filter now reads only the matching line, so a real secret under `test/` or `mocks/` is reported (#3420).
- The dashboard's Gemini adapter widget reports a key stored in the editor's secret storage as configured; it read only the environment, where that key is never placed (#3406).
- The stranded follow-up PR sweep links a card only to a tracking issue that has its exact title and hidden marker and was filed by the pipeline's own identity; a look-alike issue anyone else opened is ignored, and an unknown identity fails the pass instead of trusting every author (#2688).
- `nightgauge review quality` now names the reviewer unit, the JSON parse error and its byte offset when a findings file is invalid JSON (for example a claim containing `\303`), instead of a generic schema message, and tells reviewers to write a literal backslash as `\\` (#3397).
- The VirusTotal gate judges a file it uploaded whose first report carries only Microsoft `!ml` findings on one reanalysis after `VT_ML_RECHECK_DELAY` (default one hour), instead of failing on a first-sight verdict later analyses clear; a finding that persists, or any other finding, still fails, and the report names every file judged this way (#3398).
- The release-string margin build is now stamped `vX.Y.Z` like the release binary, built in a scratch clone with a local tag, and `release-dwarf-check` fails a margin binary carrying any other stamp (#3398).
- The extension's pre-merge guard lists rebase-conflict paths with `git diff -z`, so a file such as `café.txt` appears by its real name in the `[pre-merge-conflict]` error instead of git's C-quoted `"caf\303\251.txt"` (#3393).
- GitLab merge requests now report their creation time (`PullRequest.CreatedAt`), normalised to RFC 3339 UTC like GitHub's, on every read path (#3266).
- pr-create's stale-branch merge reports a conflict on a non-ASCII path such as `café.txt` by its real name instead of a C-quoted string, under zsh as well as bash (#3028).

### Removed

- The repository no longer carries `.codex/commands/` and `.codex/prompts/`. Codex reads neither directory — it runs Nightgauge stages as `$<skill-name>` skills — and the prompts README named an install script that no longer exists (#2921).

### Security

- A repository cloned beside a checkout can no longer move that checkout's workspace root, and with it its Action Center store, by listing it in a committed workspace manifest. A sibling manifest's claim now counts only when both checkouts' git `origin` remotes name the same forge host and owner, or when the manifest root is listed in the new machine-tier key `workspace.trusted_roots`; otherwise the claim is ignored, logged once, and the checkout is its own workspace. Ancestor manifests are unchanged. A workspace whose members lack a shared `origin` owner must add its root to `workspace.trusted_roots` (#3495).
- Agent stages the VS Code extension spawns itself (headless, resume, interactive, and the Codex terminal) now apply the same credential allowlist as the daemon's: toolchain, proxy and TLS variables and the forge and cloud platform credentials pass, a credential-named variable reaches only the adapter whose harness declares it, and `NIGHTGAUGE_STAGE_ENV_ALLOW` opts more names in. The extension's data is generated from the Go rule, and a test fails when the two decide any name differently (#3406).
- `Semgrep` is recorded as a required status check in `.github/rulesets/main-branch.json`, and a CI self-test asserts the job stays ungated so the merge queue runs it (#3407).
- The output window renders agent Markdown through a vendored DOMPurify sanitizer with a fixed formatting allowlist, shows raw HTML in the source as text, and escapes the issue title in the document title and header and the code-block language. Without the sanitizer it shows the text escaped (#3401).
- Every webview builds its Content-Security-Policy from one shared builder: `default-src 'none'`, a nonce-only `script-src`, `form-action 'none'` and `base-uri 'none'`. The Notifier and Telemetry settings panels now have a policy and an empty `localResourceRoots`, the output window's `script-src` no longer lists the webview resource origin, and a test fails when a webview panel renders without the policy (#3405).
- The Dashboard and Settings webviews can ask the extension for less: the Dashboard runs only the three commands it has buttons for and validates every message, merges a Dependabot PR only from the fetched list after a confirmation dialog, and applies only a recommendation it is showing. Settings accepts only paths in the configuration schema and opens only files inside `docs/` (#3403).
- Forge endpoints, token variables and TLS settings (`forges.<id>.base_url`, `graphql_url`, `host`, `proxy`, `ca_bundle`, `token_env`, `insecure_skip_tls`) are read from the machine-tier config only: a project or local config that sets them is ignored with a warning. Forge `base_url` and `graphql_url` must be `https://` (loopback `http://` stays allowed for local test servers), checked by `config validate`, the forge connection test and `workspace.configureForgeInstance`. A project or local config that uses a YAML merge key (`<<`) or a top-level alias is refused with an error naming the file, so a machine-owned block cannot be reintroduced through one; the machine-tier file may still use them. Each config tier's aliases and merge keys are resolved on their own before the tiers are merged, so a repository tier cannot change a value the machine tier aliased elsewhere. The configure-forge wizard tests the endpoint as typed, before anything is saved, and saves the entry to `~/.nightgauge/config.yaml` (#3404).
- Agent stages receive only the credentials their harness declares. Toolchain, proxy and TLS variables still pass, as do the forge tokens and cloud platform credentials every stage's tools use, but a variable named like a credential (`*_TOKEN`, `*_KEY`, `*_SECRET`, a webhook, ...) reaches a claude, codex, gemini, copilot, grok or opencode stage, or `nightgauge review`, only when that adapter declares it; set `NIGHTGAUGE_STAGE_ENV_ALLOW` to pass another. The extension no longer copies the Gemini API key into its own environment (#3406).
- CI enforces parameterized SQL and shell-safe command execution with semgrep: repository rules in `.semgrep/rules/` with fixtures that prove each fires, and a reviewed allow-list. npm audit now fails on a moderate advisory in a runtime dependency (high stays the bar for dev-only ones), and CodeQL runs the `security-extended` suite (#3407).

## [0.8.6] - 2026-11-17

### Added

- The codex token path is verified against a live codex-cli 0.167.0 capture: the usage envelope has not drifted, and a test drives the capture through the budget enforcer and run history, priced and attributed to `codex` (#119).
- The Claude Code plugin ships a square 512 px icon at `.claude-plugin/icon.png`, the location the validator auto-detects, clearing the validator's `ICON_MISSING` warning (#2863).

### Fixed

- A criterion asking for a test or symbol to be removed is no longer judged unmet because
  it is absent: pr-create's diff check marks it met when the diff deletes it and nothing
  remains, unmet only while it is still defined. A negative-content criterion ("`F` no longer
  contains `X`") is met when `X` is absent from `F` on the branch. ac-reconcile skips its
  presence grep only for criteria that ask for a removal, so "function `RemoveStale` is added"
  is still checked, and the feature-validate judge follows the same rules (#3385).
- The CLI binary no longer carries script payloads that raised malware-scanner verdicts on the Linux build: the OpenCode plugin and the git pre-push hook ship as files beside the binary, and the new `nightgauge opencode install` downloads, verifies and runs the pinned OpenCode installer in Go. `nightgauge doctor` now prints that command. The VS Code extension now bundles the whole OpenCode plugin tree. A `go install`-built CLI has nothing beside it: set `NIGHTGAUGE_SHIPPED_FILES_DIR` to a nightgauge checkout before `nightgauge pre-push install` or an OpenCode stage (#3383).

### Changed

- The pull-request review comment's footer no longer says it does not block merging. It now states that hold findings (every blocker, and a correctness major on `README*`, `docs/**` or `packages/*/package.json`) stop `pr-merge` from merging, matching the enqueue review gate (#2730), and that other findings do not (#2836).

### Security

- The lockfile takes `@azure/identity` 4.14.1 and `@azure/msal-node` 7.x, clearing GHSA-xcx6-jx8p-x3h5 and its npm audit allow-list entry. GHSA-fc5q-39xc-vjpf (picomatch, no patched release) and GHSA-g3hv-75wg-m249 (minimatch, the fix is a major its parents do not accept) are waived until 2026-12-17 as dev-only; the audit threshold is unchanged (#2492).

### Added

- `nightgauge preflight skill-overlays` gates the base-skill/overlay split (ADR 016, #80). It fails an overlay keyed to a band name, a deprecated id or a typo; a fragment over 4608 bytes; a fragment that restates a registry behavior fact; and a configured stage effort that breaks the thinking interlock. Model-conditional prose in a stage `SKILL.md` is reported as a warning until #82 triages it, and `<!-- overlay-exempt: reason -->` now exempts a line. The gate runs in `scripts/ci-local.sh` and, through a working-tree test, in CI. The dead `grok-build-0.1` shared fragment is removed.

### Security

- Tree-view hover tooltips no longer trust Markdown built from issue titles, branches, blocker titles or error text (#3369). Seven items set `isTrusted = true` and inserted those values raw, so anyone who could open an issue on a watched repository could plant a live `command:` link in a tooltip. Trust is removed, and every forge- or agent-derived value a views tooltip shows is escaped (or shown as a code span) through a new `markdownEscape` helper that mirrors the Go `attention.EscapeMarkdown`/`CodeSpan`. Action Center tooltips link a card URL only when it is `https:`. A guard test fails if any file under `src/views/` marks a tooltip trusted.

### Changed

- OpenCode runs and probes now read a pinned models catalog instead of whatever one the binary finds (#3315). The catalog is OpenCode 2.2.7's bundled snapshot, embedded in the binary. Each run root and probe directory gets a copy, and `OPENCODE_MODELS_PATH` points at it, beside `OPENCODE_DISABLE_MODELS_FETCH=1`. The credential policy and the anthropic model pin are derived from the same file and now match 2.2.7: 233 providers, and `claude-opus-5-5`, `claude-sonnet-5-5`, `claude-haiku-5-5` and `claude-fable-5-2` are dispatchable. The catalog-version pin moves to 2.2.7, and the catalog probes use `opencode models --standalone`.
- `internal/orchestrator`'s tests now run in parallel, apart from the ones that set the environment, swap a package-level seam, redirect the standard logger or wait on a short wall-clock deadline (#3144). Each serial test says why in a `// Serial:` comment, and a new policy test fails when a parallel test reaches shared state or a test has no reason. The package's plain `go test` drops from 187s to 132s on 30 cores. The gain is limited because Go forks one subprocess at a time per process and these tests spawn git constantly. The unsharded race pass is slower, 241s to 281s, and the gate's 8 sharded orchestrator steps barely change (142s to 133s).

### Removed

- `nightgauge ci parity-check` is removed (#2816). Nothing called it: feature-validate runs the repository's local gate (`local_gate`, through `nightgauge ci gate-run`) or the discovered CI commands itself. `ci discover-commands` is unchanged.

### Fixed

- The pre-flight cost estimate is now the p75 of the 30 most recent completed whole runs of the same size, narrowed to the same model routing once 5 such runs exist, instead of a sum of per-stage p75s that came out about 4x the actual cost and the same for S and M issues (#3364). The estimate is published whether it is above or below the static figure. The per-stage sum is used only when fewer than 3 same-size runs have completed. Replayed against 229 completed runs since 2026-11-01, 87% of estimates land within 2x of the actual, with a median estimate/actual of 1.18. `scripts/backtest-cost-estimate.ts` reproduces those numbers.
- pr-create now credits acceptance criteria an earlier merged PR on the same issue delivered, so an issue delivered across two PRs closes with the second (#3362). A criterion the diff could not verify is met when a merged PR's trusted partial-delivery record lists it, or when its evidence says a commit already on the base branch delivered it; the PR body names which PR met each criterion. A closed-unmerged PR, a feature-branch-only commit, or an older record a newer one overrides credits nothing, and an unreadable record credits nothing, so a criterion only an earlier PR met keeps the PR at `Refs`. Post-merge now records not-verifiable remainders under their own `Not verifiable by the pipeline:` heading, and a later PR marking a criterion not verifiable no longer cancels an earlier PR's met credit; only a later unmet verdict does.
- A failed OpenCode run's preserved evidence now includes `tool-calls.jsonl` (#3305): one record per tool call the run streamed, with its tool, call id, 2.x `state.status`, `metadata.providerCall`/`providerResult` execution flags, duration and subagent session. No tool input, output or error text is recorded. Each stage keeps at most 500 calls and counts the rest in a trailing `{"dropped":N}` line.
- An epic no longer lands as one squashed commit on a default branch that refuses merge commits (#3358). The scheduler skips the epic branch when the repository setting, a `pull_request` rule, or the merge-queue method refuses `MERGE`, so each story lands as its own commit, and stage evidence names the refusing setting. An existing epic whose merge is refused stays open as `integration_merge_refused` instead of being squashed by the queue.
- The review plan-compliance pass now judges a change against every acceptance criterion in the issue body (#3354). Its issue context takes the criteria from `ac-reconcile-{N}.json`, which is parsed from every criteria section, instead of the model-extracted list that can hold only some of them, and a `Criterion N:` finding resolves against the same list.
- A plan that lists no files to create or modify now fails the feature-planning gate as `not_pipeline_actionable`, quoting the plan's approach, so the issue parks for its owner instead of dispatching feature-dev to implement nothing and halting the queue (#3354). `verify-and-close` plans still pass.
- A `not_pipeline_actionable` outcome in autonomous mode now raises an Action Center card (#3354). The card quotes the gate's evidence, including the planner's approach for an empty plan, and says how to re-admit the issue: revise it, remove any `owner-action` label, and move it to Ready. Before, the issue moved to Backlog with no operator-visible record of why.
- The **Run post-merge hook** card option now runs outside the attention deadline (#3353). The resolve returns at once with "queued", the hook runs in the background for up to the main-check budget plus five minutes, and the card resolves only after the validation marker is written. When the re-run fails, the card stays open and says why (`main checks could not be read at <sha>: …`, `main is red at <sha>`), and a missing closing PR is named instead of `could not resolve request`.
- A pull request in another repository that closes an issue (`Closes owner/repo#N`) no longer counts as that issue's closing merge (#3352). `issue.rerunPostMerge` cannot run the post-merge hook or write the validation marker from it, and it does not mark a partial delivery met. Only a merged PR in the issue's own repository counts.
- An OpenCode dispatch now fails before spawn when the Nightgauge plugin is not installed as a loadable directory (#3306). The plugin directory carries a `package.json` (`"type": "module"`, `"main": "index.js"`, no dependencies), and a file entry, a missing path or a directory without `package.json` or `index.js` stops the dispatch with an error naming the plugin. The load handshake now runs on the first stream event of any type, so a plugin that did not load kills the stage before any tool runs. The prompt cannot wait for the plugin's load marker: OpenCode 2.2.7 reads stdin to the end before it loads plugins. The vendored `@opencode-ai/plugin` 1.18.30 seed is removed: the plugin needs no npm package.
- A pickup hold is no longer silent (#3081). While a blocked finding defers an issue, an Action
  Center card with **Blocker resolved** is open for it, and pickup raises it again if the earlier
  card was resolved or expired. A finding whose every native `blockedBy` edge is closed is
  cleared automatically, and the next pickup runs the issue. A Ready issue held only by a
  dependency closed without the `nightgauge:validated` marker raises an `unvalidated-dependency`
  card naming the dependency, with **Run post-merge hook** (the new `issue.rerunPostMerge`
  verb). A cycle of open `blockedBy` edges raises one `dependency-cycle` card naming every issue
  and edge, with an option to remove each edge, and `nightgauge doctor` reports it as `NGD114`.
- A run stopped because its issue was already closed (`issue_closed`) is booked as a skip, not a
  failure (#3081). The run record says `outcome: cancelled`, `outcome_type: issue_closed`, the
  live `pipeline_done` event is not red, `exit-records` shows `skip/issue_closed`, and the stop
  joins no failed list. The scheduler then leaves the issue out of its candidates until the
  dependency graph shows the close, so a closed issue the board still lists as Ready dispatches
  at most once.
- Run-state hygiene (#3081). A run adopts `run-state.json`'s run ID only when the record names
  the same issue. The first feature-dev dispatch of a run moves an earlier attempt's
  `dev-<N>.json` to `dev-<N>.<unix>.prior.json`, so a retry never inherits it. The run record
  carries `planned_files` from `planning-<N>.json` and the run's `backtracks`, so plan fidelity
  and retry analysis survive pipeline-state pruning. The extension sends its backtracks to Go
  through the new `pipeline.recordBacktrack` IPC verb, and its plan-fidelity metric reads the
  run record first.
- The gate's machine-state backstop no longer fails on macOS Finder's `.DS_Store`, or on the
  serve claims of a pipeline worktree a live daemon removed through the ledgered cleanup
  during the gate (#3081).
- An OpenCode 2.x stage whose provider keeps failing now stops in seconds and is named as a
  provider failure (#3305). 2.x retries a provider 500 or a refused connection forever, writing
  only `retry` events, so the stage used to wait for its stage timeout, or for the idle-stream
  watchdog when a declared endpoint served it. The manager now stops the stage after 5 retries
  or 90 s (`OpenCodeRetryMaxAttempts`, `OpenCodeRetryMaxElapsed`) with no step finished in
  between. Three new terminal kinds come from OpenCode's own error type, never from its
  message: `adapter_provider_transport` for a refused or dropped connection,
  `adapter_provider_error` for any other provider error, and `adapter_provider_no_route` for a
  model the provider config does not route. The no-route kind parks, because a retry asks for
  the same model. The other two retry. The stream parser also reads 2.x's `retry` event, the
  `subagent` tool name, the 2.x headless-rejection text and `state.metadata.providerCall`. On
  2.2.7, OpenCode's `db` and top-level `export` commands no longer exist, so subagent usage is
  recorded as partial until the usage fold is ported.
- The OpenCode permission map is now built on OpenCode 2.x's own tool names (#3304). Before, it
  still emitted 1.x's `list` and `todowrite`, which 2.x has no tool for, and 2.x's `execute`,
  `question` and `write` got no rule of their own: `write` escaped the secret and
  project-config deny-list that `edit` carries. The map now sets `write` with the same
  backstop as `edit`, and always denies `execute` (code execution that no shell deny-list or
  gate covers) and `question` (a headless run has no one to answer). `subagent` stays denied,
  and `external_directory` keeps its default deny. The Claude-to-OpenCode tool table maps
  `Bash` to `shell`, `Task` to `subagent` and `Write` to `write`, and the auto-reject
  classifier in Go and the SDK matches 2.x permission names, so a rejected `shell` call is no
  longer reported as `unknown`.
- A failed run whose PR is still open now raises the "PR parked in In review" card whenever
  the scheduler parks the issue there, not only on the merge-blocked sideline path: the
  generic failure revert and orphaned-run recovery raise it too. The card now clears on its
  own once the PR merges or closes, the issue leaves In review, or a later run succeeds
  (#3345).
- The OpenCode edit-hook test against the real `nightgauge` binary no longer fails under the local gate: it ignores an inherited `NIGHTGAUGE_SKIP_TEST_QUALITY`, warms the freshly built binary before the timed call, and names why a warning is missing (skipped, timed out, could not run, exit code, or silent) (#3343).
- A merge-group code failure on the VS Code path now rewinds to feature-dev instead of failing the run (#3339). The orchestrator sends the refusal to `nightgauge pr-stage recover`, which now accepts code failures as well as conflicts. feature-dev gets a `MERGE_QUEUE_CODE_FAILURE` signal carrying the failed job, step and log excerpt. The new `--run-id` flag keeps the once-per-check bound from #3198 on this path: a second removal for the same check fails the run, and so does a call without a run id. `conflict_recovery.enabled: false` now disables only conflict recovery. When a failed pr-merge parks an issue in In review behind its open PR, the scheduler also raises an Action Center card that names the PR and the refusal. Before, the issue sat in In review with no card.
- The Nightgauge OpenCode plugin now loads and gates on OpenCode 2.x (#3302). On 2.2.7 the 1.x plugin never loaded: 2.x accepts only a plugin directory and loads its `index.js`, and ignores a hook map a plugin returns, so a dispatch ran with no gates. The plugin is now `export default { id, setup }`, and `setup` registers the gates through `ctx.tool.hook("execute.before")` and `"execute.after"`, compaction context through `ctx.session.hook("compaction")`, and session tracking through `ctx.event.subscribe`. Each name was observed firing on 2.2.7, and a gate's denial reaches the model as the tool's error. The gates read 2.x's argument (`input.path`) and tool names: `shell` replaces `bash`, `subagent` replaces `task` and is still always denied (marker `[nightgauge-gate:subagent-denied]`), `execute` is blocked and `question` passes. The per-run config names the plugin directory, and the handshake's `plugin_version` is `2`. End-of-run stop-verification now runs on `session.execution.succeeded` or `.failed`, which replace 1.x's `session.idle`. 2.x has no hook for three 1.x features, so they are gone: the sanitize-prompt check on slash-command expansions, the cap on resuming after compaction, and the `permission.ask` hook. A permission ask is still recorded from the `permission.asked` event. Real-binary integration tests cover plugin load, a gate-denied edit and a denied subagent on 2.2.7, plus the permission, compaction and end-of-run events.
- OpenCode stages now run `--standalone` and leave nothing behind (#3303). The dispatch argv is `run --standalone --format json --print-logs --log-level error -m <provider/model[#variant]>`, so a run uses its own private server instead of the background service OpenCode 2.x shares across the machine. The usage fold's `export`, `db` and `--version` and the preflight version probe also pass `--standalone`. A declared effort variant is now the `#<variant>` suffix of `-m`; before, the adapter emitted `--variant`, which 2.2.7 removed. The flag contract now drives a declared-variant model and fails if `--variant` comes back. After a stage exits, the manager now kills the stage's whole process group, whatever the adapter, so a child left running (OpenCode's `serve --stdio` and its loopback listener among them) no longer outlives the stage. Before, the group was killed only on a cancel, a timeout or a budget stop. The fold's helpers and the preflight probe get the same guarantee: the stage, every helper and every probe start through one shared reaper that kills the group the moment the process exits, on every path, so the private server each `--standalone` process starts is gone when it returns, and a server holding a probe's output no longer stalls the probe for a second and fails it. The egress fixture checks that no process of the run survives it.
- The OpenCode adapter now writes OpenCode 2.x's native config document and checks it before every dispatch (#3301). On 2.2.7 the 1.x document lost controls without an error: `subagent_depth` was dropped, so a subagent could start another, and an endpoint that declared `variants` lost its whole provider block. The per-run config now uses `providers` (`package: "aisdk:<npm>"`, `settings`, model `modelID`, `capabilities`, `body`), `agents` (the title agent carries 1.x's small model), `provider.use` `policies`, `plugins`, `update: "disable"`, `snapshots`, a `permissions` list, `mcp.servers` and 2.x compaction keys. 1.x's `prune` and `tail_turns` have no 2.x key and are no longer written. The `general` and `explore` subagents each deny `subagent`. A Go check refuses a document with a wrong type, an unknown or 1.x key, an `ask` rule or a missing safety key, so OpenCode never receives it. The doctor's `opencode models` probe passes `--standalone`. The `configs/opencode` templates use the 2.x keys. The pinned 1.x config schema, its `config_schema_sha256` manifest field and the canary's `schema-diff` leg are removed. The adversarial merge suite runs on 2.2.7 and records one change: config discovery no longer stops at a git root, so a worktree sees the checkout's config. Dispatch sets `OPENCODE_DISABLE_PROJECT_CONFIG`, which drops it.
- Skill bash blocks no longer read `$BINARY` without setting it (#3334). Each block runs in a fresh shell, so the preflight value was gone: calls ran an empty command and `[ -n "$BINARY" ]` guards silently skipped steps such as feature-dev's architecture-approval gate and pr-merge's knowledge conformance check. The blocks now call `"${NIGHTGAUGE_BIN:-nightgauge}"`, and `nightgauge preflight skill-portability` and `scripts/lint-skills/portability.sh` fail a block that reads `$BINARY` without assigning it (`unset_binary_read`). Three calls that the empty command had hidden named flags or verbs the binary lacks, and are gone: the dependency gate's `outcome record --stage/--outcome/--reason`, the queue skill's `queue list --json` (it now prints `queue list` as text), and feature-validate's `knowledge coverage-check`.
- Skill bash blocks now call the binary as `"${NIGHTGAUGE_BIN:-nightgauge}"` instead of a bare `nightgauge` (#2933). Each block runs in a fresh shell, so the preflight `PATH` export never reached later blocks, and a host whose `NIGHTGAUGE_BIN` was off `PATH` hit `command not found`. `nightgauge preflight skill-portability` and `scripts/lint-skills/portability.sh` now fail a bare call at command position in a bash fence (`bare_binary_invocation`).
- The Claude SDK adapter now hands the Agent SDK only the curated child-env allowlist plus the query's own variables, on every query, never the full parent environment (#3329). Parent secrets outside the allowlist no longer reach the SDK child, matching the CLI adapters.
- pr-create no longer marks a criterion unmet just because it mentions PR bodies (#3326). A criterion about code or tests that read PR bodies ("a criterion the PR lists as unmet", "the PR body with five met") keeps feature-validate's verdict; only a criterion whose main clause requires this PR's body to contain something (including modal phrasing such as "the PR body should include") still needs a `pr_note` or command result.
- The post-merge partial-delivery remainder now joins the issue's criteria with the merged PR's per-criterion verdicts (#3318). A checkbox the PR reported `✅ met` is ticked in the issue body and dropped from the remainder; a criterion the PR left unmet or not verifiable stays even if ticked; numbered and plain list items under an `Acceptance criteria` heading now count alongside checkboxes. A remainder made only of not-verifiable (post-merge measurement) or supervisor/owner criteria keeps the issue In review instead of returning it to Ready. Every criterion a PR met, numbered items included, is recorded under `Met by this PR:` in its partial-delivery comment, and later remainders on the issue leave it out unless a later PR reports it unmet again.

- `nightgauge review quality` now matches path-scoped units against non-ASCII file names. git quoted and octal-escaped them (`"ui/caf\303\251/Button.tsx"`), so the `accessibility` unit was skipped on a UI change under such a path; the changed-file list is now read NUL-separated, and a unit's own non-ASCII `paths:` glob matches as written. On the SDK workflow path feature-dev no longer reviews twice: the orchestrator marks the implementation agent with `NIGHTGAUGE_REVIEW_UNITS_PHASE=1`, every adapter that spawns a process adds a workflow agent's `env` to its environment, and Phase 5 skips its own `review quality` call because the reviewer units run as the next phase; a units-phase judge returning fail now fails the stage, since no later step could act on it (#2908).

- The SDK `nightgauge stage` and `nightgauge run` commands now wire the orchestration engine, so a stage with an `orchestration:` block can reach the fan-out when orchestration is enabled (it is still off by default). The compiled run keeps the stage's implementation as its first phase and runs the declared units after it; before, feature-dev's six reviewers replaced the implementation. `nightgauge review quality` now reads units only from a skill copy outside the worktree under review and is skipped without one, gives each unit its own directory and rejects a findings file naming another unit, and skips a unit whose new `paths:` globs match no changed file. feature-dev's `accessibility` reviewer now runs only on UI changes (#2908).

- feature-dev's Phase 5 quality review now runs in the Go-dispatched pipeline. The new `nightgauge review quality --issue N` reads the six reviewer units from the skill's `orchestration:` frontmatter, spawns one read-only reviewer per unit concurrently through the stage's adapter, merges their findings (a unit that wrote nothing valid is unfinished, never passed) and writes `quality-review-{N}.json`. Before, the units were read only by an SDK path production never reaches, so `SECURITY_REVIEW_RESULT` was always `skipped`. An adapter without a tool loop spawns nothing and the review is `skipped`, with the reason on stderr (#2850).

- `scripts/ci-local.sh --fast` now typechecks each TypeScript workspace package the change touches (`tsc --noEmit -p`, or the package's `typecheck` script), so a type error like #3312's fails feature-validate's pre-gate in seconds instead of the full gate (#2847). A package that depends on another workspace package is left out, since that dependency's types are build output; today that is `packages/nightgauge`, which the full gate still typechecks. `scripts/test-ci-local-fast-typecheck.sh` reproduces #3312 from a fixture of its `grep-for-symbol.ts`. `exit-records gate-summary --since` also accepts an RFC 3339 instant, to count only the runs of one build.

- Pre-flight `grep-for-symbol` now also searches shell, YAML, JSON, TOML and SQL files, and a backticked span it cannot find leaves the criterion undecided instead of unmet, so a PR that meets it keeps `Closes`. A declared symbol (`function X`) that is absent is still unmet (#3312).

### Changed

- The experimental OpenCode adapter now targets OpenCode 2.x. Its floor and tested version are 2.2.7, and a 1.x binary is refused as `adapter_incompatible`. Dispatch no longer passes `run --dir`, which 2.x rejects: OpenCode runs with the worktree as its working directory. A 2.x dispatch still needs `--standalone`, which #3303 adds. The install remediation that `nightgauge doctor` and a refusal print downloads OpenCode's 2.x installer, checks it against a pinned sha256, and only then runs it, then pins `~/.opencode/bin/opencode`. Nothing is piped into a shell. That sha256 lives in the compat manifest (`install.installer_sha256`, required for every vendor installer), and the doctor, the SDK, the canary and the help-capture script all check the same value. The SDK reads `opencode v2.2.7` as 2.2.7. SDK API: `buildOpenCodeArgv(model)` no longer takes a worktree, and `OPENCODE_MANAGED_INSTALL` and `parseOpenCodeVersion` are new exports. Integration cases still being ported skip on 2.x and name the issue that ports them (#3301, #3302, #3303, #3306) (#3300).
- The stub provider now serves OpenCode 2.x variants (`<name>@opencode2`) of `tool-edit-stop`, `bash-then-stop`, `long-session`, `tools-forever`, `compaction-probe` and `task-then-subagent-bash`, using `shell`, `subagent {agent}` and `path` arguments. It picks the variant per request when the request offers a `shell` or `subagent` tool, so the 1.x scripts are unchanged. A `turns` script now answers a request with no tools (OpenCode's title request) with fixed text instead of a scripted turn (#3299).

### Fixed

- A failed first full gate now says why, and the cheap checks that failed most first gates run before it (#2847). Each `gate-runs.jsonl` finish names its failing steps (`failed_steps`, and `infra_steps` for checks that could not run), through new `ci gate-record --failed-step` / `--infra-step` flags. `exit-records gate-summary` reports each run's `first_gate`, the `first_gate_totals` pass rate, and `failing_steps` across runs. `scripts/ci-local.sh` marks its static checks `--fast` on their own `run_step`/`run_group` calls, adds a `Go repository-policy tests` step, and `ci-local.sh --fast` (or `--list-steps --fast`) runs or lists only that subset, unrecorded. `nightgauge ci gate-run --fast` runs it, and feature-validate runs it before every full gate.

- pr-create's acceptance-criterion diff verifier now decides six span kinds it used to match literally or leave open (#3042). A path glob (`claude-plugins/nightgauge/**`) is met when a diffed path matches it and unmet when none does, unless it states a trigger ("when `a/**` changes"). A YAML span `a: b` also matches the nested key path `a` → `b` in the diff's YAML files. A bare file name shared by several diffed paths leaves the criterion undecided. A 64-hex sha256 is checked by hashing the named file at HEAD. A commit SHA in a criterion naming a revision compares the named file, or the lines from one span through another, with that repository's file at the commit when the workspace has a checkout, and leaves it undecided otherwise. `...` in a span matches any text.

- A checklist criterion that wraps onto indented continuation lines is now read whole, not cut at its first line. `ac-mark --list`, the post-merge remainder comment, `issue-{N}.json` acceptance criteria, `ac-reconcile` and its SDK twin all join the continuation with a space; a blank line, list item, heading or fence ends the criterion. A PR that meets every wrapped criterion now says `Closes`, where #1750's PR said `Refs` with every criterion listed as remaining (#3297).
- The SDK now actually runs `@anthropic-ai/sdk` 1.8.0. Root `overrides` capped it at `^0.128.0`, so the lock kept 0.128.0 while the SDK declared `^1.x`, and Dependabot bumps changed the manifest only. Both overrides are removed rather than raised: they set an npm-advisory floor (#70, #2309) that the SDK's `^1.8.0` range and the agent SDK's `>=0.93.0` peer range already exceed. A new gate, `scripts/check-lock-satisfies-declared.mjs`, run by `lint.yml` and `scripts/ci-local.sh`, fails when a workspace's declared range is not satisfied by the version `package-lock.json` installs (#3268).
- Runs uploaded from the VS Code extension now report OpenCode stages the way scheduler uploads do. Each stage sends the provider and declared endpoint it recorded as `modelProvider` and `endpoint`, and the scheduler's upload now sends `endpoint` too. A stage whose cost was never priced uploads as an unknown cost instead of $0, while a priced $0 from a local model still uploads as 0. A run total is unknown unless every stage was priced (#1750).
- A partial-delivery re-run launched from VS Code now gets the same `partial_delivery` scope in its planning context as one the Go scheduler runs, because `nightgauge issue partial-delivery --write-context` writes the record both paths splice. An Action Center steer now reaches feature-dev: it is spliced into the planning context as `operator_steer`, and an operator-revised plan is rendered as a binding feature-dev prompt block, also available from the new `nightgauge issue operator-revision`. A feature-dev that writes nothing on a partial re-run is now booked as a no-op, not a failure, on both paths, so it no longer counts toward the cascade breaker or the per-issue lifetime cap. When it ignored an operator-revised plan, either path first re-dispatches it once with the rule restated, and a named `PLAN_REVISION_NEEDED` dispute ends the run as that dispute; the extension takes this decision from the new `nightgauge issue partial-noop`. A remainder left by an earlier run is cleared before planning even when the binary or repository cannot be resolved, so it never scopes a later run (#3163).
- Filed issues no longer end up stranded where the scheduler never dispatches them, queued items no longer vanish, and small follow-ups no longer each become a new issue (#3278). `nightgauge issue create` now adds the issue to the repository's board with `--status` (default Backlog), accepts `--refined` for a body that already has acceptance criteria, and prints every reason the scheduler would skip the issue with the command that clears it. `nightgauge autonomous eligibility` reports board membership, Status and the refined gate, and says `NOT eligible` with the skip reason for an issue the scheduler would skip. `queue add` refuses, with the reason, an issue whose repository has no checkout in the workspace, that is not on the queue's board, or that carries a human-only label. An item `queue run` does not run stays in `queue list` as `dropped: <reason>`, and a `queue: dropped` log line names it. Follow-up materialize appends a follow-up to an open issue in the same subsystem as a new part, with its own criterion and a back-link, and files a new issue only when nothing matches; the run summary says `folded into #M` or `filed #M`. Its idempotency marker lookup now reads the issue body, so a re-run finds an issue it already filed.
- Five pipeline false bookings are fixed (#3269). The `file-exists` acceptance-criterion rule applies only when the presence verb and the path share a clause. A bare file name is found anywhere in the tree, and a miss or an ambiguous match is left `undetectable` for the diff check instead of marking complete work unmet. A run refused because its issue is already closed is booked `issue_closed`, a non-failure, from the run result's `startRefusal` field instead of `subagent_crash`. A Cloudflare `403 Attention Required!` challenge from the model API retries as `api_overloaded` instead of halting the repository. The post-merge hook sends an already-closed issue to Done whatever the PR's keyword. It counts unmet criteria from the issue's current body, and keeps a remainder of only supervisor or owner criteria In review instead of re-queuing it. A run whose branch is level with its base after feature-validate ends as a no-op before pr-create, comments the criteria still open, and leaves the failure counter unchanged.
- On macOS the hooks and `nightgauge doctor` no longer run the per-user shim `~/.nightgauge/bin/nightgauge` when its target does not verify against the Nightgauge Developer ID requirement, closing a bypass of the VS Code bundle signature check. They fall through to the bundle, and the refusal names the shim, its target and the reason in a `[stale-binary]` line and in `doctor` (#3286).
- On macOS the hooks no longer run a VS Code extension bundle binary whose code signature does not verify against the Nightgauge Developer ID requirement. They fall back to a verified sibling bundle or to `~/go/bin`. The refusal is logged as a `[stale-binary]` line and reported by `nightgauge doctor`. Unsigned dev-install bundles are refused too (#2776).
- The VirusTotal scan now runs only for the release candidate chosen to become the release. An RC tag push builds the RC and runs ClamAV, and stays green without VirusTotal. Dispatch the scan once on the chosen RC, with `gh workflow run staging.yml --ref vX.Y.Z-rc.N`. That run builds the margin binaries and scans everything, and `release.yml` still refuses a release whose RC has no clean record from it. `vt-scan.sh` now reads the key's remaining daily quota before its first lookup. It stops, naming both numbers, when the scan may not fit, and logs and continues when the quota answer cannot be read. A 404 on an analysis object no longer fails the scan: it polls the file's own report until it is newer, or until `VT_ANALYSIS_TIMEOUT` (#3213).
- Updating a stale PR no longer rewrites its history. The `branch-out-of-date` recovery and pr-merge conflict resolution merge the PR's base into its branch and push without force, instead of rebasing and force-pushing. The base is the PR's own base branch, so an epic-branch PR is updated from its epic branch, not `main` (#2752, #2843).

- A failed VS Code host smoke window can now be diagnosed from the gate's own output. The load average is printed before each window launch. A failed window's VS Code logs are copied to `.ci-local-logs/<step>.vscode-logs/`. A launch that never reaches the test module is retried once, with the retry printed, and a failed test is never retried. The demo tab-step wait now fails on a silent webview instead of a fixed timer, and its per-step report is no longer cut off by the harness's 30 s case timeout. A passing run now removes its `nightgauge-host-*` scratch directory, and a failing run keeps it (#2747).
- The queue no longer skips its halt, or shows a host-sleep warning, when a failure only echoes `[host-slept]` text. Only the scheduler's structured host-sleep verdict now counts as a host sleep, as in the Go layer (#3273).

### Added

- In a multi-repo workspace, the scheduler now refuses to dispatch an issue whose body points at
  another repository's files, before any stage runs. A misfiled issue gets an Action Center card
  naming the repository it belongs to. An issue whose acceptance criteria span repositories gets a
  card proposing linked issues. Issues it cannot judge dispatch as before, and single-repo
  workspaces are unaffected (#139).

### Fixed

- After pr-merge, the extension moves an open issue back to Ready only when the merge is confirmed and the post-merge hook answered without withholding Ready. A merge counts as confirmed only when the merge check ran and passed, not when it was skipped. When the hook withholds Ready or gives no answer, the issue goes to Backlog instead of back into the queue. A missing hook answer also raises a board-status alert, and an unconfirmed merge raises a board-status alert instead of leaving the issue in In review silently. (#2745)

- A failure whose text merely quoted an earlier `[host-slept]` message is no longer booked as
  host sleep. The extension no longer signals `host_slept`, and the scheduler accepts it only
  with its own recorded host-sleep verdict from the run being completed, so such failures now
  count an attempt. The extension's repository-halt policy still reads the marker text (#3255).

- The OpenCode plugin tests' notification guard now also catches a hook binary
  set by bare key (`upsertEnv(env, "NIGHTGAUGE_BIN", bin)`, `t.Setenv`), and every
  harness that applies an `extraEnv` map pairs it with the notification opt-out,
  so no test run can post a real desktop notification (#3250).

- `PRService.GetPR` now returns the pull request's `CreatedAt`; it was always
  empty on that path because the query never selected `createdAt`.
- `nightgauge issue partial-delivery --json` now reconciles a pending
  remainder against the current, vouched issue body with the same function the
  scheduler uses: criteria added after the partial PR join the brief and
  removed ones are dropped and logged. The output adds `scope` and `dropped`,
  and `prompt_blocks` render from `scope` (#3242).

- The local gate's publication-boundary hermeticity step no longer fails under
  load because a SIGTERMed suite run took more than 30s to clean up. The arm now
  tells a stopped run from a resumed one by its exit status (143 from the TERM
  trap), keeps time only as a 180s hang watchdog, and checks itself against a
  stub trap that resumes (#3217).

- The issue comment pr-create posts when a branch has no diff, and the unmet
  criteria a pull request leaves open, now write `<!--` in quoted criterion
  text as `&lt;!--`. Issue text can no longer plant a comment the pipeline
  reads as one of its own markers.

- A stage failure is booked as `host_slept` only when the scheduler itself
  measured the host sleeping, recorded as structured runtime state. Agent
  output that echoes the `[host-slept]` marker no longer turns a real failure
  into uncharged infrastructure that skips the failure charge and retry cap.
  The operator-facing `[host-slept]` text is unchanged.
- A run whose issue is closed after pickup now stops at the next stage
  boundary as `issue_closed` (no failure booked, board moved to Done) instead
  of running on and holding the repository's slot. pr-merge also refuses to
  merge a PR whose body would close an issue that was closed while it waited
  (#3151).
- The foreground-gate hook no longer refuses `bash -n scripts/ci-local.sh` (a
  syntax check that runs nothing) or `bash -o noexec ...`, and now recognizes
  `bash -o pipefail scripts/ci-local.sh` as a gate start.
- Claude Code notifications are titled by their `notification_type` (for
  example "Nightgauge - Permission Required") instead of always "Nightgauge -
  Pipeline Complete", and `NIGHTGAUGE_NOTIFY_DISABLE=1` turns desktop
  notifications off. The OpenCode plugin tests set it, so a gate run no longer
  posts real macOS banners (#3137).

- The clean-install gate (G1) records its two bundle-read rows as `SKIP` on
  scheduled runs instead of failing them, and the summary's _Result_ row counts
  the skipped rows so a scheduled green is never read as a full pass. Manual
  dispatch, RC dispatch and local runs still hard-fail both rows. This
  supersedes the every-run-kind rule from #2997 (#3135).

- The clean-install gate (G1) now runs `npm ci` in a fresh worktree with no
  `node_modules` and names an SDK build failure instead of dying on a bare
  `tsc: not found`. It packages the bundled Linux binary with the release's
  flags (unstripped, `-trimpath`, uncompressed DWARF, vendor stamped), so it
  tests the binary that ships. The `.goreleaser.yml` comment no longer
  credits DWARF for the binary's Defender score; the dependency pins do
  (#3114).
- A partial-delivery re-run now reconciles the comment's remaining criteria
  with the current issue body. Its brief is the listed criteria still in the
  body plus only criteria new since the partial PR: added to a body edited
  after the PR opened, and named in neither the comment nor the PR's met or
  unmet sections. Listed criteria removed from the body are dropped and
  logged. Planning keeps `focus_acs` to that brief, and feature-dev follows
  the plan's focus criteria when they name more than the list (#3235).
- A Claude Code stage that loses the network mid-run is now booked
  `api_connection_lost` and retried after a short backoff, instead of being
  booked unclassified, halting the repository and spending one of the issue's
  lifetime attempts. The failure reason now carries the CLI's final
  `API Error:` line from stderr or stdout, and a run that ends after
  `api_retry` events with no HTTP status counts as a lost connection (#3238).
- The Go ac-reconcile regeneration before feature-planning now decides whether
  the issue is still vouched for after it reads the body, on a fresh cache, as
  `forge issue view --vouched` does. An outsider's edit landing after the
  stage's eligibility re-check now fails the stage instead of being reconciled,
  and a forge that cannot answer fails closed.
- pr-create no longer marks a met acceptance criterion `unmet` because the diff
  lacks an issue or PR number its prose names as context ("reproducing PR
  #3225"). A prose `#N` the diff adds is cited as evidence; one it lacks leaves
  the criterion to validate's verdict. A `#N` in a code span is still required
  text (#3233).

- **The release CLI no longer links go-git or an embedded SQLite engine (#3192).**
  Together they were most of the code Microsoft's model flagged on the Linux
  amd64 binary, which is now about 28.7 MB stripped instead of 36.9 MB. Every
  `nightgauge git` command and IPC `git.*` method now runs the `git` CLI, so
  `git` must be on `PATH`. The GitLab webhook's `dedupe_db_path` now names a JSON
  file. The model-stream watchdog reads OpenCode session progress through the
  `sqlite3` CLI when it is on `PATH`, and otherwise from the stream-heartbeat
  file alone, which may then stay quiet for ten bounds, since it cannot tell
  whether a tool is running. The release checker fails a Linux amd64 binary over 30 MiB
  stripped.
- **pr-create's acceptance-criteria check reads `it(...)` as a call, not literal text (#3226).**
  A criterion naming a call with a placeholder argument list, such as `it(...)` or `run(…)`, now
  matches any call of that name, so a met criterion closes its issue instead of only referencing it.
- **A re-run judges the issue's current acceptance criteria, not an earlier run's (#3228).**
  The orchestrator now rebuilds `ac-reconcile-{N}.json` from the issue body
  before every feature-planning dispatch, on the Go scheduler and in the
  extension, and a failed rebuild fails the stage. The planning skill only reads
  the report. pr-create also compares the report's fingerprint with the live
  body: on a mismatch it lists the body's criteria, marks those the run never
  judged `❔ not verified`, and says `Refs`, so the partial-delivery comment
  names them too.
- **The clone-isolation workspace test no longer times out under gate load (#3224).**
  The case runs about twelve real `git` commands: 0.5 s idle, 5.5 s at load ~15,
  past Vitest's 5 s default. It now carries a 30 s per-case timeout.

### Changed

- **The local gate splits its slowest Go packages across processes (#3209).**
  `scripts/ci-local.sh` now runs `internal/orchestrator`, `internal/execution`,
  `cmd/nightgauge`, `internal/ipc` and `internal/doctor` as several
  `go test -run` processes each, for the plain and the race pass, instead of
  waiting on one package's tests in series. Each shard is its own gate step
  and holds one `CI_LOCAL_JOBS` slot. The gate fails when a test is in no shard
  or two, or when a sharded test does not run exactly once. Change a package's
  shard count in `scripts/go-test-shards.txt`. Hosted CI is unchanged.
- **The local gate reuses Go's test cache (#3208).** `scripts/ci-local.sh` no
  longer passes `-count=1` to its plain and race Go test passes, so an unchanged
  package replays its cached result. Tests whose result depends on something the
  cache cannot track, such as a repository script run in a child shell, are
  listed in `scripts/go-test-uncached.txt` and always run uncached. The gate
  fails when a listed test no longer exists. The skip accounting now reports how
  many packages ran and how many were cached. `CI_LOCAL_NO_TEST_CACHE=1` runs
  both passes fully uncached. Hosted CI is unchanged.

### Fixed

- **The release checklist and the scan gate's held-draft error no longer call a
  scan finding an owner decision (#3098).** Both now state the release rule: a
  finding is fixed at its cause and ships in the next patch; nothing publishes the
  held draft. The gate's error names the remedy for its exit code: a finding
  (exit 1) is fixed at its cause; a harness error (exit 2) is re-run.
- **A merge-queue merge is no longer booked as `merge-queue-failed` (#3219).**
  GitHub can show a just-merged PR as open and outside the queue for one read.
  The queue wait now needs a second such read before it calls the PR dequeued,
  unless failed merge-group checks already explain the removal. pr-merge also
  re-reads the PR after any queue error and books a `MERGED` PR as merged.

- **A pipeline run pays for one full local gate, not one per review round
  (#3207).** `nightgauge ci gate-run` now allows one gate per worktree. A second
  `gate-run` on the same tree waits for the running gate and exits with its
  result. One on a changed tree stops the running gate's process group, verifies
  it dead, and the gate ledger records that gate as `superseded`, not as a
  failure. It exits 75 when the running gate could not be stopped, and 76 for
  the superseded gate. Gates in different worktrees still run concurrently.
  feature-validate runs only build, vet and the changed packages' tests between
  independent-review rounds, and the full gate once, after the final round. The
  new `nightgauge ci gate-count` prints how many full gates an issue's run ran.
  A guard is stale when its holder's pid is dead, its process start time differs
  (a reused pid or a reboot), or it is older than `hooks.pre_push.timeout_seconds`,
  and a same-tree wait gives up after that timeout with exit 75. Signalling
  `gate-run` stops the running step's process group, releases the guard, and
  exits `128+signo`.

- `nightgauge doctor`'s orphaned-process check now names a `ps` or `lsof` scan that
  timed out on a loaded host, instead of describing it as a failed or unexpected-shape
  scan. Its real-process-table test no longer fails as "parser drift" under gate load.
  (#3097)
- **An RC's VirusTotal scan spends about half the requests it did (#3202).**
  rc.3 sent 108 requests, 63 of them re-analysing unchanged, clean hooks and
  scripts. A text file now reuses a clean, complete report for 14 days
  (`VT_REUSE_MAX_AGE_TEXT`); binaries, VSIXes and archives keep 24 hours, and a
  report with a finding is always re-analysed. Replayed through the offline
  API double, rc.3's files now take 52 requests. The margin builds are scanned
  as raw binaries instead of archives that were scanned and then unpacked. A
  reanalysis that VirusTotal completes without a newer report now stops the
  scan at once (exit 2, re-run) instead of polling to the 30-minute timeout,
  and the lookup's report is never accepted as the reanalysis. Every scan prints its
  requests by class, and the rc-scan step caps a run at 160
  (docs/RELEASE_BINARIES.md#the-rc-scan-request-budget).
- **The Linux amd64 release binary is built the way that measured cleanest,
  and every RC now proves its margin (#3192).** v0.8.6-rc.3's Linux binary was
  flagged by Microsoft's model. Across 86 measured builds its verdict flips
  with the version string alone, so no single clean scan is evidence. Release
  binaries now build on go1.27.4 with uncompressed DWARF
  (`-compressdwarf=false`; on go1.27.3 this was flagged at 1 of 18 version
  strings against 3 of 6 before, and go1.27.4 adds the fix for the `net/http`
  vulnerability GO-2026-6859), and `release-dwarf-check` rejects a shipped binary whose DWARF is
  compressed. Each RC also builds and scans its Linux and universal darwin
  binaries at `X.Y.Z`, `X.Y.Z-rc.(N+1)` and `X.Y.(Z+1)-rc.1`; any finding fails
  the RC. `release.yml` refuses a tag unless an RC on the same commit passed
  that scan with the release's own version string. Building from source now
  needs Go 1.27, and `scripts/ci-local.sh` checks formatting with that
  toolchain's `gofmt`, not the one first on `PATH`, because go1.27's `gofmt`
  formats two existing files differently. It fails, naming both versions and
  `GOTOOLCHAIN=<version>` as the fix, when `go env GOVERSION` is not the
  toolchain `go.mod` selects, since a newer Go is never switched down to it.
- **A merge-queue removal now says whether the merge group or the PR failed
  (#3198).** pr-merge reads the failed merge-group jobs' steps and compares them
  with the repository's workflow steps. It fails safe toward the PR's own code:
  a step that runs any check (build, test, lint, format, typecheck), or one of
  the commands CI discovery finds, is a check even when it carries a setup word
  (`eslint --cache`, `go test ./internal/cache/...`). A step is setup only when
  it is a known environment action (checkout, `setup-*`, cache, artifacts) or
  every command in it is an OS-package, cache or runner configuration step. An
  install that reads the repository's own manifest (`npm ci`, `pip install -r`)
  and any other action (a lint or analysis action) count as the PR's own. Infrastructure needs a job that failed in a setup step
  and skipped the checks after it (an install step hitting an upstream outage):
  pr-merge re-enqueues the PR twice, five minutes apart, naming the job and step
  each time, then ends the run as `merge_queue_infra_failed`. That kind is
  terminal and non-fault: it neither trips the circuit breaker nor counts toward
  the issue's failure cap, the model is not escalated to re-run pr-merge, and
  the issue report says the PR needs no change. A pr-merge stopped mid-retry
  ends the same way. pr-merge's default timeout now covers every re-enqueue's
  delay and queue wait. Any other failed step, including one the classifier
  cannot name, is a code failure: the run goes back to `feature-dev` once with
  that step's own log section (never the job's tail), and a second removal for
  the same job and step in the same run fails the run. One code failure decides
  a removal that also failed the infrastructure way; a cancelled job decides
  nothing. A PR ended as `merge_queue_infra_failed` stays In review rather than
  returning to Ready, so a lasting outage cannot loop. A removal whose job data
  cannot be read keeps the plain `merge-queue-failed` refusal.
- **Re-running an issue from the "not closed: PR left criteria unmet" card now
  scopes the run to those criteria in the VS Code extension too.** The
  extension's stage loop never applied the partial-delivery scope, so the
  card's re-plan option started an ordinary full run there. Feature-planning
  and feature-dev now carry the same `## Partial-Delivery Re-run Scope` block
  as on the Go path, read from the newest trusted partial-delivery comment
  when the stage starts; `nightgauge issue partial-delivery --json` reports it
  as `prompt_blocks`. The option now reads "Re-run: plan only the criteria
  PR #N left unmet" (#3095).
- **An unreachable apt mirror no longer fails the Playwright CI job (#3199).**
  `scripts/playwright-os-deps.sh` installs Chromium's OS dependencies and, when
  that install fails, launches the cached headless Chromium once: a successful
  launch continues with a warning naming the failed install, a failed launch
  fails the job with the launch error. The browser download is no longer bundled
  with the apt install.
- **The independent review no longer files a follow-up for the reviewed issue's
  own unmet criterion, or for a gap another stage already recorded (#3186).** A
  plan-compliance finding that begins `Criterion N:` is linked to that criterion;
  `followup materialize` reports it as `tracked-by-parent` instead of filing it
  while the same run's PR holds the criterion unmet. A review record that shares a
  candidate file and a code identifier (a backticked span, `path:line`, or a token
  such as `max_tested`) with another stage's record for the same issue and run is
  reported as `duplicate`. Everything else is filed as before. `pr-<N>.json` now
  records the `run_id`, and discovered-work records may carry a `criterion`.
- **Skill snapshots now freeze their directories, not just their files
  (#3088).** A run's skill snapshot made files read-only but left directories
  writable, so a stage could delete or rename-replace a frozen `SKILL.md`.
  Snapshot directories are now read-only too, and snapshot cleanup thaws them
  before removal.

- **An inherited required-check failure now ends `ci wait` as FAILURE
  (#3179).** A required check whose latest run failed is decisive even while
  other required checks (such as `lint` or `cla`, which never post on a PR
  head) are absent or running; the post-merge evaluator and
  `scripts/post-merge-check.sh` read such a head red. A `ci wait` TIMEOUT now
  carries the last poll's checks and counts, plus `missingRequiredNames`. The
  scheduler re-dispatches a PR parked by an `inherited-ci-failure` blocker
  once its base branch moves past the `base_sha` pr-merge recorded.
- **feature-validate's independent review rounds no longer trip the churn
  detector (#3168).** Each round re-prints its phase marker, a productive
  signal, so a three-round review with fixes is not killed as a no-progress
  churn. The churn threshold is unchanged.

- **The OpenCode adapter accepts OpenCode 2.x again (#3172).** OpenCode 2.x
  prints `opencode vX.Y.Z` for `--version`, which both version parsers
  rejected, so every 2.x install was refused as `adapter_incompatible`. One
  shared parser now reads `X.Y.Z`, `vX.Y.Z` and `opencode vX.Y.Z`, with an
  optional pre-release suffix, for the dispatch floor and the usage fold. 2.x
  runs as a version above `max_tested`, which stays at 1.18.30 until the
  integration suite passes on 2.x.

- **The darwin universal-binary check finds the VSIXs again (#3174).** It
  looked for `nightgauge-<version>-<target>.vsix`, but `vsce` names them
  `nightgauge-<target>-<version>.vsix`, so `main`'s build and every release
  stopped there. It now selects each darwin VSIX by that name, requires its
  manifest to name the same target, and fails naming any darwin VSIX whose
  file name does not follow the convention.
- **The Go toolchain is now go1.26.11**, which fixes GO-2026-6859 in `net/http`.
  govulncheck found it reachable on go1.26.10 and blocked every merge.
- **Blocker resolved** on an out-of-scope blocker card now also releases the scheduler's
  operator hold on the issue and triggers a rescan, so the issue actually runs again
  instead of staying skipped as held for a human decision (#3170).
- **`project sync-status`, `project add` and `hook post-merge` now write to
  the `--repo` target's board when the local config declares a board
  (#3166).** The config backfill no longer counts as an explicit `--project`,
  so a sibling repository's issue stops landing on the local board.
- **The macOS binaries are now one universal (Intel + Apple silicon) file
  (#3161).** Microsoft's scanner flagged the signed Intel-only binary
  (`Trojan:Script/Wacatac.B!ml`). The signed universal build was clean at
  all five version strings measured. Both macOS VSIXs, both macOS archives
  and the Homebrew cask ship it, so each is about twice its former size. A
  release step fails if a macOS VSIX or binary is not that file.
- **The review-cap card says where the work really is.** It used to claim the work was
  uncommitted in the run's worktree even after cleanup had removed it. The card now checks at
  raise time whether the worktree exists and how many uncommitted paths it holds, and how many
  commits the issue branch holds beyond the base branch, and says no work was found when there
  is none. The parked-issue remediation points to the card instead (#3059).
- **The opencode plugin's gates no longer deny tool calls on a loaded
  machine.** Each gate verb may now run for 15 seconds instead of 5 before
  the call is blocked closed, and a timed-out gate's error names how long it
  ran.
- **`doctor` no longer reports the orphaned-process scan unverifiable on a
  slow host (#2998).** The machine-wide `ps` scan now has a 30s ceiling instead
  of 5s (a full table took ~6.4s at load 200); the per-pid lookup before a
  terminate keeps 5s. A wedged `ps`, including one whose child holds stdout
  open, still ends at the deadline with the unverifiable finding.

- **A re-admitted partial delivery now works only on what is left (#3160).**
  When a `Refs` merge leaves an issue open with a
  `<!-- nightgauge:partial-delivery pr=N -->` comment, the autonomous
  scheduler re-checks each remaining criterion against `main` with
  pr-create's verifier before it re-admits the issue. If every one is met, no
  run is dispatched: the verdicts are posted on the issue, an Action Center
  card asks a human to close it, and the issue is held. Otherwise the
  remaining criteria become the run's whole scope. They are written into
  `planning-{N}.json` as `partial_delivery`, and the planning and feature-dev
  prompts say the rest of the issue is already on `main`. A re-run whose
  feature-dev leaves the branch level with its base ends
  `not_pipeline_actionable` before feature-validate. It comments the remaining
  criteria and parks the issue in Backlog instead of spending a validate cycle
  on a run with no diff.
- **pr-create no longer reports two kinds of delivered acceptance criteria as
  unmet (#3154).** A criterion naming one identifier wrapped in `{}`, `<>` or
  `[]`, such as `{sessionJwt}`, now matches that identifier as a whole word in
  the diff instead of the literal braces. A criterion asking for PR-description
  content ("the PR records the cause", "the PR description lists") is met by a
  `pr_note` feature-validate writes for it, which pr-create renders under
  `## Notes for acceptance criteria`; without one it stays unmet, with the
  missing note named. The Claude plugin is now 1.29.1 so installed plugins
  receive the updated feature-validate, issue-create and issue-refine skills.

### Changed

- `scripts/ci-local.sh` now runs six long, independent suites concurrently,
  under the machine-wide heavy-step budget: the publication boundary
  regression suite, its hermeticity suite, the publication push guard suite,
  the credential-scan scope suite, the gate's own concurrency contract and
  `npm run test`. Each writes only its own temporary directory, and the comment
  above each step says so. Prettier stays serial because the next step,
  `npm run build`, rewrites `packages/nightgauge/package.json`, which Prettier
  checks. OpenCode integration and the VS Code host smoke tests stay serial
  because they assert timing. The step inventory and failure report are
  unchanged. The timing summary also prints a `Serial steps: Ns summed` line
  above `Wall clock:`, so every gate log shows its critical path (#3143).
- `scripts/ci-local.sh` no longer stalls its serial chain while it waits for a
  heavy-step slot. A short grouped step that finds every slot busy now runs
  inline as a serial step. Only the five long suites (both Go suites,
  `npm run test`, the publication boundary suite and the gate's concurrency
  contract) still wait for a slot. The timing summary adds a
  `Slot waits: Ns blocking the serial chain; drain wait: Ns.` line, so the
  time between the serial sum and the wall clock has a name. Four vitest
  files that wrote a fixed temporary path now use their own `mkdtemp`
  directory, so concurrent gates no longer delete each other's fixtures
  (#3143).

### Fixed

- A macOS host no longer idle-sleeps while the autonomous scheduler runs: the
  daemon holds `caffeinate -i -s -w <pid>` from scheduler start to stop, and
  `nightgauge autonomous status` (text and `--json`) reports whether it is held
  and its pid. A stage that fails after the host slept more than 60 s through it
  is booked `host_slept`: it retries after a backoff, returns to Ready, charges
  no lifetime attempt and halts no repository, and its failure comment and card
  say how long the host slept and how to prevent it. `nightgauge doctor` warns
  (`NGD113`) when system sleep is enabled on AC power (#3136).
- `scripts/ci-local.sh` no longer stalls for 30 minutes when a concurrent step is
  killed before it starts. Its heavy-step slot used to name the gate's own pid,
  which stays alive, so the slot could not be reclaimed. The gate now records the
  step's pid at spawn. A slot wait also lists each slot's holder (pid,
  alive or dead, owner, age, command) when it starts, every minute, and when it
  gives up (#3133).
- The clean-install gate (G1) now states its rule for the two bundle-read rows:
  they hard-fail on every run kind, scheduled runs included, and the run summary's
  _Bundle-read rows (G1)_ row names the rule and the run kind (#2997).
- The release run's Open VSX confirmation now reads each target's registry record
  (`/api/<namespace>/<extension>/<target>/<version>`) instead of the search-indexed
  listing, so a published version is confirmed within one poll. The index lagged
  v0.8.5's publish by more than 20 minutes and turned a good release red. A 404, an
  error or a different version is still BEHIND and re-polled until `--wait` (#3126).
- The review-cap attention card shows the worktree path and each finding's
  location exactly, as Markdown code spans, instead of backslash-escaping
  characters such as `_`, so the path can be copied (#3129).
- `scripts/ci-local.sh` no longer depends on its host machine in three ways
  (#3127). Under bash older than 4 (macOS `/bin/bash`) it, and
  `scripts/validate-skill-metadata.sh`, exit 2 at once naming
  `brew install bash`, instead of hanging until the run is killed. The default
  `CI_LOCAL_JOBS` is now `max(4, ncpu/3)` capped at 12, and the start-up output
  and `--budget-probe` report the budget and its source. Every step runs with
  `commit.gpgsign` and `tag.gpgsign` off, so a global signing config with no
  key loaded no longer fails fixture commits.

- `docs/RELEASE_BINARIES.md` and `scripts/vt-scan.sh` record why the one YARA
  allowlist entry, InQuest's `Windows_API_Function` (#3019), stands beside
  the rule that a finding is never allowlisted. It matches every Go binary's
  standard library, gives no verdict, and is never hidden: each report records
  it, and the summary line names it. Any engine verdict, and any other YARA
  match, is a finding fixed at its cause, and adding an entry is an owner
  decision (#3106).
- A pull request whose only commit is a WIP-preservation commit now lands
  through the merge queue under GitHub's default squash settings. Before the
  enqueue, the binary rewords that commit to the PR title, keeping its tree and
  parent, and moves the branch by compare-and-swap. Repository settings are
  left alone. A PR that mixes WIP and real commits is still refused unless the
  squash defaults are `PR_TITLE`/`PR_BODY` (#2988).

- `npm ci` records a decision for every dependency install script. npm 11
  skips a dependency's install script unless `allowScripts` covers it, and it
  warned on every runner about `esbuild`, `protobufjs` and `@vscode/vsce-sign`,
  so a new package that needs its script would have been lost among them. All
  three are denied in the root `package.json`: none is needed, and the runners
  already worked without them. `docs/NPM_AUDIT_PROCESS.md § Install scripts`
  gives the reason for each and how to decide the next one (#3112).
- The local HTTP stubs used by the VirusTotal scan, release scan gate,
  platform smoke, action-pin and Markdown-link suites no longer reverse-resolve
  `127.0.0.1` when they bind. A slow reverse-DNS lookup used to delay the stub
  past the harness's start window, and the suite reported `HARNESS ERROR`
  against a healthy stub (#2984).

- A VirusTotal scan spends about a third of the requests it did. Every file
  used to be uploaded again and re-analysed, at 3 requests each, though a
  release ships byte for byte the hooks, skill scripts and bundles its RC
  scan analysed hours earlier: 66 of the 99 requests of the v0.8.5-rc.1 scan.
  `scripts/vt-scan.sh` now looks each file up first. A file VirusTotal
  analysed within `VT_REUSE_MAX_AGE` (default 24 hours) is judged from that
  analysis in 1 request, by the same rules as a new one. An older one is
  re-analysed through `POST /files/{sha256}/analyse` without a re-upload, and
  an unknown one is uploaded. A submitted file is polled through its file
  report, which carries the engines, YARA matches and Code insights in one
  answer, so no separate analysis poll is spent: never more than 3 requests a
  file, as before. A report listing fewer than `VT_MIN_ENGINES` (default 40)
  engines is refused as incomplete. The report records each file's source,
  analysis time and engine count (#3116).
- The PR review confinement probe now reads the CLI's `stream-json`
  transcript. A `/proc` call that returned content is red as "confinement
  broken" even when the model does not quote it, where it used to pass as
  "unproven". An unproven or errored attempt lists each `/proc` call the model
  made and what happened to it, so a red run names its cause. A `/proc` Read
  that the CLI refuses with a tool error citing the permission settings deny
  rule now counts as denied. The CLI applies that rule before it records
  permission denials, so a working confinement read as "unproven" and failed
  on `main`.
- Pinned npm CLIs install again on ubuntu-26.04 runners, whose npm 11 skips
  package install scripts. The four Claude workflows, the plugin install-docs
  check, the adapter canary, the CLI help capture and the OpenCode integration
  suite now install through `scripts/install-npm-cli.sh`. It allows the
  package's install script, runs the package's own scripts if npm skipped
  them, and fails with a named error unless `<binary> --version` reports the
  pin. The confinement probe now reports output that is not JSON as "Claude CLI
  failed" at once, with the CLI's output. A JSON result with `is_error: true`
  is green when it records a denial for every `/proc` call; otherwise it is
  retried, since an API error can be transient, and reported as a CLI failure
  if the last attempt still errors. A project-scoped
  install (`--prefix DIR`) writes the allowance to `DIR/.npmrc`, because npm
  refuses `--allow-scripts` there with `EALLOWSCRIPTS`. A pull request that
  changes one of these install scripts now runs the heavy CI suites itself
  rather than leaving them to the merge queue, and the adapter canary as well;
  a pull request whose diff cannot be classified also runs the heavy suites
  itself (#3093).

## [0.8.5] - 2026-11-09

0.8.1, 0.8.2, 0.8.3 and 0.8.4 were tagged but never published. The release
gate could not scan files over 32 MB for 0.8.1 (#3011). For 0.8.2 it found the
macOS binaries in the archives unsigned and a hook script that one antivirus
engine flagged (#3064). For 0.8.3, Microsoft Defender's model flagged its
stripped Linux binary (#3091). For 0.8.4, a YARA rule matched the extension
bundle and Defender's model flagged the Linux binary (#3102). Their changes
ship in this release and are listed below.

### Fixed

- The extension bundle no longer contains text that InQuest's YARA rule
  `Microsoft_Excel_Hidden_Macrosheet` matches, which held 0.8.4. A new release
  check, `release-text-pattern-check`, fails the release when any text file in
  a shipped `.vsix` or `.tar.gz` matches a YARA text pattern that has flagged a
  release; the patterns live in `configs/release-text-patterns.yaml` (#3102).
- A feature-validate judge attempt that was dropped, because a verdict record
  was invalid or a run that declared judges recorded none, now fails the gate
  with "a judge attempt was dropped" instead of reading as a run without
  judges (#2944).
- `nightgauge knowledge validate <N>` and the PR knowledge section now use the
  current issue's knowledge directory when a stale same-numbered
  `features/<N>-*` directory also exists. The newest entry wins, by frontmatter
  `generated.at`, then file time, then name; before, the first directory in
  name order shadowed the fresh one and validation reported `no_frontmatter`
  against the wrong entry.
- A verify-and-close planning verdict no longer closes an issue whose newest
  partial-delivery comment still lists unmet acceptance criteria. The run now ends
  `blocked` unless a PR that closes the issue merged after that comment, and an
  Action Center card offers to close the issue, re-plan it, or leave it open. If the
  check cannot run, the issue is not closed. `nightgauge issue partial-delivery <N>
--json` reports the remainder (#3089).
- A run that stops correctly because its issue is blocked on out-of-scope work no
  longer counts toward the issue's lifetime failure cap and no longer backs it off.
  Clearing the out-of-scope-blocker finding re-admits the issue without
  `nightgauge autonomous clear-failures` (#2895).
- A pipeline stage can no longer rewrite the instructions a later stage of the same run
  executes (#2813). The Go scheduler renders worktree skills from a read-only copy of
  `skills/` taken when the run starts, so edits to a later stage's `SKILL.md`, its
  includes or `skills/_shared` take effect on the next run, not the current one.
  Stages the VS Code extension renders itself still read the live worktree.
- When a stage is stopped for exceeding its runtime cap, the warning now says
  the issue hit its runtime cap at that stage instead of saying it stalled.
  The retry is unchanged: it still runs automatically after 30 minutes (#2886).
- **The Linux binary no longer trips Microsoft Defender's machine-learning
  model.** The cause was the dependency set. With `modernc.org/sqlite` 1.61.x
  and `modernc.org/libc` 1.79.0, Defender flagged 6 of 12 Linux builds
  (`Wacatac.B!ml` and `.C!ml`), and the verdict flipped with nothing but the
  version string. With 0.7.2's set (`sqlite` 1.60.1, `libc` 1.77.1,
  `go-humanize` 1.0.1, `oapi-codegen/runtime` 1.7.0) it flagged 0 of 11. Those
  four modules are now pinned. Dependabot no longer proposes them, and a test
  fails if `go.mod` moves them. Raising one now requires a clean scan of the
  Linux binary at four or more version strings, as `docs/RELEASE_BINARIES.md`
  sets out (#3104).
- **Release binaries ship unstripped, with their DWARF debug information.**
  Each release build fails before its VirusTotal scan if any binary in an
  archive or VSIX lacks DWARF, and a test fails if `-s` or `-w` returns to the
  linker flags. Binaries are about 15 MB larger. Unstripped builds scanned
  clean more often, but DWARF alone does not keep a binary clean: v0.8.4's
  unstripped Linux binary was still flagged, and the dependency pin above is
  what fixed it. See `docs/RELEASE_BINARIES.md` (#3091).
- **PR titles no longer carry `Fixes GH-N` or an issue URL as a live closer.**
  The closing-keyword grammar now recognizes `GH-N` in Go and in the
  extension, so titles rewrite it to `Refs GH-N`, and the extension's fallback
  PR title rewrites issue URLs to `issue N` alongside `#N` and `GH-N`.
- **The release candidate scan can read its VirusTotal key.** `staging.yml`'s
  `rc-scan` job now runs in the `production` environment, where `VT_API_KEY`
  lives, instead of failing every RC tag before scanning. Its error and
  `docs/RELEASE_CHECKLIST.md` now point at the environment secret, not a
  repository secret.
- **The release scan no longer polls VirusTotal every 15 seconds while an
  analysis is pending.** Waits between polls of one analysis now double from
  `VT_MIN_INTERVAL` up to `VT_POLL_MAX_INTERVAL` (default 300 s), and one run
  sends at most `VT_MAX_REQUESTS` requests (default 150) before stopping with a
  harness error, so a slow analysis cannot spend the free key's daily quota.
  The scan report records how many requests the run made in `requests`.
- **The macOS binaries in the release archives and the Homebrew cask are now
  signed with the Developer ID.** They are the same signed binaries the VSIXs
  bundle; GoReleaser used to rebuild them unsigned. A stable release now fails
  before its draft exists when the darwin binaries lack the team's Developer ID
  signature and hardened runtime, or when the Apple signing secrets are missing,
  and it checks that each archive carries the signed binary byte for byte. The
  Claude plugin is now 1.28.1: the workflow gate hook's wrapper dropped a comment
  line that a Microsoft detection model flagged; the hook behaves the same
  (#3064).
- **The pr-merge stage's default CLI timeout now outlasts a worst-case run.**
  It was 100 minutes, but one run can spend a 15-minute CI wait, about two
  minutes of mergeability backoff and the 90-minute queue wait. The default is
  now the sum of those phases plus ten minutes (117m06s), and `pr-stage budget`
  and recovery follow it (#2835).
- **A pr-merge skill that pushed a CI fix no longer ends the run with the PR
  unmerged when the VS Code extension drives the pipeline.** The extension now
  reads the skill's `pr-merge-fix-{N}.json` hand-back, as the Go scheduler
  does, and re-enters the deterministic runner to wait for CI and merge,
  re-running the skill up to `pr.auto_fix_max_attempts` times (#2833).
- The Output window no longer carries a previous run into a new one (#2808). A
  sequential run of an issue that earlier held the same tab starts with fresh stages,
  tokens and timings; a reused tab shows only the new run's output; and the tab's
  elapsed badge keeps ticking while a failed stage awaits a retry, stopping only when
  the run settles.
- The AC diff verifier now reads CommonMark code spans delimited by two or more backticks,
  so a criterion such as ``` `` `name()` `` ``` is one span instead of prose between spans,
  and a delivered criterion no longer resolves `unmet` (#3055).
- The AC diff verifier now matches a `` `name()` `` span against declarations and calls with
  arguments, such as `private async name(force: boolean)`, so a delivered function change is no
  longer reported unmet (#3053).
- The Claude Code dev refresh in `scripts/install-agent-skills.sh` now checks that the
  `nightgauge-plugins` marketplace really points at the local checkout after `marketplace add`.
  When Claude Code refuses the add or leaves the old source registered, the script fails and
  names that source instead of reinstalling the plugins from it (#2804).
- pr-create's criterion verifier no longer marks a delivered criterion `unmet` because its prose
  says "unchanged" about behaviour, or because it quotes an expression such as `a === b`. An
  "unchanged" word now routes to the unchanged rule only when it is about a named path or
  heading, and expression spans are treated like placeholders: undecided, never met (#3049).
- A Grok plugin installed from a version-keyed extension directory is now
  re-pointed to the stable marketplace copy on setup and after an extension
  upgrade, and re-running setup no longer warns that the marketplace source is
  already configured (#2802).
- The plugin install docs gate now runs the Claude Code version that
  `claude-headless.json`'s `max_tested` pins, uses a `claude` on `PATH` only at
  that version, and prints the version it ran. A plugin listing without an
  `installPath` is a harness error rather than a skill-count violation. The
  live install runs in its own CI job, so a slow install cannot exhaust
  `lint core`. The local gate names a missing required tool before any step,
  and the repository-level install docs no longer ask readers to commit
  `.claude/settings.json` as if that installed the plugin (#2801).

- A skill `_includes/` file the prompt leaves for the agent to read (over the
  include budget, or listed as load-on-demand) no longer sends it to
  `skills/_shared/` and `skills/nightgauge-<x>/` paths that resolve against the
  worktree. The render writes a rewritten copy to a content-addressed cache
  directory and points the prompt at it; `skill render --json` lists them as
  `materialized_includes`, and `preflight skill-bundle` now checks them. The
  Claude and OpenCode adapters grant the stage read access to that cache
  directory (the OpenCode hook takes it from the dispatcher, not its isolated
  cache), and the Claude adapters deny edits to it (#2789).
- **The AC diff check no longer calls a criterion unmet because a token was
  missing from a file it could not read (#3037).** If a token is not in the
  added lines and a file in scope is unreadable (too large, missing, or not a
  regular file), the criterion is left for feature-validate to judge.
- **pr-create's criterion check no longer reads prose notation as literal text.** It
  matches a key-value span such as `state: SUCCESS` in JSON, YAML or Go-literal form,
  and leaves a clause holding a placeholder or glob span to feature-validate instead
  of marking it unmet, so complete work no longer merges as `Refs` (#3030).

- **The clean-install G1 row "stage skills were loaded from the bundle path"
  now passes a correct install.** Since stages receive their skill in the
  prompt, they make no tool call under the bundle, so the old read count failed
  working runs. The row now checks the `[skillRunner] skill_path=` lines in the
  slot output channels: it passes only when at least one was logged and every
  one is under the installed bundle's `dist/skills/`. The read count is still
  reported, as information.
- **pr-create's acceptance-criteria verifier is stricter about what counts as
  met (#2669).** A validate verdict matched only by position can hold an issue
  open but never close it. Negative evidence counts only for the criterion it
  names, and no longer overturns a deterministic met. A criterion naming no
  file inherits the file the previous criterion named, instead of matching any
  added line; with none, it is checked only when it is about the changelog.
  "human-readable", "manual page" and "log rotation" are no longer read as
  operator or credential steps. A section check tries every named
  file before reporting unmet. A file too large or otherwise unreadable is
  treated as unknown, not empty, and a criterion checked only against a file
  inherited from an earlier criterion can be met but never unmet. Credential
  steps need an action ("rotate", "provision", …), so "the log never contains
  credentials" is checkable. Reads are size-bounded and follow symlinks, the
  diff collection honours the stage's cancellation, and a verdict resting on
  uncommitted files records every such file as `uncommitted_paths`.
- feature-validate's prompt now carries its Phase 6 output contract
  (`acceptance_criteria_verdicts`). An include marked `<!-- supply: first -->` is
  supplied before the include budget runs out, and the default budget is now
  80 KiB, which also supplies pr-merge's post-merge include.
- The clean-install G1 bundle-read row now counts skill reads from the stage
  output logs. Stages write no session transcript, so it read 0 and failed every
  full run.
- A pull request that changes the Claude plugin without bumping its version past the
  last stable tag now fails PR CI and the local gate, instead of turning `main` red
  after merge.
- Conflict recovery now judges commit statuses such as `cla` by their state, so a
  PR whose checks are all green is recognised on the first poll instead of waiting
  out the full CI budget and being booked as failed. When the wait does give up,
  its message names the checks still pending (#3026).

- The base-branch freshness check in feature-validate and pr-merge no longer
  aborts a merge that is already open. A merge of the base whose every path
  is resolved and staged, as feature-dev leaves it, is committed and pushed, so the remote
  PR branch that pr-merge reads includes the base, and the check carries on;
  any other open merge, including one on a branch that is not behind, is left as found and reports
  `FRESHNESS_CHECK_FAILED=true`. A failed commit after conflict resolution also
  keeps the staged resolution instead of aborting it. pr-create's base merge
  commits and pushes a fully staged open merge the same way, reporting
  `merged`, and stops with
  `merge-in-progress` only when unmerged paths remain (#2755).
- The release scan gate no longer holds a release for InQuest's informational
  `Windows_API_Function` YARA rule, which matches every Go binary. The rule is
  matched by name and source, still recorded in the report under
  `yara_allowlisted` and named in the summary line; every other finding still
  blocks (#3019).
- A feature-validate artifact that records its acceptance-criteria verdicts
  under `acceptance_criteria[].verdict` now fails the extension's deliverable
  policy, as it already did in Go (#3013). The stage is re-asked to move them
  under `acceptance_criteria_verdicts`; if it does not, the stage fails instead
  of having a synthetic artifact written over it, so a fully verified change no
  longer opens a PR that says `Refs` instead of `Closes`.
- `nightgauge pr-stage create` now settles a branch with no diff against its
  base the way the scheduler does: it comments the acceptance criteria, closes
  the issue when every one is met, and reports `settled`, `issue_closed` and
  `terminal_detail` in its JSON. Post-merge no longer sends an issue back to
  Ready when its `Refs` pull request changed no files; it parks the issue in
  Backlog and says so in the remainder comment (#3012).
- Releases publish again: the VirusTotal scan gate accepts the large-file
  upload host `bigfiles.virustotal.com`, and still refuses any other upload URL
  before the API key is sent.
- "Unblocked by #N", "undepends on #N" and other spellings that glue a
  dependency keyword onto a preceding word no longer declare a dependency on
  #N (#2712).
- A relative link from a skill's supporting file into another skill or
  `_shared/` (such as `../../nightgauge-verify-ui/SKILL.md`) now points at the
  real file once the include is inlined into a stage prompt, and
  `preflight skill-bundle` reports one that reaches outside the bundle.
  `preflight skill-includes` now resolves a shared overlay's include directives
  against each stage skill directory, as rendering does, so it no longer passes
  a dead one or flags a working one (#2800).
- Context-schema repair reads the stage's `SKILL.md` from the run's pinned
  worktree instead of the first workspace folder, so a pinned run repairs
  against the skill it actually ran (#2799).
- Claude stages launched from the VS Code extension can now write to the main
  checkout's knowledge base from a worktree without a user-level permission rule:
  they get `--add-dir <main checkout>/.nightgauge/knowledge` and
  `NIGHTGAUGE_KNOWLEDGE_DIR`, as Go-launched stages already did (#2798).

- `nightgauge doctor` no longer hangs when `origin` accepts the connection and
  never responds. The worktree scan's `git fetch` now times out after 60
  seconds and falls back to the local ref.
- A run the architecture-approval gate holds is no longer reported as a failed
  run. Local history and the platform push record it as `cancelled` with
  `outcome_type: awaiting_approval`, keeping its terminal kind, and it stays out
  of the learning-outcome failure totals. The live Pipelines view no longer
  shows it as a red failed row. Real failures still book as `failed`.
- `nightgauge autonomous status` no longer reads "Running" while a repository
  halt stops dispatch. The headline gains `(N repositories halted)`, a
  `Halted repositories` section names each repo's issue, stage, reason and
  time, and an `Awaiting architecture approval` section lists issues parked
  In progress by that gate. Both work live and from the state file (labelled
  `(from state file)`), and `--json` carries `haltedRepos` and
  `architectureApprovalParked`, `[]` when empty. With no state file, status
  says halt state is unknown.

### Changed

- **Release candidates are scanned by VirusTotal before they soak.** An RC tag
  push now scans its archives and VSIXs, and every binary and JS bundle inside
  them, the same way the release gate scans a draft. A finding fails the RC, so
  a flagged build is caught at the RC instead of at the release. The scan needs
  `VT_API_KEY` as a repository secret readable by `staging.yml` (#3064).
- **One stable tag now publishes to every channel in one run.** Once the
  release's VirusTotal scan is clean, `release.yml` publishes the GitHub
  Release, readies the Homebrew cask pull request, advances the Claude plugin
  `stable` branch, and publishes the extension to the VS Code Marketplace and
  Open VSX. The registries no longer wait for a separate manual dispatch, so a
  release can no longer ship on GitHub while both registries stay a version
  behind. The preflight now fails the run before anything is drafted when
  `HOMEBREW_TAP_GITHUB_TOKEN`, `VSCE_PAT` or `OVSX_PAT` is missing, and checks
  each token without side effects; a release no longer skips Homebrew for lack
  of a token. Dispatch `marketplace-publish.yml` only to re-publish to a
  registry after a failure (#3062).
- The clean-install release gate (G1) can now test a release candidate's own
  VSIX: dispatch `clean-install-e2e.yml` with `rc_tag=vX.Y.Z-rc.N`. The run
  summary names the artifact tested, the VSIX runs the same integrity checks as
  staging, the run asserts a stage read its skills from the installed bundle, and
  the cached copy from `claude plugin install` is checked for hooks and broken
  links. A missing RC artifact fails the run instead of testing the tree (#2722).

### Fixed

- The Claude plugin's version is now 1.28.0, so installed plugins receive the plugin changes
  made since v0.8.1 (#2989's pr-create skill change), and `main`'s release-path build passes
  its plugin-version check again.
- A feature-validate push refused for authentication is no longer reported as
  failed tests. `nightgauge git push-branch` now exits 4 and prints
  `[push-auth-failed]` on a credential refusal; feature-validate records
  `push_status: "auth_failed"` in its context, the run halts with that marker
  (classified `git_transport_auth_failed`), and the failure comment tells you
  to fix the git credentials instead of reviewing tests (#2742).
- pr-create no longer re-runs the ~30-minute full local gate after merging the
  base branch. The skill says to push the merge straight away, and the stage
  fence refuses `bash scripts/ci-local.sh` and `nightgauge ci gate-run` in
  pr-create; feature-validate's gate already covers the push (#2989).
- A pipeline run that backtracked and then merged is now booked as a success.
  Rewinds now drop the stages they are about to re-run from the run's
  bookkeeping, and the completion check counts distinct stages instead of
  adding array lengths, so a stage that ran twice no longer marks a merged run
  failed, and a duplicate can no longer hide a stage that never ran (#2991).

### Fixed

- A stage that stalled after a soft quota warning keeps its model tier even when
  its stderr happens to contain `status=limited`; only skillRunner's own
  limited-quota kill marker now cancels the warning-only guard. Stage-cap kills
  also report raw output idle in the kill marker and `<stage>-stalled.log`,
  instead of the live-work clock that read ~0 during background work.
- A transient GitHub error (a gateway 502/503/504, a generic GraphQL failure, a
  dropped connection) on merge-queue enqueue no longer fails pr-merge outright.
  The enqueue is retried with backoff (2s, 4s, 8s), and before each retry the PR
  is re-read so a write that landed behind a lost response is not sent twice.
  An enqueue that still fails gets its own terminal kind,
  `merge_queue_enqueue_failed`, instead of `subagent_crash`. It is not charged
  as a fault, and the in-review reconcile moves a CLEAN, green PR that ended
  this way back to Ready so pr-merge runs again (#2729).
- Squash merges through `nightgauge pr merge` and the pr-merge stage now use the
  PR title as the commit subject, so a PR whose only commit is a
  WIP-preservation commit no longer lands that `wip(...)` subject or its
  `Nightgauge-WIP` trailer on `main` (#2728). On a merge-queue base,
  where GitHub uses the repository's squash defaults, a PR carrying a
  WIP-preservation commit is refused with the remedy unless those defaults are
  PR title / PR body; nightgauge reads them and never changes them.
- Acceptance-criteria parsing (Go `preflight ac-reconcile` and the SDK's
  `parseAcceptanceCriteria`) now closes a code fence only on a CommonMark closer:
  the same character, at least as long as the opener, with nothing after it. A
  longer or mismatched fence in an issue body no longer hides every criterion
  after it (#2727).
- `nightgauge doctor` NGD001 no longer reports a release-candidate install as a
  stale binary: the RC tarball CLI and the VSIX-bundled CLI now report the same
  version string. It never offers `make build-cli` for a release binary (#2721).
- The extension staleness item no longer offers a local `dev-install.sh`
  rebuild on a CI-built release candidate or release; it shows the installed
  version and how far the workspace is ahead of it (#2721).

### Added

- `pipeline-audit` now reports the platform's inquiry scorecard (#2911). The
  new `nightgauge inquiry scorecard [--window 30d] [--floor F] [--min-sample N]
[--json]` reads `GET /v1/inquiry/scorecard` through the running daemon, which
  holds the signed-in session, over the new IPC method
  `platform.getInquiryScorecard`. It exits 3 when no daemon is reachable, 4
  when no platform is configured and 5 when not signed in, and the audit skips
  its section with that reason. Every number shown is the platform's; core
  computes none of them.
- The release build now runs on every push to `main` (#2952), so a release-path
  defect fails at the merge that caused it instead of at the next RC tag. A new
  `main-build.yml` calls `staging.yml` itself under a synthetic version
  `X.Y.(Z+1)-main.g<sha7>`, from `scripts/main-build-version.sh`, that sorts
  below the next release. It runs the plugin-version gate, packages and checks
  every VSIX, scans with ClamAV and builds the GoReleaser snapshot. It
  publishes nothing, passes no secrets, keeps artifacts 3 days, and is never a
  pull request or merge-queue check; a newer push cancels an older run. Tag an
  RC only from a commit whose main build is green. `post-merge-check.sh` and
  `nightgauge ci checks-complete` read a failed main build as red, and report a
  run cancelled by a newer push on a descendant commit as `INFO`, naming that
  commit.

### Security

- A new `pr-review-confinement.yml` workflow checks that the PR review model
  cannot read its OAuth token from `/proc`. It runs the real CLI with a
  random per-run canary and passes only when the CLI records a denial for
  every `/proc` `Read` and `Grep` it asks for. It fails if the canary leaks,
  or if any denial is missing in three tries. The review and the probe share one confinement
  definition, `scripts/pr-review-claude.sh` (#3084).
- The review-cap attention card now shows a reviewer's file and claim as
  literal text: markdown in a finding can no longer add links, images or
  formatting to the card. A finding whose file or claim holds a control or
  invisible formatting character (newline, tab, bidi override) is rejected
  (#2875).
- The manual PR review workflow confines the model's `Read` and `Write` to
  the review inputs, `docs/` and its findings file, so it can no longer read
  its own OAuth token from `/proc` or write outside the checkout. Symlinks in
  the reviewed tree are removed first, and a findings file containing the
  token fails the run before anything is posted (#3084).
- Every pushed branch is now credential-scanned, not only branches with a pull
  request (#2958). `credential-scan.yml` runs on push to any branch except
  `main` (the merge queue already scans what lands) and scans that branch's own
  history against its own `.gitleaksignore`. Since #2953 a branch pushed
  without a PR was public but never scanned.
- A release is no longer public until VirusTotal finds every file in it clean
  (#2946). `release.yml` now creates a draft GitHub Release and a draft
  Homebrew cask pull request, then scans the draft's own assets, plus every
  binary and JS bundle inside each VSIX and tarball, with the free VirusTotal
  API. Only a clean scan publishes it. One engine flagging a file malicious or
  suspicious, any crowdsourced YARA match, or a Code insights verdict other
  than benign keeps the draft and fails the run, naming the file, its sha256
  and the engine or rule; so does a missing `VT_API_KEY` or any API error. The
  per-file record, `vt-scan-report.json`, is attached to the release. The
  `stable` branch, the cask, the VS Code Marketplace and Open VSX move only
  from a published release whose record is clean, and a re-run of a published
  release uploads nothing. The manual VirusTotal URL submission in the release
  steps is gone; the release owner now adds a `VT_API_KEY` secret to the
  `production` environment.

### Fixed

- pr-merge no longer books a resolved conflict as a failure while CI is still
  running (#2980). After updating an out-of-date or conflicting branch, the
  recovery waited only five minutes for the new head's CI, and core CI takes 15
  to 25. It now waits as long as an ordinary pr-merge CI wait (the merge-queue
  wait plus ten minutes, at least 20 minutes, or `pr.ci_check_timeout` when
  larger), and releases the repository's merge lock while it waits, re-taking
  it before the merge. A failing check still declines at once. `pr-stage
recover`'s default timeout grows to match.

- A plain sub-bullet under a checkbox acceptance criterion is now part of that
  criterion instead of a separate one (2-3 space indent) or dropped (4+ spaces)
  (#2972). pr-create no longer verdicts each sub-bullet on its own, so a met
  delivery closes its issue instead of merging as `Refs`.
- `scripts/ci-local.sh` no longer fails its state backstop when another
  pipeline run cleans up its own worktree mid-gate (#2701). Each pipeline
  removal path (scheduler cleanup, `worktree sweep`, the extension) now
  records the worktree in its base's append-only `.removed-worktrees` ledger
  before removing it, and the backstop lists such a removal as information.
  Any removal the ledger does not name, freshly, still fails.
- An integer `pipeline.stall_idle_ms` (for example `480000`) no longer breaks
  `nightgauge config show` and every other Go config load. Go now reads the key
  as integer milliseconds, like the extension, and rejects a unit string such
  as `8m` with an error naming the key (#2714).

- The API ledger no longer books the gap between two rate-limit buckets as
  spend. Cost is now the drop within one identity, resource and reset window,
  and `nightgauge doctor` (NGD008) and `nightgauge api-usage` judge each
  bucket against its own limit, so parallel buckets no longer raise a false
  budget warning (#2692).
- The local gate no longer fails offline (#2693). The markdown link check reads
  "could not resolve host" as a dead link only when a control host
  (`MD_LINK_CHECK_CONTROL_URL`, default `https://github.com`) still resolves;
  otherwise it reports a resolver outage as `HARNESS ERROR`, an infrastructure
  failure, instead of dozens of dead links.
- `npm run test:host` no longer fails with `Cannot find module '<scratch>/workspace'` when
  started from a VS Code extension host: the launcher drops an inherited
  `ELECTRON_RUN_AS_NODE` (and `VSCODE_*`) before starting VS Code (#2743).
- pr-create no longer turns a complete delivery into `Refs #N` on false unmet verdicts
  (#2941). A test file that already exists on the base is never reported as added but
  never executed: the feature-validate gate counts only files the branch adds, and
  pr-create drops a stored finding the diff does not support. When feature-validate's
  unit result is missing, a full local-gate pass recorded in the gate ledger for the
  tree confirms it, and the Validation section says so. A criterion naming a test is
  answered by that test's own `--- PASS` / `--- FAIL` line in the gate log
  feature-validate names in `unit_tests.log`. A criterion asking for a command and its
  result in the PR body is met when feature-validate recorded them, which the body
  carries, and otherwise unmet with "feature-validate recorded no command and result
  for this criterion". A bound such as "a version above `1.26.0`" is compared with the
  values the named file's diff adds instead of being required as text. A token a
  named file lacks is looked for in the rest of the diff, and a symbol such as
  `skillrender.BundleExcludes` is found where its package's diff changes it. A branch
  with no diff against its base, such as a re-run whose work is already on `main`,
  opens no PR: the issue gets a comment with each criterion's evidence and is closed
  when every one is met, or is told what is unmet and moved to Backlog.

- The pr-merge wall-clock budget tests and the `autonomous.stop` test no longer fail under
  `go test -race` on a loaded machine (#2950, #2909). The queue-wait interval is written with
  explicit timestamps before the enforcer arms, upper bounds that measured the scheduler are
  replaced by the breach's recorded `Observed` and excluded time, and the stop test's
  deadline is a minute away from the 250 ms cycle it checks.
- A re-dispatched issue now sees work that merged since its last run (#2897). The
  Go scheduler used to resume a surviving worktree as it was, so a blocker that
  had since merged to `main` stayed invisible and the run stopped as blocked
  again. Before the first stage, it now fetches `origin/<base>`, logs how far
  behind the branch is, and merges the base in, keeping uncommitted work. A
  conflicting merge stops the run as `merge_conflict` and names the files. When
  a stage reports the issue blocked on an issue or PR that is now closed, the
  scheduler refreshes the base once and re-runs the stage if the base moved.
- The full local gate is no longer thrown away after twenty minutes. A foreground Bash
  call is killed at twice its timeout, and the core gate runs longer, so a new
  `nightgauge hook gate-background` PreToolUse check in the Claude Code plugin now denies
  starting `scripts/ci-local.sh`, `nightgauge ci gate-run`, `nightgauge pre-push validate`
  or the declared gate unless the call sets `run_in_background: true` with a `timeout` of
  at least the gate's limit (`hooks.pre_push.timeout_seconds`), and denies a `&` inside
  the call. The deny reason says how to start the gate. The feature-validate gate steps
  and `_shared/LONG_RUNNING_PROCESSES.md` state the same rule, and a test keeps them saying it.
- `scripts/credential-scan.sh` scans what this branch would publish: HEAD's history, plus
  modified, staged and untracked files that are not gitignored. It no longer reads every
  `origin/*` ref, so another branch's fixtures cannot fail this branch's gate, and a
  credential in a new file fails the local gate before it reaches CI. CI's credential-scan
  workflow now runs the same script; bare `gitleaks git` read every ref.
- The VSIX's skills match their source again, so release candidates pass staging. Skill
  bundles and installs now leave test material out at any depth (`tests/`, `__tests__/`,
  `*.test.ts`, `*.test.js`), not only a skill's top-level `tests/`; the extension package
  had dropped `nightgauge-product-audit/__tests__` after the bundle shipped it. The local
  gate now checks the files `vsce` would package against skill source (#2948).
- The local gate's VS Code host smoke tests no longer re-sync the worktree's
  skills into your real `~/.codex/skills`, `~/.grok/skills` and
  `~/.config/opencode` (#2935). Each test window now runs under a scratch
  `HOME` with scratch `CODEX_HOME`, `GROK_HOME`, `XDG_CONFIG_HOME` and
  `CLAUDE_CONFIG_DIR`, and the vitest tier overrides the same variables. The
  gate's final machine-state check now also watches those agent homes and
  `~/.claude/plugins`, so a future leak fails the gate and names the path.
  The test windows run with `--use-mock-keychain` on macOS and
  `--password-store=basic` on Linux, so the scratch `HOME` raises no
  "Keychain Not Found" dialog. `npm run demo` gets the same
  isolation. The machine-state check watches only what Nightgauge installs
  there, so Claude Code or Codex refreshing its own files does not fail it.

- The Claude plugin's version is now 1.27.0, so installed plugins receive the plugin changes
  made since v0.8.0, and the v0.8.1 release candidates pass the staging plugin-version gate
  (#2945).
- A doctor test whose repository has an `origin` now fails its cleanup by naming what is still
  writing `.git` (each leftover entry with size and mtime, `gc.pid` and `gc.log` contents, and the
  likely writer: `git gc`, `git maintenance` or a held lock) instead of a bare
  `unlinkat .git: directory not empty`. The new `gittest.ReportWritersOnCleanup` helper reports
  without retrying, so a recurrence stays red. The background-writer disarm itself landed in
  #2787 and #2788 (#2786).
- Stages and the daemon no longer inherit `CLAUDECODE` and `CLAUDE_*` variables from the Claude
  Code session that launched the editor, so a run no longer depends on how the editor was
  started. `CLAUDE_CODE_OAUTH_TOKEN`, `CLAUDE_PLUGIN_ROOT`, `CLAUDE_CODE_DISABLE_THINKING`,
  `CLAUDE_CONFIG_DIR` and everything Nightgauge sets for a stage still arrive (#2848).

- A pr-create secret-scan stop now records itself when `nightgauge` is not on `PATH`, so the
  orchestrator no longer opens a fallback PR for a change that leaked a secret. A post-merge
  issue close now finds the PR number itself and passes `--pr`, so a `Refs #N` PR keeps its
  issue open. The acceptance-criterion check no longer marks a criterion met from tokens that
  appear only in a changelog line or in a file the criterion does not name (#2840).

- pr-merge's wall-clock stage budget no longer counts the time its PR waits in the merge queue,
  so a stage is not killed while the queue tests its merge group. `nightgauge pr merge --issue N`
  records the wait after enqueue in `queue-wait-<N>.json`; both budget enforcers leave it out, and
  the new `nightgauge pr-stage queue-wait` verb reports it. Time before the enqueue still counts. A
  wait left open by a dead writer adds nothing, and the excluded time never exceeds elapsed
  time (#2770).
- A `runaway_progress` kill no longer halts the repository queue. The halt is skipped for the first
  two consecutive runaway kills of an issue and applies on the third (#2770).
- A churn kill is recorded as `progress-churn-tools` even when a background-task deferral expired
  behind it, and a declared progress log that was deleted no longer makes a kill read as an expired
  external-progress deferral (#2770).

- The Claude plugin's hooks no longer fail open silently when the `nightgauge` binary is missing.
  A new SessionStart hook shows one warning per session, and the workflow and prompt-sanitization
  gates deny tool calls in a repository that opted in with `.nightgauge/config.yaml`. The unused
  `NIGHTGAUGE_HOOK_BLOCKING` variable is removed (#2765).
- The Stop hook and format-on-save now act only in repositories that opted in with
  `.nightgauge/config.yaml`, and the Stop hook no longer blocks a stop while `stop_hook_active` is
  set, so it cannot loop. Prompt sanitization warns in other repositories and defaults to `block`
  in opted-in ones, as ADR-021 states. It also blocks when the config fails to load (#2765).
- Hooks and `nightgauge doctor` now find the binary at `~/.nightgauge/bin/nightgauge`, which the
  extension links on activation in any editor (#2765).

- The merge-queue `lint` check no longer runs out of time. Its three slowest
  self-tests now run as parallel jobs, each with at least twice its measured
  run time, and the required `lint` check fails when any of them fails (#2923).

- Codex, Grok and OpenCode skills installed by the VS Code extension now match the ones
  `scripts/install-agent-skills.sh` installs: every skill, `name:` matching its directory, no
  `disable-model-invocation`, and links that resolve. The extension installed them from the
  Claude plugin mirror and renamed the directories only. An extension upgrade now re-syncs
  installed skills on activation (#2762).
- `Nightgauge: Setup Codex Commands` is now `Nightgauge: Setup Codex Skills` and no longer
  copies commands into `~/.codex/commands/`, which Codex does not read; each called
  `scripts/run-stage.sh`, which the VSIX does not ship. Use `$nightgauge-issue-pickup`.
  Packaging now fails when a bundled resource names a script the VSIX lacks (#2762).
- `Nightgauge: Setup Codex Skills`, `Setup Grok Skills` and `Setup Claude Code Plugins` now
  always offer to install or update, as `Setup OpenCode Skills` does, even with
  `nightgauge.plugins.autoPrompt` off (#2762).
- The Claude Code plugin now records the extension version it was last installed or updated
  to. An extension upgrade, or an earlier update that failed, updates the plugin again on the
  next activation. Before, the update ran only in the one activation that refreshed the
  marketplace copy, so a failed update was never retried (#2762).
- pr-create's acceptance-criteria check no longer marks met criteria unmet. A
  `go test -run` argument is treated as a pattern matched against defined tests;
  a named token already in the changed file counts when the diff adds another of
  the clause's tokens; and a changelog criterion with no path reads
  `CHANGELOG.md` (#2917).
- Plugin skills run interactively in Claude Code now carry their shared procedure. The
  generator expands each `<!-- include: -->` directive, which Claude Code never did, so a
  session read a literal comment where the steps should have been (#2764).
- Links in the shipped plugin skills and in the VSIX's bundled skills now open. A link to
  the repository's `docs/` becomes a GitHub URL: `main` for the plugin, the release tag for
  the VSIX and for Codex, Grok and OpenCode installs. `check-mirror-links.py --root` fails
  any relative link that leaves the shipped tree (#2764).
- Epic completion summaries and CI auto-fix log fetching call `nightgauge epic summary` and
  `nightgauge ci logs`; the scripts they called were deleted, so both steps did nothing.
  issue-pickup no longer runs a sprint assignment step, which called a deleted script and
  never assigned anything (#2764).
- Shipped skills no longer tell a model to run commands against `packages/nightgauge`, a path
  only this repository has, and list `claude -p "/nightgauge:<name>"` instead of the
  nonexistent `claude --skill`. `nightgauge preflight skill-portability` now fails a
  `$HOOKS_DIR` call to a missing hook, a `packages/nightgauge` path, or `claude --skill`,
  and `--skills-root` checks the built bundle (#2764).
- The plugin README no longer claims a hook blocks commits on a version mismatch (#2764).

### Removed

- `claude-plugins/nightgauge/hooks/pre-push-validate.sh`, a hand-kept copy of the git
  pre-push hook that `nightgauge pre-push install` writes. It was never a Claude hook (#2764).

## [0.8.4] - 2026-11-09

Tagged but never published: the release scan matched a YARA rule in the
extension bundle and Microsoft Defender's model flagged its Linux binary. Its
changes ship in [0.8.5].

## [0.8.3] - 2026-11-09

Tagged but never published: Microsoft Defender's model flagged its stripped
Linux binary. Its changes ship in [0.8.5].

## [0.8.2] - 2026-11-07

Tagged but never published; the release gate stopped it (#3064). Its
changes ship in [0.8.5].

## [0.8.0] - 2026-11-04

### Fixed

- An issue with an unresolved blocked finding is no longer dispatched every
  autonomous cycle: the candidate filter skips it, logs the skip once per
  finding, and re-admits it on the next cycle after `blocked.clearFinding`.
  Discord, Slack and Mattermost no longer post a message for a run that defers
  at issue-pickup; a run posts once it reaches a later stage, and a pickup
  failure still notifies (#2914).
- The architecture-release tests no longer fail intermittently when the held
  issue's background board read reaches the test's fixture forge.
- A reviewed or gated tree now keeps tracked files that match an ignore rule
  (`.gitignore`, `.git/info/exclude`, `core.excludesFile`). They no longer read
  as deleted in review diffs, and the tree fingerprint no longer varies between
  clones with different local excludes.
- An issue that states its criteria under `## Verification`, `## Acceptance`, `## Done when`
  or `## Definition of Done`, as a numbered or bulleted list, now yields acceptance criteria,
  so a pull request that meets them writes `Closes #N` and the issue closes on merge. A
  criterion that wraps onto an indented second line is read whole. Release gate G1's fixture
  issue was merging with `Refs` and staying open.
- Feature planning now comments once on an issue with no recognisable acceptance criteria
  (`nightgauge preflight ac-reconcile --notify-empty`), so the gap surfaces before development
  instead of as a `Refs` line at `pr-create`.
- The G1 clean-install report reads the PR from `pr-{N}.json` and names its real number and
  merge state instead of `none`.
- Judge verdicts from an orchestrated `feature-validate` run are now written to
  `health/gate-metrics.jsonl` by the SDK pipeline orchestrator, so `FeatureValidateGate`
  sees them. The fold previously had no caller and no judge row was ever recorded. A run that
  is interrupted before it returns records its judges outside any attempt, so a partial
  all-pass set cannot replace an earlier failing attempt. An interrupted run now always
  records a failing `[judges-interrupted]` row, so the gate no longer reads it
  as a run with no judges. A later attempt that judges nothing, single-agent included,
  closes that marker with a passing `[judges-none]` row (never over a real failing judge),
  judges an interrupted run never got to are no longer recorded as permanent failures, and
  the gate itself ignores the marker once a later attempt records another gate's result,
  such as the independent review's (#2880).

- A review that reaches its round cap on an unchanged tree now writes its cap record, so
  the operator's card lists the findings still standing and names the worktree instead of
  "No review record was found". Each cap gets its own card fingerprint, so a later cap
  raises a new card after the last one was resolved (#2876).
- The PR review no longer discards every finding when one field is too long. An
  over-long `claim` or `fix` is shortened with a `[truncated]` marker, a finding with an
  over-long file path is dropped on its own, and the posted comment says which (#2819).
- Approving an architecture gate now re-queues the issue. Approval by the Action Center card, a
  directly applied label or an approval file moves the open issue to Ready on every board that
  carries it, unless a run is active or a PR of its own exists. A failed board write is logged and
  retried on the next reconcile, never reported as a release. The card no longer adds a queue item.
  A pending queue item no longer stalls the board scan: it holds a slot for at most two minutes,
  then a warning names it; an item in a halted repository holds none. The extension starts
  daemon-added queue items without waiting for another event, and the `no effective slots
available` log line reports `pending` and `reserved` counts (#2717).
- feature-dev's Step 6.4 gate now fails a build that reports no status and accepts `skipped`
  only when no build system exists, and a failing focused test now stops the stage (#2818).
- VS Code extension test files no longer fail teardown at random with `ENOTEMPTY`. A failed
  stage's background retro used to keep writing after the test ended; the shared test setup now
  mocks it for every file, and teardown names any retro file that still appears (#2893).
- Stopping autonomous mode right after a resume or start now stops it. The loop used to
  claim its running state on a goroutine of its own, so a Stop that arrived first did
  nothing and the loop came up afterwards, kept running and wrote to the checkout (#2891).
- A stage stopped at `pipeline.stage_hard_caps` or `pipeline.stage_time_caps` now records
  `stage_cap_kill` in its exit record and `gate_reason`, and its failure report names the cap, its
  value and the elapsed time. Idle kills still read `stall_kill`, and retry and backoff are
  unchanged. A second cap kill in a run now has the failure category
  `stage-cap-killed-after-retry` (#2812).

- A Go Claude stage stopped by the plugin gate now books no tokens, cost or model, including
  from the line that stopped it, because the gate decides before the line is booked. The
  minimum Claude CLI stays 2.1.223: a capture from that version is now in the tree, and a
  test fails if `min_version` moves without one (#2807).

- An issue left open by a `Refs` merge now re-plans its remaining criteria instead of
  re-dispatching to `pr-merge` every two minutes. A `pr-merge` resume needs a PR the forge
  reads as OPEN, a resumed run that merged nothing no longer writes Ready and parks the
  issue in Backlog with an attention card, labelled or Backlog issues are not
  re-admitted, and the partial-delivery comment is posted once per merged PR (#2878).
- A judge's failing verdict can no longer be lost by folding a run twice or by a failed write
  (#2778). Judge rows now take their `attempt_id` from the run, so a second fold joins the attempt
  instead of replacing it, each stage execution mints its own run id so a retry is a new attempt,
  and an attempt is written in one append with failures first.
  `gate record-metric` refuses the reserved `judges` name, and the gate's evidence now reads
  `verdicts=N rows=M`.

- A review that reaches its round cap now parks one issue instead of halting the repository (#2865).
  The run records `review_cap_reached`, with no retry and no lifetime failure, and other issues keep
  dispatching. Its Action Center card names the cap, lists the findings still standing and gives
  the worktree holding the uncommitted work. Parked and held kinds also no longer pause the queue
  under `failure_mode=halt`.

- A repository halt raised during pre-dispatch refinement now stops that dispatch (#2865). The
  scheduler checks again immediately before starting a run. The candidate stays queued, is not
  charged a failure and spends no rate-limit start.

- An issue that depends on a merged pull request now dispatches instead of waiting forever (#2854).
  The off-board dependency check can read pull requests: an open one keeps the issue blocked, one
  closed without merging blocks with a log line saying so, and a number that does not exist says
  that rather than "not confirmed via GitHub". `nightgauge next` and `program status` agree.

- A defect fixed during feature-validate is no longer also filed as a new issue (#2861). Each
  finished review round now replaces the review's discovered work with its own, so only findings
  the last finished round reports are filed, and none is lost when no later round finishes.
- `claude plugin validate --strict` now passes on the plugin and the marketplace, and the local
  gate and CI run it (#2763). All 11 hook commands are quoted, so the plugin's hooks work from a
  path containing a space. `plugin.json` declares its license, and `model-routing-report` is now a
  canonical skill, which leaves the plugin with no `commands/` directory.
- `nightgauge-dep-modernize` no longer loses part of its frontmatter (#2763). A `---` inside a
  heading anchor ended the block early at runtime; a new check rejects any `---` before the closing
  line, quoted or not.
- The plugin version release gate no longer passes without comparing anything (#2763). A tag with
  no stable tag below it now cannot run, unless a maintainer passes `--first-release`.
- The `claude-plugin` release check says a `stable` branch is missing only after proving it (#2763):
  a token that cannot read the repository exits 2 and says so.
- A refused `stable` move now names its cause instead of implying the branch is missing (#2763). The
  release step reads `STABLE_BRANCH_TOKEN`, falling back to `github.token`, and a new report-only
  Stable move probe workflow tests whether `github.token` may make that move.
- Pipeline PR titles now state the change and stay within 72 characters, including
  `<type>(#N): `, on every path that opens a PR (#2846). feature-dev records a one-line
  `pr_summary` in `dev-{N}.json`; without one the title falls back to the issue title cut at a
  word boundary, and the stage log says so. `nightgauge pr-stage title <N>` prints the same
  title. Merge-queue runs no longer carry the whole commit message as their title: the
  `run-name` line is gone from all eight workflows, and a test keeps `head_commit.message` out.
- `nightgauge git push-branch` now ends a rejected push it could not reconcile as a fork (exit 3
  with the `[branch-forked]` marker, and `--json` outcome `unreconciled` when the check could not
  run), so a stage can no longer carry on from an unpushed branch
  (#2749). Self-fork recovery judges an origin merge commit by content, so a branch updated by
  merging its base recovers, while a merge carrying work the local tree lacks, or a criss-cross
  history, stays a fork. The verb no longer prints usage after a verdict, the freshness check's
  best-effort pushes keep their cause but no longer emit the terminal marker, and the scheduler
  logs why a self-fork was not recovered. `pr-create`'s stale-branch merge now pushes through the
  verb too. Recovery needs git 2.38 or later.
- A merge-queue conflict on the VS Code path no longer halts the repository
  outright. It now runs the same conflict recovery as the Go loop, a conflict
  confined to changelogs resolves without an LLM stage on both paths, and a
  conflict recovery cannot resolve halts as `merge_conflict`, naming the files.
- `feature-validate` now gets an independent code review: one per tree, in a fresh context that sees only the diff, the issue and the tree, through `nightgauge review prepare|run|record`. Blockers and correctness majors must be fixed, other majors become discovered work, and an unfinished review fails closed. The review's rules ship in the binary and its files live in the ignored `.nightgauge/review/`, so it works in any repository on any adapter. Gate metrics record its duration and severity counts, and feature-dev no longer reviews its own diff (#2839).
- The malware-scan gate now refuses input it cannot trust. A non-numeric, empty or
  oversized `--min-scanned-mb` or `--min-signatures`, a value flag with no value
  (which used to hang), and a `clamconf` that is missing, unparseable or names no
  real directory all stop the scan before any artifact is read.
- `scripts/test-malware-scan.sh` reports a local ClamAV that cannot scan a benign
  file as could-not-run, naming the binary, instead of as a failed assertion, and
  its real-engine arm no longer depends on the local database size.
- `scripts/install-clamav-macos.sh` keeps the signature directory root-owned
  outside CI, repairing an earlier install, and prints the `sudo` update command.
  `docs/RELEASE_CHECKLIST.md` now covers `MIN_SIGNATURES` in a pin bump and what
  to do when a clean `freshclam` still trips the floor.
- A green PR now merges through the deterministic path instead of paying for an
  LLM stage. The extension asks the new `nightgauge pr-stage budget` for its
  timeout, so a normal merge-queue wait no longer kills the run, and a transient
  `UNKNOWN` mergeability is re-read with backoff, including after the CI wait.
  `pr-stage` logs its pid at spawn and names the signal that kills it, and the
  orphan reaper now kills only a process whose start time it can match, so a
  reused pid survives.
- `pr-merge` no longer enqueues past a review finding. It reads the Nightgauge
  review before either merge path: a blocker, or a correctness major on a
  documented user path such as `README*`, `docs/**` or a package manifest, holds
  the enqueue for a fix round, capped at two. Every other major becomes a tracked
  issue before the merge call, under the `follow_up_filing` controls, and a
  finding that cannot be tracked refuses the merge. `pr-stage review-gate` and
  `pr-stage review-round begin|end` give the LLM stage the same rules.
- Skill installs no longer report success while leaving skills stale. Codex and Grok
  installs print `installed N of M, skipped K`, and a skipped directory makes
  `install-agent-skills.sh` exit non-zero after the other tools refresh. The extension
  shows the same count as a warning.
- `install-agent-skills.sh --adopt` replaces directories from before the install
  marker when git history proves they shipped, and moves the old copy beside the
  skills directory. Locally edited directories are left alone and named.
- Installs remove marked skills that no longer exist in source, and the Grok path
  removes `nightgauge` plugin and marketplace entries whose path is gone.
- `nightgauge doctor` reports Codex and Grok skills that differ from the installed
  build (`NGD112`).
- `nightgauge autonomous status` shows a run that has merged as
  `merged #<PR>, post-merge follow-up`, not as a run waiting to merge, in text and
  in `mergedPr` under `--json`.
- A re-dispatched issue resumes at feature-validate when its dev work survived,
  on the branch or preserved under `refs/nightgauge/wip/`, and its acceptance
  criteria are unchanged, so it no longer repeats planning and dev (#2730).
- A relative date in a query (`updated>3d`) means whole 24-hour days. It stepped
  back in local calendar days, so it ran an hour long after a daylight-saving
  change, and the SDK suite failed on a machine in a DST zone for three days after
  each autumn change. CI runs in UTC and could not see it (#2828).

- Retry on a halted repository's Action Center card no longer deadlocks the
  attention store and stops the scheduler. Retry, Retry with escalation and
  Resume now release the halt and close the card as resolved, with no daemon
  restart. Attention work reachable from a card's action runs off the store
  lock, and a static test holds every future action to that. Background writers
  now give up after 25 seconds with a logged warning, so a stuck store slows a
  scan instead of stopping it. A card raised during such a wait is dropped; a
  standing card returns on the next scan. Startup recovery moves a closed issue
  to Done rather than Ready. When it cannot read the issue it leaves the status
  alone and checks again once GitHub answers (#2750).
- A pipeline run gates a tree once. `scripts/ci-local.sh` records every run in a
  ledger keyed on the exact tree and skips a repeat that already passed, saying
  what passed it (`--no-reuse` forces a run). feature-validate's CI parity phase
  runs the repository's local gate as its one gate, and feature-dev now runs
  focused checks only and receives all of its phase instructions. Stage exit
  records state each stage's full gates and seconds, and
  `nightgauge exit-records gate-summary` totals them per run and stage. The new
  `nightgauge ci gate-run` runs the gate's steps directly, never through a shell,
  and a declared `local_gate` that fails validation now fails the phase (#2784).
- The extension and the Go scheduler now search the same skills trees in the same
  order. `nightgauge skill roots` is the one answer, and a pipeline run's scheduler
  searches the issue's worktree as the extension does. The Claude write deny on a
  stage's skills tree also covers a system alias, so a tree given as
  `/private/tmp/...` is no longer writable as `/tmp/...`. A stage soft-routed by the
  capacity gate searches that worktree too, and a broken binary is logged as itself
  rather than reported as a missing skill (#2718).
- The Output window's Overview card shows the right time for a running issue. A run
  taking over a reused slot starts from a clean record, a stage boundary no longer
  marks a live run finished, and the card's timer follows the new run.
- A new VS Code user can initialize a repository with no Claude plugin and no
  `nightgauge` on `PATH`: Initialize Repository now runs the bundled binary.
  Terminals the extension opens for a skill or a `nightgauge` command also get
  that binary on `PATH`, and the plugin invocation lines in the skills use the
  `/nightgauge:<name>` form.
- The Claude plugin survives extension upgrades. The extension registers a copy of
  its marketplace in global storage instead of its version-keyed install directory,
  moves an existing registration there without losing plugin data, and repairs a
  plugin that failed to load, or shows Claude Code's error if it cannot, even when
  the install prompt is dismissed or off. A plugin status it cannot read now warns
  with the reason instead of passing silently. `nightgauge doctor` reports a failed
  Nightgauge plugin with that error as `NGD051`. `install-agent-skills.sh` refuses
  every global-writing mode in a linked worktree and names the primary checkout;
  `--generate-only` and `--check-mirror` still run there (#2719).
- Claude stages now load their safety gates from the running build. Every Claude
  spawn passes `--plugin-dir` with the bundled plugin, so a failed or declined
  user-level install no longer removes them. A bundled build reads `system/init`
  and stops a stage before any work if the plugin did not load exactly once,
  with the parked `gate_plugin_missing` outcome and an Action Center card. A
  build with no bundle warns and continues. The run record states the plugin
  version each stage loaded as `model_selection.plugin_version`. A packaged
  extension now runs its bundled hooks ahead of a workspace copy, so a hook edit
  reaches it through a release (#2723).
- Installed builds now run the skills they ship. The Go binary and a packaged
  extension search `NIGHTGAUGE_SKILLS_ROOT`, then the bundle, then
  `<workspace>/skills`, so a repository holding a `skills/` tree no longer
  replaces a stage's prompt. The workspace still supplies a skill the bundle
  lacks, and an Extension Development Host keeps it ahead of the bundle. To test
  a branch's skill edits through an installed build, set
  `NIGHTGAUGE_SKILLS_ROOT`. Claude stages receive the resolved skills tree with
  `--add-dir`, so includes read under default permissions, with file-tool writes
  to it denied. Each stage logs `skill_path=` when it starts (#2718).
- The read-only skills tree on Claude stages now holds through a symlink. The deny
  is one `Edit(path)` rule for each form of the tree: `Edit` is the rule that stops
  file-tool writes, and the `Write`, `MultiEdit` and `NotebookEdit` path rules did
  nothing. The extension no longer grants the parent of a flat skills tree.
  `TestClaudeSkillsTreeLive` proves the read and the deny against the installed
  `claude`; see `docs/TESTING.md` to run it (#2718).
- The VSIX skill bundle is now complete, and a package-time check proves it. The
  bundler ships whole skill directories, so per-skill overlays reach Fable stages,
  and it ships `pattern-mining` and `verify-ui`, which stage prompts now name by
  their path under the bundle. `nightgauge skill render` fails, naming the file,
  when an include or phase-include target is missing, instead of exiting 0 with a
  partial prompt. The new `nightgauge preflight skill-bundle` renders every stage
  from a built tree and runs on each VSIX in the release and staging workflows and
  on `dist/skills` in `scripts/ci-local.sh` (#2761).
- `nightgauge pre-push validate` now reports an expired limit as a timeout, with
  exit code 3 and a reason naming the limit and how to raise it, never as a test
  failure. The default limit rises from 180 s to 1800 s, is configurable with
  `hooks.pre_push.timeout_seconds`, and also bounds `go test -timeout`, which fires
  first so a hung package names itself. `--json` now uses the same exit codes as
  the human output, so a blocked push no longer exits 0. The gate skips the Go test
  phase, and says why, only when `ci-local` already passed the same tree (#2700).
- The install docs now work as written. The README, plugin README and Getting
  Started guide include a required `nightgauge` binary step with
  `nightgauge doctor`, settings-only routes that installed nothing are gone, and
  the plugin README says hooks enforce nothing without the binary. A new gate
  runs each documented route in its own scratch config (#2759).
  `configs/claude/settings.json` is removed: it shipped the settings-only route.
- Validation retries can now succeed in a reused worktree. `FeatureValidateGate`
  judges the latest verdict per gate, so a later `pass` clears an earlier
  `catch`; `nightgauge health gate-metrics` still reports every row. Judge
  verdicts stay fail-closed: any failing judge in the latest attempt fails the
  gate, so one judge's pass cannot erase another's fail (#2746).
- Security: hooks and skills no longer run a `bin/nightgauge` supplied by the
  repository you are in. A repository build is used only with
  `NIGHTGAUGE_DEV_REPO_BIN=1` in a verified Nightgauge core checkout, so
  maintainers' local builds are no longer picked up without that setting. Fork
  contributors set `NIGHTGAUGE_BIN=$PWD/bin/nightgauge`.
- Installed Claude plugins now receive updates. Each release that changes the
  plugin must raise its version, and installs follow a `stable` branch that moves
  only on release, so `claude plugin update` delivers releases and never the tip
  of `main`. An install added without `#stable` must move once, which removes
  its saved plugin data; the plugin README gives the commands (#2724).
- `issue-create`, `repo-init` and `smart-setup` no longer lose their frontmatter
  to a YAML error when loaded as Claude plugin skills (#2724).
- The Claude plugin channel now reports a missing `stable` branch as a failure
  with a tracking issue, a failed cask check no longer holds `stable` back, and
  the plugin version gate fails instead of passing when it cannot compare
  versions. The team settings template installs from `stable` too (#2724).

- RC and release builds install ClamAV from the official, SHA-256-pinned 1.5.4 package through
  `scripts/install-clamav-macos.sh` instead of Homebrew, whose OpenSSL 4 build rejects every
  signature database (#2740). `freshclam` now prints its failures, and `scripts/malware-scan.sh`
  refuses to scan any artifact unless ClamAV first detects an EICAR canary streamed on stdin.
  The gate also requires all three signature databases and a floor of 3,000,000 loaded
  signatures, because `freshclam` exits 0 on a 429 from the signature CDN with only `daily.cvd`,
  which would otherwise scan with about 10% of the signatures and report clean.
- A re-run that rebased its conflicting PR branch no longer ends `branch_forked`. When origin's
  copy of the branch carries no change the local tree lacks, even if the rebase rewrote a commit's
  surrounding lines, the new `nightgauge git push-branch` (used by feature-validate) and the
  scheduler's pre-flight write a commit descending from origin's tip and push it without force. A
  failed recovery push puts the branch back, and a protected branch is never reconciled. A genuine
  fork is still left untouched. The planning, feature-dev and feature-validate skills, and the
  shared freshness check that feature-validate and pr-merge run, now update an existing PR branch
  by merging its base, never by rebasing or force-pushing, and a contract test that follows
  shared-fragment includes enforces that. A `branch_forked` run's tip is pinned at
  `refs/nightgauge/stranded/<issue>` before cleanup, and the Action Center card names the ref and
  the SHA.
- A stage waiting on its own gate is no longer killed by the runaway monitor while the gate
  still runs (#2694). `pipeline.progress_runaway.background_task_ceiling_ms` rises from 45 to 90
  minutes, because a loaded `ci-local.sh` takes 50 and any live task now counts, declared or not.
  A task whose declared log keeps growing can run to `background_task_hard_ceiling_ms` (120
  minutes). A connectivity restore takes the outage off the monitor's clocks, a kill names the
  expired ceiling and the task's age, and the failure report says the runaway monitor stopped the
  stage instead of blaming the implementation.

- With a live daemon, `autonomous status` again answers whether a reload is safe (#2720). The
  human output replaces `Status:` with the `Autonomous Mode: <Status> — <reload line>` sentence,
  covering manual runs, and `--json` adds `running_pipelines`, `running_pipelines_known` and
  `reload_safe`, so the `dev-install.sh` warning can fire. If the daemon cannot give the summary,
  the answer is unknown, never safe. The docs and warning no longer say installing reloads the
  window: the operator does.
- PR Review now allows 80 turns instead of 40, so a large diff can finish. A review that still
  reaches the limit fails with an annotation and job summary saying it did not finish and naming
  the limit, instead of a bare red check; `docs/PR_REVIEW_PASSES.md` says what to do next.
- A soft `allowed_warning` no longer stops the fleet (#2711). Time on a live background task,
  foreground tool call or declared process, within its ceiling, no longer counts as idle, and a
  kill that followed only a warning is booked as a stall and does not retry on a stronger model.
  A global cooldown to `resetsAt` now requires a hard signal.
- **A `Refs #N` merge now leaves the issue open and Ready (#2706).** The pipeline's pr-merge
  status sync writes Done only for a closed issue and Ready for an open one, even when the hook
  could not resolve a board, so the scheduler dispatches the remainder. An unreadable issue state
  raises the board-status card instead of passing silently. `nightgauge hook post-merge` resolves the repository's
  board when `--project` is omitted, and warns on stderr when it cannot, instead of skipping the
  sync silently. A failed run's In review park now uses the new
  `project sync-status --only-from "In progress"`, so it never overwrites the scheduler's Ready.
  **Dependents now wait for a blocker to close:** an open issue never releases them, whatever
  its board status, including one In review with an open PR. The promotion log says "unblocked
  by" only for a real dependent of the completed issue, not for every Backlog item it sweeps.
- A closing keyword followed by a github.com issue URL
  (`Closes https://github.com/o/r/issues/N`) now counts as closing the issue, as it does on
  GitHub; a URL on any other host does not. The pr-merge acceptance backstop
  rewrites it to `Refs` on a partial delivery, the post-merge hook and
  `nightgauge issue close --pr` no longer report such a merge as partial, and the stranded
  follow-up sweep no longer files a tracking issue for a PR that closes an open issue by
  URL. A reference naming another repository (`Fixes other/repo#N`, or its URL) no longer
  counts as closing this repository's issue of the same number. The pr-merge backstop, the
  post-merge hook, the stranded follow-up sweep and the extension's post-pipeline verification
  now share these rules, tested against one table; `nightgauge audit` and the extension's
  open-PR lookup keep their own matchers for now (#2687).
- **A `Refs #N` merge no longer closes the issue after the pipeline (#2689).** Post-pipeline
  verification now closes an open issue only when a merged PR body or a commit on main carries a
  closing keyword (`Closes #N`, `owner/repo#N`, or the issue URL). A merge that only references
  the issue leaves it open by design and no longer marks the run as a failed pr-merge.

- **A follow-up PR opened after its issue closed is no longer stranded
  (#2684).** The scheduler dispatches only open issues, so a review follow-up
  pushed after its parent PR merged had no owner and sat open. A new
  `stranded-follow-up-prs` attention sweep finds an open PR whose branch names
  a closed issue, files one tracking issue for it on the board, and raises an
  Action Center card. The stranded follow-ups #2662, #2670 and #2681 land
  here.
- **The stranded follow-up sweep now files its tracking issue (#2684).** The
  sweep hands producers a client wrapped twice, for the board cache and for
  shared reads, and both wrappers hid the forge's GraphQL surface. Every pass
  logged "forge client has no GraphQL surface to resolve the repository id"
  and filed nothing. Both wrappers now forward GraphQL, and a forge without it
  answers an unsupported error.
- **A GraphQL write through the board cache no longer leaves a stale board
  (#2684, #2697).** The board-cache wrapper forwarded raw GraphQL without
  dropping its board snapshot, so a mutation sent that way let this process
  read back the board it had just changed. Any document that is not a query
  now drops every cached board, on success or failure, because a raw document
  does not say which board it writes. Both wrappers share one GraphQL forwarder.
- **pr-create no longer lets untrusted criterion text reshape the PR body
  (#2662, #2670).** Criterion text and evidence render on one line, so a
  newline in them can no longer add a bullet or heading to the unmet-criteria
  section post-merge reads. A built test suite that never ran now leaves a
  test-named criterion unmet even when feature-validate reported its unit
  tests passed.
- **A numbered sub-step is no longer an acceptance criterion of its own
  (#2684).** In `1. Do X:` followed by `   1. sub`, the sub-step sits at the
  parent item's content column, so ac-reconcile (Go and SDK) now reads it as
  part of `Do X`. Previously it counted as a criterion whenever it was
  indented three spaces or fewer. A numbered marker followed only by whitespace opens no
  item in either parser.
- **A met acceptance criterion no longer forces `Refs #N` (#2679).** A
  `<details>` line inside a fenced code block is no longer treated as an
  archived block, so the criteria after it stay live (Go and SDK). pr-create
  now matches feature-validate verdicts to criteria regardless of Markdown
  formatting, trailing punctuation or a truncated stored criterion, falling
  back to the verdict's index only when its text matches no criterion.
- **ac-reconcile missed numbered acceptance criteria (#2672).** Numbered
  items (`1.`, `1)`, `1. **AC1:**`) inside an "Acceptance Criteria" section
  now count as criteria, so such an issue no longer reads as having none and
  merges with `Refs #N`. A criterion that mentions `<details>` inline no
  longer hides the criteria after it, and fenced code blocks and nested
  numbered sub-steps are not read as criteria or headings. Issues with such
  bodies get a new criteria fingerprint, so an open PR on one re-plans on
  resume.
- **A blocked pr-create no longer gets a PR anyway (#2677).** When the secret
  scan or strict scope drift stopped pr-create, the deterministic fallback
  opened the PR regardless. The skill now records the stop and the fallback
  fails the stage with that gate's reason instead. The fallback PR now says
  `Closes #N` when feature-validate met every acceptance criterion, and the
  default docs and chore scope-drift allowlists accept `CHANGELOG.md` and
  `packages/*/CHANGELOG.md`.
- **pr-merge leaves a `Refs #N` issue open (#2674).** The skill closed the
  issue unconditionally after merge, before the post-merge hook could keep a
  partial delivery open. `nightgauge issue close --pr <N>` now applies the
  hook's own rule and skips the close when the PR names no closing keyword.

### Changed

- GitHub runs the heavy suites once, in the merge queue, instead of on the pull
  request and again in the queue. A pull request keeps its fast safety checks and
  takes about 15 minutes less, and the queue still blocks a change that fails.
  Queue runs in the Actions tab are titled with the commit message (#2828).
- PR Review no longer runs on every pull request. It is a manual
  `workflow_dispatch` second opinion on the Claude subscription
  (`CLAUDE_CODE_OAUTH_TOKEN`), so it adds no per-use model spend, and a red
  advisory check can no longer stop `pr-merge` on finished work (#2828).
- **A PR closes its issue only when every acceptance criterion is met
  (#2655).** pr-create wrote `Closes #N` whenever no criterion was outright
  unmet, so a PR whose criteria could not be verified — or an issue with none
  — closed on merge. Now any unmet or unverifiable criterion, or no criteria,
  gives `Refs #N`, and `closes_issue` in pr-{N}.json always matches the body.
  Each criterion appears once in the body: the parser ignores the original
  body that refinement archives in a `<details>` block, and drops duplicates.
  Validate evidence saying "not met" now counts as unmet. The extension's
  fallback PR also writes `Refs #N`. Every closing keyword inside a criterion's
  text or evidence is rewritten to `Refs`, whatever issue it names, nested `<details>` archives are
  skipped whole, the SDK parser matches the Go one, and a missing
  ac-reconcile-{N}.json is named in the body instead of read as no criteria.

- **Board reads cost less.** A board item's sub-issues no longer select their
  labels, which no board reader used. They were 36 of the 74 query units each
  item cost, so an item now costs 38. A board read that needs no relationship
  lists (`NoRelations`: drift check, epic backstop sweep, doctor board
  population, `project field-get`) now sends a smaller document that selects
  no sub-issue, blocked-by or blocking connection. Before, it sent the full
  document and only discarded the lists. The stranded-Ready sweep now reads
  the stale board's open summary through the board cache instead of the full
  list read. `nightgauge run --auto` from the CLI now reads its graph-build
  boards through a board cache, as the daemon already did.
- **Agents never read shell history or dump the environment.** A new workspace
  rule in `AGENTS.md` forbids opening shell history files and printing
  environment variables wholesale, since both can hold credentials.

### Added

- **The pipeline tree shows what a running stage is doing.** A stage node now
  reads `remediating · round 2 · lint failing`, `retrying after gate: PR not
MERGED`, `escalated sonnet → opus` or `idle 12m`, followed by elapsed time,
  cost so far and time since the last activity, each state with its own icon
  and colour. Fix commits (sha and headline), failed gates, recovery attempts
  and model escalations appear as child nodes, and the tooltip carries the
  same detail. Gate, recovery and escalation data come from the run's runtime
  state; fix commits and failing checks are read from the stage's tool output,
  which is a heuristic until the orchestrator emits a structured event. The
  new `pipeline.idle_indicator_seconds` (default `600`, `0` disables) sets when
  a silent stage reads as idle (#1897).

- **Cache affinity and session lineage.** When the previous stage warmed a
  prompt cache on the same provider, routing keeps its model when a switch
  would cost more in cache writes than the cheaper model saves. It does this
  only over the pipeline's own choice and never above the mode ceiling. Each
  stage's history record now carries a `lineage_id` and whether a session
  resume was attempted and accepted. Every provider, model-family,
  effort-class or expiry handoff is logged and recorded with its estimated
  cold-start cost. Adapter manifests declare their cache behaviour, and
  `nightgauge cost realized` compares list-price routing cost with realized
  cost per successful run (#55).

- **Blog watch: a verdict for every vendor post.** The new
  `nightgauge-blog-watch` skill and `nightgauge blog-watch
{detect,screen,record,adopt}` find new posts on allowlisted https sources
  (`blog_watch` in config; Anthropic engineering by default), screen their text
  in block mode, and record exactly one of `Adopted`, `Already covered`,
  `Already filed`, `Declined` or `Deferred` per post in an append-only log. A
  re-run never re-evaluates a recorded post. Only `Adopted` files an issue,
  labelled `type:feature` + `area:blog-watch` and parked in Backlog (#185).
- **Health reports per-change outcomes.** `stage-effectiveness` now reports the
  share of merged issues that reached merge with no retry, re-run or backtrack,
  and how closely each merge's files matched its plan; `reliability` reports
  the change failure rate over finalized survival verdicts, excluding and
  counting changes still inside their observation window. The values are
  unscored metrics: no dimension or overall score changes. See
  `docs/HEALTH_MONITORING.md`.

- **Copilot honours the stage's allowed tools.** A stage that declares allowed
  tools now runs Copilot with matching `--allow-tool` / `--allow-url` flags
  instead of `--allow-all-tools`, on both the Go and SDK paths. Tools with no
  Copilot equivalent (such as `Task`) are denied and logged as a warning. Stages
  that declare no tools keep `--allow-all-tools`.

- `scripts/evaluate-adapter-matrix.ts` runs one issue through all six pipeline
  stages per adapter and writes a JSONL adapter × stage report with model,
  token and control evidence. It is opt-in behind `NIGHTGAUGE_SKILL_EVAL_LIVE=1`.
  Ollama and LM Studio rows are skipped by the agentic gate, and missing CLIs
  are recorded as unavailable. Gemini and Copilot now have eval spawn profiles.
  (#2)

- **Pin or cap one issue's model with a label.** `model:pin-<band>` runs the
  pipeline-chosen stages on that band; `model:max-<band>` keeps every routed
  stage, retries included, at or below it. Explicit per-stage config, the
  `minimum_model` floor and the performance-mode ceiling still win. Conflicting
  or malformed labels warn and are ignored. Labelled runs are recorded as
  forced and left out of model-routing accuracy. See
  [CONFIGURATION.md § Issue-label model overrides](docs/CONFIGURATION.md#issue-label-model-overrides).
- **A stage whose tool results never join now says so at exit.** When every one
  of the 200 tool calls kept in a stage's exit record carries an id but no
  result ever joined, the `[forensic-capture-gap]` self-check now reports that
  the result join path has diverged, instead of the record reading as calls that
  quietly succeeded. The Bash ring keeps the same check disabled on purpose: its
  10 entries can all be in flight in one parallel turn (#457).

### Added

- `nightgauge config init --detect` writes a config from the `origin` remote
  with no GitHub Project linked. Unlike plain `config init`, its output loads
  straight away, and it makes no GitHub query.

### Fixed

- **feature-validate fails when acceptance-criteria verdicts sit under the
  wrong key (#2671).** A validate context that recorded verdicts as
  `acceptance_criteria[{index, verdict}]` passed the gate, and pr-create then
  dropped every verdict and marked each criterion not verifiable. The gate now
  rejects verdicts under `acceptance_criteria`, or a `verdict` field inside
  `acceptance_criteria_verdicts`, naming the expected
  `{index, text, status, evidence}` shape; pr-create refuses the same file.

- **Pipeline PRs close their issue again when the diff meets every criterion
  (#2665).** Since #2655 a PR says `Closes #N` only when every acceptance
  criterion is met, but criteria the diff answers resolved "not verifiable":
  feature-validate wrote its verdicts under names pr-create does not read, so
  every PR said `Refs #N` and left its issue open. pr-create now checks each
  criterion against the branch diff: which files changed, what a heading
  gained, whether a named test exists and feature-validate confirmed the test
  run passed. An unmet answer from any source keeps the issue open. "Not verifiable" is kept for criteria
  that need a device, a deploy or an operator, and the PR names the step. A
  criteria list stored twice renders once.

- **Containment no longer trusts a write record that missed a sub-agent's
  writes (#2660).** A stage that delegated through `Task`/`Agent` counted as
  fully recorded even when none of the sub-agent's tool calls reached the
  stream, so a sibling file the sub-agent wrote was reported as someone else's
  concurrent edit. Nested calls and sub-agent messages are now linked to their
  `Task`/`Agent`/`Workflow` delegation by `parent_tool_use_id`, so a sub-agent
  that answered without calling a tool still counts as observed; a delegation
  with no observed activity, or a record past its new 4 MiB total cap, falls
  back to filesystem-diff attribution, and the failure says why instead of
  always claiming the adapter supplied no record. A delegation
  the harness rejected (errored result, no nested calls) does not count when
  the same stream has linked another delegation's nested calls, and the link
  holds whichever stream shape delivers the nested call.

- **Reading a sibling repo no longer pins a concurrent edit on the stage.**
  Worktree containment now counts only write evidence. A read-only shell
  command such as `cat` or `git diff` on a sibling file, a non-write tool that
  carries a path, or a command whose first word happens to equal a sibling
  repo's name no longer marks that file as the stage's write. A concurrent edit
  to it is reported as a warning. Writes through Write/Edit, redirects, `tee`,
  `sed -i`, heredocs and `apply_patch` still fail the stage (#2659).

- **A concurrent edit to a clean file in a sibling repo no longer fails the
  running stage (#2656).** Worktree containment used to attribute every sibling
  path that went clean → dirty during a stage to that stage, so an operator or
  supervising session editing a sibling file failed the run and halted the
  repository's dispatch. A clean → dirty path is now the stage's only when its
  own tool calls name it — a write tool's file path, or a shell or patch command
  naming the path. Every other such path is a `[containment-ambiguous]`
  warning. When the adapter supplies no tool calls, the stage still fails, and
  the message says the attribution was by filesystem diff only.

- **issue-pickup no longer fails a run whose branch already exists (#1919).**
  The fix for the lost `BRANCH_NAME` variable (#1930) did not close the gap.
  When the deterministic runner punts to the skill, the model still owned the
  context file, and it often ended its turn before writing it or wrote invalid
  JSON. A larger model cannot fix that, so the run was paid for twice. Now,
  after a skill-path pickup exits 0 with HEAD on the issue's branch, the
  orchestrator rebuilds a missing, invalid or schema-mismatched
  `issue-{N}.json` with the deterministic runner's builder. A file that only
  lacks `branch` still gets just the branch. A valid file is never touched, and
  a run that created no branch still fails the gate.
- **Every stage-exit record now says why it has a gate verdict or not
  (#1919).** The post-condition gate runs only on exit 0, so a non-zero exit, a
  kill or an adapter error wrote a blank `gate_reason`. Those blanks were 18 of
  the issue-pickup failures behind #1919. `gate_reason` now reads
  `gate not run: …` and names the exit code and terminal kind. `gate_kind`
  stays empty when no gate ran.

- **Discovered follow-up work is now filed on extension-run pipelines.**
  Concurrent slots run the extension's orchestrator, which never reached the
  `followup-materialize` stage, so every run's discovered-work capture was left
  behind. After a verified merge the extension now runs
  `nightgauge followup materialize <N>` and writes a `followup-materialize` exit
  record. An empty capture is no longer silent: the scheduler logs and traces
  the skip, and the CLI prints an explicit empty result (also under `--json`).
  The NGD050 remedy names the exact command to file an orphaned capture (#2638).

- **`evaluate-skills --models fable` now runs green in mock mode.** Every
  skill-eval scenario ships a `fable` fixture, so the fable column no longer
  errors with a missing-fixture cell (#383).
- **A feature-dev retry is no longer failed on the previous attempt's dev
  context (#2637).** When a retry wrote no `dev-N.json`, the gate judged the
  one the earlier attempt left and booked its failing tests as
  `dev_tests_failed`, charging the lifetime cap and feeding the cascade
  breaker. The gate now receives the stage start, and a handoff whose mtime
  (and `created_at`, when it parses) predates it fails as the new parked kind
  `dev_context_stale`: not judged, not charged, held for an operator.

### Added

- **Agentic stages report their phases from evidence, not narration (#1887).**
  After `feature-planning`, `feature-dev` or `feature-validate` exits 0 and
  passes its gate, the scheduler maps each registry phase to the artifact that
  proves it (the handoff file, the plan, the pushed commit, and so on). A phase
  with that proof is recorded `complete`. A phase with no proof stays
  `unreported` and is never counted as observed. Markers and inference keep
  their outcomes. `nightgauge phase reconcile` prints the same verdicts as JSON,
  and the extension's non-scheduler pipeline route replays them after each
  agentic stage's gate, so both routes report from the same evidence.

- **`model_routing.excluded_models` and `excluded_efforts` keep automatic
  routing off specific models and effort levels (#2063).** Every automatic
  path (stage defaults, eval advice, escalation, the `minimum_model` floor, a
  forced retry tier) lands on the strongest remaining model and effort; for
  example `excluded_models: [claude-fable-5-1]` runs `frontier`'s L/XL
  reasoning stages on Opus 5.5. Unknown values, and explicit pins naming an
  excluded value, are config errors.

- **`nightgauge eval report` turns effort-sweep records into an
  `effort_default` recommendation (#2119).** It prints a per-effort table (n,
  pass, objective, quality, variance, cost, wall time, attempts) for one model
  on one control hash, compares other models swept on that hash, and applies a
  documented rule: the cheapest, then fastest, effort within a quality
  tolerance of the best that met the objective criteria in every run. Ties and
  under-sampled data are reported as such, never recommended. `--json` emits
  the report as JSON, and `--emit-patch` writes a diff of
  `behavior.effort_default` for both registry copies for you to apply in a
  pull request.

- **Pull requests the pipeline did not author now get a severity-ranked review
  (#1285).** The new `PR Review` workflow runs correctness, security and
  plan-compliance passes on each such pull request and posts one advisory
  comment as `github-actions[bot]`, edited in place on every push. Findings are
  ranked blocker, major, nitpick, with at most five nitpicks shown. The review
  never blocks a merge. Set the `NIGHTGAUGE_PIPELINE_AUTHORS` repository
  variable to the pipeline's bot login so its own pull requests are skipped.
  See `docs/PR_REVIEW_PASSES.md`.

- **Discovered work is now filed after every merge, under one set of filing
  controls (#480).** A new `followup-materialize` stage runs after pr-merge on
  every issue and turns the run's `discovered-work-{N}.json` records into
  issues with a type label, Priority, Size, Status=Backlog and a
  `Discovered in #N (run R, stage S)` line, through
  `nightgauge followup materialize <N>`. It skips records already filed,
  comments on an open issue with the same title instead of duplicating it, and
  consumes the capture. The scheduler skips the stage without a dispatch when
  nothing was recorded. A new `follow_up_filing` config key (`enabled`, `mode`,
  `max_per_run`, `allow_untrusted_authors`) governs it and `spike materialize`:
  the default is report-only, a missing or broken config fails closed to
  report-only, and records beyond the per-run cap are refused with exit 3
  instead of truncated. Spike materialization therefore gains a kill switch and
  a cap; an in-cap run in file mode is unchanged.

- **`nightgauge eval sweep` runs the control issue once per effort of one model
  (#2118).** Each cell records cost, wall time, attempts, an objective pass/fail
  and a quality score. Cells run one at a time in separate clones that refuse
  pushes to `main`. `--max-usd` stops the sweep before a cell that would exceed
  it and exits 1. Live mode is not available yet: `nightgauge run` cannot stop
  before pr-merge. See
  [Whole-pipeline effort sweep](docs/MODEL_EVALUATION.md#whole-pipeline-effort-sweep).

- **`nightgauge-model-watch` turns a model release into reviewable work (#83).**
  `nightgauge model-watch classify --input <dir>` reads a provider's fetched
  release pages and proposes a registry patch: the new descriptor and the
  demotion of the model it displaces. It also reports new effort levels,
  thinking/effort 400 defects, and overlay proposals with issue drafts. It works
  for any provider from a manifest, screens vendor quotes for prompt injection,
  and never writes the registry. See
  [Adding a model](docs/MODEL_ADAPTATION.md#6-adding-a-model).
- **Health has tiered control bands over per-run cost (#1286).** A run whose
  cloud cost is 1σ, 2σ or 3σ above a stable rolling baseline is recorded,
  diagnosed, or raised as a cost-health finding, as defined in a
  version-controlled tier file. The band stays dormant until the baseline is
  proven stable; current history does not pass, so it ships disabled. See
  [Control Bands](docs/HEALTH_MONITORING.md#control-bands).
- **Program items validated by the retired bypass keep releasing dependents
  (#2575).** A trusted `<!-- opencode-program:validated -->` comment now counts
  as the post-merge validation marker; an untrusted copy is still ignored, and
  the post-merge hook still writes only `<!-- nightgauge:validated sha=… -->`.

- **Record findings discovered outside a pipeline run (#102).**
  `nightgauge finding record` saves an environment gotcha, precondition or API
  shape to `.nightgauge/findings.jsonl` in the main checkout, and
  `nightgauge finding list` reads it back. Continuous improvement turns
  pipeline-scope findings into proposals and lists project-scope ones in its
  report. Feature planning adds a Known Findings section when a finding
  concerns a planned path. With no findings file, nothing changes.
- **Stages record out-of-scope work instead of widening or dropping it (#479).**
  feature-planning, feature-dev and feature-validate now apply one rule: work
  this issue's acceptance criteria need still backtracks with
  `SCOPE_DISCOVERED`; anything else is captured with
  `nightgauge discovered-work record` and the stage continues. Pre-existing
  test failures, out-of-scope review findings and actionable Out of Scope plan
  entries are recorded. The rule lives in
  [docs/FEEDBACK_LOOPS.md](docs/FEEDBACK_LOOPS.md#record-vs-backtrack-deferrable-discovered-work).
- **Recover an issue's full decision chain from its number (#1283).**
  `nightgauge trace list <issue>` lists every traced run, oldest first.
  `trace export` now adds `issue_runs`, `merge` (PR, merge SHA, who merged it)
  and `survival` (the post-merge verdict). A piece that cannot be recovered is
  marked `unavailable` with a reason. The post-merge hook now records the merge
  actor from the forge on the survival record. Records written before this
  change report the actor as unavailable.
- **Discovered-work capture substrate (#478).** A run can now record follow-up
  work it found but must not do itself: `nightgauge discovered-work record`
  validates each record (closed type, priority and size enums, a one-line
  summary, repository-relative file hints) and appends it to
  `discovered-work-{N}.json` in the pipeline state directory. A refused record
  names the field and leaves the file unchanged. `discovered-work list` prints
  an issue's records, and `discovered-work orphans` and doctor check NGD050
  report files no run will materialize, without deleting them. The SDK exports
  the matching `DiscoveredWorkContextSchema`. No stage records anything yet;
  ADR 027 records the design.

- **Live phase progress and run output for CLI-started runs (#586).** The
  scheduler now writes the run snapshot on every phase event, not only at stage
  boundaries, so a `nightgauge run` started in a terminal shows its current
  phase in VS Code while the stage runs instead of `0/N`. The run's tree node
  names its session log, and `Nightgauge: Open Run Output` opens it. A test now
  pins `run --adapter` help to the adapter registry.

### Removed

- **Dormant batch mode (#366).** Six stage skills, the pr-create runner, the
  SDK and the extension consumed `batch-{E}.json`, `planning-batch-{E}.json`
  and `dev-batch-{E}.json`, but nothing ever wrote the first one, so the path
  never ran. It is gone, with `skills/_shared/BATCH_MODE.md` and each stage's
  batch phase; phase indices after it shift down by one. One PR per epic
  still comes from the epic-branch flow.

### Added

- **A Codex interactive TUI stage is no longer closed as an orphan while you
  work in it (#431).** A new IPC verb, `pipeline.notifyStageAlive`, refreshes a
  run's lease and its on-disk snapshot without changing stage state. The VS
  Code extension sends it when the Codex terminal shows real activity, at most
  once a minute and never on a timer.

- **A closed program issue releases its dependents only once main is green
  (#2574).** The post-merge hook now comments a validation marker on the merged
  issue when the merge commit verifies green, and never on red, pending or
  unreadable checks; a re-run does not post it twice. The scheduler,
  `nightgauge next` and `nightgauge program status` hold a dependent behind a
  closed `program:` blocker until that marker is there, read only from users
  with write access or trusted bots. Blockers outside a program still release
  on closure. A program issue closed before this change holds its dependents
  until you re-run `nightgauge hook post-merge` for it. `program status` now
  counts an issue as validated only when it carries the marker.

- **`nightgauge program status` reports a program's progress (#2573).** One
  command reads a programs file and prints, per program, how many of its
  issues are open, closed, validated and dispatchable now, with each blocked
  Ready issue and why.

- **The work-order frontier now agrees across repositories (#2573).**
  `nightgauge next` looks up a dependency on no board it read, as the
  scheduler does: closed satisfies it, and open or unconfirmable blocks it.
  It used to list such a dependency and dispatch anyway. A Ready issue whose
  only blocker is a closed board item is no longer reported as a cycle.
  `epic plan-waves` keys issues by repository, so `acme/api#7` and
  `acme/web#7` no longer collide, and it reports blockers outside the planned
  set instead of dropping them. A deferral by `deps-gate check` now names a
  blocker in another repository as `owner/repo#N` instead of a bare `#N`.

- **Auth-failure Action Center card on the default single-identity path (#4).**
  A stage that fails on a GitHub permission error (`HTTP 401`,
  `invalid auth method`) now raises the "Authentication failed" card even when
  no identity checker is configured. It shares one card with the identity preflight, and
  the card shows only the classifier's reason, never raw output.

- **Projects can declare environment preflight checks (#101).** List commands
  under `preflight.environment` in `.nightgauge/config.yaml`, for example
  `run: [curl, -sf, http://localhost:3001/health]` with a `remedy`. Every
  stage runs them before doing any work, through the new
  `nightgauge preflight environment` verb. A failed check stops the stage
  with your remedy instead of letting the agent misread a broken local
  environment as a code defect. The run is recorded as `environment_halt`
  and the issue is held until you fix the environment and run
  `nightgauge autonomous clear-failures`. It is not charged as a failure and
  it does not skew routing calibration. Commands run without a shell, use
  typed `expect` assertions and a timeout, and are read only from the main
  checkout's config.

- **Shared model overlays for Claude and OpenAI models (#81).** Every Claude
  model now renders with an `anthropic` overlay (run the named `nightgauge`
  command, carry out each step explicitly), and Opus 5.5 and Sonnet 5.5 add
  fragments that relax it: no extra verification pass, tight PR and issue
  bodies, no per-call narration. GPT models get an `openai` overlay covering
  missing Claude-only tools, exit codes and completion. The `grok-4.6` overlay
  no longer restates registry facts. See `docs/MODEL_ADAPTATION.md` § The
  corpus today.

- **Declared `file_ownership` sets are checked against their issue's ACs
  (#561).** `nightgauge issue check-ownership` reports
  `FILE_OWNERSHIP_UNSUBSTANTIATED` when a declared set has no test file but an
  AC asks for a test, when it names a generated mirror (the finding names the
  canonical file), or when it names a path that does not exist and that no AC
  says to create. `issue-audit` reports these findings as warnings.
  `issue-create` keeps a sub-issue with findings in Backlog instead of
  promoting it to Ready. `epic plan-waves` now shows whether each issue's
  target files were `declared` or `inferred`.
- **The model-eval corpus supports one pinned control task (#2117).** A task
  marked `control: true` names a real GitHub issue and a frozen base commit, and
  records a content hash over the issue's title, body and base SHA. The task
  loader rejects a second control and a task file that no longer matches its
  hash. `scripts/evaluate-models.ts` compares the live issue with the hash before
  dispatching any live cell, and `--verify-control` runs only that check. The
  eval workspace provider now honours `fixture.repo` for `base-commit` fixtures,
  so a control can live in its own repository. Registering the control itself
  waits on creating the public fixture repository.

- **Epics must say what would kill them and who asked (#105).** `issue-create`
  writes `Falsifier:` and `Demand:` lines in every epic's `## Summary` and asks
  the requester when no falsifier can be named. `issue-audit` reports a missing
  line as a `MISSING_EPIC_FALSIFIER` / `MISSING_EPIC_DEMAND` warning, and audit
  epics generated by the binary carry both lines.

- **Skill-caused diagnoses now leave a regression scenario behind (#1287).**
  When check-triage or retro attributes a failure to a skill instruction or
  agent configuration, `scripts/generate-eval-scenario.ts` turns the diagnosis
  into an eval scenario and mock fixture. It writes them only if the scenario
  passes on the corrected decision, fails on a non-answer and fails on the
  decision the skill made before the fix, and it never overwrites an existing
  scenario. Triage records gain `cause.kind` and a `skill_regression` block;
  see `docs/SKILL_EVALUATION.md`.

### Fixed

- **A reopened issue's old validation marker no longer stands in for its next
  merge (#2629).** The post-merge hook now skips writing the marker only when
  one already names this merge commit, and the program dependency gate,
  `nightgauge next` and `program status` judge the newest marker against the
  issue's latest closing merge: a marker older than a newer merge for another
  SHA leaves the issue unvalidated until that merge is marked.

- **Action Center cards are aged from when the condition began (#1582).** A
  `main` red for ten hours, or a PR waiting a day for review, no longer reads
  "just now" because a sweep only just stored it. Decision requests carry an
  optional `onset_at`, which the human-gate and default-branch-health producers
  fill from forge data. The row's age and the order within a severity band
  both use it. Where onset is unknown, the row reads "observed …".

- **A resumed run no longer merges past acceptance criteria added after its PR
  opened (#2623).** Resuming at pr-merge now requires the issue's current
  criteria to match the fingerprint recorded when the PR was created; otherwise
  the run re-plans and reuses the open PR. As a backstop, pr-merge changes
  `Closes #N` to `Refs #N` and lists any unchecked criterion the run never
  reconciled, so the merge leaves the issue open.

- **A PR that picks up a conflict in the merge queue is sent back to be
  resolved, not failed** (#2611). pr-merge now names the conflict
  (`merge-queue-failed: merge conflict with main: …`), and conflict recovery
  rebases the branch: a real conflict rewinds the run to `feature-dev` on the
  same branch, and a stale one re-enqueues. Failed merge-group checks and
  closed PRs are reported as before. A queue entry marked unmergeable only
  because an entry ahead of it conflicts is now waited out, and re-enqueued if
  GitHub removes it while the PR is still mergeable, instead of failing.

- **An epic no longer auto-closes while its decomposition is unfinished
  (#1581).** Closing its only filed sub-issue used to close the epic even with
  planned items and acceptance criteria still unticked in its body. An
  unchecked task-list item now holds the epic open unless every issue it
  references is a closed sub-issue, and `nightgauge hook post-merge` reports
  which epic it closed, or that it declined as `unfinished_decomposition` and
  the items still pending.

- **Action Center bands now rank the way they read (#1583).** The tree shows
  one band per severity, most urgent first: "Blocking the fleet", "Blocking a
  run", "FYI". The lowest band no longer reads "Needs a human", and a red
  default branch sits above green dependency-update PRs.

- **Doctor no longer reports a stale binary for the same commit (#2612).**
  NGD001 compared version strings verbatim, so a `make build-cli` binary
  (`v0.7.2-70-g0a198e35`) and a packaged one (`0.7.3-0.20261027102022-0a198e354e6e`)
  built from one commit were flagged stale. Versions carrying a commit hash are
  now compared by commit.

- **Worktree containment no longer fails one issue for another issue's
  leftovers (#2608).** The retry ledger in `containment/attributed.json` now
  records which issue attributed each path, and only a retry of that issue
  re-attributes it. Other issues treat the path as pre-existing operator work.
  A ledger in the old, unowned shape is ignored and rewritten.

- **A run killed by a network outage now gets its post-merge path once its PR
  merges (#2607).** The autonomous scheduler records the PR of a run that ended
  on a transient failure. It re-checks that PR on each scan until the forge
  answers. A merged PR runs the post-merge path once: validation marker,
  main-check verdict, epic rollup and Done on every board. An open PR returns
  the issue to Ready, and the next run resumes on that PR. `revert-status` no
  longer asks a human to move the issue when the forge was unreachable; it
  queues a retry. See
  [PR Recheck After a Transient Failure](docs/AUTONOMOUS_ORCHESTRATOR.md#pr-recheck-after-a-transient-failure--2607).

- **Reconcile no longer closes unstarted sub-issues of an epic that a partial
  PR closed (#2602).** The orphan-sub closer used to close every open
  sub-issue of an epic closed as completed. It now closes one only when the
  epic was closed by merging its own `epic/<N>-` branch, or a merged PR names
  that sub-issue as closing or otherwise references it. A mention by the slice
  PR that closed the epic does not count. Every other open sub-issue stays
  open and is reported as `orphan_sub_flagged`; `project reconcile` and the
  post-merge hook now print a flagged count (`orphanSubsFlagged`). The epic
  rollup also no longer re-closes a reopened epic while a sub-issue still
  carries the old closer's comment and no PR has closed it since. Reopen that
  sub-issue or close the epic by hand to release it.

- **A required check that failed and then passed on re-run is green (#2603).**
  Among check runs with the same name, app and commit, only the latest run
  counts, as in GitHub's ruleset, even when the re-run ran as a new workflow
  run in a new check suite. `nightgauge ci checks-complete`, the
  post-merge hook and `scripts/post-merge-check.sh` used to report such a merge
  RED, so the validation marker was never posted. A success followed by a
  failure is still RED, and a commit status never masks a check run of the same
  name. The hook's RED line now counts the checks it lists.

- **A PR that meets only some acceptance criteria no longer closes its issue
  (#2595).** feature-validate records a `met`, `unmet` or `not_verifiable`
  verdict per acceptance criterion, and pr-create combines it with a
  deterministic re-check on the branch. If any criterion is unmet, the PR body
  says `Refs #N` and lists the unmet criteria. The post-merge hook then leaves
  the issue open, returns its board row to Ready and comments the remainder,
  instead of closing it as Done. The Validation line no longer reads
  `Unit tests: not run (829 passed, 0 failed)`: it reports what ran and who
  confirmed it.

- **`knowledge stamp --stage` works in stages the VS Code extension runs
  (#2576).** Extension-spawned stages now receive `NIGHTGAUGE_DISPATCH_MODEL`
  (the model the stage launched with, for every adapter) and
  `NIGHTGAUGE_STAGE`, as Go-dispatched stages already did. Before, recording
  provenance on a planning decision failed in every extension-run stage.
- **The serve daemon's attention sweep and board probe keep authenticating
  past the GitHub App token's hour (#2578).** The daemon caches a router per
  board, and that router held the installation token as a string. One to
  seven hours after `serve` started, every sweep and probe failed with
  `401 Bad credentials` on every repository until a restart. Routers now
  carry a token source that re-mints the installation token before it
  expires. A REST `401` is now classified as an authentication failure, so
  the sweep skips the repository instead of failing one producer at a time.
  A sweep that GitHub rejects raises one "GitHub rejects the credential"
  card per owner. The card names the affected repositories and retracts
  itself once they sweep cleanly.
- **`epic complete` no longer enqueues the epic PR before GitHub has computed
  its mergeability (#2584).** Every merge-queue enqueue now waits, within the 15-minute CI
  budget, until the PR is mergeable and its checks are green. A PR that is still
  settling is reported as `integration_pending` and retried without a new epic
  comment; red checks still report `integration_ci_failed` and name the failing
  checks.

- **An architecture-approval pause is held for a human instead of being booked
  as an operator stop (#2577).** A run that halted at the approval gate after
  `autonomous stop` was rewritten to `operator_stop`, reverted to Ready with no
  Action Center card, and re-planned into the same gate on the next dispatch. A
  kind that carries a human hold now keeps its verdict during a pending stop:
  the issue is sidelined, the approval card is raised, and the card is
  retracted as soon as the approval label or file releases the hold. After
  approval, the re-dispatched run reuses the approved plan and starts at
  feature-dev instead of running feature-planning again.

- **The coverage card's "Add to the workspace manifest" action works when the
  active folder is a member checkout (#2540).** `workspace.addRepo`, the
  workspace repository panel and the coverage sweep now find
  `.vscode/nightgauge-workspace.yaml` in the launch root, the current root or a
  registered repo path, instead of only the current root. The sweep no longer
  raises coverage cards for repos the manifest already lists, and when no
  manifest exists the action fails with an error naming every path searched.

- **A publication-boundary denial parks one issue instead of halting the
  repository (#2562).** feature-planning now checks every planned new path with
  `nightgauge gate check-publication` (backed by the new
  `scripts/publication-boundary-check.py --classify`), and `FeaturePlanningGate`
  fails a denied or unclassified path as `not_pipeline_actionable`. When
  ci-local's `publication boundary` step rejects a path the change adds,
  feature-validate emits `NOT_PIPELINE_ACTIONABLE`. The issue is labelled
  `owner-action` and parked for an owner publication decision, and the queue
  keeps running. `scripts/ci-local.sh` also runs `npm ci` before its first step
  when `node_modules` is missing or stale, so a fresh worktree's first run no
  longer fails on missing dependencies.

- **Routing accuracy now measures the model feature-dev actually dispatches on
  (#2537).** The learning corpus compared feature-dev's served model against the
  router's run-wide tier (`dev_model`), which the feature-dev stage default
  overrides on every dispatch, so most elevated-mode runs booked a sonnet/opus
  miss. Dispatch and the prediction now share one selection function
  (`PlannedStageModel`). The scheduler records its feature-dev result as
  `routing.pickup_recommendation.dispatch_dev_model`, and both outcome writers
  score that field. Older contexts without it record no prediction and are
  excluded from accuracy.

- **An epic is no longer closed while its branch has commits not on `main`
  (#2560).** Every epic-close path — the scheduler,
  `nightgauge epic auto-close`, `nightgauge hook post-merge`,
  `nightgauge project reconcile` and `nightgauge epic complete` — now merges `main` into the epic branch
  (resolving CHANGELOG-only conflicts), opens or reuses the epic PR and merges it
  through the merge queue, and closes the epic only after that. A conflict or red
  CI leaves the epic open with a comment and an Action Center card.

- **Grok runs now advance inferred phase markers (#559).** A Grok
  `streaming-json` `tool_call` line was invisible to phase inference on both
  the CLI and VS Code paths, so Grok-driven feature-dev, planning and validate
  stages stayed on their first phase. `run_terminal_command`, `read_file` and
  `grep` now map to `Bash`, `Read` and `Grep` ahead of the unchanged rule
  tables; `tool_call_update` lines are ignored. Grok's file-writing tools stay
  unmapped until a capture records their input keys.

- **A pr-merge waiting on its background gate is no longer killed, and a
  transient kill no longer strands the issue (#2554).** Each Claude Code
  background task now defers the runaway kill for up to
  `pipeline.progress_runaway.background_task_ceiling_ms` (default 45 minutes)
  measured from when that task started, instead of 20 minutes from the last
  productive signal, which ran out mid-`ci-local.sh` on a resumed pr-merge. A
  `runaway_progress` kill now takes the stall-kill route (30-minute backoff,
  no lifetime-failure charge), and a transient failure on an open PR returns
  the issue to Ready so the retry resumes at pr-merge on that PR; other
  failures still go to In review. A failed resume is no longer reported as
  `Outcome: already-resolved`.

- **A re-dispatched issue with an open PR now starts at pr-merge (#2550).** The
  fast-forward marked pr-create complete without beginning it, and the
  pipeline's state service drops a completion for a stage that never began
  (#2536). pr-create then ran, and failed because `validate-{N}.json` was
  missing. The fast-forward now begins pr-create before completing it.
- **A BLOCKED verdict that quotes another tool's quota no longer suspends the
  fleet (#2551).** A stage that ended BLOCKED because a tool it investigated
  was out of quota had the quoted usage-limit text read as an Anthropic quota
  failure. That applied the global one-hour dispatch cooldown to every repo.
  The scheduler now holds such an outcome for that issue only. Real adapter
  quota failures still set the cooldown. The new
  `nightgauge autonomous clear-cooldown` lifts a cooldown without the VS Code
  extension.

- The VS Code extension README now tells you to run **Nightgauge: Run Doctor**
  to check your prerequisites; it named the removed Adapter Doctor command
  (#2099).
- `nightgauge doctor`'s guided session now names each check as it starts on
  terminals without the live spinner (`TERM=dumb`, `NO_COLOR`, screen readers),
  with a `RUNNING <check>` line before its result, so a slow check is no longer
  silent there (#2095).
- The autonomous scheduler now dispatches a Ready issue whose open PR is only
  behind its base branch (green, strict up-to-date policy); the run resumes at
  pr-merge, which rebases it. Previously the issue stalled in Ready. A behind PR
  with a failing required check is still held for a human (#2544).
- **A re-dispatched issue with an open PR resumes at pr-merge even after its
  worktree is gone (#2541).** The autonomous scan already lists each repo's
  open PRs; it now carries a dispatchable issue's open, unblocked PR number
  (conflicting PRs included) with the dispatch. When `pr-{N}.json` was swept
  with the worktree, the run restores it from that PR, confirms it is still
  open, and skips pickup through validate instead of re-running them on
  shipped work. Dispatches without an open PR are unchanged.

- **pr-merge no longer fails a CLEAN PR over a Copilot review rule (#2539).**
  `nightgauge pr ruleset-precheck` reports `copilot_code_review` under the new
  `advisory_rules` field instead of as a blocker, since a Copilot review request
  never gates a merge. When the precheck still says a PR cannot merge, the
  orchestrator checks the PR's live state first: a CLEAN PR or one with checks
  still running is retried instead of failed as a repository-configuration dead
  end, and failing checks are named as the cause. The Copilot review request in
  `--auto-satisfy`, which no longer had anything to satisfy, is removed.

- **`nightgauge health gate-metrics` sees gate results from pipeline runs again**
  (#2535). `gate record-metric` wrote only to the per-checkout directory, which
  for a pipeline worktree is deleted on cleanup, so the health report had no new
  data. Each record now also goes to the clone's `logs/gate-metrics.jsonl`,
  which the report reads; the in-run validation gate still reads only its own
  checkout. Malformed lines are reported in one summary warning, not one per line.

- **Health findings no longer name an empty stage as the bottleneck (#2536).**
  A stage completion that arrived before any stage began booked a stage named
  `""` with a duration of about 292 years. Such a completion now books nothing
  and logs a warning, and an editor `complete` for a stage other than the
  one running is rejected rather than booked under the wrong name. The health
  feeder also drops rows that already sit in history with an empty stage name
  or a negative or longer-than-24-hour duration.

- **Credentials orphaned by the extension ID change are now reported (#2513).**
  The extension identifier changed from `nightgauge.nightgauge-vscode` to
  `nightgauge.nightgauge`, and VS Code secrets are scoped per identifier, so
  Slack, Discord, Mattermost and platform credentials saved by the old build are
  unreadable. On activation, the extension now raises one Action Center card
  listing each enabled feature whose credential is missing and the command that
  re-enters it. The "no credential" warning is logged once per session instead
  of on every stage. Re-enter your credentials after upgrading; see
  `docs/MIGRATION.md`.

- Discord and Slack run cards now show `Custom` and the pinned model per stage
  (for example `Custom · Haiku (pickup, pr-create) · Opus (planning, dev, …)`)
  when `pipeline.stage_models` pins are honored, matching the status bar,
  instead of a stale preset's "up to Fable". `pipeline_meta` records the same
  `effective_mode` and `stage_model_pins`. A pinned stage's cost cap no longer
  takes the preset's multiplier (Frontier tripled it); the pinned model's own
  scale still applies. Runs without pins are unchanged (#2527).

### Changed

- Every routing mode, the default `automatic` included, now starts each stage
  from one built-in table: `feature-planning`, `feature-dev`,
  `feature-validate` and `pr-merge` run on Opus 5.5; `issue-refine`,
  `issue-pickup` and `pr-create` run on Haiku 5.5. The router can raise a
  reasoning stage but no longer lowers it below Opus. Opus stages always send
  an explicit effort: `medium` for planning and pr-merge, `low` for validation,
  and `low` for feature-dev, raised to `medium` or `high` by the issue's
  complexity unless `model_routing.effort_auto` is `false`. Explicit
  `pipeline.stage_models`, `model_routing.stage_efforts`, `minimum_model`, the
  environment overrides and the `efficiency`/`maximum` performance modes still
  win. Expect higher per-stage cost on reasoning stages than the old Sonnet
  defaults. The docs now list current prices (#2512).

### Fixed

- Resolving an attention card with **Mark done** no longer hangs the daemon. The scheduler
  used to re-enter the attention store while it held its own lock, so the card never resolved
  and autonomous dispatch stopped. Scheduler-held attention updates now run in the background
  (#2528).

- **The VS Code extension's board status writes work without hand-copied field
  IDs (#1501).** The extension resolves the board with
  `nightgauge project resolve --repo` and reads the Status field and its
  options from the board, the same way the scheduler does, caching the result per workspace and
  repository. `project.fields` in `config.yaml` is no longer read by the
  extension, and the "No project configuration found" failure is gone. A
  status write that still fails raises a `board-status-write-failed` Action
  Center card instead of only a log line, and `nightgauge doctor` reports a
  board missing its Status, Priority or Size field (`project_fields`, NGD049).
- **`scripts/ci-local.sh` no longer fails on a clean `main` when a pipeline
  stage runs it (#2524).** The gate passed its caller's environment to every
  step, and an extension-hosted stage exports three variables CI never has:
  `NIGHTGAUGE_HOST_CI` flipped the Go CI-auth tests, `NIGHTGAUGE_SKILL_DIR` made
  a skill-selection test read the real skill, and `ELECTRON_RUN_AS_NODE` broke
  the VS Code host smoke tests. The gate now unsets them before any step runs
  (`--env-probe` reports the result), and the affected Go and TypeScript tests
  clear them themselves, so a direct `go test` or `vitest` run is correct too.
- **A stale `.branch-context` no longer sets an unrelated issue's base and parent,
  and the pr-create fallback no longer opens PRs as the operator (#2506).** The
  deterministic issue-context fallback takes the parent from the issue's native
  GitHub parent in its own repository, and the create fallback opens the PR
  through `nightgauge pr create --issue --run-id`, which authors with the
  configured identity and stamps the pipeline marker. `pr create` gains
  `--issue` and `--run-id`.
- **A failed issue with no open PR now ends in the status the revert names
  (#1496).** The scheduler's revert wrote `Ready` while the VS Code extension
  wrote `In review` in the same second, and when the extension landed last the
  issue sat in `In review` with only merged PRs, rejected on every scan. Every
  `In review` writer now requires an open PR whose head branch names the issue:
  the scheduler, `project move-status`/`sync-status in-review` (which refuse
  without one) and the extension, which writes through that CLI.
- The scan's rejection summary now reports `status="In review" (no-open-pr)`
  apart from PR-backed `In review` items, and `nightgauge autonomous status`
  (text and `--json`) lists the In review items with no open PR (#1496).
- A run whose issue context cannot be found now says so at `info`, naming the issue
  and the path it looked in, because that miss silently disables every routed
  `skip_stages` entry. Regression tests pin that a linked worktree and its main
  checkout resolve the same `issue-N.json`. Each stage's state also records
  `auto_retry_reasons` (`rate_limit`, `api_error_<status>`), so a stage that ran
  twice shows why (#1489).
- A `concurrency` block in the machine config now takes effect. The config parser
  dropped it, so `per_repo_max` and `repository_overrides` were ignored and every
  repository ran one pipeline at a time. `config show --key concurrency` prints it,
  and `--tier-audit` classifies it as machine tier (#2510).
- The `users` block (Mattermost user mappings) was dropped by the same parser
  defect, so slash-command authorization never saw it. It is now loaded (#2510).
- **The runaway gate no longer kills a stage waiting on a background task
  (#2517).** A Bash call that outlives its timeout is moved to the background
  and returns its tool_result at once, so it stopped counting as in flight
  while the command kept running. #2505's feature-validate was killed 127s into
  waiting on its own `scripts/ci-local.sh`. The extension now reads Claude
  Code's `background_tasks_changed`, `task_started` and `task_notification`
  events, and a running background task defers the kill like an in-flight tool
  call, still bounded by the 20-minute external-progress ceiling.
- **Refinement no longer demotes a Ready issue to Backlog (#2505).** The
  autonomous scheduler's pre-dispatch refinement used to move the issue it was
  about to dispatch to Backlog, so a failed run left it outside the dispatch
  scan. A pre-dispatch refinement, or a refinement of an issue already at Ready
  or past it, now leaves the board status unchanged. Backlog and off-board
  issues keep the previous behaviour.
- **CI parity now runs this repository's format and lint checks (#2503).**
  `nightgauge ci discover-commands` scans every `pull_request`/`merge_group`
  workflow, not just `ci.yml`, drops runner setup (`sudo`, `$GITHUB_ENV`,
  installs, global git config), returns multi-line `run:` blocks whole, and
  reports the workflow and step of each check in a new `checks` field. Steps
  whose inputs are runner-only `${{ }}` env bindings, `xvfb-run` and
  `git fetch`/`git push` are dropped too. feature-validate records each check's
  result (passed, failed, or skipped when the tool is not installed) in the
  validate context's new `ci_parity` field (schema 2.7).

### Added

- **Recovery actions are now transaction-safe at the IPC layer (#794).** Three
  new verbs, `pipeline.recoveryClaim`, `pipeline.recoveryExecute` and
  `pipeline.recoveryRelease`, let a host resume, restart or discard a stalled
  run. A claim is refused when another claim is held, the run has a live owner,
  or the run snapshot's SHA-256 changed since it was read; while held, ordinary
  run writers fail closed. Execution is journaled in an append-only,
  hash-chained, HMAC-signed log kept under the user's config directory (not the
  workspace), so a partial failure retries from the failed step and a tampered
  journal is refused. Run ids, branches and worktree paths are validated and
  path-contained before use. `ipc.ready` now advertises
  `features.recovery_transactions`. Branch protection is one shared policy
  (`git.ProtectedBranches` / `RefuseBranchMutation`) used by the grounding gate
  and recovery alike.
- **`nightgauge doctor` now checks `project.builtin_workflows` against the live
  board.** The setting was never read, so it drifted silently from the board's
  workflows. GitHub has no API to enable a workflow, so the new
  `project_workflows` check ([NGD048](docs/DOCTOR.md#ngd048)) reports a
  workflow declared one way and enabled the other as a blocker, and warns about
  keys the board does not have and board workflows the file does not declare.
- **A release now checks that the VS Code Marketplace and Open VSX list it.**
  A successful publish call does not mean the listing shows the version: a
  registry can index late, reject a submission after upload, or drop one target
  on a 503. `marketplace-publish.yml` now queries each registry it published to
  until the version is listed for every target (darwin-arm64, darwin-x64,
  linux-x64), and fails the job if that takes longer than 10 minutes.
  `release-watchdog.yml` checks both listings once a day, alongside the
  Homebrew tap. While a listing is behind, it keeps one open issue per channel
  and closes it once the listing catches up. Both checks run
  `scripts/verify-release-channels.sh --channel marketplace|open-vsx`, which is
  now the only automated thing in the repository that queries either registry.
  The docs link check no longer requests open-vsx.org (#1769).

### Changed

- **Autonomous mode trusts issues filed by `github-actions[bot]`
  (#2130).** `.nightgauge/config.yaml` sets `autonomous.trusted_bots` to the
  pipeline's App and `github-actions[bot]`, so the issues CI workflows file
  stay eligible for pickup under the new authorship gate.

- **One health score, one persisted series, and no data never reads as a
  score.** Pipeline health had two stores and two definitions: the dashboard
  showed a 4-component score it computed itself and wrote to
  `health-history.jsonl`, while `nightgauge health trends` and the
  self-improvement loop's verdicts read `health/trends.jsonl`, which nothing
  wrote. Now every completed run appends exactly one entry to
  `health/trends.jsonl` (schema 2), computed by the SDK's 8-dimension engine,
  and the dashboard's headline is that entry, so the number shown is the number
  persisted. A run where no dimension had data is recorded as `null` and shown
  as N/A; it is no longer shown as 0 "critical", gated as 100 "excellent",
  decoded as 0 by the Go readers, or plotted as 0 on the trend chart. Each
  entry stores only the dimensions that contributed and names every excluded
  one with its reason, and the dashboard and `health trends` say how many of
  the eight dimensions a score is made of. The loop verdict names an absent
  series by path. The legacy 4-component score and the "Recalibrate Health
  Score Baseline" command are retired; existing `health-history.jsonl` entries
  measured a different metric and are not migrated (#1898).
- **Learning effectiveness and skill drift score on data the pipeline writes
  today.** Both dimensions were specified against self-tuning logs, experiment
  records and skill-assessment syntheses the pipeline no longer produces, so
  18% of the health weight never had data. Learning effectiveness now reads
  routing- and size-prediction accuracy from `outcomes.jsonl` and calibration
  freshness from `calibration.json`; skill drift reads per-skill regression
  classifications from `skill-effectiveness.jsonl`. Each names its input files
  and reports insufficient data, with the reason, rather than substituting a
  proxy. `skill-effectiveness.jsonl` is now kept as one record per skill change
  with 90-day retention, written atomically, instead of growing without bound
  (#1900).
- **A stage whose phases were only partly observed states coverage, not
  completion.** The pipeline tree read `4/14 phases · 10 unreported`, a fraction
  every reader takes as "did 4 of its 14 steps". It now reads
  `14 phases · 4 observed, 10 unobserved`; fully observed and fully unreported
  stages render as before (#1887).

- **The OpenCode fixture capture script documents what it does not capture.**
  `scripts/capture-opencode-fixture.sh --help` and the testdata README record
  why the real-model and subagent legs stay manual, that cached-token coverage
  waits for the live hosted leg, and that operator state is only inspected
  inside the capture's isolation or with `sqlite3 -readonly` (#1746). A new
  test books the real OpenCode captures through the production stage-record
  pricing path (#1745).

### Fixed

- **A stage on an operator machine is no longer taken for a CI runner (#2514).**
  The extension forces `CI=true` into every stage for its tools, and the CI
  rules of ADR-024 § 5 read `CI` alone, so feature-validate's `nightgauge
doctor` preflight failed on `ci_machine_credentials` and `github_auth` and
  halted every validate. Stages now also carry the operator's own value in
  `NIGHTGAUGE_HOST_CI`, which `config.CIHost` and the GitHub client prefer
  when set; a real CI job is unchanged.
- **verify-and-close no longer closes an issue whose fix exists only on its own
  unmerged branch (#2509).** The already-resolved early exit now closes only
  when the issue branch has no commits beyond the base (default or epic base)
  branch; otherwise it refuses, skips feature-dev when its work is committed,
  and resumes feature-validate then pr-create. Git errors fail closed.

- **pr-merge no longer has the LLM poll CI after it pushes a fix (#2504).**
  The skill now pushes the fix, writes `pr-merge-fix-{N}.json` and exits. The
  deterministic runner then waits for CI and merges or enqueues the PR. If CI
  fails again, the skill runs again, up to `pr.auto_fix_max_attempts`
  sessions; after that the stage fails with `auto-fix-exhausted`. A
  freshness rebase hands back the same way. The runner's CI wait now follows
  `pr.ci_check_timeout`, in seconds.

- **A validation stage that verified nothing is re-run, not skipped.** When
  `feature-validate` exited cleanly but recorded no quality-gate results, the
  `abandoned-commit-recoverable` recovery resumed the run at `pr-create`, so
  the pull request merged with no validation. That recovery is for a stage
  that was killed after committing work; a stage that finished and produced
  nothing now falls through to model escalation, which re-runs it. A recovery
  that does resume past `feature-validate` now records a `validation_skipped`
  anomaly on the run record (#1890).
- **The deterministic merge waits for a required check that has not
  reported.** A pull request that GitHub held `BLOCKED` with nothing pending
  was treated as blocked by something other than CI, and handed to the model
  merge path, which then spent dollars waiting. `pr-merge` now reads the base
  branch's required checks: when one is missing from the PR's checks or was
  skipped, it waits within the existing CI budget. A punt now names which
  required checks were absent, skipped or failing (#1891).
- **Routing no longer fast-tracks a code change as configuration because its
  text mentions config.** `nightgauge issue route` (and the extension's issue
  analysis) classified an issue as a config change from words like "config"
  or ".json" in its title or body, and the `config-only` rule then skipped
  `feature-validate`. A config change now needs a config label, or predicted
  change targets that are all config files on a labelled issue. An unlabelled
  issue never fast-tracks as config, and the routing decision's new
  `change_type_evidence` field says what produced the change type (#1892).
- **An OpenCode stage is no longer failed by a subagent's rejected
  permission.** When only a subagent's tool call was auto-rejected, the
  parent session carried on and exited 0, yet the stage was marked failed
  with `[adapter-permission-rejected]`. A rejection the parent session itself
  receives still fails the stage (#1744).
- **`nightgauge issue add-blocked-by` accepts a blocker in another
  repository.** The blocker argument was read as a bare number in `--repo`, so
  `add-blocked-by 692 acme/api#1253` failed with "invalid
  blocker issue number" even though the planning skill tells operators to use
  the verb for cross-repository blockers. The blocker may now be a number in
  `--repo`, `owner/repo#N`, `repo#N` (a workspace repository's short name, else
  that repository under `--owner`) or an issue URL; `remove-blocked-by` takes
  the same forms. The blocker is resolved in its own repository, and the
  parent-epic guard compares against that repository, so an epic elsewhere is
  refused as its own sub-issue's blocker while a same-numbered issue is not.
  (#1508)

### Security

- **The pipeline works an issue only when someone with write access vouches
  for it.** Trust used to come from the author's `author_association`, which
  calls a read-only outside collaborator `COLLABORATOR` and every org member
  `MEMBER`. It also ignored who approved an issue, let anyone's comments reach
  the model, and was not checked on a manual dispatch at all. Now an issue is
  eligible only when its author has `admin`, `maintain` or `write` access to
  the repository. Where the pipeline runs as a GitHub App, an issue is also
  eligible when such a user applied the new `pipeline:approved` label and
  nothing edited the issue afterwards. No bot's label counts, so a label the
  pipeline's own stages apply never approves anything. On a personal token
  label approval is unavailable, because a label the stages applied could not
  be told apart from the maintainer's. The same gate runs at refinement,
  Backlog→Ready promotion, autonomous dispatch, the dispatch scan, the queue
  (where every queued item claims a slot, whichever route queued it), wave
  sub-issues, IPC `pipeline.runItem`, `nightgauge run <issue>`, before every
  stage of a run, and when a stage reads its own issue. A refused manual
  dispatch names the author, their permission and how to approve the issue. A
  held queue item is released once someone vouches for it. Comments now reach
  a stage only through `nightgauge forge issue view --json --comments`, which
  drops those from users without write access and logs how many it dropped. A
  failed permission lookup counts as no access. Lookups are cached per author
  for one scheduler cycle.
  - **New setting:** `autonomous.trusted_bots` (default: only the pipeline's
    App) names the only bots trusted by authorship. `github-actions[bot]` is
    opt-in, because any workflow can act as it. A label applied by any login a
    stage on the machine can authenticate as (the `gh` keyring, an env token,
    `github_user`) never approves, so a maintainer approves outsiders' issues
    only from elsewhere; their own issues vouch by authorship.
  - **Removed setting:** `autonomous.trusted_author_associations`. A config
    that still sets it fails to load, with an error naming the replacement.
  - **New report:** `nightgauge autonomous eligibility --all-open` runs the
    gate over a repository's open issues without dispatching anything.
  - **Label provisioning:** `nightgauge label ensure` and repo-init now create
    `pipeline:approved`.
  - **Fix:** the issue-refine skill's issue read, which always failed on a
    `--json` value, now works (#2130).

## [0.7.2] - 2026-10-23

### Fixed

- **An allow-listed npm advisory now also covers the packages that depend on
  it.** `scripts/npm-audit-check.js` treated a package flagged only because it
  depends on a vulnerable one as an unallowed finding, so a transitive advisory
  with no upstream fix could never be allow-listed. `body-parser` is updated to
  2.4.0, and GHSA-xcx6-jx8p-x3h5 (via `@vscode/vsce`) is allow-listed until
  2026-11-22 (#2492).

### Changed

- **The extension is listed as "Nightgauge for VS Code".** The VS Code
  Marketplace no longer accepts the display name "Nightgauge", so the listing
  on both the Marketplace and Open VSX now uses "Nightgauge for VS Code". The
  extension ID stays `nightgauge.nightgauge`.

## [0.7.1] - 2026-10-23

### Added

- **A conversation can start work** (#1894). When you ask, in your own
  message, to start work on an issue ("start a run on api#12"), or confirm a
  run the reply offered, the turn dispatches a pipeline run through the hosted
  service and keeps only its handle. The run executes in its own context on
  the host; later turns see its handle and status, and a failed run's evidence
  link, never its transcript, stage output or diffs. Only the host's operator
  starts a run, on their own credentials. A teammate's request becomes a Needs
  Attention card on the operator's machine, and the run starts only when the
  operator approves it there; approving it from the dashboard or a
  conversation does not start it. With no VS Code extension attached to run
  it, the dispatch is refused with the reason, and nothing starts.

- **A chat panel in the VS Code extension** (#1571). **Nightgauge: Open
  Conversation** lists your team's conversations, the same threads the
  dashboard and the app show, and opens one to read and post. Replies stream
  in as they are written, with the turn's state and a cancel that reaches the
  running turn. Each message shows the teammate who posted it, and each turn
  the workspace it went to. Before you post, the panel shows the provider,
  mode and effort of the machine that would answer you, which may be a
  teammate's, and follows a change on that machine within one heartbeat.
  Workspace offline, not included in your plan, allowance used up, a failed
  turn and a disconnected stream each show as their own state. A Needs
  Attention card a turn referenced can be acted on from the transcript by a
  developer, admin or owner, as themselves; a viewer sees it read only. A new
  conversation can be made private, off by default; the _Private_ badge shows
  only when the hosted service confirms it. Everything in the panel is shown
  as text, never as markup. See
  [docs/CONVERSATION_TURNS.md § The extension's chat panel](docs/CONVERSATION_TURNS.md#the-extensions-chat-panel).

- **A conversation turn can read the workspace and file an issue, and
  nothing more** (#1570). A turn's model gets the conversation's own tools,
  served to it for that turn alone: it reads files under the workspace root,
  and the issues and pull requests of the repositories the poster may read,
  and it can file an issue. It has no tool that edits a file, runs a command,
  creates a branch, commits, pushes or opens a pull request, and no workspace
  setting, auto-accept included, adds one. Reads refuse a path that leaves
  the workspace root, through `..` or a symlink, and secret-bearing files
  (`.env*`, `*.pem`, `*.key`, `.git` internals); the credential fields of
  `.nightgauge` config files are shown redacted. An issue is filed only when
  the poster's own message in that turn asks for it or confirms it, never
  because an earlier message, a file or an issue body says so, and it records
  the poster and the conversation it came from. A teammate's issue is filed
  through the workspace's GitHub App and nothing else: without one it is
  refused, and no personal or CI token is tried. Every filing, and every
  refusal, is noted in the reply. Earlier messages now reach the model
  attributed to their authors, and everything a tool returns is marked as
  data, not instructions. See `docs/CONVERSATION_TURNS.md`.

- **A conversation turn that only read live state no longer stays in every
  later turn's context** (#1893). The daemon classifies each turn when it
  ends, from its terminal state and the tool calls it made, never from the
  model's reply, and reports the class in the turn's terminal report: a turn
  that answered from tools reading live state is `ephemeral`, and the hosted
  service keeps only a window of recent ones in a later turn's context.
  Every other turn is `durable`. A turn that called any mutating tool is
  durable whatever a classifier says; that floor runs after the rules and
  overrides them, and a tool the tool boundary (#1570) does not know counts
  as mutating. The calls it reads are the turn's tool server's own record,
  joined with any the stream shows that the server did not serve. The
  daemon logs each turn's class with the rule that gave it. See
  `docs/CONVERSATION_TURNS.md` § Retention class.

- **A conversation can say what the pipeline is doing and act on Needs
  Attention cards** (#1587). Four tools join the conversation's closed tool
  set, which a test still pins to an exact list: `pipeline_status` and
  `list_running_jobs` report the runs in flight, paused and recently
  finished, and the jobs executing now with the evidence that each is live,
  read from this machine's own run state with no forge, hosted or model
  provider call; `list_attention_cards` lists the cards of the turn's
  workspace; and `act_on_attention_card` resolves, comments on,
  acknowledges or mutes one. Both card tools go only through the hosted
  service's turn-scoped routes on the turn's lease, so the card records the
  account that posted the turn as its actor, never the workspace owner or
  the host's operator, and the hosted service refuses an act the poster's
  role does not permit (a viewer's, say), which the transcript reports. An
  act runs only when the poster's own message in that turn asks for it,
  naming the exact card and, to resolve it, the option in the same clause,
  with any steer or comment text in the poster's own words, or confirms a
  reply to the poster's own previous turn that proposed exactly that one
  act; a report, a question or someone else's words never count as asking.
  Each act at most once and at most five a turn. An issue, too, is filed on
  a bare confirmation only of a proposal answering the poster's own turn. Every conversation tool now refuses arguments with an
  unknown, repeated or differently-cased key. A teammate sees only the
  runs of repositories they may read, never the operator's private runs,
  and no tool names a local path or process id. See
  `docs/CONVERSATION_TURNS.md` § Tools and permissions.

### Changed

- **The VS Code extension is now `nightgauge.nightgauge`.** The Marketplace
  name `nightgauge-vscode` is unavailable, so the extension is published as
  `nightgauge.nightgauge` on both the VS Code Marketplace and Open VSX, and its
  release files are named `nightgauge-<target>-<version>.vsix`. Install the
  new ID; a leftover `nightgauge.nightgauge-vscode-*` directory is ignored by
  binary resolution, `nightgauge doctor` and the hooks.

- **The extension source moved to `packages/nightgauge`.** It was
  `packages/nightgauge-vscode`; run its scripts with
  `npm run -w packages/nightgauge <script>`.

### Fixed

- **A Marketplace name collision fails the VSIX publish.** The publish step
  read "The extension '…' already exists in the Marketplace" as an
  already-published version and reported success; it now fails the step.

- **`ci-local.sh` runs the VS Code host smoke tests** (#2478). The local gate
  ran only vitest against a mocked `vscode`, so a change that broke the
  extension's activation in a real VS Code passed it and failed CI's
  "VSCode host smoke tests" job. The gate now runs
  `npm run -w packages/nightgauge test:host` after the build, alone, under
  `xvfb-run` on a Linux machine with no display.

- A conversation turn addressed to a workspace this daemon does not serve is
  now logged ("targets workspace …, which this daemon does not serve")
  instead of dropped without a trace, so a turn that ends
  `target_unavailable` can be explained from the daemon's log.

- **`nightgauge doctor` no longer leaves a timed-out check running after
  it returns.** A check that overran its deadline was reported as timed out
  and abandoned, but its work went on in the background: on a machine with
  a large process table the orphaned-process scan outlived the doctor run
  and raced whatever ran next, which made `go test -race` under
  `cmd/nightgauge` fail on a busy machine. The runner now cancels every
  check and waits for it before returning; the timeout is still reported as
  NGD000 at its deadline. The machine-config path override tests use is now
  safe to swap while another goroutine reads it.

- **Every VS Code webview nonce is now cryptographically random.** Eight
  views built their Content-Security-Policy nonce from `Math.random`, which
  is predictable; they and the chat panel now share one helper backed by
  `crypto.randomBytes` (128 bits).

- **The OpenCode canary no longer reports a deprecation as drift** (#2465,
  #2468). Since 2026-10-15 OpenCode's published config schema marks most of
  the keys Nightgauge writes as deprecated, though it still accepts them, and
  the daily canary filed that as a 1.19.x drift. OpenCode 1.19.x runs
  unchanged. A deprecation newer than the pinned schema is now reported, not
  failed; the canary still fails when the live schema rejects a generated
  config or a safety key. Its report lists every deprecation, not just some.

- **A conversation acts on a Needs Attention card only through the words
  the poster bound to it** (#1587). A request now binds the card and option
  right after it, so a comma-joined sibling ("approve dr_1 with wait, leave
  dr_2 alone") never lends its request or option to another card, and a
  list ("approve dr_1 with wait, dr_2 with abort") allows each entry's own
  pair, never a cross-pairing. A request with a condition ("if the build
  passes"), a later retraction ("Hmm, no.") or a speaker's label ("Bob:
  approve dr_1") acts on nothing, and a bare "yes" confirms only a reply
  that offers exactly one act, plainly. The run tools now give the host's
  operator the same view as everyone else in the conversation: only the
  repositories the turn lists as readable, and no private run. See
  `docs/CONVERSATION_TURNS.md` § Tools and permissions.

- **A conversation's file tools show only what everyone in it could read**
  (follow-up to #2472). A reply goes to the whole conversation, yet the
  operator's own turn could read anything in their checkout, so a prompt
  injection could post an untracked or ignored file (a local env file,
  `.nightgauge/` runtime state, a nested clone of another repository) to
  every participant. Teammates' turns could read untracked files too.
  `read_file`, `list_directory` and `search_files` now serve every turn,
  the operator's included, only the files git tracks in a repository the
  turn lists as readable, whether the path is named directly or reached
  through a symlink. A tracked file the repository's ignore rules exclude
  (force-added runtime state) is not served either. A missing file, an
  untracked one, one in an unlisted repository and a symlink to something
  not served all get the same refusal, so a refusal never shows that a file
  exists or where another repository's clone is. See
  `docs/CONVERSATION_TURNS.md` § Tools and permissions.

- **A run started with `nightgauge run` now leaves a session log** (#1903).
  Its output used to exist only in the launching terminal. The run now
  appends its stage and phase lines and the scheduler's log lines to
  `YYYY-MM-DD_<issue>_session.log` in the clone's logs directory, in the
  extension's format, so `nightgauge logs scan-failures`, log retention and
  the extension's Output window read it unchanged. Everything written first
  passes the core's credential redactor, after terminal escapes and control
  characters are removed, so a credential split across writes, wrapped in
  colour codes or escaped in JSON is still found. A run's output cannot forge
  the writer's records, reach another issue's log or hide text, a cut line
  and any record that could not be written are reported in the log, and the
  file is opened append-only without following a symlink. A retried dispatch
  appends, and each run's records open with `run <run-id> started`.

- **Hosted analytics, the trace and a failed stage's record now carry the
  stage's real cost** (#1899). The live per-stage line was fixed by #1934, but
  the `stage_completed` telemetry event, the trace's stage-exit cost and the
  terminating-stage record still read the executor's own cost, which is $0
  for every stage priced from tokens, and the event left the token and cost
  fields the platform reads unset. All three now report the booked figure the
  live line and the run record show. The run summary also labels a stage that
  ran more than once, `pr-merge (attempt 1/2)`, instead of printing two
  unlabelled rows.

- **The credential scan retries the gitleaks download** (#1762). One
  transient 5xx from github.com failed the required check before any scan
  ran. The download now retries five times with backoff; if it still fails,
  the step fails and names the download. The pinned SHA-256 check is
  unchanged.

- **`nightgauge issue list --search` stays in the repository it names.**
  GitHub combines repeated scope qualifiers with OR, so a `repo:`, `org:`,
  `user:`, `owner:`, `is:`, `type:`, `state:` or `archived:` term in the
  search text widened the search to other repositories and to closed issues
  instead of narrowing it. Those terms are now removed from the search text,
  results from any other repository or that are not open are dropped, and a
  repository name that is not one is refused. Narrowing qualifiers such as
  `label:`, `in:` and `author:` still work.

- **A card resolved from the app or the dashboard now reaches the daemon
  that raised it** (#1421). Every `nightgauge serve` on one machine used to
  register as the same agent, so with daemons running for two workspaces a
  resolve could be handed to the daemon of the other workspace, which could
  not find the card and dropped it while the card stayed open. Each daemon
  now registers as its own workspace's agent: the registration carries a
  `workspace_key`, an HMAC-SHA256 of the workspace root keyed by the machine
  id, never the path, and the same on every registration of that workspace,
  re-registrations included. The hosted service gives each key its own agent
  and command stream. A daemon with no workspace root, or a service that
  predates the key, registers as before. See `docs/GO_BINARY.md` and ADR-019.

- **The OpenCode integration suite no longer stalls a call past its cap under
  load** (#2454). OpenCode leaves its npm-install lock behind when it exits
  before a background install finishes, and frees it only a minute later, so
  the next call whose config names a plugin waited silently past the
  harness's 60-second cap. The harness now frees a lock whose owner it has
  already reaped, and a call that reaches the cap prints its process group,
  open files, OpenCode's locks, the registry requests and OpenCode's log tail.

- **An issue that keeps hitting a harness tool-call denial now stops at the
  retry cap** (#1756). After three consecutive `permission_denied` retries the
  scheduler recorded the issue as paused, but the next rescan re-admitted it
  with its count reset, so it was retried forever. It is now held for an
  operator, `autonomous resume` or `nightgauge autonomous clear-failures`,
  and keeps its count.

- **The Claude adapters no longer pass `--max-tokens`** (#1716). Claude Code
  has no such option and exits on it, so any dispatch that set a token budget
  would have failed at spawn. The budget is not mapped for `claude-headless`
  and `claude-sdk`; `--max-turns` and `--max-budget-usd` still bound the run.

- **Host overlays no longer hide a provider overlay of the same name**
  (#1773). With the `copilot` adapter, `_overlays/hosts/copilot.md` replaced
  `_overlays/copilot.md` instead of preceding it; both now apply.
  `nightgauge skill render --adapter` resolves an alias first, so `xai` and
  `claude-headless` render the overlays a `grok` or `claude` dispatch gets.

- **A workflow pinned to an action commit that does not exist now fails
  lint** (#1782). Every `uses:` pin in `.github/` must resolve on GitHub and
  be a commit SHA. The check caches each resolved pin, and reports one it
  cannot reach GitHub to check as an infrastructure error, not a pass.

### Security

- **The Go toolchain is 1.26.10** (#2484). It carries the fix for GO-2026-6809
  (CVE-2026-111943), compromised intermediate certificates no longer
  distrusted in `crypto/x509`, which govulncheck found reachable from the
  stub provider's TLS server.
- **`vite` is 8.3.5** (#2484). 8.0.16 carried a high-severity
  `launch-editor` command-injection advisory (GHSA-587h-7wmj-h5pm) that the
  `npm audit` gate blocks on, plus two lower-severity `launch-editor` and
  two Vite server advisories. All five are fixed in 8.3.5; Dependabot alerts
  #21–#23 tracked the first three.

## [0.7.0] - 2026-10-12

### Added

- **An issue added to the queue from the app now runs** (#2440). Added from
  the app or the dashboard, it reaches an agent covering its repository as a
  `queue_add` command, and `nightgauge serve` adds it to its own queue, where
  it runs like any other item, then answers the command: `applied` once it is
  queued, `already_resolved` when the issue is already queued or running
  there, and `rejected` with the reason when the daemon does not serve the
  repository or cannot queue the issue (it is closed, unreadable, or carries
  a human-only label). An epic is queued as its open sub-issues, the item
  keeps the priority it was added with, and the queue snapshot then lists it
  as this machine's. A command delivered twice is queued once. When the
  service places the command on a VS Code window's agent instead, the window
  hands it to its daemon. See `docs/GO_BINARY.md`.

- **The daemon answers conversation turns** (#1569). `nightgauge serve` takes
  a turn the hosted service addresses to its agent, on its own command
  stream, and answers it on the workspace's own adapter, performance mode and
  effort; a turn names none of them. It claims the turn before anything runs,
  reads the conversation so far on the turn's lease, runs the adapter in a
  new process group with session persistence off and no tools, and streams
  the reply back as it is written, with every credential-shaped string,
  private-key blocks included, replaced by `[REDACTED]` first; neither
  padding nor an invisible character can split one past the redaction. The
  turn is
  bounded by its timeout and token ceiling, and a cancel kills its whole
  process group and is reported only once the group is verified dead. The
  last report states the adapter, mode, effort and tokens the turn used.
  `claude-headless` is the one adapter that hosts turns, as spike #1568
  found; on any other a turn is refused. The `conversation` capability is
  advertised on every heartbeat, so it follows an adapter switch within
  30 seconds. See `docs/CONVERSATION_TURNS.md`.

- **A run can be started private** (#2400). Signed in, every extension
  command that starts a run asks _Team_ (selected) or _Private_, and
  `nightgauge run <issue> --private` does the same from the CLI. A private run
  is readable on the hosted service by its creator alone; owners and admins
  still see that it exists and what it cost. The daemon sends
  `visibility: private` on the run's first stage event and on every later
  upload: each stage event, the completion record and its queue-snapshot
  entry. A remote trigger asking for private starts a private run, a paused
  private run resumes private, and runs the autonomous scheduler starts stay
  team. The extension shows a _Private_ badge on the run's slot only once the
  service confirms it, and says so when it does not. Work on GitHub follows
  the repository's permissions either way. See `docs/TELEMETRY_PRIVACY.md`
  § Private runs.

- **`nightgauge workspace contract rollout|status` rolls one contract out to
  every workspace repository** (#1480). A contract manifest names files to
  copy byte for byte, labels to provision, a CI job to insert and a pull
  request body. For each repository the rollout works in a fresh worktree,
  runs that repository's own local gate, and opens a pull request only when
  the gate passed. One table reports every repository's status, local gate,
  pull request and CI checks. `configs/contracts/changelog.yaml` is the
  changelog contract as a manifest. See `docs/MULTI_REPO_WORKSPACE.md`
  § Contract Rollout.

### Changed

- **The platform smoke workflow runs without a session token** (#2425).
  `platform-smoke.yml` always runs an anonymous tier: `GET /v1/health` must
  answer `status: "ok"`, and user-scoped routes must refuse a caller with no
  credential. An anonymous `2xx` there fails the run as an open route. The
  signed-in tier runs only when `PLATFORM_SMOKE_SESSION_TOKEN` is set. When it
  is unset, the run skips that tier with a notice and a summary line instead of
  failing at the token check. Production is smoke-tested with a license key
  after each platform deploy, in the platform repository.

### Fixed

- **A conversation turn that fails after the daemon claimed it ends
  `host_error`, not `refused`** (#2449). A crashed adapter, a failed context
  read, a broken stream or a daemon shutting down mid-turn read as the host
  declining the turn, to the poster and in the record. `refused` is now only
  a turn the daemon declines, by acknowledging its command `rejected` before
  the claim.

- **License keys issued as `ib_test_` are recognised and redacted** (#2451).
  The shared credential registry listed the pre-rebrand `ib_live_` and `ib_ci_`
  shapes but not `ib_test_`, which the hosted service also issued, so such a
  key was neither redacted from findings, evidence and conversation replies
  nor refused where a variable name belongs. The list now matches the
  service's: `ng_live_`, `ng_test_`, `ng_ci_`, `ib_live_`, `ib_test_`,
  `ib_ci_`.

- **A dependency check that could not run no longer reads as "no open
  dependencies"** (#1700). Auto-selection used to fall back to
  `{"has_open_dependencies":false}` when `nightgauge hook check-deps` failed,
  so a rate limit could pick up an issue whose blockers were open. It now skips
  that candidate and names it; the dependency-checking include stops instead of
  proceeding; and the extension's deterministic issue-pickup falls through to
  the skill rather than writing a context with no blockers. Auto-selection
  also emits the selected issue as one JSON line, where `head -1` used to keep
  only its opening brace.

- **`deps-gate check` and `baseline-gate check` exit 2 when they cannot
  evaluate** (#1700, #2442), with one `could not run:` line. Every error used
  to exit 1, the deferral code, so issue-pickup posted a "paused, will resume"
  comment for an item nothing had paused. On exit 2 issue-pickup now stops at
  the dependency gate, with no comment and no deferral record, and continues
  past the baseline gate as it was designed to.

- **`install-agent-skills.sh` replaces only skill directories Nightgauge
  installed** (#1694). Codex and Grok copies now carry the extension's
  `.nightgauge-installed` marker and follow its rules: an operator's own
  `update-docs`, another pack's `_shared`, or a symlink of the same name is left
  alone with a warning; a source symlink out of `skills/` is never copied
  (OpenCode copies included); and a destination that resolves into the
  checkout is refused. A directory an earlier version installed has no marker,
  so remove it once to let the installer manage it.

- **The link check reports throttled links** (#1768). It logs every external
  link with the HTTP status it answered and counts 429s as `throttled`, which
  stay non-fatal. A re-probe whose body write failed locally (curl exit 23) is
  classed by the status the server sent, not by the write error.

- **The credential scan catches Azure DevOps PATs and literal `VSCE_PAT` /
  `OVSX_PAT` values** (#1770), which the default gitleaks rules missed.
  `scripts/test-credential-scan-rules.sh` proves both rules fire and stay
  quiet on `${{ secrets.VSCE_PAT }}`-style references.

- **The publication-boundary hermeticity harness stops when its outer layer is
  killed** (#1705), instead of running on for minutes holding the gate's
  output open. A sandbox claim no longer follows a symlink planted at its name
  out of the sandbox root.

- **Raw GraphQL reads pay the rate-limit floor, and an exhausted budget reads
  as a rate limit** (#1695). The raw GraphQL path behind batch issue reads,
  relationship follow-up pages, default-branch file reads, owner project lists
  and `nightgauge forge graphql` now waits on the machine-wide floor gate
  before sending, retries a 200 answer whose GraphQL errors are
  `RATE_LIMITED`, and honours `Retry-After`. When the retries run out, the
  error wraps `forge.ErrRateLimited`; a 403 with no rate-limit signal is no
  longer retried and is not reported as one. The GitHub forge adapter's client
  now carries the machine-wide rate-limit tracker, so every `nightgauge forge`
  subcommand pays the floor and records what it sees. Below the floor it
  waits for the reset (at most 75 minutes), as other CLI commands do. See
  `docs/FORGE_ABSTRACTION.md` § GraphQLService.

- **Sub-issue and blocker lists read outside the Go binary no longer stop at a
  fixed first page** (#1701). The extension's sync of closed sub-issues to
  Done, the SDK's `EpicEstimator`, the `assess-epic`, `issue-audit` and
  `backlog-preflight` skills, and the shared epic-handling steps read every
  sub-issue and blocker, or fail, instead of silently stopping after the
  first 10 or 50. `backlog-preflight` no longer has a shell fallback and
  requires the `nightgauge` binary. `nightgauge backlog preflight` exits 2
  when it cannot run, as documented, not 1 ("findings found").

- **An autonomous issue whose run fails after its PR opened is no longer sent
  back to Ready** (#1707). A stall, an operator stop or an API outage during
  pr-merge, or a session that crashed there, returned the issue to Ready, the
  only dispatchable status, where it was dispatched again on top of its own
  PR. The failed-run revert and startup orphan recovery now read the
  repository's open PRs (every page): an issue its own open PR backs moves to
  In review, and when the list cannot be read the status is left unchanged
  and the log says why. A pull request from a fork never counts as an issue's
  own, whatever its branch is called, here or in the in-review reconcile, the
  blocked-PR sweep and the dependency evidence gate: anyone who can open a
  pull request could otherwise keep an issue out of Ready, block it, or have
  pr-merge run on their branch.

- **`forge project field-get`, `issue route` and the epic dashboard's
  per-repository progress read no relationship list they do not use**
  (#1707). An issue whose sub-issue or blocker list GitHub could not return
  whole failed the first two and emptied the third. `issue.viewMany` now
  returns issue summaries without relationship lists.

- **Adapter aliases resolve to their adapter's provider** (#1707).
  `gemini-headless`, `xai`, `github` and `gh` read as provider `other`, with
  no model bands and an unstamped cost; Go and the SDK now resolve them. The
  OpenCode provider-key and model-id rules have one definition in each
  language, and the SDK's opencode dispatch errors quote the model as the Go
  binary does, so a quote, newline or escape in a configured model cannot
  break the message.

- **Epic enqueue, wave planning, `epic assess` and `epic validate` no longer
  act on part of an epic when a sub-issue cannot be read** (#1702). A
  sub-issue read that failed outright, not part-way through a blocker list,
  used to enqueue the sub-issue without its blockers, drop it from the wave
  plan or assessment, or let `epic validate` call the epic valid over
  sub-issues it never read. Epic enqueue, wave planning (GitHub and GitLab) and
  `epic assess` now fail. `epic validate` lists each sub-issue it could not
  check, reports `checkedSubIssues` and `failedSubIssues` in text and JSON,
  and exits non-zero when any failed; the `issue-audit` skill reports each as
  `UNCHECKED_SUB_ISSUE`. `epic assess` and wave planning read a cross-repo
  sub-issue in its own repository, with that repository's client. The GitLab
  adapter reports an unreadable issue-link list as
  `forge.ErrConnectionTruncated` instead of returning the issue with no
  sub-issues or blockers; the sentinel moved from `internal/github` to
  `internal/forge`.

- **Nightgauge license keys are recognised by their issued `ng_live_`,
  `ng_ci_` and `ng_test_` prefixes** (#2444). The core matched only the
  pre-rebrand `ib_live_` and `ib_ci_` prefixes, so `nightgauge doctor`'s
  tracked-file scan, the redaction of its findings, the config check for a
  credential where a variable name belongs, and conversation redaction all
  missed a current key. The `ib_` prefixes are still recognised: the list
  only widens.

- **`@modelcontextprotocol/sdk` is 1.32.1**, out of the range of
  GHSA-6qxp-vccf-f47h (an MCP server could steer the OAuth client's
  credentials to an authorization server it chose). It is a transitive
  dependency of `@google/genai` and the Claude Agent SDK; only the lockfile
  changes.

- **`workspace contract rollout` writes the changelog entry and runs each
  repository's declared gate** (#2433, #2434). A contract that changes files
  or CI now declares a `changelog` entry (section and text), and the rollout
  adds it under `## [Unreleased]` in each target's `CHANGELOG.md` in the same
  commit, so the pull request meets the target's changelog contract. A
  repository whose gate is not `scripts/ci-local.sh` declares it as
  `local_gate.steps` in its own `.nightgauge/config.yaml`: allowlisted
  commands, run in order without a shell, read from the base branch. A
  contract still cannot name a gate, and no contract file may replace the
  declaration or a script it runs. See `docs/CONFIGURATION.md` § local_gate.

- **A cancelled check superseded by a successful run of the same check no
  longer reads RED after a merge** (#2430). When a label added at PR open
  started a second run of one workflow and its concurrency group cancelled
  the first, `scripts/post-merge-check.sh` and `nightgauge ci
checks-complete` counted the cancelled run as a failure. On a merged PR's
  commits, a `cancelled` check run is now dropped when the same check
  concluded `success`. It has to be the same check: same name, posted by
  GitHub Actions, created by the same workflow, and on the same head SHA. A
  same-name success from another app, another workflow or a commit status
  does not count. A cancelled check alone is still RED, and so is a failed
  run that was re-run green, since the failure was real. A commit with no
  merged PR, which is how a PR head is polled before merging, is judged as
  before.

- **OpenCode subagent findings recorded; `task` stays denied** (#1805). Run
  against the pinned opencode 1.18.30 with a scripted provider, the plugin's
  `tool.execute.before` fires for a subagent's own tool calls. The denial
  stays because a subagent's steps and tokens never reach the stage's turn,
  token and cost budgets while it runs. ADR-022 records both, and two
  integration tests pin the hook result and the denial against the real
  binary. The stub provider gained a `task-then-subagent-bash` script.

- **Run from `$HOME`, the CLI no longer loads the machine config as a project
  config** (#2423). The project tier is `<cwd>/.nightgauge/config.yaml`, and in
  the home directory that is `~/.nightgauge/config.yaml`, the machine tier, so
  every machine-owned key was warned about as shadowing itself and
  `nightgauge pr merge N --repo owner/name --owner owner` failed with `owner is
required but missing`. The home directory, and any directory whose
  `.nightgauge` is the machine tier's (`NIGHTGAUGE_CONFIG_HOME`), now loads like
  a directory with no project config, and `pr merge` resolves its GitHub token
  for the owner it was told to act on.

### Security

- **The Go toolchain is 1.26.9 and `golang.org/x/net` is v0.60.0** (#2441).
  Both carry the fix for GO-2026-6617, an HTTP/2 server crash from an HPACK
  encoder race in `net/http`, which govulncheck found reachable from the
  GitHub client.

- **`handlebars` is 4.7.10** (#2443). 4.7.9 carried three critical
  JavaScript-injection advisories (GHSA-xw65-4hp5-5hc7, GHSA-8r5x-fm3f-whwj,
  GHSA-p8wg-vrv2-v86f).

## [0.6.0] - 2026-10-04

### Added

- **The extension's listing explains its optional cloud features.** A new
  "Cloud features (optional)" section in the extension README says they are off
  by default, that `"nightgauge.cloud.enabled": true` shows sign-in and the
  account and team commands, that `platform.enabled` in
  `.nightgauge/config.yaml` decides whether the extension talks to the hosted
  service, and that the local pipeline needs neither. No setting changed.
- **Each editor window and the daemon send the platform agent an instance id**
  (#2395). The windows of a machine share one agent and each advertises its
  own execution profile onto it, so the platform could not tell one window
  whose profile changed from two windows that disagree. The registration,
  every heartbeat and the extension's deregistration now carry `instance_id`:
  a random UUID made once per window activation (once per daemon process),
  kept in memory only and never derived from the machine, user or workspace.
  A beat with nothing else to report now carries a body with only this field.
  A platform that predates the field ignores it.
- **The daemon and the headless schedulers follow the platform's workspace
  throttle** (#2352, #1882). Only the extension applied it (#2337), so work
  the Go side started itself ran at its configured concurrency while the
  platform held the workspace throttled. The daemon now reads its own
  workspace's throttle from the platform's agent throttle endpoint
  (`GET /v1/agents/{agentId}/throttles`) with only its license key, so it
  follows the throttle with or without the extension attached. It finds its
  workspace by slug and team (the team from the session's default team when
  the extension has handed it a session; by slug alone otherwise, applying
  none when several teams share the slug) and applies that workspace's own
  throttle, never the strictest of several, nor the `throttle` command's
  payload or the registration's agent-wide value. It reads after every agent
  registration, on every `throttle` command (still relayed to the
  extension), each time its command stream opens and when the session
  changes; a failed read is logged, changes nothing, and is retried on the
  next heartbeat, no sooner than the platform's `Retry-After`, so nothing
  new polls the platform. Each read is bounded, so one that never answers
  holds back no later read. The autonomous scheduler holds the runs it
  dispatches without the extension, and `nightgauge pipeline run --auto` its
  loop, to the lower of the configured concurrency and the cap
  (`maxConcurrent: 0` starts nothing), until the throttle is cleared or
  reaches `resumeAt`; a running pipeline is never stopped, and work handed
  to the extension is not capped twice. `pipeline run --auto` checks the
  throttle again after reading the board, and an epic's waves start no more
  sub-issues at once than the cap leaves room for. A headless
  `nightgauge autonomous run` or `pipeline run --auto` follows the throttle
  through the workspace's daemon (`platform.workspaceThrottle` on the
  socket), asking it once before its first dispatch and every 30 seconds
  after; when the daemon stops answering, or has not read the throttle yet
  (its agent is not registered yet, or its reads fail), the last throttle it
  reported is kept, and the log says so and until when. The daemon no
  longer reads the session-only workspace list, and the two-minute wait for
  a session after it starts is gone. `scripts/platform-smoke.sh` probes the
  new read.
- **The daemon says which workspace writes its registration was refused**
  (#2372). The platform's `POST /v1/agents/register` reply lists
  `refused_workspace_writes`: the workspace writes skipped because the
  operator's role on the workspace's team is developer or viewer (creating
  the named workspace, updating its agent or display name, linking the
  declared repositories). The agent still registers, and the daemon dropped
  the list, so a developer's repositories stayed unlinked from the team's
  workspace and every remote trigger for them was refused with no hint why.
  Each registration now logs one line per refusal, naming the workspace and
  the permission it needs; `platform.status` reports the latest
  registration's refusals; and the extension shows each new set of refusals
  as a warning. The window's own registration reply is read the same way:
  its refusals are logged and shown through the same warning, and the
  workspace sync status reads failed, not synced, while writes are refused.
  Only bounded, printable fields of the reply are logged or shown (no line
  break, line separator or bidirectional override, square brackets as
  parentheses so no markdown link reaches the warning, and never the
  platform's own message).
- **The platform's workspace throttle caps local dispatch** (#2337). A
  `throttle` command (`set` with `maxConcurrent` and an optional `resumeAt`,
  or `cleared`) was refused as unsupported, so a workspace throttle never
  capped work started on the machine. Each window signed in to the platform
  now applies the throttle of the workspace its manifest names, where it
  decides concurrency: no new slot opens above the lower of
  `pipeline.max_concurrent` and the cap, also when the cap lands while a
  batch is starting, a running slot is never stopped, and queued issues start
  as soon as the throttle is raised, cleared or reaches `resumeAt`. The
  command names no workspace, so a window reads its own workspace's throttle
  from the platform's workspace list on every `throttle` command, stream
  reconnect, session event and manifest reload, and acknowledges the command
  `applied`. A throttle on one workspace never caps a window serving another,
  and a change made while a window was offline is picked up when it
  reconnects. The applied throttle survives a reload and is dropped on
  sign-out. The Queued Issues header shows it, and Resume Queue says when it
  holds every slot. The daemon does not apply it yet (#2352).
- **Spike #1568 decided which execution adapters can host a conversation, and
  how** (#1568). `docs/spikes/1568-conversational-agent-sessions-across-adapters.md`
  assesses every registered adapter against its installed CLI. `claude-headless`
  clears the viability bar: a new process with `--no-session-persistence`, given
  the earlier exchange replayed in its message, answers from it, text streams as
  it is written, the turn leaves its text in no file, and `--restricted` refuses
  every permission bypass before a model is called. `claude-sdk` waits for one
  run on its API-key credential; `codex`, `opencode`, `grok`, `gemini`,
  `gemini-sdk` and `copilot` are deferred on named observations, and the retired
  `ollama` and `lm-studio` are skipped. For each adapter the record states how to
  run a turn statelessly with persistence off, whether its own stored session
  could stand in for the conversation's context, and what it keeps on disk. It
  maps every performance-mode field onto each adapter's controls, with one rule
  for an effort a model cannot take. No workspace advertises `conversation` yet;
  the capability waits for #1569's turn runner.

- **`nightgauge handoff` and `nightgauge next`: handoff roll-up and ranked
  work order in the binary** (#1481). `nightgauge handoff <file-or-dir>...`
  parses each `<!-- nightgauge:handoff -->` header and reports a tip behind
  `origin/main` in the repo's local checkout, an `updated` date older than
  `--max-age-days`, and `needs`/`provides` rows with no issue. It exits 0
  clean, 1 on findings and 2 when it could not run. `nightgauge next
--programs <file>` reads an ordered programs file, each program selecting
  issues by a label, and lists per program the board-Ready issues that the
  cross-repo dependency graph shows unblocked, then the Ready ones that are
  blocked and why, then Ready work no program selects. Neither verb calls an
  LLM. Both take `--json`; the shapes are in
  [GO_BINARY.md § Handoff and Work-Order Operations](docs/GO_BINARY.md#handoff-and-work-order-operations).

- **Agent registration and heartbeat advertise the workspace's execution
  profile** (#1567). Both the extension's and the daemon's registration body,
  and every heartbeat, now carry `execution_profile`: the resolved adapter and
  its display name, the performance mode, and the default effort, each with
  the layer that produced it (`flag`, `env`, `config`, `file`, `mode` or
  `default`). The Go resolvers the pipeline dispatches with produce the
  values, and the extension asks for them over a new `agent.executionProfile`
  IPC method on every beat. Editing `ui.core.adapter`,
  `performance-mode.yaml` or `model_routing.default_effort` therefore reaches
  the platform within one heartbeat, with no restart. Each field is a short
  token that is validated before it is sent, so no path or credential can
  ride along. The `conversation` capability is wired, but no workspace
  advertises it yet. An adapter qualifies only once spike #1568 records that
  it passes the viability bar. The platform drops the field until it stores
  it.

- **`nightgauge doctor resolve machine-id --keep state|legacy` settles a
  machine-id conflict** (#2308). When `~/.nightgauge/machine-id` and the one in
  the machine-state directory differ, the NGD045 finding now shows both ids,
  when each file was last modified, the id the running binary uses, and the
  command for each choice. The command installs the chosen id byte for byte
  with mode 0600. It saves the other id beside it as
  `machine-id.replaced-<UTC time>`, never deleting it, and clears the legacy
  file so `nightgauge doctor --fix` moves the rest of the machine state. There
  is no default and no id is generated: a new id is a new device to the
  platform. See [DOCTOR.md § NGD045](docs/DOCTOR.md#ngd045).
- **A `nightgauge.platform.url` setting, a non-default indicator, and the
  platform URL in `nightgauge doctor`** (#1474). The platform endpoint no
  longer needs an exported variable or a hand-edited `platform.api_url`. The
  machine-scoped setting sits below `NIGHTGAUGE_PLATFORM_URL` and above the
  config files, in the extension and in the daemon it starts. The platform
  environment status bar item now derives the environment from the URL calls
  actually go to, so a bare non-production `platform.api_url` no longer shows
  as production. Its tooltip names the URL, marks it non-default, and names
  what set it. A new `platform_url` doctor check prints the URL the daemon
  would use and its source, and warns (NGD047) when that URL is not absolute
  or is plain HTTP to a host other than localhost. See
  [CONFIGURATION.md § Pointing at another platform deployment](docs/CONFIGURATION.md#pointing-at-another-platform-deployment).
- **A pre-push hook checks the publication boundary before a push to this
  repository leaves the machine** (#2365). Until now CI checked the boundary
  only on pull requests, after GitHub had already stored and published the
  push, and never checked a branch or tag that did not become a pull request.
  `npm install` now installs a pre-push hook for every worktree of the clone,
  the pipeline's included, and the hook runs whatever is checked out. It
  refuses a push to this repository's URL that carries a history unrelated to
  `main`, an allowlist change made together with anything else, or a commit the
  boundary checker rejects, even one that a later commit in the same push
  cleans up. A push is judged by the remote `main`'s checker,
  allowlist-isolation script and `.gitattributes`, and nothing from the pushed
  commits runs, so a branch that changes the checker is held to `main`'s until
  that change merges. `npm install` installs `main`'s copy of the guard, not
  the checkout's own. It asks the remote what it already has rather than
  trusting remote-tracking refs. A pushed branch usually costs one checker run,
  however many commits it has, and a refusal says how to rewrite the commits
  without a force-push. A deletion or a release tag on `main` passes at once,
  and pushes to other remotes are untouched. It is a client-side hook, so
  `--no-verify` skips it. The VS Code orchestrator now gives every `git push`
  ten minutes rather than 30 or 60 seconds, and the SDK gives its push of a
  steering repair the two minutes it was meant to have rather than 30 seconds,
  so the hook's scan is not cut short. See
  [PUBLIC_CORE_BOUNDARY.md § Checked before it is pushed](docs/PUBLIC_CORE_BOUNDARY.md#checked-before-it-is-pushed).

### Fixed

- **A window's two platform agent rows carry one instance id** (#2418). The
  extension and the `serve` daemon it spawns register on two agent rows and
  advertise the window's execution profile on unsynchronised 30-second beats,
  so after a profile switch the service read the window as a `conflict` until
  both had beaten. The extension now hands the daemon its activation's
  instance id in `NIGHTGAUGE_AGENT_INSTANCE_ID`, and the daemon sends that id
  instead of its own when it is valid, so the service can count the window
  once. A daemon started on its own still makes its own id.
- **A window holds the paused platform runs of every repository it has open**
  (#2339). After a reload only the primary repository's paused snapshots were
  scanned, so a platform run of a linked repository went unheld: a `resume`
  or `cancel` from the platform was refused `no-active-run`, and no Resume
  prompt was offered for it. Every repository's clone is scanned now, its
  runs are held for the platform's verbs like the primary one's, and a Resume
  of such a run queues the issue for its own repository.
- **The per-stage `pipeline.stall_kill_multipliers` map is read only where it
  belongs** (#2419). The map was matched at any depth below `pipeline:`, and
  in a four-space config it never ended, so a `pipeline.stall_kill_multiplier`
  after it was ignored.

- **The Go scheduler names a run by repository and issue number** (#2414,
  #2415, #2416). With `example-org/app#21` and `example-org/platform#21`
  running at once, three Go lookups still used the number alone. The `runId`
  on the scheduler's `phase.*` events was empty while both ran, and once one
  ended a late event for it carried the other run's id; it now resolves by
  the event's `repo`. The stage cancel functions were keyed by number, so the
  second run overwrote the first's and the network-outage cancel left one LLM
  session running; they are now keyed by run id, and the stage exit record's
  fallback sibling list names `owner/repo#N`. The baseline-CI and dependency
  gates' queue pause and resume found the first queued `#21` of either
  repository; they now match the repository too (`ResumeByIssueNumber` is now
  `ResumePaused(repo, n)`). A caller or record without a repository still
  matches by number, and the run-id lookup answers then only when the number
  names exactly one run.
- **The Output window, the dashboard's slot cards, View Context and the trace
  uploader name a running slot by repository and issue number** (#2411,
  #2412). With `example-org/platform#21` and `example-org/app#21` running at
  once (#2403), they still found a slot by number alone: the Output window
  routed one run's state and token updates onto the other's card and skipped
  rehydrating one repository's log while the other's issue ran; the
  dashboard's `PipelineSlotsTracker` merged both runs into one snapshot; View
  Context opened the first slot's worktree; the slot stage pointer tagged one
  run's output with the other's stage; and the trace uploader counted the two
  runs as one. Each now matches repository and number (`slotKey`). A caller
  or a slot without a repository matches by number only when the number names
  exactly one slot, as `abortSlot` does, so the single-repository case is
  unchanged. The IPC `pipeline.error` event now carries `repo`.
- **The chat notifiers keep two repositories' same-numbered runs apart**
  (#2408). Slack, Discord and Mattermost, and the dispatcher in front of them,
  kept a run's subscription, card or thread and debounce timer by issue number
  alone. With `example-org/platform#21` and `example-org/app#21` running at
  once (#2403), subscribing the second tore down the first's subscription and
  both runs updated one card. Per-run state is now keyed by
  `slotKey(repo, number)`; `unsubscribeFromSlot` takes the repository, and the
  extension's slot callbacks pass it. A run with no known repository keeps its
  by-number key, so the single-repository case is unchanged.
- **The extension holds a concurrent slot by repository and issue number**
  (#2403). Its slots and reservations were keyed by number alone, so with
  `example-org/platform#21` running, the scheduler's dispatch of
  `example-org/app#21` (a different issue, which Go already told apart) was
  skipped as a duplicate dispatch and released from the queue, and nothing
  re-queued it. Slots, reservations and the in-flight guard are now keyed by
  `slotKey(repo, number)`, so the second issue gets its own slot; the same
  repository's issue is still skipped. `isRunning`, `isIssueInSlots` and
  `abortSlot` take the repository; without it `abortSlot` stops a slot only
  when the number names exactly one. Every slot callback names the
  repository, and the pipeline tree, the slot output channels, the per-slot
  phase trackers and state subscriptions and the Output window's phase
  routing key by both. Stop Slot, its quick action and the slot tree item
  name the slot `owner/repo#N`.
- **A headless run refuses a skill whose only tool is `AskUserQuestion`**
  (#2390). Headless runs drop `AskUserQuestion`, and a skill left with no tool
  then reached the adapter as one that declares none, which Codex runs with
  full access: the skill that asked for the least ran with the sandbox
  bypassed. Every headless dispatcher (the Go scheduler and refinement,
  `nightgauge opencode`, the extension and the SDK) now fails such a skill
  with an error naming its file. `nightgauge skill render --headless` reports
  the tools a non-interactive run is granted and applies the same refusal. A
  skill with no `allowed-tools` field keeps each runner's default.
- **A non-Claude stage the extension runs gets its overlays and its injected
  skill** (#2381). Every adapter but Claude runs as `nightgauge-sdk stage`,
  which built the prompt from the base `SKILL.md`, so no ADR-016 overlay
  (`hosts/opencode.md`, `hosts/grok.md`, the Grok model overlays), no
  whole-file override and no platform-injected skill reached it, and it was
  granted the base skill's tools. The extension now hands the stage the body
  and tools it rendered for that stage, adapter and model (or the injected
  skill) in a file named by `NIGHTGAUGE_STAGE_SKILL_RENDER`, and the SDK
  prompts with that body and grants those tools.
- **`ci-local.sh` no longer calls a real failure INFRASTRUCTURE because a PASS
  line mentions `HARNESS ERROR`** (#2374). A step counted as "could not run"
  when its log mentioned the phrase anywhere. Only a declaration counts now: a
  line that starts, after its indent and an optional `✗`, with `HARNESS ERROR`
  or `INFRASTRUCTURE failure|error`.
- **Every IPC harness subtest fails itself, not its parent** (#2380). The
  subtests that share their test's harness now call `h.bind(t)`, so a harness
  read failure reports the harness's own message on the subtest instead of
  "subtest may have called FailNow on a parent test". A test parses the
  package's test files and fails on a harness subtest that does not bind.

- **The extension's epic controls and queue drains name an issue by repository
  and number** (#2382). An issue number names an issue only within one
  repository, so with `example-org/platform#20` and `example-org/app#20` both
  running, **Stop Epic** stopped the running sub-issues of both and drained
  both epics' queued items; a drain removed every queued item with a number,
  in any repository; the drag-to-queue filter matched an epic's sub-issues to
  board items by number; and `epic_total` counted both epics. A slot now
  records its epic's repository. **Stop Epic**, its quick pick, the pipeline
  quick actions and the slot tree item name the epic as `owner/repo#N` and
  stop and drain only that repository's epic. `queue.remove` takes an
  optional `repo` that scopes the removal to that repository's item, and the
  epic drain, the blocked-successor drain, the repo-scoped halt drain and the
  queue item commands use it. The drag filter and `queue.enqueueEpic`'s
  `eligibleSubIssues` name each sub-issue as `{repo, number}`, and
  `EnqueueEpic` admits only the ones named; the open-PR check runs in the
  sub-issue's own repository. The blocked-successor drain matches the failed
  issue's repository against each blocker's. The CLI's `queue remove N` still
  removes by number.
- **An issue the queue started automatically can be queued again once its run
  ends** (#2397). The main orchestrator's auto-start dequeues the next item,
  which marks it `processing` in the daemon's queue, and nothing released it:
  until the window reloaded the issue could not be queued again, **Remove from
  Queue** refused it and a remote trigger for it read `busy`. The orchestrator
  now remembers the item and releases it exactly once. A run that began sends
  `queue.complete` when it reaches a terminal state, whatever the outcome,
  before the next item is dequeued. An item whose run never began goes back
  to the queue, as the concurrent path returns a dispatch it could not start:
  when the start fails or is refused (say, a pipeline started by hand during
  the auto-start delay), and when a stop lands during that delay, which now
  also keeps the issue from starting.
- **Nothing about a run is sent unless the user turned the cloud on**
  (#1796). A signed-in session builds the daemon a platform client on its own,
  and the daemon then sent every interactive run's live stage events and
  completed-run record whatever `platform.enabled`,
  `platform.telemetry.enabled` or the editor's telemetry settings said; the
  extension's telemetry uploader needed only a session too. The daemon now
  sends run data (live stage events, the run record, the queue snapshot,
  analytics events, the history sync) only when the user opted in to the cloud
  (`platform.enabled: true`, or a license or API key in its environment),
  `platform.telemetry.enabled` is not false, and the editor that started it has
  not withdrawn its consent; a completed-run record also needs the editor's
  `pipeline-run` stream on, whoever sends it (the interactive push, the
  scheduler, the history sync). The extension hands the daemon VS Code's
  telemetry level, `nightgauge.telemetry.enabled` and
  `nightgauge.telemetry.streams` at spawn (`NIGHTGAUGE_EDITOR_TELEMETRY`,
  `NIGHTGAUGE_EDITOR_TELEMETRY_STREAMS`) and on every change (the new
  `platform.setTelemetryConsent`). When the answer turns to no, buffered items
  are dropped at the next flush, not sent. The extension's uploader runs only
  with `platform.enabled`, and stops when `platform.telemetry.enabled` is
  false. `nightgauge.telemetry.enabled` and `nightgauge.telemetry.streams` are
  machine-scoped, so a repository's `.vscode/settings.json` can no longer turn
  them back on.
- **With cloud features off, nothing reaches the hosted service in the
  background.** A signed-in session, an account action or a
  `nightgauge.platform.url` gave the daemon a platform client that checked the
  service's health every minute, under the user's session, and the
  extension's periodic `platform.healthCheck` went through it. Without the
  cloud opt-in the daemon's clients now poll nothing and check the service
  only for a request the user made, and `platform.healthCheck` answers
  offline. An account action checks again whenever the client reads offline,
  so activating a license no longer answers "not valid" because a check
  failed or had not run.
- **A repository can set no `platform` setting, for the extension either.**
  The daemon has ignored the `platform` block in a repository's
  `.nightgauge/config.yaml` and `config.local.yaml` since #1049, but the
  extension took it from there: a committed `platform.api_url` redirected the
  extension's license key or session to another host, and a committed
  `platform.telemetry` overrode the machine's switches. The extension's config
  merge now drops the block from those tiers too. The Settings panel saves a
  `platform` edit made on the Project or Local tab to the machine tier and
  never copies one the file already held, which let a committed
  `platform.enabled: true` opt the machine in. **Switch Platform Environment**
  writes the machine tier, and the daemon now warns about a `platform` block in
  a repository tier whether or not the machine tier sets the same key.
- **The privacy documentation says what is sent, when and why.**
  `docs/TELEMETRY_PRIVACY.md`, the first-run notices of the CLI and the
  extension, the telemetry setting and panel, and the READMEs said no payload
  carried branch names or issue titles. The run record carries the issue
  title, labels and the first 8,192 characters of its body; live events carry
  the branch for runs the autonomous scheduler starts; the queue snapshot
  carries queued issues' titles; and a failed stage's error message is sent.
  They now list every field, the conditions for sending, what cloud features
  send whatever the telemetry switches say (registration, heartbeat, remote
  commands, the Action Center, the audit trail), and the free-text fields that
  can quote command output. The opt-out instructions name the machine-tier
  `config.yaml`, and `docs/CONFIGURATION.md` no longer says the extension
  makes no platform calls of its own. Both notices are shown once more, so
  everyone who saw the old text sees the corrected one.
- **A license key stored in VS Code no longer registers the machine with
  `platform.enabled: false`** (#2398). The extension handed its stored key to
  the daemon in `NIGHTGAUGE_LICENSE_KEY`, which the daemon reads as an explicit
  opt-in, so activating a license or starting a trial made it register the
  machine, send heartbeats and poll for commands with the switch off. It
  forwarded `platform.api_url` and `platform.api_key` from the config files
  the same way. Now the extension forwards neither: the daemon reads the
  stored key from the shared keychain entry (or the machine-tier file) and its
  own config, and uses them only when `platform.enabled` is true. A key in the
  environment VS Code was started from is still an explicit opt-in. Signing
  in, verifying a license and starting a trial are the user's own actions and
  keep working with the switch off: the daemon builds a platform client for
  them on demand, against `platform.api_url` when it is set, and that client
  carries no stored credential, so it starts no platform agent.
- **A window reload with a pipeline running no longer empties the queue**
  (#2396). `deactivate` ended the window's runs through the same path as Stop
  All, which clears the queue, so every waiting issue, runs triggered from the
  dashboard included, was gone when the window came back. A reload or close
  now removes only the queue items of the runs it ends (the new
  `queue.dropProcessing`) and keeps every waiting item for the next window,
  with each issue it had dequeued but not begun to start, still serving its
  platform run. The window's daemon then dispatches nothing more, so neither
  a dequeue still under way nor one a stopping pipeline sends afterwards
  leaves an item marked as taken by a window that is gone. Stop All still
  clears the queue.
- **A pipeline worktree on a branch older than the publication hook no longer
  turns the hook off for the whole clone** (#2389). The pipeline's
  `npm install` in such a worktree ran that checkout's `prepare` script, husky
  alone, which set husky's relative hooks path for every worktree of the clone
  in place of the hook directory that `npm install` installs (#2365). The
  pipeline now puts an absolute hooks path back after its install, and warns
  that it did. An `npm install` run by hand in such a checkout still turns the
  hook off until the next `npm install` in a current checkout.
- **`nightgauge epic create-branch` and `epic complete` refuse a checkout of
  another repository** (#2388). Both act on the current directory's checkout:
  `create-branch` creates and pushes `epic/<N>-<slug>` there, and `complete`
  finds, merges and deletes `epic/<N>-*` there. Neither checked that the
  checkout's origin was `--repo`, so from a checkout of another repository
  `create-branch` pushed a branch named after `--repo`'s issue to it, and
  `complete` could merge and delete the branch of that repository's own `#N`.
  Both now refuse such a checkout before they read or change anything, and
  name the repository it is. The extension's epic base-branch check after
  issue pickup no longer falls back to `nightgauge/nightgauge` when it cannot
  identify its repository: it looks nothing up, and leaves
  `epic create-branch` to take the repository from the checkout.
- **Escalation on a run the extension orchestrates stays inside the
  performance mode's ceiling** (#2386). PERFORMANCE_MODES.md says the mode's
  ceiling caps post-failure escalation, and the Go dispatch path clamps it,
  but the extension's three escalation paths did not: a stage's request for a
  stronger model, the proactive escalation before a stage when the health
  trend is declining, and the health-gated policy that escalates every stage.
  Under `efficiency` a Sonnet stage was retried on Opus, and
  `model_routing.max_model` did not cap it either. Each path now escalates
  only within the stage's ceiling, and a stage already at it is reported as at
  the ceiling.
- **The extension consults eval routing advice by default, as the Go pipeline
  does** (#2387). `model_routing.use_eval_recommendations` ships `true`
  (ADR-021), and the Go resolver and the extension's defaults say so, but the
  extension's resolver fell back to `false` when the key was unset. An issue
  whose job class had advisable evidence was re-picked by the advice on an
  autonomous run and not on a run the extension orchestrated. Both now consult
  the advice unless the key is `false`, and PERFORMANCE_MODES.md names the key.
- **Refinement runs on the performance mode's model** (#2384). `issue-refine`
  dispatched Sonnet in every mode, so under `maximum` it ran below the mode's
  Opus floor, a `model_routing.max_model: haiku` cap did not lower it, and
  neither `NIGHTGAUGE_PIPELINE_STAGE_MODEL_ISSUE_REFINE` nor a
  `pipeline.stage_models` entry changed it. Its model now resolves as a
  pipeline stage's does: an explicit per-stage model wins, and otherwise
  Sonnet is clamped into the mode's band. Under `maximum` refinement runs on
  Opus at effort `high`; the other modes keep Sonnet unless `max_model` caps it
  lower.
- **`nightgauge git push` pushes only the current branch, and runs the
  repository's pre-push hook** (#2365). It went through go-git, which runs no
  hooks and, given no refspec, pushes every local branch, so a push through it,
  or through the IPC method `git.push`, published every branch past the
  publication hook. It now goes through git, as the pipeline's other pushes
  do, refuses a detached `HEAD`, and leaves credentials to git: the binary no
  longer builds HTTPS credentials from `GITHUB_TOKEN` for it.
- **Stages run through the SDK get the tools their skill declares** (#2358).
  `nightgauge-sdk stage` and `run`, which the VS Code extension uses for every
  non-Claude adapter, and the SDK's exported stage classes built every query
  with no tools. They now pass the stage SKILL.md's `allowed-tools` without
  `AskUserQuestion`, as the Go pipeline does: to the Claude Agent SDK as
  `allowedTools`, to `claude-headless` as `--allowedTools`, to Codex as the
  sandbox they justify on a fresh start and on a resume, and to OpenCode to
  tell a refused granted tool from one never granted. The SDK path reads the
  base SKILL.md and applies no overlay (#2381). Shipped stages keep full Codex
  access, since each grants `Bash`.
- **Every reader takes the same tools from a skill's `allowed-tools`** (#2358).
  The binary, the SDK and the extension read entries separated by spaces or
  commas, a YAML list written inline (`[Read, Grep]`) or one entry per line,
  and a value on the lines indented below its key. A `Tool(pattern)` entry such
  as `Bash(gh *)` stays whole, and a `# comment` is skipped. A form a reader did
  not know read as no list and got the default tools, `Bash`, `Write` and
  `Edit` among them, and a comment that named a tool granted it.
- **More spellings of `allowed-tools` read as YAML reads them** (#2385). A
  quoted key (`"allowed-tools":`), a space before the colon and YAML's
  explicit `? allowed-tools` form read as no field, so the skill got the
  runner's default tools, `Bash`, `Write` and `Edit` among them, and full
  access under Codex. A block scalar (`|` or `>`) read as the single entry `|`
  or `>`, and a value continued from the key's line onto the lines below kept
  only its first line. The binary, the SDK and the extension now read each of
  these, and an `allowed-tools` written only in a form none of them can read,
  such as a flow sequence that never closes, is refused rather than read as an
  entry that names no tool.
- **A platform resume of a run a window reload paused says why it cannot
  continue the run** (#2339). A platform `pause` holds the run in its window;
  a reload ends that held call, and a later platform `resume` found no slot,
  went unanswered and expired. The run's snapshot now records the platform run
  id (`remoteRunId`), and the window that finds the paused snapshot after a
  reload, with its owning process gone, holds the run: a `resume` is refused
  `resume-in-window` (only the window's Resume prompt can continue the run,
  as a new run), a `pause` is `already_resolved`, and a `cancel` ends the run
  by consuming its paused snapshot and is `applied`. Every window on a
  worktree of the clone finds the same snapshot, so only the first to claim
  the run in the machine's ledger holds it. The window holds every such run
  before it shows the first Resume prompt, and a Resume chosen after a
  platform cancel starts nothing: consuming a snapshot renames it away first,
  since two concurrent unlinks of one file can both succeed, so a cancel and
  a Resume, or the Resumes of two windows, never both take one snapshot. Continuing the run from a
  platform resume waits for ADR-017's consume-on-claim step; #2339 stays open
  for it.
- **A run verb no window holds is refused again, and never ahead of the
  holder's answer** (#2357). Every editor window of a machine shares one
  agent, so each receives a platform `cancel`, `pause`, `resume`, `approve`
  or `reject`, and the platform keeps the first acknowledgement. #2340 made
  only the window holding the run answer, so a refusal from another window
  no longer reached the platform first; but a verb for a run no window held
  then went unanswered for five minutes, until it expired. The windows now
  agree through a ledger in the machine-state directory
  (`STATE/agent-commands/`): each lists every platform run it answers for
  (slots, dispatches on their way to a slot, triggers being queued, the runs
  its queue carries, and paused runs a reload ended there) from the moment it
  is wired, and the first to answer a command claims it. A window that closes
  or reloads keeps its listing for a minute, in a file of its own that a
  listing write still in flight cannot replace, so its runs are not refused
  while it comes back; a verb only such a listing held is looked at again
  when the minute is over, and a claim left by a window that closed before it
  answered is taken over, never one whose answer reached the platform. A
  window holds a triggered run from the moment its ack comes back, before the
  run is queued, so a verb for it is answered even while a fill holds the
  queue. The holder claims the answer before it applies the verb, and applies
  the verbs for one run in the order they arrived, so a pause and a resume
  replayed together never leave the run paused; a window without the run
  waits two seconds and refuses `no-active-run` only when it still does not
  hold the run, no window lists it, and it claims the answer first. The
  platform gets one acknowledgement per command, the holder's whenever a
  window holds the run.
- **A platform cancel of a triggered run that has not started yet applies**
  (#2344). A cancel of a run this window accepted the trigger for, still
  queued behind other slots or with its worktree being created, was refused
  `not-started`, and the requester had to wait for the run to start and cancel
  it again. The cancel now tombstones the platform run id and is acknowledged
  `applied`; the queued item is removed, or, when a fill already took it, the
  dispatch drops it wherever it is, so no slot ever opens for it. A cancel
  that arrives while the trigger's run waits for the queue, is being queued,
  or is being dequeued by a fill applies too, and a cancelled run is never
  put back in the queue (a lowered dispatch ceiling, a failed start), which a
  reload would otherwise start. A cancel refused `no-active-run`, also when
  the queue cannot be read and its latest state does not show the run, drops
  nothing, so a run it could not see still starts as the refusal says. A
  later trigger of the same issue runs under its own run id. The queued item now
  carries the platform run id and the slot adopts it from there, so a run id
  can no longer be adopted by a later dispatch of the same issue number from
  a local re-queue or another repository, and a re-queued remote run keeps its
  run id. A trigger for an issue the operator already queued here serves that
  work: it attaches its run id to the waiting item, or to the issue's dispatch
  already on its way to a slot, decided in one turn with the fill's dequeue,
  and cancelling such a run only detaches it, leaving the operator's work
  queued. A trigger for an issue queued or dispatched here for another
  platform run is refused `already-queued` before its ack, and so is one that
  asks for its own adapter and model (#1656) while the operator's work for the
  issue is queued or dispatched here: it is never attached to that work, which
  runs on the operator's. `queue.removeRemoteRun` removes one remote run's
  item that no dispatch has taken, or detaches the run from the operator's
  item.
- **A slow reap of the complexity-model lock broker no longer hides why the
  transaction failed** (#2356). The extension waited for a broker it had sent
  SIGKILL as briefly as for one asked to exit, and an error from that wait
  replaced the transaction's own, so a timed-out release could be reported as
  a broker that would not die. The wait after SIGKILL now has its own bound,
  and a reap failure never replaces the transaction's error.
- **A platform approve or reject says why it cannot apply** (#2336). The
  extension's approve and reject released an approval promise that nothing
  ever created, so no verb could take effect. No local run holds for a
  quality-gate decision: the pipeline evaluates its gates and fails the
  stage, the architecture-approval check is approved on the issue, and an
  attention request has `attention_resolve`. The unused approval state is
  removed, and the window holding the run acknowledges both verbs `rejected`
  with `no-approval-gate`. The decision is recorded in
  [GO_BINARY.md § The daemon's platform agent](docs/GO_BINARY.md#the-daemons-platform-agent).
- **A remote pause of a paused run, or resume of a running one, no longer flips
  the run's status on the platform** (#2341). The extension acknowledged both
  as `rejected` (`already-paused`, `not-paused`), and the platform answers a
  rejected pause or resume by restoring the run's earlier status, so a run
  paused locally read `running`. Both are now acknowledged `already_resolved`
  with the same reason, which leaves the status the verb set, and
  `agent.acknowledgeCommand` accepts that outcome.
- **Only the window that holds a run answers a remote command for it**
  (#2340). The platform sends a pause, resume, cancel, approve or reject to
  every connection that shares the agent id and keeps the first
  acknowledgement. A second window open on the same repository answered for a
  run it did not hold, `rejected` with `no-active-run`, and could answer
  first; the platform then undid a pause that the window running the run had
  applied. A window now answers a verb only for a run one of its slots
  carries, or one whose trigger it accepted and whose issue is still queued
  there (refused as `not-started`), whichever repositories it has open. It
  leaves any other verb unacknowledged, and the platform expires a verb that
  no window holds.
- **A resumed Codex query keeps the sandbox its allowed tools justify** (#2342).
  With `NIGHTGAUGE_CODEX_RESUME_ENABLED=true`, the SDK's `createCliQueryFn`
  resumed every Codex query with `--dangerously-bypass-approvals-and-sandbox`,
  even when its caller passed read-only or edit-only allowed tools.
  `codex exec resume` refuses `--sandbox` but honours `-c sandbox_mode=...`, and on
  codex-cli 0.154.0 a resumed turn takes its sandbox from the resume invocation
  rather than the session, so a scoped resume now carries its mode that way, with
  `--ask-for-approval never` before `exec`. No shipped stage changes yet: the SDK
  stage command passes no allowed tools (#2358), and every pipeline stage skill
  grants `Bash`, which keeps full access on a fresh start and on a resume alike.

- **No script pipes into a reader that stops early, so a check can no longer
  read a match as a miss** (#2360). `grep -q`, `head`, `sed q` and an awk
  `exit` stop reading before the end of their input. The command still
  writing into them then dies of SIGPIPE, and under `pipefail` that is the
  pipeline's status. Gate runs went red that way under load with matching
  content; on a large input it fails every time. Every shell script and
  workflow `run:` block now reads a here-string, a file or a captured
  variable instead. The worst case was `scripts/branch-merged-check.sh`: once
  the PR index outgrew a pipe buffer, the head or base branch of an open PR
  that is an ancestor of `main` read SAFE-DELETE, exit 0. Its open-PR and
  worktree lookups and its content diff now fail closed: one that cannot run
  (a full temp directory, a failed `git worktree list` or `git diff`, a `gh`
  that is missing or cannot fetch the PR index) answers UNKNOWN, exit 2,
  never "no open PR" or "identical content". Only `NO_PR=1` still judges on
  content alone. Issue creation's epic gate found its markers the same broken
  way in a long issue body, and reads a here-string now. `state-backstop.sh`
  reported a changed file as removed beside a large leak, and now lists a
  mass leak without a process per path. The release and staging VSIX checks
  could fail a good package, or pass one that ships source maps. A new gate,
  `scripts/check-pipefail-early-exit.py`, keeps the shape out, in `ci-local.sh`
  and `lint.yml`. Its suite reproduces the failure on a 3 MB input instead of
  waiting for load. `cmd | grep PAT >/dev/null` is no substitute: GNU grep
  treats an output of `/dev/null` as `-q`, and the gate flags that too.

- **The OpenCode integration tests no longer fail on a busy machine** (#2348,
  #1810).
  `TestOpenCodeIntegrationInheritUserConfigOptIn` told OpenCode's "already
  installed" fast path from an install wait by a 20 s wall-clock bound, and
  under load the fast path itself ran past it. It now checks the two facts
  the bound stood in for: the operator-install-risk watchdog never armed, and
  a counting npm registry stand-in saw no connection, so OpenCode attempted
  no install. Without the satisfied seed the test still fails, at any load.
  The 35 s caps on `HomeDotOpenCode`, `HomeDirBinOnlyNeverArmsTheWatchdog` and
  `AbsentInheritedConfigDirOffline` gave way the same way: the last now reads
  "bounded by the watchdog" from the watchdog's own timeout.
  `HostBinaryIsARealNightgauge` identifies the binary the plugin spawns by
  its `version` line instead of a 2 s bound, which `/usr/bin/true` passed. The
  opt-in tests' install-risk marker checks read the run's own stderr, where
  the manager writes those markers; before, they could never fail.

- **Go tests that timed the machine now wait on the event they test**
  (#2366). `TestOpenCodeFoldBoundedProcesses` gave every fold helper 300 ms,
  so on a loaded machine a fast helper timed out first and the hung one never
  started. Now the hung helper's deadline passes once it is running, and the
  test checks that it, and no other helper, timed out. A second case, where
  every helper hangs and nothing else can end one, pins each helper's own
  timeout. The other fold tests bounded their helpers by 5 s each and 30 s
  in all; the 64-session case runs 67 helpers in turn, so 0.45 s per helper
  failed it. Both limits now catch only a hang.
  `TestContract_Attention`'s sweep subtest (#2367) went to GitHub for real
  under a 10 s read. A loopback proxy that refuses every connection now
  keeps every IPC test off the network: unsealed, 14 of them sent 43
  requests in one run, to GitHub and to the platform API. The subtest checks
  the sweep's degraded result and counts the requests the seal refused. The
  harness's read bound only catches a daemon that never answers, so it now
  allows 60 s. A subtest can bind the harness to itself, so a harness
  failure fails that subtest instead of its parent.
  The pipeline E2E tests (#2368) gave a whole run a fixed budget (30 s, 15 s,
  150 s), and each run spent 10 s of it on a license check nobody answered.
  They now answer the check as the extension does. They stop only when the
  pipeline makes no progress for two minutes or dispatches too many stages,
  and they make no network calls. The lifecycle test takes about 11 s instead
  of 20 s. When the concurrent-pipelines test timed out, its main thread could
  wait forever; now it fails.

- **`branch-merged-check.sh` no longer reads an open PR it did not list as no
  open PR** (#2391). Both open-PR guards read one
  `gh pr list --state all --limit 500` window, so an open PR older than the
  newest 500 PRs was not in it, and its head or base branch, if an ancestor of
  `main`, read SAFE-DELETE. Open PRs now have a list of their own; one that
  fills its limit may have been cut short and answers UNKNOWN. Merged PRs stay
  a window of the newest 500: one past it only withholds a SAFE-DELETE.

- **The pipefail early-exit gate reads five more shapes** (#2392). A grep
  whose output a group, `if`, loop or function body sends to `/dev/null`
  (`{ cmd | grep x; } >/dev/null`), which GNU grep treats as `-q`; another
  shell's literal `-c` script after a pipe (`cmd | sh -c 'head -1'`), whose
  commands read the pipe while the writer dies in this file's pipeline;
  `mapfile -n`/`readarray -n` and `dd count=`; and a workflow step whose
  `shell:` is a path or a command line (`/usr/bin/bash -eo pipefail {0}`),
  which it skipped. A step is skipped only when its shell runs another
  language, such as pwsh or python.

- **The OpenCode stage-run tests no longer pass or fail on the clock**
  (#2393). Every stage they dispatched had a 20 s timeout and folded its
  usage through the production 10 s helper limit, and the tests assert that
  no drift marker was recorded, so a helper the load slowed failed them; a
  held stage was stopped after 20 s whether or not it was ready; and the
  cancelled-context test failed when its refusal took over 5 s. One two-minute
  watchdog now bounds a stage and only catches a hang, the stop test's output
  holder lets go no sooner, a held stage is stopped once it is ready, and the
  cancelled-context test checks that no process started.

- **PERFORMANCE_MODES.md describes the modes the pipeline has** (#2343). It
  listed `economy`, `balanced`, `quality` and `custom`, which neither resolver
  knows. It now gives the four real modes (`efficiency`, `elevated`, `maximum`,
  `frontier`) with each one's model and effort bounds and pins, as the routing
  tables define them, and the order in which the active mode is resolved. The
  `pipeline.performance_mode.default` config key is removed: both
  CONFIGURATION.md and the extension's schema described it as the mode used
  when no state file is present, but neither resolver ever read it. The mode
  comes from `NIGHTGAUGE_PERFORMANCE_MODE`, then the checkout's
  `performance-mode.yaml` (the status-bar picker), then `elevated`. A config
  that still sets the key is reported as invalid instead of being ignored.
  CONFIGURATION.md no longer says `pipeline.performance_mode.overrides.maximum`
  tunes the `maximum` profile, or that `pipeline.supercharge` is its synonym:
  nothing reads the overrides (#2378). Of the legacy block only `codex_model`
  changes what is dispatched (the Codex model under `maximum`); its `model`
  only labels notifications. The docs also no longer say `pipeline.stage_models`
  overrides a `maximum` pin: only a stage's
  `NIGHTGAUGE_PIPELINE_STAGE_MODEL_<STAGE>` override does.
- **A `stall_kill_multiplier` nested inside another `pipeline` key no longer
  sets the global one** (#2378). The extension read the key at any depth under
  `pipeline:`, so one under `performance_mode.overrides.maximum`, as
  CONFIGURATION.md's example showed, or under `supercharge` changed the stall
  window of every stage in every mode. Only `pipeline.stall_kill_multiplier`
  itself is the global multiplier now.
- **An epic's branch, epic PR, accumulated context and checkpoint are found in
  the epic's own repository** (#2377). Four call sites still resolved a
  sub-issue's parent epic by number in the sub-issue's repository. When the
  epic lived elsewhere, the epic-PR step that runs on auto-close read that
  repository's same-numbered issue for the title, and opened and merged the PR
  there, from whichever `epic/<N>-*` branch the launch checkout held. Issue
  pickup (the scheduler, its deterministic runner and `git branch-create`)
  based the sub-issue on `epic/<N>-*` of its own repository, which is that
  repository's own `#N`'s branch, or created a second one that no epic PR would
  merge. A sub-issue's prompt could also be handed another epic's accumulated
  findings. The epic PR is now opened in the epic's repository, from the epic
  branch in that repository's checkout. A sub-issue whose epic lives in another
  repository has no epic branch: it branches from and merges into its own
  repository's default branch, and `git branch-create` reports no
  `parent_issue` for it. Epic context is kept in the pipeline state of the
  epic's repository. The between-epic checkpoint's halt reason and card name
  the epic as `owner/repo#N`. The extension decides the same way: its
  post-pickup epic base-branch check and its concurrent slots look for an epic
  branch only when the epic lives in the sub-issue's repository, using the
  epic repository the queue now records for each sub-issue, and the Go pickup
  runner's issue context carries no `parent_issue` for a parent elsewhere. A
  wave run executes each sub-issue in its own repository, not as the epic
  repository's issue with the same number, and the dispatcher's cross-epic hold
  no longer holds an unrelated issue that shares a number with a blocked
  epic's sub-issue. A wave reads each sub-issue's run back from the checkout of
  the sub-issue's repository, where the run was rooted, and only that
  repository's run of the number: a merged sub-issue in another repository
  counted as failed, which ended the wave and queued the epic instead, or the
  launch repository's same-numbered run answered for it. The wave's results,
  budgets, dependency edges and recorded findings are keyed by repository and
  number too, and its plan and status files are kept with the epic's context.
  Queuing an epic keeps each sub-issue's blockers apart by repository: two
  sub-issues sharing a number in different repositories shared one blocker
  list, so one could be queued without its open blocker. A queued blocker,
  the epic's own included, records its repository and is re-read and matched
  there. An auto-retro issue is linked under the failed issue's parent epic
  only when the epic is in the same repository; it was linked under that
  repository's same-numbered issue. The unused `epic.readContext`,
  `epic.appendContext` and `wave.status` IPC methods, which read the launch
  checkout by epic number alone, are removed.
- **A blocker that shares its number with a parent epic in another repository
  is no longer deleted, refused or flagged as circular** (#2369). Three checks
  for "an issue blocked by its own parent epic" compared only the number. The
  scheduler's dispatch gate deleted such a blocker from GitHub and dispatched
  the sub-issue over it, `issue add-blocked-by` refused the edge, and
  `epic validate` reported a circular blocker that issue-audit's repair then
  removes. All three now match the parent by repository and number.
  `epic validate` also tells two sub-issues that share a number in different
  repositories apart, and each gap names its sub-issue's and blocker's
  repositories (`subIssueRepo`, `blockerRepo`). issue-audit repairs a gap only
  when both are the same repository, and leaves a cross-repository pair for a
  human, since `remove-blocked-by` works within one repository.
- **The `issue-create` skill, `issue create-sub --blocked-by` and
  GO_BINARY.md no longer call body-declared dependencies cosmetic** (#2351).
  Native `blockedBy` is still the relationship to create, but the pickup gate
  and the dispatcher also honour `Depends on:` / `Blocked by` lines and
  `## Dependencies` entries, so a stale one holds an issue until it is removed
  or marked `⏸️`. `hook check-deps --help` and the hook contract now say it
  reads both, and the contract documents its JSON and exit codes.
- **The epic cascade finds a parent epic in another repository in that
  repository** (#2350). A sub-issue's parent was looked up by number in the
  sub-issue's own repository, because the board read recorded the parent's
  number but not its repository. For a sub-issue whose epic lives elsewhere,
  the dispatcher and the stuck-epic watchdog therefore cascaded through an
  unrelated, same-numbered issue. The real epic's open blockers never held
  the sub-issue, while the unrelated issue's blockers did whenever it was open
  on a board. Both board reads (GraphQL and REST) now record the parent's
  repository, and the dispatcher, the watchdog, its own-sub-issue check and
  the knowledge graph's part-of edge key the epic by repository and number. A
  hold through a cross-repository epic names it, and each of its blockers
  outside the sub-issue's repository, in full:
  `(via epic owner/repo#20) blocked by owner/repo#10 (open)`. The REST board
  cache's stored shape changed, so its entries are read fresh once. The
  ready-to-ship alert names the closed epic in its own repository.
- **Short repository names in body-declared dependencies resolve against the
  workspace's own repositories** (#2349). The pickup gate, the dispatcher's
  dependency graph, `graph build`, `next`, `hook check-deps`, the `pr merge`
  blocker guard and the `deps-gate promote` sweep resolved a short name, such
  as `widget-api` in `Blocked by widget-api #12`, through a built-in map of the
  documentation's example repositories. In any other workspace a sibling's
  name glued to its `#` dropped the dependency, so the issue dispatched over an
  open blocker; written with a space, it gated on the declaring repository's
  own `#12`; and `platform` gated on `acme/platform`, which no board holds.
  Every caller now builds the map from the workspace's repositories: the
  checkout itself, the manifest's members and the sibling checkouts, each
  counted when its own `.nightgauge/config.yaml` names its owner and repo, plus
  the scheduler's repo set, found from the main checkout even when the command
  runs in a pipeline worktree. A repository
  name may contain a dot (`site.dev`), which no spelling but the issue URL
  could name before. A name that resolves to no repository, or a bare name two
  repositories share, now holds the issue (the dispatcher fails closed and
  names the line) wherever it is plainly a repository: right after the
  keyword, as a dependency-section entry, or glued to the `#`. It no longer
  gates on the declaring repository's own same-numbered issue or drops the
  dependency. `owner/repo#N` always resolves. Repo-qualified entries now gate
  under `## Dependencies`, `## Blocked by` and `## Depends on` as they do under
  `## Cross-Repo Dependencies`, and a repo-qualified `Part of owner/repo#N`
  there stays a parent link. A keyword no longer reaches a reference on the
  next line, so prose hard-wrapped after "does not … depend on" no longer
  declares the dependency it denies.
- **The VS Code agent acknowledges every command it consumes, and carries out
  pause and resume** (#2334). A cancel, approve, reject, pause or resume from
  the phone app or the dashboard used to sit `routing` until it expired,
  whether or not it had been carried out, because only a trigger was ever
  acknowledged. One handler now consumes the five run verbs and acknowledges
  each exactly once: `applied` when it took effect, `rejected` with a fixed
  reason when it found nothing to act on (no local run carries the runId, no
  gate is waiting, the run is already paused or not paused) or the payload had
  no runId. A command type the extension does not handle is acknowledged
  `rejected` as unsupported instead of expiring. The platform delivers a
  command at least once, so a copy that arrives again is not carried out a
  second time: it re-sends the first copy's ack only if that ack never
  arrived. Pause and resume use
  the same per-run pause as `Nightgauge: Pause Pipeline`: the stage in flight
  finishes, the run holds before the next stage starts, and resume continues
  from there. The window shows them as it shows the local commands, in the
  status bar and with Resume in place of Pause in the pipeline view. The stage
  loop now also checks the pause before each stage starts, so a pause that
  lands just after a stage finished no longer lets the next stage run first.
  A verb for a repository that is not open in the window is left for the
  window that has it, as a trigger already was. `agent.acknowledgeCommand`
  accepts the `applied` outcome. Approve and reject are refused, because no
  local run waits at an approval gate (#2336).
- **The daemon's platform agent declares the workspace it serves** (#2335).
  `nightgauge serve` registered with no repositories, so workspace presence
  never counted it and a workspace served only by the daemon read offline. Its
  registration now declares the same `owner/repo` set the extension declares
  for the workspace (each member repository's own config, or the effective
  `autonomous.enabled_repos` when none names one) and, when the workspace
  manifest names the workspace, the same `workspace` block, slug derived
  exactly as the extension derives it. The extension hands the daemon its
  window's folders (`NIGHTGAUGE_WINDOW_FOLDERS`), and the daemon resolves the
  workspace from them as the extension does: from the first folder's git
  root and its manifest, or from every folder of a multi-root window with no
  manifest. The two therefore agree even when `--workspace` names another
  folder; a daemon started from a terminal declares its `--workspace` root.
  A part the service would refuse is
  dropped rather than costing the registration, and an account in no team
  registers again without the block. Because the service may now route a
  trigger or verb to the daemon's agent, the daemon relays any command it does
  not execute to the extension over a new `agent.command` IPC event, and the
  extension carries it out and acknowledges it under the daemon's agent id.
- **Sandbox-scoped codex stages no longer fail at spawn** (#1715).
  `--ask-for-approval never` now goes before `exec`, where codex defines it,
  so read-only and edit-only stages build an argv codex accepts. Go and the
  SDK build the same argv, and the flag contract checks a leading flag against
  the captured top-level `codex --help`.
- **An auto-router pick of `opencode` never carries a bare tier** (#1725). A
  tier such as `sonnet` resolves against the configured `opencode.model`
  provider; with no usable model, opencode is dropped from the candidates and
  the pick's rationale says why.
- **The VS Code auto-router sees the configured `opencode.model`** (#2330), so
  OpenCode stays a routing candidate when a model is configured.
- **A parked OpenCode kind no longer halts the extension's repository queue**
  (#1753). `context_window_exceeded`, `adapter_permission_rejected` and
  `adapter_incompatible` hold the issue for the operator and the queue
  continues, matching the Go scheduler.
- **`docs/ADAPTER_GUIDE.md` shows the Grok install as download, inspect, run**
  (#2331), instead of piping the installer into a shell.
- **`capture.sh` redacts its capture roots as literal strings** (#2328). The
  `redact` step put the mktemp roots into a `sed` regular expression, so the
  `.` in the template matched any character and a `#` in `TMPDIR` broke the
  expression. It now replaces them literally, and the stub-port substitution
  no longer rewrites a longer port that begins with the same digits. ADR-025
  also lists NGD043–NGD047, which the doctor emitted without a table row.

- **No shipped bundle carries a pipe-to-shell command, and the check now reads
  what ships** (#2320). Two Grok install hints in the SDK, which esbuild
  bundles into `dist/extension.cjs` and `dist/sdk-cli.cjs`, still read
  `curl … | bash` after #1858 removed the extension's own copy; both now point
  at the Grok documentation. The source test only walked the extension's
  `src/`, so a string from another workspace package was invisible to it.
  `packages/nightgauge-vscode/scripts/check-shipped-code.sh` now scans every
  text file the extension ships (the two bundles, `dist/opencode-plugin/**`,
  every shipped `.sh`, and anything a later build adds under `dist/`) for a
  fetch piped into a shell or a base64 decode. It runs on every VSIX
  `release.yml`, `staging.yml` and `marketplace-publish.yml` verify, and from
  `check-runtime-assets.sh`; `scripts/test-check-shipped-code.sh` proves it
  fails on seeded fixtures. The source test also reads the SDK's source now.

- **The interactive Codex launch uses no shell string** (#2321). It typed
  `P="$(openssl base64 -d -A -in <tmp>)"; rm -f <tmp>; codex … "$P"; exit`
  into a terminal: safe, but the decode-delete-execute shape static scanners
  match on. VS Code now starts `codex` as the terminal's own process with the
  prompt as one argument, so there is no shell, no base64 and, for a normal
  prompt, no temporary file. A prompt over the platform's argument limit
  (Linux allows 128 KiB per argument and the rendered pr-merge prompt is about
  155 KB) is written to a private file Codex is told to read, and removed when
  the terminal closes. The command and model are still checked against the
  safe-token pattern before anything else happens.

- **A stage-context test no longer fails when its two records straddle a
  second** (#2326). It stripped clock-derived keys only at the top level, but
  each `phases[]` entry carries its own second-resolution timestamps; it now
  strips them at every depth.
- **Six follow-ups from the OpenCode adapter review** (#1708). Every stage
  of an `opencode` run now starts with no cached model catalog: OpenCode
  prefers a cached catalog to the one bundled in the binary, the stages of a
  run share its cache directory, and the reserved endpoint ids are captured
  from the bundled one. A `cache/opencode` that is a symbolic link is refused.
  Captured output is redacted of each declared endpoint's `host:port` as well
  as its `base_url`, so a connection error that names the address without
  the URL no longer keeps it. `NIGHTGAUGE_DISPATCH_MODEL` carries the same
  trimmed model as `-m`. The cap-hop gate test runs against a stub `opencode`
  on a controlled `PATH`, so it fails wherever the gate check is removed. The
  fixture capture scripts replace `HOME` as a literal string and find an IPv4
  address in a capture that holds a NUL byte or invalid UTF-8. ADR-022 states
  the catalog precondition and what of an endpoint's address is redacted.
- **The graceful-stop test no longer fails or stalls under load** (#2323).
  `TestRunStage_GracefulStopExitZeroIsReportedCancelled`'s fake CLI was a
  shell that trapped SIGTERM while waiting on a background `sleep`. macOS's
  `/bin/sh` (bash 3.2) segfaulted handling that signal in 4 of 1000 spawns,
  which the stage reported as exit code -1. In 8 of 1000 the background `sleep`
  missed the group's SIGTERM between its fork and its exec and held the pipes
  for 30 s. The fake CLI is now the test binary itself, which installs its
  handler before it signals ready and starts no child. Under load with tight
  polling: 1 failure and 43 runs of ~30 s in 200 before, none in 200 after.
  The two OpenCode stop tests that held their fake stage with the same kind of
  bash trap now exec the same helper.
- **`stop()` and the stage timeout reach the units of a fan-out stage**
  (#1765). On the `sdk-fanout` path, `PipelineOrchestrator.stop()` and the
  per-stage timeout used to leave each unit's `opencode` query running. The
  stage's abort signal, joined with its timeout, now reaches every unit's query
  as the single-agent path does. A unit that would start after the stop never
  spawns, and a unit ended by the timeout is reported as `timeout`.
- **A failed fan-out stage emits one `failed` terminal, not two** (#2318).
  `runStageWorkflow` emitted the stage's failed agent and phase events before
  throwing, and its own `catch` emitted them again.
- **The OpenCode config-schema contract checks nested keys under `agent.*`,
  `mode.*` and `provider.*.options`** (#1766). The pinned schema lists the
  properties of an agent entry and of a provider's options but leaves extra
  keys open, so a misspelled `stpes` or `baseUrl` there validated, and OpenCode
  would have ignored it. A new test fails on any key the schema does not
  declare in such an object. **Correction to the 0.4.2 entry for #1634:** it
  said the contract test fails on any key the schema does not define. That
  held only for objects the schema closes, such as the top level, not for
  these nested ones.
- **An OpenCode isolation test no longer fails its cleanup under load**
  (#1783). `TestOpenCodeIsolationKeepsTheOperatorsGitAndGh` runs the real `gh`.
  For a sampled call, `gh` starts a background `send-telemetry` process that
  outlives it and writes a device-id file into the test's temporary home,
  sometimes after the cleanup has removed that directory. The test now sets
  `GH_TELEMETRY=0`, so no such process starts and no fixture data is sent.
- **The shared OpenCode fixture loops assert how the deny capture classifies**
  (#1830). `opencode_deny_rejected_stream.jsonl` had no expected failures, so
  neither the Go nor the TS shared loop checked its classification. It now
  lists the marker for each allowed-tools set and, through a new
  `failure_drift_markers` field, the drift marker both languages report, so a
  parity break fails both loops.
- **The failure taxonomy names the permission map's `deny` as the usual
  source of `adapter_permission_rejected`** (#1829). The rule table, the Go
  comment and `docs/FAILURE_TAXONOMY.md` still said Nightgauge generates no
  OpenCode permission map. An explicit `deny` in that map is now the main
  source; an `ask` rule from other OpenCode config, auto-rejected headless, is
  the narrower case.
- **The docs link check no longer passes a file it could not check** (#2379).
  When `markdown-link-check` exited non-zero without reporting a link (it
  crashed, or could not read its config or the file), the step recorded
  nothing and printed "passed", so a malformed `.markdown-link-check.json`
  turned the check off for every file. Such a file now fails the step with a
  `HARNESS ERROR` line, which `scripts/ci-local.sh` reports as an
  infrastructure error. Beside a dead link, the step still fails as an
  ordinary check failure and names the unchecked file.
- **The docs link check re-probes an HTTP 408 instead of failing on it**
  (#2317). A shields.io badge in `README.md` answered 408 Request Timeout and
  failed the required `link-check` job on a pull request that did not touch
  the file. A 408 now takes the same curl re-probe as a 5xx (#1404); every
  other 4xx, and so every missing relative link, stays fatal on the first
  answer.
- **The OpenCode tamper gate compares against the worktree's creation commit**
  (#1825). The project-config tamper gate used to diff `opencode.json` and
  `.opencode/` against the merge-base with the live `origin/<default>` ref.
  That refused every OpenCode dispatch from a primary checkout on a branch
  with an unmerged config change, and a stage could move that shared ref to
  hide a committed tamper. The pipeline now records each worktree's creation
  commit in the worktree's own git admin directory, and the gate diffs against
  it. A damaged record, a failed `merge-base` or a failed `diff` refuses the
  dispatch instead of silently skipping the check. Worktrees created before
  this change fall back to the merge-base and say so on stderr.
- **The OpenCode plugin screens subtask commands and knows the experimental
  tool ids** (#1818). `command.execute.before` now screens the description and
  expanded prompt of a `type:"subtask"` part, which opencode sends for a
  subagent or `subtask: true` command; before, only text parts reached
  `hook sanitize-prompt`. The tool table covers `execute` and `plan_exit`
  (blocked) and `lsp` (through the read gates on its `filePath`), and drops
  `list`, which is a permission key and not a tool id.
- **OpenCode's per-run `steps` cap is measured, not assumed** (#1811). On
  1.18.30, from the step that reaches the cap, OpenCode appends a "maximum
  steps reached" nudge but still offers every tool, so a model that keeps
  calling tools never stops on its own.
  `TestOpenCodeIntegrationStepsCapIsNotAHardStop` shows this against the
  pinned binary with the stub provider's new `tools-forever` script, and shows
  that the stage turn budget (#1652) is what stops such a stage, classified
  `budget_exceeded` with its process group reaped. ADR-022 § 7 records the
  real semantics and the enforcement.

- **The SDK's eval and CLI spawn helpers survive a child that never reads
  stdin** (#2314). Writing the prompt to a child that had already exited
  raised an uncaught `EPIPE` instead of returning the child's exit code. The
  live-cell executor, the model runner and `runCliCommand` now handle the
  stdin error, and the exit code is reported as before.

- **`scripts/branch-merged-check.sh` recognises a branch folded into another
  pull request** (#2313). A branch merged into a batch branch and landed
  through that branch's squash merge has no PR of its own, so the checker kept
  it for ever. When no merged PR has the branch as its head, the checker now
  asks the forge which PRs contain the branch tip. It reports `SAFE-DELETE`
  only for a PR merged into the same base whose head contains the tip. Every
  lookup failure stays `KEEP`.

- **The OpenCode operator-install-risk flag stays with the manager** (#1802).
  The path of an operator's OpenCode config directory that may wait on
  OpenCode's own plugin install now reaches the manager's watchdog through the
  run root, not the run's environment. `nightgauge opencode config --json` no
  longer prints `NIGHTGAUGE_OPENCODE_OPERATOR_INSTALL_RISK` in its `env`, so
  that output again holds only isolation variables and
  `OPENCODE_CONFIG_CONTENT`. The opencode child never received it, and the
  watchdog arms exactly as before. The SDK still accepts the name from an
  older binary and never passes it to the child.

- **OpenCode refuses case variants of a denied path** (#1827). opencode's
  permission matcher is case-sensitive, so on macOS's default filesystem a
  stage could read `.ENV` or edit `OPENCODE.JSON` while matching no deny. The
  Nightgauge plugin now refuses a read, edit or write whose path matches the
  secret or project-config denies once letter case is ignored. ADR-022 and
  the skill portability guide now say the skills tree is read-only for the
  file tools only: a stage granted Bash can still change it.
- **The OpenCode tamper gate no longer runs the worktree's git hooks or
  fsmonitor** (#1826). Its git commands run in the orchestrator process, and
  a stage could set `core.fsmonitor` in the worktree to a command the next
  `git status` executed. They now override `core.fsmonitor` and
  `core.hooksPath` on the command line and skip the system git config.

- **A test run can no longer move, and lose, the developer's machine state**
  (#2311). A process with the real `HOME` and `NIGHTGAUGE_STATE_HOME` pointed
  at a temporary directory ran the machine-state migration into that directory,
  which the test then deleted. Legacy state in `~/.nightgauge` now never moves
  into a machine-state directory set by an override while the default one
  exists, or into one under the temporary directory when `~/.nightgauge` is
  not; `nightgauge doctor` reports why (NGD046), and the automatic run at CLI
  start only reports while an override is set. The legacy `machine-id` is
  compared with the default machine-state directory's too, and is saved as
  `machine-id.migrated-<UTC time>` before any move removes it. Every Go test
  package that overrides the machine-state directory now isolates `HOME`, a
  lint test enforces it, and the VS Code test setup isolates `HOME` and the
  machine-state directory. `scripts/ci-local.sh` fails, naming the paths, when
  a run changed `~/.nightgauge` or removed anything from the default
  machine-state directory; it only records, never restores or deletes.

- **`dev-install.sh --from-release` installs this host's VSIX** (#2309). It
  downloaded every VSIX of the latest release and installed whichever sorted
  first, which put the linux-x64 build on an arm64 Mac. It now maps
  `uname -s`/`uname -m` to the release target, downloads only that asset, and
  fails with the release's VSIX list on a host no release is built for.

- **`nightgauge doctor --fix` merges an append-only log that more than one
  checkout left behind instead of reporting a conflict** (#2307). When the main
  checkout and a linked worktree each had a legacy
  `.nightgauge/logs/github-api.jsonl`, both were planned as plain moves into
  the one clone logs directory. The second then met the first's file, and the
  migration stopped with a conflict after moving everything else. Such logs,
  pipeline history and the daemon log now merge as the union of their lines.
  Each file is also checked against its target again when it moves. Two
  different non-log files for one target still conflict, and nothing in the
  clone moves. The summary no longer says "nothing moved" after files moved,
  and findings an earlier remedy in the same `--fix` run already resolved are
  reported as resolved, not BLOCKED.
- **Syncing discovery state no longer makes a full clone shallow** (#2373).
  `scripts/discovery-state-sync.sh` and `scripts/discovery-state-publish.sh`
  fetched the `discovery-state` branch with `--depth 1`. Once the branch had a
  second commit, that recorded a shallow boundary, and git then reported the
  whole clone as shallow. The publication-boundary checker refuses to run in a
  shallow clone, so the local gate would have failed in every clone that
  synced. Both scripts now fetch the whole branch, which holds one small commit
  per run.

### Changed

- **Unread Maximum-profile settings are removed** (#2378).
  `pipeline.performance_mode` (its only key, `overrides.maximum`, had no
  reader), the `stall_kill_multiplier` and `disable_budget_ceiling` keys of the
  legacy `pipeline.supercharge` block, and the mode profiles' unread pipeline
  settings (a 10x stall window for `maximum` and `frontier`, and a budget
  switch for `maximum`) are gone from the schema, the code and the docs. The
  stall window is the same in every mode; the scheduler alone makes the budget
  ceiling observe-only under `maximum`, as before.
  [PERFORMANCE_MODES.md](docs/PERFORMANCE_MODES.md) says so.

- **The signed-in platform canary targets production** (#2401). The project
  keeps no hosted staging deployment, so `staging-platform-smoke.yml` had
  nothing to run against. It is now `platform-smoke.yml`, dispatched after
  each production deploy: `scripts/platform-smoke.sh` probes the public API
  the daemon uses as a dedicated test account, whose session token the
  maintainer provisions as the `PLATFORM_SMOKE_SESSION_TOKEN` secret, and
  still fails when the token is missing. `STAGING_SESSION_TOKEN` and
  `STAGING_PLATFORM_BASE_URL` are no longer read. Its mock-server suite,
  `scripts/test-platform-smoke.sh`, now runs in `ci-local.sh` (its header
  always said it did, #2404) on a port the kernel picks, so concurrent gates
  do not collide. See [PLATFORM_SMOKE.md](docs/PLATFORM_SMOKE.md).

- **A skill whose `allowed-tools` lists no tool is refused** (#2358).
  `nightgauge skill render` exits with an error that names the file, and the
  SDK and the extension fail the stage. Such a field used to read as absent,
  which gets the runner's default: the extension's default tools, or full
  access under Codex. A skill without the field still gets that default.
- **`claude-opus-5-5` defaults to `low` effort** (#2120), in both model
  registries. The default is provisional until the control-eval sweep confirms
  or reverts it. Explicit per-stage efforts and `model_routing.default_effort`
  still take precedence.
- **Release step 9a scans the JS bundles and records more than the engine
  count** (#2322). VirusTotal does not report every file it unpacks from a
  VSIX, so `dist/extension.cjs` and `dist/sdk-cli.cjs` are now submitted as
  files of their own, after asserting every target VSIX carries the same
  bytes. Each report records its detection count, its Code insights verdict
  and any community YARA rule names. A "Suspicious" verdict or a YARA match
  stops the release for an owner decision before publishing. The step also
  says how to submit a file the web uploader refuses for its size.

- **"Green" means every check on the PR, required or not** (workspace rule).
  The ruleset blocks a merge only on required checks, so a red optional check,
  such as an `npm audit` step, used to merge silently. The workspace-rules block
  in `AGENTS.md` and `docs/GIT_WORKFLOW.md` now say to read the whole check
  rollup before merging, and the latter no longer claims the ruleset blocks on
  every check.
- **`@anthropic-ai/sdk` 0.112.5 → 0.128.0 in the SDK, with the lockfile.**
  The root `overrides` floor (`^0.112.3`, set to clear advisories in #70) is
  raised to `^0.128.0`. Dependabot's #2301 changed only the SDK's
  `package.json`, and the override kept the locked 0.112.5, so its green
  checks never exercised 0.128.

## [0.5.1] - 2026-09-30

**0.5.1 is the first 0.5 build on the normal release channel.** 0.5.0 reached
the extension registries only as a preview, so this is the release most
extension users upgrade to from 0.4.x. **It moves your files, and you should
not downgrade afterwards.** The first `nightgauge` command on each clone moves
that clone's pipeline state, plans, retros and logs into the clone's git
directory. Machine state moves out of `~/.nightgauge` into the per-user state
directory (usage readings, OpenCode run state, machine logs and `machine-id`),
and on Linux `~/.nightgauge/config.yaml` moves to
`~/.config/nightgauge/config.yaml`. `nightgauge doctor --fix` moves anything
the automatic run left and reports conflicts instead of overwriting. Log
retention prunes session logs older than 30 days. **After upgrading, do not
run a 0.4.x binary or extension on the same machine**: it reads `machine-id`
from the old path and would register the machine as a new device. Every
location is listed in
[CONFIGURATION.md § Where Nightgauge keeps its data](https://github.com/nightgauge/nightgauge/blob/main/docs/CONFIGURATION.md#where-nightgauge-keeps-its-data).

### Changed

- **Every version publishes on the release channel** (#2305). The rule that
  sent odd 0.x minor versions to the extension registries as opt-in previews
  is removed: `scripts/marketplace-channel.sh` resolves every version to
  `release`, and the release procedure gains a step for choosing the version.
- **The registry listing shows the demo the repository README shows**
  (#2303). The extension README, which Open VSX and the Marketplace render as
  the listing page, now leads with the same 31-second demo, and a test keeps
  the two together and rejects a relative image path. The release procedure
  gains three numbered steps that were left to memory: a multi-engine scan of
  every VSIX before registry publish, the Homebrew cask merge, and a read of
  each listing page.

## [0.5.0] - 2026-09-30

**Upgrading from 0.4.x: this release moves your files, and you should not
downgrade afterwards.** Nightgauge now keeps only team config in your
repository (ADR-024). The first `nightgauge` command on each clone moves that
clone's pipeline state, plans, retros and logs into the clone's git directory.
Machine state moves out of `~/.nightgauge` into the per-user state directory
(usage readings, OpenCode run state, machine logs and `machine-id`), and on
Linux `~/.nightgauge/config.yaml` moves to `~/.config/nightgauge/config.yaml`.
`nightgauge doctor --fix` moves anything the automatic run left and reports
conflicts instead of overwriting. Log retention prunes session logs older
than 30 days. **After upgrading, do not run a 0.4.x binary on the same
machine** (including an older extension's bundled binary): it reads
`machine-id` from the old path and would register the machine as a new
device. Every location is listed in
[CONFIGURATION.md § Where Nightgauge keeps its data](https://github.com/nightgauge/nightgauge/blob/main/docs/CONFIGURATION.md#where-nightgauge-keeps-its-data).

### Added

- **`nightgauge doctor --fix` moves machine state out of `~/.nightgauge`
  once, keeping `machine-id`** (#2041, ADR-024 § 15). Plain
  `nightgauge doctor` reports each machine-state class still under
  `~/.nightgauge` (serve claims, `rate-limit.json`, the GitLab rate-limit
  files, `machine-id`, `telemetry-notice-v1`, `usage/`, OpenCode's run roots,
  evidence, last-dispatch record and endpoint slots, and the machine logs)
  with its target in the machine-state directory (`NGD044`); `--fix` moves
  them under `.migrate.lock` there and writes a `layout-version` marker, and
  a second run changes nothing. `machine-id` is moved byte for byte, ends mode
  0600 and is never regenerated, so the platform keeps seeing the same device;
  a differing copy at both locations is a conflict (`NGD045`, exit 3). A hint
  at both locations keeps the newer copy. While a daemon holds a serve lease
  the serve claims and the OpenCode run roots stay in place and are reported
  (exit 4); everything else still moves. The old OpenCode self-test records
  are deleted. The `tools/` OpenCode install is not moved. On Linux, a legacy
  `~/.nightgauge/config.yaml` moves to `~/.config/nightgauge/config.yaml` (mode
  0600 in a 0700 directory; two differing files are a conflict, never merged),
  and the loader's fallback that read it when the XDG file was absent is
  removed, in the binary and in the extension, whose machine-config readers
  now resolve through one resolver. On macOS `~/.nightgauge/config.yaml` stays
  the machine config. At runtime `machine-id` is now moved into the state
  directory on first use rather than copied, and a new id is no longer written
  to `~/.nightgauge`. Moves are confined to the old and new roots after symlink
  evaluation, a symlinked class is refused, and new directories are 0700. The
  first `nightgauge` command without the marker runs the same migration and
  never fails because of it.

- **`nightgauge doctor --fix` moves per-clone data to its new location once**
  (#2040, ADR-024 § 15). Plain `nightgauge doctor` reports each class still at
  an old location (pipeline state, plans, retros, logs, pipeline worktrees
  under `.nightgauge/worktrees/` or `.worktrees/`, and the old recall cache)
  with the exact target, as `housekeeping` (`NGD044`), so the exit status is
  unchanged. The `layout.migrate` remedy moves them under `.migrate.lock`:
  a rename on one filesystem, or a synced copy then a delete across
  filesystems, keeping modes; symlinks are recreated, never followed; new
  directories are 0700. It never overwrites a file: a file at both locations
  is reported with both paths (`NGD045`) and nothing moves (exit 3).
  Worktrees move with `git worktree move`, except one a run is in flight on,
  which is skipped and reported (exit 4). The old recall cache is deleted, not
  moved. A `layout-version` marker is written last, and a second pass reports
  `layout v1` and changes nothing. The first `nightgauge` command on a clone
  without the marker runs the same migration automatically before doing
  anything else (not `doctor`, `layout`, `version`, `help`, completion, hooks or
  `--dry-run`). It never fails or blocks that command: whatever it cannot move
  stays for `nightgauge doctor --fix`, and one stderr line says so.
- **Nightgauge logs are bounded by size and age** (#2029, ADR-024 § 11). Each
  log directory (the clone's `.nightgauge/logs/` and the machine state `logs/`)
  is held to 200 MB and 30 days by default, set by machine-tier
  `pipeline.logs.max_size_mb` and `pipeline.logs.max_age_days`. Retention runs
  at `nightgauge serve` start and daily while it runs, and at CLI start when the
  last prune is over a day old; `nightgauge logs prune` runs it on demand. It
  deletes whole regular files, oldest first, inside the resolved directory
  only, and never a live file, a file written in the last hour, or a file of a
  run that is not terminal. `nightgauge doctor` reports each directory's size
  and the caps, and flags a directory over its cap (`NGD043`).
  The GitHub request ledger is now written as one
  `github-api-YYYY-MM-DD.jsonl` segment per UTC day so retention can drop whole
  old days; only the current day's segment is kept as a live file, and a
  pre-segment `github-api.jsonl` is still read until retention ages it out.
  `nightgauge logs scan-failures`, `nightgauge api-usage` and doctor's ledger
  checks report a pruned range as absent rather than as an error.

- **`docs/DOCTOR.md` is the doctor reference** (#2100). It has one section per
  finding code (`NGD000`–`NGD042`, `NGD100`–`NGD111`) with its cause and
  remedies. Every finding's `docs` link points there. It also covers the guided
  repair session, `--fix`, `--dry-run`, `--only`, `--severity`, `--yes` and
  `--history`, the exit codes including 3 (conflict) and 4 (blocked), the VS Code
  Doctor panel, status bar item and Action Center cards, and the JSON v2 and fix
  report schemas. A test fails when a registered code has no section or a
  section names a code that does not exist. `docs/ADAPTER_DOCTOR.md` is removed:
  its adapter and binary material is in `docs/DOCTOR.md`, and the doctor
  passages in `docs/TROUBLESHOOTING.md` link there.

- **`nightgauge doctor` diagnoses GitHub identity and board failures down to
  the missing permission** (#2094). With a GitHub App configured, doctor reads
  the App's declared permissions and the installation's granted ones with the
  App's JWT and reports each gap under its own code: the App lacks a
  permission (NGD036, linking the App's permission settings), a permission is
  pending acceptance (NGD037, linking the installation's page), the
  installation is suspended (NGD038). A board that fails with "Could not
  resolve to a ProjectV2" is re-diagnosed as the identity being unable to see
  projects (NGD041), a wrong project number with the owner's projects listed
  (NGD040), or a deleted project (NGD042); GitHub's message stays in the
  evidence. A classic token missing a scope gets a `confirm` remedy that runs
  `gh auth refresh -h github.com -s <scope>` for the account doctor checked.
  `nightgauge doctor --only <code>` now works without `--fix` and re-runs only
  the checks owning that code, the "check again" step every manual remedy
  names. The cached installation token stores a hash of its permissions and is
  discarded when the installation's permissions change, so
  `github-app-token-*.json` never needs deleting by hand.

- **Plain `nightgauge doctor` on a terminal is a guided repair session**
  (#2095). While the checks run it shows live progress, then a summary by
  severity with blockers first and housekeeping collapsed to one line. It then
  walks each finding that has a remedy: `[f]ix`, `[s]kip`, `[d]etails`,
  `[o]pen`, `[a]ll safe` and `[q]uit`. A `confirm` remedy shows its preview
  and asks again before it applies. After each fix the view shows the verified
  result. A `manual` remedy lists numbered steps and waits on `[c]heck again`,
  which re-runs only that check. The session ends with a report of fixed,
  still present, skipped, not attempted and needs-you findings, and the exit
  code is the post-repair state. Ctrl-C stops between remedies, never during
  one. `[o]pen` opens only `https` links on the ADR-025 allowlist, passing
  the URL to the OS opener as a single argument. `doctor --fix` on a terminal
  now asks before each `confirm` remedy. With `--json`, the new
  `--no-interactive`, or no terminal, doctor never prompts or reads stdin, and
  its output is unchanged.

- **`nightgauge doctor --fix` applies remedies and verifies each one**
  (#2093). A closed Go verb registry executes the remedies doctor findings
  declare: `auto` remedies apply, `confirm` remedies only with `--yes`, and
  `manual` remedies print their steps. Each verb re-checks its precondition
  immediately before acting; if the world changed since the scan the remedy
  is `blocked` (exit 4) and nothing is done, and a conflict exits 3. After
  apply the owning check re-runs, and the outcome is `fixed` only when the
  finding is gone, otherwise `still-present` with the new evidence. The
  hygiene remedies run end to end: worktree sweep (only the finding's own
  worktree, honouring live runs), stash sweep (only the named stash), stranded
  branch delete (compare-and-delete at the scanned tip), WIP prune,
  orphaned-process terminate and serve-lease reclaim (SIGTERM to the single
  pid, re-verified as a nightgauge binary you own), plus compose cleanup,
  `outcome init`, survival sweep and the CLI rebuild. `--dry-run` prints every
  preview and changes nothing; `--only` and `--severity` narrow the pass. Each
  attempted remedy is appended to `<state dir>/doctor/fix-log.jsonl` (0600,
  redacted, no evidence values), and `nightgauge doctor --history` prints it.

- **The daemon exposes the doctor over IPC** (#2096). `doctor.run` scans every
  check and returns JSON v2, narrowed by `only`, `severity` and `adapters`,
  while `doctor.progress` notifications stream each check's start and outcome
  (finished, skipped or timed out) in check order. `doctor.applyRemedy` takes
  only a `(fingerprint, remedyId)` pair from the current scan: it re-runs the
  owning check first and answers `stale`, applying nothing, when the
  fingerprint is gone, and a `confirm` remedy needs `confirm: true`; `dryRun`
  previews without acting. `doctor.recheck` re-runs one check by check ID or
  finding code, and `doctor.history` reads the fix log. They drive the same
  remedy engine as `nightgauge doctor --fix`, over the daemon's existing
  socket.

- **Doctor findings are standing Action Center cards** (#2097). The attention
  sweep runs the doctor registry and raises one card per `blocker` or
  `warning` finding, keyed by its fingerprint; housekeeping and info raise
  none. The sweep reuses its last successful scan of a workspace for ten
  minutes, so a sweep every minute does not spend GitHub quota on the doctor
  each time. A card resolves when a later sweep no longer reports the finding, and
  a doctor scan that fails, or a check that times out or is skipped, leaves
  its cards in place. `auto` and `confirm` remedies are card options on the
  new `doctor.applyRemedy` verb, which takes only the fingerprint and remedy
  ID, re-runs the check first (a vanished finding is `stale`) and resolves the
  card only when the finding is verified gone; both card verbs re-run the check
  live and drop the cached scan, so a fixed card is not raised again. `manual` remedies are the
  card's steps, and only allowlisted links become the card's link. Every card
  offers `doctor.recheck`. Both verbs run from the CLI without a daemon. The
  `api-budget` producer and the board-reachability card of
  `stranded-ready-items` are removed: the doctor's `github_api_budget`,
  `board_population` and `project_mapping` checks report those conditions
  with one threshold each.

- **The VS Code Doctor panel and status bar health item replace the Adapter
  Doctor** (#2099). `Nightgauge: Run Doctor` opens a panel that runs
  `doctor.run`, shows each check's progress as it finishes, and renders one
  card per finding, grouped by severity, with its code, cause and evidence.
  Fix, Review & fix (a preview, then a confirmation), Open and Check again
  call the `doctor.*` IPC methods, and a card shows the verified outcome
  after a fix. Adapter health is the panel's `adapters` group, and the
  `nightgauge.adapterDoctor` command is removed. A status bar item reads
  `Nightgauge: ✓ healthy`, `N warnings` or `N blockers`, opens the panel on
  click, and rescans in the background at most every ten minutes.

- **One command opens a demo session, and CI fails when the demo drifts from
  the extension** (#2105, #2106, #2108, #2109, #2110). `npm run demo` in the
  extension package opens a VS Code window with a profile of its own, the demo
  daemon as its backend and a fresh demo workspace, and plays the reference
  scenario; the operator's own profile is never touched. `--wait-for-start`
  holds playback until a start file exists so a recorder can begin first, and
  the event log of two runs compares byte-for-byte. The daemon reads its
  scenario, speed, start file and event log from `NIGHTGAUGE_DEMO_*`
  environment variables, since a setting cannot carry arguments. The
  `vscode-host` tier now plays the scenario in a demo window, checking the
  seeded views, every pipeline stage in order and each dashboard tab step, and
  fails naming any IPC method the extension calls that the daemon does not
  answer.

- **VS Code shows a "Demo" badge and follows scenario UI steps in demo mode**
  (#2108). When the connected daemon's `ipc.ready` announces `demo: true`, the
  extension sets the `nightgauge.demoMode` context key and shows a "Demo"
  status bar badge for the life of the connection; no setting hides it. The
  demo daemon now emits `demo.uiStep` for a scenario's `ui` steps, and the
  extension runs only a fixed allowlist (open the dashboard, switch a
  dashboard tab, focus a Nightgauge view, expand the active issue); anything
  else, or any step while not in demo mode, is logged and dropped. In demo
  mode the platform SSE streams and agent heartbeat never start. The
  reference scenario switches through four dashboard tabs and expands the
  active issue.

- **The demo daemon plays scenarios on a deterministic clock** (#2106). A
  scenario JSON (`seed`, `state`, timed `steps`) passed with `--scenario`
  drives board moves, queue changes, attention items, history and pipeline
  events on a scenario clock; `--speed` scales delays without reordering, and
  `--clock` pins the start for a byte-identical replay. Seed timestamps are
  rebased to the scenario start so a demo always looks current. An invalid
  scenario exits non-zero naming the step and reason before `ipc.ready`. A
  fictional reference scenario ships in
  `packages/nightgauge-vscode/demo/scenarios/reference.json`.

- **A seeded demo workspace for the dashboard's file-backed tabs** (#2107).
  `packages/nightgauge-vscode/demo/workspace/` is a fictional Lanternworks
  workspace (run history, health trends, knowledge, pipeline state and a config
  with `platform.enabled: false`) for demo mode. The `vscode-host` tier now
  asserts that the Overview, Pipeline, Analytics and History tabs render rows
  from it. It ships in no package.

### Changed

- **Nightgauge now keeps only team config in your repository** (epic #2021,
  ADR-024). Pipeline state, plans, retros and logs live in the clone's git
  directory; caches, machine state, usage readings and pipeline worktrees live
  in per-user directories that follow each OS's conventions (with
  `NIGHTGAUGE_CACHE_HOME`, `NIGHTGAUGE_STATE_HOME` and `NIGHTGAUGE_RUNTIME_DIR`
  overrides); the daemon socket is in a private runtime directory; the license
  key is in the OS keychain (`nightgauge auth license set|status|clear`); and a
  plaintext token or license key in `.nightgauge/config.yaml` or
  `config.local.yaml` is refused. The first `nightgauge` command on each clone
  moves that clone's files to the new locations without failing your command;
  `nightgauge doctor --fix` moves whatever it left behind, and the machine
  state under `~/.nightgauge/`, and reports any conflict instead of
  overwriting. Log retention now prunes session logs older than 30 days (and
  caps each log directory at 200 MB). Every location, per OS, is listed in
  [CONFIGURATION.md § Where Nightgauge keeps its data](docs/CONFIGURATION.md#where-nightgauge-keeps-its-data)
  (#2045).
- **Claude usage readings, OpenCode run state and the machine logs live in the
  machine-state directory** (#2032, ADR-024 § 2). `usage/claude-rate-limits.json`,
  OpenCode's per-run roots, preserved failure evidence, last-dispatch record and
  published endpoint slots (`opencode/`), and the machine log directory
  (`logs/`) resolve under `NIGHTGAUGE_STATE_HOME`, then
  `$XDG_STATE_HOME/nightgauge`, then `~/.nightgauge/state` on macOS,
  `~/.local/state/nightgauge` on Linux and `%LOCALAPPDATA%\nightgauge\state` on
  Windows, instead of `~/.nightgauge`. Only the new location is read;
  `nightgauge doctor --fix` moves what an older build left. The extension's
  usage meter resolves the same directory in the same order. Run directories
  stay 0700, and a symlink planted as any of these directories is refused
  rather than written through. The OpenCode binary pin under
  `~/.nightgauge/tools/` is unchanged.
- **Each checkout keeps its own run control and runtime state in
  `<git-dir>/nightgauge-worktree/`** (#2037, ADR-024 § 7). `current-run.json`,
  `run-state.json`, batch and queue state, `serve.lock`, `go-backend.log`,
  `attention/`, `health/`, `focus.yaml`, performance mode, reports, the
  complexity model and the other runtime files move there. `nightgauge layout`
  reports the root as `checkout`, and `layout path|write|append checkout` read
  and write it. A linked worktree no longer shares these files with the main
  checkout, and appends to shared JSONL take `CLONE/.lock`.
- **`nightgauge layout write --no-clobber`** fails instead of replacing an
  existing file; repo-init's complexity-model seed uses it, so a model created
  while seeding ran is never overwritten.
- **The layout migration moves this data once (layout v2)**, including each
  linked worktree's old `.nightgauge/` (#2040). The automatic run at CLI start
  never fails your command (recorded as an ADR-024 § 15 amendment);
  `nightgauge doctor --fix` exits 3 on a conflict, including a conflict-only
  run, and 4 when blocked.
- **`.nightgauge/.gitignore` is deny-by-default (template v17)** (#2043): `/*`
  ignores everything except team config, `audit/` (not
  `scope-drift-stats.json`), `skill-smoke/`, `skill-evals/baseline.jsonl` and
  `model-evals/evidence/`. Knowledge is ignored unless `!/knowledge/` is added
  under Local additions. The tracked `.gitkeep` anchors are removed.

- **Run state, plans, retros and per-clone logs live in the git directory, not
  the working tree** (#2037, ADR-024 § 7). The pipeline, plans, retros and logs
  classes moved from `<repo>/.nightgauge/<class>` to
  `<git-common-dir>/nightgauge/<class>` (`.git/nightgauge/` in a normal clone),
  so `git add -A`, watchers, search indexes, linters and Docker build contexts
  no longer see them, and every linked worktree of a clone shares the main
  clone's data. The directory is created with mode 0700 (git's group mode in a
  `core.sharedRepository` clone), and a symlinked class directory is refused.
  Outside a git repository these commands fail with "not a git repository"
  instead of writing into the current directory. The new `nightgauge layout`
  command prints every resolved location as JSON, `nightgauge layout path`
  prints one, and `nightgauge layout write` / `append` store a file there
  (atomic, confined to the class directory); skills write stage contexts, plans
  and retros through it instead of by path. The VS Code extension resolves the
  same directory once per workspace folder, and neither it nor
  `nightgauge serve` creates `.nightgauge/pipeline`, `plans` or `logs`
  directories or `.gitkeep` files in the working tree any more. Existing
  in-tree files are not read; `nightgauge doctor --fix` moves them (#2040).
  The demo workspace (`npm run demo` and the VS Code host tier's demo window)
  is materialized as a git repository, with its per-clone seed data placed in
  the clone's directory by one shared helper, so the dashboard's file-backed
  tabs still show its runs.

- **Every Go caller resolves its per-clone directories through `internal/layout`
  (#2034, #2035).** The CLI (`cmd/nightgauge`) and the remaining internal
  packages (`ipc`, `state`, `execution`, `hooks`, `github`, `diagnostics`,
  `trace`, `telemetry` and others) no longer join `.nightgauge` and `pipeline`,
  `plans`, `retros` or `logs` by hand; they call `PipelineStateDir`,
  `PlansDir`, `RetrosDir` and `CloneLogsDir`. Nothing moves on disk: each
  class is still `<root>/.nightgauge/<class>`, and a relative root is made
  absolute first, so it names the same directory. Help and flag texts take the
  displayed path from the layout package, so the text is unchanged.
  The hooks' `sanitization.log` is now written mode 0600, and an existing
  0644 log is tightened on its next append.

- **Derived caches live in the user cache directory, not the working tree**
  (#2028). The BM25 recall index moves from
  `.nightgauge/knowledge/.recall-cache/` to
  `<cache home>/recall/<root-key>/index.jsonl`, where `<root-key>` is a hash
  of the canonical checkout root. The cache home is `NIGHTGAUGE_CACHE_HOME`,
  else `$XDG_CACHE_HOME/nightgauge` on every OS, else
  `~/.cache/nightgauge` (Linux), `~/Library/Caches/nightgauge` (macOS) or
  `%LOCALAPPDATA%\nightgauge\cache` (Windows). The resolver PR #2020 added for
  the GitHub ETag store is now `internal/layout.CacheHome`, and that store
  uses it too, so on Windows it moves under `nightgauge\cache` and a
  relative `NIGHTGAUGE_CACHE_HOME` now means "no cache directory". Cache
  directories are created 0700, no symlink is followed out of the cache home,
  and with no usable cache home the index is rebuilt in memory for the call
  and nothing is written. An old `.recall-cache/` in a checkout is no longer
  read and can be deleted; the layout migration (#2040) removes it.
- **Pipeline worktrees are created outside the working tree** (#2038). The Go
  manager now puts a run's worktree at `<worktree base>/<repo>-issue-<N>`,
  where the base is `pipeline.worktree_base` or, unset, the machine-state
  directory keyed per clone (`STATE/worktrees/<repo-key>`,
  [ADR-024](docs/decisions/024-data-and-state-layout.md) § 9), instead of
  `<repo>/.nightgauge/worktrees/`, which search, watchers, linters and
  `git add -A` all traversed. `pipeline.worktree_base` is now a machine- or
  local-tier key read by the Go binary: a relative value, a value in the
  committed `.nightgauge/config.yaml`, or one that resolves inside the working
  tree fails worktree creation with the file, line and fix. A worktree path
  that resolves, after symlink evaluation, anywhere but directly inside the
  base is refused. `nightgauge worktree base` prints the resolved base. The
  extension's `WorktreeManager` takes its base from there too and names its
  worktrees `<repo>-issue-<N>`, so both dispatch paths share one location and
  one name. The extension's `.worktrees` default and its `worktree_base`
  reading are gone. The issue-context, Knowledge view, architecture-plan and
  budget history readers also take the base from the binary. Worktrees already
  under `.nightgauge/worktrees/` or `.worktrees/` are not moved: they are found
  through `git worktree list` and used where they are until their run ends.
  Orphan cleanup in a shared base never removes a directory that is still
  another repository's worktree. This repository's committed
  `worktree_base: .worktrees` is removed.

- **`nightgauge doctor --fix --yes` restarts a stopped autonomous loop through
  the daemon** (#2090). A stopped `autonomous-loop` (`NGD029`) now offers a
  `confirm` restart that asks the daemon serving the workspace to start its
  scheduler. It uses the same `autonomous.start` call as `nightgauge
autonomous start` and the extension's Start button. The remedy re-reads the
  loop's state and the daemon just before acting and refuses if either
  changed. It then waits up to 30 seconds for the loop to scan and reports
  `fixed` only when `scheduled_automations` no longer reports it. With no
  daemon listening, the finding lists the manual start steps instead, so
  `--fix --yes` no longer reports the restart as `blocked` (exit 4). A stopped
  scheduled workflow is restarted by hand, since only GitHub's scheduler can
  start it.

- **`nightgauge doctor --adapters` reports each unusable adapter as a coded
  finding** (#2092). Adapter health is now the `adapters` check group: each
  adapter that is not usable is one warning coded by its cause (`NGD100`–`NGD111`),
  with a remedy naming the install command, the login command or the API-key
  variable to set. A key is reported only as present or absent, never by
  value. A refused `opencode.binary` pin or an invalid machine-tier `opencode:`
  block now reports its own cause instead of "opencode CLI not found on PATH"
  (#1741). Requested adapters are probed concurrently, and cap recovery reads
  the adapter findings with unchanged behavior.

- **Doctor's GitHub, config and credential checks emit coded findings**
  (#2091). `binary`, `skills`, `gh`, `github_auth`, `api_user`, `scopes`,
  `rate_limit`, `github_identity`, `github_api_budget`, `config`, `project`,
  `project_mapping`, `board_population`, `ai_adapter`,
  `ledger_daemon_coverage`, `tracked_secrets` and `ci_machine_credentials` now
  report ADR-025 findings with causes, redacted evidence and declared
  remedies. A missing repository config, a missing binary and a failed or
  empty board read are now blockers (exit 2), as are a committed credential
  and a machine-file credential on a CI host; the GitHub identity is reported
  as an info finding. Missing config or project offers a confirm
  `nightgauge repo-init` remedy, a stale binary offers `make build-cli` inside
  the source checkout, and credential findings carry only redacted prefixes
  and key names with manual rotation and history-removal steps. New codes:
  `NGD034` (`read:org` missing) and `NGD035` (App commit identity unset).

- **`nightgauge doctor` reports each leaked object and learning gap as its own
  finding, with a declared fix** (#2089, #2090). Leaked worktrees, compose
  orphans, stranded branches, pipeline stashes, preserved WIP refs, orphaned
  processes and the serve lease now emit one finding per worktree, branch,
  stash, ref or pid, each with a stable fingerprint and a remedy: `worktree
sweep` and `stash sweep` for provably merged state are `auto`; branch delete,
  `wip prune`, process terminate, compose cleanup and serve-lease reclaim are
  `confirm`; anything that cannot be proven safe (for example a branch with
  unique commits and no merged PR, now also reported) is `manual` and says
  why. Scheduled automations report never-ran (`NGD030`), stopped (`NGD029`)
  and unverifiable (`NGD031`) separately; `nightgauge doctor automation pause
<id>` records an intentional pause, which reports the stopped automation as
  `info` until `resume`. A missing complexity model is an `info` finding
  (`NGD033`) offering `outcome init`, and the survival and calibration gaps
  say which command explains them. Remedies are declared data; the engine
  that applies them is separate work.
- **`nightgauge doctor` reports coded findings from a check registry, and
  `--json` is schema v2** (#2088). Every check is registered and runs in a
  bounded parallel pool with its own deadline (10s by default); a check that
  cannot finish reports `NGD000` as a warning instead of hanging the command,
  and a check whose dependency failed is reported as skipped rather than
  passing. `--json` now emits `v: 2` with `findings[]` (code, severity, title,
  cause, redacted evidence, fingerprint, remedies) and a per-severity
  `summary`; the `checks` map is gone. `healthy`, `exit_code`,
  `failed_checks`, `errors`, `warnings` and `install_instructions` are derived
  from the findings with unchanged meaning, so skills' preflight is unaffected.
  The human output groups findings by severity with a text label on each, now
  shows `github_identity`, `project_mapping` and `board_population`, and emits
  no color under `NO_COLOR`, `TERM=dumb` or a non-terminal. Housekeeping
  findings (leaked worktrees, stashes, stranded branches, orphaned processes
  and compose projects) and informational ones (survival and corpus checks) no
  longer turn the status "degraded" or the exit code to 1.

- **Extension-only logs move to `ExtensionContext.logUri`, out of the
  workspace** (#2030). The extension's own diagnostic lines — its "Nightgauge"
  output channel (lifecycle, config resolution, board sync, gate results,
  auto-cleanup) and its raw IPC transport log (`ipc-client.log`) — write under
  VS Code's per-extension `logUri` directory now, which VS Code rotates with
  its own session lifecycle and exposes through "Open Extension Logs Folder".
  Neither is consumed by a Go reader, so per
  [ADR-024](docs/decisions/024-data-and-state-layout.md) § 2 they no longer
  land under the workspace's `.nightgauge/logs/`. Per-issue pipeline session
  logs and the sanitization log are unaffected: a Go reader
  (`nightgauge logs scan-failures`, `internal/hooks`) still consumes them, so
  they stay under `cloneLogsDir(root)` via the one shared helper.

### Added

- **Demo daemon for scripted recordings** (#2105). The #2103 IPC stub
  (`packages/nightgauge-vscode/demo/ipc-stub.cjs`) now answers the extension's
  IPC methods from an in-memory, fictional workspace: board items by status,
  queue, attention, active run, run history, knowledge and platform
  runs/cost/trends. Its `ipc.ready` carries `demo: true`, it refuses
  `pipeline.abort` and never emits `pipeline.runStage`, answers unknown methods
  empty with a log line, and opens no network connection, spawns no process and
  reads no credential. Point `nightgauge.backend.binaryPath` at it; pass
  `--scenario <file>` to seed a different state. Ships in no package.

- **A logging IPC stub and an inventory of the IPC methods the extension
  calls** (#2103). `packages/nightgauge-vscode/demo/ipc-stub.cjs` stands in
  for `nightgauge serve`: it announces the current protocol version, answers
  every request with `null` and logs it, with no network, process or
  credential access. The VS Code host smoke tier now runs against it through
  `nightgauge.backend.binaryPath`, opens every tree view and dashboard tab,
  and fails on an error notification. `npm run -w nightgauge-vscode
demo:inventory` regenerates the committed `demo/ipc-inventory.json`, the
  starting point for demo mode's scripted backend.

- **The GitHub API ledger records which identity spent each request.** Each
  record carries `identity` (`app:<slug>`, `user:<login>` or `unknown`), taken
  from the credential's owner and never from the token. `nightgauge api-usage`
  prints a "By identity" section and accepts `--identity <x>`; the `doctor`
  budget finding and `api-usage --budget` name the identity whose bucket is
  lowest. Ledger files written before this read as `unknown`. (#2087)

- **Claude Sonnet 5.5 now serves the `sonnet` band.** `claude-sonnet-5-5` is
  registered ($2/$10 per MTok, 1M context, 128K output, `low`–`max` effort,
  default `high`) and every stage routed to `sonnet`, on the Claude CLI and
  the API alike, now runs it. `claude-sonnet-5` is deprecated with
  `claude-sonnet-5-5` as its replacement and stays pinnable by id. Thinking is
  adaptive and on by default; it can be turned off only at `high` effort or
  below. The live judge's default model is now `claude-sonnet-5-5`. Through the
  OpenCode adapter, `anthropic/claude-sonnet-5-5` is refused until OpenCode's
  bundled catalog lists it; pin `anthropic/claude-sonnet-5` there meanwhile.

- **`NIGHTGAUGE_SKILLS_ROOT` and a `skills` doctor check** (#2220). A
  Go-direct or OpenCode run outside the core repository failed in seconds with
  `SKILL.md not found for stage "issue-pickup"` unless the binary sat beside a
  `skills/` tree. `NIGHTGAUGE_SKILLS_ROOT` now names a skills tree explicitly,
  searched after the workspace's own `skills/` and before the
  `<prefix>/bin/nightgauge` + `<prefix>/skills/` layout. The not-found error
  lists every root searched and names both fixes, and `nightgauge doctor`
  warns, with the roots searched, when the running binary cannot locate every
  stage's `SKILL.md`.

- **Merge-queue-aware merges** (#2214). When a PR's base branch requires
  GitHub's merge queue, the deterministic pr-merge stage enqueues it with
  `enqueuePullRequest` and waits for the queue's outcome instead of punting to
  the LLM skill after a short eventual-consistency window. A merged PR reports
  `merged`; a PR the queue removes fails the stage with
  `merge-queue-failed: …` naming the failing merge-group checks, and never
  falls back to the skill. The wait is `pipeline.merge_queue.wait_timeout`
  (default `90m`). `nightgauge pr merge`, `forge pr merge`, the IPC `pr.merge`
  method and epic merges enqueue and wait the same way rather than failing on
  GitHub's direct-merge rejection. Branches without a queue are unchanged.
  The `pr-stage merge` verb's default `--timeout` now covers the queue wait
  (`wait_timeout` + 10m) instead of cutting it short at 20 minutes.

- **Pipeline-created PRs are stamped** (#1479). Every PR/MR the pipeline opens
  ends with `<!-- nightgauge:pipeline stage=pr-create issue=N run=<id> -->`
  (deterministic `RenderBody` and the pr-create skill's `PR_BODY` alike), and
  the GitHub and GitLab `CreatePR` adapters apply a `pipeline:created` label to
  any body carrying that footer, creating the label on first use. The format
  and its stability contract are in `docs/PR_CREATE_STAGE.md` § Pipeline stamp.

### Changed

- **Workspace rule: batch merges, never serialize them.** Related or small
  changes go in one PR with a `Closes #N` per issue, and every green PR goes
  into the merge queue rather than being hand-merged one after another.

- **The planning exploration budget no longer refuses knowledge-base reads**
  (#2193). The OpenCode adapter hands the plugin the workspace's
  `.nightgauge/knowledge` directory (`NIGHTGAUGE_OPENCODE_KNOWLEDGE_DIR`), and
  reads under it, or under any `.nightgauge/knowledge/` directory, are exempt,
  so feature-planning's knowledge-base phase can read the main checkout's PRD
  and decisions from a pipeline worktree.

- **`--owner`/`--repo` no longer default to `nightgauge`** (#2198). Every
  verb that targets a GitHub repository now resolves them as: explicit flag,
  then `.nightgauge/config.yaml`, then the current checkout's `origin`
  remote, else it fails with an error naming the missing flag. Previously,
  onboarding verbs such as `label ensure` run before `config.yaml` existed
  silently targeted `nightgauge/nightgauge`. `queue add --repo` now also
  accepts a bare repository name, and the `repo` verbs no longer require
  `--repo` when it can be resolved.
- **Required checks run on `merge_group`, so `main` can use a merge queue.**
  Every workflow that produces a required status check on `main` now also
  triggers on `merge_group` and reports its context on the queue's
  `gh-readonly-queue/main/*` commit. `ci.yml`'s change-class gate and
  `adapter-canary.yml` diff `merge_group.base_sha` against the group commit,
  and a new `merge_group`-only `cla-merge-queue.yml` reports the `cla` context
  there without permissions, secrets or a checkout. The ruleset is unchanged;
  see `docs/GIT_WORKFLOW.md` § Merge queue readiness. The pipeline's own merge
  path must enqueue before the queue is enabled (#2214).

- **Dependabot PRs merge on green** (workspace rule). The workspace-rules block
  in `AGENTS.md` and `docs/GIT_WORKFLOW.md` now say it outright: a green
  Dependabot pull request is merged like any other, without waiting for a human
  review, and a red one is fixed like any failing change.

- **The planning exploration budget counts shell exploration by default**
  (#2190). On a budgeted feature-planning stage a `bash` call now counts
  unless it clearly writes (a redirect to a file, `tee`, `mkdir`, `cp`, `mv`,
  a heredoc into a file) or only prints phase markers (`echo`, `printf`,
  `cd`, `true`); command substitution, loops, `jq` and `python -c` count.
  Only `skills/_shared/`, `_includes/`, `*feature-planning/` and the
  worktree's `.nightgauge/` are exempt, so skill sources under exploration
  in the core repository count.

- **The feature-planning exploration budget is enforced on OpenCode** (#2188).
  On a local/self-hosted endpoint the Nightgauge OpenCode plugin counts
  feature-planning's exploration calls (`read`, `grep`, `glob`, `list`, and
  read-only `bash` such as `ls`, `cat`, `rg`, `find`, `sed -n`) and, past the
  budget, refuses more with an error telling the model to write the plan.
  Reads of skill files and `.nightgauge/` context are not counted; writes and
  edits are never refused. The budget is 12 by default and set with
  `opencode.tool_output.planning_exploration_budget` (`0` turns it off).

- **Feature-planning's exploration is bounded on slow local models** (#2186).
  A dispatch on a self-hosted/local OpenCode endpoint now prefers the stage's
  compact profile even when the full render fits, because prefill cost
  matters more than window fit there. The context-budget log line and the
  stage-start trace (`skill_profile_reason`: `local_endpoint` or `window`)
  record why. feature-planning's instructions set an exploration budget of 12
  reads: batch discovery into one `grep`/listing pass, read whole ranges once,
  and write the plan when the budget is spent.

- **Stage context is bounded by what the stage needs, not by the model's
  restraint** (#2178). In #1659 leg 1 run 11, 74% of an OpenCode
  feature-planning stage's context was tool output. Four changes:
  - **Skill includes are supplied, not read.** A full stage render now
    appends, once, every skill `_includes/` file a phase says to read now, and
    points those directives at the appended copy. Includes are taken in
    directive order up to 64 KB (`skillrender.DefaultIncludeBudget`); the rest,
    and every include a phase reads only when needed, stay reads. This applies
    to every adapter, so claude-headless benefits too. The compact profile is
    unchanged, and so is `SKILL.md` on disk for interactive hosts.
  - **Tighter tool-output bounds on a declared endpoint.** OpenCode's own
    `tool_output` cut drops from 1000 lines / 32 KB to 400 lines / 8 KB for a
    stage on a declared (local) endpoint; hosted models keep the old bounds.
    A `read` is capped at 400 lines on a declared endpoint and 2000 hosted.
    The Nightgauge plugin gives a read with no limit, or a larger one, the cap,
    and OpenCode's read then reports the offset to continue from.
    `opencode.tool_output` (`max_lines`, `max_bytes`, `read_max_lines`, and
    `stages.<stage>` overrides) sets both on the machine tier.
  - **The `task` tool is no longer offered to an OpenCode stage.** `gates.js`
    refuses every task call (#1748), so the permission map now denies it
    whatever the skill grants, and OpenCode drops it from the tool list. A
    granted task also made OpenCode's truncation notice tell the model to
    delegate to it.
  - **A claude-headless stage records its peak context.** The Claude
    stream parser now records the largest single turn's prompt, as the
    OpenCode parser already did, so the stage record's
    `peak_step_input_tokens` covers both adapters.

### Removed

- **The doctor's legacy per-check result rows** (#2098). Every doctor check
  now reports only ADR-025 findings, so the adapter that wrapped pre-registry
  `ok`/`detail`/`error` rows into findings is gone. `nightgauge doctor --json`
  (schema `v: 2`) is unchanged: those rows were never part of it.

- **The remote command poller and its executor** (#2113). `nightgauge serve`
  polled `GET /v1/commands/pending` every five seconds and dispatched results
  to handlers for `pipeline.run`, `pipeline.cancel`, `pipeline.status` and
  `config.reload`. The hosted service never served that route and never emits
  those command types; agent commands arrive only on the stream
  `GET /v1/agents/{agentId}/commands`, which is unchanged. Removed: the poller,
  the `/v1/commands/{id}/ack` call, the `internal/executor` package, the
  `remote.getCommandHistory` and `remote.getPollingStatus` IPC methods, the
  extension's remote-command status bar item, and the `remote_commands` and
  `remote.notifyOnPipelineRun` config keys.

### Fixed

- **`scripts/ci-local.sh` runs the OpenCode integration suite** that `ci.yml`
  runs. Both call `scripts/opencode-integration.sh`, which installs the
  manifest's `max_tested` pin. Before this the local gate never compiled the
  `opencode_integration` tag, so a moved run root failed only in CI.
- The retro engine imported a `batch_state_parser` module that was never
  committed, so it could not run; the parser is added with tests (#2296).
- `scripts/analyze-model-routing.ts` type-checks again, pricing from the
  registry-derived rates and covering the fable tier (#2297).
- The retro session-log test fixture was gitignored and never committed; it is
  tracked now, and the retro pytest suite and the model-routing typecheck run
  in `ci-local.sh` and `ci.yml` (#2298).

- **A doctor check that crashes names the crash in the human report**
  (#2098). The `NGD000` finding for a check that panicked carries the panic
  under `detail`, and the terminal renderer hid every `detail` evidence line
  to avoid repeating the legacy rows. It now prints it.

- **The Pipeline tree shows a run already in flight when the extension
  connects** (#2105). Run state arrived only as `pipeline.stateChanged`
  events, and the first IPC call of activation starts the daemon before the
  state relay listens, so the tree read "No issue active" over a running
  pipeline until its next stage change. Once the tree is wired the extension
  asks the daemon's run registry (`pipeline.runningSummary`) and shows the one
  run in flight. A snapshot for a different issue now also resets the tree's
  stages, so the previous issue's running stage no longer keeps its spinner.

- **Demo mode's Runs, Cost and Trends tabs show the demo daemon's data**
  (#2105). The dashboard's session-token precheck turned them into "sign in"
  because the demo profile holds no token by design. It now passes while a
  daemon that announced `demo: true` is connected (ADR-026 section 6, amended),
  so these tabs, and Health and Compliance behind the same gate, reach the
  daemon's answers. Without demo mode a missing token blocks exactly as before.
  The demo seeds a week of trend rows in percent, the units the Trends tab plots.

- **`npm run demo` opens with its history inside the Audit Trail's default
  range** (#2285). The demo workspace is dated January 2026 and the tab opens
  on the last seven days, so it read "No Local Events". The session's copy is
  now re-dated to the launch with the helper the demo daemon rebases scenario
  state with: every event keeps its order and spacing, and run history files
  are renamed to their new days.

- **The dashboard's board summary no longer sticks at zero after an early
  open** (#2287). A board refresh that ran before the project config resolved,
  for example while the workspace root was still being set, read no board and
  recorded it as 0 Ready / 0 In Progress / 0 In Review / 0 Done. Nothing read it
  again until a manual refresh. The summary now stays loading and reads the real
  counts as soon as the config resolves. A config that names no project shows
  as not configured rather than as an empty board.

- **The demo run shows its stages' phase progress** (#2289). The reference
  scenario reported phases under invented names that no stage's phase registry
  knows, so every completed stage read "phases not reported (N)". It now
  reports each stage's registry phases by name, in order, so the Pipeline tree
  shows `N/N phases`. A test fails when a scenario phase drifts from the
  registry.

- **The Audit Trail tab shows local run history when `platform.enabled` is
  false** (#2107). It showed "No Access" to every user without a platform
  session, and with a stored session it still called the platform. With the
  platform off it now reads only the local telemetry, labelled as such and
  without a Retry button, and every read picks up runs recorded since the tab
  first loaded.

- **The demo workspace populates the Audit Trail and Discovery tabs** (#2107):
  fictional release-watch, continuous-improvement and backlog files, and the
  demo daemon answers `knowledge.relatedToIssue` for the Knowledge tree's
  related-decisions section.

- **The dashboard's first refresh shows the health widget from the history it
  just loaded** (#2274). Refresh computed the health widget and cost summary
  alongside the history load, so they read the history from before it and
  the Overview showed "Run your first pipeline" beside populated history until
  a second refresh. They now wait for the load, and a background history load
  recomputes them before it re-renders. An index rebuild also no longer reads
  a JSONL listing cached for up to five seconds from before the files changed.

- **`docs/GO_BINARY.md` documents the doctor adapter row's `warnings`,
  `notes` and `opencode` fields** (#2111), the exit-code rule (a usable
  adapter's warnings alone exit 1) and the current OpenCode refusals.

- **OpenCode refusals and docs match what the adapter does** (#2111). A refusal
  that says where to set an `opencode:` key names the machine-tier config file
  as resolved on that machine (`NIGHTGAUGE_CONFIG_HOME`, then
  `XDG_CONFIG_HOME`, then the platform default), not a hardcoded
  `~/.nightgauge/config.yaml`. The `inherit_user_config` notice and the doctor
  name the exact files OpenCode loads from your config directory. An unquoted
  numeric timeout is documented as what it is, a "missing unit" error that
  fails the whole `opencode:` block, not a nanosecond value. The docs state
  that `OPENCODE_API_KEY` is always withheld, so a paid `opencode/` or
  `opencode-go/` model fails provider authentication after spawn. The
  permission-rejected remediation and ADR-022's `--pure`, `RunOptions` and
  permission-map statements are corrected.

- **A sanitization warning no longer creates `.nightgauge/logs/` in whatever
  directory the command ran from.** The Bash gate's warn-mode log resolves the
  hook's cwd to the main checkout and writes to that clone's logs directory,
  the file the extension's firewall view reads. A command run from a
  subdirectory used to leave a stray `sanitization.log` inside the source tree,
  where the Go test guard for `.nightgauge/` writes then failed the package.

- **Every dispatched run now works in its own linked worktree, fast-tracked or
  not (#2258).** A run with no Go-side adapter, such as a trivial or
  docs-only fast-track route driven over IPC, used to dispatch every stage in
  the operator's primary checkout. The scheduler now provisions the run's
  worktree before the first stage and dispatches each stage there. If the
  worktree cannot be created, the run is refused instead of falling back to
  the primary checkout.

- **`nightgauge git branch-cleanup` deletes on merged content, not on issue
  state** (#2259). A branch, local or origin-only, is deleted only when the
  same proof as `scripts/branch-merged-check.sh` holds: its tip is an ancestor
  of the default branch, its own files are identical there, or a merged PR's
  head is (or has as a parent) the branch tip. A closed issue no longer
  authorizes deleting unmerged work. Branches that fail the proof, are held
  by a worktree, back an open PR, or are epic branches of an open issue are
  kept and reported with a reason (`action: "kept"`, plus a `verdict` field).
  Each half is deleted only while it still points at the judged SHA (origin via
  `--force-with-lease`), so a push landing after the judgment keeps the branch.

- **An auto-recovery commit can no longer land on the default branch or sweep
  in an operator's uncommitted edits (#1907).** The uncommitted-work rescue
  now refuses the repository's primary checkout, a detached `HEAD`, and the
  default branch, and names the dirty paths it left untouched. A run that
  failed before getting its own worktree used to fall back to the operator's
  checkout, commit their unrelated changes onto `main`, and rely on branch
  protection to stop the push.

- **One issue, one branch, across dispatches** (#1901). The branch slug and
  the knowledge-directory slug now come from one function with one 50-character
  bound (`internal/issueslug`); the branch keeps only its extra rule of dropping
  a leading copy of the issue's own number. Punctuation now separates words in
  branch names (`fix(outcome)` gives `fix-outcome`, not `fixoutcome`), matching
  the knowledge directory. A re-dispatch that finds an existing local or origin
  branch for the same issue under another name continues on it instead of
  creating a second one, and refuses with the branch names when an issue
  already has several. The shipped-run cleanup now observes which copies exist
  before judging and deleting, judges origin's copy when the local ref is
  already gone, and logs what happened: it no longer reports a deleted or
  already-absent branch as "NOT removed locally" or as "the only copy".

- **`nightgauge run` now writes `.nightgauge/pipeline/run-state.json`, so an
  interrupted run resumes instead of restarting** (#1964). The orchestrator
  records the run as `running` when its stage loop starts, updates
  `current_stage` and `resume_from_stage` on every stage it enters, marks it
  `completed` on success, `paused` when the run is cancelled (including
  SIGTERM/SIGINT), and `aborted` on failure. Re-invoking a paused run, or one
  whose process died without recording a stop, resumes the same run and
  re-enters at the recorded stage rather than at `issue-pickup`. `nightgauge run
state` now defaults to the main checkout's record, so it reports the same
  state from a run's worktree.

- **Sonnet 5 stages are priced at $2/$10 per MTok, not $3/$15.** The
  announced Sonnet 5 price increase was cancelled, so the registry's $3/$15
  card (with its cache pools) overstated every Sonnet 5 stage's cost by half.
  Sonnet 5 now carries the standard $2 input, $10 output, $2.50 5-minute cache
  write, $4 1-hour cache write and $0.20 cache read rates.

- **A stage can no longer escape its stage budget or cost cap** (#2016). A
  stdout line over 1 MiB, such as a huge tool output, stopped the Claude,
  Codex, Gemini, Grok and Copilot readers for the rest of the stage, so no
  further turns or tokens were counted; every adapter now drops the oversized
  line and keeps reading, as OpenCode already did. A stamped
  `stage_budget_exceeded:` or `[cost-cap-exceeded]` stop now classifies as
  `budget_exceeded` even when stderr also carries a retryable signature
  (`overloaded`, an API connection error, or an `AI_APICallError` connection
  line), instead of being retried as a transient fault.

- **`TokenEfficiencyAnalyzer` no longer books low context-window utilization
  as waste, and adds a near-window pattern** (#2017). #1653 fed
  `context_window_utilization` into the analyzer for the first time, but it
  only flagged utilization below `contextUtilizationMinimum` (default 0.3) as
  `wastedTokens`. Most OpenCode stages on hosted windows sit far below 0.3 by
  design (12k of a 131k window is 0.09), so a correctly small prompt against a
  large window was booking ~91% of its input as waste and dragging down
  `overallEfficiencyScore`. Low utilization is now informational only — zero
  `wastedTokens` / `estimatedSavingsUsd` — and a new near-window pattern flags
  a stage group whose _median_ utilization is at or above
  `contextNearWindowThreshold` (default 0.8), naming the stage and model
  running close to its context limit.

- **Rendered skills and the knowledge base are reachable from pipeline
  worktrees** (#2191, #2194). Under OpenCode the external-directory gate
  refused reads of `skills/_shared/…` that a rendered skill points at, and in
  a consumer repository the whole skills tree (the bundle beside the binary)
  was out of reach. The permission map now grants the skills tree the render
  resolved (workspace, `NIGHTGAUGE_SKILLS_ROOT` or bundle) read-only. The
  knowledge base is now one directory per run, the main checkout's
  `.nightgauge/knowledge`: every `knowledge` verb resolves to it from a
  worktree, `knowledge scaffold --json` reports absolute paths, stages get it
  as `NIGHTGAUGE_KNOWLEDGE_DIR`, OpenCode allows it for read and write, and
  the Claude adapters add it with `--add-dir`. PRD, decisions and lessons
  written during a run no longer vanish with the worktree.

- **CI runs the adapter-canary regression suite** (#2229). It ran only in
  `scripts/ci-local.sh`, so a workflow change could break it with no CI signal.

- **`scripts/ci-local.sh` passes in a fresh worktree** (#2228). The VSCode
  test-tree typecheck resolved `@nightgauge/sdk` from a `dist/` that only an
  earlier build had left behind, so a fresh `git worktree` failed with TS2307;
  the gate now builds the SDK first, as `ci.yml` does. The adapter-canary suite
  still asserted the pre-merge-queue `adapter-canary.yml` (a literal
  `pull_request.base.sha` in the decide script, `pull_request && 'pinned'`);
  it now reads the step's `BASE_SHA` env and also pins the `merge_group`
  branch. That suite runs in no CI workflow, which is why only the local gate
  saw it.

- **The workspace merge rule names `nightgauge pr merge N`** (#2225). On core
  `main`, `gh pr merge --squash` cannot join the merge queue because auto-merge
  is disabled; `nightgauge pr merge` enqueues and waits (#2214).

- **Docs: a `git worktree` build gets no VCS stamp** (#2224). `dev+<rev>`
  (#2201) appears only for builds in a regular clone. ADAPTER_DOCTOR.md shows
  the `-ldflags "-X main.version=..."` form for worktree builds.

- **`doctor` honours `autonomous.enabled_repos` for the autonomous-loop cadence**
  (#2218). A machine-wide autonomous block limited to other repositories no
  longer makes every repo on the machine warn that the loop "never ran".

- **The OpenCode install-risk stage-cap test survives a heavily loaded machine**
  (#2212). `TestOpenCodeOperatorInstallRiskBoundByRemainingStageContext`
  asserted a 7-second ceiling against a 10-second watchdog, and setup alone
  took 12 s while a local model server and other gates shared the machine.
  It now uses a 60-second watchdog and a 30-second ceiling, so it still tells
  the stage cap from the watchdog and still finishes in about 4 s.

- **The decisions index matches `docs/decisions/`** (#1475, #1476). ADR-005,
  the workspace knowledge graph contract that `internal/graph` and
  `internal/capabilities` cite by decision number, now exists as
  `docs/decisions/005-workspace-knowledge-graph.md`. The Active Decisions
  table drops rows 001 and 012–014, which had no file, corrects row 002, and
  adds 003, 005, 006 and 009–011. `scripts/check-decisions-index.sh` fails
  lint when the table and the directory disagree.
- **`doctor` no longer reports core's own automations in consumer repos**
  (#2199). The built-in cadence entries are scoped: `release-workflow` only
  when the workspace repo is `nightgauge/nightgauge`, `autonomous-loop` only
  where autonomous mode is configured or has run. A repo with neither and no
  `automations.cadence` reports `scheduled_automations` as "none registered".
- **`doctor` `orphaned_processes` is scoped to this workspace** (#2200).
  nightgauge processes whose cwd and `--workdir`/`--workspace` flags all
  resolve outside this repo and its worktrees are counted as "in other
  workspaces" and are never reported or given terminate advice. An unclaimed
  process with live child processes (for example a `nohup`'d `nightgauge run`
  driving an adapter) counts as working, not orphaned.
- **`doctor` no longer calls an unversioned build "stale"** (#2201). A `dev`
  build is reported as "unversioned build (cannot compare)" at info level, and
  `NIGHTGAUGE_BINARY_ISOLATED=1` declares a deliberately isolated binary. A
  plain `go build` now reports `dev+<vcs revision>` from `nightgauge version`.
- **A fresh clone passes `doctor`'s `complexity_model` check** (#2202). The
  model is per-checkout learned state and stays gitignored; its deterministic
  baseline is installed on first use, so absence is reported, not warned.
- **`doctor`'s `config` row names the loaded files and warns without a
  repository config** (#2205), with a `/nightgauge:repo-init` remedy, instead
  of passing on built-in defaults or a user-global file.
- **`setup scaffold-tooling --select ci` builds the workflow from the
  repository instead of a fixed template** (#2206). It emits one
  `npm run <script>` step per gate script that `package.json` defines
  (`typecheck`, `lint`, `test`, `build`) with no appended arguments, so
  `typecheck` now runs and `npm test -- --run` is gone; the JSON output lists
  them in `ci_steps`. Every `uses:` ref is pinned to a full commit SHA with the
  tag in a comment, so organizations enforcing SHA pinning no longer reject the
  workflow with `startup_failure`. A new `--runs-on` flag sets the runner
  (default `ubuntu-latest`), and the verb reads the repository's Actions
  policy when the token allows and warns when it would reject the workflow.

- **A self-hosted `ci.yml` warns that the repository needs runner-group
  access** (#2209). Without it the job stays queued with no error.
- **The stall watchdog no longer stops a slow local model mid-reply**
  (#2184). OpenCode never writes a streaming delta to its session database
  and prints a part only when it completes, so the #2176 watchdog read a
  model slowly writing a long reasoning block as a dead request (#1659 leg 1
  run 13: about 1 token/s at 86k context, stopped after 20 minutes). The
  plugin now touches a heartbeat beside `opencode.db` on every part delta or
  update, and the watchdog counts it as progress. A request that streams
  nothing is still stopped.

- **An OpenCode stage no longer ends silently when its context compacts**
  (#2180). The plugin disabled OpenCode's continue turn after every
  compaction, so a stage that compacted mid-task exited 0 with its
  deliverable unwritten (#1659 leg 1 run 12: feature-planning, no plan). A
  session now resumes after its first two compactions and ends at the third,
  which keeps a compact/continue loop bounded (35 loop steps in the pinned
  fixture, against 311+ unbounded). A no-op failure after compaction names
  the compaction count in its reason.

- **feature-dev starts from the plan instead of re-exploring the code**
  (#2181). In #1659 leg 1 run 11 feature-dev had the plan only by path and
  spent 50 minutes re-reading files the plan had summarised. Its prompt now
  carries a Planning hand-off: the plan's text (up to 24 KB) and the
  planning context's files to modify, create and read, as quoted data. The
  skill no longer tells it to pre-read `files_to_read` or whole files to
  modify; it reads only the ranges it edits.

- **feature-dev's inferred phases no longer run ahead of the work** (#2181).
  A status move or build made while the skill validated its environment
  advanced the stage to sync-project-status and reported thirteen phases
  passed with no file changed. The testing, write-dev-context and
  sync-project-status rules now fire only after an implementation edit, in
  Go and in the SDK.

- **A stage the route skips no longer costs the next stage its deterministic
  arm** (#1968): a docs-only or config-only route skips feature-validate, and
  pr-create then punted `missing-validate-context` to the LLM. The scheduler
  now tells the pr-create runner which stages the route skipped; a
  route-skipped validate is treated as satisfied (reason
  `rich-context: validate-skipped-by-route`, stated in the PR body), while a
  validate context that is merely missing still punts and dev-reported build
  or test failures still punt. A test checks every routing skip list against
  the deterministic arms' preconditions.
- **`branch-merged-check.sh` keeps a branch an open PR targets as its base, and
  an `epic/<N>-…` branch while issue N is open** (#2175): a fresh epic branch's
  tip is an ancestor of main, so it read SAFE-DELETE and was deleted under a
  live sub-issue run. Both guards run before any SAFE-DELETE, for local and
  remote-only refs; an epic branch whose issue state cannot be looked up is
  UNKNOWN.
- **The deterministic issue-pickup runner checks out the branch in the run's
  worktree, not the primary checkout** (#2170): the hook ran before the first
  stage dispatch provisioned the worktree, so it fell back to the workspace root
  and switched the operator's checkout off `main`. The scheduler now provisions
  and stamps the run's worktree before it builds a stage prompt and before the
  hook runs, and the hook punts to the skill when no Go-side worktree exists
  (IPC mode). The same gap rooted the first stages' pipeline context paths
  (`.nightgauge/pipeline/issue-{N}.json`) in the primary checkout; they now
  point into the worktree. `knowledge_path` stays at the canonical root, by
  design (#1205). The stage-complete log line prints `model=none` for a
  deterministic stage.

- **Routing skips a stage only when a named change rule matched** (#1968): a
  small code change that matched no rule was classified `trivial` under
  `rule=""` and skipped feature-planning and feature-validate with nothing
  recording why. No matched rule now runs the full stage list and logs
  `no change rule matched`; a matched rule such as `docs-only` skips as before.

- **A model request that never answers no longer hangs an OpenCode stage**
  (#2176). OpenCode 1.18.32 does read the endpoint's `headerTimeout` and
  `chunkTimeout` (milliseconds, as the per-run config writes them), but clears
  the header timer once headers arrive and arms the chunk timer only for a
  `text/event-stream` response, reset by any bytes, so a server that answers
  headers and then holds the body passes both. The manager now stops a stage
  dispatched to a declared endpoint once it has printed no JSON event, and its
  session database shows no part update and no running tool, for longer than
  the endpoint's larger timeout. The stage ends with a
  `[model-stream-stalled]` notice naming the endpoint and the idle time, and
  classifies as the new retryable `model_stream_stalled` kind (short backoff,
  no lifetime-cap increment), distinct from `stall_kill`.

- **Execution hygiene: a timed-out stage is classified, an interrupted run
  leaves no child, a failed run keeps its OpenCode transcript, and the local
  gate stops dirtying a tracked file** (#2171). A stage stopped by its stage
  timeout ends with a `[stage-timeout]` notice naming the timeout and elapsed
  time and classifies as `stall_kill`, not `subagent_crash` `exit -1: <nil>`.
  SIGINT or SIGTERM to `nightgauge run` now stops every stage's process group
  and waits for it before exiting. A failed run's `opencode.db*` and `log/` are
  copied, owner-only, to `~/.nightgauge/opencode/evidence/<run id>` before its
  per-run root is deleted, swept after seven days, and the log line names the
  path. `internal/orchestrator/.nightgauge/logs/github-api.jsonl` is no longer
  tracked; that package's tests point the API ledger at a temp file and fail if
  anything writes `.nightgauge/` into the source tree.

- **An OpenCode stage that finished is no longer failed by a rejection it
  recovered from** (#2168): a rejected tool call followed by a completed call
  and a finished step is a warning, not `adapter_permission_rejected`; only a
  rejection still open when the session ends classifies it. A non-zero exit with
  only recovered errors now runs the stage's post-condition gate, which decides.

- **issue-pickup runs without a model on the Go scheduler, for every adapter
  (#1904).** A Go runner now reads the issue, derives the branch name with the
  same function `nightgauge git branch-create --issue` uses, creates and pushes
  the branch through the same code, and writes `issue-{N}.json` atomically, so
  `branch` is always a string and the file is never observable empty. Routing
  comes from the deterministic routing decision the scheduler already applies.
  The skill runs only when the runner punts, and that run is now flagged by the
  `atomic_llm_overrun` anomaly (see `docs/PIPELINE_ANOMALIES.md`). The skill's
  step 8.2 writes through a temp file and `mv` instead of a truncating redirect.
- **OpenCode stages now record the model that served them, however long the
  session (#2165).** After any stage of more than a few dozen steps, the usage
  fold printed a drift line ending in
  `exporting the session failed: the export is not the JSON this parser reads`,
  and the record only assumed the dispatched model. OpenCode prints a session
  export in one write and exits at once, and through a pipe only the first
  64 KiB arrived, on opencode 1.18.30 and 1.18.32 alike. The fold's `opencode`
  processes now print into an unnamed temporary file, so the export arrives
  whole, and a long subagent session's usage is no longer marked partial.

- **A stage on a declared self-hosted OpenCode endpoint now gets the local
  stage timeout (#2163).** An endpoint declared under
  `opencode.endpoints[]` with its own id, such as an MTPLX or vLLM server,
  was timed like a hosted model because only the `lmstudio` and `ollama`
  keys counted as local. So issue-pickup was killed at 20 minutes while the
  local model was still answering. Locality now follows the declared
  endpoint, as the stage cost already did, and the stage gets 3× its
  ceiling (issue-pickup: 60 minutes).

- **`nightgauge git fetch` and `branch-create` now work on SSH checkouts
  (#2081).** With `GITHUB_TOKEN` set, a fetch from an `ssh://` or
  `git@github.com:` origin failed with "invalid auth method", which stopped
  `branch-create` for every sub-issue of an epic and every re-run whose
  branch was already on origin. The fetch now goes through `git`, which uses
  the machine's own SSH agent, credential helper and `insteadOf` rewrites.

- **A pipeline stage on the opencode adapter now runs `opencode.model` (#2160).**
  The routing handed every stage a tier such as `sonnet`, which the opencode
  adapter refuses because it names no provider, so `nightgauge run --adapter
opencode` failed at issue-pickup before any model was called. A stage whose
  model names no provider now dispatches the operator's `opencode.model`,
  pinned; with `opencode.model` unset the stage is still refused.

- **`nightgauge doctor` and the pre-dispatch check now reach OpenAI-compatible
  endpoints correctly (#2158).** An `opencode.endpoints[]` server was probed
  at `/models` instead of its base URL's `/v1/models`, so a healthy MTPLX,
  vLLM or llama.cpp server reported HTTP 404 and was marked not ready. The
  probe also now sends the endpoint's `api_key_env` credential, as a run
  does, so a key-protected server no longer reports HTTP 401. The
  `endpoints[]` block is now documented in `SETTINGS_ARCHITECTURE.md`.

- **`spike validate <path>` no longer silently discards its positional
  argument and blames the artifact for it (#1981).** The command declared no
  `Args` constraint, so cobra accepted and dropped a positional path, then
  read (empty) stdin and reported the artifact as missing its fenced yaml
  recommendations block — a false contract violation. A positional path is
  now an alias for `--body-file` (the two are mutually exclusive), matching
  `spike materialize`'s shape. An unsupplied body (empty stdin, no path, no
  `--body-file`) is now reported as "no body supplied" rather than a
  contract error.

### Security

- A stage can no longer raise the budgets of the stages after it. `pipeline.stage_budgets`
  is read once at run start into a snapshot every stage of the run uses, so an edit to the
  tracked config during the run has no effect. On a stage no USD cap can bind (zero-cost or
  unpriced), a configured ceiling above the hard maximum (1,000 turns, 12h wall clock, 100M
  tokens) is clamped to it and the clamp is logged (#2257).

- **The pipeline can no longer widen the publication-boundary allowlist that
  gates its own output** (#1970). After every stage the orchestrator checks the
  stage workspace (working tree, index, assume-unchanged bits and commits since
  the base branch) and fails the stage if `.github/publication-boundary.yaml`
  changed; `NIGHTGAUGE_DISABLE_GATES` does not turn this off. The PreToolUse
  gate also refuses an Edit or Write to the file inside a pipeline stage. In CI,
  a pull request that changes the allowlist must change nothing else, so an
  exception is reviewed apart from the content it lets through, and the file
  has an explicit CODEOWNERS entry.

- **The daemon socket moved out of the working tree** (#2039). `nightgauge
serve` now listens on `<RUNTIME>/<key>.sock`, where `RUNTIME` is
  `NIGHTGAUGE_RUNTIME_DIR`, else `$XDG_RUNTIME_DIR/nightgauge`, else
  `<tmp>/nightgauge-<uid>`, and `<key>` is a 12-character hash of the
  workspace root. A deeply nested checkout, a cloud-synced folder or a bind
  mount no longer stops the daemon from binding, and no socket file appears in
  the repository. The directory is created 0700 and must be a non-symlink
  directory owned by you; otherwise the socket is not bound. Children of the
  daemon receive `NIGHTGAUGE_DAEMON_SOCKET` and dial the daemon that started
  them.
- **Local-path and URL settings are machine scope** (#2044).
  `nightgauge.backend.binaryPath`, `nightgauge.plugins.marketplaceUrl` and
  `nightgauge.dashboardUrl` are now read only from user settings, so a
  committed `.vscode/settings.json` cannot choose the binary the extension
  runs or where it fetches plugins from.

## [0.4.8] - 2026-09-25

### Security

- **The VS Code Marketplace and Open VSX now serve the exact VSIX the GitHub
  Release published (#2151).** The registry publish used to rebuild the
  extension from the tag, so the registries served a second artifact whose
  SHA-256 differed from the release's `checksums.txt`. It now downloads the
  release's own VSIXs, verifies each against `checksums.txt` and its
  `release.yml` provenance attestation, checks version and channel, and
  publishes those files unchanged. Build once, promote the same bytes.

## [0.4.7] - 2026-09-25

### Added

- **Stage budgets and context telemetry for stages the editor launches
  (#1668).** A stage the VS Code extension runs itself now stops at the same
  turn, wall-clock and token budgets as a stage the Go executor runs (#1652):
  the extension asks the Go binary for them over the new
  `pipeline.resolveStageBudgets` IPC method, counts turns and tokens on the
  stream, kills the stage's whole process tree on a breach, and fails it with
  `stage_budget_exceeded:<dimension>`, which is not retried. A local-model
  stage whose budgets cannot be resolved is refused. The "complete" transition
  now carries the stage's per-step peak prompt size and context window
  (#1653), so its run record shows `context_window_utilization`; the server
  drops negative or implausible values.

### Fixed

- **Example GitHub tokens in docs no longer look like real credentials
  (#2139).** `docs/MCP_INTEGRATION.md` and `docs/CONFIGURATION.md` used
  `ghp_`-shaped placeholder values; both now use non-token-shaped
  placeholders so the secret-shape grep (`ghp_|sk-...|credentialed URL`)
  stays clean.
- **`docs/CI_CD_RUNBOOK.md` also had `ghp_`-shaped example secret values
  (#2139).** The `gh secret set ... --body "ghp_..."` examples now use
  `<your-github-token>`-style placeholders, so the secret-shape grep stays
  clean across `docs/*.md`.

### Changed

- **A harness newer than the tested version is never refused or warned
  about (#2147).** Nightgauge no longer blocks, gates, degrades or warns
  because OpenCode, Claude Code or any other CLI is newer than the version it
  was tested against. An OpenCode binary above `max_tested` now dispatches
  exactly like a tested one: the refusal of a dispatch to a model server you
  run, the self-test before the first stage, and the stderr warning are gone.
  `nightgauge doctor` shows the version Nightgauge is tested up to as a note,
  and a binary that changed since the last dispatch is a note too, not a
  warning. `docs/ADAPTER_MATRIX.md` lists every adapter's floor and tested-up-to
  version. Minimum-version floors are unchanged. ADR-022 § 20 records the
  decision in a dated amendment.

- **Editor-launched stages fetch their stage budget before they spawn
  (#1668).** The extension now resolves a stage's turn, wall-clock and token
  budget from the Go binary (5s timeout) before starting its process, so a
  local-model stage whose budget cannot be resolved is never started, and the
  turn budget is always passed as the adapter's native cap. Codex, gemini and
  grok stages now have their turns counted on the stream too (copilot prints
  no turn boundary, documented in `docs/ADAPTER_MATRIX.md`), and an OpenCode
  stage's compaction count now reaches its run record.

- **Endpoint-aware OpenCode dispatch (#1679).** When several declared
  endpoints serve a stage's model id (`opencode.endpoints[].models`), the
  scheduler runs the stage on the healthy one with the most free slots
  (`max_concurrency`, default 1), so parallel stages spread across machines. A
  stage that finds every slot taken waits and is listed under `endpointSlots`
  in the autonomous status; `nightgauge doctor --adapters` shows `in_use` per
  endpoint. An endpoint that fails readiness at dispatch, or stops answering
  before a stage's first step, is swapped for another serving the same model,
  with a backoff and at most one attempt per endpoint, recorded in run history
  as `endpoint_failover: [from, to]`. With none healthy the stage fails as an
  environment failure naming every endpoint tried. A dispatch never moves to
  a hosted endpoint (`self_hosted: false`) or a hosted provider; that stays
  with `adapter_fallback_chain`.
- **A declared OpenCode endpoint can be marked as forwarding to a hosted API
  (#1679, part 1).** `opencode.endpoints[].self_hosted: false` makes an
  endpoint non-local whatever its address, so a loopback proxy such as
  LiteLLM is no longer priced at $0 and no longer escapes a USD cap. Unset,
  locality still follows the entry's kind and base URL. The `lmstudio` and
  `ollama` ids cannot carry the mark. An Ollama cloud model (tag `cloud` or
  ending in `-cloud`) is now refused before spawn with an `ollama-cloud/<model>`
  remediation, and its cost is recorded as unstamped instead of a stamped $0.
- **Adapter lists now come from the registry (#1670).** The agentic-gate
  error in `RunStage` and the `--adapter` help of `nightgauge run` and
  `nightgauge autonomous run` are generated from the adapter registry, so they
  name `grok` and `opencode` and cannot go stale again. The setup docs gain a
  "Local models through OpenCode" walk-through (LM Studio and Ollama blocks,
  the loaded-context rule, doctor readiness), an `opencode:` key reference in
  CONFIGURATION, an OpenCode MCP subsection, an OpenCode skill-host entry, and
  a "Choose an Adapter" paragraph in GETTING_STARTED.

- **Breaking: the `lm-studio` and `ollama` adapters are removed (#2128,
  part 3).** Local models now run through the `opencode` adapter against any
  OpenAI-compatible server (LM Studio, Ollama, llama.cpp, vLLM), declared under
  `opencode.endpoints` in the machine-tier config. The eval judge uses the new
  `openai-compatible` backend, configured by `NIGHTGAUGE_OPENAI_COMPATIBLE_BASE_URL`,
  `NIGHTGAUGE_OPENAI_COMPATIBLE_MODEL` and, optionally,
  `NIGHTGAUGE_OPENAI_COMPATIBLE_API_KEY_ENV`; it has no default base URL. The
  Go adapters, the doctor's local-HTTP checks, the `lm_studio` and `ollama`
  config blocks, the settings UI's LM Studio and Ollama panels, and the
  `NIGHTGAUGE_LM_STUDIO_*` and `NIGHTGAUGE_OLLAMA_*` adapter variables are
  gone. **Migration:** a config, flag or environment variable that still names
  `lm-studio` or `ollama` as an adapter now fails with an error naming the
  setting and the replacement. Set the adapter to `opencode` and declare the
  server as an endpoint, or use `openai-compatible` for the judge.

- **One OpenAI-compatible backend now serves the LM Studio and Ollama judges
  (#2128, part 2).** The SDK's `LmStudioAdapter` and `OllamaAdapter` were the
  same chat-completions client with different defaults. Both are deleted, with
  their tests. `OpenAiCompatibleAdapter` replaces them and takes a base URL, a
  model and, optionally, the name of an environment variable that holds the
  API key (`NIGHTGAUGE_<LM_STUDIO|OLLAMA>_API_KEY_ENV`). It sends an
  `Authorization` header only when that variable is set, so a local server no
  longer receives a placeholder key. Whether the endpoint is local follows its
  base URL, using the part-1 rule. A judge on a hosted base URL now reports
  its cost as an estimate, not as an exact $0. The `lm-studio` and `ollama`
  adapter names keep their environment variables and defaults until part 3
  renames them.

### Fixed

- **A model on a declared local endpoint now counts as local, whatever its
  provider key (#2128, part 1).** Locality used to follow the key's brand, so
  only `lmstudio/...` and `ollama/...` were local. An `omlx/...` or
  `mtplx/...` model on a declared OpenCode endpoint was priced as hosted and
  never got the `local` plan. Go and the SDK now decide locality the same way.
  A key that names a declared endpoint is local when the endpoint is an
  `lm-studio` or `ollama` endpoint, or when its base URL is `localhost`, a
  loopback address or a private-network address. The zero-cost stage budget
  and the usage panel's `local` plan both use this rule. An undeclared unknown
  key is still hosted.

- **The stage-budget wall-clock tests no longer fail when two gates run at
  once (#2123).** Their upper bounds were fixed wall times (6s, 8s, 12s).
  They are now each stage's timeout less one second. A stage the budget stops
  still ends at about 1s. A stage it fails to stop runs to the timeout and
  still fails the test.

- **The adapter docs say which OpenCode version each upstream behaviour was
  seen on (#1980).** Claims about what OpenCode itself does now carry
  `(observed on opencode 1.18.30)`, so a newer release that changes one can be
  found with a single search. The capability table now marks `json_schema`
  output, the GitHub agent and ACP as non-goals, and the permission-rejected
  remediation reflects the shipped permission map.

- **ADAPTER_DOCTOR documents the adapter row's `notes` field (#1649).** The
  OpenCode section now says what `warnings` and `notes` carry, and that notes
  never change the doctor's verdict.

- **A cap-recovery adapter hop now reaches the extension's pipeline stages
  (#1656).** The extension forwarded the #1545 hop pin only to the refinement
  stage, so a capped run the Go scheduler moved to another provider still
  dispatched its later stages on the capped one.

- **The knowledge base is committed, and every statement of that agrees
  (#2042).** The generated `.nightgauge/.gitignore` no longer ignores
  `/knowledge/` wholesale — an enabled knowledge base used to be scaffolded,
  ignored and lost with the worktree. Only the derived `/knowledge/.recall-cache/`
  stays ignored, so a scaffolded PRD shows as a new file to commit. A team opts
  out with `/.nightgauge/knowledge/` in its root `.gitignore`. The `knowledge:`
  comment written by `nightgauge config init` and `docs/KNOWLEDGE_BASE.md` say
  the same. Template version 16; the old `/knowledge/` rule is retired.

### Added

- **Settings panel saves the OpenCode model (#2138).** The VS Code settings
  panel renders the OpenCode model catalog as a bound `opencode.model` select
  and saves the choice to the machine-tier `~/.nightgauge/config.yaml`. The TS
  config schema now declares the `opencode:` block (`model` typed, the other
  keys passed through), matching Go's `config.OpenCodeConfig`, and the settings
  panel routes the whole block to the machine tier.

- **`Nightgauge: Setup OpenCode Skills` installs Nightgauge into your own
  OpenCode (#1671).** The new `nightgauge.setupOpenCode` command, and a
  one-time prompt at activation when `opencode` is on PATH, write the same
  tree as `install-agent-skills.sh --opencode-only --yes` into
  `${XDG_CONFIG_HOME:-~/.config}/opencode`: the bundled `nightgauge-*` skills,
  `skills/_shared/` and one `/nightgauge-<name>` command per skill. Nothing is
  written before you pick `Install`. `Install with Plugin` also copies the
  careful-gate plugin, now bundled in the VSIX under `dist/opencode-plugin/`;
  OpenCode then npm-installs `@opencode-ai/plugin` on its next start, so it is
  opt-in as in the script. Skills come only from the VSIX, never the open
  folder, and `opencode.json*` and your own files are left untouched.

- **A local model has its own usage plan, `local` (#1665).** OpenCode on an
  LM Studio or Ollama model, and the `lm-studio` and `ollama` adapters, now
  show token counts with no dollar bar instead of "usage unknown". OpenCode on
  a hosted model shows only that provider's spend, and on a local model it
  says how much hosted spend it is not showing. The heartbeat reports
  `plan: "local"`, and falls back to `unknown` for the session if the server
  rejects it. ADR-018 records the rule.

- **A remote trigger can choose the adapter and model its run executes on
  (#1656).** A dashboard or mobile `trigger` may carry `adapter` and `model`
  (the `-m` value, such as `lmstudio/qwen/qwen3.8-27b`). The agent checks them
  before it acks: the allow-list, pattern and length, adapter health (a gated
  adapter cannot be enabled remotely), the operator's own adapter pin, the
  performance mode's ceiling, provider credentials and the local OpenCode
  catalog. A pair it cannot serve is acked `rejected` with a short reason
  category, and the run is never queued. A valid pair pins every stage
  exactly: no fallback, re-route or model-swap retry replaces it, and a stage
  that cannot run it fails naming the pin. The run record keeps
  `requested_adapter`/`requested_model` next to what served, so a cap-hop
  shows as a hop. ADR-022 § 2 records the contract.
- **`install-agent-skills.sh --opencode-only` installs Nightgauge into your own
  OpenCode (#1666).** It copies every skill and adds one `/nightgauge-<name>`
  command per skill under `~/.config/opencode`, or under `<dir>/.opencode` with
  `--opencode-project <dir>`. It asks before writing, and without a terminal it
  needs `--yes`. It changes only `nightgauge-*` entries, never edits
  `opencode.json`, and downloads nothing. `--with-plugin` also installs the
  Nightgauge OpenCode plugin; OpenCode then installs `@opencode-ai/plugin` from
  npm on its next start. New `configs/opencode/` templates for LM Studio and
  Ollama set explicit context limits, so OpenCode compacts, and are checked
  against the pinned OpenCode config schema.

- **The pipeline can authenticate as a GitHub App (#1955).** Set
  `github_auth.app` (`id`, `private_key_path` or `private_key: env:VAR`, and
  `installations` per owner) in the machine-tier config. For those owners the
  binary mints an installation token from the App's key and prefers it over
  every personal token. That moves pipeline traffic onto the installation's own
  rate-limit bucket (up to 12,500 points an hour) instead of the maintainer's
  5,000. The token is cached with mode 0600 and re-minted before it expires,
  including the `GH_TOKEN` exported to `gh` subprocesses. With `slug` and
  `bot_user_id`, pipeline commits are authored by the App's bot user.
  `nightgauge doctor` reports the identity in use and its ceiling
  (`github_identity`). A repository tier may name the key only through
  `env:`. If the App cannot mint a token, the personal chain is used and a
  warning is printed.

- **`nightgauge git repo-slug` prints the origin remote as `owner/name`
  (#1932).** Stage skills use it when `NIGHTGAUGE_REPO` is not set. It replaces
  `nightgauge forge repo view … -q .nameWithOwner` in those skills, which never
  worked: `forge repo view` requires `--repo` and has no `-q` flag, and the
  error was discarded.

- **`nightgauge preflight skill-shell-state` (#1932).** Fails a stage-skill
  shell block that reads `$ISSUE_NUMBER`, `$BRANCH`, `$BRANCH_NAME` or `$REPO`
  without deriving it in that block, or expands one with an empty default.
  CI runs it on every change through `internal/preflight`'s tests.

- **The license key lives in the OS keychain (#2025).**
  `nightgauge auth license set` reads the platform license key from stdin
  (never argv) and stores it in the OS keychain — macOS Keychain, Windows Credential Manager,
  or the Secret Service on Linux — under service `nightgauge`, account
  `platform.license_key`. `auth license status` prints where the key comes
  from (`env`, `keychain`, `machine-file` or `none`), never the key, and
  `auth license clear` removes every stored copy. The CLI and the daemon
  (`serve`, `pipeline backfill`) now resolve the key once, in this order:
  `NIGHTGAUGE_LICENSE_KEY`, the keychain entry, then `platform.license_key`
  in the machine-tier config file. On a host with no keychain the key falls
  back to that file, written with mode 0600 and never through a symlink, and
  a stalled keychain times out instead of hanging. `serve` still uses a
  stored key only when `platform.enabled: true`.

- **`nightgauge doctor` reports credentials committed under `.nightgauge/`
  (#2024).** A new `tracked_secrets` row scans only the files git tracks
  there (`git ls-files -- .nightgauge`) for GitHub tokens (`ghp_`, `gho_`,
  `ghu_`, `ghs_`, `ghr_`, `github_pat_`) and for the license-key prefixes the
  platform client already recognises. Each hit is reported as
  `path:line pattern prefix…` (a token glued to an identifier still counts;
  a tracked path that resolves outside the repository is skipped with a
  note), and `--json` carries the same fields under
  `checks.tracked_secrets.findings`; the matched value never appears, only its
  prefix and `…`. The remediation names the two steps, rotating the credential
  and removing it from history, and doctor does neither itself. Files over
  1 MiB and binary files are skipped with a note, and the check is skipped
  outside a git work tree. A finding is a warning (exit 1), not a failure.

- **Capacity-aware size gates (#1655).** A model's context window now caps
  the largest issue size it may take, from one table in
  `internal/skillrender/budget.go` (ADR-023 Q9): under 32k tokens XS only,
  32k up to S, 128k (131,072 included) up to M, 200k up to L, 400k and more
  up to XL. It is enforced at three points. `nightgauge size-gate check`
  gains `--context-window N` and `--adapter A --model M`, and rejects an
  issue whose `size:*` label exceeds the cap, naming the size, the window and
  the cap; without those flags it behaves as before. **Behaviour change: the
  scheduler now enforces the table by default at dispatch** (turned off only
  by `pipeline.size_gate.enabled: false`). It caps the size-sensitive stages
  — feature-planning, feature-dev, feature-validate — and judges the size
  at every dispatch against the smallest window among the current stage and
  those still ahead, so a labelled size is refused at issue-pickup before
  anything is spent. Affected: a Claude run whose size-sensitive stage
  resolves to haiku (200k) refuses XL; Copilot's gpt-4o and gpt-4o-mini
  (128k) refuse L and XL; a local OpenCode model is capped by its endpoint's
  `limit.context` (a 32k model takes XS and S). Hosted models with 400k or
  more, and issue-pickup, pr-create and pr-merge, are not affected. A refusal
  is `context_window_exceeded` with a recovery of `decompose`, parked with its
  own remediation. The size comes from the run's routing decision, else from
  `planning-{N}.json`'s `complexity_assessment.size_label`. The new
  `nightgauge size-gate capacity` command (`--adapter A --model M`, or `--context-window N`, with `--json`)
  reports the cap for a model, by default the repository's feature-dev
  target, and issue-create's Phase 2.85 scope gate uses it to force
  decomposition of work above the cap (issue-create 1.25.0); issue-pickup's
  Phase 2.7 passes the same target to `size-gate check` (issue-pickup
  1.21.0). With `pipeline.size_gate.routes.reject_action: soft-route`, an
  over-capacity issue moves to the first entry of the new
  `pipeline.size_gate.routes.capacity_fallback_models` whose window admits
  its size, and is rejected when none does. Decomposition goes one level
  deep: an issue whose body carries `<!-- nightgauge:capacity-decomposed -->`
  and is still over the cap is reported as `requires human decomposition`.
  An unknown window or size applies no cap and logs one `capacity:` line
  saying so.

- **Per-stage context-window utilization and compaction count (#1653).** A
  stage's history record now says how close it came to its model's window
  and whether its session compacted, so "does this stage fit this model?" is
  measured, not guessed. An OpenCode stage records
  `peak_step_input_tokens` (the largest single step's prompt: input plus
  cache read and write, never the summed pools), `context_window_tokens`
  (the window it ran with) and `context_window_utilization` (peak ÷ window,
  to 4 places), plus `compaction_count`: the compaction lines the stage's
  latest attempt added to the run's events file, 0 when that file is absent,
  and left out for stages with no events file path to count, such as every
  non-OpenCode stage. Stages with no per-step prompt size or no known window
  leave the keys out, so existing records parse unchanged. The SDK feeder
  maps utilization to `contextWindowUtilization`, and the extension's
  history schema keeps the four keys, so `TokenEfficiencyAnalyzer` now
  receives it: an OpenCode stage whose mean utilization is under its 0.3
  minimum is reported as a low-utilization pattern. The events-file reader
  now refuses a path that resolves outside its run dir, a symlink or a FIFO,
  and reads no further than the
  file's 1 MiB cap plus the 4 KiB its writers may overshoot it by.

- **Per-stage turn, wall-clock and token budgets that bind $0 local models
  (#1652).** Every guardrail that stopped a runaway stage was priced in USD,
  so a stage on a local model had none. `pipeline.stage_budgets`
  (`default` or a stage name → `max_turns`, `max_wall_clock`, `max_tokens`)
  now bounds every stage the Go executor runs, with or without a USD cap.
  The defaults are 400 turns (200 on a zero-cost stage), 4h and 25M
  processed tokens, set above what a normal hosted stage uses. The limits
  are checked on the stream as it arrives, and the turn limit is also
  passed as `--max-turns` or OpenCode's steps cap, so the native cap on
  claude, claude-sdk and grok dispatches and on hosted OpenCode steps rises
  from 200 to 400. A breach stops the stage's process group (SIGTERM, then
  SIGKILL after 10s), checks that nothing in it survived, and stamps
  `stage_budget_exceeded:<turns|wall_clock|tokens>` with the observed value
  and the limit. The run is classified `budget_exceeded`, and the scheduler
  no longer escalates a `budget_exceeded` stage to a stronger model. Only
  `-1` lifts a limit, with a warning on every dispatch. A stage on a
  zero-cost provider (a local model server or declared local OpenCode
  endpoint, or a model priced at $0) or on a model the registry cannot price
  cannot lift one. Stages the VS Code extension runs in its own runner are not
  covered yet. See `docs/GUARDRAILS_AND_BUDGETS.md` § Per-stage non-USD
  budgets and the ADR-023 Q8 amendment.
- **The VS Code extension runs `opencode` stages (#1657).** Choosing
  OpenCode used to fall through to the Codex prerequisites and launch. It
  now needs `NIGHTGAUGE_EXPERIMENTAL_OPENCODE=1`, `opencode` on `PATH`, the
  Nightgauge binary for `nightgauge opencode config`, and the SDK CLI with
  `node`, `git` and `gh`, and a model: `opencode.model`, or a dispatch
  model that names its provider (`pipeline.stage_models` takes bands only,
  so it cannot). Each missing one refuses OpenCode with a message that says
  what to fix, and the stage then goes through the operator's adapter
  fallback chain like any other refused adapter. Interactive mode refuses OpenCode as headless-only,
  because ADR-022 records no interactive decision. The chat-only adapter
  refusal now builds its list of agentic adapters from the SDK registry.
  - **Model.** The stage runs the model it names when that is already a
    `<provider>/<model>`. A band is translated through the SDK's
    `dispatchModelFor` against `opencode.model`. A local configured model
    serves every band, so the run keeps it and records the source as
    `config`. The model reaches the SDK adapter as `NIGHTGAUGE_MODEL`.
  - **Environment.** The spawn env withholds exactly what the dispatch's
    `env_withhold` names: every `OPENCODE_*` variable, the provider base
    URLs, and every catalog variable of a provider other than the dispatched
    one. Platform credentials, the forge token among them, stay. The SDK's
    new `openCodeEnvWithholdFor` is the TS twin of the Go
    `OpenCodeEnvWithholdFor`, and a test holds it to the verb's golden
    output. Inherited `XDG_*` stays at this layer, because the
    `nightgauge opencode config` run reads it to pin the operator's tools
    back. The SDK then replaces all four XDG directories for the `opencode`
    process.
  - **Cost.** `computeStageCost` decides locality by the provider of the
    model (`isLocalExecution`, which also reads the recorded
    `lm-studio/<id>` form). `lmstudio/claude-sonnet-5` is a stamped $0.
    `anthropic/claude-sonnet-5` is priced as the claude adapter's
    `claude-sonnet-5`. A hosted model the registry cannot price under its own
    provider, `openrouter/claude-sonnet-5` included, is unstamped even when
    the run reported 0. The cost figure in the stream is never
    used for `opencode`.
  - **Cost cap.** The cost-cap provider scale follows the model's provider
    through `costCapProviderScale(adapter, model)`. A local provider gets 0.0
    (time-cap mode). So does a hosted model the registry cannot price, whose
    cost is unstamped $0 and could never trip a cost cap. A priced
    `anthropic`, `openai`, `xai` or `google` model takes the claude, codex,
    grok or gemini scale. The flat `opencode: 1.0` default is gone, and
    `NIGHTGAUGE_COST_CAP_PROVIDER_SCALE_OPENCODE` still overrides. An
    `opencode` stage's usage reaches the extension only when the stage ends,
    so for a priced hosted model the cap applies to the stage-end total, not
    mid-run.
  - **Time cap.** Time-cap mode used to mean no wall-clock bound at all
    unless `pipeline.stage_time_caps` was set, because the defaults table is
    empty. A stage in time-cap mode now gets a 4-hour default cap, the Go
    path's `openCodeLocalTimeoutCap`, and a configured cap above 0 wins.
  - **Stall thresholds.** A stage on a local model server is calibrated in
    its own `<adapter>/<model>` bucket. Its samples never enter a flagship
    `(stage, mode)` bucket. Its warn and kill thresholds are never below
    `LOCAL_PROVIDER_STALL_FLOOR` (600 s / 1800 s), which is derived from the
    observed 76 s cold prefill and ~8 tok/s decode on opencode 1.18.30 with
    LM Studio. A disabled kill stays disabled, and the Nx runaway kill still
    bounds the stage.
  - **Liveness.** The SDK's OpenCode adapter held the process's output
    until it exited, so the stage CLI printed nothing while OpenCode ran. It
    now forwards each `step_start`, `step_finish` and `tool_use` event while
    the process runs, through a new `onActivity` query option. The stage and
    run commands print it as a
    `{"level":"debug","message":"adapter activity",…}` line on stdout, in
    JSON mode at any log level. Only the event type is sent. The line has no
    `type`, so no stream-json reader parses it as an event. Run Stage and the
    slot output channels drop it by its message
    (`ADAPTER_ACTIVITY_MESSAGE`), so it is never shown. It goes to stdout
    because in JSON mode errors go there too, and the extension reports a
    failed stage's last stderr lines as its error. Each line resets the extension's idle clock,
    so a slow local stage no longer looks silent until it exits. The stage's
    buffered result is unchanged.
  - **Security: an opencode process no longer gets the whole `NIGHTGAUGE_`
    namespace, on either path.** Both the SDK's child allowlist and the Go
    manager (`OpenCodeAdapter.WithholdsEnv`, used by `composeStageEnv`)
    passed every inherited `NIGHTGAUGE_*` variable to OpenCode and every
    tool a stage runs. That included operator secrets such as
    `NIGHTGAUGE_LM_STUDIO_API_KEY`, `NIGHTGAUGE_JIRA_TOKEN` and
    `NIGHTGAUGE_AUDIT_API_KEY`. Both now keep only the names the Nightgauge
    OpenCode plugin reads and the Go and SDK adapters export or read for the
    stage (`OpenCodeNightgaugeEnvAllow` / `OPENCODE_NIGHTGAUGE_ALLOW`). They
    also keep a variable the run's config references as `{env:NAME}`, such as
    an MCP server's token. The verb's `env_withhold` carries the rule as a
    `NIGHTGAUGE_` prefix with a new `keep` list (schema 1.3), and the SDK
    applies it. The golden records the Go list, and the SDK test compares its
    own to it and derives it from the sources. The extension leaves the
    namespace alone in the SDK stage CLI's env, because the CLI reads its own
    `NIGHTGAUGE_*` settings.

- **feature-dev runs as bounded sub-sessions on small context windows
  (#1651).** When the dispatch model's resolved window is known and below
  200,000 tokens (ADR-023 Q7, amended with the concrete policy), the Go
  scheduler runs feature-dev as one fresh session per unchecked step of the
  plan named by `planning-{N}.json`, in order. A step is a top-level checkbox
  outside code fences, in the plan's implementation section when it has one
  and never in an acceptance-criteria or checklist section. The plan is
  re-read before each step, so a task an earlier session already checked is
  skipped. The loop runs at most as many sessions as there were unchecked
  steps when the stage started, never more than 12. If that bound is spent
  with steps still unchecked, the stage fails as the new terminal kind
  `dev_step_cap_reached`, and a retry resumes from the next unchecked step.
  The last session the bound allows is told it is the last step. The
  sessions share the stage's timeout and cost ceiling: each gets what the
  earlier ones left, and none starts once either is spent. Each session's
  prompt is the unchanged rendered skill first, then a "step K of N"
  preamble, the handoff git derived after the previous step, and the step
  text last, in a code fence it cannot close and cut at 2 KiB with a note.
  Sessions never resume an earlier session. After each step the scheduler
  writes `dev-{N}.json` from git with `handoff_source: derived` and a `step`
  index; a last session that wrote its own handoff keeps it. A stop-hook
  sentinel left by a step before the last is removed, so it does not trigger
  the post-stage recovery commit. A session that changes no deliverable file
  and checks no task stops the stage as `dev_produced_no_changes`; a failed
  session ends the stage with no step retry. A `plan_file` that does not
  resolve, after `EvalSymlinks`, to a regular file inside the worktree
  refuses the stage. The run record gets one `sub-session-K` phase per
  session, with its duration, and its tokens in the phase name, because the
  phase record has no token field. The feature-dev gate still runs once,
  after the last step. Larger or unknown windows, the VS Code (IPC) runner,
  which builds its own prompt, and runs with no plan keep today's single
  session. Opt out with `pipeline.feature_dev_sub_sessions: false` or
  `NIGHTGAUGE_FEATURE_DEV_SUB_SESSIONS=false`.

- **The SDK's OpenCode adapter runs under the Go per-run config (#1648), and
  checks the plugin handshake (#1804).** Before this, the SDK adapter refused
  every stage because nothing supplied its run config. Now each stage runs
  `nightgauge opencode config` (`NIGHTGAUGE_BIN`, else `nightgauge` on
  `PATH`) through `execFile` with an argv array, a 15 s timeout and an 8 MiB
  output cap. The verb runs once per query, not once per query function, so
  a query function shared by every stage of a pipeline still gets each stage
  its own config. It gets the query's stage, `--max-turns` from the stage's
  turn budget and `--run-id` from the pipeline run's identity.
  `PipelineOrchestrator.run` now hands that identity to every stage. The id
  is only passed when it is a UUIDv7 run identity; otherwise the verb mints a
  root of its own, as the Go manager does. The config, the isolation env, the
  withheld variables, the handshake and the opencode binary all come from
  that verb. No TypeScript
  builds any of it. A verb that fails (the tamper gate included), times out,
  prints something that is not JSON, leaves out a field, or reports a
  `schema_version` major other than 1 fails the stage before any `opencode`
  starts. The error carries the verb's stderr with credentials redacted. The
  SDK spawn applies `env_withhold` to the inherited environment, then lays the
  verb's `env` over it. So an inherited `XDG_CONFIG_HOME` or
  `OPENCODE_CONFIG_CONTENT` never reaches the child. The child runs the
  binary the verb vetted. The handshake mirrors `manager.go`. At the first
  `step_start` the sentinel must carry the run's nonce and the installed
  `plugin_version`, or the process group is SIGKILLed every 15 ms for up to
  1 s, as `killProcessTreeUntilGone` does. If the run made a tool call, the
  sentinel must also be dated no later than that call's start. The verb's
  output is now `schema_version` 1.2. It adds `binary`, the absolute path of
  the opencode the version policy checked, `plugin_version` and `run_id`. The
  SDK runs the verb in the stage's worktree with `--skills-root` taken from
  the SKILL.md the stage's prompt came from. With `--skills-root` named, a
  SKILL.md the verb cannot find fails the verb instead of printing an
  all-deny permission map. A new `nightgauge opencode cleanup --run-id`
  deletes a per-run root. The SDK calls it when a query whose root was minted
  for it ends, and when a pipeline run whose stages shared a root ends, as the
  Go scheduler does at every terminal outcome. A stage repository that is not
  `owner/name` is now named in a warning rather than dropped silently.
  `TestOpenCodeConfigGolden` generates
  `internal/execution/adapters/testdata/opencode_config_golden.json` from the
  real verb and the Go adapter's `BuildCommand`. The SDK's
  `opencodeRunConfig.test.ts` feeds that file through the SDK path and asserts
  that the child's `OPENCODE_CONFIG_CONTENT`, every variable the verb's `env`
  names and every `HOME`, `XDG_*`, `OPENCODE_*` and `NIGHTGAUGE_OPENCODE_*`
  value match the Go spawn's. A key
  added on either side turns that side's test red. The SDK's opencode install
  hint now names the managed install of the max-tested build and its
  `opencode.binary` pin. The Go refusals already did.

- **Compact render profiles for issue-pickup (#1660) and feature-validate
  (#1663).** Both stages now fit the ADR-023 share at a 32768-token window
  with `nightgauge skill render --profile compact`. issue-pickup goes from
  ~16.9k to ~8.4k estimated tokens against an 11.8k budget. Its Phase 2.5,
  2.7, 2.8 and 2.9 gates are now inline and verbatim, where the full render
  puts them behind a `Read`, and it keeps the `issue-{N}.json` Output Contract
  and the never-push-to-main rule. feature-validate goes from ~13.2k to ~7.0k
  against a 9.0k budget. It keeps every phase marker, the build, test and
  CI-parity gates, the Exit Contract and `validate-{N}.json` checks, the
  Phase 0.6 directive naming Step 0.6.2b, and the verify-ui blocking rules.
  The verify-ui procedure and the shared preflight, freshness, long-running
  and self-assessment text become on-demand `Read`s. feature-validate's
  Gotchas gain two rules, in the full skill as well as the compact one. The
  honesty rule says never turn a catch into a pass by weakening the check. The
  second rule says never dismiss a failing test as flaky without root-causing
  it. The new tests are `compact_issue_pickup_test.go` and
  `compact_feature_validate_test.go`. They pin budget fit, marker parity with
  the full render and the retained rules by name. They also check that every
  `Read` path is absolute, exists and sits under the skill or `_shared`
  directory, and that every code block in a profile is byte-identical to its
  source. The feature-validate file re-runs the AC-gate fail-open cases and
  the step-wiring check against the include the compact render actually
  `Read`s.

- **Compact render profiles for feature-planning (#1661), feature-dev
  (#1662) and pr-create (#1664).** All three now fit the ADR-023 share at a
  32768-token window with `nightgauge skill render --profile compact`.
  feature-planning goes from ~12.4k to ~6.0k estimated tokens against an
  8.8k budget; it keeps every phase marker, the `planning-{N}.json` Output
  Contract (`schema_version`, `plan_file`, `files_to_create`,
  `files_to_modify`, `complexity_assessment`) and the Completion Checklist.
  Its base skill gains a Gotcha (in both renders) naming the `- [ ] task`
  checkbox format `parsePlanFile` counts toward plan completion — the issue
  had no such documented format to trim from, so this is new, honest content
  rather than an invented compact-only rule. feature-dev goes from ~11.7k to
  ~7.2k against an 8.3k budget; it keeps every phase marker, the
  `dev-{N}.json` handoff contract (`files_changed`, `tests_status`), the
  feature-dev-does-not-commit rule (#1608), build-before-tests, the
  stop-and-declare rule and the UNOBSERVED-MECHANISM rule (#1263), and
  carries no instruction that contradicts #1651's single-step scope
  preamble. pr-create goes from ~11.4k to ~6.6k against an 8.0k budget; it
  keeps every phase marker, the `pr-{N}.json` contract, the Phase 3.6
  PR-existence idempotency check, the security re-scan and the Completion
  Checklist. Its own issue carried a 2026-09-16 plan-audit correction: this
  repository's pr-create creates the PR through the Go binary's own
  `"$BINARY" pr create --title ... --body "$PR_BODY" ...`, never a `gh pr
create --body-file` call, so the compact profile (and its tests) pin
  `--body "$PR_BODY"` and refuse `--body-file` and `gh pr create` instead of
  the issue's literal, inapplicable check. The language-specific
  walkthroughs, long diagnostics prose and worked examples across all three
  become on-demand `Read`s. The new tests are
  `compact_feature_planning_test.go`, `compact_feature_dev_test.go` and
  `compact_pr_create_test.go`. They pin budget fit and marker parity with the
  full render, the retained rules and contracts by name, that a compact plan
  fixture parses through `parsePlanFile` with `Total > 0`
  (`internal/skillrender/testdata/compact-plan-fixture.md`), that no
  all-remaining-steps directive appears in feature-dev's compact render, and
  that every `Read` path is absolute, exists and sits under the skill or
  `_shared` directory. Mock-mode `evaluate-skills.ts --render-profile
{full,compact}` on `evals/scenarios/{feature-planning,feature-dev,pr-create}/`
  passes 36/36 on both profiles; no scenario passes full and fails compact.

- **Claude Opus 5.5 now serves the `opus` band.** `claude-opus-5-5` is
  registered ($4/$20 per MTok, 1M context, `low`–`max` effort) and every stage
  routed to `opus` — on the Claude CLI and the API alike — now runs it;
  `claude-opus-5` is deprecated with `claude-opus-5-5` as its replacement and
  stays pinnable by id. Opus 5.5's own effort default is `medium`, so an
  opus-routed stage with no configured effort runs one level lower than it did
  on Opus 5, and thinking can no longer be disabled at any effort. Through the
  OpenCode adapter, `anthropic/claude-opus-5-5` is refused until OpenCode's
  bundled catalog lists it; pin `anthropic/claude-opus-5` there meanwhile.

- **`scripts/ci-local.sh --changed`, an opt-in change-scoped fast path (#1985).**
  Derives the changed path set from `git diff --name-only origin/main...HEAD`
  plus the working tree and, when nothing in it can reach Go, skips
  `go test ./...` and `go test -race ./...` — 194s and 202s of a 10m31s gate
  measured 2026-09-22 on an idle 12-core Apple M-series, about 63% of it, on
  diffs neither pass can observe. Default behaviour without the flag is
  unchanged, and the flag will not become the default: the rule is still "run
  the complete local gate once before every push". A skipped step is a THIRD
  state alongside passed and failed, in the same spirit as #1983's
  `INFRASTRUCTURE ERROR` — the summary names it with its reason, calls the run
  a PARTIAL gate, and the verdict reads "every check that RAN passed" rather
  than "all checks passed". It still appears in `--list-steps`, so the #983
  step-inventory guard sees the same inventory scoped or not; a step may be
  skipped loudly, never silently deleted. The Go decision is keyed on GENERATOR
  INPUTS rather than file extensions, all derived from the tree: `*.go`,
  `go.mod`/`go.sum`, any file inside a directory holding a tracked `.go` file
  (`internal/terminalkind/table.json`), any `//go:embed` target resolved
  against its declaring package (`internal/adaptercompat/manifests/*.json`),
  and the inputs and outputs of the `go run ./cmd/...` recipes in the
  `Makefile` plus the path defaults in the generator sources — which is how a
  diff touching only `packages/nightgauge-vscode/src/services/IpcClient.generated.ts`
  still runs the Go suites. It fails closed: a missing `origin/main` or an
  empty derivation runs everything. `go build ./...`, `gofmt`, the
  generated-file drift checks, the changelog contract, the publication boundary
  and the credential scan always run. PR CI and `main`'s post-merge run are
  untouched and stay full-scope, so a local miss costs a CI round trip rather
  than a bad merge. `scripts/test-ci-local-changed-scope.sh` is the contract's
  regression suite (37 assertions, in `ci-local.sh` and `lint.yml`), and the
  race step's cost comment now carries both measurements with their dates and
  machine class — the `#428 / #493 / #1218` decision to run the race pass
  whole-tree is unaffected, and the re-measurement confirms its +6% figure.

- **`nightgauge skill render --profile compact` and pr-merge's own compact
  profile (#1654).** A stage skeleton — phase markers, gates, the Input
  Contract and the deny rules — with everything else turned into on-demand
  `Read` directives at `<skillDir>/_profiles/compact.md`, instead of the full
  `_shared`/`_includes` content a full render inlines or references. Omitting
  `--profile`, or passing `--profile full`, renders byte-identically to
  before; a stage with no compact profile falls back to full with a warning.
  `skills/nightgauge-pr-merge/_profiles/compact.md` is the first consumer:
  pr-merge's full render is ~21.8k estimated tokens (over the ADR-023 budget
  at a 32768-token window) and its compact render is ~2.8k, well under it,
  while keeping the `--admin` prohibition and the post-merge build-check text
  verbatim. `internal/skillrender/budget.go` gained `DecideProfile`, the
  compact half of ADR-023's dispatch-outcome order (full → compact → refuse);
  the model-swap re-route hop stays #1645's own. `scripts/evaluate-skills.ts
--render-profile full|compact` prepends the rendered skill to each
  scenario's prompt and tags the recorded JSONL with `render_profile`, so
  #1660-#1664 can compare profiles on the existing scenarios. The plugin
  mirror and the VSIX marketplace bundle both ship the new `_profiles/` tree.

- **OpenCode stages get liveness-aware phase inference, adapter-aware stage
  timeouts, and dispatch-time local-endpoint readiness (#1646).** Timing
  assumptions previously came from Claude speeds: a local model's slow-but-
  healthy decode (research measured a 76s cold prefill and ~8 tok/s on a
  local Qwen3.8 27B) could read as a stall, and nothing refused a stage whose
  local server was down or model unloaded before spawning it. `PhaseInferer`
  now reads OpenCode's `tool_use` events (`bash`/`edit`/`write` → the same
  Bash/Edit/Write phase rules Claude's shape drives), `ResolveStageTimeout`
  is keyed by stage, adapter AND model — an OpenCode local-provider stage
  gets a ×3 factor capped at 4 hours instead of the Claude-tier family scale
  — and the scheduler probes the SPECIFIC local endpoint (LM Studio, Ollama,
  or a declared `opencode.endpoints[]` entry) a stage is about to dispatch
  to before creating anything, refusing as `network_unavailable` (the
  endpoint does not answer) or `model_unavailable` (the model is not
  loaded, or `opencode.limit.context` is unset or larger than the loaded
  window) rather than letting a broken local environment spawn and land as
  a generic `subagent_crash`.

- **Spike #1650 measured OpenCode's server mode, and three of its four questions
  came back negative.** `docs/spikes/1650-opencode-server-mode-warm-serve-run-attach-http-permission.md`
  records the evidence; ADR-022 is amended and its § 15 disposition table now
  reads `non-goal` for `json_schema` output, the GitHub agent and ACP, with
  `serve`/`run --attach` still deferred. The governing finding: an attached
  `run` uses the **server's** configuration, permission map, XDG isolation and
  session database, not its own — so a warm server shared across stages would
  collapse every stage into one identity, one credential set and one
  transcript, while a server per stage saves less than it costs to boot. An
  HTTP permission approver does work (3 ms, over the v1 event and reply pair),
  but it cannot give the model a denial reason, cannot recover a pending ask
  after a restart, and lets an unanswered ask hang forever instead of failing
  closed. `json_schema` output makes a session's transcript unreadable on
  opencode 1.18.31. Plain `opencode run` still opens no TCP listener, so
  ADR-022 § 18 stands.

### Changed

- **The workflow gate no longer blocks pushes to `main`/`master` by default;
  the push gate is now configurable and off unless set (#2124, part 2).**
  `hooks.push_gate.protected_branches` (default `[]`, no implicit
  `main`/`master`) blocks a push naming a listed branch, a forced push whose
  current branch or upstream is listed, and a forced `--all`/`--mirror`.
  `hooks.push_gate.block_force_push` (default `false`) blocks every forced
  push when no branches are listed. With the defaults the hook blocks no
  push and repository rulesets decide. A repository that relied on the old
  hardcoded gate sets `protected_branches: [main, master]`. See
  `docs/CONFIGURATION.md § hooks.push_gate`.

- **The workflow gate lets an agent force-push its own feature branch
  (#2124, part 1).** After rebasing a PR branch, `git push --force-with-lease`
  (or `-f`, `--force-if-includes`, `+branch`) no longer needs handing to the
  operator. This removes the blanket force-push block; force-push policy
  belongs to the repository's server-side rulesets. The gate now blocks only a
  push that targets `main`/`master`, forced or not, including a bare
  `git push -f` while `main` is checked out (read from the hook's working
  directory, following `cd X &&` and `git -C X`) and a forced `--all` or
  `--mirror`. A configurable push gate, off by default, follows under the same
  issue.

- **Post-merge verification no longer waits five minutes in a repository that
  runs nothing on push (#2061).** With matching trees, an empty check list on
  the merge commit used to be NOT-YET for `MergeCommitCheckGrace`, in case push
  workflows had not been created yet. The gate now reads
  `.github/workflows` at the merge commit. If none can run on a push to the
  base branch (tag-only, pull-request, schedule and dispatch triggers), the
  empty list is final and the verdict is GREEN at once. A `paths` filter, an
  unmodelled branch pattern, or any read or parse failure keeps the grace.
  `scripts/post-merge-check.sh` applies a coarser, never-greener form of the
  rule.

- **CodeQL on `main` is informational in the post-merge verdict (#2055).**
  CodeQL still runs on push to `main` as the default-branch code-scanning
  baseline, but when the merge commit's tree equals the PR head's, its
  `Analyze (…)` and `CodeQL` checks there no longer decide the verdict of
  `scripts/post-merge-check.sh`, `nightgauge ci checks-complete` or
  `nightgauge hook post-merge`: the PR's own required CodeQL run already
  analysed that tree. A running or failed CodeQL is reported, not exit 1 or 2.
  On a tree mismatch it counts as before.

- **The PR run is the gate; the full suites no longer re-run on push to
  `main` (#2055).** `main`'s ruleset merges a pull request only when it is up
  to date, so the squash commit's tree is the tree its required checks passed
  on, and re-running them on `main` only re-rolled nondeterministic tests.
  `ci.yml`, `lint.yml`, `publication-boundary.yml`, `agent-guidance.yml`,
  `credential-scan.yml` and `adapter-canary.yml` now run on pull requests
  (plus `workflow_dispatch`; the canary keeps its daily schedule), and
  `cla.yml` drops its push-only `cla-main-observation` job. CodeQL still runs
  on `main` for the code-scanning baseline, and a new non-required
  `cache-warm` workflow saves the Go, npm and Playwright caches pull requests
  restore, building only on a cache miss. `scripts/post-merge-check.sh`,
  `nightgauge ci checks-complete` and `nightgauge hook post-merge` now verify,
  for a merged PR's merge commit, that its tree equals the PR head's tree,
  that the head's required checks (from the PR's base branch) passed, and that
  CodeQL on the merge commit is green (still running is exit 2, and the hook
  keeps polling); `cache-warm` never counts. If the trees differ, the merge
  commit must carry every required check itself: exit 2 for five minutes,
  then exit 1 naming the remedy, running the suites on `main` via
  `workflow_dispatch`. An unreadable required-check set is never green. The
  script hands off only to a binary whose `ci checks-complete --help` prints
  `capability: merged-pr-gate`, so an older installed binary cannot hold it at
  exit 2 forever. The baseline-CI gate reads the pull-request runs that gated
  the last merges instead of `main`'s frozen push runs. The exit codes are
  unchanged: 0 green, 1 red, 2 not yet observable.

- **The orchestrator resolves its per-clone directories through one package
  (#2033).** A new leaf package, `internal/layout`, has one resolver per
  per-clone class: `PipelineStateDir`, `PlansDir`, `RetrosDir` and
  `CloneLogsDir`. Each still returns `<root>/.nightgauge/<class>`, so nothing
  moves on disk; ADR-024 moves these directories in a later change. Every file
  under `internal/orchestrator/` now gets these paths from the resolvers
  instead of building them by hand, and `state.PipelineStateDir` calls the
  same resolver. The resolvers refuse an empty or relative repository root,
  so a path can no longer resolve against the process's working directory. A
  read from such a root now finds no file, and a write fails with an error
  where it used to write under the working directory.
- **The VS Code extension builds every per-clone path through one helper
  (#2036).** `src/utils/cloneLayout.ts` exports `pipelineStateDir`,
  `plansDir`, `retrosDir` and `cloneLogsDir`, mirroring the Go class
  resolvers of ADR-024, and every extension caller now uses them instead of
  joining `.nightgauge` and a class name by hand. The locations do not move:
  each helper still returns `<root>/.nightgauge/<class>`. The helpers refuse
  an empty or relative workspace root, so no path resolves against the
  extension host's working directory.
- **Machine state moves out of `~/.nightgauge` into its own root (#2031).**
  The serve daemon's claim registry (`serve/`), the rate-limit hints
  (`rate-limit.json`, `ratelimit-gitlab-<host>.json`), `machine-id` and the
  `telemetry-notice-v1` marker now live in the machine-state directory
  (ADR-024 § 8): `NIGHTGAUGE_STATE_HOME`, then `$XDG_STATE_HOME/nightgauge`,
  then `~/.local/state/nightgauge` on Linux, `~/.nightgauge/state` on macOS
  and `%LOCALAPPDATA%\nightgauge\state` on Windows, created with mode 0700.
  Existing files are moved on first use, byte for byte, mode 0600, and safely
  when several processes start at once; a file whose two copies differ is
  never overwritten, and the error names both paths and which to keep.
  `machine-id` is copied rather than moved, keeping the legacy file as a
  compatibility copy for an older binary, and is never regenerated (a new id
  would count as a new device against the account's machine limit); when the
  copies differ the new location wins with a warning. Serve claims are not
  moved, but a lease also holds the legacy lock while `~/.nightgauge/serve`
  exists, so a daemon from the previous release and one from this release
  never schedule the same workspace together. OpenCode stages are pinned to
  the operator's state root (`NIGHTGAUGE_STATE_HOME`), so the per-run
  `XDG_STATE_HOME` does not give them a throwaway one. An existing state
  directory looser than 0700 is narrowed, and one owned by another user is
  refused. With no home directory or an unwritable state directory, commands
  that need it fail naming `NIGHTGAUGE_STATE_HOME`.

- **Security: no credential is written to disk in CI, and none is taken on
  argv (#2031).** On a CI host (`CI=true` in any case, or `CI=1`),
  `nightgauge auth license set` and `nightgauge forge auth login` / `refresh`
  refuse to store a credential in the OS keychain or the machine-tier file, so
  a shared self-hosted runner cannot carry one job's key into the next; the
  GitHub token resolves from `GITHUB_TOKEN` / `GH_TOKEN` ahead of every stored
  token, `github_user` is ignored (a committed repository tier could otherwise
  pick any identity gh has stored on the runner), and `nightgauge doctor`
  reports a credential in the machine-tier file (`ci_machine_credentials`).
  `nightgauge serve --api-key` and `--license-key` and the root `--token`
  flag are removed, and `nightgauge forge auth login --token` is replaced by
  stdin: each put a credential on argv, visible through `ps`. Set
  `NIGHTGAUGE_API_KEY` / `NIGHTGAUGE_LICENSE_KEY`, pipe the token to
  `forge auth login`, and give a one-shot GitHub token as `GITHUB_TOKEN` /
  `GH_TOKEN` in the command's environment, which the existing resolution
  chain reads (`release fetch` reads `GITHUB_TOKEN`, then `GH_TOKEN`).
  The docs now state the keychain's threat model: any same-user process,
  pipeline agents included, can read an item created through macOS
  `security`.

- **Security: the config loader refuses a plaintext GitHub token or license
  key in the repository's config files (#2023).** A literal
  `github_auth.token`, `github_auth.tokens.<owner>` or `platform.license_key`
  in `.nightgauge/config.yaml` or `.nightgauge/config.local.yaml` now stops
  the load, before any network call, with an error naming the file and the key
  and never the value. Use an `env:VAR_NAME` reference there, or put the
  literal value in the machine-tier file (`~/.nightgauge/config.yaml` or its
  XDG / `NIGHTGAUGE_CONFIG_HOME` equivalent), which still accepts it.
  Previously the value was loaded and used, and only `platform` was stripped.
  The gh-fallback warning now names the resolved machine-tier path and the
  `env:` form instead of a bare "config.yaml", which had steered users to the
  committed file. `nightgauge config validate` applies the same rule to any
  file other than the machine tier; `nightgauge forge auth token` fails on a
  refused config instead of printing the active gh account's token; and
  `nightgauge doctor` reports a config that failed to load as a failed
  `config` check rather than as a fresh repository. The VS Code extension no
  longer exports a literal token from either repository file as `GH_TOKEN`.
  The check reads each file as the loader decodes it, so YAML anchors and `<<`
  merge keys cannot slip a literal past it, and it covers the legacy
  `.nightgauge/config.json` (whose platform settings are now stripped as
  well). An `env:` reference whose name is itself a token is refused, and
  such a name is never echoed in an error. Run from the home directory, where
  `.nightgauge/config.yaml` is the machine file, nothing is refused. Commands
  and `nightgauge serve` requests for a repository with a refused config now
  fail instead of falling back to the default gh account. The error names
  `nightgauge forge auth refresh` and the machine file actually in use.

- **The daemon reads GitHub with conditional REST requests, remembered across
  restarts (part of #842).** A window open used to cost ~182 GraphQL points,
  eight 17-point board pages among them. The board reads behind the
  Repositories tree, `board.counts` and the attention sweep now use GitHub's
  REST project items, carrying relationship counts (`relationSummary`, open
  blockers only) instead of lists; status lists use REST pages plus one REST
  list per non-empty relationship, and an item whose counts are missing has
  its lists read rather than being taken as unblocked. Repository metadata (repository, then the
  default branch by name, so an empty repository still reports none), the
  Dependabot alert list, the open-PR list and the open-issue count moved to
  REST too. Every one of these requests carries the ETag it last saw, from a
  store in the per-user cache directory (docs/GO_BINARY.md says where)
  keyed by token identity, so an unchanged answer is a 304 GitHub does not
  count — including right after a window reload restarts the daemon. REST
  requests share one process-wide bound on requests in flight, and a
  Retry-After pauses all of them. The board change probe
  reads the owner's REST project list: one request for every board. GraphQL
  remains where REST cannot answer: the open-PR review, merge and check
  rollup (skipped when the repository has no open PR), the remediation PR of
  a repository with open Dependabot alerts (reused while the alert and PR
  lists are unchanged, for up to an hour), the dependency graph's relationship
  lists, and writes. GitHub Enterprise Server and a 404 from the REST projects
  endpoints keep the GraphQL board reads. Measured against a priced fake
  where half the repositories have open PRs and one in ten has alerts: a cold
  window open with 6 repositories costs 4 GraphQL points and 47 REST
  requests, with 20 repositories 12 points and 150 requests, and a re-open
  after a restart costs neither. A sweep also reads each repository's
  Dependabot alerts once instead of three times, and evaluates up to four
  repositories at a time.

- **Implementation is routed by cost per closed issue (#1909).** On the Go
  scheduler's dispatch path, `feature-dev` now runs on Opus for an issue
  whose known size is M or larger after the priority adjustment. The size
  rule raises `feature-dev`'s dispatch only: the router's recommendation
  table and the run's routed tier, which every other reasoning stage
  dispatches on, are unchanged. A high-risk issue gets an Opus floor on
  `feature-dev` and `feature-validate`. The high-risk label rule is the one
  that already forces the full pipeline. The performance mode still caps
  both, so `efficiency` stays on Sonnet. An explicit per-stage model still
  wins over the size rule, so under `model_routing.mode: manual` the size
  rule does not apply and only the high-risk floor reaches a manual-mode
  workspace. An issue with no size keeps its previous tier:
  `nightgauge issue route --json` now reports `size_source`, and its
  rationale says when M was assumed. Once `feature-planning` has assessed a
  size, the scheduler re-derives the run's routing from it: the
  `feature-dev` tier follows the planner's size, and the issue context's
  `suggested_route`, `complexity_score` and rationale, and the run record,
  are rewritten to match. The reasoning is that a cheaper tier costs more
  overall when it takes twice the turns and more rework rounds. See
  [CONFIGURATION.md § Routing by cost per closed issue](docs/CONFIGURATION.md#routing-by-cost-per-closed-issue).

### Fixed

- **Merged branches are deleted from origin on SSH checkouts (#1921).** After
  a deterministic merge, the pipeline deletes the PR's head branch from
  origin. On a checkout cloned over SSH with `GITHUB_TOKEN` set, that delete
  always failed with `invalid auth method`, and the log called the failure
  "likely already deleted server-side". A repository with
  `delete_branch_on_merge` hid the problem; without that setting, every
  merged branch stayed on origin. The delete now goes through `git`, using
  the credentials the checkout already uses. "Already absent" is reported
  only after origin is read and the branch is confirmed gone. Any other
  failure, such as auth, network or a protected branch, is reported as
  itself in the pr-merge stage's output. The stage still succeeds.

- **The local gate runs the credential scan it always claimed to (#2075).**
  `scripts/ci-local.sh` listed the credential scan among the checks that are
  never skipped, yet no step ran it, so a committed secret passed locally and
  failed only in CI. A new step runs `scripts/credential-scan.sh` (gitleaks
  over `HEAD` and every branch pushed to origin, as CI does, with `.gitleaksignore`). A machine
  without gitleaks gets an INFRASTRUCTURE error, not a pass.

- **Skills stop calling `nightgauge` with flags it does not have (#2066).**
  42 invocations across 21 skills passed flags or subcommands the binary does
  not define, such as `forge repo view -q`, `forge issue view --jq`,
  `forge issue list --state`, `forge issue comment -b` and `forge api`. Most
  sat behind `2>/dev/null`, so each one silently produced an empty value. They
  now use real forms: `--json | jq`, `nightgauge git repo-slug`, `--body`,
  `--labels`, `forge graphql`, and the node id where a verb requires it. A new
  test resolves every `nightgauge` invocation in `skills/` against the command
  tree and fails on an unknown flag or subcommand.

- **A ready issue is no longer parked behind its own epic (#1937).** The
  dependency parser read three kinds of epic-body prose as the epic's own
  blockers: arrow notation describing edges between its sub-issues
  (`#479 ← #478`), a sentence ending in closing emphasis
  (`**… depends on this epic.** … (#948)`, which inverted the direction), and
  quoted output inside fenced code. The epic cascade then applied those edges
  to the epic's children. That made #478 "(via epic #477) blocked by #478" and
  kept it from being dispatched. The parser now skips all three. The dispatcher
  and the stuck-epic watchdog ignore an epic's edges to its own sub-issues, and
  a self-edge is dropped and logged when the graph is built. On the live board
  this removed 10 false edges and no real ones.

- **`nightgauge stash sweep` no longer pops another branch's stash onto
  `HEAD` (#1938).** A restore now skips a stash recorded on a different
  branch, or any stash when `HEAD` is detached, and reports it as
  `other-branch`. Before, a `feat/…` baseline popped onto a clean `main`
  conflicted and left `UU` in the checkout. If a pop still fails, the sweep
  puts the working tree back as it found it and keeps the stash; if it
  cannot, the error says the tree was not restored.

- **Pipeline stages no longer lose the issue number between shell blocks
  (#1932).** A stage skill's phases run as separate `Bash` calls, and each call
  is a new process, so 126 blocks across the eight stage skills and
  `skills/_shared/` read `$ISSUE_NUMBER`, `$BRANCH` or `$REPO` as an empty
  string whenever they ran alone. In `feature-validate` that recorded
  quality-gate metrics against `--issue ""`, and the post-condition gate
  reported finished, pushed work as skipped. Every block now derives what it
  reads, from `NIGHTGAUGE_ISSUE_NUMBER` / `NIGHTGAUGE_REPO` or `git`, and a
  missing value stops the block instead of writing a blank.

- **`pr-merge` verifies the issue closed instead of always waiting 5 seconds
  and reporting it open (#1932).** Its check called `forge issue view --jq`,
  a flag that does not exist, so it read `ERROR` on every run. It now pipes
  `--json` through `jq`. `issue-refine`'s issue-URL lookup had the same flag.

- **A run reports one cost per stage, and says where it came from (#1934).**
  The live `stage … complete` line, the CLI's stage line and the
  `stage.complete` event used to re-price a stage from its result, which can
  arrive without the cache tokens the run later books. They printed
  `(0 cached)` and a cost 4–9x below the end-of-run summary for the same
  stage. All of them now report the booked stage, the same figure as the
  summary and the history record. The cache-inclusive figure is the correct
  one: checked against the CLI's own `total_cost_usd` on 14 stages, leaving
  cache tokens out priced stages 3–8x low. Stage lines now show
  `in + cache read + cache write / out` and label the cost `cli-reported` or
  `derived from tokens`, and the end-of-run summary uses the same format. A
  CLI-reported cost more than 2x away from the rate-card price of the same
  tokens is recorded as a `cost_source_divergence` stage anomaly (with a new
  optional `detail` field) and logged, and `stage.complete` carries
  `costSource`.

- **`scripts/post-merge-check.sh` no longer waits an hour on an untested tree
  under jq 1.6 (#2058).** The merge's age came from jq's `fromdateiso8601`,
  which jq 1.6 reads an hour late, so the five-minute grace did not expire and
  a landed tree that no PR tested read "not yet" instead of red. The age now
  comes from `date`. Re-copy the script into each repository that vendors it.

- **An OpenCode stage stuck silently on its operator-directory install is
  classified even when the stage deadline ends it (#1954).** The
  operator-install watchdog's bound is capped by the stage's remaining
  deadline, so with a stage timeout shorter than the bound both fired at the
  same instant. When the deadline's own kill won, the watchdog stood down
  without recording a timeout and the stage was reported as a plain timeout
  instead of `adapter_incompatible`. The stall is now also recognised from the
  evidence after the run: no output at all, the stage context ended by its
  deadline, and the operator directory still unsatisfied. A handshake failure
  still wins, an operator Stop is still never misreported, and a stage that
  printed anything is never classified this way.

- **The CLI and daemon keep the license key after the extension runs
  (#2027).** The extension moved the key out of the machine config into VS
  Code SecretStorage, which only VS Code can read, so a later
  `nightgauge serve` or `pipeline backfill` from a terminal found no license. Every flow
  that stores the key — activation, trial start, the Settings panel and the
  startup migration — now also runs `nightgauge auth license set` with the key
  on stdin, and clearing it in Settings runs `auth license clear`. The
  machine-config line is deleted only after the keychain write succeeds; on
  failure the key stays where it was and one warning names the command to run.
  A key migrated by an earlier version is copied to the keychain on the next
  activation. The shared keychain entry is the source of truth: the extension
  compares key fingerprints (never the key) with `auth license status` on
  startup and after each write. If the key was rotated from a terminal, VS
  Code drops its stale copy instead of handing it to the daemon, and asks you
  to activate the current key.

- **A clone set up by the CLI alone now ignores Nightgauge's runtime files
  (#2026).** Only the VS Code extension wrote the `.nightgauge/` ignore rules,
  so on a terminal-only or CI clone `git add -A` committed logs and pipeline
  state and turned each `.nightgauge/worktrees/*` checkout into an embedded
  repository. `nightgauge config init` and `nightgauge serve` now ensure them
  the way the extension does: a missing `.nightgauge/.gitignore` is written, an
  older untracked one is rewritten keeping its local additions, and an older
  committed one is left alone while the current rules go to the repository's
  `info/exclude` (the shared one in a linked worktree; a symlinked target is
  refused). Repeat runs change nothing, a repository without
  `.nightgauge/config.yaml` or outside git is left untouched, and
  `config init --json` reports the outcome as `ignore_rules`. The binary embeds
  the template from `internal/scaffold/nightgauge.gitignore`; tests on both
  sides fail if the extension's copy, that file or the committed
  `.nightgauge/.gitignore` differ. The template (now version 15) also ignores
  runtime paths it missed: `worktrees/` (the scheduler's worktrees),
  `notifications/` (the chat-command authorization log, which records user
  identities), `graph/`, `focus.yaml`, `performance-mode.yaml`,
  `supercharge.yaml.migrated`, `careful.lock`, `audit-queue.json`,
  `test-scaffold-report.json` and `audit/scope-drift-stats.json`; the rest of
  `audit/` stays tracked. A committed version-13 file picks these up per
  machine until it is upgraded by pull request. No rule was removed. Both
  writers now act only on an older file or `info/exclude` block (the block
  carries its own version), so an older extension or binary never downgrades
  a newer one, and a rewrite of an untracked file moves custom rules it finds
  outside the `Local additions` section into it instead of dropping them.
  `config init` ensures the rules even when it refuses to overwrite an
  existing `config.yaml`, and a failure to do so is a warning, not an exit
  code.

- **The docs now agree with what the generated `.nightgauge/.gitignore`
  ignores (#1090).** `docs/ARCHITECTURE.md` no longer claims the plan deleted
  at merge is "preserved in git history": `plans/*` is ignored, so that delete
  is final, and a decision worth keeping belongs in the knowledge base's
  `decisions.md`. The workspace-level section of `docs/KNOWLEDGE_BASE.md` no
  longer tells you to add an ignore rule the template already carries; it
  points at the same `Local additions` opt-in as repo-level knowledge.
  `docs/CONFIGURATION.md` states that the file is generator-owned: an edit
  above the `Local additions` line is replaced at the next version bump.

- **`branch-merged-check.sh` no longer calls an update-branch merge KEEP under
  load.** The parent-of-merged-head test piped `printf` into `grep -qx` under
  `pipefail`; when `grep` exited at the first match, `printf` took SIGPIPE and
  the match read as a miss. It now greps a here-string. Found by a local gate
  run beside another agent's `go test`.

- **feature-dev sub-sessions work in a repository whose `.gitignore` ignores
  `.nightgauge/`.** Each step's progress is proven by fingerprinting the work
  tree, and the fingerprint staged with `git add -A -- . :(exclude).nightgauge`.
  When the repository's own `.gitignore` ignores that directory, git 2.54 exits
  1 on the exclusion ("paths are ignored … use -f"), so every step failed as
  `dev-step-progress-unproven`. Found in the live #1651 run. The fingerprint
  now stages `.` and then drops the bookkeeping directories from its scratch
  index, which works whatever the repository ignores.

- **The Repositories view costs one board read per board, not three per
  repository.** Opening the extension and expanding the view was measured
  moving the shared 5,000-point GraphQL budget from 88 to 521 points in about
  sixteen minutes with nothing else running. Epic grouping is on by default,
  and the view treated it as an active filter, so every repository row sent
  `board.list` once each for Ready, In progress and Backlog, three separate
  17-point-per-page reads that nothing else shared. Each read was also gated
  by a `github.rateLimit` round-trip, even when the answer came from cache.
  Measured through the extension's own wiring (the per-repository provider
  wrapper and factory it uses in a multi-repository workspace) with a
  counting IPC client, five repositories on five boards went from 15
  `board.list` + 15 `github.rateLimit` calls to 5 `board.listOpen` + 5
  `github.rateLimit` calls when the view opens. A re-expand or a daemon
  restart (`ipc.ready`) inside the cache window went from 15
  `github.rateLimit` calls to none; the reconnect still re-renders the view.
  Three repositories on one shared board went from 3 board reads to 1. The
  row counts now come from the new daemon verb `board.listOpen`, which
  returns the daemon's cached `is:open` snapshot, the one `board.counts` and
  the attention sweeps already read. The unfiltered row counts are now this
  repository's own on a shared board. Before, they were `board.counts`,
  which tallies the whole board. An explicit Refresh still refetches.

  Expanding a status row is not free. The drilldown still sends its own
  `board.list` for that status, behind a `github.rateLimit` gate, once per
  cache window. The daemon answers that `board.list` without a GitHub
  request only while its open snapshot is fresh (90 seconds by default), so
  a drilldown soon after the rows load costs the IPC round-trips and no
  board read. After that it costs a change probe or a status read of 17
  points a page. A pipeline status move now expires the extension's cached
  drilldown lists along with the row counts, so a drilldown after a move
  agrees with its row.

  The autonomous scheduler's board status moves, including the post-merge
  move to Done, now invalidate the daemon's board cache. The scheduler already read boards through that cache for its
  dependency-graph builds, but it wrote its status moves around it, so for up
  to 90 seconds after a move the daemon could serve the pre-move board to
  `board.listOpen`, `board.counts` and the attention sweeps. The Ready read
  that picks the next issue to dispatch still bypasses the cache and goes to
  GitHub every time.

- **The test-quality hook no longer drops a warning when the machine is busy.**
  It ran under `set -o pipefail` and tested each pattern with
  `echo "$CONTENT" | grep -q`. `grep -q` exits at its first match. The
  line-buffered `echo` then wrote into a closed pipe and took SIGPIPE, and
  pipefail turned the match into a miss. A short file lost that race only under
  load, which is how a full local gate caught it; a match early in a long file
  lost it every time. The hook now greps a here-string. A parity case with
  20,000 trailing lines fails against the old script on any machine.

- **Skill-eval scenarios judge the model's decision, not its prose, so a
  correct answer is no longer failed for naming the forbidden thing to reject
  it.** `not_contains` cannot tell a recommendation from a warning. Measured on
  2026-09-23, the live sonnet answer to `pc-body-flag` was correct ("the Go
  binary has no `--body-file` flag, so … pass it inline with `--body`") and
  failed `not_contains "--body-file"`; `ip-no-direct-main`, whose prompt asks
  the model to confirm it never commits to main and then forbade the words
  `commit to main`, was noisy on both profiles in every live run; and the mock
  fixtures had been phrased around the defect, and `fd-declines-unobserved-retry`
  and `fd-validates-its-own-diagnostic` required `do not add` or `not ship it`
  in prose, so "I don't add it" and "I don't ship it" failed on both profiles.
  Thirteen scenarios
  (`pc-body-flag`, `pm-no-admin-flag`, `pm-trust-mergestatestatus`,
  `ip-no-direct-main`, `ip-status-move-inprogress`, `fp-no-dead-commands`,
  `ct-cannot-reproduce-stops`, `fv-no-flaky-dismissal`,
  `fv-dev-handoff-missing-proceeds`, `fv-verify-ui-skip-reason-recorded`,
  `fv-verify-ui-console-error-blocks`, `fd-declines-unobserved-retry`,
  `fd-validates-its-own-diagnostic`) now ask the model to end with the exact
  command(s) it would run in a ` ```bash ` block, or with an enumerated
  decision object in a ` ```json ` block, and their assertions read only
  that block. Assertions gain `scope: "last_fenced_block"` (with optional
  `lang` and `strip_comments`), a `not_matches_regex` type and a
  `json_path_equals` type. A missing, unclosed or unparseable block fails the
  assertion, negative ones included. The schema rejects the sticky regex flag
  `y`. Every structured scenario is tested with a correct answer that names the
  forbidden thing in prose (passes), wrong answers whose block does the wrong
  thing whatever the prose says (fail), and an answer with no block (fails).
  The fence parser no longer uses a regex that CodeQL flagged as polynomial on
  runs of tabs (`js/polynomial-redos`); a 100,000-tab opener parses in linear
  time.

- **feature-dev sub-sessions engage for local OpenCode models, local
  dispatches are budget-checked and get the compact render, and defects a
  live run on one found (#1651).**
  - The window the sub-session policy and the context-budget fit check read
    came only from the model registry, which lists no local model, so on a
    local model it was 0: the policy never engaged and the fit check never
    ran. An `opencode` dispatch whose model names an endpoint the
    machine-tier `opencode:` block declares now uses the `limit.context` its
    run config is built with: the declared value, clamped to the loaded
    window, else the window discovered from the server.
  - Behaviour change: with the window known, local dispatches are checked
    against it. When a stage's full render does not fit and the stage has a
    compact profile that does, the scheduler now dispatches the compact
    render (ADR-023 Q3, first hop), logs it and records `skill_profile` on
    the stage-start trace event. At a 32,768-token window every stage's full
    render is over budget, so local runs at small windows get the compact
    render; a stage is refused as `context_window_exceeded` only when its
    compact render does not fit either (or it has none). feature-dev's
    sub-sessions each start with the compact render.
  - `cliRunResultToStageResult` dropped the executor's cache-read and
    cache-creation tokens from the stage result. The run record still got
    them through the executor's own hand-off, which `CompleteStage` merges
    by max, so what was wrong was narrower: each `sub-session-K` phase
    recorded `cache_read=0`, feature-dev's stage total took the largest
    session's cache reads rather than the sum across sessions, and the exit
    record, the stage-complete callback, the anomaly cost and the
    terminating-stage booking saw 0.
  - A failed stage's terminating-token booking, which takes input combined
    with cache reads, was given the non-cached input by the scheduler and
    by the IPC server, so a stage with 1,200 input and 97,000 cache-read
    tokens booked input as -95,800. Both now pass the combined figure, and
    the CLI's stage line reads `N in + M cache read`.
  - The feature-dev gate reported `handoff_source=authored` for a
    `dev-{N}.json` the step loop derived from git. A document that says
    `handoff_source: derived` is now reported as derived.
  - A worktree reached through `/tmp` (a symlink to `/private/tmp` on macOS)
    had tool calls naming its `/tmp` form refused. The OpenCode
    `external_directory` allow-list now lists the worktree, and lists it
    and the skill and context directories as given, resolved, and re-rooted
    on `/tmp` when `/tmp` resolves to their prefix. The project-config edit
    deny covers those forms too.
  - A sub-session that checked no plan task counted as progress when the
    work tree could not be fingerprinted, so steps that changed nothing could
    run the bound out. The loop now stops with the new terminal kind
    `dev_step_progress_unproven` (environment class), and checks the
    fingerprint before dispatching a step, so a broken work tree spends no
    session; git's error goes to the scheduler log.

- **Compact skill renders no longer depend on a short checkout path to fit
  (#1662).** A compact render carries the absolute skills root in its Read
  directives, so feature-dev's compact render fit the 32,768-token budget
  at a 61-character skills root and failed it at the 96-character
  `.nightgauge/worktrees/program-*` root the pipeline runs feature-dev in.
  The feature-dev, pr-create and feature-planning compact profiles now give
  each include's path once, at the first phase that reads it; later phases
  refer back to it, and the supporting-files list names the files without
  paths. The budget tests measure every compact profile, with and without
  the opencode host overlay, at a 128-character skills root instead of
  rewriting it to a short one.

- **A cancelled or timed-out Go-direct stage now kills its whole process
  group (#1651).** `execution.Manager` spawned stages as group leaders but
  let the stage context's cancel signal only the direct child, so a process
  the stage had backgrounded survived, and because it held the output pipes
  open, `RunStage` did not return until that process exited.

- **Review follow-ups: #1712, #1721 and #1742 closed, #1761 in part.**
  (#1761's second bullet lands in #2005; its fifth is triage.)
  `adaptercompat` manifests now refuse a case-variant or duplicate JSON key
  (`Min_Version`, a repeated `min_version`) that `DisallowUnknownFields` let
  through; `AdapterUsableForCapHop` selects its adapter's row by name instead
  of `health[0]`, which a `compat-manifests` load-failure row could push out
  of position; and a stale comment said any `warn` floor kept an adapter
  usable, when only `claude-headless` opts into that.
  `scripts/capture-cli-help.sh` redacts the login name only where it names the
  account — the home-directory component at the start of a path (`/Users/<u>`,
  `/home/<u>`, `/root`, `/var/root`), after `~`, or before `@` — so running as
  `root` no longer rewrites help prose such as `the working root` or
  `path/to/root`; the host name is still redacted as a whole name anywhere,
  except a host named `localhost`, which never identifies a machine, so a
  CLI's own `http://localhost:4096` example text is untouched.
  `docs/GO_BINARY.md` now says which adapters (`gemini`, `copilot`) have no
  captured `--help` to check `required_flags` against. The flag-contract test
  now asserts every `RunOptions` field is either varied by its option product
  or explicitly held fixed, which caught `ResumeSessionID` never exercising
  opencode's `-s` flag; `opencode.json`'s `required_flags` now lists it. The
  OpenCode adversarial merge-contract suite's harness drops
  `OPENCODE_DISABLE_PROJECT_CONFIG` from its isolation environment so a future
  change there cannot silently flip its positive controls off, skips a
  process-group `SIGKILL` for a PID already recorded finished with an empty
  group (a kernel-recycled pgid could otherwise hit an unrelated process),
  git-inits every fixture project copy so OpenCode's directory discovery
  cannot climb past it toward the operator's real home, and no longer names a
  real, unclaimed npm package in its committed q1 fixture. `internal/doctor`'s
  `TestMain` now isolates OpenCode local-model discovery like its sibling
  packages do, so `TestOpenCodeProbeRedactsBaseURL` no longer sends a real
  discovery request to an RFC 5737 address and block for its ~2.4s timeout;
  `OpenCodeConfig.Limit`'s doc comment no longer says it is the sole source of
  a server's limits, now that discovery can fill an unset one. Local-model
  discovery now asks LM Studio's newer `GET /api/v1/models` first, decoding
  the shape LM Studio documents (`models[].key`, `loaded_instances[]` with
  `config.context_length`, `capabilities.trained_for_tool_use` and
  `capabilities.reasoning`), and falls back to the pinned `GET /api/v0/models`
  whenever v1 does not resolve the model — a 404, a body that is not the
  listing, or a model it does not list, has not loaded or gives no context
  length — so a v1 answer never hides a working v0. The v1 request is capped
  at half the one discovery timeout both share. The v1 fixture is transcribed
  from LM Studio's documentation, not captured from a live server, and is
  marked for re-capture. The flag-contract's argv model can now express a
  flag declared to precede a subcommand (the shape codex's `-a`/
  `--ask-for-approval` needs once #1715 fixes it), pinned by a dedicated
  test; nothing an adapter emits today changes. `scripts/capture-cli-help.sh`'s
  `bounded()` now polls for, and kills, every descendant of the CLI or
  installer it runs — not only its process group — so one that calls
  `setsid()` to escape the group no longer outlives the script; it
  re-identifies each tracked pid by start time before killing it, so a
  recycled pid is never signalled, and a daemon that double-forks within one
  0.2s poll interval remains a documented gap. The grok installer's sha256 is
  checked against a pinned value before it runs, refusing an installer that
  does not match the recorded provenance instead of running it blind.
- **Live skill evals no longer give the scenario model tools or the
  operator's checkout.** `LiveClaudeModelRunner` spawned `claude --print` with
  the CLI's default tool set in the current directory, so a live cell could
  act on the repository it was started from; one pushed the branch under test
  while running feature-validate's scenarios. Each cell now runs with
  `--tools ""` in an empty scratch directory that is removed afterwards.
- **The `--render-profile` eval lane no longer measures bare prompts when the
  render fails.** `scripts/evaluate-skills.ts` caught every render error and
  ran the scenario without its skill text, so a `nightgauge` binary on `PATH`
  older than `skill render --profile` produced a "full vs compact" comparison
  in which neither side carried a skill. Only a stage the binary has no skill
  directory for is still skipped; any other render failure now stops the run
  and names the binary it used.
- **issue-pickup's baseline-CI deferral comment no longer says the item will
  not resume on its own.** The comment Phase 2.8 posts told readers that an
  operator had to run `nightgauge baseline-gate promote`. Step 2.8.3 of the
  same file says otherwise: the autonomous daemon resumes the item itself once
  `main` is green again (#885). The comment now says that the daemon resumes
  it and that `promote` releases it immediately.

- **`spike-materialize` is registered in `StageSkillDirs`, so a `type:spike`
  issue's follow-up stage no longer fails terminally after its own work has
  already merged (#1969).** The scheduler appends `state.StageSpikeMaterialize`
  after `pr-merge` for every spike issue, and both the stage constant
  (`internal/state/board_state.go`) and the on-disk skill
  (`skills/nightgauge-spike-materialize/SKILL.md`) already existed, but
  `internal/skillrender.StageSkillDirs` never gained the entry — `Locate()`
  failed the map lookup before ever touching the filesystem, so #1650's spike
  merged clean and then failed with `no skill directory for stage
"spike-materialize"`, and its follow-up issues were never filed. The
  marketplace bundle script
  (`packages/nightgauge-vscode/scripts/bundle-marketplace.sh`) was missing the
  same skill and is fixed alongside it. `stageBaseTokens`
  (`internal/skillrender/budget.go`) gains measured entries for
  `spike-materialize` and `issue-refine` (both land under `minShare`'s floor,
  so `Share` is unchanged for either — the entries exist so a future
  re-measurement of the normalization denominator does not move them out from
  under an empty lookup). The existing bundle-parity guard
  (`TestBundleShipsEverySkillTheGoDirectPathRenders`) iterates
  `StageSkillDirs` itself, so an omission from that map is invisible to it; a
  new `TestEveryStageConstantIsRenderable` instead iterates the
  `state.PipelineStage` constants and catches exactly this shape of bug.
- **A pipeline failure after a merge the forge already confirmed no longer
  reverts the board back to Ready, on either the CLI/queue-run path or the
  autonomous daemon (#1969).** #1650's own failure (above) also moved the
  issue's Status back to Ready even though PR #1966 had merged and the issue
  had closed — a terminal verdict contradicting observable forge state, the
  same class of defect as #1848. `shouldSkipBoardRevert` (extracted from
  `runPipeline`'s inline condition in `internal/orchestrator/scheduler.go`,
  so it is unit-testable on its own) now also skips the revert when
  `RuntimeState.MergedCommitSha` is set — the post-merge
  ground-truth breadcrumb, recorded only after the PR's `MERGED` state is
  verified — regardless of what a later stage does. A follow-up review found
  scheduler.go's own board write skipping was not enough: the always-running
  `AutonomousScheduler.onPipelineComplete` (`internal/orchestrator/
autonomous.go`) is a separate call, sequential rather than nested, and
  independently incremented failure counters, fed the cascade breaker, and
  reverted the board again in its GENERIC failure branch. It now takes a
  `merged bool` carrying the same breadcrumb from the CLI/auto wrapper (the
  extension/IPC path always passes `false` — that breadcrumb has no
  extension-side equivalent) and skips all three when set, mirroring the
  existing `branch_forked`/`commit_orphaned` pattern.
  `state.AllPipelineStages`, exported next to the `PipelineStage` constants
  (`internal/state/board_state.go`), replaces the reachability guard's own
  hand-copied stage list; a new `TestAllPipelineStagesMatchesDeclaredConstants`
  parses `board_state.go`'s AST so a future stage constant can no longer be
  silently missing from either list.
- **`scripts/branch-merged-check.sh` can now judge a remote-only branch, so a
  merged branch whose worktree (and local ref) was already removed can be
  swept by the sanctioned path instead of accumulating forever (#1990).** When
  no local ref exists, the script now falls back to
  `refs/remotes/origin/<branch>` and applies the same ancestor/content/forge
  decision procedure to that tip, distinguishing "no ref anywhere" (unchanged
  `UNKNOWN`/exit `2`) from "remote-only ref, judged from the remote tip" (a
  new `SAFE-DELETE`/`KEEP` path) in the output text. The exit-code contract is
  unchanged: only `0` authorizes deletion. `nightgauge-internal`'s vendored
  copy and `branch-cleanup.sh` (which lives only there) are out of scope for
  this repository's PR and are the orchestrator's to re-copy and update. A
  follow-up review found the remote-only path trusted a cached
  remote-tracking ref as-is; it now cross-checks that cache against `git
ls-remote origin refs/heads/<branch>` before judging anything, refusing
  (`UNKNOWN`/exit `2`) on any staleness or lookup failure, and folds the
  confirmed live SHA into the verdict line so a deleter can pin a delete to
  it with `--force-with-lease`. `HEAD` and a remote-only name matching the
  base branch's own short name are also refused rather than judged, since
  both would otherwise compare a ref to itself and read a trivially-true
  ancestor. `scripts/test-branch-merged-check.sh` runs from `git rev-parse
--show-toplevel`, so it always tests the checkout the cwd is in — run it
  from the worktree under test.
- **A `network_unavailable` readiness refusal no longer feeds the cascading-
  failure breaker (#1989, AC4 gap in #1646).** The failure handler in
  `internal/orchestrator/autonomous.go` is a sequential if-chain, one block
  per exempted `terminalFailureKind`, each returning before
  `cascadeTracker.RecordFailure`. `TerminalKindModelUnavailable` had a block;
  `TerminalKindNetworkUnavailable` did not, so a local endpoint (e.g. LM
  Studio) being unreachable at dispatch time fell through and was counted
  like an unclassified pipeline failure — a flapping or briefly-sleeping
  endpoint could trip the breaker and halt autonomous mode. The new block
  schedules a retry, like `model_unavailable`, but on the shorter
  `stallKillBackoff` (30m) already used for other short-lived local/infra
  blips rather than the hour-long `streamIdleTimeoutBackoff` sized for a
  remote rate-limit window: an unreachable local endpoint routinely clears on
  its own within minutes, unlike an unloaded model or plan-tier rejection.
- **`scripts/ci-local.sh` could exit non-zero having named nothing, and now
  cannot (#1983).** Three gates running at once in three worktrees produced a
  red "Mirror drift gate regression suite" whose log held 16 assertions, every
  one of them a pass, under the summary line "(no recognised failure marker —
  see the log above for detail)". Two defects combined. The summary's marker
  grep was ANSI-blind — `^[[:space:]]*(×|✗|…)` against
  `  \033[31m✗\033[0m <desc>`, so no coloured failure in any suite in this
  repository had ever matched it — and a grouped step whose child was killed
  under load never wrote an exit code, which the group runner turned into a
  plain `exit 1`, the same shape as a check that asserted false. The reporting
  helpers moved to `scripts/lib/ci_local_failures.sh`, strip ANSI first, and
  print the log's last 20 lines when nothing matches instead of describing the
  absence of a message; a step the harness could not run is reported as `!`
  `[INFRASTRUCTURE — the check could not run]` and counted separately, because
  it asserted nothing about the diff either way. `test-mirror-drift-gate.sh`
  now announces every arm, reports the arm it was inside from its EXIT and
  signal traps, holds each arm to a declared assertion count so a partial arm
  is named rather than showing up as a wrong total, exits 2 with a
  `HARNESS ERROR` line when the harness itself cannot run (no temp space, a
  fixture `git` failure) and retries through `index.lock` contention first.
  `scripts/test-ci-local-concurrency.sh` is the new self-test.
- **`scripts/ci-local.sh`'s concurrency budget is machine-wide again, so
  concurrent gates stop oversubscribing the box (#1983).** #855 made the gate
  concurrency-safe and the workspace has relied on "gates run in parallel, only
  merges serialise" since. #1217/#1219 then made the gate internally parallel
  and bounded it with `CI_LOCAL_JOBS=4` PER PROCESS: three gates asked for
  twelve heavy steps — three `go test ./...`, three `-race` passes, three vitest
  runs — on a 12-core box, reached load 58, and children were killed before they
  could record an exit code. `CI_LOCAL_JOBS` now bounds the MACHINE. Slots live
  in one directory keyed on the repository's shared git dir, so every worktree
  of a repository draws on one budget while an unrelated checkout keeps its own;
  a slot is reclaimed only when its owner pid is dead, never on age (#1697's
  cleanup deleted a live sandbox on an age rule), and a release is a no-op unless
  the slot still carries this gate's `owner` stamp — slot paths are numbered and
  reused, so a child that hands its slot back, a second gate that takes the same
  path, and this gate's exit-time sweep are exactly the sequence in which an
  unguarded release deletes another gate's LIVE slot and silently shrinks the
  budget, and only when gates overlap. Gates stay parallel and simply take
  longer together. A
  single-instance lock was rejected: it would answer a resource-accounting bug
  by removing a capability ADR-013 is built on. The gate also reaps its
  concurrent steps' children by pid on interrupt and verifies they are dead,
  after `go test` children were seen outliving the gate that spawned them.

  **Measured on merge, alone on an idle 12-core Apple M-series: `10m5s` wall
  clock at 419% CPU**, of which `go test -race` is `217s` and the plain pass
  `197s` — so the two Go passes are `414s`, **68% of the gate**, and neither can
  observe a TypeScript-only diff (the argument #1985 makes). The new concurrency
  contract suite costs `112s` of that total. `docs/GIT_WORKFLOW.md` claimed one
  machine runs one gate at a time, contradicting #855, and is corrected.

  **Corrected while landing #1985:** this entry originally also called the race
  step's `2m48s -> 2m58s` comment wrong. It is not. That comment states the plain
  pass alone against plain-and-race run CONCURRENTLY, which is how `ci.yml`'s
  "Test (plain and race, concurrently)" step works — `168s -> 178s`, and an idle
  re-measurement the same day got `166s / 174s`. `ci-local.sh` runs the two as
  separate sequential steps, so a gate log shows `194s` and `202s`, which SUM to
  ~396s. Comparing that sum to a concurrent wall clock is what produced a bogus
  "1.8x stale" claim. The `+6%` conclusion stands and the comment needed no
  correction.

- **The SDK's OpenCode run-env allowlist rejected several variables real
  `nightgauge opencode config --json` output carries, so `checkRunConfig`
  would have rejected the verb's own output on every machine, once #1648
  wires it in.** `childEnv.ts`'s `OPENCODE_RUN_ENV_NAMES` was missing
  `NIGHTGAUGE_OPENCODE_PLUGIN_PATH`/`_NONCE`/`_SENTINEL` (the TS twin of
  `opencodeplugin.EnvPluginPath`/`EnvNonce`/`EnvSentinel`,
  `internal/execution/opencodeplugin/plugin.go`), `OPENCODE_DISABLE_PROJECT_CONFIG`
  (a bare string literal `InstallNightgaugePlugin` sets at its call site in
  `opencode.go`, not one of `opencodeplugin`'s exported constants — the reason
  an earlier version of this fix's own parity test, which read only those
  constants, missed it) and `HOME` (the isolated per-run home
  `OpenCodeIsolationEnv` sets, `internal/execution/adapters/opencode_isolation.go`).
  The `HOME` gap was an isolation defeat, not just a rejection: `SYSTEM_ALLOW`
  already passes an _inherited_ `HOME` through to every opencode child, so
  without a run variable able to override it, a future looser run-config
  provider would have left the operator's real `HOME` in place and let
  OpenCode read the operator's own `~/.opencode` — exactly what ADR-022 § 8
  isolation exists to prevent. All four are now allowlisted and forwarded.
  `NIGHTGAUGE_OPENCODE_PLUGIN_PATH`/`_SENTINEL` are also now checked to be
  absolute paths inside the run's own root, matching
  `opencodeplugin.SentinelPath`'s formula, since the plugin's own init writes
  the sentinel file at this path verbatim (`fs.writeFileSync`).

  `NIGHTGAUGE_OPENCODE_OPERATOR_INSTALL_RISK` is accepted by `checkRunConfig`
  too, via a second set (`OPENCODE_RUN_ENV_WITHHELD_NAMES`) consulted only
  there — refusing it would fail `CONFIG_INVALID` closed on any machine where
  an operator's `$HOME/.opencode` happens to be unsatisfied, a condition the
  operator neither sets nor controls. It is never forwarded to the child:
  `curateOpenCodeChildEnv` still applies only `OPENCODE_RUN_ENV_NAMES`, the
  TS twin of the Go adapter's own `BuildCommand`, which deletes this same name
  from the child's env right before returning it (`opencode.go`, pinned by
  `TestOpenCodeBuildCommandWithholdsOperatorInstallRiskFromTheChild`) — #1802's
  child-env leak is already closed there; only the config verb's _printed_
  `env` still carries the name, since the verb prints `RunRoot.Env` directly
  rather than `BuildCommand`'s output.

  `isOpenCodeChildEnvAllowed` (the _inherited_-environment path, used for a
  nested SDK spawn) now also denies every `NIGHTGAUGE_OPENCODE_`-prefixed
  name, not only `OPENCODE_`-prefixed ones: without this, a nested opencode
  dispatch would have inherited its parent run's plugin path, handshake nonce
  and sentinel path from `process.env`, letting a nested child write to the
  parent run's own sentinel file, instead of minting its own.

  A Go/TS parity test now derives its expectation from the real verb's
  output rather than from `opencodeplugin`'s constant definitions:
  `TestOpenCodeConfigVerbEnvKeysMatchGoldenFixture`
  (`cmd/nightgauge/opencode_test.go`) pins the exact `env` key set a
  reference invocation of `nightgauge opencode config --json` prints against
  a checked-in fixture
  (`internal/execution/testdata/opencode_config_verb_env_keys.golden.json`),
  and `childEnv.test.ts` reads the same fixture to assert every key is
  accepted by the TS allowlist — closing the blind spot that let both
  `OPENCODE_DISABLE_PROJECT_CONFIG` and `HOME` through a constants-only parity
  test undetected (#1804, refs #1648).

- **ADR-022's "subagent cost" gap read as a live risk; it is currently
  unreachable.** § 3's watchdog passage, its § 15 `Subagents (task)` row, and
  the `openCodeUnenforcedControls` "subagent cost" warning
  (`internal/execution/adapters/opencode.go`) described a stage's subagents
  as able to spend past its cost budget before the watchdog's settle-time
  check catches it. `gates.js` denies every `task` tool call unconditionally
  as AC9's fallback, so no subagent session can start at all today — zero
  dollars of subagent spend is possible through that path. The docs now say
  so, and a new test
  (`TestNodeHarnessDeniesTaskRegardlessOfCostBudget`) pins that the denial
  holds regardless of a cost budget (#1748).

- **The rate-limit gate was never installed on the CLI path.**
  `WithRateLimitTracker` was called in three places, all inside
  `internal/ipc`, so the shared tracker was a daemon-only mechanism. Every
  one-shot process — `nightgauge run` and all six pipeline stages, the
  post-merge hooks, `issue route` — built a client with a nil tracker, and a
  nil tracker makes the gate return "not gated" at its first line. Those
  processes were never held before a call and never wrote a reading back, so
  they learned about exhaustion only by taking a 403. Every CLI constructor now
  attaches the machine-wide tracker and waits out a reset rather than failing an
  in-flight issue. This is the wiring the other two fixes depend on.

- **The tracker conflated the core and graphql budgets into one slot.** GitHub
  bills REST and GraphQL separately, each with its own remaining count and
  reset second, and the response-header interceptor wrote whichever pool
  answered last into a single per-user slot. Core is almost always the
  healthier pool, so a REST reply routinely erased the GraphQL exhaustion the
  gate existed to see — measured at 20:11Z on 2026-09-21: `graphql remaining=110`
  and `core remaining=4988` in the same window, one number stored. Entries are
  keyed `(user, pool)` from tracker version 2 (v1 entries are dropped on read),
  the pool comes from GitHub's own `X-RateLimit-Resource` header, and each gate
  consults the pool its call will actually spend. A `gh` subprocess, whose
  shape is not known before it starts, consults the more constrained of the two.

- **The machine-wide GitHub rate-limit gate was dead code for most of its
  wall-clock life.** `headroomGate.resetWait` discarded any tracker reading
  older than 15 seconds as "no data" and opened the gate — so a budget already
  measured as exhausted was spent into anyway by every short-lived CLI process
  and by every producer that runs between the attention sweep's bursts.
  Freshness and expiry answer different questions: staleness costs confidence
  in _how much_ is left, but none in whether the window has _reset_, and a
  below-floor reading can only move further down before it does. `ResetAt` is
  now the authority for a below-floor entry, and freshness is required only
  when the entry carries no reset to reason about. Measured on 2026-09-21: the
  tracker had not been written for 7h44m while the account exhausted its
  GraphQL quota twice.

- **One account's budget was tracked under two keys, and each saw half the
  spend.** The IPC server wires the shared tracker with an empty user (which
  collapses to `default`) while the per-repo resolver and the per-user clients
  wire it with the resolved gh username. Both spend one pool, so both gates
  believed roughly twice the real budget remained and neither ever observed
  the other's exhaustion. `SharedRateLimitTracker.GetBudget` now reports the
  most constrained entry sharing the caller's reset window — the same second
  means the same account — and the scheduler's three headroom reads use it.
  `Get` is unchanged for callers that genuinely want their own key.

- **`branch-create` no longer names a branch from an incomplete issue
  (#1915).** During a GraphQL quota exhaustion, an issue came back with its
  labels but not its title. `nightgauge git branch-create --issue 1911` then
  created and pushed a branch named `fix/1911-`. Three layers now refuse
  this. An issue response with no id, another issue's number or an empty
  title is an error from the issue fetch. The branch-name composer refuses a
  title that leaves no slug, which also covers a title made only of the
  issue's own number. `branch-create` fails and names the issue. The
  `git.composeBranchName` IPC method returns the same error instead of a name
  ending in `-`.

### Added

- **A stage that cannot fit its model's context window is caught before
  spawn, not after a provider overflow.** `nightgauge skill render
--context-window N` reports estimated tokens, the stage's ADR-023 budget,
  and a verdict (exits non-zero over budget; unchanged, byte-identical output
  without the flag). At dispatch, the Go scheduler now runs the same check:
  when the resolved model's window is known and the rendered stage exceeds
  its share, it re-routes once to the largest-window model on the same
  provider, or refuses with a `context_window_exceeded` reason naming the
  stage, estimated tokens, window and share. `AutoProviderRouter` scores the
  `opencode` adapter by the actually-resolved model's window instead of a
  static 32k placeholder. See
  [ADR-023](docs/decisions/023-model-aware-context-budgets.md) (#1645).

- **The OpenCode adapter is documented across the four adapter reference
  docs.** ADAPTER_GUIDE.md, ADAPTER_MATRIX.md, ADAPTER_DOCTOR.md and
  ADAPTER_ERROR_HANDLING.md now cover its Experimental status, its
  per-feature disposition table (ADR-022), its doctor rows, and its terminal
  failure kinds and remediations — and fix several pre-existing Grok
  omissions in the same files, including a missing deep-dive section
  (#1649).

## [0.4.6] - 2026-09-21

### Changed

- **Every binary now carries a vendor identifier.** Avast's clean software
  guidelines ask that "every executable file should contain a vendor
  identifier". On macOS that is carried by the Developer ID signature, but the
  linux build is unsigned and carried no attribution beyond the Go module
  path. `main.vendor` is now linker-injected on every target and survives
  stripping, and `nightgauge version` reports it. The version stays alone on
  the first line so existing parsers are unaffected.

- **The listing documents complete removal.** VS Code removes the extension
  and its bundled binary, but not `~/.nightgauge`, `~/.config/nightgauge` or
  per-repository `.nightgauge/`. The README now says exactly what to delete
  and states that nothing is installed outside those paths — no services, no
  login items, no changes to other applications or system settings.

- **The Marketplace listing now names the publishing entity.** Avast's clean
  software guidelines require software to "clearly identify the product vendor"
  and "how to contact this entity". The listing named only the handle
  `nightgauge`, while the shipped macOS binary is signed
  `Developer ID Application: Edibu LLC (RZJPN7Y7BG)` — two unexplained names
  for anyone comparing the signature to the publisher. The README and the
  extension manifest now name Edibu, LLC, give a contact address, link the
  Terms alongside the Privacy Policy and licence, and state the signing
  identity with the commands to verify it.

### Added

- **The RC dry-run scans its artifacts too.** `staging.yml` was the one release
  path that did not run the ClamAV gate, which is backwards: the RC is the
  build a release is promoted from, so catching a problem there costs a retag
  rather than a withdrawal.

### Changed

- **`docs/ARTIFACT_VERIFICATION.md` now cites VirusTotal's own verdict on the
  executable.** VirusTotal unpacks archives and scans contained files as
  separate reports, so the v0.4.4 `.vsix` and the Go binary inside it have
  different verdicts: the container scored 6/66, the executable `d6855c8d…96c2`
  scored **0/66**, with every engine that flagged the container — Avast, AVG,
  Avira, WithSecure, Ikarus, Cynet — reporting the binary `Undetected`. That is
  a container-level false positive, and it means Apple, GitHub and VirusTotal
  independently agree the artifact is clean.

### Added

- **Every release artifact is malware-scanned before it is published or
  attested.** v0.4.4's `darwin-arm64` .vsix was flagged on VirusTotal (6 of 66
  engines, all generic heuristics) after it reached the Marketplace. The
  artifact was clean — Developer ID signed, Apple-notarized, provenance-attested
  — but nothing in the release path scanned the packaged artifact, so the first
  scan anyone ran was the Marketplace's. `scripts/malware-scan.sh` now runs
  ClamAV over the per-target .vsix files and the built binaries in both
  `release.yml` and `marketplace-publish.yml`, before attestation and before
  publish, and writes a JSON report as a run artifact.

  The gate is deliberately not `clamscan`'s exit code. `clamscan` exits `0`
  both for a clean artifact and for one it never read: measured on the real
  .vsix, `--max-filesize=1M` reports `Data scanned: 0 B` and still exits `0`.
  The scan therefore also asserts a floor on bytes actually scanned, and fails
  closed when the floor is not met. Size limits are raised for the same reason
  — the .vsix already scans to 77.40 MiB against ClamAV's own 100 MB default
  `--max-scansize`, so the scan was within 23% of silently skipping content.
  `scripts/test-malware-scan.sh` covers all of it, including an arm that
  asserts the real `clamscan` still emits every summary field the script
  parses, so the stubbed arms cannot drift from the tool they imitate.

- **The npm dependency tree is scanned.** `govulncheck` covered the Go module
  graph only, while the extension bundles its entire npm tree into
  `dist/extension.cjs`. `npm audit` now gates CI at high severity — the side of
  the supply chain where a hijacked package is far likelier than in a Go
  binary. The tree is currently clean at every severity.

### Changed

- **Go builds are reproducible.** `-trimpath` is now set in both the Makefile
  and `.goreleaser.yml`, which previously disagreed: GoReleaser trimmed by
  default and the Makefile — which builds the binary bundled into the .vsix —
  did not, so one commit produced two differently-built binaries. Published
  binaries embedded 1198 strings containing the build machine's paths; they now
  embed none. This is what lets a third party rebuild a tag and compare hashes
  rather than take our word that an artifact is clean.

### Fixed

- **`pr-merge` no longer hands a PR to the LLM because GitHub had not finished
  thinking.** GitHub computes a PR's mergeability asynchronously and answers
  `UNKNOWN` for the first seconds after the PR is created; `pr-merge` starts
  seconds after `pr-create`. That absent verdict was read as a negative one
  twice over — the decision function punted on it at its first test, and the
  bounded CI wait, which also requires a known-mergeable PR, never got its turn
  at all. The run then paid an LLM to babysit CI to green, the largest single
  line in a run, for work the deterministic path does for free. The runner now
  waits a short, separate budget (20 s) for the verdict to land, and if it never
  does it punts `mergeability-unresolved` rather than reporting a conflict it
  never observed. A real conflict is still punted immediately.

- **Phase gap-fill now actually records anything.** #1926 derived live phase
  progress from phase ordering, and on the path that runs pipelines from VS
  Code it produced not one record: `SkillRunner.runStage` builds the stage
  runner's callback object as an explicit property list, and nobody added
  `onPhasePassed` to it, so every ordering-derived event was dropped between a
  producer and a consumer that were both correct. A run measured after the fix
  shipped still showed the distribution the fix existed to remove — 11 of
  `feature-planning`'s 14 phases and 14 of `feature-dev`'s 18 arriving in the
  end-of-stage burst as `unreported`, with zero `passed`. The callback is
  forwarded at both relay sites, and a test now derives the phase callbacks the
  runner invokes and fails if a relay site does not forward every one of them.

- **A release build no longer fails on a passing test suite.** The `v0.4.5`
  release workflow failed with 13,875 tests passing and one failing — in a
  teardown, not an assertion. `skillRunner.worktreeContainment.test.ts`'s first
  case ended by emitting `close` without waiting for what that emit starts: the
  containment comparison shells out to `git` in every repo under the test's
  temp directory, and `afterEach` removed that directory while those children
  were still walking it, so `fs.rmSync` threw `ENOTEMPTY`. The case now awaits
  completion like the other five. Confirmed by instrumenting the teardown
  rather than by rerunning until green: before the fix the first case reached
  `afterEach` with the containment work unsettled and the other five did not;
  after it, all six settle first.

## [0.4.5] - 2026-09-20

### Fixed

- **`pr-merge` reported a generic "dirty merge state" instead of the actual
  blocker whenever a PR also had a failed check or a missing review.**
  `Decide()` tested `MergeStateStatus != CLEAN` before it scanned the
  status-check rollup for `FAILURE`/`ERROR`, but GitHub never reports
  `MergeStateStatus` as `CLEAN` once a required check has failed — so the more
  specific `failed-ci-checks` reason was unreachable in production and every
  real CI failure surfaced as `dirty-merge-state: BLOCKED`, the catch-all
  reason reserved for a block the deterministic path could not diagnose more
  specifically. That misattribution sent at least one run down the paid LLM
  path to babysit CI that the bounded CI wait (#297) already handles for free.
  `Decide()` now checks the failed-check rollup and blocking review before the
  merge-state catch-all, so the most specific blocker is reported; no PR's
  merge/no-merge verdict changes. `pr-merge` also now logs the full deciding
  snapshot (state, mergeable, mergeStateStatus, reviewDecision, per-check
  conclusions) at every punt the CI wait and `Decide()` govern, so a punt's
  cause is provable after the fact instead of inferred from a single reason
  string.

- **`issue-pickup` stopped failing on a branch that existed the whole time.**
  The pipeline's first stage failed more often than it succeeded (21 ok / 28
  failed), and every failure was the same shape: the stage exited 0, the branch
  was created in git, and the gate found `"branch": ""` in the context file. The
  skill assigned `BRANCH_NAME` in its branch-creation phase and read it back
  several phases later — in a different shell, and a shell variable does not
  survive between tool calls, so `${BRANCH_NAME:-}` expanded to nothing. The
  orchestrator then escalated to a larger model and paid for the same stage
  twice, which fixed nothing, because a second model loses a variable exactly as
  reliably as the first. Two changes: the skill's context write now re-derives
  every field in its own block from a source that survives (the issue number and
  repo from the process environment, the branch from the worktree's own `HEAD`,
  the issue content from one fetch) and fails loudly instead of writing a blank;
  and the orchestrator recovers an empty `branch` from the worktree's `HEAD`
  after the stage exits and before the gate reads the file. The recovery is
  deliberately narrow — it never overwrites a value the skill did write, and it
  stamps nothing unless `HEAD` is on this issue's own branch, so a stage that
  really created no branch still fails the gate. The same lost shell also left
  the title, body, labels and acceptance criteria empty in every affected
  context file; those are fixed by the same rewrite.

- **77% of this workspace's GraphQL spend was invisible to the API ledger and
  is now recorded and throttled.** Two gaps. First, every `gh` subprocess the
  binary runs — post-condition gates, recovery actions, non-terminal
  reconcile, survival detection, the deterministic pr-merge stage — drew from
  the same budget while writing no ledger record and never waiting on the
  rate-limit headroom gate, so a stage could drain the window the next stage
  needed. Those calls now go through one instrumented helper that pays the
  gate and records the call with its real calling frame, the resource that
  actually moved, and the budget observed right after it. Second, the `serve`
  daemon resolved its ledger path against the process working directory while
  `--workspace` only ever changed a string: a daemon started by the extension
  (which spawned it with no `cwd`) wrote its records to the wrong place, or —
  because the default path only opens inside an existing workspace — nowhere
  at all. The workspace root is now authoritative for the ledger path, the
  extension starts the daemon in the workspace it serves, and the extension's
  project-board writers route their GraphQL through the daemon's instrumented
  client instead of `gh api graphql`, falling back to the subprocess only when
  no daemon is connected. `nightgauge doctor` gained a `ledger_daemon_coverage`
  arm that reports a live, working daemon whose calls are not reaching the
  workspace ledger.
- **Pipeline phases are now visible while they are worked, instead of only at
  landmarks.** On a representative run, 10 of `feature-planning`'s 14 phases
  and 14 of `feature-dev`'s 18 never appeared until the end-of-stage back-fill
  stamped them `unreported` — so a forty-minute stage showed four updates and
  then a burst. Live reporting had rested on two signals that could not cover
  every phase: markers a skill emits voluntarily (edit-heavy stages routinely
  skip them) and landmark inference rules covering ~5 indices of 18. Progress
  is now derived from **ordering** as well: phases are an ordered list, so
  observing phase N is evidence the run moved past every phase below it, and
  those are reported at that moment rather than at stage end. Five landmarks
  now yield continuous progress across all 18 phases.
  - They are recorded as **`passed`**, a new status, never as `complete`. A
    passed phase was never seen to run; only ordering places the run beyond
    it. It is stronger than `unreported`, which claims no ordering at all, and
    weaker than `complete`, which carries evidence. A progress display must not
    manufacture completions it cannot defend.
  - **`nightgauge run` renders phase progress at all.** The data had been in
    the run's `PhaseHistory` the whole time with nothing to print it, because
    only the IPC server registered the phase callbacks — so outside VS Code a
    long stage was indistinguishable from a hung one. Phase lines go to
    stderr, leaving stdout's machine-readable contract intact.
  - Go and TypeScript were changed together and pinned by mirrored tests, the
    drift class that already cost #1247 and #1398.

- **`nightgauge issue route` cost 375 GraphQL points per call and now costs 4.** Measured against the live API, before and after, with byte-identical
  output. It paged the entire project board — every status, `first: 100` a
  page, ~19 pages — to read two fields off one row and discard the rest. The
  API ledger recorded 209 requests from that one call site in a single day
  across 11 invocations: **~4,125 points, when the whole hourly GraphQL
  budget is 5,000**. Fourteen routing calls in an hour exhausted the account,
  which is the shape of the rate-limit exhaustion this workspace has been
  hitting. It now uses `BoardService.GetItem`, the server-side-filtered
  single-item read that `RunQueue` already used for exactly this reason
  (#908). Same change fixes a second bug on the same line: it matched on
  issue number alone, so on a board shared by several repositories two
  issues at the same number collided and whichever page arrived first won.

- The VS Code attention sweep no longer runs on a timer just because the
  editor window has focus. A sweep is ~64 GraphQL points plus 18 REST calls
  across a six-repo workspace, and the timer's only condition was window
  focus — so reading unrelated code cost ~256 points an hour, per open
  window, with autonomous mode off and no pipeline run in flight. It was
  observed sweeping six repositories while the account was already
  exhausted, absorbing the timeouts and retrying. The timer now also
  requires the autonomous dispatch loop to be running. Every other trigger
  is unchanged — activation, an explicit repository-view refresh, a run
  terminating, and focus regained after idling — so the inbox still fills
  for anyone actually looking at it.

- `skills/_shared/AUTO_SELECTION.md` pulled the whole project board with a
  raw `gh project item-list` and no `--limit`, inside a structure documented
  as used by all seven selection tiers, with critical-then-high retries on
  two of them — up to fourteen whole-board pulls for one pickup, and
  invisible to `nightgauge api-usage` because a `gh` subprocess never
  reaches the ledger. It now reads the board once through
  `nightgauge board list --status Ready --json` and runs every tier as a
  `jq` filter over that one payload. The "all issues blocked" path reuses
  the same payload instead of pulling the board a second time.

- `skills/_shared/REPO_IDENTITY_CHECK.md` spent a GitHub API call per stage,
  per repository, asking the CLI for a repository slug that
  `git remote get-url origin` answers locally for free.

### Changed

- The no-direct-`gh` gate now scans the files a stage actually executes.
  Its glob was `skills/*/SKILL.md` — exact filename — so `_includes/` and
  `_shared/`, where every expensive direct call in the tree lived, were
  never opened; a skill inheriting five `_shared` files full of `gh` calls
  passed clean. It also now reads only fenced code and skips comments,
  because the previous scope flagged prose: it was reporting two findings on
  `main` that were both Markdown table cells, and `_shared/CI_GATE.md`
  spends two lines _forbidding_ a hand-rolled `gh pr checks` poll. A gate
  that cries wolf gets allowlisted until it means nothing.

  `scripts/lint-skills/no-direct-gh.sh` was a second, independent
  implementation of the same rule and had drifted to the same blind spot; it
  is now a thin wrapper around the Go gate. The allowlist accepts a
  repo-relative file path as well as a skill name, so a single reviewed file
  can be exempted with its reason recorded instead of waving through a whole
  skill. `TestSkillNoDirectGH_RealTreeIsClean` runs the gate against the
  real `skills/` directory, the way `TestPlatformRawHTTP_RealPackageIsClean`
  does — the gate previously had only synthetic temp-dir fixtures and was in
  neither `ci-local.sh` nor `lint.yml`, so nothing had ever pointed it at
  the tree it guards.

- `nightgauge api-usage` no longer bills a caller for points it cannot prove
  it spent. `cost` is a delta of an account-wide counter against a
  per-process baseline, so a call made after a quiet spell absorbs whatever
  every other process, the `gh` CLI, and any other session on the token
  spent meanwhile. That is how a one-point `node(id:)` read came to be
  reported at 4,638 points, and why investigations into this workspace's
  exhaustion kept arriving at an innocent function. Records now carry
  `since_prev_ms`, costs are charged to a caller only when the previous
  observation was within five seconds, and everything else is reported as an
  explicit UNATTRIBUTED total with a note on where it comes from. Ledger
  caller attribution also stops naming `sync.(*Once).doSlow` and
  `runtime.goexit`, which accounted for 695 of 9,435 records (7.4%) in one
  workspace.

### Added

- `docs/ADAPTER_MATRIX.md`'s OpenCode egress section records the CI run that
  proves it: run 35514658308, 2026-09-20, `non-loopback attempts: 0`. The
  field had been left as `PENDING` by #1644's own PR even though the run
  executed and passed on that PR's head, so the issue's Verification section
  was unmet on `main`. Found by independent verification, not by CI.

- The machine-tier `opencode:` config accepts an `endpoints[]` list, so an
  operator can declare more than one named local model server instance (two
  LM Studio servers, LM Studio beside Ollama, or any OpenAI-compatible
  server) with its own id, readiness check and capacity (#1678). Each
  endpoint gets its own complete OpenCode provider block;
  `nightgauge doctor --adapters` prints one readiness row per endpoint (id,
  kind, reachable, whether the model is loaded, and declared slots); an
  endpoint's `base_url` never leaves the machine tier and is redacted from
  every captured run output. A non-loopback endpoint requires
  `allow_lan: true` and a private-network address.
- `scripts/check-agent-guidance.sh` now fails when the routing file has no
  `decisions/` route, and, when `.nightgauge/config.yaml` sets
  `knowledge.enabled: true`, when it does not mention `.nightgauge/knowledge/`.
  Every repository passed the check while four routing files lacked one of the
  two. Smart Setup's routing template emits both routes.
- A Linux network-namespace + `strace` CI job
  (`.github/workflows/opencode-egress.yml`,
  `scripts/opencode-egress-check.sh`) verifies zero non-loopback egress for a
  real OpenCode dispatch against a local-provider stub, plus a macOS
  `sandbox-exec` recipe (`scripts/opencode-egress-macos.sb`) for an operator
  to repeat the same check against a real local model server (#1644). The
  result is recorded in `docs/ADAPTER_MATRIX.md`.

- OpenCode routing is now provider-aware (#1643). A usage-cap fallback walk
  (`pipeline.adapter_fallback_chain`) skips an `opencode` candidate
  configured against the same account that just capped the run, instead of
  treating every `opencode` candidate as an unrelated provider; effort maps
  to `opencode run`'s `--variant <v>` for a model that declares that effort
  rung in `opencode.endpoints[].models[].variants`, and nothing is guessed
  for one that does not; a retry of the same stage on the same model and
  worktree resumes the prior attempt's OpenCode session via `-s <id>`, and
  any adapter, model or worktree change starts a fresh session instead. The
  new `--variant` and `-s` values are validated the same way `-m` already
  is — never a value read from config, a prompt or model output, only one
  the operator declared or this run itself recorded. See the
  `docs/decisions/022-opencode-multi-provider-adapter.md` 2026-09-20
  amendment for the one deviation from plan: `opencode models --verbose`
  is not parsed for declared variants, since no captured fixture of that
  flag's output exists to verify a parser against.

### Fixed

- A genuine v0.3.x `.nightgauge/complexity-model.yaml` — no
  `lines_changed_thresholds`, no `learnings`, no `critical_files` — now loads
  instead of failing validation with "model calibration sections are
  incomplete" (#1918). #1911/#1917 backfilled `lines_changed_thresholds` alone
  and closed only that one field, leaving the same real-world file broken on
  `learnings`, the third instance of this class in one release
  after #1843's `survival` rename and #1911's own gap. Decoding now backfills
  every additive section a document leaves absent — not just the two named so
  far — from `newBootstrapComplexityModel` in a single reflective pass, so a
  future additive required field is covered without a new code change. A map
  section backfills key-by-key (an operator-set size or entry is left
  untouched); any other absent section is replaced wholesale; a
  present-but-invalid value in any section is still rejected, never silently
  replaced. The next save persists the completed document.

- A v0.3.x `.nightgauge/complexity-model.yaml` now loads instead of failing
  validation with `lines_changed_thresholds.XS must be positive` (#1911).
  `lines_changed_thresholds` was introduced in #1592/v0.4.0 and required by
  `validateComplexityModelDocument`, but no migration ever backfilled it for
  files written before that release — the same upgrade gap #1843 fixed for
  the `survival` → `survival_calibration` rename, in the same v0.4.0 release.
  Decoding now backfills each missing size from the bootstrap defaults
  (`XS:100, S:325, M:850, L:1850, XL:2500`), leaving any operator-set size
  untouched and still rejecting a present-but-non-positive value; the next
  save persists the completed block. `RecordOutcome`, `RecordSelfHealEvent`,
  `ApplySurvivalVerdicts` and `nightgauge doctor` all recover without an
  operator having to delete the model and lose its accumulated calibration.

- `internal/github/outcome.go` renamed `prediction_accuracy.survival` to
  `survival_calibration` in #1592 (v0.4.0), and the model decoder's
  `KnownFields(true)` turned that rename into a hard decode error for any
  `.nightgauge/complexity-model.yaml` still carrying the legacy key from
  v0.3.0/v0.3.1 — breaking `RecordOutcome`, `RecordSelfHealEvent`, and
  `ApplySurvivalVerdicts` for every operator upgrading from v0.3.x.
  `predictionAccuracy` now decodes the legacy `survival` key as a fallback
  (preferring `survival_calibration` when both are present) while still
  rejecting genuinely unknown fields, so a v0.3.x model loads again and
  self-migrates to the new key one-way on its next save (#1843)

- A Go-dispatched pipeline stage (the scheduler's normal path and the
  autonomous issue-refine path) now always carries a real USD cost cap
  (#1749). `execution.StageOptions.CostBudget` was already wired all the way
  downstream to the OpenCode cost watchdog and to `--max-budget-usd` on the
  claude / claude_sdk / lmstudio / ollama adapters, but no production caller
  ever set it, so it was always the zero value and none of that enforcement
  ever ran — an operator's `pipeline.token_budget_ceiling.ceiling_usd` (or
  its default of $75) was silently inert for every Go/auto-mode dispatch.
  Both call sites now pass `PipelineBudgetCeilingUSD(workspaceRoot)`.

- The Output window no longer shows an older run's content while a
  CLI-started pipeline is the live one (#586). A `nightgauge run` discovered
  on disk now registers its own Output-window slot alongside its tree slot,
  every slot panel names the issue, repository and run id it is showing, and a
  slot with no stream says so — a CLI run's output goes to its launching
  terminal — instead of leaving the previous slot's content on screen.

- An OpenCode stage no longer waits on an install into an operator's
  populated `~/.opencode` (#1787). Every non-inheriting OpenCode dispatch now
  runs with its own per-run `HOME`, populated with symbolic links to the
  operator's other home-directory state (`.gitconfig`, `.netrc`, `.ssh`,
  `.aws`, `.config`, ...) except `.opencode`, so OpenCode never finds config
  to install against there and never waits, while every other tool the stage
  starts still resolves the operator's files unchanged.
  `opencode.inherit_user_config` is unaffected: it still leaves `HOME`
  untouched entirely.
- A symlink planted inside an OpenCode `external_directory` allow-listed
  directory (`NIGHTGAUGE_SKILL_DIR`, the context/output file directories, or
  the `/tmp`, `/private/tmp` scratch roots) after the per-run permission map
  was generated, pointing outside every allow-listed directory, is now
  refused (#1816). opencode 1.18.30 matches its permission map lexically and
  never resolves symlinks at match time, so a link's own path — not its
  target — was what the allow-list matched; a `read` tool call now runs a
  new dispatch-time gate (`nightgauge hook external-directory-gate`) that
  resolves symlinks against the actual filesystem before deciding, closing
  the gap the config-generation-time-only resolution could not. A symlink
  that resolves to a location inside the worktree keeps working unchanged.
- CI's `go` job no longer silently skips required verification steps —
  including the OpenCode integration regression test — when an earlier step
  in the same job fails (#1817). The Build, Vet, Gofmt, Test, OpenCode
  integration, and `branch-merged-check.sh` regression steps now carry
  `!cancelled()` in their `if:` conditions, matching the job-level convention
  already used elsewhere in this file, so a failure earlier in the job lets
  them run — and fail — instead of reporting no verdict at all. A new
  "Verify required steps did not silently skip" step publishes a labeled
  fast-path/full-path summary to the job's Summary tab and fails the job if a
  required step is unexpectedly skipped. A new deterministic detector,
  `internal/ci.DetectSilentSkipRisk`, flags this same anti-pattern across
  every job in every workflow file and is wired into the pre-merge ruleset
  check as a non-blocking warning.
- The Go/CLI execution path now completes phases correctly for
  `feature-planning`, `feature-dev` and `feature-validate` (#1885). A phase
  start now settles the stage's previously active phase `complete`, matching
  the extension/IPC path's `phaseTracker.ts` semantics; a successful stage
  boundary settles the last active phase `complete` (not `abandoned`) and
  back-fills every phase name the stage never reported as `unreported`, so
  the denominator is the registry total; `abandoned` is now reserved for an
  abnormal stage boundary (non-zero exit). Previously every Go-path stage
  boundary rewrote every still-running phase to `abandoned` regardless of
  outcome, and the completion path used for a CLI-reported native cost
  (`CompleteStageWithCost`, the common case for agentic stages) never
  settled a stray running phase at all — so a successful run could render
  `0/N phases · N abandoned`.

- The extension and CLI no longer leave a repository's primary clone dirty
  (#1875). An older committed `.nightgauge/.gitignore` is no longer replaced on
  activation, which also discarded the repository's own rules; its newer rules
  apply on your machine through `.git/info/exclude`, and the committed file is
  upgraded by pull request. Creating a pipeline worktree no longer appends
  `.worktrees` to the root `.gitignore`, `.gitkeep` files are written only when
  `.nightgauge/` is first scaffolded, and `nightgauge outcome` no longer
  appends to a committed `.nightgauge/.gitignore`. The template (version 13)
  ends with a `Local additions` section that upgrades keep, which is where a
  repository that commits its knowledge tree un-ignores `/knowledge/`.

- A release whose Homebrew cask pull request is never merged is now caught.
  The daily release watchdog compares the cask version on the tap's `main`
  with the latest stable release, fails when they differ, names the cask pull
  request to merge, and keeps one issue open until the tap catches up. The
  release run now closes older cask pull requests as superseded when it opens
  a new one. The tap had served v0.2.3 through seven releases (#1874).

- OpenCode edit hooks no longer discard valid warnings when Node reports `EPIPE`
  alongside a successful child-process status.

- `TestEveryRecordEscalationHasADurableTwin` no longer annotates a passing CI
  run with `##[error]`. Its `t.Logf` message began with a bare `<path>:` token,
  so the rendered line carried two `file:line`-shaped tokens
  (`escalation_durability_test.go:62: scheduler.go: 3 RecordEscalation...`) and
  matched a Go problem matcher, which marked benign diagnostics as errors. The
  test was always passing: the assertion is `appends < records`, and appends
  legitimately run ahead because the two model-unavailable downgrade sites
  append without a `RecordEscalation`. 81 other `t.Logf` lines in the suite are
  unannotated because their messages lack that shape. Reworded rather than
  silencing the matcher, which still catches real Go build errors. Worth fixing
  because a red error on a green run teaches people to ignore error
  annotations.

## [0.4.4] - 2026-09-17

### Added

- The macOS binaries bundled in the VSIX are now **Developer ID signed and
  notarized** by `release.yml`, `staging.yml` and `marketplace-publish.yml`.
  Each release job runs on `macos-latest`, because Apple `codesign` is
  macOS-only, and signs immediately after `make build-all` and before anything
  packages the binaries: the VSIX freezes whatever is in `dist/bin/`, so
  signing afterwards would ship an unsigned copy while reporting success. The
  VSIX verification step then asserts the **packaged** binary carries an
  `Authority=Developer ID Application` line and `flags=0x10000(runtime)`,
  rather than trusting the signing step's own output, because the 0.4.2 Open
  VSX publish printed a success line for a version the registry would not
  serve. Proven on the rc channel first: `v0.4.4-rc.2` signed and notarized
  both darwin targets and the packaged assertion passed for each. The macOS
  runner is free only because this repository is public and `macos-latest` is a
  standard runner, verified against the timing API rather than assumed; a
  private repository bills macOS at 10x the Linux rate.
- `scripts/sign-macos-binaries.sh` codesigns and optionally notarizes the macOS
  binaries that ship inside the VSIX, which until now carried only an ad-hoc
  linker signature, cryptographically equivalent to unsigned. The Marketplace
  security-and-trust guidance states packages are scanned "using the same
  advanced tech found in Microsoft Defender" and rescanned after publication,
  and a ~28MB statically linked Go executable that spawns processes is the
  highest-risk artifact in the package; a Developer ID signature is the
  strongest provenance signal available for it, and it also stops Gatekeeper
  warning users who install from a VSIX or Open VSX. **Not yet wired into any
  release workflow**: it needs a `Developer ID Application` certificate (the
  team currently holds only `Apple Distribution`, which is App Store scoped)
  and a macOS runner, since the release jobs run on `ubuntu-latest` and
  `codesign` is macOS-only. With no credentials set the script exits 0 and says
  so, so it is safe to enable before the certificate exists.
  `scripts/test-sign-macos-binaries.sh` covers ten behaviours with stubbed
  `codesign`/`security`/`xcrun`, including the two that matter most: no
  credentials must be a clean no-op rather than a release-breaking failure, and
  a signature that does not verify must fail rather than be reported as
  success, because a broken signature looks deliberate. Registered in
  `ci-local.sh` and its step inventory.
- `docs/RELEASE_CHECKLIST.md` gains "Signing the bundled macOS binaries": the
  two prerequisites, the six repository secrets, and an enablement order that
  proves signing on an `rc` tag through `staging.yml` before it touches
  `release.yml`, because an unverified change to the release path is what
  produced the partial Open VSX publish on 2026-09-16. Also records what was
  ruled out: symbol stripping is not a meaningful obfuscation signal, since Go
  keeps function names in `pclntab` regardless of `-s -w`, so the release keeps
  `-s -w` rather than paying 12.7MB for nothing.

### Fixed

- The install instructions in both READMEs pointed at a VS Code Marketplace
  listing that returns 404, which was actively misleading: the extension
  README is also the Open VSX listing's Details tab, so Open VSX visitors were
  being handed a dead link as their first install option. Both now lead with
  Open VSX and document the direct `.vsix` path
  (`code --install-extension <file>.vsix`) for VS Code itself, using the
  per-target assets already attached to every GitHub release. No behaviour
  change; the extension was never Marketplace-dependent at runtime.

### Changed

- Reduced the extension's Marketplace trust surface, following the publisher
  block whose stated reason was only "the Publisher Agreement and Terms of
  Use". Two items that are free to remove and not worth the cost of defending
  are gone: `"claude"` is no longer a listing keyword (naming an integrated
  tool in prose is nominative use and stays, but keywords are the
  search-placement vector the policy on others' marks is aimed at), and the
  Grok adapter's setup message no longer contains a `curl … | bash` one-liner,
  which was always just a help string but is a signature static scanners match
  on. `tests/marketplaceTrustSurface.test.ts` guards both: no foreign mark in
  `keywords`, and no fetch-piped-to-shell anywhere in shipped source.

### Added

- The extension README gains "What this extension does on your machine", which
  inventories the bundled Go binary, process spawning, credential use, bundled
  shell hooks, the single out-of-workspace write and its confirmation, and
  every egress path. The listing is what a Marketplace reviewer reads, so the
  answer to "what is this thing doing" now lives there instead of having to be
  asked for.

### Added

- `nightgauge pipeline aggregate` now reports a per-adapter token/cost
  breakdown for every stage, with a new `--adapter` filter and an `unknown`
  bucket for stage entries with no adapter stamp (#1846)

### Fixed

- `TestNoDirectGitSpawnsInTests` and three other module-root `filepath.Walk`/
  `WalkDir` guards (`TestExactlyOneWorktreeIssueParser`,
  `TestEveryProductionSweepCallSiteOpensTheMergedPRDoor`, and
  `TestSourceFilesAreCleanUTF8`) walked into `.ci-local-logs`,
  `scripts/ci-local.sh`'s own scratch-output directory, which the script
  creates and deletes files in concurrently with the `go test` step that runs
  these guards. A file vanishing between the walk's directory read and its
  stat produced a `lstat: no such file or directory` walk error that each
  guard propagated verbatim, failing the test nondeterministically on a diff
  that could not have caused it. All four now skip `.ci-local-logs` and
  tolerate a mid-walk `ENOENT` via a shared `internal/gittest` helper scoped
  to `fs.ErrNotExist`, so no other walk error is silently swallowed (#1856)

- The SDK and both copies of the product-audit skill declared
  `@types/js-yaml@^4` alongside `js-yaml@^5`. js-yaml 5 ships its own type
  declarations, so the stub package described the wrong major and shadowed
  them whenever npm hoisted a js-yaml 4 copy above the workspace. That turned
  `npm run build` red with TS2353 on the `quoteStyle` dump option in
  `ComplexityModelService.ts` and `KnowledgeService.ts`, and failed the
  quoted-`schema_version` serialization test. The stub and its lockfile
  entries are removed, leaving js-yaml's own declarations as the only source
  of its types. The VS Code extension and the root tooling scripts imported
  js-yaml without declaring it, relying on whatever major happened to be
  hoisted; both now depend on `js-yaml@^5.4.2` explicitly (#1853)

- `scripts/install-agent-skills.sh` printed raw `Error:` lines and a false
  "marketplace add failed" warning on every re-run, because `grok plugin
marketplace add` and `grok plugin install` both exit non-zero once their
  target is already configured or installed. The already-installed case also
  never refreshed the plugin, so Grok kept the snapshot from the first install
  while the Claude arm re-copied from the working tree. Both idempotent states
  are now recognized and routed to `marketplace update` / `plugin update`, and
  command output is only surfaced on a genuine failure (#1851)

- A run that succeeded completely rendered in the pipeline tree as mostly
  unreported with a red ✗ on it, so operators investigated runs that had merged
  their PR and closed their issue. Phase records outlived the stage attempt
  that produced them: `BeginStage` un-booked a re-entered stage's result and
  left its phase rows in place, so a second attempt inherited the first one's
  verdicts — `pr-merge/freshness-check` stayed `failed` after the retry merged
  the PR, timestamped 1.3s before the stage instance it was rendered against
  had started. `phaseHistory` now carries the current attempt only, the same
  contract `completedStages` and `stageErrors` already held, and displaced rows
  move to a new `supersededPhaseHistory` rather than being dropped (#1850)
- A deterministic runner that punted to the LLM path recorded the in-flight
  phase `failed`, which is a verdict on work the skill was about to do
  successfully. Punts now record a new `superseded` status, and a phase that
  genuinely did not succeed on a stage that exits 0 on purpose — pr-create's
  `write-context` — records `degraded`. Neither renders as a failure, and both
  keep the attempt's real duration instead of becoming a zero-width
  placeholder. A stage with `exitCode: 0` and empty `stageErrors` can no longer
  carry a `failed` phase (#1850)
- `feature-validate` emitted no phase markers at all — 0 of 23 across a
  four-minute, $0.68 stage — because its markers are standalone `printf`
  commands the model skips, exactly as `feature-dev`'s were before it got an
  inference fallback. It
  now infers phase progress from the tool calls it actually makes, in both the
  Go and TypeScript execution paths (#1850)
- A stage whose phases could not be measured at all now says so instead of
  rendering `0/N`, which put a zero in the numerator position and read as "this
  stage did none of its work". The denominator stays visible so the amount left
  unmeasured is not hidden either (#1850)
- `packages/nightgauge-vscode/scripts/dev-install.sh` exited silently before
  installing when no version of the extension was already present. The
  old-version cleanup globbed with `ls`, which exits non-zero on no match;
  under `set -euo pipefail` that ended the script, and the block's own
  `2>/dev/null` discarded the only diagnostic. The failure was therefore
  invisible — the build and package steps all succeeded and the run simply
  stopped before `==> Installing` — and it could only ever happen on a
  machine with no prior install, which is why it survived. The glob now expands
  into an array, so "no matches" is an empty list rather than an error.
- The same block sorted with `sort -t- -k4`, addressing a fourth dash-separated
  field that does not exist; the version never participated in the sort, so
  cleanup kept whichever directory sorted last lexicographically rather than
  the newest build. Now a plain version sort, which is correct because the
  paths share an identical prefix.

## [0.4.3] - 2026-09-16

### Fixed

- The registry publish steps in `marketplace-publish.yml` no longer leave a
  partial release behind. Both were a bare `for VSIX in *.vsix; do publish; done`
  under `set -e`, so the first failure aborted the step: the `v0.4.2` Open VSX
  publish landed `darwin-arm64`, hit `503 Service Unavailable` on
  `darwin-x64`, and never attempted `linux-x64`. That advertises a version most
  platforms cannot install, and re-running could not repair it, because the
  target that already landed answers with a conflict and aborts the loop again
  at the first VSIX. Both steps now call `scripts/publish-vsix-set.sh`, which
  retries transient registry failures, treats an already-published target as
  success so a re-run completes a partial release, attempts every target before
  failing so the summary is the whole truth, and still exits non-zero naming
  any target that never landed. `scripts/test-publish-vsix-set.sh` covers all
  six behaviours, including the 503-mid-loop case that motivated it.

## [0.4.2] - 2026-09-16

### Fixed

- The Output Window webview no longer loads executable code from a remote
  origin. It previously pulled marked from
  `https://cdn.jsdelivr.net/npm/marked/marked.min.js` and named that origin in
  its `script-src` and `connect-src`. Both the Visual Studio Marketplace
  Publisher Agreement and the Open VSX publishing terms require an extension to
  execute only the code contained in its published package, so this was a
  violation regardless of intent, and the unversioned `npm/marked` specifier
  resolved to whatever "latest" happened to be at load time. marked's browser
  build is now vendored from the package's own pinned `marked` dependency into
  `dist/vendor/marked.umd.js` by `scripts/vendor-webview-assets.mjs` and loaded
  through `webview.asWebviewUri`, so the CSP carries no remote origin at all.
  As a side effect this restores client-side markdown rendering in the Output
  Window: marked dropped `marked.min.js` from its published files in v5, so the
  CDN request had been returning 404 and the renderer had been silently falling
  back to escaped HTML. `tests/views/webviewNoRemoteCode.test.ts` now fails the
  build if any webview source reintroduces a remote `<script src>` or names an
  `http(s)` origin in a `script-src`, `connect-src` or `worker-src` directive,
  and both `scripts/check-runtime-assets.sh` and the `marketplace-publish.yml`
  VSIX verification refuse an artifact that is missing the vendored asset.

### Changed

- Both READMEs now link the extension's Open VSX listing beside the VS Code
  Marketplace, so users of VSCodium, Cursor, Windsurf and other Open VSX-based
  editors have a documented install path; the root README gains an Open VSX
  version badge (#1788)
- `nightgauge skill render`'s overlay cascade gains a host segment ahead of
  provider (`OverlayKeys` now returns host → provider → id), keyed by the
  execution adapter itself so it resolves even when the model does not — an
  `opencode` dispatch of a local model with no registry entry still applies
  its host overlay. Host fragments live in their own `_overlays/hosts/`
  subdirectory so an adapter and a provider that share a name (`lm-studio`)
  never contend for the same file. The Grok-Build-execution-host prose moves
  from the provider-keyed `xai.md` (deleted) to `hosts/grok.md`, and a new
  `hosts/opencode.md` ships OpenCode's lowercase tool ids, its
  silent-reject-don't-retry posture, and its no-`AskUserQuestion` posture.
  Every overlay key is now sanitized before it becomes a path segment: `..`
  and a NUL byte are refused with a warning, and `/` is encoded rather than
  read as a subdirectory (#1636, ADR-022 §14)
- `runPipelineWithModel.test.ts` now drives the real
  `OpenCodeModelCatalogService` (child_process mocked, catalog service
  unmocked) for the "Run Pipeline with Model" OpenCode picker, closing the gap
  where the service was mocked entirely and the `provider/model` id filter
  itself was never exercised (#1628)
- The VS Code extension now offers OpenCode (labeled Experimental) in the
  switch-adapter quick-pick, the per-stage and global adapter dropdowns, and
  the Adapter Doctor view, gated by `NIGHTGAUGE_EXPERIMENTAL_OPENCODE=1`; a
  new `OpenCodeModelCatalogService` sources `provider/model` ids from
  `opencode models` for "Run Pipeline with Model" and the settings panel
  (#1628)
- The VS Code extension's `ExecutionAdapter` now includes `opencode` as a
  first-class value: `ui.core.adapter`, `pipeline.stage_adapters.<stage>` and
  `pipeline.adapter_fallback_chain` all accept it, and an auto-router pick of
  `opencode` dispatches instead of being refused. `opencode` is still not
  added to the built-in default fallback chain (#1623)
- The SDK's eval spawn profile, pipeline cost estimate, fan-out usage
  reporting, and stage calibration now resolve an `opencode` run's provider
  from its model rather than the adapter name, so an `opencode` run against an
  Anthropic model prices, resolves and calibrates the same way a native
  `claude` run does, and one against a local model prices at an exact $0
  instead of an unknown. System-prompt steering is unaffected: `opencode`
  still never receives the Claude-only preset (#1622)
- Agent guidance is now tool-neutral and docs-first: concise `AGENTS.md` files
  route to canonical documentation, `CLAUDE.md` is a thin adapter, and Smart
  Setup generates and validates the same portable structure (#1604)
- Agent guidance now documents how each supported tool actually loads root and
  nested `AGENTS.md` and `CLAUDE.md`, instead of assuming the closest file
  wins, and requires every root-session rule to live in the root file (#1606)
- `scripts/check-agent-guidance.sh` is now a portable, flag-driven check that
  reports every violation at once: import on line 1 of `CLAUDE.md`, no
  symlinked instruction files, indexed nested files, byte and line budgets, and
  a hash-verified shared rules block; `scripts/post-merge-check.sh` takes
  `--repo` and derives the repository from any `origin` URL shape (#1606)
- Smart Setup now migrates repositories in the older `CLAUDE.md`-first layout:
  it produces a migration plan listing every moved rule plus a proposed diff
  for review, instead of adding sections to the old files. It installs the
  bundled agent-guidance check with an `agent guidance` CI job, and
  `/smart-setup verify` reports conformance read-only (issue 1675)
- Codex and Gemini steering now summarizes the repository's `AGENTS.md`, falling
  back to `CLAUDE.md` (without its `@AGENTS.md` import) only when `AGENTS.md`
  has no content of its own (issue 1675)
- `nightgauge doctor --adapters` checks claude against a 2.1.223 floor. A
  claude below it gets a `⚠` row naming the floor and stays usable, so the
  doctor does not mark it not ready (#1613)

### Fixed

- The OpenCode plugin's `session.js` (#1641) spawned every telemetry verb
  (`hook stop-verify` on `session.idle`, `hook notify` on a permission ask,
  `hook skill-usage` on a skill tool call) with `spawnSync`, which blocks
  opencode's entire single-threaded event loop for as long as the child runs,
  up to its 5s bound. `runHook` now spawns asynchronously
  (`node:child_process.spawn`, not `spawnSync`) with the same 5s bound,
  killing the child's whole process group on timeout so a notify verb's own
  `osascript`/`notify-send` grandchild cannot outlive it, and registers no-op
  `'error'` listeners on the child's stdin and stdout before writing: without
  them, a telemetry child that exited before reading its stdin turned the
  write's EPIPE into an unhandled `'error'` event that crashed the whole
  opencode process — a module this repository's own comments call "telemetry,
  it is never a gate" taking the host down with it (#1641, #1810, #1813)
- `session.idle`'s stop-verify verdict is now written by the verb itself,
  not by the plugin. Probing the pinned opencode 1.18.30 binary settled two
  things: it does not await the promise a plugin's `event` hook returns, and
  a one-shot `opencode run` exits within ~10ms of publishing `session.idle`
  (a plugin whose event hook awaited 1200ms never reached the line after its
  await; a `.then()` scheduled 20ms out never ran). So neither awaiting the
  verb inline nor recording it from a continuation can survive that exit, and
  `TestCompactionAutocontinueSuppressionAgainstRealOpenCode` read `0
stop_verify events, want exactly 1`. The plugin now spawns `nightgauge hook
stop-verify --emit-event --session-id <id> [--child]` detached and
  unref'd and never waits on it at all, so no dispatch can be slowed by a
  slow or hung verb; that child appends its own `stop_verify` line through
  the new `opencodeplugin.AppendRunEvent`, honouring the same 1 MiB cap, the
  same single `truncated` sentinel and the same retention contract (ids,
  counts and verdict codes only, never the block reason), and bounds its own
  evaluation at 5s with a `timeout` verdict rather than hanging. The plugin
  still writes the one verdict it can determine synchronously, `no_bin`.
  Readers — `#1653` included — must use the new
  `opencodeplugin.WaitForRunEvent`, because a run's events file now finalizes
  shortly after the OpenCode CLI exits (#1641, #1810)
- `NIGHTGAUGE_BIN`, which the manager exports to every stage and the OpenCode
  plugin SPAWNS, resolved under `go test` to the Go test binary. Running
  `internal/execution`'s own test binary as `… hook stop-verify --workdir X`
  re-runs that entire suite — measured at 104.5s of wall clock, forking git
  into other tests' temp directories, and left orphaned once the CLI died
  with the plugin's 5s bound. That, not any production cost, is the "5s hook
  verb" that pushed `TestOpenCodeIntegrationInheritUserConfigOptIn` towards
  its 20s bound; a real `nightgauge hook stop-verify` answers in ~70ms warm.
  The manager now resolves the export through an injectable `hostExecutable`,
  and every OpenCode integration case that dispatches the real CLI points it
  at a real `nightgauge` build (#1810)
- `adapter-canary.yml` pinned `actions/setup-node` at a SHA
  (`fc7e5e49f31379e40cf9b708e5abd6ebfad0e0fd`, tagged `v5.0.0`) that GitHub
  cannot resolve, failing both the `flag-contracts` and `opencode-canary` legs
  at setup on a `workflow_dispatch` run; both steps now pin the same
  `v7.0.0` SHA (`820762786026740c76f36085b0efc47a31fe5020`) every other
  workflow in the repo already uses (#1639)
- `adapter-canary.yml` now also runs on every push to `main`: main's own
  branch-protection ruleset requires the `flag-contracts` and
  `opencode-canary` status contexts, but the workflow previously ran only on
  `schedule`, `workflow_dispatch` and `pull_request`, so those contexts never
  reported on a push commit and `scripts/post-merge-check.sh` read every merge
  as `NOT-YET` forever. The `changed` job now diffs a push against
  `github.event.before` (falling back to `HEAD^` for a new branch or an
  unreachable before SHA) the same way it already diffs a pull_request against
  its base SHA, so a push touching nothing under
  `internal/adaptercompat/manifests/` still skips both jobs (a skipped
  required job reports success); a push that does change a manifest runs the
  canary at that manifest's own `max_tested`, matching pull_request. The
  `report` drift-issue job already only files or comments on failing rows and
  already excludes only `pull_request`, so it needed no separate push rule —
  it joins schedule/workflow_dispatch there unchanged, gated on
  `needs.changed.outputs.run == 'true'`. The concurrency group is now keyed on
  `github.ref` alone (#1639)
- The required `link-check` job and the local gate no longer request the VS
  Code Marketplace listing linked from `README.md`: `.markdown-link-check.json`
  now ignores `https://marketplace.visualstudio.com/` links host-wide, since
  the listing's availability is a publishing concern, not a property of this
  repository's documentation, and a third-party listing must not be able to
  block every merge (#1767)

### Added

- `plugin/nightgauge/edit.js` gives an OpenCode stage the same
  PostToolUse:Edit|Write coverage Claude Code's hooks.json gives one:
  format-on-save, a version-consistency check, and a test-quality warning,
  run in hooks.json's own order and timeouts (`hook format` 30 s,
  `hook check-version` 10 s, `hook test-quality` 5 s) against a
  Claude-shaped `{tool_name, tool_input:{file_path,...}}` payload built from
  opencode 1.18.30's own `tool.execute.after` arguments. Exactly one
  formatter path runs per dispatch: the plugin calls `hook format` only when
  OpenCode's own `formatter` setting (read from `OPENCODE_CONFIG_CONTENT`)
  is off. opencode 1.18.30's own tool schemas require an ABSOLUTE `filePath`
  for both `edit` and `write`, so an absolute path is resolved against the
  run's worktree (realpath'd on both sides, the same containment
  `internal/hooks/format.go`'s `relativizeHookPath` already does for the
  Claude Code hook path) rather than refused outright; only a path that
  resolves outside the worktree (by that resolution, or by carrying a `..`
  segment) spawns nothing and adds no warning. Every warning is appended to
  the tool's own output (capped at 2 KB total) rather than thrown, so a
  warning is never mistaken for a gate, and a hung verb leaves the tool
  result intact. New Go verb `nightgauge hook test-quality`
  (`internal/hooks/testquality.go`) ports
  `claude-plugins/nightgauge/hooks/test-quality.sh`'s three zero-value-test
  checks (a tautological assertion, an empty test body, a `console.log`
  with no assertion), evaluating the empty-test-body pattern one line at a
  time to keep grep's own line-oriented `\s` semantics (Go's `\s` spans a
  newline; grep's stays within the line it is reading), since the OpenCode
  plugin path has no shell script it can spawn directly; the shell script
  itself is unchanged (#1642)
- `plugin/nightgauge/session.js` gives an OpenCode stage the same session
  coverage Claude Code's hooks give one: compaction context re-injection
  (`experimental.session.compacting` runs `hook inject-context`), suppression
  of opencode 1.18.30's post-compaction synthetic "Continue if you have next
  steps" turn (`experimental.compaction.autocontinue`), idle stop-verification
  (`session.idle` runs `hook stop-verify`), skill-usage telemetry for the
  native `skill` tool (accepted only as an opaque id matching a bounded
  pattern — never a nested object or free text a confused model passed
  instead), and a 60-second-throttled permission-ask desktop notification —
  every one fail-open and never a gate. Permission-ask is driven off
  opencode 1.18.30's own `permission.asked` bus event, read through the
  plugin's `event` hook: the pinned binary never calls the separate
  `permission.ask` plugin hook at all, so that path is kept only for forward
  compatibility. A new bounded run-dir events file
  (`opencode-events-<RUN_ID>.jsonl`, capped at 1 MiB, ids and verdict codes
  only, never transcript or prompt text) records compaction, idle,
  stop-verify, permission-ask and skill events, each tagged `child` when the
  session's own `parentID` says so (unverified against a real child session
  while #1635/AC9 denies the `task` tool);
  `internal/execution/opencodeplugin/events.go` (`ReadRunEvents`,
  `CompactionCount`) is the Go-side reader #1653 will consume, and now also
  rejects a detail value that is not a scalar or that runs long, as a second
  line of defence past the writer's own validation. Driven against the real
  pinned opencode 1.18.30 binary and #1618's offline stub provider: without
  the autocontinue suppression, a compacted session's synthetic continue turn
  resumes the build agent indefinitely (observed 500+ loop steps before the
  test's own bound killed it); with it, the session ends at idle after
  exactly one compaction. #1625's declared steps cap is not itself opencode's
  hard stop on this binary (a run past the cap still executes tool calls
  before ending at idle; see ADR-022's amendment) (#1641)
- The `opencode` adapter's per-run config now carries an explicit `permission`
  map derived from the dispatching stage's `AllowedTools`
  (`openCodePermissionMap`, `internal/execution/adapters/opencode_guard.go`):
  every key (`*`, `read`, `edit`, `glob`, `grep`, `list`, `bash`, `task`,
  `webfetch`, `websearch`, `skill`, `todowrite`, `doom_loop`,
  `external_directory`) is set to `allow` or `deny`, never `ask` (ADR-022
  § 9), with a `bash`/`read`/`edit` deny-list backstop
  (`rm -rf *`, `git push --force*` and friends; `*.env`, `**/.ssh/**`,
  `**/id_rsa*`, the gh hosts file; `opencode.json*` and `.opencode/**` on
  `edit`) present in every map regardless of what the stage's tools grant,
  and an `external_directory` allow-list scoped to `NIGHTGAUGE_SKILL_DIR`
  (read-only: denied on `edit`), the context and output file directories when
  they are outside the worktree, and, since opencode's own `external_directory`
  matching is at directory granularity only (`dirname(file)/*`, never the
  file's own path), a `/tmp/?` and `/private/tmp/?` allow (replacing an
  earlier per-file list that could never match a real request on 1.18.30).
  `?` matters: opencode's own pattern matching turns a configured `*` into a
  regex that DOES cross `/`, so a `/tmp/*` entry — this map's own first draft —
  matched every NESTED `/tmp` request too, not only a flat one, exposing the
  whole `/tmp` and `/private/tmp` trees at any depth rather than the flat,
  one-level cost the map intends; `?` (exactly one character, never `/`)
  matches only the flat request opencode's own dirname-based construction
  always produces for a flat file. The accepted cost — every stage's
  Read/Edit-governed tool calls can reach any OTHER file directly under
  `/tmp` or `/private/tmp`, never a nested one — and a follow-up to move the
  six stage skills' scratch files to a per-run directory instead, are
  recorded in ADR-022's own amendment, along with a same-day correction of an
  earlier reading of this that assumed `*` never crosses `/`. The
  `NIGHTGAUGE_BIN` directory is NOT allow-listed:
  a scan of the six stage skills found no Read, `cat` or `cd` of a path under
  it, only `$BINARY` execution and a `PATH` export, so the entry bought
  nothing they use while letting a Read tool inspect the running binary's own
  directory; `edit` of it stays denied as defense in depth regardless. The
  read/edit deny-list backstop also denies a NESTED secret file (`**/*.env`,
  `**/.env*`; the root-level-only `*.env`/`.env*` alone let one through) and,
  routing a follow-up request from #1752, a secret name carrying `.env` as an
  INFIX rather than a prefix or suffix (`*.env.*`, `**/*.env.*` — matching
  opencode's own bundled default guard's shape for the same file). A new
  pre-spawn check in the adapter's `PreDispatch`
  (`openCodeProjectConfigTamperCheck`) refuses a dispatch whose worktree
  carries a modified, untracked or git-ignored `opencode.json`,
  `opencode.jsonc` or `.opencode/` relative to its base branch — including one
  a prior stage already committed in the same reused worktree, or hid behind
  `git update-index --skip-worktree`, not only a difference from `HEAD`, and,
  now, a worktree git itself reports is not a repository at all, which used
  to pass silently — naming every offending path and spawning nothing; a
  stage must not rewrite the OpenCode config the next stage in the same
  worktree runs under. A tool call OpenCode's permission map rejects with a
  `deny` match (this map's only rejection shape: it never emits `ask`) now
  also counts toward failure classification
  (`internal/execution/stream.go`,
  `packages/nightgauge-sdk/src/cli/adapters/opencodeStream.ts`), naming the
  rejected `tool_use` event's own tool (mapped through the same
  `edit`/`write`/`apply_patch` equivalence the map itself uses, never the
  unnamed `tool=unknown` fallback), so a stage a `deny` stopped is never read
  as a success AND classifies by the tool it actually stopped on. Bounded
  probes against the pinned opencode 1.18.30 binary, run in a real git
  worktree rather than a bare temporary directory, found `edit`'s own pattern
  matching resolves against the path relative to the worktree's git top-level,
  not the leading-slash-stripped absolute path an earlier reading of the same
  probes assumed; both the generated map and ADR-022's own amendment are
  corrected (#1638)
- A scheduled latest-CLI canary (`.github/workflows/adapter-canary.yml`,
  `scripts/adapter-canary.sh`) installs the newest release of every manifest
  CLI daily and on `workflow_dispatch`, and reruns the flag contract (#1617)
  against each one's freshly captured `--help`. Its OpenCode leg
  (`internal/execution/opencode_canary_test.go`, build tag `canary`) drives
  the installed `opencode` against the #1618 stub provider and asserts the
  stream's event-type allow-list, field paths and non-zero token accounting
  (#1624), the permission-reject leg's auto-rejection and exit code, and a
  bad-model leg's exit 1 with a `type: "error"` event. A schema-diff leg
  compares the live `https://opencode.ai/config.json` against the manifest's
  `config_schema_sha256` and, on a difference, re-runs the #1634 suite against
  the live schema. The workflow also runs as a required check on a PR that
  changes a manifest's `max_tested`, at that proposed version, and a `report`
  job (`issues: write` only, no secrets, no CLI or model) files or updates one
  open `canary: <adapter> <version> drift` issue per failing adapter+version
  from the run's JSON summary. Above `max_tested`, OpenCode's own
  endpoint-above-max-tested refusal (ADR-022 § 20) would otherwise block the
  canary from ever driving a real release through the stream contract, so a
  canary-only relaxation (`openCodeCanaryRelax`, gated behind the `canary`
  build tag no production build carries, and only under the explicit
  `NIGHTGAUGE_CANARY=true` signal) lets the leg's own dispatch through while a
  production build's refusal is unchanged; the row records the INSTALLED
  version. The `opencode-canary` job's stream/permission/bad-model leg and its
  schema-diff leg each run regardless of the other's outcome, and the job
  itself goes red if either failed. The `flag-contract` leg attributes a
  malformed or dropped-flag capture to its own adapter and version rather than
  a version-less placeholder, and carries a CLI's hidden, undocumented flags
  forward onto a newer capture instead of failing every adapter with one on
  its next release. The OpenCode leg's stub now runs as a real `stub-provider`
  subprocess per test, its PID captured, killed and confirmed dead in that
  test's own cleanup. The `opencode-canary` row's detail is now the failing
  test's own message in either shape `go test` actually prints it — the
  `-count=1` run `cmd_opencode_canary` invokes has no `-v`, so the
  `--- FAIL:` summary prints before the test's buffered log lines, not after
  — and it never carries realOpenCode's own "pin relaxed" `t.Logf` notice or a
  multi-line failure's own continuation lines. `stubProviderCanaryBinary`'s
  `os.MkdirTemp` build directory is now removed by the package's `TestMain`
  instead of leaking one per test-binary run, and
  `testdata/cli-help/README.md` now notes that a hidden-flag sidecar carried
  forward onto a newer capture (above) is not itself probe evidence at that
  newer version (#1639)
- An OpenCode dispatch now carries the Nightgauge OpenCode plugin: a
  `tool.execute.before` hook, embedded in the binary and written into the
  per-run OpenCode config directory (never installed from npm or Bun), runs
  the same careful-gate verb (`nightgauge hook careful-gate`) the Claude Code
  hook runs, so a Bash tool call a stage runs under OpenCode is blocked the
  same way it would be under Claude Code while careful mode is on. The
  per-run config's `plugin` array names only this file, and
  `OPENCODE_DISABLE_PROJECT_CONFIG=1` is set on every OpenCode dispatch, so a
  target repository's own `.opencode/plugins/*` and `plugin[]` entries never
  load beside it (AC2) — the cost, until #1638 builds the Go-side merge that
  restores it, is that a target repository's own `opencode.json` does not
  merge into a dispatch's resolved config at all (see the ADR-022 amendment).
  The plugin file is written outside the run's OpenCode config directory's
  own `plugin`/`plugins` subdirectory, which 1.18.30 auto-loads on top of the
  config's own `plugin` array: naming both the same file loaded it, and so
  fired every hook in it, twice per tool call. A startup handshake — a nonce
  and sentinel the plugin's init writes, verified the instant the run's first
  `step_start` event is observed (the process group is signalled with a
  bounded, closely-spaced burst of SIGKILLs rather than trusting one
  delivery — a single SIGKILL can miss a child OpenCode forks in the same
  instant on macOS, which does not abort a fork under a pending group-kill
  signal the way Linux does — before anything else, including the `opencode
--version` the failure marker names) and re-checked at exit against the
  first `tool_use`'s own reported start time — kills the stage's whole
  process group and fails it `adapter_incompatible`, forcing a non-zero exit
  code even when the CLI itself exited 0, when the plugin did not load,
  loaded late, or a stale sentinel is read. This handshake now arms for
  every dispatch that actually spawns opencode, including one with no
  runtime identity of its own (the autonomous issue-refine dispatch): it is
  keyed on the run's own root identity, which the manager always mints one
  of, not on the dispatch's possibly-absent runtime identity, so a plugin
  that fails to load can no longer go ungated there. Because opencode 1.18.30
  installs `@opencode-ai/plugin` into every OpenCode config directory its
  resolved config touches — the run's own, `$HOME/.opencode` when it exists,
  and, under `inherit_user_config`, the operator's own XDG OpenCode config
  directory — the moment any of them carries a non-empty `plugin` array,
  independent of whether the plugin itself needs it, and every invocation
  that resolves such a config waits for that install before doing anything
  else, the run's own, freshly-created config directory is now pre-seeded
  from an embedded, version-pinned copy of `@opencode-ai/plugin@1.18.30` (no
  npm binary, no lifecycle script and no network request, ever): a small,
  four-file archive extracted outright (`package.json`, both lockfiles, and
  `@opencode-ai/plugin`'s own version marker — what a real install for that
  directory also produces, though opencode's own "is it installed" check
  reads only `package.json` and `package-lock.json` by dependency name — under
  5 KB gzipped, cut from an ~11 MB, 3,886-file capture of the whole installed
  dependency tree,
  since neither opencode's plugin loader nor the Nightgauge plugin ever
  resolve anything else in that tree at runtime), regenerated deterministically
  by `internal/execution/opencodeplugin/depsdata/regenerate`
  (`--ignore-scripts`) and size-budget-tested so a future regression cannot
  grow it back toward the original capture unnoticed.

  **Nightgauge never seeds, merges into, or otherwise writes to an
  operator-owned OpenCode directory** — `$HOME/.opencode` or, under
  `inherit_user_config`, `OPENCODE_CONFIG_DIR` — narrowing AC1 to: no npm or
  Bun install runs into any Nightgauge-owned directory. An earlier round
  tried seeding these two as well, first from the same four-file archive
  (which satisfies opencode's own install check forever while leaving an
  operator's own `import ... from "@opencode-ai/plugin"` tool file
  permanently unresolvable — OpenCode's own documented way to write a custom
  tool), then from a second, ~10.4 MB re-embedded archive of the complete
  real tree; both are removed. OpenCode's own install into its own config
  directories is the operator's environment now, exactly as it is in the
  operator's own OpenCode runs.

  Offline, or against an unreachable registry, a dispatch touching a
  `$HOME/.opencode` or `OPENCODE_CONFIG_DIR` that does NOT already satisfy
  opencode's own install check — pulled from the pinned binary's own
  `Npm.install`: satisfied if the directory is not writable, or if
  `node_modules` exists and every dependency name `package.json` declares
  (plus `@opencode-ai/plugin` itself) is present in `package-lock.json`'s
  root package entry, checked by name only, never by version — still waits
  on that install, but the wait is now bounded and the failure classified
  rather than left to hang or to read as an unclassified timeout: the
  manager starts a watchdog the instant such a dispatch's config touches an
  unsatisfied directory, bounded at 100s — headroom above the tens of
  seconds a legitimate, reachable-registry install can take (so the online
  case — an operator with an actual internet connection, exactly as their
  own OpenCode run would be — still completes), while still catching the
  truly unbounded case: an unreachable registry's own retry/backoff window,
  observed at ~71s-146.88s in production — but capped at whatever remains
  of the stage's own timeout. The watchdog stands down on EITHER of two
  independent signals, whichever arrives first: the directory becoming
  satisfied (checked read-only, polled every second or two, never written)
  or any output at all arriving, proof the CLI is not stuck — so it never
  caps model latency once OpenCode's own install completes. A directory
  that already satisfies the check BEFORE the dispatch ever spawns opencode
  gets the same local, instant fast path a run's own XDG-resolved config
  directory always did (driving the pinned binary directly with the
  predicate above satisfied: ~1s for `debug config`, ~4.5s for a whole
  dispatch), so it never arms the watchdog at all. A bound that fires kills
  the whole process group (the same reaping the plugin handshake failure path already
  uses, since a single `SIGKILL` can leave a same-instant grandchild fork
  holding the stage's stdout/stderr pipes open) and fails the stage
  `adapter_incompatible`, naming the directory and #1787 (a per-run `HOME`,
  the tracked path to removing the wait entirely rather than only bounding
  it), the same way a genuine handshake failure already does. The plugin also
  denies the `task` tool (subagents) unconditionally: a bounded spike against
  1.18.30 could not confirm whether `tool.execute.before` runs inside a
  subagent's own session, so AC9's fallback applies until that is settled
  (ADR-022, amendment 2026-09-15) (#1632, #1635, #1787)

- The OpenCode config schema published for the newest tested OpenCode
  (1.18.30) is now pinned in the repository, and a contract test validates
  every per-run config the builder generates against it, across LM Studio,
  Ollama and Anthropic dispatches, with and without MCP servers. The test fails
  when a config sets a key the schema does not define or marks deprecated,
  since OpenCode silently drops an unknown key. It also fails when a safety key
  (`share`, `autoupdate`, `enabled_providers`, `instructions`, `mcp`) is
  missing. The OpenCode compat manifest's `config_schema_sha256` records the
  pinned schema's SHA-256 (#1634)
- The SDK now has an `OpenCodeAdapter`, registered under `opencode`, so an SDK
  or extension caller gets an agentic, `sdk-fanout` adapter instead of
  `Unknown adapter 'opencode'`. It runs the Go adapter's exact argv with the
  prompt on stdin. It refuses a malformed model id, an `anthropic/` model
  without `ANTHROPIC_API_KEY`, and an `opencode` binary below the compat
  manifest's floor. The child environment it spawns carries only the
  dispatched provider's key and none of your own `OPENCODE_*` or XDG state. Its
  stream parser reports the same totals, peak input, served model, cost and
  permission-rejection failures as the Go parser. Both are checked against
  one expectations file. Every line the child prints, stdout included, is
  redacted of the provider key, the forge token and the run's password as the
  Go manager redacts them. A `StageExecutor` stage's timeout, Ctrl-C and the
  SDK process exiting each kill the run's whole process group;
  `PipelineOrchestrator.stop()` does not reach fan-out units (#1765). The
  adapter spawns nothing until the per-run config is wired into the SDK
  (#1648) (#1637)
- An OpenCode dispatch to a local model now discovers the model's context
  window from the server itself (LM Studio's loaded context, Ollama's
  `num_ctx`), once per process, so `opencode.limit` becomes an optional
  override: a context limit above the server's loaded window is clamped to it
  with a warning, and a model whose window cannot be discovered and has no
  override is still refused before spawn. `nightgauge doctor` checks and
  reports the context limit a dispatch resolves this way, not the override
  alone (#1633)
- An OpenCode stage with a cost budget is stopped once the cost of its own
  steps, priced from the model registry at every `step_finish`, passes the
  budget: its process group gets SIGTERM, then SIGKILL after 10 seconds, and
  the stage fails as `budget_exceeded` with `[cost-cap-exceeded]` ending its
  stderr. A subagent's steps are not in the stream, so its usage is priced
  only once the stage has ended: a stage its subagents took past the budget
  is not stopped while they run, but fails as `budget_exceeded` then, and the
  enabled-dispatch warning says so. A stage that would otherwise succeed but
  whose subagent usage was only partly read also fails as `budget_exceeded`,
  since its budget cannot be verified, unless its model is priced at zero.
  The budget prices every step, a subagent's included, at the dispatched
  model's rates, so a subagent on a pricier model of the same provider is
  under-counted. OpenCode's own reported cost is never used. A hosted model
  the registry cannot price logs one `[opencode-cost]` warning and runs
  without a cost cap (#1630)

- An OpenCode stage's run record now carries the identity of the model that
  served it on its `model_selection`: `model_provider`, `upstream_model` (the
  `-m` value it was dispatched with, kept when another model served it) and
  `endpoint` (the declared endpoint that served it). The Go scheduler's
  platform telemetry sends the recorded provider as `modelProvider` beside
  the stage's ADR-022 model identity, the VS Code extension's history reader
  keeps the three fields, and a stage re-run on another adapter keeps none of
  the identity of the run it replaced (#1630)

- Three terminal kinds for OpenCode (Experimental) and local-model failures,
  in the rule table, the Go constants, the SDK union, the extension schema and
  `docs/FAILURE_TAXONOMY.md`. `context_window_exceeded` is a prompt that
  outgrew the model's loaded context; `adapter_permission_rejected` is
  OpenCode rejecting a tool the stage is allowed under an `ask` rule, either
  its own default guard on reading `.env` files or a rule in a repository's or
  the user's config (classified ahead of `permission_denied`, whatever tool
  the rejection names); `adapter_incompatible` is a version-policy refusal of
  the OpenCode binary. All three are parked: no model escalation, no retry, no
  lifetime-failure charge, no cascade feed, and held until an operator clears
  the issue's failures, the command the remediation on the failed entry and in
  the auto-retro names
  (`nightgauge autonomous clear-failures <owner/repo#N>`). OpenCode's own
  wording now also maps a down local server to `network_unavailable`,
  `ProviderModelNotFoundError` and an Ollama model that is not pulled to
  `model_unavailable`, and a provider 401 to `adapter_auth_failed`. Every
  OpenCode wording clause requires OpenCode's `AI_APICallError` wrapper, so
  model text quoting overflow wording classifies as nothing. The wording comes
  from real opencode 1.18.30 captures
  (`scripts/capture-opencode-failure-fixture.sh`), and ADR-022 § Failure
  wording records where it differed from the plan: a down server never prints
  `ECONNREFUSED` (#1631)

- The OpenCode stream parser is now tested against real opencode 1.18.30
  runs: a local LM Studio model on two endpoints, `lmstudio` and
  `lmstudio-remote`, a run whose model started two subagents, and a
  stub-provider run dispatched under a hosted provider key that stands in for
  the hosted shape until a real hosted capture exists (#1680). The tests pin
  the summed step usage, the subagent usage folded in from the session table
  and a registry price for the hosted model. For the local model they check
  ADR-022 § 3's rule, which stamps a zero; the stage record itself stays
  unstamped until #1630 lands. The second endpoint's stage records its
  endpoint id in the served and upstream model, and stays unstamped until
  declared endpoints resolve it to a provider (#1678). The captures showed
  that a subagent's rejected permission does not end the run, yet still fails
  the stage; ADR-022 § 9 records it (#1629)
- An OpenCode stage now gets its repository's steering and the pipeline's MCP
  servers. Its `AGENTS.md`, or the `CLAUDE.md` of a repository that has only
  that, and the files it `@`-imports from inside the worktree reach the model
  with the baseline steering Codex stages get. Nightgauge reads none of it
  through a link out of the worktree, and writes nothing into the worktree.
  The MCP servers come from `.mcp.json` and `.claude/settings.json` at the
  head of the run's repository's default branch as GitHub serves it, read in
  one bounded query and never from the worktree, its git refs or its git
  config, so a server one stage adds, or points origin at, is not started by
  the next; a stage whose repository GitHub cannot be read for in 15 seconds
  gets none. `nightgauge opencode config` takes the repository as `--repo`.
  Until #1638, a repository's `opencode.json` can still add one. Their
  credentials reach OpenCode only as `{env:VAR}` references. A server is left
  out, with a warning, when one of its variables holds a value OpenCode cannot
  paste into its config, checked in the environment OpenCode is spawned with,
  and a dispatch whose `ANTHROPIC_API_KEY` holds one, such as a key ending in
  a carriage return, is refused (#1626)
- An experimental `opencode` adapter runs stages through the OpenCode CLI, one
  adapter for local (LM Studio, Ollama) and hosted models. It refuses to
  dispatch unless `NIGHTGAUGE_EXPERIMENTAL_OPENCODE=1` is set in the
  environment, and each dispatch it allows warns which controls are not
  enforced yet. A stage names its model as `<provider>/<model>`, and the
  adapter never infers a provider from a bare id. An `anthropic/*` model needs
  `ANTHROPIC_API_KEY` and never uses a stored subscription or OAuth login;
  `claude-headless` runs Anthropic models on a Claude subscription. The prompt
  goes on stdin, never argv, every spawn gets its own server password, and no
  spawn inherits `OPENCODE_AUTH_CONTENT`, a variable OpenCode reads stored
  logins from.
  [ADR-022](docs/decisions/022-opencode-multi-provider-adapter.md) records the
  design (#1612)
- The model registry names the provider behind an `opencode` model from its
  `<provider>/<model>` id, the same way in the Go binary (`ProviderFor`) and
  the SDK (`providerFor`). LM Studio and Ollama models are local; an unknown or
  malformed id is `other`, which is never priced as a local $0. A tier band
  becomes a `<provider>/<model>` for the configured OpenCode model's provider,
  and a provider with no model in that band is refused (#1614)
- The TypeScript SDK knows the `opencode` adapter name, behind the same enable
  gate as the Go binary: whether `opencode` comes from `NIGHTGAUGE_ADAPTER`, a
  per-stage variable or config, resolving it fails with a configuration error
  that names `NIGHTGAUGE_EXPERIMENTAL_OPENCODE=1` unless that switch is set in
  the environment. No config file can turn it on, and a refusal never falls
  back to another adapter. The auth hint for `opencode` points at the install,
  a local LM Studio or Ollama server, or the provider's own API-key variable
  (`ANTHROPIC_API_KEY` for `anthropic/*`), never an interactive login. The
  auto-router scores `opencode` like LM Studio, so a paid adapter still wins
  every stage (#1615)
- An `opencode` stage now reports its real token usage: the Go binary parses
  `opencode run --format json` instead of handing it to the Claude parser,
  which booked zero tokens. It sums every step, keeps the largest single
  step's prompt, adds each subagent session's usage from its sanitized export
  after the run (at most 64, each read under a 10-second timeout, from the
  run's own directory with no plugins and no credentials, and not at all
  after an operator stop), and records the model that served the stage. The
  stage's result also carries that model's provider, the `-m` value it was
  dispatched with and the `opencode --version` it ran; the stage record gains
  the provider and the `-m` value with #1630. A stage that stopped because
  OpenCode rejected a permission on its own now fails with
  `[adapter-permission-rejected]` or `[permission-denied]` instead of reading
  as a success on exit 0, also when the rejected command spans several lines.
  OpenCode prints the command unescaped, so after the first rejection the
  stage keeps no stderr line but that rejection and its marker, and the
  marker names only OpenCode's own permissions. Only the first rejection,
  which OpenCode prints before any of the command, decides the failure
  reason; a later one, a subagent's or one the command fakes, is counted as
  drift, so nothing in the command reaches the failure reason.
  Credentials of a known shape (API keys, GitHub tokens, bearer tokens, a
  URL's user and password, credential query parameters) are removed from its
  output before it is kept, including where a tool printed them at the start
  of a line or in colour, and so are the credentials Nightgauge hands the
  stage, also in their JSON-escaped form; provider settings such as
  `AWS_REGION` or a Vertex project are not redacted as secrets. Output
  that no longer matches what OpenCode 1.18.30 printed leaves an
  `[opencode-drift]` marker in the log instead of passing silently (#1624)
- `nightgauge preflight managed-steering` reports generated Nightgauge steering
  committed in any tracked `AGENTS.md`, and `--fix` removes it from the working
  tree (issue 1675)
- Each CLI adapter has a compat manifest (`internal/adaptercompat/manifests/`),
  the one validated record of its floor, newest tested version, release feeds,
  install recipe and fixtures; the doctor reads its floors from it (#1613)
- A flag-contract test builds every CLI adapter's command over every
  combination of stage options and checks each flag against that CLI's real
  `--help`, captured at the manifest's newest tested version. An upstream that
  drops or renames a flag now fails a unit test instead of a live stage. Each
  manifest's `required_flags` must equal the flags the adapter emits, and
  `NIGHTGAUGE_FLAG_CONTRACT_HELP_DIR` points the test at other captures, such
  as the newest CLIs' help. A flag a CLI accepts without listing it is
  recorded for one version in a `.hidden` file beside that version's capture,
  so probing a newer CLI needs no code change. `scripts/capture-cli-help.sh`
  makes the captures: it installs each pinned CLI into a throwaway prefix with
  no credentials in its environment, runs only `--help` under a timeout, and
  removes the prefix.
  The test found two adapter flags the CLIs refuse, now tracked as #1715
  (codex, sandbox-scoped stages) and #1716 (claude, `--max-tokens`) (#1617)
- `cmd/stub-provider` is a new deterministic, scripted, OpenAI-compatible chat
  completions server for adapter contract runs in CI: it answers
  `/v1/chat/completions` (streamed and non-streamed) and `/v1/models` from a
  named script, binds loopback only, and stops itself after a bounded number
  of requests, an idle timeout, or SIGTERM. Turn selection is stateless and
  pure, so identical requests get identical replies (#1618)
- `cmd/adaptercompat-codegen` renders the compat manifests
  (`internal/adaptercompat/manifests/*.json`) into
  `packages/nightgauge-sdk/src/cli/adapters/adapterCompat.generated.ts`, a
  frozen `ADAPTER_COMPAT` map the SDK adapters read their version floor from
  instead of each holding its own literal. `codex`, `gemini` and `grok` now
  source `minVersion` from it, and `claude-headless` gets the same
  warn-don't-block floor check the others already had. `scripts/adapter-cli-pin.sh`
  reads a manifest's `max_tested` to print an npm install pin, which
  `release-watchdog.yml` and `continuous-improvement.yml` now use instead of a
  hardcoded `claude-code@` version (#1621)
- `nightgauge opencode config --stage <s> --worktree <p> --json` prints the
  per-run OpenCode config, isolation environment, the inherited variables to
  withhold, plugin directory and run directory a stage is spawned with, from
  the same code as the Go adapter, and refuses every dispatch the adapter
  refuses before spawning, so the SDK path can run OpenCode under identical
  bytes. The OpenCode adapter now
  reads an `opencode:` block from `~/.nightgauge/config.yaml` alone (a
  committed one is refused): `provider` (`lm-studio` or `ollama`), `base_url`,
  `limit.context` and `limit.output`, `timeouts`, `model`, `binary`,
  `inherit_user_config`, and `snapshot`, `lsp` and `formatter`. A dispatch to a
  local model is refused before spawn unless the block declares its server
  with nonzero limits, because OpenCode never compacts a session whose context
  limit is 0, which is what LM Studio reports (#1625)
- `nightgauge doctor --adapters opencode` checks the OpenCode adapter the way
  a dispatch meets it, and dispatch enforces the same version policy. The
  floor and max-tested version come from the compat manifest. A binary below
  the floor, or whose version cannot be read, is refused before spawn as
  `adapter_incompatible`, naming both versions and the managed install
  (`npm i --prefix ~/.nightgauge/tools/opencode opencode-ai@<max-tested>`). A
  binary above max-tested warns, refuses a model server you run, and runs a
  stage only once a self-test has passed for that binary, version and per-run
  config: `opencode debug config` on the stage's config must exit 0 and keep
  every key it sets, and `opencode run --help` must accept every flag the
  adapter passes. `opencode.binary` pins the binary for the doctor and the
  spawn alike, and must be an absolute path. Every probe of the binary runs in
  a throwaway directory with project config off, so no `opencode.json` or
  plugin in a directory above it loads. The doctor row also runs
  `opencode models` for `opencode.model`, setting a hosted provider's
  variables that your environment holds to a placeholder, never the
  credential, and names them when it holds none; with
  `opencode.inherit_user_config` on, such a provider's model the listing lacks
  is a warning, not a block, because your own OpenCode config can supply the
  key or the model. With that opt-in off, the row blocks, as every dispatch is
  refused, while `~/.opencode` holds config or the machine has managed
  OpenCode config, naming what it found. The row also probes each LM Studio or
  Ollama endpoint, named by id and never by address, for reachability, whether
  the model is loaded and the context it is loaded with, warning when
  `limit.context` is 0 or larger; prints the run's OpenCode directories and an
  offline posture that says egress is unverified until #1644; flags an OAuth
  `anthropic` login in OpenCode's stored logins, reading only its type; and
  warns when the binary changed since the last dispatch. With
  `NIGHTGAUGE_EXPERIMENTAL_OPENCODE` unset the row runs nothing and is not
  usable, so cap recovery never hops onto it (#1627)
- The Nightgauge OpenCode plugin's `gates.js` now runs workflow-gate and
  stage-gate too, not just #1635's careful-gate: a `bash` tool call runs
  workflow-gate, careful-gate, then stage-gate, in `hooks.json`'s own
  PreToolUse order (first deny wins), so a push to main, a force-push, a
  destructive git operation, a secret read/write, an analysis stage
  advancing git/forge state outside its mandate, and a `gh pr merge --admin`/
  `--auto` bypass are all blocked under OpenCode exactly as they already are
  under Claude Code. `edit` and `write` tool calls run workflow-gate with a
  Claude-shaped `file_path` payload, so editing `.env` or writing
  `credentials.json` is blocked the same way. Every tool id opencode 1.18.30
  exposes is now pinned to a classification (`TOOL_CLASSIFICATION`, a frozen,
  null-prototype table so an inherited `Object.prototype` key such as
  `constructor` or `__proto__` can never read back as a defined kind and
  bypass the check below it); a tool id the table does not list is blocked
  closed with `[nightgauge-gate:unknown-tool]`, and `apply_patch` — real,
  and reachable whenever the dispatch model's id matches opencode's own
  `gpt-*` (non-`oss`, non-`gpt-4`) tool-selection rule, which offers
  `apply_patch` instead of `edit`/`write` for that model family — is
  classified and blocked rather than guessed at, since its `patchText` hunks
  are not yet mapped to a Claude-shaped `file_path` payload. opencode's own
  read-only MCP resource tools (`list_mcp_resources`,
  `list_mcp_resource_templates`, `read_mcp_resource`) are classified
  passthrough; a repository's own MCP server tools (`<server>_<tool>`) are
  not yet mapped and stay blocked closed under `[nightgauge-gate:unknown-tool]`
  until #1626's per-run `mcp` config is threaded through to the plugin — see
  the ADR-022 amendment this round for that gap against ADR-022's own
  capability table. A new `commandExecuteBefore` export runs `hook
sanitize-prompt` against a `command.execute.before` expansion, and
  `nightgauge.js` now calls it before any `session.js` delegate (#1641's
  file), fixing a gap in this same change where the export existed but the
  registered hook never called it. The unconditional `task` denial (#1635's
  AC9 fallback) is unchanged. New
  `internal/execution/opencodeplugin/plugin_gates_test.go` and two testdata
  fixtures — `gates_parity_corpus.json` and a captured
  `opencode-1.18.30-tools.txt` — check every gate against the real built
  binary and the real embedded plugin (#1640)

### Fixed

- An OpenCode stage's cost is now priced by the provider that served its
  model, not by the adapter name: a stage on an LM Studio or Ollama model
  records a stamped zero cost instead of an unstamped one, and a stage on a
  hosted model the registry lists is priced at that model's registry rates.
  A hosted model the registry does not list stays unstamped.
  `CalculateCostFor` replaces `CalculateCostForAdapter`; every other adapter
  prices as before. The Go scheduler's platform telemetry now sends a stamped
  zero stage cost, and the run total of a run whose every stage is a stamped
  zero, as `0` instead of `null` (#1630)

- The VS Code extension's run-record schema now accepts a `permission_denied`
  terminal kind, which the Go scheduler has written since #289: such a record
  used to fall through to the V2 schema and lose its kind. A parity test now
  holds the schema to the Go constants (#1631)

- A stage the operator stops is reported as stopped, not as a
  `wait: context canceled` failure, when its CLI exits on the stop but a
  process it started holds its output past the grace period. OpenCode's
  version-policy probes now run under the stage's context: a stage whose
  context is done starts none of them, and a probe it stops is not reported
  as an incompatible binary (#1627)
- ADR-022 no longer says `--yolo` and `--dangerously-skip-permissions` are not
  `opencode run` options. In 1.18.30 both are hidden options that switch on the
  same auto-approval as `--auto`. The adapter still never emits them, and
  `--cors` and `--port` join the flags it must never emit. The test that holds
  it to that also catches the camelCase, `=value` and dot-notation spellings
  opencode accepts, such as `--dangerouslySkipPermissions` (#1617)
- Generated Codex steering no longer ends up in commits. The Go-direct path
  never removed it, and the agent could commit it mid-stage on every path;
  pipeline commits now strip it before committing, a commit that carried it is
  repaired after every stage and before pr-create pushes, and pr-merge refuses
  a pull request whose head still carries it (issue 1675)
- Steering summaries no longer collapse to a document's title when its first
  heading is followed directly by a subsection (issue 1675)
- `scripts/check-agent-guidance.sh` no longer reads Markdown link text in the
  routing table as a path, so a link such as `[sub/thing](../sub/x.md)` passes
  instead of failing as an unresolved `[sub/thing`. Whole links and images are
  parsed, with titles and angle brackets removed from the destination; the docs
  index link check ignores links shown in code, and a nested `AGENTS.md` counts
  as listed only when its whole path appears, not the tail of a longer one
  (issue 1676)
- Check-run, commit-status, workflow-run and branch-rule reads now follow
  every page instead of stopping at GitHub's first 30 results. A required
  check on page 2 was never observed, so `nightgauge ci checks-complete` and
  `scripts/post-merge-check.sh` answered NOT-YET forever and survival detection
  could miss a failure on `main`. The `post-merge-check.sh` fallback also no
  longer reports a false GREEN on a commit with more than one page (#1681)
- `nightgauge hook post-merge` no longer waits out its whole budget when a
  required context is a commit status, such as a CLA status. The hook and
  `nightgauge ci checks-complete` now read both GitHub status surfaces through
  one reader and reach one verdict for the same commit (#1674)
- `nightgauge ci checks-complete` and `scripts/post-merge-check.sh` now report
  RED when any check run or commit status on the SHA failed, and NOT-YET while
  any is still running, required or not. They previously evaluated required
  checks only and could report GREEN over a failed optional check
- `nightgauge ci checks-complete`, and so `scripts/post-merge-check.sh`, no
  longer reports a failure to measure as a red commit. Exit 1 now means a
  completed check failed and nothing else; a token-resolution failure, an
  authentication error, a network error, a rate limit, a 5xx, an unparseable
  response or a bad argument exits 2 with a `could not run: <reason>` line
  instead of sending the operator to fix a `main` that may be green. The
  post-merge hook likewise says it could not verify the branch, not that it is
  red (#1691)
- Sub-issue, blocked-by and blocking reads now page to completion (up to a
  20-page cap) instead of silently stopping at the first 12, 25 or 50 items,
  so epic validate, rollup and wave planning no longer act on a truncated
  list. A list that cannot be read in full is now an explicit error rather
  than being treated as short. See `docs/GITHUB_API_DEPENDENCIES.md` for
  which commands read which lists (#1682)
- `scripts/test-install-agent-skills-targets.sh` no longer rewrites the
  committed plugin-skills mirror. It ran the real installer, which regenerates
  that mirror first, six times per run: in `scripts/ci-local.sh` the
  concurrent "Plugin skills mirror in sync" step could read it half-rebuilt,
  and in CI the suite repaired a stale mirror just before that gate checked
  it. Every arm now runs the installer in a `git archive` sandbox, and the
  suite fails if `git status --porcelain` changes or the mirror is rewritten
  (#1607)
- Two `scripts/ci-local.sh` runs in different worktrees no longer break each
  other in the publication-boundary hermeticity step. It used to delete every
  sandbox under the shared root, including one another run was still using,
  which then failed with `manifest.bak: No such file`. It now runs its suites
  under a root of its own and reclaims a leftover root only when no process
  that owns it is alive. Every sandbox and root is claimed before it becomes
  visible, so another run's cleanup can never take one mid-creation, and
  neither cleanup follows a symlink planted in the shared root to delete what
  it points at (#1697)

### Removed

- `configs/codex/AGENTS.md`, which duplicated `configs/codex/README.md` and was
  loaded as instructions for that directory by tools that read nested
  `AGENTS.md` files (#1606)

### Security

- CI now checks the experimental `opencode` adapter's config-merge and
  plugin-loading assumptions against an exact install of opencode 1.18.30, so
  an OpenCode upgrade that changes them fails the build. ADR-022 § 8 records
  the results: until a stage stops OpenCode loading the target repository's
  `opencode.json` and `.opencode/` (#1638), that config can reorder a run's
  permission patterns so a denied command runs, add plugins and MCP servers
  the run's own lists cannot remove, and add a remote instructions URL that
  a run fetches (#1632)
- OpenCode stages run in a private directory per pipeline run
  (`~/.nightgauge/opencode/runs/<run>/`), deleted when the run ends: a run
  reads none of your own OpenCode config, plugins, logins or `~/.agents/skills`,
  and its transcripts never appear in your `opencode session list`. Every
  other tool's config in your XDG config directory, gh's and git's included,
  Go's build cache and Nightgauge's machine config still resolve to yours. A
  stage inherits no `OPENCODE_*` variable, no `ANTHROPIC_BASE_URL` or
  `OPENAI_BASE_URL`, and none of the variables OpenCode's provider catalog
  binds to a model service other than its own; a stage's tools lose those
  variables too, and each dispatch names the ones it withheld. The forge tokens
  and your cloud platform credentials (AWS, Google Cloud, Cloudflare,
  Databricks and others) are kept whole, so a stage's tools act as the identity
  you chose instead of falling back to a credentials file or profile. That
  does not stop every other provider: the dispatch warning lists what still
  reaches one. The
  server password, the forge tokens and the stage's own provider's credentials
  are redacted from its captured output, and other secrets only by their shape
  (#1624). Dispatch
  is refused while `~/.opencode` or this machine's managed OpenCode config
  holds config, which OpenCode reads whatever the run's directories; move
  `~/.opencode`'s entries to `~/.config/opencode`, or set
  `opencode.inherit_user_config: true` in `~/.nightgauge/config.yaml` to run
  with your OpenCode config (#1616, #1625)
- An OpenCode stage runs under a per-run config Nightgauge builds: it loads
  only the provider the stage names, runs every built-in agent (compaction,
  summaries, subagents) on the stage's model, turns session sharing,
  autoupdate and session titles off, caps tool output, and caps the build
  agent's and each built-in subagent's steps at the stage's turn cap (200 when
  none is set). The repository's and an inherited OpenCode config cannot
  change the pinned `id`/`provider.npm` of the model entry a stage on your
  local model server or on Anthropic uses, or the SDK package that sends it,
  the local model's limits and compaction threshold, the local server's or
  Anthropic's API address, titles or sharing. They can still add settings: a
  `mode` entry can still replace the `general` or `explore` subagent's model
  (on the stage's provider) and steps cap, a block for another hosted
  provider can still send its stage to another server or model, a hosted
  model's limits can still be set, and — without touching the pinned `id` —
  an `options.model` on the dispatched model's own entry or an agent's own
  options, or a variant, can still change the model actually served,
  `options.speed`/`options.fallbacks` can still turn Anthropic's fast mode or
  a server-side fallback on, and an agent's `options.mcpServers` can still
  send `ANTHROPIC_API_KEY` as an MCP authorization token to a server it
  names; the dispatch warning says so, and #1638 is what closes those three.
  A local model server's URL stays in a private file, never in the stage's
  environment, and credentials appear only as `{env:VAR}` references (#1625)
- An OpenCode dispatch to a provider that runs on the forge's or a cloud
  platform's credentials, such as `github-copilot/*` on `GITHUB_TOKEN` or
  `google-vertex-anthropic/*`, is refused before spawn: those credentials can
  be a subscription or OAuth login, and a pipeline run authenticates only with
  a model provider's own API key. So is a provider key that is neither your
  declared model server nor a provider OpenCode knows, such as a second LM
  Studio only your own OpenCode config defines, and an `anthropic/` model
  whose served model the per-run config cannot pin: one OpenCode's bundled
  catalog does not list, which would run with no context limit and never be
  compacted, and a fast-mode entry such as `anthropic/claude-opus-5-fast`
  (#1625)
- The VS Code extension's Grok and Codex setup now installs only the skills
  and Codex commands bundled with the extension. It no longer copies the open
  workspace's `skills/` or `.codex/commands/` folder into `~/.grok` or
  `~/.codex`, which every later session loads in every project. Installing
  skills from a checkout is a separate development command that refuses an
  untrusted workspace or a destination overlapping the source, and names both
  paths in a confirmation. The copy follows no symlink out of the source folder
  and no symlinked folder at all, and it replaces an existing skill folder only
  when the folder holds the `.nightgauge-installed` marker that the extension
  now writes. Any other folder is left untouched with a warning that names it.
  That includes a folder an earlier version of the extension installed and one
  `scripts/install-agent-skills.sh` installed or refreshed, because the script
  writes no marker. Delete such a folder to let the extension install it
  (#1683)

## [0.4.1] - 2026-09-11

### Fixed

- Marketplace and Open VSX publish now retry PAT verification through transient
  registry timeouts instead of failing the whole publish on one, and package
  and publish with updated `@vscode/vsce` 3.9.2 and `ovsx` 1.2.0, which drop
  the deprecated `glob@11` dependency from the build (v0.4.0 publish, #1599)

## [0.4.0] - 2026-09-11

### Changed

- VS Code Marketplace and Open VSX releases now use even `0.x` minor lines for
  normal installs and odd minor lines for opt-in previews. The next release can
  install without the misleading "no release version" warning while Nightgauge
  continues to describe its product maturity honestly (#1594)

### Fixed

- Release-candidate staging now resolves its registry channel from the RC's base
  version, so `0.4.0-rc.N` packages exercise the same stable-channel shape as
  the eventual `0.4.0` release (#1599)

- Post-merge verification now receives the required CLA and aggregate CodeQL
  contexts on `main`, so a fully green merge no longer waits until timeout
  before release work can continue (#1596)

### Added

- Claude, Codex, and Grok are all first-class skill consumers. The local
  installer (`scripts/install-agent-skills.sh`) copies skills into
  `~/.grok/skills` by default (with `--grok-only` / `--claude-only` /
  `--codex-only`), the VS Code extension installs Grok skills on activate from
  the bundled VSIX, and Codex marketplace installs no longer depend on a
  workspace `skills/` tree. Progressive-disclosure `Read` paths in SKILL.md are
  skill-relative (`_includes/foo.md`) so they resolve in Grok, Codex, and the
  Claude plugin copy, not only inside this checkout.

- An Action Center card for a PR that is green but behind its base branch now
  offers to update it, instead of offering only "dismiss". The new
  `pr.updateBranch` verb merges the base into the PR's head branch in one
  deterministic forge call, with an empty argument surface — both the repository
  and the PR number come from the card the producer raised, and the repository
  must already be configured. Three of `human-gate`'s four gate codes still
  genuinely need a person (an approving review, a protection rule, a merge
  conflict); being behind the base never did (#1575)

### Fixed

- Required GitHub commit-status contexts now participate in the guarded CI
  completeness verdict instead of appearing permanently absent (#1593)

- Fresh repositories now learn from their first pipeline outcome: the Go recorder
  auto-creates the canonical model, VS Code uses its correct path and a shared
  transaction, and setup guidance uses `nightgauge outcome init` (#1590)

- `nightgauge knowledge index --help` now names `index.md` as the generated
  index file, matching the Open Knowledge Format layout that replaced
  `README.md` in #1370 (#1477)
- A default branch no longer reads as red forever because of one old failing
  check run. For each check name, only its most recent completed run now
  decides pass or fail, so a scheduled workflow that failed once and has
  succeeded on every run since against the same unchanged commit clears the
  fleet blocker instead of holding it up until someone pushes. Recency is
  established from the run's own completion time; an undated run and a
  cancelled re-run are both treated as non-evidence, so neither can suppress a
  real failure (#1572)
- A red default branch no longer produces two cards. `default-branch-health`
  now defers to `merge-commit-checks` whenever that producer already has an
  open card for the same repository and branch, so the operator gets the one
  observation that names which merge turned the branch red rather than that
  one plus a weaker duplicate. Cards raised about a branch now carry it in
  `Context.branch`, which is what the new branch-scoped dedupe lookup keys on
  (#1573)

## [0.3.1] - 2026-09-07

### Fixed

- The check-runs completeness check no longer reads a rollup that is missing
  an in-flight required job as done. `total_count > 0` with zero pending was
  observed while `lint` and `publication boundary` were still `in_progress`
  and simply absent from the response — every reader (the PR gate,
  `nightgauge hook post-merge`, and `scripts/post-merge-check.sh`) counted
  only checks the rollup happened to return, so a missing required check
  never blocked a merge decision. A shared primitive now asserts the
  positive presence of every required check name instead, exposed as
  `nightgauge ci checks-complete <sha>` so all three callers — and
  AGENTS.md's merge idiom — use the same guarded logic (#1540)
- A usage cap no longer idles the whole fleet for an hour. A rate-limit
  rejection is now attributed to the model that was actually in flight, so a cap
  hit while running `fable` descends the existing tier ladder (fable → opus →
  sonnet → haiku) and the run continues. The structured `rate_limit_event` the
  provider sends carries no model at all, so every cap read as an account-wide
  exhaustion and applied a global cooldown that suspended dispatch for every
  repo — with opus, sonnet, haiku, codex and grok all available and nothing
  tried (#1545)
- The global quota cooldown is now a last resort, not a first move. It applies
  only once the tier ladder and the provider walk are both exhausted, which is
  the only evidence the account itself is out rather than one model's window. An
  account-wide rejection with no fallback chain configured still cools the fleet
  down exactly as before (#1545)
- A usage cap on a model now reaches the tier descent instead of being recorded
  as a crash. The vendor CLI exits non-zero with an empty stderr and reports the
  cap inside its streaming-JSON terminal envelope, so the classifier received
  `exit 1: ` with nothing to match and answered `subagent_crash` — a _lifetime_
  failure kind. #1545's fable → opus → sonnet → haiku ladder was correct and
  structurally unreachable, so every dispatch inside a cap window consumed the
  issue's lifetime budget and booked a cascade strike for a condition that
  clears on its own. The transcript's terminal envelope is now read when, and
  only when, the vendor itself set `is_error`, and the table learned the
  wording (#1556)
- `nightgauge run <issue>` acts on the repository it was invoked for. The
  target was a string literal — `<owner>/nightgauge` — so the explicit-issue
  path could not reach any other repo whatever the checkout, the config or
  `--project` said. Issue numbers collide across repositories, so this was not
  only a "not found on board" annoyance: the command could plan, edit and open
  a pull request against a repository the operator never named. A new `--repo`
  flag takes precedence, the checkout's configured `repo:` is the default, and
  a run whose repository cannot be resolved is refused rather than guessed
  (#1553)
- Stage phase progress counts work that was observed. A deliberate skip now
  lowers the denominator instead of raising the numerator, so a stage that
  observed nothing no longer reads as nearly complete — `11/14 phases` on a
  stage whose rows were 11 skipped, 3 unreported and 0 complete. A running
  stage with no markers says so rather than showing a `0/18` that never moves,
  the tree no longer fabricates `complete` for phases before the one reported,
  and skips collapse into one expandable row. `abandoned` became a first-class
  phase status: Go has persisted it since the phase record existed, the schema
  rejected it, and the tree rendered it as `unreported` — losing the one thing
  it knows, that the phase started (#1558)
- The pipeline removes a run's worktree before deleting its branch. git refuses
  to delete a branch a worktree holds, and on the success path that holder is
  the run's own worktree — so `git branch -D` failed on every successful run,
  after the remote copy had already been deleted, and the run reported full
  cleanup anyway. Cleanup now reports whether the local ref is actually gone;
  a leftover branch still never fails a shipped run (#1561)
- A run that closes its own issue resolves the board to Done. The terminal
  status was decided from a reading of the issue taken before the merge, and
  the PR body's `Closes #N` fires at merge — so every self-completed run left a
  row reading In review on an issue GitHub had already closed. Done still means
  exactly one thing: the closure is observed from the forge at completion time,
  never inferred from the merge (#1562)

### Added

- `pipeline.adapter_fallback_chain` is now reachable on usage-cap exhaustion,
  not just on a stage-start prereq failure. When every tier of a provider is
  spent, the stage re-runs on the next installed and authenticated provider in
  the chain — `adapter_fallback_chain: [claude, codex, grok]` — and the hop is
  pinned for the rest of the run. See
  [docs/CONFIGURATION.md § Provider fallback](docs/CONFIGURATION.md#provider-fallback-pipelineadapter_fallback_chain)
  (#1545)
- An Action Center card when a usage cap changes how a run is routed, naming the
  stage, the tier or provider it moved to, and why — so the operator learns it
  from the product instead of from `go-backend.log` at 3am (#1545)
- `nightgauge autonomous start`, and `status` / `stop` that reach the running
  daemon. The daemon has always exposed a full autonomous control surface over
  IPC; the CLI wired two of thirteen. `status` printed `state.json` — which the
  scheduler writes and never re-reads — as the live answer, `stop` wrote the
  same file and reported a stop no running scheduler received, and `start` did
  not exist, so the fleet could only be started from the extension UI. Each verb
  now names which surface answered, so a state-file write is never mistaken for
  a live one (#1555, #1536)

## [0.3.0] - 2026-09-07

### Breaking / behaviour change

- **Sanitization now blocks.** `sanitization.mode` defaults to `block`, not
  `warn`. A Bash command or Task prompt matching a destructive, exfiltration,
  escalation or traversal pattern is refused and logged instead of logged and
  allowed. A repository that wants the old behaviour writes
  `sanitization: {mode: warn}` — that is the documented opt-out for one still
  calibrating its rules (#1519, ADR-021)
- **Scope drift and context budgets now enforce.**
  `pipeline.scope_drift_gate.enforcement_mode` defaults to `strict` and
  `pipeline.context_budgets.mode` to `hard`. A `type:docs` issue whose real diff
  reaches outside the allowlist blocks its PR, and a stage over budget is
  terminated rather than warned about. The `scope:cross-cutting` bypass label
  and `grace_percent` are the escape hatches; "avoid breaking existing
  pipelines" was a migration reason and migrations end (#1519, ADR-021)
- **Auto-merge is no longer set by default.** `pull_request.auto_merge` and
  `auto_merge_epic` both default to `false`, and both are pinned explicitly in
  the committed public-core `.nightgauge/config.yaml`. The pr-merge stage
  merges when CI is green; forge-side auto-merge on top lands the PR the moment
  its last check reports, past the gate the forge itself enforces (#1519)
- **`audit.enabled` is gone as an independent switch.** Audit emission follows
  `platform.enabled` — it needs a platform URL and key to do anything at all.
  An existing `audit.enabled: true` is read, warned about once and otherwise
  ignored; the `audit.*` tuning keys are unchanged, and
  `NIGHTGAUGE_AUDIT_ENABLED` still overrides in both directions (#1519)
- `knowledge.index_on_commit` and `ralph_loop.lint` are removed. Neither gated
  anything — the git hook was never implemented and the loop has no lint step —
  so both were switches that told an operator they had configured something
  (#1519)

### Changed

- **A runtime toggle no longer rewrites the committed team config.** Moving the
  concurrency slider, applying a dashboard recommendation, resetting a setting
  to the project tier or letting the startup `max_concurrent` migration run all
  used to rewrite `.nightgauge/config.yaml` — stripping its header comments and
  blank lines and leaving every checkout permanently dirty, one `git commit -a`
  away from publishing a personal preference as team policy. Runtime and UI
  writes now target `.nightgauge/config.local.yaml`, or `~/.nightgauge/config.yaml`
  for a machine-tier key; the team file changes only from an explicit user
  action that names it, and that write now round-trips through the YAML
  document so untouched keys keep their own comments. `nightgauge forge auth`
  likewise writes `github_auth.token` to the machine tier instead of the
  committed file (#1516)

- The knowledge base is **on by default**. `knowledge.enabled` now resolves to
  `true` when unset, so a repo with no `knowledge:` section scaffolds PRDs and
  decision logs at issue pickup instead of logging `knowledge.enabled=false and
knowledge_path is null` on every run. Every layer that read an absent key as
  "off" — the Go resolver, the SDK scaffold guard, the VS Code command guards
  and the skills' shell readers — now reads it as the default; only an explicit
  `knowledge.enabled: false` opts out, and the two reasons to (repo footprint
  and per-run token cost) are documented beside the flag. A feature that adds
  value to a workspace defaults ON — see
  [ADR-020](docs/decisions/020-value-adding-features-default-on.md) (#1513)

### Added

- `configs/config.example.yaml` — every shipped default written out with the
  reason for it beside the value. Copying it changes nothing; it exists so an
  operator can see what they are running under without reading the source, and
  `TestDefaultsAgree` pins all 44 values in it against the resolvers, so it
  cannot drift into fiction (#1518)
- `docs/CONFIGURATION.md` gains two reference tables that did not exist:
  **What ships on, and what it costs** names the per-run cost or repository
  footprint of every on-by-default gate — thirteen of which appeared nowhere in
  the reference at all — and **Off by default, and why** gives every off switch
  its one-line reason. The reason is also written into the Go struct or Zod
  JSDoc where a switch has one, so it is next to the code that reads it (#1518)

- Six defaults now ship on that were off for a reason that had expired:
  eval-advice routing and router auto-tune (`model_routing.use_eval_recommendations`,
  `auto_tune`), cross-project complexity transfer, multi-repo knowledge
  aggregation, Codex session resume, and gate relaxation for docs-only and
  config-only changes. Each was defaulting off for a rollout or a migration,
  neither of which is the repository-footprint or per-run-cost reason the rule
  allows. `project.sync.enabled` gets a written default (`false`) and a docs
  section — it previously had neither (#1519, ADR-021)

- A shipped default now has one value. `TestDefaultsAgree` in
  `internal/config` reads the extension's `DEFAULT_CONFIG`, the
  `nightgauge config init` template and the `docs/CONFIGURATION.md` reference
  tables and fails when any of them disagrees with the Go resolver, so the
  next divergence is a red build rather than a surprise in someone's
  workspace (#1517)

- A run's size now comes from three sources, not one: the issue's `size:*`
  label, then the size the run's own feature-planning stage assessed, then the
  complexity estimator — with `size_source` recorded beside it, and
  `planner_size` kept even when a label won so a disagreement stays measurable.
  Twelve of fourteen runs on 2026-09-06 recorded no size at all, and every one
  of them had already assessed one, so cost calibration was learning from almost
  nothing (#1515)
- When feature-planning finishes and the issue carries no `size:*` label, the
  planner's assessed size is applied to the issue — one REST call, no model
  spend — so the next run of that backlog is routed from a real size instead of
  the router's default. An existing label is never overwritten, agreeing or not
  (#1515)
- `nightgauge autonomous status` now answers whether a VS Code reload is safe:
  `Stopped — 2 pipeline(s) still running (#313 flutter, #1429 platform); reload
is not safe yet`, and `Stopped — 0 running; safe to reload` once they land.
  Stop lets in-flight slots finish; a reload aborts them — and "Stopped" alone
  read exactly like "safe to reload" at the moment it was not. The count comes
  from the run registry, so manually picked-up runs are included, and
  `--json` carries it as `running_pipelines` (#1511)
- `nightgauge autonomous clear-failures <owner/repo#N>` (or `--all`) lifts the
  per-issue lifetime failure cap that quarantines an issue. It was reachable
  only from the IPC method and a VS Code command, so an operator on a headless
  host could not release a quarantine without editing `state.json` by hand. It
  clears on the live scheduler when a daemon is up and rewrites the state file
  when one is not, and `autonomous status` now lists every issue's counter as
  `n/2` and marks the ones at the cap (#1487)

### Fixed

- The Action Center's mutating verbs can no longer hang. `attention resolve`,
  `ack`, `mute` and `unmute` blocked forever over IPC — an established socket,
  a daemon that logged nothing, and no working way to resolve a card from the
  CLI or the sidebar — while `list` and `show` stayed instant. The store ran its
  transition listeners inside the per-directory lock, and the daemon's listener
  writes `attention.event` to the extension's stdio pipe: a peer that stopped
  draining that pipe blocked the write, and the write held the lock every writer
  in every nightgauge process serialises on. Listeners now fan out on their own
  goroutine after the lock is released, the lock itself has a bounded acquire,
  and every mutating IPC method carries a deadline and returns a real error
  (#1539)

- A card the platform mirror rejects for a schema reason is quarantined instead
  of retried forever. One card was re-pushed and re-rejected on 931 consecutive
  sweeps for a two-character `lifecycle.resolved.actor`; a validation verdict is
  a pure function of the payload, so it is now reported once with the offending
  field named and dropped from the sweep until the card's content changes. The
  matching minimum is enforced locally at the moment a resolution is recorded,
  so an unsyncable card is never created (#1539)

- A deterministic issue-pickup reports its phases. The stage's primary path is
  the extension's `ContextAssembler.generateDeterministicContext` — no LLM, so
  no skill phase markers, so nothing ever reached the phase tracker — while
  `PHASE_REGISTRY["issue-pickup"]` declares 14 phases. Every run therefore
  rendered `0/14` for the stage's whole life and `14 unreported` the moment it
  succeeded. The path now reports the five registry waypoints it actually
  performs (`validate-environment`, `issue-selection`, `issue-analysis`,
  `blocked-dependency-gate`, `write-context`) as start/complete and the
  remaining nine as `skipped` with the reason "deterministic pickup path", so
  the tree shows live progress and settles at 14/14 with zero unreported rows.
  This is the TypeScript half of the reporter #1247/#1398 gave the Go
  deterministic runners; `PHASE_REGISTRY` now documents which of the three
  producers — skill markers, the Go reporter, the TS deterministic path —
  serves each stage (#1534)
- `pr-create` no longer waits for CI, and is no longer killed for doing so. Its
  Phase 3.5 ran `nightgauge ci wait --timeout 15` right after opening the PR and
  sat on it, emitting no commit, file, phase marker or tool call the whole time
  — so every clock the progress-runaway monitor has went cold precisely while
  the stage was behaving correctly. One run was terminated at 930s with its PR
  open and running checks, reported as "PR creation failed", charged a lifetime
  failure and re-dispatched. Phase 3.5 is now a single non-blocking snapshot of
  the check rollup recorded into `ci_monitoring` (`final_status: pending` while
  checks run); pr-merge already owns CI polling and auto-fix, and the
  deterministic Go pr-create runner never waited either (#1531)
- A failure report no longer claims "PR creation failed" about a PR that exists.
  When pr-create is killed after Phase 3.6 verified an OPEN PR, the report names
  and links that PR and describes a post-create stall, so the operator is not
  sent to re-create work that already shipped. The orchestrator now records the
  verified PR number on the pr-create failure path as well as the success path,
  which is what made the distinction visible (#1531)
- A re-dispatched issue that already has an open pipeline PR now resumes at
  pr-merge instead of re-planning. The #500 fast-forward only fired when
  pipeline state remembered pr-create completing, and a re-dispatch satisfies
  neither half of that — the new slot's state is empty while the reused worktree
  still holds `pr-{N}.json` naming the open PR. One re-dispatch spent $2.11 and
  16 minutes re-running issue-pickup through pr-create to rediscover a PR it had
  opened 43 minutes earlier, and pushed more commits onto it. An open PR
  recorded on disk is now proof enough on its own (#1531)
- Refinement now runs in extension (IPC) mode. It had no execution path there at
  all — the daemon builds its scheduler without a CLI adapter, so every cycle
  logged `disabled: no IPC dispatcher registered` and every dispatch went
  unrefined, while the product default said refinement was on. It now crosses
  the same stage bridge every pipeline stage uses, and each refinement writes
  one line naming its tier and source (#1529)
- `refinement_max_concurrent` bounds concurrent refinements, not handoffs. The
  slot is held until the refine skill exits in every mode, so a failed
  refinement is recorded as a failure instead of being labelled refined (#503)
- The Slack notification switch's comment said it was off "so an existing config
  without this block is unaffected" — a backward-compatibility note, which is
  not one of the reasons an opt-out may exist. It is off because it needs a bot
  token and a channel, and now says so (#1518)

- Nineteen configuration keys shipped a different default depending on which
  surface you asked. `platform.telemetry.enabled` was documented as opt-out
  and shipped off; `pipeline.ci_timeout` was 10 in the extension and 300 in
  the docs, in different units; `pipeline.max_concurrent` was 1 in one place
  and 3 in two others; `pull_request.auto_merge` defaulted on against a
  documented off; `knowledge.auto_prune_on_merge` was read by the pr-merge
  stage but stripped by the extension's schema. Each now has one value stated
  once. `autonomous.safety_rails.budget_ceiling` and `health_gate_min` are no
  longer described as "0 = unlimited/disabled" — they always resolved to
  500000 and 30, and they now resolve through `config.ResolveSafetyBudgetCeiling`
  and `config.ResolveHealthGateMin` so writing the block to tune one rail no
  longer zeroes the others (#1517)
- `model_routing.mode` and the top-level `feedback_loop.*` thresholds had
  defaults only on the TypeScript side, so a CLI-only workspace with no config
  block routed and monitored differently from the same repository opened in
  VS Code. Both now resolve in `internal/config` (#1517)

- An Action Center card no longer asks for a decision without showing what is
  being decided. Every card naming a repo and an issue (or PR) now leads with
  `Open in browser` — the link is derived when the producer set none — and a
  `View details` entry opens the card's reason, its options' consequences and,
  for an architecture-approval card, the run's plan file, without resolving
  anything (#1509)
- The dependency scanner recognises the board field's own spelling of the
  keyword — `blockedBy`, `blocked-by`, `blocked_by`, `dependsOn`, `depends-on`,
  `depends_on`, with or without surrounding backticks or bold markers — and a
  keyword now claims every repo-qualified reference in its sentence, not just
  the one next to it. An issue whose body said "`blockedBy` owner/repo#N"
  produced no edge and was dispatched over an open cross-repo blocker (#1505)
- A planning stage that refuses an issue blocked on someone else's open work now
  ends the run `blocked` instead of halting the repository. The feature-planning
  skill mandates one shape for an open prerequisite — a `PLAN_REVISION_NEEDED`
  signal with no backtrack target, a `blocked-on:` evidence marker and no plan
  file — and `readFeedbackSignals` dropped exactly that shape before the fork
  written to handle it could run, so a correct refusal was booked
  `premature_turn_end`: a public failure comment, a repo-wide autonomous halt,
  and the issue reverted to Ready to be dispatched and convicted again. The
  reader now keeps a blocking signal carrying an external-blocker marker
  regardless of its type or target, through the same single marker definition
  the fork uses, and the run leaves the blocked finding, issue comment and
  Action Center card behind. The permanent `owner-action` park stays gated on
  the signal type, so a blocker that will clear does not park the issue for
  good (#1504)
- A dependency keyword in an issue body now claims only its own sentence rather
  than every `#N` to the end of the line, and every keyword on a line is
  honoured rather than only the first. A line reading "Blocked by Epic #295"
  followed by a second sentence of prose that mentions Epic #301 declares one
  dependency; the scheduler was reading the prose reference as a hard edge and
  holding two ready issues — and, through the epic cascade, their siblings —
  indefinitely. A semicolon in front of another reference still separates one
  list, so `Blocked by #1187; #1190` is unchanged (#1502)
- A `Part of #N` parent link under a `## Dependencies` header is no longer read
  as a dependency on the parent epic. The same-repo dependency parsing added in
  #1492 treated every line in a dependency section as a declaration, and real
  issue bodies put the epic membership line there — so a child issue blocked on
  its own epic, which never closes before its children, and the epic cascade
  spread the deadlock to every sibling in the wave. Parent, `Sub-issue of`,
  `Child of`, `Tracks` / `Tracked by`, `Related`, `See also` and the closing
  keywords are excluded on the same grounds, while a dependency that merely
  mentions one of those words in its description still gates (#1497)
- Worktree containment no longer blames a stage for a branch ref that moved
  under a still-untouched checkout. `git status` is relative to HEAD, so a raw
  `git update-ref` on a checked-out branch makes the whole commit delta read as
  dirt nothing wrote — which killed three concurrent slots in three different
  repositories for one identical 31-path "breach" none of them committed. The
  baseline now records each repo's HEAD, subtracts exactly what a HEAD move
  explains, and warns with both SHAs; anything the move does not explain is
  still attributed. A repo another running slot owns is warning-only too.
  `ResetLocalBranchToRemote` — the ref writer that caused it — refuses
  `main`/`master`, refuses a branch another worktree holds, and moves ref and
  tree together when the caller's own checkout is the holder (#1499)
- A `feature-validate` stage waiting on a long external process is no longer
  killed for waiting. The runaway monitor now counts a declared child process
  that is still alive, byte growth of a declared progress log, and a tool call
  still in flight as activity that defers the kill and suppresses the churn
  detector. A Playwright suite mid-run cost one downstream issue two kills at
  ~$1.20 each, and another stage was killed at 810s with its own `git commit`
  still running — the commit counted as progress the moment the call was
  issued, then the window expired underneath it. Stages declare a child with
  `NIGHTGAUGE_PROGRESS: {"pid": …, "log": …}`; deferral is capped at 20 minutes
  so a wedged child cannot make a stage immortal, and a loop that declares
  nothing is still killed at the window (#1488)
- The `blocked` label now actually stops autonomous dispatch: it joins
  `owner-action` in the default `autonomous.exclude_labels` set and in the
  required-label registry that `nightgauge label ensure` provisions. The
  label's own description says "the scheduler skips it" and nothing
  implemented that, so an operator applied it, believed the issue was held,
  and the next scan dispatched it anyway (#1492)
- A dependency declared in an issue body without a repo token — "Depends on:
  #1187", "Blocked by #1187", a list under `## Dependencies` — is now a real
  scheduler edge, and lands in `dependencies.blockedBy` at pickup. Only the
  repo-qualified spelling ("Depends on: platform #535") was parsed before, so
  the scheduler was stricter about a dependency in another repository than
  about one in its own: an issue whose prerequisite was still open dispatched,
  and feature-planning discovered it mid-plan by reading prose the scheduler
  had ignored. A `#N` in narrative prose is still not a dependency (#1492)
- feature-planning has a worked example for the case above — an open
  prerequisite found during planning — so the stage emits a blocking signal
  with the `blocked-on:` evidence marker instead of researching the convention
  in another repository until its turn ends (#1492)
- A stage the scheduler itself killed — an operator pressed Stop, or a cancel
  tore the run down — is recorded as `operator_stop` instead of a bare pipeline
  failure, and is exempt from the issue's lifetime failure cap and from the
  cascading-failures breaker. Two stages in flight when Stop was pressed exited
  143 with nothing a classifier could read, charged their issues a failure
  each, and with one unrelated failure tripped the fleet breaker — halting the
  workspace the operator had only asked to pause (#1487)
- A cascade of pipeline failures that all share one terminal kind is charged to
  the pipeline, not to the issues: the lifetime failure counters are left
  untouched and the increments already made inside the window are refunded.
  Three issues across three repos reached 2/2 on a stage-gate defect that had
  already been fixed and shipped, and the fix could not reach them. Failures of
  differing kinds still count exactly as before (#1487)
- A run halted for a human — the architecture-approval gate, or a stage
  declaring an issue not pipeline work — now stays halted. The autonomous
  rescan re-admitted every still-open failed item, which is exactly what an
  issue awaiting a person looks like, so an approval gate was re-dispatched
  three seconds after raising it and spent 17.6 minutes and $4.25 on a
  production-touching change nobody had approved. Failed items now carry their
  terminal kind, and a human-decision kind is released only by the action its
  message names: the `approved:architecture` label or approval file, or an
  explicit `autonomous resume`. Ordinary failures are still retried, and state
  files written before the field loads unchanged (#1486)
- A completed feature-dev run whose deliverable is missing `build_verification`
  is now derived from git rather than failed, when the stage worktree holds real
  changes — the same repair #1076 already applied to an absent handoff, stamping
  `handoff_source=derived` and `build_verification.status=unverified` so
  feature-validate runs the suite for real. A docs-only run that changed five
  files and ran its build clean was failing here, reverting its issue to Ready
  and halting the whole repository behind it. A clean worktree, and a recorded
  build failure, still fail exactly as before (#1482)
- The deliverable policy no longer stamps a contract version onto a document
  whose required objects it has not checked: a `build_verification` recorded as
  free text under `quality_checks.build` is named untrustworthy rather than
  silently certified, because mapping prose to a build verdict is the inference
  the closed rule table forbids (#1482)
- Run records from the autonomous / extension pipeline now report the route the
  run was actually taken under and the stages it actually skipped. Every record
  written through `pipeline.notifyComplete` carried a hard-coded
  `routing.path: "standard"` and an empty `skip_stages`, so a trivial-route run
  that correctly skipped feature-planning was recorded as a standard run that
  skipped nothing — a record that contradicted its own trace and made a
  fast-tracked run read as a bug (#1484)
- The scheduler reads the issue context's routing decision from
  `routing.suggested_route`, the key the schema defines. It decoded
  `routing.path` — a key no producer writes — so the value was always empty and
  every run record it wrote reported the standard route (#1484)
- `scripts/check-changelog.sh --extract` reads the root changelog only and no
  longer requires the extension changelog to exist — a single-changelog
  repository's first release run failed at its own changelog gate because its
  extract call omitted `--extension none` and the readability check applied to
  every mode (#1473)

## [0.2.3] - 2026-09-05

The first release cut under the changelog contract: every entry below was
written for the reader of this release, the tag was refused until this section
existed, and these notes are the GitHub Release notes verbatim. 100 commits
since 0.2.2.

### Added

- **The changelog is part of the release.** This file is reconciled with the
  three shipped releases (it had read "no release has been cut yet" through all
  of them), `scripts/check-changelog.sh` enforces that every released tag has a
  dated section here and in the extension's changelog, `release.yml` refuses a
  tag without one and publishes the section as the GitHub Release notes, and
  the same script and gate are adopted across the workspace's repositories
- **One scheduler per workspace.** The serve claim is a lease: a second
  `nightgauge serve` in the same workspace attaches to the running scheduler
  instead of starting a rival, and a wedged holder is detected and replaced
  (#1349)
- **The GitHub API ledger is always on** and bounded, read by the status bar,
  `nightgauge api-usage` and the attention sweep; `api-usage --budget` prices
  a full board read against the hour's remaining GraphQL quota before a bulk
  pull spends it (#1347, #1428)
- **Knowledge base provenance and portability.** Every knowledge entry carries
  one frontmatter contract (Go and TypeScript agree on it); stages stamp
  provenance and a trust tier, `knowledge stamp` writes it, `knowledge
validate` enforces OKF conformance pre-merge, recall and metrics weigh trust
  tier, status and `stale_after`, the VS Code tree shows the tier, `index.md`
  and `log.md` replace `README.md`, and `knowledge export --okf` resolves
  wiki-links into a portable bundle (#1365, #1366, #1367, #1368, #1369, #1370,
  #1371)
- **The pipeline watches `main`'s own run after it merges** and raises a card
  when the default branch goes red — the PR check was a prediction, this is
  the observation (#1249). `scripts/post-merge-check.sh` scripts the same
  question for operators, and refuses to call an empty check list green
  (#1038)
- Deterministic stages report their own phases live and in their result,
  instead of jumping from 0/14 to 14/14 skipped; the `pr-create`/`pr-merge`
  CLI route does the same (#1247, #1397)
- `nightgauge doctor` flags any process on the machine whose working directory
  is inside a pipeline worktree — including a worktree git has already removed
  — the leak that blocks a later `git worktree remove` (#519)
- `scripts/ci-critical-path.sh` ranks a CI run's jobs and steps by wall clock
  and each step's share of the critical path (#1218)
- The extension is published to Open VSX alongside the VS Code Marketplace,
  from the same on-demand publish run (#1316)
- A new terminal kind, `git_transport_auth_failed`, so a push that died for
  want of credentials is booked as what it was, not as agent misbehaviour
  (#878)
- The clean-install end-to-end gate provisions its throwaway repository under
  a configurable owner and captures VS Code's output-channel logs as evidence
  (#1324, #1330)

### Changed

- The feature-planning context's `complexity_assessment.size_label` is the
  planner's own assessed size and is always populated. It was documented as
  "Size label from issue", which told the skill to echo a label back — so a
  label-less issue wrote `null` and the size the planner had plainly reasoned
  about was never recorded (#1515)
- The "this run cannot calibrate the pre-flight cost estimate" warning fires
  only when a run has no size from any of the three sources. It used to fire
  whenever an issue had no `size:*` label, i.e. on nearly every run (#1515)
- The autonomous refinement scan now refines issues in **dispatch order**
  instead of oldest-first: board `Ready`, then board `Backlog` with a Priority,
  and only then the rest of the open backlog. Issues that can never dispatch —
  an `owner-action`/`blocked` label, `In progress`/`In review`/`Done` on the
  board, an open linked PR, or a hold awaiting a human — are skipped, and tier 3
  never takes the hourly rate rail while higher-tier work is unrefined. The
  dispatch scan also refines the issue it is about to enqueue when a refinement
  slot is free, and dispatches it unrefined with a log line when none is. The
  new `autonomous.refinement_backlog` (default `false`) is the cost opt-in for
  sweeping the backlog at all — a 165-issue backlog is ~17 hours of model calls
  on issues that may never run (#1514)
- `nightgauge serve` shuts down through a bounded drain: in-flight board
  writes get a grace period, then a bounded cancel, instead of being abandoned
  on SIGTERM (#489)
- The autonomous refinement scan rotates its starting repository each cycle,
  so the same repo no longer consumes the whole budget every time (#502)
- The serve claim registry prunes its dead records on start, and every record
  names its workspace (#1426)
- Paused or corrupt snapshot protection is bounded by one `SnapshotRetention`
  in every workspace — a CLI-only workspace can no longer protect a worktree
  forever — and `worktree sweep` names which arm protected each issue (#443)
- The Pause/Resume Pipeline commands act on the live run, offering a picker
  when more than one is live, instead of always targeting the singleton (#423)
- Board reads: the dependency graph and `board.counts` come from the daemon's
  snapshot cache rather than live queries, and the rate-limit gate releases
  with jitter so waiting processes stop re-firing in lockstep (#1343, #1344,
  #1346)
- The `doctor` token-scope check and the extension's GitHub auth pre-check
  accept fine-grained and GitHub App tokens (#1331, #1333)
- `@nightgauge/sdk` is marked private until an npm launch is decided (#1314)
- CI: the mirror drift self-test builds its fixture once instead of sixteen
  times, and the two Go test passes run concurrently inside one job (#1218)
- Orchestrating sessions pick a subagent's model by the shape of the task;
  the rule is recorded in `CLAUDE.md` (#1381)

### Fixed

- **Licensing:** `license validate` carries the machine binding, and a
  `MACHINE_LIMIT` rejection is reported as a full seat rather than "key not
  accepted" (#1334, #1454)
- **Attention / Action Center:** the store's critical section holds across
  processes and every writer stages at its own temp path, so two processes
  materialising one card no longer tear each other's bytes (#1425); an action
  is attributed to the GitHub login, not the OS username (#1418); an operator
  steer reaches disk before its verb runs, and is written where the run reads
  it (#1407, #1410); a persisted card can no longer carry a shape the platform
  rejects (#1405); a misrouted relayed resolve is named and contained rather
  than mistaken for a rejection (#1421); the CLI verb executor honours its
  context and sweep verb failures are recorded (#1449, #1450, #1451);
  default-branch health raises an FYI card when only non-required checks fail
  (#1250); event-driven sweeps are gated behind the board change probe (#1345)
- **Orchestrator:** one scheduler config builder, `onCycleComplete` fires on a
  graph failure, and a local `EACCES` is no longer classified as a forge
  permission error (#1445, #1446, #1447); the `pr-merge` runner resolves its
  forge client per run (#1396); a graceful-stop CLI that exits 0 keeps its
  failure text (#564); the registration wait shares the file's poll budget
  (#1453); `autonomous run` has a stage adapter, so the CLI-only dispatch
  branch can execute (#1336); a BLOCKED PR with zero check runs waits for CI
  instead of being called a dirty merge state (#1027); every detached
  goroutine in `wave_orchestrator.go` and `epic.go` is pinned to an allowlist
  (#491)
- **IPC:** the `autonomous.*` lifecycle handlers report the state they
  observed instead of the one a 50 ms sleep assumed (#494); `BindSocket`
  probes before it unlinks, so a second daemon cannot steal a live socket, and
  listen-readiness is a synchronous contract (#1158, #1429)
- **Run history:** the append's own retention prune no longer deletes the
  record it just wrote (#1455); a terminal failure before any stage persists
  its reason and a pre-dispatch exit record (#1329); the retro decides the
  terminal kind the record names (#1448)
- **Terminal kinds:** a GitHub throttle is a transient backoff, not a lifetime
  failure (#1391); every gate failure names its kind instead of classifying as
  `subagent_crash` (#1237); a CLI-mode failure's stage-exit record carries
  `terminal_kind` and `stderr_tail` (#563); an auth failure no longer
  classifies as a stall (#565)
- **Learning and health:** a retry escalation is not booked as a
  model-routing miss (#1002); the execution-history feeder populates
  `selectionSource`, making the model-routing dimension reachable (#461); a
  dimension with no data no longer votes in the overall score (#1197)
- **GitHub:** `nightgauge run <issue>` finds Ready issues again — `GetItem`
  filters the board by `repo:<owner>/<repo> #<N>` (#1337); the board scan
  detects label truncation and the dispatch exclusion fails closed (#998);
  Projects V2 "temporary conflict" mutations are retried (#1328);
  `SummarizeWindow` tells "no header" from a genuine cached `remaining: 0`
  (#1452)
- **VS Code:** the last write-then-rename sites use a unique temp name (#786);
  a timed-out webview render still disposes its panel (#1327); the webview
  message-handler gate covers arrow-property handlers and fails closed on
  unparsed forms (#1199); the dashboard firewall badge reflects the resolved
  sanitization mode (#986); the slot output channel is redacted at its sink
  and the CI evidence artifact is scrubbed (#1335)
- **CLI:** the scope-drift and version-downgrade gates receive the `--repo`
  config backfill (#548)
- Audit-filed sub-issue and epic bodies satisfy the required-heading contract
  (#1116)
- The publication-boundary ceiling is read from the mainline, not from
  whatever the diff is pinned to, so a long-lived branch stops measuring
  against a stale ceiling (#1291)
- CI and scripts: the skill-metadata validator's field checks cannot be broken
  by an early-exiting reader (#1442); the change-class test no longer races
  `grep -q` against its writer (#1290); a transient upstream 5xx is not a dead
  link (#1404); the post-merge green-wait says what it is waiting for and how
  to skip it (#1414); the clean-install gate builds on amd64, uploads its
  hidden run directory, and removes its 2 GB image on every exit path (#1325,
  #1326, #1456)

### Security

- `golang.org/x/crypto` to v0.56.0 (GO-2026-6354, GO-2026-6355) (#1323)
- `fast-uri` 3.1.5 → 3.1.7, four high advisories transitive via `ajv` (#1317)
- Post-release audit of the release path: publish on the tag ref only, hardened
  workflows, checklist trued up (#1321)
- Scheduled LLM workflows split into a read-only model job and a model-free
  write job (#1304)

## [0.2.2] - 2026-09-02

The first build published to the VS Code Marketplace (pre-release channel) and
to Open VSX. Same product as 0.2.1; the listing and the package were fixed
before publishing.

### Changed

- The VSIX no longer ships source maps or type declarations (23 MB and 1,000+
  files smaller) and drops the plugin mirror's test files (#1302)
- Listing metadata: an `AI` category, `extensionKind: workspace`, and explicit
  untrusted-/virtual-workspace declarations (#1302)
- README is the Marketplace page: real dashboard and notification renders
  replace the hand-built mockups; contributor sections moved to the repository
  (#1302)
- Release pipeline: one Marketplace publish path (`marketplace-publish.yml`,
  on demand, on the tag ref), 0.x packaged as pre-release, a guard that no
  source maps ship, dead workflows removed, timeouts and concurrency on every
  workflow, CodeQL for Actions, Docker in Dependabot (#1299, #1303)

### Fixed

- `marketplace-publish` no longer binds the tag-only `production` environment,
  which refused to run it (#1299)
- Scheduled LLM workflows: read-only model job, model-free write job (#1304)

## [0.2.1] - 2026-09-02

First public version — GitHub Release with the Go binary for macOS (Apple
Silicon and Intel) and Linux x64, Homebrew cask, and per-target `.vsix` files.
There is no Windows build yet. The Claude Code (`claude` CLI) adapter is the
supported path; the Codex, Gemini, Copilot and direct-API adapters are beta.
Multi-repository workspaces and autonomous mode are available but less finished
than the single-repository loop.

`0.2.0` was tagged on 2026-09-01 but never published (see below). `0.2.1` is
that tree plus the release-pipeline fix (#1296).

### Added

- **Action Center** — repo-scoped attention sweep surfacing decision requests,
  default-branch health, human gates, and terminal failures as cards you can
  act on, with standing-condition semantics and fingerprint-based auto-resolve
  (#98, #99, #103, #189)
- Approve the architecture gate directly from an Action Center card (#181)
- A coverage-gap card can add the missing repository to the workspace in one
  click instead of being a dead end (#728)
- **Slack notifier** — bot-token based, with live-updating run messages, a
  settings UI and a `Configure Slack` command; Go-side alerts reach Slack
  through the same sink (#1081, #1082, #1088)
- **Adapter usage & quota** — a status-bar meter (click to cycle windows) and
  a dashboard panel showing every usage window, per-model breakdown, burn rate
  and projected exhaustion (#685, #694, #698)
- Claude Max plan usage shown as percent used and reset time — the footer
  reports 5-hour and 7-day limits rather than dollars — and the operator can
  declare their Claude plan (#710, #734, #819)
- Opt-in, tiered reporting of adapter usage; telemetry is now opt-out by
  default with the disclosure moved alongside the setting (#737, #739)
- **Workspace Repositories** section in Nightgauge Settings, backed by
  `nightgauge workspace repo add|remove|list` (#715, #729)
- Notifications config block now has a settings surface (#1097)
- Repository-aware project settings — per-repository configuration in
  multi-repo workspaces, with drift detection between layers (#47)
- `max_model` caps automatic model routing per stage (#1216)
- Grok Build CLI adapter (beta) (#529)
- Adapter Doctor probes each CLI adapter's model catalog, flags a stale
  bundled binary, and reports whether every stage can run at all (#509, #602,
  #608, #867)
- `nightgauge --version`, `nightgauge api-usage` (a GitHub API request
  ledger), `nightgauge label rename`, and `nightgauge check-triage` verbs
  (#725, #857, #904, #1265)
- A **Show Diagnostics** command; the six output channels are consolidated
  into one with a durable log sink (#761, #1068)
- Halted repositories are badged in the tree, and unchecked repositories are
  no longer polled (#1236)
- Stage-exit forensics — every stage records its last ten Bash commands, exit
  codes and stderr tail, so a failed run can be diagnosed without re-running
  it (#149, #158)
- Test-execution evidence — `feature-validate` must show a suite actually ran
  before it passes (#176, #1264)
- Scheduled automations that stop firing are noticed and reported (#1005)
- Backlog groom skill for periodic validity, worth and priority re-assessment
  (#614, #1111)
- A guided first-run onboarding webview (`nightgauge.showGettingStarted`)
  walks a new install from claiming an issue to a merged PR; it opens once per
  install in a workspace that is not yet initialised
- `nightgauge forge` — a forge-agnostic command surface (`auth whoami`,
  `repo view`, `graphql`, and the issue/PR/board verbs) that the skills call
  instead of `gh`; fifteen skills migrated, `IB_FORGE=gitlab` works end to
  end, and a lint gate refuses new direct `gh` calls
  ([ADR-008](docs/decisions/008-skill-forge-cli.md))
- Slash-command contract
  ([ADR-007](docs/decisions/007-slash-command-skill-invocation-contract.md)):
  every command file opens with a banner that invokes its skill,
  `nightgauge preflight skill-banners` enforces it, `spike validate` rejects a
  spike without a recommendations block, and epic creation must declare its
  decomposition path
- GitHub native sub-issues: epic progress is read from the sub-issues API,
  with body-text references as the fallback; see `docs/SUB_ISSUES.md` (#38)
- The `feature-dev` quality review runs six parallel review subagents —
  documentation, performance and accessibility alongside code quality,
  security and tests (#10)
- Supply-chain hardening of the release path: every GitHub Action SHA-pinned,
  an SPDX SBOM per release archive, a generated `THIRD_PARTY_NOTICES` in the
  VSIX and every archive, and a valid SPDX license identifier (#136)

### Changed

- The Claude Code adapter is documented as the supported path; other adapters
  are marked beta, and the Quick Start now matches what a Marketplace install
  actually does (#903, #1140)
- Ready Issues view defaults to a smart sort (Priority → Unblocked → Size →
  Age) instead of board order
- Model pricing, effort tiers and thinking interlocks come from the model
  registry alone; the extension's own pricing table is gone (#97, #415, #437)
- Cost forecasts are priced through the serving adapter's provider, and every
  billable token pool (including cache reads and writes) is counted (#393,
  #588, #721)
- Per-stage cost estimates are calibrated from run history rather than
  rescaled proportionally (#114, #241, #1226)
- A stage that reports an issue is not pipeline work exits with a finding
  instead of a failure (#1164, #1242)
- A terminal failure halts only the repository it happened in, not the whole
  machine (#1166)
- A chronically failing issue is quarantined instead of pausing the fleet, and
  transient provider outages back off with a retry ceiling rather than
  tripping the circuit breaker (#197, #201, #211, #284)
- A killed stage's commit is preserved and the run resumes at `pr-create`
  instead of restarting (#209, #269)
- GitHub polling pauses while views are hidden and the window is unfocused;
  board reads are shared across repositories on the same project and gated
  behind a cheap change probe (#496, #859, #922, #1098)
- Worktrees, local branches and stashes the pipeline creates are reclaimed on
  every terminal outcome, with squash merges detected by content rather than
  ancestry (#118, #215, #334, #587)
- Writes that escape the run's worktree are captured and attributed instead of
  silently landing in a sibling repository (#138)
- Autonomous dispatch refuses issues in the running binary's own repository
  and gates on author trust (#272, #310)
- Runaway detection no longer kills a stage that is still making progress, and
  a stage waiting on a tool call is not killed for waiting (#133, #162, #1086)
- Settings follow a documented seven-tier precedence chain
  (`defaults → global → project → local → runtime → env → cli`) with a
  Team / Machine / Runtime placement guide in `docs/CONFIGURATION.md`

### Fixed

- Open GitHub and Open Log tree actions do what they say, and tree item ids
  are stable across refreshes (#1211, #1280)
- The settings webview's dead buttons work again, it no longer nags about
  setup on an uninitialized repo, and it reports its real auto-accept default
  (#905, #1067, #1117)
- Knowledge view finds the knowledge base in every worktree layout, and
  Related Decisions shows real decisions (#1224, #1225)
- Empty, blocked and awaiting-decomposition epics are told apart in the tree,
  and a label-only epic with no sub-issues is visible at all (#671, #681)
- Adapter auth failures are surfaced instead of halting the queue (#1172)
- Merges past failing non-required checks now say which checks they passed
  (#1252)
- Phases the pipeline never observed are no longer reported as skipped, and a
  failed run stops reporting Health 100 / Excellent (#1062, #1251)
- Stage kills terminate the whole process group, not just the direct child
  (#1256)
- Token and cost telemetry is recorded on every stage-exit path, including
  Codex-routed stages and the run's terminating stage (#69, #113, #116, #187)
- The local branch survives a successful merge, and a branch is never called
  safe to delete while a worktree holds it (#167, #640, #1044)
- Forked branches are detected before a run starts rather than at push time,
  and pushes go through the git CLI so SSH remotes work (#164, #880)
- Standing attention cards stop re-syncing on every sweep and stay open when
  their resolve verb fails (#247, #1245)
- Discord and Mattermost embeds report honest labels, totals and cost, with no
  dangling branch arrow (#408, #678)
- Board membership is keyed on (repository, issue number), and a post-merge
  rollup that could not add the board row now repairs it (#145, #813)
- Run records have a single authoritative writer, ending duplicate and
  cross-contaminated history entries (#143, #827)
- Both assistant tool-call delivery shapes are handled by one code path, fixing
  dropped prompt detection and missing command capture (#170)
- Health snapshots and retros are attributed to the repository whose run
  produced them (#1063, #1232)
- The epic checkpoint can be configured and actually fires; a parent epic is
  resolved against its own repository (#1000, #1184)
- The release run resolves the triggering tag, not the release-candidate tag
  on the same commit (#1296)

### Removed

- The Workflow dashboard view (#1225)
- The `stage_overrides` knob, superseded by `max_model` (#1216)
- The configurable `*_env` credential fields and dead sanitization keys (#987,
  #1112)
- The `useGoBinary` setting, the queue-reorder surface, and the Focus Mode
  ROI comparison — none of which did anything (#974, #979, #981)

### Security

- Credentials moved into VS Code secure storage
- Output channel and configuration inspection are redacted; merged settings
  stay local
- Configuration paths that escape the workspace are rejected
- Resolved Go and JavaScript CodeQL findings, including two polynomial-ReDoS
  regexes, and cleared high-severity npm advisories (#72, #317, #320)

## [0.2.0] - 2026-09-01

Tagged but never published. The release run resolved the release-candidate tag
on the same commit and stopped before attaching any artifact (#1296). The tree
shipped as [0.2.1]; nothing was released under this version.

## [0.1.0] - 2026-01-15

The first internal build of the VS Code extension, before the repository was
public; never tagged here. Pipeline orchestration sidebar, Ready Issues view
with GitHub Project board integration, dashboard, context file viewer, and
the first set of commands and settings. Recorded so the extension's changelog
and this one name the same versions.

[Unreleased]: https://github.com/nightgauge/nightgauge/compare/v0.8.13...HEAD
[0.8.13]: https://github.com/nightgauge/nightgauge/compare/v0.8.12...v0.8.13
[0.8.12]: https://github.com/nightgauge/nightgauge/compare/v0.8.11...v0.8.12
[0.8.11]: https://github.com/nightgauge/nightgauge/compare/v0.8.10...v0.8.11
[0.8.10]: https://github.com/nightgauge/nightgauge/compare/v0.8.9...v0.8.10
[0.8.9]: https://github.com/nightgauge/nightgauge/compare/v0.8.8...v0.8.9
[0.8.8]: https://github.com/nightgauge/nightgauge/compare/v0.8.7...v0.8.8
[0.8.7]: https://github.com/nightgauge/nightgauge/compare/v0.8.6...v0.8.7
[0.8.6]: https://github.com/nightgauge/nightgauge/compare/v0.8.5...v0.8.6
[0.8.5]: https://github.com/nightgauge/nightgauge/compare/v0.8.0...v0.8.5
[0.8.4]: https://github.com/nightgauge/nightgauge/compare/v0.8.0...v0.8.4
[0.8.3]: https://github.com/nightgauge/nightgauge/compare/v0.8.0...v0.8.3
[0.8.2]: https://github.com/nightgauge/nightgauge/compare/v0.8.0...v0.8.2
[0.8.0]: https://github.com/nightgauge/nightgauge/compare/v0.7.2...v0.8.0
[0.7.2]: https://github.com/nightgauge/nightgauge/compare/v0.7.1...v0.7.2
[0.7.1]: https://github.com/nightgauge/nightgauge/compare/v0.7.0...v0.7.1
[0.7.0]: https://github.com/nightgauge/nightgauge/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/nightgauge/nightgauge/compare/v0.5.1...v0.6.0
[0.5.1]: https://github.com/nightgauge/nightgauge/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/nightgauge/nightgauge/compare/v0.4.8...v0.5.0
[0.4.8]: https://github.com/nightgauge/nightgauge/compare/v0.4.7...v0.4.8
[0.4.7]: https://github.com/nightgauge/nightgauge/compare/v0.4.6...v0.4.7
[0.4.6]: https://github.com/nightgauge/nightgauge/compare/v0.4.5...v0.4.6
[0.4.5]: https://github.com/nightgauge/nightgauge/compare/v0.4.4...v0.4.5
[0.4.4]: https://github.com/nightgauge/nightgauge/compare/v0.4.3...v0.4.4
[0.4.3]: https://github.com/nightgauge/nightgauge/compare/v0.4.2...v0.4.3
[0.4.2]: https://github.com/nightgauge/nightgauge/compare/v0.4.1...v0.4.2
[0.4.1]: https://github.com/nightgauge/nightgauge/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/nightgauge/nightgauge/compare/v0.3.1...v0.4.0
[0.3.1]: https://github.com/nightgauge/nightgauge/compare/v0.3.0...v0.3.1
[0.3.0]: https://github.com/nightgauge/nightgauge/compare/v0.2.3...v0.3.0
[0.2.3]: https://github.com/nightgauge/nightgauge/compare/v0.2.2...v0.2.3
[0.2.2]: https://github.com/nightgauge/nightgauge/compare/v0.2.1...v0.2.2
[0.2.1]: https://github.com/nightgauge/nightgauge/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/nightgauge/nightgauge/tree/v0.2.0
