#!/usr/bin/env bash
#
# test-go-test-cache.sh — the local gate's use of Go's test cache (#3208).
#
#   - check-go-test-skips.py counts cached packages, still accounts the skips a
#     cached package replays, and never reports a cached package as skipped;
#   - ci-local-go-test.sh's rest and shard steps (#3209) pass -count=1 only
#     under CI_LOCAL_NO_TEST_CACHE=1, and the rest steps run the always-uncached
#     list otherwise (plain and --race);
#   - go-test-uncached.py runs each package's entries with -count=1 -run, fails
#     on a failing listed test, and fails naming a listed test that ran nothing;
#   - a go test the runner starts that is killed by a signal is a HARNESS ERROR
#     naming the signal and the running tests, exit 128+N (143 for SIGTERM), not
#     a failed package or stale entries; beside a real failure it stays exit 1
#     (#3646, #3653).
#
# A stub `go` that records its argv, so seconds.
# Run: bash scripts/test-go-test-cache.sh   (also run by scripts/ci-local.sh)
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SKIPS="$REPO_ROOT/scripts/check-go-test-skips.py"
GO_TEST="$REPO_ROOT/scripts/ci-local-go-test.sh"
UNCACHED="$REPO_ROOT/scripts/go-test-uncached.py"
PASS=0
FAIL=0
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

check() { # $1 label; status of the previous command
  if [ "$2" -eq 0 ]; then
    echo "  ✓ $1"
    PASS=$((PASS + 1))
  else
    echo "  ✗ $1"
    FAIL=$((FAIL + 1))
  fi
}

# An allowlisted skip, so the cached replay of a skip is accountable.
ALLOWED_SKIP="$(sed -e 's/#.*//' -e 's/[[:space:]]*$//' "$REPO_ROOT/scripts/go-test-skip-allowlist.txt" \
  | grep -v '^$' | sed -n 1p)"
if [ -z "$ALLOWED_SKIP" ]; then
  echo "HARNESS ERROR: go-test-skip-allowlist.txt has no entry to replay"
  exit 1
fi
SKIP_PKG="${ALLOWED_SKIP%.*}"
SKIP_TEST="${ALLOWED_SKIP##*.}"

# ── skip accounting over a stream with cached packages ─────────────────────
cat > "$TMP/cached.json" <<JSON
{"Action":"start","Package":"$SKIP_PKG"}
{"Action":"run","Package":"$SKIP_PKG","Test":"$SKIP_TEST"}
{"Action":"skip","Package":"$SKIP_PKG","Test":"$SKIP_TEST","Elapsed":0}
{"Action":"output","Package":"$SKIP_PKG","Output":"ok  \t$SKIP_PKG\t(cached)\n"}
{"Action":"pass","Package":"$SKIP_PKG","Elapsed":0}
{"Action":"run","Package":"example/cached","Test":"TestA"}
{"Action":"pass","Package":"example/cached","Test":"TestA","Elapsed":0}
{"Action":"output","Package":"example/cached","Output":"ok  \texample/cached\t(cached)\n"}
{"Action":"pass","Package":"example/cached","Elapsed":0}
{"Action":"run","Package":"example/ran","Test":"TestB"}
{"Action":"pass","Package":"example/ran","Test":"TestB","Elapsed":0.1}
{"Action":"output","Package":"example/ran","Output":"ok  \texample/ran\t0.2s\n"}
{"Action":"pass","Package":"example/ran","Elapsed":0.2}
{"Action":"output","Package":"example/notests","Output":"?   \texample/notests\t[no test files]\n"}
{"Action":"skip","Package":"example/notests","Elapsed":0}
JSON
out="$(python3 "$SKIPS" "$TMP/cached.json" 2>&1)"
check "accounting passes on a cached stream" $?
grep -qx 'Go test packages: 1 ran, 2 cached' <<<"$out"
check "it counts 1 package ran and 2 cached (no-test-files package is neither)" $?
grep -qF "SKIP $ALLOWED_SKIP" <<<"$out"
check "a skip replayed from the cache is still accounted" $?
! grep -q 'example/cached' <<<"$out"
check "a cached package is not reported as skipped" $?

cp "$TMP/cached.json" "$TMP/cached-unlisted.json"
printf '%s\n' '{"Action":"skip","Package":"example/cached","Test":"TestUnlisted","Elapsed":0}' \
  >> "$TMP/cached-unlisted.json"
python3 "$SKIPS" "$TMP/cached-unlisted.json" >/dev/null 2>&1
[ $? -eq 1 ]
check "an unlisted skip replayed from the cache still fails" $?

