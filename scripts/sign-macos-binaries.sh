#!/usr/bin/env bash
# Codesign (and optionally notarize) the macOS binaries that ship inside the
# VSIX, the release archives and the Homebrew cask. No-op, loudly, when the
# Apple credentials are absent, unless --require-team is given.
#
# Usage:
#   sign-macos-binaries.sh [--require-team TEAMID] BINARY...
#
#   A BINARY may also be an app bundle directory ending in .app, such as
#   bin/nightgauge-notifier.app (#3249). codesign signs the bundle as a unit,
#   and a notarized bundle is stapled.
#
#   --require-team TEAMID  Required mode, used by release.yml (#3064). Missing
#                          credentials are fatal, and after signing every binary
#                          must report TeamIdentifier=TEAMID and the hardened
#                          `runtime` flag in `codesign -dv`, or the script exits
#                          1 naming the binary. Without it, behaviour is the
#                          loud no-op described below.
#
# Credentials, all optional. Signing is skipped entirely unless the first three
# are present; notarization additionally needs the last three.
#
#   APPLE_CERT_P12         base64 of a "Developer ID Application" .p12
#   APPLE_CERT_PASSWORD    its export password
#   APPLE_SIGNING_IDENTITY must match the certificate CN EXACTLY. Apple issued
#                          ours as "Developer ID Application: Edibu LLC (RZJPN7Y7BG)"
#                          with NO comma, even though the legal entity is written
#                          "Edibu, LLC". A comma here fails to match and signing fails.
#   APPLE_ID               Apple ID for notarytool
#   APPLE_TEAM_ID          e.g. RZJPN7Y7BG
#   APPLE_APP_PASSWORD     an app-specific password, not the account password
#
# ## Why this exists
#
# The binary that ships inside the VSIX is a ~28MB statically linked Go
# executable that spawns processes and makes network calls, and until now it
# carried only an ad-hoc (linker) signature, which is cryptographically
# equivalent to unsigned. The Marketplace security-and-trust guidance states
# that incoming packages are scanned "using the same advanced tech found in
# Microsoft Defender" and that packages are rescanned after publication. A
# valid Developer ID signature is the single strongest provenance signal
# available for a native executable, and it also stops Gatekeeper from warning
# users who install from a VSIX or Open VSX.
#
# Release binaries ship unstripped, with DWARF (#3091): Microsoft Defender's
# model flagged the stripped Go ELF. See docs/RELEASE_BINARIES.md. Signing does
# not remove the DWARF that release-dwarf-check verifies.
#
# The workflows pass one file: bin/nightgauge-darwin-universal, the x86_64 +
# arm64 Mach-O from `make darwin-universal`, then copy it over both darwin
# bin/ paths (#3161). The signed thin darwin/amd64 build was flagged by
# Microsoft's model; the signed universal file was clean. codesign signs
# each slice of a universal file.
#
# ## Notarization and bare executables
#
# A bare Mach-O cannot be stapled: `stapler` works on .app, .dmg and .pkg only.
# Submitting a zip of the binary still registers the notarization ticket with
# Apple, which Gatekeeper checks online, so notarization is worth doing even
# though the ticket cannot be attached to the file. This script therefore
# notarizes when it can and never treats an unstaplable binary as a failure.
# An .app bundle is stapled after notarization; a staple failure is a warning,
# like a notarization failure.

set -uo pipefail

REQUIRE_TEAM=""
if [[ "${1:-}" == "--require-team" ]]; then
  [[ -n "${2:-}" ]] || { echo "::error::--require-team needs a team identifier"; exit 1; }
  REQUIRE_TEAM="$2"
  shift 2
fi

