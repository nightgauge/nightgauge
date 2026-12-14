#!/usr/bin/env bash
# Self-test for scripts/build-darwin-notifier.sh (#3249). Builds the notifier
# app into a temp dir and asserts its layout, universal executable, plist keys,
# the sealed Resources icon (#4104), the missing-icon failure,
# and that a call without --title exits 2 without posting a banner. Without
# macOS or swiftc nothing can be asserted: HARNESS ERROR, exit 2.

set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SUT="$SCRIPT_DIR/build-darwin-notifier.sh"
PASS=0
FAIL=0
ok()  { echo "  ok   $1"; PASS=$(( PASS + 1 )); }
bad() { echo "  FAIL $1" >&2; FAIL=$(( FAIL + 1 )); }

[[ "$(uname -s)" == Darwin ]] || { echo "HARNESS ERROR: this suite needs macOS" >&2; exit 2; }
command -v swiftc >/dev/null 2>&1 || { echo "HARNESS ERROR: swiftc not found" >&2; exit 2; }

WORK="$(mktemp -d)" || { echo "HARNESS ERROR: mktemp failed" >&2; exit 2; }
trap 'rm -rf "$WORK"' EXIT

echo "build-darwin-notifier self-test"

bash "$SUT" "$WORK" 0.8.13-rc.6 > "$WORK/out" 2>&1
rc=$?
if [[ "$rc" == 2 ]]; then cat "$WORK/out" >&2; echo "HARNESS ERROR: build could not run" >&2; exit 2; fi
if [[ "$rc" != 0 ]]; then
  cat "$WORK/out" >&2; bad "build -> exit 0 (got $rc)"
  echo "build-darwin-notifier: $PASS passed, $FAIL failed"; exit 1
fi
APP="$WORK/nightgauge-notifier.app"
EXE="$APP/Contents/MacOS/nightgauge-notifier"
PLIST="$APP/Contents/Info.plist"

# expect LABEL TEST...: ok when TEST succeeds, bad otherwise.
expect() { local label="$1"; shift; if "$@"; then ok "$label"; else bad "$label"; fi; }
eq() { [[ "$1" == "$2" ]]; }

expect "bundle layout" test -x "$EXE" -a -f "$PLIST"
expect "universal executable" eq "$(lipo -archs "$EXE")" "x86_64 arm64"

key() { plutil -extract "$1" raw -o - "$PLIST" 2>/dev/null; }
expect "bundle id" eq "$(key CFBundleIdentifier)" com.nightgauge.notifier
expect "display name" eq "$(key CFBundleDisplayName)" Nightgauge
expect "LSUIElement" eq "$(key LSUIElement)" true
expect "version stamped" eq "$(key CFBundleShortVersionString)" 0.8.13
expect "icon key" eq "$(key CFBundleIconFile)" nightgauge.icns
expect "icon in Resources" test -f "$APP/Contents/Resources/nightgauge.icns" -a \
  -s "$APP/Contents/Resources/nightgauge.icns"
is_icns() { [[ "$(file -b "$1")" == *'Mac OS X icon'* ]]; }
expect "icon is a valid icns" is_icns "$APP/Contents/Resources/nightgauge.icns"
expect "signature seals Resources" codesign --verify --deep --strict "$APP"

# Bad argv exits 2 before Notification Center is asked anything.
for argv in "--message only" "--title only" "--message m --title"; do
  # shellcheck disable=SC2086  # deliberate word splitting into argv
  "$EXE" $argv > "$WORK/out" 2>&1
  rc=$?
  if [[ "$rc" == 2 ]] && grep -q usage "$WORK/out"; then
    ok "argv '$argv' -> exit 2, no banner"
  else
    bad "argv '$argv' -> exit 2 (got $rc)"; cat "$WORK/out" >&2
  fi
done

# A missing icon source fails the build and leaves no bundle behind (#4104).
mkdir -p "$WORK/noicon"
rc=$(NIGHTGAUGE_NOTIFIER_ICON_SRC="$WORK/none.png" bash "$SUT" "$WORK/noicon" \
  > "$WORK/out" 2>&1; echo $?)
if [[ "$rc" == 1 ]] && grep -q 'notifier icon source missing' "$WORK/out" \
   && [[ ! -e "$WORK/noicon/nightgauge-notifier.app" ]]; then
  ok "missing icon source -> exit 1, no bundle"
else
  bad "missing icon source -> exit 1, no bundle (got $rc)"; cat "$WORK/out" >&2
fi

# An icon source that is not an image fails in sips, again leaving no bundle.
printf 'not an image\n' > "$WORK/text.png"
mkdir -p "$WORK/badicon"
rc=$(NIGHTGAUGE_NOTIFIER_ICON_SRC="$WORK/text.png" bash "$SUT" "$WORK/badicon" \
  > "$WORK/out" 2>&1; echo $?)
if [[ "$rc" == 1 ]] && grep -q 'sips could not resize' "$WORK/out" \
   && [[ ! -e "$WORK/badicon/nightgauge-notifier.app" ]]; then
  ok "non-image icon source -> exit 1, no bundle"
else
  bad "non-image icon source -> exit 1, no bundle (got $rc)"; cat "$WORK/out" >&2
fi

rc=$(bash "$SUT" > /dev/null 2>&1; echo $?)
expect "no OUT_DIR -> exit 2" eq "$rc" 2

echo
echo "build-darwin-notifier: $PASS passed, $FAIL failed"
[[ "$FAIL" -eq 0 ]] || exit 1
