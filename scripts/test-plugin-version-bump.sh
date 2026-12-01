#!/usr/bin/env bash
#
# test-plugin-version-bump.sh — regression suite for
# scripts/plugin-version-bump.sh (#3738). Every arm runs copies of the script
# and the gates it calls in a throwaway git repository, so the suite never
# depends on this clone's tags and needs no network.
#
# Run: bash scripts/test-plugin-version-bump.sh
# Also run by scripts/ci-local.sh and .github/workflows/lint.yml.
#
# Exit codes: 0 every arm passed; 1 an arm asserted false; 2 HARNESS ERROR
# (the suite could not run, so it asserted nothing).
set -uo pipefail

command -v jq >/dev/null 2>&1 || {
  echo "HARNESS ERROR: jq is not installed, so the plugin-version bump suite could not run."
  exit 2
}

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
PASS=0
FAIL=0
TMP=""
ERRF="$(mktemp)" || { echo "HARNESS ERROR: mktemp failed, so the plugin-version bump suite could not run."; exit 2; }

cleanup() {
  [ -n "$TMP" ] && rm -rf "$TMP"
  rm -f "$ERRF"
  return 0
}
trap cleanup EXIT

export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
PJ="claude-plugins/nightgauge/.claude-plugin/plugin.json"

set_version() {
  printf '{\n  "name": "nightgauge",\n  "version": "%s"\n}\n' "$1" >"$TMP/$PJ"
}

commit() {
  git -C "$TMP" add -A
  git -C "$TMP" -c user.name=t -c user.email=t@t commit -qm "$1"
}

# changelogs <unreleased body>: both changelogs, with a [1.0.0] section so the
# changelog gate accepts the v1.0.0 tag.
changelogs() {
  local f
  for f in CHANGELOG.md packages/nightgauge/CHANGELOG.md; do
    printf '# Changelog\n\n## [Unreleased]\n\n%s## [1.0.0] - 2026-01-01\n\n- First.\n' "$1" >"$TMP/$f"
  done
}

# fixture: a valid repository with v1.0.0 tagged at plugin version 1.0.0.
fixture() {
  [ -n "$TMP" ] && rm -rf "$TMP"
  TMP="$(mktemp -d)" || {
    echo "HARNESS ERROR: mktemp failed, so the plugin-version bump suite could not run."
    exit 2
  }
  mkdir -p "$TMP/scripts" "$TMP/.claude-plugin" "$TMP/packages/nightgauge" \
    "$TMP/claude-plugins/nightgauge/.claude-plugin" "$TMP/claude-plugins/nightgauge/skills/a"
  local s
  for s in plugin-version-bump.sh check-plugin-version.sh main-build-version.sh check-changelog.sh; do
    cp "$REPO_ROOT/scripts/$s" "$TMP/scripts/"
  done
  echo '{"plugins": [{"name": "nightgauge"}]}' >"$TMP/.claude-plugin/marketplace.json"
  printf -- '---\nname: a\ndescription: d\n---\nbody\n' >"$TMP/claude-plugins/nightgauge/skills/a/SKILL.md"
  set_version 1.0.0
  changelogs ""
  git -C "$TMP" init -q -b main
  commit one
  git -C "$TMP" tag v1.0.0
}

touch_plugin() { echo "$1" >>"$TMP/claude-plugins/nightgauge/skills/a/extra.md"; commit "$2"; }

run() { OUT="$(bash "$TMP/scripts/plugin-version-bump.sh" "$@" 2>"$ERRF")"; RC=$?; ERR="$(cat "$ERRF")"; }

# expect <description> <exit> <stdout> <stderr substring> -- <args...>
expect() {
  local desc="$1" want_rc="$2" want_out="$3" needle="$4"
  shift 4
  [ "${1:-}" = "--" ] && shift
  run "$@"
  if [ "$RC" -eq "$want_rc" ] && [ "$OUT" = "$want_out" ] &&
    { [ -z "$needle" ] || [[ "$ERR" == *"$needle"* ]]; }; then
    echo "PASS: $desc"
    PASS=$((PASS + 1))
  else
    echo "FAIL: $desc (exit $RC want $want_rc; stdout '$OUT' want '$want_out'): $ERR"
    FAIL=$((FAIL + 1))
  fi
}

ok() { # ok <description> <condition result: true|false> [detail]
  if [ "$2" = "true" ]; then
    echo "PASS: $1"
    PASS=$((PASS + 1))
  else
    echo "FAIL: $1 ${3:-}"
    FAIL=$((FAIL + 1))
  fi
}

