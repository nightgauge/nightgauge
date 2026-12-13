#!/usr/bin/env bash
#
# check-doc-script-refs.sh — tracked Markdown cites only scripts that exist
# (#3780).
#
# Scans `git ls-files '*.md'`, skipping every CHANGELOG.md (append-only
# history). URLs are stripped, then each `scripts/...` or `docker/...` path is
# resolved against the citing file's directory and each ancestor up to the
# root, after dropping a leading `./` and a leading `$VAR/` or `${VAR}/`. A path
# resolves only to what git tracks (a tracked file, or a directory holding one),
# never to the working tree: an untracked or gitignored file is absent from the
# clean checkout CI runs on (#3936). `.` and `..` segments are normalised. A path
# that resolves nowhere must match a glob in the allowlist
# (configs/doc-script-refs-allowlist.txt); an allowlist glob no citation
# matches is stale and also fails.
#
# CHECK_DOC_SCRIPT_REFS_ROOT and CHECK_DOC_SCRIPT_REFS_ALLOWLIST point the
# check at another tree and allowlist (the self-test uses both).
#
# A second class covers any other path-like shell citation (#3944): a token
# holding a `/` and ending in `.sh` at a word boundary, such as
# `hooks/lib/guard.sh`. Absolute (`/tmp/x.sh`) and home (`~/x.sh`) paths are
# machine paths, not citations; a bare single name (`common.sh`) is not a
# citation either. Such a token resolves by the same ancestor walk, or when a
# tracked path ends in `/<token>` (plugin-relative shorthand). Markdown under a
# `testdata/` directory is a test fixture and is skipped, except README.md.
#
# Exit codes: 0 every citation resolves; 1 a violation was found (each named on
# stderr as VIOLATION:); 2 the check could not run (HARNESS ERROR:).
set -uo pipefail

ROOT="${CHECK_DOC_SCRIPT_REFS_ROOT:-$(cd "$(dirname "$0")/.." && pwd)}"
ALLOWLIST="${CHECK_DOC_SCRIPT_REFS_ALLOWLIST:-$ROOT/configs/doc-script-refs-allowlist.txt}"

cannot_run() {
  echo "HARNESS ERROR: check-doc-script-refs: $*" >&2
  exit 2
}

git -C "$ROOT" rev-parse --is-inside-work-tree >/dev/null 2>&1 \
  || cannot_run "$ROOT is not a git work tree"
[ -r "$ALLOWLIST" ] || cannot_run "allowlist $ALLOWLIST is unreadable"

GLOBS=()
while IFS= read -r line || [ -n "$line" ]; do
  line="${line%%#*}"
  line="${line//[[:space:]]/}"
  [ -n "$line" ] && GLOBS+=("$line")
done <"$ALLOWLIST"
USED=$'\n'

URL_RE='[a-zA-Z]+://[^[:space:])>]*'
# shellcheck disable=SC2016 # literal $ and {} in the character class
TOKEN_RE='[A-Za-z0-9_.~${}/-]*(scripts|docker)/[A-Za-z0-9_./-]*[A-Za-z0-9_]'
# shellcheck disable=SC2016 # literal $ and {} in the character class
SH_RE='[A-Za-z0-9_.~${}/-]*/[A-Za-z0-9_.-]*[A-Za-z0-9_]\.sh([^A-Za-z0-9_]|$)'

# Every tracked file plus each of its ancestor directories (#3936), and every
# multi-segment proper path suffix of a tracked *.sh file (#3944).
declare -A TRACKED=()
declare -A SUFFIX=()
TRACKED_LIST="$(git -C "$ROOT" -c core.quotePath=off ls-files)" \
  || cannot_run "git ls-files exited $?"
SUFFIX_LIST="$(printf '%s\n' "$TRACKED_LIST" | awk -F/ '
  NF > 2 && /\.sh$/ { p = $NF; for (i = NF - 1; i >= 2; i--) { p = $i "/" p; print p } }')" \
  || cannot_run "listing tracked suffixes failed"
while IFS= read -r p; do
  [ -n "$p" ] && SUFFIX["$p"]=1
done <<<"$SUFFIX_LIST"
unset SUFFIX_LIST
TRACKED_LIST="$(printf '%s\n' "$TRACKED_LIST" | awk -F/ '
  NF { p = $1; if (!(p in seen)) { seen[p]; print p }
       for (i = 2; i <= NF; i++) { p = p "/" $i; if (!(p in seen)) { seen[p]; print p } } }')" \
  || cannot_run "listing tracked directories failed"
while IFS= read -r p; do
  [ -n "$p" ] && TRACKED["$p"]=1
done <<<"$TRACKED_LIST"
unset TRACKED_LIST

# normalize path — drops empty and `.` segments and applies `..`; sets NORM.
# Returns 1 when a `..` escapes the root.
normalize() {
  local seg parts=() out=()
  IFS=/ read -ra parts <<<"$1"
  for seg in "${parts[@]}"; do
    case "$seg" in
      "" | .) ;;
      ..) [ "${#out[@]}" -gt 0 ] || return 1; unset 'out[${#out[@]}-1]' ;;
      *) out+=("$seg") ;;
    esac
  done
  local IFS=/
  NORM="${out[*]}"
}

