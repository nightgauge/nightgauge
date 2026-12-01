#!/usr/bin/env bash
# Prove each GoReleaser archive carries the exact bin/ binary that the VSIX of
# the same target bundles (#3064), and the exact skills/ tree of the checkout
# it was built from (#3774).
#
# Usage:
#   verify-archive-binaries.sh DIST_DIR BIN_DIR SKILLS_SRC
#
# For darwin_arm64, darwin_amd64 and linux_amd64, extracts `nightgauge` from
# DIST_DIR/nightgauge_*_<os>_<arch>.tar.gz and compares its sha256 with
# BIN_DIR/nightgauge-<os>-<arch>. release.yml signs bin/ with the Developer ID,
# so a mismatch means an archive shipped a binary other than the signed one.
#
# Each archive must also carry skills/ at its root, recursively identical to
# SKILLS_SRC (the tag's skills/): the binary renders stage skills from
# <exe dir>/skills, so an archive without it cannot run a stage, and one with
# another tree runs skills the tag never reviewed.
#
# Exit codes:
#   0  every archive binary and skills/ tree is byte-identical to its source
#   1  at least one archive binary differs (both digests are printed), or an
#      archive lacks skills/ or carries a skills/ tree other than SKILLS_SRC
#   2  HARNESS ERROR: an archive, binary or SKILLS_SRC is missing, ambiguous,
#      empty or unreadable (including a skills/ that cannot be listed, extracted
#      or compared), so nothing was asserted

set -uo pipefail

harness() { echo "HARNESS ERROR: $*" >&2; exit 2; }

[[ $# -eq 3 ]] || harness "usage: verify-archive-binaries.sh DIST_DIR BIN_DIR SKILLS_SRC"
DIST_DIR="$1"
BIN_DIR="$2"
SKILLS_SRC="$3"
[[ -d "$DIST_DIR" ]] || harness "dist directory not found: $DIST_DIR"
[[ -d "$BIN_DIR" ]] || harness "bin directory not found: $BIN_DIR"
[[ -d "$SKILLS_SRC" ]] || harness "skills directory not found: $SKILLS_SRC"
[[ -n "$(find "$SKILLS_SRC" -type f -print -quit)" ]] ||
  harness "skills directory is empty: $SKILLS_SRC (nothing to compare against)"

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  else
    shasum -a 256 "$1" | cut -d' ' -f1
  fi
}

WORK="$(mktemp -d)" || harness "mktemp failed"
trap 'rm -rf "$WORK"' EXIT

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
  tar -xzf "$archive" -C "$WORK/$target" skills 2>"$WORK/tar.err" ||
    harness "could not extract skills/ from $archive: $(cat "$WORK/tar.err")"
  # diff exits 1 for a difference and 2 when it could not compare; only the
  # first is an assertion.
  drift="$(diff -rq "$SKILLS_SRC" "$WORK/$target/skills" 2>&1)"
  rc=$?
  case "$rc" in
    0) echo "ok   $(basename "$archive") skills/ == $SKILLS_SRC" ;;
    1)
      echo "::error::$(basename "$archive") ships a skills/ tree other than $SKILLS_SRC (#3774):"
      printf '%s\n' "$drift"
      SKILLS_MISMATCH=1
      ;;
    *) harness "could not compare $SKILLS_SRC with skills/ from $archive: $drift" ;;
  esac
done

if (( BIN_MISMATCH )); then
  echo "::error::release archives do not carry the signed bin/ binaries (#3064)"
fi
if (( SKILLS_MISMATCH )); then
  echo "::error::release archives do not ship the tag's skills/ tree (#3774)"
fi
if (( BIN_MISMATCH || SKILLS_MISMATCH )); then
  exit 1
fi
echo "All archive binaries match bin/ and every archive ships $SKILLS_SRC."
