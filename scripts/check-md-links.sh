#!/usr/bin/env bash
#
# check-md-links.sh — validate cross-document reference integrity across the
# human-facing documentation corpus (root-level *.md + docs/**).
#
# This guards against the dangling doc/reference rot fixed in #135 (removed
# strategy docs, wrong relative depths, archived-repo issue links) regressing.
#
# Scope + config rationale — why external http(s) URLs and image assets are
# skipped — live in .markdown-link-check.json. Generated plugin copies
# (claude-plugins/**) and portable skill templates (skills/**) are intentionally
# OUT of scope: their relative links resolve against a different tree depth or
# the consuming repo, not this one.
#
# --- An errored request is not a dead link (#1004) ---------------------------
#
# `markdown-link-check` reports `Status: 0` for a request that never completed —
# DNS failure, timeout, TLS reset, connection refused, or a bot filter dropping
# the runner before any response. That is not an HTTP status and it is not
# evidence about the document: it is the CHECK failing to run, and it used to
# fail the job identically to a genuine 404. It fired on PR #1003 against two
# URLs that PR never touched, both of which answered from a developer machine at
# the same moment, and a re-run of the identical job on the identical tree
# passed. A required check that depends on third-party bot policy is not a gate.
#
# Config alone cannot fix it: `aliveStatusCodes` already covers 401/403/429 (a
# bot-walled host passes), but adding `0` would also accept NXDOMAIN, which is
# exactly the class the config's `docs.openai.com/codex` ignore entry documents
# as genuinely dead. So every `Status: 0` URL is RE-PROBED here with curl and
# sorted into three classes:
#
#   dead                     an HTTP 404/410, or curl exit 6 (could not resolve
#                            host) while the control host still resolves.
#                            NXDOMAIN is deterministic and is a real broken
#                            citation. FATAL.
#   unreachable-from-runner  any other curl transport failure (7 refused,
#                            28 timeout, 35 TLS, 56 reset) after retries. The
#                            check could not run. Reported by URL and curl exit
#                            code; NOT fatal.
#   alive-after-reprobe      any HTTP response other than 404/410 — a slow or
#                            bot-walled host. NOT fatal.
#
# --- A resolver outage is not a dead link (#2693) ----------------------------
#
# A dead resolver answers exit 6 for EVERY host, so offline the whole corpus read
# as dead links. Exit 6 is only "dead" when the control host
# (MD_LINK_CHECK_CONTROL_URL, default https://github.com) still resolves. When it
# does not, the link is unreachable-from-runner and the step prints HARNESS ERROR:
# the check could not run, which ci-local.sh classes as infrastructure.
#
# --- A throttled link is not a resolved one (#1768) ---------------------------
#
# `.markdown-link-check.json` lists 429 in `aliveStatusCodes`, so a rate-limited
# link never fails the gate, and that stays true. But the checker used to run
# with `--quiet`, which hides every link it accepted, so a link answering 429
# looked exactly like one answering 200. It now runs with `--verbose`: every
# external link is logged with the status it really answered, and a 429 is
# counted in its own class:
#
#   throttled                the host answered 429 (rate limited). The link
#                            was not verified. Reported by URL; NOT fatal.
#
# Internal and relative links never enter this path. The checker reports those
# with a real status (a missing file is `Status: 400`), and any non-alive status
# there stays fatal unconditionally — those are what this gate exists for, they
# cost nothing to verify, and they are entirely under this repo's control.
#
# Wired into .github/workflows/lint.yml and scripts/ci-local.sh (#135).
# Regression suite: scripts/test-check-md-links.sh.
set -u

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$REPO_ROOT" || exit 1

CONFIG="${MD_LINK_CHECK_CONFIG:-.markdown-link-check.json}"
MLC_VERSION="3.14.2"
# Resolve transitive dependencies as of this date. The version pin alone lets
# them float, so a dependency published seconds earlier, with its tarball not
# yet served, failed this gate (#4529). Move it when bumping MLC_VERSION, and
# keep both link-check scripts on the same date.
MLC_DEPS_BEFORE="2026-12-28"

