#!/usr/bin/env bash
# Static wiring test: one stable tag publishes to every channel (#3062).
#
# release workflows cannot run in PR CI, so this asserts their shape instead:
# release.yml calls marketplace-publish.yml under the same condition as the
# `channels` job, the preflight requires every publish credential, and both
# workflows verify the registry tokens with the one shared script. It also
# asserts that staging.yml scans an RC with VirusTotal only when dispatched on
# it, and that release.yml still requires that scan's record (#3213), and
# that the plugin-bump job cannot change the release outcome (#3738).
#
# Exit codes: 0 every assertion held; 1 an assertion failed; 2 HARNESS ERROR
# (the check could not run, so it asserted nothing).
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
RELEASE="${RELEASE_WORKFLOW:-$ROOT/.github/workflows/release.yml}"
PUBLISH="${PUBLISH_WORKFLOW:-$ROOT/.github/workflows/marketplace-publish.yml}"
STAGING="${STAGING_WORKFLOW:-$ROOT/.github/workflows/staging.yml}"
PASS=0
FAIL=0

command -v yq >/dev/null 2>&1 || { echo "HARNESS ERROR: yq (mikefarah) is not on PATH."; exit 2; }
for f in "$RELEASE" "$PUBLISH" "$STAGING"; do
  [ -f "$f" ] || { echo "HARNESS ERROR: $f does not exist."; exit 2; }
  yq -e '.jobs' "$f" >/dev/null 2>&1 || { echo "HARNESS ERROR: yq cannot parse $f."; exit 2; }
done

q() { yq -r "$1" "$2" 2>/dev/null; }

check() {
  local name="$1" expected="$2" actual="$3"
  if [ "$actual" = "$expected" ]; then
    echo "PASS: $name"
    PASS=$((PASS + 1))
  else
    echo "FAIL: $name (expected '$expected', got '$actual')"
    FAIL=$((FAIL + 1))
  fi
}

# marketplace-publish.yml: callable and dispatchable, same input on both.
check "marketplace-publish accepts workflow_call" "string" \
  "$(q '.on.workflow_call.inputs.registries.type' "$PUBLISH")"
check "marketplace-publish keeps workflow_dispatch" "choice" \
  "$(q '.on.workflow_dispatch.inputs.registries.type' "$PUBLISH")"
# shellcheck disable=SC2016 # a literal GitHub expression, not a shell one
check "the stable-tag guard validates the registries input" "true" \
  "$(q '.jobs.publish.steps[0].env.REGISTRIES == "${{ inputs.registries }}"' "$PUBLISH")"

# release.yml: the registries job.
check "registries job calls marketplace-publish.yml" "./.github/workflows/marketplace-publish.yml" \
  "$(q '.jobs.registries.uses' "$RELEASE")"
check "registries job publishes to both registries" "both" \
  "$(q '.jobs.registries.with.registries' "$RELEASE")"
check "registries job passes the release's secrets" "inherit" \
  "$(q '.jobs.registries.secrets' "$RELEASE")"
check "registries job grants contents: read" "read" \
  "$(q '.jobs.registries.permissions.contents' "$RELEASE")"
check "registries job grants the callee's attestations: read" "read" \
  "$(q '.jobs.registries.permissions.attestations' "$RELEASE")"
CHANNELS_IF="$(q '.jobs.channels.if' "$RELEASE")"
check "channels job has a condition" "true" "$([ -n "$CHANNELS_IF" ] && [ "$CHANNELS_IF" != null ] && echo true || echo false)"
check "registries runs under the channels condition" "$CHANNELS_IF" \
  "$(q '.jobs.registries.if' "$RELEASE")"
check "registries needs what channels needs" \
  "$(q '.jobs.channels.needs | @json' "$RELEASE")" "$(q '.jobs.registries.needs | @json' "$RELEASE")"

# release.yml: the plugin-bump job (#3738) opens the plugin version bump PR
# after the channels move and can never change the release outcome.
check "plugin-bump job exists" "true" "$(q '.jobs | has("plugin-bump")' "$RELEASE")"
check "plugin-bump continues on error" "true" "$(q '.jobs.plugin-bump.continue-on-error' "$RELEASE")"
check "plugin-bump runs after channels" "true" \
  "$(q '.jobs.plugin-bump.needs | any_c(. == "channels")' "$RELEASE")"
