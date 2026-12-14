# VS Code Extension Release Checklist

Evidence from the 2026-08-20 release-readiness run. This is not a generic
template: every row is something that was actually executed or judged.

The 2026-08-20 run (the sections after _What is left_) recorded the last
published tag as **`v0.2.0-rc.23`** and set `v0.2.0-rc.24` as the candidate;
`v0.2.0-rc.24` has since been tagged and `main` has moved on.

**Status (2026-09-02): 0.2.2 is shipped** on every channel the release plan
names — GitHub Release, Homebrew cask, VS Code Marketplace (pre-release
channel) and Open VSX (pre-release). See _Post-release audit_ for what was
verified against the live registries afterwards and what remains with the
owner. The sections below are the record of how it got there; rows marked
**Open** at the time now carry their closing evidence.

Green CI on a PR is a prediction. The merge commit on `main` is the
observation. Do not tag until that post-merge observation is green.

## What is left before the first Marketplace version — 2026-08-29 pass

This section is the current answer to "what stands between `main` and the
first VS Code Marketplace release". It was produced by a release-readiness
pass on 2026-08-29 that re-measured every earlier row of this file, walked
the marketing and legal surfaces, and landed the items marked **done**. Every
open row names the evidence that will close it. Re-measure before trusting a
row; `main` moves.

### The one gate that matters

| #   | Gate                                                                                                                                                                                                                                                                                                                                              | State                                                                                                                                                                                             |
| --- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| G1  | **Clean-machine install, step 5**: install the packaged `.vsix` into a profile with no Nightgauge state, follow the README verbatim, and drive one issue to a merged PR. For a release the evidence is `gh workflow run clean-install-e2e.yml -f rc_tag=vX.Y.Z-rc.N`, which tests that RC's own VSIX. See _The clean-machine install gate_ below. | **Done — #1137.** Walked on the release commit `e6e98c76` on 2026-09-02: packaged VSIX, bare container, fixture issue → merged PR, unattended. See _Findings from the release-commit walk_ below. |

The pipeline has proven itself end to end on a real repository — an
M-sized feature issue went pickup → plan → dev → validate → PR → merge
unattended on 2026-08-29 (six stages, $6.72, 83 minutes; the run every image
in `docs/images/marketing/` is built from). That run was driven by a
maintainer's install, which is exactly what G1 does not accept as evidence.

### Code readiness