# Install the pinned checker into a throwaway prefix. This deliberately avoids
# both a committed devDependency (keeps the lean root lockfile untouched) and
# `npx` auto-install confirmation semantics, which are not honored on every
# runner ("npx canceled ... no YES option"). Plain `npm install` is
# non-interactive by default and behaves identically locally and in CI.
#
# MD_LINK_CHECK_BIN lets the regression suite reuse one install across its
# fixtures instead of paying the npm round-trip per case.
TMP_PREFIX=""
cleanup() { [ -n "$TMP_PREFIX" ] && rm -rf "$TMP_PREFIX"; return 0; }
trap cleanup EXIT

MLC="${MD_LINK_CHECK_BIN:-}"
if [ -z "$MLC" ]; then
  TMP_PREFIX="$(mktemp -d)"
  echo "Installing markdown-link-check@${MLC_VERSION} (throwaway prefix)…"
  if ! npm install --before="$MLC_DEPS_BEFORE" --no-save --no-audit --no-fund --loglevel=error \
    --prefix "$TMP_PREFIX" "markdown-link-check@${MLC_VERSION}" >/dev/null; then
    echo "✗ Failed to install markdown-link-check@${MLC_VERSION}" >&2
    exit 1
  fi
  MLC="$TMP_PREFIX/node_modules/.bin/markdown-link-check"
fi
if [ ! -x "$MLC" ]; then
  echo "✗ markdown-link-check binary not found at $MLC" >&2
  exit 1
fi

# Corpus enumerated from git so untracked scratch files are never scanned.
# MD_LINK_CHECK_FILES lets the regression suite point the gate at fixtures.
if [ -n "${MD_LINK_CHECK_FILES:-}" ]; then
  FILES="$MD_LINK_CHECK_FILES"
else
  FILES="$(
    {
      git ls-files '*.md' | grep -E '^[^/]+\.md$'
      git ls-files 'docs/*.md' 'docs/**/*.md'
    } | sort -u
  )"
fi

# reprobe_url URL -> prints "<class> <detail>", where class is one of
# dead | unreachable-from-runner | alive-after-reprobe | throttled.
#
# `--retry 3 --retry-all-errors` is what makes the verdict a property of the
# host rather than of one unlucky packet: a transport failure has to reproduce
# across four attempts before it is reported at all, and only NXDOMAIN — which
# is deterministic — is allowed to be called dead from a transport failure.
#
# The body goes to a regular file, never /dev/null (#1768). curl truncates its
# output before each retry, and where /dev/null cannot be truncated a retried
# 5xx ended in curl exit 23 ("failed writing"), which was then reported as the
# link's verdict. Exit 23 is a local write failure after the server answered:
# when curl read a status, that status is the answer.
reprobe_url() {
  local url="$1" code rc body
  if ! body="$(mktemp)"; then
    printf 'unreachable-from-runner could not create a temp file for the re-probe\n'
    return
  fi
  code="$(curl -sS -A "nightgauge-link-check" -o "$body" \
    -w '%{http_code}' --max-time "${MD_LINK_CHECK_TIMEOUT:-20}" \
    --retry "${MD_LINK_CHECK_RETRIES:-3}" --retry-all-errors \
    -L "$url" 2>/dev/null)"
  rc=$?
  rm -f "$body"
  if [ "$rc" -eq 23 ] && [[ "$code" =~ ^[1-5][0-9][0-9]$ ]]; then
    rc=0
  fi
  if [ "$rc" -eq 0 ]; then
    case "$code" in
      404 | 410) printf 'dead HTTP %s\n' "$code" ;;
      429) printf 'throttled HTTP %s\n' "$code" ;;
      *) printf 'alive-after-reprobe HTTP %s\n' "$code" ;;
    esac
    return
  fi
  if [ "$rc" -eq 6 ]; then
    # Could not resolve host. record_reprobe decides, against the control host,
    # whether this is a broken citation or a resolver outage (#2693).
    printf 'resolve-failed could not resolve host (curl exit 6)\n'
    return
  fi
  printf 'unreachable-from-runner curl exit %s\n' "$rc"
}

