#!/usr/bin/env bash
#
# plugin-version-bump.sh — the plugin-version bump release.yml proposes after a
# stable release (docs/GIT_WORKFLOW.md § Changelog, #3738).
#
# A stable tag cut on a release candidate older than main leaves main red on
# `check-plugin-version.sh --main-build`: plugin files changed after the tag,
# and plugin.json still carries the tag's version. The fix is mechanical, so
# release.yml's plugin-bump job opens it. This script holds every decision;
# the workflow only looks up the open pull request, pushes and calls gh.
# Run it from a checkout of main with full history and tags.
#
# Commands:
#   plugin-version-bump.sh decide --tag vX.Y.Z [--open-pr N]
#       Runs check-plugin-version.sh --main-build and prints one word:
#         not-needed  the gate passes (including a plugin version already
#                     ahead of the tag)
#         needed      plugin files changed since vX.Y.Z and the version did
#                     not, and no bump pull request is open
#         update      the same, with bump pull request N already open
#         stale       main's newest stable tag is newer than vX.Y.Z: main is
#                     judged against that tag, whose own release run proposes
#                     any bump, so this one proposes none
#       Any other violation is not a bump case: exit 1 with the gate's output.
#   plugin-version-bump.sh apply --tag vX.Y.Z
#       Bumps the patch of plugin.json's version, adds a `### Changed` entry
#       under `## [Unreleased]` in CHANGELOG.md naming the new version and
#       every commit that changed the plugin since vX.Y.Z, and commits both
#       files (subject: the PR title; body: those commits). Then check-plugin-version.sh --main-build and check-changelog.sh
#       must pass, else exit 1. Prints the new version.
#   plugin-version-bump.sh branch
#       Prints the bump pull request's head branch.
#
# Exit codes: 0 done (the word or version on stdout); 1 not a bump case, or
# the bump did not satisfy the gates (named on stderr); 2 usage error, or the
# script could not run (HARNESS ERROR).
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$REPO_ROOT" || exit 2

BRANCH="chore/plugin-version-bump-after-release"
PLUGIN_DIR="claude-plugins/nightgauge"
PLUGIN_JSON="$PLUGIN_DIR/.claude-plugin/plugin.json"
CHANGELOG="CHANGELOG.md"
SEMVER_RE='^[0-9]+\.[0-9]+\.[0-9]+$'

usage() {
  sed -n '2,/^set -uo/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//' >&2
  exit 2
}

cannot_run() { echo "HARNESS ERROR: plugin-version-bump: $1" >&2; exit 2; }
refuse() { echo "plugin-version-bump: $1" >&2; exit 1; }

CMD="${1:-}"
[ $# -gt 0 ] && shift
TAG=""
OPEN_PR=""
while [ $# -gt 0 ]; do
  case "$1" in
    --tag) TAG="${2:-}"; shift 2 || usage ;;
    --open-pr) OPEN_PR="${2:-}"; shift 2 || usage ;;
    -h|--help) usage ;;
    *) echo "plugin-version-bump: unknown argument: $1" >&2; usage ;;
  esac
done

# semver_lt A B — true when X.Y.Z A sorts strictly before B (no sort -V: bash
# 3.2 on macOS).
semver_lt() {
  local a1 a2 a3 b1 b2 b3
  IFS=. read -r a1 a2 a3 <<<"$1"
  IFS=. read -r b1 b2 b3 <<<"$2"
  if [ "$((10#$a1))" -ne "$((10#$b1))" ]; then [ "$((10#$a1))" -lt "$((10#$b1))" ]; return; fi
  if [ "$((10#$a2))" -ne "$((10#$b2))" ]; then [ "$((10#$a2))" -lt "$((10#$b2))" ]; return; fi
  [ "$((10#$a3))" -lt "$((10#$b3))" ]
}

# tag_state — the tag is a stable vX.Y.Z in this clone; prints "current" when
# it is the newest stable tag (the one the gate judges main against), else
# "stale".
tag_state() {
  [ "${TAG:0:1}" = "v" ] && [[ "${TAG#v}" =~ $SEMVER_RE ]] ||
    cannot_run "--tag expects a stable vX.Y.Z, got '${TAG:-<none>}'"
  local t v newest=""
  while IFS= read -r t; do
    v="${t#v}"
    [[ "$v" =~ $SEMVER_RE ]] || continue
    if [ -z "$newest" ] || semver_lt "$newest" "$v"; then newest="$v"; fi
  done < <(git tag -l 'v*')
  [ -n "$newest" ] || cannot_run "no stable vX.Y.Z tag in this clone (git fetch --tags)"
  git rev-parse -q --verify "refs/tags/$TAG" >/dev/null ||
    cannot_run "tag $TAG is not in this clone (git fetch --tags)"
  if [ "v$newest" = "$TAG" ]; then
    echo current
  else
    echo "plugin-version-bump: main's newest stable tag is v$newest, not $TAG" >&2
    echo stale
  fi
}

decide() {
  [ -z "$OPEN_PR" ] || [[ "$OPEN_PR" =~ ^[0-9]+$ ]] ||
    cannot_run "--open-pr expects a pull request number, got '$OPEN_PR'"
  local state out rc violations
  state="$(tag_state)" || exit $?
  if [ "$state" = "stale" ]; then echo "stale"; return 0; fi
  out="$(bash "$REPO_ROOT/scripts/check-plugin-version.sh" --main-build 2>&1)"
  rc=$?
  case "$rc" in
    0) echo "not-needed"; return 0 ;;
    1) ;;
    *) printf '%s\n' "$out" >&2; cannot_run "check-plugin-version.sh --main-build could not run" ;;
  esac
  violations="$(grep -c '^VIOLATION: ' <<<"$out")"
  if [ "$violations" -ne 1 ] ||
    ! grep -q "^VIOLATION: plugin files changed since $TAG but the version is still " <<<"$out"; then
    printf '%s\n' "$out" >&2
    refuse "the gate's failure is not an unbumped plugin change since $TAG, so a patch bump does not fix it"
  fi
  if [ -n "$OPEN_PR" ]; then echo "update"; else echo "needed"; fi
}

