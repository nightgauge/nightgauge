#!/usr/bin/env bash
#
# vt-scan.sh — submit files to VirusTotal (API v3) and fail on any finding
# (#2946).
#
# WHY THIS EXISTS
#
# v0.8.0 shipped a binary with a 1/63 VirusTotal detection for about eight
# hours. The release path's only pre-publish scan was ClamAV, one engine, and
# the multi-engine check ran by hand after publication against public URLs.
# release-scan-gate.sh runs this script on a DRAFT release's own assets, and
# publishes the release only when this script exits 0.
#
# THE FREE KEY IS ENOUGH
#
# The public API serves GET /files/{sha256}, POST /files, and GET
# /files/upload_url for files over 32 MB, at 4 requests/min and 500/day:
#   https://docs.virustotal.com/reference/public-vs-premium-api
#   https://docs.virustotal.com/reference/file-info
#   https://docs.virustotal.com/reference/files-scan
#   https://docs.virustotal.com/reference/files-upload-url
#
# REFRESH BY RE-UPLOAD (#4213)
#
# A known file whose report is not reused, and a first-sight !ml re-check
# (below), is refreshed by uploading its bytes again (POST /files, through
# upload_url over 32 MB), exactly as an unknown file is uploaded. The scan
# never sends POST /files/{sha256}/analyse. On the v0.8.13 scan VirusTotal
# accepted that reanalysis request for five byte-identical VSIX text files and
# never processed it: each analysis object answered 404 and each file's dates
# stayed unchanged, while uploads in the same run were analysed in minutes.
# Such a refresh keeps the source `reanalysed` (or `reanalysed-after-ml`) and
# the lookup's date, and is judged by the same newer-than-lookup and window
# rules below; only the request differs. requests_by_class keeps its
# `reanalysis` key, which now reads 0: a refresh counts as an upload.
#
# REQUESTS PER FILE
#
# Before anything else, one request reads the key's daily quota (THE DAILY
# QUOTA, below). Every unique file (by sha256) is then looked up: GET
# /files/{sha256}.
#
#   - VirusTotal analysed it within VT_REUSE_MAX_AGE (default 24 hours), and
#     that analysis lists at least VT_MIN_ENGINES engines: its report is judged
#     exactly as a new one would be. 1 request. A release ships the hooks,
#     skill scripts and bundles its RC carried byte for byte, and the RC scan
#     analysed them hours earlier: re-analysing them spent two thirds of every
#     release scan (session 86).
#   - It is a text file, VirusTotal analysed it within VT_REUSE_MAX_AGE_TEXT
#     (default 14 days), that analysis lists at least VT_MIN_ENGINES engines,
#     and it carries no finding by the rules below: its report is judged. 1
#     request. rc.3 spent 63 of its 108 requests re-analysing 21 unchanged,
#     clean hooks and scripts last analysed 37 hours earlier (#3202). A file is
#     text unless its bytes say otherwise: an ELF, Mach-O, PE, zip or gzip
#     header, or a NUL byte in its first 8 KiB, makes it a binary, and so does
#     a .vsix, .zip, .tar.gz, .tgz or .exe name. Binaries, VSIXes and archives
#     keep the 24-hour window: a classifier verdict on them (Microsoft's !ml)
#     moves without a byte changing on our side. A report with a finding is
#     never reused under the long window; it is re-analysed.
#   - VirusTotal knows it, but neither window reuses it: it is re-uploaded
#     for a refresh (REFRESH BY RE-UPLOAD, above). 3 requests: lookup, upload,
#     and at least one poll; 4 over 32 MB.
#   - VirusTotal does not know it (404): it is uploaded. 3 requests, or 4 over
#     32 MB.
#
# Two more (a re-upload and at least one poll; three over 32 MB) for any file,
# uploaded or known, whose report carries only Microsoft !ml findings and
# predates the end of its first-sight window (below). That file is never also
# refreshed in the first pass, so it spends at most one refresh per run.
#
# A submitted file is polled with GET /files/{sha256} until its
# last_analysis_date is later than the one the lookup saw. That one answer
# carries the engine results, the crowdsourced YARA matches and Code insights.
# VirusTotal writes the file's last_analysis_* fields when the analysis
# completes, and a report listing fewer than VT_MIN_ENGINES engines is refused
# as incomplete (exit 2).
#
# A report counts as reanalysed only when its last_analysis_date is later than
# the lookup's AND within the window that applies to the file: 24 hours for a
# binary, VSIX or archive, or for any report with a finding; the long text
# window only for a clean text file. The lookup's own report is never judged as
# the reanalysis, whatever its age. A file poll that shows no newer date is
# followed by GET /analyses/{id}. When that answers `completed` with a date no
# later than the lookup's report (or no date), VirusTotal finished without a
# newer report: on 2026-11-11 such a poll ran to VT_ANALYSIS_TIMEOUT (#3202).
# The scan now stops at once with exit 2, so the step is re-run. A completed
# analysis with a newer date means the file object lags behind it, so the file
# is read up to LAG_FILE_POLLS more times, then the scan stops with exit 2; the
# old report is never judged. A report that moved past the lookup's but sits
# outside its window is not lagging: it is polled to the timeout (#3519).
# `queued` and `in-progress` keep polling; any other status is exit 2.
#
# GET /analyses/{id} can answer 404 for an analysis VirusTotal accepted: on
# rc.11 the upload was accepted, its analysis object 404'd, and the file's
# report later showed a newer date. A 404 there is not fatal. From then on only
# the file object is polled, under the same backoff, until its report is newer
# than the lookup's and inside its window, and that report is judged by the
# same rules as any other. Only VT_ANALYSIS_TIMEOUT ends that poll.
# Nothing is accepted on this path that the file's own report does not show.
#
# AN ANALYSIS THAT MISSES ITS DEADLINE (#4064)
#
# Each submitted file's deadline is VT_ANALYSIS_TIMEOUT after its own
# submission (its upload or refresh re-upload), and it is checked after each
# poll, so every file gets at least one poll. Submissions all happen in the
# first pass, so several slow analyses add one timeout to the run, not one
# each. A file that reaches its deadline without a qualifying report does not
# stop the scan: it is recorded, the remaining files are polled and judged,
# and the report lists it under analysis_pending (path, sha256, source
# uploaded or reanalysed, lookup_analysis_date, null for an upload, and
# submitted_at). It is never in files[] and never counted as clean. Without a
# finding the run ends exit 2, status analysis-pending, with one HARNESS ERROR
# naming every such file; re-judge it by lookup (LOOKUP RE-JUDGE, below).
#
# Every run ends with one line counting its requests by class: the quota read,
# lookups (the first GET of each file), uploads (upload_url and POST /files,
# refreshes included), reanalyses (always 0 since #4213) and polls (every later
# GET). The report carries the same counts as requests_by_class.
#
# THE DAILY QUOTA
#
# The first request reads the key's quota: GET /users/{key}/overall_quotas,
# whose data.api_requests_daily.user holds `used` and `allowed`
# (https://docs.virustotal.com/reference/user-overall-quotas). The key is part
# of that URL, so the URL travels in the curl config on stdin like the key's
# header, and every message names it as /users/<key>/overall_quotas.
#
# The scan's cost is estimated before any lookup, without knowing which files
# VirusTotal already has: per unique file one lookup, one upload (two over 32
# MB) and one poll, plus the quota read itself, capped at VT_MAX_REQUESTS
# because the run never sends more. When fewer requests remain today than that
# estimate, the scan stops with exit 2 naming both numbers, before it spends
# anything else: on the free key's 500/day a second scan otherwise ran out
# partway (#3213). An answer that cannot be read (an HTTP error other than 429,
# a body that is not JSON, no numeric used/allowed) is logged and the scan
# continues. A 429 on it is exit 2: the quota is spent. The report records
# quota_remaining (null when unreadable) and quota_estimate.
#
# This script spaces its own requests to stay under 4/min, backs off between
# polls of one analysis, and stops at VT_MAX_REQUESTS requests per run so one
# slow analysis cannot spend the day's quota. It does not retry a
# 429: with the requests already spaced, a 429 means the daily or monthly quota
# is spent or another client shares the key, and waiting inside one job fixes
# neither. It exits 2, and the release stays a draft for a later re-run.
#
# WHAT COUNTS AS A FINDING (exit 1)
#
#   - one or more engines report the file `malicious` or `suspicious`;
#   - any crowdsourced YARA rule matches, except a rule in YARA_ALLOWLIST,
#     matched by rule name and source. An allowlisted match is recorded under
#     `yara_allowlisted` and named in the summary line, not counted;
#   - a Code insights verdict is present and is not `benign`.
#
# FIRST-SIGHT MICROSOFT !ml FINDINGS (#3398, #3541)
#
# Microsoft's cloud ML engine flags many fresh Go binaries on the first
# analyses VirusTotal runs of them (Trojan:Script/Wacatac.B!ml, .C!ml) and
# clears the same bytes on a later reanalysis: five such binaries, among them
# v0.8.6 Linux 1d07e758c382... and rc.49's two margin builds, were clean when
# reanalysed 1 to 3 hours after first sight (#3192). rc.34 re-checked three
# Linux binaries about 65 minutes after first sight and one still read
# Trojan:Script/Wacatac.C!ml (#3541). So VT_ML_RECHECK_DELAY defaults to 10800
# seconds, the longest measured gap before such a label cleared, and it is
# counted from VirusTotal's first_submission_date for the file, not from this
# run.
#
# A report is PENDING when its only findings are named Microsoft results ending
# in !ml, with no YARA match, no non-benign Code insights verdict and no
# unnamed engine count, and its last_analysis_date is earlier than
# first_submission_date + VT_ML_RECHECK_DELAY (the file's due time). That is
# decided from VirusTotal's own dates, whether this run uploaded the file or
# VirusTotal already knew it (lookup 200), so a re-run behaves like the first
# run. A known file is tested before it is reused or refreshed in the first
# pass; a report this run's first-pass refresh produced is judged, never
# deferred. A pending report is not judged. After the poll pass the scan sleeps
# once, until the latest due time among the pending files, then re-uploads
# every one of them (POST /files, counted as an upload: REFRESH BY RE-UPLOAD)
# before it polls any. The re-checks share one deadline, VT_ML_RECHECK_TIMEOUT
# after the last re-check upload; each report that arrives is judged by
# every rule above (#3519). A finding that persists in any of them is exit 1.
# Otherwise a re-check that did not complete by the deadline is exit 2, one
# HARNESS ERROR naming every such file, and the report's status is
# ml-recheck-pending; no finding is waived and nothing incomplete passes. The
# report's ml_recheck_pending lists each such file with its path, sha256,
# first_submission_date, due time, deadline, first-sight findings and the time
# its re-check upload was sent (#3803).
#
# LOOKUP RE-JUDGE (--prior-report, #3803)
#
# A re-run of the scan above would find the same first-sight report, sleep,
# re-upload it and wait the same bounded time, so it could fail the
# same way forever. Given the failed attempt's report (--prior-report FILE,
# status ml-recheck-pending or analysis-pending), the scan first checks, before
# any request, that the report lists at least one entry across
# ml_recheck_pending and analysis_pending, that no file is listed under both,
# and that the sha256 set of its files equals the set that report covers
# (files[] plus both arrays); any difference is exit 2 naming the missing and
# extra hashes. Any other status is refused.
#
# A file listed in analysis_pending (#4064) is looked up once. When VirusTotal
# has no report for it (404), or its last_analysis_date is not later than the
# recorded lookup_analysis_date, it is still pending: nothing is uploaded or
# reanalysed for it, its record is carried into the new report unchanged, and
# without a finding the run ends exit 2, status analysis-pending. When a
# re-judge stays pending, a normal scan is the recourse. Otherwise the file
# takes the unchanged path of a known file below: VT_MIN_ENGINES, the
# first-sight !ml rule, the reuse windows, findings, YARA and Code insights.
#
# A file listed in ml_recheck_pending is looked up once and never
# re-uploaded: its re-check was already requested. Its lookup must carry the
# recorded first_submission_date.
#   - The report is dated at or after the recorded due time: it is judged by
#     every rule above, whatever its age; a standing !ml label is exit 1.
#   - It is older, and now is no later than first_submission_date +
#     VT_ML_RECHECK_DEADLINE (default 86400): exit 2, status
#     ml-recheck-pending, naming the file and that deadline. Re-judge again
#     later against the same prior report.
#   - It is older and that deadline has passed: exit 2, status
#     ml-recheck-expired. The build is not released.
# Every other file, a pending one not listed included, takes the normal path.
# No flag or variable yields exit 0 without a judged report for every file.
#
# A Microsoft !ml-only report dated at or after its due time is not deferred:
# the window in which such labels were measured to clear has passed. It takes
# the usual path, so a report fresh enough to reuse is judged at once (exit 1)
# with no refresh, and an older one gets the first-pass refresh re-upload and
# is judged on that. A would-be pending report whose file object has no numeric
# first_submission_date, or one later than its last analysis, is exit 2 naming
# the file: its window cannot be placed, and the gate fails closed. There is never a second re-check. Any
# other finding, and a Microsoft !ml finding beside any other, are judged at
# once, as before. The report's judged_on_reanalysis lists each re-checked file
# with its first-sight findings and dates, its source is reanalysed-after-ml,
# and the closing summary names it.
#
# VirusTotal does not produce Code insights for every file type (ELF binaries
# among them). An absent field is recorded as "not-produced" and is not a
# verdict. A field present in a shape this script does not know is exit 2.
#
# WHAT IS A HARNESS ERROR (exit 2)
#
# Anything other than a parsed, complete answer: no key, a malformed key, no
# files, an unreadable file, an HTTP error or timeout, a 429, an answer about a
# different file, or a body that does not parse. Each prints one `HARNESS
# ERROR:` line and stops the scan. The gate fails closed. An analysis that does
# not complete in time stops nothing: it ends the run exit 2, status
# analysis-pending, after every other file is judged (above).
#
# THE KEY
#
# VT_API_KEY is read from the environment and handed to curl as a config on
# stdin (`curl -K -`), so it never appears on a command line, in `ps`, in
# `set -x` output or in this script's messages and report.
#
# Usage:
#   VT_API_KEY=... scripts/vt-scan.sh --report <out.json> [--api-base URL]
#     [--prior-report <earlier report.json>] FILE...
#
# UPLOAD ORIGINS
#
# A file over 32 MB is posted to the URL GET /files/upload_url returns. The key
# goes with it, so that URL must be on the API's own origin or on
# https://bigfiles.virustotal.com; any other URL is a HARNESS ERROR before the
# key is sent.
#
# Environment (all optional except VT_API_KEY):
#   VT_API_BASE            API root. Default https://www.virustotal.com/api/v3.
#                          Overridden only by the offline test suites.
#   VT_MIN_INTERVAL        Seconds between requests. Default 15 (4/min).
#   VT_ANALYSIS_TIMEOUT    Seconds after a file's submission in the first pass
#                          within which its analysis must arrive. Default 1800.
#   VT_HTTP_TIMEOUT        Seconds per HTTP request. Default 600.
#   VT_POLL_MAX_INTERVAL   Longest wait between polls of one analysis. The
#                          first wait is VT_MIN_INTERVAL and each later one
#                          doubles, up to this. Default 300.
#   VT_MAX_REQUESTS        Most API requests one run may send. Reaching it is a
#                          HARNESS ERROR, not a retry. Default 150.
#   VT_REUSE_MAX_AGE       Seconds within which VirusTotal's last analysis of a
#                          file is judged instead of re-analysed. Default 86400.
#                          0 re-analyses every file, whatever its kind.
#   VT_REUSE_MAX_AGE_TEXT  The same for a text file whose last analysis carries
#                          no finding. Default 1209600 (14 days). 0 turns the
#                          long window off; otherwise at least VT_REUSE_MAX_AGE.
#   VT_MIN_ENGINES         Fewest engines a judged report may list. Default 40.
#   VT_ML_RECHECK_DELAY    Seconds after a file's first_submission_date before
#                          its first-sight Microsoft !ml findings are
#                          re-checked. Default 10800, the longest measured gap
#                          before such a finding cleared.
#   VT_ML_RECHECK_TIMEOUT  Seconds after the last re-check upload
#                          within which every re-checked file's report must
#                          arrive. Default 3600.
#   VT_ML_RECHECK_DEADLINE Seconds after a file's first_submission_date within
#                          which a lookup re-judge (--prior-report) may still
#                          find its re-check pending. Past it the file has
#                          expired (exit 2). Default 86400.
#
# Exit: 0 every file clean; 1 any finding; 2 HARNESS ERROR.
# Report status: clean, findings, error, analysis-pending or
# ml-recheck-pending (exit 2; re-judge by lookup with --prior-report), or
# ml-recheck-expired (exit 2; final). Precedence: findings, ml-recheck-expired,
# analysis-pending, ml-recheck-pending; exit 0 needs a judged report per file.
#
# Portable to the macOS runner's bash 3.2: no associative arrays, no mapfile.
set -uo pipefail