# ── stub go: argv recorder ─────────────────────────────────────────────────
mkdir -p "$TMP/bin" "$TMP/repo"
cat > "$TMP/bin/go" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "$STUB_ARGV"
if [ "$1" = list ]; then printf '%s\n' example/sharded example/rest; exit 0; fi
pkg="${!#}"
run=""
for ((i = 1; i < $#; i++)); do
  [ "${!i}" = "-run" ] && { j=$((i + 1)); run="${!j}"; }
done
if [ -n "$run" ]; then
  # Emit a run event for each name in ^(A|B)$, except STUB_MISSING.
  names="${run#^(}"; names="${names%)\$}"
  IFS='|' read -ra list <<<"$names"
  for t in "${list[@]}"; do
    [ "$t" = "${STUB_MISSING:-}" ] && continue
    echo "{\"Action\":\"run\",\"Package\":\"$pkg\",\"Test\":\"$t\"}"
    case " ${STUB_SIGTERM:-} " in *" $t "*) kill -TERM $$ ;; esac
    echo "{\"Action\":\"pass\",\"Package\":\"$pkg\",\"Test\":\"$t\"}"
  done
fi
echo "{\"Action\":\"pass\",\"Package\":\"$pkg\"}"
exit "${STUB_EXIT:-0}"
STUB
chmod +x "$TMP/bin/go"
export PATH="$TMP/bin:$PATH"
export STUB_ARGV="$TMP/argv"
cat > "$TMP/list.txt" <<'LIST'
# header comment
example/one TestAlpha   # reason
example/one TestBeta
example/two TestGamma
LIST
export GO_TEST_UNCACHED_LIST="$TMP/list.txt"
printf 'shard example/sharded 2\n' > "$TMP/shards.txt"
export GO_TEST_SHARD_CONFIG="$TMP/shards.txt"

cd "$TMP/repo" || { echo "HARNESS ERROR: no fixture directory"; exit 1; }
if ! { git init -q && git config user.email t@example.com && git config user.name t &&
  printf 'go-test.json\n' > .gitignore && git add -A && git commit -qm init; }; then
  echo "HARNESS ERROR: fixture repository could not be created"
  exit 1
fi

STATE="$TMP/state"
mkdir -p "$STATE/plain" "$STATE/race"
: > "$STUB_ARGV"
bash "$GO_TEST" --rest 20m "$STATE" >/dev/null 2>&1
check "the cached plain rest pass succeeds" $?
FIRST_ARGV="$(sed -n 2p "$STUB_ARGV")"
[ "$FIRST_ARGV" = 'test -json -timeout 20m example/rest' ]
check "the plain rest pass runs the unsharded packages without -count=1 by default" $?
grep -qx -- "test -json -count=1 -timeout 20m -run ^(TestAlpha|TestBeta)\$ example/one" "$STUB_ARGV"
check "the listed tests run per package with -count=1 -run '^(A|B)\$'" $?
grep -q '"Package":"example/two","Test":"TestGamma"' "$STATE/plain/rest.json"
check "the uncached run's events are appended to the plain rest's JSON" $?

: > "$STUB_ARGV"
CI_LOCAL_NO_TEST_CACHE=1 bash "$GO_TEST" --rest 20m "$STATE" >/dev/null 2>&1
check "the uncached plain rest pass succeeds" $?
grep -qx -- 'test -json -count=1 -timeout 20m example/rest' "$STUB_ARGV" &&
  [ "$(grep -c '^test' "$STUB_ARGV")" -eq 1 ]
check "CI_LOCAL_NO_TEST_CACHE=1 adds -count=1 and skips the separate list run" $?

: > "$STUB_ARGV"
bash "$GO_TEST" --rest --race 20m "$STATE" >/dev/null 2>&1
check "the cached race rest pass succeeds" $?
[ "$(sed -n 2p "$STUB_ARGV")" = 'test -json -race -timeout 20m example/rest' ]
check "the race rest pass runs go test -race without -count=1" $?
grep -qx -- "test -json -count=1 -race -timeout 20m -run ^(TestGamma)\$ example/two" "$STUB_ARGV"
check "the race pass runs the list with -race" $?
! grep -q 'TestGamma' "$STATE/race/rest.json"
check "the race pass keeps no events for the list run" $?

: > "$STUB_ARGV"
CI_LOCAL_NO_TEST_CACHE=1 bash "$GO_TEST" --rest --race 20m "$STATE" >/dev/null 2>&1
grep -qx -- 'test -json -race -count=1 -timeout 20m example/rest' "$STUB_ARGV" &&
  [ "$(grep -c '^test' "$STUB_ARGV")" -eq 1 ]
check "CI_LOCAL_NO_TEST_CACHE=1 race pass is -count=1 with no list run" $?

printf '{"packages":{"example/sharded":{"shards":[["TestAlpha"],["TestBeta"]],"tests":2}}}' \
  > "$STATE/plan.json"
: > "$STUB_ARGV"
bash "$GO_TEST" --shard 20m "$STATE" example/sharded 2 >/dev/null 2>&1
CI_LOCAL_NO_TEST_CACHE=1 bash "$GO_TEST" --shard --race 20m "$STATE" example/sharded 2 >/dev/null 2>&1
[ "$(cat "$STUB_ARGV")" = "$(printf '%s\n' \
  'test -json -timeout 20m -run ^(TestBeta)$ example/sharded' \
  'test -json -race -count=1 -timeout 20m -run ^(TestBeta)$ example/sharded')" ]
check "a shard step is cached by default and -count=1 only under CI_LOCAL_NO_TEST_CACHE=1" $?

# ── the runner's failure modes ─────────────────────────────────────────────
err="$(STUB_MISSING=TestBeta python3 "$UNCACHED" --list "$TMP/list.txt" 2>&1 >/dev/null)"
[ $? -eq 1 ]
check "a listed test that ran nothing fails the runner" $?
grep -qF 'example/one TestBeta' <<<"$err"
check "the stale entry is named" $?

err="$(STUB_EXIT=1 python3 "$UNCACHED" --list "$TMP/list.txt" 2>&1 >/dev/null)"
[ $? -eq 1 ]
check "a failing go test fails the runner" $?
grep -qx '  example/one' <<<"$err" && ! grep -q '^HARNESS ERROR:' <<<"$err"
check "a failing package is listed and declares no HARNESS ERROR" $?

: > "$STUB_ARGV"
err="$(STUB_SIGTERM=TestAlpha python3 "$UNCACHED" --list "$TMP/list.txt" 2>&1 >/dev/null)"
[ $? -eq 143 ]
check "a go test killed by a signal exits 128+N (143)" $?
grep -q -- '-run ^(TestGamma)\$ example/two' "$STUB_ARGV"
check "the runner moves on to the next package after a kill" $?
grep -q '^HARNESS ERROR:.*SIGTERM' <<<"$err"
check "the kill is declared a HARNESS ERROR naming the signal" $?
grep -qx 'go-test-uncached: go test was killed by SIGTERM; tests still running: example/one TestAlpha' \
  <<<"$err"
check "the kill names the test still running" $?
! grep -q 'FAIL: always-uncached tests failed in:' <<<"$err" && ! grep -q 'ran no test' <<<"$err"
check "a killed package is neither a failed package nor stale entries" $?

err="$(STUB_SIGTERM='TestAlpha TestGamma' python3 "$UNCACHED" --list "$TMP/list.txt" 2>&1 >/dev/null)"
[ $? -eq 143 ] && grep -q '^HARNESS ERROR:.*SIGTERM' <<<"$err"
check "two killed packages still exit 128+N and declare a HARNESS ERROR" $?

err="$(STUB_SIGTERM=TestAlpha STUB_MISSING=TestGamma python3 "$UNCACHED" \
  --list "$TMP/list.txt" 2>&1 >/dev/null)"
[ $? -eq 1 ]
check "a kill beside a stale entry stays exit 1" $?
grep -qF 'example/two TestGamma' <<<"$err" && ! grep -q '^HARNESS ERROR:' <<<"$err"
check "the mixed run names the stale entry and declares no HARNESS ERROR" $?
grep -qx 'go-test-uncached: go test was killed by SIGTERM; tests still running: example/one TestAlpha' \
  <<<"$err"
check "the mixed run still reports the kill" $?

printf 'example/one\n' > "$TMP/bad.txt"
python3 "$UNCACHED" --list "$TMP/bad.txt" >/dev/null 2>&1
[ $? -eq 2 ]
check "a malformed list line is refused" $?

# The real list parses, and every entry names a test that exists in its package.
cd "$REPO_ROOT" || exit 1
python3 - "$REPO_ROOT/scripts/go-test-uncached.txt" <<'PY'
import glob, os, re, sys
mod = "github.com/nightgauge/nightgauge/"
bad = []
for line in open(sys.argv[1]):
    line = line.split("#", 1)[0].strip()
    if not line:
        continue
    pkg, test = line.split()
    files = glob.glob(os.path.join(pkg[len(mod):], "*_test.go")) if pkg.startswith(mod) else []
    pat = re.compile(r"^func %s\(t \*testing\.T\)" % re.escape(test), re.M)
    if not any(pat.search(open(f).read()) for f in files):
        bad.append(line)
if bad:
    print("missing:\n  " + "\n  ".join(bad))
    sys.exit(1)
PY
check "every entry in scripts/go-test-uncached.txt names an existing test" $?

echo "passed=$PASS failed=$FAIL"
[ "$FAIL" -eq 0 ]