# changelog_insert <bullet-file>: CHANGELOG.md with the bullet appended to the
# `### Changed` subsection of `## [Unreleased]`, which is created, in Keep a
# Changelog order, when absent. awk reads the bullet from a file, so commit
# subjects are never interpreted by the shell or awk.
changelog_insert() {
  awk -v bf="$1" '
    BEGIN { while ((getline l < bf) > 0) bullet = bullet l "\n" }
    function fresh() { printf "### Changed\n\n%s\n", bullet; done = 1 }
    function ends(s) { return s ~ /^## / || s ~ /^\[[^]]+\]: / }
    done { print; next }
    state == 0 { print; if ($0 == "## [Unreleased]") state = 1; next }
    state == 1 {
      if ($0 == "### Changed") { print; state = 2; next }
      if (ends($0) || $0 ~ /^### (Deprecated|Removed|Fixed|Security)[[:space:]]*$/) fresh()
      print; next
    }
    state == 2 {
      if ($0 ~ /^[[:space:]]*$/) { blanks++; next }
      if (ends($0) || $0 ~ /^### /) {
        printf "%s\n", bullet; blanks = 0; done = 1; print; next
      }
      while (blanks > 0) { print ""; blanks-- }
      print; next
    }
    END {
      if (state == 1 && !done) { print ""; fresh() }
      if (state == 2 && !done) printf "%s", bullet
      if (state == 0) exit 3
    }
  ' "$CHANGELOG"
}

apply() {
  local state version major minor patch next tmp commits rc listed=""
  state="$(tag_state)" || exit $?
  [ "$state" = "current" ] ||
    refuse "$TAG is not main's newest stable tag, so main is not judged against it"
  version="$(jq -r '.version // empty' "$PLUGIN_JSON" 2>/dev/null)" ||
    cannot_run "$PLUGIN_JSON is not JSON"
  [[ "$version" =~ $SEMVER_RE ]] || refuse "$PLUGIN_JSON version must be X.Y.Z, got '${version:-<none>}'"
  IFS=. read -r major minor patch <<<"$version"
  next="$((10#$major)).$((10#$minor)).$((10#$patch + 1))"

  commits="$(git log --format='%h %s' "$TAG..HEAD" -- "$PLUGIN_DIR" .claude-plugin)" ||
    cannot_run "cannot list commits since $TAG"
  [ -n "$commits" ] || refuse "no commit changed the plugin since $TAG; nothing to bump"

  tmp="$(mktemp -d)" || cannot_run "mktemp failed"
  # shellcheck disable=SC2064 # expand now: tmp is local to this function
  trap "rm -rf '$tmp'" EXIT
  {
    echo "- The Claude plugin's version is now $next, so installed plugins receive"
    echo "  the plugin changes merged after $TAG was cut:"
    while IFS= read -r line; do
      listed="${listed:+$listed
}- $line"
      # shellcheck disable=SC2016 # literal backticks: Markdown code span
      printf '  - `%s` %s\n' "${line%% *}" "${line#* }"
    done <<<"$commits"
  } >"$tmp/bullet"

  jq --arg v "$next" '.version = $v' "$PLUGIN_JSON" >"$tmp/plugin.json" ||
    cannot_run "cannot rewrite $PLUGIN_JSON"
  changelog_insert "$tmp/bullet" >"$tmp/CHANGELOG.md"
  rc=$?
  [ "$rc" -ne 3 ] || refuse "$CHANGELOG has no '## [Unreleased]' heading"
  [ "$rc" -eq 0 ] || cannot_run "cannot rewrite $CHANGELOG"
  cp "$tmp/plugin.json" "$PLUGIN_JSON" || cannot_run "cannot write $PLUGIN_JSON"
  cp "$tmp/CHANGELOG.md" "$CHANGELOG" || cannot_run "cannot write $CHANGELOG"

  local -a ident=()
  [ -n "$(git config user.email 2>/dev/null)" ] || ident=(
    -c "user.name=github-actions[bot]"
    -c "user.email=41898282+github-actions[bot]@users.noreply.github.com"
  )
  git ${ident[@]+"${ident[@]}"} commit -q \
    -m "chore(plugin): bump plugin version to $next after $TAG" \
    -m "Plugin changes merged after $TAG:" \
    -m "$listed" -- "$PLUGIN_JSON" "$CHANGELOG" ||
    cannot_run "cannot commit the bump"

  # The gate reads the committed tree, which is why apply commits.
  bash "$REPO_ROOT/scripts/check-plugin-version.sh" --main-build >&2 ||
    refuse "check-plugin-version.sh --main-build still fails after the bump"
  bash "$REPO_ROOT/scripts/check-changelog.sh" >&2 ||
    refuse "check-changelog.sh fails after the bump"
  echo "$next"
}

case "$CMD" in
  decide) decide ;;
  apply) apply ;;
  branch) echo "$BRANCH" ;;
  -h|--help|"") usage ;;
  *) echo "plugin-version-bump: unknown command: $CMD" >&2; usage ;;
esac