# control_host_resolves — 0 when the control host resolves. Probed once per run
# and cached in CONTROL_RESOLVES; must run in the main shell, not $(...).
# Only curl exit 6 counts as "does not resolve".
CONTROL_URL="${MD_LINK_CHECK_CONTROL_URL:-https://github.com}"
CONTROL_RESOLVES=""
control_host_resolves() {
  if [ -z "$CONTROL_RESOLVES" ]; then
    local rc=0
    curl -sS -o /dev/null --max-time "${MD_LINK_CHECK_TIMEOUT:-20}" -I \
      "$CONTROL_URL" 2>/dev/null || rc=$?
    if [ "$rc" -eq 6 ]; then CONTROL_RESOLVES=no; else CONTROL_RESOLVES=yes; fi
  fi
  [ "$CONTROL_RESOLVES" = yes ]
}

# record_reprobe FILE URL — re-probe URL and file the verdict into the counters.
#
# Shared by both callers: links the checker could not get a status for at all
# (`Status: 0`, #1004) and links it got a 5xx/429 for (#1404). One decision
# procedure, so the two cannot drift into disagreeing about what "dead" means.
#
# Mutates FILE_FATAL / N_* / *_LINES in the caller's scope, which is why it is a
# function rather than a subshell.
record_reprobe() {
  local f="$1" url="$2" verdict class detail
  verdict="$(reprobe_url "$url")"
  class="${verdict%% *}"
  detail="${verdict#* }"
  if [ "$class" = resolve-failed ]; then
    if control_host_resolves; then
      class=dead
    else
      class=unreachable-from-runner
      detail="${detail}; control host ${CONTROL_URL} did not resolve either"
      N_RESOLVER_OUTAGE=$((N_RESOLVER_OUTAGE + 1))
    fi
  fi
  case "$class" in
    dead)
      FILE_FATAL=1
      N_DEAD=$((N_DEAD + 1))
      DEAD_LINES="${DEAD_LINES}"$'\n'"    ${f}: ${url} (${detail})"
      ;;
    unreachable-from-runner)
      N_UNREACHABLE=$((N_UNREACHABLE + 1))
      UNREACHABLE_LINES="${UNREACHABLE_LINES}"$'\n'"    ${f}: ${url} (${detail})"
      ;;
    alive-after-reprobe)
      N_ALIVE=$((N_ALIVE + 1))
      ALIVE_LINES="${ALIVE_LINES}"$'\n'"    ${f}: ${url} (${detail})"
      ;;
    throttled)
      record_throttled "$f" "$url"
      ;;
  esac
}

# record_throttled FILE URL — a link that answered 429: not fatal, not verified.
record_throttled() {
  N_THROTTLED=$((N_THROTTLED + 1))
  THROTTLED_LINES="${THROTTLED_LINES}"$'\n'"    ${1}: ${2} (HTTP 429)"
}

FAIL=0
FAILED_FILES=""
COUNT=0
N_DEAD=0
N_UNREACHABLE=0
N_ALIVE=0
N_THROTTLED=0
N_EXTERNAL=0
N_RESOLVER_OUTAGE=0
DEAD_LINES=""
UNREACHABLE_LINES=""
ALIVE_LINES=""
THROTTLED_LINES=""
EXTERNAL_LINES=""
# Files the checker exited non-zero on WITHOUT reporting a single link: it
# crashed, or could not read its config or the file (#2379). Nothing in them
# was checked, so they are neither a pass nor a dead link — the step could not
# run, and says so with a HARNESS ERROR line (ci-local.sh's infrastructure
# marker) instead of the "passed" a malformed config used to earn every file.
N_UNCHECKED=0
UNCHECKED_LINES=""

