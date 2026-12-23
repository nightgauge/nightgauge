#!/usr/bin/env bash
#
# test-install-syft.sh — regression suite for scripts/install-syft.sh
# (#3668). Stub `curl`, `shasum` and `uname` on PATH; no network.
#
# Run: bash scripts/test-install-syft.sh
# shellcheck disable=SC2016 # each check condition is eval-ed later
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SCRIPT="$REPO_ROOT/scripts/install-syft.sh"
VERSION="$(sed -n 's/^VERSION=//p' "$SCRIPT")"
PASS=0
FAIL=0
[ -n "$VERSION" ] || { echo "HARNESS ERROR: no VERSION= in $SCRIPT."; exit 2; }
TMP="$(mktemp -d)" || { echo "HARNESS ERROR: mktemp failed."; exit 2; }
trap 'rm -rf "$TMP"' EXIT
mkdir -p "$TMP/stub" "$TMP/pkg" || { echo "HARNESS ERROR: cannot create stub dir."; exit 2; }
REAL_SHASUM="$(command -v shasum)" || { echo "HARNESS ERROR: shasum is required."; exit 2; }
REAL_UNAME="$(command -v uname)" || { echo "HARNESS ERROR: uname is required."; exit 2; }

# A fake syft whose `version` output and exit status the test controls.
cat >"$TMP/pkg/syft" <<'STUB'
#!/usr/bin/env bash
[ -z "${FAKE_SYFT_FAILS:-}" ] || { echo "dyld: boom" >&2; exit 1; }
echo "Version: ${FAKE_SYFT_VERSION}"
STUB
chmod +x "$TMP/pkg/syft"
tar -czf "$TMP/good.tar.gz" -C "$TMP/pkg" syft || { echo "HARNESS ERROR: tar failed."; exit 2; }

# curl: records argv. STUB_MODE=fail prints an error and exits 22;
# garbage writes wrong bytes; good writes a real tarball holding fake syft.
cat >"$TMP/stub/curl" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$@" >"$STUB_DIR/curl-argv"
if [ "$STUB_MODE" = fail ]; then
  echo "curl: (22) The requested URL returned error: 503 STUBMARKER" >&2
  exit 22
fi
out=""
while [ "$#" -gt 0 ]; do [ "$1" = -o ] && out="$2"; shift; done
if [ "$STUB_MODE" = good ]; then cp "$STUB_DIR/good.tar.gz" "$out"; else echo "junk" >"$out"; fi
STUB
# shasum: the fake tarball cannot match a pinned digest, so STUB_MODE=good
# accepts it; every other mode runs the real shasum.
cat >"$TMP/stub/shasum" <<'STUB'
#!/usr/bin/env bash
[ "$STUB_MODE" = good ] && { cat >/dev/null; exit 0; }
exec "$REAL_SHASUM" "$@"
STUB
# uname: STUB_OS / STUB_ARCH override the host's answer.
cat >"$TMP/stub/uname" <<'STUB'
#!/usr/bin/env bash
case "$1" in
  -s) echo "${STUB_OS:-$("$REAL_UNAME" -s)}" ;;
  -m) echo "${STUB_ARCH:-$("$REAL_UNAME" -m)}" ;;
  *) exec "$REAL_UNAME" "$@" ;;
esac
STUB
chmod +x "$TMP/stub/"* || { echo "HARNESS ERROR: chmod failed."; exit 2; }

check() {
  if eval "$2"; then PASS=$((PASS + 1)); echo "ok   $1"
  else FAIL=$((FAIL + 1)); echo "FAIL $1"; fi
}

# run MODE [VAR=VALUE...]: run the installer into $TMP/bin.
run() {
  local mode="$1"; shift
  rm -rf "${TMP:?}/bin" "${TMP:?}/curl-argv"
  : >"$TMP/github-path"
  env STUB_DIR="$TMP" STUB_MODE="$mode" REAL_SHASUM="$REAL_SHASUM" REAL_UNAME="$REAL_UNAME" \
    FAKE_SYFT_VERSION="$VERSION" GITHUB_PATH="$TMP/github-path" \
    PATH="$TMP/stub:$PATH" "$@" bash "$SCRIPT" "$TMP/bin" >"$TMP/out" 2>&1
  echo $? >"$TMP/rc"
}
rc() { cat "$TMP/rc"; }
# shellcheck disable=SC2034 # read inside eval-ed checks
ASSET="https://github.com/anchore/syft/releases/download/v$VERSION/syft_${VERSION}"

