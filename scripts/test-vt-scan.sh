#!/usr/bin/env bash
# Offline self-test for scripts/vt-scan.sh (#2946).
#
# The scanner talks to a local stand-in for the VirusTotal v3 API
# (scripts/testdata/vt-scan/stub-api.py) on 127.0.0.1, so no arm reaches
# VirusTotal and no arm needs a real key. The stub picks each file's verdict
# from a marker in its bytes and logs every request, so an arm can assert the
# verdict, the exit code, which endpoint was used and that the key travelled
# only as a header.
#
# The arms that matter most are the fail-closed ones: every answer that is not
# a parsed, clean report must be exit 2 with a HARNESS ERROR line, never 0.
#
# Run: bash scripts/test-vt-scan.sh   (also run by scripts/ci-local.sh)
#
# AC traceability (#4213). Each clause of AC 2 and AC 5 maps to the arms whose
# ok lines carry that label:
#   AC 2, source stays reanalysed / reanalysed-after-ml:
#     "AC 2 pending refresh", "AC 2 judged refresh", "AC 2 judged !ml re-check"
#   AC 2, lookup_analysis_date unchanged:
#     "AC 2 pending refresh", "AC 2 refresh outside its window"
#   AC 2, first_sight unchanged:
#     "AC 2 first_sight kept", "AC 2 judged !ml re-check", "AC 2 pending !ml re-check"
#   AC 2, judged only when last_analysis_date is strictly later than the lookup's:
#     "AC 2 strictly later" (three arms), "AC 2 !ml re-check not newer"
#   AC 2, judged only inside today's reanalysis_window:
#     "AC 2 inside window", "AC 2 refresh outside its window"
#   AC 5, each re-upload counted as upload:
#     "AC 5 refresh classes", "AC 5 refresh + re-check", "AC 5 pending !ml re-check"
#   AC 5, counted against VT_MAX_REQUESTS:
#     "AC 5 VT_MAX_REQUESTS", "AC 5 quota gate before a refresh"
#   AC 5, requests_by_class keeps its five keys:
#     the request_classes helper, "AC 5 refresh classes"
#   AC 5, the quota estimate still bounds the run:
#     "AC 5 quota estimate bounds the run", "AC 5 refresh + re-check"
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SUT="$SCRIPT_DIR/vt-scan.sh"
FIXTURES="$SCRIPT_DIR/testdata/vt-scan"
PASS=0
FAIL=0
ok() { echo "  ok   $1"; PASS=$((PASS + 1)); }
bad() { echo "  FAIL $1" >&2; FAIL=$((FAIL + 1)); }

# A key the stub accepts. It is distinctive so a leak is easy to grep for.
KEY="StubKey0123456789LeakCanaryAbCdEf0123456789"