while IFS= read -r f; do
  [ -z "$f" ] && continue
  COUNT=$((COUNT + 1))
  # stdin from /dev/null so the checker never consumes the piped file list.
  # --verbose, not --quiet: it prints every link with the status it answered,
  # so a link accepted by aliveStatusCodes still shows what it said (#1768).
  OUT="$("$MLC" --config "$CONFIG" --verbose "$f" </dev/null 2>&1)"
  RC=$?

  # The per-link listing comes before the checker's "ERROR:" summary. Each
  # external link in it is logged with its real status; a 429 is throttled.
  LISTING="$(printf '%s\n' "$OUT" | sed '/^ *ERROR: /,$d')"
  while IFS= read -r line; do
    [ -z "$line" ] && continue
    url="${line% *}"
    code="${line##* }"
    N_EXTERNAL=$((N_EXTERNAL + 1))
    EXTERNAL_LINES="${EXTERNAL_LINES}"$'\n'"    ${f}: ${url} → ${code}"
    [ "$code" = 429 ] && record_throttled "$f" "$url"
  done <<EOF
$(printf '%s\n' "$LISTING" | sed -n 's/^ *\[✓\] \(https\{0,1\}:\/\/[^ ]*\) → Status: \([0-9]*\).*/\1 \2/p')
$(printf '%s\n' "$LISTING" | sed -n 's/^ *\[✖\] \(https\{0,1\}:\/\/[^ ]*\) → Status: \([0-9]*\).*/\1 \2/p')
EOF

  [ "$RC" -eq 0 ] && continue

  printf '%s\n' "$OUT"

  # Every reported failure for this file, split by whether the checker got an
  # answer at all. `Status: 0` means it did not. Read from the summary after
  # "ERROR:", whose lines end at the status; the verbose listing repeats each
  # failure with error detail appended.
  SUMMARY="$(printf '%s\n' "$OUT" | sed -n '/^ *ERROR: /,$p')"
  ERRORED="$(printf '%s\n' "$SUMMARY" | sed -n 's/.*\[✖\] \(.*\) → Status: 0$/\1/p')"
  ANSWERED="$(printf '%s\n' "$SUMMARY" | sed -n 's/.*\[✖\] \(.*\) → Status: \([0-9]*\)$/\1 \2/p' | grep -v ' 0$')"

  FILE_FATAL=0

  if [ -z "$ANSWERED" ] && [ -z "$ERRORED" ]; then
    N_UNCHECKED=$((N_UNCHECKED + 1))
    UNCHECKED_LINES="${UNCHECKED_LINES}"$'\n'"    ${f}: markdown-link-check exited ${RC} without reporting a link"
    continue
  fi

  # A link the checker got a real status for is USUALLY this gate's own verdict —
  # internal/relative links land here (a missing file reads Status: 400) and are
  # always fatal.
  #
  # EXCEPT 5xx (#1404). A 5xx is the server failing, not the document being
  # missing — precisely the condition #1004 exists to tolerate, only carrying a
  # status number instead of a zero, so it skipped the re-probe and went
  # straight to fatal. A Google 500 on a URL that answered 200 three times a
  # minute later failed the mandatory pre-submission gate for a branch that does
  # not touch the file.
  #
  # It takes the SAME re-probe path as `Status: 0`, so the verdict is a property
  # of the host across four attempts rather than of one unlucky request, and the
  # three-class vocabulary is unchanged. Everything else — every 4xx, and
  # therefore every missing relative link — stays fatal on the first answer.
  #
  # And 408 (#2317). Request Timeout is the server saying "come back later",
  # not the document being missing: shields.io answered it for a README badge
  # and failed the required job on a PR that did not touch README.md.
  #
  # ONLY 5xx and 408, and that is not an oversight. The other "come back later" statuses
  # are already handled one layer up: `.markdown-link-check.json` lists
  # 401/403/429 in `aliveStatusCodes`, so they are never reported as failures
  # and can never reach this branch. An arm for them here would be unreachable
  # code that no test could exercise — which was the first draft of this fix,
  # caught by mutating the arm away and watching its test still pass.
  if [ -n "$ANSWERED" ]; then
    while IFS= read -r line; do
      [ -z "$line" ] && continue
      url="${line% *}"
      code="${line##* }"
      case "$code" in
        5?? | 408)
          record_reprobe "$f" "$url"
          ;;
        *)
          FILE_FATAL=1
          N_DEAD=$((N_DEAD + 1))
          DEAD_LINES="${DEAD_LINES}"$'\n'"    ${f}: ${url} (Status: ${code})"
          ;;
      esac
    done <<EOF
