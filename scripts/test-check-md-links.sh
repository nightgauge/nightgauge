#!/usr/bin/env bash
#
# test-check-md-links.sh — regression suite for scripts/check-md-links.sh
# (#1004).
#
# The defect: `markdown-link-check` reports `Status: 0` when a request never
# completes, and the gate failed the job on that identically to a genuine 404.
# It fired on PR #1003 against two URLs that PR never touched; both answered
# from a developer machine at the same moment. The fix re-probes every
# `Status: 0` URL and sorts it into dead / unreachable-from-runner /
# alive-after-reprobe.
#
# Four cases, all hermetic — no live network beyond one DNS lookup for the
# deliberately-unresolvable `.invalid` host, which RFC 2606 guarantees never
# resolves:
#
#   1. A dead RELATIVE link           -> exit 1, counted `dead`.
#      This is what the gate exists for and must stay unconditionally fatal.
#   2. An unresolvable external host  -> exit 1, counted `dead`.
#      NXDOMAIN is deterministic and is a real broken citation.
#   3. A host that drops the checker  -> exit 0, counted `alive-after-reprobe`.
#      A local stub closes the connection without answering unless the
#      re-probe's own User-Agent is used — a bot filter, reproduced exactly.
#   4. A closed local port            -> exit 0, counted
#      `unreachable-from-runner`.
#
# Cases 5-13 cover answered statuses (#1404, #2317), the Marketplace ignore
# (#1767), an unchecked file (#2379), and a throttled link and a re-probe's
# local write error (#1768), and a resolver outage vs. a dead host (#2693).
#
# Prove it can go red by removing the re-probe: cases 3 and 4 then exit 1.
#
# Run: bash scripts/test-check-md-links.sh
# Also run by scripts/ci-local.sh and .github/workflows/lint.yml.
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$REPO_ROOT" || exit 1

GATE="scripts/check-md-links.sh"
MLC_VERSION="3.14.2"
# Same dependency cut-off date as the gate; see scripts/check-md-links.sh.
MLC_DEPS_BEFORE="2026-12-28"

PASS=0
FAIL=0
TMP=""
SERVER_PID=""

cleanup() {
  # Reap by the PID captured at spawn (AGENTS.md § Workspace-wide rules) —
  # never `jobs`, whose table belongs to one shell instance.
  if [ -n "$SERVER_PID" ]; then
    kill "$SERVER_PID" 2>/dev/null || true
    for _ in 1 2 3 4 5; do
      kill -0 "$SERVER_PID" 2>/dev/null || break
      sleep 0.2
    done
    if kill -0 "$SERVER_PID" 2>/dev/null; then
      kill -9 "$SERVER_PID" 2>/dev/null || true
    fi
  fi
  [ -n "$TMP" ] && rm -rf "$TMP"
  return 0
}
trap cleanup EXIT

check() { # check <description> <0-if-ok>
  if [ "$2" = "0" ]; then
    echo "PASS: $1"
    PASS=$((PASS + 1))
  else
    echo "FAIL: $1"
    FAIL=$((FAIL + 1))
  fi
}

TMP="$(mktemp -d)"

# One install, reused by every case via MD_LINK_CHECK_BIN.
echo "Installing markdown-link-check@${MLC_VERSION} (throwaway prefix)…"
if ! npm install --before="$MLC_DEPS_BEFORE" --no-save --no-audit --no-fund --loglevel=error \
  --prefix "$TMP/mlc" "markdown-link-check@${MLC_VERSION}" >/dev/null; then
  echo "✗ Failed to install markdown-link-check@${MLC_VERSION}" >&2
  exit 1
fi
export MD_LINK_CHECK_BIN="$TMP/mlc/node_modules/.bin/markdown-link-check"
# Keep the suite quick: the production defaults (20s, 3 retries) would make the
# transport-failure cases take minutes. The classification logic is identical.
export MD_LINK_CHECK_TIMEOUT=5
export MD_LINK_CHECK_RETRIES=1