WORK="$(mktemp -d)"
STUB_PID=""
cleanup() {
  if [ -n "$STUB_PID" ]; then
    kill "$STUB_PID" 2>/dev/null
    wait "$STUB_PID" 2>/dev/null
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT

command -v python3 >/dev/null 2>&1 || {
  echo "HARNESS ERROR: python3 is required to run the VirusTotal stub"
  exit 2
}

STATE="$WORK/state"
mkdir -p "$STATE" "$WORK/art"
STUB_VT_KEY="$KEY" python3 -I "$FIXTURES/stub-api.py" "$FIXTURES" "$STATE" &
STUB_PID=$!
for _ in $(seq 1 100); do
  [ -s "$STATE/port" ] && break
  sleep 0.1
done
[ -s "$STATE/port" ] || {
  echo "HARNESS ERROR: the VirusTotal stub did not start"
  exit 2
}
BASE="http://127.0.0.1:$(cat "$STATE/port")/api/v3"

art() { printf '%s\n' "$2" >"$WORK/art/$1"; echo "$WORK/art/$1"; }
CLEAN="$(art clean.js 'console.log("clean")')"
CLEAN2="$(art clean-copy.js 'console.log("clean")')"
MAL="$(art mal.bin 'payload VT-STUB-MALICIOUS')"
SUSP="$(art susp.bin 'payload VT-STUB-SUSPICIOUS')"
YARA="$(art yara.js 'payload VT-STUB-YARA')"
AISUSP="$(art ai.js 'payload VT-STUB-AI-SUSP')"
AIABSENT="$(art elf.bin 'payload VT-STUB-AI-ABSENT')"
AIODD="$(art odd.js 'payload VT-STUB-AI-ODD')"
WINAPI="$(art winapi.bin 'payload VT-STUB-WINAPI-INQUEST')"
WINAPI_YARA="$(art winapi-yara.bin 'payload VT-STUB-WINAPI-INQUEST VT-STUB-YARA')"
WINAPI_ELSE="$(art winapi-else.bin 'payload VT-STUB-WINAPI-ELSEWHERE')"
WINAPI_MAL="$(art winapi-mal.bin 'payload VT-STUB-WINAPI-INQUEST VT-STUB-MALICIOUS')"
MAL_SHA="$(shasum -a 256 "$MAL" | cut -d' ' -f1)"

REPORT="$WORK/report.json"
OUT=""
RC=0
ALL_OUT="$WORK/all-output.log"
: >"$ALL_OUT"

# scan [env assignments...] -- files...
# Each scan starts against an empty VirusTotal (a new stub epoch) unless
# KEEP_VT=1, which keeps every file the stub already analysed.
EPOCH=0
scan() {
  local envs=()
  while [ $# -gt 0 ] && [ "$1" != "--" ]; do envs+=("$1"); shift; done
  shift
  if [ "${KEEP_VT:-0}" != 1 ]; then
    EPOCH=$((EPOCH + 1))
    echo "$EPOCH" >"$STATE/epoch"
  fi
  rm -f "$REPORT" "$STATE/requests.log" "$STATE/uploads.log" "$STATE/analyses.log"
  OUT="$(env VT_API_KEY="$KEY" VT_MIN_INTERVAL=0 VT_ANALYSIS_TIMEOUT=2 \
    ${envs[@]+"${envs[@]}"} bash "$SUT" --report "$REPORT" --api-base "$BASE" "$@" 2>&1)"
  RC=$?
  printf '%s\n' "$OUT" >>"$ALL_OUT"
  [ -f "$REPORT" ] && cat "$REPORT" >>"$ALL_OUT"
}

# expect NAME RC [substring]
expect() {
  local name="$1" want="$2" needle="${3:-}"
  if [ "$RC" -ne "$want" ]; then
    bad "$name: want exit $want, got $RC"
    printf '%s\n' "$OUT" | sed 's/^/        /' >&2
  elif [ -n "$needle" ] && ! grep -qF -- "$needle" <<<"$OUT"; then
    bad "$name: output lacks '$needle'"
    printf '%s\n' "$OUT" | sed 's/^/        /' >&2
  else
    ok "$name"
  fi
}

report_status() { jq -r '.status' "$REPORT" 2>/dev/null; }

echo "vt-scan.sh"

# 1. Clean: exit 0, report says clean, Code insights read as benign.
scan -- "$CLEAN"
expect "clean file -> exit 0" 0 "every file clean"
[ "$(report_status)" = "clean" ] && [ "$(jq -r '.files[0].code_insights[0].verdict' "$REPORT")" = "benign" ] &&
  ok "clean report records status and the Code insights verdict" ||
  bad "clean report: want status clean with a benign verdict, got $(cat "$REPORT" 2>/dev/null)"
grep -q 'key=ok' "$STATE/requests.log" && ! grep -qE 'key=(none|bad)' "$STATE/requests.log" &&
  ok "every request carries the key as an x-apikey header" ||
  bad "requests without the key header: $(cat "$STATE/requests.log")"

# 2-6. Each finding kind: exit 1, naming file, sha256 and engine or rule.
scan -- "$CLEAN" "$MAL"
expect "one malicious engine -> exit 1" 1 "::error::$MAL ($MAL_SHA): engine StubEngineA: malicious Stub.Forced.Detection"
[ "$(report_status)" = "findings" ] && ok "malicious: report status findings" || bad "malicious: report status $(report_status)"
scan -- "$SUSP"
expect "one suspicious engine -> exit 1" 1 "engine StubEngineB: suspicious Stub.Heuristic"
scan -- "$YARA"
expect "a YARA match -> exit 1, naming the rule" 1 "YARA rule Stub_Forced_Rule (stub_rules)"
scan -- "$AISUSP"
expect "Code insights suspicious -> exit 1" 1 "Code insights (Code Insight): suspicious"

# 6a-6d. The allowlisted YARA rule (#3019): recorded, never counted; nothing else exempt.
scan -- "$WINAPI"
expect "allowlisted YARA rule alone -> exit 0, named" 0 "YARA allowlisted: Windows_API_Function (https://github.com/InQuest/yara-rules-vt)"
jq -e '.status == "clean" and .files[0].yara == [] and .files[0].findings == []
  and .files[0].yara_allowlisted[0].rule_name == "Windows_API_Function"' "$REPORT" >/dev/null &&
  ok "allowlisted match recorded under yara_allowlisted, not as a finding" ||
  bad "allowlisted report: got $(jq -c '.files[0]' "$REPORT" 2>/dev/null)"
scan -- "$WINAPI_YARA"
expect "allowlisted rule plus another rule -> exit 1" 1 "YARA rule Stub_Forced_Rule (stub_rules)"
scan -- "$WINAPI_ELSE"
expect "allowlisted rule name from another source -> exit 1" 1 "YARA rule Windows_API_Function (Windows_API_Function)"
scan -- "$WINAPI_MAL"
expect "allowlisted rule plus a malicious engine -> exit 1" 1 "engine StubEngineA: malicious"

# 7. Absent Code insights is not a verdict: exit 0, recorded as not-produced.
scan -- "$AIABSENT"
expect "Code insights absent -> exit 0" 0 "Code insights not-produced"
[ "$(jq -r '.files[0].code_insights' "$REPORT")" = "not-produced" ] &&
  ok "absent Code insights recorded as not-produced" ||
  bad "absent Code insights: got $(jq -c '.files[0].code_insights' "$REPORT" 2>/dev/null)"

# 8. A Code insights field in an unknown shape fails closed.
scan -- "$AIODD"
expect "Code insights in an unknown shape -> exit 2" 2 "HARNESS ERROR: file object"

# 9-14. Harness errors: every one is exit 2 with a HARNESS ERROR line.
OUT="$(env -u VT_API_KEY bash "$SUT" --report "$REPORT" --api-base "$BASE" "$CLEAN" 2>&1)"
RC=$?
expect "missing key -> exit 2" 2 "HARNESS ERROR: VT_API_KEY is not set"
[ "$(report_status)" = "error" ] && ok "missing key: report status error" || bad "missing key: report $(report_status)"
scan 'VT_API_KEY=bad"key' -- "$CLEAN"
expect "malformed key -> exit 2" 2 "HARNESS ERROR: VT_API_KEY is malformed"
touch "$STATE/fail-upload"
scan -- "$CLEAN"
rm -f "$STATE/fail-upload"
expect "HTTP 500 -> exit 2" 2 "HARNESS ERROR: POST /api/v3/files: HTTP 500"
touch "$STATE/quota"
scan -- "$CLEAN"
rm -f "$STATE/quota"
expect "HTTP 429 -> exit 2, not retried" 2 "HTTP 429"
[ "$(grep -c . "$STATE/requests.log")" -eq 1 ] && ok "a 429 is not retried" ||
  bad "a 429 was retried: $(grep -c . "$STATE/requests.log") requests"
touch "$STATE/never-complete"
scan -- "$CLEAN"
rm -f "$STATE/never-complete"
expect "analysis never completes -> exit 2" 2 "did not complete within 2s"
[ "$(report_status)" = "analysis-pending" ] && [ "$(jq -r '.files | length' "$REPORT")" = 0 ] &&
  ok "an analysis that never completes: status analysis-pending, nothing judged clean" ||
  bad "never completes: report $(jq -c '{status, files, analysis_pending}' "$REPORT" 2>/dev/null)"
touch "$STATE/garble-file"
scan -- "$CLEAN"
rm -f "$STATE/garble-file"
expect "unparseable JSON -> exit 2" 2 "the answer is not JSON"
touch "$STATE/wrong-sha"
scan -- "$CLEAN"
rm -f "$STATE/wrong-sha"
expect "analysis about another file -> exit 2" 2 "not $CLEAN"
scan --
expect "zero files -> exit 2" 2 "HARNESS ERROR: no files given"
scan -- "$WORK/art/does-not-exist"
expect "unreadable file -> exit 2" 2 "HARNESS ERROR: not a readable file"
OUT="$(env VT_API_KEY="$KEY" VT_MIN_INTERVAL=0 bash "$SUT" --report "$REPORT" --api-base "http://127.0.0.1:1/api/v3" "$CLEAN" 2>&1)"
RC=$?
printf '%s\n' "$OUT" >>"$ALL_OUT"
expect "unreachable API -> exit 2, naming the quota endpoint without the key" 2 "HARNESS ERROR: GET /api/v3/users/<key>/overall_quotas: curl exit"

# 15. Deduplication: two paths with one digest are uploaded once, both reported.
scan -- "$CLEAN" "$CLEAN2"
expect "duplicate content -> exit 0" 0 "2 file(s), 1 unique by sha256"
[ "$(grep -c . "$STATE/uploads.log")" -eq 1 ] && [ "$(jq '.files[0].files | length' "$REPORT")" -eq 2 ] &&
  ok "identical files uploaded once and both reported" ||
  bad "dedup: uploads $(grep -c . "$STATE/uploads.log"), report $(jq -c '.files[0].files' "$REPORT")"

# 16. Over 32 MB takes the upload_url path (a sparse file, not 32 MB of disk).
BIG="$WORK/art/big.bin"
dd if=/dev/zero of="$BIG" bs=1 count=0 seek=33554433 2>/dev/null
scan -- "$BIG"
expect "over 32 MB -> exit 0 via upload_url" 0 "every file clean"
grep -q '^GET /api/v3/files/upload_url' "$STATE/requests.log" && grep -q '^large ' "$STATE/uploads.log" &&
  ok "over 32 MB uploaded through upload_url" ||
  bad "over 32 MB: requests $(tr '\n' ' ' <"$STATE/requests.log")"

# 16a. Any other upload URL is refused before anything is posted with the key.
for u in http://bigfiles.virustotal.com/upload http://www.virustotal.com/upload \
  https://bigfiles.virustotal.com.example.net/upload \
  https://bigfiles.virustotal.com@example.net/upload https://example.net/upload; do
  printf '%s\n' "$u" >"$STATE/upload-url"
  scan -- "$BIG"
  expect "upload_url $u -> exit 2" 2 "HARNESS ERROR: upload_url for"
  grep -q '^POST' "$STATE/requests.log" &&
    bad "upload_url $u: a POST was sent" || ok "upload_url $u: nothing posted"
done

# 16b. The large-file host is accepted. A refused proxy keeps the POST offline,
# so curl fails after the origin check passed; the token stays out of output.
printf '%s\n' "https://bigfiles.virustotal.com/_ah/upload/stub-token/" >"$STATE/upload-url"
scan https_proxy=http://127.0.0.1:1 HTTPS_PROXY=http://127.0.0.1:1 NO_PROXY= no_proxy= \
  ALL_PROXY= all_proxy= -- "$BIG"
expect "upload_url on bigfiles.virustotal.com -> origin accepted" 2 "curl exit"
if grep -qF "is not on" <<<"$OUT"; then
  bad "bigfiles.virustotal.com upload_url was refused"
elif grep -qF "stub-token" <<<"$OUT"; then
  bad "the upload URL's token appears in output"
else
  ok "bigfiles.virustotal.com accepted; token not printed"
fi
rm -f "$STATE/upload-url"

# 18. Poll backoff: waits double from VT_MIN_INTERVAL and stop at the cap. A
# file poll that shows no newer date switches to polling the analysis object
# alone (#3202); the stub's analysis completes on the 4th poll of either kind,
# an analysis poll, so one more file poll reads the report.
SLOW="$(art slow.js 'console.log("slow")')"
printf '3\n' >"$STATE/pending-polls"
scan VT_MIN_INTERVAL=1 VT_POLL_MAX_INTERVAL=4 VT_ANALYSIS_TIMEOUT=60 -- "$SLOW"
rm -f "$STATE/pending-polls"
expect "pending analysis polled to completion" 0 "every file clean"
waits="$(sed -n 's/^  polling analysis \(object \)\{0,1\}of .* after \([0-9]*\)s$/\2/p' <<<"$OUT" | tr '\n' ' ')"
kinds="$(sed -nE 's#^GET /api/v3/(files|analyses)/.*#\1#p' "$STATE/requests.log" | tr '\n' ' ')"
[ "$waits" = "1 2 4 4 4 " ] && [ "$kinds" = "files files analyses analyses analyses files " ] &&
  ok "poll waits double and cap: 1 2 4 4 4; then the analysis object alone, then the file" ||
  bad "poll waits: want '1 2 4 4 4 ' and lookup + file, analysis x3, file, got '$waits' and '$kinds'"

# 19. Every report counts the requests the run sent: quota, lookup, POST, one poll.
scan -- "$CLEAN"
[ "$(jq -r '.requests' "$REPORT")" = "4" ] && ok "report records requests: 4" ||
  bad "requests field: want 4, got $(jq -r '.requests' "$REPORT" 2>/dev/null)"
jq -e '.files[0].source == "uploaded" and .sources == {uploaded: 1} and .files[0].engines_total == 70
  and (.files[0].analysed_at | test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T"))' "$REPORT" >/dev/null &&
  ok "an unknown file is uploaded; the report records source, engines and analysis time" ||
  bad "uploaded report: $(jq -c '{sources, f: .files[0] | {source, engines_total, analysed_at}}' "$REPORT" 2>/dev/null)"
# 19-classes. Every run prints its requests by class, and the report's
# requests_by_class sums to requests (#3202).
expect "the run ends with its requests by class" 0 "vt-scan: 4 requests (quota 1, lookups 1, uploads 1, reanalyses 0, polls 1)"
jq -e '.requests_by_class == {quota: 1, lookup: 1, upload: 1, reanalysis: 0, poll: 1}
  and ([.requests_by_class[]] | add) == .requests' "$REPORT" >/dev/null &&
  ok "report requests_by_class: quota 1, lookup 1, upload 1, poll 1, summing to requests" ||
  bad "requests_by_class: $(jq -c '{requests, requests_by_class}' "$REPORT" 2>/dev/null)"

# 19a-19h. Reuse (session 86): a file VirusTotal analysed within
# VT_REUSE_MAX_AGE is judged from that analysis in 1 request; an older one is
# refreshed by re-uploading its bytes, never POST /files/{sha}/analyse (#4213);
# every report is judged by the same rules.
# uploads_of SHA: uploads (POST /files, small or large) of SHA's bytes in the
# last run.
uploads_of() {
  [ -f "$STATE/uploads.log" ] || { echo 0; return; }
  awk -v s="$1" '$2 == s { n++ } END { print n + 0 }' "$STATE/uploads.log"
}
# reuploaded SHA: the last run refreshed SHA by exactly one upload and sent no
# POST /files/{sha}/analyse at all (the stub logs those to analyses.log).
reuploaded() { [ "$(uploads_of "$1")" = 1 ] && [ ! -s "$STATE/analyses.log" ]; }
# request_classes UPLOADS [MAX] (#4213, AC 5): the last report keeps the five
# requests_by_class keys, counts UPLOADS uploads and no reanalysis, sums to
# requests, stays within its quota estimate (itself within MAX when given), and
# the run's stdout summary line prints the same counts.
request_classes() {
  local max="${2:-null}" line
  jq -e --argjson u "$1" --argjson max "$max" '
    (.requests_by_class | keys) == ["lookup", "poll", "quota", "reanalysis", "upload"]
    and .requests_by_class.upload == $u and .requests_by_class.reanalysis == 0
    and ([.requests_by_class[]] | add) == .requests
    and .requests <= .quota_estimate and ($max == null or .quota_estimate <= $max)' \
    "$REPORT" >/dev/null || return 1
  line="$(jq -r '.requests_by_class as $c | "vt-scan: \(.requests) requests (quota \($c.quota),"
    + " lookups \($c.lookup), uploads \($c.upload), reanalyses 0, polls \($c.poll))"' "$REPORT")"
  grep -qxF -- "$line" <<<"$OUT"
}
CLEAN_SHA="$(shasum -a 256 "$CLEAN" | cut -d' ' -f1)"
KEEP_VT=1 scan -- "$CLEAN"
expect "a fresh analysis is reused -> exit 0" 0 "reused report, analysed"
[ "$(jq -r '.requests' "$REPORT")" = "2" ] && ! grep -q '^POST' "$STATE/requests.log" &&
  jq -e '.files[0].source == "reused" and .sources == {reused: 1}' "$REPORT" >/dev/null &&
  ok "reuse: 2 requests (quota, lookup), nothing posted, source reused" ||
  bad "reuse: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '.sources' "$REPORT" 2>/dev/null)"
scan -- "$MAL"
KEEP_VT=1 scan -- "$MAL"
expect "a reused report with a detection -> exit 1" 1 "engine StubEngineA: malicious Stub.Forced.Detection"
[ "$(jq -r '.requests_by_class.lookup' "$REPORT")" = "1" ] && [ "$(jq -r '.requests' "$REPORT")" = "2" ] &&
  ok "reuse never skips judging: the detection is found in 1 lookup" ||
  bad "reused detection: requests $(jq -r '.requests' "$REPORT" 2>/dev/null)"
scan -- "$CLEAN"
KEEP_VT=1 scan VT_REUSE_MAX_AGE=0 -- "$CLEAN"
expect "VT_REUSE_MAX_AGE=0 re-analyses a fresh file -> exit 0" 0 "reanalysed report"
reuploaded "$CLEAN_SHA" && [ "$(jq -r '.requests' "$REPORT")" = "4" ] &&
  jq -e '.requests_by_class.upload == 1 and .requests_by_class.reanalysis == 0' "$REPORT" >/dev/null &&
  ok "VT_REUSE_MAX_AGE=0: re-uploaded, never POST .../analyse, 4 requests" ||
  bad "reuse off: requests $(tr '\n' ' ' <"$STATE/requests.log")"
# seed_scan AGE FILE [env...] [-- more files...] — FILE is known to VirusTotal,
# last analysed AGE seconds ago, and is scanned against that, beside any more
# files, which VirusTotal does not know.
seed_scan() {
  local age="$1" f="$2" envs=()
  shift 2
  while [ $# -gt 0 ] && [ "$1" != "--" ]; do envs+=("$1"); shift; done
  [ $# -gt 0 ] && shift
  SEEDED_DATE=$(($(date +%s) - age))
  echo "$(shasum -a 256 "$f" | cut -d' ' -f1) $SEEDED_DATE $f" >"$STATE/seed"
  EPOCH=$((EPOCH + 1)); echo "$EPOCH" >"$STATE/epoch"
  KEEP_VT=1 scan ${envs[@]+"${envs[@]}"} -- "$f" "$@"
  rm -f "$STATE/seed"
}
ELF="$(art tool 'payload stub binary')"
printf '\177ELF' | cat - "$ELF" >"$ELF.tmp" && mv "$ELF.tmp" "$ELF"
ELF_SHA="$(shasum -a 256 "$ELF" | cut -d' ' -f1)"
seed_scan 172800 "$ELF"
expect "a binary analysed more than VT_REUSE_MAX_AGE ago is re-analysed -> exit 0" 0 "re-uploading $ELF ($ELF_SHA) for a refresh: last analysed"
reuploaded "$ELF_SHA" &&
  jq -e '.files[0].source == "reanalysed" and .files[0].reuse_window == {kind: "binary", applied: null, max_age: 86400}' "$REPORT" >/dev/null &&
  ok "stale binary: re-uploaded, no POST .../analyse, source reanalysed, kind binary" ||
  bad "stale binary: requests $(tr '\n' ' ' <"$STATE/requests.log"), entry $(jq -c '.files[0].reuse_window' "$REPORT" 2>/dev/null)"
# A stale known file over 32 MB is refreshed through upload_url, like a first
# upload: two upload requests. The quota estimate prices it at 5 + 7 + 1 (an
# upload_url read for its first upload and one for a re-check) plus the quota
# read: 14 (#4213).
BIG_SHA="$(shasum -a 256 "$BIG" | cut -d' ' -f1)"
seed_scan 172800 "$BIG"
expect "a stale known file over 32 MB is re-uploaded -> exit 0" 0 "re-uploading $BIG ($BIG_SHA) for a refresh"
grep -q '^GET /api/v3/files/upload_url' "$STATE/requests.log" && grep -qx "large $BIG_SHA [0-9]*" "$STATE/uploads.log" &&
  reuploaded "$BIG_SHA" &&
  jq -e '.files[0].source == "reanalysed" and .requests_by_class.upload == 2
    and .requests_by_class.reanalysis == 0 and .quota_estimate == 14' "$REPORT" >/dev/null &&
  ok "stale large file: upload_url then POST, no POST .../analyse, 2 uploads, quota estimate 14" ||
  bad "stale large file: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '{quota_estimate, requests_by_class, f: .files[0].source}' "$REPORT" 2>/dev/null)"
# 19-windows. The long window (#3202): a clean text file VirusTotal analysed
# within VT_REUSE_MAX_AGE_TEXT (14 days) is judged in 1 request; a binary, a
# report with a finding, or an older report is re-analysed.
TEXT_OLD="$(art old-hook.sh 'echo "unchanged hook"')"
seed_scan 259200 "$TEXT_OLD"
expect "a clean text file analysed 3 days ago is reused -> exit 0" 0 "reused report, analysed"
[ "$(jq -r '.requests' "$REPORT")" = "2" ] && ! grep -q '^POST' "$STATE/requests.log" &&
  jq -e '.files[0].source == "reused" and .files[0].reuse_window == {kind: "text", applied: "long", max_age: 1209600}
    and .reuse_max_age_text == 1209600 and (.files[0].analysed_at | test("^[0-9]{4}-"))' "$REPORT" >/dev/null &&
  ok "long window: 1 lookup, nothing posted, reuse_window text/long and the analysis date recorded" ||
  bad "long window: requests $(tr '\n' ' ' <"$STATE/requests.log"), entry $(jq -c '.files[0] | {source, reuse_window, analysed_at}' "$REPORT" 2>/dev/null)"
seed_scan 259200 "$ELF"
expect "a binary analysed 3 days ago is re-analysed -> exit 0" 0 "reanalysed report"
reuploaded "$ELF_SHA" && ok "long window: never for a binary; it is re-uploaded" ||
  bad "long window applied to a binary: $(tr '\n' ' ' <"$STATE/requests.log")"
TEXT_MAL="$(art old-mal.js 'payload VT-STUB-MALICIOUS old text')"
TEXT_MAL_SHA="$(shasum -a 256 "$TEXT_MAL" | cut -d' ' -f1)"
seed_scan 259200 "$TEXT_MAL"
expect "a text file whose 3-day-old report has a finding -> re-analysed, exit 1" 1 "carries a finding, so it is re-analysed"
reuploaded "$TEXT_MAL_SHA" && jq -e '.files[0].source == "reanalysed"' "$REPORT" >/dev/null &&
  ok "long window: a finding is never reused, it is re-uploaded" ||
  bad "finding reused under the long window: $(tr '\n' ' ' <"$STATE/requests.log")"
seed_scan 1296000 "$TEXT_OLD"
expect "a text file analysed 15 days ago is re-analysed -> exit 0" 0 "reanalysed report"
reuploaded "$(shasum -a 256 "$TEXT_OLD" | cut -d' ' -f1)" &&
  jq -e '.files[0].source == "reanalysed" and .files[0].reuse_window.kind == "text"' "$REPORT" >/dev/null &&
  ok "stale clean text file: re-uploaded, no POST .../analyse, source reanalysed" ||
  bad "stale clean text file: requests $(tr '\n' ' ' <"$STATE/requests.log"), analyses $(cat "$STATE/analyses.log" 2>/dev/null)"
seed_scan 259200 "$TEXT_OLD" VT_REUSE_MAX_AGE_TEXT=86400
expect "VT_REUSE_MAX_AGE_TEXT=86400 re-analyses a 3-day-old text file" 0 "reanalysed report"
seed_scan 259200 "$TEXT_OLD" VT_REUSE_MAX_AGE=0
expect "VT_REUSE_MAX_AGE=0 turns the long window off too" 0 "reanalysed report"
seed_scan 3600 "$TEXT_OLD"
jq -e '.files[0].reuse_window == {kind: "text", applied: "short", max_age: 86400}' "$REPORT" >/dev/null &&
  ok "a report inside 24 hours records the short window" ||
  bad "short window entry: $(jq -c '.files[0].reuse_window' "$REPORT" 2>/dev/null)"
# The kind comes from the bytes: a NUL byte, or an archive name, makes a binary.
NUL_FILE="$WORK/art/data.txt"
printf 'looks like text\000but is not\n' >"$NUL_FILE"
seed_scan 259200 "$NUL_FILE"
jq -e '.files[0].reuse_window.kind == "binary" and .files[0].source == "reanalysed"' "$REPORT" >/dev/null &&
  ok "a NUL byte makes a .txt file binary: short window" ||
  bad "NUL file kind: $(jq -c '.files[0] | {source, reuse_window}' "$REPORT" 2>/dev/null)"
NAMED_VSIX="$(art plain.vsix 'plain text named as a vsix')"
seed_scan 259200 "$NAMED_VSIX"
jq -e '.files[0].reuse_window.kind == "binary" and .files[0].source == "reanalysed"' "$REPORT" >/dev/null &&
  ok "a .vsix name makes a file binary: short window" ||
  bad "vsix kind: $(jq -c '.files[0] | {source, reuse_window}' "$REPORT" 2>/dev/null)"

SEEDED_MAL="$(art seeded-mal.bin 'payload VT-STUB-MALICIOUS seeded')"
SEEDED_MAL_SHA="$(shasum -a 256 "$SEEDED_MAL" | cut -d' ' -f1)"
EPOCH=$((EPOCH + 1)); echo "$EPOCH" >"$STATE/epoch"
echo "$SEEDED_MAL_SHA $(($(date +%s) - 3600)) $SEEDED_MAL" >"$STATE/seed"
KEEP_VT=1 scan -- "$SEEDED_MAL"
rm -f "$STATE/seed"
expect "a detection in a report another client made is still a finding -> exit 1" 1 "engine StubEngineA: malicious"
touch "$STATE/few-engines"
scan -- "$CLEAN"
expect "a report listing too few engines -> exit 2" 2 "fewer than VT_MIN_ENGINES=40: it is incomplete"
rm -f "$STATE/few-engines"
scan -- "$CLEAN"
touch "$STATE/few-engines-once"
KEEP_VT=1 scan -- "$CLEAN"
expect "a fresh report with too few engines is re-analysed, not reused" 0 "reanalysed report"
scan -- "$CLEAN"
touch "$STATE/fail-upload"
KEEP_VT=1 scan VT_REUSE_MAX_AGE=0 -- "$CLEAN"
rm -f "$STATE/fail-upload"
expect "HTTP 500 on a refresh re-upload -> exit 2" 2 "HARNESS ERROR: POST /api/v3/files: HTTP 500"
grep -qF "re-uploading $CLEAN ($CLEAN_SHA) for a refresh" <<<"$OUT" && [ ! -s "$STATE/analyses.log" ] &&
  ok "the failed upload was the known file's refresh, not a first upload" ||
  bad "refresh 500: out $OUT"

# 19-instant. A refresh VirusTotal completes at once ends on the first file
# poll: 4 requests (quota, lookup, re-upload, one poll), never a poll to the
# timeout.
scan -- "$CLEAN"
instant_start="$(date +%s)"
KEEP_VT=1 scan VT_REUSE_MAX_AGE=0 VT_ANALYSIS_TIMEOUT=30 -- "$CLEAN"
instant_secs=$(($(date +%s) - instant_start))
expect "a reanalysis that completes at once -> exit 0" 0 "reanalysed report"
[ "$(jq -r '.requests' "$REPORT")" = "4" ] && [ "$instant_secs" -lt 15 ] &&
  jq -e '.files[0].source == "reanalysed" and .requests_by_class.poll == 1' "$REPORT" >/dev/null &&
  ok "instant reanalysis: 4 requests in ${instant_secs}s, source reanalysed" ||
  bad "instant reanalysis: ${instant_secs}s, requests $(tr '\n' ' ' <"$STATE/requests.log")"
# 19-fold (#4213, AC 2). 2026-11-11 (#3202): VirusTotal completed a reanalysis
# without moving the file's last_analysis_date; the stub folds a refresh
# re-upload the same way (#4213). The scan stops at once (exit 2, re-run) and never judges the
# lookup's report as the reanalysis, however fresh it is.
scan -- "$CLEAN"
touch "$STATE/fold-analyse"
fold_start="$(date +%s)"
KEEP_VT=1 scan VT_REUSE_MAX_AGE=0 VT_ANALYSIS_TIMEOUT=30 -- "$CLEAN"
fold_secs=$(($(date +%s) - fold_start))
rm -f "$STATE/fold-analyse"
expect "a completed analysis with no newer report -> exit 2 at once" 2 "that report is not accepted as a reanalysis"
reuploaded "$CLEAN_SHA" && [ "$(jq -r '.requests' "$REPORT")" -le 6 ] && [ "$fold_secs" -lt 15 ] &&
  jq -e '[.files[] | select(.source == "reanalysed")] | length == 0' "$REPORT" >/dev/null &&
  ok "AC 2 strictly later: no newer report: stopped in ${fold_secs}s after $(jq -r '.requests' "$REPORT") requests, nothing judged reanalysed" ||
  bad "AC 2 strictly later: no newer report: ${fold_secs}s, report $(jq -c '{requests, files}' "$REPORT" 2>/dev/null)"
# 19-fold-dated (#4213, AC 2). The same fold, with the analysis dated at its
# creation (newer than the lookup): the file is read a bounded number of times, then the scan
# stops; it never polls to the timeout.
scan -- "$CLEAN"
touch "$STATE/fold-analyse" "$STATE/fold-analyse-dated"
fold_start="$(date +%s)"
KEEP_VT=1 scan VT_REUSE_MAX_AGE=0 VT_MIN_INTERVAL=1 VT_POLL_MAX_INTERVAL=1 VT_ANALYSIS_TIMEOUT=60 -- "$CLEAN"
fold_secs=$(($(date +%s) - fold_start))
rm -f "$STATE/fold-analyse" "$STATE/fold-analyse-dated"
expect "a folded analysis dated newer -> exit 2 after bounded file reads" 2 "after 3 file reads"
[ "$fold_secs" -lt 30 ] && [ "$(jq -r '.requests_by_class.poll' "$REPORT")" -le 5 ] &&
  jq -e '[.files[] | select(.source == "reanalysed")] | length == 0' "$REPORT" >/dev/null &&
  ok "AC 2 strictly later: dated fold: stopped in ${fold_secs}s after $(jq -r '.requests_by_class.poll' "$REPORT") polls, nothing judged reanalysed" ||
  bad "AC 2 strictly later: dated fold: ${fold_secs}s, report $(jq -c '{requests_by_class, files}' "$REPORT" 2>/dev/null)"
# 19-fold-stale (#4213, AC 2). The operator's case: an executable whose report
# is 3 days old is re-analysed, and its old report never passes as reanalysed.
touch "$STATE/fold-analyse"
fold_start="$(date +%s)"
seed_scan 259200 "$ELF" VT_ANALYSIS_TIMEOUT=30
fold_secs=$(($(date +%s) - fold_start))
rm -f "$STATE/fold-analyse"
expect "a 3-day-old executable report with no newer one -> exit 2" 2 "that report is not accepted as a reanalysis"
reuploaded "$ELF_SHA" && [ "$fold_secs" -lt 15 ] &&
  jq -e '[.files[] | select(.source == "reanalysed")] | length == 0' "$REPORT" >/dev/null &&
  ok "AC 2 strictly later: stale executable: re-uploaded, stopped in ${fold_secs}s, never judged reanalysed" ||
  bad "AC 2 strictly later: stale executable: ${fold_secs}s, requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '.files' "$REPORT" 2>/dev/null)"
# 19-window (#4213, AC 2). A newer report still has to fall inside the file's window: an
# executable's reanalysis dated two days ago (newer than its 3-day-old lookup)
# is not judged reanalysed; the poll runs on to the timeout. The report moved,
# so it is not lagging: the timeout outlasts the lag bound's 3 file reads
# (LAG_FILE_POLLS, about 5s at 1s polls). The old code stopped after at most 4
# file reads past the refresh request; this one must read on to the timeout.
printf '172800\n' >"$STATE/analysis-age"
seed_scan 259200 "$ELF" VT_MIN_INTERVAL=1 VT_POLL_MAX_INTERVAL=1 VT_ANALYSIS_TIMEOUT=10
rm -f "$STATE/analysis-age"
expect "a newer executable report outside 24 hours is not judged -> exit 2" 2 "did not complete within 10s"
grep -qF 'newer than the lookup' <<<"$OUT" && ! grep -qF 'its report stayed at' <<<"$OUT" && reuploaded "$ELF_SHA" &&
  [ "$(awk -v p="POST /api/v3/files " -v f="GET /api/v3/files/$ELF_SHA " \
    'index($0, p) == 1 { a = 1 } a && index($0, f) == 1 { n++ } END { print n + 0 }' "$STATE/requests.log")" -gt 4 ] &&
  jq -e '[.files[] | select(.source == "reanalysed")] | length == 0' "$REPORT" >/dev/null &&
  ok "AC 2 inside window: window guard: a 2-day-old reanalysis of an executable never passes" ||
  bad "AC 2 inside window: window guard: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '.files' "$REPORT" 2>/dev/null)"
# 19-refresh-outside-window (#4213, AC 2). The same refresh re-upload, whose
# report is newer than the lookup's but outside today's window, ends
# analysis-pending with source reanalysed and the lookup's date kept.
[ "$(report_status)" = "analysis-pending" ] &&
  jq -e --argjson d "$SEEDED_DATE" '.files == [] and (.analysis_pending | length) == 1
    and .analysis_pending[0].source == "reanalysed"
    and (.analysis_pending[0].lookup_analysis_date | fromdate) == $d' "$REPORT" >/dev/null &&
  ok "AC 2 refresh outside its window: not judged, pending as reanalysed with the lookup's date" ||
  bad "refresh outside its window: seeded $SEEDED_DATE, report $(jq -c '{status, files, analysis_pending}' "$REPORT" 2>/dev/null)"
# 19-lag. A completed analysis newer than the file's report means the file
# object lags: the old report must never be judged as a folded reanalysis.
scan -- "$CLEAN"
printf '2\n' >"$STATE/file-lag"
KEEP_VT=1 scan VT_REUSE_MAX_AGE=0 VT_MIN_INTERVAL=1 VT_POLL_MAX_INTERVAL=1 VT_ANALYSIS_TIMEOUT=30 -- "$CLEAN"
rm -f "$STATE/file-lag"
expect "a lagging file object is polled until its date moves -> exit 0" 0 "polling analysis of"
[ "$(jq -r '.requests' "$REPORT")" = "7" ] &&
  jq -e '.files[0].source == "reanalysed" and .requests_by_class.poll == 4' "$REPORT" >/dev/null &&
  ok "lagging file object: 7 requests (quota, lookup, re-upload, file, analysis, file, file), the new report judged" ||
  bad "lagging file object: report $(jq -c '{requests, requests_by_class, f: .files[0]}' "$REPORT" 2>/dev/null), requests $(tr '\n' ' ' <"$STATE/requests.log")"
printf 'bogus\n' >"$STATE/analysis-status"
printf '5\n' >"$STATE/pending-polls"
# The status is read on the second poll, which the 2s default can miss under load
# (seen in the #4375 gate). This arm asserts no deadline.
scan VT_ANALYSIS_TIMEOUT=30 -- "$CLEAN"
rm -f "$STATE/analysis-status" "$STATE/pending-polls"
expect "an analysis in an unknown status -> exit 2" 2 "answered status 'bogus'"
expect "a harness error still prints the requests by class" 2 "vt-scan: 5 requests (quota 1, lookups 1, uploads 1, reanalyses 0, polls 2)"

# 19-refresh-pending (#4213, AC 2). A stale known binary whose re-upload never
# completes ends analysis-pending: its source stays reanalysed, its lookup's
# date is kept (not replaced by the re-upload), and nothing is judged. Arm (e)
# covers the same record through --prior-report; this one is a plain scan.
STALE_AGE=172800
touch "$STATE/never-complete"
seed_scan "$STALE_AGE" "$ELF"
rm -f "$STATE/never-complete"
expect "a refresh re-upload that never completes -> exit 2" 2 "did not complete within 2s"
reuploaded "$ELF_SHA" && [ "$(report_status)" = "analysis-pending" ] &&
  jq -e --argjson d "$SEEDED_DATE" '.files == [] and (.analysis_pending | length) == 1
    and .analysis_pending[0].source == "reanalysed"
    and (.analysis_pending[0].lookup_analysis_date | fromdate) == $d' "$REPORT" >/dev/null &&
  ok "AC 2 pending refresh: source reanalysed, lookup_analysis_date is the seeded date, nothing judged" ||
  bad "AC 2 pending refresh: seeded $SEEDED_DATE, report $(jq -c '{status, files, analysis_pending}' "$REPORT" 2>/dev/null)"
# 19-refresh-budget (#4213, AC 5). A refresh re-upload is counted against
# VT_MAX_REQUESTS like any upload: with room for the quota read and the lookup
# only, the scan stops before the upload and posts nothing.
seed_scan "$STALE_AGE" "$ELF" VT_MAX_REQUESTS=2
expect "VT_MAX_REQUESTS reached before a refresh re-upload -> exit 2" 2 \
  "request budget spent: VT_MAX_REQUESTS=2 reached before POST /api/v3/files"
[ "$(uploads_of "$ELF_SHA")" = 0 ] && [ ! -s "$STATE/analyses.log" ] &&
  ! grep -q '^POST' "$STATE/requests.log" &&
  ok "AC 5 VT_MAX_REQUESTS: refresh budget: no upload and no POST .../analyse past VT_MAX_REQUESTS" ||
  bad "AC 5 VT_MAX_REQUESTS: refresh budget: requests $(tr '\n' ' ' <"$STATE/requests.log" 2>/dev/null)"
# 19-refresh-classes (#4213, AC 5). A refresh keeps all five requests_by_class keys,
# counts its re-upload as upload (never reanalysis), sums to requests, sends no
# more than its quota estimate, which stays within VT_MAX_REQUESTS, and prints
# the same counts on its stdout summary line.
seed_scan "$STALE_AGE" "$ELF" VT_MAX_REQUESTS=6
expect "a refresh under a 6-request budget -> exit 0" 0 "every file clean"
request_classes 1 6 && jq -e '.files[0].source == "reanalysed"' "$REPORT" >/dev/null &&
  ok "AC 5 refresh classes: five keys, re-upload counted as upload, sum is requests, estimate within budget, summary line agrees" ||
  bad "refresh classes: $(jq -c '{requests, requests_by_class, quota_estimate}' "$REPORT" 2>/dev/null), summary $(grep '^vt-scan: .* requests (' <<<"$OUT")"
# 19-refresh-judged (#4213, AC 2). The same refresh, judged: source stays
# reanalysed, and the report it was judged on is strictly later than the
# lookup's (the seeded date) and inside the file's window.
jq -e --argjson d "$SEEDED_DATE" '.files[0] | .source == "reanalysed"
  and (.analysed_at | fromdate) > $d
  and (now - (.analysed_at | fromdate)) <= .reuse_window.max_age' "$REPORT" >/dev/null &&
  ok "AC 2 judged refresh: source reanalysed, judged report strictly later than the lookup's and inside its window" ||
  bad "judged refresh: seeded $SEEDED_DATE, entry $(jq -c '.files[0] | {source, analysed_at, reuse_window}' "$REPORT" 2>/dev/null)"
# 19-refresh-quota (#4213, AC 5). The quota gate runs before any lookup, so a
# stale known file is priced like any file (3 + RECHECK_REQUESTS (7) + the
# quota read = 11) and 10 left today stops the run before its refresh can be
# sent. Arm 19-refresh-ml-estimate checks a real refresh against the estimate.
printf '10\n' >"$STATE/quota-remaining"
seed_scan "$STALE_AGE" "$ELF"
rm -f "$STATE/quota-remaining"
expect "AC 5 quota too small for a refresh -> exit 2" 2 \
  "daily quota too small: VirusTotal reports 10 requests left today, this scan may need 11"
[ "$(uploads_of "$ELF_SHA")" = 0 ] && [ ! -s "$STATE/analyses.log" ] &&
  ! grep -q '^POST' "$STATE/requests.log" && ! grep -q '^GET /api/v3/files/' "$STATE/requests.log" &&
  ok "AC 5 quota gate before a refresh: only the quota read was sent, no lookup, upload or POST .../analyse" ||
  bad "refresh quota: requests $(tr '\n' ' ' <"$STATE/requests.log" 2>/dev/null)"
# 19-refresh-ml-estimate (#4213, AC 5). One scan refreshes a stale known binary
# and re-checks a first-sight !ml file. It sends three uploads: the binary's
# refresh, the !ml file's first-sight upload and its re-check. All three are
# counted as upload, none as reanalysis, the five keys sum to requests, and
# requests stay within the quota estimate (2 files x 10 + 1 = 21).
MLFIRST="$(art ml-first.bin 'payload VT-STUB-MS-ML-FIRST')"
MLFIRST_SHA="$(shasum -a 256 "$MLFIRST" | cut -d' ' -f1)"
seed_scan "$STALE_AGE" "$ELF" VT_ML_RECHECK_DELAY=1 -- "$MLFIRST"
expect "AC 5 refresh plus !ml re-check in one scan -> exit 0" 0 "every file clean"
[ "$(uploads_of "$ELF_SHA")" = 1 ] && [ "$(uploads_of "$MLFIRST_SHA")" = 2 ] && [ ! -s "$STATE/analyses.log" ] &&
  request_classes 3 && jq -e '.quota_estimate == 21
    and ([.files[].source] | sort) == ["reanalysed", "reanalysed-after-ml"]' "$REPORT" >/dev/null &&
  ok "AC 5 refresh + re-check: 3 uploads counted as upload, sum is requests, requests <= quota_estimate" ||
  bad "refresh + re-check: uploads $(cat "$STATE/uploads.log" 2>/dev/null), report $(jq -c '{requests, requests_by_class, quota_estimate, s: [.files[].source]}' "$REPORT" 2>/dev/null), summary $(grep '^vt-scan: .* requests (' <<<"$OUT")"

# 19-replay. rc.3 (run 43029170580) through the stub (#3202): its 31 files,
# their kinds, recorded sources, ages and polls. Under yesterday's 24-hour
# rule for every file the replay spends rc.3's classes again; under the
# defaults it must spend 60 or fewer.
REPLAY="$WORK/rc3"
mkdir -p "$REPLAY"
REPLAY_FILES=()
REPLAY_SEED="$WORK/rc3-seed"
: >"$REPLAY_SEED"
rm -f "$STATE"/pending-*
LARGE_BYTES=33554432 # vt-scan.sh's LARGE_FILE_BYTES: over it, uploads take upload_url
rec_lookups=0 rec_upload=0 rec_reanalysis=0 rec_polls=0 rec_slow=0 rec_big_refresh=0
while read -r name kind size source age polls; do
  case "$name" in '#'* | '') continue ;; esac
  f="$REPLAY/$name"
  if [ "$kind" = text ]; then
    printf 'rc3 replay %s\n' "$name" >"$f"
  else
    case "$name" in
    *.vsix) printf 'PK\003\004' >"$f" ;;
    *.tar.gz) printf '\037\213' >"$f" ;;
    *) printf '\177ELF' >"$f" ;;
    esac
    printf 'rc3 replay %s\n' "$name" >>"$f"
  fi
  [ "$size" -le "$LARGE_BYTES" ] || dd if=/dev/zero of="$f" bs=1 count=1 seek=33554432 conv=notrunc 2>/dev/null
  sha="$(shasum -a 256 "$f" | cut -d' ' -f1)"
  rec_lookups=$((rec_lookups + 1))
  rec_polls=$((rec_polls + polls))
  [ "$polls" -le 1 ] || { printf '%s\n' "$((polls - 1))" >"$STATE/pending-$sha"; rec_slow=$((rec_slow + 1)); }
  case "$source" in
  uploaded) rec_upload=$((rec_upload + 1)); [ "$size" -le "$LARGE_BYTES" ] || rec_upload=$((rec_upload + 1)) ;;
  reanalysed)
    rec_reanalysis=$((rec_reanalysis + 1))
    [ "$size" -le "$LARGE_BYTES" ] || rec_big_refresh=$((rec_big_refresh + 1))
    ;;
  esac
  [ "$age" = - ] || printf '%s %s %s\n' "$sha" "$age" "$f" >>"$REPLAY_SEED"
  REPLAY_FILES+=("$f")