BINARIES=("$@")
(( ${#BINARIES[@]} > 0 )) || { echo "::error::no binaries given"; exit 1; }

have() { [[ -n "${!1:-}" ]]; }

if ! { have APPLE_CERT_P12 && have APPLE_CERT_PASSWORD && have APPLE_SIGNING_IDENTITY; }; then
  if [[ -n "$REQUIRE_TEAM" ]]; then
    echo "::error::Developer ID signing is required (--require-team $REQUIRE_TEAM) but"
    echo "  APPLE_CERT_P12, APPLE_CERT_PASSWORD or APPLE_SIGNING_IDENTITY is empty."
    echo "  A release must not ship ad-hoc signed darwin binaries."
    exit 1
  fi
  echo "::notice::Apple signing credentials absent — leaving binaries ad-hoc signed."
  echo "  To enable, create a 'Developer ID Application' certificate for the team"
  echo "  and set APPLE_CERT_P12, APPLE_CERT_PASSWORD and APPLE_SIGNING_IDENTITY."
  echo "  See docs/RELEASE_CHECKLIST.md for the full list."
  exit 0
fi

[[ "$(uname -s)" == "Darwin" ]] || {
  echo "::error::codesign requires macOS; this step must run on a macOS runner."
  exit 1
}

KEYCHAIN="${RUNNER_TEMP:-/tmp}/nightgauge-signing.keychain-db"
KEYCHAIN_PASSWORD="$(uuidgen)"
CERT_PATH="${RUNNER_TEMP:-/tmp}/developer-id.p12"

# Save the caller's keychain search list so it can be restored. Adding our
# keychain to the search list is required for codesign to find the identity,
# but clobbering the list and not putting it back would reconfigure the
# machine -- harmless on an ephemeral runner, not harmless on a developer's
# Mac or a self-hosted runner.
ORIGINAL_SEARCH_LIST="$(security list-keychains -d user | tr -d ' "')"

cleanup() {
  # The keychain holds a private key. Remove it whether or not signing worked;
  # a self-hosted runner would otherwise retain it between jobs.
  if [[ -n "${ORIGINAL_SEARCH_LIST:-}" ]]; then
    # shellcheck disable=SC2086  # deliberate word splitting: one arg per keychain
    security list-keychains -d user -s $ORIGINAL_SEARCH_LIST 2>/dev/null || true
  fi
  security delete-keychain "$KEYCHAIN" 2>/dev/null || true
  rm -f "$CERT_PATH" 2>/dev/null || true
}
trap cleanup EXIT

echo "::group::Importing Developer ID certificate"
printf '%s' "$APPLE_CERT_P12" | base64 --decode > "$CERT_PATH"
security create-keychain -p "$KEYCHAIN_PASSWORD" "$KEYCHAIN"
security set-keychain-settings -lut 21600 "$KEYCHAIN"
security unlock-keychain -p "$KEYCHAIN_PASSWORD" "$KEYCHAIN"
security import "$CERT_PATH" -P "$APPLE_CERT_PASSWORD" -A \
  -t cert -f pkcs12 -k "$KEYCHAIN"
# Without this, codesign prompts for keychain access and hangs a headless job.
security set-key-partition-list -S apple-tool:,apple:,codesign: \
  -s -k "$KEYCHAIN_PASSWORD" "$KEYCHAIN" >/dev/null
# Prepend ours, keeping everything the caller already had. `list-keychain`
# (singular) is an undocumented alias; use the documented plural form.
# shellcheck disable=SC2086
security list-keychains -d user -s "$KEYCHAIN" $ORIGINAL_SEARCH_LIST
echo "::endgroup::"

FAILED=()
for BIN in "${BINARIES[@]}"; do
  echo "::group::Signing $BIN"
  if [[ "$BIN" == *.app ]]; then
    [[ -d "$BIN" ]] || { echo "::error::$BIN does not exist"; FAILED+=("$BIN"); echo "::endgroup::"; continue; }
  elif [[ ! -f "$BIN" ]]; then
    echo "::error::$BIN does not exist"; FAILED+=("$BIN"); echo "::endgroup::"; continue
  fi

  # --options runtime enables the hardened runtime, which notarization requires.
  # --timestamp binds a trusted timestamp so the signature outlives the cert.
  if ! codesign --force --sign "$APPLE_SIGNING_IDENTITY" \
        --options runtime --timestamp --keychain "$KEYCHAIN" "$BIN"; then
    echo "::error::codesign failed for $BIN"; FAILED+=("$BIN"); echo "::endgroup::"; continue
  fi

  # Verify rather than trust the exit code: a signature that does not verify is
  # worse than none, because it looks deliberate.
  if ! codesign --verify --strict --verbose=2 "$BIN"; then
    echo "::error::signature on $BIN does not verify"; FAILED+=("$BIN"); echo "::endgroup::"; continue
  fi
  DISPLAY_OUT="$(codesign --display --verbose=2 "$BIN" 2>&1)"
  printf '%s\n' "$DISPLAY_OUT" | grep -E 'Authority|TeamIdentifier|flags' || true

  # Required mode: verify the identity, not just that some signature verifies.
  # An ad-hoc or wrong-team signature also passes `codesign --verify`.
  if [[ -n "$REQUIRE_TEAM" ]]; then
    if ! grep -qx "TeamIdentifier=$REQUIRE_TEAM" <<<"$DISPLAY_OUT"; then
      echo "::error::$BIN is not signed by team $REQUIRE_TEAM"
      FAILED+=("$BIN"); echo "::endgroup::"; continue
    fi
    if ! grep -qE 'flags=0x[0-9a-fA-F]+\([^)]*runtime' <<<"$DISPLAY_OUT"; then
      echo "::error::$BIN lacks the hardened runtime flag"
      FAILED+=("$BIN"); echo "::endgroup::"; continue
    fi
  fi
  echo "::endgroup::"
done

if (( ${#FAILED[@]} > 0 )); then
  echo "::error::signing failed for: ${FAILED[*]}"
  exit 1
fi

if ! { have APPLE_ID && have APPLE_TEAM_ID && have APPLE_APP_PASSWORD; }; then
  echo "::notice::Signed, but notarization credentials absent — skipping notarization."
  exit 0
fi

for BIN in "${BINARIES[@]}"; do
  echo "::group::Notarizing $BIN"
  ZIP="${RUNNER_TEMP:-/tmp}/$(basename "$BIN").zip"
  # notarytool takes an archive, never a bare executable.
  ditto -c -k --keepParent "$BIN" "$ZIP"
  if xcrun notarytool submit "$ZIP" \
       --apple-id "$APPLE_ID" --team-id "$APPLE_TEAM_ID" \
       --password "$APPLE_APP_PASSWORD" --wait --timeout 30m; then
    if [[ "$BIN" == *.app ]]; then
      if xcrun stapler staple "$BIN"; then
        echo "::notice::$BIN notarized and stapled."
      else
        echo "::warning::stapling $BIN failed; Gatekeeper checks the ticket online."
      fi
    else
      echo "::notice::$BIN notarized. A bare Mach-O cannot be stapled; Gatekeeper checks the ticket online."
    fi
  else
    # Deliberately non-fatal. The signature is the load-bearing part, and a
    # notary service outage must not fail a release.
    echo "::warning::notarization did not complete for $BIN; the Developer ID signature still applies."
  fi
  rm -f "$ZIP"
  echo "::endgroup::"
done