# --- The bot-filter stub ------------------------------------------------------
# Answers 200 to the re-probe's User-Agent and hangs up on everything else,
# which is what markdown-link-check sees as `Status: 0`. The stock http.server
# cannot express "no response at all", so this handler closes the connection
# before writing a status line.
cat > "$TMP/stub.py" <<'PYEOF'
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.0"

    def do_GET(self):  # noqa: N802
        # /status/NNN answers NNN to EVERY user agent, so markdown-link-check
        # gets a real status and the link lands on the ANSWERED path rather
        # than on the Status: 0 path the other cases exercise (#1404).
        # /status-body/NNN answers NNN with a body, which a re-probe has to
        # write somewhere (#1768).
        if self.path.startswith("/status-body/"):
            code = int(self.path.rsplit("/", 1)[1])
            body = b"x" * 2048
            self.send_response(code)
            self.send_header("Content-Type", "text/plain")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        if self.path.startswith("/status/"):
            try:
                code = int(self.path.rsplit("/", 1)[1])
            except ValueError:
                code = 500
            self.send_response(code)
            self.send_header("Content-Type", "text/plain")
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        agent = self.headers.get("User-Agent", "")
        if "nightgauge-link-check" in agent:
            body = b"ok"
            self.send_response(200)
            self.send_header("Content-Type", "text/plain")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        # A bot filter refusing the runner: the connection dies with no reply.
        self.close_connection = True
        try:
            self.connection.close()
        except OSError:
            pass

    do_HEAD = do_GET

    def log_message(self, *_args):
        pass


port = int(sys.argv[1])
import socketserver


class StubServer(HTTPServer):
    # HTTPServer.server_bind calls socket.getfqdn(host), a reverse-DNS lookup
    # that can block for tens of seconds before the port is published (#2984).
    def server_bind(self):
        socketserver.TCPServer.server_bind(self)
        self.server_name, self.server_port = self.server_address[:2]


StubServer(("127.0.0.1", port), Handler).serve_forever()
PYEOF

PORT="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')"
CLOSED_PORT="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')"

python3 "$TMP/stub.py" "$PORT" &
SERVER_PID=$!
for _ in 1 2 3 4 5 6 7 8 9 10; do
  if curl -s -o /dev/null -A nightgauge-link-check --max-time 2 "http://127.0.0.1:${PORT}/x"; then
    break
  fi
  sleep 0.3
done

# --- Fixtures ----------------------------------------------------------------
FIX="$TMP/fixtures"
mkdir -p "$FIX"

printf '# case 1\n\n[a missing sibling](./nope-does-not-exist.md)\n' \
  > "$FIX/dead-relative.md"
printf '# case 2\n\n[an unresolvable host](https://nightgauge-nxdomain.invalid/docs)\n' \
  > "$FIX/nxdomain.md"
printf '# case 3\n\n[a bot-walled host](http://127.0.0.1:%s/docs)\n' "$PORT" \
  > "$FIX/bot-walled.md"
printf '# case 4\n\n[a closed port](http://127.0.0.1:%s/docs)\n' "$CLOSED_PORT" \
  > "$FIX/closed-port.md"
printf '# case 5\n\n[a host having a bad day](http://127.0.0.1:%s/status/500)\n' "$PORT" \
  > "$FIX/server-error.md"
printf '# case 6\n\n[a host timing out the request](http://127.0.0.1:%s/status/408)\n' "$PORT" \
  > "$FIX/request-timeout.md"
printf '# case 7\n\n[a genuinely missing page](http://127.0.0.1:%s/status/404)\n' "$PORT" \
  > "$FIX/not-found.md"

run_gate() { # run_gate <fixture> -> writes $TMP/out, returns the gate's exit
  MD_LINK_CHECK_FILES="$FIX/$1" bash "$GATE" > "$TMP/out" 2>&1
}

