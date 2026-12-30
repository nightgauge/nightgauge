#!/usr/bin/env bash
#
# test-ci-local-concurrency.sh — the concurrency contract of scripts/ci-local.sh
# and the failure-reporting contract it depends on (#1983).
#
# WHY THIS FILE EXISTS. Concurrent gates are a capability, not an accident: #855
# (2026-08-24) made the expensive publication-boundary family concurrency-safe on
# purpose, and the workspace has been written against "gates run in parallel;
# only merges serialize" ever since. The property was then lost four times over —
# #1607, #1697 and #1983 — which is the evidence that documentation and good
# intentions do not hold it. This file holds it.
#
# WHAT REGRESSED, for the reader who wants the shortest version: #1217/#1219
# (2026-08-30) made the gate internally parallel and bounded it with
# `CI_LOCAL_JOBS=4` PER PROCESS. Three gates therefore asked for twelve heavy
# steps — three `go test ./...`, three `-race` passes, three vitest runs — on a
# 12-core box, reached load 58, and children were killed before they could record
# an exit code. `run_group_wait` turned a missing exit code into a plain `exit 1`,
# and the summary's marker grep was ANSI-blind, so the operator got a red step
# whose log was 16 passes and the line "(no recognised failure marker)". Nothing
# raced in the tree. The MACHINE ran out, and the report could not say so.
#
# Both halves are asserted here, through the real code paths, in seconds rather
# than by running two 7-minute gates: `--group-probe` drives the actual
# `run_group`/`run_group_wait` pair, and `--slot-probe` takes a real slot.
# Arm (17) asserts the gate scrubs stage-only variables (`--env-probe`, #2524).
#
# Run: bash scripts/test-ci-local-concurrency.sh
# Also run by scripts/ci-local.sh and .github/workflows/lint.yml.
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$REPO_ROOT" || exit 1

PASS=0
FAIL=0
TMP=""
HOLDER_PIDS=""

cleanup() {
  # PIDs captured at spawn, killed BY PID, verified dead (AGENTS.md).
  local pid
  for pid in $HOLDER_PIDS; do
    kill -TERM "$pid" 2>/dev/null || true
  done
  sleep 1
  for pid in $HOLDER_PIDS; do
    if kill -0 "$pid" 2>/dev/null; then
      kill -KILL "$pid" 2>/dev/null || true
    fi
  done
  sleep 1
  for pid in $HOLDER_PIDS; do
    kill -0 "$pid" 2>/dev/null &&
      echo "WARNING: helper pid $pid survived TERM and KILL" >&2
  done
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

TMP="$(mktemp -d)" || { echo "FAIL: mktemp -d" >&2; exit 1; }

# Every arm below runs against its own slot root and log dir (CI_LOCAL_SLOT_ROOT,
# CI_LOCAL_LOG_DIR). Pointing them at the real shared root would make them depend
# on whatever else is running on the box — and this suite runs INSIDE the gate,
# which holds real slots.

# shellcheck source=scripts/lib/ci_local_failures.sh
. "$REPO_ROOT/scripts/lib/ci_local_failures.sh"

# ── (1) a COLOURED failure marker is found ───────────────────────────────────
# The exact byte sequence test-mirror-drift-gate.sh prints. Reverting
# `failure_markers` to the pre-#1983 grep (no strip_ansi) turns this red.
printf '  \033[32m\xe2\x9c\x93\033[0m something passed\n' > "$TMP/coloured.log"
printf '  \033[31m\xe2\x9c\x97\033[0m exec bit LOST by the mirror is caught\n' >> "$TMP/coloured.log"
out="$(failure_markers "$TMP/coloured.log")"
case "$out" in
  *"exec bit LOST by the mirror is caught"*) check "a coloured ✗ line is lifted into the summary" 0 ;;
  *) check "a coloured ✗ line is lifted into the summary (got: $out)" 1 ;;
esac

# ── (2) a log with NO marker yields nothing ──────────────────────────────────
# The guard on (1): `failure_markers` must not start matching everything. Its
# caller prints the log's tail when this is empty, which is what replaced
# "(no recognised failure marker — see the log above for detail)".
printf 'all 24 drift-gate tests passed\nelapsed: 86s\n' > "$TMP/quiet.log"
out="$(failure_markers "$TMP/quiet.log")"
[ -z "$out" ]
check "a log with no failure marker yields no markers" $?

# ── (3) a HARNESS ERROR log is an INFRASTRUCTURE failure ─────────────────────
printf '  \033[31m\xe2\x9c\x97 HARNESS ERROR\033[0m in arm (l) The gate writes NOTHING: git could not\n' \
  > "$TMP/harness.log"
[ "$(classify_failure "$TMP/harness.log" 2)" = "infra" ]
check "a HARNESS ERROR log classifies as infra" $?

# ── (4) an ordinary failure is NOT infra, even at exit 2 ─────────────────────
# The direction that must never regress: the publication-boundary suites exit 2
# on a real failure, so the exit code cannot be the signal. Calling a real
# failure "infrastructure" would excuse it, which is the flaky-dismissal
# AGENTS.md forbids.
printf '  \033[31m\xe2\x9c\x97\033[0m manifest.bak: No such file or directory\n' > "$TMP/real.log"
[ "$(classify_failure "$TMP/real.log" 2)" = "assert" ]
check "a real failure at exit 2 still classifies as assert" $?

