#!/usr/bin/env bash
# Build nightgauge-notifier.app, the universal (x86_64 + arm64) helper that
# posts macOS banners under the Nightgauge bundle identity (#3249).
#
# Usage: build-darwin-notifier.sh OUT_DIR [VERSION]
#
# Writes OUT_DIR/nightgauge-notifier.app with Contents/MacOS/nightgauge-notifier
# and Contents/Info.plist (CFBundleShortVersionString/CFBundleVersion set to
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
for tool in swiftc lipo plutil codesign; do
  command -v "$tool" >/dev/null 2>&1 || harness "$tool not found"
done

SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")/../cmd/nightgauge-notifier" && pwd)"
APP="$OUT_DIR/nightgauge-notifier.app"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

for arch in arm64 x86_64; do
  swiftc -O -target "$arch-apple-macos12" -o "$WORK/notifier-$arch" "$SRC/main.swift"
done

rm -rf "$APP"
mkdir -p "$APP/Contents/MacOS"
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
codesign --force --sign - "$APP"
echo "built $APP ($archs)"