| #   | Gate                                                                                                                               | State                                                                                                                                                          |
| --- | ---------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| C1  | No open issue claims install, activation, or any of the six core stages fails for a single-repo user on their own keys             | **Done.** 92-issue v1 triage (2026-08-24): 0 block v1. Re-run the triage over bugs filed since before tagging.                                                 |
| C2  | Publish-blocker list empty (the four tests: stranger's first hour; no destructive or costly failure; fails loudly; clean boundary) | **Done** — all 11 closed; the last two, #442 (compose reconcile bounded to workspace roots) and #490 (dead merge-lock manager deleted), landed before the tag. |
| C3  | `scripts/post-merge-check.sh` green at the release commit (#2055: the merged PR's gate on the same tree)                           | **Done** — `v0.2.2` is `1ac50c6f`; that commit's own run on `main`: 18 success, 2 skipped, 0 failed (re-read 2026-09-02).                                      |
| C4  | Known-issues baseline reviewed                                                                                                     | **Done** (below) — nothing in it is a product defect.                                                                                                          |

### The listing is true

A Marketplace listing is the README, the gallery images, `package.json`
metadata and the CHANGELOG. Each must describe the product that ships.

| #   | Gate                                                                                                                             | State                                                                                                                                                                                                            |
| --- | -------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| L1  | Telemetry disclosure matches the code (opt-out, on by default, nothing uploaded without a license key or sign-in)                | **Done** — #1134. README previously claimed opt-in.                                                                                                                                                              |
| L2  | No relative links in the README (they 404 on the listing page)                                                                   | **Done** — #1134.                                                                                                                                                                                                |
| L3  | `qna`, `pricing`, `galleryBanner`, `icon`, `license`, `homepage`, `bugs`, `repository` present; VSIX ships no dev files          | **Done** — #1134 (`qna`, `pricing: Free`; test tsconfigs, `scripts/**` and stray `.vsix` excluded).                                                                                                              |
| L4  | The README states which adapter path is the supported one and does not advertise autonomous multi-repo mode as finished          | **Done** — #1136 / #1289: supported-adapter sentence, no autonomous-production claim.                                                                                                                            |
| L5  | Gallery imagery is generated from the product, not drawn, and regenerable in one command                                         | **Done** — #1134 (`npm run -w packages/nightgauge marketing:screenshots`). The six hand-captured README images still exist; replace or keep deliberately.                                                        |
| L6  | `scripts/check-changelog.sh --tag vX.Y.Z` exits 0: the root `CHANGELOG.md` **and** the extension changelog both have the section | **Re-opened and closed 2026-09-05** — the 0.2.x rows above were true only of the extension file; the root changelog had never been sectioned. Both now are, and `release.yml` runs this check before publishing. |
| L7  | Privacy policy and terms the README links to exist and name the right entity                                                     | **Done on the site side** (nightgauge.dev `/privacy/`, `/terms/`, sub-processors as a section); README links `/privacy/` — #1134.                                                                                |

### Every surface is real

The product is the extension, the web dashboard, the mobile app and the chat
cards. A release page that shows only one of them is a claim about the other
three.

| #   | Gate                                                                                                               | State                                                                                                                           |
| --- | ------------------------------------------------------------------------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------------- |
| S1  | Extension dashboard: the real renderer, real run, VS Code frame                                                    | **Done** — `docs/images/marketing/extension-dashboard-*.png`.                                                                   |
| S2  | Discord and Slack cards: the exact payloads the notifiers send, plus the JSON                                      | **Done** — `docs/images/marketing/notification-{discord,slack}.{png,json}`. Compared against a real screenshot of the same run. |
| S3  | Web dashboard: a mocked-backend Playwright lane that captures the same run                                         | **Done** in the dashboard repository (`npm run screenshots:marketing`).                                                         |
| S4  | Mobile app: an emulator route-walk lane with marketing fixtures for the same run                                   | **In progress** in the mobile repository (`scripts/marketing-screenshots.sh` on a Pixel 9 Pro AVD).                             |
| S5  | The site copies all of the above from the owning repositories (`npm run assets:sync`) and never draws a screenshot | **Done** on nightgauge.dev; the mobile surface slots in when S4 lands.                                                          |

### The publish path

| #   | Gate                                                                                                                             | State                                                                                                                                                                                                                                                                                                                                                                                                                                |
| --- | -------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| P1  | `release.yml` has fired at least once on a stable tag (dogfood-readiness gate D2)                                                | **Done 2026-09-02** — run 33598909653 on `v0.2.1`: GitHub Release (11 assets: 3 CLI archives + SBOMs, checksums, manifest, 3 per-target VSIXs, all attested), cask PR `homebrew-tap#8` merged. The first attempt on `v0.2.0` exposed #1296 (GoReleaser released the rc tag on the same commit); `v0.2.0` stays tagged, unpublished.                                                                                                  |
| P2  | Marketplace publish is its own manual dispatch (`marketplace-publish.yml`, #1299) that runs `vsce verify-pat` before any publish | **Done** — `marketplace-publish.yml` is the one publish path (#1300, #1307): it verifies `VSCE_PAT` against the publisher before building, packages 0.x as pre-release, attests, publishes. `MARKETPLACE_PUBLISH` is gone. The July PAT was rejected (401) on 2026-09-02 and replaced by the owner the same day. Since the post-release audit it is dispatched **on the tag** (`--ref vX.Y.Z`), behind the `production` environment. |
| P3  | 0.x publishes to the Marketplace **pre-release** channel                                                                         | **Done and exercised** — `marketplace-publish.yml` run 33632797220 published `v0.2.2` for darwin-arm64, darwin-x64 and linux-x64 on 2026-09-02 13:00Z with `--pre-release`; each VSIX carries `PreRelease=true` in its manifest.                                                                                                                                                                                                     |
| P4  | Open VSX                                                                                                                         | **Done 2026-09-02 17:39Z** — `marketplace-publish.yml` run 33661929053 (`registries=open-vsx`) published 0.2.2 for all three targets as pre-release; https://open-vsx.org/extension/nightgauge/nightgauge is live. Namespace ownership verification is pending with the Open VSX maintainers (their issue 12972); until it lands the listing shows the namespace as unverified.                                                      |
| P5  | Recut the release candidate at the release commit; do not publish an older RC's artifacts                                        | **Done** — `v0.2.0-rc.25` (staging, green) at `35234944`, then `v0.2.0` there (unpublished, #1296), then `v0.2.1` at `57852243` = the same tree plus the release-pipeline fix and changelog.                                                                                                                                                                                                                                         |
| P6  | After the merge: the 72-hour quiet soak, then the announcement, then the Marketplace flip                                        | **Gate 1 complete 2026-09-02 06:40Z** (`v0.2.1`: release + cask). **Gate 2 complete 2026-09-02 13:00Z** (`v0.2.2`: Marketplace pre-release channel; cask and GitHub Release also at 0.2.2). The listing appears once the Marketplace finishes its post-publish verification. Soak to 2026-09-05; announce after.                                                                                                                     |

### Dogfood before the tag

G1 proves the install path once. The pipeline should also be seen to handle
the _shapes_ of work a stranger will hand it, not one M-sized feature. Before
tagging, drive one issue of each class through the packaged extension and
record the outcome in the private release runbook:

- an S-sized bug with a clear reproduction;
- an S-sized feature touching UI;
- an M-sized feature with a design decision in it;
- a chore (dependency or CI) with no product change;
- a spike whose deliverable is a written decision, not code;
- an issue with a `blockedBy` edge, to see the queue honour it;
- one that _should_ fail a gate (a wrong premise), to see it fail loudly.

Every card, dashboard row and history record those runs produce is the
release's evidence. Regenerate the marketing imagery from the best of them.

## Pre-publish review — 2026-09-02

Before the Marketplace flip, two audits ran over the public tree: the
workflows and repository security posture, and the listing itself. What
they found and what landed:

- **Repository posture** (already in place, verified): every action pinned
  to a commit SHA and enforced server-side; secret scanning with push
  protection; private vulnerability reporting; 0 open Dependabot, CodeQL or
  secret-scanning alerts; squash-only linear history; tag protection; fork
  PRs need approval; artifact attestations that verify.
- **Landed** (#1306, #1307, #1304): the VSIX shipped 23 MB of source maps
  and type declarations — fixed and guarded in every packaging workflow; the
  six hand-built listing mockups replaced by generated renders; listing
  metadata corrected; one Marketplace publish path; dead Azure-identity and
  duplicate vulnerability-scan workflows deleted; timeouts and concurrency
  on every job; CodeQL now analyzes the workflows themselves; Dependabot
  covers the clean-install Docker image; the two scheduled LLM workflows no
  longer hold write tokens in the job that runs the model; `Playwright
webview tests` and `VSCode host smoke tests` are required checks;
  AI-assisted secret detection enabled.
- **Not done, deliberately**: signed commits are not required on `main`
  (local commits are unsigned; squash merges through GitHub are signed
  anyway); the organization-level Actions allowlist keeps patterns other
  repositories use; no required reviewer on the `production` environment
  (single maintainer).

## Post-release audit — 2026-09-02

Run after the last publish, against the live registries and repository
settings rather than the tree, to answer "did the extension actually go out
correctly, with the right metadata, and is anything left open".

### Verified live

| Surface                 | Observation                                                                                                                                                                                                                                     |
| ----------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| GitHub Release `v0.2.2` | Latest, not draft, 11 assets (3 CLI archives + SPDX SBOMs, `checksums.txt`, `manifest.json`, 3 per-target VSIXs). `v0.2.1` below it; `v0.2.0` tagged, unpublished.                                                                              |
| VS Code Marketplace     | `nightgauge.nightgauge` 0.2.2 for darwin-arm64, darwin-x64, linux-x64, each flagged pre-release; `ExtensionKind=workspace`, `Pricing=Free`, Q&A → Discussions, gallery banner `#0A0E1C` dark; engine `^1.85.0`.                                 |
| Marketplace artifact    | The served darwin-arm64 VSIX's SHA-256 equals the listing's `VsixSha256`; `gh attestation verify` passes and names `marketplace-publish.yml` at `1ac50c6f`, which **is** the `v0.2.2` commit.                                                   |
| Open VSX                | `nightgauge/nightgauge` 0.2.2 pre-release on the same three targets, license `Apache-2.0`, links to the site, repo and issues. Namespace still **unverified** (Open VSX issue 12972 pending).                                                   |
| `main` at the tag       | `1ac50c6f`'s own run: 18 success, 2 skipped, 0 failed. Tip `a5974a39`: 15/15.                                                                                                                                                                   |
| Repository posture      | `scripts/verify-public-hardening.sh`: all assertions pass. 0 open Dependabot, code-scanning or secret-scanning alerts. Actions restricted to an allowlist with SHA pinning enforced; default token read-only; fork PRs need approval.           |
| Workflows               | All 63 `uses:` SHA-pinned with version comments; top-level `contents: read` everywhere; no `${{ }}` inside any `run:`; no `pull_request_target`; the CLA gate runs on same-repo `pull_request` from the base commit, forks via `issue_comment`. |

### Inconsistencies found and fixed

- `release.yml` cancelled an in-flight run on re-run of the same tag — the
  documented recovery path after a partial publish. Now `cancel-in-progress:
false`, and its budget is 40 min (the runs took 7–11).
- `marketplace-publish.yml` took the tag as free text and ran from `main`, so
  the Open VSX publish's attestation names `3772de8a` (that day's `main`),
  not the tag. It now runs **on the tag ref**, refuses anything that is not
  `vX.Y.Z`, asserts the checkout is that tag, and sits behind the
  `production` environment like `release.yml`.
- Publish and release checkouts no longer persist the job token into
  `.git/config` for `npm ci` postinstall scripts to find.
- The dependency-license gate ran an unpinned `npx license-checker`; the
  gitleaks digest was fetched from the release it verified; the release
  watchdog's dispatch inputs were bound but never validated; PyYAML pins were
  invisible to Dependabot. All pinned, validated, or tracked now.
- Docs said 12 required checks; the ruleset has 14. The release step-by-step
  stopped at the GitHub Release and named a `staging` environment that does
  not exist. Both corrected in `docs/GIT_WORKFLOW.md`.

### Left with the owner

| Item                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | Why it is not done here                                                                                                                                                                                                                                                                                                                              |
| ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Marketplace publisher domain is unverified** (`isDomainVerified: false`). Publisher management → Details → _Verified domain_ → `nightgauge.dev`, then add the DNS TXT record the page shows. The listing gains the verified badge.                                                                                                                                                                                                                                                                                                 | Needs the publisher owner's login and DNS access.                                                                                                                                                                                                                                                                                                    |
| **Open VSX namespace verification** — issue 12972 with the Eclipse maintainers.                                                                                                                                                                                                                                                                                                                                                                                                                                                      | Their queue.                                                                                                                                                                                                                                                                                                                                         |
| **The weekly G1 gate now runs in CI, but its agent credential is invalid.** `CLEAN_INSTALL_GH_TOKEN` (fine-grained, scoped to the throwaway `nightgauge-e2e` organization via `CLEAN_INSTALL_E2E_OWNER`) is set and proven: six dispatches on 2026-09-02 walked install → board → pickup → `feature-planning`. The last one (run 33694698201) failed there in 7 s with `Invalid API key`: the `ANTHROPIC_API_KEY` repository secret (set 2026-08-20) is rejected by the API. Replace it, then dispatch `clean-install-e2e.yml` once. | Only the owner can mint a key. Everything the six runs found on the way is fixed: image never built on amd64 (#1325), hidden run directory never uploaded (#1326), Projects V2 transient conflict (#1328), extension logs not collected (#1330), fine-grained tokens refused by the auth pre-check (#1331); #1329 tracks the missing failure detail. |
| **Immutable releases** are off. Turning them on would freeze each GitHub Release's assets and tag after publish (a supply-chain guarantee worth having) but `release.yml` re-uploads `checksums.txt` and `manifest.json` _after_ GoReleaser publishes, which immutability forbids; move those into GoReleaser's `extra_files` first, then enable.                                                                                                                                                                                    | Changes the release pipeline's asset flow; validate on the next tag, not by hand on `main`.                                                                                                                                                                                                                                                          |
| Signed commits on `main` (deliberately not required); a second-machine G1 pass by someone other than the maintainer; Dependabot #1308 (Ubuntu 26.04 base for the G1 image).                                                                                                                                                                                                                                                                                                                                                          | Owner decisions.                                                                                                                                                                                                                                                                                                                                     |

## Verdict — 2026-09-01

**GO for `v0.2.0` on the Marketplace pre-release channel** — executed as
`v0.2.1` on 2026-09-02 (see P1, P2, P5 and _Release day_ below).

Every row in _What is left before the first Marketplace version_ is closed
or re-measured as not blocking:

- G1 walked on the release commit (below). C1/C2 re-triaged over the 12 bugs
  filed since 2026-08-29: none claims install, activation or a core stage
  fails for a single-repo user; #1157 (board link on a fresh install) was the
  one first-hour defect and is fixed (#1288). C4 unchanged.
- L1–L7 done (#1134, #1289): supported-adapter sentence, no autonomous
  production claim, absolute links, `0.2.0` changelog dated 2026-09-01.
- P3 done (#1289): `release.yml` passes `--pre-release` while the major is 0.
  P1/P5 close with the tag; P4 stays "not in the first release" (it was then
  done the same day — see P4).
- _Dogfood before the tag_: between 2026-08-29 and 2026-08-31 the downstream
  workspace ran every class in the list unattended through the extension —
  27 runs completed to a merged PR across four stacks (Flutter, Node API,
  Angular, static site), 6 failed, and every failure was a stage gate refusing
  to record a false success. The `blockedBy` pair was honoured in order; the
  spike produced a written decision; the wrong-premise candidate turned out to
  have a correct premise by the time it ran and was legitimately fixed. The
  per-issue table lives in the private release plan.

Deferred, deliberately: fable-routed runs cost ~10× a sonnet run of the same
size (three of the 27); cap with `max_model` (#1216) in the README's
recommended config before a stranger meets it. Two downstream failures are
open for triage in their own repositories and are not extension defects.

### Release day — 2026-09-02

What the first stable release run taught, in the order it happened:

1. **`v0.2.0` + `MARKETPLACE_PUBLISH=true`** → preflight rejected `VSCE_PAT`
   (401) and stopped. Nothing published. The double gate did its job. (That
   gate, and the variable, have since been removed from `release.yml`; the
   Marketplace publish is the `marketplace-publish.yml` dispatch.)
2. **Re-run with `MARKETPLACE_PUBLISH=false`** → GoReleaser released
   **`v0.2.0-rc.25`** (git's version sort ranks the rc tag above `v0.2.0` on
   the same commit), marked it Latest, opened an rc cask PR, then the manifest
   step failed on `release not found` for `v0.2.0`. The rc release was deleted
   and the cask PR closed by hand within minutes; #1296 pins GoReleaser to the
   triggering tag and guards that the release exists before anything attaches.
3. **`v0.2.1`** on the fix commit → green end to end. Checksums in the cask PR
   matched `checksums.txt`; the darwin-arm64 VSIX's SHA and its build
   attestation verified locally before the cask PR was merged.

4. **`v0.2.2`** — the PAT replaced, `marketplace-publish.yml` published the
   Marketplace pre-release at 13:00Z and Open VSX at 17:39Z. The registries
   do **not** carry the GitHub Release's VSIX bytes: the publish workflow
   rebuilds from the tag with the same recipe and attests its own output, so
   a registry VSIX and the release asset of the same target are two attested
   artifacts of one tree. Verify either with
   `gh attestation verify <file> --owner nightgauge`.

## Verdict — 2026-08-20

**GO for `v0.2.0-rc.24`.**

[PR #795](https://github.com/nightgauge/nightgauge/pull/795) is squash-merged
as `c9598c4f`. That merge commit's own checks are green (13/13, including
CodeQL `go` and `javascript-typescript`). The post-merge hook moved #793 to
Done. No remaining VS Code runtime blocker was found in this run. This is
not a GO to cut a stable `v0.2.0`.

## What this run closed

| Item                                | Evidence                                                                                                                                                                                                                                                                                            |
| ----------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Publication-boundary headroom       | Policy-maintenance PR #790 landed before release work continued. Ceiling at the end of this run is `high_water_mark` 789 + slack 25 = 814.                                                                                                                                                          |
| #785 dashboard loading              | PR #792 squash-merged. The prior session verified all 13 checks on the merge commit, including both CodeQL languages, then ran the post-merge hook and cleaned the branch/worktree.                                                                                                                 |
| #793 retry command false confidence | PR #795 squash-merged as `c9598c4f`. Tests invoke the shipped `retryStage` / `retryFromPhase` handlers. Local `bash scripts/ci-local.sh` passed (12,407 VS Code tests). PR checks all passed, including CodeQL `go` and `javascript-typescript`. Post-merge hook closed #793 and synced it to Done. |

## Known-issues baseline

File:
[`packages/nightgauge/tests/vscode-host/known-issues.ts`](../packages/nightgauge/tests/vscode-host/known-issues.ts).

This is a shrinking smoke-tier baseline, not a list of acknowledged product
failures.

| Entry                              | Count                                                                                          | Verdict                                                                                                        |
| ---------------------------------- | ---------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------- |
| `CONTRIBUTED_WITHOUT_REGISTRATION` | empty (`nightgauge.selectAll` was deleted in #764)                                             | **Ship.** No contributed-but-unregistered commands.                                                            |
| `REGISTERED_WITHOUT_CONTRIBUTION`  | 9 commands, each classified (`tree-item`, `webview-internal`, `notification`, or `status-bar`) | **Defer.** Palette-invisible by design. Not product defects. Revisit only if one of these needs palette reach. |
| `KNOWN_STARTUP_REJECTIONS`         | 1: `DialogService: refused to show dialog in tests`                                            | **Ship.** Test-environment modal refusal, not a product defect.                                                |

Nothing in this file is a release blocker.

## Command surface

Counted from `package.json` `contributes.commands` and
`packages/nightgauge/tests/commands/` on `origin/main` plus PR #795:

- **143** contributed commands
- **61** command-focused test files
- **12,407** VS Code unit tests passing locally on the #793 tree
- Host tier exercises a smaller set through real activation/rendering

Raw counts are not the release criterion. #793 existed because a green suite
did not import the production handler. The proportionate bar is:

1. High-risk families (retry, stage dispatch, recovery, dashboard refresh)
   must invoke shipped handlers, not simulators.
2. Host/Playwright tiers must exercise the reachable UI contract.
3. Do not hand-test all 143 commands as a release gate.

Retry/recovery now meets that bar. Remaining command families were not shown
to have the same simulator-vs-production split in this run.

## Deferred issues (not RC blockers)

| Issue                                                       | Why it is not a blocker                                                                                                                                                                                                     | Follow-up                                                              |
| ----------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------- |
| [#794](https://github.com/nightgauge/nightgauge/issues/794) | State-changing Recovery Dialog actions were deliberately removed from #793. The shipped dialog can only open the run-state directory or cancel. Producer/resume/restart/discard need an identity-bound cross-process lease. | Keep in Ready. Do not reintroduce those actions in an RC.              |
| [#786](https://github.com/nightgauge/nightgauge/issues/786) | Audit of remaining write-temp-then-rename sites. #777 already fixed the known silent `index.json.tmp` race. This is a sweep, not a demonstrated dashboard-zero bug.                                                         | Defer past this RC.                                                    |
| [#787](https://github.com/nightgauge/nightgauge/issues/787) | `getDashboardHtml` takes 41 positional parameters. Maintainability risk, not a current render failure.                                                                                                                      | Defer.                                                                 |
| [#673](https://github.com/nightgauge/nightgauge/issues/673) | Tree cites many issue numbers that do not exist here. Publication-boundary now blocks _newly added_ out-of-range `#N` citations. The remaining corpus is a mechanical sweep that must land alone.                           | Defer. Do not mix with a logic RC.                                     |
| [#545](https://github.com/nightgauge/nightgauge/issues/545) | Docs/ADRs still name `skills-smoke.yml`, `claude-plugin-validation.yml`, and `synthetic-regression.yml`, which have never existed. Docs honesty, not a VS Code runtime failure.                                             | Defer. Do not claim those workflows enforce anything in release notes. |

## Pre-tag sequence

Executed:

1. Squash-merged PR #795 (no `--admin`, no `--auto`). Merge commit:
   `c9598c4f`.
2. Fetched `main`; squash SHA is `c9598c4f`.
3. Post-merge hook (`--issue 793 --pr 795 --project 3`):
   closed #793, synced board status to Done, no parent epic.
4. Confirmed #793 is closed. The follow-up lease issue (794) is in Ready.
   GitHub's closer regex treated a negation in PR #795's body as a closer;
   794 was reopened and the board row put back on Ready.

5. Merge-commit checks on `c9598c4f`: 13 completed, 0 non-success. Both
   CodeQL language jobs (`Analyze (go)` and
   `Analyze (javascript-typescript)`) succeeded.
6. `scripts/branch-merged-check.sh fix/793-production-retry-command-tests`
   reported SAFE-DELETE after the worktree was removed. Local branch deleted.
   Remote branch was already gone.

Still required before tagging:

7. Tag `v0.2.0-rc.24`. Follow
   [GIT_WORKFLOW.md § Cutting a Release](GIT_WORKFLOW.md#cutting-a-release--step-by-step)
   for the actual tag/publish procedure; this checklist does not replace it.

## Local gate that was run

On `/tmp/nightgauge-793.S45yA2/tree` at commit
`66c8d7c1` (`fix(#793): harden retry command correctness and recovery`):

- `bash scripts/ci-local.sh` — all CI-parity checks passed
- Focused retry/recovery tests — 71 passing
- Playwright Recovery Dialog — observational actions only; re-enable works
- Host pretest — collection, runner coverage, and `tsc -p tests/vscode-host`

PR #795 then passed the full GitHub matrix, including CodeQL for Go and
JavaScript/TypeScript.

## The clean-machine install gate

Added 2026-08-24. The sections above record a **code**-readiness run: what
merged, what CI observed, which issues were deferred. None of it walks the
install path a first-time user walks, and until this section existed that gate
had no written procedure at all — it was named as the thing standing between
the repo and a release, and then left to whoever remembered it.

This is the procedure. Run it against the packaged artifact, never a dev
install (`packages/nightgauge/scripts/dev-install.sh` is explicitly not a release-validation path).

The automated gate (`.github/workflows/clean-install-e2e.yml`) has two forms.
A scheduled or plain dispatch packages the VSIX from the tree, which proves the
tree, not a build any user receives. Release evidence is the RC form:
`gh workflow run clean-install-e2e.yml -f rc_tag=vX.Y.Z-rc.N` downloads the
`linux-x64` VSIX from that tag's successful staging run (`rc-artifacts-<tag>`),
checks the tag's tree out beside the dispatch-ref harness (the skill-bundle
source and the plugin-install check read it), runs the staging integrity checks on it, and
names it in the run summary's _Artifact tested_ row. If the artifact is missing
or expired (14-day retention) the run fails; it never falls back to the tree.
Re-run staging for the tag first. The same run also asserts a stage read its
skills from the installed bundle, and validates the cached plugin copy that
`claude plugin install` writes. Scheduled runs record both
bundle-read rows as SKIP, never PASS; manual dispatch, RC dispatch and local runs
hard-fail them, including when `bundle-read.json` is missing. The summary's
_Bundle-read rows_ row names the rule and the run kind.

### The steps

```bash
# 1. Package from a clean tree at the release commit.
npm run package -w packages/nightgauge
#    → packages/nightgauge/nightgauge-<version>.vsix

# 2. Install into a profile that shares nothing with your dev setup.
code --extensions-dir /tmp/ng-clean/ext --user-data-dir /tmp/ng-clean/user \
     --install-extension packages/nightgauge/nightgauge-<version>.vsix

# 3. Point it at a repository with no Nightgauge state.
# 4. Follow the Marketplace README's Quick Start EXACTLY — no shortcuts an
#    author would take, no environment variables a maintainer already has.
# 5. Drive one issue to a merged PR.
```

Step 4 is the load-bearing one. The failures this gate catches are almost all
of the form "the docs describe a path the product does not have", and they are
invisible to anyone who knows the product well enough to route around them.

### What a real clean machine adds that a clean profile cannot

An isolated `--extensions-dir` / `--user-data-dir` is a good approximation and
worth running first — it is cheap and it catches most of it. It does **not**
isolate:

| Leaks through a clean profile | Why it matters                                                                                                                           |
| ----------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------- |
| `gh` keyring credentials      | The maintainer is already authenticated; a new user is not. Scrubbing `PATH` simulates absence but not a fresh login flow.               |
| `~/.nightgauge/bin`           | The per-user shim may still point at a dev bundle, so hooks can resolve it instead of the one just installed — with a different version. |
| `~/.claude`, `~/.codex`, etc. | Adapter config and auth the user will not have.                                                                                          |
| Homebrew / toolchain state    | `git`, `gh`, `node` and the agent CLI are all present on a developer machine by definition.                                              |

So: run the clean-profile pass on every release candidate, and a genuine
second-machine pass before the first public release.

### Findings from the 2026-08-24 clean-profile pass

Run against `main` @ `051b74d4`, packaged as `nightgauge-0.1.0.vsix`
(28.82 MB, 1341 files; binary reports `0.2.0-rc.24`). Packaging itself was
green, and `doctor`'s per-adapter remediation lines were good — every failure
below is about what the product _claims_, not what it does.

| Finding                                                                                              | Status                                                              |
| ---------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------- |
| `doctor` reported `healthy` / exit 0 with zero usable AI adapters                                    | Fixed — [#862](https://github.com/nightgauge/nightgauge/issues/862) |
| README Requirements omitted `gh` and an AI agent; "Sign In with GitHub" read as pipeline GitHub auth | Fixed — [#863](https://github.com/nightgauge/nightgauge/issues/863) |
| Every docs-only PR failed CI — the ungated test-tree typecheck ran without `npm ci`                  | Fixed — [#865](https://github.com/nightgauge/nightgauge/issues/865) |

Two observations left unfiled, both judged cosmetic:

- The `.vsix` ships `tsconfig.test.json` and `tsconfig.playwright.json`. Dev
  files in a Marketplace artifact; harmless, untidy. _Fixed 2026-08-29 (#1134)._
- `doctor` on a repository with no `origin` prints a raw four-line
  `git fatal: Could not read from remote repository` to stderr before its
  report. Alarming on a first run, and the sweep's warning already says what
  happened.

### Findings from the 2026-08-25 clean-profile pass (steps 3–4)

Run against `main` @ `29879753`, packaged as `nightgauge-0.1.0.vsix`
(28.87 MB, 1341 files; binary reports `0.2.0-rc.24-…-29879753`). Packaging and
install were green again. Steps 3 and 4 were walked for the first time: an
isolated profile pointed at a repository with no Nightgauge state, following
the Marketplace README verbatim.

Every finding is the predicted shape — the docs describe a path the product
does not have — and none was visible to CI:

| Finding                                                                                                                                 | Issue                                                       |
| --------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------- |
| README's first instruction is `nightgauge doctor`; a Marketplace install has no such binary                                             | [#898](https://github.com/nightgauge/nightgauge/issues/898) |
| `nightgauge --version` errors with "unknown flag"; only the subcommand works                                                            | [#899](https://github.com/nightgauge/nightgauge/issues/899) |
| In Restricted Mode the Nightgauge activity-bar icon does not exist; Quick Start never mentions workspace trust                          | [#900](https://github.com/nightgauge/nightgauge/issues/900) |
| First activation warns "project config incomplete" on a repo that is not initialized yet                                                | [#901](https://github.com/nightgauge/nightgauge/issues/901) |
| **Initialize Repository** runs an interactive `claude` session with its own trust prompt; the README calls it a click that writes files | [#902](https://github.com/nightgauge/nightgauge/issues/902) |

Workspace trust is worth calling out on its own: it is the first thing a new
user hits, it removes the product from the window entirely, and the only
on-screen explanation is VS Code's generic banner, which never names
Nightgauge.

### Automated (landed 2026-09-01, #1150)

Step 5 is now a regression suite rather than a walk (#1150). One command
packages the `.vsix` from the current tree, builds a container that has
nothing but Ubuntu, VS Code from the official `.deb`, `git`, `gh`, Node 22
and the `claude` CLI, installs the extension into a fresh
`--extensions-dir` / `--user-data-dir` there, creates a private throwaway
repository (`<owner>/e2e-clean-install-<utc-timestamp>`, seeded from
`tests/clean-install/fixture/` with one unambiguous feature request from
`tests/clean-install/issue.md`) and a throwaway project board, and drives that
issue to a merged pull request with a real agent and a real forge:

```bash
bash scripts/clean-install-e2e.sh           # the gate; spends tokens, creates + deletes a repo
bash scripts/clean-install-e2e.sh --smoke   # package, install, activate — no forge, no agent
```

Logs, the packaged VSIX and the driver's `report.json` land under
`.clean-install-e2e/<timestamp>/` (gitignored). The same walk runs from
`.github/workflows/clean-install-e2e.yml` on `workflow_dispatch` and weekly —
never on pull requests — with the `ANTHROPIC_API_KEY` and
`CLEAN_INSTALL_GH_TOKEN` secrets (the token must create and delete private
repositories and projects under the owner), uploading the logs as an artifact.

**What the container inherits from the host: agent authentication, and
nothing else.** `ANTHROPIC_API_KEY` when set; otherwise a copy of the host's
Claude Code OAuth credentials (exported from the macOS Keychain, or
`~/.claude/.credentials.json` on Linux) mounted read-only and copied into the
container user's `~/.claude/`, deleted with the run directory on exit. The
gate is about the product's install path, not the agent's login flow. No
`~/.nightgauge`, no `~/.vscode`, no `gh` keyring, no `PATH` binary: the
entrypoint refuses to start if any of those exist, and if
`NIGHTGAUGE_GO_BINARY_PATH` / `NIGHTGAUGE_BIN` are set, because either would
short-circuit the binary-resolution cascade the gate exists to exercise.

**What it proves**, each as an assertion with evidence in the log:

- the extension activated from the VSIX (id, version, and that its path is
  inside the fresh extensions dir and not a development path);
- the binary the extension resolves at tier 3 is the bundle VS Code recorded
  in `extensions.json`, is executable, and reports a version;
- `nightgauge.pickupIssue` accepted the issue and a per-run record
  (`runtime-<issue>-<runId>.json`) reached a terminal state within the wall
  clock (90 min) and under the cost cap (15 USD, read from the run record);
- the history record says `complete`, with non-zero cost and duration;
- the forge says the PR is `MERGED` and the issue is `CLOSED`.

**What it still cannot prove.** The "real clean machine" table above stays
true in one respect and is now covered in the rest: `gh` login, the
extensions directory, adapter config and the toolchain are all genuinely
absent in the container — but the agent's own credentials are inherited, so
a first `claude` login is not walked. Two Quick Start steps are not walked
through the product either, and each is filed as a finding:

| Step                      | How the gate walks it                                                                                                                                                                                                                                                          | Finding |
| ------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | ------- |
| 3 — Trust the folder      | `--disable-workspace-trust`; the banner click is a VS Code surface, and #900 already fixed the product side                                                                                                                                                                    | —       |
| 4 — Initialize Repository | The command runs `config init --detect` through the VSIX binary, which writes an unlinked config. Labels, fields and the board stay in the interactive `repo-init` skill, so the container runs the binary verbs instead (`label ensure`, `project ensure-fields`, board link) | #1154   |
| 4 — board link            | The skill's `nightgauge forge graphql` link step fails on the default GitHub forge; the container links the board with `gh api graphql`                                                                                                                                        | #1157   |
| 5 — Pick Up Issue         | The command accepts only a live tree item and otherwise opens an input box; the driver types the number with `xdotool`                                                                                                                                                         | #1155   |
| 6 — Watch it run          | `pre-push validate` blocked any Node project without an `npm run build` script (the first real run halted at feature-validate after ~3 USD); fixed in #1159, the fixture keeps its `build` script                                                                              | #1159   |

The driver (`tests/clean-install/driver/`) is a plain-JavaScript extension
loaded with `--extensionDevelopmentPath`; the product extension is always the
installed VSIX, never a development path, and the driver asserts that.

#### Findings from the first automated walks (2026-08-29 → 2026-09-02)

Three full walks ran before this landed, each on a linux-arm64 VSIX packaged
from the tree under test and installed into a container with nothing else:

| Walk (UTC)       | Tree                     | Outcome                                                                                                                                                                                                                                |
| ---------------- | ------------------------ | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| 2026-08-29 21:38 | `6fb043b1`               | Halted at `feature-validate` after 3.21 USD: the fixture had no `build` script — #1159.                                                                                                                                                |
| 2026-08-29 21:57 | `6fb043b1`               | Failed at `feature-dev` after 1.38 USD / 291 s: `dev context does not match the expected schema` — the deliverable-policy defect fixed the same day (#1190).                                                                           |
| 2026-09-02 03:53 | `be184293` (this branch) | **Pickup → plan → dev → validate → PR → merge, unattended: 4.17 USD, 842 s.** The throwaway repo's PR #2 merged at 04:08Z (survival record `merge_commit_sha db76f14f`), the issue closed. The driver still reported FAIL — see below. |

The third walk exposed a defect in the gate itself, not the product: the
driver asserted the PR from the per-run `runtime-*.json` snapshot, which the
pipeline removes when the run latches terminal, so the last poll predated
`prUrl`. The driver now takes PR evidence from the survival record the merge
writes (`pipeline/survival-records.jsonl`) when the snapshot lacks it. The
three product findings the walks routed around are #1154 and #1155 (both
harness-only: the product paths are interactive by design) and #1157, fixed
in #1288 — the container tries `nightgauge forge graphql` first and falls
back with a finding only if it fails, so the next walk records whether the
fix holds on a fresh install.

**Step 5 is therefore walked, once, on a pre-release tree.** The walk that
counts for G1 is the one on the release commit, recorded next.

#### Findings from the release-commit walk (2026-09-02, #1137)

`bash scripts/clean-install-e2e.sh` on `main` @ `e6e98c76` (the #1150 merge),
from the maintainer's machine, Docker linux/arm64:

| Field           | Value                                                                                                                                                                                                                             |
| --------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| VSIX            | `nightgauge-linux-arm64-0.1.0.vsix`, 20 MB, packaged from the tree; binary `v0.2.0-rc.24-235-ge6e98c76`                                                                                                                           |
| Install         | fresh `--extensions-dir` / `--user-data-dir`; extension activated as `0.1.0`; the binary VS Code recorded in `extensions.json` is the one the extension resolved                                                                  |
| Repository      | private throwaway, seeded from `tests/clean-install/fixture/`, one feature-request issue, one throwaway board                                                                                                                     |
| Stages          | `feature-planning → feature-dev → feature-validate → pr-create → pr-merge`, unattended                                                                                                                                            |
| Result          | PR #2 on the throwaway repo **MERGED** (`026bbc33`), issue **CLOSED**; run outcome `complete`                                                                                                                                     |
| Cost / duration | 3.84 USD / 979 s                                                                                                                                                                                                                  |
| Findings        | 2, both harness-only: #1154 (Initialize Repository is interactive by design) and #1155 (pickup has no programmatic path). **The #1157 finding is gone** — the board linked through `nightgauge forge graphql` on a fresh install. |
| Cleanup         | container, repository and board deleted on exit; verified none remained                                                                                                                                                           |

What this walk still does not prove, unchanged from the table above: the
agent's own login (the container inherits the maintainer's Claude Code
credentials), and the two interactive Quick Start steps, which are walked by
their binary-verb equivalents. A second-machine pass by someone who is not
the maintainer remains the honest next step and is not a blocker for a
pre-release.

## The malware-scan gate

`scripts/malware-scan.sh` needs ClamAV. Install it with:

```text
scripts/install-clamav-macos.sh, with /usr/local/clamav/bin on PATH / apt-get install -y clamav
```

The first form is macOS and the second is Linux. Then run `freshclam`. The macOS script installs
the official ClamAV 1.5.4 package from the Cisco-Talos release and refuses any other bytes.
Homebrew is not used: its `clamav` 1.5.4_1 rejected every signature database on the
`macos-26-arm64` image `20261026.0455.x`, which carries `openssl@4` 4.1.0 (#2740), and a pin means
the scanner changes only by a reviewed edit.

On a local Mac, run it as
`sudo /usr/local/clamav/bin/freshclam --user=root`. The script keeps the database directory
root-owned there, because a user-owned directory lets anything running as that user plant or
allowlist signatures. With `CI=true` it gives the directory to the runner user instead: a runner
is ephemeral and runs a plain `freshclam` unprivileged.

To bump the pin, change `CLAMAV_VERSION` and `PKG_SHA256` in the script and the digest in
`scripts/test-malware-scan.sh`, taking the digest from the release asset. In the same change,
check `MIN_SIGNATURES` in `scripts/malware-scan.sh` against the new version's `Known viruses`
count.

If a clean `freshclam` still trips the floor:

1. Confirm `daily`, `main` and `bytecode` are all present and its output shows no 429.
2. Read the real `Known viruses` count from `clamscan`.
3. Confirm ClamAV pruned signatures, from its own announcement or database history.
4. Lower `MIN_SIGNATURES` in a reviewed PR that carries this evidence. Update the
   `below the 3000000 floor` arms in `scripts/test-malware-scan.sh` and the 3,000,000 in
   [ARTIFACT_VERIFICATION.md](ARTIFACT_VERIFICATION.md).

Never lower the floor to get past a partial database.

## The VirusTotal draft gate

`release.yml` publishes a release only after `scripts/release-scan-gate.sh scan`
finds every file in the draft clean on VirusTotal (#2946). Before a tag:

- The `production` environment has `VT_API_KEY`, a free VirusTotal account's
  API key. Without it the preflight fails before the build.
- The free key's quota fits: about 130 requests per release (about 40 unique
  files, roughly 3 requests each) against 500 a day, so plan at most three
  full scans of releases a day. `vt-scan.sh` reads the key's remaining daily
  quota before its first lookup (#3213). When fewer requests remain than the
  scan may need, it stops at once with a HARNESS ERROR naming both numbers,
  having spent one request: re-run after the quota resets at 00:00 UTC.

After the run, read `vt-scan-report.json` as in
[GIT_WORKFLOW.md step 9a](GIT_WORKFLOW.md#cutting-a-release--step-by-step).
A finding is fixed at its cause and ships in the next patch; nothing publishes the
held draft. Never publish a draft with
`gh release edit --draft=false` to get past a harness error: re-run the scan.
`bash scripts/test-vt-scan.sh` and `bash scripts/test-release-scan-gate.sh`
exercise every path offline.

### The release candidate scan

An RC tag push builds the RC, runs ClamAV and the integrity checks, and does
not touch VirusTotal. The VirusTotal scan runs once, for the RC chosen to become
the release (#3213): after its soak, and before tagging `vX.Y.Z`, dispatch it on
the RC's tag:

```bash
gh workflow run staging.yml --ref vX.Y.Z-rc.N
```

That run rebuilds the RC and its margin builds, and runs the `rc-scan` job
(#3064). It runs `scripts/release-scan-gate.sh local` over every `.vsix` and
`.tar.gz`, which unpacks and collects them exactly as `scan` does for a draft
and publishes nothing, plus the margin binaries. A finding fails the run and
the RC is not promoted; read `vt-scan-report-rc` from the run. If that
report's status is `ml-recheck-pending` or `analysis-pending` (a file's first
analysis missed its deadline), re-judge it by lookup with
`gh workflow run staging.yml --ref vX.Y.Z-rc.N -f rejudge-run=<run id>`
([RELEASE_BINARIES.md](RELEASE_BINARIES.md#first-sight-findings-3398)). When an
`analysis-pending` re-judge stays pending, dispatch a normal scan instead. A dispatch on a
branch, or on anything but an RC tag, fails before it builds. Scanning every
RC spent the free key's daily quota on RCs that were never promoted.

- The job runs in the `production` environment and reads the same `VT_API_KEY`
  as the release scan; no other copy of the key is needed. The environment's
  `v*` tag policy admits RC tags. A missing key fails the RC closed rather than
  skipping the scan.
- An RC scan and a release scan cost about 260 of the 500 daily requests
  together, plus about 36 for the RC's margin builds. Dispatch the RC scan on a
  day with that room; the quota check refuses a scan that does not fit before
  it spends anything. Main builds are not scanned.

### The margin scan and the release gate

The dispatched `rc-scan` also scans the RC's margin builds: the Linux amd64 binary and the
signed universal darwin file at `X.Y.Z`, `X.Y.Z-rc.(N+1)` and `X.Y.(Z+1)-rc.1`
(#3192). A finding in any of them fails the RC; fix the build, never the version
number ([RELEASE_BINARIES.md](RELEASE_BINARIES.md#linux-amd64-margin-and-the-margin-scan-3192)).

- Before tagging `vX.Y.Z`: an RC tag `vX.Y.Z-rc.N` sits on the same commit, and
  the latest staging run dispatched on that tag passed `rc-scan` within the
  last 90 days, so its `rc-margin-scan-vX.Y.Z-rc.N` artifact still exists.
- `release.yml` checks exactly that before it builds anything
  (`scripts/release-rc-margin-check.sh`) and has no override. It reads
  dispatched runs only: a tag-push run never scans. If no dispatched run
  exists, dispatch one. If the record has expired, or the RC was cut on another
  commit, cut a new RC on the release commit and dispatch its scan.
- When closing a release issue, quote the `rc-scan` summary line, margin
  archives included.

## What this checklist is not

- It is not the current channel policy. This file records the first Marketplace
  launch; the active contract (every version on the release channel) lives in
  [GIT_WORKFLOW.md](GIT_WORKFLOW.md#extension-registry-channels).
- It is not permission to ship producer/resume/restart/discard recovery.
- It is not a claim that every contributed command was hand-tested.

## Signing the bundled macOS binaries

**Status: required for releases (#3064).** `release.yml` runs
`scripts/sign-macos-binaries.sh --require-team RZJPN7Y7BG` on a macOS runner,
right after `make build-all`. Missing Apple secrets are fatal there, and so is
a darwin binary whose `codesign -dv` does not report `TeamIdentifier=RZJPN7Y7BG`
and the `runtime` flag: the run fails before GoReleaser creates the draft.
`staging.yml` calls the script without the flag, so a main build or a fork with
no secrets still completes with a notice.

The signed `bin/` binaries are the only darwin binaries a release ships. The
VSIXs bundle them, and GoReleaser copies them over its own build before
archiving (`hooks.post` in `.goreleaser.yml`; `builder: prebuilt` is GoReleaser
Pro only), so the archives and the Homebrew cask carry the same bytes. After
GoReleaser, `scripts/verify-archive-binaries.sh dist bin "${{ github.sha }}"`
fails the run unless every archive's binary equals its `bin/` binary and no
archive ships `skills/` (#3798), and each darwin archive carries an intact
notifier app that verifies under the binary's team (#4103; see
[RELEASE_BINARIES.md](RELEASE_BINARIES.md#macos-notifier-app-3249)). A local
`goreleaser release --snapshot --clean` therefore needs `make build-all` first.

### Why it is worth doing

The Marketplace security-and-trust guidance states that incoming packages are
scanned "using the same advanced tech found in Microsoft Defender", that an
extension is rescanned shortly after publication, and that periodic
marketplace-wide rescans run afterwards. A ~28MB statically linked Go
executable that spawns processes and makes network calls is the highest-risk
artifact in the package, and a valid Developer ID signature is the strongest
provenance signal available for it. It also stops Gatekeeper warning users who
install from a VSIX or from Open VSX, which is a present-day benefit
independent of any Marketplace listing.

**Superseded (#3091):** symbol stripping was once ruled out as a
false-positive trigger, on the grounds that Go keeps function names in
`pclntab` either way. Scanning showed otherwise: Microsoft Defender's model
flagged every Linux build without DWARF and passed every build with it. Release
binaries now ship unstripped; see [RELEASE_BINARIES.md](RELEASE_BINARIES.md).

### Repository secrets to add

| Secret                   | Purpose                                                                                                                                                                                 |
| ------------------------ | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `APPLE_CERT_P12`         | `base64` of the `Developer ID Application` .p12                                                                                                                                         |
| `APPLE_CERT_PASSWORD`    | Its export password                                                                                                                                                                     |
| `APPLE_SIGNING_IDENTITY` | Exactly `Developer ID Application: Edibu LLC (RZJPN7Y7BG)`. **No comma**: it must match the certificate CN, which Apple issued without one even though the legal entity is `Edibu, LLC` |
| `APPLE_ID`               | Apple ID for `notarytool` (optional; notarization only)                                                                                                                                 |
| `APPLE_TEAM_ID`          | `RZJPN7Y7BG` (optional; notarization only)                                                                                                                                              |
| `APPLE_APP_PASSWORD`     | An **app-specific** password, never the account password (optional)                                                                                                                     |

Without `--require-team`, signing is skipped unless the first three are present,
and notarization additionally needs the last three. `release.yml` requires the
first three; notarization stays optional.

### How to check a signature

Verify against the produced artifact rather than the job log:

```bash
unzip -p <vsix> extension/dist/bin/nightgauge > /tmp/ng && codesign -dv /tmp/ng
tar -xzOf nightgauge_<version>_darwin_arm64.tar.gz nightgauge > /tmp/ng && codesign -dv /tmp/ng
```

`TeamIdentifier=RZJPN7Y7BG` and `flags=0x10000(runtime)` must both appear.
`Signature=adhoc` means the binary is unsigned.

### Notarization and bare executables

A bare Mach-O cannot be stapled; `stapler` handles `.app`, `.dmg` and `.pkg`
only. Submitting a zip still registers the ticket with Apple and Gatekeeper
checks it online, so notarization is worth doing, but the ticket cannot be
attached to the file. The script treats a notary failure as a warning rather
than an error on purpose: the signature is the load-bearing part, and an Apple
service outage must not fail a release.

While notarization stays optional, the Homebrew cask keeps its quarantine
hook; see [its removal condition](RELEASE_BINARIES.md#homebrew-cask-quarantine-hook-3067).