done <"$FIXTURES/rc3-files.tsv"
rec_total=$((rec_lookups + rec_upload + rec_reanalysis + rec_polls))
replay() {
  awk -v now="$(date +%s)" '{ print $1, now - $2, $3 }' "$REPLAY_SEED" >"$STATE/seed"
  EPOCH=$((EPOCH + 1)); echo "$EPOCH" >"$STATE/epoch"
  # Deadlines count from each submission (#4064), and 31 lookups and
  # submissions outlast the suite's 2s default; the replay counts requests.
  # #3994: observed under load on the as-filed tree (2d3aed716, replay on
  # the 2s default): 3 suite copies at nice 19 beside 120 `yes` hogs, load
  # 309-382. All 3 failed "rc.3 replay under the 24-hour rule" (exit 2) with
  # HARNESS ERROR "analysis of .../rc3/format-on-save.sh (6de36f09...) did
  # not complete within 2s". It is the first replayed file recorded with
  # more than one poll (5, rc3-files.tsv). 1 run at load 239 passed. 120s
  # keeps the replay off the wall clock: it
  # asserts request counts, never a deadline. Only cases that assert a
  # deadline ("within 2s", "within 10s") still rely on the short default.
  KEEP_VT=1 scan VT_ANALYSIS_TIMEOUT=120 "$@" -- "${REPLAY_FILES[@]}"
  rm -f "$STATE/seed"
}
[ "${#REPLAY_FILES[@]}" = 31 ] && [ "$rec_total" = 108 ] &&
  ok "rc.3 fixture: 31 files, 108 recorded requests ($rec_lookups lookups, $rec_upload uploads, $rec_reanalysis reanalyses, $rec_polls polls)" ||
  bad "rc.3 fixture: ${#REPLAY_FILES[@]} files, $rec_total recorded requests"
