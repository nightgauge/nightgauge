#!/usr/bin/env bash
# automation-trigger.sh — Detect matching automation triggers and dispatch actions.
#
# Usage: automation-trigger.sh <issue-number> <new-status> [previous-status]
#
# Reads automations.triggers from the config nightgauge materialized from
# origin/<default> (NIGHTGAUGE_AUTOMATION_CONFIG), or from this script's
# repo's .nightgauge/config.yaml on a manual run, matches the
# new status against trigger conditions, expands template variables, and
# calls automation-dispatch.sh for each matched action.
#
# Exit codes:
#   0 — Matched triggers dispatched, or no trigger matched
#   1 — An action failed
#   2 — Config error (missing file, parse error)
#   3 — Template expansion error
#
# @see Issue #137 — Workflow Automation Triggers
# @see docs/AUTOMATIONS.md — Configuration reference
set -euo pipefail

# ---------------------------------------------------------------------------
# Arguments
# ---------------------------------------------------------------------------
ISSUE_NUMBER="${1:?Usage: automation-trigger.sh <issue-number> <new-status> [previous-status]}"
NEW_STATUS="${2:?Usage: automation-trigger.sh <issue-number> <new-status> [previous-status]}"
PREV_STATUS="${3:-}"

# Validate issue number is numeric
if [[ ! "$ISSUE_NUMBER" =~ ^[0-9]+$ ]]; then
  echo "ERROR: issue-number must be numeric, got: $ISSUE_NUMBER" >&2
  exit 2
fi

# Validate status arguments contain only safe characters
if [[ ! "$NEW_STATUS" =~ ^[a-zA-Z0-9:_\ -]+$ ]]; then
  echo "ERROR: new-status contains invalid characters: $NEW_STATUS" >&2
  exit 2
fi
if [ -n "$PREV_STATUS" ] && [[ ! "$PREV_STATUS" =~ ^[a-zA-Z0-9:_\ -]+$ ]]; then
  echo "ERROR: previous-status contains invalid characters: $PREV_STATUS" >&2
  exit 2
fi

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
# nightgauge project sync-status runs a copy materialized from the default
# branch (#3966) and names the checkout; a manual run uses this script's repo.
REPO_ROOT="${NIGHTGAUGE_AUTOMATION_REPO_ROOT:-$(cd "${SCRIPT_DIR}/.." && pwd)}"

# ---------------------------------------------------------------------------
# Resolve config path. nightgauge passes the config materialized from the same
# origin/<default> commit as this script (#3965) and the working tree's copy is
# never read. A manual run without it reads this script's repo, for debugging.
# ---------------------------------------------------------------------------
if [ -n "${NIGHTGAUGE_AUTOMATION_CONFIG:-}" ]; then
  CONFIG_FILE="$NIGHTGAUGE_AUTOMATION_CONFIG"
  if [ ! -f "$CONFIG_FILE" ]; then
    echo "ERROR: NIGHTGAUGE_AUTOMATION_CONFIG does not name a file: $CONFIG_FILE" >&2
    exit 2
  fi
else
  CONFIG_FILE="${REPO_ROOT}/.nightgauge/config.yaml"
  if [ ! -f "$CONFIG_FILE" ]; then
    echo "ERROR: No config file found at .nightgauge/config.yaml" >&2
    exit 2
  fi
fi

# ---------------------------------------------------------------------------
# Check dependencies
# ---------------------------------------------------------------------------
for cmd in yq jq; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "ERROR: Required command '$cmd' not found in PATH" >&2
    exit 2
  fi
done

# ---------------------------------------------------------------------------
# Check master switch
# ---------------------------------------------------------------------------
AUTOMATIONS_ENABLED=$(yq -r '.automations.enabled // true' "$CONFIG_FILE")
if [ "${NIGHTGAUGE_AUTOMATIONS_ENABLED:-}" = "false" ]; then
  AUTOMATIONS_ENABLED="false"
fi
if [ "$AUTOMATIONS_ENABLED" = "false" ]; then
  echo "Automations disabled — skipping"
  exit 0
fi

# ---------------------------------------------------------------------------
# Dry-run mode
# ---------------------------------------------------------------------------
DRY_RUN=$(yq -r '.automations.dry_run // false' "$CONFIG_FILE")
if [ "${NIGHTGAUGE_AUTOMATIONS_DRY_RUN:-}" = "true" ]; then
  DRY_RUN="true"
fi
export AUTOMATION_DRY_RUN="$DRY_RUN"

# ---------------------------------------------------------------------------
# Log file
# ---------------------------------------------------------------------------
# automation.log in the clone's logs directory (ADR-024 § 7); per-clone data
# has no location override.
if ! AUTOMATION_LOG_FILE=$("${NIGHTGAUGE_BIN:-nightgauge}" layout --workdir "$REPO_ROOT" \
  path logs automation.log); then
  echo "ERROR: cannot resolve the logs directory with '${NIGHTGAUGE_BIN:-nightgauge} layout path logs'" >&2
  exit 2
fi
export AUTOMATION_LOG_FILE
mkdir -p "$(dirname "$AUTOMATION_LOG_FILE")"

# ---------------------------------------------------------------------------
# Fetch issue metadata for template expansion
# ---------------------------------------------------------------------------
ISSUE_TITLE=""
ISSUE_URL=""
ISSUE_LABELS=""
ISSUE_ASSIGNEE=""
REPO_OWNER=$(yq -r '.owner // ""' "$CONFIG_FILE")
REPO_NAME=$(yq -r '.repo // ""' "$CONFIG_FILE")

