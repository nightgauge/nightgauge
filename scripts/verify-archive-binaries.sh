#!/usr/bin/env bash
# Prove each GoReleaser archive carries the exact bin/ binary that the VSIX of
# the same target bundles (#3064), and that no archive ships skills/ (#3798).
#
# Usage:
#   verify-archive-binaries.sh DIST_DIR BIN_DIR GIT_REF
#
# Run it from inside the repository. GIT_REF (release.yml and staging.yml pass
# the commit they built) must resolve to a commit here; it is checked so the
# workflow call, pinned by cmd/release-dwarf-check, stays a single contract.
#
# For darwin_arm64, darwin_amd64 and linux_amd64, extracts `nightgauge` from
# DIST_DIR/nightgauge_*_<os>_<arch>.tar.gz and compares its sha256 with
# BIN_DIR/nightgauge-<os>-<arch>. release.yml signs bin/ with the Developer ID,
# so a mismatch means an archive shipped a binary other than the signed one.
#
# No archive may carry skills/: VirusTotal's script analysis flagged the
# rc.11 tarballs that did (#3798). Tarball and Homebrew installs resolve stage
# skills from the Claude plugin instead.
#
# Exit codes:
#   0  every archive binary matches bin/ and no archive ships skills/
#   1  at least one archive binary differs (both digests are printed), or an
#      archive ships a skills/ path (the archive is named)
#   2  HARNESS ERROR: an archive or binary is missing, ambiguous or unreadable,
#      an archive cannot be listed, or GIT_REF does not resolve to a commit,
#      so nothing was asserted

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

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum -- "$1" | cut -d' ' -f1
  else
    shasum -a 256 -- "$1" | cut -d' ' -f1
  fi
}

WORK="$(mktemp -d)" || harness "mktemp failed"
trap 'rm -rf "$WORK"' EXIT

TARGETS=(darwin_arm64 darwin_amd64 linux_amd64)
BIN_MISMATCH=0
SKILLS_PRESENT=0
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
  if grep -qE '^(\./)?skills(/|$)' <<<"$listing"; then
    echo "::error::$(basename "$archive") ships skills/; release archives must not carry it (#3798)"
    SKILLS_PRESENT=1
  fi
done

if (( BIN_MISMATCH )); then
  echo "::error::release archives do not carry the signed bin/ binaries (#3064)"
fi
if (( BIN_MISMATCH || SKILLS_PRESENT )); then
  exit 1
fi
echo "All archive binaries match bin/ and no archive ships skills/."