replay VT_REUSE_MAX_AGE_TEXT=86400
expect "rc.3 replay under the 24-hour rule -> exit 0" 0 "every file clean"
before="$(jq -r '.requests' "$REPORT")"
# Every rc.3 file that took more than one poll completes on an analysis-object
# poll in the replay, so each takes one more file poll than rc.3's file-only
# loop to read the report. rc.3's reanalyses are refresh re-uploads now
# (#4213): each counts as an upload, two over 32 MB, and none as a reanalysis.
jq -e --argjson l "$rec_lookups" --argjson u "$rec_upload" --argjson r "$rec_reanalysis" --argjson b "$rec_big_refresh" \
  --argjson p "$rec_polls" --argjson s "$rec_slow" \
  '.requests_by_class == {quota: 1, lookup: $l, upload: ($u + $r + $b), reanalysis: 0, poll: ($p + $s)}' "$REPORT" >/dev/null &&
  ok "rc.3 replay before: $before requests, rc.3's recorded $rec_total plus $rec_big_refresh upload_url read(s) for large refreshes, $rec_slow file reads after a completed analysis and the quota read" ||
  bad "rc.3 replay before: $(jq -c '{requests, requests_by_class}' "$REPORT" 2>/dev/null)"
replay
expect "rc.3 replay under the defaults -> exit 0" 0 "every file clean"
after="$(jq -r '.requests' "$REPORT")"
[ "$after" -le 60 ] && jq -e '.sources == {reused: 23, uploaded: 8}' "$REPORT" >/dev/null &&
  ok "rc.3 replay after: $after requests (<= 60, from $rec_total recorded): 23 text files reused, 8 uploaded" ||
  bad "rc.3 replay after: $(jq -c '{requests, requests_by_class, sources}' "$REPORT" 2>/dev/null)"
echo "  rc.3 replay: recorded $rec_total requests, replayed before $before, after $after"
rm -f "$STATE"/pending-*

# 19-quota. The daily quota (#3213): one read before the first lookup; a scan
# that does not fit stops before it spends anything else; an unreadable answer
# is logged and the scan goes on.
scan -- "$CLEAN" "$MAL"
first="$(sed -n 1p "$STATE/requests.log")"
[ "$first" = "GET /api/v3/users/<key>/overall_quotas key=ok" ] &&
  [ "$(grep -c '/overall_quotas' "$STATE/requests.log")" = 1 ] &&
  jq -e '.quota_remaining == 500 and .quota_estimate == 21 and .requests_by_class.quota == 1' "$REPORT" >/dev/null &&
  grep -qF "daily quota: 500 requests left today, this scan may need 21" <<<"$OUT" &&
  ok "quota fits: read once, first, with the key in the path; report records 500 left, estimate 21" ||
  bad "quota fits: first request '$first', report $(jq -c '{quota_remaining, quota_estimate, requests_by_class}' "$REPORT" 2>/dev/null)"
printf '20\n' >"$STATE/quota-remaining"
scan -- "$CLEAN" "$MAL"
rm -f "$STATE/quota-remaining"
expect "quota does not fit -> exit 2 naming both numbers" 2 "HARNESS ERROR: daily quota too small: VirusTotal reports 20 requests left today, this scan may need 21"
[ "$(wc -l <"$STATE/requests.log" | tr -d ' ')" = "1" ] && ! grep -q '^GET /api/v3/files/' "$STATE/requests.log" &&
  jq -e '.status == "error" and .quota_remaining == 20 and .quota_estimate == 21' "$REPORT" >/dev/null &&
  ok "quota does not fit: only the quota read was sent, no lookup" ||
  bad "quota does not fit: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '{status, quota_remaining, quota_estimate}' "$REPORT" 2>/dev/null)"
printf '21\n' >"$STATE/quota-remaining"
scan -- "$CLEAN" "$MAL"
rm -f "$STATE/quota-remaining"
expect "quota exactly fits -> the scan runs (exit 1 on the finding)" 1 "engine StubEngineA: malicious"
# The quota estimate is capped at VT_MAX_REQUESTS, so it still bounds the run
# (#4213, AC 5).
scan VT_MAX_REQUESTS=5 -- "$CLEAN" "$MAL"
jq -e '.quota_estimate == 5 and .requests <= .quota_estimate' "$REPORT" >/dev/null &&
  ok "AC 5 quota estimate bounds the run: the estimate is capped at VT_MAX_REQUESTS, requests within it" ||
  bad "AC 5 quota estimate bounds the run: $(jq -c '{requests, quota_estimate}' "$REPORT" 2>/dev/null)"
for unreadable in fail-quota garble-quota quota-shapeless; do
  touch "${STATE:?}/${unreadable:?}"
  scan -- "$CLEAN"
  rm -f "${STATE:?}/${unreadable:?}"
  expect "quota unreadable ($unreadable) -> logged, scan clean" 0 "vt-scan: quota unreadable (GET /api/v3/users/<key>/overall_quotas"
  jq -e '.status == "clean" and .quota_remaining == null and .requests_by_class.quota == 1' "$REPORT" >/dev/null &&
    ok "quota unreadable ($unreadable): report clean, quota_remaining null" ||
    bad "quota unreadable ($unreadable): $(jq -c '{status, quota_remaining, requests_by_class}' "$REPORT" 2>/dev/null)"
done
if grep -qF "$KEY" "$STATE/requests.log" "$REPORT"; then
  bad "the key appears in the request log or report"
else
  ok "the key in the quota URL never reaches the request log or report"
fi

# 19-gone. rc.11 (#3213): an upload accepted, its analysis object 404s, and the
# file's report later shows a newer date. The 404 is not fatal: the file alone
# is polled, and its own report decides.
GONE="$(art gone.js 'console.log("rc.11 replay")')"
printf '2\n' >"$STATE/pending-polls"
touch "$STATE/analysis-404"
scan VT_MIN_INTERVAL=1 VT_POLL_MAX_INTERVAL=1 VT_ANALYSIS_TIMEOUT=30 -- "$GONE"
expect "rc.11 replay: analysis 404, newer file report -> exit 0" 0 "every file clean"
grep -qF "analysis object of $GONE is gone (404); polling the file report" <<<"$OUT" &&
  [ "$(grep -c '^GET /api/v3/analyses/' "$STATE/requests.log")" = 1 ] &&
  [ "$(sed -nE 's#^GET /api/v3/(files|analyses)/.*#\1#p' "$STATE/requests.log" | tr '\n' ' ')" = "files files analyses files " ] &&
  jq -e '.status == "clean" and .files[0].source == "uploaded"' "$REPORT" >/dev/null &&
  ok "rc.11 replay: one 404 on the analysis object, then the file alone until its report is newer" ||
  bad "rc.11 replay: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '{status, files}' "$REPORT" 2>/dev/null)"
GONE_MAL="$(art gone-mal.bin 'payload VT-STUB-MALICIOUS rc.11 replay')"
scan VT_MIN_INTERVAL=1 VT_POLL_MAX_INTERVAL=1 VT_ANALYSIS_TIMEOUT=30 -- "$GONE_MAL"
expect "rc.11 replay with a detection -> exit 1, never hidden" 1 "engine StubEngineA: malicious Stub.Forced.Detection"
grep -qF "is gone (404)" <<<"$OUT" && [ "$(report_status)" = "findings" ] &&
  ok "the 404 path judges the file's own report: the detection counts" ||
  bad "rc.11 replay with a detection: report $(report_status)"
touch "$STATE/never-complete"
scan VT_MIN_INTERVAL=1 VT_POLL_MAX_INTERVAL=1 VT_ANALYSIS_TIMEOUT=5 -- "$GONE"
rm -f "$STATE/never-complete" "$STATE/analysis-404" "$STATE/pending-polls"
expect "analysis 404 and no newer file report -> exit 2 on the timeout" 2 \
  "HARNESS ERROR: analysis did not complete within 5s of its submission, or a re-judge found no newer report: $GONE ("
[ "$(report_status)" = "analysis-pending" ] && [ "$(grep -c '^GET /api/v3/analyses/' "$STATE/requests.log")" = 1 ] &&
  ok "after the 404 only the file is polled, until VT_ANALYSIS_TIMEOUT" ||
  bad "404 timeout: requests $(tr '\n' ' ' <"$STATE/requests.log")"

# 19-ml. First-sight Microsoft !ml findings (#3398, #3541): a file whose report
# carries only such findings and predates first_submission_date +
# VT_ML_RECHECK_DELAY is judged on one re-check, a re-upload (#4213). A delay of 0 puts every
# report outside that window, so these arms use 1 second.
scan VT_ML_RECHECK_DELAY=1 -- "$MLFIRST"
expect "first-sight !ml, clean on reanalysis -> exit 0" 0 "every file clean"
grep -qF "judged on a reanalysis after a first-sight Microsoft !ml finding: $MLFIRST ($MLFIRST_SHA)" <<<"$OUT" &&
  [ "$(uploads_of "$MLFIRST_SHA")" = 2 ] && [ ! -s "$STATE/analyses.log" ] &&
  jq -e --arg f "$MLFIRST" '.status == "clean" and .files[0].source == "reanalysed-after-ml"
    and .requests_by_class.reanalysis == 0 and .requests_by_class.upload == 2
    and (.judged_on_reanalysis | length) == 1 and .judged_on_reanalysis[0].file == $f
    and (.judged_on_reanalysis[0].first_sight_findings[0] | contains("Microsoft"))' "$REPORT" >/dev/null &&
  ok "first-sight !ml: one re-check upload, no POST .../analyse, report and summary name the file" ||
  bad "first-sight !ml: out $OUT, report $(jq -c '{status, requests_by_class, judged_on_reanalysis, sources}' "$REPORT" 2>/dev/null)"
# The re-check upload leaves first_sight alone (#4213, AC 2): it still carries the
# first report's !ml finding and date, earlier than the clean reanalysis.
jq -e '.judged_on_reanalysis[0] as $j
  | ($j.first_sight_findings | length) == 1 and ($j.first_sight_findings[0] | contains("!ml"))
  and ($j.first_sight_at | fromdate) < ($j.reanalysed_at | fromdate)
  and .files[0].findings == []' "$REPORT" >/dev/null &&
  ok "AC 2 first_sight kept: first-sight !ml: first_sight keeps the first report's finding and an earlier date" ||
  bad "AC 2 first_sight kept: first-sight !ml first_sight: $(jq -c '{judged_on_reanalysis, f: .files[0].findings}' "$REPORT" 2>/dev/null)"
# 19-ml-not-newer (#4213, AC 2). The re-check re-upload is folded into the
# file's existing analysis, so no report is strictly later than the lookup's:
# the re-check is never judged, and the scan stops (exit 2, re-run).
touch "$STATE/fold-analyse"
scan VT_ML_RECHECK_DELAY=1 VT_ANALYSIS_TIMEOUT=30 -- "$MLFIRST"
rm -f "$STATE/fold-analyse"
expect "AC 2 !ml re-check with no newer report -> exit 2" 2 "that report is not accepted as a reanalysis"
[ "$(uploads_of "$MLFIRST_SHA")" = 2 ] && [ ! -s "$STATE/analyses.log" ] &&
  jq -e '[.files[] | select(.source == "reanalysed-after-ml")] | length == 0' "$REPORT" >/dev/null &&
  ok "AC 2 !ml re-check not newer: re-uploaded, no POST .../analyse, never judged reanalysed-after-ml" ||
  bad "!ml re-check not newer: uploads $(cat "$STATE/uploads.log" 2>/dev/null), report $(jq -c '.files' "$REPORT" 2>/dev/null)"