# check_cand file lineno candidate — allowlist or report an unresolved citation.
check_cand() {
  local g allowed=0
  for g in "${GLOBS[@]}"; do
    # shellcheck disable=SC2053 # glob match is intended
    if [[ "$3" == $g ]]; then
      case "$USED" in *$'\n'"$g"$'\n'*) ;; *) USED+="$g"$'\n' ;; esac
      allowed=1
    fi
  done
  [ "$allowed" = 1 ] && return 0
  echo "VIOLATION: $1:$2: cites missing $3" >&2
  violations=$((violations + 1))
}

strip_var() { # sets CAND from a token: drops ./ and a leading $VAR/ or ${VAR}/
  CAND="${1#./}"
  if [[ "$CAND" =~ ^(\$\{[A-Za-z_][A-Za-z0-9_]*\}|\$[A-Za-z_][A-Za-z0-9_]*)/(.*)$ ]]; then
    CAND="${BASH_REMATCH[2]}"
  fi
  CAND="${CAND#./}"
}

resolves() { # citing-dir candidate
  local dir="$1" cand="$2"
  while :; do
    if normalize "${dir:+$dir/}$cand" && [ -n "$NORM" ] && [ -n "${TRACKED[$NORM]:-}" ]; then
      return 0
    fi
    [ -z "$dir" ] && return 1
    case "$dir" in */*) dir="${dir%/*}" ;; *) dir="" ;; esac
  done
}

MATCHES="$(mktemp)" || cannot_run "mktemp failed"
trap 'rm -f "$MATCHES"' EXIT
# One pass over the tracked Markdown; exit 1 means no line matched.
git -C "$ROOT" grep -n -I -E 'scripts/|docker/|\.sh([^A-Za-z0-9_]|$)' -- '*.md' >"$MATCHES"
rc=$?
[ "$rc" -le 1 ] || cannot_run "git grep exited $rc"

violations=0
while IFS= read -r hit || [ -n "$hit" ]; do
  file="${hit%%:*}"
  rest="${hit#*:}"
  lineno="${rest%%:*}"
  text="${rest#*:}"
  [ "${file##*/}" = CHANGELOG.md ] && continue
  case "/$file" in */testdata/*) [ "${file##*/}" = README.md ] || continue ;; esac
  dir=""
  case "$file" in */*) dir="${file%/*}" ;; esac
  while [[ "$text" =~ $URL_RE ]]; do
    text="${text/"${BASH_REMATCH[0]}"/ }"
  done
  shtext="$text"
  # ${NAME:-x}, ${NAME#x} and similar expansions stand for the variable: reduce
  # each to ${NAME} so strip_var drops it like a plain prefix.
  while [[ "$shtext" =~ \$\{([A-Za-z_][A-Za-z0-9_]*)[:#%/^,][^}]*\} ]]; do
    shtext="${shtext/"${BASH_REMATCH[0]}"/"\${${BASH_REMATCH[1]}}"}"
  done
  while [[ "$text" =~ $TOKEN_RE ]]; do
    tok="${BASH_REMATCH[0]}"
    text="${text#*"$tok"}"
    # scripts/docker must begin the token or follow a `/`.
    [[ "$tok" =~ (^|/)(scripts|docker)/ ]] || continue
    strip_var "$tok"
    resolves "$dir" "$CAND" && continue
    check_cand "$file" "$lineno" "$CAND"
  done
  while [[ "$shtext" =~ $SH_RE ]]; do
    tok="${BASH_REMATCH[0]}"
    pre="${shtext%%"$tok"*}"
    shtext="${shtext#*"$tok"}"
    tok="${tok%[^A-Za-z0-9_]}"
    # A quoted variable prefix ("${VAR}"/x.sh, "$VAR"/x.sh) makes the token
    # relative to that variable, not an absolute path.
    if [[ "$tok" == /* && "$pre" =~ \$(\{[A-Za-z_][A-Za-z0-9_]*\}|[A-Za-z_][A-Za-z0-9_]*)[\"\']$ ]]; then
      tok="${tok#/}"
    fi
    # Class 1 owns scripts/ and docker/; absolute and home paths are machine paths.
    [[ "$tok" =~ (^|/)(scripts|docker)/ ]] && continue
    case "$tok" in /* | "~"*) continue ;; esac
    strip_var "$tok"
    [[ "$CAND" == */* ]] || continue
    resolves "$dir" "$CAND" && continue
    case "/$CAND/" in */../*) ;; *) [ -n "${SUFFIX[$CAND]:-}" ] && continue ;; esac
    check_cand "$file" "$lineno" "$CAND"
  done
done <"$MATCHES"

for g in "${GLOBS[@]}"; do
  if [[ "$USED" != *$'\n'"$g"$'\n'* ]]; then
    echo "VIOLATION: $ALLOWLIST: stale entry $g matches no citation" >&2
    violations=$((violations + 1))
  fi
done

if [ "$violations" -gt 0 ]; then
  echo "check-doc-script-refs: $violations violation(s); fix the path, or add a glob" \
    "with a reason to ${ALLOWLIST#"$ROOT"/}" >&2
  exit 1
fi
echo "check-doc-script-refs: every scripts/, docker/ and *.sh citation resolves"