REPORT=""
API_BASE="${VT_API_BASE:-https://www.virustotal.com/api/v3}"
MIN_INTERVAL="${VT_MIN_INTERVAL:-15}"
ANALYSIS_TIMEOUT="${VT_ANALYSIS_TIMEOUT:-1800}"
HTTP_TIMEOUT="${VT_HTTP_TIMEOUT:-600}"
POLL_MAX_INTERVAL="${VT_POLL_MAX_INTERVAL:-300}"
MAX_REQUESTS="${VT_MAX_REQUESTS:-150}"
REUSE_MAX_AGE="${VT_REUSE_MAX_AGE:-86400}"
REUSE_MAX_AGE_TEXT="${VT_REUSE_MAX_AGE_TEXT:-1209600}"
MIN_ENGINES="${VT_MIN_ENGINES:-40}"
ML_RECHECK_DELAY="${VT_ML_RECHECK_DELAY:-10800}"
ML_RECHECK_TIMEOUT="${VT_ML_RECHECK_TIMEOUT:-3600}"
ML_RECHECK_DEADLINE="${VT_ML_RECHECK_DEADLINE:-86400}"
PRIOR_REPORT=""
LARGE_FILE_BYTES=33554432 # 32 MB: above this, POST /files refuses the upload.
# VirusTotal answers GET /files/upload_url with a URL on this host. It is the
# only origin besides the API's own that may receive the key.
VT_UPLOAD_ORIGIN="https://bigfiles.virustotal.com"
# Crowdsourced YARA rules that are recorded but never count as a finding, as
# "rule_name|source", matched exactly. Owner decision (#3019): InQuest's
# Windows_API_Function rule matches every Go binary (os.ReadFile, os.WriteFile)
# and describes itself as "not an indication of malicious behavior". It is no
# engine verdict and is never hidden: each report records it under
# yara_allowlisted and the summary line names it. The owner kept it alongside
# the rule that a finding is never allowlisted (#3106; docs/RELEASE_BINARIES.md).
# Adding an entry here is an owner decision, never a session's.
YARA_ALLOWLIST=("Windows_API_Function|https://github.com/InQuest/yara-rules-vt")
FILES=()

WORK=""
REPORT_STATUS="error"
REPORT_ERROR=""
# The status harness() records: error, analysis-pending, or
# ml-recheck-pending/-expired.
HARNESS_STATUS="error"
ENTRIES="[]"
REQUESTS=0 # API requests sent this run, failed ones included: each spends quota.
# The same requests by class. Each caller names the class of its next request
# in REQ_CLASS; vt_request counts it and clears it, so the four always sum to
# REQUESTS.
REQ_LOOKUP=0
REQ_UPLOAD=0
REQ_REANALYSIS=0
REQ_POLL=0
REQ_QUOTA=0
REQ_CLASS=""
QUOTA_REMAINING="" # requests left today, as VirusTotal reported; empty when unread
QUOTA_ESTIMATE=""  # requests this run may send, quota read included

print_summary() {
  echo "vt-scan: $REQUESTS requests (quota $REQ_QUOTA, lookups $REQ_LOOKUP, uploads $REQ_UPLOAD, reanalyses $REQ_REANALYSIS, polls $REQ_POLL)"
}

# print_reanalysis_notes — one line per file judged on the re-check of a
# first-sight Microsoft !ml finding, so no such file passes unnamed.
print_reanalysis_notes() {
  jq -r '.[] | select(.source == "reanalysed-after-ml")
    | "vt-scan: judged on a reanalysis after a first-sight Microsoft !ml finding: \(.file) (\(.sha256)): first analysed \(.first_sight.analysed_at) (\(.first_sight.findings | join("; "))), reanalysed \(.analysed_at): \(if (.findings | length) == 0 then "clean" else "\(.findings | length) finding(s)" end)"' \
    <<<"$ENTRIES"
}