# --- decide ------------------------------------------------------------------
fixture
echo x >"$TMP/README.md"
commit "docs: readme"
expect "no plugin change since the tag needs no bump" 0 "not-needed" "" -- decide --tag v1.0.0

fixture
touch_plugin x "feat: plugin change"
expect "a plugin change with the tag's version needs a bump" 0 "needed" "" -- decide --tag v1.0.0
expect "an open bump PR is updated, not duplicated" 0 "update" "" -- decide --tag v1.0.0 --open-pr 12
expect "--open-pr must be a number" 2 "" "HARNESS ERROR" -- decide --tag v1.0.0 --open-pr abc

fixture
touch_plugin x "feat: plugin change"
set_version 1.0.1
commit "chore: bump"
expect "a plugin version already ahead of the tag needs no bump" 0 "not-needed" "" -- decide --tag v1.0.0

fixture
set_version 0.9.0
commit "chore: down"
expect "a version that went down is not a bump case" 1 "" "went down" -- decide --tag v1.0.0

fixture
git -C "$TMP" tag -d v1.0.0 >/dev/null
expect "no stable tag could not run" 2 "" "HARNESS ERROR" -- decide --tag v1.0.0

fixture
touch_plugin x "feat: plugin change"
git -C "$TMP" tag v1.1.0
expect "a release older than main's newest tag is stale" 0 "stale" "newest stable tag is v1.1.0" -- decide --tag v1.0.0
expect "apply refuses a stale tag" 1 "" "not main's newest" -- apply --tag v1.0.0

fixture
touch_plugin x "feat: plugin change"
echo '{"plugins": [{"name": "nightgauge", "version": "1.0.0"}]}' >"$TMP/.claude-plugin/marketplace.json"
commit "chore: second violation"
expect "an unbumped change plus a second violation is not a bump case" 1 "" "sets a version" -- decide --tag v1.0.0

fixture
expect "a tag missing from the clone could not run" 2 "" "not in this clone" -- decide --tag v0.9.0

fixture
expect "a prerelease tag is a usage error" 2 "" "stable vX.Y.Z" -- decide --tag v1.0.1-rc.1
expect "the branch is fixed" 0 "chore/plugin-version-bump-after-release" "" -- branch

# --- apply -------------------------------------------------------------------
fixture
touch_plugin x "feat(plugin): first change"
echo y >"$TMP/README.md"
commit "docs: not the plugin"
touch_plugin z "fix(plugin): second change"
expect "apply bumps the patch and prints it" 0 "1.0.1" "" -- apply --tag v1.0.0
ok "plugin.json now reads 1.0.1" \
  "$([ "$(jq -r .version "$TMP/$PJ")" = 1.0.1 ] && echo true || echo false)"
ok "plugin.json keeps its 2-space layout" \
  "$([ "$(git -C "$TMP" diff HEAD~1 -- "$PJ" | grep -c '^[-+] ')" = 2 ] && echo true || echo false)"
BODY="$(bash "$TMP/scripts/check-changelog.sh" --extract Unreleased 2>/dev/null)"
ok "the entry names both plugin commits" \
  "$([[ "$BODY" == *"first change"* && "$BODY" == *"second change"* ]] && echo true || echo false)" "$BODY"
ok "the entry leaves out the non-plugin commit" \
  "$([[ "$BODY" != *"not the plugin"* ]] && echo true || echo false)" "$BODY"
ok "a ### Changed subsection was created with the new version" \
  "$([[ "$BODY" == "### Changed"*"version is now 1.0.1"* ]] && echo true || echo false)" "$BODY"
ok "apply committed the bump" \
  "$([ "$(git -C "$TMP" log -1 --format=%s)" = "chore(plugin): bump plugin version to 1.0.1 after v1.0.0" ] &&
    [ -z "$(git -C "$TMP" status --porcelain)" ] && echo true || echo false)"
expect "the gate passes after apply" 0 "not-needed" "" -- decide --tag v1.0.0

fixture
changelogs $'### Added\n\n- New.\n\n### Changed\n\n- Old change.\n\n### Fixed\n\n- A fix.\n\n'
commit "docs: entries"
touch_plugin x "feat(plugin): change"
expect "apply with an existing ### Changed" 0 "1.0.1" "" -- apply --tag v1.0.0
BODY="$(bash "$TMP/scripts/check-changelog.sh" --extract Unreleased 2>/dev/null)"
ok "the entry is appended inside the existing ### Changed" \
  "$([ "$(grep -c '^### Changed' <<<"$BODY")" = 1 ] &&
    [[ "$BODY" == *"- Old change."$'\n'"- The Claude plugin's version is now 1.0.1"*"### Fixed"* ]] &&
    echo true || echo false)" "$BODY"

