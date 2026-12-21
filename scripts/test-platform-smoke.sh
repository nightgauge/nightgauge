#!/usr/bin/env bash
# Regression tests for scripts/platform-smoke.sh.
#
# Runs the WORKING-TREE copy of the script against a small stdlib-only Python
# mock server (no live network, no real credential — see the caution
# in nightgauge/nightgauge#754: this suite proves the script's own logic, not
# that the platform itself is healthy; that only a real dispatch can prove).
#
# Covers:
#   1. All-green run: every mocked endpoint returns 2xx -> exit 0.
#   2. A 401 on one endpoint fails the whole run loudly (::error::, non-zero
#      exit, summary marks it FAIL (auth)) — the epic's core assertion.
#   3. A missing credential SKIPS the run with a ::notice:: naming
#      PLATFORM_SMOKE_API_KEY, exits 0 and makes no request at all (#4115);
#      with the key set, an API health that is down fails the run.
#   4. No credential value ever appears in the script's stdout, stderr, or
#      $GITHUB_STEP_SUMMARY output, across a normal run, and each route gets
#      the right bearer: the account key on account-scoped routes, the session
#      token from the access-key sign-in on user-scoped ones (#4290).
#  12-14. The access key (#4290): unset, the user-scoped rows SKIP with a
#      ::notice:: and the run still passes; refused, or answered without a
#      token, the run fails and no user-scoped request is sent.
#
# Run: bash scripts/test-platform-smoke.sh
# Also run by scripts/ci-local.sh.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 1

SCRIPT="$PWD/scripts/platform-smoke.sh"
PASS=0
FAIL=0
TMP=""
SERVER_PID=""

