# Phase 7: Post-Merge Verification & Cleanup — Procedural Detail

This file holds the step-by-step procedure for Phase 7 (Post-Merge Verification
& Cleanup) of the `nightgauge-pr-merge` skill: post-merge build
verification, issue closure and board sync, epic completion, branch cleanup,
context-file handling, and outcome recording.

## Contents

- [Step 7.0: Post-Merge Build Verification](#step-70-post-merge-build-verification)
- [Step 7.1–7.2: Post-Merge Label, Board, and Closure](#step-7172-post-merge-label-board-and-closure)
- [Step 7.3: Check Epic Completion & Create Epic PR](#step-73-check-epic-completion--create-epic-pr)
- [Step 7.4: Delete Feature Branch](#step-74-delete-feature-branch)
- [Step 7.5: Final State](#step-75-final-state)
- [Step 7.6: Context File Cleanup](#step-76-context-file-cleanup)
- [Step 7.7: Record Outcome to Complexity Model](#step-77-record-outcome-to-complexity-model)

#### Step 7.0: Post-Merge Build Verification

**Epic branch awareness**: After merge, detect the actual merge target to
checkout the correct branch for build verification.

```bash
# Detect actual merge target
MERGED_INTO=$("${NIGHTGAUGE_BIN:-nightgauge}" pr view "$PR_NUMBER" --json 2>/dev/null | jq -r '.baseRef // empty')
MERGED_INTO="${MERGED_INTO:-${BASE_BRANCH:-main}}"

# The origin ref is authoritative. Do not checkout a same-named local branch:
# in a multi-remote repository it may track a private/different remote, and in
# a worktree it may already be checked out elsewhere. A detached origin tip is
# safe and sufficient for post-merge verification.
git fetch origin "$MERGED_INTO"
git rev-parse --verify "origin/$MERGED_INTO^{commit}" >/dev/null || {
  echo "ERROR: origin/$MERGED_INTO does not resolve to a commit" >&2
  exit 1
}
git checkout --detach "origin/$MERGED_INTO"

echo "Running post-merge build verification..."
if ! npm run build; then
  POST_MERGE_BUILD_FAILED=true
fi

# NOTE: If running tests post-merge, use `npx -w <workspace> vitest run`
# (not `npm run test`) to avoid vitest hanging in watch mode.
```

If `POST_MERGE_BUILD_FAILED=true`, warn prominently in Phase 8 summary.

#### Step 7.1–7.2: Post-Merge Label, Board, and Closure

**DETERMINISTIC**: Issue close and project board sync via Go binary — no manual label or
board sync needed.

```bash
REPO="${NIGHTGAUGE_REPO:-$("${NIGHTGAUGE_BIN:-nightgauge}" git repo-slug)}"
: "${REPO:?set NIGHTGAUGE_REPO or run inside a clone with an origin remote}"
ISSUE_NUMBER="${NIGHTGAUGE_ISSUE_NUMBER:-$(git branch --show-current | sed -n 's#^[^/]*/\([0-9]*\)-.*#\1#p')}"
: "${ISSUE_NUMBER:?set NIGHTGAUGE_ISSUE_NUMBER or check out the issue branch}"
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
ISSUE_CLOSED=false
ISSUE_KEPT_OPEN=false
# Each block runs in a fresh shell, so PR_NUMBER is derived here: the
# environment, then pr-{N}.json, then the branch's (merged) PR (#2840).
PR_NUMBER="${PR_NUMBER:-}"
if [ -z "$PR_NUMBER" ] && [ -n "$BINARY" ]; then
  PR_NUMBER=$(jq -r '.pr_number // empty' \
    "$("$BINARY" layout path pipeline "pr-${ISSUE_NUMBER}.json" 2>/dev/null)" 2>/dev/null || echo "")
  case "$PR_NUMBER" in '' | *[!0-9]*) PR_NUMBER="" ;; esac
  if [ -z "$PR_NUMBER" ]; then
    PR_NUMBER=$("$BINARY" pr view --json 2>/dev/null | jq -r '.number // empty' 2>/dev/null || echo "")
  fi
fi
case "$PR_NUMBER" in '' | *[!0-9]*) PR_NUMBER="" ;; esac
if [ -n "$BINARY" ]; then
  # --pr makes the binary read the merged PR's body: a `Refs #N` PR delivered
  # only part of the issue, so it stays open and the post-merge hook returns it
  # to Ready (#2674). Without a PR number the close runs as before.
  CLOSE_RESULT=$("$BINARY" issue close "$ISSUE_NUMBER" \
    --owner "$(echo "$REPO" | cut -d'/' -f1)" \
    --repo "$(echo "$REPO" | cut -d'/' -f2)" \
    ${PR_NUMBER:+--pr "$PR_NUMBER"} \
    --json 2>/dev/null || echo '{}')
  CLOSE_STATUS=$(printf '%s\n' "$CLOSE_RESULT" | jq -r '.result // empty' 2>/dev/null || echo "")
  if [ "$CLOSE_STATUS" = "closed" ]; then
    ISSUE_CLOSED=true
    echo "Issue #$ISSUE_NUMBER closed."
  elif [ "$CLOSE_STATUS" = "skipped" ]; then
    # Not a failure: ISSUE_CLOSED stays false, so the verification and its
    # "was not closed after merge" exit below do not run.
    ISSUE_KEPT_OPEN=true
    echo "Issue #$ISSUE_NUMBER left open: PR #$PR_NUMBER says Refs, not a closing keyword ($(printf '%s\n' "$CLOSE_RESULT" | jq -r '.reason // empty')). The post-merge hook returns it to Ready."
  else
    echo "WARNING: Could not close issue #$ISSUE_NUMBER via Go binary (result: ${CLOSE_STATUS:-empty})" >&2
  fi
else
  echo "WARNING: nightgauge binary not found — issue #$ISSUE_NUMBER was not closed automatically." >&2
fi
echo "issue_closed: $ISSUE_CLOSED issue_kept_open: $ISSUE_KEPT_OPEN"

# Step 7.2.1.5: Verify issue is actually CLOSED (GitHub API eventual consistency)
CLOSE_VERIFIED=false
if [ "$ISSUE_CLOSED" = "true" ]; then
  echo "Verifying issue #$ISSUE_NUMBER is closed..."

  ISSUE_STATE=$("${NIGHTGAUGE_BIN:-nightgauge}" forge issue view "$ISSUE_NUMBER" --repo "$REPO" --json 2>/dev/null | jq -r '.state // "ERROR"')

  if [ "$ISSUE_STATE" = "CLOSED" ]; then
    CLOSE_VERIFIED=true
    echo "Issue #$ISSUE_NUMBER verified CLOSED"
  else
    echo "Issue state is $ISSUE_STATE (not CLOSED yet), retrying in 5s..."
    sleep 5

    ISSUE_STATE=$("${NIGHTGAUGE_BIN:-nightgauge}" forge issue view "$ISSUE_NUMBER" --repo "$REPO" --json 2>/dev/null | jq -r '.state // "ERROR"')
    if [ "$ISSUE_STATE" = "CLOSED" ]; then
      CLOSE_VERIFIED=true
      echo "Issue #$ISSUE_NUMBER verified CLOSED (after retry)"
    else
      echo "Issue #$ISSUE_NUMBER still not CLOSED after retry (state: $ISSUE_STATE)" >&2
    fi
  fi
fi

# Fail if close was called but could not be verified within 10s window
if [ "$ISSUE_CLOSED" = "true" ] && [ "$CLOSE_VERIFIED" = "false" ]; then
  echo "ERROR: Issue #$ISSUE_NUMBER was not closed after merge — run: nightgauge forge issue close $ISSUE_NUMBER --reason completed" >&2
  exit 1
fi

# The post-merge hook is NOT invoked here.
#
# It used to be, and the invocation could not be made correct where it stood
# (#1019). This block runs inside the run's git worktree, which post-merge
# cleanup removes moments later, so any survival record it seeded would be
# written and then deleted. It also had two dead flags nobody noticed: it never
# passed --pr, so hooks.EvaluatePostMerge never fetched the merge SHA and the
# capture was gated off anyway; and PM_PROJECT read $MERGE_CONTEXT_FILE ~90
# lines BEFORE that variable is assigned, so --project was always literally 0
# and the board-Done sync it looked like it performed never ran once.
#
# There is now exactly one hook caller per merge path:
#   extension    -> HeadlessOrchestrator.invokePostMergeHook (launch-rooted)
#   Go scheduler -> its own in-process epic check + survival seeding
#   hand merge   -> the operator's `nightgauge hook post-merge` (AGENTS.md)
#
# The epic auto-close banner this block printed is carried by the hook's own
# JSON, which the orchestrator logs.

# Steps 7.2.5 and 7.2.6 are skipped when git tracks the knowledge base: their
# writes would leave a checkout dirty (#4401). The run's checkout and the main
# one can answer differently, so either opt-in skips. An error means "default".
KB_TRACKED=false
if [ -n "$BINARY" ]; then
  for KB_CHECKOUT in "$PWD" \
    "$(cd "$(git rev-parse --git-common-dir 2>/dev/null)/.." 2>/dev/null && pwd)"; do
    [ -n "$KB_CHECKOUT" ] || continue
    KB_ANSWER=$("$BINARY" knowledge tracked --workdir "$KB_CHECKOUT" 2>/dev/null | jq -r '.tracked' 2>/dev/null || true)
    if [ "$KB_ANSWER" = "true" ]; then
      KB_TRACKED=true
      break
    elif [ "$KB_ANSWER" != "false" ]; then
      echo "WARNING: could not tell whether git tracks the knowledge base in $KB_CHECKOUT; assuming it does not" >&2
    fi
  done
fi

# Step 7.2.5: Prune empty knowledge directories (post-merge, non-blocking)
CONFIG_PRUNE_ON_MERGE=$(yq -r '.knowledge.auto_prune_on_merge // true' .nightgauge/config.yaml 2>/dev/null || echo "true")
if [ "$CONFIG_PRUNE_ON_MERGE" = "true" ] && [ -n "$BINARY" ] && [ "$ISSUE_CLOSED" = "true" ]; then
  if [ "$KB_TRACKED" = "true" ]; then
    echo "Skipping knowledge prune: git tracks the knowledge base in this repository."
  else
    echo "Pruning empty knowledge directories for issue #$ISSUE_NUMBER..."
    PRUNE_RESULT=$("$BINARY" knowledge prune-empty --issue "$ISSUE_NUMBER" --json 2>/dev/null || echo '{"pruned":[]}')
    PRUNED_COUNT=$(printf '%s\n' "$PRUNE_RESULT" | jq -r '.pruned | length' 2>/dev/null || echo "0")
    if [ "$PRUNED_COUNT" -gt 0 ]; then
      echo "Pruned $PRUNED_COUNT knowledge director(ies) with boilerplate-only content:"
      printf '%s\n' "$PRUNE_RESULT" | jq -r '.pruned[]' | while read -r dir; do
        echo "  - $dir"
      done
    else
      echo "No boilerplate-only knowledge directories found for issue #$ISSUE_NUMBER."
    fi
  fi
fi

# Step 7.2.6: Regenerate knowledge README.md index (post-merge, non-blocking)
# Gated by knowledge.auto_index (default: true). Only runs when knowledge files
# were touched by the merge, and never where git tracks the knowledge base.
CONFIG_AUTO_INDEX=$(yq -r '.knowledge.auto_index // true' .nightgauge/config.yaml 2>/dev/null || echo "true")
KNOWLEDGE_DIR=".nightgauge/knowledge"
if [ "$CONFIG_AUTO_INDEX" = "true" ] && [ -d "$KNOWLEDGE_DIR" ]; then
  # Check whether this merge touched any knowledge files
  KNOWLEDGE_FILES_CHANGED=$(git diff --name-only HEAD~1 HEAD 2>/dev/null | grep "^\.nightgauge/knowledge/" || true)
  if [ "$KB_TRACKED" = "true" ]; then
    echo "Skipping knowledge index: git tracks the knowledge base in this repository. Refresh it by hand with: nightgauge knowledge index"
  elif [ -n "$KNOWLEDGE_FILES_CHANGED" ]; then
    echo "Regenerating knowledge index (.nightgauge/knowledge/index.md)..."
    if [ -n "$BINARY" ]; then
      REGEN_RESULT=$("$BINARY" knowledge regenerate-index --json 2>/dev/null || echo '{"ok":false,"error":"binary command not available"}')
      REGEN_OK=$(printf '%s\n' "$REGEN_RESULT" | jq -r '.ok // false' 2>/dev/null || echo "false")
      if [ "$REGEN_OK" = "true" ]; then
        ENTRY_COUNT=$(printf '%s\n' "$REGEN_RESULT" | jq -r '.total_entries // "?"' 2>/dev/null || echo "?")
        echo "Knowledge index regenerated: $ENTRY_COUNT entries"
        # Commit the regenerated navigation files if they changed. index.md
        # and log.md are the OKF bundle's entry points; README.md is listed
        # only to stage the removal of one a previous binary left behind.
        for NAV_FILE in "$KNOWLEDGE_DIR/index.md" "$KNOWLEDGE_DIR/log.md" "$KNOWLEDGE_DIR/README.md"; do
          if ! git diff --quiet "$NAV_FILE" 2>/dev/null; then
            git add "$NAV_FILE" 2>/dev/null || true
          fi
        done
        if ! git diff --cached --quiet 2>/dev/null; then
          git commit -m "chore: regenerate knowledge index [skip ci]" --no-verify 2>/dev/null || true
          echo "Knowledge index committed."
        fi
      else
        echo "WARNING: knowledge regenerate-index failed: $(printf '%s\n' "$REGEN_RESULT" | jq -r '.error // "unknown"')" >&2
      fi
    else
      echo "WARNING: nightgauge binary not found — skipping knowledge index regeneration" >&2
    fi
  else
    echo "No knowledge files changed — skipping index regeneration."
  fi
fi

# Write issue_closed and issue_closed_verified to pr-{N}.json for pipeline history
MERGE_CONTEXT_FILE="$("${NIGHTGAUGE_BIN:-nightgauge}" layout path pipeline pr-${ISSUE_NUMBER}.json)"
if [ -f "$MERGE_CONTEXT_FILE" ]; then
  TMP_FILE=$(mktemp)
  if jq --argjson issue_closed "$ISSUE_CLOSED" \
       --argjson issue_closed_verified "$CLOSE_VERIFIED" \
    '.issue_closed = $issue_closed | .issue_closed_verified = $issue_closed_verified' \
    "$MERGE_CONTEXT_FILE" > "$TMP_FILE" 2>/dev/null &&
    "${NIGHTGAUGE_BIN:-nightgauge}" layout write pipeline "pr-${ISSUE_NUMBER}.json" --from "$TMP_FILE" >/dev/null; then
    rm -f "$TMP_FILE"
  else
    rm -f "$TMP_FILE"
    echo "WARNING: Failed to write issue_closed/issue_closed_verified to $MERGE_CONTEXT_FILE" >&2
  fi
fi
```

#### Step 7.3: Check Epic Completion & Create Epic PR

**DETERMINISTIC**: Epic completion is handled entirely by the Go binary. When
the Go scheduler detects all sub-issues are closed (via
`checkEpicCompletion`), it automatically: (1) creates the epic PR, (2) merges it
(MERGE strategy to preserve commit history), and (3) deletes the epic branch on
local and remote.

This happens in the `OnEpicComplete` callback — no shell scripts needed. The
skill only needs to confirm the flow ran by checking the CLI:

```bash
if printf '%s\n' "$MERGED_INTO" | grep -q "^epic/"; then
  echo "Merged into epic branch: $MERGED_INTO"
  EPIC_FROM_BRANCH=$(printf '%s\n' "$MERGED_INTO" | grep -oE '[0-9]+' | head -1)

  # Deterministic completion check via Go binary CLI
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

  if [ -n "$BINARY" ]; then
    EPIC_RESULT=$("$BINARY" epic check-completion "$EPIC_FROM_BRANCH" --json 2>/dev/null) || true
  fi

  EPIC_COMPLETE=$(printf '%s\n' "$EPIC_RESULT" | jq -r '.complete // false')
  if [ "$EPIC_COMPLETE" = "true" ]; then
    EPIC_TITLE=$(printf '%s\n' "$EPIC_RESULT" | jq -r '.title // ""')
    echo "All sub-issues complete for epic #$(printf '%s\n' "$EPIC_RESULT" | jq -r '.epicNumber')! ($EPIC_TITLE)"
    echo "Go OnEpicComplete callback will auto-create PR, merge, and cleanup branches."
  else
    CLOSED=$(printf '%s\n' "$EPIC_RESULT" | jq -r '.closed // "?"')
    TOTAL=$(printf '%s\n' "$EPIC_RESULT" | jq -r '.total // "?"')
    echo "Epic #$EPIC_FROM_BRANCH: $CLOSED/$TOTAL sub-issues complete"
  fi
fi
```

#### Step 7.4: Delete Feature Branch

Unless `--no-cleanup` flag is set. When merged into an epic branch, return to
the epic branch (not main):

```bash
# NOTE: Already on the correct base branch from Step 7.0 checkout, so the
# feature branch comes from the pickup context, not from HEAD.
ISSUE_NUMBER="${NIGHTGAUGE_ISSUE_NUMBER:-$(git branch --show-current | sed -n 's#^[^/]*/\([0-9]*\)-.*#\1#p')}"
: "${ISSUE_NUMBER:?set NIGHTGAUGE_ISSUE_NUMBER or check out the issue branch}"
BRANCH=$(jq -r '.branch // empty' "$("${NIGHTGAUGE_BIN:-nightgauge}" layout path pipeline issue-${ISSUE_NUMBER}.json)")
: "${BRANCH:?no branch recorded in issue-${ISSUE_NUMBER}.json (in the directory from: nightgauge layout path pipeline)}"
# Branch cleanup (local + remote + prune)
git fetch --prune
git branch -d "$BRANCH" 2>/dev/null || git branch -D "$BRANCH" 2>/dev/null || true
git push origin --delete "$BRANCH" 2>/dev/null || true
```

#### Step 7.5: Final State

Already on the correct branch (`$MERGED_INTO` or `${BASE_BRANCH:-main}`) from
Step 7.0. No additional checkout needed.

#### Step 7.6: Context File Cleanup

**Skip this step.** Context file cleanup is handled automatically by the
HeadlessOrchestrator during the `pipeline-finish` stage, AFTER outcome recording
reads the context files for the complexity model feedback loop. Do NOT run
`cleanup-context-files.sh` here — running it during pr-merge deletes
`pr-{N}.json` and `issue-{N}.json` before outcome recording can read them,
causing 0-line garbage data in the complexity model.

**Plan artifact cleanup:** For single-issue PRs, plan artifacts
(`{N}-*.md` in the clone's plans directory) are cleaned up automatically by the
HeadlessOrchestrator during `pipeline-finish`.

#### Step 7.7: Record Outcome to Complexity Model

After a successful merge, record the execution outcome to the complexity model
for continuous calibration. This step is **non-critical** — failures are logged
as warnings and do not block the pipeline.

```bash
ISSUE_NUMBER="${NIGHTGAUGE_ISSUE_NUMBER:-$(git branch --show-current | sed -n 's#^[^/]*/\([0-9]*\)-.*#\1#p')}"
: "${ISSUE_NUMBER:?set NIGHTGAUGE_ISSUE_NUMBER or check out the issue branch}"
# Read context files (all guaranteed available at this phase)
ISSUE_NUMBER=$(jq -r '.issue_number' "$("${NIGHTGAUGE_BIN:-nightgauge}" layout path pipeline issue-${ISSUE_NUMBER}.json)" 2>/dev/null || echo "$ISSUE_NUMBER")
PR_NUMBER=$(jq -r '.pr_number' "$("${NIGHTGAUGE_BIN:-nightgauge}" layout path pipeline pr-${ISSUE_NUMBER}.json)" 2>/dev/null || echo "$PR_NUMBER")
MODEL_USED=$(jq -r '.quality_checks.model_used // "claude-sonnet-4-6"' "$("${NIGHTGAUGE_BIN:-nightgauge}" layout path pipeline dev-${ISSUE_NUMBER}.json)" 2>/dev/null || echo "claude-sonnet-4-6")
PREDICTED_SIZE=$(jq -r '.complexity.label // "M"' "$("${NIGHTGAUGE_BIN:-nightgauge}" layout path pipeline issue-${ISSUE_NUMBER}.json)" 2>/dev/null || echo "M")
ISSUE_TYPE=$(jq -r '.issue_type // "feature"' "$("${NIGHTGAUGE_BIN:-nightgauge}" layout path pipeline issue-${ISSUE_NUMBER}.json)" 2>/dev/null | tr '[:upper:]' '[:lower:]' | sed 's/ /_/g' || echo "feature")

# Get actual lines changed via Go binary (additions/deletions fields added in #2668)
ACTUAL_LINES=0
if [ -n "$PR_NUMBER" ] && [ -n "$BINARY" ]; then
  PR_STATS=$("$BINARY" pr view "$PR_NUMBER" --json 2>/dev/null || echo "")
  if [ -n "$PR_STATS" ]; then
    ADDITIONS=$(printf '%s\n' "$PR_STATS" | jq -r '.additions // 0')
    DELETIONS=$(printf '%s\n' "$PR_STATS" | jq -r '.deletions // 0')
    ACTUAL_LINES=$((ADDITIONS + DELETIONS))
  fi
fi

# Record outcome via Go binary (non-critical — errors do not block merge)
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

if [ -n "$BINARY" ] && [ -n "$ISSUE_NUMBER" ] && [ -n "$PR_NUMBER" ]; then
  OUTCOME_RESULT=$("$BINARY" outcome record \
    --issue "$ISSUE_NUMBER" \
    --pr "$PR_NUMBER" \
    --model "$MODEL_USED" \
    --predicted-size "$PREDICTED_SIZE" \
    --actual-lines "$ACTUAL_LINES" \
    --type "$ISSUE_TYPE" 2>/dev/null || echo '{"error":"outcome record command failed"}')

  RECORDED=$(printf '%s\n' "$OUTCOME_RESULT" | jq -r '.recorded // false' 2>/dev/null || echo "false")
  SKIPPED=$(printf '%s\n' "$OUTCOME_RESULT" | jq -r '.skipped // false' 2>/dev/null || echo "false")
  OUTCOME_ERROR=$(printf '%s\n' "$OUTCOME_RESULT" | jq -r '.error // empty' 2>/dev/null || echo "")

  if [ "$RECORDED" = "true" ]; then
    echo "Complexity model updated: issue #$ISSUE_NUMBER recorded ($ACTUAL_LINES lines, predicted $PREDICTED_SIZE)"
  elif [ "$SKIPPED" = "true" ]; then
    echo "Complexity model: outcome already recorded for issue #$ISSUE_NUMBER (idempotency skip)"
  elif [ -n "$OUTCOME_ERROR" ]; then
    echo "WARNING: Outcome recording failed (non-blocking): $OUTCOME_ERROR"
  fi
else
  echo "WARNING: Outcome recording skipped — nightgauge binary not found or missing context"
fi
```

**HeadlessOrchestrator backup path**: When the pipeline runs via
`HeadlessOrchestrator`, `PipelineStateService.recordExecutionOutcome()` also
fires after pipeline completion. The Go binary's idempotency check (by
`issue_number`) prevents double-recording.