# ── (4a) a PASS line that MENTIONS HARNESS ERROR is not a declaration (#2374) ─
# This suite's own PASS lines name the phrase. With an unanchored match, every
# real failure in it was summarised as INFRASTRUCTURE.
{
  printf 'PASS: a HARNESS ERROR log classifies as infra\n'
  printf 'PASS: a killed drift suite reports a HARNESS ERROR\n'
  printf 'note: an INFRASTRUCTURE failure is reported by name\n'
  printf '  \033[31m\xe2\x9c\x97\033[0m concurrent drift-gate suite B exits 0 (got 1)\n'
} > "$TMP/mention.log"
[ "$(classify_failure "$TMP/mention.log" 1)" = "assert" ]
check "a failure beside a PASS line that mentions HARNESS ERROR classifies as assert" $?

# Every form a suite here declares one in still does: bare, indented, behind a
# coloured ✗, and the INFRASTRUCTURE form.
declared_all=0
for decl in 'HARNESS ERROR: gitleaks is not installed' \
  '  \033[31m\xe2\x9c\x97 HARNESS ERROR\033[0m in arm (l): git could not run' \
  '\n  \033[31m\xe2\x9c\x97 HARNESS ERROR\033[0m: killed by SIGTERM' \
  '  INFRASTRUCTURE failure: no temp space' \
  'INFRASTRUCTURE error: the arm could not run'; do
  printf "PASS: unrelated\n${decl}\n" > "$TMP/declared.log"
  [ "$(classify_failure "$TMP/declared.log" 1)" = "infra" ] || declared_all=1
done
[ "$declared_all" -eq 0 ]
check "every HARNESS ERROR and INFRASTRUCTURE declaration form still classifies as infra" $?

# ── (4b, 4c) a long log changes neither answer (#2360) ───────────────────────
# Both functions run under their caller's pipefail, this suite's included.
# classify_failure piped the stripped log into grep -q: a HARNESS ERROR near the
# top of a long log made grep exit while sed was still writing, sed died of
# SIGPIPE, and an infrastructure failure read as an assertion. failure_markers'
# `head` did the same to grep when a log held more markers than its limit, and
# the function failed. With half a megabyte behind the match, both happened on
# every run, on any machine; the fixed forms have no reader that stops early.
{
  printf '  \033[31m\xe2\x9c\x97 HARNESS ERROR\033[0m git could not take index.lock\n'
  awk 'BEGIN { for (i = 0; i < 20000; i++) printf "  \033[32m\342\234\223\033[0m arm %05d passed\n", i }'
} > "$TMP/long-harness.log"
[ "$(classify_failure "$TMP/long-harness.log" 2)" = "infra" ]
check "a HARNESS ERROR above half a megabyte of log still classifies as infra" $?

# A log can hold NUL bytes (a child's binary output). classify_failure reads it
# as a stream, so bash has no command substitution to warn about them in, and
# the gate's summary carries no "ignored null byte" line.
printf 'binary\0output\0\n  HARNESS ERROR: no temp space\n' > "$TMP/nul.log"
nul_err="$(classify_failure "$TMP/nul.log" 2 2>&1 >/dev/null)"
[ "$(classify_failure "$TMP/nul.log" 2 2>/dev/null)" = "infra" ] && [ -z "$nul_err" ]
check "a log with NUL bytes classifies as infra, with nothing on stderr (got: '$nul_err')" $?

awk 'BEGIN { for (i = 0; i < 20000; i++) printf "  \033[31m\342\234\227\033[0m arm %05d failed\n", i }' \
  > "$TMP/many-markers.log"
out="$(failure_markers "$TMP/many-markers.log" 15)"
markers_rc=$?
[ "$markers_rc" -eq 0 ] && [ "$(grep -c . <<<"$out")" -eq 15 ]
check "failure_markers lifts 15 of 20,000 markers and succeeds (status $markers_rc)" $?

# ── (5,6) the heavy-step budget binds, through the REAL run_group ─────────────
# Five steps, budget two. Each child records how many slots were held when it
# began, so the maximum is observed from inside the budget. Reverting the
# throttle to `jobs -rp` (the per-process form that produced load 58) makes the
# observed maximum exceed the budget and turns this red.
mkdir -p "$TMP/slots-b1" "$TMP/logs-b1"
env CI_LOCAL_SLOT_ROOT="$TMP/slots-b1" CI_LOCAL_LOG_DIR="$TMP/logs-b1" CI_LOCAL_JOBS=2 \
  CI_LOCAL_SLOT_WAIT=60 bash scripts/ci-local.sh --group-probe 5 2 > "$TMP/budget.log" 2>&1
budget_code=$?
[ "$budget_code" -eq 0 ]
check "a --group-probe run of five steps at budget 2 completes" $?
observed="$(sed -n 's/^group probe: max concurrent slots \([0-9]*\) budget \([0-9]*\)$/\1/p' "$TMP/budget.log")"
declared="$(sed -n 's/^group probe: max concurrent slots \([0-9]*\) budget \([0-9]*\)$/\2/p' "$TMP/budget.log")"
[ -n "$observed" ] && [ -n "$declared" ] && [ "$observed" -le "$declared" ]
check "concurrent grouped steps never exceed the budget ($observed <= $declared)" $?
# The guard on the arm above: a budget nothing ever reached would satisfy it
# vacuously. Five steps at budget two must have made at least one step wait.
grep -q 'waiting for a heavy-step slot' "$TMP/budget.log"
check "the budget actually bound — a step waited for a slot" $?