cleanup() {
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

check() {
  local desc="$1" cond="$2"
  if [ "$cond" = "0" ]; then
    echo "PASS: $desc"
    PASS=$((PASS + 1))
  else
    echo "FAIL: $desc"
    FAIL=$((FAIL + 1))
  fi
}

contains() { # contains <haystack-file> <needle>
  grep -qF -- "$2" "$1"
}

not_contains() {
  ! grep -qF -- "$2" "$1"
}

TMP="$(mktemp -d)"

MOCK_SERVER="$TMP/mock_server.py"
cat > "$MOCK_SERVER" <<'PYEOF'
import json
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer

config_path, port_path, log_path = sys.argv[1], sys.argv[2], sys.argv[3]
with open(config_path) as f:
    routes = json.load(f)

def find(method, path):
    for r in routes:
        if r["method"] == method and r["path"] == path:
            return r
    return None

class Handler(BaseHTTPRequestHandler):
    def _handle(self, method):
        length = int(self.headers.get("Content-Length", 0) or 0)
        body = self.rfile.read(length) if length else b""
        auth = self.headers.get("Authorization", "")
        path_only = self.path.split("?", 1)[0]
        with open(log_path, "a") as lf:
            lf.write(json.dumps({
                "method": method,
                "path": self.path,
                "auth": auth,
                "body": body.decode("utf-8", "replace"),
            }) + "\n")
        route = find(method, path_only)
        # Like the platform, refuse every caller with no credential (#4115),
        # and a route that names its bearer refuses any other (#4290).
        if not auth or (route and "auth" in route and auth != route["auth"]):
            route = {"status": 401, "body": {"error": "unauthorized"}}
        status = route["status"] if route else 200
        resp_body = json.dumps(route["body"]) if route and "body" in route else "{}"
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(resp_body.encode("utf-8"))

    def do_GET(self): self._handle("GET")
    def do_POST(self): self._handle("POST")
    def do_PUT(self): self._handle("PUT")
    def do_DELETE(self): self._handle("DELETE")

    def log_message(self, fmt, *args):
        pass  # silence default access logging on stderr

# Port 0: the kernel picks a free port, so concurrent gates never collide on
# one. The chosen port is published through port_path once the socket listens.
import socketserver


class StubServer(HTTPServer):
    # HTTPServer.server_bind calls socket.getfqdn(host), a reverse-DNS lookup
    # that can block for tens of seconds before the port is published (#2984).
    def server_bind(self):
        socketserver.TCPServer.server_bind(self)
        self.server_name, self.server_port = self.server_address[:2]


server = StubServer(("127.0.0.1", 0), Handler)
with open(port_path + ".tmp", "w") as pf:
    pf.write(str(server.server_address[1]))
import os
os.replace(port_path + ".tmp", port_path)
server.serve_forever()
PYEOF

FAKE_TOKEN="sk-SMOKE-TEST-TOKEN-DO-NOT-LEAK-7f3a9c21"
# The access key, and the session the mock's sign-in exchange returns (#4290).
FAKE_ACCESS_KEY="ng_live_SMOKE-ACCESS-KEY-DO-NOT-LEAK-91c2"
FAKE_SESSION="eyJ.SMOKE-SESSION-DO-NOT-LEAK.4d7e"
FAKE_REFRESH="rt-SMOKE-REFRESH-DO-NOT-LEAK-55aa"
# The user-scoped paths: only a session token reaches them.
USER_PATHS="/v1/analytics/health /v1/analytics/trends /v1/analytics/cost /v1/audit/reports /v1/audit/retention /v1/audit/integrity"
# Set by start_server to the port the mock server bound. Before the first
# start it names no server: the scenarios that use it then make no request.
PORT=0

all_green_routes() {
  local A="\"auth\":\"Bearer ${FAKE_TOKEN}\""
  local U="\"auth\":\"Bearer ${FAKE_SESSION}\""
  cat <<EOF
[
  {"method":"GET","path":"/v1/health","status":200,$A,"body":{"status":"ok","version":"test"}},
  {"method":"POST","path":"/v1/agents/register","status":201,$A,"body":{"agentId":"agent-123","commandsUrl":"/v1/agents/agent-123/commands","ttl_seconds":90}},
  {"method":"PUT","path":"/v1/agents/agent-123/heartbeat","status":204,$A,"body":{}},
  {"method":"GET","path":"/v1/agents/agent-123/throttles","status":200,$A,"body":{"workspaces":[]}},
  {"method":"POST","path":"/v1/auth/access-key","status":200,"auth":"Bearer ${FAKE_ACCESS_KEY}","body":{"status":"authorized","access_token":"${FAKE_SESSION}","refresh_token":"${FAKE_REFRESH}","token_type":"Bearer","expires_in":3600}},
  {"method":"GET","path":"/v1/analytics/dashboard","status":200,$A,"body":{}},
  {"method":"GET","path":"/v1/analytics/health","status":200,$U,"body":{"compositeScore":87.5,"compositeGrade":"B","computedAt":"2026-04-16T12:00:00Z","periodDays":30,"totalRunsAnalyzed":24}},
  {"method":"GET","path":"/v1/analytics/runs","status":200,$A,"body":{"runs":[],"nextCursor":null}},
  {"method":"GET","path":"/v1/analytics/trends","status":200,$U,"body":{"granularity":"daily","dateFrom":"2026-07-23T00:00:00.000Z","dateTo":"2026-08-22T00:00:00.000Z","repos":[],"targetSuccessRate":95,"data":[]}},
  {"method":"GET","path":"/v1/analytics/cost","status":200,$U,"body":{}},
  {"method":"GET","path":"/v1/audit/reports","status":200,$U,"body":{"items":[]}},
  {"method":"GET","path":"/v1/audit/retention","status":200,$U,"body":{}},
  {"method":"POST","path":"/v1/audit/integrity","status":200,$U,"body":{"valid":true,"checkedCount":12,"brokenLinks":[]}},
  {"method":"PUT","path":"/v1/attention/sync","status":200,$A,"body":{}}
]
EOF
}

start_server() {
  local routes_json="$1"
  local routes_file="$TMP/routes.json"
  printf '%s' "$routes_json" > "$routes_file"
  : > "$TMP/server.log"
  rm -f "$TMP/port"
  python3 "$MOCK_SERVER" "$routes_file" "$TMP/port" "$TMP/server.log" &
  SERVER_PID=$!
  for _ in $(seq 1 50); do
    [ -s "$TMP/port" ] && break
    sleep 0.1
  done
  if [ ! -s "$TMP/port" ]; then
    # The arms below would assert against no server: say the suite could not
    # run rather than report their failures as the script's.
    echo "HARNESS ERROR: the mock server did not start" >&2
    exit 2
  fi
  PORT="$(cat "$TMP/port")"
}

stop_server() {
  if [ -n "$SERVER_PID" ]; then
    kill "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
    if kill -0 "$SERVER_PID" 2>/dev/null; then
      echo "WARN: mock server PID $SERVER_PID still alive after kill" >&2
    fi
    SERVER_PID=""
  fi
}

# --- Scenario 1: all-green run -> exit 0 ------------------------------------
start_server "$(all_green_routes)"

OUT="$TMP/scenario1.out"
SUMMARY="$TMP/scenario1.summary"
: > "$SUMMARY"
PLATFORM_SMOKE_BASE_URL="http://127.0.0.1:${PORT}" \
PLATFORM_SMOKE_API_KEY="$FAKE_TOKEN" \
PLATFORM_SMOKE_ACCESS_KEY="$FAKE_ACCESS_KEY" \
GITHUB_STEP_SUMMARY="$SUMMARY" \
  bash "$SCRIPT" > "$OUT" 2>&1
RC=$?
check "all-green run exits 0" "$([ "$RC" -eq 0 ] && echo 0 || echo 1)"
check "all-green summary reports all-2xx" "$(contains "$SUMMARY" "Every probe that ran passed." && echo 0 || echo 1)"
check "all-green output has no FAIL rows" "$(not_contains "$OUT" $'\tFAIL' && echo 0 || echo 1)"
check "all-green output shows agent heartbeat resolved the registered id" "$(contains "$OUT" "agent-123" && echo 0 || echo 1)"

stop_server

# --- Scenario 2: a 401 fails the run loudly ---------------------------------
ROUTES_401=$(all_green_routes | python3 -c '
import json, sys
routes = json.load(sys.stdin)
for r in routes:
    if r["method"] == "GET" and r["path"] == "/v1/analytics/health":
        r["status"] = 401
        r["body"] = {"error": "unauthorized"}
print(json.dumps(routes))
')
start_server "$ROUTES_401"

OUT="$TMP/scenario2.out"
SUMMARY="$TMP/scenario2.summary"
: > "$SUMMARY"
PLATFORM_SMOKE_BASE_URL="http://127.0.0.1:${PORT}" \
PLATFORM_SMOKE_API_KEY="$FAKE_TOKEN" \
PLATFORM_SMOKE_ACCESS_KEY="$FAKE_ACCESS_KEY" \
GITHUB_STEP_SUMMARY="$SUMMARY" \
  bash "$SCRIPT" > "$OUT" 2>&1
RC=$?
check "a 401 makes the run exit non-zero" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "a 401 emits a loud ::error:: AUTH FAILURE annotation" "$(contains "$OUT" "::error::AUTH FAILURE" && echo 0 || echo 1)"
check "a 401 names the offending status in the message" "$(contains "$OUT" "returned 401" && echo 0 || echo 1)"
check "summary marks the 401 endpoint FAIL (auth)" "$(contains "$SUMMARY" "FAIL (auth)" && echo 0 || echo 1)"
check "summary calls out that surfaces failed" "$(contains "$SUMMARY" "One or more probes failed" && echo 0 || echo 1)"

stop_server

# --- Scenario 3: a missing credential skips the whole run ----------------
# The platform answers only credentialed requests (#4115), so there is no
# anonymous tier: an unset key makes no request, says so, and exits 0.
start_server "$(all_green_routes)"
OUT="$TMP/scenario3.out"
SUMMARY="$TMP/scenario3.summary"
: > "$SUMMARY"
PLATFORM_SMOKE_BASE_URL="http://127.0.0.1:${PORT}" \
PLATFORM_SMOKE_API_KEY="" \
PLATFORM_SMOKE_ACCESS_KEY="$FAKE_ACCESS_KEY" \
GITHUB_STEP_SUMMARY="$SUMMARY" \
  bash "$SCRIPT" > "$OUT" 2>&1
RC=$?
check "missing key exits 0" "$([ "$RC" -eq 0 ] && echo 0 || echo 1)"
check "missing key prints a ::notice:: naming PLATFORM_SMOKE_API_KEY" \
  "$(contains "$OUT" "::notice title=Platform smoke: probes skipped::PLATFORM_SMOKE_API_KEY is not set" && echo 0 || echo 1)"
check "missing key: the summary says the probes were skipped" \
  "$(contains "$SUMMARY" "Probes skipped." && echo 0 || echo 1)"
check "missing key: no request was made at all, even with the access key set" \
  "$([ ! -s "$TMP/server.log" ] && echo 0 || echo 1)"
stop_server

# API health down with the key set fails the run.
ROUTES_DOWN=$(all_green_routes | python3 -c '
import json, sys
routes = json.load(sys.stdin)
for r in routes:
    if r["path"] == "/v1/health":
        r["status"] = 503
        r["body"] = {"status": "degraded"}
print(json.dumps(routes))
')
start_server "$ROUTES_DOWN"
OUT="$TMP/scenario3c.out"
PLATFORM_SMOKE_BASE_URL="http://127.0.0.1:${PORT}" \
PLATFORM_SMOKE_API_KEY="$FAKE_TOKEN" \
PLATFORM_SMOKE_ACCESS_KEY="$FAKE_ACCESS_KEY" \
  bash "$SCRIPT" > "$OUT" 2>&1
RC=$?
check "API health 503 with the key set exits non-zero" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "API health 503 is reported" "$(contains "$OUT" "API health (GET /v1/health) returned 503" && echo 0 || echo 1)"
stop_server

# A 200 health whose body is not status "ok" fails the run.
ROUTES_DEGRADED=$(all_green_routes | python3 -c '
import json, sys
routes = json.load(sys.stdin)
for r in routes:
    if r["path"] == "/v1/health":
        r["body"] = {"status": "degraded"}
print(json.dumps(routes))
')
start_server "$ROUTES_DEGRADED"
OUT="$TMP/scenario3d.out"
PLATFORM_SMOKE_BASE_URL="http://127.0.0.1:${PORT}" \
PLATFORM_SMOKE_API_KEY="$FAKE_TOKEN" \
PLATFORM_SMOKE_ACCESS_KEY="$FAKE_ACCESS_KEY" \
  bash "$SCRIPT" > "$OUT" 2>&1
RC=$?
check "API health 200 without status ok exits non-zero" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "API health 200 without status ok is reported" \
  "$(contains "$OUT" "API health returned 200 but its body does not carry status" && echo 0 || echo 1)"
stop_server

# No probe is anonymous and none expects a 401 (#4115).
check "the script has no anonymous probe helper" \
  "$(not_contains "$SCRIPT" "call_anon" && echo 0 || echo 1)"
check "the script has no expected-401 probe" \
  "$(grep -qE '^call[^ ]* .* 401$' "$SCRIPT" && echo 1 || echo 0)"

# No base URL means the public API the daemon uses (#2401).
check "the default target is the public API the daemon uses" \
  "$(grep -qF 'PLATFORM_SMOKE_BASE_URL:-https://api.nightgauge.dev}' "$SCRIPT" \
    && grep -qF 'BaseURL:      "https://api.nightgauge.dev"' internal/platform/client.go && echo 0 || echo 1)"

# --- Scenario 4: the credential never appears in any output ----------------
start_server "$(all_green_routes)"

OUT="$TMP/scenario4.out"
SUMMARY="$TMP/scenario4.summary"
: > "$SUMMARY"
PLATFORM_SMOKE_BASE_URL="http://127.0.0.1:${PORT}" \
PLATFORM_SMOKE_API_KEY="$FAKE_TOKEN" \
PLATFORM_SMOKE_ACCESS_KEY="$FAKE_ACCESS_KEY" \
GITHUB_STEP_SUMMARY="$SUMMARY" \
  bash "$SCRIPT" > "$OUT" 2>&1

# Sanity: the mock server DID receive the real token as the bearer — otherwise
# "the token never leaks" would be true only because it was never sent.
check "the mock server actually received the bearer token" "$(contains "$TMP/server.log" "Bearer ${FAKE_TOKEN}" && echo 0 || echo 1)"

cat "$OUT" "$SUMMARY" > "$TMP/scenario4.combined"
# Each route gets its own bearer (#4290): the session token on the user-scoped
# routes, the access key on the sign-in alone, the account key everywhere else,
# health included. Every user-scoped path was actually reached.
check "each route carried the right bearer, health included" \
  "$(python3 -c 'import json,sys
rows=[json.loads(l) for l in open(sys.argv[1])]
key, access, session = sys.argv[2], sys.argv[3], sys.argv[4]
user = set(sys.argv[5].split())
def want(path):
    p = path.split("?", 1)[0]
    if p == "/v1/auth/access-key": return access
    return session if p in user else key
ok = rows and all(r["auth"] == "Bearer " + want(r["path"]) for r in rows)
ok = ok and any(r["path"] == "/v1/health" for r in rows)
ok = ok and user <= {r["path"].split("?", 1)[0] for r in rows}
sys.exit(0 if ok else 1)' "$TMP/server.log" "$FAKE_TOKEN" "$FAKE_ACCESS_KEY" "$FAKE_SESSION" "$USER_PATHS" && echo 0 || echo 1)"
check "the sign-in body carries the same access key as its header" \
  "$(python3 -c 'import json,sys
rows=[json.loads(l) for l in open(sys.argv[1]) if json.loads(l)["path"]=="/v1/auth/access-key"]
ok=len(rows)==1 and json.loads(rows[0]["body"])=={"access_key": sys.argv[2]}
sys.exit(0 if ok else 1)' "$TMP/server.log" "$FAKE_ACCESS_KEY" && echo 0 || echo 1)"
check "the sign-in runs before the first user-scoped probe" \
  "$(python3 -c 'import json,sys
paths=[json.loads(l)["path"].split("?",1)[0] for l in open(sys.argv[1])]
sys.exit(0 if paths.index("/v1/auth/access-key") < paths.index("/v1/analytics/health") else 1)' "$TMP/server.log" && echo 0 || echo 1)"
for secret in "$FAKE_TOKEN" "$FAKE_ACCESS_KEY" "$FAKE_SESSION" "$FAKE_REFRESH"; do
  check "no credential (${secret:0:12}…) appears in stdout/stderr/summary" "$(not_contains "$TMP/scenario4.combined" "$secret" && echo 0 || echo 1)"
done

stop_server

# --- Scenario 5: a 200 with the fictional Health-tab shape fails ------------
# Production GET /v1/analytics/health returns PipelineHealthScore
# (compositeScore, ...). The VSCode Health tab used to decode overall_score /
# dimensions, so a 200 of that invented body still left the tab blank. A
# status-only probe cannot catch that; this canary must.
ROUTES_SHAPE=$(all_green_routes | python3 -c '
import json, sys
routes = json.load(sys.stdin)
for r in routes:
    if r["method"] == "GET" and r["path"] == "/v1/analytics/health":
        r["body"] = {
            "overall_score": 78.4,
            "dimensions": [],
            "generated_at": "2026-08-11T17:04:22Z",
            "period_days": 30,
            "total_runs": 214,
        }
print(json.dumps(routes))
')
start_server "$ROUTES_SHAPE"

OUT="$TMP/scenario5.out"
SUMMARY="$TMP/scenario5.summary"
: > "$SUMMARY"
PLATFORM_SMOKE_BASE_URL="http://127.0.0.1:${PORT}" \
PLATFORM_SMOKE_API_KEY="$FAKE_TOKEN" \
PLATFORM_SMOKE_ACCESS_KEY="$FAKE_ACCESS_KEY" \
GITHUB_STEP_SUMMARY="$SUMMARY" \
  bash "$SCRIPT" > "$OUT" 2>&1
RC=$?
check "wrong health body shape exits non-zero" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "wrong health body shape emits ::error:: naming compositeScore" "$(contains "$OUT" "compositeScore" && echo 0 || echo 1)"
check "summary marks the shape failure FAIL (shape)" "$(contains "$SUMMARY" "FAIL (shape)" && echo 0 || echo 1)"

stop_server

# --- Scenario 6: a 200 with the PUBLISHED-SPEC Runs shape fails -------------
# The platform's OpenAPI document declares GET /v1/analytics/runs as
# {items, has_more, next_cursor}; the route returns {runs, nextCursor}, and
# the platform's own route tests assert the latter. The Go client decodes the
# route's shape, so this canary must reject the documented one — a canary
# written from the spec would agree with the spec and stay green while the
# Runs tab renders nothing (#801).
#
# This is the scenario-5 lesson one level up: there, the client had invented a
# shape; here, the SPEC has.
ROUTES_RUNS_SPEC=$(all_green_routes | python3 -c '
import json, sys
routes = json.load(sys.stdin)
for r in routes:
    if r["method"] == "GET" and r["path"] == "/v1/analytics/runs":
        r["body"] = {
            "items": [{"id": "00000000-0000-4000-8000-000000000001", "issueNumber": 123}],
            "has_more": False,
            "next_cursor": None,
        }
print(json.dumps(routes))
')
start_server "$ROUTES_RUNS_SPEC"

OUT="$TMP/scenario6.out"
SUMMARY="$TMP/scenario6.summary"
: > "$SUMMARY"
PLATFORM_SMOKE_BASE_URL="http://127.0.0.1:${PORT}" \
PLATFORM_SMOKE_API_KEY="$FAKE_TOKEN" \
PLATFORM_SMOKE_ACCESS_KEY="$FAKE_ACCESS_KEY" \
GITHUB_STEP_SUMMARY="$SUMMARY" \
  bash "$SCRIPT" > "$OUT" 2>&1
RC=$?
check "spec-shaped runs body exits non-zero" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "spec-shaped runs body emits ::error:: naming runs" "$(contains "$OUT" "missing required keys: runs" && echo 0 || echo 1)"

stop_server

# --- Scenario 7: a trends 200 built from the ignored `period` fails ---------
# /trends has no `period` parameter and its query schema is .passthrough(), so
# the old canary call (`?period=week`) got a 200 built from the server default
# and asserted nothing about the body. A body missing the envelope keys the Go
# client decodes must now fail.
ROUTES_TRENDS_BAD=$(all_green_routes | python3 -c '
import json, sys
routes = json.load(sys.stdin)
for r in routes:
    if r["method"] == "GET" and r["path"] == "/v1/analytics/trends":
        r["body"] = {"current": [], "previous": [], "period": "week"}
print(json.dumps(routes))
')
start_server "$ROUTES_TRENDS_BAD"

OUT="$TMP/scenario7.out"
SUMMARY="$TMP/scenario7.summary"
: > "$SUMMARY"
PLATFORM_SMOKE_BASE_URL="http://127.0.0.1:${PORT}" \
PLATFORM_SMOKE_API_KEY="$FAKE_TOKEN" \
PLATFORM_SMOKE_ACCESS_KEY="$FAKE_ACCESS_KEY" \
GITHUB_STEP_SUMMARY="$SUMMARY" \
  bash "$SCRIPT" > "$OUT" 2>&1
RC=$?
check "pre-#801 trends body exits non-zero" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "pre-#801 trends body emits ::error:: naming the envelope keys" "$(contains "$OUT" "missing required keys" && echo 0 || echo 1)"

stop_server

# --- Scenario 8: the pre-#803 compliance-list body fails ---------------------
# GET /v1/audit/reports returns {items: [...]}. The Go client decoded
# {reports, nextCursor, hasMore} — three keys the route has never emitted — so
# a 200 rendered an empty Compliance tab while this canary, which probed the
# endpoint for status only, stayed green (#803).
ROUTES_REPORTS_BAD=$(all_green_routes | python3 -c '
import json, sys
routes = json.load(sys.stdin)
for r in routes:
    if r["method"] == "GET" and r["path"] == "/v1/audit/reports":
        r["body"] = {
            "reports": [{"id": "rpt-1", "status": "ready"}],
            "nextCursor": None,
            "hasMore": False,
        }
print(json.dumps(routes))
')
start_server "$ROUTES_REPORTS_BAD"

OUT="$TMP/scenario8.out"
SUMMARY="$TMP/scenario8.summary"
: > "$SUMMARY"
PLATFORM_SMOKE_BASE_URL="http://127.0.0.1:${PORT}" \
PLATFORM_SMOKE_API_KEY="$FAKE_TOKEN" \
PLATFORM_SMOKE_ACCESS_KEY="$FAKE_ACCESS_KEY" \
GITHUB_STEP_SUMMARY="$SUMMARY" \
  bash "$SCRIPT" > "$OUT" 2>&1
RC=$?
check "pre-#803 compliance body exits non-zero" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "pre-#803 compliance body emits ::error:: naming items" "$(contains "$OUT" "missing required keys: items" && echo 0 || echo 1)"

stop_server

# --- Scenario 9: the pre-#822 integrity body fails ---------------------------
# POST /v1/audit/integrity returns {valid, checkedCount, brokenLinks}. The Go
# client decoded {valid, checkedCount, windowDays, message, checkedAt} — three
# of those five have never been sent — and it posted to /v1/audit/integrity/
# verify, a path the platform never mounted. The probe checked status only, so
# neither half was visible here (#822).
ROUTES_INTEGRITY_BAD=$(all_green_routes | python3 -c '
import json, sys
routes = json.load(sys.stdin)
for r in routes:
    if r["method"] == "POST" and r["path"] == "/v1/audit/integrity":
        r["body"] = {
            "valid": True,
            "checkedCount": 12,
            "windowDays": 30,
            "message": "All entries valid",
            "checkedAt": "2026-05-01T00:00:00Z",
        }
print(json.dumps(routes))
')
start_server "$ROUTES_INTEGRITY_BAD"

OUT="$TMP/scenario9.out"
SUMMARY="$TMP/scenario9.summary"
: > "$SUMMARY"
PLATFORM_SMOKE_BASE_URL="http://127.0.0.1:${PORT}" \
PLATFORM_SMOKE_API_KEY="$FAKE_TOKEN" \
PLATFORM_SMOKE_ACCESS_KEY="$FAKE_ACCESS_KEY" \
GITHUB_STEP_SUMMARY="$SUMMARY" \
  bash "$SCRIPT" > "$OUT" 2>&1
RC=$?
check "pre-#822 integrity body exits non-zero" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "pre-#822 integrity body emits ::error:: naming brokenLinks" "$(contains "$OUT" "missing required keys: brokenLinks" && echo 0 || echo 1)"

stop_server

# --- Scenario 10: a platform mounting only the old verify path fails ---------
# The arm that goes red if the path is ever reverted. The mock answers an
# unmapped path with an empty 200 — the friendliest possible wrong answer, and
# still redder than what the real platform would send — so what catches this is
# the shape assertion, not the status. That is the point: a status-only probe
# would call an empty 200 from a path nobody mounts a PASS.
ROUTES_NO_VERIFY_ALIAS=$(all_green_routes | python3 -c '
import json, sys
routes = json.load(sys.stdin)
for r in routes:
    if r["method"] == "POST" and r["path"] == "/v1/audit/integrity":
        r["path"] = "/v1/audit/integrity/verify"
print(json.dumps(routes))
')
start_server "$ROUTES_NO_VERIFY_ALIAS"

OUT="$TMP/scenario10.out"
SUMMARY="$TMP/scenario10.summary"
: > "$SUMMARY"
PLATFORM_SMOKE_BASE_URL="http://127.0.0.1:${PORT}" \
PLATFORM_SMOKE_API_KEY="$FAKE_TOKEN" \
PLATFORM_SMOKE_ACCESS_KEY="$FAKE_ACCESS_KEY" \
GITHUB_STEP_SUMMARY="$SUMMARY" \
  bash "$SCRIPT" > "$OUT" 2>&1
RC=$?
check "a platform that mounts only the old verify path exits non-zero" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "the integrity row names every key the empty body is missing" "$(contains "$OUT" "missing required keys: valid checkedCount brokenLinks" && echo 0 || echo 1)"

stop_server

# --- Scenario 12: no access key -> user-scoped rows SKIP, run passes (#4290) --
start_server "$(all_green_routes)"
OUT="$TMP/scenario12.out"
SUMMARY="$TMP/scenario12.summary"
: > "$SUMMARY"
PLATFORM_SMOKE_BASE_URL="http://127.0.0.1:${PORT}" \
PLATFORM_SMOKE_API_KEY="$FAKE_TOKEN" \
PLATFORM_SMOKE_ACCESS_KEY="" \
GITHUB_STEP_SUMMARY="$SUMMARY" \
  bash "$SCRIPT" > "$OUT" 2>&1
RC=$?
check "no access key: the run still exits 0" "$([ "$RC" -eq 0 ] && echo 0 || echo 1)"
check "no access key: a ::notice:: names PLATFORM_SMOKE_ACCESS_KEY" \
  "$(contains "$OUT" "::notice title=Platform smoke: user-scoped probes skipped::PLATFORM_SMOKE_ACCESS_KEY is not set" && echo 0 || echo 1)"
check "no access key: all eight user-scoped rows are SKIP, none PASS" \
  "$([ "$(grep -c 'SKIP (PLATFORM_SMOKE_ACCESS_KEY not set)' "$OUT")" -eq 8 ] \
    && [ "$(grep -E '^(Analytics (health|trends|cost)|Audit (reports|log retention|integrity))' "$OUT" | grep -c 'PASS')" -eq 0 ] && echo 0 || echo 1)"
check "no access key: the summary counts the skipped probes" \
  "$(contains "$SUMMARY" "8 user-scoped probes skipped (not run)" && echo 0 || echo 1)"
check "no access key: no sign-in and no user-scoped request was sent" \
  "$(python3 -c 'import json,sys
paths={json.loads(l)["path"].split("?",1)[0] for l in open(sys.argv[1])}
bad=set(sys.argv[2].split())|{"/v1/auth/access-key"}
sys.exit(0 if paths and not (paths & bad) else 1)' "$TMP/server.log" "$USER_PATHS" && echo 0 || echo 1)"
check "no access key: the account-scoped probes still ran" \
  "$(contains "$TMP/server.log" '"/v1/analytics/runs?limit=1"' && echo 0 || echo 1)"
stop_server

# --- Scenario 13: a refused access key fails the run (#4290) -----------------
start_server "$(all_green_routes)"
OUT="$TMP/scenario13.out"
SUMMARY="$TMP/scenario13.summary"
: > "$SUMMARY"
PLATFORM_SMOKE_BASE_URL="http://127.0.0.1:${PORT}" \
PLATFORM_SMOKE_API_KEY="$FAKE_TOKEN" \
PLATFORM_SMOKE_ACCESS_KEY="ng_live_WRONG" \
GITHUB_STEP_SUMMARY="$SUMMARY" \
  bash "$SCRIPT" > "$OUT" 2>&1
RC=$?
check "a refused access key exits non-zero" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "a refused access key is an AUTH FAILURE on the sign-in" \
  "$(contains "$OUT" "::error::AUTH FAILURE — Access-key sign-in" && echo 0 || echo 1)"
check "a refused access key fails the user-scoped rows, never skips them" \
  "$([ "$(grep -c 'FAIL (no session: the access-key sign-in returned 401)' "$OUT")" -eq 8 ] && not_contains "$OUT" "SKIP (" && echo 0 || echo 1)"
check "a refused access key sends no user-scoped request" \
  "$(python3 -c 'import json,sys
paths={json.loads(l)["path"].split("?",1)[0] for l in open(sys.argv[1])}
sys.exit(0 if not (paths & set(sys.argv[2].split())) else 1)' "$TMP/server.log" "$USER_PATHS" && echo 0 || echo 1)"
stop_server

# --- Scenario 14: a sign-in 200 without a token fails the run (#4290) -------
ROUTES_NO_TOKEN=$(all_green_routes | python3 -c '
import json, sys
routes = json.load(sys.stdin)
for r in routes:
    if r["path"] == "/v1/auth/access-key":
        r["body"] = {"status": "authorized"}
print(json.dumps(routes))
')
start_server "$ROUTES_NO_TOKEN"
OUT="$TMP/scenario14.out"
PLATFORM_SMOKE_BASE_URL="http://127.0.0.1:${PORT}" \
PLATFORM_SMOKE_API_KEY="$FAKE_TOKEN" \
PLATFORM_SMOKE_ACCESS_KEY="$FAKE_ACCESS_KEY" \
  bash "$SCRIPT" > "$OUT" 2>&1
RC=$?
check "a sign-in without an access_token exits non-zero" "$([ "$RC" -ne 0 ] && echo 0 || echo 1)"
check "a sign-in without an access_token is reported" \
  "$(contains "$OUT" "without an access_token" && echo 0 || echo 1)"
stop_server

# --- Scenario 11: the workflow is dispatch-only and targets production -----
# The daily cron failed 9/9 scheduled runs (08-20..08-28) at the credential
# guard while no credential was provisioned, and a scheduled run attaches its
# check-run to `main`'s HEAD, so it also made the post-merge `check-runs` query
# AGENTS.md mandates report a failure against unrelated merges (#1087). The
# canary is dispatched after each production deploy instead (#2401).
#
# This asserts the trigger set directly, on the parsed YAML rather than on a
# grep of the file, which cannot tell a comment from a trigger. Scenario 3
# above proves a missing credential skips the run.
WF=".github/workflows/platform-smoke.yml"
TRIGGERS="$(python3 - "$WF" <<'PYEOF'
import sys, json

# Stdlib-only: no PyYAML on a bare runner. `on:` is a top-level mapping whose
# keys are the trigger names; take the keys of that block, ignoring comments.
lines = open(sys.argv[1], encoding="utf-8").read().splitlines()
triggers, inside = [], False
for line in lines:
    stripped = line.split("#", 1)[0].rstrip()
    if not stripped:
        continue
    if not line.startswith((" ", "\t")):
        inside = stripped.rstrip(":") in ("on", '"on"', "'on'") and stripped.endswith(":")
        continue
    if inside and len(line) - len(line.lstrip()) == 2:
        key = stripped.strip().split(":", 1)[0].strip()
        if key:
            triggers.append(key)
print(" ".join(triggers))
PYEOF
)"

check "the smoke workflow still has a workflow_dispatch trigger" \
  "$(grep -qw workflow_dispatch <<<"$TRIGGERS" && echo 0 || echo 1)"
check "the smoke workflow has NO schedule trigger (#1087)" \
  "$(grep -qw schedule <<<"$TRIGGERS" && echo 1 || echo 0)"
# shellcheck disable=SC2016 # a literal GitHub expression, not a shell one
check "the workflow passes the production test account's API key" \
  "$(contains "$WF" 'PLATFORM_SMOKE_API_KEY: ${{ secrets.PLATFORM_SMOKE_API_KEY }}' && echo 0 || echo 1)"
# shellcheck disable=SC2016 # a literal GitHub expression, not a shell one
check "the workflow passes the test account's access key (#4290)" \
  "$(contains "$WF" 'PLATFORM_SMOKE_ACCESS_KEY: ${{ secrets.PLATFORM_SMOKE_ACCESS_KEY }}' && echo 0 || echo 1)"
check "the workflow no longer names the session-token secret" \
  "$(not_contains "$WF" PLATFORM_SMOKE_SESSION_TOKEN && echo 0 || echo 1)"
check "the workflow targets no other deployment (#2401)" \
  "$(grep -qi 'staging' "$WF" && echo 1 || echo 0)"

# --- The mock binds without a reverse-DNS lookup (#2984) --------------------
# With socket.getfqdn made to raise, the mock must still publish its port.
printf '[]' > "$TMP/dns-routes.json"
rm -f "$TMP/dns-port"
python3 -I -c "$(printf 'import runpy, socket, sys\ndef no_dns(*a, **k): raise RuntimeError(\"socket.getfqdn called at bind (#2984)\")\nsocket.getfqdn = no_dns\nsys.argv = sys.argv[1:]\nrunpy.run_path(sys.argv[0], run_name=\"__main__\")')" \
  "$MOCK_SERVER" "$TMP/dns-routes.json" "$TMP/dns-port" "$TMP/dns.log" 2>"$TMP/dns.err" &
DNS_PID=$!
for _ in $(seq 1 50); do
  [ -s "$TMP/dns-port" ] && break
  sleep 0.1
done
check "mock server starts with socket.getfqdn raising" \
  "$([ -s "$TMP/dns-port" ] && curl -s -o /dev/null "http://127.0.0.1:$(cat "$TMP/dns-port")/v1/health" && echo 0 || echo 1)"
kill "$DNS_PID" 2>/dev/null || true
wait "$DNS_PID" 2>/dev/null || true

echo ""
echo "=== $PASS passed, $FAIL failed ==="
[ "$FAIL" -eq 0 ]