check "no job needs plugin-bump" "0" \
  "$(q '[.jobs[] | select((.needs // []) | (. == "plugin-bump" or (tag == "!!seq" and any_c(. == "plugin-bump"))))] | length' "$RELEASE")"
CHANNELS_COND="${CHANNELS_IF#\$\{\{ }"
CHANNELS_COND="${CHANNELS_COND% \}\}}"
check "plugin-bump runs under the channels condition" "true" \
  "$(BUMP_IF="$(q '.jobs.plugin-bump.if' "$RELEASE")"; grep -qF -- "$CHANNELS_COND" <<<"$BUMP_IF" && echo true || echo false)"
BUMP_RUN="$(q '.jobs.plugin-bump.steps[] | select(.run != null) | .run' "$RELEASE")"
BUMP_ENV="$(q '.jobs.plugin-bump.steps[] | select(.env != null) | .env | to_entries | .[].value' "$RELEASE")"
check "plugin-bump uses PLUGIN_BUMP_PR_TOKEN" "true" \
  "$(grep -qF 'secrets.PLUGIN_BUMP_PR_TOKEN' <<<"$BUMP_ENV" && echo true || echo false)"
check "plugin-bump never uses github.token or GITHUB_TOKEN" "0" \
  "$(printf '%s\n%s\n' "$BUMP_RUN" "$BUMP_ENV" | grep -cE 'github\.token|GITHUB_TOKEN')"
check "plugin-bump decides with plugin-version-bump.sh" "true" \
  "$(grep -qF 'scripts/plugin-version-bump.sh decide' <<<"$BUMP_RUN" && echo true || echo false)"
check "plugin-bump keeps checkout credentials out of .git/config" "false" \
  "$(q '.jobs.plugin-bump.steps[] | select(.uses != null) | .with.persist-credentials' "$RELEASE")"

# release.yml: every publish credential is checked before the draft.
PREFLIGHT='.jobs.release.steps[] | select(.id == "preflight")'
for token in HOMEBREW_TAP_GITHUB_TOKEN VSCE_PAT OVSX_PAT; do
  check "preflight receives $token" "\${{ secrets.$token }}" \
    "$(q "$PREFLIGHT | .env.$token" "$RELEASE")"
  check "preflight requires $token" "true" \
    "$(q "$PREFLIGHT | .run | contains(\"$token\")" "$RELEASE")"
done
check "preflight verifies the Marketplace PAT" "true" \
  "$(q "$PREFLIGHT | .run | contains(\"verify-registry-pat.sh marketplace\")" "$RELEASE")"
check "preflight verifies the Open VSX PAT" "true" \
  "$(q "$PREFLIGHT | .run | contains(\"verify-registry-pat.sh open-vsx\")" "$RELEASE")"
PREFLIGHT_AT="$(q '.jobs.release.steps | to_entries | map(select(.value.id == "preflight")) | .[0].key' "$RELEASE")"
GORELEASER_AT="$(q '.jobs.release.steps | to_entries | map(select(.value.name == "Run GoReleaser")) | .[0].key' "$RELEASE")"
check "the preflight runs before GoReleaser drafts the release" "true" \
  "$([[ "$PREFLIGHT_AT" =~ ^[0-9]+$ && "$GORELEASER_AT" =~ ^[0-9]+$ ]] && [ "$PREFLIGHT_AT" -lt "$GORELEASER_AT" ] && echo true || echo false)"

HOMEBREW_SKIPS="$(grep -c -- '--skip=homebrew' "$RELEASE" "$PUBLISH" | awk -F: '{s += $2} END {print s + 0}')"
check "no workflow skips the Homebrew pipe" "0" "$HOMEBREW_SKIPS"

# marketplace-publish.yml verifies with the same shared script.
check "marketplace-publish verifies VSCE_PAT with the shared script" "true" \
  "$(q '.jobs.publish.steps[] | select(.name == "Verify VSCE_PAT against the publisher") | .run | contains("verify-registry-pat.sh marketplace")' "$PUBLISH")"
check "marketplace-publish verifies OVSX_PAT with the shared script" "true" \
  "$(q '.jobs.publish.steps[] | select(.name == "Verify OVSX_PAT against the namespace") | .run | contains("verify-registry-pat.sh open-vsx")' "$PUBLISH")"

