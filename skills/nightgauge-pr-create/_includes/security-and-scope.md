# PR Create — Security Re-Scan & Scope Drift Gate (Phases 2.5, 2.6)

Procedural detail for Phase 2.5 (Security Re-Scan) and Phase 2.6 (Scope Drift
Gate). Both feed `preflight_results` written in Phase 4.

## Contents

- [Phase 2.5: security re-scan](#phase-25-security-re-scan)
- [Phase 2.6: scope drift gate](#phase-26-scope-drift-gate)

## Phase 2.5: security re-scan

**Inputs**: `COMMIT_SHA` from `validate-{N}.json` (set in Phase 1). Scans files
changed between `BASE_BRANCH` and HEAD.

### Step 2.5.0: Check Pre-Push Gate Context (Skip Condition)

If the pre-push merge validation gate already passed, skip the security re-scan.
Both `validation_phases.security` and `overall_status` must be `"passed"` to
skip — partial gate passes are not sufficient.

```bash
ISSUE_NUMBER="${NIGHTGAUGE_ISSUE_NUMBER:-$(git branch --show-current | sed -n 's#^[^/]*/\([0-9]*\)-.*#\1#p')}"
: "${ISSUE_NUMBER:?set NIGHTGAUGE_ISSUE_NUMBER or check out the issue branch}"
PRE_PUSH_FILE="$("${NIGHTGAUGE_BIN:-nightgauge}" layout path pipeline pre-push-${ISSUE_NUMBER}.json)"
if [ -f "$PRE_PUSH_FILE" ]; then
  PREPUSH_SECURITY=$(jq -r '.validation_phases.security // "skipped"' "$PRE_PUSH_FILE")
  PREPUSH_OVERALL=$(jq -r '.overall_status // "skipped"' "$PRE_PUSH_FILE")
  if [ "$PREPUSH_SECURITY" = "passed" ] && [ "$PREPUSH_OVERALL" = "passed" ]; then
    echo "Security gate already passed by pre-push validation — skipping re-scan"
    SECURITY_SCAN_STATUS="passed"
    # Skip to Phase 3
  fi
fi
```

### Step 2.5.1: Get changed files

```bash
# Use null-byte delimiters to safely handle filenames with spaces or special characters
mapfile -d '' CHANGED_FILES_ARRAY < <(
  git diff --name-only -z "${BASE_BRANCH}...HEAD" 2>/dev/null | \
    grep -z -v "^\.nightgauge/" | \
    grep -z -v "node_modules/" | \
    grep -z -v "^dist/"
)

if [ "${#CHANGED_FILES_ARRAY[@]}" -eq 0 ]; then
  echo "No changed files to scan — security_scan: skipped"
  SECURITY_SCAN_STATUS="skipped"
fi
```

### Step 2.5.2: Try gitleaks (preferred)

```bash
SECURITY_CRITICAL=0
GITLEAKS_CRITICAL=0
SECURITY_WARNINGS=0
SECURITY_SCAN_STATUS="passed"
SECURITY_NOTE=""

if command -v gitleaks >/dev/null 2>&1; then
  GITLEAKS_REPORT=$(mktemp)
  gitleaks detect \
    --source . \
    --log-opts "--no-color --text --no-textconv --no-ext-diff ${BASE_BRANCH}...HEAD" \
    --report-format json \
    --report-path "$GITLEAKS_REPORT" \
    --no-banner \
    2>/dev/null || true

  LEAK_COUNT=$(jq 'length' "$GITLEAKS_REPORT" 2>/dev/null || echo 0)
  if [ "$LEAK_COUNT" -gt 0 ]; then
    echo "gitleaks: $LEAK_COUNT finding(s)"
    jq -r '.[] | "  [\(.RuleID)] \(.File):\(.StartLine) — \(.Description)"' "$GITLEAKS_REPORT" 2>/dev/null || true

    # All gitleaks findings are critical (it only fires on confirmed patterns)
    SECURITY_CRITICAL=$((SECURITY_CRITICAL + LEAK_COUNT))
    GITLEAKS_CRITICAL=$LEAK_COUNT
  else
    echo "gitleaks: no findings"
  fi
  rm -f "$GITLEAKS_REPORT"
fi
```

### Step 2.5.3: Binary secret scan (always runs as supplemental check)

`nightgauge scan diff-secrets` scans the files changed since the base for four
critical and five warning secret patterns. It exits 1 on a critical finding
and 2 when it cannot run. A scan that cannot run stops pr-create like a critical
finding: it records the `security_scan` gate stop, so the orchestrator
does not open a fallback PR with no secret scan (#3421). The orchestrator can
re-run the same verb after a fix.

```bash
SCAN_JSON=$("${NIGHTGAUGE_BIN:-nightgauge}" scan diff-secrets --base "$BASE_BRANCH" --json)
SCAN_EXIT=$?
# Exit 0/1 must carry a v1 result whose verdict matches the exit; anything else
# (an older binary rejecting the verb, empty stdout) means the scan did not run.
if { [ "$SCAN_EXIT" -ne 0 ] && [ "$SCAN_EXIT" -ne 1 ]; } || \
  ! printf '%s\n' "$SCAN_JSON" | jq -e --argjson x "$SCAN_EXIT" '.v == 1
    and (.critical|type=="number") and (.warnings|type=="number")
    and ((.critical > 0) == ($x == 1))' >/dev/null 2>&1; then
  echo "ERROR: nightgauge scan diff-secrets could not run (exit $SCAN_EXIT)" >&2
  # Record the stop so the orchestrator does not open a fallback PR without a scan (#3421).
  ISSUE_NUMBER="${NIGHTGAUGE_ISSUE_NUMBER:-$(git branch --show-current | sed -n 's#^[^/]*/\([0-9]*\)-.*#\1#p')}"
  [ -n "$ISSUE_NUMBER" ] || { echo "ERROR: no issue number; the security_scan gate stop is not recorded" >&2; exit 1; }
  jq -n --arg gate security_scan \
    --arg reason "secret scan could not run (scan diff-secrets exit $SCAN_EXIT)" \
    --arg head_sha "$(git rev-parse HEAD)" --arg created_at "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    '{gate: $gate, reason: $reason, head_sha: $head_sha, created_at: $created_at}' \
    | "${NIGHTGAUGE_BIN:-nightgauge}" layout write pipeline "pr-create-gate-stop-${ISSUE_NUMBER}.json" >/dev/null \
    || echo "ERROR: could not record the security_scan gate stop" >&2
  exit 1
fi
printf '%s\n' "$SCAN_JSON" | jq -r '.files[] | select(.critical > 0 or .warnings > 0)
  | "  \(.path): critical=\(.critical) warnings=\(.warnings)"'
SECURITY_CRITICAL=$((SECURITY_CRITICAL + $(printf '%s\n' "$SCAN_JSON" | jq -r '.critical')))
SECURITY_WARNINGS=$((SECURITY_WARNINGS + $(printf '%s\n' "$SCAN_JSON" | jq -r '.warnings')))
```

### Step 2.5.4: Evaluate findings and set status

```bash
ISSUE_NUMBER="${NIGHTGAUGE_ISSUE_NUMBER:-$(git branch --show-current | sed -n 's#^[^/]*/\([0-9]*\)-.*#\1#p')}"
: "${ISSUE_NUMBER:?set NIGHTGAUGE_ISSUE_NUMBER or check out the issue branch}"
if [ "$SECURITY_CRITICAL" -gt 0 ]; then
  SECURITY_SCAN_STATUS="failed"
  echo ""
  echo "ERROR: $SECURITY_CRITICAL critical finding(s) detected."
  echo "PR creation is BLOCKED. Review and remove secrets before proceeding."
  echo ""
  echo "To fix:"
  echo "  1. Remove the secret from the source file"
  echo "  2. Add to .gitignore if it's a config file"
  echo "  3. Consider rotating any exposed credentials"
  echo "  4. Use environment variables or a secrets manager instead"
  echo ""
  echo "After fixing: git add -p && git commit --amend"
  # Record the stop so the orchestrator does not open a fallback PR (#2677).
  # The runner exports NIGHTGAUGE_BIN without putting it on PATH (#2840).
  # `scanner` names what tripped. The orchestrator's rescan keeps the stop while
  # head_sha is in the branch history, then re-judges with gitleaks and the diff
  # scan, and clears it only when both are clean (#3419).
  SECURITY_SCANNER="diff-secrets"
  [ "${GITLEAKS_CRITICAL:-0}" -gt 0 ] && SECURITY_SCANNER="gitleaks"
  jq -n --arg gate security_scan --arg scanner "$SECURITY_SCANNER" \
    --arg reason "$SECURITY_CRITICAL critical secret finding(s) in the changed files" \
    --arg head_sha "$(git rev-parse HEAD)" --arg created_at "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    '{gate: $gate, scanner: $scanner, reason: $reason, head_sha: $head_sha, created_at: $created_at}' \
    | "${NIGHTGAUGE_BIN:-nightgauge}" layout write pipeline "pr-create-gate-stop-${ISSUE_NUMBER}.json" >/dev/null \
    || echo "ERROR: could not record the security_scan gate stop" >&2
  exit 1

elif [ "$SECURITY_WARNINGS" -gt 0 ]; then
  SECURITY_SCAN_STATUS="passed"
  SECURITY_NOTE="⚠️ $SECURITY_WARNINGS potential secret pattern(s) detected and acknowledged by author before PR submission."
  echo ""
  echo "WARNING: $SECURITY_WARNINGS potential secret pattern(s) found."
  echo "These may be false positives. Please review:"
  echo "  - If real secrets: remove and rotate them before continuing"
  echo "  - If false positives: proceed — they will be noted in the PR description"
  echo ""
  # In headless mode, warnings are treated as acknowledged (non-blocking)
  # In interactive mode, the agent surfaces this for user review before continuing

else
  SECURITY_SCAN_STATUS="passed"
  echo "Security re-scan: passed (no findings)"
fi

# A passing scan retires an earlier security_scan stop, so a stale record
# cannot block this run's PR after the secret was fixed (#3419). Same rule as
# the orchestrator's rescan: gitleaks must have judged the history, and the
# recorded commit must no longer be in it; otherwise the stop is kept.
if [ "$SECURITY_CRITICAL" -eq 0 ] && command -v gitleaks >/dev/null 2>&1; then
  STOP_FILE="$("${NIGHTGAUGE_BIN:-nightgauge}" layout path pipeline "pr-create-gate-stop-${ISSUE_NUMBER}.json" 2>/dev/null)"
  if [ -n "$STOP_FILE" ] && [ "$(jq -r '.gate // empty' "$STOP_FILE" 2>/dev/null)" = "security_scan" ]; then
    STOP_SHA="$(jq -r '.head_sha // empty' "$STOP_FILE" 2>/dev/null)"
    if [ -n "$STOP_SHA" ]; then
      git merge-base --is-ancestor "$STOP_SHA" HEAD 2>/dev/null
      [ "$?" -eq 1 ] && rm -f "$STOP_FILE"
    fi
  fi
fi
```

### Step 2.5.5: Append security note to PR body (when warnings acknowledged)

When `SECURITY_NOTE` is non-empty, append to the PR body before submitting:

```bash
if [ -n "$SECURITY_NOTE" ]; then
  PR_BODY="${PR_BODY}

---

> **Security Note**: ${SECURITY_NOTE}"
fi
```

## Phase 2.6: scope drift gate

**No-op conditions** (status: `skipped`):

- Issue type is not `docs` or `chore`
- Gate disabled via `pipeline.scope_drift_gate.enabled: false`
- `dev-{N}.json` is missing or unparseable
- Bypass label `scope:cross-cutting` (or configured equivalent) is on the issue

```bash
ISSUE_NUMBER="${NIGHTGAUGE_ISSUE_NUMBER:-$(git branch --show-current | sed -n 's#^[^/]*/\([0-9]*\)-.*#\1#p')}"
: "${ISSUE_NUMBER:?set NIGHTGAUGE_ISSUE_NUMBER or check out the issue branch}"
ISSUE_TYPE=$(jq -r '.type // "feature"' "$("${NIGHTGAUGE_BIN:-nightgauge}" layout path pipeline issue-${ISSUE_NUMBER}.json)" 2>/dev/null)
SCOPE_DRIFT_STATUS="skipped"

if [ "$ISSUE_TYPE" = "docs" ] || [ "$ISSUE_TYPE" = "chore" ]; then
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
    DRIFT_RESULT=$("$BINARY" scope-drift check \
      --issue "$ISSUE_NUMBER" \
      --config ".nightgauge/config.yaml" \
      --issue-type "$ISSUE_TYPE" \
      --json 2>/dev/null)
    DRIFT_EXIT=$?

    if [ $DRIFT_EXIT -eq 0 ]; then
      SCOPE_DRIFT_STATUS=$(printf '%s\n' "$DRIFT_RESULT" | jq -r '.status // "passed"')
      echo "Scope drift gate: $(echo "$SCOPE_DRIFT_STATUS" | tr '[:lower:]' '[:upper:]')"
      printf '%s\n' "$DRIFT_RESULT" | jq -r '.reason // empty'
    elif [ $DRIFT_EXIT -eq 1 ]; then
      SCOPE_DRIFT_STATUS="failed"
      echo "Scope drift gate: BLOCKED (strict mode)" >&2
      printf '%s\n' "$DRIFT_RESULT" | jq . >&2
      # Record the stop so the orchestrator does not open a fallback PR (#2677).
      jq -n --arg gate scope_drift \
        --arg reason "$(printf '%s\n' "$DRIFT_RESULT" | jq -r '.reason // "scope drift detected"')" \
        --arg head_sha "$(git rev-parse HEAD)" --arg created_at "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
        '{gate: $gate, reason: $reason, head_sha: $head_sha, created_at: $created_at}' \
        | "$BINARY" layout write pipeline "pr-create-gate-stop-${ISSUE_NUMBER}.json" >/dev/null
      exit 1
    else
      SCOPE_DRIFT_STATUS="skipped"
      echo "Scope drift gate: skipped (config error or binary unavailable)"
    fi
  fi
else
  echo "Scope drift gate: skipped (issue type: $ISSUE_TYPE)"
fi
```

A blocking exit in either gate writes `pr-create-gate-stop-{N}.json` first. The stage ends
there: the orchestrator reads that record, fails the stage with the gate's reason, and does
not open a fallback PR. Do not open the PR another way.

The resulting `$SCOPE_DRIFT_STATUS` flows into `preflight_results.scope_drift_check`
when `pr-{N}.json` is written in Phase 4.
