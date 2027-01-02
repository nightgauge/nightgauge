# Changelog

All notable changes to the Nightgauge VS Code Extension will be documented in this
file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- Every request the extension sends directly to the platform now carries its
  version in `X-Nightgauge-Client-Version` and `vscode` in
  `X-Nightgauge-Client-Kind` (#4329, #4330).
- When a stored provider key's scope is set to `ask`, the Action Center shows a
  card to choose the funding source once the plan limit is reached or the key is
  spent. A run that reaches a held stage is shown as deferred, not failed
  (#4245).
- While a stored provider key keeps some repositories running through a plan
  limit, the status bar shows autonomous mode as running instead of in cooldown,
  and the start prompt names those repositories (#4387).

### Changed

- **A stage on Claude starts the repository's MCP servers and no others.** Servers in your
  own Claude Code settings, plugins and claude.ai account no longer start in a stage.
  Declare a server that a stage needs in the repository's `.mcp.json` (#4562).
- `mcp-tools: all` in a skill also covers the servers in the repository's `.mcp.json`. It
  used to cover only those in `.claude/settings.json` (#4562).
- **Knowledge search and Related Decisions leave out entries that no longer hold.** They
  no longer return entries
  whose `ng.lifecycle` is `superseded`, `invalidated` or `tombstoned`; entries that another
  entry names in `ng.supersedes`; entries that are not yet or no longer valid; and
  `restricted` entries, which include those with an unknown classification or frontmatter
  that does not parse (#4507).

### Fixed

- **A safety check that fails or times out now blocks the command.** On an overloaded
  machine the checks before a Claude stage's commands ran past their time limits, and Claude
  Code then ran the command unchecked. The checks now cost about a sixth of the CPU, and one
  that cannot finish in 60 seconds blocks the call. Needs Claude Code 2.1.295 or later
  (#4567).
- **A stage whose CLI cannot be started ends as failed, with the reason.** It used to stay
  "running" with no process and no message (#4562).
- **The deferral card names what blocks the issue.** It lists each blocking issue and, for a
  dependency read from the issue's text, the line it was read from. It used to say only that
  the issue was blocked by open dependencies, even when an unresolved finding had blocked
  the issue. That card now names the finding (#4525).
- **A resumed run no longer brings back a deleted `CHANGELOG.md`.** When one side deleted the
  file and the other edited it, the base refresh reported the conflict as resolved and
  restored the file. The run now stops with `merge_conflict` and names the side that deleted
  it (#4374).
- **Closing an epic no longer brings back a deleted `CHANGELOG.md`.** When one side deleted
  the file and the other edited it, the merge of `main` into the epic branch restored it. The
  epic now stays open with a conflict that names the file (#4527).
- **The "closed without its validation marker" card waits for the post-merge hook.** The
  Action Center shows it only after the dependent issue has been held for 25 minutes, not
  while the hook is still waiting for `main` (#4517).
- **The doctor panel shows an error a fix reported even when its check passes.** A card said
  only "Fixed" or "Still present" when the fix had partly failed, and the error appeared only
  in terminal `doctor` output. The card text now ends with that error (#4479).
- A run that stops on an open partial delivery, on an already closed issue, or on a PR
  whose checks did not finish or whose merge state stayed blocked after a fix is no
  longer recorded as a subagent crash, so it does not halt the repository or use up the
  issue's attempts (#4471).
- A run that stops because its PR is behind the base branch and could not be updated is
  no longer recorded as a subagent crash, so autonomous mode does not count it against the
  issue's attempts, and the issue waits in In review with a card (#4473).
- Setting only `NIGHTGAUGE_PR_CI_CHECK_TIMEOUT` or only `NIGHTGAUGE_PR_AUTO_FIX_CI` no
  longer makes the extension ignore `pr.auto_fix_max_attempts` from the config file
  (#4325).
- A stage whose adapter is set in `pipeline.stage_adapters` now asks for the stored
  provider key with that adapter instead of the global one, so a Claude stage in a Codex
  workspace no longer runs on an exhausted plan (#4427).
- The Action Center card that asks for a funding source now appears as soon as the plan
  limit pauses autonomous mode, also when nothing is running, and names the paused
  repositories (#4425).
- **A stopped stage's work-in-progress commit no longer includes the issue's knowledge
  files.** In a repository that tracks its knowledge base, a budget stop committed and
  pushed them before `pr-create` had scanned them for secrets. They now stay uncommitted in the
  worktree, also when a guard kills a stage (#4423).
- In a repository that tracks its knowledge base (`!/knowledge/` in
  `.nightgauge/.gitignore`), stages now read and write the knowledge base in the
  run's worktree, so it reaches the issue's pull request. It used to stay untracked
  in the main checkout (#4276).
- In such a repository, a knowledge draft written before an issue is picked up now moves
  from the main checkout into the run's worktree, so the run starts from it and it
  reaches the pull request. A copy is kept for retries (#4393).
- **The Claude usage meter no longer drops to 0% when nothing was reset.** A
  `rate_limit_event` without a percentage was stored as 0% over the known one. It now
  leaves the stored percentage alone, and rate-limit messages omit a percentage that
  the event did not carry (#4398).
- The architecture-approval check before development now reads the issue's
  `decisions.md`, which it never found before. Trade-off signals recorded there
  count, so a run that used to go on can now stop and wait for approval (#4390).
- Resuming a run whose earlier base refresh was killed partway no longer goes on
  without your uncommitted edits. The issue is parked with a message that says
  where the edits are and how to recover them (#4382).
- Resuming a run while another git process briefly holds the worktree's index
  lock no longer stops it with a merge conflict. The base refresh waits up to 10
  seconds, then is skipped with a message naming the lock file. It no longer leaves a
  merge in progress. If the lock kept uncommitted edits from being fully set aside
  or put back, or an earlier run left a merge unresolved, the issue is parked
  instead. Refreshing a branch with commits now needs git 2.38 or later, and commit
  hooks no longer run for that merge (#4345).
- A green pull request that only fell behind its base is now updated and merged
  without a model session, up to three updates per run. When the base keeps
  moving, the stage says that instead of `auto-fix-exhausted` (#4362).
- On a base with a merge queue, a green pull request that only fell behind is
  enqueued at once instead of being updated and waiting for CI again (#4366).
- A pull request that is already behind when `pr-merge` starts is no longer
  rebased onto `main` and force-pushed (#4362).
- `pr-merge` updates only the pull request it judged. It stops with
  `branch-update-failed` when the pull request is not in the run's repository, or
  when someone pushed to it after it was judged (#4367).
- After a run goes back to an earlier stage, the stages it will repeat no longer
  show as complete or running while they wait. A stage that failed still shows
  as failed (#2844).
- A stage that the extension retries after an API error no longer counts the
  retry's cost twice against a stored provider key's budget. Each attempt now
  books only its own cost (#4239).

## [0.8.14] - 2026-12-21

### Added

- Costs, efforts and skill guidance now match the models the Claude CLI runs:
  Opus 5.6, Sonnet 5.6, Haiku 5.5 and Fable 5.2. `excluded_models` also covers
  the models that replace a listed one (#4315).

### Changed

- **An aborted IPC call now stops its Go handler.** When an extension call is
  aborted, the extension sends the backend a new `ipc.cancel` request naming
  it. The backend cancels that handler's context and writes no response for it,
  so an abandoned `platform.healthCheck` stops its HTTP request instead of
  running to completion. An unknown or finished id is a no-op (#4138).
- **A timed-out IPC call now stops its Go handler too.** When an extension call
  times out, the extension sends the same `ipc.cancel`, so the backend stops the
  handler instead of running it to completion (#4167).

### Fixed

- **A merge-queue job named after a refusal token no longer changes how the
  refusal is routed.** The extension decides whether to run `pr-stage recover`
  from the refusal's text before the first quoted job or step name (#4288).

- **A resumed run no longer stops on work an earlier run left uncommitted.**
  When the branch has no commits of its own, the base refresh stashes the
  overlapping uncommitted work (find it with `git stash list`), logs the stash
  and the paths, and the run continues (#3669).
- **An OpenCode stage can authenticate with the credentials the operator's
  config references.** The extension no longer strips them before the run
  config exists; `nightgauge opencode config` decides which credentials the
  `opencode` child keeps (#3416).
- Cached reads on Claude Sonnet 5.5 are priced at the published $0.10 per MTok,
  not $0.20, so Sonnet 5.5 stage costs no longer count them twice over.
- The VS Code extension no longer sends a merge-queue removal into conflict
  recovery when only a quoted check, job or step name mentions a merge
  conflict. It now reads the refusal head, as the Go classifier does (#4296).

## [0.8.13] - 2026-12-16

### Changed

- **The extension tells "not signed in" and "could not sign in" apart from
  "offline" (#4114).** The online check reads the stored credential (the
  platform access token, else the license key): with none it reports
  "Platform: Not signed in" and sends no request, and with one the direct
  check sends it as `Authorization: Bearer`. A 401 or 403 now reads as
  "Platform: Could not sign in" instead of "Offline", so it no longer pauses
  running pipelines, and token refresh keeps running so an expired session can
  recover. A refused GitHub sign-in says "Could not sign in" instead of suggesting
  you check your connection.

- **Nightgauge: Sign In works out of the box (#4124).** The bundled binary now
  embeds Nightgauge's public GitHub OAuth client ID, so you no longer need to
  export `NIGHTGAUGE_GITHUB_CLIENT_ID` to sign in.

- **macOS banners show the Nightgauge icon (#4104).** `nightgauge-notifier.app`
  now ships `Contents/Resources/nightgauge.icns`, built from the extension icon,
  and names it in `CFBundleIconFile`, so Notification Center no longer shows a
  generic app icon. A Mac that already registered the iconless helper may keep
  the old icon until LaunchServices re-registers it.

- **macOS notifications come from Nightgauge, not Script Editor (#3249).**
  The Notification hook posted banners with `osascript`, so macOS credited
  them to Script Editor and a click opened `Untitled.scpt`. Banners now post
  through `nightgauge-notifier.app` (bundle id `com.nightgauge.notifier`), a
  Developer ID signed, notarized and stapled helper that ships in both darwin
  VSIXs, the darwin release archives and the Homebrew cask. A click opens
  nothing. The first banner asks for notification permission.

- **The dashboard stops recomputing analytics on every pipeline event (#4001).**
  Token-usage and tool-call updates reuse the per-mode cost rollup, the
  budget-vs-actual stats and the cost-cap rows until the run history or the
  config changes, so the config file is no longer re-read once per stage on
  each event. Widgets whose data is unchanged are not re-rendered.

### Fixed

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

- **The connection status catches up right after you sign in or out
  (#4131).** The recheck no longer reuses a check started with the old
  credential, so the status no longer lags until the next minute's check.

- **Dashboard cost analytics load their calculators statically (#4087).** The
  per-mode cost rollup and budget-vs-actual stats no longer use a lazy
  `require()` that came back empty under vitest.

## [0.8.12] - 2026-12-09

### Changed

- The first stage a model provider rejects for billing now pauses dispatch across the whole
  fleet, naming the provider and the issue, instead of starting and parking every other issue
  on the same account in turn. Runs already in flight finish. Resume dispatch from the Action
  Center card or with `nightgauge autonomous resume` (#3769).

### Fixed

- The dashboard loads while a pipeline run is active. Phase and slot events no longer reload
  the whole page on every event, which kept it from ever finishing loading. They update the
  page in place, the project board included, and so does the data the dashboard loads in the
  background when it opens, so opening it renders the page once. The Analytics section no
  longer shows a second Analytics header after an update, and the discovery refresh button
  works. (#3984)
- Status-change automations now dispatch when a status is set from the extension: the trigger
  calls the extension's bundled binary instead of looking for `nightgauge` on `PATH` (#3966).

## [0.8.11] - 2026-12-06

### Changed

- Pipeline stages the extension spawns for `claude` now use the keychain-stored
  Anthropic API key when your machine config scopes one to the repository. The
  key is read from a one-shot private file, then the file is deleted.
- The extension's queue now fills a freed slot after every failure it does not
  halt on (a parked or not-pipeline-actionable issue, an environmental, overload,
  network, stall or host-sleep failure, an approval pause, a phantom failure), not
  only after a partial-delivery no-op, so a queue at concurrency 1 keeps moving.
  While queued items wait on the same open blockers, the blocker poll backs off from
  30 seconds to at most 5 minutes, and returns to 30 seconds when the blocker set
  changes or a slot frees; a blocker closed meanwhile is still noticed within one
  poll at the current delay (#3518).

### Fixed

- A concurrent slot whose start failed is retried in its own repository, not
  the default one, and the worktree-failure log shows git's exit code, signal
  and last error lines (#3907).

## [0.8.10] - 2026-12-01

### Added

- The queue tree and the dashboard's Up next list now show items the scheduler
  dropped (#3291): a circle-slash icon, the drop reason in the description and
  tooltip, a dimmed card with a "Dropped" chip, and a separate dropped count in
  the Pipeline Slots header. Previously a dropped item looked pending.
- The autonomous status panel now shows whether the scheduler holds its macOS sleep assertion
  (caffeinate pid), or why not (#3156).

### Fixed

- A billing rejection from the model provider is reported as a billing failure
  with the provider's message, not as "no terminal result envelope", and the
  close-handler line no longer claims a missing envelope when one arrived
  without usage (#3761).
- Initialize Repository now records a personal-account repository as
  `owner_type: user` instead of `org`. Without a GitHub token it stops and asks
  for the owner type rather than writing a wrong one (#3757).

- A workspace throttle read that fails, for example while the platform restarts, is now retried
  with capped backoff (2 s, 5 s, 15 s, then every 60 s) instead of waiting for the next token
  refresh, so a throttle set or cleared in that window is no longer missed (#3149).
- The Action Center details view escapes the card title in its heading, and tooltip escaping
  now defeats bare-URL, `www.` and email autolinks, so a hostile issue title cannot render as
  a link or formatting (#3076).

- Grok setup in the VS Code extension now removes a `nightgauge` marketplace whose local
  directory an extension upgrade deleted, as the shell installer does, and reinstalls the
  plugin from the stable copy. A live marketplace is never removed (#3050).

### Changed

- **Concurrent-dispatch slot worktrees now install dependencies.** A slot
  worktree used to start without `node_modules`, so format, lint, tests and the
  gate failed or the agent spent turns installing. The install uses `npm ci`
  when a `package-lock.json` exists, so it never rewrites the lockfile. A failed
  install stays non-fatal, and its warning names the command to run and the
  worktree path (#3804).

### Security

- **Overlapping slot installs of one clone no longer turn the publication push
  guard off.** Each install reads the clone's `core.hooksPath`, lets husky
  rewrite it, and puts the absolute guard path back; two concurrent installs
  could interleave so the guard path was never restored. Installs of one clone
  now run one at a time; installs of different clones still overlap (#3809).

## [0.8.9] - 2026-11-29

### Fixed

- The health report's size accuracy now excludes failed runs. The extension's `outcomes.jsonl` reader dropped `terminalKind`, so every row scored as a success and failed-run partial diffs counted toward size accuracy (#3716).
- The VS Code extension now re-checks a stage's blocked verdict that names a closed issue or PR, as the Go scheduler does: it refreshes the base once and re-runs the stage when the base advanced, ends the run `merge_conflict` on a conflict, and otherwise books the verdict with a note that the re-check ran. New verb: `nightgauge pr-stage recheck-blocker` (#3618).

## [0.8.8] - 2026-11-25

### Fixed

- The VS Code extension now merges origin/<base> into a resumed worktree before any stage runs, as the Go scheduler does, so a blocker that merged since the worktree was made no longer re-blocks the run. A conflict stops the run before dispatch with a `[merge-conflict]` reason; a refresh that cannot be attempted is logged and the run continues. New verb: `nightgauge pr-stage refresh-base` (#2962).
- On a bundled build the Claude plugin gate now names the supported Claude CLI floor and the detected version when a stage stops below it, stops a `nightgauge` plugin that loaded from anywhere but the bundled directory (naming its source and path), and stops instead of warning when a stamped bundle's plugin lost `hooks/hooks.json`. Builds with no bundle still warn and continue (#2883).
- A feature-validate halt now names its terminal kind (such as `validation_failed`) on the halt card instead of `unclassified` (#2874).
- Issues dispatched together by autonomous mode no longer sit queued until a window reload: a fill pass that takes nothing while items are pending schedules one later pass (#3553).
- A resumed pipeline run now keeps its pr-merge conflict re-dispatch budget instead of starting from zero, so it stops at `max_dev_redispatch` as an uninterrupted run does. Conflicting file names in `[pre-merge-conflict]` and `[merge-conflict]` errors now show control characters as escapes (#2845).

## [0.8.7] - 2026-11-22

### Added

- A run's live activity line on the platform now names the stage's latest tool
  step alongside its phase, for example
  `implementation (8/17) running · Edit analytics.go`, so a stage that sits in
  one long phase still shows what it is doing. Only the tool name and a file
  or directory name are sent, never a command or a search pattern (#3455).
- Signing in to the platform now links the machine without a pasted key. After any sign-in (device flow or GitHub) and on session restore, when no explicit key resolves (`NIGHTGAUGE_LICENSE_KEY`, a key stored with `nightgauge auth license set`, `platform.license_key` in the machine config, or one already in SecretStorage), the extension requests a per-device key from `POST /v1/license/device-key`, stores it in SecretStorage and the shared OS-keychain entry, and the running daemon adopts it over the new `platform.reloadLicense` IPC method, logging `license=present` and attaching the Action Center bridge without a reload. An explicit key is never replaced. No-license, expired, revoked and machine-limit answers each show their own message; a key the platform later reports revoked, suspended or expired is re-requested once. A signed-in machine the daemon still cannot link gets a one-time notice with the new **Nightgauge: Link This Machine to Your Account** command. Activate License stays the fallback (#1883).
- Installing Codex or Grok skills from the VS Code extension now adopts a skill directory that has no install marker when every file in it matches the running build: the old copy moves to `<skills>.nightgauge-adopted/<UTC-stamp>/<name>` and the skill is reinstalled, and the summary reports `adopted N`. A directory with local edits is still skipped, with a warning naming it. `nightgauge doctor` (NGD112) now tells extension users to reinstall from the extension and offers `install-agent-skills.sh --adopt` only for a checkout (#2831).

### Fixed

- A partial-delivery re-run with nothing left to build is no longer treated as
  a failure. It no longer halts the queue or joins the Failed issues list, the
  freed slot is filled, and issues waiting on it start once it is closed, from
  its card's Close or by hand. Its issue comment says nothing was left to
  build, lists each open criterion with the judge's reason and names the two
  ways forward, instead of the Pipeline Failure Report. The slot card and the
  tree item show it as a no-op, the Output Window tab no longer shows an error,
  and Slack, Discord and Mattermost label it no-op (#3487).
- The Action Center describes the **close** option on a partial-delivery no-op
  card: it closes the issue as completed, comments with the criteria that were
  open and moves it to Done (#3487).
- The dashboard keeps a tab selected from the extension (demo steps, commands)
  when a refresh lands at the same moment, instead of snapping back to the
  previous tab (#3025).
- A usage-limit rejection that exits normally now shows as quota exhausted with
  its reset time, not as the `permissions.allow` trust warning (#3465).
- Stopping a run (one slot, Stop All, or a platform cancel) no longer spends one of the issue's attempts. The extension tells the Go scheduler before it kills the stage, and the cancelled slot reports `operator_stop`, so the scheduler no longer books it as a pipeline failure or charges the lifetime cap (#1848).
- After pr-create stops on a secret scan, the retry no longer opens a fallback PR around the stop, even when HEAD moved: the stop is re-judged by the deterministic runner, which keeps it while the flagged commit is in the branch history and clears it only when gitleaks and the diff scan are both clean. A stop that still holds fails pr-create with a `[pr-create-gate-stop] security_scan` error (#3419).
- A partial-delivery re-run that writes no changes closes its issue as completed when every remaining criterion is met on the earlier PR's merged diff, with the same deterministic verdict as the Go scheduler. Otherwise it waits in Backlog with the unmet list (#3423).
- The dashboard's Gemini widget shows a key saved in secret storage as configured (#3406).
- A pre-merge rebase conflict now names non-ASCII files (for example `café.txt`) by their real path instead of git's C-quoted form (#3393).

### Security

- The output window sanitizes rendered agent Markdown and escapes the issue title, so output can only show as text and formatting (#3401).
- Every webview panel, including Notifier and Telemetry settings, now carries the same strict Content-Security-Policy (#3405).
- Dashboard and Settings webview actions are limited to what each panel shows: an exact command list, a confirmation before merging a Dependabot PR, settings paths from the schema, and doc links inside `docs/` (#3403).
- The Configure Forge Instance wizard saves the forge's URL and CA bundle to your machine config (`~/.nightgauge/config.yaml`) instead of the repository's `.nightgauge/config.yaml`, accepts only `https://` URLs, and tests the connection without writing anything first. A forge URL or token variable in a repository's config is now ignored (#3404).
- The Gemini API key from SecretStorage is no longer copied into the extension's environment, where every process it started inherited it; only Gemini stages receive it (#3406).
- Pipeline stages the extension starts itself receive only the credentials their adapter uses, the same allowlist the daemon applies. Toolchain, proxy and TLS settings still pass; add a name to `NIGHTGAUGE_STAGE_ENV_ALLOW` to pass another (#3406).

## [0.8.6] - 2026-11-17

### Fixed

- The extension bundles the whole OpenCode plugin tree and the git pre-push hook beside its `nightgauge` binary, which now reads them from there instead of carrying them inside it (#3383).

### Security

- Tree-view hover tooltips no longer trust Markdown built from issue titles, branches, blocker titles or error text (#3369). Seven items set `isTrusted = true` and inserted those values raw, so anyone who could open an issue on a watched repository could plant a live `command:` link in a tooltip. Trust is removed, and every forge- or agent-derived value a views tooltip shows is escaped (or shown as a code span) through a new `markdownEscape` helper that mirrors the Go `attention.EscapeMarkdown`/`CodeSpan`. Action Center tooltips link a card URL only when it is `https:`. A guard test fails if any file under `src/views/` marks a tooltip trusted.

### Fixed

- The pre-flight cost estimate is now the p75 of the 30 most recent completed whole runs of the same size, narrowed to the same model routing once 5 such runs exist, instead of a sum of per-stage p75s that came out about 4x the actual cost and the same for S and M issues (#3364). The estimate is published whether it is above or below the static figure. The per-stage sum is used only when fewer than 3 same-size runs have completed. Replayed against 229 completed runs since 2026-11-01, 87% of estimates land within 2x of the actual, with a median estimate/actual of 1.18. `scripts/backtest-cost-estimate.ts` reproduces those numbers.
- Backtracks taken by the extension's orchestrator are now kept in the run record, and the health plan-fidelity metric reads the planned files from the run record once `planning-<N>.json` has been pruned (#3081).
- A merge-group code failure now sends the run back to feature-dev with the failed job's log excerpt, once per failing check, instead of failing the run (#3339).
- OpenCode setup now installs the plugin's `index.js` entry, which OpenCode 2.x loads, so the extension-installed plugin gates OpenCode 2.x runs (#3302).
- Runs uploaded from the extension now send an OpenCode stage's provider and endpoint, and upload an unpriced stage or run cost as unknown instead of $0, matching runs uploaded by the scheduler (#1750).
- A partial-delivery re-run started from the extension now records its remaining criteria in the planning context as `partial_delivery`, as the Go scheduler does. An Action Center steer is spliced as `operator_steer` and reaches feature-dev's prompt. A feature-dev that writes nothing on such a re-run is booked as a no-op instead of a failure that counted toward the lifetime cap and the cascade breaker; when it ignored an operator-revised plan it is first re-dispatched once with the rule restated, and a named plan dispute ends the run as that dispute. A remainder left by an earlier run is cleared before planning even when the binary or repository cannot be resolved (#3163).
- The autonomous queue no longer halts, or books a crash, when a run is refused because its issue is already closed. A run whose branch is level with its base after feature-validate now ends as a no-op before pr-create instead of failing there (#3269).
- A failed VS Code host smoke window can now be diagnosed from the gate's own output. The load average is printed before each window launch. A failed window's VS Code logs are copied to `.ci-local-logs/<step>.vscode-logs/`. A launch that never reaches the test module is retried once, with the retry printed, and a failed test is never retried. The demo tab-step wait now fails on a silent webview instead of a fixed timer, and its per-step report is no longer cut off by the harness's 30 s case timeout. A passing run now removes its `nightgauge-host-*` scratch directory, and a failing run keeps it (#2747).
- The queue no longer skips its halt, or shows a host-sleep warning, when a failure only echoes `[host-slept]` text. Only the scheduler's structured host-sleep verdict now counts as a host sleep, as in the Go layer (#3273).
- After pr-merge, the extension moves an open issue back to Ready only when the merge is confirmed and the post-merge hook answered without withholding Ready. A merge counts as confirmed only when the merge check ran and passed, not when it was skipped. When the hook withholds Ready or gives no answer, the issue goes to Backlog instead of back into the queue. A missing hook answer also raises a board-status alert, and an unconfirmed merge raises a board-status alert instead of leaving the issue in In review silently. (#2745)
- A partial-delivery re-run started from the extension is now scoped to the
  remainder reconciled against the current issue body, like a Go-started run
  (#3242).

- A stage that loses the network mid-run no longer halts the queue: the CLI's
  final `API Error:` line (or a run of `api_retry` events with no HTTP status)
  now classifies as a lost connection and is retried after a short backoff
  (#3238).
- A pipeline run rebuilds the acceptance-criteria report from the issue's current body before planning, so criteria added since an earlier run are judged; if the rebuild fails, planning fails instead of reusing the old report (#3228).
- Re-running an issue from the "not closed: PR left criteria unmet" card now
  plans and implements only the criteria that PR left unmet, instead of
  starting a full run (#3095).
- Post-merge verification no longer retries pr-merge when the stage recorded
  a non-retryable blocker; the run ends blocked with that record's
  classification and remediation (#3179).
- The macOS extensions now bundle one universal (Intel + Apple silicon)
  `nightgauge` binary. Microsoft's scanner flagged the Intel-only one
  (#3161). The macOS VSIX is about twice its former size.
- A run stopped because the host went to sleep no longer halts its repository.
  It shows a warning that it will retry, and its issue comment says how long the
  host slept and how to keep it awake (`sudo pmset -c sleep 0`) instead of
  reporting a validation failure (#3136).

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
  `Microsoft_Excel_Hidden_Macrosheet` matches, which held 0.8.4. The stall
  indicator behaves as before (#3102).
- A run no longer closes an issue as already resolved while a merged partial
  delivery still lists unmet acceptance criteria. The run ends blocked, and an
  Action Center card offers to close the issue, re-plan it, or leave it open (#3089).
- When a stage is stopped for exceeding its runtime cap, the warning now says
  the issue hit its runtime cap at that stage instead of saying it stalled.
  The retry is unchanged: it still runs automatically after 30 minutes (#2886).
- **The bundled `nightgauge` binary no longer trips Microsoft Defender's
  machine-learning model.** The cause was the newer `modernc.org/sqlite` and
  `libc` releases, so they are pinned to the versions that scan clean (#3104).
  The binary also ships unstripped, with its DWARF debug information, and each
  VSIX is larger as a result (#3091).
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
- A Grok plugin installed from a version-keyed extension directory is now
  re-pointed to the stable marketplace copy on setup and after an extension
  upgrade, and re-running setup no longer warns that the marketplace source is
  already configured (#2802).
- A Claude stage the extension starts can read the rewritten skill include
  copies its prompt points at: the skills-tree flags now also grant the
  include cache directory `skill roots` reports, with edits to it denied
  (#2789).
- A feature-validate artifact that records its acceptance-criteria verdicts
  under `acceptance_criteria[].verdict` now fails the extension's deliverable
  policy, as it already did in Go (#3013). The stage is re-asked to move them
  under `acceptance_criteria_verdicts`; if it does not, the stage fails instead
  of having a synthetic artifact written over it, so a fully verified change no
  longer opens a PR that says `Refs` instead of `Closes`.
- When an issue re-runs with nothing left to build, the extension no longer
  opens and merges an empty pull request. The fallback checks that the branch's
  tree differs from its base, not just that it has commits ahead. A
  `no-diff-against-base` result from the deterministic pr-create now ends the
  run (issue closed, or parked in Backlog) instead of running the LLM
  pr-create skill (#3012).
- Claude stages launched from the VS Code extension can now write to the main
  checkout's knowledge base from a worktree without a user-level permission rule:
  they get `--add-dir <main checkout>/.nightgauge/knowledge` and
  `NIGHTGAUGE_KNOWLEDGE_DIR`, as Go-launched stages already did (#2798).

- `nightgauge autonomous status` no longer reads "Running" while a repository
  halt stops dispatch: the headline counts halted repositories and lists each
  one, plus issues awaiting architecture approval, live and from the state
  file; `--json` adds `haltedRepos` and `architectureApprovalParked` (#2748).

### Fixed

- An integer `pipeline.stall_idle_ms` no longer makes the `nightgauge` binary
  fail to load the config; both readers now accept the same integer
  milliseconds (#2714).
- On a release candidate or release, the staleness status item shows the
  installed version and the workspace's distance from it, and no longer offers
  "Refresh extension", which would have replaced the CI build with a local one
  (#2721).
- The duplicate-dispatch test no longer spawns `gh` or `git`, so it passes
  offline (#2693).
- Installed Codex, Grok and OpenCode skills no longer carry skill test files (`__tests__/`,
  `*.test.ts`, `*.test.js` and nested `tests/`), matching the skills the extension
  packages (#2948).
- Stages the extension runs, and the daemon it starts, no longer inherit `CLAUDECODE` and
  `CLAUDE_*` variables from the Claude Code session that launched the editor. Auth, the plugin
  root, the thinking escape hatch and the account home still arrive (#2848).
- A pr-merge stage the extension runs no longer has its merge-queue wait counted against its
  wall-clock budget (#2770).
- A runaway-progress kill shows a warning and retries instead of halting the repository queue. The
  third consecutive runaway kill of the same issue still halts it (#2770).
- Churn kills are recorded as `progress-churn-tools` in the stage-exit record, whatever deferral
  expired behind them (#2770).

- On activation the extension links `~/.nightgauge/bin/nightgauge` to its bundled binary, so
  the Claude plugin's hooks and terminals find the binary from VS Code, Insiders, VSCodium,
  Cursor or Windsurf (#2765).

- Codex, Grok and OpenCode skills the extension installs now match the ones
  `scripts/install-agent-skills.sh` installs, and an extension upgrade re-syncs them on
  activation, whatever `nightgauge.plugins.autoPrompt` says (#2762).

- `Nightgauge: Setup Codex Commands` is now `Nightgauge: Setup Codex Skills`. It installs
  `~/.codex/skills/` only; the old command files called a script the extension does not ship,
  and Codex does not read `~/.codex/commands/`. Invoke stages as `$nightgauge-issue-pickup`
  (#2762).

- The Codex, Grok and Claude Code setup commands now always offer to install or update,
  even with `nightgauge.plugins.autoPrompt` off (#2762).

- The Claude Code plugin is updated again on activation after an extension upgrade or an
  earlier failed update, until the update succeeds (#2762).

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

- Discord, Slack and Mattermost no longer post a message for a run that defers at
  issue-pickup. The message is posted once the run reaches a later stage; a pickup
  failure still notifies (#2914).
- "Approve & re-queue" on an architecture-approval card now moves the issue to Ready, so it
  dispatches. Queue items the daemon adds now start without waiting for another event (#2717).

- A stage stopped by its runtime cap is now reported as that, naming the cap, its value and the
  elapsed time, instead of as a stall (#2812).

- A build with no bundled plugin now warns when work arrives before `system/init`, and
  prints that warning once, not again on each subagent start. The minimum Claude CLI
  stays 2.1.223 (#2807).

- An issue left open by a `Refs` merge now re-plans its remaining criteria instead of looping on
  `pr-merge`: a resume needs a PR the forge reads as OPEN, and a resumed run that merges nothing
  parks the issue (#2878).
- A review that reaches its round cap now parks that issue instead of halting the repository
  (#2865), and an Action Center card lists the standing findings and the worktree.
- Pipeline PR titles from the extension's fallback path now state the change, stay within 72
  characters and carry the `(#N)` scope (#2846).
- A merge-queue conflict now goes through conflict recovery instead of halting
  the repository, and the halt card names the files when recovery cannot
  resolve it.
- A long merge-queue wait no longer ends in a paid LLM merge stage: the extension
  takes its pr-merge timeout from the binary instead of a fixed 20 minutes. The
  stage logs the `pr-stage` pid at spawn and names any signal that kills it.
- The orphan reaper checks a process's start time before it kills, so it cannot
  kill an unrelated process that reused a tracked pid.
- Installing Codex or Grok skills warns when any were skipped, with the count
  (`installed N of M, skipped K`), instead of reporting success. The skipped
  directories keep their old skills, and the output channel names them.
- Installing Codex or Grok skills removes Nightgauge skills that no longer ship.
- A re-dispatched issue resumes at feature-validate from preserved work instead of
  repeating planning and dev, when its acceptance criteria are unchanged (#2730).
- Stages find their skills through `nightgauge skill roots`, so the extension and
  the binary can no longer disagree on which skills run. If that call fails, the
  stage fails with the reason. The write protection on a stage's skills tree now
  also covers the `/tmp` form of a path (#2718).
- The Output window's Overview card shows the right time for a running issue. A run
  taking over a reused slot starts from a clean record, a stage boundary no longer
  marks a live run finished, and the card's timer follows the new run.
- Retry on a halted repository's Action Center card now resumes the repository
  and closes the card. It used to freeze the scheduler until the daemon
  restarted, while the status still read running (#2750).
- The Claude plugin keeps working after an extension upgrade. Its marketplace now
  lives in global storage, and an existing install moves there with its plugin data
  intact. A plugin that failed to load is repaired on activation, or Claude Code's
  error is shown, even if you dismissed the install prompt. If the plugin's status
  cannot be read, a warning says why. The extension no longer
  tries to install `smart-setup` and `docs`, which are skills inside the plugin
  (#2719).
- Pipeline stages now load the safety gates the extension ships, whatever the
  state of your user-level Claude plugin. A packaged extension uses its bundled
  plugin ahead of a workspace copy, and stops a stage before any work with an
  Action Center card if the plugin did not load. Extension Development Hosts keep
  the workspace first and warn instead (#2723).
- A packaged extension now runs its own bundled skills, even in a workspace that
  holds a `skills/` tree. `NIGHTGAUGE_SKILLS_ROOT` overrides the bundle, a skill
  the bundle lacks still resolves from the workspace, and the Extension
  Development Host keeps the workspace first. Claude stages can read the bundle
  under default permissions and cannot edit it with file tools (#2718).
- Initialize Repository works on a fresh install: it writes
  `.nightgauge/config.yaml` with the bundled binary, so it needs neither the
  Claude plugin nor `nightgauge` on `PATH`. Link a GitHub Project afterwards;
  a repository with no board no longer shows the `project config incomplete`
  warning.
- Make Repo AI-Ready runs `/nightgauge:smart-setup`, and offers plugin setup
  when the plugin is not enabled.
- Terminals the extension opens for a skill or for `nightgauge pr merge` can run
  `nightgauge`, because its directory is on `PATH`.
- Hints that name a `/nightgauge:*` command appear only when the Claude plugin
  is enabled.
- The extension now ships every file a pipeline stage needs, including per-skill
  model overlays and the `pattern-mining` and `verify-ui` skills. A stage whose
  bundled skill is missing an include now fails and names the file, instead of
  running on a partial prompt (#2761).
- A validation retry in a reused worktree can now pass: the latest verdict per
  gate decides, so an earlier `catch` no longer fails every later attempt, and
  gate telemetry still shows every row. One judge's pass cannot erase another
  judge's fail: any failing judge in the latest attempt fails validation (#2746).
- Security: hooks no longer run a `bin/nightgauge` from the open repository,
  so they use the bundled binary unless `NIGHTGAUGE_DEV_REPO_BIN=1` is set in a
  verified Nightgauge core checkout.
- Remote Claude plugin installs now follow the `stable` release branch, so
  `claude plugin update` delivers releases. The new default for
  `nightgauge.plugins.marketplaceUrl` ends in `#stable` (#2724).
- A stage waiting on its own gate is no longer killed by the runaway monitor while the gate
  still runs (#2694). `pipeline.progress_runaway.background_task_ceiling_ms` rises from 45 to 90
  minutes, because a loaded `ci-local.sh` takes 50 and any live task now counts, declared or not.
  A task whose declared log keeps growing can run to `background_task_hard_ceiling_ms` (120
  minutes). A connectivity restore takes the outage off the monitor's clocks, a kill names the
  expired ceiling and the task's age, and the failure report says the runaway monitor stopped the
  stage instead of blaming the implementation.

- **A long gate wait after a quota warning is no longer killed (#2711).** Time on a live
  background task or foreground tool call no longer counts toward the idle budgets, and a kill
  that followed only an `allowed_warning` is booked as a stall, with no global cooldown.
- **A `Refs #N` merge no longer leaves the issue open but Done (#2706).** The pr-merge status
  sync writes Done only for a closed issue and Ready for an open one, and an unreadable issue
  state raises the board-status card. A failed run's In review park no longer overwrites the
  scheduler's Ready.
- **Post-pipeline verification no longer closes an issue for another repository's closer
  (#2687).** A merged PR body or main commit saying `Fixes other/repo#N`, or that issue's URL,
  no longer closes this repository's #N, and an issue URL counts only on github.com, as on
  GitHub. A closer needs no space after the keyword (`Fixes:#N`), as on the Go side.

- **A `Refs #N` merge no longer closes the issue after the pipeline (#2689).** Post-pipeline
  verification now closes an open issue only when a merged PR body or a commit on main carries a
  closing keyword (`Closes #N`, `owner/repo#N`, or the issue URL). A merge that only references
  the issue leaves it open by design and no longer marks the run as a failed pr-merge.

- **A blocked pr-create no longer gets a safety-net PR (#2677).** When the
  secret scan or strict scope drift stopped pr-create, the fallback opened the
  PR anyway. The stage now fails with that gate's reason. The safety-net PR
  says `Closes #N` when every acceptance criterion was validated met.

### Changed

- **The safety-net PR no longer closes its issue (#2655).** When pr-create
  exits without a PR, the fallback PR now says `Refs #N`, so merging it leaves
  the issue open: it carries no verified acceptance criteria.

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

- **Pin or cap one issue's model with a label.** `model:pin-<band>` runs the
  pipeline-chosen stages on that band; `model:max-<band>` keeps every routed
  stage, retries included, at or below it. Explicit per-stage config, the
  `minimum_model` floor and the performance-mode ceiling still win. Conflicting
  or malformed labels warn and are ignored. Labelled runs are recorded as
  forced and left out of model-routing accuracy. See
  [CONFIGURATION.md § Issue-label model overrides](../../docs/CONFIGURATION.md#issue-label-model-overrides).
- The output channel now shows an advisory `[forensic-capture-gap]` line when a
  stage kept a full window of tool calls and none of their results joined (#457).

### Fixed

- Follow-up work a run discovers is now filed as issues after the PR merges,
  instead of being left in the run's capture file (#2638).

- **Reading a sibling repo no longer pins a concurrent edit on the stage
  (#2659).** Worktree containment now counts only write evidence. A read-only
  shell command such as `cat` or `git diff` on a sibling file, a non-write tool
  that carries a path, or a command whose first word happens to equal a sibling
  repo's name no longer marks that file as the stage's write. A concurrent edit
  to it is reported as a warning. Writes through Write/Edit, redirects, `tee`,
  `sed -i`, heredocs and `apply_patch` still fail the stage.

- **A concurrent edit to a clean file in a sibling repo no longer fails the
  running stage (#2656).** Worktree containment used to attribute every sibling
  path that went clean → dirty during a stage to that stage, so an operator or
  supervising session editing a sibling file failed the run and halted the
  repository's dispatch. A clean → dirty path is now the stage's only when its
  own tool calls name it — a write tool's file path, or a shell or patch command
  naming the path. Every other such path is a `[containment-ambiguous]`
  warning. When the adapter supplies no tool calls, the stage still fails, and
  the message says the attribution was by filesystem diff only.

### Added

- **Agentic stages report their phases from evidence, not narration (#1887).**
  After `feature-planning`, `feature-dev` or `feature-validate` exits 0 and
  passes its gate, the scheduler maps each registry phase to the artifact that
  proves it (the handoff file, the plan, the pushed commit, and so on). A phase
  with that proof is recorded `complete`. A phase with no proof stays
  `unreported` and is never counted as observed. Markers and inference keep
  their outcomes. Pipelines the extension runs itself, outside the scheduler,
  now get the same evidence-based phases: after each agentic stage's gate, the
  extension runs `nightgauge phase reconcile` and records its verdicts.

- **`model_routing.excluded_models` and `excluded_efforts` keep automatic
  routing off specific models and effort levels (#2063).** Every automatic
  path (stage defaults, eval advice, escalation, the `minimum_model` floor, a
  forced retry tier) lands on the strongest remaining model and effort; for
  example `excluded_models: [claude-fable-5-1]` runs `frontier`'s L/XL
  reasoning stages on Opus 5.5. Unknown values, and explicit pins naming an
  excluded value, are config errors.

- **Each run's health record also logs cost control-band excursions
  (#1286).** Excursions are appended to `health/control-bands.jsonl` beside the
  health series. The band ships disabled until its baseline is proven stable.
- **CLI-started runs show phase progress and their output (#586).** A run
  started with `nightgauge run` in a terminal now shows live phase progress on
  its tree node. The node's tooltip names the run's session log, and the new
  `Nightgauge: Open Run Output` context-menu command opens it.

### Removed

- **Batch-detection phases (#366).** Stage phase lists no longer show the
  never-reachable `batch-detection` / `batch-plan-detection` phase.

### Fixed

- **Action Center cards are aged from when the condition began (#1582).** A
  `main` red for ten hours, or a PR waiting a day for review, no longer reads
  "just now" because a sweep only just stored it. Decision requests carry an
  optional `onset_at`, which the human-gate and default-branch-health producers
  fill from forge data. The row's age and the order within a severity band
  both use it. Where onset is unknown, the row reads "observed …".

- **Action Center bands now rank the way they read (#1583).** The tree shows
  one band per severity, most urgent first: "Blocking the fleet", "Blocking a
  run", "FYI". The lowest band no longer reads "Needs a human", and a red
  default branch sits above green dependency-update PRs.

- **An interactive Codex stage stays alive while you work in its terminal
  (#431).** The TUI launch, each message relayed from the Output panel, and
  shell-execution events for the Codex terminal (on VS Code builds that report
  them) now tell the backend the stage is alive. A backend restart after 30
  minutes no longer closes the run as an orphan.

- **`knowledge stamp --stage` works in stages the VS Code extension runs
  (#2576).** Extension-spawned stages now receive `NIGHTGAUGE_DISPATCH_MODEL`
  (the model the stage launched with, for every adapter) and
  `NIGHTGAUGE_STAGE`, as Go-dispatched stages already did. Before, recording
  provenance on a planning decision failed in every extension-run stage.

- **An approved architecture decision resumes at feature-dev (#2577).** When a
  run halted at the architecture-approval gate and a human then approved it,
  the next run reuses the plan the human approved and skips feature-planning.
  The gate still runs before feature-dev, so an unapproved issue halts again
  without a second planning pass.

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
- The README now tells you to run **Nightgauge: Run Doctor** to check your
  prerequisites; it named the removed **Nightgauge: Adapter Doctor** command
  (#2099).

- **A re-dispatched issue with an open PR resumes at pr-merge even after its
  worktree is gone (#2541).** The autonomous scan already lists each repo's
  open PRs; it now carries a dispatchable issue's open, unblocked PR number
  (conflicting PRs included) with the dispatch. When `pr-{N}.json` was swept
  with the worktree, the run restores it from that PR, confirms it is still
  open, and skips pickup through validate instead of re-running them on
  shipped work. Dispatches without an open PR are unchanged.

- A pipeline run no longer fails at pr-merge with a "repository configuration"
  error when the PR is CLEAN and the only reported blocker is a Copilot review
  rule; the run retries the merge instead (#2539).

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

- **Extension-driven runs use the new built-in stage defaults (#2512).**
  Planning, development, validation and pr-merge start on Opus 5.5 with an
  explicit effort; issue pickup and PR creation start on Haiku 5.5. This holds
  in every routing mode. Your `pipeline.stage_models`,
  `model_routing.stage_efforts` and performance mode still take precedence.

### Fixed

- A stale `.branch-context` in the plans directory no longer gives an issue an
  unrelated parent and epic base; the parent comes from the issue's native
  GitHub parent. The pr-create safety-net fallback opens its PR through the
  `nightgauge` binary, so it is authored by the configured identity and
  carries the pipeline marker (#2506).
- **Board status writes no longer need `project.fields` in config (#1501).**
  The extension resolves the board and its Status options from the repository's
  project, so status sync works on every repository the scheduler can write. A
  write that fails now raises an Action Center card instead of only a warning
  in the session log.

- **A failed run is moved to In review only when an open PR backs it
  (#1496).** The failure safety nets and the pr-create stage exit now write
  In review through `nightgauge project sync-status`, which refuses without an
  open PR. A failed run with no PR is left to the scheduler, which returns it to
  Ready, instead of being stranded in In review.

### Added

- **The Recovery Dialog can resume, restart or discard a run when the engine
  supports it.** The three actions appear only when the engine advertises
  recovery transactions and the run's identity is readable; otherwise the
  dialog stays observational as before. Each action asks for confirmation in a
  modal, claims the run, then executes, and releases the claim if it fails.

### Changed

- **The Pipeline Health headline is the engine's 8-dimension score, and N/A when
  there is no data.** The widget no longer computes its own 4-component score.
  It shows the latest entry of the health series, which each completed run
  appends, lists all eight dimensions with the reason for any that had no data,
  and shows how many dimensions contributed. "Nightgauge: Recalibrate Health
  Score Baseline" is removed (#1898, #1900).
- **Partly observed stages read as coverage**:
  `14 phases · 4 observed, 10 unobserved` replaces `4/14 phases · 10 unreported`
  (#1887).

### Fixed

- A run whose issue context cannot be found now says so at `info`, naming the issue
  and the path it looked in, because that miss silently disables every routed
  `skip_stages` entry. Regression tests pin that a linked worktree and its main
  checkout resolve the same `issue-N.json`. Each stage's state also records
  `auto_retry_reasons` (`rate_limit`, `api_error_<status>`), so a stage that ran
  twice shows why (#1489).

- **Issue analysis no longer classifies an issue as a configuration change
  from its title.** A title mentioning config, settings or a `.json` file
  made the change type `config`, which skips validation. Only a config label
  counts now (#1892).

## [0.7.2] - 2026-10-23

### Changed

- **The extension is listed as "Nightgauge for VS Code".** The VS Code
  Marketplace no longer accepts the display name "Nightgauge", so the listing
  on both the Marketplace and Open VSX now uses "Nightgauge for VS Code". The
  extension ID stays `nightgauge.nightgauge`.

## [0.7.1] - 2026-10-23

### Changed

- **The VS Code extension is now `nightgauge.nightgauge`.** The Marketplace
  name `nightgauge-vscode` is unavailable, so the extension is published as
  `nightgauge.nightgauge` on both the VS Code Marketplace and Open VSX, and its
  release files are named `nightgauge-<target>-<version>.vsix`. Install the
  new ID; a leftover `nightgauge.nightgauge-vscode-*` directory is ignored by
  binary resolution, `nightgauge doctor` and the hooks.

### Added

- **Runs started from a conversation** (#1894). The extension tells its
  daemon that it runs the pipelines the daemon relays, so a conversation turn
  can dispatch a run to this machine. It refuses such a run unless the turn
  was posted by you, this machine's operator, so a teammate's request never
  runs on your credentials.

- **A chat panel** (#1571). **Nightgauge: Open Conversation** lists your
  team's conversations and opens one to read and post, with replies streamed
  as they are written, a cancel, the profile of the machine that would answer
  you, a distinct state for each failure, actionable Needs Attention cards for
  developers and above, and a private choice, off by default, when you create
  a conversation.

### Fixed

- **Webview nonces are cryptographically random.** Every panel's
  Content-Security-Policy nonce now comes from one `crypto.randomBytes`
  helper instead of `Math.random`.

## [0.7.0] - 2026-10-12

### Added

- **Start a run private** (#2400). When the window is signed in, every
  command that starts a run asks _Team_ (selected) or _Private_. A private run
  is readable on the hosted service by you alone; owners and admins still see
  that it exists and what it cost, and work on GitHub follows the repository's
  permissions. The choice is never remembered. The run's slot shows a
  _Private_ badge once the service confirms it; when it does not, the
  extension says so and shows no badge.

### Changed

- **A queue item added from the app reaches the daemon** (#2440). The hosted
  service may place an issue added to the queue from the app or the dashboard
  on the window's agent; the window hands it to its Nightgauge daemon, which
  queues it and answers it, instead of refusing it as an unsupported command.

- **The window no longer advertises the `conversation` capability** (#1569).
  The Nightgauge daemon hosts conversation turns and advertises the
  capability on its own agent; the window's agent never claims or refuses a
  turn.

### Fixed

- **Issue pickup no longer proceeds on a failed dependency check** (#1700).
  When `nightgauge hook check-deps` fails, the deterministic pickup writes no
  context and falls through to the issue-pickup skill, whose dependency gate
  checks again, instead of treating the issue as unblocked.

- **Every closed sub-issue moves to Done when an issue completes**, not only
  the first 50, and a sub-issue in another repository is updated there rather
  than the issue with the same number in this one (#1701). A sub-issue list
  that cannot be read is logged as a warning instead of being skipped
  silently.
- **The Epic Dashboard's per-repository progress is no longer emptied** when
  one sub-issue has a relationship list GitHub cannot return in full (#1707).

## [0.6.0] - 2026-10-04

### Added

- **"Cloud features (optional)" in this README** says what the two cloud
  switches do: `"nightgauge.cloud.enabled": true` shows sign-in and the account
  and team commands, and `platform.enabled` in `.nightgauge/config.yaml`
  decides whether the extension talks to the hosted service. Both are off by
  default, and the local pipeline needs neither.
- **Each window sends the platform a random instance id** with its
  registration, every heartbeat and its deregistration, so the hosted service
  can keep each window's execution profile apart. It is made when the window
  activates, held in memory only, and never derived from your machine, user
  or workspace (#2395).
- **A concurrency cap set on the workspace from the dashboard applies to this
  window.** While you are signed in, the window applies the cap of the
  workspace its `.vscode/nightgauge-workspace.yaml` names: no new pipeline
  starts above it, running ones are never stopped, and queued issues start as
  soon as the cap is raised, cleared or ends. A cap on another workspace
  never applies here. The Queued Issues header shows the cap, Resume Queue
  says when it holds every slot, it survives a window reload, and signing out
  drops it (#2337).

### Fixed

- **A paused platform run of any open repository survives a window reload**
  (#2339). The platform's verbs for it are answered, and its Resume prompt
  queues the run for its own repository; before, only the primary
  repository's paused runs were found.
- **A window no longer reads as two disagreeing agents after an execution
  profile switch** (#2418): the daemon it starts reports the window's own
  instance id.

- **Two repositories' issues with the same number keep their own Output
  window tab and dashboard card** (#2411, #2412). Before, one run's stages,
  tokens and cost could show on the other's tab or card, View Context could
  open the other run's worktree, and an archived tab could be skipped while a
  same-numbered issue from another repository ran.
- **Slack, Discord and Mattermost post one card per run** when two
  repositories' issues with the same number run at once (#2408). Before, the
  second run took over the first's card and the first stopped updating.
- **Two repositories' issues with the same number can run at once** (#2403).
  While one ran, the other was dropped from the queue as if it were a second
  copy of the first. Each now gets its own slot, its own row in the pipeline
  view and its own output channel, and Stop Slot stops only the one you
  picked, named `owner/repo#N`.
- **A stage on Codex, OpenCode, Grok, Gemini or Copilot runs the skill composed
  for it.** It used to be prompted with the base skill, so the adaptations for
  its host and model, and a skill the platform resolved, never reached it, and
  it was granted the base skill's tools. It now gets the same render a Claude
  stage gets, or the platform's skill, and that skill's tools (#2381).
- **A stage whose skill only asks questions is refused with a message naming
  the skill**, instead of running with no tool restriction under Codex (#2390).

- **Stop Epic stops only the epic you picked** (#2382). In a workspace with
  several repositories, two epics can share a number; stopping one stopped
  the other's running issues and removed its queued ones too. Stop Epic, its
  quick pick and the running slot now name the epic as `owner/repo#N`.
  Removing or draining a queued issue no longer takes another repository's
  issue with the same number, and dragging an epic onto the queue checks and
  queues each sub-issue in its own repository.
- **An issue the queue started on its own can be queued again after its run.**
  It stayed marked as processing until the window reloaded, so adding it again,
  **Remove from Queue** and a remote trigger for it were all refused. Stopping
  the pipeline during the few seconds before a queued issue starts now also
  keeps it from starting, and leaves it in the queue; so does a start that
  fails before the run begins (#2397).
- **Nothing about your runs is sent unless cloud features are on.** Signing in
  was enough for the Nightgauge binary and this extension to upload your runs.
  Now they upload only with `platform.enabled: true` in your machine-tier
  config, and the binary follows your VS Code telemetry settings, including a
  change, at once: turning the `pipeline-run` stream off now stops the run
  records the binary sends, too. `platform.telemetry.enabled: false` in that
  config stops this extension's uploads as well as the binary's, and the
  telemetry settings can be set in your user settings only, so a repository
  cannot turn them back on (#1796).
- **With cloud features off, nothing reaches the hosted service in the
  background.** After you signed in, the Nightgauge binary checked the
  service's health every minute under your session, cloud features or not.
  Now only your own actions reach it: signing in or out, activating a license,
  starting a trial, managing your subscription, or opening a dashboard tab with
  your cloud data.
- **A repository cannot set any `platform` setting.** A committed
  `.nightgauge/config.yaml` could point this extension, and your license key or
  session with it, at another host, or override your telemetry switches. The
  extension now ignores the `platform` block in a repository's config, as the
  binary already did. Saving the Project or Local tab of the settings panel
  moves a `platform` setting you changed there to your machine-tier config and
  never copies one the file already held, and **Switch Platform Environment**
  writes your machine-tier config.
- **The privacy notice, the telemetry setting and the Telemetry Settings panel
  say what a run sends:** its repository and issue number, the issue title,
  labels and the first 8,192 characters of its body, the branch, timings,
  tokens, cost and outcome, and a failed stage's error message. They used to
  call it anonymous usage data that never included branch names, so the notice
  is shown once more, to everyone who has not turned telemetry off.
- **A stored license key waits for `platform.enabled`.** Activating a license
  or starting a trial stores the key in VS Code and the OS keychain, and the
  extension used to hand it to the Nightgauge binary as an explicit opt-in, so
  the binary registered this machine and sent heartbeats with
  `platform.enabled: false`. The binary now treats it as a stored key and
  uses it only when `platform.enabled` is true. Signing in, activating a
  license and starting a trial still work with the switch off (#2398).
- **Reloading the window while a pipeline runs keeps your queue.** The reload
  ended the running pipelines and also cleared every queued issue, including
  runs triggered from the dashboard. Now only the running pipelines end, and
  the queued issues, those about to start included, are still there when the
  window comes back. Stop All still clears the queue (#2396).
- **A pipeline worktree's `npm install` no longer replaces a hook directory
  set for the whole clone.** A checkout whose `prepare` script runs husky set
  husky's per-worktree hooks path for every worktree of the clone, so resuming
  an issue whose branch predates Nightgauge's publication hook turned that
  hook off. An absolute `core.hooksPath` is now put back after the install,
  with a warning in the log (#2389).
- **The epic base-branch check after issue pickup no longer assumes the
  `nightgauge/nightgauge` repository** when it cannot identify the window's
  repository. It used to look up that repository's issue for a parent epic;
  it now skips the lookup, and an epic branch it has to create is created for
  the checkout's own repository (#2388).
- **Model escalation stays inside the performance mode's ceiling.** Under
  `efficiency`, a stage that asked for a stronger model, a proactive
  escalation and the health-gated escalate-all policy could each move a Sonnet
  stage to Opus, and `model_routing.max_model` did not cap them (#2386).
- **Runs the extension orchestrates consult eval routing advice unless
  `model_routing.use_eval_recommendations` is `false`,** as autonomous runs
  already did. The extension treated an unset key as `false`, although the
  shipped default is `true` (#2387).
- **Codex and OpenCode stages get the tools their skill grants.** They ran
  with no tool list, so a skill that grants only read tools still ran Codex
  with full access, and OpenCode reported a refusal of a granted tool as one
  the stage was never granted. A `Tool(pattern)` entry such as `Bash(gh *)` is
  now read whole, and a comma-separated `allowed-tools` list reads as a
  space-separated one (#2358).
- **A skill's `allowed-tools` is read in every YAML form.** A list written
  inline (`[Read, Grep]`) or one entry per line, or a value on the lines below
  the key, used to read as no list, so a stage ran with the default tools,
  `Bash`, `Write` and `Edit` among them, instead of the ones its skill grants.
  A `# comment` after the list is no longer read as tools, and a field that
  lists no tool now fails the stage (#2358).
- **More spellings of a skill's `allowed-tools` read as YAML reads them.** A
  quoted key or a space before the colon used to read as no list, so the stage
  ran with the default tools, `Bash`, `Write` and `Edit` among them. A block
  scalar (`|` or `>`), or a list continued on the lines below its key, lost its
  tools. A list written only in a form the extension cannot read now fails the
  stage (#2385).
- **Resuming a run from the phone app or the dashboard after its window was
  reloaded says to resume it in the window,** instead of waiting five minutes
  to expire. The reload ended the paused run; the window's own Resume prompt
  continues it. Cancelling such a run from there ends it, its Resume prompt
  no longer comes back, and choosing Resume on a prompt already on screen
  starts nothing. With several paused runs, each is answered for while the
  first prompt waits. With several windows on one repository, only one of
  them answers for it, and only one of them can resume it (#2339).
- **The window warns you when the platform refused to write your workspace.**
  When your role on the team cannot create or update the workspace, its
  repositories stay unlinked and triggers for them are refused; the warning
  names the workspace and the permission needed, and the workspace sync
  status shows the sync as failed rather than synced (#2372).
- **A command from the phone app or the dashboard for a run no window has is
  answered again within about two seconds,** instead of waiting five minutes
  to expire. With several windows open, only the one running the pipeline
  answers for it, so the app never shows a stop or a pause as refused while
  the run is stopping or holding, and a pause and a resume sent together
  apply in that order, so the run is never left paused after a resume. After
  a window reload, a command for a run that did not survive it is answered
  once the reloaded window has had a minute to come back (#2357).
- **Cancelling a run from the phone app or the dashboard before it starts
  works.** A run still waiting for a free slot, or whose worktree was being
  created, refused the cancel as not started. It is now removed and never
  starts, even when the cancel arrives the moment the run is triggered or
  picked up for a slot, and triggering the same issue again runs normally.
  Triggering an issue you already queued, even one already starting, follows
  your queued run, and cancelling it from there leaves your run as you queued
  it; a trigger that asks for its own adapter and model is refused instead,
  since your run uses yours (#2344).
- **Approve and reject from the phone app or the dashboard say why they
  cannot apply:** no run in the extension waits at an approval gate, so the
  window running the pipeline answers both with that reason (#2336).
- **A pause of a paused run, or a resume of a running one, from the phone app
  or the dashboard no longer shows the opposite state there.** The window now
  answers that the run was already in that state instead of refusing the
  command, which made the platform restore the run's earlier status (#2341).
- **Another window no longer undoes a pause or resume from the phone app or
  the dashboard.** With two windows open on the same repository, the one not
  running the pipeline could answer first that it had no such run, and the
  platform then restored the run as if the pause had not happened. Only the
  window running the pipeline answers now (#2340).
- **A pipeline push is no longer killed after 30 or 60 seconds.** A
  repository's pre-push hook may scan what it is about to send, and this
  repository's publication hook does, which can take longer than that on a busy
  machine. The orchestrator now gives every push ten minutes, the one that
  saves a run's work when its budget stops it included (#2365).
- **`pipeline.performance_mode.default` is reported as invalid.** The key was
  documented as the mode used when no state file is present, but the extension
  never read it. Choose the mode with the status-bar picker, or set
  `NIGHTGAUGE_PERFORMANCE_MODE`, and remove the key (#2343).
- **A `stall_kill_multiplier` under `performance_mode` or `supercharge` no
  longer changes every stage's stall window.** Only
  `pipeline.stall_kill_multiplier` itself sets the global multiplier (#2378).
- **A sub-issue whose epic lives in another repository is based on its own
  default branch.** The base-branch check after issue pickup and the concurrent
  slots used to look for the epic's branch by number in the sub-issue's
  repository, where it belongs to a different issue, and the check created one
  there when none existed (#2377).
- **An auto-retro issue is no longer linked under another repository's
  issue.** With `feedback_loop.auto_retro.auto_create_issues` on, the issue
  filed for a failed sub-issue was made a sub-issue of the parent epic's
  number in the failed issue's repository. It is now linked only when the
  epic is in that repository (#2377).
- **Pause, resume, cancel, approve and reject from the phone app or the
  dashboard are acknowledged.** Each one used to show as unacknowledged and
  then expired, even when it had been carried out. Pause and resume now work:
  the run holds before its next stage, as with `Nightgauge: Pause Pipeline`,
  and resume continues from there. The status bar and the pipeline view's
  Pause/Resume button follow them, and a command delivered twice is carried
  out once (#2334).
- **A pause holds the run before the next stage starts** even when it lands
  just after a stage finished; the next stage used to run in full first
  (#2334).
- **Remote commands reach this window when the platform routes them to the
  background service's agent** (#2335).
- **Interactive Codex starts without a shell command.** The terminal now runs
  `codex` directly with the stage prompt as its argument, instead of decoding
  the prompt from a temporary file in a shell (#2321).
- **A parked OpenCode failure no longer halts the whole repository queue.**
  The issue is held for you and the rest of the queue continues (#1753).
- **Auto-routing keeps OpenCode as a candidate when `opencode.model` is set**
  (#2330), and never hands it a model name it cannot run (#1725).
- **No install hint pipes a download into a shell.** The Grok install hints
  link to the Grok documentation instead (#2320).

## [0.5.1] - 2026-09-30

**0.5.1 is the first 0.5 build on the normal release channel.** 0.5.0 reached
the registries only as a preview. **It moves your files, and you should not
downgrade afterwards.** The bundled binary moves per-clone state out of
`.nightgauge/` on first use and machine state (including `machine-id`) out of
`~/.nightgauge`. After upgrading, do not run a 0.4.x extension or binary on the
same machine: it reads `machine-id` from the old path and would register the
machine as a new device. Every location is listed in
[Where Nightgauge keeps its data](https://github.com/nightgauge/nightgauge/blob/main/docs/CONFIGURATION.md#where-nightgauge-keeps-its-data).

### Changed

- **`pipeline.performance_mode` and the unread `supercharge` keys are gone
  from the config schema** (#2378); nothing read them.

- **No preview channel.** Every version of the extension is published as a
  normal release (#2305).
- **The listing page shows the demo.** The README now leads with the same
  31-second tour the repository README shows (#2303).

## [0.5.0] - 2026-09-30

**Upgrading from 0.4.x: this release moves your files, and you should not
downgrade afterwards.** The bundled binary moves per-clone state out of
`.nightgauge/` on first use and machine state (including `machine-id`) out of
`~/.nightgauge`. After upgrading, do not run a 0.4.x extension or binary on the
same machine: it reads `machine-id` from the old path and would register the
machine as a new device. Every location is listed in
[Where Nightgauge keeps its data](https://github.com/nightgauge/nightgauge/blob/main/docs/CONFIGURATION.md#where-nightgauge-keeps-its-data).

### Added

- **Doctor panel.** `Nightgauge: Run Doctor` runs every doctor check and
  shows its progress, then one card per finding, grouped by severity: the
  finding's code (linked to its reference), title, cause and evidence. A
  card's buttons follow its fix: **Fix** applies a safe fix, **Review & fix**
  shows the preview in the card and asks before applying, and **Open** and
  **Check again** serve fixes only you can make. After a fix the card shows
  whether the check still reports the problem, without reloading the panel.
  Housekeeping is collapsed, with **Fix all safe**. Adapter health is the
  panel's Adapters group.
- **Doctor status bar item.** `Nightgauge: ✓ healthy`, `N warnings` or
  `N blockers`; click it to open the Doctor panel. It follows every doctor
  result and rescans in the background at most every ten minutes, without
  probing adapters.
- A "Demo" status bar badge appears whenever the extension is connected to
  the demo daemon, so a recording never passes for a real run. In demo mode
  scenario UI steps can open the dashboard, switch its tab, focus a
  Nightgauge view or expand the active issue, and the platform event streams
  and agent heartbeat stay off.
- Stages routed to the `sonnet` band now run Claude Sonnet 5.5
  (`claude-sonnet-5-5`), priced at $2/$10 per MTok.

### Fixed

- The Pipeline view shows a pipeline that was already running when the
  extension connected, instead of "No issue active" until its next stage.
- In demo mode the Runs, Cost and Trends tabs show the demo's data instead of
  asking you to sign in.
- The Overview's Project Board Summary shows the real counts when the
  dashboard opens during startup, instead of zeros until you press refresh.
- The Audit Trail tab shows your local run history when `platform.enabled` is
  false, instead of "No Access", and no longer contacts the platform then.
- The dashboard's first Refresh now shows health metrics when run history
  exists, instead of "Run your first pipeline" until a second Refresh.
- Stage cost for Claude Sonnet 5 is now priced at $2/$10 per MTok instead of
  $3/$15, because the announced price increase was cancelled.

### Changed

- The Claude usage meter reads `usage/claude-rate-limits.json` from the
  Nightgauge machine-state directory (`NIGHTGAUGE_STATE_HOME`, then
  `$XDG_STATE_HOME/nightgauge`, then `~/.nightgauge/state` on macOS or
  `~/.local/state/nightgauge` on Linux) instead of `~/.nightgauge/usage/`,
  the same place the `nightgauge hook claude-statusline` writer now uses.
  `nightgauge doctor --fix` moves an existing file.
- The extension reads the machine-tier `config.yaml` only where the binary
  does (`NIGHTGAUGE_CONFIG_HOME`, `$XDG_CONFIG_HOME/nightgauge`, then the
  platform default). On Linux it no longer falls back to a legacy
  `~/.nightgauge/config.yaml`; `nightgauge doctor --fix` moves that file.

- The extension's own diagnostic logs — the "Nightgauge" output channel's disk
  sink and the IPC transport log (`ipc-client.log`) — now write under VS
  Code's per-extension `logUri` directory (visible through "Open Extension
  Logs Folder") instead of the workspace's `.nightgauge/logs/`. Neither is
  read by the Go binary, so nothing changes for pipeline session logs or the
  sanitization log, which still land under the shared per-clone log directory
  (#2030).
- Run state, contexts and history, plans, retros and pipeline logs now live
  in the clone's git directory (`.git/nightgauge/`; from a linked worktree,
  the main clone's) instead of the working tree's `.nightgauge/`, so nothing
  the pipeline produces can show up in `git status` or be committed. Every
  checkout of a clone shares them. The extension asks the `nightgauge` binary
  where they are once per workspace folder at activation, and no longer
  creates `.nightgauge/pipeline`, `plans` or `logs` directories or `.gitkeep`
  files. Outside a git repository these views stay empty (#2037).
- The extension activates automatically in a workspace containing
  `.nightgauge/config.yaml`, rather than one containing `.nightgauge/pipeline`
  or `.nightgauge/plans` (#2037).

### Removed

- The `ui.core.context_path`, `ui.core.plans_path`, `pipeline.logs.dir` and
  `automations.log_file` settings. These locations are the clone's own and
  have no override (#2037).
- The **Adapter Doctor** command (`nightgauge.adapterDoctor`) and its panel.
  Run **Nightgauge: Run Doctor** instead; adapter health is its Adapters group.
- The remote-command status bar item and the `remote.notifyOnPipelineRun`
  setting. They reported a command poller that never received a command
  (#2113).

### Security

- `nightgauge.backend.binaryPath`, `nightgauge.plugins.marketplaceUrl` and
  `nightgauge.dashboardUrl` are now machine-scoped: a value in a workspace's
  `.vscode/settings.json` is ignored, so a repository cannot choose which
  binary the extension runs. Set them in your user settings (#2044).

## [0.4.8] - 2026-09-25

### Security

- The extension you install from the VS Code Marketplace or Open VSX is now
  the exact file attached to the GitHub Release: same SHA-256 as the
  release's `checksums.txt`, covered by the same provenance attestation.
  Registry builds used to be a separate rebuild with a different digest
  (#2151).

## [0.4.7] - 2026-09-25

### Removed

- **Breaking:** the LM Studio and Ollama execution adapters, and their
  settings panels, are removed (#2128). Run local models with the OpenCode
  adapter against any OpenAI-compatible server. A config that still selects
  `lm-studio` or `ollama` now fails with an error that names the setting and
  the replacement.

### Fixed

- **The auto-retro's `adapter_incompatible` advice no longer mentions a
  max-tested self-test (#2147).** A harness newer than the tested version is
  never refused, so the advice names only the floor and an unreadable
  version.

- A cap-recovery adapter hop from the Go scheduler now reaches every pipeline
  stage, not only refinement (#1656).

- The generated `.nightgauge/.gitignore` (template version 16) no longer ignores
  `/knowledge/`, so scaffolded knowledge shows as new files to commit; only the
  derived `/knowledge/.recall-cache/` stays ignored. Opt out in the root
  `.gitignore` (#2042).

### Added

- The usage meter and the Dashboard's usage panel show token counts and a
  "Local model" badge for a model running on your own LM Studio or Ollama
  server, instead of "usage unknown" (#1665).

- A dashboard or mobile trigger can name the adapter and model its run executes
  on. The extension asks the Go binary to validate the pair before acking; a
  pair this machine cannot serve is acked `rejected` with a short reason
  category and never queued. A valid pair pins every stage, including retries
  and auto-started queue items, and is never swapped for another adapter or
  model (#1656).

- Pipeline health reads each OpenCode stage's context-window utilization and
  compaction count from the run history (#1653), so a stage that uses under
  30% of its model's window on average is reported as a low-utilization
  pattern.

### Fixed

- The license key no longer disappears for the CLI and daemon once the
  extension has run. Activating a license, starting a trial, saving the key in
  Settings and the startup migration now also store it in the OS keychain
  through `nightgauge auth license set`, so `nightgauge serve` and
  `nightgauge pipeline backfill` from a terminal still find it. The key is
  removed from `~/.nightgauge/config.yaml` only after that succeeds; if it
  fails, the key stays and one warning names the command to run. If you
  change the key from a terminal (`nightgauge auth license set`), VS Code
  notices on the next start, stops using its old copy, and asks you to
  activate the current key.

- The generated `.nightgauge/.gitignore` (template version 15) now ignores
  `.nightgauge/worktrees/`, so a pipeline worktree no longer shows up in
  `git status` as an embedded repository, and the per-machine files it
  missed: the chat-command authorization log, the work graph, the focus lens,
  the performance mode, the careful-mode lock, the audit queue and two
  reports. An older extension no longer downgrades a newer file, and an
  upgrade moves custom rules found outside the `Local additions` section into
  it instead of dropping them. The Nightgauge CLI now writes the
  same file from `config init` and `serve`, so a clone that never opened VS
  Code gets it too.

- An attention sweep that outlives the 30-second request deadline no longer
  leaves the window "never swept": the daemon finishes it and its cards still
  arrive, and later triggers in that window ask the board change probe
  instead of sweeping again. A window reload remembers the last completed
  sweep, so activation asks the probe too; only the Attention Sweep command
  always sweeps. The timer keeps its schedule even when a sweep started a
  little late, so checks the probe cannot see (default-branch CI, Dependabot,
  branch protection) are not delayed to twice the interval.

- The Repositories view reads each project board once per refresh instead of
  three times per repository, and serves re-expands and daemon reconnects from
  cache without touching GitHub. Row counts on a board shared by several
  repositories now show each repository's own issues.

### Changed

- A GitHub token in `.nightgauge/config.yaml` or `.nightgauge/config.local.yaml`
  is used only when it is an `env:VAR_NAME` reference (#2023). A literal token
  there is no longer exported to terminals and subprocesses as `GH_TOKEN`; the
  binary refuses such a config. Put a literal token in the machine config file,
  or name the account in `github_user` and let `gh` hold it. The extension now
  finds that file where the binary does (`NIGHTGAUGE_CONFIG_HOME`,
  `XDG_CONFIG_HOME`, `~/.config/nightgauge` on Linux), not only in
  `~/.nightgauge`.
- A `platform.license_key` in the workspace's `.nightgauge/config.yaml` is no
  longer imported into the extension's secret storage at startup, so a cloned
  repository cannot replace your license key (#2023). The extension warns
  instead, and leaves the file alone.

- OpenCode stages now run from the editor. They check the experimental
  switch, the `opencode` CLI, the Nightgauge binary and a configured model
  before launch, and refuse interactive mode. Each model step and tool call
  counts as activity while the stage runs. The model comes from the stage or
  `opencode.model`. Stage cost, the cost cap and stall thresholds follow the
  model's provider. A local model costs $0, uses time-cap mode, and gets its
  own stall calibration with a floor that its thresholds never go below. A
  hosted model with no registry price also runs in time-cap mode, and
  time-cap mode now defaults to a 4-hour cap when none is configured. The
  activity lines never appear in Run Stage or the slot output channels.

- Stages routed to the `opus` band now run Claude Opus 5.5
  (`claude-opus-5-5`), and stage cost is priced at its $4/$20 per MTok rates.

## [0.4.6] - 2026-09-21

### Changed

- The Go binary bundled in this extension is now built with `-trimpath`, so it
  no longer embeds build-machine paths and a given release can be rebuilt from
  its tag and hash-compared. Every published .vsix is also malware-scanned
  before it is attested or uploaded.

### Fixed

- Phase progress within a stage is visible while the stage is worked, rather
  than appearing all at once when it ends. The ordering-derived phases added in
  0.4.5 were computed and then discarded before they reached the pipeline
  state, so a long stage still showed a handful of updates followed by a burst.

## [0.4.5] - 2026-09-20

### Fixed

- The extension's GitHub spending is now visible to the API ledger. The Go
  daemon is started in the workspace folder it serves, instead of inheriting
  the extension host's working directory — which is why a daemon that had been
  sweeping six repositories for three hours had written no ledger records at
  all. Project-board field and iteration writes now run their GraphQL through
  that daemon rather than shelling out to `gh api graphql`, so they are
  recorded and rate-limit-gated like every other call; with no daemon
  connected they still fall back to the subprocess.
- The pipeline tree shows phase progress as it happens, not in a burst at the
  end of each stage. Most phases previously never lit up at all: a stage
  reported a handful of landmarks and the rest arrived at the end-of-stage
  back-fill as `unreported`. Because phases are ordered, seeing one phase is
  evidence the run is past the earlier ones, so those are now settled live
  under a new `passed` status — rendered distinctly from `complete`, since the
  phase was never observed running and a check mark would claim otherwise.

- The attention sweep no longer runs on its timer just because the editor
  window has focus. A sweep costs roughly 64 GraphQL points plus 18 REST
  calls across a six-repo workspace, and window focus was the timer's only
  condition — so reading unrelated code with Nightgauge installed spent
  about 256 GitHub points an hour, per open window, with autonomous mode off
  and no pipeline run in flight. On a busy account that is enough to help
  exhaust the hourly limit for every other tool sharing the token. The timer
  now also requires the autonomous dispatch loop to be running. Arriving at
  the window, refreshing the repositories view, a run finishing, and
  regaining focus after idling all still sweep as before.

- The Output window is no longer blind to pipeline runs started from a
  terminal (#586). A run discovered by CLI reconciliation now gets its own
  Output window tab — marked `CLI` — which is removed when that run settles.
  Every slot tab's panel opens with a strip naming the issue, repository and
  run id it is showing, so no panel can be misread as the current run, and a
  tab with no stream says where the stream is instead of showing nothing or
  the previously selected run's output. A CLI run's live output still lands in
  its launching terminal; this makes the extension honest about that rather
  than appearing to display it.

- The pipeline tree view no longer shows a successful auto/CLI-mode run of
  `feature-planning`, `feature-dev` or `feature-validate` as `0/N phases · N
abandoned` (#1885). The Go execution path now completes a phase when the
  next one starts and settles the last phase `complete` — not `abandoned` —
  at a successful stage boundary, matching the IPC path's existing behavior.
  `abandoned` still appears when a stage genuinely ends abnormally.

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

## [0.4.4] - 2026-09-17

### Changed

- The `nightgauge` binary bundled in the extension is now signed with an Apple
  Developer ID certificate and notarized by Apple, with the hardened runtime
  enabled. Previously it carried only an ad-hoc signature, which macOS treats
  as unsigned. If Gatekeeper warned you when the pipeline first started its
  backend, it should no longer.

### Fixed

- Install instructions now lead with Open VSX, and document installing the
  `.vsix` for your platform directly in VS Code with
  `code --install-extension <file>.vsix` (or **Extensions: Install from VSIX**).
  Every release attaches all three per-target builds, so VS Code users install
  the same artifact either way.

### Added

- The listing now includes "What this extension does on your machine": the
  bundled Go binary and the fact that nothing is downloaded at runtime, which
  processes get spawned and why, that your existing `gh` credentials are used
  and none are stored, the bundled shell hooks, the one file written outside
  your workspace and the confirmation shown first, and every path by which data
  leaves the machine.

### Changed

- The Grok adapter's setup message links the install page instead of printing a
  `curl … | bash` command.

### Fixed

- A pipeline run that succeeded completely no longer renders in the tree with a
  red ✗ on it. A phase belonging to an earlier attempt of a re-run stage was
  kept as the current attempt's verdict, so `pr-merge` showed a failed
  freshness check on the very run that merged the PR. Phase rows now belong to
  the attempt that produced them.
- A deterministic stage that hands work to the AI path no longer marks that
  phase failed. It shows as superseded — the work is being done, just by the
  other path. A phase that genuinely did not succeed on a stage that completed
  anyway shows as degraded, with a warning rather than an error icon.
- Feature Validation now shows phase progress. It reported nothing at all for
  the whole stage, so a four-minute validation looked like a stage doing
  nothing; progress is inferred from the work it is observed doing, as Feature
  Development already did.
- A stage whose phases could not be measured now says "phases not reported (N)"
  instead of "0/N phases", which read as though the stage had done none of its
  work.

## [0.4.3] - 2026-09-16

### Fixed

- 0.4.2 reached Open VSX for Apple Silicon only. The publish aborted partway on
  a transient registry error, so the Intel Mac and Linux builds of that version
  were never uploaded. 0.4.3 is the same extension published for all three
  targets. If you are on Intel macOS or Linux and 0.4.2 never appeared, this is
  the version to install.
- The bundled markdown renderer moves to marked 18.0.13, picked up
  automatically by the build from the extension's own pinned dependency.

## [0.4.2] - 2026-09-16

### Fixed

- The Output Window no longer fetches its markdown renderer from a CDN. marked
  is vendored from the extension's own pinned dependency into
  `dist/vendor/marked.umd.js` and loaded through `webview.asWebviewUri`, so the
  webview executes only code that ships inside the package and its
  Content-Security-Policy names no remote origin. This is required by both the
  Visual Studio Marketplace Publisher Agreement and the Open VSX publishing
  terms. It also restores markdown rendering in the Output Window, which had
  been falling back to escaped HTML since marked stopped publishing
  `marked.min.js` in v5 and the CDN request began returning 404.

### Changed

- The README now names both registries the extension is published to — the
  VS Code Marketplace and Open VSX — with links to each listing (#1788)
- OpenCode now appears, labeled Experimental, in the switch-adapter
  quick-pick, the per-stage and global adapter dropdowns, and the Adapter
  Doctor view. Choosing it from the quick-pick while
  `NIGHTGAUGE_EXPERIMENTAL_OPENCODE=1` is unset shows how to enable it instead
  of writing the adapter. A new `OpenCodeModelCatalogService` lists
  `provider/model` ids from `opencode models` (bounded `execFile`, 10s
  timeout) for "Run Pipeline with Model" and the settings panel, with the
  configured model first and a non-throwing fallback when the CLI is missing
  or times out (#1628)
- `opencode` is now a selectable execution adapter: `ui.core.adapter`,
  per-stage `pipeline.stage_adapters` and `pipeline.adapter_fallback_chain`
  entries all accept it, and picking it from the auto-router no longer
  refuses to dispatch the stage (#1623)
- The Adapter Doctor checks the claude CLI against a 2.1.223 floor. A claude
  below it shows its version as a warning and stays ready (#1613)

### Fixed

- Run records with the `permission_denied`, `context_window_exceeded`,
  `adapter_permission_rejected` or `adapter_incompatible` terminal kinds keep
  their kind instead of falling back to the V2 schema, and the auto-retro
  names a remediation for the three new OpenCode (Experimental) kinds: a
  larger context, another model or a split issue; for a rejected tool, the
  OpenCode `ask` rule behind it, including OpenCode's own `.env` read guard,
  which is never loosened; the max-tested OpenCode build, pinned. Each ends
  with the `nightgauge autonomous clear-failures` command that releases the
  issue (#1631)
- Codex stages no longer leave generated `AGENTS.md` steering in your commits:
  if the agent committed it, the stage's cleanup adds a commit removing it, and
  the steering summary now comes from `AGENTS.md` rather than `CLAUDE.md`
  (issue 1675)
- Board views now show every sub-issue of an epic and every blocker of an
  issue. They stopped at the first 12 sub-issues and 5 blockers, so an issue
  whose only open blocker came later showed as unblocked (#1682)

### Security

- `Nightgauge: Setup Grok Skills` and `Nightgauge: Setup Codex Commands` now
  install only the skills and Codex commands bundled with the extension, never
  the open workspace's `skills/` or `.codex/commands/` folder. To install
  skills from a checkout while developing them, run
  `Nightgauge: Install Grok Skills from This Workspace (Development)` or its
  Codex counterpart: it refuses an untrusted workspace or a destination that
  contains or sits inside the source folder, and asks you to confirm the source
  and destination paths it names. Linked files are copied only from inside the
  skills folder and linked folders are skipped. An existing skill folder is
  replaced only when it holds the `.nightgauge-installed` marker the extension
  now writes. Any other folder is left untouched and named in a warning in the
  output channel. That includes a folder an earlier version installed and one
  `scripts/install-agent-skills.sh` installed or refreshed, because the script
  writes no marker. Delete such a folder to let the extension install it
  (#1683)

## [0.4.1] - 2026-09-11

### Fixed

- Extension publication now retries transient Marketplace and Open VSX token
  verification failures, preventing a temporary registry outage from blocking
  an otherwise valid stable release (#1599)

## [0.4.0] - 2026-09-11

### Changed

- Marketplace releases now use even `0.x` minor lines for normal installs and
  odd minor lines for opt-in previews, so the release version installs without
  requiring users to select **Install Pre-Release** (#1594)

### Added

- Grok is a first-class skill consumer. Activating the extension (or running
  `Nightgauge: Setup Grok Skills`) installs Nightgauge skills into
  `~/.grok/skills` from the bundled VSIX, and marketplace Codex installs now
  copy bundled skills into `~/.codex/skills` even when the workspace has no
  `skills/` directory. Progressive-disclosure `Read` paths are skill-relative
  so they resolve outside this checkout.

- An Action Center card for a green PR that is behind its base branch now offers
  "Update the branch from the base" as its primary action, with dismiss as the
  secondary. Previously the only option was dismiss, so clearing three stale
  dependabot PRs meant leaving the sidebar and doing by hand what one click can
  now do (#1575)

### Fixed

- Post-pipeline outcome recording now uses the correct complexity-model path and
  the Go-owned transaction, allowing safe first-run calibration through the
  shared automatic bootstrap (#1590)

## [0.3.1] - 2026-09-07

### Fixed

- A usage cap no longer stops every repo for an hour. A cap hit while running
  `fable` now descends the tier ladder and the run continues, and the fleet-wide
  quota cooldown applies only after both the tier ladder and the provider
  fallback chain are exhausted. A cap-driven tier or provider change raises an
  Action Center card naming the stage, the destination and the reason (#1545)
- Stage progress in the pipeline view counts work that actually happened. A
  phase the stage skipped no longer counts toward the total, so a stage that
  reported nothing stops reading as nearly finished — `11/14 phases` on a stage
  whose rows were eleven skips, three unreported and nothing complete. A running
  stage that has not reported a phase now says so instead of showing a `0/18`
  that never moves, phases before the one being reported are no longer shown as
  complete on no evidence, and a long run of skipped phases collapses into one
  expandable row (#1558)
- A pipeline run that merges its own pull request now moves its issue's board
  row to Done. The row was left in In review even after GitHub had closed the
  issue, so finished work accumulated in a column that reads as a queue (#1562)
- A completed run no longer reports that it cleaned up a branch it did not
  delete (#1561)

## [0.3.0] - 2026-09-07

### Changed

- Settings changes made from the UI no longer dirty the committed
  `.nightgauge/config.yaml`. A concurrency change, an applied dashboard
  recommendation, a reset to the project tier and the startup `max_concurrent`
  migration now write `.nightgauge/config.local.yaml` (or
  `~/.nightgauge/config.yaml` for a personal key). Saving the Settings panel's
  **Project** tab still writes the team file — that is the one place that
  names it — and now preserves its comments and blank lines instead of
  reflowing the whole document (#1516)

- The knowledge base is on by default, so the Knowledge view and the New Entry /
  New ADR / Scaffold commands work in a workspace that never set
  `nightgauge.knowledge.enabled`. They previously reported "Knowledge base is
  disabled" whenever the setting was simply absent; only an explicit `false`
  disables them now (#1513)

### Added

- A pipeline run started from VS Code now labels its own issue: when
  feature-planning finishes and the issue carries no `size:*` label, the size
  the planner assessed is applied to it. Runs in this mode were recording no
  size at all, so the pre-flight cost estimate had almost no history to project
  from — and an existing size label is never overwritten (#1515)
- After Stop, the status bar says whether a window reload is safe —
  `Autonomous: Stopped — 2 running` while pipelines are still finishing, then
  `Stopped — safe to reload` when the last one lands, updating as they go. Stop
  lets running slots finish; reloading the window aborts them, and nothing used
  to say when the drain was done. `dev-install.sh` now names the running issues
  and asks before a rebuild that would kill them (`--force` skips) (#1511)
- `autonomous.refinement_backlog` is accepted in `.nightgauge/config.yaml`
  (default `false`). It turns on refinement of the open backlog; with it off,
  refinement only touches board work that is about to dispatch, plus anything
  labelled `auto-process` (#1514)

### Fixed

- Resolving a card from the Action Center works again. Clicking an option — and
  `attention resolve` / `ack` from the CLI — hung indefinitely with no error
  while the card list kept loading normally, so there was no working way to
  clear a card. The daemon-side write path could block forever behind its own
  event push; it is now bounded and reports what went wrong instead of never
  returning (#1539)

- The pipeline tree shows real phase progress for a deterministic
  issue-pickup. Pickup's primary path runs no LLM, so it emitted no phase
  markers and the stage rendered `0/14` while running and `14 unreported` when
  it finished. It now reports the waypoints it performs and marks the rest
  skipped with a reason, so the stage progresses live and settles at 14/14
  with nothing unreported. A skipped phase's reason is shown beside its status
  in the tree (#1534)
- A pipeline failure comment no longer says "PR creation failed" about a PR that
  is open and running checks. When pr-create is terminated after it verified an
  OPEN PR — the runaway monitor firing while the stage watched CI was the
  reported case — the report now names and links that PR and describes a
  post-create stall, instead of sending the operator to re-push a branch that
  already shipped. pr-create itself no longer waits for CI, so the kill that
  produced this report should not recur (#1531)
- Re-queuing an issue that already has an open pipeline PR no longer re-runs
  planning, development and validation. The run now fast-forwards to pr-merge on
  the strength of the `pr-{N}.json` the previous run left behind, instead of
  spending a second full pass to rediscover its own PR and push more commits
  onto it (#1531)
- The extension now executes issue refinement. The Go daemon dispatches it over
  the same stage bridge it uses for pipeline stages, and the refine skill runs
  headless in the checkout of the repo the issue belongs to. Before this,
  refinement was silently off for every extension user (#1529)
- An Action Center card no longer asks for a decision without showing what is
  being decided. Every card naming a repo and an issue (or PR) now leads with
  `Open in browser` — the link is derived when the producer set none — and a
  `View details` entry opens the card's reason, its options' consequences and,
  for an architecture-approval card, the run's plan file, without resolving
  anything (#1509)
- A pipeline stage is no longer failed for "writing outside its worktree" when
  another checkout's branch ref moved without its working tree, or when another
  running slot was simply working in its own repo. Both looked identical to a
  stage write and, on 2026-09-06, halted the fleet by killing three slots at
  once for one breach none of them committed (#1499)
- Validation stages that wait on a long test suite, docker run or emulator boot
  are no longer killed mid-run. The runaway monitor reads a declared child
  process, a growing declared log, and a tool call still in flight as proof the
  stage is working, so waiting on real work no longer looks like a stall (#1488)
- Pressing Stop no longer counts the stages it kills against their issues.
  A stopped run is recorded as `operator_stop` — exempt from the per-issue
  failure cap and from the cascading-failures breaker — so a pause no longer
  quarantines the work that was in flight or halts the whole workspace (#1487)

## [0.2.3] - 2026-09-05

### Added

- **One scheduler per workspace** — a second `nightgauge serve` attaches to the
  running scheduler instead of starting a rival (#1349)
- The GitHub API ledger is always on; the status bar meter and `nightgauge
api-usage --budget` read it, and the budget prices a board pull before it
  spends the hour's quota (#1347, #1428)
- Knowledge tree shows each entry's trust tier and provenance; `knowledge
export --okf` produces a portable bundle (#1369, #1371)
- The pipeline watches `main`'s own run after a merge and raises an Action
  Center card when the default branch goes red (#1249)
- Deterministic stages and the `pr-create`/`pr-merge` route report their
  phases live, instead of jumping from 0/14 to 14/14 skipped (#1247, #1397)
- `nightgauge doctor` flags foreign processes holding a pipeline worktree open
  (#519)
- Published to Open VSX alongside the Marketplace (#1316)

### Changed

- Pause/Resume Pipeline act on the live run, with a picker when more than one
  is live (#423)
- `nightgauge serve` shuts down through a bounded drain instead of abandoning
  board writes (#489)
- Paused or corrupt snapshot protection is bounded everywhere, and `worktree
sweep` names which arm protected each issue (#443)
- The GitHub auth pre-check and `doctor` accept fine-grained and GitHub App
  tokens (#1331, #1333)
- Board reads come from the daemon's snapshot cache; the rate-limit gate
  releases with jitter (#1343, #1344, #1346)

### Fixed

- A `MACHINE_LIMIT` license rejection is reported as a full seat, not "key not
  accepted" (#1334, #1454)
- Action Center: cross-process writes no longer tear a card (#1425); actions
  are attributed to the GitHub login (#1418); an operator steer reaches disk
  before its verb runs (#1407, #1410); a persisted card cannot carry a shape
  the platform rejects (#1405); a relayed resolve is never mistaken for a
  rejection (#1421); default-branch health raises an FYI when only
  non-required checks fail (#1250); event-driven sweeps are gated behind the
  board change probe (#1345)
- `nightgauge run <issue>` finds Ready issues again (#1337)
- The `autonomous.*` lifecycle handlers report the state they observed (#494);
  a second daemon cannot steal a live socket (#1429)
- The append's own retention prune no longer deletes the run record it just
  wrote (#1455); a failure before any stage persists its reason (#1329)
- A timed-out webview render still disposes its panel (#1327); the webview
  message-handler gate fails closed on unparsed forms (#1199); the dashboard
  firewall badge reflects the resolved sanitization mode (#986); the slot
  output channel is redacted at its sink (#1335); the last write-then-rename
  sites use a unique temp name (#786)
- A GitHub throttle is a transient backoff, not a lifetime failure (#1391); a
  credential-less push is booked as `git_transport_auth_failed` (#878)
- A retry escalation is not booked as a model-routing miss (#1002); a
  dimension with no data no longer votes in the health score (#1197)

### Security

- `golang.org/x/crypto` v0.56.0 (GO-2026-6354, GO-2026-6355) (#1323);
  `fast-uri` 3.1.7 (#1317)

## [0.2.2] - 2026-09-02

The first build published to the VS Code Marketplace (pre-release channel).
Same product as 0.2.1; the listing and the package were fixed before publishing.

### Changed

- The VSIX no longer ships source maps or type declarations (23 MB and 1,000+
  files smaller) and drops the plugin mirror's test files (#1306)
- Listing metadata: an `AI` category, `extensionKind: workspace`, and explicit
  untrusted-/virtual-workspace declarations (#1306)
- README is the Marketplace page: real dashboard and notification renders
  replace the hand-built mockups; contributor sections moved to the repository
  (#1306)
- Status bar uses the `dashboard` codicon (#1306)
- Release pipeline: one Marketplace publish path, pre-release packaging for
  0.x, and a guard that no source maps ship (#1300, #1307)

## [0.2.1] - 2026-09-02

First public version on the VS Code Marketplace, published as a **pre-release**
(0.x) on the Marketplace pre-release channel. Builds ship for **macOS (Apple
Silicon and Intel) and Linux x64 only**; there is no Windows build yet. The
Claude Code (`claude` CLI) adapter is the supported path; the Codex, Gemini,
Copilot and direct-API adapters are beta. Multi-repository workspaces and
autonomous mode are available but less finished than the single-repository
loop.

`0.2.0` was tagged on 2026-09-01 but never published: its release run resolved
the release-candidate tag on the same commit and stopped before attaching any
artifact. `0.2.1` is that tree plus the release-pipeline fix; nothing shipped
under `0.2.0`.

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

### Fixed

- Open GitHub and Open Log tree actions do what they say, and tree item ids
  are stable across refreshes (#1211, #1280)
- The settings webview's dead buttons work again, it no longer nags about
  setup on an uninitialized repo, and it reports its real auto-accept default
  (#905, #1067, #1117)
- Knowledge view finds the knowledge base in every worktree layout, and
  Related Decisions shows real decisions (#1224, #1225)
- Empty, blocked and awaiting-decomposition epics are told apart in the tree
  (#671, #681)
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
shipped as [0.2.1].

## [0.1.0] - 2026-01-15

### Added

- Pipeline orchestration sidebar with stage visualization
- Ready Issues view with GitHub Project board integration
- Dashboard with pipeline metrics and time savings tracking
- Context file viewer for inspecting pipeline state
- Auto-refresh capability for Ready Issues list
- Notification system with macOS alert sounds and system notifications
- Dock badge bounce for user attention (macOS)
- Output window with configurable verbosity levels
- Token usage and cost estimation display
- Automatic Claude Code plugin setup prompt
- Commands: Run Pipeline, Stop Pipeline, Refresh Pipeline
- Commands: Pick Up Issue, View Issue on GitHub
- Commands: Setup Claude Code Plugins, Show Dashboard
- Settings for authentication provider, model selection, and paths
- Settings for notification sounds, volume, and Do Not Disturb respect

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