# ── (7) a grouped child killed without an exit code is INFRASTRUCTURE ────────
# THE ARM FOR THE OBSERVED DEFECT. The kernel killed a grouped child under load
# 58; the group runner synthesised `exit 1`, which is the same shape as a suite
# that asserted false, and cost a full diagnostic cycle. `--group-probe` kills
# its last child by the pid captured at spawn to reproduce it exactly.
env CI_LOCAL_PROBE_KILL_CHILD=1 CI_LOCAL_SLOT_ROOT="$TMP/slots-k1" \
  CI_LOCAL_LOG_DIR="$TMP/logs-k1" CI_LOCAL_SLOT_WAIT=60 bash scripts/ci-local.sh --group-probe 3 3 \
  > "$TMP/killed.log" 2>&1
grep -q 'group probe: fail=1 infra=1' "$TMP/killed.log"
check "a killed grouped child is counted as infrastructure, not as a failed check" $?
grep -q 'INFRASTRUCTURE ERROR' "$TMP/killed.log"
check "the killed step is labelled INFRASTRUCTURE ERROR in the step line" $?
grep -q 'without recording an exit code' "$TMP/killed.log"
check "the report says why: no exit code was recorded" $?
grep -q 'NOTHING has been asserted about your diff' "$TMP/killed.log"
check "the report says the step asserted nothing either way" $?

# ── (7b) a child killed before it starts leaves a RECLAIMABLE slot (#3133) ───
# The slot used to name the gate's MAIN pid until the child's first statement
# rewrote it; a child killed in that window left a slot stamped with a live pid
# that `slot_reclaim_dead` never frees, and the next step waited the whole
# CI_LOCAL_SLOT_WAIT in silence. The parent now writes `$!` right after the
# fork (only into a slot whose owner is still this gate). Budget 1: steps 2 and
# 3 can only run if the killed step 1's slot is reclaimed.
mkdir -p "$TMP/slots-kf" "$TMP/logs-kf"
kf_fail_before=$FAIL
env CI_LOCAL_SLOT_ROOT="$TMP/slots-kf" CI_LOCAL_LOG_DIR="$TMP/logs-kf" CI_LOCAL_JOBS=1 \
  CI_LOCAL_SLOT_WAIT=20 CI_LOCAL_PROBE_KILL_FIRST=1 \
  bash scripts/ci-local.sh --group-probe 3 1 > "$TMP/killfirst.log" 2>&1
check "a group whose first child is killed at spawn completes" $?
! grep -q 'gave up waiting' "$TMP/killfirst.log"
check "the killed child's slot was reclaimed, not outlasted" $?
grep -q 'group probe: fail=1 infra=1' "$TMP/killfirst.log"
check "the child killed at spawn is counted as infrastructure" $?
# Deterministic, independent of the kill race: read in the parent right after
# each fork, the slot must already name the child. Removing the parent's `$!`
# write makes these read `is main`.
[ "$(grep -c '^group probe: slot pid is child$' "$TMP/killfirst.log")" -eq 3 ] &&
  ! grep -q '^group probe: slot pid is \(main\|other\)' "$TMP/killfirst.log"
check "every grouped slot names its child, never the gate's main pid" $?
if [ "$FAIL" -ne "$kf_fail_before" ]; then
  echo "--- killfirst.log ---"
  cat "$TMP/killfirst.log"
  echo "--- end killfirst.log ---"
fi

# ── (7c) a slot wait names its holders ──────────────────────────────────────
# Silence was #3133's defect: one "waiting" line, then 20 minutes of nothing.
holder="$TMP/slots-holder"
mkdir -p "$holder/1"
sleep 30 &
hold_pid=$!
HOLDER_PIDS="$HOLDER_PIDS $hold_pid"
printf '%s\n' "$hold_pid" > "$holder/1/pid"
printf 'some-other-gate-1\n' > "$holder/1/owner"
env CI_LOCAL_SLOT_ROOT="$holder" CI_LOCAL_LOG_DIR="$TMP/logs-holder" CI_LOCAL_JOBS=1 \
  CI_LOCAL_SLOT_WAIT=3 bash scripts/ci-local.sh --slot-probe > "$TMP/holder.log" 2>&1
grep -q "slot 1: pid=$hold_pid alive main=no owner=some-other-gate-1" "$TMP/holder.log"
check "a slot wait names the live holder pid and its owner" $?
grep -q 'gave up waiting' "$TMP/holder.log"
check "the holder-report arm still gives up on a live holder" $?

# ── (7c2) a slot-wait timeout is named as INFRASTRUCTURE in the verdict (#3155)
# The run still exits 0 (the budget is advisory) but must not claim an
# unqualified pass over a step that ran OVER the budget.
to_root="$TMP/slots-timeout"
mkdir -p "$to_root/1"
sleep 30 &
to_pid=$!
HOLDER_PIDS="$HOLDER_PIDS $to_pid"
printf '%s\n' "$to_pid" > "$to_root/1/pid"
printf 'some-other-gate-2\n' > "$to_root/1/owner"
env CI_LOCAL_SLOT_ROOT="$to_root" CI_LOCAL_LOG_DIR="$TMP/logs-timeout" CI_LOCAL_JOBS=1 \
  CI_LOCAL_SLOT_WAIT=2 bash scripts/ci-local.sh --fallback-probe > "$TMP/timeout.log" 2>&1
to_rc=$?
kill "$to_pid" 2>/dev/null; wait "$to_pid" 2>/dev/null
! kill -0 "$to_pid" 2>/dev/null
check "the timeout arm's holder pid is dead" $?
[ "$to_rc" -eq 0 ]
check "a passing run with a slot-wait timeout still exits 0 (got $to_rc)" $?
grep -q '^  ! fallback probe long step  \[INFRASTRUCTURE — slot wait timed out after [0-9]*s; ran OVER the CI_LOCAL_JOBS=1 budget\]$' \
  "$TMP/timeout.log"
