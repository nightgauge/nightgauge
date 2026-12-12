#!/usr/bin/env bash
# Regression tests for the CI change-class gate (#647).
#
# Two halves, because the gate has two halves that fail independently:
#
#   A. BEHAVIOUR — scripts/ci-change-class.sh is driven against REAL throwaway
#      git repositories, one per case, and its emitted workflow outputs are
#      asserted. Every classification claim in docs/GATE_RELAXATION.md is a
#      fixture here, not an assertion about an assertion: the `mixed` case is a
#      commit that really touches a .md and a .go file, and the gate really
#      reports run_heavy=true for it.
#
#   B. WIRING — .github/workflows/ci.yml is asserted to actually consume those
#      outputs. This half is the reason issue #647 existed: the classifier, the
#      `nightgauge ci classify` verb and the documentation all shipped, and
#      nothing connected them to a workflow, so a docs-only PR paid the full
#      matrix while a doc said it did not. A behaviour-only suite would have
#      been fully green for the entire life of that defect.
#
# Runs the WORKING-TREE copy of the script and workflow, never a committed
# copy, so editing either and running this suite locally proves something about
# the edit.
#
# Run: bash scripts/test-ci-change-class.sh
# Also run by scripts/ci-local.sh and by ci.yml's ungated "Go build & test" step.

set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 1

REPO_ROOT="$PWD"
SCRIPT="$REPO_ROOT/scripts/ci-change-class.sh"
WORKFLOW="$REPO_ROOT/.github/workflows/ci.yml"
PASS=0
FAIL=0
TMP=""
BIN=""

cleanup() {
  [ -n "$TMP" ] && rm -rf "$TMP"
  [ -n "$BIN" ] && rm -rf "$(dirname "$BIN")"
  return 0
}
trap cleanup EXIT

ok() {
  PASS=$((PASS + 1))
  echo "  ✓ $1"
}

