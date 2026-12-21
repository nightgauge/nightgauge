# Phase 3: Fetch & Parse Review Feedback — Procedural Detail

This file holds the step-by-step procedure for Phase 3 (Fetch & Parse Review
Feedback) of the `nightgauge-pr-merge` skill: fetch PR details and reviews,
get CI status, fetch inline comments and review summaries, and parse both
automated and human reviews.

## Contents

- [Step 3.1: Get PR Details and Reviews (Single Call)](#step-31-get-pr-details-and-reviews-single-call)
- [Step 3.2: Get CI Check Status](#step-32-get-ci-check-status)
- [Step 3.3: Get Inline Review Comments (REST API)](#step-33-get-inline-review-comments-rest-api)
- [Step 3.4: Get Review Summaries](#step-34-get-review-summaries)
- [Step 3.5: Parse Automated Reviews](#step-35-parse-automated-reviews)
- [Step 3.6: Parse Human Reviews](#step-36-parse-human-reviews)

#### Step 3.1: Get PR Details and Reviews (Single Call)

```bash
BINARY="${NIGHTGAUGE_BIN:-}"
[ -n "$BINARY" ] && [ ! -x "$BINARY" ] && BINARY=""
[ -z "$BINARY" ] && BINARY=$(command -v nightgauge 2>/dev/null || echo "")
# Per-user shim (#2928, guard.sh 3a); on Darwin codesign follows its symlinks to the target.
NG_SHIM="$HOME/.nightgauge/bin/nightgauge"
[ -z "$BINARY" ] && [ -f "$NG_SHIM" ] && [ -x "$NG_SHIM" ] && { [ "$(uname -s)" != Darwin ] || \
  codesign --verify --strict '-R=anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists and certificate leaf[subject.OU] = "RZJPN7Y7BG"' "$NG_SHIM" >/dev/null 2>&1; } && BINARY="$NG_SHIM"
unset NG_SHIM
if [ -z "$BINARY" ] && [ "${NIGHTGAUGE_DEV_REPO_BIN:-}" = "1" ]; then
  for NG_ROOT in "$(git rev-parse --show-toplevel 2>/dev/null)" \
    "$(cd "$(git rev-parse --git-common-dir 2>/dev/null)/.." 2>/dev/null && pwd)"; do
    [ -x "$NG_ROOT/bin/nightgauge" ] || continue
    grep -qx 'module github.com/nightgauge/nightgauge' "$NG_ROOT/go.mod" 2>/dev/null || continue
    NG_ORIGIN="$(git -C "$NG_ROOT" config --get remote.origin.url 2>/dev/null)"
    case "${NG_ORIGIN%.git}" in
      git@github.com:nightgauge/nightgauge | https://github.com/nightgauge/nightgauge | \
        ssh://git@github.com/nightgauge/nightgauge) BINARY="$NG_ROOT/bin/nightgauge"; break ;;
    esac
  done
fi
[ -z "$BINARY" ] && [ -x "$HOME/go/bin/nightgauge" ] && BINARY="$HOME/go/bin/nightgauge"
[ -n "$BINARY" ] && export PATH="$(dirname "$BINARY"):$PATH"
PR_JSON=$("$BINARY" pr view "$PR_NUMBER" --json 2>/dev/null || echo '{}')
# Fields: number, title, state, mergeable, reviewStatus, url, headRef, baseRef, isDraft, labels

# Early exit if PR was merged out-of-band before we reached this stage.
# This prevents the skill from entering a CI wait loop on an already-merged PR.
PR_STATE_EARLY=$(printf '%s\n' "$PR_JSON" | jq -r '.state // "UNKNOWN"')
if [ "$PR_STATE_EARLY" = "MERGED" ]; then
  echo "PR #$PR_NUMBER was already merged (state=MERGED). Exiting cleanly."
  exit 0
fi
```

#### Step 3.2: Get CI Check Status

> **NEVER use the `gh` CLI's `pr checks --watch` mode directly.** That
> command blocks indefinitely when called on a PR that has been merged or
> closed. Always use `nightgauge ci wait <PR>` which has a bounded
> timeout and exits correctly when the PR is merged out-of-band (returns
> `state: "SUCCESS", mergedExternally: true`). See #3655.

```bash
# ONE bounded 90s chunk per Bash call (#187) — a 10-minute wait is SIGTERMed
# by the tool budget. Exit 2 = still pending: re-run this block in a NEW Bash
# call while the cumulative budget (NIGHTGAUGE_PR_CI_CHECK_TIMEOUT seconds,
# unset keeps the built-in budget) remains.
CI_RESULT=$("${NIGHTGAUGE_BIN:-nightgauge}" ci wait "$PR_NUMBER" --timeout-secs 90 --json 2>/dev/null) || true

# Re-check PR state after CI wait: the PR may have been merged out-of-band
# while we were waiting. If so, exit cleanly instead of looping.
CURRENT_STATE=$("${NIGHTGAUGE_BIN:-nightgauge}" pr view "$PR_NUMBER" --json 2>/dev/null | jq -r '.state // "UNKNOWN"')
if [ "$CURRENT_STATE" = "MERGED" ]; then
  echo "PR #$PR_NUMBER was merged (detected after CI wait). Exiting cleanly."
  exit 0
fi
```

#### Step 3.3: Get Inline Review Comments (REST API)

```bash
REPO="${NIGHTGAUGE_REPO:-$("${NIGHTGAUGE_BIN:-nightgauge}" git repo-slug)}"
: "${REPO:?set NIGHTGAUGE_REPO or run inside a clone with an origin remote}"
OWNER=$(echo "$REPO" | cut -d'/' -f1)
REPO_NAME=$(echo "$REPO" | cut -d'/' -f2)
INLINE_COMMENTS=$(curl -s \
  -H "Authorization: Bearer ${GITHUB_TOKEN}" \
  -H "Accept: application/vnd.github+json" \
  -H "X-GitHub-Api-Version: 2022-11-28" \
  "https://api.github.com/repos/${OWNER}/${REPO_NAME}/pulls/${PR_NUMBER}/comments" \
  2>/dev/null || echo "[]")
printf '%s\n' "$INLINE_COMMENTS" | jq -r '.[] | "**\(.user.login)** at \(.path):\(.line // ""):\n\(.body)\n---"'
```

#### Step 3.4: Get Review Summaries

```bash
REVIEW_SUMMARIES=$(curl -s \
  -H "Authorization: Bearer ${GITHUB_TOKEN}" \
  -H "Accept: application/vnd.github+json" \
  -H "X-GitHub-Api-Version: 2022-11-28" \
  "https://api.github.com/repos/${OWNER}/${REPO_NAME}/pulls/${PR_NUMBER}/reviews" \
  2>/dev/null || echo "[]")
printf '%s\n' "$REVIEW_SUMMARIES" | jq -r '.[] | "\(.user.login): \(.state)"'
```

#### Step 3.5: Parse Automated Reviews

Parse for: **Quality Score** (`Quality Score: X/10`), **Issue Counts**
(`X critical, Y major, Z minor`), **Approval Status** (`Approved`,
`Changes Requested`).

#### Step 3.6: Parse Human Reviews

Review states: `APPROVED` (ready), `CHANGES_REQUESTED` (must address),
`COMMENTED` (informational), `PENDING` (in progress).
