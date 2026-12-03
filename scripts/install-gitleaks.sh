#!/usr/bin/env bash
# Install the pinned gitleaks release into $RUNNER_TEMP/bin and add it to
# $GITHUB_PATH. Used by the credential scan and by the Go test job, whose
# real-gitleaks regression tests (#3828) must run rather than skip.
#
# If gitleaks cannot be obtained this FAILS. It must never be skipped: a
# credential scan that silently does not run is worse than none.
set -euo pipefail
VERSION=8.30.1
if command -v gitleaks >/dev/null 2>&1; then
  echo "gitleaks already present: $(gitleaks version)"
  exit 0
fi
case "$(uname -s)" in
  Linux)  OS=linux  ;;
  Darwin) OS=darwin ;;
  *) echo "::error::unsupported OS $(uname -s) — cannot run the credential scan"; exit 1 ;;
esac
case "$(uname -m)" in
  x86_64|amd64) ARCH=x64 ;;
  arm64|aarch64) ARCH=arm64 ;;
  *) echo "::error::unsupported arch $(uname -m) — cannot run the credential scan"; exit 1 ;;
esac
BASE="https://github.com/gitleaks/gitleaks/releases/download/v${VERSION}"
TARBALL="gitleaks_${VERSION}_${OS}_${ARCH}.tar.gz"
DL="${RUNNER_TEMP}/gitleaks-download"
mkdir -p "$DL" "${RUNNER_TEMP}/bin"
# The digest is pinned HERE, not fetched from the same release: a
# checksums file downloaded next to the tarball only proves the two
# were published together. Bump VERSION and both digests as a pair.
case "$ARCH" in
  x64)   EXPECTED=551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb ;;
  arm64) EXPECTED=e4a487ee7ccd7d3a7f7ec08657610aa3606637dab924210b3aee62570fb4b080 ;;
esac
# One transient 5xx from github.com used to turn this required check
# red before any scan ran (#1762). curl retries every failure (5xx,
# resets, timeouts) five times, waiting 1s, 2s, 4s, 8s, 16s (its own
# backoff; --retry-delay would replace it with a fixed wait). If the
# download still fails, the step fails and says it was the download:
# the scan is never skipped.
if ! curl -sSfL --retry 5 --retry-all-errors --retry-max-time 120 \
     --connect-timeout 20 -o "${DL}/${TARBALL}" "${BASE}/${TARBALL}"; then
  echo "::error::could not download gitleaks v${VERSION} (${BASE}/${TARBALL}) after retrying — the credential scan did not run; re-run the job once the download is reachable"
  exit 1
fi
echo "${EXPECTED}  ${DL}/${TARBALL}" | sha256sum -c -
tar -xz -C "${RUNNER_TEMP}/bin" -f "${DL}/${TARBALL}" gitleaks
echo "${RUNNER_TEMP}/bin" >> "$GITHUB_PATH"
"${RUNNER_TEMP}/bin/gitleaks" version
