#!/usr/bin/env bash
# run-script.sh — Execute a custom script from the repository.
#
# Usage: run-script.sh <issue-number> <action-json>
#
# Security:
#   - Script path must be relative (no absolute paths)
#   - Path traversal (..) is rejected
#   - Script must exist within the repository
#   - Script must be executable
#   - Run by nightgauge (NIGHTGAUGE_AUTOMATION_REF set), the script is read
#     from that origin/<default> commit, never from the working tree (#3965)
#
# @see Issue #137 — Workflow Automation Triggers
# @see docs/AUTOMATIONS.md — run_script action type
set -euo pipefail

ISSUE_NUMBER="${1:?Missing issue-number}"
ACTION_JSON="${2:?Missing action-json}"

SCRIPT_PATH=$(echo "$ACTION_JSON" | jq -r '.script // ""')
ARGS_JSON=$(echo "$ACTION_JSON" | jq -r '.args // []')

if [ -z "$SCRIPT_PATH" ]; then
  echo "ERROR: run_script action requires script field" >&2
  exit 1
fi

# Security: reject absolute paths
if [[ "$SCRIPT_PATH" == /* ]]; then
  echo "ERROR: Absolute paths not allowed — use relative path from repo root" >&2
  exit 1
fi

# Security: reject path traversal (match .. as a path component)
if [[ "$SCRIPT_PATH" =~ (^|/)\.\.(/|$) ]]; then
  echo "ERROR: Path traversal (..) not allowed in script path" >&2
  exit 1
fi

# Resolve from repo root — fail hard if not in a git repo
REPO_ROOT="${NIGHTGAUGE_AUTOMATION_REPO_ROOT:-$(git rev-parse --show-toplevel 2>/dev/null)}" || true
if [ -z "$REPO_ROOT" ]; then
  echo "ERROR: Not in a git repository — cannot resolve script path" >&2
  exit 1
fi

if [ -n "${NIGHTGAUGE_AUTOMATION_REF:-}" ]; then
  # nightgauge names the origin/<default> commit the config came from (#3965):
  # the target is read from that commit, never from the working tree, so a
  # branch cannot run its own code with the operator's credentials. It must be
  # an executable regular file there; there is no working-tree fallback.
  if [[ ! "$NIGHTGAUGE_AUTOMATION_REF" =~ ^[0-9a-f]{40}([0-9a-f]{24})?$ ]]; then
    echo "ERROR: NIGHTGAUGE_AUTOMATION_REF is not a commit id" >&2
    exit 1
  fi
  ENTRY="$(git -C "$REPO_ROOT" ls-tree "$NIGHTGAUGE_AUTOMATION_REF" -- "$SCRIPT_PATH")" || {
    echo "ERROR: cannot read $SCRIPT_PATH from the default branch" >&2
    exit 1
  }
  read -r ENTRY_MODE ENTRY_TYPE ENTRY_OID ENTRY_PATH <<<"$ENTRY" || true
  if [ -z "$ENTRY" ] || [ "${ENTRY_PATH:-}" != "$SCRIPT_PATH" ]; then
    echo "ERROR: Script not found on the default branch: $SCRIPT_PATH" \
      "(run_script targets run only once merged)" >&2
    exit 1
  fi
  if [ "$ENTRY_TYPE" != "blob" ] || [ "$ENTRY_MODE" != "100755" ]; then
    echo "ERROR: Script is not an executable regular file on the default branch:" \
      "$SCRIPT_PATH (mode $ENTRY_MODE $ENTRY_TYPE)" >&2
    exit 1
  fi
  TARGET_DIR="$(mktemp -d)"
  trap 'rm -rf "$TARGET_DIR"' EXIT
  FULL_PATH="${TARGET_DIR}/$(basename "$SCRIPT_PATH")"
  git -C "$REPO_ROOT" cat-file blob "$ENTRY_OID" >"$FULL_PATH" || {
    echo "ERROR: cannot read $SCRIPT_PATH from the default branch" >&2
    exit 1
  }
  chmod 700 "$FULL_PATH"
else
  # Manual run: the working tree's copy, kept for local debugging.
  FULL_PATH="${REPO_ROOT}/${SCRIPT_PATH}"

  # Security: verify canonical path is within the repo root
  CANONICAL_PATH="$(cd "$(dirname "$FULL_PATH")" 2>/dev/null && pwd)/$(basename "$FULL_PATH")" || {
    echo "ERROR: Script path does not resolve to a valid directory: $SCRIPT_PATH" >&2
    exit 1
  }
  case "$CANONICAL_PATH" in
    "${REPO_ROOT}/"*) ;; # OK — within repo
    *) echo "ERROR: Script resolves outside repository: $SCRIPT_PATH" >&2; exit 1 ;;
  esac

  if [ ! -f "$FULL_PATH" ]; then
    echo "ERROR: Script not found: $SCRIPT_PATH" >&2
    exit 1
  fi

  if [ ! -x "$FULL_PATH" ]; then
    echo "ERROR: Script is not executable: $SCRIPT_PATH (run chmod +x)" >&2
    exit 1
  fi
fi

# Build args array (single jq invocation)
ARGS=()
while IFS= read -r arg; do
  [ -n "$arg" ] && ARGS+=("$arg")
done < <(echo "$ARGS_JSON" | jq -r '.[]' 2>/dev/null)

# Execute from the repo root with issue context in environment (respects the
# script's shebang)
export AUTOMATION_ISSUE_NUMBER="$ISSUE_NUMBER"
cd "$REPO_ROOT"
"$FULL_PATH" "${ARGS[@]+"${ARGS[@]}"}" 2>&1
echo "Script executed: $SCRIPT_PATH"