# #3548: the Open VSX listing check still runs after the Marketplace check
# fails, guarded on its own publish step's id, and the job outlives both waits.
OVSX_CONFIRM='.jobs.publish.steps[] | select(.name == "Confirm Open VSX lists the version on every target")'
check "Open VSX publish step carries id publish-openvsx" "publish-openvsx" \
  "$(q '.jobs.publish.steps[] | select(.name == "Publish per-target VSIXs to Open VSX") | .id' "$PUBLISH")"
OVSX_IF="$(q "$OVSX_CONFIRM | .if" "$PUBLISH")"
OVSX_GUARDED=false
case "$OVSX_IF" in
  *'!cancelled()'*"steps.publish-openvsx.outcome == 'success'"*) OVSX_GUARDED=true ;;
esac
check "Open VSX confirm runs after a failed Marketplace confirm" "true" "$OVSX_GUARDED"
WAITS="$(q '.jobs.publish.steps[] | select(.name | test("^Confirm ")) | .run' "$PUBLISH" \
  | sed -n 's/.*--wait \([0-9][0-9]*\).*/\1/p')"
check "both listing checks wait 2400 seconds" "2400 2400" "$(printf '%s' "$WAITS" | tr '\n' ' ')"
WAIT_SUM=0
for W in $WAITS; do WAIT_SUM=$((WAIT_SUM + W)); done
TIMEOUT_MIN="$(q '.jobs.publish.timeout-minutes' "$PUBLISH")"
check "job timeout covers both waits plus 10 minutes of publishing" "true" \
  "$([ $((TIMEOUT_MIN * 60)) -ge $((WAIT_SUM + 600)) ] && echo true || echo false)"

# staging.yml (#3213): an RC tag push builds and runs ClamAV; the VirusTotal
# scan and the margin builds run only in a run dispatched on the chosen RC tag.
DISPATCH="github.event_name == 'workflow_dispatch'"
check "staging is dispatchable" "true" "$(q '.on | has("workflow_dispatch")' "$STAGING")"
check "staging still runs on an RC tag push" "true" \
  "$(q '.on.push.tags | any_c(. == "v[0-9]+.[0-9]+.[0-9]+-rc.[0-9]+")' "$STAGING")"
# A lookup re-judge (#3803) skips dry-run, so rc-scan's guard is wider than
# the bare dispatch check: it keeps that check, and admits a skipped dry-run
# only with rejudge-run set.
RC_SCAN_IF="$(q '.jobs.rc-scan.if' "$STAGING")"
RC_SCAN_GUARDED=false
case "$RC_SCAN_IF" in
  *'!cancelled()'*"&& $DISPATCH &&"*"needs.dry-run.result == 'success' || (needs.dry-run.result == 'skipped' && inputs.rejudge-run != '')"*)
    RC_SCAN_GUARDED=true ;;
esac
check "rc-scan runs only when dispatched, after a build or as a re-judge" "true" "$RC_SCAN_GUARDED"
check "rc-scan keeps its job name" "VirusTotal scan of the RC" "$(q '.jobs.rc-scan.name' "$STAGING")"
check "staging's dispatch takes a rejudge-run input defaulting to empty" "string:" \
  "$(q '.on.workflow_dispatch.inputs.rejudge-run | .type + ":" + .default' "$STAGING")"
# shellcheck disable=SC2016 # literal GitHub expressions, not shell ones
check "dry-run builds nothing on a re-judge" '${{ !inputs.rejudge-run }}' "$(q '.jobs.dry-run.if' "$STAGING")"
# shellcheck disable=SC2016
check "a re-judge's scan is limited to 60 minutes" "\${{ inputs.rejudge-run != '' && 60 || 340 }}" \
  "$(q '.jobs.rc-scan.timeout-minutes' "$STAGING")"
# shellcheck disable=SC2016
check "the re-judge passes the prior report to the scan" "1" \
  "$(q '.jobs.rc-scan.steps[] | select(.name == "Scan every archive and VSIX") | .run' "$STAGING" \
    | grep -c 'PRIOR=(--prior-report "$RUNNER_TEMP/prior/vt-scan-report-rc.json")')"
# shellcheck disable=SC2016
check "the re-judge downloads the named run's artifacts and report" "3" \
  "$(q '[.jobs.rc-scan.steps[] | select(.with.run-id == "${{ inputs.rejudge-run }}")] | length' "$STAGING")"