MLKEEP="$(art ml-keep.bin 'payload VT-STUB-MS-ML')"
MLKEEP_SHA="$(shasum -a 256 "$MLKEEP" | cut -d' ' -f1)"
scan VT_ML_RECHECK_DELAY=1 -- "$MLKEEP"
expect "persisting !ml -> exit 1 after one re-check" 1 "engine Microsoft: malicious Trojan:Script/Wacatac.B!ml"
[ "$(uploads_of "$MLKEEP_SHA")" = 2 ] && [ ! -s "$STATE/analyses.log" ] && [ "$(report_status)" = "findings" ] &&
  jq -e '.files[0].source == "reanalysed-after-ml"' "$REPORT" >/dev/null &&
  grep -qF "judged on a reanalysis after a first-sight Microsoft !ml finding: $MLKEEP" <<<"$OUT" &&
  jq -e '(.judged_on_reanalysis | length) == 1' "$REPORT" >/dev/null &&
  ok "persisting !ml: exactly one re-check, judged by the full rules, named in the summary" ||
  bad "persisting !ml: analyses $(cat "$STATE/analyses.log" 2>/dev/null), report $(jq -c '.files' "$REPORT" 2>/dev/null)"
scan VT_ML_RECHECK_DELAY=1 -- "$MLFIRST" "$MLKEEP"
expect "two first-sight !ml files -> one batch, the persisting one fails" 1 "2 file(s) with a first-sight Microsoft !ml finding"
[ "$(uploads_of "$MLFIRST_SHA")" = 2 ] && [ "$(uploads_of "$MLKEEP_SHA")" = 2 ] && [ ! -s "$STATE/analyses.log" ] &&
  jq -e '[.files[].source] == ["reanalysed-after-ml", "reanalysed-after-ml"] and (.judged_on_reanalysis | length) == 2' "$REPORT" >/dev/null &&
  ok "two first-sight !ml files: each re-checked once, both named" ||
  bad "two first-sight !ml files: analyses $(cat "$STATE/analyses.log" 2>/dev/null), report $(jq -c '.files' "$REPORT" 2>/dev/null)"
for combo in "VT-STUB-MALICIOUS" "VT-STUB-YARA" "VT-STUB-AI-SUSP"; do
  MLMIX="$(art "ml-mix-$combo.bin" "payload VT-STUB-MS-ML-FIRST $combo")"
  scan VT_ML_RECHECK_DELAY=1 -- "$MLMIX"
  expect "first-sight !ml with $combo -> exit 1" 1 "engine Microsoft: malicious Trojan:Script/Wacatac.B!ml"
  [ ! -s "$STATE/analyses.log" ] && [ "$(wc -l <"$STATE/uploads.log" | tr -d ' ')" = 1 ] &&
    jq -e '.files[0].source == "uploaded" and .judged_on_reanalysis == []' "$REPORT" >/dev/null &&
    ok "first-sight !ml with $combo: judged at once, no re-check" ||
    bad "first-sight !ml with $combo: uploads $(cat "$STATE/uploads.log" 2>/dev/null), analyses $(cat "$STATE/analyses.log" 2>/dev/null)"
done
# With a delay of 0 the known file's report is past its window: judged now.
scan VT_ML_RECHECK_DELAY=0 -- "$MLKEEP"
KEEP_VT=1 scan VT_ML_RECHECK_DELAY=0 VT_REUSE_MAX_AGE=0 -- "$MLKEEP"
expect "a known file with !ml past its window -> exit 1, no re-check" 1 "engine Microsoft: malicious Trojan:Script/Wacatac.B!ml"
reuploaded "$MLKEEP_SHA" &&
  jq -e '.files[0].source == "reanalysed" and .judged_on_reanalysis == []' "$REPORT" >/dev/null &&
  ok "known file with !ml: its refresh re-upload is judged, never a second" ||
  bad "known file with !ml: analyses $(cat "$STATE/analyses.log" 2>/dev/null), report $(jq -c '.files' "$REPORT" 2>/dev/null)"
scan VT_ML_RECHECK_DELAY=1h -- "$CLEAN"
expect "VT_ML_RECHECK_DELAY not in seconds -> exit 2" 2 "HARNESS ERROR: VT_ML_RECHECK_DELAY"

# 19-ml batch (#3519): every re-check upload is sent before any re-check is
# polled, and the re-checks share one deadline. A slow one is named as
# incomplete (exit 2) without stopping the others from being judged.
# recheck_posts_before_polls N TOTAL: the last run sent TOTAL uploads (POST
# /files) and no POST /files/{sha}/analyse; its last N uploads, the re-checks,
# went to N distinct files with no GET between them, so no re-check was polled
# until every pending file had been re-uploaded (AC1).
recheck_posts_before_polls() {
  local pat='^POST /api/v3/files ' total first_post last_post first_get
  [ ! -s "$STATE/analyses.log" ] || return 1
  total="$(grep -c "$pat" "$STATE/requests.log")"
  [ "$total" = "$2" ] || return 1
  [ "$(tail -n "$1" "$STATE/uploads.log" | awk '{ print $2 }' | sort -u | wc -l | tr -d ' ')" = "$1" ] || return 1
  first_post="$(grep -n "$pat" "$STATE/requests.log" | sed -n "$((total - $1 + 1))p" | cut -d: -f1)"
  last_post="$(grep -n "$pat" "$STATE/requests.log" | tail -1 | cut -d: -f1)"
  first_get="$(awk -v n="$first_post" 'NR > n && /^GET / { print NR; exit }' "$STATE/requests.log")"
  [ -n "$first_get" ] && [ "$last_post" -lt "$first_get" ]
}
MLSLOW="$(art ml-slow.bin 'payload VT-STUB-MS-ML-FIRST slow')"
MLSLOW_SHA="$(shasum -a 256 "$MLSLOW" | cut -d' ' -f1)"
MLFIRST2="$(art ml-first-two.bin 'payload VT-STUB-MS-ML-FIRST two')"
ML_BATCH_TIMEOUT=3
ML_BATCH_ENV=(VT_MIN_INTERVAL=1 VT_POLL_MAX_INTERVAL=1 VT_ML_RECHECK_DELAY=1 "VT_ML_RECHECK_TIMEOUT=$ML_BATCH_TIMEOUT")
touch "$STATE/recheck-never-complete-$MLSLOW_SHA"
scan "${ML_BATCH_ENV[@]}" -- "$MLSLOW" "$MLFIRST"
expect "a slow re-check beside a clean one -> exit 2 naming the slow file" 2 "HARNESS ERROR: first-sight !ml re-check did not complete within ${ML_BATCH_TIMEOUT}s of the last re-check upload: $MLSLOW ($MLSLOW_SHA)"
recheck_posts_before_polls 2 4 &&
  ! grep -qF "HARNESS ERROR: first-sight !ml re-check did not complete within ${ML_BATCH_TIMEOUT}s of the last re-check upload: $MLSLOW ($MLSLOW_SHA), " <<<"$OUT" &&
  grep -qF "judged on a reanalysis after a first-sight Microsoft !ml finding: $MLFIRST ($MLFIRST_SHA)" <<<"$OUT" &&
  jq -e --arg f "$MLFIRST" '.status == "ml-recheck-pending" and (.judged_on_reanalysis | length) == 1
    and .judged_on_reanalysis[0].file == $f
    and ([.files[] | select(.file == $f)][0] | .source == "reanalysed-after-ml" and (.findings | length) == 0)' \
    "$REPORT" >/dev/null &&
  ok "slow re-check: both re-check uploads sent before any re-check poll; the clean one is judged" ||
  bad "slow re-check: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '{status, error, files}' "$REPORT" 2>/dev/null)"
scan "${ML_BATCH_ENV[@]}" -- "$MLSLOW" "$MLKEEP"
expect "a slow re-check beside a persisting finding -> exit 1" 1 "engine Microsoft: malicious Trojan:Script/Wacatac.B!ml"
[ "$(report_status)" = "findings" ] && recheck_posts_before_polls 2 4 &&
  grep -qF "did not complete within ${ML_BATCH_TIMEOUT}s of the last re-check upload: $MLSLOW ($MLSLOW_SHA)" <<<"$OUT" &&
  ok "slow re-check beside a finding: the finding wins, the slow file is still named" ||
  bad "slow re-check beside a finding: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '{status, error}' "$REPORT" 2>/dev/null)"
MLSLOW2="$(art ml-slow-two.bin 'payload VT-STUB-MS-ML-FIRST slow two')"
MLSLOW2_SHA="$(shasum -a 256 "$MLSLOW2" | cut -d' ' -f1)"
touch "$STATE/recheck-never-complete-$MLSLOW2_SHA"
scan "${ML_BATCH_ENV[@]}" -- "$MLSLOW" "$MLSLOW2"
expect "two slow re-checks -> exit 2, one HARNESS ERROR naming both" 2 "HARNESS ERROR: first-sight !ml re-check did not complete within ${ML_BATCH_TIMEOUT}s of the last re-check upload: $MLSLOW ($MLSLOW_SHA), $MLSLOW2 ($MLSLOW2_SHA)"
[ "$(grep -c '^HARNESS ERROR:' <<<"$OUT")" = 1 ] && recheck_posts_before_polls 2 4 &&
  ok "two slow re-checks: a single HARNESS ERROR line, both re-check uploads sent before any poll" ||
  bad "two slow re-checks: $(grep '^HARNESS ERROR:' <<<"$OUT"), requests $(tr '\n' ' ' <"$STATE/requests.log")"
rm -f "$STATE/recheck-never-complete-$MLSLOW_SHA" "$STATE/recheck-never-complete-$MLSLOW2_SHA"
scan "${ML_BATCH_ENV[@]}" -- "$MLFIRST" "$MLFIRST2"
expect "two first-sight !ml files clean on re-check -> exit 0" 0 "every file clean"
recheck_posts_before_polls 2 4 &&
  jq -e '[.files[].source] == ["reanalysed-after-ml", "reanalysed-after-ml"]' "$REPORT" >/dev/null &&
  ok "batch re-check, all clean: each file re-uploaded once and judged" ||
  bad "batch re-check, all clean: requests $(tr '\n' ' ' <"$STATE/requests.log"), analyses $(cat "$STATE/analyses.log" 2>/dev/null), report $(jq -c '.files' "$REPORT" 2>/dev/null)"
MLFIRST3="$(art ml-first-three.bin 'payload VT-STUB-MS-ML-FIRST three')"
scan "${ML_BATCH_ENV[@]}" -- "$MLFIRST" "$MLFIRST2" "$MLFIRST3"
expect "three first-sight !ml files clean on re-check -> exit 0" 0 "every file clean"
recheck_posts_before_polls 3 6 &&
  jq -e '[.files[].source] == ["reanalysed-after-ml", "reanalysed-after-ml", "reanalysed-after-ml"]' "$REPORT" >/dev/null &&
  ok "three-file batch: all three re-check uploads sent before any re-check poll, each judged" ||
  bad "three-file batch: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '.files' "$REPORT" 2>/dev/null)"
scan VT_ML_RECHECK_TIMEOUT=1h -- "$CLEAN"
expect "VT_ML_RECHECK_TIMEOUT not in seconds -> exit 2" 2 "HARNESS ERROR: VT_ML_RECHECK_TIMEOUT"

# 19-ml known (#3541): pending is decided from VirusTotal's dates, so a file
# VirusTotal already knew (lookup 200) waits for the same one re-check as an
# upload. rc.34's re-run saw its files as known and could never pass.
# refreshes SHA: re-check or refresh uploads of SHA in the last run, printed
# only when no POST /files/{sha}/analyse was sent at all (#4213).
refreshes() { [ ! -s "$STATE/analyses.log" ] && uploads_of "$1"; }
# seed_ml FILE AGE [FIRST]: FILE is known, last analysed AGE seconds ago, with
# first_submission_date FIRST (default: that analysis date; or none, odd).
seed_ml() {
  local sha
  sha="$(shasum -a 256 "$1" | cut -d' ' -f1)"
  echo "$sha $(($(date +%s) - $2)) $1" >>"$STATE/seed"
  if [ -n "${3:-}" ]; then printf '%s\n' "$3" >"$STATE/first-$sha"; else rm -f "$STATE/first-$sha"; fi
}
seed_reset() { rm -f "$STATE/seed" "$STATE"/first-*; EPOCH=$((EPOCH + 1)); echo "$EPOCH" >"$STATE/epoch"; }
MLKNOWN="$(art ml-known.bin 'payload VT-STUB-MS-ML-FIRST known')"
MLKNOWN_SHA="$(shasum -a 256 "$MLKNOWN" | cut -d' ' -f1)"
seed_reset; seed_ml "$MLKNOWN" 1
KEEP_VT=1 scan VT_ML_RECHECK_DELAY=3 -- "$MLKNOWN"
expect "known file inside its window, clean on re-check -> exit 0" 0 "every file clean"
[ "$(refreshes "$MLKNOWN_SHA")" = 1 ] &&
  grep -qF "pending $MLKNOWN ($MLKNOWN_SHA): first-sight Microsoft !ml finding(s)" <<<"$OUT" &&
  jq -e --arg f "$MLKNOWN" '.files[0].source == "reanalysed-after-ml" and .judged_on_reanalysis[0].file == $f
    and .requests_by_class.reanalysis == 0 and .requests_by_class.upload == 1' "$REPORT" >/dev/null &&
  ok "known in-window !ml: deferred, not reused; one re-check upload, judged clean" ||
  bad "known in-window !ml: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '.files' "$REPORT" 2>/dev/null)"
# AC 2 judged !ml re-check (#4213): source stays reanalysed-after-ml, first_sight
# is the lookup's own report (its seeded date, not the re-check upload's time),
# and the judged report is strictly later than it and inside the window.
MLK_DATE="$(awk -v s="$MLKNOWN_SHA" '$1 == s { print $2 }' "$STATE/seed")"
[ -n "$MLK_DATE" ] && jq -e --argjson d "$MLK_DATE" '.files[0] as $f | .judged_on_reanalysis[0] as $j
  | $f.source == "reanalysed-after-ml" and ($j.first_sight_at | fromdate) == $d
  and ($j.reanalysed_at | fromdate) > $d and ($f.analysed_at | fromdate) > $d
  and (now - ($f.analysed_at | fromdate)) <= $f.reuse_window.max_age' "$REPORT" >/dev/null &&
  request_classes 1 &&
  ok "AC 2 judged !ml re-check: source reanalysed-after-ml, first_sight_at is the lookup's date, judged report later and in window" ||
  bad "judged !ml re-check: seeded ${MLK_DATE:-<no seed line>}, report $(jq -c '{judged_on_reanalysis, f: .files[0] | {source, analysed_at, reuse_window}, requests_by_class}' "$REPORT" 2>/dev/null), summary $(grep '^vt-scan: .* requests (' <<<"$OUT")"
MLKNOWNKEEP="$(art ml-known-keep.bin 'payload VT-STUB-MS-ML known')"
MLKNOWNKEEP_SHA="$(shasum -a 256 "$MLKNOWNKEEP" | cut -d' ' -f1)"
seed_reset; seed_ml "$MLKNOWNKEEP" 1
KEEP_VT=1 scan VT_ML_RECHECK_DELAY=3 -- "$MLKNOWNKEEP"
expect "known file inside its window, still flagged on re-check -> exit 1" 1 "engine Microsoft: malicious Trojan:Script/Wacatac.B!ml"
[ "$(refreshes "$MLKNOWNKEEP_SHA")" = 1 ] && [ "$(report_status)" = "findings" ] &&
  jq -e '.files[0].source == "reanalysed-after-ml" and (.judged_on_reanalysis | length) == 1' "$REPORT" >/dev/null &&
  ok "known in-window persisting !ml: exactly one reanalysis, the label still fails" ||
  bad "known in-window persisting !ml: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '.files' "$REPORT" 2>/dev/null)"