run_gate_with_config() { # run_gate_with_config <config> <fixture>
  MD_LINK_CHECK_CONFIG="$1" MD_LINK_CHECK_FILES="$FIX/$2" bash "$GATE" > "$TMP/out" 2>&1
}

# --- Case 1: a dead relative link is fatal -----------------------------------
run_gate dead-relative.md
RC=$?
check "a dead relative link exits non-zero" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "a dead relative link is classed dead" \
  "$(grep -qE 'Link classes: [1-9][0-9]* dead' "$TMP/out" && echo 0 || echo 1)"
check "the summary names the dead relative link" \
  "$(grep -qF 'nope-does-not-exist.md' "$TMP/out" && echo 0 || echo 1)"

# --- Case 2: an unresolvable external host is fatal --------------------------
# The control host is pinned to localhost (hosts file, no DNS) so this case
# does not depend on the runner resolving github.com (#2693).
MD_LINK_CHECK_CONTROL_URL="http://localhost:${PORT}/x" run_gate nxdomain.md
RC=$?
check "an unresolvable external host exits non-zero" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "an unresolvable host is classed dead, naming the resolve failure" \
  "$(grep -qF 'could not resolve host' "$TMP/out" && echo 0 || echo 1)"

# --- Case 3: a host that drops the checker is NOT fatal ----------------------
run_gate bot-walled.md
RC=$?
check "a bot-walled host exits ZERO" "$([ "$RC" -eq 0 ] && echo 0 || echo 1)"
check "a bot-walled host is classed alive-after-reprobe" \
  "$(grep -qE 'Link classes: 0 dead, 0 unreachable-from-runner, [1-9]' "$TMP/out" && echo 0 || echo 1)"
check "the summary reports what it could not verify directly" \
  "$(grep -qF 'alive-after-reprobe (NOT fatal' "$TMP/out" && echo 0 || echo 1)"

# --- Case 4: a closed port is NOT fatal, and is reported ---------------------
run_gate closed-port.md
RC=$?
check "a closed port exits ZERO" "$([ "$RC" -eq 0 ] && echo 0 || echo 1)"
check "a closed port is classed unreachable-from-runner" \
  "$(grep -qE 'Link classes: 0 dead, [1-9]' "$TMP/out" && echo 0 || echo 1)"
check "the unreachable report names the curl exit code" \
  "$(grep -qE 'curl exit [0-9]+' "$TMP/out" && echo 0 || echo 1)"

# --- Cases 5-7: an answered status is not automatically a dead link (#1404) --
#
# `Status: 0` was re-probed from the start (#1004), but a link the checker got a
# REAL status for went straight to fatal. A 5xx is the server failing, not the
# document being missing — the same condition #1004 exists to tolerate, only
# carrying a number instead of a zero. A Google 500 on a URL that answered 200
# three times a minute later failed the mandatory pre-submission gate for a
# branch that did not touch the file.
#
# The 404 case is the other half: the exemption must be narrow, or this becomes
# a blanket exemption rather than a classification fix.
#
# 429 is case 11: it never reaches this classification (it is in
# `aliveStatusCodes`), and is read from the checker's verbose listing instead.

run_gate server-error.md
RC=$?
check "a 5xx does not fail the gate" "$([ "$RC" -eq 0 ] && echo 0 || echo 1)"
check "a 5xx is classed alive-after-reprobe, not dead" \
  "$(grep -qE 'Link classes: 0 dead, 0 unreachable-from-runner, [1-9]' "$TMP/out" && echo 0 || echo 1)"

# Case 6 (#2317): 408 Request Timeout is the same "come back later" class. A
# shields.io badge answered it and failed the required job on PR #2316.
run_gate request-timeout.md
RC=$?
check "a 408 does not fail the gate" "$([ "$RC" -eq 0 ] && echo 0 || echo 1)"
check "a 408 is classed alive-after-reprobe, not dead" \
  "$(grep -qE 'Link classes: 0 dead, 0 unreachable-from-runner, [1-9]' "$TMP/out" && echo 0 || echo 1)"