check "a slot-wait timeout names the step as INFRASTRUCTURE in the summary" $?
grep -q 'ran OVER the CI_LOCAL_JOBS=1 budget after a slot-wait timeout' "$TMP/timeout.log" &&
  grep -q '^  This is NOT an unqualified pass\.$' "$TMP/timeout.log" &&
  ! grep -q '^✓ All CI-parity checks passed\.$' "$TMP/timeout.log"
check "a run with a slot-wait timeout is not reported as an unqualified pass" $?
to_first="$(sed -n 1p "$TMP/logs-timeout/fallback-probe-long-step.log")"
grep -q '^INFRASTRUCTURE error: heavy-step slot wait timed out after' <<<"$to_first"
check "the over-budget step's log leads with the INFRASTRUCTURE marker" $?
printf 'INFRASTRUCTURE error: heavy-step slot wait timed out after 2s (CI_LOCAL_SLOT_WAIT=2); this step ran OVER the machine-wide budget of CI_LOCAL_JOBS=1\nFAIL something\n' \
  > "$TMP/timeout-fail.log"
[ "$(classify_failure "$TMP/timeout-fail.log" 1)" = "infra" ]
check "a failed over-budget step classifies as infra" $?
[ "$(grep -c '^  ! fallback probe .* step  \[INFRASTRUCTURE — slot wait timed out' "$TMP/timeout.log")" -eq 2 ] &&
  grep -q '^! 2 step(s) gave up waiting for a heavy-step slot' "$TMP/timeout.log"
check "every timed-out --wait step is listed, with the count" $?

# The FAIL path names the timeout too, above the failure verdict.
to_root_f="$TMP/slots-timeout-f"
mkdir -p "$to_root_f/1"
sleep 30 &
to_pid_f=$!
HOLDER_PIDS="$HOLDER_PIDS $to_pid_f"
printf '%s\n' "$to_pid_f" > "$to_root_f/1/pid"
printf 'some-other-gate-3\n' > "$to_root_f/1/owner"
env CI_LOCAL_SLOT_ROOT="$to_root_f" CI_LOCAL_LOG_DIR="$TMP/logs-timeout-f" CI_LOCAL_JOBS=1 \
  CI_LOCAL_SLOT_WAIT=2 bash scripts/ci-local.sh --fallback-probe fail > "$TMP/timeout-f.log" 2>&1
to_f_rc=$?
kill "$to_pid_f" 2>/dev/null; wait "$to_pid_f" 2>/dev/null
[ "$to_f_rc" -ne 0 ] &&
  grep -q '^  ! fallback probe long step  \[INFRASTRUCTURE — slot wait timed out' "$TMP/timeout-f.log" &&
  grep -q '^✗ 1 check(s) failed' "$TMP/timeout-f.log"
check "a failing run with a slot-wait timeout names the timeout and still fails (rc $to_f_rc)" $?

# ── (7d) a ZOMBIE holder is dead: its slot is reclaimed (#3559) ─────────────
# `kill -0` succeeds on a zombie. A grouped child killed while the gate's main
# shell is blocked in `slot_acquire` stays unreaped, and a bare `kill -0`
# reclaim waited out CI_LOCAL_SLOT_WAIT on it (arm 7b's CI red). Deterministic:
# the zombie's parent never reaps it; it lives 60s, longer than the arm.
zroot="$TMP/slots-zombie"
mkdir -p "$zroot/1"
python3 -c 'import os,sys,time
pid=os.fork()
if pid==0: os._exit(0)
print(pid); sys.stdout.flush(); time.sleep(60)' > "$TMP/zombie.pid" 2>/dev/null &
zparent=$!
HOLDER_PIDS="$HOLDER_PIDS $zparent"
# Poll up to 10s (50 x 0.2s) until ps reports the child as Z: python3 start-up
# is slow on a loaded box, and the child needs a moment to exit.
zpid=""; zstat=""
for _ in $(seq 1 50); do
  zpid="$(cat "$TMP/zombie.pid" 2>/dev/null)"
  [ -n "$zpid" ] && zstat="$(ps -o stat= -p "$zpid" 2>/dev/null | tr -d ' ')"
  case "$zstat" in Z*) break ;; esac
  sleep 0.2
done
case "$zstat" in
  Z*)
    printf '%s\n' "$zpid" > "$zroot/1/pid"
    printf 'some-other-gate-z\n' > "$zroot/1/owner"
    env CI_LOCAL_SLOT_ROOT="$zroot" CI_LOCAL_LOG_DIR="$TMP/logs-zombie" CI_LOCAL_JOBS=1 \
      CI_LOCAL_SLOT_WAIT=5 bash scripts/ci-local.sh --slot-probe > "$TMP/zombie.log" 2>&1
    zcode=$?
    [ "$zcode" -eq 0 ] && grep -q "slot acquired: $zroot/1" "$TMP/zombie.log" &&
      ! grep -q 'gave up waiting' "$TMP/zombie.log"
    check "a slot held by a zombie pid is reclaimed and taken, not waited out" $?
    ;;
  *)
    echo "HARNESS ERROR: arm 7d could not seed a zombie holder (pid='$zpid' stat='$zstat')"
    FAIL=$((FAIL + 1))
    ;;
esac