check "only a clean scan uploads the margin scan record" "null" \
  "$(q '.jobs.rc-scan.steps[] | select(.name == "Upload the margin scan record") | .if' "$STAGING")"
# The steps in order, one "name|uses" each: the verify step precedes every download.
STEP_ORDER="$(q '.jobs.rc-scan.steps[] | (.name // "") + "|" + (.uses // "")' "$STAGING" |
  awk -F'|' '$1 == "Verify the run being re-judged" { v = NR } $2 ~ /download-artifact/ && !d { d = NR }
    END { print (v && d && v < d) ? "true" : "false" }')"
check "the named run is verified, on a re-judge only, before any download" \
  "inputs.rejudge-run != '':true" \
  "$(q '.jobs.rc-scan.steps[] | select(.name == "Verify the run being re-judged") | .if' "$STAGING"):$STEP_ORDER"

# The re-judge's two inline guards run here, so their logic can go red.
step_run() { q ".jobs.rc-scan.steps[] | select(.name == \"$1\") | .run" "$STAGING"; }
TAG_STEP="$(step_run "Resolve the RC tag")"
VERIFY_STEP="$(step_run "Verify the run being re-judged")"
GUARD="$(mktemp -d)"
tag_of() {
  : >"$GUARD/out"
  env "$@" GITHUB_OUTPUT="$GUARD/out" bash -c "$TAG_STEP" >/dev/null 2>&1
  echo "$?:$(sed -n 's/^tag=//p' "$GUARD/out")"
}
check "a build's scan takes dry-run's tag" "0:v1.2.3-rc.4" \
  "$(tag_of BUILT_TAG=v1.2.3-rc.4 REF=refs/tags/v1.2.3-rc.4 REJUDGE_RUN=)"
check "a re-judge reads the tag from its RC tag ref" "0:v1.2.3-rc.4" \
  "$(tag_of BUILT_TAG= REF=refs/tags/v1.2.3-rc.4 REJUDGE_RUN=123)"
check "a re-judge on a branch is refused" "1:" "$(tag_of BUILT_TAG= REF=refs/heads/main REJUDGE_RUN=123)"
check "a re-judge naming no numeric run is refused" "1:" \
  "$(tag_of BUILT_TAG= REF=refs/tags/v1.2.3-rc.4 "REJUDGE_RUN=12 3")"
mkdir -p "$GUARD/bin"
printf '#!/bin/sh\ncat "$GUARD_RUN"\n' >"$GUARD/bin/gh"
chmod +x "$GUARD/bin/gh"
RUN_SHA=1111111111111111111111111111111111111111
verify_run() {
  printf '%s\n' "$1" >"$GUARD/run.json"
  GUARD_RUN="$GUARD/run.json" PATH="$GUARD/bin:$PATH" GH_TOKEN=x REPO=acme/widget REJUDGE_RUN=42 \
    SHA="$RUN_SHA" TAG=v1.2.3-rc.4 bash -c "$VERIFY_STEP" >/dev/null 2>&1
  echo "$?"
}
GOOD_RUN='{"path":".github/workflows/staging.yml","event":"workflow_dispatch","head_sha":"'"$RUN_SHA"'","head_branch":"v1.2.3-rc.4","status":"completed"}'
check "the RC's own completed dispatched run is accepted" "0" "$(verify_run "$GOOD_RUN")"
for bad in 'head_sha:"2222222222222222222222222222222222222222"' 'head_branch:"v1.2.3-rc.5"' \
  'event:"push"' 'status:"in_progress"' 'path:".github/workflows/release.yml"'; do
  check "a named run with another ${bad%%:*} is refused" "1" \
    "$(verify_run "$(jq -c ". + {${bad}}" <<<"$GOOD_RUN")")"
done
rm -rf "$GUARD"
for step in "Build the margin scan binaries (docs/RELEASE_BINARIES.md)" "Upload margin scan inputs"; do
  check "'$step' runs only when dispatched" "$DISPATCH" \
    "$(q ".jobs.dry-run.steps[] | select(.name == \"$step\") | .if" "$STAGING")"
done
check "the ClamAV scan runs on every staging run" "null" \
  "$(q '.jobs.dry-run.steps[] | select(.name == "Malware scan (ClamAV)") | .if' "$STAGING")"