run_gate not-found.md
RC=$?
check "a 404 STILL fails the gate" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "a 404 is still classed dead" \
  "$(grep -qE 'Link classes: [1-9]' "$TMP/out" && echo 0 || echo 1)"

# --- Case 8: the Marketplace ignore entry is present and correctly scoped
# (#1767) -----------------------------------------------------------------
#
# This suite must never request marketplace.visualstudio.com -- in ANY state,
# including the regression state where the ignore entry has been removed,
# because that removal is exactly what this test exists to catch, and a test
# that only avoids the real host while the fix is intact would perform the
# forbidden request the moment the regression it is guarding against actually
# happens. So the pattern is checked statically: pure regex matching, against
# the real listing URL (README.md) and a lookalike host that must NOT match,
# never by handing the real hostname to markdown-link-check's network-checking
# code path.
# Open VSX gets the same host-scoped ignore (#1769), checked the same way.
check_registry_ignore() { # <label> <real-url> <lookalike-url>
  local label="$1" pattern_check
  pattern_check="$(python3 - "$REPO_ROOT/.markdown-link-check.json" "$2" "$3" <<'PYEOF'
import json, re, sys
config_path, real_url, lookalike_url = sys.argv[1], sys.argv[2], sys.argv[3]
with open(config_path) as f:
    entries = json.load(f).get("ignorePatterns", [])
matching = [e for e in entries if re.search(e["pattern"], real_url)]
matches_real = bool(matching)
matches_lookalike = any(re.search(e["pattern"], lookalike_url) for e in entries)
has_comment = any(bool(e.get("comment")) for e in matching)
print("real=%s lookalike=%s comment=%s" % (matches_real, matches_lookalike, has_comment))
PYEOF
)"
  check "the config ignores the real $label listing URL" \
    "$(grep -q 'real=True' <<<"$pattern_check" && echo 0 || echo 1)"
  check "the $label ignore is host-scoped: a lookalike host does NOT match" \
    "$(grep -q 'lookalike=False' <<<"$pattern_check" && echo 0 || echo 1)"
  check "the matching $label ignore entry documents why, with a comment" \
    "$(grep -q 'comment=True' <<<"$pattern_check" && echo 0 || echo 1)"
}
check_registry_ignore Marketplace \
  'https://marketplace.visualstudio.com/items?itemName=nightgauge.nightgauge' \
  'https://marketplace.visualstudio.com.evil-nxdomain.invalid/items'
check_registry_ignore "Open VSX" \
  'https://open-vsx.org/extension/nightgauge/nightgauge' \
  'https://open-vsx.org.evil-nxdomain.invalid/extension'

# --- Case 9: the ignore mechanism itself is never-requested, end-to-end -----
#
# Case 8 proves the shipped pattern is correct; this proves that a URL an
# ignorePatterns entry matches is genuinely never handed to the network layer
# at all (not merely "happens not to fail"), and that the SAME URL without a
# matching entry is still checked and still fails -- entirely with local,
# hermetic infrastructure, mirroring the shape of the real Marketplace ignore
# without ever using its hostname. Reuses the case 5-7 stub's /status/404,
# which answers a real, deterministic 404 to any client that reaches it.
MARKETPLACE_STAND_IN_URL="http://127.0.0.1:${PORT}/status/404"
printf '# case 9\n\n[a marketplace-shaped local listing](%s)\n' "$MARKETPLACE_STAND_IN_URL" \
  > "$FIX/marketplace-stand-in.md"
python3 - "$TMP/ignored-marketplace.json" "$PORT" <<'PYEOF'
import json, sys
path, port = sys.argv[1], sys.argv[2]
config = {
    "ignorePatterns": [
        {
            "pattern": r"^http://127\.0\.0\.1:%s/status/404$" % port,
            "comment": "Test stand-in for a host-scoped ignore, mirroring #1767's Marketplace pattern shape."
        }
    ],
    "aliveStatusCodes": [200, 206, 301, 302, 307, 308, 401, 403, 429]
}
with open(path, "w") as f:
    json.dump(config, f)