# ── (8) the budget is shared ACROSS PROCESSES, not per process ───────────────
# The regression itself, stated as a test: two gates, one budget. Each run asks
# for three steps at budget two; if the bound were per-process the two together
# would hold four.
shared="$TMP/slots-shared"
mkdir -p "$shared" "$TMP/logs-s1" "$TMP/logs-s2"
env CI_LOCAL_SLOT_ROOT="$shared" CI_LOCAL_LOG_DIR="$TMP/logs-s1" CI_LOCAL_JOBS=2 \
  CI_LOCAL_SLOT_WAIT=60 bash scripts/ci-local.sh --group-probe 3 3 > "$TMP/shared1.log" 2>&1 &
s1=$!
HOLDER_PIDS="$HOLDER_PIDS $s1"
env CI_LOCAL_SLOT_ROOT="$shared" CI_LOCAL_LOG_DIR="$TMP/logs-s2" CI_LOCAL_JOBS=2 \
  CI_LOCAL_SLOT_WAIT=60 bash scripts/ci-local.sh --group-probe 3 3 > "$TMP/shared2.log" 2>&1 &
s2=$!
HOLDER_PIDS="$HOLDER_PIDS $s2"
wait "$s1"; s1_code=$?
wait "$s2"; s2_code=$?
[ "$s1_code" -eq 0 ] && [ "$s2_code" -eq 0 ]
check "two concurrent gates both complete their grouped steps" $?
max_seen=0
for f in "$TMP/shared1.log" "$TMP/shared2.log"; do
  v="$(sed -n 's/^group probe: max concurrent slots \([0-9]*\) .*$/\1/p' "$f")"
  [ -n "$v" ] && [ "$v" -gt "$max_seen" ] && max_seen="$v"
done
[ "$max_seen" -gt 0 ] && [ "$max_seen" -le 2 ]
check "two concurrent gates share ONE budget of 2 (max observed $max_seen)" $?
grep -ql 'waiting for a heavy-step slot' "$TMP/shared1.log" "$TMP/shared2.log" 2>/dev/null ||
  grep -q 'waiting for a heavy-step slot' "$TMP/shared1.log" "$TMP/shared2.log"
check "at least one of the two gates waited on the other's slot" $?

# ── (9) a slot is reclaimed only when its owner is DEAD ──────────────────────
# #1697 was an age-based cleanup that deleted a LIVE sandbox. The same rule
# applied to slots would hand two gates the same slot, so aliveness is the only
# test — and a live foreign slot must be waited for, never stolen.
live="$TMP/slots-live"
mkdir -p "$live/1" "$live/2"
sleep 30 &
sleeper=$!
HOLDER_PIDS="$HOLDER_PIDS $sleeper"
for n in 1 2; do
  printf '%s\n' "$sleeper" > "$live/$n/pid"
  printf '%s\n' "$sleeper" > "$live/$n/owner"
done
env CI_LOCAL_SLOT_ROOT="$live" CI_LOCAL_LOG_DIR="$TMP/logs-live" CI_LOCAL_JOBS=2 \
  CI_LOCAL_SLOT_WAIT=3 bash scripts/ci-local.sh --slot-probe > "$TMP/live.log" 2>&1
grep -q 'gave up waiting' "$TMP/live.log"
check "a slot whose owner pid is ALIVE is waited for, not stolen" $?
[ -d "$live/1" ] && [ -d "$live/2" ]
check "the live slots still exist afterwards" $?

dead="$TMP/slots-dead"
mkdir -p "$dead/1" "$dead/2"
for n in 1 2; do
  # A pid that cannot be running.
  printf '99999999\n' > "$dead/$n/pid"
  printf 'some-dead-gate-99999999\n' > "$dead/$n/owner"
done
env CI_LOCAL_SLOT_ROOT="$dead" CI_LOCAL_LOG_DIR="$TMP/logs-dead" CI_LOCAL_JOBS=2 \
  CI_LOCAL_SLOT_WAIT=5 bash scripts/ci-local.sh --slot-probe > "$TMP/dead.log" 2>&1
check "a slot whose owner pid is dead is reclaimed" $?
grep -q 'slot acquired:' "$TMP/dead.log"
check "the reclaimed slot is then taken" $?
grep -q 'gave up waiting' "$TMP/dead.log" && reclaim_clean=1 || reclaim_clean=0
[ "$reclaim_clean" = "0" ]
check "reclaiming a dead slot did not require giving up on the wait" $?

# ── (9b) a release only ever removes a slot this gate still OWNS ─────────────
# Slot paths are numbered and therefore reused. A grouped child hands its slot
# back the instant it finishes, another gate can take that same path, and this
# gate's exit-time sweep still holds the path — so an unguarded release deletes
# the other gate's LIVE slot and silently shrinks the machine-wide budget. Only
# happens when gates overlap, which is the only case the budget exists for.
rel="$TMP/slots-release"
env CI_LOCAL_SLOT_ROOT="$rel" CI_LOCAL_JOBS=2 CI_LOCAL_SLOT_WAIT=5 \
  bash scripts/ci-local.sh --release-probe > "$TMP/release.log" 2>&1
check "the release probe runs" $?
grep -q 'foreign slot SURVIVED' "$TMP/release.log"
check "a slot whose owner is now another gate is NOT deleted by our release" $?
grep -q 'own slot released' "$TMP/release.log"
check "a slot we still own IS released (the guard is not 'never release')" $?