bad() {
  FAIL=$((FAIL + 1))
  echo "  ✗ $1"
  [ $# -gt 1 ] && printf '      %s\n' "$2"
  return 0
}

# ── Build the classifier once ────────────────────────────────────────────────
# The fixtures are bare git repos with no Go source, so the script under test
# cannot build the binary for itself there — it must be handed one. This also
# exercises the NIGHTGAUGE_BIN input the workflow may use.
if ! command -v go >/dev/null 2>&1; then
  echo "✗ no Go toolchain — cannot build the classifier under test" >&2
  exit 1
fi
BIN="$(mktemp -d)/nightgauge"
if ! go build -o "$BIN" ./cmd/nightgauge; then
  echo "✗ go build ./cmd/nightgauge failed" >&2
  exit 1
fi

# ── Fixture helpers ──────────────────────────────────────────────────────────

git_in() {
  local dir="$1"
  shift
  if ! git -C "$dir" "$@" >/dev/null 2>&1; then
    echo "git $* (in $dir) failed" >&2
    exit 1
  fi
}

# new_repo builds a throwaway repo with one base commit on main and echoes its
# path. The base commit deliberately contains a file of every kind (docs,
# config, source) so that a later commit touching only one of them produces a
# homogeneous diff rather than an accidental "everything is new" one.
new_repo() {
  local dir
  dir="$(mktemp -d "$TMP/repo.XXXXXX")"
  git_in "$dir" init -q -b main
  git_in "$dir" config user.email ci@nightgauge.dev
  git_in "$dir" config user.name "Nightgauge CI"
  mkdir -p "$dir/docs" "$dir/internal" "$dir/.github/workflows"
  echo "base" >"$dir/docs/GUIDE.md"
  echo "{}" >"$dir/package.json"
  echo "name: CI" >"$dir/.github/workflows/ci.yml"
  echo "package internal" >"$dir/internal/x.go"
  git_in "$dir" add -A
  git_in "$dir" commit -q -m "base"
  printf '%s' "$dir"
}

# classify <repo> <event> <base> <head> — run the gate and echo its outputs.
#
# GITHUB_STEP_SUMMARY is blanked because this suite runs INSIDE a real Actions
# job, where it points at the live job summary — every fixture would otherwise
# scribble its classification into the summary of the run it is testing. The
# same ambient-environment hazard is why the gate reads only NG_EVENT_NAME: a
# runner exports GITHUB_EVENT_NAME=pull_request, so a gate that fell back to it
# turned this suite's "unset event" fixture into a `pull_request` locally-green,
# CI-red disagreement.
classify() {
  local repo="$1" event="$2" base="$3" head="$4" out
  out="$(mktemp "$TMP/out.XXXXXX")"
  (
    cd "$repo" || exit 1
    NG_EVENT_NAME="$event" NG_BASE_SHA="$base" NG_HEAD_SHA="$head" \
      NIGHTGAUGE_BIN="$BIN" GITHUB_OUTPUT="$out" GITHUB_STEP_SUMMARY= \
      bash "$SCRIPT"
  ) >/dev/null 2>&1
  cat "$out"
}

# case_diff <name> <want_class> <want_heavy> <file>... — commit the given files
# on a branch off main, classify main...branch, and assert the outputs.
case_diff() {
  local name="$1" want_class="$2" want_heavy="$3"
  shift 3
  local repo base head outputs got_class got_heavy f
  repo="$(new_repo)"
  base="$(git -C "$repo" rev-parse HEAD)"
  git_in "$repo" checkout -q -b feature
  for f in "$@"; do
    mkdir -p "$repo/$(dirname "$f")"
    echo "changed by $name" >>"$repo/$f"
  done
  if [ $# -gt 0 ]; then
    git_in "$repo" add -A
    git_in "$repo" commit -q -m "$name"
  else
    # Empty case: a branch that exists but changes nothing.
    git_in "$repo" commit -q --allow-empty -m "$name"
  fi
  head="$(git -C "$repo" rev-parse HEAD)"

  outputs="$(classify "$repo" pull_request "$base" "$head")"
  got_class="$(printf '%s\n' "$outputs" | sed -n 's/^change_class=//p')"
  got_heavy="$(printf '%s\n' "$outputs" | sed -n 's/^run_heavy=//p')"

  if [ "$got_class" = "$want_class" ] && [ "$got_heavy" = "$want_heavy" ]; then
    ok "$name → change_class=$got_class run_heavy=$got_heavy"
  else
    bad "$name" "want change_class=$want_class run_heavy=$want_heavy; got change_class=${got_class:-<none>} run_heavy=${got_heavy:-<none>}"
  fi
}

TMP="$(mktemp -d)"

echo "A. Behaviour — real diffs through scripts/ci-change-class.sh"

# The five classes docs/GATE_RELAXATION.md names, each as a real commit.
case_diff "docs_only (only .md)" docs_only false docs/GUIDE.md
case_diff "config_only (workflow file)" config_only true .github/workflows/ci.yml
case_diff "config_only (package.json)" config_only true package.json
case_diff "source (.go)" source true internal/x.go
case_diff "mixed (docs + source)" mixed true docs/GUIDE.md internal/x.go
case_diff "empty (no files changed)" empty false

# Docs beat config on path precedence: a Markdown file under .github/ is still
# documentation. Pinned because the reverse would make every issue-template
# tweak pay the full matrix for no reason.
case_diff "docs under .github/ is docs_only" docs_only false .github/ISSUE_TEMPLATE/bug.md

# A diff touching a pinned-npm-CLI installer runs heavy on the pull request
# itself (#3093); an ordinary source diff leaves that to the merge queue.
pr_heavy_case() {
  local name="$1" want="$2" file="$3" repo base head outputs got
  repo="$(new_repo)"
  base="$(git -C "$repo" rev-parse HEAD)"
  git_in "$repo" checkout -q -b feature
  mkdir -p "$repo/$(dirname "$file")"
  echo "changed by $name" >>"$repo/$file"
  git_in "$repo" add -A
  git_in "$repo" commit -q -m "$name"
  head="$(git -C "$repo" rev-parse HEAD)"
  outputs="$(classify "$repo" pull_request "$base" "$head")"
  got="$(printf '%s\n' "$outputs" | sed -n 's/^pr_heavy=//p')"
  if [ "$got" = "$want" ]; then
    ok "$name → pr_heavy=$got"
  else
    bad "$name" "want pr_heavy=$want; got pr_heavy=${got:-<none>}"
  fi
}
pr_heavy_case "the npm CLI installer is pr_heavy" true scripts/install-npm-cli.sh
pr_heavy_case "an ordinary source diff is not pr_heavy" false internal/x.go

# A workflow edit selects the workflow-reading Go tests on the light path
# (#3483): #3463's action bump otherwise first met them in the merge queue.
workflow_tests_case() {
  local name="$1" want="$2" file="$3" repo base head outputs got
  repo="$(new_repo)"
  base="$(git -C "$repo" rev-parse HEAD)"
  git_in "$repo" checkout -q -b feature
  mkdir -p "$repo/$(dirname "$file")"
  echo "changed by $name" >>"$repo/$file"
  git_in "$repo" add -A
  git_in "$repo" commit -q -m "$name"
  head="$(git -C "$repo" rev-parse HEAD)"
  outputs="$(classify "$repo" pull_request "$base" "$head")"
  got="$(printf '%s\n' "$outputs" | sed -n 's/^workflow_tests=//p')"
  if [ "$got" = "$want" ]; then
    ok "$name → workflow_tests=$got"
  else
    bad "$name" "want workflow_tests=$want; got workflow_tests=${got:-<none>}"
  fi
}
workflow_tests_case "a workflow edit selects the workflow tests" true .github/workflows/ci.yml
workflow_tests_case "a source diff does not" false internal/x.go
workflow_tests_case "a docs diff does not" false docs/GUIDE.md

# A README + docs/ sweep is still one kind.
case_diff "multi-file docs sweep" docs_only false docs/GUIDE.md docs/OTHER.md

echo
echo "B. Fail-open — anything unclassifiable runs the full suite"

fail_open_case() {
  local name="$1" outputs got_heavy got_class got_pr got_workflow_tests
  shift
  outputs="$("$@")"
  got_heavy="$(printf '%s\n' "$outputs" | sed -n 's/^run_heavy=//p')"
  got_class="$(printf '%s\n' "$outputs" | sed -n 's/^change_class=//p')"
  got_pr="$(printf '%s\n' "$outputs" | sed -n 's/^pr_heavy=//p')"
  got_workflow_tests="$(printf '%s\n' "$outputs" | sed -n 's/^workflow_tests=//p')"
  if [ "$got_heavy" = "true" ] && [ "$got_class" = "unknown" ] && [ "$got_pr" = "true" ] && [ "$got_workflow_tests" = "true" ]; then
    ok "$name → run_heavy=true change_class=unknown pr_heavy=true workflow_tests=true"
  else
    bad "$name" "want run_heavy=true change_class=unknown pr_heavy=true workflow_tests=true; got run_heavy=${got_heavy:-<none>} change_class=${got_class:-<none>} pr_heavy=${got_pr:-<none>} workflow_tests=${got_workflow_tests:-<none>}"
  fi
}

PUSH_REPO="$(new_repo)"
PUSH_BASE="$(git -C "$PUSH_REPO" rev-parse HEAD)"
git_in "$PUSH_REPO" checkout -q -b docsbranch
echo more >>"$PUSH_REPO/docs/GUIDE.md"
git_in "$PUSH_REPO" add -A
git_in "$PUSH_REPO" commit -q -m docs
PUSH_HEAD="$(git -C "$PUSH_REPO" rev-parse HEAD)"

# A docs-only diff on a `push` event still runs heavy: every non-PR event fails
# open. (ci.yml no longer runs on push to main (#2055); the rule is kept
# because failing open is the safe default for any event.)
fail_open_case "push event on a docs-only diff still runs heavy" \
  classify "$PUSH_REPO" push "$PUSH_BASE" "$PUSH_HEAD"
fail_open_case "workflow_dispatch runs heavy" \
  classify "$PUSH_REPO" workflow_dispatch "$PUSH_BASE" "$PUSH_HEAD"
fail_open_case "merge_group with no base SHA runs heavy" \
  classify "$PUSH_REPO" merge_group "" "$PUSH_HEAD"

# A merge-queue run classifies the group's diff exactly like a pull request:
# merge_group.base_sha..head_sha of a docs-only group is docs_only.
mg_out="$(classify "$PUSH_REPO" merge_group "$PUSH_BASE" "$PUSH_HEAD")"
if grep -qx 'change_class=docs_only' <<<"$mg_out" &&
  grep -qx 'run_heavy=false' <<<"$mg_out"; then
  ok "merge_group docs-only group → change_class=docs_only run_heavy=false"
else
  bad "merge_group docs-only group" "want docs_only/false; got: $(printf '%s' "$mg_out" | tr '\n' ' ')"
fi
fail_open_case "unset event runs heavy" \
  classify "$PUSH_REPO" "" "$PUSH_BASE" "$PUSH_HEAD"
fail_open_case "missing base SHA runs heavy" \
  classify "$PUSH_REPO" pull_request "" "$PUSH_HEAD"
fail_open_case "unresolvable base SHA (shallow clone) runs heavy" \
  classify "$PUSH_REPO" pull_request 0000000000000000000000000000000000000000 "$PUSH_HEAD"

missing_bin_case() {
  local out
  out="$(mktemp "$TMP/out.XXXXXX")"
  (
    cd "$PUSH_REPO" || exit 1
    NG_EVENT_NAME=pull_request NG_BASE_SHA="$PUSH_BASE" NG_HEAD_SHA="$PUSH_HEAD" \
      NIGHTGAUGE_BIN="$TMP/definitely-not-a-binary" GITHUB_OUTPUT="$out" \
      GITHUB_STEP_SUMMARY= bash "$SCRIPT"
  ) >/dev/null 2>&1
  cat "$out"
}
fail_open_case "unusable classifier binary runs heavy" missing_bin_case

# The gate must never fail its own job: a failed `changes` job would SKIP the
# required jobs that need it, and a required check that never reports blocks
# the PR forever. Exit status is therefore part of the contract, not an
# implementation detail.
rc_out="$(mktemp "$TMP/out.XXXXXX")"
(
  cd "$PUSH_REPO" || exit 1
  NG_EVENT_NAME=pull_request NG_BASE_SHA=deadbeefdeadbeefdeadbeefdeadbeefdeadbeef \
    NG_HEAD_SHA="$PUSH_HEAD" NIGHTGAUGE_BIN="$BIN" GITHUB_OUTPUT="$rc_out" \
    GITHUB_STEP_SUMMARY= bash "$SCRIPT"
) >/dev/null 2>&1
rc=$?
if [ "$rc" -eq 0 ]; then
  ok "the gate exits 0 even when it cannot classify (never skips a required job)"
else
  bad "the gate exits 0 even when it cannot classify" "exit status was $rc"
fi

echo
echo "C. Wiring — .github/workflows/ci.yml actually consumes the outputs"

# job_block prints one job's YAML block: from `^  <name>:` to the next sibling
# key at the same indent. Text-level on purpose — no YAML parser is available
# in the Go job, which is where this suite runs ungated.
job_block() {
  awk -v job="$1" '
    $0 ~ "^  " job ":[ \t]*$" { inblock = 1; print; next }
    inblock && /^  [^ \t]/   { inblock = 0 }
    inblock                  { print }
  ' "$WORKFLOW"
}

# block_matches <block> <pattern> — true iff a line of <block> matches the
# ERE <pattern>. A here-string, not `printf ... | grep -qE ...`: `grep -q`
# exits the instant it finds a match, without draining the rest of its stdin.
# Piped into a live writer, that races the writer's own scheduling — under
# ci-local.sh's concurrent phase (many more runnable processes than cores) the
# writer side of `cmd | grep -q` can be descheduled long enough that `grep`
# has already found its match and closed the pipe before the writer's next
# write() runs, and that write() then dies of SIGPIPE (exit 141). With
# `set -o pipefail` active, the PIPELINE's exit status becomes the writer's
# 141, not grep's true 0 — so a line that is unquestionably present reads as
# "no line matching". This reproduced under concurrent load in nightgauge#1290
# (a grep exit code of 141 captured mid-race, on a block that visibly
# contained the pattern) and never under a single, unloaded run, because the
# writer normally finishes its one small write() before grep is even
# scheduled. A here-string has no concurrent writer process — bash fills it
# before grep ever runs — so the race cannot occur.
block_matches() {
  local block="$1" pattern="$2"
  grep -qE "$pattern" <<<"$block"
}

assert_block() {
  local job="$1" pattern="$2" label="$3" block
  block="$(job_block "$job")"
  if [ -z "$block" ]; then
    bad "$label" "no '$job:' job found in $WORKFLOW"
    return 0
  fi
  if block_matches "$block" "$pattern"; then
    ok "$label"
  else
    bad "$label" "job '$job' has no line matching /$pattern/"
  fi
}

refute_block() {
  local job="$1" pattern="$2" label="$3" block
  block="$(job_block "$job")"
  if [ -z "$block" ]; then
    bad "$label" "no '$job:' job found in $WORKFLOW"
    return 0
  fi
  if block_matches "$block" "$pattern"; then
    bad "$label" "job '$job' unexpectedly matches /$pattern/"
  else
    ok "$label"
  fi
}

assert_block changes 'run_heavy:.*steps\.classify\.outputs\.run_heavy' \
  "the changes job exports run_heavy"
assert_block changes "run_heavy:.*steps\.queue\.outputs\.enforced == 'true' && steps\.classify\.outputs\.pr_heavy != 'true' && 'false'" \
  "a pull request leaves the heavy suites to an enforced merge queue unless it is pr_heavy"
assert_block changes 'pr_heavy:.*steps\.classify\.outputs\.pr_heavy' \
  "the changes job exports pr_heavy"
assert_block changes 'workflow_tests:.*steps\.classify\.outputs\.workflow_tests' \
  "the changes job exports workflow_tests"
assert_block changes "if grep -qx merge_queue" \
  "enforcement is read from the live ruleset"
assert_block changes 'if: .*github\.event_name == .pull_request.' \
  "only a pull request can skip on the queue's account"
# Core has no merge queue (ADR-028): an epic merges with a merge commit, and a
# queue lands everything with one method. With no queue the changes job's live
# read finds no merge_queue rule, so every pull request runs the heavy suites,
# and strict required checks keep the tested tree the tree that lands.
RULESET="$REPO_ROOT/.github/rulesets/main-branch.json"
if [ "$(jq '[.rules[].type] | index("merge_queue") == null' "$RULESET")" = "true" ]; then
  ok "the recorded ruleset has no merge queue (ADR-028)"
else
  bad "the recorded ruleset has no merge queue (ADR-028)" "a merge_queue rule is recorded"
fi
if [ "$(jq '[.rules[] | select(.type == "required_status_checks") | .parameters.strict_required_status_checks_policy] == [true]' "$RULESET")" = "true" ]; then
  ok "the recorded ruleset requires up-to-date pull requests"
else
  bad "the recorded ruleset requires up-to-date pull requests" "strict_required_status_checks_policy is not true"
fi
if [ "$(jq '[.rules[] | select(.type == "pull_request") | .parameters.allowed_merge_methods[]] | (index("merge") != null and index("squash") != null)' "$RULESET")" = "true" ]; then
  ok "the recorded ruleset allows merge (epics) and squash (stories)"
else
  bad "the recorded ruleset allows merge (epics) and squash (stories)" "allowed_merge_methods lacks merge or squash"
fi
# Both workflows keep merge_group so a queue can be re-enabled by a ruleset
# change alone; without the trigger a queue would run their suites nowhere.
for wf in "$WORKFLOW" "$REPO_ROOT/.github/workflows/lint.yml"; do
  if [ "$(yq '.on | has("merge_group")' "$wf")" = "true" ]; then
    ok "$(basename "$wf") keeps its merge_group trigger"
  else
    bad "$(basename "$wf") keeps its merge_group trigger" "no merge_group trigger"
  fi
done
assert_block changes 'scripts/ci-change-class\.sh' \
  "the changes job runs scripts/ci-change-class.sh"
assert_block changes 'github\.event\.pull_request\.base\.sha' \
  "the changes job classifies the diff, not the branch name or title"

# The three heavy jobs must depend on the gate AND survive its failure. A bare
# `needs:` without `!cancelled()` converts a failed gate into three skipped
# required checks — the deadlock this whole design is arranged to avoid.
for job in go sdk vscode; do
  assert_block "$job" '^    needs: changes$' "job '$job' needs the changes gate"
  assert_block "$job" 'if:.*!cancelled\(\)' \
    "job '$job' still runs when the gate fails (no required-check deadlock)"
  assert_block "$job" "needs\.changes\.outputs\.run_heavy != 'false'" \
    "job '$job' gates its expensive steps on run_heavy"
done

# Scope pins. `security` is deliberately NOT gated: a security/licence signal
# is worth its ~65s on every PR, and skipping it would trade a standing gate
# for a minute. And the Go job's ungated self-test is what keeps THIS suite
# running on the very PRs that skip everything else — a gate nothing exercises
# degrades into an unconditional pass.
refute_block security '^    needs: changes$' \
  "the security job is deliberately left ungated"

# Semgrep is a required context (#3407). The merge queue only runs what the
# workflow runs on merge_group, so the job must carry no gate that could skip
# it there, and the recorded ruleset must name the context the job reports.
refute_block semgrep '^    (needs|if):' \
  "the Semgrep job is ungated, so the merge queue runs it"
assert_block semgrep '^    name: Semgrep$' "the semgrep job reports the 'Semgrep' context"
if [ "$(jq '[.rules[] | select(.type == "required_status_checks") | .parameters.required_status_checks[].context] | index("Semgrep") != null' "$REPO_ROOT/.github/rulesets/main-branch.json")" = "true" ]; then
  ok "the recorded ruleset requires Semgrep"
else
  bad "the recorded ruleset requires Semgrep" "no Semgrep context in main-branch.json"
fi

# step_block prints the one step of <job> whose text contains <marker>, so
# "is this step gated?" is asked of that step alone. A `grep -B<n>` around the
# marker answers a different question — it reaches into the PREVIOUS step's
# `if:` and reports a gate that is not there.
# Captured into a variable first, then fed to awk via a here-string — not
# `job_block "$1" | awk ...`. This awk's own `exit` (below) makes it a
# same-shaped early-exiting reader as block_matches' grep; a live pipe from
# job_block would carry the identical SIGPIPE/pipefail race under concurrent
# load (see block_matches). A here-string has no concurrent writer process.
step_block() {
  local block
  block="$(job_block "$1")"
  awk -v marker="$2" '
    /^      - / { if (found) exit; n = 0; delete buf }
    { buf[n++] = $0 }
    index($0, marker) { found = 1 }
    END { if (found) for (i = 0; i < n; i++) print buf[i] }
  ' <<<"$block"
}

# assert_ungated_step <job> <marker> <label> <why> — the step must EXIST and
# carry no `if:`. The `if:` match is line-anchored because step_block's window
# runs to the start of the NEXT step and so trails the following step's comment
# block: prose about gating is not a gate, and an unanchored match would read
# one as the other.
assert_ungated_step() {
  local job="$1" marker="$2" label="$3" why="$4" block
  block="$(step_block "$job" "$marker")"
  if [ -z "$block" ]; then
    bad "$label" "no step in the '$job' job runs $marker"
  elif block_matches "$block" '^[[:space:]]*if:'; then
    bad "$label" "that step carries an if: — $why"
  else
    ok "$label"
  fi
}

assert_ungated_step go 'test-ci-change-class.sh' \
  "the change-class self-test runs ungated" \
  "it would not run on the docs-only PRs it exists to police"

# The repo's only automated `.md` guards — byte hygiene, dead skill includes,
# skill portability — live in internal/preflight and reach the real tree only
# through `go test`. The gated `Test` step covers them on source PRs; this
# ungated step is what keeps them alive on docs_only PRs, which is the exact
# class that introduces mojibake and dead includes. Gated, a re-encoded em-dash
# merges all-green and turns `main` red on the push run.
assert_ungated_step go './internal/preflight/' \
  "the working-tree content guards run ungated" \
  "the mojibake and skill-content guards would then skip the docs_only PRs they exist to police"

# A workflow edit on the light path runs the tests that read the workflows
# (#3483). The step must gate on workflow_tests and name every package in
# ci.WorkflowReadingTestPackages, and each must exist.
wf_step="$(step_block go './internal/orchestrator/stages/')"
if [ -z "$wf_step" ]; then
  bad "the Go job runs the workflow-reading tests" "no step in the 'go' job runs ./internal/orchestrator/stages/"
elif ! block_matches "$wf_step" "^[[:space:]]*if:.*run_heavy == 'false'.*workflow_tests == 'true'"; then
  bad "the workflow-reading tests gate on workflow_tests" "step has no if: on run_heavy=='false' && workflow_tests=='true'"
else
  ok "the workflow-reading tests gate on workflow_tests"
  # The list comes from ci.WorkflowReadingTestPackages, the single source.
  wf_pkgs="$(sed -n 's/^var WorkflowReadingTestPackages = \[\]string{\(.*\)}$/\1/p' \
    "$REPO_ROOT/internal/ci/classify.go" | tr -d '" ' | tr ',' ' ')"
  [ -n "$wf_pkgs" ] || bad "ci.WorkflowReadingTestPackages is readable" "no list parsed from internal/ci/classify.go"
  for pkg in $wf_pkgs; do
    if block_matches "$wf_step" "go test .*${pkg//./\\.}" && [ -d "$REPO_ROOT/${pkg#./}" ]; then
      ok "the workflow-reading step runs $pkg"
    else
      bad "the workflow-reading step runs $pkg" "missing from the ci.yml step or from the tree"
    fi
  done
fi

# …and the package that step names must still HOLD those guards. Asserting only
# that the step exists would leave a green, empty step behind if the tests were
# moved: the workflow would keep running a package that no longer guards
# anything, on exactly the PRs where nothing else does.
guard_step="$(step_block go './internal/preflight/')"
# A here-string, and `sed -n 1p` rather than `head -1`: `head -1` is the same
# early-exiting-reader shape as block_matches' grep (see above), and
# scripts/check-pipefail-early-exit.py forbids it (#2360).
guard_pkg="$(sed -n 's|^.*go test \(\./[A-Za-z0-9_./-]*\).*|\1|p' <<<"$guard_step" | sed -n 1p)"
if [ -z "$guard_pkg" ] || [ ! -d "$REPO_ROOT/${guard_pkg#./}" ]; then
  bad "the ungated guard step names a real package" \
    "could not resolve a package directory from: ${guard_step:-<no such step>}"
else
  ok "the ungated guard step names a real package ($guard_pkg)"
  for guard in TestSourceFilesAreCleanUTF8 TestGoCommentsHaveNoLiteralUnicodeEscapes \
    TestSkillIncludes_WorkingTreeIsClean TestSkillPortability_WorkingTreeIsClean; do
    if grep -rq "func ${guard}(" "$REPO_ROOT/${guard_pkg#./}"; then
      ok "$guard is inside $guard_pkg (still runs on docs-only PRs)"
    else
      bad "$guard is inside $guard_pkg" \
        "not found under $guard_pkg — the ungated step no longer runs it, and on a docs_only PR nothing else will"
    fi
  done
fi

echo
echo "-------------------------------------------------------------------------"
echo "$PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ] || exit 1