PYEOF

run_gate_with_config "$TMP/ignored-marketplace.json" marketplace-stand-in.md
RC=$?
check "a URL matching a host-scoped ignore entry does not fail the gate" \
  "$([ "$RC" -eq 0 ] && echo 0 || echo 1)"
check "it is never classed dead/unreachable/alive (never requested, not just not-fatal)" \
  "$(grep -qF 'Link classes: 0 dead, 0 unreachable-from-runner, 0 alive-after-reprobe' "$TMP/out" && echo 0 || echo 1)"

run_gate marketplace-stand-in.md
RC=$?
check "the SAME URL without a matching ignore entry still fails the gate" \
  "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "and is classed dead -- the ignore is host-scoped, not a blanket exemption" \
  "$(grep -qE 'Link classes: [1-9]' "$TMP/out" && echo 0 || echo 1)"

# --- Case 10: a file the checker could not check is not a pass (#2379) -----
#
# markdown-link-check exits non-zero WITHOUT a single `[✖]` line when it
# crashes, or cannot read its config or the file. The gate recorded nothing for
# such a file and printed "passed", so a malformed config turned the whole step
# off. It must fail with a HARNESS ERROR line, which ci-local.sh classes as
# infrastructure (scripts/lib/ci_local_failures.sh) — and only when nothing
# else failed: beside a dead link, the marker would make ci-local.sh class a
# real failure as infrastructure.
# shellcheck source=scripts/lib/ci_local_failures.sh
. scripts/lib/ci_local_failures.sh
printf '{ this is not json' > "$TMP/malformed.json"
run_gate_with_config "$TMP/malformed.json" dead-relative.md
RC=$?
check "a checker that cannot load its config fails the gate" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "and never reports the unchecked file as passed" \
  "$(grep -qF 'Markdown link check passed' "$TMP/out" && echo 1 || echo 0)"
check "and says the check could not run, which ci-local.sh classes as infrastructure" \
  "$([ "$(classify_failure "$TMP/out" "$RC")" = infra ] && echo 0 || echo 1)"

MD_LINK_CHECK_FILES="$(printf '%s\n' "$FIX/dead-relative.md" "$FIX/never-written.md")" \
  bash "$GATE" > "$TMP/out" 2>&1
RC=$?
check "a dead link beside an unchecked file still fails the gate" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "as an assertion failure, not an infrastructure one" \
  "$([ "$(classify_failure "$TMP/out" "$RC")" = assert ] && echo 0 || echo 1)"
check "and the unchecked file is still named" \
  "$(grep -qF 'never-written.md: markdown-link-check exited' "$TMP/out" && echo 0 || echo 1)"

# --- Case 11: a throttled link is reported, and is not fatal (#1768) --------
#
# 429 is in `aliveStatusCodes`, so it never failed the gate, and must not now.
# But `--quiet` hid every accepted link, so a rate-limited link read exactly
# like one that resolved. Mutating the throttled class out of the gate turns
# the second and third checks red.
printf '# case 11\n\n[a rate-limited host](http://127.0.0.1:%s/status/429)\n' "$PORT" \
  > "$FIX/throttled.md"
run_gate throttled.md
RC=$?
check "a 429 does not fail the gate" "$([ "$RC" -eq 0 ] && echo 0 || echo 1)"
check "a 429 is counted as throttled, apart from the other classes" \
  "$(grep -qF 'Link classes: 0 dead, 0 unreachable-from-runner, 0 alive-after-reprobe, 1 throttled' "$TMP/out" && grep -qF 'throttled: 1 link(s)' "$TMP/out" && echo 0 || echo 1)"