# ── (10) the budget is keyed on the SHARED git dir, so worktrees share it ────
# The gates that collide are the ones in sibling worktrees of one repository.
# Keying on the worktree path would give each its own budget and restore the
# defect exactly.
# This is the one arm that touches the REAL shared root, and the only thing it
# asserts is that root's path. Since #3143 this suite runs as a grouped step, so
# the gate running it holds slots of that very root, the Go suites among them.
# Under the gate's own budget the probe waited out CI_LOCAL_SLOT_WAIT behind
# them and then printed an empty slot path, failing the arm. An unbounded
# CI_LOCAL_JOBS lets it take the first free slot number at once.
default_root="$(CI_LOCAL_JOBS=1000 CI_LOCAL_SLOT_WAIT=60 bash scripts/ci-local.sh --slot-probe | sed -n 's|^slot acquired: \(.*\)/[0-9]* in_use.*|\1|p')"
common="$(git rev-parse --git-common-dir)"
case "$common" in /*) ;; *) common="$REPO_ROOT/$common" ;; esac
expected_key="$(printf '%s' "$common" | cksum | awk '{print $1}')"
case "$default_root" in
  *"-$expected_key") check "the default slot root is keyed on the shared git dir" 0 ;;
  *) check "the default slot root is keyed on the shared git dir (got $default_root, want key $expected_key)" 1 ;;
esac

# ── (11) `--list-steps` is unaffected by the budget ─────────────────────────
# ci-local.sh runs `--list-steps` on itself as its own first step, so anything
# blocking there would deadlock the gate against itself.
full="$TMP/slots-full"
mkdir -p "$full/1"
sleep 30 &
sleeper2=$!
HOLDER_PIDS="$HOLDER_PIDS $sleeper2"
printf '%s\n' "$sleeper2" > "$full/1/pid"
printf '%s\n' "$sleeper2" > "$full/1/owner"
env CI_LOCAL_SLOT_ROOT="$full" CI_LOCAL_JOBS=1 bash scripts/ci-local.sh --list-steps \
  > "$TMP/steps.log" 2>&1
check "--list-steps succeeds with the budget fully held" $?

# ── (12) the throttle is not the per-process form again ─────────────────────
# A structural guard on the one-line revert that reintroduces the defect while
# every behavioural arm above still passes for a single gate.
# Comments are stripped first: the comment at the throttle NAMES the form it
# replaced, and a guard that matched prose would be red forever. The stripped
# text is captured, then searched: piped into `grep -q` under pipefail, a
# match early in the file could SIGPIPE the writer and pass this check with
# the form present (#2360).
! grep -q 'jobs -rp' <<<"$(grep -vE '^[[:space:]]*#' scripts/ci-local.sh)"
check "run_group no longer throttles on this shell's own job table" $?
grep -q '^    slot="\$(slot_acquire)"$' scripts/ci-local.sh &&
  grep -q '^    slot="\$(slot_try_acquire)"$' scripts/ci-local.sh
check "run_group throttles on the machine-wide slot budget" $?

# ── (13) TWO CONCURRENT drift-gate suites both complete ────────────────────
# The property the gate actually needs, asserted end to end. Under three
# concurrent gates this suite produced 16 of its 24 assertions and a bare
# non-zero exit; two concurrent runs must each complete all 24. This is the
# expensive arm in this file and it is the point of it.
# Scoped to the surface this suite could write if it escaped its temp repo:
# the generator's source (`skills/`) and its mirror. Grouped, this arm runs
# beside serial gate steps that legitimately write other tracked files (say
# `make generate-ipc-client`), so a whole-checkout comparison would blame this
# suite for their writes (#3143).
DRIFT_SURFACE=(skills claude-plugins/nightgauge/skills)
TREE_BEFORE="$(git status --porcelain --untracked-files=all -- "${DRIFT_SURFACE[@]}" | LC_ALL=C sort)"
bash scripts/test-mirror-drift-gate.sh > "$TMP/drift-a.log" 2>&1 &
da=$!
HOLDER_PIDS="$HOLDER_PIDS $da"
bash scripts/test-mirror-drift-gate.sh > "$TMP/drift-b.log" 2>&1 &
db=$!
HOLDER_PIDS="$HOLDER_PIDS $db"
wait "$da"; da_code=$?
wait "$db"; db_code=$?
[ "$da_code" -eq 0 ]
check "concurrent drift-gate suite A exits 0 (got $da_code)" $?
[ "$db_code" -eq 0 ]
check "concurrent drift-gate suite B exits 0 (got $db_code)" $?
grep -q 'all 24 drift-gate tests passed' "$TMP/drift-a.log"
check "concurrent drift-gate suite A ran all 24 assertions" $?
grep -q 'all 24 drift-gate tests passed' "$TMP/drift-b.log"
check "concurrent drift-gate suite B ran all 24 assertions" $?
# ATTRIBUTE, do not compare the machine (#855). This suite runs inside
# ci-local.sh, i.e. by construction on a tree with uncommitted work, so
# "git status is empty" is the wrong assertion — it was the wrong assertion in
# #855 too. What matters is that the two concurrent runs changed nothing.
[ "$TREE_BEFORE" = "$(git status --porcelain --untracked-files=all -- "${DRIFT_SURFACE[@]}" | LC_ALL=C sort)" ]
check "two concurrent drift-gate suites changed nothing in the checkout" $?

# ── (14) a fixture git failure is a HARNESS ERROR, exit 2 ──────────────────
# The second half of the reporting contract: "an arm asserted false" and "the
# harness could not run an arm" are different diagnoses. A `git` shim makes the
# fixture's first git operation fail the way lock contention would.
shim="$TMP/shim"
mkdir -p "$shim"
cat > "$shim/git" <<'SHIM'
#!/bin/sh
case "$1" in
  rev-parse) exec /usr/bin/git "$@" ;;
esac
echo "fatal: Unable to create '/x/.git/index.lock': File exists." >&2
exit 128
SHIM
chmod +x "$shim/git"
env PATH="$shim:$PATH" DRIFT_GATE_GIT_RETRIES=1 \
  bash scripts/test-mirror-drift-gate.sh > "$TMP/drift-git.log" 2>&1
drift_code=$?
[ "$drift_code" -eq 2 ]
check "a fixture git failure exits 2 (harness), not 1 (drift) — got $drift_code" $?
grep -q 'HARNESS ERROR' "$TMP/drift-git.log"
check "the drift suite prints HARNESS ERROR when git cannot run" $?
grep -qi 'not mirror drift' "$TMP/drift-git.log"
check "the drift suite says explicitly that this is not drift" $?
[ "$(classify_failure "$TMP/drift-git.log" "$drift_code")" = "infra" ]
check "ci-local.sh would classify that log as infra" $?

# ── (15) killed mid-run, the drift suite names the arm it was inside ──────
# The observed symptom was a non-zero exit with nothing saying which arm died.
bash scripts/test-mirror-drift-gate.sh > "$TMP/drift-kill.log" 2>&1 &
kill_pid=$!
HOLDER_PIDS="$HOLDER_PIDS $kill_pid"
sleep 4
kill -TERM "$kill_pid" 2>/dev/null
wait "$kill_pid" 2>/dev/null
kill -0 "$kill_pid" 2>/dev/null
[ $? -ne 0 ]
check "the interrupted drift suite is verified dead" $?
grep -q 'HARNESS ERROR' "$TMP/drift-kill.log"
check "a killed drift suite reports a HARNESS ERROR" $?
grep -qE 'inside arm \(|arm \(startup\)' "$TMP/drift-kill.log"
check "a killed drift suite names the arm it was inside" $?

# ── (16) the arm plan and the declared total agree ─────────────────────────
# A static guard on the bookkeeping the named-arm report depends on.
plan_total="$(
  sed -n 's/^ARM_PLAN=(\(.*\))$/\1/p' scripts/test-mirror-drift-gate.sh |
    tr ' ' '\n' | awk -F: 'NF==2 {t += $2} END {print t}'
)"
declared_total="$(sed -n 's/^EXPECTED_ASSERTIONS=\([0-9]*\)$/\1/p' scripts/test-mirror-drift-gate.sh | sed -n 1p)"
[ -n "$plan_total" ] && [ -n "$declared_total" ] && [ "$plan_total" = "$declared_total" ]
check "ARM_PLAN sums to EXPECTED_ASSERTIONS ($plan_total vs $declared_total)" $?

# ── (17) the gate scrubs the variables CI never has (#2524, #4552) ──────────
# A stage leaks these, and they turned steps red on clean main. `--env-probe`
# reports from a child process, so dropping the `unset` makes these lines say
# `set`. A missing line fails too: an arm that only greps for `=set` would pass
# on empty output. The last three are scrubbed by prefix, not by name.
ci_absent_names=(
  NIGHTGAUGE_HOST_CI NIGHTGAUGE_SKILL_DIR ELECTRON_RUN_AS_NODE
  NIGHTGAUGE_ADAPTER NIGHTGAUGE_STAGE NIGHTGAUGE_DISPATCH_MODEL NIGHTGAUGE_ISSUE_NUMBER
  NIGHTGAUGE_REPO NIGHTGAUGE_TARGET_REPO NIGHTGAUGE_RUN_ID NIGHTGAUGE_CONTEXT_FILE
  NIGHTGAUGE_OUTPUT_FILE NIGHTGAUGE_KNOWLEDGE_DIR NIGHTGAUGE_CONFIG_HOME NIGHTGAUGE_STATE_HOME
  NIGHTGAUGE_EXPERIMENTAL_OPENCODE OPENCODE_MODELS_PATH OPENCODE_SERVER_PASSWORD
  XDG_STATE_HOME
  NIGHTGAUGE_OPENCODE_PLUGIN_SENTINEL OPENCODE_CONFIG_CONTENT OPENCODE_DISABLE_SHARE
)
env "${ci_absent_names[@]/%/=/x}" CI=true \
  bash scripts/ci-local.sh --env-probe > "$TMP/env-probe.log" 2>&1
env_probe_rc=$?
if [ "$env_probe_rc" -ne 0 ]; then
  echo "HARNESS ERROR: ci-local.sh --env-probe exited $env_probe_rc"
  sed 's/^/    /' "$TMP/env-probe.log"
  FAIL=$((FAIL + 1))
else
  for name in "${ci_absent_names[@]}"; do
    grep -qx "${name}=unset" "$TMP/env-probe.log"
    check "the gate scrubs $name before any step runs" $?
  done
fi

# ── (18) the summary sums the SERIAL steps only, beside the wall clock (#3143) ─
# `--timing-probe` runs a fast serial step and a 3-second grouped step through
# the real runners and the real `print_timing_summary`. The serial sum is the
# critical path; counting the grouped step makes it at least 3s.
env CI_LOCAL_SLOT_ROOT="$TMP/slots-timing" CI_LOCAL_LOG_DIR="$TMP/logs-timing" CI_LOCAL_JOBS=2 \
  bash scripts/ci-local.sh --timing-probe > "$TMP/timing.log" 2>&1
timing_rc=$?
[ "$timing_rc" -eq 0 ]
check "a passing timing probe exits 0 (got $timing_rc)" $?
serial_line="$(grep '^Serial steps: ' "$TMP/timing.log" || true)"
serial_sum="$(printf '%s\n' "$serial_line" | sed -n 's/^Serial steps: \([0-9]*\)s summed over \([0-9]*\) step(s).*/\1 \2/p')"
case "$serial_sum" in
  "0 1" | "1 1") check "the serial sum counts the serial step only ($serial_line)" 0 ;;
  *) check "the serial sum counts the serial step only (got: ${serial_line:-no line})" 1 ;;