if command -v gh >/dev/null 2>&1; then
  ISSUE_JSON=$(gh issue view "$ISSUE_NUMBER" --json title,url,labels,assignees 2>/dev/null || echo "{}")
  ISSUE_TITLE=$(echo "$ISSUE_JSON" | jq -r '.title // ""' 2>/dev/null || echo "")
  ISSUE_URL=$(echo "$ISSUE_JSON" | jq -r '.url // ""' 2>/dev/null || echo "")
  ISSUE_LABELS=$(echo "$ISSUE_JSON" | jq -r '[.labels[]?.name] | join(",")' 2>/dev/null || echo "")
  ISSUE_ASSIGNEE=$(echo "$ISSUE_JSON" | jq -r '[.assignees[]?.login] | first // ""' 2>/dev/null || echo "")
fi

# ---------------------------------------------------------------------------
# Template expansion function
# Expands {{placeholders}} inside the string VALUES of the parsed action JSON,
# never in its text: each value (issue title, labels, ...) is passed to jq with
# --arg and inserted as string content, so it cannot add, remove or rewrite a
# key. Expansion is a single pass, so a value containing "{{issue.url}}" is
# inserted literally rather than expanded again. Unknown placeholders are left
# as written. Returns non-zero when jq fails; the caller exits 3.
# TEMPLATE_VARS is built once per run, so every action shares one timestamp.
# ---------------------------------------------------------------------------
TEMPLATE_VARS=$(jq -nc \
  --arg number "$ISSUE_NUMBER" \
  --arg title "$ISSUE_TITLE" \
  --arg url "$ISSUE_URL" \
  --arg labels "$ISSUE_LABELS" \
  --arg assignee "$ISSUE_ASSIGNEE" \
  --arg new "$NEW_STATUS" \
  --arg prev "$PREV_STATUS" \
  --arg owner "$REPO_OWNER" \
  --arg name "$REPO_NAME" \
  --arg timestamp "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  '{"issue.number": $number, "issue.title": $title, "issue.url": $url,
    "issue.labels": $labels, "issue.assignee": $assignee,
    "status.current": $new, "status.new": $new,
    "status.previous": $prev, "status.old": $prev,
    "repo.owner": $owner, "repo.name": $name, "timestamp": $timestamp}') || {
  echo "ERROR: template expansion failed building variables" >&2
  exit 3
}

expand_template() {
  # shellcheck disable=SC2016 # jq program, not shell expansion
  printf '%s' "$1" | jq -c --argjson vars "$TEMPLATE_VARS" '
    walk(if type == "string"
      then gsub("\\{\\{(?<k>[a-z_.]+)\\}\\}"; $vars[.k] // "{{\(.k)}}")
      else . end)'
}

# ---------------------------------------------------------------------------
# Match triggers
# ---------------------------------------------------------------------------
TRIGGER_COUNT=$(yq -r '(.automations.triggers // []) | length' "$CONFIG_FILE")
MATCHED=0
FAILED=0

for ((i = 0; i < TRIGGER_COUNT; i++)); do
  TRIGGER_STATUS=$(yq -r ".automations.triggers[$i].trigger // \"\"" "$CONFIG_FILE")
  TRIGGER_FROM=$(yq -r ".automations.triggers[$i].from // \"\"" "$CONFIG_FILE")
  TRIGGER_NAME=$(yq -r ".automations.triggers[$i].name // \"trigger-$i\"" "$CONFIG_FILE")

  # Check trigger match
  if [ "$TRIGGER_STATUS" != "$NEW_STATUS" ]; then
    continue
  fi

  # Check transition filter (from field)
  if [ -n "$TRIGGER_FROM" ] && [ "$TRIGGER_FROM" != "null" ]; then
    if [ "$TRIGGER_FROM" != "$PREV_STATUS" ]; then
      continue
    fi
  fi

  echo "Matched trigger: $TRIGGER_NAME (status=$TRIGGER_STATUS)"
  MATCHED=$((MATCHED + 1))

  # Dispatch each action
  ACTION_COUNT=$(yq -r ".automations.triggers[$i].actions | length // 0" "$CONFIG_FILE")
  for ((j = 0; j < ACTION_COUNT; j++)); do
    ACTION_TYPE=$(yq -r ".automations.triggers[$i].actions[$j].type // \"\"" "$CONFIG_FILE")
    ACTION_JSON=$(yq -o=json ".automations.triggers[$i].actions[$j]" "$CONFIG_FILE")

    # Expand templates in the action JSON
    if ! EXPANDED_JSON=$(expand_template "$ACTION_JSON"); then
      echo "ERROR: template expansion failed for action $ACTION_TYPE" >&2
      exit 3
    fi

    echo "  Dispatching action: $ACTION_TYPE"
    if ! "${SCRIPT_DIR}/automation-dispatch.sh" \
      "$ISSUE_NUMBER" \
      "$TRIGGER_NAME" \
      "$ACTION_TYPE" \
      "$EXPANDED_JSON"; then
        echo "  WARNING: Action $ACTION_TYPE failed" >&2
        FAILED=$((FAILED + 1))
    fi
  done
done

if [ "$MATCHED" -eq 0 ]; then
  echo "No matching triggers for status '$NEW_STATUS'"
  exit 0
fi

if [ "$FAILED" -gt 0 ]; then
  echo "Automation complete: $MATCHED trigger(s) matched, $FAILED action(s) failed"
  exit 1
fi

echo "Automation complete: $MATCHED trigger(s) matched"
exit 0
