#!/usr/bin/env bash
#
# install-syft.sh — install a pinned syft (SBOM generator) and prove it runs.
#
# Usage: scripts/install-syft.sh [BINDIR]
#
#   BINDIR defaults to ${RUNNER_TEMP:-$(mktemp -d)}/bin. When GITHUB_PATH is
#   set, BINDIR is appended to it so later workflow steps find `syft`.
#
# Replaces anchore/sbom-action/download-syft, which fetched once with no
# retry: one transient GitHub 5xx failed a release or RC build (#3668). The
# download is retried by curl with backoff and verified against a sha256
# pinned below. Bump VERSION and all four digests together, from the
# release's syft_<version>_checksums.txt.
#
# On success exits 0. On any failure prints a named ::error line (with
# curl's own error text above it) and exits 1. Bad usage exits 2.
set -euo pipefail

VERSION=1.57.2
# curl's retry budget: 5 retries with 1s,2s,4s,8s,16s backoff; each attempt
# is capped so a stalled transfer fails over to the next retry.
RETRIES=5
RETRY_MAX_SECONDS=300
ATTEMPT_MAX_SECONDS=120
CONNECT_TIMEOUT_SECONDS=20

fail() { echo "::error::install-syft: $*"; exit 1; }

[ "$#" -le 1 ] || { echo "install-syft: usage: install-syft.sh [BINDIR]" >&2; exit 2; }
bindir="${1:-${RUNNER_TEMP:-$(mktemp -d)}/bin}"

case "$(uname -s)" in
  Darwin) os=darwin ;;
  Linux) os=linux ;;
  *) fail "unsupported OS $(uname -s)" ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) fail "unsupported architecture $(uname -m)" ;;
esac
case "${os}_${arch}" in
  darwin_amd64) sha=73c6100bc43fbcc1c99aed3428d859c6289c4076be7e296dde7e427324c15908 ;;
  darwin_arm64) sha=38afbcc03a9d9afac2d7572432fd2c435e051e03930582ea90f4710ffb515224 ;;
  linux_amd64) sha=ad92bd3ec1b94a3df01d4d0aec199afa9c42b72e86da436ff5f837914d32706b ;;
  linux_arm64) sha=8efe605309c98798e1ee0cffdcf8c05ca26819b4cd44c0b03650f1e963e9bdb6 ;;
esac

tarball="syft_${VERSION}_${os}_${arch}.tar.gz"
url="https://github.com/anchore/syft/releases/download/v${VERSION}/${tarball}"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

curl -sSfL --retry "$RETRIES" --retry-all-errors --retry-max-time "$RETRY_MAX_SECONDS" \
  --max-time "$ATTEMPT_MAX_SECONDS" --connect-timeout "$CONNECT_TIMEOUT_SECONDS" \
  -o "$work/$tarball" "$url" ||
  fail "could not download syft v${VERSION} (${url}) after retrying; see curl's error above"
(cd "$work" && printf '%s  %s\n' "$sha" "$tarball" | shasum -a 256 -c - >/dev/null) ||
  fail "syft v${VERSION} download ${tarball} does not match its pinned sha256"
tar -xzf "$work/$tarball" -C "$work" syft || fail "${tarball} has no syft binary"
{ mkdir -p "$bindir" && install -m 0755 "$work/syft" "$bindir/syft"; } ||
  fail "cannot install syft into $bindir"
[ -z "${GITHUB_PATH:-}" ] || echo "$bindir" >>"$GITHUB_PATH"

out="$("$bindir/syft" version 2>&1)" || { echo "$out" >&2; fail "installed syft does not run"; }
case "$out" in
  *"$VERSION"*) echo "syft v${VERSION} installed to $bindir" ;;
  *) echo "$out" >&2; fail "installed syft does not report v${VERSION}" ;;
esac