esac
grep -q '1 concurrent step(s) ran beside them' "$TMP/timing.log"
check "the summary counts the grouped step as concurrent" $?
# Beside the wall clock: the line immediately above `Wall clock:`.
after_serial="$(grep -A1 '^Serial steps: ' "$TMP/timing.log" | sed -n 2p)"
[[ $after_serial == 'Wall clock: '* ]]
check "the serial sum is printed beside the wall clock" $?
# The chain blocks at the drain until the 3-second grouped step ends.
drain="$(sed -n 's/^Slot waits: \([0-9]*\)s blocking the serial chain; drain wait: \([0-9]*\)s\.$/\2/p' \
  "$TMP/timing.log")"
[ -n "$drain" ] && [ "$drain" -ge 2 ]
check "the drain wait counts the time blocked on the last grouped step (${drain:-no line}s)" $?

# ── (19) a failing GROUPED step is named in the verdict with its log ────────
# Moving a suite from run_step to run_group must not change the failure report.
env CI_LOCAL_SLOT_ROOT="$TMP/slots-timing-f" CI_LOCAL_LOG_DIR="$TMP/logs-timing-f" CI_LOCAL_JOBS=2 \
  bash scripts/ci-local.sh --timing-probe fail > "$TMP/timing-fail.log" 2>&1