# pending_json — the report's ml_recheck_pending: one entry per first-sight
# !ml re-check this run left undecided, from $WORK/ml-pending-out.tsv
# ("sha<TAB>path<TAB>first_submission epoch<TAB>due epoch<TAB>requested epoch
# <TAB>first-sight JSON").
pending_json() {
  if [ -z "$WORK" ] || [ ! -s "$WORK/ml-pending-out.tsv" ]; then
    echo '[]'
    return
  fi
  jq -R -s -c --argjson dl "$ML_RECHECK_DEADLINE" '
    split("\n") | map(select(length > 0) | split("\t")
      | (.[5] | fromjson) as $f
      | {file: .[1], sha256: .[0],
         first_submission_date: (.[2] | tonumber | todate),
         due: (.[3] | tonumber | todate),
         deadline: ((.[2] | tonumber) + $dl | todate),
         reanalysis_requested_at: (.[4] | tonumber | todate),
         first_sight_findings: $f.findings, first_sight_at: $f.analysed_at})' \
    "$WORK/ml-pending-out.tsv"
}

# analysis_pending_json — the report's analysis_pending: one entry per
# first-pass analysis that missed its deadline, or a re-judge found still
# pending, from $WORK/analysis-pending-out.tsv ("sha<TAB>path<TAB>source
# <TAB>lookup adate (0 = none)<TAB>submitted epoch").
analysis_pending_json() {
  if [ -z "$WORK" ] || [ ! -s "$WORK/analysis-pending-out.tsv" ]; then
    echo '[]'
    return
  fi
  jq -R -s -c '
    split("\n") | map(select(length > 0) | split("\t")
      | {path: .[1], sha256: .[0], source: .[2],
         lookup_analysis_date: (if .[2] == "uploaded" or .[3] == "0" then null
                                else .[3] | tonumber | todate end),
         submitted_at: (.[4] | tonumber | todate)})' \
    "$WORK/analysis-pending-out.tsv"
}

write_report() {
  [ -n "$REPORT" ] || return 0
  local pending apending
  # A record that cannot be written leaves nothing to re-judge: say so in the
  # report instead of writing an empty list under ml-recheck-pending.
  if ! pending="$(pending_json)"; then
    pending='[]'
    REPORT_STATUS="error"
    REPORT_ERROR="${REPORT_ERROR:+$REPORT_ERROR; }could not write ml_recheck_pending"
  fi
  if ! apending="$(analysis_pending_json)"; then
    apending='[]'
    REPORT_STATUS="error"
    REPORT_ERROR="${REPORT_ERROR:+$REPORT_ERROR; }could not write analysis_pending"
  fi
  jq -n \
    --argjson pending "$pending" \
    --argjson apending "$apending" \
    --arg prior "$PRIOR_REPORT" \
    --arg status "$REPORT_STATUS" \
    --arg error "$REPORT_ERROR" \
    --arg api "$API_BASE" \
    --arg at "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    --argjson files "$ENTRIES" \
    --argjson requests "$REQUESTS" \
    --argjson reuse "$REUSE_MAX_AGE" \
    --argjson reuse_text "$REUSE_MAX_AGE_TEXT" \
    --argjson lookup "$REQ_LOOKUP" --argjson upload "$REQ_UPLOAD" \
    --argjson reanalysis "$REQ_REANALYSIS" --argjson poll "$REQ_POLL" \
    --argjson quota "$REQ_QUOTA" \
    --argjson remaining "${QUOTA_REMAINING:-null}" --argjson estimate "${QUOTA_ESTIMATE:-null}" \
    '{tool: "vt-scan.sh", api: $api, scanned_at: $at, status: $status,
      error: (if $error == "" then null else $error end), requests: $requests,
      requests_by_class: {quota: $quota, lookup: $lookup, upload: $upload, reanalysis: $reanalysis, poll: $poll},
      quota_remaining: $remaining, quota_estimate: $estimate,
      reuse_max_age: $reuse, reuse_max_age_text: $reuse_text,
      prior_report: (if $prior == "" then null else $prior end),
      ml_recheck_pending: $pending,
      analysis_pending: $apending,
      judged_on_reanalysis: [$files[] | select(.source == "reanalysed-after-ml")
        | {file, sha256, first_sight_findings: .first_sight.findings,
           first_sight_at: .first_sight.analysed_at, reanalysed_at: .analysed_at}],
      sources: ($files | group_by(.source) | map({key: .[0].source, value: length}) | from_entries),
      files: $files}' \
    >"$REPORT" 2>/dev/null || echo "WARNING: could not write $REPORT" >&2
}

cleanup() {
  [ -n "$WORK" ] && rm -rf "$WORK"
  return 0
}
trap cleanup EXIT

harness() {
  REPORT_STATUS="$HARNESS_STATUS"
  REPORT_ERROR="$*"
  echo "HARNESS ERROR: $*" >&2
  write_report
  # stderr: harness can run inside a command substitution, whose stdout is
  # captured, and the summary must still reach the log.
  print_summary >&2
  exit 2
}

need_value() { [ "$2" -ge 2 ] || harness "$1 needs a value"; }

while [ $# -gt 0 ]; do
  case "$1" in
  --report) need_value "$1" $#; REPORT="$2"; shift 2 ;;
  --api-base) need_value "$1" $#; API_BASE="$2"; shift 2 ;;
  --prior-report) need_value "$1" $#; PRIOR_REPORT="$2"; shift 2 ;;
  -h | --help) sed -n '2,/^set -uo/p' "$0" | sed -e '$d' -e 's/^# \{0,1\}//'; exit 0 ;;
  --) shift; while [ $# -gt 0 ]; do FILES+=("$1"); shift; done ;;
  -*) harness "unknown option '$1'" ;;
  *) FILES+=("$1"); shift ;;
  esac
done

command -v jq >/dev/null 2>&1 || harness "jq is required"
command -v curl >/dev/null 2>&1 || harness "curl is required"
[ -n "$REPORT" ] || harness "--report is required"

for n in "MIN_INTERVAL:$MIN_INTERVAL" "ANALYSIS_TIMEOUT:$ANALYSIS_TIMEOUT" "HTTP_TIMEOUT:$HTTP_TIMEOUT" \
  "POLL_MAX_INTERVAL:$POLL_MAX_INTERVAL"; do
  [[ "${n#*:}" =~ ^[0-9]{1,6}$ ]] || harness "VT_${n%%:*} must be a whole number of seconds"
done
[[ "$MAX_REQUESTS" =~ ^[0-9]{1,6}$ ]] && [ "$MAX_REQUESTS" -gt 0 ] ||
  harness "VT_MAX_REQUESTS must be a whole number above 0"
[[ "$REUSE_MAX_AGE" =~ ^[0-9]{1,7}$ ]] || harness "VT_REUSE_MAX_AGE must be a whole number of seconds"
[[ "$REUSE_MAX_AGE_TEXT" =~ ^[0-9]{1,8}$ ]] || harness "VT_REUSE_MAX_AGE_TEXT must be a whole number of seconds"
[ "$REUSE_MAX_AGE_TEXT" -eq 0 ] || [ "$REUSE_MAX_AGE_TEXT" -ge "$REUSE_MAX_AGE" ] ||
  harness "VT_REUSE_MAX_AGE_TEXT ($REUSE_MAX_AGE_TEXT) is below VT_REUSE_MAX_AGE ($REUSE_MAX_AGE); set it to 0 to turn the text window off"
[[ "$ML_RECHECK_DELAY" =~ ^[0-9]{1,6}$ ]] || harness "VT_ML_RECHECK_DELAY must be a whole number of seconds"
[[ "$ML_RECHECK_TIMEOUT" =~ ^[0-9]{1,6}$ ]] || harness "VT_ML_RECHECK_TIMEOUT must be a whole number of seconds"
[[ "$ML_RECHECK_DEADLINE" =~ ^[0-9]{1,6}$ ]] || harness "VT_ML_RECHECK_DEADLINE must be a whole number of seconds"
[[ "$MIN_ENGINES" =~ ^[0-9]{1,3}$ ]] && [ "$MIN_ENGINES" -gt 0 ] ||
  harness "VT_MIN_ENGINES must be a whole number above 0"
# A cap below the floor would poll faster than the 4/min spacing allows.
[ "$POLL_MAX_INTERVAL" -ge "$MIN_INTERVAL" ] ||
  harness "VT_POLL_MAX_INTERVAL ($POLL_MAX_INTERVAL) is below VT_MIN_INTERVAL ($MIN_INTERVAL)"