# AC4: an !ml-only report dated exactly at first_submission_date + delay, the
# boundary, is not deferred: a fresh one is judged on its report.
seed_reset
NOW="$(date +%s)"
echo "$MLKNOWN_SHA $((NOW - 100)) $MLKNOWN" >"$STATE/seed"
echo "$((NOW - 150))" >"$STATE/first-$MLKNOWN_SHA"
KEEP_VT=1 scan VT_ML_RECHECK_DELAY=50 -- "$MLKNOWN"
expect "known !ml report at its due time -> exit 1 at once" 1 "engine Microsoft: malicious Trojan:Script/Wacatac.B!ml"
[ "$(refreshes "$MLKNOWN_SHA")" = 0 ] && grep -qF "not deferred for a re-check" <<<"$OUT" &&
  jq -e '.files[0].source == "reused" and .judged_on_reanalysis == []' "$REPORT" >/dev/null &&
  ok "known !ml past its window: judged on its report, zero reanalysis requests" ||
  bad "known !ml past its window: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '.files' "$REPORT" 2>/dev/null)"
# AC6: a would-be pending report without a numeric first_submission_date.
for first in none odd; do
  seed_reset; seed_ml "$MLKNOWN" 1 "$first"
  KEEP_VT=1 scan VT_ML_RECHECK_DELAY=3 -- "$MLKNOWN"
  expect "known !ml with first_submission_date $first -> exit 2 naming the file" 2 "HARNESS ERROR: report for $MLKNOWN ($MLKNOWN_SHA) has no numeric first_submission_date"
  [ "$(refreshes "$MLKNOWN_SHA")" = 0 ] && [ "$(report_status)" = "error" ] &&
    ok "first_submission_date $first: no reanalysis, report status error" ||
    bad "first_submission_date $first: requests $(tr '\n' ' ' <"$STATE/requests.log")"
done
seed_reset; seed_ml "$MLKNOWN" 1 "$(($(date +%s) + 1000))"
KEEP_VT=1 scan VT_ML_RECHECK_DELAY=3 -- "$MLKNOWN"
expect "known !ml with first_submission_date after its last analysis -> exit 2" 2 "HARNESS ERROR: report for $MLKNOWN ($MLKNOWN_SHA) has a first_submission_date"
# The rc.34 re-run: a report still inside its window whose due time has
# already passed is re-checked with no sleep.
seed_reset; seed_ml "$MLKNOWN" 100 "$(($(date +%s) - 200))"
KEEP_VT=1 scan VT_ML_RECHECK_DELAY=150 -- "$MLKNOWN"
expect "known !ml report inside its window, due time passed -> exit 0" 0 "re-uploading after 0s"
[ "$(refreshes "$MLKNOWN_SHA")" = 1 ] &&
  jq -e '.files[0].source == "reanalysed-after-ml"' "$REPORT" >/dev/null &&
  ok "due time passed: re-checked at once, one reanalysis" ||
  bad "due time passed: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '.files' "$REPORT" 2>/dev/null)"
# A report a first-pass reanalysis produced is the file's one reanalysis this
# run: judged, never deferred, even inside its window (AC5). The lookup's
# report lists too few engines, so the file is reanalysed in the first pass.
seed_reset; seed_ml "$MLKNOWNKEEP" 1
touch "$STATE/few-engines-once"
KEEP_VT=1 scan VT_ML_RECHECK_DELAY=5 -- "$MLKNOWNKEEP"
rm -f "$STATE/few-engines-once"
expect "first-pass reanalysis inside the window -> exit 1, judged" 1 "engine Microsoft: malicious Trojan:Script/Wacatac.B!ml"
[ "$(refreshes "$MLKNOWNKEEP_SHA")" = 1 ] &&
  jq -e '.files[0].source == "reanalysed" and .judged_on_reanalysis == []' "$REPORT" >/dev/null &&
  ok "first-pass reanalysis: judged on it, never a second reanalysis" ||
  bad "first-pass reanalysis: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '.files' "$REPORT" 2>/dev/null)"
# A clean known file without first_submission_date is never asked for one.
seed_reset; seed_ml "$CLEAN" 1 none
KEEP_VT=1 scan VT_ML_RECHECK_DELAY=3 -- "$CLEAN"
expect "a clean known file without first_submission_date -> exit 0" 0 "every file clean"
# AC3: one sleep, until the latest due time among the pending files.
MLKNOWN2="$(art ml-known-two.bin 'payload VT-STUB-MS-ML-FIRST known two')"
MLKNOWN2_SHA="$(shasum -a 256 "$MLKNOWN2" | cut -d' ' -f1)"
# Due times NOW and NOW+4: a scan that slept only to the earlier one would
# finish its unspaced reanalyses and polls well before the later one.
ML_DUE_DELAY=5
seed_reset
NOW="$(date +%s)"
{
  echo "$MLKNOWN_SHA $((NOW - 1)) $MLKNOWN"
  echo "$MLKNOWN2_SHA $((NOW - 1)) $MLKNOWN2"
} >"$STATE/seed"
echo "$((NOW - 5))" >"$STATE/first-$MLKNOWN_SHA"
LATEST_DUE=$((NOW - 1 + ML_DUE_DELAY))
KEEP_VT=1 scan "VT_ML_RECHECK_DELAY=$ML_DUE_DELAY" -- "$MLKNOWN" "$MLKNOWN2"
expect "two known in-window !ml files -> exit 0" 0 "every file clean"
[ "$(refreshes "$MLKNOWN_SHA")" = 1 ] && [ "$(refreshes "$MLKNOWN2_SHA")" = 1 ] &&
  recheck_posts_before_polls 2 2 && [ "$(date +%s)" -ge "$LATEST_DUE" ] &&
  [ "$(grep -c 're-uploading after' <<<"$OUT")" = 1 ] &&
  grep -qF "at $(date -u -r "$LATEST_DUE" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -d "@$LATEST_DUE" +%Y-%m-%dT%H:%M:%SZ) (the latest first_submission_date + ${ML_DUE_DELAY}s)" <<<"$OUT" &&
  ok "two pending files: one sleep to the latest due time, then one reanalysis each before any poll" ||
  bad "latest due: out $OUT, requests $(tr '\n' ' ' <"$STATE/requests.log")"
# 19-ml-recheck-pending (#4213, AC 2, AC 5). A known in-window !ml file whose
# re-check re-upload never completes: the file is not judged, and its
# ml_recheck_pending record keeps the lookup's dates (first_submission_date and
# first_sight_at come from the lookup's report, not the re-upload). The one
# re-upload is counted as upload, and requests stay within the quota estimate.
# ML_BATCH_ENV paces polls at 1s: the harness default VT_MIN_INTERVAL=0 polls
# without spacing and could exceed the six polls per re-check the estimate counts.
seed_reset
NOW="$(date +%s)"
MLP_DATE=$((NOW - 1))
MLP_FIRST=$((NOW - 3))
echo "$MLKNOWN_SHA $MLP_DATE $MLKNOWN" >"$STATE/seed"
echo "$MLP_FIRST" >"$STATE/first-$MLKNOWN_SHA"
touch "$STATE/recheck-never-complete-$MLKNOWN_SHA"
# Due at MLP_FIRST + 3 = NOW, after the lookup's MLP_DATE: deferred, re-checked.
KEEP_VT=1 scan "${ML_BATCH_ENV[@]}" VT_ML_RECHECK_DELAY=3 -- "$MLKNOWN"
rm -f "$STATE/recheck-never-complete-$MLKNOWN_SHA"
expect "known !ml re-check re-upload that never completes -> exit 2 naming the file" 2 \
  "HARNESS ERROR: first-sight !ml re-check did not complete within ${ML_BATCH_TIMEOUT}s of the last re-check upload: $MLKNOWN ($MLKNOWN_SHA)"
[ "$(refreshes "$MLKNOWN_SHA")" = 1 ] && [ "$(report_status)" = "ml-recheck-pending" ] &&
  jq -e --arg s "$MLKNOWN_SHA" --argjson d "$MLP_DATE" --argjson fs "$MLP_FIRST" '
    [.files[] | select(.source == "reanalysed-after-ml")] == [] and .judged_on_reanalysis == []
    and (.ml_recheck_pending | length) == 1
    and (.ml_recheck_pending[0] | .sha256 == $s
      and (.first_submission_date | fromdate) == $fs and (.first_sight_at | fromdate) == $d
      and .first_sight_findings == ["engine Microsoft: malicious Trojan:Script/Wacatac.B!ml"])' \
    "$REPORT" >/dev/null &&
  ok "AC 2 pending !ml re-check: not judged, first_submission_date and first_sight_at are the lookup's" ||
  bad "pending !ml re-check: seeded $MLP_DATE first $MLP_FIRST, requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '{status, files, ml_recheck_pending}' "$REPORT" 2>/dev/null)"
request_classes 1 &&
  ok "AC 5 pending !ml re-check: five keys, re-upload counted as upload, sum is requests, within the estimate" ||
  bad "AC 5 pending !ml re-check: $(jq -c '{requests, requests_by_class, quota_estimate}' "$REPORT" 2>/dev/null), summary $(grep '^vt-scan: .* requests (' <<<"$OUT")"
seed_reset

# 19-rejudge (#3803): a re-check that did not complete leaves the scan at
# status ml-recheck-pending with a record of each outstanding file. A lookup
# re-judge given that report (--prior-report) decides each listed file by one
# lookup and never requests a new reanalysis of it.
RJ_ENV=(VT_MIN_INTERVAL=1 VT_POLL_MAX_INTERVAL=1 VT_ML_RECHECK_DELAY=1 "VT_ML_RECHECK_TIMEOUT=$ML_BATCH_TIMEOUT")
PRIOR="$WORK/prior.json"
sha_of() { shasum -a 256 "$1" | cut -d' ' -f1; }
# rejudge_first FILE...: a first scan in a new VirusTotal whose every re-check
# stalls; its report is kept as $PRIOR.
rejudge_first() {
  local f
  for f in "$@"; do touch "$STATE/recheck-never-complete-$(sha_of "$f")"; done
  scan "${RJ_ENV[@]}" -- "$@"
  cp "$REPORT" "$PRIOR" 2>/dev/null || rm -f "$PRIOR"
}
no_requests() { [ ! -s "$STATE/requests.log" ]; }
RJ1="$(art rj-clean.bin 'payload VT-STUB-MS-ML-FIRST rejudge clean')"
RJ1_SHA="$(sha_of "$RJ1")"
rejudge_first "$RJ1"
expect "an incomplete re-check -> exit 2, status ml-recheck-pending" 2 "HARNESS ERROR: first-sight !ml re-check did not complete"
jq -e --arg f "$RJ1" --arg s "$RJ1_SHA" '.status == "ml-recheck-pending" and (.ml_recheck_pending | length) == 1
  and (.ml_recheck_pending[0] | .file == $f and .sha256 == $s
    and ((.due | fromdateiso8601) - (.first_submission_date | fromdateiso8601)) == 1
    and ((.deadline | fromdateiso8601) - (.first_submission_date | fromdateiso8601)) == 86400
    and (.reanalysis_requested_at | fromdateiso8601) >= (.due | fromdateiso8601)
    and (.first_sight_at | type) == "string"
    and .first_sight_findings == ["engine Microsoft: malicious Trojan:Script/Wacatac.B!ml"])' "$REPORT" >/dev/null &&
  ok "ml_recheck_pending records path, sha256, first_submission_date, due, deadline, findings and request time" ||
  bad "pending record: $(jq -c '{status, ml_recheck_pending}' "$REPORT" 2>/dev/null)"
# The reanalysis completes later: the re-judge's lookup reads it.
rm -f "$STATE/recheck-never-complete-$RJ1_SHA"
KEEP_VT=1 scan "${RJ_ENV[@]}" -- --prior-report "$PRIOR" "$RJ1"
expect "re-judge: the listed file's report is now due and clean -> exit 0" 0 "every file clean"
[ "$(refreshes "$RJ1_SHA")" = 0 ] && [ ! -s "$STATE/uploads.log" ] &&
  [ "$(jq -r '.requests_by_class | "\(.lookup) \(.reanalysis) \(.poll)"' "$REPORT")" = "1 0 0" ] &&
  jq -e '.files[0].source == "reanalysed-after-ml" and (.judged_on_reanalysis | length) == 1
    and .ml_recheck_pending == [] and .status == "clean"' "$REPORT" >/dev/null &&
  ok "re-judge clean: one lookup, zero POST /files/{sha}/analyse, judged as the re-check" ||
  bad "re-judge clean: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '{status, requests_by_class, files}' "$REPORT" 2>/dev/null)"

RJ2="$(art rj-keep.bin 'payload VT-STUB-MS-ML rejudge keep')"
RJ2_SHA="$(sha_of "$RJ2")"
rejudge_first "$RJ2"
expect "a persisting !ml whose re-check stalled -> exit 2 first" 2 "HARNESS ERROR: first-sight !ml re-check did not complete"
rm -f "$STATE/recheck-never-complete-$RJ2_SHA"
KEEP_VT=1 scan "${RJ_ENV[@]}" -- --prior-report "$PRIOR" "$RJ2"
expect "re-judge: a standing !ml label on the due report -> exit 1" 1 "engine Microsoft: malicious Trojan:Script/Wacatac.B!ml"
[ "$(refreshes "$RJ2_SHA")" = 0 ] && [ "$(report_status)" = "findings" ] &&
  ok "re-judge with a finding: judged by every rule, zero reanalysis requests" ||
  bad "re-judge finding: requests $(tr '\n' ' ' <"$STATE/requests.log"), status $(report_status)"

RJ3="$(art rj-wait.bin 'payload VT-STUB-MS-ML-FIRST rejudge wait')"
RJ3_SHA="$(sha_of "$RJ3")"
rejudge_first "$RJ3"
# The reanalysis has still not completed: the report predates its due time.
KEEP_VT=1 scan "${RJ_ENV[@]}" -- --prior-report "$PRIOR" "$RJ3"
expect "re-judge: the report still predates its due time -> exit 2 naming file and deadline" 2 \
  "HARNESS ERROR: first-sight !ml re-check still pending: $RJ3 ($RJ3_SHA): report of"
grep -qF "$(jq -r '.ml_recheck_pending[0].deadline' "$PRIOR")" <<<"$OUT" && [ "$(refreshes "$RJ3_SHA")" = 0 ] &&
  jq -e --slurpfile p "$PRIOR" '.status == "ml-recheck-pending"
    and .ml_recheck_pending == $p[0].ml_recheck_pending' "$REPORT" >/dev/null &&
  ok "re-judge still pending: deadline named, no reanalysis, the same record carried forward" ||
  bad "re-judge pending: out $OUT, report $(jq -c '{status, ml_recheck_pending}' "$REPORT" 2>/dev/null)"
KEEP_VT=1 scan "${RJ_ENV[@]}" VT_ML_RECHECK_DEADLINE=1 -- --prior-report "$PRIOR" "$RJ3"
expect "re-judge past VT_ML_RECHECK_DEADLINE -> exit 2, expired" 2 "HARNESS ERROR: first-sight !ml re-check expired"
[ "$(report_status)" = "ml-recheck-expired" ] && [ "$(refreshes "$RJ3_SHA")" = 0 ] &&
  ok "re-judge expired: status ml-recheck-expired, no reanalysis" ||
  bad "re-judge expired: status $(report_status), requests $(tr '\n' ' ' <"$STATE/requests.log")"
