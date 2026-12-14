#!/usr/bin/env bash
# Build nightgauge-notifier.app, the universal (x86_64 + arm64) helper that
# posts macOS banners under the Nightgauge bundle identity (#3249).
#
# Usage: build-darwin-notifier.sh OUT_DIR [VERSION]
#
# Writes OUT_DIR/nightgauge-notifier.app with:
#   Contents/MacOS/nightgauge-notifier
#   Contents/Resources/nightgauge.icns, built with sips and iconutil from
#     packages/nightgauge/resources/nightgauge-icon.png (#4104); the self-test
#     points NIGHTGAUGE_NOTIFIER_ICON_SRC elsewhere
#   Contents/Info.plist (CFBundleShortVersionString/CFBundleVersion set to
# VERSION's numeric part when given). The result is ad-hoc signed; release and
# staging sign it with scripts/sign-macos-binaries.sh.
#
# Exit codes: 0 built; 1 the build or an assertion failed; 2 HARNESS ERROR
# (not macOS, a tool is missing, or bad arguments).

set -euo pipefail

harness() { echo "HARNESS ERROR: $*" >&2; exit 2; }

[[ $# -ge 1 && $# -le 2 ]] || harness "usage: build-darwin-notifier.sh OUT_DIR [VERSION]"
OUT_DIR="$1"
VERSION="${2:-}"
[[ "$(uname -s)" == Darwin ]] || harness "the notifier app builds only on macOS"
for tool in swiftc lipo plutil codesign sips iconutil; do
  command -v "$tool" >/dev/null 2>&1 || harness "$tool not found"
done

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SRC="$REPO/cmd/nightgauge-notifier"
ICON_SRC="${NIGHTGAUGE_NOTIFIER_ICON_SRC:-$REPO/packages/nightgauge/resources/nightgauge-icon.png}"
APP="$OUT_DIR/nightgauge-notifier.app"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

[[ -f "$ICON_SRC" && -r "$ICON_SRC" ]] ||
  { echo "ERROR: notifier icon source missing: $ICON_SRC" >&2; exit 1; }

for arch in arm64 x86_64; do
  swiftc -O -target "$arch-apple-macos12" -o "$WORK/notifier-$arch" "$SRC/main.swift"
done

# Banner icon (#4104). The source is 256 px, so no upscaled 256@2x/512 entries.
ICONSET="$WORK/nightgauge.iconset"
mkdir -p "$ICONSET"
for spec in 16:icon_16x16 32:icon_16x16@2x 32:icon_32x32 64:icon_32x32@2x \
  128:icon_128x128 256:icon_128x128@2x 256:icon_256x256; do
  sips -z "${spec%%:*}" "${spec%%:*}" "$ICON_SRC" --out "$ICONSET/${spec#*:}.png" >/dev/null ||
    { echo "ERROR: sips could not resize $ICON_SRC to ${spec%%:*} px" >&2; exit 1; }
done
iconutil -c icns -o "$WORK/nightgauge.icns" "$ICONSET" ||
  { echo "ERROR: iconutil could not build nightgauge.icns" >&2; exit 1; }
[[ -s "$WORK/nightgauge.icns" ]] ||
  { echo "ERROR: iconutil wrote no nightgauge.icns" >&2; exit 1; }

rm -rf "$APP"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"
cp "$WORK/nightgauge.icns" "$APP/Contents/Resources/nightgauge.icns"
lipo -create "$WORK/notifier-x86_64" "$WORK/notifier-arm64" \
  -output "$APP/Contents/MacOS/nightgauge-notifier"
cp "$SRC/Info.plist" "$APP/Contents/Info.plist"
# Bundle versions must be numeric: 0.8.13-rc.6 -> 0.8.13.
NUMERIC="${VERSION#v}"
NUMERIC="${NUMERIC%%[-+]*}"
if [[ "$NUMERIC" =~ ^[0-9]+(\.[0-9]+){0,2}$ ]]; then
  plutil -replace CFBundleShortVersionString -string "$NUMERIC" "$APP/Contents/Info.plist"
  plutil -replace CFBundleVersion -string "$NUMERIC" "$APP/Contents/Info.plist"
fi

archs="$(lipo -archs "$APP/Contents/MacOS/nightgauge-notifier")"
[[ "$archs" == "x86_64 arm64" ]] ||
  { echo "ERROR: notifier archs are '$archs', want 'x86_64 arm64'" >&2; exit 1; }
plutil -lint "$APP/Contents/Info.plist" >/dev/null
icon="$(plutil -extract CFBundleIconFile raw -o - "$APP/Contents/Info.plist" 2>/dev/null || true)"
[[ -n "$icon" && -s "$APP/Contents/Resources/$icon" ]] ||
  { echo "ERROR: CFBundleIconFile '$icon' is not in Contents/Resources" >&2; exit 1; }
codesign --force --sign - "$APP"
echo "built $APP ($archs)"
