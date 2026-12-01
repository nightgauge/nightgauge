#!/usr/bin/env bash
# Prove each GoReleaser archive carries the exact bin/ binary that the VSIX of
# the same target bundles (#3064), and the exact skills/ tree of the commit it
# was built from (#3774).
#
# Usage:
#   verify-archive-binaries.sh DIST_DIR BIN_DIR GIT_REF
#
# Run it from inside the repository: GIT_REF (release.yml and staging.yml pass
# the commit they built) is resolved there.
#
# For darwin_arm64, darwin_amd64 and linux_amd64, extracts `nightgauge` from
# DIST_DIR/nightgauge_*_<os>_<arch>.tar.gz and compares its sha256 with
# BIN_DIR/nightgauge-<os>-<arch>. release.yml signs bin/ with the Developer ID,
# so a mismatch means an archive shipped a binary other than the signed one.
#
# Each archive must also carry skills/ at its root, identical to skills/ in
# GIT_REF's git tree (`git archive`), not the working-tree directory: the
# binary renders stage skills from <exe dir>/skills, so an archive without it
# cannot run a stage, and one with another tree runs skills the commit never
# reviewed. A gitignored or untracked file GoReleaser picked up from disk is
# therefore drift. The two trees are compared as manifests of path, entry type
# (file or symlink), exec bit and content (sha256, or the link target), which is
# everything git records about a file.
#
# Exit codes:
#   0  every archive binary and skills/ tree is identical to its source
#   1  at least one archive binary differs (both digests are printed), or an
#      archive lacks skills/ or carries a skills/ tree other than GIT_REF's
#      (the manifest diff names each extra, missing, edited or re-moded file)
#   2  HARNESS ERROR: an archive or binary is missing, ambiguous or unreadable,
#      GIT_REF does not resolve to a commit or has no skills/, or a skills/ tree
#      cannot be listed, extracted or hashed, so nothing was asserted

set -uo pipefail

harness() { echo "HARNESS ERROR: $*" >&2; exit 2; }