rm -f "$STATE/recheck-never-complete-$RJ3_SHA"

# A pending file the prior report does not list gets the normal one re-check.
RJA="$(art rj-a.bin 'payload VT-STUB-MS-ML-FIRST rejudge a')"
RJB="$(art rj-b.bin 'payload VT-STUB-MS-ML-FIRST rejudge b')"
RJA_SHA="$(sha_of "$RJA")"
RJB_SHA="$(sha_of "$RJB")"
rejudge_first "$RJA" "$RJB"
jq --arg s "$RJB_SHA" '.files += [{sha256: $s}] | .ml_recheck_pending |= map(select(.sha256 != $s))' \
  "$PRIOR" >"$PRIOR.tmp" && mv "$PRIOR.tmp" "$PRIOR"
rm -f "$STATE/recheck-never-complete-$RJA_SHA"
KEEP_VT=1 scan "${RJ_ENV[@]}" -- --prior-report "$PRIOR" "$RJA" "$RJB"
expect "re-judge: an unlisted pending file is re-checked as usual" 2 "did not complete within ${ML_BATCH_TIMEOUT}s of the last re-check upload: $RJB ($RJB_SHA)"
[ "$(refreshes "$RJA_SHA")" = 0 ] && [ "$(refreshes "$RJB_SHA")" = 1 ] &&
  jq -e --arg a "$RJA_SHA" --arg b "$RJB_SHA" '.status == "ml-recheck-pending"
    and [.ml_recheck_pending[].sha256] == [$b]
    and ([.files[] | select(.sha256 == $a)][0].source == "reanalysed-after-ml")' "$REPORT" >/dev/null &&
  ok "re-judge: the listed file gets no POST, the unlisted pending one exactly one" ||
  bad "unlisted pending: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '{status, ml_recheck_pending}' "$REPORT" 2>/dev/null)"
rm -f "$STATE/recheck-never-complete-$RJB_SHA"

# Every refusal of the prior report comes before the first request.
KEEP_VT=1 scan "${RJ_ENV[@]}" -- --prior-report "$PRIOR" "$RJA"
expect "re-judge: a file of the prior report missing -> exit 2" 2 "missing [$RJB_SHA], extra []"
no_requests && ok "missing file: nothing sent" || bad "missing file: $(tr '\n' ' ' <"$STATE/requests.log")"
KEEP_VT=1 scan "${RJ_ENV[@]}" -- --prior-report "$PRIOR" "$RJA" "$RJB" "$CLEAN"
expect "re-judge: an extra file -> exit 2" 2 "missing [], extra [$CLEAN_SHA]"
no_requests && ok "extra file: nothing sent" || bad "extra file: $(tr '\n' ' ' <"$STATE/requests.log")"
jq '.status = "error"' "$PRIOR" >"$WORK/prior-error.json"
KEEP_VT=1 scan "${RJ_ENV[@]}" -- --prior-report "$WORK/prior-error.json" "$RJA" "$RJB"
expect "re-judge: a prior report not ml-recheck-pending -> exit 2" 2 "has status 'error', not ml-recheck-pending"
no_requests && ok "prior status: nothing sent" || bad "prior status: $(tr '\n' ' ' <"$STATE/requests.log")"
jq '.ml_recheck_pending = []' "$PRIOR" >"$WORK/prior-empty.json"
KEEP_VT=1 scan "${RJ_ENV[@]}" -- --prior-report "$WORK/prior-empty.json" "$RJA" "$RJB"
expect "re-judge: an empty ml_recheck_pending -> exit 2" 2 "has no ml_recheck_pending entries"
no_requests && ok "empty record: nothing sent" || bad "empty record: $(tr '\n' ' ' <"$STATE/requests.log")"
printf 'not json' >"$WORK/prior-garbled.json"
for p in "$WORK/prior-garbled.json" "$WORK/prior-absent.json"; do
  KEEP_VT=1 scan "${RJ_ENV[@]}" -- --prior-report "$p" "$RJA" "$RJB"
  expect "re-judge: unreadable prior report $(basename "$p") -> exit 2" 2 "HARNESS ERROR: --prior-report $p"
  no_requests && ok "unreadable prior report: nothing sent" || bad "unreadable prior: $(tr '\n' ' ' <"$STATE/requests.log")"
done
# The lookup must carry the first_submission_date the prior report recorded.
jq '.ml_recheck_pending[0].first_submission_date = "2000-01-01T00:00:00Z"' "$PRIOR" >"$WORK/prior-first.json"
KEEP_VT=1 scan "${RJ_ENV[@]}" -- --prior-report "$WORK/prior-first.json" "$RJA" "$RJB"
expect "re-judge: another first_submission_date -> exit 2" 2 "the prior report recorded"
[ "$(refreshes "$RJA_SHA")" = 0 ] && [ "$(refreshes "$RJB_SHA")" = 0 ] && [ "$(report_status)" = "error" ] &&
  ok "another first_submission_date: nothing reanalysed, status error" ||
  bad "first_submission_date mismatch: status $(report_status), requests $(tr '\n' ' ' <"$STATE/requests.log")"
jq '.tool = "other.sh"' "$PRIOR" >"$WORK/prior-tool.json"
KEEP_VT=1 scan "${RJ_ENV[@]}" -- --prior-report "$WORK/prior-tool.json" "$RJA" "$RJB"
expect "re-judge: a report from another tool -> exit 2" 2 "is not a vt-scan.sh report"
no_requests && ok "another tool: nothing sent" || bad "another tool: $(tr '\n' ' ' <"$STATE/requests.log")"
for shape in '.sha256 = "abc"' '.first_sight_findings = "x"' '.due = "yesterday"'; do
  jq ".ml_recheck_pending[0] |= ($shape)" "$PRIOR" >"$WORK/prior-shape.json"
  KEEP_VT=1 scan "${RJ_ENV[@]}" -- --prior-report "$WORK/prior-shape.json" "$RJA" "$RJB"
  expect "re-judge: an ml_recheck_pending entry with $shape -> exit 2" 2 "has no ml_recheck_pending entries in the shape"
  no_requests && ok "entry $shape: nothing sent" || bad "entry $shape: $(tr '\n' ' ' <"$STATE/requests.log")"
done
# A listed file still pending beside an unlisted one whose new re-check stalls.
touch "$STATE/recheck-never-complete-$RJA_SHA" "$STATE/recheck-never-complete-$RJB_SHA"
rejudge_first "$RJA" "$RJB"
jq --arg s "$RJB_SHA" '.files += [{sha256: $s}] | .ml_recheck_pending |= map(select(.sha256 != $s))' \
  "$PRIOR" >"$PRIOR.tmp" && mv "$PRIOR.tmp" "$PRIOR"
KEEP_VT=1 scan "${RJ_ENV[@]}" -- --prior-report "$PRIOR" "$RJA" "$RJB"
expect "re-judge: listed still pending and unlisted stalled -> exit 2, one line naming both" 2 \
  "of the last re-check upload: $RJB ($RJB_SHA)"
grep -qF "first-sight !ml re-check still pending: $RJA ($RJA_SHA)" <<<"$OUT" &&
  [ "$(grep -c '^HARNESS ERROR:' <<<"$OUT")" = 1 ] &&
  jq -e --arg a "$RJA_SHA" --arg b "$RJB_SHA" '.status == "ml-recheck-pending"
    and ([.ml_recheck_pending[].sha256] | sort) == ([$a, $b] | sort)' "$REPORT" >/dev/null &&
  ok "combined pending: both named, both recorded" ||
  bad "combined pending: out $OUT, report $(jq -c '{status, ml_recheck_pending}' "$REPORT" 2>/dev/null)"
# A finding beside a still-pending listed file: the finding wins (exit 1).
RJK="$(art rj-k.bin 'payload VT-STUB-MALICIOUS rejudge k')"
RJK_SHA="$(sha_of "$RJK")"
jq --arg s "$RJK_SHA" '.files += [{sha256: $s}]' "$PRIOR" >"$WORK/prior-k.json"
rm -f "$STATE/recheck-never-complete-$RJB_SHA"
KEEP_VT=1 scan "${RJ_ENV[@]}" -- --prior-report "$WORK/prior-k.json" "$RJA" "$RJB" "$RJK"
expect "re-judge: a finding beside a still-pending listed file -> exit 1" 1 "engine StubEngineA: malicious Stub.Forced.Detection"
grep -qF "first-sight !ml re-check still pending: $RJA ($RJA_SHA)" <<<"$OUT" &&
  [ "$(refreshes "$RJA_SHA")" = 0 ] &&
  jq -e --arg a "$RJA_SHA" '.status == "findings" and [.ml_recheck_pending[].sha256] == [$a]' "$REPORT" >/dev/null &&
  ok "finding beside a pending file: the finding wins, the pending file is still named and recorded" ||
  bad "finding beside pending: out $OUT, report $(jq -c '{status, ml_recheck_pending}' "$REPORT" 2>/dev/null)"
rm -f "$STATE/recheck-never-complete-$RJA_SHA"
# release-scan-gate.sh local passes --prior-report on, from any directory.
gate_local() {
  OUT="$(cd "$WORK" && env VT_API_KEY="$KEY" VT_MIN_INTERVAL=0 VT_API_BASE="$BASE" \
    bash "$SCRIPT_DIR/release-scan-gate.sh" local "$@" 2>&1)"
  RC=$?
  printf '%s\n' "$OUT" >>"$ALL_OUT"
}
rm -f "$STATE/requests.log"
gate_local --prior-report prior-error.json "$RJA"
expect "gate local: a relative --prior-report reaches vt-scan" 2 "prior-error.json has status 'error', not ml-recheck-pending"
no_requests && ok "gate local prior: nothing sent" || bad "gate local prior: $(tr '\n' ' ' <"$STATE/requests.log")"
gate_local --prior-report absent.json "$RJA"
expect "gate local: a missing --prior-report -> exit 2" 2 "is not a readable file"
gate_local "$RJA" --prior-report
expect "gate local: --prior-report with no value -> exit 2" 2 "--prior-report needs a value"
scan VT_ML_RECHECK_DEADLINE=1d -- "$CLEAN"
expect "VT_ML_RECHECK_DEADLINE not in seconds -> exit 2" 2 "HARNESS ERROR: VT_ML_RECHECK_DEADLINE"

# 19-pending (#4064): a first-pass analysis that misses its deadline is
# recorded under analysis_pending instead of stopping the scan; every other file
# is judged, and a lookup re-judge decides it later.
AP_ENV=(VT_MIN_INTERVAL=1 VT_POLL_MAX_INTERVAL=1)
AP_T=20
PRIOR_AP="$WORK/prior-ap.json"
APC="$(art ap-clean.js 'console.log("ap clean")')"
APC_SHA="$(sha_of "$APC")"
APQ1="$(art ap-q1.bin 'payload ap queued one')"
APQ1_SHA="$(sha_of "$APQ1")"
APQ2="$(art ap-q2.bin 'payload ap queued two')"
APQ2_SHA="$(sha_of "$APQ2")"
gets_of() { grep -c "^GET /api/v3/files/$1 " "$STATE/requests.log"; }
# (a) Two uploads stay queued beside a clean file.
touch "$STATE/first-never-complete-$APQ1_SHA" "$STATE/first-never-complete-$APQ2_SHA"
scan "${AP_ENV[@]}" "VT_ANALYSIS_TIMEOUT=$AP_T" -- "$APC" "$APQ1" "$APQ2"
# From the first submission to the report: about T when deadlines count from
# each submission, about 2T when each waits its own timeout in turn. Measuring
# from the last submission would pass a serial wait too: it also ends about T
# after the last one. AP_T is large enough that the few seconds between
# submissions stay well inside the AP_T/2 margin on both sides.
AP_ELAPSED="$(jq -r '(.scanned_at | fromdateiso8601) - ([.analysis_pending[].submitted_at | fromdateiso8601] | min)' "$REPORT" 2>/dev/null)"
expect "(a) two queued uploads beside a clean file -> exit 2 naming both" 2 \
  "HARNESS ERROR: analysis did not complete within ${AP_T}s of its submission, or a re-judge found no newer report: $APQ1 ($APQ1_SHA), $APQ2 ($APQ2_SHA)"
[ "$(grep -c '^HARNESS ERROR:' <<<"$OUT")" = 1 ] &&
  jq -e --arg c "$APC_SHA" --arg q1 "$APQ1_SHA" --arg q2 "$APQ2_SHA" --arg p1 "$APQ1" --arg p2 "$APQ2" '
    .status == "analysis-pending" and .ml_recheck_pending == []
    and [.files[].sha256] == [$c] and .files[0].source == "uploaded" and (.files[0].findings | length) == 0
    and [.analysis_pending[] | {path, sha256, source, lookup_analysis_date}]
        == [{path: $p1, sha256: $q1, source: "uploaded", lookup_analysis_date: null},
            {path: $p2, sha256: $q2, source: "uploaded", lookup_analysis_date: null}]
    and all(.analysis_pending[]; (.submitted_at | fromdateiso8601) > 0)' "$REPORT" >/dev/null &&
  ok "(a) both recorded under analysis_pending, neither in files[], the clean file judged" ||
  bad "(a) report $(jq -c '{status, files: [.files[] | {sha256, source}], analysis_pending}' "$REPORT" 2>/dev/null)"
[ "$(gets_of "$APQ1_SHA")" -ge 2 ] && [ "$(gets_of "$APQ2_SHA")" -ge 2 ] &&
  ok "(a) every queued file is polled at least once after its lookup" ||
  bad "(a) polls: $APQ1_SHA $(gets_of "$APQ1_SHA"), $APQ2_SHA $(gets_of "$APQ2_SHA")"
[ "${AP_ELAPSED:-999}" -lt $((AP_T + AP_T / 2)) ] &&
  ok "(a) one timeout waited, not two (${AP_ELAPSED}s after the first submission, VT_ANALYSIS_TIMEOUT=$AP_T)" ||
  bad "(a) the run ended ${AP_ELAPSED}s after the first submission: two timeouts of ${AP_T}s"
# (b) The same beside a finding: the finding wins, the pending files are named.
scan "${AP_ENV[@]}" -- "$APQ1" "$APQ2" "$MAL"
expect "(b) queued uploads beside a malicious file -> exit 1" 1 "engine StubEngineA: malicious Stub.Forced.Detection"
grep -qF "vt-scan: analysis did not complete within 2s of its submission, or a re-judge found no newer report: $APQ1 ($APQ1_SHA), $APQ2 ($APQ2_SHA)" <<<"$OUT" &&
  jq -e '.status == "findings" and (.analysis_pending | length) == 2' "$REPORT" >/dev/null &&
  ok "(b) status findings; the pending files still named and recorded" ||
  bad "(b) out $OUT, report $(jq -c '{status, analysis_pending}' "$REPORT" 2>/dev/null)"
rm -f "$STATE/first-never-complete-$APQ2_SHA"
# (c) The analysis lands later: the re-judge's one lookup judges it clean.
scan "${AP_ENV[@]}" -- "$APQ1"
cp "$REPORT" "$PRIOR_AP"
rm -f "$STATE/first-never-complete-$APQ1_SHA"
KEEP_VT=1 scan "${AP_ENV[@]}" -- --prior-report "$PRIOR_AP" "$APQ1"
expect "(c) re-judge finds a clean report -> exit 0" 0 "every file clean"
! grep -q '^POST' "$STATE/requests.log" &&
  jq -e --arg q "$APQ1_SHA" '.status == "clean" and .analysis_pending == [] and [.files[].sha256] == [$q]
    and .requests_by_class.lookup == 1 and .requests_by_class.upload == 0 and .requests_by_class.reanalysis == 0' \
    "$REPORT" >/dev/null &&
  ok "(c) one lookup, nothing posted, judged as a known file" ||
  bad "(c) requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '{status, requests_by_class, files}' "$REPORT" 2>/dev/null)"