fixture
changelogs $'### Fixed\n\n- A fix.\n\n'
commit "docs: entries"
touch_plugin x "feat(plugin): change"
expect "apply with no ### Changed before ### Fixed" 0 "1.0.1" "" -- apply --tag v1.0.0
BODY="$(bash "$TMP/scripts/check-changelog.sh" --extract Unreleased 2>/dev/null)"
ok "### Changed is created ahead of ### Fixed" \
  "$([[ "$BODY" == "### Changed"*"version is now 1.0.1"*"### Fixed"*"- A fix." ]] && echo true || echo false)" "$BODY"

# Commit subjects are untrusted text: they reach the changelog verbatim.
fixture
# shellcheck disable=SC2016 # literal: the point is that nothing expands it
SUBJECT='fix(plugin): a \n & %s $(touch pwned) `x` \1 done'
touch_plugin x "$SUBJECT"
expect "apply with a hostile commit subject" 0 "1.0.1" "" -- apply --tag v1.0.0
BODY="$(bash "$TMP/scripts/check-changelog.sh" --extract Unreleased 2>/dev/null)"
ok "the subject reaches the changelog verbatim" \
  "$([[ "$BODY" == *"$SUBJECT"* ]] && [ ! -e "$TMP/pwned" ] && echo true || echo false)" "$BODY"
ok "the commit body lists the plugin commits for the PR" \
  "$([[ "$(git -C "$TMP" log -1 --format=%b)" == *"$SUBJECT"* ]] && echo true || echo false)"

# [Unreleased] as the changelog's last section takes the END-of-file paths.
fixture
printf '# Changelog\n\n## [Unreleased]\n' >"$TMP/CHANGELOG.md"
printf '# Changelog\n\n## [Unreleased]\n\n## [1.0.0] - 2026-01-01\n\n- First.\n' >"$TMP/packages/nightgauge/CHANGELOG.md"
commit "docs: last section"
touch_plugin x "feat(plugin): change"
# The root has no [1.0.0] section here, so the changelog gate refuses after
# the rewrite; the rewrite itself is what this arm inspects.
expect "apply with [Unreleased] last and empty" 1 "" "check-changelog.sh fails after the bump" -- apply --tag v1.0.0
BODY="$(awk '/^## \[Unreleased\]$/ { f = 1; next } f' "$TMP/CHANGELOG.md")"
ok "an empty last [Unreleased] gains ### Changed and the entry" \
  "$([[ "$BODY" == $'\n'"### Changed"$'\n\n'"- The Claude plugin's version is now 1.0.1"*"feat(plugin): change" ]] && echo true || echo false)" "$BODY"

fixture
printf '# Changelog\n\n## [Unreleased]\n\n### Changed\n\n- Old.\n' >"$TMP/CHANGELOG.md"
commit "docs: last section"
touch_plugin x "feat(plugin): change"
run apply --tag v1.0.0
BODY="$(awk '/^## \[Unreleased\]$/ { f = 1; next } f' "$TMP/CHANGELOG.md")"
ok "a trailing ### Changed gets the entry appended" \
  "$([[ "$BODY" == *"- Old."$'\n'"- The Claude plugin's version is now 1.0.1"* ]] && echo true || echo false)" "$BODY"

fixture
printf '# Changelog\n\n## [1.0.0] - 2026-01-01\n\n- First.\n' >"$TMP/CHANGELOG.md"
commit "docs: no unreleased"
touch_plugin x "feat(plugin): change"
expect "apply with no [Unreleased] refuses" 1 "" "has no '## [Unreleased]'" -- apply --tag v1.0.0
ok "a refused apply leaves plugin.json alone" \
  "$([ "$(jq -r .version "$TMP/$PJ")" = 1.0.0 ] && echo true || echo false)"

fixture
touch_plugin x "feat(plugin): change"
printf '{"name": "nightgauge", "version": "one"}\n' >"$TMP/$PJ"
commit "chore: bad version"
expect "apply refuses a version that is not X.Y.Z" 1 "" "must be X.Y.Z" -- apply --tag v1.0.0
printf 'not json' >"$TMP/$PJ"
commit "chore: not json"
expect "apply could not run on a plugin.json that is not JSON" 2 "" "is not JSON" -- apply --tag v1.0.0

fixture
echo x >"$TMP/README.md"
commit "docs: readme"
expect "apply with no plugin commit refuses" 1 "" "nothing to bump" -- apply --tag v1.0.0

echo ""
echo "=== $PASS passed, $FAIL failed ==="
[ "$FAIL" -eq 0 ]