check "a dispatch is refused off an RC tag ref" "$DISPATCH" \
  "$(q '.jobs.dry-run.steps[0].if' "$STAGING")"
check "staging's concurrency group keeps a dispatch apart from the tag push" "true" \
  "$(q '.concurrency.group | contains("github.event_name")' "$STAGING")"
check "no staging condition still keys the scan on a tag push" "0" \
  "$(grep -c "startsWith(github.ref, 'refs/tags/v')" "$STAGING")"
check "release.yml still requires the RC's margin scan record" "true" \
  "$(grep -q 'scripts/release-rc-margin-check.sh' "$RELEASE" && echo true || echo false)"
check "the margin gate reads the dispatched staging run" "1" \
  "$(grep -c 'staging.yml/runs?event=workflow_dispatch&' "$ROOT/scripts/release-rc-margin-check.sh")"

# The shared script refuses an unknown registry and a missing token without
# calling any registry.
VERIFY="$ROOT/scripts/verify-registry-pat.sh"
env -u VSCE_PAT -u OVSX_PAT bash "$VERIFY" bogus >/dev/null 2>&1
check "verify-registry-pat.sh rejects an unknown registry" "2" "$?"
OUT="$(env -u VSCE_PAT bash "$VERIFY" marketplace 2>&1)"
check "verify-registry-pat.sh fails on a missing VSCE_PAT" "1:true" \
  "$?:$([[ "$OUT" == *"VSCE_PAT secret is not set"* ]] && echo true || echo false)"
OUT="$(env -u OVSX_PAT bash "$VERIFY" open-vsx 2>&1)"
check "verify-registry-pat.sh fails on a missing OVSX_PAT" "1:true" \
  "$?:$([[ "$OUT" == *"OVSX_PAT secret is not set"* ]] && echo true || echo false)"

# The downloaded verifier sees only the token it checks: a stub npx reports
# which credentials reached it.
STUB="$(mktemp -d)"
cat >"$STUB/npx" <<'STUB_EOF'
#!/bin/sh
for n in VSCE_PAT OVSX_PAT HOMEBREW_TAP_GITHUB_TOKEN GITHUB_TOKEN GH_TOKEN; do
  eval "[ -n \"\${$n:-}\" ] && echo SEEN:$n"
done
exit 0
STUB_EOF
chmod +x "$STUB/npx"
for REG in marketplace:VSCE_PAT open-vsx:OVSX_PAT; do
  SEEN="$(PATH="$STUB:$PATH" VSCE_PAT=a OVSX_PAT=b HOMEBREW_TAP_GITHUB_TOKEN=c \
    GITHUB_TOKEN=d GH_TOKEN=e bash "$VERIFY" "${REG%%:*}" 2>&1 | grep '^SEEN:' | tr '\n' ' ')"
  check "verify-registry-pat.sh ${REG%%:*} passes only ${REG#*:} to the verifier" \
    "SEEN:${REG#*:} " "$SEEN"
done
rm -rf "$STUB"

# main-build.yml calls staging.yml (workflow_call). A called job asking for a
# permission the caller does not grant fails the whole run at startup, with no
# jobs and no check runs, so main reads red with nothing to inspect.
MAIN_BUILD="${MAIN_BUILD_WORKFLOW:-$ROOT/.github/workflows/main-build.yml}"
if [ -f "$MAIN_BUILD" ]; then
  GRANT="$(yq -o=json -I=0 '(.jobs.build.permissions // .permissions // {})' "$MAIN_BUILD" 2>/dev/null)"
  for JOB in $(q '.jobs | keys | .[]' "$STAGING"); do
    for PERM in $(q ".jobs[\"$JOB\"].permissions // {} | keys | .[]" "$STAGING"); do
      WANT="$(q ".jobs[\"$JOB\"].permissions[\"$PERM\"]" "$STAGING")"
      HAVE="$(jq -r --arg p "$PERM" '.[$p] // "none"' <<<"$GRANT")"
      OK=false
      case "$WANT:$HAVE" in
        none:*|read:read|read:write|write:write) OK=true ;;
      esac
      check "main-build.yml grants staging.yml job $JOB its $PERM: $WANT" "true" "$OK"
    done
  done
else
  echo "FAIL: $MAIN_BUILD does not exist"
  FAIL=$((FAIL + 1))
fi

echo ""
echo "Release channel wiring: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
