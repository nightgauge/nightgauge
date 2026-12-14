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
# Each darwin archive must carry nightgauge-notifier.app whose executable is
# byte-identical to the signed BIN_DIR/nightgauge-notifier.app; the linux
# archive must not carry it (#3249). Hook banners on macOS need that app. The
# archived bundle must keep Contents/Info.plist and its _CodeSignature seal; on
# macOS it must pass `codesign --verify --deep --strict` and carry the same
# TeamIdentifier as the archived nightgauge (#4103). On every OS the bundle
# must carry the non-empty Contents/Resources file its Info.plist names as
# CFBundleIconFile (#4110). Off macOS the codesign checks are skipped with a
# notice; the structural checks, the icon included, still run.
#
# No archive may carry skills/: VirusTotal's script analysis flagged the
# rc.11 tarballs that did (#3798). Tarball and Homebrew installs resolve stage
# skills from the Claude plugin instead.
#
# Exit codes:
#   0  every archive binary matches bin/, each darwin archive carries an
#      intact, verifying notifier app, and no archive ships skills/
#   1  at least one archive binary differs (both digests are printed), an
#      archive ships a skills/ path (the archive is named), or a darwin archive
#      lacks the signed notifier app, its bundle is incomplete or lacks its
#      CFBundleIconFile resource or names no usable one, fails
#      codesign verification or is signed by another team than nightgauge,
#      or the linux archive carries one
#   2  HARNESS ERROR: an archive or binary is missing, ambiguous or unreadable,
#      an archive cannot be listed, codesign is missing on macOS, a binary
#      Info.plist cannot be parsed (binary without plutil), or
#      GIT_REF does not resolve to a commit,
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

NOTIFIER_APP="nightgauge-notifier.app"
TEAM_RE='^TeamIdentifier='
BPLIST_MAGIC=bplist
IS_DARWIN=0
if [[ "$(uname -s)" == Darwin ]]; then
  IS_DARWIN=1
  command -v codesign >/dev/null 2>&1 || harness "codesign not found on macOS; cannot verify the notifier signature"
else
  echo "notice: codesign checks skipped (not macOS); bundle structure is still checked"
fi

# team_of PATH: the TeamIdentifier codesign reports ("not set" when ad-hoc),
# or nothing when PATH is unsigned. An ad-hoc pair compares equal on purpose:
# staging without credentials signs ad-hoc, and release.yml's
# `sign-macos-binaries.sh --require-team` already asserts which team signed.
team_of() {
  local out
  out="$(codesign -dv -- "$1" 2>&1)" || return 0
  sed -n "/${TEAM_RE}/{s///p;q;}" <<<"$out"
}