[[ "$API_BASE" =~ ^https?://[^/]+(/.*)?$ ]] || harness "API base is not an http(s) URL"
# The quota URL is written into a curl config: a quote, backslash or space in
# the base would change that config.
case "$API_BASE" in *\"* | *\\* | *[[:space:]]*) harness "API base holds a quote, backslash or space" ;; esac
API_BASE="${API_BASE%/}"
API_ORIGIN="$(sed -E 's#^(https?://[^/]+).*#\1#' <<<"$API_BASE")"

# The key is never printed, not even in part. Its shape is checked because it
# is written into a curl config: a quote or newline in it would change the config.
[ -n "${VT_API_KEY:-}" ] || harness "VT_API_KEY is not set: no file was scanned, so nothing may publish"
[[ "$VT_API_KEY" =~ ^[A-Za-z0-9]{16,128}$ ]] || harness "VT_API_KEY is malformed (expected 16-128 letters and digits)"

[ "${#FILES[@]}" -gt 0 ] || harness "no files given: a scan of nothing is not a clean scan"

WORK="$(mktemp -d)" || harness "mktemp failed"

sha256_of() { shasum -a 256 "$1" 2>/dev/null | cut -d' ' -f1; }
size_of() { wc -c <"$1" 2>/dev/null | tr -d ' '; }

# --- Requests ---------------------------------------------------------------
LAST_REQUEST=0
# Seconds the next request waits after the previous one. The poll loop raises
# it for one request; vt_request resets it to MIN_INTERVAL after each send.
NEXT_GAP="$MIN_INTERVAL"
BODY="$WORK/body.json"

# vt_request METHOD URL [curl args...] — body lands in $BODY and the status in
# HTTP_STATUS. Anything but HTTP 200 is a harness error, except a 404
# NotFoundError while ALLOW_404=1 (a file VirusTotal does not know), and any
# answer but a 429 while SOFT_FAIL=1, which returns 1 with the reason in
# SOFT_WHY (only the quota read sets it). URL_IN_CONFIG=1 sends the URL in the
# curl config on stdin rather than on the command line, for a URL that holds
# the key. The message names the endpoint, never the key.
ALLOW_404=0
SOFT_FAIL=0
SOFT_WHY=""
URL_IN_CONFIG=0
HTTP_STATUS=""
vt_request() {
  local method="$1" url="$2" now wait code where config
  shift 2
  case "$url" in
  "$API_ORIGIN"/*) where="${url#"$API_ORIGIN"}" ;;
  # An upload URL carries a one-time token in its path: report only its origin.
  *) where="$(sed -E 's#^(https?://[^/]+).*#\1#' <<<"$url")" ;;
  esac
  where="${where%%\?*}"
  where="${where//"$VT_API_KEY"/<key>}"
  [ "$REQUESTS" -lt "$MAX_REQUESTS" ] ||
    harness "request budget spent: VT_MAX_REQUESTS=$MAX_REQUESTS reached before $method $where; re-run later or raise it"
  case "$REQ_CLASS" in
  quota) REQ_QUOTA=$((REQ_QUOTA + 1)) ;;
  lookup) REQ_LOOKUP=$((REQ_LOOKUP + 1)) ;;
  upload) REQ_UPLOAD=$((REQ_UPLOAD + 1)) ;;
  reanalysis) REQ_REANALYSIS=$((REQ_REANALYSIS + 1)) ;;
  poll) REQ_POLL=$((REQ_POLL + 1)) ;;
  *) harness "internal: $method $where has no request class" ;;
  esac
  REQ_CLASS=""
  now="$(date +%s)"
  wait=$((LAST_REQUEST + NEXT_GAP - now))
  [ "$wait" -gt 0 ] && sleep "$wait"
  NEXT_GAP="$MIN_INTERVAL"
  REQUESTS=$((REQUESTS + 1))
  LAST_REQUEST="$(date +%s)"
  : >"$BODY"
  config="$(printf 'header = "x-apikey: %s"' "$VT_API_KEY")"
  if [ "$URL_IN_CONFIG" = 1 ]; then
    config="$config"$'\n'"$(printf 'url = "%s"' "$url")"
  else
    set -- "$@" "$url"
  fi
  code="$(printf '%s\n' "$config" |
    curl -K - -sS -X "$method" --max-time "$HTTP_TIMEOUT" \
      -o "$BODY" -w '%{http_code}' "$@" 2>"$WORK/curl.err")"
  local rc=$?
  if [ "$rc" -ne 0 ]; then
    local err
    err="$(head -c 200 "$WORK/curl.err" | tr '\n' ' ')"
    harness "$method $where: curl exit $rc (${err//"$VT_API_KEY"/<key>})"
  fi
  if [ "$code" = "429" ]; then
    harness "$method $where: HTTP 429, the VirusTotal quota is spent (4/min, 500/day on the free key); re-run later"
  fi
  HTTP_STATUS="$code"
  if [ "$code" = "404" ] && [ "$ALLOW_404" = 1 ] &&
    [ "$(jq -r '.error.code // empty' "$BODY" 2>/dev/null)" = "NotFoundError" ]; then
    return 0
  fi
  if [ "$code" != "200" ]; then
    local why
    why="$(jq -r '.error | "\(.code // "?"): \(.message // "")"' "$BODY" 2>/dev/null)"
    why="${why:0:200}"
    if [ "$SOFT_FAIL" = 1 ]; then
      SOFT_WHY="$method $where: HTTP ${code:-none} ${why:-}"
      return 1
    fi
    harness "$method $where: HTTP ${code:-none} ${why:-}"
  fi
  if ! jq -e . "$BODY" >/dev/null 2>&1; then
    if [ "$SOFT_FAIL" = 1 ]; then
      SOFT_WHY="$method $where: the answer is not JSON"
      return 1
    fi
    harness "$method $where: the answer is not JSON"
  fi
}

# kind_of PATH — "binary" or "text", from the bytes first. A file is binary
# when it starts with an ELF, Mach-O (thin or fat), PE, zip (VSIX) or gzip
# header, holds a NUL byte in its first 8 KiB, or is named as an archive or
# executable. Everything else is text. Errors lean to binary, the short window.
kind_of() {
  local head
  case "$1" in *.vsix | *.zip | *.tar.gz | *.tgz | *.exe) echo binary; return ;; esac
  head="$(LC_ALL=C head -c 8 "$1" 2>/dev/null | od -An -tx1 | tr -d ' \n')" || { echo binary; return; }
  case "$head" in
  7f454c46* | feedface* | feedfacf* | cefaedfe* | cffaedfe* | cafebabe* | 4d5a* | 504b0304* | 1f8b*)
    echo binary; return ;;
  esac
  if [ "$(LC_ALL=C head -c 8192 "$1" 2>/dev/null | tr -d '\000' | wc -c | tr -d ' ')" != \
    "$(LC_ALL=C head -c 8192 "$1" 2>/dev/null | wc -c | tr -d ' ')" ]; then
    echo binary
    return
  fi
  echo text
}

# --- Deduplicate by digest ----------------------------------------------------
# Lines of "sha256<TAB>size<TAB>path<TAB>kind"; the first path for a digest is
# scanned, every path is reported.
INDEX="$WORK/index.tsv"
: >"$INDEX"
for f in "${FILES[@]}"; do
  [ -f "$f" ] && [ -r "$f" ] || harness "not a readable file: $f"
  case "$f" in *'"'* | *$'\n'* | *$'\t'* | *';'*) harness "unsupported character in file name: $f" ;; esac
  sha="$(sha256_of "$f")"
  [[ "$sha" =~ ^[0-9a-f]{64}$ ]] || harness "cannot hash $f"
  printf '%s\t%s\t%s\t%s\n' "$sha" "$(size_of "$f")" "$f" "$(kind_of "$f")" >>"$INDEX"
done
UNIQUE="$(cut -f1 "$INDEX" | awk '!seen[$0]++')"
echo "vt-scan: ${#FILES[@]} file(s), $(printf '%s\n' "$UNIQUE" | wc -l | tr -d ' ') unique by sha256"

# --- Lookup re-judge: check the prior report before any request (#3803) ------
# $ML_LISTED holds the prior report's ml_recheck_pending, normalised to epochs:
# [{sha256, first, due, requested, first_sight: {analysed_at, findings}}].
# $AP_LISTED holds its analysis_pending (#4064), normalised the same way:
# [{sha256, source, lookup (0 = none), submitted}].
ML_LISTED="$WORK/ml-listed.json"
AP_LISTED="$WORK/ap-listed.json"
echo '[]' >"$ML_LISTED"
echo '[]' >"$AP_LISTED"
if [ -n "$PRIOR_REPORT" ]; then
  [ -f "$PRIOR_REPORT" ] && [ -r "$PRIOR_REPORT" ] ||
    harness "--prior-report $PRIOR_REPORT is not a readable file"
  jq -e '.tool == "vt-scan.sh"' "$PRIOR_REPORT" >/dev/null 2>&1 ||
    harness "--prior-report $PRIOR_REPORT is not a vt-scan.sh report"
  PRIOR_STATUS="$(jq -r '.status | tostring' "$PRIOR_REPORT")"
  [ "$PRIOR_STATUS" = "ml-recheck-pending" ] || [ "$PRIOR_STATUS" = "analysis-pending" ] ||
    harness "--prior-report $PRIOR_REPORT has status '$PRIOR_STATUS', not ml-recheck-pending or analysis-pending: only a scan whose first-sight !ml re-check or first analysis is pending can be re-judged by lookup; run a normal scan"
  jq -ce '(.ml_recheck_pending // []) as $p
    | if ($p | type) == "array" then . else error("type") end
    | [$p[] | if (.sha256 | type) == "string" and (.sha256 | test("^[0-9a-f]{64}$"))
                 and (.first_sight_findings | type) == "array"
                 and all(.first_sight_findings[]; type == "string")
                 and (.first_sight_at | type) == "string"
              then {sha256, first: (.first_submission_date | fromdateiso8601),
                    due: (.due | fromdateiso8601),
                    requested: (.reanalysis_requested_at | fromdateiso8601),
                    first_sight: {analysed_at: .first_sight_at, findings: .first_sight_findings}}
              else error("entry") end]' "$PRIOR_REPORT" >"$ML_LISTED" 2>/dev/null ||
    harness "--prior-report $PRIOR_REPORT has no ml_recheck_pending entries in the shape vt-scan.sh writes"
  jq -ce '(.analysis_pending // []) as $a
    | if ($a | type) == "array" then . else error("type") end
    | [$a[] | if (.sha256 | type) == "string" and (.sha256 | test("^[0-9a-f]{64}$"))
                 and ((.source == "uploaded" and .lookup_analysis_date == null)
                      or (.source == "reanalysed"
                          and (.lookup_analysis_date == null or (.lookup_analysis_date | type) == "string")))
                 and (.submitted_at | type) == "string"
              then {sha256, source,
                    lookup: (if .lookup_analysis_date == null then 0
                             else .lookup_analysis_date | fromdateiso8601 end),
                    submitted: (.submitted_at | fromdateiso8601)}
              else error("entry") end]' "$PRIOR_REPORT" >"$AP_LISTED" 2>/dev/null ||
    harness "--prior-report $PRIOR_REPORT has analysis_pending entries not in the shape vt-scan.sh writes"
  [ "$(jq -s '(.[0] | length) + (.[1] | length)' "$ML_LISTED" "$AP_LISTED")" -gt 0 ] ||
    harness "--prior-report $PRIOR_REPORT has no ml_recheck_pending entries and no analysis_pending entries to re-judge; run a normal scan"
  [ "$(jq -s '[.[0][].sha256] - ([.[0][].sha256] - [.[1][].sha256]) | length' "$ML_LISTED" "$AP_LISTED")" -eq 0 ] ||
    harness "--prior-report $PRIOR_REPORT lists a file under both ml_recheck_pending and analysis_pending"
  PRIOR_SET="$(jq -r '[(.files // [])[].sha256, (.ml_recheck_pending // [])[].sha256,
      (.analysis_pending // [])[].sha256] | unique | .[]' "$PRIOR_REPORT" 2>/dev/null)" ||
    harness "--prior-report $PRIOR_REPORT does not list its files' sha256"
  THIS_SET="$(printf '%s\n' "$UNIQUE" | LC_ALL=C sort -u)"
  PRIOR_SET="$(printf '%s\n' "$PRIOR_SET" | LC_ALL=C sort -u)"
  if [ "$THIS_SET" != "$PRIOR_SET" ]; then
    MISSING="$(LC_ALL=C comm -23 <(printf '%s\n' "$PRIOR_SET") <(printf '%s\n' "$THIS_SET") | tr '\n' ' ')"
    EXTRA="$(LC_ALL=C comm -13 <(printf '%s\n' "$PRIOR_SET") <(printf '%s\n' "$THIS_SET") | tr '\n' ' ')"
    harness "these files are not the ones --prior-report $PRIOR_REPORT scanned: missing [${MISSING% }], extra [${EXTRA% }]; nothing was sent to VirusTotal"
  fi
  echo "vt-scan: lookup re-judge of $(jq 'length' "$ML_LISTED") pending first-sight !ml re-check(s) and $(jq 'length' "$AP_LISTED") pending analysis(es) from $PRIOR_REPORT; no new upload is sent for them unless their lookup shows a newer report"
fi
# listed SHA — the prior report's record for SHA, or nothing (return 1).
listed() { jq -ce --arg s "$1" 'first(.[] | select(.sha256 == $s))' "$ML_LISTED" 2>/dev/null; }
# ap_listed SHA — the prior report's analysis_pending record for SHA (#4064).
ap_listed() { jq -ce --arg s "$1" 'first(.[] | select(.sha256 == $s))' "$AP_LISTED" 2>/dev/null; }
# First-pass analyses that missed their deadline, and analysis_pending files a
# re-judge found still pending: "sha<TAB>path<TAB>source<TAB>lookup adate
# <TAB>submitted epoch" (analysis_pending_json).
AP_OUT="$WORK/analysis-pending-out.tsv"
: >"$AP_OUT"
# Undecided re-checks for the report (pending_json), and the lookup re-judge's
# still-pending and expired files: "sha<TAB>path<TAB>adate<TAB>deadline".
ML_PENDING_OUT="$WORK/ml-pending-out.tsv"
ML_EXPIRED="$WORK/ml-expired.tsv"
ML_STILL_PENDING="$WORK/ml-still-pending.tsv"
: >"$ML_PENDING_OUT"
: >"$ML_EXPIRED"
: >"$ML_STILL_PENDING"

# --- 0. Will the scan fit in today's quota? -----------------------------------
# The estimate assumes VirusTotal knows none of the files: one lookup, one
# upload (two over 32 MB) and one poll each, plus RECHECK_REQUESTS per file for
# the first-sight ML re-check (any kind: the !ml findings seen include
# Trojan:Script labels on text files), plus this quota read, capped at
# VT_MAX_REQUESTS because the run never sends more.
# One re-check of a file up to 32 MB is a re-upload plus the polls
# await_report sends at the default backoff (gaps of 15, 30, 60, 120, 240,
# 300 s, so polls at 15, 45, 105, 225, 465 and 765 s) when the re-check
# completes within 15 minutes: six polls. Over 32 MB the first upload and the
# re-check's re-upload each add one GET /files/upload_url, so such a file
# costs 5 + RECHECK_REQUESTS + 1 (#4213).
RECHECK_REQUESTS=7
QUOTA_ESTIMATE="$(awk -F'\t' -v big="$LARGE_FILE_BYTES" -v max="$MAX_REQUESTS" -v rc="$RECHECK_REQUESTS" '
  !seen[$1]++ { n += (($2 > big) ? 5 + rc + 1 : 3 + rc) }
  END { n += 1; print (n < max) ? n : max }' "$INDEX")"
REQ_CLASS=quota
SOFT_FAIL=1
URL_IN_CONFIG=1
quota_ok=1
vt_request GET "$API_BASE/users/$VT_API_KEY/overall_quotas" || quota_ok=0
SOFT_FAIL=0
URL_IN_CONFIG=0
if [ "$quota_ok" = 1 ]; then
  QUOTA_REMAINING="$(jq -r '.data.api_requests_daily.user as $u
    | if ($u.used | type) == "number" and ($u.allowed | type) == "number"
      then [($u.allowed - $u.used | floor), 0] | max else empty end' "$BODY" 2>/dev/null)"
  [ -n "$QUOTA_REMAINING" ] ||
    SOFT_WHY="GET ${API_BASE#"$API_ORIGIN"}/users/<key>/overall_quotas: no numeric data.api_requests_daily.user.used and .allowed"
fi
if [ -z "$QUOTA_REMAINING" ]; then
  echo "vt-scan: quota unreadable (${SOFT_WHY:0:200}); continuing"
elif [ "$QUOTA_REMAINING" -lt "$QUOTA_ESTIMATE" ]; then
  harness "daily quota too small: VirusTotal reports $QUOTA_REMAINING requests left today, this scan may need $QUOTA_ESTIMATE; re-run after the quota resets (00:00 UTC)"
else
  echo "vt-scan: daily quota: $QUOTA_REMAINING requests left today, this scan may need $QUOTA_ESTIMATE"
fi

# vt_file SHA CLASS — GET /files/{sha256}, counted as CLASS (lookup or poll);
# a 404 NotFoundError is an answer (HTTP_STATUS=404), not an error.
vt_file() {
  ALLOW_404=1
  REQ_CLASS="$2"
  vt_request GET "$API_BASE/files/$1"
  ALLOW_404=0
}

# file_facts SHA PATH — from the file object in $BODY, after checking it names
# SHA, prints "<last_analysis_date or 0><TAB><engines listed>".
file_facts() {
  local id
  id="$(jq -r '.data.id // empty' "$BODY")"
  [ "$id" = "$1" ] || harness "file object describes ${id:-no file}, not $2 ($1)"
  jq -r '.data.attributes as $a
    | [(if ($a.last_analysis_date | type) == "number" then $a.last_analysis_date | floor else 0 end),
       (if ($a.last_analysis_results | type) == "object" then $a.last_analysis_results | length else 0 end)]
    | @tsv' "$BODY"
}

utc() { date -u -r "$1" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -d "@$1" +%Y-%m-%dT%H:%M:%SZ; }

# expect_analysis WHAT — the analysis id in $BODY, in ANALYSIS_ID.
ANALYSIS_ID=""
expect_analysis() {
  ANALYSIS_ID="$(jq -r 'if .data.type == "analysis" and (.data.id | type) == "string" then .data.id else empty end' "$BODY")"
  [[ "$ANALYSIS_ID" =~ ^[A-Za-z0-9=_:+/-]+$ ]] || harness "$1 returned no analysis id"
}

# upload PATH SIZE — POST the bytes; over 32 MB through upload_url.
upload() {
  local path="$1" size="$2" target="$API_BASE/files"
  if [ "$size" -gt "$LARGE_FILE_BYTES" ]; then
    REQ_CLASS=upload
    vt_request GET "$API_BASE/files/upload_url"
    target="$(jq -r 'if (.data | type) == "string" then .data else empty end' "$BODY")"
    # The key goes to this URL, so it must be the API's own host or
    # VirusTotal's large-file upload host. The trailing / refuses lookalikes.
    case "$target" in
    "$API_ORIGIN"/* | "$VT_UPLOAD_ORIGIN"/*) ;;
    *) harness "upload_url for $path is not on $API_ORIGIN or $VT_UPLOAD_ORIGIN" ;;
    esac
  fi
  REQ_CLASS=upload
  vt_request POST "$target" -F "file=@\"$path\""
  expect_analysis "POST /files for $path"
}

# ML_ONLY — jq predicate over a verdict_of entry: every finding is a named
# Microsoft engine result ending in !ml, with no YARA match, no non-benign Code
# insights verdict and no unnamed engine count. Such a report waits for one
# re-check only while it predates the file's due time (ml_defer).
ML_ONLY='(.findings | length) > 0
  and (.findings | length) == (.engines | length)
  and (.malicious + .suspicious) == (.engines | length)
  and (.yara | length) == 0
  and all(.engines[]; .engine == "Microsoft" and ((.result // "") | endswith("!ml")))'
# Lines of "sha256<TAB>last_analysis_date<TAB>due epoch<TAB>first-sight JSON
# <TAB>first_submission_date".
ML_PENDING="$WORK/ml-pending.tsv"
: >"$ML_PENDING"

ALLOW_JSON="$(printf '%s\n' "${YARA_ALLOWLIST[@]}" | jq -R . | jq -sc .)"
FINDINGS=0

# verdict_of SHA SOURCE — the report entry for the file object in $BODY: its
# last analysis's engines, its crowdsourced YARA matches and its Code insights,
# with .findings listing every one that counts. Prints the entry and records
# nothing, so the reuse decision can ask whether a report is clean by the same
# rules that judge it. A report in an unknown shape is exit 2.
verdict_of() {
  local sha="$1" source="$2" path paths_json size verdict facts adate engines
  path="$(awk -F'\t' -v s="$sha" '$1 == s { print $3; exit }' "$INDEX")"
  paths_json="$(awk -F'\t' -v s="$sha" '$1 == s { print $3 }' "$INDEX" | jq -R . | jq -sc .)"
  size="$(awk -F'\t' -v s="$sha" '$1 == s { print $2; exit }' "$INDEX")"
  facts="$(file_facts "$sha" "$path")" || exit 2
  adate="${facts%%$'\t'*}"
  engines="${facts##*$'\t'}"
  [ "$engines" -ge "$MIN_ENGINES" ] ||
    harness "report for $path ($sha) lists $engines engine(s), fewer than VT_MIN_ENGINES=$MIN_ENGINES: it is incomplete"
  verdict="$(jq -ce '
    .data.attributes as $a
    | if ($a.last_analysis_stats.malicious | type) == "number"
         and ($a.last_analysis_stats.suspicious | type) == "number"
         and ($a.last_analysis_results | type) == "object"
      then . else error("analysis") end
    | ($a.crowdsourced_yara_results // []) as $y
    | if ($y | type) != "array" or ($y | any(.[]; (.rule_name | type) != "string"))
      then error("yara") else . end
    | ($a.crowdsourced_ai_results) as $ai
    | (if $ai == null or $ai == [] then "not-produced"
       elif ($ai | type) == "array" and ($ai | all(.[]; (.verdict | type) == "string"))
       then [$ai[] | {source: (.source // "Code Insight"), verdict: .verdict}]
       else error("ai") end) as $ci
    | {malicious: $a.last_analysis_stats.malicious, suspicious: $a.last_analysis_stats.suspicious,
       engines: [$a.last_analysis_results | to_entries[]
                 | select(.value.category == "malicious" or .value.category == "suspicious")
                 | {engine: (.value.engine_name // .key), category: .value.category,
                    result: .value.result}],
       yara: [$y[] | {rule_name, ruleset_name: (.ruleset_name // null), source: (.source // null)}],
       code_insights: $ci}' "$BODY" 2>/dev/null)" ||
    harness "file object for $path ($sha) has its analysis, YARA or Code insights results in an unknown shape"

  jq -cn --argjson allow "$ALLOW_JSON" \
    --arg file "$path" --arg sha "$sha" --argjson size "$size" --argjson files "$paths_json" \
    --arg source "$source" --arg at "$(utc "$adate")" --argjson adate "$adate" --argjson total "$engines" \
    --argjson v "$verdict" '
    {file: $file, files: $files, sha256: $sha, size: $size,
     source: $source, analysed_at: $at, analysed_epoch: $adate, engines_total: $total,
     malicious: $v.malicious, suspicious: $v.suspicious, engines: $v.engines,
     yara: [$v.yara[] | select(("\(.rule_name)|\(.source)" | IN($allow[])) | not)],
     yara_allowlisted: [$v.yara[] | select("\(.rule_name)|\(.source)" | IN($allow[]))],
     code_insights: $v.code_insights}
    | .findings = (
        [.engines[] | "engine \(.engine): \(.category) \(.result // "")"]
        + (if (.malicious + .suspicious) > 0 and (.engines | length) == 0
           then ["engines: \(.malicious) malicious, \(.suspicious) suspicious (unnamed)"] else [] end)
        + [.yara[] | "YARA rule \(.rule_name) (\(.ruleset_name // "?"))"]
        + (if (.code_insights | type) == "array"
           then [.code_insights[] | select(.verdict != "benign") | "Code insights (\(.source)): \(.verdict)"]
           else [] end))'
}

# window_of SHA — the reuse window this file's kind gets, as
# "<kind><TAB><seconds>": text files the long one, binaries the short one.
window_of() {
  local kind
  kind="$(awk -F'\t' -v s="$1" '$1 == s { print $4; exit }' "$INDEX")"
  if [ "$kind" = text ] && [ "$REUSE_MAX_AGE" -gt 0 ] && [ "$REUSE_MAX_AGE_TEXT" -gt 0 ]; then
    printf 'text\t%s\n' "$REUSE_MAX_AGE_TEXT"
  else
    printf '%s\t%s\n' "${kind:-binary}" "$REUSE_MAX_AGE"
  fi
}

# reanalysis_window SHA — the oldest a newer report in $BODY may be and still
# count as reanalysed: the long text window only for a clean text file, else
# 24 hours (VT_REUSE_MAX_AGE, or 24 hours when reuse is off).
reanalysis_window() {
  local sha="$1" short="$REUSE_MAX_AGE" win entry
  [ "$short" -gt 0 ] || short=86400
  win="$(window_of "$sha")"
  if [ "${win%%$'\t'*}" = text ] && [ "${win##*$'\t'}" -gt "$short" ]; then
    entry="$(verdict_of "$sha" reanalysed)" || exit 2
    if [ "$(jq -r '.findings | length' <<<"$entry")" -eq 0 ]; then
      printf '%s\n' "${win##*$'\t'}"
      return
    fi
  fi
  printf '%s\n' "$short"
}

# judge SHA SOURCE [APPLIED [EXTRA_JSON]] — judge the file object in $BODY and
# record it. Every source (reused, reanalysed, uploaded) is judged by the same
# rules. APPLIED names the reuse window that let a reused report stand ("short"
# or "long"); EXTRA_JSON is merged into the entry.
judge() {
  local sha="$1" source="$2" applied="${3:-}" extra="${4:-"{}"}" entry n allowed path adate engines win max_age yara_note
  path="$(awk -F'\t' -v s="$sha" '$1 == s { print $3; exit }' "$INDEX")"
  entry="$(verdict_of "$sha" "$source")" || exit 2
  win="$(window_of "$sha")"
  max_age="${win##*$'\t'}"
  [ "$applied" != short ] || max_age="$REUSE_MAX_AGE"
  entry="$(jq -c --arg kind "${win%%$'\t'*}" --arg applied "$applied" --argjson max "$max_age" \
    --argjson extra "$extra" '
    . + {reuse_window: {kind: $kind, applied: (if $applied == "" then null else $applied end),
                        max_age: $max}} + $extra' <<<"$entry")"
  ENTRIES="$(jq -c --argjson e "$entry" '. + [$e | del(.analysed_epoch)]' <<<"$ENTRIES")"
  adate="$(jq -r '.analysed_epoch' <<<"$entry")"
  engines="$(jq -r '.engines_total' <<<"$entry")"

  n="$(jq -r '.findings | length' <<<"$entry")"
  allowed="$(jq -r '[.yara_allowlisted[] | "\(.rule_name) (\(.source))"] | join(", ")' <<<"$entry")"
  if [ "$n" -gt 0 ]; then
    FINDINGS=$((FINDINGS + n))
    jq -r --arg f "$path" --arg s "$sha" '.findings[] | "::error::\($f) (\($s)): \(.)"' <<<"$entry"
    [ -z "$allowed" ] || echo "  $path ($sha): YARA allowlisted: $allowed"
    echo "  $path ($sha): $source report, analysed $(utc "$adate") by $engines engines"
  else
    yara_note="no YARA"
    [ -z "$allowed" ] || yara_note="YARA allowlisted: $allowed"
    echo "  clean $path ($sha): 0 malicious, 0 suspicious, $yara_note, Code insights $(jq -r 'if (.code_insights | type) == "string" then .code_insights else "benign" end' <<<"$entry"); $source report, analysed $(utc "$adate") by $engines engines"
  fi
}

# ml_due SHA PATH ADATE — the epoch at which the file object in $BODY leaves
# its first-sight window: first_submission_date + VT_ML_RECHECK_DELAY. A
# missing or non-numeric first_submission_date is exit 2 naming the file, and
# so is one later than the report's own last_analysis_date ADATE, which no
# VirusTotal file object carries: it would place the one sleep without bound.
ml_due() {
  local sha="$1" path="$2" adate="$3" first
  first="$(jq -r 'if (.data.attributes.first_submission_date | type) == "number"
    then .data.attributes.first_submission_date | floor else empty end' "$BODY")"
  [ -n "$first" ] ||
    harness "report for $path ($sha) has no numeric first_submission_date; its first-sight Microsoft !ml window cannot be placed"
  [ "$first" -le "$adate" ] ||
    harness "report for $path ($sha) has a first_submission_date ($(utc "$first")) later than its last analysis ($(utc "$adate")); its first-sight Microsoft !ml window cannot be placed"
  printf '%s\n' "$((first + ML_RECHECK_DELAY))"
}

# ml_defer SHA SOURCE — when the file object in $BODY carries only Microsoft
# !ml findings (ML_ONLY) and its last_analysis_date is earlier than the file's
# due time (ml_due), list it in $ML_PENDING for the one re-check and return 0.
# Otherwise return 1, and the caller takes the path it took before #3541:
# judge the report, or reuse or reanalyse a known file by its windows. A report
# with no Microsoft !ml result is never read further here, so every other file
# takes exactly the path it took before #3541.
ml_defer() {
  local sha="$1" source="$2" path entry adate due
  jq -e '[.data.attributes.last_analysis_results // {} | objects | .[]
          | select(type == "object" and (.result | type) == "string" and (.result | endswith("!ml")))]
         | length > 0' "$BODY" >/dev/null 2>&1 || return 1
  path="$(awk -F'\t' -v s="$sha" '$1 == s { print $3; exit }' "$INDEX")"
  entry="$(verdict_of "$sha" "$source")" || exit 2
  jq -e "$ML_ONLY" <<<"$entry" >/dev/null || return 1
  adate="$(jq -r '.analysed_epoch' <<<"$entry")"
  due="$(ml_due "$sha" "$path" "$adate")" || exit 2
  if [ "$adate" -ge "$due" ]; then
    echo "  $path ($sha): its Microsoft !ml-only report of $(utc "$adate") is at or after first_submission_date + ${ML_RECHECK_DELAY}s ($(utc "$due")); not deferred for a re-check"
    return 1
  fi
  printf '%s\t%s\t%s\t%s\t%s\n' "$sha" "$adate" "$due" "$(jq -c '{analysed_at, findings}' <<<"$entry")" \
    "$((due - ML_RECHECK_DELAY))" >>"$ML_PENDING"
  echo "  pending $path ($sha): first-sight Microsoft !ml finding(s) ($(jq -r '.findings | join("; ")' <<<"$entry")); re-checked by a re-upload at $(utc "$due")"
  return 0
}

# --- 1. Look up every unique file; judge a fresh report, submit the rest -----
# Submissions are made in this pass, so analyses run while later files are
# looked up. Lines of "sha256<TAB>last_analysis_date before<TAB>source
# <TAB>analysis id<TAB>submission epoch".
SUBMITTED="$WORK/submitted.tsv"
: >"$SUBMITTED"
for sha in $UNIQUE; do
  line="$(awk -F'\t' -v s="$sha" '$1 == s { print; exit }' "$INDEX")"
  size="$(cut -f2 <<<"$line")"
  path="$(cut -f3 <<<"$line")"
  vt_file "$sha" lookup
  # Lookup re-judge (#4064): a file whose first analysis the prior report left
  # pending is decided by this one lookup. With no report newer than the one
  # recorded, its record is carried forward and nothing is submitted for it.
  if aprec="$(ap_listed "$sha")"; then
    a_source="$(jq -r '.source' <<<"$aprec")"
    a_lookup="$(jq -r '.lookup' <<<"$aprec")"
    a_sub="$(jq -r '.submitted' <<<"$aprec")"
    a_now=0
    if [ "$HTTP_STATUS" != "404" ]; then
      facts="$(file_facts "$sha" "$path")" || exit 2
      a_now="${facts%%$'\t'*}"
    fi
    if [ "$HTTP_STATUS" = "404" ] || [ "$a_now" -le "$a_lookup" ]; then
      printf '%s\t%s\t%s\t%s\t%s\n' "$sha" "$path" "$a_source" "$a_lookup" "$a_sub" >>"$AP_OUT"
      if [ "$HTTP_STATUS" = "404" ]; then
        echo "  still pending $path ($sha): VirusTotal has no report for it; nothing is submitted"
      else
        echo "  still pending $path ($sha): its report of $(utc "$a_now") is not newer than the recorded lookup's; nothing is submitted"
      fi
      continue
    fi
    echo "  $path ($sha): its first analysis has landed ($(utc "$a_now")); judged as a known file"
  fi
  if [ "$HTTP_STATUS" = "404" ]; then
    upload "$path" "$size"
    printf '%s\t0\tuploaded\t%s\t%s\n' "$sha" "$ANALYSIS_ID" "$LAST_REQUEST" >>"$SUBMITTED"
    echo "  uploaded $path ($sha): VirusTotal did not know it"
    continue
  fi
  facts="$(file_facts "$sha" "$path")" || exit 2
  adate="${facts%%$'\t'*}"
  engines="${facts##*$'\t'}"
  age=$(($(date +%s) - adate))
  # Lookup re-judge (#3803): a file the prior report left pending is decided
  # by this one lookup. Its re-check was requested then; none is sent now.
  if rec="$(listed "$sha")"; then
    r_first="$(jq -r '.first' <<<"$rec")"
    r_due="$(jq -r '.due' <<<"$rec")"
    r_req="$(jq -r '.requested' <<<"$rec")"
    r_sight="$(jq -c '.first_sight' <<<"$rec")"
    cur_first="$(jq -r 'if (.data.attributes.first_submission_date | type) == "number"
      then .data.attributes.first_submission_date | floor else "none" end' "$BODY")"
    [ "$cur_first" = "$r_first" ] ||
      harness "report for $path ($sha) has first_submission_date $cur_first, not the $r_first the prior report recorded"
    if [ "$adate" -ge "$r_due" ]; then
      judge "$sha" reanalysed-after-ml "" "$(jq -c '{first_sight: .}' <<<"$r_sight")"
      continue
    fi
    r_deadline=$((r_first + ML_RECHECK_DEADLINE))
    printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$sha" "$path" "$r_first" "$r_due" "$r_req" "$r_sight" >>"$ML_PENDING_OUT"
    if [ "$(date +%s)" -le "$r_deadline" ]; then
      printf '%s\t%s\t%s\t%s\n' "$sha" "$path" "$adate" "$r_deadline" >>"$ML_STILL_PENDING"
      echo "  still pending $path ($sha): its report of $(utc "$adate") predates its due time $(utc "$r_due"); deadline $(utc "$r_deadline")"
    else
      printf '%s\t%s\t%s\t%s\n' "$sha" "$path" "$adate" "$r_deadline" >>"$ML_EXPIRED"
      echo "  expired $path ($sha): its report of $(utc "$adate") predates its due time $(utc "$r_due") and its deadline $(utc "$r_deadline") has passed"
    fi
    continue
  fi
  # A known file's first-sight Microsoft !ml report waits for the same one
  # re-check as an upload's (#3541). It is tested before reuse and before any
  # first-pass refresh, so the file spends at most one refresh this run.
  if [ "$adate" -gt 0 ] && [ "$engines" -ge "$MIN_ENGINES" ] && ml_defer "$sha" reused; then
    continue
  fi
  if [ "$REUSE_MAX_AGE" -gt 0 ] && [ "$adate" -gt 0 ] && [ "$age" -le "$REUSE_MAX_AGE" ] &&
    [ "$engines" -ge "$MIN_ENGINES" ]; then
    judge "$sha" reused short
    continue
  fi
  win="$(window_of "$sha")"
  # The long window: a text file whose report is complete and carries no
  # finding. A report with a finding is re-analysed, never reused here.
  if [ "${win%%$'\t'*}" = text ] && [ "$REUSE_MAX_AGE" -gt 0 ] && [ "$REUSE_MAX_AGE_TEXT" -gt 0 ] &&
    [ "$adate" -gt 0 ] && [ "$age" -le "${win##*$'\t'}" ] &&
    [ "$engines" -ge "$MIN_ENGINES" ]; then
    entry="$(verdict_of "$sha" reused)" || exit 2
    if [ "$(jq -r '.findings | length' <<<"$entry")" -eq 0 ]; then
      judge "$sha" reused long
      continue
    fi
    echo "  $path ($sha): its ${age}s-old report carries a finding, so it is re-analysed, not reused"
  fi
  # Refreshed by re-uploading its bytes, never POST /files/{sha}/analyse
  # (#4213, REFRESH BY RE-UPLOAD in the header). Named before the upload, so a
  # failed one reads as a refresh.
  if [ "$adate" -gt 0 ]; then
    echo "  re-uploading $path ($sha) for a refresh: last analysed $(utc "$adate"), ${age}s ago"
  else
    echo "  re-uploading $path ($sha) for a refresh: VirusTotal has no complete analysis of it"
  fi
  upload "$path" "$size"
  printf '%s\t%s\treanalysed\t%s\t%s\n' "$sha" "$adate" "$ANALYSIS_ID" "$LAST_REQUEST" >>"$SUBMITTED"
done

# File reads allowed after a completed, newer analysis before the scan stops.
# A read whose report moved past the lookup's, outside its window, is not counted.
LAG_FILE_POLLS=3

# --- 2. Per submitted file: poll its report until the new analysis lands -----
# The first poll reads the file. If its date has not moved, the analysis object
# is polled alone until it completes (VirusTotal can complete an analysis
# without moving the file's date), then the file again: one request per poll.
# await_report SHA BEFORE SOURCE AID [EXTRA_JSON] — poll SHA until its report
# is newer than BEFORE and inside its window, then judge it as SOURCE. The
# first pass and the first-sight ML re-check share it. An uploaded file whose
# first report is pending (ml_defer) is not judged here: it is listed in
# $ML_PENDING for one re-check (FIRST-SIGHT MICROSOFT !ml FINDINGS).
#
# AWAIT_DEADLINE holds the absolute epoch by which the report must arrive: in
# the first pass the file's own submission + VT_ANALYSIS_TIMEOUT (#4064), in
# the re-check one deadline shared by the batch. Reaching it records
# "sha<TAB>path" in $AWAIT_SINK and returns, so the rest of the files are still
# judged; it never exits. The deadline is checked after each poll, so every
# file gets at least one poll.
AWAIT_DEADLINE=""
AWAIT_SINK=""
await_report() {
  local sha="$1" before="$2" source="$3" aid="$4" extra="${5:-"{}"}"
  local path deadline gap next analysis_newer analysis_gone lag_polls report_outside_window facts pdate status adate
  path="$(awk -F'\t' -v s="$sha" '$1 == s { print $3; exit }' "$INDEX")"
  [ -n "$AWAIT_DEADLINE" ] && [ -n "$AWAIT_SINK" ] ||
    harness "internal: await_report for $path has no deadline or sink"
  deadline="$AWAIT_DEADLINE"
  gap="$MIN_INTERVAL"
  next="file"
  analysis_newer=0
  analysis_gone=0
  lag_polls=0
  while :; do
    # Exponential backoff: MIN, 2*MIN, 4*MIN ... capped at POLL_MAX_INTERVAL.
    NEXT_GAP="$gap"
    if [ "$next" = file ]; then
      echo "  polling analysis of $path after ${gap}s"
      vt_file "$sha" poll
    else
      echo "  polling analysis object of $path after ${gap}s"
      REQ_CLASS=poll
      ALLOW_404=1
      vt_request GET "$API_BASE/analyses/$(jq -rn --arg a "$aid" '$a | @uri')"
      ALLOW_404=0
    fi
    gap=$((gap * 2))
    [ "$gap" -le "$POLL_MAX_INTERVAL" ] || gap="$POLL_MAX_INTERVAL"
    if [ "$next" = file ]; then
      report_outside_window=0
      if [ "$HTTP_STATUS" = "200" ]; then
        facts="$(file_facts "$sha" "$path")" || exit 2
        pdate="${facts%%$'\t'*}"
        if [ "$pdate" -gt "$before" ]; then
          if [ $(($(date +%s) - pdate)) -le "$(reanalysis_window "$sha")" ]; then
            # Only an upload's first report can be deferred here: a report a
            # refresh produced is the one refresh this run spends on it.
            if [ "$source" = uploaded ] && ml_defer "$sha" "$source"; then
              break
            fi
            judge "$sha" "$source" "" "$extra"
            break
          fi
          echo "  $path ($sha): its report dated $(utc "$pdate") is newer than the lookup's but outside its window; still polling"
          report_outside_window=1
        fi
      fi
      if [ "$analysis_gone" = 1 ]; then
        # The analysis object is gone: only the file's own report can decide.
        :
      elif [ "$report_outside_window" = 1 ]; then
        # The report moved past the lookup's but sits outside its window: it is
        # not lagging, so it polls on to the deadline (#3519).
        :
      elif [ "$analysis_newer" = 1 ]; then
        # The analysis completed with a newer date, yet the file has not moved.
        # VirusTotal dates an analysis when it is created, so a folded one looks
        # newer too: read the file a bounded number of times, then stop.
        lag_polls=$((lag_polls + 1))
        [ "$lag_polls" -lt "$LAG_FILE_POLLS" ] ||
          harness "VirusTotal completed the analysis of $path ($sha) but its report stayed at $(utc "$before") after $LAG_FILE_POLLS file reads; that report is not accepted as a reanalysis"
      else
        next="analysis"
      fi
    elif [ "$HTTP_STATUS" = "404" ]; then
      # rc.11 (#3213): the upload was accepted and its analysis object 404'd,
      # yet the file's report later showed a newer date. Poll the file alone.
      echo "  analysis object of $path is gone (404); polling the file report"
      analysis_gone=1
      next="file"
    else
      status="$(jq -r 'if .data.type == "analysis" and (.data.attributes.status | type) == "string"
        then .data.attributes.status else empty end' "$BODY")"
      case "$status" in
      completed)
        # A newer analysis means the file object lags behind it: keep polling
        # the file, never judge the old report. One no newer than the lookup's
        # report (or undated) produced no new report: stop now, never judge it.
        adate="$(jq -r 'if (.data.attributes.date | type) == "number"
          then .data.attributes.date | floor else empty end' "$BODY")"
        if [ -n "$adate" ] && [ "$adate" -gt "$before" ]; then
          analysis_newer=1
          next="file"
        else
          harness "VirusTotal completed the analysis of $path ($sha) without a report newer than the lookup's ($(utc "$before")); that report is not accepted as a reanalysis"
        fi
        ;;
      queued | in-progress) ;;
      *) harness "analysis of $path ($sha) answered status '${status:-none}', not queued, in-progress or completed" ;;
      esac
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      printf '%s\t%s\n' "$sha" "$path" >>"$AWAIT_SINK"
      if [ "$source" = reanalysed-after-ml ]; then
        echo "  re-check of $path ($sha) did not complete by the batch deadline"
      else
        echo "  pending $path ($sha): its analysis did not complete within ${ANALYSIS_TIMEOUT}s of its submission; the other files are still judged"
      fi
      return 0
    fi
  done
}

# AP_MISSED lines: "sha256<TAB>path", each first-pass analysis that missed its
# deadline; its SUBMITTED line completes the analysis_pending record.
AP_MISSED="$WORK/analysis-missed.tsv"
: >"$AP_MISSED"
AWAIT_SINK="$AP_MISSED"
while IFS=$'\t' read -r sha before source aid submitted; do
  AWAIT_DEADLINE=$((submitted + ANALYSIS_TIMEOUT))
  await_report "$sha" "$before" "$source" "$aid"
done <"$SUBMITTED"
AWAIT_DEADLINE=""
AWAIT_SINK=""
# SUBMITTED's columns 3, 2 and 5 become AP_OUT's source, lookup adate and
# submission epoch.
while IFS=$'\t' read -r sha path; do
  awk -F'\t' -v s="$sha" -v p="$path" '$1 == s { printf "%s\t%s\t%s\t%s\t%s\n", s, p, $3, $2, $5; exit }' \
    "$SUBMITTED" >>"$AP_OUT"
done <"$AP_MISSED"

# --- 3. One re-check of each first-sight Microsoft !ml finding ---------------
# One sleep for the whole batch, until the latest due time
# (first_submission_date + VT_ML_RECHECK_DELAY) among the pending files, by
# VirusTotal's dates; none when every due time has passed. Then every pending
# file's bytes are re-uploaded (POST /files, never POST /files/{sha}/analyse:
# #4213) before any re-check is polled, and the polls share one deadline,
# ML_RECHECK_TIMEOUT after the last upload: one slow re-check cannot stop the
# run before the others are requested (#3519).
# Every report that arrives is judged by the full rules. Never a second.
# ML_SUBMITTED lines: "sha256<TAB>last_analysis_date<TAB>first-sight JSON
# <TAB>analysis id<TAB>request epoch<TAB>first_submission_date<TAB>due epoch".
# ML_INCOMPLETE lines: "sha256<TAB>path".
ML_SUBMITTED="$WORK/ml-submitted.tsv"
ML_INCOMPLETE="$WORK/ml-incomplete.tsv"
: >"$ML_SUBMITTED"
: >"$ML_INCOMPLETE"
if [ -s "$ML_PENDING" ]; then
  ML_WAKE="$(awk -F'\t' 'NR == 1 || $3 > m { m = $3 } END { print m }' "$ML_PENDING")"
  ML_WAIT=$((ML_WAKE - $(date +%s)))
  [ "$ML_WAIT" -gt 0 ] || ML_WAIT=0
  echo "vt-scan: $(wc -l <"$ML_PENDING" | tr -d ' ') file(s) with a first-sight Microsoft !ml finding; re-uploading after ${ML_WAIT}s, at $(utc "$ML_WAKE") (the latest first_submission_date + ${ML_RECHECK_DELAY}s)"
  sleep "$ML_WAIT"
  while IFS=$'\t' read -r sha before due first first_sub; do
    path="$(awk -F'\t' -v s="$sha" '$1 == s { print $3; exit }' "$INDEX")"
    size="$(awk -F'\t' -v s="$sha" '$1 == s { print $2; exit }' "$INDEX")"
    echo "  re-uploading $path ($sha): its report of $(utc "$before") carries only Microsoft !ml findings"
    upload "$path" "$size"
    printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$sha" "$before" "$first" "$ANALYSIS_ID" \
      "$LAST_REQUEST" "$first_sub" "$due" >>"$ML_SUBMITTED"
  done <"$ML_PENDING"
  AWAIT_DEADLINE=$(($(date +%s) + ML_RECHECK_TIMEOUT))
  AWAIT_SINK="$ML_INCOMPLETE"
  echo "vt-scan: every re-check re-uploaded; re-checks must complete by $(utc "$AWAIT_DEADLINE") (${ML_RECHECK_TIMEOUT}s)"
  while IFS=$'\t' read -r sha before first aid _req _first_sub _due; do
    await_report "$sha" "$before" reanalysed-after-ml "$aid" "$(jq -c '{first_sight: .}' <<<"$first")"
  done <"$ML_SUBMITTED"
  AWAIT_DEADLINE=""
  AWAIT_SINK=""
fi
# Every re-check that missed the batch deadline is recorded for a lookup
# re-judge (ml_recheck_pending, #3803): ML_SUBMITTED's columns 6, 7, 5 and 3
# become ML_PENDING_OUT's first_submission, due, requested and first-sight.
while IFS=$'\t' read -r sha path; do
  awk -F'\t' -v s="$sha" -v p="$path" '$1 == s { printf "%s\t%s\t%s\t%s\t%s\t%s\n", s, p, $6, $7, $5, $3; exit }' \
    "$ML_SUBMITTED" >>"$ML_PENDING_OUT"
done <"$ML_INCOMPLETE"
# One "path (sha)" per re-check that missed the batch deadline, comma-joined.
ML_INCOMPLETE_LIST="$(awk -F'\t' '{ printf "%s%s (%s)", (NR > 1 ? ", " : ""), $2, $1 }' "$ML_INCOMPLETE")"
ML_INCOMPLETE_MSG="first-sight !ml re-check did not complete within ${ML_RECHECK_TIMEOUT}s of the last re-check upload: $ML_INCOMPLETE_LIST; re-judge by lookup with --prior-report <this report> before first_submission_date + ${ML_RECHECK_DEADLINE}s"
# Lookup re-judge: listed files whose report still predates its due time, and
# those past their deadline, each "path (sha): ..., deadline ...".
ML_STILL_LIST="$(while IFS=$'\t' read -r sha path adate dl; do
  printf '%s (%s): report of %s predates its due time, deadline %s\n' "$path" "$sha" "$(utc "$adate")" "$(utc "$dl")"
done <"$ML_STILL_PENDING" | awk 'NR > 1 { printf ", " } { printf "%s", $0 }')"
ML_EXPIRED_LIST="$(while IFS=$'\t' read -r sha path adate dl; do
  printf '%s (%s): report of %s, deadline %s\n' "$path" "$sha" "$(utc "$adate")" "$(utc "$dl")"
done <"$ML_EXPIRED" | awk 'NR > 1 { printf ", " } { printf "%s", $0 }')"
ML_PENDING_MSG="first-sight !ml re-check still pending: $ML_STILL_LIST; re-judge by lookup again before the deadline"
# The ml-recheck-pending message: the incomplete re-checks, the still-pending
# listed files, or both.
ML_MSG=""
if [ -n "$ML_INCOMPLETE_LIST" ] && [ -n "$ML_STILL_LIST" ]; then
  ML_MSG="$ML_INCOMPLETE_MSG; $ML_PENDING_MSG"
elif [ -n "$ML_INCOMPLETE_LIST" ]; then
  ML_MSG="$ML_INCOMPLETE_MSG"
elif [ -n "$ML_STILL_LIST" ]; then
  ML_MSG="$ML_PENDING_MSG"
fi
# One "path (sha)" per pending analysis (#4064), comma-joined.
AP_LIST="$(awk -F'\t' '{ printf "%s%s (%s)", (NR > 1 ? ", " : ""), $2, $1 }' "$AP_OUT")"
AP_MSG="analysis did not complete within ${ANALYSIS_TIMEOUT}s of its submission, or a re-judge found no newer report: $AP_LIST; re-judge by lookup with --prior-report <this report>, or run a normal scan"

if [ "$FINDINGS" -gt 0 ]; then
  REPORT_STATUS="findings"
  write_report
  print_reanalysis_notes
  [ -z "$ML_INCOMPLETE_LIST" ] ||
    echo "vt-scan: $ML_INCOMPLETE_MSG" >&2
  [ -z "$ML_STILL_LIST" ] || echo "vt-scan: first-sight !ml re-check still pending: $ML_STILL_LIST" >&2
  [ -z "$ML_EXPIRED_LIST" ] || echo "vt-scan: first-sight !ml re-check expired: $ML_EXPIRED_LIST" >&2
  [ -z "$AP_LIST" ] || echo "vt-scan: $AP_MSG" >&2
  print_summary
  echo "vt-scan: $FINDINGS finding(s). Nothing may publish until the owner decides." >&2
  exit 1
fi
if [ -n "$ML_EXPIRED_LIST" ]; then
  print_reanalysis_notes
  HARNESS_STATUS="ml-recheck-expired"
  harness "first-sight !ml re-check expired: no report dated at or after the due time arrived before first_submission_date + ${ML_RECHECK_DEADLINE}s: $ML_EXPIRED_LIST; this build is not released"
fi
# A pending analysis outranks a pending re-check: both are re-judged by the
# same lookup, and ml_recheck_pending is still written beside it (#4064).
if [ -n "$AP_LIST" ]; then
  print_reanalysis_notes
  HARNESS_STATUS="analysis-pending"
  harness "$AP_MSG${ML_MSG:+; $ML_MSG}"
fi
if [ -n "$ML_MSG" ]; then
  print_reanalysis_notes
  HARNESS_STATUS="ml-recheck-pending"
  harness "$ML_MSG"
fi
# Exit 0 only with exactly one judged report for every unique file (#3803):
# no path, flag or variable reaches here with a file undecided.
JUDGED="$(jq -r '.[].sha256' <<<"$ENTRIES" | LC_ALL=C sort)"
[ "$JUDGED" = "$(printf '%s\n' "$UNIQUE" | LC_ALL=C sort -u)" ] ||
  harness "internal: the judged reports do not cover every file exactly once; nothing passes"
REPORT_STATUS="clean"
write_report
print_reanalysis_notes
print_summary
echo "vt-scan: every file clean"
exit 0