$ANSWERED
EOF
  fi

  if [ -n "$ERRORED" ]; then
    while IFS= read -r url; do
      [ -z "$url" ] && continue
      record_reprobe "$f" "$url"
    done <<EOF
$ERRORED
EOF
  fi

  # A file whose only failures re-probed as alive or unreachable is NOT a
  # failure. The checker's exit code alone cannot say that, which is the whole
  # defect (#1004).
  if [ "$FILE_FATAL" -eq 1 ]; then
    FAIL=1
    FAILED_FILES="${FAILED_FILES}"$'\n'"  - ${f}"
  fi
done <<EOF
$FILES
EOF

echo ""
echo "-------------------------------------------------------------------------"
# One line per class, always — a red run has to say WHICH class it found
# without anyone opening the raw log, and a green run has to disclose what it
# could not verify.
if [ -n "$EXTERNAL_LINES" ]; then
  echo "External links: ${N_EXTERNAL}, each with the HTTP status it answered (0: no response):${EXTERNAL_LINES}"
  echo ""
fi
echo "Link classes: ${N_DEAD} dead, ${N_UNREACHABLE} unreachable-from-runner, ${N_ALIVE} alive-after-reprobe, ${N_THROTTLED} throttled"
if [ -n "$DEAD_LINES" ]; then
  echo "  dead (fatal — a missing document or an unresolvable host):${DEAD_LINES}"
fi
if [ -n "$UNREACHABLE_LINES" ]; then
  echo "  unreachable-from-runner (NOT fatal — the check could not run):${UNREACHABLE_LINES}"
fi
if [ -n "$ALIVE_LINES" ]; then
  echo "  alive-after-reprobe (NOT fatal — the host answered on re-probe):${ALIVE_LINES}"
fi
if [ -n "$THROTTLED_LINES" ]; then
  echo "  throttled: ${N_THROTTLED} link(s) (NOT fatal — HTTP 429, so not verified):${THROTTLED_LINES}"
fi
if [ "$N_UNCHECKED" -gt 0 ] && [ "$FAIL" -eq 0 ]; then
  echo "HARNESS ERROR: markdown-link-check could not check ${N_UNCHECKED} file(s) — its own output is above:${UNCHECKED_LINES}"
elif [ "$N_UNCHECKED" -gt 0 ]; then
  # A dead link already fails this step as an assertion. A HARNESS ERROR line
  # here would make ci-local.sh class that real failure as infrastructure.
  echo "  not checked (markdown-link-check reported no link):${UNCHECKED_LINES}"
fi
OUTAGE_MSG="the runner could not resolve the control host ${CONTROL_URL}; ${N_RESOLVER_OUTAGE} link(s) failed to resolve and are unreachable-from-runner, not dead"
if [ "$N_RESOLVER_OUTAGE" -gt 0 ] && [ "$FAIL" -eq 0 ]; then
  echo "HARNESS ERROR: ${OUTAGE_MSG}"
elif [ "$N_RESOLVER_OUTAGE" -gt 0 ]; then
  # A dead link already fails this step as an assertion; do not reclass it.
  echo "  resolver outage: ${OUTAGE_MSG}"
fi
echo ""
if [ "$FAIL" -eq 0 ] && [ "$N_RESOLVER_OUTAGE" -gt 0 ]; then
  echo "! Markdown link check could not resolve hosts, so it did not pass (#2693)."
  FAIL=1
elif [ "$FAIL" -eq 0 ] && [ "$N_UNCHECKED" -eq 0 ]; then
  echo "✓ Markdown link check passed — ${COUNT} files, no dead links."
elif [ "$FAIL" -eq 0 ]; then
  echo "! Markdown link check could not run on every file, so it did not pass (#2379)."
  FAIL=1
else
  echo "✗ Markdown link check found dead links in:${FAILED_FILES}"
  echo ""
  echo "Fix the links above. If a link is legitimately external/private or an"
  echo "asset, adjust the scope or ignore rules in ${CONFIG}."
fi
exit "$FAIL"