# bundle_icon_name PLIST: the CFBundleIconFile string, or nothing when the key
# is absent. plutil when present (reads XML and binary); otherwise parse the
# XML plist. A plist plutil cannot parse, or a binary plist without plutil,
# cannot be read: HARNESS ERROR. Callers run it in $(...), so harness exits
# only that subshell and the caller must propagate the status.
bundle_icon_name() {
  if command -v plutil >/dev/null 2>&1; then
    plutil -lint -s -- "$1" >/dev/null 2>&1 || harness "plutil cannot parse $1"
    plutil -extract CFBundleIconFile raw -o - -- "$1" 2>/dev/null || true
    return
  fi
  [[ "$(head -c "${#BPLIST_MAGIC}" -- "$1")" == "$BPLIST_MAGIC" ]] &&
    harness "cannot read binary plist $1 without plutil"
  tr -d '\n\r' < "$1" |
    sed -n 's#.*<key>CFBundleIconFile</key>[[:space:]]*<string>\([^<]*\)</string>.*#\1#p'
}

# check_notifier_bundle ARCHIVE DIR: the archived app is a whole signed bundle
# (#4103): Info.plist, the seal and the CFBundleIconFile resource (#4110) are
# present, and on macOS it passes
# `codesign --verify --deep --strict` under the archived nightgauge's team.
check_notifier_bundle() {
  local archive="$1" dir="$2" name app f icon
  name="$(basename "$archive")"
  app="$dir/$NOTIFIER_APP"
  tar -xzf "$archive" -C "$dir" "$NOTIFIER_APP" 2>/dev/null ||
    harness "could not extract $NOTIFIER_APP from $archive"
  for f in Contents/Info.plist Contents/_CodeSignature/CodeResources; do
    if [[ ! -f "$app/$f" ]]; then
      echo "::error::$name carries $NOTIFIER_APP without $f; the bundle is not intact (#4103)"
      NOTIFIER_BAD=1
      return
    fi
  done
  icon="$(bundle_icon_name "$app/Contents/Info.plist")" || exit $?
  # The value comes from the archive: never echo a rejected one into the
  # ::error:: command channel.
  if [[ -z "$icon" || "$icon" == */* || "$icon" == .* || "$icon" == *[[:cntrl:]]* ]]; then
    echo "::error::$name: $NOTIFIER_APP Info.plist names no usable CFBundleIconFile (absent, a path, a dotfile or control characters) (#4110)"
    NOTIFIER_BAD=1
    return
  fi
  if [[ ! -s "$app/Contents/Resources/$icon" ]]; then
    echo "::error::$name carries $NOTIFIER_APP without its icon Contents/Resources/$icon (CFBundleIconFile) (#4110)"
    NOTIFIER_BAD=1
    return
  fi
  if (( ! IS_DARWIN )); then
    echo "ok   $name notifier bundle is intact (icon $icon)"
    return
  fi
  local out app_team bin_team
  if ! out="$(codesign --verify --deep --strict -- "$app" 2>&1)"; then
    echo "::error::$name: codesign --verify --deep --strict failed on $NOTIFIER_APP: $out"
    NOTIFIER_BAD=1
    return
  fi
  app_team="$(team_of "$app")"
  bin_team="$(team_of "$dir/nightgauge")"
  if [[ -z "$app_team" || "$app_team" != "$bin_team" ]]; then
    echo "::error::$name: $NOTIFIER_APP is signed by team '${app_team:-none}', nightgauge by '${bin_team:-none}'; they must match (#4103)"
    NOTIFIER_BAD=1
    return
  fi
  echo "ok   $name notifier bundle verifies (--deep --strict), team $app_team matches nightgauge"
}

TARGETS=(darwin_arm64 darwin_amd64 linux_amd64)
BIN_MISMATCH=0
SKILLS_PRESENT=0
NOTIFIER_BAD=0
NOTIFIER_EXE="$NOTIFIER_APP/Contents/MacOS/nightgauge-notifier"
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

  if [[ "$os" == darwin ]]; then
    [[ -f "$BIN_DIR/$NOTIFIER_EXE" ]] ||
      harness "missing $BIN_DIR/$NOTIFIER_EXE (did 'make darwin-notifier' run?)"
    if tar -xzf "$archive" -C "$WORK/$target" "$NOTIFIER_EXE" 2>/dev/null; then
      got="$(sha256 "$WORK/$target/$NOTIFIER_EXE")"
      want="$(sha256 "$BIN_DIR/$NOTIFIER_EXE")"
      if [[ -n "$got" && "$got" == "$want" ]]; then
        echo "ok   $(basename "$archive") carries the signed nightgauge-notifier.app ($got)"
      else
        echo "::error::$(basename "$archive") carries a notifier other than $BIN_DIR/$NOTIFIER_EXE: archive $got, bin $want"
        NOTIFIER_BAD=1
      fi
      check_notifier_bundle "$archive" "$WORK/$target"
    else
      echo "::error::$(basename "$archive") lacks $NOTIFIER_EXE; macOS hook banners need it (#3249)"
      NOTIFIER_BAD=1
    fi
  elif grep -qE '^(\./)?nightgauge-notifier\.app(/|$)' <<<"$listing"; then
    echo "::error::$(basename "$archive") ships nightgauge-notifier.app; only darwin archives may (#3249)"
    NOTIFIER_BAD=1
  fi
done

if (( BIN_MISMATCH )); then
  echo "::error::release archives do not carry the signed bin/ binaries (#3064)"
fi
if (( BIN_MISMATCH || SKILLS_PRESENT || NOTIFIER_BAD )); then
  exit 1
fi
echo "All archive binaries match bin/, darwin archives carry the signed, intact notifier, and no archive ships skills/."