run fail
check "download failure exits 1" '[ "$(rc)" = 1 ]'
check "download failure names the error" \
  'grep -q "::error::install-syft: could not download syft v$VERSION" "$TMP/out"'
check "curl's own error text is kept" 'grep -q STUBMARKER "$TMP/out"'
check "curl retries at least twice" \
  'awk "p{print; exit} /^--retry\$/{p=1}" "$TMP/curl-argv" | grep -Eq "^([2-9]|[1-9][0-9]+)\$"'
check "curl retries on every error" 'grep -qx -- --retry-all-errors "$TMP/curl-argv"'
check "each attempt is time-bounded" 'grep -qx -- --max-time "$TMP/curl-argv"'

# The ClamAV installer downloads from the same host and needs the same retry. The
# download fails here, so the script exits before any install step.
env STUB_DIR="$TMP" STUB_MODE=fail PATH="$TMP/stub:$PATH" \
  bash "$REPO_ROOT/scripts/install-clamav-macos.sh" >"$TMP/out" 2>&1
echo $? >"$TMP/rc"
check "clamav: download failure exits 1" '[ "$(rc)" = 1 ]'
check "clamav: download failure is named" \
  'grep -q "::error::install-clamav-macos: could not download ClamAV" "$TMP/out"'
check "clamav: curl retries on every error" 'grep -qx -- --retry-all-errors "$TMP/curl-argv"'

run garbage STUB_OS=Linux STUB_ARCH=aarch64
check "digest mismatch exits 1" '[ "$(rc)" = 1 ]'
check "digest mismatch is named" 'grep -q "does not match its pinned sha256" "$TMP/out"'
check "digest mismatch installs nothing" '[ ! -e "$TMP/bin/syft" ]'
check "linux/aarch64 fetches the linux_arm64 asset" \
  'grep -qx "${ASSET}_linux_arm64.tar.gz" "$TMP/curl-argv"'

run good STUB_OS=Darwin STUB_ARCH=x86_64
check "success exits 0" '[ "$(rc)" = 0 ]'
check "darwin/x86_64 fetches the darwin_amd64 asset" \
  'grep -qx "${ASSET}_darwin_amd64.tar.gz" "$TMP/curl-argv"'
check "syft is installed executable" '[ -x "$TMP/bin/syft" ]'
check "GITHUB_PATH gains BINDIR" '[ "$(cat "$TMP/github-path")" = "$TMP/bin" ]'

run good FAKE_SYFT_VERSION=0.0.1
check "wrong version exits 1" '[ "$(rc)" = 1 ]'
check "wrong version is named" 'grep -q "does not report v$VERSION" "$TMP/out"'

run good FAKE_SYFT_FAILS=1
check "non-running syft exits 1" '[ "$(rc)" = 1 ]'
check "non-running syft is named" \
  'grep -q "installed syft does not run" "$TMP/out" && grep -q "dyld: boom" "$TMP/out"'

run good STUB_OS=FreeBSD
check "unsupported OS exits 1 before download" '[ "$(rc)" = 1 ] && [ ! -e "$TMP/curl-argv" ]'
check "unsupported OS is named" 'grep -q "::error::install-syft: unsupported OS FreeBSD" "$TMP/out"'

run good STUB_ARCH=riscv64
check "unsupported arch exits 1 before download" '[ "$(rc)" = 1 ] && [ ! -e "$TMP/curl-argv" ]'
check "unsupported arch is named" 'grep -q "unsupported architecture riscv64" "$TMP/out"'

bash "$SCRIPT" a b >/dev/null 2>&1
echo $? >"$TMP/rc"
check "bad usage exits 2" '[ "$(rc)" = 2 ]'

echo "install-syft: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