check "the external link is logged with the status it really answered" \
  "$(grep -qF "http://127.0.0.1:${PORT}/status/429 → 429" "$TMP/out" && echo 0 || echo 1)"

run_gate dead-relative.md
check "a 200-only run counts nothing as throttled" \
  "$(grep -qE 'Link classes: .*, 0 throttled' "$TMP/out" && echo 0 || echo 1)"

# --- Case 12: a local write error is not the link's verdict (#1768) ---------
#
# A re-probe of a 5xx retries, and curl truncates its output before each retry;
# where that output was /dev/null it could not, so the re-probe ended in curl
# exit 23 and the link was classed by that local failure. Reproduced here with
# a curl shim that points every `-o` at a directory that does not exist, so
# writing the body fails exactly as it did. The server's answer (504) must
# decide the class.
SHIM_BIN="$TMP/curl-shim"
mkdir -p "$SHIM_BIN"
REAL_CURL="$(command -v curl)"
cat > "$SHIM_BIN/curl" <<SHIM
#!/usr/bin/env bash
args=()
while [ "\$#" -gt 0 ]; do
  if [ "\$1" = "-o" ]; then
    args+=(-o "$TMP/no-such-dir/body")
    shift 2
    continue
  fi
  args+=("\$1")
  shift
done
exec "$REAL_CURL" "\${args[@]}"
SHIM
chmod +x "$SHIM_BIN/curl"
printf '# case 12\n\n[a gateway timing out](http://127.0.0.1:%s/status-body/504)\n' "$PORT" \
  > "$FIX/write-error.md"
PATH="$SHIM_BIN:$PATH" MD_LINK_CHECK_FILES="$FIX/write-error.md" bash "$GATE" > "$TMP/out" 2>&1
RC=$?
check "a re-probe that hits a local write error does not fail the gate" \
  "$([ "$RC" -eq 0 ] && echo 0 || echo 1)"
check "the link is classed by the server's 504, not by curl exit 23" \
  "$(grep -qF 'Link classes: 0 dead, 0 unreachable-from-runner, 1 alive-after-reprobe' "$TMP/out" && grep -qF '(HTTP 504)' "$TMP/out" && ! grep -qF 'curl exit 23' "$TMP/out" && echo 0 || echo 1)"

# --- Case 13: a resolver outage is not a dead link (#2693) -------------------
printf '# case 13\n\n[one](https://nightgauge-a.invalid/)\n[two](https://nightgauge-b.invalid/)\n' \
  > "$FIX/two-nxdomain.md"
MD_LINK_CHECK_CONTROL_URL="http://localhost:${PORT}/x" run_gate nxdomain.md
RC=$?
check "13a: exit 6 while the control resolves exits non-zero" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "13a: and is classed dead, naming the resolve failure" \
  "$(grep -qF 'Link classes: 1 dead' "$TMP/out" && grep -qF 'could not resolve host' "$TMP/out" && echo 0 || echo 1)"
check "13a: as an assertion failure" \
  "$([ "$(classify_failure "$TMP/out" "$RC")" = assert ] && echo 0 || echo 1)"
MD_LINK_CHECK_CONTROL_URL="https://nightgauge-control.invalid/" run_gate two-nxdomain.md
RC=$?
check "13b: exit 6 while the control fails too is unreachable, not dead" \
  "$(grep -qF 'Link classes: 0 dead, 2 unreachable-from-runner' "$TMP/out" && echo 0 || echo 1)"
check "13b: says HARNESS ERROR, classed infrastructure" \
  "$(grep -qF 'HARNESS ERROR' "$TMP/out" && [ "$(classify_failure "$TMP/out" "$RC")" = infra ] && echo 0 || echo 1)"
check "13b: never reports dead links or a pass" \
  "$(grep -qE 'found dead links|check passed' "$TMP/out" && echo 1 || echo 0)"
check "13b: exits non-zero" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"

echo ""
echo "=== $PASS passed, $FAIL failed ==="
[ "$FAIL" -eq 0 ]