[[ $# -eq 3 ]] || harness "usage: verify-archive-binaries.sh DIST_DIR BIN_DIR GIT_REF"
DIST_DIR="$1"
BIN_DIR="$2"
GIT_REF="$3"
[[ -d "$DIST_DIR" ]] || harness "dist directory not found: $DIST_DIR"
[[ -d "$BIN_DIR" ]] || harness "bin directory not found: $BIN_DIR"
git rev-parse --verify --quiet "${GIT_REF}^{commit}" >/dev/null ||
  harness "git ref does not resolve to a commit here: $GIT_REF"

# sha256_files FILE...: one hasher invocation for every FILE, one
# `digest  name` line per argument, in argument order.
sha256_files() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum -- "$@"
  else
    shasum -a 256 -- "$@"
  fi
}

sha256() { sha256_files "$1" | cut -d' ' -f1; }

WORK="$(mktemp -d)" || harness "mktemp failed"
trap 'rm -rf "$WORK"' EXIT

# manifest DIR: one sorted line per file or symlink under DIR/skills —
# `path<TAB>type<TAB>exec<TAB>digest`. Every regular file is hashed in one
# batched hasher call; digests map to files by argument order. Fails when an
# entry cannot be hashed.
manifest() {
  local dir="$1" path type exec digest list hashes line i=0
  local -a files=() digests=()
  list="$(mktemp "$WORK/list.XXXXXX")" || return 1
  ( cd "$dir" && find skills \( -type f -o -type l \) -print ) | LC_ALL=C sort >"$list" || return 1
  while IFS= read -r path; do
    [[ -L "$dir/$path" ]] || files+=("$path")
  done <"$list"
  if (( ${#files[@]} )); then
    hashes="$(mktemp "$WORK/hash.XXXXXX")" || return 1
    ( cd "$dir" && sha256_files "${files[@]}" ) >"$hashes" 2>"$WORK/hash.err" || {
      cat "$WORK/hash.err" >&2; return 1; }
    while IFS= read -r line; do
      # Both hashers prefix a line with \ when the name holds \ or a newline.
      line="${line#\\}"
      digest="${line%% *}"
      [[ -n "$digest" ]] || return 1
      digests+=("$digest")
    done <"$hashes"
    (( ${#digests[@]} == ${#files[@]} )) || return 1
  fi
  while IFS= read -r path; do
    if [[ -L "$dir/$path" ]]; then
      type=l; exec=-
      digest="$(readlink "$dir/$path")" || return 1
    else
      type=f; exec=-
      [[ -x "$dir/$path" ]] && exec=x
      digest="${digests[i]}"; i=$(( i + 1 ))
    fi
    printf '%s\t%s\t%s\t%s\n' "$path" "$type" "$exec" "$digest"
  done <"$list"
}

mkdir -p "$WORK/expected"
git archive --format=tar "$GIT_REF" skills 2>"$WORK/git.err" | tar -xpf - -C "$WORK/expected" ||
  harness "could not read skills/ from $GIT_REF: $(cat "$WORK/git.err")"
[[ -n "$(find "$WORK/expected/skills" \( -type f -o -type l \) -print -quit 2>/dev/null)" ]] ||
  harness "skills/ is empty at $GIT_REF (nothing to compare against)"
manifest "$WORK/expected" > "$WORK/expected.manifest" ||
  harness "could not hash skills/ from $GIT_REF"

TARGETS=(darwin_arm64 darwin_amd64 linux_amd64)
BIN_MISMATCH=0
SKILLS_MISMATCH=0
shopt -s nullglob
for target in "${TARGETS[@]}"; do
  os="${target%_*}"
  arch="${target#*_}"
  archives=("$DIST_DIR"/nightgauge_*_"${os}_${arch}".tar.gz)
  (( ${#archives[@]} == 1 )) ||
    harness "expected one nightgauge_*_${os}_${arch}.tar.gz in $DIST_DIR, found ${#archives[@]}"
  archive="${archives[0]}"
  bin="$BIN_DIR/nightgauge-${os}-${arch}"
  [[ -f "$bin" ]] || harness "missing $bin (did 'make build-all' run?)"

  mkdir -p "$WORK/$target"
  tar -xzf "$archive" -C "$WORK/$target" nightgauge 2>/dev/null ||
    harness "no 'nightgauge' binary inside $archive"

  got="$(sha256 "$WORK/$target/nightgauge")"
  want="$(sha256 "$bin")"
  [[ -n "$got" && -n "$want" ]] || harness "could not hash $archive or $bin"
  if [[ "$got" == "$want" ]]; then
    echo "ok   $(basename "$archive") == $(basename "$bin") ($got)"
  else
    echo "::error::$(basename "$archive") carries a binary other than $bin: archive $got, bin $want"
    BIN_MISMATCH=1
  fi

  listing="$(tar -tzf "$archive" 2>"$WORK/tar.err")" ||
    harness "could not list $archive: $(cat "$WORK/tar.err")"
  if ! grep -q '^skills/' <<<"$listing"; then
    echo "::error::$(basename "$archive") does not ship skills/ (#3774)"
    SKILLS_MISMATCH=1
    continue
  fi
  tar -xzpf "$archive" -C "$WORK/$target" skills 2>"$WORK/tar.err" ||
    harness "could not extract skills/ from $archive: $(cat "$WORK/tar.err")"
  manifest "$WORK/$target" > "$WORK/$target.manifest" ||
    harness "could not hash skills/ from $archive"
  # diff exits 1 for a difference and 2 when it could not compare; only the
  # first is an assertion. Lines are path, type, exec bit, digest.
  drift="$(diff "$WORK/expected.manifest" "$WORK/$target.manifest" 2>&1)"
  rc=$?
  case "$rc" in
    0) echo "ok   $(basename "$archive") skills/ == $GIT_REF:skills" ;;
    1)
      echo "::error::$(basename "$archive") ships a skills/ tree other than $GIT_REF:skills (#3774):"
      echo "(< only in $GIT_REF, > only in the archive; path, type, exec bit, digest)"
      printf '%s\n' "$drift"
      SKILLS_MISMATCH=1
      ;;
    *) harness "could not compare $GIT_REF:skills with skills/ from $archive: $drift" ;;
  esac
done

if (( BIN_MISMATCH )); then
  echo "::error::release archives do not carry the signed bin/ binaries (#3064)"
fi
if (( SKILLS_MISMATCH )); then
  echo "::error::release archives do not ship the commit's skills/ tree (#3774)"
fi
if (( BIN_MISMATCH || SKILLS_MISMATCH )); then
  exit 1
fi
echo "All archive binaries match bin/ and every archive ships $GIT_REF:skills."