timing_fail_rc=$?
[ "$timing_fail_rc" -ne 0 ]
check "a failing grouped step makes the gate exit non-zero (got $timing_fail_rc)" $?
grep -q '^✗ 1 check(s) failed' "$TMP/timing-fail.log" &&
  grep -q '^  - timing probe concurrent step$' "$TMP/timing-fail.log" &&
  grep -q "full output: $TMP/logs-timing-f/timing-probe-concurrent-step.log" "$TMP/timing-fail.log"
check "the failed grouped step is named in the summary with its log path" $?

# ── (20) a light grouped step with no free slot runs INLINE (#3143) ────────
# Budget 1: a 3-second `--wait` step takes the slot. The light step after it
# must run inline as a serial step, not sleep on the slot (which stalled the
# whole chain, uncounted). The next `--wait` step must block for the slot, and
# that block is what `Slot waits:` counts.
env CI_LOCAL_SLOT_ROOT="$TMP/slots-fb" CI_LOCAL_LOG_DIR="$TMP/logs-fb" CI_LOCAL_JOBS=1 \
  CI_LOCAL_SLOT_WAIT=60 bash scripts/ci-local.sh --fallback-probe > "$TMP/fallback.log" 2>&1
fb_rc=$?
[ "$fb_rc" -eq 0 ]
check "a passing fallback probe exits 0 (got $fb_rc)" $?
grep -q '^✓ All CI-parity checks passed\.$' "$TMP/fallback.log" &&
  ! grep -q 'slot wait timed out' "$TMP/fallback.log"
check "a run with no slot-wait timeout prints the unqualified pass and no timeout line" $?
grep -q '^  ✓ fallback probe light step ([0-9]*s)$' "$TMP/fallback.log" &&
  ! grep -q '^▶ fallback probe light step (started, concurrent)$' "$TMP/fallback.log"
check "a light grouped step with no free slot ran inline, not concurrently" $?
grep -q 'no free heavy-step slot for "fallback probe light step"' "$TMP/fallback.log"
check "the inline fallback says why the step ran inline" $?
grep -q '^Serial steps: [0-9]*s summed over 1 step(s).* 2 concurrent step(s)' "$TMP/fallback.log"
check "the inline step counts as serial and the --wait steps as concurrent" $?
fb_wait="$(sed -n 's/^Slot waits: \([0-9]*\)s blocking the serial chain; drain wait: \([0-9]*\)s\.$/\1/p' \
  "$TMP/fallback.log")"
[ -n "$fb_wait" ] && [ "$fb_wait" -ge 2 ]
check "a --wait step blocked on the full budget is counted in Slot waits (${fb_wait:-no line}s)" $?

# ── (21) a failing INLINE step is named in the verdict with its log ────────
env CI_LOCAL_SLOT_ROOT="$TMP/slots-fb-f" CI_LOCAL_LOG_DIR="$TMP/logs-fb-f" CI_LOCAL_JOBS=1 \
  CI_LOCAL_SLOT_WAIT=60 bash scripts/ci-local.sh --fallback-probe fail > "$TMP/fallback-fail.log" 2>&1
fb_fail_rc=$?
[ "$fb_fail_rc" -ne 0 ]
check "a failing inline step makes the gate exit non-zero (got $fb_fail_rc)" $?
grep -q '^✗ 1 check(s) failed' "$TMP/fallback-fail.log" &&
  grep -q '^  - fallback probe light step$' "$TMP/fallback-fail.log" &&
  grep -q "full output: $TMP/logs-fb-f/fallback-probe-light-step.log" "$TMP/fallback-fail.log"
check "the failed inline step is named in the summary with its log path" $?

echo ""
if [ "$FAIL" -gt 0 ]; then
  echo "✗ $PASS passed, $FAIL FAILED"
  exit 1
fi
echo "✓ all $PASS ci-local concurrency tests passed"