# (d) The analysis lands with a detection: exit 1.
APM="$(art ap-mal.bin 'payload VT-STUB-MALICIOUS ap pending')"
APM_SHA="$(sha_of "$APM")"
touch "$STATE/first-never-complete-$APM_SHA"
scan "${AP_ENV[@]}" -- "$APM"
cp "$REPORT" "$PRIOR_AP"
rm -f "$STATE/first-never-complete-$APM_SHA"
KEEP_VT=1 scan "${AP_ENV[@]}" -- --prior-report "$PRIOR_AP" "$APM"
expect "(d) re-judge finds a detection -> exit 1" 1 "::error::$APM ($APM_SHA): engine StubEngineA: malicious"
! grep -q '^POST' "$STATE/requests.log" && [ "$(report_status)" = "findings" ] &&
  ok "(d) judged by every rule, nothing posted" ||
  bad "(d) requests $(tr '\n' ' ' <"$STATE/requests.log"), status $(report_status)"
# (e) A 404 and a not-newer report: still pending, the records carried, and the
# stub fails any upload or reanalysis of either file.
APQ3="$(art ap-q3.bin 'payload ap queued three')"
APQ3_SHA="$(sha_of "$APQ3")"
APS="$(art ap-seeded.bin 'payload ap seeded known')"
APS_SHA="$(sha_of "$APS")"
seed_reset; seed_ml "$APS" 3600
APS_DATE="$(awk -v s="$APS_SHA" '$1 == s { print $2 }' "$STATE/seed")"
touch "$STATE/first-never-complete-$APQ3_SHA" "$STATE/recheck-never-complete-$APS_SHA"
KEEP_VT=1 scan "${AP_ENV[@]}" VT_REUSE_MAX_AGE=0 -- "$APQ3" "$APS"
cp "$REPORT" "$PRIOR_AP"
expect "(e) a queued upload and a stalled reanalysis -> exit 2" 2 "HARNESS ERROR: analysis did not complete within 2s"
reuploaded "$APS_SHA" && jq -e --arg s "$APS_SHA" --argjson d "$APS_DATE" '.status == "analysis-pending"
  and ([.analysis_pending[] | select(.sha256 == $s)][0]
       | .source == "reanalysed" and (.lookup_analysis_date | fromdateiso8601) == $d)' "$REPORT" >/dev/null &&
  ok "(e) a refresh re-upload with no newer report: analysis-pending, the lookup's date recorded, no POST .../analyse" ||
  bad "(e) report $(jq -c '{status, analysis_pending}' "$REPORT" 2>/dev/null)"
touch "$STATE/no-submit-$APQ3_SHA" "$STATE/no-submit-$APS_SHA"
KEEP_VT=1 scan "${AP_ENV[@]}" VT_REUSE_MAX_AGE=0 -- --prior-report "$PRIOR_AP" "$APQ3" "$APS"
expect "(e) re-judge: a 404 and a not-newer report -> exit 2, analysis-pending" 2 \
  "HARNESS ERROR: analysis did not complete within 2s of its submission, or a re-judge found no newer report: $APQ3 ($APQ3_SHA), $APS ($APS_SHA)"
! grep -q '^POST' "$STATE/requests.log" &&
  grep -qF "still pending $APQ3 ($APQ3_SHA): VirusTotal has no report for it" <<<"$OUT" &&
  grep -qF "still pending $APS ($APS_SHA): its report of" <<<"$OUT" &&
  jq -e --slurpfile p "$PRIOR_AP" '.status == "analysis-pending" and .files == []
    and .analysis_pending == $p[0].analysis_pending
    and .requests_by_class.lookup == 2 and .requests_by_class.poll == 0' "$REPORT" >/dev/null &&
  ok "(e) one lookup each, nothing posted, both records carried unchanged" ||
  bad "(e) requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '{status, requests_by_class, analysis_pending}' "$REPORT" 2>/dev/null)"
# Both analyses land: a newer report for each is judged as a known file, by
# the reuse window, still with nothing posted.
rm -f "$STATE/first-never-complete-$APQ3_SHA" "$STATE/recheck-never-complete-$APS_SHA"
KEEP_VT=1 scan "${AP_ENV[@]}" -- --prior-report "$PRIOR_AP" "$APQ3" "$APS"
expect "(e) re-judge: an upload and a reanalysis both landed -> exit 0" 0 "every file clean"
! grep -q '^POST' "$STATE/requests.log" &&
  jq -e '.status == "clean" and .analysis_pending == [] and (.files | length) == 2
    and all(.files[]; .source == "reused")' "$REPORT" >/dev/null &&
  ok "(e) a reanalysed entry with a newer report is judged, nothing posted" ||
  bad "(e) landed: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '{status, files: [.files[] | {sha256, source}]}' "$REPORT" 2>/dev/null)"
rm -f "$STATE/no-submit-$APQ3_SHA" "$STATE/no-submit-$APS_SHA"
seed_reset
# (f) Every refusal of the prior report comes before the first request.
jq '.status = "error"' "$PRIOR_AP" >"$WORK/prior-ap-error.json"
KEEP_VT=1 scan "${AP_ENV[@]}" -- --prior-report "$WORK/prior-ap-error.json" "$APQ3" "$APS"
expect "(f) a prior report with status error -> exit 2" 2 "has status 'error', not ml-recheck-pending or analysis-pending"
no_requests && ok "(f) status error: nothing sent" || bad "(f) status error: $(tr '\n' ' ' <"$STATE/requests.log")"
jq '.analysis_pending = []' "$PRIOR_AP" >"$WORK/prior-ap-empty.json"
KEEP_VT=1 scan "${AP_ENV[@]}" -- --prior-report "$WORK/prior-ap-empty.json" "$APQ3" "$APS"
expect "(f) no entry in either array -> exit 2" 2 "and no analysis_pending entries to re-judge"
no_requests && ok "(f) empty record: nothing sent" || bad "(f) empty record: $(tr '\n' ' ' <"$STATE/requests.log")"
for shape in '.sha256 = "abc"' '.source = "reused"' '.submitted_at = "soon"' \
  '.source = "uploaded" | .lookup_analysis_date = "2026-01-01T00:00:00Z"'; do
  jq ".analysis_pending[0] |= ($shape)" "$PRIOR_AP" >"$WORK/prior-ap-shape.json"
  KEEP_VT=1 scan "${AP_ENV[@]}" -- --prior-report "$WORK/prior-ap-shape.json" "$APQ3" "$APS"
  expect "(f) an analysis_pending entry with $shape -> exit 2" 2 "has analysis_pending entries not in the shape"
  no_requests && ok "(f) entry $shape: nothing sent" || bad "(f) entry $shape: $(tr '\n' ' ' <"$STATE/requests.log")"
done
KEEP_VT=1 scan "${AP_ENV[@]}" -- --prior-report "$PRIOR_AP" "$APQ3"
expect "(f) a file of the prior analysis_pending missing -> exit 2" 2 "missing [$APS_SHA], extra []"
no_requests && ok "(f) missing file: nothing sent" || bad "(f) missing file: $(tr '\n' ' ' <"$STATE/requests.log")"
jq --arg s "$APS_SHA" '.ml_recheck_pending = [{file: "x", sha256: $s,
    first_submission_date: "2026-01-01T00:00:00Z", due: "2026-01-01T03:00:00Z",
    deadline: "2026-01-02T00:00:00Z", reanalysis_requested_at: "2026-01-01T03:00:00Z",
    first_sight_findings: [], first_sight_at: "2026-01-01T00:00:00Z"}]' "$PRIOR_AP" >"$WORK/prior-ap-both.json"
KEEP_VT=1 scan "${AP_ENV[@]}" -- --prior-report "$WORK/prior-ap-both.json" "$APQ3" "$APS"
expect "(f) a file under both pending arrays -> exit 2" 2 "lists a file under both ml_recheck_pending and analysis_pending"
no_requests && ok "(f) both arrays: nothing sent" || bad "(f) both arrays: $(tr '\n' ' ' <"$STATE/requests.log")"
# A pending analysis beside a stalled first-sight !ml re-check: analysis-pending
# outranks ml-recheck-pending, one HARNESS ERROR names both, both arrays are
# written, and one re-judge decides both.
APB="$(art ap-both-q.bin 'payload ap both queued')"
APB_SHA="$(sha_of "$APB")"
APML="$(art ap-both-ml.bin 'payload VT-STUB-MS-ML-FIRST ap both')"
APML_SHA="$(sha_of "$APML")"
AP_ML_ENV=("${AP_ENV[@]}" VT_ML_RECHECK_DELAY=1 "VT_ML_RECHECK_TIMEOUT=$ML_BATCH_TIMEOUT")
touch "$STATE/first-never-complete-$APB_SHA" "$STATE/recheck-never-complete-$APML_SHA"
scan "${AP_ML_ENV[@]}" -- "$APB" "$APML"
cp "$REPORT" "$PRIOR_AP"
expect "a pending analysis beside a stalled re-check -> exit 2, analysis-pending" 2 \
  "HARNESS ERROR: analysis did not complete within 2s of its submission, or a re-judge found no newer report: $APB ($APB_SHA); re-judge by lookup with --prior-report <this report>, or run a normal scan; first-sight !ml re-check did not complete within ${ML_BATCH_TIMEOUT}s of the last re-check upload: $APML ($APML_SHA)"
[ "$(grep -c '^HARNESS ERROR:' <<<"$OUT")" = 1 ] &&
  jq -e --arg b "$APB_SHA" --arg m "$APML_SHA" '.status == "analysis-pending"
    and [.analysis_pending[].sha256] == [$b] and [.ml_recheck_pending[].sha256] == [$m]' "$REPORT" >/dev/null &&
  ok "analysis-pending over ml-recheck-pending: one line, both arrays written" ||
  bad "combined: out $OUT, report $(jq -c '{status, analysis_pending, ml_recheck_pending}' "$REPORT" 2>/dev/null)"
KEEP_VT=1 scan "${AP_ML_ENV[@]}" VT_ML_RECHECK_DEADLINE=1 -- --prior-report "$PRIOR_AP" "$APB" "$APML"
expect "an expired re-check beside a pending analysis -> exit 2, expired" 2 "HARNESS ERROR: first-sight !ml re-check expired"
! grep -q '^POST' "$STATE/requests.log" &&
  jq -e --arg b "$APB_SHA" '.status == "ml-recheck-expired" and [.analysis_pending[].sha256] == [$b]' "$REPORT" >/dev/null &&
  ok "ml-recheck-expired outranks analysis-pending; the pending record is still carried" ||
  bad "expired beside pending: report $(jq -c '{status, analysis_pending}' "$REPORT" 2>/dev/null)"
rm -f "$STATE/first-never-complete-$APB_SHA" "$STATE/recheck-never-complete-$APML_SHA"
KEEP_VT=1 scan "${AP_ML_ENV[@]}" -- --prior-report "$PRIOR_AP" "$APB" "$APML"
expect "re-judge of both pending kinds -> exit 0" 0 "every file clean"
! grep -q '^POST' "$STATE/requests.log" &&
  jq -e --arg m "$APML_SHA" '.status == "clean" and .analysis_pending == [] and .ml_recheck_pending == []
    and ([.files[] | select(.sha256 == $m)][0].source == "reanalysed-after-ml")' "$REPORT" >/dev/null &&
  ok "one re-judge decides both arrays, nothing posted" ||
  bad "re-judge both: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(jq -c '{status, files}' "$REPORT" 2>/dev/null)"

# 20. The request budget stops the run before it sends past VT_MAX_REQUESTS.
scan VT_MAX_REQUESTS=2 -- "$CLEAN"
expect "request budget reached -> exit 2" 2 "HARNESS ERROR: request budget spent: VT_MAX_REQUESTS=2"
[ "$(wc -l <"$STATE/requests.log" | tr -d ' ')" = "2" ] && [ "$(report_status)" = "error" ] &&
  [ "$(jq -r '.requests' "$REPORT")" = "2" ] &&
  jq -e '.requests_by_class.quota == 1 and .requests_by_class.lookup == 1' "$REPORT" >/dev/null &&
  ok "budget: two requests sent (quota, lookup), report error with requests 2" ||
  bad "budget: requests $(tr '\n' ' ' <"$STATE/requests.log"), report $(cat "$REPORT" 2>/dev/null)"

# 21. Invalid knobs are harness errors before any request.
scan VT_MAX_REQUESTS=0 -- "$CLEAN"
expect "VT_MAX_REQUESTS=0 -> exit 2" 2 "HARNESS ERROR: VT_MAX_REQUESTS"
scan VT_MIN_INTERVAL=10 VT_POLL_MAX_INTERVAL=5 -- "$CLEAN"
expect "VT_POLL_MAX_INTERVAL below VT_MIN_INTERVAL -> exit 2" 2 "HARNESS ERROR: VT_POLL_MAX_INTERVAL"
scan VT_REUSE_MAX_AGE=1d -- "$CLEAN"
expect "VT_REUSE_MAX_AGE not in seconds -> exit 2" 2 "HARNESS ERROR: VT_REUSE_MAX_AGE"
scan VT_REUSE_MAX_AGE_TEXT=2w -- "$CLEAN"
expect "VT_REUSE_MAX_AGE_TEXT not in seconds -> exit 2" 2 "HARNESS ERROR: VT_REUSE_MAX_AGE_TEXT must be"
scan VT_REUSE_MAX_AGE_TEXT=3600 -- "$CLEAN"
expect "VT_REUSE_MAX_AGE_TEXT below VT_REUSE_MAX_AGE -> exit 2" 2 "HARNESS ERROR: VT_REUSE_MAX_AGE_TEXT (3600) is below"
scan VT_MIN_ENGINES=0 -- "$CLEAN"
expect "VT_MIN_ENGINES=0 -> exit 2" 2 "HARNESS ERROR: VT_MIN_ENGINES"

# 22. The stub binds without a reverse-DNS lookup (#2984): with
# socket.getfqdn made to raise, it must still publish a port and answer.
DNS_STATE="$WORK/dns-state"
mkdir -p "$DNS_STATE"
STUB_VT_KEY="$KEY" python3 -I -c "$(printf 'import runpy, socket, sys\ndef no_dns(*a, **k): raise RuntimeError(\"socket.getfqdn called at bind (#2984)\")\nsocket.getfqdn = no_dns\nsys.argv = sys.argv[1:]\nrunpy.run_path(sys.argv[0], run_name=\"__main__\")')" \
  "$FIXTURES/stub-api.py" "$FIXTURES" "$DNS_STATE" 2>"$WORK/dns.err" &
DNS_PID=$!
for _ in $(seq 1 50); do
  [ -s "$DNS_STATE/port" ] && break
  sleep 0.1
done
if [ -s "$DNS_STATE/port" ] &&
  curl -s -o /dev/null "http://127.0.0.1:$(cat "$DNS_STATE/port")/"; then
  ok "stub starts and answers with socket.getfqdn raising"
else
  bad "stub needs socket.getfqdn at bind: $(tail -1 "$WORK/dns.err")"
fi
kill "$DNS_PID" 2>/dev/null
wait "$DNS_PID" 2>/dev/null

# 17. The key never appears in any output or report written above.
if grep -qF "$KEY" "$ALL_OUT"; then
  bad "the API key appears in stdout, stderr or a report"
else
  ok "the API key never appears in stdout, stderr or a report"
fi

echo "$PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
